// Package run holds the run-assembly layer (US-005, #362): the shared setup that
// both the interactive REPL and the headless driver need — resolving the
// provider, building the tool set rooted at the working directory, discovering
// skills and plugins, and constructing the loop RunConfig. Pulling it out of
// cmd/pigo lets the subpackages assemble a run through one exported API instead
// of duplicating the wiring.
package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli/config"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/hooks"
	"github.com/roberChen/pigo/internal/logging"
	"github.com/roberChen/pigo/internal/mcp"
	"github.com/roberChen/pigo/internal/memory"
	"github.com/roberChen/pigo/internal/plugin"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/session"
	"github.com/roberChen/pigo/internal/sessionshell"
	"github.com/roberChen/pigo/internal/trust"
)

// Env is the environment every run shares: the working directory, the tool set
// rooted at it, the resolved provider, and the system prompt. It is assembled
// once (SetupEnv) and consumed by whichever driver runs.
type Env struct {
	Cwd          string
	Tools        []agentcore.AgentTool
	Provider     provider.Provider
	ProviderName string
	SysPrompt    string

	// Skills is the discovered skill set (loaded once here, empty under
	// --no-skills). It is threaded into the front-ends so /skill can list and
	// expand it, and the model-invocable subset is already injected into SysPrompt.
	Skills []*runtime.Skill

	// Plugins holds any loaded external plugins so the caller can Close them when
	// the run ends. It is nil when no plugins were discovered.
	Plugins *plugin.Manager

	// Memory is the persistent memory store opened once for the run (issue #481),
	// or nil when persistent memory is disabled (memory.enabled=false), tools are
	// disabled (--no-tools), or the store could not be opened (a non-fatal
	// failure). When non-nil the caller MUST Close it when the run ends. The store
	// is also handed to the memory_search tool (in Tools) and, through it, the
	// per-turn memory reminder provider, so this field exists mainly so the owner
	// can close the DB — downstream wiring reaches the store via the tool.
	Memory *memory.Store

	// Schedule is the session-local reminder scheduler (issue #565), or nil when
	// tools are disabled. Its schedule_* tools are already in Tools; the store is
	// surfaced so run assembly can wire due-reminder delivery into the loop's
	// GetFollowUpMessages seam (see NewConfig) and front-ends can reach it via
	// agenttool.ScheduleFromTools.
	Schedule *agenttool.Schedule

	// MCP is the connected MCP server manager, or nil when no MCP servers are
	// configured (or tools are disabled). Its tools are already in Tools; the
	// manager is surfaced so the owner can close the server connections when the
	// run ends.
	MCP *mcp.Manager

	// SubAgentJobs is the run's background sub-agent registry, or nil when the
	// sub-agent tools are not wired in (--no-tools). Its task_output tool is
	// already in Tools; the registry is surfaced so run assembly can wire report
	// delivery into the loop's GetFollowUpMessages seam (see NewConfig) and
	// front-ends can reach it via runtime.SubAgentJobsFromTools.
	SubAgentJobs *runtime.SubAgentJobs

	// Shell is the session's bash environment: the one shell every bash-executing
	// feature of this session runs on — the bash tool, hooks, the compaction
	// policy command, and whatever a sub-agent forks from it. It is surfaced so a
	// driver can run a command on it directly (/sh) and so a reload keeps the same
	// shell instead of starting a second one. The owner should Close it when the
	// session ends.
	Shell *sessionshell.Shell

	// Report is the snapshot behind the pigo_config tool (that tool is already in
	// Tools). It is surfaced so a driver can record the settings only it resolved
	// (endpoint, reasoning effort, output format, approval, memory tables) with
	// Report.SetSnapshot, keeping the tool's answer identical to the run's.
	Report *ConfigReport
}

// SetupEnv resolves the provider for model/baseURL, builds the tool set rooted
// at the working directory, and constructs the system prompt — the setup the
// REPL and headless drivers both need. systemPrompt, when non-empty, replaces
// the default base instruction (mirrors pi's --system-prompt); appendSystemPrompt
// entries are each resolved (a path to an existing file is read, otherwise the
// value is literal text) and layered onto the end of the prompt (mirrors pi's
// --append-system-prompt). apiKey is the resolved credential (CLI --api-key or
// config.toml) used as the override for sub-agent credential resolution so
// dispatched task children authenticate the same way the parent does. policy is
// the --allowed-tools/--disallowed-tools boundary; it is validated against the
// fully assembled tool set and then applied, so an unknown tool name is a usage
// error rather than a silently ineffective boundary. It returns an error rather
// than exiting so the caller owns exit-code mapping.
func SetupEnv(model, baseURL, protocol, providerName, apiKey string, noTools, noSkills bool, systemPrompt string, appendSystemPrompt []string, memEnabled bool, policy ToolPolicy, opts ...Option) (Env, error) {
	cwd, _ := os.Getwd()
	return setupEnv(context.Background(), cwd, model, baseURL, protocol, providerName, apiKey, noTools, noSkills, systemPrompt, appendSystemPrompt, memEnabled, policy, nil, resolveOptions(opts))
}

// SetupEnvIn is SetupEnv with an explicit working directory instead of the
// process's own. It is the seam the host daemon needs: one process serves
// sessions whose cwd differ, and the cwd determines where the built-in file and
// shell tools are rooted, which AGENTS.md layers are injected into the prompt,
// and which project config layer applies. An empty cwd falls back to os.Getwd()
// so a caller can pass a session header's (possibly empty) cwd straight through.
//
// Note that cwd is a property of the assembly, not of the process: it does not
// chdir, so two sessions in different directories can run concurrently.
func SetupEnvIn(cwd, model, baseURL, protocol, providerName, apiKey string, noTools, noSkills bool, systemPrompt string, appendSystemPrompt []string, memEnabled bool, policy ToolPolicy, opts ...Option) (Env, error) {
	return SetupEnvInContext(context.Background(), cwd, model, baseURL, protocol, providerName, apiKey, noTools, noSkills, systemPrompt, appendSystemPrompt, memEnabled, policy, opts...)
}

// SetupEnvInContext is SetupEnvIn with a caller context (spec-acp-osc §4.1).
//
// ctx bounds every blocking step of the assembly — the session shell's prelude
// run, plugin discovery and handshakes, MCP dialing and capability listing — and
// is checked at the boundary of each non-blocking step. A cancelled ctx aborts the
// build and returns ctx.Err() rather than a half-built Env.
//
// Resource ownership is two-layered: every resource this call creates (the shell,
// the memory store, the plugin manager, the MCP manager) is rolled back here, in
// reverse creation order, when any step returns an error; a resource reused from
// the caller (WithShell, or the ToolState a reload carries over) is neither
// recorded nor closed. On success ownership of everything in Env moves to the
// caller, which closes it with CloseEnv (or hands it to an agenthost, whose
// finalizer closes it). SetupEnvIn / SetupEnv are context.Background() wrappers.
func SetupEnvInContext(ctx context.Context, cwd, model, baseURL, protocol, providerName, apiKey string, noTools, noSkills bool, systemPrompt string, appendSystemPrompt []string, memEnabled bool, policy ToolPolicy, opts ...Option) (Env, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Env{}, err
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	return setupEnv(ctx, cwd, model, baseURL, protocol, providerName, apiKey, noTools, noSkills, systemPrompt, appendSystemPrompt, memEnabled, policy, nil, resolveOptions(opts))
}

