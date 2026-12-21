package hostremote

// Regression tests for the forceHistory retry rule (spec-host-standard-interface
// §7.2, P7 fix loop F): a frame the adapter's own queue dropped is only repaired
// by authoritative history — the cursor already moved past it, so an incremental
// replay from that cursor cannot recover it — and the drop request is consumed
// only when that history is actually committed.
//
// The defect these guard is a retry that silently downgraded: rebuild() cleared
// forceHistory as it started, so a rebuild that failed before its commit (a
// resume the host refused, a subscribe or history-page error) left the flag
// false; rebuildLoop's next attempt then took the incremental path and the
// front-end kept a transcript missing the dropped frame for good. The second
// half is the in-flight case: a drop recorded while a rebuild runs is not covered
// by the snapshot that rebuild is about to commit, so its generation moves and
// the commit must not clear it — the queued next round asks for history again.
//
// The fixture is the real minired stack (hostmanager + hosthttp + hostclient)
// with one wrapper in front of the hosthttp handler: it records every
// session.resume the adapter sends and can refuse or hold one.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
)

// resumeSeen is one session.resume the adapter sent, as the wrapper saw it.
type resumeSeen struct {
	includeHistory bool
	afterSeq       uint64
	hasAfterSeq    bool
	subscribe      bool
}

// resumeProxy sits between hostclient and the minired host's real HTTP handler.
// Every request is forwarded unchanged; a session.resume is recorded first and
// handed to the test's hook, which may refuse it (a JSON-RPC error answer) or
// block it.
type resumeProxy struct {
	inner     http.Handler
	innerHost string
	srv       *httptest.Server

	mu   sync.Mutex
	seen []resumeSeen
	hook func(n int, p resumeSeen) *hostapi.WireError
}

func newResumeProxy(t *testing.T, m *minired) *resumeProxy {
	t.Helper()
	p := &resumeProxy{inner: m.srv.Handler(), innerHost: m.srv.Addr()}
	p.srv = httptest.NewServer(p)
	t.Cleanup(p.srv.Close)
	return p
}

// setHook installs the per-resume hook. n is the 1-based index of the resume in
// the order the adapter sent them.
func (p *resumeProxy) setHook(fn func(n int, s resumeSeen) *hostapi.WireError) {
	p.mu.Lock()
	p.hook = fn
	p.mu.Unlock()
}

func (p *resumeProxy) resumes() []resumeSeen {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]resumeSeen(nil), p.seen...)
}

func (p *resumeProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v2/rpc" && r.Method == http.MethodPost {
		body, err := io.ReadAll(r.Body)
		if err == nil {
			r.Body = io.NopCloser(bytes.NewReader(body))
			var req hostapi.Request
			if json.Unmarshal(body, &req) == nil && req.Method == hostapi.MethodSessionResume {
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
				p.seen = append(p.seen, seen)
				n := len(p.seen)
				hook := p.hook
				p.mu.Unlock()
				if hook != nil {
					if werr := hook(n, seen); werr != nil {
						// An HTTP 200 carrying a JSON-RPC error object is exactly
						// what the host answers an application refusal with (§4.5),
						// so the client surfaces it as a *hostapi.WireError.
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(hostapi.ErrorResponse(req.ID, werr))
						return
					}
				}
			}
		}
	}
	forward := r.Clone(r.Context())
	// The hosthttp browser gate pins the Host header to the listener's port
	// (§5.4 item 3), so the wrapper's own port would be refused: present the
	// inner listener's address, which is what the client would have sent
	// without the wrapper.
	forward.Host = p.innerHost
	p.inner.ServeHTTP(w, forward)
}

