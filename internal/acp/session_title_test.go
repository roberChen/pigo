package acp

// This file tests session/set_title (spec-acp-osc §3.12, §4.5): normalization,
// the 200-rune cap, synchronous persistence (a header-only seed file for a
// fresh session, an in-place rename otherwise), the busy states, and the rule
// that a rename never clears a title or moves UpdatedAt.

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/jsonrpc"
	sessionstore "github.com/roberChen/pigo/internal/session"
)

// titleCall invokes the session/set_title handler directly.
func titleCall(t *testing.T, srv *Server, params map[string]any) (SetSessionTitleResponse, error) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	out, herr := srv.handleSessionSetTitle(jsonrpc.InboundRequest{Params: raw})
	if herr != nil {
		return SetSessionTitleResponse{}, herr
	}
	return out.(SetSessionTitleResponse), nil
}

// headerOf reads one session header back from the store.
func headerOf(t *testing.T, store *sessionstore.Store, id string) sessionstore.SessionHeader {
	t.Helper()
	hdr, _, err := store.Load(id)
	if err != nil {
		t.Fatalf("load header %s: %v", id, err)
	}
	return hdr
}

// fileLines counts the records of one session file.
func fileLines(t *testing.T, store *sessionstore.Store, id string) []string {
	t.Helper()
	raw, err := os.ReadFile(store.Dir() + "/" + sessionstore.FileName(id))
	if err != nil {
		t.Fatalf("read session file %s: %v", id, err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

func TestSetTitleNormalizesAndPersists(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	created := time.Date(2026, 7, 7, 7, 7, 7, 0, time.UTC)
	srv := newListServer(store)
	addLiveSession(srv, "live-title", cwd, stateIdle, created, "", "")

	cases := []struct {
		in   string
		want string
	}{
		{"  Fix\t the\n\nBUG  ", "Fix the BUG"},
		{"a\x00b\x07c", "abc"},
		{"line one\r\nline two", "line one line two"},
		{"é", "é"},
		{"   a   b   ", "a b"},
	}
	for _, tc := range cases {
		out, err := titleCall(t, srv, map[string]any{"sessionId": "live-title", "title": tc.in})
		if err != nil {
			t.Fatalf("set_title(%q): %v", tc.in, err)
		}
		if out.Title != tc.want {
			t.Errorf("set_title(%q) = %q, want %q", tc.in, out.Title, tc.want)
		}
		if hdr := headerOf(t, store, "live-title"); hdr.Title != tc.want {
			t.Errorf("persisted title = %q, want %q", hdr.Title, tc.want)
		}
		if got := srv.findSession("live-title").titleValue(); got != tc.want {
			t.Errorf("in-memory title = %q, want %q", got, tc.want)
		}
	}

	// A second rename replaces the first rather than appending to it.
	if _, err := titleCall(t, srv, map[string]any{"sessionId": "live-title", "title": "second"}); err != nil {
		t.Fatalf("second set_title: %v", err)
	}
	if got := headerOf(t, store, "live-title").Title; got != "second" {
		t.Errorf("title after the second rename = %q, want %q", got, "second")
	}

	// The rename never touches UpdatedAt: the seed header pinned it to the
	// creation time, and the in-place rename keeps it.
	if got := headerOf(t, store, "live-title").UpdatedAt; !got.Equal(created) {
		t.Errorf("updatedAt = %v, want %v", got, created)
	}
}

func TestSetTitleTruncatesToTwoHundredRunes(t *testing.T) {
	store := newTestStore(t)
	srv := newListServer(store)
	addLiveSession(srv, "long-title", t.TempDir(), stateIdle, time.Now().UTC(), "", "")

	long := strings.Repeat("é", maxSessionTitleRunes+30)
	out, err := titleCall(t, srv, map[string]any{"sessionId": "long-title", "title": long})
	if err != nil {
		t.Fatalf("set_title: %v", err)
	}
	if got := len([]rune(out.Title)); got != maxSessionTitleRunes {
		t.Errorf("title is %d runes, want %d", got, maxSessionTitleRunes)
	}
	if got := len([]rune(headerOf(t, store, "long-title").Title)); got != maxSessionTitleRunes {
		t.Errorf("persisted title is %d runes, want %d", got, maxSessionTitleRunes)
	}

	// A cut that lands on a space must not leave a trailing blank.
	spaced := strings.Repeat("a", maxSessionTitleRunes-1) + " tail"
	out, err = titleCall(t, srv, map[string]any{"sessionId": "long-title", "title": spaced})
	if err != nil {
		t.Fatalf("set_title: %v", err)
	}
	if strings.HasSuffix(out.Title, " ") {
		t.Errorf("title %q ends with a blank", out.Title)
	}
}

func TestSetTitleFreshSessionSeedsHeaderOnlyFile(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	created := time.Date(2026, 8, 8, 8, 8, 8, 0, time.UTC)
	srv := newListServer(store)
	sess := addLiveSession(srv, "seed-fresh", cwd, stateIdle, created, "", "")
	sess.host = newFakeHost()

	if store.Exists("seed-fresh") {
		t.Fatalf("precondition failed: the fresh session already has a file")
	}
	if _, err := titleCall(t, srv, map[string]any{"sessionId": "seed-fresh", "title": "seeded"}); err != nil {
		t.Fatalf("set_title: %v", err)
	}
	lines := fileLines(t, store, "seed-fresh")
	if len(lines) != 1 {
		t.Fatalf("seed file has %d records, want the header only: %v", len(lines), lines)
	}
	hdr := headerOf(t, store, "seed-fresh")
	if hdr.Title != "seeded" || hdr.Cwd != cwd || hdr.ID != "seed-fresh" {
		t.Errorf("seed header = %+v", hdr)
	}
	if hdr.Version != sessionstore.SchemaVersion {
		t.Errorf("seed header version = %d, want %d", hdr.Version, sessionstore.SchemaVersion)
	}
	if !hdr.CreatedAt.Equal(created) || !hdr.UpdatedAt.Equal(created) {
		t.Errorf("seed header times = created %v updated %v, want both %v", hdr.CreatedAt, hdr.UpdatedAt, created)
	}
	if hdr.Model == "" {
		t.Errorf("seed header carries no model: %+v", hdr)
	}
	if _, msgs, err := store.Load("seed-fresh"); err != nil || len(msgs) != 0 {
		t.Errorf("seed file holds %d entries (err %v), want none", len(msgs), err)
	}

	// A seed never overwrites a real file: once the session is persisted with
	// a conversation, a rename keeps the tree and the real header.
	realHdr := seedPersisted(t, store, "seed-fresh", cwd, "old", created.Add(-time.Hour), agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.TextContent{Type: agentcore.ContentTypeText, Text: "hello"}}},
	})
	if _, err := titleCall(t, srv, map[string]any{"sessionId": "seed-fresh", "title": "renamed"}); err != nil {
		t.Fatalf("set_title on a persisted session: %v", err)
	}
	after := headerOf(t, store, "seed-fresh")
	if after.Title != "renamed" {
		t.Errorf("title = %q, want %q", after.Title, "renamed")
	}
	if !after.CreatedAt.Equal(realHdr.CreatedAt) || !after.UpdatedAt.Equal(realHdr.UpdatedAt) {
		t.Errorf("rename moved the header times: created %v updated %v, want %v / %v",
			after.CreatedAt, after.UpdatedAt, realHdr.CreatedAt, realHdr.UpdatedAt)
	}
	if _, msgs, err := store.Load("seed-fresh"); err != nil || len(msgs) != 1 {
		t.Errorf("rename lost the conversation: %d entries, err %v", len(msgs), err)
	}
	if got := fileLines(t, store, "seed-fresh"); len(got) != 2 {
		t.Errorf("file has %d records after the rename, want header + 1 entry", len(got))
	}
}

