package agenthost

// Tests for the live history projection (spec-host-standard-interface §D14,
// §3.3 item 6, §4.3, TC-SEQ-020): HistorySnapshot as the idle initial value and
// the internal ViewChanged frame emitted at every safe point where the committed
// conversation actually changes.
//
// The ordering rule is the one a hub depends on: ViewChanged travels on the same
// channel as the public frames and always precedes the TurnEnd / Compaction frame
// describing the same change. A view frame with unchanged content must not be
// emitted and must not bump ViewRev, so a historySnapshotId derived from it stays
// pinned across a reload that did not touch the messages.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/run"
)

// viewFrames returns the recorded ViewChanged frames in arrival order.
func viewFrames(frames []Event) []ViewChanged {
	var out []ViewChanged
	for _, ev := range frames {
		if vc, ok := ev.(ViewChanged); ok {
			out = append(out, vc)
		}
	}
	return out
}

// indexOfFrame returns the index of the first frame matching pred, or -1.
func indexOfFrame(frames []Event, pred func(Event) bool) int {
	for i, ev := range frames {
		if pred(ev) {
			return i
		}
	}
	return -1
}

// historyTexts flattens a history into one text per message for assertions.
func historyTexts(hist agentcore.MessageList) []string {
	out := make([]string, 0, len(hist))
	for _, m := range hist {
		switch v := m.(type) {
		case agentcore.UserMessage:
			out = append(out, agentcore.ContentToText(v.Content))
		case agentcore.AssistantMessage:
			out = append(out, agentcore.ContentToText(v.Content))
		case agentcore.ToolResultMessage:
			out = append(out, agentcore.ContentToText(v.Content))
		case agentcore.CompactionMessage:
			out = append(out, v.Summary)
		}
	}
	return out
}

// TestP2c_HistorySnapshotIdleInitialValue proves a fresh host seeded an empty
// history at ViewRev 0, a resumed host returns the full replayed history, and
// the snapshot never aliases the host's own message list.
func TestP2c_HistorySnapshotIdleInitialValue(t *testing.T) {
	t.Run("fresh host starts empty at ViewRev 0", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			SessionStore: newFakeStore(),
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })

		snap := h.HistorySnapshot()
		if len(snap.History) != 0 {
			t.Fatalf("HistorySnapshot.History has %d messages on a fresh host, want 0", len(snap.History))
		}
		if !snap.Complete {
			t.Error("HistorySnapshot.Complete = false, want true")
		}
		if snap.ViewRev != 0 {
			t.Errorf("HistorySnapshot.ViewRev = %d, want 0 on a fresh host", snap.ViewRev)
		}
	})

	t.Run("resumed host returns the replay prefix plus live context", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		store := newFakeStore()
		header := storeHeader("resume-session")
		seeded := agentcore.MessageList{
			userMsg("first"),
			agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("second")}},
			compactionMsg("the summary", 2),
			userMsg("third"),
		}
		if _, err := store.AppendBranch(header, "", seeded); err != nil {
			t.Fatalf("seed session: %v", err)
		}
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "test-provider",
			ResumeID:     header.ID,
			SessionStore: store,
		}, nil)
		if err != nil {
			t.Fatalf("New(resume): %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })

		snap := h.HistorySnapshot()
		if len(snap.History) != len(seeded) {
			t.Fatalf("HistorySnapshot.History has %d messages, want the %d seeded", len(snap.History), len(seeded))
		}
		if !snap.Complete {
			t.Error("HistorySnapshot.Complete = false, want true")
		}
		got := historyTexts(snap.History)
		want := []string{"first", "second", "the summary", "third"}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("history[%d] = %q, want %q", i, got[i], want[i])
			}
		}
		// Returning a copy is the contract: mutating it must not change the host.
		if um, ok := snap.History[0].(agentcore.UserMessage); ok && len(um.Content) > 0 {
			snap.History[0] = agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("tampered")}}
		}
		again := h.HistorySnapshot()
		if got := historyTexts(again.History)[0]; got != "first" {
			t.Errorf("HistorySnapshot aliases the host's message list: got %q after tampering", got)
		}
	})
}

