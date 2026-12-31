package agenthost

import (
	"context"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/session"
)

func TestAdoptResumedModel(t *testing.T) {
	cur := &turnConfig{Model: "openrouter/free", ProviderName: "openrouter"}
	if changed, restored := adoptResumedModel(session.SessionHeader{Model: "glm-5.4", Provider: "zai"}, cur); !changed || !restored {
		t.Fatalf("valid resumed model: changed=%v restored=%v, want true/true", changed, restored)
	}
	if cur.Model != "glm-5.4" || cur.ProviderName != "zai" || cur.Provider == nil {
		t.Errorf("adopted turnConfig = (%q, %q, %v)", cur.Model, cur.ProviderName, cur.Provider)
	}

	cur = &turnConfig{Model: "openrouter/free", ProviderName: "openrouter"}
	if changed, restored := adoptResumedModel(session.SessionHeader{Model: "ghost", Provider: "ghost-provider"}, cur); changed || restored {
		t.Errorf("invalid resumed model: changed=%v restored=%v, want false/false", changed, restored)
	}
	if cur.Model != "openrouter/free" || cur.ProviderName != "openrouter" {
		t.Errorf("fallback = (%q, %q), want default", cur.Model, cur.ProviderName)
	}
}

func TestHostStartupResumeAdoptsStoredModel(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store := newFakeStore()
	hdr := storeHeader("resume-model-startup")
	hdr.Model = "glm-5.4"
	hdr.Provider = "zai"
	if _, err := store.AppendBranch(hdr, "", []agentcore.Message{userMsg("older")}); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "answer"},
		SessionStore: store,
		ResumeID:     "resume-model-startup",
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	tc := h.(*agentHost).desired.Load()
	if tc.Model != "glm-5.4" || tc.ProviderName != "zai" {
		t.Errorf("desired after resume = (%q, %q), want stored model", tc.Model, tc.ProviderName)
	}
}

func TestHostResumeSwitchAdoptsStoredModelOrFallback(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store := newFakeStore()
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "answer"},
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	ctx := context.Background()

	good := storeHeader("resume-good")
	good.Model = "glm-5.4"
	good.Provider = "zai"
	if _, err := store.AppendBranch(good, "", []agentcore.Message{userMsg("good")}); err != nil {
		t.Fatalf("seed good: %v", err)
	}
	if _, err := h.Resume(ctx, "resume-good"); err != nil {
		t.Fatalf("Resume good: %v", err)
	}
	tc := h.(*agentHost).desired.Load()
	if tc.Model != "glm-5.4" || tc.ProviderName != "zai" {
		t.Errorf("after resume good = (%q, %q), want stored model", tc.Model, tc.ProviderName)
	}

	bad := storeHeader("resume-bad")
	bad.Model = "ghost"
	bad.Provider = "ghost-provider"
	if _, err := store.AppendBranch(bad, "", []agentcore.Message{userMsg("bad")}); err != nil {
		t.Fatalf("seed bad: %v", err)
	}
	if _, err := h.Resume(ctx, "resume-bad"); err != nil {
		t.Fatalf("Resume bad: %v", err)
	}
	tc = h.(*agentHost).desired.Load()
	if tc.Model != "glm-5.4" || tc.ProviderName != "zai" {
		// The current default at this point is the previously adopted zai model;
		// an invalid resumed session keeps it rather than adopting ghost.
		t.Errorf("after resume bad = (%q, %q), want previous default", tc.Model, tc.ProviderName)
	}
}
