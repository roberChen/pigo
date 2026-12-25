package acp

// This file tests the active half of session/load and session/resume
// (spec-acp-osc §3.4, §4.2, §4.4, R3-02): the busy rules that must leave the
// session idle, the replaying state that refuses every other session request,
// and the no-loss emit gate (buffered live frames are flushed in order and the
// load answers -32900; more than maxPendingFrames back-pressures the emitter
// instead of dropping or growing).

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/jsonrpc"
)

// syncBuffer is defined in replay_test.go; the helpers below read it back.

// bufferedTexts decodes the text of every session/update written to buf so far,
// in order. Unlike noteTexts it does not pin a session id.
func bufferedTexts(t *testing.T, buf *syncBuffer) []string {
	t.Helper()
	raw := strings.TrimSpace(buf.String())
	if raw == "" {
		return nil
	}
	var out []string
	for i, line := range strings.Split(raw, "\n") {
		var note struct {
			Method string `json:"method"`
			Params struct {
				Update map[string]any `json:"update"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &note); err != nil {
			t.Fatalf("notification %d is not JSON: %v (%q)", i, err, line)
		}
		if note.Method != MethodSessionUpdate {
			t.Fatalf("notification %d method = %q, want %q", i, note.Method, MethodSessionUpdate)
		}
		content, _ := note.Params.Update["content"].(map[string]any)
		text, _ := content["text"].(string)
		out = append(out, text)
	}
	return out
}

// pauseAfterMessage installs a replayHook that stops the replay right after the
// first message and stays there until the returned release function is called.
// It is how the active-replay tests inject a live frame at a point where the
// replay holds no lock.
func pauseAfterMessage(sess *session) (paused <-chan struct{}, release func()) {
	pausedCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var once sync.Once
	var holdOnce sync.Once
	sess.replayHook = func() {
		once.Do(func() {
			close(pausedCh)
			holdOnce.Do(func() { <-releaseCh })
		})
	}
	var releaseOnce sync.Once
	return pausedCh, func() {
		releaseOnce.Do(func() {
			sess.replayHook = nil
			close(releaseCh)
		})
	}
}

// startBarePumpedSession wires a live session with a fake host, a capturing
// connection and a running event pump — the pieces an active session/load finds
// in production.
func startBarePumpedSession(t *testing.T, host *fakeHost) (*Server, *session, *syncBuffer) {
	t.Helper()
	srv := newBareServer()
	sess := newSession(srv, "sess-active-load", t.TempDir())
	buf := &syncBuffer{}
	sess.conn = jsonrpc.NewConn(jsonrpc.ConnConfig{Reader: strings.NewReader(""), Writer: buf})
	sess.host = host
	sess.state = stateIdle
	srv.sessions[sess.id] = sess
	go sess.pumpLoop()
	t.Cleanup(func() {
		sess.stopPump()
		select {
		case <-sess.pumpDone:
		case <-time.After(3 * time.Second):
			t.Errorf("the pump did not exit")
		}
	})
	return srv, sess, buf
}

func activeLoadHistory() agentcore.MessageList {
	return agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "old question"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "old answer"}}},
	}
}

func TestActiveLoadReplaysInPlaceWithoutRebuildingTheHost(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	cwd := t.TempDir()
	id, _ := newTestSession(t, p, cwd)
	<-reqs

	host.setHistory(activeLoadHistory())
	resp := p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd})
	mustResult(t, resp)
	var out LoadSessionResponse
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode session/load: %v", err)
	}
	if out.Modes == nil || out.Modes.CurrentModeID != ModeDefault {
		t.Errorf("modes = %+v", out.Modes)
	}
	got := drainUpdates(t, p, 40*time.Millisecond)
	kinds := updateKinds(got)
	want := []string{UpdateUserMessageChunk, UpdateAgentMessageChunk}
	if len(kinds) != len(want) || kinds[0] != want[0] || kinds[1] != want[1] {
		t.Fatalf("replayed kinds = %v, want %v", kinds, want)
	}
	// The host was not rebuilt: the factory saw only the session/new call.
	select {
	case extra := <-reqs:
		t.Fatalf("session/load called the factory again: %+v", extra)
	default:
	}
	if sess := p.server.findSession(id); sess == nil || sess.runStateString() != "idle" {
		t.Errorf("state after active load = %v, want idle", sess)
	}
}

// TestActiveLoadBusyRejectionKeepsIdle pins spec §3.4: a load refused because
// the host is not quiescent answers -32900 and leaves the session serviceable.
func TestActiveLoadBusyRejectionKeepsIdle(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	cwd := t.TempDir()
	id, _ := newTestSession(t, p, cwd)

	// A host-side maintenance/busy window the adapter did not learn about
	// through a run event: the session state is still idle, so the refusal must
	// not move it anywhere.
	host.mu.Lock()
	host.snap.Busy = true
	host.mu.Unlock()
	host.setHistory(activeLoadHistory())
	mustErrorCode(t, p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}), CodeSessionBusy)
	if got := p.server.findSession(id).runStateString(); got != "idle" {
		t.Fatalf("state after a busy rejection = %q, want idle", got)
	}

	host.mu.Lock()
	host.snap.Busy = false
	host.mu.Unlock()
	mustResult(t, p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}))
	_ = drainUpdates(t, p, 20*time.Millisecond)
}

// TestActiveLoadBusyWhileRunningOrWithSubAgent pins the other quiescence
// predicates of spec §3.4: a run in flight, a shell command, a maintenance gate,
// a reload or a background sub-agent all refuse the replay with -32900.
func TestActiveLoadBusyWhileRunningOrWithSubAgent(t *testing.T) {
	setups := []struct {
		name  string
		apply func(h *fakeHost)
	}{
		{"running", func(h *fakeHost) { h.startRun("x") }},
		{"shell busy", func(h *fakeHost) {
			h.mu.Lock()
			h.snap.ShellBusy = true
			h.mu.Unlock()
		}},
		{"gate active", func(h *fakeHost) {
			h.mu.Lock()
			h.snap.Gate.Active = true
			h.mu.Unlock()
		}},
		{"reload in progress", func(h *fakeHost) {
			h.mu.Lock()
			h.snap.Reload.InProgress = true
			h.mu.Unlock()
		}},
		{"sub-agent running", func(h *fakeHost) {
			h.setSubAgents(agenthost.SubAgentSnapshot{ID: "j1"})
		}},
	}
	for _, tc := range setups {
		t.Run(tc.name, func(t *testing.T) {
			host := newFakeHost()
			p := startPeer(t, factoryReturning(host), nil)
			p.initialize(nil)
			cwd := t.TempDir()
			id, _ := newTestSession(t, p, cwd)
			host.setHistory(activeLoadHistory())
			tc.apply(host)
			mustErrorCode(t, p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}), CodeSessionBusy)
		})
	}
}

// TestActiveLoadReplayingRejectsOtherRequests pins spec §3.4/§4.2: while a
// session is replaying, prompt, set_mode, set_config_option, a second load, a
// resume and set_title all answer -32900, and session/list does not show it.
// The replay is held inside HistorySnapshot so the test observes the state
// deterministically.
func TestActiveLoadReplayingRejectsOtherRequests(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	cwd := t.TempDir()
	id, _ := newTestSession(t, p, cwd)
	host.setHistory(activeLoadHistory())

	host.mu.Lock()
	host.historyGate = make(chan struct{})
	gate := host.historyGate
	host.mu.Unlock()

	loadCh := p.callAsync2(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd})
	waitFor(t, "the session to enter the replaying state", func() bool {
		sess := p.server.findSession(id)
		return sess != nil && sess.runStateString() == "replaying"
	})

	busy := []struct {
		name   string
		method string
		params map[string]any
	}{
		{"prompt", MethodSessionPrompt, promptText(id, "hi")},
		{"set_mode", MethodSessionSetMode, map[string]any{"sessionId": id, "modeId": ModePlan}},
		{"set_config_option", MethodSessionSetConfigOption, map[string]any{"sessionId": id, "configId": ConfigIDMode, "value": ModePlan}},
		{"second load", MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}},
		{"resume", MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd}},
		{"set_title", MethodSessionSetTitle, map[string]any{"sessionId": id, "title": "x"}},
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
		t.Fatalf("decode session/list: %v", err)
	}
	for _, row := range page.Sessions {
		if row.SessionID == id {
			t.Errorf("session/list listed the replaying session %q", id)
		}
	}

	close(gate)
	mustResult(t, <-loadCh)
	_ = drainUpdates(t, p, 30*time.Millisecond)
	if got := p.server.findSession(id).runStateString(); got != "idle" {
		t.Errorf("state after the replay = %q, want idle", got)
	}
}

// TestActiveLoadCloseTakeoverAnswersCancelled pins spec §4.2 step 6: a
// session/close that lands while the replay is running takes the session over
// and the load answers -32800.
func TestActiveLoadCloseTakeoverAnswersCancelled(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	cwd := t.TempDir()
	id, _ := newTestSession(t, p, cwd)
	<-reqs
	host.setHistory(activeLoadHistory())

	host.mu.Lock()
	host.historyGate = make(chan struct{})
	gate := host.historyGate
	host.mu.Unlock()

	loadCh := p.callAsync2(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd})
	waitFor(t, "the session to enter the replaying state", func() bool {
		sess := p.server.findSession(id)
		return sess != nil && sess.runStateString() == "replaying"
	})
	mustResult(t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
	close(gate)
	mustErrorCode(t, <-loadCh, CodeRequestCancelled)
}

// TestActiveLoadBuffersLiveFramesAndReportsBusy pins the no-loss gate of spec
// §4.2: a live frame that arrives while the history is being written is
// buffered, flushed after the history in its original order, and the load
// answers -32900 while the session stays idle.
func TestActiveLoadBuffersLiveFramesAndReportsBusy(t *testing.T) {
	host := newFakeHost()
	srv, sess, buf := startBarePumpedSession(t, host)
	host.setHistory(activeLoadHistory())

	// Stop the replay right after the first history message.
	paused, release := pauseAfterMessage(sess)
	defer release()
	done := make(chan error, 1)
	go func() {
		_, err := srv.loadActiveSession(context.Background(), sess, loadTarget{id: sess.id, cwd: sess.cwd})
		done <- err
	}()
	select {
	case <-paused:
	case <-time.After(3 * time.Second):
		t.Fatalf("the replay never reached the pause between messages")
	}
	// The gate is paused and the replay holds no lock: a live event the pump
	// translates must land in the buffer, not on the wire.
	host.emit(agenthost.TextDelta{RunID: "run-live", Delta: "live chunk"})
	waitFor(t, "the live frame to be buffered", func() bool { return sess.gatePending() })
	if got := bufferedTexts(t, buf); len(got) != 1 {
		t.Fatalf("frames before the release = %v, want just the first history message", got)
	}

	release()
	err := <-done
	if code := jsonrpcErrorCode(err); code != CodeSessionBusy {
		t.Fatalf("load error = %v (code %d), want -32900", err, code)
	}
	if got := sess.runStateString(); got != "idle" {
		t.Errorf("state after the busy replay = %q, want idle", got)
	}
	got := bufferedTexts(t, buf)
	want := []string{"old question", "old answer", "live chunk"}
	if len(got) != len(want) {
		t.Fatalf("frames = %v, want %v (history, then the buffered live frame)", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("frames = %v, want %v", got, want)
		}
	}
}

// TestActiveLoadOverflowBackPressuresWithoutLoss pins spec §4.2 item 19: past
// maxPendingFrames buffered frames the emitter blocks (no drop, no unbounded
// growth), the replay still finishes and every frame is written — the history
// first, then the buffer in order, then the back-pressured frame.
func TestActiveLoadOverflowBackPressuresWithoutLoss(t *testing.T) {
	host := newFakeHost()
	srv, sess, buf := startBarePumpedSession(t, host)
	host.setHistory(activeLoadHistory())

	paused, release := pauseAfterMessage(sess)
	defer release()
	done := make(chan error, 1)
	go func() {
		_, err := srv.loadActiveSession(context.Background(), sess, loadTarget{id: sess.id, cwd: sess.cwd})
		done <- err
	}()
	select {
	case <-paused:
	case <-time.After(3 * time.Second):
		t.Fatalf("the replay never reached the pause between messages")
	}

	// One emitter goroutine: the first maxPendingFrames frames buffer, the last
	// one finds the buffer full and waits on the gate.
	emitted := make(chan struct{})
	go func() {
		defer close(emitted)
		for i := 0; i <= maxPendingFrames; i++ {
			sess.emitUpdate(gateFrame(fmt.Sprintf("live-%04d", i)))
		}
	}()
	waitFor(t, "the emitter to be back-pressured", func() bool {
		sess.gateMu.Lock()
		defer sess.gateMu.Unlock()
		return sess.pendingOverflow
	})

	release()
	if err := <-done; jsonrpcErrorCode(err) != CodeSessionBusy {
		t.Fatalf("load error = %v, want -32900", err)
	}
	select {
	case <-emitted:
	case <-time.After(3 * time.Second):
		t.Fatalf("the back-pressured emitter never resumed")
	}
	got := bufferedTexts(t, buf)
	wantLen := 2 + maxPendingFrames + 1
	if len(got) != wantLen {
		t.Fatalf("wrote %d frames, want %d (none dropped)", len(got), wantLen)
	}
	if got[0] != "old question" || got[1] != "old answer" {
		t.Errorf("history frames = %v, want them first", got[:2])
	}
	for i := 0; i <= maxPendingFrames; i++ {
		if want := fmt.Sprintf("live-%04d", i); got[2+i] != want {
			t.Fatalf("frame %d = %q, want %q (buffer order, back-pressured frame last)", 2+i, got[2+i], want)
		}
	}
}

// TestActiveLoadBusyWhenAFrameWasBufferedBeforeTheSnapshot pins spec §4.2 step
// 2: a frame already in the buffer when the snapshot is taken means the host
// was not idle; the history is not written (it may duplicate the frame), the
// buffered frame is flushed and the load answers -32900.
func TestActiveLoadBusyWhenAFrameWasBufferedBeforeTheSnapshot(t *testing.T) {
	host := newFakeHost()
	srv, sess, buf := startBarePumpedSession(t, host)

	host.mu.Lock()
	host.history = append(agentcore.MessageList(nil), activeLoadHistory()...)
	host.historyHook = func() { sess.emitUpdate(gateFrame("live frame")) }
	host.mu.Unlock()

	_, err := srv.loadActiveSession(context.Background(), sess, loadTarget{id: sess.id, cwd: sess.cwd})
	if code := jsonrpcErrorCode(err); code != CodeSessionBusy {
		t.Fatalf("load error = %v (code %d), want -32900", err, code)
	}
	if got := sess.runStateString(); got != "idle" {
		t.Errorf("state after a busy replay = %q, want idle", got)
	}
	// Nothing of the history was written (the snapshot may already contain the
	// live message), and the buffered frame was flushed rather than dropped.
	got := bufferedTexts(t, buf)
	if len(got) != 1 || got[0] != "live frame" {
		t.Fatalf("frames = %v, want just the buffered live frame", got)
	}
}

// TestActiveLoadRequiresAHostAndMatchingMCPServers pins the two remaining
// admission refusals of an active session/load (spec §3.4, §4.4): a live
// session without a host cannot be replayed (-32900), and a non-empty
// mcpServers list that differs from the list the session was started with is
// InvalidParams rather than a silent replacement.
func TestActiveLoadRequiresAHostAndMatchingMCPServers(t *testing.T) {
	t.Run("no host", func(t *testing.T) {
		srv := newListServer(nil)
		sess := newSession(srv, "no-host", t.TempDir())
		sess.state = stateIdle
		srv.sessions[sess.id] = sess
		_, err := srv.loadActiveSession(context.Background(), sess, loadTarget{id: sess.id, cwd: sess.cwd})
		if code := jsonrpcErrorCode(err); code != CodeSessionBusy {
			t.Fatalf("load of a hostless session = %v, want -32900", err)
		}
		if got := sess.runStateString(); got != "idle" {
			t.Errorf("state = %q, want idle", got)
		}
	})

	t.Run("mcp servers must match", func(t *testing.T) {
		host := newFakeHost()
		p := startPeer(t, factoryReturning(host), nil)
		p.initialize(nil)
		cwd := t.TempDir()
		resp := p.call(MethodSessionNew, map[string]any{
			"cwd":        cwd,
			"mcpServers": []map[string]any{{"name": "alpha", "command": "/bin/echo", "args": []string{"x"}}},
		})
		mustResult(t, resp)
		var out NewSessionResponse
		if err := json.Unmarshal(resp.Result, &out); err != nil {
			t.Fatalf("decode session/new: %v", err)
		}
		id := out.SessionID
		host.setHistory(activeLoadHistory())

		// A different server list is refused before anything is written.
		mustErrorCode(t, p.call(MethodSessionLoad, map[string]any{
			"sessionId": id, "cwd": cwd,
			"mcpServers": []map[string]any{{"name": "beta", "command": "/bin/echo"}},
		}), CodeInvalidParams)
		if got := drainUpdates(t, p, 30*time.Millisecond); len(got) != 0 {
			t.Errorf("a refused load wrote updates: %v", got)
		}
		if got := p.server.findSession(id).runStateString(); got != "idle" {
			t.Errorf("state after the refusal = %q, want idle", got)
		}

		// The same list spelled differently is accepted and replays.
		mustResult(t, p.call(MethodSessionLoad, map[string]any{
			"sessionId": id, "cwd": cwd,
			"mcpServers": []map[string]any{{"name": "alpha", "type": "stdio", "command": "/bin/echo", "args": []string{"x"}}},
		}))
		if got := updateKinds(drainUpdates(t, p, 40*time.Millisecond)); len(got) != 2 {
			t.Errorf("replayed updates = %v, want the two history messages", got)
		}
	})
}

// TestActiveResumeRules pins spec §3.4/§4.4 for a live session: idle and running
// are accepted, loading/replaying/closing are -32900, an empty mcpServers list
// keeps the snapshot and a non-empty list must match it (canonically).
func TestActiveResumeRules(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	cwd := t.TempDir()
	resp := p.call(MethodSessionNew, map[string]any{
		"cwd": cwd,
		"mcpServers": []map[string]any{
			{"name": "alpha", "command": "/bin/echo", "args": []string{"a", "b"}, "env": []map[string]any{{"name": "Z", "value": "1"}, {"name": "A", "value": "2"}}},
			{"name": "beta", "type": "http", "url": "https://example.test/mcp"},
		},
	})
	mustResult(t, resp)
	var out NewSessionResponse
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode session/new: %v", err)
	}
	id := out.SessionID
	// The canonical snapshot was recorded from the request, sorted by name.
	if snap := p.server.findSession(id).mcpSnapshotValue(); len(snap) != 2 || snap[0].Name != "alpha" || snap[1].Name != "beta" {
		t.Fatalf("mcp snapshot = %+v, want alpha then beta", snap)
	}

	// Omitted / empty mcpServers keeps the snapshot and is accepted.
	mustResult(t, p.call(MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd}))
	mustResult(t, p.call(MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd, "mcpServers": []any{}}))

	// A canonically equal list is accepted: server order, env entry order and
	// the explicit "http" type (normalized) all differ from the request above.
	mustResult(t, p.call(MethodSessionResume, map[string]any{
		"sessionId": id,
		"cwd":       cwd,
		"mcpServers": []map[string]any{
			{"name": "beta", "type": "http", "url": "https://example.test/mcp"},
			{"name": "alpha", "command": "/bin/echo", "args": []string{"a", "b"}, "env": []map[string]any{{"name": "A", "value": "2"}, {"name": "Z", "value": "1"}}},
		},
	}))

	// A different list is -32602 (never a silent replacement).
	mustErrorCode(t, p.call(MethodSessionResume, map[string]any{
		"sessionId": id,
		"cwd":       cwd,
		"mcpServers": []map[string]any{
			{"name": "alpha", "command": "/bin/echo", "args": []string{"a", "b"}},
		},
	}), CodeInvalidParams)
	// Args are order-sensitive.
	mustErrorCode(t, p.call(MethodSessionResume, map[string]any{
		"sessionId": id,
		"cwd":       cwd,
		"mcpServers": []map[string]any{
			{"name": "alpha", "command": "/bin/echo", "args": []string{"b", "a"}, "env": []map[string]any{{"name": "Z", "value": "1"}, {"name": "A", "value": "2"}}},
			{"name": "beta", "type": "http", "url": "https://example.test/mcp"},
		},
	}), CodeInvalidParams)

	// Active resume is allowed while a run is in flight (spec §4.2).
	runID := host.startRun("hi")
	mustResult(t, p.call(MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd}))
	host.endRun(runID, nil)
	waitFor(t, "the run to settle", func() bool {
		sess := p.server.findSession(id)
		return sess != nil && sess.runStateString() == "idle"
	})
}

// TestReadOnlyLoadAndResumeOfferPlanOnly pins spec §3.11: under --read-only a
// loaded or resumed session advertises the plan mode alone.
func TestReadOnlyLoadAndResumeOfferPlanOnly(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-ro000001"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), func(o *Options) {
		o.Store = store
		o.ReadOnly = true
	})
	p.initialize(nil)

	check := func(t *testing.T, raw json.RawMessage) {
		t.Helper()
		var out struct {
			Modes *SessionModeState `json:"modes"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if out.Modes == nil || out.Modes.CurrentModeID != ModePlan {
			t.Fatalf("modes = %+v, want plan", out.Modes)
		}
		if len(out.Modes.AvailableModes) != 1 || out.Modes.AvailableModes[0].ID != ModePlan {
			t.Fatalf("availableModes = %+v, want only plan", out.Modes.AvailableModes)
		}
	}

	load := p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd})
	mustResult(t, load)
	check(t, load.Result)
	_ = drainUpdates(t, p, 20*time.Millisecond)

	// The loaded session offers plan only, and cannot switch out of it.
	mustErrorCode(t, p.call(MethodSessionSetMode, map[string]any{"sessionId": id, "modeId": ModeDefault}), CodeInvalidParams)

	resume := p.call(MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd})
	mustResult(t, resume)
	check(t, resume.Result)
}
