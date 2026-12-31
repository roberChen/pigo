// This file restores the model recorded in a resumed session before the run
// environment is assembled. A stored model/provider pair is preferred when it
// still resolves under the current configuration; otherwise the CLI/config
// default (already in opts) stays in force.
package main

import (
	"strings"

	"github.com/roberChen/pigo/internal/cli/headless"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/diag"
)

// restoreResumeModel overwrites opts.model/opts.provider with the resumed
// session's recorded pair when that pair still resolves. It is called after
// --resume/--continue has resolved resumeID and before SetupEnv builds the
// provider stream, so every front-end (TUI, REPL, headless) runs on the
// session's model rather than the launch default.
func restoreResumeModel(opts *cliOptions, resumeID string) {
	if opts == nil || resumeID == "" {
		return
	}
	store, err := headless.SessionStore()
	if err != nil {
		return
	}
	h, err := store.LoadHeader(resumeID)
	if err != nil {
		// Let the normal resume path report a missing/corrupt session with its
		// richer error instead of masking it here.
		return
	}
	model, providerName, restored := run.ResolveResumedModel(h, opts.model, opts.provider, opts.baseURL, opts.protocol)
	if !restored {
		if strings.TrimSpace(h.Model) != "" {
			diag.Diagf("resume: session model %q (provider %q) is no longer available; using default %s",
				h.Model, h.Provider, opts.model)
		}
		return
	}
	diag.Diagf("resume: restoring session model %s (provider %s)", model, providerName)
	opts.model, opts.provider = model, providerName
	// Keep the restored pair across later config reloads (unless the reloaded
	// configuration makes it invalid again).
	if opts.reloader != nil {
		opts.reloader.SetResumedModel(model, providerName)
	}
}
