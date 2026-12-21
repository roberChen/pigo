// This file tests the reverse-request half of `pigo attach` (spec-host-standard-
// interface §4.7, §7.1, §8 P5): a side-effect tool's permission question is
// answered on the line client's own stdin while the turn is in flight, every
// non-yes answer denies, stdin EOF or a dead connection denies promptly, and an
// ask.request is refused with a JSON-RPC error so the question tool fails
// closed instead of receiving a fabricated answer.
//
// The host side is the real manager: its approver and prompter route through the
// reverse-request router to the owner lease's control stream, so what these tests
// prove is the whole path — permission.request frame, operator answer,
// WirePermissionResponse back over the socket, decision at the tool gate.
package hostcmd

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
)

// permissionScript builds a Submit script that asks the host's permission gate
// for one tool call and reports the outcome as the reply text. The decision is
// recorded on the host for the assertions.
func permissionScript(tool, summary string) func(*fakeHost, context.Context, agenthost.SubmitRequest) {
	return func(h *fakeHost, ctx context.Context, _ agenthost.SubmitRequest) {
		h.emit(agenthost.RunStarted{RunID: "run-1", Prompt: "p"})
		dec, err := h.requestPermission(ctx, tool, summary)
		reply := "tool allowed"
		if err != nil || !dec.Allow {
			reply = "tool denied"
		}
		h.emitTurn("run-1", reply)
	}
}

// TestAttachPermissionAllowOnce is the y path: the question is printed while the
// turn is blocked on the answer, "y" approves this call only, and the host's
// approver returns {Allow:true, Always:false}.
func TestAttachPermissionAllowOnce(t *testing.T) {
	factory := &fakeFactory{script: permissionScript("bash", "rm -rf /tmp/x")}
	f := startTestHost(t, factory)

	p := startPipeAttach(t, f.Dir, nil)
	waitForOutput(t, p.out, "session ")
	p.send(t, "run ls")

	// The question must be on screen before the answer is typed: this exercises
	// the "question first" branch rather than a typed-ahead answer.
	waitForOutput(t, p.out, "allow? [y]es / [a]lways / [N]o:")
	stdout := p.out.String()
	for _, want := range []string{
		"⚠ bash wants to run outside a trusted directory",
		"rm -rf /tmp/x",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("permission question missing %q: %q", want, stdout)
		}
	}
	p.send(t, "y")
	waitForOutput(t, p.out, "allowed once")
	waitForOutput(t, p.out, "tool allowed")
	p.send(t, "/exit")

	if code := p.wait(t); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	if got := strings.Count(p.out.String(), "wants to run outside a trusted directory"); got != 1 {
		t.Fatalf("permission question asked %d times, want 1: %q", got, p.out.String())
	}

	decisions, err := factory.latest().permissionDecisions()
	if err != nil {
		t.Fatalf("approver returned %v, want the operator's allow", err)
	}
	if len(decisions) != 1 {
		t.Fatalf("approver was called %d times, want 1", len(decisions))
	}
	if got := decisions[0]; !got.Allow || got.Always {
		t.Fatalf("host received permission response %+v, want {Allow:true, Always:false}", got)
	}
}

// TestAttachPermissionAlwaysGrantIsSessionScoped pins the "a" answer: allow
// plus always. The host receives Always:true, which agenthost turns into
// session-level approval only — the response never authorises a persisted trust
// decision, and attach says so.
func TestAttachPermissionAlwaysGrantIsSessionScoped(t *testing.T) {
	factory := &fakeFactory{script: permissionScript("bash", "rm -rf /tmp/x")}
	f := startTestHost(t, factory)

	p := startPipeAttach(t, f.Dir, nil)
	waitForOutput(t, p.out, "session ")
	p.send(t, "run ls")
	waitForOutput(t, p.out, "allow? [y]es / [a]lways / [N]o:")
	p.send(t, "a")
	waitForOutput(t, p.out, "allowed for this session")
	waitForOutput(t, p.out, "tool allowed")
	p.send(t, "/exit")
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}

	decisions, err := factory.latest().permissionDecisions()
	if err != nil {
		t.Fatalf("approver returned %v", err)
	}
	if len(decisions) != 1 || !decisions[0].Allow || !decisions[0].Always {
		t.Fatalf("host received permission responses %+v, want one {Allow:true, Always:true}", decisions)
	}
	// Session-scoped: the trust store under PIGO_HOME must not have been written.
	assertNoPersistentTrust(t, "bash")
}

