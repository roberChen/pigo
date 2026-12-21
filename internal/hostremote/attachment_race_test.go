package hostremote

// Regression tests for the attachment push/finish race (defect: "send on closed
// channel"), spec-host-standard-interface §4.8, TC-TUI-017:
//
//   - remoteAttachment.push and remoteAttachment.finish are mutually exclusive.
//     A tool.view routed by the hostclient's dispatcher goroutine while the
//     front-end detaches (or the call ends, or Host.Close tears everything down)
//     must never send on the closed Views channel, must never close Views twice,
//     must never deliver a frame after the close, and a push after the
//     attachment is done must be a silent drop.
//   - The conflating slot (newest wins) and the viewSeq dedupe are unchanged
//     under concurrency: delivered frames carry strictly increasing sequences.
//   - The hostclient's callback isolation must stay clean: a panic inside the
//     adapter's event callback (CallbackErrors) is a bug even though the client
//     recovers it.
//
// The stress cases are deliberately run over several rounds with a reader
// draining the capacity-one slot (so push's non-blocking send is ready to fire
// the moment finish closes the channel underneath it), and under -race they
// fail loudly if the old check-then-send window is reintroduced.

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// seqRecordingReader drains views until it closes and remembers every sequence
// it saw, so the test goroutine can assert the conflating/dedupe invariant after
// the channel is closed (the close is the happens-before edge).
type seqRecordingReader struct {
	done chan struct{}
	mu   sync.Mutex
	seqs []uint64
}

func startViewReader(views <-chan agenthost.ToolViewFrame) *seqRecordingReader {
	r := &seqRecordingReader{done: make(chan struct{})}
	go func() {
		defer close(r.done)
		for f := range views {
			r.mu.Lock()
			r.seqs = append(r.seqs, f.Seq)
			r.mu.Unlock()
		}
	}()
	return r
}

func (r *seqRecordingReader) waitClosed(t *testing.T, what string) []uint64 {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: Views did not close within 5s", what)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]uint64, len(r.seqs))
	copy(out, r.seqs)
	return out
}

// assertStrictlyIncreasing frames pins the conflating/dedupe contract under
// concurrency: push drops anything at or below the last accepted viewSeq, so
// what the reader observes must be strictly increasing (no duplicates, no
// regression) and every frame must name a sequence some pusher actually sent.
func assertStrictlyIncreasing(t *testing.T, what string, seqs []uint64, maxSeq uint64) {
	t.Helper()
	for i, seq := range seqs {
		if seq == 0 || seq > maxSeq {
			t.Fatalf("%s: delivered view seq %d is outside the pushed range 1..%d", what, seq, maxSeq)
		}
		if i > 0 && seq <= seqs[i-1] {
			t.Fatalf("%s: delivered view seqs are not strictly increasing: %v", what, seqs)
		}
	}
}

