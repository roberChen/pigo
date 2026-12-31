// This file is the headless run driver: the print / stream-json run path
// (US-020) extracted from the CLI dispatch seam (#363). dispatch resolves the
// output mode and the run environment, then hands off to Run, which wires the
// session, prompt, thinking level, and provider credentials into a
// runtime.HeadlessConfig and executes one run. Plugin slash commands and output
// mode parsing live here because they are specific to the headless path.
package headless

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/cli/ui"
	"github.com/roberChen/pigo/internal/perf"
	"github.com/roberChen/pigo/internal/plugin"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
)

// RunParams carries the resolved inputs for one headless run. Mode and Env are
// resolved by the caller (dispatch) — Mode via ParseOutputMode, Env via
// run.SetupEnv — so their distinct exit codes stay at the call site; Run owns
// the rest of the run lifecycle.
type RunParams struct {
	Mode          runtime.HeadlessMode
	Env           run.Env
	Prompt        string
	Model         string
	APIKey        string
	ThinkingLevel string
	ResumeID      string
	// BaseURL and Protocol are the launch flags used to validate a resumed
	// session's recorded model; empty means the provider defaults.
	BaseURL  string
	Protocol string
}

// Run executes one headless run over p.Prompt, writing agent output to out and
// diagnostics to errOut, and returns a process exit code (0 = success). The run
// is backed by a session so its id appears in the first stream-json event and it
// can be resumed with --resume/--continue; a resumed session seeds its prior
// messages ahead of the new prompt.
func Run(ctx context.Context, p RunParams, out, errOut io.Writer) int {
	env := p.Env
	// Best-effort plugin slash-command support in headless mode: if the prompt is
	// a "/cmd ..." naming a plugin command, invoke it, print its notifications to
	// errOut, and use the returned prompt for this run (appending the raw args if
	// the command produced no prompt). Headless has no turn injection, so
	// appending the returned prompt is the accepted behavior. A non-plugin prompt
	// or unknown command is left untouched.
	headlessPrompt := resolveHeadlessPluginCommand(p.Prompt, env.Plugins, errOut)
	promptContent, err := ui.BuildUserContent(headlessPrompt)
	if err != nil {
		fmt.Fprintf(errOut, "pigo: %v\n", err)
		return 1
	}

	// Back the headless run with a session so its id appears in the first
	// stream-json event and the run can be resumed with --resume/--continue,
	// matching the interactive REPL and pi/Claude Code. A resumed session seeds
	// its prior messages ahead of the new prompt.
	priorMsgs, hs, err := openHeadlessSessionAt(p.ResumeID, p.Model, env.ProviderName, env.SysPrompt, p.BaseURL, p.Protocol)
	if err != nil {
		fmt.Fprintf(errOut, "pigo: %v\n", err)
		return 1
	}
	// A resumed session may have adopted its own recorded model/provider; use the
	// effective pair for the run when the assembled env matches it (the CLI path
	// already assembled env for the restored pair).
	model, providerName := p.Model, env.ProviderName
	prov := env.Provider
	if p.ResumeID != "" && hs.model != "" {
		model, providerName = hs.model, hs.provider
	}
	// A direct caller may have assembled env for the launch default while the
	// resumed session restored a different provider; rebuild the stream driver
	// for the restored pair (the CLI path already assembled env for it).
	if providerName != env.ProviderName || model != p.Model {
		if rp, rname, rerr := provider.ResolveProvider(model, p.BaseURL, p.Protocol, providerName, os.Getenv); rerr == nil && rp != nil {
			prov, providerName = rp, rname
		} else {
			// Could not build the restored pair here: keep the env's stream and
			// default pair rather than issuing a request on a mismatched wire.
			model, providerName, prov = p.Model, env.ProviderName, env.Provider
		}
	}
	// Record the resolved pair back onto the session state so a later persist
	// writes the real provider name (never the empty heuristic selector).
	hs.model, hs.provider = model, providerName
	messages := append(priorMsgs, agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: promptContent})
	agentCtx := &agentcore.AgentContext{
		SystemPrompt: hs.header.SystemPrompt,
		Messages:     messages,
		Tools:        env.Tools,
	}

	// Resolve the effective reasoning-effort level through the layered config
	// chain (default < global < project < env < --thinking-level flag).
	thinking, err := run.ResolveThinkingLevel(p.ThinkingLevel)
	if err != nil {
		fmt.Fprintf(errOut, "pigo: %v\n", err)
		return 2
	}

	// Resolve the API key by provider name from the environment (never logged).
	// An explicit --api-key overrides env/config for the resolved provider.
	creds := provider.NewCredentialStore(nil)
	creds.SetOverride(providerName, p.APIKey)
	// A headless run has one fixed model, so a snapshot is enough (unlike the
	// interactive drivers, where /model can switch mid-session). It keeps
	// read/view_image from returning an image block a text-only model's wire
	// would reject, and tells the model what the file was instead.
	run.AttachImageCapability(env.Tools, func() bool {
		return provider.ModelSupportsImages(providerName, model)
	})
	if env.SubAgentJobs != nil {
		defer env.SubAgentJobs.Shutdown()
	}
	runCfg := run.NewConfig(model, providerName, thinking, prov, creds, run.ToolRegistry(env.Tools), run.TodoReminders(env.Tools), env.Schedule, env.SubAgentJobs, env.MCP, run.WithShell(env.Shell), run.WithOverheadTokens(run.EstimateOverheadTokens(agentCtx.SystemPrompt, env.Tools)))
	runCfg.Notice = func(text string) { fmt.Fprintf(errOut, "pigo: warning: %s\n", text) }
	runCfg.SessionID = hs.header.ID
	// Route auto-compaction checkpoints to the shared memory root so a rebuild can
	// recover the pre-watermark prefix (no-op when memory is disabled → empty root).
	runCfg.MemoryRoot = run.MemoryRootFromTools(env.Tools)
	// Persist the live context before an automatic compaction summarizes it so the
	// current prompt is durable before it can be folded into a checkpoint; a
	// persistence failure aborts compaction without touching the context.
	runCfg.BeforeCompaction = func(ctx context.Context, _ agentcore.MessageList) (int, error) {
		if err := headlessPersistWithOutcomes(ctx, &hs, agentCtx, runCfg); err != nil {
			return 0, err
		}
		return hs.persisted, nil
	}
	// Mark the compacted flag on the LOOP goroutine right before the
	// CompactionEvent is emitted, so the next BeforeCompaction call (same
	// goroutine) and the end-of-run persist see it without a data race and even
	// when a carry-forward anchor keeps the message count unchanged.
	runCfg.OnHistoryCommit = headlessCompactionCommit(&hs)

	// Wire hooks uniformly with every other driver (#425): resolve the trust-gated
	// hook set, install the tool-execution + Stop seams, dispatch SessionStart, and
	// chain the SessionEnd/PreCompact observer onto the plugin event notifier. A
	// malformed hook layer is a config error (exit 2), matching thinking-level.
	source := "startup"
	if p.ResumeID != "" {
		source = "resume"
	}
	set, herr := run.ResolveHookSet(env.Cwd, run.Trusted(env.Cwd))
	if herr != nil {
		fmt.Fprintf(errOut, "pigo: %v\n", herr)
		return 2
	}
	hookDeps := run.HookDeps{SessionID: hs.header.ID, ProjectDir: env.Cwd, WarnLog: errOut, Shell: env.Shell}
	// Deliver agent lifecycle events to any subscribed plugin (US-017, #133).
	// NewEventNotifier returns nil when no plugin subscribes, so the base handler
	// stays nil in the common no-plugin case.
	var baseOnEvent func(agentcore.AgentEvent)
	if n := plugin.NewEventNotifier(env.Plugins, errOut); n != nil {
		baseOnEvent = n.Handle
	}
	d, onEvent := run.InstallDriverHooks(ctx, &runCfg, set, hookDeps, source, baseOnEvent)
	// UserPromptSubmit runs before the prompt is handed to the loop: a block aborts
	// the headless run non-zero; additionalContext is injected into this run only.
	if d != nil {
		if block, reason := run.DispatchUserPromptSubmit(ctx, d, &runCfg, hookDeps, headlessPrompt); block {
			fmt.Fprintf(errOut, "pigo: prompt blocked by hook: %s\n", reason)
			return 1
		}
	}

	cfg := runtime.HeadlessConfig{
		Mode: p.Mode,
		Out:  out,
		Run:  runCfg,
	}
	// Chain the existing observer for the external lifecycle callback.
	cfg.OnEvent = func(ev agentcore.AgentEvent) {
		if onEvent != nil {
			onEvent(ev)
		}
	}
	runErr := runtime.RunHeadless(ctx, agentCtx, cfg)
	// One perf report per run. In a machine mode the report never touches stdout:
	// it goes to diag (stderr only with PIGO_DEBUG=1) or to PIGO_PERF_LOG.
	perf.RunEnd(hs.header.ID)
	// Persist the run's messages regardless of run outcome so a partial run is
	// still resumable; a persistence failure is reported but does not mask a run
	// error.
	if perr := headlessPersistWithOutcomes(ctx, &hs, agentCtx, runCfg); perr != nil {
		fmt.Fprintf(errOut, "pigo: warning: could not persist session %s: %v\n", hs.header.ID, perr)
	}
	if runErr != nil {
		fmt.Fprintf(errOut, "pigo: %v\n", runErr)
		return 1
	}
	return 0
}

