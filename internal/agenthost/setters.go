package agenthost

import (
	"context"
	"fmt"
	"strings"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/runtime"
)

// This file implements the host's configuration setters and the prompt composer
// (spec-tui-host-split §4.3 "配置", §4.4 "唯一构造顺序"): SetModel, SetThinking,
// FetchModels, ListModels and ComposePrompt.
//
// The setters all follow the same shape: they write the *desired* generation and
// publish, never the applied one. A setting changed mid-run therefore takes
// effect on the next run, which is the deliberate limit of this phase: the run in
// flight is already streaming against the configuration it started with.
//
// The setters do not share one admission rule, because the matrix gives them two
// different ones. A model or thinking change writes only the *desired*
// generation and takes effect on the next run, so it is allowed while a run is
// in flight (prompt and auto-compact both) — that is permitConfigWrite. The
// fetched catalog is a network wait that also rewrites the generation the run's
// model resolution reads, so FetchModels needs the session to itself and takes
// the maintenance slot (maintFetch) instead, exactly like /mcp does (maintMCP):
// the slot is what makes the operation visible as Operation "fetch", keeps a
// run or a reload out of the window, and is what Close waits for.

// permitConfigWrite is the admission for the setters that write only the desired
// generation (SetModel, SetThinking). A run in flight is allowed — the operator
// may retarget the next turn while the current one streams — and that includes
// the automatic compaction inside it: the gate auto-compaction raises travels
// with the run, and the run's own configuration is the applied generation, which
// a desired-only write never touches. Only the sticky gate with no run (between
// two manual attempts) refuses, which is the same rule invokeGate uses, so a
// /model typed mid-compaction and a picker selection cannot disagree.
//
// Deliberately NOT checked here: h.shell. §4.3's method matrix has no /sh
// column, and a desired-only write touches nothing a foreground shell owns — the
// /sh refusal for /model is the command surface's (invokeGate's commandWrites),
// not the setter's. The picker is a local UI action with no Invoke in between, so
// it may retarget the next run while a shell command runs; the next run starts
// after neither is in flight anyway (a run cannot start while /sh holds its slot).
// Between compaction attempts (gate active, no maint/run) the setter is allowed
// so an operator can explicitly repair provider/model configuration before the
// manual /compact retry; a manual attempt in flight (maint != nil) still refuses.
func (h *agentHost) permitConfigWrite() error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if h.closing {
		return ErrClosed
	}
	if h.maint != nil || h.reporting > 0 {
		return ErrBusy
	}
	return nil
}

// SetModel switches the model (and the provider that serves it) for the next
// run, resolving the compaction plan for the new model in the same step.
//
// A switch that cannot be resolved is an error, not just a failure sentence
// (spec-acp-osc §3.11 / §4.1): SetModel wraps ErrModelUnresolvable so a caller
// can tell "you asked for a model that does not exist" (invalid params) from a
// real internal failure, and the desired generation is left untouched. The
// /model <id> command keeps its sentence — it calls applyModelSwitch directly.
func (h *agentHost) SetModel(ctx context.Context, id string) (SetResult, error) {
	if err := h.permitConfigWrite(); err != nil {
		return SetResult{}, err
	}
	live, baseline := h.commandLive()
	text, err := applyModelSwitch(live, id)
	if err != nil {
		// Nothing is committed: applyModelSwitch leaves live untouched on a
		// failed resolution, so the desired generation (and the next run) still
		// uses the previous model.
		return SetResult{Snapshot: h.Snapshot(), Text: text}, err
	}
	h.commitCommandDeltaFrom(live, baseline)
	return SetResult{Snapshot: h.Snapshot(), Text: text}, nil
}

// SetThinking sets the reasoning-effort level for the next run.
//
// The level must be one of the seven agentcore.ThinkingLevel values (spec-acp-osc
// §3.11 / §4.1); anything else — including an empty value — is rejected with
// ErrInvalidThinking before the desired generation is touched. Whether a given
// provider honours the level is that provider's own encoding: there is no
// runtime per-model downgrade, and the host does not fake one.
func (h *agentHost) SetThinking(ctx context.Context, l agentcore.ThinkingLevel) (SetResult, error) {
	if err := h.permitConfigWrite(); err != nil {
		return SetResult{}, err
	}
	if _, ok := validThinkingLevel(string(l)); !ok {
		return SetResult{}, fmt.Errorf("%w: %q", ErrInvalidThinking, string(l))
	}
	live, baseline := h.commandLive()
	live.ThinkingLevel = l
	h.commitCommandDeltaFrom(live, baseline)
	return SetResult{
		Snapshot: h.Snapshot(),
		Text:     fmt.Sprintf("think level set to %s (applies to the next turn)", l),
	}, nil
}

