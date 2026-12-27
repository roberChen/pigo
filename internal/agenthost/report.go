package agenthost

import (
	"bufio"
	"bytes"
	"fmt"
	"hash/fnv"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/cli/memstatus"
	"github.com/roberChen/pigo/internal/cli/perfcmd"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/cli/status"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/hooks"
	"github.com/roberChen/pigo/internal/plugin"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/session"
	"github.com/roberChen/pigo/internal/trust"
)

// This file implements the reports and the read-only projections
// (spec-tui-host-split §4.3, §4.4, §4.7): the four report methods, SessionView,
// ListSkills, Skills, SkillDetail and SubAgentsSnapshot.
//
// The reports reuse the shared renderers (cli/status, cli/memstatus, cli/perfcmd)
// rather than reimplementing them, so the TUI and the REPL cannot drift. Those
// renderers ask a cli.Host for their inputs, so the host satisfies cli.Host
// itself — but only through reportHost, built from the pointer set withReport
// took under the lock, never from the live host. That is what makes a report
// exclusive: the values it reads cannot move under it.
//
// withReport is the only entry. Its two critical sections both release with a
// defer so a panic still restores the invariant reporting == 0 ⟺ reportIdle is
// closed.

// ResetArg reports whether a /perf line asks for the counters to be cleared
// ("/perf reset") rather than just the report. It is the pure-value version of
// perfcmd.ResetArg, moved up so the host can decide the argument without
// importing a front-end package; the two must agree on every input.
func ResetArg(line string) bool {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "/perf")) == "reset"
}

// withReport runs fn with exclusive access to the report inputs. strict is true
// for SessionView, which also refuses the attempts-between state (the gate owns
// the message list between two compaction attempts).
//
// Invariant: reporting == 0 exactly when reportIdle is closed. The first report
// reopens a fresh channel, the last one closes it; finalize reads that channel
// inside the same critical section that sets closing, so it cannot miss a report
// that starts afterwards.
func (h *agentHost) withReport(strict bool, fn func(reportInputs) error) (err error) {
	var in reportInputs
	err = func() error {
		h.stateMu.Lock()
		defer h.stateMu.Unlock()
		if h.closing {
			return ErrClosed
		}
		if h.run != nil || h.maint != nil || h.reporting > 0 || (strict && h.gate.Active) {
			return ErrBusy
		}
		h.reporting++
		if h.reporting == 1 {
			h.reportIdle = make(chan struct{})
		}
		in = h.takeReportInputsLocked(strict)
		return nil
	}()
	if err != nil {
		return err
	}
	defer func() {
		// The change check is five stats, so it happens before the lock.
		var changed bool
		if h.reloader != nil {
			changed = h.reloader.Changed()
		}
		h.stateMu.Lock()
		defer h.stateMu.Unlock()
		h.reporting--
		if h.reporting == 0 {
			close(h.reportIdle)
			// Resume the queue if one is waiting and the gate released: without
			// this an idle /status would strand the head of the queue forever.
			h.maybeResumeLocked(changed)
		}
	}()
	if h.spec.ReportBarrier != nil {
		h.spec.ReportBarrier("start")
	}
	err = fn(in)
	if h.spec.ReportBarrier != nil {
		h.spec.ReportBarrier("end")
	}
	return err
}

// StatusReport renders the shared /status report.
func (h *agentHost) StatusReport() (string, error) {
	var out string
	err := h.withReport(false, func(in reportInputs) error {
		var buf bytes.Buffer
		status.RunStatus(&buf, &reportHost{in: &in})
		out = buf.String()
		return nil
	})
	return out, err
}

// SessionReport renders the /session summary: id, message count, estimated
// tokens, model/provider, creation time and compaction count. It lives in the
// host so the TUI's /session and the REPL share one rendering; the counts derive
// from the in-memory context, so unsaved messages are counted too.
func (h *agentHost) SessionReport() (string, error) {
	var out string
	err := h.withReport(false, func(in reportInputs) error {
		var buf bytes.Buffer
		var msgs agentcore.MessageList
		if in.agentCtx != nil {
			msgs = in.agentCtx.Messages
		}
		renderSession(&buf, in.header, in.desired, msgs)
		out = buf.String()
		return nil
	})
	return out, err
}

// MemoryReport renders the /memory report: the persistent-memory store, the
// infinite-context state and the checkpoint status.
func (h *agentHost) MemoryReport() (string, error) {
	var out string
	err := h.withReport(false, func(in reportInputs) error {
		var buf bytes.Buffer
		var msgs agentcore.MessageList
		if in.agentCtx != nil {
			msgs = in.agentCtx.Messages
		}
		memstatus.RunMemory(&buf, in.memstore, in.memoryRoot, in.header.ID, msgs,
			liveFromTurn(in.desired).CompactionDetail())
		out = buf.String()
		return nil
	})
	return out, err
}

