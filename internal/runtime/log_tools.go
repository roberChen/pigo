// This file implements the two read-only observability tools (tasks/spec-
// subagent-dispatch-reliability.md §3.9): log_read, which discovers and filters
// the structured JSONL logs written by internal/logging, and session_log, which
// reads one session's JSONL transcript through the bounded streaming scanner in
// internal/session.
//
// Both tools are read-only (ToolSafetyReadOnly), run in parallel with other
// tools, and never opt into the executor's transient retry loop. Every success
// path returns one valid JSON envelope as its text content; even a truncated
// result is assembled so the envelope (and every embedded record) is valid
// JSON. Errors (bad arguments, refused authorization, missing session) are
// returned as explicit Go errors, matching the other runtime tools.
package runtime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/logging"
	"github.com/roberChen/pigo/internal/redact"
	"github.com/roberChen/pigo/internal/session"
)

const (
	logReadDefaultLines    = 200
	logReadMinLines        = 1
	logReadMaxLines        = 2000
	logReadDefaultMaxScan  = int64(32 << 20)
	logReadMinMaxScan      = int64(1 << 20)
	logReadMaxMaxScan      = int64(64 << 20)
	logReadDefaultMaxBytes = 64 << 10
	logReadMinMaxBytes     = 1024
	logReadMaxMaxBytes     = 1 << 20

	sessionLogDefaultLimit    = 50
	sessionLogMinLimit        = 1
	sessionLogMaxLimit        = 200
	sessionLogDefaultMaxEntry = int64(256 << 10)
	sessionLogMinMaxEntry     = int64(1024)
	sessionLogMaxMaxEntry     = int64(1 << 20)
	sessionLogDefaultMaxScan  = int64(32 << 20)
	sessionLogMinMaxScan      = int64(1 << 20)
	sessionLogMaxMaxScan      = int64(64 << 20)
	sessionLogDefaultMaxBytes = 64 << 10
	sessionLogMinMaxBytes     = 1024
	sessionLogMaxMaxBytes     = 1 << 20
	logReadPreviewBytes       = 256
	logReadMaxMetaStringBytes = 256
	// logReadMaxDecodeBytes bounds how much of one log line log_read will read
	// into memory to decode its fields. Real records are capped at logging's
	// 64 KiB; a larger hand-written line (up to this bound) is still decoded so
	// filters and session authorization work, and is emitted as a bounded
	// wrapper. Anything larger is streamed into a digest and preview only.
	logReadMaxDecodeBytes        = int64(4 << 20)
	sessionLogMaxMetaFieldBytes  = 96
	sessionLogMaxMetaStringBytes = 128
)

// Snapshot enumeration bounds. A log root with an unbounded number of process
// directories, shard files or junk entries must not be able to make one
// log_read call enumerate and stat without limit (spec §3.9 DoS bound), so the
// snapshot reads root and process directories in fixed batches and stops at
// these limits, reporting snapshot_truncated/scan_truncated in meta. They are
// variables only so tests can lower them without creating thousands of files;
// production never changes them.
var (
	logSnapshotMaxDirs  = 4096 // root directory entries examined per snapshot
	logSnapshotMaxFiles = 4096 // process-directory entries examined per snapshot
)

const logSnapshotReadBatch = 256

// Errors returned when a log/session path is not a safe regular file. They are
// sentinels so callers can map them to tool-specific error text.
var (
	errLogPathSymlink    = errors.New("refusing to follow a symbolic link")
	errLogPathNotRegular = errors.New("not a regular file")
)

// LogReadTool exposes the structured runtime log directory to the model.
//
// LogDir overrides the log root (the run passes its configured LogDir here);
// when empty the tool uses this process's configured logging root
// (logging.RootDir()). It never falls back to logging.DefaultDir(): an
// unconfigured process errors instead of reading unrelated old process
// directories from the default home log dir. SessionDir overrides
// session.DefaultDir() for the descendant-lineage lookup used by scope=session.
type LogReadTool struct {
	LogDir     string
	SessionDir string
}

// Name implements AgentTool.
func (*LogReadTool) Name() string { return "log_read" }

// Description implements AgentTool.
func (*LogReadTool) Description() string {
	return "Read pigo's structured runtime logs (JSONL written by internal/logging). " +
		"Filters by minimum level, component and correlation fields (session_id, parent_session_id, job_id, " +
		"tool_call_id, subagent) and by an RFC3339 or unix since/until window. Returns a single JSON envelope " +
		"{\"meta\":...,\"records\":[...]} bounded by max_bytes and an aggregate max_scan_bytes budget. With " +
		"scope \"session\" (the default) only the current session and its descendant sub-agent sessions are " +
		"visible; a sessionless or /btw run has no session logs to read and gets an error."
}

// Schema implements AgentTool.
func (*LogReadTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "lines": {"type": "integer", "minimum": 1, "maximum": 2000, "default": 200},
    "min_level": {"type": "string", "enum": ["debug", "info", "warn", "error"], "default": "info"},
    "scope": {"type": "string", "enum": ["session", "all"], "default": "session"},
    "component": {"type": "string"},
    "session_id": {"type": "string"},
    "parent_session_id": {"type": "string"},
    "job_id": {"type": "string"},
    "tool_call_id": {"type": "string"},
    "subagent": {"type": "string"},
    "since": {"type": "string"},
    "until": {"type": "string"},
    "max_scan_bytes": {"type": "integer", "minimum": 1048576, "maximum": 67108864, "default": 33554432},
    "max_bytes": {"type": "integer", "minimum": 1024, "maximum": 1048576, "default": 65536}
  },
  "additionalProperties": false
}`)
}

// ExecutionMode implements AgentTool. Reading logs has no side effects.
func (*LogReadTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}

// Safety implements agentcore.ToolSafety.
func (*LogReadTool) Safety() agentcore.ToolSafetyClass { return agentcore.ToolSafetyReadOnly }

// Retryable implements agentcore.ToolRetryPolicy: a read-only snapshot must not
// be retried by the executor.
func (*LogReadTool) Retryable() bool { return false }

// logReadArgs is the decoded argument shape for log_read.
type logReadArgs struct {
	Lines           *int    `json:"lines"`
	MinLevel        *string `json:"min_level"`
	Scope           *string `json:"scope"`
	Component       *string `json:"component"`
	SessionID       *string `json:"session_id"`
	ParentSessionID *string `json:"parent_session_id"`
	JobID           *string `json:"job_id"`
	ToolCallID      *string `json:"tool_call_id"`
	Subagent        *string `json:"subagent"`
	Since           *string `json:"since"`
	Until           *string `json:"until"`
	MaxScanBytes    *int64  `json:"max_scan_bytes"`
	MaxBytes        *int64  `json:"max_bytes"`
}

// logReadMeta is the envelope metadata of log_read.
type logReadMeta struct {
	LogDir             string `json:"log_dir"`
	Returned           int    `json:"returned"`
	Matched            int    `json:"matched"`
	Truncated          bool   `json:"truncated"`
	ScanTruncated      bool   `json:"scan_truncated"`
	SnapshotTruncated  bool   `json:"snapshot_truncated,omitempty"`
	PartialTailSkipped bool   `json:"partial_tail_skipped"`
	RecordsSkipped     int    `json:"records_skipped"`
	TimeMin            string `json:"time_min"`
	TimeMax            string `json:"time_max"`
	BytesScanned       int64  `json:"bytes_scanned,omitempty"`
	FilesScanned       int    `json:"files_scanned,omitempty"`
}

// logLineWrapper is the safe JSON form of a corrupt or oversized log line.
type logLineWrapper struct {
	Truncated bool   `json:"truncated"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
	Preview   string `json:"preview"`
}

// logSortKey orders records by time, pid and seq (spec §3.9).
type logSortKey struct {
	at  time.Time
	pid int64
	seq int64
	ord int
}

func lessLogKey(a, b logSortKey) bool {
	if !a.at.Equal(b.at) {
		return a.at.Before(b.at)
	}
	if a.pid != b.pid {
		return a.pid < b.pid
	}
	if a.seq != b.seq {
		return a.seq < b.seq
	}
	return a.ord < b.ord
}

// logReadRecord is a matched record ready for output.
type logReadRecord struct {
	key     logSortKey
	out     json.RawMessage
	timeStr string
	wrapped bool
}

// logReadScan is the accumulated bounded scan of every log shard.
type logReadScan struct {
	kept               []logReadRecord
	matched            int
	scanTruncated      bool
	partialTailSkipped bool
	recordsSkipped     int
	bytesScanned       int64
	filesScanned       int
	hadWrapped         bool
}

