package tui

// This file is the Stage D2b2 test matrix for the sub-agent transcript
// inspector (spec tasks/spec-tui-subagent-display.md §8.2–§8.4, §8.7–§8.9,
// §12.1 "TUI 检查器"). It drives the real Model through a deterministic
// SubAgentTranscriptHost fake: every request is captured (including the context
// deadline) and every answer is scripted, so no test sleeps on a timer or waits
// for a real child.
//
// Determinism rules obeyed here:
//   - request commands are executed synchronously and their subagentTranscriptMsg
//     is fed back through Update (the same path bubbletea would take);
//   - tick-driven cleanup is triggered by calling inspectorSchedule /
//     inspectorCheckTick directly with manipulated finalAt/nextTry/starting;
//   - a timeout is proven by inspecting the captured context deadline rather
//     than waiting, except the one releaseTimeout test which must observe a real
//     context cancellation.

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// ---------------------------------------------------------------------------
// Deterministic SubAgentTranscriptHost fake
// ---------------------------------------------------------------------------

// inspectorCall is one captured SubAgentTranscript RPC. ctx is kept for the
// cancellation tests; deadline records the context bound the TUI applied.
type inspectorCall struct {
	sessionID   string
	targetID    string
	q           agentcore.SubAgentTranscriptQuery
	ctx         context.Context
	deadline    time.Time
	hasDeadline bool
	finished    bool
}

type inspectorScript func(ctx context.Context, idx int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error)

type inspectorHost struct {
	*fakeHost
	mu     sync.Mutex
	calls  []*inspectorCall
	script inspectorScript
}

var _ agenthost.SubAgentTranscriptHost = (*inspectorHost)(nil)

func (h *inspectorHost) SubAgentTranscript(ctx context.Context, sessionID, id string, q agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
	c := &inspectorCall{sessionID: sessionID, targetID: id, q: q, ctx: ctx}
	if dl, ok := ctx.Deadline(); ok {
		c.deadline, c.hasDeadline = dl, true
	}
	h.mu.Lock()
	idx := len(h.calls)
	h.calls = append(h.calls, c)
	script := h.script
	h.mu.Unlock()
	var snap agentcore.SubAgentTranscriptSnapshot
	var err error
	if script != nil {
		snap, err = script(ctx, idx, c)
	} else {
		// Default: an idle, pinned, empty answer for the requested target.
		snap = agentcore.SubAgentTranscriptSnapshot{ID: id, Pinned: q.Pin}
	}
	h.mu.Lock()
	c.finished = true
	h.mu.Unlock()
	return snap, err
}

func (h *inspectorHost) callCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.calls)
}

func (h *inspectorHost) callAt(i int) *inspectorCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	if i < 0 || i >= len(h.calls) {
		return nil
	}
	return h.calls[i]
}

func (h *inspectorHost) callsCopy() []*inspectorCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*inspectorCall, len(h.calls))
	copy(out, h.calls)
	return out
}

func (h *inspectorHost) lastCall() *inspectorCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.calls) == 0 {
		return nil
	}
	return h.calls[len(h.calls)-1]
}

func (h *inspectorHost) releaseCalls() []*inspectorCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []*inspectorCall
	for _, c := range h.calls {
		if c.q.Release {
			out = append(out, c)
		}
	}
	return out
}

func (h *inspectorHost) pinCalls() []*inspectorCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []*inspectorCall
	for _, c := range h.calls {
		if c.q.Pin {
			out = append(out, c)
		}
	}
	return out
}

func (h *inspectorHost) allFinished() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.calls {
		if !c.finished {
			return false
		}
	}
	return true
}

// setScript swaps the script atomically for tests that change behavior
// mid-flight.
func (h *inspectorHost) setScript(s inspectorScript) {
	h.mu.Lock()
	h.script = s
	h.mu.Unlock()
}

// ---------------------------------------------------------------------------
// Snapshot and block builders
// ---------------------------------------------------------------------------

func textBlock(seq int, rev uint64, text string) agentcore.SubAgentTranscriptBlock {
	return agentcore.SubAgentTranscriptBlock{
		Seq:         seq,
		Rev:         rev,
		Kind:        agentcore.SubAgentBlockText,
		Text:        text,
		TextPresent: true,
		Done:        true,
	}
}

var inspectorStart = time.Unix(1700000000, 0).UTC()

func inspectorMetaSnap(id string) agentcore.SubAgentTranscriptSnapshot {
	return agentcore.SubAgentTranscriptSnapshot{
		ID:          id,
		Description: "desc " + id,
		Activity:    "Thinking",
		Tokens:      42,
		StartedAt:   inspectorStart,
		Pinned:      true,
	}
}

func fullSnap(id string, rev, instance uint64, blocks ...agentcore.SubAgentTranscriptBlock) agentcore.SubAgentTranscriptSnapshot {
	s := inspectorMetaSnap(id)
	s.Rev = rev
	s.Instance = instance
	s.Resync = true
	s.Blocks = blocks
	return s
}

func deltaSnap(id string, rev, instance uint64, blocks ...agentcore.SubAgentTranscriptBlock) agentcore.SubAgentTranscriptSnapshot {
	s := fullSnap(id, rev, instance, blocks...)
	s.Resync = false
	return s
}

// unchangedSnap returns an Unchanged answer matching s's metadata, so only the
// fields under test differ.
func unchangedSnap(match agentcore.SubAgentTranscriptSnapshot) agentcore.SubAgentTranscriptSnapshot {
	s := match
	s.Unchanged = true
	s.Resync = false
	s.Blocks = nil
	s.HasMore = false
	s.NextCursor = ""
	return s
}

// ---------------------------------------------------------------------------
// Model fixture and commmand helpers
// ---------------------------------------------------------------------------

// inspectorModel builds a sized Model over an inspectorHost with rows already
// present in the status panel. The spool directory is a per-test t.TempDir().
func inspectorModel(t *testing.T, script inspectorScript, rows ...string) (Model, *inspectorHost, string) {
	t.Helper()
	fake := &fakeHost{}
	fake.snapshot.Session.ID = "sess-A"
	host := &inspectorHost{fakeHost: fake, script: script}
	m := NewModel(Options{}, host, nil, nil)
	stripBanner(&m)
	m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: 20})
	spool := t.TempDir()
	m.inspector.spoolDir = spool
	// Arm the frame clock so Update's defer does not wrap every inspector command
	// in a spinner tick: the returned command is then exactly the inspector's own
	// follow-up.
	m.spinnerArmed = true
	m.inspector.memoryBudget = 1 << 20
	m.inspector.spoolQuota = 2 << 20
	for _, id := range rows {
		m.subagents.add(id, "desc "+id, time.Now())
	}
	return m, host, spool
}

// collectCmdMsgs executes cmd and every branch of a tea.BatchMsg
// synchronously, returning the non-nil messages. Only safe for commands that
// are known not to block; request/Release commands against the fake host are.
func collectCmdMsgs(t testing.TB, cmd tea.Cmd) []tea.Msg {
	t.Helper()
	var out []tea.Msg
	var walk func(c tea.Cmd)
	walk = func(c tea.Cmd) {
		if c == nil {
			return
		}
		msg := c()
		if msg == nil {
			return
		}
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, sub := range batch {
				walk(sub)
			}
			return
		}
		out = append(out, msg)
	}
	walk(cmd)
	return out
}

// transcriptMsgFromCmd runs one request command and returns its
// subagentTranscriptMsg (expanding a one-level Batch when needed).
func transcriptMsgFromCmd(t testing.TB, cmd tea.Cmd) subagentTranscriptMsg {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected a transcript request command, got nil")
	}
	for _, msg := range collectCmdMsgs(t, cmd) {
		if tm, ok := msg.(subagentTranscriptMsg); ok {
			return tm
		}
	}
	t.Fatal("command produced no subagentTranscriptMsg")
	return subagentTranscriptMsg{}
}

// transcriptStep delivers one transcript response through Update and returns
// the model plus the follow-up command (the next page, usually).
func transcriptStep(t testing.TB, m Model, msg subagentTranscriptMsg) (Model, tea.Cmd) {
	t.Helper()
	return updateModel(t, m, msg)
}

// execCmdTree runs cmd and every branch of a tea.BatchMsg concurrently and
// waits up to wait for them to return, collecting the non-nil messages. Branches
// that outlive wait (a cursor blink timer) are abandoned; a Release branch
// against the non-blocking fake returns in microseconds.
func execCmdTree(cmd tea.Cmd, wait time.Duration) []tea.Msg {
	if cmd == nil {
		return nil
	}
	results := make(chan tea.Msg, 64)
	pending := 0
	launch := func(c tea.Cmd) {
		if c == nil {
			return
		}
		pending++
		go func() { results <- c() }()
	}
	launch(cmd)
	var out []tea.Msg
	deadline := time.After(wait)
	for pending > 0 {
		select {
		case msg := <-results:
			pending--
			if batch, ok := msg.(tea.BatchMsg); ok {
				for _, sub := range batch {
					launch(sub)
				}
				continue
			}
			if msg != nil {
				out = append(out, msg)
			}
		case <-deadline:
			return out
		}
	}
	return out
}

// spoolEntries lists the entries left in the injected spool directory.
func spoolEntries(t *testing.T, dir string) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read spool dir %s: %v", dir, err)
	}
	return entries
}

func assertSpoolEmpty(t *testing.T, dir string) {
	t.Helper()
	if entries := spoolEntries(t, dir); len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("spool dir not empty after discard: %v", names)
	}
}

// ---------------------------------------------------------------------------
// 1. Open & first fetch
// ---------------------------------------------------------------------------

func TestInspectorOpenIssuesFirstFetchImmediately(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		return fullSnap(c.targetID, 7, 3, textBlock(1, 7, "hello")), nil
	}
	m, host, _ := inspectorModel(t, script, "call-1")

	cmd := m.openSubagentPreview("call-1")
	if m.inspector.mode != inspectorPreview || m.inspector.targetID != "call-1" {
		t.Fatalf("open state mode=%v target=%q, want preview/call-1", m.inspector.mode, m.inspector.targetID)
	}
	watchID := m.inspector.watchID
	if watchID == "" {
		t.Fatal("open did not mint a stable watch id")
	}
	if m.inspector.pinSeq != 1 {
		t.Fatalf("pinSeq after first request = %d, want 1", m.inspector.pinSeq)
	}

	msg := transcriptMsgFromCmd(t, cmd)
	if host.callCount() != 1 {
		t.Fatalf("host calls = %d, want 1", host.callCount())
	}
	call := host.lastCall()
	if call.sessionID != "sess-A" || call.targetID != "call-1" {
		t.Fatalf("first fetch addressed session=%q target=%q", call.sessionID, call.targetID)
	}
	q := call.q
	if q.Rev != 0 || q.Instance != 0 || len(q.Known) != 0 || q.Cursor != "" || q.PageBytes != 0 {
		t.Fatalf("first fetch query = %+v, want zero rev/instance/known/cursor and PageBytes 0", q)
	}
	if !q.Pin || q.Release {
		t.Fatalf("first fetch pin=%v release=%v, want pin=true release=false", q.Pin, q.Release)
	}
	if q.WatchID != watchID || q.PinSeq != 1 {
		t.Fatalf("first fetch watch=%q pinSeq=%d, want %q/1", q.WatchID, q.PinSeq, watchID)
	}
	if !call.hasDeadline {
		t.Fatal("request context carries no deadline")
	}
	if left := time.Until(call.deadline); left <= 0 || left > transcriptRequestTimeout {
		t.Fatalf("request deadline %v is outside (0, %v]", left, transcriptRequestTimeout)
	}

	// Applying the answer commits the view.
	m, _ = transcriptStep(t, m, msg)
	v := m.targetView()
	if v == nil || !v.ready || v.rev != 7 || v.instance != 3 {
		t.Fatalf("after first answer view = %+v", v)
	}
	if blk, ok := v.store.Get(1); !ok || blk.Text != "hello" {
		t.Fatalf("committed block = %+v ok=%v", blk, ok)
	}
	if !m.inspectorNeedsClock() {
		t.Fatal("an open live preview must keep the frame clock alive")
	}
}

func TestInspectorTargetSwitchCancelsOldAndAdvancesGenerations(t *testing.T) {
	started := make(chan struct{})
	var once sync.Once
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		if c.targetID == "call-1" {
			once.Do(func() { close(started) })
			<-ctx.Done()
			return agentcore.SubAgentTranscriptSnapshot{}, ctx.Err()
		}
		return fullSnap(c.targetID, 1, 1, textBlock(1, 1, "second")), nil
	}
	m, host, _ := inspectorModel(t, script, "call-1", "call-2")

	cmd1 := m.openSubagentPreview("call-1")
	watchID := m.inspector.watchID
	gen1 := m.inspector.targetGen
	res := make(chan subagentTranscriptMsg, 1)
	go func() { res <- transcriptMsgFromCmd(t, cmd1) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first poll never reached the host")
	}
	ctx1 := host.lastCall().ctx

	cmd2 := m.switchInspectorTarget("call-2")
	if m.inspector.targetGen != gen1+1 {
		t.Fatalf("targetGen = %d, want %d after switch", m.inspector.targetGen, gen1+1)
	}
	if m.inspector.watchID != watchID {
		t.Fatalf("watchID changed on target switch: %q -> %q", watchID, m.inspector.watchID)
	}
	select {
	case <-ctx1.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("target switch did not cancel the old request context")
	}

	var msg1 subagentTranscriptMsg
	select {
	case msg1 = <-res:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked first poll did not return after cancellation")
	}
	if !errors.Is(msg1.err, context.Canceled) {
		t.Fatalf("old request error = %v, want context.Canceled", msg1.err)
	}

	// The new request went out immediately, with the next PinSeq and the same
	// watch identity.
	msg2 := transcriptMsgFromCmd(t, cmd2)
	if host.callCount() != 2 {
		t.Fatalf("host calls = %d, want 2 (old + new)", host.callCount())
	}
	call2 := host.lastCall()
	if call2.targetID != "call-2" || call2.q.PinSeq != 2 || call2.q.WatchID != watchID || !call2.q.Pin {
		t.Fatalf("second target fetch = target %q %+v", call2.targetID, call2.q)
	}
	if call2.q.Rev != 0 || call2.q.Instance != 0 || len(call2.q.Known) != 0 || call2.q.Cursor != "" {
		t.Fatalf("new target fetch was not a fresh full sync: %+v", call2.q)
	}

	// The late answer of the switched-away request is dropped and never installs
	// into either target.
	m, _ = transcriptStep(t, m, msg1)
	if m.inspector.targetID != "call-2" || m.inspector.mode != inspectorPreview {
		t.Fatalf("late old response changed inspector state: %+v", m.inspector)
	}
	if v1 := m.inspector.views["call-1"]; v1 != nil && (v1.ready || v1.rev != 0) {
		t.Fatalf("late old response installed into call-1: %+v", v1)
	}
	m, _ = transcriptStep(t, m, msg2)
	if v2 := m.targetView(); v2 == nil || !v2.ready || v2.rev != 1 {
		t.Fatalf("new target answer not committed: %+v", v2)
	}
}

// ---------------------------------------------------------------------------
// 2. Paging & commit
// ---------------------------------------------------------------------------

func pagingScript(id string, rev, instance uint64, done bool) inspectorScript {
	return func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		var s agentcore.SubAgentTranscriptSnapshot
		switch c.q.Cursor {
		case "":
			s = fullSnap(id, rev, instance, textBlock(1, rev, "aaa"))
			s.HasMore = true
			s.NextCursor = "cur-1"
		case "cur-1":
			s = deltaSnap(id, rev, instance, textBlock(2, rev, "bb"))
			s.HasMore = true
			s.NextCursor = "cur-2"
		case "cur-2":
			s = deltaSnap(id, rev, instance, textBlock(3, rev, "c"))
			s.HasMore = false
			s.NextCursor = ""
		default:
			return agentcore.SubAgentTranscriptSnapshot{}, errors.New("unexpected cursor " + c.q.Cursor)
		}
		s.Done = done
		return s, nil
	}
}

