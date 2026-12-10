package prompts

// Tests for the /models preset listing. presetListing renders the curated
// catalog for the REPL /models command. Provider-resolution tests moved to
// internal/provider with the resolution logic itself (US-004, #361).

import (
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/provider"
)

// TestPresetListingGroupsAndFilters verifies /models lists all providers by
// default and filters to one provider when given an argument.
func TestPresetListingGroupsAndFilters(t *testing.T) {
	all := presetListing("")
	for _, want := range []string{"openrouter", "nvidia", "ollama"} {
		if !strings.Contains(all, want) {
			t.Errorf("full listing missing provider %q:\n%s", want, all)
		}
	}
	// Filter to nvidia only: openrouter must not appear.
	nv := presetListing("nvidia")
	if !strings.Contains(nv, "nvidia") {
		t.Errorf("filtered listing missing nvidia:\n%s", nv)
	}
	if strings.Contains(nv, "openrouter") {
		t.Errorf("nvidia filter must not include openrouter:\n%s", nv)
	}
	// Unknown filter yields a helpful message, not a crash.
	if got := presetListing("bogus"); !strings.Contains(got, "no preset provider") {
		t.Errorf("unknown filter = %q, want a not-found message", got)
	}
}

// TestPresetListingMarksCredentialAvailability verifies a catalog entry says
// whether the gateway can actually serve a request. Without the mark the only way
// to find out is to try a model and read the error, because the preset table lists
// every gateway pigo knows rather than the ones this machine can reach.
func TestPresetListingMarksCredentialAvailability(t *testing.T) {
	creds := provider.NewCredentialStore(nil)
	// One gateway with a key, one without. A provider name that carries no env var
	// (a local or config-only endpoint) must not be reported as missing a key.
	creds.SetOverride("deepseek", "sk-test")

	out := presetListing("", creds)
	if !strings.Contains(out, "✓") {
		t.Errorf("no usable-provider mark in the listing:\n%s", out)
	}
	if !strings.Contains(out, "not set") {
		t.Errorf("a provider without a credential is not marked:\n%s", out)
	}
	if !strings.Contains(out, "a credential is configured") {
		t.Errorf("the mark is not explained:\n%s", out)
	}
	// The plain listing (no store) stays byte-identical: /models is also rendered by
	// callers that have no credential store, and the legend must not appear there.
	if plain := presetListing(""); strings.Contains(plain, "✓") {
		t.Errorf("the store-less listing grew a credential mark:\n%s", plain)
	}
}