// Execute implements AgentTool.
func (t *LogReadTool) Execute(ctx context.Context, _ string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return agentcore.AgentToolResult{}, err
	}
	var a logReadArgs
	if len(bytes.TrimSpace(args)) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return agentcore.AgentToolResult{}, fmt.Errorf("log_read: decode args: %w", err)
		}
	}

	lines := logReadDefaultLines
	if a.Lines != nil {
		lines = *a.Lines
	}
	if lines < logReadMinLines || lines > logReadMaxLines {
		return agentcore.AgentToolResult{}, fmt.Errorf("log_read: lines must be between %d and %d (got %d)", logReadMinLines, logReadMaxLines, lines)
	}
	minLevel := "info"
	if a.MinLevel != nil && strings.TrimSpace(*a.MinLevel) != "" {
		minLevel = strings.ToLower(strings.TrimSpace(*a.MinLevel))
	}
	minRank, ok := logLevelRankOf(minLevel)
	if !ok {
		return agentcore.AgentToolResult{}, fmt.Errorf("log_read: unknown min_level %q (want debug, info, warn or error)", minLevel)
	}
	scope := "session"
	if a.Scope != nil && strings.TrimSpace(*a.Scope) != "" {
		scope = strings.ToLower(strings.TrimSpace(*a.Scope))
	}
	if scope != "session" && scope != "all" {
		return agentcore.AgentToolResult{}, fmt.Errorf("log_read: unknown scope %q (want session or all)", scope)
	}
	maxScan := logReadDefaultMaxScan
	if a.MaxScanBytes != nil {
		maxScan = *a.MaxScanBytes
	}
	if maxScan < logReadMinMaxScan || maxScan > logReadMaxMaxScan {
		return agentcore.AgentToolResult{}, fmt.Errorf("log_read: max_scan_bytes must be between %d and %d (got %d)", logReadMinMaxScan, logReadMaxMaxScan, maxScan)
	}
	maxBytes := int64(logReadDefaultMaxBytes)
	if a.MaxBytes != nil {
		maxBytes = *a.MaxBytes
	}
	if maxBytes < logReadMinMaxBytes || maxBytes > logReadMaxMaxBytes {
		return agentcore.AgentToolResult{}, fmt.Errorf("log_read: max_bytes must be between %d and %d (got %d)", logReadMinMaxBytes, logReadMaxMaxBytes, maxBytes)
	}
	since, err := parseFlexibleTime(derefString(a.Since))
	if err != nil {
		return agentcore.AgentToolResult{}, fmt.Errorf("log_read: since: %w", err)
	}
	until, err := parseFlexibleTime(derefString(a.Until))
	if err != nil {
		return agentcore.AgentToolResult{}, fmt.Errorf("log_read: until: %w", err)
	}
	if !since.IsZero() && !until.IsZero() && since.After(until) {
		return agentcore.AgentToolResult{}, fmt.Errorf("log_read: since %s is after until %s", since.Format(time.RFC3339Nano), until.Format(time.RFC3339Nano))
	}

	current := agentcore.SessionIDFromContext(ctx)
	sessionFilter := strings.TrimSpace(derefString(a.SessionID))
	lineage := map[string]bool{}
	switch scope {
	case "session":
		if current == "" {
			return agentcore.AgentToolResult{}, fmt.Errorf("log_read: no session context: a sessionless or /btw run cannot read session logs; use scope \"all\" for global operational logs")
		}
		lineage = sessionDescendantSet(current, t.sessionStoreDir())
		if sessionFilter != "" && !lineage[sessionFilter] {
			return agentcore.AgentToolResult{}, fmt.Errorf("log_read: session %q is not the current session or one of its descendant sub-agent sessions", sessionFilter)
		}
	case "all":
		if current == "" && sessionFilter != "" {
			return agentcore.AgentToolResult{}, fmt.Errorf("log_read: no session context: cannot verify lineage for session %q", sessionFilter)
		}
	}

	root, err := t.resolveLogRoot()
	if err != nil {
		return agentcore.AgentToolResult{}, err
	}
	files, snapshotTruncated, err := snapshotLogFiles(root)
	if err != nil {
		return agentcore.AgentToolResult{}, err
	}
	filters := logFilters{
		minRank:         minRank,
		component:       strings.TrimSpace(derefString(a.Component)),
		sessionID:       sessionFilter,
		parentSessionID: strings.TrimSpace(derefString(a.ParentSessionID)),
		jobID:           strings.TrimSpace(derefString(a.JobID)),
		toolCallID:      strings.TrimSpace(derefString(a.ToolCallID)),
		subagent:        strings.TrimSpace(derefString(a.Subagent)),
		since:           since,
		until:           until,
		scope:           scope,
		current:         current,
		lineage:         lineage,
	}
	filters.hasFieldFilter = filters.component != "" || filters.sessionID != "" || filters.parentSessionID != "" ||
		filters.jobID != "" || filters.toolCallID != "" || filters.subagent != "" || !since.IsZero() || !until.IsZero()

	scan, err := scanLogFiles(ctx, root, files, filters, lines, int(maxBytes), maxScan)
	if err != nil {
		return agentcore.AgentToolResult{}, err
	}
	if snapshotTruncated {
		// The directory walk stopped at its enumeration bound before every
		// shard was seen: the result is truncated even if the byte budget was
		// not reached.
		scan.scanTruncated = true
	}

	meta := logReadMeta{
		LogDir:             clipUTF8(root, logReadMaxMetaStringBytes),
		Matched:            scan.matched,
		Truncated:          scan.scanTruncated || scan.partialTailSkipped || scan.hadWrapped || scan.matched > len(scan.kept),
		ScanTruncated:      scan.scanTruncated,
		SnapshotTruncated:  snapshotTruncated,
		PartialTailSkipped: scan.partialTailSkipped,
		RecordsSkipped:     scan.recordsSkipped,
		BytesScanned:       scan.bytesScanned,
		FilesScanned:       scan.filesScanned,
	}
	records := make([]json.RawMessage, len(scan.kept))
	times := make([]string, len(scan.kept))
	for i := range scan.kept {
		records[i] = scan.kept[i].out
		times[i] = scan.kept[i].timeStr
	}
	data, finalMeta := buildLogReadEnvelope(meta, records, times, int(maxBytes))
	_ = finalMeta
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(string(data))},
		Details: finalMeta,
	}, nil
}

// resolveLogRoot picks the log root: an explicit LogDir (the run wiring or a
// test/tool pointing at a specific directory), then this process's configured
// logging root. It deliberately does NOT fall back to logging.DefaultDir():
// silence about the root (an unconfigured process, e.g. ACP/serve bootstrapping
// that skipped Configure) must fail loudly instead of reading whatever old
// process directories happen to sit in ~/.pigo/logs or $PIGO_HOME/logs.
func (t *LogReadTool) resolveLogRoot() (string, error) {
	if d := strings.TrimSpace(t.LogDir); d != "" {
		return d, nil
	}
	if d := logging.RootDir(); d != "" {
		return d, nil
	}
	return "", errors.New("log_read: no log directory configured for this process and no LogDir was provided: logging is not configured (logging.Configure) and the default home log directory is not read implicitly; pass LogDir explicitly if you mean to inspect a directory")
}

func (t *LogReadTool) sessionStoreDir() string {
	if d := strings.TrimSpace(t.SessionDir); d != "" {
		return d
	}
	return session.DefaultDir()
}

// logFilters is the compiled filter set for one log_read call.
type logFilters struct {
	minRank         int
	component       string
	sessionID       string
	parentSessionID string
	jobID           string
	toolCallID      string
	subagent        string
	since           time.Time
	until           time.Time
	scope           string
	current         string
	lineage         map[string]bool
	hasFieldFilter  bool
}

// acceptsUnattributed reports whether a corrupt or huge line without decodable
// fields may be returned as a safe wrapper. Under scope=session it never may
// (lineage cannot be proven); with field/time filters active it never may
// (filters cannot be verified). A sessionless scope=all may see such global
// lines because they carry no session evidence; a session-bound scope=all may
// see global operational logs too.
func (f logFilters) acceptsUnattributed() bool {
	if f.hasFieldFilter {
		return false
	}
	if f.scope == "session" {
		return false
	}
	return true
}

// logFile is one part-N.jsonl file in the snapshot.
type logFile struct {
	path string
	// rel is the slash-separated path relative to the log root, used to open
	// the shard from an anchored directory descriptor so a symlinked process
	// directory cannot redirect the read outside the validated root.
	rel   string
	size  int64
	pid   int64
	start int64
	req   int
	part  int
}

// snapshotLogFiles snapshots the list and sizes of every part file under root,
// in chronological order (process start, pid, reqSeq, part). A missing root is
// an empty snapshot; a symlinked/non-directory root is refused.
//
// Enumeration is bounded (logSnapshotMaxDirs root entries, logSnapshotMaxFiles
// process-directory entries) and reads directories in fixed batches so a log
// root full of empty shards or junk entries cannot make one call enumerate
// without limit. truncated reports that a bound was reached; the caller marks
// the result scan_truncated.
func snapshotLogFiles(rootDir string) ([]logFile, bool, error) {
	root, err := openLogRootDir(rootDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer root.Close()

	truncated := false
	entries, rootTruncated, err := readDirBounded(root, ".", logSnapshotMaxDirs)
	if err != nil {
		return nil, false, fmt.Errorf("log_read: read log directory %s: %w", rootDir, err)
	}
	if rootTruncated {
		truncated = true
	}
	var files []logFile
	filesExamined := 0
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "p-") {
			continue
		}
		pid, start, req, ok := parseProcessDirName(e.Name())
		if !ok {
			continue
		}
		dirRel := e.Name()
		di, err := root.Lstat(dirRel)
		if err != nil || di.Mode()&os.ModeSymlink != 0 || !di.IsDir() {
			continue
		}
		remaining := logSnapshotMaxFiles - filesExamined
		if remaining <= 0 {
			truncated = true
			break
		}
		parts, partTruncated, err := readDirBounded(root, dirRel, remaining)
		if err != nil {
			continue
		}
		filesExamined += len(parts)
		if partTruncated {
			truncated = true
		}
		dirPath := filepath.Join(rootDir, dirRel)
		for _, pe := range parts {
			n, ok := parseLogPartName(pe.Name())
			if !ok {
				continue
			}
			rel := dirRel + "/" + pe.Name()
			pi, err := root.Lstat(rel)
			if err != nil || pi.Mode()&os.ModeSymlink != 0 || !pi.Mode().IsRegular() {
				continue
			}
			p := filepath.Join(dirPath, pe.Name())
			files = append(files, logFile{path: p, rel: rel, size: pi.Size(), pid: pid, start: start, req: req, part: n})
		}
		if partTruncated {
			// The process-directory entry budget is exhausted; stop before
			// touching further directories.
			break
		}
	}
	sort.Slice(files, func(i, j int) bool {
		a, b := files[i], files[j]
		if a.start != b.start {
			return a.start < b.start
		}
		if a.pid != b.pid {
			return a.pid < b.pid
		}
		if a.req != b.req {
			return a.req < b.req
		}
		if a.part != b.part {
			return a.part < b.part
		}
		return a.path < b.path
	})
	return files, truncated, nil
}

// readDirBounded lists at most limit entries of the directory rel under root,
// reading in fixed batches so a directory with an unbounded number of entries
// cannot be materialized in one allocation. truncated reports that more entries
// exist beyond limit.
func readDirBounded(root *os.Root, rel string, limit int) (entries []os.DirEntry, truncated bool, err error) {
	if limit < 0 {
		limit = 0
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	for {
		remaining := limit - len(entries)
		if remaining <= 0 {
			// Probe once to tell "exactly at the limit" from "more remain".
			extra, rerr := f.ReadDir(1)
			if len(extra) > 0 {
				truncated = true
			}
			if rerr != nil && rerr != io.EOF {
				return entries, truncated, rerr
			}
			return entries, truncated, nil
		}
		n := remaining
		if n > logSnapshotReadBatch {
			n = logSnapshotReadBatch
		}
		part, rerr := f.ReadDir(n)
		entries = append(entries, part...)
		if rerr == io.EOF {
			return entries, false, nil
		}
		if rerr != nil {
			return entries, false, rerr
		}
	}
}

// openLogRootDir validates the log root (a real directory, never a symlink)
// and opens it as an os.Root so every shard open is relative to an anchored
// directory descriptor. The opened directory is compared with the pre-open
// Lstat so a swap during the open is refused.
func openLogRootDir(rootDir string) (*os.Root, error) {
	info, err := os.Lstat(rootDir)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("log_read: log directory %s is a symbolic link", rootDir)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("log_read: log path %s is not a directory", rootDir)
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, err
		}
		return nil, fmt.Errorf("log_read: open log directory %s: %w", rootDir, err)
	}
	st, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("log_read: stat log directory %s: %w", rootDir, err)
	}
	if !st.IsDir() || !os.SameFile(info, st) {
		_ = root.Close()
		return nil, fmt.Errorf("log_read: log directory %s changed while opening", rootDir)
	}
	return root, nil
}

