package tui

// This file implements the sub-agent transcript inspector (spec
// tasks/spec-tui-subagent-display.md §8.2/§8.3/§8.4/§8.7/§8.8/§8.9, Stage
// D2b1). Stage D1 owned the target/mode identity, the retirement notification
// and the single Release construction point; those live here unchanged. Stage
// D2b adds the request state machine, the paged full-sync accumulator, the
// delta merge, the error matrix, the frame-clock poll cadence, the bounded
// preview drawer, the fullscreen viewer and the asynchronous row indexing.
//
// Every mutable field is touched only from the Bubble Tea Update goroutine.
// A tea.Cmd closure captures values (host interface, session id, request
// identity, pure request heads) and never reads Model state, so a command that
// runs after a session switch still addresses the session it was issued for.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/cli/ui"
)

// Inspector timings and bounds (spec §8.2/§8.3/§8.8). The store budgets
// (viewMemoryBudget, viewSpoolQuota, viewsMaxDisk) and the row bounds
// (maxCachedBlockRows, maxRowIndexEntries, rowCacheBudgetRows, renderChunkBytes)
// are declared once in viewstore.go/rowsource.go; this file reads them.
const (
	startupGrace             = 5 * time.Second
	transcriptRequestTimeout = 10 * time.Second
	transcriptFinalTimeout   = 10 * time.Second
	releaseTimeout           = 5 * time.Second
	// indexBatchBlocks bounds how many blocks one async indexing batch counts.
	indexBatchBlocks = 8
	// indexBatchBytes bounds the summed body bytes of one async indexing batch;
	// a single block larger than this becomes a batch of its own.
	indexBatchBytes = 2 << 20
	// inspectorMaxViews is the LRU cap of cached target views (spec §8.3).
	inspectorMaxViews = 4
	// inspectorDesyncLimit is how many consecutive protocol resyncs make the
	// view terminal (spec §6.5).
	inspectorDesyncLimit = 3
	// subagentNotRegisteredMsg is the startup-grace expiry text. It is compared
	// literally by the late-registration recovery path in model.go and
	// subagent_jobs.go, so it is declared once here.
	subagentNotRegisteredMsg = "子 agent 尚未注册或已不可用"
	// inspectorDesyncMsg is the sticky terminal text after repeated protocol
	// violations.
	inspectorDesyncMsg = "transcript desync"
	// maxMetadataFallbackRows bounds the metadata snapshot retained for a
	// TooLarge fullscreen fallback so a long chain cannot cause an unbounded
	// duplicate in the inspector state.
	maxMetadataFallbackRows = 2048
	// transcriptTooLargeRetryPageBytes is the bounded page budget used by the
	// single manual fullscreen re-sync after ErrTranscriptTooLarge. hostmanager
	// still clamps it to its frame/page caps; a local host uses this as a hard
	// per-page budget.
	transcriptTooLargeRetryPageBytes = 4 << 20
)

// inspectorTerminalCause records the typed reason behind terminalErr so a
// retry policy never depends on matching localized error strings.
type inspectorTerminalCause uint8

const (
	causeNone inspectorTerminalCause = iota
	causeTooLarge
	causeOther
)

// fallbackRowMeta carries the live-row header fields so the metadata fallback
// keeps a useful header after the status row retires.
type fallbackRowMeta struct {
	desc      string
	activity  string
	tokens    int
	startedAt time.Time
}

type subagentInspectorMode int

const (
	inspectorNone subagentInspectorMode = iota
	inspectorPreview
	inspectorFullscreen
)

type transcriptRequestKind int

const (
	transcriptPoll transcriptRequestKind = iota
	transcriptPage
	transcriptFinal
)

// transcriptRequest is the complete identity of one in-flight request. A late
// response can only release itself: it never clears a newer request's current
// and never overwrites newer metadata (spec §8.2).
type transcriptRequest struct {
	id         uint64
	sessionID  string
	sessionGen uint64
	targetGen  uint64
	targetID   string
	kind       transcriptRequestKind
	cursor     string // transcriptPage only: the cursor this request carried
	cancel     context.CancelFunc
}

// subagentInspector is the whole inspector state. It is a value field of Model
// and is only mutated from the Update goroutine.
type subagentInspector struct {
	mode       subagentInspectorMode
	targetID   string
	targetGen  uint64
	sessionGen uint64
	watchID    string

	current *transcriptRequest

	nextTry       time.Time
	finalAt       time.Time
	finalPending  bool
	frozen        bool
	ended         bool
	terminalErr   string
	terminalCause inspectorTerminalCause
	// tooLargeRetried records the single manual fullscreen re-sync allowed
	// after a preview ErrTranscriptTooLarge; it resets on a successful commit
	// or target/session reset.
	tooLargeRetried bool
	// fallbackBlocks/fallbackOmitted/fallbackMeta are the bounded metadata
	// snapshot used after a target row retires while fullscreen fallback is
	// active. A live row is read directly instead.
	fallbackBlocks  []agentcore.SubAgentBlock
	fallbackOmitted int
	fallbackMeta    fallbackRowMeta
	// incomplete carries the reason a frozen final snapshot may be missing
	// content (timeout, target unavailable, terminal error).
	incomplete  string
	unsupported bool
	pinSeq      uint64
	starting    time.Time
	errMsg      string
	retry       int

	views     map[string]*subagentTranscriptView
	viewOrder []string
	window    *lineWindow
	follow    bool
	pinned    bool

	// indexSeq numbers async indexing batches. The request id itself comes from
	// a package-level counter so a late response can never collide with a request
	// issued after a reset (spec §8.2: 全局自增 reqID).
	indexSeq int

	// Test seams. Zero values select the production defaults.
	memoryBudget     int
	spoolQuota       int
	spoolDir         string
	viewsMaxDiskSeam int // overrides viewsMaxDisk when > 0
}

var (
	subagentWatchSeq atomic.Uint64
	subagentReqSeq   atomic.Uint64
)

// retireReason names why a sub-agent row is being removed.
type retireReason int

const (
	retireObserved retireReason = iota
	retireLaunchFail
	retireSweep
)

// currentSessionID is safe on a host-less model and on a nil host.
func (m Model) currentSessionID() string { return m.snapshot().Session.ID }

// releaseSubAgentPin captures only values. The returned command addresses the
// explicitly supplied old session even when it executes after NewSession/Resume
// changed the host's current session. Errors are intentionally fire-and-forget:
// the pin and its snapshots expire on their own TTL (spec §7.5).
func (m Model) releaseSubAgentPin(sid, targetID, watchID string, pinSeq uint64) tea.Cmd {
	if sid == "" || targetID == "" || watchID == "" || m.h == nil {
		return nil
	}
	tl, ok := m.h.(agenthost.SubAgentTranscriptHost)
	if !ok {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
		defer cancel()
		_, _ = tl.SubAgentTranscript(ctx, sid, targetID, agentcore.SubAgentTranscriptQuery{
			Release: true,
			Pin:     false,
			WatchID: watchID,
			PinSeq:  pinSeq,
		})
		return nil
	}
}

// ensureSubagentWatchID mints the inspector-session watch identity once. It
// survives target switches, preview/fullscreen switches and close; only
// resetSubagentInspector (session switch, host close) replaces it.
func (m *Model) ensureSubagentWatchID() {
	if m.inspector.watchID == "" {
		m.inspector.watchID = fmt.Sprintf("tui-%d-%d", os.Getpid(), subagentWatchSeq.Add(1))
	}
}

// ---------------------------------------------------------------------------
// View / store lifecycle (spec §8.3 memory bounds)
// ---------------------------------------------------------------------------

// ensureInspectorView returns the cached view of id, creating an empty one (and
// evicting the least recently used beyond inspectorMaxViews) as needed.
func (m *Model) ensureInspectorView(id string) *subagentTranscriptView {
	if id == "" {
		return nil
	}
	ins := &m.inspector
	if ins.views == nil {
		ins.views = make(map[string]*subagentTranscriptView)
	}
	if v, ok := ins.views[id]; ok {
		m.touchInspectorView(id)
		return v
	}
	v := &subagentTranscriptView{id: id}
	ins.views[id] = v
	ins.viewOrder = append(ins.viewOrder, id)
	m.touchInspectorView(id)
	m.evictInspectorViews()
	return v
}

// touchInspectorView moves id to the most-recent end of the LRU order.
func (m *Model) touchInspectorView(id string) {
	ins := &m.inspector
	for i, v := range ins.viewOrder {
		if v == id {
			ins.viewOrder = append(ins.viewOrder[:i], ins.viewOrder[i+1:]...)
			break
		}
	}
	ins.viewOrder = append(ins.viewOrder, id)
}

// evictInspectorViews closes and deletes the stores of views beyond the LRU
// cap, and then enforces the summed viewsMaxDisk ceiling defensively (spec §8.3).
func (m *Model) evictInspectorViews() {
	ins := &m.inspector
	for len(ins.viewOrder) > inspectorMaxViews {
		oldest := ins.viewOrder[0]
		ins.viewOrder = ins.viewOrder[1:]
		if v, ok := ins.views[oldest]; ok {
			releaseInspectorView(v)
			delete(ins.views, oldest)
		}
	}
	m.enforceViewsDisk()
}

// enforceViewsDisk closes the oldest views' stores until the summed physical
// spool size (committed views plus the single pending store) fits viewsMaxDisk.
// It is a defensive assertion: each store is already bounded by viewSpoolQuota.
// The oldest-first trimming itself lives in trimViewsDisk; this method only
// reconciles the derived view state afterwards. A view whose committed store
// was closed is reset exactly like an evicted view (ready=false, rev/instance
// zeroed), so the next poll starts from Rev=0 and re-syncs instead of asking
// with Known versions and accepting Unchanged with no content.
func (m *Model) enforceViewsDisk() {
	ins := &m.inspector
	limit := viewsMaxDisk
	if ins.viewsMaxDiskSeam > 0 {
		limit = ins.viewsMaxDiskSeam
	}
	// Oldest-first, pending store before committed store for the same view:
	// dropping uncommitted work costs the least, then whole committed views.
	stores := make([]*viewStore, 0, len(ins.viewOrder)*2)
	for _, id := range ins.viewOrder {
		v := ins.views[id]
		if v == nil {
			continue
		}
		if v.pending != nil {
			stores = append(stores, v.pending.store)
		}
		stores = append(stores, v.store)
	}
	if !viewsDiskOver(nonNilStores(stores), limit) {
		return
	}
	if trimViewsDisk(stores, limit) == 0 {
		return
	}
	for _, id := range ins.viewOrder {
		v := ins.views[id]
		if v == nil {
			continue
		}
		if v.pending != nil && v.pending.store != nil && v.pending.store.closed {
			discardPending(v)
		}
		if v.store != nil && v.store.closed {
			releaseInspectorView(v)
		}
	}
}

// releaseInspectorView closes a view's stores and drops every derived index.
// It is the single disposal used by LRU eviction, target switch and close.
func releaseInspectorView(v *subagentTranscriptView) {
	if v == nil {
		return
	}
	discardPending(v)
	if v.store != nil {
		v.store.Close()
		v.store = nil
	}
	v.clearIndices()
	v.ready = false
	v.instance = 0
	v.rev = 0
	v.pending = nil
}

// dropInspectorView removes id's view from the cache entirely.
func (m *Model) dropInspectorView(id string) {
	ins := &m.inspector
	if v, ok := ins.views[id]; ok {
		releaseInspectorView(v)
		delete(ins.views, id)
	}
	for i, v := range ins.viewOrder {
		if v == id {
			ins.viewOrder = append(ins.viewOrder[:i], ins.viewOrder[i+1:]...)
			break
		}
	}
}

// releaseOtherInspectorViews closes and deletes the stores of every cached
// view except exceptID, keeping each view's metadata entry (ready=false,
// rev/instance zeroed) so reopening re-syncs from Rev=0. closeInspector uses it
// to satisfy the "spool directory empty after close even with other active
// rows" rule without discarding the metadata index (spec §8.2 rule 8, §8.3).
func (m *Model) releaseOtherInspectorViews(exceptID string) {
	for id, v := range m.inspector.views {
		if id == exceptID {
			continue
		}
		releaseInspectorView(v)
	}
}

// targetView is the committed view of the current target, or nil.
func (m Model) targetView() *subagentTranscriptView {
	if m.inspector.views == nil || m.inspector.targetID == "" {
		return nil
	}
	return m.inspector.views[m.inspector.targetID]
}

// syncViewOrder rebuilds the seq order and seq→index map from the store. The
// D2a commit helpers deliberately clear every derived index, so the applier
// re-derives them here once per commit.
func syncViewOrder(v *subagentTranscriptView) {
	if v == nil || v.store == nil {
		return
	}
	v.order = v.store.SeqOrder()
	v.bySeq = make(map[int]int, len(v.order))
	for i, seq := range v.order {
		v.bySeq[seq] = i
	}
}