func TestInspectorPagingCommitsOnceOnLastPage(t *testing.T) {
	m, host, spool := inspectorModel(t, pagingScript("call-1", 10, 2, false), "call-1")
	cmd := m.openSubagentPreview("call-1")
	watchID := m.inspector.watchID
	msg := transcriptMsgFromCmd(t, cmd)
	m, next := transcriptStep(t, m, msg)

	v := m.targetView()
	if v == nil || v.pending == nil {
		t.Fatalf("first page did not create a pending accumulator: %+v", v)
	}
	if v.ready || v.rev != 0 || v.instance != 0 {
		t.Fatalf("first page committed a partial view: ready=%v rev=%d instance=%d", v.ready, v.rev, v.instance)
	}
	if v.store != nil {
		t.Fatal("first page installed a committed store before the last page")
	}
	if v.pending.pages != 1 || v.pending.expectedCur != "cur-1" || v.pending.targetID != "call-1" {
		t.Fatalf("pending after page 1 = %+v", v.pending)
	}
	if next == nil {
		t.Fatal("a pending page accumulator did not schedule its next page immediately")
	}

	// Page 2.
	msg2 := transcriptMsgFromCmd(t, next)
	call2 := host.lastCall()
	if call2.q.Cursor != "cur-1" {
		t.Fatalf("second page cursor = %q, want cur-1", call2.q.Cursor)
	}
	if call2.q.PinSeq != 2 || call2.q.WatchID != watchID || !call2.q.Pin {
		t.Fatalf("second page query = %+v", call2.q)
	}
	if call2.q.Rev != 0 || call2.q.Instance != 0 || len(call2.q.Known) != 0 || call2.q.PageBytes != 0 {
		t.Fatalf("page query carried unexpected rev/instance/known: %+v", call2.q)
	}
	m, next = transcriptStep(t, m, msg2)
	v = m.targetView()
	if v.ready || v.pending == nil || v.pending.pages != 2 || v.pending.expectedCur != "cur-2" {
		t.Fatalf("pending after page 2 = %+v ready=%v", v.pending, v.ready)
	}
	if v.rev != 0 || v.instance != 0 {
		t.Fatalf("pending pages changed the committed rev/instance: %d/%d", v.rev, v.instance)
	}
	if next == nil {
		t.Fatal("page 2 (HasMore) did not schedule page 3")
	}

	// Page 3 (last).
	msg3 := transcriptMsgFromCmd(t, next)
	if cursor := host.lastCall().q.Cursor; cursor != "cur-2" {
		t.Fatalf("third page cursor = %q, want cur-2", cursor)
	}
	m, next = transcriptStep(t, m, msg3)
	if next != nil {
		t.Fatalf("last page scheduled a follow-up request: %T", next)
	}
	if got := host.callCount(); got != 3 {
		t.Fatalf("exact page count = %d, want 3 (negative control)", got)
	}
	v = m.targetView()
	if !v.ready || v.rev != 10 || v.instance != 2 || v.pending != nil {
		t.Fatalf("commit state ready=%v rev=%d instance=%d pending=%v", v.ready, v.rev, v.instance, v.pending)
	}
	if want := []int{1, 2, 3}; !reflect.DeepEqual(v.order, want) {
		t.Fatalf("committed order = %v, want %v", v.order, want)
	}
	for seq, want := range map[int]string{1: "aaa", 2: "bb", 3: "c"} {
		blk, ok := v.store.Get(seq)
		if !ok || blk.Text != want {
			t.Fatalf("block %d = %+v ok=%v, want text %q", seq, blk, ok, want)
		}
	}
	// The pending store was adopted, not leaked: the spool dir holds no orphan
	// view directory beyond the live view's own (and Close empties it).
	if m.inspector.frozen || m.inspector.ended {
		t.Fatalf("preview commit froze without a retirement: %+v", m.inspector)
	}

	// The next ordinary poll asks incrementally with Rev/Instance/Known.
	pollCmd := m.inspectorSchedule()
	if pollCmd == nil {
		t.Fatal("after commit the scheduler issued no poll")
	}
	_ = transcriptMsgFromCmd(t, pollCmd)
	call := host.lastCall()
	if call.q.Cursor != "" || call.q.Rev != 10 || call.q.Instance != 2 {
		t.Fatalf("incremental poll query = %+v, want Rev=10 Instance=2 Cursor empty", call.q)
	}
	if len(call.q.Known) != 3 {
		t.Fatalf("incremental poll Known = %+v, want 3 entries", call.q.Known)
	}
	for i, want := range []int{1, 2, 3} {
		if call.q.Known[i].Seq != want || call.q.Known[i].Rev != 10 {
			t.Fatalf("Known[%d] = %+v", i, call.q.Known[i])
		}
	}
	if call.q.Known[0].TextLen != 3 || call.q.Known[1].TextLen != 2 || call.q.Known[2].TextLen != 1 {
		t.Fatalf("Known lengths = %+v", call.q.Known)
	}
	if call.q.PinSeq != 3+1 {
		t.Fatalf("poll PinSeq = %d, want 4 (3 requests so far +1)", call.q.PinSeq)
	}
	// Cleanup so the test leaves no temp files behind.
	m.closeInspector(retireObserved)
	assertSpoolEmpty(t, spool)
}

func TestInspectorDoneWithHasMoreDoesNotFreezeUntilLastPage(t *testing.T) {
	m, host, _ := inspectorModel(t, pagingScript("call-1", 10, 2, true), "call-1")
	cmd := m.openSubagentPreview("call-1")
	msg := transcriptMsgFromCmd(t, cmd)
	m, next := transcriptStep(t, m, msg)

	// Done+HasMore: never freeze early, never complete a final pull.
	if m.inspector.frozen || m.inspector.ended || m.inspector.finalPending {
		t.Fatalf("Done+HasMore froze early: %+v", m.inspector)
	}
	v := m.targetView()
	if v.pending == nil || !v.pending.done {
		t.Fatalf("pending = %+v, want done=true", v.pending)
	}

	// Preview <-> fullscreen on the same target keeps the in-flight request and
	// the pending accumulator (N-8).
	curID := m.inspector.current.id
	if cmd := m.enterInspectorFullscreen(); cmd != nil {
		t.Fatal("preview->fullscreen during an in-flight page issued an extra command")
	}
	if m.inspector.current == nil || m.inspector.current.id != curID {
		t.Fatalf("preview->fullscreen cancelled or replaced the in-flight page: %+v", m.inspector.current)
	}
	if m.targetView().pending == nil {
		t.Fatal("preview->fullscreen dropped the pending accumulator")
	}
	if model, _, handled := m.handleInspectorFullscreenKey(keyPress("esc")); !handled {
		t.Fatal("esc on a live fullscreen target was not handled")
	} else if mm, ok := model.(Model); !ok || mm.inspector.mode != inspectorPreview {
		t.Fatalf("fullscreen->preview on a live target left model %T", model)
	}
	if m.inspector.current == nil || m.inspector.current.id != curID {
		t.Fatal("fullscreen->preview cancelled the in-flight page")
	}
	// Return to fullscreen so the last page's Done path freezes the frame.
	if cmd := m.enterInspectorFullscreen(); cmd != nil {
		t.Fatalf("enter fullscreen issued an unexpected command: %T", cmd)
	}

	msg2 := transcriptMsgFromCmd(t, next)
	m, next = transcriptStep(t, m, msg2)
	if m.inspector.frozen || m.inspector.finalPending {
		t.Fatalf("Done+HasMore page 2 froze early: %+v", m.inspector)
	}
	if m.targetView().pending == nil || m.targetView().pending.pages != 2 {
		t.Fatalf("pending after Done+HasMore page 2 = %+v", m.targetView().pending)
	}
	msg3 := transcriptMsgFromCmd(t, next)
	m, _ = transcriptStep(t, m, msg3)
	if !m.inspector.frozen || !m.inspector.ended || m.inspector.finalPending {
		t.Fatalf("last Done page did not freeze the fullscreen view: %+v", m.inspector)
	}
	if m.inspector.incomplete != "" {
		t.Fatalf("a complete Done page marked the frame incomplete: %q", m.inspector.incomplete)
	}
	if host.callCount() != 3 {
		t.Fatalf("page count = %d, want 3", host.callCount())
	}
	// A frozen ended frame schedules nothing.
	if cmd := m.inspectorSchedule(); cmd != nil {
		t.Fatalf("frozen view scheduled another request: %T", cmd)
	}
	if m.inspectorNeedsClock() {
		t.Fatal("frozen view with no pending work still needs the frame clock")
	}
}

// ---------------------------------------------------------------------------
// 3. Pending identity, cursor and end-of-page validation
// ---------------------------------------------------------------------------

// pendingFixture opens call-1 and applies a first page that leaves a pending
// accumulator expecting cursor "page-2". Budgets are tiny so the pending store
// spills and creates temp files that discard paths must delete.
func pendingFixture(t *testing.T, done bool) (Model, *inspectorHost, string, *subagentTranscriptView) {
	t.Helper()
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		s := fullSnap("call-1", 5, 2, textBlock(1, 5, "first"))
		s.HasMore = true
		s.NextCursor = "page-2"
		s.Done = done
		return s, nil
	}
	m, host, spool := inspectorModel(t, script, "call-1")
	m.inspector.memoryBudget = 1
	m.inspector.spoolQuota = 1 << 20
	cmd := m.openSubagentPreview("call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	v := m.targetView()
	if v == nil || v.pending == nil {
		t.Fatalf("pending fixture did not create a pending accumulator: %+v", v)
	}
	if v.pending.expectedCur != "page-2" || v.pending.pages != 1 || v.pending.instance != 2 || v.pending.rev != 5 || v.pending.done != done {
		t.Fatalf("pending fixture pending = %+v", v.pending)
	}
	if len(spoolEntries(t, spool)) == 0 {
		t.Fatal("pending fixture did not spill to the temp dir; the discard assertions would be vacuous")
	}
	return m, host, spool, v
}

// pendingFinalPage builds a response to the current page request carrying the
// pending's identity, then lets the caller mutate it.
func pendingFinalPage(m Model, blocks ...agentcore.SubAgentTranscriptBlock) (transcriptRequest, agentcore.SubAgentTranscriptSnapshot) {
	req := *m.inspector.current
	p := m.targetView().pending
	snap := inspectorMetaSnap(p.targetID)
	snap.Instance = p.instance
	snap.Rev = p.rev
	snap.Done = p.done
	snap.Resync = false
	snap.HasMore = false
	snap.NextCursor = ""
	snap.Blocks = blocks
	return req, snap
}

func TestInspectorPendingFinalPageResidualFlagsResync(t *testing.T) {
	cases := []struct {
		name  string
		block func() agentcore.SubAgentTranscriptBlock
		set   func(*agentcore.SubAgentTranscriptSnapshot)
	}{
		{
			name: "block More",
			block: func() agentcore.SubAgentTranscriptBlock {
				b := textBlock(2, 5, "tail")
				b.More = true
				return b
			},
		},
		{
			name: "textMore",
			block: func() agentcore.SubAgentTranscriptBlock {
				b := textBlock(2, 5, "tail")
				b.TextMore = true
				return b
			},
		},
		{
			name: "argsMore",
			block: func() agentcore.SubAgentTranscriptBlock {
				b := textBlock(2, 5, "tail")
				b.ArgsMore = true
				return b
			},
		},
		{
			name: "resultMore",
			block: func() agentcore.SubAgentTranscriptBlock {
				b := textBlock(2, 5, "tail")
				b.ResultMore = true
				return b
			},
		},
		{
			name: "diffMore",
			block: func() agentcore.SubAgentTranscriptBlock {
				b := textBlock(2, 5, "tail")
				b.DiffMore = true
				return b
			},
		},
		{
			name: "residual NextCursor",
			block: func() agentcore.SubAgentTranscriptBlock {
				return textBlock(2, 5, "tail")
			},
			set: func(s *agentcore.SubAgentTranscriptSnapshot) { s.NextCursor = "leftover" },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, host, spool, _ := pendingFixture(t, true)
			req, snap := pendingFinalPage(m, tc.block())
			if tc.set != nil {
				tc.set(&snap)
			}
			m, next := transcriptStep(t, m, subagentTranscriptMsg{req: req, snap: snap})
			if next != nil {
				t.Fatalf("invalid final page scheduled %T", next)
			}
			v := m.targetView()
			if v.ready || v.rev != 0 || v.instance != 0 || v.pending != nil {
				t.Fatalf("invalid final page was not discarded: ready=%v rev=%d instance=%d pending=%v", v.ready, v.rev, v.instance, v.pending)
			}
			if v.resyncs != 1 {
				t.Fatalf("resyncs = %d, want 1 (counted once)", v.resyncs)
			}
			if m.inspector.terminalErr != "" {
				t.Fatalf("one violation went terminal: %q", m.inspector.terminalErr)
			}
			assertSpoolEmpty(t, spool)

			// The next query must be a full, unbounded resync.
			cmd := m.inspectorSchedule()
			if cmd == nil {
				t.Fatal("resync did not schedule an immediate full sync")
			}
			_ = transcriptMsgFromCmd(t, cmd)
			call := host.lastCall()
			if call.q.Rev != 0 || call.q.Instance != 0 || len(call.q.Known) != 0 || call.q.Cursor != "" {
				t.Fatalf("resync query = %+v, want Rev=0 Instance=0 Known=nil Cursor empty", call.q)
			}
		})
	}
}

func TestInspectorPendingContinuationIdentityMismatchResync(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*agentcore.SubAgentTranscriptSnapshot)
	}{
		{"instance", func(s *agentcore.SubAgentTranscriptSnapshot) { s.Instance = 3 }},
		{"rev", func(s *agentcore.SubAgentTranscriptSnapshot) { s.Rev = 6 }},
		{"done", func(s *agentcore.SubAgentTranscriptSnapshot) { s.Done = false }},
		{"desc", func(s *agentcore.SubAgentTranscriptSnapshot) { s.Description = "other" }},
		{"activity", func(s *agentcore.SubAgentTranscriptSnapshot) { s.Activity = "Editing" }},
		{"tokens", func(s *agentcore.SubAgentTranscriptSnapshot) { s.Tokens = 999 }},
		{"startedAt", func(s *agentcore.SubAgentTranscriptSnapshot) { s.StartedAt = inspectorStart.Add(time.Second) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, _, spool, _ := pendingFixture(t, true)
			req, snap := pendingFinalPage(m, textBlock(2, 5, "tail"))
			tc.mut(&snap)
			m, _ = transcriptStep(t, m, subagentTranscriptMsg{req: req, snap: snap})
			v := m.targetView()
			if v.ready || v.rev != 0 || v.instance != 0 || v.pending != nil {
				t.Fatalf("identity mismatch installed a partial view: %+v", v)
			}
			if v.resyncs != 1 {
				t.Fatalf("resyncs = %d, want 1", v.resyncs)
			}
			if v.store != nil && v.store.Len() != 0 {
				t.Fatal("identity mismatch kept blocks from the rejected continuation")
			}
			assertSpoolEmpty(t, spool)
		})
	}
}

func TestInspectorPendingNextCursorMustAdvance(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cursor string
	}{
		{"same cursor", "page-2"},
		{"empty cursor", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, spool, _ := pendingFixture(t, false)
			req, snap := pendingFinalPage(m, textBlock(2, 5, "tail"))
			snap.HasMore = true
			snap.NextCursor = tc.cursor
			m, next := transcriptStep(t, m, subagentTranscriptMsg{req: req, snap: snap})
			if next != nil {
				t.Fatalf("bad next cursor scheduled %T", next)
			}
			v := m.targetView()
			if v.ready || v.pending != nil || v.rev != 0 || v.instance != 0 {
				t.Fatalf("non-advancing cursor did not resync: %+v", v)
			}
			if v.resyncs != 1 {
				t.Fatalf("resyncs = %d, want 1", v.resyncs)
			}
			assertSpoolEmpty(t, spool)
		})
	}
}

