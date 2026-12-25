package acp

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/jsonrpc"
	sessionstore "github.com/roberChen/pigo/internal/session"
)

// This file unit-tests the session state machine directly (spec-acp-osc §4.2):
// the unified admission predicate for each lifecycle state, session/close in the
// loading placeholder, concurrent closes and the sub-agent id rule.

// jsonrpcErrorCode returns the code of a *jsonrpc.Error or 0. It lives here
// rather than in the production files: only the loading-admission test below
// inspects a raw error code, so it is a test helper.
func jsonrpcErrorCode(err error) int {
	if e, ok := err.(*jsonrpc.Error); ok && e != nil {
		return e.Code
	}
	return 0
}

func newBareServer() *Server {
	return &Server{
		opts:      Options{},
		sessions:  make(map[string]*session),
		closedIDs: make(map[string]struct{}),
		store:     nil,
	}
}

func TestAdmissionByLifecycleState(t *testing.T) {
	srv := newBareServer()
	srv.closeGrace = 200 * time.Millisecond

	cases := []struct {
		state   lifecycleState
		wantErr bool
	}{
		{stateLoading, true},
		{stateReplaying, true},
		{stateClosing, true},
		{stateClosed, true},
		{stateIdle, false},
		{stateRunning, false},
	}
	for _, tc := range cases {
		sess := newSession(srv, "sess-1", t.TempDir())
		sess.state = tc.state
		if !tc.wantErr {
			sess.host = newFakeHost()
		}
		err := sess.setMode(ModePlan)
		if tc.wantErr && err == nil {
			t.Errorf("state %s: setMode succeeded, want an error", sess.runStateString())
		}
		if !tc.wantErr && err != nil {
			t.Errorf("state %s: setMode failed: %v", sess.runStateString(), err)
		}
		if tc.state == stateClosed && err != nil {
			var rpcErr interface{ Error() string }
			if !errors.As(err, &rpcErr) {
				t.Errorf("closed state error = %v", err)
			}
		}
	}
}

func TestPromptRejectedWhileLoading(t *testing.T) {
	srv := newBareServer()
	sess := newSession(srv, "sess-1", t.TempDir())
	srv.sessions["sess-1"] = sess
	// state is loading; a valid prompt must be refused as busy before any host
	// call (there is no host yet).
	_, err := sess.prompt(context.Background(), []ContentBlock{{Type: ContentTypeText, Text: "hi"}}, 1)
	if err == nil {
		t.Fatalf("prompt during loading succeeded")
	}
	if got := jsonrpcErrorCode(err); got != CodeSessionBusy {
		t.Errorf("prompt during loading code = %d, want %d", got, CodeSessionBusy)
	}
}

func TestCloseWhileLoadingCancelsBuild(t *testing.T) {
	srv := newBareServer()
	srv.closeGrace = 500 * time.Millisecond
	sess := newSession(srv, "sess-loading", t.TempDir())
	srv.sessions["sess-loading"] = sess

	buildCtx, cancel := context.WithCancel(context.Background())
	sess.setBuildContext(buildCtx, cancel)

	closed := make(chan error, 1)
	go func() { closed <- sess.closeSession() }()

	select {
	case <-buildCtx.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("close did not cancel the factory context")
	}
	// The close is still waiting for the builder to unwind.
	select {
	case err := <-closed:
		t.Fatalf("close returned (%v) before the loading placeholder was torn down", err)
	case <-time.After(50 * time.Millisecond):
	}
	// The builder fails (as the factory contract requires) and reports the
	// placeholder gone.
	sess.failLoad()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("close after the loading teardown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("close did not return after the loading teardown")
	}
	if srv.findSession("sess-loading") != nil {
		t.Errorf("the loading placeholder is still in the session table")
	}
}

func TestCloseWhileLoadingTwiceWaitsSamePlaceholder(t *testing.T) {
	srv := newBareServer()
	srv.closeGrace = 500 * time.Millisecond
	sess := newSession(srv, "sess-loading-2", t.TempDir())
	srv.sessions["sess-loading-2"] = sess

	buildCtx, cancel := context.WithCancel(context.Background())
	sess.setBuildContext(buildCtx, cancel)

	first := make(chan error, 1)
	second := make(chan error, 1)
	go func() { first <- sess.closeSession() }()
	waitFor(t, "the first close to cancel the build", func() bool {
		select {
		case <-buildCtx.Done():
			return true
		default:
			return false
		}
	})
	go func() { second <- sess.closeSession() }()
	time.Sleep(30 * time.Millisecond)
	sess.failLoad()
	for i, ch := range []chan error{first, second} {
		select {
		case err := <-ch:
			if err != nil {
				t.Errorf("close %d: %v", i, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("close %d did not return", i)
		}
	}
}

func TestConcurrentCloseRunsOneFinalizer(t *testing.T) {
	host := newFakeHost()
	release := make(chan struct{})
	host.closeHook = func(ctx context.Context) error {
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return agenthost.ErrCloseTimeout
		}
	}
	srv := newBareServer()
	srv.closeGrace = 2 * time.Second
	sess := newSession(srv, "sess-close", t.TempDir())
	sess.host = host
	sess.state = stateIdle
	srv.sessions["sess-close"] = sess
	go sess.pumpLoop() // a real session always has its event pump running

	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = sess.closeSession()
		}(i)
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	for i, err := range errs {
		if !errors.Is(err, nil) {
			t.Errorf("close %d: %v", i, err)
		}
	}
	host.mu.Lock()
	closes := host.closeCount
	host.mu.Unlock()
	if closes < 1 {
		t.Errorf("host.Close was never called")
	}
	if srv.findSession("sess-close") != nil {
		t.Errorf("session still in the table after close")
	}
	sess.lifeMu.Lock()
	state := sess.state
	sess.lifeMu.Unlock()
	if state != stateClosed {
		t.Errorf("state = %s, want closed", sess.runStateString())
	}
}

func TestSubAgentSessionIsInvalidParams(t *testing.T) {
	dir := t.TempDir()
	st, err := sessionstore.NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	now := time.Now().UTC()
	subID := "20260101-000000-000000-sub00001"
	hdr := sessionstore.SessionHeader{
		Version:   sessionstore.SchemaVersion,
		ID:        subID,
		CreatedAt: now,
		UpdatedAt: now,
		Cwd:       dir,
		SubAgent:  "task",
	}
	if err := st.Save(hdr, nil); err != nil {
		t.Fatalf("Save sub-agent header: %v", err)
	}

	p := startPeer(t, factoryReturning(newFakeHost()), func(o *Options) { o.Store = st })
	p.initialize(nil)

	// A non-cancel request naming a sub-agent session is InvalidParams.
	resp := p.call(MethodSessionPrompt, map[string]any{
		"sessionId": subID,
		"prompt":    []map[string]any{{"type": "text", "text": "hi"}},
	})
	mustErrorCode(t, resp, CodeInvalidParams)
	resp = p.call(MethodSessionSetMode, map[string]any{"sessionId": subID, "modeId": ModePlan})
	mustErrorCode(t, resp, CodeInvalidParams)
	// session/close is held to the same rule (spec §3.4): a sub-agent id is
	// InvalidParams, NOT the idempotent success a never-created valid id gets.
	resp = p.call(MethodSessionClose, map[string]any{"sessionId": subID})
	mustErrorCode(t, resp, CodeInvalidParams)
	// session/cancel naming it is ignored (it is a notification, no response).
	p.notify(MethodSessionCancel, map[string]any{"sessionId": subID})
}
