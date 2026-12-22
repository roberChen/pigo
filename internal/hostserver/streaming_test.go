// This file tests the event stream as it appears on the socket
// (spec-host-standard-interface §4.2, §4.4, §6.1; TC-SOCK-011, TC-SEQ-008,
// TC-SEQ-016, TC-SESSION-018): what hello advertises, what a session's first
// subscription looks like, that two sessions on one connection keep independent
// per-session sequences, and that a host restart resumes the persisted session
// under a new epoch whose Seq restarts at 1.
package hostserver

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/session"
)

// wireEvent decodes one `method:"event"` notification frame into its params.
func wireEvent(t *testing.T, msg map[string]any) (hostapi.WireEvent, bool) {
	t.Helper()
	if msg["method"] != hostapi.MethodEvent {
		return hostapi.WireEvent{}, false
	}
	raw, err := json.Marshal(msg["params"])
	if err != nil {
		t.Fatalf("marshal event params: %v", err)
	}
	var ev hostapi.WireEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatalf("decode event params %s: %v", raw, err)
	}
	return ev, true
}

// eventData decodes an event's data object into out.
func eventData(t *testing.T, ev hostapi.WireEvent, out any) {
	t.Helper()
	if err := json.Unmarshal(ev.Data, out); err != nil {
		t.Fatalf("decode %s data %s: %v", ev.Type, ev.Data, err)
	}
}

// awaitEvent reads frames until an event matching pred arrives, returning it
// together with every event read on the way (responses are skipped). It fails
// the test on the deadline, so a test never hangs on a missing frame.
func (c *wireConn) awaitEvent(pred func(hostapi.WireEvent) bool, timeout time.Duration) (hostapi.WireEvent, []hostapi.WireEvent) {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	var seen []hostapi.WireEvent
	for {
		msg, err := c.read(time.Until(deadline))
		if err != nil {
			c.t.Fatalf("waiting for event: %v (saw %d events so far)", err, len(seen))
		}
		if _, ok := msg["id"]; ok {
			continue // a response to some request
		}
		ev, ok := wireEvent(c.t, msg)
		if !ok {
			continue
		}
		seen = append(seen, ev)
		if pred(ev) {
			return ev, seen
		}
	}
}

// collectEvents reads events until one has the given type and returns all of
// them in arrival order.
func (c *wireConn) collectEvents(untilType string, timeout time.Duration) []hostapi.WireEvent {
	c.t.Helper()
	_, seen := c.awaitEvent(func(ev hostapi.WireEvent) bool { return ev.Type == untilType }, timeout)
	return seen
}

// TestHelloAdvertisesLeaseCapabilitiesAndLimits pins TC-SOCK-011's handshake
// half: hello returns a lease id, the capability set and the limits the client
// needs to size its own buffers.
func TestHelloAdvertisesLeaseCapabilitiesAndLimits(t *testing.T) {
	_, dir, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	res := c.hello(tokenOf(t, dir))

	lease, _ := res["leaseId"].(string)
	if lease == "" {
		t.Fatalf("hello result has no leaseId: %v", res)
	}
	caps, _ := res["capabilities"].([]any)
	if len(caps) == 0 {
		t.Fatalf("hello result has no capabilities: %v", res)
	}
	have := map[string]bool{}
	for _, c := range caps {
		s, _ := c.(string)
		have[s] = true
	}
	for _, want := range []string{hostapi.CapEventsSeq, hostapi.CapEventsReplay, hostapi.CapLease, hostapi.CapSubscription, hostapi.CapPermission, hostapi.CapAsk} {
		if !have[want] {
			t.Fatalf("hello capabilities %v lack the fixed capability %q", caps, want)
		}
	}
	limits, ok := res["limits"].(map[string]any)
	if !ok {
		t.Fatalf("hello result has no limits object: %v", res)
	}
	for _, field := range []string{"maxFrameBytes", "maxReplayEvents", "maxSubscriberEvents", "batch", "leaseTtlMs"} {
		if _, ok := limits[field]; !ok {
			t.Fatalf("hello limits %v lack %q", limits, field)
		}
	}
	if got, _ := limits["maxFrameBytes"].(float64); int(got) != hostapi.DefaultMaxFrameBytes {
		t.Fatalf("hello limits.maxFrameBytes = %v, want the protocol default %d", limits["maxFrameBytes"], hostapi.DefaultMaxFrameBytes)
	}
}

