// This file implements the result-value conversions (spec-host-standard-
// interface §4.3, §4.9.12): Outcome, CloseResult, CancelResult, SubmitResult
// and the small projections (commands, model choices, session summaries, skills,
// composed prompts, queued prompts).
package hostconvert

import (
	"encoding/json"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostwire"
)

// OutcomeInput carries the conversion options for one session.invoke outcome.
type OutcomeInput struct {
	// MaxDetailsBytes bounds a compaction event's Details; <= 0 uses
	// hostapi.MaxDetailsBytes.
	MaxDetailsBytes int
	// MaxViewBytes bounds the serialized ReloadResult.View. Zero uses
	// hostapi.DefaultMaxFrameBytes. When the view exceeds it, the view is
	// omitted and viewOmitted is set so the client refetches with
	// session.history/session.view (§4.9.9).
	MaxViewBytes int
	// View converts a ReloadResult's SessionView. The manager supplies a
	// closure that fills the sub-agent projection, the resume hint and the
	// session metadata; nil falls back to a bare conversion.
	View func(agenthost.SessionView) hostapi.WireSessionView
}

// ToWireOutcome projects an Invoke outcome onto the wire (§4.9.12). Text is
// always present; the structured results are the ones the command produced.
func ToWireOutcome(in OutcomeInput, o agenthost.Outcome) hostapi.WireOutcome {
	out := hostapi.WireOutcome{
		Text:   o.Text,
		Prompt: o.Prompt,
		Action: o.Action,
	}
	if o.Compact != nil {
		out.Compact = toWireCompactResult(in, *o.Compact)
	}
	if o.Rebuild != nil {
		out.Rebuild = &hostapi.WireRebuildResult{Summary: o.Rebuild.Summary, Body: o.Rebuild.Body}
	}
	if o.Reload != nil {
		out.Reload = toWireReloadResult(in, *o.Reload)
	}
	return out
}

// toWireCompactResult projects a compaction result.
func toWireCompactResult(in OutcomeInput, r agenthost.CompactResult) *hostapi.WireCompactResult {
	out := &hostapi.WireCompactResult{
		Applied:     r.Applied,
		NoOp:        r.NoOp,
		Summary:     r.Summary,
		Event:       ToWireCompactEventField(r),
		SaveWarning: ToWireSaveWarning(r.SaveWarning),
	}
	return out
}

// toWireReloadResult projects a reload result, omitting the view when it does
// not fit the configured budget (§4.9.9).
func toWireReloadResult(in OutcomeInput, r agenthost.ReloadResult) *hostapi.WireReloadResult {
	out := &hostapi.WireReloadResult{
		Summary: cloneStrings(r.Summary),
		Skills:  make([]hostapi.WireSkillInfo, 0, len(r.Skills)),
		Removed: cloneStrings(r.Removed),
	}
	for _, sk := range r.Skills {
		out.Skills = append(out.Skills, ToWireSkillInfo(sk))
	}
	convert := in.View
	if convert == nil {
		convert = func(v agenthost.SessionView) hostapi.WireSessionView {
			return ToWireSessionView(ViewInput{
				SnapshotInput: SnapshotInput{MaxDetailsBytes: in.MaxDetailsBytes},
				View:          v,
			})
		}
	}
	view := convert(r.View)
	limit := in.MaxViewBytes
	if limit <= 0 {
		limit = hostapi.DefaultMaxFrameBytes
	}
	if size, err := json.Marshal(view); err == nil && len(size) > limit {
		out.ViewOmitted = true
		return out
	}
	out.View = &view
	return out
}

// ToWireCloseResult projects the host's close outcome (§4.3, §6.4). ok mirrors
// CloseResult.Closed; saveWarning prefers PersistErr over SaveWarning, because
// the finalizer's own write is the newer failure when both exist.
func ToWireCloseResult(r agenthost.CloseResult) hostapi.WireCloseResult {
	out := hostapi.WireCloseResult{
		OK:         r.Closed,
		ResumeHint: r.ResumeHint,
	}
	switch {
	case r.PersistErr != nil:
		out.SaveWarning = ToWireSaveWarning(r.PersistErr)
	case r.SaveWarning != nil:
		out.SaveWarning = ToWireSaveWarning(r.SaveWarning)
	}
	return out
}

// ToWireCancelResult projects the host's cancel outcome (§4.3). Operation is
// omitted when nothing was active.
func ToWireCancelResult(r agenthost.CancelResult) hostapi.WireCancelResult {
	return hostapi.WireCancelResult{
		Cancelled: r.Stopped,
		Running:   r.Running,
		Operation: r.Operation,
		RunID:     r.RunID,
	}
}

