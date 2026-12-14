package agenthost

// Tests for the host's persistence (spec-tui-host-split §8 P3 3c, G08, G09).
//
// Two fixtures share this file. fakeSessionStore is an in-memory SessionStore
// with injectable failures: the host talks to the store through the narrow
// SessionStore port precisely so these paths can be driven through a fake — a
// failure injected here cannot reach a helper that takes the concrete
// *session.Store, which is why G09 also guards that the host never calls
// cli.PersistCompactedContext. newPersistHost assembles a real host over that
// store, so every assertion is about the code the host actually runs.

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/session"
)

// fakeSessionStore is an in-memory SessionStore whose every write and read can
// be made to fail. Entries are kept in file order per session, chained by
// parentId exactly like the real store, so the cursor arithmetic the host does
// against the returned leaf is exercised for real.
type fakeSessionStore struct {
	mu      sync.Mutex
	headers map[string]session.SessionHeader
	entries map[string][]session.Entry
	seq     int

	// Failure injection: a non-nil field makes that method return the error.
	failBranch      error
	failCompacted   error
	failSave        error
	failLoadEntries error
	failLoadPath    error
	// errMissing is what the readers return for an unknown session id.
	errMissing error

	// compactedNoAppend makes AppendCompactedContext report "cannot attach",
	// which is the precondition for the linear-Save fallback.
	compactedNoAppend bool

	// Call counters, so a test can prove a path was (or was not) taken.
	branchCalls      int
	compactedCalls   int
	saveCalls        int
	loadEntriesCalls int
	loadPathCalls    int
}

func newFakeStore() *fakeSessionStore {
	return &fakeSessionStore{
		headers:    map[string]session.SessionHeader{},
		entries:    map[string][]session.Entry{},
		errMissing: fmt.Errorf("fake store: session not found"),
	}
}

// appendLocked chains msgs as fresh entries under parentLeafID and stores the
// header, mirroring the real store's id/parentId discipline.
func (f *fakeSessionStore) appendLocked(header session.SessionHeader, parentLeafID string, msgs agentcore.MessageList) string {
	parent, leaf := parentLeafID, parentLeafID
	for _, m := range msgs {
		f.seq++
		e := session.Entry{
			ID:        fmt.Sprintf("e%d", f.seq),
			ParentID:  parent,
			Timestamp: time.Now().UTC(),
			Message:   m,
		}
		f.entries[header.ID] = append(f.entries[header.ID], e)
		parent = e.ID
		leaf = e.ID
	}
	f.headers[header.ID] = header
	return leaf
}

func (f *fakeSessionStore) AppendBranch(header session.SessionHeader, parentLeafID string, msgs agentcore.MessageList) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.branchCalls++
	if f.failBranch != nil {
		return "", f.failBranch
	}
	return f.appendLocked(header, parentLeafID, msgs), nil
}

func (f *fakeSessionStore) AppendCompactedContext(header session.SessionHeader, leafID string, msgs agentcore.MessageList) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.compactedCalls++
	if f.failCompacted != nil {
		return "", false, f.failCompacted
	}
	if f.compactedNoAppend {
		return "", false, nil
	}
	return f.appendLocked(header, leafID, msgs), true, nil
}

func (f *fakeSessionStore) Save(header session.SessionHeader, msgs agentcore.MessageList) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saveCalls++
	if f.failSave != nil {
		return f.failSave
	}
	// A Save rewrites the file as one linear chain, so every entry id is fresh.
	f.entries[header.ID] = nil
	f.appendLocked(header, "", msgs)
	return nil
}

func (f *fakeSessionStore) LoadEntries(id string) (session.SessionHeader, []session.Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loadEntriesCalls++
	if f.failLoadEntries != nil {
		return session.SessionHeader{}, nil, f.failLoadEntries
	}
	header, ok := f.headers[id]
	if !ok {
		return session.SessionHeader{}, nil, f.errMissing
	}
	return header, append([]session.Entry(nil), f.entries[id]...), nil
}

func (f *fakeSessionStore) LoadPath(id string) (session.SessionHeader, []session.Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loadPathCalls++
	if f.failLoadPath != nil {
		return session.SessionHeader{}, nil, f.failLoadPath
	}
	header, ok := f.headers[id]
	if !ok {
		return session.SessionHeader{}, nil, f.errMissing
	}
	return header, append([]session.Entry(nil), f.entries[id]...), nil
}

func (f *fakeSessionStore) Summaries(limit int) ([]session.SessionSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]session.SessionSummary, 0, len(f.headers))
	for id, header := range f.headers {
		out = append(out, session.SessionSummary{Header: header, Preview: id})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Header.ID < out[j].Header.ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeSessionStore) Exists(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.headers[id]
	return ok
}

// textReplyProvider is a Provider whose one streamed turn is a fixed text
// answer: enough for a run to complete and reach the run-end persist without
// pulling in a tool batch.
type textReplyProvider struct{ text string }