// TestAttachPermissionDenyVariants pins fail-closed parsing: only an explicit
// yes or always approves. Empty input, "n", and a plausible-looking "maybe" all
// deny, the host receives {Allow:false}, and the tool is refused.
func TestAttachPermissionDenyVariants(t *testing.T) {
	cases := []struct {
		name  string
		reply string
	}{
		{name: "n", reply: "n"},
		{name: "no", reply: "no"},
		{name: "empty", reply: ""},
		{name: "unknown", reply: "maybe"},
		{name: "always-lookalike", reply: "always-please"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			factory := &fakeFactory{script: permissionScript("bash", "ls")}
			f := startTestHost(t, factory)

			p := startPipeAttach(t, f.Dir, nil)
			waitForOutput(t, p.out, "session ")
			p.send(t, "run ls")
			waitForOutput(t, p.out, "allow? [y]es / [a]lways / [N]o:")
			p.send(t, tc.reply)
			waitForOutput(t, p.out, "denied")
			waitForOutput(t, p.out, "tool denied")
			p.send(t, "/exit")
			if code := p.wait(t); code != 0 {
				t.Fatalf("exit = %d, want 0", code)
			}
			stdout := p.out.String()
			if strings.Contains(stdout, "allowed") {
				t.Fatalf("input %q widened the tool's permission: %q", tc.reply, stdout)
			}
			decisions, err := factory.latest().permissionDecisions()
			if err != nil {
				t.Fatalf("approver returned %v, want a plain deny", err)
			}
			if len(decisions) != 1 || decisions[0].Allow || decisions[0].Always {
				t.Fatalf("host received permission responses %+v, want one deny", decisions)
			}
		})
	}
}

// TestAttachPermissionYESIsCaseInsensitive pins the README contract: a real yes
// in any case still approves.
func TestAttachPermissionYESIsCaseInsensitive(t *testing.T) {
	factory := &fakeFactory{script: permissionScript("bash", "ls")}
	f := startTestHost(t, factory)

	stdout, stderr, code := attachAndRead(t, f.Dir, "run ls\nYES\n/exit\n", nil)
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "allowed once") {
		t.Fatalf("'YES' was not accepted: %q", stdout)
	}
	if decisions, _ := factory.latest().permissionDecisions(); len(decisions) != 1 || !decisions[0].Allow {
		t.Fatalf("host decisions = %+v, want allow", decisions)
	}
}

// TestAttachPermissionTypedAheadAnswerConsumed pins the typed-ahead shape: with
// piped input the answer is already in the queue when the question appears. It
// must answer the question, not become the next prompt.
func TestAttachPermissionTypedAheadAnswerConsumed(t *testing.T) {
	factory := &fakeFactory{script: permissionScript("bash", "ls")}
	f := startTestHost(t, factory)

	stdout, stderr, code := attachAndRead(t, f.Dir, "run ls\ny\n/exit\n", nil)
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, stderr)
	}
	if !strings.Contains(stdout, "allowed once") || !strings.Contains(stdout, "tool allowed") {
		t.Fatalf("typed-ahead answer not applied: %q", stdout)
	}
	submits := factory.latest().submitRequests()
	if len(submits) != 1 {
		t.Fatalf("host received prompts %q, want only the first prompt: the answer must not become a prompt", promptTexts(submits))
	}
}

