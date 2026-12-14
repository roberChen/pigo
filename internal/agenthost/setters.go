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
// Each setter first checks the admission the state matrix gives it. They are not
// all the same rule, which is why there are two permits: a model or thinking
// change writes only the *desired* generation and takes effect on the next run,
// so it is allowed while a run is in flight (prompt and auto-compact both); the
// fetched catalog is also read by the run's own model picker and by Snapshot
// bookkeeping, so FetchModels needs the session to itself.

// permitConfigWrite is the admission for the setters that write only the desired
// generation (SetModel, SetThinking). A run in flight is allowed — the operator
// may retarget the next turn while the current one streams. A maintenance op, a
// report window or the sticky compaction gate still refuse: those own the
// configuration and the message list.
func (h *agentHost) permitConfigWrite() error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if h.closing {
		return ErrClosed
	}
	if h.maint != nil || h.reporting > 0 || h.gate.Active {
		return ErrBusy
	}
	return nil
}

// permitCatalogWrite is the stricter admission for FetchModels: a run in flight
// refuses too, because the fetch needs the session to itself (spec §4.3).
func (h *agentHost) permitCatalogWrite() error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	if h.closing {
		return ErrClosed
	}
	if h.run != nil || h.maint != nil || h.reporting > 0 || h.gate.Active {
		return ErrBusy
	}
	return nil
}

// SetModel switches the model (and the provider that serves it) for the next
// run, resolving the compaction plan for the new model in the same step.
func (h *agentHost) SetModel(ctx context.Context, id string) (SetResult, error) {
	if err := h.permitConfigWrite(); err != nil {
		return SetResult{}, err
	}
	live, baseline := h.commandLive()
	text := applyModelSwitch(live, id)
	h.commitCommandDeltaFrom(live, baseline)
	return SetResult{Snapshot: h.Snapshot(), Text: text}, nil
}

// SetThinking sets the reasoning-effort level for the next run.
func (h *agentHost) SetThinking(ctx context.Context, l agentcore.ThinkingLevel) (SetResult, error) {
	if err := h.permitConfigWrite(); err != nil {
		return SetResult{}, err
	}
	if l == "" {
		return SetResult{}, fmt.Errorf("agenthost: thinking level is empty")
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
func (h *agentHost) FetchModels(ctx context.Context) (FetchResult, error) {
	if err := h.permitCatalogWrite(); err != nil {
		return FetchResult{}, err
	}
	live, baseline := h.commandLive()
	text := fetchModelCatalog(live, h.creds)
	h.commitCommandDeltaFrom(live, baseline)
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
	if len(skills) == 0 {
		return ComposedPrompt{Prompt: prompt}, nil
	}
	h.stateMu.Lock()
	b := h.binding
	h.stateMu.Unlock()
	var available []*runtime.Skill
	if b != nil {
		available = b.skills
	}
	var out ComposedPrompt
	var body strings.Builder
	for _, sel := range skills {
		s := findSkill(available, sel.Name)
		if s == nil {
			out.Missing = append(out.Missing, sel.Name)
			continue
		}
		if len(out.Used) == 0 {
			body.WriteString("The user selected the following skills for this message. Follow their instructions.\n\n")
		}
		body.WriteString(`<skill name="` + escapeAttr(s.Frontmatter.Name) + `"`)
		if len(sel.Args) > 0 {
			body.WriteString(` args="` + escapeAttr(strings.Join(sel.Args, " ")) + `"`)
		}
		body.WriteString(">\n")
		body.WriteString(strings.TrimRight(s.ExpandArgs(sel.Args), "\n"))
		body.WriteString("\n</skill>\n\n")
		out.Used = append(out.Used, s.Frontmatter.Name)
	}
	if len(out.Used) == 0 {
		out.Prompt = prompt
		return out, nil
	}
	body.WriteString(prompt)
	out.Prompt = body.String()
	return out, nil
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
