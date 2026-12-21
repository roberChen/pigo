package hostremote

// This file pins the adapter's half of the tool-interaction surface
// (spec-host-standard-interface §4.8; TC-TOOL-009, TC-TOOL-011, TC-TOOL-013,
// TC-TOOL-014, TC-TOOL-015, TC-TUI-009, TC-TUI-017):
//
//   - remoteAttachment.push: the newest-wins conflating slot, viewSeq
//     regression and duplicate suppression, the Focus implication for Kind
//     "input", Data JSON decoding and tolerance of invalid Data;
//   - onToolView / onToolClosed: early parking before the attach answer names
//     the attachment (bounded by toolViewEarlyCap), live routing, and the
//     Views close that is the front-end's end-of-life signal — including when
//     tool.closed never arrives and the front-end has to fall back on tool.end;
//   - AttachTool's refusals (no tools.attach capability, no HTTP control
//     stream, unknown or duplicate call, the host's wire errors) and the error
//     mapping of tool.attach; Send -> tool.input with a monotonic inputSeq and
//     ErrDetached once the attachment is gone; Detach -> tool.detach;
//   - teardownAttachments on Close.
//
// The deterministic unit cases run against a minimal loopback JSON-RPC stub:
// the test controls the attachment id the host answers with, so a view parked
// before the attach answer can be exercised without racing a real host. The
// end-to-end cases at the bottom of the file run over the real hostmanager +
// hosthttp stack (the minired fixture in minired_integration_test.go).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
)

// ---------- frame helpers ----------

// nextToolFrame waits for one frame on an attachment's Views channel.
func nextToolFrame(t *testing.T, views <-chan agenthost.ToolViewFrame) agenthost.ToolViewFrame {
	t.Helper()
	select {
	case f, ok := <-views:
		if !ok {
			t.Fatal("the views channel closed while waiting for a frame")
		}
		return f
	case <-time.After(5 * time.Second):
		t.Fatal("no tool view arrived within 5s")
		return agenthost.ToolViewFrame{}
	}
}