// resetViewIndex drops the row coordinate and every block row source so the
// next render re-derives them at the new width or block order.
func resetViewIndex(v *subagentTranscriptView) {
	if v == nil {
		return
	}
	v.rows = rowIndex{}
	v.chunks = nil
	v.indexing = nil
	v.cache = nil
	v.sources = nil
	v.counted = nil
	v.idxWidth = 0
}

// ---------------------------------------------------------------------------
// Mode transitions (spec §8.2 rules 2/8, §8.7, §8.8)
// ---------------------------------------------------------------------------

// toggleSubagentPanel handles a click on the status bar's sub-agent item: it
// opens the status drawer above the persistent bar, or closes it (including any
// open preview) when it is already up. With no live child there is nothing to
// show and the bar item is hidden, so the call is a no-op.
func (m *Model) toggleSubagentPanel() tea.Cmd {
	if m.subagents.active() == 0 {
		return nil
	}
	if m.subagents.panelOpen {
		return m.closeSubagentPanel()
	}
	return m.openSubagentPanel()
}

// openSubagentPanel shows the sub-agent status rows above the status bar. The
// classic status-bar drawer is mutually exclusive with it, so opening this one
// closes that one and the bar stays the last row either way.
func (m *Model) openSubagentPanel() tea.Cmd {
	m.statusPanel.close()
	m.subagents.panelOpen = true
	return nil
}

// closeSubagentPanel hides the sub-agent status drawer and any preview attached
// to it, returning the inspector's Release command when one was open. The live
// rows keep receiving progress while closed, so reopening shows current state.
func (m *Model) closeSubagentPanel() tea.Cmd {
	m.subagents.panelOpen = false
	m.subagents.clearSelection()
	if m.inspector.mode == inspectorNone {
		return nil
	}
	return m.closeInspector(retireObserved)
}

// openSubagentPreview enters preview mode on id and starts its first fetch.
// Opening the target that is already the preview target is a mode no-op: it
// never re-issues a Rev=0 request and never discards an in-flight page.
func (m *Model) openSubagentPreview(id string) tea.Cmd {
	for i, candidate := range m.subagents.order {
		if candidate != id {
			continue
		}
		m.statusPanel.close()
		m.subagents.panelOpen = true
		m.ensureSubagentWatchID()
		m.subagents.selecting = true
		m.subagents.selected = i
		if m.inspector.mode != inspectorNone && m.inspector.targetID == id {
			// Same target: preview/fullscreen switches keep the request and the
			// pending accumulator (spec §8.2 rule 2, N-8).
			m.inspector.mode = inspectorPreview
			clearLineWindow(m.inspector.window)
			return nil
		}
		m.inspector.mode = inspectorPreview
		cmd := m.switchInspectorTarget(id)
		return cmd
	}
	return nil
}

// enterInspectorFullscreen promotes the open preview to the fullscreen viewer.
// The transition keeps the target, the in-flight request and any pending page
// accumulator; it only re-derives the viewport and gives the keyboard away.
func (m *Model) enterInspectorFullscreen() tea.Cmd {
	if m.inspector.targetID == "" || m.inspector.mode == inspectorNone {
		return nil
	}
	// The fullscreen viewer is a full-screen mask: it must not share the screen
	// with a fullscreen composer, and it starts with no mouse selection and no
	// selected transcript card (spec §8.8/§8.9).
	if m.input.Fullscreen() {
		m.input.SetFullscreen(false, 0)
	}
	m.sel = selection{}
	m.selectedCardID = ""
	m.subagents.panelOpen = true
	m.inspector.mode = inspectorFullscreen
	// The viewport window is heap-allocated here so a later value-receiver
	// render can update the scroll offset through the pointer.
	clearLineWindow(m.inspectorWindow())
	m.inspector.follow = true
	if m.inspector.terminalCause == causeTooLarge && !m.inspector.tooLargeRetried {
		// One explicit, bounded fullscreen re-sync after a preview-phase frame
		// limit error. Keep the metadata fallback until a real view commits.
		ins := &m.inspector
		ins.tooLargeRetried = true
		ins.terminalErr = ""
		ins.terminalCause = causeNone
		ins.errMsg = ""
		ins.finalPending = false
		ins.frozen = false
		ins.ended = false
		ins.incomplete = ""
		if v := m.targetView(); v != nil {
			discardPending(v)
		}
		m.relayout()
		return m.issueFreshSync(transcriptTooLargeRetryPageBytes)
	}
	m.relayout()
	// Opening fullscreen on a target whose fetch already completed still needs a
	// nudge when nothing is in flight and nothing is scheduled.
	if m.inspector.current == nil && m.inspector.nextTry.IsZero() && !m.inspector.frozen &&
		m.inspector.terminalErr == "" {
		return m.inspectorCheckTick()
	}
	return nil
}

// switchInspectorTarget is the single target-switch entry (row click, preview
// ↑/↓, fullscreen Tab/Shift+Tab, jobId migration). It advances targetGen, cancels
// the old request, discards the old target's pending accumulator and issues the
// new target's first fetch immediately. The watch identity is preserved so the
// pin moves atomically instead of consuming a new slot (spec §8.2 rule 2).
func (m *Model) switchInspectorTarget(id string) tea.Cmd {
	ins := &m.inspector
	if ins.current != nil {
		ins.current.cancel()
		ins.current = nil
	}
	if old := ins.views[ins.targetID]; old != nil && ins.targetID != id {
		discardPending(old)
	}
	ins.targetGen++
	ins.targetID = id
	ins.starting = time.Now()
	ins.errMsg = ""
	ins.retry = 0
	ins.nextTry = time.Time{}
	ins.finalAt = time.Time{}
	ins.ended = false
	ins.finalPending = false
	ins.frozen = false
	ins.incomplete = ""
	ins.terminalErr = ""
	ins.terminalCause = causeNone
	ins.tooLargeRetried = false
	ins.fallbackBlocks = nil
	ins.fallbackOmitted = 0
	ins.fallbackMeta = fallbackRowMeta{}
	ins.pinned = false
	clearLineWindow(ins.window)
	ins.follow = true
	// A target that failed with the startup-grace message before is retried:
	// the grace window restarts for the new target.
	m.ensureInspectorView(id)
	return m.issuePoll(time.Now())
}

// cycleInspectorTarget moves the fullscreen viewer to the next/previous live
// target. With no other live target it is a no-op and a frozen target stays put.
func (m *Model) cycleInspectorTarget(delta int) tea.Cmd {
	order := m.subagents.order
	if len(order) == 0 {
		return nil
	}
	cur := -1
	for i, id := range order {
		if id == m.inspector.targetID {
			cur = i
			break
		}
	}
	if cur < 0 {
		// The current target is no longer live (frozen on a retired child): stay
		// on it rather than jumping to an arbitrary row.
		if m.inspector.frozen || m.inspector.ended {
			return nil
		}
		cur = 0
		if delta < 0 {
			cur = len(order)
		}
	}
	next := (cur + delta + len(order)) % len(order)
	if next == cur && len(order) == 1 {
		if order[next] == m.inspector.targetID {
			return nil
		}
	}
	if order[next] == m.inspector.targetID {
		return nil
	}
	m.subagents.selecting = true
	m.subagents.selected = next
	cmd := m.switchInspectorTarget(order[next])
	m.inspector.mode = inspectorFullscreen
	clearLineWindow(m.inspectorWindow())
	m.inspector.follow = true
	if m.inspector.current == nil {
		cmd = m.inspectorCheckTick()
	}
	return cmd
}

// closeInspector is the sole ordinary Release construction point. It cancels the
// in-flight request, discards any pending accumulator, closes the target views'
// stores (deleting their temp files) and returns the Release command for the
// caller to hand to bubbletea. Other cached views keep only their metadata
// index so the spool directory is empty after close and a reopen re-syncs from
// Rev=0 (spec §8.2 rule 8, §8.3 release points, R5/N5-8). watchID and pinSeq
// deliberately survive so a later target cannot be suppressed as a late request.
func (m *Model) closeInspector(_ retireReason) tea.Cmd {
	if m.inspector.mode == inspectorNone && m.inspector.targetID == "" {
		return nil
	}
	if m.inspector.current != nil {
		m.inspector.current.cancel()
		m.inspector.current = nil
	}
	m.inspector.pinSeq++
	rel := m.releaseSubAgentPin(m.currentSessionID(), m.inspector.targetID, m.inspector.watchID, m.inspector.pinSeq)
	// Every discard path runs through discardPending and then closes the views'
	// stores, so the spool directory is empty again even while other rows are live
	// (spec §8.3, R5/N5-8).
	targetID := m.inspector.targetID
	m.dropInspectorView(targetID)
	m.releaseOtherInspectorViews(targetID)
	clearLineWindow(m.inspector.window)
	m.inspector.follow = false
	m.inspector.mode = inspectorNone
	m.inspector.targetID = ""
	m.inspector.starting = time.Time{}
	m.inspector.finalAt = time.Time{}
	m.inspector.nextTry = time.Time{}
	m.inspector.finalPending = false
	m.inspector.frozen = false
	m.inspector.ended = false
	m.inspector.incomplete = ""
	m.inspector.errMsg = ""
	m.inspector.terminalErr = ""
	m.inspector.terminalCause = causeNone
	m.inspector.tooLargeRetried = false
	m.inspector.fallbackBlocks = nil
	m.inspector.fallbackOmitted = 0
	m.inspector.fallbackMeta = fallbackRowMeta{}
	m.inspector.pinned = false
	m.inspector.retry = 0
	m.subagents.clearSelection()
	return rel
}

// resetSubagentInspector clears every inspector state. It never sends Release:
// swapToSession constructs the one Release before calling it, and the host
// close / ErrClosed path has nowhere to deliver one (spec §8.2 rule 8).
func (m *Model) resetSubagentInspector() {
	if m.inspector.current != nil {
		m.inspector.current.cancel()
	}
	for id, v := range m.inspector.views {
		releaseInspectorView(v)
		delete(m.inspector.views, id)
	}
	// Generation counters are monotonic for the process lifetime: a reset must
	// never rewind them to a value an in-flight response from before the reset
	// already carries. Session switches additionally bump sessionGen, so a
	// response addressed to the previous session can never match again.
	sessionGen, targetGen := m.inspector.sessionGen, m.inspector.targetGen
	m.inspector = subagentInspector{}
	m.inspector.sessionGen = sessionGen
	m.inspector.targetGen = targetGen
	m.subagents.clearSelection()
}

// ---------------------------------------------------------------------------
// Request scheduling and query construction (spec §8.2 rule 5, §8.3)
// ---------------------------------------------------------------------------

// inspectorFinalTimeout is the per-request context bound of a final fetch or
// final page: min(transcriptFinalTimeout, max(0, time.Until(finalAt))). There is
// deliberately no lower floor (spec §7.6, R3-m3).
func (m Model) inspectorFinalTimeout() time.Duration {
	left := time.Until(m.inspector.finalAt)
	if left > transcriptFinalTimeout {
		left = transcriptFinalTimeout
	}
	if left < 0 {
		left = 0
	}
	return left
}

