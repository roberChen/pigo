// This file implements resumed-session model restoration for the line REPL:
// the live model/provider follows the session header when that configuration
// still resolves, and otherwise stays on the current default pair.
package repl

import (
	"os"
	"strings"

	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/session"
)

// adoptResumedLiveModel updates live to the model/provider recorded in header
// when it still resolves; it reports whether the live model changed and whether
// the recorded pair was valid at all (so a caller can distinguish "valid and
// already current" from "invalid, keep the default").
func adoptResumedLiveModel(live *cli.LiveConfig, header session.SessionHeader) (changed, restored bool) {
	if live == nil {
		return false, false
	}
	model, selector, restored := run.ResolveResumedModel(header, live.Model, live.ProviderName, live.BaseURL, live.Protocol)
	if !restored {
		return false, false
	}
	prov, resolved, err := provider.ResolveProvider(model, live.BaseURL, live.Protocol, selector, os.Getenv)
	if err != nil || prov == nil {
		return false, false
	}
	if model == live.Model && strings.EqualFold(resolved, live.ProviderName) && live.Provider != nil {
		return false, true
	}
	providerChanged := !strings.EqualFold(resolved, live.ProviderName)
	live.Model, live.ProviderName, live.Provider = model, resolved, prov
	if providerChanged {
		live.FetchedModels = nil
	}
	live.RefreshCompaction()
	return true, true
}
