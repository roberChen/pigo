package headless

import (
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/session"
)

func TestOpenHeadlessSessionRestoresModel(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store, err := SessionStore()
	if err != nil {
		t.Fatalf("SessionStore: %v", err)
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

	save("20260710-120000-000011", "glm-5.4", "zai")
	_, hs, err := openHeadlessSession("20260710-120000-000011", "openrouter/free", "openrouter", "sys")
	if err != nil {
		t.Fatalf("openHeadlessSession: %v", err)
	}
	if hs.model != "glm-5.4" || hs.provider != "zai" {
		t.Errorf("resumed model = (%q, %q), want (glm-5.4, zai)", hs.model, hs.provider)
	}

	save("20260710-120000-000013", "glm-5.4", "zai")
	_, hs, err = openHeadlessSessionAt("20260710-120000-000013", "openrouter/free", "openrouter", "sys", "", "anthropic")
	if err != nil {
		t.Fatalf("openHeadlessSessionAt (protocol conflict): %v", err)
	}
	if hs.model != "openrouter/free" || hs.provider != "openrouter" {
		t.Errorf("protocol-conflict fallback = (%q, %q), want default", hs.model, hs.provider)
	}

	save("20260710-120000-000012", "ghost-model", "ghost-provider")
	_, hs, err = openHeadlessSession("20260710-120000-000012", "openrouter/free", "openrouter", "sys")
	if err != nil {
		t.Fatalf("openHeadlessSession (invalid): %v", err)
	}
	if hs.model != "openrouter/free" || hs.provider != "openrouter" {
		t.Errorf("fallback model = (%q, %q), want the default", hs.model, hs.provider)
	}
}
