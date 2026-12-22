package hostremote

// This file implements the env-gated in-process soak for the hostremote adapter
// (spec-tui-host-split §9). The longstay harness drives `pigo serve` over the
// wire; this test drives the real hostmanager + hosthttp + hostclient HTTP stack
// through hostremote.Host, so the sequenced event stream, the §6.3 rebuild
// paths, lease recovery, session switching, tool attachments, issued-token
// scoping, the §4.7 reverse ask/permission requests and the fail-closed rules
// stay under -race for minutes instead of only in single-shot tests.
//
// Every scenario builds its own manager + hosthttp server + scripted session
// host (a cycle) and shuts the whole cycle down when it returns, explicitly at
// the end of the scenario instead of through t.Cleanup, so a long soak never
// piles up listeners, clients, sessions or goroutines until the test ends. All
// state, session and cwd directories live under the test's temp directories and
// its private PIGO_HOME: nothing touches the real ~/.pigo and every endpoint is
// a loopback listener on 127.0.0.1.
//
// It is skipped unless PIGO_SOAK=1. PIGO_SOAK_DURATION bounds the run (Go
// duration, default 30s) and PIGO_SOAK_SEED picks the deterministic scenario
// order (default 1), so a failure can be reproduced by re-running with the same
// seed and a longer duration.

import (
	"context"
	"errors"
	"math/rand"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostmanager"
)

const (
	// soakGoroutineSlack is how many goroutines a round may leave above the
	// count measured after the first round before the soak calls it a leak.
	// Runtime background goroutines (GC helpers, the netpoller, the race
	// detector) move the count by a handful; a cycle that keeps a server, pump
	// or renewal loop alive adds one per cycle and climbs past it in a few
	// rounds.
	soakGoroutineSlack = 16
	// soakSettleBound bounds how long the soak waits for a finished round's
	// goroutines to exit before it takes the count.
	soakSettleBound = 2 * time.Second
)

