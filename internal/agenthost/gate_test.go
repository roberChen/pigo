package agenthost

// Tests for the host-side admission predicates behind Invoke (gate.go, spec
// §4.3 "invokeGate" / "slash 四态矩阵"): the three pure predicates and the gate
// as Invoke exercises it in each derived state.
//
// These are the P3 half of the G10 matrix. G10 itself (the full method × state
// table) is a P4 deliverable; what is pinned here is the predicate behaviour the
// 3d gate owns, so a regression in it cannot hide until P4.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
)

// TestP3_GatePredicates pins the three predicates as tables. They are the whole
// contract: every state decision in invokeGate is one of these answers.
func TestP3_GatePredicates(t *testing.T) {
	t.Run("commandWrites", func(t *testing.T) {
		writes := map[string]bool{
			"/model gpt":       true,
			"/think high":      true,
			"/effect x":        true,
			"/mcp srv on":      true,
			"/new":             true,
			"/resume abc":      true,
			"/reload":          true,
			"/rebuild":         true,
			"/compact":         true,
			"/trust":           true,
			"/sh ls":           true,
			"/models fetch":    true,
			"/models":          false,
			"/models fetch x ": false,
			"/status":          false,
			"/session":         false,
			"/memory":          false,
			"/perf":            false,
			"/help":            false,
			"/exit":            false,
			"/unknown":         false,
			"not a command":    false,
			"":                 false,
		}
		for line, want := range writes {
			if got := commandWrites(line); got != want {
				t.Errorf("commandWrites(%q) = %v, want %v", line, got, want)
			}
		}
	})

	t.Run("compactingAllows", func(t *testing.T) {
		cases := []struct {
			line     string
			inFlight bool
			want     bool
		}{
			{"/help", true, true},
			{"/help", false, true},
			{"/HELP", true, true}, // the allow-list folds case, the matching does not
			{"/exit", true, true},
			{"/quit", false, true},
			{"/status", true, false},
			{"/status", false, true},
			{"/session", true, false},
			{"/session", false, true},
			{"/memory", true, false},
			{"/memory", false, true},
			{"/perf", true, false},
			{"/perf", false, true},
			{"/perf reset", false, true},
			// /compact is admitted only between attempts: there it is the retry.
			{"/compact", true, false},
			{"/compact", false, true},
			{"/model x", false, false},
			{"/model x", true, false},
			{"/mcp srv on", false, false},
			{"/rebuild", false, false},
			{"/reload", false, false},
			{"/sh ls", false, false},
			{"/trust", false, false},
			{"/jobs", false, false},
			{"/models", false, false},
			{"/models fetch", false, false},
		}
		for _, c := range cases {
			if got := compactingAllows(c.line, c.inFlight); got != c.want {
				t.Errorf("compactingAllows(%q, %v) = %v, want %v", c.line, c.inFlight, got, c.want)
			}
		}
	})

	t.Run("idleOnly", func(t *testing.T) {
		needIdle := []string{"/mcp", "/mcp srv on", "/memory", "/status", "/perf", "/perf reset",
			"/session", "/compact", "/rebuild", "/reload", "/resume abc", "/new"}
		for _, line := range needIdle {
			if !idleOnly(line) {
				t.Errorf("idleOnly(%q) = false, want true", line)
			}
		}
		free := []string{"/help", "/model gpt", "/think high", "/effect x", "/trust", "/sh ls",
			"/jobs", "/models", "/models fetch", "/exit", "/skill s", "/unknown", "", "plain"}
		for _, line := range free {
			if idleOnly(line) {
				t.Errorf("idleOnly(%q) = true, want false", line)
			}
		}
	})

	t.Run("Invoke splits before the gate", func(t *testing.T) {
		// A line with no command name is not a command: it never reaches the gate
		// and never answers ErrBusy/ErrClosed, whichever state the host is in.
		h := newTestHost(t)
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		for _, line := range []string{"", "/", "   ", "no slash", "/ "} {
			if _, err := h.Invoke(context.Background(), line); !isErr(err, ErrNotACommand) {
				t.Errorf("Invoke(%q) = %v, want ErrNotACommand", line, err)
			}
		}
		if _, err := h.Invoke(context.Background(), "/no-such-command"); !isErr(err, ErrNotACommand) {
			t.Errorf("Invoke(/no-such-command) = %v, want ErrNotACommand", err)
		}
	})
}