func (p *textReplyProvider) Name() string             { return "text-reply" }
func (p *textReplyProvider) Models() []provider.Model { return nil }

func (p *textReplyProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	msg := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent(p.text)},
	}
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}})
		_ = s.Emit(ctx, provider.StreamTextEvent{Partial: msg})
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		s.Close()
	}()
	return s, nil
}

// entryCount is how many entries the session currently has on disk.
func (f *fakeSessionStore) entryCount(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.entries[id])
}

// newPersistHost assembles a real host whose session store is store. PIGO_HOME
// points at a temp dir so the trust store and the command catalog read nothing
// from the real ~/.pigo.
func newPersistHost(t *testing.T, store SessionStore) *agentHost {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{Model: "test-model", ProviderName: "test-provider", SessionStore: store}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	return h.(*agentHost)
}

// userMsg builds one plain user message; the persistence tests only need a
// distinguishable body per message.
func userMsg(text string) agentcore.Message {
	return agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(text)},
	}
}

// compactionMsg builds a checkpoint over covered messages.
func compactionMsg(summary string, covered int) agentcore.Message {
	return agentcore.CompactionMessage{
		RoleField:       agentcore.RoleCompaction,
		Summary:         summary,
		CoveredMessages: covered,
	}
}

// TestG09_PersistPaths covers the three persistence paths the host inlines
// (spec §8 P3 3c): the plain tail append, the attachable compaction checkpoint,
// and the linear-Save fallback that only runs when the checkpoint cannot be
// attached. Each path is built from its own precondition — they are not
// additive branches, so stacking them would test nothing.
func TestG09_PersistPaths(t *testing.T) {
	t.Run("the host never delegates to the shared persistence helper", func(t *testing.T) {
		// The failure injection below only works because the host writes through
		// the narrow SessionStore port. A host that called the shared helper (which
		// takes the concrete *session.Store) would compile fine and silently make
		// every injected failure unreachable, so the guard is a source check —
		// parsed, not grepped, so a comment or a string cannot trip it.
		fset := token.NewFileSet()
		entries, err := os.ReadDir(".")
		if err != nil {
			t.Fatalf("read package dir: %v", err)
		}
		scanned := 0
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			scanned++
			file, err := parser.ParseFile(fset, name, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", name, err)
			}
			ast.Inspect(file, func(n ast.Node) bool {
				// An identifier covers both a bare name and the Sel half of
				// cli.PersistCompactedContext, and skips comments and strings.
				if id, ok := n.(*ast.Ident); ok {
					for _, forbidden := range []string{"PersistCompactedContext", "PersistTurn"} {
						if id.Name == forbidden {
							t.Errorf("%s references %s: the host must inline the three persistence steps "+
								"so a failure can be injected through SessionStore", name, forbidden)
						}
					}
				}
				return true
			})
		}
		if scanned == 0 {
			t.Fatal("scanned no source files: the guard would pass vacuously")
		}
	})

	t.Run("tail append", func(t *testing.T) {
		store := newFakeStore()
		h := newPersistHost(t, store)
		m := h.binding.agentCtx.Messages

		// First turn: two messages become two chained entries.
		h.binding.agentCtx.Messages = append(m, userMsg("u1"), userMsg("u2"))
		if err := h.persist(); err != nil {
			t.Fatalf("persist: %v", err)
		}
		id := h.binding.header.ID
		if got := store.entryCount(id); got != 2 {
			t.Fatalf("entries after the first persist = %d, want 2", got)
		}
		leaf1 := h.binding.curLeaf
		if leaf1 == "" || h.binding.persisted != 2 {
			t.Fatalf("cursor after the first persist = (%q, %d), want a leaf and 2", leaf1, h.binding.persisted)
		}

		// A failing append must not advance the cursor and must not lose the tail.
		boom := fmt.Errorf("boom: branch append failed")
		store.failBranch = boom
		h.binding.agentCtx.Messages = append(h.binding.agentCtx.Messages, userMsg("u3"))
		if err := h.persist(); err == nil {
			t.Fatal("persist returned nil although AppendBranch failed")
		} else if !strings.Contains(err.Error(), "boom") {
			t.Fatalf("persist error = %v, want the injected failure", err)
		}
		if h.binding.curLeaf != leaf1 || h.binding.persisted != 2 {
			t.Fatalf("cursor moved on a failed persist: (%q, %d), want (%q, 2)",
				h.binding.curLeaf, h.binding.persisted, leaf1)
		}
		if got := store.entryCount(id); got != 2 {
			t.Fatalf("entries after the failed persist = %d, want 2", got)
		}

		// The retry appends the pending message exactly once.
		store.failBranch = nil
		if err := h.persist(); err != nil {
			t.Fatalf("persist after clearing the failure: %v", err)
		}
		if got := store.entryCount(id); got != 3 {
			t.Fatalf("entries after the retry = %d, want 3 (the failed attempt appended nothing)", got)
		}
		if h.binding.persisted != 3 {
			t.Fatalf("persisted = %d, want 3", h.binding.persisted)
		}

		// Nothing new is a no-op: no write, no new entry id.
		branches := store.branchCalls
		if err := h.persist(); err != nil {
			t.Fatalf("no-op persist: %v", err)
		}
		if store.branchCalls != branches {
			t.Fatalf("a no-op persist called AppendBranch (%d calls, was %d)", store.branchCalls, branches)
		}
		if got := store.entryCount(id); got != 3 {
			t.Fatalf("a no-op persist changed the entry count: %d", got)
		}
	})

	t.Run("attachable checkpoint", func(t *testing.T) {
		store := newFakeStore()
		h := newPersistHost(t, store)
		id := h.binding.header.ID

		// Precondition: the context begins with a checkpoint that records its cut
		// point, and there is persisted history to attach it to.
		h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("u1"), userMsg("u2"), userMsg("u3")}
		if err := h.persist(); err != nil {
			t.Fatalf("seed persist: %v", err)
		}
		leafBefore := h.binding.curLeaf

		// A compaction rewrote the context: checkpoint over the first two messages,
		// then the retained tail. Nothing has been saved yet.
		h.binding.agentCtx.Messages = agentcore.MessageList{
			compactionMsg("folded", 2),
			userMsg("u3"),
		}
		// The translator sets this on a successful CompactionEvent; the manual
		// /compact path sets it itself. Whichever wrote the context, the next
		// persist takes the checkpoint branch.
		h.binding.compacted = true

		if err := h.persist(); err != nil {
			t.Fatalf("persist: %v", err)
		}
		if store.compactedCalls != 1 {
			t.Fatalf("AppendCompactedContext calls = %d, want 1", store.compactedCalls)
		}
		if store.saveCalls != 0 {
			t.Fatalf("Save calls = %d, want 0: an attachable checkpoint must not rewrite the file", store.saveCalls)
		}
		if store.loadEntriesCalls != 0 {
			t.Fatalf("LoadEntries calls = %d, want 0 on the attachable path", store.loadEntriesCalls)
		}
		if h.binding.curLeaf == leafBefore || h.binding.curLeaf == "" {
			t.Fatalf("curLeaf = %q, want the leaf AppendCompactedContext returned", h.binding.curLeaf)
		}
		if h.binding.persisted != 2 {
			t.Fatalf("persisted = %d, want 2 (the compacted context length)", h.binding.persisted)
		}
		if h.binding.compacted {
			t.Fatal("a successful persist must consume the compacted flag")
		}
		if got := store.entryCount(id); got != 5 {
			t.Fatalf("entries = %d, want 5 (3 seeded + checkpoint + retained tail)", got)
		}

		// The compaction branch fails on AppendCompactedContext: the cursor stays
		// where it was and nothing falls back to Save.
		h.binding.agentCtx.Messages = agentcore.MessageList{compactionMsg("folded again", 2), userMsg("u4")}
		h.binding.compacted = true
		leafBefore = h.binding.curLeaf
		store.failCompacted = fmt.Errorf("boom: checkpoint attach failed")
		if err := h.persist(); err == nil {
			t.Fatal("persist returned nil although AppendCompactedContext failed")
		}
		if h.binding.curLeaf != leafBefore || h.binding.persisted != 2 {
			t.Fatalf("cursor moved on a failed checkpoint attach: (%q, %d)", h.binding.curLeaf, h.binding.persisted)
		}
		if store.saveCalls != 0 {
			t.Fatalf("Save calls = %d after a failed attach, want 0", store.saveCalls)
		}
		if got := store.entryCount(id); got != 5 {
			t.Fatalf("entries after the failed attach = %d, want 5", got)
		}
	})

	t.Run("no checkpoint falls back to Save plus LoadEntries", func(t *testing.T) {
		store := newFakeStore()
		h := newPersistHost(t, store)
		id := h.binding.header.ID

		h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("u1"), userMsg("u2")}
		if err := h.persist(); err != nil {
			t.Fatalf("seed persist: %v", err)
		}
		leafBefore := h.binding.curLeaf

		// A history without a checkpoint (an older session, or a checkpoint built
		// without a cut point) cannot be attached: the host must fall back to a
		// linear Save and recompute the cursor from the rewritten file.
		h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("linear1"), userMsg("linear2"), userMsg("linear3")}
		h.binding.compacted = true
		store.compactedNoAppend = true
		if err := h.persist(); err != nil {
			t.Fatalf("persist: %v", err)
		}
		if store.compactedCalls != 1 || store.saveCalls != 1 || store.loadEntriesCalls != 1 {
			t.Fatalf("calls = (compacted %d, save %d, loadEntries %d), want 1 of each",
				store.compactedCalls, store.saveCalls, store.loadEntriesCalls)
		}
		if h.binding.persisted != 3 {
			t.Fatalf("persisted = %d, want 3", h.binding.persisted)
		}
		// The rewritten file is linear, so its tip is the last entry.
		_, entries, _ := store.LoadEntries(id)
		if want := entries[len(entries)-1].ID; h.binding.curLeaf != want {
			t.Fatalf("curLeaf = %q, want the rewritten file's tip %q", h.binding.curLeaf, want)
		}
		if h.binding.curLeaf == leafBefore {
			t.Fatal("the Save fallback must recompute the cursor from the rewritten file")
		}

		// Save fails: the cursor must not move.
		h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("again1")}
		h.binding.compacted = true
		leafBefore = h.binding.curLeaf
		store.failSave = fmt.Errorf("boom: save failed")
		if err := h.persist(); err == nil {
			t.Fatal("persist returned nil although Save failed")
		}
		if h.binding.curLeaf != leafBefore || h.binding.persisted != 3 {
			t.Fatalf("cursor moved on a failed Save: (%q, %d)", h.binding.curLeaf, h.binding.persisted)
		}

		// Save succeeds but the cursor recompute fails: the save stands, so the
		// persist succeeded and the leaf is allowed to be empty rather than
		// failing a write that already happened.
		store.failSave = nil
		store.failLoadEntries = fmt.Errorf("boom: load failed")
		if err := h.persist(); err != nil {
			t.Fatalf("persist with a failing LoadEntries: %v", err)
		}
		if h.binding.curLeaf != "" {
			t.Fatalf("curLeaf = %q, want empty when the cursor could not be recomputed", h.binding.curLeaf)
		}
		if h.binding.persisted != 1 {
			t.Fatalf("persisted = %d, want 1 (the saved context length)", h.binding.persisted)
		}
		if got := store.entryCount(id); got != 1 {
			t.Fatalf("entries = %d after the Save, want 1", got)
		}

		// A retry with the reader working again recomputes the cursor and appends
		// only what is new — the Save is not repeated for already-saved messages.
		store.failLoadEntries = nil
		saves := store.saveCalls
		if err := h.persist(); err != nil {
			t.Fatalf("no-op persist after the fallback: %v", err)
		}
		if store.saveCalls != saves {
			t.Fatalf("a no-op persist re-saved: Save calls %d → %d", saves, store.saveCalls)
		}
		h.binding.agentCtx.Messages = append(h.binding.agentCtx.Messages, userMsg("again2"))
		if err := h.persist(); err != nil {
			t.Fatalf("tail persist after the fallback: %v", err)
		}
		if got := store.entryCount(id); got != 2 {
			t.Fatalf("entries = %d after the tail append, want 2 (no duplicate append)", got)
		}
		if h.binding.curLeaf == "" {
			t.Fatal("curLeaf is empty after a successful tail append")
		}
	})
}