// soakRemoteGate reads the soak knobs and skips the test unless PIGO_SOAK is set.
func soakRemoteGate(t *testing.T) (time.Duration, int64) {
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

// soakRemote is one soak run's shared state.
type soakRemote struct {
	t *testing.T
	// root holds every cycle's directory: each cycle takes a fresh child and
	// removes it when the cycle ends.
	root string
	rng  *rand.Rand
}

// soakCycle is one manager + hosthttp server + scripted session-host factory,
// plus the adapters and raw connections the scenario opened on it. close()
// tears the whole cycle down, so nothing outlives the scenario.
type soakCycle struct {
	t        *testing.T
	m        *minired
	root     string
	teardown func()
	hosts    []*Host
	clients  []*hostclient.Client
	closed   bool
}

// cycle builds one hermetic cycle under a fresh directory of the soak's temp
// root. The scenario must hand the result to defer c.close().
func (s *soakRemote) cycle(mutate ...func(*hostmanager.Config)) *soakCycle {
	s.t.Helper()
	root, err := os.MkdirTemp(s.root, "cycle-")
	if err != nil {
		s.t.Fatalf("soak: create cycle dir: %v", err)
	}
	m, teardown := newMiniredCycle(s.t, root, mutate...)
	return &soakCycle{t: s.t, m: m, root: root, teardown: teardown}
}

// connect opens one HTTP connection on the cycle's private client directory and
// records it so the cycle's teardown closes it even when a scenario fails early.
func (c *soakCycle) connect(token string) *hostclient.Client {
	c.t.Helper()
	cl := c.m.connect(token)
	c.clients = append(c.clients, cl)
	return cl
}

// open attaches hostremote.Host to cl and records the adapter for teardown.
func (c *soakCycle) open(cl *hostclient.Client, opts Options) *Host {
	c.t.Helper()
	h, err := openHost(c.t, cl, opts)
	if err != nil {
		c.t.Fatalf("hostremote.Open: %v", err)
	}
	c.hosts = append(c.hosts, h)
	return h
}

// tryOpen is open for the scenarios that assert on the Open error.
func (c *soakCycle) tryOpen(cl *hostclient.Client, opts Options) (*Host, error) {
	c.t.Helper()
	h, err := openHost(c.t, cl, opts)
	if err == nil {
		c.hosts = append(c.hosts, h)
	}
	return h, err
}

// close shuts the cycle down: every adapter with its own bounded Close (which
// also closes that adapter's client), every remaining raw connection, then the
// manager and the HTTP server through the fixture teardown, and finally the
// cycle's directory. Both Host.Close and Client.Close are idempotent, so a
// scenario that already closed its host (or whose Open failed and closed the
// client) is unaffected.
func (c *soakCycle) close() {
	if c.closed {
		return
	}
	c.closed = true
	for _, h := range c.hosts {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = h.Close(ctx)
		cancel()
	}
	for _, cl := range c.clients {
		_ = cl.Close()
	}
	c.teardown()
	_ = os.RemoveAll(c.root)
}

// awaitGoroutineBaseline returns the goroutine count once it has stopped moving
// between two samples, so the first round's measurement ignores a teardown that
// is still finishing.
func awaitGoroutineBaseline() int {
	deadline := time.Now().Add(soakSettleBound)
	prev := -1
	for time.Now().Before(deadline) {
		n := runtime.NumGoroutine()
		if n == prev {
			return n
		}
		prev = n
		time.Sleep(10 * time.Millisecond)
	}
	return runtime.NumGoroutine()
}

// settleGoroutines waits up to soakSettleBound for the goroutine count to fall
// to at most target and returns the last count observed, which stays above
// target only when something keeps goroutines alive round after round.
func settleGoroutines(target int) int {
	deadline := time.Now().Add(soakSettleBound)
	for {
		n := runtime.NumGoroutine()
		if n <= target || time.Now().After(deadline) {
			return n
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestSoak_RemoteHost cycles the hostremote adapter through its scenarios until
// PIGO_SOAK_DURATION elapses. Each scenario owns one complete cycle (manager,
// HTTP server, session host, clients, adapters) and shuts it down before it
// returns, so a leaked goroutine, a wedged Close or a pile of retained servers
// surfaces as a failed assertion or a climbing goroutine count instead of a
// quiet leak.
func TestSoak_RemoteHost(t *testing.T) {
	duration, seed := soakRemoteGate(t)
	t.Setenv("PIGO_HOME", t.TempDir())

	s := &soakRemote{t: t, root: t.TempDir(), rng: rand.New(rand.NewSource(seed))}
	scenarios := []struct {
		name string
		run  func()
	}{
		{"open_submit_events", s.openSubmitEvents},
		{"full_rebuild_snapshot", s.fullRebuildSnapshot},
		{"dropped_frame_forced_history", s.droppedFrameForcedHistory},
		{"lease_expiry_recovery", s.leaseExpiryRecovery},
		{"session_switch_resume", s.sessionSwitchResume},
		{"tool_attachment_flow", s.toolAttachmentFlow},
		{"observer_attach", s.observerAttach},
		{"issued_token_scope", s.issuedTokenScope},
		{"reverse_ask_permission", s.reverseAskPermission},
		{"fail_closed_permission", s.failClosedPermission},
	}

	deadline := time.Now().Add(duration)
	counts := make([]int, len(scenarios))
	rounds, iterations, baseline := 0, 0, 0
	for time.Now().Before(deadline) {
		for _, idx := range s.rng.Perm(len(scenarios)) {
			if time.Now().After(deadline) {
				break
			}
			scenarios[idx].run()
			counts[idx]++
			rounds++
		}
		iterations++
		if iterations == 1 {
			baseline = awaitGoroutineBaseline()
			continue
		}
		if g := settleGoroutines(baseline + soakGoroutineSlack); g > baseline+soakGoroutineSlack {
			t.Fatalf("goroutines grew from %d after pass 1 to %d after pass %d (%d scenarios): a cycle is leaking", baseline, g, iterations, rounds)
		}
	}
	t.Logf("hostremote soak: rounds=%d seed=%d counts=%v", rounds, seed, counts)
	if rounds == 0 {
		t.Fatal("soak ran no scenario within the requested duration")
	}
}

// ---------- scenario 1: open + submit + sequenced events ----------

// openSubmitEvents opens a session as the owner, submits a prompt that reaches
// the scripted host, receives the sequenced frames in order and closes the
// adapter, which closes the events channel. It mirrors
// TestMiniredOpenSubmitAndEvents.
func (s *soakRemote) openSubmitEvents() {
	t := s.t
	cyc := s.cycle()
	defer cyc.close()
	m := cyc.m

	cl := cyc.connect(m.ownerTok)
	h := cyc.open(cl, Options{Cwd: m.cwd})

	if h.Role() != hostapi.RoleOwner || h.ReadOnly() {
		t.Fatalf("owner Open: role=%q readonly=%v, want owner and writable", h.Role(), h.ReadOnly())
	}
	if cmds := h.Commands(); len(cmds) == 0 || cmds[0].Name != "/status" {
		t.Fatalf("cached commands = %+v, want the host catalog", cmds)
	}
	if got := h.Snapshot().Model.ID; got != "script-model" {
		t.Fatalf("cached snapshot model = %q, want script-model", got)
	}
	if sid := h.sessionIDValue(); sid == "" {
		t.Fatal("Open left the adapter without a session id")
	}

	host := m.factory.last(t)
	const prompt = "hello soak"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sub, err := h.Submit(ctx, agenthost.SubmitRequest{Raw: prompt})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if sub.State != agenthost.SubmitStarted {
		t.Fatalf("Submit state = %v, want started", sub.State)
	}
	if n := host.submits.Load(); n != 1 {
		t.Fatalf("host submits = %d, want 1", n)
	}
	if got := host.lastPrompt(); got != prompt {
		t.Fatalf("host received prompt %q, want %q", got, prompt)
	}

	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: prompt})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "hi "})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "there"})
	host.emit(agenthost.ViewChanged{
		History:  agentcore.MessageList{assistantMsg("hi there")},
		Complete: true,
		ViewRev:  2,
	})
	host.emit(agenthost.TurnEnd{RunID: "r1", Message: assistantMsg("hi there")})
	host.emit(agenthost.Done{RunID: "r1"})

	var text string
	for {
		ev := nextEvent(t, h, 10*time.Second)
		switch e := ev.(type) {
		case agenthost.RunStarted:
			if e.RunID != "r1" || e.Prompt != prompt {
				t.Fatalf("run.started = %+v, want r1 with the prompt", e)
			}
		case agenthost.TextDelta:
			if e.RunID != "r1" {
				t.Fatalf("text.delta runId = %q, want r1", e.RunID)
			}
			text += e.Delta
		case agenthost.TurnEnd:
			text += "|turn.end"
		case agenthost.Done:
			text += "|done"
			goto drained
		default:
			t.Fatalf("unexpected event %#v", ev)
		}
	}
