package run

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
)

// TestRenderModelCatalogListsPresets verifies the default listing contains
// exact provider/model pairs, the resolved context window and its source, and
// keeps provider sections deterministic.
func TestRenderModelCatalogListsPresets(t *testing.T) {
	text, err := renderModelCatalog("")
	if err != nil {
		t.Fatalf("renderModelCatalog: %v", err)
	}
	for _, want := range []string{
		"provider: openrouter",
		"model: deepseek/deepseek-chat",
		"provider: deepseek",
		"model: deepseek-v4-pro",
		"window=200000",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("listing missing %q:\n%s", want, text)
		}
	}
	// Providers are sorted; models stay in catalog order.
	p := strings.Index(text, "provider: anthropic")
	q := strings.Index(text, "provider: deepseek")
	if p < 0 || q < 0 || p > q {
		t.Errorf("provider sections are not sorted: anthropic=%d deepseek=%d", p, q)
	}
}

// TestRenderModelCatalogIncludesCustomAndDeclaredModels verifies the listing is
// live: a custom provider and its declared model with explicit limits appear
// with the exact declared window and source.
func TestRenderModelCatalogIncludesCustomAndDeclaredModels(t *testing.T) {
	const name = "lmcatalogtest"
	t.Cleanup(func() {
		provider.RegisterDeclaredModels(name, nil)
		provider.UnregisterCustomProvider(name)
	})
	if err := provider.RegisterCustomProvider(provider.ProviderSpec{
		Name:           name,
		DefaultBaseURL: "https://example.invalid/v1",
	}, nil, ""); err != nil {
		t.Fatalf("register custom provider: %v", err)
	}
	provider.RegisterDeclaredModels(name, []provider.DeclaredModel{{
		ID:          "custom-model-x",
		DisplayName: "Custom X",
		Limits:      provider.ModelLimits{ContextWindow: 777_000, MaxInputTokens: 700_000},
	}})

	text, err := renderModelCatalog(name)
	if err != nil {
		t.Fatalf("renderModelCatalog(%q): %v", name, err)
	}
	for _, want := range []string{"provider: " + name, "model: custom-model-x", "window=777000", "limits=declared"} {
		if !strings.Contains(text, want) {
			t.Errorf("filtered listing missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "provider: anthropic") {
		t.Errorf("provider filter leaked another provider:\n%s", text)
	}
}

// TestRenderModelCatalogEmptyCustomProvider verifies a registered provider with
// no catalog models is still discoverable and says how to declare a model.
func TestRenderModelCatalogEmptyCustomProvider(t *testing.T) {
	const name = "lmemptyprovider"
	t.Cleanup(func() { provider.UnregisterCustomProvider(name) })
	if err := provider.RegisterCustomProvider(provider.ProviderSpec{
		Name:           name,
		DefaultBaseURL: "https://example.invalid/v1",
	}, nil, ""); err != nil {
		t.Fatalf("register custom provider: %v", err)
	}
	text, err := renderModelCatalog(name)
	if err != nil {
		t.Fatalf("renderModelCatalog(%q): %v", name, err)
	}
	if !strings.Contains(text, "provider: "+name) || !strings.Contains(text, "no catalog models") {
		t.Errorf("empty provider listing = %q", text)
	}
}

func TestRenderModelCatalogUnknownProvider(t *testing.T) {
	_, err := renderModelCatalog("no-such-provider-xyz")
	if err == nil || !strings.Contains(err.Error(), "unknown provider") || !strings.Contains(err.Error(), "available:") {
		t.Fatalf("err = %v, want unknown provider with available names", err)
	}
}

// TestListModelsThroughBuiltinTool verifies list_models is registered in the
// built-in tool set, runs through the executor's schema, and returns the exact
// catalog pairs for task dispatch.
func TestListModelsThroughBuiltinTool(t *testing.T) {
	var found agentcore.AgentTool
	for _, tl := range BuiltinTools(t.TempDir(), false) {
		if tl.Name() == agenttool.ListModelsToolName {
			found = tl
			break
		}
	}
	if found == nil {
		t.Fatalf("list_models is not registered in the built-in tool set")
	}
	res, err := found.Execute(context.Background(), "call-1", json.RawMessage(`{"provider":"deepseek"}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	text := agentcore.ContentToText(res.Content)
	if !strings.Contains(text, "provider: deepseek") || !strings.Contains(text, "model: deepseek-v4-pro") {
		t.Errorf("list_models result missing deepseek pair:\n%s", text)
	}
}
