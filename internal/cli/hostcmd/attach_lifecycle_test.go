// This file tests `pigo attach`'s session lifecycle and input loop
// (spec-host-standard-interface §4.3, §4.6, §6.3, §8 P5): creating and resuming
// sessions, listing them, the /exit vs EOF exit paths, typed-ahead input, the
// re-subscribe path after resync.required, the lease keepalive and the
// ERR_LEASE_EXPIRED recovery, cancellation, and the connection-loss paths.
//
// The resume/queue cases run against a real agenthost on a loopback model
// endpoint (realhost_test.go), because only production's own persistence,
// queueing and streaming can prove those; the scripted factory covers the exact
// event sequences (blocked turns, cancelled runs, connection loss).
package hostcmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostserver"
)

// connectFixture dials a fixture's host as a plain hostclient.
func connectFixture(t *testing.T, dir, clientLabel string) *hostclient.Client {
	t.Helper()
	c, err := hostclient.Connect(hostclient.Options{Dir: dir, Client: clientLabel})
	if err != nil {
		t.Fatalf("connect %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// waitForHostSubmits blocks until the fake host has received n prompts.
func waitForHostSubmits(t *testing.T, h *fakeHost, n int) []agenthost.SubmitRequest {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		submits := h.submitRequests()
		if len(submits) >= n {
			return submits
		}
		if time.Now().After(deadline) {
			t.Fatalf("host received %d prompt(s) in 15s, want %d", len(submits), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// gatedFirstScript blocks only the first prompt of a host on gate, so a later
// prompt runs immediately: that is what makes "typed ahead" ordering observable.
func gatedFirstScript(gate chan struct{}) func(*fakeHost, context.Context, agenthost.SubmitRequest) {
	var mu sync.Mutex
	first := true
	return func(h *fakeHost, ctx context.Context, req agenthost.SubmitRequest) {
		mu.Lock()
		blocked := first
		first = false
		mu.Unlock()
		if blocked {
			select {
			case <-gate:
			case <-ctx.Done():
				return
			}
		}
		h.emitReply("run-1", "reply:"+promptText(req))
	}
}

// TestAttachResumesPersistedSession is the resume contract end to end against a
// real agenthost: the first attach runs one turn and detaches, the session is on
// disk under the id the create reply named, and a second attach resumes it with
// its history rendered and takes a new prompt.
func TestAttachResumesPersistedSession(t *testing.T) {
	llm := newLoopLLM(t)
	llm.setReply("first answer")
	f := startRealHost(t, llm)

	stdout, stderr, code := attachAndRead(t, f.Dir, "question one\n/exit\n", nil)
	if code != 0 {
		t.Fatalf("first attach exit = %d (%s)", code, stderr)
	}
	if !strings.Contains(stdout, "session ") {
		t.Fatalf("no session id printed: %q", stdout)
	}
	if !strings.Contains(stdout, "first answer") {
		t.Fatalf("reply not rendered: %q", stdout)
	}
	id := sessionIDFrom(t, stdout)

	// The transcript is persisted under PIGO_HOME/sessions (the real store).
	entries, err := globSessions(t)
	if err != nil {
		t.Fatalf("read session store: %v", err)
	}
	if !containsSubstr(entries, id) {
		t.Fatalf("session %s was not persisted under %s", id, entries)
	}

	llm.setReply("second answer")
	out2, err2, code2 := attachAndRead(t, f.Dir, "/exit\n", func(o *AttachOptions) { o.SessionID = id })
	if code2 != 0 {
		t.Fatalf("resume attach exit = %d (%s)", code2, err2)
	}
	if !strings.Contains(out2, "resumed "+id) {
		t.Fatalf("resume did not report the session: %q", out2)
	}
	if !strings.Contains(out2, "2 messages") {
		t.Fatalf("resume did not report the history size (want 2 messages): %q", out2)
	}
	// The transcript is rendered: the quoted user line and the assistant reply.
	if !strings.Contains(out2, "> question one") {
		t.Fatalf("resumed transcript missing the user message: %q", out2)
	}
	if !strings.Contains(out2, "first answer") {
		t.Fatalf("resumed transcript missing the assistant reply: %q", out2)
	}
	// The resumed session keeps going: a new prompt streams a new reply.
	out3, err3, code3 := attachAndRead(t, f.Dir, "question two\n/exit\n", func(o *AttachOptions) { o.SessionID = id })
	if code3 != 0 {
		t.Fatalf("second resume exit = %d (%s)", code3, err3)
	}
	if !strings.Contains(out3, "second answer") {
		t.Fatalf("a prompt on a resumed session did not run: %q", out3)
	}

	// Both turns from the resumed session were appended to the same transcript.
	out4, err4, code4 := attachAndRead(t, f.Dir, "/exit\n", func(o *AttachOptions) { o.SessionID = id })
	if code4 != 0 {
		t.Fatalf("third resume exit = %d (%s)", code4, err4)
	}
	if !strings.Contains(out4, "4 messages") {
		t.Fatalf("the new turn was not appended to the transcript (want 4 messages): %q", out4)
	}
	if !strings.Contains(out4, "second answer") {
		t.Fatalf("the resumed transcript lost the newest reply: %q", out4)
	}
}

// TestAttachResumeUnknownSessionFails pins the error a bad --resume id gives: a
// clear wire error on stderr and a non-zero exit, not a silent empty session.
func TestAttachResumeUnknownSessionFails(t *testing.T) {
	f := startTestHost(t, &fakeFactory{})

	_, errOut, code := attachAndRead(t, f.Dir, "/exit\n", func(o *AttachOptions) { o.SessionID = "no-such-session" })
	if code != 1 {
		t.Fatalf("exit = %d, want 1 (stderr %q)", code, errOut)
	}
	if !strings.Contains(errOut, "no-such-session") || !strings.Contains(errOut, "not found") {
		t.Fatalf("stderr = %q, want it to name the missing session", errOut)
	}
}

// TestAttachListShowsSessions pins the three --list outcomes: an empty host says
// so, a session left behind by a closed connection is listed with its id and
// model, and a session another live connection owns is not (isolation).
func TestAttachListShowsSessions(t *testing.T) {
	t.Run("no-sessions", func(t *testing.T) {
		f := startTestHost(t, &fakeFactory{reply: "x"})

		out, errOut, code := attachAndRead(t, f.Dir, "", func(o *AttachOptions) { o.List = true })
		if code != 0 {
			t.Fatalf("--list exit = %d (%s)", code, errOut)
		}
		if !strings.Contains(out, "attached to pigo host") {
			t.Fatalf("--list did not print the handshake banner: %q", out)
		}
		if !strings.Contains(out, "no sessions on this connection") {
			t.Fatalf("--list = %q, want the empty-session message", out)
		}
		if strings.Contains(out, "detached from ") {
			t.Fatalf("--list kept the attach loop running: %q", out)
		}
		if n := len(f.Fake.hosts); n != 0 {
			t.Fatalf("--list assembled %d session(s); listing must not create one", n)
		}
	})

	t.Run("ownerless-session-is-visible", func(t *testing.T) {
		f := startTestHost(t, &fakeFactory{reply: "listed answer"})

		first, _, code := attachAndRead(t, f.Dir, "hello\n/exit\n", nil)
		if code != 0 {
			t.Fatalf("first attach exit = %d", code)
		}
		id := sessionIDFrom(t, first)

		out, errOut, code := attachAndRead(t, f.Dir, "", func(o *AttachOptions) { o.List = true })
		if code != 0 {
			t.Fatalf("--list exit = %d (%s)", code, errOut)
		}
		if !strings.Contains(out, id) {
			t.Fatalf("--list did not show the released session %s: %q", id, out)
		}
		if !strings.Contains(out, "fake-model") {
			t.Fatalf("--list row has no model: %q", out)
		}
	})

	t.Run("owned-session-is-hidden", func(t *testing.T) {
		f := startTestHost(t, &fakeFactory{reply: "x"})
		owner := connectFixture(t, f.Dir, "owner")
		created, err := owner.CreateSession(context.Background(), hostclient.CreateOptions{Cwd: f.Cfg.StartupCwd})
		if err != nil {
			t.Fatalf("create session: %v", err)
		}

		out, errOut, code := attachAndRead(t, f.Dir, "", func(o *AttachOptions) { o.List = true })
		if code != 0 {
			t.Fatalf("--list exit = %d (%s)", code, errOut)
		}
		if strings.Contains(out, created.Session.ID) {
			t.Fatalf("--list leaked a session owned by another connection: %q", out)
		}
		if !strings.Contains(out, "no sessions on this connection") {
			t.Fatalf("--list = %q, want the empty-session message", out)
		}
	})
}

// TestAttachIgnoresBlankLines pins that whitespace-only input never becomes a
// prompt: an empty turn would burn a model call and look like swallowed input.
func TestAttachIgnoresBlankLines(t *testing.T) {
	f := startTestHost(t, &fakeFactory{reply: "REPLY-MARKER"})

	stdout, stderr, code := attachAndRead(t, f.Dir, "\n   \n\t\n \t \n/exit\n", nil)
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, stderr)
	}
	if strings.Contains(stdout, "REPLY-MARKER") {
		t.Fatalf("a blank line started a turn: %q", stdout)
	}
	if host := f.Fake.latest(); host != nil {
		if submits := host.submitRequests(); len(submits) != 0 {
			t.Fatalf("blank lines reached the host as prompts: %q", promptTexts(submits))
		}
	}
	if !strings.Contains(stdout, "detached from ") {
		t.Fatalf("output = %q, want a detach line", stdout)
	}
}

// TestAttachExitCommandVersusEOF pins the ways out: /exit and /quit detach
// immediately, EOF detaches at end of input, and a detach keeps the session
// (the host's session is still there for a resume).
func TestAttachExitCommandVersusEOF(t *testing.T) {
	cases := []struct {
		name  string
		stdin string
	}{
		{name: "exit-command", stdin: "hi\n/exit\n"},
		{name: "quit-alias", stdin: "hi\n/quit\n"},
		{name: "eof", stdin: "hi\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := startTestHost(t, &fakeFactory{reply: "echo:hi"})
			out, errOut, code := attachAndRead(t, f.Dir, tc.stdin, nil)
			if code != 0 {
				t.Fatalf("exit = %d, stderr = %q", code, errOut)
			}
			if !strings.Contains(out, "echo:hi") {
				t.Fatalf("reply not rendered: %q", out)
			}
			if !strings.Contains(out, "detached from ") {
				t.Fatalf("output = %q, want a detach line", out)
			}
			id := sessionIDFrom(t, out)
			// A detach is not a delete: the session is still live on the host
			// (ownerless now), so a resume finds it.
			if _, err := connectFixture(t, f.Dir, "check").ResumeSession(context.Background(), id); err != nil {
				t.Fatalf("session %s did not survive the detach: %v", id, err)
			}
		})
	}
}

// TestAttachPassesUnknownSlashCommandAsPrompt confirms the client only
// intercepts the commands it implements (/exit, /quit, /sessions): everything
// else is prompt text, so /model or a future command still reaches the model.
func TestAttachPassesUnknownSlashCommandAsPrompt(t *testing.T) {
	f := startTestHost(t, &fakeFactory{reply: "scripted"})

	stdout, stderr, code := attachAndRead(t, f.Dir, "/frobnicate with args\n/exit\n", nil)
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, stderr)
	}
	submits := f.Fake.latest().submitRequests()
	if len(submits) != 1 || promptText(submits[0]) != "/frobnicate with args" {
		t.Fatalf("unknown slash command was not forwarded as the prompt: %q (%q)", promptTexts(submits), stdout)
	}

	// /sessions is handled locally and must never reach the agent.
	f2 := startTestHost(t, &fakeFactory{reply: "never"})
	out2, err2, code2 := attachAndRead(t, f2.Dir, "/sessions\n/exit\n", nil)
	if code2 != 0 {
		t.Fatalf("exit = %d, stderr = %q", code2, err2)
	}
	if host := f2.Fake.latest(); host != nil && len(host.submitRequests()) != 0 {
		t.Fatalf("/sessions was forwarded to the model: %q", promptTexts(host.submitRequests()))
	}
	if !strings.Contains(out2, "fake-model") || !strings.Contains(out2, sessionIDFrom(t, out2)) {
		t.Fatalf("/sessions did not list the connection's session: %q", out2)
	}
}

// TestAttachCwdAndModelReachSessionCreate pins that the two session options
// travel all the way into the factory's SessionConfig and into the printed
// banner: nothing drops them between the flag and the host.
func TestAttachCwdAndModelReachSessionCreate(t *testing.T) {
	f := startTestHost(t, &fakeFactory{reply: "x"})
	cwd := t.TempDir()

	out, errOut, code := attachAndRead(t, f.Dir, "/exit\n", func(o *AttachOptions) {
		o.Cwd = cwd
		o.Model = "override-model"
	})
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	}
	cfgs := f.Fake.configs()
	if len(cfgs) != 1 {
		t.Fatalf("factory assembled %d sessions, want 1", len(cfgs))
	}
	if cfgs[0].Cwd != cwd {
		t.Fatalf("session.create cwd = %q, want %q", cfgs[0].Cwd, cwd)
	}
	if cfgs[0].Model != "override-model" {
		t.Fatalf("session.create model = %q, want %q", cfgs[0].Model, "override-model")
	}
	if !strings.Contains(out, " in "+cwd) {
		t.Fatalf("banner %q does not name the session cwd %q", out, cwd)
	}
}

