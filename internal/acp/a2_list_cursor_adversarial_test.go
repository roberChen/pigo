package acp

// Independent adversarial tests for session/list (spec-acp-osc §3.12), written
// against the specification rather than against the existing tests:
//
//   - a cursor naming a row whose UpdatedAt is the zero time must still page
//     strictly below that key (the cursor is a key, not a "first page" flag);
//   - a live session that is persisted with an empty header.Cwd is still a
//     persisted row: the listing has to report the stored Title and UpdatedAt
//     with the live cwd, not invent a fresh creation time;
//   - updatedAt is UTC RFC3339Nano even for a header stored with an offset;
//   - a live session inserted between two pages does not break the cursor;
//   - rows from files whose name is not a safe session id never surface;
//   - the wire shape over a real connection: sessions is an array, never null.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sessionstore "github.com/roberChen/pigo/internal/session"
)

// TestSessionListZeroTimeCursorStillPagesBelowTheKey pins spec §3.12: the
// cursor is the last row's sort key, and the next page starts strictly below
// it. A cursor whose updatedAt is the zero time is a valid RFC3339Nano key (a
// legacy or hand-written session header can carry one), so it must page below
// that key instead of being mistaken for "no cursor" and restarting at page 1
// — which would make a client page through the same 50 rows forever.
func TestSessionListZeroTimeCursorStillPagesBelowTheKey(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	const total = SessionListPageSize + 1
	for i := 0; i < total; i++ {
		id := "z-" + pad3(i)
		// A header with no usable timestamp: the JSON round trip yields the zero
		// time, which is what the listing reports as 0001-01-01T00:00:00Z.
		hdr := sessionstore.SessionHeader{ID: id, Cwd: cwd}
		if err := store.Save(hdr, nil); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	srv := newListServer(store)

	first, err := listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if len(first.Sessions) != SessionListPageSize {
		t.Fatalf("page 1 rows = %d, want %d", len(first.Sessions), SessionListPageSize)
	}
	if first.NextCursor == "" {
		t.Fatalf("page 1 has no nextCursor with %d rows left", total-SessionListPageSize)
	}
	if got, want := first.Sessions[0].UpdatedAt, (time.Time{}).UTC().Format(time.RFC3339Nano); got != want {
		t.Fatalf("page 1 updatedAt = %q, want the zero-time key %q", got, want)
	}

	second, err := listCall(t, srv, map[string]any{"cursor": first.NextCursor})
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if len(second.Sessions) != 1 {
		t.Fatalf("page 2 rows = %d, want 1 (rows %v); a cursor at the zero time must still page strictly below its key, not restart at page 1",
			len(second.Sessions), listIDs(second))
	}
	if got := second.Sessions[0].SessionID; got != "z-000" {
		t.Errorf("page 2 row = %q, want the smallest id z-000", got)
	}
	if second.NextCursor != "" {
		t.Errorf("page 2 nextCursor = %q, want empty on the last page", second.NextCursor)
	}
}

// TestSessionListZeroTimeCursorExplicitKey covers the same rule with a cursor
// the test builds itself, so the failure cannot be blamed on encodeListCursor.
// The sort order is (updatedAt desc, sessionId desc), so the zero time is the
// smallest key there is and no row at all sorts strictly below it: the page has
// to be empty. A cursor that *is* above every row pages them all, which is the
// control proving the empty page comes from the key and not from a filter that
// silently drops everything.
func TestSessionListZeroTimeCursorExplicitKey(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	seedPersisted(t, store, "a", cwd, "", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), nil)
	seedPersisted(t, store, "b", cwd, "", time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), nil)
	srv := newListServer(store)

	// Control: a cursor above every row yields both, newest first.
	above, err := listCall(t, srv, map[string]any{"cursor": encodeListCursor(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), "z-999")})
	if err != nil {
		t.Fatalf("session/list with a cursor above every row: %v", err)
	}
	if got := listIDs(above); !equalStrings(got, []string{"a", "b"}) {
		t.Fatalf("control page = %v, want [a b] in (updatedAt desc, sessionId desc) order", got)
	}

	// The zero time is the smallest key: nothing sorts below it.
	page, err := listCall(t, srv, map[string]any{"cursor": encodeListCursor(time.Time{}, "z-999")})
	if err != nil {
		t.Fatalf("session/list with a zero-time cursor: %v", err)
	}
	if len(page.Sessions) != 0 {
		t.Fatalf("rows = %v, want an empty page: the zero time is the smallest key of the (updatedAt desc, sessionId desc) order, so no row sorts strictly below it (restarting at page 1 is the defect)", listIDs(page))
	}
	if page.NextCursor != "" {
		t.Errorf("nextCursor = %q, want empty on an empty page", page.NextCursor)
	}
}

