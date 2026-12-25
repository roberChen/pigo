package acp

// Independent adversarial tests for the session lifecycle edges of
// spec-acp-osc §3.4, §4.2 and §4.4 that the existing suites do not pin:
//
//   - a session/load or session/resume in flight holds a loading placeholder:
//     every other session request answers -32900 (never -32002), and a
//     session/cancel notification does NOT abort the build;
//   - two concurrent rebuilds of different sessions never mix their updates;
//   - a $/cancel_request during an active replay flushes the buffered live
//     frames and answers -32800;
//   - a session/close during an active replay with buffered frames flushes them
//     too, and the load answers -32800;
//   - a close timeout answers -32603, keeps the session closing (busy, unlisted)
//     and a second close can still finish the job;
//   - a delete during a load cancels the build, removes the file and answers -32800
//     to the load;
//   - a connection EOF cancels an in-flight load and leaves no placeholder and
//     no unclosed host behind;
//   - a persisted-only session/close keeps the file;
//   - load → close → load rebuilds the host and replays the same history;
//   - an active load refuses a session that already has a queued prompt;
//   - the methods A3 owns (and pigo never declared) still answer -32601;
//   - a closed session answers -32002 + data.sessionId for every session request.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// ownServer is a server driven over pipes that a test can read line by line, so
// it can wait for the initialize response before sending the next request (the
// connection dispatches requests concurrently: a second request racing ahead of
// initialize would legitimately answer -32600).
type ownServer struct {
	srv    *Server
	in     *io.PipeWriter
	served <-chan struct{}
	lines  chan map[string]json.RawMessage
}

// startOwnServer starts an ACP server over pipes.
func startOwnServer(t *testing.T, factory HostFactory, mutate func(*Options)) *ownServer {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	opts := Options{Version: "test-version", Factory: factory, CloseGrace: 500 * time.Millisecond}
	if mutate != nil {
		mutate(&opts)
	}
	if opts.Store == nil {
		if cur := os.Getenv("PIGO_HOME"); cur == "" || cur == ambientPIGOHome {
			t.Setenv("PIGO_HOME", t.TempDir())
		}
	}
	srv, err := NewServer(opts)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(context.Background(), inR, outW)
	}()
	lines := make(chan map[string]json.RawMessage, 256)
	go func() {
		defer close(lines)
		br := bufio.NewReader(outR)
		for {
			line, rerr := br.ReadBytes('\n')
			if trimmed := strings.TrimSpace(string(line)); trimmed != "" {
				var obj map[string]json.RawMessage
				if jerr := json.Unmarshal([]byte(trimmed), &obj); jerr == nil {
					lines <- obj
				}
			}
			if rerr != nil {
				return
			}
		}
	}()
	o := &ownServer{srv: srv, in: inW, served: done, lines: lines}
	t.Cleanup(func() {
		_ = inW.Close()
		_ = outR.Close()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Errorf("the server did not stop")
		}
	})
	return o
}

// writeRawLine writes one raw JSON line to the server's stdin.
func writeRawLine(t *testing.T, w io.Writer, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if _, err := w.Write(append(raw, '\n')); err != nil {
		t.Fatalf("write to server: %v", err)
	}
}

// initialize performs the handshake and waits for its response, so the next
// request cannot race ahead of it.
func (o *ownServer) initialize(t *testing.T) {
	t.Helper()
	writeRawLine(t, o.in, map[string]any{"jsonrpc": "2.0", "id": 1, "method": MethodInitialize, "params": map[string]any{"protocolVersion": 1}})
	deadline := time.After(10 * time.Second)
	for {
		select {
		case obj, ok := <-o.lines:
			if !ok {
				t.Fatalf("the connection closed before the initialize response")
			}
			if id, has := obj["id"]; has && strings.TrimSpace(string(id)) == "1" {
				if _, bad := obj["error"]; bad {
					t.Fatalf("initialize failed: %v", obj)
				}
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for the initialize response")
		}
	}
}

// perSessionHostFactory returns a factory that hands out the host registered for
// each session id, recording every HostRequest.
func perSessionHostFactory(t *testing.T, hosts map[string]*fakeHost) (HostFactory, <-chan HostRequest) {
	t.Helper()
	var mu sync.Mutex
	reqs := make(chan HostRequest, 16)
	return func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		mu.Lock()
		reqs <- req
		h := hosts[req.SessionID]
		mu.Unlock()
		if h == nil {
			return nil, errors.New("no host for " + req.SessionID)
		}
		return h, nil
	}, reqs
}

