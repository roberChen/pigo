package session

// Tests for the session store hardening (spec-acp-osc §4.5, §7 A0 item 2, §8.1):
// the Title header field and its persistence, Delete, safe session ids, the
// Title/Cwd ownership rules that keep a stale header from rolling a rename or a
// recorded cwd back, old-schema compatibility, and concurrent access under
// -race.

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

// firstMessage is a one-message transcript, for tests that append one entry.
func firstMessage() agentcore.MessageList { return sampleMessages()[:1] }

func titleStoreHeader(id string, now time.Time) SessionHeader {
	return SessionHeader{
		ID:           id,
		CreatedAt:    now,
		UpdatedAt:    now,
		Model:        "m",
		Provider:     "p",
		SystemPrompt: "sys",
		Cwd:          "/repo",
	}
}

// TestSetTitlePersistsWithoutTouchingTreeOrUpdatedAt is the AC-style check for
// session/set_title's storage half: the title lands in the header line, the tree
// and entries are untouched, UpdatedAt does not move, and an older reader that
// does not know the field still reads the file.
func TestSetTitlePersistsWithoutTouchingTreeOrUpdatedAt(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	header := titleStoreHeader("20261205-120000-123456-abcdef12", now)
	if err := s.Save(header, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	before, entries, err := s.LoadEntries(header.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}

	later := now.Add(3 * time.Hour)
	if err := s.SetTitle(header.ID, "Fix the failing test"); err != nil {
		t.Fatalf("SetTitle: %v", err)
	}

	after, afterEntries, err := s.LoadEntries(header.ID)
	if err != nil {
		t.Fatalf("LoadEntries after rename: %v", err)
	}
	if after.Title != "Fix the failing test" {
		t.Fatalf("Title = %q, want the stored title", after.Title)
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("UpdatedAt = %v, want unchanged %v", after.UpdatedAt, before.UpdatedAt)
	}
	if !after.CreatedAt.Equal(before.CreatedAt) || after.Cwd != before.Cwd || after.Model != before.Model ||
		after.Provider != before.Provider || after.SystemPrompt != before.SystemPrompt || after.Version != SchemaVersion {
		t.Fatalf("SetTitle changed other header fields: %+v", after)
	}
	if len(afterEntries) != len(entries) {
		t.Fatalf("entries = %d, want %d", len(afterEntries), len(entries))
	}
	for i := range entries {
		if afterEntries[i].ID != entries[i].ID || afterEntries[i].ParentID != entries[i].ParentID {
			t.Fatalf("entry %d re-parented by rename: %+v → %+v", i, entries[i], afterEntries[i])
		}
	}
	_ = later

	// The title is a JSON field on the header line, and an older reader (one
	// that ignores unknown fields) still parses the same file.
	h, msgs, err := s.Load(header.ID)
	if err != nil {
		t.Fatalf("Load after rename: %v", err)
	}
	if h.Title != "Fix the failing test" || len(msgs) != len(sampleMessages()) {
		t.Fatalf("Load after rename = %q / %d messages", h.Title, len(msgs))
	}
}

func TestSetTitleUnknownSessionIsErrNotExist(t *testing.T) {
	s := newStore(t)
	err := s.SetTitle("no-such-session", "Title")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SetTitle on a missing session = %v, want os.ErrNotExist", err)
	}
	if err := s.SetTitle("no-such-session", ""); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SetTitle with an empty title = %v, want a validation error", err)
	}
}

// TestSetTitleSeedCreatesHeaderOnlyFile pins the fresh-session path: the file
// is created with the seed header, the title is in it, and there are no entries.
func TestSetTitleSeedCreatesHeaderOnlyFile(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	header := titleStoreHeader("20261205-120000-123456-seedseed", now)
	header.Title = "ignored: the seed title argument wins"

	if err := s.SetTitleSeed(header, "Seeded title"); err != nil {
		t.Fatalf("SetTitleSeed: %v", err)
	}
	h, err := s.LoadHeader(header.ID)
	if err != nil {
		t.Fatalf("LoadHeader: %v", err)
	}
	if h.Title != "Seeded title" {
		t.Fatalf("Title = %q, want the seed title", h.Title)
	}
	if h.ID != header.ID || h.Cwd != "/repo" || h.Model != "m" || h.Provider != "p" ||
		h.SystemPrompt != "sys" || h.Version != SchemaVersion {
		t.Fatalf("seeded header = %+v", h)
	}
	if !h.CreatedAt.Equal(now) || !h.UpdatedAt.Equal(now) {
		t.Fatalf("seeded timestamps = %v / %v, want %v", h.CreatedAt, h.UpdatedAt, now)
	}
	// Header-only: no entries, and an empty tree still accepts a branch.
	_, entries, err := s.LoadEntries(header.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("seeded file has %d entries, want 0", len(entries))
	}
	if _, err := s.AppendBranch(h, "", firstMessage()); err != nil {
		t.Fatalf("AppendBranch onto a seeded file: %v", err)
	}
	after, _, err := s.Load(header.ID)
	if err != nil {
		t.Fatalf("Load after append: %v", err)
	}
	if after.Title != "Seeded title" {
		t.Fatalf("Title after append = %q, want the seeded title preserved", after.Title)
	}
}

