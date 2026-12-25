package acp

// This file tests session/list (spec-acp-osc §3.12): the store rows, the live
// session overlay, the (UpdatedAt desc, SessionID desc) order, the opaque
// base64url cursor page and every malformed cursor.

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/jsonrpc"
	sessionstore "github.com/roberChen/pigo/internal/session"
)

// newListServer builds a bare server around one store so handler-level tests
// can drive session/list without a connection.
func newListServer(store *sessionstore.Store) *Server {
	return &Server{
		opts:           Options{},
		sessions:       make(map[string]*session),
		closedIDs:      make(map[string]struct{}),
		store:          store,
		storeChecked:   true,
		promptArrivals: make(map[uint64]*session),
	}
}

// listCall invokes the session/list handler directly.
func listCall(t *testing.T, srv *Server, params map[string]any) (ListSessionsResponse, error) {
	t.Helper()
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			t.Fatalf("marshal params: %v", err)
		}
		raw = b
	}
	out, err := srv.handleSessionList(jsonrpc.InboundRequest{Params: raw})
	if err != nil {
		return ListSessionsResponse{}, err
	}
	return out.(ListSessionsResponse), nil
}

// addLiveSession puts a live session in the table with the given state.
func addLiveSession(srv *Server, id, cwd string, state lifecycleState, createdAt time.Time, title, firstPrompt string) *session {
	sess := newSession(srv, id, cwd)
	sess.state = state
	sess.createdAt = createdAt
	sess.title = title
	sess.firstPrompt = firstPrompt
	sess.host = newFakeHost()
	srv.sessions[id] = sess
	return sess
}

// listIDs returns the session ids of a page in order.
func listIDs(page ListSessionsResponse) []string {
	out := make([]string, 0, len(page.Sessions))
	for _, row := range page.Sessions {
		out = append(out, row.SessionID)
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestSessionListSortsFiltersAndFormats(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	other := t.TempDir()
	base := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	older := base.Add(-time.Hour)

	seedPersisted(t, store, "s1", cwd, "Titled session", older, nil)
	seedPersisted(t, store, "s2", cwd, "", base, agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.TextContent{Type: agentcore.ContentTypeText, Text: "fix the tests\nsecond line"}}},
	})
	seedPersisted(t, store, "s3", cwd, "", older, nil)
	seedPersisted(t, store, "s6", other, "", older, nil)
	// A legacy session with no cwd and a sub-agent transcript are never listed.
	legacy := sessionstore.SessionHeader{ID: "s4", CreatedAt: base, UpdatedAt: base}
	if err := store.Save(legacy, nil); err != nil {
		t.Fatalf("seed legacy: %v", err)
	}
	sub := sessionstore.SessionHeader{ID: "s5", Cwd: cwd, CreatedAt: base, UpdatedAt: base, SubAgent: "explorer"}
	if err := store.Save(sub, nil); err != nil {
		t.Fatalf("seed sub-agent: %v", err)
	}

	srv := newListServer(store)
	page, err := listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("session/list: %v", err)
	}
	// s2 is newest; the three older rows tie and sort by SessionID desc.
	wantOrder := []string{"s2", "s6", "s3", "s1"}
	if got := listIDs(page); !equalStrings(got, wantOrder) {
		t.Fatalf("order = %v, want %v", got, wantOrder)
	}
	if page.NextCursor != "" {
		t.Errorf("nextCursor = %q, want empty on the only page", page.NextCursor)
	}

	byID := map[string]SessionInfo{}
	for _, row := range page.Sessions {
		byID[row.SessionID] = row
	}
	if got := byID["s1"].Title; got != "Titled session" {
		t.Errorf("s1 title = %q, want the stored title", got)
	}
	if got := byID["s2"].Title; got != "fix the tests second line" {
		t.Errorf("s2 title = %q, want the collapsed preview", got)
	}
	if got := byID["s3"].Title; got != "" {
		t.Errorf("s3 title = %q, want it omitted when there is neither a title nor a preview", got)
	}
	if got, want := byID["s2"].UpdatedAt, base.Format(time.RFC3339Nano); got != want {
		t.Errorf("s2 updatedAt = %q, want %q", got, want)
	}
	if got := byID["s2"].Cwd; got != cwd {
		t.Errorf("s2 cwd = %q, want %q", got, cwd)
	}

	// cwd filtering compares cleaned paths.
	filtered, err := listCall(t, srv, map[string]any{"cwd": cwd + "/"})
	if err != nil {
		t.Fatalf("session/list with cwd: %v", err)
	}
	if got := listIDs(filtered); !equalStrings(got, []string{"s2", "s3", "s1"}) {
		t.Fatalf("cwd-filtered order = %v, want [s2 s3 s1]", got)
	}

	// A relative cwd is InvalidParams.
	if _, err := listCall(t, srv, map[string]any{"cwd": "relative"}); jsonrpcErrorCode(err) != CodeInvalidParams {
		t.Errorf("relative cwd error = %v, want -32602", err)
	}
}

