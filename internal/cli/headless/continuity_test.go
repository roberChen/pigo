package headless

// This file implements the headless persistence regression for the compaction
// continuity spec: after an auto-compaction whose carry-forward anchor keeps the
// message count unchanged, the compacted flag (not the shrinking cursor alone)
// must still select the checkpoint persistence path.

import (
	"context"
	"testing"

	"github.com/roberChen/pigo/internal/session"

	"github.com/roberChen/pigo/internal/agentcore"
)

func TestPersistCompactedFlagWithUnchangedLength(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	_, hs, err := openHeadlessSession("", "faux-model", "faux", "sys prompt")
	if err != nil {
		t.Fatalf("openHeadlessSession: %v", err)
	}
	seed := agentcore.MessageList{
		textUser("one"), textAssistant("two"), textUser("three"), textAssistant("four"),
	}
	if err := hs.persist(&agentcore.AgentContext{Messages: seed}); err != nil {
		t.Fatalf("seed persist: %v", err)
	}
	_, entries, err := hs.store.LoadEntries(hs.header.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if hs.persisted != 4 || len(entries) != 4 {
		t.Fatalf("seed state = (persisted %d, entries %d), want 4/4", hs.persisted, len(entries))
	}
	anchor := agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Origin:    agentcore.UserMessageOriginCompactionCarryForward,
		Content:   agentcore.ContentList{agentcore.NewTextContent("one")},
	}
	compacted := agentcore.MessageList{
		agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "summary", CoveredMessages: 2},
		anchor,
		entries[2].Message,
		entries[3].Message,
	}
	if len(compacted) != hs.persisted {
		t.Fatalf("fixture length = %d, persisted = %d: unchanged-length path not exercised", len(compacted), hs.persisted)
	}
	hs.compacted = true
	if err := hs.persist(&agentcore.AgentContext{Messages: compacted}); err != nil {
		t.Fatalf("persist after same-length compaction: %v", err)
	}
	if hs.compacted {
		t.Error("a successful compaction persist must clear compacted")
	}
	_, path, err := hs.store.LoadPath(hs.header.ID)
	if err != nil {
		t.Fatalf("LoadPath: %v", err)
	}
	found := false
	for _, e := range path {
		if _, ok := e.Message.(agentcore.CompactionMessage); ok {
			found = true
		}
	}
	if !found {
		t.Fatalf("same-length compacted context was not attached as a checkpoint: %d entries", len(path))
	}
	if hs.persisted != len(compacted) {
		t.Errorf("persisted = %d, want %d", hs.persisted, len(compacted))
	}
}

// TestHeadlessBeforeCompactionPersistsAndReturnsCursor verifies the loop's
// BeforeCompaction closure persists the live context (including the pending
// user turn) before summarizing and returns the persisted cursor, and that a
// persistence failure aborts with the error.
func TestHeadlessBeforeCompactionPersistsAndReturnsCursor(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	_, hs, err := openHeadlessSession("", "faux-model", "faux", "sys prompt")
	if err != nil {
		t.Fatalf("openHeadlessSession: %v", err)
	}
	ctx := &agentcore.AgentContext{Messages: agentcore.MessageList{
		textUser("one"), textAssistant("two"), textUser("PENDING_REQUEST"),
	}}
	hook := headlessBeforeCompaction(&hs, ctx)
	persisted, err := hook(context.Background(), ctx.Messages)
	if err != nil {
		t.Fatalf("BeforeCompaction: %v", err)
	}
	if persisted != 3 {
		t.Errorf("persisted = %d, want 3", persisted)
	}
	_, entries, err := hs.store.LoadEntries(hs.header.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3 (the pending user turn persisted before summarizing)", len(entries))
	}
	last, ok := entries[2].Message.(agentcore.UserMessage)
	if !ok || agentcore.ContentToText(last.Content) != "PENDING_REQUEST" {
		t.Errorf("last entry = %T %+v, want PENDING_REQUEST", entries[2].Message, entries[2].Message)
	}

	// A persistence failure must surface as an error from the hook. An invalid
	// header id makes the store reject the append; a new pending turn gives the
	// append something to write.
	hs.header.ID = ".."
	ctx.Messages = append(ctx.Messages, textUser("ANOTHER_PENDING"))
	if _, err := hook(context.Background(), ctx.Messages); err == nil {
		t.Fatal("BeforeCompaction returned nil error on a persistence failure")
	}
}