// startTranscriptRequest issues one request and records it as the single
// in-flight request. The closure captures values only.
func (m *Model) startTranscriptRequest(kind transcriptRequestKind, cursor string, q agentcore.SubAgentTranscriptQuery, timeout time.Duration) tea.Cmd {
	ins0 := &m.inspector
	if ins0.unsupported {
		// Once the host answered that transcript queries are unsupported, the
		// terminal state is sticky for the rest of the session: reopening the
		// preview or switching targets shows it without probing the host again
		// (spec §7.6). Only a session switch resets it.
		if ins0.terminalErr == "" {
			ins0.terminalErr = "远端不支持子 agent 转录查询"
		}
		// The sticky terminal replaces any startup-grace placeholder the target
		// switch just installed: there is nothing to keep polling for and no
		// grace to expire into a different terminal message.
		ins0.starting = time.Time{}
		ins0.retry = 0
		ins0.nextTry = time.Time{}
		return nil
	}
	h := m.h
	if h == nil {
		// A host-less model (the pure-rendering constructor) cannot serve a
		// transcript: settle instead of spinning the frame clock forever.
		m.inspector.unsupported = true
		m.settleTerminal("远端不支持子 agent 转录查询", "")
		return nil
	}
	ins := &m.inspector
	ins.pinSeq++
	q.Pin = true
	q.WatchID = ins.watchID
	q.PinSeq = ins.pinSeq
	q.Cursor = cursor
	req := transcriptRequest{
		id:         subagentReqSeq.Add(1),
		sessionID:  m.currentSessionID(),
		sessionGen: ins.sessionGen,
		targetGen:  ins.targetGen,
		targetID:   ins.targetID,
		kind:       kind,
		cursor:     cursor,
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	req.cancel = cancel
	stored := req
	ins.current = &stored
	tl, hasCapability := h.(agenthost.SubAgentTranscriptHost)
	return func() tea.Msg {
		defer cancel()
		if !hasCapability {
			// An old host or a fake without the optional capability answers as if
			// the remote rejected the method; no RPC is issued (spec §8.2).
			return subagentTranscriptMsg{req: req, err: agenthost.ErrTranscriptUnsupported}
		}
		snap, err := tl.SubAgentTranscript(ctx, req.sessionID, req.targetID, q)
		return subagentTranscriptMsg{req: req, snap: snap, err: err}
	}
}

// pollQuery builds the ordinary poll query for the current target (spec §8.3).
// A target whose view has never completed a sync asks from Rev=0.
func (m Model) pollQuery(v *subagentTranscriptView) agentcore.SubAgentTranscriptQuery {
	q := agentcore.SubAgentTranscriptQuery{PageBytes: 0}
	if v != nil && v.ready && v.instance != 0 {
		q.Rev = v.rev
		q.Instance = v.instance
		// Known carries only the last ≤16 bodyValid blocks with per-field lengths
		// read from viewBlockMeta, so no block body is ever read (spec §8.3, N-5).
		q.Known = v.knownVersions()
	}
	return q
}

// issuePoll schedules one ordinary poll for the current target.
func (m *Model) issuePoll(_ time.Time) tea.Cmd {
	return m.startTranscriptRequest(transcriptPoll, "", m.pollQuery(m.targetView()), transcriptRequestTimeout)
}

// issueFreshSync starts a full-sync request from Rev=0 with an explicit bounded
// page budget. It is used only by the one manual fullscreen retry after a
// TooLarge error; ordinary polls keep PageBytes=0 and the host's defaults.
func (m *Model) issueFreshSync(pageBytes int) tea.Cmd {
	q := agentcore.SubAgentTranscriptQuery{PageBytes: pageBytes}
	return m.startTranscriptRequest(transcriptPoll, "", q, transcriptRequestTimeout)
}

// issuePage schedules the next page of the pending accumulator. The page
// budget is fixed on the server-side snapshot, so only the cursor matters.
func (m *Model) issuePage(v *subagentTranscriptView) tea.Cmd {
	if v == nil || v.pending == nil {
		return nil
	}
	timeout := transcriptRequestTimeout
	if v.pending.fromFinal {
		timeout = m.inspectorFinalTimeout()
		if timeout <= 0 {
			m.freezeIncomplete("超时")
			return nil
		}
	}
	q := agentcore.SubAgentTranscriptQuery{PageBytes: 0}
	return m.startTranscriptRequest(transcriptPage, v.pending.expectedCur, q, timeout)
}

// issueFinal schedules the final snapshot pull for an ended fullscreen target.
func (m *Model) issueFinal(_ time.Time) tea.Cmd {
	timeout := m.inspectorFinalTimeout()
	if timeout <= 0 {
		// finalAt already passed: freeze as incomplete rather than issuing a
		// zero-timeout request (spec §7.6).
		m.freezeIncomplete("超时")
		return nil
	}
	return m.startTranscriptRequest(transcriptFinal, "", m.pollQuery(m.targetView()), timeout)
}

// ---------------------------------------------------------------------------
// Response application and merge (spec §8.3, §6.5)
// ---------------------------------------------------------------------------

// metaEqual reports whether two snapshot headers are the same metadata. The
// continuation identity check compares every field a page must repeat.
func metaEqual(a, b transcriptMeta) bool {
	return a.desc == b.desc && a.activity == b.activity && a.tokens == b.tokens &&
		a.startedAt.Equal(b.startedAt) && a.done == b.done
}

// anyMore reports whether a page still carries a continuation flag. A final
// page must have none: a leftover flag is a protocol violation (spec §6.5).
func anyMore(blocks []agentcore.SubAgentTranscriptBlock) bool {
	for i := range blocks {
		b := blocks[i]
		if b.More || b.TextMore || b.ArgsMore || b.ResultMore || b.DiffMore {
			return true
		}
	}
	return false
}

// bumpResync is the single resync entry (spec §6.5). It clears the view, drops
// the pending accumulator and its temp files, and either counts the violation
// toward the sticky desync terminal or (for a cursor expiry) does not. The next
// query is exactly Rev=0/Instance=0/Known=nil/Cursor="".
func (m *Model) bumpResync(v *subagentTranscriptView, reason string, count bool) mergeOutcome {
	if v == nil {
		return mergeOK
	}
	// reason is diagnostic: the sticky terminal text is always the shared desync
	// message, so the caller's cause never changes what is displayed.
	_ = reason
	discardPending(v)
	if v.store != nil {
		v.store.Close()
		v.store = nil
	}
	v.clearIndices()
	v.indexing = nil
	v.sources = nil
	v.counted = nil
	v.idxWidth = 0
	v.bySeq = nil
	v.order = nil
	v.rows = rowIndex{}
	v.instance = 0
	v.rev = 0
	v.ready = false
	v.pending = nil
	if m.inspector.targetID == v.id {
		clearLineWindow(m.inspector.window)
	}
	// An immediate full sync: no backoff after a resync (spec §8.3).
	m.inspector.nextTry = time.Time{}
	if !count {
		return mergeResync
	}
	v.resyncs++
	if v.resyncs >= inspectorDesyncLimit {
		return mergeTerminal
	}
	return mergeResync
}

// completeFinal settles a successfully pulled final snapshot: polling stops and
// the viewer keeps its frozen frame.
func (m *Model) completeFinal() {
	ins := &m.inspector
	ins.frozen = true
	ins.finalPending = false
	ins.ended = true
	ins.starting = time.Time{}
	ins.incomplete = ""
	ins.errMsg = ""
	ins.retry = 0
}

// freezeIncomplete settles an ended target whose final snapshot did not arrive:
// whatever is committed stays on screen and the header/footer say why the frame
// may be missing content.
func (m *Model) freezeIncomplete(reason string) {
	ins := &m.inspector
	if ins.current != nil {
		ins.current.cancel()
		ins.current = nil
	}
	if v := m.targetView(); v != nil {
		discardPending(v)
	}
	ins.frozen = true
	ins.finalPending = false
	ins.ended = true
	ins.starting = time.Time{}
	ins.incomplete = reason
	ins.retry = 0
}

// settleTerminal enters the sticky terminal error state (spec §8.3). A final
// pull in flight is frozen with the error as its incomplete reason.
func (m *Model) settleTerminal(msg, reason string) {
	m.settleTerminalCause(msg, reason, causeOther)
}

// settleTerminalCause is the typed form. Every terminal error releases pending
// page accumulators (freeing their temp files), cancels the current request,
// preserves any already committed view, and records the typed cause for the
// one-shot TooLarge fullscreen retry policy.
func (m *Model) settleTerminalCause(msg, reason string, cause inspectorTerminalCause) {
	ins := &m.inspector
	if cause == causeTooLarge {
		m.captureInspectorFallback()
	}
	ins.terminalErr = msg
	ins.terminalCause = cause
	ins.starting = time.Time{}
	ins.retry = 0
	ins.errMsg = ""
	if ins.current != nil {
		ins.current.cancel()
		ins.current = nil
	}
	if v := m.targetView(); v != nil {
		discardPending(v)
	}
	if ins.finalPending {
		ins.frozen = true
		ins.finalPending = false
		ins.ended = true
		if reason == "" {
			reason = msg
		}
		ins.incomplete = reason
	}
}

// applyTranscriptResponse folds one successful snapshot into the target view.
// A response whose kind/cursor/pending identity does not match is dropped
// without touching any state (spec §8.3).
func (m *Model) applyTranscriptResponse(v *subagentTranscriptView, req transcriptRequest, snap agentcore.SubAgentTranscriptSnapshot) (mergeOutcome, tea.Cmd) {
	if v == nil {
		return mergeOK, nil
	}
	// 0. Target identity: a response for another target is never installed; it is
	// a protocol violation and resyncs the view (spec §6.5, R3-m1).
	if snap.ID != req.targetID {
		return m.bumpResync(v, "response target mismatch", true), nil
	}
	if v.pending != nil {
		return m.applyPendingResponse(v, req, snap), nil
	}
	if snap.Unchanged {
		return m.applyUnchanged(v, req, snap), nil
	}
	if snap.HasMore {
		return m.applyFirstPage(v, req, snap), nil
	}
	return m.applySinglePage(v, req, snap), nil
}

// noteResponseSuccess clears the retry ladder after any successful response,
// including Unchanged (spec §8.3 step 3).
func (m *Model) noteResponseSuccess(snap agentcore.SubAgentTranscriptSnapshot) {
	ins := &m.inspector
	ins.starting = time.Time{}
	ins.retry = 0
	ins.errMsg = ""
	ins.pinned = snap.Pinned
}

// applyPendingResponse handles a response while a multi-page full sync is in
// flight (spec §8.3 step 1).
func (m *Model) applyPendingResponse(v *subagentTranscriptView, req transcriptRequest, snap agentcore.SubAgentTranscriptSnapshot) mergeOutcome {
	p := v.pending
	// Unchanged never accompanies HasMore: it is dropped before any other rule so
	// the pending accumulator and its expected cursor stay exactly as they were.
	if snap.Unchanged {
		m.noteResponseSuccess(snap)
		return mergeOK
	}
	if req.kind != transcriptPage || req.cursor != p.expectedCur {
		// A late or mismatched page is dropped, never merged.
		return mergeOK
	}
	if snap.ID != p.targetID || snap.Instance != p.instance || snap.Rev != p.rev ||
		snap.Done != p.done || !metaEqual(metaFromSnapshot(snap), p.meta) {
		return m.bumpResync(v, "continuation identity mismatch", true)
	}
	if _, out := mergeBlocks(p.store, snap.Blocks); out != mergeOK {
		return m.bumpResync(v, "merge failed", true)
	}
	m.noteResponseSuccess(snap)
	if snap.HasMore {
		if snap.NextCursor == "" || snap.NextCursor == p.expectedCur {
			return m.bumpResync(v, "bad next cursor", true)
		}
		p.expectedCur = snap.NextCursor
		p.pages++
		// The scheduler sends the next page immediately, without backoff.
		m.inspector.nextTry = time.Time{}
		return mergeOK
	}
	if snap.NextCursor != "" || anyMore(snap.Blocks) {
		return m.bumpResync(v, "incomplete final page", true)
	}
	fromFinal := p.fromFinal
	done := p.done
	// Commit once, on the last page: the view adopts the pending store without
	// copying, and the old committed store is closed.
	v.commit(p)
	m.clearInspectorFallback()
	v.resyncs = 0
	syncViewOrder(v)
	m.touchInspectorView(v.id)
	m.enforceViewsDisk()
	if fromFinal || (m.inspector.finalPending && done) {
		m.completeFinal()
	} else if done && m.inspector.mode == inspectorFullscreen && !m.inspector.frozen {
		// Done can only come from markDone, the same terminal the retire event
		// reports: freeze here instead of firing a second final fetch.
		m.inspector.ended = true
		m.inspector.finalPending = false
		m.inspector.frozen = true
	}
	return mergeOK
}

// applyUnchanged handles an Unchanged response on a settled view (spec §8.3
// step 2 first bullet). It reads no block body at all.
func (m *Model) applyUnchanged(v *subagentTranscriptView, req transcriptRequest, snap agentcore.SubAgentTranscriptSnapshot) mergeOutcome {
	if !v.ready || v.instance != snap.Instance || snap.Rev != v.rev {
		return m.bumpResync(v, "unexpected unchanged", true)
	}
	meta := metaFromSnapshot(snap)
	if !metaEqual(meta, v.meta) {
		v.meta = meta
	}
	m.noteResponseSuccess(snap)
	if req.kind == transcriptFinal || m.inspector.finalPending {
		if snap.Instance == v.instance && snap.Rev == v.rev && snap.Done {
			// A final answer that is byte-identical to what is already committed
			// still completes the freeze, with no retry and no incomplete note.
			m.completeFinal()
			return mergeOK
		}
		// Theory says a final response is Done; an Unchanged/Done=false answer
		// keeps waiting inside the finalAt window instead of freezing.
		m.backoffRetry()
		return mergeOK
	}
	if snap.Done && m.inspector.mode == inspectorFullscreen && !m.inspector.frozen {
		m.inspector.ended = true
		m.inspector.finalPending = false
		m.inspector.frozen = true
	}
	return mergeOK
}

// applyFirstPage starts a multi-page full sync. No partial snapshot is ever
// committed: the first page only creates the pending accumulator (spec §8.3).
func (m *Model) applyFirstPage(v *subagentTranscriptView, req transcriptRequest, snap agentcore.SubAgentTranscriptSnapshot) mergeOutcome {
	if !snap.Resync || snap.NextCursor == "" {
		return m.bumpResync(v, "bad page", true)
	}
	discardPending(v)
	store := newViewStore(m.inspector.spoolDir, m.inspector.memoryBudget, m.inspector.spoolQuota)
	v.pending = &viewPending{
		fromFinal:   req.kind == transcriptFinal,
		targetID:    snap.ID,
		instance:    snap.Instance,
		rev:         snap.Rev,
		meta:        metaFromSnapshot(snap),
		done:        snap.Done,
		store:       store,
		expectedCur: snap.NextCursor,
		pages:       1,
	}
	if _, out := mergeBlocks(store, snap.Blocks); out != mergeOK {
		discardPending(v)
		return m.bumpResync(v, "merge failed", true)
	}
	m.noteResponseSuccess(snap)
	// The scheduler issues the next page immediately; Done+HasMore never freezes
	// early (spec §8.2 rule 3, Kimi N-2). The committed view — its metadata
	// included — stays untouched until the last page commits, so the drawer keeps
	// painting the previous snapshot (or the loading placeholder).
	m.inspector.nextTry = time.Time{}
	return mergeOK
}

// applySinglePage handles a complete single-page response: a full rebuild when
// the server resynced, otherwise a delta merged into the committed store.
func (m *Model) applySinglePage(v *subagentTranscriptView, req transcriptRequest, snap agentcore.SubAgentTranscriptSnapshot) mergeOutcome {
	if snap.Resync || !v.ready || v.instance != snap.Instance {
		store := newViewStore(m.inspector.spoolDir, m.inspector.memoryBudget, m.inspector.spoolQuota)
		if _, out := mergeBlocks(store, snap.Blocks); out != mergeOK {
			store.Close()
			return m.bumpResync(v, "merge failed", true)
		}
		if anyMore(snap.Blocks) {
			store.Close()
			return m.bumpResync(v, "incomplete final page", true)
		}
		v.commitSingle(snap, store)
		v.resyncs = 0
		syncViewOrder(v)
		m.touchInspectorView(v.id)
		m.enforceViewsDisk()
	} else {
		if v.store == nil {
			return m.bumpResync(v, "delta merge failed", true)
		}
		touched, out := mergeBlocks(v.store, snap.Blocks)
		if out != mergeOK {
			return m.bumpResync(v, "delta merge failed", true)
		}
		meta := metaFromSnapshot(snap)
		v.meta = meta
		v.rev = snap.Rev
		v.ready = true
		v.resyncs = 0
		syncViewOrder(v)
		m.invalidateBlocks(v, touched)
	}
	m.clearInspectorFallback()
	m.noteResponseSuccess(snap)
	if snap.Done {
		if req.kind == transcriptFinal || m.inspector.finalPending {
			m.completeFinal()
		} else if m.inspector.mode == inspectorFullscreen && !m.inspector.frozen {
			m.inspector.ended = true
			m.inspector.finalPending = false
			m.inspector.frozen = true
		}
	}
	return mergeOK
}

// invalidateBlocks drops the cached render and cached row count of the blocks a
// merge touched, so only those blocks re-render (spec §8.3 step 4).
func (m *Model) invalidateBlocks(v *subagentTranscriptView, seqs []int) {
	if v == nil || len(seqs) == 0 {
		return
	}
	for _, seq := range seqs {
		delete(v.cache, seq)
		delete(v.sources, seq)
		delete(v.counted, seq)
		if i, ok := v.bySeq[seq]; ok && i < v.rows.len() {
			v.rows.setBlockRows(i, 0)
		}
	}
}

// backoffRetry advances the 0.5s → 1s → 2s retry ladder.
func (m *Model) backoffRetry() {
	ins := &m.inspector
	ladder := [3]time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}
	level := ins.retry
	if level > len(ladder)-1 {
		level = len(ladder) - 1
	}
	ins.nextTry = time.Now().Add(ladder[level])
	if ins.retry < len(ladder)-1 {
		ins.retry++
	}
}

