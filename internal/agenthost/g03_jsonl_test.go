package agenthost

// Tests for the session JSONL the host writes (spec-tui-host-split §9, G03).
//
// The comparison is against the legacy persistence sequence: an attachable
// AppendCompactedContext plus an AppendBranch tail, with Save kept only as the
// legacy fallback when a checkpoint cannot be attached. Both drivers are fed the same message lists, so
// the two files must describe the same tree: same entry order, same edges once
// the generated ids are normalised, same message payloads, the same checkpoint
// cut points, and the same mount point for a second compaction. Entry ids are
// random per write, which is exactly why the comparison builds an old→new id
// map first and rewrites id and parentId together.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/session"
)

// legacyCursor is the old front-end's persistence bookkeeping, kept here as the
// reference driver: a branch append for the tail, and the shared
// cli.PersistCompactedContext rewrite once a compaction moved the context.
type legacyCursor struct {
	header    session.SessionHeader
	curLeaf   string
	persisted int
	compacted bool
}

func (l *legacyCursor) persist(store *session.Store, msgs agentcore.MessageList) error {
	if l.compacted || l.persisted > len(msgs) {
		l.header.UpdatedAt = time.Now().UTC()
		leaf, appended, err := store.AppendCompactedContext(l.header, l.curLeaf, msgs)
		if err != nil {
			return err
		}
		if !appended {
			if err := store.Save(l.header, msgs); err != nil {
				return err
			}
			_, entries, err := store.LoadEntries(l.header.ID)
			if err != nil {
				return err
			}
			leaf = session.TipLeaf(entries)
		}
		l.persisted = len(msgs)
		l.curLeaf = leaf
		l.compacted = false
		return nil
	}
	tail := msgs[l.persisted:]
	if len(tail) == 0 {
		return nil
	}
	l.header.UpdatedAt = time.Now().UTC()
	leaf, err := store.AppendBranch(l.header, l.curLeaf, tail)
	if err != nil {
		return err
	}
	l.curLeaf = leaf
	l.persisted = len(msgs)
	return nil
}

// assistantMsg builds an assistant message with a stop reason and usage, so the
// comparison covers both persisted fields.
func assistantMsg(text, stop string, in, out int) agentcore.Message {
	return agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
		StopReason: stop,
		Usage:      &agentcore.Usage{InputTokens: in, OutputTokens: out},
	}
}

func toolResultMsg(callID, text string) agentcore.Message {
	return agentcore.ToolResultMessage{
		RoleField:  agentcore.RoleToolResult,
		ToolCallID: callID,
		ToolName:   "bash",
		Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
	}
}

