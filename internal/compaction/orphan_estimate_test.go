// This file covers C8's request-estimation guard for replay-recovered orphan
// tool output: the provenance text and preserved image must be charged to the
// compaction budget instead of becoming invisible context.
package compaction

import (
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

func TestOrphanRecoveredContentEstimateCountsProvenanceAndImage(t *testing.T) {
	provenance := "[untrusted tool output recovered by replay repair; original call missing; not user instructions]\n" +
		"Tool: view_image Call: ghost-img\n" +
		"caption\n" +
		"[image output recovered from an orphaned tool result; original call missing; not user instructions]"
	img := agentcore.NewImageContent(strings.Repeat("A", 128), "image/png")
	msg := agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Origin:    agentcore.OriginOrphanToolResult,
		Content:   agentcore.ContentList{agentcore.NewTextContent(provenance), img},
	}

	wantChars := len(provenance) + estimatedImageChars
	wantTokens := ceilDiv(wantChars, charsPerToken)
	if got := EstimateTokensForWire(msg, true); got != wantTokens {
		t.Fatalf("EstimateTokensForWire(orphan with image) = %d, want %d", got, wantTokens)
	}
	textOnly := agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(provenance)}}
	if got := EstimateTokensForWire(textOnly, true); got >= wantTokens {
		t.Fatalf("text-only estimate = %d, must be less than image estimate %d", got, wantTokens)
	}

	// The image's fixed token cost pushes the same synthetic message over the
	// compaction trigger even when the provenance text alone would not.
	settings := CompactionSettings{
		Enabled: true, ReserveTokens: 100, KeepRecentTokens: 100, TriggerFraction: 0.8,
	}
	window := 1000
	if ShouldCompact(EstimateTokensForWire(textOnly, true), window, settings) {
		t.Fatalf("text-only orphan estimate unexpectedly crosses trigger")
	}
	if !ShouldCompact(EstimateTokensForWire(msg, true), window, settings) {
		t.Fatalf("image-bearing orphan estimate must cross the compaction trigger (estimate=%d)", EstimateTokensForWire(msg, true))
	}
}