// TestG09_CompactedCursorShrink proves the compaction branch is recognized even
// when the rewritten context is *shorter* than the persisted cursor — the case
// where a "cursor moved forward" test would miss it.
func TestG09_CompactedCursorShrink(t *testing.T) {
	store := newFakeStore()
	h := newPersistHost(t, store)
	h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("u1"), userMsg("u2"), userMsg("u3")}
	if err := h.persist(); err != nil {
		t.Fatalf("seed persist: %v", err)
	}
	if h.binding.persisted != 3 {
		t.Fatalf("persisted = %d, want 3", h.binding.persisted)
	}

	// The context shrank to a single checkpoint, and the compacted flag was not
	// set (an interrupted path that only replaced the list): the shrinking cursor
	// alone must route the write through the checkpoint branch.
	h.binding.agentCtx.Messages = agentcore.MessageList{compactionMsg("folded", 2)}
	if err := h.persist(); err != nil {
		t.Fatalf("persist: %v", err)
	}
	if store.compactedCalls != 1 || store.saveCalls != 0 {
		t.Fatalf("calls = (compacted %d, save %d), want the checkpoint branch", store.compactedCalls, store.saveCalls)
	}
	if h.binding.persisted != 1 {
		t.Fatalf("persisted = %d, want 1", h.binding.persisted)
	}
}