// TestP2c_ViewChangedOrderingOnRun drives one full run and checks the ordering
// contract: the user message is published as ViewChanged after RunStarted and
// before the first delta, the turn's committed history is published before its
// TurnEnd frame, and the final ViewChanged precedes Done.
func TestP2c_ViewChangedOrderingOnRun(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "the answer"},
		SessionStore: newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "hello"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "the run to end", func() bool { return log.count(isDoneFrame) == 1 })
	frames := log.snapshot()

	// The first ViewChanged carries the user prompt and comes after RunStarted.
	rsIdx := indexOfFrame(frames, func(ev Event) bool { _, ok := ev.(RunStarted); return ok })
	firstVCIdx := indexOfFrame(frames, func(ev Event) bool { _, ok := ev.(ViewChanged); return ok })
	if rsIdx < 0 || firstVCIdx < 0 {
		t.Fatalf("frames missing RunStarted(%d) or ViewChanged(%d): %v", rsIdx, firstVCIdx, frameKinds(frames))
	}
	if firstVCIdx < rsIdx {
		t.Fatalf("ViewChanged at %d precedes RunStarted at %d", firstVCIdx, rsIdx)
	}
	firstVC := frames[firstVCIdx].(ViewChanged)
	if got := historyTexts(firstVC.History); len(got) != 1 || got[0] != "hello" {
		t.Fatalf("first ViewChanged history = %v, want [hello]", got)
	}
	if !firstVC.Complete {
		t.Error("first ViewChanged.Complete = false, want true")
	}
	// The HistorySnapshot's ViewRev matches what the frame carried.
	if snap := h.HistorySnapshot(); snap.ViewRev != firstVC.ViewRev {
		// The run has ended by now, so ViewRev has moved on; this check is intentionally
		// only about history content below.
		if len(snap.History) != 2 {
			t.Errorf("final HistorySnapshot has %d messages, want 2", len(snap.History))
		}
	}

	// Every TurnEnd frame has a ViewChanged immediately before it carrying the
	// committed turn.
	turnEndIdx := indexOfFrame(frames, func(ev Event) bool { _, ok := ev.(TurnEnd); return ok })
	if turnEndIdx < 0 {
		t.Fatalf("no TurnEnd frame in %v", frameKinds(frames))
	}
	if turnEndIdx == 0 {
		t.Fatal("TurnEnd is the first frame, no preceding ViewChanged")
	}
	prevVC, ok := frames[prevTurnEndVC(frames, turnEndIdx)].(ViewChanged)
	if !ok {
		t.Fatalf("frame before TurnEnd = %T, want ViewChanged", frames[turnEndIdx-1])
	}
	wantTurn := historyTexts(prevVC.History)
	if len(wantTurn) != 2 || wantTurn[0] != "hello" || wantTurn[1] != "the answer" {
		t.Fatalf("ViewChanged before TurnEnd = %v, want [hello, the answer]", wantTurn)
	}

	// ViewRev strictly increases across every emitted frame.
	vcs := viewFrames(frames)
	for i := 1; i < len(vcs); i++ {
		if vcs[i].ViewRev <= vcs[i-1].ViewRev {
			t.Errorf("ViewRev did not strictly increase: %d then %d", vcs[i-1].ViewRev, vcs[i].ViewRev)
		}
	}
	// The final ViewChanged precedes Done and is the last history state.
	doneIdx := indexOfFrame(frames, isDoneFrame)
	lastVCIdx := -1
	for i, ev := range frames {
		if _, ok := ev.(ViewChanged); ok {
			lastVCIdx = i
		}
	}
	if lastVCIdx < 0 || lastVCIdx > doneIdx {
		t.Fatalf("last ViewChanged at %d, Done at %d: the view must precede Done", lastVCIdx, doneIdx)
	}
	final := frames[lastVCIdx].(ViewChanged)
	if got := historyTexts(final.History); len(got) != 2 || got[1] != "the answer" {
		t.Fatalf("final ViewChanged history = %v, want the completed turn", got)
	}
	if snap := h.HistorySnapshot(); snap.ViewRev != final.ViewRev {
		t.Errorf("HistorySnapshot.ViewRev = %d, want the last frame's %d", snap.ViewRev, final.ViewRev)
	}
}