// TestSetTitleSeedDegradesToSetTitleWhenFileExists is the R3-06 regression: a
// session that already has a file must never be replaced by the caller's seed
// header (which carries no entries).
func TestSetTitleSeedDegradesToSetTitleWhenFileExists(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	id := "20261205-120000-123456-hasfile1"
	header := titleStoreHeader(id, now)
	if err := s.Save(header, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	_, wantEntries, err := s.LoadEntries(id)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}

	// A stale seed header: no entries, a different cwd, a different UpdatedAt.
	seed := SessionHeader{ID: id, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(time.Hour), Cwd: "/elsewhere"}
	if err := s.SetTitleSeed(seed, "Renamed"); err != nil {
		t.Fatalf("SetTitleSeed: %v", err)
	}
	got, gotEntries, err := s.LoadEntries(id)
	if err != nil {
		t.Fatalf("LoadEntries after seed: %v", err)
	}
	if got.Title != "Renamed" {
		t.Fatalf("Title = %q, want Renamed", got.Title)
	}
	if len(gotEntries) != len(wantEntries) {
		t.Fatalf("entries = %d, want %d (the seed header must not replace the tree)", len(gotEntries), len(wantEntries))
	}
	if got.Cwd != "/repo" {
		t.Fatalf("Cwd = %q, want the persisted /repo (seed header must not overwrite it)", got.Cwd)
	}
	if !got.UpdatedAt.Equal(now) {
		t.Fatalf("UpdatedAt = %v, want the persisted %v", got.UpdatedAt, now)
	}
}