// CloseEnv closes the resources an Env owns, in reverse creation order: the MCP
// manager, the plugin manager, the persistent memory store and the session shell.
// Nil fields are skipped. It is the caller's half of the two-layer ownership story
// (spec-acp-osc §4.1): a host factory that built an Env and then failed to build
// the host calls CloseEnv once, because the aborted SetupEnvInContext had already
// succeeded and handed ownership over. Closing twice is safe — every one of these
// Close methods is idempotent (mcp.Manager drops its client list, plugin.Manager
// closes already-closed transports, memory.Store's *sql.DB is idempotent and
// sessionshell.Shell guards its closed flag) — so a caller may also defer it
// without tracking whether the host took over.
func CloseEnv(env Env) error {
	var errs []error
	for _, step := range envCloseSteps(env) {
		if err := step.close(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", step.what, err))
		}
	}
	return errors.Join(errs...)
}

// envCloseStep is one resource CloseEnv releases: the name used in a joined
// error and the close call. envCloseSteps builds the list in reverse creation
// order so the order itself is a testable value rather than an accident of the
// order the ifs happen to be written in.
type envCloseStep struct {
	what  string
	close func() error
}

// envCloseSteps returns the close calls CloseEnv makes, in order: the MCP
// manager (created last, so closed first), the plugin manager, the persistent
// memory store and the session shell. Nil fields contribute no step. The shell's
// Close reports no error, so it is wrapped to fit the shape.
func envCloseSteps(env Env) []envCloseStep {
	var steps []envCloseStep
	if env.MCP != nil {
		steps = append(steps, envCloseStep{"mcp", env.MCP.Close})
	}
	if env.Plugins != nil {
		steps = append(steps, envCloseStep{"plugins", env.Plugins.Close})
	}
	if env.Memory != nil {
		steps = append(steps, envCloseStep{"memory", env.Memory.Close})
	}
	if env.Shell != nil {
		steps = append(steps, envCloseStep{"shell", func() error { env.Shell.Close(); return nil }})
	}
	return steps
}