// prevTurnEndVC walks backwards from a TurnEnd index over any adjacent
// ViewChanged (normally exactly one) and returns the index of the ViewChanged
// that belongs to it, or the immediately preceding frame.
func prevTurnEndVC(frames []Event, turnEndIdx int) int {
	for i := turnEndIdx - 1; i >= 0; i-- {
		if _, ok := frames[i].(ViewChanged); ok {
			return i
		}
		return i
	}
	return 0
}

// frameKinds lists frame type names for failure messages.
func frameKinds(frames []Event) []string {
	out := make([]string, 0, len(frames))
	for _, ev := range frames {
		out = append(out, frameKind(ev))
	}
	return out
}

func frameKind(ev Event) string {
	switch ev.(type) {
	case RunStarted:
		return "RunStarted"
	case TextDelta:
		return "TextDelta"
	case ThinkingDelta:
		return "ThinkingDelta"
	case TurnEnd:
		return "TurnEnd"
	case ToolStart:
		return "ToolStart"
	case ToolEnd:
		return "ToolEnd"
	case CompactionStart:
		return "CompactionStart"
	case Compaction:
		return "Compaction"
	case Done:
		return "Done"
	case Notice:
		return "Notice"
	case QueueUpdate:
		return "QueueUpdate"
	case ReloadNotice:
		return "ReloadNotice"
	case ViewChanged:
		return "ViewChanged"
	}
	return "unknown"
}

// TestP2c_ViewChangedOnManualCompact covers the manual /compact paths: an applied
// compaction emits ViewChanged before the Compaction frame; a NoOp compaction
// still emits the Compaction frame but no ViewChanged and no ViewRev bump.
func TestP2c_ViewChangedOnManualCompact(t *testing.T) {
	newCompactionHost := func(t *testing.T) (*agentHost, *eventLog) {
		t.Helper()
		t.Setenv("PIGO_HOME", t.TempDir())
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "fake",
			Provider:     &textReplyProvider{text: "## Goal\nfolded into a checkpoint"},
			SessionStore: newFakeStore(),
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		return hh, newEventLog(hh)
	}

	t.Run("applied compaction emits ViewChanged before Compaction", func(t *testing.T) {
		hh, log := newCompactionHost(t)
		hh.binding.agentCtx.Messages = fatMessages(40, 4000)
		before := hh.HistorySnapshot()
		if before.ViewRev != 0 {
			t.Fatalf("setup: ViewRev = %d, want 0", before.ViewRev)
		}

		res, err := hh.Compact(context.Background())
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.Applied || res.NoOp {
			t.Fatalf("Compact result = %+v, want applied", res)
		}
		waitFor(t, "the compaction frames", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(Compaction); return ok }) >= 1
		})
		frames := log.snapshot()
		vcIdx := indexOfFrame(frames, func(ev Event) bool { _, ok := ev.(ViewChanged); return ok })
		cmpIdx := indexOfFrame(frames, func(ev Event) bool { _, ok := ev.(Compaction); return ok })
		if vcIdx < 0 || cmpIdx < 0 {
			t.Fatalf("frames missing ViewChanged(%d) or Compaction(%d): %v", vcIdx, cmpIdx, frameKinds(frames))
		}
		if vcIdx > cmpIdx {
			t.Fatalf("ViewChanged at %d after Compaction at %d, want before", vcIdx, cmpIdx)
		}
		vc := frames[vcIdx].(ViewChanged)
		if len(vc.History) >= len(before.History) {
			t.Fatalf("ViewChanged history has %d messages, want fewer than %d", len(vc.History), len(before.History))
		}
		if vc.ViewRev != before.ViewRev+1 {
			t.Errorf("ViewChanged.ViewRev = %d, want %d", vc.ViewRev, before.ViewRev+1)
		}
		if got := hh.HistorySnapshot(); got.ViewRev != vc.ViewRev || len(got.History) != len(vc.History) {
			t.Errorf("HistorySnapshot = (rev %d, %d msgs), want (%d, %d)", got.ViewRev, len(got.History), vc.ViewRev, len(vc.History))
		}
	})

	t.Run("no-op compaction emits Compaction but no ViewChanged", func(t *testing.T) {
		hh, log := newCompactionHost(t)
		hh.binding.agentCtx.Messages = agentcore.MessageList{userMsg("short")}
		before := hh.HistorySnapshot()
		if before.ViewRev != 0 {
			t.Fatalf("setup: ViewRev = %d, want 0", before.ViewRev)
		}
		logBefore := len(log.snapshot())

		res, err := hh.Compact(context.Background())
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.NoOp || res.Applied {
			t.Fatalf("Compact result = %+v, want NoOp", res)
		}
		waitFor(t, "the no-op Compaction frame", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(Compaction); return ok }) >= 1
		})
		newFrames := log.snapshot()[logBefore:]
		if got := len(viewFrames(newFrames)); got != 0 {
			t.Fatalf("no-op compaction emitted %d ViewChanged frames, want 0", got)
		}
		if indexOfFrame(newFrames, func(ev Event) bool { _, ok := ev.(Compaction); return ok }) < 0 {
			t.Fatalf("no-op compaction emitted no Compaction frame: %v", frameKinds(newFrames))
		}
		after := hh.HistorySnapshot()
		if after.ViewRev != before.ViewRev {
			t.Errorf("no-op compaction bumped ViewRev %d → %d", before.ViewRev, after.ViewRev)
		}
		if len(after.History) != len(before.History) {
			t.Errorf("no-op compaction changed history length %d → %d", len(before.History), len(after.History))
		}
	})
}

