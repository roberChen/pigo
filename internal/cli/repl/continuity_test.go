package repl

// This file implements the REPL-level regression tests for the compaction
// continuity spec: a carry-forward anchor is skipped on transcript replay (the
// original request is already shown from the pre-compaction history) and the
// compacted flag routes PersistTurn through the checkpoint path even when a
// carry-forward anchor keeps the message count unchanged.

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/session"
)

func TestReplayTranscriptSkipsCarryForwardAnchor(t *testing.T) {
	original := agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent("ORIGINAL_REQUEST")},
	}
	anchor := agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Origin:    agentcore.UserMessageOriginCompactionCarryForward,
		Content:   agentcore.ContentList{agentcore.NewTextContent("ORIGINAL_REQUEST")},
	}
	var out bytes.Buffer
	replayTranscript(&out, agentcore.MessageList{
		original,
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("reply")}},
		agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "summary", CoveredMessages: 2},
		anchor,
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("after")}},
	})
	got := out.String()
	if n := strings.Count(got, "> ORIGINAL_REQUEST"); n != 1 {
		t.Fatalf("original request shown %d times, want 1 (anchor must be skipped):\n%s", n, got)
	}
	if strings.Contains(got, "· ORIGINAL_REQUEST") {
		t.Fatalf("carry-forward anchor rendered as a synthetic note:\n%s", got)
	}
}

func TestPersistTurnUsesCompactedPathWhenLengthUnchanged(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	now := time.Date(2026, 7, 12, 10, 0, 0, 0, time.UTC)
	header := session.SessionHeader{ID: "compact-same-len", CreatedAt: now, UpdatedAt: now}
	msgs := agentcore.MessageList{
		userText("one"), assistantText("two"), userText("three"), assistantText("four"),
	}
	if err := store.Save(header, msgs); err != nil {
		t.Fatalf("Save: %v", err)
	}
	_, entries, err := store.LoadEntries(header.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	anchor := agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Origin:    agentcore.UserMessageOriginCompactionCarryForward,
		Content:   agentcore.ContentList{agentcore.NewTextContent("one")},
	}
	deps := &replDeps{
		store:     store,
		header:    header,
		agentCtx:  &agentcore.AgentContext{Messages: agentcore.MessageList{compactionText("summary of one+two", 2), anchor, entries[2].Message, entries[3].Message}},
		persisted: len(entries),
		curLeaf:   entries[len(entries)-1].ID,
		compacted: true,
	}
	if len(deps.agentCtx.Messages) != deps.persisted {
		t.Fatalf("fixture length = %d, persisted = %d: the unchanged-length branch is not exercised", len(deps.agentCtx.Messages), deps.persisted)
	}
	var out bytes.Buffer
	if err := cli.PersistTurnErr(&out, deps); err != nil {
		t.Fatalf("PersistTurnErr: %v", err)
	}
	if out.Len() != 0 {
		t.Errorf("PersistTurnErr wrote to stdout: %q", out.String())
	}
	if deps.compacted {
		t.Error("a successful persist must clear the compacted flag")
	}
	_, path, err := store.LoadPath(header.ID)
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
		t.Fatalf("compacted context with unchanged length was persisted as a plain tail: %+v", entryTexts(path))
	}
}