// TestAttachTypedAheadLinesDeliveredInOrder pins the input queue: lines typed
// while a turn is running are held and then submitted one turn at a time, in the
// order they were typed — never dropped and never rejected as concurrent.
func TestAttachTypedAheadLinesDeliveredInOrder(t *testing.T) {
	gate := make(chan struct{})
	factory := &fakeFactory{script: gatedFirstScript(gate)}
	f := startTestHost(t, factory)

	p := startPipeAttach(t, f.Dir, nil)
	waitForOutput(t, p.out, "session ")
	p.send(t, "first")
	host := factory.latest()
	waitForHostSubmits(t, host, 1)
	p.send(t, "second")
	p.send(t, "third")
	close(gate)

	waitForOutput(t, p.out, "reply:third")
	p.send(t, "/exit")
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	submits := host.submitRequests()
	want := []string{"first", "second", "third"}
	if got := promptTexts(submits); len(got) != len(want) {
		t.Fatalf("host received prompts %q, want %q", got, want)
	} else {
		for i := range want {
			if promptTexts(submits)[i] != want[i] {
				t.Fatalf("host received prompts %q, want %q", promptTexts(submits), want)
			}
		}
	}
	stdout := p.out.String()
	for _, wantReply := range []string{"reply:first", "reply:second", "reply:third"} {
		if !strings.Contains(stdout, wantReply) {
			t.Fatalf("reply %q missing: %q", wantReply, stdout)
		}
	}
	if strings.Contains(stdout, "a turn is already running") {
		t.Fatalf("a typed-ahead prompt was treated as a concurrent turn: %q", stdout)
	}
}

