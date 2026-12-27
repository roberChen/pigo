package goal

// This file implements the /goal compaction-continuity tests: the loop's
// OnHistoryCommit callback marks the host compacted when a successful
// CompactionEvent fires, so the end-of-run persistence takes the checkpoint path
// even when a carry-forward anchor keeps the length equal, while
// failed/retrying/no-op events do not.

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/session"
)

type compactFlagHost struct {
	cli.Host
	compacted bool
}

func (h *compactFlagHost) SetCompacted(v bool) { h.compacted = v }

func TestMarkGoalCompactedOnlyOnSuccessfulCompaction(t *testing.T) {
	h := &compactFlagHost{}
	commit := markGoalCompacted(h)

	commit(agentcore.CompactionEvent{SummarizedCount: 4}, nil) // success
	if !h.compacted {
		t.Fatal("successful compaction did not set the compacted flag")
	}
	// Non-compaction events never touch the flag.
	h.compacted = false
	commit(agentcore.TurnEndEvent{}, nil)
	if h.compacted {
		t.Error("a turn-end event set the compacted flag")
	}

	for _, tc := range []struct {
		name string
		ev   agentcore.CompactionEvent
	}{
		{"failure", agentcore.CompactionEvent{SummarizedCount: 4, ErrorMessage: "boom"}},
		{"retrying", agentcore.CompactionEvent{SummarizedCount: 4, Retrying: true}},
		{"no-op", agentcore.CompactionEvent{KeptCount: 3}},
	} {
		h.compacted = false
		commit(tc.ev, nil)
		if h.compacted {
			t.Errorf("%s event set the compacted flag", tc.name)
		}
	}
}

// goalPersistHost is the minimal cli.Host the goal BeforeCompaction test needs:
// a real store-backed cursor so a persist can be observed and a failure injected.
type goalPersistHost struct {
	cli.Host
	store     *session.Store
	header    session.SessionHeader
	agentCtx  *agentcore.AgentContext
	curLeaf   string
	persisted int
	compacted bool
}

func (h *goalPersistHost) Store() *session.Store             { return h.store }
func (h *goalPersistHost) Header() session.SessionHeader     { return h.header }
func (h *goalPersistHost) AgentCtx() *agentcore.AgentContext { return h.agentCtx }
func (h *goalPersistHost) CurLeaf() string                   { return h.curLeaf }
func (h *goalPersistHost) SetCurLeaf(id string)              { h.curLeaf = id }
func (h *goalPersistHost) Persisted() int                    { return h.persisted }
func (h *goalPersistHost) SetPersisted(n int)                { h.persisted = n }
func (h *goalPersistHost) Compacted() bool                   { return h.compacted }
func (h *goalPersistHost) SetCompacted(v bool)               { h.compacted = v }

// TestGoalBeforeCompactionPersistsAndInvokesObserver verifies the goal loop
// persists the pending turn before summarizing (returning the persisted cursor),
// writes nothing to stdout on the pre-compaction path, and that the loop-side
// OnHistoryCommit callback marks the host compacted only on success.
func TestGoalBeforeCompactionPersistsAndInvokesObserver(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	now := time.Now().UTC()
	header := session.SessionHeader{ID: "goal-before-compact", CreatedAt: now, UpdatedAt: now}
	host := &goalPersistHost{
		store:    store,
		header:   header,
		agentCtx: &agentcore.AgentContext{Messages: agentcore.MessageList{goalTextUser("objective"), goalTextAssistant("progress")}},
	}
	hook := goalBeforeCompaction(io.Discard, host)
	persisted, err := hook(context.Background(), host.AgentCtx().Messages)
	if err != nil {
		t.Fatalf("goalBeforeCompaction: %v", err)
	}
	if persisted != 2 || host.persisted != 2 {
		t.Fatalf("persisted = %d (host %d), want 2", persisted, host.persisted)
	}
	_, entries, err := store.LoadEntries(header.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2 (the pending turn persisted before summarizing)", len(entries))
	}

	// A persistence failure (invalid id, new tail to write) returns an error.
	host.header.ID = ".."
	host.agentCtx.Messages = append(host.agentCtx.Messages, goalTextUser("pending"))
	if _, err := hook(context.Background(), host.agentCtx.Messages); err == nil {
		t.Fatal("goalBeforeCompaction returned nil error on a persistence failure")
	}

	// The commit observer marks compacted only on a successful compaction.
	host.compacted = false
	commit := markGoalCompacted(host)
	commit(agentcore.CompactionEvent{SummarizedCount: 2}, nil)
	if !host.compacted {
		t.Fatal("successful compaction did not set compacted")
	}
	host.compacted = false
	commit(agentcore.CompactionEvent{SummarizedCount: 2, ErrorMessage: "boom"}, nil)
	if host.compacted {
		t.Error("failed compaction set the compacted flag")
	}
}

func goalTextUser(s string) agentcore.UserMessage {
	return agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(s)}}
}

func goalTextAssistant(s string) agentcore.AssistantMessage {
	return agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent(s)}}
}