// setupEnv is SetupEnv plus the session state a rebuild must carry over. state is
// nil on a first assembly (every store is created here); a config reload passes
// the previous run's ToolState so the rebuilt tool set keeps its background bash
// jobs, todo list, schedule, sub-agent registry, memory database, plugins and —
// above all — the session shell instead of orphaning them.
func setupEnv(ctx context.Context, cwd, model, baseURL, protocol, providerName, apiKey string, noTools, noSkills bool, systemPrompt string, appendSystemPrompt []string, memEnabled bool, policy ToolPolicy, state *ToolState, opts options) (env Env, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Env{}, err
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	// created records the resources THIS call made (never the ones handed in by
	// the caller or carried over in state), in creation order, each with a Close
	// that undoes it. Any error return below rolls them back in reverse order —
	// mcp manager, plugin manager, memory store, shell — so no failure path
	// (unresolvable provider, unreadable append file, invalid tool policy, a
	// broken skill or prompt, a cancelled ctx) leaks a subprocess, a database or a
	// shell. On success the list is dropped: ownership moves to the returned Env.
	type ownedResource struct {
		what  string
		close func() error
	}
	var created []ownedResource
	release := func(r ownedResource) {
		created = append(created, r)
	}
	defer func() {
		if err == nil {
			created = nil
			return
		}
		for i := len(created) - 1; i >= 0; i-- {
			if cerr := created[i].close(); cerr != nil {
				diag.Diagf("run assembly rollback: close %s: %v", created[i].what, cerr)
			}
		}
		created = nil
		env = Env{}
	}()

	// One shell per session. A reload keeps the previous one (a second shell
	// would lose every export, function and directory the session built up); a
	// first assembly takes the caller's or creates one.
	shell := opts.shell
	if state != nil && state.Shell != nil {
		shell = state.Shell
	}
	if shell == nil {
		// A driver that did not hand in a session shell still gets a *harness*
		// shell, not a bare one: the pigorc DSL (option/hook/agent/provider/model/
		// mcp, the export and function-hook forms) is a property of every shell
		// pigo gives the agent, so `agent add ...` typed in a bash tool call has to
		// work here exactly as it does in the CLI's session. Without this the SDK and
		// the host server would answer "command not found" for the entire DSL.
		//
		// The shell is created on the caller's context: a request whose context is
		// cancelled while the prelude sources aborts the build and the shell is not
		// left running.
		sess, cerr := newSessionShell(ctx, cwd, nil)
		if cerr != nil {
			return Env{}, fmt.Errorf("session shell: %w", cerr)
		}
		shell = sess.Shell
		release(ownedResource{"session shell", func() error { shell.Close(); return nil }})
	}
	if err := ctx.Err(); err != nil {
		return Env{}, err
	}
	prov, resolvedName, err := provider.ResolveProvider(model, baseURL, protocol, providerName, os.Getenv)
	if err != nil {
		return Env{}, err
	}
	appends, err := resolveAppendInstructions(appendSystemPrompt)
	if err != nil {
		return Env{}, err
	}
	tools := BuiltinToolsIn(cwd, noTools, shell)
	if state != nil {
		rebindStatefulTools(tools, state)
	}
	// Open the persistent memory store once (issue #481) and expose it as the
	// memory_search tool so the agent can recall earlier context. Memory is a
	// tool, so it is skipped under --no-tools; memory.enabled=false disables it
	// too. Opening is non-fatal: a failure logs and leaves memory off, matching
	// the "fall back to file-based auto-memory" contract.
	var memStore *memory.Store
	// memoryNote explains an absent store in the config report, so "why is
	// memory_search missing?" is answerable without reading the config.
	var memoryNote string
	switch {
	case noTools:
	case state != nil && state.Memory != nil && memEnabled:
		// A reload keeps the open database: the tool is rebuilt, the store is not.
		// When the new configuration disables memory the store is not reused, and the
		// reloader closes the old one.
		memStore = state.Memory
		tools = append(tools, &agenttool.MemorySearchTool{Store: state.Memory})
	default:
		if store, err := openMemoryStore(memEnabled); err != nil {
			diag.Diagf("memory disabled: %v", err)
			memoryNote = "open failed: " + err.Error()
		} else if store != nil {
			memStore = store
			release(ownedResource{"memory store", store.Close})
			tools = append(tools, &agenttool.MemorySearchTool{Store: store})
		} else if !memEnabled {
			memoryNote = "memory.enabled = false"
		}
	}
	// Wire the generic task tool (US-002, #454) unless tools are disabled. It
	// dispatches general-purpose sub-agents that reuse the resolved provider
	// stream/model. Each spawn gets a fresh child RunConfig whose registry is the
	// builtins with "task" removed (the nesting guard, so a child cannot fan out
	// again), and all task calls in a run share one semaphore capping concurrency.
	//
	// The tool is a template: the child it runs is resolved per call (see
	// task_agent.go), so a call can start from a configured agent or state the
	// model, prompt, tools, thinking level, context window, timeout and isolation
	// it needs. The template supplies what belongs to the tool — its name, schema,
	// concurrency slot and job registry — and the resolver supplies everything that
	// belongs to the child.
	var jobs *runtime.SubAgentJobs
	if !noTools {
		sem := runtime.NewSubagentSemaphore()
		// One background-job registry per session, shared by every sub-agent tool and
		// by the follow-up seam that delivers finished reports. A reload reuses it so
		// background children started before the reload stay observable.
		if state != nil && state.SubAgentJobs != nil {
			jobs = state.SubAgentJobs
		} else {
			jobs = runtime.NewSubAgentJobs()
		}
		jobs.SetSessionStoreDir(session.DefaultDir())
		for _, tl := range tools {
			switch v := tl.(type) {
			case *runtime.SessionLogTool:
				v.Jobs = jobs
				v.SessionDir = session.DefaultDir()
			case *runtime.LogReadTool:
				v.SessionDir = session.DefaultDir()
				if dir := logging.RootDir(); dir != "" {
					v.LogDir = dir
				}
			}
		}
		// One parent-side context serves both the per-call resolver and the
		// configured agents: a task child and a named-agent child therefore resolve
		// their model, tools, isolation and hooks the same way.
		hooksTrustCell := opts.hooksTrust
		if hooksTrustCell == nil {
			hooksTrustCell = runtime.NewHooksTrustCell()
		}
		bc := agentBuildContext{
			cwd:          cwd,
			policy:       policy,
			model:        model,
			baseURL:      baseURL,
			protocol:     protocol,
			provider:     prov,
			providerName: resolvedName,
			apiKey:       apiKey,
			jobs:         jobs,
			shell:        shell,
			authorize:    opts.authorize,
			hooksTrusted: opts.hooksTrusted,
			hooksTrust:   hooksTrustCell,
		}
		taskTool := runtime.NewTaskTool(nil, sem, jobs)
		taskTool.SetHooksTrustCell(hooksTrustCell)
		tools = append(tools, taskTool.WithResolve(newTaskResolver(bc).resolve))
		// Custom sub-agents from config.toml `[[agents]]` / pigorc `agent add`: each
		// becomes its own tool with its own prompt, tools, model, hooks and timeout.
		// They are registered after the generic task tool so a definition can never
		// shadow it (collisions are reported and skipped).
		taken := make(map[string]bool, len(tools))
		for _, t := range tools {
			taken[strings.ToLower(t.Name())] = true
		}
		bc.takenNames = taken
		tools = append(tools, buildAgentTools(config.CurrentAgents(), bc)...)
		// task_output is the model's handle on background jobs (list, status, wait).
		tools = append(tools, &runtime.TaskOutputTool{Jobs: jobs})
	}
	// Wire the session-local reminder scheduler (issue #565) unless tools are
	// disabled: three schedule_* tools over one in-memory store, whose due
	// reminders are delivered as follow-up user turns through the loop's
	// GetFollowUpMessages seam. The store is surfaced on Env so run assembly
	// (NewConfig) and front-ends (ScheduleFromTools) can wire delivery.
	var sched *agenttool.Schedule
	if !noTools {
		if state != nil && state.Schedule != nil {
			sched = state.Schedule
		} else {
			sched = agenttool.NewSchedule()
		}
		tools = append(tools, agenttool.ScheduleTools(sched)...)
	}
	// Discover external plugins (US-016) and append their tools. Plugin loading
	// is fault-tolerant: a plugin that fails to start is logged and skipped, and
	// disabling tools (--no-tools) skips plugin discovery entirely.
	var mgr *plugin.Manager
	if !noTools {
		if state != nil && state.Plugins != nil {
			// Plugins are processes: restarting them on a reload would drop their
			// in-memory state for no reason.
			mgr = state.Plugins
		} else if m, err := plugin.DiscoverContext(ctx, PluginsDir(), diag.Writer(), diag.Writer()); err == nil {
			mgr = m
			release(ownedResource{"plugin manager", m.Close})
			tools = append(tools, m.Tools()...)
		} else if cerr := ctx.Err(); cerr != nil {
			// A cancelled build aborts plugin discovery instead of degrading to
			// "no plugins": the caller asked to stop, so the assembly stops.
			return Env{}, cerr
		} else {
			diag.Diagf("plugin discovery failed: %v", err)
		}
	}
	// Connect the configured MCP servers and expose their tools. Like plugins this is
	// skipped under --no-tools, and a server that fails to start is reported and
	// skipped rather than failing the run. MCP commands run with the user's
	// privileges, exactly like hooks and plugins.
	var mcpMgr *mcp.Manager
	if noTools {
		// --no-tools is a hard boundary: no MCP server is dialed, including the
		// ones a caller injected with WithMCPServers. Say so rather than letting a
		// front-end believe its servers are live.
		if len(opts.mcpServers) > 0 {
			diag.Diagf("--no-tools: ignoring %d client MCP server(s)", len(opts.mcpServers))
		}
	} else {
		mergedMCP := mergeMCPServers(config.CurrentMCP(), opts.mcpServers)
		mcpMgr = connectMCP(ctx, mergedMCP, diag.Writer())
		if mcpMgr != nil {
			release(ownedResource{"mcp manager", mcpMgr.Close})
		}
		if cerr := ctx.Err(); cerr != nil {
			// The dial stopped early (Connect checks the context before each server
			// and threads it into every handshake). Everything that did connect is
			// already recorded for rollback; surface the cause, not a partial env.
			return Env{}, cerr
		}
		// The policy must also govern servers switched on later with /mcp, or the
		// boundary could be widened at runtime by enabling a server whose tools it
		// had excluded.
		mcpMgr.SetToolFilter(policy.Allows)
		tools = append(tools, mcpMgr.Tools()...)
	}
	// The self-description tool: it reports what this run actually assembled (files
	// read, tools advertised, skills, MCP servers, hooks, sub-agents, memory). It is
	// appended before the policy check so --allowed-tools/--disallowed-tools govern
	// it like any other tool; the report pointer is filled in below, once the final
	// tool list and the discovered skills are known.
	// --no-tools means no tools at all, this one included, so the report only
	// exists when tools do.
	var report *ConfigReport
	if !noTools {
		report = &ConfigReport{
			Cwd:          cwd,
			Model:        model,
			ProviderName: resolvedName,
			MCP:          mcpMgr,
			Plugins:      mgr,
			Policy:       policy,
			NoSkills:     noSkills,
			MemoryOn:     memStore != nil,
			MemoryNote:   memoryNote,
			ScheduleOn:   sched != nil,
		}
		tools = append(tools, newConfigTool(report))
	}

	// Enforce the --allowed-tools/--disallowed-tools boundary now that the set is
	// complete. Validation must happen here rather than at flag-parse time: plugin
	// and memory tool names only exist at runtime, so an earlier check would reject
	// legitimate names. Filtering here — at the registration layer, before the
	// BeforeToolCall confirmation gate — is what makes the boundary structural: a
	// removed tool is never advertised and never dispatchable, so --approve cannot
	// widen it.
	if err := ValidateToolPolicy(tools, policy); err != nil {
		return Env{}, err
	}
	tools = ApplyToolPolicy(tools, policy)
	if report != nil {
		report.Tools = tools
	}
	if len(tools) == 0 && !noTools && !policy.IsZero() {
		diag.Diagf("warning: the tool policy removed every tool; the model will run without tools")
	}
	// --no-tools already disables everything, so a tool policy alongside it has
	// no effect — and because the set is empty, ValidateToolPolicy above skipped
	// name validation, meaning a typo here would otherwise pass unnoticed. Say so
	// rather than letting the user believe a boundary is in force.
	if noTools && !policy.IsZero() {
		diag.Diagf("warning: --no-tools disables all tools; --allowed-tools/--disallowed-tools are ignored (and unvalidated)")
	}
	if err := ctx.Err(); err != nil {
		return Env{}, err
	}
	// Load skills once (shared between prompt injection and /skill). A partial
	// parse error still yields the skills that DID load,
	// so one malformed file is a non-fatal warning rather than a hard failure.
	skills, ignoredSkills, err := LoadSkillsDetail(noSkills)
	if err != nil {
		diag.Diagf("skills: %v", err)
	}
	// Skills are discovered after the tool boundary is applied, so the report is
	// completed here rather than at construction. The ignored copies are reported
	// too: they are the stale copies an older pigo installed into the skills dir.
	if report != nil {
		report.Skills = skills
		report.IgnoredSkills = ignoredSkills
	}
	// The model can only load a skill's body when the read tool is present, so
	// advertise skills in the prompt only then (mirrors pi's selectedTools check).
	if err := ctx.Err(); err != nil {
		return Env{}, err
	}
	sysPrompt, err := runtime.BuildSystemPrompt(runtime.PromptConfig{
		BaseInstruction:    systemPrompt,
		WorkingDir:         cwd,
		Root:               cwd,
		AppendInstructions: appends,
		Skills:             skills,
		ReadToolAvailable:  hasReadTool(tools),
		SkillIndex:         runtime.SkillIndexOptions{Mode: runtime.ParseSkillIndexMode(config.CurrentSkillIndex())},
	})
	if err != nil {
		return Env{}, err
	}
	return Env{
		Cwd:          cwd,
		Tools:        tools,
		Provider:     prov,
		ProviderName: resolvedName,
		SysPrompt:    sysPrompt,
		Skills:       skills,
		Plugins:      mgr,
		Memory:       memStore,
		Schedule:     sched,
		SubAgentJobs: jobs,
		MCP:          mcpMgr,
		Shell:        shell,
		Report:       report,
	}, nil
}