// TestAttachEOFDuringTurnFinishesTurnThenDetaches pins that EOF means "no more
// input", not "drop the work": the running turn is allowed to settle (its reply
// is rendered) and only then does the client detach.
func TestAttachEOFDuringTurnFinishesTurnThenDetaches(t *testing.T) {
	gate := make(chan struct{})
	factory := &fakeFactory{script: gatedFirstScript(gate)}
	f := startTestHost(t, factory)

	p := startPipeAttach(t, f.Dir, nil)
	waitForOutput(t, p.out, "session ")
	p.send(t, "first")
	waitForHostSubmits(t, factory.latest(), 1)
	p.eof(t)
	close(gate)

	if code := p.wait(t); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	stdout := p.out.String()
	if !strings.Contains(stdout, "reply:first") {
		t.Fatalf("the in-flight turn was not rendered before detaching: %q", stdout)
	}
	if !strings.Contains(stdout, "detached from ") {
		t.Fatalf("missing detach line: %q", stdout)
	}
}

// TestAttachCancelTurnRendersCancelled covers Ctrl-C's action (cancelTurn): the
// host cancels the run, the done event carries ERR_CANCELLED (1015) and the
// client prints [cancelled], then stays alive for the next prompt.
func TestAttachCancelTurnRendersCancelled(t *testing.T) {
	factory := &fakeFactory{
		script: func(h *fakeHost, ctx context.Context, req agenthost.SubmitRequest) {
			h.emit(agenthost.RunStarted{RunID: "run-1", Prompt: promptText(req)})
			<-ctx.Done()
			h.setRunning(false)
			h.emit(agenthost.Done{RunID: "run-1"})
		},
	}
	cancelRes := agenthost.CancelResult{Stopped: true, Running: true, Operation: agenthost.CancelOpRun, RunID: "run-1"}
	factory.cancelRes = &cancelRes
	f := startTestHost(t, factory)

	c := connectFixture(t, f.Dir, "attach-direct")
	out, errOut := &syncBuffer{}, &syncBuffer{}
	a := newAttacher(c, out, errOut)
	pr, pw := io.Pipe()
	done, exited := runDirect(t, a, AttachOptions{}, pr, pw, out, errOut)

	waitForOutput(t, out, "session ")
	id := sessionIDFrom(t, out.String())
	if _, err := io.WriteString(pw, "first\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	waitForHostSubmits(t, factory.latest(), 1)
	if !a.cancelTurn(id) {
		t.Fatal("cancelTurn reported no running turn")
	}
	waitForOutput(t, out, "[cancelled]")

	// Idle now: a second cancel reports "nothing to cancel" instead of calling
	// the host.
	deadline := time.Now().Add(5 * time.Second)
	for a.busy() {
		if time.Now().After(deadline) {
			t.Fatalf("the turn never settled: %q", out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if a.cancelTurn(id) {
		t.Fatal("cancelTurn reported a running turn while idle")
	}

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
		t.Fatalf("attacher did not exit after /exit; output=%q", out.String())
	}
	if strings.Contains(errOut.String(), "pigo attach:") {
		t.Fatalf("a cancellation was reported as an error: %q", errOut.String())
	}
}

// TestAttachServerShutdownStopsLoop pins the graceful shutdown path (§4.4,
// §6.4): when the host stops, the loop detaches instead of sitting at the
// prompt of a host that is going away. The server.shutdown control frame carries
// the reason, but the host also closes the connection right after it, so either
// the reason line or the connection-lost line ends the loop — both are correct,
// and which one arrives first is a transport race.
func TestAttachServerShutdownStopsLoop(t *testing.T) {
	f := runningHost(t, &fakeFactory{reply: "x"})

	p := startPipeAttach(t, f.Dir, nil)
	waitForOutput(t, p.out, "session ")
	f.Srv.Shutdown("maintenance window")

	// stdin is still open: the loop must notice the dead host by itself instead
	// of waiting at the prompt for input that will never be answered.
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	stdout := p.out.String()
	if !strings.Contains(stdout, "detached from ") {
		t.Fatalf("transcript = %q, want the loop to detach", stdout)
	}
	if !strings.Contains(stdout, "host is gone; detaching") &&
		!strings.Contains(stdout, "host is shutting down: maintenance window") {
		t.Fatalf("transcript = %q, want the shutdown or the host-gone notice", stdout)
	}
	if strings.Contains(stdout, "> \n> ") {
		t.Fatalf("the loop kept prompting after the host stopped: %q", stdout)
	}
}

// TestAttachHostDiesMidTurn pins the connection-loss path: the host goes away
// while a turn is in flight. The client reports the loss, stops prompting and
// exits 0 (the session is already persisted host-side, so it is a detach).
func TestAttachHostDiesMidTurn(t *testing.T) {
	gate := make(chan struct{})
	factory := &fakeFactory{
		script: func(h *fakeHost, ctx context.Context, req agenthost.SubmitRequest) {
			h.emit(agenthost.RunStarted{RunID: "run-1", Prompt: promptText(req)})
			select {
			case <-gate:
			case <-ctx.Done():
			}
		},
	}
	f := runningHost(t, factory)

	p := startPipeAttach(t, f.Dir, nil)
	waitForOutput(t, p.out, "session ")
	p.send(t, "please run")
	waitForHostSubmits(t, factory.latest(), 1)
	f.Srv.Shutdown("host died mid-turn")
	close(gate)

	if code := p.wait(t); code != 0 {
		t.Fatalf("exit = %d, want 0 (a lost host is a detach, not a usage error)", code)
	}
	stdout := p.out.String()
	if !strings.Contains(stdout, "host is gone; detaching") &&
		!strings.Contains(stdout, "host is shutting down: host died mid-turn") {
		t.Fatalf("transcript = %q, want a host-gone or shutdown notice", stdout)
	}
	if !strings.Contains(stdout, "detached from ") {
		t.Fatalf("transcript = %q, want a detach line", stdout)
	}
	if strings.Contains(stdout, "reply:") {
		t.Fatalf("a reply appeared although the host died mid-turn: %q", stdout)
	}
}

// TestAttachStdinReadErrorDetaches covers a line the client cannot read at all
// (the scanner's 1 MiB token cap). The error is reported, and because stdin is
// unusable from then on the client must detach instead of hanging.
func TestAttachStdinReadErrorDetaches(t *testing.T) {
	f := startTestHost(t, &fakeFactory{reply: "x"})

	huge := strings.Repeat("x", 1<<20+1024) + "\n/exit\n"
	out, errOut := &syncBuffer{}, &syncBuffer{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		Attach(AttachOptions{Dir: f.Dir}, strings.NewReader(huge), out, errOut)
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatalf("attach hung on a stdin read error; stderr=%q", errOut.String())
	}
	if !strings.Contains(errOut.String(), "read input") {
		t.Fatalf("stderr = %q, want the read error reported", errOut.String())
	}
	if !strings.Contains(out.String(), "detached from ") {
		t.Fatalf("output = %q, want a detach line", out.String())
	}
}

// TestAttachWithoutHostFailsCleanly pins the no-host case: a clear message and a
// non-zero exit, not a hang or a stack trace.
func TestAttachWithoutHostFailsCleanly(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())

	var out, errOut syncBuffer
	code := Attach(AttachOptions{Dir: t.TempDir()}, strings.NewReader(""), &out, &errOut)
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "no pigo host is running") {
		t.Fatalf("stderr = %q, want the no-host message", errOut.String())
	}
	if out.String() != "" {
		t.Fatalf("a failed attach wrote to stdout: %q", out.String())
	}
}

// TestAttachResyncRecoversFromLeaseExpiredAndNeverResendsPrompt pins §4.4 rule 5
// and §7.1: the host answered a resync's session.resume with ERR_LEASE_EXPIRED
// (1018) — a state production no longer reaches on a socket, since a socket
// lease lives as long as its connection (§5.1), but the 1018 recovery stays as
// defense. resync must hello to renew, re-resume, and never resend a prompt.
func TestAttachResyncRecoversFromLeaseExpiredAndNeverResendsPrompt(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-resync"
	var resumes atomic.Int64
	h.on(hostapi.MethodSessionResume, func(c *scriptedConn, f scriptedFrame) {
		if resumes.Add(1) == 1 {
			c.respondError(f.ID, hostapi.NewError(hostapi.ErrCodeLeaseExpired,
				"lease is missing or expired; call hello again"))
			return
		}
		c.respond(f, scriptedResume(sessionID, t.TempDir(), hostapi.RoleOwner))
	})

	c := connectScriptedHost(t, dir, "attach-resync")
	out, errOut := &syncBuffer{}, &syncBuffer{}
	a := newAttacher(c, out, errOut)
	a.sessionID = sessionID
	if !a.resync(sessionID) {
		t.Fatalf("resync after ERR_LEASE_EXPIRED failed: %q", errOut.String())
	}
	if got := resumes.Load(); got != 2 {
		t.Fatalf("resume calls = %d, want 2 (1018 then the retry)", got)
	}
	seen := h.methodsSeen()
	if len(seen) < 4 || seen[0] != hostapi.MethodHello || seen[1] != hostapi.MethodSessionResume ||
		seen[2] != hostapi.MethodHello || seen[3] != hostapi.MethodSessionResume {
		t.Fatalf("request order = %v, want hello, session.resume, hello, session.resume", seen)
	}
	for _, m := range seen {
		if m == hostapi.MethodSessionPrompt {
			t.Fatalf("resync sent a prompt: %v", seen)
		}
	}
	if strings.Contains(errOut.String(), "pigo attach:") {
		t.Fatalf("a healthy resync reported an error: %q", errOut.String())
	}
}

// TestAttachLoopResyncsOnResyncRequiredWithoutResendingPrompt pins the loop half
// of §4.4 rule 5: a resync.required control notification (an overflowed
// subscription) makes the loop call session.resume again, and the next prompt is
// delivered normally. No prompt is ever replayed.
func TestAttachLoopResyncsOnResyncRequiredWithoutResendingPrompt(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-loop-resync"
	var prompts, resumes atomic.Int64
	firstResume := make(chan *scriptedConn, 1)
	h.on(hostapi.MethodSessionResume, func(c *scriptedConn, f scriptedFrame) {
		c.respond(f, scriptedResume(sessionID, t.TempDir(), hostapi.RoleOwner))
		if resumes.Add(1) == 1 {
			select {
			case firstResume <- c:
			default:
			}
		}
	})
	h.on(hostapi.MethodSessionPrompt, func(c *scriptedConn, f scriptedFrame) {
		prompts.Add(1)
		c.respond(f, hostapi.WireSubmitResult{State: hostapi.SubmitStateStarted, RunID: "r-1"})
		c.pushEvent(wireEvent(sessionID, hostapi.EventTypeRunStarted, 1, map[string]any{"prompt": "still there?", "runId": "r-1"}))
		c.pushEvent(wireEvent(sessionID, hostapi.EventTypeTextDelta, 2, hostapi.WireTextDeltaData{Delta: "resynced reply"}))
		c.pushEvent(wireEvent(sessionID, hostapi.EventTypeTurnEnd, 3, hostapi.WireTurnEndData{
			Message: hostapi.WireAssistantMessage{Role: "assistant", StopReason: "end_turn"},
		}))
		c.pushEvent(wireEvent(sessionID, hostapi.EventTypeDone, 4, hostapi.WireDoneData{}))
	})

	c := connectScriptedHost(t, dir, "attach-loop")
	out, errOut := &syncBuffer{}, &syncBuffer{}
	a := newAttacher(c, out, errOut)
	pr, pw := io.Pipe()
	done, exited := runDirect(t, a, AttachOptions{SessionID: sessionID}, pr, pw, out, errOut)

	waitForOutput(t, out, "resumed "+sessionID)
	var conn *scriptedConn
	select {
	case conn = <-firstResume:
	case <-time.After(15 * time.Second):
		t.Fatal("the attacher never resumed the session")
	}
	// The host drops the subscription: one resync.required control frame.
	conn.pushEvent(wireEvent(sessionID, hostapi.EventTypeResyncRequired, 0, hostapi.WireResyncRequiredData{
		SessionID: sessionID, LastSeq: 0, Reason: hostapi.ResyncOverflow,
	}))
	waitUntil(t, 15*time.Second, func() bool { return resumes.Load() >= 2 },
		"the loop never re-subscribed after resync.required")
	if got := prompts.Load(); got != 0 {
		t.Fatalf("resync sent %d prompt(s); a resync must never resend one", got)
	}

	if _, err := io.WriteString(pw, "still there?\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	waitForOutputOf(t, out, "resynced reply", 15*time.Second)
	if got := prompts.Load(); got != 1 {
		t.Fatalf("prompts after the resync = %d, want 1", got)
	}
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
		t.Fatalf("resync reported an error: %q", errOut.String())
	}
}

// TestAttachIdlePastLeaseTTLKeepsOwnershipAndCanPrompt pins §5.1: a local socket
// connection's lease lives as long as the connection, so an attached client
// sitting idle past several lease TTLs keeps its session owned and the next
// prompt is accepted without any 1018 recovery or resync.
func TestAttachIdlePastLeaseTTLKeepsOwnershipAndCanPrompt(t *testing.T) {
	factory := &fakeFactory{reply: "kept alive"}
	f := startTestHost(t, factory, func(c *hostserver.Config) {
		limits := hostapi.DefaultLimits()
		limits.LeaseTTLMs = 250
		c.Limits = limits
		c.SweepInterval = 50 * time.Millisecond
	})

	p := startPipeAttach(t, f.Dir, nil)
	waitForOutput(t, p.out, "session ")
	sessionID := sessionIDFrom(t, p.out.String())
	// Idle far past the 250ms lease TTL: the lease is not the connection's clock.
	time.Sleep(900 * time.Millisecond)

	// The session is still owned: an unrelated connection cannot see an owned
	// session in session.list (§4.3, §6.1).
	observer := connectFixture(t, f.Dir, "visibility")
	if listedBy(t, observer, sessionID) {
		t.Fatal("the attached session became ownerless while the client sat idle")
	}

	p.send(t, "still here?")
	waitForOutput(t, p.out, "kept alive")
	p.send(t, "/exit")
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit = %d, want 0 (%s)", code, p.errOut.String())
	}
	if strings.Contains(p.errOut.String(), "lease expired") || strings.Contains(p.errOut.String(), "renew lease") {
		t.Fatalf("the idle socket lease was reported as expired: %q", p.errOut.String())
	}
}

