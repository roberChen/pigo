package agenthost

// Tests for the tool-interaction broker (spec-tui-host-split §4.9, §9 G21):
// the attachment table, the conflating slot, the close protocol and the generic
// onUpdate bridge.
//
// These run against a host that holds nothing but the attachment table. Nothing
// in the broker reads session state, so an empty host exercises exactly the
// production path (AttachTool, ToolSession.Send/Recv/WaitAttached, OnUpdate,
// End) without assembling a session, a store or a provider — and without any
// wall-clock coupling to a run.
//
// The tool's view Kind is fabricated on purpose: the host must never read it,
// which the first subtest proves by driving the whole surface twice, once with
// "alpha" and once with "beta", and comparing what both sides observed.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// newBrokerHost builds the smallest host the broker needs: the attachment table
// and the locks around it.
func newBrokerHost() *agentHost {
	return &agentHost{attachments: make(map[string]*attachment)}
}

// registerAttachment is the executor's registration step, returning the handle
// the executor would hold.
func registerAttachment(t *testing.T, h *agentHost, callID string) *toolCallAttachment {
	t.Helper()
	raw := h.newToolCallAttachment(agentcore.AgentToolCall{ID: callID})
	if raw == nil {
		t.Fatalf("newToolCallAttachment(%q) returned a nil attachment for an open host", callID)
	}
	tca, ok := raw.(*toolCallAttachment)
	if !ok {
		t.Fatalf("newToolCallAttachment(%q) returned %T, want *toolCallAttachment", callID, raw)
	}
	return tca
}

// claimSession takes the tool-side session out of the attachment's wrapped
// context, the way a tool does.
func claimSession(t *testing.T, tca *toolCallAttachment) agentcore.ToolSession {
	t.Helper()
	s, ok := agentcore.ToolSessionFromContext(tca.Wrap(context.Background()))
	if !ok {
		t.Fatal("Wrap did not install a ToolSession in the context")
	}
	return s
}

// readFrame takes the next frame, failing the test rather than hanging if none
// arrives.
func readFrame(t *testing.T, views <-chan ToolViewFrame) ToolViewFrame {
	t.Helper()
	select {
	case f, ok := <-views:
		if !ok {
			t.Fatal("Views was closed while a frame was expected")
		}
		return f
	case <-time.After(5 * time.Second):
		t.Fatal("no frame arrived on Views")
	}
	return ToolViewFrame{}
}

// noFrame reports whether the slot is empty right now. It is non-blocking on
// purpose: Send writes the slot synchronously, so "nothing is there" is a fact
// the caller can read the instant Send returns.
func noFrame(t *testing.T, views <-chan ToolViewFrame) bool {
	t.Helper()
	select {
	case f, ok := <-views:
		if !ok {
			t.Fatal("Views is closed")
		}
		t.Fatalf("unexpected frame on Views: %+v", f)
		return false
	default:
		return true
	}
}