// TestSessionListLegacyEmptyCwdLiveSessionKeepsStoredRow pins spec §3.12: a
// persisted session whose header has no cwd is skipped as a file row, but when
// it is live in memory it is listed with its live cwd — and it is still a
// persisted session, so the stored Title and the stored UpdatedAt are what the
// row reports. Inventing a fresh creation time would move an old session to the
// top of the listing and change its cursor key on every process start.
func TestSessionListLegacyEmptyCwdLiveSessionKeepsStoredRow(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	stored := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	const id = "legacy-live"
	hdr := sessionstore.SessionHeader{ID: id, CreatedAt: stored.Add(-time.Hour), UpdatedAt: stored, Title: "old stored title"}
	if err := store.Save(hdr, nil); err != nil {
		t.Fatalf("seed legacy session: %v", err)
	}

	srv := newListServer(store)
	// The session is live (loaded and serving) but its file still has no cwd.
	loadedAt := time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)
	addLiveSession(srv, id, cwd, stateIdle, loadedAt, "", "")

	page, err := listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("session/list: %v", err)
	}
	if len(page.Sessions) != 1 {
		t.Fatalf("rows = %+v, want the one live legacy session", page.Sessions)
	}
	row := page.Sessions[0]
	if row.SessionID != id {
		t.Fatalf("row = %+v, want %q", row, id)
	}
	if row.Cwd != cwd {
		t.Errorf("cwd = %q, want the live cwd %q", row.Cwd, cwd)
	}
	if row.Title != "old stored title" {
		t.Errorf("title = %q, want the stored title %q (a live session that has no in-memory title override keeps the persisted one)", row.Title, "old stored title")
	}
	if got, want := row.UpdatedAt, stored.UTC().Format(time.RFC3339Nano); got != want {
		t.Errorf("updatedAt = %q, want the persisted %q (the session is on disk; only an unpersisted session uses its creation time)", got, want)
	}
}

// TestSessionListLegacyEmptyCwdAfterLoadReportsStoredUpdatedAt is the same
// defect over the real protocol: a legacy (empty cwd) session is loaded, and
// session/list then has to show the persisted UpdatedAt, not the load time.
func TestSessionListLegacyEmptyCwdAfterLoadReportsStoredUpdatedAt(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	stored := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	const id = "20260101-000000-000000-legacyl1"
	hdr := sessionstore.SessionHeader{ID: id, CreatedAt: stored, UpdatedAt: stored}
	if err := store.Save(hdr, nil); err != nil {
		t.Fatalf("seed legacy session: %v", err)
	}
	p := startPeer(t, factoryReturning(newFakeHost()), withStore(store))
	p.initialize(nil)

	mustResult(t, p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}))

	resp := p.call(MethodSessionList, map[string]any{})
	mustResult(t, resp)
	var page ListSessionsResponse
	if err := json.Unmarshal(resp.Result, &page); err != nil {
		t.Fatalf("decode session/list: %v", err)
	}
	if len(page.Sessions) != 1 || page.Sessions[0].SessionID != id {
		t.Fatalf("rows = %+v, want the loaded legacy session", page.Sessions)
	}
	if got, want := page.Sessions[0].UpdatedAt, stored.UTC().Format(time.RFC3339Nano); got != want {
		t.Errorf("updatedAt after load = %q, want the persisted %q", got, want)
	}
	if got := page.Sessions[0].Cwd; got != cwd {
		t.Errorf("cwd = %q, want the loaded cwd %q", got, cwd)
	}
}

// TestSessionListUpdatedAtIsUTC pins spec §3.12: the row's updatedAt is the
// header's UpdatedAt in UTC RFC3339Nano, whatever offset the file stored.
func TestSessionListUpdatedAtIsUTC(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	zone := time.FixedZone("UTC+8", 8*3600)
	local := time.Date(2026, 6, 1, 20, 0, 0, 123456789, zone)
	seedPersisted(t, store, "zoned", cwd, "", local, nil)
	srv := newListServer(store)

	page, err := listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("session/list: %v", err)
	}
	if len(page.Sessions) != 1 {
		t.Fatalf("rows = %+v, want one", page.Sessions)
	}
	want := local.UTC().Format(time.RFC3339Nano)
	if got := page.Sessions[0].UpdatedAt; got != want {
		t.Errorf("updatedAt = %q, want %q", got, want)
	}
	if !strings.HasSuffix(page.Sessions[0].UpdatedAt, "Z") {
		t.Errorf("updatedAt = %q, want a UTC (Z) timestamp", page.Sessions[0].UpdatedAt)
	}
}