func TestInspectorPendingUnchangedDroppedKeepingPending(t *testing.T) {
	m, host, _, v := pendingFixture(t, true)
	p := v.pending
	beforeCalls := host.callCount()
	req := *m.inspector.current
	metaMatch := inspectorMetaSnap("call-1")
	metaMatch.Instance = p.instance
	metaMatch.Rev = p.rev
	metaMatch.Done = p.done
	snap := unchangedSnap(metaMatch)

	m, next := transcriptStep(t, m, subagentTranscriptMsg{req: req, snap: snap})
	// The handler immediately re-issues the same page cursor (never a Rev=0 poll),
	// so the only acceptable follow-up is a page for "page-2"; running it is not
	// required for the pending-state assertions.
	if next != nil {
		if m.inspector.current == nil || m.inspector.current.cursor != "page-2" ||
			m.inspector.current.kind != transcriptPage {
			t.Fatalf("Unchanged during pending scheduled %+v, want the same page cursor", m.inspector.current)
		}
	}
	if host.callCount() != beforeCalls {
		t.Fatal("Unchanged during pending issued a host request")
	}
	if m.targetView().pending != p {
		t.Fatal("Unchanged during pending replaced or dropped the accumulator")
	}
	if p.pages != 1 || p.expectedCur != "page-2" {
		t.Fatalf("Unchanged during pending mutated pending: pages=%d cursor=%q", p.pages, p.expectedCur)
	}
	if v.ready || v.rev != 0 || v.instance != 0 || v.resyncs != 0 {
		t.Fatalf("Unchanged during pending touched the view: %+v", v)
	}
	if m.inspector.errMsg != "" || m.inspector.retry != 0 || !m.inspector.starting.IsZero() {
		t.Fatalf("Unchanged success did not clear error state: %+v", m.inspector)
	}
}

func TestInspectorPendingCursorMismatchDropped(t *testing.T) {
	m, _, spool, v := pendingFixture(t, true)
	req := *m.inspector.current
	req.cursor = "wrong-cursor"
	snap := inspectorMetaSnap("call-1")
	snap.Instance = v.pending.instance
	snap.Rev = v.pending.rev
	snap.Done = v.pending.done
	snap.Blocks = []agentcore.SubAgentTranscriptBlock{textBlock(2, 5, "tail")}
	out, _ := m.applyTranscriptResponse(v, req, snap)
	if out != mergeOK {
		t.Fatalf("cursor mismatch outcome = %v, want mergeOK (dropped)", out)
	}
	if v.pending == nil || v.pending.expectedCur != "page-2" || v.pending.pages != 1 {
		t.Fatalf("cursor mismatch mutated pending: %+v", v.pending)
	}
	if v.ready || v.rev != 0 || v.resyncs != 0 {
		t.Fatalf("cursor mismatch touched the view: %+v", v)
	}
	if len(spoolEntries(t, spool)) == 0 {
		t.Fatal("cursor mismatch discarded the pending store")
	}
}

// targetMismatchScript lets the host answer a request naming call-1 with a
// snapshot whose ID is another target.
func TestInspectorResponseTargetMismatchResyncsAndNeverInstallsElsewhere(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		s := fullSnap("other-target", 4, 1, textBlock(1, 4, "leak"))
		return s, nil
	}
	m, _, spool := inspectorModel(t, script, "call-1")
	m.inspector.memoryBudget = 1
	cmd := m.openSubagentPreview("call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	v := m.targetView()
	if v.ready || v.rev != 0 || v.instance != 0 || v.pending != nil {
		t.Fatalf("target-mismatched response installed into the requested target: %+v", v)
	}
	if other := m.inspector.views["other-target"]; other != nil {
		t.Fatalf("target-mismatched response installed into another target: %+v", other)
	}
	if v.resyncs != 1 || m.inspector.terminalErr != "" {
		t.Fatalf("target mismatch handling resyncs=%d terminal=%q", v.resyncs, m.inspector.terminalErr)
	}
	assertSpoolEmpty(t, spool)
}

// ---------------------------------------------------------------------------
// 4. Merge / resync
// ---------------------------------------------------------------------------

func committedFixture(t *testing.T) (Model, *inspectorHost, string) {
	t.Helper()
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return fullSnap("call-1", 1, 1, textBlock(1, 1, "hello")), nil
	}
	m, host, spool := inspectorModel(t, script, "call-1")
	m.inspector.memoryBudget = 1
	m.inspector.spoolQuota = 1 << 20
	cmd := m.openSubagentPreview("call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	v := m.targetView()
	if v == nil || !v.ready || v.rev != 1 || v.instance != 1 {
		t.Fatalf("committed fixture view = %+v", v)
	}
	return m, host, spool
}

func TestInspectorDeltaMergeAppendsAndUpdatesMeta(t *testing.T) {
	m, host, spool := committedFixture(t)
	delta := deltaSnap("call-1", 2, 1,
		agentcore.SubAgentTranscriptBlock{
			Seq: 1, Rev: 2, Kind: agentcore.SubAgentBlockText,
			Text: " world", TextStart: 5, TextPresent: true, Done: true,
		},
		textBlock(2, 2, "second"),
	)
	delta.Tokens = 99
	host.setScript(func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		return delta, nil
	})
	cmd := m.issuePoll(time.Now())
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))

	v := m.targetView()
	if !v.ready || v.rev != 2 || v.instance != 1 || v.resyncs != 0 {
		t.Fatalf("delta view = %+v", v)
	}
	if v.meta.tokens != 99 {
		t.Fatalf("delta did not update header metadata: %+v", v.meta)
	}
	if want := []int{1, 2}; !reflect.DeepEqual(v.order, want) {
		t.Fatalf("delta order = %v, want %v", v.order, want)
	}
	if blk, _ := v.store.Get(1); blk.Text != "hello world" {
		t.Fatalf("append merged text = %q, want %q", blk.Text, "hello world")
	}
	if blk, _ := v.store.Get(2); blk.Text != "second" {
		t.Fatalf("new block text = %q", blk.Text)
	}
	m.closeInspector(retireObserved)
	assertSpoolEmpty(t, spool)
}

func TestInspectorIllegalMergeTriggersResyncWithExactNextQuery(t *testing.T) {
	cases := []struct {
		name  string
		block func() agentcore.SubAgentTranscriptBlock
	}{
		{
			name: "mid-boundary start",
			block: func() agentcore.SubAgentTranscriptBlock {
				return agentcore.SubAgentTranscriptBlock{
					Seq: 1, Rev: 2, Kind: agentcore.SubAgentBlockText,
					Text: "X", TextStart: 2, TextPresent: true, Done: true,
				}
			},
		},
		{
			name: "unknown block with start > 0",
			block: func() agentcore.SubAgentTranscriptBlock {
				return agentcore.SubAgentTranscriptBlock{
					Seq: 9, Rev: 2, Kind: agentcore.SubAgentBlockText,
					Text: "X", TextStart: 1, TextPresent: true, Done: true,
				}
			},
		},
		{
			name: "non utf8 value",
			block: func() agentcore.SubAgentTranscriptBlock {
				b := textBlock(1, 2, "\xff\xfe")
				return b
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, host, spool := committedFixture(t)
			delta := deltaSnap("call-1", 2, 1, tc.block())
			host.setScript(func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
				return delta, nil
			})
			cmd := m.issuePoll(time.Now())
			m, next := transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
			if next != nil {
				t.Fatalf("illegal merge scheduled %T", next)
			}
			v := m.targetView()
			if v.ready || v.rev != 0 || v.instance != 0 || v.pending != nil {
				t.Fatalf("bumpResync left view state: ready=%v rev=%d instance=%d pending=%v", v.ready, v.rev, v.instance, v.pending)
			}
			if v.resyncs != 1 {
				t.Fatalf("resyncs = %d, want 1", v.resyncs)
			}
			assertSpoolEmpty(t, spool)

			// The very next query must be exactly Rev=0 Instance=0 Known=nil Cursor="".
			nextCmd := m.inspectorSchedule()
			if nextCmd == nil {
				t.Fatal("resync did not schedule an immediate full sync")
			}
			_ = transcriptMsgFromCmd(t, nextCmd)
			call := host.lastCall()
			if call.q.Rev != 0 || call.q.Instance != 0 || len(call.q.Known) != 0 || call.q.Cursor != "" || call.q.PageBytes != 0 {
				t.Fatalf("query after resync = %+v", call.q)
			}
		})
	}
}

func TestInspectorDesyncLimitIsStickyAndSuccessResetsCounters(t *testing.T) {
	bad := deltaSnap("call-1", 2, 1, agentcore.SubAgentTranscriptBlock{
		Seq: 1, Rev: 2, Kind: agentcore.SubAgentBlockText,
		Text: "x", TextStart: 1, TextPresent: true,
	})
	good := fullSnap("call-1", 1, 1, textBlock(1, 1, "ok"))
	var calls int
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		calls++
		// Two bad responses, one good, two bad, then one more bad.
		if calls <= 2 || calls >= 4 {
			return bad, nil
		}
		return good, nil
	}
	m, host, _ := inspectorModel(t, script, "call-1")
	cmd := m.openSubagentPreview("call-1")

	runPoll := func(poll tea.Cmd) {
		t.Helper()
		if poll == nil {
			t.Fatal("no poll scheduled")
		}
		m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, poll))
	}

	runPoll(cmd) // bad #1
	if v := m.targetView(); v.resyncs != 1 || m.inspector.terminalErr != "" {
		t.Fatalf("after 1 resync: resyncs=%d terminal=%q", v.resyncs, m.inspector.terminalErr)
	}
	runPoll(m.inspectorSchedule()) // bad #2
	if v := m.targetView(); v.resyncs != 2 || m.inspector.terminalErr != "" {
		t.Fatalf("after 2 resyncs: resyncs=%d terminal=%q", v.resyncs, m.inspector.terminalErr)
	}
	runPoll(m.inspectorSchedule()) // good
	if v := m.targetView(); !v.ready || v.resyncs != 0 || m.inspector.terminalErr != "" {
		t.Fatalf("success did not reset the counter: ready=%v resyncs=%d terminal=%q", v.ready, v.resyncs, m.inspector.terminalErr)
	}
	runPoll(m.inspectorSchedule()) // bad #1 after reset
	if v := m.targetView(); v.resyncs != 1 || m.inspector.terminalErr != "" {
		t.Fatalf("after reset+1 resync: resyncs=%d terminal=%q", v.resyncs, m.inspector.terminalErr)
	}
	runPoll(m.inspectorSchedule()) // bad #2 after reset
	if v := m.targetView(); v.resyncs != 2 || m.inspector.terminalErr != "" {
		t.Fatalf("after reset+2 resyncs: resyncs=%d terminal=%q", v.resyncs, m.inspector.terminalErr)
	}
	runPoll(m.inspectorSchedule()) // bad #3 -> terminal
	if m.inspector.terminalErr != inspectorDesyncMsg {
		t.Fatalf("terminalErr = %q, want %q", m.inspector.terminalErr, inspectorDesyncMsg)
	}
	if v := m.targetView(); v.resyncs != inspectorDesyncLimit {
		t.Fatalf("resyncs = %d, want %d", v.resyncs, inspectorDesyncLimit)
	}
	callsAtTerminal := host.callCount()
	if cmd := m.inspectorSchedule(); cmd != nil {
		t.Fatalf("terminal inspector scheduled %T", cmd)
	}
	if host.callCount() != callsAtTerminal {
		t.Fatal("terminal inspector issued a request")
	}

	// Sticky: a late response or error never clears the desync terminal.
	m, _ = transcriptStep(t, m, subagentTranscriptMsg{req: transcriptRequest{}, err: errors.New("late")})
	m, _ = transcriptStep(t, m, subagentTranscriptMsg{req: transcriptRequest{}, snap: good})
	m, _ = transcriptStep(t, m, subagentTranscriptMsg{err: agentcore.ErrTranscriptCursorExpired})
	if m.inspector.terminalErr != inspectorDesyncMsg {
		t.Fatalf("terminal error was cleared: %q", m.inspector.terminalErr)
	}
	if m.inspector.current != nil {
		t.Fatal("late message installed a current request")
	}
}

func TestInspectorRepeatedSameFailureCountsOnce(t *testing.T) {
	// A response violating several rules at once must bump exactly once.
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		s := deltaSnap("call-1", 2, 1,
			agentcore.SubAgentTranscriptBlock{Seq: 1, Rev: 2, Kind: agentcore.SubAgentBlockText, Text: "x", TextStart: 1, TextPresent: true},
			agentcore.SubAgentTranscriptBlock{Seq: 2, Rev: 2, Kind: agentcore.SubAgentBlockText, Text: "y", TextStart: 1, TextPresent: true},
		)
		return s, nil
	}
	m, _, _ := inspectorModel(t, script, "call-1")
	cmd := m.openSubagentPreview("call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	v := m.targetView()
	if v.resyncs != 1 {
		t.Fatalf("resyncs = %d after one multi-violation response, want 1", v.resyncs)
	}
}

func TestInspectorCursorExpiredResyncIsNotCounted(t *testing.T) {
	var calls int
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		calls++
		if calls <= 5 {
			return agentcore.SubAgentTranscriptSnapshot{}, agentcore.ErrTranscriptCursorExpired
		}
		return fullSnap("call-1", 3, 1, textBlock(1, 3, "recovered")), nil
	}
	m, host, _ := inspectorModel(t, script, "call-1")
	m.inspector.memoryBudget = 1
	cmd := m.openSubagentPreview("call-1")
	// First poll: cursor expiry.
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	for i := 1; i <= 5; i++ {
		if i > 1 {
			poll := m.inspectorSchedule()
			if poll == nil {
				t.Fatalf("round %d: cursor-expired view did not schedule recovery", i)
			}
			msg := transcriptMsgFromCmd(t, poll)
			if !errors.Is(msg.err, agentcore.ErrTranscriptCursorExpired) {
				t.Fatalf("round %d: err = %v", i, msg.err)
			}
			m, _ = transcriptStep(t, m, msg)
		}
		if m.inspector.terminalErr != "" {
			t.Fatalf("round %d: cursor expired became terminal %q", i, m.inspector.terminalErr)
		}
		v := m.targetView()
		if v.resyncs != 0 {
			t.Fatalf("round %d: cursor expired counted toward desync: %d", i, v.resyncs)
		}
		if v.ready || v.rev != 0 || v.instance != 0 {
			t.Fatalf("round %d: cursor expired left view state: %+v", i, v)
		}
		if !m.inspector.starting.IsZero() || m.inspector.errMsg != "" {
			t.Fatalf("round %d: cursor expired left error state: %+v", i, m.inspector)
		}
	}
	// Recovery: the sixth poll succeeds and commits.
	poll := m.inspectorSchedule()
	if poll == nil {
		t.Fatal("no recovery poll after 5 cursor expiries")
	}
	msg := transcriptMsgFromCmd(t, poll)
	if msg.err != nil {
		t.Fatalf("recovery poll err = %v", msg.err)
	}
	call := host.lastCall()
	if call.q.Rev != 0 || call.q.Instance != 0 || len(call.q.Known) != 0 || call.q.Cursor != "" {
		t.Fatalf("recovery query = %+v, want full sync", call.q)
	}
	m, _ = transcriptStep(t, m, msg)
	if v := m.targetView(); !v.ready || v.rev != 3 || v.resyncs != 0 {
		t.Fatalf("recovered view = %+v", v)
	}
	if m.inspector.terminalErr != "" {
		t.Fatalf("cursor expired recovery ended terminal: %q", m.inspector.terminalErr)
	}
}

func TestInspectorKnownVersionsBoundedAndMetadataOnly(t *testing.T) {
	blocks := make([]agentcore.SubAgentTranscriptBlock, 0, 20)
	for seq := 1; seq <= 20; seq++ {
		blocks = append(blocks, textBlock(seq, 9, strings.Repeat("a", seq)))
	}
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return fullSnap("call-1", 9, 1, blocks...), nil
	}
	m, host, _ := inspectorModel(t, script, "call-1")
	cmd := m.openSubagentPreview("call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	v := m.targetView()
	if !v.ready || len(v.order) != 20 {
		t.Fatalf("commit view ready=%v order=%d", v.ready, len(v.order))
	}
	probe := &storeProbe{}
	v.store.probe = probe
	known := v.knownVersions()
	if len(known) != agentcore.SubAgentTranscriptKnownMax {
		t.Fatalf("Known len = %d, want %d", len(known), agentcore.SubAgentTranscriptKnownMax)
	}
	for i, kv := range known {
		wantSeq := 20 - agentcore.SubAgentTranscriptKnownMax + 1 + i
		if kv.Seq != wantSeq || kv.Rev != 9 || kv.TextLen != wantSeq {
			t.Fatalf("Known[%d] = %+v, want seq %d rev 9 textLen %d", i, kv, wantSeq, wantSeq)
		}
	}
	if probe.gets != 0 {
		t.Fatalf("knownVersions read block bodies: gets=%d, want 0", probe.gets)
	}
	// The poll query uses the same tail and still reads no body.
	q := m.pollQuery(v)
	if len(q.Known) != len(known) {
		t.Fatalf("pollQuery Known len = %d", len(q.Known))
	}
	if probe.gets != 0 {
		t.Fatalf("pollQuery read block bodies: gets=%d, want 0", probe.gets)
	}
	cmd = m.issuePoll(time.Now())
	_ = transcriptMsgFromCmd(t, cmd)
	call := host.lastCall()
	if call.q.Rev != 9 || call.q.Instance != 1 || len(call.q.Known) != len(known) {
		t.Fatalf("poll query = %+v", call.q)
	}
	if probe.gets != 0 {
		t.Fatalf("issuing the poll read block bodies: gets=%d, want 0", probe.gets)
	}
}