// PerfReport renders the /perf report. reset clears the process-wide counters
// after printing them (the "/perf reset" form).
func (h *agentHost) PerfReport(reset bool) (string, error) {
	var out string
	err := h.withReport(false, func(in reportInputs) error {
		var buf bytes.Buffer
		perfIn := perfcmd.Input{Reset: reset}
		if in.header.ID != "" {
			perfIn.SessionID = in.header.ID
		}
		if in.desired != nil {
			perfIn.Model = in.desired.Model
			perfIn.Provider = in.desired.ProviderName
			perfIn.ContextWindow = in.desired.Plan.ContextWindow
		}
		if in.agentCtx != nil {
			perfIn.Messages = len(in.agentCtx.Messages)
		}
		perfcmd.RunPerf(&buf, perfIn)
		out = buf.String()
		return nil
	})
	return out, err
}

// SessionView returns the snapshot beside the replayed history. The history is
// deep-copied inside the lock, because a front-end keeps it while later runs
// append to the live list.
func (h *agentHost) SessionView() (SessionView, error) {
	var view SessionView
	err := h.withReport(true, func(in reportInputs) error {
		view = SessionView{Snapshot: h.Snapshot(), History: in.history}
		return nil
	})
	return view, err
}

// ListSkills returns the lightweight skill projection; it is the same slice the
// snapshot carries, so a front-end never needs two sources.
func (h *agentHost) ListSkills() []SkillRef {
	h.stateMu.Lock()
	refs := h.skillRefs
	h.stateMu.Unlock()
	if refs == nil {
		return nil
	}
	out := make([]SkillRef, len(refs))
	copy(out, refs)
	return out
}

// Skills returns the raw skill slice, read-only. It exists so the front-end can
// keep compiling against the runtime's own skill type (the projection is what a
// UI renders).
func (h *agentHost) Skills() []*runtime.Skill {
	h.stateMu.Lock()
	b := h.binding
	h.stateMu.Unlock()
	if b == nil {
		return nil
	}
	return b.skills
}

// SkillDetail fetches one skill's body and argument slots on demand, for the
// argument form. A skill's body never rides the per-frame snapshot.
func (h *agentHost) SkillDetail(name string) (SkillInfo, bool) {
	h.stateMu.Lock()
	b := h.binding
	h.stateMu.Unlock()
	if b == nil {
		return SkillInfo{}, false
	}
	for _, s := range b.skills {
		if s == nil || !strings.EqualFold(s.Frontmatter.Name, name) {
			continue
		}
		return skillInfoOf(s), true
	}
	return SkillInfo{}, false
}

// skillInfoOf is the on-demand full value of one skill: its frozen projection,
// its body, and the argument slots parsed out of that body. SkillDetail and a
// reload's Skills list both build from here, so the two can never disagree about
// a skill's slots.
func skillInfoOf(s *runtime.Skill) SkillInfo {
	out := SkillInfo{SkillRef: projectSkillRef(s), Body: s.Body}
	for _, p := range runtime.SkillParams(s.Body) {
		out.Params = append(out.Params, SkillParam{Index: p.Index, Rest: p.Rest, Default: p.Default})
	}
	return out
}

// SubAgentsSnapshot samples the read-only projection of the sub-agent job
// registry: every running child, sync and async alike, plus a stable digest of
// the whole projection so a front-end can tell "same list" from "changed list".
func (h *agentHost) SubAgentsSnapshot() ([]SubAgentSnapshot, uint64) {
	h.stateMu.Lock()
	jobs := h.jobs
	h.stateMu.Unlock()
	if jobs == nil {
		return nil, subAgentDigest(nil)
	}
	live := jobs.LiveSnapshot()
	out := make([]SubAgentSnapshot, 0, len(live))
	for _, e := range live {
		out = append(out, SubAgentSnapshot{
			ID:        e.ToolCallID,
			Desc:      e.Description,
			Activity:  e.Activity,
			Tokens:    e.Tokens,
			Blocks:    cloneSubAgentBlocks(e.Blocks),
			StartedAt: e.StartedAt,
		})
	}
	return out, subAgentDigest(out)
}

// subAgentDigest is a stable summary of the whole projection: ids, descriptions,
// activities, token counts, every block field and the start times. A digest that
// ignored a field would report "unchanged" for a projection that did change.
func subAgentDigest(items []SubAgentSnapshot) uint64 {
	d := fnv.New64a()
	for _, it := range items {
		fmt.Fprintf(d, "%s\x00%s\x00%s\x00%d\x00%d\x00", it.ID, it.Desc, it.Activity, it.Tokens, it.StartedAt.UnixNano())
		for _, b := range it.Blocks {
			fmt.Fprintf(d, "%d\x00%s\x00%s\x00%s\x00%s\x00%s\x00%t\x00%d\x00%t\x00",
				b.Seq, b.Kind, b.ToolCallID, b.ToolName, b.Detail, b.Result, b.Failed, b.Tokens, b.Done)
		}
	}
	return d.Sum64()
}