// sessionUpdateWithSessionID is one session/update notification with its
// sessionId kept.
type sessionUpdateWithSessionID struct {
	SessionID string
	Update    map[string]any
}

// collectSessionUpdates reads session/update notifications until none arrives
// for wait, keeping each notification's sessionId.
func collectSessionUpdates(t *testing.T, p *testPeer, wait time.Duration) []sessionUpdateWithSessionID {
	t.Helper()
	var out []sessionUpdateWithSessionID
	deadline := time.Now().Add(wait)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return out
		}
		m, ok := p.nextNote(remaining)
		if !ok {
			return out
		}
		if m.Method != MethodSessionUpdate {
			continue
		}
		var params struct {
			SessionID string         `json:"sessionId"`
			Update    map[string]any `json:"update"`
		}
		if err := json.Unmarshal(m.Params, &params); err != nil {
			t.Fatalf("bad session/update params: %v", err)
		}
		out = append(out, sessionUpdateWithSessionID{SessionID: params.SessionID, Update: params.Update})
	}
}

// blockingHostFactory returns a factory whose first calls block until release is
// closed, and records the build contexts so a test can assert they were (or
// were not) cancelled.
type blockingBuild struct {
	entered chan string
	release chan struct{}

	mu       sync.Mutex
	contexts map[string]context.Context
	hosts    map[string]*fakeHost
}

func newBlockingBuild() *blockingBuild {
	return &blockingBuild{
		entered:  make(chan string, 8),
		release:  make(chan struct{}),
		contexts: make(map[string]context.Context),
		hosts:    make(map[string]*fakeHost),
	}
}

func (b *blockingBuild) factory(ctx context.Context, req HostRequest) (agenthost.Host, error) {
	b.mu.Lock()
	b.contexts[req.SessionID] = ctx
	h := b.hosts[req.SessionID]
	b.mu.Unlock()
	b.entered <- req.SessionID
	select {
	case <-b.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if h == nil {
		h = newFakeHost()
	}
	return h, nil
}

func (b *blockingBuild) ctxOf(id string) context.Context {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.contexts[id]
}

// TestA2ResumePlaceholderRefusesEveryOtherRequest pins spec §3.4/§4.2: while a
// session/resume is rebuilding a persisted session, the loading placeholder
// answers every session request with -32900 — not -32002 ("unknown") and not a
// silent success — and session/list does not show the half-built session.
func TestA2ResumePlaceholderRefusesEveryOtherRequest(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-rbusy001"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)

	build := newBlockingBuild()
	p := startPeer(t, build.factory, withStore(store))
	p.initialize(nil)

	resumeCh := p.callAsync2(MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd})
	select {
	case got := <-build.entered:
		if got != id {
			t.Fatalf("factory built %q, want %q", got, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("the resume never reached the factory")
	}
	if got := p.server.findSession(id).runStateString(); got != "loading" {
		t.Fatalf("state during the build = %q, want loading", got)
	}

	busy := []struct {
		name   string
		method string
		params map[string]any
	}{
		{"prompt", MethodSessionPrompt, promptText(id, "hi")},
		{"set_mode", MethodSessionSetMode, map[string]any{"sessionId": id, "modeId": ModePlan}},
		{"set_config_option", MethodSessionSetConfigOption, map[string]any{"sessionId": id, "configId": ConfigIDMode, "value": ModeDefault}},
		{"set_title", MethodSessionSetTitle, map[string]any{"sessionId": id, "title": "x"}},
		{"load", MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}},
		{"resume", MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd}},
	}
	for _, tc := range busy {
		t.Run(tc.name, func(t *testing.T) {
			mustErrorCode(t, p.call(tc.method, tc.params), CodeSessionBusy)
		})
	}
	listResp := p.call(MethodSessionList, map[string]any{})
	mustResult(t, listResp)
	var page ListSessionsResponse
	if err := json.Unmarshal(listResp.Result, &page); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	for _, row := range page.Sessions {
		if row.SessionID == id {
			t.Errorf("session/list listed the loading session %q", id)
		}
	}

	close(build.release)
	mustResult(t, <-resumeCh)
	waitFor(t, "the resumed session to become idle", func() bool {
		sess := p.server.findSession(id)
		return sess != nil && sess.runStateString() == "idle"
	})
	if got := collectSessionUpdates(t, p, 30*time.Millisecond); len(got) != 0 {
		t.Errorf("session/resume wrote %d updates, want none", len(got))
	}
}

