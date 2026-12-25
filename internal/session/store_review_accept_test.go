package session

// Independent post-acceptance audit tests for the A0 acceptance fixes m4 and m5
// (spec-acp-osc §4.5 "header.id 与文件名不一致拒绝读取/写入（返回 error）").
//
// m4 — Preview must make the same header/stem check as every other read path, so
//      a forged file never leaks another session's first prompt into a listing
//      row, while an id-less legacy header still previews.
// m5 — Save/SaveEntries must refuse to overwrite a file whose header names a
//      different session (returning a distinguishable error and leaving the bytes
//      untouched), while a file that merely cannot be parsed as a header (garbage
//      or empty) is still repaired by the write.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// forgedForAudit plants a file whose header carries another session's id and
// whose first user prompt is a secret marker, returning the path.
func forgedForAudit(t *testing.T, s *Store, stem, headerID, secret string) string {
	t.Helper()
	body := `{"version":3,"id":"` + headerID + `","createdAt":"2026-12-05T12:00:00Z","updatedAt":"2026-12-05T12:00:00Z"}` + "\n" +
		`{"id":"e1","parentId":"","timestamp":"2026-12-05T12:00:00Z","message":{"role":"user","content":[{"type":"text","text":"` + secret + `"}]}}` + "\n"
	path := filepath.Join(s.Dir(), FileName(stem))
	if err := writeFile(path, body); err != nil {
		t.Fatalf("plant forged session: %v", err)
	}
	return path
}

