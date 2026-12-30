package compaction

import (
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

func TestCloneProgressContentDeepCopiesThinkingMetadata(t *testing.T) {
	in := agentcore.ContentList{agentcore.ThinkingContent{
		Type: agentcore.ContentTypeThinking, Thinking: "reason",
		Parts:             []agentcore.ReasoningPart{{Type: "summary_text", Text: "part"}},
		SourceReplayScope: &agentcore.ReplayScope{Protocol: "responses", Provider: "p", Model: "m"},
	}}
	out := cloneProgressContent(in)
	got := out[0].(agentcore.ThinkingContent)
	orig := in[0].(agentcore.ThinkingContent)
	if got.SourceReplayScope == nil || got.SourceReplayScope == orig.SourceReplayScope || len(got.Parts) != 1 || &got.Parts[0] == &orig.Parts[0] {
		t.Fatal("cloneProgressContent shared mutable thinking metadata")
	}
	got.Parts[0].Text = "changed"
	got.SourceReplayScope.Model = "changed"
	if orig.Parts[0].Text != "part" || orig.SourceReplayScope.Model != "m" {
		t.Fatal("mutation leaked into original")
	}
}