// ---------------------------------------------------------------------------
// Error matrix (spec §7.6, §8.3)
// ---------------------------------------------------------------------------

// errorCodeInvalidParams is the JSON-RPC invalid-params code. The TUI does not
// import the wire package (the import gate forbids it), so the code is read from
// the WireError text, which always ends in "(-32602)".
const errorCodeInvalidParams = "(-32602)"

// isInvalidParamsErr reports whether err is a JSON-RPC invalid-params failure.
func isInvalidParamsErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), errorCodeInvalidParams)
}

// handleTranscriptErr routes one failed request through the error matrix.
func (m *Model) handleTranscriptErr(req transcriptRequest, err error) tea.Cmd {
	ins := &m.inspector
	now := time.Now()
	switch {
	case errors.Is(err, context.Canceled):
		// The response was addressed to a request this process cancelled; the
		// identity check already dropped stale ones, so nothing is retried here.
		return nil

	case errors.Is(err, agenthost.ErrNoSuchSubAgent):
		if _, live := m.subagents.byID[ins.targetID]; live {
			// The row exists but the child has not registered yet: keep the
			// "starting" placeholder and retry inside the startup grace.
			if ins.starting.IsZero() {
				ins.starting = now
			}
			if now.Before(ins.starting.Add(startupGrace)) {
				ins.errMsg = ""
				m.backoffRetry()
				return nil
			}
			m.settleTerminal(subagentNotRegisteredMsg, subagentNotRegisteredMsg)
			return nil
		}
		// The target is gone for good.
		if ins.mode == inspectorPreview {
			return m.closeInspector(retireObserved)
		}
		ins.starting = time.Time{}
		m.freezeIncomplete("子 agent 已不可用")
		return nil

	case errors.Is(err, agentcore.ErrTranscriptCursorExpired):
		// The paging snapshot expired or was evicted: drop the accumulator and
		// restart from a full sync. This is recoverable and never counts toward
		// the desync threshold (spec §6.5, N-10).
		v := m.targetView()
		ins.starting = time.Time{}
		ins.errMsg = ""
		if out := m.bumpResync(v, "cursor expired", false); out == mergeTerminal {
			m.settleTerminal(inspectorDesyncMsg, "")
		}
		return nil

	case errors.Is(err, agenthost.ErrTranscriptUnsupported):
		ins.unsupported = true
		m.settleTerminal("远端不支持子 agent 转录查询", "")
		return nil

	case errors.Is(err, agenthost.ErrTranscriptForbidden):
		m.settleTerminal("无权限查看该子 agent 转录（需要会话历史读取权限）", "")
		return nil

	case errors.Is(err, agentcore.ErrTranscriptTooLarge):
		// Keep whatever content already arrived, release pending pages, and stop
		// polling. The typed cause permits one manual fullscreen re-sync; preview
		// keeps showing its metadata overview.
		m.settleTerminalCause("转录片段超过协议帧上限", "", causeTooLarge)
		return nil

	case errors.Is(err, agenthost.ErrClosed):
		// The host is gone: no Release can be delivered, and the session's pins
		// expire with their TTL (spec §8.2 rule 8).
		m.resetSubagentInspector()
		return nil

	case isInvalidParamsErr(err):
		m.settleTerminal("转录请求无效："+err.Error(), "")
		return nil

	default:
		// Retryable. A final pull that runs out of its finalAt window freezes as
		// incomplete instead of retrying forever.
		if ins.finalPending && !now.Before(ins.finalAt) {
			m.freezeIncomplete("超时")
			return nil
		}
		ins.starting = time.Time{}
		ins.errMsg = "获取失败：" + err.Error() + "（重试中）"
		m.backoffRetry()
		return nil
	}
}

// ---------------------------------------------------------------------------
// Frame-clock cadence (spec §8.2 rules 5/6)
// ---------------------------------------------------------------------------

// inspectorNeedsClock reports whether the shared frame clock must keep running
// for the inspector: an open target that is not finished, an in-flight request,
// a pending page accumulator, a live final pull or a running startup grace.
func (m Model) inspectorNeedsClock() bool {
	ins := m.inspector
	if ins.terminalErr != "" {
		return false
	}
	if ins.current != nil || ins.finalPending {
		return true
	}
	if v := m.targetView(); v != nil && v.pending != nil {
		return true
	}
	if !ins.starting.IsZero() && time.Now().Before(ins.starting.Add(startupGrace)) {
		return true
	}
	return ins.mode != inspectorNone && ins.terminalErr == "" && !(ins.frozen && !ins.finalPending)
}

// inspectorCheckTick is called from every spinner tick. It applies the strict
// decision order of spec §8.2 rule 5 and issues at most one request, and it is
// also where the fullscreen viewer's asynchronous row indexing is dispatched
// (the renderer itself is a value receiver and cannot start a command).
func (m *Model) inspectorCheckTick() tea.Cmd {
	cmd := m.inspectorSchedule()
	var indexCmd tea.Cmd
	if m.inspector.mode == inspectorFullscreen {
		if v := m.targetView(); v != nil && v.store != nil {
			indexCmd = m.buildViewIndex(v, m.contentWidth(), true)
		}
	}
	return tea.Batch(cmd, indexCmd)
}

// inspectorSchedule is the request half of inspectorCheckTick.
func (m *Model) inspectorSchedule() tea.Cmd {
	ins := &m.inspector
	now := time.Now()
	if ins.mode == inspectorNone || ins.targetID == "" {
		return nil
	}
	// 1. Cleanup: an expired startup grace becomes a terminal error, and an
	// expired final deadline freezes the frame as incomplete.
	if !ins.starting.IsZero() && !now.Before(ins.starting.Add(startupGrace)) {
		ins.starting = time.Time{}
		m.settleTerminal(subagentNotRegisteredMsg, subagentNotRegisteredMsg)
	}
	if ins.finalPending && !now.Before(ins.finalAt) {
		m.freezeIncomplete("超时")
		return nil
	}
	// 2. A terminal state or a frozen frame schedules nothing.
	if ins.terminalErr != "" || ins.unsupported {
		return nil
	}
	if ins.frozen && !ins.finalPending {
		return nil
	}
	// 3. One in-flight request at a time.
	if ins.current != nil {
		return nil
	}
	// 4. Backoff.
	if now.Before(ins.nextTry) {
		return nil
	}
	// 5. A pending accumulator only ever schedules its own next page.
	if v := m.targetView(); v != nil && v.pending != nil {
		return m.issuePage(v)
	}
	// 6. An ended fullscreen target pulls its final snapshot.
	if ins.finalPending {
		return m.issueFinal(now)
	}
	// 7. Ordinary poll.
	return m.issuePoll(now)
}

// ---------------------------------------------------------------------------
// Retirement, final preemption and jobId migration (spec §8.4, §11.4)
// ---------------------------------------------------------------------------

// onSubagentRetired is the single row-removal entry. A sweep of an id that has
// never produced live evidence only removes the provisional row: it neither
// tombstones the id nor closes/freezes an inspector that may still be waiting
// for late registration. The returned command is the preview's Release or the
// fullscreen final fetch; callers must hand it back to bubbletea.
func (m *Model) onSubagentRetired(id string, reason retireReason) tea.Cmd {
	_, existed := m.subagents.byID[id]
	_, tombstoned := m.subagents.retired[id]
	if !existed && tombstoned {
		return nil
	}
	everLive := m.everLive[id]
	if reason == retireSweep && !everLive {
		m.subagents.detachRow(id, false)
		if m.inspector.mode != inspectorNone && m.inspector.targetID == id {
			m.subagents.panelOpen = true
			m.inspector.errMsg = ""
			m.inspector.retry = 0
			m.inspector.starting = time.Now()
		}
		return nil
	}
	if m.inspector.mode != inspectorNone && m.inspector.targetID == id {
		m.captureInspectorFallback()
	}
	m.subagents.detachRow(id, true)
	delete(m.everLive, id)
	if m.inspector.mode == inspectorNone || m.inspector.targetID != id {
		// A retired target that is not on screen keeps no cached store.
		m.dropInspectorView(id)
		return nil
	}
	if m.inspector.mode == inspectorPreview {
		return m.closeInspector(retireObserved)
	}
	// Fullscreen: an already frozen frame is a terminal picture, so a duplicate
	// retire is an idempotent no-op.
	if m.inspector.frozen {
		return nil
	}
	ins := &m.inspector
	ins.ended = true
	ins.finalPending = true
	ins.finalAt = time.Now().Add(startupGrace)
	v := m.targetView()
	if v != nil && v.pending != nil {
		if v.pending.fromFinal {
			// A final pull already paging is never interrupted.
			return nil
		}
		// A half-synced ordinary snapshot is dropped; the committed view stays.
		discardPending(v)
	}
	if ins.current != nil {
		if ins.current.kind == transcriptFinal {
			return nil
		}
		ins.current.cancel()
		ins.current = nil
	}
	ins.nextTry = time.Time{}
	return m.issueFinal(time.Now())
}