// ToWireSubmitResult projects a Submit result (§4.3). The second result is
// false for SubmitRefused, which is an internal "nothing happened" signal that
// must never appear on the wire: the caller maps it to ERR_BUSY or ERR_CLOSED
// (§4.10).
func ToWireSubmitResult(r agenthost.SubmitResult) (hostapi.WireSubmitResult, bool) {
	switch r.State {
	case agenthost.SubmitStarted:
		return hostapi.WireSubmitResult{State: hostapi.SubmitStateStarted, RunID: r.RunID}, true
	case agenthost.SubmitQueued:
		return hostapi.WireSubmitResult{State: hostapi.SubmitStateQueued, QueueID: r.QueueID}, true
	case agenthost.SubmitAwaitingReload:
		return hostapi.WireSubmitResult{State: hostapi.SubmitStateAwaitingReload}, true
	default:
		return hostapi.WireSubmitResult{}, false
	}
}

// FromWireSubmitResult rebuilds a session.prompt result from the wire (§4.3,
// §4.10). The wire state string is the stable SubmitState name; an unknown or
// empty value rebuilds as SubmitRefused, which is the internal "nothing
// happened" state a caller must never mistake for a started run.
func FromWireSubmitResult(w hostapi.WireSubmitResult) agenthost.SubmitResult {
	out := agenthost.SubmitResult{RunID: w.RunID, QueueID: w.QueueID}
	switch w.State {
	case hostapi.SubmitStateStarted:
		out.State = agenthost.SubmitStarted
	case hostapi.SubmitStateQueued:
		out.State = agenthost.SubmitQueued
	case hostapi.SubmitStateAwaitingReload:
		out.State = agenthost.SubmitAwaitingReload
	default:
		out.State = agenthost.SubmitRefused
	}
	return out
}

// ToWireCommands projects the slash-command catalog. The result is never nil.
func ToWireCommands(list []agenthost.CommandInfo) []hostapi.WireCommandInfo {
	out := make([]hostapi.WireCommandInfo, 0, len(list))
	for _, c := range list {
		out = append(out, hostapi.WireCommandInfo{
			Name:         c.Name,
			ArgumentHint: c.ArgumentHint,
			Description:  c.Description,
			TierLabel:    c.TierLabel,
			SourceLabel:  c.SourceLabel,
			TUIOnly:      c.TUIOnly,
		})
	}
	return out
}

// ToWireModelChoice projects one selectable model.
func ToWireModelChoice(c agenthost.ModelChoice) hostapi.WireModelChoice {
	return hostapi.WireModelChoice{Provider: c.Provider, ID: c.ID, Label: c.Label}
}

// ToWireModelChoices projects a model catalog. The result is never nil.
func ToWireModelChoices(list []agenthost.ModelChoice) []hostapi.WireModelChoice {
	out := make([]hostapi.WireModelChoice, 0, len(list))
	for _, c := range list {
		out = append(out, ToWireModelChoice(c))
	}
	return out
}

// ToWireSessionSummary projects one session.list row (§4.3). updatedAt is
// normalized to UTC like every other wire time (§4.9.2).
func ToWireSessionSummary(s agenthost.SessionSummary) hostapi.WireSessionSummary {
	return hostapi.WireSessionSummary{
		ID:        s.ID,
		Cwd:       s.Cwd,
		Model:     s.Model,
		Preview:   s.Preview,
		UpdatedAt: s.UpdatedAt.UTC(),
	}
}

// ToWireSkillRef projects the lightweight skill reference (no body).
func ToWireSkillRef(s agenthost.SkillRef) hostapi.WireSkillRef {
	return hostapi.WireSkillRef{
		Name:                   s.Name,
		Description:            s.Description,
		Builtin:                s.Builtin,
		DisableModelInvocation: s.DisableModelInvocation,
		Hint:                   s.Hint,
	}
}

// ToWireSkillInfo projects a full skill value for session.skillDetail
// (§4.9.7). Each parameter's placeholder is pre-rendered through Syntax(), so
// the wire type carries no method.
func ToWireSkillInfo(s agenthost.SkillInfo) hostapi.WireSkillInfo {
	params := make([]hostapi.WireSkillParam, 0, len(s.Params))
	for _, p := range s.Params {
		params = append(params, hostapi.WireSkillParam{
			Index:       p.Index,
			Rest:        p.Rest,
			Default:     p.Default,
			Placeholder: p.Syntax(),
		})
	}
	return hostapi.WireSkillInfo{
		Name:                   s.Name,
		Description:            s.Description,
		Builtin:                s.Builtin,
		DisableModelInvocation: s.DisableModelInvocation,
		Hint:                   s.Hint,
		Body:                   s.Body,
		Params:                 params,
	}
}