// TestA2SessionCancelDoesNotAbortALoadBuild pins spec §3.4: session/cancel
// cancels prompt turns, never the loading build. A build that is still running
// when the notification arrives must finish and publish normally.
func TestA2SessionCancelDoesNotAbortALoadBuild(t *testing.T) {
	for _, method := range []string{MethodSessionLoad, MethodSessionResume} {
		t.Run(method, func(t *testing.T) {
			store := newTestStore(t)
			cwd := t.TempDir()
			id := "20260101-000000-000000-nocanc01"
			seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)

			build := newBlockingBuild()
			p := startPeer(t, build.factory, withStore(store))
			p.initialize(nil)

			ch := p.callAsync2(method, map[string]any{"sessionId": id, "cwd": cwd})
			select {
			case <-build.entered:
			case <-time.After(3 * time.Second):
				t.Fatalf("the build never started")
			}
			p.notify(MethodSessionCancel, map[string]any{"sessionId": id})
			// Round-trip a request so the notification has certainly been
			// dispatched, then give its goroutine time to run.
			mustResult(t, p.call(MethodAuthenticate, map[string]any{}))
			time.Sleep(40 * time.Millisecond)

			if bctx := build.ctxOf(id); bctx == nil || bctx.Err() != nil {
				t.Fatalf("session/cancel cancelled the build context (err %v); only close/delete/$/cancel_request may abort a load", bctx.Err())
			}
			if got := p.server.findSession(id).runStateString(); got != "loading" {
				t.Fatalf("state after session/cancel = %q, want loading", got)
			}
			close(build.release)
			resp := <-ch
			mustResult(t, resp)
			waitFor(t, "the session to be idle", func() bool {
				sess := p.server.findSession(id)
				return sess != nil && sess.runStateString() == "idle"
			})
		})
	}
}

// TestA2ConcurrentLoadsOfDifferentSessionsDoNotMixUpdates pins §8.1's "并发
// session（两个会话同时运行、互不串 update）" for the replay path: two inactive
// sessions loaded at the same time each get their own history, in their own
// order, and every notification carries the right sessionId.
func TestA2ConcurrentLoadsOfDifferentSessionsDoNotMixUpdates(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	idA := "20260101-000000-000000-aaaa0001"
	idB := "20260101-000000-000000-bbbb0002"
	seedPersisted(t, store, idA, cwd, "", time.Now().UTC(), nil)
	seedPersisted(t, store, idB, cwd, "", time.Now().UTC(), nil)

	histA := agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "A1"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "A2"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "A3"}}},
	}
	histB := agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "B1"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "B2"}}},
	}
	hostA, hostB := newFakeHost(), newFakeHost()
	hostA.setHistory(histA)
	hostB.setHistory(histB)
	factory, _ := perSessionHostFactory(t, map[string]*fakeHost{idA: hostA, idB: hostB})
	p := startPeer(t, factory, withStore(store))
	p.initialize(nil)

	chA := p.callAsync2(MethodSessionLoad, map[string]any{"sessionId": idA, "cwd": cwd})
	chB := p.callAsync2(MethodSessionLoad, map[string]any{"sessionId": idB, "cwd": cwd})
	mustResult(t, <-chA)
	mustResult(t, <-chB)

	var gotA, gotB, other []string
	for _, u := range collectSessionUpdates(t, p, 80*time.Millisecond) {
		text, _ := u.Update["content"].(map[string]any)["text"].(string)
		switch u.SessionID {
		case idA:
			gotA = append(gotA, text)
		case idB:
			gotB = append(gotB, text)
		default:
			other = append(other, u.SessionID+":"+text)
		}
	}
	if len(other) != 0 {
		t.Errorf("updates with an unexpected sessionId: %v", other)
	}
	if !equalStrings(gotA, []string{"A1", "A2", "A3"}) {
		t.Errorf("session A updates = %v, want [A1 A2 A3]", gotA)
	}
	if !equalStrings(gotB, []string{"B1", "B2"}) {
		t.Errorf("session B updates = %v, want [B1 B2]", gotB)
	}
}