func TestSessionListTitleTruncatesToEightyRunes(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	long := strings.Repeat("é", 120)
	seedPersisted(t, store, "long-preview", cwd, "", time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC), agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.TextContent{Type: agentcore.ContentTypeText, Text: long}}},
	})
	srv := newListServer(store)
	page, err := listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("session/list: %v", err)
	}
	if len(page.Sessions) != 1 {
		t.Fatalf("rows = %d, want 1", len(page.Sessions))
	}
	if got := len([]rune(page.Sessions[0].Title)); got != maxListTitleRunes {
		t.Errorf("preview title is %d runes, want %d", got, maxListTitleRunes)
	}
}

func TestSessionListEmptyIsAnArrayNotNull(t *testing.T) {
	store := newTestStore(t)
	srv := newListServer(store)
	raw, err := json.Marshal(func() any {
		out, herr := srv.handleSessionList(jsonrpc.InboundRequest{})
		if herr != nil {
			t.Fatalf("session/list: %v", herr)
		}
		return out
	}())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"sessions":[]`) {
		t.Errorf("empty page = %s, want an empty array (never null)", raw)
	}
}

func TestSessionListPaginationAndCursor(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const total = SessionListPageSize + 5
	for i := 0; i < total; i++ {
		id := "s-" + pad3(i)
		seedPersisted(t, store, id, cwd, "", base.Add(time.Duration(i)*time.Second), nil)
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
		t.Fatalf("page 1 nextCursor is empty with %d sessions left", total-SessionListPageSize)
	}
	// Newest first: s-(total-1) is the first row.
	if got := first.Sessions[0].SessionID; got != "s-"+pad3(total-1) {
		t.Errorf("page 1 first row = %q, want the newest", got)
	}

	second, err := listCall(t, srv, map[string]any{"cursor": first.NextCursor})
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if len(second.Sessions) != 5 {
		t.Fatalf("page 2 rows = %d, want 5", len(second.Sessions))
	}
	if second.NextCursor != "" {
		t.Errorf("page 2 nextCursor = %q, want empty on the last page", second.NextCursor)
	}
	seen := map[string]bool{}
	for _, row := range append(append([]SessionInfo{}, first.Sessions...), second.Sessions...) {
		if seen[row.SessionID] {
			t.Errorf("session %q appeared on both pages", row.SessionID)
		}
		seen[row.SessionID] = true
	}
	if len(seen) != total {
		t.Errorf("pages covered %d sessions, want %d", len(seen), total)
	}

	// A cursor past the last row yields an empty page, not an error.
	past := encodeListCursor(base.Add(-time.Hour), "s-000")
	empty, err := listCall(t, srv, map[string]any{"cursor": past})
	if err != nil {
		t.Fatalf("cursor past the end: %v", err)
	}
	if len(empty.Sessions) != 0 || empty.NextCursor != "" {
		t.Errorf("cursor past the end = %+v, want an empty page", empty)
	}
}

func TestSessionListCursorTieBreaksBySessionIDDesc(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	same := time.Date(2026, 3, 3, 3, 3, 3, 0, time.UTC)
	const total = SessionListPageSize + 1
	for i := 0; i < total; i++ {
		seedPersisted(t, store, "t-"+pad3(i), cwd, "", same, nil)
	}
	srv := newListServer(store)

	first, err := listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if len(first.Sessions) != SessionListPageSize || first.NextCursor == "" {
		t.Fatalf("page 1 = %d rows, cursor %q", len(first.Sessions), first.NextCursor)
	}
	second, err := listCall(t, srv, map[string]any{"cursor": first.NextCursor})
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if len(second.Sessions) != 1 {
		t.Fatalf("page 2 rows = %d, want 1", len(second.Sessions))
	}
	// All timestamps tie, so the order is SessionID descending and the single
	// leftover is the smallest id.
	if got := second.Sessions[0].SessionID; got != "t-000" {
		t.Errorf("page 2 row = %q, want the smallest id", got)
	}
}

func TestSessionListRejectsMalformedCursors(t *testing.T) {
	store := newTestStore(t)
	srv := newListServer(store)
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

	bad := []string{
		"not-base64!!",
		enc("not json"),
		enc("{}"),
		enc(`{"updatedAt":"2026-12-05T12:00:00Z"}`),
		enc(`{"sessionId":"s1"}`),
		enc(`{"updatedAt":"yesterday","sessionId":"s1"}`),
		enc(`{"updatedAt":"2026-12-05T12:00:00Z","sessionId":"../evil"}`),
		base64.URLEncoding.EncodeToString([]byte(`{"updatedAt":"2026-12-05T12:00:00Z","sessionId":"s1"}`)),
	}
	for _, cursor := range bad {
		if _, err := listCall(t, srv, map[string]any{"cursor": cursor}); jsonrpcErrorCode(err) != CodeInvalidParams {
			t.Errorf("cursor %q error = %v, want -32602", cursor, err)
		}
	}
	// A well-formed cursor is accepted.
	good := encodeListCursor(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC), "s1")
	if _, err := listCall(t, srv, map[string]any{"cursor": good}); err != nil {
		t.Errorf("well-formed cursor rejected: %v", err)
	}
}

func TestSessionListOverlaysLiveSessions(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	past := time.Date(2026, 5, 5, 5, 5, 5, 0, time.UTC)
	created := time.Date(2026, 6, 6, 6, 6, 6, 123456789, time.UTC)

	// One persisted session that is also live: the live values win.
	seedPersisted(t, store, "persisted-live", cwd, "stored title", past, nil)
	// Persisted rows whose live session is not listable must disappear.
	seedPersisted(t, store, "loading-live", cwd, "", past, nil)
	seedPersisted(t, store, "replaying-live", cwd, "", past, nil)
	seedPersisted(t, store, "closing-live", cwd, "", past, nil)
	// A persisted-only row to keep.
	seedPersisted(t, store, "persisted-only", cwd, "other", past, nil)

	srv := newListServer(store)
	liveCwd := t.TempDir()
	addLiveSession(srv, "persisted-live", liveCwd, stateIdle, created, "live title", "")
	addLiveSession(srv, "loading-live", cwd, stateLoading, created, "", "")
	addLiveSession(srv, "replaying-live", cwd, stateReplaying, created, "", "")
	addLiveSession(srv, "closing-live", cwd, stateClosing, created, "", "")
	// A fresh, never-persisted session with a first prompt gives the preview.
	addLiveSession(srv, "fresh-idle", liveCwd, stateIdle, created, "", "do the thing\nnow")
	// A fresh session with a title override shows the title, not the preview.
	addLiveSession(srv, "fresh-titled", liveCwd, stateIdle, created, "  my  title ", "ignored")
	// A running session is listed.
	addLiveSession(srv, "fresh-running", liveCwd, stateRunning, created, "", "")

	page, err := listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("session/list: %v", err)
	}
	rows := map[string]SessionInfo{}
	for _, row := range page.Sessions {
		if _, dup := rows[row.SessionID]; dup {
			t.Errorf("session %q was listed twice", row.SessionID)
		}
		rows[row.SessionID] = row
	}
	for _, hidden := range []string{"loading-live", "replaying-live", "closing-live"} {
		if _, ok := rows[hidden]; ok {
			t.Errorf("%q is in a non-listable state but was listed", hidden)
		}
	}
	if _, ok := rows["persisted-only"]; !ok {
		t.Errorf("persisted-only session is missing")
	}
	pl, ok := rows["persisted-live"]
	if !ok {
		t.Fatalf("the live session that overrides a persisted row is missing")
	}
	if pl.Cwd != liveCwd || pl.Title != "live title" {
		t.Errorf("persisted-live row = %+v, want the live cwd and title", pl)
	}
	if got, want := pl.UpdatedAt, past.UTC().Format(time.RFC3339Nano); got != want {
		t.Errorf("persisted-live updatedAt = %q, want the persisted %q", got, want)
	}

	fresh, ok := rows["fresh-idle"]
	if !ok {
		t.Fatalf("the fresh live session is missing")
	}
	if fresh.Cwd != liveCwd || fresh.Title != "do the thing now" {
		t.Errorf("fresh-idle row = %+v, want the live cwd and collapsed first prompt", fresh)
	}
	if got, want := fresh.UpdatedAt, created.UTC().Format(time.RFC3339Nano); got != want {
		t.Errorf("fresh-idle updatedAt = %q, want the immutable creation time %q", got, want)
	}
	if got := rows["fresh-titled"].Title; got != "my title" {
		t.Errorf("fresh-titled title = %q, want the normalized in-memory title", got)
	}
	if _, ok := rows["fresh-running"]; !ok {
		t.Errorf("a running session is missing from the listing")
	}
}

// TestSessionListActiveSessionOverHTTPRoutes pins the end-to-end path: a
// session created over the protocol is listed with its cwd and its immutable
// creation time, and a second list at a later wall-clock moment shows the same
// updatedAt (which is what keeps a cursor key stable across pages).
func TestSessionListActiveSessionOverHTTPRoutes(t *testing.T) {
	store := newTestStore(t)
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), withStore(store))
	p.initialize(nil)
	cwd := t.TempDir()
	id, _ := newTestSession(t, p, cwd)

	listOnce := func() ListSessionsResponse {
		resp := p.call(MethodSessionList, map[string]any{"cwd": cwd})
		mustResult(t, resp)
		var page ListSessionsResponse
		if err := json.Unmarshal(resp.Result, &page); err != nil {
			t.Fatalf("decode session/list: %v", err)
		}
		return page
	}
	first := listOnce()
	if len(first.Sessions) != 1 || first.Sessions[0].SessionID != id {
		t.Fatalf("page = %+v, want the one live session", first.Sessions)
	}
	time.Sleep(15 * time.Millisecond)
	second := listOnce()
	if len(second.Sessions) != 1 {
		t.Fatalf("second page = %+v", second.Sessions)
	}
	if first.Sessions[0].UpdatedAt != second.Sessions[0].UpdatedAt {
		t.Errorf("updatedAt changed between pages: %q → %q", first.Sessions[0].UpdatedAt, second.Sessions[0].UpdatedAt)
	}

	// After a first prompt the preview is the prompt text.
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		h.emit(turnEndEndTurn(runID, "done"))
		h.endRun(runID, nil)
	}
	host.mu.Unlock()
	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "please fix the build"))
	waitFor(t, "the prompt to reach the host", func() bool { return host.submitCount() == 1 })
	mustResult(t, <-promptCh)
	third := listOnce()
	if len(third.Sessions) != 1 || third.Sessions[0].Title != "please fix the build" {
		t.Fatalf("page after a prompt = %+v, want the prompt preview", third.Sessions)
	}
	if third.Sessions[0].UpdatedAt != first.Sessions[0].UpdatedAt {
		t.Errorf("updatedAt changed after the prompt: %q → %q", first.Sessions[0].UpdatedAt, third.Sessions[0].UpdatedAt)
	}
}

// pad3 zero-pads a small non-negative integer to three digits.
func pad3(n int) string {
	s := itoa(n)
	for len(s) < 3 {
		s = "0" + s
	}
	return s
}