// renderSession writes the /session summary to out. It is the rendering the TUI
// and the REPL share: session id, message count, estimated token usage,
// model/provider, creation time and compaction-checkpoint count.
func renderSession(out io.Writer, header session.SessionHeader, tc *turnConfig, msgs agentcore.MessageList) {
	model, providerName := "", ""
	if tc != nil {
		model, providerName = tc.Model, tc.ProviderName
	}
	if model == "" {
		model = header.Model
	}
	if providerName == "" {
		providerName = header.Provider
	}
	replaysThinking := true
	if tc != nil {
		replaysThinking = tc.Plan.Settings.ReplaysThinking()
	} else {
		// No resolved plan (the host has not built a desired config yet): the
		// session header still names the provider, so derive the wire capability
		// from it rather than reporting the thinking-inclusive count on an
		// OpenAI wire.
		replaysThinking = provider.ReplaysThinking(providerName)
	}
	tokens := compaction.EstimateContextTokensForWire(msgs, replaysThinking).Tokens
	compactions := 0
	for _, m := range msgs {
		if _, ok := m.(agentcore.CompactionMessage); ok {
			compactions++
		}
	}
	fmt.Fprintf(out, "session:      %s\n", header.ID)
	fmt.Fprintf(out, "messages:     %d\n", len(msgs))
	fmt.Fprintf(out, "tokens (est): %d\n", tokens)
	fmt.Fprintf(out, "model:        %s (provider: %s)\n", model, providerName)
	if !header.CreatedAt.IsZero() {
		fmt.Fprintf(out, "created:      %s\n", header.CreatedAt.Format(time.RFC3339))
	}
	fmt.Fprintf(out, "compactions:  %d\n", compactions)
}

// reportHost adapts one report window to cli.Host, which is what the shared
// status renderer asks for. It reads only the values withReport took under the
// lock, so a report cannot see the host change under it; the mutators are
// no-ops because a report never writes back.
type reportHost struct {
	in *reportInputs
}

var _ cli.Host = (*reportHost)(nil)

func (r *reportHost) Store() *session.Store {
	if st, ok := r.in.store.(*session.Store); ok {
		return st
	}
	return nil
}
func (r *reportHost) Header() session.SessionHeader        { return r.in.header }
func (r *reportHost) AgentCtx() *agentcore.AgentContext    { return r.in.agentCtx }
func (r *reportHost) Live() *cli.LiveConfig                { return liveFromTurn(r.in.desired) }
func (r *reportHost) Registry() *agenttool.ToolRegistry    { return r.in.reg }
func (r *reportHost) Reminders() *runtime.ReminderRegistry { return r.in.reminders }
func (r *reportHost) Slash() *runtime.SlashRegistry        { return r.in.slashReg }
func (r *reportHost) Skills() []*runtime.Skill             { return r.in.skills }
func (r *reportHost) Creds() *provider.CredentialStore     { return r.in.creds }
func (r *reportHost) Notifier() *plugin.EventNotifier      { return nil }
func (r *reportHost) NotifierHandle() func(agentcore.AgentEvent) {
	return r.in.onEvent
}
func (r *reportHost) Trust() *trust.Manager              { return r.in.trustMgr }
func (r *reportHost) Goal() *agenttool.GoalState         { return nil }
func (r *reportHost) Telemetry() *cli.TelemetryHolder    { return r.in.telemetry }
func (r *reportHost) Dispatcher() *hooks.Dispatcher      { return r.in.dispatcher }
func (r *reportHost) HookDeps() run.HookDeps             { return r.in.hookDeps }
func (r *reportHost) Cwd() string                        { return r.in.cwd }
func (r *reportHost) Input() *bufio.Reader               { return nil }
func (r *reportHost) ConfirmMu() *sync.Mutex             { return nil }
func (r *reportHost) CurLeaf() string                    { return r.in.curLeaf }
func (r *reportHost) SetCurLeaf(id string)               { r.in.curLeaf = id }
func (r *reportHost) Persisted() int                     { return r.in.persisted }
func (r *reportHost) SetPersisted(n int)                 { r.in.persisted = n }
func (r *reportHost) Compacted() bool                    { return r.in.compacted }
func (r *reportHost) SetCompacted(v bool)                { r.in.compacted = v }
func (r *reportHost) LastBtw() *agentcore.AgentContext   { return nil }
func (r *reportHost) SetLastBtw(*agentcore.AgentContext) {}
func (r *reportHost) LastBtwBase() int                   { return 0 }
func (r *reportHost) SetLastBtwBase(int)                 {}