drained:
	if text != "hi there|turn.end|done" {
		t.Fatalf("event sequence = %q, want the streamed text then turn.end then done", text)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	if err := h.Close(ctx2); err != nil {
		t.Fatalf("owner Close: %v", err)
	}
	if res := h.CloseResult(); !res.Closed {
		t.Fatalf("CloseResult = %+v, want closed", res)
	}
	if hint := h.ResumeHintBeforeClose(); hint == "" {
		t.Fatal("ResumeHintBeforeClose is empty after Close")
	}
	// Close is idempotent.
	if err := h.Close(ctx2); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// The events channel is closed once Close has returned.
	select {
	case _, ok := <-h.Events():
		if ok {
			// One last event may have been queued before the pump stopped; the
			// channel must be closed right after it drains.
			for range h.Events() {
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the events channel did not close with the host")
	}
}

// ---------- scenario 2: full rebuild snapshot ----------

// fullRebuildSnapshot runs with a small replay ring and the cursor behind it,
// so a resync falls back on authoritative history: one snapshot carrying the
// whole tail, an in-band RebuildReady fence, then the next live delta exactly
// once. It mirrors TestMiniredResyncFullRebuildHandsOverOneSnapshot.
func (s *soakRemote) fullRebuildSnapshot() {
	t := s.t
	limits := hostapi.DefaultLimits()
	limits.MaxReplayEvents = 4
	cyc := s.cycle(func(cfg *hostmanager.Config) { cfg.Limits = limits })
	defer cyc.close()
	m := cyc.m

	cl := cyc.connect(m.ownerTok)
	h := cyc.open(cl, Options{Cwd: m.cwd})
	host := m.factory.last(t)

	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "go"})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "hel"})
	if ev := nextEvent(t, h, 10*time.Second); eventName(ev) != "run.started" {
		t.Fatalf("event 0 = %s (%#v), want run.started", eventName(ev), ev)
	}
	if ev := nextEvent(t, h, 10*time.Second); eventName(ev) != "text.delta" {
		t.Fatalf("event 1 = %s (%#v), want text.delta", eventName(ev), ev)
	}

	// Overflow the replay ring while the live stream keeps delivering: the
	// adapter sees every frame, the host's ring no longer holds the start.
	const burst = 8
	want := "hel"
	for i := 0; i < burst; i++ {
		host.emit(agenthost.TextDelta{RunID: "r1", Delta: "x"})
		want += "x"
	}
	for i := 0; i < burst; i++ {
		ev := nextEvent(t, h, 10*time.Second)
		td, ok := ev.(agenthost.TextDelta)
		if !ok || td.Delta != "x" {
			t.Fatalf("burst event %d = %s (%#v), want text.delta x", i, eventName(ev), ev)
		}
	}

	// Put the adapter's cursor behind the ring — the state a dropped frame or a
	// lost connection leaves — so the next rebuild has to fall back on history.
	h.seqMu.Lock()
	h.lastSeq = 1
	h.seqMu.Unlock()

	h.startResync("soak-full-rebuild")
	waitUntil(t, "the full rebuild settles", func() bool {
		h.seqMu.Lock()
		defer h.seqMu.Unlock()
		return !h.gate && !h.resyncBusy
	})

	snap := awaitRebuildSnapshot(t, h, 5*time.Second)
	if snap.Tail == nil || snap.Tail.RunID != "r1" {
		t.Fatalf("snapshot tail = %+v, want the unfinished run r1", snap.Tail)
	}
	if snap.Tail.Text != want {
		t.Fatalf("snapshot tail text = %q, want %q (the whole cumulative tail)", snap.Tail.Text, want)
	}

	ev := nextEvent(t, h, 10*time.Second)
	ready, ok := ev.(agenthost.RebuildReady)
	if !ok {
		t.Fatalf("first post-rebuild event = %s (%#v), want the RebuildReady fence", eventName(ev), ev)
	}
	if ready.Generation != snap.Generation {
		t.Fatalf("RebuildReady generation = %d, want the snapshot's %d", ready.Generation, snap.Generation)
	}
	// The tail lives in the snapshot only: no restated RunStarted / TextDelta
	// may follow the fence and append to what the front-end already shows.
	expectNoEvent(t, h, 200*time.Millisecond)

	// The tracking state adopted the tail, so the next live delta is emitted
	// once as its own increment.
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "lo"})
	ev = nextEvent(t, h, 10*time.Second)
	td, ok := ev.(agenthost.TextDelta)
	if !ok || td.Delta != "lo" || td.RunID != "r1" {
		t.Fatalf("post-rebuild event = %s (%#v), want only text.delta lo", eventName(ev), ev)
	}
	host.emit(agenthost.Done{RunID: "r1"})
	if ev := nextEvent(t, h, 10*time.Second); eventName(ev) != "done" {
		t.Fatalf("final event = %s (%#v), want done", eventName(ev), ev)
	}
}

// ---------- scenario 3: dropped-frame forced history rebuild ----------

// droppedFrameForcedHistory drops a frame the adapter's own queue had already
// consumed and asks for the forced rebuild: the snapshot carries the whole
// unfinished tail, the fence orders it, and the next live delta is emitted
// once. It mirrors TestMiniredDroppedFrameForcesAHistoryRebuild.
func (s *soakRemote) droppedFrameForcedHistory() {
	t := s.t
	cyc := s.cycle()
	defer cyc.close()
	m := cyc.m

	cl := cyc.connect(m.ownerTok)
	h := cyc.open(cl, Options{Cwd: m.cwd})
	host := m.factory.last(t)

	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "go"})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "a"})
	if ev := nextEvent(t, h, 10*time.Second); eventName(ev) != "run.started" {
		t.Fatalf("event 0 = %s (%#v), want run.started", eventName(ev), ev)
	}
	if ev := nextEvent(t, h, 10*time.Second); eventName(ev) != "text.delta" {
		t.Fatalf("event 1 = %s (%#v), want text.delta", eventName(ev), ev)
	}

	// A frame the adapter consumed (its cursor and tracking state moved on) and
	// its queue then dropped before the front-end saw it.
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "b"})
	if ev := nextEvent(t, h, 10*time.Second); eventName(ev) != "text.delta" {
		t.Fatalf("event 2 = %s (%#v), want text.delta", eventName(ev), ev)
	}
	// The connection is intact and the ring still covers the cursor, so only the
	// local drop asks for the rebuild — the incremental path would replay nothing.
	h.overflowResync()
	waitUntil(t, "the forced rebuild settles", func() bool {
		h.seqMu.Lock()
		defer h.seqMu.Unlock()
		return !h.gate && !h.resyncBusy
	})

	snap := awaitRebuildSnapshot(t, h, 5*time.Second)
	if snap.Tail == nil || snap.Tail.RunID != "r1" || snap.Tail.Text != "ab" {
		t.Fatalf("snapshot tail = %+v, want run r1 carrying the whole tail \"ab\"", snap.Tail)
	}
	ev := nextEvent(t, h, 10*time.Second)
	ready, ok := ev.(agenthost.RebuildReady)
	if !ok || ready.Generation != snap.Generation {
		t.Fatalf("first event after the rebuild = %s (%#v), want RebuildReady %d", eventName(ev), ev, snap.Generation)
	}
	expectNoEvent(t, h, 200*time.Millisecond)

	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "c"})
	ev = nextEvent(t, h, 10*time.Second)
	td, ok := ev.(agenthost.TextDelta)
	if !ok || td.Delta != "c" {
		t.Fatalf("post-rebuild event = %s (%#v), want only text.delta c", eventName(ev), ev)
	}
	host.emit(agenthost.Done{RunID: "r1"})
	if ev := nextEvent(t, h, 10*time.Second); eventName(ev) != "done" {
		t.Fatalf("final event = %s (%#v), want done", eventName(ev), ev)
	}
}

