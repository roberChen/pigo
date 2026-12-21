package hostremote

// Regression tests for the P7 fix loop H delivery-gate / rebuild-queue
// coordination (spec-host-standard-interface §7.2). They pin three rules the
// adapter's sequenced-delivery path depends on:
//
//  1. A pending-buffer overflow while a rebuild is in flight is never silent:
//     the dropped frames are past the cursor, so the overflow raises
//     forceHistory AND queues the follow-up round (resyncAgain). Without the
//     queued round the Done of a run whose frames overflowed the buffer was
//     lost for good and the drop request stayed raised with nobody left to
//     consume it.
//
//  2. A rebuild owns the delivery gate itself (rebuildWith), whichever path
//     started it — the background resync loop or a direct lease-recovery
//     rebuild. The gate is closed before the first network call, so a live frame
//     delivered while the resume, history pages or command catalog are in flight
//     is buffered, never delivered: the commit cannot roll the cursor back
//     below frames the front-end already has, nor place the RebuildReady fence
//     after a post-rebuild frame. A failed direct rebuild has no retry loop of
//     its own, so it restores the gate, replays what it buffered and hands a
//     still-raised forceHistory to the normal coordinator as one fresh loop.
//
//  3. The loop's failure budget (three failed rounds, with backoff) is separate
//     from queued rounds: a round that succeeded with another request queued
//     behind it runs immediately, without backoff, and does not spend the
//     budget. After the final failure the gate stays closed on purpose and the
//     front-end is told exactly once. Stopping the adapter during the backoff
//     clears the loop's bookkeeping instead of leaving resyncBusy stuck.
//
// Finding 3 (applyAttach): the attach path used to discard the frames buffered
// while the gate was closed. They are now replayed against the settled cursor
// through the normal ordering rules, and a request raised during the attach
// (an overflow, a deferred resync) is scheduled once the gate is open. switchTo
// clears the drop/deferred flags with the cursor and buffer they belong to.
//
// The end-to-end fixtures run over the real minired stack (hostmanager +
// hosthttp + hostclient) behind gateProxy, which records every session.resume,
// can refuse or hold one, and can hold session.commands open so a rebuild can be
// stopped between its subscription and its commit (the rebuild fetches the
// command catalog after the resume and the subscribe, so the gate is closed and
// the new stream is live while it is held).

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// ---------- deterministic proxy ----------

// gateResumeCall is one session.resume the adapter sent, with the time the
// wrapper saw it (the retry-backoff assertion measures the gap between calls).
type gateResumeCall struct {
	resumeSeen
	at time.Time
}

// gateProxy sits between hostclient and the minired host's real HTTP handler.
// Every request is forwarded unchanged (with the Host header pinned to the inner
// listener, as hosthttp's browser gate requires). It records each session.resume
// and hands it to the test's hook, which may refuse it or hold it; it can also
// hold session.commands open until released.
type gateProxy struct {
	inner     http.Handler
	innerHost string
	srv       *httptest.Server

	mu   sync.Mutex
	seen []gateResumeCall
	hook func(n int, s resumeSeen) *hostapi.WireError

	cmdsMu      sync.Mutex
	holdCmds    bool
	cmdsSeen    chan struct{}
	cmdsRelease chan struct{}
	cmdsOnce    sync.Once
	releaseOnce sync.Once
}

func newGateProxy(t *testing.T, m *minired) *gateProxy {
	t.Helper()
	p := &gateProxy{
		inner:       m.srv.Handler(),
		innerHost:   m.srv.Addr(),
		cmdsSeen:    make(chan struct{}),
		cmdsRelease: make(chan struct{}),
	}
	p.srv = httptest.NewServer(p)
	t.Cleanup(p.srv.Close)
	// Registered after srv.Close so it runs first (cleanups run LIFO): a held
	// handler must be released before httptest.Server.Close waits for it, or a
	// failed assertion would hang the suite instead of failing it.
	t.Cleanup(p.releaseCommands)
	return p
}

// setHook installs the per-resume hook. n is the 1-based index of the resume in
// the order the adapter sent them.
func (p *gateProxy) setHook(fn func(n int, s resumeSeen) *hostapi.WireError) {
	p.mu.Lock()
	p.hook = fn
	p.mu.Unlock()
}

func (p *gateProxy) calls() []gateResumeCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]gateResumeCall(nil), p.seen...)
}

// holdCommands makes the next session.commands RPC block until releaseCommands.
func (p *gateProxy) holdCommands() {
	p.cmdsMu.Lock()
	p.holdCmds = true
	p.cmdsMu.Unlock()
}

// releaseCommands lets a held session.commands through (once) and lets any
// later one pass without blocking. Safe to call multiple times and from
// t.Cleanup.
func (p *gateProxy) releaseCommands() {
	p.cmdsMu.Lock()
	p.holdCmds = false
	p.cmdsMu.Unlock()
	p.releaseOnce.Do(func() { close(p.cmdsRelease) })
}

func (p *gateProxy) commandsSeenCh() <-chan struct{} { return p.cmdsSeen }

func (p *gateProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v2/rpc" && r.Method == http.MethodPost {
		body, err := io.ReadAll(r.Body)
		if err == nil {
			r.Body = io.NopCloser(bytes.NewReader(body))
			var req hostapi.Request
			if json.Unmarshal(body, &req) == nil {
				switch req.Method {
				case hostapi.MethodSessionResume:
					var params hostapi.WireSessionResumeParams
					_ = json.Unmarshal(req.Params, &params)
					seen := resumeSeen{
						includeHistory: params.IncludeHistory != nil && *params.IncludeHistory,
						subscribe:      params.Subscribe == nil || *params.Subscribe,
					}
					if params.AfterSeq != nil {
						seen.afterSeq, seen.hasAfterSeq = *params.AfterSeq, true
					}
					p.mu.Lock()
					p.seen = append(p.seen, gateResumeCall{resumeSeen: seen, at: time.Now()})
					n := len(p.seen)
					hook := p.hook
					p.mu.Unlock()
					if hook != nil {
						if werr := hook(n, seen); werr != nil {
							// An HTTP 200 carrying a JSON-RPC error object is what
							// the host answers an application refusal with (§4.5).
							w.Header().Set("Content-Type", "application/json")
							_ = json.NewEncoder(w).Encode(hostapi.ErrorResponse(req.ID, werr))
							return
						}
					}
				case hostapi.MethodSessionCommands:
					p.cmdsMu.Lock()
					hold := p.holdCmds
					p.cmdsMu.Unlock()
					if hold {
						p.cmdsOnce.Do(func() { close(p.cmdsSeen) })
						<-p.cmdsRelease
					}
				}
			}
		}
	}
	forward := r.Clone(r.Context())
	forward.Host = p.innerHost
	p.inner.ServeHTTP(w, forward)
}

// waitCommandsSeen waits until a held session.commands RPC reached the wrapper.
func waitCommandsSeen(t *testing.T, p *gateProxy) {
	t.Helper()
	select {
	case <-p.commandsSeenCh():
	case <-time.After(10 * time.Second):
		t.Fatal("the rebuild never reached session.commands")
	}
}

// ---------- event collector ----------

// gateEventLog drains h.Events() on its own goroutine so a test can assert on
// delivered events and event order while the adapter keeps delivering (the
// outbound queue is bounded, so a paused reader would overflow it).
type gateEventLog struct {
	mu     sync.Mutex
	events []agenthost.Event
}

func logHostEvents(h *Host) *gateEventLog {
	l := &gateEventLog{}
	go func() {
		for ev := range h.Events() {
			l.mu.Lock()
			l.events = append(l.events, ev)
			l.mu.Unlock()
		}
	}()
	return l
}

func (l *gateEventLog) snapshot() []agenthost.Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]agenthost.Event(nil), l.events...)
}

func (l *gateEventLog) waitFor(t *testing.T, what string, cond func([]agenthost.Event) bool) []agenthost.Event {
	t.Helper()
	var evs []agenthost.Event
	waitUntil(t, what, func() bool {
		evs = l.snapshot()
		return cond(evs)
	})
	return evs
}

func (l *gateEventLog) waitCount(t *testing.T, what, name string, min int) []agenthost.Event {
	t.Helper()
	return l.waitFor(t, what, func(evs []agenthost.Event) bool {
		return countGateEvents(evs, name) >= min
	})
}

// gateEventNames names each delivered event through the shared eventName helper.
func gateEventNames(evs []agenthost.Event) []string {
	out := make([]string, len(evs))
	for i, ev := range evs {
		out[i] = eventName(ev)
	}
	return out
}