// TestReviewAcceptM4PreviewChecksHeaderID pins m4: Preview answers "" for a file
// whose header names another session (never the other session's prompt), still
// previews a legacy id-less header, and the listing paths agree with it.
func TestReviewAcceptM4PreviewChecksHeaderID(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	// A well-formed session previews its first user prompt.
	good := titleStoreHeader("20261205-120000-123456-goodpv01", now)
	if err := s.Save(good, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := s.Preview(good.ID); !strings.Contains(got, "read main.go") {
		t.Fatalf("Preview(good) = %q, want the first user prompt", got)
	}

	// A forged header: no preview, and the secret never appears.
	const stem = "20261205-120000-123456-forged01"
	constced := "SECRET-OTHER-SESSION-FIRST-PROMPT"
	forgedForAudit(t, s, stem, "someone-else", constced)
	if got := s.Preview(stem); got != "" {
		t.Fatalf("Preview(forged) = %q, want empty: the header names another session", got)
	}
	if strings.Contains(s.Preview(stem), constced) {
		t.Fatal("Preview leaked the other session's prompt")
	}

	// A header that names a *different session* but has no usable version is also
	// refused by the read path (Preview reads the header it can parse and checks
	// the id).
	noVer := "20261205-120000-123456-nover001"
	if err := writeFile(filepath.Join(s.Dir(), FileName(noVer)),
		`{"id":"someone-else"}`+"\n"+
			`{"id":"e1","timestamp":"2026-12-05T12:00:00Z","message":{"role":"user","content":[{"type":"text","text":"`+constced+`"}]}}`+"\n"); err != nil {
		t.Fatalf("plant version-less fixture: %v", err)
	}
	if got := s.Preview(noVer); got != "" {
		t.Fatalf("Preview(version-less forged header) = %q, want empty", got)
	}

	// A pre-v3 header with no id at all is tolerated and still previews.
	const legacyStem = "20261205-120000-123456-legacy01"
	if err := writeFile(filepath.Join(s.Dir(), FileName(legacyStem)),
		`{"version":3,"createdAt":"2026-12-05T12:00:00Z","updatedAt":"2026-12-05T12:00:00Z"}`+"\n"+
			`{"id":"e1","timestamp":"2026-12-05T12:00:00Z","message":{"role":"user","content":[{"type":"text","text":"legacy prompt"}]}}`+"\n"); err != nil {
		t.Fatalf("plant legacy fixture: %v", err)
	}
	if got := s.Preview(legacyStem); got != "legacy prompt" {
		t.Fatalf("Preview(id-less legacy header) = %q, want the legacy prompt", got)
	}

	// An empty file and a garbage header yield "" rather than panicking.
	for i, tc := range []struct{ name, body string }{
		{"empty", ""},
		{"garbage header", "not json at all\n"},
		{"empty object header", "{}\n"},
	} {
		id := "20261205-120000-123456-broken" + string(rune('a'+i)) + "01"
		if err := writeFile(filepath.Join(s.Dir(), FileName(id)), tc.body); err != nil {
			t.Fatalf("plant %s fixture: %v", tc.name, err)
		}
		if got := s.Preview(id); got != "" {
			t.Fatalf("Preview(%s) = %q, want empty", tc.name, got)
		}
	}

	// An unsafe id is refused before any I/O.
	for _, bad := range []string{"../escape", "", "a/b", "..", strings.Repeat("a", 129)} {
		if got := s.Preview(bad); got != "" {
			t.Fatalf("Preview(%q) = %q, want empty", bad, got)
		}
	}

	// The listing paths agree: Summaries omits the forged session entirely (it
	// reads headers with the same check), so a listing row can never show the
	// other session's prompt.
	sums, err := s.Summaries(0)
	if err != nil {
		t.Fatalf("Summaries: %v", err)
	}
	for _, sum := range sums {
		if sum.Header.ID == stem || sum.Header.ID == noVer {
			t.Fatalf("Summaries listed %s, want a mismatched header skipped: %+v", sum.Header.ID, sum)
		}
		if strings.Contains(sum.Preview, constced) {
			t.Fatalf("Summaries leaked the other session's prompt: %+v", sum)
		}
	}
	found := false
	for _, sum := range sums {
		if sum.Header.ID == good.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("Summaries dropped the valid session %s", good.ID)
	}
}

// TestReviewAcceptM5WritePathsRefuseHeaderMismatch pins m5: every write path that
// reads the existing file refuses a header naming another session with a
// distinguishable error and leaves the file byte-identical; a file that cannot be
// parsed as a header is still repaired by Save/SaveEntries.
func TestReviewAcceptM5WritePathsRefuseHeaderMismatch(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	const stem = "20261205-120000-123456-refuse01"
	const secret = "KEEP-ME-INTACT"

	readAll := func(t *testing.T, path string) string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}
		return string(b)
	}

	t.Run("Save refuses with a headerMismatchError and leaves the bytes alone", func(t *testing.T) {
		s := newStore(t)
		path := forgedForAudit(t, s, stem, "someone-else", secret)
		before := readAll(t, path)

		err := s.Save(titleStoreHeader(stem, now), sampleMessages())
		if err == nil {
			t.Fatal("Save overwrote a file whose header names another session")
		}
		var mismatch *headerMismatchError
		if !errors.As(err, &mismatch) {
			t.Fatalf("Save error = %v (%T), want a distinguishable *headerMismatchError", err, err)
		}
		if mismatch.Stem != stem || mismatch.HeaderID != "someone-else" {
			t.Fatalf("headerMismatchError = %+v, want stem %s / header \"someone-else\"", mismatch, stem)
		}
		if after := readAll(t, path); after != before {
			t.Fatalf("the refused Save changed the file:\n got: %s\nwant: %s", after, before)
		}
		// Only the original file is in the store: no temp file leaked.
		entries, err := os.ReadDir(s.Dir())
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(entries) != 1 || entries[0].Name() != FileName(stem) {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("store holds %v, want only %s", names, FileName(stem))
		}
		// The read paths still refuse, and Preview still says nothing.
		var rerr error
		_, _, rerr = s.Load(stem)
		var rm *headerMismatchError
		if !errors.As(rerr, &rm) {
			t.Fatalf("Load after the refused Save = %v, want a *headerMismatchError", rerr)
		}
		if got := s.Preview(stem); got != "" {
			t.Fatalf("Preview after the refused Save = %q, want empty", got)
		}
	})

	t.Run("SaveEntries refuses the same way", func(t *testing.T) {
		s := newStore(t)
		path := forgedForAudit(t, s, stem, "someone-else", secret)
		before := readAll(t, path)

		err := s.SaveEntries(titleStoreHeader(stem, now), []Entry{{ID: "e9", Timestamp: now, Message: sampleMessages()[0]}})
		var mismatch *headerMismatchError
		if !errors.As(err, &mismatch) {
			t.Fatalf("SaveEntries error = %v, want a *headerMismatchError", err)
		}
		if after := readAll(t, path); after != before {
			t.Fatalf("the refused SaveEntries changed the file:\n got: %s\nwant: %s", after, before)
		}
	})

	t.Run("the other read-modify-write paths refuse with the same error type", func(t *testing.T) {
		s := newStore(t)
		forgedForAudit(t, s, stem, "someone-else", secret)

		check := func(name string, err error) {
			t.Helper()
			var mismatch *headerMismatchError
			if !errors.As(err, &mismatch) {
				t.Fatalf("%s error = %v (%T), want a *headerMismatchError", name, err, err)
			}
		}
		check("SetTitle", s.SetTitle(stem, "Renamed"))
		check("SetTitleSeed", s.SetTitleSeed(SessionHeader{ID: stem, Cwd: "/x"}, "Seeded"))
		check("Append", s.Append(stem, now, sampleMessages()[:1]))
		_, err := s.AppendBranch(titleStoreHeader(stem, now), "", sampleMessages()[:1])
		check("AppendBranch", err)
		_, _, err = s.Fork(stem, "", now)
		check("Fork", err)
		_, _, err = s.LoadPath(stem)
		check("LoadPath", err)
		if _, err := s.LoadHeader(stem); err == nil {
			t.Fatal("LoadHeader accepted a header naming another session")
		}
		if _, _, err := s.LoadEntries(stem); err == nil {
			t.Fatal("LoadEntries accepted a header naming another session")
		}
	})

	t.Run("a damaged file is still repaired by the write", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{"non-JSON header", "{this is not json\n"},
			{"empty file", ""},
			{"header without a version", `{"createdAt":"2026-12-05T12:00:00Z","updatedAt":"2026-12-05T12:00:00Z"}` + "\n"},
			{"JSON array instead of a header", "[1,2,3]\n"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				s := newStore(t)
				id := "20261205-120000-123456-damag001"
				path := filepath.Join(s.Dir(), FileName(id))
				if err := writeFile(path, tc.body); err != nil {
					t.Fatalf("plant fixture: %v", err)
				}
				if err := s.Save(titleStoreHeader(id, now), sampleMessages()[:1]); err != nil {
					t.Fatalf("Save over %s: %v, want the write to repair it", tc.name, err)
				}
				got, msgs, err := s.Load(id)
				if err != nil {
					t.Fatalf("Load after repair: %v", err)
				}
				if got.ID != id || len(msgs) != 1 {
					t.Fatalf("repaired session = %+v with %d messages, want one prompt", got, len(msgs))
				}
				// SaveEntries repairs the same shapes too.
				if err := writeFile(path, tc.body); err != nil {
					t.Fatalf("re-plant fixture: %v", err)
				}
				if err := s.SaveEntries(titleStoreHeader(id, now), nil); err != nil {
					t.Fatalf("SaveEntries over %s: %v, want the write to repair it", tc.name, err)
				}
				if _, err := s.LoadHeader(id); err != nil {
					t.Fatalf("LoadHeader after repair: %v", err)
				}
			})
		}
	})

	t.Run("an id-less legacy header is tolerated, not treated as a mismatch", func(t *testing.T) {
		s := newStore(t)
		const legacyStem = "20261205-120000-123456-legacy02"
		path := filepath.Join(s.Dir(), FileName(legacyStem))
		if err := writeFile(path,
			`{"version":3,"createdAt":"2026-12-05T12:00:00Z","updatedAt":"2026-12-05T12:00:00Z"}`+"\n"+
				`{"id":"e1","timestamp":"2026-12-05T12:00:00Z","message":{"role":"user","content":[{"type":"text","text":"old prompt"}]}}`+"\n"); err != nil {
			t.Fatalf("plant legacy fixture: %v", err)
		}
		if err := s.Save(titleStoreHeader(legacyStem, now), sampleMessages()); err != nil {
			t.Fatalf("Save over an id-less legacy header: %v, want it accepted", err)
		}
		got, msgs, err := s.Load(legacyStem)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got.ID != legacyStem || len(msgs) != len(sampleMessages()) {
			t.Fatalf("after Save = %+v with %d messages, want the new header and %d messages", got, len(msgs), len(sampleMessages()))
		}
	})

	t.Run("an ordinary session stays writable, including a header whose id matches", func(t *testing.T) {
		s := newStore(t)
		const okID = "20261205-120000-123456-normal01"
		h := titleStoreHeader(okID, now)
		if err := s.Save(h, sampleMessages()); err != nil {
			t.Fatalf("first Save: %v", err)
		}
		if err := s.Save(h, sampleMessages()[:1]); err != nil {
			t.Fatalf("second Save: %v", err)
		}
		if err := s.SaveEntries(h, nil); err != nil {
			t.Fatalf("SaveEntries: %v", err)
		}
		if _, _, err := s.Load(okID); err != nil {
			t.Fatalf("Load: %v", err)
		}
	})

	t.Run("a mismatched header with no usable version is repaired, not refused", func(t *testing.T) {
		// Pinned as the documented boundary: without a parseable header there is no
		// session id to disagree with, so the write repairs the file. The read paths
		// still refuse it (Preview returns ""), so an unversioned forged file can
		// never leak content through a listing.
		s := newStore(t)
		const noVer = "20261205-120000-123456-nover002"
		path := filepath.Join(s.Dir(), FileName(noVer))
		if err := writeFile(path, `{"id":"someone-else"}`+"\n"); err != nil {
			t.Fatalf("plant fixture: %v", err)
		}
		if got := s.Preview(noVer); got != "" {
			t.Fatalf("Preview(unversioned forged header) = %q, want empty", got)
		}
		if err := s.Save(titleStoreHeader(noVer, now), sampleMessages()[:1]); err != nil {
			t.Fatalf("Save over an unversioned forged header: %v, want the write to repair it", err)
		}
		if h, err := s.LoadHeader(noVer); err != nil || h.ID != noVer {
			t.Fatalf("LoadHeader after repair = (%+v, %v), want id %s", h, err, noVer)
		}
	})
}

