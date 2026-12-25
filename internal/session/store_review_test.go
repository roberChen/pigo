package session

// Independent A0 review tests for the session store hardening (spec-acp-osc
// §4.5, §7 A0 item 2, §8.1). title_test.go already covers the main paths; the
// gaps closed here are:
//
//   - linearization of concurrent renames and appends with *distinct* titles (a
//     lost update would show as an older title surviving);
//   - a persisted file with no title must stay untitled even if a later Save
//     carries one (the title belongs to SetTitle/SetTitleSeed only);
//   - SetTitleSeed with zero timestamps fills them rather than writing zero;
//   - a header naming another session is rejected by every reading write path
//     (SetTitle, SetTitleSeed, Append, AppendBranch, Fork) and by LoadPath;
//   - Export/ExportShare cannot be pointed at a traversal id;
//   - Fork and AppendCompactedContext take the new global lock exactly once (no
//     self-deadlock) and keep working after a concurrent rename;
//   - concurrent whole-file writers (Save/SaveEntries) do not collide on temp
//     files.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// withinTimeout runs fn in a goroutine and fails if it does not finish in d. The
// lock helpers in Store are non-reentrant, so a helper that accidentally took the
// lock twice would hang here instead of hanging the whole test binary.
func withinTimeout(t *testing.T, what string, d time.Duration, fn func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case <-time.After(d):
		t.Fatalf("%s did not return within %s (self-deadlock on the store write lock?)", what, d)
	}
}

