package agenthost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/sessionshell"
	"github.com/roberChen/pigo/internal/trust"
)

// This file implements the host's command surface (spec-tui-host-split §4.3, §8
// P3 3a): building the slash registry, freezing its metadata as commandCatalog,
// answering Commands(), and running one Invoke.
//
// The split between catalog and execution is the point. Commands() and
// completion read a pure-value []CommandInfo frozen at assembly — no closure, no
// disk walk per keystroke. Invoke rebuilds a temporary registry per call, because
// the registry's built-in closures capture the *cli.LiveConfig they mutate
// (/model, /think, /models fetch); a cached registry would either pin a stale
// live config or share a mutable one across goroutines. The four late-installed
// commands (/mcp /jobs /sh /trust) are entries in the catalog too: leaving them
// out would silently shrink /help and completion, and a test that only walks
// Commands() could never notice.
//
// The catalog is built off stateMu (buildSlashRegistry walks template
// directories) and installed in the same critical section as the binding swap,
// so there is never a "new binding, old catalog" window.

// buildCommandSurface builds the slash registry for a configuration generation
// and freezes its metadata into the catalog. It does disk I/O and must be called
// with stateMu released.
func (h *agentHost) buildCommandSurface(tc *turnConfig, b *binding, shared sharedSnapshot) (*runtime.SlashRegistry, []CommandInfo) {
	live := liveFromTurn(tc)
	reg := h.buildCommandRegistry(live, b, shared)
	return reg, commandCatalogOf(reg)
}

// buildCommandRegistry assembles one temporary (or binding-bound) slash
// registry. The late-installed commands close over the frozen instances the
// assembly took from the binding — never over agentCtx.Tools, which the run
// goroutine rewrites.
func (h *agentHost) buildCommandRegistry(live *cli.LiveConfig, b *binding, shared sharedSnapshot) *runtime.SlashRegistry {
	var skills []*runtime.Skill
	if b != nil {
		skills = b.skills
	}
	reg, err := buildSlashRegistry(live, h.creds, skills, shared.plugins, promptTemplateSources{
		Settings:       h.spec.ConfigPrompts,
		CLI:            h.spec.CliPrompts,
		Disable:        h.spec.NoPromptTemplates,
		ProjectDir:     filepath.Join(h.cwd, ".pigo", "prompts"),
		ProjectTrusted: h.hooksTrusted(),
	})
	if err != nil {
		// A bad template is logged and skipped: the returned registry still has
		// the built-ins, and the failure must never abort an assembly.
		diag.Diagf("slash-commands: %v", err)
	}
	registerMCPCommand(reg, shared.mcp)
	registerJobsCommand(reg, shared.bashJobs, shared.jobs)
	registerShellCommand(reg, shared.shell)
	// The host owns session-scoped trust: /trust on|off persist the decision and
	// then clear the session grants and rebuild the hook layer + catalog, while
	// /trust once sets the current session's grant through the policy transition.
	trust.RegisterCommandWithHooks(reg, h.trust, h.cwd, &trust.CommandHooks{
		AfterDecision: h.ClearSessionGrants,
		Once:          h.trustOnce,
	})
	return reg
}

// commandCatalogOf projects a registry's commands into the pure-value catalog,
// with the tier and source labels pre-rendered so a front-end never touches a
// runtime enum.
func commandCatalogOf(reg *runtime.SlashRegistry) []CommandInfo {
	if reg == nil {
		return nil
	}
	list := reg.List()
	out := make([]CommandInfo, 0, len(list))
	for _, c := range list {
		out = append(out, CommandInfo{
			Name:         c.Name,
			ArgumentHint: c.ArgumentHint,
			Description:  c.Description,
			TierLabel:    c.Tier.String(),
			SourceLabel:  c.Source.String(),
		})
	}
	return out
}