// ---------- scenario 4: lease expiry and recovery ----------

// leaseExpiryRecovery commits one turn, releases the HTTP lease and submits
// again: the adapter re-hellos and re-resumes, sends the prompt exactly once,
// keeps the transcript, renews the lease, tells the operator what happened and
// receives fresh frames. It mirrors
// TestLeaseExpiryRecoveryKeepsTranscriptAndResumes.
func (s *soakRemote) leaseExpiryRecovery() {
	t := s.t
	cyc := s.cycle()
	defer cyc.close()
	m := cyc.m

	cl := cyc.connect(m.ownerTok)
	h := cyc.open(cl, Options{Cwd: m.cwd})
	sink := collectEvents(h)
	host := m.factory.last(t)
	sid := h.sessionIDValue()

	// One committed turn, then a resume, so the adapter's transcript cache holds
	// something a lease loss could lose.
	emitCommittedTurn(t, sink, host, "the answer")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.Resume(ctx, sid); err != nil {
		t.Fatalf("Resume to seed the transcript cache: %v", err)
	}
	if got := historyText(h); !strings.Contains(got, "the answer") {
		t.Fatalf("cached transcript = %q, want the committed turn", got)
	}

	oldLease := cl.LeaseID()
	m.mgr.ReleaseLease(oldLease)

	res, err := h.Submit(ctx, agenthost.SubmitRequest{Raw: "after the lapse"})
	if err != nil {
		t.Fatalf("Submit after the lease was released: %v", err)
	}
	if res.State != agenthost.SubmitStarted {
		t.Fatalf("Submit state = %v, want started", res.State)
	}
	if n := host.submits.Load(); n != 1 {
		t.Fatalf("host submits = %d, want exactly 1: a refused prompt must not be dispatched twice", n)
	}
	if got := host.lastPrompt(); got != "after the lapse" {
		t.Fatalf("host received prompt %q, want the prompt that was retried", got)
	}
	if now := cl.LeaseID(); now == oldLease || now == "" {
		t.Fatalf("lease after recovery = %q, want a different lease than %q", now, oldLease)
	}
	if h.Role() != hostapi.RoleOwner || h.ReadOnly() {
		t.Fatalf("role after recovery = %q (readonly=%v), want owner", h.Role(), h.ReadOnly())
	}

	// The transcript is the one the front-end already had: neither dropped nor
	// replaced by a full history rebuild.
	if got := historyText(h); !strings.Contains(got, "the answer") {
		t.Fatalf("cached transcript after recovery = %q, want the committed turn intact", got)
	}
	requireNoRebuildSnapshot(t, h)

	// The operator is told, by name, that the lease was renewed.
	text := sink.waitNotice(t, "a notice explaining the lease renewal", "lease expired", sid)
	if !strings.Contains(text, "resumed session") {
		t.Fatalf("lease notice = %q, want it to say the session was resumed", text)
	}

	// A fresh subscription is open: the scripted host's next frames arrive.
	host.emit(agenthost.RunStarted{RunID: "r2", Prompt: "after the lapse"})
	host.emit(agenthost.TextDelta{RunID: "r2", Delta: "still streaming"})
	waitUntil(t, "the frame after the recovery was delivered", func() bool {
		return sink.hasTextDelta("still streaming")
	})
}

// ---------- scenario 5: session switch and resume history ----------