// TestAttachmentPushFinishStressRegression is the defect regression at the unit
// level: concurrent push (onToolView from many goroutines, the way the
// dispatcher delivers tool.view) racing finish (tool.closed, a front-end Detach,
// Host.Close's teardown), with a reader draining the slot so the send is ready
// when finish closes Views.
func TestAttachmentPushFinishStressRegression(t *testing.T) {
	const (
		rounds    = 48
		pushers   = 6
		perPusher = 60
		maxSeq    = pushers * perPusher
	)
	totalDelivered := 0
	for round := 0; round < rounds; round++ {
		h := newUnitHost()
		a := &remoteAttachment{
			host:   h,
			id:     fmt.Sprintf("att-stress-%d", round),
			callID: "call-1",
			views:  make(chan agenthost.ToolViewFrame, 1),
		}
		h.attachments[a.id] = a
		reader := startViewReader(a.views)

		start := make(chan struct{})
		var wg sync.WaitGroup
		for p := 0; p < pushers; p++ {
			wg.Add(1)
			go func(p int) {
				defer wg.Done()
				<-start
				for i := 1; i <= perPusher; i++ {
					// A mix of the routed path (onToolView) and a direct push;
					// the Data payload makes the pre-lock decode vary in cost so
					// the pushers do not march in lockstep.
					h.onToolView(hostapi.WireToolViewData{
						AttachmentID: a.id,
						CallID:       a.callID,
						ViewSeq:      uint64(p*perPusher + i),
						Kind:         "terminal",
						Text:         "view",
						Data:         json.RawMessage(`{"n":1}`),
					})
					a.push(hostapi.WireToolViewData{
						ViewSeq: uint64(p*perPusher + i),
						Kind:    "input",
						Text:    "parked",
					})
				}
			}(p)
		}
		// Four independent finishers: the dispatcher's tool.closed, a front-end
		// Detach's local finish, a second finish (idempotency) and Close's
		// teardown.
		wg.Add(4)
		go func() {
			defer wg.Done()
			<-start
			h.onToolClosed(hostapi.WireToolClosedData{AttachmentID: a.id, CallID: a.callID, Reason: hostapi.ToolCloseEnded})
		}()
		go func() {
			defer wg.Done()
			<-start
			a.finish()
		}()
		go func() {
			defer wg.Done()
			<-start
			a.finish()
			a.finish()
		}()
		go func() {
			defer wg.Done()
			<-start
			h.teardownAttachments(hostapi.ToolCloseClosed)
		}()
		close(start)
		wg.Wait()

		// Once every finisher returned, the attachment is done: finish stays a
		// no-op and a push is a silent drop that never reaches the closed channel.
		if !a.isDone() {
			t.Fatalf("round %d: attachment not marked done", round)
		}
		a.finish()
		a.push(hostapi.WireToolViewData{ViewSeq: maxSeq + 1, Kind: "terminal", Text: "late"})

		seqs := reader.waitClosed(t, fmt.Sprintf("round %d", round))
		assertStrictlyIncreasing(t, fmt.Sprintf("round %d", round), seqs, maxSeq)
		totalDelivered += len(seqs)
		if len(h.attachments) != 0 {
			t.Fatalf("round %d: %d attachments survived the teardown", round, len(h.attachments))
		}
		// A late tool.closed for the already-retired id legitimately parks a
		// bounded early entry, so the park must stay within its cap rather than
		// be empty.
		if len(h.toolViews) > toolViewEarlyCap {
			t.Fatalf("round %d: parked entries = %d, want at most %d", round, len(h.toolViews), toolViewEarlyCap)
		}
	}
	// The stress actually overlapped pushes with the close: at least one frame
	// made it through the slot somewhere across the rounds.
	if totalDelivered == 0 {
		t.Fatal("no view frame was ever delivered across the stress rounds; push and finish did not overlap")
	}
}

// TestAttachmentFramesBeforeCloseAreStillReadable pins the documented shape of
// the end-of-life signal: the conflating slot keeps its newest buffered frame
// readable after finish, the close follows it exactly once, and a push after the
// close adds nothing.
func TestAttachmentFramesBeforeCloseAreStillReadable(t *testing.T) {
	a := newTestAttachment()
	a.push(hostapi.WireToolViewData{ViewSeq: 1, Kind: "terminal", Text: "one"})
	a.push(hostapi.WireToolViewData{ViewSeq: 2, Kind: "terminal", Text: "two"})
	a.finish()
	// Push after finish must not panic and must not enqueue anything.
	a.push(hostapi.WireToolViewData{ViewSeq: 3, Kind: "terminal", Text: "three"})
	a.push(hostapi.WireToolViewData{ViewSeq: 4, Kind: "terminal", Text: "four"})

	f := nextToolFrame(t, a.views)
	if f.Seq != 2 || f.View.Text != "two" {
		t.Fatalf("buffered frame after finish = %+v, want the newest (seq 2, two)", f)
	}
	expectViewsClosed(t, a.views)
	expectViewsClosed(t, a.views)
}