// countGateEvents counts delivered events the way the stream sees them
// (unsequenced notices included as their type name).
func countGateEvents(evs []agenthost.Event, name string) int {
	n := 0
	for _, ev := range evs {
		if eventName(ev) == name {
			n++
		}
	}
	return n
}

// gateNotices returns the text of every delivered Notice starting with prefix.
func gateNotices(evs []agenthost.Event, prefix string) []string {
	var out []string
	for _, ev := range evs {
		if n, ok := ev.(agenthost.Notice); ok && strings.HasPrefix(n.Text, prefix) {
			out = append(out, n.Text)
		}
	}
	return out
}

// ---------- gate state helpers ----------

// seqState is a snapshot of the delivery-gate and rebuild bookkeeping taken
// under seqMu (the only lock that guards it).
type seqState struct {
	gate, resyncBusy, rebuilding, resyncAgain, forceHistory bool
	pending                                                 int
	cursor, gen                                             uint64
}

func readSeqState(h *Host) seqState {
	h.seqMu.Lock()
	defer h.seqMu.Unlock()
	return seqState{
		gate:         h.gate,
		resyncBusy:   h.resyncBusy,
		rebuilding:   h.rebuilding,
		resyncAgain:  h.resyncAgain,
		forceHistory: h.forceHistory,
		pending:      len(h.pending),
		cursor:       h.lastSeq,
		gen:          h.forceHistoryGen,
	}
}

// waitSequencedIdle waits until no gate owner, no queued round and no resync
// loop is left — the state every rebuild path must settle to. None of the
// handoffs publish an idle window before their next loop starts: the promotion
// paths set resyncBusy under seqMu before launching, so a settled observation
// cannot miss a round that is still coming.
func waitSequencedIdle(t *testing.T, h *Host, what string) seqState {
	t.Helper()
	waitUntil(t, what, func() bool {
		st := readSeqState(h)
		return !st.gate && !st.resyncBusy && !st.rebuilding && !st.resyncAgain
	})
	return readSeqState(h)
}

// awaitRebuildSnapshot takes the newest authoritative snapshot a full rebuild
// published (the channel keeps one; a newer rebuild supersedes an undelivered
// one).
func awaitRebuildSnapshot(t *testing.T, h *Host, within time.Duration) agenthost.RebuildSnapshot {
	t.Helper()
	select {
	case snap := <-h.Rebuilds():
		return snap
	case <-time.After(within):
		t.Fatal("the full rebuild delivered no authoritative snapshot")
		return agenthost.RebuildSnapshot{}
	}
}

// requireNoRebuildSnapshot asserts that no full rebuild snapshot was published.
func requireNoRebuildSnapshot(t *testing.T, h *Host) {
	t.Helper()
	select {
	case snap := <-h.Rebuilds():
		t.Fatalf("unexpected authoritative rebuild snapshot: %+v", snap)
	default:
	}
}

// gateFenceGens returns the generations of every RebuildReady fence delivered
// so far, in arrival order.
func gateFenceGens(evs []agenthost.Event) []uint64 {
	var out []uint64
	for _, ev := range evs {
		if rr, ok := ev.(agenthost.RebuildReady); ok {
			out = append(out, rr.Generation)
		}
	}
	return out
}

func snapshotHistoryText(history agentcore.MessageList) string {
	var b strings.Builder
	for _, msg := range history {
		switch m := msg.(type) {
		case agentcore.UserMessage:
			b.WriteString(agentcore.ContentToText(m.Content))
		case *agentcore.UserMessage:
			b.WriteString(agentcore.ContentToText(m.Content))
		case agentcore.AssistantMessage:
			b.WriteString(agentcore.ContentToText(m.Content))
		case *agentcore.AssistantMessage:
			b.WriteString(agentcore.ContentToText(m.Content))
		}
		b.WriteString("\n")
	}
	return b.String()
}

// gateEv builds one sequenced wire frame for the white-box tests, whose session
// id is the stub host's "sess-1".
func gateEv(typ, epoch string, seq uint64, data string) hostapi.WireEvent {
	return hostapi.WireEvent{Type: typ, SessionID: "sess-1", Epoch: epoch, Seq: seq, Data: json.RawMessage(data)}
}

// ---------- unit: queueing rules (cheap, no transport) ----------

// TestPendingOverflowQueuesTheNextRound pins the first half of Finding 1 at the
// raising site: bufferLocked records the drop (forceHistory) AND queues the
// follow-up round (resyncAgain). Only the overflow does that — a frame that
// still fits the buffer must not request a round.
func TestPendingOverflowQueuesTheNextRound(t *testing.T) {
	h := newUnitHost()

	h.seqMu.Lock()
	h.gate = true
	for i := 0; i < pendingCap; i++ {
		h.bufferLocked(wireEv(hostapi.EventTypeTextDelta, "e1", uint64(i+1), `{"delta":"x"}`))
	}
	if h.resyncAgain || h.forceHistory {
		h.seqMu.Unlock()
		t.Fatal("buffering up to pendingCap raised a drop or queued a round")
	}
	// The first frame past the cap is dropped: the stream is marked untrusted
	// and exactly one follow-up round is queued for whichever owner holds the
	// gate (a running loop, a direct rebuild, or applyAttach).
	h.bufferLocked(wireEv(hostapi.EventTypeTextDelta, "e1", uint64(pendingCap+1), `{"delta":"dropped"}`))
	raised, queued, gen := h.forceHistory, h.resyncAgain, h.forceHistoryGen
	h.seqMu.Unlock()

	if !raised {
		t.Fatal("a pending-buffer overflow did not raise forceHistory")
	}
	if !queued {
		t.Fatal("a pending-buffer overflow did not queue the next round (resyncAgain)")
	}
	if gen != 1 {
		t.Fatalf("forceHistoryGen = %d, want 1", gen)
	}
}

// TestStartResyncQueuesBehindTheGateOwner pins the ownership decision in
// startResync: a closed gate alone does not tell an attach from a rebuild, so a
// rebuild in flight (rebuilding, whether a loop round or a direct lease
// recovery) or a running loop queues the request as one follow-up round, and an
// attach-owned gate defers it for applyAttach. None of these launch a goroutine.
func TestStartResyncQueuesBehindTheGateOwner(t *testing.T) {
	t.Run("a direct rebuild owns the closed gate", func(t *testing.T) {
		h := newUnitHost()
		h.seqMu.Lock()
		h.gate = true
		h.rebuilding = true
		h.seqMu.Unlock()

		h.startResync(hostapi.ResyncOverflow)

		st := readSeqState(h)
		if !st.resyncAgain || st.resyncBusy || !st.gate {
			t.Fatalf("state after startResync = %+v, want the request queued (resyncAgain) behind the direct rebuild, no loop", st)
		}
	})

	t.Run("a resync loop between rounds owns the closed gate", func(t *testing.T) {
		h := newUnitHost()
		h.seqMu.Lock()
		h.gate = true
		h.resyncBusy = true
		h.seqMu.Unlock()

		h.startResync(hostapi.ResyncOverflow)

		st := readSeqState(h)
		if !st.resyncAgain || !st.resyncBusy || !st.gate {
			t.Fatalf("state after startResync = %+v, want the request folded into the running loop", st)
		}
	})

	t.Run("an attach owns the closed gate", func(t *testing.T) {
		h := newUnitHost()
		h.seqMu.Lock()
		h.gate = true // attach: gate closed, nothing rebuilding, no loop
		h.seqMu.Unlock()

		h.startResync(hostapi.ResyncOverflow)

		st := readSeqState(h)
		if !st.resyncAgain || st.resyncBusy || !st.gate {
			t.Fatalf("state after startResync = %+v, want a deferred request for applyAttach, no loop", st)
		}
	})
}