// TestA2CancelRequestDuringActiveReplayFlushesAndAnswersCancelled pins spec §4.2
// step 6: a request cancellation during an active replay must not lose the live
// frames buffered behind the emit gate — they are flushed in order — and the
// load answers -32800 with the session back to idle.
func TestA2CancelRequestDuringActiveReplayFlushesAndAnswersCancelled(t *testing.T) {
	host := newFakeHost()
	srv, sess, buf := startBarePumpedSession(t, host)
	host.setHistory(activeLoadHistory())

	paused, release := pauseAfterMessage(sess)
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := srv.loadActiveSession(ctx, sess, loadTarget{id: sess.id, cwd: sess.cwd})
		done <- err
	}()
	select {
	case <-paused:
	case <-time.After(3 * time.Second):
		t.Fatalf("the replay never reached the pause between messages")
	}
	// A live frame arrives while the gate is closed: it must be buffered.
	host.emit(agenthost.TextDelta{RunID: "run-live", Delta: "live during replay"})
	waitFor(t, "the live frame to be buffered", func() bool { return sess.gatePending() })

	cancel()
	release()
	err := <-done
	if code := jsonrpcErrorCode(err); code != CodeRequestCancelled {
		t.Fatalf("load error = %v (code %d), want -32800", err, code)
	}
	if got := sess.runStateString(); got != "idle" {
		t.Errorf("state after a cancelled replay = %q, want idle", got)
	}
	got := bufferedTexts(t, buf)
	want := []string{"old question", "live during replay"}
	if !equalStrings(got, want) {
		t.Fatalf("frames = %v, want %v (history written so far, then the flushed buffer)", got, want)
	}
}

// TestA2CloseDuringActiveReplayFlushesBufferedFrames pins spec §4.2 step 6 for
// the close path: session/close aborts the replay, the buffered live frame is
// still flushed in order, and the load answers -32800.
func TestA2CloseDuringActiveReplayFlushesBufferedFrames(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	cwd := t.TempDir()
	id, _ := newTestSession(t, p, cwd)
	<-reqs
	host.setHistory(activeLoadHistory())

	sess := p.server.findSession(id)
	paused, release := pauseAfterMessage(sess)
	defer release()
	loadCh := p.callAsync2(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd})
	select {
	case <-paused:
	case <-time.After(3 * time.Second):
		t.Fatalf("the replay never reached the pause between messages")
	}
	host.emit(agenthost.TextDelta{RunID: "run-live", Delta: "live during replay"})
	waitFor(t, "the live frame to be buffered", func() bool { return sess.gatePending() })

	mustResult(t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
	release()
	mustErrorCode(t, <-loadCh, CodeRequestCancelled)

	texts := updateTexts(p, 80*time.Millisecond)
	want := []string{"old question", "live during replay"}
	if !equalStrings(texts, want) {
		t.Fatalf("updates on the wire = %v, want %v (no frame lost on the close path)", texts, want)
	}
	if got := closeCountOf(host); got != 1 {
		t.Errorf("host.Close called %d times, want 1", got)
	}
	if sess := p.server.findSession(id); sess != nil {
		t.Errorf("the closed session is still in the session table (state %q)", sess.runStateString())
	}
}

// TestA2CloseTimeoutKeepsClosingAndRetryFinishes pins spec §3.4: a host whose
// finalizer times out answers -32603, the session stays closing (busy, unlisted,
// still in the table) and a later close waits for the same finalizer and can
// finish the job.
func TestA2CloseTimeoutKeepsClosingAndRetryFinishes(t *testing.T) {
	host := newFakeHost()
	host.closeErr = agenthost.ErrCloseTimeout
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	cwd := t.TempDir()
	id, _ := newTestSession(t, p, cwd)

	mustErrorCode(t, p.call(MethodSessionClose, map[string]any{"sessionId": id}), CodeInternalError)
	sess := p.server.findSession(id)
	if sess == nil || sess.runStateString() != "closing" {
		t.Fatalf("state after a close timeout = %v, want the session still closing in the table", sess)
	}
	// A closing session refuses prompts as busy and is not listed.
	mustErrorCode(t, p.call(MethodSessionPrompt, promptText(id, "hi")), CodeSessionBusy)
	listResp := p.call(MethodSessionList, map[string]any{})
	mustResult(t, listResp)
	var page ListSessionsResponse
	if err := json.Unmarshal(listResp.Result, &page); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	for _, row := range page.Sessions {
		if row.SessionID == id {
			t.Errorf("session/list listed the closing session %q", id)
		}
	}

	// The finalizer recovers: the second close finishes and the session leaves.
	host.mu.Lock()
	host.closeErr = nil
	host.closeResult = agenthost.CloseResult{PersistErr: errors.New("disk full")}
	host.mu.Unlock()
	resp := p.call(MethodSessionClose, map[string]any{"sessionId": id})
	mustResult(t, resp)
	if got := strings.TrimSpace(string(resp.Result)); got != "{}" {
		t.Errorf("session/close result = %s, want {}", got)
	}
	if got := closeCountOf(host); got != 2 {
		t.Errorf("host.Close called %d times, want 2", got)
	}
	if sess := p.server.findSession(id); sess != nil {
		t.Errorf("the closed session is still in the table (state %q)", sess.runStateString())
	}
	// And it is unknown now: -32002 with data.sessionId.
	after := p.call(MethodSessionPrompt, promptText(id, "hi"))
	mustErrorCode(t, after, CodeResourceNotFound)
	if got := decodeSessionIDData(t, after); got != id {
		t.Errorf("data.sessionId = %q, want %q", got, id)
	}
}