// TestHeadlessCompactionCommitOnlyOnSuccess verifies the loop's OnHistoryCommit
// callback marks the session compacted only for a successful compaction that
// folded something.
func TestHeadlessCompactionCommitOnlyOnSuccess(t *testing.T) {
	hs := &headlessSession{}
	commit := headlessCompactionCommit(hs)
	commit(agentcore.CompactionEvent{SummarizedCount: 4}, nil)
	if !hs.compacted {
		t.Fatal("successful compaction did not set compacted")
	}
	hs.compacted = false
	commit(agentcore.TurnEndEvent{}, nil)
	if hs.compacted {
		t.Error("turn end set the compacted flag")
	}
	for _, ev := range []agentcore.CompactionEvent{
		{SummarizedCount: 4, ErrorMessage: "boom"},
		{SummarizedCount: 4, Retrying: true},
		{KeptCount: 2},
	} {
		hs.compacted = false
		commit(ev, nil)
		if hs.compacted {
			t.Errorf("non-success compaction %+v set the compacted flag", ev)
		}
	}
}

// TestHeadlessResumeNormalizesMissingAnchor verifies resuming a legacy
// checkpoint without a tail user turn seeds a durable anchor into the headless
// context, and a second resume carries exactly one.
func TestHeadlessResumeNormalizesMissingAnchor(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	_, hs, err := openHeadlessSession("", "faux-model", "faux", "sys")
	if err != nil {
		t.Fatalf("openHeadlessSession: %v", err)
	}
	// The seeded session already has a user, so clear the tail by writing a legacy
	// checkpoint over an assistant-only prefix instead: simulate by directly
	// branching a legacy checkpoint over assistant-only entries.
	now := hs.header.CreatedAt
	legacy := session.SessionHeader{ID: "headless-legacy", CreatedAt: now, UpdatedAt: now, Model: "faux-model", Provider: "faux", SystemPrompt: "sys"}
	// Write the intended legacy session: assistant-only prefix + checkpoint + tail.
	if err := hs.store.Save(legacy, agentcore.MessageList{
		textAssistant("a"), textAssistant("b"),
		agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "summary", CoveredMessages: 2,
			UserInstructions: &agentcore.UserInstructionBlock{Verbatim: []string{"LEGACY_LAST_ASK"}}},
		textAssistant("tail"),
	}); err != nil {
		t.Fatalf("Save legacy: %v", err)
	}
	prior, hs2, err := openHeadlessSession(legacy.ID, "faux-model", "faux", "sys")
	if err != nil {
		t.Fatalf("openHeadlessSession(resume): %v", err)
	}
	if len(prior) != 3 {
		t.Fatalf("resumed prior = %d messages, want checkpoint + anchor + tail: %+v", len(prior), prior)
	}
	anchor, ok := prior[1].(agentcore.UserMessage)
	if !ok || !anchor.IsCompactionCarryForward() || agentcore.ContentToText(anchor.Content) != "LEGACY_LAST_ASK" {
		t.Fatalf("prior[1] = %#v, want carry-forward LEGACY_LAST_ASK", prior[1])
	}
	if hs2.persisted != len(prior) {
		t.Errorf("resumed persisted = %d, want %d", hs2.persisted, len(prior))
	}
	// Second resume: the anchor is in the persisted tail, so exactly one remains.
	prior2, _, err := openHeadlessSession(legacy.ID, "faux-model", "faux", "sys")
	if err != nil {
		t.Fatalf("second resume: %v", err)
	}
	anchors := 0
	for _, m := range prior2 {
		if u, ok := m.(agentcore.UserMessage); ok && u.IsCompactionCarryForward() {
			anchors++
		}
	}
	if anchors != 1 {
		t.Fatalf("second resume anchors = %d, want 1: %+v", anchors, prior2)
	}
}