// hasReadTool reports whether the read tool is present in the tool set. Skills
// are advertised in the system prompt only when it is, since the model needs the
// read tool to load a skill's body on demand.
func hasReadTool(tools []agentcore.AgentTool) bool {
	for _, t := range tools {
		if t.Name() == "read" {
			return true
		}
	}
	return false
}

// resolveAppendInstructions maps each --append-system-prompt value to the text
// to append. Following pi, a value that names an existing regular file is read
// and its contents are appended; any other value (a non-existent path, or a
// directory) is treated as literal text. Only a value that stats as a regular
// file but then fails to read (e.g. a permission error) is reported, so a
// genuinely broken file path is not silently appended verbatim.
func resolveAppendInstructions(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(values))
	for _, v := range values {
		info, statErr := os.Stat(v)
		if statErr == nil && !info.IsDir() {
			data, err := os.ReadFile(v)
			if err != nil {
				return nil, fmt.Errorf("read --append-system-prompt file %q: %w", v, err)
			}
			out = append(out, string(data))
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

// BuiltinTools returns the default file/shell tool set rooted at cwd, or nil
// when tools are disabled. The todo tool is stateful: a single TodoStore is
// created here and held by the one TodoTool instance, so the task list persists
// across calls within a run (a later write replaces the plan).
func BuiltinTools(cwd string, disabled bool) []agentcore.AgentTool {
	return BuiltinToolsIn(cwd, disabled, nil)
}

// BuiltinToolsIn is BuiltinTools on the session's shell: the bash tool runs every
// command on it. A nil shell leaves each tool with its own (the behavior of a
// caller with no session to belong to).
func BuiltinToolsIn(cwd string, disabled bool, sh *sessionshell.Shell) []agentcore.AgentTool {
	if disabled {
		return nil
	}
	// A single recorder is shared by the write and edit tools so /rewind can roll
	// back every mutation from a turn regardless of which tool made it.
	snap := agenttool.NewFileSnapshotRecorder()
	// A single job store is shared by bash, bash_output, kill_bash and bash_jobs
	// so a background command launched by bash is visible to the drain/list/kill
	// tools (and to the /jobs slash command, which reads the same store).
	jobs := agenttool.NewBashJobStore()
	return []agentcore.AgentTool{
		&agenttool.ReadTool{Root: cwd, ExtraRoots: ReadOnlyExtraRoots()},
		&agenttool.ViewImageTool{Root: cwd, ExtraRoots: ReadOnlyExtraRoots()},
		&agenttool.WriteTool{Root: cwd, ExtraRoots: WritableExtraRoots(), Snap: snap},
		&agenttool.EditTool{Root: cwd, ExtraRoots: WritableExtraRoots(), Snap: snap},
		&agenttool.GrepTool{Root: cwd},
		&agenttool.FindTool{Root: cwd},
		&agenttool.BashTool{Shell: sh, Dir: cwd, Jobs: jobs},
		&agenttool.BashOutputTool{Jobs: jobs},
		&agenttool.BashKillTool{Jobs: jobs},
		&agenttool.BashJobsTool{Jobs: jobs},
		&agenttool.TodoTool{Store: agenttool.NewTodoStore()},
		&agenttool.QuestionTool{},
		&agenttool.WebFetchTool{},
		&agenttool.WebSearchTool{},
		&agenttool.ListModelsTool{Report: renderModelCatalog},
		&runtime.LogReadTool{},
		&runtime.SessionLogTool{},
	}
}

// BuiltinToolsExcept returns the default builtin tool set (BuiltinTools) with
// any tool whose name matches one of the except names removed. It backs the
// nesting guard for the generic task tool: a child sub-agent's registry is built
// with "task" excluded so a child can never spawn further sub-agents, capping
// delegation depth at one. With no except names it is equivalent to BuiltinTools.
func BuiltinToolsExcept(cwd string, disabled bool, except ...string) []agentcore.AgentTool {
	return BuiltinToolsExceptIn(cwd, disabled, nil, except...)
}

// BuiltinToolsExceptIn is BuiltinToolsExcept on the session's shell.
func BuiltinToolsExceptIn(cwd string, disabled bool, sh *sessionshell.Shell, except ...string) []agentcore.AgentTool {
	all := BuiltinToolsIn(cwd, disabled, sh)
	if len(except) == 0 || len(all) == 0 {
		return all
	}
	skip := make(map[string]struct{}, len(except))
	for _, n := range except {
		skip[n] = struct{}{}
	}
	out := make([]agentcore.AgentTool, 0, len(all))
	for _, t := range all {
		if _, ok := skip[t.Name()]; ok {
			continue
		}
		out = append(out, t)
	}
	return out
}

// ReadOnlyExtraRoots returns trusted directories read and view_image may reach
// beyond the workspace root: the skills directory plus any caller-supplied
// session read-only roots (for A1, the session state directory). write/edit
// must use WritableExtraRoots instead so they cannot modify state/artifacts.
func ReadOnlyExtraRoots(sessionRoots ...string) []string {
	roots := WritableExtraRoots()
	for _, dir := range sessionRoots {
		if dir != "" {
			roots = append(roots, dir)
		}
	}
	return roots
}

// WritableExtraRoots returns trusted directories write/edit may modify beyond
// the workspace root. The skills directory is included so the model can author
// or update skills whose absolute paths pigo advertises; session state bases are
// deliberately never included.
func WritableExtraRoots() []string {
	if dir := SkillsDir(); dir != "" {
		return []string{dir}
	}
	return nil
}

// AttachSessionArtifacts binds one session's artifact resolver to read and
// view_image, and adds its state base to their read-only extra roots. write and
// edit deliberately receive neither the resolver nor the state base. A
// non-empty stateBase must already exist as a real directory (not a symlink);
// callers create the ArtifactStore/state directory first.
func AttachSessionArtifacts(tools []agentcore.AgentTool, resolver agenttool.ArtifactResolver, stateBase string) error {
	if stateBase != "" {
		info, err := os.Lstat(stateBase)
		if err != nil {
			return fmt.Errorf("session state base %q: %w", stateBase, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("session state base %q is not a real directory", stateBase)
		}
	}
	for _, t := range tools {
		switch tool := t.(type) {
		case *agenttool.ReadTool:
			tool.Artifacts = resolver
			if stateBase != "" {
				tool.ExtraRoots = appendUniqueRoot(tool.ExtraRoots, stateBase)
			}
		case *agenttool.ViewImageTool:
			tool.Artifacts = resolver
			if stateBase != "" {
				tool.ExtraRoots = appendUniqueRoot(tool.ExtraRoots, stateBase)
			}
		}
	}
	return nil
}

func appendUniqueRoot(roots []string, root string) []string {
	for _, existing := range roots {
		if existing == root {
			return roots
		}
	}
	return append(roots, root)
}

// ToolRegistry builds a registry from the given tools (skipping any that fail to
// register, e.g. a bad schema, which should not happen for built-ins).
func ToolRegistry(tools []agentcore.AgentTool) *agenttool.ToolRegistry {
	reg := agenttool.NewToolRegistry()
	for _, t := range tools {
		_ = reg.Register(t)
	}
	return reg
}

// AttachImageCapability installs the active model's image capability on the tools
// that can hand the model a picture. The probe is a function, not a snapshot, so
// a /model switch takes effect on the next tool call without rebuilding the tool
// set. A nil probe leaves each tool's permissive default in place (built-in
// models, which have always accepted images).
func AttachImageCapability(tools []agentcore.AgentTool, supports func() bool) {
	if supports == nil {
		return
	}
	for _, t := range tools {
		switch tool := t.(type) {
		case *agenttool.ReadTool:
			tool.SetImagesSupported(supports)
		case *agenttool.ViewImageTool:
			tool.SetImagesSupported(supports)
		}
	}
}

// AttachAuthorizeToolCall installs fn as the permission gate inherited by every
// sub-agent tool in tools (spec-host-standard-interface §3.3 item 3). It is the
// late-binding seam for a host that creates its gate after the tool set has been
// assembled: each *runtime.SubAgentTool hands fn to its goroutine-mode children,
// so a child's side-effect calls are authorized by the parent's closure, session
// grant and Approver. Nil leaves the tools' gates unchanged.
func AttachAuthorizeToolCall(tools []agentcore.AgentTool, fn agentcore.AuthorizeToolCallFunc) {
	if fn == nil {
		return
	}
	for _, t := range tools {
		if sub, ok := t.(*runtime.SubAgentTool); ok {
			sub.SetAuthorize(fn)
		}
	}
}

// AttachHooksTrusted installs fn as the live hook-trust provider on every
// sub-agent tool in tools. A child whose definition inherits project hooks then
// resolves them with the host's current session trust on every spawn, so a
// later /trust once, /trust off or ClearSessionGrants is observed without
// rebuilding the tool set. Nil is a no-op.
func AttachHooksTrusted(tools []agentcore.AgentTool, fn func() bool) {
	if fn == nil {
		return
	}
	for _, t := range tools {
		if sub, ok := t.(*runtime.SubAgentTool); ok {
			sub.SetHooksTrusted(fn)
		}
	}
}

// TodoReminders builds the per-turn system-reminder registry for a tool set
// (US-002): it locates the stateful TodoTool and registers a TodoReminderProvider
// over its shared store, so the model is reminded of unfinished tasks each turn.
// It also registers a MemoryReminderProvider over the memory_search tool's store
// (issue #481) when present, so relevant persisted memory is recalled each turn
// (this is the recall channel used after auto-compaction/rebuild). Returns nil
// when neither provider applies (e.g. --no-tools), leaving injection disabled.
func TodoReminders(tools []agentcore.AgentTool) *runtime.ReminderRegistry {
	var providers []runtime.ReminderProvider
	for _, t := range tools {
		switch tool := t.(type) {
		case *agenttool.TodoTool:
			if tool.Store != nil {
				providers = append(providers, &runtime.TodoReminderProvider{Store: tool.Store})
			}
		case *agenttool.MemorySearchTool:
			if tool.Store != nil {
				providers = append(providers, &runtime.MemoryReminderProvider{Store: tool.Store})
			}
		}
	}
	if len(providers) == 0 {
		return nil
	}
	return runtime.NewReminderRegistry(providers...)
}

// MemoryRootFromTools returns the persistent memory root the run's memory_search
// tool is backed by (its Store.Root()), or "" when persistent memory is not wired
// into this tool set (memory.enabled=false, --no-tools, or the store failed to
// open). It is the canonical source of the memory root for checkpoint persistence
// and context rebuild (<root>/sessions/<id>/checkpoint.md): callers resolve the
// root through the opened store rather than re-deriving it from the session store.
func MemoryRootFromTools(tools []agentcore.AgentTool) string {
	for _, t := range tools {
		if mt, ok := t.(*agenttool.MemorySearchTool); ok && mt.Store != nil {
			return mt.Store.Root()
		}
	}
	return ""
}

// MemoryStoreFromTools returns the persistent memory Store backing the run's
// memory_search tool, or nil when persistent memory is not wired into this tool
// set. It lets status commands (/memory) inspect the live store without
// re-opening the database.
func MemoryStoreFromTools(tools []agentcore.AgentTool) *memory.Store {
	for _, t := range tools {
		if mt, ok := t.(*agenttool.MemorySearchTool); ok && mt.Store != nil {
			return mt.Store
		}
	}
	return nil
}

// SnapshotRecorderFromTools returns the shared FileSnapshotRecorder backing the
// run's write/edit tools, or nil when file tools are disabled (--no-tools). The
// REPL uses it to commit a per-turn restore point and to serve /rewind.
func SnapshotRecorderFromTools(tools []agentcore.AgentTool) *agenttool.FileSnapshotRecorder {
	for _, t := range tools {
		switch tool := t.(type) {
		case *agenttool.WriteTool:
			if tool.Snap != nil {
				return tool.Snap
			}
		case *agenttool.EditTool:
			if tool.Snap != nil {
				return tool.Snap
			}
		}
	}
	return nil
}

// BashJobStoreFromTools returns the shared BashJobStore backing the run's bash /
// bash_output / kill_bash / bash_jobs tools, or nil when the shell tool is
// disabled. The REPL uses it to kill any still-running background jobs on exit so
// they are not orphaned, and /jobs uses it to list them.
func BashJobStoreFromTools(tools []agentcore.AgentTool) *agenttool.BashJobStore {
	for _, t := range tools {
		if bt, ok := t.(*agenttool.BashTool); ok && bt.Jobs != nil {
			return bt.Jobs
		}
	}
	return nil
}

// MemoryDir returns the persistent memory root directory: $PIGO_HOME/memory, or
// ~/.pigo/memory by default (a single global store so cross-project "global"
// memories are searchable, mirroring the session store's ~/.pigo base). It
// returns "" when the home directory cannot be resolved and no override is set.
func MemoryDir() string {
	dir := os.Getenv("PIGO_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".pigo")
	}
	return filepath.Join(dir, "memory")
}

// OpenMemoryStore opens the persistent memory store under MemoryDir() (index DB
// at <root>/index.db). It returns (nil, nil) — not an error — when persistent
// memory is disabled (memEnabled=false) or the home dir is unresolvable, so the
// caller degrades to file-based auto-memory without treating the off state as a
// failure. A genuine open failure is returned as an error for the caller to log
// non-fatally.
func OpenMemoryStore(memEnabled bool) (*memory.Store, error) {
	if !memEnabled {
		return nil, nil
	}
	root := MemoryDir()
	if root == "" {
		return nil, nil
	}
	dbPath := filepath.Join(root, "index.db")
	return memory.Open(dbPath, root, "")
}

// SkillsDir returns the directory skills are loaded from. It defaults to
// ~/.agents/skills, overridable via PIGO_SKILLS_DIR. An empty string is returned
// when the home directory cannot be resolved and no override is set.
func SkillsDir() string {
	if dir := os.Getenv("PIGO_SKILLS_DIR"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".agents", "skills")
}

// LoadSkills discovers skills once, for both prompt injection and /skill. Under
// --no-skills it is a no-op.
//
// Built-in skills come from the binary's embedded tree and are never installed:
// their location is a read-only `pigo://skills/<name>/SKILL.md` address. Skills
// found in SkillsDir() are layered on top, but a disk skill only shadows a built-in
// one of the same name when that name is listed under [skills] override_builtin
// (config.toml, or `option skills.override-builtin <name>` in a pigorc). Any other
// collision is a stale copy — an older pigo installed its built-ins into the skills
// dir — so the built-in wins and the copy is reported as ignored.
func LoadSkills(noSkills bool) ([]*runtime.Skill, error) {
	skills, _, err := LoadSkillsDetail(noSkills)
	return skills, err
}

// LoadSkillsDetail is LoadSkills plus the on-disk copies it rejected because they
// collide with a built-in skill without being authorized to override it. The caller
// surfaces them (the configuration report and, via diag, debug output) so a stale
// copy is discoverable instead of silently inert.
func LoadSkillsDetail(noSkills bool) (skills, ignored []*runtime.Skill, err error) {
	if noSkills {
		return nil, nil, nil
	}
	// Publish the pigorc skill's generated configuration reference before any
	// skill is parsed, so it is readable at pigo://skills/pigorc/reference.md. It
	// is rendered from this binary's own config registries (options, provider and
	// agent definitions, hook events, environment variables, CLI flags), so the
	// shipped skill always describes the running build.
	refreshConfigReference()

	builtin, builtinErr := runtime.LoadBuiltinSkills()
	if builtinErr != nil {
		diag.Diagf("built-in skills: %v", builtinErr)
	}
	dir := SkillsDir()
	var disk []*runtime.Skill
	if dir != "" {
		var diskErr error
		disk, diskErr = runtime.LoadSkillsDir(dir)
		if diskErr != nil {
			// A malformed user skill is reported but does not hide the others.
			diag.Diagf("skills: %v", diskErr)
		}
	}
	merged, ignored := runtime.MergeSkills(builtin, disk, config.CurrentSkillOverrides())
	for _, s := range ignored {
		diag.Diagf("skill %q at %s is ignored: it would shadow the built-in skill of that name; "+
			"list %q under [skills] override_builtin (or `option skills.override-builtin %s` in a pigorc) to use your copy",
			s.Frontmatter.Name, s.Path, s.Frontmatter.Name, s.Frontmatter.Name)
	}
	return merged, ignored, nil
}

// refreshConfigReference regenerates the built-in pigorc skill's configuration
// reference and publishes it into the virtual tree. Failures are reported and
// never block startup: the skill stays readable without the reference.
func refreshConfigReference() {
	if err := config.PublishReference(config.ReferenceOptions{
		Version: config.CurrentVersion(),
		Flags:   config.CurrentFlagDocs(),
	}); err != nil {
		diag.Diagf("config reference: %v", err)
	}
}

// PluginsDir returns the directory external plugins are discovered from:
// $PIGO_HOME/plugins, or ~/.pigo/plugins by default. An empty string is returned
// when the home directory cannot be resolved and no override is set (Discover
// then treats it as "no plugins").
func PluginsDir() string {
	dir := os.Getenv("PIGO_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".pigo")
	}
	return filepath.Join(dir, "plugins")
}

// ConfigDir returns the directory pigo reads its global config layer from:
// $PIGO_HOME, or ~/.pigo by default. An empty string is returned when the home
// directory cannot be resolved and no override is set (the caller then treats
// the global layer as absent).
func ConfigDir() string {
	dir := os.Getenv("PIGO_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".pigo")
	}
	return dir
}

// ResolveThinkingLevel resolves the effective reasoning-effort level through the
// layered config chain (US-023): default < global < project < env < CLI flag.
// The global layer is $PIGO_HOME/config.json (or ~/.pigo/config.json); the
// project layer is ./.pigo/config.json in the working directory. A malformed
// layer file or an invalid resolved value is a hard error, surfaced to the
// caller for exit-code mapping. cliLevel is the raw --thinking-level flag ("" =
// unset, so lower layers show through).
func ResolveThinkingLevel(cliLevel string) (agentcore.ThinkingLevel, error) {
	def := runtime.DefaultConfigLayer()
	layers := []*runtime.ConfigLayer{&def}

	if dir := ConfigDir(); dir != "" {
		global, err := runtime.LoadConfigLayer(filepath.Join(dir, "config.json"))
		if err != nil {
			return "", err
		}
		layers = append(layers, global)
	}
	project, err := runtime.LoadConfigLayer(filepath.Join(".pigo", "config.json"))
	if err != nil {
		return "", err
	}
	layers = append(layers, project)

	env := runtime.EnvConfigLayer(os.Getenv)
	layers = append(layers, &env)

	if v := strings.TrimSpace(cliLevel); v != "" {
		cli := runtime.ConfigLayer{ThinkingLevel: &v}
		layers = append(layers, &cli)
	}

	cfg, err := runtime.ResolveConfig(layers...)
	if err != nil {
		return "", err
	}
	return cfg.ThinkingLevel, nil
}

// ResolveHookSet resolves the effective hook set through the same layered config
// chain as ResolveThinkingLevel (default < global < project < env), with one
// difference required by FR-14: the project layer (./.pigo/config.json under
// cwd) is only merged when the directory is trusted. An untrusted directory
// therefore contributes no hooks, so a checked-out repo cannot run arbitrary
// commands until the user trusts it. A malformed layer file is a hard error,
// surfaced to the caller. The returned set is empty (len 0) when no layer
// defines hooks, which InstallHooks treats as "no hooks" (FR-18).
func ResolveHookSet(cwd string, trusted bool) (hooks.HookSet, error) {
	def := runtime.DefaultConfigLayer()
	layers := []*runtime.ConfigLayer{&def}

	if dir := ConfigDir(); dir != "" {
		global, err := runtime.LoadConfigLayer(filepath.Join(dir, "config.json"))
		if err != nil {
			return nil, err
		}
		layers = append(layers, global)
	}
	if trusted {
		project, err := runtime.LoadConfigLayer(filepath.Join(cwd, ".pigo", "config.json"))
		if err != nil {
			return nil, err
		}
		layers = append(layers, project)
	}
	env := runtime.EnvConfigLayer(os.Getenv)
	layers = append(layers, &env)

	cfg, err := runtime.ResolveConfig(layers...)
	if err != nil {
		return nil, err
	}
	// The pigorc Bash config is the highest file tier and is evaluated once at
	// startup (cmd/pigo). Its hooks are appended last so they run after the JSON
	// layers, matching the precedence of its options; the loader already dropped
	// project-file hooks when the directory was not trusted.
	if pg := config.CurrentPigorc(); pg != nil {
		for event, matchers := range pg.HookSet() {
			if len(matchers) == 0 {
				continue
			}
			if cfg.Hooks == nil {
				cfg.Hooks = make(hooks.HookSet)
			}
			cfg.Hooks[event] = append(cfg.Hooks[event], matchers...)
		}
	}
	return cfg.Hooks, nil
}

// Trusted reports whether cwd is a trusted directory per the shared trust store
// ($PIGO_HOME/trust.json). It is the trust gate for the non-interactive drivers
// (headless / TUI / sub-agent) that have no live trust.Manager to consult, so
// ResolveHookSet can honor FR-14 uniformly. A missing or unreadable store is
// treated as untrusted (fail closed): a directory only runs project-layer hooks
// after the user has explicitly trusted it.
func Trusted(cwd string) bool {
	m, err := trust.NewManager(trust.DefaultPath())
	if err != nil || m == nil {
		return false
	}
	return m.IsTrusted(cwd)
}

// NewConfig builds the loop configuration shared by every driver: the provider
// stream, the dynamic API-key resolver, the tool registry, and the resolved
// auto-compaction plan. It is the single definition of "how a run is wired", so
// the REPL (streamRun) and the headless driver cannot drift apart.
//
// The compaction plan is resolved here rather than by the caller: the window, the
// input ceiling, the trigger ladder and the user's policy all come from one place
// (PlanCompaction), so a driver that builds its RunConfig by hand cannot silently
// run with a different (or missing) window than a driver that goes through here.
func NewConfig(model, providerName string, thinking agentcore.ThinkingLevel, prov provider.Provider, creds *provider.CredentialStore, reg *agenttool.ToolRegistry, reminders *runtime.ReminderRegistry, sched *agenttool.Schedule, jobs *runtime.SubAgentJobs, mcpMgr *mcp.Manager, opts ...Option) runtime.RunConfig {
	cfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:         model,
			Provider:      providerName,
			ThinkingLevel: thinking,
			Stream:        provider.StreamFnFromProvider(prov),
			GetAPIKey:     creds.GetAPIKey,
		},
		Batch: agenttool.BatchConfig{
			ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg},
		},
		Reminders: reminders,
	}
	AttachCompaction(&cfg, PlanCompaction(providerName, model, opts...))
	// Background sub-agent reports and due session-local reminders ride the
	// follow-up seam: when the run is about to settle, the loop delivers finished
	// job reports (waiting for the next completion while work is outstanding) and
	// queues each due reminder as a normal user turn. With neither configured the
	// seam stays unwired.
	if jobs != nil {
		cfg.ReserveFollowUpMessages = ReserveFollowUps(jobs, sched)
		AttachSubAgentOutcomes(&cfg, jobs)
	} else {
		cfg.GetFollowUpMessages = FollowUps(jobs, sched)
	}
	// Live MCP tool refresh: a server may change its tool list mid-run.
	AttachMCP(&cfg, mcpMgr)
	return cfg
}