// TestA2DeleteDuringLoadCancelsTheBuildAndRemovesTheFile pins spec §3.4: a
// delete of a session that is still loading cancels its build, removes the
// placeholder and the file, answers {}, and the in-flight load answers -32800.
func TestA2DeleteDuringLoadCancelsTheBuildAndRemovesTheFile(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-delload1"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)

	build := newBlockingBuild()
	p := startPeer(t, build.factory, withStore(store))
	p.initialize(nil)

	loadCh := p.callAsync2(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd})
	select {
	case <-build.entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("the load never reached the factory")
	}
	resp := p.call(MethodSessionDelete, map[string]any{"sessionId": id})
	mustResult(t, resp)
	mustErrorCode(t, <-loadCh, CodeRequestCancelled)

	if store.Exists(id) {
		t.Errorf("session/delete kept the session file of a loading session")
	}
	if sess := p.server.findSession(id); sess != nil {
		t.Errorf("the deleted placeholder is still in the table (state %q)", sess.runStateString())
	}
	listResp := p.call(MethodSessionList, map[string]any{})
	mustResult(t, listResp)
	var page ListSessionsResponse
	if err := json.Unmarshal(listResp.Result, &page); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(page.Sessions) != 0 {
		t.Errorf("session/list after the delete = %+v, want empty", page.Sessions)
	}
	// Deleting again is an idempotent success.
	mustResult(t, p.call(MethodSessionDelete, map[string]any{"sessionId": id}))
	mustErrorCode(t, p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}), CodeResourceNotFound)
}

// TestA2ConnectionEOFCancelsAnInFlightLoadAndLeavesNoPlaceholder pins spec
// §3.4/§4.2 and §9: when the client disappears while a load is building, the
// build context is cancelled, the placeholder is removed and nothing is left
// behind.
func TestA2ConnectionEOFCancelsAnInFlightLoadAndLeavesNoPlaceholder(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-eof00001"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)

	entered := make(chan context.Context, 1)
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		entered <- ctx
		<-ctx.Done()
		return nil, ctx.Err()
	})
	o := startOwnServer(t, factory, withStore(store))
	o.initialize(t)
	writeRawLine(t, o.in, map[string]any{"jsonrpc": "2.0", "id": 2, "method": MethodSessionLoad, "params": map[string]any{"sessionId": id, "cwd": cwd}})

	var buildCtx context.Context
	select {
	case buildCtx = <-entered:
	case <-time.After(10 * time.Second):
		t.Fatalf("the load never reached the factory")
	}
	// The client vanishes: stdin EOF.
	if err := o.in.Close(); err != nil {
		t.Fatalf("close stdin: %v", err)
	}
	select {
	case <-buildCtx.Done():
	case <-time.After(3 * time.Second):
		t.Fatalf("the build context was not cancelled when the connection ended")
	}
	select {
	case <-o.served:
	case <-time.After(10 * time.Second):
		t.Fatalf("the server did not stop after EOF")
	}
	o.srv.mu.Lock()
	left := len(o.srv.sessions)
	o.srv.mu.Unlock()
	if left != 0 {
		t.Errorf("the session table still holds %d placeholder(s) after EOF", left)
	}
}

