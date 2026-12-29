package agenthost

import (
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// TestC14UsageForMessagesIgnoresStaleProviderUsage guards agenthost's context
// readout: a usage block before a checkpoint must not be reported as Measured.
func TestC14UsageForMessagesIgnoresStaleProviderUsage(t *testing.T) {
	stale := &agentcore.Usage{InputTokens: 90_000, OutputTokens: 1_000}
	msgs := agentcore.MessageList{
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Usage: stale, Timestamp: 100},
		agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "cp", Timestamp: 200},
		userMsg("next"),
	}
	got := usageForMessages(msgs)
	if got.Measured {
		t.Fatalf("Measured = true for stale post-checkpoint usage: %+v", got)
	}
	if got.Used >= 90_000 {
		t.Fatalf("Used = %d, want full-message estimate without stale usage", got.Used)
	}
}