func TestDeleteRemovesOnlyTheTargetSession(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	parent := titleStoreHeader("20261205-120000-123456-parent01", now)
	child := titleStoreHeader("20261205-120000-123456-child001", now)
	child.ParentSession = parent.ID
	child.SubAgent = "researcher"
	for _, h := range []SessionHeader{parent, child} {
		if err := s.Save(h, sampleMessages()); err != nil {
			t.Fatalf("Save %s: %v", h.ID, err)
		}
	}

	if err := s.Delete(parent.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if s.Exists(parent.ID) {
		t.Fatal("session file still exists after Delete")
	}
	// Sub-agent sessions are not cascaded (D15).
	if !s.Exists(child.ID) {
		t.Fatal("Delete removed the sub-agent session too; deletion must not cascade")
	}
	// Deleting again reports os.ErrNotExist so a caller can map it to "already
	// gone" rather than an internal error.
	if err := s.Delete(parent.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("second Delete = %v, want os.ErrNotExist", err)
	}
}

func TestValidateID(t *testing.T) {
	valid := []string{
		NewID(time.Now()),
		"20261205-120000-123456-abcdef12",
		"abc",
		"A.b_c-1",
		strings.Repeat("a", MaxIDLen),
	}
	for _, id := range valid {
		if err := ValidateID(id); err != nil {
			t.Errorf("ValidateID(%q) = %v, want nil", id, err)
		}
	}
	invalid := []string{
		"",
		".",
		"..",
		"a..b",
		"..hidden",
		"trailing..",
		"a/b",
		"../etc/passwd",
		`a\b`,
		"a b",
		"a\x00b",
		"a\nb",
		"naïve",
		strings.Repeat("a", MaxIDLen+1),
		"id:1",
	}
	for _, id := range invalid {
		if err := ValidateID(id); err == nil {
			t.Errorf("ValidateID(%q) = nil, want an error", id)
		}
	}
}

// TestStoreRejectsUnsafeIDs proves no path method can be walked out of the store
// directory through a crafted session id.
func TestStoreRejectsUnsafeIDs(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()

	for _, id := range []string{"../escape", "a/b", `a\b`, "..", "", "a..b"} {
		if err := s.Save(SessionHeader{ID: id, CreatedAt: now, UpdatedAt: now}, nil); err == nil {
			t.Errorf("Save(%q) accepted an unsafe id", id)
		}
		if err := s.SaveEntries(SessionHeader{ID: id, CreatedAt: now, UpdatedAt: now}, nil); err == nil {
			t.Errorf("SaveEntries(%q) accepted an unsafe id", id)
		}
		if _, err := s.AppendBranch(SessionHeader{ID: id, CreatedAt: now, UpdatedAt: now}, "", nil); err == nil {
			t.Errorf("AppendBranch(%q) accepted an unsafe id", id)
		}
		if _, _, err := s.LoadEntries(id); err == nil {
			t.Errorf("LoadEntries(%q) accepted an unsafe id", id)
		}
		if _, _, err := s.Load(id); err == nil {
			t.Errorf("Load(%q) accepted an unsafe id", id)
		}
		if _, err := s.LoadHeader(id); err == nil {
			t.Errorf("LoadHeader(%q) accepted an unsafe id", id)
		}
		if _, _, err := s.LoadPath(id); err == nil {
			t.Errorf("LoadPath(%q) accepted an unsafe id", id)
		}
		if err := s.Append(id, now, nil); err == nil {
			t.Errorf("Append(%q) accepted an unsafe id", id)
		}
		if err := s.SetTitle(id, "t"); err == nil {
			t.Errorf("SetTitle(%q) accepted an unsafe id", id)
		}
		if err := s.SetTitleSeed(SessionHeader{ID: id}, "t"); err == nil {
			t.Errorf("SetTitleSeed(%q) accepted an unsafe id", id)
		}
		if err := s.Delete(id); err == nil {
			t.Errorf("Delete(%q) accepted an unsafe id", id)
		}
		if s.Exists(id) {
			t.Errorf("Exists(%q) = true for an unsafe id", id)
		}
		if got := s.Preview(id); got != "" {
			t.Errorf("Preview(%q) = %q, want empty", id, got)
		}
		if _, _, err := s.Fork(id, "", now); err == nil {
			t.Errorf("Fork(%q) accepted an unsafe id", id)
		}
		if _, _, err := s.AppendCompactedContext(SessionHeader{ID: id, CreatedAt: now, UpdatedAt: now}, "", nil); err == nil {
			t.Errorf("AppendCompactedContext(%q) accepted an unsafe id", id)
		}
	}

	// Nothing was created next to the store directory by the rejected writes.
	parent := filepath.Dir(s.Dir())
	found, err := filepath.Glob(filepath.Join(parent, "escape*"))
	if err == nil && len(found) != 0 {
		t.Fatalf("unsafe id escaped the store: %v", found)
	}
}

// TestStoreSkipsInvalidFileNamesAndMismatchedHeaders pins the listing rules: a
// file whose name is not a session id, and a file whose header names a different
// session, are both skipped instead of surfacing an id nothing can open.
func TestStoreSkipsInvalidFileNamesAndMismatchedHeaders(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	good := titleStoreHeader("20261205-120000-123456-goodid01", now)
	if err := s.Save(good, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// A file with an unsafe stem (and a matching header, so only the name is bad).
	bad := `{"version":3,"id":"weird name","createdAt":"2026-12-05T12:00:00Z","updatedAt":"2026-12-05T12:00:00Z"}` + "\n"
	if err := writeFile(filepath.Join(s.Dir(), "weird name.jsonl"), bad); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	// A file named like a session but carrying another session's header.
	forged := `{"version":3,"id":"someone-else","createdAt":"2026-12-05T12:00:00Z","updatedAt":"2026-12-05T12:00:00Z"}` + "\n"
	if err := writeFile(filepath.Join(s.Dir(), "20261205-120000-123456-forged01.jsonl"), forged); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	list, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].ID != good.ID {
		t.Fatalf("List = %+v, want only %s", list, good.ID)
	}
	sums, err := s.Summaries(0)
	if err != nil {
		t.Fatalf("Summaries: %v", err)
	}
	if len(sums) != 1 || sums[0].Header.ID != good.ID {
		t.Fatalf("Summaries = %+v, want only %s", sums, good.ID)
	}
	// Reading the forged file directly is refused rather than silently trusted.
	if _, _, err := s.LoadEntries("20261205-120000-123456-forged01"); err == nil {
		t.Fatal("LoadEntries accepted a header that names a different session")
	}
	if _, err := s.LoadHeader("20261205-120000-123456-forged01"); err == nil {
		t.Fatal("LoadHeader accepted a header that names a different session")
	}
}

// TestSaveKeepsPersistedTitleAndCwd is the N-03 / R3-06 regression: a running
// turn holds an old header copy, and neither AppendBranch nor Save may roll back
// a rename or a recorded cwd.
func TestSaveKeepsPersistedTitleAndCwd(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	id := "20261205-120000-123456-stalehdr"
	header := titleStoreHeader(id, now)
	if err := s.Save(header, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := s.SetTitle(id, "Renamed while running"); err != nil {
		t.Fatalf("SetTitle: %v", err)
	}

	stale := header // the copy the running turn still holds: no title
	// AppendBranch with the stale header (no title, and an empty cwd variant).
	staleAppend := stale
	staleAppend.Cwd = ""
	staleAppend.Title = "stale title"
	staleAppend.UpdatedAt = now.Add(time.Minute)
	if _, err := s.AppendBranch(staleAppend, "", sampleMessages()[:1]); err != nil {
		t.Fatalf("AppendBranch: %v", err)
	}
	got, _, err := s.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Title != "Renamed while running" {
		t.Fatalf("Title after AppendBranch = %q, want the renamed title", got.Title)
	}
	if got.Cwd != "/repo" {
		t.Fatalf("Cwd after AppendBranch = %q, want the persisted /repo", got.Cwd)
	}

	// Save with a stale header (different model, no title, different cwd).
	staleSave := stale
	staleSave.Title = "another stale title"
	staleSave.Cwd = "/somewhere/else"
	staleSave.Model = "m2"
	if err := s.Save(staleSave, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, _, err = s.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Title != "Renamed while running" {
		t.Fatalf("Title after Save = %q, want the renamed title", got.Title)
	}
	if got.Cwd != "/repo" {
		t.Fatalf("Cwd after Save = %q, want the persisted /repo taken precedence", got.Cwd)
	}
	if got.Model != "m2" {
		t.Fatalf("Model after Save = %q, want m2 (other fields follow the caller)", got.Model)
	}

	// SaveEntries behaves the same.
	staleEntries := stale
	staleEntries.Title = "yet another"
	staleEntries.Cwd = ""
	if err := s.SaveEntries(staleEntries, []Entry{{ID: "e1", Message: sampleMessages()[0]}}); err != nil {
		t.Fatalf("SaveEntries: %v", err)
	}
	got, _, err = s.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Title != "Renamed while running" || got.Cwd != "/repo" {
		t.Fatalf("SaveEntries rolled back Title/Cwd: %+v", got)
	}
}

// TestCwdAdoptedOnlyWhenPersistedIsEmpty covers the other half of the rule: an
// old session that never recorded a cwd (or a fresh file) does adopt the
// caller's value, and a later non-empty value is still not able to overwrite it.
func TestCwdAdoptedOnlyWhenPersistedIsEmpty(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	id := "20261205-120000-123456-oldnocwd"
	// An old file with no cwd recorded.
	old := `{"version":3,"id":"` + id + `","createdAt":"2026-01-02T03:04:05Z","updatedAt":"2026-01-02T03:04:05Z"}` + "\n"
	if err := writeFile(filepath.Join(s.Dir(), FileName(id)), old); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	h := SessionHeader{ID: id, CreatedAt: now, UpdatedAt: now, Cwd: "/repo"}
	if _, err := s.AppendBranch(h, "", sampleMessages()[:1]); err != nil {
		t.Fatalf("AppendBranch: %v", err)
	}
	got, _, err := s.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Cwd != "/repo" {
		t.Fatalf("Cwd = %q, want the adopted /repo", got.Cwd)
	}
	// Once recorded, a different non-empty cwd cannot replace it.
	h2 := h
	h2.Cwd = "/other"
	if _, err := s.AppendBranch(h2, "", sampleMessages()[:1]); err != nil {
		t.Fatalf("AppendBranch 2: %v", err)
	}
	got, _, err = s.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Cwd != "/repo" {
		t.Fatalf("Cwd = %q, want the recorded /repo preserved", got.Cwd)
	}

	// A brand-new file keeps the caller's title and cwd.
	fresh := "20261205-120000-123456-fresh001"
	fh := titleStoreHeader(fresh, now)
	fh.Title = "Fresh title"
	if err := s.Save(fh, sampleMessages()[:1]); err != nil {
		t.Fatalf("Save fresh: %v", err)
	}
	got, _, err = s.Load(fresh)
	if err != nil {
		t.Fatalf("Load fresh: %v", err)
	}
	if got.Title != "Fresh title" || got.Cwd != "/repo" {
		t.Fatalf("fresh header = %+v, want the caller's title and cwd", got)
	}
}

// TestOldSchemaReadWriteCompatibility pins that v1 and v2 files still read (and
// that a write after reading one keeps the v3 title field while migrating the
// lines), so the additive Title field breaks no old session.
func TestOldSchemaReadWriteCompatibility(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	const msg = `{"role":"user","content":[{"type":"text","text":"hi"}]}`
	cases := map[string]string{
		"20260101-000000-000001-v1old001": `{"version":1,"id":"20260101-000000-000001-v1old001","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`,
		"20260101-000000-000002-v2old002": `{"version":2,"id":"20260101-000000-000002-v2old002","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`,
	}
	for id, headerLine := range cases {
		if err := writeFile(filepath.Join(s.Dir(), FileName(id)), headerLine+"\n"+msg+"\n"); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		if err := s.SetTitle(id, "Old session"); err != nil {
			t.Fatalf("SetTitle(%s): %v", id, err)
		}
		got, entries, err := s.LoadEntries(id)
		if err != nil {
			t.Fatalf("LoadEntries(%s): %v", id, err)
		}
		if got.Title != "Old session" {
			t.Fatalf("%s title = %q", id, got.Title)
		}
		if got.Version != SchemaVersion {
			t.Fatalf("%s version = %d, want %d after a rewrite", id, got.Version, SchemaVersion)
		}
		if len(entries) != 1 {
			t.Fatalf("%s entries = %d, want 1", id, len(entries))
		}
		// The rewritten file is a normal v3 file: the message survived the
		// migration as a wrapped entry.
		h, msgs, err := s.Load(id)
		if err != nil {
			t.Fatalf("Load(%s): %v", id, err)
		}
		if h.Title != "Old session" || len(msgs) != 1 {
			t.Fatalf("%s after rewrite = %q / %d messages", id, h.Title, len(msgs))
		}
		// Appending to the migrated file keeps the title.
		if _, err := s.AppendBranch(SessionHeader{ID: id, CreatedAt: now, UpdatedAt: now}, TipLeaf(entries), sampleMessages()[:1]); err != nil {
			t.Fatalf("AppendBranch(%s): %v", id, err)
		}
		if h2, _, err := s.Load(id); err != nil || h2.Title != "Old session" {
			t.Fatalf("%s after append = %+v, %v", id, h2, err)
		}
	}
}

// TestConcurrentWritesAndRename runs SetTitle, AppendBranch and Save from many
// goroutines at once. Under -race this proves the store's single write lock is
// what serializes them; the final file must hold the last title written and no
// lost entries.
func TestConcurrentWritesAndRename(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	id := "20261205-120000-123456-concur01"
	if err := s.Save(titleStoreHeader(id, now), sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	header := titleStoreHeader(id, now)

	const writers = 8
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			if err := s.SetTitle(id, "concurrent title"); err != nil {
				t.Errorf("SetTitle: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := s.AppendBranch(header, "", sampleMessages()[:1]); err != nil {
				t.Errorf("AppendBranch: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, _, err := s.Load(id); err != nil {
				t.Errorf("Load: %v", err)
			}
		}()
	}
	wg.Wait()

	got, entries, err := s.LoadEntries(id)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if got.Title != "concurrent title" {
		t.Fatalf("final Title = %q, want the last rename to be present", got.Title)
	}
	// The initial save wrote 4 messages; every AppendBranch added one entry.
	if want := len(sampleMessages()) + writers; len(entries) != want {
		t.Fatalf("entries = %d, want %d (concurrent appends must not lose entries)", len(entries), want)
	}
	// No temp files are left behind.
	leftovers, err := filepath.Glob(filepath.Join(s.Dir(), "*.tmp"))
	if err == nil && len(leftovers) != 0 {
		t.Fatalf("temp files left in the store: %v", leftovers)
	}
}

// TestAppendCompactedContextKeepsTitle pins that the compaction rewrite path
// (AppendCompactedContext, the other Save/* producer) also leaves the title and
// cwd alone.
func TestAppendCompactedContextKeepsTitle(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	id := "20261205-120000-123456-compact1"
	header := titleStoreHeader(id, now)
	if err := s.Save(header, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := s.SetTitle(id, "Compacting"); err != nil {
		t.Fatalf("SetTitle: %v", err)
	}
	_, entries, err := s.LoadEntries(id)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	compacted := agentcore.MessageList{
		agentcore.CompactionMessage{RoleField: agentcore.RoleUser, Summary: "s", CoveredMessages: 2},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("next")}},
	}
	staleHeader := header
	staleHeader.Cwd = "/elsewhere"
	if _, appended, err := s.AppendCompactedContext(staleHeader, TipLeaf(entries), compacted); err != nil || !appended {
		t.Fatalf("AppendCompactedContext = %v, %v", appended, err)
	}
	got, _, err := s.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Title != "Compacting" || got.Cwd != "/repo" {
		t.Fatalf("compaction rewrite rolled back Title/Cwd: %+v", got)
	}
}