// TestA2ConnectionEOFClosesAHostThatArrivesAfterTheCancel pins the same rule
// one step later: a factory that ignores its context and still returns a host
// after the connection is gone must have that host closed by the handler that
// owns it, with no placeholder left over.
func TestA2ConnectionEOFClosesAHostThatArrivesAfterTheCancel(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-eofhost2"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)

	host := newFakeHost()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		entered <- struct{}{}
		<-release
		return host, nil
	})
	o := startOwnServer(t, factory, withStore(store))
	o.initialize(t)
	writeRawLine(t, o.in, map[string]any{"jsonrpc": "2.0", "id": 2, "method": MethodSessionLoad, "params": map[string]any{"sessionId": id, "cwd": cwd}})
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatalf("the load never reached the factory")
	}
	_ = o.in.Close()
	// Let the factory return its host after the connection is already gone.
	close(release)
	select {
	case <-o.served:
	case <-time.After(10 * time.Second):
		t.Fatalf("the server did not stop after EOF")
	}
	waitFor(t, "the late host to be closed", func() bool { return closeCountOf(host) == 1 })
	if got := closeCountOf(host); got != 1 {
		t.Errorf("host.Close called %d times, want exactly 1", got)
	}
	o.srv.mu.Lock()
	left := len(o.srv.sessions)
	o.srv.mu.Unlock()
	if left != 0 {
		t.Errorf("the session table still holds %d placeholder(s)", left)
	}
}

// TestA2ClosePersistedOnlySessionKeepsTheFile pins spec §3.4: closing a session
// that is only on disk is an idempotent success and never touches the file
// (deleting is session/delete's job).
func TestA2ClosePersistedOnlySessionKeepsTheFile(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-closeend"
	seedPersisted(t, store, id, cwd, "keep me", time.Now().UTC(), nil)
	p := startPeer(t, factoryReturning(newFakeHost()), withStore(store))
	p.initialize(nil)

	first := p.call(MethodSessionClose, map[string]any{"sessionId": id})
	mustResult(t, first)
	if got := strings.TrimSpace(string(first.Result)); got != "{}" {
		t.Errorf("session/close result = %s, want {}", got)
	}
	if !store.Exists(id) {
		t.Fatalf("session/close removed the persisted session file")
	}
	// Idempotent the second time too, and listable since it is still on disk.
	mustResult(t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
	resp := p.call(MethodSessionList, map[string]any{})
	mustResult(t, resp)
	var page ListSessionsResponse
	if err := json.Unmarshal(resp.Result, &page); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(page.Sessions) != 1 || page.Sessions[0].SessionID != id || page.Sessions[0].Title != "keep me" {
		t.Errorf("listing after closing a persisted-only session = %+v", page.Sessions)
	}
}

// TestA2LoadCloseLoadRebuildsAndReplaysAgain pins the lifecycle of a persisted
// session across close: the second load has to rebuild the host through the
// factory and replay the same history with the same message ids.
func TestA2LoadCloseLoadRebuildsAndReplaysAgain(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-reload01"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "q"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "a"}}},
	})

	hist := agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "q"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "a"}}},
	}
	hosts := []*fakeHost{newFakeHost(), newFakeHost()}
	hosts[0].setHistory(hist)
	hosts[1].setHistory(hist)
	var calls int
	var mu sync.Mutex
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		mu.Lock()
		defer mu.Unlock()
		if calls >= len(hosts) {
			t.Errorf("the factory was called more than twice")
			return hosts[len(hosts)-1], nil
		}
		h := hosts[calls]
		calls++
		return h, nil
	})
	p := startPeer(t, factory, withStore(store))
	p.initialize(nil)

	replay := func() []map[string]any {
		t.Helper()
		mustResult(t, p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}))
		return drainUpdates(t, p, 80*time.Millisecond)
	}
	first := replay()
	mustResult(t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
	second := replay()

	var wantTexts []string
	for _, u := range first {
		if k := u["sessionUpdate"]; k == UpdateUserMessageChunk || k == UpdateAgentMessageChunk {
			wantTexts = append(wantTexts, u["content"].(map[string]any)["text"].(string))
		}
	}
	var gotTexts []string
	for _, u := range second {
		gotTexts = append(gotTexts, u["content"].(map[string]any)["text"].(string))
	}
	if !equalStrings(gotTexts, wantTexts) || len(wantTexts) != 2 {
		t.Fatalf("second load replayed %v, want %v", gotTexts, wantTexts)
	}
	// The message ids are the same on both loads.
	for i := range first {
		if first[i]["messageId"] != second[i]["messageId"] {
			t.Errorf("messageId %d changed across close/load: %v → %v", i, first[i]["messageId"], second[i]["messageId"])
		}
	}
	mu.Lock()
	got := calls
	mu.Unlock()
	if got != 2 {
		t.Errorf("factory calls = %d, want 2 (one build per load)", got)
	}
}

