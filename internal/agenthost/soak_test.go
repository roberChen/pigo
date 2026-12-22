package agenthost

// This file implements the env-gated in-process soak for the host split
// (spec-tui-host-split §9). The longstay harness drives `pigo serve` over the
// wire; this test drives the same Host API in-process under -race, so the
// state-machine, maintenance, interactive-tool, question and shutdown paths
// changed by the split stay in the soak loop instead of only in single-shot
// unit tests.
//
// It is skipped unless PIGO_SOAK=1. PIGO_SOAK_DURATION bounds the run (Go
// duration, default 30s) and PIGO_SOAK_SEED picks the deterministic scenario
// order (default 1), so a failure can be reproduced by re-running with the same
// seed and a longer duration.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/mcp"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
)

// soakGate reads the soak knobs and skips the test unless PIGO_SOAK is set.
func soakGate(t *testing.T) (time.Duration, int64) {
	t.Helper()
	if os.Getenv("PIGO_SOAK") == "" {
		t.Skip("soak test: set PIGO_SOAK=1 (optional PIGO_SOAK_DURATION, PIGO_SOAK_SEED)")
	}
	duration := 30 * time.Second
	if v := os.Getenv("PIGO_SOAK_DURATION"); v != "" {
		parsed, err := time.ParseDuration(v)
		if err != nil || parsed <= 0 {
			t.Fatalf("PIGO_SOAK_DURATION %q: want a positive Go duration", v)
		}
		duration = parsed
	}
	var seed int64 = 1
	if v := os.Getenv("PIGO_SOAK_SEED"); v != "" {
		parsed, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			t.Fatalf("PIGO_SOAK_SEED %q: %v", v, err)
		}
		seed = parsed
	}
	return duration, seed
}

// soakRun carries one test's shared handles into the scenarios.
type soakRun struct {
	t   *testing.T
	ctx context.Context
	rng *rand.Rand
	// llm and llmProvider are the shared loopback gateway the configuration
	// scenario switches between; mcpURL is the shared MCP endpoint its /mcp
	// scenario dials. Starting them once per soak keeps the per-round hosts cheap.
	llm         *p4Server
	llmProvider string
	mcpURL      string
}

// TestSoak_HostLifecycle cycles a fresh host through every lifecycle scenario
// until PIGO_SOAK_DURATION elapses. Each scenario owns its host, closes it with
// a bounded budget and asserts the resulting snapshot, so a leaked goroutine or
// wedged operation surfaces as a failed Close or a stuck wait rather than an
// accumulating pile of state.
func TestSoak_HostLifecycle(t *testing.T) {
	duration, seed := soakGate(t)
	t.Setenv("PIGO_HOME", t.TempDir())

	run := &soakRun{t: t, ctx: context.Background(), rng: rand.New(rand.NewSource(seed))}
	run.llm = newP4Server(t)
	run.llmProvider = "soak-p4"
	p4Gateway(t, run.llmProvider, run.llm.baseURL(), []p4Model{
		{id: soakModelA, vision: false},
		{id: soakModelB, vision: true},
	})
	run.mcpURL = g10MCPServerURL(t, nil, nil)
	scenarios := []struct {
		name string
		run  func()
	}{
		{"submit_done", run.submitDone},
		{"queue_while_busy", run.queueWhileBusy},
		{"cancel_active_run", run.cancelActiveRun},
		{"maintenance", run.maintenance},
		{"session_switch", run.sessionSwitch},
		{"config_and_reports", run.configAndReports},
		{"interactive_tool", run.interactiveTool},
		{"question_prompt", run.questionPrompt},
		{"auto_compact", run.autoCompact},
		{"reload_paths", run.reloadPaths},
		{"close_mid_run", run.closeMidRun},
		{"close_mid_interactive", run.closeMidInteractive},
		{"config_generation", run.configGeneration},
		{"queue_gate_compact", run.queueGateCompact},
		{"sh_command", run.shCommand},
		{"mcp_switch", run.mcpSwitch},
		{"skills_prompt", run.skillsPrompt},
		{"interactive_bridge", run.interactiveBridge},
		{"save_warning", run.saveWarning},
		{"subagent_close", run.subagentClose},
		{"report_window", run.reportWindow},
		{"close_variants", run.closeVariants},
		{"permission_denied", run.permissionDenied},
	}

	deadline := time.Now().Add(duration)
	counts := make([]int, len(scenarios))
	rounds := 0
	for time.Now().Before(deadline) {
		for _, idx := range run.rng.Perm(len(scenarios)) {
			if time.Now().After(deadline) {
				break
			}
			scenarios[idx].run()
			counts[idx]++
			rounds++
		}
	}
	t.Logf("agenthost soak: rounds=%d seed=%d counts=%v", rounds, seed, counts)
	if rounds == 0 {
		t.Fatal("soak ran no scenario within the requested duration")
	}
}

// soakNewHost builds a host with the shared defaults and no t.Cleanup: the
// scenarios close it themselves so a long run does not retain every host until
// the test returns.
func soakNewHost(t *testing.T, prov provider.Provider, prompter Prompter, extra func(*Spec)) (*agentHost, *eventLog) {
	t.Helper()
	hh := soakNewHostOnly(t, prov, prompter, extra)
	return hh, newEventLog(hh)
}

// soakNewHostOnly is soakNewHost without an eventLog: the scenarios that drain
// Events with recordRun need to be the channel's only reader, or frames split
// between the two drains.
func soakNewHostOnly(t *testing.T, prov provider.Provider, prompter Prompter, extra func(*Spec)) *agentHost {
	t.Helper()
	spec := Spec{
		Model:        "soak-model",
		ProviderName: "soak-provider",
		Provider:     prov,
		Reloader:     newFakeReloader(),
		// The soak stands in for a trusted local session started with
		// --approve: the permission gate (authorizeToolCall) classifies every
		// test-local tool such as probeTool as side_effect, so without this
		// seed every tool call in a temp PIGO_HOME would be blocked as
		// untrusted and the interactive/degrade scenarios would never reach a
		// ToolStart. The untrusted denial path itself is covered by the
		// permissionDenied scenario below, which sets Approve back to false and
		// installs a denying Approver.
		Approve: true,
	}
	if extra != nil {
		extra(&spec)
	}
	h, err := New(spec, prompter)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return h.(*agentHost)
}

// soakCloseHost closes a host within a bounded budget and waits for the event
// stream to drain.
func soakCloseHost(t *testing.T, h Host, log *eventLog) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitFor(t, "the host event stream to close", log.streamsClosed)
}

// soakCloseRun is soakCloseHost for scenarios that drain Events with
// recordRun instead of an eventLog.
func soakCloseRun(t *testing.T, h Host, rec *runRecorder) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-rec.closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the host event stream did not close")
	}
}

func isDoneFrame(ev Event) bool {
	_, ok := ev.(Done)
	return ok
}

func doneFrames(frames []Event) []Done {
	var out []Done
	for _, ev := range frames {
		if d, ok := ev.(Done); ok {
			out = append(out, d)
		}
	}
	return out
}

func soakAssertIdle(t *testing.T, h *agentHost, what string) {
	t.Helper()
	// A run's Done frame is emitted from the pump BEFORE the deferred finish
	// clears the slot and publishes the idle snapshot. Poll for the published
	// state rather than reading it in the instant Done arrives; synchronous
	// maintenance ops settle before returning and pass on the first read.
	deadline := time.Now().Add(10 * time.Second)
	var snap Snapshot
	for {
		snap = h.Snapshot()
		if snap.Operation == OpIdle && !snap.Busy && !snap.Running && snap.InputQueueable {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: snapshot = %+v, want idle with queueable input", what, snap)
		}
		time.Sleep(time.Millisecond)
	}
	if snap.CompactOwnsKeyboard || snap.Gate.Active || snap.ShellBusy {
		t.Fatalf("%s: idle snapshot = %+v, want no compact/gate/shell flags", what, snap)
	}
	soakAssertIdleInvariants(t, h, what)
	if h.queueLen() != 0 {
		t.Fatalf("%s: queue length = %d, want 0", what, h.queueLen())
	}
}

// soakAssertIdleInvariants is the idle half of soakAssertSnapshotInvariants,
// separated so soakAssertIdle can call it without importing a second copy of the
// idle predicate.
func soakAssertIdleInvariants(t *testing.T, h *agentHost, what string) {
	t.Helper()
	s := h.Snapshot()
	if s.Operation != OpIdle || s.Busy || s.Running || !s.InputQueueable || s.CompactOwnsKeyboard || s.Gate.Active {
		t.Fatalf("%s: idle snapshot = %+v, want only InputQueueable set", what, s)
	}
}