// TestMaybePromoteLockedPromotesOnlyWhenIdle pins the direct-rebuild epilogue's
// handoff: a request queued while a direct rebuild ran becomes one fresh loop
// when nothing else owns it (and the handoff closes the gate atomically with
// taking the loop, so no live frame is delivered before the loop starts), a
// running loop keeps its own queued round, and a stopped adapter never starts
// one.
func TestMaybePromoteLockedPromotesOnlyWhenIdle(t *testing.T) {
	t.Run("promotes a queued round when no loop is running", func(t *testing.T) {
		h := newUnitHost()
		h.seqMu.Lock()
		h.resyncAgain = true
		token, promote := h.maybePromoteLocked()
		busy, again, gate := h.resyncBusy, h.resyncAgain, h.gate
		h.seqMu.Unlock()
		if !promote || !busy || again {
			t.Fatalf("promote=%v resyncBusy=%v resyncAgain=%v, want the queued round promoted to a busy loop", promote, busy, again)
		}
		if token == 0 {
			t.Fatal("the promoted round got no loop ownership token")
		}
		if !gate {
			t.Fatal("the promotion left the gate open: a live frame could be delivered before the new loop starts")
		}
	})

	t.Run("leaves a running loop's queued round to the loop", func(t *testing.T) {
		h := newUnitHost()
		h.seqMu.Lock()
		h.resyncBusy = true
		h.resyncAgain = true
		_, promote := h.maybePromoteLocked()
		busy, again := h.resyncBusy, h.resyncAgain
		h.seqMu.Unlock()
		if promote {
			t.Fatal("maybePromoteLocked started a second loop while one was running")
		}
		if !busy || !again {
			t.Fatalf("state = busy:%v again:%v, want the running loop's queued round untouched", busy, again)
		}
	})

	t.Run("never promotes a stopped adapter", func(t *testing.T) {
		h := newUnitHost()
		h.qmu.Lock()
		h.qClosed = true
		h.qmu.Unlock()
		h.seqMu.Lock()
		h.resyncAgain = true
		_, promote := h.maybePromoteLocked()
		busy, again := h.resyncBusy, h.resyncAgain
		h.seqMu.Unlock()
		if promote || busy {
			t.Fatalf("promote=%v resyncBusy=%v on a stopped adapter, want no loop", promote, busy)
		}
		if !again {
			t.Fatal("the queued request was discarded by a stopped adapter")
		}
	})
}

// TestApplyAttachReplaysPendingAndHonoursDeferredWork pins Finding 3 in the
// attach path against the loopback stub host (deterministic: no SSE, no real
// rebuild race): the frames buffered while the gate was closed are re-checked
// against the settled cursor instead of being discarded, and what could not be
// honoured during the attach (a deferred request, a still-raised drop) is
// scheduled once the gate is open.
func TestApplyAttachReplaysPendingAndHonoursDeferredWork(t *testing.T) {
	ctx := context.Background()
	ownerAttach := func() attachResult {
		return attachResult{sessionID: "sess-1", role: hostapi.RoleOwner, epoch: "e1"}
	}

	t.Run("clean pending opens the gate with no extra round or RPC", func(t *testing.T) {
		stub := newRPCStub(t)
		h := newStubHost(t, stub)
		h.seqMu.Lock()
		h.gate = true
		h.seqMu.Unlock()

		if err := h.applyAttach(ctx, ownerAttach()); err != nil {
			t.Fatalf("applyAttach: %v", err)
		}
		st := readSeqState(h)
		if st.gate || st.pending != 0 || st.resyncBusy || st.rebuilding || st.resyncAgain || st.forceHistory {
			t.Fatalf("state after a clean attach = %+v, want an open gate and no queued work", st)
		}
		if n := len(stub.requests(hostapi.MethodSessionResume)); n != 0 {
			t.Fatalf("applyAttach sent %d session.resume calls, want 0", n)
		}
		if q := drainQueue(h); len(q) != 0 {
			t.Fatalf("applyAttach delivered %v, want no events", gateEventNames(q))
		}
	})

	t.Run("buffered frames are re-checked against the settled cursor", func(t *testing.T) {
		stub := newRPCStub(t)
		h := newStubHost(t, stub)
		h.seqMu.Lock()
		h.gate = true
		// The reply settled the cursor at 1 (replayFrom 2). Frame 1 is therefore a
		// duplicate the reply already covered, 2 and 3 are contiguous, and the
		// repeated 3 is a duplicate of a replayed frame.
		h.pending = []hostapi.WireEvent{
			gateEv(hostapi.EventTypeTextDelta, "e1", 1, `{"delta":"covered"}`),
			gateEv(hostapi.EventTypeTextDelta, "e1", 2, `{"delta":"live"}`),
			gateEv(hostapi.EventTypeTextDelta, "e1", 3, `{"delta":"more"}`),
			gateEv(hostapi.EventTypeTextDelta, "e1", 3, `{"delta":"repeat"}`),
		}
		h.seqMu.Unlock()

		res := ownerAttach()
		res.replayFrom = 2
		res.replayTo = 1
		if err := h.applyAttach(ctx, res); err != nil {
			t.Fatalf("applyAttach: %v", err)
		}

		q := drainQueue(h)
		if len(q) != 2 {
			t.Fatalf("delivered %d frames (%v), want only the two contiguous ones", len(q), gateEventNames(q))
		}
		for i, want := range []string{"live", "more"} {
			td, ok := q[i].(agenthost.TextDelta)
			if !ok || td.Delta != want {
				t.Fatalf("frame %d = %#v, want TextDelta %q", i, q[i], want)
			}
		}
		st := readSeqState(h)
		if st.gate || st.pending != 0 || st.cursor != 3 {
			t.Fatalf("state after replay = %+v, want an open gate, empty buffer and cursor 3", st)
		}
		if st.resyncBusy || st.rebuilding || st.resyncAgain {
			t.Fatalf("replaying contiguous frames started a resync: %+v", st)
		}
	})

	t.Run("a request deferred during the attach is scheduled once the gate opens", func(t *testing.T) {
		stub := newRPCStub(t)
		h := newStubHost(t, stub)
		h.seqMu.Lock()
		h.gate = true
		h.resyncAgain = true
		h.seqMu.Unlock()

		if err := h.applyAttach(ctx, ownerAttach()); err != nil {
			t.Fatalf("applyAttach: %v", err)
		}
		waitSequencedIdle(t, h, "the deferred resync settled")

		reqs := stub.requests(hostapi.MethodSessionResume)
		if len(reqs) != 1 {
			t.Fatalf("session.resume calls = %d, want exactly 1 for the deferred request", len(reqs))
		}
		var p hostapi.WireSessionResumeParams
		if err := json.Unmarshal(reqs[0].Params, &p); err != nil {
			t.Fatalf("decode resume params: %v", err)
		}
		if p.IncludeHistory != nil && *p.IncludeHistory {
			t.Fatalf("deferred resync asked for history: %+v, want an incremental resume", p)
		}
		if p.AfterSeq == nil || *p.AfterSeq != 0 {
			t.Fatalf("deferred resync afterSeq = %v, want 0 (the settled cursor)", p.AfterSeq)
		}
	})

	t.Run("a still-raised drop schedules a forced-history resync", func(t *testing.T) {
		stub := newRPCStub(t)
		stub.on(hostapi.MethodSessionResume, func(raw json.RawMessage) (any, *hostapi.WireError) {
			var p hostapi.WireSessionResumeParams
			_ = json.Unmarshal(raw, &p)
			res := hostapi.WireResumeResult{Epoch: "e1", Replay: []hostapi.WireEvent{}}
			if p.IncludeHistory != nil && *p.IncludeHistory {
				empty := hostapi.WireMessageList{}
				complete := true
				next := 0
				res.History = &empty
				res.HistoryComplete = &complete
				res.HistoryNextOffset = &next
				res.Partial = &hostapi.WirePartial{RunID: "r1", UserPrompt: "go", Text: "tail"}
			}
			return res, nil
		})
		h := newStubHost(t, stub)
		h.seqMu.Lock()
		h.gate = true
		// The overflow that happened during the attach: drop raised, cursor past
		// the lost frame.
		h.markForceHistoryLocked()
		h.seqMu.Unlock()

		if err := h.applyAttach(ctx, ownerAttach()); err != nil {
			t.Fatalf("applyAttach: %v", err)
		}
		st := waitSequencedIdle(t, h, "the forced-history resync after the attach settled")

		if st.forceHistory {
			t.Fatalf("forceHistory is still raised after the forced-history rebuild committed: %+v", st)
		}
		reqs := stub.requests(hostapi.MethodSessionResume)
		if len(reqs) != 2 {
			t.Fatalf("session.resume calls = %d, want 2 (incremental then forced history)", len(reqs))
		}
		var second hostapi.WireSessionResumeParams
		if err := json.Unmarshal(reqs[1].Params, &second); err != nil {
			t.Fatalf("decode forced-history resume params: %v", err)
		}
		if second.IncludeHistory == nil || !*second.IncludeHistory {
			t.Fatalf("second resume = %+v, want includeHistory:true", second)
		}
		if second.AfterSeq == nil || *second.AfterSeq != 0 {
			t.Fatalf("forced-history resume afterSeq = %v, want 0", second.AfterSeq)
		}

		snap := awaitRebuildSnapshot(t, h, time.Second)
		if snap.Tail == nil || snap.Tail.RunID != "r1" || snap.Tail.Prompt != "go" || snap.Tail.Text != "tail" {
			t.Fatalf("snapshot tail = %+v, want the authoritative r1 tail", snap.Tail)
		}
		q := drainQueue(h)
		fences := gateFenceGens(q)
		if len(fences) != 1 || fences[0] != snap.Generation {
			t.Fatalf("queued fences = %v, want one RebuildReady carrying the snapshot's generation %d", fences, snap.Generation)
		}
	})
}

