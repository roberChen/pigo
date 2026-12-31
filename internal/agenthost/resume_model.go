// This file implements resumed-session model restoration for the host: a
// resumed binding adopts the session's recorded model/provider pair when it
// still resolves, otherwise keeping the host's current default pair.
package agenthost

import (
	"os"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/session"
)

// adoptResumedModel updates cur to the model/provider recorded in header when
// that pair still resolves; it reports whether anything changed and whether the
// recorded pair was valid at all (so callers can distinguish "valid and already
// current" from "invalid, keep the default"). When the recorded pair is
// invalid/removed, cur (the default pair) is left untouched.
func adoptResumedModel(header session.SessionHeader, cur *turnConfig) (changed, restored bool) {
	if cur == nil {
		return false, false
	}
	model, selector, restored := run.ResolveResumedModel(header, cur.Model, cur.ProviderName, cur.BaseURL, cur.Protocol)
	if !restored {
		return false, false
	}
	prov, resolved, err := provider.ResolveProvider(model, cur.BaseURL, cur.Protocol, selector, os.Getenv)
	if err != nil || prov == nil {
		return false, false
	}
	if model == cur.Model && strings.EqualFold(resolved, cur.ProviderName) && cur.Provider != nil {
		return false, true
	}
	providerChanged := !strings.EqualFold(resolved, cur.ProviderName)
	cur.Model, cur.ProviderName, cur.Provider = model, resolved, prov
	if providerChanged {
		cur.Fetched, cur.FetchedAt = nil, time.Time{}
	}
	return true, true
}
