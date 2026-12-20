// This file holds the lifecycle and fault-isolation contract tests
// (spec-host-standard-interface §6.4, §4.5, §11; TC-LIFE-002..011): what a
// client can still rely on when a session closes, when events are dropped, when
// the sub-agent jobs outlive their run, when persistence fails, when a goroutine
// panics and when diagnostics are emitted.
package hostmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/session"
)

// TestDoneDroppedDuringCloseKeepsCloseResultTruthful is TC-LIFE-002: events may
// be dropped when a subscriber cannot keep up (§6.4: "关闭期间事件可丢"), but the
// outcome of the close must not be lost with them. The subscriber whose queue
// overflowed is told resync.required{overflow} and its stream ends — no done, no
// session.closed frame — so a client can never read its own stream for the
// result. `session.close` still returns the real CloseResult (resumeHint,
// saveWarning, ok) and a retry returns the same one: the outcome survives the
// dropped frames.
func TestDoneDroppedDuringCloseKeepsCloseResultTruthful(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.MaxSubscriberEvents = 2
	f := newFixture(t, func(c *Config) {
		c.Limits = limits
		c.SessionCloseGrace = 2 * time.Second
	})
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no live subscription")
	}

	// The host is about to end with a persistence failure: the warning must
	// reach the client through CloseResult, because the Done frame will not.
	host.script(func(h *fakeHost) {
		h.closeRes = agenthost.CloseResult{
			Closed:      true,
			ResumeHint:  "pigo --resume " + id,
			PersistErr:  errors.New("disk full while saving"),
			SaveWarning: errors.New("earlier warning"),
		}
	})

	// Three frames go out while nobody drains the subscription: the third one
	// overflows the queue and the subscription is removed with resync.required,
	// dropping the events it could not deliver.
	for i := 0; i < 3; i++ {
		host.emit(agenthost.Notice{Rev: uint64(i + 1), Text: "n"})
	}
	waitFor(t, func() bool { return hubSubCount(f, id) == 0 })
	frames := drainUntilEnd(t, sub)
	if len(frames) == 0 || frames[len(frames)-1].Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("overflowed stream tail = %v, want resync.required", eventTypes(frames))
	}
	var resync hostapi.WireResyncRequiredData
	eventData(t, frames[len(frames)-1].Event, &resync)
	if resync.Reason != hostapi.ResyncOverflow || resync.SessionID != id {
		t.Fatalf("resync data = %+v, want overflow for session %s", resync, id)
	}
	if resync.LastSeq == 0 {
		t.Fatalf("resync lastSeq = 0, want the last published seq")
	}
	for _, fr := range frames {
		if fr.Event.Type == hostapi.EventTypeSessionClosed {
			t.Fatalf("an overflowed stream must not also deliver session.closed: %v", eventTypes(frames))
		}
	}

	// Close: the real outcome is returned, not a fabricated success.
	res := f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireCloseResult)
	if !res.OK {
		t.Fatalf("close = %+v, want ok=true (the host reported Closed)", res)
	}
	if res.ResumeHint != "pigo --resume "+id {
		t.Fatalf("close resumeHint = %q, want the host's hint", res.ResumeHint)
	}
	if res.SaveWarning == nil || res.SaveWarning.Code != hostapi.ErrCodePersistFailed {
		t.Fatalf("close saveWarning = %+v, want ERR_PERSIST_FAILED (1020)", res.SaveWarning)
	}
	if strings.TrimSpace(res.SaveWarning.Message) == "" {
		t.Fatal("close saveWarning carries an empty message")
	}
	// The retry is idempotent and returns the very same result (the Done frame is
	// still gone, so the cache is the only source left).
	again := f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireCloseResult)
	if again.OK != res.OK || again.ResumeHint != res.ResumeHint || (again.SaveWarning == nil) != (res.SaveWarning == nil) {
		t.Fatalf("close retry = %+v, want the cached %+v", again, res)
	}
	if again.SaveWarning != nil && again.SaveWarning.Code != res.SaveWarning.Code {
		t.Fatalf("close retry saveWarning code = %d, want %d", again.SaveWarning.Code, res.SaveWarning.Code)
	}
	// The session is finalized exactly once and has left the registry.
	if got := host.closeCount(); got != 1 {
		t.Fatalf("host closed %d times, want 1", got)
	}
	if f.m.session(id) != nil {
		t.Fatal("the finalized session is still in the registry")
	}
}

