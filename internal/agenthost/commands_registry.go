package agenthost

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/cli/ui"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/plugin"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
)

// This file is the host's copy of the slash-command registry assembly
// (spec-tui-host-split §8 P3 3a): the same built-ins, live-state commands,
// plugin commands, skill commands and prompt templates the front-ends use. It is
// a copy rather than a shared import because agenthost must not import
// cli/prompts (and cli/prompts must not import agenthost); the two copies evolve
// independently, which the spec accepts as the price of a one-way dependency.
//
// The names differ only in case: the exported entry points of cli/prompts are
// unexported here, because a front-end drives the host, never its internals.

// promptTemplateSources carries the prompt-template discovery sources that
// buildSlashRegistry loads beyond the global ~/.pigo/{commands,prompts} dirs.
// Settings is the config.toml `prompts` array (TierSettings); CLI is the
// --prompt-template flag list (TierCLI, wired in #339). Each entry is a file or
// directory (loaded non-recursively). Missing paths are warned and skipped.
type promptTemplateSources struct {
	Settings []string
	CLI      []string
	// Disable (--no-prompt-templates) turns off all prompt-template discovery
	// (global, project, settings, CLI); built-ins and skills are unaffected.
	Disable bool
	// ProjectDir is the project-local prompts dir (.pigo/prompts in the working
	// dir), loaded at the project tier only when ProjectTrusted is true.
	ProjectDir string
	// ProjectTrusted reports whether the working directory is trusted; project
	// templates load only then (mirrors pi: project prompts after the project is
	// trusted).
	ProjectTrusted bool
}

// loadPromptPaths loads prompt templates from each path (file or dir), skipping
// and warning on paths that don't exist or fail to read. It is tier-agnostic;
// the caller registers each result at the desired tier (AddSettings/AddCLI).
func loadPromptPaths(paths []string) []runtime.SlashCommand {
	var out []runtime.SlashCommand
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			diag.Diagf("prompts path %q not found, skipping", p)
			continue
		}
		var cmds []runtime.SlashCommand
		if info.IsDir() {
			cmds, err = runtime.LoadUserCommandsDir(p)
		} else {
			c, e := runtime.LoadPromptFile(p)
			if e != nil {
				err = e
			} else {
				cmds = []runtime.SlashCommand{c}
			}
		}
		if err != nil {
			diag.Diagf("prompts path %q: %v", p, err)
			continue
		}
		out = append(out, cmds...)
	}
	return out
}

// buildSlashRegistry assembles the slash-command registry: compile-time
// built-ins seeded by runtime.NewSlashRegistry, the live-state action commands
// (/model, /help) bound to live, the /skill control command, user
// declarative templates loaded from ~/.pigo/commands (or $PIGO_HOME/commands),
// and plugin-declared commands from the loaded Manager. Skills are deliberately
// NOT registered one command per skill any more: /skill is the single entry
// point (a multi-select picker in the TUI, "/skill <name>" in the REPL), which
// keeps the command surface and the autocomplete popup stable as the skill set
// grows. A missing directory is not an error. Names that collide with a built-in
// are shadowed (the built-in wins) and reported on stderr. mgr may be nil (no
// plugins loaded); creds may be nil, which disables "/models fetch" online
// discovery. /mcp is installed separately by registerMCPCommand, because only
// the front-end's assembly knows the connected manager.
func buildSlashRegistry(live *cli.LiveConfig, creds *provider.CredentialStore, skills []*runtime.Skill, mgr *plugin.Manager, srcs promptTemplateSources) (*runtime.SlashRegistry, error) {
	reg := runtime.NewSlashRegistry()
	registerLiveCommands(reg, live, creds)
	registerPluginCommands(reg, mgr)
	registerSkillCommands(reg, skills)
	// --no-prompt-templates disables all prompt-template discovery (global,
	// settings, CLI); built-in slash commands are unaffected.
	if !srcs.Disable {
		dir := os.Getenv("PIGO_HOME")
		if dir == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return reg, nil // built-ins only
			}
			dir = filepath.Join(home, ".pigo")
		}
		// Load user prompt templates from both the legacy ~/.pigo/commands and
		// the pi-aligned ~/.pigo/prompts (both non-recursive, global tier).
		// Loading commands first means a same-named template in prompts/
		// overrides the legacy one (last-write-wins within the global tier). A
		// missing directory is not an error (LoadUserCommandsDir returns nil,
		// nil for IsNotExist).
		for _, sub := range []string{"commands", "prompts"} {
			cmds, err := runtime.LoadUserCommandsDir(filepath.Join(dir, sub))
			if err != nil {
				return reg, err
			}
			for _, c := range cmds {
				reg.AddUser(c)
			}
		}
		// Settings-tier templates from the config.toml `prompts` array, then
		// CLI-tier templates from --prompt-template. Each entry is a file or
		// dir; missing paths are warned and skipped.
		for _, c := range loadPromptPaths(srcs.Settings) {
			reg.AddSettings(c)
		}
		for _, c := range loadPromptPaths(srcs.CLI) {
			reg.AddCLI(c)
		}
		// Project-tier templates from .pigo/prompts in the working directory,
		// loaded only when the project is trusted (mirrors pi). A missing dir is
		// not an error. Overrides global/settings/CLI (project tier is higher).
		if srcs.ProjectTrusted && srcs.ProjectDir != "" {
			cmds, err := runtime.LoadUserCommandsDir(srcs.ProjectDir)
			if err != nil {
				return reg, err
			}
			for _, c := range cmds {
				reg.AddProject(c)
			}
		}
	}
	if sh := reg.Shadowed(); len(sh) > 0 {
		parts := make([]string, len(sh))
		for i, e := range sh {
			parts[i] = e.String()
		}
		diag.Diagf("commands shadowed by higher-priority source (rename to use): %v", parts)
	}
	return reg, nil
}