// TestSubmitPromptRecoversExpiredLease pins the one retry §4.6 allows: an
// ERR_LEASE_EXPIRED answer means the prompt never reached the session, so hello
// + session.resume + the same prompt is safe and must succeed. The 1018 is
// scripted because a socket lease no longer lapses; the recovery stays as
// defense for a lease released by other means.
func TestSubmitPromptRecoversExpiredLease(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-recover"
	var prompts, hellos atomic.Int64
	h.onHello(func(c *scriptedConn, f scriptedFrame) {
		hellos.Add(1)
		c.defaultHello(f)
	})
	h.on(hostapi.MethodSessionPrompt, func(c *scriptedConn, f scriptedFrame) {
		if prompts.Add(1) == 1 {
			c.respondError(f.ID, hostapi.NewError(hostapi.ErrCodeLeaseExpired,
				"lease is missing or expired; call hello again"))
			return
		}
		c.respond(f, hostapi.WireSubmitResult{State: hostapi.SubmitStateStarted, RunID: "r-1"})
	})
	h.on(hostapi.MethodSessionResume, func(c *scriptedConn, f scriptedFrame) {
		c.respond(f, scriptedResume(sessionID, t.TempDir(), hostapi.RoleOwner))
	})

	c := connectScriptedHost(t, dir, "lease-recover")
	out, errOut := &syncBuffer{}, &syncBuffer{}
	a := newAttacher(c, out, errOut)
	a.sessionID = sessionID

	res, err := a.submitPrompt(sessionID, "after the lapse")
	if err != nil {
		t.Fatalf("submitPrompt after ERR_LEASE_EXPIRED: %v (stderr %q)", err, errOut.String())
	}
	if res.State != hostapi.SubmitStateStarted {
		t.Fatalf("submit state = %q, want %q", res.State, hostapi.SubmitStateStarted)
	}
	if got := hellos.Load(); got != 2 {
		t.Fatalf("hello count = %d, want 2 (initial + renewal)", got)
	}
	if got := prompts.Load(); got != 2 {
		t.Fatalf("prompt count = %d, want 2 (refused + retried)", got)
	}
	want := []string{
		hostapi.MethodHello, hostapi.MethodSessionPrompt,
		hostapi.MethodHello, hostapi.MethodSessionResume, hostapi.MethodSessionPrompt,
	}
	got := h.methodsSeen()
	if len(got) != len(want) {
		t.Fatalf("methods = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("methods = %v, want %v", got, want)
		}
	}
	if !strings.Contains(errOut.String(), "lease expired") {
		t.Fatalf("stderr = %q, want the lease-recovery notice", errOut.String())
	}
}