// TestCloseWithRunningSubAgentJobsIsBounded is TC-LIFE-003: a session whose
// sub-agent jobs are still running closes within the configured grace. The caller
// gets ERR_DEADLINE (never a silent success and never a permanent hang), the
// session stays closing with its own job report readable, and once the host
// finally returns, a retry observes the real result — including a job-shutdown
// timeout, which must not be reported as a clean close.
func TestCloseWithRunningSubAgentJobsIsBounded(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.SessionCloseGrace = 25 * time.Millisecond })
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	sub, _ := f.m.Subscription(created.SubscriptionID)

	// The session's job projection: one running sub-agent.
	host.setSubAgents([]agenthost.SubAgentSnapshot{{
		ID: "job-a1", Desc: "scan the repo", Activity: "reading", Tokens: 42,
	}}, 5)
	// The host's close path waits for the job and does not finish inside the
	// grace; when it eventually returns it reports a bounded-wait timeout.
	host.script(func(h *fakeHost) {
		h.closeErr = agenthost.ErrCloseTimeout
		h.closeRes = agenthost.CloseResult{Closed: false, ResumeHint: "pigo --resume " + id}
	})
	release := host.blockClose()

	start := time.Now()
	_, err := f.call(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})
	if got := errCodeOf(t, err); got != hostapi.ErrCodeDeadline {
		t.Fatalf("close while the job runs: code = %d, want ERR_DEADLINE (1008)", got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("close waited %v, want it bounded by the close grace", elapsed)
	}

	// While closing, the session is still readable and its job report is its own.
	state := stateOf(t, f, lease, id)
	if len(state.SubAgents) != 1 || state.SubAgents[0].ID != "job-a1" || state.SubAgentsVersion != 5 {
		t.Fatalf("state while closing = %+v, want this session's running job", state.SubAgents)
	}
	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: id, Text: "x", ClientPromptID: "p1",
	}); errCodeOf(t, err) != hostapi.ErrCodeClosed {
		t.Fatalf("prompt while closing: code = %d, want ERR_CLOSED", errCodeOf(t, err))
	}

	// The job finishes: the finalizer observes the host's real outcome — the
	// bounded-wait timeout — so a retry must not report a clean close.
	release()
	waitFor(t, func() bool { return f.m.session(id) == nil })
	res := f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireCloseResult)
	if res.OK {
		t.Fatalf("close retry = %+v, want ok=false: the job shutdown timed out", res)
	}
	if res.ResumeHint != "pigo --resume "+id {
		t.Fatalf("close retry resumeHint = %q, want the frozen hint", res.ResumeHint)
	}
	frames := drainUntilEnd(t, sub)
	if len(frames) == 0 || frames[len(frames)-1].Event.Type != hostapi.EventTypeSessionClosed {
		t.Fatalf("stream tail = %v, want it to end with session.closed", eventTypes(frames))
	}

	// A session whose close returns an incomplete result makes host.shutdown
	// report a failure rather than ok.
	f2 := newFixture(t, func(c *Config) { c.SessionCloseGrace = time.Second })
	lease2 := f2.localLease()
	f2.create(lease2)
	host2 := f2.factory.last()
	host2.script(func(h *fakeHost) {
		h.closeErr = agenthost.ErrCloseTimeout
		h.closeRes = agenthost.CloseResult{Closed: false, ResumeHint: "h"}
	})
	sd := f2.m.Shutdown(context.Background(), hostapi.ShutdownReasonShutdown)
	if sd.OK || sd.Error == nil {
		t.Fatalf("shutdown with an unclean session = %+v, want ok=false with an error", sd)
	}
	if sd.Error.Code == 0 {
		t.Fatalf("shutdown error carries no code: %+v", sd.Error)
	}
}

// hubSubCount reads a live session's subscription count (0 when gone).
func hubSubCount(f *fixture, id string) int {
	s := f.m.session(id)
	if s == nil {
		return 0
	}
	return s.hub.SubCount()
}

