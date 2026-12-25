package acp

// Independent adversarial tests for the shared session store against the ACP
// handlers (spec-acp-osc §3.12, §4.4, §4.5):
//
//   - concurrent rename/resume/load/close/list over one persisted session never
//     answers an undocumented error, never leaves a second header line and never
//     leaves the file unreadable;
//   - concurrent renames of one fresh live session keep a single header and a
//     readable seed file, and the last rename is what a read sees;
//   - a title set on a fresh session survives close → resume → list → active
//     load (the seed header is the real header, not a placeholder);
//   - concurrent session/new calls hand out distinct, valid session ids.

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	sessionstore "github.com/roberChen/pigo/internal/session"
)

// countHeaderLines returns the number of JSON header lines in a session file.
func countHeaderLines(t *testing.T, path string) (int, string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	body := string(raw)
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(body), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("session file %s has a non-JSON line %q: %v", path, line, err)
		}
		if _, ok := obj["version"]; ok {
			n++
		}
	}
	return n, body
}

// allowedConcurrentCode reports whether a response to a lifecycle request that
// raced with other lifecycle requests is a documented outcome. Anything else —
// an internal error, invalid params, a "session is being opened" -32900 vs a
// bogus code — fails the test.
func allowedConcurrentCode(t *testing.T, what string, resp rpcMsg) {
	t.Helper()
	if resp.Error == nil {
		return
	}
	code := resp.errorCode(t)
	switch code {
	case CodeSessionBusy, CodeResourceNotFound, CodeRequestCancelled:
		return
	}
	t.Errorf("%s answered an undocumented error code %d: %s", what, code, resp.Error)
}

// TestA1ConcurrentLifecycleRequestsKeepStoreAndTableConsistent hammers one
// persisted session with overlapping set_title/resume/load/close/list requests
// under -race. Every response must be a documented outcome and the file must
// stay a single-header, readable session.
func TestA1ConcurrentLifecycleRequestsKeepStoreAndTableConsistent(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-hammer01"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)

	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		return newFakeHost(), nil
	})
	p := startPeer(t, factory, withStore(store))
	p.initialize(nil)
	path := store.Dir() + "/" + sessionstore.FileName(id)

	for round := 0; round < 6; round++ {
		var wg sync.WaitGroup
		type outcome struct {
			what string
			resp rpcMsg
		}
		outcomes := make(chan outcome, 16)

		// Run one request in its own goroutine and record its response.
		fire := func(what, method string, params map[string]any) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				outcomes <- outcome{what: what, resp: p.call(method, params)}
			}()
		}
		fire("title-a", MethodSessionSetTitle, map[string]any{"sessionId": id, "title": "title-a"})
		fire("title-b", MethodSessionSetTitle, map[string]any{"sessionId": id, "title": "title-b"})
		fire("title-c", MethodSessionSetTitle, map[string]any{"sessionId": id, "title": "title-c"})
		fire("resume", MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd})
		fire("load", MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd})
		fire("list", MethodSessionList, map[string]any{})
		fire("close", MethodSessionClose, map[string]any{"sessionId": id})
		wg.Wait()
		close(outcomes)

		for o := range outcomes {
			allowedConcurrentCode(t, o.what, o.resp)
			if o.what == "list" {
				mustResult(t, o.resp)
			}
		}
		// Drain any replay notifications produced by a winning load/resume.
		_ = drainUpdates(t, p, 20*time.Millisecond)

		if !store.Exists(id) {
			t.Fatalf("round %d: the session file disappeared though nothing deleted it", round)
		}
		n, body := countHeaderLines(t, path)
		if n != 1 {
			t.Fatalf("round %d: the session file has %d header lines, want 1:\n%s", round, n, body)
		}
		hdr, _, err := store.Load(id)
		if err != nil {
			t.Fatalf("round %d: the session file is unreadable: %v", round, err)
		}
		if hdr.ID != id {
			t.Errorf("round %d: header id = %q, want %q", round, hdr.ID, id)
		}
		if hdr.Title != "" && hdr.Title != "title-a" && hdr.Title != "title-b" && hdr.Title != "title-c" {
			t.Errorf("round %d: header title = %q, want one of the requested titles", round, hdr.Title)
		}
		// The session table must still hold at most the one session for this id.
		p.server.mu.Lock()
		live := 0
		for _, s := range p.server.sessions {
			if s.id == id {
				live++
			}
		}
		p.server.mu.Unlock()
		if live > 1 {
			t.Fatalf("round %d: %d live entries for one id", round, live)
		}
	}
}