// migrateInspectorTarget follows an asynchronous launch from its call id to the
// job id the child registers under (spec §8.4 M-7). The cached content follows
// the row, the version is reset so the next pull is a full sync, and the first
// fetch goes out immediately with the same watch identity.
func (m *Model) migrateInspectorTarget(oldID, newID string) tea.Cmd {
	ins := &m.inspector
	if newID == "" || ins.targetID != oldID {
		return nil
	}
	if ins.current != nil {
		ins.current.cancel()
		ins.current = nil
	}
	if old := ins.views[oldID]; old != nil {
		discardPending(old)
		if _, exists := ins.views[newID]; !exists {
			if ins.views == nil {
				ins.views = make(map[string]*subagentTranscriptView)
			}
			delete(ins.views, oldID)
			old.id = newID
			ins.views[newID] = old
			for i, v := range ins.viewOrder {
				if v == oldID {
					ins.viewOrder[i] = newID
					break
				}
			}
		} else {
			m.dropInspectorView(oldID)
		}
	}
	if v := m.ensureInspectorView(newID); v != nil {
		// The job registers its own digest instance; whatever was committed under
		// the launching id can stay on screen but must be re-synced from Rev=0.
		v.instance = 0
		v.pending = nil
	}
	ins.targetID = newID
	ins.targetGen++
	ins.ended = false
	ins.finalPending = false
	ins.frozen = false
	ins.incomplete = ""
	ins.terminalErr = ""
	ins.terminalCause = causeNone
	ins.tooLargeRetried = false
	ins.fallbackBlocks = nil
	ins.fallbackOmitted = 0
	ins.fallbackMeta = fallbackRowMeta{}
	ins.starting = time.Time{}
	ins.nextTry = time.Time{}
	ins.errMsg = ""
	ins.retry = 0
	clearLineWindow(ins.window)
	return m.issuePoll(time.Now())
}

// ---------------------------------------------------------------------------
// Message handlers (spec §8.2 response handling)
// ---------------------------------------------------------------------------

// handleSubagentTranscriptMsg validates the request identity and drives the
// state machine. A response naming a request that is no longer current is
// dropped without touching any state (spec §8.2, nil-safe).
func (m *Model) handleSubagentTranscriptMsg(msg subagentTranscriptMsg) tea.Cmd {
	ins := &m.inspector
	cur := ins.current
	if cur == nil ||
		msg.req.id != cur.id ||
		msg.req.kind != cur.kind ||
		msg.req.cursor != cur.cursor ||
		msg.req.sessionGen != ins.sessionGen ||
		msg.req.targetGen != ins.targetGen ||
		msg.req.targetID != ins.targetID {
		return nil
	}
	ins.current = nil
	if msg.err != nil {
		m.relayout()
		return m.handleTranscriptErr(msg.req, msg.err)
	}
	// A successful transcript response is live evidence for the row lifecycle:
	// it proves the child registered under this id, even when no progress frame
	// was observed before it settled (spec §8.4). A later never-live sweep must
	// therefore take the ordinary retirement path.
	if msg.req.targetID != "" {
		if m.everLive == nil {
			m.everLive = make(map[string]bool)
		}
		m.everLive[msg.req.targetID] = true
	}
	v := m.ensureInspectorView(msg.req.targetID)
	out, cmd := m.applyTranscriptResponse(v, msg.req, msg.snap)
	switch out {
	case mergeTerminal:
		m.settleTerminal(inspectorDesyncMsg, "")
	case mergeResync:
		m.inspector.nextTry = time.Time{}
	}
	m.relayout()
	if cmd != nil {
		return cmd
	}
	// A paged full sync continues immediately with the same cursor instead of
	// waiting for the next frame tick.
	if v != nil && v.pending != nil && ins.mode != inspectorNone &&
		ins.terminalErr == "" && ins.current == nil {
		return m.issuePage(v)
	}
	return nil
}

// indexBatchCmd builds the async row-count command for one batch. The closure
// only holds value copies of the blocks (their body strings alias immutable
// store bytes) plus the width and the theme snapshot; it never touches a
// viewStore or the Model.
func indexBatchCmd(theme Theme, req transcriptRequest, token int, targetID string, sessionGen, targetGen uint64, width int, childDone bool, blocks []indexBlockData) tea.Cmd {
	return func() tea.Msg {
		msg := subagentIndexMsg{
			req:        req,
			targetID:   targetID,
			sessionGen: sessionGen,
			targetGen:  targetGen,
			seq:        token,
			width:      width,
			seqs:       make([]int, 0, len(blocks)),
			blockRevs:  make([]uint64, 0, len(blocks)),
			chunkRows:  make([]int, 0, len(blocks)),
			done:       true,
		}
		for _, b := range blocks {
			src := inspectorBlockSource(theme, b.blk, width, childDone)
			rows := rowSourceTotalRows(src)
			msg.seqs = append(msg.seqs, b.seq)
			msg.blockRevs = append(msg.blockRevs, b.rev)
			msg.chunkRows = append(msg.chunkRows, rows)
			msg.totalRows += rows
		}
		return msg
	}
}

// handleSubagentIndexMsg installs the counts of one batch. Every block is
// checked against the target/session/width identity, its in-flight marker and
// its own rev; a stale block is dropped and re-dispatched by the next render
// (spec §8.8, K7-3).
func (m *Model) handleSubagentIndexMsg(msg subagentIndexMsg) tea.Cmd {
	ins := &m.inspector
	v := m.targetView()
	if v == nil {
		return nil
	}
	stale := msg.sessionGen != ins.sessionGen || msg.targetGen != ins.targetGen ||
		msg.targetID != ins.targetID || msg.width != m.contentWidth()
	if stale {
		for _, seq := range msg.seqs {
			delete(v.indexing, seq)
		}
		return nil
	}
	if v.store != nil && v.store.probe != nil {
		v.store.probe.indexAliasBytes = 0
	}
	changed := false
	for i, seq := range msg.seqs {
		if i >= len(msg.chunkRows) || i >= len(msg.blockRevs) {
			break
		}
		if !v.indexing[seq] {
			continue
		}
		delete(v.indexing, seq)
		if v.store == nil {
			continue
		}
		meta, ok := v.store.Meta(seq)
		if !ok || meta.rev != msg.blockRevs[i] {
			// The block changed while the batch was in flight: leave it uncounted
			// so the next render dispatches it again.
			continue
		}
		if idx, ok := v.bySeq[seq]; ok {
			v.rows.setBlockRows(idx, msg.chunkRows[i])
		}
		if v.counted == nil {
			v.counted = make(map[int]bool)
		}
		v.counted[seq] = true
		changed = true
	}
	if changed {
		m.relayout()
	}
	return nil
}

// ---------------------------------------------------------------------------
// Block row sources and the view-level row index (spec §8.8)
// ---------------------------------------------------------------------------

// emptyRowSource stands in for a block whose row count is not indexed yet. It
// contributes no rows, which is what the "… / …" footer reports.
type emptyRowSource struct{}

func (emptyRowSource) TotalRows() int                     { return 0 }
func (emptyRowSource) Rows(Theme, int, int, int) []string { return nil }
func (emptyRowSource) RowText(Theme, int, int) string     { return "" }

// indexBlockData is one block handed to an async row-count batch.
type indexBlockData struct {
	seq int
	rev uint64
	blk agentcore.SubAgentTranscriptBlock
}

// inspectorBlockSource maps one transcript block onto its bounded row source
// (spec §8.8). The preview drawer and the fullscreen viewer share it, so both
// paint identical rows.
func inspectorBlockSource(theme Theme, blk agentcore.SubAgentTranscriptBlock, width int, childDone bool) blockRowSource {
	width = effectiveWrapWidth(width)
	var main blockRowSource
	switch blk.Kind {
	case agentcore.SubAgentBlockUser:
		main = newUserTurnRowSource(theme, blk.Text, width)
	case agentcore.SubAgentBlockText:
		if blk.Done {
			main = newMarkdownRowSource(theme, blk.Text, width)
		} else {
			main = newStyledTextRowSource(theme, blk.Text, width, constantStyler(theme, rowStyleAssistant))
		}
	case agentcore.SubAgentBlockThinking:
		main = inspectorThinkingSource(theme, blk, width)
	case agentcore.SubAgentBlockToolCall:
		main = inspectorToolCallSource(theme, blk, width, childDone)
	case agentcore.SubAgentBlockToolResult:
		main = inspectorToolResultSource(theme, blk, width)
	case agentcore.SubAgentBlockCompaction:
		main = inspectorCompactionSource(theme, blk, width)
	case agentcore.SubAgentBlockImage:
		main = newRowsCacheSource([]string{theme.System.Render(fmt.Sprintf("[image %s · %d bytes]", blk.ImageMime, blk.ImageBytes))})
	default:
		main = inspectorUnknownBlockSource(theme, blk, width)
	}
	var sections []cardSection
	if blk.Omitted {
		reason := blk.OmittedReason
		if reason == "" {
			reason = viewOmittedReason
		}
		sections = append(sections, cardSection{
			name: "omitted", kind: cardSectionHeader,
			rows: newRowsCacheSource([]string{theme.System.Render(TruncateToWidth("[内容未保留："+reason+"]", width))}),
		})
	}
	if blk.LiveCapped {
		sections = append(sections, cardSection{
			name: "live-capped", kind: cardSectionHeader,
			rows: newRowsCacheSource([]string{theme.System.Render(TruncateToWidth("实时预览已截断（落定后显示完整内容）", width))}),
		})
	}
	if len(sections) == 0 {
		return main
	}
	sections = append(sections, cardSection{name: "body", kind: cardSectionBody, rows: main})
	return newSectionsRowSource(sections)
}

// clampANSIWidth truncates an already-styled row at a display-column boundary
// without cutting through an SGR/escape sequence. It intentionally does not pad
// short rows, keeping source rows identical to the main renderer's text stage.
func clampANSIWidth(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if ansi.StringWidth(s) <= width {
		return s
	}
	return ansi.Truncate(s, width, "")
}

// widthClampedRowSource caps every rendered row to an ANSI-aware column width.
// It is used by the fullscreen thinking source at pathological narrow widths
// where a single wide glyph cannot fit the wrap width; the content is honestly
// truncated instead of overflowing the viewer.
type widthClampedRowSource struct {
	inner blockRowSource
	width int
}

func (r *widthClampedRowSource) TotalRows() int { return r.inner.TotalRows() }
func (r *widthClampedRowSource) tooBig() bool   { return rowSourceTooBig(r.inner) }
func (r *widthClampedRowSource) setRowSourceProbe(p *rowSourceProbe) {
	if s, ok := r.inner.(interface{ setRowSourceProbe(*rowSourceProbe) }); ok {
		s.setRowSourceProbe(p)
	}
}
func (r *widthClampedRowSource) Rows(theme Theme, width, start, end int) []string {
	rows := r.inner.Rows(theme, width, start, end)
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = clampANSIWidth(row, r.width)
	}
	return out
}
func (r *widthClampedRowSource) RowText(theme Theme, width, row int) string {
	rows := r.Rows(theme, width, row, row+1)
	if len(rows) == 0 {
		return ""
	}
	return rows[0]
}

// inspectorThinkingSource renders a fullscreen thinking block with the same
// header, dim system style, gutter and wrap semantics as the main transcript's
// renderThinking, but without the main transcript's preview/expanded line cap.
// The control-character sanitizer runs before trimming trailing newlines, and a
// block is forced onto the bounded segmented source when either its byte size
// or its wrapped row count exceeds the class-1 bounds.
func inspectorThinkingSource(theme Theme, blk agentcore.SubAgentTranscriptBlock, width int) blockRowSource {
	width = effectiveWrapWidth(width)
	gutterWidth := width - 1
	if gutterWidth > 2 {
		gutterWidth = 2
	}
	if gutterWidth < 0 {
		gutterWidth = 0
	}
	gutter := strings.Repeat(" ", gutterWidth)
	inner := width - gutterWidth
	if inner < 1 {
		inner = 1
	}
	text := strings.TrimRight(sanitizeTerminal(blk.Text), "\n")
	style := prefixedStyler(theme, rowStyleSystem, gutter)
	var body blockRowSource
	if len(text) > renderChunkBytes || wrappedRowCount(text, inner) > maxCachedBlockRows {
		body = newChunkedTextRows(text, inner, style)
	} else {
		body = &rowsCacheSource{rows: wrapStyledRows(text, inner, style)}
	}
	body = &widthClampedRowSource{inner: body, width: width}
	return newSectionsRowSource([]cardSection{
		{name: "thinking-header", kind: cardSectionHeader, rows: newRowsCacheSource([]string{clampANSIWidth(theme.System.Render("✻ thinking"), width)})},
		{name: "thinking-body", kind: cardSectionBody, rows: body},
	})
}