// TestCrossSessionIsolationToolsJobsClose is TC-LIFE-004: two sessions that even
// share a cwd keep their prompts, events, job reports, deny policy, grants and
// close strictly apart. Closing or re-policing one never disturbs the other.
func TestCrossSessionIsolationToolsJobsClose(t *testing.T) {
	f := newFixture(t, func(c *Config) { c.DenySideEffects = true })
	leaseA := f.hello(f.m.NewHTTPPrincipal("conn-a", hostapi.RoleOwner))
	leaseB := f.hello(f.m.NewHTTPPrincipal("conn-b", hostapi.RoleOwner))

	createdA := f.create(leaseA)
	hostA := f.factory.last()
	createdB := f.create(leaseB)
	hostB := f.factory.last()
	idA, idB := createdA.Session.ID, createdB.Session.ID
	subA, _ := f.m.Subscription(createdA.SubscriptionID)
	subB, _ := f.m.Subscription(createdB.SubscriptionID)

	hostA.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "run-a"}, nil)
	hostB.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "run-b"}, nil)
	hostA.setSubAgents([]agenthost.SubAgentSnapshot{{ID: "job-a", Desc: "a"}}, 3)
	hostB.setSubAgents([]agenthost.SubAgentSnapshot{{ID: "job-b", Desc: "b"}}, 7)

	// A prompt on A reaches only A's host, and only A's subscribers see A's events.
	if _, err := f.call(leaseA, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: idA, Text: "for A", ClientPromptID: "pa",
	}); err != nil {
		t.Fatalf("prompt A: %v", err)
	}
	if gotA, gotB := len(hostA.submitRequests()), len(hostB.submitRequests()); gotA != 1 || gotB != 0 {
		t.Fatalf("submit counts A/B = %d/%d, want 1/0", gotA, gotB)
	}
	emitAndWait(t, f, idA, hostA, agenthost.TextDelta{RunID: "run-a", Delta: "only A"})
	delta := drainUntilType(t, subA, hostapi.EventTypeTextDelta, "run-a")
	if delta.SessionID != idA {
		t.Fatalf("A's text.delta sessionId = %q, want %q", delta.SessionID, idA)
	}
	var td hostapi.WireTextDeltaData
	eventData(t, delta, &td)
	if td.Delta != "only A" {
		t.Fatalf("A's text.delta = %q, want this session's text", td.Delta)
	}
	if leaked := drainAvailable(t, subB); len(leaked) != 0 {
		t.Fatalf("B's subscription saw A's traffic: %v", eventTypes(leaked))
	}

	// B cannot prompt A, and the two job reports never mix.
	if _, err := f.call(leaseB, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: idA, Text: "hijack", ClientPromptID: "pb",
	}); errCodeOf(t, err) != hostapi.ErrCodeForbidden {
		t.Fatalf("B prompting A: code = %d, want forbidden", errCodeOf(t, err))
	}
	stateA, stateB := stateOf(t, f, leaseA, idA), stateOf(t, f, leaseB, idB)
	if len(stateA.SubAgents) != 1 || stateA.SubAgents[0].ID != "job-a" || stateA.SubAgentsVersion != 3 {
		t.Fatalf("A's job report = %+v v%d, want its own", stateA.SubAgents, stateA.SubAgentsVersion)
	}
	if len(stateB.SubAgents) != 1 || stateB.SubAgents[0].ID != "job-b" || stateB.SubAgentsVersion != 7 {
		t.Fatalf("B's job report = %+v v%d, want its own", stateB.SubAgents, stateB.SubAgentsVersion)
	}

	// Releasing A's lease re-polices only A's host: deny goes to the host flag and
	// A's grants are cleared; B has neither seen another deny call nor a grant
	// clear.
	clearsBBefore := hostB.grantsCleared()
	denyBBefore := len(hostB.denyTrace())
	f.m.ReleaseLease(leaseA)
	traceA := hostA.denyTrace()
	if len(traceA) == 0 || traceA[len(traceA)-1] != true {
		t.Fatalf("A deny trace after release = %v, want a trailing true", traceA)
	}
	if hostA.grantsCleared() == 0 {
		t.Fatal("A's grants were not cleared when its lease was released")
	}
	if got := len(hostB.denyTrace()); got != denyBBefore {
		t.Fatalf("B's host received %d deny calls from A's lease release, want 0", got-denyBBefore)
	}
	if got := hostB.grantsCleared(); got != clearsBBefore {
		t.Fatalf("B's grants were cleared by A's lease release (%d → %d)", clearsBBefore, got)
	}

	// Take A back over and close it: B's host, subscription and ownership are
	// untouched.
	leaseA2 := f.hello(f.m.NewHTTPPrincipal("conn-a2", hostapi.RoleOwner))
	claim := resumeResult(t, f, leaseA2, hostapi.WireSessionResumeParams{
		SessionID: idA, Mode: hostapi.ResumeModeOwner, IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	if claim.Role != hostapi.RoleOwner {
		t.Fatalf("claiming A after the release: role = %q, want owner", claim.Role)
	}
	closeA := f.mustCall(leaseA2, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: idA}).(hostapi.WireCloseResult)
	if !closeA.OK {
		t.Fatalf("close A = %+v", closeA)
	}
	if got := hostA.closeCount(); got != 1 {
		t.Fatalf("A's host closed %d times, want 1", got)
	}
	if got := hostB.closeCount(); got != 0 {
		t.Fatalf("closing A closed B's host %d times, want 0", got)
	}
	if f.m.session(idB) == nil {
		t.Fatal("closing A removed B from the registry")
	}
	if got := liveSession(t, f, idB).OwnerLease(); got != leaseB {
		t.Fatalf("B's owner after A closed = %q, want %q", got, leaseB)
	}
	// B's stream is still live: a new event arrives, and the stream has not ended.
	emitAndWait(t, f, idB, hostB, agenthost.Notice{Rev: 9, Text: "still here"})
	live := drainUntilType(t, subB, hostapi.EventTypeNotice, "")
	if live.SessionID != idB {
		t.Fatalf("B's notice after A closed = %+v, want session %s", live, idB)
	}
	var nd hostapi.WireNoticeData
	eventData(t, live, &nd)
	if nd.Rev != 9 || nd.Text != "still here" {
		t.Fatalf("B's notice payload = %+v, want rev 9 'still here'", nd)
	}
	if ids := f.m.SessionIDs(); len(ids) != 1 || ids[0] != idB {
		t.Fatalf("live sessions = %v, want only %s", ids, idB)
	}
	// And B can still run a turn afterwards.
	if _, err := f.call(leaseB, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: idB, Text: "for B", ClientPromptID: "pb2",
	}); err != nil {
		t.Fatalf("prompt B after A closed: %v", err)
	}
	if got := len(hostB.submitRequests()); got != 1 {
		t.Fatalf("B's host saw %d submits after A closed, want 1", got)
	}
}

