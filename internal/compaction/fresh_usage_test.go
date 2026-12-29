// This file tests C14's fresh-usage rules around compaction checkpoint epochs.
package compaction

import (
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

func usageMsg(ts int64, in, out int) agentcore.AssistantMessage {
	return agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		Content:    agentcore.ContentList{agentcore.NewTextContent("reply")},
		Usage:      &agentcore.Usage{InputTokens: in, OutputTokens: out},
		StopReason: agentcore.StopReasonEndTurn,
		Timestamp:  ts,
	}
}

func TestFreshAssistantUsageNoCompactionLegacyAllowed(t *testing.T) {
	msgs := []agentcore.Message{usageMsg(0, 100, 5)}
	u, idx := FreshAssistantUsage(msgs)
	if u == nil || u.InputTokens != 100 || idx != 0 {
		t.Fatalf("FreshAssistantUsage = (%+v, %d), want legacy usage at 0", u, idx)
	}
}

func TestFreshAssistantUsageLegacyCheckpointInvalidatesAll(t *testing.T) {
	msgs := []agentcore.Message{
		usageMsg(100, 500, 5),
		agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "old", Timestamp: 0},
		usageMsg(200, 900, 5),
	}
	if u, idx := FreshAssistantUsage(msgs); u != nil || idx != -1 {
		t.Fatalf("FreshAssistantUsage = (%+v, %d), want nil/-1 for cp.Timestamp<=0", u, idx)
	}
	est := EstimateContextTokens(msgs)
	want := estimateAllTokens(msgs)
	if est.Tokens != want || est.LastUsageIndex != -1 || est.UsageTokens != 0 {
		t.Fatalf("EstimateContextTokens = %+v, want full estimate %d without usage", est, want)
	}
}

func TestFreshAssistantUsageCheckpointTimestampGate(t *testing.T) {
	msgs := []agentcore.Message{
		usageMsg(100, 500, 5), // before checkpoint
		agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "cp", Timestamp: 200},
		usageMsg(200, 700, 5), // equal to checkpoint -> stale
		usageMsg(201, 300, 5), // newer -> fresh
	}
	u, idx := FreshAssistantUsage(msgs)
	if u == nil || u.InputTokens != 300 || idx != 3 {
		t.Fatalf("FreshAssistantUsage = (%+v, %d), want fresh at 3", u, idx)
	}
	est := EstimateContextTokens(msgs)
	if est.LastUsageIndex != 3 || est.UsageTokens != 305 {
		t.Fatalf("EstimateContextTokens = %+v, want usage at 3 (305)", est)
	}
}

func TestFreshAssistantUsageCheckpointNoFreshFallsBackToFullEstimate(t *testing.T) {
	msgs := []agentcore.Message{
		usageMsg(100, 5000, 5),
		agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "cp", Timestamp: 200},
		usageMsg(150, 9000, 5), // older than checkpoint
	}
	est := EstimateContextTokens(msgs)
	if est.LastUsageIndex != -1 || est.UsageTokens != 0 {
		t.Fatalf("stale usage was trusted: %+v", est)
	}
	if want := estimateAllTokens(msgs); est.Tokens != want {
		t.Fatalf("Tokens = %d, want full estimate %d", est.Tokens, want)
	}
}