// TestG03_JSONLTreeShape drives the same conversation — two turns, a compaction
// over the first, another turn, a second compaction whose cut point is measured
// inside the compacted context, and a final tail — through the legacy driver and
// through the host, then compares the two session files structurally.
func TestG03_JSONLTreeShape(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	now := time.Now().UTC()
	legacy := &legacyCursor{header: session.SessionHeader{
		ID:        "legacy-ref",
		CreatedAt: now,
		UpdatedAt: now,
		Model:     "test-model",
		Provider:  "test-provider",
	}}
	h := newPersistHost(t, store)
	hostID := h.binding.header.ID

	// step persists the same context through both drivers. The host is told a
	// compaction happened the way the loop would (OnHistoryCommit setting
	// binding.compacted, or the manual path).
	step := func(t *testing.T, label string, msgs agentcore.MessageList, compacted bool) {
		t.Helper()
		legacy.compacted = compacted
		if err := legacy.persist(store, msgs); err != nil {
			t.Fatalf("%s: legacy persist: %v", label, err)
		}
		h.binding.agentCtx.Messages = msgs
		h.binding.compacted = compacted
		if err := h.persist(); err != nil {
			t.Fatalf("%s: host persist: %v", label, err)
		}
	}

	// Turn 1: a user message, an assistant answer that called a tool, the tool
	// result, and the follow-up user message.
	turn1 := agentcore.MessageList{
		userMsg("u1"),
		assistantMsg("a1", agentcore.StopReasonToolUse, 11, 7),
		toolResultMsg("call-1", "tool output"),
		userMsg("u2"),
	}
	step(t, "turn 1", turn1, false)

	// Compaction 1: a checkpoint over the whole first turn plus the retained tail.
	compact1 := agentcore.MessageList{
		compactionMsg("first summary", 4),
		userMsg("u3"),
	}
	step(t, "compaction 1", compact1, true)

	// Turn 2: one more assistant answer appended under the checkpoint's tail.
	turn2 := append(append(agentcore.MessageList{}, compact1...), assistantMsg("a2", agentcore.StopReasonEndTurn, 21, 5))
	step(t, "turn 2", turn2, false)

	// Compaction 2: the context starts at the previous checkpoint, so the cut
	// point (2 messages) is measured inside it — the mount point has to be
	// translated back onto the active path.
	compact2 := agentcore.MessageList{
		compactionMsg("second summary", 2),
		userMsg("u4"),
	}
	step(t, "compaction 2", compact2, true)

	// Turn 3: a final plain tail.
	turn3 := append(append(agentcore.MessageList{}, compact2...), userMsg("u5"))
	step(t, "turn 3", turn3, false)

	legacyEntries := loadEntries(t, store, "legacy-ref")
	hostEntries := loadEntries(t, store, hostID)

	// Both files are JSONL: a header line then one JSON object per entry.
	checkJSONL(t, filepath.Join(store.Dir(), session.FileName("legacy-ref")))
	checkJSONL(t, filepath.Join(store.Dir(), session.FileName(hostID)))

	if len(legacyEntries) != len(hostEntries) {
		t.Fatalf("entry counts differ: legacy %d, host %d", len(legacyEntries), len(hostEntries))
	}
	if len(hostEntries) == 0 {
		t.Fatal("the host wrote no entries")
	}

	// Rewrite both trees into id-independent shapes and compare. Rewriting id and
	// parentId together is what makes the edge sets comparable at all: the ids
	// themselves are freshly generated on every write.
	legacyShape := shapeOf(legacyEntries)
	hostShape := shapeOf(hostEntries)
	if len(legacyShape) != len(hostShape) {
		t.Fatalf("shape lengths differ: %d vs %d", len(legacyShape), len(hostShape))
	}
	for i := range legacyShape {
		if legacyShape[i] != hostShape[i] {
			t.Fatalf("entry %d differs:\n legacy %s\n host   %s", i, legacyShape[i], hostShape[i])
		}
	}

	// Edges: (parent index → child index) pairs, sorted, must be identical.
	legacyEdges := edgeSet(t, legacyEntries)
	hostEdges := edgeSet(t, hostEntries)
	if legacyEdges != hostEdges {
		t.Fatalf("edge sets differ:\n legacy %s\n host   %s", legacyEdges, hostEdges)
	}

	// Entry order, roles and payloads, checked explicitly rather than through the
	// shape string, so a failure names the field.
	wantRoles := []string{
		agentcore.RoleUser,      // u1
		agentcore.RoleAssistant, // a1
		agentcore.RoleToolResult,
		agentcore.RoleUser,       // u2
		agentcore.RoleCompaction, // first summary
		agentcore.RoleUser,       // u3
		agentcore.RoleAssistant,  // a2
		agentcore.RoleCompaction, // second summary
		agentcore.RoleUser,       // u4
		agentcore.RoleUser,       // u5
	}
	if len(hostEntries) != len(wantRoles) {
		t.Fatalf("host entries = %d, want %d: %v", len(hostEntries), len(wantRoles), hostShape)
	}
	for i, want := range wantRoles {
		if got := hostEntries[i].Message.Role(); got != want {
			t.Fatalf("entry %d role = %q, want %q", i, got, want)
		}
	}

	// Assistant payload: content, stop reason and usage survive the round trip.
	a1, ok := hostEntries[1].Message.(agentcore.AssistantMessage)
	if !ok {
		t.Fatalf("entry 1 is %T, want AssistantMessage", hostEntries[1].Message)
	}
	if got := agentcore.ContentToText(a1.Content); got != "a1" {
		t.Fatalf("assistant content = %q, want a1", got)
	}
	if a1.StopReason != agentcore.StopReasonToolUse {
		t.Fatalf("stopReason = %q, want %q", a1.StopReason, agentcore.StopReasonToolUse)
	}
	if a1.Usage == nil || a1.Usage.InputTokens != 11 || a1.Usage.OutputTokens != 7 {
		t.Fatalf("usage = %+v, want 11/7", a1.Usage)
	}

	// A compaction entry keeps its summary and its cut point.
	cp1, ok := hostEntries[4].Message.(agentcore.CompactionMessage)
	if !ok {
		t.Fatalf("entry 4 is %T, want CompactionMessage", hostEntries[4].Message)
	}
	if cp1.Summary != "first summary" || cp1.CoveredMessages != 4 {
		t.Fatalf("first checkpoint = (%q, covered %d), want (first summary, 4)", cp1.Summary, cp1.CoveredMessages)
	}
	cp2, ok := hostEntries[7].Message.(agentcore.CompactionMessage)
	if !ok {
		t.Fatalf("entry 7 is %T, want CompactionMessage", hostEntries[7].Message)
	}
	if cp2.Summary != "second summary" || cp2.CoveredMessages != 2 {
		t.Fatalf("second checkpoint = (%q, covered %d), want (second summary, 2)", cp2.Summary, cp2.CoveredMessages)
	}

	// Mount points. The first checkpoint hangs off the last message it summarized
	// (u2, entry 3). The second one is measured inside the compacted context, so
	// its mount point is u3 (entry 5) — the second entry after the first
	// checkpoint, not the second entry of the file.
	if got := parentIndex(t, hostEntries, 4); got != 3 {
		t.Fatalf("first checkpoint mounts on entry %d, want 3 (u2, the last summarized message)", got)
	}
	if got := parentIndex(t, hostEntries, 7); got != 5 {
		t.Fatalf("second checkpoint mounts on entry %d, want 5 (u3, the cut point inside the compacted context)", got)
	}

	// And the active leaf path still reads as the conversation the model holds:
	// the whole conversation replays, while the context starts at the last
	// checkpoint and runs to the tip.
	_, path, err := store.LoadPath(hostID)
	if err != nil {
		t.Fatalf("LoadPath: %v", err)
	}
	msgs := session.Messages(path)
	// The path to the tip is the live conversation. The second compaction mounted
	// cp2 as a sibling of the assistant answer that preceded it (the synthetic
	// context it was taken over dropped that answer), so the file holds one
	// abandoned entry the active path does not walk.
	if len(msgs) != len(hostEntries)-1 {
		t.Fatalf("replayed history = %d messages, want %d (the file holds %d entries, one abandoned)",
			len(msgs), len(hostEntries)-1, len(hostEntries))
	}
	tail := session.MessagesSinceLastCompaction(msgs)
	if len(tail) != 3 {
		t.Fatalf("context since the last checkpoint = %d messages, want 3 (checkpoint + u4 + u5)", len(tail))
	}
	if _, ok := tail[0].(agentcore.CompactionMessage); !ok {
		t.Fatalf("resumed context starts with %T, want the second checkpoint", tail[0])
	}
	if got := agentcore.ContentToText(tail[1].(agentcore.UserMessage).Content); got != "u4" {
		t.Fatalf("context after the checkpoint starts with %q, want u4", got)
	}
}