// TestPersistFailureSurfacesInDoneAndClose is TC-LIFE-005: a run-end save
// failure rides the done frame's saveWarning and the close failure rides
// CloseResult.saveWarning, both as ERR_PERSIST_FAILED (1020, §4.5). The session
// keeps working after a warning, the host is closed exactly once, and the
// transcript already on disk is left intact.
func TestPersistFailureSurfacesInDoneAndClose(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	sub, _ := f.m.Subscription(created.SubscriptionID)

	// A transcript is already on disk for this id (from an earlier process).
	writePersistedSession(t, f, id, "m", "earlier prompt")
	path := filepath.Join(f.m.store.Dir(), session.FileName(id))
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read persisted transcript: %v", err)
	}

	// Run-end persistence fails: the done frame must carry the warning (1020).
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "hi"})
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "r1", SaveWarning: errors.New("disk full")})
	var done hostapi.WireDoneData
	eventData(t, drainUntilType(t, sub, hostapi.EventTypeDone, "r1"), &done)
	if done.Error != nil {
		t.Fatalf("done error = %+v, want none (the run itself succeeded)", done.Error)
	}
	if done.SaveWarning == nil || done.SaveWarning.Code != hostapi.ErrCodePersistFailed {
		t.Fatalf("done saveWarning = %+v, want ERR_PERSIST_FAILED (1020)", done.SaveWarning)
	}
	if strings.TrimSpace(done.SaveWarning.Message) == "" {
		t.Fatal("done saveWarning has an empty message")
	}

	// The session keeps working after the warning.
	host.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r2"}, nil)
	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: id, Text: "again", ClientPromptID: "p-after-warning",
	}); err != nil {
		t.Fatalf("prompt after a save warning: %v", err)
	}
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "r2"})
	var clean hostapi.WireDoneData
	eventData(t, drainUntilType(t, sub, hostapi.EventTypeDone, "r2"), &clean)
	if clean.SaveWarning != nil {
		t.Fatalf("a clean run carried a saveWarning: %+v", clean.SaveWarning)
	}

	// Close persistence fails: the close result carries the warning and the
	// resume hint, and the session is still finalized.
	host.script(func(h *fakeHost) {
		h.closeRes = agenthost.CloseResult{
			Closed:      true,
			ResumeHint:  "pigo --resume " + id,
			SaveWarning: errors.New("run warning"),
			PersistErr:  errors.New("final write failed"),
		}
	})
	cr := f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireCloseResult)
	if !cr.OK || cr.ResumeHint != "pigo --resume "+id {
		t.Fatalf("close = %+v, want ok with the resume hint", cr)
	}
	if cr.SaveWarning == nil || cr.SaveWarning.Code != hostapi.ErrCodePersistFailed {
		t.Fatalf("close saveWarning = %+v, want 1020", cr.SaveWarning)
	}
	if !strings.Contains(cr.SaveWarning.Message, "final write failed") {
		t.Fatalf("close saveWarning message = %q, want the PersistErr text (PersistErr wins over SaveWarning)", cr.SaveWarning.Message)
	}
	if f.m.session(id) != nil {
		t.Fatal("a close with a persistence warning must still finalize the session")
	}

	// The transcript that was already on disk is untouched: the failed close
	// warned about its own write, it did not truncate or corrupt the old file.
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read persisted transcript after close: %v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("the persisted transcript changed during a failed close:\nbefore %q\nafter  %q", before, after)
	}
	if _, err := f.m.store.LoadHeader(id); err != nil {
		t.Fatalf("the persisted transcript is no longer loadable: %v", err)
	}
}