// TestG08_RunEndSaveWarning proves the run-end persist keeps a save failure out
// of Done.Err: the answer really was produced, so the run did not fail and the
// front-end reports the save as a warning beside it.
func TestG08_RunEndSaveWarning(t *testing.T) {
	store := newFakeStore()
	store.failBranch = fmt.Errorf("boom: disk full")
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "the answer"},
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })

	done := make(chan Done, 1)
	go func() {
		for ev := range h.Events() {
			if d, ok := ev.(Done); ok {
				done <- d
				return
			}
		}
	}()

	res, err := h.Submit(context.Background(), SubmitRequest{Raw: "hello"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if res.State != SubmitStarted {
		t.Fatalf("Submit state = %v, want SubmitStarted", res.State)
	}
	select {
	case d := <-done:
		if d.Err != nil {
			t.Fatalf("Done.Err = %v, want nil: a failed save did not fail the run", d.Err)
		}
		if d.SaveWarning == nil {
			t.Fatal("Done.SaveWarning = nil although the persist failed")
		}
		if !strings.Contains(d.SaveWarning.Error(), "boom") {
			t.Fatalf("Done.SaveWarning = %v, want the injected failure", d.SaveWarning)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the run never finished")
	}
}

// TestG08_SwitchPersistence covers the /new and /resume call sites: a save
// failure of the outgoing session is reported beside a switch that still
// happens, and an assembly failure leaves the current session untouched.
func TestG08_SwitchPersistence(t *testing.T) {
	ctx := context.Background()

	t.Run("/new keeps the switch and reports the save failure", func(t *testing.T) {
		store := newFakeStore()
		h := newPersistHost(t, store)
		before := h.Snapshot().Session.ID
		h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("unsaved tail")}
		store.failBranch = fmt.Errorf("boom: new save failed")

		res, err := h.NewSession(ctx)
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		if res.PreviousSaveErr == nil {
			t.Fatal("PreviousSaveErr = nil although persisting the outgoing session failed")
		}
		if !strings.Contains(res.PreviousSaveErr.Error(), "boom") {
			t.Fatalf("PreviousSaveErr = %v, want the injected failure", res.PreviousSaveErr)
		}
		after := res.View.Snapshot.Session.ID
		if after == "" || after == before {
			t.Fatalf("session id after /new = %q (was %q), want a fresh session", after, before)
		}
		if got := h.Snapshot().Session.ID; got != after {
			t.Fatalf("snapshot session id = %q, want the new session %q", got, after)
		}
	})

	t.Run("/resume keeps the switch and reports the save failure", func(t *testing.T) {
		store := newFakeStore()
		h := newPersistHost(t, store)
		// A stored session to switch to.
		target := session.SessionHeader{ID: "stored-session", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(), Model: "test-model", Provider: "test-provider"}
		if _, err := store.AppendBranch(target, "", agentcore.MessageList{userMsg("older")}); err != nil {
			t.Fatalf("seed stored session: %v", err)
		}
		h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("unsaved tail")}
		store.failBranch = fmt.Errorf("boom: resume save failed")

		res, err := h.Resume(ctx, "stored-session")
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
		if res.PreviousSaveErr == nil {
			t.Fatal("PreviousSaveErr = nil although persisting the outgoing session failed")
		}
		if got := res.View.Snapshot.Session.ID; got != "stored-session" {
			t.Fatalf("session id after /resume = %q, want stored-session", got)
		}
		if len(res.View.History) != 1 {
			t.Fatalf("resumed history has %d messages, want the 1 stored message", len(res.View.History))
		}
	})

	t.Run("a clean switch reports no save error", func(t *testing.T) {
		store := newFakeStore()
		h := newPersistHost(t, store)
		oldID := h.binding.header.ID
		h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("saved tail")}
		res, err := h.NewSession(ctx)
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		if res.PreviousSaveErr != nil {
			t.Fatalf("PreviousSaveErr = %v, want nil on a clean switch", res.PreviousSaveErr)
		}
		// The outgoing session's tail really was written before the switch, and the
		// new session starts with nothing on disk.
		if got := store.entryCount(oldID); got != 1 {
			t.Fatalf("outgoing session has %d entries, want 1 (its unsaved tail)", got)
		}
		if got := store.entryCount(res.View.Snapshot.Session.ID); got != 0 {
			t.Fatalf("new session has %d entries, want 0", got)
		}
		if store.branchCalls != 1 {
			t.Fatalf("AppendBranch calls = %d, want 1 (the outgoing session's tail)", store.branchCalls)
		}
	})

	t.Run("an assembly failure leaves the current session untouched", func(t *testing.T) {
		store := newFakeStore()
		h := newPersistHost(t, store)
		beforeID := h.Snapshot().Session.ID
		beforeBinding := h.binding

		if _, err := h.Resume(ctx, "no-such-session"); err == nil {
			t.Fatal("Resume of an unknown session returned nil")
		}
		if got := h.Snapshot().Session.ID; got != beforeID {
			t.Fatalf("session id = %q after a failed resume, want %q", got, beforeID)
		}
		if h.binding != beforeBinding {
			t.Fatal("a failed resume replaced the binding")
		}
		if snap := h.Snapshot(); snap.Operation != OpIdle {
			t.Fatalf("Operation = %q after a failed resume, want idle", snap.Operation)
		}
	})

	t.Run("both failing reports the assembly failure", func(t *testing.T) {
		store := newFakeStore()
		h := newPersistHost(t, store)
		h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("unsaved tail")}
		store.failBranch = fmt.Errorf("boom: save failed")
		store.failLoadPath = fmt.Errorf("boom: assembly failed")

		res, err := h.Resume(ctx, "stored-session")
		if err == nil {
			t.Fatal("Resume returned nil although the assembly failed")
		}
		if !strings.Contains(err.Error(), "assembly failed") {
			t.Fatalf("error = %v, want the assembly failure, not the save failure", err)
		}
		if res.View.Snapshot.Session.ID != "" {
			t.Fatalf("SessionResult carries session %q, want an empty result", res.View.Snapshot.Session.ID)
		}
		if snap := h.Snapshot(); snap.Operation != OpIdle {
			t.Fatalf("Operation = %q, want idle after a failed switch", snap.Operation)
		}
	})
}