// ---------------------------------------------------------------------------
// 5. Unchanged
// ---------------------------------------------------------------------------

func TestInspectorUnchangedPollDoesZeroBodyReads(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return fullSnap("call-1", 5, 2, textBlock(1, 5, "one"), textBlock(2, 5, "two")), nil
	}
	m, host, _ := inspectorModel(t, script, "call-1")
	cmd := m.openSubagentPreview("call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	v := m.targetView()
	if !v.ready {
		t.Fatal("fixture not committed")
	}
	probe := &storeProbe{}
	v.store.probe = probe
	metaBefore := v.meta
	orderBefore := append([]int(nil), v.order...)

	match := fullSnap("call-1", 5, 2)
	unchanged := unchangedSnap(match)
	host.setScript(func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		if c.q.Rev != 5 || c.q.Instance != 2 || len(c.q.Known) != 2 {
			t.Errorf("Unchanged poll query = %+v, want rev 5 instance 2 known 2", c.q)
		}
		return unchanged, nil
	})
	cmd = m.issuePoll(time.Now())
	m, next := transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	if next != nil {
		t.Fatalf("Unchanged poll scheduled %T", next)
	}
	if probe.gets != 0 {
		t.Fatalf("Unchanged poll read %d block bodies, want 0", probe.gets)
	}
	if !v.ready || v.rev != 5 || v.instance != 2 || v.resyncs != 0 {
		t.Fatalf("Unchanged poll changed view state: %+v", v)
	}
	if v.meta != metaBefore {
		t.Fatalf("Unchanged poll changed meta: %+v -> %+v", metaBefore, v.meta)
	}
	if !reflect.DeepEqual(v.order, orderBefore) {
		t.Fatalf("Unchanged poll changed order: %v -> %v", orderBefore, v.order)
	}
	if m.inspector.errMsg != "" || m.inspector.retry != 0 || !m.inspector.starting.IsZero() {
		t.Fatalf("Unchanged poll left error state: %+v", m.inspector)
	}
	if !m.inspector.pinned {
		t.Fatal("Unchanged poll did not adopt the pinned flag")
	}
}

func TestInspectorUnexpectedUnchangedResyncs(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return fullSnap("call-1", 5, 2, textBlock(1, 5, "one")), nil
	}
	m, host, _ := inspectorModel(t, script, "call-1")
	cmd := m.openSubagentPreview("call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	host.setScript(func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		s := inspectorMetaSnap("call-1")
		s.Instance = 2
		s.Rev = 4 // wrong rev for Unchanged
		return unchangedSnap(s), nil
	})
	cmd = m.issuePoll(time.Now())
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	v := m.targetView()
	if v.ready || v.rev != 0 || v.instance != 0 || v.resyncs != 1 {
		t.Fatalf("unexpected Unchanged view = %+v", v)
	}
}

// ---------------------------------------------------------------------------
// 14. Known / omitted
// ---------------------------------------------------------------------------

func TestInspectorLocallyOmittedBlockIsNotKnownAndRecovers(t *testing.T) {
	big := strings.Repeat("x", viewMaxBlockBytes+1)
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return fullSnap("call-1", 3, 1, textBlock(1, 3, "visible"), textBlock(2, 3, big)), nil
	}
	m, host, _ := inspectorModel(t, script, "call-1")
	cmd := m.openSubagentPreview("call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	v := m.targetView()
	if !v.ready {
		t.Fatal("fixture not committed")
	}
	meta2, ok := v.store.Meta(2)
	if !ok || !meta2.omitted || meta2.bodyValid {
		t.Fatalf("oversize block meta = %+v ok=%v, want locally omitted", meta2, ok)
	}
	known := v.knownVersions()
	if len(known) != 1 || known[0].Seq != 1 {
		t.Fatalf("Known includes a locally omitted block: %+v", known)
	}

	// Five polls answering Unchanged keep the placeholder stable and never resync.
	unchanged := unchangedSnap(fullSnap("call-1", 3, 1))
	host.setScript(func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		if len(c.q.Known) != 1 || c.q.Known[0].Seq != 1 {
			t.Errorf("poll Known = %+v, want only seq 1", c.q.Known)
		}
		return unchanged, nil
	})
	for i := 0; i < 5; i++ {
		cmd := m.issuePoll(time.Now())
		m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
		if m.inspector.terminalErr != "" {
			t.Fatalf("poll %d terminal = %q", i, m.inspector.terminalErr)
		}
		v = m.targetView()
		if !v.ready || v.resyncs != 0 || v.rev != 3 {
			t.Fatalf("poll %d changed view: %+v", i, v)
		}
		blk, _ := v.store.Get(2)
		if !blk.Omitted || blk.OmittedReason != viewOmittedReason {
			t.Fatalf("poll %d placeholder changed: %+v", i, blk)
		}
		if blk.Text != "" {
			t.Fatalf("poll %d leaked omitted body %q", i, blk.Text)
		}
	}

	// The server's full replacement restores the body (a local omitted block is
	// replaced whatever the Start says, spec N-5).
	replacement := deltaSnap("call-1", 4, 1, agentcore.SubAgentTranscriptBlock{
		Seq: 2, Rev: 4, Kind: agentcore.SubAgentBlockText,
		Text: "restored", TextStart: 0, TextPresent: true, Done: true,
	})
	host.setScript(func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		return replacement, nil
	})
	cmd = m.issuePoll(time.Now())
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	v = m.targetView()
	if v.resyncs != 0 || !v.ready {
		t.Fatalf("replacement resynced: %+v", v)
	}
	meta2, _ = v.store.Meta(2)
	if meta2.omitted || !meta2.bodyValid {
		t.Fatalf("replacement meta = %+v, want valid body", meta2)
	}
	if blk, _ := v.store.Get(2); blk.Text != "restored" {
		t.Fatalf("restored block text = %q", blk.Text)
	}
	known = v.knownVersions()
	if len(known) != 2 || known[1].Seq != 2 || known[1].TextLen != len("restored") {
		t.Fatalf("Known after recovery = %+v", known)
	}
}

// ---------------------------------------------------------------------------
// 6. Final pull & freeze
// ---------------------------------------------------------------------------

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// committedFullscreenFixture commits call-1 at rev 10 / instance 2 and returns
// the model in preview mode. extra answers every host call after the first.
func committedFullscreenFixture(t *testing.T, extra inspectorScript) (Model, *inspectorHost, string) {
	t.Helper()
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		if i == 0 {
			return fullSnap("call-1", 10, 2, textBlock(1, 10, "one"), textBlock(2, 10, "two")), nil
		}
		if extra != nil {
			return extra(ctx, i, c)
		}
		return fullSnap("call-1", 10, 2, textBlock(1, 10, "one"), textBlock(2, 10, "two")), nil
	}
	m, host, spool := inspectorModel(t, script, "call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("call-1")))
	if v := m.targetView(); v == nil || !v.ready || v.rev != 10 || v.instance != 2 {
		t.Fatalf("fullscreen fixture commit = %+v", v)
	}
	return m, host, spool
}

func TestInspectorRetireFullscreenCancelsPollAndIssuesFinal(t *testing.T) {
	pollStarted := make(chan struct{})
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		switch i {
		case 0:
			return fullSnap("call-1", 10, 2, textBlock(1, 10, "one"), textBlock(2, 10, "two")), nil
		case 1:
			close(pollStarted)
			<-ctx.Done()
			return agentcore.SubAgentTranscriptSnapshot{}, ctx.Err()
		default:
			s := deltaSnap("call-1", 11, 2, textBlock(2, 11, "final-two"))
			s.Done = true
			return s, nil
		}
	}
	m, host, spool := inspectorModel(t, script, "call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("call-1")))
	watchID := m.inspector.watchID

	pollCmd := m.issuePoll(time.Now())
	pollPin := m.inspector.pinSeq
	pollRes := make(chan subagentTranscriptMsg, 1)
	go func() { pollRes <- transcriptMsgFromCmd(t, pollCmd) }()
	select {
	case <-pollStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("poll never reached the host")
	}
	pollCtx := host.lastCall().ctx

	// Entering fullscreen while the poll is in flight keeps the request.
	if cmd := m.enterInspectorFullscreen(); cmd != nil {
		t.Fatalf("entering fullscreen with an in-flight poll returned %T", cmd)
	}
	if m.inspector.mode != inspectorFullscreen || m.inspector.current == nil {
		t.Fatalf("fullscreen transition state = %+v", m.inspector)
	}

	finalCmd := m.onSubagentRetired("call-1", retireObserved)
	if !m.inspector.ended || !m.inspector.finalPending || m.inspector.finalAt.IsZero() {
		t.Fatalf("retire did not enter final pull: %+v", m.inspector)
	}
	if m.inspector.current == nil || m.inspector.current.kind != transcriptFinal {
		t.Fatalf("current after retire = %+v, want final", m.inspector.current)
	}
	select {
	case <-pollCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("retire did not cancel the in-flight poll context")
	}
	var pollMsg subagentTranscriptMsg
	select {
	case pollMsg = <-pollRes:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked poll did not return after cancel")
	}
	if !errors.Is(pollMsg.err, context.Canceled) {
		t.Fatalf("cancelled poll err = %v", pollMsg.err)
	}
	if finalCmd == nil {
		t.Fatal("retire did not return the final pull command")
	}
	finalMsg := transcriptMsgFromCmd(t, finalCmd)
	call := host.lastCall()
	if call.targetID != "call-1" || call.q.Release || !call.q.Pin {
		t.Fatalf("final pull = target %q query %+v", call.targetID, call.q)
	}
	if call.q.WatchID != watchID || call.q.PinSeq != pollPin+1 {
		t.Fatalf("final pull watch=%q pinSeq=%d, want %q/%d", call.q.WatchID, call.q.PinSeq, watchID, pollPin+1)
	}
	if call.q.Cursor != "" || call.q.Rev != 10 || call.q.Instance != 2 || len(call.q.Known) != 2 || call.q.PageBytes != 0 {
		t.Fatalf("final pull query = %+v, want rev10 instance2 known2 no cursor", call.q)
	}
	if !call.hasDeadline {
		t.Fatal("final pull context carries no deadline")
	}
	if diff := absDuration(call.deadline.Sub(m.inspector.finalAt)); diff > 250*time.Millisecond {
		t.Fatalf("final deadline %v != finalAt %v (diff %v)", call.deadline, m.inspector.finalAt, diff)
	}

	m, next := transcriptStep(t, m, finalMsg)
	if next != nil {
		t.Fatalf("final answer scheduled %T", next)
	}
	if !m.inspector.frozen || !m.inspector.ended || m.inspector.finalPending || m.inspector.incomplete != "" {
		t.Fatalf("final freeze state = %+v", m.inspector)
	}
	v := m.targetView()
	if v.rev != 11 || v.instance != 2 {
		t.Fatalf("final delta not merged: rev=%d instance=%d", v.rev, v.instance)
	}
	if blk, _ := v.store.Get(1); blk.Text != "one" {
		t.Fatalf("final delta dropped unchanged block 1: %q", blk.Text)
	}
	if blk, _ := v.store.Get(2); blk.Text != "final-two" {
		t.Fatalf("final delta block 2 = %q", blk.Text)
	}
	if m.inspectorNeedsClock() {
		t.Fatal("frozen inspector still needs the frame clock")
	}
	if cmd := m.inspectorSchedule(); cmd != nil {
		t.Fatalf("frozen inspector scheduled %T", cmd)
	}
	if host.callCount() != 3 {
		t.Fatalf("host calls = %d, want 3 (initial, cancelled poll, final)", host.callCount())
	}
	assertSpoolEmpty(t, spool)
}