// TestGoroutinePanicIsolation is TC-LIFE-006's manager/hub half: a panic raised
// while a session is finalizing, or while the hub's state goroutine runs its
// coalescing flush, must be recovered so the process survives, the client gets
// a safe error instead of a hang, and no stack trace leaks into the wire error.
// The scenario runs in a child process because an unrecovered panic in a
// goroutine would otherwise take the whole test binary down with it.
func TestGoroutinePanicIsolation(t *testing.T) {
	for _, mode := range []string{"finalizer", "state"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLifecyclePanicChildHelper$", "-test.timeout=20s")
			cmd.Env = append(os.Environ(), "HOSTMANAGER_PANIC_HELPER="+mode)
			out, err := cmd.CombinedOutput()
			text := string(out)
			if err != nil {
				t.Fatalf("a panic in the %s goroutine was not recovered (the process died):\n%s", mode, excerpt(text, 20))
			}
			if !strings.Contains(text, "SURVIVED:") {
				t.Fatalf("the %s scenario did not reach its post-panic assertions:\n%s", mode, excerpt(text, 20))
			}
			if strings.Contains(text, "HANG:") {
				t.Fatalf("the %s goroutine's panic left the client hanging:\n%s", mode, excerpt(text, 20))
			}
			// The wire error a client reads must be a safe message: no stack, no
			// goroutine dump, no internal file paths.
			for _, line := range strings.Split(text, "\n") {
				if !strings.HasPrefix(line, "WIRE_ERROR:") {
					continue
				}
				for _, bad := range []string{"goroutine ", "panic:", "runtime/debug", ".go:", "\\n"} {
					if strings.Contains(line, bad) {
						t.Fatalf("the %s scenario leaked %q into the wire error: %s", mode, bad, line)
					}
				}
			}
		})
	}
}

// excerpt keeps the head and tail of a captured child output.
func excerpt(s string, lines int) string {
	parts := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(parts) <= lines {
		return s
	}
	return strings.Join(parts[:lines], "\n") + "\n..."
}

// TestLifecyclePanicChildHelper is the child process of TestGoroutinePanicIsolation.
// It does nothing unless HOSTMANAGER_PANIC_HELPER is set.
func TestLifecyclePanicChildHelper(t *testing.T) {
	mode := os.Getenv("HOSTMANAGER_PANIC_HELPER")
	if mode == "" {
		return
	}
	f := newFixture(t, func(c *Config) {
		c.SessionCloseGrace = 100 * time.Millisecond
		if mode == "state" {
			// A real clock so the debounce timer fires on the runtime's own
			// goroutine: that is the "hub goroutine" this scenario is about (the
			// fake clock would run the callback inline on the test goroutine, which
			// the testing framework recovers for us and which therefore proves
			// nothing).
			c.Clock = systemClock{}
			c.StateDebounce = 5 * time.Millisecond
			c.OnStateChanged = func(string, uint64, bool) { panic("scripted state.changed hook panic") }
		}
	})
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()

	switch mode {
	case "finalizer":
		host.setOnClose(func() { panic("scripted host.Close panic") })
		// The close RPC must come back — with a safe error, not a hang and not a
		// fabricated success.
		type outcome struct {
			res any
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			res, err := f.call(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})
			done <- outcome{res, err}
		}()
		select {
		case out := <-done:
			code := 0
			msg := ""
			switch e := out.err.(type) {
			case nil:
				res, _ := out.res.(hostapi.WireCloseResult)
				msg = fmt.Sprintf("close returned ok=%v resumeHint=%q", res.OK, res.ResumeHint)
			case *hostapi.WireError:
				code = e.Code
				msg = e.Message
			default:
				code = -1
				msg = out.err.Error()
			}
			fmt.Printf("SURVIVED: finalizer close err code=%d\n", code)
			fmt.Printf("WIRE_ERROR: %s\n", strings.ReplaceAll(msg, "\n", "\\n"))
		case <-time.After(10 * time.Second):
			fmt.Print("HANG: session.close did not return after a recovered panic\n")
		}
	case "state":
		// Bump the snapshot rev and let the real debounce timer fire the coalescing
		// flush on its own goroutine (the hook installed above panics there).
		hub := liveSession(t, f, id).hub
		for i := 0; i < 5; i++ {
			host.publish(uint64(10 + i))
			hub.markDirty()
			time.Sleep(15 * time.Millisecond)
		}
		// The manager must still serve RPCs after the recovered panic.
		if _, err := f.call(lease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: id}); err != nil {
			t.Fatalf("session.state after a recovered state-loop panic: %v", err)
		}
		fmt.Printf("SURVIVED: state loop\n")
	}
}