// AttachMCP wires live MCP tool refresh onto cfg. An MCP server can announce a
// list_changed notification while a run is in progress; before each turn the loop
// then re-advertises the manager's current tool set (keeping every non-MCP tool the
// previous turn had) and the refreshed tools are registered for execution.
func AttachMCP(cfg *runtime.RunConfig, mgr *mcp.Manager) {
	if cfg == nil || mgr == nil {
		return
	}
	mgr.BindRegistry(cfg.Batch.ToolExecutorConfig.Registry)
	prev := cfg.PrepareNextTurn
	cfg.PrepareNextTurn = func(ctx context.Context, agentCtx *agentcore.AgentContext) *runtime.TurnUpdate {
		var upd *runtime.TurnUpdate
		if prev != nil {
			upd = prev(ctx, agentCtx)
		}
		if !mgr.Refresh(ctx) {
			return upd
		}
		// Rebuild the advertised list: whatever the turn would have used, minus the
		// old MCP tools, plus the manager's current ones.
		current := agentCtx.Tools
		if upd != nil && upd.Tools != nil {
			current = *upd.Tools
		}
		base := make([]agentcore.AgentTool, 0, len(current))
		for _, tool := range current {
			if !strings.HasPrefix(tool.Name(), mcp.ToolNamePrefix) {
				base = append(base, tool)
			}
		}
		tools := append(base, mgr.Tools()...)
		if upd == nil {
			upd = &runtime.TurnUpdate{}
		}
		upd.Tools = &tools
		return upd
	}
}