// splitSlash splits an input line into the command name (without the leading
// slash) and its argument text. It mirrors ResolveOutcome's parse exactly: a
// line with no leading slash, an empty line or a whitespace-only line yields
// ("", ""), and the name is never case-folded (the registry is case-sensitive).
func splitSlash(line string) (name, rest string) {
	trimmed := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(trimmed, "/") {
		return "", ""
	}
	body := trimmed[1:]
	if i := strings.IndexAny(body, " \t"); i >= 0 {
		name = body[:i]
		rest = strings.TrimSpace(body[i+1:])
	} else {
		name = body
	}
	if strings.TrimSpace(name) == "" {
		return "", ""
	}
	return name, rest
}

// Invoke runs one slash command line. The catalog decides whether the name is
// known and whether it is a host command; execution happens either in the
// host's dispatch table (the commands whose work the host alone can do) or in a
// temporary registry rebuilt for this call.
//
// The line is split first — a line with no command name ("", "/", whitespace) is
// not a command at all and never reaches the gate — and then invokeGate decides
// admission in one critical section (spec §4.3): closing → ErrClosed for every
// command including the read-only ones, /sh in flight and a report window refuse
// writes, a maintenance op refuses everything, and the compaction states use
// their own allow-list. The gate runs before the catalog check and before the
// dispatch table so no closure can mutate `desired` on a line that would then be
// refused.
func (h *agentHost) Invoke(ctx context.Context, line string) (Outcome, error) {
	name, rest := splitSlash(line)
	if name == "" {
		return Outcome{}, ErrNotACommand
	}
	release, err := h.invokeGate(line)
	if err != nil {
		return Outcome{}, err
	}
	defer release()
	h.stateMu.Lock()
	known := false
	for _, c := range h.commandCatalog {
		if c.Name == name {
			known = true
			break
		}
	}
	b := h.binding
	h.stateMu.Unlock()
	if !known {
		return Outcome{}, ErrNotACommand
	}
	if out, ok, err := h.dispatchCommand(ctx, name, rest); ok {
		if err == nil && name == "trust" {
			// /trust changes the trust store: re-sample and publish, so the
			// snapshot's TrustInfo cannot lag behind the decision.
			h.refreshTrustInfo()
		}
		return out, err
	}
	live, baseline := h.commandLive()
	reg := h.buildCommandRegistry(live, b, h.sharedSnapshot())
	out, err := reg.ResolveOutcome(line)
	if err != nil || !out.Handled {
		return Outcome{}, ErrNotACommand
	}
	if out.Kind == runtime.SlashAction && replOnly[name] {
		return Outcome{}, ErrUnsupported
	}
	h.commitCommandDeltaFrom(live, baseline)
	if name == "trust" {
		h.refreshTrustInfo()
	}
	return Outcome{
		Text:   out.Message,
		Prompt: out.Prompt,
		Action: out.Kind == runtime.SlashAction,
	}, nil
}

// refreshTrustInfo re-samples the directory trust state and publishes it. The
// sample takes the trust manager's own lock, so it happens before stateMu: the
// two locks never nest, and a publish may not wait on a disk read.
func (h *agentHost) refreshTrustInfo() {
	info := sampleTrustInfo(h.trust, h.cwd)
	h.stateMu.Lock()
	h.trustInfo = info
	h.publishSnapshotLocked()
	h.stateMu.Unlock()
}

// commitCommandDeltaFrom merges the changes a slash command made to its private
// live config back into the desired generation, and publishes. It is a no-op
// when the command changed nothing the host tracks.
func (h *agentHost) commitCommandDeltaFrom(live, baseline *cli.LiveConfig) {
	if h.spec.CommandCommitBarrier != nil {
		h.spec.CommandCommitBarrier()
	}
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	next, changed := h.turnConfigFromLive(live, baseline, h.desired.Load())
	if !changed {
		return
	}
	h.desired.Store(next)
	h.publishSnapshotLocked()
}

// restPolicy says how a dispatch-table entry treats the text after the command
// name. It is part of the entry, not a separate check: "/models fetch" and
// "/models" are different commands as far as the host is concerned.
type restPolicy int

const (
	// restEmptyOnly matches when there is no argument; a non-empty rest is a
	// usage rejection that stays with the host (never falls back to the
	// registry, because the Host method takes no arguments).
	restEmptyOnly restPolicy = iota
	// restKeyword matches exactly one keyword argument.
	restKeyword
	// restExact matches one exact rest value.
	restExact
	// restNonEmpty matches any non-empty rest; an empty rest falls back to the
	// registry (the bare form is a front-end picker or a read-only listing).
	restNonEmpty
	// restAny always matches and passes the rest through untouched.
	restAny
)