// TestDiagAttributionAcrossConcurrentSessions is TC-LIFE-008: diagnostics never
// cross sessions and never pollute stdout. A concurrent multi-session workload
// emits nothing at all (so nothing can leak between sessions or into a machine
// mode's output); the manager's own diagnostic — an unusable session store — is
// host/global scoped and still lands on the injected Diagf.
func TestDiagAttributionAcrossConcurrentSessions(t *testing.T) {
	var (
		mu    sync.Mutex
		lines []string
	)
	record := func(format string, args ...any) {
		mu.Lock()
		lines = append(lines, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	taken := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}

	f := newFixture(t, func(c *Config) { c.Diagf = record })
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	host.setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}, nil)

	// A busy session: prompts, events, a resume, a state read, a close. None of it
	// may produce a diagnostic line, let alone one that names another session.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			_, _ = f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
				SessionID: id, Text: fmt.Sprintf("p%d", g), ClientPromptID: fmt.Sprintf("p-%d", g),
			})
			_, _ = f.call(lease, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
				SessionID: id, Mode: hostapi.ResumeModeOwner,
				IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
			})
			_, _ = f.call(lease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: id})
		}(g)
	}
	wg.Wait()
	for i := 0; i < 5; i++ {
		host.emit(agenthost.Notice{Rev: uint64(i + 1), Text: "n"})
	}
	waitFor(t, func() bool { return sessionSeq(f, id) >= 5 })
	f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})

	if got := taken(); len(got) != 0 {
		t.Fatalf("a normal multi-session workload emitted diagnostics: %v", got)
	}

	// The manager's one diagnostic path: an unusable store directory is reported
	// once, host-scoped, and never carries a session id.
	file := writeTempFile(t, "not-a-directory")
	record2 := func(format string, args ...any) {
		mu.Lock()
		lines = append(lines, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	m2, err := New(Config{SessionsDir: file, Trust: testTrust(t), Diagf: record2})
	if err != nil {
		t.Fatalf("New with a broken store dir: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		m2.Shutdown(ctx, hostapi.ShutdownReasonShutdown)
	})
	got := taken()
	if len(got) != 1 {
		t.Fatalf("broken-store diagnostics = %v, want exactly one host-scoped line", got)
	}
	if !strings.HasPrefix(got[0], "hostmanager:") {
		t.Fatalf("diagnostic %q is not host/global scoped (want a hostmanager: prefix)", got[0])
	}

	// Diagnostics never reach stdout, even with PIGO_DEBUG=1: a machine mode's
	// output stays parseable.
	t.Setenv("PIGO_DEBUG", "1")
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	f2 := newFixture(t, func(c *Config) { c.Diagf = record2 })
	lease2 := f2.localLease()
	created2 := f2.create(lease2)
	f2.factory.last().setSubmit(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}, nil)
	_, _ = f2.call(lease2, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created2.Session.ID, Text: "hi", ClientPromptID: "p1",
	})
	f2.mustCall(lease2, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: created2.Session.ID})
	os.Stdout = old
	_ = w.Close()
	out := readAll(t, r)
	if len(out) != 0 {
		t.Fatalf("the manager wrote %q to stdout, want it silent (machine mode)", out)
	}
}

// readAll drains a pipe.
func readAll(t *testing.T, r *os.File) string {
	t.Helper()
	defer r.Close()
	buf := make([]byte, 4096)
	var sb strings.Builder
	for {
		n, err := r.Read(buf)
		if n > 0 {
			sb.Write(buf[:n])
		}
		if err != nil {
			return sb.String()
		}
	}
}

