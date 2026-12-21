package hostremote

// Tests for the two front-end-facing surfaces this adapter grew for the remote
// TUI (spec-host-standard-interface §7.2, §5.4): the role the host granted
// (Role/ReadOnly, which gates the TUI's observer mode) and the authoritative
// rebuild snapshot channel (Rebuilds) a full rebuild delivers on.

import (
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

func TestReadOnlyFollowsTheGrantedRole(t *testing.T) {
	h := &Host{}
	if h.Role() != "" || h.ReadOnly() {
		t.Fatalf("fresh host: Role=%q ReadOnly=%v, want an unset role and writable", h.Role(), h.ReadOnly())
	}
	h.role = hostapi.RoleOwner
	if h.Role() != hostapi.RoleOwner || h.ReadOnly() {
		t.Errorf("owner: Role=%q ReadOnly=%v, want owner and writable", h.Role(), h.ReadOnly())
	}
	h.role = hostapi.RoleObserver
	if h.Role() != hostapi.RoleObserver || !h.ReadOnly() {
		t.Errorf("observer: Role=%q ReadOnly=%v, want observer and read-only", h.Role(), h.ReadOnly())
	}
}

// TestDeliverRebuildKeepsTheNewest: the channel holds one entry and a newer
// rebuild supersedes an undelivered one, so a front-end that stalled gets the
// authoritative snapshot rather than a stale one.
func TestDeliverRebuildKeepsTheNewest(t *testing.T) {
	h := &Host{rebuilds: make(chan agenthost.RebuildSnapshot, rebuildChanCap), stop: make(chan struct{})}
	first := agenthost.RebuildSnapshot{
		Generation: 1,
		History:    agentcore.MessageList{&agentcore.UserMessage{Content: agentcore.ContentList{agentcore.NewTextContent("first")}}},
	}
	second := agenthost.RebuildSnapshot{
		Generation: 2,
		History:    agentcore.MessageList{&agentcore.UserMessage{Content: agentcore.ContentList{agentcore.NewTextContent("second")}}},
	}

	h.deliverRebuild(first)
	h.deliverRebuild(second)

	got := <-h.Rebuilds()
	if got.Generation != 2 {
		t.Fatalf("delivered snapshot generation = %d, want the newest (2)", got.Generation)
	}
	if len(got.History) != 1 {
		t.Fatalf("delivered history = %d messages, want the single newest rebuild", len(got.History))
	}
	msg, ok := got.History[0].(*agentcore.UserMessage)
	if !ok {
		t.Fatalf("delivered history holds %T, want a user message", got.History[0])
	}
	if text := agentcore.ContentToText(msg.Content); text != "second" {
		t.Errorf("delivered history = %q, want the newest rebuild", text)
	}
}

// TestRebuildsDoesNotBlockWhenFull: a front-end that never reads must not wedge
// the rebuild goroutine — the oldest entry is dropped instead.
func TestRebuildsDoesNotBlockWhenFull(t *testing.T) {
	h := &Host{rebuilds: make(chan agenthost.RebuildSnapshot, 1), stop: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.deliverRebuild(agenthost.RebuildSnapshot{Generation: 1})
		h.deliverRebuild(agenthost.RebuildSnapshot{Generation: 2})
		h.deliverRebuild(agenthost.RebuildSnapshot{Generation: 3})
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("deliverRebuild blocked on a full channel")
	}
}
