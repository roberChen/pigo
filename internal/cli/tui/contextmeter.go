package tui

import (
	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/provider"
)

// This file implements the live context-usage meter behind the status bar's
// context segment (#386, US-003). The bar originally learned its numbers only
// from the end-of-run TelemetryEvent, so the segment appeared late and then
// stayed frozen until the next run ended. The meter derives the same figure the
// loop's compaction accounting uses (internal/compaction.EstimateContextTokens)
// but incrementally, from the messages the event bridge already delivers plus
// the deltas streaming through it, so the segment tracks the conversation while
// it is still being written.
//
// It deliberately does NOT read the session's AgentContext during a run: the
// pump goroutine owns agentCtx.Messages from the moment a run starts until
// DrainStream returns, so reading it here (on the tea goroutine) would be a data
// race. Bridged values are copies, which makes every update race-free by
// construction; only the idle windows (session load, resume, run end, rebuild)
// seed from the message list directly.

// compactionStat records one completed compaction: why it ran and the size it took
// the context from and to. The drawer shows the most recent one, so "why did my
// history shrink" has an answer with numbers in it instead of just a card.
//
// after is 0 when it is not known (a checkpoint replayed from disk carries only
// the pre-compaction size); the drawer then omits the arrow rather than inventing
// an end figure.
type compactionStat struct {
	reason string
	before int
	after  int
}

// contextMeter accumulates context-token usage the way
// compaction.EstimateContextTokens does: the last provider-reported usage block
// wins, and only the messages after it are estimated.
type contextMeter struct {
	// window is the model's context-token budget; 0 means unknown.
	window int

	// usageTokens is the provider-reported input+output total of the most recent
	// usable assistant message (0 when the run has not reported any yet).
	usageTokens int
	// trailing is the estimated token count of everything appended after that
	// usage block (user prompts, tool results).
	trailing int
	// streamBytes counts the assistant text streamed since the last turn settled,
	// so the readout grows while the model is still generating. It is folded into
	// the assistant message at turn end and reset.
	streamBytes int
	// measured reports whether any count is known; before the first measurement
	// the bar shows its placeholder instead of a hard 0%.
	measured bool
	// dropsThinking mirrors CompactionSettings.DropsThinking for the selected
	// provider wire: historical assistant thinking costs nothing on an OpenAI
	// wire, so the live estimate must not charge it. The zero value (false) is
	// the conservative "thinking is replayed" default for hand-built meters.
	dropsThinking bool

	// compactions counts the checkpoints this conversation carries: seeded from
	// the message list on bind, incremented by each CompactionEvent that actually
	// folded something. It matches what /status counts in the history.
	compactions int
	// last is the most recent completed compaction, and hasLast says whether there
	// is one to report (a fresh conversation has none).
	last    compactionStat
	hasLast bool
}

// reset clears the meter for a new conversation with the given context window.
func (m *contextMeter) reset(window int) {
	*m = contextMeter{window: window}
}

// setWindow updates the model budget without disturbing the token counts (a
// model switch can change the window while the conversation stays the same).
func (m *contextMeter) setWindow(window int) {
	if window > 0 {
		m.window = window
	}
}

// setWire updates whether the current provider wire replays historical thinking,
// derived from its provider name exactly as PlanCompaction derives the loop's
// setting, so the meter and the loop estimate the same transcript.
func (m *contextMeter) setWire(providerName string) {
	m.dropsThinking = !provider.ReplaysThinking(providerName)
}

// seed recomputes the meter from a message list. It must only be called while no
// run is in flight (the run goroutine owns the list otherwise).
func (m *contextMeter) seed(msgs []agentcore.Message, window int) {
	if window > 0 {
		m.window = window
	}
	est := compaction.EstimateContextTokensForWire(msgs, !m.dropsThinking)
	m.usageTokens = est.UsageTokens
	m.trailing = est.TrailingTokens
	m.streamBytes = 0
	m.measured = true
	// Recount the checkpoints the conversation already carries, so a resumed
	// session reports the compactions it went through before this process started.
	// A replayed checkpoint knows its before size but not the retained tail it was
	// rebuilt with, so after stays 0.
	m.compactions = 0
	m.last, m.hasLast = compactionStat{}, false
	for _, msg := range msgs {
		cm, ok := msg.(agentcore.CompactionMessage)
		if !ok {
			continue
		}
		m.compactions++
		m.last, m.hasLast = compactionStat{reason: "checkpoint", before: cm.TokensBefore}, true
	}
}