// closedNow reports whether ch is closed, without blocking.
func closedNow(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// toolKindCase drives the whole interaction surface with one fabricated view
// Kind and returns what the front-end and the tool observed. Two runs with
// different kinds must produce identical traces: any branch that read Kind would
// make them differ.
func toolKindCase(t *testing.T, kind string) []string {
	t.Helper()
	h := newBrokerHost()
	tca := registerAttachment(t, h, "call-1")
	session := claimSession(t, tca)

	var trace []string
	add := func(format string, args ...any) {
		trace = append(trace, fmt.Sprintf(format, args...))
	}

	// ① Nobody is attached yet: Recv answers ErrDetached at once. The one-hour
	// deadline is the assertion — an implementation that blocked until ctx ended
	// would sit here until the test binary's -timeout, not pass.
	recvCtx, cancel := context.WithTimeout(context.Background(), time.Hour)
	_, err := session.Recv(recvCtx)
	cancel()
	add("recv-before-attach:detached=%t", errors.Is(err, agentcore.ErrDetached))

	// Send has no error path and always writes the slot, attached or not, so the
	// frame produced before the front-end arrived is waiting for it.
	payload := []byte{0x00, 0x1b, 0xff}
	session.Send(agentcore.ToolView{Kind: kind, Text: "before-attach", Data: payload})

	// ②
	front, err := h.AttachTool("call-1")
	if err != nil {
		t.Fatalf("AttachTool after registering the call: %v", err)
	}
	add("attached:%t", session.Attached())
	frame := readFrame(t, front.Views)
	if frame.View.Kind != kind {
		t.Fatalf("frame carried Kind %q, want the tool's %q", frame.View.Kind, kind)
	}
	if got, ok := frame.View.Data.([]byte); !ok || len(got) != len(payload) || got[2] != 0xff {
		t.Fatalf("View.Data came back as %#v, want the tool's own bytes", frame.View.Data)
	}
	add("frame:seq=%d,text=%s", frame.Seq, frame.View.Text)

	// ③
	front.Send(agentcore.ToolInput{Kind: "key", Data: []byte{0x03}})
	inCtx, inCancel := context.WithTimeout(context.Background(), time.Hour)
	in, err := session.Recv(inCtx)
	inCancel()
	if err != nil {
		t.Fatalf("Recv after the front-end sent an input: %v", err)
	}
	data, ok := in.Data.([]byte)
	if !ok || len(data) != 1 || data[0] != 0x03 {
		t.Fatalf("Recv returned Data %#v, want the raw byte 0x03", in.Data)
	}
	add("input:%s:%x", in.Kind, data)

	// ④
	front.Detach()
	add("send-after-detach:detached=%t", errors.Is(front.Send(agentcore.ToolInput{Kind: "key"}), ErrDetached))
	session.Send(agentcore.ToolView{Kind: kind, Text: "after-detach"}) // no-op, no panic, no error to check
	_, err = session.Recv(inCtx)
	add("recv-after-detach:detached=%t", errors.Is(err, agentcore.ErrDetached))
	add("views-closed:%t", !openNow(front.Views))
	add("detached-closed:%t", closedNow(session.Detached()))
	return trace
}

// openNow reports whether a receive on ch would succeed (or block), i.e. whether
// the channel is still open. A closed channel answers immediately with ok=false.
func openNow(ch <-chan ToolViewFrame) bool {
	select {
	case _, ok := <-ch:
		return ok
	default:
		return true
	}
}

// TestG21_Interact covers G21 ①–⑥ and ⑧ of the tool-interaction surface.
func TestG21_Interact(t *testing.T) {
	t.Run("framework independence: two fabricated kinds behave identically", func(t *testing.T) {
		alpha := toolKindCase(t, "alpha")
		beta := toolKindCase(t, "beta")
		if len(alpha) != len(beta) {
			t.Fatalf("trace lengths differ: alpha=%v beta=%v", alpha, beta)
		}
		for i := range alpha {
			if alpha[i] != beta[i] {
				t.Errorf("observation %d differs by Kind: alpha=%q beta=%q", i, alpha[i], beta[i])
			}
		}
	})

	// ① The absent front-end: Recv answers at once, Send is harmless.
	t.Run("① no attachment: Recv answers ErrDetached at once, Send is a no-op", func(t *testing.T) {
		h := newBrokerHost()
		tca := registerAttachment(t, h, "call-1")
		session := claimSession(t, tca)

		if session.Attached() {
			t.Fatal("Attached() is true before any front-end attached")
		}
		// The one-hour deadline is the assertion: blocking until ctx ended would
		// hang this test until -timeout instead of passing.
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		start := time.Now()
		if _, err := session.Recv(ctx); !errors.Is(err, agentcore.ErrDetached) {
			t.Fatalf("Recv with no attachment returned %v, want ErrDetached", err)
		}
		if ctx.Err() != nil {
			t.Fatalf("Recv waited out the context (%v): it must answer ErrDetached immediately", ctx.Err())
		}
		if elapsed := time.Since(start); elapsed > time.Minute {
			t.Fatalf("Recv blocked for %v before answering ErrDetached", elapsed)
		}
		// Send has no error to check, must not block, and must not panic — it just
		// writes the slot nobody is reading.
		session.Send(agentcore.ToolView{Kind: "alpha", Text: "nobody is listening"})
	})

	// ② The conflating slot: capacity one, newest wins, host-assigned Seq.
	t.Run("② Views conflates: newest frame wins, Seq is host-assigned and increasing", func(t *testing.T) {
		h := newBrokerHost()
		tca := registerAttachment(t, h, "call-1")
		session := claimSession(t, tca)
		front, err := h.AttachTool("call-1")
		if err != nil {
			t.Fatalf("AttachTool: %v", err)
		}
		defer front.Detach()

		// 100 frames with nobody reading: only the newest survives.
		for i := 1; i <= 100; i++ {
			session.Send(agentcore.ToolView{Text: fmt.Sprintf("v%03d", i)})
		}
		first := readFrame(t, front.Views)
		if first.View.Text != "v100" {
			t.Fatalf("frame after 100 sends = %q, want the newest (v100)", first.View.Text)
		}
		if first.Seq != 100 {
			t.Fatalf("Seq after 100 sends = %d, want 100: the host numbers every frame it publishes", first.Seq)
		}
		if !noFrame(t, front.Views) {
			t.Fatal("the conflating slot held more than one frame")
		}

		// Read after each send: every frame is delivered, and Seq only climbs.
		prev := first.Seq
		for i := 0; i < 5; i++ {
			session.Send(agentcore.ToolView{Text: fmt.Sprintf("read-%d", i)})
			f := readFrame(t, front.Views)
			if f.Seq <= prev {
				t.Fatalf("Seq went %d → %d: it must increase strictly", prev, f.Seq)
			}
			prev = f.Seq
		}
	})

	// ③ The channel is in-process: a []byte payload arrives as the same bytes.
	t.Run("③ Recv delivers Data verbatim, and views stay JSON-serializable", func(t *testing.T) {
		h := newBrokerHost()
		tca := registerAttachment(t, h, "call-1")
		session := claimSession(t, tca)
		front, err := h.AttachTool("call-1")
		if err != nil {
			t.Fatalf("AttachTool: %v", err)
		}
		defer front.Detach()

		want := []byte{0x1b, '[', 'A', 0x03}
		if err := front.Send(agentcore.ToolInput{Kind: "key", Data: want}); err != nil {
			t.Fatalf("Send: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		in, err := session.Recv(ctx)
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		if in.Kind != "key" {
			t.Fatalf("Recv Kind = %q, want %q", in.Kind, "key")
		}
		got, ok := in.Data.([]byte)
		if !ok {
			t.Fatalf("Recv Data is %T, want the raw []byte (not a base64 string)", in.Data)
		}
		if string(got) != string(want) {
			t.Fatalf("Recv Data = % x, want % x", got, want)
		}

		// JSON-serializability is only about a future cross-process encoding; the
		// in-process path above never encodes anything. A []byte marshals as base64.
		encoded, err := json.Marshal(agentcore.ToolView{Kind: "nope", Text: "hi", Data: want})
		if err != nil {
			t.Fatalf("json.Marshal(ToolView): %v", err)
		}
		if !json.Valid(encoded) {
			t.Fatalf("json.Marshal(ToolView) produced invalid JSON: %s", encoded)
		}
		if !strings.Contains(string(encoded), `"G1tBAw=="`) {
			t.Errorf("json.Marshal(ToolView) = %s, want the []byte as base64", encoded)
		}
		encodedInput, err := json.Marshal(agentcore.ToolInput{Kind: "key", Data: want})
		if err != nil {
			t.Fatalf("json.Marshal(ToolInput): %v", err)
		}
		if !json.Valid(encodedInput) {
			t.Fatalf("json.Marshal(ToolInput) produced invalid JSON: %s", encodedInput)
		}
	})

	// ④ Detach: the post-detach semantics and the concurrent close protocol.
	t.Run("④ Detach closes once and every later call answers detached", func(t *testing.T) {
		h := newBrokerHost()
		tca := registerAttachment(t, h, "call-1")
		session := claimSession(t, tca)
		front, err := h.AttachTool("call-1")
		if err != nil {
			t.Fatalf("AttachTool: %v", err)
		}

		front.Detach()

		if err := front.Send(agentcore.ToolInput{Kind: "key", Data: []byte("x")}); !errors.Is(err, ErrDetached) {
			t.Fatalf("ToolAttachment.Send after Detach returned %v, want ErrDetached", err)
		}
		// ToolSession.Send has no return value: it must be a silent no-op, not a
		// panic on a closed channel.
		for i := 0; i < 100; i++ {
			session.Send(agentcore.ToolView{Kind: "alpha", Text: fmt.Sprintf("late-%d", i)})
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		if _, err := session.Recv(ctx); !errors.Is(err, agentcore.ErrDetached) {
			t.Fatalf("Recv after Detach returned %v, want ErrDetached", err)
		}
		if _, ok := <-front.Views; ok {
			t.Fatal("Views was still open after Detach returned")
		}
		if !closedNow(session.Detached()) {
			t.Fatal("Detached() was still open after Detach returned")
		}
	})

	t.Run("④ concurrent Detach ×3 and End close each channel exactly once", func(t *testing.T) {
		h := newBrokerHost()
		tca := registerAttachment(t, h, "call-1")
		session := claimSession(t, tca)
		front, err := h.AttachTool("call-1")
		if err != nil {
			t.Fatalf("AttachTool: %v", err)
		}

		var wg sync.WaitGroup
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				front.Detach()
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			tca.End()
		}()
		wg.Wait()

		// A second close would have panicked in the goroutines above; these two
		// checks prove both channels really are closed, not merely flagged.
		if _, ok := <-front.Views; ok {
			t.Fatal("Views was still open after the concurrent close")
		}
		if !closedNow(session.Detached()) {
			t.Fatal("Detached() was still open after the concurrent close")
		}
		// Sending after the close is a no-op on both ends, however many times.
		for i := 0; i < 100; i++ {
			session.Send(agentcore.ToolView{Kind: "beta", Text: "after-close"})
			if err := front.Send(agentcore.ToolInput{Kind: "key"}); !errors.Is(err, ErrDetached) {
				t.Fatalf("Send after the concurrent close returned %v, want ErrDetached", err)
			}
		}
	})

	// ⑤ Attach rules: one attachment per call, gone once the call ends.
	t.Run("⑤ duplicate attach, ended call, and the attach/end race", func(t *testing.T) {
		h := newBrokerHost()
		tca := registerAttachment(t, h, "call-1")
		front, err := h.AttachTool("call-1")
		if err != nil {
			t.Fatalf("AttachTool: %v", err)
		}
		if _, err := h.AttachTool("call-1"); !errors.Is(err, ErrAttached) {
			t.Fatalf("second AttachTool returned %v, want ErrAttached", err)
		}
		if _, err := h.AttachTool("no-such-call"); !errors.Is(err, ErrNoSuchCall) {
			t.Fatalf("AttachTool for an unknown call returned %v, want ErrNoSuchCall", err)
		}
		// Detaching does not make the call attachable again: the tool may already
		// be winding down on Detached(), and a second lifetime would be a second
		// tool.
		front.Detach()
		if _, err := h.AttachTool("call-1"); !errors.Is(err, ErrAttached) {
			t.Fatalf("AttachTool after Detach returned %v, want ErrAttached", err)
		}

		// Once the call ends the attachment is gone altogether.
		tca.End()
		if _, err := h.AttachTool("call-1"); !errors.Is(err, ErrNoSuchCall) {
			t.Fatalf("AttachTool after End returned %v, want ErrNoSuchCall", err)
		}
	})

	t.Run("⑤ AttachTool racing End never leaves an attachment nobody closes", func(t *testing.T) {
		// One thousand iterations under -race: every outcome must be either "no
		// such call" or an attachment that is closed the moment both sides are
		// done. "Attached but never closed" is the failure this guards.
		for i := 0; i < 1000; i++ {
			h := newBrokerHost()
			tca := registerAttachment(t, h, "call-1")

			var wg sync.WaitGroup
			var (
				front  ToolAttachment
				attErr error
			)
			wg.Add(2)
			go func() {
				defer wg.Done()
				front, attErr = h.AttachTool("call-1")
			}()
			go func() {
				defer wg.Done()
				tca.End()
			}()
			wg.Wait()

			if attErr != nil && !errors.Is(attErr, ErrNoSuchCall) {
				t.Fatalf("iteration %d: AttachTool returned %v, want nil or ErrNoSuchCall", i, attErr)
			}
			if attErr == nil {
				// Attached, so the attachment must have been closed by End.
				if _, ok := <-front.Views; ok {
					t.Fatalf("iteration %d: attached successfully but Views is still open", i)
				}
				if !closedNow(tca.att.detachedCh) {
					t.Fatalf("iteration %d: attached successfully but Detached() is still open", i)
				}
			}
		}
	})

	// ⑥ The onUpdate bridge and the conflating slot it writes into.
	t.Run("⑥ onUpdate bridges partials as text, conflating overwrites", func(t *testing.T) {
		t.Run("with a barrier every partial becomes a frame", func(t *testing.T) {
			h := newBrokerHost()
			tca := registerAttachment(t, h, "call-1")
			front, err := h.AttachTool("call-1")
			if err != nil {
				t.Fatalf("AttachTool: %v", err)
			}
			defer front.Detach()

			for i := 1; i <= 3; i++ {
				tca.OnUpdate(textResult(fmt.Sprintf("partial-%d", i)))
				f := readFrame(t, front.Views)
				if f.View.Kind != "" {
					t.Fatalf("bridged frame Kind = %q, want the empty fallback kind", f.View.Kind)
				}
				if f.View.Text != fmt.Sprintf("partial-%d", i) {
					t.Fatalf("frame %d text = %q, want partial-%d", i, f.View.Text, i)
				}
				if f.Seq != uint64(i) {
					t.Fatalf("frame %d Seq = %d, want %d", i, f.Seq, i)
				}
			}
		})

		t.Run("without a barrier only the newest partial survives", func(t *testing.T) {
			h := newBrokerHost()
			tca := registerAttachment(t, h, "call-1")
			front, err := h.AttachTool("call-1")
			if err != nil {
				t.Fatalf("AttachTool: %v", err)
			}
			defer front.Detach()

			for i := 1; i <= 3; i++ {
				tca.OnUpdate(textResult(fmt.Sprintf("partial-%d", i)))
			}
			f := readFrame(t, front.Views)
			if f.View.Text != "partial-3" {
				t.Fatalf("frame text = %q, want the third partial (the slot conflates)", f.View.Text)
			}
			if f.Seq != 3 {
				t.Fatalf("frame Seq = %d, want 3 (the newest frame carries the newest number)", f.Seq)
			}
			if !noFrame(t, front.Views) {
				t.Fatal("a conflating slot must hold exactly one frame, not one per partial")
			}
		})

		t.Run("a tool that claimed the session is not bridged", func(t *testing.T) {
			h := newBrokerHost()
			tca := registerAttachment(t, h, "call-1")
			session := claimSession(t, tca) // looking the session up does not claim it
			front, err := h.AttachTool("call-1")
			if err != nil {
				t.Fatalf("AttachTool: %v", err)
			}
			defer front.Detach()

			if tca.holder.Claimed() {
				t.Fatal("merely looking up the session must not report it claimed")
			}
			// Three of the tool's own frames and three bridged partials: the
			// front-end must see the tool's three and nothing doubled.
			for i := 1; i <= 3; i++ {
				session.Send(agentcore.ToolView{Text: fmt.Sprintf("own-%d", i)})
				if !tca.holder.Claimed() {
					t.Fatal("Send through the tool-side session must report the claim")
				}
				tca.OnUpdate(textResult(fmt.Sprintf("bridged-%d", i)))
				f := readFrame(t, front.Views)
				if f.View.Text != fmt.Sprintf("own-%d", i) {
					t.Fatalf("frame %d text = %q, want the tool's own own-%d (no bridge, no duplicate)", i, f.View.Text, i)
				}
				if f.Seq != uint64(i) {
					t.Fatalf("frame %d Seq = %d, want %d: bridged partials must not produce frames", i, f.Seq, i)
				}
			}
		})

		t.Run("probing then degrading still bridges later partials", func(t *testing.T) {
			h := newBrokerHost()
			tca := registerAttachment(t, h, "call-1")
			session := claimSession(t, tca)
			if session.WaitAttached(context.Background(), 5*time.Millisecond) {
				t.Fatal("WaitAttached reported an attachment before anyone attached")
			}
			// The tool probed and degraded: it never sent a view of its own, so
			// the host's generic bridge must still deliver its partials to a
			// front-end that attaches late.
			front, err := h.AttachTool("call-1")
			if err != nil {
				t.Fatalf("AttachTool: %v", err)
			}
			defer front.Detach()

			tca.OnUpdate(textResult("degraded-progress"))
			f := readFrame(t, front.Views)
			if f.View.Text != "degraded-progress" || f.View.Kind != "" {
				t.Fatalf("frame = %+v, want the bridged partial after a failed wait", f.View)
			}
		})

		t.Run("taking the session after the first update keeps that first frame", func(t *testing.T) {
			h := newBrokerHost()
			tca := registerAttachment(t, h, "call-1")
			front, err := h.AttachTool("call-1")
			if err != nil {
				t.Fatalf("AttachTool: %v", err)
			}
			defer front.Detach()

			// First partial before the tool looks for a session: bridged, so the
			// content is not lost.
			tca.OnUpdate(textResult("first"))
			f := readFrame(t, front.Views)
			if f.View.Text != "first" || f.View.Kind != "" {
				t.Fatalf("first frame = %+v, want the bridged partial", f.View)
			}

			// The tool claims the session, then publishes its own view and lets
			// another partial through: only the tool's frame may appear.
			session := claimSession(t, tca)
			session.Send(agentcore.ToolView{Text: "own"})
			tca.OnUpdate(textResult("second"))
			f = readFrame(t, front.Views)
			if f.View.Text != "own" || f.Seq != 2 {
				t.Fatalf("second frame = %+v, want the tool's own view at Seq 2", f.View)
			}
			if !noFrame(t, front.Views) {
				t.Fatal("the bridged partial was written after the tool claimed the session")
			}
		})
	})

	// ⑧ Send never blocks, even with nobody reading.
	t.Run("⑧ Send without a reader does not block", func(t *testing.T) {
		h := newBrokerHost()
		tca := registerAttachment(t, h, "call-1")
		session := claimSession(t, tca)

		// Nothing is attached and nobody reads: if Send could block, this single
		// goroutine would hang until -timeout rather than reach the check below.
		for i := 1; i <= 1000; i++ {
			session.Send(agentcore.ToolView{Kind: "alpha", Text: fmt.Sprintf("flood-%d", i)})
		}
		// Reaching here is the assertion; the slot still holds the newest frame.
		front, err := h.AttachTool("call-1")
		if err != nil {
			t.Fatalf("AttachTool: %v", err)
		}
		defer front.Detach()
		f := readFrame(t, front.Views)
		if f.View.Text != "flood-1000" || f.Seq != 1000 {
			t.Fatalf("frame after 1000 sends = %+v, want the last one (Seq 1000)", f)
		}
	})

	// WaitAttached's four rules, one subtest each.
	t.Run("WaitAttached rules", func(t *testing.T) {
		h := newBrokerHost()
		tca := registerAttachment(t, h, "call-1")
		session := claimSession(t, tca)

		// Rule 1: already attached answers true at once, even with d <= 0.
		if session.WaitAttached(context.Background(), 0) {
			t.Fatal("WaitAttached reported an attachment before anyone attached (d = 0)")
		}
		front, err := h.AttachTool("call-1")
		if err != nil {
			t.Fatalf("AttachTool: %v", err)
		}
		defer front.Detach()
		if !session.WaitAttached(context.Background(), 0) {
			t.Fatal("WaitAttached reported no attachment after one attached (d = 0)")
		}

		// Rule 3: an attach that arrives during the wait answers true.
		h2 := newBrokerHost()
		tca2 := registerAttachment(t, h2, "call-2")
		session2 := claimSession(t, tca2)
		go func() {
			time.Sleep(20 * time.Millisecond)
			if _, err := h2.AttachTool("call-2"); err != nil {
				return
			}
		}()
		if !session2.WaitAttached(context.Background(), 2*time.Second) {
			t.Fatal("WaitAttached timed out although a front-end attached during the wait")
		}

		// Rule 4: a detach during the wait answers false, however long d is.
		h3 := newBrokerHost()
		tca3 := registerAttachment(t, h3, "call-3")
		session3 := claimSession(t, tca3)
		go func() {
			time.Sleep(20 * time.Millisecond)
			tca3.End()
		}()
		if session3.WaitAttached(context.Background(), time.Hour) {
			t.Fatal("WaitAttached reported an attachment after the call ended")
		}
	})
}

// textResult is the partial a tool would report through onUpdate.
func textResult(text string) agentcore.AgentToolResult {
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(text)}}
}

// TestG21_DuplicateCallIDKeepsLiveAttachment pins the duplicate-id guard:
// repeating a live tool-call id must not silently retire the attachment that is
// still serving the first call. Once the first call ends, the id can be reused.
func TestG21_DuplicateCallIDKeepsLiveAttachment(t *testing.T) {
	h := newBrokerHost()
	first := registerAttachment(t, h, "dup")
	if second := h.newToolCallAttachment(agentcore.AgentToolCall{ID: "dup"}); second != nil {
		t.Fatalf("duplicate live id returned %T, want nil so the live attachment survives", second)
	}
	if got := h.attachments["dup"]; got != first.att {
		t.Fatalf("attachments[dup] = %p, want the original live attachment %p", got, first.att)
	}
	first.End()
	if _, ok := h.attachments["dup"]; ok {
		t.Fatal("ending the original call left a stale duplicate entry")
	}
	third := registerAttachment(t, h, "dup")
	third.End()
}