// TestAttachPermissionEOFWhileWaitingDenies is the fail-closed path with no
// operator left: stdin ended before the question arrived. The client must answer
// (deny) so the turn settles, then detach instead of hanging on a reader nobody
// will write to.
func TestAttachPermissionEOFWhileWaitingDenies(t *testing.T) {
	factory := &fakeFactory{script: permissionScript("bash", "ls")}
	f := startTestHost(t, factory)

	out, errOut := &syncBuffer{}, &syncBuffer{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		Attach(AttachOptions{Dir: f.Dir}, strings.NewReader("run ls\n"), out, errOut)
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatalf("attach hung with a permission request and no stdin; stdout=%q stderr=%q", out.String(), errOut.String())
	}
	stdout := out.String()
	if !strings.Contains(stdout, "wants to run outside a trusted directory") {
		t.Fatalf("permission question not shown: %q", stdout)
	}
	if !strings.Contains(stdout, "denied") {
		t.Fatalf("silence did not deny the tool: %q", stdout)
	}
	if strings.Contains(stdout, "allowed") {
		t.Fatalf("a missing answer widened the tool's permission: %q", stdout)
	}
	if !strings.Contains(stdout, "detached from ") {
		t.Fatalf("attach did not detach after the denied turn: %q", stdout)
	}
	if decisions, _ := factory.latest().permissionDecisions(); len(decisions) != 1 || decisions[0].Allow {
		t.Fatalf("host decisions = %+v, want one deny", decisions)
	}
}

// TestAttachPermissionPipeEOFFailsClosed is the same contract with a pipe: the
// reader closes while the question is on screen. The pending question is denied
// at once — a detach must never leave a permission waiter hanging on the host.
func TestAttachPermissionPipeEOFFailsClosed(t *testing.T) {
	factory := &fakeFactory{script: permissionScript("bash", "ls")}
	f := startTestHost(t, factory)

	p := startPipeAttach(t, f.Dir, nil)
	waitForOutput(t, p.out, "session ")
	p.send(t, "run ls")
	waitForOutput(t, p.out, "allow? [y]es / [a]lways / [N]o:")
	p.eof(t)

	start := time.Now()
	code := p.wait(t)
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("attach took %s to detach with a question on screen", elapsed)
	}
	if code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	if !strings.Contains(p.out.String(), "denied") {
		t.Fatalf("EOF did not deny the pending question: %q", p.out.String())
	}
	decisions, _ := factory.latest().permissionDecisions()
	if len(decisions) != 1 || decisions[0].Allow {
		t.Fatalf("host decisions = %+v, want one deny", decisions)
	}
}