// ToWireComposedPrompt projects a composed prompt. Used and Missing are never
// nil.
func ToWireComposedPrompt(c agenthost.ComposedPrompt) hostapi.WireComposedPrompt {
	return hostapi.WireComposedPrompt{
		Prompt:  c.Prompt,
		Used:    cloneStrings(c.Used),
		Missing: cloneStrings(c.Missing),
	}
}

// ToWireQueuedPrompt projects one pending prompt (§4.4). Content is always a
// non-nil list so an empty content serializes as [].
func ToWireQueuedPrompt(q agenthost.QueuedPrompt) hostapi.WireQueuedPrompt {
	return hostapi.WireQueuedPrompt{
		ID:      q.ID,
		Text:    q.Text,
		Display: q.Display,
		Content: hostwire.ToWireContentList(q.Content),
	}
}

// ---------- Decoding ----------

// FromWireOutcome rebuilds an Invoke outcome from the wire (§4.9.12).
func FromWireOutcome(w hostapi.WireOutcome) (agenthost.Outcome, error) {
	out := agenthost.Outcome{
		Text:   w.Text,
		Prompt: w.Prompt,
		Action: w.Action,
	}
	if w.Compact != nil {
		res, err := fromWireCompactResult(*w.Compact)
		if err != nil {
			return agenthost.Outcome{}, err
		}
		out.Compact = &res
	}
	if w.Rebuild != nil {
		out.Rebuild = &agenthost.RebuildResult{Summary: w.Rebuild.Summary, Body: w.Rebuild.Body}
	}
	if w.Reload != nil {
		res, err := fromWireReloadResult(*w.Reload)
		if err != nil {
			return agenthost.Outcome{}, err
		}
		out.Reload = &res
	}
	return out, nil
}

// fromWireCompactResult rebuilds a compaction result.
func fromWireCompactResult(w hostapi.WireCompactResult) (agenthost.CompactResult, error) {
	out := agenthost.CompactResult{
		Applied:     w.Applied,
		NoOp:        w.NoOp,
		Summary:     w.Summary,
		SaveWarning: w.SaveWarning,
	}
	if w.Event != nil {
		// The event is an agentcore value hostconvert must not name; the JSON
		// round trip and the destination pointer recover it without the import.
		setFromJSON(&out.Event, *w.Event)
	}
	return out, nil
}

// FromWireCompactResult rebuilds a session.compact result (§4.3, §4.9.12). It
// is the exported form of the decoder FromWireOutcome uses, so a remote client
// adapter (internal/hostremote) rebuilding the same value for its own Compact
// method produces exactly the outcome a /compact through session.invoke would.
func FromWireCompactResult(w hostapi.WireCompactResult) (agenthost.CompactResult, error) {
	return fromWireCompactResult(w)
}

// FromWireRebuildResult rebuilds a session.rebuild result (§4.3).
func FromWireRebuildResult(w hostapi.WireRebuildResult) agenthost.RebuildResult {
	return agenthost.RebuildResult{Summary: w.Summary, Body: w.Body}
}

// setFromJSON fills *dst with a new value decoded from src. The type argument
// is inferred from the destination pointer.
func setFromJSON[T any](dst **T, src any) {
	var v T
	decodeJSONInto(&v, src)
	*dst = &v
}

// fromWireReloadResult rebuilds a reload result.
func fromWireReloadResult(w hostapi.WireReloadResult) (agenthost.ReloadResult, error) {
	out := agenthost.ReloadResult{
		Summary: cloneStrings(w.Summary),
		Removed: cloneStrings(w.Removed),
		Skills:  make([]agenthost.SkillInfo, 0, len(w.Skills)),
	}
	for _, sk := range w.Skills {
		out.Skills = append(out.Skills, FromWireSkillInfo(sk))
	}
	if w.View != nil {
		dec, err := FromWireSessionView(*w.View)
		if err != nil {
			return agenthost.ReloadResult{}, err
		}
		out.View = dec.View
	}
	return out, nil
}

// FromWireReloadResult rebuilds a session.reload result (§4.3, §4.9.9). A
// result whose view was omitted (viewOmitted) rebuilds with an empty view, which
// is the documented signal for the caller to refetch with session.view or
// session.history.
func FromWireReloadResult(w hostapi.WireReloadResult) (agenthost.ReloadResult, error) {
	return fromWireReloadResult(w)
}

