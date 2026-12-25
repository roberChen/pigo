package acp

// This file covers the remaining cancellation corners of an inactive
// session/load (spec-acp-osc §3.4, §4.2): a $/cancel_request that lands while
// the history is being replayed, a session/close that takes the placeholder
// over mid-replay, and a factory that returns a host after a close already
// claimed the placeholder. In each case the load answers -32800, the host is
// closed exactly once by whoever owns it, and the placeholder never reaches the
// wire.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// TestLoadCancelDuringReplayStopsAndClosesTheHost pins spec §3.4: cancelling an
// inactive load mid-history stops the replay (the rest of the history never
// reaches the wire), closes the host the handler still owned, answers -32800
// and leaves no placeholder behind.
func TestLoadCancelDuringReplayStopsAndClosesTheHost(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-replaycx"
	hist := agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Type: agentcore.ContentTypeText, Text: "one"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Type: agentcore.ContentTypeText, Text: "two"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Type: agentcore.ContentTypeText, Text: "three"}}},
	}
	seedPersisted(t, store, id, cwd, "", time.Now().UTC().Add(-time.Hour), hist)

	host := newFakeHost()
	host.setHistory(hist)
	var (
		peer   *testPeer
		held   = make(chan struct{}, 1)
		goOn   = make(chan struct{})
		hooked = false
	)
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		// The placeholder already exists: install the replay seam so the test can
		// stop the replay after the first message while no lock is held.
		if sess := peer.server.findSession(req.SessionID); sess != nil {
			sess.replayHook = func() {
				if !hooked {
					hooked = true
					held <- struct{}{}
					<-goOn
				}
			}
		}
		return host, nil
	})
	peer = startPeer(t, factory, withStore(store))
	peer.initialize(nil)

	rawID, loadCh := peer.callAsync(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd})
	select {
	case <-held:
	case <-time.After(3 * time.Second):
		t.Fatalf("the replay never reached the first message")
	}
	// Exactly one replayed update is on the wire so far.
	if got := updateTexts(peer, 30*time.Millisecond); len(got) != 1 || got[0] != "one" {
		t.Fatalf("updates before the cancel = %v, want [one]", got)
	}
	sess := peer.server.findSession(id)
	peer.notify(MethodCancelRequest, map[string]any{"requestId": json.RawMessage(rawID)})
	// The cancel is applied by the read loop, not by the notify call itself:
	// wait until the load's build context is cancelled before the replay is
	// allowed to continue, so the ordering under test is deterministic.
	waitFor(t, "the load context to be cancelled", func() bool {
		sess.lifeMu.Lock()
		defer sess.lifeMu.Unlock()
		return sess.buildCtx != nil && sess.buildCtx.Err() != nil
	})
	close(goOn)

	select {
	case resp := <-loadCh:
		mustErrorCode(t, resp, CodeRequestCancelled)
	case <-time.After(5 * time.Second):
		t.Fatalf("the cancelled load never answered")
	}
	host.mu.Lock()
	closes := host.closeCount
	host.mu.Unlock()
	if closes != 1 {
		t.Errorf("host.Close calls = %d, want 1 (the handler still owned the host)", closes)
	}
	if got := updateTexts(peer, 40*time.Millisecond); len(got) != 0 {
		t.Errorf("the cancelled replay kept writing: %v", got)
	}
	if got := peer.server.findSession(id); got != nil {
		t.Errorf("the placeholder %q survived the cancelled load", id)
	}
	mustErrorCode(t, peer.call(MethodSessionPrompt, promptText(id, "hi")), CodeResourceNotFound)
}