// FollowUps composes the run's follow-up providers: finished background sub-agent
// reports first, then due schedule reminders. It returns nil when neither is
// configured, so the loop pays nothing (the seam stays unset).
func FollowUps(jobs *runtime.SubAgentJobs, sched *agenttool.Schedule) func(ctx context.Context, agentCtx *agentcore.AgentContext) []agentcore.AgentMessage {
	switch {
	case jobs == nil && sched == nil:
		return nil
	case jobs == nil:
		return sched.FollowUpMessages
	case sched == nil:
		return jobs.FollowUpMessages
	}
	return func(ctx context.Context, agentCtx *agentcore.AgentContext) []agentcore.AgentMessage {
		if msgs := jobs.FollowUpMessages(ctx, agentCtx); len(msgs) > 0 {
			return msgs
		}
		return sched.FollowUpMessages(ctx, agentCtx)
	}
}

// ReserveFollowUps composes durable sub-agent outcome reservation with the
// session-local reminder seam. Sub-agent reports reserve leases first; due
// reminders become an unleased batch. It returns nil when neither is wired.
func ReserveFollowUps(jobs *runtime.SubAgentJobs, sched *agenttool.Schedule) func(ctx context.Context, agentCtx *agentcore.AgentContext) *runtime.DeliveryBatch {
	if jobs == nil {
		return nil
	}
	return func(ctx context.Context, agentCtx *agentcore.AgentContext) *runtime.DeliveryBatch {
		if b := jobs.ReserveFollowUpMessagesWait(ctx, agentCtx); b != nil {
			return b
		}
		if sched != nil {
			if msgs := sched.FollowUpMessages(ctx, agentCtx); len(msgs) > 0 {
				return &runtime.DeliveryBatch{Messages: msgs}
			}
		}
		return nil
	}
}

