// This file implements the snapshot, state and session-view conversions
// (spec-host-standard-interface §4.3, §4.9.11). Encoding projects an
// agenthost.Snapshot onto hostapi.WireSnapshot/WireState/WireSessionView;
// decoding rebuilds the agenthost value a remote client adapter caches.
package hostconvert

import (
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostwire"
)

// SnapshotMeta carries the session-identity fields the wire snapshot shows but
// agenthost does not own: the model/provider labels, the title and the
// creation/update stamps live in the host manager's session record.
type SnapshotMeta struct {
	Model     string
	Provider  string
	Title     string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// SnapshotInput is everything one snapshot projection needs. SubAgents,
// SubAgentsVersion and ResumeHint are separate because agenthost exposes them
// through three separate seams (SubAgentsSnapshot, ResumeHint).
type SnapshotInput struct {
	Snapshot         agenthost.Snapshot
	SubAgents        []agenthost.SubAgentSnapshot
	SubAgentsVersion uint64
	ResumeHint       string
	Meta             SnapshotMeta
	// MaxDetailsBytes bounds each ToolResult details payload; <= 0 uses
	// hostapi.MaxDetailsBytes (256 KiB).
	MaxDetailsBytes int
}

// ViewInput is SnapshotInput plus the idle session view's replayed history.
type ViewInput struct {
	SnapshotInput
	View agenthost.SessionView
}

// ToWireSnapshot projects an agenthost snapshot onto the frozen wire snapshot.
// Rev is carried verbatim from Snapshot.Rev, which is its only source (§4.3).
func ToWireSnapshot(in SnapshotInput) hostapi.WireSnapshot {
	s := in.Snapshot
	out := hostapi.WireSnapshot{
		Rev:                 s.Rev,
		Session:             ToWireSessionInfo(in),
		Model:               toWireModelInfo(s.Model),
		Tools:               make([]hostapi.WireToolInfo, 0, len(s.Tools)),
		Skills:              make([]hostapi.WireSkillRef, 0, len(s.Skills)),
		MCP:                 make([]hostapi.WireServerStatus, 0, len(s.MCP)),
		Trust:               toWireTrustInfo(s.Trust),
		Busy:                s.Busy,
		Running:             s.Running,
		InputQueueable:      s.InputQueueable,
		CompactOwnsKeyboard: s.CompactOwnsKeyboard,
		ShellBusy:           s.ShellBusy,
		Operation:           string(s.Operation),
		Gate: hostapi.WireGateSnapshot{
			Active:    s.Gate.Active,
			Automatic: s.Gate.Automatic,
			Attempt:   s.Gate.Attempt,
			LastErr:   s.Gate.LastErr,
		},
		Reload: hostapi.WireReloadState{
			InProgress: s.Reload.InProgress,
			LastErr:    s.Reload.LastErr,
			Summary:    cloneStrings(s.Reload.Summary),
			At:         s.Reload.At.UTC(),
		},
	}
	if s.Pending != nil {
		p := toWireModelInfo(*s.Pending)
		out.Pending = &p
	}
	out.Usage = toWireUsageInfo(s.Usage)
	for _, t := range s.Tools {
		out.Tools = append(out.Tools, hostapi.WireToolInfo{Name: t.Name, Description: t.Description})
	}
	for _, sk := range s.Skills {
		out.Skills = append(out.Skills, ToWireSkillRef(sk))
	}
	for _, m := range s.MCP {
		out.MCP = append(out.MCP, hostapi.WireServerStatus{
			Name:   m.Name,
			Active: m.Active,
			Tools:  m.Tools,
			Error:  m.Error,
		})
	}
	return out
}

// ToWireSessionInfo projects the wire session header: the session.create/resume
// header, the snapshot's session field and the session.list row identity all go
// through it, and every timestamp is normalized to UTC like every other wire
// time (§4.9.2). Model and Provider fall back to the snapshot's model info when
// the metadata does not override them.
func ToWireSessionInfo(in SnapshotInput) hostapi.WireSessionInfo {
	s := in.Snapshot
	model := in.Meta.Model
	if model == "" {
		model = s.Model.ID
	}
	provider := in.Meta.Provider
	if provider == "" {
		provider = s.Model.Provider
	}
	return hostapi.WireSessionInfo{
		ID:         s.Session.ID,
		Cwd:        s.Session.Cwd,
		Model:      model,
		Provider:   provider,
		Title:      in.Meta.Title,
		IsSubAgent: s.Session.IsSubAgent,
		CreatedAt:  s.Session.CreatedAt.UTC(),
		UpdatedAt:  s.Session.UpdatedAt.UTC(),
	}
}

// toWireModelInfo converts one configuration generation.
func toWireModelInfo(m agenthost.ModelInfo) hostapi.WireModelInfo {
	return hostapi.WireModelInfo{
		ID:       m.ID,
		Provider: m.Provider,
		Protocol: m.Protocol,
		Thinking: hostapi.WireThinkingLevel(m.Thinking),
		Budget: hostapi.WireBudgetInfo{
			LoopWindow:    m.Budget.LoopWindow,
			LimitsSource:  m.Budget.LimitsSource,
			FallbackInUse: m.Budget.FallbackInUse,
			InputBudget:   m.Budget.InputBudget,
			TriggerPoint:  m.Budget.TriggerPoint,
			Reserve:       m.Budget.Reserve,
			Fraction:      m.Budget.Fraction,
			TriggerSource: m.Budget.TriggerSource,
			TriggerDetail: m.Budget.TriggerDetail,
		},
	}
}

// toWireUsageInfo converts the settled usage projection.
func toWireUsageInfo(u agenthost.UsageInfo) hostapi.WireUsageInfo {
	out := hostapi.WireUsageInfo{
		Known:       u.Known,
		Measured:    u.Measured,
		Used:        u.Used,
		Provider:    u.Provider,
		Appended:    u.Appended,
		Compactions: u.Compactions,
	}
	if u.LastCompaction != nil {
		out.LastCompaction = &hostapi.WireCompactionInfo{
			Reason: u.LastCompaction.Reason,
			Before: u.LastCompaction.Before,
			After:  u.LastCompaction.After,
			At:     u.LastCompaction.At.UTC(),
		}
	}
	return out
}

// toWireTrustInfo converts the trust projection. The decision enum is mapped
// through hostwire so an unknown value can never read as "trusted" (§4.9.6).
func toWireTrustInfo(t agenthost.TrustInfo) hostapi.WireTrustInfo {
	return hostapi.WireTrustInfo{
		Enabled:        t.Enabled,
		Found:          t.Found,
		Decision:       hostwire.ToWireTrustDecision(t.Decision),
		SessionTrusted: t.SessionTrusted,
		AlwaysApproved: t.AlwaysApproved,
	}
}

// ToWireState projects the authoritative session state returned by
// session.state and embedded in create/resume results. Rev equals
// Snapshot.Rev; the manager never maintains a second counter.
func ToWireState(in SnapshotInput) hostapi.WireState {
	return hostapi.WireState{
		Snapshot:         ToWireSnapshot(in),
		SubAgents:        ToWireSubAgentSnapshots(in.SubAgents),
		SubAgentsVersion: in.SubAgentsVersion,
		Rev:              in.Snapshot.Rev,
		ResumeHint:       in.ResumeHint,
	}
}

// ToWireSessionView projects the idle-only session view (§4.3). The replayed
// history goes through hostwire, so Details degrade with the same rules as the
// event stream and the history pages.
func ToWireSessionView(in ViewInput) hostapi.WireSessionView {
	return hostapi.WireSessionView{
		Snapshot:         ToWireSnapshot(in.SnapshotInput),
		History:          hostwire.ToWireMessagesLimit(in.View.History, in.MaxDetailsBytes),
		HistoryComplete:  true,
		SubAgents:        ToWireSubAgentSnapshots(in.SubAgents),
		SubAgentsVersion: in.SubAgentsVersion,
		ResumeHint:       in.ResumeHint,
	}
}

// ToWireSubAgentSnapshots converts the live sub-agent projection, always
// returning a non-nil slice.
func ToWireSubAgentSnapshots(list []agenthost.SubAgentSnapshot) []hostapi.WireSubAgentSnapshot {
	out := make([]hostapi.WireSubAgentSnapshot, 0, len(list))
	for _, s := range list {
		out = append(out, ToWireSubAgentSnapshot(s))
	}
	return out
}

// ToWireSubAgentSnapshot converts one sub-agent projection entry. Blocks are
// always a non-nil slice and startedAt is RFC3339Nano UTC.
func ToWireSubAgentSnapshot(s agenthost.SubAgentSnapshot) hostapi.WireSubAgentSnapshot {
	blocks := make([]hostapi.WireSubAgentBlock, 0, len(s.Blocks))
	for _, b := range s.Blocks {
		blocks = append(blocks, hostapi.WireSubAgentBlock{
			Seq:        b.Seq,
			Kind:       b.Kind,
			ToolCallID: b.ToolCallID,
			ToolName:   b.ToolName,
			Detail:     b.Detail,
			Result:     b.Result,
			Failed:     b.Failed,
			Tokens:     b.Tokens,
			Done:       b.Done,
		})
	}
	return hostapi.WireSubAgentSnapshot{
		ID:        s.ID,
		Desc:      s.Desc,
		Activity:  s.Activity,
		Tokens:    s.Tokens,
		Blocks:    blocks,
		StartedAt: s.StartedAt.UTC(),
	}
}

// ---------- Decoding ----------

// DecodedState is the result of rebuilding a session state from the wire.
type DecodedState struct {
	Snapshot         agenthost.Snapshot
	SubAgents        []agenthost.SubAgentSnapshot
	SubAgentsVersion uint64
	ResumeHint       string
	Rev              uint64
}

// DecodedView is the result of rebuilding an idle session view from the wire.
type DecodedView struct {
	View             agenthost.SessionView
	SubAgents        []agenthost.SubAgentSnapshot
	SubAgentsVersion uint64
	ResumeHint       string
}

// FromWireState rebuilds a session state from its wire form. History is not
// part of a state; see FromWireSessionView.
func FromWireState(w hostapi.WireState) DecodedState {
	return DecodedState{
		Snapshot:         FromWireSnapshot(w.Snapshot),
		SubAgents:        FromWireSubAgentSnapshots(w.SubAgents),
		SubAgentsVersion: w.SubAgentsVersion,
		ResumeHint:       w.ResumeHint,
		Rev:              w.Rev,
	}
}

// FromWireSessionView rebuilds an idle session view from its wire form. The
// history conversion returns an error for a message shape the wire contract
// cannot represent, so a malformed frame is reported rather than half-applied.
func FromWireSessionView(w hostapi.WireSessionView) (DecodedView, error) {
	history, err := hostwire.ToAgentMessages(w.History)
	if err != nil {
		return DecodedView{}, err
	}
	return DecodedView{
		View: agenthost.SessionView{
			Snapshot: FromWireSnapshot(w.Snapshot),
			History:  history,
		},
		SubAgents:        FromWireSubAgentSnapshots(w.SubAgents),
		SubAgentsVersion: w.SubAgentsVersion,
		ResumeHint:       w.ResumeHint,
	}, nil
}

// FromWireSnapshot rebuilds an agenthost snapshot from its wire form.
func FromWireSnapshot(w hostapi.WireSnapshot) agenthost.Snapshot {
	out := agenthost.Snapshot{
		Rev: w.Rev,
		Session: agenthost.SessionInfo{
			ID:         w.Session.ID,
			Cwd:        w.Session.Cwd,
			CreatedAt:  w.Session.CreatedAt,
			UpdatedAt:  w.Session.UpdatedAt,
			IsSubAgent: w.Session.IsSubAgent,
		},
		Model:               fromWireModelInfo(w.Model),
		Tools:               make([]agenthost.ToolInfo, 0, len(w.Tools)),
		Skills:              make([]agenthost.SkillRef, 0, len(w.Skills)),
		MCP:                 make([]agenthost.ServerStatus, 0, len(w.MCP)),
		Trust:               fromWireTrustInfo(w.Trust),
		Busy:                w.Busy,
		Running:             w.Running,
		InputQueueable:      w.InputQueueable,
		CompactOwnsKeyboard: w.CompactOwnsKeyboard,
		ShellBusy:           w.ShellBusy,
		Gate: agenthost.GateSnapshot{
			Active:    w.Gate.Active,
			Automatic: w.Gate.Automatic,
			Attempt:   w.Gate.Attempt,
			LastErr:   w.Gate.LastErr,
		},
		Reload: agenthost.ReloadState{
			InProgress: w.Reload.InProgress,
			LastErr:    w.Reload.LastErr,
			Summary:    cloneStrings(w.Reload.Summary),
			At:         w.Reload.At,
		},
	}
	setEnum(&out.Operation, w.Operation)
	if w.Pending != nil {
		p := fromWireModelInfo(*w.Pending)
		out.Pending = &p
	}
	out.Usage = agenthost.UsageInfo{
		Known:       w.Usage.Known,
		Measured:    w.Usage.Measured,
		Used:        w.Usage.Used,
		Provider:    w.Usage.Provider,
		Appended:    w.Usage.Appended,
		Compactions: w.Usage.Compactions,
	}
	if w.Usage.LastCompaction != nil {
		out.Usage.LastCompaction = &agenthost.CompactionInfo{
			Reason: w.Usage.LastCompaction.Reason,
			Before: w.Usage.LastCompaction.Before,
			After:  w.Usage.LastCompaction.After,
			At:     w.Usage.LastCompaction.At,
		}
	}
	for _, t := range w.Tools {
		out.Tools = append(out.Tools, agenthost.ToolInfo{Name: t.Name, Description: t.Description})
	}
	for _, sk := range w.Skills {
		out.Skills = append(out.Skills, FromWireSkillRef(sk))
	}
	for _, m := range w.MCP {
		out.MCP = append(out.MCP, agenthost.ServerStatus{
			Name:   m.Name,
			Active: m.Active,
			Tools:  m.Tools,
			Error:  m.Error,
		})
	}
	return out
}

// fromWireModelInfo rebuilds one configuration generation.
func fromWireModelInfo(w hostapi.WireModelInfo) agenthost.ModelInfo {
	out := agenthost.ModelInfo{
		ID:       w.ID,
		Provider: w.Provider,
		Protocol: w.Protocol,
		Budget: agenthost.BudgetInfo{
			LoopWindow:    w.Budget.LoopWindow,
			LimitsSource:  w.Budget.LimitsSource,
			FallbackInUse: w.Budget.FallbackInUse,
			InputBudget:   w.Budget.InputBudget,
			TriggerPoint:  w.Budget.TriggerPoint,
			Reserve:       w.Budget.Reserve,
			Fraction:      w.Budget.Fraction,
			TriggerSource: w.Budget.TriggerSource,
			TriggerDetail: w.Budget.TriggerDetail,
		},
	}
	setEnum(&out.Thinking, string(w.Thinking))
	return out
}

// fromWireTrustInfo rebuilds the trust projection. An unknown decision string
// normalizes to Undecided, never to Trusted (§4.9.6).
func fromWireTrustInfo(w hostapi.WireTrustInfo) agenthost.TrustInfo {
	return agenthost.TrustInfo{
		Enabled:        w.Enabled,
		Found:          w.Found,
		Decision:       hostwire.FromWireTrustDecision(w.Decision),
		SessionTrusted: w.SessionTrusted,
		AlwaysApproved: w.AlwaysApproved,
	}
}

// FromWireSubAgentSnapshots rebuilds the sub-agent projection.
func FromWireSubAgentSnapshots(list []hostapi.WireSubAgentSnapshot) []agenthost.SubAgentSnapshot {
	out := make([]agenthost.SubAgentSnapshot, 0, len(list))
	for _, s := range list {
		out = append(out, FromWireSubAgentSnapshot(s))
	}
	return out
}

// FromWireSubAgentSnapshot rebuilds one sub-agent projection entry.
func FromWireSubAgentSnapshot(w hostapi.WireSubAgentSnapshot) agenthost.SubAgentSnapshot {
	out := agenthost.SubAgentSnapshot{
		ID:        w.ID,
		Desc:      w.Desc,
		Activity:  w.Activity,
		Tokens:    w.Tokens,
		StartedAt: w.StartedAt,
	}
	decodeSubAgentBlocks(&out.Blocks, w.Blocks)
	return out
}

// setEnum assigns a wire string to an agenthost string-kind enum field without
// hostconvert having to name the agentcore type behind it.
func setEnum[T ~string](dst *T, src string) {
	*dst = T(src)
}

// cloneStrings returns a non-nil copy of in, so an empty slice serializes as
// [] rather than null (§4.9.10).
func cloneStrings(in []string) []string {
	out := make([]string, 0, len(in))
	out = append(out, in...)
	return out
}