// TestA1ConcurrentRenamesOfAFreshSessionKeepOneHeader pins §3.12: many renames
// of a session that has no file yet must produce exactly one seed header (never
// two headers, never a truncated file), and the last rename must be readable
// from disk through session/list.
func TestA1ConcurrentRenamesOfAFreshSessionKeepOneHeader(t *testing.T) {
	store := newTestStore(t)
	p := startPeer(t, factoryReturning(newFakeHost()), withStore(store))
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	titles := make([]string, 8)
	for i := range titles {
		titles[i] = "rename-" + string(rune('a'+i))
	}
	var wg sync.WaitGroup
	errs := make(chan rpcMsg, len(titles))
	for _, title := range titles {
		wg.Add(1)
		go func(title string) {
			defer wg.Done()
			errs <- p.call(MethodSessionSetTitle, map[string]any{"sessionId": id, "title": title})
		}(title)
	}
	wg.Wait()
	close(errs)
	for resp := range errs {
		mustResult(t, resp)
	}

	path := store.Dir() + "/" + sessionstore.FileName(id)
	n, body := countHeaderLines(t, path)
	if n != 1 {
		t.Fatalf("the seed file has %d header lines, want 1:\n%s", n, body)
	}
	hdr, msgs, err := store.Load(id)
	if err != nil {
		t.Fatalf("the seed file is unreadable: %v", err)
	}
	if len(msgs) != 0 {
		t.Errorf("the seed file holds %d messages, want none", len(msgs))
	}
	if !containsString(titles, hdr.Title) {
		t.Fatalf("header title = %q, want one of %v", hdr.Title, titles)
	}

	// The in-memory override and the store must agree after a final rename, and
	// session/list must report it.
	mustResult(t, p.call(MethodSessionSetTitle, map[string]any{"sessionId": id, "title": "final-title"}))
	if hdr, _, err = store.Load(id); err != nil || hdr.Title != "final-title" {
		t.Fatalf("after the final rename the file title = %q (err %v), want final-title", hdr.Title, err)
	}
	if n, _ := countHeaderLines(t, path); n != 1 {
		t.Errorf("the final rename left %d header lines, want 1", n)
	}
	listResp := p.call(MethodSessionList, map[string]any{})
	mustResult(t, listResp)
	var page ListSessionsResponse
	if err := json.Unmarshal(listResp.Result, &page); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(page.Sessions) != 1 || page.Sessions[0].Title != "final-title" {
		t.Errorf("listing = %+v, want one session titled final-title", page.Sessions)
	}
}