// TestSessionListLiveSessionInsertedBetweenPages pins the cursor's purpose: a
// fresh live session appearing between page 1 and page 2 must neither duplicate
// nor hide the persisted rows the cursor still has to deliver.
func TestSessionListLiveSessionInsertedBetweenPages(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	base := time.Date(2026, 4, 4, 4, 4, 4, 0, time.UTC)
	const total = SessionListPageSize + 3
	for i := 0; i < total; i++ {
		seedPersisted(t, store, "p-"+pad3(i), cwd, "", base.Add(time.Duration(i)*time.Second), nil)
	}
	srv := newListServer(store)

	first, err := listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if first.NextCursor == "" {
		t.Fatalf("page 1 has no cursor")
	}

	// A brand new, unpersisted live session shows up while the client pages: its
	// updatedAt is newer than every persisted row, so it sorts onto page 1 and
	// must not shift what the cursor delivers.
	addLiveSession(srv, "fresh-mid-page", t.TempDir(), stateIdle, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), "fresh", "")

	second, err := listCall(t, srv, map[string]any{"cursor": first.NextCursor})
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if len(second.Sessions) != 3 {
		t.Fatalf("page 2 rows = %v, want the 3 persisted rows below the cursor", listIDs(second))
	}
	want := []string{"p-002", "p-001", "p-000"}
	if got := listIDs(second); !equalStrings(got, want) {
		t.Fatalf("page 2 order = %v, want %v", got, want)
	}
}

// TestSessionListSkipsUnusableFiles pins spec §3.12: a file whose name is not a
// safe session id (hand-edited name, temp file, encoding artefact) is never
// turned into a row, and it does not fail the listing either.
func TestSessionListSkipsUnusableFiles(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	seedPersisted(t, store, "good", cwd, "kept", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), nil)

	dir := store.Dir()
	junk := []string{
		"not a session.jsonl",
		"..jsonl",
		"../evil.jsonl",
		"a:b.jsonl",
		"trailing.tmp",
	}
	for _, name := range junk {
		body := `{"version":3,"schemaVersion":3,"id":"x","cwd":"` + cwd + `","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}` + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write junk %q: %v", name, err)
		}
	}

	srv := newListServer(store)
	page, err := listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("session/list: %v", err)
	}
	if got := listIDs(page); !equalStrings(got, []string{"good"}) {
		t.Fatalf("rows = %v, want only the usable session", got)
	}
}

// TestSessionListWireShapeOverProtocol pins the wire contract of §3.12: an
// empty listing encodes sessions as [] (never null), rows carry exactly
// sessionId/cwd/updatedAt plus an optional title, and nextCursor is absent on a
// single page.
func TestSessionListWireShapeOverProtocol(t *testing.T) {
	store := newTestStore(t)
	p := startPeer(t, factoryReturning(newFakeHost()), withStore(store))
	p.initialize(nil)

	empty := p.call(MethodSessionList, map[string]any{})
	mustResult(t, empty)
	if strings.TrimSpace(string(empty.Result)) != `{"sessions":[]}` {
		t.Errorf("empty listing = %s, want {\"sessions\":[]}", empty.Result)
	}

	cwd := t.TempDir()
	seedPersisted(t, store, "shape", cwd, "a title", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), nil)
	resp := p.call(MethodSessionList, map[string]any{})
	mustResult(t, resp)
	var raw struct {
		Sessions []map[string]json.RawMessage `json:"sessions"`
	}
	if err := json.Unmarshal(resp.Result, &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(raw.Sessions) != 1 {
		t.Fatalf("rows = %d, want 1", len(raw.Sessions))
	}
	row := raw.Sessions[0]
	for _, key := range []string{"sessionId", "cwd", "title", "updatedAt"} {
		if _, ok := row[key]; !ok {
			t.Errorf("row is missing %q: %s", key, resp.Result)
		}
	}
	if len(row) != 4 {
		t.Errorf("row has %d members (%s), want exactly sessionId/cwd/title/updatedAt", len(row), resp.Result)
	}
	if _, ok := raw2map(t, resp.Result)["nextCursor"]; ok {
		t.Errorf("nextCursor appeared on a single page: %s", resp.Result)
	}
}

// raw2map decodes a JSON object into a plain map for member presence checks.
func raw2map(t *testing.T, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var out map[string]json.RawMessage
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode object: %v", err)
	}
	return out
}