// inspectorToolCallSource builds the unbounded tool card of one transcript
// tool_call block (spec §8.8). A Markdown-bodied card (task/compaction) is only
// constructed once its result is settled: before that its arguments and result
// stream as plain wrapped text (O-2).
func inspectorToolCallSource(theme Theme, blk agentcore.SubAgentTranscriptBlock, width int, childDone bool) blockRowSource {
	state := cardRunning
	switch {
	case blk.ResultDone && blk.Failed:
		state = cardWarn
	case blk.ResultDone:
		state = cardSuccess
	case blk.Interrupted:
		state = cardInterrupted
	case childDone:
		// Defensive: markDone sets Interrupted on every unfinished tool call, so an
		// ended child with an unfinished call must never paint as still running
		// (spec §8.8). The flag only matters for a malformed transcript.
		state = cardInterrupted
	}
	markdownFamily := blk.ToolName == "task" || blk.ToolName == compactionCardName
	if markdownFamily && !blk.ResultDone {
		return inspectorPlainToolSource(theme, blk, width, state)
	}
	card := &toolCard{
		id:        blk.ToolCallID,
		name:      blk.ToolName,
		state:     state,
		expanded:  true,
		unbounded: true,
	}
	input, raw := agenthost.DecodeToolArgs(blk.Args)
	card.input, card.rawArgs = input, raw
	if card.markdownBody() {
		card.completeText(state, blk.Result, blk.Diff)
	} else {
		card.complete(state, parseToolResult(blk.Result), blk.Diff)
	}
	inner := width - 2
	if inner < 1 {
		inner = 1
	}
	return newBorderedRowSource(theme, newCardRowSource(theme, card, inner), width)
}

// inspectorPlainToolSource renders a still-running Markdown-bodied tool call as
// plain streaming arguments and result, without constructing an empty card.
func inspectorPlainToolSource(theme Theme, blk agentcore.SubAgentTranscriptBlock, width int, state cardState) blockRowSource {
	head := blk.ToolName
	if head == "" {
		head = "tool"
	}
	header := theme.ToolHeader.Render("▸ " + head)
	body := strings.TrimRight(blk.Args, "\n")
	if blk.Result != "" {
		if body != "" {
			body += "\n"
		}
		body += blk.Result
	}
	sections := []cardSection{
		{name: "header", kind: cardSectionHeader, rows: newRowsCacheSource([]string{header})},
	}
	if body != "" {
		style := rowStyleBody
		if state == cardWarn {
			style = rowStyleWarn
		}
		sections = append(sections, cardSection{
			name: "body", kind: cardSectionBody,
			rows: newPrefixedTextRowSource(theme, body, width-2, style, "  "),
		})
	}
	return newSectionsRowSource(sections)
}

// inspectorToolResultSource renders a standalone tool_result block: an orphan
// result with no call beside it is still shown in full.
func inspectorToolResultSource(theme Theme, blk agentcore.SubAgentTranscriptBlock, width int) blockRowSource {
	state := cardSuccess
	if blk.Failed {
		state = cardWarn
	}
	card := &toolCard{
		id:        blk.ToolCallID,
		name:      blk.ToolName,
		state:     state,
		expanded:  true,
		unbounded: true,
	}
	card.complete(state, parseToolResult(blk.Result), blk.Diff)
	inner := width - 2
	if inner < 1 {
		inner = 1
	}
	return newBorderedRowSource(theme, newCardRowSource(theme, card, inner), width)
}

// inspectorCompactionSource renders a compaction checkpoint block in full.
func inspectorCompactionSource(theme Theme, blk agentcore.SubAgentTranscriptBlock, width int) blockRowSource {
	state := cardSuccess
	if blk.Failed {
		state = cardWarn
	}
	card := &toolCard{
		name:      compactionCardName,
		context:   true,
		state:     state,
		body:      blk.Text,
		expanded:  true,
		unbounded: true,
	}
	return newCardRowSource(theme, card, width)
}

// inspectorUnknownBlockSource keeps an unknown kind visible: a dim header names
// it and every available field is shown (spec §8.8: a block is never dropped).
func inspectorUnknownBlockSource(theme Theme, blk agentcore.SubAgentTranscriptBlock, width int) blockRowSource {
	kind := blk.Kind
	if kind == "" {
		kind = "unknown"
	}
	sections := []cardSection{{
		name: "header", kind: cardSectionHeader,
		rows: newRowsCacheSource([]string{theme.System.Render(TruncateToWidth("["+kind+"]", width))}),
	}}
	body := strings.Join([]string{blk.Text, blk.Args, blk.Result, blk.Diff}, "\n")
	if strings.TrimSpace(body) != "" {
		sections = append(sections, cardSection{
			name: "body", kind: cardSectionBody,
			rows: newStyledTextRowSource(theme, body, width, constantStyler(theme, rowStyleBody)),
		})
	}
	return newSectionsRowSource(sections)
}

// borderedRowSource wraps an inner row source in the rounded card frame the
// transcript uses, one row above and one below, with a one-column border on
// each side. Only the intersecting rows are rendered.
type borderedRowSource struct {
	inner blockRowSource
	width int
	theme Theme
}

// newBorderedRowSource frames inner at width (inner rows are wrapped to width-2).
func newBorderedRowSource(theme Theme, inner blockRowSource, width int) blockRowSource {
	if width < 4 {
		width = 4
	}
	return &borderedRowSource{inner: inner, width: width, theme: theme}
}

func (b *borderedRowSource) TotalRows() int { return b.inner.TotalRows() + 2 }

func (b *borderedRowSource) tooBig() bool { return rowSourceTooBig(b.inner) }

func (b *borderedRowSource) setRowSourceProbe(p *rowSourceProbe) { setRowSourceProbe(b.inner, p) }

// Rows renders the border rows and the inner rows the range covers.
func (b *borderedRowSource) Rows(theme Theme, width, start, end int) []string {
	total := b.TotalRows()
	if start < 0 {
		start = 0
	}
	if end > total {
		end = total
	}
	if end <= start {
		return nil
	}
	inner := b.width - 2
	if inner < 1 {
		inner = 1
	}
	edge := func(left, right string) string {
		return left + strings.Repeat("─", max(0, inner)) + right
	}
	pad := func(row string) string { return "│" + fitLine(row, inner) + "│" }
	out := make([]string, 0, end-start)
	var innerRows []string
	lo, hi := 0, 0
	if end > 1 {
		lo = start - 1
		if lo < 0 {
			lo = 0
		}
		hi = end - 1
		if hi > b.inner.TotalRows() {
			hi = b.inner.TotalRows()
		}
		if hi > lo {
			innerRows = b.inner.Rows(theme, inner, lo, hi)
		}
	}
	for row := start; row < end; row++ {
		switch {
		case row == 0:
			out = append(out, b.theme.System.Render(edge("╭", "╮")))
		case row == total-1:
			out = append(out, b.theme.System.Render(edge("╰", "╯")))
		default:
			i := row - 1 - lo
			if i >= 0 && i < len(innerRows) {
				out = append(out, b.theme.System.Render("│")+pad(innerRows[i])+b.theme.System.Render("│"))
			} else {
				out = append(out, pad(""))
			}
		}
	}
	return out
}

// RowText returns one row.
func (b *borderedRowSource) RowText(theme Theme, width, row int) string {
	rows := b.Rows(theme, width, row, row+1)
	if len(rows) == 0 {
		return ""
	}
	return rows[0]
}

// viewBlockSource returns the cached row source of one committed block. The
// cache key is the block's own revision plus the render inputs, so an unchanged
// block is never re-rendered (spec §8.3 step 4).
func (m Model) viewBlockSource(v *subagentTranscriptView, seq, width int, childDone bool) blockRowSource {
	if v == nil || v.store == nil {
		return emptyRowSource{}
	}
	meta, ok := v.store.Meta(seq)
	if !ok {
		return emptyRowSource{}
	}
	// Both the render cache and the row-source cache are keyed by the block seq,
	// the only identity that survives an insert or a delta re-order.
	key := seq
	want := cachedBlockRender{
		rev:        int(meta.rev),
		width:      width,
		done:       meta.flags.Done,
		more:       meta.flags.More,
		omitted:    meta.omitted,
		liveCapped: meta.flags.LiveCapped,
		childDone:  childDone,
	}
	if cached, ok := v.cache[key]; ok && cached.rev == want.rev && cached.width == want.width &&
		cached.done == want.done && cached.more == want.more && cached.omitted == want.omitted &&
		cached.liveCapped == want.liveCapped && cached.childDone == want.childDone {
		if src, ok := v.sources[seq]; ok && src != nil {
			return src
		}
		if len(cached.rows) > 0 {
			return newRowsCacheSource(cached.rows)
		}
	}
	blk, ok := v.store.Get(seq)
	if !ok {
		return emptyRowSource{}
	}
	src := inspectorBlockSource(m.theme, blk, width, childDone)
	want.tooBig = rowSourceTooBig(src)
	if v.sources == nil {
		v.sources = make(map[int]blockRowSource)
	}
	v.sources[seq] = src
	if v.cache == nil {
		v.cache = make(map[int]cachedBlockRender)
	}
	// Only a class-1 source keeps its rows in the shared render cache; a
	// segmented source already holds its own bounded index (spec §8.8).
	if !want.tooBig {
		if rs, ok := src.(*rowsCacheSource); ok {
			want.rows = rs.rows
		}
	}
	delete(v.cache, key)
	rowCacheStore(v.cache, key, want, key)
	return src
}

// buildViewIndex prepares the global row coordinate of the current target and
// dispatches async row-count batches for the blocks too large to count inline.
// It returns the pending commands (nil from render, which cannot dispatch).
func (m *Model) buildViewIndex(v *subagentTranscriptView, width int, dispatch bool) tea.Cmd {
	return m.buildViewIndexFor(v, width, dispatch)
}

// buildViewIndexFor is buildViewIndex with an explicit view (used while a
// response is being applied).
func (m *Model) buildViewIndexFor(v *subagentTranscriptView, width int, dispatch bool) tea.Cmd {
	if v == nil || v.store == nil {
		return nil
	}
	if v.idxWidth != width || v.rows.len() != len(v.order) {
		resetViewIndex(v)
		v.idxWidth = width
		v.rows.setGap(1)
		v.rows.reset(len(v.order))
	}
	if v.counted == nil {
		v.counted = make(map[int]bool)
	}
	if v.sources == nil {
		v.sources = make(map[int]blockRowSource)
	}
	if v.indexing == nil {
		v.indexing = make(map[int]bool)
	}
	childDone := v.meta.done
	var batch []indexBlockData
	batchBytes := 0
	var cmds []tea.Cmd
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if dispatch {
			m.inspector.indexSeq++
			token := m.inspector.indexSeq
			req := transcriptRequest{
				id:         uint64(token),
				sessionID:  m.currentSessionID(),
				sessionGen: m.inspector.sessionGen,
				targetGen:  m.inspector.targetGen,
				targetID:   m.inspector.targetID,
			}
			cmds = append(cmds, indexBatchCmd(m.theme, req, token, m.inspector.targetID,
				m.inspector.sessionGen, m.inspector.targetGen, width, childDone, batch))
			if v.store != nil && v.store.probe != nil {
				v.store.probe.indexAliasBytes += batchBytes
			}
		}
		batch = nil
		batchBytes = 0
	}
	for i, seq := range v.order {
		if v.counted[seq] {
			continue
		}
		meta, ok := v.store.Meta(seq)
		if !ok {
			continue
		}
		if v.indexing[seq] {
			continue
		}
		if meta.byteLen <= renderChunkBytes {
			src := m.viewBlockSource(v, seq, width, childDone)
			v.counted[seq] = true
			v.rows.setBlockRows(i, rowSourceTotalRows(src))
			continue
		}
		// A large block: its row count is computed off the Update goroutine in a
		// batch bounded by block count and body bytes (a single block above the
		// byte budget becomes a batch of its own). Rendering cannot dispatch, so
		// it leaves the block uncounted until the frame clock's tick does — and
		// it never reads the body just to discover that.
		if !dispatch {
			continue
		}
		blk, ok := v.store.Get(seq)
		if !ok {
			continue
		}
		limit := indexBatchBytes
		if meta.byteLen > limit {
			limit = meta.byteLen
		}
		if len(batch) > 0 && (len(batch) >= indexBatchBlocks || batchBytes+meta.byteLen > limit) {
			flush()
		}
		v.indexing[seq] = true
		batch = append(batch, indexBlockData{seq: seq, rev: meta.rev, blk: blk})
		batchBytes += meta.byteLen
		if meta.byteLen >= indexBatchBytes || len(batch) >= indexBatchBlocks {
			flush()
		}
	}
	flush()
	return tea.Batch(cmds...)
}

