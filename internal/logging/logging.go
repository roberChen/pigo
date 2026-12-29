// This file implements the public logging API: the process-wide configuration
// entry points (Configure, ConfigureForTest, Close), the logger constructors
// (Logger, L) and the context plumbing (WithLogger, FromContext, Resolve) that
// lets concurrent work carry its own logger without touching global state.
//
// The default is discard. Nothing is written, and no directory is created,
// until Configure is called — in particular a process that never configures
// logging never touches ~/.pigo/logs (spec §3.8). Once configured, every record
// is a single JSONL line in a per-process directory under the configured root;
// nothing is ever written to stdout or stderr (AGENTS.md: user-facing
// diagnostics go through diag.Diagf, and machine modes must keep the terminal
// clean).
//
// Configure is meant to run once per process. ConfigureForTest installs a
// configuration scoped to one test and restores the previous state when the test
// finishes; tests that would otherwise mutate the global logger must not run in
// parallel (use WithLogger/FromContext for parallelism instead).
package logging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/hostpath"
)

const (
	// DefaultMaxBytes is the rotation threshold of one part file: a shard rolls
	// over to the next part after 16 MiB.
	DefaultMaxBytes int64 = 16 << 20
	// DefaultMaxFiles is how many part files a process directory keeps; older
	// parts are pruned when a new one is opened.
	DefaultMaxFiles = 8
	// DefaultHeartbeatInterval is how often owner.meta's heartbeat is refreshed.
	DefaultHeartbeatInterval = 30 * time.Second
	// LogLevelEnv names the environment variable consulted when Options.Level is
	// nil.
	LogLevelEnv = "PIGO_LOG_LEVEL"
	// dirPerm is the owner-only permission of the log root and process dirs.
	dirPerm = 0o700
)

// Options configures one logging destination.
type Options struct {
	// Dir is the log root directory. Empty means DefaultDir() ($PIGO_HOME/logs,
	// else ~/.pigo/logs); a root that is a symlink or not a directory is
	// refused.
	Dir string
	// Level is the minimum level written. Nil means the level named by
	// PIGO_LOG_LEVEL when set and valid, otherwise info.
	Level slog.Leveler
	// MaxBytes is the size at which the current part file is rotated. Values
	// <= 0 mean DefaultMaxBytes. A single record is never split across parts.
	MaxBytes int64
	// MaxFiles is how many part files are retained; older parts are removed
	// when a new part is opened. Values <= 0 mean DefaultMaxFiles.
	MaxFiles int
	// Component is the default component stamped into records written through
	// Logger("") or L().
	Component string
	// ReqSeq distinguishes process directories created by one process for
	// successive requests (the --subagent-rpc server, spec §3.8). An ordinary
	// process leaves it 0.
	ReqSeq int
	// HeartbeatInterval is how often owner.meta's heartbeat is refreshed. Zero
	// means DefaultHeartbeatInterval; a negative value disables the heartbeat
	// (the lock still proves liveness).
	HeartbeatInterval time.Duration
}

// TestCleanup is the part of *testing.T that ConfigureForTest needs. Depending
// on this narrow interface instead of *testing.T keeps the testing package out
// of the production binary.
type TestCleanup interface {
	Cleanup(func())
}

// process is one live logging destination: the root and per-process
// directories, the owner lock/heartbeat and the rotating writer.
type process struct {
	rootDir    string
	processDir string
	writer     *writer
	owner      *owner
	level      slog.Leveler
	component  string
}