// loadEntries reads a stored session's entries.
func loadEntries(t *testing.T, store *session.Store, id string) []session.Entry {
	t.Helper()
	_, entries, err := store.LoadEntries(id)
	if err != nil {
		t.Fatalf("LoadEntries(%q): %v", id, err)
	}
	return entries
}

// shapeOf turns a session tree into id-independent strings: each entry's parent
// index (rewritten from its parentId) plus a digest of its message payload.
func shapeOf(entries []session.Entry) []string {
	index := make(map[string]int, len(entries))
	for i, e := range entries {
		index[e.ID] = i
	}
	out := make([]string, 0, len(entries))
	for i, e := range entries {
		parent := -1
		if e.ParentID != "" {
			p, ok := index[e.ParentID]
			if !ok {
				parent = -2 // a parent that is not in the file
			} else {
				parent = p
			}
		}
		out = append(out, fmt.Sprintf("%d<-%d %s", i, parent, payloadOf(e.Message)))
	}
	return out
}

// payloadOf renders the fields G03 compares, per message kind.
func payloadOf(m agentcore.Message) string {
	switch v := m.(type) {
	case agentcore.UserMessage:
		return "user:" + agentcore.ContentToText(v.Content)
	case agentcore.AssistantMessage:
		usage := ""
		if v.Usage != nil {
			usage = fmt.Sprintf("%d/%d", v.Usage.InputTokens, v.Usage.OutputTokens)
		}
		return fmt.Sprintf("assistant:%s:%s:%s", agentcore.ContentToText(v.Content), v.StopReason, usage)
	case agentcore.ToolResultMessage:
		return fmt.Sprintf("tool:%s:%s", v.ToolCallID, agentcore.ContentToText(v.Content))
	case agentcore.CompactionMessage:
		return fmt.Sprintf("compaction:%s:covered=%d", v.Summary, v.CoveredMessages)
	default:
		return fmt.Sprintf("%T", m)
	}
}

