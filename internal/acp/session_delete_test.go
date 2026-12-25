package acp

// This file tests session/delete (spec-acp-osc §3.4, §3.12): an active session
// is closed before its file goes, a close that fails leaves the file alone, a
// disk-only session is removed directly, an unknown or already-deleted id is an
// idempotent success, and a delete never cascades to another transcript.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/jsonrpc"
	sessionstore "github.com/roberChen/pigo/internal/session"
)

// deleteCall invokes the session/delete handler directly.
func deleteCall(t *testing.T, srv *Server, params map[string]any) (DeleteSessionResponse, error) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	out, herr := srv.handleSessionDelete(jsonrpc.InboundRequest{Params: raw})
	if herr != nil {
		return DeleteSessionResponse{}, herr
	}
	return out.(DeleteSessionResponse), nil
}

// addPumpedLiveSession puts a live session with a running event pump and a
// fake host in the table, so a close can complete instead of waiting out the
// pump drain grace.
func addPumpedLiveSession(t *testing.T, srv *Server, id, cwd string, state lifecycleState) (*session, *fakeHost) {
	t.Helper()
	host := newFakeHost()
	sess := newSession(srv, id, cwd)
	sess.conn = jsonrpc.NewConn(jsonrpc.ConnConfig{Reader: strings.NewReader(""), Writer: &syncBuffer{}})
	sess.host = host
	sess.state = state
	srv.sessions[id] = sess
	go sess.pumpLoop()
	t.Cleanup(func() {
		sess.stopPump()
		select {
		case <-sess.pumpDone:
		case <-time.After(3 * time.Second):
			t.Errorf("the pump of %s did not exit", id)
		}
	})
	return sess, host
}

func TestDeleteActiveSessionClosesTheHostBeforeRemovingTheFile(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	seedPersisted(t, store, "active-del", cwd, "titled", time.Now().UTC(), agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.TextContent{Type: agentcore.ContentTypeText, Text: "hi"}}},
	})
	srv := newListServer(store)
	sess, host := addPumpedLiveSession(t, srv, "active-del", cwd, stateIdle)

	if _, err := deleteCall(t, srv, map[string]any{"sessionId": "active-del"}); err != nil {
		t.Fatalf("session/delete: %v", err)
	}
	if store.Exists("active-del") {
		t.Errorf("the session file survived the delete")
	}
	if srv.findSession("active-del") != nil {
		t.Errorf("the session is still in the live table")
	}
	if got := sess.runStateString(); got != "closed" {
		t.Errorf("state = %q, want closed", got)
	}
	if host.closeCount != 1 {
		t.Errorf("host.Close called %d times, want 1", host.closeCount)
	}
	if host.cancelCalls != 0 {
		t.Errorf("an idle session called cancel %d times, want 0", host.cancelCalls)
	}
	// Removing the file happened after the close: no session/update about the
	// close may reach the wire, and a second delete is an idempotent success.
	if _, err := deleteCall(t, srv, map[string]any{"sessionId": "active-del"}); err != nil {
		t.Errorf("second delete: %v, want an idempotent success", err)
	}
}

// TestDeleteRunningSessionCancelsTheInFlightRun pins spec §3.4: a delete on an
// active session closes it first, so the in-flight prompt settles as cancelled
// (and $/cancel_request reaches the host), the host is closed once, and only
// then does the file go.
func TestDeleteRunningSessionCancelsTheInFlightRun(t *testing.T) {
	store := newTestStore(t)
	host := newFakeHost() // no autoRun: the run stays in flight
	p := startPeer(t, factoryReturning(host), withStore(store))
	p.initialize(nil)
	cwd := t.TempDir()
	id, _ := newTestSession(t, p, cwd)
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)

	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
	waitFor(t, "the prompt to reach the host", func() bool { return host.submitCount() == 1 })

	mustResult(t, p.call(MethodSessionDelete, map[string]any{"sessionId": id}))
	select {
	case m := <-promptCh:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonCancelled {
			t.Errorf("prompt stopReason = %q, want cancelled", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the in-flight prompt did not settle on delete")
	}
	if host.cancelCalls == 0 {
		t.Errorf("the host was never asked to cancel the in-flight run")
	}
	if host.closeCount != 1 {
		t.Errorf("host.Close called %d times, want 1", host.closeCount)
	}
	if store.Exists(id) {
		t.Errorf("the session file survived the delete")
	}
	if got := p.server.findSession(id); got != nil {
		t.Errorf("the session is still live after delete")
	}
}

func TestDeleteDiskOnlySessionRemovesTheFile(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	seedPersisted(t, store, "disk-del", cwd, "x", time.Now().UTC(), nil)
	srv := newListServer(store)

	if _, err := deleteCall(t, srv, map[string]any{"sessionId": "disk-del"}); err != nil {
		t.Fatalf("session/delete: %v", err)
	}
	if store.Exists("disk-del") {
		t.Errorf("the session file survived the delete")
	}
	// Deleting an id that was never persisted is also a success.
	if _, err := deleteCall(t, srv, map[string]any{"sessionId": "never-existed"}); err != nil {
		t.Errorf("delete of an unknown id = %v, want success", err)
	}
}

func TestDeleteCloseFailureKeepsTheFile(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	seedPersisted(t, store, "close-fails", cwd, "x", time.Now().UTC(), nil)
	srv := newListServer(store)
	srv.closeGrace = 60 * time.Millisecond
	sess, host := addPumpedLiveSession(t, srv, "close-fails", cwd, stateIdle)
	host.closeHook = func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}

	_, err := deleteCall(t, srv, map[string]any{"sessionId": "close-fails"})
	if code := jsonrpcErrorCode(err); code != CodeInternalError {
		t.Fatalf("delete error = %v, want -32603", err)
	}
	if !store.Exists("close-fails") {
		t.Fatalf("the session file was removed although the close failed")
	}
	if srv.findSession("close-fails") != sess {
		t.Errorf("the live session was dropped from the table although the close failed")
	}
	if got := sess.runStateString(); got != "closing" {
		t.Errorf("state = %q, want closing", got)
	}
}