func TestSetTitlePersistedSessionWithoutLiveHost(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	updated := time.Date(2026, 9, 9, 9, 9, 9, 0, time.UTC)
	seedPersisted(t, store, "disk-only", cwd, "old", updated, agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.TextContent{Type: agentcore.ContentTypeText, Text: "keep me"}}},
	})
	srv := newListServer(store)
	out, err := titleCall(t, srv, map[string]any{"sessionId": "disk-only", "title": "  new\nname "})
	if err != nil {
		t.Fatalf("set_title: %v", err)
	}
	if out.Title != "new name" {
		t.Errorf("title = %q, want %q", out.Title, "new name")
	}
	hdr := headerOf(t, store, "disk-only")
	if hdr.Title != "new name" {
		t.Errorf("persisted title = %q", hdr.Title)
	}
	if !hdr.UpdatedAt.Equal(updated) {
		t.Errorf("updatedAt moved to %v, want %v", hdr.UpdatedAt, updated)
	}
	if _, msgs, err := store.Load("disk-only"); err != nil || len(msgs) != 1 {
		t.Errorf("entries = %d (err %v), want 1", len(msgs), err)
	}
	// The rename shows up in session/list.
	page, err := listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("session/list: %v", err)
	}
	if len(page.Sessions) != 1 || page.Sessions[0].Title != "new name" {
		t.Errorf("listing = %+v, want the new title", page.Sessions)
	}
}

