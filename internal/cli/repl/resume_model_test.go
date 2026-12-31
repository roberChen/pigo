package repl

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/session"
)

func TestAdoptResumedLiveModel(t *testing.T) {
	valid := session.SessionHeader{Model: "glm-5.4", Provider: "zai"}
	live := &cli.LiveConfig{Model: "openrouter/free", ProviderName: "openrouter"}
	if changed, restored := adoptResumedLiveModel(live, valid); !changed || !restored {
		t.Fatalf("valid resumed model: changed=%v restored=%v, want true/true", changed, restored)
	}
	if live.Model != "glm-5.4" || live.ProviderName != "zai" || live.Provider == nil {
		t.Errorf("live after adopt = (%q, %q, %v)", live.Model, live.ProviderName, live.Provider)
	}

	invalid := session.SessionHeader{Model: "ghost-model", Provider: "ghost-provider"}
	live = &cli.LiveConfig{Model: "openrouter/free", ProviderName: "openrouter"}
	if changed, restored := adoptResumedLiveModel(live, invalid); changed || restored {
		t.Errorf("invalid resumed model: changed=%v restored=%v, want false/false", changed, restored)
	}
	if live.Model != "openrouter/free" || live.ProviderName != "openrouter" {
		t.Errorf("fallback live = (%q, %q), want default", live.Model, live.ProviderName)
	}
}

func TestREPLResumeRestoresModel(t *testing.T) {
	p := &replProvider{reply: "hi"}
	deps, store := newTestDeps(t, p)
	id := "20260710-120000-000021"
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	hdr := session.SessionHeader{ID: id, CreatedAt: now, UpdatedAt: now, Model: "glm-5.4", Provider: "zai"}
	if err := store.Save(hdr, agentcore.MessageList{agentcore.UserMessage{
		RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")},
	}}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	var out bytes.Buffer
	if err := runREPL(strings.NewReader("/resume "+id+"\n/session\n/exit\n"), &out, deps); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if deps.live.Model != "glm-5.4" || deps.live.ProviderName != "zai" {
		t.Errorf("live after /resume = (%q, %q), want (glm-5.4, zai)", deps.live.Model, deps.live.ProviderName)
	}
	if got := out.String(); !strings.Contains(got, "model:        glm-5.4 (provider: zai)") {
		t.Errorf("/session does not report the restored model:\n%s", got)
	}
}
