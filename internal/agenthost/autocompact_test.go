package agenthost

// The automatic-compaction fixture (spec §4.3 "run.phase 的转移", §9 G07 ⑤ and
// its five preconditions). One fixture serves two tests: the phase/gate
// transitions observed from a front-end (G05's auto-compact branch) and a Close
// that lands mid-compaction (G07 ⑤).
//
// Getting the loop to compact automatically takes five things at once, and the
// fixture asserts every one of them before it submits — a fixture that was
// merely "big enough" would silently stop triggering if a default moved, and the
// test would pass for the wrong reason:
//
//  1. the estimate must exceed the resolved trigger point (32768 − 8192 = 24576
//     here: C15 clamps the requested 16384 reserve to effective/4; the ladder's
//     80% = 26214 is the looser line);
//  2. FindCutPoint's FirstKeptIndex must be > 0 — otherwise compaction is a
//     no-op and the summarizer request the test synchronises on is never sent;
//  3. the assistant message must carry no Usage block, or the estimate would be
//     replaced by the provider's own numbers;
//  4. compaction must be enabled and the context window known;
//  5. the resolved plan must carry no absolute caps (TriggerTokens /
//     MaxInputTokens), which would move the trigger to an earlier turn.

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/provider"
)

// autoCompactWindow is the declared context window of the auto-compaction
// fixture. C15 clamps the default 16384 reserve to effective/4 (8192), making
// the resolved trigger point 24576; the ~28000-token conversation below is over
// budget by a wide margin.
const autoCompactWindow = 32768

// autoCompactTriggerPoint is what C15 resolves for a 32768 window with the
// default settings (reserve clamped to 8192, trigger at effective-reserve).
const autoCompactTriggerPoint = 24576

// The two message sizes. The user prompt is ~7000 tokens and the assistant
// reply ~21000: together they are far past the trigger, and the reply alone is
// past the clamped KeepRecentTokens, which is what keeps a prefix to summarize.
const (
	autoCompactUserChars      = 28000
	autoCompactAssistantChars = 84000
)

func autoCompactPrompt() string { return strings.Repeat("u", autoCompactUserChars) }

// autoCompactProvider answers the fixture's turn with the huge usage-free
// assistant message, blocks inside the summarizer request until the test
// releases it (or the run is cancelled, which is what Close ⑤ relies on), and
// answers normally on any later turn so the run can finish.
type autoCompactProvider struct {
	mu             sync.Mutex
	calls          int
	requests       []provider.CompletionRequest
	prompt         string
	summarizing    chan struct{}
	summarizerOnce sync.Once
	summaryRelease chan struct{}
	releaseOnce    sync.Once
	summaryCtxErr  chan error
	summaryErr     error
}

func newAutoCompactProvider() *autoCompactProvider {
	return &autoCompactProvider{
		prompt:         autoCompactPrompt(),
		summarizing:    make(chan struct{}),
		summaryRelease: make(chan struct{}),
		summaryCtxErr:  make(chan error, 1),
	}
}

func (p *autoCompactProvider) Name() string             { return "compact-test" }
func (p *autoCompactProvider) Models() []provider.Model { return nil }

func (p *autoCompactProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	p.calls++
	n := p.calls
	p.requests = append(p.requests, req)
	p.mu.Unlock()

	switch n {
	case 1:
		// The turn. No Usage block: the estimate must be the character
		// estimate, not the provider's accounting.
		return textStream(ctx, strings.Repeat("a", autoCompactAssistantChars)), nil
	case 2:
		// The summarizer. It is the synchronisation point: the test acts while
		// this request is in flight, and cancels through the run's context.
		p.summarizerOnce.Do(func() { close(p.summarizing) })
		if p.summaryErr != nil {
			return nil, p.summaryErr
		}
		select {
		case <-p.summaryRelease:
			return textStream(ctx, "## Goal\nfolded into a checkpoint"), nil
		case <-ctx.Done():
			select {
			case p.summaryCtxErr <- ctx.Err():
			default:
			}
			return nil, ctx.Err()
		}
	default:
		return textStream(ctx, "continued"), nil
	}
}

// releaseSummary lets the summarizer answer.
func (p *autoCompactProvider) releaseSummary() {
	p.releaseOnce.Do(func() { close(p.summaryRelease) })
}

// requestContaining counts the recorded requests whose message list mentions
// text.
func (p *autoCompactProvider) requestContaining(text string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, r := range p.requests {
		for _, m := range r.Context.Messages {
			if strings.Contains(messageTextOf(m), text) {
				n++
				break
			}
		}
	}
	return n
}