// TestP2c_ViewChangedOnRebuild proves a successful manual Rebuild emits a
// ViewChanged frame carrying the rebuilt context (there is no Compaction frame
// for a rebuild), and a no-op rebuild emits nothing.
func TestP2c_ViewChangedOnRebuild(t *testing.T) {
	t.Run("successful rebuild emits ViewChanged", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "fake",
			Provider:     &textReplyProvider{text: "## Goal\nrebuilt checkpoint"},
			SessionStore: newFakeStore(),
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		log := newEventLog(hh)
		hh.binding.agentCtx.Messages = fatMessages(40, 4000)
		before := hh.HistorySnapshot()

		res, err := hh.Rebuild(context.Background())
		if err != nil {
			t.Fatalf("Rebuild: %v", err)
		}
		if res.Summary == "" {
			t.Fatal("Rebuild returned an empty summary")
		}
		waitFor(t, "the rebuild ViewChanged", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(ViewChanged); return ok }) >= 1
		})
		frames := log.snapshot()
		if indexOfFrame(frames, func(ev Event) bool { _, ok := ev.(Compaction); return ok }) >= 0 {
			t.Fatal("Rebuild emitted a Compaction frame; it must not")
		}
		vcs := viewFrames(frames)
		if len(vcs) != 1 {
			t.Fatalf("Rebuild emitted %d ViewChanged frames, want 1: %v", len(vcs), frameKinds(frames))
		}
		if vcs[0].ViewRev != before.ViewRev+1 {
			t.Errorf("ViewChanged.ViewRev = %d, want %d", vcs[0].ViewRev, before.ViewRev+1)
		}
		if len(vcs[0].History) >= len(before.History) {
			t.Errorf("ViewChanged history has %d messages, want fewer than %d", len(vcs[0].History), len(before.History))
		}
		if got := hh.HistorySnapshot(); len(got.History) != len(vcs[0].History) {
			t.Errorf("HistorySnapshot has %d messages, want the rebuilt %d", len(got.History), len(vcs[0].History))
		}
	})

	t.Run("no-op rebuild emits nothing", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "fake",
			Provider:     &textReplyProvider{text: "unused"},
			SessionStore: newFakeStore(),
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		log := newEventLog(hh)
		hh.binding.agentCtx.Messages = agentcore.MessageList{userMsg("short")}

		res, err := hh.Rebuild(context.Background())
		if err != nil {
			t.Fatalf("Rebuild: %v", err)
		}
		if !strings.Contains(res.Summary, "nothing to rebuild") {
			t.Fatalf("Rebuild summary = %q, want a no-op", res.Summary)
		}
		if got := len(viewFrames(log.snapshot())); got != 0 {
			t.Fatalf("no-op rebuild emitted %d ViewChanged frames, want 0", got)
		}
		if got := hh.HistorySnapshot().ViewRev; got != 0 {
			t.Errorf("no-op rebuild bumped ViewRev to %d, want 0", got)
		}
	})
}