// dispatchEntry is one row of the host's dispatch table.
type dispatchEntry struct {
	policy  restPolicy
	keyword string
	run     func(ctx context.Context, rest string) (Outcome, error)
}

// dispatchCommand looks name up in the host's dispatch table and, on a hit, runs
// it. ok=false means "not a host command, or this form of it belongs to the
// registry": the caller then resolves the line against the temporary registry.
// A usage rejection is a hit (ok=true with the usage text), so it never falls
// through to a registry closure that would ignore the argument.
func (h *agentHost) dispatchCommand(ctx context.Context, name, rest string) (Outcome, bool, error) {
	table := map[string]dispatchEntry{
		"status": {policy: restEmptyOnly, run: func(context.Context, string) (Outcome, error) {
			text, err := h.StatusReport()
			return Outcome{Text: text}, err
		}},
		"session": {policy: restEmptyOnly, run: func(context.Context, string) (Outcome, error) {
			text, err := h.SessionReport()
			return Outcome{Text: text}, err
		}},
		"memory": {policy: restEmptyOnly, run: func(context.Context, string) (Outcome, error) {
			text, err := h.MemoryReport()
			return Outcome{Text: text}, err
		}},
		"perf": {policy: restKeyword, keyword: "reset", run: func(_ context.Context, r string) (Outcome, error) {
			text, err := h.PerfReport(r == "reset")
			return Outcome{Text: text}, err
		}},
		"compact": {policy: restEmptyOnly, run: func(ctx context.Context, _ string) (Outcome, error) {
			res, err := h.Compact(ctx)
			if err != nil {
				return Outcome{}, err
			}
			return Outcome{Text: res.Summary, Compact: &res}, nil
		}},
		"rebuild": {policy: restEmptyOnly, run: func(ctx context.Context, _ string) (Outcome, error) {
			res, err := h.Rebuild(ctx)
			if err != nil {
				return Outcome{}, err
			}
			return Outcome{Text: res.Summary, Rebuild: &res}, nil
		}},
		"reload": {policy: restEmptyOnly, run: func(ctx context.Context, _ string) (Outcome, error) {
			res, err := h.Reload(ctx)
			if err != nil {
				return Outcome{}, err
			}
			return Outcome{Text: strings.Join(res.Summary, "\n"), Reload: &res}, nil
		}},
		"sh": {policy: restAny, run: func(ctx context.Context, r string) (Outcome, error) {
			res, err := h.runShell(ctx, r)
			if err != nil {
				return Outcome{}, err
			}
			return Outcome{Text: res.Text}, nil
		}},
		"mcp": {policy: restNonEmpty, run: func(ctx context.Context, r string) (Outcome, error) {
			return h.dispatchMCP(ctx, r)
		}},
		// "/models fetch" belongs to the host: it writes the desired catalog and
		// needs the exclusive guard. The registry closure cannot carry a ctx or an
		// error (its Action is func(string) string), so it could never answer
		// ErrBusy; only the host's FetchModels can. The bare /models form and
		// "fetch <extra>" fall back to the registry (restExact does not match).
		"models": {policy: restExact, keyword: "fetch", run: func(ctx context.Context, _ string) (Outcome, error) {
			res, err := h.FetchModels(ctx)
			if err != nil {
				return Outcome{}, err
			}
			return Outcome{Text: res.Text}, nil
		}},
	}
	e, ok := table[name]
	if !ok {
		return Outcome{}, false, nil
	}
	switch e.policy {
	case restEmptyOnly:
		if rest != "" {
			return Outcome{Action: true, Text: fmt.Sprintf("usage: /%s (takes no arguments)", name)}, true, nil
		}
	case restKeyword:
		if rest != "" && rest != e.keyword {
			return Outcome{Action: true, Text: fmt.Sprintf("usage: /%s [%s]", name, e.keyword)}, true, nil
		}
	case restExact:
		if rest != e.keyword {
			return Outcome{}, false, nil
		}
	case restNonEmpty:
		if rest == "" {
			return Outcome{}, false, nil
		}
	case restAny:
	}
	out, err := e.run(ctx, rest)
	if err == nil {
		// Everything the dispatch table owns is an action: it ran and produced a
		// message (or a structured result), never a prompt to submit.
		out.Action = true
	}
	return out, true, err
}