// TestA1TitleSurvivesCloseResumeListAndActiveLoad pins §3.12 with §4.4: the
// rename of a fresh session is written to a real header, so it must be the
// title seen after the session closes, is listed from disk, and survives an
// active load that replays the (still empty) history.
func TestA1TitleSurvivesCloseResumeListAndActiveLoad(t *testing.T) {
	store := newTestStore(t)
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), withStore(store))
	p.initialize(nil)
	cwd := t.TempDir()
	id, _ := newTestSession(t, p, cwd)

	mustResult(t, p.call(MethodSessionSetTitle, map[string]any{"sessionId": id, "title": "renamed"}))

	listTitle := func() []string {
		t.Helper()
		resp := p.call(MethodSessionList, map[string]any{})
		mustResult(t, resp)
		var page ListSessionsResponse
		if err := json.Unmarshal(resp.Result, &page); err != nil {
			t.Fatalf("decode list: %v", err)
		}
		var out []string
		for _, row := range page.Sessions {
			out = append(out, row.SessionID+"|"+row.Title)
		}
		return out
	}
	if got := listTitle(); !equalStrings(got, []string{id + "|renamed"}) {
		t.Fatalf("live listing = %v, want the renamed session", got)
	}

	// Close drops the in-memory title override; the file keeps it.
	mustResult(t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
	if got := listTitle(); !equalStrings(got, []string{id + "|renamed"}) {
		t.Fatalf("listing after close = %v, want the persisted title", got)
	}

	// An inactive resume rebuilds from the file and lists the same title.
	mustResult(t, p.call(MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd}))
	if got := listTitle(); !equalStrings(got, []string{id + "|renamed"}) {
		t.Fatalf("listing after resume = %v, want the persisted title", got)
	}

	// An active load replays (nothing) and keeps the same title.
	host.setHistory(nil)
	mustResult(t, p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}))
	if got := listTitle(); !equalStrings(got, []string{id + "|renamed"}) {
		t.Fatalf("listing after the active load = %v, want the persisted title", got)
	}
	if got := updateKinds(drainUpdates(t, p, 40*time.Millisecond)); len(got) != 0 {
		t.Errorf("an empty history wrote %v", got)
	}
	// The file still holds exactly one header line and no messages.
	n, body := countHeaderLines(t, store.Dir()+"/"+sessionstore.FileName(id))
	if n != 1 {
		t.Errorf("the file has %d header lines, want 1:\n%s", n, body)
	}
	if _, msgs, err := store.Load(id); err != nil || len(msgs) != 0 {
		t.Errorf("store.Load after load = %d messages, err %v; want none", len(msgs), err)
	}
}

// TestA1ConcurrentSessionNewHandsOutDistinctValidIDs pins §3.4/§9: concurrent
// session/new calls never collide and every id is a legal session-store id that
// session/list reports once.
func TestA1ConcurrentSessionNewHandsOutDistinctValidIDs(t *testing.T) {
	store := newTestStore(t)
	p := startPeer(t, factoryReturning(newFakeHost()), withStore(store))
	p.initialize(nil)
	cwd := t.TempDir()

	const n = 12
	ids := make(chan string, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp := p.call(MethodSessionNew, map[string]any{"cwd": cwd})
			if resp.Error != nil {
				t.Errorf("session/new failed: %s", resp.Error)
				return
			}
			var out NewSessionResponse
			if err := json.Unmarshal(resp.Result, &out); err != nil {
				t.Errorf("decode session/new: %v", err)
				return
			}
			ids <- out.SessionID
		}()
	}
	wg.Wait()
	close(ids)

	seen := make(map[string]bool)
	for id := range ids {
		if err := sessionstore.ValidateID(id); err != nil {
			t.Errorf("session/new produced an invalid id %q: %v", id, err)
		}
		if seen[id] {
			t.Errorf("session/new handed out the id %q twice", id)
		}
		seen[id] = true
	}
	if len(seen) != n {
		t.Fatalf("got %d distinct ids, want %d", len(seen), n)
	}

	listResp := p.call(MethodSessionList, map[string]any{})
	mustResult(t, listResp)
	var page ListSessionsResponse
	if err := json.Unmarshal(listResp.Result, &page); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	listed := make(map[string]int)
	for _, row := range page.Sessions {
		listed[row.SessionID]++
	}
	for id := range seen {
		if listed[id] == 0 {
			t.Errorf("session %q is missing from session/list", id)
		}
		if listed[id] > 1 {
			t.Errorf("session %q is listed %d times", id, listed[id])
		}
	}
	if len(page.Sessions) != n {
		t.Errorf("session/list returned %d rows, want %d", len(page.Sessions), n)
	}
}

// containsString reports whether s is in list.
func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