// registerPluginCommands installs each plugin-declared slash command
// (Manager.Commands()) into the registry as a hybrid (Run) command. Invoking it
// RPCs the owning plugin (Plugin.CallCommand), returns the plugin's
// notifications as the outcome Message, and returns the plugin's Prompt to run
// as the next turn. Plugin commands are registered with AddPlugin so a same-named
// built-in still wins (existing precedence preserved) and a collision is
// reported as shadowed. mgr may be nil (no plugins), in which case this is a
// no-op.
//
// The args passed to CallCommand are the invocation's raw argument text encoded
// as a JSON string (json.RawMessage of a quoted string), never null: the host
// (node #263) expects a JSON string for a no-arg command, so a bare "/cmd"
// sends `""` rather than nil. Each command captures its own plugin and spec name
// (loop variables copied per-iteration).
func registerPluginCommands(reg *runtime.SlashRegistry, mgr *plugin.Manager) {
	if mgr == nil {
		return
	}
	for _, pc := range mgr.Commands() {
		pc := pc // capture per iteration
		reg.AddPlugin(runtime.SlashCommand{
			Name:        pc.Spec.Name,
			Description: pc.Spec.Description,
			Run: func(args string) (message, prompt string) {
				// Encode the raw arg text as a JSON string ("" for no args), matching
				// the host's CommandCallParams.Args contract (a JSON string, never
				// null). json.Marshal of a Go string always succeeds.
				raw, _ := json.Marshal(args)
				res, err := pc.Plugin.CallCommand(context.Background(), pc.Spec.Name, json.RawMessage(raw))
				if err != nil {
					return fmt.Sprintf("plugin command %q failed: %v", pc.Spec.Name, err), ""
				}
				return formatNotifications(res.Notifications), res.Prompt
			},
		})
	}
}

