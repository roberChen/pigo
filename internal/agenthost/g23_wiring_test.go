package agenthost

// Tests for the wiring that migration must not silently drop (spec §4.8, §9
// G23). Each item is a behavioural assertion, not a symbol search: a grep guard
// would still pass if the call site were removed from the path the operator
// actually walks.
//
// Five items:
//
//	① SessionStart is dispatched at assembly, and its one-shot reminder reaches
//	  the first turn only;
//	② a UserPromptSubmit block ends the run with a Notice and Done{Err} and
//	  writes nothing to the session;
//	③ InstallSeams is installed once per run, so one tool call dispatches one
//	  hook;
//	④ /new rebuilds the reminder registry from the carried-over tool set;
//	⑤ every AgentEvent is observed before it is translated, and a manual
//	  /compact goes through the same observer chain (SessionEnd / PreCompact).

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
)

// hookSpec is one command hook to write into the global config layer.
type hookSpec struct {
	event   string
	matcher string
	command string
}

// writeHooksConfig writes the global config layer ($PIGO_HOME/config.json) with
// the given hooks, which is the layer run.ResolveHookSet always merges.
func writeHooksConfig(t *testing.T, specs ...hookSpec) {
	t.Helper()
	home := os.Getenv("PIGO_HOME")
	if home == "" {
		t.Fatal("PIGO_HOME is not set")
	}
	byEvent := map[string][]any{}
	for _, s := range specs {
		entry := map[string]any{
			"hooks": []any{map[string]any{"type": "command", "command": s.command}},
		}
		if s.matcher != "" {
			entry["matcher"] = s.matcher
		}
		byEvent[s.event] = append(byEvent[s.event], entry)
	}
	doc, err := json.Marshal(map[string]any{"hooks": byEvent})
	if err != nil {
		t.Fatalf("marshal hook config: %v", err)
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatalf("create PIGO_HOME: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), doc, 0o600); err != nil {
		t.Fatalf("write hook config: %v", err)
	}
}

// TestG23_Wiring covers the five wiring items of spec §4.8.
func TestG23_Wiring(t *testing.T) {
	t.Run("SessionStart is dispatched and its reminder reaches the first turn only", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		writeHooksConfig(t, hookSpec{
			event:   "SessionStart",
			command: `printf '{"additionalContext":"SESSION-START-CONTEXT"}'`,
		})
		prov := &recordingProvider{reply: "answer"}
		h, err := New(Spec{Model: "test-model", ProviderName: "test-provider", Provider: prov}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		log := newEventLog(hh)

		if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "first"}); err != nil {
			t.Fatalf("Submit: %v", err)
		}
		waitFor(t, "the first run to end", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
		})
		if got := prov.requestsContaining("SESSION-START-CONTEXT"); got != 1 {
			t.Fatalf("requests carrying the SessionStart context = %d, want 1 (the first turn)", got)
		}

		// The reminder is one-shot: the next run must not carry it again.
		if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "second"}); err != nil {
			t.Fatalf("Submit(second): %v", err)
		}
		waitFor(t, "the second run to end", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 2
		})
		if got := prov.requestsContaining("SESSION-START-CONTEXT"); got != 1 {
			t.Fatalf("requests carrying the SessionStart context = %d after a second run, want 1 (one-shot)", got)
		}
	})

	t.Run("UserPromptSubmit block notices, ends the run with an error and writes nothing", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		writeHooksConfig(t, hookSpec{
			event:   "UserPromptSubmit",
			command: `printf 'blocked by policy' 1>&2; exit 2`,
		})
		store := newFakeStore()
		prov := &recordingProvider{reply: "answer"}
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Provider:     prov,
			SessionStore: store,
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		log := newEventLog(hh)
		sessionID := hh.Snapshot().Session.ID

		if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "blocked prompt"}); err != nil {
			t.Fatalf("Submit: %v", err)
		}
		waitFor(t, "the blocked run's done and notice frames", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1 &&
				len(notices(log.snapshot())) == 1
		})

		frames := log.snapshot()
		// The invariant "every RunID has a start and an end" holds even when the
		// prompt is blocked: RunStarted first, then Done with the reason.
		if got := log.count(func(ev Event) bool { _, ok := ev.(RunStarted); return ok }); got != 1 {
			t.Fatalf("RunStarted frames = %d, want 1", got)
		}
		var done Done
		for _, ev := range frames {
			if d, ok := ev.(Done); ok {
				done = d
			}
		}
		if done.Err == nil || !strings.Contains(done.Err.Error(), "blocked by hook") {
			t.Fatalf("Done.Err = %v, want the hook's block reason", done.Err)
		}
		if !strings.Contains(done.Err.Error(), "blocked by policy") {
			t.Fatalf("Done.Err = %v, want it to carry the hook's stderr reason", done.Err)
		}
		// The notice goes through the sequencer so a front-end renders one line.
		noteList := notices(frames)
		if len(noteList) != 1 || !strings.Contains(noteList[0], "prompt blocked by hook: blocked by policy") {
			t.Fatalf("Notice frames = %v, want one carrying the block reason", noteList)
		}
		// Nothing was sent and nothing was written: no provider request, no
		// session entries, and the prompt is not sitting in the queue either.
		if got := prov.requestCount(); got != 0 {
			t.Fatalf("provider requests after a blocked prompt = %d, want 0", got)
		}
		if got := store.entryCount(sessionID); got != 0 {
			t.Fatalf("session entries after a blocked prompt = %d, want 0", got)
		}
		if got := store.branchCalls + store.compactedCalls + store.saveCalls; got != 0 {
			t.Fatalf("session store writes after a blocked prompt = %d, want 0", got)
		}
		if got := hh.queueLen(); got != 0 {
			t.Fatalf("queue length after a blocked prompt = %d, want 0 (the prompt was popped, not re-queued)", got)
		}
		if got := hh.runIsNil(); !got {
			t.Fatal("the run slot was not cleared after a blocked prompt")
		}
	})

	t.Run("InstallSeams is installed once per run so a tool call dispatches one hook", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		marker := filepath.Join(t.TempDir(), "pretooluse.log")
		writeHooksConfig(t, hookSpec{
			event:   "PreToolUse",
			matcher: "^gate$",
			command: "echo dispatched >> '" + marker + "'",
		})
		prov := &gateScriptProvider{}
		gate := &gatedTool{started: make(chan struct{}), release: make(chan struct{})}
		h, err := New(Spec{
			Model:        "queue-test",
			ProviderName: "queue-test",
			Provider:     prov,
			Tools:        []agentcore.AgentTool{gate},
			Approve:      true,
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		log := newEventLog(hh)

		if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "call the gate tool"}); err != nil {
			t.Fatalf("Submit: %v", err)
		}
		select {
		case <-gate.started:
		case <-time.After(10 * time.Second):
			t.Fatal("the tool batch never started")
		}
		close(gate.release)
		waitFor(t, "the run to end", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
		})

		lines := nonEmptyLines(t, marker)
		if len(lines) != 1 {
			t.Fatalf("PreToolUse dispatches for one tool call = %d, want 1 (seams must be installed once per run): %v",
				len(lines), lines)
		}
	})

	t.Run("/new rebuilds the reminder registry from the carried-over tool set", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		todos := agenttool.NewTodoStore()
		todos.Set([]agenttool.TodoItem{{Content: "finish the migration", Status: agenttool.TodoPending}})
		prov := &recordingProvider{reply: "answer"}
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Provider:     prov,
			Tools:        []agentcore.AgentTool{&agenttool.TodoTool{Store: todos}},
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		log := newEventLog(hh)

		firstRegistry := hh.remindersSnapshot()
		if firstRegistry == nil {
			t.Fatal("assembly did not build a reminder registry for a todo tool")
		}
		if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "first"}); err != nil {
			t.Fatalf("Submit: %v", err)
		}
		waitFor(t, "the first run to end", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
		})
		if got := prov.requestsContaining("unfinished items"); got != 1 {
			t.Fatalf("requests carrying the todo reminder = %d, want 1", got)
		}

		if _, err := h.NewSession(context.Background()); err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		// A new session gets a fresh registry built from the carried-over tools:
		// the old session's hook-registered providers must not follow the
		// operator into this one.
		secondRegistry := hh.remindersSnapshot()
		if secondRegistry == nil {
			t.Fatal("/new did not rebuild the reminder registry")
		}
		if secondRegistry == firstRegistry {
			t.Fatal("/new reused the previous session's reminder registry")
		}
		if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "second"}); err != nil {
			t.Fatalf("Submit in the new session: %v", err)
		}
		waitFor(t, "the second run to end", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 2
		})
		// The rebuilt registry still reaches the todo store: two runs, two turns
		// carrying the reminder.
		if got := prov.requestsContaining("unfinished items"); got != 2 {
			t.Fatalf("requests carrying the todo reminder = %d, want 2 (one per session)", got)
		}
	})

	t.Run("SessionEnd and PreCompact observe the run, and a manual compact too", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		endMarker := filepath.Join(t.TempDir(), "sessionend.log")
		compactMarker := filepath.Join(t.TempDir(), "precompact.log")
		writeHooksConfig(t,
			hookSpec{event: "SessionEnd", command: "echo ended >> '" + endMarker + "'"},
			hookSpec{event: "PreCompact", command: "echo compacting >> '" + compactMarker + "'"},
		)
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Provider:     &failThenReplyProvider{reply: "## Goal\nfolded into a checkpoint"},
			SessionStore: newFakeStore(),
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		log := newEventLog(hh)

		// A run ends with AgentEndEvent, which the observer chain maps to
		// SessionEnd.
		if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "hello"}); err != nil {
			t.Fatalf("Submit: %v", err)
		}
		waitFor(t, "the run to end", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
		})
		waitFor(t, "the SessionEnd hook", func() bool { return len(nonEmptyLines(t, endMarker)) == 1 })
		if got := len(nonEmptyLines(t, compactMarker)); got != 0 {
			t.Fatalf("PreCompact fired on an ordinary run (%d lines)", got)
		}

		// A manual /compact runs the compaction event through the same chain, so
		// the PreCompact hook sees it with the manual trigger.
		hh.binding.agentCtx.Messages = fatMessages(40, 4000)
		if _, err := h.Compact(context.Background()); err != nil {
			t.Fatalf("Compact: %v", err)
		}
		waitFor(t, "the PreCompact hook", func() bool { return len(nonEmptyLines(t, compactMarker)) == 1 })
	})

	t.Run("every agent event is observed before it is translated", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		prov := &gateScriptProvider{}
		gate := &gatedTool{started: make(chan struct{}), release: make(chan struct{})}
		h, err := New(Spec{
			Model:        "queue-test",
			ProviderName: "queue-test",
			Provider:     prov,
			Tools:        []agentcore.AgentTool{gate},
			Approve:      true,
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)

		// Every frame the host emits, from two sources (the pump's direct sends
		// and the observer's own drain), under one lock.
		var mu sync.Mutex
		var frames []Event
		record := func(ev Event) {
			mu.Lock()
			frames = append(frames, ev)
			mu.Unlock()
		}
		go func() {
			for ev := range hh.Events() {
				record(ev)
			}
		}()

		// Wrap the observer chain before the run starts (so the pump reads a
		// stable value). The chain is what a plugin notifier and the hook
		// notifier are composed into.
		var observed atomic.Int64
		var translatedFirst atomic.Bool
		b := hh.currentBinding()
		if b.onEvent != nil {
			// No hooks are configured in this case, so the chain must be empty —
			// otherwise this test would wrap something else.
			t.Fatal("an unexpected observer chain is installed")
		}
		b.onEvent = func(ev agentcore.AgentEvent) {
			observed.Add(1)
			if _, ok := ev.(agentcore.ToolExecutionStartEvent); ok {
				// The pump observes first and translates second, so at this moment
				// no ToolStart frame for this call can have been emitted. Draining
				// the channel here is deterministic: the pump is this goroutine.
				for {
					select {
					case f := <-hh.Events():
						record(f)
						if ts, ok := f.(ToolStart); ok && ts.ID == "gate-1" {
							translatedFirst.Store(true)
						}
					default:
						return
					}
				}
			}
		}

		if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "run the gate"}); err != nil {
			t.Fatalf("Submit: %v", err)
		}
		select {
		case <-gate.started:
		case <-time.After(10 * time.Second):
			t.Fatal("the tool batch never started")
		}
		close(gate.release)
		waitFor(t, "the run to end", func() bool {
			mu.Lock()
			defer mu.Unlock()
			for _, ev := range frames {
				if _, ok := ev.(Done); ok {
					return true
				}
			}
			return false
		})

		if translatedFirst.Load() {
			t.Fatal("the ToolStart frame existed before the observer saw its event: translation ran first")
		}
		if observed.Load() == 0 {
			t.Fatal("the observer chain saw no events at all")
		}
		mu.Lock()
		toolStarts := 0
		toolEnds := 0
		for _, ev := range frames {
			switch f := ev.(type) {
			case ToolStart:
				if f.ID == "gate-1" {
					toolStarts++
				}
			case ToolEnd:
				if f.ID == "gate-1" {
					toolEnds++
				}
			}
		}
		mu.Unlock()
		if toolStarts != 1 || toolEnds != 1 {
			t.Fatalf("frames for the gate call = (%d ToolStart, %d ToolEnd), want (1, 1)", toolStarts, toolEnds)
		}
	})
}

// recordingProvider records every request and answers with a fixed text.
type recordingProvider struct {
	mu       sync.Mutex
	requests []provider.CompletionRequest
	reply    string
}

func (p *recordingProvider) Name() string             { return "recording" }
func (p *recordingProvider) Models() []provider.Model { return nil }

func (p *recordingProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	return textStream(ctx, p.reply), nil
}

func (p *recordingProvider) requestCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

// requestsContaining counts the recorded requests whose messages mention text.
func (p *recordingProvider) requestsContaining(text string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, r := range p.requests {
		for _, m := range r.Context.Messages {
			if strings.Contains(messageTextOf(m), text) {
				n++
				break
			}
		}
	}
	return n
}

// nonEmptyLines returns the non-empty lines of a marker file, or nil when the
// file does not exist yet.
func nonEmptyLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read %s: %v", path, err)
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}