// blockRowSources returns the per-block row sources aligned with v.order, with a
// zero-row placeholder for a block whose index is still being built.
func (m Model) blockRowSources(v *subagentTranscriptView, width int) []blockRowSource {
	if v == nil || len(v.order) == 0 {
		return nil
	}
	childDone := v.meta.done
	out := make([]blockRowSource, len(v.order))
	for i, seq := range v.order {
		if src, ok := v.sources[seq]; ok && src != nil && v.counted[seq] {
			out[i] = src
			continue
		}
		if !v.counted[seq] {
			out[i] = emptyRowSource{}
			continue
		}
		out[i] = m.viewBlockSource(v, seq, width, childDone)
	}
	return out
}

// ---------------------------------------------------------------------------
// Header, hint, footer and the two renderers (spec §8.7/§8.8)
// ---------------------------------------------------------------------------

// inspectorTargetIndex reports the 1-based position and total of the inspected
// target in the live status order, defaulting to 1/1 once the row is gone.
func (m Model) inspectorTargetIndex() (idx, total int) {
	order := m.subagents.order
	total = len(order)
	if total == 0 {
		return 1, 1
	}
	for i, id := range order {
		if id == m.inspector.targetID {
			return i + 1, total
		}
	}
	return 1, total
}

// inspectorHeaderStatus is the bracketed state word of the header.
func (m Model) inspectorHeaderStatus() string {
	ins := m.inspector
	if ins.terminalErr != "" {
		return ins.terminalErr
	}
	if ins.frozen || ins.ended {
		if ins.incomplete != "" {
			return "已结束（最终内容可能不完整：" + ins.incomplete + "）"
		}
		return "已结束"
	}
	v := m.targetView()
	if v == nil || !v.ready {
		return "加载中…"
	}
	if v.meta.done {
		return "已结束"
	}
	return "运行中"
}

// inspectorHeaderLine assembles the one-line header shared by the preview and
// the fullscreen viewer: `子 agent i/total · desc · activity · elapsed · tokens ·
// [state]`. Over-wide headers drop trailing fields rather than wrap.
func (m Model) inspectorHeaderLine(width int) string {
	ins := m.inspector
	idx, total := m.inspectorTargetIndex()
	desc := ""
	activity := ""
	tokens := 0
	var start time.Time
	if row := m.subagents.byID[ins.targetID]; row != nil {
		desc, activity, tokens, start = row.description(), row.activity, row.tokens, row.start
	} else if ins.fallbackMeta.desc != "" || ins.fallbackMeta.activity != "" || ins.fallbackMeta.tokens > 0 || !ins.fallbackMeta.startedAt.IsZero() {
		desc, activity, tokens, start = ins.fallbackMeta.desc, ins.fallbackMeta.activity, ins.fallbackMeta.tokens, ins.fallbackMeta.startedAt
	}
	if v := m.targetView(); v != nil {
		if desc == "" {
			desc = v.meta.desc
		}
		if activity == "" {
			activity = v.meta.activity
		}
		if tokens == 0 {
			tokens = v.meta.tokens
		}
		if start.IsZero() {
			start = v.meta.startedAt
		}
	}
	elapsed := ""
	if !start.IsZero() {
		elapsed = formatSubagentElapsed(time.Since(start))
	}
	tok := ""
	if tokens > 0 {
		tok = "↓" + humanizeInt(tokens)
	}
	status := m.inspectorHeaderStatus()
	if !ins.pinned {
		if v := m.targetView(); v != nil && v.ready {
			status += " · 未固定最终内容"
		}
	}
	base := fmt.Sprintf("子 agent %d/%d", idx, total)
	for _, drop := range []int{0, 1, 2, 3, 4} {
		parts := []string{base}
		if drop < 4 && desc != "" {
			parts = append(parts, desc)
		}
		if drop < 3 && activity != "" {
			parts = append(parts, activity)
		}
		if drop < 2 && elapsed != "" {
			parts = append(parts, elapsed)
		}
		if drop < 1 && tok != "" {
			parts = append(parts, tok)
		}
		parts = append(parts, status)
		line := strings.Join(parts, " · ")
		if ui.Width(line) <= width {
			return line
		}
	}
	return TruncateToWidth(base+" · "+status, width)
}

// inspectorHintLine is the preview drawer's hint row, carrying the error or
// retry text when there is one and the "more blocks" note otherwise.
func (m Model) inspectorHintLine(width int, remaining int) string {
	ins := m.inspector
	text := ""
	switch {
	case ins.errMsg != "":
		text = ins.errMsg
	case ins.terminalErr != "" && ins.terminalErr != m.inspectorHeaderStatus():
		text = ins.terminalErr
	case remaining > 0:
		text = fmt.Sprintf("… 还有 %d 块 · Enter 全屏 · ↑/↓ 切换 · Esc 关闭", remaining)
	default:
		text = "Enter 全屏 · ↑/↓ 切换 · Esc 关闭"
	}
	return TruncateToWidth(text, width)
}

// captureInspectorFallback copies the bounded metadata chain of the current
// target row. It is called at a TooLarge terminal or before retire removes the
// row; a live row is preferred at render time, so this snapshot is what keeps
// the fullscreen fallback useful after detach.
func (m *Model) captureInspectorFallback() {
	if m == nil {
		return
	}
	row := m.subagents.byID[m.inspector.targetID]
	if row == nil {
		return
	}
	ins := &m.inspector
	if len(row.blocks) == 0 && len(ins.fallbackBlocks) > 0 {
		// Keep an earlier non-empty snapshot when a late event has no blocks.
		return
	}
	blocks, omitted := clipOverviewBlocks(row.blocks)
	ins.fallbackBlocks = append([]agentcore.SubAgentBlock(nil), blocks...)
	ins.fallbackOmitted = omitted
	ins.fallbackMeta = fallbackRowMeta{
		desc: row.description(), activity: row.activity, tokens: row.tokens, startedAt: row.start,
	}
}

// clearInspectorFallback drops the metadata fallback and resets the one-shot
// TooLarge retry state. It is called only when a usable view actually commits
// (single page or final pending page) or when the target/session is reset.
func (m *Model) clearInspectorFallback() {
	ins := &m.inspector
	ins.fallbackBlocks = nil
	ins.fallbackOmitted = 0
	ins.fallbackMeta = fallbackRowMeta{}
	ins.terminalCause = causeNone
	ins.tooLargeRetried = false
}

// clipOverviewBlocks bounds a metadata chain to the latest
// maxMetadataFallbackRows blocks and reports how many earlier blocks were
// omitted.
func clipOverviewBlocks(blocks []agentcore.SubAgentBlock) ([]agentcore.SubAgentBlock, int) {
	if len(blocks) <= maxMetadataFallbackRows {
		return blocks, 0
	}
	start := len(blocks) - maxMetadataFallbackRows
	return blocks[start:], start
}

// overviewBlocks returns the live row's metadata when present, otherwise the
// bounded fallback snapshot captured before retire.
func (m Model) overviewBlocks() ([]agentcore.SubAgentBlock, int) {
	if row := m.subagents.byID[m.inspector.targetID]; row != nil {
		return clipOverviewBlocks(row.blocks)
	}
	return m.inspector.fallbackBlocks, m.inspector.fallbackOmitted
}

// inspectorFallbackActive reports whether the fullscreen body must render the
// metadata fallback because no committed transcript view exists.
func (m Model) inspectorFallbackActive() bool {
	ins := m.inspector
	if ins.mode != inspectorFullscreen {
		return false
	}
	if v := m.targetView(); v != nil && v.store != nil && len(v.order) > 0 {
		return false
	}
	blocks, _ := m.overviewBlocks()
	return len(blocks) > 0 || ins.terminalCause == causeTooLarge || ins.tooLargeRetried
}

// inspectorFallbackRows builds the bounded metadata rows used by the
// fullscreen fallback. The caller puts these rows through the same lineWindow
// as the normal viewer so footer ranges and scrolling stay consistent.
func (m Model) inspectorFallbackRows(width int) []string {
	blocks, omitted := m.overviewBlocks()
	rows := make([]string, 0, len(blocks)+2)
	if omitted > 0 {
		rows = append(rows, m.theme.System.Render(TruncateToWidth(fmt.Sprintf("… 还有 %d 块", omitted), width)))
	}
	for _, block := range blocks {
		rows = append(rows, m.theme.System.Render(TruncateToWidth(formatSubAgentBlock(block), width)))
	}
	if len(rows) == 0 {
		rows = append(rows, m.theme.System.Render(TruncateToWidth("(no message blocks yet)", width)))
	}
	return rows
}

// renderSubagentPreview paints the preview drawer. It emits exactly
// layout.previewRows() rows: header, previewContentRows body rows and a hint.
// The body is the metadata tail window; full transcript rows are only painted
// by the fullscreen viewer.
func (m Model) renderSubagentPreview(width int, layout bottomChromeLayout) string {
	if !layout.previewShown {
		return ""
	}
	if width <= 0 {
		width = 80
	}
	rows := make([]string, 0, layout.previewRows())
	rows = append(rows, TruncateToWidth(m.inspectorHeaderLine(width), width))
	body, remaining := m.inspectorPreviewBody(width, layout.previewContentRows)
	rows = append(rows, body...)
	for len(rows) < 1+layout.previewContentRows {
		rows = append(rows, "")
	}
	rows = append(rows, m.inspectorHintLine(width, remaining))
	return joinRows(rows)
}

// inspectorPreviewBody renders at most maxRows metadata overview rows and
// reports how many earlier blocks were omitted by the tail window.
func (m Model) inspectorPreviewBody(width, maxRows int) ([]string, int) {
	blocks, omitted := m.overviewBlocks()
	if maxRows <= 0 {
		return nil, len(blocks) + omitted
	}
	if len(blocks) == 0 {
		return []string{m.theme.System.Render(TruncateToWidth("(no message blocks yet)", width))}, omitted
	}
	start := 0
	if len(blocks) > maxRows {
		start = len(blocks) - maxRows
	}
	remaining := omitted + start
	shown := blocks[start:]
	out := make([]string, 0, len(shown))
	for _, block := range shown {
		out = append(out, m.theme.System.Render(TruncateToWidth(formatSubAgentBlock(block), width)))
	}
	return out, remaining
}

// inspectorRemainingBlocks is the metadata block count used when no body slot
// is available.
func (m Model) inspectorRemainingBlocks() int {
	blocks, omitted := m.overviewBlocks()
	return len(blocks) + omitted
}

// fullscreenInspectorLayout splits the fullscreen viewer's rows (spec §8.8):
// height>=4 header/body/footer, 3 header+1+footer, 2 header+1, 1 header only.
type fullscreenInspectorLayout struct {
	header int
	body   int
	footer int
}

// fullscreenInspectorLayout computes the row split for one terminal height.
func fullscreenInspectorLayoutFor(height int) fullscreenInspectorLayout {
	switch {
	case height <= 0:
		return fullscreenInspectorLayout{}
	case height == 1:
		return fullscreenInspectorLayout{header: 1}
	case height == 2:
		return fullscreenInspectorLayout{header: 1, body: 1}
	case height == 3:
		return fullscreenInspectorLayout{header: 1, body: 1, footer: 1}
	default:
		return fullscreenInspectorLayout{header: 1, body: height - 2, footer: 1}
	}
}

// renderFullscreenInspector paints the fullscreen viewer mask: exactly height
// rows, the transcript/spinner/composer gone (spec §8.8/§8.9).
func (m Model) renderFullscreenInspector(width, height int) string {
	if height <= 0 {
		return ""
	}
	if width <= 0 {
		width = 80
	}
	lay := fullscreenInspectorLayoutFor(height)
	rows := make([]string, 0, height)
	if lay.header > 0 {
		rows = append(rows, TruncateToWidth(m.inspectorHeaderLine(width), width))
	}
	if lay.body > 0 {
		rows = append(rows, m.inspectorViewportRows(width, lay.body)...)
	}
	if lay.footer > 0 {
		rows = append(rows, TruncateToWidth(m.inspectorFooterLine(width, lay.body), width))
	}
	for len(rows) < height {
		rows = append(rows, "")
	}
	if len(rows) > height {
		rows = rows[:height]
	}
	return joinRows(rows)
}

