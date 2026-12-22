package hostremote

// This file pins the session scoping of the adapter's state cache: a state
// reply or state.changed notification produced for a previous session must
// never overwrite the snapshot of the session the adapter switched to. The
// scenario is the one a TUI /new hits under load: a state fetch spawned by the
// old session's trailing events lands after the switch, and its revision
// (counted per session, so not comparable across sessions) is higher than the
// new session's initial revision.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
)

// heldStateTransport is an http.RoundTripper that forwards one matching RPC to
// the real host immediately (so the host computes the old session's state
// while it is still current) and then holds the response until release closes,
// letting the reply be delivered after a session switch.
type heldStateTransport struct {
	base        http.RoundTripper
	method      string
	session     atomic.Value // string
	entered     chan struct{}
	release     chan struct{}
	once        sync.Once
	releaseOnce sync.Once
}

// letGo unblocks a held request exactly once; safe to defer so a failing
// assertion before the test's own release does not park the refreshState
// goroutine and the client's in-flight request forever.
func (tr *heldStateTransport) letGo() {
	tr.releaseOnce.Do(func() { close(tr.release) })
}

type rpcProbe struct {
	Method string `json:"method"`
	Params struct {
		SessionID string `json:"sessionId"`
	} `json:"params"`
}

func (tr *heldStateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	var probe rpcProbe
	want, _ := tr.session.Load().(string)
	if want == "" || json.Unmarshal(body, &probe) != nil ||
		probe.Method != tr.method || probe.Params.SessionID != want {
		return tr.base.RoundTrip(req)
	}
	held := false
	tr.once.Do(func() { held = true })
	if !held {
		return tr.base.RoundTrip(req)
	}
	resp, err := tr.base.RoundTrip(req)
	if err != nil {
		close(tr.entered)
		<-tr.release
		return nil, err
	}
	data, rerr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if rerr != nil {
		close(tr.entered)
		<-tr.release
		return nil, rerr
	}
	resp.Body = io.NopCloser(bytes.NewReader(data))
	resp.ContentLength = int64(len(data))
	close(tr.entered)
	<-tr.release
	return resp, nil
}