// resolveHeadlessPluginCommand gives the headless / print path best-effort
// support for plugin slash commands. When prompt is a "/cmd ..." naming a
// plugin command (from mgr.Commands()), it invokes the command, prints each
// returned notification to notifyOut, and returns the command's returned Prompt
// as the run's prompt. If the command returns no prompt, the raw argument text
// is used instead (so a bare "/cmd" with only notifications still runs
// something sensible rather than an empty prompt). Any other input — a
// non-command, an unknown command, or a call error — leaves prompt unchanged so
// the normal headless run proceeds. mgr may be nil (no plugins).
//
// Headless has no turn-injection loop, so "inject the returned prompt" degrades
// to "use the returned prompt for this run", which the acceptance criteria
// permit.
func resolveHeadlessPluginCommand(prompt string, mgr *plugin.Manager, notifyOut io.Writer) string {
	if mgr == nil || !strings.HasPrefix(strings.TrimLeft(prompt, " \t"), "/") {
		return prompt
	}
	trimmed := strings.TrimLeft(prompt, " \t")[1:]
	name := trimmed
	args := ""
	if i := strings.IndexAny(trimmed, " \t"); i >= 0 {
		name = trimmed[:i]
		args = strings.TrimSpace(trimmed[i+1:])
	}
	for _, pc := range mgr.Commands() {
		if pc.Spec.Name != name {
			continue
		}
		// Encode the raw arg text as a JSON string (never null), matching the
		// host's CommandCallParams.Args contract.
		raw, _ := json.Marshal(args)
		res, err := pc.Plugin.CallCommand(context.Background(), name, json.RawMessage(raw))
		if err != nil {
			fmt.Fprintf(notifyOut, "pigo: plugin command %q failed: %v\n", name, err)
			return prompt
		}
		for _, n := range res.Notifications {
			if n.Type != "" {
				fmt.Fprintf(notifyOut, "[%s] %s\n", n.Type, n.Message)
			} else {
				fmt.Fprintln(notifyOut, n.Message)
			}
		}
		if res.Prompt != "" {
			return res.Prompt
		}
		return args
	}
	return prompt
}