// openRegularInRoot opens rel under an anchored root as a regular file without
// following a symbolic link in the final component. os.Root opens relative
// paths component by component with openat(O_NOFOLLOW) on unix and
// O_NOFOLLOW_ANY on Windows, so a symlink cannot escape the root; the pre-open
// Lstat refuses a symlink final component, the fstat refuses a non-regular
// descriptor, and the post-open Lstat + os.SameFile check refuses a path whose
// final component was swapped for a symlink (or another file) while the open
// was in flight.
func openRegularInRoot(root *os.Root, rel, display string) (*os.File, error) {
	rel = filepath.ToSlash(rel)
	// No component of the relative path may be a symlink: the final component
	// is checked below, intermediate directories here. os.Root itself refuses
	// escapes outside the root, and this refuses even an in-root symlinked
	// process directory swapped in after the snapshot.
	if parts := strings.Split(rel, "/"); len(parts) > 1 {
		for i := 0; i < len(parts)-1; i++ {
			prefix := strings.Join(parts[:i+1], "/")
			di, derr := root.Lstat(prefix)
			if derr != nil {
				return nil, derr
			}
			if di.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("%s: %w", display, errLogPathSymlink)
			}
			if !di.IsDir() {
				return nil, fmt.Errorf("%s: %w", display, errLogPathNotRegular)
			}
		}
	}
	before, err := root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if before.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s: %w", display, errLogPathSymlink)
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %w", display, errLogPathNotRegular)
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%s: %w", display, errLogPathNotRegular)
	}
	after, err := root.Lstat(rel)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if after.Mode()&os.ModeSymlink != 0 {
		_ = f.Close()
		return nil, fmt.Errorf("%s: %w", display, errLogPathSymlink)
	}
	if !after.Mode().IsRegular() || !os.SameFile(after, st) {
		_ = f.Close()
		return nil, fmt.Errorf("%s: changed while opening: %w", display, errLogPathNotRegular)
	}
	return f, nil
}

// openRegularNoFollow opens path as a regular file without following a symlink
// in its final component, using the same anchored-root and identity checks as
// openRegularInRoot.
func openRegularNoFollow(path string) (*os.File, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return openRegularInRoot(root, filepath.Base(path), path)
}

// parseProcessDirName parses p-<pid>-<startUnixNano>-r<reqSeq>.
func parseProcessDirName(name string) (pid, start int64, req int, ok bool) {
	if !strings.HasPrefix(name, "p-") {
		return 0, 0, 0, false
	}
	parts := strings.Split(name[2:], "-")
	if len(parts) != 3 || !strings.HasPrefix(parts[2], "r") {
		return 0, 0, 0, false
	}
	pid, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, 0, 0, false
	}
	start, err = strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return 0, 0, 0, false
	}
	req, err = strconv.Atoi(parts[2][1:])
	if err != nil || req < 0 {
		return 0, 0, 0, false
	}
	return pid, start, req, true
}

// parseLogPartName parses part-<N>.jsonl (N > 0).
func parseLogPartName(name string) (int, bool) {
	if !strings.HasPrefix(name, logging.PartFilePrefix) || !strings.HasSuffix(name, logging.PartFileSuffix) {
		return 0, false
	}
	mid := name[len(logging.PartFilePrefix) : len(name)-len(logging.PartFileSuffix)]
	if mid == "" {
		return 0, false
	}
	n, err := strconv.Atoi(mid)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// logLine is one physical log line read by readLogLine.
type logLine struct {
	raw       []byte
	bytes     int64
	oversized bool
	sha       string
	preview   string
	complete  bool
	consumed  int64
}

// readLogLine reads one physical line in fixed chunks. Content up to allocCap
// is retained (for decoding); past that the buffer is dropped and the line is
// streamed into a SHA-256 and a bounded preview, so an oversized line never
// allocates its full length.
func readLogLine(br *bufio.Reader, allocCap int64, previewCap int) (logLine, error) {
	var out logLine
	var buf []byte
	var preview []byte
	var h hash.Hash
	gotNewline := false
	for !gotNewline {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 {
			out.consumed += int64(len(frag))
			content := frag
			if frag[len(frag)-1] == '\n' {
				gotNewline = true
				content = frag[:len(frag)-1]
				if len(content) > 0 && content[len(content)-1] == '\r' {
					content = content[:len(content)-1]
				}
			}
			if len(preview) < previewCap {
				take := previewCap - len(preview)
				if take > len(content) {
					take = len(content)
				}
				preview = append(preview, content[:take]...)
			}
			if !out.oversized {
				if out.bytes+int64(len(content)) <= allocCap {
					buf = append(buf, content...)
					out.bytes += int64(len(content))
				} else {
					h = sha256.New()
					h.Write(buf)
					h.Write(content)
					buf = nil
					out.oversized = true
					out.bytes += int64(len(content))
				}
			} else {
				if h == nil {
					h = sha256.New()
				}
				h.Write(content)
				out.bytes += int64(len(content))
			}
		}
		switch err {
		case nil:
		case bufio.ErrBufferFull:
			continue
		case io.EOF:
			out.complete = false
			out.preview = string(preview)
			if out.consumed == 0 {
				return out, nil
			}
			return out, nil
		default:
			return out, err
		}
	}
	out.complete = true
	if out.oversized {
		if h == nil {
			h = sha256.New()
		}
		out.sha = hex.EncodeToString(h.Sum(nil))
		out.preview = string(preview)
	} else {
		out.raw = buf
	}
	return out, nil
}

// scanLogFiles scans the snapshot under an aggregate byte budget, filters
// records and keeps the newest `lines` matching records in (time,pid,seq)
// order. Files are opened relative to an anchored root descriptor for rootDir
// so a part path cannot be redirected through a symlinked process directory.
func scanLogFiles(ctx context.Context, rootDir string, files []logFile, filters logFilters, lines, maxBytes int, maxScanBytes int64) (logReadScan, error) {
	var scan logReadScan
	var root *os.Root
	if len(files) > 0 {
		r, err := openLogRootDir(rootDir)
		if err != nil {
			if os.IsNotExist(err) {
				return scan, nil
			}
			return scan, err
		}
		defer r.Close()
		root = r
	}
	remaining := maxScanBytes
	allocCap := int64(maxBytes)
	if allocCap < logReadMaxDecodeBytes {
		allocCap = logReadMaxDecodeBytes
	}
	stopAll := false
	for _, file := range files {
		if stopAll {
			break
		}
		if err := ctx.Err(); err != nil {
			return scan, err
		}
		if file.size <= 0 {
			continue
		}
		if remaining <= 0 {
			scan.scanTruncated = true
			scan.recordsSkipped++
			break
		}
		readLen := file.size
		budgetLimited := false
		if remaining < readLen {
			readLen = remaining
			budgetLimited = true
		}
		f, err := openLogPartFile(root, file)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return scan, err
		}
		scan.filesScanned++
		br := bufio.NewReaderSize(io.NewSectionReader(f, 0, readLen), session.ScanChunkBytes)
		for {
			if err := ctx.Err(); err != nil {
				_ = f.Close()
				return scan, err
			}
			line, err := readLogLine(br, allocCap, logReadPreviewBytes)
			if err != nil {
				_ = f.Close()
				return scan, fmt.Errorf("log_read: read %s: %w", file.path, err)
			}
			if line.consumed == 0 {
				break
			}
			scan.bytesScanned += line.consumed
			remaining -= line.consumed
			if remaining < 0 {
				remaining = 0
			}
			if !line.complete {
				if budgetLimited {
					scan.scanTruncated = true
					scan.recordsSkipped++
					stopAll = true
				} else {
					scan.partialTailSkipped = true
					scan.recordsSkipped++
				}
				break
			}
			if !line.oversized && len(bytes.TrimSpace(line.raw)) == 0 {
				continue
			}
			rec, ok := buildLogReadRecord(line, filters, maxBytes)
			if !ok {
				continue
			}
			scan.kept = insertLogRecord(scan.kept, rec, lines)
			scan.matched++
			if rec.wrapped {
				scan.hadWrapped = true
			}
		}
		_ = f.Close()
		if budgetLimited && readLen < file.size {
			// The budget ended at a line boundary (a mid-line cut is handled
			// above); there is more data in this shard we did not read.
			scan.scanTruncated = true
			scan.recordsSkipped++
			stopAll = true
		}
	}
	return scan, nil
}

// insertLogRecord inserts rec into the ascending kept slice and retains only
// the largest lines entries (the newest records).
func insertLogRecord(kept []logReadRecord, rec logReadRecord, max int) []logReadRecord {
	if max <= 0 {
		return kept
	}
	rec.key.ord = len(kept) // stable tie-break before insertion
	idx := sort.Search(len(kept), func(i int) bool {
		return lessLogKey(rec.key, kept[i].key)
	})
	kept = append(kept, logReadRecord{})
	copy(kept[idx+1:], kept[idx:])
	kept[idx] = rec
	if len(kept) > max {
		copy(kept, kept[1:])
		kept = kept[:max]
	}
	return kept
}