// TestREPLBeforeCompactionPersistsPendingRequest verifies the REPL's
// BeforeCompaction closure writes the pending user turn before summarizing,
// returns the persisted cursor, and writes nothing to stdout.
func TestREPLBeforeCompactionPersistsPendingRequest(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	deps, store := newTestDeps(t, &replProvider{reply: "x"})
	now := time.Date(2026, 7, 12, 10, 0, 0, 0, time.UTC)
	header := session.SessionHeader{ID: "repl-before-compact", CreatedAt: now, UpdatedAt: now}
	deps.header = header
	deps.agentCtx.Messages = agentcore.MessageList{userText("one"), assistantText("two"), userText("PENDING_REQUEST")}

	var out bytes.Buffer
	hook := replBeforeCompaction(&out, &deps)
	persisted, err := hook(context.Background(), deps.agentCtx.Messages)
	if err != nil {
		t.Fatalf("BeforeCompaction: %v", err)
	}
	if out.Len() != 0 {
		t.Errorf("BeforeCompaction wrote to out: %q", out.String())
	}
	if persisted != 3 {
		t.Errorf("persisted = %d, want 3", persisted)
	}
	_, entries, err := store.LoadEntries(header.ID)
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

	// A persistence failure surfaces as an error (no stdout). An invalid session
	// id makes the store reject the append; a new pending turn gives it work.
	deps.header.ID = ".."
	deps.agentCtx.Messages = append(deps.agentCtx.Messages, userText("ANOTHER_PENDING"))
	if _, err := hook(context.Background(), deps.agentCtx.Messages); err == nil {
		t.Fatal("BeforeCompaction returned nil error on a persistence failure")
	}
	if out.Len() != 0 {
		t.Errorf("failed BeforeCompaction wrote to out: %q", out.String())
	}
}

// TestREPLCompactionCommitOnlyOnSuccess verifies the loop's OnHistoryCommit
// callback marks the REPL compacted only for a successful compaction.
func TestREPLCompactionCommitOnlyOnSuccess(t *testing.T) {
	deps := &replDeps{}
	commit := markREPLCompacted(deps)
	commit(agentcore.CompactionEvent{SummarizedCount: 4}, nil)
	if !deps.compacted {
		t.Fatal("successful compaction did not set compacted")
	}
	deps.compacted = false
	commit(agentcore.TurnEndEvent{}, nil)
	if deps.compacted {
		t.Error("turn end set the compacted flag")
	}
	for _, ev := range []agentcore.CompactionEvent{
		{SummarizedCount: 4, ErrorMessage: "boom"},
		{SummarizedCount: 4, Retrying: true},
		{KeptCount: 2},
	} {
		deps.compacted = false
		commit(ev, nil)
		if deps.compacted {
			t.Errorf("non-success compaction %+v set the compacted flag", ev)
		}
	}
}

// TestREPLResumeNormalizesMissingAnchor verifies /resume of a legacy checkpoint
// whose tail has no user turn installs exactly one carry-forward anchor into the
// live context and advances the branch cursor, and that a second /resume does
// not duplicate it.
func TestREPLResumeNormalizesMissingAnchor(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	deps, store := newTestDeps(t, &replProvider{reply: "hi"})
	now := time.Date(2026, 7, 12, 10, 0, 0, 0, time.UTC)
	header := session.SessionHeader{ID: "repl-resume-anchor", CreatedAt: now, UpdatedAt: now}
	msgs := agentcore.MessageList{
		userText("ORIGINAL_ASK"),
		assistantText("work"),
		compactionText("summary", 2),
		assistantText("tail reply"),
	}
	if err := store.Save(header, msgs); err != nil {
		t.Fatalf("Save: %v", err)
	}
	r := strings.NewReader("")
	editor := newREPLLineEditor(r, bufio.NewReader(r), io.Discard, deps.slash, nil)
	var out bytes.Buffer
	runResume(&out, &deps, editor, "/resume "+header.ID)
	if len(deps.agentCtx.Messages) != 3 {
		t.Fatalf("resumed context = %d messages, want checkpoint + anchor + tail: %+v", len(deps.agentCtx.Messages), deps.agentCtx.Messages)
	}
	anchor, ok := deps.agentCtx.Messages[1].(agentcore.UserMessage)
	if !ok || !anchor.IsCompactionCarryForward() || agentcore.ContentToText(anchor.Content) != "ORIGINAL_ASK" {
		t.Fatalf("resumed context[1] = %#v, want carry-forward ORIGINAL_ASK", deps.agentCtx.Messages[1])
	}
	// The persisted active path now carries the anchor, so a second /resume is a
	// no-op with exactly one anchor.
	runResume(&out, &deps, editor, "/resume "+header.ID)
	n := 0
	for _, m := range deps.agentCtx.Messages {
		if u, ok := m.(agentcore.UserMessage); ok && u.IsCompactionCarryForward() {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("second resume anchors = %d, want 1: %+v", n, deps.agentCtx.Messages)
	}
}
