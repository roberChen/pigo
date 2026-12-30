package agentcore

import "testing"

func TestCloneContentListDeepCopiesThinkingMetadata(t *testing.T) {
	in := ContentList{ThinkingContent{
		Type: ContentTypeThinking, Thinking: "reason",
		Complete: true, TerminalVerified: true, SourceProvider: "p",
		Parts:             []ReasoningPart{{Type: "summary_text", Text: "part"}},
		SourceReplayScope: &ReplayScope{Protocol: "responses", Provider: "p", Model: "m", StoreMode: "store_true"},
	}}
	out := CloneContentList(in)
	if len(out) != 1 {
		t.Fatalf("clone len = %d", len(out))
	}
	got := out[0].(ThinkingContent)
	orig := in[0].(ThinkingContent)
	if got.SourceReplayScope == nil || got.SourceReplayScope == orig.SourceReplayScope {
		t.Fatal("clone shared SourceReplayScope pointer")
	}
	if len(got.Parts) != 1 || &got.Parts[0] == &orig.Parts[0] {
		t.Fatal("clone shared Parts slice")
	}
	got.Parts[0].Text = "changed"
	got.SourceReplayScope.Model = "changed"
	if orig.Parts[0].Text != "part" || orig.SourceReplayScope.Model != "m" {
		t.Fatalf("clone mutation leaked: %+v %+v", orig.Parts, orig.SourceReplayScope)
	}
}