// buildLogReadRecord turns one physical log line into an output record, or
// reports false when a filter or the scope authorization excludes it.
func buildLogReadRecord(line logLine, filters logFilters, maxBytes int) (logReadRecord, bool) {
	var m map[string]any
	decoded := false
	if !line.oversized {
		dec := json.NewDecoder(bytes.NewReader(line.raw))
		dec.UseNumber()
		var obj map[string]any
		if err := dec.Decode(&obj); err == nil && obj != nil {
			var extra any
			if err2 := dec.Decode(&extra); err2 == io.EOF {
				m = obj
				decoded = true
			}
		}
	}
	if !decoded {
		if !filters.acceptsUnattributed() {
			return logReadRecord{}, false
		}
		sha := line.sha
		if sha == "" {
			sum := sha256.Sum256(line.raw)
			sha = hex.EncodeToString(sum[:])
		}
		preview := line.preview
		if preview == "" && len(line.raw) > 0 {
			preview = previewOf(line.raw, logReadPreviewBytes)
		}
		out, err := json.Marshal(logLineWrapper{
			Truncated: true,
			Bytes:     line.bytes,
			SHA256:    sha,
			Preview:   clipUTF8(redact.Redact(preview), logReadPreviewBytes),
		})
		if err != nil {
			return logReadRecord{}, false
		}
		return logReadRecord{out: out, wrapped: true}, true
	}
	if !matchLogRecord(m, filters) {
		return logReadRecord{}, false
	}
	key := logSortKey{
		at:  logRecordTime(m),
		pid: logValueInt64(m, "pid"),
		seq: logValueInt64(m, "seq"),
	}
	timeStr := ""
	if !key.at.IsZero() {
		timeStr = key.at.UTC().Format(time.RFC3339Nano)
	}
	if line.bytes > int64(maxBytes) || line.oversized {
		sum := sha256.Sum256(line.raw)
		out, err := json.Marshal(logLineWrapper{
			Truncated: true,
			Bytes:     line.bytes,
			SHA256:    hex.EncodeToString(sum[:]),
			Preview:   clipUTF8(redact.Redact(previewOf(line.raw, logReadPreviewBytes)), logReadPreviewBytes),
		})
		if err != nil {
			return logReadRecord{}, false
		}
		return logReadRecord{key: key, out: out, timeStr: timeStr, wrapped: true}, true
	}
	red := redactJSONValue(m)
	out, err := json.Marshal(red)
	if err != nil {
		sum := sha256.Sum256(line.raw)
		fallback, ferr := json.Marshal(logLineWrapper{
			Truncated: true,
			Bytes:     line.bytes,
			SHA256:    hex.EncodeToString(sum[:]),
			Preview:   clipUTF8(redact.Redact(previewOf(line.raw, logReadPreviewBytes)), logReadPreviewBytes),
		})
		if ferr != nil {
			return logReadRecord{}, false
		}
		return logReadRecord{key: key, out: fallback, timeStr: timeStr, wrapped: true}, true
	}
	return logReadRecord{key: key, out: out, timeStr: timeStr}, true
}

// matchLogRecord applies the level, field, time and scope filters.
func matchLogRecord(m map[string]any, f logFilters) bool {
	if logLevelRank(logValueString(m, "level")) < f.minRank {
		return false
	}
	if f.component != "" && logValueString(m, "component") != f.component {
		return false
	}
	if f.sessionID != "" && logValueString(m, "session_id") != f.sessionID {
		return false
	}
	if f.parentSessionID != "" && logValueString(m, "parent_session_id") != f.parentSessionID {
		return false
	}
	if f.jobID != "" && logValueString(m, "job_id") != f.jobID {
		return false
	}
	if f.toolCallID != "" && logValueString(m, "tool_call_id") != f.toolCallID {
		return false
	}
	if f.subagent != "" && logValueString(m, "subagent") != f.subagent {
		return false
	}
	if !f.since.IsZero() || !f.until.IsZero() {
		t := logRecordTime(m)
		if t.IsZero() {
			return false
		}
		if !f.since.IsZero() && t.Before(f.since) {
			return false
		}
		if !f.until.IsZero() && t.After(f.until) {
			return false
		}
	}
	switch f.scope {
	case "session":
		return recordMatchesLineage(m, f.lineage)
	case "all":
		if f.current == "" {
			// A sessionless run may read global operational logs, but must not
			// read records that identify a session.
			return !recordHasSessionFields(m)
		}
	}
	return true
}

// recordMatchesLineage reports whether m was emitted by the current session or
// a descendant sub-agent session. A record that names its own session is
// admitted only when that session is in lineage: a /fork or /clone top-level
// session records its source in parent_session_id, so checking only the
// parent/child fields would leak its records into the source session's scope.
// Records without a session_id (events a sessionless subsystem emits about a
// child) still match through parent_session_id/child_session_id.
func recordMatchesLineage(m map[string]any, lineage map[string]bool) bool {
	if sid := logValueString(m, "session_id"); sid != "" {
		return lineage[sid]
	}
	for _, key := range []string{"parent_session_id", "child_session_id"} {
		if id := logValueString(m, key); id != "" && lineage[id] {
			return true
		}
	}
	return false
}

// recordHasSessionFields reports whether m carries any session identifier.
func recordHasSessionFields(m map[string]any) bool {
	for _, key := range []string{"session_id", "parent_session_id", "child_session_id"} {
		if logValueString(m, key) != "" {
			return true
		}
	}
	return false
}

// openLogPartFile opens one snapshot shard from the anchored log root without
// following symlinks (openat O_NOFOLLOW / Windows O_NOFOLLOW_ANY through
// os.Root) and refuses non-regular files. The pre-open Lstat, post-open fstat
// and post-open Lstat + os.SameFile identity check close the symlink TOCTOU
// window: a symlink swapped in for the shard after the snapshot is refused
// instead of read.
func openLogPartFile(root *os.Root, file logFile) (*os.File, error) {
	if root == nil {
		return nil, fmt.Errorf("%s: %w", file.path, errLogPathNotRegular)
	}
	rel := file.rel
	if rel == "" {
		// Defensive: a logFile built without rel falls back to its base name
		// under the root's process directory is impossible to anchor, so refuse.
		return nil, fmt.Errorf("%s: cannot open a shard without a root-relative path", file.path)
	}
	return openRegularInRoot(root, rel, file.path)
}

// buildLogReadEnvelope assembles {"meta":...,"records":[...]} within maxBytes,
// dropping the oldest records (and updating meta) until it fits.
func buildLogReadEnvelope(meta logReadMeta, records []json.RawMessage, times []string, maxBytes int) ([]byte, logReadMeta) {
	if maxBytes < logReadMinMaxBytes {
		maxBytes = logReadMinMaxBytes
	}
	meta.LogDir = clipUTF8(meta.LogDir, logReadMaxMetaStringBytes)
	baseTruncated := meta.Truncated
	start := 0
	totalRecBytes := 0
	for _, r := range records {
		totalRecBytes += len(r)
	}
	for {
		m := meta
		m.Returned = len(records) - start
		m.Truncated = baseTruncated || start > 0
		if start < len(records) {
			for i := start; i < len(records); i++ {
				if times[i] != "" {
					m.TimeMin = times[i]
					break
				}
			}
			for i := len(records) - 1; i >= start; i-- {
				if times[i] != "" {
					m.TimeMax = times[i]
					break
				}
			}
		}
		if m.TimeMin == "" {
			m.TimeMax = ""
		}
		mj, _ := json.Marshal(m)
		// Size of {"meta":<mj>,"records":[...]} with the remaining records.
		size := len(`{"meta":`) + len(mj) + len(`,"records":[`)
		if n := len(records) - start; n > 1 {
			size += n - 1
		}
		rem := totalRecBytes
		size += rem + len(`]}`)
		if size <= maxBytes || start >= len(records) {
			return marshalLogReadEnvelope(m, records[start:]), m
		}
		totalRecBytes -= len(records[start])
		start++
	}
}

func marshalLogReadEnvelope(meta logReadMeta, records []json.RawMessage) []byte {
	mj, _ := json.Marshal(meta)
	buf := make([]byte, 0, len(mj)+len(records)*8+32)
	buf = append(buf, `{"meta":`...)
	buf = append(buf, mj...)
	buf = append(buf, `,"records":[`...)
	for i, r := range records {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, r...)
	}
	buf = append(buf, `]}`...)
	return buf
}

// logLevelRankOf maps a level name to its rank; ok is false for an unknown
// name. "warning" is accepted as an alias of "warn".
func logLevelRankOf(name string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "debug":
		return 0, true
	case "", "info":
		return 1, true
	case "warn", "warning":
		return 2, true
	case "error":
		return 3, true
	default:
		return 0, false
	}
}

// logLevelRank maps a record's level string to a rank; unknown levels are
// treated as info so they are not silently lost.
func logLevelRank(name string) int {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "debug":
		return 0
	case "", "info":
		return 1
	case "warn", "warning":
		return 2
	case "error", "fatal", "panic":
		return 3
	default:
		return 1
	}
}

// parseFlexibleTime accepts RFC3339/RFC3339Nano, a few unambiguous local
// layouts, unix seconds/milliseconds, and fractional unix seconds.
func parseFlexibleTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n >= 1_000_000_000_000 || n <= -1_000_000_000_000 {
			return time.UnixMilli(n), nil
		}
		return time.Unix(n, 0), nil
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		sec := int64(f)
		nsec := int64((f - float64(sec)) * float64(time.Second))
		return time.Unix(sec, nsec), nil
	}
	return time.Time{}, fmt.Errorf("cannot parse time %q (use RFC3339 or a unix timestamp)", s)
}

// logRecordTime extracts the record's time field.
func logRecordTime(m map[string]any) time.Time {
	v, ok := m["time"]
	if !ok {
		return time.Time{}
	}
	switch x := v.(type) {
	case string:
		if t, err := parseFlexibleTime(x); err == nil {
			return t
		}
	case json.Number:
		if t, err := parseFlexibleTime(x.String()); err == nil {
			return t
		}
	case float64:
		if t, err := parseFlexibleTime(strconv.FormatFloat(x, 'f', -1, 64)); err == nil {
			return t
		}
	}
	return time.Time{}
}

func logValueString(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		return ""
	}
}

func logValueInt64(m map[string]any, key string) int64 {
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		if f, err := x.Float64(); err == nil {
			return int64(f)
		}
	case float64:
		return int64(x)
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
			return n
		}
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

// redactJSONValue recursively redacts every string value in a decoded JSON
// value, leaving numbers, booleans and null intact. A string under a
// credential-named key is masked wholesale even when its bare value would not
// match a standalone credential pattern (the context is what makes it secret).
func redactJSONValue(v any) any {
	return redactJSONValueKey("", v)
}

func redactJSONValueKey(key string, v any) any {
	switch x := v.(type) {
	case string:
		if sensitiveJSONKey(key) {
			return redact.Placeholder
		}
		return redact.Redact(x)
	case []any:
		for i := range x {
			x[i] = redactJSONValueKey(key, x[i])
		}
		return x
	case map[string]any:
		for k, val := range x {
			x[k] = redactJSONValueKey(k, val)
		}
		return x
	default:
		return v
	}
}