func TestInspectorHungFinalPastDeadlineFreezesIncomplete(t *testing.T) {
	finalStarted := make(chan struct{})
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		if i == 0 {
			return fullSnap("call-1", 10, 2, textBlock(1, 10, "body")), nil
		}
		close(finalStarted)
		<-ctx.Done()
		return agentcore.SubAgentTranscriptSnapshot{}, ctx.Err()
	}
	m, host, _ := inspectorModel(t, script, "call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("call-1")))
	_ = m.enterInspectorFullscreen()
	finalCmd := m.onSubagentRetired("call-1", retireObserved)
	finalRes := make(chan subagentTranscriptMsg, 1)
	go func() { finalRes <- transcriptMsgFromCmd(t, finalCmd) }()
	select {
	case <-finalStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("final request never reached the host")
	}
	finalCtx := host.lastCall().ctx

	// The hung final overshoots its finalAt deadline: the next tick cancels it
	// and freezes with the honest incomplete note.
	m.inspector.finalAt = time.Now().Add(-time.Second)
	if cmd := m.inspectorSchedule(); cmd != nil {
		t.Fatalf("expired hung final scheduled %T", cmd)
	}
	if !m.inspector.frozen || !m.inspector.ended || m.inspector.finalPending {
		t.Fatalf("hung final freeze state = %+v", m.inspector)
	}
	if m.inspector.incomplete != "超时" {
		t.Fatalf("incomplete reason = %q, want 超时", m.inspector.incomplete)
	}
	if m.inspector.current != nil {
		t.Fatal("hung final request was not cancelled")
	}
	select {
	case <-finalCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("freeze did not cancel the hung final context")
	}
	select {
	case msg := <-finalRes:
		if !errors.Is(msg.err, context.Canceled) {
			t.Fatalf("hung final err = %v", msg.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hung final command did not return")
	}
	if got, want := m.inspectorHeaderStatus(), "已结束（最终内容可能不完整：超时）"; got != want {
		t.Fatalf("header status = %q, want %q", got, want)
	}
	if frame := stripANSI(m.renderFullscreenInspector(80, 20)); !strings.Contains(frame, "最终内容可能不完整：超时") {
		t.Fatalf("fullscreen frame lacks the incomplete note:\n%s", frame)
	}
	if m.inspectorNeedsClock() {
		t.Fatal("frozen incomplete inspector still needs the frame clock")
	}
}

func TestInspectorFinalTimeoutUsesFinalAtWindow(t *testing.T) {
	m := newBareModel(Options{})
	base := time.Now()

	m.inspector.finalAt = base.Add(100 * time.Millisecond)
	if d := m.inspectorFinalTimeout(); d <= 0 || d > 150*time.Millisecond {
		t.Fatalf("final timeout with finalAt +100ms = %v, want ~100ms (not 10s)", d)
	}
	m.inspector.finalAt = base.Add(transcriptFinalTimeout + 10*time.Second)
	if d := m.inspectorFinalTimeout(); d != transcriptFinalTimeout {
		t.Fatalf("final timeout with far finalAt = %v, want %v", d, transcriptFinalTimeout)
	}
	m.inspector.finalAt = base.Add(-time.Second)
	if d := m.inspectorFinalTimeout(); d != 0 {
		t.Fatalf("final timeout with past finalAt = %v, want 0", d)
	}

	// The issued request context carries the same min(10s, until finalAt) bound.
	fx, host, _ := inspectorModel(t, nil, "call-1")
	fx.ensureSubagentWatchID()
	fx.inspector.mode = inspectorFullscreen
	fx.inspector.targetID = "call-1"
	fx.ensureInspectorView("call-1")
	fx.inspector.finalPending = true
	fx.inspector.finalAt = time.Now().Add(100 * time.Millisecond)
	cmd := fx.issueFinal(time.Now())
	if cmd == nil {
		t.Fatal("issueFinal with a 100ms window returned nil")
	}
	_ = transcriptMsgFromCmd(t, cmd)
	call := host.lastCall()
	if !call.hasDeadline {
		t.Fatal("issued final has no deadline")
	}
	if left := time.Until(call.deadline); left <= 0 || left > 150*time.Millisecond {
		t.Fatalf("issued final deadline left = %v, want ~100ms", left)
	}

	fx.inspector.finalAt = time.Now().Add(time.Hour)
	cmd = fx.issueFinal(time.Now())
	if cmd == nil {
		t.Fatal("issueFinal with a far finalAt returned nil")
	}
	_ = transcriptMsgFromCmd(t, cmd)
	call = host.lastCall()
	if left := time.Until(call.deadline); left <= 9*time.Second || left > transcriptFinalTimeout {
		t.Fatalf("far final deadline left = %v, want %v cap", left, transcriptFinalTimeout)
	}
}

func TestInspectorExpiredFinalDeadlineFreezesWithoutRequest(t *testing.T) {
	m, host, _ := inspectorModel(t, nil, "call-1")
	m.ensureSubagentWatchID()
	m.inspector.mode = inspectorFullscreen
	m.inspector.targetID = "call-1"
	m.ensureInspectorView("call-1")
	m.inspector.finalPending = true
	m.inspector.finalAt = time.Now().Add(-time.Second)
	before := host.callCount()
	if cmd := m.inspectorSchedule(); cmd != nil {
		t.Fatalf("expired final deadline scheduled %T", cmd)
	}
	if host.callCount() != before {
		t.Fatal("expired final deadline still issued a request")
	}
	if !m.inspector.frozen || !m.inspector.ended || m.inspector.finalPending || m.inspector.incomplete != "超时" {
		t.Fatalf("state = %+v, want frozen/ended/incomplete without finalPending", m.inspector)
	}
}

func TestInspectorFrozenStopsClockTabSwitchesAndEscReleases(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		switch i {
		case 0:
			return fullSnap("a", 5, 1, textBlock(1, 5, "a-live")), nil
		case 1:
			s := fullSnap("a", 6, 1, textBlock(1, 6, "a-final"))
			s.Done = true
			return s, nil
		default:
			return fullSnap(c.targetID, 7, 2, textBlock(1, 7, "x-"+c.targetID)), nil
		}
	}
	m, host, spool := inspectorModel(t, script, "a", "b")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("a")))
	watchID := m.inspector.watchID
	enterCmd := m.enterInspectorFullscreen()
	if enterCmd == nil {
		t.Fatal("entering fullscreen on a live ready target issued no poll")
	}
	msgs := collectCmdMsgs(t, enterCmd)
	var resp subagentTranscriptMsg
	found := false
	for _, msg := range msgs {
		if tm, ok := msg.(subagentTranscriptMsg); ok {
			resp, found = tm, true
		}
	}
	if !found {
		t.Fatalf("fullscreen entry poll produced no transcript message: %#v", msgs)
	}
	m, _ = transcriptStep(t, m, resp)
	if !m.inspector.frozen || !m.inspector.ended {
		t.Fatalf("Done in fullscreen did not freeze: %+v", m.inspector)
	}
	if m.inspectorNeedsClock() {
		t.Fatal("frozen fullscreen still requires the frame clock")
	}
	pinBeforeTab := m.inspector.pinSeq

	model, tabCmd, handled := m.handleInspectorFullscreenKey(keyPress("tab"))
	if !handled {
		t.Fatal("Tab was not handled in fullscreen")
	}
	m = model.(Model)
	if m.inspector.targetID != "b" || m.inspector.mode != inspectorFullscreen {
		t.Fatalf("Tab target=%q mode=%v, want b/fullscreen", m.inspector.targetID, m.inspector.mode)
	}
	if m.inspector.watchID != watchID {
		t.Fatalf("Tab changed the watch identity: %q -> %q", watchID, m.inspector.watchID)
	}
	if m.inspector.pinSeq != pinBeforeTab+1 {
		t.Fatalf("Tab pinSeq = %d, want %d", m.inspector.pinSeq, pinBeforeTab+1)
	}
	msgB := transcriptMsgFromCmd(t, tabCmd)
	callB := host.lastCall()
	if callB.targetID != "b" || callB.q.WatchID != watchID || callB.q.PinSeq != pinBeforeTab+1 {
		t.Fatalf("Tab request = target %q %+v", callB.targetID, callB.q)
	}
	if callB.q.Rev != 0 || callB.q.Instance != 0 || callB.q.Cursor != "" {
		t.Fatalf("first request for b = %+v, want full sync", callB.q)
	}
	m, _ = transcriptStep(t, m, msgB)
	if v := m.targetView(); v == nil || !v.ready || v.rev != 7 || v.instance != 2 {
		t.Fatalf("b view = %+v", v)
	}

	shiftTab := tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}
	model, backCmd, handled := m.handleInspectorFullscreenKey(shiftTab)
	if !handled {
		t.Fatal("Shift+Tab was not handled in fullscreen")
	}
	m = model.(Model)
	if m.inspector.targetID != "a" || m.inspector.watchID != watchID {
		t.Fatalf("Shift+Tab target=%q watch=%q", m.inspector.targetID, m.inspector.watchID)
	}
	msgA := transcriptMsgFromCmd(t, backCmd)
	callA := host.lastCall()
	if callA.targetID != "a" || callA.q.WatchID != watchID || callA.q.PinSeq != pinBeforeTab+2 {
		t.Fatalf("Shift+Tab request = target %q %+v", callA.targetID, callA.q)
	}
	// Returning to the cached target re-syncs from its committed version rather
	// than Rev=0.
	if callA.q.Rev != 6 || callA.q.Instance != 1 || len(callA.q.Known) != 1 {
		t.Fatalf("cached target poll = %+v, want Rev=6 Instance=1 Known=1", callA.q)
	}
	m, _ = transcriptStep(t, m, msgA)

	// An ended fullscreen target closes on Esc and delivers exactly one Release.
	m.inspector.frozen = true
	m.inspector.ended = true
	pinBeforeEsc := m.inspector.pinSeq
	model, escCmd, handled := m.handleInspectorFullscreenKey(keyPress("esc"))
	if !handled {
		t.Fatal("Esc on an ended fullscreen target was not handled")
	}
	m = model.(Model)
	if m.inspector.mode != inspectorNone || m.inspector.targetID != "" {
		t.Fatalf("Esc left mode=%v target=%q", m.inspector.mode, m.inspector.targetID)
	}
	expectedPin := pinBeforeEsc + 1
	if m.inspector.pinSeq != expectedPin {
		t.Fatalf("close pinSeq = %d, want %d", m.inspector.pinSeq, expectedPin)
	}
	_ = execCmdTree(escCmd, 400*time.Millisecond)
	rels := host.releaseCalls()
	if len(rels) != 1 {
		t.Fatalf("Esc releases = %d, want 1", len(rels))
	}
	rel := rels[0]
	if rel.sessionID != "sess-A" || rel.targetID != "a" || !rel.q.Release || rel.q.Pin ||
		rel.q.WatchID != watchID || rel.q.PinSeq != expectedPin {
		t.Fatalf("Esc Release = session %q target %q query %+v (want pinSeq %d)", rel.sessionID, rel.targetID, rel.q, expectedPin)
	}
	assertSpoolEmpty(t, spool)
}

func TestInspectorPreviewRetireAutoClosesWithRelease(t *testing.T) {
	m, host, spool := inspectorModel(t, nil, "call-1")
	cmd := m.openSubagentPreview("call-1")
	watchID := m.inspector.watchID
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))

	relCmd := m.onSubagentRetired("call-1", retireObserved)
	if relCmd == nil {
		t.Fatal("preview retirement returned no Release command")
	}
	if m.inspector.mode != inspectorNone || m.inspector.targetID != "" {
		t.Fatalf("preview retirement left mode=%v target=%q", m.inspector.mode, m.inspector.targetID)
	}
	if m.subagents.active() != 0 {
		t.Fatalf("row survived retirement: %v", m.subagents.order)
	}
	if _, tombstoned := m.subagents.retired["call-1"]; !tombstoned {
		t.Fatal("observed retirement did not tombstone the id")
	}
	expectedPin := m.inspector.pinSeq
	_ = execCmdTree(relCmd, 400*time.Millisecond)
	rels := host.releaseCalls()
	if len(rels) != 1 {
		t.Fatalf("retire auto-close releases = %d, want 1", len(rels))
	}
	rel := rels[0]
	if rel.sessionID != "sess-A" || rel.targetID != "call-1" || !rel.q.Release || rel.q.Pin ||
		rel.q.WatchID != watchID || rel.q.PinSeq != expectedPin {
		t.Fatalf("retire Release = session %q target %q query %+v", rel.sessionID, rel.targetID, rel.q)
	}
	assertSpoolEmpty(t, spool)
}

func TestInspectorFinalUnchangedDoneFreezesImmediately(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		if i == 0 {
			return fullSnap("call-1", 6, 2, textBlock(1, 6, "ready")), nil
		}
		s := inspectorMetaSnap("call-1")
		s.Instance = 2
		s.Rev = 6
		s.Done = true
		return unchangedSnap(s), nil
	}
	m, host, _ := inspectorModel(t, script, "call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("call-1")))
	_ = m.enterInspectorFullscreen()
	finalCmd := m.onSubagentRetired("call-1", retireObserved)
	finalMsg := transcriptMsgFromCmd(t, finalCmd)
	if !finalMsg.snap.Unchanged || !finalMsg.snap.Done {
		t.Fatalf("scripted final response = %+v", finalMsg.snap)
	}
	m, next := transcriptStep(t, m, finalMsg)
	if next != nil {
		t.Fatalf("Unchanged+Done final scheduled %T (no retry)", next)
	}
	if !m.inspector.frozen || !m.inspector.ended || m.inspector.finalPending {
		t.Fatalf("Unchanged+Done final state = %+v", m.inspector)
	}
	if m.inspector.incomplete != "" || m.inspector.errMsg != "" || m.inspector.retry != 0 {
		t.Fatalf("Unchanged+Done final notes = %+v", m.inspector)
	}
	if got := m.inspectorHeaderStatus(); got != "已结束" {
		t.Fatalf("header status = %q, want 已结束 with no incomplete note", got)
	}
	if cmd := m.inspectorSchedule(); cmd != nil {
		t.Fatalf("Unchanged+Done final scheduled a retry: %T", cmd)
	}
	if host.callCount() != 2 {
		t.Fatalf("host calls = %d, want 2 (no retry after Unchanged+Done)", host.callCount())
	}
	if v := m.targetView(); !v.ready || v.rev != 6 {
		t.Fatalf("final Unchanged lost committed content: %+v", v)
	}
	if m.inspectorNeedsClock() {
		t.Fatal("frozen Unchanged+Done still requires the frame clock")
	}
}

func TestInspectorFinalUnchangedNotDoneKeepsFinalPending(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		if i == 0 {
			return fullSnap("call-1", 6, 2, textBlock(1, 6, "ready")), nil
		}
		s := inspectorMetaSnap("call-1")
		s.Instance = 2
		s.Rev = 6
		s.Done = false
		return unchangedSnap(s), nil
	}
	m, host, _ := inspectorModel(t, script, "call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("call-1")))
	_ = m.enterInspectorFullscreen()
	finalCmd := m.onSubagentRetired("call-1", retireObserved)
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, finalCmd))
	if m.inspector.frozen || !m.inspector.finalPending || !m.inspector.ended {
		t.Fatalf("Unchanged+Done=false final state = %+v, want finalPending kept", m.inspector)
	}
	if wait := time.Until(m.inspector.nextTry); wait <= 0 || wait > time.Second {
		t.Fatalf("Unchanged+Done=false backoff = %v, want ~0.5s retry", wait)
	}
	if m.inspector.retry != 1 {
		t.Fatalf("retry = %d, want 1", m.inspector.retry)
	}
	// After the backoff it issues another final pull, not an ordinary poll.
	m.inspector.nextTry = time.Time{}
	retryCmd := m.inspectorSchedule()
	if retryCmd == nil {
		t.Fatal("finalPending did not retry the final pull")
	}
	_ = transcriptMsgFromCmd(t, retryCmd)
	call := host.lastCall()
	if !call.q.Pin || call.q.Rev != 6 || call.q.Instance != 2 || call.q.Cursor != "" {
		t.Fatalf("final retry query = %+v", call.q)
	}
	if host.callCount() != 3 {
		t.Fatalf("host calls = %d, want 3", host.callCount())
	}
}

// ---------------------------------------------------------------------------
// 7. Error matrix
// ---------------------------------------------------------------------------

func TestInspectorErrorMatrixTerminalAndPreservesContent(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantSub  string
		mustHave string
	}{
		{"forbidden", agenthost.ErrTranscriptForbidden, "无权限查看该子 agent 转录", ""},
		{"too large", agentcore.ErrTranscriptTooLarge, "转录片段超过协议帧上限", ""},
		{"invalid params", errors.New("jsonrpc error: invalid params (-32602)"), "转录请求无效", "(-32602)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, host, _ := committedFixture(t)
			host.setScript(func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
				if c.q.Release {
					return agentcore.SubAgentTranscriptSnapshot{}, nil
				}
				return agentcore.SubAgentTranscriptSnapshot{}, tc.err
			})
			cmd := m.issuePoll(time.Now())
			msg := transcriptMsgFromCmd(t, cmd)
			if msg.err == nil {
				t.Fatal("scripted error was not delivered")
			}
			m, next := transcriptStep(t, m, msg)
			if next != nil {
				t.Fatalf("terminal error scheduled %T", next)
			}
			if !strings.Contains(m.inspector.terminalErr, tc.wantSub) {
				t.Fatalf("terminalErr = %q, want %q", m.inspector.terminalErr, tc.wantSub)
			}
			if tc.mustHave != "" && !strings.Contains(m.inspector.terminalErr, tc.mustHave) {
				t.Fatalf("terminalErr = %q, want it to mention %q", m.inspector.terminalErr, tc.mustHave)
			}
			if !m.inspector.starting.IsZero() || m.inspector.retry != 0 || m.inspector.errMsg != "" {
				t.Fatalf("terminal state left retry fields: %+v", m.inspector)
			}
			if m.inspector.current != nil {
				t.Fatal("terminal error left an in-flight request")
			}
			v := m.targetView()
			if v == nil || !v.ready || v.rev != 1 {
				t.Fatalf("terminal error lost committed content: %+v", v)
			}
			if blk, ok := v.store.Get(1); !ok || blk.Text != "hello" {
				t.Fatalf("terminal error lost block: %+v ok=%v", blk, ok)
			}
			callsAtTerminal := host.callCount()
			if cmd := m.inspectorSchedule(); cmd != nil {
				t.Fatalf("terminal inspector scheduled %T", cmd)
			}
			if host.callCount() != callsAtTerminal {
				t.Fatal("terminal inspector issued another request")
			}
			// Sticky terminal: a later response/error never clears it.
			m, _ = transcriptStep(t, m, subagentTranscriptMsg{req: transcriptRequest{}, err: errors.New("late")})
			m, _ = transcriptStep(t, m, subagentTranscriptMsg{req: transcriptRequest{}, snap: fullSnap("call-1", 2, 1)})
			if !strings.Contains(m.inspector.terminalErr, tc.wantSub) {
				t.Fatalf("terminal error was cleared: %q", m.inspector.terminalErr)
			}
		})
	}
}

