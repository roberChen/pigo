// This file tests the host adapter the remote TUI entry builds (internal/
// hostremote) against a real host over HTTP (spec-host-standard-interface §7.2,
// §5.4, TC-TUI-002/010/015): `pigo attach --tui` hands the TUI exactly this
// adapter, and what matters here is the observer contract both the TUI's gate
// and its shutdown rely on — an observer token attaches read-only, sees the
// history its token may read, cannot submit, and quits by detaching instead of
// closing a session its owner is still using; the owner's Close sends
// session.close and persists the session (TC-TUI-010).
//
// The host is a real one (real agenthost + loopback model) because the history
// an observer reads comes from the host's own committed view: a scripted host
// never emits the ViewChanged frame the history shadow is built from.
//
// The interactive screen needs a terminal, so the TUI's own rendering is covered
// by internal/cli/tui; what a terminal cannot show is asserted here, headless.
package hostcmd

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostpath"
	"github.com/roberChen/pigo/internal/hostremote"
	"github.com/roberChen/pigo/internal/hostserver"
)

const observerTurnPrompt = "a committed prompt"
const observerTurnReply = "an answer the observer should see"

// startRemoteTUISession serves a real host with an owner token and an observer
// token granted history, runs one committed turn as the owner and returns the
// state directory, the session id and a connected observer client. It is the
// state `pigo attach --tui` attaches to.
func startRemoteTUISession(t *testing.T) (dir, sessionID string, observer *hostclient.Client) {
	t.Helper()
	llm := newLoopLLM(t)
	llm.setReply(observerTurnReply)
	f := startRealHost(t, llm, func(cfg *hostserver.Config) {
		cfg.HTTPAddr = "127.0.0.1:0"
		cfg.HTTPObserverHistory = true
	})
	dir = f.Dir
	hostHTTPAddr(t, dir)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	owner, err := hostclient.Connect(hostclient.Options{
		Dir:       dir,
		Transport: hostclient.TransportHTTP,
		TokenFile: hostpath.HTTPTokenPath(dir),
		Client:    "attach-tui-owner",
	})
	if err != nil {
		t.Fatalf("connect as owner over HTTP: %v", err)
	}
	defer owner.Close()

	created, err := owner.CreateSession(ctx, hostclient.CreateOptions{})
	if err != nil {
		t.Fatalf("create session as owner: %v", err)
	}
	sessionID = created.Session.ID
	if _, err := owner.SubmitPrompt(ctx, sessionID, observerTurnPrompt); err != nil {
		t.Fatalf("owner prompt: %v", err)
	}
	// Wait for the turn to be committed: the reply is in the history the host
	// serves, which is what the observer is about to read.
	deadline := time.Now().Add(20 * time.Second)
	for {
		page, err := owner.HistoryPage(ctx, hostapi.WireSessionHistoryParams{SessionID: sessionID})
		if err == nil && len(page.Messages) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the owner's turn never reached the host history (last error: %v)", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	c, err := hostclient.Connect(hostclient.Options{
		Dir:       dir,
		Transport: hostclient.TransportHTTP,
		TokenFile: hostpath.ObserverTokenPath(dir),
		Client:    "attach-tui",
	})
	if err != nil {
		t.Fatalf("connect as observer over HTTP: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return dir, sessionID, c
}

// TestRemoteTUIObserverAttachesReadOnly is the observer path end to end: the
// adapter's ReadOnly is what makes the TUI say "read-only" instead of offering
// prompts the host would refuse, and the history it attaches with is what fills
// the transcript before the first frame.
func TestRemoteTUIObserverAttachesReadOnly(t *testing.T) {
	dir, sessionID, observer := startRemoteTUISession(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	h, err := hostremote.Open(ctx, hostremote.Options{Client: observer, SessionID: sessionID})
	if err != nil {
		t.Fatalf("hostremote.Open as observer: %v", err)
	}
	defer func() { _ = h.Close(context.Background()) }()

	if !h.ReadOnly() {
		t.Errorf("ReadOnly() = false over an observer token (role %q), want true", h.Role())
	}
	if h.Role() != hostapi.RoleObserver {
		t.Errorf("Role() = %q, want %q", h.Role(), hostapi.RoleObserver)
	}

	history := h.HistorySnapshot().History
	if !historyHasText(history, observerTurnPrompt) {
		t.Errorf("observer attach history = %v, want the committed prompt", history)
	}
	if !historyHasText(history, observerTurnReply) {
		t.Errorf("observer attach history = %v, want the committed reply", history)
	}

	// The host is still the authority: an observer's Submit is refused, which is
	// exactly why the TUI refuses it locally first.
	if _, err := h.Submit(ctx, agenthost.SubmitRequest{Raw: "should be refused", Display: "should be refused"}); err == nil {
		t.Error("observer Submit succeeded, want the host to refuse it")
	}

	// Quitting must not close a session the observer only watches: Close detaches,
	// so it reports success rather than the ERR_FORBIDDEN the wire gave.
	if err := h.Close(ctx); err != nil {
		t.Errorf("observer Close: %v, want a clean detach", err)
	}

	// The session survived the observer's exit: the owner can still list it.
	owner, err := hostclient.Connect(hostclient.Options{
		Dir:       dir,
		Transport: hostclient.TransportHTTP,
		TokenFile: hostpath.HTTPTokenPath(dir),
		Client:    "attach-tui-owner-after",
	})
	if err != nil {
		t.Fatalf("connect as owner: %v", err)
	}
	defer owner.Close()
	sessions, err := owner.ListSessions(ctx, 0)
	if err != nil {
		t.Fatalf("list sessions after observer exit: %v", err)
	}
	found := false
	for _, s := range sessions {
		if s.ID == sessionID {
			found = true
		}
	}
	if !found {
		t.Errorf("session %s is gone after the observer quit: an observer Close closed the session", sessionID)
	}
}

// TestRemoteTUIOwnerAttachesWritable is the other half of the role contract: the
// same adapter over an owner token is writable, keeps the session's history, and
// can drive a turn — that is what `pigo attach --tui` does for the operator who
// owns the session.
func TestRemoteTUIOwnerAttachesWritable(t *testing.T) {
	dir, sessionID, _ := startRemoteTUISession(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	owner, err := hostclient.Connect(hostclient.Options{
		Dir:       dir,
		Transport: hostclient.TransportHTTP,
		TokenFile: hostpath.HTTPTokenPath(dir),
		Client:    "attach-tui-owner-front",
	})
	if err != nil {
		t.Fatalf("connect as owner over HTTP: %v", err)
	}

	h, err := hostremote.Open(ctx, hostremote.Options{Client: owner, SessionID: sessionID})
	if err != nil {
		t.Fatalf("hostremote.Open as owner: %v", err)
	}
	defer func() { _ = h.Close(context.Background()) }()

	if h.ReadOnly() {
		t.Errorf("ReadOnly() = true over an owner token (role %q), want writable", h.Role())
	}
	if h.Role() != hostapi.RoleOwner {
		t.Errorf("Role() = %q, want %q", h.Role(), hostapi.RoleOwner)
	}
	if !historyHasText(h.HistorySnapshot().History, observerTurnPrompt) {
		t.Errorf("owner attach history = %v, want the committed prompt", h.HistorySnapshot().History)
	}
	res, err := h.Submit(ctx, agenthost.SubmitRequest{Raw: "owner prompt", Display: "owner prompt"})
	if err != nil {
		t.Fatalf("owner Submit: %v", err)
	}
	if res.State != agenthost.SubmitStarted {
		t.Errorf("owner Submit state = %v, want the run started", res.State)
	}
}

// historyHasText reports whether any message in the list carries want.
func historyHasText(list agentcore.MessageList, want string) bool {
	for _, m := range list {
		switch v := m.(type) {
		case agentcore.UserMessage:
			if strings.Contains(agentcore.ContentToText(v.Content), want) {
				return true
			}
		case *agentcore.UserMessage:
			if strings.Contains(agentcore.ContentToText(v.Content), want) {
				return true
			}
		case agentcore.AssistantMessage:
			if strings.Contains(agentcore.ContentToText(v.Content), want) {
				return true
			}
		case *agentcore.AssistantMessage:
			if strings.Contains(agentcore.ContentToText(v.Content), want) {
				return true
			}
		}
	}
	return false
}