// ---------- minired: Finding 1 ----------

// TestPendingOverflowDuringLoopRebuildQueuesForcedHistoryRound is the reviewer's
// pending-overflow-during-rebuild scenario with the fixed invariants: a resync
// loop round is held between its subscription and its commit; live frames pile
// up in the bounded pending buffer until the two frames that end the run (a
// delta and Done) overflow it. The overflow must queue a second, forced-history
// round — without it the Done was dropped for good, the cursor stopped short of
// the host sequence and forceHistory stayed raised with no loop left to consume
// it.
func TestPendingOverflowDuringLoopRebuildQueuesForcedHistoryRound(t *testing.T) {
	m := newMinired(t)
	proxy := newGateProxy(t, m)
	c := connectThrough(t, proxy.srv.URL, m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	host := m.factory.last(t)
	seedCommittedAndInFlightTurn(t, h, host) // seq 1..4, cursor 4
	log := logHostEvents(h)

	proxy.holdCommands()
	h.startResync("test-gap")
	waitCommandsSeen(t, proxy)

	// Fill the pending buffer, then drop a delta and the run's Done.
	for i := 0; i < pendingCap; i++ {
		host.emit(agenthost.TextDelta{RunID: "r2", Delta: "x"})
	}
	host.emit(agenthost.TextDelta{RunID: "r2", Delta: "dropped-delta"})
	host.emit(agenthost.Done{RunID: "r2"})
	// Both dropped frames are past the cap, so the generation counts them both:
	// observing gen 2 proves the adapter saw the Done before the rebuild commits.
	waitUntil(t, "the pending overflow and the dropped Done were both recorded", func() bool {
		return readSeqState(h).gen >= 2
	})
	if st := readSeqState(h); st.cursor != 4 {
		t.Fatalf("cursor during the gated round = %d, want 4: no frame may be delivered while the gate is closed", st.cursor)
	}
	proxy.releaseCommands()

	const hostSeq = uint64(4 + pendingCap + 2) // seed 4 + buffered cap + 2 dropped
	st := waitSequencedIdle(t, h, "the queued forced-history round settles")
	if st.forceHistory {
		t.Fatal("the pending overflow's drop request is still raised: no queued round consumed it")
	}
	if st.cursor != hostSeq {
		t.Fatalf("cursor after the queued round = %d, want %d (past the dropped frames; a short cursor is the lost Done)", st.cursor, hostSeq)
	}

	// A forced-history round ran behind the first (incremental) one: the history
	// resume is preceded by an incremental resume in the same round.
	calls := proxy.calls()
	if len(calls) < 3 {
		t.Fatalf("session.resume calls = %d (%+v), want at least 3: round 1's incremental resume and round 2's (incremental, forced history)", len(calls), calls)
	}
	if calls[0].includeHistory || !calls[0].hasAfterSeq || calls[0].afterSeq != 4 {
		t.Fatalf("round 1's first resume = %+v, want an incremental resume from cursor 4", calls[0])
	}
	histAt := -1
	for i, call := range calls {
		if call.includeHistory && call.hasAfterSeq && call.afterSeq == 0 {
			histAt = i
			break
		}
	}
	if histAt < 1 {
		t.Fatalf("no queued forced-history resume (includeHistory:true from afterSeq 0) ran: %+v", calls)
	}
	if calls[histAt-1].includeHistory {
		t.Fatalf("the resume before the history resume = %+v, want its round's incremental resume", calls[histAt-1])
	}

	// The authoritative snapshot ends the run: nil tail, committed history in
	// the snapshot, a fence in the stream and no restated Done.
	log.waitCount(t, "the forced-history round published its RebuildReady fence", "rebuild.ready", 1)
	events := log.snapshot()
	if n := countGateEvents(events, "done"); n != 0 {
		t.Fatalf("delivered %d Done frames, want 0: the dropped Done is carried by the snapshot's nil tail", n)
	}
	for _, ev := range events {
		if td, ok := ev.(agenthost.TextDelta); ok && td.Delta != "x" {
			t.Fatalf("delivered an unexpected delta %q: only buffered frames may be replayed", td.Delta)
		}
	}
	if notices := gateNotices(events, "could not resynchronize"); len(notices) != 0 {
		t.Fatalf("unexpected resync failure notice: %q", notices)
	}
	snap := awaitRebuildSnapshot(t, h, 5*time.Second)
	if snap.Tail != nil {
		t.Fatalf("snapshot tail = %+v, want nil: the run ended before the authoritative snapshot", snap.Tail)
	}
	if hist := snapshotHistoryText(snap.History); !strings.Contains(hist, "committed answer") {
		t.Fatalf("snapshot history = %q, want the committed turn", hist)
	}
	fences := gateFenceGens(events)
	if last := fences[len(fences)-1]; last != snap.Generation {
		t.Fatalf("newest fence generation = %d, want the snapshot's %d (fences %v)", last, snap.Generation, fences)
	}
}

// ---------- minired: Finding 2 ----------

// TestDirectRebuildOwnsTheGateDuringLeaseRecovery is the reviewer's
// lease-recovery-gate-rollback scenario with the fixed invariants.
// recoverLeaseLocked calls h.rebuild() directly, outside the resync loop, with
// forceHistory already raised by the drop that made the stream untrusted. While
// that rebuild is held between its resumes and its commit, live frames arrive
// on the new subscription: the rebuild owns the gate, so they must be buffered
// — the cursor must not advance past what the front-end has, the commit must
// not roll it back, the snapshot's RebuildReady fence must come first, and the
// buffered frames are replayed after it in order.
func TestDirectRebuildOwnsTheGateDuringLeaseRecovery(t *testing.T) {
	m := newMinired(t)
	proxy := newGateProxy(t, m)
	c := connectThrough(t, proxy.srv.URL, m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	host := m.factory.last(t)
	seedCommittedAndInFlightTurn(t, h, host) // seq 1..4, cursor 4

	// The state lease recovery calls h.rebuild() in: a local drop has raised
	// forceHistory, no background loop is running.
	h.seqMu.Lock()
	h.markForceHistoryLocked()
	h.seqMu.Unlock()

	log := logHostEvents(h)
	proxy.holdCommands()
	done := make(chan error, 1)
	go func() { done <- h.rebuild() }()
	waitCommandsSeen(t, proxy)

	// Live frames the new subscription delivers while the rebuild is held must
	// be buffered, never delivered.
	host.emit(agenthost.TextDelta{RunID: "r2", Delta: "after"})
	host.emit(agenthost.Done{RunID: "r2"})
	waitUntil(t, "the live frames were buffered behind the rebuild's gate", func() bool {
		st := readSeqState(h)
		return st.pending == 2 && st.cursor == 4 && st.rebuilding
	})
	if evs := log.snapshot(); len(evs) != 0 {
		t.Fatalf("events delivered while the rebuild held the gate: %v", gateEventNames(evs))
	}

	proxy.releaseCommands()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("direct rebuild: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the direct rebuild did not return")
	}
	log.waitCount(t, "the buffered post-rebuild frames were replayed", "done", 1)

	st := readSeqState(h)
	if st.cursor != 6 {
		t.Fatalf("cursor after the direct rebuild = %d, want 6 (no rollback and no loss: the host emitted through seq 6)", st.cursor)
	}
	if st.gate || st.resyncBusy || st.rebuilding || st.resyncAgain || st.forceHistory || st.pending != 0 {
		t.Fatalf("state after the direct rebuild = %+v, want an open gate, empty buffer and no queued work", st)
	}

	calls := proxy.calls()
	if len(calls) != 2 {
		t.Fatalf("session.resume calls = %d (%+v), want 2: the incremental resume then the forced-history one", len(calls), calls)
	}
	if calls[0].includeHistory || !calls[0].hasAfterSeq || calls[0].afterSeq != 4 {
		t.Fatalf("first resume = %+v, want an incremental resume from cursor 4", calls[0])
	}
	if !calls[1].includeHistory || !calls[1].hasAfterSeq || calls[1].afterSeq != 0 {
		t.Fatalf("second resume = %+v, want includeHistory:true from afterSeq 0", calls[1])
	}

	events := log.snapshot()
	names := gateEventNames(events)
	if len(names) != 3 || names[0] != "rebuild.ready" || names[1] != "text.delta" || names[2] != "done" {
		t.Fatalf("event order = %v, want [rebuild.ready text.delta done]: the fence must precede every post-rebuild frame", names)
	}
	snap := awaitRebuildSnapshot(t, h, 5*time.Second)
	fence, ok := events[0].(agenthost.RebuildReady)
	if !ok || fence.Generation != snap.Generation {
		t.Fatalf("first event = %#v, want the RebuildReady fence carrying the snapshot's generation %d", events[0], snap.Generation)
	}
	// The snapshot is the host state at the history resume (before the two live
	// frames); the replayed frames extend it in order.
	if snap.Tail == nil || snap.Tail.RunID != "r2" || snap.Tail.Prompt != "next" || snap.Tail.Text != "hel" || snap.Tail.Thinking != "weighing" {
		t.Fatalf("snapshot tail = %+v, want the unfinished turn r2 (prompt next, text hel, thinking weighing)", snap.Tail)
	}
	if len(snap.Tail.Tools) != 1 || snap.Tail.Tools[0].ID != "t1" || snap.Tail.Tools[0].Status != "running" {
		t.Fatalf("snapshot tail tools = %+v, want the one running t1 call", snap.Tail.Tools)
	}
	if td, ok := events[1].(agenthost.TextDelta); !ok || td.Delta != "after" || td.RunID != "r2" {
		t.Fatalf("event after the fence = %#v, want only TextDelta after", events[1])
	}
}

// TestResyncRequestedDuringDirectRebuildIsPromotedToALoop pins the second half
// of the ownership rule: a resync request (here an overflow) raised while a
// direct h.rebuild() holds the gate is queued (resyncAgain), not mistaken for an
// attach and dropped. When the direct rebuild commits, the queued request is
// promoted to a fresh resync loop that asks for authoritative history.
func TestResyncRequestedDuringDirectRebuildIsPromotedToALoop(t *testing.T) {
	m := newMinired(t)
	proxy := newGateProxy(t, m)
	c := connectThrough(t, proxy.srv.URL, m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	host := m.factory.last(t)
	seedCommittedAndInFlightTurn(t, h, host) // seq 1..4, cursor 4
	log := logHostEvents(h)

	proxy.holdCommands()
	done := make(chan error, 1)
	go func() { done <- h.rebuild() }()
	waitCommandsSeen(t, proxy)

	host.emit(agenthost.TextDelta{RunID: "r2", Delta: "after"})
	host.emit(agenthost.Done{RunID: "r2"})
	waitUntil(t, "the live frames were buffered behind the direct rebuild's gate", func() bool {
		st := readSeqState(h)
		return st.pending == 2 && st.cursor == 4 && st.rebuilding
	})

	// Raised while the direct rebuild owns the gate: must be queued.
	h.overflowResync()
	if st := readSeqState(h); !st.resyncAgain || st.resyncBusy || !st.rebuilding || !st.gate || !st.forceHistory {
		t.Fatalf("state after the in-flight overflow request = %+v, want resyncAgain queued behind the direct rebuild (no loop yet)", st)
	}

	proxy.releaseCommands()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("direct rebuild: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the direct rebuild did not return")
	}

	st := waitSequencedIdle(t, h, "the promoted forced-history loop settles")
	if st.cursor != 6 || st.forceHistory {
		t.Fatalf("state after the promoted loop = %+v, want cursor 6 and forceHistory consumed", st)
	}
	calls := proxy.calls()
	if len(calls) != 3 {
		t.Fatalf("session.resume calls = %d (%+v), want 3: the direct rebuild's incremental resume and the promoted round's (incremental, forced history)", len(calls), calls)
	}
	if calls[0].includeHistory || !calls[0].hasAfterSeq || calls[0].afterSeq != 4 {
		t.Fatalf("direct rebuild resume = %+v, want incremental from cursor 4", calls[0])
	}
	if calls[1].includeHistory || !calls[1].hasAfterSeq || calls[1].afterSeq != 6 {
		t.Fatalf("promoted round's first resume = %+v, want incremental from cursor 6", calls[1])
	}
	if !calls[2].includeHistory || !calls[2].hasAfterSeq || calls[2].afterSeq != 0 {
		t.Fatalf("promoted round's history resume = %+v, want includeHistory:true from afterSeq 0", calls[2])
	}

	log.waitCount(t, "the promoted loop published its snapshot fence", "rebuild.ready", 1)
	events := log.snapshot()
	names := gateEventNames(events)
	if len(names) != 3 || names[0] != "text.delta" || names[1] != "done" || names[2] != "rebuild.ready" {
		t.Fatalf("event order = %v, want [text.delta done rebuild.ready]", names)
	}
	snap := awaitRebuildSnapshot(t, h, 5*time.Second)
	if snap.Tail != nil {
		t.Fatalf("snapshot tail = %+v, want nil: the run ended before the promoted round's snapshot", snap.Tail)
	}
	if hist := snapshotHistoryText(snap.History); !strings.Contains(hist, "committed answer") {
		t.Fatalf("snapshot history = %q, want the committed turn", hist)
	}
	if fences := gateFenceGens(events); fences[0] != snap.Generation {
		t.Fatalf("fence generation = %d, want the snapshot's %d", fences[0], snap.Generation)
	}
	if notices := gateNotices(events, "could not resynchronize"); len(notices) != 0 {
		t.Fatalf("unexpected resync failure notice: %q", notices)
	}
}

// TestFailedDirectRebuildRestoresGateAndPromotesOnlyWhenHistoryIsForced pins
// the failure half of a direct rebuild (a lease recovery's resume is refused):
// it has no retry loop of its own, so it must restore the gate and replay the
// frames it buffered — the stream must not be left gated or lose them. A drop
// request that is still raised is handed to the normal coordinator as one fresh
// forced-history loop; without one, nothing else may be started.
func TestFailedDirectRebuildRestoresGateAndPromotesOnlyWhenHistoryIsForced(t *testing.T) {
	// setup runs a direct rebuild whose first resume is held and then refused,
	// with two live frames emitted while it is held.
	setup := func(t *testing.T, forceHistory bool) (*Host, *gateProxy, *gateEventLog) {
		t.Helper()
		m := newMinired(t)
		proxy := newGateProxy(t, m)
		c := connectThrough(t, proxy.srv.URL, m.ownerTok)
		h := mustOpenHost(t, c, Options{Cwd: m.cwd})
		host := m.factory.last(t)
		seedCommittedAndInFlightTurn(t, h, host) // seq 1..4, cursor 4
		log := logHostEvents(h)
		if forceHistory {
			h.seqMu.Lock()
			h.markForceHistoryLocked()
			h.seqMu.Unlock()
		}

		reached := make(chan struct{})
		releaseCh := make(chan struct{})
		var once, relOnce sync.Once
		release := func() { relOnce.Do(func() { close(releaseCh) }) }
		t.Cleanup(release)
		proxy.setHook(func(n int, _ resumeSeen) *hostapi.WireError {
			if n == 1 {
				once.Do(func() { close(reached) })
				<-releaseCh
				return hostapi.NewError(hostapi.ErrCodeUnavailable, "injected: direct rebuild resume refused")
			}
			return nil
		})

		done := make(chan error, 1)
		go func() { done <- h.rebuild() }()
		select {
		case <-reached:
		case <-time.After(10 * time.Second):
			t.Fatal("the direct rebuild never reached its first session.resume")
		}
		// Live frames arrive while the rebuild is held; the rebuild owns the
		// gate, so they must be buffered, not delivered.
		host.emit(agenthost.TextDelta{RunID: "r2", Delta: "after"})
		host.emit(agenthost.Done{RunID: "r2"})
		waitUntil(t, "the live frames were buffered behind the failing rebuild's gate", func() bool {
			st := readSeqState(h)
			return st.pending == 2 && st.cursor == 4 && st.rebuilding
		})
		release()
		var err error
		select {
		case err = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the failing direct rebuild did not return")
		}
		if err == nil {
			t.Fatal("the refused direct rebuild returned nil, want the host's error")
		}
		return h, proxy, log
	}

	t.Run("buffered frames are replayed and no loop is started", func(t *testing.T) {
		h, proxy, log := setup(t, false)

		events := log.waitCount(t, "the buffered frames were replayed after the failed rebuild", "done", 1)
		names := gateEventNames(events)
		if len(names) != 2 || names[0] != "text.delta" || names[1] != "done" {
			t.Fatalf("events after the failed direct rebuild = %v, want [text.delta done]", names)
		}
		st := readSeqState(h)
		if st.gate || st.pending != 0 || st.rebuilding || st.resyncBusy || st.resyncAgain || st.forceHistory {
			t.Fatalf("state after the failed direct rebuild = %+v, want a restored open gate, empty buffer and no follow-up", st)
		}
		if st.cursor != 6 {
			t.Fatalf("cursor after replaying the buffered frames = %d, want 6", st.cursor)
		}
		if calls := proxy.calls(); len(calls) != 1 {
			t.Fatalf("session.resume calls = %d (%+v), want only the failed attempt", len(calls), calls)
		}
		if n := countGateEvents(events, "rebuild.ready"); n != 0 {
			t.Fatalf("published %d RebuildReady fences without a full rebuild", n)
		}
		// The failure was returned to the caller (the lease recovery), not
		// reported as an unrecoverable resync.
		if notices := gateNotices(events, "could not resynchronize"); len(notices) != 0 {
			t.Fatalf("unexpected resync failure notice: %q", notices)
		}
		requireNoRebuildSnapshot(t, h)
	})

	t.Run("a raised drop request promotes a forced-history loop", func(t *testing.T) {
		h, proxy, log := setup(t, true)

		st := waitSequencedIdle(t, h, "the promoted forced-history loop settles")
		if st.forceHistory {
			t.Fatal("forceHistory is still raised after the promoted loop committed authoritative history")
		}
		if st.cursor != 6 {
			t.Fatalf("cursor after the promoted loop = %d, want 6", st.cursor)
		}
		calls := proxy.calls()
		if len(calls) != 3 {
			t.Fatalf("session.resume calls = %d (%+v), want 3: the refused attempt, the promoted round's incremental resume and its forced-history resume", len(calls), calls)
		}
		if calls[0].includeHistory || !calls[0].hasAfterSeq || calls[0].afterSeq != 4 {
			t.Fatalf("failed attempt's resume = %+v, want an incremental resume from cursor 4", calls[0])
		}
		if calls[1].includeHistory || !calls[1].hasAfterSeq || calls[1].afterSeq != 6 {
			t.Fatalf("promoted round's first resume = %+v, want incremental from cursor 6 (after the buffered frames were replayed)", calls[1])
		}
		if !calls[2].includeHistory || !calls[2].hasAfterSeq || calls[2].afterSeq != 0 {
			t.Fatalf("promoted round's history resume = %+v, want includeHistory:true from afterSeq 0", calls[2])
		}

		log.waitCount(t, "the promoted loop published its snapshot fence", "rebuild.ready", 1)
		events := log.snapshot()
		names := gateEventNames(events)
		if len(names) != 3 || names[0] != "text.delta" || names[1] != "done" || names[2] != "rebuild.ready" {
			t.Fatalf("event order = %v, want [text.delta done rebuild.ready]", names)
		}
		snap := awaitRebuildSnapshot(t, h, 5*time.Second)
		if snap.Tail != nil {
			t.Fatalf("snapshot tail = %+v, want nil: the run ended before the promoted round's snapshot", snap.Tail)
		}
		if hist := snapshotHistoryText(snap.History); !strings.Contains(hist, "committed answer") {
			t.Fatalf("snapshot history = %q, want the committed turn", hist)
		}
		if fences := gateFenceGens(events); fences[0] != snap.Generation {
			t.Fatalf("fence generation = %d, want the snapshot's %d", fences[0], snap.Generation)
		}
		if notices := gateNotices(events, "could not resynchronize"); len(notices) != 0 {
			t.Fatalf("unexpected resync failure notice: %q", notices)
		}
	})
}

// ---------- minired: rebuildLoop failure budget ----------

// TestLoopRebuildFailureBudgetSeparatesQueuedRounds pins the failure-budget
// split. The three-attempt budget belongs to rounds that failed; a round that
// succeeded with another request already queued behind it runs straight away,
// without backoff and without spending the budget.
func TestLoopRebuildFailureBudgetSeparatesQueuedRounds(t *testing.T) {
	t.Run("a queued round after two failures runs immediately and is not dropped", func(t *testing.T) {
		m := newMinired(t)
		proxy := newGateProxy(t, m)
		c := connectThrough(t, proxy.srv.URL, m.ownerTok)
		h := mustOpenHost(t, c, Options{Cwd: m.cwd})
		host := m.factory.last(t)
		seedCommittedAndInFlightTurn(t, h, host) // seq 1..4, cursor 4
		log := logHostEvents(h)

		reachedThird := make(chan struct{})
		releaseCh := make(chan struct{})
		var once3, relOnce sync.Once
		release := func() { relOnce.Do(func() { close(releaseCh) }) }
		t.Cleanup(release)
		proxy.setHook(func(n int, _ resumeSeen) *hostapi.WireError {
			switch n {
			case 1, 2:
				return hostapi.NewError(hostapi.ErrCodeUnavailable, "injected: resume refused")
			case 3:
				once3.Do(func() { close(reachedThird) })
				<-releaseCh
			}
			return nil
		})

		h.overflowResync()
		select {
		case <-reachedThird:
		case <-time.After(15 * time.Second):
			t.Fatal("the loop never reached its third round")
		}
		// A second request lands while the third round is in flight. It must run
		// as a fourth round after the third succeeds; the old failure budget
		// (three loop iterations) dropped it on the floor.
		h.overflowResync()
		release()

		st := waitSequencedIdle(t, h, "the queued fourth round settles")
		if st.forceHistory {
			t.Fatal("forceHistory is still raised after the queued round committed authoritative history")
		}
		if st.cursor != 4 {
			t.Fatalf("cursor = %d, want 4 (no live frames were emitted)", st.cursor)
		}
		calls := proxy.calls()
		if len(calls) != 6 {
			t.Fatalf("session.resume calls = %d (%+v), want 6: two refused rounds, the successful third round and the queued fourth", len(calls), calls)
		}
		for i, want := range []bool{false, false, false, true, false, true} {
			if calls[i].includeHistory != want {
				t.Errorf("session.resume #%d = %+v, want includeHistory:%v", i+1, calls[i], want)
			}
		}
		if !calls[3].hasAfterSeq || calls[3].afterSeq != 0 || !calls[5].hasAfterSeq || calls[5].afterSeq != 0 {
			t.Errorf("history resumes = %+v / %+v, want afterSeq 0", calls[3], calls[5])
		}
		// The queued round must not have waited behind a failed-round retry
		// backoff. The loop paid one backoff before its second attempt
		// (calls[0]→calls[1]) and one before its third; the handoff from the third
		// round's history resume (calls[3]) to the queued fourth round's first
		// resume (calls[4]) is only one commit plus one reconnect. Compare that
		// handoff against the retry backoff the loop actually paid in this run
		// instead of a fixed wall-clock bound, so a slow or race-instrumented host
		// scales both sides together: a regression that retried the queued round
		// (a 500ms backoff) or kept the spent budget (a 1s one) lands above the
		// observed backoff by at least the commit path it also has to walk.
		backoff := calls[1].at.Sub(calls[0].at)
		if backoff < 400*time.Millisecond {
			t.Fatalf("the observed retry backoff before the second attempt = %v, want the 500ms failed-round backoff: the comparison below is meaningless without it", backoff)
		}
		if gap := calls[4].at.Sub(calls[3].at); gap >= backoff {
			t.Errorf("the queued round's first resume arrived %v after the previous round's last resume, want no retry backoff (the loop paid %v before its second attempt)", gap, backoff)
		}
		if st.gen != 2 {
			t.Fatalf("forceHistoryGen = %d, want 2 (two overflow requests)", st.gen)
		}

		log.waitCount(t, "both successful rounds published a snapshot fence", "rebuild.ready", 2)
		events := log.snapshot()
		fences := gateFenceGens(events)
		if len(fences) != 2 || fences[1] != fences[0]+1 {
			t.Fatalf("RebuildReady generations = %v, want two consecutive ones (the successful third round and the queued fourth)", fences)
		}
		if n := countGateEvents(events, "text.delta"); n != 0 {
			t.Fatalf("delivered %d TextDelta frames, want 0", n)
		}
		if n := countGateEvents(events, "done"); n != 0 {
			t.Fatalf("delivered %d Done frames, want 0", n)
		}
		if notices := gateNotices(events, "could not resynchronize"); len(notices) != 0 {
			t.Fatalf("unexpected resync failure notice: %q", notices)
		}
		snap := awaitRebuildSnapshot(t, h, 5*time.Second)
		if snap.Generation != fences[1] {
			t.Fatalf("newest snapshot generation = %d, want the newest fence's %d", snap.Generation, fences[1])
		}
		if snap.Tail == nil || snap.Tail.RunID != "r2" || snap.Tail.Text != "hel" {
			t.Fatalf("snapshot tail = %+v, want the unfinished turn r2 (text hel)", snap.Tail)
		}
	})

	t.Run("three refused rounds keep the gate closed and report once", func(t *testing.T) {
		m := newMinired(t)
		proxy := newGateProxy(t, m)
		c := connectThrough(t, proxy.srv.URL, m.ownerTok)
		h := mustOpenHost(t, c, Options{Cwd: m.cwd})
		host := m.factory.last(t)
		seedCommittedAndInFlightTurn(t, h, host) // seq 1..4, cursor 4
		log := logHostEvents(h)

		proxy.setHook(func(_ int, _ resumeSeen) *hostapi.WireError {
			return hostapi.NewError(hostapi.ErrCodeUnavailable, "injected: resume refused")
		})
		h.overflowResync()
		waitUntil(t, "the loop made its first attempt", func() bool {
			return len(proxy.calls()) >= 1
		})
		// A live frame delivered while the loop retries must stay buffered: the
		// gate is closed until a rebuild commits or the loop gives up.
		host.emit(agenthost.TextDelta{RunID: "r2", Delta: "held"})
		waitUntil(t, "the live frame was buffered behind the failing loop", func() bool {
			st := readSeqState(h)
			return st.pending == 1 && st.cursor == 4
		})

		waitUntil(t, "the loop exhausted its attempts", func() bool {
			st := readSeqState(h)
			return !st.resyncBusy && !st.rebuilding && !st.resyncAgain
		})
		log.waitFor(t, "the unrecoverable-resync notice was delivered", func(evs []agenthost.Event) bool {
			return len(gateNotices(evs, "could not resynchronize")) >= 1
		})

		calls := proxy.calls()
		if len(calls) != 3 {
			t.Fatalf("session.resume calls = %d (%+v), want 3 (one per failed round)", len(calls), calls)
		}
		for i, call := range calls {
			if call.includeHistory || !call.hasAfterSeq || call.afterSeq != 4 {
				t.Errorf("session.resume #%d = %+v, want the incremental resume from cursor 4 that failed", i+1, call)
			}
		}
		st := readSeqState(h)
		if !st.gate || st.resyncBusy || st.rebuilding || st.resyncAgain || !st.forceHistory {
			t.Fatalf("state after the final failure = %+v, want the gate closed on purpose, forceHistory still raised and no loop", st)
		}
		if st.cursor != 4 || st.pending != 1 {
			t.Fatalf("cursor/pending after the final failure = %d/%d, want 4/1 (the held frame stays buffered)", st.cursor, st.pending)
		}

		events := log.snapshot()
		if n := countGateEvents(events, "text.delta"); n != 0 {
			t.Fatalf("delivered %d frames while the gate stayed closed, want 0", n)
		}
		if n := countGateEvents(events, "rebuild.ready"); n != 0 {
			t.Fatalf("published %d RebuildReady fences without a successful rebuild", n)
		}
		notices := gateNotices(events, "could not resynchronize with the host")
		if len(notices) != 1 {
			t.Fatalf("resync failure notices = %q, want exactly one", notices)
		}
		if !strings.Contains(notices[0], "overflow") || !strings.Contains(notices[0], "injected") {
			t.Fatalf("resync failure notice = %q, want the reason (overflow) and the host error", notices[0])
		}
		requireNoRebuildSnapshot(t, h)
	})

	t.Run("stopping during the retry backoff clears the loop bookkeeping", func(t *testing.T) {
		m := newMinired(t)
		proxy := newGateProxy(t, m)
		c := connectThrough(t, proxy.srv.URL, m.ownerTok)
		h := mustOpenHost(t, c, Options{Cwd: m.cwd})
		host := m.factory.last(t)
		seedCommittedAndInFlightTurn(t, h, host)
		log := logHostEvents(h)

		proxy.setHook(func(_ int, _ resumeSeen) *hostapi.WireError {
			return hostapi.NewError(hostapi.ErrCodeUnavailable, "injected: resume refused")
		})
		h.overflowResync()
		waitUntil(t, "the first attempt failed and the loop entered its backoff", func() bool {
			return len(proxy.calls()) >= 1
		})

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		start := time.Now()
		if err := h.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
			t.Errorf("Close waited %v, want the backoff interrupted by the stop", elapsed)
		}
		st := readSeqState(h)
		if st.resyncBusy || st.resyncAgain || st.rebuilding {
			t.Fatalf("state after Close = %+v, want the loop bookkeeping cleared", st)
		}
		if notices := gateNotices(log.snapshot(), "could not resynchronize"); len(notices) != 0 {
			t.Fatalf("stopping during the backoff reported an unrecoverable resync: %q", notices)
		}
	})
}