func TestInspectorRetryableBackoffLadderAndReset(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		switch i {
		case 0:
			return fullSnap("call-1", 1, 1, textBlock(1, 1, "kept")), nil
		case 5:
			return fullSnap("call-1", 2, 1, textBlock(1, 2, "recovered")), nil
		default:
			return agentcore.SubAgentTranscriptSnapshot{}, errors.New("transport boom")
		}
	}
	m, host, _ := inspectorModel(t, script, "call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("call-1")))
	v := m.targetView()
	if !v.ready || v.rev != 1 || m.inspector.retry != 0 {
		t.Fatalf("fixture state = %+v retry=%d", v, m.inspector.retry)
	}

	// Ladder: 0.5s, 1s, 2s, 2s (capped).
	ladder := []struct {
		min, max time.Duration
		retry    int
	}{
		{300 * time.Millisecond, 700 * time.Millisecond, 1},
		{800 * time.Millisecond, 1200 * time.Millisecond, 2},
		{1700 * time.Millisecond, 2200 * time.Millisecond, 2},
		{1700 * time.Millisecond, 2200 * time.Millisecond, 2},
	}
	for i, want := range ladder {
		m.inspector.nextTry = time.Time{}
		cmd := m.inspectorSchedule()
		if cmd == nil {
			t.Fatalf("ladder step %d: no poll scheduled", i+1)
		}
		msg := transcriptMsgFromCmd(t, cmd)
		if msg.err == nil {
			t.Fatalf("ladder step %d: expected an error", i+1)
		}
		var next tea.Cmd
		m, next = transcriptStep(t, m, msg)
		if next != nil {
			t.Fatalf("ladder step %d: retryable error scheduled %T", i+1, next)
		}
		if m.inspector.terminalErr != "" {
			t.Fatalf("ladder step %d: retryable error became terminal %q", i+1, m.inspector.terminalErr)
		}
		if !strings.Contains(m.inspector.errMsg, "获取失败") || !strings.Contains(m.inspector.errMsg, "重试中") {
			t.Fatalf("ladder step %d: errMsg = %q", i+1, m.inspector.errMsg)
		}
		if !m.inspector.starting.IsZero() {
			t.Fatalf("ladder step %d: retrying error left starting set", i+1)
		}
		if m.inspector.retry != want.retry {
			t.Fatalf("ladder step %d: retry = %d, want %d", i+1, m.inspector.retry, want.retry)
		}
		wait := time.Until(m.inspector.nextTry)
		if wait < want.min || wait > want.max {
			t.Fatalf("ladder step %d: next retry in %v, want [%v, %v]", i+1, wait, want.min, want.max)
		}
		if got := m.targetView(); !got.ready || got.rev != 1 {
			t.Fatalf("ladder step %d: retrying error lost content: %+v", i+1, got)
		}
		if blk, _ := m.targetView().store.Get(1); blk.Text != "kept" {
			t.Fatalf("ladder step %d: block content = %q", i+1, blk.Text)
		}
		// While the backoff window is open the scheduler must not issue a request.
		if i == 0 {
			calls := host.callCount()
			if cmd := m.inspectorSchedule(); cmd != nil {
				t.Fatalf("scheduler ignored the retry backoff: %T", cmd)
			}
			if host.callCount() != calls {
				t.Fatal("scheduler issued during the backoff window")
			}
		}
	}

	// Success clears the ladder.
	m.inspector.nextTry = time.Time{}
	cmd := m.inspectorSchedule()
	if cmd == nil {
		t.Fatal("success poll not scheduled")
	}
	msg := transcriptMsgFromCmd(t, cmd)
	if msg.err != nil {
		t.Fatalf("success poll err = %v", msg.err)
	}
	m, _ = transcriptStep(t, m, msg)
	if m.inspector.retry != 0 || m.inspector.errMsg != "" || !m.inspector.starting.IsZero() {
		t.Fatalf("success did not clear retry state: %+v", m.inspector)
	}
	if got := m.targetView(); !got.ready || got.rev != 2 {
		t.Fatalf("successful poll view = %+v", got)
	}
}

func TestInspectorNotFoundStartupGraceRetriesThenTerminalAndLateRegistration(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		if i <= 1 {
			return agentcore.SubAgentTranscriptSnapshot{}, agentcore.ErrNoSuchSubAgent
		}
		return fullSnap("call-1", 4, 1, textBlock(1, 4, "late")), nil
	}
	m, host, _ := inspectorModel(t, script, "call-1")
	cmd := m.openSubagentPreview("call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))

	// First NOT_FOUND inside the startup grace: placeholder kept, backoff set.
	if m.inspector.terminalErr != "" {
		t.Fatalf("NOT_FOUND inside grace went terminal: %q", m.inspector.terminalErr)
	}
	if m.inspector.starting.IsZero() {
		t.Fatal("NOT_FOUND inside grace did not record the grace start")
	}
	firstStarting := m.inspector.starting
	if m.inspector.errMsg != "" {
		t.Fatalf("NOT_FOUND inside grace set an error message: %q", m.inspector.errMsg)
	}
	if m.inspector.retry != 1 {
		t.Fatalf("retry after first NOT_FOUND = %d, want 1", m.inspector.retry)
	}
	if wait := time.Until(m.inspector.nextTry); wait <= 0 || wait > time.Second {
		t.Fatalf("NOT_FOUND backoff = %v, want ~0.5s", wait)
	}
	if m.subagents.active() != 1 || m.subagents.byID["call-1"] == nil {
		t.Fatal("NOT_FOUND inside grace removed the starting row")
	}
	if m.inspector.mode != inspectorPreview {
		t.Fatalf("NOT_FOUND inside grace changed mode to %v", m.inspector.mode)
	}
	// Backoff respected.
	calls := host.callCount()
	if cmd := m.inspectorSchedule(); cmd != nil {
		t.Fatalf("NOT_FOUND grace ignored backoff: %T", cmd)
	}
	if host.callCount() != calls {
		t.Fatal("NOT_FOUND grace issued during backoff")
	}

	// Second retry inside the grace keeps the original grace window.
	m.inspector.nextTry = time.Time{}
	cmd2 := m.inspectorSchedule()
	if cmd2 == nil {
		t.Fatal("no retry scheduled inside startup grace")
	}
	msg2 := transcriptMsgFromCmd(t, cmd2)
	if !errors.Is(msg2.err, agentcore.ErrNoSuchSubAgent) {
		t.Fatalf("second retry err = %v", msg2.err)
	}
	m, _ = transcriptStep(t, m, msg2)
	if !m.inspector.starting.Equal(firstStarting) {
		t.Fatalf("NOT_FOUND retry moved the grace start: %v -> %v", firstStarting, m.inspector.starting)
	}
	if m.inspector.terminalErr != "" {
		t.Fatalf("second NOT_FOUND inside grace went terminal: %q", m.inspector.terminalErr)
	}

	// Grace expiry is handled by the frame tick: terminal and starting cleared,
	// without issuing another request.
	m.inspector.starting = time.Now().Add(-startupGrace - time.Millisecond)
	m.inspector.nextTry = time.Time{}
	before := host.callCount()
	if cmd := m.inspectorSchedule(); cmd != nil {
		t.Fatalf("expired startup grace scheduled %T", cmd)
	}
	if host.callCount() != before {
		t.Fatal("expired startup grace issued a request")
	}
	if m.inspector.terminalErr != subagentNotRegisteredMsg {
		t.Fatalf("terminalErr = %q, want %q", m.inspector.terminalErr, subagentNotRegisteredMsg)
	}
	if !m.inspector.starting.IsZero() || m.inspector.retry != 0 {
		t.Fatalf("grace expiry left state: %+v", m.inspector)
	}
	if m.inspector.mode != inspectorPreview || m.subagents.active() != 1 {
		t.Fatal("grace expiry closed the preview or dropped the row")
	}

	// Late registration clears the terminal and resumes polling.
	m = apply(t, m, subagentProgressMsg{id: "call-1", activity: "Thinking"})
	if m.inspector.terminalErr != "" {
		t.Fatalf("late registration did not clear terminalErr: %q", m.inspector.terminalErr)
	}
	if !m.inspector.starting.IsZero() {
		t.Fatal("late registration left starting set")
	}
	cmd3 := m.inspectorSchedule()
	if cmd3 == nil {
		t.Fatal("late registration did not resume polling")
	}
	msg3 := transcriptMsgFromCmd(t, cmd3)
	if msg3.err != nil {
		t.Fatalf("poll after late registration err = %v", msg3.err)
	}
	call := host.lastCall()
	if call.q.Rev != 0 || call.q.Instance != 0 || len(call.q.Known) != 0 || call.q.Cursor != "" || !call.q.Pin {
		t.Fatalf("poll after late registration = %+v", call.q)
	}
	m, _ = transcriptStep(t, m, msg3)
	if v := m.targetView(); !v.ready || v.rev != 4 {
		t.Fatalf("late registration poll view = %+v", v)
	}
	if m.inspector.ended || m.inspector.frozen || m.inspector.finalPending {
		t.Fatalf("late registration marked the view ended: %+v", m.inspector)
	}
}

func TestInspectorUnsupportedOneShotTerminalAndSessionReset(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return agentcore.SubAgentTranscriptSnapshot{}, agenthost.ErrTranscriptUnsupported
	}
	m, host, _ := inspectorModel(t, script, "call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("call-1")))
	if m.inspector.terminalErr != "远端不支持子 agent 转录查询" || !m.inspector.unsupported {
		t.Fatalf("unsupported state = %+v", m.inspector)
	}
	if !m.inspector.starting.IsZero() || m.inspector.retry != 0 {
		t.Fatalf("unsupported left retry state: %+v", m.inspector)
	}
	if cmd := m.inspectorSchedule(); cmd != nil {
		t.Fatalf("unsupported inspector scheduled %T", cmd)
	}
	if host.callCount() != 1 {
		t.Fatalf("host calls after unsupported = %d, want 1 (one probe only)", host.callCount())
	}
	// Sticky within the session.
	m, _ = transcriptStep(t, m, subagentTranscriptMsg{req: transcriptRequest{}, err: errors.New("late")})
	if !m.inspector.unsupported || m.inspector.terminalErr != "远端不支持子 agent 转录查询" {
		t.Fatalf("unsupported terminal was cleared: %+v", m.inspector)
	}

	oldGen := m.inspector.sessionGen
	oldWatch := m.inspector.watchID
	oldPin := m.inspector.pinSeq
	res := agenthost.SessionResult{}
	res.View.Snapshot.Session.ID = "sess-B"
	m2, relCmd := m.swapToSession("sess-A", res)
	if m2.inspector.sessionGen != oldGen+1 {
		t.Fatalf("sessionGen after swap = %d, want %d", m2.inspector.sessionGen, oldGen+1)
	}
	if m2.inspector.unsupported || m2.inspector.terminalErr != "" || m2.inspector.mode != inspectorNone || m2.inspector.watchID != "" {
		t.Fatalf("swap did not reset unsupported state: %+v", m2.inspector)
	}
	if relCmd == nil {
		t.Fatal("swap of an open inspector returned no Release command")
	}
	_ = execCmdTree(relCmd, 400*time.Millisecond)
	rels := host.releaseCalls()
	if len(rels) != 1 {
		t.Fatalf("swap releases = %d, want 1", len(rels))
	}
	rel := rels[0]
	if rel.sessionID != "sess-A" || rel.targetID != "call-1" || !rel.q.Release || rel.q.Pin ||
		rel.q.WatchID != oldWatch || rel.q.PinSeq != oldPin+1 {
		t.Fatalf("swap Release = session %q target %q query %+v (want pinSeq %d)", rel.sessionID, rel.targetID, rel.q, oldPin+1)
	}
	// The new session gets a fresh watch identity and can poll again.
	host.setScript(func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return fullSnap(c.targetID, 1, 1, textBlock(1, 1, "fresh")), nil
	})
	m2.subagents.add("call-2", "fresh child", time.Now())
	cmd := m2.openSubagentPreview("call-2")
	newWatch := m2.inspector.watchID
	if newWatch == "" || newWatch == oldWatch {
		t.Fatalf("new session watchID = %q (old %q), want a fresh identity", newWatch, oldWatch)
	}
	m2, _ = transcriptStep(t, m2, transcriptMsgFromCmd(t, cmd))
	if m2.inspector.terminalErr != "" || m2.inspector.unsupported {
		t.Fatalf("fresh session inherited the unsupported terminal: %+v", m2.inspector)
	}
	if v := m2.targetView(); v == nil || !v.ready || v.rev != 1 {
		t.Fatalf("fresh session view = %+v", v)
	}
}

func TestInspectorNotFoundAbsentTargetBehavior(t *testing.T) {
	t.Run("preview closes and releases", func(t *testing.T) {
		m, host, spool := inspectorModel(t, nil, "call-1")
		m.ensureSubagentWatchID()
		m.inspector.mode = inspectorPreview
		m.inspector.targetID = "call-1"
		m.ensureInspectorView("call-1")
		m.subagents.detachRow("call-1", false)
		host.setScript(func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
			if c.q.Release {
				return agentcore.SubAgentTranscriptSnapshot{}, nil
			}
			return agentcore.SubAgentTranscriptSnapshot{}, agentcore.ErrNoSuchSubAgent
		})
		cmd := m.issuePoll(time.Now())
		m, relCmd := transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
		if relCmd == nil {
			t.Fatal("preview of an absent target returned no Release command")
		}
		if m.inspector.mode != inspectorNone || m.inspector.targetID != "" {
			t.Fatalf("preview of an absent target left state: %+v", m.inspector)
		}
		if len(host.releaseCalls()) != 0 {
			t.Fatal("constructing the Release command already sent it")
		}
		_ = execCmdTree(relCmd, 400*time.Millisecond)
		rels := host.releaseCalls()
		if len(rels) != 1 || rels[0].targetID != "call-1" || !rels[0].q.Release {
			t.Fatalf("preview absent-target releases = %+v", rels)
		}
		assertSpoolEmpty(t, spool)
	})

	t.Run("fullscreen freezes incomplete", func(t *testing.T) {
		m, host, _ := inspectorModel(t, nil, "call-1")
		m.ensureSubagentWatchID()
		m.inspector.mode = inspectorFullscreen
		m.inspector.targetID = "call-1"
		m.ensureInspectorView("call-1")
		m.subagents.detachRow("call-1", false)
		host.setScript(func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
			if c.q.Release {
				return agentcore.SubAgentTranscriptSnapshot{}, nil
			}
			return agentcore.SubAgentTranscriptSnapshot{}, agentcore.ErrNoSuchSubAgent
		})
		cmd := m.issuePoll(time.Now())
		m, retCmd := transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
		if retCmd != nil {
			t.Fatalf("fullscreen absent target scheduled %T", retCmd)
		}
		if !m.inspector.frozen || !m.inspector.ended || m.inspector.finalPending {
			t.Fatalf("fullscreen absent target state = %+v", m.inspector)
		}
		if m.inspector.incomplete != "子 agent 已不可用" {
			t.Fatalf("incomplete reason = %q, want 子 agent 已不可用", m.inspector.incomplete)
		}
		if m.inspector.mode != inspectorFullscreen || m.inspector.targetID != "call-1" {
			t.Fatalf("fullscreen absent target closed the viewer: %+v", m.inspector)
		}
		if len(host.releaseCalls()) != 0 {
			t.Fatal("fullscreen absent target sent a Release")
		}
	})
}

func TestInspectorClosedErrorResetsWithoutRelease(t *testing.T) {
	m, host, spool := committedFixture(t)
	host.setScript(func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return agentcore.SubAgentTranscriptSnapshot{}, agenthost.ErrClosed
	})
	cmd := m.issuePoll(time.Now())
	m, next := transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	if next != nil {
		t.Fatalf("ErrClosed scheduled %T", next)
	}
	if m.inspector.mode != inspectorNone || m.inspector.targetID != "" || m.inspector.watchID != "" {
		t.Fatalf("ErrClosed did not reset the inspector: %+v", m.inspector)
	}
	if m.inspector.current != nil || len(m.inspector.views) != 0 || m.inspector.terminalErr != "" {
		t.Fatalf("ErrClosed left state: %+v", m.inspector)
	}
	if len(host.releaseCalls()) != 0 {
		t.Fatal("ErrClosed constructed a Release command despite the host being closed")
	}
	assertSpoolEmpty(t, spool)
}

func TestInspectorContextCanceledResponseIsDropped(t *testing.T) {
	m, host, _ := committedFixture(t)
	host.setScript(func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return agentcore.SubAgentTranscriptSnapshot{}, context.Canceled
	})
	cmd := m.issuePoll(time.Now())
	m, next := transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	if next != nil {
		t.Fatalf("context.Canceled scheduled %T", next)
	}
	if m.inspector.terminalErr != "" || m.inspector.errMsg != "" || m.inspector.retry != 0 {
		t.Fatalf("context.Canceled touched error state: %+v", m.inspector)
	}
	if !m.inspector.nextTry.IsZero() {
		t.Fatalf("context.Canceled set a retry time: %v", m.inspector.nextTry)
	}
	if m.inspector.current != nil {
		t.Fatal("context.Canceled left current set")
	}
	if v := m.targetView(); !v.ready || v.rev != 1 {
		t.Fatalf("context.Canceled lost committed content: %+v", v)
	}
}

// ---------------------------------------------------------------------------
// 8. Request races
// ---------------------------------------------------------------------------