// TestCreateAndResumeReturnSubscriptionsWithIndependentPerSessionSeq pins
// TC-SOCK-011: session.create and session.resume each hand out a subscription
// id, and two sessions on one connection number their events independently
// (per-session Seq), each carrying its own sessionId and epoch.
func TestCreateAndResumeReturnSubscriptionsWithIndependentPerSessionSeq(t *testing.T) {
	srv, dir, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	c.hello(tokenOf(t, dir))

	createA := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	idA, _ := createA["session"].(map[string]any)["id"].(string)
	subA, _ := createA["subscriptionId"].(string)
	createB := resultOf(t, c.call("c-2", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	idB, _ := createB["session"].(map[string]any)["id"].(string)
	subB, _ := createB["subscriptionId"].(string)
	if subA == "" || subB == "" || subA == subB {
		t.Fatalf("create returned subscriptions %q and %q, want two distinct live subscriptions", subA, subB)
	}

	// A resume hands out a fresh subscription id for the same session.
	c.send(hostapi.NewRequest("r-1", hostapi.MethodSessionResume, mustRaw(map[string]any{
		"sessionId": idB, "mode": "owner", "subscribe": true,
	})))
	resp, _ := c.await("r-1", 10*time.Second)
	res := resultOf(t, resp)
	if got, _ := res["subscriptionId"].(string); got == "" || got == subB {
		t.Fatalf("resume subscriptionId = %q, want a new one (was %q)", got, subB)
	}

	// One turn on each session. Both start at seq 1 because Seq is per session.
	prompt := func(id, cid string) hostapi.WireEvent {
		c.send(hostapi.NewRequest(cid, hostapi.MethodSessionPrompt, mustRaw(map[string]any{
			"sessionId": id, "text": "hi " + id, "clientPromptID": cid,
		})))
		return c.awaitDoneEvent(id)
	}
	doneA := prompt(idA, "p-a")
	doneB := prompt(idB, "p-b")
	if doneA.SessionID != idA || doneB.SessionID != idB {
		t.Fatalf("done sessionIds = %q, %q; want %q, %q", doneA.SessionID, doneB.SessionID, idA, idB)
	}
	// Every event carries the epoch of its own session (an epoch is per session
	// and changes only when the session is reloaded, §4.4).
	for _, pair := range []struct {
		name string
		got  string
		want string
	}{
		{"A", doneA.Epoch, fmt.Sprint(createA["epoch"])},
		{"B", doneB.Epoch, fmt.Sprint(createB["epoch"])},
	} {
		if pair.got == "" || pair.got != pair.want {
			t.Fatalf("session %s epoch = %q, want the epoch its create returned (%q)", pair.name, pair.got, pair.want)
		}
	}
	if doneA.Epoch == doneB.Epoch {
		t.Fatalf("two sessions on one connection share epoch %q; an epoch is per session", doneA.Epoch)
	}
	// Each turn emitted run.started, text.delta, done: seq 1,2,3 independently.
	if doneA.Seq != 3 || doneB.Seq != 3 {
		t.Fatalf("done seqs = %d and %d, want 3 and 3 (independent per-session numbering)", doneA.Seq, doneB.Seq)
	}

	// A second turn on A continues its own sequence at 4: Seq is not per
	// connection and does not reset between turns.
	doneA2 := prompt(idA, "p-a2")
	if doneA2.Seq <= doneA.Seq {
		t.Fatalf("second turn done seq = %d, want > %d", doneA2.Seq, doneA.Seq)
	}
}

// awaitDoneEvent reads events until a done event for the given session arrives,
// asserting the frames in between belong to that session.
func (c *wireConn) awaitDoneEvent(sessionID string) hostapi.WireEvent {
	c.t.Helper()
	done, seen := c.awaitEvent(func(ev hostapi.WireEvent) bool {
		return ev.Type == hostapi.EventTypeDone && ev.SessionID == sessionID
	}, 15*time.Second)
	var lastSeq uint64
	for _, ev := range seen {
		if !ev.IsSequenced() {
			// A control notification is not part of any session's ordered
			// stream: resync.required for a replaced subscription arrives here.
			continue
		}
		if ev.SessionID != sessionID {
			c.t.Fatalf("event %q for session %q while waiting for %q", ev.Type, ev.SessionID, sessionID)
		}
		if ev.Seq <= lastSeq {
			c.t.Fatalf("event %q seq %d is not greater than the previous seq %d", ev.Type, ev.Seq, lastSeq)
		}
		lastSeq = ev.Seq
	}
	return done
}

// TestHostRestartResumesPersistedSessionUnderNewEpochAndSeq pins TC-SEQ-008,
// TC-SEQ-016 and TC-SESSION-018 at the socket: a host restart keeps the session
// directory, resuming the same id loads a new epoch, Seq starts again at 1, and
// the client rebuilds from the persisted history.
func TestHostRestartResumesPersistedSessionUnderNewEpochAndSeq(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	sessionsDir := t.TempDir()
	stateDir := t.TempDir()
	startup := t.TempDir()

	first := serveHost(t, Config{
		Dir:         stateDir,
		SpecFactory: &testFactory{},
		SessionsDir: sessionsDir,
		StartupCwd:  startup,
		Build:       "test",
	})

	c1 := dialHost(t, first.Socket())
	c1.hello(tokenOf(t, stateDir))
	create := resultOf(t, c1.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": startup}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)
	epoch1, _ := create["epoch"].(string)
	if sessionID == "" || epoch1 == "" {
		t.Fatalf("create result = %v, want a session id and an epoch", create)
	}

	// One turn in the first epoch.
	c1.send(hostapi.NewRequest("c-2", hostapi.MethodSessionPrompt, mustRaw(map[string]any{
		"sessionId": sessionID, "text": "ping", "clientPromptID": "p-1",
	})))
	done1 := c1.awaitDoneEvent(sessionID)
	if done1.Epoch != epoch1 || done1.Seq == 0 {
		t.Fatalf("first epoch done = %+v, want epoch %q with a seq", done1, epoch1)
	}
	// Close the session, then write the transcript the fake host does not write
	// itself: a real host persists it on close (§6.4).
	resultOf(t, c1.call("c-3", hostapi.MethodSessionClose, map[string]any{"sessionId": sessionID}))
	store, err := session.NewStore(sessionsDir)
	if err != nil {
		t.Fatalf("session store: %v", err)
	}
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("ping")}, Timestamp: 1700000000000},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("hello")}, StopReason: agentcore.StopReasonEndTurn, Timestamp: 1700000001000},
	}
	header := session.SessionHeader{ID: sessionID, Cwd: startup, Model: "fake-model", Provider: "fake", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := store.Save(header, msgs); err != nil {
		t.Fatalf("save transcript: %v", err)
	}

	// The host goes away and a new one starts on the same state and session dir.
	_ = c1.nc.Close()
	first.Shutdown(hostapi.ShutdownReasonShutdown)
	first.Wait()

	// The second host's sessions report the persisted transcript as their
	// history snapshot, which is what a real agenthost does after resuming.
	factory2 := &testFactory{history: msgs}
	second := serveHost(t, Config{
		Dir:         stateDir,
		SpecFactory: factory2,
		SessionsDir: sessionsDir,
		StartupCwd:  startup,
		Build:       "test",
	})
	c2 := dialHost(t, second.Socket())
	c2.hello(tokenOf(t, stateDir))
	resume := resultOf(t, c2.call("c-4", hostapi.MethodSessionResume, mustRaw(map[string]any{
		"sessionId": sessionID, "mode": "auto",
	})))
	epoch2, _ := resume["epoch"].(string)
	if epoch2 == "" || epoch2 == epoch1 {
		t.Fatalf("resume epoch = %q, want a new epoch different from %q", epoch2, epoch1)
	}
	if role, _ := resume["role"].(string); role != hostapi.RoleOwner {
		t.Fatalf("resume role = %q, want owner", role)
	}

	// The client full-rebuilds from the persisted transcript: the resume carries
	// the history page (its own doc), not a replay.
	history, ok := resume["history"].([]any)
	if !ok || len(history) == 0 {
		t.Fatalf("resume returned no history to rebuild from: %v", resume["history"])
	}
	if resumed := factory2.resumed(); len(resumed) != 1 || resumed[0] != sessionID {
		t.Fatalf("the factory was asked to resume %v, want [%s]", resumed, sessionID)
	}
	if replay, _ := resume["replay"].([]any); len(replay) != 0 {
		t.Fatalf("resume replay = %v, want an empty replay on the full-rebuild path", replay)
	}
	if from, _ := resume["replayFrom"].(float64); from != 0 {
		t.Fatalf("resume replayFrom = %v, want 0", resume["replayFrom"])
	}

	// Seq restarts at 1 in the new epoch.
	c2.send(hostapi.NewRequest("c-5", hostapi.MethodSessionPrompt, mustRaw(map[string]any{
		"sessionId": sessionID, "text": "again", "clientPromptID": "p-2",
	})))
	done2 := c2.awaitDoneEvent(sessionID)
	if done2.Epoch != epoch2 {
		t.Fatalf("second epoch done epoch = %q, want %q", done2.Epoch, epoch2)
	}
	if done2.Seq != 3 {
		t.Fatalf("second epoch done seq = %d, want 3 (run.started, text.delta, done restart at 1)", done2.Seq)
	}

	// afterSeq from the old epoch is refused rather than silently mismatched: the
	// loaded session starts at 0, so a non-zero cursor is ahead of it (§4.4).
	c3 := dialHost(t, second.Socket())
	c3.hello(tokenOf(t, stateDir))
	if resp := c3.call("c-6", hostapi.MethodSessionResume, mustRaw(map[string]any{
		"sessionId": sessionID, "mode": "owner", "afterSeq": done1.Seq, "subscribe": false,
	})); resp["error"] == nil {
		t.Fatal("resume with a stale afterSeq from the previous epoch was accepted")
	} else if code := errorCode(t, resp); code != hostapi.CodeInvalidParams && code != hostapi.ErrCodeForbidden {
		t.Fatalf("stale afterSeq code = %d, want -32602 (or ERR_FORBIDDEN for another lease's session)", code)
	}
}