// TestAttachmentDetachAndCloseRaceRegression drives the production shape of the
// race over the loopback JSON-RPC stub: a front-end Detach (which sends
// tool.detach, forgets the attachment and closes Views) runs concurrently with
// the dispatcher routing tool.view frames and tool.closed, and with Close's
// teardown. The adapter must not panic (a panic is recovered by hostclient and
// counted in CallbackErrors), must end with a closed Views channel and a refused
// Send, and a later Detach must not issue another RPC.
func TestAttachmentDetachAndCloseRaceRegression(t *testing.T) {
	for round := 0; round < 8; round++ {
		stub := newRPCStub(t, hostapi.CapToolsAttach)
		scriptAttach(stub, hostapi.WireToolAttachment{AttachmentID: "att-detach-race", CallID: "call-1"})
		stub.on(hostapi.MethodToolDetach, func(json.RawMessage) (any, *hostapi.WireError) {
			return hostapi.WireToolInputResult{OK: true}, nil
		})
		h := newStubHost(t, stub)
		att, err := h.AttachTool("call-1")
		if err != nil {
			t.Fatalf("round %d: AttachTool: %v", round, err)
		}
		h.attMu.Lock()
		a := h.attachments["att-detach-race"]
		h.attMu.Unlock()
		if a == nil {
			t.Fatalf("round %d: attachment not registered", round)
		}
		reader := startViewReader(att.Views)

		start := make(chan struct{})
		var wg sync.WaitGroup
		const pushers, perPusher = 4, 50
		for p := 0; p < pushers; p++ {
			wg.Add(1)
			go func(p int) {
				defer wg.Done()
				<-start
				for i := 1; i <= perPusher; i++ {
					h.onToolView(hostapi.WireToolViewData{
						AttachmentID: a.id,
						CallID:       a.callID,
						ViewSeq:      uint64(p*perPusher + i),
						Kind:         "terminal",
						Text:         "live",
					})
				}
			}(p)
		}
		wg.Add(4)
		go func() {
			defer wg.Done()
			<-start
			att.Detach()
		}()
		go func() {
			defer wg.Done()
			<-start
			att.Detach()
		}()
		go func() {
			defer wg.Done()
			<-start
			h.onToolClosed(hostapi.WireToolClosedData{AttachmentID: a.id, CallID: a.callID, Reason: hostapi.ToolCloseDetached})
		}()
		go func() {
			defer wg.Done()
			<-start
			h.teardownAttachments(hostapi.ToolCloseClosed)
		}()
		close(start)
		wg.Wait()

		seqs := reader.waitClosed(t, fmt.Sprintf("round %d", round))
		assertStrictlyIncreasing(t, fmt.Sprintf("round %d", round), seqs, pushers*perPusher)
		if !a.isDone() {
			t.Fatalf("round %d: attachment not done after Detach/teardown", round)
		}
		if err := att.Send(agentcore.ToolInput{Kind: "key"}); !errors.Is(err, agenthost.ErrDetached) {
			t.Fatalf("round %d: Send after detach = %v, want ErrDetached", round, err)
		}
		// A Detach on the already-finished attachment is local only: it must not
		// send another tool.detach.
		before := len(stub.requests(hostapi.MethodToolDetach))
		att.Detach()
		if got := len(stub.requests(hostapi.MethodToolDetach)); got != before {
			t.Fatalf("round %d: a finished attachment sent %d extra tool.detach RPC(s)", round, got-before)
		}
		if got := h.client.CallbackErrors(); got != 0 {
			t.Fatalf("round %d: the adapter's client callbacks panicked %d time(s) (send on closed channel?)", round, got)
		}
	}
}

// TestMiniredAttachmentViewsRaceDetachRegression is the end-to-end form over the
// real hostmanager + hosthttp + hostclient stack: the tool keeps publishing
// views (so the adapter's dispatcher is calling push) while the front-end
// detaches the attachment, closes Views and asks the tool to stop. The wire is
// real, so this is the production interleaving that used to panic on the closed
// Views channel; CallbackErrors staying zero proves the adapter's callbacks did
// not panic inside the client's recover boundary.
func TestMiniredAttachmentViewsRaceDetachRegression(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	host := m.factory.last(t)

	const rounds = 6
	for round := 0; round < rounds; round++ {
		callID := fmt.Sprintf("call-race-%d", round)
		call := host.addToolCall(callID)
		att, err := h.AttachTool(callID)
		if err != nil {
			t.Fatalf("round %d: AttachTool: %v", round, err)
		}

		// The tool streams frames continuously; the adapter's dispatcher routes
		// each as tool.view into the attachment while the front-end detaches.
		const frames = 80
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			for i := 0; i < frames; i++ {
				call.views <- agenthost.ToolViewFrame{View: agentcore.ToolView{Kind: "terminal", Text: "tick"}}
			}
		}()
		reader := startViewReader(att.Views)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			att.Detach()
		}()
		go func() {
			defer wg.Done()
			att.Detach()
		}()
		wg.Wait()
		select {
		case <-sent:
		case <-time.After(10 * time.Second):
			t.Fatalf("round %d: the tool's view stream did not drain", round)
		}
		reader.waitClosed(t, fmt.Sprintf("round %d", round))
		host.endToolCall(callID)

		select {
		case <-call.detached:
		default:
			t.Fatalf("round %d: Detach never reached the tool's Detached()", round)
		}
		if err := att.Send(agentcore.ToolInput{Kind: "key"}); !errors.Is(err, agenthost.ErrDetached) {
			t.Fatalf("round %d: Send after Detach = %v, want ErrDetached", round, err)
		}
	}
	if got := c.CallbackErrors(); got != 0 {
		t.Fatalf("the adapter's client callbacks panicked %d time(s) over the race rounds", got)
	}
}