func TestSetTitleValidation(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	srv := newListServer(store)
	addLiveSession(srv, "live-title", cwd, stateIdle, time.Now().UTC(), "keep", "")
	seedPersisted(t, store, "disk-only", cwd, "keep", time.Now().UTC(), nil)
	sub := sessionstore.SessionHeader{ID: "sub-1", Cwd: cwd, SubAgent: "explorer", UpdatedAt: time.Now().UTC(), CreatedAt: time.Now().UTC()}
	if err := store.Save(sub, nil); err != nil {
		t.Fatalf("seed sub-agent: %v", err)
	}

	invalid := []map[string]any{
		{"sessionId": "live-title", "title": ""},
		{"sessionId": "live-title", "title": "   \t\n "},
		{"sessionId": "live-title", "title": "\x00\x07"},
		{"sessionId": "", "title": "x"},
		{"sessionId": "   ", "title": "x"},
		{"sessionId": "../escape", "title": "x"},
		{"sessionId": "a/b", "title": "x"},
		{"title": "x"},
		{"sessionId": "sub-1", "title": "x"},
	}
	for _, params := range invalid {
		if _, err := titleCall(t, srv, params); jsonrpcErrorCode(err) != CodeInvalidParams {
			t.Errorf("set_title(%v) error = %v, want -32602", params, err)
		}
	}
	// Nothing was changed by any of the refusals. The live session had no file
	// to begin with, and no refusal seeded one.
	if store.Exists("live-title") {
		t.Errorf("a refused rename seeded a file: title %q", headerOf(t, store, "live-title").Title)
	}
	if got := srv.findSession("live-title").titleValue(); got != "keep" {
		t.Errorf("in-memory title changed to %q by a refused rename", got)
	}
	if got := headerOf(t, store, "disk-only").Title; got != "keep" {
		t.Errorf("disk title changed to %q by a refused rename", got)
	}
	if got := headerOf(t, store, "sub-1").Title; got != "" {
		t.Errorf("sub-agent title changed to %q", got)
	}

	// An unknown but valid id is resource-not-found with data.sessionId.
	_, err := titleCall(t, srv, map[string]any{"sessionId": "no-such-session", "title": "x"})
	if code := jsonrpcErrorCode(err); code != CodeResourceNotFound {
		t.Fatalf("unknown session error = %v, want -32002", err)
	}
	rpcErr, ok := err.(*jsonrpc.Error)
	if !ok {
		t.Fatalf("error is not *jsonrpc.Error: %T", err)
	}
	var data struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(rpcErr.Data, &data); err != nil || data.SessionID != "no-such-session" {
		t.Errorf("error data = %s (err %v), want sessionId", rpcErr.Data, err)
	}
}

func TestSetTitleBusyStatesRefuseAndLeaveEverythingUntouched(t *testing.T) {
	cases := []struct {
		name  string
		state lifecycleState
		code  int
	}{
		{"loading", stateLoading, CodeSessionBusy},
		{"replaying", stateReplaying, CodeSessionBusy},
		{"closing", stateClosing, CodeSessionBusy},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)
			cwd := t.TempDir()
			updated := time.Date(2026, 10, 10, 10, 10, 10, 0, time.UTC)
			seedPersisted(t, store, "busy-title", cwd, "keep", updated, nil)
			srv := newListServer(store)
			sess := addLiveSession(srv, "busy-title", cwd, tc.state, time.Now().UTC(), "keep", "")

			_, err := titleCall(t, srv, map[string]any{"sessionId": "busy-title", "title": "x"})
			if code := jsonrpcErrorCode(err); code != tc.code {
				t.Fatalf("error = %v, want code %d", err, code)
			}
			if got := headerOf(t, store, "busy-title").Title; got != "keep" {
				t.Errorf("store title = %q after a refusal", got)
			}
			if got := sess.titleValue(); got != "keep" {
				t.Errorf("in-memory title = %q after a refusal", got)
			}
		})
	}
}