func TestInspectorLateResponsesAfterCloseResetAndSwap(t *testing.T) {
	build := func(t *testing.T) (Model, *inspectorHost, subagentTranscriptMsg) {
		t.Helper()
		m, host, _ := inspectorModel(t, nil, "call-1")
		cmd := m.openSubagentPreview("call-1")
		msg := transcriptMsgFromCmd(t, cmd) // captured but never applied
		return m, host, msg
	}

	t.Run("close", func(t *testing.T) {
		m, _, msg := build(t)
		m.closeInspector(retireObserved)
		m2, next := transcriptStep(t, m, msg)
		if next != nil {
			t.Fatalf("late response after close scheduled %T", next)
		}
		if m2.inspector.mode != inspectorNone || m2.inspector.targetID != "" || m2.inspector.current != nil {
			t.Fatalf("late response after close touched state: %+v", m2.inspector)
		}
		if len(m2.inspector.views) != 0 {
			t.Fatalf("late response after close installed a view: %+v", m2.inspector.views)
		}
	})

	t.Run("reset", func(t *testing.T) {
		m, _, msg := build(t)
		m.resetSubagentInspector()
		m2, next := transcriptStep(t, m, msg)
		if next != nil {
			t.Fatalf("late response after reset scheduled %T", next)
		}
		if m2.inspector.mode != inspectorNone || m2.inspector.targetID != "" || m2.inspector.current != nil || m2.inspector.watchID != "" {
			t.Fatalf("late response after reset touched state: %+v", m2.inspector)
		}
		if len(m2.inspector.views) != 0 {
			t.Fatalf("late response after reset installed a view: %+v", m2.inspector.views)
		}
	})

	t.Run("session switch", func(t *testing.T) {
		m, _, msg := build(t)
		m2, _ := m.swapToSession("sess-A", agenthost.SessionResult{})
		m2, next := transcriptStep(t, m2, msg)
		if next != nil {
			t.Fatalf("late response after swap scheduled %T", next)
		}
		if m2.inspector.mode != inspectorNone || m2.inspector.targetID != "" || m2.inspector.current != nil {
			t.Fatalf("late response after swap touched state: %+v", m2.inspector)
		}
		if len(m2.inspector.views) != 0 {
			t.Fatalf("late response after swap installed a view: %+v", m2.inspector.views)
		}
	})

	t.Run("old targetGen dropped without clearing newer current", func(t *testing.T) {
		script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
			if c.q.Release {
				return agentcore.SubAgentTranscriptSnapshot{}, nil
			}
			return fullSnap(c.targetID, 1, 1, textBlock(1, 1, c.targetID)), nil
		}
		m, _, _ := inspectorModel(t, script, "a", "b")
		cmdA := m.openSubagentPreview("a")
		msgA := transcriptMsgFromCmd(t, cmdA)
		cmdB := m.switchInspectorTarget("b")
		msgB := transcriptMsgFromCmd(t, cmdB)
		m, next := transcriptStep(t, m, msgA)
		if next != nil {
			t.Fatalf("stale target response scheduled %T", next)
		}
		if m.inspector.current == nil || m.inspector.current.targetID != "b" {
			t.Fatalf("stale target response cleared the newer current: %+v", m.inspector.current)
		}
		if m.inspector.targetID != "b" {
			t.Fatalf("stale target response changed target: %q", m.inspector.targetID)
		}
		if va := m.inspector.views["a"]; va != nil && (va.ready || va.rev != 0) {
			t.Fatalf("stale target response installed into a: %+v", va)
		}
		m, _ = transcriptStep(t, m, msgB)
		if vb := m.targetView(); vb == nil || !vb.ready || vb.rev != 1 {
			t.Fatalf("new target answer not committed after stale drop: %+v", vb)
		}
	})

	t.Run("generation mismatches dropped", func(t *testing.T) {
		m, _, _ := inspectorModel(t, nil, "call-1")
		cmd := m.openSubagentPreview("call-1")
		msg := transcriptMsgFromCmd(t, cmd)
		cur := *m.inspector.current

		staleTarget := msg
		staleTarget.req.targetGen = cur.targetGen - 1
		m2, next := transcriptStep(t, m, staleTarget)
		if next != nil {
			t.Fatalf("stale targetGen scheduled %T", next)
		}
		if m2.inspector.current == nil || m2.inspector.current.id != cur.id {
			t.Fatal("stale targetGen response cleared the current request")
		}

		staleSession := msg
		staleSession.req.sessionGen = cur.sessionGen + 1
		m3, next := transcriptStep(t, m, staleSession)
		if next != nil {
			t.Fatalf("stale sessionGen scheduled %T", next)
		}
		if m3.inspector.current == nil || m3.inspector.current.id != cur.id {
			t.Fatal("stale sessionGen response cleared the current request")
		}
	})

	t.Run("stale req id does not clear newer current", func(t *testing.T) {
		m, _, _ := inspectorModel(t, nil, "call-1")
		m.ensureSubagentWatchID()
		m.inspector.mode = inspectorPreview
		m.inspector.targetID = "call-1"
		m.ensureInspectorView("call-1")
		q := agentcore.SubAgentTranscriptQuery{PageBytes: 0}
		cmd1 := m.startTranscriptRequest(transcriptPoll, "", q, time.Second)
		cur1 := *m.inspector.current
		_ = m.startTranscriptRequest(transcriptPoll, "", q, time.Second)
		cur2 := *m.inspector.current
		if cur1.id == cur2.id {
			t.Fatalf("two requests share id %d", cur1.id)
		}
		msg1 := transcriptMsgFromCmd(t, cmd1)
		m2, next := transcriptStep(t, m, msg1)
		if next != nil {
			t.Fatalf("stale req id scheduled %T", next)
		}
		if m2.inspector.current == nil || m2.inspector.current.id != cur2.id {
			t.Fatalf("stale req id cleared the newer current: %+v", m2.inspector.current)
		}
	})
}

// ---------------------------------------------------------------------------
// 9. Session switch and disposal
// ---------------------------------------------------------------------------

func TestInspectorSwapToSessionReleasesPinResetsAndMonotonicGenerations(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return fullSnap(c.targetID, 1, 1, textBlock(1, 1, "old")), nil
	}
	m, host, spool := inspectorModel(t, script, "call-1")
	m.inspector.memoryBudget = 1
	m.inspector.spoolQuota = 1 << 20
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("call-1")))
	if files := spoolEntries(t, spool); len(files) == 0 {
		t.Fatal("committed view with memoryBudget=1 did not spill to the spool")
	}
	oldWatch := m.inspector.watchID
	oldPin := m.inspector.pinSeq
	if oldWatch == "" || oldPin == 0 {
		t.Fatalf("fixture watch=%q pin=%d", oldWatch, oldPin)
	}
	oldGen := m.inspector.sessionGen
	oldView := m.targetView()

	res := agenthost.SessionResult{}
	res.View.Snapshot.Session.ID = "sess-B"
	m2, relCmd := m.swapToSession("sess-A", res)
	if relCmd == nil {
		t.Fatal("session switch of an open inspector returned no Release command")
	}
	if m2.inspector.sessionGen != oldGen+1 {
		t.Fatalf("sessionGen after first switch = %d, want %d", m2.inspector.sessionGen, oldGen+1)
	}
	if m2.inspector.mode != inspectorNone || m2.inspector.targetID != "" || m2.inspector.watchID != "" ||
		m2.inspector.current != nil || len(m2.inspector.views) != 0 || m2.inspector.pinSeq != 0 ||
		m2.inspector.terminalErr != "" || m2.inspector.retry != 0 || m2.inspector.frozen ||
		m2.inspector.ended || m2.inspector.finalPending || !m2.inspector.starting.IsZero() {
		t.Fatalf("session switch did not reset the inspector: %+v", m2.inspector)
	}
	if oldView.store != nil && !oldView.store.closed {
		t.Fatal("session switch left the old view store open")
	}
	assertSpoolEmpty(t, spool)
	if m2.subagents.active() != 0 || len(m2.everLive) != 0 {
		t.Fatalf("session switch kept the previous session's rows: %v everLive=%v", m2.subagents.order, m2.everLive)
	}
	_ = execCmdTree(relCmd, 400*time.Millisecond)
	rels := host.releaseCalls()
	if len(rels) != 1 {
		t.Fatalf("session switch releases = %d, want 1", len(rels))
	}
	rel := rels[0]
	if rel.sessionID != "sess-A" || rel.targetID != "call-1" || !rel.q.Release || rel.q.Pin ||
		rel.q.WatchID != oldWatch || rel.q.PinSeq != oldPin+1 {
		t.Fatalf("session switch Release = session %q target %q query %+v (want pinSeq %d)", rel.sessionID, rel.targetID, rel.q, oldPin+1)
	}

	// Generations are monotonic across repeated switches.
	genAfterFirst := m2.inspector.sessionGen
	m3, relCmd2 := m2.swapToSession("sess-B", agenthost.SessionResult{})
	if relCmd2 != nil {
		t.Fatalf("session switch with no open inspector returned %T", relCmd2)
	}
	if m3.inspector.sessionGen != genAfterFirst+1 {
		t.Fatalf("sessionGen after second switch = %d, want %d (must not rewind)", m3.inspector.sessionGen, genAfterFirst+1)
	}
	if m3.inspector.unsupported || m3.inspector.terminalErr != "" {
		t.Fatalf("second switch carried state: %+v", m3.inspector)
	}

	// The new session gets a fresh watch identity and the old view is gone.
	host.setScript(func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return fullSnap(c.targetID, 5, 1, textBlock(1, 5, "new")), nil
	})
	m3.subagents.add("call-1", "again", time.Now())
	cmd := m3.openSubagentPreview("call-1")
	newWatch := m3.inspector.watchID
	if newWatch == "" || newWatch == oldWatch {
		t.Fatalf("new session watchID = %q (old %q), want a fresh identity", newWatch, oldWatch)
	}
	m3, _ = transcriptStep(t, m3, transcriptMsgFromCmd(t, cmd))
	v := m3.targetView()
	if v == nil || !v.ready || v.rev != 5 {
		t.Fatalf("new session view = %+v", v)
	}
	if blk, _ := v.store.Get(1); blk.Text != "new" {
		t.Fatalf("new session block = %q, want new", blk.Text)
	}
}

func TestInspectorFinalDisposalCancelsHungFinalAndEmptiesSpool(t *testing.T) {
	finalStarted := make(chan struct{})
	var once sync.Once
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		if i == 0 {
			return fullSnap("call-1", 1, 1, textBlock(1, 1, "hello")), nil
		}
		once.Do(func() { close(finalStarted) })
		<-ctx.Done()
		return agentcore.SubAgentTranscriptSnapshot{}, ctx.Err()
	}
	m, host, spool := inspectorModel(t, script, "call-1", "call-2")
	m.inspector.memoryBudget = 1
	m.inspector.spoolQuota = 1 << 20
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("call-1")))
	if files := spoolEntries(t, spool); len(files) == 0 {
		t.Fatal("committed view did not spill before final disposal")
	}
	oldWatch := m.inspector.watchID
	_ = m.enterInspectorFullscreen()
	retCmd := m.onSubagentRetired("call-1", retireObserved)
	if m.inspector.current == nil || m.inspector.current.kind != transcriptFinal {
		t.Fatalf("final request state = %+v", m.inspector.current)
	}
	if !m.inspectorNeedsClock() {
		t.Fatal("finalPending/current must keep the frame clock running")
	}
	finalRes := make(chan subagentTranscriptMsg, 1)
	go func() { finalRes <- transcriptMsgFromCmd(t, retCmd) }()
	select {
	case <-finalStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("final request never reached the host")
	}
	finalCtx := host.lastCall().ctx
	oldPin := m.inspector.pinSeq
	rel := m.closeInspector(retireObserved)
	if rel == nil {
		t.Fatal("closing a fullscreen view with a hung final returned no Release")
	}
	if m.inspector.current != nil || m.inspector.finalPending || m.inspector.mode != inspectorNone || m.inspector.targetID != "" {
		t.Fatalf("close with hung final left state: %+v", m.inspector)
	}
	if m.inspectorNeedsClock() {
		t.Fatal("closed inspector still needs the frame clock")
	}
	if cmd := m.inspectorSchedule(); cmd != nil {
		t.Fatalf("closed inspector scheduled %T", cmd)
	}
	// The pending temp store and committed store are both released immediately.
	assertSpoolEmpty(t, spool)
	select {
	case <-finalCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("close did not cancel the hung final context")
	}
	select {
	case msg := <-finalRes:
		if !errors.Is(msg.err, context.Canceled) {
			t.Fatalf("hung final err = %v", msg.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hung final command did not return")
	}
	if _, gone := m.subagents.byID["call-1"]; gone {
		t.Fatal("retired row survived final disposal")
	}
	if m.subagents.byID["call-2"] == nil {
		t.Fatal("closing call-1 removed the unrelated live row")
	}
	_ = execCmdTree(rel, 400*time.Millisecond)
	rels := host.releaseCalls()
	if len(rels) != 1 {
		t.Fatalf("final disposal releases = %d, want 1", len(rels))
	}
	got := rels[0]
	if got.targetID != "call-1" || got.q.WatchID != oldWatch || got.q.PinSeq != oldPin+1 || !got.q.Release {
		t.Fatalf("final disposal Release = %+v (want pinSeq %d)", got.q, oldPin+1)
	}
}

func TestInspectorPendingSpoolEmptiedOnCloseResetAndSwap(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		s := fullSnap(c.targetID, 1, 1, textBlock(1, 1, "pending-big"))
		s.HasMore = true
		s.NextCursor = "cur-1"
		return s, nil
	}
	newPending := func(t *testing.T) (Model, *inspectorHost, string) {
		t.Helper()
		m, host, spool := inspectorModel(t, script, "call-1")
		m.inspector.memoryBudget = 1
		m.inspector.spoolQuota = 1 << 20
		var pageCmd tea.Cmd
		m, pageCmd = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("call-1")))
		v := m.targetView()
		if v == nil || v.pending == nil {
			t.Fatalf("HasMore first page did not create a pending accumulator: %+v", v)
		}
		if files := spoolEntries(t, spool); len(files) == 0 {
			t.Fatal("pending accumulator did not spill to the spool")
		}
		if pageCmd == nil {
			t.Fatal("first page did not schedule the next page immediately")
		}
		cur := m.inspector.current
		if cur == nil || cur.kind != transcriptPage || cur.cursor != "cur-1" {
			t.Fatalf("next-page request = %+v, want page cursor cur-1", cur)
		}
		return m, host, spool
	}

	t.Run("close", func(t *testing.T) {
		m, host, spool := newPending(t)
		rel := m.closeInspector(retireObserved)
		if rel == nil {
			t.Fatal("close with pending accumulator returned no Release")
		}
		assertSpoolEmpty(t, spool)
		_ = execCmdTree(rel, 400*time.Millisecond)
		if got := len(host.releaseCalls()); got != 1 {
			t.Fatalf("close releases = %d, want 1", got)
		}
	})

	t.Run("reset", func(t *testing.T) {
		m, _, spool := newPending(t)
		m.resetSubagentInspector()
		assertSpoolEmpty(t, spool)
		if len(m.inspector.views) != 0 || m.inspector.mode != inspectorNone {
			t.Fatalf("reset left state: %+v", m.inspector)
		}
	})

	t.Run("session switch", func(t *testing.T) {
		m, _, spool := newPending(t)
		m2, rel := m.swapToSession("sess-A", agenthost.SessionResult{})
		_ = rel
		assertSpoolEmpty(t, spool)
		if len(m2.inspector.views) != 0 {
			t.Fatalf("session switch left views: %+v", m2.inspector.views)
		}
	})
}