// TestA2ActiveLoadRefusesAQueuedPrompt pins spec §3.4: an active load is only
// allowed while the session has no active or queued prompt. A second prompt
// waiting behind a running run makes the load busy (-32900) without disturbing
// the run or the queue.
func TestA2ActiveLoadRefusesAQueuedPrompt(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	cwd := t.TempDir()
	id, _ := newTestSession(t, p, cwd)
	host.setHistory(activeLoadHistory())

	// Prompt 1 starts a run and stays running (no Done yet); prompt 2 queues.
	p1 := p.callAsync2(MethodSessionPrompt, promptText(id, "one"))
	waitFor(t, "the first prompt to reach the host", func() bool { return host.submitCount() == 1 && runIDOf(host) != "" })
	p2 := p.callAsync2(MethodSessionPrompt, promptText(id, "two"))
	waitFor(t, "the second prompt to be queued", func() bool {
		sess := p.server.findSession(id)
		sess.promptMu.Lock()
		defer sess.promptMu.Unlock()
		return len(sess.promptQueue) == 1
	})

	mustErrorCode(t, p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}), CodeSessionBusy)
	if got := p.server.findSession(id).runStateString(); got != "running" {
		t.Errorf("state after the refused load = %q, want running (the refusal must not move it)", got)
	}

	// Wind both runs down: each gets a TurnEnd plus Done.
	runID := runIDOf(host)
	host.emit(turnEndEndTurn(runID, "one done"))
	host.endRun(runID, nil)
	waitFor(t, "the second prompt to reach the host", func() bool { return host.submitCount() == 2 && runIDOf(host) != runID })
	runID2 := runIDOf(host)
	host.emit(turnEndEndTurn(runID2, "two done"))
	host.endRun(runID2, nil)
	mustResult(t, <-p1)
	mustResult(t, <-p2)
	waitFor(t, "the session to settle idle", func() bool {
		sess := p.server.findSession(id)
		return sess != nil && sess.runStateString() == "idle"
	})
}

// TestA2DeleteOfAnActiveReplayingSession pins spec §3.4: deleting a session
// whose active history replay is in progress closes it (cancelling the replay),
// answers {}, and the load answers -32800.
func TestA2DeleteOfAnActiveReplayingSession(t *testing.T) {
	store := newTestStore(t)
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), withStore(store))
	p.initialize(nil)
	cwd := t.TempDir()
	id, _ := newTestSession(t, p, cwd)
	host.setHistory(activeLoadHistory())

	sess := p.server.findSession(id)
	host.mu.Lock()
	host.historyGate = make(chan struct{})
	gate := host.historyGate
	host.mu.Unlock()
	loadCh := p.callAsync2(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd})
	waitFor(t, "the session to enter the replaying state", func() bool {
		return p.server.findSession(id) != nil && p.server.findSession(id).runStateString() == "replaying"
	})
	resp := p.call(MethodSessionDelete, map[string]any{"sessionId": id})
	mustResult(t, resp)
	close(gate)
	mustErrorCode(t, <-loadCh, CodeRequestCancelled)
	if got := closeCountOf(host); got != 1 {
		t.Errorf("host.Close called %d times, want 1", got)
	}
	if got := p.server.findSession(id); got != nil {
		t.Errorf("the deleted session is still in the table (state %q)", got.runStateString())
	}
	if store.Exists(id) {
		t.Errorf("session/delete kept a file for a session that never persisted one")
	}
	_ = sess
}