// edgeSet renders every (parent index → child index) pair, sorted, so two trees
// can be compared by their shape rather than their generated ids.
func edgeSet(t *testing.T, entries []session.Entry) string {
	t.Helper()
	index := make(map[string]int, len(entries))
	for i, e := range entries {
		index[e.ID] = i
	}
	edges := make([]string, 0, len(entries))
	for i, e := range entries {
		parent := -1
		if e.ParentID != "" {
			p, ok := index[e.ParentID]
			if !ok {
				parent = -2
			} else {
				parent = p
			}
		}
		edges = append(edges, fmt.Sprintf("%d->%d", parent, i))
	}
	// Entries are written in order and the parent always precedes the child, so
	// the list is already sorted by child index; keep it stable anyway.
	for i := 1; i < len(edges); i++ {
		for j := i; j > 0 && edges[j] < edges[j-1]; j-- {
			edges[j], edges[j-1] = edges[j-1], edges[j]
		}
	}
	return strings.Join(edges, ",")
}

// parentIndex resolves entry i's parentId to its index, failing when the parent
// is missing from the file.
func parentIndex(t *testing.T, entries []session.Entry, i int) int {
	t.Helper()
	index := make(map[string]int, len(entries))
	for j, e := range entries {
		index[e.ID] = j
	}
	if entries[i].ParentID == "" {
		t.Fatalf("entry %d has no parent, want one", i)
	}
	p, ok := index[entries[i].ParentID]
	if !ok {
		t.Fatalf("entry %d's parent %q is not in the file", i, entries[i].ParentID)
	}
	return p
}

// checkJSONL proves the file is line-delimited JSON: a header object on line 1
// and one decodable JSON object per remaining line.
func checkJSONL(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) < 2 {
		t.Fatalf("%s has %d lines, want a header line plus entries", path, len(lines))
	}
	for i, line := range lines {
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("%s line %d is not JSON: %v", path, i+1, err)
		}
		if i == 0 {
			if _, ok := obj["version"]; !ok {
				t.Fatalf("%s line 1 has no version field: %v", path, obj)
			}
			continue
		}
		if _, ok := obj["id"]; !ok {
			t.Fatalf("%s line %d has no id: %v", path, i+1, obj)
		}
		if _, ok := obj["message"]; !ok {
			t.Fatalf("%s line %d has no message: %v", path, i+1, obj)
		}
	}
}

// TestG03_JSONLOnlyAppendsTail proves the tail path appends rather than
// rewriting: the existing entry ids survive a later turn, and the new entries
// descend from the previous leaf.
func TestG03_JSONLOnlyAppendsTail(t *testing.T) {
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	h := newPersistHost(t, store)
	id := h.binding.header.ID

	h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("u1"), assistantMsg("a1", agentcore.StopReasonEndTurn, 3, 4)}
	if err := h.persist(); err != nil {
		t.Fatalf("persist: %v", err)
	}
	first := loadEntries(t, store, id)
	if len(first) != 2 {
		t.Fatalf("entries after turn 1 = %d, want 2", len(first))
	}
	leaf := h.binding.curLeaf
	if leaf != first[1].ID {
		t.Fatalf("curLeaf = %q, want the last entry %q", leaf, first[1].ID)
	}

	h.binding.agentCtx.Messages = append(h.binding.agentCtx.Messages, userMsg("u2"))
	if err := h.persist(); err != nil {
		t.Fatalf("persist: %v", err)
	}
	second := loadEntries(t, store, id)
	if len(second) != 3 {
		t.Fatalf("entries after turn 2 = %d, want 3", len(second))
	}
	// The two original entries are untouched — same ids, same parent links.
	for i := range first {
		if second[i].ID != first[i].ID || second[i].ParentID != first[i].ParentID {
			t.Fatalf("entry %d was rewritten: %+v, was %+v", i, second[i], first[i])
		}
	}
	// The new entry descends from the previous leaf, in order.
	if second[2].ParentID != first[1].ID {
		t.Fatalf("new entry's parent = %q, want the previous leaf %q", second[2].ParentID, first[1].ID)
	}
	if h.binding.curLeaf != second[2].ID {
		t.Fatalf("curLeaf = %q, want the new tip %q", h.binding.curLeaf, second[2].ID)
	}
}