func TestDeleteIgnoresAClosePersistError(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	seedPersisted(t, store, "persist-warn", cwd, "x", time.Now().UTC(), nil)
	srv := newListServer(store)
	_, host := addPumpedLiveSession(t, srv, "persist-warn", cwd, stateIdle)
	host.closeResult = agenthost.CloseResult{PersistErr: errors.New("disk full")}

	if _, err := deleteCall(t, srv, map[string]any{"sessionId": "persist-warn"}); err != nil {
		t.Fatalf("session/delete: %v", err)
	}
	if store.Exists("persist-warn") {
		t.Errorf("the session file survived the delete")
	}
}

func TestDeleteInvalidAndSubAgentIDs(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	updated := time.Now().UTC()
	seedPersisted(t, store, "parent-1", cwd, "", updated, nil)
	sub := sessionstore.SessionHeader{ID: "child-1", Cwd: cwd, SubAgent: "explorer", CreatedAt: updated, UpdatedAt: updated}
	if err := store.Save(sub, nil); err != nil {
		t.Fatalf("seed sub-agent: %v", err)
	}
	child := sessionstore.SessionHeader{ID: "parent-1.sub-9", Cwd: cwd, SubAgent: "explorer", CreatedAt: updated, UpdatedAt: updated}
	if err := store.Save(child, nil); err != nil {
		t.Fatalf("seed child transcript: %v", err)
	}
	srv := newListServer(store)

	invalid := []map[string]any{
		{"sessionId": ""},
		{"sessionId": "   "},
		{"sessionId": "../escape"},
		{"sessionId": "a/b"},
		{},
	}
	for _, params := range invalid {
		if _, err := deleteCall(t, srv, params); jsonrpcErrorCode(err) != CodeInvalidParams {
			t.Errorf("delete(%v) error = %v, want -32602", params, err)
		}
	}
	// A sub-agent transcript is not addressable.
	if _, err := deleteCall(t, srv, map[string]any{"sessionId": "child-1"}); jsonrpcErrorCode(err) != CodeInvalidParams {
		t.Errorf("delete of a sub-agent id = %v, want -32602", err)
	}
	if !store.Exists("child-1") {
		t.Errorf("the sub-agent transcript was removed by a refused delete")
	}

	// Deleting the parent removes only its own file: the child transcript stays.
	if _, err := deleteCall(t, srv, map[string]any{"sessionId": "parent-1"}); err != nil {
		t.Fatalf("delete parent: %v", err)
	}
	if store.Exists("parent-1") {
		t.Errorf("the parent file survived the delete")
	}
	if !store.Exists("parent-1.sub-9") {
		t.Errorf("the delete cascaded into the child transcript")
	}
	if !store.Exists("child-1") {
		t.Errorf("the delete touched an unrelated sub-agent transcript")
	}
}

func TestDeleteWithoutAStoreIsInternalError(t *testing.T) {
	srv := newListServer(nil)
	_, err := deleteCall(t, srv, map[string]any{"sessionId": "no-store"})
	if code := jsonrpcErrorCode(err); code != CodeInternalError {
		t.Errorf("error = %v, want -32603", err)
	}
}

// TestDeleteActiveSessionOverTheProtocol pins the end-to-end wire shape: the
// file and the live session are gone, the result is an empty object, and a
// session/load of the deleted id is resource-not-found.
func TestDeleteActiveSessionOverTheProtocol(t *testing.T) {
	store := newTestStore(t)
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), withStore(store))
	p.initialize(nil)
	cwd := t.TempDir()
	id, _ := newTestSession(t, p, cwd)

	resp := p.call(MethodSessionDelete, map[string]any{"sessionId": id})
	mustResult(t, resp)
	if strings.TrimSpace(string(resp.Result)) != "{}" {
		t.Errorf("delete result = %s, want an empty object", resp.Result)
	}
	if got := p.server.findSession(id); got != nil {
		t.Errorf("the session is still live after delete")
	}
	// The same id can now be loaded and is reported as unknown.
	mustErrorCode(t, p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}), CodeResourceNotFound)
	// A second delete stays an idempotent success.
	mustResult(t, p.call(MethodSessionDelete, map[string]any{"sessionId": id}))
}