// expectViewsClosed asserts that the attachment's Views channel is closed: the
// documented end-of-life signal.
func expectViewsClosed(t *testing.T, views <-chan agenthost.ToolViewFrame) {
	t.Helper()
	select {
	case f, ok := <-views:
		if ok {
			t.Fatalf("the views channel is still open and delivered %+v, want the close signal", f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the views channel did not close within 5s")
	}
}

// expectNoFrame asserts that no frame is waiting on a live attachment.
func expectNoFrame(t *testing.T, views <-chan agenthost.ToolViewFrame) {
	t.Helper()
	select {
	case f, ok := <-views:
		if ok {
			t.Fatalf("unexpected tool view frame %+v", f)
		}
		t.Fatal("the views channel closed unexpectedly")
	default:
	}
}

// newTestAttachment builds a bare remoteAttachment whose conflating slot is
// ready: no host, no wire.
func newTestAttachment() *remoteAttachment {
	return &remoteAttachment{id: "att-test", callID: "call-1", views: make(chan agenthost.ToolViewFrame, 1)}
}

// ---------- remoteAttachment.push (TC-TUI-017, TC-TOOL-004, TC-TOOL-009) ----------

// TestRemoteAttachmentPush pins the conflating slot: newest frame wins without
// ever blocking, an older or duplicate viewSeq is dropped, "input" implies
// Focus, Data is decoded as opaque JSON, and invalid Data only loses the data.
func TestRemoteAttachmentPush(t *testing.T) {
	t.Run("newest frame wins in the capacity-one slot", func(t *testing.T) {
		a := newTestAttachment()
		a.push(hostapi.WireToolViewData{ViewSeq: 1, Kind: "terminal", Text: "one"})
		a.push(hostapi.WireToolViewData{ViewSeq: 2, Kind: "terminal", Text: "two"})
		f := nextToolFrame(t, a.views)
		if f.Seq != 2 || f.View.Kind != "terminal" || f.View.Text != "two" {
			t.Fatalf("delivered frame = %+v, want the newest (seq 2, two)", f)
		}
		// The slot holds exactly one frame: the superseded one is gone.
		expectNoFrame(t, a.views)
	})

	t.Run("viewSeq regression and duplicate are dropped", func(t *testing.T) {
		a := newTestAttachment()
		a.push(hostapi.WireToolViewData{ViewSeq: 5, Kind: "terminal", Text: "five"})
		if f := nextToolFrame(t, a.views); f.Seq != 5 {
			t.Fatalf("first frame seq = %d, want 5", f.Seq)
		}
		for _, seq := range []uint64{5, 4, 1, 0} {
			a.push(hostapi.WireToolViewData{ViewSeq: seq, Kind: "terminal", Text: "stale"})
			expectNoFrame(t, a.views)
		}
		// A genuinely newer frame is still accepted.
		a.push(hostapi.WireToolViewData{ViewSeq: 6, Kind: "terminal", Text: "six"})
		if f := nextToolFrame(t, a.views); f.Seq != 6 || f.View.Text != "six" {
			t.Fatalf("frame after the stale ones = %+v, want seq 6", f)
		}
	})

	t.Run("an input view implies Focus and a plain view clears it", func(t *testing.T) {
		a := newTestAttachment()
		a.push(hostapi.WireToolViewData{ViewSeq: 1, Kind: "input", Text: "ready"})
		if f := nextToolFrame(t, a.views); !f.View.Focus || f.View.Kind != "input" {
			t.Fatalf("input view = %+v, want Focus implied by the Kind", f.View)
		}
		a.push(hostapi.WireToolViewData{ViewSeq: 2, Kind: "terminal", Text: "running"})
		if f := nextToolFrame(t, a.views); f.View.Focus || f.View.Kind != "terminal" {
			t.Fatalf("plain view = %+v, want Focus false", f.View)
		}
	})

	t.Run("Data decodes and invalid Data is tolerated", func(t *testing.T) {
		a := newTestAttachment()
		a.push(hostapi.WireToolViewData{
			ViewSeq: 1, Kind: "chart", Text: "chart",
			Data: json.RawMessage(`{"series":[1,2]}`),
		})
		f := nextToolFrame(t, a.views)
		payload, ok := f.View.Data.(map[string]any)
		if !ok {
			t.Fatalf("View.Data = %#v, want the decoded JSON object", f.View.Data)
		}
		series, ok := payload["series"].([]any)
		if !ok || len(series) != 2 || series[0] != float64(1) || series[1] != float64(2) {
			t.Fatalf("View.Data.series = %#v, want [1 2]", payload["series"])
		}

		// Malformed JSON loses only the data: the frame is still delivered with
		// its Text, and nothing panics.
		a.push(hostapi.WireToolViewData{
			ViewSeq: 2, Kind: "chart", Text: "still here",
			Data: json.RawMessage(`{"series":`),
		})
		f = nextToolFrame(t, a.views)
		if f.Seq != 2 || f.View.Text != "still here" || f.View.Data != nil {
			t.Fatalf("invalid-data frame = %+v, want Text intact and Data dropped", f)
		}
	})

	t.Run("a push after finish is dropped", func(t *testing.T) {
		a := newTestAttachment()
		a.finish()
		a.push(hostapi.WireToolViewData{ViewSeq: 1, Kind: "terminal", Text: "late"})
		expectViewsClosed(t, a.views)
	})
}

// TestRemoteAttachmentPushFinishIsRaceFree pins the send/close protocol: push
// (the dispatcher's tool.view path, or an early parked view) and finish
// (tool.closed, a front-end Detach, or Close's teardown) are mutually exclusive,
// so a view published while the operator detaches or quits can never panic on a
// closed channel, no frame is sent after the close, and Views is closed exactly
// once. Run under -race this fails loudly if the old check-then-send window is
// ever reintroduced.
func TestRemoteAttachmentPushFinishIsRaceFree(t *testing.T) {
	for round := 0; round < 32; round++ {
		h := newUnitHost()
		a := newTestAttachment()
		a.id = fmt.Sprintf("att-race-%d", round)
		h.attachments[a.id] = a

		var wg sync.WaitGroup
		const pushers, perPusher = 4, 40
		for p := 0; p < pushers; p++ {
			wg.Add(1)
			go func(p int) {
				defer wg.Done()
				for i := 1; i <= perPusher; i++ {
					h.onToolView(hostapi.WireToolViewData{
						AttachmentID: a.id,
						CallID:       a.callID,
						ViewSeq:      uint64(p*perPusher + i),
						Kind:         "terminal",
						Text:         "view",
					})
					a.push(hostapi.WireToolViewData{ViewSeq: uint64(i), Kind: "input", Text: "parked"})
				}
			}(p)
		}
		// Three independent finishers: the dispatcher's tool.closed, a front-end
		// Detach (finish directly) and Close's teardown.
		wg.Add(3)
		go func() {
			defer wg.Done()
			h.onToolClosed(hostapi.WireToolClosedData{AttachmentID: a.id, CallID: a.callID, Reason: hostapi.ToolCloseEnded})
		}()
		go func() {
			defer wg.Done()
			a.finish()
		}()
		go func() {
			defer wg.Done()
			h.teardownAttachments(hostapi.ToolCloseClosed)
		}()
		wg.Wait()

		// finish is idempotent, and a push after the close is a silent drop: the
		// send never happens on a closed channel.
		a.finish()
		a.push(hostapi.WireToolViewData{ViewSeq: 1 << 30, Kind: "terminal", Text: "late"})
		if !a.isDone() {
			t.Fatalf("round %d: attachment not marked done", round)
		}
		// Views is closed exactly once: draining it ends in the close signal and
		// delivers nothing after it.
		deadline := time.After(5 * time.Second)
		closed := false
		for !closed {
			select {
			case _, ok := <-a.views:
				if !ok {
					closed = true
				}
			case <-deadline:
				t.Fatalf("round %d: Views did not close", round)
			}
		}
	}
}

// ---------- early parking (TC-TUI-017) ----------

// TestRemoteOnToolViewEarlyPark pins the bounded early park: a tool.view that
// arrives before the attach answer names its attachment is held so the newest
// frame is not lost, and the park never grows past toolViewEarlyCap.
func TestRemoteOnToolViewEarlyPark(t *testing.T) {
	h := newUnitHost()
	for i := 0; i < toolViewEarlyCap; i++ {
		id := fmt.Sprintf("att-%d", i)
		h.onToolView(hostapi.WireToolViewData{AttachmentID: id, CallID: "call", ViewSeq: 1, Kind: "terminal", Text: "early " + id})
	}
	if len(h.toolViews) != toolViewEarlyCap {
		t.Fatalf("parked views = %d, want %d", len(h.toolViews), toolViewEarlyCap)
	}
	if st, ok := h.toolViews["att-0"]; !ok || st.view == nil || st.view.Text != "early att-0" {
		t.Fatalf("parked att-0 = %+v, want its early view", st)
	}

	// A notification past the cap is not parked: the park is bounded state, not
	// an unbounded map an unknown id could grow.
	h.onToolView(hostapi.WireToolViewData{AttachmentID: "att-overflow", CallID: "call", ViewSeq: 1, Text: "too many"})
	if _, ok := h.toolViews["att-overflow"]; ok {
		t.Fatal("a view past toolViewEarlyCap was parked")
	}
	if len(h.toolViews) != toolViewEarlyCap {
		t.Fatalf("parked views after the overflow = %d, want %d", len(h.toolViews), toolViewEarlyCap)
	}

	// An early close for an unknown attachment is parked as well, and the cap
	// still bounds it.
	h2 := newUnitHost()
	h2.onToolClosed(hostapi.WireToolClosedData{AttachmentID: "att-closed", CallID: "call"})
	st, ok := h2.toolViews["att-closed"]
	if !ok || !st.closed || st.view != nil {
		t.Fatalf("parked early close = %+v, want closed with no view", st)
	}
	for i := 0; i < toolViewEarlyCap+2; i++ {
		h2.onToolClosed(hostapi.WireToolClosedData{AttachmentID: fmt.Sprintf("att-extra-%d", i)})
	}
	if len(h2.toolViews) != toolViewEarlyCap {
		t.Fatalf("parked early closes = %d, want the cap %d", len(h2.toolViews), toolViewEarlyCap)
	}
}

// TestRemoteOnToolClosedLiveAndTeardown pins the live close and the Close
// teardown: tool.closed closes Views and removes the attachment, and
// teardownAttachments closes every live attachment and clears the early park so
// a front-end blocked on Views unblocks instead of leaking.
func TestRemoteOnToolClosedLiveAndTeardown(t *testing.T) {
	h := newUnitHost()
	a := newTestAttachment()
	h.attachments[a.id] = a
	h.onToolView(hostapi.WireToolViewData{AttachmentID: a.id, ViewSeq: 1, Kind: "terminal", Text: "live"})
	if f := nextToolFrame(t, a.views); f.Seq != 1 {
		t.Fatalf("live frame = %+v, want seq 1", f)
	}

	h.onToolClosed(hostapi.WireToolClosedData{AttachmentID: a.id, CallID: a.callID, Reason: hostapi.ToolCloseEnded})
	expectViewsClosed(t, a.views)
	if len(h.attachments) != 0 {
		t.Fatalf("attachments after tool.closed = %d, want 0", len(h.attachments))
	}

	// teardownAttachments (the Close path) finishes every live attachment and
	// drops parked state.
	live1, live2 := newTestAttachment(), newTestAttachment()
	live1.id, live2.id = "att-live-1", "att-live-2"
	h.attachments[live1.id] = live1
	h.attachments[live2.id] = live2
	h.toolViews["att-parked"] = earlyTool{closed: true}
	h.teardownAttachments(hostapi.ToolCloseClosed)

	expectViewsClosed(t, live1.views)
	expectViewsClosed(t, live2.views)
	if len(h.attachments) != 0 {
		t.Fatalf("attachments after teardown = %d, want 0", len(h.attachments))
	}
	if len(h.toolViews) != 0 {
		t.Fatalf("parked views after teardown = %d, want 0", len(h.toolViews))
	}
	live1.push(hostapi.WireToolViewData{ViewSeq: 1, Text: "after teardown"})
	expectViewsClosed(t, live1.views)
}

// ---------- loopback JSON-RPC stub (deterministic tool paths) ----------

// stubHandler answers one RPC method. Returning a non-nil *hostapi.WireError
// makes the stub answer with a JSON-RPC error object.
type stubHandler func(params json.RawMessage) (any, *hostapi.WireError)

// rpcStub is a minimal loopback JSON-RPC host that speaks just enough of the
// v2 protocol for hostclient.Connect and the tool methods. It exists so a test
// controls the exact attachment id and wire error: an attachment id known
// before tool.attach is sent is what makes the early-park merge deterministic.
type rpcStub struct {
	mu       sync.Mutex
	srv      *httptest.Server
	hello    hostapi.WireHelloResult
	handlers map[string]stubHandler
	reqs     []hostapi.Request
}

// newRPCStub starts a stub host granting caps on the lease. Passing no caps at
// all produces a lease without tools.attach (the TC-TOOL-011 shape).
func newRPCStub(t *testing.T, caps ...string) *rpcStub {
	t.Helper()
	s := &rpcStub{
		handlers: map[string]stubHandler{},
		hello: hostapi.WireHelloResult{
			Version:      hostapi.Version,
			MinVersion:   hostapi.MinVersion,
			PID:          1,
			LeaseID:      "lease-stub",
			LeaseTTLMs:   60000,
			Capabilities: append([]string{}, caps...),
			Limits:       hostapi.DefaultLimits(),
			Transport:    string(hostclient.TransportHTTP),
		},
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

// on scripts the answer for one method.
func (s *rpcStub) on(method string, h stubHandler) {
	s.mu.Lock()
	s.handlers[method] = h
	s.mu.Unlock()
}

// requests returns every request the adapter sent for method, in order.
func (s *rpcStub) requests(method string) []hostapi.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []hostapi.Request
	for _, r := range s.reqs {
		if r.Method == method {
			out = append(out, r)
		}
	}
	return out
}

func (s *rpcStub) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req hostapi.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.reqs = append(s.reqs, req)
	handler := s.handlers[req.Method]
	hello := s.hello
	s.mu.Unlock()

	var (
		result any
		werr   *hostapi.WireError
	)
	switch {
	case req.Method == hostapi.MethodHello:
		result = hello
	case handler != nil:
		result, werr = handler(req.Params)
	default:
		result = struct{}{}
	}
	w.Header().Set("Content-Type", "application/json")
	if werr != nil {
		_ = json.NewEncoder(w).Encode(hostapi.ErrorResponse(req.ID, werr))
		return
	}
	raw, err := json.Marshal(result)
	if err != nil {
		http.Error(w, "cannot encode result", http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(hostapi.SuccessResponse(req.ID, raw))
}

// newStubHost returns a bare adapter whose client is connected to stub and whose
// HTTP control stream is marked open (the stub host never opens a real SSE
// stream for these unit cases). The stub client is closed on cleanup.
func newStubHost(t *testing.T, stub *rpcStub) *Host {
	t.Helper()
	c, err := hostclient.Connect(hostclient.Options{
		Dir:         t.TempDir(),
		Transport:   hostclient.TransportHTTP,
		URL:         stub.srv.URL,
		Token:       "stub-token",
		Client:      "hostremote-tools-unit",
		CallTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("hostclient.Connect: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	h := newUnitHost()
	h.client = c
	h.mu.Lock()
	h.sessionID = "sess-1"
	h.mu.Unlock()
	h.sub = &hostclient.Subscription{}
	return h
}

// dropSubscription clears the adapter's SSE subscription, which is the state an
// HTTP connection has before its event stream opens.
func dropSubscription(h *Host) {
	h.subMu.Lock()
	h.sub = nil
	h.subMu.Unlock()
}

// scriptAttach makes the stub answer tool.attach with att, naming callID on the
// returned attachment.
func scriptAttach(stub *rpcStub, att hostapi.WireToolAttachment) {
	stub.on(hostapi.MethodToolAttach, func(json.RawMessage) (any, *hostapi.WireError) {
		return att, nil
	})
}

// ---------- AttachTool refusals and merges (TC-TOOL-011, TC-TOOL-014) ----------

// TestStubAttachToolRefusals pins every refusal AttachTool decides before a live
// attachment exists: no tools.attach capability (TC-TOOL-011), no HTTP control
// stream (TC-TOOL-014), an empty or stopped target and a duplicate call, plus
// the host's wire errors mapped onto the front-end sentinels.
func TestStubAttachToolRefusals(t *testing.T) {
	t.Run("no tools.attach capability refuses locally", func(t *testing.T) {
		stub := newRPCStub(t)
		h := newStubHost(t, stub)
		if h.client.HasCapability(hostapi.CapToolsAttach) {
			t.Fatal("the stub lease was granted tools.attach unexpectedly")
		}
		if _, err := h.AttachTool("call-1"); !errors.Is(err, agenthost.ErrUnsupported) {
			t.Fatalf("AttachTool without tools.attach = %v, want ErrUnsupported", err)
		}
		if n := len(stub.requests(hostapi.MethodToolAttach)); n != 0 {
			t.Fatalf("adapter sent %d tool.attach RPCs without the capability", n)
		}
		if len(h.attachments) != 0 || len(h.toolViews) != 0 {
			t.Fatalf("a refused attach left state: attachments=%d parked=%d", len(h.attachments), len(h.toolViews))
		}
	})

	t.Run("no HTTP control stream refuses locally", func(t *testing.T) {
		stub := newRPCStub(t, hostapi.CapToolsAttach)
		h := newStubHost(t, stub)
		dropSubscription(h)
		if _, err := h.AttachTool("call-1"); !errors.Is(err, agenthost.ErrUnsupported) {
			t.Fatalf("AttachTool without a control stream = %v, want ErrUnsupported", err)
		}
		if n := len(stub.requests(hostapi.MethodToolAttach)); n != 0 {
			t.Fatalf("adapter sent %d tool.attach RPCs without a control stream", n)
		}
	})

	t.Run("empty call id and a stopped adapter refuse locally", func(t *testing.T) {
		stub := newRPCStub(t, hostapi.CapToolsAttach)
		h := newStubHost(t, stub)
		if _, err := h.AttachTool(""); !errors.Is(err, agenthost.ErrNoSuchCall) {
			t.Fatalf("AttachTool(\"\") = %v, want ErrNoSuchCall", err)
		}
		h.qmu.Lock()
		h.qClosed = true
		h.qmu.Unlock()
		if _, err := h.AttachTool("call-1"); !errors.Is(err, agenthost.ErrClosed) {
			t.Fatalf("AttachTool on a stopped adapter = %v, want ErrClosed", err)
		}
		if n := len(stub.requests(hostapi.MethodToolAttach)); n != 0 {
			t.Fatalf("adapter sent %d tool.attach RPCs for local refusals", n)
		}
	})

	t.Run("duplicate attach is refused locally", func(t *testing.T) {
		stub := newRPCStub(t, hostapi.CapToolsAttach)
		scriptAttach(stub, hostapi.WireToolAttachment{AttachmentID: "att-1", CallID: "call-1"})
		h := newStubHost(t, stub)
		att, err := h.AttachTool("call-1")
		if err != nil {
			t.Fatalf("first AttachTool: %v", err)
		}
		if _, err := h.AttachTool("call-1"); !errors.Is(err, agenthost.ErrAttached) {
			t.Fatalf("second AttachTool = %v, want ErrAttached", err)
		}
		if n := len(stub.requests(hostapi.MethodToolAttach)); n != 1 {
			t.Fatalf("tool.attach RPCs = %d, want 1 (the duplicate is caught locally)", n)
		}
		// The first attachment is unaffected by the refused duplicate.
		h.onToolView(hostapi.WireToolViewData{AttachmentID: "att-1", ViewSeq: 1, Kind: "terminal", Text: "first"})
		if f := nextToolFrame(t, att.Views); f.Seq != 1 || f.View.Text != "first" {
			t.Fatalf("first attachment view = %+v, want the live frame", f)
		}
		// Once the first attachment is done the call is attachable again (the
		// local duplicate check only guards a live attachment).
		h.onToolClosed(hostapi.WireToolClosedData{AttachmentID: "att-1", CallID: "call-1"})
		expectViewsClosed(t, att.Views)
		scriptAttach(stub, hostapi.WireToolAttachment{AttachmentID: "att-2", CallID: "call-1"})
		if _, err := h.AttachTool("call-1"); err != nil {
			t.Fatalf("AttachTool after the first attachment ended: %v", err)
		}
	})

	t.Run("host wire errors map to the front-end sentinels", func(t *testing.T) {
		cases := []struct {
			code int
			want error
		}{
			{hostapi.ErrCodeNoSuchCall, agenthost.ErrNoSuchCall},
			{hostapi.ErrCodeNotFound, agenthost.ErrNoSuchCall},
			{hostapi.ErrCodeAttached, agenthost.ErrAttached},
			{hostapi.ErrCodeClosed, agenthost.ErrClosed},
			{hostapi.ErrCodeUnavailable, agenthost.ErrUnsupported},
			{hostapi.ErrCodeUnsupported, agenthost.ErrUnsupported},
			// A session owned by another client is a policy refusal the TUI
			// renders as a plain text card: ErrUnsupported, not a raw error.
			{hostapi.ErrCodeForbidden, agenthost.ErrUnsupported},
		}
		for _, tc := range cases {
			stub := newRPCStub(t, hostapi.CapToolsAttach)
			stub.on(hostapi.MethodToolAttach, func(json.RawMessage) (any, *hostapi.WireError) {
				return nil, hostapi.NewError(tc.code, "refused by the stub host")
			})
			h := newStubHost(t, stub)
			_, err := h.AttachTool("call-1")
			if !errors.Is(err, tc.want) {
				t.Fatalf("tool.attach %d answered %v, want %v", tc.code, err, tc.want)
			}
			if len(h.attachments) != 0 {
				t.Fatalf("a refused attach registered %d attachments", len(h.attachments))
			}
		}
	})
}

// TestStubAttachToolEarlyNotifications pins the merge between a control
// notification that arrived before the attach answer and the attachment the
// answer names (TC-TUI-017): the parked newest view is delivered, a parked
// close finishes the attachment immediately, and a wire "closed" answer does
// the same.
func TestStubAttachToolEarlyNotifications(t *testing.T) {
	t.Run("a parked view is delivered at attach", func(t *testing.T) {
		stub := newRPCStub(t, hostapi.CapToolsAttach)
		scriptAttach(stub, hostapi.WireToolAttachment{AttachmentID: "att-early", CallID: "call-1"})
		h := newStubHost(t, stub)

		h.onToolView(hostapi.WireToolViewData{
			AttachmentID: "att-early", CallID: "call-1", ViewSeq: 7,
			Kind: "input", Text: "early view", Data: json.RawMessage(`{"k":1}`),
		})
		if _, ok := h.toolViews["att-early"]; !ok {
			t.Fatal("the early view was not parked")
		}

		att, err := h.AttachTool("call-1")
		if err != nil {
			t.Fatalf("AttachTool: %v", err)
		}
		if _, ok := h.toolViews["att-early"]; ok {
			t.Fatal("the parked entry survived the attach")
		}
		f := nextToolFrame(t, att.Views)
		if f.Seq != 7 || f.View.Kind != "input" || f.View.Text != "early view" || !f.View.Focus {
			t.Fatalf("delivered early frame = %+v, want seq 7 input/early view with Focus", f)
		}
		payload, ok := f.View.Data.(map[string]any)
		if !ok || payload["k"] != float64(1) {
			t.Fatalf("delivered early frame Data = %#v, want {k:1}", f.View.Data)
		}
	})

	t.Run("a parked close finishes the new attachment", func(t *testing.T) {
		stub := newRPCStub(t, hostapi.CapToolsAttach)
		scriptAttach(stub, hostapi.WireToolAttachment{AttachmentID: "att-closed", CallID: "call-1"})
		h := newStubHost(t, stub)

		h.onToolClosed(hostapi.WireToolClosedData{AttachmentID: "att-closed", CallID: "call-1", Reason: hostapi.ToolCloseEnded})
		st, ok := h.toolViews["att-closed"]
		if !ok || !st.closed {
			t.Fatalf("parked early close = %+v, want closed", st)
		}

		att, err := h.AttachTool("call-1")
		if err != nil {
			t.Fatalf("AttachTool: %v", err)
		}
		if _, ok := h.toolViews["att-closed"]; ok {
			t.Fatal("the parked close survived the attach")
		}
		expectViewsClosed(t, att.Views)
		if err := att.Send(agentcore.ToolInput{Kind: "key"}); !errors.Is(err, agenthost.ErrDetached) {
			t.Fatalf("Send on an already ended attachment = %v, want ErrDetached", err)
		}
	})

	t.Run("a closed wire answer finishes the attachment", func(t *testing.T) {
		stub := newRPCStub(t, hostapi.CapToolsAttach)
		scriptAttach(stub, hostapi.WireToolAttachment{AttachmentID: "att-ended", CallID: "call-1", Closed: true})
		h := newStubHost(t, stub)

		att, err := h.AttachTool("call-1")
		if err != nil {
			t.Fatalf("AttachTool: %v", err)
		}
		expectViewsClosed(t, att.Views)
		if err := att.Send(agentcore.ToolInput{Kind: "key"}); !errors.Is(err, agenthost.ErrDetached) {
			t.Fatalf("Send after a closed attach answer = %v, want ErrDetached", err)
		}
	})
}

// TestStubAttachmentViewAndClose pins the live routing after attach: tool.view
// frames land in Views with the wire viewSeq, older ones are dropped, and
// tool.closed closes Views and blocks further sends.
func TestStubAttachmentViewAndClose(t *testing.T) {
	stub := newRPCStub(t, hostapi.CapToolsAttach)
	scriptAttach(stub, hostapi.WireToolAttachment{AttachmentID: "att-live", CallID: "call-1"})
	h := newStubHost(t, stub)

	att, err := h.AttachTool("call-1")
	if err != nil {
		t.Fatalf("AttachTool: %v", err)
	}
	h.onToolView(hostapi.WireToolViewData{AttachmentID: "att-live", ViewSeq: 1, Kind: "terminal", Text: "one"})
	if f := nextToolFrame(t, att.Views); f.Seq != 1 || f.View.Text != "one" {
		t.Fatalf("view 1 = %+v", f)
	}
	// Reordered and duplicated frames are dropped, not rendered.
	h.onToolView(hostapi.WireToolViewData{AttachmentID: "att-live", ViewSeq: 1, Kind: "terminal", Text: "dup"})
	h.onToolView(hostapi.WireToolViewData{AttachmentID: "att-live", ViewSeq: 0, Kind: "terminal", Text: "older"})
	expectNoFrame(t, att.Views)
	h.onToolView(hostapi.WireToolViewData{AttachmentID: "att-live", ViewSeq: 2, Kind: "input", Text: "ready"})
	if f := nextToolFrame(t, att.Views); f.Seq != 2 || !f.View.Focus {
		t.Fatalf("view 2 = %+v, want seq 2 with Focus", f)
	}

	h.onToolClosed(hostapi.WireToolClosedData{AttachmentID: "att-live", CallID: "call-1", Reason: hostapi.ToolCloseDetached})
	expectViewsClosed(t, att.Views)
	if len(h.attachments) != 0 {
		t.Fatalf("attachments after tool.closed = %d, want 0", len(h.attachments))
	}
	if err := att.Send(agentcore.ToolInput{Kind: "key"}); !errors.Is(err, agenthost.ErrDetached) {
		t.Fatalf("Send after tool.closed = %v, want ErrDetached", err)
	}
	// A tool.view for the closed attachment is now parked (unknown id), not
	// routed to a dead attachment: it must not panic or grow past the cap.
	h.onToolView(hostapi.WireToolViewData{AttachmentID: "att-live", ViewSeq: 3, Kind: "terminal", Text: "late"})
	if _, ok := h.toolViews["att-live"]; !ok || len(h.toolViews) > toolViewEarlyCap {
		t.Fatalf("late view parked unexpectedly: %d entries", len(h.toolViews))
	}
}

// TestStubAttachmentSendAndDetach pins the RPC mapping of the attachment
// handle: Send is tool.input with a monotonic inputSeq, Detach is tool.detach
// and closes Views once, and only detached/no-such-call answers end the local
// attachment.
func TestStubAttachmentSendAndDetach(t *testing.T) {
	t.Run("Send maps to tool.input with a monotonic inputSeq", func(t *testing.T) {
		stub := newRPCStub(t, hostapi.CapToolsAttach)
		scriptAttach(stub, hostapi.WireToolAttachment{AttachmentID: "att-send", CallID: "call-1"})
		var mu sync.Mutex
		var inputs []hostapi.WireToolInputParams
		stub.on(hostapi.MethodToolInput, func(raw json.RawMessage) (any, *hostapi.WireError) {
			var p hostapi.WireToolInputParams
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, hostapi.NewError(hostapi.CodeInvalidParams, err.Error())
			}
			mu.Lock()
			inputs = append(inputs, p)
			mu.Unlock()
			return hostapi.WireToolInputResult{OK: true}, nil
		})
		h := newStubHost(t, stub)
		att, err := h.AttachTool("call-1")
		if err != nil {
			t.Fatalf("AttachTool: %v", err)
		}
		if err := att.Send(agentcore.ToolInput{Kind: "key", Data: "x"}); err != nil {
			t.Fatalf("Send key/x: %v", err)
		}
		if err := att.Send(agentcore.ToolInput{Kind: "resize", Data: map[string]any{"rows": 24}}); err != nil {
			t.Fatalf("Send resize: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(inputs) != 2 {
			t.Fatalf("tool.input RPCs = %d, want 2", len(inputs))
		}
		if inputs[0].SessionID != "sess-1" || inputs[0].AttachmentID != "att-send" || inputs[0].InputSeq != 1 {
			t.Fatalf("first tool.input = %+v, want sess-1/att-send seq 1", inputs[0])
		}
		if inputs[1].InputSeq != 2 {
			t.Fatalf("second tool.input seq = %d, want 2", inputs[1].InputSeq)
		}
		var first struct {
			Kind string `json:"kind"`
			Data any    `json:"data"`
		}
		if err := json.Unmarshal(inputs[0].Input, &first); err != nil {
			t.Fatalf("decode first input: %v", err)
		}
		if first.Kind != "key" || first.Data != "x" {
			t.Fatalf("first input payload = %+v, want key/x", first)
		}
		var second struct {
			Kind string         `json:"kind"`
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(inputs[1].Input, &second); err != nil {
			t.Fatalf("decode second input: %v", err)
		}
		if second.Kind != "resize" || second.Data["rows"] != float64(24) {
			t.Fatalf("second input payload = %+v, want resize rows 24", second)
		}
	})

	t.Run("Send maps detached and no-such-call onto ErrDetached", func(t *testing.T) {
		for _, code := range []int{hostapi.ErrCodeDetached, hostapi.ErrCodeNoSuchCall} {
			stub := newRPCStub(t, hostapi.CapToolsAttach)
			scriptAttach(stub, hostapi.WireToolAttachment{AttachmentID: "att-gone", CallID: "call-1"})
			stub.on(hostapi.MethodToolInput, func(json.RawMessage) (any, *hostapi.WireError) {
				return nil, hostapi.NewError(code, "attachment is gone")
			})
			h := newStubHost(t, stub)
			att, err := h.AttachTool("call-1")
			if err != nil {
				t.Fatalf("AttachTool: %v", err)
			}
			if err := att.Send(agentcore.ToolInput{Kind: "key"}); !errors.Is(err, agenthost.ErrDetached) {
				t.Fatalf("tool.input %d -> %v, want ErrDetached", code, err)
			}
			// The attachment is finished locally: Views closed, table cleared,
			// and a second Send fails without another RPC.
			expectViewsClosed(t, att.Views)
			if len(h.attachments) != 0 {
				t.Fatalf("attachment left after tool.input %d: %d", code, len(h.attachments))
			}
			before := len(stub.requests(hostapi.MethodToolInput))
			if err := att.Send(agentcore.ToolInput{Kind: "key"}); !errors.Is(err, agenthost.ErrDetached) {
				t.Fatalf("second Send = %v, want ErrDetached", err)
			}
			if got := len(stub.requests(hostapi.MethodToolInput)); got != before {
				t.Fatalf("a finished attachment sent another tool.input (%d -> %d)", before, got)
			}
		}
	})

	t.Run("a transient tool.input error keeps the attachment", func(t *testing.T) {
		stub := newRPCStub(t, hostapi.CapToolsAttach)
		scriptAttach(stub, hostapi.WireToolAttachment{AttachmentID: "att-busy", CallID: "call-1"})
		stub.on(hostapi.MethodToolInput, func(json.RawMessage) (any, *hostapi.WireError) {
			return nil, hostapi.NewError(hostapi.ErrCodeBusy, "control queue is busy")
		})
		h := newStubHost(t, stub)
		att, err := h.AttachTool("call-1")
		if err != nil {
			t.Fatalf("AttachTool: %v", err)
		}
		if err := att.Send(agentcore.ToolInput{Kind: "key"}); !errors.Is(err, agenthost.ErrBusy) {
			t.Fatalf("Send on a busy host = %v, want ErrBusy", err)
		}
		if len(h.attachments) != 1 {
			t.Fatalf("a transient error dropped the attachment: %d left", len(h.attachments))
		}
		expectNoFrame(t, att.Views)
	})

	t.Run("Detach sends tool.detach and closes Views exactly once", func(t *testing.T) {
		stub := newRPCStub(t, hostapi.CapToolsAttach)
		scriptAttach(stub, hostapi.WireToolAttachment{AttachmentID: "att-detach", CallID: "call-1"})
		var mu sync.Mutex
		var detaches []hostapi.WireToolDetachParams
		stub.on(hostapi.MethodToolDetach, func(raw json.RawMessage) (any, *hostapi.WireError) {
			var p hostapi.WireToolDetachParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			detaches = append(detaches, p)
			mu.Unlock()
			return hostapi.WireToolInputResult{OK: true}, nil
		})
		h := newStubHost(t, stub)
		att, err := h.AttachTool("call-1")
		if err != nil {
			t.Fatalf("AttachTool: %v", err)
		}
		att.Detach()
		att.Detach()

		expectViewsClosed(t, att.Views)
		mu.Lock()
		defer mu.Unlock()
		if len(detaches) != 1 {
			t.Fatalf("tool.detach RPCs = %d, want exactly 1", len(detaches))
		}
		if detaches[0].SessionID != "sess-1" || detaches[0].AttachmentID != "att-detach" {
			t.Fatalf("tool.detach params = %+v, want sess-1/att-detach", detaches[0])
		}
		if len(h.attachments) != 0 {
			t.Fatalf("attachments after Detach = %d, want 0", len(h.attachments))
		}
		if err := att.Send(agentcore.ToolInput{Kind: "key"}); !errors.Is(err, agenthost.ErrDetached) {
			t.Fatalf("Send after Detach = %v, want ErrDetached", err)
		}
	})
}

// TestTeardownAttachmentsOnClose pins the adapter's Close path: every live
// attachment's Views closes so a front-end blocked on it unblocks, and the
// early park is cleared, so nothing leaks past Close.
func TestTeardownAttachmentsOnClose(t *testing.T) {
	h := newUnitHost()
	a := newTestAttachment()
	a.id = "att-a"
	b := newTestAttachment()
	b.id = "att-b"
	h.attachments[a.id] = a
	h.attachments[b.id] = b
	h.toolViews["att-parked"] = earlyTool{closed: true}
	h.teardownAttachments(hostapi.ToolCloseClosed)

	expectViewsClosed(t, a.views)
	expectViewsClosed(t, b.views)
	if len(h.attachments) != 0 {
		t.Fatalf("attachments after Close teardown = %d, want 0", len(h.attachments))
	}
	if len(h.toolViews) != 0 {
		t.Fatalf("early park after Close teardown = %d, want 0", len(h.toolViews))
	}
	if !a.isDone() || !b.isDone() {
		t.Fatalf("teardown left an attachment live: a=%v b=%v", a.isDone(), b.isDone())
	}
}

// ---------- end-to-end over the minired stack ----------

// scriptToolCall is one live tool call the scripted session host exposes to an
// attachment: views is the stream hostmanager forwards as tool.view
// notifications, inputs records what tool.input delivered, and detached is
// closed when the front-end detaches (or hostmanager retires the attachment).
type scriptToolCall struct {
	views    chan agenthost.ToolViewFrame
	inputs   chan agentcore.ToolInput
	detached chan struct{}
	attached bool

	detachOnce sync.Once
	detaches   atomic.Int32
}

// detach closes the call's Detached() signal exactly once.
func (c *scriptToolCall) detach() {
	c.detachOnce.Do(func() {
		c.detaches.Add(1)
		close(c.detached)
	})
}

// addToolCall registers a live tool call on the scripted host so an integration
// test can publish views and observe inputs and the detach signal.
func (h *scriptHost) addToolCall(callID string) *scriptToolCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.toolCalls == nil {
		h.toolCalls = map[string]*scriptToolCall{}
	}
	call := &scriptToolCall{
		views:    make(chan agenthost.ToolViewFrame, 8),
		inputs:   make(chan agentcore.ToolInput, 16),
		detached: make(chan struct{}),
	}
	h.toolCalls[callID] = call
	return call
}

// endToolCall retires a call the way a real tool does: it leaves the host's
// table and its views stream closes, which hostmanager reads as end of life and
// turns into a tool.closed notification.
func (h *scriptHost) endToolCall(callID string) {
	h.mu.Lock()
	call := h.toolCalls[callID]
	delete(h.toolCalls, callID)
	h.mu.Unlock()
	if call != nil {
		close(call.views)
	}
}

// toolAttached reports whether hostmanager handed an attachment to callID.
func (h *scriptHost) toolAttached(callID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	call := h.toolCalls[callID]
	return call != nil && call.attached
}

// TestMiniredToolAttachmentFlow drives one remote attachment end to end over
// the real hostmanager + hosthttp stack (TC-TOOL-001/004/005/007/008 and
// TC-TOOL-015 at the adapter): tool.attach, tool.view control frames into
// Views, Send -> tool.input in FIFO order, tool.closed on call end, Detach ->
// tool.detach, and the Close teardown.
func TestMiniredToolAttachmentFlow(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	host := m.factory.last(t)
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

	// The call ends: tool.closed closes Views, Send answers ErrDetached, and the
	// ended call is no longer attachable.
	host.endToolCall("call-1")
	host.emit(agenthost.ToolEnd{RunID: "r1", ID: "call-1", OK: true, Result: "done"})
	expectViewsClosed(t, att.Views)
	if err := att.Send(agentcore.ToolInput{Kind: "key", Data: "z"}); !errors.Is(err, agenthost.ErrDetached) {
		t.Fatalf("Send after tool.closed = %v, want ErrDetached", err)
	}
	if _, err := h.AttachTool("call-1"); !errors.Is(err, agenthost.ErrNoSuchCall) {
		t.Fatalf("AttachTool on the ended call = %v, want ErrNoSuchCall", err)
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

	// Close tears down a still-live attachment: Views closes so a front-end
	// blocked on it unblocks instead of leaking.
	host.addToolCall("call-3")
	att3, err := h.AttachTool("call-3")
	if err != nil {
		t.Fatalf("AttachTool call-3: %v", err)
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

// TestMiniredAttachRefusals pins TC-TOOL-011 and TC-TOOL-014 over the real
// stack: an observer lease (never granted tools.attach) and an HTTP adapter
// without a control stream both answer ErrUnsupported, and neither disturbs the
// run or the tool call.
func TestMiniredAttachRefusals(t *testing.T) {
	t.Run("observer lease has no tools.attach", func(t *testing.T) {
		m := newMinired(t)
		c1 := m.connect(m.ownerTok)
		h1 := mustOpenHost(t, c1, Options{Cwd: m.cwd})
		sid := h1.sessionIDValue()
		host := m.factory.last(t)
		host.addToolCall("call-1")

		c2 := m.connect(m.obsTok)
		h2 := mustOpenHost(t, c2, Options{SessionID: sid})
		if h2.Role() != hostapi.RoleObserver {
			t.Fatalf("observer connection role = %q, want observer", h2.Role())
		}
		if h2.client.HasCapability(hostapi.CapToolsAttach) {
			t.Fatal("the observer lease was granted tools.attach")
		}
		if _, err := h2.AttachTool("call-1"); !errors.Is(err, agenthost.ErrUnsupported) {
			t.Fatalf("observer AttachTool = %v, want ErrUnsupported", err)
		}
		if host.toolAttached("call-1") {
			t.Fatal("a refused observer attach reached the tool")
		}

		// The refused attach does not disturb the run or the stream: both
		// attachments keep receiving live events.
		host.emit(agenthost.TextDelta{RunID: "r1", Delta: "still running"})
		for i, h := range []*Host{h1, h2} {
			ev := nextEvent(t, h, 10*time.Second)
			td, ok := ev.(agenthost.TextDelta)
			if !ok || td.Delta != "still running" {
				t.Fatalf("attachment %d event after the refused attach = %#v, want the live delta", i, ev)
			}
		}

		// The refused attach consumed nothing: the owner still attaches the same
		// call and gets the live attachment.
		att, err := h1.AttachTool("call-1")
		if err != nil {
			t.Fatalf("owner AttachTool after the observer refusal: %v", err)
		}
		if !host.toolAttached("call-1") {
			t.Fatal("the owner's AttachTool never reached the tool")
		}
		att.Detach()
		expectViewsClosed(t, att.Views)
	})

	t.Run("no HTTP control stream refuses attach and leaves the tool running", func(t *testing.T) {
		m := newMinired(t)
		c := m.connect(m.ownerTok)
		h := mustOpenHost(t, c, Options{Cwd: m.cwd})
		host := m.factory.last(t)
		call := host.addToolCall("call-1")

		// Without a control stream there is nowhere for tool.view/tool.closed to
		// arrive, so the adapter refuses before any RPC (TC-TOOL-014).
		dropSubscription(h)
		if _, err := h.AttachTool("call-1"); !errors.Is(err, agenthost.ErrUnsupported) {
			t.Fatalf("AttachTool without a control stream = %v, want ErrUnsupported", err)
		}
		if host.toolAttached("call-1") {
			t.Fatal("a refused attach reached the tool")
		}
		select {
		case <-call.detached:
			t.Fatal("the refused attach detached the tool")
		default:
		}

		// The run carries on: the live stream still delivers.
		host.emit(agenthost.TextDelta{RunID: "r1", Delta: "unaffected"})
		ev := nextEvent(t, h, 10*time.Second)
		if td, ok := ev.(agenthost.TextDelta); !ok || td.Delta != "unaffected" {
			t.Fatalf("event after the refused attach = %#v, want the live delta", ev)
		}
	})
}
