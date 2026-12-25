// This file implements the session's live configuration store: the in-process
// sink the pigorc DSL records land in, and the harness extensions a session shell
// carries so that DSL works in *every* command of the session — a pigorc file, a
// bash tool call, a hook, /sh — and not only inside one evaluation.
//
// Before it, the DSL's only channel back to pigo was a records file written
// during the pigorc evaluation and read once at startup: a config command typed
// later in the session had nowhere to go. Now every record is emitted into this
// store as it happens, and the harness is notified so it can apply the change to
// the running session.
package config

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/roberChen/pigo/internal/hooks"
	"github.com/roberChen/pigo/internal/mcp"
	"github.com/roberChen/pigo/internal/sessionshell"
)

// configGeneration counts every record emitted into any session store. A driver
// compares it against the value it last acted on to know that configuration
// changed and what it must re-resolve before the next turn.
var configGeneration atomic.Uint64

// CurrentGeneration returns the number of configuration records emitted so far.
func CurrentGeneration() uint64 { return configGeneration.Load() }

// recordSeparator is the unit separator the DSL joins a record's fields with. It
// is the same byte the records file used, so the parsers did not change.
const recordSeparator = "\x1f"

// SessionConfig is one session's accumulated pigorc configuration: every record
// emitted since the session started, plus the listeners the harness registers to
// apply them. It is safe for concurrent use.
type SessionConfig struct {
	mu        sync.Mutex
	p         *Pigorc
	listeners []func(*Pigorc)
}

// NewSessionConfig returns an empty store.
func NewSessionConfig() *SessionConfig {
	return &SessionConfig{p: &Pigorc{}}
}

// Emit records one DSL record — the fields the prelude's __pigo_emit used to join
// and append to a file — and notifies the listeners with the resulting
// configuration. Carriage returns are dropped and newlines become spaces, exactly
// as the prelude did, so one record is always one line.
func (s *SessionConfig) Emit(fields ...string) {
	if s == nil || len(fields) == 0 {
		return
	}
	line := joinRecord(fields)

	configGeneration.Add(1)

	s.mu.Lock()
	s.p.parseRecords(line + "\n")
	listeners := slices.Clone(s.listeners)
	snapshot := s.p.clone()
	s.mu.Unlock()

	for _, fn := range listeners {
		fn(snapshot)
	}
}