// TestG08_ResumeHint covers the resume-hint criteria (spec §4.6): the hint is
// recomputed only when a persist of the session that is still current actually
// moved a cursor, it survives a failed save, /new and /resume never freeze the
// id of the session being left, and a compaction that shrinks the persisted
// cursor still counts as a change.
//
// The store here is a real *session.Store under a temp dir (a fake would prove
// nothing about Exists/AppendBranch), wrapped in a decorator only to inject the
// one failure.
func TestG08_ResumeHint(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())

	// failingStore delegates to a real store and can fail one write on demand.
	newStore := func(t *testing.T) (*session.Store, *failingStore) {
		t.Helper()
		real, err := session.NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		return real, &failingStore{SessionStore: real}
	}

	t.Run("empty until the session persists, then the resume command", func(t *testing.T) {
		_, store := newStore(t)
		h := newPersistHost(t, store)
		if got := h.ResumeHint(); got != "" {
			t.Fatalf("ResumeHint on a fresh session = %q, want empty (nothing on disk)", got)
		}
		id := h.binding.header.ID
		h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("u1")}
		if err := h.persist(); err != nil {
			t.Fatalf("persist: %v", err)
		}
		hint := h.ResumeHint()
		if hint == "" || !strings.Contains(hint, id) {
			t.Fatalf("ResumeHint = %q, want the command naming session %q", hint, id)
		}
	})

	t.Run("a failed persist leaves the hint alone", func(t *testing.T) {
		_, store := newStore(t)
		h := newPersistHost(t, store)
		h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("u1")}
		if err := h.persist(); err != nil {
			t.Fatalf("persist: %v", err)
		}
		h.stateMu.Lock()
		h.resumeHint = "sentinel"
		h.stateMu.Unlock()

		store.fail = fmt.Errorf("boom: append failed")
		h.binding.agentCtx.Messages = append(h.binding.agentCtx.Messages, userMsg("u2"))
		if err := h.persist(); err == nil {
			t.Fatal("persist returned nil although the store failed")
		}
		if got := h.ResumeHint(); got != "sentinel" {
			t.Fatalf("ResumeHint = %q after a failed persist, want the previous value", got)
		}
	})

	t.Run("no change does not recompute the hint", func(t *testing.T) {
		_, store := newStore(t)
		h := newPersistHost(t, store)
		h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("u1")}
		if err := h.persist(); err != nil {
			t.Fatalf("persist: %v", err)
		}
		h.stateMu.Lock()
		h.resumeHint = "sentinel"
		h.stateMu.Unlock()
		if err := h.persist(); err != nil {
			t.Fatalf("no-op persist: %v", err)
		}
		if got := h.ResumeHint(); got != "sentinel" {
			t.Fatalf("ResumeHint = %q after a no-op persist, want the previous value", got)
		}
	})

	t.Run("a compaction that shrinks the cursor still refreshes the hint", func(t *testing.T) {
		_, store := newStore(t)
		h := newPersistHost(t, store)
		id := h.binding.header.ID
		h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("u1"), userMsg("u2"), userMsg("u3")}
		if err := h.persist(); err != nil {
			t.Fatalf("persist: %v", err)
		}
		if h.binding.persisted != 3 {
			t.Fatalf("persisted = %d, want 3", h.binding.persisted)
		}
		h.stateMu.Lock()
		h.resumeHint = "sentinel"
		h.stateMu.Unlock()

		// The rewritten context is shorter than the cursor: persisted shrinks from
		// 3 to 1, which is still a change.
		h.binding.agentCtx.Messages = agentcore.MessageList{compactionMsg("folded", 2)}
		h.binding.compacted = true
		if err := h.persist(); err != nil {
			t.Fatalf("compaction persist: %v", err)
		}
		if h.binding.persisted >= 3 {
			t.Fatalf("persisted = %d, want it to shrink below 3", h.binding.persisted)
		}
		hint := h.ResumeHint()
		if hint == "sentinel" || !strings.Contains(hint, id) {
			t.Fatalf("ResumeHint = %q after a shrinking compaction persist, want the command for %q", hint, id)
		}
	})

	t.Run("/new does not keep the old id", func(t *testing.T) {
		_, store := newStore(t)
		h := newPersistHost(t, store)
		oldID := h.binding.header.ID
		h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("u1")}
		if err := h.persist(); err != nil {
			t.Fatalf("persist: %v", err)
		}
		if hint := h.ResumeHint(); !strings.Contains(hint, oldID) {
			t.Fatalf("ResumeHint = %q, want the old session's command before the switch", hint)
		}

		// The outgoing session is saved during the switch; that save must not
		// freeze the id of a session nobody is on any more.
		h.binding.agentCtx.Messages = append(h.binding.agentCtx.Messages, userMsg("tail before /new"))
		res, err := h.NewSession(context.Background())
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		if res.PreviousSaveErr != nil {
			t.Fatalf("PreviousSaveErr = %v, want nil", res.PreviousSaveErr)
		}
		newID := res.View.Snapshot.Session.ID
		hint := h.ResumeHint()
		if strings.Contains(hint, oldID) {
			t.Fatalf("ResumeHint = %q still names the session that was left (%q)", hint, oldID)
		}
		if hint != "" {
			t.Fatalf("ResumeHint = %q after /new, want empty (the new session has nothing on disk yet)", hint)
		}
		// The old session really was saved with its tail.
		if _, entries, err := store.LoadEntries(oldID); err != nil || len(entries) != 2 {
			t.Fatalf("old session entries = %d (err %v), want 2", len(entries), err)
		}
		if newID == oldID {
			t.Fatal("/new did not change the session")
		}
	})

	t.Run("/resume freezes the target session's hint", func(t *testing.T) {
		real, store := newStore(t)
		h := newPersistHost(t, store)
		oldID := h.binding.header.ID
		h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("u1")}
		if err := h.persist(); err != nil {
			t.Fatalf("persist: %v", err)
		}

		target := session.SessionHeader{ID: "target-session", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(), Model: "test-model", Provider: "test-provider"}
		if _, err := real.AppendBranch(target, "", agentcore.MessageList{userMsg("older turn")}); err != nil {
			t.Fatalf("seed target session: %v", err)
		}
		res, err := h.Resume(context.Background(), "target-session")
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
		if res.PreviousSaveErr != nil {
			t.Fatalf("PreviousSaveErr = %v, want nil", res.PreviousSaveErr)
		}
		// The target is already on disk, so the hint is available without talking
		// to it first — matching "resume then quit still prints the command".
		hint := h.ResumeHint()
		if !strings.Contains(hint, "target-session") {
			t.Fatalf("ResumeHint = %q, want the resumed session's command", hint)
		}
		if strings.Contains(hint, oldID) {
			t.Fatalf("ResumeHint = %q still names the session that was left (%q)", hint, oldID)
		}
	})

	t.Run("the hint survives Close as the frozen value", func(t *testing.T) {
		_, store := newStore(t)
		h := newPersistHost(t, store)
		h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("u1")}
		if err := h.persist(); err != nil {
			t.Fatalf("persist: %v", err)
		}
		live := h.ResumeHint()
		if live == "" {
			t.Fatal("ResumeHint is empty before Close")
		}
		if err := h.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := h.ResumeHint(); got != live {
			t.Fatalf("ResumeHint after Close = %q, want the frozen %q", got, live)
		}
		if got := h.ResumeHintBeforeClose(); got != live {
			t.Fatalf("ResumeHintBeforeClose = %q, want %q", got, live)
		}
	})
}

