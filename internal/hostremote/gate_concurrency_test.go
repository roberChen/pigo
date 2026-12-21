package hostremote

// Regression tests for the P7 fix loop I attach/rebuild concurrency findings
// (spec-host-standard-interface §7.2). They pin the five rules the adapter's
// sequenced-delivery path relies on when a session switch races a rebuild:
//
//  1. Session generation (sessionGen, guarded by seqMu): a rebuild captures the
//     generation and the session id when it takes the gate and re-checks both
//     (sessionSuperseded) before every write: installing its subscription,
//     writing the cache, committing the cursor, publishing the snapshot/fence,
//     opening the gate, recording the lease and replaying its buffer. A rebuild
//     a session switch superseded returns errRebuildSuperseded and leaves the
//     new session exactly as its attach installed it — no old snapshot or
//     RebuildReady fence, no cursor the stale rebuild advanced, no old history in
//     the new session's cache, no gate opened or closed that the attach owns,
//     and no failure notice. The same generation/session check guards the SSE
//     subscription install itself (subscribeWithGen), so a switch that lands
//     while the stream is opening discards the stale stream instead of replacing
//     the new session's.
//
//  2. Loop ownership (loopGen) and request generation (resyncReqGen): a resync
//     loop carries the token beginLoopLocked handed it. Only the loop whose token
//     still matches may clear resyncBusy/resyncAgain or report a failure; a
//     session switch orphans the loop by bumping loopGen, and the orphan exits
//     without touching any bookkeeping. On its final failure the loop keeps a
//     request raised after its last round began (resyncReqGen moved) and promotes
//     it to a fresh loop with a fresh failure budget, while a request that
//     predates the round is cleared with the spent budget and the dead gate is
//     reported exactly once.
//
//  3. Gate ownership (gateOwner): a closed gate alone does not say who owns it.
//     gateOwnerLocked separates an attach/session switch (defer), a rebuild or
//     resync loop (queue), and a gate the loop gave up on (dead). The dead gate
//     stays closed on purpose and is revived — with a fresh failure budget, the
//     gate closed atomically by beginLoopLocked — by a new trigger (startResync,
//     including a pending-buffer overflow acceptLocked reports), instead of
//     recording a request nobody would ever consume.
//
//  4. Promotion closes the gate atomically: maybePromoteLocked runs
//     beginLoopLocked under the same seqMu hold that clears rebuilding, so there
//     is no open-gate window between a direct rebuild's commit and the promoted
//     loop's first round, and the loop is launched with the ownership token it
//     will be checked against.
//
//  5. Attach failure contract (applyAttachWith/failAttach): when the subscription
//     cannot be opened the switch has already happened on the wire and the cache
//     already names the new session, so the attach owner gives the gate up (no
//     dead gate, no closed gate with no owner), drops the old-session
//     buffer/deferred/drop flags, and — for a switch the caller keeps using
//     (heal=true) — hands the stream to the normal resync coordinator, which
//     heals with one resume or spends its three-attempt budget and reports
//     "could not resynchronize" once with the dead gate kept closed. Open's
//     attach (heal=false) closes the adapter instead, so it skips the heal.
//
// The end-to-end fixtures run over the real minired stack (hostmanager +
// hosthttp + hostclient) behind switchProxy, which records every session.resume,
// can refuse or hold one, and holds session.commands per call: each armed hold
// is consumed by the next session.commands RPC, so a test can hold one
// in-flight rebuild inside its command fetch while a session switch issues its
// own session.commands through the same proxy. A held command fetch is the point
// where a rebuild has already installed its subscription and closed the gate —
// the only place a live frame can be made to arrive while the gate is provably
// closed and the stream live.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// ---------- deterministic proxy with per-call command holds ----------

// commandsHold is one armed hold on a single session.commands RPC. seen is
// closed when the call reaches the proxy; the call then blocks until Release.
type commandsHold struct {
	seen    chan struct{}
	release chan struct{}
	seenOne sync.Once
	relOne  sync.Once
}

func (c *commandsHold) markSeen() { c.seenOne.Do(func() { close(c.seen) }) }

// Release lets the held session.commands RPC through. It is idempotent and safe
// to call from t.Cleanup.
func (c *commandsHold) Release() { c.relOne.Do(func() { close(c.release) }) }

// waitSeen blocks until the held session.commands RPC reached the proxy.
func (c *commandsHold) waitSeen(t *testing.T, what string) {
	t.Helper()
	select {
	case <-c.seen:
	case <-time.After(15 * time.Second):
		t.Fatalf("%s: the rebuild never reached session.commands", what)
	}
}

// switchProxy sits between hostclient and the minired host's real HTTP handler.
// Every request is forwarded unchanged (with the Host header pinned to the inner
// listener, as hosthttp's browser gate requires). It records each session.resume
// and hands it to the test's hook, which may refuse it, and it holds
// session.commands per armed call: armCommandsHold queues one hold that the next
// session.commands RPC consumes and blocks on. That is what lets a test hold one
// rebuild's command fetch while NewSession's own session.commands travels
// through the same proxy — a single boolean hold would either block the switch
// too (deadlock) or, released, silently let the held rebuild through and make
// the assertion vacuous.
type switchProxy struct {
	inner     http.Handler
	innerHost string
	srv       *httptest.Server

	mu   sync.Mutex
	seen []gateResumeCall
	hook func(n int, s resumeSeen) *hostapi.WireError

	cmdsMu   sync.Mutex
	holds    []*commandsHold
	allHolds []*commandsHold
}

func newSwitchProxy(t *testing.T, m *minired) *switchProxy {
	t.Helper()
	p := &switchProxy{inner: m.srv.Handler(), innerHost: m.srv.Addr()}
	p.srv = httptest.NewServer(p)
	t.Cleanup(p.srv.Close)
	// Registered after srv.Close so it runs first (cleanups run LIFO): every held
	// handler must be released before httptest.Server.Close waits for it, or a
	// failed assertion would hang the suite instead of failing it.
	t.Cleanup(p.releaseAllHolds)
	return p
}

// armCommandsHold queues a hold for the next session.commands RPC and returns
// it. Holds are served in FIFO order; a call that finds no armed hold passes
// straight through.
func (p *switchProxy) armCommandsHold() *commandsHold {
	h := &commandsHold{seen: make(chan struct{}), release: make(chan struct{})}
	p.cmdsMu.Lock()
	p.holds = append(p.holds, h)
	p.allHolds = append(p.allHolds, h)
	p.cmdsMu.Unlock()
	return h
}