// dispatchMCP implements "/mcp <server> [on|off|toggle]" through h.SetMCP, so
// the state change publishes a fresh Snapshot (MCP status and tool list) instead
// of only mutating the manager behind the host's back. An unknown server or verb
// returns the same wording ApplyMCPCommand uses.
func (h *agentHost) dispatchMCP(ctx context.Context, rest string) (Outcome, error) {
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		// Bare "/mcp" is the front-end's picker; reaching here means nobody
		// intercepted it, so fall back to the registry's read-only listing.
		return Outcome{}, ErrNotACommand
	}
	name := fields[0]
	verb := "toggle"
	if len(fields) > 1 {
		verb = strings.ToLower(fields[1])
	}
	snap := h.Snapshot()
	found, active := false, false
	for _, st := range snap.MCP {
		if st.Name == name {
			found, active = true, st.Active
			break
		}
	}
	if !found {
		return Outcome{Text: fmt.Sprintf("mcp: unknown server %q\n%s", name, mcpListingFor(snap.MCP))}, nil
	}
	want := !active
	switch verb {
	case "on", "enable", "start":
		want = true
	case "off", "disable", "stop":
		want = false
	case "toggle":
	default:
		return Outcome{Text: fmt.Sprintf("mcp: unknown action %q (want on|off|toggle)", verb)}, nil
	}
	res, err := h.SetMCP(ctx, name, want)
	if err != nil {
		return Outcome{}, err
	}
	return Outcome{Text: res.Text}, nil
}

// runShell runs one command on the session shell through the host's own shell
// slot: it registers h.shell, so a closing host cancels it and the snapshot
// shows ShellBusy, and it owns the context, which the prompts closure could not
// give back.
func (h *agentHost) runShell(ctx context.Context, command string) (ShellResult, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return ShellResult{Text: "usage: /sh <command>"}, nil
	}
	sh := h.sharedSnapshot().shell
	if sh == nil {
		return ShellResult{Text: "/sh: this session has no shell (tools are disabled)"}, nil
	}
	h.stateMu.Lock()
	if h.closing {
		h.stateMu.Unlock()
		return ShellResult{}, ErrClosed
	}
	if h.shell != nil {
		h.stateMu.Unlock()
		return ShellResult{}, ErrBusy
	}
	opCtx, cancel := context.WithTimeout(context.Background(), shellCommandTimeout)
	as := &activeShell{cancel: cancel, done: make(chan struct{})}
	h.shell = as
	h.publishSnapshotLocked()
	h.stateMu.Unlock()

	var out bytes.Buffer
	code := sh.Run(opCtx, command, sessionshell.RunOptions{Stdout: &out, Stderr: &out})
	timedOut := errors.Is(opCtx.Err(), context.DeadlineExceeded)
	canceled := errors.Is(opCtx.Err(), context.Canceled)
	text := strings.TrimRight(out.String(), "\n")
	res := ShellResult{TimedOut: timedOut}
	switch {
	case timedOut:
		if text != "" {
			text += "\n"
		}
		res.Text = text + fmt.Sprintf("[timed out after %s; the command was stopped, and whatever it already did to the shell stands]", shellCommandTimeout)
	case canceled:
		// Close cancels the command's context; that is not a two-minute timeout,
		// and reporting one would send the operator looking for a command that is
		// still running when the host is simply shutting down.
		if text != "" {
			text += "\n"
		}
		res.Text = text + "[cancelled; the command was stopped, and whatever it already did to the shell stands]"
	case code == 0 && text == "":
		res.Text = "(no output)"
	case code == 0:
		res.Text = text
	default:
		if text != "" {
			text += "\n"
		}
		res.Text = text + fmt.Sprintf("[exit status %d]", code)
	}

	// Finish in the host's own order: clear the registration and publish, then
	// (outside the lock) close done, then resume the queue.
	h.stateMu.Lock()
	if h.shell == as {
		h.shell = nil
	}
	cancel()
	h.publishSnapshotLocked()
	h.stateMu.Unlock()
	if h.spec.ShellFinishBarrier != nil {
		h.spec.ShellFinishBarrier()
	}
	close(as.done)
	var changed bool
	if h.reloader != nil {
		changed = h.reloader.Changed()
	}
	h.stateMu.Lock()
	h.maybeResumeLocked(changed)
	h.stateMu.Unlock()
	return res, nil
}