// TestSubmitPromptReportsATakeoverAfterLeaseLapse pins the other half of the
// 1018 recovery: when the re-resume only grants observation (the session is
// running and owned elsewhere, or ownerless and not ours to take), the prompt is
// refused with a readable message and never delivered.
func TestSubmitPromptReportsATakeoverAfterLeaseLapse(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-takeover"
	var prompts atomic.Int64
	h.on(hostapi.MethodSessionPrompt, func(c *scriptedConn, f scriptedFrame) {
		prompts.Add(1)
		c.respondError(f.ID, hostapi.NewError(hostapi.ErrCodeLeaseExpired,
			"lease is missing or expired; call hello again"))
	})
	h.on(hostapi.MethodSessionResume, func(c *scriptedConn, f scriptedFrame) {
		// The host answers observer (or reports the turn running): the prompt may
		// not be driven from a connection that does not own the session.
		rr := scriptedResume(sessionID, t.TempDir(), hostapi.RoleObserver)
		c.respond(f, rr)
	})

	c := connectScriptedHost(t, dir, "lease-takeover")
	out, errOut := &syncBuffer{}, &syncBuffer{}
	a := newAttacher(c, out, errOut)
	a.sessionID = sessionID

	if _, err := a.submitPrompt(sessionID, "second prompt"); err == nil {
		t.Fatal("a prompt on an observed session was accepted")
	} else if !strings.Contains(err.Error(), "another client owns the session") {
		t.Fatalf("error = %v, want the takeover message", err)
	}
	if got := prompts.Load(); got != 1 {
		t.Fatalf("prompt count = %d, want 1 (the refused 1018 only; no retry)", got)
	}
}

