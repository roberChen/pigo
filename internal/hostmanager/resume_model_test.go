package hostmanager

import (
	"context"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/session"
)

func TestProdFactoryResumeAdoptsStoredModelOrFallsBack(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	t.Setenv("PIGO_SKILLS_DIR", t.TempDir())
	store, err := session.OpenDefaultStore()
	if err != nil {
		t.Fatalf("OpenDefaultStore: %v", err)
	}
	save := func(id, model, provider string) {
		now := time.Now().UTC()
		h := session.SessionHeader{ID: id, CreatedAt: now, UpdatedAt: now, Model: model, Provider: provider}
		if err := store.Save(h, agentcore.MessageList{agentcore.UserMessage{
			RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")},
		}}); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}
	f := NewProdFactory(ProdConfig{Model: "openrouter/free", Provider: "openrouter", NoTools: true, NoSkills: true})

	save("20260710-120000-000031", "glm-5.4", "zai")
	host, err := f.NewSession(context.Background(), SessionConfig{
		Cwd: t.TempDir(), Model: "glm-5.4", ProviderName: "zai", SessionID: "20260710-120000-000031", Resume: true,
	})
	if err != nil {
		t.Fatalf("NewSession resume valid: %v", err)
	}
	if got := host.Snapshot().Model; got.ID != "glm-5.4" || got.Provider != "zai" {
		t.Errorf("resumed model = %q/%q, want glm-5.4/zai", got.ID, got.Provider)
	}
	_ = host.Close(context.Background())

	save("20260710-120000-000032", "ghost-model", "ghost-provider")
	host, err = f.NewSession(context.Background(), SessionConfig{
		Cwd: t.TempDir(), Model: "ghost-model", ProviderName: "ghost-provider", SessionID: "20260710-120000-000032", Resume: true,
	})
	if err != nil {
		t.Fatalf("NewSession resume invalid: %v", err)
	}
	if got := host.Snapshot().Model; got.ID != "openrouter/free" || got.Provider != "openrouter" {
		t.Errorf("fallback model = %q/%q, want openrouter/free/openrouter", got.ID, got.Provider)
	}
	_ = host.Close(context.Background())
}