// ListSessions lists the stored sessions, newest first, as the value DTO the
// picker renders. A limit <= 0 lists them all.
func (h *agentHost) ListSessions(ctx context.Context, limit int) ([]SessionSummary, error) {
	h.stateMu.Lock()
	store := h.store
	h.stateMu.Unlock()
	if store == nil {
		return nil, nil
	}
	sums, err := store.Summaries(limit)
	if err != nil {
		return nil, err
	}
	out := make([]SessionSummary, 0, len(sums))
	for _, s := range sums {
		out = append(out, SessionSummary{
			ID:        s.Header.ID,
			Cwd:       s.Header.Cwd,
			Model:     s.Header.Model,
			Preview:   s.Preview,
			UpdatedAt: s.Header.UpdatedAt,
		})
	}
	return out, nil
}

// SetMCP switches one configured server on or off. The three steps are fixed
// (spec §4.7): drive the manager off-lock, sample its statuses and tools
// off-lock, then take stateMu to store the status, realign the tool list and
// publish. Publishing without realigning would show "on, N tools" while the
// next request still carried the old tool set.
//
// The whole switch holds the maintenance slot (maintMCP), because connecting a
// server is a network or process wait that lasts as long as a command: without
// the slot an operator could legally start a run or a /reload while the manager
// is mid-dial, and the realign step would then rewrite agentCtx.Tools — the run
// goroutine's private copy — under it (§4.7). Holding the slot also makes the
// published Operation "mcp" for the duration and lets Close wait the switch out
// (its context derives from opCtx and is bounded by mcpDefaultTimeout).
func (h *agentHost) SetMCP(ctx context.Context, name string, on bool) (res SetResult, err error) {
	opCtx, fin, err := h.startMaint(maintMCP)
	if err != nil {
		return SetResult{}, err
	}
	// fin is idempotent: the success paths call it before returning, and this
	// deferred call covers every early return and a panic.
	defer func() { fin(false, err) }()

	mgr := h.sharedSnapshot().mcp
	if mgr == nil {
		fin(true, nil)
		return SetResult{Snapshot: h.Snapshot(), Text: "mcp: no MCP servers configured"}, nil
	}
	var text string
	if on {
		ectx, cancel := context.WithTimeout(opCtx, mcpDefaultTimeout)
		defer cancel()
		if err := mgr.Enable(ectx, name); err != nil {
			return SetResult{}, fmt.Errorf("mcp: %s failed to start: %w", name, err)
		}
		text = fmt.Sprintf("mcp: %s on; the next turn advertises its tools", name)
	} else {
		if err := mgr.Disable(name); err != nil {
			return SetResult{}, fmt.Errorf("mcp: %s failed to stop: %w", name, err)
		}
		text = fmt.Sprintf("mcp: %s off; its tools are no longer advertised", name)
	}
	statuses := sampleMCPStatus(mgr)
	tools := mgr.Tools()
	h.stateMu.Lock()
	h.mcpStatus = statuses
	if b := h.binding; b != nil {
		h.syncMCPToolsLocked(b, tools)
	}
	h.publishSnapshotLocked()
	h.stateMu.Unlock()
	// Settle the slot before taking the result's snapshot: fin clears h.maint,
	// publishes the final snapshot (Operation back to idle, with the new tool set
	// already in place) and, being a non-compaction maintenance op, resumes a
	// queued prompt. A snapshot read before fin would still say "mcp".
	fin(true, nil)
	return SetResult{Snapshot: h.Snapshot(), Text: text}, nil
}