// TestQueuedPromptIsDeliveredToTheRunningTurn pins the host's queue semantics
// on a real agenthost (§4.3 session.prompt, §4.4 queue.update): a prompt
// submitted while a turn is running is accepted as state=queued with a queue id,
// and it reaches the model inside that same turn as the steering/follow-up
// message — no second submit, no client action.
func TestQueuedPromptIsDeliveredToTheRunningTurn(t *testing.T) {
	llm := newLoopLLM(t)
	llm.setReply("first answer")
	entered, release := llm.gateNext()
	f := startRealHost(t, llm)

	c := connectFixture(t, f.Dir, "queue")
	var mu sync.Mutex
	var runsStarted int
	var streamed strings.Builder
	var doneErr *hostapi.WireError
	doneOnce := make(chan struct{})
	c.OnEvent(func(ev hostapi.WireEvent) {
		mu.Lock()
		defer mu.Unlock()
		switch ev.Type {
		case hostapi.EventTypeRunStarted:
			runsStarted++
		case hostapi.EventTypeTextDelta:
			var data hostapi.WireTextDeltaData
			if err := json.Unmarshal(ev.Data, &data); err == nil {
				streamed.WriteString(data.Delta)
			}
		case hostapi.EventTypeDone:
			var data hostapi.WireDoneData
			if err := json.Unmarshal(ev.Data, &data); err == nil {
				doneErr = data.Error
			}
			select {
			case <-doneOnce:
			default:
				close(doneOnce)
			}
		}
	})
	created, err := c.CreateSession(context.Background(), hostclient.CreateOptions{Cwd: f.Cfg.StartupCwd})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	sessionID := created.Session.ID

	first, err := c.SubmitPrompt(context.Background(), sessionID, "first prompt")
	if err != nil {
		t.Fatalf("first prompt: %v", err)
	}
	if first.State != hostapi.SubmitStateStarted {
		t.Fatalf("first submit state = %q, want started", first.State)
	}
	select {
	case <-entered:
	case <-time.After(15 * time.Second):
		t.Fatal("the first turn never reached the model")
	}

	llm.setReply("second answer")
	second, err := c.SubmitPrompt(context.Background(), sessionID, "second prompt")
	if err != nil {
		t.Fatalf("second prompt: %v", err)
	}
	if second.State != hostapi.SubmitStateQueued {
		t.Fatalf("second submit state = %q, want queued", second.State)
	}
	if second.QueueID == 0 {
		t.Fatalf("queued submit carried no queue id: %+v", second)
	}

	// Releasing the first model call must deliver the queued prompt to the model
	// with no further client call.
	release()
	select {
	case <-doneOnce:
	case <-time.After(20 * time.Second):
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("the turn never settled after the queued prompt; stream=%q", streamed.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if doneErr != nil {
		t.Fatalf("turn ended with %v", doneErr)
	}
	if runsStarted != 1 {
		t.Fatalf("runs started = %d, want 1: the queued prompt rides the running turn", runsStarted)
	}
	if !strings.Contains(streamed.String(), "first answer") || !strings.Contains(streamed.String(), "second answer") {
		t.Fatalf("streamed text = %q, want both answers", streamed.String())
	}
	bodies := llm.requestBodies()
	if len(bodies) != 2 {
		t.Fatalf("the model received %d request(s), want 2 (one per queued message)", len(bodies))
	}
	if !strings.Contains(bodies[1], "second prompt") {
		t.Fatalf("the queued prompt was not sent to the model: the follow-up request lacks it (len %d)", len(bodies[1]))
	}
}

// globSessions joins the session store's file names into one searchable blob,
// so a test can assert that a session was persisted under its id.
func globSessions(t *testing.T) (string, error) {
	t.Helper()
	home := os.Getenv("PIGO_HOME")
	entries, err := os.ReadDir(home + "/sessions")
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, "\n"), nil
}

// containsSubstr reports whether haystack contains needle.
func containsSubstr(haystack, needle string) bool {
	return strings.Contains(haystack, needle)
}

// listedBy reports whether sessionID shows up in session.list for this
// connection. Only ownerless sessions are listed to an unrelated connection: an
// owned one is hidden (§4.3, §6.1), so listing is how a test observes ownership
// without touching internals.
func listedBy(t *testing.T, c *hostclient.Client, sessionID string) bool {
	t.Helper()
	sessions, err := c.ListSessions(context.Background(), 50)
	if err != nil {
		t.Fatalf("session.list: %v", err)
	}
	for _, s := range sessions {
		if s.ID == sessionID {
			return true
		}
	}
	return false
}

// waitUntil polls cond until it holds or the timeout expires.
func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(msg)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// runDirect starts an attacher's loop on a pipe. The body reads done once; the
// cleanup closes stdin and waits on exited, so a failed assertion can never
// leave a goroutine behind (and a body that already read done cannot deadlock the
// cleanup waiting for a second value).
func runDirect(t *testing.T, a *attacher, opts AttachOptions, pr *io.PipeReader, pw *io.PipeWriter, out, errOut *syncBuffer) (done <-chan int, exited <-chan struct{}) {
	t.Helper()
	doneCh := make(chan int, 1)
	exitCh := make(chan struct{})
	go func() {
		code := a.run(opts, pr)
		doneCh <- code
		close(exitCh)
	}()
	t.Cleanup(func() {
		_ = pw.Close()
		select {
		case <-exitCh:
		case <-time.After(15 * time.Second):
			t.Errorf("attacher did not return; output=%q stderr=%q", out.String(), errOut.String())
		}
	})
	return doneCh, exitCh
}

// TestAttachResumePagesTheWholeTranscript pins the resume paging contract
// (§4.3 session.history): a transcript larger than one history page arrives in
// several pages against one immutable snapshot, and attach renders all of it, in
// order, before the live stream starts. A client that only rendered the first
// page would silently lose the older half of the conversation.
func TestAttachResumePagesTheWholeTranscript(t *testing.T) {
	f := startTestHost(t, &fakeFactory{reply: "x"}, func(c *hostserver.Config) {
		limits := hostapi.DefaultLimits()
		// A page budget far below the transcript forces the multi-page path.
		limits.MaxHistoryPageBytes = 512
		c.Limits = limits
	})

	// First attach creates the session; the transcript is then filled with a
	// conversation long enough to span several pages.
	first, _, code := attachAndRead(t, f.Dir, "/exit\n", nil)
	if code != 0 {
		t.Fatalf("creating attach exit = %d", code)
	}
	sessionID := sessionIDFrom(t, first)
	host := f.Fake.latest()
	if host == nil {
		t.Fatal("no host was assembled")
	}
	const exchanges = 10
	msgs := make([]agentcore.AgentMessage, 0, exchanges*2)
	for i := 0; i < exchanges; i++ {
		msgs = append(msgs,
			agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(fmt.Sprintf("question-%02d %s", i, strings.Repeat("u", 80)))}},
			assistantMessage(fmt.Sprintf("answer-%02d %s", i, strings.Repeat("a", 80)), "", ""),
		)
	}
	host.setHistory(msgs...)

	// Prove the budget really does split the transcript, so the attach below runs
	// the multi-page loop instead of a single page: the first page must be partial
	// and name the offset of the next one.
	probe := connectFixture(t, f.Dir, "paging-check")
	rr, err := probe.Resume(context.Background(), sessionID, hostapi.WireSessionResumeParams{
		Mode:     hostapi.ResumeModeOwner,
		MaxBytes: 512,
	})
	if err != nil {
		t.Fatalf("probe resume: %v", err)
	}
	if rr.History == nil || len(*rr.History) == 0 || len(*rr.History) >= len(msgs) {
		t.Fatalf("the first page holds %d of %d messages; the transcript is not being paged", len(*rr.History), len(msgs))
	}
	if rr.HistoryComplete == nil || *rr.HistoryComplete {
		t.Fatal("the first page claims to be the complete transcript")
	}
	if rr.HistoryNextOffset == nil || *rr.HistoryNextOffset == 0 {
		t.Fatal("a partial history page carries no next offset")
	}
	// Hand the session back so the attach below can claim it.
	observer := connectFixture(t, f.Dir, "visibility")
	_ = probe.Close()
	waitUntil(t, 10*time.Second, func() bool { return listedBy(t, observer, sessionID) },
		"the session never became ownerless after the probe disconnected")

	out, errOut, code := attachAndRead(t, f.Dir, "/exit\n", func(o *AttachOptions) { o.SessionID = sessionID })
	if code != 0 {
		t.Fatalf("resume exit = %d (%s)", code, errOut)
	}
	if !strings.Contains(out, "20 messages") {
		t.Fatalf("resume did not report the whole transcript (want 20 messages): %q", out)
	}
	// Every message is rendered, and in order.
	last := -1
	for i := 0; i < exchanges; i++ {
		for _, want := range []string{fmt.Sprintf("> question-%02d", i), fmt.Sprintf("answer-%02d", i)} {
			at := strings.Index(out, want)
			if at < 0 {
				t.Fatalf("resumed transcript is missing %q: %q", want, out)
			}
			if at < last {
				t.Fatalf("%q was rendered out of order (at %d, after %d): %q", want, at, last, out)
			}
			last = at
		}
	}
}