// TestReviewConcurrentRenamesAndAppendsLoseNothing runs SetTitle with a distinct
// title per writer alongside AppendBranch. Under -race this proves the single
// global lock makes "read the current header, set the title, write" and "read
// the tree, append, write" one atomic step: no append is lost, and the surviving
// title is one that was actually written (never a stale or blank value).
func TestReviewConcurrentRenamesAndAppendsLoseNothing(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	id := "20261205-120000-123456-lin00001"
	if err := s.Save(titleStoreHeader(id, now), sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	header := titleStoreHeader(id, now)

	const writers = 10
	titles := make(map[string]bool, writers)
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		title := "title-" + string(rune('A'+i))
		titles[title] = true
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := s.SetTitle(id, title); err != nil {
				t.Errorf("SetTitle(%q): %v", title, err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := s.AppendBranch(header, "", sampleMessages()[:1]); err != nil {
				t.Errorf("AppendBranch: %v", err)
			}
		}()
	}
	wg.Wait()

	got, entries, err := s.LoadEntries(id)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if !titles[got.Title] {
		t.Fatalf("final Title = %q, want one of the %d titles actually written", got.Title, len(titles))
	}
	if want := len(sampleMessages()) + writers; len(entries) != want {
		t.Fatalf("entries = %d, want %d (an append was lost in a rename race)", len(entries), want)
	}
	if got.Cwd != "/repo" {
		t.Fatalf("Cwd = %q after the concurrent writes, want /repo", got.Cwd)
	}
	leftovers, _ := filepath.Glob(filepath.Join(s.Dir(), "*.tmp"))
	if len(leftovers) != 0 {
		t.Fatalf("temp files left behind: %v", leftovers)
	}
}

// TestReviewExistingUntitledFileStaysUntitled pins the ownership rule in the
// direction title_test.go does not check: for an existing file the persisted
// Title wins *even when it is empty*, so a Save/SaveEntries carrying a title can
// never smuggle one in past SetTitle.
func TestReviewExistingUntitledFileStaysUntitled(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	id := "20261205-120000-123456-untitled"
	if err := s.Save(titleStoreHeader(id, now), sampleMessages()[:1]); err != nil {
		t.Fatalf("Save: %v", err)
	}
	withTitle := titleStoreHeader(id, now)
	withTitle.Title = "smuggled title"
	if err := s.Save(withTitle, sampleMessages()); err != nil {
		t.Fatalf("Save(2): %v", err)
	}
	got, _, err := s.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Title != "" {
		t.Fatalf("Title = %q, want empty: an existing file's (empty) persisted title wins over the caller's", got.Title)
	}

	entriesTitle := titleStoreHeader(id, now)
	entriesTitle.Title = "smuggled again"
	if err := s.SaveEntries(entriesTitle, []Entry{{ID: "e1", Message: sampleMessages()[0]}}); err != nil {
		t.Fatalf("SaveEntries: %v", err)
	}
	got, _, err = s.Load(id)
	if err != nil {
		t.Fatalf("Load after SaveEntries: %v", err)
	}
	if got.Title != "" {
		t.Fatalf("Title = %q after SaveEntries, want empty", got.Title)
	}
	if got.Cwd != "/repo" {
		t.Fatalf("Cwd = %q, want /repo preserved", got.Cwd)
	}
}

// TestReviewSetTitleSeedFillsZeroTimestamps pins the header-only seed shape for a
// caller that did not set times: Version 3, non-zero CreatedAt/UpdatedAt, the
// seed's Cwd, and an empty tree that can be appended to.
func TestReviewSetTitleSeedFillsZeroTimestamps(t *testing.T) {
	s := newStore(t)
	id := "20261205-120000-123456-zerotime"
	before := time.Now().UTC().Add(-time.Second)
	if err := s.SetTitleSeed(SessionHeader{ID: id, Cwd: "/seed/cwd", Model: "m"}, "Zero-time seed"); err != nil {
		t.Fatalf("SetTitleSeed: %v", err)
	}
	got, entries, err := s.LoadEntries(id)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if got.Version != SchemaVersion {
		t.Fatalf("Version = %d, want %d", got.Version, SchemaVersion)
	}
	if got.Title != "Zero-time seed" || got.Cwd != "/seed/cwd" || got.Model != "m" {
		t.Fatalf("seed header = %+v", got)
	}
	if got.CreatedAt.IsZero() || got.CreatedAt.Before(before) {
		t.Fatalf("CreatedAt = %v, want the current time when the caller left it zero", got.CreatedAt)
	}
	if got.UpdatedAt.IsZero() || got.UpdatedAt.Before(before) {
		t.Fatalf("UpdatedAt = %v, want the current time when the caller left it zero", got.UpdatedAt)
	}
	if len(entries) != 0 {
		t.Fatalf("seeded file has %d entries, want 0", len(entries))
	}
	// The seeded header is a valid resume source: appending keeps title and cwd.
	if _, err := s.AppendBranch(got, "", sampleMessages()[:1]); err != nil {
		t.Fatalf("AppendBranch onto seeded file: %v", err)
	}
	after, _, err := s.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if after.Title != "Zero-time seed" || after.Cwd != "/seed/cwd" {
		t.Fatalf("after append = %+v, want the seeded title and cwd preserved", after)
	}
}

// TestReviewMismatchedHeaderRejectedByEveryReadPath plants a file whose header
// names a different session and checks every path that reads the file's header
// refuses it: Load/LoadHeader/LoadEntries/LoadPath already in title_test, plus
// the write paths that read-modify-write (SetTitle, SetTitleSeed, Append,
// AppendBranch, Fork).
func TestReviewMismatchedHeaderRejectedByEveryReadPath(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	const stem = "20261205-120000-123456-forged02"
	forged := `{"version":3,"id":"someone-else","createdAt":"2026-12-05T12:00:00Z","updatedAt":"2026-12-05T12:00:00Z"}` + "\n" +
		`{"id":"e1","timestamp":"2026-12-05T12:00:00Z","message":{"role":"user","content":[{"type":"text","text":"hi"}]}}` + "\n"
	if err := writeFile(filepath.Join(s.Dir(), FileName(stem)), forged); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	if err := s.SetTitle(stem, "Renamed"); err == nil {
		t.Error("SetTitle accepted a header naming another session")
	}
	if err := s.SetTitleSeed(SessionHeader{ID: stem, Cwd: "/x"}, "Seeded"); err == nil {
		t.Error("SetTitleSeed accepted a header naming another session")
	}
	if err := s.Append(stem, now, sampleMessages()[:1]); err == nil {
		t.Error("Append accepted a header naming another session")
	}
	if _, err := s.AppendBranch(SessionHeader{ID: stem, Cwd: "/repo"}, "", sampleMessages()[:1]); err == nil {
		t.Error("AppendBranch accepted a header naming another session")
	}
	if _, _, err := s.Fork(stem, "", now); err == nil {
		t.Error("Fork accepted a header naming another session")
	}
	if _, _, err := s.LoadPath(stem); err == nil {
		t.Error("LoadPath accepted a header naming another session")
	}
	// The file was not modified by any of the refused writes: its header still
	// names the other session.
	raw, err := os.ReadFile(filepath.Join(s.Dir(), FileName(stem)))
	if err != nil {
		t.Fatalf("read fixture after refused writes: %v", err)
	}
	if !strings.Contains(string(raw), `"id":"someone-else"`) {
		t.Fatalf("the refused writes modified the fixture: %s", raw)
	}
}

// TestReviewExportRejectsTraversalID pins that the export/share helpers go
// through the validated load path and cannot be pointed at a file outside the
// store with an unsafe id.
func TestReviewExportRejectsTraversalID(t *testing.T) {
	parent := t.TempDir()
	s, err := NewStore(filepath.Join(parent, "sessions"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	// A session planted one level above the store directory, at the path
	// "../escape.jsonl" would resolve to.
	outside := filepath.Join(parent, "escape.jsonl")
	if err := writeFile(outside, `{"version":3,"id":"escape","createdAt":"2026-12-05T12:00:00Z","updatedAt":"2026-12-05T12:00:00Z"}`+"\n"); err != nil {
		t.Fatalf("plant fixture: %v", err)
	}

	out := filepath.Join(t.TempDir(), "export.jsonl")
	if _, err := s.Export("../escape", out); err == nil {
		t.Error("Export accepted the traversal id ../escape")
	}
	if _, err := s.ExportShare("../escape", out, "md", ShareOptions{}); err == nil {
		t.Error("ExportShare accepted the traversal id ../escape")
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("an export file was created for a rejected id")
	}
}

// TestReviewForkAndCompactionDoNotSelfDeadlock runs the two composite store
// operations that now call unlocked helpers while holding the global lock.
func TestReviewForkAndCompactionDoNotSelfDeadlock(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	id := "20261205-120000-123456-deadlk01"
	if err := s.Save(titleStoreHeader(id, now), sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := s.SetTitle(id, "Concurrent"); err != nil {
		t.Fatalf("SetTitle: %v", err)
	}
	_, entries, err := s.LoadEntries(id)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}

	// Fork takes the global lock and reads/writes through the unlocked helpers; a
	// second lock acquisition would hang here.
	var forkHeader SessionHeader
	withinTimeout(t, "Fork", 5*time.Second, func() error {
		h, _, err := s.Fork(id, TipLeaf(entries), now.Add(time.Hour))
		forkHeader = h
		return err
	})
	if forkHeader.ID == "" || forkHeader.ID == id {
		t.Fatalf("forked id = %q, want a fresh id", forkHeader.ID)
	}

	// AppendCompactedContext takes one lock hold for its read and its append.
	compacted := agentcore.MessageList{
		agentcore.CompactionMessage{RoleField: agentcore.RoleUser, Summary: "s", CoveredMessages: 2},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("next")}},
	}
	withinTimeout(t, "AppendCompactedContext", 5*time.Second, func() error {
		_, appended, err := s.AppendCompactedContext(titleStoreHeader(id, now), TipLeaf(entries), compacted)
		if err == nil && !appended {
			return errors.New("compaction was not appended")
		}
		return err
	})

	// Both operations ran alongside a rename without losing it or the tree.
	got, afterEntries, err := s.LoadEntries(id)
	if err != nil {
		t.Fatalf("LoadEntries after fork/compaction: %v", err)
	}
	if got.Title != "Concurrent" {
		t.Fatalf("Title = %q, want Concurrent preserved by fork/compaction", got.Title)
	}
	if len(afterEntries) <= len(entries) {
		t.Fatalf("entries = %d after compaction, want more than %d", len(afterEntries), len(entries))
	}
	// The fork is an independent file with its own id and header.
	fh, fEntries, err := s.LoadEntries(forkHeader.ID)
	if err != nil {
		t.Fatalf("LoadEntries(fork): %v", err)
	}
	if fh.ID != forkHeader.ID || len(fEntries) != len(entries) {
		t.Fatalf("fork file = %+v with %d entries, want id %s and %d entries", fh, len(fEntries), forkHeader.ID, len(entries))
	}
}

// TestReviewConcurrentWholeFileWritersDoNotCollide hammers Save and SaveEntries
// concurrently on one id. Before the unique temp-file fix both writers used the
// same "<id>.jsonl.tmp" name and could truncate each other; now every write must
// succeed, the file must hold one complete valid session, and no temp file may
// be left behind.
//
// The payloads are large (512 KiB each) on purpose: two writers sharing one temp
// path then interleave enough bytes that the torn file fails to parse, so the
// test catches a regression to a fixed temp name reliably rather than only
// occasionally.
func TestReviewConcurrentWholeFileWritersDoNotCollide(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	id := "20261205-120000-123456-temp0001"
	big := sampleMessages()
	big = append(big, agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("payload-", 64*1024))},
	})
	if err := s.Save(titleStoreHeader(id, now), big); err != nil {
		t.Fatalf("initial Save: %v", err)
	}

	const writers = 12
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			h := titleStoreHeader(id, now)
			h.UpdatedAt = now.Add(time.Minute)
			if err := s.Save(h, big); err != nil {
				t.Errorf("Save: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			h := titleStoreHeader(id, now)
			entries := []Entry{{ID: "e1", Timestamp: now, Message: big[len(big)-1]}}
			if err := s.SaveEntries(h, entries); err != nil {
				t.Errorf("SaveEntries: %v", err)
			}
		}()
	}

	// Watch the directory while the writers run: with a unique temp name per
	// write, several distinct "<id>.*.tmp" files exist at the same time. A
	// regression to one shared "<id>.jsonl.tmp" can only ever show one name
	// (and is the collision that used to truncate in-flight writes).
	stopWatch := make(chan struct{})
	watchExited := make(chan struct{})
	seenTemps := map[string]bool{}
	var seenMu sync.Mutex
	go func() {
		defer close(watchExited)
		for {
			names, _ := filepath.Glob(filepath.Join(s.Dir(), "*.tmp"))
			seenMu.Lock()
			for _, n := range names {
				seenTemps[filepath.Base(n)] = true
			}
			enough := len(seenTemps) >= 2
			seenMu.Unlock()
			if enough {
				return
			}
			select {
			case <-stopWatch:
				return
			case <-time.After(50 * time.Microsecond):
			}
		}
	}()
	wg.Wait()
	close(stopWatch)
	<-watchExited
	seenMu.Lock()
	tempCount := len(seenTemps)
	seenMu.Unlock()
	if tempCount < 2 {
		t.Fatalf("only %d distinct temp file name(s) observed (%v) during %d concurrent writes; each write must use its own unique temp file", tempCount, seenTemps, writers*2)
	}

	// The final file must be one complete, readable session (either shape).
	h, entries, err := s.LoadEntries(id)
	if err != nil {
		t.Fatalf("LoadEntries after concurrent writes: %v", err)
	}
	if h.ID != id || h.Cwd != "/repo" {
		t.Fatalf("final header = %+v", h)
	}
	if len(entries) != 1 && len(entries) != len(big) {
		t.Fatalf("final entries = %d, want either 1 (SaveEntries) or %d (Save)", len(entries), len(big))
	}
	leftovers, _ := filepath.Glob(filepath.Join(s.Dir(), "*.tmp"))
	if len(leftovers) != 0 {
		t.Fatalf("temp files left after concurrent whole-file writes: %v", leftovers)
	}
}
