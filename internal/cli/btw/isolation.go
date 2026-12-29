// This file implements the /btw ephemeral tool view (tasks/spec-subagent-
// dispatch-reliability.md §3.5, §3.10): a side thread gets its own private
// background-job registry and a private tool registry whose task/task_output/
// session_log tools point at that registry instead of the main session's. The
// main session's jobs are therefore invisible to /btw and a side thread's child
// reports never enter the main session's job registry or follow-up seam.
package btw

import (
	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/runtime"
)

// ephemeralScopeToken is /btw's private sub-agent owner scope. A distinct,
// non-zero-sized token per side view means jobs tagged with it can never match
// another session's owner scope even if they shared a registry (they do not).
type ephemeralScopeToken struct{ _ byte }

// sideView is the private ephemeral execution view of one /btw invocation.
type sideView struct {
	jobs     *runtime.SubAgentJobs
	registry *agenttool.ToolRegistry
	tools    []agentcore.AgentTool
	scope    *ephemeralScopeToken
	hasBase  bool
}

// newSideView builds a private jobs registry and tool registry from base.
// Sub-agent dispatch tools are cloned with the ephemeral registry wired in
// (including the generic task resolver, which would otherwise resolve its own
// spec back to the main registry). A nil base still yields a private empty
// registry so no implicit global scope is ever used.
func newSideView(base *agenttool.ToolRegistry) *sideView {
	jobs := runtime.NewSubAgentJobs()
	v := &sideView{
		jobs:     jobs,
		registry: agenttool.NewToolRegistry(),
		scope:    &ephemeralScopeToken{},
	}
	if base == nil {
		return v
	}
	v.hasBase = true
	for _, tool := range base.List() {
		_ = v.registry.Register(cloneEphemeralTool(tool, jobs))
	}
	v.tools = v.registry.List()
	return v
}

// cloneEphemeralTool returns tool unchanged except for the sub-agent tools that
// carry a job registry: those are rebuilt so they point at jobs.
func cloneEphemeralTool(tool agentcore.AgentTool, jobs *runtime.SubAgentJobs) agentcore.AgentTool {
	switch t := tool.(type) {
	case *runtime.TaskOutputTool:
		return &runtime.TaskOutputTool{Jobs: jobs}
	case *runtime.SessionLogTool:
		clone := *t
		clone.Jobs = jobs
		return &clone
	case *runtime.SubAgentTool:
		spec := t.Spec()
		spec.Jobs = jobs
		if orig := spec.Resolve; orig != nil {
			spec.Resolve = func(o runtime.SubAgentOverrides) (runtime.SubAgentSpec, error) {
				resolved, err := orig(o)
				if err != nil {
					return runtime.SubAgentSpec{}, err
				}
				// The resolver was built for the main session and may inject
				// the main registry; the side thread must stay on its private
				// ephemeral registry.
				resolved.Jobs = jobs
				return resolved, nil
			}
		}
		clone := runtime.NewSubAgentTool(spec)
		clone.CopyAuthorizeFrom(t)
		if cell := t.HooksTrustCell(); cell != nil {
			clone.SetHooksTrustCell(cell)
		}
		return clone
	default:
		return tool
	}
}

// applyTools installs the ephemeral tool list on side when the main host had a
// registry to derive one from.
func (v *sideView) applyTools(side *agentcore.AgentContext) {
	if v == nil || side == nil || !v.hasBase {
		return
	}
	side.Tools = v.tools
}

// shutdown cancels every background job launched inside this /btw side view.
func (v *sideView) shutdown() {
	if v != nil && v.jobs != nil {
		v.jobs.Shutdown()
	}
}