// Pigorc returns a copy of the accumulated configuration.
func (s *SessionConfig) Pigorc() *Pigorc {
	if s == nil {
		return &Pigorc{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.p.clone()
}

// SetOnChange installs the listener the harness applies changes with, replacing
// any previous one (so a config reload does not stack listeners). It is called
// with a copy of the configuration after every record.
func (s *SessionConfig) SetOnChange(fn func(*Pigorc)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if fn == nil {
		s.listeners = nil
		return
	}
	s.listeners = []func(*Pigorc){fn}
}

// joinRecord renders one record line.
func joinRecord(fields []string) string {
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.ReplaceAll(f, "\r", "")
		f = strings.ReplaceAll(f, "\n", " ")
		out = append(out, f)
	}
	return strings.Join(out, recordSeparator)
}

// clone returns a deep-enough copy for a listener to read while the session keeps
// emitting: every map and slice a record can append to is copied.
func (p *Pigorc) clone() *Pigorc {
	if p == nil {
		return &Pigorc{}
	}
	out := *p
	out.Options = copyStringMap(p.Options)
	out.Lists = copyStringSliceMap(p.Lists)
	out.Hooks = copyHookSet(p.Hooks)
	out.Providers = append([]ProviderConfig(nil), p.Providers...)
	out.RemovedProviders = append([]string(nil), p.RemovedProviders...)
	out.Models = append([]ModelConfig(nil), p.Models...)
	out.RemovedModels = append([]string(nil), p.RemovedModels...)
	out.Agents = make([]AgentConfig, 0, len(p.Agents))
	for _, a := range p.Agents {
		a.Hooks = append([]AgentHookConfig(nil), a.Hooks...)
		out.Agents = append(out.Agents, a)
	}
	out.MCP = make([]mcp.ServerConfig, 0, len(p.MCP))
	for _, m := range p.MCP {
		m.Args = append([]string(nil), m.Args...)
		m.Env = copyStringMap(m.Env)
		m.Headers = copyStringMap(m.Headers)
		out.MCP = append(out.MCP, m)
	}
	out.RemovedMCP = append([]string(nil), p.RemovedMCP...)
	out.Env = copyStringMap(p.Env)
	out.Unset = append([]string(nil), p.Unset...)
	out.Sources = append([]string(nil), p.Sources...)
	out.Warnings = append([]string(nil), p.Warnings...)
	return &out
}

func copyHookSet(set hooks.HookSet) hooks.HookSet {
	if set == nil {
		return nil
	}
	out := make(hooks.HookSet, len(set))
	for event, matchers := range set {
		copied := make([]hooks.HookMatcherConfig, 0, len(matchers))
		for _, m := range matchers {
			m.Hooks = append([]hooks.HookConfig(nil), m.Hooks...)
			copied = append(copied, m)
		}
		out[event] = copied
	}
	return out
}

func copyStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func copyStringSliceMap(m map[string][]string) map[string][]string {
	if m == nil {
		return nil
	}
	out := make(map[string][]string, len(m))
	for k, v := range m {
		out[k] = append([]string(nil), v...)
	}
	return out
}

// emitExtension is the shell command the DSL's __pigo_emit resolves to.
type emitExtension struct {
	store *SessionConfig
}

func (e *emitExtension) Name() string { return "__pigo_emit" }

func (e *emitExtension) Run(ctx context.Context, inv sessionshell.Invocation) error {
	if e.store == nil {
		return sessionshell.Exit(1)
	}
	e.store.Emit(inv.Args[1:]...)
	return nil
}

// ShellExtensions returns the harness extensions a session shell must carry for
// the pigorc DSL to work in every command run on it.
func ShellExtensions(store *SessionConfig) []sessionshell.Extension {
	return []sessionshell.Extension{
		&emitExtension{store: store},
		vfsExtension{},
		sandboxExtension{},
		&agentExtension{store: store},
	}
}

// Session bundles the two objects that make one session's shell a *harness*
// shell: the shell itself and the live configuration store its extensions write
// to. They are created together because the extensions are installed on the
// shell at construction.
type Session struct {
	Shell  *sessionshell.Shell
	Config *SessionConfig
}

// NewSession creates a session shell rooted at dir, carrying the DSL extensions,
// and loads the pigorc prelude into it. Loading the prelude here — not only when a
// pigorc file happens to exist — is what makes `option` / `hook add` / `agent add`
// available in *every* later command of the session: the bash tool, a hook, /sh.
func NewSession(dir string, env []string) (*Session, error) {
	return NewSessionContext(context.Background(), dir, env)
}

// NewSessionContext is NewSession with a caller context that bounds the prelude
// run (spec-acp-osc §4.1): a request whose context is cancelled while the prelude
// is sourcing aborts the build instead of leaking a half-built shell. The shell is
// created and owned here, so a failure or cancellation closes it before returning.
func NewSessionContext(ctx context.Context, dir string, env []string) (*Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	store := NewSessionConfig()
	sh, err := sessionshell.New(sessionshell.Options{
		Dir:        dir,
		Env:        env,
		Extensions: ShellExtensions(store),
	})
	if err != nil {
		return nil, err
	}
	sess := &Session{Shell: sh, Config: store}
	if err := sess.loadPrelude(ctx); err != nil {
		sh.Close()
		return nil, err
	}
	return sess, nil
}

// loadPrelude sources the generated DSL prelude into the session shell. The
// prelude's trailing environment dump needs the same scaffolding a pigorc
// evaluation provides, so it is exported for this one command only. ctx bounds
// the run: a cancelled context stops the source and returns ctx.Err() (the shell
// is closed by the caller, which owns it).
func (s *Session) loadPrelude(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "pigo-session-prelude-")
	if err != nil {
		return fmt.Errorf("session prelude: %w", err)
	}
	defer os.RemoveAll(dir)
	prelude := filepath.Join(dir, "prelude.sh")
	if err := os.WriteFile(prelude, []byte(pigorcPrelude), 0o600); err != nil {
		return fmt.Errorf("session prelude: %w", err)
	}
	overlay := []string{
		"PIGO_RC_ENV_BEFORE=" + filepath.Join(dir, "env.before"),
		"PIGO_RC_ENV_AFTER=" + filepath.Join(dir, "env.after"),
	}
	code := s.Shell.Run(ctx, "source "+shellQuote(prelude), sessionshell.RunOptions{
		Env:    overlay,
		Stdout: io.Discard,
		Stderr: io.Discard,
	})
	// A cancelled context is an aborted build, not a shell failure: the shell's
	// Run reports 130 for SIGINT, which would otherwise read as "the prelude is
	// broken". Check the context first so the error carries the cause.
	if err := ctx.Err(); err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("session prelude: sourcing the pigorc prelude failed with status %d", code)
	}
	return nil
}