// AttachSubAgentOutcomes installs the out-of-band outcome ledger callbacks onto
// a RunConfig. Drivers call OnMessagesPersisted/OnMessagesPersistenceFailed at
// each persistence attempt after installing these callbacks.
func AttachSubAgentOutcomes(cfg *runtime.RunConfig, jobs *runtime.SubAgentJobs) {
	if cfg == nil || jobs == nil {
		return
	}
	prevAppend := cfg.OnToolResultsAppended
	cfg.OnToolResultsAppended = func(ctx context.Context, agentCtx *agentcore.AgentContext, results []agentcore.ToolResultMessage) {
		if prevAppend != nil {
			prevAppend(ctx, agentCtx, results)
		}
		jobs.OnToolResultsAppended(ctx, results)
	}
	prevDiscard := cfg.OnToolResultsDiscarded
	cfg.OnToolResultsDiscarded = func(ctx context.Context, results []agentcore.ToolResultMessage) {
		if prevDiscard != nil {
			prevDiscard(ctx, results)
		}
		jobs.OnToolResultsDiscarded(ctx, results)
	}
	prevExit := cfg.OnLoopExit
	cfg.OnLoopExit = func(ctx context.Context) {
		if prevExit != nil {
			prevExit(ctx)
		}
		jobs.OnLoopExit(ctx)
	}
	prevPersist := cfg.OnMessagesPersisted
	cfg.OnMessagesPersisted = func(ctx context.Context, msgs []agentcore.AgentMessage) {
		if prevPersist != nil {
			prevPersist(ctx, msgs)
		}
		jobs.OnMessagesPersisted(ctx, msgs)
	}
	prevFail := cfg.OnMessagesPersistenceFailed
	cfg.OnMessagesPersistenceFailed = func(ctx context.Context, msgs []agentcore.AgentMessage, err error) {
		if prevFail != nil {
			prevFail(ctx, msgs, err)
		}
		jobs.OnMessagesPersistenceFailed(ctx, msgs, err)
	}
}

