package run

import (
	"testing"

	"github.com/roberChen/pigo/internal/session"
)

func TestResolveResumedModelRestoresValidPair(t *testing.T) {
	cases := []struct {
		name         string
		model        string
		provider     string
		wantModel    string
		wantProvider string
		wantRestored bool
	}{
		{"valid built-in pair", "glm-5.4", "zai", "glm-5.4", "zai", true},
		{"valid declared id", "deepseek-v4-pro", "deepseek", "deepseek-v4-pro", "deepseek", true},
		{"bare provider shorthand canonicalizes", "zai", "", "glm-5.4", "zai", true},
		{"explicit provider keeps literal model", "deepseek", "openrouter", "deepseek", "openrouter", true},
		{"uppercase provider name falls through to canonicalized heuristic", "zai", "ZAI", "glm-5.4", "zai", true},
		{"provider inferred from model", "glm-5.4", "", "glm-5.4", "zai", true},
		{"heuristic-only ollama selector", "ollama/llama3", "ollama", "ollama/llama3", "", true},
		{"unknown provider falls back", "mystery-model", "ghost-provider", "default-model", "default-provider", false},
		{"empty model falls back", "", "zai", "default-model", "default-provider", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, p, restored := ResolveResumedModel(session.SessionHeader{Model: tc.model, Provider: tc.provider},
				"default-model", "default-provider", "", "")
			if m != tc.wantModel || p != tc.wantProvider || restored != tc.wantRestored {
				t.Errorf("ResolveResumedModel = (%q, %q, %v), want (%q, %q, %v)",
					m, p, restored, tc.wantModel, tc.wantProvider, tc.wantRestored)
			}
		})
	}
}

func TestResolveResumedModelProtocolOnlySelectorAndReloaderOverride(t *testing.T) {
	// A protocol-pinned resolution has no explicit name that round-trips, so the
	// returned selector is empty and callers take the same protocol branch.
	m, p, restored := ResolveResumedModelPair("foo-model", "", "default", "default-provider", "http://gateway.invalid", "openai/resp_api")
	if !restored || m != "foo-model" || p != "" {
		t.Fatalf("protocol-only pair = (%q, %q, %v), want (foo-model, \"\", true)", m, p, restored)
	}

	// A reload keeps the resumed model while it resolves, and falls back to the
	// reloaded default when it no longer does.
	env := newTestEnv(t, "sys")
	settings := baseSettings()
	r := NewReloader(func() (ReloadSettings, error) { return settings, nil }, nil)
	r.Seed(env)
	r.SetResumedModel("glm-5.4", "zai")
	res, err := r.Reload()
	if err != nil {
		t.Fatalf("Reload with resumed model: %v", err)
	}
	if res.Settings.Model != "glm-5.4" || res.Env.ProviderName != "zai" {
		t.Errorf("reload kept (%q/%q), want resumed glm-5.4/zai", res.Settings.Model, res.Env.ProviderName)
	}
	r.SetResumedModel("ghost-model", "ghost-provider")
	res, err = r.Reload()
	if err != nil {
		t.Fatalf("Reload with invalid resumed model: %v", err)
	}
	if res.Settings.Model != "openrouter/free" || res.Env.ProviderName != "openrouter" {
		t.Errorf("invalid resumed model did not fall back: (%q/%q)", res.Settings.Model, res.Env.ProviderName)
	}
}

func TestResolveResumedModelFallsBackOnUnresolvableProtocol(t *testing.T) {
	// A provider whose wire protocol conflicts with the launch --protocol is not
	// usable as recorded; the default pair wins.
	m, p, restored := ResolveResumedModel(
		session.SessionHeader{Model: "glm-5.4", Provider: "zai"},
		"default-model", "default-provider", "", "anthropic")
	if restored || m != "default-model" || p != "default-provider" {
		t.Errorf("conflicting protocol resolved to (%q, %q, %v), want fallback", m, p, restored)
	}
}