// inspectorViewportRows syncs the bounded line window and returns exactly
// viewport rows of the current target's transcript.
func (m Model) inspectorViewportRows(width, viewport int) []string {
	if viewport < 1 {
		viewport = 1
	}
	if m.inspectorFallbackActive() {
		rows := m.inspectorFallbackRows(width)
		w := m.inspector.window
		if w == nil {
			w = &lineWindow{follow: true}
		}
		w.setTotal(len(rows), viewport)
		w.follow = m.inspector.follow
		if w.follow {
			w.offset = w.maxLineOffset(viewport)
		}
		start, end := w.windowRange(viewport)
		if end > len(rows) {
			end = len(rows)
		}
		visible := []string(nil)
		if start < end {
			visible = rows[start:end]
		}
		w.setWindowRows(visible, start)
		return w.visibleRows(viewport)
	}
	v := m.targetView()
	if v == nil || v.store == nil {
		return make([]string, viewport)
	}
	m.buildViewIndex(v, width, false)
	w := m.inspector.window
	if w == nil {
		// Before the viewer was ever entered there is no persistent window; paint
		// from a local one so the frame is still complete.
		w = &lineWindow{follow: true}
	}
	total := v.rows.total()
	w.setTotal(total, viewport)
	// Follow mode is owned by the inspector: it is armed on entry, on a target
	// switch and on migration, while the window is cleared (and so loses its own
	// copy) at every one of those points. Mirroring it here is what keeps the
	// viewer opening on the tail with "跟随中" instead of the first row with
	// "已暂停 · End 恢复" (spec §8.8).
	w.follow = m.inspector.follow
	if w.follow {
		w.offset = w.maxLineOffset(viewport)
	}
	start, end := w.windowRange(viewport)
	sources := m.blockRowSources(v, width)
	rows := renderRowRange(sources, &v.rows, m.theme, width, start, end)
	w.setWindowRows(rows, start)
	return w.visibleRows(viewport)
}

// inspectorFooterLine is the fullscreen viewer's footer: the key legend, the
// follow state, the visible row range and any error / final-pull note.
//
// The state/range/note suffix carries information the viewer cannot show
// anywhere else, while the key legend is static help text. The line is
// therefore budgeted from the right: the suffix is kept first, and legend items
// are added only while they fit. That keeps a narrow terminal from clipping the
// row range or a final-pull/error note (spec §8.8, O2).
func (m Model) inspectorFooterLine(width, viewport int) string {
	ins := m.inspector
	followState := "跟随中"
	if w := ins.window; w != nil && !w.follow {
		followState = "已暂停 · End 恢复"
	}
	total := 0
	offset := 0
	pendingIndex := false
	fallback := m.inspectorFallbackActive()
	if fallback {
		total = len(m.inspectorFallbackRows(width))
	} else if v := m.targetView(); v != nil {
		total = v.rows.total()
		pendingIndex = len(v.indexing) > 0
		if !pendingIndex {
			// A large block whose async batch has not been dispatched yet (the
			// first paint after enter) is still pending: its count is unknown, not
			// zero, so the footer must not claim a total of 0 (O1).
			for _, seq := range v.order {
				if !v.counted[seq] {
					pendingIndex = true
					break
				}
			}
		}
	}
	if w := ins.window; w != nil {
		offset = w.offset
	}
	first := offset + 1
	last := offset + viewport
	if last > total {
		last = total
	}
	if total == 0 {
		first = 0
	} else if offset >= total {
		first = total
	}
	rangeText := fmt.Sprintf("%d–%d / %d", first, last, total)
	if pendingIndex {
		rangeText = fmt.Sprintf("%d–%d / …", first, last)
	}
	note := ""
	switch {
	case fallback:
		note = "元数据概览兜底（转录不可用）"
	case ins.finalPending:
		note = "最终拉取中…"
	case ins.errMsg != "":
		note = ins.errMsg
	case ins.terminalErr != "":
		note = ins.terminalErr
	case ins.incomplete != "":
		note = "已结束（最终内容可能不完整：" + ins.incomplete + "）"
	}
	if width <= 0 {
		width = 80
	}
	if note != "" && ui.Width(note) > width {
		return TruncateToWidth(note, width)
	}
	// Build the informational suffix from the most important end: the note is
	// always kept (truncated only when it alone cannot fit), then the row range,
	// then the follow state.
	var core []string
	if w := ui.Width(note); note != "" && w <= width {
		core = append(core, note)
	}
	withRange := rangeText
	if len(core) > 0 {
		withRange = rangeText + " · " + strings.Join(core, " · ")
	}
	if ui.Width(withRange) <= width {
		core = append([]string{rangeText}, core...)
	}
	withFollow := followState
	if len(core) > 0 {
		withFollow = followState + " · " + strings.Join(core, " · ")
	}
	if ui.Width(withFollow) <= width {
		core = append([]string{followState}, core...)
	}
	if len(core) == 0 {
		// Only possible when the note alone is wider than the whole footer.
		return TruncateToWidth(note, width)
	}
	tail := strings.Join(core, " · ")
	// The separator between the legend and the suffix is part of the budget, so
	// the suffix is never pushed past the edge by the last legend item.
	room := width - ui.Width(tail) - 3
	var kept []string
	add := func(part string) {
		sep := 0
		if len(kept) > 0 {
			sep = 3
		}
		if room >= ui.Width(part)+sep {
			kept = append(kept, part)
			room -= ui.Width(part) + sep
		}
	}
	// The exit key is the one legend item a lost viewer must never be without.
	add("Esc 退出")
	add("Tab/Shift+Tab 切换")
	add("↑/↓ PgUp/PgDn 滚动")
	add("End 跟随")
	if len(kept) == 0 {
		return tail
	}
	return strings.Join(kept, " · ") + " · " + tail
}

// joinRows joins painted rows with newlines.
func joinRows(rows []string) string {
	return strings.Join(rows, "\n")
}

// inspectorFullscreenVisible reports whether the fullscreen mask owns the screen
// and the keyboard: fullscreen mode with no blocking overlay on top.
func (m Model) inspectorFullscreenVisible() bool {
	return m.inspector.mode == inspectorFullscreen && !m.blockingOverlayActive()
}

// blockingOverlayActive is shared by render and key routing. Bottom chrome is
// never suspended with these layers: its reserved rows remain painted.
func (m Model) blockingOverlayActive() bool {
	return m.ask != nil || m.permission != nil || m.compacting.active ||
		m.modelPicker.active || m.skillArgForm.active || m.skillPicker.active ||
		m.mcpPicker.active || m.picker.active || m.menu.active || m.focusCall != ""
}

// reconcileComposerFullscreen makes every blocking layer visible and gives it
// the keyboard. Draft text is preserved; fullscreen is not auto-restored.
func (m *Model) reconcileComposerFullscreen() {
	if m.input.Fullscreen() && m.blockingOverlayActive() {
		m.input.SetFullscreen(false, 0)
		m.relayout()
	}
}

// ---------------------------------------------------------------------------
// Keys, scrolling and mouse (spec §8.7/§8.8/§8.9)
// ---------------------------------------------------------------------------

// inspectorViewportHeight is the fullscreen body row count at the current
// terminal height.
func (m Model) inspectorViewportHeight() int {
	return fullscreenInspectorLayoutFor(m.height).body
}

// inspectorScroll applies one scroll action to the fullscreen window.
func (m *Model) inspectorScroll(action string) {
	w := m.inspectorWindow()
	viewport := m.inspectorViewportHeight()
	if viewport < 1 {
		viewport = 1
	}
	m.syncInspectorWindowTotal(viewport)
	switch action {
	case "up":
		w.scrollGlobalRows(-1, viewport)
	case "down":
		w.scrollGlobalRows(1, viewport)
	case "pgup":
		w.pageLineUp(viewport)
	case "pgdown":
		w.pageLineDown(viewport)
	case "home":
		w.scrollLineHome(viewport)
	case "end":
		w.scrollLineEnd(viewport)
	case "wheelUp":
		w.wheelLineScroll(-1, viewport)
	case "wheelDown":
		w.wheelLineScroll(1, viewport)
	}
	m.inspector.follow = w.follow
	m.relayout()
}

// syncInspectorWindowTotal refreshes the window's total from the row index so a
// scroll key clamps against the real content length.
func (m *Model) syncInspectorWindowTotal(viewport int) {
	v := m.targetView()
	total := 0
	if v != nil {
		m.buildViewIndex(v, m.contentWidth(), true)
		total = v.rows.total()
	}
	m.inspectorWindow().setTotal(total, viewport)
}

// handleInspectorFullscreenKey consumes a key while the fullscreen viewer owns
// the keyboard. It returns handled=false for the global Ctrl+C / Ctrl+D pair,
// which keeps its existing interrupt/quit meaning.
func (m Model) handleInspectorFullscreenKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	if !m.inspectorFullscreenVisible() {
		return m, nil, false
	}
	switch msg.String() {
	case "ctrl+c", "ctrl+d":
		// Global semantics stay reachable from the viewer (spec §8.9).
		return m, nil, false
	case "esc":
		// A live target returns to the preview drawer; an ended or frozen target
		// exits the inspector entirely (spec §8.8).
		if m.inspector.ended || m.inspector.frozen {
			cmd := m.closeInspector(retireObserved)
			m.relayout()
			return m, tea.Batch(cmd, m.input.Focus()), true
		}
		m.inspector.mode = inspectorPreview
		m.clearInspectorWindow()
		m.inspector.follow = true
		m.relayout()
		return m, nil, true
	case "tab":
		cmd := m.cycleInspectorTarget(1)
		m.relayout()
		return m, cmd, true
	case "shift+tab":
		cmd := m.cycleInspectorTarget(-1)
		m.relayout()
		return m, cmd, true
	case "up":
		m.inspectorScroll("up")
		return m, nil, true
	case "down":
		m.inspectorScroll("down")
		return m, nil, true
	case "pgup":
		m.inspectorScroll("pgup")
		return m, nil, true
	case "pgdown":
		m.inspectorScroll("pgdown")
		return m, nil, true
	case "home":
		m.inspectorScroll("home")
		return m, nil, true
	case "end":
		m.inspectorScroll("end")
		return m, nil, true
	}
	// Everything else is swallowed: the viewer never leaks a printable key into
	// the composer, and Ctrl+O / Ctrl+E / Alt+arrows are ignored here.
	return m, nil, true
}

// handleInspectorPreviewKey handles the preview drawer's keys: ↑/↓ switch the
// target and Enter enters fullscreen when the composer is empty; Esc closes the
// preview even with a draft (spec §8.7/§8.9 row 9).
func (m Model) handleInspectorPreviewKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	if m.inspector.mode != inspectorPreview || m.blockingOverlayActive() || m.input.Fullscreen() {
		return m, nil, false
	}
	if msg.String() == "esc" {
		cmd := m.closeInspector(retireObserved)
		m.relayout()
		return m, tea.Batch(cmd, m.input.Focus()), true
	}
	// A preview the layout could not paint (too little height, or no status row
	// left) occupies no screen space, so it must not steal keys (spec §8.5).
	// Esc above still closes it; everything else belongs to the shell/editor.
	if !m.bottomChromeLayout().previewShown {
		return m, nil, false
	}
	if m.input.Value() != "" {
		// A draft owns Enter/↑/↓ (spec §8.7, M-9).
		return m, nil, false
	}
	switch msg.String() {
	case "up", "down":
		if msg.String() == "up" {
			m.subagents.selectUp()
		} else {
			m.subagents.selectDown()
		}
		if m.subagents.hasSelection() {
			cmd := m.openSubagentPreview(m.subagents.order[m.subagents.selected])
			m.relayout()
			return m, cmd, true
		}
		m.relayout()
		return m, nil, true
	case "enter":
		cmd := m.enterInspectorFullscreen()
		return m, cmd, true
	}
	return m, nil, false
}

// clearLineWindow resets a fullscreen viewport window, tolerating a nil one
// (the window is only allocated once a fullscreen body is actually painted).
func clearLineWindow(w *lineWindow) {
	if w != nil {
		w.clear()
	}
}

// clearInspectorWindow resets the fullscreen viewport window if one exists.
func (m *Model) clearInspectorWindow() { clearLineWindow(m.inspector.window) }

// inspectorWindow returns the shared viewport window, allocating it on first
// use. Only pointer-receiver callers may create it.
func (m *Model) inspectorWindow() *lineWindow {
	if m.inspector.window == nil {
		m.inspector.window = &lineWindow{}
	}
	return m.inspector.window
}

// subagentPreviewAt reports whether a screen row lies on the preview drawer.
// A click anywhere on the preview enters fullscreen (spec §8.5, M-9).
func (m Model) subagentPreviewAt(screenY int) bool {
	layout := m.bottomChromeLayout()
	if !layout.statusMode || !layout.previewShown || m.height <= 0 || screenY < 0 {
		return false
	}
	top := m.height - layout.totalRows()
	return screenY >= top && screenY < top+layout.previewRows()
}