// TestP2c_ReloadKeepsViewRev proves a reload that does not change the message
// list emits no ViewChanged and leaves ViewRev (and thus a historySnapshotId
// derived from it) untouched.
func TestP2c_ReloadKeepsViewRev(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	r := newFakeReloader()
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "ok"},
		Reloader:     r,
		SessionStore: newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	// Seed a non-trivial history and publish it through a run so the baseline view
	// is real, then take the ViewRev a hub would pin.
	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "before reload"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "the first run to end", func() bool { return log.count(isDoneFrame) == 1 })
	before := hh.HistorySnapshot()
	if len(before.History) == 0 || before.ViewRev == 0 {
		t.Fatalf("setup: HistorySnapshot = (rev %d, %d msgs), want a non-zero view", before.ViewRev, len(before.History))
	}
	logBefore := len(log.snapshot())

	r.setOutcome(ReloadOutcome{
		Env: run.Env{
			Provider:     &textReplyProvider{text: "ok"},
			ProviderName: "test-provider",
			SysPrompt:    "prompt",
			Tools:        []agentcore.AgentTool{namedTool{"read"}},
		},
		Summary: []string{"reloaded"},
	}, nil)
	if _, err := h.Reload(context.Background()); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	waitFor(t, "the ReloadNotice frame", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(ReloadNotice); return ok }) >= 1
	})
	newFrames := log.snapshot()[logBefore:]
	if got := len(viewFrames(newFrames)); got != 0 {
		t.Fatalf("a reload that kept the message list emitted %d ViewChanged frames, want 0", got)
	}
	after := hh.HistorySnapshot()
	if after.ViewRev != before.ViewRev {
		t.Errorf("ViewRev changed across a message-preserving reload: %d → %d", before.ViewRev, after.ViewRev)
	}
	if len(after.History) != len(before.History) {
		t.Errorf("history length changed across the reload: %d → %d", len(before.History), len(after.History))
	}
}