// releaseAllHolds releases every hold this proxy ever handed out and drops the
// ones still queued. Safe to call multiple times.
func (p *switchProxy) releaseAllHolds() {
	p.cmdsMu.Lock()
	all := append([]*commandsHold(nil), p.allHolds...)
	p.holds = nil
	p.cmdsMu.Unlock()
	for _, h := range all {
		h.Release()
	}
}

// setHook installs the per-resume hook. n is the 1-based index of the resume in
// the order the adapter sent them.
func (p *switchProxy) setHook(fn func(n int, s resumeSeen) *hostapi.WireError) {
	p.mu.Lock()
	p.hook = fn
	p.mu.Unlock()
}

func (p *switchProxy) calls() []gateResumeCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]gateResumeCall(nil), p.seen...)
}

func (p *switchProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
					var hold *commandsHold
					if len(p.holds) > 0 {
						hold = p.holds[0]
						p.holds = p.holds[1:]
					}
					p.cmdsMu.Unlock()
					if hold != nil {
						hold.markSeen()
						<-hold.release
					}
				}
			}
		}
	}
	forward := r.Clone(r.Context())
	forward.Host = p.innerHost
	p.inner.ServeHTTP(w, forward)
}

// ---------- gate state helpers ----------

// fullSeqState is the complete delivery-gate and rebuild bookkeeping, including
// the dead-gate marker, the ownership/request tokens and the derived gate owner.
type fullSeqState struct {
	gate, gateDead, resyncBusy, rebuilding, resyncAgain, forceHistory bool
	pending                                                           int
	cursor, loopGen, resyncReqGen                                     uint64
	owner                                                             gateOwner
}

// fullSeqStateLocked reads the bookkeeping. The caller holds seqMu.
func fullSeqStateLocked(h *Host) fullSeqState {
	return fullSeqState{
		gate:         h.gate,
		gateDead:     h.gateDead,
		resyncBusy:   h.resyncBusy,
		rebuilding:   h.rebuilding,
		resyncAgain:  h.resyncAgain,
		forceHistory: h.forceHistory,
		pending:      len(h.pending),
		cursor:       h.lastSeq,
		loopGen:      h.loopGen,
		resyncReqGen: h.resyncReqGen,
		owner:        h.gateOwnerLocked(),
	}
}

func readFullSeqState(h *Host) fullSeqState {
	h.seqMu.Lock()
	defer h.seqMu.Unlock()
	return fullSeqStateLocked(h)
}

// requireCleanSessionState asserts the state a session switch's attach leaves
// and that no superseded rebuild may disturb: the gate is open and owned by
// nobody, no loop or rebuild is running, no round is queued, the drop request is
// clear, the buffer is empty and the cursor is still the new session's.
func requireCleanSessionState(t *testing.T, h *Host, what string) fullSeqState {
	t.Helper()
	st := readFullSeqState(h)
	if st.gate || st.gateDead || st.resyncBusy || st.rebuilding || st.resyncAgain || st.forceHistory || st.pending != 0 || st.cursor != 0 || st.owner != gateOwnerNone {
		t.Fatalf("%s: state = %+v, want the new session's clean state (open gate, no owner, cursor 0, empty buffer, no queued work)", what, st)
	}
	return st
}

// waitRebuildMuIdle proves that no rebuild is inside rebuildWith any more: the
// mutex is held for a rebuild's whole run including its abort cleanup, so
// acquiring and releasing it means an in-flight (possibly superseded) rebuild
// has finished. The tests hold no session lock, so the lock order is respected.
func waitRebuildMuIdle(t *testing.T, h *Host, what string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		h.rebuildMu.Lock()
		h.rebuildMu.Unlock()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: the rebuild never released rebuildMu", what)
	}
}

// assertStaleRebuildLeftNewSessionClean checks what a rebuild superseded by
// NewSession must leave behind, and that the new session's stream still delivers
// its first frame at cursor 1 (a cursor the stale rebuild had advanced past the
// old session's sequence would drop it as a duplicate).
func assertStaleRebuildLeftNewSessionClean(t *testing.T, h *Host, log *gateEventLog, m *minired) {
	t.Helper()
	requireCleanSessionState(t, h, "after the stale rebuild returned")
	if got := h.HistorySnapshot(); len(got.History) != 0 {
		t.Fatalf("the new session's history = %+v, want empty: the stale rebuild wrote the old session's history", got.History)
	}
	requireNoRebuildSnapshot(t, h)
	events := log.snapshot()
	if n := countGateEvents(events, "rebuild.ready"); n != 0 {
		t.Fatalf("the stale rebuild published %d RebuildReady fences for the new session: %v", n, gateFenceGens(events))
	}
	if notices := gateNotices(events, "could not resynchronize"); len(notices) != 0 {
		t.Fatalf("the superseded rebuild reported a failure notice: %q", notices)
	}
	host2 := m.factory.last(t)
	host2.emit(agenthost.RunStarted{RunID: "r3", Prompt: "fresh"})
	log.waitCount(t, "the new session's first frame was delivered", "run.started", 1)
	if st := readFullSeqState(h); st.cursor != 1 || st.gate || st.pending != 0 {
		t.Fatalf("state after the new session's first frame = %+v, want cursor 1 on an open gate", st)
	}
}

// ---------- Finding 1: session generation supersedes a rebuild ----------