// stop closes the writer and releases the owner lock. It is idempotent.
func (p *process) stop() error {
	if p == nil {
		return nil
	}
	var errs []error
	if p.owner != nil {
		if err := p.owner.stop(); err != nil {
			errs = append(errs, err)
		}
	}
	if p.writer != nil {
		if err := p.writer.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

var (
	// mu guards cur and lastOpenedRoot. It is only ever held for pointer swaps,
	// never across I/O, so a Logger call never blocks on a log write.
	mu               sync.RWMutex
	cur              *process
	lastOpenedHandle *Handle
	lastOpenedRoot   string

	// errSymlink reports that a log path resolved to a symbolic link or reparse
	// point; log files are never opened through one.
	errSymlink = errors.New("refusing to follow a symbolic link")
	// errNotRegular reports that a log path is not a regular file.
	errNotRegular = errors.New("not a regular file")
)

// discardLogger is the shared logger returned when logging is not configured or
// a context carries no logger. It is safe for concurrent use and drops every
// record.
var discardLogger = slog.New(slog.DiscardHandler)

// DefaultDir is the default log root: $PIGO_HOME/logs, or ~/.pigo/logs when
// PIGO_HOME is unset. It returns "" when no home directory is known. It never
// creates anything; only Configure does.
func DefaultDir() string {
	home := hostpath.DefaultDir()
	if home == "" {
		return ""
	}
	return filepath.Join(home, "logs")
}

// LevelFromString parses a level name ("debug", "info", "warn"/"warning",
// "error"). An empty string means info and reports ok. An unrecognized name
// reports info and ok=false so the caller can warn and fall back.
func LevelFromString(s string) (slog.Level, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return slog.LevelInfo, true
	case "debug":
		return slog.LevelDebug, true
	case "info":
		return slog.LevelInfo, true
	case "warn", "warning":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	default:
		return slog.LevelInfo, false
	}
}

// Configure installs the process's logging destination: it validates the root,
// creates <Dir>/p-<pid>-<startUnixNano>-r<reqSeq>/, takes the owner lock, writes
// owner.meta, starts the heartbeat and begins writing part-N.jsonl records.
//
// A previous configuration, if any, is closed after the new one is installed.
// Configure returns an error when the destination cannot be secured (a
// symlinked root, a directory that cannot be created or made 0700, a lock held
// by a live process); the caller decides whether to report it through
// diag.Diagf and continue without logs. On error the previous configuration is
// left untouched.
func Configure(opts Options) error {
	mu.Lock()
	defer mu.Unlock()
	p, err := start(opts)
	if err != nil {
		return err
	}
	old := cur
	cur = p
	if old != nil {
		_ = old.stop()
	}
	return nil
}

// ConfigureForTest installs a configuration scoped to one test and restores the
// previous configuration when the test finishes, closing the test's writer and
// releasing its owner lock. It fails if the test handle is nil.
//
// It mutates the package-level logger, so the calling test must not run in
// parallel with other tests that use the global logger; use WithLogger and
// FromContext for concurrency.
func ConfigureForTest(t TestCleanup, opts Options) error {
	if t == nil {
		return errors.New("logging: ConfigureForTest needs a test handle")
	}
	mu.Lock()
	prev := cur
	p, err := start(opts)
	if err != nil {
		mu.Unlock()
		return err
	}
	cur = p
	mu.Unlock()

	t.Cleanup(func() {
		mu.Lock()
		// Only restore over our own configuration: a later Configure in the
		// same test owns the state by then.
		if cur == p {
			cur = prev
		}
		mu.Unlock()
		_ = p.stop()
	})
	return nil
}

// Handle is an independent logging destination that does not touch the
// process-global configuration. It is used by the sub-agent RPC server so
// concurrent per-request log roots stay isolated.
type Handle struct {
	p *process
}

// Open creates an independent logging destination from opts. The returned
// logger writes only to this handle; callers must Close the handle to release
// its writer and owner lock.
func Open(opts Options) (*Handle, *slog.Logger, error) {
	p, err := start(opts)
	if err != nil {
		return nil, nil, err
	}
	h := &Handle{p: p}
	mu.Lock()
	lastOpenedHandle = h
	lastOpenedRoot = p.rootDir
	mu.Unlock()
	return h, slog.New(newJSONLHandler(p.writer, p.level, p.component)), nil
}

// LastOpenedRootDir returns the root of the most recently opened independent
// Handle. It exists for config helpers that need a default log root when no
// explicit path was supplied; the process-global RootDir remains untouched.
func LastOpenedRootDir() string {
	mu.RLock()
	defer mu.RUnlock()
	return lastOpenedRoot
}

// Close stops the independent destination. It is idempotent.
func (h *Handle) Close() error {
	if h == nil || h.p == nil {
		return nil
	}
	p := h.p
	h.p = nil
	mu.Lock()
	if lastOpenedHandle == h {
		lastOpenedHandle = nil
		lastOpenedRoot = ""
	}
	mu.Unlock()
	return p.stop()
}

// RootDir returns this handle's log root.
func (h *Handle) RootDir() string {
	if h == nil || h.p == nil {
		return ""
	}
	return h.p.rootDir
}

// ProcessDir returns this handle's per-request process directory.
func (h *Handle) ProcessDir() string {
	if h == nil || h.p == nil {
		return ""
	}
	return h.p.processDir
}

// Close shuts down the configured destination and returns the process to
// discard. The per-process directory and its logs stay on disk; releasing the
// owner lock is what makes them reclaimable. Close is idempotent and returns nil
// when logging was never configured. Loggers obtained before Close keep working
// as discard loggers.
func Close() error {
	mu.Lock()
	p := cur
	cur = nil
	mu.Unlock()
	if p == nil {
		return nil
	}
	return p.stop()
}

// RootDir returns the configured log root directory, or "" when logging is not
// configured.
func RootDir() string {
	mu.RLock()
	p := cur
	mu.RUnlock()
	if p == nil {
		return ""
	}
	return p.rootDir
}

// ProcessDir returns this process's configured log directory
// (…/p-<pid>-<startUnixNano>-r<reqSeq>), or "" when logging is not configured.
func ProcessDir() string {
	mu.RLock()
	p := cur
	mu.RUnlock()
	if p == nil {
		return ""
	}
	return p.processDir
}

// Logger returns a logger that stamps component into every record and writes to
// the configured destination. An empty component falls back to
// Options.Component. When logging is not configured — or after Close — it
// returns a discard logger, never nil.
func Logger(component string) *slog.Logger {
	mu.RLock()
	p := cur
	mu.RUnlock()
	if p == nil || p.writer == nil {
		return discardLogger
	}
	if component == "" {
		component = p.component
	}
	return slog.New(newJSONLHandler(p.writer, p.level, component))
}

// L returns the process root logger (Options.Component or none). It is a
// discard logger until Configure is called.
func L() *slog.Logger { return Logger("") }

// ctxLoggerKey is the private context key carrying a *slog.Logger.
type ctxLoggerKey struct{}

// WithLogger returns a context carrying l. Runtime, tool and agent code prefer
// this logger over the process-wide one, so concurrent work (and parallel tests)
// can log to its own destination without touching global state. A nil logger
// stores the discard logger.
func WithLogger(ctx context.Context, l *slog.Logger) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if l == nil {
		l = discardLogger
	}
	return context.WithValue(ctx, ctxLoggerKey{}, l)
}

