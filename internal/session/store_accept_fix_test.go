package session

// Tests for the two A0 acceptance findings in the session store (spec-acp-osc
// §4.5, §7 A0 item 2):
//
//   - m4: Preview is the one read path that did not check the file's header
//     against the file name, so a file whose header names another session could
//     leak that session's first prompt into a listing row;
//   - m5: Save/SaveEntries overwrote a file whose header names another session
//     instead of refusing the write. §4.5 requires a header/stem mismatch to be
//     rejected on read *and* write. A damaged (unparseable) file is still
//     repaired by the write — that boundary is pinned here too.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// forgedSession writes a planted transcript whose header names a different
// session than its file name, with one user prompt so Preview has something it
// could leak.
func forgedSession(t *testing.T, s *Store, stem, headerID, prompt string) string {
	t.Helper()
	forged := `{"version":3,"id":"` + headerID + `","createdAt":"2026-12-05T12:00:00Z","updatedAt":"2026-12-05T12:00:00Z"}` + "\n" +
		`{"id":"e1","timestamp":"2026-12-05T12:00:00Z","message":{"role":"user","content":[{"type":"text","text":"` + prompt + `"}]}}` + "\n"
	path := filepath.Join(s.Dir(), FileName(stem))
	if err := writeFile(path, forged); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return path
}

// TestPreviewRejectsHeaderForAnotherSession pins m4: Preview makes the same
// header/stem check as loadHeader and loadEntriesLocked, so a file that belongs
// to another session previews as empty instead of exposing its first prompt.
func TestPreviewRejectsHeaderForAnotherSession(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	// A well-formed session still previews.
	good := titleStoreHeader("20261205-120000-123456-goodprev", now)
	if err := s.Save(good, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := s.Preview(good.ID); !strings.Contains(got, "read main.go") {
		t.Fatalf("Preview(good) = %q, want the first user prompt", got)
	}

	// The forged file names another session: no preview for this id.
	const stem = "20261205-120000-123456-forgedpv"
	forgedSession(t, s, stem, "someone-else", "SECRET-OTHER-SESSION-PROMPT")
	if got := s.Preview(stem); got != "" {
		t.Fatalf("Preview(forged) = %q, want empty: the header names another session", got)
	}

	// An unsafe id was already refused; it stays empty.
	if got := s.Preview("../escape"); got != "" {
		t.Fatalf("Preview(traversal id) = %q, want empty", got)
	}

	// A header with no id at all (a pre-v3 fixture) is tolerated and still
	// previews, so the check does not break old files.
	const legacyStem = "20261205-120000-123456-legacypv"
	legacy := `{"version":3,"createdAt":"2026-12-05T12:00:00Z","updatedAt":"2026-12-05T12:00:00Z"}` + "\n" +
		`{"id":"e1","timestamp":"2026-12-05T12:00:00Z","message":{"role":"user","content":[{"type":"text","text":"legacy prompt"}]}}` + "\n"
	if err := writeFile(filepath.Join(s.Dir(), FileName(legacyStem)), legacy); err != nil {
		t.Fatalf("write legacy fixture: %v", err)
	}
	if got := s.Preview(legacyStem); got != "legacy prompt" {
		t.Fatalf("Preview(id-less header) = %q, want the legacy prompt", got)
	}
}

// TestWritesRefuseAHeaderForAnotherSession pins m5: Save and SaveEntries must
// not overwrite a file whose header names a different session (spec-acp-osc
// §4.5 — a mismatch is refused on write as well as on read). A file that merely
// cannot be parsed is still repaired by the write, which is the boundary.
func TestWritesRefuseAHeaderForAnotherSession(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	const stem = "20261205-120000-123456-refusewr"

	t.Run("Save refuses and leaves the file untouched", func(t *testing.T) {
		s := newStore(t)
		path := forgedSession(t, s, stem, "someone-else", "KEEP-ME")
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}

		h := titleStoreHeader(stem, now)
		if err := s.Save(h, sampleMessages()); err == nil {
			t.Fatal("Save overwrote a file whose header names another session; §4.5 requires refusing the write")
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read fixture after refused Save: %v", err)
		}
		if string(after) != string(before) {
			t.Fatalf("the refused Save modified the file:\n got: %s\nwant: %s", after, before)
		}
		if !strings.Contains(string(after), `"id":"someone-else"`) {
			t.Fatalf("the fixture lost its header id: %s", after)
		}
	})

	t.Run("SaveEntries refuses and leaves the file untouched", func(t *testing.T) {
		s := newStore(t)
		path := forgedSession(t, s, stem, "someone-else", "KEEP-ME")
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}

		h := titleStoreHeader(stem, now)
		if err := s.SaveEntries(h, nil); err == nil {
			t.Fatal("SaveEntries overwrote a file whose header names another session; §4.5 requires refusing the write")
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read fixture after refused SaveEntries: %v", err)
		}
		if string(after) != string(before) {
			t.Fatalf("the refused SaveEntries modified the file:\n got: %s\nwant: %s", after, before)
		}
	})

	t.Run("a damaged file is still repaired by the write", func(t *testing.T) {
		s := newStore(t)
		const damagedID = "20261205-120000-123456-damaged1"
		path := filepath.Join(s.Dir(), FileName(damagedID))
		// A header that is not JSON at all: there is no id to disagree with, so
		// the write replaces the damaged file rather than stranding the session.
		if err := writeFile(path, "{this is not json\n"); err != nil {
			t.Fatalf("write damaged fixture: %v", err)
		}
		h := titleStoreHeader(damagedID, now)
		if err := s.Save(h, sampleMessages()[:1]); err != nil {
			t.Fatalf("Save over a damaged file: %v, want the write to repair it", err)
		}
		got, msgs, err := s.Load(damagedID)
		if err != nil {
			t.Fatalf("Load after repair: %v", err)
		}
		if got.ID != damagedID || len(msgs) != 1 {
			t.Fatalf("repaired session = %+v with %d messages, want one prompt", got, len(msgs))
		}
	})

	t.Run("an empty file is still repaired by the write", func(t *testing.T) {
		s := newStore(t)
		const emptyID = "20261205-120000-123456-emptyfil"
		path := filepath.Join(s.Dir(), FileName(emptyID))
		if err := writeFile(path, ""); err != nil {
			t.Fatalf("write empty fixture: %v", err)
		}
		if err := s.SaveEntries(titleStoreHeader(emptyID, now), nil); err != nil {
			t.Fatalf("SaveEntries over an empty file: %v, want the write to repair it", err)
		}
		if _, err := s.LoadHeader(emptyID); err != nil {
			t.Fatalf("LoadHeader after repair: %v", err)
		}
	})

	t.Run("an ordinary session is still writable", func(t *testing.T) {
		s := newStore(t)
		const okID = "20261205-120000-123456-normalwr"
		h := titleStoreHeader(okID, now)
		if err := s.Save(h, sampleMessages()); err != nil {
			t.Fatalf("first Save: %v", err)
		}
		// The second Save sees its own header on disk and must proceed.
		h.Model = "m2"
		if err := s.Save(h, sampleMessages()[:1]); err != nil {
			t.Fatalf("second Save over its own header: %v", err)
		}
		got, msgs, err := s.Load(okID)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got.Model != "m2" || len(msgs) != 1 {
			t.Fatalf("after second Save = %+v with %d messages, want model m2 and 1 message", got, len(msgs))
		}
	})
}
