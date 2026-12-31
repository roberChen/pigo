package main

import (
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/headless"
	"github.com/roberChen/pigo/internal/session"
)

func saveModelTestSession(t *testing.T, id, model, provider string) {
	t.Helper()
	store, err := headless.SessionStore()
	if err != nil {
		t.Fatalf("SessionStore: %v", err)
	}
	now := time.Now().UTC()
	h := session.SessionHeader{ID: id, CreatedAt: now, UpdatedAt: now, Model: model, Provider: provider}
	if err := store.Save(h, agentcore.MessageList{agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent("hi")},
	}}); err != nil {
		t.Fatalf("Save: %v", err)
	}
}

func TestRestoreResumeModel(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())

	// A valid recorded model wins over the launch default.
	saveModelTestSession(t, "20260710-120000-000001", "glm-5.4", "zai")
	opts := cliOptions{model: "openrouter/free", provider: "openrouter"}
	restoreResumeModel(&opts, "20260710-120000-000001")
	if opts.model != "glm-5.4" || opts.provider != "zai" {
		t.Errorf("restored = (%q, %q), want (glm-5.4, zai)", opts.model, opts.provider)
	}

	// An invalid recorded provider falls back to the launch default.
	saveModelTestSession(t, "20260710-120000-000002", "ghost-model", "ghost-provider")
	opts = cliOptions{model: "openrouter/free", provider: "openrouter"}
	restoreResumeModel(&opts, "20260710-120000-000002")
	if opts.model != "openrouter/free" || opts.provider != "openrouter" {
		t.Errorf("fallback = (%q, %q), want the launch default", opts.model, opts.provider)
	}

	// A missing session must not change the defaults (the resume path reports it).
	opts = cliOptions{model: "openrouter/free", provider: "openrouter"}
	restoreResumeModel(&opts, "missing-session")
	if opts.model != "openrouter/free" || opts.provider != "openrouter" {
		t.Errorf("missing session changed defaults to (%q, %q)", opts.model, opts.provider)
	}
}