// FetchModels refreshes the online model catalog from the live endpoint. It
// writes the desired generation's catalog, which is why a run or a compaction
// attempt (ErrBusy) must not be in flight while it happens.
//
// The fetch holds the maintenance slot (maintFetch) for the same reason /mcp
// does: the request is a network wait, and the catalog it writes is read by the
// run's model resolution. Without the slot a run could start mid-fetch and read
// `desired` while it is being replaced. Holding it also publishes Operation
// "fetch" for the duration and lets Close wait the fetch out: the operation is
// not cancellable (the request bounds itself at 15s), so the slot is waited for
// rather than dropped, exactly like a reload.
func (h *agentHost) FetchModels(ctx context.Context) (res FetchResult, err error) {
	_, fin, err := h.startMaint(maintFetch)
	if err != nil {
		return FetchResult{}, err
	}
	// fin is idempotent: the success path settles the slot below and this
	// deferred call covers every early return and a panic.
	defer func() { fin(false, err) }()

	live, baseline := h.commandLive()
	text := fetchModelCatalog(live, h.creds)
	h.commitCommandDeltaFrom(live, baseline)
	// Settle the slot before taking the result's snapshot, so the caller sees the
	// post-operation generation (Operation idle) rather than "fetch".
	fin(true, nil)
	return FetchResult{Models: liveChoices(live), Text: text}, nil
}

// ListModels returns the selectable model catalog: the fetched ids first, then
// every preset in catalog order. It is a read, so it needs no admission beyond
// the host existing; a closing host answers from the catalog it already has.
func (h *agentHost) ListModels(ctx context.Context) ([]ModelChoice, error) {
	return modelChoices(liveFromTurn(h.desired.Load())), nil
}

// ComposePrompt renders a prompt with the selected skills expanded inline. It is
// the host's only prompt constructor: Submit calls it before parsing content, so
// the skill blocks are always part of the text the model receives and the parts
// can never drift apart.
//
// The expansion mirrors /skill <name> <args>: a <skill name="…" args="…"> block
// carrying the skill's body with its template slots filled. A name that resolves
// to no skill is reported in Missing (a skill can disappear on a reload) and
// skipped; with nothing usable the prompt comes back unchanged.
func (h *agentHost) ComposePrompt(prompt string, skills []SkillSelection) (ComposedPrompt, error) {
	body, used, missing := h.renderSkillText(skills)
	if len(used) == 0 {
		return ComposedPrompt{Prompt: prompt, Missing: missing}, nil
	}
	return ComposedPrompt{Prompt: body + prompt, Used: used, Missing: missing}, nil
}

// renderSkillText renders the selected skills as the inline <skill> blocks the
// composed prompt and the structured-content path share. The body is empty when
// no skill resolved; the caller appends its own prompt text (or, for structured
// content, uses the body as a leading content block) and never parses it for
// image references.
func (h *agentHost) renderSkillText(skills []SkillSelection) (body string, used, missing []string) {
	if len(skills) == 0 {
		return "", nil, nil
	}
	h.stateMu.Lock()
	b := h.binding
	h.stateMu.Unlock()
	var available []*runtime.Skill
	if b != nil {
		available = b.skills
	}
	var sb strings.Builder
	for _, sel := range skills {
		s := findSkill(available, sel.Name)
		if s == nil {
			missing = append(missing, sel.Name)
			continue
		}
		if len(used) == 0 {
			sb.WriteString("The user selected the following skills for this message. Follow their instructions.\n\n")
		}
		sb.WriteString(`<skill name="` + escapeAttr(s.Frontmatter.Name) + `"`)
		if len(sel.Args) > 0 {
			sb.WriteString(` args="` + escapeAttr(strings.Join(sel.Args, " ")) + `"`)
		}
		sb.WriteString(">\n")
		sb.WriteString(strings.TrimRight(s.ExpandArgs(sel.Args), "\n"))
		sb.WriteString("\n</skill>\n\n")
		used = append(used, s.Frontmatter.Name)
	}
	if len(used) == 0 {
		return "", nil, missing
	}
	return sb.String(), used, missing
}

// escapeAttr escapes a value for a <skill args="…"> attribute so a quote or an
// angle bracket in an argument cannot break the block's framing.
func escapeAttr(s string) string {
	return strings.NewReplacer(
		"&", "&amp;",
		`"`, "&quot;",
		"<", "&lt;",
		">", "&gt;",
	).Replace(s)
}
