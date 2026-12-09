// This file implements the live half of configuration: what a session must
// re-resolve when a configuration command runs *in* the session (in the bash
// tool, in a hook, in /sh) rather than at launch. The session's configuration
// store publishes every record as it happens; the pieces here are what make a
// record take effect without a reassembly.
package run

import (
	"maps"
	"sync"

	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/hooks"
)

// liveDispatchers holds the dispatchers a session is currently running hooks
// through, with the directory each one's hook set is resolved against.
var liveDispatchers = struct {
	mu sync.Mutex
	m  map[*hooks.Dispatcher]string
}{m: map[*hooks.Dispatcher]string{}}

// registerLiveDispatcher records a dispatcher so a later configuration change
// can update it. Only a session's own dispatchers are registered: a sub-agent's
// hooks are resolved per spawn and must not follow the parent's changes.
func registerLiveDispatcher(d *hooks.Dispatcher, projectDir string) {
	if d == nil {
		return
	}
	liveDispatchers.mu.Lock()
	liveDispatchers.m[d] = projectDir
	liveDispatchers.mu.Unlock()
}

// RefreshLiveDispatchers re-resolves the trust-gated hook set and installs it on
// every registered dispatcher, so a `hook add` / `hook remove` run in the session
// applies to the very next hook dispatch. A layer that no longer resolves leaves
// the previous set in place and is reported through diag: configuration never
// takes a running session's hooks away.
func RefreshLiveDispatchers() {
	liveDispatchers.mu.Lock()
	snapshot := maps.Clone(liveDispatchers.m)
	liveDispatchers.mu.Unlock()

	for d, dir := range snapshot {
		set, err := ResolveHookSet(dir, Trusted(dir))
		if err != nil {
			diag.Diagf("live hooks: %v", err)
			continue
		}
		d.SetSet(set)
	}
}
