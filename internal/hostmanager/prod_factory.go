// This file implements the production SpecFactory (spec-host-standard-interface
// §3.4, §8 P3): it assembles a real agenthost session from the environment the
// CLI already resolves for its own run modes.
//
// The factory owns the Spec. A client request only contributes Cwd, Model,
// Title and SessionID; the provider credentials, the tool registry, the trust
// store, the approver and the policy come from the server's own configuration,
// which is why they never cross the wire.
//
// This is the only production factory: P5 moved `pigo serve` onto the manager
// and deleted the old hostserver.DefaultFactory, so there is one place that
// turns CLI settings plus a SessionConfig into a session runtime.
package hostmanager

import (
	"context"
	"os"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/diag"
)

// ProdConfig mirrors the CLI settings a host session inherits. Every field maps
// to a flag the CLI already resolves; the host fixes them for its lifetime.
type ProdConfig struct {
	Model    string
	BaseURL  string
	Protocol string
	Provider string
	APIKey   string
	// Thinking is the reasoning-effort level every session starts at. Empty
	// resolves from the layered config chain.
	Thinking agentcore.ThinkingLevel
	NoTools  bool
	NoSkills bool
	Memory   bool
	Policy   run.ToolPolicy
	// SystemPrompt / AppendSystemPrompt mirror --system-prompt and
	// --append-system-prompt.
	SystemPrompt       string
	AppendSystemPrompt []string
	// Prompts wiring, passed through to the Spec.
	ConfigPrompts     []string
	CliPrompts        []string
	NoPromptTemplates bool

	// SubAgentAutoIdle is the server's explicit idle-delivery opt-in for remote
	// sessions. The zero value (false) keeps agenthost.SubAgentDeliveryDeferred,
	// so an un-opted-in host never starts unsolicited sub-agent report runs. When
	// true, a session whose owner is attached at assembly gets AutoIdle wired with
	// the manager-owned owner attachment signal.
	SubAgentAutoIdle bool
}

// prodFactory is the production SpecFactory.
type prodFactory struct {
	cfg ProdConfig
}

// NewProdFactory builds the production factory.
func NewProdFactory(cfg ProdConfig) SpecFactory { return &prodFactory{cfg: cfg} }

// NewSession assembles one session's environment and its agenthost.Host.
func (f *prodFactory) NewSession(ctx context.Context, cfg SessionConfig) (agenthost.Host, error) {
	model := f.cfg.Model
	providerName := f.cfg.Provider
	if cfg.Resume {
		// A resumed session continues on its recorded model/provider pair when it
		// still resolves; an invalid/removed configuration falls back to the
		// server's default pair.
		if m, p, restored := run.ResolveResumedModelPair(cfg.Model, cfg.ProviderName, f.cfg.Model, f.cfg.Provider, f.cfg.BaseURL, f.cfg.Protocol); restored {
			model, providerName = m, p
		}
	} else if cfg.Model != "" {
		model = cfg.Model
	}
	cwd := cfg.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	env, err := run.SetupEnvIn(cwd, model, f.cfg.BaseURL, f.cfg.Protocol, providerName, f.cfg.APIKey,
		f.cfg.NoTools, f.cfg.NoSkills, f.cfg.SystemPrompt, f.cfg.AppendSystemPrompt, f.cfg.Memory, f.cfg.Policy)
	if err != nil {
		return nil, err
	}

	spec := agenthost.Spec{
		Model:             model,
		ProviderName:      env.ProviderName,
		Provider:          env.Provider,
		BaseURL:           f.cfg.BaseURL,
		APIKey:            f.cfg.APIKey,
		Protocol:          f.cfg.Protocol,
		ThinkingLevel:     f.cfg.Thinking,
		Tools:             env.Tools,
		SysPrompt:         env.SysPrompt,
		Cwd:               cwd,
		Approve:           cfg.Approve,
		Trust:             cfg.Trust,
		Approver:          cfg.Approver,
		PermissionTimeout: cfg.PermissionTimeout,
		AskTimeout:        cfg.AskTimeout,
		DenySideEffects:   cfg.DenySideEffects,
		OnSnapshotChanged: cfg.OnSnapshotChanged,
		Skills:            env.Skills,
		Plugins:           env.Plugins,
		MCP:               env.MCP,
		ConfigPrompts:     f.cfg.ConfigPrompts,
		CliPrompts:        f.cfg.CliPrompts,
		NoPromptTemplates: f.cfg.NoPromptTemplates,
	}
	applyOwnerSubAgentDelivery(&spec, f.cfg.SubAgentAutoIdle, cfg)
	if cfg.Resume {
		spec.ResumeID = cfg.SessionID
	} else {
		// A fresh session runs under the id the manager already handed the
		// client: the create result, the snapshot, the transcript file and a
		// later resume must all name the same session (§4.3, §6.1).
		spec.SessionID = cfg.SessionID
	}

	host, err := agenthost.New(spec, cfg.Prompter)
	if err != nil {
		diag.Diagf("hostmanager: session assembly failed: %v", err)
		return nil, err
	}
	return host, nil
}

// applyOwnerSubAgentDelivery wires the manager's owner attachment signal into
// the per-session Spec. When the server explicitly opts in, the watcher starts
// in AutoIdle mode but stays gated on OwnerAttached; attaching an owner after
// assembly closes OwnerWake and lets the watcher begin. Without opt-in the
// remote/ACP safe default remains Deferred.
func applyOwnerSubAgentDelivery(spec *agenthost.Spec, autoIdle bool, cfg SessionConfig) {
	if spec == nil || cfg.ownerWatch == nil {
		return
	}
	spec.OwnerAttached = cfg.ownerWatch.Attached
	spec.OwnerWake = cfg.ownerWatch.Wake
	if autoIdle {
		spec.SubAgentDelivery = agenthost.SubAgentDeliveryAutoIdle
	}
}