func (r *soakRun) submitDone() {
	prov := &g10ScriptProvider{reply: "soak answer"}
	h, log := soakNewHost(r.t, prov, nil, nil)
	defer soakCloseHost(r.t, h, log)

	prompt := fmt.Sprintf("soak prompt %d", r.rng.Intn(1_000_000))
	res, err := h.Submit(r.ctx, SubmitRequest{Raw: prompt})
	if err != nil || res.State != SubmitStarted {
		r.t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(r.t, "the run to finish", func() bool { return log.count(isDoneFrame) == 1 })
	if n := runStartedMatches(log.snapshot(), prompt); n != 1 {
		r.t.Fatalf("RunStarted frames for %q = %d, want 1", prompt, n)
	}
	if done := doneFrames(log.snapshot()); done[0].Err != nil {
		r.t.Fatalf("Done.Err = %v, want nil", done[0].Err)
	}
	soakAssertIdle(r.t, h, "after submit_done")
}

func (r *soakRun) queueWhileBusy() {
	prov := &g10ScriptProvider{hold: make(chan struct{})}
	h, log := soakNewHost(r.t, prov, nil, nil)
	defer soakCloseHost(r.t, h, log)

	first, err := h.Submit(r.ctx, SubmitRequest{Raw: "first"})
	if err != nil || first.State != SubmitStarted {
		r.t.Fatalf("Submit(first) = (%+v, %v), want SubmitStarted", first, err)
	}
	waitFor(r.t, "the first request to reach the provider", func() bool { return prov.requestCount() == 1 })

	second, err := h.Submit(r.ctx, SubmitRequest{Raw: "second"})
	if err != nil || second.State != SubmitQueued || second.QueueID == 0 {
		r.t.Fatalf("Submit(second) = (%+v, %v), want SubmitQueued with an id", second, err)
	}
	if second.RunID != "" {
		r.t.Fatalf("SubmitQueued RunID = %q, want empty", second.RunID)
	}

	close(prov.hold)
	// A queued prompt is steering the run in flight, not a second run: the loop
	// consumes it at the next steering boundary, so the same RunID has two turns
	// and one Done.
	waitFor(r.t, "the run to consume the queued prompt", func() bool {
		return log.count(isDoneFrame) == 1 &&
			log.count(func(ev Event) bool { _, ok := ev.(TurnEnd); return ok }) == 2
	})
	if n := runStartedMatches(log.snapshot(), "first"); n != 1 {
		r.t.Fatalf("RunStarted frames for the first prompt = %d, want 1", n)
	}
	ups := queueUpdates(log.snapshot())
	if len(ups) != 2 || len(ups[0].Items) != 1 || ups[0].Items[0].Text != "second" || len(ups[1].Items) != 0 {
		r.t.Fatalf("QueueUpdate frames = %+v, want [second] then []", ups)
	}
	if req := prov.lastRequest(); len(req.Context.Messages) == 0 {
		r.t.Fatal("the steering request carried no messages")
	}
	soakAssertIdle(r.t, h, "after queue_while_busy")
}

func (r *soakRun) cancelActiveRun() {
	prov := &g10ScriptProvider{hold: make(chan struct{})}
	h, log := soakNewHost(r.t, prov, nil, nil)
	defer soakCloseHost(r.t, h, log)

	res, err := h.Submit(r.ctx, SubmitRequest{Raw: "cancel me"})
	if err != nil || res.State != SubmitStarted {
		r.t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(r.t, "the run to reach the provider", func() bool { return prov.requestCount() == 1 })
	if !h.Cancel() {
		r.t.Fatal("Cancel() = false with a run in flight")
	}
	waitFor(r.t, "the cancelled run to finish", func() bool { return log.count(isDoneFrame) == 1 })
	done := doneFrames(log.snapshot())[0]
	if done.RunID != res.RunID {
		r.t.Fatalf("Done.RunID = %q, want %q", done.RunID, res.RunID)
	}
	// The g10ScriptProvider still holds its channel, so the run could only
	// have ended because Cancel reached its context; the loop reports a clean
	// abort, hence Done.Err is not required to be non-nil here.
	if h.Cancel() {
		r.t.Fatal("Cancel() = true after the run ended")
	}
	soakAssertIdle(r.t, h, "after cancel_active_run")
}

func (r *soakRun) maintenance() {
	store := newFakeStore()
	reloader := newFakeReloader()
	reloader.setOutcome(ReloadOutcome{Summary: []string{"soak reload"}}, nil)
	prov := &textReplyProvider{text: "## Goal\nfolded into a checkpoint"}
	h, log := soakNewHost(r.t, prov, nil, func(spec *Spec) {
		spec.SessionStore = store
		spec.Reloader = reloader
	})
	defer soakCloseHost(r.t, h, log)

	h.stateMu.Lock()
	h.binding.agentCtx.Messages = fatMessages(40, 4000)
	h.stateMu.Unlock()

	res, err := h.Compact(r.ctx)
	if err != nil {
		r.t.Fatalf("Compact: %v", err)
	}
	if !res.Applied || res.NoOp {
		r.t.Fatalf("Compact result = %+v, want an applied compaction", res)
	}
	soakAssertIdle(r.t, h, "after Compact")

	// Rebuild collapses the already-compacted context from its checkpoint (or
	// re-summarizes when none is available). Either way it must settle back to
	// idle and leave the host usable.
	if _, err := h.Rebuild(r.ctx); err != nil {
		r.t.Fatalf("Rebuild: %v", err)
	}
	soakAssertIdle(r.t, h, "after Rebuild")

	reload, err := h.Reload(r.ctx)
	if err != nil {
		r.t.Fatalf("Reload: %v", err)
	}
	if len(reload.Summary) != 1 || reload.Summary[0] != "soak reload" {
		r.t.Fatalf("Reload.Summary = %v, want [soak reload]", reload.Summary)
	}
	soakAssertIdle(r.t, h, "after Reload")

	// The host must still accept work after a maintenance cycle.
	if res, err := h.Submit(r.ctx, SubmitRequest{Raw: "after maintenance"}); err != nil || res.State != SubmitStarted {
		r.t.Fatalf("Submit after maintenance = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(r.t, "the post-maintenance run to finish", func() bool { return log.count(isDoneFrame) == 1 })
	soakAssertIdle(r.t, h, "after post-maintenance run")
}

func (r *soakRun) sessionSwitch() {
	prov := &g10ScriptProvider{reply: "soak session answer"}
	store := newFakeStore()
	h, log := soakNewHost(r.t, prov, nil, func(spec *Spec) { spec.SessionStore = store })
	defer soakCloseHost(r.t, h, log)

	firstID := h.Snapshot().Session.ID
	if firstID == "" {
		r.t.Fatal("the initial session has no id")
	}
	if res, err := h.Submit(r.ctx, SubmitRequest{Raw: "remember me"}); err != nil || res.State != SubmitStarted {
		r.t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(r.t, "the first session run to finish", func() bool { return log.count(isDoneFrame) == 1 })

	if _, err := h.NewSession(r.ctx); err != nil {
		r.t.Fatalf("NewSession: %v", err)
	}
	secondID := h.Snapshot().Session.ID
	if secondID == "" || secondID == firstID {
		r.t.Fatalf("NewSession id = %q, want a fresh id (was %q)", secondID, firstID)
	}
	soakAssertIdle(r.t, h, "after NewSession")

	sessions, err := h.ListSessions(r.ctx, 10)
	if err != nil {
		r.t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) == 0 {
		r.t.Fatal("ListSessions returned nothing after two sessions existed")
	}

	if _, err := h.Resume(r.ctx, firstID); err != nil {
		r.t.Fatalf("Resume(%q): %v", firstID, err)
	}
	if got := h.Snapshot().Session.ID; got != firstID {
		r.t.Fatalf("Resume left the host on %q, want %q", got, firstID)
	}
	soakAssertIdle(r.t, h, "after Resume")

	if _, err := h.Resume(r.ctx, "soak-missing-session"); err == nil {
		r.t.Fatal("Resume of a missing session returned nil error")
	}
	if got := h.Snapshot().Session.ID; got != firstID {
		r.t.Fatalf("a failed Resume moved the session to %q, want %q", got, firstID)
	}
}

func (r *soakRun) configAndReports() {
	h, log := soakNewHost(r.t, &g10ScriptProvider{}, nil, func(spec *Spec) { spec.SessionStore = newFakeStore() })
	defer soakCloseHost(r.t, h, log)

	// The setters write the desired generation; it is applied on the next run
	// (or a reload), so idle snapshots carry it under Pending.
	const soakModel = "openai/gpt-4o-mini"
	if res, err := h.SetModel(r.ctx, soakModel); err != nil {
		r.t.Fatalf("SetModel: %v", err)
	} else if res.Snapshot.Pending == nil || res.Snapshot.Pending.ID != soakModel {
		r.t.Fatalf("SetModel Pending = %+v, want %q (text %q)", res.Snapshot.Pending, soakModel, res.Text)
	}
	thinking := []agentcore.ThinkingLevel{agentcore.ThinkingLow, agentcore.ThinkingMedium, agentcore.ThinkingHigh}[r.rng.Intn(3)]
	if res, err := h.SetThinking(r.ctx, thinking); err != nil {
		r.t.Fatalf("SetThinking(%q): %v", thinking, err)
	} else if res.Snapshot.Pending == nil || res.Snapshot.Pending.Thinking != thinking {
		r.t.Fatalf("SetThinking Pending = %+v, want level %q", res.Snapshot.Pending, thinking)
	}
	if _, err := h.FetchModels(r.ctx); err != nil {
		r.t.Fatalf("FetchModels: %v", err)
	}
	if _, err := h.ListModels(r.ctx); err != nil {
		r.t.Fatalf("ListModels: %v", err)
	}
	_ = h.ListSkills()
	_ = h.Skills()
	_ = h.Commands()
	_ = h.ResumeHint()
	_, _ = h.SubAgentsSnapshot()
	if _, ok := h.SkillDetail("soak-no-such-skill"); ok {
		r.t.Fatal("SkillDetail on an unknown skill reported ok")
	}
	if out, err := h.ComposePrompt("soak prompt", []SkillSelection{{Name: "soak-missing"}}); err != nil {
		r.t.Fatalf("ComposePrompt: %v", err)
	} else if out.Prompt != "soak prompt" || len(out.Missing) != 1 {
		r.t.Fatalf("ComposePrompt = %+v, want the unchanged prompt with one missing skill", out)
	}

	for _, report := range []struct {
		name string
		call func() (string, error)
	}{
		{"StatusReport", h.StatusReport},
		{"SessionReport", h.SessionReport},
		{"MemoryReport", h.MemoryReport},
		{"PerfReport", func() (string, error) { return h.PerfReport(false) }},
	} {
		if _, err := report.call(); err != nil {
			r.t.Fatalf("%s in idle: %v", report.name, err)
		}
	}
	if view, err := h.SessionView(); err != nil {
		r.t.Fatalf("SessionView: %v", err)
	} else if view.Snapshot.Session.ID == "" {
		r.t.Fatal("SessionView returned an empty session id")
	}

	for _, line := range []string{"/help", "/status", "/session", "/perf", "/model", "/models", "/think", "/jobs", "/mcp"} {
		if _, err := h.Invoke(r.ctx, line); err != nil {
			r.t.Fatalf("Invoke(%q): %v", line, err)
		}
	}
	if _, err := h.Invoke(r.ctx, "/soak-not-a-command"); !errors.Is(err, ErrNotACommand) {
		r.t.Fatalf("Invoke(unknown) = %v, want ErrNotACommand", err)
	}
	soakAssertIdle(r.t, h, "after config_and_reports")
}

func (r *soakRun) interactiveTool() {
	waited := make(chan bool, 1)
	recvErr := make(chan error, 1)
	gotInput := make(chan agentcore.ToolInput, 1)
	tool := &probeTool{name: "soak_interactive"}
	tool.body = func(ctx context.Context, _ string, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		sess, ok := agentcore.ToolSessionFromContext(ctx)
		if !ok {
			return textResult("no tool session"), nil
		}
		attached := sess.WaitAttached(ctx, 5*time.Second)
		waited <- attached
		if !attached {
			return textResult("nobody attached"), nil
		}
		sess.Send(agentcore.ToolView{Kind: "soak", Text: "soak-view-text"})
		// A tool that claimed its session speaks for itself: the executor's
		// onUpdate bridge must not duplicate its output into the conflating slot.
		if onUpdate != nil {
			onUpdate(textResult("claimed-bridge-must-not-appear"))
		}
		recvCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		in, err := sess.Recv(recvCtx)
		recvErr <- err
		if err != nil {
			return agentcore.AgentToolResult{}, err
		}
		gotInput <- in
		return textResult("interactive done"), nil
	}
	prov := &toolCallProvider{toolName: tool.name, callID: "soak-call-1"}
	h := soakNewHostOnly(r.t, prov, nil, func(spec *Spec) { spec.Tools = []agentcore.AgentTool{tool} })

	attached := make(chan ToolAttachment, 1)
	attachErr := make(chan error, 1)
	rec := recordRun(h)
	rec.onStart = func(ts ToolStart) {
		att, err := h.AttachTool(ts.ID)
		if err != nil {
			attachErr <- err
			return
		}
		attached <- att
	}
	if res, err := h.Submit(r.ctx, SubmitRequest{Raw: "go"}); err != nil || res.State != SubmitStarted {
		r.t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	var att ToolAttachment
	select {
	case err := <-attachErr:
		r.t.Fatalf("AttachTool: %v", err)
	case att = <-attached:
	case <-time.After(15 * time.Second):
		r.t.Fatal("no ToolStart frame arrived")
	}
	// A second front-end cannot attach to the same live call.
	if _, err := h.AttachTool("soak-call-1"); !errors.Is(err, ErrAttached) {
		r.t.Fatalf("second AttachTool = %v, want ErrAttached", err)
	}
	if got := <-waited; !got {
		r.t.Fatal("WaitAttached returned false although a front-end attached")
	}
	select {
	case frame := <-att.Views:
		if !strings.Contains(frame.View.Text, "soak-view-text") {
			r.t.Fatalf("tool view = %+v, want the sent text", frame)
		}
		if strings.Contains(frame.View.Text, "claimed-bridge-must-not-appear") {
			r.t.Fatalf("the executor bridge duplicated a claimed session's frame: %q", frame.View.Text)
		}
	case <-time.After(10 * time.Second):
		r.t.Fatal("no tool view frame arrived")
	}

	detachVariant := r.rng.Intn(2) == 0
	if detachVariant {
		att.Detach()
		select {
		case err := <-recvErr:
			if !errors.Is(err, agentcore.ErrDetached) {
				r.t.Fatalf("Recv after Detach = %v, want ErrDetached", err)
			}
		case <-time.After(15 * time.Second):
			r.t.Fatal("the tool did not observe the detach")
		}
	} else {
		if err := att.Send(agentcore.ToolInput{Kind: "key", Data: []byte("x")}); err != nil {
			r.t.Fatalf("Send: %v", err)
		}
		select {
		case err := <-recvErr:
			if err != nil {
				r.t.Fatalf("Recv = %v, want nil", err)
			}
		case <-time.After(15 * time.Second):
			r.t.Fatal("the tool did not receive the input")
		}
		if in := <-gotInput; in.Kind != "key" {
			r.t.Fatalf("tool input Kind = %q, want key", in.Kind)
		}
	}
	rec.waitDone(r.t)
	if _, err := h.AttachTool("soak-call-1"); !errors.Is(err, ErrNoSuchCall) {
		r.t.Fatalf("AttachTool after ToolEnd = %v, want ErrNoSuchCall", err)
	}

	ends := rec.framesOf(func(ev Event) bool { _, ok := ev.(ToolEnd); return ok })
	if len(ends) != 1 {
		all := rec.framesOf(func(Event) bool { return true })
		types := make([]string, len(all))
		for i, ev := range all {
			types[i] = fmt.Sprintf("%T", ev)
		}
		r.t.Fatalf("ToolEnd frames = %d, want 1 (detach=%v all=%v)", len(ends), detachVariant, types)
	}
	if detachVariant {
		if te := ends[0].(ToolEnd); te.OK {
			r.t.Fatalf("ToolEnd.OK = true after a detach, want false (result %q)", te.Result)
		}
	} else if te := ends[0].(ToolEnd); !te.OK || !strings.Contains(te.Result, "interactive done") {
		r.t.Fatalf("ToolEnd = %+v, want OK with the tool result", te)
	}
	soakAssertIdle(r.t, h, "after interactive_tool")
	soakCloseRun(r.t, h, rec)
}

// soakPrompter answers a question batch, or blocks until the run is cancelled.
type soakPrompter struct {
	mu      sync.Mutex
	asks    int
	entered chan agentcore.AskRequest
	answer  func(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error)
}

func (p *soakPrompter) Ask(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error) {
	p.mu.Lock()
	p.asks++
	p.mu.Unlock()
	if p.entered != nil {
		select {
		case p.entered <- req:
		default:
		}
	}
	return p.answer(ctx, req)
}

// soakToolCallProvider opens one tool call on its first turn and answers with
// plain text after it, with caller-supplied arguments so the question tool's own
// schema is exercised.
type soakToolCallProvider struct {
	toolName string
	args     string
	mu       sync.Mutex
	turns    int
}

func (p *soakToolCallProvider) Name() string             { return "soak-tool-provider" }
func (p *soakToolCallProvider) Models() []provider.Model { return nil }

func (p *soakToolCallProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	turn := p.turns
	p.turns++
	p.mu.Unlock()
	msg := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn}
	if turn == 0 {
		msg.StopReason = agentcore.StopReasonToolUse
		msg.Content = agentcore.ContentList{agentcore.NewToolCallContent("soak-question-1", p.toolName, json.RawMessage(p.args))}
	} else {
		msg.Content = agentcore.ContentList{agentcore.NewTextContent("answered")}
	}
	stream := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = stream.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		stream.Close()
	}()
	return stream, nil
}

func (r *soakRun) questionPrompt() {
	args := `{"questions":[{"question":"soak question?","options":["yes","no"]}]}`
	prov := &soakToolCallProvider{toolName: "question", args: args}
	cancelVariant := r.rng.Intn(2) == 0

	var prompter *soakPrompter
	if cancelVariant {
		entered := make(chan agentcore.AskRequest, 1)
		prompter = &soakPrompter{
			entered: entered,
			answer: func(ctx context.Context, _ agentcore.AskRequest) (agentcore.AskResponse, error) {
				<-ctx.Done()
				return agentcore.AskResponse{}, ctx.Err()
			},
		}
		h, log := soakNewHost(r.t, prov, prompter, func(spec *Spec) {
			spec.Tools = []agentcore.AgentTool{&agenttool.QuestionTool{}}
		})
		defer soakCloseHost(r.t, h, log)

		res, err := h.Submit(r.ctx, SubmitRequest{Raw: "ask"})
		if err != nil || res.State != SubmitStarted {
			r.t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
		}
		select {
		case <-entered:
		case <-time.After(15 * time.Second):
			r.t.Fatal("the question tool never reached the prompter")
		}
		if !h.Cancel() {
			r.t.Fatal("Cancel() = false while the question was pending")
		}
		waitFor(r.t, "the cancelled question run to finish", func() bool { return log.count(isDoneFrame) == 1 })
		soakAssertIdle(r.t, h, "after cancelled question")
		return
	}

	prompter = &soakPrompter{answer: func(_ context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error) {
		answers := make([]agentcore.AskAnswer, len(req.Questions))
		for i := range answers {
			answers[i] = agentcore.AskAnswer{Selected: []string{"yes"}, Text: "soak answer"}
		}
		return agentcore.AskResponse{Answers: answers}, nil
	}}
	h, log := soakNewHost(r.t, prov, prompter, func(spec *Spec) {
		spec.Tools = []agentcore.AgentTool{&agenttool.QuestionTool{}}
	})
	defer soakCloseHost(r.t, h, log)

	if res, err := h.Submit(r.ctx, SubmitRequest{Raw: "ask"}); err != nil || res.State != SubmitStarted {
		r.t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(r.t, "the question run to finish", func() bool { return log.count(isDoneFrame) == 1 })
	if prompter.asks != 1 {
		r.t.Fatalf("prompter asks = %d, want 1", prompter.asks)
	}
	var sawAnswer bool
	for _, ev := range log.snapshot() {
		if te, ok := ev.(ToolEnd); ok && te.OK && strings.Contains(te.Result, "soak answer") {
			sawAnswer = true
		}
	}
	if !sawAnswer {
		r.t.Fatal("no ToolEnd carried the operator's answer")
	}
	if done := doneFrames(log.snapshot())[0]; done.Err != nil {
		r.t.Fatalf("Done.Err = %v, want nil", done.Err)
	}
	soakAssertIdle(r.t, h, "after answered question")
}

func (r *soakRun) autoCompact() {
	prov := newAutoCompactProvider()
	h, log := soakNewHost(r.t, prov, nil, func(spec *Spec) {
		spec.Model = "compact-test"
		spec.ProviderName = "compact-test"
		spec.ContextWindow = autoCompactWindow
	})
	defer soakCloseHost(r.t, h, log)
	defer prov.releaseSummary()

	requireAutoCompactPreconditions(r.t, h)
	if res, err := h.Submit(r.ctx, SubmitRequest{Raw: prov.prompt}); err != nil || res.State != SubmitStarted {
		r.t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	prov.waitSummarizing(r.t)
	snap := waitAutoCompactPublished(r.t, h, log)
	if !snap.Busy || !snap.Running || !snap.Gate.Active || !snap.Gate.Automatic {
		r.t.Fatalf("auto-compact snapshot = (%+v, gate %+v), want busy/running with the automatic gate", snap, snap.Gate)
	}
	if h.queueLen() != 0 {
		r.t.Fatalf("auto-compact queue length = %d, want 0", h.queueLen())
	}
	prov.releaseSummary()
	waitFor(r.t, "the auto-compacted run to finish", func() bool { return log.count(isDoneFrame) == 1 })
	if n := log.count(func(ev Event) bool { _, ok := ev.(Compaction); return ok }); n < 1 {
		r.t.Fatalf("Compaction frames = %d, want at least 1", n)
	}
	soakAssertIdle(r.t, h, "after auto_compact")
}

func (r *soakRun) reloadPaths() {
	if r.rng.Intn(2) == 0 {
		r.reloadDuringRun()
		return
	}
	r.autoReload()
}

func (r *soakRun) reloadDuringRun() {
	prov := &g10ScriptProvider{hold: make(chan struct{})}
	reloader := newFakeReloader()
	reloader.setOutcome(ReloadOutcome{Summary: []string{"soak reload"}}, nil)
	h, log := soakNewHost(r.t, prov, nil, func(spec *Spec) { spec.Reloader = reloader })
	defer soakCloseHost(r.t, h, log)

	if res, err := h.Submit(r.ctx, SubmitRequest{Raw: "busy"}); err != nil || res.State != SubmitStarted {
		r.t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(r.t, "the run to reach the provider", func() bool { return prov.requestCount() == 1 })
	if _, err := h.Reload(r.ctx); !errors.Is(err, ErrBusy) {
		r.t.Fatalf("Reload during a run = %v, want ErrBusy", err)
	}
	close(prov.hold)
	waitFor(r.t, "the run to finish", func() bool { return log.count(isDoneFrame) == 1 })
	if _, err := h.Reload(r.ctx); err != nil {
		r.t.Fatalf("Reload after the run: %v", err)
	}
	soakAssertIdle(r.t, h, "after reload_during_run")
}

func (r *soakRun) autoReload() {
	reloader := newFakeReloader()
	reloader.setChanged(true)
	reloader.block()
	reloader.setOutcome(ReloadOutcome{Summary: []string{"auto reloaded"}}, nil)
	h, log := soakNewHost(r.t, &g10ScriptProvider{}, nil, func(spec *Spec) { spec.Reloader = reloader })
	defer soakCloseHost(r.t, h, log)

	res, err := h.Submit(r.ctx, SubmitRequest{Raw: "parked behind the reload"})
	if err != nil || res.State != SubmitAwaitingReload {
		r.t.Fatalf("Submit = (%+v, %v), want SubmitAwaitingReload", res, err)
	}
	select {
	case <-reloader.entered:
	case <-time.After(10 * time.Second):
		r.t.Fatal("the automatic reload never started")
	}
	reloader.unblock()
	waitFor(r.t, "the parked prompt to run", func() bool { return log.count(isDoneFrame) == 1 })
	if n := log.count(func(ev Event) bool { _, ok := ev.(ReloadNotice); return ok }); n < 1 {
		r.t.Fatalf("ReloadNotice frames = %d, want at least 1", n)
	}
	soakAssertIdle(r.t, h, "after auto_reload")
}

func (r *soakRun) closeMidRun() {
	prov := &g10ScriptProvider{hold: make(chan struct{})}
	h, log := soakNewHost(r.t, prov, nil, nil)

	if res, err := h.Submit(r.ctx, SubmitRequest{Raw: "still running"}); err != nil || res.State != SubmitStarted {
		r.t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(r.t, "the run to reach the provider", func() bool { return prov.requestCount() == 1 })

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err := h.Close(ctx)
	cancel()
	if err != nil {
		r.t.Fatalf("Close during a run: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		r.t.Fatalf("Close took %s, want within the 10s budget", elapsed)
	}
	waitFor(r.t, "the event stream to close", log.streamsClosed)
	// Close closes the drop gate before cancelling the run, so the interrupted
	// run's Done frame is intentionally dropped; what must hold is that the
	// stream ended and the host refuses further work.
	if _, err := h.Submit(r.ctx, SubmitRequest{Raw: "after close"}); !errors.Is(err, ErrClosed) {
		r.t.Fatalf("Submit after Close = %v, want ErrClosed", err)
	}
}

func (r *soakRun) closeMidInteractive() {
	recvErr := make(chan error, 1)
	waited := make(chan bool, 1)
	tool := &probeTool{name: "soak_close_interactive"}
	tool.body = func(ctx context.Context, _ string, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		sess, ok := agentcore.ToolSessionFromContext(ctx)
		if !ok {
			return textResult("no tool session"), nil
		}
		waited <- sess.WaitAttached(ctx, 10*time.Second)
		_, err := sess.Recv(ctx)
		recvErr <- err
		return agentcore.AgentToolResult{}, err
	}
	prov := &toolCallProvider{toolName: tool.name, callID: "soak-close-call"}
	h := soakNewHostOnly(r.t, prov, nil, func(spec *Spec) { spec.Tools = []agentcore.AgentTool{tool} })

	attached := make(chan ToolAttachment, 1)
	rec := recordRun(h)
	rec.onStart = func(ts ToolStart) {
		if att, err := h.AttachTool(ts.ID); err == nil {
			attached <- att
		}
	}
	if res, err := h.Submit(r.ctx, SubmitRequest{Raw: "interactive"}); err != nil || res.State != SubmitStarted {
		r.t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	select {
	case <-attached:
	case <-time.After(15 * time.Second):
		r.t.Fatal("the interactive tool was never attached")
	}
	if got := <-waited; !got {
		r.t.Fatal("WaitAttached returned false")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err := h.Close(ctx)
	cancel()
	if err != nil {
		r.t.Fatalf("Close during an interactive tool: %v", err)
	}
	select {
	case err := <-recvErr:
		if !errors.Is(err, agentcore.ErrDetached) {
			r.t.Fatalf("Recv on Close = %v, want ErrDetached", err)
		}
	case <-time.After(15 * time.Second):
		r.t.Fatal("Close did not detach the interactive tool")
	}
	select {
	case <-rec.closed:
	case <-time.After(15 * time.Second):
		r.t.Fatal("the event stream did not close")
	}
}

// soakModelA and soakModelB are the two declared models the configuration
// scenario switches between. A is text-only and B accepts images, so the
// capability round-trip needs no second gateway.
const (
	soakModelA = "soak-p4-a"
	soakModelB = "soak-p4-b"
)

// soakAssertSnapshotInvariants checks the derived predicates of a Snapshot
// against its published Operation (spec §4.3): the four booleans are functions
// of the operation, never independently chosen. Every scenario whose transient
// state carries meaning calls this, so a publish that mixed two states fails
// here instead of on some front-end's screen.
func soakAssertSnapshotInvariants(t *testing.T, h *agentHost, what string) {
	t.Helper()
	s := h.Snapshot()
	want := struct{ busy, running, queue, compact bool }{
		busy: s.Operation == OpPrompt || s.Operation == OpAutoCompact || s.Operation == OpCompactAttempt ||
			s.Operation == OpReload || s.Operation == OpAutoReload || s.Operation == OpRebuild ||
			s.Operation == OpMCP || s.Operation == OpFetch || s.Operation == OpNewResume,
		running: s.Operation == OpPrompt || s.Operation == OpAutoCompact,
		queue: s.Operation != OpReload && s.Operation != OpRebuild && s.Operation != OpMCP &&
			s.Operation != OpFetch && s.Operation != OpNewResume,
		compact: s.Operation == OpCompactAttempt || s.Operation == OpAttemptsBetween,
	}
	if s.Busy != want.busy || s.Running != want.running || s.InputQueueable != want.queue || s.CompactOwnsKeyboard != want.compact {
		t.Fatalf("%s: operation %q published (busy=%v running=%v queueable=%v compact=%v), want (%v %v %v %v)",
			what, s.Operation, s.Busy, s.Running, s.InputQueueable, s.CompactOwnsKeyboard,
			want.busy, want.running, want.queue, want.compact)
	}
	switch s.Operation {
	case OpAutoCompact, OpCompactAttempt, OpAttemptsBetween:
		if !s.Gate.Active {
			t.Fatalf("%s: operation %q without an active gate: %+v", what, s.Operation, s.Gate)
		}
	case OpIdle, OpPrompt, OpAutoReload, OpReload, OpRebuild, OpMCP, OpFetch, OpNewResume:
		if s.Gate.Active {
			t.Fatalf("%s: operation %q carries an active gate: %+v", what, s.Operation, s.Gate)
		}
	}
}

// soakReqHasText reports whether any message of a scripted chat request carries
// needle in its decoded string content, so a shared endpoint can tell one
// scenario's prompt from another's.
func soakReqHasText(req p4ChatRequest, needle string) bool {
	for _, m := range req.Messages {
		var text string
		if json.Unmarshal(m.Content, &text) == nil && strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

// configGeneration covers the configuration-generation contract (spec §4.7):
// setters write the desired generation and publish Pending, the run in flight
// keeps the applied one, the next run switches it and the wire sees the new id.
// It alternates with the image-capability face, which proves the SAME tool
// pointers answer from the applied generation after a switch.
func (r *soakRun) configGeneration() {
	if r.rng.Intn(2) == 0 {
		r.configGenerationBoundary()
		return
	}
	r.configImageCapability()
}

func (r *soakRun) configGenerationBoundary() {
	srv := r.llm
	srv.setFetched(nil)
	base := srv.baseURL()
	prov := p4Driver(base)
	h, log := soakNewHost(r.t, prov, nil, func(spec *Spec) {
		spec.Model = soakModelA
		spec.ProviderName = r.llmProvider
		spec.Provider = prov
		spec.BaseURL = base
		spec.APIKey = "soak-key"
		spec.ThinkingLevel = agentcore.ThinkingMedium
	})
	defer soakCloseHost(r.t, h, log)
	ctx := r.ctx

	hold := make(chan struct{})
	var closeHoldOnce sync.Once
	closeHold := func() { closeHoldOnce.Do(func() { close(hold) }) }
	defer closeHold()
	srv.setChat(func(_ int, req p4ChatRequest) p4Reply {
		if soakReqHasText(req, "soak-held") {
			// A plain receive, not sync.Once.Do: closing the gate from the test
			// goroutine must not wait on the handler's Once lock.
			<-hold
		}
		return p4Reply{Text: "soak config answer"}
	})
	baseModels := len(srv.requestModels())
	baseChats := srv.chatCount()

	if res, err := h.Submit(ctx, SubmitRequest{Raw: "soak-held"}); err != nil || res.State != SubmitStarted {
		r.t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(r.t, "the first request to reach the gateway", func() bool { return srv.chatCount() > baseChats })
	soakAssertSnapshotInvariants(r.t, h, "mid-run config boundary")

	// Mid-run: both written paths (setter and slash command) write desired only.
	if r.rng.Intn(2) == 0 {
		setRes, err := h.SetModel(ctx, soakModelB)
		if err != nil {
			r.t.Fatalf("SetModel(%q): %v", soakModelB, err)
		}
		if !strings.Contains(setRes.Text, soakModelB) {
			r.t.Errorf("SetModel text = %q, want it to name %q", setRes.Text, soakModelB)
		}
	} else {
		out, err := h.Invoke(ctx, "/model "+soakModelB)
		if err != nil {
			r.t.Fatalf("Invoke(/model %s): %v", soakModelB, err)
		}
		if !strings.Contains(out.Text, soakModelB) {
			r.t.Errorf("Invoke(/model) text = %q, want it to name %q", out.Text, soakModelB)
		}
	}
	if r.rng.Intn(2) == 0 {
		if _, err := h.SetThinking(ctx, agentcore.ThinkingHigh); err != nil {
			r.t.Fatalf("SetThinking(high): %v", err)
		}
	} else if _, err := h.Invoke(ctx, "/think high"); err != nil {
		r.t.Fatalf("Invoke(/think high): %v", err)
	}

	snap := h.Snapshot()
	if snap.Pending == nil || snap.Pending.ID != soakModelB || snap.Pending.Thinking != agentcore.ThinkingHigh {
		r.t.Fatalf("Snapshot.Pending = %+v, want %s/high", snap.Pending, soakModelB)
	}
	if snap.Model.ID != soakModelA || snap.Model.Thinking != agentcore.ThinkingMedium {
		r.t.Fatalf("Snapshot.Model = %+v while the run is in flight, want the applied %s/medium", snap.Model, soakModelA)
	}
	soakAssertSnapshotInvariants(r.t, h, "pending while prompt runs")

	// A fetch needs the session to itself: mid-run it is ErrBusy and writes nothing.
	if _, err := h.Invoke(ctx, "/models fetch"); !errors.Is(err, ErrBusy) {
		r.t.Fatalf("Invoke(/models fetch) mid-run = %v, want ErrBusy", err)
	}

	closeHold()
	waitFor(r.t, "the first run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	soakAssertIdle(r.t, h, "after the held run")
	if got := h.Snapshot().Model.ID; got != soakModelA {
		r.t.Fatalf("Snapshot.Model.ID = %q after Done, want the old %q", got, soakModelA)
	}
	if got := srv.requestModels(); len(got) != baseModels+1 || got[baseModels] != soakModelA {
		r.t.Fatalf("requests so far = %v, want the held run on %q", got[baseModels:], soakModelA)
	}

	// The next Submit applies the new generation and puts the new id on the wire.
	if res, err := h.Submit(ctx, SubmitRequest{Raw: "soak-next"}); err != nil || res.State != SubmitStarted {
		r.t.Fatalf("second Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(r.t, "the second run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 2
	})
	soakAssertIdle(r.t, h, "after the switched run")
	snap = h.Snapshot()
	if snap.Model.ID != soakModelB || snap.Model.Thinking != agentcore.ThinkingHigh || snap.Pending != nil {
		r.t.Fatalf("after the switched run: model=%+v pending=%+v, want %s/high and no pending", snap.Model, snap.Pending, soakModelB)
	}
	models := srv.requestModels()
	if len(models) != baseModels+2 || models[baseModels+1] != soakModelB {
		r.t.Fatalf("requests = %v, want the second run on %q", models[baseModels:], soakModelB)
	}

	// Sometimes also exercise the fetched-catalog switch: /models fetch writes
	// desired.Fetched, and switching to a fetched id keeps the gateway that served it.
	if r.rng.Intn(2) == 0 {
		fetched := "soak-fetched-" + strconv.Itoa(r.rng.Intn(1_000_000))
		srv.setFetched([]string{fetched})
		out, err := h.Invoke(ctx, "/models fetch")
		if err != nil {
			r.t.Fatalf("Invoke(/models fetch) idle: %v", err)
		}
		if !strings.Contains(out.Text, "fetched 1 models") {
			r.t.Fatalf("Invoke(/models fetch) text = %q, want the fetched-catalog summary", out.Text)
		}
		setRes, err := h.SetModel(ctx, fetched)
		if err != nil {
			r.t.Fatalf("SetModel(fetched %q): %v", fetched, err)
		}
		if setRes.Snapshot.Pending == nil || setRes.Snapshot.Pending.ID != fetched {
			r.t.Fatalf("SetModel(fetched) Pending = %+v, want %q", setRes.Snapshot.Pending, fetched)
		}
		if res, err := h.Submit(ctx, SubmitRequest{Raw: "soak-fetched-run"}); err != nil || res.State != SubmitStarted {
			r.t.Fatalf("Submit after fetched switch = (%+v, %v), want SubmitStarted", res, err)
		}
		waitFor(r.t, "the fetched-model run to end", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 3
		})
		soakAssertIdle(r.t, h, "after the fetched-model run")
		if got := h.Snapshot().Model.ID; got != fetched {
			r.t.Fatalf("Snapshot.Model.ID = %q, want the fetched id %q", got, fetched)
		}
		models = srv.requestModels()
		if len(models) != baseModels+3 || models[baseModels+2] != fetched {
			r.t.Fatalf("requests = %v, want the fetched run on %q", models[baseModels:], fetched)
		}
		srv.setFetched(nil)
	}
}

func (r *soakRun) configImageCapability() {
	srv := r.llm
	srv.setFetched(nil)
	base := srv.baseURL()
	dir := r.t.TempDir()
	pic := g16TinyPNG(r.t, dir)
	view, read, args := g16ImageTools(dir, pic)
	h, err := New(Spec{
		Model:        soakModelA,
		ProviderName: r.llmProvider,
		Provider:     p4Driver(base),
		BaseURL:      base,
		APIKey:       "soak-key",
		Tools:        []agentcore.AgentTool{view, read},
		Approve:      true,
	}, nil)
	if err != nil {
		r.t.Fatalf("New: %v", err)
	}
	hh := h.(*agentHost)
	log := newEventLog(hh)
	defer soakCloseHost(r.t, h, log)
	ctx := r.ctx

	// A text-only model refuses the picture and says why; the switch makes the
	// same tool hand over the bytes.
	srv.setChat(g16CallScript("view_image", args))
	refused := g16SubmitAndWaitTool(r.t, hh, log, "soak look at the picture")
	if gotImage, text := g16HasImage(refused); gotImage {
		r.t.Fatalf("view_image on a text-only model returned an image block: %q", text)
	} else if !strings.Contains(text, "vision") {
		r.t.Fatalf("the refusal does not explain itself: %q", text)
	}
	if _, err := h.SetModel(ctx, soakModelB); err != nil {
		r.t.Fatalf("SetModel(%q): %v", soakModelB, err)
	}
	allowed := g16SubmitAndWaitTool(r.t, hh, log, "soak look again")
	if gotImage, text := g16HasImage(allowed); !gotImage {
		r.t.Fatalf("view_image after the switch returned no image block: %q", text)
	}

	// The read tool obeys the same gate.
	srv.setChat(g16CallScript("read", args))
	if _, err := h.SetModel(ctx, soakModelA); err != nil {
		r.t.Fatalf("SetModel(%q): %v", soakModelA, err)
	}
	readRefused := g16SubmitAndWaitTool(r.t, hh, log, "soak read the picture")
	if gotImage, text := g16HasImage(readRefused); gotImage {
		r.t.Fatalf("read on a text-only model returned an image block: %q", text)
	} else if !strings.Contains(text, "image not shown") {
		r.t.Fatalf("read's refusal does not say the image was withheld: %q", text)
	}
	if _, err := h.SetModel(ctx, soakModelB); err != nil {
		r.t.Fatalf("SetModel(%q): %v", soakModelB, err)
	}
	readAllowed := g16SubmitAndWaitTool(r.t, hh, log, "soak read it again")
	if gotImage, text := g16HasImage(readAllowed); !gotImage {
		r.t.Fatalf("read after the switch returned no image block: %q", text)
	}
	soakAssertIdle(r.t, hh, "after image capability")
}

// queueGateCompact covers the queue, the sticky compaction gate and Cancel's
// "keep the queue" rule (spec §11.4), which are the state-machine edges where a
// resumed prompt could be lost or duplicated.
func (r *soakRun) queueGateCompact() {
	switch r.rng.Intn(3) {
	case 0:
		r.compactGateQueue()
	case 1:
		r.cancelKeepsQueue()
	default:
		r.reportWindow()
	}
}

func (r *soakRun) compactGateQueue() {
	prov := &failThenReplyProvider{failures: 1, reply: "after the gate"}
	h, log := soakNewHost(r.t, prov, nil, func(spec *Spec) { spec.SessionStore = newFakeStore() })
	defer soakCloseHost(r.t, h, log)
	h.stateMu.Lock()
	h.binding.agentCtx.Messages = fatMessages(40, 4000)
	h.stateMu.Unlock()
	ctx := r.ctx

	if _, err := h.Compact(ctx); err == nil {
		r.t.Fatal("the first Compact succeeded, want the injected summarizer failure")
	}
	snap := h.Snapshot()
	if snap.Operation != OpAttemptsBetween {
		r.t.Fatalf("Operation after a failed Compact = %q, want attempts-between", snap.Operation)
	}
	soakAssertSnapshotInvariants(r.t, h, "attempts-between")
	if !snap.Gate.Active || snap.Gate.Automatic || snap.Gate.Attempt != 1 || snap.Gate.LastErr == "" {
		r.t.Fatalf("gate after a failed Compact = %+v, want Active, !Automatic, Attempt 1, a LastErr", snap.Gate)
	}
	if h.Cancel() {
		r.t.Fatal("Cancel() = true in attempts-between, want false")
	}
	res, err := h.Submit(ctx, SubmitRequest{Raw: "soak-gate"})
	if err != nil || res.State != SubmitQueued || res.QueueID == 0 {
		r.t.Fatalf("Submit during the gate = (%+v, %v), want SubmitQueued with an id", res, err)
	}
	if got := runStartedMatches(log.snapshot(), "soak-gate"); got != 0 {
		r.t.Fatalf("the queued prompt started during the gate (%d RunStarted)", got)
	}

	// The retry clears the gate and resumes the queue in the same call.
	var retryErr error
	if r.rng.Intn(2) == 0 {
		_, retryErr = h.Invoke(ctx, "/compact")
	} else {
		_, retryErr = h.Compact(ctx)
	}
	if retryErr != nil {
		r.t.Fatalf("the retry failed: %v", retryErr)
	}
	if snap := h.Snapshot(); snap.Gate.Active {
		r.t.Fatalf("gate after a successful Compact = %+v, want it cleared", snap.Gate)
	}
	waitFor(r.t, "the queued prompt to start after the compaction succeeded", func() bool {
		return runStartedMatches(log.snapshot(), "soak-gate") == 1
	})
	waitFor(r.t, "the resumed run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	soakAssertIdle(r.t, h, "after compact gate resume")
	if got := prov.callCount(); got != 3 {
		r.t.Fatalf("provider calls = %d, want 3 (failed summary, retry, resumed run)", got)
	}
}

func (r *soakRun) cancelKeepsQueue() {
	prov := &blockingProvider{started: make(chan struct{}), reply: "after cancel"}
	h, log := soakNewHost(r.t, prov, nil, nil)
	defer soakCloseHost(r.t, h, log)
	ctx := r.ctx

	first, err := h.Submit(ctx, SubmitRequest{Raw: "soak-first"})
	if err != nil || first.State != SubmitStarted {
		r.t.Fatalf("Submit(first) = (%+v, %v), want SubmitStarted", first, err)
	}
	select {
	case <-prov.started:
	case <-time.After(10 * time.Second):
		r.t.Fatal("the first run never reached the provider")
	}
	res, err := h.Submit(ctx, SubmitRequest{Raw: "soak-queued"})
	if err != nil || res.State != SubmitQueued {
		r.t.Fatalf("Submit(queued) = (%+v, %v), want SubmitQueued", res, err)
	}
	queueBefore, revBefore := h.queueLen(), h.revSnapshot()
	if !h.Cancel() {
		r.t.Fatal("Cancel() = false with a run in flight")
	}
	if got := h.queueLen(); got != queueBefore || got != 1 {
		r.t.Fatalf("queue length = %d after Cancel, want %d", got, queueBefore)
	}
	if got := h.revSnapshot(); got != revBefore {
		r.t.Fatalf("rev = %d after Cancel, want %d: Cancel publishes nothing", got, revBefore)
	}
	waitFor(r.t, "the queued prompt to start after the cancelled run ended", func() bool {
		return runStartedMatches(log.snapshot(), "soak-queued") == 1
	})
	waitFor(r.t, "the queue to drain", func() bool { return h.queueLen() == 0 })
	waitFor(r.t, "the resumed run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 2
	})
	soakAssertIdle(r.t, h, "after cancel keeps queue")
}

// reportWindow covers the exclusive report window (spec §4.3/§4.7): while a
// report reads the session off-lock, writes are ErrBusy, reads still work, a
// prompt queues, and the queue resumes when the report closes.
func (r *soakRun) reportWindow() {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var closeRelease sync.Once
	unblock := func() { closeRelease.Do(func() { close(release) }) }
	defer unblock()
	h, log := soakNewHost(r.t, &textReplyProvider{text: "soak report answer"}, nil, func(spec *Spec) {
		spec.SessionStore = newFakeStore()
		spec.ReportBarrier = func(phase string) {
			if phase != "start" {
				return
			}
			once.Do(func() {
				close(entered)
				<-release
			})
		}
	})
	defer soakCloseHost(r.t, h, log)
	ctx := r.ctx

	reportErr := make(chan error, 1)
	go func() {
		_, err := h.StatusReport()
		reportErr <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		r.t.Fatal("the report never reached its barrier")
	}
	if _, err := h.SetModel(ctx, soakModelA); !errors.Is(err, ErrBusy) {
		r.t.Fatalf("SetModel during a report = %v, want ErrBusy", err)
	}
	if _, err := h.Compact(ctx); !errors.Is(err, ErrBusy) {
		r.t.Fatalf("Compact during a report = %v, want ErrBusy", err)
	}
	if _, err := h.Invoke(ctx, "/models fetch"); !errors.Is(err, ErrBusy) {
		r.t.Fatalf("Invoke(/models fetch) during a report = %v, want ErrBusy", err)
	}
	if _, err := h.Invoke(ctx, "/help"); err != nil {
		r.t.Fatalf("Invoke(/help) during a report = %v, want nil", err)
	}
	res, err := h.Submit(ctx, SubmitRequest{Raw: "soak-report-queued"})
	if err != nil || res.State != SubmitQueued {
		r.t.Fatalf("Submit during a report = (%+v, %v), want SubmitQueued", res, err)
	}
	unblock()
	if err := <-reportErr; err != nil {
		r.t.Fatalf("StatusReport: %v", err)
	}
	waitFor(r.t, "the report-queued prompt to start and finish", func() bool {
		return runStartedMatches(log.snapshot(), "soak-report-queued") == 1 &&
			log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	soakAssertIdle(r.t, h, "after report window")
}

// shCommand covers the host-owned /sh slot: real output, the exit-status tail,
// and the write refusal while a command holds the shared shell.
func (r *soakRun) shCommand() {
	sh, err := newTestShell(r.t)
	if err != nil {
		r.t.Fatalf("sessionshell.New: %v", err)
	}
	defer sh.Close()
	h, log := soakNewHost(r.t, &g10ScriptProvider{}, nil, func(spec *Spec) {
		spec.Tools = []agentcore.AgentTool{&agenttool.BashTool{Shell: sh}}
	})
	defer soakCloseHost(r.t, h, log)
	ctx := r.ctx

	marker := "SOAK-SH-" + strconv.Itoa(r.rng.Intn(1_000_000))
	out, err := h.Invoke(ctx, "/sh echo "+marker)
	if err != nil {
		r.t.Fatalf("Invoke(/sh echo): %v", err)
	}
	if !strings.Contains(out.Text, marker) {
		r.t.Fatalf("/sh echo output = %q, want %q", out.Text, marker)
	}
	out, err = h.Invoke(ctx, "/sh exit 7")
	if err != nil {
		r.t.Fatalf("Invoke(/sh exit 7): %v", err)
	}
	if !strings.Contains(out.Text, "exit status 7") {
		r.t.Fatalf("/sh exit 7 output = %q, want the exit status tail", out.Text)
	}

	// Hold the shell until this scenario releases it: writes are refused while
	// reads still answer. The command polls for a marker file instead of
	// sleeping for a fixed window, so the mutual-exclusion window is bounded by
	// the harness, not by the wall clock — a descheduled test goroutine under
	// -race cannot outlive it.
	release := filepath.Join(r.t.TempDir(), "sh-release")
	// Released on every exit path, including a t.Fatalf before the release
	// below, so the in-flight command cannot outlive the scenario.
	releaseSh := func() { _ = os.WriteFile(release, []byte("go\n"), 0o600) }
	defer releaseSh()

	shDone := make(chan error, 1)
	go func() {
		_, err := h.Invoke(ctx, "/sh while ! test -f '"+release+"'; do sleep 0.05; done")
		shDone <- err
	}()
	waitFor(r.t, "the /sh registration", func() bool { return h.Snapshot().ShellBusy })
	if _, err := h.Invoke(ctx, "/sh echo second"); !errors.Is(err, ErrBusy) {
		r.t.Fatalf("a second /sh while one is in flight = %v, want ErrBusy", err)
	}
	if _, err := h.Invoke(ctx, "/think high"); !errors.Is(err, ErrBusy) {
		r.t.Fatalf("/think while /sh is in flight = %v, want ErrBusy", err)
	}
	if _, err := h.Invoke(ctx, "/status"); err != nil {
		r.t.Fatalf("/status while /sh is in flight = %v, want nil", err)
	}
	releaseSh()
	select {
	case err := <-shDone:
		if err != nil {
			r.t.Fatalf("the held /sh returned %v", err)
		}
	case <-time.After(15 * time.Second):
		r.t.Fatal("the held /sh never finished")
	}
	soakAssertIdle(r.t, h, "after /sh")
	if h.Snapshot().ShellBusy {
		r.t.Fatal("ShellBusy is still true after /sh finished")
	}
}

// mcpSwitch covers the MCP toggle path: a disabled server connects through the
// maintenance slot, the new tool reaches the published snapshot and the next
// run's request, and switching it off removes both again.
func (r *soakRun) mcpSwitch() {
	mgr := mcp.Connect(r.ctx, []mcp.ServerConfig{{Name: "x", URL: r.mcpURL, Disabled: true}}, io.Discard)
	defer func() { _ = mgr.Close() }()
	prov := &g10ScriptProvider{reply: "soak mcp answer"}
	h, log := soakNewHost(r.t, prov, nil, func(spec *Spec) { spec.MCP = mgr })
	defer soakCloseHost(r.t, h, log)
	ctx := r.ctx
	wantTool := mcp.ToolNamePrefix + "x__echo"

	if names := snapshotToolNames(h.Snapshot()); containsString(names, wantTool) {
		r.t.Fatalf("Snapshot.Tools already carries %q before the switch: %v", wantTool, names)
	}
	out, err := h.Invoke(ctx, "/mcp x on")
	if err != nil {
		r.t.Fatalf("Invoke(/mcp x on): %v", err)
	}
	if !strings.Contains(out.Text, "mcp: x on") {
		r.t.Fatalf("Invoke(/mcp x on) text = %q, want the switch confirmation", out.Text)
	}
	if names := snapshotToolNames(h.Snapshot()); !containsString(names, wantTool) {
		r.t.Fatalf("Snapshot.Tools = %v after the switch, want %q", names, wantTool)
	}
	snap := h.Snapshot()
	if len(snap.MCP) != 1 || snap.MCP[0].Name != "x" || !snap.MCP[0].Active {
		r.t.Fatalf("Snapshot.MCP = %+v, want server x active", snap.MCP)
	}
	g10RequireSlotFree(r.t, h, "SetMCP(on)")

	if res, err := h.Submit(ctx, SubmitRequest{Raw: "soak-mcp-run"}); err != nil || res.State != SubmitStarted {
		r.t.Fatalf("Submit after switching mcp on = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(r.t, "the mcp run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	soakAssertIdle(r.t, h, "after the mcp run")
	var tools []string
	for _, tool := range prov.lastRequest().Context.Tools {
		tools = append(tools, tool.Name())
	}
	if !containsString(tools, wantTool) {
		r.t.Fatalf("the run's CompletionRequest carried %v, want %q", tools, wantTool)
	}

	res, err := h.SetMCP(ctx, "x", false)
	if err != nil {
		r.t.Fatalf("SetMCP(x, false): %v", err)
	}
	if got := res.Snapshot.Operation; got != OpIdle {
		r.t.Errorf("SetResult.Snapshot.Operation = %q, want %q", got, OpIdle)
	}
	if names := snapshotToolNames(res.Snapshot); containsString(names, wantTool) {
		r.t.Errorf("SetResult.Snapshot.Tools still carries %q after the switch off: %v", wantTool, names)
	}
	g10RequireSlotFree(r.t, h, "SetMCP(off)")
}

// skillsPrompt covers the skill projection: on-demand SkillDetail, ComposePrompt
// expansion, the /skill registry form, the host-side compose path Submit takes,
// and a reload replacing the skill set.
func (r *soakRun) skillsPrompt() {
	reloader := newFakeReloader()
	prov := &g10ScriptProvider{reply: "soak skill answer"}
	skills := []*runtime.Skill{skillFixture("soak-one"), skillFixture("soak-two")}
	h, log := soakNewHost(r.t, prov, nil, func(spec *Spec) {
		spec.Skills = skills
		spec.Reloader = reloader
	})
	defer soakCloseHost(r.t, h, log)
	ctx := r.ctx

	info, ok := h.SkillDetail("soak-one")
	if !ok || !strings.Contains(info.Body, "body of soak-one") || len(info.Params) != 1 {
		r.t.Fatalf("SkillDetail(soak-one) = (%+v, %v), want body and one param", info, ok)
	}
	if got := h.ListSkills(); len(got) != 2 {
		r.t.Fatalf("ListSkills = %+v, want two skills", got)
	}
	comp, err := h.ComposePrompt("do it", []SkillSelection{
		{Name: "soak-one", Args: []string{"arg-value"}},
		{Name: "soak-missing"},
	})
	if err != nil {
		r.t.Fatalf("ComposePrompt: %v", err)
	}
	if len(comp.Used) != 1 || comp.Used[0] != "soak-one" || len(comp.Missing) != 1 || comp.Missing[0] != "soak-missing" {
		r.t.Fatalf("ComposePrompt = %+v, want soak-one used and soak-missing missing", comp)
	}
	if !strings.Contains(comp.Prompt, "body of soak-one with arg-value") || !strings.Contains(comp.Prompt, "do it") {
		r.t.Fatalf("composed prompt = %q, want expanded skill body and the user's text", comp.Prompt)
	}

	// The registry /skill form returns the expanded prompt for the front-end to submit.
	out, err := h.Invoke(ctx, "/skill soak-two")
	if err != nil {
		r.t.Fatalf("Invoke(/skill soak-two): %v", err)
	}
	if !strings.Contains(out.Prompt, "body of soak-two") {
		r.t.Fatalf("Invoke(/skill) prompt = %q, want the expanded skill body", out.Prompt)
	}
	unknown, err := h.Invoke(ctx, "/skill soak-no-such")
	if err != nil {
		r.t.Fatalf("Invoke(/skill unknown): %v", err)
	}
	if unknown.Prompt != "" || !strings.Contains(unknown.Text, "unknown skill") {
		r.t.Fatalf("Invoke(/skill unknown) = %+v, want the catalog message and no prompt", unknown)
	}

	// Submit expands the selection before parsing content, so the model sees the body.
	if res, err := h.Submit(ctx, SubmitRequest{
		Raw:    "soak with skill",
		Skills: []SkillSelection{{Name: "soak-one", Args: []string{"via-submit"}}},
	}); err != nil || res.State != SubmitStarted {
		r.t.Fatalf("Submit with skills = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(r.t, "the skill run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	soakAssertIdle(r.t, h, "after the skill run")
	if n := countRequestText(prov.lastRequest(), "body of soak-one with via-submit"); n != 1 {
		r.t.Fatalf("the request carried the expanded skill %d times, want 1; messages=%v", n, prov.lastRequest().Context.Messages)
	}

	// A reload replaces the skill projection; ComposePrompt reports what vanished.
	newSkills := []*runtime.Skill{skillFixture("soak-two"), skillFixture("soak-three")}
	reloader.setOutcome(ReloadOutcome{Env: run.Env{Skills: newSkills}, Summary: []string{"skills reloaded"}}, nil)
	rel, err := h.Reload(ctx)
	if err != nil {
		r.t.Fatalf("Reload: %v", err)
	}
	if len(rel.Skills) != 2 {
		r.t.Fatalf("Reload.Skills = %d, want 2", len(rel.Skills))
	}
	removed := false
	for _, name := range rel.Removed {
		if name == "soak-one" {
			removed = true
		}
	}
	if !removed {
		r.t.Fatalf("Reload.Removed = %v, want soak-one named", rel.Removed)
	}
	if _, ok := h.SkillDetail("soak-one"); ok {
		r.t.Fatal("SkillDetail(soak-one) still resolves after the reload removed it")
	}
	if _, ok := h.SkillDetail("soak-three"); !ok {
		r.t.Fatal("SkillDetail(soak-three) missing after the reload added it")
	}
	comp, err = h.ComposePrompt("after reload", []SkillSelection{{Name: "soak-one"}})
	if err != nil {
		r.t.Fatalf("ComposePrompt after reload: %v", err)
	}
	if len(comp.Missing) != 1 || comp.Missing[0] != "soak-one" || comp.Prompt != "after reload" {
		r.t.Fatalf("ComposePrompt after reload = %+v, want soak-one reported missing and the prompt unchanged", comp)
	}
	soakAssertIdle(r.t, h, "after the skill reload")
}

// countRequestText counts the request messages whose plain text contains needle.
func countRequestText(req provider.CompletionRequest, needle string) int {
	n := 0
	for _, m := range req.Context.Messages {
		if strings.Contains(messageTextOf(m), needle) {
			n++
		}
	}
	return n
}

// interactiveBridge covers the two bridge paths the executor owns (spec §4.9):
// a tool that never claims its session gets its partials bridged into the
// conflating slot, and a tool whose WaitAttached times out degrades with a
// complete result instead of hanging.
func (r *soakRun) interactiveBridge() {
	if r.rng.Intn(2) == 0 {
		r.bridgedPartials()
		return
	}
	r.unattachedDegrade()
}

func (r *soakRun) bridgedPartials() {
	// The tool must stay alive until the front-end attaches (otherwise it ends
	// before ToolStart is folded in, and AttachTool would correctly answer
	// ErrNoSuchCall). It deliberately never claims its ToolSession, which is what
	// makes the executor bridge its partials as plain-text views.
	proceed := make(chan struct{})
	tool := &probeTool{name: "soak_bridge"}
	tool.body = func(_ context.Context, _ string, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		<-proceed
		for i := 1; i <= 3; i++ {
			if onUpdate != nil {
				onUpdate(textResult(fmt.Sprintf("bridge-partial-%d", i)))
			}
		}
		return textResult("bridge done"), nil
	}
	prov := &toolCallProvider{toolName: tool.name, callID: "soak-bridge-call"}
	h := soakNewHostOnly(r.t, prov, nil, func(spec *Spec) { spec.Tools = []agentcore.AgentTool{tool} })

	attached := make(chan ToolAttachment, 1)
	rec := recordRun(h)
	rec.onStart = func(ts ToolStart) {
		if att, err := h.AttachTool(ts.ID); err == nil {
			attached <- att
		}
	}
	startPrompt(r.t, h, "bridge")
	var att ToolAttachment
	select {
	case att = <-attached:
	case <-time.After(15 * time.Second):
		close(proceed)
		r.t.Fatal("no ToolStart frame arrived")
	}
	close(proceed)
	rec.waitDone(r.t)

	// The slot conflates: after three sends, the newest frame is the one waiting.
	select {
	case frame, ok := <-att.Views:
		if !ok {
			r.t.Fatal("Views closed without retaining the newest bridged frame")
		}
		if frame.View.Kind != "" {
			r.t.Fatalf("bridged frame Kind = %q, want empty (plain-text bridge)", frame.View.Kind)
		}
		if !strings.Contains(frame.View.Text, "bridge-partial-3") {
			r.t.Fatalf("bridged frame text = %q, want the newest partial", frame.View.Text)
		}
		if frame.Seq == 0 {
			r.t.Fatal("bridged frame Seq = 0, want the host-assigned sequence")
		}
	case <-time.After(10 * time.Second):
		r.t.Fatal("no bridged tool view frame arrived")
	}
	if _, err := h.AttachTool("soak-bridge-call"); !errors.Is(err, ErrNoSuchCall) {
		r.t.Fatalf("AttachTool after ToolEnd = %v, want ErrNoSuchCall", err)
	}
	soakAssertIdle(r.t, h, "after bridged partials")
	soakCloseRun(r.t, h, rec)
}

func (r *soakRun) unattachedDegrade() {
	waited := make(chan bool, 1)
	tool := &probeTool{name: "soak_degrade"}
	tool.body = func(ctx context.Context, _ string, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		sess, ok := agentcore.ToolSessionFromContext(ctx)
		if !ok {
			return textResult("no tool session"), nil
		}
		attached := sess.WaitAttached(ctx, 30*time.Millisecond)
		waited <- attached
		return textResult(fmt.Sprintf("degraded attached=%v", attached)), nil
	}
	prov := &toolCallProvider{toolName: tool.name, callID: "soak-degrade-call"}
	h, log := soakNewHost(r.t, prov, nil, func(spec *Spec) { spec.Tools = []agentcore.AgentTool{tool} })
	defer soakCloseHost(r.t, h, log)
	startPrompt(r.t, h, "go")
	select {
	case attached := <-waited:
		if attached {
			r.t.Fatal("WaitAttached returned true although no front-end ever attached")
		}
	case <-time.After(15 * time.Second):
		r.t.Fatal("the tool never returned from WaitAttached")
	}
	waitFor(r.t, "the degraded run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	var found bool
	for _, ev := range log.snapshot() {
		if te, ok := ev.(ToolEnd); ok && te.OK && strings.Contains(te.Result, "degraded attached=false") {
			found = true
		}
	}
	if !found {
		r.t.Fatal("no ToolEnd carried the degraded tool's complete result")
	}
	h.attachmentMu.Lock()
	left := len(h.attachments)
	h.attachmentMu.Unlock()
	if left != 0 {
		r.t.Fatalf("len(h.attachments) = %d after the run, want 0", left)
	}
	if _, err := h.AttachTool("soak-degrade-call"); !errors.Is(err, ErrNoSuchCall) {
		r.t.Fatalf("AttachTool after the call ended = %v, want ErrNoSuchCall", err)
	}
	soakAssertIdle(r.t, h, "after unattached degrade")
}

// saveWarning covers the session-persist warning split: a failed end-of-run
// save rides Done.SaveWarning with Err nil, and a healthy store leaves the
// resume hint naming the session.
func (r *soakRun) saveWarning() {
	store := newFakeStore()
	store.failBranch = fmt.Errorf("soak: disk full")
	h, log := soakNewHost(r.t, &textReplyProvider{text: "soak save answer"}, nil, func(spec *Spec) {
		spec.SessionStore = store
	})
	defer soakCloseHost(r.t, h, log)
	ctx := r.ctx

	if res, err := h.Submit(ctx, SubmitRequest{Raw: "soak-save"}); err != nil || res.State != SubmitStarted {
		r.t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(r.t, "the failing-save run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	soakAssertIdle(r.t, h, "after the failing-save run")
	first := doneFrames(log.snapshot())[0]
	if first.Err != nil {
		r.t.Fatalf("Done.Err = %v, want nil: a save failure is a warning", first.Err)
	}
	if first.SaveWarning == nil || !strings.Contains(first.SaveWarning.Error(), "disk full") {
		r.t.Fatalf("Done.SaveWarning = %v, want the injected save failure", first.SaveWarning)
	}
	if hint := h.ResumeHint(); hint != "" {
		r.t.Fatalf("ResumeHint = %q after a failed save, want empty", hint)
	}

	store.failBranch = nil
	if res, err := h.Submit(ctx, SubmitRequest{Raw: "soak-save-2"}); err != nil || res.State != SubmitStarted {
		r.t.Fatalf("second Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(r.t, "the healthy-save run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 2
	})
	soakAssertIdle(r.t, h, "after the healthy-save run")
	second := doneFrames(log.snapshot())[1]
	if second.Err != nil || second.SaveWarning != nil {
		r.t.Fatalf("second Done = (err %v, warn %v), want a clean save", second.Err, second.SaveWarning)
	}
	hint := h.ResumeHint()
	if hint == "" || !strings.Contains(hint, h.Snapshot().Session.ID) {
		r.t.Fatalf("ResumeHint = %q, want a command naming %q", hint, h.Snapshot().Session.ID)
	}
}

// subagentClose covers the sub-agent job shutdown step of the close protocol
// (spec §4.6 step 6): a job that ignores its context makes Close report
// ErrCloseTimeout after the job grace, and every caller gets the same error;
// a cooperative job lets Close finish cleanly.
func (r *soakRun) subagentClose() {
	if r.rng.Intn(2) == 0 {
		r.closeWithStuckJob()
		return
	}
	r.closeWithCooperativeJob()
}

func (r *soakRun) closeWithStuckJob() {
	jobs := runtime.NewSubAgentJobs()
	tool := runtime.NewSubAgentTool(runtime.SubAgentSpec{
		Name:        "task",
		Description: "soak background child",
		Jobs:        jobs,
	})
	h, err := New(Spec{
		Model:        "soak-model",
		ProviderName: "soak-provider",
		Provider:     &textReplyProvider{text: "answer"},
		Tools:        []agentcore.AgentTool{tool},
		Graces:       Graces{Job: 20 * time.Millisecond},
	}, nil)
	if err != nil {
		r.t.Fatalf("New: %v", err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	jobs.Start("task", "gated", "prompt", context.Background(), func(context.Context, string) (string, string, error) {
		close(started)
		<-release
		return "done", "", nil
	})
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		releaseJobDone(release)
		r.t.Fatal("the background job never started")
	}
	closeErr := h.Close(context.Background())
	if !errors.Is(closeErr, ErrCloseTimeout) {
		releaseJobDone(release)
		r.t.Fatalf("Close = %v, want ErrCloseTimeout from the expired job grace", closeErr)
	}
	if again := h.Close(context.Background()); again == nil || again.Error() != closeErr.Error() {
		releaseJobDone(release)
		r.t.Fatalf("repeated Close = %v, want the same error %v", again, closeErr)
	}
	releaseJobDone(release)
	waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := jobs.ShutdownAndWait(waitCtx); err != nil {
		r.t.Fatalf("the gated job did not settle after release: %v", err)
	}
}

// releaseJobDone closes release once, so a failure path cannot double-close it.
func releaseJobDone(release chan struct{}) {
	select {
	case <-release:
	default:
		close(release)
	}
}

func (r *soakRun) closeWithCooperativeJob() {
	jobs := runtime.NewSubAgentJobs()
	tool := runtime.NewSubAgentTool(runtime.SubAgentSpec{
		Name:        "task",
		Description: "soak background child",
		Jobs:        jobs,
	})
	h, err := New(Spec{
		Model:        "soak-model",
		ProviderName: "soak-provider",
		Provider:     &textReplyProvider{text: "answer"},
		Tools:        []agentcore.AgentTool{tool},
		Graces:       Graces{Job: 200 * time.Millisecond},
	}, nil)
	if err != nil {
		r.t.Fatalf("New: %v", err)
	}
	release := make(chan struct{})
	jobs.Start("task", "quick", "prompt", context.Background(), func(context.Context, string) (string, string, error) {
		<-release
		return "done", "", nil
	})
	releaseJobDone(release)
	waitFor(r.t, "the cooperative job to settle", func() bool {
		list := jobs.List()
		if len(list) != 1 {
			return false
		}
		status, _, _, _, _ := list[0].Snapshot()
		return status != runtime.JobRunning
	})
	if err := h.Close(context.Background()); err != nil {
		r.t.Fatalf("Close with a settled job = %v, want nil", err)
	}
}

// closeVariants covers three close paths the fixed scenarios do not alternate
// through: a gated reload Close has to wait out, a /sh command Close cancels in
// place, and the frozen snapshot/hint contract.
func (r *soakRun) closeVariants() {
	switch r.rng.Intn(2) {
	case 0:
		r.closeWithGatedReload()
	default:
		r.closeWithShellInFlight()
	}
}

func (r *soakRun) closeWithGatedReload() {
	reloader := newFakeReloader()
	reloader.block()
	reloader.setOutcome(ReloadOutcome{Summary: []string{"soak reload"}}, nil)
	prov := &textReplyProvider{text: "soak close answer"}
	h, log := soakNewHost(r.t, prov, nil, func(spec *Spec) {
		spec.Reloader = reloader
		spec.SessionStore = newFakeStore()
	})
	ctx := r.ctx

	if res, err := h.Submit(ctx, SubmitRequest{Raw: "soak-close-reload"}); err != nil || res.State != SubmitStarted {
		r.t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(r.t, "the run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	soakAssertIdle(r.t, h, "before the gated reload close")
	hintBefore := h.ResumeHint()
	if hintBefore == "" {
		r.t.Fatal("ResumeHint is empty after a persisted run")
	}
	cmdsBefore := h.Commands()

	reloadDone := make(chan error, 1)
	go func() {
		_, err := h.Reload(ctx)
		reloadDone <- err
	}()
	select {
	case <-reloader.entered:
	case <-time.After(10 * time.Second):
		r.t.Fatal("the reload never started")
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- h.Close(context.Background()) }()
	select {
	case err := <-closeDone:
		reloader.unblock()
		r.t.Fatalf("Close returned (%v) while the reloader was still gated", err)
	case <-time.After(40 * time.Millisecond):
	}
	reloader.unblock()
	if err := <-reloadDone; err != nil {
		r.t.Fatalf("Reload: %v", err)
	}
	if err := <-closeDone; err != nil {
		r.t.Fatalf("Close after the reload finished = %v, want nil", err)
	}
	waitFor(r.t, "the event stream to close", log.streamsClosed)

	before, after := hintBefore, h.ResumeHint()
	if after != before || h.ResumeHintBeforeClose() != before {
		r.t.Fatalf("resume hint across Close: before %q after %q frozen %q", before, after, h.ResumeHintBeforeClose())
	}
	if got := h.Commands(); len(got) != len(cmdsBefore) {
		r.t.Fatalf("Commands changed across Close: %d vs %d", len(got), len(cmdsBefore))
	}
	if _, err := h.Submit(ctx, SubmitRequest{Raw: "after close"}); !errors.Is(err, ErrClosed) {
		r.t.Fatalf("Submit after Close = %v, want ErrClosed", err)
	}
}

func (r *soakRun) closeWithShellInFlight() {
	sh, err := newTestShell(r.t)
	if err != nil {
		r.t.Fatalf("sessionshell.New: %v", err)
	}
	defer sh.Close()
	h := soakNewHostOnly(r.t, &g10ScriptProvider{}, nil, func(spec *Spec) {
		spec.Tools = []agentcore.AgentTool{&agenttool.BashTool{Shell: sh}}
	})
	log := newEventLog(h)

	shDone := make(chan error, 1)
	go func() {
		_, err := h.Invoke(r.ctx, "/sh sleep 30")
		shDone <- err
	}()
	waitFor(r.t, "the /sh registration", func() bool { return h.Snapshot().ShellBusy })

	closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err = h.Close(closeCtx)
	cancel()
	if err != nil {
		r.t.Fatalf("Close with /sh in flight = %v, want nil", err)
	}
	select {
	case err := <-shDone:
		if err != nil {
			r.t.Fatalf("the cancelled /sh returned %v", err)
		}
	case <-time.After(15 * time.Second):
		r.t.Fatal("Close did not cancel the /sh command")
	}
	waitFor(r.t, "the event stream to close", log.streamsClosed)
	if got := h.Snapshot().Operation; got != OpIdle {
		r.t.Fatalf("frozen snapshot Operation = %q, want idle", got)
	}
	if _, err := h.Invoke(r.ctx, "/help"); !errors.Is(err, ErrClosed) {
		r.t.Fatalf("Invoke after Close = %v, want ErrClosed", err)
	}
}

// permissionDenied covers the untrusted half of the permission gate that the
// Approve seed otherwise hides: an untrusted session with a denying Approver
// must not start the side-effect tool, must hand the model the operator's
// denial text, and must still end the run cleanly.
func (r *soakRun) permissionDenied() {
	tool := &probeTool{name: "soak_denied"}
	tool.body = func(context.Context, string, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
		return textResult("the denied tool ran"), nil
	}
	approver := &recordingApprover{decide: func(context.Context, PermissionRequest) (PermissionDecision, error) {
		return PermissionDecision{Allow: false}, nil
	}}
	cwd := r.t.TempDir()
	var mu sync.Mutex
	var secondRequest agentcore.MessageList
	prov := &recordingTurnProvider{
		onTurn: func(n int, req provider.CompletionRequest) agentcore.AssistantMessage {
			if n == 0 {
				return toolCallAssistant("soak-denied-call", tool.name, `{"description":"soak denied call"}`)
			}
			mu.Lock()
			secondRequest = append(agentcore.MessageList(nil), req.Context.Messages...)
			mu.Unlock()
			return textAssistant("denied answer")
		},
	}
	h, log := soakNewHost(r.t, prov, nil, func(spec *Spec) {
		spec.Approve = false
		spec.Cwd = cwd
		spec.Tools = []agentcore.AgentTool{tool}
		spec.Approver = approver
	})
	defer soakCloseHost(r.t, h, log)

	startPrompt(r.t, h, "go")
	waitFor(r.t, "the denied run to end", func() bool { return log.count(isDoneFrame) == 1 })
	soakAssertIdle(r.t, h, "after permission_denied")

	if n := tool.calls.Load(); n != 0 {
		r.t.Fatalf("denied tool executed %d time(s), want 0", n)
	}
	if n := log.count(func(ev Event) bool { _, ok := ev.(ToolStart); return ok }); n != 0 {
		r.t.Fatalf("denied call emitted %d ToolStart frame(s), want 0", n)
	}
	if n := log.count(func(ev Event) bool { _, ok := ev.(ToolEnd); return ok }); n != 0 {
		r.t.Fatalf("denied call emitted %d ToolEnd frame(s), want 0", n)
	}
	if n := len(approver.recorded()); n != 1 {
		r.t.Fatalf("Approver was consulted %d time(s), want 1", n)
	}
	mu.Lock()
	msgs := append(agentcore.MessageList(nil), secondRequest...)
	mu.Unlock()
	found := ""
	for _, m := range msgs {
		if tr, ok := m.(agentcore.ToolResultMessage); ok && tr.ToolCallID == "soak-denied-call" {
			found = agentcore.ContentToText(tr.Content)
		}
	}
	if !strings.Contains(found, "blocked") || !strings.Contains(found, "permission denied") {
		r.t.Fatalf("tool result seen by the model = %q, want the operator denial text", found)
	}
	if done := doneFrames(log.snapshot()); len(done) != 1 || done[0].Err != nil {
		r.t.Fatalf("Done frames after a denial = %+v, want one clean Done", done)
	}
}