// FromWireCloseResult rebuilds a close outcome from the wire. The wire
// saveWarning is a single error; it becomes both PersistErr and SaveWarning so
// a caller reading either field observes the warning, and a client that
// re-encodes the value produces the same wire result.
func FromWireCloseResult(w hostapi.WireCloseResult) agenthost.CloseResult {
	out := agenthost.CloseResult{
		ResumeHint: w.ResumeHint,
		Closed:     w.OK,
	}
	if w.SaveWarning != nil {
		out.SaveWarning = w.SaveWarning
		out.PersistErr = w.SaveWarning
	}
	return out
}

// FromWireCancelResult rebuilds a cancel outcome from the wire.
func FromWireCancelResult(w hostapi.WireCancelResult) agenthost.CancelResult {
	return agenthost.CancelResult{
		Stopped:   w.Cancelled,
		Running:   w.Running,
		Operation: w.Operation,
		RunID:     w.RunID,
	}
}

// FromWireCommands rebuilds the command catalog.
func FromWireCommands(list []hostapi.WireCommandInfo) []agenthost.CommandInfo {
	out := make([]agenthost.CommandInfo, 0, len(list))
	for _, c := range list {
		out = append(out, agenthost.CommandInfo{
			Name:         c.Name,
			ArgumentHint: c.ArgumentHint,
			Description:  c.Description,
			TierLabel:    c.TierLabel,
			SourceLabel:  c.SourceLabel,
			TUIOnly:      c.TUIOnly,
		})
	}
	return out
}

// FromWireModelChoices rebuilds a model catalog.
func FromWireModelChoices(list []hostapi.WireModelChoice) []agenthost.ModelChoice {
	out := make([]agenthost.ModelChoice, 0, len(list))
	for _, c := range list {
		out = append(out, agenthost.ModelChoice{Provider: c.Provider, ID: c.ID, Label: c.Label})
	}
	return out
}

// FromWireSessionSummary rebuilds one session.list row.
func FromWireSessionSummary(w hostapi.WireSessionSummary) agenthost.SessionSummary {
	return agenthost.SessionSummary{
		ID:        w.ID,
		Cwd:       w.Cwd,
		Model:     w.Model,
		Preview:   w.Preview,
		UpdatedAt: w.UpdatedAt,
	}
}

// FromWireSkillRef rebuilds a lightweight skill reference.
func FromWireSkillRef(w hostapi.WireSkillRef) agenthost.SkillRef {
	return agenthost.SkillRef{
		Name:                   w.Name,
		Description:            w.Description,
		Builtin:                w.Builtin,
		DisableModelInvocation: w.DisableModelInvocation,
		Hint:                   w.Hint,
	}
}

// FromWireSkillInfo rebuilds a full skill value. The wire placeholder is a
// rendered string, so the parameter's slots are restored by index; the
// placeholder text itself is regenerated by Syntax() on demand.
func FromWireSkillInfo(w hostapi.WireSkillInfo) agenthost.SkillInfo {
	params := make([]agenthost.SkillParam, 0, len(w.Params))
	for _, p := range w.Params {
		params = append(params, agenthost.SkillParam{
			Index:   p.Index,
			Rest:    p.Rest,
			Default: p.Default,
		})
	}
	return agenthost.SkillInfo{
		SkillRef: agenthost.SkillRef{
			Name:                   w.Name,
			Description:            w.Description,
			Builtin:                w.Builtin,
			DisableModelInvocation: w.DisableModelInvocation,
			Hint:                   w.Hint,
		},
		Body:   w.Body,
		Params: params,
	}
}

// FromWireComposedPrompt rebuilds a composed prompt.
func FromWireComposedPrompt(w hostapi.WireComposedPrompt) agenthost.ComposedPrompt {
	return agenthost.ComposedPrompt{
		Prompt:  w.Prompt,
		Used:    cloneStrings(w.Used),
		Missing: cloneStrings(w.Missing),
	}
}

// FromWireQueuedPrompt rebuilds one pending prompt.
func FromWireQueuedPrompt(w hostapi.WireQueuedPrompt) (agenthost.QueuedPrompt, error) {
	content, err := hostwire.ToAgentContentList(w.Content)
	if err != nil {
		return agenthost.QueuedPrompt{}, err
	}
	return agenthost.QueuedPrompt{ID: w.ID, Text: w.Text, Content: content, Display: w.Display}, nil
}