// TestHandlePermissionFailsClosedOnDeadConnection pins the handler's own
// guarantees without a live turn: an unreadable request, another session's
// request, a cancelled context and a connection that dies while the question is
// on screen all return a deny — promptly, and without waiting for stdin.
func TestHandlePermissionFailsClosedOnDeadConnection(t *testing.T) {
	f := startTestHost(t, &fakeFactory{})
	connect := func(t *testing.T) *hostclient.Client {
		t.Helper()
		c, err := hostclient.Connect(hostclient.Options{Dir: f.Dir, Client: "perm-handler"})
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}

	t.Run("unreadable-request", func(t *testing.T) {
		a := newAttacher(connect(t), io.Discard, io.Discard)
		a.sessionID = "s1"
		res, werr := a.handlePermission(context.Background(), json.RawMessage("{not json"))
		if werr != nil {
			t.Fatalf("unreadable request answered with a wire error: %v", werr)
		}
		resp, ok := res.(hostclient.PermissionResponse)
		if !ok || resp.Allow || resp.Always {
			t.Fatalf("unreadable request answered %#v, want a deny", res)
		}
	})

	t.Run("other-session", func(t *testing.T) {
		var out syncBuffer
		a := newAttacher(connect(t), &out, io.Discard)
		a.sessionID = "mine"
		res, _ := a.handlePermission(context.Background(), mustJSON(hostapi.WirePermissionRequest{
			SessionID: "theirs", RequestID: "r1", CallID: "c1", ToolName: "bash", Summary: "ls",
		}))
		resp := res.(hostclient.PermissionResponse)
		if resp.Allow || resp.Always {
			t.Fatalf("another session's request was approved: %+v", resp)
		}
		if out.String() != "" {
			t.Fatalf("another session's request was printed: %q", out.String())
		}
	})

	t.Run("context-cancelled", func(t *testing.T) {
		a := newAttacher(connect(t), io.Discard, io.Discard)
		a.sessionID = "s1"
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		done := make(chan any, 1)
		go func() {
			res, _ := a.handlePermission(ctx, mustJSON(hostapi.WirePermissionRequest{
				SessionID: "s1", RequestID: "r1", CallID: "c1", ToolName: "bash", Summary: "ls",
			}))
			done <- res
		}()
		select {
		case res := <-done:
			if resp := res.(hostclient.PermissionResponse); resp.Allow {
				t.Fatalf("cancelled context approved the tool: %+v", resp)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("handlePermission hung on a cancelled context")
		}
	})

	t.Run("connection-closed", func(t *testing.T) {
		c := connect(t)
		a := newAttacher(c, io.Discard, io.Discard)
		a.sessionID = "s1"
		done := make(chan any, 1)
		go func() {
			res, _ := a.handlePermission(context.Background(), mustJSON(hostapi.WirePermissionRequest{
				SessionID: "s1", RequestID: "r1", CallID: "c1", ToolName: "bash", Summary: "ls",
			}))
			done <- res
		}()
		// The question is on screen (queued for the loop) before the connection dies.
		deadline := time.Now().Add(3 * time.Second)
		for {
			a.mu.Lock()
			queued := len(a.permQueue)
			a.mu.Unlock()
			if queued == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the permission question never reached the queue")
			}
			time.Sleep(2 * time.Millisecond)
		}
		_ = c.Close()
		select {
		case res := <-done:
			if resp := res.(hostclient.PermissionResponse); resp.Allow {
				t.Fatalf("a dead connection approved the tool: %+v", resp)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("handlePermission hung after the connection closed")
		}
	})
}

// TestAttachAskFailsClosed covers the question tool's seam: the line client has
// no interactive question UI, so it answers ask.request with a JSON-RPC error.
// The host's Prompter returns an error (the tool gets a readable failure), the
// run still finishes, and attach neither hangs nor fabricates an answer.
func TestAttachAskFailsClosed(t *testing.T) {
	factory := &fakeFactory{}
	factory.script = func(h *fakeHost, ctx context.Context, _ agenthost.SubmitRequest) {
		h.emit(agenthost.RunStarted{RunID: "run-1", Prompt: "ask me"})
		_, err := h.askOperator(ctx, "which option?")
		reply := "question answered"
		if err != nil {
			reply = "question failed: " + err.Error()
		}
		h.emitTurn("run-1", reply)
	}
	f := startTestHost(t, factory)

	out, errOut := &syncBuffer{}, &syncBuffer{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		Attach(AttachOptions{Dir: f.Dir}, strings.NewReader("ask me\n/exit\n"), out, errOut)
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatalf("attach hung on an ask.request; stdout=%q stderr=%q", out.String(), errOut.String())
	}
	stdout := out.String()
	if !strings.Contains(stdout, "question failed:") {
		t.Fatalf("the ask did not fail closed: %q", stdout)
	}
	if strings.Contains(stdout, "question answered") {
		t.Fatalf("attach fabricated an answer to ask.request: %q", stdout)
	}
	calls, askErr := factory.latest().askOutcome()
	if calls != 1 {
		t.Fatalf("prompter asked %d times, want 1", calls)
	}
	if askErr == nil {
		t.Fatal("prompter.Ask returned no error; an unanswered ask must fail")
	}
	if strings.Contains(stdout, "pigo attach:") {
		t.Fatalf("the ask failure was reported as a transport error: %q", stdout)
	}
}

// assertNoPersistentTrust fails when the trust store under the fixture's private
// PIGO_HOME holds a persisted decision for a directory: a permission answer
// (even "always") is session-scoped and must never write trust.json.
func assertNoPersistentTrust(t *testing.T, tool string) {
	t.Helper()
	if data, ok := readTrustStore(t); ok && strings.Contains(string(data), tool) {
		t.Fatalf("trust store recorded a persisted decision after a session permission: %s", data)
	}
}

// TestPermissionQuestionBuffersLiveDelta pins §4.7 rendering: a text.delta that
// arrives while a permission question is on screen must not be appended onto the
// question line nor printed before the operator answered. It is buffered and
// flushed, in order, on its own line once the question is answered.
func TestPermissionQuestionBuffersLiveDelta(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-perm-buffer"
	promptConn := make(chan *scriptedConn, 1)
	h.on(hostapi.MethodSessionResume, func(c *scriptedConn, f scriptedFrame) {
		c.respond(f, scriptedResume(sessionID, t.TempDir(), hostapi.RoleOwner))
	})
	h.on(hostapi.MethodSessionPrompt, func(c *scriptedConn, f scriptedFrame) {
		c.respond(f, hostapi.WireSubmitResult{State: hostapi.SubmitStateStarted, RunID: "r1"})
		c.serverRequest("srv-perm-1", hostapi.MethodPermissionRequest, hostapi.WirePermissionRequest{
			SessionID: sessionID, RequestID: "perm-1", CallID: "c1",
			ToolName: "write", Summary: "edit x", TimeoutMs: 60000,
		})
		select {
		case promptConn <- c:
		default:
		}
	})

	c := connectScriptedHost(t, dir, "attach-perm-buffer")
	out, errOut := &syncBuffer{}, &syncBuffer{}
	a := newAttacher(c, out, errOut)
	deltaSeen := make(chan struct{}, 1)
	c.OnEvent(func(ev hostapi.WireEvent) {
		if ev.Type == hostapi.EventTypeTextDelta {
			select {
			case deltaSeen <- struct{}{}:
			default:
			}
		}
	})
	pr, pw := io.Pipe()
	done, exited := runDirect(t, a, AttachOptions{SessionID: sessionID}, pr, pw, out, errOut)
	waitForOutput(t, out, "resumed "+sessionID)

	if _, err := io.WriteString(pw, "go\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	waitForOutput(t, out, "allow? [y]es / [a]lways / [N]o:")
	var conn *scriptedConn
	select {
	case conn = <-promptConn:
	case <-time.After(15 * time.Second):
		t.Fatal("no connection to the scripted host")
	}
	// Now that the question is on screen, a live delta arrives. The event
	// callback runs on the client's dispatcher after the attacher's renderer, so
	// once deltaSeen fires the buffering decision is already made.
	conn.pushEvent(wireEvent(sessionID, hostapi.EventTypeTextDelta, 1, hostapi.WireTextDeltaData{Delta: "LATE-DELTA"}))
	select {
	case <-deltaSeen:
	case <-time.After(15 * time.Second):
		t.Fatal("the live delta never reached the attacher")
	}
	if strings.Contains(out.String(), "LATE-DELTA") {
		t.Fatalf("a delta arrived while the permission question was on screen and was rendered: %q", out.String())
	}

	// Answer the question: the buffered delta flushes after the decision line.
	if _, err := io.WriteString(pw, "y\n"); err != nil {
		t.Fatalf("write answer: %v", err)
	}
	waitForOutput(t, out, "allowed once\nLATE-DELTA")

	// Settle the turn so the loop can process /exit.
	conn.pushEvent(wireEvent(sessionID, hostapi.EventTypeTurnEnd, 2, hostapi.WireTurnEndData{
		Message: hostapi.WireAssistantMessage{Role: "assistant", StopReason: "end_turn"},
	}))
	conn.pushEvent(wireEvent(sessionID, hostapi.EventTypeDone, 3, hostapi.WireDoneData{}))
	if _, err := io.WriteString(pw, "/exit\n"); err != nil {
		t.Fatalf("write exit: %v", err)
	}
	select {
	case code := <-done:
		<-exited
		if code != 0 {
			t.Fatalf("exit = %d, want 0 (%s)", code, errOut.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("attacher did not exit; output=%q stderr=%q", out.String(), errOut.String())
	}
}