// ---------- minired: Finding 3 ----------

// TestAttachOverflowSchedulesForcedHistoryResync drives the overflow-during-
// attach case end to end: a session switch (Resume) is held at session.commands
// with the gate closed and the new subscription live; the buffered frames
// overflow and drop the tail. applyAttach must replay the buffer and then
// schedule a forced-history resync, whose authoritative snapshot carries the
// dropped frames in its tail and lets the stream converge past them.
func TestAttachOverflowSchedulesForcedHistoryResync(t *testing.T) {
	m := newMinired(t)
	proxy := newGateProxy(t, m)
	c := connectThrough(t, proxy.srv.URL, m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	host := m.factory.last(t)
	sid := h.sessionIDValue()
	log := logHostEvents(h)

	proxy.holdCommands()
	resumed := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, err := h.Resume(ctx, sid)
		resumed <- err
	}()
	waitCommandsSeen(t, proxy)

	// The switch holds the gate closed for the whole attach; the new
	// subscription is already live, so the frames pile up in pending and
	// overflow it.
	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "go"})
	for i := 0; i < pendingCap; i++ {
		host.emit(agenthost.TextDelta{RunID: "r1", Delta: "x"})
	}
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "z"})
	waitUntil(t, "the attach's pending buffer overflowed", func() bool {
		return readSeqState(h).gen >= 2
	})
	if st := readSeqState(h); st.cursor != 0 || st.pending != pendingCap {
		t.Fatalf("state during the gated attach = %+v, want cursor 0 and a full pending buffer", st)
	}
	if evs := log.snapshot(); len(evs) != 0 {
		t.Fatalf("events delivered while the attach held the gate: %v", gateEventNames(evs))
	}
	proxy.releaseCommands()
	select {
	case err := <-resumed:
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Resume did not return")
	}

	const hostSeq = uint64(pendingCap + 2) // RunStarted + pendingCap deltas + dropped "z"
	st := waitSequencedIdle(t, h, "the forced-history round after the attach settles")
	if st.forceHistory {
		t.Fatal("the attach's overflow drop request is still raised: no forced-history round consumed it")
	}
	if st.cursor != hostSeq {
		t.Fatalf("cursor after the attach and its forced round = %d, want %d", st.cursor, hostSeq)
	}

	calls := proxy.calls()
	if len(calls) < 3 {
		t.Fatalf("session.resume calls = %d (%+v), want at least 3: the attach's own resume and the forced round's (incremental, forced history)", len(calls), calls)
	}
	if !calls[0].includeHistory || calls[0].hasAfterSeq {
		t.Fatalf("attach resume = %+v, want includeHistory:true with no afterSeq (the switch's own resume)", calls[0])
	}
	histAt := -1
	for i := 1; i < len(calls); i++ {
		if calls[i].includeHistory && calls[i].hasAfterSeq && calls[i].afterSeq == 0 {
			histAt = i
			break
		}
	}
	if histAt < 2 {
		t.Fatalf("no forced-history resume (includeHistory:true from afterSeq 0) ran after the attach: %+v", calls)
	}
	if calls[histAt-1].includeHistory || !calls[histAt-1].hasAfterSeq {
		t.Fatalf("the resume before the history resume = %+v, want its round's incremental resume", calls[histAt-1])
	}

	log.waitCount(t, "the forced-history round published its RebuildReady fence", "rebuild.ready", 1)
	events := log.snapshot()
	if n := countGateEvents(events, "done"); n != 0 {
		t.Fatalf("delivered %d Done frames, want 0", n)
	}
	seenFence := false
	deltas := 0
	for _, ev := range events {
		switch e := ev.(type) {
		case agenthost.RebuildReady:
			seenFence = true
		case agenthost.TextDelta:
			if seenFence {
				t.Fatalf("a TextDelta arrived after the RebuildReady fence: %#v", e)
			}
			if e.Delta != "x" {
				t.Fatalf("delivered delta %q before the fence, want only buffered \"x\" increments", e.Delta)
			}
			deltas++
		}
	}
	if deltas == 0 {
		t.Fatal("none of the frames buffered during the attach was replayed")
	}
	if notices := gateNotices(events, "could not resynchronize"); len(notices) != 0 {
		t.Fatalf("unexpected resync failure notice: %q", notices)
	}
	snap := awaitRebuildSnapshot(t, h, 5*time.Second)
	wantText := strings.Repeat("x", pendingCap) + "z"
	if snap.Tail == nil || snap.Tail.RunID != "r1" || snap.Tail.Prompt != "go" || snap.Tail.Text != wantText {
		t.Fatalf("snapshot tail = %+v, want run r1 carrying the whole tail (incl. the frames the attach dropped)", snap.Tail)
	}
	fences := gateFenceGens(events)
	if last := fences[len(fences)-1]; last != snap.Generation {
		t.Fatalf("newest fence generation = %d, want the snapshot's %d (fences %v)", last, snap.Generation, fences)
	}
}