// sensitiveJSONKey reports whether a JSON object key names a credential whose
// string value should be masked regardless of the value's shape.
func sensitiveJSONKey(key string) bool {
	k := strings.ToLower(key)
	for _, marker := range []string{"api_key", "apikey", "api-key", "authorization", "password", "passwd", "secret", "token"} {
		if strings.Contains(k, marker) {
			return true
		}
	}
	return false
}

// redactJSONBytes decodes raw JSON, redacts its string values and re-encodes
// it compactly. It falls back to a quoted redacted string when raw is not JSON.
func redactJSONBytes(raw []byte) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return json.Marshal(redact.Redact(string(raw)))
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return json.Marshal(redact.Redact(string(raw)))
	}
	return json.Marshal(redactJSONValue(v))
}

// previewOf renders a bounded, UTF-8-safe preview of raw.
func previewOf(raw []byte, max int) string {
	if max <= 0 {
		return ""
	}
	if len(raw) > max {
		raw = raw[:max]
	}
	return clipUTF8(strings.ToValidUTF8(string(raw), "\uFFFD"), max)
}

// clipUTF8 truncates s to at most max bytes on a UTF-8 rune boundary.
func clipUTF8(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	i := max
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// sessionDescendantSet returns current plus every sub-agent session whose
// ParentSession chain in storeDir reaches it (recursively). A missing or
// unreadable store simply leaves the set as {current}.
//
// Only sessions whose header names a sub-agent (Header.IsSubAgent, i.e.
// SubAgent != "") are followed. A store Fork/Clone creates a top-level session
// that records its source in ParentSession but has no SubAgent: it is a peer
// conversation, not a descendant the source session may read (spec §3.9,
// session_log authorization), so the edge is rejected and any sub-agent child
// hanging off that fork is unreachable from current as well.
func sessionDescendantSet(current, storeDir string) map[string]bool {
	set := map[string]bool{}
	if current == "" {
		return set
	}
	set[current] = true
	if storeDir == "" {
		return set
	}
	if _, err := os.Stat(storeDir); err != nil {
		return set
	}
	store, err := session.NewStore(storeDir)
	if err != nil {
		return set
	}
	headers, err := store.List()
	if err != nil {
		return set
	}
	children := map[string][]string{}
	for _, h := range headers {
		if h.ID == "" || h.ParentSession == "" || h.ID == current {
			continue
		}
		if !h.IsSubAgent() {
			// /fork and /clone top-level sessions carry ParentSession but no
			// SubAgent; they are not sub-agent descendants.
			continue
		}
		if h.ID == h.ParentSession {
			continue
		}
		children[h.ParentSession] = append(children[h.ParentSession], h.ID)
	}
	queue := []string{current}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		for _, c := range children[p] {
			if set[c] {
				continue
			}
			set[c] = true
			queue = append(queue, c)
		}
	}
	return set
}

// SessionLogTool reads one session JSONL file through the bounded streaming
// scanner (session.ScanEntriesBounded / ScanTailBounded).
//
// SessionDir overrides session.DefaultDir(). Jobs, when non-nil, lets job_id
// resolve a background job's child session (only a job launched by the current
// session/owner scope resolves); without it job_id is rejected with a clear
// message.
type SessionLogTool struct {
	SessionDir string
	Jobs       *SubAgentJobs
}

// Name implements AgentTool.
func (*SessionLogTool) Name() string { return "session_log" }

// Description implements AgentTool.
func (*SessionLogTool) Description() string {
	return "Read one session's JSONL transcript (the current session or a descendant sub-agent session). " +
		"session_id selects an explicit session (it must be the current session or a descendant verified through " +
		"ParentSession headers); job_id resolves a background job's child session. Forward reads use offset/limit " +
		"(byte offset from a previous next_byte_offset); tail returns the newest N complete entries. Output is a " +
		"single JSON envelope: format=json returns entries, format=text returns a compact untrusted text rendering. " +
		"Oversized lines are streamed and reported as omitted digests; a sessionless or /btw run cannot read logs."
}