// TestA2UnimplementedMethodsStillAnswerMethodNotFound pins spec §3.3/§9: the
// methods pigo does not declare (and A3 owns) answer -32601, never a silent {}.
func TestA2UnimplementedMethodsStillAnswerMethodNotFound(t *testing.T) {
	p := startPeer(t, factoryReturning(newFakeHost()), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	methods := []string{
		"session/options",
		"session/fork",
		"session/set_model",
		"fs/read_text_file",
		"fs/write_text_file",
		"terminal/create",
		"terminal/output",
		"terminal/release",
		"session/unknown_method",
	}
	for _, m := range methods {
		t.Run(m, func(t *testing.T) {
			mustErrorCode(t, p.call(m, map[string]any{"sessionId": id}), CodeMethodNotFound)
		})
	}
}

// TestA2ClosedSessionAnswersResourceNotFoundEverywhere pins spec §3.1/§9: once
// a session is closed every session-scoped request answers -32002 carrying
// data.sessionId — never -32602 and never -32900 — while close/delete stay
// idempotent successes.
func TestA2ClosedSessionAnswersResourceNotFoundEverywhere(t *testing.T) {
	store := newTestStore(t)
	p := startPeer(t, factoryReturning(newFakeHost()), withStore(store))
	p.initialize(nil)
	cwd := t.TempDir()
	id, _ := newTestSession(t, p, cwd)
	mustResult(t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))

	requests := []struct {
		name   string
		method string
		params map[string]any
	}{
		{"prompt", MethodSessionPrompt, promptText(id, "hi")},
		{"set_mode", MethodSessionSetMode, map[string]any{"sessionId": id, "modeId": ModePlan}},
		{"set_config_option", MethodSessionSetConfigOption, map[string]any{"sessionId": id, "configId": ConfigIDMode, "value": ModePlan}},
		{"set_title", MethodSessionSetTitle, map[string]any{"sessionId": id, "title": "x"}},
		{"load", MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}},
		{"resume", MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd}},
	}
	for _, tc := range requests {
		t.Run(tc.name, func(t *testing.T) {
			resp := p.call(tc.method, tc.params)
			mustErrorCode(t, resp, CodeResourceNotFound)
			if got := decodeSessionIDData(t, resp); got != id {
				t.Errorf("data.sessionId = %q, want %q", got, id)
			}
		})
	}
	mustResult(t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
	mustResult(t, p.call(MethodSessionDelete, map[string]any{"sessionId": id}))
}

// TestA2ResumeNonActiveRecordsTheSnapshotFromTheRequest pins spec §4.4: an
// inactive resume takes its MCP snapshot from the request, so a later active
// resume/load has to match that list canonically (and a different list is
// -32602, never a silent replacement).
func TestA2ResumeNonActiveRecordsTheSnapshotFromTheRequest(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-snapres1"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)
	host := newFakeHost()
	host.setHistory(activeLoadHistory())
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, withStore(store))
	p.initialize(nil)

	mustResult(t, p.call(MethodSessionResume, map[string]any{
		"sessionId": id,
		"cwd":       cwd,
		"mcpServers": []map[string]any{
			{"name": "alpha", "command": "/bin/echo", "args": []string{"a"}},
		},
	}))
	req := <-reqs
	if len(req.MCPServers) != 1 || req.MCPServers[0].Name != "alpha" {
		t.Fatalf("HostRequest.MCPServers = %+v, want the requested alpha server", req.MCPServers)
	}
	// The same list spelled with an explicit stdio type matches.
	mustResult(t, p.call(MethodSessionResume, map[string]any{
		"sessionId": id, "cwd": cwd,
		"mcpServers": []map[string]any{{"name": "alpha", "type": "stdio", "command": "/bin/echo", "args": []string{"a"}}},
	}))
	// An omitted list keeps the snapshot.
	mustResult(t, p.call(MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd}))
	// A different list is refused by both active resume and active load.
	for _, method := range []string{MethodSessionResume, MethodSessionLoad} {
		mustErrorCode(t, p.call(method, map[string]any{
			"sessionId": id, "cwd": cwd,
			"mcpServers": []map[string]any{{"name": "beta", "command": "/bin/echo"}},
		}), CodeInvalidParams)
	}
	// The matching list still loads and replays.
	mustResult(t, p.call(MethodSessionLoad, map[string]any{
		"sessionId": id, "cwd": cwd,
		"mcpServers": []map[string]any{{"name": "alpha", "command": "/bin/echo", "args": []string{"a"}}},
	}))
	if got := updateKinds(drainUpdates(t, p, 60*time.Millisecond)); len(got) != 2 {
		t.Errorf("replayed updates = %v, want the two history messages", got)
	}
}

// runIDOf reads the fake host's current run id under its lock.
func runIDOf(h *fakeHost) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.currentRun
}

// closeCountOf reads the fake host's Close call count under its lock.
func closeCountOf(h *fakeHost) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closeCount
}