// TestResyncRequestedDuringSessionAttachIsDeferredUntilTheGateOpens pins the
// other half of applyAttach's deferred-work rule: a resync request raised while
// a session switch owns the closed gate is recorded (resyncAgain) rather than
// launched against the half-attached session, and applyAttach schedules it once
// it has replayed the buffer and opened the gate.
func TestResyncRequestedDuringSessionAttachIsDeferredUntilTheGateOpens(t *testing.T) {
	m := newMinired(t)
	proxy := newGateProxy(t, m)
	c := connectThrough(t, proxy.srv.URL, m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	sid := h.sessionIDValue()
	log := logHostEvents(h)

	proxy.holdCommands()
	resumed := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, err := h.Resume(ctx, sid)
		resumed <- err
	}()
	waitCommandsSeen(t, proxy)

	// The attach (switchTo) owns the closed gate: a resync request raised now
	// must be deferred, not launched against the half-attached session.
	h.startResync("during-attach")
	if st := readSeqState(h); !st.gate || !st.resyncAgain || st.resyncBusy || st.rebuilding || st.forceHistory {
		t.Fatalf("state during the attach = %+v, want the request deferred (gate closed, resyncAgain) with no loop", st)
	}
	proxy.releaseCommands()
	select {
	case err := <-resumed:
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Resume did not return")
	}

	st := waitSequencedIdle(t, h, "the deferred resync scheduled by applyAttach settles")
	if st.forceHistory || st.cursor != 0 {
		t.Fatalf("state after the deferred round = %+v, want cursor 0 and no forced history", st)
	}
	calls := proxy.calls()
	if len(calls) != 2 {
		t.Fatalf("session.resume calls = %d (%+v), want 2: the attach's resume and the one deferred incremental round", len(calls), calls)
	}
	if !calls[0].includeHistory || calls[0].hasAfterSeq {
		t.Fatalf("attach resume = %+v, want includeHistory:true with no afterSeq", calls[0])
	}
	if calls[1].includeHistory || !calls[1].hasAfterSeq || calls[1].afterSeq != 0 {
		t.Fatalf("deferred round resume = %+v, want an incremental resume from cursor 0", calls[1])
	}
	events := log.snapshot()
	if len(events) != 0 {
		t.Fatalf("events delivered for an incremental deferred round = %v, want none", gateEventNames(events))
	}
	if n := countGateEvents(events, "rebuild.ready"); n != 0 {
		t.Fatalf("an incremental deferred round published %d RebuildReady fences", n)
	}
	requireNoRebuildSnapshot(t, h)
}