// writeTempFile writes a small file and returns its path, used as a path that
// cannot serve as a directory.
func writeTempFile(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := dir + string(os.PathSeparator) + "regular-file"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// TestIDReservationUnderConcurrentCreateCloseResume is TC-LIFE-011: creates,
// closes and resumes racing on a frozen clock never collide on an id, a
// persisted session is loaded exactly once no matter how many clients resume it
// at that instant, and a factory failure leaves no reservation behind.
func TestIDReservationUnderConcurrentCreateCloseResume(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	persistedID := writePersistedSession(t, f, "race-persisted-1", "m", "stored prompt")

	const creates = 12
	const resumers = 8
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		ids       []string
		createdBy []string
		epochs    = map[string]bool{}
		roles     = map[string]int{}
		badErrors []string
	)
	for i := 0; i < creates; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := f.call(lease, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{})
			if err != nil {
				mu.Lock()
				badErrors = append(badErrors, fmt.Sprintf("create: %v", err))
				mu.Unlock()
				return
			}
			cr := res.(hostapi.WireCreateResult)
			mu.Lock()
			ids = append(ids, cr.Session.ID)
			createdBy = append(createdBy, cr.Session.ID)
			seq := len(ids)
			mu.Unlock()
			// Close half of them immediately, racing the other creates.
			if seq%2 == 0 {
				_, _ = f.call(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: cr.Session.ID})
			}
		}()
	}
	for i := 0; i < resumers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Each resumer has its own lease: the persisted session is loaded once
			// and the rest become observers (or see ERR_BUSY while it loads).
			l := f.hello(f.m.NewHTTPPrincipal(fmt.Sprintf("conn-race-%d", i), hostapi.RoleOwner))
			res, err := f.call(l, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
				SessionID: persistedID, Mode: hostapi.ResumeModeAuto,
				IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				// Losing the race is a defined outcome: ERR_BUSY while the session
				// is still loading, ERR_FORBIDDEN once another client owns it in auto
				// mode. Anything else is a real error.
				switch code := errorCode(err); code {
				case hostapi.ErrCodeBusy, hostapi.ErrCodeForbidden, hostapi.ErrCodeDeadline:
				default:
					badErrors = append(badErrors, fmt.Sprintf("resume: %v", err))
				}
				return
			}
			rr := res.(hostapi.WireResumeResult)
			epochs[rr.Epoch] = true
			roles[rr.Role]++
		}(i)
	}
	wg.Wait()

	if len(badErrors) != 0 {
		t.Fatalf("unexpected errors while racing: %v", badErrors)
	}
	// No two sessions share an id, and no created id stole the persisted id.
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			t.Fatalf("id %s was allocated twice", id)
		}
		seen[id] = true
		if id == persistedID {
			t.Fatalf("a new session reused the persisted id %s", persistedID)
		}
	}
	if len(seen) != creates {
		t.Fatalf("created %d distinct ids, want %d", len(seen), creates)
	}
	// The persisted session was assembled exactly once: one host, one epoch, one
	// owner (the other resumes observed the same instance).
	hostsForPersisted := 0
	f.factory.mu.Lock()
	for _, cfg := range f.factory.cfgs {
		if cfg.SessionID == persistedID {
			hostsForPersisted++
		}
	}
	f.factory.mu.Unlock()
	if hostsForPersisted != 1 {
		t.Fatalf("the persisted session was assembled %d times, want exactly 1", hostsForPersisted)
	}
	if len(epochs) != 1 {
		t.Fatalf("resumes saw %d epochs for one session, want 1: %v", len(epochs), epochs)
	}
	// Somebody owns it and nobody became an observer in auto mode. (That exactly
	// one client reports owner under contention is pinned deterministically by
	// TestResumeOwnershipClaimIsAtomic.)
	if roles[hostapi.RoleOwner] < 1 || roles[hostapi.RoleObserver] != 0 {
		t.Fatalf("resume roles = %v, want at least one owner and no observers in auto mode", roles)
	}

	// Clean up: close everything still live, then the registry and the
	// reservation table are empty and a fresh create still works.
	for _, id := range createdBy {
		if f.m.session(id) == nil {
			continue
		}
		_, _ = f.call(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})
	}
	waitFor(t, func() bool { return len(f.m.SessionIDs()) == 1 && f.m.SessionIDs()[0] == persistedID })
	f.m.mu.Lock()
	reserved := len(f.m.reserved)
	f.m.mu.Unlock()
	if reserved != 0 {
		t.Fatalf("reservation table holds %d entries after every create finished, want 0", reserved)
	}

	// A factory failure rolls the reservation back: nothing is leaked in the
	// registry, the reservation table, or the id sequence.
	f2 := newFixture(t)
	lease2 := f2.localLease()
	var attempts int
	f2.factory.setNext(func(cfg SessionConfig) (*fakeHost, error) {
		attempts++
		if attempts == 1 {
			return nil, errors.New("assembly failed")
		}
		return newFakeHost(cfg.Cwd), nil
	})
	if _, err := f2.call(lease2, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{}); err == nil {
		t.Fatal("create with a failing factory returned no error")
	}
	f2.m.mu.Lock()
	reserved2 := len(f2.m.reserved)
	f2.m.mu.Unlock()
	if reserved2 != 0 {
		t.Fatalf("a failed create left %d reservation(s) behind", reserved2)
	}
	if len(f2.m.SessionIDs()) != 0 {
		t.Fatalf("a failed create registered a session: %v", f2.m.SessionIDs())
	}
	ok2 := f2.create(lease2)
	if ok2.Session.ID == "" {
		t.Fatal("the create after a failed create got no id")
	}
}

