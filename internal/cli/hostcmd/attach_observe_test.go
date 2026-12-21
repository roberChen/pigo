// This file tests `pigo attach`'s read-only observation and adoption of a turn
// it does not own (spec-host-standard-interface §4.3 session.resume, §6.1): a
// session that is ownerless and running can only be observed, its remaining
// output is rendered, and once the turn's done arrives the client takes
// ownership so the user's next prompt works.
//
// The real-host case (attach_observe_real) is the one that matters: it is
// production's own run loop, persistence and owner/observer matrix that decide
// the role, not a script.
package hostcmd

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
)

// TestAttachObservesThenAdoptsAForeignTurn drives the observation through the
// scripted host: another client starts a turn, its connection goes away while
// the turn runs (the session is ownerless and busy), attach resumes as an
// observer, renders the turn as it finishes, adopts the session and then runs a
// prompt of its own.
func TestAttachObservesThenAdoptsAForeignTurn(t *testing.T) {
	finish := make(chan struct{})
	factory := &fakeFactory{
		script: func(h *fakeHost, ctx context.Context, req agenthost.SubmitRequest) {
			h.emit(agenthost.RunStarted{RunID: "run-1", Prompt: promptText(req)})
			if promptText(req) == "from another client" {
				select {
				case <-finish:
				case <-ctx.Done():
					return
				}
				h.emit(agenthost.TextDelta{RunID: "run-1", Delta: "observed reply"})
				h.setRunning(false)
				h.emit(agenthost.Done{RunID: "run-1"})
				return
			}
			h.emitReply("run-1", "reply:"+promptText(req))
		},
	}
	f := startTestHost(t, factory)

	owner := connectFixture(t, f.Dir, "original-owner")
	created, err := owner.CreateSession(context.Background(), hostclient.CreateOptions{Cwd: f.Cfg.StartupCwd})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	sessionID := created.Session.ID
	if _, err := owner.SubmitPrompt(context.Background(), sessionID, "from another client"); err != nil {
		t.Fatalf("submit: %v", err)
	}
	waitForHostSubmits(t, factory.latest(), 1)
	// The owner's connection dies mid-turn: the session is ownerless and still
	// running, which is the only state that can be observed (an owned session
	// refuses a second resume).
	_ = owner.Close()
	observer := connectFixture(t, f.Dir, "visibility")
	waitUntil(t, 10*time.Second, func() bool { return listedBy(t, observer, sessionID) },
		"the session never became ownerless after its owner disconnected")

	out, errOut := &syncBuffer{}, &syncBuffer{}
	a := newAttacher(connectFixture(t, f.Dir, "attach-direct"), out, errOut)
	pr, pw := io.Pipe()
	done, exited := runDirect(t, a, AttachOptions{SessionID: sessionID}, pr, pw, out, errOut)
	waitForOutput(t, out, "resumed "+sessionID)
	if !a.busy() {
		t.Fatal("the attacher is not observing a running turn")
	}

	// The foreign turn finishes: its output renders, and the done event makes the
	// loop adopt the session.
	close(finish)
	waitForOutput(t, out, "observed reply")
	waitUntil(t, 10*time.Second, func() bool { return !a.busy() },
		"the attacher never finished observing the foreign turn")

	if _, err := io.WriteString(pw, "my prompt\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	waitForOutputOf(t, out, "reply:my prompt", 15*time.Second)
	if _, err := io.WriteString(pw, "/exit\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	select {
	case code := <-done:
		<-exited
		if code != 0 {
			t.Fatalf("exit = %d, want 0 (%s)", code, errOut.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("attacher did not exit; output=%q", out.String())
	}
	if strings.Contains(errOut.String(), "could not adopt") {
		t.Fatalf("adoption failed: %q", errOut.String())
	}
	// The adopted session is the attach's now: hidden from other connections.
	if listedBy(t, observer, sessionID) {
		t.Fatalf("the adopted session %s is still ownerless", sessionID)
	}
}

// TestAttachObservesAndAdoptsARealTurn is the same contract on a real agenthost:
// a real turn is left running when its client drops, attach watches it to
// completion, adopts it and drives the next prompt itself.
func TestAttachObservesAndAdoptsARealTurn(t *testing.T) {
	llm := newLoopLLM(t)
	llm.setReply("observed answer")
	entered, release := llm.gateNext()
	f := startRealHost(t, llm)

	owner := connectFixture(t, f.Dir, "original-owner")
	created, err := owner.CreateSession(context.Background(), hostclient.CreateOptions{Cwd: f.Cfg.StartupCwd})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	sessionID := created.Session.ID
	if _, err := owner.SubmitPrompt(context.Background(), sessionID, "someone else's turn"); err != nil {
		t.Fatalf("submit: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(15 * time.Second):
		t.Fatal("the turn never reached the model")
	}
	// The owner's connection drops. The turn keeps running and the session goes
	// ownerless (§6.1), which is what makes it observable.
	_ = owner.Close()
	observer := connectFixture(t, f.Dir, "visibility")
	waitUntil(t, 10*time.Second, func() bool { return listedBy(t, observer, sessionID) },
		"the session never became ownerless after its owner disconnected")

	out, errOut := &syncBuffer{}, &syncBuffer{}
	ac := connectFixture(t, f.Dir, "attach-direct")
	a := newAttacher(ac, out, errOut)
	pr, pw := io.Pipe()
	done, exited := runDirect(t, a, AttachOptions{SessionID: sessionID}, pr, pw, out, errOut)
	waitForOutput(t, out, "resumed "+sessionID)

	// Let the foreign turn finish: attach renders it and adopts the session.
	release()
	waitForOutputOf(t, out, "observed answer", 20*time.Second)
	waitUntil(t, 15*time.Second, func() bool { return !a.busy() },
		"the attacher never finished observing the real turn")

	llm.setReply("my own answer")
	if _, err := io.WriteString(pw, "my own prompt\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	waitForOutputOf(t, out, "my own answer", 20*time.Second)
	if _, err := io.WriteString(pw, "/exit\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	select {
	case code := <-done:
		<-exited
		if code != 0 {
			t.Fatalf("exit = %d, want 0 (%s)", code, errOut.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("attacher did not exit; output=%q", out.String())
	}
	if strings.Contains(errOut.String(), "could not adopt") {
		t.Fatalf("adoption failed: %q", errOut.String())
	}
	if listedBy(t, observer, sessionID) {
		t.Fatalf("the adopted session %s is still ownerless", sessionID)
	}
	// The adopted turn wrote into the same transcript: a later attach resumes it
	// with both prompts and both answers (4 messages), on disk for good.
	//
	// Attach (the command) closes its connection on the way out; this test closes
	// the attacher's connection by hand, which releases the lease and makes the
	// session resumable by the next connection.
	_ = ac.Close()
	waitUntil(t, 10*time.Second, func() bool { return listedBy(t, observer, sessionID) },
		"the session never became ownerless after the attacher's connection closed")
	resumed, resumeErr, resumeCode := attachAndRead(t, f.Dir, "/exit\n", func(o *AttachOptions) { o.SessionID = sessionID })
	if resumeCode != 0 {
		t.Fatalf("resume after adoption exit = %d (%s)", resumeCode, resumeErr)
	}
	if !strings.Contains(resumed, "4 messages") {
		t.Fatalf("the adopted transcript does not hold both turns: %q", resumed)
	}
	for _, want := range []string{"> someone else's turn", "observed answer", "> my own prompt", "my own answer"} {
		if !strings.Contains(resumed, want) {
			t.Fatalf("the resumed transcript is missing %q: %q", want, resumed)
		}
	}
}

// TestAttachRefusesAnOwnedSession pins the ownership rule: a session another
// live client owns cannot be resumed, observed or driven. The client gets a
// readable refusal and exits non-zero instead of stealing it.
func TestAttachRefusesAnOwnedSession(t *testing.T) {
	f := startTestHost(t, &fakeFactory{reply: "x"})

	owner := connectFixture(t, f.Dir, "owner")
	created, err := owner.CreateSession(context.Background(), hostclient.CreateOptions{Cwd: f.Cfg.StartupCwd})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	sessionID := created.Session.ID

	_, errOut, code := attachAndRead(t, f.Dir, "/exit\n", func(o *AttachOptions) { o.SessionID = sessionID })
	if code != 1 {
		t.Fatalf("exit = %d, want 1 (stderr %q)", code, errOut)
	}
	if !strings.Contains(errOut, "session is owned by another client") {
		t.Fatalf("stderr = %q, want the ownership refusal", errOut)
	}
	// The refusal left the owner alone: its session is still fully its own.
	if _, err := owner.SubmitPrompt(context.Background(), sessionID, "still mine"); err != nil {
		t.Fatalf("the refused attach disturbed the owner's session: %v", err)
	}
}

// TestAttachDetachAndResumeOnOneConnectionIsNotAResyncLoop pins the "replaced"
// exception in the control handler (§4.4 rule 5): session.resume always replaces
// the lease's subscription, so the host answers the old subscription with
// resync.required(reason=replaced). Resyncing on that notice would replace the
// subscription again and spin forever — the client must ignore it.
func TestAttachDetachAndResumeOnOneConnectionIsNotAResyncLoop(t *testing.T) {
	f := startTestHost(t, &fakeFactory{reply: "quiet"})

	out, errOut := &syncBuffer{}, &syncBuffer{}
	c := connectFixture(t, f.Dir, "attach-direct")
	a := newAttacher(c, out, errOut)
	pr, pw := io.Pipe()
	done, exited := runDirect(t, a, AttachOptions{}, pr, pw, out, errOut)
	waitForOutput(t, out, "session ")
	sessionID := sessionIDFrom(t, out.String())

	// A second resume on the same lease (the test plays the part of a caller
	// adopting) replaces the loop's subscription: the host sends
	// resync.required(replaced) to the loop.
	for i := 0; i < 3; i++ {
		if _, err := c.ResumeSession(context.Background(), sessionID); err != nil {
			t.Fatalf("resume %d: %v", i, err)
		}
	}
	// Give the loop time to (wrongly) resync on those notices: a resync would
	// replace the subscription again and keep the exchange going.
	time.Sleep(300 * time.Millisecond)
	if _, err := io.WriteString(pw, "/exit\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	select {
	case code := <-done:
		<-exited
		if code != 0 {
			t.Fatalf("exit = %d, want 0 (%s)", code, errOut.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("attacher did not exit; output=%q", out.String())
	}
	if strings.Contains(errOut.String(), "resync") {
		t.Fatalf("a self-inflicted 'replaced' notice was treated as a lost subscription: %q", errOut.String())
	}
}

// TestAttachReportsWhenAdoptionIsImpossible pins the give-up path: an observed
// turn's done normally means the session can be adopted, but a session the host
// still reports as running never becomes adoptable. attach must say so and
// detach instead of pretending it owns a session it does not (attachResumeGrace
// bounds the retry, which is why this test is not run in -short mode).
func TestAttachReportsWhenAdoptionIsImpossible(t *testing.T) {
	if testing.Short() {
		t.Skipf("waits out attachResumeGrace (%s)", attachResumeGrace)
	}
	finish := make(chan struct{})
	factory := &fakeFactory{
		script: func(h *fakeHost, ctx context.Context, req agenthost.SubmitRequest) {
			h.emit(agenthost.RunStarted{RunID: "run-1", Prompt: promptText(req)})
			select {
			case <-finish:
			case <-ctx.Done():
				return
			}
			// The run settles but the host still reports it as running: a
			// session stuck like this is observable, never adoptable.
			h.emit(agenthost.Done{RunID: "run-1"})
		},
	}
	f := startTestHost(t, factory)

	owner := connectFixture(t, f.Dir, "original-owner")
	created, err := owner.CreateSession(context.Background(), hostclient.CreateOptions{Cwd: f.Cfg.StartupCwd})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	sessionID := created.Session.ID
	if _, err := owner.SubmitPrompt(context.Background(), sessionID, "stuck turn"); err != nil {
		t.Fatalf("submit: %v", err)
	}
	waitForHostSubmits(t, factory.latest(), 1)
	_ = owner.Close()
	observer := connectFixture(t, f.Dir, "visibility")
	waitUntil(t, 10*time.Second, func() bool { return listedBy(t, observer, sessionID) },
		"the session never became ownerless after its owner disconnected")

	out, errOut := &syncBuffer{}, &syncBuffer{}
	a := newAttacher(connectFixture(t, f.Dir, "attach-direct"), out, errOut)
	pr, pw := io.Pipe()
	done, exited := runDirect(t, a, AttachOptions{SessionID: sessionID}, pr, pw, out, errOut)
	waitForOutput(t, out, "resumed "+sessionID)

	close(finish)
	waitForOutputOf(t, errOut, "could not adopt", attachResumeGrace+10*time.Second)

	select {
	case code := <-done:
		<-exited
		if code != 0 {
			t.Fatalf("exit = %d, want 0 (a failed adoption is still a detach)", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("attacher did not detach after a failed adoption; output=%q", out.String())
	}
	if !strings.Contains(errOut.String(), sessionID) {
		t.Fatalf("the adoption failure does not name the session: %q", errOut.String())
	}
}

// TestResyncReportsASessionTakenOverElsewhere pins the resync refusal: another
// client owns the session when the resync's session.resume runs, so the host
// answers ERR_FORBIDDEN (an owned session cannot be taken over) and attach says
// why instead of carrying on against a session it does not own. The refusal is
// scripted because a socket lease no longer lapses (§5.1); the refusal path is
// the same for any lost ownership.
func TestResyncReportsASessionTakenOverElsewhere(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-owned-elsewhere"
	h.on(hostapi.MethodSessionResume, func(c *scriptedConn, f scriptedFrame) {
		c.respondError(f.ID, hostapi.NewError(hostapi.ErrCodeForbidden, "session is owned by another client"))
	})

	mine := connectScriptedHost(t, dir, "first-client")
	out, errOut := &syncBuffer{}, &syncBuffer{}
	a := newAttacher(mine, out, errOut)
	a.sessionID = sessionID
	if a.resync(sessionID) {
		t.Fatal("resync reported success although another client owns the session")
	}
	if !strings.Contains(errOut.String(), "session is owned by another client") {
		t.Fatalf("stderr = %q, want the ownership refusal", errOut.String())
	}
	if !strings.Contains(errOut.String(), sessionID) {
		t.Fatalf("stderr = %q, want the session named", errOut.String())
	}
}

// TestAttachObserverLeavesCleanlyWhenSessionCloses pins the terminal close for
// read-only observation (m1): when the host closes the session it was watching
// (here reason shutdown), attach prints the reason and exits 0. It must not try
// to adopt a session the host dropped — no "could not adopt" line, no extra
// session.resume — and no detach line is printed for a closed session.
func TestAttachObserverLeavesCleanlyWhenSessionCloses(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-obs-closed"
	resumeConn := make(chan *scriptedConn, 1)
	var resumes int
	var mu sync.Mutex
	h.on(hostapi.MethodSessionResume, func(c *scriptedConn, f scriptedFrame) {
		mu.Lock()
		resumes++
		mu.Unlock()
		c.respond(f, scriptedResume(sessionID, t.TempDir(), hostapi.RoleObserver))
		select {
		case resumeConn <- c:
		default:
		}
	})

	c := connectScriptedHost(t, dir, "attach-obs-closed")
	out, errOut := &syncBuffer{}, &syncBuffer{}
	a := newAttacher(c, out, errOut)
	pr, pw := io.Pipe()
	done, exited := runDirect(t, a, AttachOptions{SessionID: sessionID}, pr, pw, out, errOut)

	waitForOutput(t, out, "resumed "+sessionID)
	var conn *scriptedConn
	select {
	case conn = <-resumeConn:
	case <-time.After(15 * time.Second):
		t.Fatal("the attacher never resumed the session")
	}
	if !a.busy() {
		t.Fatal("the attacher is not observing the session")
	}
	waitForOutput(t, out, "\n> ")
	conn.pushEvent(wireEvent(sessionID, hostapi.EventTypeSessionClosed, 1,
		hostapi.WireSessionClosedData{Reason: hostapi.CloseReasonShutdown, SessionID: sessionID}))

	select {
	case code := <-done:
		<-exited
		if code != 0 {
			t.Fatalf("exit = %d, want 0 (%s)", code, errOut.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("the observer kept running after session.closed; output=%q", out.String())
	}
	stdout := out.String()
	if !strings.Contains(stdout, "session closed: shutdown") {
		t.Fatalf("output = %q, want the close reason printed", stdout)
	}
	if strings.Contains(stdout, "detached from ") {
		t.Fatalf("a closed session printed a detach line: %q", stdout)
	}
	if strings.Contains(errOut.String(), "could not adopt") {
		t.Fatalf("a legitimate close was reported as a failed adoption: %q", errOut.String())
	}
	if strings.Contains(errOut.String(), "pigo attach:") {
		t.Fatalf("a terminal close produced an error: %q", errOut.String())
	}
	mu.Lock()
	got := resumes
	mu.Unlock()
	if got != 1 {
		t.Fatalf("session.resume calls = %d, want 1 (no adoption resume after the close)", got)
	}
}