// Schema implements AgentTool.
func (*SessionLogTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "session_id": {"type": "string"},
    "job_id": {"type": "string"},
    "offset": {"type": "integer", "minimum": 0, "default": 0},
    "limit": {"type": "integer", "minimum": 1, "maximum": 200, "default": 50},
    "tail": {"type": "integer", "minimum": 1, "maximum": 200},
    "format": {"type": "string", "enum": ["text", "json"], "default": "text"},
    "include_tools": {"type": "boolean", "default": true},
    "max_entry_bytes": {"type": "integer", "minimum": 1024, "maximum": 1048576, "default": 262144},
    "max_scan_bytes": {"type": "integer", "minimum": 1048576, "maximum": 67108864, "default": 33554432},
    "max_bytes": {"type": "integer", "minimum": 1024, "maximum": 1048576, "default": 65536}
  },
  "additionalProperties": false
}`)
}

// ExecutionMode implements AgentTool. Reading a session has no side effects.
func (*SessionLogTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}

// Safety implements agentcore.ToolSafety.
func (*SessionLogTool) Safety() agentcore.ToolSafetyClass { return agentcore.ToolSafetyReadOnly }

// Retryable implements agentcore.ToolRetryPolicy.
func (*SessionLogTool) Retryable() bool { return false }

type sessionLogArgs struct {
	SessionID     *string `json:"session_id"`
	JobID         *string `json:"job_id"`
	Offset        *int64  `json:"offset"`
	Limit         *int    `json:"limit"`
	Tail          *int    `json:"tail"`
	Format        *string `json:"format"`
	IncludeTools  *bool   `json:"include_tools"`
	MaxEntryBytes *int64  `json:"max_entry_bytes"`
	MaxScanBytes  *int64  `json:"max_scan_bytes"`
	MaxBytes      *int64  `json:"max_bytes"`
}

// sessionHeaderView is the bounded header view embedded in session_log meta.
// SystemPrompt is deliberately replaced by its byte count: no full system
// prompt or message dump ever crosses the tool boundary.
type sessionHeaderView struct {
	Version           int    `json:"version"`
	ID                string `json:"id,omitempty"`
	CreatedAt         string `json:"createdAt,omitempty"`
	UpdatedAt         string `json:"updatedAt,omitempty"`
	Model             string `json:"model,omitempty"`
	Provider          string `json:"provider,omitempty"`
	ParentSession     string `json:"parentSession,omitempty"`
	SubAgent          string `json:"subAgent,omitempty"`
	Cwd               string `json:"cwd,omitempty"`
	Title             string `json:"title,omitempty"`
	ContextFrom       string `json:"contextFrom,omitempty"`
	SystemPromptBytes int    `json:"systemPromptBytes,omitempty"`
}

// sessionLogMeta is the envelope metadata of session_log.
type sessionLogMeta struct {
	SessionID          string             `json:"session_id"`
	Agent              string             `json:"agent"`
	ParentSessionID    string             `json:"parent_session_id"`
	Leaf               string             `json:"leaf"`
	Header             *sessionHeaderView `json:"header,omitempty"`
	Offset             int64              `json:"offset"`
	NextOffset         int64              `json:"next_offset"`
	NextByteOffset     int64              `json:"next_byte_offset"`
	Returned           int                `json:"returned"`
	TotalKnown         bool               `json:"total_known"`
	TotalHint          *int               `json:"total_hint,omitempty"`
	Truncated          bool               `json:"truncated"`
	ScanTruncated      bool               `json:"scan_truncated"`
	PartialLineOmitted bool               `json:"partial_line_omitted"`
	PartialTailSkipped bool               `json:"partial_tail_skipped,omitempty"`
	HeaderTruncated    bool               `json:"header_truncated,omitempty"`
	BytesScanned       int64              `json:"bytes_scanned,omitempty"`
	Bytes              int                `json:"bytes"`
}

// sessionLogScan is the collected scan of one session file.
type sessionLogScan struct {
	header             session.SessionHeader
	headerValid        bool
	headerTruncated    bool
	headerBytes        int64
	entries            []session.ScanEntry
	startOffset        int64
	nextOffset         int64
	truncated          bool
	scanTruncated      bool
	partialLineOmitted bool
	partialTailSkipped bool
	totalKnown         bool
	totalEntries       int
	bytesScanned       int64
	hadOmitted         bool
}

// Execute implements AgentTool.
func (t *SessionLogTool) Execute(ctx context.Context, _ string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return agentcore.AgentToolResult{}, err
	}
	var a sessionLogArgs
	if len(bytes.TrimSpace(args)) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return agentcore.AgentToolResult{}, fmt.Errorf("session_log: decode args: %w", err)
		}
	}

	format := "text"
	if a.Format != nil && strings.TrimSpace(*a.Format) != "" {
		format = strings.ToLower(strings.TrimSpace(*a.Format))
	}
	if format != "text" && format != "json" {
		return agentcore.AgentToolResult{}, fmt.Errorf("session_log: unknown format %q (want text or json)", format)
	}
	includeTools := true
	if a.IncludeTools != nil {
		includeTools = *a.IncludeTools
	}
	maxEntry := sessionLogDefaultMaxEntry
	if a.MaxEntryBytes != nil {
		maxEntry = *a.MaxEntryBytes
	}
	if maxEntry < sessionLogMinMaxEntry || maxEntry > sessionLogMaxMaxEntry {
		return agentcore.AgentToolResult{}, fmt.Errorf("session_log: max_entry_bytes must be between %d and %d (got %d)", sessionLogMinMaxEntry, sessionLogMaxMaxEntry, maxEntry)
	}
	maxScan := sessionLogDefaultMaxScan
	if a.MaxScanBytes != nil {
		maxScan = *a.MaxScanBytes
	}
	if maxScan < sessionLogMinMaxScan || maxScan > sessionLogMaxMaxScan {
		return agentcore.AgentToolResult{}, fmt.Errorf("session_log: max_scan_bytes must be between %d and %d (got %d)", sessionLogMinMaxScan, sessionLogMaxMaxScan, maxScan)
	}
	maxBytes := int64(sessionLogDefaultMaxBytes)
	if a.MaxBytes != nil {
		maxBytes = *a.MaxBytes
	}
	if maxBytes < sessionLogMinMaxBytes || maxBytes > sessionLogMaxMaxBytes {
		return agentcore.AgentToolResult{}, fmt.Errorf("session_log: max_bytes must be between %d and %d (got %d)", sessionLogMinMaxBytes, sessionLogMaxMaxBytes, maxBytes)
	}
	limit := sessionLogDefaultLimit
	if a.Limit != nil {
		limit = *a.Limit
	}
	if limit < sessionLogMinLimit || limit > sessionLogMaxLimit {
		return agentcore.AgentToolResult{}, fmt.Errorf("session_log: limit must be between %d and %d (got %d)", sessionLogMinLimit, sessionLogMaxLimit, limit)
	}
	offset := int64(0)
	if a.Offset != nil {
		offset = *a.Offset
	}
	if offset < 0 {
		return agentcore.AgentToolResult{}, fmt.Errorf("session_log: offset must be >= 0 (got %d)", offset)
	}
	tail := 0
	if a.Tail != nil {
		tail = *a.Tail
		if tail < 1 || tail > sessionLogMaxLimit {
			return agentcore.AgentToolResult{}, fmt.Errorf("session_log: tail must be between 1 and %d (got %d)", sessionLogMaxLimit, tail)
		}
		if a.Offset != nil {
			return agentcore.AgentToolResult{}, fmt.Errorf("session_log: offset and tail cannot be combined")
		}
		if a.Limit != nil {
			return agentcore.AgentToolResult{}, fmt.Errorf("session_log: limit and tail cannot be combined (tail is the entry count)")
		}
	}

	current := agentcore.SessionIDFromContext(ctx)
	if current == "" {
		return agentcore.AgentToolResult{}, fmt.Errorf("session_log: no session context: a sessionless or /btw run cannot read session logs")
	}
	dir := t.sessionDir()
	if dir == "" {
		return agentcore.AgentToolResult{}, fmt.Errorf("session_log: cannot resolve the session store directory")
	}

	explicitID := strings.TrimSpace(derefString(a.SessionID))
	jobID := strings.TrimSpace(derefString(a.JobID))
	if explicitID != "" && jobID != "" {
		return agentcore.AgentToolResult{}, fmt.Errorf("session_log: pass either session_id or job_id, not both")
	}
	targetID := current
	switch {
	case jobID != "":
		childID, err := t.resolveJobChildSession(ctx, jobID)
		if err != nil {
			return agentcore.AgentToolResult{}, err
		}
		targetID = childID
	case explicitID != "":
		targetID = explicitID
	}
	if err := session.ValidateID(targetID); err != nil {
		return agentcore.AgentToolResult{}, fmt.Errorf("session_log: invalid session id: %w", err)
	}
	// Authorize the lineage before touching the target file so an unauthorized
	// caller cannot probe session-file existence. Only the current session and
	// recursively verified descendant sub-agent sessions pass (a /fork or
	// /clone top-level session is a peer, not a descendant).
	if targetID != current {
		lineage := sessionDescendantSet(current, dir)
		if !lineage[targetID] {
			return agentcore.AgentToolResult{}, fmt.Errorf("session_log: session %q is not the current session or one of its descendant sub-agent sessions", targetID)
		}
	}
	path := filepath.Join(dir, session.FileName(targetID))
	fileSize, err := checkSessionFile(path, targetID)
	if err != nil {
		return agentcore.AgentToolResult{}, err
	}

	var scan sessionLogScan
	if tail > 0 {
		scan, err = collectSessionLogTail(ctx, path, tail, maxEntry, maxScan, includeTools)
	} else {
		scan, err = collectSessionLogForward(ctx, path, offset, limit, maxEntry, maxScan, includeTools, fileSize)
	}
	if err != nil {
		return agentcore.AgentToolResult{}, err
	}
	if scan.headerValid && scan.header.ID != "" && scan.header.ID != targetID {
		return agentcore.AgentToolResult{}, fmt.Errorf("session_log: session file %s holds a header for a different session (%q)", targetID, scan.header.ID)
	}

	meta := sessionLogMeta{
		SessionID:          targetID,
		Agent:              clipUTF8(redact.Redact(scan.header.SubAgent), sessionLogMaxMetaFieldBytes),
		ParentSessionID:    clipUTF8(scan.header.ParentSession, sessionLogMaxMetaFieldBytes),
		Header:             sessionHeaderViewOf(scan.header, scan.headerValid),
		Offset:             scan.startOffset,
		NextOffset:         scan.nextOffset,
		NextByteOffset:     scan.nextOffset,
		TotalKnown:         scan.totalKnown,
		Truncated:          scan.truncated || scan.scanTruncated || scan.partialLineOmitted || scan.partialTailSkipped || scan.hadOmitted,
		ScanTruncated:      scan.scanTruncated,
		PartialLineOmitted: scan.partialLineOmitted,
		PartialTailSkipped: scan.partialTailSkipped,
		HeaderTruncated:    scan.headerTruncated,
		BytesScanned:       scan.bytesScanned,
	}
	if scan.totalKnown {
		hint := scan.totalEntries
		meta.TotalHint = &hint
	}
	if len(scan.entries) > 0 {
		if e := scan.entries[len(scan.entries)-1]; e.Entry != nil {
			meta.Leaf = clipUTF8(e.Entry.ID, sessionLogMaxMetaStringBytes)
		}
	}
	if tail > 0 {
		meta.Offset = scan.startOffset
	} else {
		meta.Offset = offset
	}

	var data []byte
	var finalMeta sessionLogMeta
	switch format {
	case "json":
		entries := make([]json.RawMessage, 0, len(scan.entries))
		for _, e := range scan.entries {
			entries = append(entries, renderSessionEntryJSON(e))
		}
		data, finalMeta = buildSessionLogJSONEnvelope(meta, entries, int(maxBytes))
	case "text":
		lines := make([]string, 0, len(scan.entries))
		for _, e := range scan.entries {
			lines = append(lines, renderSessionEntryText(e, includeTools))
		}
		data, finalMeta = buildSessionLogTextEnvelope(meta, lines, scan, int(maxBytes))
	}
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(string(data))},
		Details: finalMeta,
	}, nil
}

// sessionDir resolves the session store directory.
func (t *SessionLogTool) sessionDir() string {
	if d := strings.TrimSpace(t.SessionDir); d != "" {
		return d
	}
	return session.DefaultDir()
}

// resolveJobChildSession maps a background job id to its child session id. It
// only works when a job registry was wired into the tool, and the resolved job
// must belong to the current session and owner scope: the registry is shared
// across runs in a host, so a bare Get would resolve another session's job.
// The eventual lineage check still confines the read to the current session's
// true sub-agent descendants.
func (t *SessionLogTool) resolveJobChildSession(ctx context.Context, jobID string) (string, error) {
	if t.Jobs == nil {
		return "", fmt.Errorf("session_log: job_id %q cannot be resolved in this run (no job registry); pass session_id instead", jobID)
	}
	t.Jobs.recoverForContext(ctx)
	job, ok := t.Jobs.GetForContext(ctx, jobID)
	if !ok {
		return "", fmt.Errorf("session_log: unknown or out-of-scope job %q", jobID)
	}
	if !sessionLogJobInScope(ctx, job) {
		return "", fmt.Errorf("session_log: job %q is not visible in the current session scope", jobID)
	}
	_, _, _, sessionID, _ := job.Snapshot()
	if sessionID == "" {
		if o := job.Outcome(); o != nil {
			sessionID = o.ChildSessionID
		}
	}
	if sessionID == "" {
		return "", fmt.Errorf("session_log: job %q has no child session yet", jobID)
	}
	return sessionID, nil
}

// sessionLogJobInScope reports whether job was launched by the session (and,
// when the caller carries one, owner scope) of ctx. A job whose origin session
// cannot be established is refused: the tool may only resolve jobs of the
// current session.
func sessionLogJobInScope(ctx context.Context, job *subAgentJob) bool {
	if job == nil {
		return false
	}
	current := agentcore.SessionIDFromContext(ctx)
	if current == "" {
		return false
	}
	if owner := subAgentOwnerScopeFrom(ctx); owner != nil {
		if job.ownerScope != nil && !sameOwnerScope(job.ownerScope, owner) {
			return false
		}
	}
	if job.runCtx != nil {
		return agentcore.SessionIDFromContext(job.runCtx) == current
	}
	origin := job.originSessionID
	if origin == "" && job.outcome != nil {
		origin = job.outcome.ParentSessionID
	}
	return origin == current
}

// sameOwnerScope compares two opaque owner scopes without risking a panic on a
// non-comparable dynamic type.
func sameOwnerScope(a, b any) bool {
	if a == nil || b == nil {
		return false
	}
	ta := reflect.TypeOf(a)
	if ta != reflect.TypeOf(b) {
		return false
	}
	if ta.Comparable() {
		return a == b
	}
	return reflect.DeepEqual(a, b)
}

// checkSessionFile verifies the target session file exists, is a regular file
// and is not a symbolic link, and returns its size. The file is opened without
// following a symlink in the final component (anchored open, fstat + post-open
// Lstat os.SameFile identity check), so a symlink swapped in after an earlier
// check is refused instead of read.
func checkSessionFile(path, id string) (int64, error) {
	f, err := openRegularNoFollow(path)
	if err != nil {
		switch {
		case os.IsNotExist(err):
			return 0, fmt.Errorf("session_log: unknown session %q (no session file)", id)
		case errors.Is(err, errLogPathSymlink):
			return 0, fmt.Errorf("session_log: session %q: refusing to follow a symbolic link", id)
		case errors.Is(err, errLogPathNotRegular):
			return 0, fmt.Errorf("session_log: session %q: not a regular file", id)
		default:
			return 0, fmt.Errorf("session_log: stat session %q: %w", id, err)
		}
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("session_log: stat session %q: %w", id, err)
	}
	if !fi.Mode().IsRegular() {
		return 0, fmt.Errorf("session_log: session %q: not a regular file", id)
	}
	return fi.Size(), nil
}

// sessionHeaderViewOf builds the bounded header view.
func sessionHeaderViewOf(h session.SessionHeader, valid bool) *sessionHeaderView {
	if !valid {
		return nil
	}
	v := &sessionHeaderView{
		Version:           h.Version,
		ID:                clipUTF8(h.ID, sessionLogMaxMetaFieldBytes),
		Model:             clipUTF8(redact.Redact(h.Model), sessionLogMaxMetaFieldBytes),
		Provider:          clipUTF8(redact.Redact(h.Provider), sessionLogMaxMetaFieldBytes),
		ParentSession:     clipUTF8(h.ParentSession, sessionLogMaxMetaFieldBytes),
		SubAgent:          clipUTF8(redact.Redact(h.SubAgent), sessionLogMaxMetaFieldBytes),
		Cwd:               clipUTF8(redact.Redact(h.Cwd), sessionLogMaxMetaFieldBytes),
		Title:             clipUTF8(redact.Redact(h.Title), sessionLogMaxMetaFieldBytes),
		ContextFrom:       clipUTF8(h.ContextFrom, sessionLogMaxMetaFieldBytes),
		SystemPromptBytes: len(h.SystemPrompt),
	}
	if !h.CreatedAt.IsZero() {
		v.CreatedAt = h.CreatedAt.UTC().Format(time.RFC3339Nano)
	}
	if !h.UpdatedAt.IsZero() {
		v.UpdatedAt = h.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	return v
}

// collectSessionLogForward paginates the forward scanner until limit kept
// entries are collected or the scan reaches EOF / its aggregate budget.
func collectSessionLogForward(ctx context.Context, path string, offset int64, limit int, maxEntry, maxScan int64, includeTools bool, fileSize int64) (sessionLogScan, error) {
	out := sessionLogScan{startOffset: offset, nextOffset: offset}
	remaining := maxScan
	cur := offset
	var kept []session.ScanEntry
	first := true
	for len(kept) < limit {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if !first && remaining <= 0 {
			out.scanTruncated = true
			out.truncated = true
			break
		}
		want := limit - len(kept)
		res, err := session.ScanEntriesBounded(ctx, path, cur, want, maxEntry, remaining)
		if err != nil {
			return out, err
		}
		if first || !out.headerValid {
			out.header = res.Header
			out.headerValid = res.HeaderValid
			out.headerTruncated = res.HeaderTruncated
			out.headerBytes = res.HeaderBytes
		}
		first = false
		out.bytesScanned += res.BytesScanned
		remaining -= res.BytesScanned
		if remaining < 0 {
			remaining = 0
		}
		out.nextOffset = res.NextByteOffset
		atEOF := res.NextByteOffset >= fileSize
		pageOmitted := false
		for i := range res.Entries {
			if res.Entries[i].Omitted {
				pageOmitted = true
				out.hadOmitted = true
			}
			if !keepSessionEntry(res.Entries[i], includeTools) {
				continue
			}
			kept = append(kept, res.Entries[i])
			if len(kept) >= limit {
				break
			}
		}
		out.truncated = res.Truncated || res.ScanTruncated || res.PartialLineOmitted || res.PartialTailSkipped || out.hadOmitted || pageOmitted
		out.scanTruncated = res.ScanTruncated
		out.partialLineOmitted = res.PartialLineOmitted
		out.partialTailSkipped = res.PartialTailSkipped
		out.totalKnown = res.TotalKnown
		out.totalEntries = res.TotalEntries
		if len(res.Entries) == 0 || res.NextByteOffset == cur {
			break
		}
		cur = res.NextByteOffset
		if atEOF {
			break
		}
		if res.ScanTruncated || res.PartialLineOmitted || res.PartialTailSkipped {
			break
		}
		if remaining <= 0 {
			if res.Truncated {
				out.scanTruncated = true
				out.truncated = true
			}
			break
		}
		if !res.Truncated {
			break // reached end of file with fewer entries than requested
		}
	}
	if len(kept) > limit {
		kept = kept[:limit]
	}
	out.entries = kept
	if len(kept) > 0 {
		out.startOffset = kept[0].Offset
	}
	return out, nil
}

// collectSessionLogTail scans backward for the newest tail entries, applying
// include_tools filtering before the window is taken.
func collectSessionLogTail(ctx context.Context, path string, tail int, maxEntry, maxScan int64, includeTools bool) (sessionLogScan, error) {
	var out sessionLogScan
	fetch := tail
	if !includeTools && fetch < sessionLogMaxLimit {
		fetch = sessionLogMaxLimit
	}
	res, err := session.ScanTailBounded(ctx, path, fetch, maxEntry, maxScan)
	if err != nil {
		return out, err
	}
	out.header = res.Header
	out.headerValid = res.HeaderValid
	out.headerTruncated = res.HeaderTruncated
	out.headerBytes = res.HeaderBytes
	out.nextOffset = res.NextByteOffset
	out.bytesScanned = res.BytesScanned
	out.scanTruncated = res.ScanTruncated
	out.partialLineOmitted = res.PartialLineOmitted
	out.partialTailSkipped = res.PartialTailSkipped
	omitted := false
	for i := range res.Entries {
		if res.Entries[i].Omitted {
			omitted = true
			out.hadOmitted = true
		}
	}
	filtered := make([]session.ScanEntry, 0, len(res.Entries))
	for i := range res.Entries {
		if keepSessionEntry(res.Entries[i], includeTools) {
			filtered = append(filtered, res.Entries[i])
		}
	}
	truncated := res.Truncated || res.ScanTruncated || res.PartialLineOmitted || res.PartialTailSkipped || omitted
	kept := filtered
	if len(filtered) > tail {
		kept = filtered[len(filtered)-tail:]
		truncated = true
	}
	out.entries = kept
	if len(kept) > 0 {
		out.startOffset = kept[0].Offset
		out.nextOffset = res.NextByteOffset
		idx := -1
		for i := range res.Entries {
			if res.Entries[i].Offset == kept[0].Offset {
				idx = i
				break
			}
		}
		if idx > 0 {
			out.nextOffset = res.Entries[idx-1].Offset
		}
	} else {
		out.startOffset = res.StartOffset
	}
	out.truncated = truncated
	if res.TotalKnown && !omitted && !res.PartialLineOmitted {
		out.totalKnown = true
		out.totalEntries = res.TotalEntries
	}
	return out, nil
}

// keepSessionEntry applies include_tools filtering: toolResult messages and
// assistant messages that contain tool calls are tool-class entries. Omitted
// and invalid lines cannot be classified and are kept.
func keepSessionEntry(e session.ScanEntry, includeTools bool) bool {
	if includeTools {
		return true
	}
	if e.Omitted || e.Invalid || e.Entry == nil {
		return true
	}
	switch m := e.Entry.Message.(type) {
	case agentcore.ToolResultMessage:
		return false
	case agentcore.AssistantMessage:
		return len(m.ToolCalls()) == 0
	default:
		return true
	}
}

// renderSessionEntryJSON renders one scanned entry as a valid JSON value: the
// original (redacted) entry object for a normal entry, a digest wrapper for an
// omitted oversized line, or an explicit invalid marker.
func renderSessionEntryJSON(e session.ScanEntry) json.RawMessage {
	if e.Omitted {
		out, _ := json.Marshal(struct {
			Omitted bool   `json:"omitted"`
			Offset  int64  `json:"offset"`
			Bytes   int64  `json:"bytes"`
			SHA256  string `json:"sha256"`
		}{true, e.Offset, e.Bytes, e.SHA256})
		return out
	}
	if e.Invalid || e.Entry == nil {
		out, _ := json.Marshal(struct {
			Invalid bool   `json:"invalid"`
			Offset  int64  `json:"offset"`
			Bytes   int64  `json:"bytes"`
			Error   string `json:"error,omitempty"`
			Preview string `json:"preview"`
		}{
			Invalid: true,
			Offset:  e.Offset,
			Bytes:   e.Bytes,
			Error:   clipUTF8(redact.Redact(e.ParseError), logReadPreviewBytes),
			Preview: clipUTF8(redact.Redact(previewOf(e.Raw, logReadPreviewBytes)), logReadPreviewBytes),
		})
		return out
	}
	if len(e.Raw) > 0 {
		if out, err := redactJSONBytes(e.Raw); err == nil {
			return out
		}
	}
	raw, err := json.Marshal(e.Entry)
	if err != nil {
		out, _ := json.Marshal(struct {
			Invalid bool  `json:"invalid"`
			Offset  int64 `json:"offset"`
			Bytes   int64 `json:"bytes"`
		}{true, e.Offset, e.Bytes})
		return out
	}
	if out, err := redactJSONBytes(raw); err == nil {
		return out
	}
	return json.RawMessage(`{"invalid":true}`)
}

// renderSessionEntryText renders one entry as a compact single-line,
// redacted, untrusted summary.
func renderSessionEntryText(e session.ScanEntry, includeTools bool) string {
	if e.Omitted {
		return fmt.Sprintf("[omitted oversized entry] offset=%d bytes=%d sha256=%s", e.Offset, e.Bytes, e.SHA256)
	}
	if e.Invalid || e.Entry == nil {
		return fmt.Sprintf("[invalid entry] offset=%d bytes=%d: %s", e.Offset, e.Bytes,
			redact.Redact(previewOf(e.Raw, logReadPreviewBytes)))
	}
	var b strings.Builder
	if e.Entry.ID != "" {
		b.WriteString("[id=")
		b.WriteString(e.Entry.ID)
		b.WriteString("] ")
	}
	if !e.Entry.Timestamp.IsZero() {
		b.WriteString("[time=")
		b.WriteString(e.Entry.Timestamp.UTC().Format(time.RFC3339Nano))
		b.WriteString("] ")
	}
	switch m := e.Entry.Message.(type) {
	case agentcore.UserMessage:
		b.WriteString("user")
		if m.Origin != "" {
			b.WriteString(" origin=")
			b.WriteString(m.Origin)
		}
		if len(m.OutcomeIDs) > 0 {
			b.WriteString(" outcome_ids=")
			b.WriteString(strings.Join(m.OutcomeIDs, ","))
		}
		b.WriteString(": ")
		b.WriteString(renderContentText(m.Content, includeTools))
	case agentcore.AssistantMessage:
		b.WriteString("assistant")
		if m.StopReason != "" {
			b.WriteString(" stop_reason=")
			b.WriteString(m.StopReason)
		}
		if m.ErrorMessage != "" {
			b.WriteString(" error=")
			b.WriteString(m.ErrorMessage)
		}
		b.WriteString(": ")
		b.WriteString(renderContentText(m.Content, includeTools))
	case agentcore.ToolResultMessage:
		b.WriteString("tool_result")
		if m.ToolName != "" {
			b.WriteString(" tool=")
			b.WriteString(m.ToolName)
		}
		if m.ToolCallID != "" {
			b.WriteString(" tool_call_id=")
			b.WriteString(m.ToolCallID)
		}
		if m.IsError {
			b.WriteString(" is_error=true")
		}
		if len(m.OutcomeIDs) > 0 {
			b.WriteString(" outcome_ids=")
			b.WriteString(strings.Join(m.OutcomeIDs, ","))
		}
		b.WriteString(": ")
		b.WriteString(renderContentText(m.Content, includeTools))
	case agentcore.CompactionMessage:
		b.WriteString("compaction: ")
		b.WriteString(m.Text())
	default:
		b.WriteString(e.Entry.Message.Role())
	}
	text := strings.Join(strings.Fields(b.String()), " ")
	return redact.Redact(text)
}

// renderContentText renders message content blocks compactly, keeping text,
// tool calls (when includeTools) and image placeholders.
func renderContentText(content agentcore.ContentList, includeTools bool) string {
	var parts []string
	for _, c := range content {
		switch x := c.(type) {
		case agentcore.TextContent:
			if t := strings.Join(strings.Fields(x.Text), " "); t != "" {
				parts = append(parts, t)
			}
		case agentcore.ToolCallContent:
			if includeTools {
				args := clipUTF8(strings.TrimSpace(string(x.Arguments)), 160)
				parts = append(parts, "tool_call "+x.Name+"("+args+")")
			}
		case agentcore.ThinkingContent:
			// Thinking blocks are not part of the transcript's user-visible
			// content; keep only a marker so nothing silently disappears.
			if strings.TrimSpace(x.Thinking) != "" {
				parts = append(parts, "[thinking]")
			}
		case agentcore.ImageContent:
			parts = append(parts, "[image "+x.MimeType+"]")
		}
	}
	return strings.Join(parts, " ")
}

// buildSessionLogJSONEnvelope assembles {"meta":...,"entries":[...]} within
// maxBytes, dropping the oldest entries and recomputing meta.
func buildSessionLogJSONEnvelope(meta sessionLogMeta, entries []json.RawMessage, maxBytes int) ([]byte, sessionLogMeta) {
	if maxBytes < sessionLogMinMaxBytes {
		maxBytes = sessionLogMinMaxBytes
	}
	baseTruncated := meta.Truncated
	remainingRecBytes := 0
	for _, r := range entries {
		remainingRecBytes += len(r)
	}
	start := 0
	for {
		m := meta
		m.Returned = len(entries) - start
		m.Truncated = baseTruncated || start > 0
		m.Bytes = maxBytes // placeholder with the widest digit width; final value only shrinks
		mj, _ := json.Marshal(m)
		size := len(`{"meta":`) + len(mj) + len(`,"entries":[`) + remainingRecBytes + len(`]}`)
		if n := len(entries) - start; n > 1 {
			size += n - 1
		}
		if size <= maxBytes {
			return finalizeSessionLogEnvelope(m, entries[start:], nil, maxBytes)
		}
		if start >= len(entries) {
			// Even the bare meta is over budget: shrink it and return.
			m = shrinkSessionLogMeta(m)
			return finalizeSessionLogEnvelope(m, nil, nil, maxBytes)
		}
		remainingRecBytes -= len(entries[start])
		start++
	}
}

// buildSessionLogTextEnvelope assembles {"meta":...,"text":"..."} within
// maxBytes, dropping the oldest rendered lines first and, when the last line
// still overflows, truncating its content on a UTF-8 boundary while keeping the
// untrusted wrapper and its closing tag intact.
func buildSessionLogTextEnvelope(meta sessionLogMeta, lines []string, scan sessionLogScan, maxBytes int) ([]byte, sessionLogMeta) {
	if maxBytes < sessionLogMinMaxBytes {
		maxBytes = sessionLogMinMaxBytes
	}
	baseTruncated := meta.Truncated
	header := renderSessionTextHeader(meta, scan)
	footer := renderSessionTextFooter(scan)
	start := 0
	for {
		m := meta
		m.Returned = len(lines) - start
		m.Truncated = baseTruncated || start > 0
		m.Bytes = maxBytes
		text := joinSessionText(header, lines[start:], footer)
		data, _ := marshalSessionLogEnvelope(m, nil, &text)
		if len(data) <= maxBytes {
			return finalizeSessionLogEnvelope(m, nil, &text, maxBytes)
		}
		if start >= len(lines)-1 {
			break
		}
		start++
	}
	// At most one rendered line remains and it still overflows. Keep the
	// untrusted wrapper and footer, and truncate the content on a rune boundary.
	m := meta
	m.Returned = len(lines) - start
	m.Truncated = true
	m.Bytes = maxBytes
	content := ""
	if start < len(lines) {
		content = lines[start]
	}
	makeText := func(c string) string {
		var b strings.Builder
		b.WriteString(header)
		if c != "" {
			b.WriteString("\n")
			b.WriteString(c)
		}
		if footer != "" {
			b.WriteString("\n")
			b.WriteString(footer)
		}
		return b.String()
	}
	fit := func(c string) bool {
		t := makeText(c)
		m.Bytes = maxBytes
		data, _ := marshalSessionLogEnvelope(m, nil, &t)
		return len(data) <= maxBytes
	}
	if fit(content) {
		return finalizeSessionLogEnvelope(m, nil, strPtr(makeText(content)), maxBytes)
	}
	const marker = "\n...[truncated]"
	best := ""
	found := false
	// First look for the longest prefix that fits together with the marker.
	lo, hi := 0, len(content)
	for lo <= hi {
		mid := runeBoundaryDown(content, (lo+hi)/2)
		candidate := content[:mid] + marker
		if fit(candidate) {
			best = candidate
			found = true
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if !found || best == marker {
		// The marker did not fit next to any content; try a bare prefix.
		lo, hi = 0, len(content)
		best, found = "", false
		for lo <= hi {
			mid := runeBoundaryDown(content, (lo+hi)/2)
			candidate := content[:mid]
			if fit(candidate) {
				best = candidate
				found = true
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
	}
	if found {
		if best == "" {
			m.Returned = 0
			return finalizeSessionLogEnvelope(m, nil, strPtr(makeText("")), maxBytes)
		}
		return finalizeSessionLogEnvelope(m, nil, strPtr(makeText(best)), maxBytes)
	}
	// No content fits at all: keep only the wrapper if it fits, else empty.
	m.Returned = 0
	if fit("") {
		return finalizeSessionLogEnvelope(m, nil, strPtr(makeText("")), maxBytes)
	}
	empty := ""
	return finalizeSessionLogEnvelope(m, nil, &empty, maxBytes)
}

func strPtr(s string) *string { return &s }

// renderSessionTextHeader renders the untrusted content wrapper opener.
func renderSessionTextHeader(meta sessionLogMeta, scan sessionLogScan) string {
	var b strings.Builder
	b.WriteString(`<session-content untrusted="true"`)
	if meta.SessionID != "" {
		b.WriteString(` session_id="`)
		b.WriteString(meta.SessionID)
		b.WriteString(`"`)
	}
	b.WriteString(">")
	if scan.scanTruncated || scan.partialLineOmitted || scan.partialTailSkipped {
		b.WriteString("\n[scan omission metadata]")
		if scan.scanTruncated {
			b.WriteString(" scan_truncated=true")
		}
		if scan.partialLineOmitted {
			b.WriteString(" partial_line_omitted=true")
		}
		if scan.partialTailSkipped {
			b.WriteString(" partial_tail_skipped=true")
		}
		b.WriteString(fmt.Sprintf(" next_byte_offset=%d", scan.nextOffset))
	}
	return b.String()
}