// seedTokens seeds the meter from a host-computed token count (the settled usage
// the host publishes at run end) rather than from a message list the UI would
// have to walk.
func (m *contextMeter) seedTokens(tokens, window int) {
	if window > 0 {
		m.window = window
	}
	m.usageTokens = tokens
	m.trailing = 0
	m.streamBytes = 0
	m.measured = true
}

// seedUsage seeds the meter from the host's settled usage projection, including
// the compaction history the host counted across the conversation's checkpoints.
// It is what a re-seed (run end, /new, /resume, /rebuild) uses so a conversation
// that was compacted — in this process or before it — keeps showing the drawer's
// compaction row (count and last before → after sizes) instead of regressing to
// "none yet" the moment the meter is reset.
func (m *contextMeter) seedUsage(u agenthost.UsageInfo, window int) {
	if window > 0 {
		m.window = window
	}
	m.compactions = u.Compactions
	m.last, m.hasLast = compactionStat{}, false
	if u.LastCompaction != nil {
		m.last = compactionStat{
			reason: u.LastCompaction.Reason,
			before: u.LastCompaction.Before,
			after:  u.LastCompaction.After,
		}
		m.hasLast = true
	}
	if u.Known && u.Used > 0 {
		m.seedTokens(u.Used, window)
	}
}

// addUserPrompt accounts for a submitted prompt before the run starts, so the
// bar moves the moment the user sends a message rather than only at the end of
// the run.
func (m *contextMeter) addUserPrompt(prompt string) {
	m.trailing += compaction.EstimateTokensForWire(agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(prompt)},
	}, !m.dropsThinking)
	m.measured = true
}

// addStream accounts for streamed assistant text, giving the readout a live
// estimate between provider usage reports.
func (m *contextMeter) addStream(delta string) {
	if delta == "" {
		return
	}
	m.streamBytes += len(delta)
	m.measured = true
}

// observeTurn folds one finished turn into the meter. A usable usage block
// replaces the running total (the provider's number is authoritative for the
// whole request); otherwise the assistant message is estimated and added. Tool
// results produced by the turn are estimated and appended after it.
func (m *contextMeter) observeTurn(msg agentcore.AssistantMessage, results []agentcore.ToolResultMessage) {
	m.streamBytes = 0
	// Reuse the compaction accounting on the single message: it decides whether
	// the usage block is usable (skipping aborted/error/zero-token responses).
	est := compaction.EstimateContextTokensForWire([]agentcore.Message{msg}, !m.dropsThinking)
	if est.LastUsageIndex >= 0 {
		m.usageTokens = est.UsageTokens
		m.trailing = 0
	} else {
		m.trailing += est.TrailingTokens
	}
	for _, r := range results {
		m.trailing += compaction.EstimateTokensForWire(r, !m.dropsThinking)
	}
	m.measured = true
}

// observeCompaction collapses the count to the post-compaction size and records
// the compaction itself. An event with TokensAfter <= 0 (an unknown result) leaves
// the count untouched, and one without a summary either failed or had nothing to
// fold — the context is unchanged then, so counting it would misreport the history.
func (m *contextMeter) observeCompaction(ev agentcore.CompactionEvent) {
	if ev.TokensAfter > 0 {
		m.usageTokens = ev.TokensAfter
		m.trailing = 0
		m.streamBytes = 0
		m.measured = true
	}
	if ev.Summary == "" {
		return
	}
	m.compactions++
	m.last = compactionStat{reason: ev.Reason, before: ev.TokensBefore, after: ev.TokensAfter}
	m.hasLast = true
}