// connectMCP is the MCP connection seam; tests replace it to avoid spawning
// processes while still exercising the tool-set assembly.
var connectMCP = mcp.Connect

// newSessionShell and openMemoryStore are the seams for the two resources the
// assembly creates that a test cannot otherwise observe being closed: the
// session shell and the persistent memory store. They default to the real
// constructors; a test replaces them to capture the handle and assert that the
// rollback closed it (a closed shell refuses to run — Fork().Run reports 130 —
// and a closed store's *sql.DB fails to Ping).
var (
	newSessionShell = config.NewSessionContext
	openMemoryStore = OpenMemoryStore
)

// mergeMCPServers layers session-scoped server definitions over the globally
// configured ones (spec-acp-osc §4.1, §4.4): a definition whose Name matches a
// global entry replaces it in place, a new Name is appended in the order given.
// The global slice is never written to — the result is a fresh slice — and an
// empty extra list yields a copy of the global one, so "no client servers" means
// "keep the global configuration" rather than "clear it".
//
// A replacement is recorded as a diagnostic: the operator's config.toml/pigorc
// entry is still there, it just does not apply to this session.
func mergeMCPServers(global, extra []mcp.ServerConfig) []mcp.ServerConfig {
	out := make([]mcp.ServerConfig, 0, len(global)+len(extra))
	out = append(out, global...)
	for _, sc := range extra {
		replaced := false
		for i := range out {
			if out[i].Name != sc.Name {
				continue
			}
			diag.Diagf("mcp server %q: the session's definition overrides the configured one", sc.Name)
			out[i] = sc
			replaced = true
			break
		}
		if !replaced {
			out = append(out, sc)
		}
	}
	return out
}
