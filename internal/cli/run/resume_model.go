// This file implements the resumed-session model selection used by every
// front-end: a session header records the model/provider pair it ran against,
// and resuming should continue on that pair when it still resolves under the
// current provider configuration. When the recorded configuration is no longer
// valid (unknown/removed provider, unresolvable pair, empty model), the caller's
// current default pair is used instead.
package run

import (
	"os"
	"strings"

	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/session"
)

// ResolveResumedModel chooses the model/provider a resumed session should run
// with. It prefers the pair recorded in header when it still resolves against
// the current provider registry and launch configuration (baseURL/protocol);
// otherwise it returns defaultModel/defaultProvider unchanged with restored
// false.
//
// The returned providerName is a selector that reproduces the resolved provider
// when passed to provider.ResolveProvider (or SetupEnv): it is the provider's
// name when that name round-trips, and empty when the provider is only reachable
// through the heuristic/protocol path (for example Ollama from an "ollama/…"
// model id). Callers must not assume it is always a registry name.
func ResolveResumedModel(header session.SessionHeader, defaultModel, defaultProvider, baseURL, protocol string) (model, providerName string, restored bool) {
	return ResolveResumedModelPair(header.Model, header.Provider, defaultModel, defaultProvider, baseURL, protocol)
}

// ResolveResumedModelPair is ResolveResumedModel for callers that hold the
// recorded model/provider strings directly (for example a host boundary that
// carries them as plain SessionConfig fields instead of a SessionHeader).
func ResolveResumedModelPair(savedModel, savedProvider, defaultModel, defaultProvider, baseURL, protocol string) (model, providerName string, restored bool) {
	savedModel = strings.TrimSpace(savedModel)
	savedProvider = strings.TrimSpace(savedProvider)
	if savedModel == "" {
		return defaultModel, defaultProvider, false
	}

	// 1. A recorded provider name, resolved exactly as an explicit --provider
	// would. The model id is kept literal here: --provider openrouter --model
	// deepseek means the literal id, not that provider's first preset.
	if savedProvider != "" {
		if prov, resolved, err := provider.ResolveProvider(savedModel, baseURL, protocol, savedProvider, os.Getenv); err == nil && prov != nil && strings.EqualFold(resolved, savedProvider) {
			return savedModel, savedProvider, true
		}
	}

	// 2. Heuristic / protocol resolution (empty selector). This accepts a pair
	// recorded without a provider, and heuristic-only providers such as Ollama or
	// NVIDIA that are not registry entries. The resolved provider must still match
	// the recorded one when the header named one; an unknown provider therefore
	// cannot be "rescued" by the OpenRouter fallback.
	model = provider.CanonicalizeModel(savedModel)
	prov, resolved, err := provider.ResolveProvider(model, baseURL, protocol, "", os.Getenv)
	if err != nil || prov == nil || resolved == "" {
		return defaultModel, defaultProvider, false
	}
	if savedProvider != "" && !strings.EqualFold(resolved, savedProvider) {
		return defaultModel, defaultProvider, false
	}
	// Prefer a selector that round-trips through the explicit-provider path;
	// otherwise keep the empty selector so callers take the same heuristic path
	// this validation just took.
	if p2, name2, err2 := provider.ResolveProvider(model, baseURL, protocol, resolved, os.Getenv); err2 == nil && p2 != nil && strings.EqualFold(name2, resolved) {
		return model, resolved, true
	}
	return model, "", true
}
