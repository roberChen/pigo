// Tests for reading a session back as a conversation: the active branch (not every
// abandoned branch in the file), the context that starts at the last compaction
// checkpoint, and persisting a compacted context without deleting the history it
// summarizes.
package session

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// userMsg / assistantMsg build simple messages for fixtures.
func userMsg(text string) agentcore.Message {
	return agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(text)}}
}

func assistantMsg(text string) agentcore.Message {
	return agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent(text)}}
}

// compactedMsg builds a checkpoint that covers n messages.
func compactedMsg(summary string, covered int) agentcore.Message {
	return agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: summary, CoveredMessages: covered}
}

// newTestStore opens a store rooted at a temp dir.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return store
}

// saveLinear writes a linear session with the given messages and returns its
// header and entries.
func saveLinear(t *testing.T, store *Store, msgs ...agentcore.Message) (SessionHeader, []Entry) {
	t.Helper()
	now := time.Now().UTC()
	header := SessionHeader{ID: NewID(now), CreatedAt: now, UpdatedAt: now}
	if err := store.Save(header, agentcore.MessageList(msgs)); err != nil {
		t.Fatalf("Save: %v", err)
	}
	_, entries, err := store.LoadEntries(header.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	return header, entries
}

// TestLoadPathFollowsActiveBranch verifies a resumed session is the conversation on
// the active branch, not every entry in the file: after a leaf switch the file holds
// two sibling branches, and only the one that was continued belongs to the session.
func TestLoadPathFollowsActiveBranch(t *testing.T) {
	store := newTestStore(t)
	header, entries := saveLinear(t, store, userMsg("hello"), assistantMsg("hi"), userMsg("second"))
	if len(entries) != 3 {
		t.Fatalf("saved %d entries, want 3", len(entries))
	}

	// Continue from the first entry: the old tail (entries[1:]) becomes an abandoned
	// sibling branch, and the new turn is the active one.
	if _, err := store.AppendBranch(header, entries[0].ID, agentcore.MessageList{assistantMsg("branch reply")}); err != nil {
		t.Fatalf("AppendBranch: %v", err)
	}
	_, all, err := store.LoadEntries(header.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("file holds %d entries, want 4 (both branches)", len(all))
	}

	h, path, err := store.LoadPath(header.ID)
	if err != nil {
		t.Fatalf("LoadPath: %v", err)
	}
	if h.ID != header.ID {
		t.Errorf("LoadPath header = %q, want %q", h.ID, header.ID)
	}
	if len(path) != 2 {
		t.Fatalf("LoadPath returned %d entries, want the 2 on the active branch: %+v", len(path), path)
	}
	if got := agentcore.ContentToText(path[1].Message.(agentcore.AssistantMessage).Content); got != "branch reply" {
		t.Errorf("active branch tail = %q, want the continued reply", got)
	}
	if tip := TipLeaf(all); tip != TipLeaf(path) {
		t.Errorf("TipLeaf = %q, want the last entry written %q", TipLeaf(all), TipLeaf(path))
	}
}

// TestMessagesSinceLastCompaction verifies the resumed context starts at the last
// checkpoint, while an uncompacted conversation is returned whole.
func TestMessagesSinceLastCompaction(t *testing.T) {
	plain := agentcore.MessageList{userMsg("a"), assistantMsg("b")}
	if got := MessagesSinceLastCompaction(plain); len(got) != 2 {
		t.Errorf("uncompacted list = %d messages, want all 2", len(got))
	}

	compacted := agentcore.MessageList{
		userMsg("old"), assistantMsg("old reply"),
		compactedMsg("summary one", 2),
		userMsg("new"), assistantMsg("new reply"),
	}
	got := MessagesSinceLastCompaction(compacted)
	if len(got) != 3 {
		t.Fatalf("context = %d messages, want 3 (checkpoint + 2)", len(got))
	}
	if _, ok := got[0].(agentcore.CompactionMessage); !ok {
		t.Errorf("context should start with the checkpoint, got %T", got[0])
	}

	// A second compaction wins: the context starts at the newest checkpoint.
	double := append(append(agentcore.MessageList{}, compacted...), compactedMsg("summary two", 3), userMsg("later"))
	got = MessagesSinceLastCompaction(double)
	if len(got) != 2 {
		t.Fatalf("context after a second compaction = %d messages, want 2", len(got))
	}
	if cp, ok := got[0].(agentcore.CompactionMessage); !ok || cp.Summary != "summary two" {
		t.Errorf("context should start at the newest checkpoint, got %+v", got[0])
	}
}

// TestAppendCompactedContextKeepsHistory verifies persisting a compacted context
// attaches it to the tree instead of rewriting the file, so the summarized
// conversation stays on disk and the active path is checkpoint → tail → later.
func TestAppendCompactedContextKeepsHistory(t *testing.T) {
	store := newTestStore(t)
	header, entries := saveLinear(t, store, userMsg("one"), assistantMsg("two"), userMsg("three"), assistantMsg("four"))

	// Compaction over the first two messages keeps the last two.
	compacted := agentcore.MessageList{
		compactedMsg("summary of one+two", 2),
		entries[2].Message,
		entries[3].Message,
		userMsg("five"),
	}
	leaf, appended, err := store.AppendCompactedContext(header, TipLeaf(entries), compacted)
	if err != nil {
		t.Fatalf("AppendCompactedContext: %v", err)
	}
	if !appended {
		t.Fatal("a checkpoint with a covered count should be attached, not rewritten")
	}

	_, all, err := store.LoadEntries(header.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	// 4 original entries + checkpoint + 3 appended (kept tail + new message).
	if len(all) != 8 {
		t.Fatalf("file holds %d entries, want 8 (history kept): %+v", len(all), all)
	}

	_, path, err := store.LoadPath(header.ID)
	if err != nil {
		t.Fatalf("LoadPath: %v", err)
	}
	if len(path) != 6 {
		t.Fatalf("active path = %d entries, want 6 (2 summarized + checkpoint + 3): %+v", len(path), path)
	}
	if path[len(path)-1].ID != leaf {
		t.Errorf("path tip = %q, want the returned leaf %q", path[len(path)-1].ID, leaf)
	}
	// The summarized prefix is still the head of the active path, and the checkpoint
	// sits right after it.
	if _, ok := path[2].Message.(agentcore.CompactionMessage); !ok {
		t.Errorf("checkpoint should follow the summarized prefix, got %T at index 2", path[2].Message)
	}
	// The resumed context is the checkpoint + what followed it: the pre-compaction
	// turns are history, not tokens to resend.
	ctx := MessagesSinceLastCompaction(Messages(path))
	if len(ctx) != 4 {
		t.Fatalf("resumed context = %d messages, want 4: %+v", len(ctx), ctx)
	}
	if got := agentcore.ContentToText(ctx[len(ctx)-1].(agentcore.UserMessage).Content); got != "five" {
		t.Errorf("context tail = %q, want the newest message", got)
	}
}

// TestAppendCompactedContextRefusesInvalidCut verifies the checkpoint is attached
// only when its cut point lies inside the persisted active path. Invalid calls
// return an ErrCompactionCutUnsaved wrapped error, report "not appended", and
// leave the session file unchanged — there is no clamp or rewrite fallback that
// could branch off the wrong node or discard unpersisted messages.
func TestAppendCompactedContextRefusesInvalidCut(t *testing.T) {
	store := newTestStore(t)
	header, entries := saveLinear(t, store, userMsg("one"), assistantMsg("two"))

	checkRefused := func(label string, leaf string, msgs agentcore.MessageList) {
		t.Helper()
		before, _ := os.ReadFile(filepath.Join(store.Dir(), FileName(header.ID)))
		gotLeaf, appended, err := store.AppendCompactedContext(header, leaf, msgs)
		if err == nil || !errors.Is(err, ErrCompactionCutUnsaved) {
			t.Errorf("%s: err = %v, want ErrCompactionCutUnsaved", label, err)
		}
		if appended || gotLeaf != "" {
			t.Errorf("%s: appended=%v leaf=%q, want false and empty", label, appended, gotLeaf)
		}
		after, _ := os.ReadFile(filepath.Join(store.Dir(), FileName(header.ID)))
		if string(after) != string(before) {
			t.Errorf("%s: invalid cut modified the session file", label)
		}
	}

	checkRefused("no covered count", TipLeaf(entries), agentcore.MessageList{
		compactedMsg("no count", 0), entries[1].Message,
	})
	checkRefused("over-count", TipLeaf(entries), agentcore.MessageList{
		compactedMsg("over-counted", 99), entries[1].Message,
	})
	checkRefused("no checkpoint", TipLeaf(entries), agentcore.MessageList{entries[0].Message})
	checkRefused("empty", TipLeaf(entries), nil)
	checkRefused("empty path", "", agentcore.MessageList{compactedMsg("s", 1)})
	checkRefused("wrong leaf", "missing-leaf", agentcore.MessageList{compactedMsg("s", 1)})
}

// TestAppendCompactedContextAfterResume verifies a second compaction attaches at
// the right node. Once a session has been resumed, its context starts at the
// previous checkpoint while the file still holds the summarized history, so the cut
// point must be translated into a position on the on-disk path — otherwise the new
// checkpoint branches off the wrong message and silently drops both the earlier
// checkpoint and the messages between them.
func TestAppendCompactedContextAfterResume(t *testing.T) {
	store := newTestStore(t)
	header, entries := saveLinear(t, store, userMsg("one"), assistantMsg("two"), userMsg("three"), assistantMsg("four"))

	// First compaction: summarize the first two, keep the last two.
	first := agentcore.MessageList{
		compactedMsg("summary one", 2),
		entries[2].Message,
		entries[3].Message,
	}
	leaf, appended, err := store.AppendCompactedContext(header, TipLeaf(entries), first)
	if err != nil || !appended {
		t.Fatalf("first compaction: appended=%v err=%v", appended, err)
	}

	// Resume: the context is checkpoint one + the two kept messages.
	_, path, err := store.LoadPath(header.ID)
	if err != nil {
		t.Fatalf("LoadPath: %v", err)
	}
	ctx := MessagesSinceLastCompaction(Messages(path))
	if len(ctx) != 3 {
		t.Fatalf("resumed context = %d messages, want 3", len(ctx))
	}

	// Second compaction over the resumed context: compress the checkpoint and the
	// first kept message, keep "four".
	second := agentcore.MessageList{
		compactedMsg("summary two", 2),
		ctx[2],
	}
	leaf2, appended, err := store.AppendCompactedContext(header, leaf, second)
	if err != nil || !appended {
		t.Fatalf("second compaction: appended=%v err=%v", appended, err)
	}

	_, path2, err := store.LoadPath(header.ID)
	if err != nil {
		t.Fatalf("LoadPath after second compaction: %v", err)
	}
	if got := path2[len(path2)-1].ID; got != leaf2 {
		t.Errorf("path tip = %q, want the new leaf %q", got, leaf2)
	}
	ctx2 := MessagesSinceLastCompaction(Messages(path2))
	if len(ctx2) != 2 {
		t.Fatalf("context after the second compaction = %d messages, want 2 (checkpoint + kept)", len(ctx2))
	}
	if cp, ok := ctx2[0].(agentcore.CompactionMessage); !ok || cp.Summary != "summary two" {
		t.Errorf("context should start with the newest checkpoint, got %+v", ctx2[0])
	}
	if got := agentcore.ContentToText(ctx2[1].(agentcore.AssistantMessage).Content); got != "four" {
		t.Errorf("context tail = %q, want the retained message", got)
	}
	// The first checkpoint is still history on the path (nothing was re-parented
	// into a sibling branch), and all original history is still on disk.
	joined := ""
	for _, e := range path2 {
		if m, ok := e.Message.(agentcore.CompactionMessage); ok {
			joined += m.Summary + "|"
		}
	}
	if !strings.Contains(joined, "summary one") {
		t.Errorf("the earlier checkpoint should remain in the history: %s", joined)
	}
	_, all, err := store.LoadEntries(header.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if len(all) < len(entries)+len(first)+len(second) {
		t.Errorf("file holds %d entries, want at least %d", len(all), len(entries)+len(first)+len(second))
	}
}

// TestAppendCompactedContextForkIsolation verifies a forked session attaches a
// compaction checkpoint into its own file without touching the source session,
// and drops nothing: the summarized prefix stays on the fork's disk.
func TestAppendCompactedContextForkIsolation(t *testing.T) {
	store := newTestStore(t)
	header, entries := saveLinear(t, store, userMsg("one"), assistantMsg("two"), userMsg("three"))
	sourceLeaf := TipLeaf(entries)
	sourceBefore, err := os.ReadFile(filepath.Join(store.Dir(), FileName(header.ID)))
	if err != nil {
		t.Fatalf("read source file: %v", err)
	}

	forkHeader, forkEntries, err := store.Fork(header.ID, sourceLeaf, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if len(forkEntries) != len(entries) {
		t.Fatalf("fork entries = %d, want %d (full clone)", len(forkEntries), len(entries))
	}

	leaf, appended, err := store.AppendCompactedContext(forkHeader, sourceLeaf, agentcore.MessageList{
		compactedMsg("summary on fork", 2), entries[2].Message,
	})
	if err != nil || !appended {
		t.Fatalf("fork attach with its own leaf: appended=%v err=%v", appended, err)
	}
	// The fork's active path now starts at its own checkpoint and keeps history.
	_, path, err := store.LoadPath(forkHeader.ID)
	if err != nil {
		t.Fatalf("LoadPath fork: %v", err)
	}
	if got := path[len(path)-1].ID; got != leaf {
		t.Errorf("fork path tip = %q, want %q", got, leaf)
	}
	if _, ok := path[2].Message.(agentcore.CompactionMessage); !ok {
		t.Errorf("fork checkpoint should follow the summarized prefix, got %T at index 2", path[2].Message)
	}
	ctx := MessagesSinceLastCompaction(Messages(path))
	if len(ctx) != 2 {
		t.Fatalf("fork resumed context = %d messages, want 2 (checkpoint + kept)", len(ctx))
	}
	// The source session is untouched by the fork's compaction write.
	sourceAfter, err := os.ReadFile(filepath.Join(store.Dir(), FileName(header.ID)))
	if err != nil {
		t.Fatalf("read source file after fork attach: %v", err)
	}
	if string(sourceAfter) != string(sourceBefore) {
		t.Error("attaching a checkpoint on the fork modified the source session file")
	}
}

// TestAppendCompactedContextStaleBranchCutRefused verifies a cut that reaches
// past the stale sibling branch named by leafID is refused instead of being
// clamped to that branch's tip: attaching there would fold messages that belong
// to a different branch's context.
func TestAppendCompactedContextStaleBranchCutRefused(t *testing.T) {
	store := newTestStore(t)
	header, entries := saveLinear(t, store, userMsg("main-one"), assistantMsg("main-two"), userMsg("main-three"))
	staleLeaf := TipLeaf(entries)

	// Create an active sibling branch two entries long; the old three-entry
	// branch becomes an abandoned sibling.
	if _, err := store.AppendBranch(header, entries[0].ID, agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("branch prompt")}},
	}); err != nil {
		t.Fatalf("AppendBranch: %v", err)
	}

	before, err := os.ReadFile(filepath.Join(store.Dir(), FileName(header.ID)))
	if err != nil {
		t.Fatalf("read session file: %v", err)
	}
	// The stale branch holds 3 entries; covered=4 would reach past its tip.
	gotLeaf, appended, err := store.AppendCompactedContext(header, staleLeaf, agentcore.MessageList{
		compactedMsg("stale branch summary", 4), entries[2].Message,
	})
	if err == nil || !errors.Is(err, ErrCompactionCutUnsaved) {
		t.Fatalf("err = %v, want ErrCompactionCutUnsaved for a cut past the stale branch", err)
	}
	if appended || gotLeaf != "" {
		t.Errorf("appended=%v leaf=%q, want false and empty", appended, gotLeaf)
	}
	after, err := os.ReadFile(filepath.Join(store.Dir(), FileName(header.ID)))
	if err != nil {
		t.Fatalf("read session file after refusal: %v", err)
	}
	if string(after) != string(before) {
		t.Error("a refused stale-branch cut modified the session file")
	}
}

// TestResumeContextAnchorsLegacyCheckpoint verifies a resumed context that starts
// at a checkpoint whose tail has no user turn gains exactly one carry-forward
// anchor — copied from the newest real request before the checkpoint, or from
// the checkpoint's last verbatim request when the prefix has none. The anchor is
// appended under the checkpoint so the on-disk active path carries it, and a
// second resume is a no-op.
func TestResumeContextAnchorsLegacyCheckpoint(t *testing.T) {
	t.Run("anchor copied from prefix request and persisted", func(t *testing.T) {
		store := newTestStore(t)
		header, entries := saveLinear(t, store,
			userMsg("ORIGINAL_REQUEST"),
			assistantMsg("work"),
			compactedMsg("summary", 2),
			assistantMsg("tail reply"),
		)
		resumed, err := ResumeContext(store, header, TipLeaf(entries), Messages(entries))
		if err != nil {
			t.Fatalf("ResumeContext: %v", err)
		}
		if len(resumed.Messages) != 3 {
			t.Fatalf("resumed context = %d messages, want checkpoint + anchor + tail: %+v", len(resumed.Messages), resumed.Messages)
		}
		if _, ok := resumed.Messages[0].(agentcore.CompactionMessage); !ok {
			t.Fatalf("context[0] = %T, want checkpoint", resumed.Messages[0])
		}
		anchor, ok := resumed.Messages[1].(agentcore.UserMessage)
		if !ok || !anchor.IsCompactionCarryForward() || agentcore.ContentToText(anchor.Content) != "ORIGINAL_REQUEST" {
			t.Fatalf("context[1] = %#v, want carry-forward copy of ORIGINAL_REQUEST", resumed.Messages[1])
		}
		if resumed.Leaf == TipLeaf(entries) {
			t.Error("ResumeContext did not advance the leaf past the synthesized anchor")
		}
		// The persisted active path now holds checkpoint -> anchor -> tail.
		_, path, err := store.LoadPath(header.ID)
		if err != nil {
			t.Fatalf("LoadPath: %v", err)
		}
		if got := len(path); got != 5 {
			t.Fatalf("active path = %d entries, want 5 (2 summarized + checkpoint + anchor + tail): %+v", got, path)
		}
		for _, e := range path {
			if u, ok := e.Message.(agentcore.UserMessage); ok && u.IsCompactionCarryForward() {
				if got := agentcore.ContentToText(u.Content); got != "ORIGINAL_REQUEST" {
					t.Errorf("persisted anchor = %q, want ORIGINAL_REQUEST", got)
				}
			}
		}
		// A second resume is a no-op: the tail already carries the anchor.
		_, entries2, err := store.LoadPath(header.ID)
		if err != nil {
			t.Fatalf("LoadPath second: %v", err)
		}
		again, err := ResumeContext(store, header, TipLeaf(entries2), Messages(entries2))
		if err != nil {
			t.Fatalf("second ResumeContext: %v", err)
		}
		if len(again.Messages) != 3 || again.Leaf != resumed.Leaf {
			t.Fatalf("second resume = (%d messages, leaf %q), want unchanged (3, %q)", len(again.Messages), again.Leaf, resumed.Leaf)
		}
		n := 0
		for _, m := range again.Messages {
			if u, ok := m.(agentcore.UserMessage); ok && u.IsCompactionCarryForward() {
				n++
			}
		}
		if n != 1 {
			t.Errorf("carry-forward anchors after second resume = %d, want 1", n)
		}
	})

	t.Run("legacy verbatim fallback when prefix has no user", func(t *testing.T) {
		store := newTestStore(t)
		cp := agentcore.CompactionMessage{
			RoleField:       agentcore.RoleCompaction,
			Summary:         "summary",
			CoveredMessages: 2,
			UserInstructions: &agentcore.UserInstructionBlock{
				Verbatim: []string{"first ask", "LAST_VERBATIM_ASK"},
			},
		}
		header, entries := saveLinear(t, store, assistantMsg("a"), assistantMsg("b"), cp, assistantMsg("tail"))
		resumed, err := ResumeContext(store, header, TipLeaf(entries), Messages(entries))
		if err != nil {
			t.Fatalf("ResumeContext: %v", err)
		}
		if len(resumed.Messages) != 3 {
			t.Fatalf("resumed context = %d messages, want checkpoint + anchor + tail", len(resumed.Messages))
		}
		u, ok := resumed.Messages[1].(agentcore.UserMessage)
		if !ok || !u.IsCompactionCarryForward() || agentcore.ContentToText(u.Content) != "LAST_VERBATIM_ASK" {
			t.Fatalf("anchor = %#v, want the last verbatim request", resumed.Messages[1])
		}
	})

	t.Run("tail with real user suppresses anchor", func(t *testing.T) {
		store := newTestStore(t)
		header, entries := saveLinear(t, store,
			userMsg("old ask"), compactedMsg("summary", 1), userMsg("KEPT_TAIL_ASK"), assistantMsg("reply"),
		)
		resumed, err := ResumeContext(store, header, TipLeaf(entries), Messages(entries))
		if err != nil {
			t.Fatalf("ResumeContext: %v", err)
		}
		if resumed.Leaf != TipLeaf(entries) {
			t.Error("anchor-free resume must not rewrite the session")
		}
		for _, m := range resumed.Messages {
			if u, ok := m.(agentcore.UserMessage); ok && u.IsCompactionCarryForward() {
				t.Fatalf("tail already had a real user but ResumeContext inserted an anchor: %+v", resumed.Messages)
			}
		}
	})

	t.Run("uncompacted history is returned whole", func(t *testing.T) {
		store := newTestStore(t)
		header, entries := saveLinear(t, store, userMsg("one"), assistantMsg("two"))
		resumed, err := ResumeContext(store, header, TipLeaf(entries), Messages(entries))
		if err != nil {
			t.Fatalf("ResumeContext: %v", err)
		}
		if len(resumed.Messages) != 2 || resumed.Leaf != TipLeaf(entries) {
			t.Fatalf("uncompacted resume = (%d messages, leaf %q), want 2 and unchanged", len(resumed.Messages), resumed.Leaf)
		}
	})
}