// parts returns the meter's breakdown in tokens: the provider's last reported
// input+output total, what was appended after it, and the assistant text still
// streaming (estimated). Their sum is tokens(); keeping the three apart is what
// lets the drawer explain where the number came from.
func (m *contextMeter) parts() (usage, appended, streaming int) {
	return m.usageTokens, m.trailing, ceilDiv(m.streamBytes, charsPerToken)
}

// observeTelemetry adopts the run-end telemetry summary, which is authoritative:
// the loop computed it from the settled context after any compaction.
func (m *contextMeter) observeTelemetry(ev agentcore.TelemetryEvent) {
	if ev.ContextWindow > 0 {
		m.window = ev.ContextWindow
	}
	if ev.ContextTokens > 0 {
		m.usageTokens = ev.ContextTokens
		m.trailing = 0
		m.streamBytes = 0
		m.measured = true
	}
}

// tokens returns the meter's current context-token estimate.
func (m *contextMeter) tokens() int {
	return m.usageTokens + m.trailing + ceilDiv(m.streamBytes, charsPerToken)
}

// view projects the meter into the status bar's readout shape.
func (m *contextMeter) view() telemetryEventView {
	v := telemetryEventView{window: m.window, known: m.measured}
	if !m.measured {
		return v
	}
	v.tokens = m.tokens()
	if m.window > 0 {
		v.util = float64(v.tokens) / float64(m.window)
	}
	return v
}

// ctxPercent rounds a view's utilization to a whole percent clamped to [0,100].
// The bar's readout and the drawer's explanation both go through it, so the
// percentage in the drawer can never disagree with the one on the bar.
func ctxPercent(v telemetryEventView) int {
	if !v.known || v.window <= 0 {
		return 0
	}
	pct := int(v.util*100 + 0.5)
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	return pct
}

// charsPerToken mirrors compaction's conservative characters-per-token divisor
// (the accounting package keeps its own copy unexported).
const charsPerToken = 4

// seedContextMeter re-seeds the status bar's context readout from the host's
// settled figures and renders it. It runs on session bind, on /new and /resume,
// after a manual /rebuild and at run end — all idle windows, where the host's
// published Usage is the authoritative count (it estimates the same message list
// the loop just finished with).
func (m *Model) seedContextMeter() {
	snap := m.snapshot()
	window := cli.DefaultContextWindow
	if w := snap.Model.Budget.LoopWindow; w > 0 {
		window = w
	}
	m.ctxMeter.reset(window)
	m.ctxMeter.setWire(m.displayModel().Provider)
	m.ctxMeter.seedUsage(snap.Usage, window)
	m.statusBar.SetContext(m.contextView())
}

// contextView is the meter's readout normalized to the window the loop actually
// runs with (the live config's), so the bar's percentage and the drawer's
// explanation are computed from one denominator.
//
// The meter keeps its own window copy because it can be seeded while no session is
// bound (telemetry, a replayed transcript). That copy is a display cache and can go
// stale relative to a /model switch, so it is never the denominator when the live
// config has one: two surfaces showing two percentages of two windows is precisely
// the confusion the drawer exists to prevent.
func (m Model) contextView() telemetryEventView {
	v := m.ctxMeter.view()
	if w := m.contextWindow(); w > 0 {
		v.window = w
		if v.known {
			v.util = float64(v.tokens) / float64(w)
		}
	}
	return v
}

// syncContextWindow adopts a changed context-window budget (a /model switch can
// point at a model with a different window) without disturbing the token counts,
// then refreshes the readout.
func (m *Model) syncContextWindow() {
	if w := m.contextWindow(); w > 0 {
		m.ctxMeter.setWindow(w)
	}
	m.ctxMeter.setWire(m.displayModel().Provider)
	m.statusBar.SetContext(m.contextView())
}

// ceilDiv returns ceil(a/b) for non-negative a and positive b.
func ceilDiv(a, b int) int {
	if a <= 0 {
		return 0
	}
	return (a + b - 1) / b
}