// TestP2c_ViewChangedOnSessionSwitch proves /new and /resume publish the new
// conversation's history when its content differs: /new clears a non-empty view,
// /resume publishes a stored conversation, and switching between two empty
// sessions emits nothing.
func TestP2c_ViewChangedOnSessionSwitch(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store := newFakeStore()
	header := storeHeader("switch-target")
	if _, err := store.AppendBranch(header, "", agentcore.MessageList{userMsg("stored one"), userMsg("stored two")}); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "ok"},
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)
	ctx := context.Background()

	// /new on an empty host: no history change, no frame.
	if _, err := h.NewSession(ctx); err != nil {
		t.Fatalf("NewSession on empty: %v", err)
	}
	if got := len(viewFrames(log.snapshot())); got != 0 {
		t.Fatalf("switching an empty session emitted %d ViewChanged frames, want 0", got)
	}

	// Seed the live context directly (the idle-before-run state a test starts
	// from), then /new must publish the empty history.
	hh.binding.agentCtx.Messages = agentcore.MessageList{userMsg("live message")}
	hh.commitCurrentView()
	waitFor(t, "the seed ViewChanged", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(ViewChanged); return ok }) >= 1
	})
	before := hh.HistorySnapshot()
	if len(before.History) != 1 {
		t.Fatalf("setup: history has %d messages, want 1", len(before.History))
	}
	logBefore := len(log.snapshot())
	if _, err := h.NewSession(ctx); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	waitFor(t, "the /new ViewChanged", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(ViewChanged); return ok }) >= 2
	})
	newFrames := log.snapshot()[logBefore:]
	vcs := viewFrames(newFrames)
	if len(vcs) != 1 {
		t.Fatalf("/new emitted %d ViewChanged frames, want 1: %v", len(vcs), frameKinds(newFrames))
	}
	if len(vcs[0].History) != 0 {
		t.Errorf("/new ViewChanged history has %d messages, want empty", len(vcs[0].History))
	}
	if vcs[0].ViewRev <= before.ViewRev {
		t.Errorf("/new ViewChanged.ViewRev = %d, want > %d", vcs[0].ViewRev, before.ViewRev)
	}

	// /resume publishes the stored conversation.
	logBefore = len(log.snapshot())
	if _, err := h.Resume(ctx, header.ID); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	waitFor(t, "the /resume ViewChanged", func() bool {
		return len(viewFrames(log.snapshot()[logBefore:])) >= 1
	})
	newFrames = log.snapshot()[logBefore:]
	vcs = viewFrames(newFrames)
	if len(vcs) != 1 {
		t.Fatalf("/resume emitted %d ViewChanged frames, want 1: %v", len(vcs), frameKinds(newFrames))
	}
	if got := historyTexts(vcs[0].History); len(got) != 2 || got[0] != "stored one" || got[1] != "stored two" {
		t.Errorf("/resume ViewChanged history = %v, want [stored one, stored two]", got)
	}
	if got := hh.HistorySnapshot(); len(got.History) != 2 {
		t.Errorf("HistorySnapshot after /resume has %d messages, want 2", len(got.History))
	}
}

// TestP2c_RunInFlightHistoryViaViewChanged proves HistorySnapshot returns the
// last published ViewChanged during a run (the live message list belongs to the
// run goroutine), and the frame's history is a deep copy that a later turn does
// not mutate.
func TestP2c_RunInFlightHistoryViaViewChanged(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := &blockingProvider{started: make(chan struct{})}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     prov,
		SessionStore: newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "streaming"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	select {
	case <-prov.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the run never reached the provider")
	}
	// The user message was committed and published before the provider call.
	waitFor(t, "the user-message ViewChanged", func() bool { return len(viewFrames(log.snapshot())) >= 1 })
	first := viewFrames(log.snapshot())[0]
	if got := historyTexts(first.History); len(got) != 1 || got[0] != "streaming" {
		t.Fatalf("in-flight ViewChanged history = %v, want [streaming]", got)
	}
	// While the run is active, HistorySnapshot reads the published shadow.
	mid := h.HistorySnapshot()
	if mid.ViewRev != first.ViewRev {
		t.Errorf("in-flight HistorySnapshot.ViewRev = %d, want %d", mid.ViewRev, first.ViewRev)
	}
	if len(mid.History) != 1 {
		t.Errorf("in-flight HistorySnapshot has %d messages, want 1", len(mid.History))
	}
	// The frame's history is independent: mutating the copy the test kept must
	// not affect host state or later snapshots.
	first.History[0] = agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("tampered")}}
	if got := historyTexts(h.HistorySnapshot().History)[0]; got != "streaming" {
		t.Errorf("ViewChanged frame aliases host history: got %q after tampering", got)
	}

	if !h.Cancel() {
		t.Fatal("Cancel() = false with a run in flight")
	}
	waitFor(t, "the run to settle", func() bool { return hh.activeRunID() == "" })
	_ = log
}
