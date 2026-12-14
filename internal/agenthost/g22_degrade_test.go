package agenthost

// Tests for the interactive path's degradation and for the shutdown of live
// attachments (spec-tui-host-split §4.9 「降级阶梯」, §4.6 step 2, §9 G22):
//
//	① three cases that must not be confused: a tool that never asks for a
//	  session (a), a tool that asks and is told there is none (b), and a tool
//	  that has a session nobody attaches to (c). (c) waits the full d on
//	  purpose — that wait is the contract — while (a) and (b) have nothing to
//	  wait for at all;
//	③ a tool parked in Recv must be released by Close, which has to detach the
//	  attachments before it cancels anything;
//	④ a closing host answers ErrClosed, never ErrNoSuchCall;
//	⑤ by the time ToolEnd is published the attachment is already closed and
//	  unregistered, because the executor ends it before the end event.

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
)

// waitGoroutines polls until the goroutine count is back to base. The count is
// only a leak detector: the host's dispatcher is deliberately not joined by
// Close, so it may take a moment to exit, and a poll is what tells a slow exit
// from a leak.
func waitGoroutines(t *testing.T, base int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		n := runtime.NumGoroutine()
		if n <= base {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			buf = buf[:runtime.Stack(buf, true)]
			t.Fatalf("goroutines still running = %d, baseline %d\n%s", n, base, buf)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestG22_Degrade covers G22 ① (the three no-attachment cases), ③ (Close with a
// tool parked in Recv), ④ (AttachTool while closing) and ⑤ (the attachment is
// gone before ToolEnd).
func TestG22_Degrade(t *testing.T) {
	// ① (a) The ordinary tool: it never asks for a session at all.
	t.Run("① (a) a tool that never asks for a session runs with no wait at all", func(t *testing.T) {
		tool := &probeTool{name: "probe-plain"}
		tool.body = func(_ context.Context, _ string, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			if onUpdate != nil {
				onUpdate(textResult("halfway"))
			}
			return textResult("plain output"), nil
		}
		h, _ := newP7Host(t, tool, "call-a")
		rec := recordRun(h)
		startPrompt(t, h, "go")
		rec.waitDone(t)

		ends := rec.framesOf(func(ev Event) bool { _, ok := ev.(ToolEnd); return ok })
		if len(ends) != 1 {
			t.Fatalf("ToolEnd frames = %d, want 1", len(ends))
		}
		if got := ends[0].(ToolEnd); !got.OK || !strings.Contains(got.Result, "plain output") {
			t.Fatalf("ToolEnd = %+v, want the tool's complete text", got)
		}
		// A tool that never looked for a session has nothing to wait for and
		// nothing to leave behind.
		h.attachmentMu.Lock()
		left := len(h.attachments)
		h.attachmentMu.Unlock()
		if left != 0 {
			t.Fatalf("len(h.attachments) = %d after the run, want 0", left)
		}
	})

	// ① (b) The tool asks, and is told there is no session: the normal path, not
	// an error. Three routes lead there, and all three must be panic-free.
	t.Run("① (b) a tool told there is no session takes the non-interactive path at once", func(t *testing.T) {
		cases := []struct {
			name  string
			setup func(rc *agenttool.BatchConfig) agentcore.EmitFunc
		}{
			{
				name: "OnToolCall not wired",
				setup: func(rc *agenttool.BatchConfig) agentcore.EmitFunc {
					rc.ToolExecutorConfig.OnToolCall = nil
					return func(context.Context, agentcore.AgentEvent) error { return nil }
				},
			},
			{
				name: "no emitter, so nothing is registered",
				setup: func(rc *agenttool.BatchConfig) agentcore.EmitFunc {
					// ExecuteToolCalls(ctx, cfg, calls, nil) is a real path (tests,
					// batch drivers): the host never hears about the call, so it
					// must not be registered either.
					return nil
				},
			},
			{
				name: "registration declines (a closing host)",
				setup: func(rc *agenttool.BatchConfig) agentcore.EmitFunc {
					rc.ToolExecutorConfig.OnToolCall = func(agentcore.AgentToolCall) agentcore.ToolCallAttachment { return nil }
					return func(context.Context, agentcore.AgentEvent) error { return nil }
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sawSession := make(chan bool, 1)
				tool := &probeTool{name: "probe-nosession"}
				tool.body = func(ctx context.Context, _ string, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
					// The rule under test: with no session the tool must not touch
					// one. Not panicking here IS the assertion — and the tool
					// returns its normal result rather than waiting for anyone.
					_, ok := agentcore.ToolSessionFromContext(ctx)
					sawSession <- ok
					return textResult("non-interactive"), nil
				}
				h, _ := newP7Host(t, tool, "call-b")
				_, rc := h.buildConfig(h.binding)
				emit := tc.setup(&rc.Batch)
				rc.Batch.ForceSequential = true

				calls := []agentcore.AgentToolCall{{
					ID:        "call-b",
					Name:      tool.name,
					Arguments: json.RawMessage(`{"description":"tool-interaction probe"}`),
				}}
				msgs, _ := agenttool.ExecuteToolCalls(context.Background(), rc.Batch, calls, emit)

				if ok := <-sawSession; ok {
					t.Fatal("the tool found a ToolSession although no attachment was registered")
				}
				if len(msgs) != 1 || msgs[0].IsError {
					t.Fatalf("results = %+v, want one successful result", msgs)
				}
				if got := agentcore.ContentToText(msgs[0].Content); !strings.Contains(got, "non-interactive") {
					t.Fatalf("result text = %q, want the tool's non-interactive text", got)
				}
				h.attachmentMu.Lock()
				left := len(h.attachments)
				h.attachmentMu.Unlock()
				if left != 0 {
					t.Fatalf("len(h.attachments) = %d, want 0", left)
				}
			})
		}
	})

	// ① (c) The tool has a session and nobody attaches: the wait is the contract.
	t.Run("① (c) a tool with a session nobody attaches to waits the full d, then degrades", func(t *testing.T) {
		const d = 60 * time.Millisecond

		waited := make(chan bool, 1)
		elapsed := make(chan time.Duration, 1)
		tool := &probeTool{name: "probe-waiting"}
		tool.body = func(ctx context.Context, _ string, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			s, ok := agentcore.ToolSessionFromContext(ctx)
			if !ok {
				return textResult("no session registered"), nil
			}
			start := time.Now()
			attached := s.WaitAttached(ctx, d)
			elapsed <- time.Since(start)
			waited <- attached
			if attached {
				return textResult("interactive"), nil
			}
			return textResult("non-interactive result"), nil
		}
		h, _ := newP7Host(t, tool, "call-c")
		rec := recordRun(h)
		startPrompt(t, h, "go")

		if attached := <-waited; attached {
			t.Fatal("WaitAttached reported an attachment although no front-end ever attached")
		}
		// Lower bound only: the wait is part of the contract, and an immediate
		// degradation would be below d. No upper bound — a slow machine is not a
		// failure, and a wait that never ends is caught by -timeout.
		if got := <-elapsed; got < d {
			t.Fatalf("WaitAttached returned after %v, want at least d (%v)", got, d)
		}
		rec.waitDone(t)

		ends := rec.framesOf(func(ev Event) bool { _, ok := ev.(ToolEnd); return ok })
		if len(ends) != 1 {
			t.Fatalf("ToolEnd frames = %d, want 1", len(ends))
		}
		if got := ends[0].(ToolEnd); !got.OK || !strings.Contains(got.Result, "non-interactive result") {
			t.Fatalf("ToolEnd = %+v, want the complete non-interactive result", got)
		}
	})

	// ③ Close while a tool is parked in Recv.
	t.Run("③ Close releases a tool parked in Recv, closes Views and leaks nothing", func(t *testing.T) {
		base := runtime.NumGoroutine()

		recvEntered := make(chan struct{})
		recvErr := make(chan error, 1)
		sessionCh := make(chan agentcore.ToolSession, 1)
		tool := &probeTool{name: "probe-parked"}
		tool.body = func(ctx context.Context, _ string, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			s, ok := agentcore.ToolSessionFromContext(ctx)
			if !ok {
				return textResult("no session registered"), nil
			}
			sessionCh <- s
			if !s.WaitAttached(ctx, 5*time.Second) {
				return textResult("nobody attached"), nil
			}
			close(recvEntered)
			// Parked with the run's own context: Close must wake this through the
			// attachment, not through a cancellation it happens to reach.
			in, err := s.Recv(ctx)
			if err != nil {
				recvErr <- err
				return textResult("released: " + err.Error()), nil
			}
			recvErr <- nil
			return textResult("input: " + in.Kind), nil
		}
		h, _ := newP7Host(t, tool, "call-parked")

		attached := make(chan ToolAttachment, 1)
		rec := recordRun(h)
		rec.onStart = func(ts ToolStart) {
			att, err := h.AttachTool(ts.ID)
			if err != nil {
				return
			}
			attached <- att
		}

		startPrompt(t, h, "go")
		var att ToolAttachment
		select {
		case att = <-attached:
		case <-time.After(15 * time.Second):
			t.Fatal("no attachment: the ToolStart frame never arrived")
		}
		var session agentcore.ToolSession
		select {
		case session = <-sessionCh:
		case <-time.After(15 * time.Second):
			t.Fatal("the tool never claimed its session")
		}
		select {
		case <-recvEntered:
		case <-time.After(15 * time.Second):
			t.Fatal("the tool never reached Recv")
		}
		// Let the tool actually park inside Recv before Close is called.
		time.Sleep(20 * time.Millisecond)

		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := h.Close(closeCtx); err != nil {
			t.Fatalf("Close with a tool parked in Recv: %v", err)
		}
		if closeCtx.Err() != nil {
			t.Fatalf("Close used up its whole budget: %v", closeCtx.Err())
		}
		if err := <-recvErr; !errors.Is(err, agentcore.ErrDetached) {
			t.Fatalf("Recv returned %v, want ErrDetached", err)
		}
		if !viewsClosed(att.Views) {
			t.Fatal("Views is still open after Close")
		}
		if !closedNow(session.Detached()) {
			t.Fatal("the tool's Detached() signal is still open after Close")
		}
		// Detaching again after Close is a no-op, not a second close.
		att.Detach()
		att.Detach()

		// Close ends the event stream, so the reader finishes without a Done frame:
		// the finalizer's drainer competes for the buffered frames.
		<-rec.closed
		// Nothing may be left behind: the run goroutine, the pump and the
		// front-end reader all finish once Close is done.
		waitGoroutines(t, base)
	})

	// ④ A closing host answers ErrClosed — always before ErrNoSuchCall.
	t.Run("④ AttachTool on a closing host answers ErrClosed", func(t *testing.T) {
		h := newBrokerHost()
		tca := registerAttachment(t, h, "call-1")

		// The closing flag is what the finalizer sets in step 1a; setting it here
		// is the same state without racing the sweep.
		h.stateMu.Lock()
		h.closing = true
		h.stateMu.Unlock()

		if _, err := h.AttachTool("call-1"); !errors.Is(err, ErrClosed) {
			t.Fatalf("AttachTool on a live call while closing returned %v, want ErrClosed", err)
		}
		if _, err := h.AttachTool("no-such-call"); !errors.Is(err, ErrClosed) {
			t.Fatalf("AttachTool on an unknown call while closing returned %v, want ErrClosed (closing wins)", err)
		}
		tca.End()

		// And a host that really closed says the same thing.
		tool := &probeTool{name: "probe-closed"}
		tool.body = func(context.Context, string, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			return textResult("ok"), nil
		}
		real, _ := newP7Host(t, tool, "call-closed")
		if err := real.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := real.AttachTool("call-closed"); !errors.Is(err, ErrClosed) {
			t.Fatalf("AttachTool after Close returned %v, want ErrClosed", err)
		}
	})

	// ⑤ The attachment is closed before ToolEnd is published.
	t.Run("⑤ the attachment is closed and unregistered before ToolEnd", func(t *testing.T) {
		sessionCh := make(chan agentcore.ToolSession, 1)
		var (
			mu      sync.Mutex
			current ToolAttachment
			session agentcore.ToolSession
		)
		tool := &probeTool{name: "probe-order"}
		tool.body = func(ctx context.Context, _ string, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			s, ok := agentcore.ToolSessionFromContext(ctx)
			if !ok {
				return textResult("no session registered"), nil
			}
			mu.Lock()
			session = s
			mu.Unlock()
			sessionCh <- s
			// Wait for the front-end: a tool that returns before ToolStart has been
			// handled would have ended before anyone could attach, and then this
			// test would be checking an attachment nobody ever held.
			if !s.WaitAttached(ctx, 5*time.Second) {
				return textResult("nobody attached"), nil
			}
			s.Send(agentcore.ToolView{Text: "working"})
			return textResult("finished"), nil
		}
		h, _ := newP7Host(t, tool, "call-order")
		endChecked := make(chan error, 1)
		rec := recordRun(h)
		rec.onStart = func(ts ToolStart) {
			att, err := h.AttachTool(ts.ID)
			if err != nil {
				return
			}
			mu.Lock()
			current = att
			mu.Unlock()
		}
		rec.onEnd = func(te ToolEnd) {
			// Inside the ToolEnd frame: the executor ended the attachment before
			// it published this event, so the front-end's two signals are already
			// fired and the call can no longer be attached.
			mu.Lock()
			att := current
			s := session
			mu.Unlock()
			if att.Views == nil {
				endChecked <- errors.New("no attachment was recorded")
				return
			}
			if !viewsClosed(att.Views) {
				endChecked <- errors.New("Views was still open when ToolEnd arrived")
				return
			}
			if s != nil && !closedNow(s.Detached()) {
				endChecked <- errors.New("the tool's Detached() signal was still open when ToolEnd arrived")
				return
			}
			if _, err := h.AttachTool(te.ID); !errors.Is(err, ErrNoSuchCall) {
				endChecked <- errors.New("AttachTool on ToolEnd returned " + err.Error() + ", want ErrNoSuchCall")
				return
			}
			endChecked <- nil
		}

		startPrompt(t, h, "go")
		select {
		case <-sessionCh:
		case <-time.After(15 * time.Second):
			t.Fatal("the tool never claimed its session")
		}
		rec.waitDone(t)
		select {
		case err := <-endChecked:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("no ToolEnd frame arrived")
		}
	})
}

// viewsClosed reports whether ch is closed, draining any buffered frames on the
// way: a closed channel with frames still in it answers with those frames first.
// An open channel with nothing buffered means "not closed yet".
func viewsClosed(ch <-chan ToolViewFrame) bool {
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return true
			}
		default:
			return false
		}
	}
}