// ctxLogger returns the logger stored in ctx, or nil when none is.
func ctxLogger(ctx context.Context) *slog.Logger {
	if ctx == nil {
		return nil
	}
	l, _ := ctx.Value(ctxLoggerKey{}).(*slog.Logger)
	return l
}

// FromContext returns the logger stored in ctx, or a discard logger when ctx
// carries none. It never returns nil.
func FromContext(ctx context.Context) *slog.Logger {
	if l := ctxLogger(ctx); l != nil {
		return l
	}
	return discardLogger
}

// Resolve returns the logger stored in ctx when there is one, and otherwise the
// process root logger (which is a discard logger until Configure). It is the
// usual entry point for code that wants "context logger first, then the
// process logger".
func Resolve(ctx context.Context) *slog.Logger {
	if l := ctxLogger(ctx); l != nil {
		return l
	}
	return L()
}

// start validates the root, creates the process directory, takes its owner lock
// and builds the writer. On failure nothing is left behind.
func start(opts Options) (*process, error) {
	root, err := ensureRootDir(opts.Dir)
	if err != nil {
		return nil, err
	}
	if _, cerr := cleanupDead(root, time.Minute, true); cerr != nil {
		// Cleanup is best-effort: a failed dead-owner sweep must not stop this
		// process from logging. Startup mode spares fresh peer directories.
	}
	reqSeq := opts.ReqSeq
	if reqSeq < 0 {
		reqSeq = 0
	}
	pid := os.Getpid()
	startTime := time.Now()
	processDir := ""
	for attempt := 0; attempt < 16; attempt++ {
		candidate := filepath.Join(root, processDirName(pid, startTime, reqSeq))
		err := os.Mkdir(candidate, dirPerm)
		if err == nil {
			processDir = candidate
			break
		}
		if os.IsExist(err) {
			// A leftover directory with the exact same name (a coarse clock and
			// a re-Configure in the same tick): advance the start timestamp by
			// one nanosecond so the name stays in the documented format.
			startTime = startTime.Add(time.Nanosecond)
			continue
		}
		return nil, fmt.Errorf("logging: create process dir: %w", err)
	}
	if processDir == "" {
		return nil, errors.New("logging: could not allocate a process log directory")
	}
	_ = os.Chmod(processDir, dirPerm)
	info, err := os.Lstat(processDir)
	if err != nil {
		_ = os.Remove(processDir)
		return nil, fmt.Errorf("logging: stat process dir: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		_ = os.Remove(processDir)
		return nil, fmt.Errorf("logging: process dir %s is not a real directory", processDir)
	}

	heartbeat := opts.HeartbeatInterval
	if heartbeat == 0 {
		heartbeat = DefaultHeartbeatInterval
	}
	own, err := startOwner(processDir, startTime, heartbeat)
	if err != nil {
		_ = os.RemoveAll(processDir)
		return nil, err
	}
	w := newWriter(processDir, opts.MaxBytes, opts.MaxFiles)
	return &process{
		rootDir:    root,
		processDir: processDir,
		writer:     w,
		owner:      own,
		level:      resolveLevel(opts.Level),
		component:  opts.Component,
	}, nil
}

// resolveLevel picks the effective level: the explicit leveler, else a valid
// PIGO_LOG_LEVEL, else info.
func resolveLevel(l slog.Leveler) slog.Leveler {
	if l != nil {
		return l
	}
	if env := os.Getenv(LogLevelEnv); env != "" {
		if lvl, ok := LevelFromString(env); ok {
			return lvl
		}
	}
	return slog.LevelInfo
}

// ensureRootDir validates or creates the log root: it must be a real directory
// (never a symlink) and is tightened to 0700. It returns the absolute path.
func ensureRootDir(dir string) (string, error) {
	if dir == "" {
		dir = DefaultDir()
		if dir == "" {
			return "", errors.New("logging: no log directory and no home directory")
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("logging: resolve log directory: %w", err)
	}
	if err := rejectSymlinkAncestors(abs); err != nil {
		return "", err
	}
	info, err := os.Lstat(abs)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("logging: log directory %s is a symlink", abs)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("logging: log path %s is not a directory", abs)
		}
	case os.IsNotExist(err):
		if err := os.MkdirAll(abs, dirPerm); err != nil {
			return "", fmt.Errorf("logging: create log directory: %w", err)
		}
		// Re-check: MkdirAll follows symlinks in intermediate components, and a
		// racing process could have swapped a link in.
		info, err = os.Lstat(abs)
		if err != nil {
			return "", fmt.Errorf("logging: stat log directory: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("logging: log directory %s is not a real directory", abs)
		}
	default:
		return "", fmt.Errorf("logging: stat log directory: %w", err)
	}
	if err := os.Chmod(abs, dirPerm); err != nil {
		return "", fmt.Errorf("logging: secure log directory %s: %w", abs, err)
	}
	return abs, nil
}

// rejectSymlinkAncestors checks every existing component of abs below the
// filesystem root and refuses symbolic links so MkdirAll cannot be redirected
// outside the intended log tree.
func rejectSymlinkAncestors(abs string) error {
	clean := filepath.Clean(abs)
	volume := filepath.VolumeName(clean)
	rest := strings.TrimPrefix(clean, volume)
	sep := string(filepath.Separator)
	parts := strings.Split(strings.TrimPrefix(rest, sep), sep)
	cur := volume + sep
	if volume == "" {
		cur = sep
	}
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("logging: stat %s: %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("logging: %s is a symlink", cur)
		}
	}
	return nil
}