// TestLoadCloseDuringReplayAnswersCancelled pins the same corner for
// session/close: the close takes the placeholder over mid-replay, owns the host
// from then on, answers {} and the load answers -32800 without writing the rest
// of the history.
func TestLoadCloseDuringReplayAnswersCancelled(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-replaycl"
	hist := agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Type: agentcore.ContentTypeText, Text: "one"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.TextContent{Type: agentcore.ContentTypeText, Text: "two"}}},
	}
	seedPersisted(t, store, id, cwd, "", time.Now().UTC().Add(-time.Hour), hist)

	host := newFakeHost()
	host.setHistory(hist)
	gate := make(chan struct{})
	host.mu.Lock()
	host.historyGate = gate
	host.mu.Unlock()
	peer := startPeer(t, factoryReturning(host), withStore(store))
	peer.initialize(nil)

	loadCh := peer.callAsync2(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd})
	waitFor(t, "the placeholder to enter the replaying state", func() bool {
		sess := peer.server.findSession(id)
		return sess != nil && sess.runStateString() == "replaying"
	})

	mustResult(t, peer.call(MethodSessionClose, map[string]any{"sessionId": id}))
	close(gate)
	mustErrorCode(t, <-loadCh, CodeRequestCancelled)

	host.mu.Lock()
	closes := host.closeCount
	host.mu.Unlock()
	if closes != 1 {
		t.Errorf("host.Close calls = %d, want 1 (the close path owns the host)", closes)
	}
	if got := updateTexts(peer, 40*time.Millisecond); len(got) != 0 {
		t.Errorf("the closed replay wrote updates: %v", got)
	}
	if sess := peer.server.findSession(id); sess != nil {
		t.Errorf("the placeholder %q survived the close", id)
	}
}

// TestLoadFactoryReturningAfterCloseClosesTheHostGracefully pins the last
// cancellation corner: a factory that ignores the cancelled context and returns
// a host anyway cannot publish it. The handler closes it itself, the close
// answers {} and the load answers -32800.
func TestLoadFactoryReturningAfterCloseClosesTheHostGracefully(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-latehost"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC().Add(-time.Hour), nil)

	host := newFakeHost()
	host.setHistory(agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Type: agentcore.ContentTypeText, Text: "one"}}},
	})
	entered := make(chan struct{}, 1)
	goOn := make(chan struct{})
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		entered <- struct{}{}
		<-goOn // ignores the cancelled context on purpose
		return host, nil
	})
	peer := startPeer(t, factory, withStore(store))
	peer.initialize(nil)

	loadCh := peer.callAsync2(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("the factory was never called")
	}
	closeCh := peer.callAsync2(MethodSessionClose, map[string]any{"sessionId": id})
	waitFor(t, "the close to claim the loading placeholder", func() bool {
		sess := peer.server.findSession(id)
		if sess == nil {
			return false
		}
		sess.lifeMu.Lock()
		defer sess.lifeMu.Unlock()
		return sess.state == stateClosing
	})
	close(goOn)

	select {
	case resp := <-closeCh:
		mustResult(t, resp)
	case <-time.After(5 * time.Second):
		t.Fatalf("session/close did not return")
	}
	mustErrorCode(t, <-loadCh, CodeRequestCancelled)

	host.mu.Lock()
	closes := host.closeCount
	host.mu.Unlock()
	if closes != 1 {
		t.Errorf("host.Close calls = %d, want 1 (the handler closed what it never published)", closes)
	}
	if got := updateTexts(peer, 40*time.Millisecond); len(got) != 0 {
		t.Errorf("an unpublished host wrote updates: %v", got)
	}
	if sess := peer.server.findSession(id); sess != nil {
		t.Errorf("the placeholder %q survived", id)
	}
}

// updateTexts drains the session/update notifications already queued on peer
// and returns their texts in order.
func updateTexts(peer *testPeer, wait time.Duration) []string {
	var out []string
	deadline := time.Now().Add(wait)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return out
		}
		m, ok := peer.nextNote(remaining)
		if !ok {
			return out
		}
		if m.Method != MethodSessionUpdate {
			continue
		}
		var params struct {
			Update map[string]any `json:"update"`
		}
		if err := json.Unmarshal(m.Params, &params); err != nil {
			continue
		}
		if content, ok := params.Update["content"].(map[string]any); ok {
			if text, ok := content["text"].(string); ok {
				out = append(out, text)
			}
		}
	}
}