func TestSetTitleClosedSessionFallsBackToTheFile(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	seedPersisted(t, store, "closed-live", cwd, "old", time.Date(2026, 11, 11, 11, 11, 11, 0, time.UTC), nil)
	srv := newListServer(store)
	addLiveSession(srv, "closed-live", cwd, stateClosed, time.Now().UTC(), "", "")

	out, err := titleCall(t, srv, map[string]any{"sessionId": "closed-live", "title": "renamed"})
	if err != nil {
		t.Fatalf("set_title: %v", err)
	}
	if out.Title != "renamed" || headerOf(t, store, "closed-live").Title != "renamed" {
		t.Errorf("title = %q, store = %q", out.Title, headerOf(t, store, "closed-live").Title)
	}
}

func TestSetTitleWithoutAStoreIsInternalError(t *testing.T) {
	srv := newListServer(nil)
	addLiveSession(srv, "no-store", t.TempDir(), stateIdle, time.Now().UTC(), "", "")
	_, err := titleCall(t, srv, map[string]any{"sessionId": "no-store", "title": "x"})
	if code := jsonrpcErrorCode(err); code != CodeInternalError {
		t.Errorf("error = %v, want -32603", err)
	}
}

// TestSetTitleSeedKeepsACPTimeOverHostSnapshot pins the acceptance O1 rule: a
// rename seeds a header-only file whose CreatedAt/UpdatedAt are the ACP
// session's creation time (s.createdAt), never the host snapshot's session
// timestamps (the agenthost assembly time, a few ms later). Renaming a fresh
// live session must therefore not move its session/list sort key — the cursor
// key — at all, and the host snapshot still contributes Model/Provider.
func TestSetTitleSeedKeepsACPTimeOverHostSnapshot(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	created := time.Date(2026, 8, 8, 8, 8, 8, 0, time.UTC)
	srv := newListServer(store)
	sess := addLiveSession(srv, "seed-host-time", cwd, stateIdle, created, "", "")

	// The host reports its own assembly-time timestamps, later than createdAt
	// and different from each other: exactly what used to leak into the seed.
	host, ok := sess.host.(*fakeHost)
	if !ok {
		t.Fatalf("live session host = %T, want *fakeHost", sess.host)
	}
	host.mu.Lock()
	host.snap.Session.ID = "seed-host-time"
	host.snap.Session.Cwd = cwd
	host.snap.Session.CreatedAt = created.Add(3 * time.Millisecond)
	host.snap.Session.UpdatedAt = created.Add(5 * time.Millisecond)
	host.snap.Model.ID = "provider/model-a"
	host.snap.Model.Provider = "provider"
	host.mu.Unlock()

	updatedAtOf := func(page ListSessionsResponse) string {
		t.Helper()
		for _, row := range page.Sessions {
			if row.SessionID == "seed-host-time" {
				return row.UpdatedAt
			}
		}
		t.Fatalf("session/list has no row for seed-host-time: %+v", page.Sessions)
		return ""
	}

	before, err := listCall(t, srv, map[string]any{"cwd": cwd})
	if err != nil {
		t.Fatalf("session/list before rename: %v", err)
	}
	wantTime := created.UTC().Format(time.RFC3339Nano)
	if got := updatedAtOf(before); got != wantTime {
		t.Fatalf("unpersisted live session updatedAt = %q, want the ACP createdAt %q", got, wantTime)
	}

	if _, err := titleCall(t, srv, map[string]any{"sessionId": "seed-host-time", "title": "renamed before persist"}); err != nil {
		t.Fatalf("set_title: %v", err)
	}

	hdr := headerOf(t, store, "seed-host-time")
	if !hdr.CreatedAt.Equal(created) || !hdr.UpdatedAt.Equal(created) {
		t.Errorf("seed header times = created %v updated %v, want both the ACP createdAt %v (host reported %v / %v)",
			hdr.CreatedAt, hdr.UpdatedAt, created, created.Add(3*time.Millisecond), created.Add(5*time.Millisecond))
	}
	if hdr.Model == "" || hdr.Provider == "" {
		t.Errorf("seed header lost the host model/provider: %+v", hdr)
	}

	after, err := listCall(t, srv, map[string]any{"cwd": cwd})
	if err != nil {
		t.Fatalf("session/list after rename: %v", err)
	}
	if got := updatedAtOf(after); got != wantTime {
		t.Errorf("rename moved updatedAt: before %q after %q, want both %q", wantTime, got, wantTime)
	}
}