// TestAttachResumesTranscriptShapes pins what a resumed transcript prints for
// each kind of persisted entry: a user line is quoted, assistant text reads as
// it does live, a tool result becomes the one-line tool summary (with its error
// state), a compaction checkpoint becomes its token summary, and entries with
// nothing to say (a user message carrying only a non-text block, an assistant
// message with no text) print nothing at all.
func TestAttachResumesTranscriptShapes(t *testing.T) {
	f := startTestHost(t, &fakeFactory{reply: "x"})
	first, _, code := attachAndRead(t, f.Dir, "/exit\n", nil)
	if code != 0 {
		t.Fatalf("creating attach exit = %d", code)
	}
	sessionID := sessionIDFrom(t, first)
	host := f.Fake.latest()
	host.setHistory(
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("quoted question")}},
		assistantMessage("assistant prose", "", ""),
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "c1", ToolName: "bash",
			Content: agentcore.ContentList{agentcore.NewTextContent("ok output")}},
		agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "c2", ToolName: "read",
			Content: agentcore.ContentList{agentcore.NewTextContent("boom")}, IsError: true},
		agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "checkpoint", TokensBefore: 1234},
		// An image-only user message and a text-less assistant message: both have
		// nothing to print, so neither may produce a stray line.
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewImageContent("iVBORw0KGgo=", "image/png")}},
		assistantMessage("", "", ""),
	)

	out, errOut, code := attachAndRead(t, f.Dir, "/exit\n", func(o *AttachOptions) { o.SessionID = sessionID })
	if code != 0 {
		t.Fatalf("resume exit = %d (%s)", code, errOut)
	}
	// The transcript sits between the resume banner and the first prompt; every
	// rendered entry is one line, so the whole transcript is compared exactly.
	// Drop the handshake line and the resume banner, then take everything up to
	// the first prompt.
	_, rest, _ := strings.Cut(out, "\n")
	if !strings.HasPrefix(rest, "resumed ") {
		t.Fatalf("the resume banner is not the second line: %q", out)
	}
	_, rest, _ = strings.Cut(rest, "\n")
	transcript, _, ok := strings.Cut(rest, "\n> ")
	if !ok {
		t.Fatalf("the transcript is not followed by a prompt: %q", out)
	}
	want := []string{
		"> quoted question",
		"assistant prose",
		"  \u2699 bash \u2192 ok",
		"  \u2699 read \u2192 error",
		"  [compacted 1234 tokens]",
	}
	got := strings.Split(strings.TrimSuffix(transcript, "\n"), "\n")
	if len(got) != len(want) {
		t.Fatalf("transcript has %d line(s), want %d: %q", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("transcript line %d = %q, want %q (whole: %q)", i, got[i], want[i], got)
		}
	}
}