// TestResumeOwnershipClaimIsAtomic is TC-LIFE-011's single-owner half (§6.1):
// loading a persisted session and naming its owner is one step. While the first
// client's resume is still inside the load — its host call in flight — no second
// client may become the owner of that session; otherwise two clients both
// believe they own it and the last writer silently steals it.
func TestResumeOwnershipClaimIsAtomic(t *testing.T) {
	f := newFixture(t)
	first := f.localLease()
	second := f.localLease()
	if first == second {
		t.Fatal("the fixture handed out the same lease twice")
	}
	persistedID := writePersistedSession(t, f, "claim-race-1", "m", "stored prompt")

	// Park the *first* resume inside its owner claim: the SetDenySideEffects host
	// call does not return until the test releases it. That is an ordinary slow
	// host call, and a fresh claim applies the deny policy without clearing grants
	// (the host was assembled for this lease, so its Approve seed must survive).
	var once sync.Once
	entered := make(chan struct{})
	release := make(chan struct{})
	f.factory.setNext(func(cfg SessionConfig) (*fakeHost, error) {
		h := newFakeHost(cfg.Cwd)
		h.setOnDeny(func(bool) {
			firstCall := false
			once.Do(func() { firstCall = true })
			if firstCall {
				close(entered)
				<-release
			}
		})
		return h, nil
	})

	type res struct {
		role string
		code int
	}
	firstDone := make(chan res, 1)
	go func() {
		raw, err := rawCall(f.m, first, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
			SessionID: persistedID, Mode: hostapi.ResumeModeAuto,
			IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
		})
		if err != nil {
			firstDone <- res{code: errorCode(err)}
			return
		}
		firstDone <- res{role: raw.(hostapi.WireResumeResult).Role}
	}()
	select {
	case <-entered:
	case <-time.After(frameTimeout):
		t.Fatal("the first resume never reached the host's policy switch")
	}

	// Second client, while the first is still loading. Its ownership decision is
	// taken before it blocks on the session's policy mutex (which the parked first
	// resume holds), so running it now — and only then releasing the first — is
	// what makes the window observable without any timing luck.
	secondDone := make(chan res, 1)
	go func() {
		raw, err := rawCall(f.m, second, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
			SessionID: persistedID, Mode: hostapi.ResumeModeAuto,
			IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
		})
		if err != nil {
			secondDone <- res{code: errorCode(err)}
			return
		}
		secondDone <- res{role: raw.(hostapi.WireResumeResult).Role}
	}()
	// Let the second resume reach its decision (it cannot get past the policy
	// mutex, so waiting longer changes nothing), then let the first finish.
	time.Sleep(200 * time.Millisecond)
	close(release)
	var gotFirst, gotSecond res
	for _, ch := range []chan res{firstDone, secondDone} {
		select {
		case r := <-ch:
			if ch == firstDone {
				gotFirst = r
			} else {
				gotSecond = r
			}
		case <-time.After(frameTimeout):
			t.Fatal("a resume never returned after the parked host call completed")
		}
	}

	secondRole := gotSecond.role
	if secondRole == "" {
		if gotSecond.code != hostapi.ErrCodeForbidden && gotSecond.code != hostapi.ErrCodeBusy {
			t.Fatalf("second resume failed with an unexpected error code %d", gotSecond.code)
		}
	}
	if secondRole == hostapi.RoleOwner {
		t.Fatalf("two clients both became owner of session %s: the first resume reported %q and the concurrent "+
			"second resume reported %q — the ownership claim is a read-then-write across an unlocked window "+
			"(session registered ownerless, then becomeOwner), so the last writer steals the session",
			persistedID, gotFirst.role, secondRole)
	}
	owners := 0
	for _, r := range []string{gotFirst.role, secondRole} {
		if r == hostapi.RoleOwner {
			owners++
		}
	}
	if owners != 1 {
		t.Fatalf("resume owners = %d (first %q, second %q), want exactly 1", owners, gotFirst.role, secondRole)
	}
	// The surviving owner is the one the session registry reports.
	s := f.m.session(persistedID)
	if s == nil {
		t.Fatal("the loaded session is not registered")
	}
	if got := s.OwnerLease(); got != first && got != second {
		t.Fatalf("session owner = %q, want one of the two clients", got)
	}
}

// rawCall is Call without the testing.T wrapper: safe to use from a goroutine.
func rawCall(m *Manager, leaseID, method string, params any) (any, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	return m.Call(context.Background(), leaseID, method, raw)
}

// errorCode extracts a wire code without a testing.T (for goroutine results).
func errorCode(err error) int {
	var we *hostapi.WireError
	if errors.As(err, &we) {
		return we.Code
	}
	return 0
}