// formatNotifications renders a plugin command's notifications into a single
// block to surface to the user, one per line, prefixed by their type (when set)
// so severity is visible. Returns "" when there are none.
// fetchModelCatalog implements "/models fetch" (issue #566): query the live
// provider's endpoint for its real model catalog, cache the ids on live for
// /model switching, and summarize the result. Errors degrade gracefully — the
// static preset listing remains the source of truth for switching, and a failed
// fetch leaves a previously fetched catalog intact (a catalog that cannot be
// refreshed is still better than none).
//
// The endpoint is resolved the same way chat requests resolve it — flag or config
// base_url, then the provider's base-url env vars, then the registry default — via
// provider.ResolveBaseURL. Using live.BaseURL alone was a credential leak and a
// silent dead end: pointing a built-in provider at a corporate gateway with
// OPENAI_BASE_URL sends chat there, while discovery would have probed
// api.openai.com and shipped the gateway's key to it.
func fetchModelCatalog(live *cli.LiveConfig, creds *provider.CredentialStore) string {
	if creds == nil {
		return "models: fetch unavailable (no credential store); /models shows the static presets"
	}
	spec, ok := provider.LookupProviderSpec(live.ProviderName)
	if !ok {
		return fmt.Sprintf("models: fetch unavailable: unknown provider %q; /models shows the static presets", live.ProviderName)
	}
	baseURL := provider.ResolveBaseURL(spec, live.BaseURL, os.Getenv)
	protocol := live.Protocol
	if strings.TrimSpace(protocol) == "" {
		protocol = spec.Protocol
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ids, err := provider.FetchRemoteModels(ctx, baseURL, protocol, creds.GetAPIKey(ctx, live.ProviderName))
	if err != nil {
		return fmt.Sprintf("models: fetch failed: %v\nrun /models for the static presets", err)
	}
	live.FetchedModels = ids
	live.FetchedAt = time.Now()
	preview := ids
	if len(preview) > 8 {
		preview = ids[:8]
	}
	return fmt.Sprintf("models: fetched %d models from %s (%s):\n  %s\nswitch with /model <id>; run /models for the static presets",
		len(ids), strings.TrimRight(baseURL, "/"), live.ProviderName, strings.Join(preview, "\n  "))
}

// applyModelSwitch implements the /model action for both front-ends: with an
// empty argument it reports the current model; otherwise it resolves the given
// id to a provider, mutates live so the next turn uses it, and returns a status
// line. An interactive picker (the TUI's model chooser) and Host.SetModel call
// it, so a picker selection performs the exact same switch as typing
// "/model <id>", including the two special cases below.
//
// It returns (text, err) so the two audiences can be served from one switch
// (spec-acp-osc §4.1): the command surface prints text for either outcome
// (a failure sentence is still a sentence), while Host.SetModel turns a
// non-nil err — the id could not be resolved to a provider, or was empty — into
// ErrModelUnresolvable. On error live is left untouched.
func applyModelSwitch(live *cli.LiveConfig, args string) (string, error) {
	id := strings.TrimSpace(args)
	if id == "" {
		// An empty argument means "what is the current model?" for the command;
		// it is not a switch, so there is nothing to resolve. SetModel treats it
		// as an unresolvable id (see below) — reporting is not switching.
		return fmt.Sprintf("model: %s (provider: %s)\nimage input: %s\nrun /models to see presets, or /model <id> to switch",
			live.Model, live.ProviderName, imageSupportSummary(live.ProviderName, live.Model)), ErrModelUnresolvable
	}
	prevModel, prevProvider := live.Model, live.ProviderName
	// A bare provider name ("zai") selects that provider's default model
	// (issue #564): carry the canonical id into live.Model so the wire request
	// and status bar show a real model id.
	// An id from the fetched online catalog (issue #566) stays on the gateway
	// that served it: resolve with the live provider name explicit instead of
	// the heuristic chain, which could route a gateway-specific id to OpenRouter.
	if providerName := live.ProviderName; len(live.FetchedModels) > 0 && slices.Contains(live.FetchedModels, id) {
		prov, name, err := provider.ResolveProvider(id, live.BaseURL, live.Protocol, providerName, os.Getenv)
		if err != nil {
			return fmt.Sprintf("model: cannot switch to %q: %v", id, err), fmt.Errorf("%w: %q: %v", ErrModelUnresolvable, id, err)
		}
		live.Model = id
		live.ProviderName = name
		live.Provider = prov
		// The window, ladder and input ceiling belong to the model, so they are
		// re-resolved here rather than left at the previous model's values.
		live.RefreshCompaction()
		notifyHostModelChange(live, prevModel, prevProvider)
		return fmt.Sprintf("model switched to %s (provider: %s, from fetched catalog)\nimage input: %s",
			id, name, imageSupportSummary(name, id)), nil
	}
	model := provider.CanonicalizeModel(id)
	// A session whose endpoint the host fixed at startup (--base-url or
	// --protocol) keeps its provider: the switch changes the model id, not where
	// the request goes. Handing the id to the heuristic chain without the live
	// provider name sends it to OpenRouter — a different registry row, so a
	// different API-key env var and a different context-window figure for the
	// very same endpoint — which is the mis-route the fetched-catalog branch
	// above already refuses to make.
	pinned := ""
	if strings.TrimSpace(live.BaseURL) != "" || strings.TrimSpace(live.Protocol) != "" {
		pinned = live.ProviderName
	}
	prov, providerName, err := provider.ResolveProvider(model, live.BaseURL, live.Protocol, pinned, os.Getenv)
	if err != nil {
		return fmt.Sprintf("model: cannot switch to %q: %v", id, err), fmt.Errorf("%w: %q: %v", ErrModelUnresolvable, id, err)
	}
	live.Model = model
	live.ProviderName = providerName
	live.Provider = prov
	live.RefreshCompaction()
	notifyHostModelChange(live, prevModel, prevProvider)
	return fmt.Sprintf("model switched to %s (provider: %s)\nimage input: %s",
		model, providerName, imageSupportSummary(providerName, model)), nil
}

// notifyHostModelChange invokes live.OnModelChange only when the switch actually
// changed the active model or provider.
func notifyHostModelChange(live *cli.LiveConfig, prevModel, prevProvider string) {
	if live == nil || live.OnModelChange == nil {
		return
	}
	if live.Model != prevModel || !strings.EqualFold(live.ProviderName, prevProvider) {
		live.OnModelChange()
	}
}

// imageSupportSummary renders the active model's image capability for /model.
// The capability is declared per model and nowhere else (a provider table has no
// such field), so the line names the source: a built-in model is assumed
// vision-capable, a custom endpoint is text-only until its vision ids are
// declared, and a declaration wins either way.
func imageSupportSummary(providerName, model string) string {
	supported, source := provider.ImageSupport(providerName, model)
	if supported {
		return fmt.Sprintf("supported (%s)", source)
	}
	switch source {
	case provider.ImageSupportDeclared:
		return "not supported (declared text-only): view_image/read report the image as text"
	case provider.ImageSupportCustomDefault:
		return "not supported (custom endpoint default): declare the vision ids with " +
			"`model add <id> --provider <name> --supports-images`"
	default:
		return fmt.Sprintf("not supported (%s)", source)
	}
}

// modelChoices assembles the model catalog an interactive picker offers, from
// the same sources "/models" lists: the models fetched from the live endpoint
// (issue #566), then every preset provider's curated models in catalog order.
// The fetched ids lead because they are the real catalog of the endpoint the
// session is actually talking to; entries already present as presets are not
// repeated. Custom providers registered from config are included automatically
// because they append to the preset registry. Only provider names and model ids
// are carried — never credentials.
func modelChoices(live *cli.LiveConfig) []ModelChoice {
	var out []ModelChoice
	seen := make(map[string]bool)
	add := func(providerName, id, label string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		if label == "" {
			label = id
		}
		out = append(out, ModelChoice{Provider: providerName, ID: id, Label: label})
	}
	if live != nil {
		for _, id := range live.FetchedModels {
			add(live.ProviderName, id, id+"  (fetched)")
		}
		for _, pv := range provider.PresetProvidersSnapshot() {
			for _, m := range provider.PresetsByProvider(pv.Name) {
				label := m.ID
				if m.DisplayName != "" {
					label = m.DisplayName + "  ·  " + m.ID
				}
				add(m.Provider, m.ID, label)
			}
		}
	}
	return out
}

func formatNotifications(notes []plugin.CommandNotification) string {
	if len(notes) == 0 {
		return ""
	}
	var b strings.Builder
	for i, n := range notes {
		if i > 0 {
			b.WriteString("\n")
		}
		if n.Type != "" {
			b.WriteString("[")
			b.WriteString(n.Type)
			b.WriteString("] ")
		}
		b.WriteString(n.Message)
	}
	return b.String()
}

// registerLiveCommands installs the built-in action commands that need live
// runtime state. /model views or switches the active model; /help lists the
// available commands. These are instance built-ins (AddBuiltin) because their
// closures must capture live and the registry — state unreachable from an
// init()-time global registration. creds resolves the API key for "/models
// fetch" online discovery; it may be nil, which disables fetching (the static
// preset listing still works).
func registerLiveCommands(reg *runtime.SlashRegistry, live *cli.LiveConfig, creds *provider.CredentialStore) {
	reg.AddBuiltin(runtime.SlashCommand{
		Name:        "model",
		Description: "view or switch the active model: /model [model-id] (see /models for presets)",
		Action: func(args string) string {
			// The command always shows text: a failed switch prints its "cannot
			// switch" sentence, exactly as it always did (only Host.SetModel
			// turns the failure into ErrModelUnresolvable).
			text, _ := applyModelSwitch(live, args)
			return text
		},
	})
	reg.AddBuiltin(runtime.SlashCommand{
		Name:        "models",
		Description: "list preset providers and models you can switch to; /models fetch queries the live endpoint for its real catalog",
		Action: func(args string) string {
			if strings.TrimSpace(args) == "fetch" {
				return fetchModelCatalog(live, creds)
			}
			return presetListing(strings.TrimSpace(args), creds)
		},
	})
	// thinkAction views or switches the reasoning-effort level. It backs both
	// /think and its alias /effect, so the two commands share identical behavior.
	thinkAction := func(args string) string {
		lvl := strings.TrimSpace(args)
		if lvl == "" {
			cur := live.ThinkingLevel
			if cur == "" {
				cur = agentcore.ThinkingOff
			}
			return fmt.Sprintf("think: %s\nswitch with /think <off|minimal|low|medium|high|xhigh|max>", cur)
		}
		v, ok := validThinkingLevel(lvl)
		if !ok {
			return fmt.Sprintf("think: invalid level %q (want off|minimal|low|medium|high|xhigh|max)", lvl)
		}
		live.ThinkingLevel = v
		return fmt.Sprintf("think level set to %s (applies to the next turn)", v)
	}
	reg.AddBuiltin(runtime.SlashCommand{
		Name:         "think",
		ArgumentHint: "[off|minimal|low|medium|high|xhigh|max]",
		Description:  "view or switch the reasoning-effort level; takes effect on the next turn",
		Action:       thinkAction,
	})
	reg.AddBuiltin(runtime.SlashCommand{
		Name:         "effect",
		ArgumentHint: "[off|minimal|low|medium|high|xhigh|max]",
		Description:  "alias of /think: view or switch the reasoning-effort level",
		Action:       thinkAction,
	})
	reg.AddBuiltin(runtime.SlashCommand{
		Name:        "help",
		Description: "list available slash commands",
		Action: func(string) string {
			color := ui.Enabled()
			var b strings.Builder
			b.WriteString(ui.Colorize(color, ui.Bold, "available commands:"))
			for _, c := range reg.List() {
				b.WriteString("\n  ")
				b.WriteString(ui.Colorize(color, ui.Cyan, "/"+c.Name))
				rest := ""
				if c.ArgumentHint != "" {
					rest += " " + c.ArgumentHint
				}
				if c.Description != "" {
					rest += " - " + c.Description
				}
				rest += " (source: " + c.Tier.String() + ")"
				b.WriteString(ui.Colorize(color, ui.Dim, rest))
			}
			return b.String()
		},
	})
	// /exit, /quit, /compact, /reload, /new, /fork, /clone, /tree, /rewind,
	// /export, /import, /resume, /copy, /session, /status and /perf are intercepted by the front-end
	// before slash resolution (they must return from the loop, run an agent stream,
	// read/swap the active session/leaf, reload the configuration, or list and load
	// another stored session — none of which an Action closure can do). They are
	// registered here only so /help lists them; their Action is never reached.
	for _, c := range []struct{ name, desc string }{
		{"exit", "exit the REPL"},
		{"quit", "exit the REPL"},
		{"compact", "summarize and compact the conversation context now"},
		{"reload", "re-read the config files (pigorc, config.toml, hooks) and apply them now"},
		{"fork", "branch from a historical message into a new session: /fork [n]"},
		{"clone", "duplicate the current session into an independent branch"},
		{"tree", "show the session branch tree; switch active branch: /tree [n]"},
		{"rewind", "roll back an earlier turn with its files: /rewind [n]; or one tool call's output: /rewind tool [n]"},
		{"export", "export the session to a file: /export [path.jsonl|path.html]"},
		{"import", "import a JSONL export as a new session: /import <path.jsonl>"},
		{"resume", "list stored sessions and load one: /resume [n|id]"},
		{"new", "start a new empty session (the current one is kept on disk)"},
		{"copy", "copy the most recent assistant reply to the clipboard"},
		{"session", "show session stats: messages, tokens, model, compactions"},
		{"status", "show session status: runtime config, context, telemetry, credentials, environment"},
		{"perf", "show stage timings: provider streaming, TUI rendering, context estimation; /perf reset clears them"},
		{"goal", "run autonomously toward a goal: /goal [--tokens N] <objective> | pause | resume | clear"},
		{"btw", "ask a quick side question without touching the main conversation: /btw <question> (bare /btw reopens the last one)"},
		{"dream", "consolidate memory now (dedupe, merge, prune, distill); /dream --dry-run previews without writing"},
	} {
		reg.AddBuiltin(runtime.SlashCommand{
			Name:        c.name,
			Description: c.desc,
			Action:      func(string) string { return "" },
		})
	}
}

// validThinkingLevel reports whether s is one of the known reasoning-effort
// levels and returns the typed value. It mirrors the enum in agentcore so a
// /think argument can be validated without importing the config layer.
func validThinkingLevel(s string) (agentcore.ThinkingLevel, bool) {
	switch agentcore.ThinkingLevel(s) {
	case agentcore.ThinkingOff, agentcore.ThinkingMinimal, agentcore.ThinkingLow,
		agentcore.ThinkingMedium, agentcore.ThinkingHigh, agentcore.ThinkingXHigh, agentcore.ThinkingMax:
		return agentcore.ThinkingLevel(s), true
	default:
		return "", false
	}
}

// presetListing renders the preset provider/model catalog for /models. With an
// argument it filters to a single provider (e.g. "/models nvidia"). Providers
// are grouped and shown with the env var their API key is read from (referenced
// by name only, never a value). The output guides the user to `/model <id>`.
func presetListing(filter string, creds ...*provider.CredentialStore) string {
	var store *provider.CredentialStore
	if len(creds) > 0 {
		store = creds[0]
	}
	var b strings.Builder
	b.WriteString("preset providers & models (switch with /model <id>):")
	shown, usable := 0, 0
	for _, pv := range provider.PresetProvidersSnapshot() {
		if filter != "" && !strings.EqualFold(filter, pv.Name) {
			continue
		}
		models := provider.PresetsByProvider(pv.Name)
		if len(models) == 0 {
			continue
		}
		shown++
		hasKey := store == nil || store.HasCredential(context.Background(), pv.Name)
		if hasKey {
			usable++
		}
		b.WriteString("\n\n")
		if store != nil {
			// A mark on the group header is what turns a 150-line catalog into a
			// usable one: the preset table lists every gateway pigo knows, while
			// only the ones with a credential can actually serve a request. Without
			// the mark the only way to tell is to try one and read the error.
			if hasKey {
				b.WriteString(ui.Colorize(ui.Enabled(), ui.Green, "✓ "))
			} else {
				b.WriteString(ui.Colorize(ui.Enabled(), ui.Dim, "· "))
			}
		}
		b.WriteString(pv.Name)
		if pv.EnvVar != "" {
			b.WriteString(" (API key: $")
			b.WriteString(pv.EnvVar)
			b.WriteString(")")
			if store != nil && !hasKey {
				b.WriteString(" — ")
				b.WriteString(ui.Colorize(ui.Enabled(), ui.Yellow, "not set"))
			}
		} else {
			b.WriteString(" (local, no API key)")
		}
		for _, m := range models {
			b.WriteString("\n  ")
			b.WriteString(m.ID)
			if m.DisplayName != "" {
				b.WriteString("  — ")
				b.WriteString(m.DisplayName)
			}
			// Image support is per model, so it belongs on the line that names the
			// model. Only a text-only id is marked: marking every vision-capable
			// one would add noise to a list where that is the norm.
			if ok, _ := provider.ImageSupport(m.Provider, m.ID); !ok {
				b.WriteString("  [text only]")
			}
		}
	}
	if shown == 0 {
		if filter != "" {
			return fmt.Sprintf("no preset provider named %q (try openrouter, nvidia, or ollama)", filter)
		}
		return "no presets configured"
	}
	if store != nil {
		// The caption says what the marks mean and how many gateways are ready, so
		// the reader does not have to scroll back to the legend per group.
		b.WriteString(fmt.Sprintf("\n\n✓ = a credential is configured (%d/%d providers); · = none, a call would fail", usable, shown))
	}
	return b.String()
}