// TestAttachExitsCleanlyWhenSessionClosesIdle pins the terminal session.closed
// contract (m1, §4.4 rule 7): an idle owner that sees session.closed prints the
// reason, leaves the loop with exit 0 and does not prompt again or print a
// detach line for a session the host already dropped from its registry.
func TestAttachExitsCleanlyWhenSessionClosesIdle(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-closed-idle"
	resumeConn := make(chan *scriptedConn, 1)
	h.on(hostapi.MethodSessionResume, func(c *scriptedConn, f scriptedFrame) {
		c.respond(f, scriptedResume(sessionID, t.TempDir(), hostapi.RoleOwner))
		select {
		case resumeConn <- c:
		default:
		}
	})

	c := connectScriptedHost(t, dir, "attach-closed-idle")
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
	// Wait until the loop reached its prompt, then close the session from the
	// host side (the manager emits this when a session is closed while owned).
	waitForOutput(t, out, "\n> ")
	conn.pushEvent(wireEvent(sessionID, hostapi.EventTypeSessionClosed, 1,
		hostapi.WireSessionClosedData{Reason: hostapi.CloseReasonClosed, SessionID: sessionID}))

	select {
	case code := <-done:
		<-exited
		if code != 0 {
			t.Fatalf("exit = %d, want 0 (%s)", code, errOut.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("the loop kept running after session.closed; output=%q", out.String())
	}
	stdout := out.String()
	if !strings.Contains(stdout, "session closed: closed") {
		t.Fatalf("output = %q, want the close reason printed", stdout)
	}
	if strings.Contains(stdout, "detached from ") {
		t.Fatalf("a closed session printed a detach line: %q", stdout)
	}
	after := stdout[strings.Index(stdout, "session closed: closed"):]
	if strings.Contains(after, "> ") {
		t.Fatalf("the loop prompted after the session closed: %q", after)
	}
	if strings.Contains(errOut.String(), "not found") || strings.Contains(errOut.String(), "pigo attach:") {
		t.Fatalf("a terminal close produced an error: %q", errOut.String())
	}
	for _, m := range h.methodsSeen() {
		if m == hostapi.MethodSessionPrompt {
			t.Fatalf("a closed session was prompted: %v", h.methodsSeen())
		}
	}
}

// TestAttachFinishesInFlightTurnThenExitsWhenSessionCloses pins the in-flight
// half: session.closed during a turn lets the streamed output finish and the
// turn outcome settle before the loop leaves with exit 0; a line typed ahead is
// discarded rather than submitted to a closed session, and no extra error or
// prompt follows the close line.
func TestAttachFinishesInFlightTurnThenExitsWhenSessionCloses(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-closed-midturn"
	resumeConn := make(chan *scriptedConn, 1)
	var prompts atomic.Int64
	h.on(hostapi.MethodSessionResume, func(c *scriptedConn, f scriptedFrame) {
		c.respond(f, scriptedResume(sessionID, t.TempDir(), hostapi.RoleOwner))
		select {
		case resumeConn <- c:
		default:
		}
	})
	h.on(hostapi.MethodSessionPrompt, func(c *scriptedConn, f scriptedFrame) {
		prompts.Add(1)
		c.respond(f, hostapi.WireSubmitResult{State: hostapi.SubmitStateStarted, RunID: "r-1"})
		c.pushEvent(wireEvent(sessionID, hostapi.EventTypeRunStarted, 1, map[string]any{"prompt": "please run", "runId": "r-1"}))
		c.pushEvent(wireEvent(sessionID, hostapi.EventTypeTextDelta, 2, hostapi.WireTextDeltaData{Delta: "partial answer"}))
	})

	c := connectScriptedHost(t, dir, "attach-closed-midturn")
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
	if _, err := io.WriteString(pw, "please run\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	waitForOutput(t, out, "partial answer")
	// A line typed while the turn runs is queued; it must not be submitted
	// after the close.
	if _, err := io.WriteString(pw, "queued after the close\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return len(a.queued) == 1
	}, "the typed-ahead line was never queued")

	conn.pushEvent(wireEvent(sessionID, hostapi.EventTypeSessionClosed, 3,
		hostapi.WireSessionClosedData{Reason: hostapi.CloseReasonClosed, SessionID: sessionID}))

	select {
	case code := <-done:
		<-exited
		if code != 0 {
			t.Fatalf("exit = %d, want 0 (%s)", code, errOut.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("the loop kept running after session.closed; output=%q", out.String())
	}
	stdout := out.String()
	if !strings.Contains(stdout, "partial answer") {
		t.Fatalf("the in-flight turn's output was lost: %q", stdout)
	}
	if !strings.Contains(stdout, "session closed: closed") {
		t.Fatalf("output = %q, want the close reason printed", stdout)
	}
	if strings.Contains(stdout, "detached from ") {
		t.Fatalf("a closed session printed a detach line: %q", stdout)
	}
	if strings.Contains(errOut.String(), "not found") || strings.Contains(errOut.String(), "pigo attach:") {
		t.Fatalf("a terminal close produced an error: %q", errOut.String())
	}
	if got := prompts.Load(); got != 1 {
		t.Fatalf("prompts delivered = %d, want 1 (the queued line must not be submitted)", got)
	}
}