// sessionSwitchResume commits one turn, switches to a fresh session (empty
// transcript) and resumes the first one, whose committed history is restored
// from the host. It mirrors TestMiniredSessionSwitchAndResumeHistory.
func (s *soakRemote) sessionSwitchResume() {
	t := s.t
	cyc := s.cycle()
	defer cyc.close()
	m := cyc.m

	cl := cyc.connect(m.ownerTok)
	h := cyc.open(cl, Options{Cwd: m.cwd})
	sid1 := h.sessionIDValue()
	host1 := m.factory.last(t)

	// One committed turn on the first session, shadowed by ViewChanged just
	// before turn.end (the host contract).
	host1.emit(agenthost.RunStarted{RunID: "r1", Prompt: "question"})
	host1.emit(agenthost.ViewChanged{
		History:  agentcore.MessageList{assistantMsg("the answer")},
		Complete: true,
		ViewRev:  2,
	})
	host1.emit(agenthost.TurnEnd{RunID: "r1", Message: assistantMsg("the answer")})
	host1.emit(agenthost.Done{RunID: "r1"})
	for {
		if ev := nextEvent(t, h, 10*time.Second); eventName(ev) == "done" {
			break
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// A fresh session becomes active with an empty transcript.
	created, err := h.NewSession(ctx)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sid2 := h.sessionIDValue()
	if sid2 == "" || sid2 == sid1 {
		t.Fatalf("NewSession moved to %q, want a fresh id distinct from %q", sid2, sid1)
	}
	if len(created.View.History) != 0 {
		t.Fatalf("NewSession view carries %d messages, want none", len(created.View.History))
	}
	if snap := h.HistorySnapshot(); len(snap.History) != 0 {
		t.Fatalf("HistorySnapshot after NewSession = %+v, want an empty transcript", snap)
	}

	// Resuming the first session restores its committed history.
	resumed, err := h.Resume(ctx, sid1)
	if err != nil {
		t.Fatalf("Resume(%s): %v", sid1, err)
	}
	if h.sessionIDValue() != sid1 {
		t.Fatalf("Resume landed on %q, want %q", h.sessionIDValue(), sid1)
	}
	if h.Role() != hostapi.RoleOwner {
		t.Fatalf("resumed role = %q, want owner", h.Role())
	}
	if len(resumed.View.History) != 1 {
		t.Fatalf("resumed history = %d messages, want the single committed turn", len(resumed.View.History))
	}
	var am agentcore.AssistantMessage
	switch msg := resumed.View.History[0].(type) {
	case agentcore.AssistantMessage:
		am = msg
	case *agentcore.AssistantMessage:
		am = *msg
	default:
		t.Fatalf("resumed history[0] = %T, want an assistant message", resumed.View.History[0])
	}
	if got := agentcore.ContentToText(am.Content); !strings.Contains(got, "the answer") {
		t.Fatalf("resumed history text = %q, want the committed answer", got)
	}
	if got := h.HistorySnapshot(); len(got.History) != 1 || !got.Complete {
		t.Fatalf("HistorySnapshot after Resume = %d messages (complete=%v), want the committed turn", len(got.History), got.Complete)
	}
}

// ---------- scenario 6: tool attachment flow ----------

// toolAttachmentFlow drives one remote attachment over the real stack: views
// with their viewSeq and Focus implication, the duplicate-attach refusal, Send
// inputs in order, Detach reaching the tool, the observer lease's refusal and
// the Close teardown of a still-live attachment. It mirrors
// TestMiniredToolAttachmentFlow and TestMiniredAttachRefusals.
func (s *soakRemote) toolAttachmentFlow() {
	t := s.t
	cyc := s.cycle()
	defer cyc.close()
	m := cyc.m

	cl := cyc.connect(m.ownerTok)
	h := cyc.open(cl, Options{Cwd: m.cwd})
	sid := h.sessionIDValue()
	host := m.factory.last(t)
	// The hostmanager pump goroutine for an attachment exits when the tool's
	// views channel closes, so every call this scenario registers is ended
	// explicitly: a call id the scripted host never ends would leave its pump
	// blocked on the channel past the cycle's teardown.
	defer func() {
		for _, id := range []string{"call-1", "call-2", "call-3"} {
			host.endToolCall(id)
		}
	}()

	call := host.addToolCall("call-1")
	att, err := h.AttachTool("call-1")
	if err != nil {
		t.Fatalf("AttachTool: %v", err)
	}
	if att.Views == nil || att.Send == nil || att.Detach == nil {
		t.Fatalf("AttachTool returned an incomplete attachment: %+v", att)
	}

	// The tool's views arrive as tool.view control frames in Views, with the
	// host's viewSeq and the "input" Focus implication re-applied.
	call.views <- agenthost.ToolViewFrame{View: agentcore.ToolView{Kind: "terminal", Text: "one"}}
	frame := nextToolFrame(t, att.Views)
	if frame.Seq != 1 || frame.View.Kind != "terminal" || frame.View.Text != "one" || frame.View.Focus {
		t.Fatalf("first view = %+v, want seq 1 terminal/one without Focus", frame)
	}
	call.views <- agenthost.ToolViewFrame{View: agentcore.ToolView{Kind: "input", Text: "ready"}}
	frame = nextToolFrame(t, att.Views)
	if frame.Seq != 2 || frame.View.Kind != "input" || !frame.View.Focus {
		t.Fatalf("second view = %+v, want seq 2 input with Focus", frame)
	}

	// One attachment per call: the duplicate is refused and the first survives.
	if _, err := h.AttachTool("call-1"); !errors.Is(err, agenthost.ErrAttached) {
		t.Fatalf("duplicate AttachTool = %v, want ErrAttached", err)
	}

	// Send is tool.input: both inputs reach the tool in order.
	if err := att.Send(agentcore.ToolInput{Kind: "key", Data: "x"}); err != nil {
		t.Fatalf("Send x: %v", err)
	}
	if err := att.Send(agentcore.ToolInput{Kind: "key", Data: "y"}); err != nil {
		t.Fatalf("Send y: %v", err)
	}
	for _, want := range []string{"x", "y"} {
		select {
		case in := <-call.inputs:
			if in.Kind != "key" || in.Data != want {
				t.Fatalf("tool received %+v, want key/%s", in, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the tool received no input %q within 10s", want)
		}
	}

	// Detach on a live call: tool.detach reaches the host, the tool sees
	// Detached(), Views closes and Send is refused. Detach is idempotent.
	call2 := host.addToolCall("call-2")
	att2, err := h.AttachTool("call-2")
	if err != nil {
		t.Fatalf("AttachTool call-2: %v", err)
	}
	call2.views <- agenthost.ToolViewFrame{View: agentcore.ToolView{Kind: "terminal", Text: "two"}}
	if f := nextToolFrame(t, att2.Views); f.Seq != 1 || f.View.Text != "two" {
		t.Fatalf("call-2 view = %+v, want seq 1/two", f)
	}
	att2.Detach()
	expectViewsClosed(t, att2.Views)
	select {
	case <-call2.detached:
	default:
		t.Fatal("Detach did not reach the tool's Detached()")
	}
	att2.Detach()
	if got := call2.detaches.Load(); got != 1 {
		t.Fatalf("tool Detached() calls = %d, want 1", got)
	}
	if err := att2.Send(agentcore.ToolInput{Kind: "key"}); !errors.Is(err, agenthost.ErrDetached) {
		t.Fatalf("Send after Detach = %v, want ErrDetached", err)
	}

	// An observer lease is never granted tools.attach (TC-TOOL-011), and the
	// refused attach never reaches the tool or consumes the call.
	host.addToolCall("call-3")
	obsCl := cyc.connect(m.obsTok)
	obs := cyc.open(obsCl, Options{SessionID: sid})
	if obs.Role() != hostapi.RoleObserver {
		t.Fatalf("observer connection role = %q, want observer", obs.Role())
	}
	if obs.client.HasCapability(hostapi.CapToolsAttach) {
		t.Fatal("the observer lease was granted tools.attach")
	}
	if _, err := obs.AttachTool("call-3"); !errors.Is(err, agenthost.ErrUnsupported) {
		t.Fatalf("observer AttachTool = %v, want ErrUnsupported", err)
	}
	if host.toolAttached("call-3") {
		t.Fatal("a refused observer attach reached the tool")
	}

	// Close tears down a still-live attachment: Views closes so a front-end
	// blocked on it unblocks instead of leaking.
	att3, err := h.AttachTool("call-3")
	if err != nil {
		t.Fatalf("owner AttachTool call-3 after the observer refusal: %v", err)
	}
	if !host.toolAttached("call-3") {
		t.Fatal("the owner's AttachTool never reached the tool")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	expectViewsClosed(t, att3.Views)
	if err := att3.Send(agentcore.ToolInput{Kind: "key"}); !errors.Is(err, agenthost.ErrDetached) {
		t.Fatalf("Send after Close = %v, want ErrDetached", err)
	}
}

// ---------- scenario 7: observer attach ----------

// observerAttach has the owner publish an in-flight turn, attaches a second
// connection with an issued observer token, checks that it sees the partial,
// that every write is refused and that its Close detaches without closing the
// owner's session. It mirrors TestMiniredObserverAttachSeesPartialAndDetaches.
func (s *soakRemote) observerAttach() {
	t := s.t
	cyc := s.cycle()
	defer cyc.close()
	m := cyc.m

	c1 := cyc.connect(m.ownerTok)
	h1 := cyc.open(c1, Options{Cwd: m.cwd})
	sid := h1.sessionIDValue()

	host := m.factory.last(t)
	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "hello"})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "hel"})

	// The owner sees its own frames.
	if ev := nextEvent(t, h1, 10*time.Second); eventName(ev) != "run.started" {
		t.Fatalf("owner event 0 = %s (%#v), want run.started", eventName(ev), ev)
	}
	if ev := nextEvent(t, h1, 10*time.Second); eventName(ev) != "text.delta" {
		t.Fatalf("owner event 1 = %s (%#v), want text.delta", eventName(ev), ev)
	}

	// A second connection presents an issued observer token holding `history`.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	issued, err := c1.IssueToken(ctx, hostapi.WireIssueTokenParams{
		Role:         hostapi.RoleObserver,
		Capabilities: []string{hostapi.CapHistory},
	})
	if err != nil {
		t.Fatalf("host.issueToken: %v", err)
	}
	c2 := cyc.connect(issued.Token)
	h2 := cyc.open(c2, Options{SessionID: sid})

	if h2.Role() != hostapi.RoleObserver || !h2.ReadOnly() {
		t.Fatalf("observer attach: role=%q readonly=%v, want observer and read-only", h2.Role(), h2.ReadOnly())
	}
	if h2.sessionIDValue() != sid {
		t.Fatalf("observer attached to %q, want %q", h2.sessionIDValue(), sid)
	}
	// The observer attached mid-turn without any history: the in-flight turn is
	// reconstructed from the partial and arrives as the unseen frames only.
	first := nextEvent(t, h2, 10*time.Second)
	rs, ok := first.(agenthost.RunStarted)
	if !ok || rs.RunID != "r1" || rs.Prompt != "hello" {
		t.Fatalf("observer first event = %#v, want RunStarted r1 with the in-flight prompt", first)
	}
	second := nextEvent(t, h2, 10*time.Second)
	td, ok := second.(agenthost.TextDelta)
	if !ok || td.Delta != "hel" {
		t.Fatalf("observer second event = %#v, want the in-flight TextDelta hel", second)
	}
	// No duplicate of what the partial already covered.
	expectNoEvent(t, h2, 150*time.Millisecond)

	// Every write is refused by the real gate.
	if _, err := h2.Submit(ctx, agenthost.SubmitRequest{Raw: "nope"}); err == nil {
		t.Fatal("observer Submit succeeded")
	}
	if _, err := h2.Invoke(ctx, "/status"); err == nil {
		t.Fatal("observer Invoke succeeded")
	}
	if _, err := h2.SessionView(); err == nil {
		t.Fatal("observer SessionView succeeded")
	}

	// The live stream continues for both attachments.
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "lo"})
	for i, h := range []*Host{h1, h2} {
		ev := nextEvent(t, h, 10*time.Second)
		delta, ok := ev.(agenthost.TextDelta)
		if !ok || delta.Delta != "lo" {
			t.Fatalf("attachment %d event = %s (%#v), want the live TextDelta lo", i, eventName(ev), ev)
		}
	}

	// Closing the observer detaches: the owner's session stays alive and owned.
	ctxClose, cancelClose := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelClose()
	if err := h2.Close(ctxClose); err != nil {
		t.Fatalf("observer Close: %v", err)
	}
	if _, err := h1.SessionView(); err != nil {
		t.Fatalf("owner SessionView after the observer left: %v", err)
	}
	if _, err := h1.Submit(ctx, agenthost.SubmitRequest{Raw: "still mine"}); err != nil {
		t.Fatalf("owner Submit after the observer left: %v", err)
	}
	if got := host.submits.Load(); got != 1 {
		t.Fatalf("host submits = %d, want only the owner's prompt", got)
	}
}