// connectThrough builds one HTTP client pointed at base (the wrapper) with the
// same options the minired fixture uses.
func connectThrough(t *testing.T, base, token string) *hostclient.Client {
	t.Helper()
	c, err := hostclient.Connect(hostclient.Options{
		Dir:         t.TempDir(),
		Transport:   hostclient.TransportHTTP,
		URL:         base,
		Token:       token,
		Client:      "hostremote-retry-regression",
		CallTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("hostclient.Connect: %v", err)
	}
	if c.LeaseID() == "" {
		t.Fatal("Connect returned a client without a lease")
	}
	return c
}

// forceHistoryRaised reads the drop flag the way the rebuild does, under seqMu.
func forceHistoryRaised(h *Host) bool {
	h.seqMu.Lock()
	defer h.seqMu.Unlock()
	return h.forceHistory
}

// eventName names one host event for assertion messages.
func eventName(ev agenthost.Event) string {
	switch ev.(type) {
	case agenthost.RunStarted:
		return "run.started"
	case agenthost.TextDelta:
		return "text.delta"
	case agenthost.ThinkingDelta:
		return "thinking.delta"
	case agenthost.ToolStart:
		return "tool.start"
	case agenthost.RebuildReady:
		return "rebuild.ready"
	case agenthost.Done:
		return "done"
	default:
		return fmt.Sprintf("%T", ev)
	}
}

// seedCommittedAndInFlightTurn publishes one committed turn in the host's
// history shadow plus an unfinished turn (text, reasoning, one running tool) and
// drains the four sequenced frames the adapter delivers for it. The history is
// only reachable through authoritative history: the host's ViewChanged is a
// control notification, so nothing but a history rebuild can put "committed
// answer" on the front-end.
func seedCommittedAndInFlightTurn(t *testing.T, h *Host, host *scriptHost) {
	t.Helper()
	host.emit(agenthost.ViewChanged{
		History: agentcore.MessageList{
			agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("earlier question")}},
			assistantMsg("committed answer"),
		},
		Complete: true,
		ViewRev:  1,
	})
	host.emit(agenthost.RunStarted{RunID: "r2", Prompt: "next"})
	host.emit(agenthost.TextDelta{RunID: "r2", Delta: "hel"})
	host.emit(agenthost.ThinkingDelta{RunID: "r2", Text: "weighing"})
	host.emit(agenthost.ToolStart{RunID: "r2", ID: "t1", Name: "bash", Input: map[string]any{"cmd": "ls"}})
	for i, want := range []string{"run.started", "text.delta", "thinking.delta", "tool.start"} {
		ev := nextEvent(t, h, 10*time.Second)
		if got := eventName(ev); got != want {
			t.Fatalf("event %d = %s (%#v), want %s", i, got, ev, want)
		}
	}
}

// assertAuthoritativeSnapshot checks the one snapshot a forced-history rebuild
// publishes: the committed history the front-end never saw as a frame, and the
// unfinished turn's whole tail (prompt, text, reasoning, live tool).
func assertAuthoritativeSnapshot(t *testing.T, h *Host, within time.Duration) agenthost.RebuildSnapshot {
	t.Helper()
	var snap agenthost.RebuildSnapshot
	select {
	case snap = <-h.Rebuilds():
	case <-time.After(within):
		t.Fatal("the forced-history rebuild delivered no authoritative snapshot")
	}
	var histText strings.Builder
	for _, msg := range snap.History {
		switch mm := msg.(type) {
		case agentcore.UserMessage:
			histText.WriteString(agentcore.ContentToText(mm.Content))
		case *agentcore.UserMessage:
			histText.WriteString(agentcore.ContentToText(mm.Content))
		case agentcore.AssistantMessage:
			histText.WriteString(agentcore.ContentToText(mm.Content))
		case *agentcore.AssistantMessage:
			histText.WriteString(agentcore.ContentToText(mm.Content))
		}
		histText.WriteString("\n")
	}
	for _, want := range []string{"earlier question", "committed answer"} {
		if !strings.Contains(histText.String(), want) {
			t.Errorf("snapshot history %q is missing %q", histText.String(), want)
		}
	}
	if snap.Tail == nil {
		t.Fatalf("snapshot tail is nil, want the unfinished turn: %+v", snap)
	}
	if snap.Tail.RunID != "r2" || snap.Tail.Prompt != "next" || snap.Tail.Text != "hel" || snap.Tail.Thinking != "weighing" {
		t.Errorf("snapshot tail = %+v, want run r2 with prompt/text/thinking", snap.Tail)
	}
	if len(snap.Tail.Tools) != 1 || snap.Tail.Tools[0].ID != "t1" || snap.Tail.Tools[0].Name != "bash" || snap.Tail.Tools[0].Status != "running" {
		t.Errorf("snapshot tail tools = %+v, want the one running bash call", snap.Tail.Tools)
	}
	return snap
}