// TestStaleRebuildAcrossSessionSwitchAborts pins the session-generation rule: a
// rebuild in flight while NewSession switches the adapter to a fresh session
// must not write anything that belongs to the session it was started for.
// Without the generation checks the stale rebuild commits the OLD session's
// resume cursor, history and authoritative snapshot into the NEW session — its
// first live frame is then dropped as a duplicate (seq <= stale cursor) and the
// front-end is handed a snapshot and fence from a session it left.
func TestStaleRebuildAcrossSessionSwitchAborts(t *testing.T) {
	t.Run("a resync loop round superseded by NewSession aborts cleanly", func(t *testing.T) {
		m := newMinired(t)
		proxy := newSwitchProxy(t, m)
		c := connectThrough(t, proxy.srv.URL, m.ownerTok)
		h := mustOpenHost(t, c, Options{Cwd: m.cwd})
		host1 := m.factory.last(t)
		sid1 := h.sessionIDValue()
		seedCommittedAndInFlightTurn(t, h, host1) // seq 1..4, cursor 4
		log := logHostEvents(h)

		// A forced-history round: if it were allowed to commit after the switch
		// it would publish the OLD session's authoritative snapshot and fence.
		hold := proxy.armCommandsHold()
		h.overflowResync()
		hold.waitSeen(t, "the resync loop's forced-history round")
		if st := readFullSeqState(h); !st.rebuilding || !st.resyncBusy || !st.gate || st.cursor != 4 || st.owner != gateOwnerRebuild {
			t.Fatalf("state with the loop's rebuild held at session.commands = %+v, want an in-flight, loop-owned, closed gate at cursor 4", st)
		}

		// The switch runs while the stale rebuild is still blocked inside its
		// command fetch. NewSession must not wait for it (its own
		// session.commands consumes no armed hold).
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := h.NewSession(ctx); err != nil {
			t.Fatalf("NewSession while a rebuild was in flight: %v", err)
		}
		sid2 := h.sessionIDValue()
		if sid2 == "" || sid2 == sid1 {
			t.Fatalf("NewSession landed on %q, want a fresh session distinct from %q", sid2, sid1)
		}

		// The switch has landed on the host and in the adapter; now let the stale
		// rebuild run to its commit point.
		hold.Release()
		waitRebuildMuIdle(t, h, "the superseded loop round")
		// An orphaned loop must not report a failure for the session it lost.
		waitUntil(t, "the orphaned loop exited", func() bool {
			st := readFullSeqState(h)
			return !st.rebuilding && !st.resyncBusy && !st.resyncAgain
		})
		assertStaleRebuildLeftNewSessionClean(t, h, log, m)

		if calls := proxy.calls(); len(calls) != 2 {
			t.Fatalf("session.resume calls = %d (%+v), want 2: the stale round's incremental and forced-history resumes only", len(calls), calls)
		}
	})

	t.Run("a direct rebuild superseded by NewSession returns errRebuildSuperseded", func(t *testing.T) {
		m := newMinired(t)
		proxy := newSwitchProxy(t, m)
		c := connectThrough(t, proxy.srv.URL, m.ownerTok)
		h := mustOpenHost(t, c, Options{Cwd: m.cwd})
		host1 := m.factory.last(t)
		sid1 := h.sessionIDValue()
		seedCommittedAndInFlightTurn(t, h, host1) // seq 1..4, cursor 4
		log := logHostEvents(h)

		// A drop request raised before the lease recovery's direct rebuild makes it
		// a full rebuild: committing after the switch would publish the old
		// session's snapshot.
		h.seqMu.Lock()
		h.markForceHistoryLocked()
		h.seqMu.Unlock()

		hold := proxy.armCommandsHold()
		done := make(chan error, 1)
		go func() { done <- h.rebuild() }()
		hold.waitSeen(t, "the direct rebuild")
		if st := readFullSeqState(h); !st.rebuilding || !st.gate || st.resyncBusy || st.cursor != 4 {
			t.Fatalf("state with the direct rebuild held at session.commands = %+v, want a gated, non-loop rebuild at cursor 4", st)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := h.NewSession(ctx); err != nil {
			t.Fatalf("NewSession while a direct rebuild was in flight: %v", err)
		}
		sid2 := h.sessionIDValue()
		if sid2 == "" || sid2 == sid1 {
			t.Fatalf("NewSession landed on %q, want a fresh session distinct from %q", sid2, sid1)
		}

		hold.Release()
		select {
		case err := <-done:
			if !errors.Is(err, errRebuildSuperseded) {
				t.Fatalf("the direct rebuild superseded by a session switch returned %v, want errRebuildSuperseded", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("the superseded direct rebuild did not return after the switch landed")
		}
		assertStaleRebuildLeftNewSessionClean(t, h, log, m)

		// Only the direct rebuild's two resumes (incremental, forced history).
		if calls := proxy.calls(); len(calls) != 2 {
			t.Fatalf("session.resume calls = %d (%+v), want 2: the direct rebuild's incremental and forced-history resumes", len(calls), calls)
		}
	})

	t.Run("a direct rebuild does not run while an attach owns the gate", func(t *testing.T) {
		stub := newRPCStub(t)
		h := newStubHost(t, stub)
		h.seqMu.Lock()
		h.gate = true // attach owner: gate closed, nothing rebuilding, no loop
		h.seqMu.Unlock()

		if err := h.rebuild(); !errors.Is(err, errRebuildSuperseded) {
			t.Fatalf("rebuild() while an attach owns the gate = %v, want errRebuildSuperseded", err)
		}
		st := readFullSeqState(h)
		if !st.gate || st.owner != gateOwnerAttach || st.rebuilding || st.pending != 0 {
			t.Fatalf("state after the refused direct rebuild = %+v, want the attach's gate untouched", st)
		}
		if n := len(stub.requests(hostapi.MethodSessionResume)); n != 0 {
			t.Fatalf("the refused direct rebuild sent %d session.resume calls, want 0", n)
		}
	})

	t.Run("a loop round whose ownership token was superseded does not run", func(t *testing.T) {
		stub := newRPCStub(t)
		h := newStubHost(t, stub)
		h.seqMu.Lock()
		h.gate = true
		h.resyncBusy = true
		h.loopGen = 7 // a newer loop owns the bookkeeping now
		h.seqMu.Unlock()

		if err := h.rebuildInLoop(6); !errors.Is(err, errRebuildSuperseded) {
			t.Fatalf("rebuildInLoop with a superseded token = %v, want errRebuildSuperseded", err)
		}
		st := readFullSeqState(h)
		if !st.gate || !st.resyncBusy || st.rebuilding || st.owner != gateOwnerRebuild {
			t.Fatalf("state after the orphaned loop round = %+v, want the live loop's gate and bookkeeping untouched", st)
		}
		if n := len(stub.requests(hostapi.MethodSessionResume)); n != 0 {
			t.Fatalf("the orphaned loop round sent %d session.resume calls, want 0", n)
		}
	})

	t.Run("a subscription opened for a superseded session generation is discarded", func(t *testing.T) {
		m := newMinired(t)
		proxy := newSwitchProxy(t, m)
		c := connectThrough(t, proxy.srv.URL, m.ownerTok)
		h := mustOpenHost(t, c, Options{Cwd: m.cwd})
		h.subMu.Lock()
		installed := h.sub
		h.subMu.Unlock()
		if installed == nil {
			t.Fatal("Open installed no subscription to compare against")
		}
		h.seqMu.Lock()
		stale := h.sessionGen - 1
		h.seqMu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := h.subscribeForSession(ctx, "sub-stale-generation", h.sessionIDValue(), "", stale)
		if !errors.Is(err, errRebuildSuperseded) {
			t.Fatalf("subscribeForSession with a superseded generation = %v, want errRebuildSuperseded", err)
		}
		h.subMu.Lock()
		now := h.sub
		h.subMu.Unlock()
		if now != installed {
			t.Fatal("a stream opened for a superseded session generation replaced the installed subscription")
		}
	})
}

// ---------- Finding 2: loop ownership and request generation ----------

// TestFailResyncLoopKeepsANewerQueuedRequestAndClearsAnOlderOne pins the final-
// failure cleanup of the resync loop. A request raised after the loop's last
// round began (resyncReqGen moved) is newer than everything the spent budget
// covered: it must be kept and promoted to a fresh loop, or the pending-buffer
// overflow's forced-history round was lost for good. A request that predates the
// round was already covered by the failed attempts: it is cleared with the loop
// and the gate is left closed and dead with exactly one notice. An orphaned loop
// (loopGen moved by a session switch) touches nothing and reports nothing.
func TestFailResyncLoopKeepsANewerQueuedRequestAndClearsAnOlderOne(t *testing.T) {
	t.Run("a request that predates the round is cleared and the gate marked dead", func(t *testing.T) {
		h := newUnitHost()
		h.seqMu.Lock()
		token := h.beginLoopLocked()
		// A round queued before this round began: numbered by queueResyncLocked,
		// and captured as roundReqGen the way rebuildLoop captures it.
		h.queueResyncLocked()
		roundReqGen := h.resyncReqGen
		h.seqMu.Unlock()

		h.failResyncLoop(token, roundReqGen, hostapi.ResyncOverflow, errors.New("injected: resume refused"))

		st := readFullSeqState(h)
		if st.resyncBusy || st.resyncAgain {
			t.Fatalf("state after the final failure = %+v, want the spent loop's bookkeeping cleared", st)
		}
		if !st.gate || !st.gateDead || st.owner != gateOwnerDead {
			t.Fatalf("state after the final failure = %+v, want the gate closed on purpose and owned by nobody (gateOwnerDead)", st)
		}
		if st.loopGen != token {
			t.Fatalf("loopGen = %d, want the exhausted loop's token %d left in place", st.loopGen, token)
		}
		notices := gateNotices(drainQueue(h), "could not resynchronize with the host")
		if len(notices) != 1 {
			t.Fatalf("resync failure notices = %q, want exactly one", notices)
		}
		if !strings.Contains(notices[0], "overflow") || !strings.Contains(notices[0], "injected: resume refused") {
			t.Fatalf("resync failure notice = %q, want the reason (overflow) and the cause", notices[0])
		}
	})

	t.Run("an orphaned loop reports nothing and touches nothing", func(t *testing.T) {
		h := newUnitHost()
		h.seqMu.Lock()
		token := h.beginLoopLocked()
		// A session switch orphaned this loop: it bumped loopGen and took the
		// flags over (switchTo clears resyncBusy and keeps the attach's gate).
		h.loopGen++
		h.resyncBusy = false
		h.resyncAgain = false
		h.gate = true
		h.seqMu.Unlock()

		h.failResyncLoop(token, 0, hostapi.ResyncOverflow, errors.New("injected: resume refused"))

		st := readFullSeqState(h)
		if st.resyncBusy || st.resyncAgain || st.gateDead || !st.gate || st.owner != gateOwnerAttach {
			t.Fatalf("state after an orphaned loop's failure = %+v, want the new attach's gate untouched and no dead marker", st)
		}
		if q := drainQueue(h); len(q) != 0 {
			t.Fatalf("an orphaned loop enqueued %v, want nothing: a failure of the session it lost must not be reported", gateEventNames(q))
		}
	})

	t.Run("stopResyncLoop leaves a newer loop's bookkeeping alone", func(t *testing.T) {
		h := newUnitHost()
		h.seqMu.Lock()
		orphaned := h.beginLoopLocked()
		h.loopGen++ // a switch orphaned the first loop
		fresh := h.beginLoopLocked()
		h.seqMu.Unlock()

		h.stopResyncLoop(orphaned)
		st := readFullSeqState(h)
		if !st.resyncBusy || !st.gate {
			t.Fatalf("stopResyncLoop of an orphaned loop cleared the live loop's bookkeeping: %+v", st)
		}
		if st.loopGen != fresh {
			t.Fatalf("loopGen = %d, want the live loop's token %d", st.loopGen, fresh)
		}

		h.stopResyncLoop(fresh)
		if st := readFullSeqState(h); st.resyncBusy || st.resyncAgain {
			t.Fatalf("stopResyncLoop of the live loop left bookkeeping behind: %+v", st)
		}
	})

	t.Run("a request raised during the final failing round is promoted to a fresh loop", func(t *testing.T) {
		m := newMinired(t)
		proxy := newSwitchProxy(t, m)
		c := connectThrough(t, proxy.srv.URL, m.ownerTok)
		h := mustOpenHost(t, c, Options{Cwd: m.cwd})
		host := m.factory.last(t)
		seedCommittedAndInFlightTurn(t, h, host) // seq 1..4, cursor 4
		log := logHostEvents(h)

		reachedFinal := make(chan struct{})
		releaseFinal := make(chan struct{})
		var finalOnce, relOnce sync.Once
		release := func() { relOnce.Do(func() { close(releaseFinal) }) }
		t.Cleanup(release)
		proxy.setHook(func(n int, _ resumeSeen) *hostapi.WireError {
			switch n {
			case 1, 2:
				return hostapi.NewError(hostapi.ErrCodeUnavailable, "injected: resume refused")
			case 3:
				// Hold the last attempt of the budget so a new request can land
				// while it is in flight.
				finalOnce.Do(func() { close(reachedFinal) })
				<-releaseFinal
				return hostapi.NewError(hostapi.ErrCodeUnavailable, "injected: resume refused")
			}
			return nil
		})

		h.overflowResync()
		select {
		case <-reachedFinal:
		case <-time.After(15 * time.Second):
			t.Fatal("the resync loop never reached its third (final) attempt")
		}
		before := readFullSeqState(h)
		if !before.resyncBusy || !before.rebuilding {
			t.Fatalf("state during the final attempt = %+v, want the loop and its round in flight", before)
		}

		// The second request lands while the final attempt is held: it is newer
		// than everything the failing rounds covered, so the final-failure cleanup
		// must keep it and promote it instead of clearing it with the spent budget.
		h.overflowResync()
		if st := readFullSeqState(h); !st.resyncAgain || !st.resyncBusy || st.resyncReqGen == before.resyncReqGen {
			t.Fatalf("state after the in-flight request = %+v, want it queued (resyncAgain) and numbered", st)
		}
		release()

		// Wait for the loop bookkeeping to settle and then check the gate: a
		// cleanup that dropped the newer request instead of promoting it leaves the
		// gate closed and dead here.
		waitUntil(t, "the resync loop's bookkeeping settled", func() bool {
			st := readFullSeqState(h)
			return !st.resyncBusy && !st.rebuilding && !st.resyncAgain
		})
		st := readFullSeqState(h)
		if st.gate || st.gateDead {
			t.Fatalf("state after the failing rounds = %+v, want the promoted round to have opened the gate: the request raised during the final round must be kept and promoted, not cleared with the spent budget", st)
		}
		if st.forceHistory {
			t.Fatalf("forceHistory is still raised after the promoted round committed: %+v", st)
		}
		if st.cursor != 4 {
			t.Fatalf("cursor after the promoted round = %d, want 4 (no live frames were emitted)", st.cursor)
		}
		if st.loopGen <= before.loopGen {
			t.Fatalf("loopGen = %d, want a fresh ownership token above the exhausted loop's %d", st.loopGen, before.loopGen)
		}

		// Three refused attempts, then the promoted round's own pair (incremental,
		// forced history): the promoted loop got a fresh failure budget instead of
		// being dropped with the spent one.
		calls := proxy.calls()
		if len(calls) != 5 {
			t.Fatalf("session.resume calls = %d (%+v), want 5: three refused attempts and the promoted round's incremental and forced-history resumes", len(calls), calls)
		}
		for i, want := range []bool{false, false, false, false, true} {
			if calls[i].includeHistory != want {
				t.Errorf("session.resume #%d = %+v, want includeHistory:%v", i+1, calls[i], want)
			}
		}
		for i := 0; i < 4; i++ {
			if calls[i].includeHistory || !calls[i].hasAfterSeq || calls[i].afterSeq != 4 {
				t.Errorf("session.resume #%d = %+v, want the incremental resume from cursor 4", i+1, calls[i])
			}
		}
		if !calls[4].hasAfterSeq || calls[4].afterSeq != 0 {
			t.Errorf("the promoted round's forced-history resume = %+v, want afterSeq 0", calls[4])
		}

		log.waitCount(t, "the promoted round published its snapshot fence", "rebuild.ready", 1)
		events := log.snapshot()
		if notices := gateNotices(events, "could not resynchronize"); len(notices) != 0 {
			t.Fatalf("the promoted round reported a failure notice: %q", notices)
		}
		snap := awaitRebuildSnapshot(t, h, 5*time.Second)
		if snap.Generation != 1 {
			t.Fatalf("snapshot generation = %d, want 1 (the promoted round is the first full rebuild)", snap.Generation)
		}
		if fences := gateFenceGens(events); len(fences) != 1 || fences[0] != snap.Generation {
			t.Fatalf("RebuildReady fences = %v, want exactly the snapshot's generation %d", fences, snap.Generation)
		}
		if hist := snapshotHistoryText(snap.History); !strings.Contains(hist, "committed answer") {
			t.Fatalf("snapshot history = %q, want the committed turn", hist)
		}
	})
}

// ---------- Finding 3: the dead gate and its revival ----------

// TestDeadGateIsReportedOnceAndRevivedByANewTrigger pins the dead-gate rule. A
// resync loop that spent its three-attempt budget leaves the gate closed on
// purpose, tells the front-end exactly once and marks the gate dead — a state
// that is neither an attach nor a rebuild. A new trigger (here the outbound
// overflow, plus the pending-buffer overflow that acceptLocked classifies) must
// revive a FRESH loop with a fresh failure budget and the gate still closed,
// instead of recording a request for a loop that no longer exists.
func TestDeadGateIsReportedOnceAndRevivedByANewTrigger(t *testing.T) {
	t.Run("a pending-buffer overflow on a dead gate reports a resync reason", func(t *testing.T) {
		h := newUnitHost()
		h.seqMu.Lock()
		h.gate = true
		h.gateDead = true
		for i := 0; i < pendingCap; i++ {
			h.bufferLocked(gateEv(hostapi.EventTypeTextDelta, "e1", uint64(i+1), `{"delta":"x"}`))
		}
		before := h.resyncReqGen
		reason := h.acceptLocked(gateEv(hostapi.EventTypeTextDelta, "e1", uint64(pendingCap+1), `{"delta":"dropped"}`))
		st := fullSeqStateLocked(h)
		h.seqMu.Unlock()

		if reason != hostapi.ResyncOverflow {
			t.Fatalf("acceptLocked on a dead gate with a full pending buffer = %q, want %q: the overflow must reach onSequenced so a fresh loop can be revived", reason, hostapi.ResyncOverflow)
		}
		if !st.forceHistory || !st.resyncAgain || st.resyncReqGen != before+1 {
			t.Fatalf("state after the dead-gate overflow = %+v, want forceHistory raised and a round queued (resyncReqGen %d → %d)", st, before, st.resyncReqGen)
		}
		if st.owner != gateOwnerDead {
			t.Fatalf("gate owner = %v, want gateOwnerDead", st.owner)
		}
	})

	t.Run("a pending-buffer overflow behind a live owner queues silently", func(t *testing.T) {
		h := newUnitHost()
		h.seqMu.Lock()
		h.gate = true
		h.resyncBusy = true // a live resync loop owns the gate and will consume the round
		for i := 0; i < pendingCap; i++ {
			h.bufferLocked(gateEv(hostapi.EventTypeTextDelta, "e1", uint64(i+1), `{"delta":"x"}`))
		}
		reason := h.acceptLocked(gateEv(hostapi.EventTypeTextDelta, "e1", uint64(pendingCap+1), `{"delta":"drop"}`))
		st := fullSeqStateLocked(h)
		h.seqMu.Unlock()

		if reason != "" {
			t.Fatalf("acceptLocked behind a live loop = %q, want no resync reason: the owner consumes the queued round", reason)
		}
		if !st.forceHistory || !st.resyncAgain || st.owner != gateOwnerRebuild {
			t.Fatalf("state after the overflow behind a live loop = %+v, want forceHistory raised, the round queued and the loop still the owner", st)
		}
	})

	t.Run("three refused attempts leave a dead gate that a new trigger revives", func(t *testing.T) {
		m := newMinired(t)
		proxy := newSwitchProxy(t, m)
		c := connectThrough(t, proxy.srv.URL, m.ownerTok)
		h := mustOpenHost(t, c, Options{Cwd: m.cwd})
		host := m.factory.last(t)
		seedCommittedAndInFlightTurn(t, h, host) // seq 1..4, cursor 4
		log := logHostEvents(h)

		var refuse atomic.Bool
		refuse.Store(true)
		proxy.setHook(func(_ int, _ resumeSeen) *hostapi.WireError {
			if refuse.Load() {
				return hostapi.NewError(hostapi.ErrCodeUnavailable, "injected: resume refused")
			}
			return nil
		})

		h.overflowResync()
		waitUntil(t, "the loop exhausted its failure budget", func() bool {
			return readFullSeqState(h).gateDead
		})
		log.waitFor(t, "the dead gate reported once", func(evs []agenthost.Event) bool {
			return len(gateNotices(evs, "could not resynchronize with the host")) >= 1
		})
		st := readFullSeqState(h)
		if !st.gate || st.owner != gateOwnerDead || st.resyncBusy || st.rebuilding || st.resyncAgain {
			t.Fatalf("state after the final failure = %+v, want the gate closed and dead with no loop or rebuild left", st)
		}
		if !st.forceHistory {
			t.Fatal("forceHistory is clear after the failed loop: the drop request must stay raised for the next rebuild")
		}
		if calls := proxy.calls(); len(calls) != 3 {
			t.Fatalf("session.resume calls = %d (%+v), want 3 (one per failed round)", len(calls), calls)
		}
		requireNoRebuildSnapshot(t, h)

		// A new trigger while the gate is dead: a fresh loop with a fresh failure
		// budget must be revived (not a request recorded for a loop that is gone).
		refuse.Store(false)
		h.overflowResync()
		waitUntil(t, "the resync loop's bookkeeping settled", func() bool {
			st := readFullSeqState(h)
			return !st.resyncBusy && !st.rebuilding
		})
		final := readFullSeqState(h)
		if final.gateDead || final.gate || final.resyncAgain {
			t.Fatalf("state after the new trigger = %+v, want a revived loop that opened the gate (a dead gate is not an attach: a new trigger must revive a fresh loop, not record a request nobody consumes)", final)
		}
		if final.forceHistory {
			t.Fatalf("forceHistory is still raised after the revived round committed: %+v", final)
		}
		if final.cursor != 4 {
			t.Fatalf("cursor after the revived round = %d, want 4 (no live frames were emitted)", final.cursor)
		}
		calls := proxy.calls()
		if len(calls) != 5 {
			t.Fatalf("session.resume calls = %d (%+v), want 5: three refused attempts and the revived round's incremental and forced-history resumes", len(calls), calls)
		}
		for i, want := range []bool{false, false, false, false, true} {
			if calls[i].includeHistory != want {
				t.Errorf("session.resume #%d = %+v, want includeHistory:%v", i+1, calls[i], want)
			}
		}
		if !calls[3].hasAfterSeq || calls[3].afterSeq != 4 {
			t.Errorf("the revived round's first resume = %+v, want the incremental resume from cursor 4", calls[3])
		}
		if !calls[4].hasAfterSeq || calls[4].afterSeq != 0 {
			t.Errorf("the revived round's forced-history resume = %+v, want afterSeq 0", calls[4])
		}

		log.waitCount(t, "the revived round published its snapshot fence", "rebuild.ready", 1)
		events := log.snapshot()
		notices := gateNotices(events, "could not resynchronize with the host")
		if len(notices) != 1 {
			t.Fatalf("resync failure notices = %q, want exactly the one from the exhausted loop", notices)
		}
		snap := awaitRebuildSnapshot(t, h, 5*time.Second)
		if fences := gateFenceGens(events); len(fences) != 1 || fences[0] != snap.Generation {
			t.Fatalf("RebuildReady fences = %v, want exactly the snapshot's generation %d", fences, snap.Generation)
		}
		if hist := snapshotHistoryText(snap.History); !strings.Contains(hist, "committed answer") {
			t.Fatalf("snapshot history = %q, want the committed turn", hist)
		}
	})
}

// ---------- Finding 4: promotion closes the gate atomically ----------

// TestPromotionClosesTheGateAtomically pins the handoff from a direct rebuild to
// the resync loop its queued request is promoted to. maybePromoteLocked takes
// the loop and closes the gate in one seqMu hold and launches the loop with the
// token it will be checked against, so no live frame is delivered between the
// direct rebuild's commit and the promoted loop's first round, and the promoted
// loop's own bookkeeping is the one that is cleared when it finishes.
func TestPromotionClosesTheGateAtomically(t *testing.T) {
	t.Run("maybePromoteLocked closes the gate under the same hold that takes the loop", func(t *testing.T) {
		h := newUnitHost()
		h.seqMu.Lock()
		h.gate = false    // the direct rebuild's commit just opened the gate
		h.gateDead = true // a stale dead marker must not survive the promotion
		h.resyncAgain = true
		before := h.loopGen
		token, promote := h.maybePromoteLocked()
		st := fullSeqStateLocked(h)
		h.seqMu.Unlock()

		if !promote {
			t.Fatal("maybePromoteLocked did not promote a queued round when no loop was running")
		}
		if !st.gate {
			t.Fatal("the promotion left the gate open: a live frame could be delivered before the promoted loop's first round")
		}
		if st.gateDead {
			t.Fatal("the promotion left the dead-gate marker set")
		}
		if !st.resyncBusy || st.resyncAgain {
			t.Fatalf("state after the promotion = %+v, want the loop busy and the queued flag consumed", st)
		}
		if st.owner != gateOwnerRebuild {
			t.Fatalf("gate owner after the promotion = %v, want gateOwnerRebuild", st.owner)
		}
		if token == before || token != st.loopGen {
			t.Fatalf("promoted token = %d (loopGen %d, previous %d), want a fresh token matching loopGen", token, st.loopGen, before)
		}
	})

	t.Run("a live frame during the promoted round is buffered and replayed after its snapshot", func(t *testing.T) {
		m := newMinired(t)
		proxy := newSwitchProxy(t, m)
		c := connectThrough(t, proxy.srv.URL, m.ownerTok)
		h := mustOpenHost(t, c, Options{Cwd: m.cwd})
		host := m.factory.last(t)
		seedCommittedAndInFlightTurn(t, h, host) // seq 1..4, cursor 4
		log := logHostEvents(h)

		// One hold for the direct rebuild's command fetch, one for the promoted
		// loop's (FIFO: the direct rebuild's call is the next one).
		directHold := proxy.armCommandsHold()
		promotedHold := proxy.armCommandsHold()
		done := make(chan error, 1)
		go func() { done <- h.rebuild() }()
		directHold.waitSeen(t, "the direct rebuild")
		if st := readFullSeqState(h); !st.rebuilding || !st.gate || st.cursor != 4 {
			t.Fatalf("state with the direct rebuild held = %+v, want a gated rebuild at cursor 4", st)
		}

		// A request raised while the direct rebuild holds the gate is queued for
		// its epilogue to promote (with forceHistory, so the promoted round is a
		// full rebuild that publishes a snapshot).
		h.overflowResync()
		if st := readFullSeqState(h); !st.resyncAgain || st.resyncBusy || !st.rebuilding || !st.gate || !st.forceHistory {
			t.Fatalf("state after the in-flight overflow request = %+v, want it queued behind the direct rebuild", st)
		}
		directHold.Release()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("direct rebuild: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("the direct rebuild did not return")
		}

		// The promoted loop's command fetch is the point where the gate is closed
		// AND its subscription is installed: a live frame emitted now belongs to a
		// closed gate and must be buffered, never delivered.
		promotedHold.waitSeen(t, "the promoted loop")
		if st := readFullSeqState(h); !st.gate || !st.resyncBusy || !st.rebuilding || st.cursor != 4 || st.pending != 0 || st.owner != gateOwnerRebuild {
			t.Fatalf("state with the promoted loop held at session.commands = %+v, want a closed gate owned by the rebuild at cursor 4 with an empty buffer", st)
		}
		host.emit(agenthost.TextDelta{RunID: "r2", Delta: "after"})
		waitUntil(t, "the live frame was buffered behind the promoted loop's gate", func() bool {
			st := readFullSeqState(h)
			return st.pending == 1 && st.cursor == 4
		})
		if evs := log.snapshot(); len(evs) != 0 {
			t.Fatalf("events delivered while the promoted loop held the gate: %v", gateEventNames(evs))
		}

		promotedHold.Release()
		waitSequencedIdle(t, h, "the promoted round settles")
		st := readFullSeqState(h)
		if st.cursor != 5 || st.pending != 0 {
			t.Fatalf("state after the promoted round = %+v, want cursor 5 and an empty buffer", st)
		}
		log.waitFor(t, "the promoted round published its snapshot and replayed the frame", func(evs []agenthost.Event) bool {
			return countGateEvents(evs, "rebuild.ready") >= 1 && countGateEvents(evs, "text.delta") >= 1
		})
		events := log.snapshot()
		names := gateEventNames(events)
		if len(names) != 2 || names[0] != "rebuild.ready" || names[1] != "text.delta" {
			t.Fatalf("event order = %v, want [rebuild.ready text.delta]: the fence must precede the buffered frame, delivered once", names)
		}
		snap := awaitRebuildSnapshot(t, h, 5*time.Second)
		if fences := gateFenceGens(events); len(fences) != 1 || fences[0] != snap.Generation {
			t.Fatalf("RebuildReady fences = %v, want exactly the snapshot's generation %d", fences, snap.Generation)
		}
		// The snapshot was taken at the history resume, before the live frame.
		if snap.Tail == nil || snap.Tail.RunID != "r2" || snap.Tail.Text != "hel" {
			t.Fatalf("snapshot tail = %+v, want the unfinished turn r2 with text \"hel\"", snap.Tail)
		}
		if notices := gateNotices(events, "could not resynchronize"); len(notices) != 0 {
			t.Fatalf("unexpected resync failure notice: %q", notices)
		}

		calls := proxy.calls()
		if len(calls) != 3 {
			t.Fatalf("session.resume calls = %d (%+v), want 3: the direct rebuild's incremental resume and the promoted round's incremental and forced-history resumes", len(calls), calls)
		}
		if calls[0].includeHistory || !calls[0].hasAfterSeq || calls[0].afterSeq != 4 {
			t.Fatalf("direct rebuild resume = %+v, want the incremental resume from cursor 4", calls[0])
		}
		if !calls[2].includeHistory || !calls[2].hasAfterSeq || calls[2].afterSeq != 0 {
			t.Fatalf("the promoted round's history resume = %+v, want includeHistory:true from afterSeq 0", calls[2])
		}
	})
}

// ---------- Finding 5: attach failure contract ----------

// TestAttachFailureGivesTheGateUpAndHandsTheSwitchToTheCoordinator pins the
// attach failure contract. When the subscription cannot be opened the switch has
// already happened on the host and the cache already names the new session, so
// there is nothing to roll back to: the attach owner gives the gate up (it must
// not stay closed with no owner, which would stall the stream forever, nor be
// marked dead), discards the old-session buffer/deferred/drop flags, and with
// heal=true hands the stream to the normal resync coordinator — one resume heals
// it, a host that stays unreachable spends the three-attempt budget and reports
// "could not resynchronize" once with the dead gate kept closed.
func TestAttachFailureGivesTheGateUpAndHandsTheSwitchToTheCoordinator(t *testing.T) {
	// attachNoise is the state a switch attach that could not open its stream
	// leaves behind: it owned the closed gate, had buffered a frame, had a
	// deferred request queued and a drop request raised for the session it left.
	attachNoise := func(h *Host) {
		h.seqMu.Lock()
		h.gate = true
		h.pending = []hostapi.WireEvent{gateEv(hostapi.EventTypeTextDelta, "e1", 5, `{"delta":"stale"}`)}
		h.resyncAgain = true
		h.markForceHistoryLocked()
		h.seqMu.Unlock()
	}

	t.Run("Open's attach (heal=false) gives the gate up and discards attach state", func(t *testing.T) {
		stub := newRPCStub(t)
		h := newStubHost(t, stub)
		if err := h.client.Close(); err != nil {
			t.Fatalf("closing the client: %v", err)
		}
		attachNoise(h)

		err := h.applyAttachWith(context.Background(), attachResult{
			sessionID:      "sess-new",
			role:           hostapi.RoleOwner,
			epoch:          "e2",
			subscriptionID: "sub-unreachable",
		}, false)
		if err == nil {
			t.Fatal("applyAttachWith on a closed client returned nil, want the subscribe error")
		}
		st := readFullSeqState(h)
		if st.gate || st.gateDead || st.pending != 0 || st.resyncAgain || st.forceHistory || st.resyncBusy || st.rebuilding {
			t.Fatalf("state after a failed heal=false attach = %+v, want the gate given up (open, no owner) and every attach flag cleared", st)
		}
		if st.owner != gateOwnerNone {
			t.Fatalf("gate owner after a failed heal=false attach = %v, want gateOwnerNone", st.owner)
		}
		if got := h.sessionIDValue(); got != "sess-new" {
			t.Fatalf("session id after the failed attach = %q, want the new session the wire switch already established", got)
		}
		if got := h.HistorySnapshot(); len(got.History) != 0 {
			t.Fatalf("history after the failed attach = %+v, want the new session's empty transcript", got.History)
		}
		if q := drainQueue(h); len(q) != 0 {
			t.Fatalf("a failed heal=false attach enqueued %v, want no notice (Open reports the error itself)", gateEventNames(q))
		}
		if n := len(stub.requests(hostapi.MethodSessionResume)); n != 0 {
			t.Fatalf("a failed heal=false attach started %d heal resume(s), want 0", n)
		}
	})

	t.Run("failAttach with heal=true heals the switch with one resume", func(t *testing.T) {
		m := newMinired(t)
		proxy := newSwitchProxy(t, m)
		c := connectThrough(t, proxy.srv.URL, m.ownerTok)
		h := mustOpenHost(t, c, Options{Cwd: m.cwd})
		host := m.factory.last(t)
		seedCommittedAndInFlightTurn(t, h, host) // seq 1..4, cursor 4
		log := logHostEvents(h)
		attachNoise(h)

		injected := errors.New("injected: attach subscription refused")
		if got := h.failAttach(injected, true); !errors.Is(got, injected) {
			t.Fatalf("failAttach returned %v, want the caller's subscribe error", got)
		}
		waitSequencedIdle(t, h, "the heal loop settles")
		st := readFullSeqState(h)
		if st.gateDead || st.forceHistory || st.cursor != 4 || st.pending != 0 {
			t.Fatalf("state after the healed attach = %+v, want an open, non-dead gate at cursor 4 with the attach's drop and buffer discarded", st)
		}
		calls := proxy.calls()
		if len(calls) != 1 {
			t.Fatalf("session.resume calls = %d (%+v), want 1: the heal's own resume", len(calls), calls)
		}
		if calls[0].includeHistory || !calls[0].subscribe {
			t.Fatalf("heal resume = %+v, want a subscribing incremental resume", calls[0])
		}
		if !calls[0].hasAfterSeq || calls[0].afterSeq != 4 {
			t.Fatalf("heal resume = %+v, want afterSeq 4 (the settled cursor)", calls[0])
		}
		events := log.snapshot()
		if notices := gateNotices(events, "could not resynchronize"); len(notices) != 0 {
			t.Fatalf("a healed attach reported a failure notice: %q", notices)
		}
		if n := countGateEvents(events, "rebuild.ready"); n != 0 {
			t.Fatalf("the heal published %d RebuildReady fences for an incremental resume", n)
		}
		requireNoRebuildSnapshot(t, h)

		// The healed stream is live: the next frame is delivered at the cursor.
		host.emit(agenthost.TextDelta{RunID: "r2", Delta: "healed"})
		log.waitCount(t, "the healed stream delivered a live frame", "text.delta", 1)
		if st := readFullSeqState(h); st.cursor != 5 || st.gate {
			t.Fatalf("state after the healed stream's first frame = %+v, want cursor 5 on an open gate", st)
		}
	})

	t.Run("a real applyAttach that cannot subscribe spends the heal budget and reports once", func(t *testing.T) {
		stub := newRPCStub(t)
		h := newStubHost(t, stub)
		if err := h.client.Close(); err != nil {
			t.Fatalf("closing the client: %v", err)
		}
		attachNoise(h)

		err := h.applyAttach(context.Background(), attachResult{
			sessionID:      "sess-new",
			role:           hostapi.RoleOwner,
			epoch:          "e2",
			subscriptionID: "sub-unreachable",
		})
		if err == nil {
			t.Fatal("applyAttach with a closed client returned nil, want the subscribe error")
		}
		waitUntil(t, "the heal loop finished its bookkeeping", func() bool {
			st := readFullSeqState(h)
			return !st.resyncBusy && !st.rebuilding && !st.resyncAgain
		})
		st := readFullSeqState(h)
		if !st.gate || !st.gateDead || st.owner != gateOwnerDead {
			t.Fatalf("state after the heal loop finished = %+v, want the gate kept closed and dead (gateOwnerDead): a switch attach that cannot subscribe must be handed to the resync coordinator", st)
		}
		if st.pending != 0 || st.forceHistory {
			t.Fatalf("state after the heal budget was spent = %+v, want the failed attach's buffer and drop request discarded", st)
		}
		if got := h.sessionIDValue(); got != "sess-new" {
			t.Fatalf("session id after the failed attach = %q, want %q", got, "sess-new")
		}
		notices := gateNotices(drainQueue(h), "could not resynchronize with the host")
		if len(notices) != 1 {
			t.Fatalf("resync failure notices = %q, want exactly one", notices)
		}
		if !strings.HasPrefix(notices[0], "could not resynchronize with the host (attach-failed): ") {
			t.Fatalf("resync failure notice = %q, want the attach-failed reason", notices[0])
		}
		requireNoRebuildSnapshot(t, h)
	})
}
