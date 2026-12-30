// This file implements the list_models renderer used by the task dispatch
// resolver: it enumerates every registered provider and its catalog/declared
// model IDs, together with the context window a task child would resolve for
// that pair. Keeping it in the assembly layer lets the built-in tool stay
// dependency-light while still reflecting custom providers and declared models.
package run

import (
	"fmt"
	"sort"
	"strings"

	"github.com/roberChen/pigo/internal/provider"
)

// renderModelCatalog renders the available provider/model pairs for task
// dispatch. It is deterministic: providers are sorted by name, models keep the
// catalog's order. The resolved window and limit source are included so a caller
// can see when a model would fall back to the conservative 128K default and
// should instead declare limits or pass context_window.
func renderModelCatalog(providerFilter string) (string, error) {
	filter := strings.ToLower(strings.TrimSpace(providerFilter))
	providers := provider.ProviderNames()
	known := make(map[string]bool, len(providers))
	for _, p := range providers {
		known[p] = true
	}
	catalog := provider.PresetCatalogSnapshot()
	for _, m := range catalog {
		if !known[m.Provider] {
			known[m.Provider] = true
			providers = append(providers, m.Provider)
		}
	}
	sort.Strings(providers)

	if filter != "" {
		if !known[filter] {
			return "", fmt.Errorf("unknown provider %q (available: %s)", providerFilter, strings.Join(providers, ", "))
		}
		providers = []string{filter}
	}

	byProvider := make(map[string][]provider.PresetModel, len(providers))
	for _, m := range catalog {
		byProvider[m.Provider] = append(byProvider[m.Provider], m)
	}

	var b strings.Builder
	b.WriteString("Available provider/model pairs for task (use the exact names):\n")
	for _, p := range providers {
		fmt.Fprintf(&b, "provider: %s\n", p)
		models := byProvider[p]
		if len(models) == 0 {
			b.WriteString("  (no catalog models; declare one with [[models]] / `model add`, or pass an exact model ID with context_window)\n")
			continue
		}
		for _, m := range models {
			limits, source := provider.ModelContextLimits(p, m.ID)
			fmt.Fprintf(&b, "  model: %s  (window=%d, limits=%s)\n", m.ID, limits.ContextWindow, source)
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}