// ParseOutputMode maps the --output-format flag onto a HeadlessMode, erroring on
// an unknown value.
func ParseOutputMode(outputFmt string) (runtime.HeadlessMode, error) {
	switch outputFmt {
	case "text", "":
		return runtime.PrintMode, nil
	case "stream-json":
		return runtime.StreamJSONMode, nil
	default:
		return 0, fmt.Errorf("unknown --output-format %q (want text|stream-json)", outputFmt)
	}
}

// headlessPersistWithOutcomes persists the headless session and notifies the
// run's sub-agent outcome callbacks with the exact message slice written (or
// attempted). A compaction-path save writes the whole context; an incremental
// save writes only the tail past the previous cursor.
func headlessPersistWithOutcomes(ctx context.Context, hs *headlessSession, agentCtx *agentcore.AgentContext, runCfg runtime.RunConfig) error {
	before := hs.persisted
	compactionPath := hs.compacted || before > len(agentCtx.Messages)
	var msgs []agentcore.AgentMessage
	if compactionPath {
		msgs = append(msgs, agentCtx.Messages...)
	} else if before < len(agentCtx.Messages) {
		msgs = append(msgs, agentCtx.Messages[before:]...)
	}
	if len(msgs) == 0 {
		return nil
	}
	if sid := hs.header.ID; sid != "" {
		ctx = agentcore.WithSessionID(ctx, sid)
	}
	err := hs.persist(agentCtx)
	if err != nil {
		if runCfg.OnMessagesPersistenceFailed != nil {
			runCfg.OnMessagesPersistenceFailed(ctx, msgs, err)
		}
		return err
	}
	if runCfg.OnMessagesPersisted != nil {
		runCfg.OnMessagesPersisted(ctx, msgs)
	}
	return nil
}

// headlessBeforeCompaction returns the loop's BeforeCompaction callback for a
// headless run: it persists the live context through the session and returns how
// many leading messages are now on disk. A persistence failure aborts compaction
// without touching the context.
func headlessBeforeCompaction(hs *headlessSession, agentCtx *agentcore.AgentContext) func(context.Context, agentcore.MessageList) (int, error) {
	return func(_ context.Context, _ agentcore.MessageList) (int, error) {
		if err := hs.persist(agentCtx); err != nil {
			return 0, err
		}
		return hs.persisted, nil
	}
}

// headlessCompactionCommit returns the loop's OnHistoryCommit callback for a
// headless run: a successful compaction sets hs.compacted on the loop goroutine,
// so the next BeforeCompaction call and the end-of-run persist take the
// checkpoint path even when a carry-forward anchor keeps the length unchanged.
func headlessCompactionCommit(hs *headlessSession) func(agentcore.AgentEvent, agentcore.MessageList) {
	return func(ev agentcore.AgentEvent, _ agentcore.MessageList) {
		if ce, ok := ev.(agentcore.CompactionEvent); ok && ce.ErrorMessage == "" && !ce.Retrying && ce.SummarizedCount > 0 {
			hs.compacted = true
		}
	}
}