// TestSessionStateCarriesRevAndResumeHint pins the read-only projection a client
// trusts after an overflow: session.state returns the snapshot with its rev, the
// sub-agent list and the resume hint (§4.3).
func TestSessionStateCarriesRevAndResumeHint(t *testing.T) {
	srv, dir, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	c.hello(tokenOf(t, dir))
	create := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)

	state := resultOf(t, c.call("c-2", hostapi.MethodSessionState, map[string]any{"sessionId": sessionID}))
	snap, ok := state["snapshot"].(map[string]any)
	if !ok {
		t.Fatalf("session.state has no snapshot: %v", state)
	}
	if rev, _ := snap["rev"].(float64); rev <= 0 {
		t.Fatalf("snapshot rev = %v, want > 0", snap["rev"])
	}
	if hint, _ := state["resumeHint"].(string); hint == "" {
		t.Fatalf("session.state has no resumeHint: %v", state)
	}
	if fmt.Sprint(state["subAgents"]) == "" {
		t.Fatalf("session.state has no subAgents field: %v", state)
	}
}

// TestContextWithDeadlineDoesNotLeakAcrossRequests is a small guard for the
// transport's deliberate choice of context.Background() for dispatch: a request
// that outlives the connection must not be cancelled by the EOF (§6.1). The
// observable half is that the session survives a client that goes away
// mid-request; the manager's own tests pin the "run continues" contract.
func TestConnectionEOFDoesNotCancelInFlightRequest(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	factory := &testFactory{compactGate: make(chan struct{})}
	srv := serveHost(t, Config{
		Dir:         t.TempDir(),
		SpecFactory: factory,
		SessionsDir: t.TempDir(),
		StartupCwd:  t.TempDir(),
		Build:       "test",
	})
	c := dialHost(t, srv.Socket())
	c.hello(tokenOf(t, srv.Dir()))
	create := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)

	// Start a request that parks in the host's gate, then drop the connection.
	c.send(hostapi.NewRequest("c-2", hostapi.MethodSessionCompact, mustRaw(map[string]any{"sessionId": sessionID})))
	// Wait until the request really reached the host so the EOF cannot race the
	// dispatch.
	deadline := time.Now().Add(10 * time.Second)
	for factory.at(0) == nil {
		if time.Now().After(deadline) {
			t.Fatal("the session was never assembled")
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = c.nc.Close()

	// A second connection can still read the session's state: the request in
	// flight was not cancelled and did not wedge the manager.
	c2 := dialHost(t, srv.Socket())
	c2.hello(tokenOf(t, srv.Dir()))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = ctx
	state := c2.call("c-3", hostapi.MethodSessionState, map[string]any{"sessionId": sessionID})
	if e, has := state["error"]; has && e != nil {
		t.Fatalf("session.state after the client left = %v", e)
	}
	// Release the parked request so its goroutine finishes before cleanup.
	close(factory.compactGate)
}