// messageTextOf is the plain text of one request message, whichever arm of the
// union it is. The summarizer and the turns both carry their payload in the
// message body, so a substring check over this is how the fixture recognises
// which request is which.
func messageTextOf(m agentcore.Message) string {
	switch v := m.(type) {
	case agentcore.UserMessage:
		return agentcore.ContentToText(v.Content)
	case agentcore.AssistantMessage:
		return agentcore.ContentToText(v.Content)
	case agentcore.ToolResultMessage:
		return agentcore.ContentToText(v.Content)
	}
	return ""
}

func (p *autoCompactProvider) requestCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

// requireAutoCompactPreconditions asserts the five preconditions the spec lists
// for entering phaseAutoCompact, so a fixture drift fails here instead of
// turning the test into a vacuous pass.
func requireAutoCompactPreconditions(t *testing.T, h *agentHost) {
	t.Helper()
	d := h.desired.Load()
	if d == nil {
		t.Fatal("no desired configuration generation")
	}
	plan := d.Plan
	if !plan.Settings.Enabled || plan.ContextWindow != autoCompactWindow {
		t.Fatalf("plan = (enabled %v, window %d), want (true, %d)", plan.Settings.Enabled, plan.ContextWindow, autoCompactWindow)
	}
	if plan.TriggerInfo.Point != autoCompactTriggerPoint {
		t.Fatalf("trigger point = %d, want %d (window %d, reserve %d, fraction %.2f)",
			plan.TriggerInfo.Point, autoCompactTriggerPoint, plan.ContextWindow, plan.Settings.ReserveTokens, plan.Settings.TriggerFraction)
	}
	if plan.Settings.TriggerTokens != 0 || plan.Settings.MaxInputTokens != 0 {
		t.Fatalf("the resolved plan carries absolute caps that would move the trigger: %+v", plan.Settings)
	}

	// The cut point on the messages the fixture will produce. An assistant
	// message larger than KeepRecentTokens is what makes FirstKeptIndex > 0;
	// without it compaction is a no-op and no summarizer request is ever sent.
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(autoCompactPrompt())}},
		agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			StopReason: agentcore.StopReasonEndTurn,
			Content:    agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("a", autoCompactAssistantChars))},
		},
	}
	est := compaction.EstimateContextTokens(msgs)
	if est.LastUsageIndex != -1 {
		t.Fatalf("LastUsageIndex = %d, want -1: the fixture must not carry a usage block", est.LastUsageIndex)
	}
	if est.Tokens <= autoCompactTriggerPoint {
		t.Fatalf("estimated tokens = %d, want > %d for the fixture to trigger", est.Tokens, autoCompactTriggerPoint)
	}
	cut := compaction.FindCutPoint(msgs, plan.Settings.KeepRecentTokens)
	if cut.FirstKeptIndex <= 0 {
		t.Fatalf("FirstKeptIndex = %d, want > 0: the fixture must leave a prefix to summarize", cut.FirstKeptIndex)
	}
}

// waitSummarizing waits for the summarizer request to be in flight.
func (p *autoCompactProvider) waitSummarizing(t *testing.T) {
	t.Helper()
	select {
	case <-p.summarizing:
	case <-time.After(10 * time.Second):
		t.Fatal("the automatic compaction never reached the summarizer")
	}
}

// waitAutoCompactPublished waits until the host has PUBLISHED the automatic
// compaction: Operation auto-compact with the automatic gate beside it.
//
// It exists because the provider's summarizing channel is the wrong stop for
// "the host is now in auto-compact". That channel is closed on the loop's
// PRODUCER goroutine — runLoop emits CompactionStartEvent and immediately calls
// the summarizer — while the host only learns about it on the CONSUMER
// goroutine, when DrainStream hands the event to the translator and
// enterAutoCompact publishes the phase. Nothing orders the two: when the
// consumer is preempted (a loaded machine), a Snapshot read straight after the
// provider signal still shows the previous phase (prompt, empty gate). Polling
// the published snapshot is the sound "the host has seen it" stop, and a
// timeout reports what was actually published instead of a bare failure.
func waitAutoCompactPublished(t *testing.T, h *agentHost, log *eventLog) Snapshot {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		snap := h.Snapshot()
		if snap.Operation == OpAutoCompact && snap.Gate.Active && snap.Gate.Automatic {
			return snap
		}
		if time.Now().After(deadline) {
			starts := 0
			if log != nil {
				starts = log.count(func(ev Event) bool { _, ok := ev.(CompactionStart); return ok })
			}
			t.Fatalf("timed out waiting for the host to publish the automatic compaction: "+
				"Operation=%q gate=%+v (CompactionStart frames published: %d)",
				snap.Operation, snap.Gate, starts)
		}
		time.Sleep(time.Millisecond)
	}
}