// ---------- scenario 8: issued token session scope ----------

// issuedTokenScope mints a token scoped to one session: the other session is
// refused with ERR_FORBIDDEN and a message that does not reveal its id, the
// in-scope session attaches as an observer, and the scoped token cannot create
// a session. It mirrors TestMiniredIssuedTokenSessionScope.
func (s *soakRemote) issuedTokenScope() {
	t := s.t
	cyc := s.cycle()
	defer cyc.close()
	m := cyc.m

	c1 := cyc.connect(m.ownerTok)
	h1 := cyc.open(c1, Options{Cwd: m.cwd})
	sid1 := h1.sessionIDValue()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// A second session exists but is not in the token's scope.
	created, err := c1.CreateSession(ctx, hostclient.CreateOptions{Cwd: m.cwd})
	if err != nil {
		t.Fatalf("second session.create: %v", err)
	}
	sid2 := created.Session.ID
	if sid2 == "" || sid2 == sid1 {
		t.Fatalf("second session id = %q, want a fresh id", sid2)
	}

	issued, err := c1.IssueToken(ctx, hostapi.WireIssueTokenParams{
		Role:         hostapi.RoleObserver,
		Capabilities: []string{hostapi.CapHistory},
		SessionIDs:   []string{sid1},
	})
	if err != nil {
		t.Fatalf("host.issueToken: %v", err)
	}

	// The out-of-scope session is refused at the wire, and the refusal never
	// echoes the id.
	probe := cyc.connect(issued.Token)
	include := false
	_, rerr := probe.Resume(ctx, sid2, hostapi.WireSessionResumeParams{
		Mode: hostapi.ResumeModeObserver, IncludeHistory: &include, Subscribe: &include,
	})
	we := mustWireError(t, rerr)
	if we.Code != hostapi.ErrCodeForbidden {
		t.Fatalf("out-of-scope resume code = %d, want ERR_FORBIDDEN", we.Code)
	}
	if strings.Contains(rerr.Error(), sid2) {
		t.Fatalf("out-of-scope refusal echoed the session id: %v", rerr)
	}

	// Open on the out-of-scope session fails the same way and never echoes the
	// id (Open closes the client it was handed).
	refused := cyc.connect(issued.Token)
	if h, err := cyc.tryOpen(refused, Options{SessionID: sid2}); err == nil {
		_ = h.Close(context.Background())
		t.Fatal("Open succeeded on a session outside the token's scope")
	} else if strings.Contains(err.Error(), sid2) {
		t.Fatalf("Open refusal echoed the session id: %v", err)
	}

	// The in-scope session attaches read-only.
	c3 := cyc.connect(issued.Token)
	h3 := cyc.open(c3, Options{SessionID: sid1})
	if h3.Role() != hostapi.RoleObserver || !h3.ReadOnly() {
		t.Fatalf("scoped attach: role=%q readonly=%v, want observer and read-only", h3.Role(), h3.ReadOnly())
	}
	if h3.sessionIDValue() != sid1 {
		t.Fatalf("scoped attach landed on %q, want %q", h3.sessionIDValue(), sid1)
	}
	if _, err := h3.Submit(ctx, agenthost.SubmitRequest{Raw: "nope"}); err == nil {
		t.Fatal("observer token Submit succeeded")
	}
	// The scope cannot be widened by session.create either.
	if _, err := h3.NewSession(ctx); err == nil {
		t.Fatal("a session-scoped token created a new session")
	}
}

