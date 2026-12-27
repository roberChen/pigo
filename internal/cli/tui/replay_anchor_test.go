package tui

// This file implements the TUI replay regression for the compaction continuity
// spec: a carry-forward anchor copies a request that is already in the replayed
// history, so seedTranscript must skip it instead of rendering a duplicate dim
// note.

import (
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

func TestSeedTranscriptSkipsCarryForwardAnchor(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(80, 40)
	seedTranscript(&tr, []agentcore.Message{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("ORIGINAL_USER_TURN")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("answer")}},
		agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "summary", CoveredMessages: 2},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Origin: agentcore.UserMessageOriginCompactionCarryForward,
			Content: agentcore.ContentList{agentcore.NewTextContent("ORIGINAL_USER_TURN")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("after compaction")}},
	})
	out := stripANSI(tr.vp.GetContent())
	if n := strings.Count(out, "ORIGINAL_USER_TURN"); n != 1 {
		t.Fatalf("ORIGINAL_USER_TURN appears %d times, want 1 (anchor skipped):\n%s", n, out)
	}
	// The synthetic block must not exist as a system note carrying the anchor.
	for _, b := range tr.blocks {
		if b.role == roleSystem && strings.Contains(b.text, "ORIGINAL_USER_TURN") {
			t.Fatalf("carry-forward anchor rendered as a system note: %q", b.text)
		}
	}
	// The compaction card still explains the gap.
	if !strings.Contains(out, "compacted") {
		t.Errorf("compaction card missing from replayed transcript:\n%s", out)
	}
}