// newHeldStateTransport builds a heldStateTransport for one RPC method.
func newHeldStateTransport(method string) *heldStateTransport {
	return &heldStateTransport{
		base:    &http.Transport{Proxy: nil},
		method:  method,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

// connectHeld opens an HTTP owner connection whose transport is tr.
func connectHeld(t *testing.T, m *minired, tr http.RoundTripper) *hostclient.Client {
	t.Helper()
	c, err := hostclient.Connect(hostclient.Options{
		Dir:         m.clientDir,
		Transport:   hostclient.TransportHTTP,
		URL:         m.baseURL,
		Token:       m.ownerTok,
		Client:      "hostremote-state-test",
		CallTimeout: 10 * time.Second,
		HTTPClient:  &http.Client{Transport: tr},
	})
	if err != nil {
		t.Fatalf("hostclient.Connect: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// TestMiniredLateStateFromPreviousSessionIsDropped is the /new race: the old
// session's session.state reply arrives after the switch with a higher
// revision, and must not replace the new session's snapshot.
func TestMiniredLateStateFromPreviousSessionIsDropped(t *testing.T) {
	m := newMinired(t)
	tr := &heldStateTransport{
		base:    &http.Transport{Proxy: nil},
		method:  hostapi.MethodSessionState,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	c := connectHeld(t, m, tr)
	defer tr.letGo()
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})

	sid1 := h.sessionIDValue()
	if sid1 == "" {
		t.Fatal("Open did not establish a session")
	}
	tr.session.Store(sid1)

	// Give the old session a much higher revision and a distinct model label
	// than the fresh session will have, so a wrongly applied reply is visible.
	host1 := m.factory.last(t)
	host1.mu.Lock()
	host1.snap.Rev = 50
	host1.snap.Model.ID = "old-session-model"
	host1.mu.Unlock()

	// Start the fetch while sid1 is still attached; it blocks in the transport
	// after the host has answered for sid1.
	refreshDone := make(chan struct{})
	go func() {
		h.refreshState()
		close(refreshDone)
	}()
	select {
	case <-tr.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("refreshState never issued session.state for the old session")
	}

	// Switch to a fresh session while the old reply is still in flight.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.NewSession(ctx); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sid2 := h.sessionIDValue()
	if sid2 == "" || sid2 == sid1 {
		t.Fatalf("NewSession moved to %q, want a fresh id distinct from %q", sid2, sid1)
	}
	if got := h.Snapshot().Model.ID; got != "script-model" {
		t.Fatalf("snapshot after /new = model %q, want the new session's script-model", got)
	}

	// Deliver the stale reply and let refreshState finish.
	tr.letGo()
	select {
	case <-refreshDone:
	case <-time.After(10 * time.Second):
		t.Fatal("refreshState did not return after its reply was released")
	}

	snap := h.Snapshot()
	if snap.Model.ID != "script-model" {
		t.Fatalf("a late session.state reply from the previous session overwrote the snapshot: model = %q, want script-model", snap.Model.ID)
	}
	if snap.Rev >= 50 {
		t.Fatalf("snapshot rev = %d, want the new session's revision (not the previous session's 50)", snap.Rev)
	}

	// A state fetch for the current session still lands normally.
	host2 := m.factory.last(t)
	host2.mu.Lock()
	host2.snap.Rev = 7
	host2.snap.Model.ID = "new-session-model"
	host2.mu.Unlock()
	h.refreshState()
	if got := h.Snapshot().Model.ID; got != "new-session-model" {
		t.Fatalf("a current-session state fetch was dropped: model = %q, want new-session-model", got)
	}
	if got := h.Snapshot().Rev; got != 7 {
		t.Fatalf("current-session snapshot rev = %d, want 7", got)
	}
}

// TestMiniredStateChangedFromPreviousSessionIsDropped pins the same rule for a
// pushed state.changed notification whose outer session id is not the attached
// session, with no revision comparison across sessions involved.
func TestMiniredStateChangedFromPreviousSessionIsDropped(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.NewSession(ctx); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	cur := h.sessionIDValue()
	before := h.Snapshot()

	// A state.changed frame addressed to another session carries a newer rev
	// and a different model; it must be ignored outright.
	state := hostapi.WireState{
		Rev: 99,
		Snapshot: hostapi.WireSnapshot{
			Rev:   99,
			Model: hostapi.WireModelInfo{ID: "other-session-model"},
		},
	}
	data, err := json.Marshal(hostapi.WireStateChangedData{Rev: 99, State: &state})
	if err != nil {
		t.Fatalf("marshal state.changed: %v", err)
	}
	h.onControl(hostapi.WireEvent{
		Type:      hostapi.EventTypeStateChanged,
		SessionID: "some-other-session",
		Data:      data,
	})
	if got := h.Snapshot(); got.Model.ID != before.Model.ID || got.Rev != before.Rev {
		t.Fatalf("state.changed for another session was applied: model=%q rev=%d, want model=%q rev=%d",
			got.Model.ID, got.Rev, before.Model.ID, before.Rev)
	}

	// The same frame addressed to the current session does apply.
	h.onControl(hostapi.WireEvent{
		Type:      hostapi.EventTypeStateChanged,
		SessionID: cur,
		Data:      data,
	})
	if got := h.Snapshot().Model.ID; got != "other-session-model" {
		t.Fatalf("state.changed for the current session was dropped: model = %q", got)
	}
}

// TestMiniredLateSessionViewFromPreviousSessionIsDropped pins the same session
// scoping for SessionView's cache write: a late session.view reply from the
// session the adapter switched away from must not replace the new session's
// snapshot, while a view of the current session still updates it.
func TestMiniredLateSessionViewFromPreviousSessionIsDropped(t *testing.T) {
	m := newMinired(t)
	tr := newHeldStateTransport(hostapi.MethodSessionView)
	c := connectHeld(t, m, tr)
	defer tr.letGo()
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})

	sid1 := h.sessionIDValue()
	if sid1 == "" {
		t.Fatal("Open did not establish a session")
	}
	tr.session.Store(sid1)

	host1 := m.factory.last(t)
	host1.mu.Lock()
	host1.snap.Rev = 50
	host1.snap.Model.ID = "old-session-model"
	host1.mu.Unlock()

	viewDone := make(chan error, 1)
	go func() {
		_, err := h.SessionView()
		viewDone <- err
	}()
	select {
	case <-tr.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("SessionView never issued session.view for the old session")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.NewSession(ctx); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if got := h.Snapshot().Model.ID; got != "script-model" {
		t.Fatalf("snapshot after /new = model %q, want the new session's script-model", got)
	}

	tr.letGo()
	select {
	case err := <-viewDone:
		if err != nil {
			t.Fatalf("SessionView: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SessionView did not return after its reply was released")
	}

	snap := h.Snapshot()
	if snap.Model.ID != "script-model" {
		t.Fatalf("a late session.view reply from the previous session overwrote the snapshot: model = %q, want script-model", snap.Model.ID)
	}
	if snap.Rev >= 50 {
		t.Fatalf("snapshot rev = %d, want the new session's revision (not the previous session's 50)", snap.Rev)
	}

	host2 := m.factory.last(t)
	host2.mu.Lock()
	host2.snap.Rev = 7
	host2.snap.Model.ID = "new-session-model"
	host2.mu.Unlock()
	if _, err := h.SessionView(); err != nil {
		t.Fatalf("current-session SessionView: %v", err)
	}
	if got := h.Snapshot().Model.ID; got != "new-session-model" {
		t.Fatalf("a current-session SessionView was dropped: model = %q, want new-session-model", got)
	}
}

// TestMiniredLateReloadFromPreviousSessionIsDropped pins the scoping of
// Reload's snapshot and command-catalog writes.
func TestMiniredLateReloadFromPreviousSessionIsDropped(t *testing.T) {
	m := newMinired(t)
	tr := newHeldStateTransport(hostapi.MethodSessionReload)
	c := connectHeld(t, m, tr)
	defer tr.letGo()
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})

	sid1 := h.sessionIDValue()
	if sid1 == "" {
		t.Fatal("Open did not establish a session")
	}
	tr.session.Store(sid1)

	host1 := m.factory.last(t)
	host1.mu.Lock()
	host1.snap.Rev = 50
	host1.snap.Model.ID = "old-session-model"
	host1.mu.Unlock()

	reloadDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, err := h.Reload(ctx)
		reloadDone <- err
	}()
	select {
	case <-tr.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("Reload never issued session.reload for the old session")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.NewSession(ctx); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	tr.letGo()
	select {
	case err := <-reloadDone:
		if err != nil {
			t.Fatalf("Reload: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Reload did not return after its reply was released")
	}

	snap := h.Snapshot()
	if snap.Model.ID != "script-model" {
		t.Fatalf("a late session.reload reply from the previous session overwrote the snapshot: model = %q, want script-model", snap.Model.ID)
	}
	if snap.Rev >= 50 {
		t.Fatalf("snapshot rev = %d, want the new session's revision (not the previous session's 50)", snap.Rev)
	}

	host2 := m.factory.last(t)
	host2.mu.Lock()
	host2.snap.Rev = 7
	host2.snap.Model.ID = "new-session-model"
	host2.mu.Unlock()
	if _, err := h.Reload(ctx); err != nil {
		t.Fatalf("current-session Reload: %v", err)
	}
	if got := h.Snapshot().Model.ID; got != "new-session-model" {
		t.Fatalf("a current-session Reload was dropped: model = %q, want new-session-model", got)
	}
}

// TestMiniredLateSetModelFromPreviousSessionIsDropped pins installSetResult:
// the returned snapshot still describes the setter's own result, but a setter
// reply for the previous session must not replace the new session's cache.
func TestMiniredLateSetModelFromPreviousSessionIsDropped(t *testing.T) {
	m := newMinired(t)
	tr := newHeldStateTransport(hostapi.MethodSessionSetModel)
	c := connectHeld(t, m, tr)
	defer tr.letGo()
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})

	sid1 := h.sessionIDValue()
	if sid1 == "" {
		t.Fatal("Open did not establish a session")
	}
	tr.session.Store(sid1)

	host1 := m.factory.last(t)
	host1.mu.Lock()
	host1.snap.Rev = 50
	host1.snap.Model.ID = "old-session-model"
	host1.mu.Unlock()

	type setOutcome struct {
		res agenthost.SetResult
		err error
	}
	setDone := make(chan setOutcome, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		res, err := h.SetModel(ctx, "old-model")
		setDone <- setOutcome{res: res, err: err}
	}()
	select {
	case <-tr.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("SetModel never issued session.setModel for the old session")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.NewSession(ctx); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	tr.letGo()
	select {
	case out := <-setDone:
		if out.err != nil {
			t.Fatalf("SetModel: %v", out.err)
		}
		// The call's own result still describes its reply.
		if out.res.Snapshot.Model.ID != "old-session-model" {
			t.Fatalf("SetModel result snapshot model = %q, want its own old-session-model", out.res.Snapshot.Model.ID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SetModel did not return after its reply was released")
	}

	snap := h.Snapshot()
	if snap.Model.ID != "script-model" {
		t.Fatalf("a late session.setModel reply from the previous session overwrote the snapshot: model = %q, want script-model", snap.Model.ID)
	}
	if snap.Rev >= 50 {
		t.Fatalf("snapshot rev = %d, want the new session's revision (not the previous session's 50)", snap.Rev)
	}

	host2 := m.factory.last(t)
	host2.mu.Lock()
	host2.snap.Rev = 9
	host2.snap.Model.ID = "new-session-model"
	host2.mu.Unlock()
	if _, err := h.SetModel(ctx, "new-model"); err != nil {
		t.Fatalf("current-session SetModel: %v", err)
	}
	if got := h.Snapshot().Model.ID; got != "new-session-model" {
		t.Fatalf("a current-session SetModel was dropped: model = %q, want new-session-model", got)
	}
}