// ---------- scenario 9: reverse ask and permission ----------

// soakApprover answers permission.request the way a front-end operator would,
// picking the decision from the tool name so one scenario covers allow-once,
// allow-for-session and deny.
type soakApprover struct {
	calls atomic.Int64
	mu    sync.Mutex
	seen  []agenthost.PermissionRequest
}

func (a *soakApprover) ApproveTool(_ context.Context, req agenthost.PermissionRequest) (agenthost.PermissionDecision, error) {
	a.calls.Add(1)
	a.mu.Lock()
	a.seen = append(a.seen, req)
	a.mu.Unlock()
	switch req.ToolName {
	case "write":
		return agenthost.PermissionDecision{Allow: true}, nil
	case "edit":
		return agenthost.PermissionDecision{Allow: true, Always: true}, nil
	default:
		return agenthost.PermissionDecision{Allow: false}, nil
	}
}

func (a *soakApprover) requests() []agenthost.PermissionRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]agenthost.PermissionRequest(nil), a.seen...)
}

// soakPrompter answers ask.request by selecting the first option of every
// question, or free text when a question offers none.
type soakPrompter struct {
	calls atomic.Int64
	mu    sync.Mutex
	seen  []agentcore.AskRequest
}

func (p *soakPrompter) Ask(_ context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error) {
	p.calls.Add(1)
	p.mu.Lock()
	p.seen = append(p.seen, req)
	p.mu.Unlock()
	answers := make([]agentcore.AskAnswer, 0, len(req.Questions))
	for _, q := range req.Questions {
		if len(q.Options) > 0 {
			answers = append(answers, agentcore.AskAnswer{Selected: []string{q.Options[0]}})
			continue
		}
		answers = append(answers, agentcore.AskAnswer{Text: "soak free text"})
	}
	return agentcore.AskResponse{Answers: answers}, nil
}

func (p *soakPrompter) requests() []agentcore.AskRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]agentcore.AskRequest(nil), p.seen...)
}

// soakPermOutcome is one Approver call's result, tagged with the request it
// answers so concurrent requests can be asserted individually.
type soakPermOutcome struct {
	req agenthost.PermissionRequest
	dec agenthost.PermissionDecision
	err error
}