// failingStore wraps a real session store and fails AppendBranch on demand, so
// the ResumeHint criteria can be checked against real on-disk behaviour with one
// injected failure.
type failingStore struct {
	SessionStore
	fail error
}

func (s *failingStore) AppendBranch(header session.SessionHeader, parentLeafID string, msgs agentcore.MessageList) (string, error) {
	if s.fail != nil {
		return "", s.fail
	}
	return s.SessionStore.AppendBranch(header, parentLeafID, msgs)
}

func (s *failingStore) AppendCompactedContext(header session.SessionHeader, leafID string, msgs agentcore.MessageList) (string, bool, error) {
	if s.fail != nil {
		return "", false, s.fail
	}
	return s.SessionStore.AppendCompactedContext(header, leafID, msgs)
}

// fatMessages builds n user messages of chars each, past the default
// KeepRecentTokens so a manual /compact has a prefix worth summarizing.
func fatMessages(n, chars int) agentcore.MessageList {
	body := strings.Repeat("x", chars)
	out := make(agentcore.MessageList, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent(body)},
		})
	}
	return out
}

// TestG08_ManualCompactPersist covers the /compact call site of persistence
// (spec §8 P3 3c): the compacted context is saved when the compaction applied,
// a no-op compaction saves nothing, and a failed save is reported as
// CompactResult.SaveWarning beside a compaction that really happened.
func TestG08_ManualCompactPersist(t *testing.T) {
	newCompactHost := func(t *testing.T, store SessionStore) *agentHost {
		t.Helper()
		t.Setenv("PIGO_HOME", t.TempDir())
		h, err := New(Spec{
			Model:        "test-model",
			ProviderName: "fake",
			Provider:     &textReplyProvider{text: "## Goal\nfolded into a checkpoint"},
			SessionStore: store,
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		return h.(*agentHost)
	}

	t.Run("an applied compaction is persisted", func(t *testing.T) {
		store := newFakeStore()
		h := newCompactHost(t, store)
		h.binding.agentCtx.Messages = fatMessages(40, 4000)
		before := len(h.binding.agentCtx.Messages)

		res, err := h.Compact(context.Background())
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.Applied || res.NoOp {
			t.Fatalf("Compact result = %+v, want an applied compaction", res)
		}
		if res.SaveWarning != nil {
			t.Fatalf("SaveWarning = %v, want nil", res.SaveWarning)
		}
		if got := len(h.binding.agentCtx.Messages); got >= before {
			t.Fatalf("context has %d messages, want fewer than %d", got, before)
		}
		if got := h.binding.persisted; got != len(h.binding.agentCtx.Messages) {
			t.Fatalf("persisted = %d, want %d (the compacted context length)", got, len(h.binding.agentCtx.Messages))
		}
		if h.binding.compacted {
			t.Fatal("the persist must consume the compacted flag")
		}
		if h.binding.curLeaf == "" {
			t.Fatal("curLeaf is empty after persisting the compaction")
		}
		if store.compactedCalls != 1 {
			t.Fatalf("AppendCompactedContext calls = %d, want 1", store.compactedCalls)
		}
		if got := store.entryCount(h.binding.header.ID); got == 0 {
			t.Fatal("the compacted context was not written")
		}
		// The gate is clear again, so a retry is admitted rather than refused.
		if snap := h.Snapshot(); snap.Gate.Active || snap.Operation != OpIdle {
			t.Fatalf("snapshot after a successful compaction = (%s, gate %+v), want idle and a clear gate",
				snap.Operation, snap.Gate)
		}
	})

	t.Run("a failed save is a warning, not a failed compaction", func(t *testing.T) {
		store := newFakeStore()
		h := newCompactHost(t, store)
		h.binding.agentCtx.Messages = fatMessages(40, 4000)
		store.failCompacted = fmt.Errorf("boom: checkpoint attach failed")

		res, err := h.Compact(context.Background())
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.Applied {
			t.Fatalf("Compact result = %+v, want the compaction to stand", res)
		}
		if res.SaveWarning == nil {
			t.Fatal("SaveWarning = nil although the persist failed")
		}
		if !strings.Contains(res.SaveWarning.Error(), "boom") {
			t.Fatalf("SaveWarning = %v, want the injected failure", res.SaveWarning)
		}
		// The cursor did not move, so the next persist still has the whole
		// compacted context to write.
		if h.binding.curLeaf != "" || h.binding.persisted != 0 {
			t.Fatalf("cursor = (%q, %d) after a failed save, want (\"\", 0)", h.binding.curLeaf, h.binding.persisted)
		}
	})

	t.Run("a no-op compaction saves nothing", func(t *testing.T) {
		store := newFakeStore()
		h := newCompactHost(t, store)
		h.binding.agentCtx.Messages = agentcore.MessageList{userMsg("too short to fold")}

		res, err := h.Compact(context.Background())
		if err != nil {
			t.Fatalf("Compact: %v", err)
		}
		if !res.NoOp || res.Applied {
			t.Fatalf("Compact result = %+v, want NoOp", res)
		}
		if store.compactedCalls != 0 || store.saveCalls != 0 || store.branchCalls != 0 {
			t.Fatalf("a no-op compaction wrote to the store: (compacted %d, save %d, branch %d)",
				store.compactedCalls, store.saveCalls, store.branchCalls)
		}
	})
}

// TestG08_RunEndPersistsBeforeDone proves the ordering of the run-end call
// site: the tail is written before the Done frame is emitted, so a front-end
// that reads the store the moment it sees Done already has the turn (and a
// failure is what Done.SaveWarning carries).
func TestG08_RunEndPersistsBeforeDone(t *testing.T) {
	store := newFakeStore()
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "the answer"},
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })

	done := make(chan Done, 1)
	go func() {
		for ev := range h.Events() {
			if d, ok := ev.(Done); ok {
				done <- d
				return
			}
		}
	}()

	if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "hello"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	select {
	case d := <-done:
		if d.Err != nil || d.SaveWarning != nil {
			t.Fatalf("Done = %+v, want a clean run", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the run never finished")
	}

	id := h.Snapshot().Session.ID
	_, entries, err := store.LoadEntries(id)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("the run-end persist did not run before Done")
	}
	// The turn's user prompt and the assistant answer are on disk, in order.
	if got := entries[0].Message.Role(); got != agentcore.RoleUser {
		t.Fatalf("first entry role = %q, want the user prompt", got)
	}
	if got := entries[len(entries)-1].Message.Role(); got != agentcore.RoleAssistant {
		t.Fatalf("last entry role = %q, want the assistant answer", got)
	}
	// And the cursor now points at the written tip, so the next turn appends.
	hh := h.(*agentHost)
	if hh.binding.curLeaf != entries[len(entries)-1].ID {
		t.Fatalf("curLeaf = %q, want the persisted tip %q", hh.binding.curLeaf, entries[len(entries)-1].ID)
	}
}