// TestReviewAcceptM5ConcurrentWritersStillWorkWithTheCheck pins that the new
// header read inside Save/SaveEntries did not break the concurrent write path:
// many concurrent saves on one ordinary session all succeed and the last file is
// complete.
func TestReviewAcceptM5ConcurrentWritersStillWorkWithTheCheck(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	const id = "20261205-120000-123456-concur01"
	h := titleStoreHeader(id, now)
	if err := s.Save(h, sampleMessages()); err != nil {
		t.Fatalf("initial Save: %v", err)
	}
	big := sampleMessages()
	big = append(big, agentcore.UserMessage{RoleField: agentcore.RoleUser,
		Content: agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("p", 64*1024))}})

	done := make(chan error, 24)
	for i := 0; i < 24; i++ {
		if i%2 == 0 {
			go func() { done <- s.Save(h, big) }()
		} else {
			go func() { done <- s.SaveEntries(h, []Entry{{ID: "e1", Timestamp: now, Message: big[len(big)-1]}}) }()
		}
	}
	for i := 0; i < 24; i++ {
		if err := <-done; err != nil {
			t.Fatalf("concurrent write: %v", err)
		}
	}
	if _, entries, err := s.LoadEntries(id); err != nil {
		t.Fatalf("LoadEntries after concurrent writes: %v", err)
	} else if len(entries) != 1 && len(entries) != len(big) {
		t.Fatalf("entries = %d, want 1 or %d", len(entries), len(big))
	}
	leftovers, _ := filepath.Glob(filepath.Join(s.Dir(), "*.tmp"))
	if len(leftovers) != 0 {
		t.Fatalf("temp files left behind: %v", leftovers)
	}
}