// TestMiniredForceHistoryRetryAfterRefusedResume is the end-to-end regression
// for the retry defect: the adapter's own queue dropped a frame (the pump's
// overflow path), the first rebuild attempt's session.resume is refused with a
// plain application error, and rebuildLoop's retry must still ask for
// authoritative history — includeHistory:true from afterSeq 0 — so the
// committed history and the unfinished turn's tail reach the front-end, and the
// drop request is consumed only by that commit.
func TestMiniredForceHistoryRetryAfterRefusedResume(t *testing.T) {
	m := newMinired(t)
	proxy := newResumeProxy(t, m)

	var hostRef atomic.Pointer[Host]
	raised := func() bool {
		h := hostRef.Load()
		if h == nil {
			return false
		}
		return forceHistoryRaised(h)
	}
	// What the drop flag looked like at the three resumes the adapter sends: the
	// refused first attempt, the retry's incremental resume and the retry's
	// forced-history resume.
	var atRefusal, atRetry, atHistory atomic.Bool
	proxy.setHook(func(n int, _ resumeSeen) *hostapi.WireError {
		switch n {
		case 1:
			atRefusal.Store(raised())
			// ERR_UNAVAILABLE (1005) is a plain application refusal: it is not
			// ERR_LEASE_EXPIRED, so resumeWithLeaseRetry surfaces it instead of
			// re-helloing, and it is not ERR_FORBIDDEN, so leaseLost does not
			// mistake it for a lost lease. rebuild() returns it and rebuildLoop
			// retries after its backoff.
			return hostapi.NewError(hostapi.ErrCodeUnavailable, "injected: session.resume temporarily unavailable")
		case 2:
			atRetry.Store(raised())
		case 3:
			atHistory.Store(raised())
		}
		return nil
	})

	c := connectThrough(t, proxy.srv.URL, m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	hostRef.Store(h)
	host := m.factory.last(t)
	seedCommittedAndInFlightTurn(t, h, host)

	// A frame the adapter consumed and its own queue then dropped: the cursor is
	// already past it and the host's ring still covers it, so only authoritative
	// history can repair the front-end. overflowResync is the pump's entry point
	// for exactly that case (host.go: qDropped → overflowResync).
	h.overflowResync()
	waitUntil(t, "the forced-history rebuild settles after the refused first attempt", func() bool {
		h.seqMu.Lock()
		defer h.seqMu.Unlock()
		return !h.gate && !h.resyncBusy
	})

	calls := proxy.resumes()
	if len(calls) != 3 {
		t.Fatalf("session.resume calls = %d (%+v), want 3: the refused attempt, the retry's incremental resume and the retry's forced-history resume", len(calls), calls)
	}
	if calls[0].includeHistory || !calls[0].subscribe {
		t.Errorf("attempt 1's resume = %+v, want a subscribing incremental resume from the cursor", calls[0])
	}
	if calls[1].includeHistory || !calls[1].hasAfterSeq {
		t.Errorf("the retry's first resume = %+v, want an incremental resume from the cursor, not a history reset", calls[1])
	}
	if calls[1].afterSeq != calls[0].afterSeq {
		t.Errorf("the retry resumed at afterSeq %d, want the cursor %d the refused attempt used", calls[1].afterSeq, calls[0].afterSeq)
	}
	if !calls[2].includeHistory || !calls[2].hasAfterSeq || calls[2].afterSeq != 0 {
		t.Errorf("the retry's history resume = %+v, want includeHistory:true from afterSeq 0", calls[2])
	}
	if !atRefusal.Load() {
		t.Error("forceHistory was already consumed while the first resume was still in flight")
	}
	if !atRetry.Load() {
		t.Error("forceHistory was cleared by the failed attempt: the retry fell back on an incremental replay from a cursor that already moved past the dropped frame")
	}
	if !atHistory.Load() {
		t.Error("forceHistory was cleared before the authoritative history it asks for was committed")
	}

	snap := assertAuthoritativeSnapshot(t, h, 5*time.Second)

	// The fence is the only frame the committed rebuild added to the stream.
	ev := nextEvent(t, h, 10*time.Second)
	ready, ok := ev.(agenthost.RebuildReady)
	if !ok || ready.Generation != snap.Generation {
		t.Fatalf("first event after the rebuild = %s (%#v), want RebuildReady generation %d", eventName(ev), ev, snap.Generation)
	}
	expectNoEvent(t, h, 200*time.Millisecond)

	// The drop request is consumed exactly once, by the commit that covered it.
	if forceHistoryRaised(h) {
		t.Error("forceHistory is still raised after the authoritative history was committed and the gate reopened")
	}
	h.seqMu.Lock()
	gen := h.forceHistoryGen
	h.seqMu.Unlock()
	if gen != 1 {
		t.Errorf("forceHistoryGen = %d, want 1 (one local drop)", gen)
	}

	// The tracking state adopted the tail, so the stream converges: the next live
	// delta is delivered once, as its own increment.
	host.emit(agenthost.TextDelta{RunID: "r2", Delta: "lo"})
	ev = nextEvent(t, h, 10*time.Second)
	td, ok := ev.(agenthost.TextDelta)
	if !ok || td.Delta != "lo" || td.RunID != "r2" {
		t.Fatalf("post-rebuild event = %s (%#v), want only TextDelta lo", eventName(ev), ev)
	}
	host.emit(agenthost.Done{RunID: "r2"})
	if ev := nextEvent(t, h, 10*time.Second); eventName(ev) != "done" {
		t.Fatalf("final event = %s (%#v), want Done", eventName(ev), ev)
	}
}

// TestMiniredDropDuringRebuildSurvivesTheCommitForTheQueuedRound is the
// in-flight half of the rule: while the first rebuild is blocked inside its
// first resume (the gate is closed, the rebuild is provably running) a second
// local drop lands. That drop bumps the generation, so the snapshot the blocked
// rebuild is about to commit must not clear it: the queued next round asks for
// authoritative history again, and the flag is consumed exactly once, by that
// final commit.
func TestMiniredDropDuringRebuildSurvivesTheCommitForTheQueuedRound(t *testing.T) {
	m := newMinired(t)
	proxy := newResumeProxy(t, m)

	var hostRef atomic.Pointer[Host]
	raised := func() bool {
		h := hostRef.Load()
		if h == nil {
			return false
		}
		return forceHistoryRaised(h)
	}

	blocked := make(chan struct{})
	release := make(chan struct{})
	var blockOnce sync.Once
	var forceMu sync.Mutex
	forceAt := map[int]bool{}
	proxy.setHook(func(n int, _ resumeSeen) *hostapi.WireError {
		forceMu.Lock()
		forceAt[n] = raised()
		forceMu.Unlock()
		if n == 1 {
			// Hold the first rebuild inside its first resume so the gate stays
			// closed and the second drop lands while the rebuild is in flight.
			blockOnce.Do(func() { close(blocked) })
			<-release
		}
		return nil
	})

	c := connectThrough(t, proxy.srv.URL, m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	hostRef.Store(h)
	host := m.factory.last(t)
	seedCommittedAndInFlightTurn(t, h, host)

	// Drop 1 starts the rebuild; it blocks in its first resume.
	h.overflowResync()
	select {
	case <-blocked:
	case <-time.After(8 * time.Second):
		t.Fatal("the rebuild never reached its first session.resume")
	}
	// Drop 2 lands while that rebuild is in flight: its generation moves.
	h.overflowResync()
	close(release)

	waitUntil(t, "the queued second rebuild round settles", func() bool {
		h.seqMu.Lock()
		defer h.seqMu.Unlock()
		return !h.gate && !h.resyncBusy
	})

	calls := proxy.resumes()
	// Round 1: the incremental resume (blocked) and then its forced-history
	// resume. Round 2, queued by the in-flight drop: the same pair again.
	if len(calls) != 4 {
		t.Fatalf("session.resume calls = %d (%+v), want 4: two rounds of (incremental, forced history)", len(calls), calls)
	}
	for i, want := range []bool{false, true, false, true} {
		if calls[i].includeHistory != want {
			t.Errorf("session.resume #%d = %+v, want includeHistory:%v", i+1, calls[i], want)
		}
	}
	if !calls[1].hasAfterSeq || calls[1].afterSeq != 0 {
		t.Errorf("round 1's history resume = %+v, want afterSeq 0", calls[1])
	}
	if !calls[3].hasAfterSeq || calls[3].afterSeq != 0 {
		t.Errorf("the queued round's history resume = %+v, want afterSeq 0 (authoritative history again, not an incremental replay)", calls[3])
	}

	// The drop that landed during round 1 was still raised when the queued round
	// asked for history again: round 1's commit did not consume it.
	forceMu.Lock()
	for _, n := range []int{2, 3, 4} {
		if !forceAt[n] {
			t.Errorf("forceHistory was already cleared at session.resume #%d: a drop recorded during the in-flight rebuild was clobbered by its commit", n)
		}
	}
	forceMu.Unlock()

	// Both rounds committed a snapshot; the fences carry consecutive generations
	// and the newest snapshot is the one the queued round published.
	var fences []uint64
	for len(fences) < 2 {
		ev := nextEvent(t, h, 10*time.Second)
		rr, ok := ev.(agenthost.RebuildReady)
		if !ok {
			t.Fatalf("event %s (%#v), want the two RebuildReady fences", eventName(ev), ev)
		}
		fences = append(fences, rr.Generation)
	}
	if fences[0] == 0 || fences[1] != fences[0]+1 {
		t.Errorf("RebuildReady generations = %v, want two consecutive non-zero ones", fences)
	}
	snap := assertAuthoritativeSnapshot(t, h, 5*time.Second)
	if snap.Generation != fences[1] {
		t.Errorf("newest snapshot generation = %d, want the queued round's %d", snap.Generation, fences[1])
	}

	// The queued round's commit consumed the flag, once and for all.
	if forceHistoryRaised(h) {
		t.Error("forceHistory is still raised after the queued round committed the authoritative history")
	}
	h.seqMu.Lock()
	gen := h.forceHistoryGen
	h.seqMu.Unlock()
	if gen != 2 {
		t.Errorf("forceHistoryGen = %d, want 2 (two local drops)", gen)
	}
	expectNoEvent(t, h, 200*time.Millisecond)
}

// TestPendingDropDuringRebuildOutlivesTheCommit pins the same invariant at the
// other raising site: the bounded pending buffer overflowing while the gate is
// closed (bufferLocked). A rebuild that captured the flag before that drop must
// not clear it when it commits its own — older — snapshot; the next round, which
// captures the newer generation, consumes it.
func TestPendingDropDuringRebuildOutlivesTheCommit(t *testing.T) {
	h := newUnitHost()

	h.seqMu.Lock()
	h.gate = true
	// The drop that started the rebuild; the rebuild captures it here.
	h.markForceHistoryLocked()
	captured := h.forceHistoryGen
	// Live frames buffered while the gate is closed fill the bounded buffer...
	for i := 0; i < pendingCap; i++ {
		h.bufferLocked(wireEv(hostapi.EventTypeTextDelta, "e1", uint64(i+1), `{"delta":"x"}`))
	}
	before := h.forceHistoryGen
	// ...and the next one is dropped for good.
	h.bufferLocked(wireEv(hostapi.EventTypeTextDelta, "e1", uint64(pendingCap+1), `{"delta":"dropped"}`))
	if h.forceHistoryGen == before {
		h.seqMu.Unlock()
		t.Fatal("a pending-buffer overflow did not bump forceHistoryGen")
	}
	// The in-flight rebuild commits the history it asked for, captured before
	// the drop: the drop must survive.
	h.consumeForceHistoryLocked(captured)
	stillRaised := h.forceHistory
	queued := h.forceHistoryGen
	h.seqMu.Unlock()

	if !stillRaised {
		t.Fatal("the in-flight rebuild's commit clobbered a drop that landed after it captured the flag")
	}

	// The queued round captures the newer generation and consumes it at its own
	// commit.
	h.seqMu.Lock()
	h.consumeForceHistoryLocked(queued)
	cleared := !h.forceHistory
	h.seqMu.Unlock()
	if !cleared {
		t.Fatal("the queued rebuild round did not consume the drop it captured")
	}
}