func TestInspectorUnsupportedStickyAcrossCloseAndTargetSwitchResetOnSession(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return agentcore.SubAgentTranscriptSnapshot{}, agenthost.ErrTranscriptUnsupported
	}
	m, host, spool := inspectorModel(t, script, "call-1", "call-2")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("call-1")))
	if !m.inspector.unsupported || m.inspector.terminalErr != "远端不支持子 agent 转录查询" {
		t.Fatalf("unsupported state = %+v", m.inspector)
	}
	if got := len(host.pinCalls()); got != 1 {
		t.Fatalf("transcript calls = %d, want 1 after the one unsupported probe", got)
	}

	// Closing the preview keeps the session-wide unsupported sticky flag; the
	// terminal text is cleared with the rest of the visible inspector state.
	rel := m.closeInspector(retireObserved)
	if rel == nil {
		t.Fatal("closing an unsupported preview returned no Release")
	}
	_ = execCmdTree(rel, 400*time.Millisecond)
	if !m.inspector.unsupported || m.inspector.mode != inspectorNone {
		t.Fatalf("close lost the unsupported flag: %+v", m.inspector)
	}
	if m.inspectorNeedsClock() {
		t.Fatal("closed unsupported inspector still needs the frame clock")
	}

	// Reopening on another target shows the terminal without probing the host
	// again (sticky for the session).
	cmd := m.openSubagentPreview("call-2")
	if cmd != nil {
		t.Fatalf("reopening with unsupported sticky returned %T, want nil (no probe)", cmd)
	}
	if got := len(host.pinCalls()); got != 1 {
		t.Fatalf("sticky unsupported probed the host again: transcript calls=%d", got)
	}
	if m.inspector.targetID != "call-2" || m.inspector.mode != inspectorPreview {
		t.Fatalf("reopen state = %+v", m.inspector)
	}
	if m.inspector.terminalErr != "远端不支持子 agent 转录查询" || !m.inspector.unsupported {
		t.Fatalf("reopen terminal = %q unsupported=%v", m.inspector.terminalErr, m.inspector.unsupported)
	}
	if !m.inspector.starting.IsZero() || m.inspector.retry != 0 || !m.inspector.nextTry.IsZero() {
		t.Fatalf("reopen left startup grace state: %+v", m.inspector)
	}
	if m.inspectorNeedsClock() {
		t.Fatal("sticky unsupported inspector still needs the frame clock")
	}
	if cmd := m.inspectorSchedule(); cmd != nil {
		t.Fatalf("sticky unsupported scheduled %T", cmd)
	}
	if m.inspector.terminalErr != "远端不支持子 agent 转录查询" || !m.inspector.starting.IsZero() {
		t.Fatalf("sticky unsupported did not stay terminal: %+v", m.inspector)
	}
	if got := m.inspectorHeaderStatus(); !strings.Contains(got, "不支持") {
		t.Fatalf("header status = %q, want unsupported terminal", got)
	}
	// A target switch within the same session is equally sticky.
	m.subagents.add("call-1", "again", time.Now())
	if cmd := m.switchInspectorTarget("call-1"); cmd != nil {
		t.Fatalf("target switch with unsupported sticky returned %T, want nil", cmd)
	}
	if got := len(host.pinCalls()); got != 1 {
		t.Fatalf("target switch probed the host again: transcript calls=%d", got)
	}
	if m.inspector.terminalErr != "远端不支持子 agent 转录查询" || !m.inspector.starting.IsZero() || m.inspectorNeedsClock() {
		t.Fatalf("target switch terminal = %q starting=%v needsClock=%v", m.inspector.terminalErr, m.inspector.starting, m.inspectorNeedsClock())
	}

	// Only a session switch resets the flag and allows polling again.
	host.setScript(func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return fullSnap(c.targetID, 3, 1, textBlock(1, 3, "ok")), nil
	})
	res := agenthost.SessionResult{}
	res.View.Snapshot.Session.ID = "sess-B"
	oldWatch := m.inspector.watchID
	oldPin := m.inspector.pinSeq
	m2, rel2 := m.swapToSession("sess-A", res)
	if m2.inspector.unsupported || m2.inspector.terminalErr != "" {
		t.Fatalf("session switch left unsupported state: %+v", m2.inspector)
	}
	if m2.inspector.mode != inspectorNone {
		t.Fatalf("session switch left mode=%v", m2.inspector.mode)
	}
	if rel2 == nil {
		t.Fatal("session switch with unsupported preview returned no Release")
	}
	_ = execCmdTree(rel2, 400*time.Millisecond)
	rels := host.releaseCalls()
	if len(rels) != 2 {
		t.Fatalf("releases = %d, want 2 (close, then session switch)", len(rels))
	}
	if rels[0].q.PinSeq != oldPin {
		t.Fatalf("close release pin = %d, want %d", rels[0].q.PinSeq, oldPin)
	}
	swapRel := rels[1]
	if swapRel.sessionID != "sess-A" || swapRel.targetID != "call-1" || !swapRel.q.Release || swapRel.q.Pin ||
		swapRel.q.WatchID != oldWatch || swapRel.q.PinSeq != oldPin+1 {
		t.Fatalf("unsupported swap Release = session %q target %q query %+v (want watch %q pin %d)", swapRel.sessionID, swapRel.targetID, swapRel.q, oldWatch, oldPin+1)
	}
	m2.subagents.add("call-2", "child", time.Now())
	m2.ensureSubagentWatchID()
	cmd2 := m2.openSubagentPreview("call-2")
	if m2.inspector.watchID == oldWatch {
		t.Fatal("new session reused the previous watch identity")
	}
	m2, _ = transcriptStep(t, m2, transcriptMsgFromCmd(t, cmd2))
	if v := m2.targetView(); v == nil || !v.ready || v.rev != 3 {
		t.Fatalf("new session view = %+v", v)
	}
	assertSpoolEmpty(t, spool)
}

func TestInspectorCachedTargetViewsDisposedOnSessionSwitch(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return fullSnap(c.targetID, 1, 1, textBlock(1, 1, "payload-"+c.targetID)), nil
	}
	m, host, spool := inspectorModel(t, script, "a", "b")
	m.inspector.memoryBudget = 1
	m.inspector.spoolQuota = 1 << 20
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("a")))
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.switchInspectorTarget("b")))
	va, vb := m.inspector.views["a"], m.inspector.views["b"]
	vaStore, vbStore := va.store, vb.store
	if va == nil || vb == nil || !va.ready || !vb.ready {
		t.Fatalf("cached views = %+v / %+v", va, vb)
	}
	if files := spoolEntries(t, spool); len(files) == 0 {
		t.Fatal("cached target views did not spill to the spool")
	}
	m2, rel := m.swapToSession("sess-A", agenthost.SessionResult{})
	if rel == nil {
		t.Fatal("session switch with cached views returned no Release")
	}
	if len(m2.inspector.views) != 0 {
		t.Fatalf("session switch left cached views: %+v", m2.inspector.views)
	}
	if !vaStore.closed || !vbStore.closed || va.store != nil || vb.store != nil {
		t.Fatalf("session switch did not close cached stores: a=%v b=%v stores=%v/%v", vaStore.closed, vbStore.closed, va.store, vb.store)
	}
	assertSpoolEmpty(t, spool)
	_ = execCmdTree(rel, 400*time.Millisecond)
	if got := len(host.releaseCalls()); got != 1 {
		t.Fatalf("session switch releases = %d, want 1", got)
	}
}

func TestInspectorRetireDropsOrdinaryPendingAndPullsFinal(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		switch i {
		case 0:
			s := fullSnap("call-1", 1, 1, textBlock(1, 1, "base"))
			s.HasMore = true
			s.NextCursor = "cur-1"
			return s, nil
		default:
			s := fullSnap("call-1", 2, 1, textBlock(1, 2, "final"))
			s.Done = true
			return s, nil
		}
	}
	m, host, spool := inspectorModel(t, script, "call-1")
	m.inspector.memoryBudget = 1
	m.inspector.spoolQuota = 1 << 20
	var pageCmd tea.Cmd
	m, pageCmd = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("call-1")))
	if pageCmd == nil || m.targetView().pending == nil {
		t.Fatalf("ordinary pending not started: cmd=%v pending=%+v", pageCmd, m.targetView().pending)
	}
	if files := spoolEntries(t, spool); len(files) == 0 {
		t.Fatal("ordinary pending store did not spill")
	}
	watchID := m.inspector.watchID
	if cmd := m.enterInspectorFullscreen(); cmd != nil {
		t.Fatalf("entering fullscreen with an in-flight page returned %T", cmd)
	}

	finalCmd := m.onSubagentRetired("call-1", retireObserved)
	if finalCmd == nil {
		t.Fatal("retire with an ordinary pending accumulator returned no final command")
	}
	v := m.targetView()
	if v.pending != nil {
		t.Fatalf("retire kept the ordinary pending accumulator: %+v", v.pending)
	}
	if m.inspector.current == nil || m.inspector.current.kind != transcriptFinal {
		t.Fatalf("current after retire = %+v, want final", m.inspector.current)
	}
	if !m.inspector.ended || !m.inspector.finalPending || m.inspector.frozen {
		t.Fatalf("retire state = %+v", m.inspector)
	}
	assertSpoolEmpty(t, spool)
	finalMsg := transcriptMsgFromCmd(t, finalCmd)
	call := host.lastCall()
	if call.q.Rev != 0 || call.q.Instance != 0 || len(call.q.Known) != 0 || call.q.Cursor != "" {
		t.Fatalf("final after dropped pending = %+v, want full sync from Rev0", call.q)
	}
	if call.q.WatchID != watchID || !call.q.Pin {
		t.Fatalf("final watch=%q pin=%v", call.q.WatchID, call.q.Pin)
	}
	m, _ = transcriptStep(t, m, finalMsg)
	if !m.inspector.frozen || !m.inspector.ended || m.inspector.finalPending || m.inspector.incomplete != "" {
		t.Fatalf("final after dropped pending did not freeze cleanly: %+v", m.inspector)
	}
	v = m.targetView()
	if !v.ready || v.rev != 2 || v.pending != nil {
		t.Fatalf("final view = %+v", v)
	}
	if blk, _ := v.store.Get(1); blk.Text != "final" {
		t.Fatalf("final block = %q, want final", blk.Text)
	}
	// Closing the frozen frame releases the final store too.
	rel := m.closeInspector(retireObserved)
	if rel == nil {
		t.Fatal("closing the frozen frame returned no Release")
	}
	assertSpoolEmpty(t, spool)
	_ = execCmdTree(rel, 400*time.Millisecond)
	if got := len(host.releaseCalls()); got != 1 {
		t.Fatalf("releases = %d, want 1", got)
	}
}

func TestInspectorFinalPullPagingCompletesFreezeAndResidualResyncs(t *testing.T) {
	t.Run("final pages complete the freeze", func(t *testing.T) {
		script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
			if c.q.Release {
				return agentcore.SubAgentTranscriptSnapshot{}, nil
			}
			switch i {
			case 0:
				return fullSnap("call-1", 1, 1, textBlock(1, 1, "one")), nil
			case 1:
				s := fullSnap("call-1", 2, 2, textBlock(1, 2, "two"))
				s.HasMore = true
				s.NextCursor = "fc-1"
				s.Done = true
				return s, nil
			default:
				s := fullSnap("call-1", 2, 2, textBlock(2, 2, "three"))
				s.Resync = false
				s.Done = true
				return s, nil
			}
		}
		m, host, _ := inspectorModel(t, script, "call-1")
		m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("call-1")))
		_ = m.enterInspectorFullscreen()
		finalCmd := m.onSubagentRetired("call-1", retireObserved)
		finalAt := m.inspector.finalAt
		var pageCmd tea.Cmd
		m, pageCmd = transcriptStep(t, m, transcriptMsgFromCmd(t, finalCmd))
		v := m.targetView()
		if v.pending == nil || !v.pending.fromFinal {
			t.Fatalf("final first page pending = %+v, want fromFinal", v.pending)
		}
		if m.inspector.frozen || !m.inspector.finalPending || !m.inspector.ended {
			t.Fatalf("Done+HasMore final froze early: %+v", m.inspector)
		}
		if pageCmd == nil || m.inspector.current == nil || m.inspector.current.kind != transcriptPage || m.inspector.current.cursor != "fc-1" {
			t.Fatalf("final next page request = %+v cmd=%v", m.inspector.current, pageCmd)
		}
		pageMsg := transcriptMsgFromCmd(t, pageCmd)
		pageCall := host.lastCall()
		if !pageCall.q.Pin || pageCall.q.Cursor != "fc-1" || pageCall.q.WatchID != m.inspector.watchID {
			t.Fatalf("final page query = %+v", pageCall.q)
		}
		if !pageCall.hasDeadline || absDuration(pageCall.deadline.Sub(finalAt)) > 300*time.Millisecond {
			t.Fatalf("final page deadline = %v, want ~finalAt %v (not 10s)", pageCall.deadline, finalAt)
		}
		var next tea.Cmd
		m, next = transcriptStep(t, m, pageMsg)
		if next != nil {
			t.Fatalf("completed final pages scheduled %T", next)
		}
		if !m.inspector.frozen || !m.inspector.ended || m.inspector.finalPending || m.inspector.incomplete != "" {
			t.Fatalf("final pages did not complete the freeze: %+v", m.inspector)
		}
		v = m.targetView()
		if !v.ready || v.rev != 2 || v.instance != 2 || v.pending != nil || v.resyncs != 0 {
			t.Fatalf("final pages committed view = %+v", v)
		}
		if blk, _ := v.store.Get(1); blk.Text != "two" {
			t.Fatalf("final page 1 block = %q", blk.Text)
		}
		if blk, _ := v.store.Get(2); blk.Text != "three" {
			t.Fatalf("final page 2 block = %q", blk.Text)
		}
		if host.callCount() != 3 {
			t.Fatalf("host calls = %d, want 3", host.callCount())
		}
		if cmd := m.inspectorSchedule(); cmd != nil {
			t.Fatalf("completed final pages scheduled %T", cmd)
		}
	})

	t.Run("residual flags on a final page resync and re-pull", func(t *testing.T) {
		script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
			if c.q.Release {
				return agentcore.SubAgentTranscriptSnapshot{}, nil
			}
			switch i {
			case 0:
				return fullSnap("call-1", 1, 1, textBlock(1, 1, "one")), nil
			case 1:
				s := fullSnap("call-1", 2, 2, textBlock(1, 2, "two"))
				s.HasMore = true
				s.NextCursor = "fc-1"
				s.Done = true
				return s, nil
			case 2:
				// The last page still carries a continuation marker: protocol violation.
				s := fullSnap("call-1", 2, 2, textBlock(2, 2, "three"))
				s.Resync = false
				s.Done = true
				s.NextCursor = "residual"
				return s, nil
			default:
				s := fullSnap("call-1", 5, 2, textBlock(1, 5, "clean"))
				s.Done = true
				return s, nil
			}
		}
		m, host, _ := inspectorModel(t, script, "call-1")
		m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("call-1")))
		_ = m.enterInspectorFullscreen()
		finalCmd := m.onSubagentRetired("call-1", retireObserved)
		var pageCmd tea.Cmd
		m, pageCmd = transcriptStep(t, m, transcriptMsgFromCmd(t, finalCmd))
		if pageCmd == nil {
			t.Fatal("final first page did not schedule its next page")
		}
		m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, pageCmd))
		v := m.targetView()
		if v.pending != nil || v.ready || v.rev != 0 || v.resyncs != 1 {
			t.Fatalf("residual final page view = %+v, want resynced", v)
		}
		if m.inspector.frozen || !m.inspector.finalPending || m.inspector.terminalErr != "" {
			t.Fatalf("residual final page state = %+v, want finalPending kept", m.inspector)
		}
		pinBefore := m.inspector.pinSeq
		repull := m.inspectorSchedule()
		if repull == nil {
			t.Fatal("residual final page did not schedule a fresh final pull")
		}
		repullMsg := transcriptMsgFromCmd(t, repull)
		call := host.lastCall()
		if call.q.Rev != 0 || call.q.Instance != 0 || len(call.q.Known) != 0 || call.q.Cursor != "" || call.q.PinSeq != pinBefore+1 {
			t.Fatalf("final re-pull query = %+v", call.q)
		}
		m, _ = transcriptStep(t, m, repullMsg)
		if !m.inspector.frozen || !m.inspector.ended || m.inspector.finalPending || m.inspector.incomplete != "" {
			t.Fatalf("final re-pull did not freeze: %+v", m.inspector)
		}
		v = m.targetView()
		if !v.ready || v.rev != 5 || v.resyncs != 0 {
			t.Fatalf("final re-pull view = %+v", v)
		}
		if blk, _ := v.store.Get(1); blk.Text != "clean" {
			t.Fatalf("final re-pull block = %q", blk.Text)
		}
		if host.callCount() != 4 {
			t.Fatalf("host calls = %d, want 4", host.callCount())
		}
	})
}