// TestSwitchToClearsStaleDropAndDeferredFlags pins the switch reset: the cursor,
// the pending buffer, the drop request (forceHistory) and the deferred request
// (resyncAgain) all belong to the session being left. A stale forceHistory on
// the old session must not schedule a resync for the new one (NewSession), nor a
// deferred request be honoured against the new cursor (Resume back to the first
// session); the new stream stays live and nothing extra is sent to the host.
func TestSwitchToClearsStaleDropAndDeferredFlags(t *testing.T) {
	m := newMinired(t)
	proxy := newGateProxy(t, m)
	c := connectThrough(t, proxy.srv.URL, m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	host1 := m.factory.last(t)
	sid1 := h.sessionIDValue()
	log := logHostEvents(h)

	host1.emit(agenthost.RunStarted{RunID: "r1", Prompt: "first"})
	log.waitCount(t, "the first session's frame was delivered", "run.started", 1)

	// Stale bookkeeping raised on the session being left: a local drop and a
	// deferred request. switchTo must reset them with the cursor and buffer they
	// belong to, or applyAttach would schedule a resync for a session that never
	// dropped anything.
	h.seqMu.Lock()
	h.markForceHistoryLocked()
	h.resyncAgain = true
	h.seqMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.NewSession(ctx); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if st := readSeqState(h); st.gate || st.resyncBusy || st.rebuilding || st.resyncAgain || st.forceHistory || st.cursor != 0 || st.pending != 0 {
		t.Fatalf("state after the session switch = %+v, want a clean new-session state", st)
	}
	host2 := m.factory.last(t)
	sid2 := h.sessionIDValue()
	if sid2 == "" || sid2 == sid1 {
		t.Fatalf("NewSession moved to %q, want a fresh session distinct from %q", sid2, sid1)
	}
	host2.emit(agenthost.RunStarted{RunID: "r2", Prompt: "second"})
	log.waitCount(t, "the new session's frame was delivered", "run.started", 2)

	// Same stale injection before resuming back to the first session; the only
	// resume the adapter may send is the switch's own.
	h.seqMu.Lock()
	h.markForceHistoryLocked()
	h.resyncAgain = true
	h.seqMu.Unlock()
	if _, err := h.Resume(ctx, sid1); err != nil {
		t.Fatalf("Resume(%s): %v", sid1, err)
	}
	if st := readSeqState(h); st.gate || st.resyncBusy || st.rebuilding || st.resyncAgain || st.forceHistory || st.cursor != 1 || st.pending != 0 {
		t.Fatalf("state after Resume = %+v, want the first session's cursor (1) and no stale drop flags", st)
	}

	// Give a spurious loop a chance to show itself, then pin that nothing did.
	time.Sleep(150 * time.Millisecond)
	calls := proxy.calls()
	if len(calls) != 1 {
		t.Fatalf("session.resume calls = %d (%+v), want 1: only Resume's own attach resume", len(calls), calls)
	}
	if !calls[0].includeHistory || calls[0].hasAfterSeq {
		t.Fatalf("the only resume = %+v, want Resume's attach resume (includeHistory:true, no afterSeq)", calls[0])
	}
	events := log.snapshot()
	if n := countGateEvents(events, "rebuild.ready"); n != 0 {
		t.Fatalf("a stale drop request produced %d RebuildReady fences", n)
	}
	if notices := gateNotices(events, "could not resynchronize"); len(notices) != 0 {
		t.Fatalf("unexpected resync failure notice: %q", notices)
	}
	requireNoRebuildSnapshot(t, h)

	// The resumed stream is live: the next frame is delivered normally.
	host1.emit(agenthost.TextDelta{RunID: "r1", Delta: "back"})
	log.waitCount(t, "the resumed session's next frame was delivered", "text.delta", 1)
	if st := readSeqState(h); st.cursor != 2 {
		t.Fatalf("cursor after the resumed frame = %d, want 2", st.cursor)
	}
}