// TestP3_GateByState drives Invoke through each derived state and checks the
// allow/refuse split the spec's slash matrix gives.
func TestP3_GateByState(t *testing.T) {
	t.Run("idle admits every known command", func(t *testing.T) {
		h := newTestHost(t)
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		ctx := context.Background()
		// /memory is deliberately not here: in P3 it is a front-end-only command
		// that is not in the shared registry, so the catalog answers
		// ErrNotACommand for it (spec §11.11).
		for _, line := range []string{"/help", "/models", "/status", "/session", "/perf", "/jobs", "/compact"} {
			if _, err := h.Invoke(ctx, line); err != nil {
				t.Errorf("Invoke(%q) in idle = %v, want nil", line, err)
			}
		}
	})

	t.Run("prompt admits the read-only and desired-config commands only", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		prov := &blockingProvider{started: make(chan struct{})}
		h, err := New(Spec{Model: "queue-test", ProviderName: "queue-test", Provider: prov, Reloader: newFakeReloader()}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		ctx := context.Background()
		if _, err := h.Submit(ctx, SubmitRequest{Raw: "go"}); err != nil {
			t.Fatalf("Submit: %v", err)
		}
		select {
		case <-prov.started:
		case <-time.After(10 * time.Second):
			t.Fatal("the run never reached the provider")
		}

		// Allowed while a run is in flight: help, the catalog read, and the two
		// setters that write only the desired generation.
		for _, line := range []string{"/help", "/models", "/model other-model", "/think high", "/effect x", "/trust"} {
			if _, err := h.Invoke(ctx, line); err != nil {
				t.Errorf("Invoke(%q) in prompt = %v, want nil", line, err)
			}
		}
		// A setter through Invoke really did update the desired generation.
		if pending := h.Snapshot().Pending; pending == nil || pending.ID != "other-model" {
			t.Fatalf("Snapshot.Pending = %+v after /model in prompt, want the new model", pending)
		}
		// The run keeps the generation it started with.
		if got := h.Snapshot().Model.ID; got != "queue-test" {
			t.Fatalf("Snapshot.Model.ID = %q, want the applied generation %q", got, "queue-test")
		}

		// Refused: everything that needs an idle session, plus /models fetch.
		refused := []string{"/status", "/session", "/memory", "/perf", "/compact", "/rebuild",
			"/reload", "/mcp srv on", "/models fetch", "/new", "/resume x"}
		for _, line := range refused {
			if _, err := h.Invoke(ctx, line); !isErr(err, ErrBusy) {
				t.Errorf("Invoke(%q) in prompt = %v, want ErrBusy", line, err)
			}
		}
		// The host is still healthy: the run is intact and the refused commands
		// changed nothing.
		if hh.activeRunID() == "" {
			t.Fatal("the run disappeared while commands were refused")
		}
	})

	t.Run("attempts-between admits the reports and the retry", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		prov := &failThenReplyProvider{failures: 1, reply: "answer"}
		h, err := New(Spec{Model: "test-model", ProviderName: "test-provider", Provider: prov, SessionStore: newFakeStore()}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		ctx := context.Background()
		hh.binding.agentCtx.Messages = fatMessages(40, 4000)
		if _, err := h.Compact(ctx); err == nil {
			t.Fatal("the first Compact succeeded, want the injected failure")
		}
		if snap := h.Snapshot(); snap.Operation != OpAttemptsBetween {
			t.Fatalf("Operation = %q, want attempts-between", snap.Operation)
		}

		// Between two attempts the gate admits /help and the read-only reports —
		// the operator may look at /status before deciding to retry.
		for _, line := range []string{"/help", "/status", "/session", "/perf"} {
			if _, err := h.Invoke(ctx, line); err != nil {
				t.Errorf("Invoke(%q) in attempts-between = %v, want nil", line, err)
			}
		}
		// Everything else is refused, including the read-only commands the
		// prompt state allows: /models, /jobs, /model, /trust all stay out while
		// the gate owns the session.
		for _, line := range []string{"/model x", "/think high", "/mcp srv on", "/rebuild",
			"/reload", "/sh echo hi", "/trust", "/models fetch", "/models", "/jobs", "/new", "/resume x"} {
			if _, err := h.Invoke(ctx, line); !isErr(err, ErrBusy) {
				t.Errorf("Invoke(%q) in attempts-between = %v, want ErrBusy", line, err)
			}
		}
		// /compact there is the retry: it is admitted and it clears the gate.
		if _, err := h.Invoke(ctx, "/compact"); err != nil {
			t.Fatalf("Invoke(/compact) in attempts-between = %v, want the retry to run", err)
		}
		if snap := h.Snapshot(); snap.Gate.Active {
			t.Fatalf("gate after the retry = %+v, want it cleared", snap.Gate)
		}
	})

	t.Run("a compaction attempt in flight admits /help only", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		prov := &blockingSummaryProvider{started: make(chan struct{}), release: make(chan struct{})}
		h, err := New(Spec{Model: "test-model", ProviderName: "test-provider", Provider: prov, SessionStore: newFakeStore()}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		ctx := context.Background()
		hh.binding.agentCtx.Messages = fatMessages(40, 4000)

		done := make(chan error, 1)
		go func() {
			_, err := h.Compact(ctx)
			done <- err
		}()
		select {
		case <-prov.started:
		case <-time.After(10 * time.Second):
			t.Fatal("the compaction attempt never reached the provider")
		}
		if snap := h.Snapshot(); snap.Operation != OpCompactAttempt {
			t.Fatalf("Operation = %q, want compact-attempt", snap.Operation)
		}

		if _, err := h.Invoke(ctx, "/help"); err != nil {
			t.Errorf("Invoke(/help) during a compaction attempt = %v, want nil", err)
		}
		for _, line := range []string{"/status", "/session", "/memory", "/perf", "/compact",
			"/model x", "/think high", "/mcp srv on", "/rebuild", "/reload", "/sh echo hi", "/trust"} {
			if _, err := h.Invoke(ctx, line); !isErr(err, ErrBusy) {
				t.Errorf("Invoke(%q) during a compaction attempt = %v, want ErrBusy", line, err)
			}
		}
		// Cancel ends the attempt; the gate stays sticky.
		if !h.Cancel() {
			t.Fatal("Cancel() = false during a compaction attempt")
		}
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the compaction attempt did not end after Cancel")
		}
		if snap := h.Snapshot(); snap.Operation != OpAttemptsBetween || !snap.Gate.Active {
			t.Fatalf("after a cancelled attempt: (%q, gate %+v), want attempts-between with the gate still set",
				snap.Operation, snap.Gate)
		}
	})

	t.Run("maintenance refuses every command", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		r := newFakeReloader()
		r.block()
		h, err := New(Spec{Model: "test-model", ProviderName: "test-provider", Reloader: r}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		ctx := context.Background()

		done := make(chan error, 1)
		go func() {
			_, err := h.Reload(ctx)
			done <- err
		}()
		select {
		case <-r.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the reload never started")
		}
		for _, line := range []string{"/help", "/models", "/status", "/jobs", "/model x", "/compact", "/sh ls"} {
			if _, err := h.Invoke(ctx, line); !isErr(err, ErrBusy) {
				t.Errorf("Invoke(%q) during a reload = %v, want ErrBusy", line, err)
			}
		}
		r.unblock()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Reload: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the reload never finished")
		}
		// The session is usable again.
		if _, err := h.Invoke(ctx, "/help"); err != nil {
			t.Errorf("Invoke(/help) after the reload = %v, want nil", err)
		}
	})

	t.Run("/sh in flight refuses writes and admits reads", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		sh, err := newTestShell(t)
		if err != nil {
			t.Fatalf("sessionshell.New: %v", err)
		}
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			Tools:        []agentcore.AgentTool{&agenttool.BashTool{Shell: sh}},
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		hh := h.(*agentHost)
		ctx := context.Background()

		shDone := make(chan error, 1)
		go func() {
			_, err := hh.Invoke(ctx, "/sh sleep 30")
			shDone <- err
		}()
		waitFor(t, "the /sh registration", func() bool { return h.Snapshot().ShellBusy })

		for _, line := range []string{"/help", "/models", "/status", "/jobs"} {
			if _, err := h.Invoke(ctx, line); err != nil {
				t.Errorf("Invoke(%q) while /sh is in flight = %v, want nil", line, err)
			}
		}
		for _, line := range []string{"/model x", "/compact", "/trust", "/reload", "/mcp srv on", "/models fetch"} {
			if _, err := h.Invoke(ctx, line); !isErr(err, ErrBusy) {
				t.Errorf("Invoke(%q) while /sh is in flight = %v, want ErrBusy", line, err)
			}
		}
		// Close is the way out of a long /sh. (Cancel also cancels /sh since
		// spec-host-standard-interface §3.3 item 6; Close is exercised here because
		// this case is about the close protocol's shell grace.)
		if err := h.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		select {
		case err := <-shDone:
			if err != nil {
				t.Fatalf("/sh returned %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("/sh never returned after Close")
		}
	})
}

// blockingSummaryProvider holds its first stream call open until the test
// releases it or the attempt's context ends, so a compaction attempt can be
// observed in flight.
type blockingSummaryProvider struct {
	mu      sync.Mutex
	calls   int
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *blockingSummaryProvider) Name() string             { return "blocking-summary" }
func (p *blockingSummaryProvider) Models() []provider.Model { return nil }

func (p *blockingSummaryProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	first := false
	p.mu.Lock()
	p.calls++
	if p.calls == 1 {
		first = true
	}
	p.mu.Unlock()
	if first {
		p.once.Do(func() { close(p.started) })
		select {
		case <-p.release:
			return textStream(ctx, "## Goal\nfolded into a checkpoint"), nil
		case <-ctx.Done():
			return nil, errors.Join(errors.New("summarizer interrupted"), ctx.Err())
		}
	}
	return textStream(ctx, "answer"), nil
}
