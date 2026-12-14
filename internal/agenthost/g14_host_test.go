package agenthost

import (
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/session"
)

// TestG14_ReplayStart covers the host half of G14 (spec-tui-host-split §9): a
// resumed session replays the WHOLE conversation, while the agent context starts
// where the last compaction checkpoint left off, and the persistence cursor stays
// on the original active tip so the next write appends rather than rewrites.
func TestG14_ReplayStart(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	now := time.Now().UTC()
	header := session.SessionHeader{
		ID:           session.NewID(now),
		CreatedAt:    now,
		UpdatedAt:    now,
		Model:        "test-model",
		Provider:     "test-provider",
		SystemPrompt: "sys",
		Cwd:          "/tmp/project",
	}
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("first")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("second")}},
		agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "the summary", CoveredMessages: 2},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("third")}},
	}
	leaf, err := store.AppendBranch(header, "", msgs)
	if err != nil {
		t.Fatalf("AppendBranch: %v", err)
	}

	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		ResumeID:     header.ID,
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New(resume): %v", err)
	}
	hh := h.(*agentHost)

	view, err := h.SessionView()
	if err != nil {
		t.Fatalf("SessionView: %v", err)
	}
	if len(view.History) != len(msgs) {
		t.Fatalf("SessionView.History has %d messages, want the full %d-message conversation", len(view.History), len(msgs))
	}
	// The agent's context starts at the checkpoint: the model does not re-read
	// the summarized prefix.
	ctxMsgs := hh.binding.agentCtx.Messages
	want := session.MessagesSinceLastCompaction(msgs)
	if len(ctxMsgs) != len(want) {
		t.Fatalf("agentCtx.Messages has %d messages, want %d (checkpoint onward)", len(ctxMsgs), len(want))
	}
	if _, ok := ctxMsgs[0].(agentcore.CompactionMessage); !ok {
		t.Fatalf("agentCtx.Messages[0] is %T, want the compaction checkpoint", ctxMsgs[0])
	}
	// The cursor sits on the original active tip: the next persist appends under
	// it instead of starting a new branch.
	if got := hh.binding.curLeaf; got != leaf {
		t.Fatalf("curLeaf = %q, want the resumed active tip %q", got, leaf)
	}
	if got := hh.binding.persisted; got != len(ctxMsgs) {
		t.Fatalf("persisted = %d, want %d (the context length)", got, len(ctxMsgs))
	}
	// The replayed history is the front-end's own copy.
	if len(view.History) > 0 {
		view.History[0] = agentcore.UserMessage{RoleField: agentcore.RoleUser}
		again, err := h.SessionView()
		if err != nil {
			t.Fatalf("SessionView again: %v", err)
		}
		if got := agentcore.ContentToText(again.History[0].(agentcore.UserMessage).Content); got != "first" {
			t.Fatalf("SessionView.History aliases the host's history: first message is now %q", got)
		}
	}
}