func renderSessionTextFooter(scan sessionLogScan) string {
	return "</session-content>"
}

func joinSessionText(header string, lines []string, footer string) string {
	var b strings.Builder
	b.WriteString(header)
	for _, l := range lines {
		b.WriteString("\n")
		b.WriteString(l)
	}
	if footer != "" {
		if len(lines) > 0 || header != "" {
			b.WriteString("\n")
		}
		b.WriteString(footer)
	}
	return b.String()
}

// marshalSessionLogEnvelope renders the envelope with either entries or text.
// When text is nil the JSON-entries shape is used.
func marshalSessionLogEnvelope(meta sessionLogMeta, entries []json.RawMessage, text *string) ([]byte, []byte) {
	mj, _ := json.Marshal(meta)
	buf := make([]byte, 0, len(mj)+64)
	buf = append(buf, `{"meta":`...)
	buf = append(buf, mj...)
	if text != nil {
		tj, _ := json.Marshal(*text)
		buf = append(buf, `,"text":`...)
		buf = append(buf, tj...)
	} else {
		buf = append(buf, `,"entries":[`...)
		for i, r := range entries {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = append(buf, r...)
		}
		buf = append(buf, ']')
	}
	buf = append(buf, '}')
	return buf, mj
}

// finalizeSessionLogEnvelope writes meta.Bytes = the final envelope length
// (fixed point) and ensures the result fits maxBytes; when the meta itself
// would overflow the budget it is shrunk.
func finalizeSessionLogEnvelope(meta sessionLogMeta, entries []json.RawMessage, text *string, maxBytes int) ([]byte, sessionLogMeta) {
	meta.Bytes = 0
	var data []byte
	for i := 0; i < 6; i++ {
		data, _ = marshalSessionLogEnvelope(meta, entries, text)
		if len(data) == meta.Bytes {
			break
		}
		meta.Bytes = len(data)
	}
	data, _ = marshalSessionLogEnvelope(meta, entries, text)
	if len(data) <= maxBytes {
		return data, meta
	}
	// The meta grew past the budget (for example a very long path-like field):
	// shrink bounded fields and try again.
	meta = shrinkSessionLogMeta(meta)
	meta.Bytes = 0
	for i := 0; i < 6; i++ {
		data, _ = marshalSessionLogEnvelope(meta, entries, text)
		if len(data) == meta.Bytes {
			break
		}
		meta.Bytes = len(data)
	}
	data, _ = marshalSessionLogEnvelope(meta, entries, text)
	if len(data) > maxBytes && text != nil {
		// Drop the payload text as a last resort; empty text remains valid JSON.
		empty := ""
		meta.Bytes = 0
		for i := 0; i < 6; i++ {
			data, _ = marshalSessionLogEnvelope(meta, entries, &empty)
			if len(data) == meta.Bytes {
				break
			}
			meta.Bytes = len(data)
		}
		data, _ = marshalSessionLogEnvelope(meta, entries, &empty)
	}
	return data, meta
}

// shrinkSessionLogMeta reduces optional metadata so the envelope can always fit
// the minimum 1024-byte budget.
func shrinkSessionLogMeta(m sessionLogMeta) sessionLogMeta {
	if m.Header != nil {
		m.Header = &sessionHeaderView{Version: m.Header.Version, ID: clipUTF8(m.Header.ID, 32), SubAgent: clipUTF8(m.Header.SubAgent, 32)}
	}
	m.Agent = clipUTF8(m.Agent, 32)
	m.ParentSessionID = clipUTF8(m.ParentSessionID, 32)
	m.Leaf = clipUTF8(m.Leaf, 32)
	return m
}

func runeBoundaryDown(s string, i int) int {
	if i >= len(s) {
		return len(s)
	}
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}