// reverseAskPermission drives §4.7 end to end: the scripted host's manager
// Approver and Prompter (the exact seams agenthost's permission gate and
// question tool hold) send permission.request / ask.request over the owner
// lease's control stream, and the hostremote.Host opened with real
// Options{Approver, Prompter} answers them: allow once, allow for session,
// deny, and an ask answered with the selected option.
func (s *soakRemote) reverseAskPermission() {
	t := s.t
	cyc := s.cycle()
	defer cyc.close()
	m := cyc.m

	approver := &soakApprover{}
	prompter := &soakPrompter{}
	cl := cyc.connect(m.ownerTok)
	h := cyc.open(cl, Options{Cwd: m.cwd, Approver: approver, Prompter: prompter})
	host := m.factory.last(t)

	// A reverse request is delivered to the owner lease's control stream, which
	// is this adapter's SSE subscription. A frame delivered here proves that
	// stream is live before the host asks anything.
	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "reverse"})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "live"})
	if ev := nextEvent(t, h, 10*time.Second); eventName(ev) != "run.started" {
		t.Fatalf("first event = %s (%#v), want run.started", eventName(ev), ev)
	}
	if ev := nextEvent(t, h, 10*time.Second); eventName(ev) != "text.delta" {
		t.Fatalf("second event = %s (%#v), want text.delta", eventName(ev), ev)
	}

	seamApprover := host.sessionApprover()
	seamPrompter := host.sessionPrompter()
	if seamApprover == nil || seamPrompter == nil {
		t.Fatal("the session config carried no approver/prompter seams")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	permReqs := []agenthost.PermissionRequest{
		{CallID: "c1", ToolName: "write", InputPreview: "write notes.txt", Cwd: m.cwd},
		{CallID: "c2", ToolName: "edit", InputPreview: "edit notes.txt", Cwd: m.cwd},
		{CallID: "c3", ToolName: "bash", InputPreview: "command: rm -rf /tmp/x", Cwd: m.cwd},
	}
	permResults := make(chan soakPermOutcome, len(permReqs))
	for _, req := range permReqs {
		req := req
		go func() {
			dec, err := seamApprover.ApproveTool(ctx, req)
			permResults <- soakPermOutcome{req: req, dec: dec, err: err}
		}()
	}
	type soakAskOutcome struct {
		res agentcore.AskResponse
		err error
	}
	askResults := make(chan soakAskOutcome, 1)
	go func() {
		res, err := seamPrompter.Ask(ctx, agentcore.AskRequest{Questions: []agentcore.AskQuestion{
			{Question: "q?", Options: []string{"a", "b"}},
		}})
		askResults <- soakAskOutcome{res: res, err: err}
	}()

	wantDecisions := map[string]agenthost.PermissionDecision{
		"write": {Allow: true},
		"edit":  {Allow: true, Always: true},
		"bash":  {Allow: false},
	}
	for i := 0; i < len(permReqs); i++ {
		var out soakPermOutcome
		select {
		case out = <-permResults:
		case <-time.After(10 * time.Second):
			t.Fatal("a permission.request was never answered")
		}
		if out.err != nil {
			t.Fatalf("%s permission.request = error %v, want a decision", out.req.ToolName, out.err)
		}
		want := wantDecisions[out.req.ToolName]
		if out.dec != want {
			t.Fatalf("%s decision = %+v, want %+v", out.req.ToolName, out.dec, want)
		}
	}

	var askOut soakAskOutcome
	select {
	case askOut = <-askResults:
	case <-time.After(10 * time.Second):
		t.Fatal("the ask.request was never answered")
	}
	if askOut.err != nil {
		t.Fatalf("ask.request = error %v, want the operator's answer", askOut.err)
	}
	if len(askOut.res.Answers) != 1 {
		t.Fatalf("ask answers = %+v, want one answer", askOut.res.Answers)
	}
	if got := askOut.res.Answers[0].Selected; len(got) != 1 || got[0] != "a" {
		t.Fatalf("ask answer selected = %v, want the first option \"a\"", got)
	}
	if askOut.res.Answers[0].Text != "" {
		t.Fatalf("ask answer text = %q, want empty", askOut.res.Answers[0].Text)
	}

	// The front-end seams saw every request with the §4.7 DTO fields intact.
	if got := approver.calls.Load(); got != int64(len(permReqs)) {
		t.Fatalf("approver calls = %d, want %d", got, len(permReqs))
	}
	seenPerm := map[string]agenthost.PermissionRequest{}
	for _, req := range approver.requests() {
		seenPerm[req.ToolName] = req
	}
	for _, want := range permReqs {
		got, ok := seenPerm[want.ToolName]
		if !ok {
			t.Fatalf("the approver never saw the %s request", want.ToolName)
		}
		if got.CallID != want.CallID || got.ToolName != want.ToolName || got.InputPreview != want.InputPreview {
			t.Fatalf("approver saw %+v, want callId %q, toolName %q and preview %q",
				got, want.CallID, want.ToolName, want.InputPreview)
		}
		if got.Cwd == "" {
			t.Fatalf("approver saw no cwd for %s", want.ToolName)
		}
	}
	if got := prompter.calls.Load(); got != 1 {
		t.Fatalf("prompter calls = %d, want 1", got)
	}
	seenAsk := prompter.requests()
	if len(seenAsk) != 1 || len(seenAsk[0].Questions) != 1 {
		t.Fatalf("prompter saw %+v, want the one question", seenAsk)
	}
	q := seenAsk[0].Questions[0]
	if q.Question != "q?" || len(q.Options) != 2 || q.Options[0] != "a" || q.Options[1] != "b" {
		t.Fatalf("prompter question = %+v, want \"q?\" with options [a b]", q)
	}
}

// ---------- scenario 10: fail-closed permission ----------

// failClosedPermission pins the two fail-closed permission shapes: an adapter
// opened without an Approver answers a live permission.request with a plain
// denial (never silence, never an approval), and a manager with no owner lease
// fails closed at once without waiting for a client that cannot be reached.
func (s *soakRemote) failClosedPermission() {
	t := s.t
	cyc := s.cycle()
	defer cyc.close()
	m := cyc.m

	// No Approver: every permission request must be answered with a denial.
	cl := cyc.connect(m.ownerTok)
	h := cyc.open(cl, Options{Cwd: m.cwd})
	host := m.factory.last(t)

	// Make sure the owner control stream is live before the host asks.
	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "fail closed"})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "live"})
	if ev := nextEvent(t, h, 10*time.Second); eventName(ev) != "run.started" {
		t.Fatalf("first event = %s (%#v), want run.started", eventName(ev), ev)
	}
	if ev := nextEvent(t, h, 10*time.Second); eventName(ev) != "text.delta" {
		t.Fatalf("second event = %s (%#v), want text.delta", eventName(ev), ev)
	}

	approver := host.sessionApprover()
	if approver == nil {
		t.Fatal("the session config carried no approver seam")
	}
	req := agenthost.PermissionRequest{
		CallID: "c1", ToolName: "bash", InputPreview: "command: rm -rf /tmp/x", Cwd: m.cwd,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	dec, err := approver.ApproveTool(ctx, req)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ApproveTool without an Approver = error %v, want a plain denial", err)
	}
	if dec.Allow || dec.Always {
		t.Fatalf("decision without an Approver = %+v, want a plain denial", dec)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("the denial took %v, want a prompt fail-closed answer", elapsed)
	}

	// No owner: the manager's Approver fails closed at once. The adapter's own
	// stream is closed first so nothing can auto-resume the session back into
	// ownership between the release and the call.
	h.closeSubscription()
	m.mgr.ReleaseLease(cl.LeaseID())
	start = time.Now()
	dec, err = approver.ApproveTool(ctx, req)
	elapsed = time.Since(start)
	if err == nil {
		t.Fatal("ApproveTool with no owner returned no error")
	}
	if dec.Allow {
		t.Fatalf("decision with no owner = %+v, want a denial", dec)
	}
	if !strings.Contains(err.Error(), "no client owns this session") {
		t.Fatalf("ownerless Approver error = %v, want the bounded no-owner reason", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("the ownerless denial took %v, want an immediate fail-closed answer", elapsed)
	}
}
