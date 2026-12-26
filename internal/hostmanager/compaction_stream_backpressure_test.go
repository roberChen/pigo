// This file implements the hostmanager end-to-end regression test for long
// compaction streams (MINOR-4): a 2000-delta summarization driven through a
// real agenthost and the manager must not overflow a stalled subscriber's
// bounded queue or evict the session's replay ring. Before the compaction-layer
// throttle, every changed partial was published as a cumulative
// CompactionProgress frame (≈32 MB for a 16 KB summary), which exceeds the
// default 8 MiB subscription budget and drops the stalled subscription with
// resync.required. With the throttle the whole stream fits in a handful of
// frames, the subscription survives, and the terminal compaction frame arrives.
package hostmanager

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/session"
)

// longSummaryProvider streams one cumulative text delta per chunk and finishes
// with a done event carrying the joined text. It stands in for the summarizer
// model of a long compaction.
type longSummaryProvider struct {
	chunks []string
	calls  atomic.Int64
}

func (p *longSummaryProvider) Name() string             { return "long-summary-fake" }
func (p *longSummaryProvider) Models() []provider.Model { return nil }

func (p *longSummaryProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.calls.Add(1)
	finalText := strings.Join(p.chunks, "")
	final := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent(finalText)},
	}
	s := provider.NewAssistantMessageEventStream(len(p.chunks) + 3)
	go func() {
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}})
		var text strings.Builder
		for _, chunk := range p.chunks {
			text.WriteString(chunk)
			_ = s.Emit(ctx, provider.StreamTextEvent{Partial: agentcore.AssistantMessage{
				RoleField: agentcore.RoleAssistant,
				Content:   agentcore.ContentList{agentcore.NewTextContent(text.String())},
			}})
		}
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
		s.Close()
	}()
	return s, nil
}

// longSummaryFactory builds real agenthosts whose provider is the streaming
// fake above; a resume loads the seeded transcript from the manager's store.
type longSummaryFactory struct {
	provider provider.Provider
}

func (f *longSummaryFactory) NewSession(_ context.Context, cfg SessionConfig) (agenthost.Host, error) {
	spec := agenthost.Spec{
		Model:             cfg.Model,
		ProviderName:      "long-summary-fake",
		Provider:          f.provider,
		Cwd:               cfg.Cwd,
		Approve:           cfg.Approve,
		Trust:             cfg.Trust,
		Approver:          cfg.Approver,
		DenySideEffects:   cfg.DenySideEffects,
		PermissionTimeout: cfg.PermissionTimeout,
		AskTimeout:        cfg.AskTimeout,
		OnSnapshotChanged: cfg.OnSnapshotChanged,
		NoPromptTemplates: true,
	}
	if cfg.Resume {
		spec.ResumeID = cfg.SessionID
	} else {
		spec.SessionID = cfg.SessionID
	}
	return agenthost.New(spec, cfg.Prompter)
}

// TestIntegrationLongCompactionDoesNotOverflowAStalledSubscriber is the
// end-to-end bound: a real host streams a 2000-delta / 16 KB compaction summary
// while its only subscriber is open but not draining. The subscription must
// survive with no resync.required, the overflow counter must stay at zero, the
// replay ring must stay complete, and the progress frames must arrive as a
// handful of cumulative prefixes ending with the full summary text.
func TestIntegrationLongCompactionDoesNotOverflowAStalledSubscriber(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	sessionsDir := filepath.Join(home, "sessions")

	const (
		sessionID = "long-compact-session"
		seedCount = 40
		seedChars = 4000
		deltas    = 2000
		chunk     = "01234567" // 8 bytes → 16,000 bytes of final summary text
	)
	finalText := strings.Repeat(chunk, deltas)

	// Seed a persisted transcript whose prefix is worth compacting (enough
	// tokens to pass the default KeepRecentTokens and yield a valid cut point).
	store, err := session.NewStore(sessionsDir)
	if err != nil {
		t.Fatalf("session.NewStore: %v", err)
	}
	cwd := t.TempDir()
	seed := make(agentcore.MessageList, 0, seedCount)
	body := strings.Repeat("x", seedChars)
	for i := 0; i < seedCount; i++ {
		seed = append(seed, agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent(body)},
		})
	}
	now := time.Now().UTC()
	header := session.SessionHeader{
		ID:        sessionID,
		CreatedAt: now,
		UpdatedAt: now,
		Model:     "test-model",
		Provider:  "long-summary-fake",
		Cwd:       cwd,
	}
	if err := store.Save(header, seed); err != nil {
		t.Fatalf("seed transcript: %v", err)
	}

	chunks := make([]string, deltas)
	for i := range chunks {
		chunks[i] = chunk
	}
	prov := &longSummaryProvider{chunks: chunks}
	f := newFixture(t, func(c *Config) {
		c.SessionsDir = sessionsDir
		c.Factory = &longSummaryFactory{provider: prov}
		c.Clock = systemClock{}
		c.Approve = true
		c.SessionCloseGrace = 15 * time.Second
		c.Diagf = func(format string, args ...any) { t.Logf("hostmanager diag: "+format, args...) }
	})
	if got := f.m.cfg.Limits.MaxSubscriberBytes; got != hostapi.DefaultMaxSubscriberBytes {
		t.Fatalf("MaxSubscriberBytes = %d, want the protocol default %d", got, hostapi.DefaultMaxSubscriberBytes)
	}
	lease := f.localLease()

	resumed := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: sessionID, Mode: hostapi.ResumeModeOwner,
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(true),
	})
	if resumed.SubscriptionID == "" {
		t.Fatal("resume returned no live subscription")
	}
	sub, ok := f.m.Subscription(resumed.SubscriptionID)
	if !ok {
		t.Fatal("resume's subscription is not registered")
	}
	// The transport opened the stream, but this client is stalled: it reads
	// nothing until the compaction has finished, so every published frame piles
	// up in its bounded queue.
	sub.MarkOpened()

	compact := f.mustCall(lease, hostapi.MethodSessionCompact, hostapi.WireSessionIDParams{SessionID: sessionID}).(hostapi.WireCompactResult)
	if !compact.Applied || compact.NoOp {
		t.Fatalf("session.compact = %+v, want an applied compaction", compact)
	}
	if got := prov.calls.Load(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 summarization call", got)
	}

	// Drain only after the compaction finished: the stalled queue held every
	// frame the stalled subscriber accumulated.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var progress []hostapi.WireCompactionProgressData
	sawCompaction := false
	for !sawCompaction {
		frame, err := sub.Next(ctx)
		if err != nil {
			t.Fatalf("waiting for the compaction frame after %d progress frames: %v", len(progress), err)
		}
		if frame.Event == nil {
			t.Fatalf("subscription delivered a frame with no event: %+v", frame)
		}
		switch frame.Event.Type {
		case hostapi.EventTypeCompactionProgress:
			var d hostapi.WireCompactionProgressData
			eventData(t, frame.Event, &d)
			progress = append(progress, d)
		case hostapi.EventTypeCompaction:
			sawCompaction = true
		case hostapi.EventTypeResyncRequired:
			t.Fatalf("the stalled subscriber was dropped during a long compaction: %s", frame.Event.Data)
		}
	}

	if len(progress) == 0 {
		t.Fatal("a long compaction emitted no compaction.progress frame")
	}
	if len(progress) > 24 {
		t.Fatalf("compaction.progress frames = %d, want <= 24 (throttled, not one per delta)", len(progress))
	}
	totalPayload := 0
	for i, p := range progress {
		totalPayload += len(p.Thinking) + len(p.Text)
		if !strings.HasPrefix(finalText, p.Text) {
			t.Fatalf("progress frame %d text (len %d) is not a cumulative prefix of the summary", i, len(p.Text))
		}
		if p.Attempt != 1 {
			t.Errorf("progress frame %d attempt = %d, want 1", i, p.Attempt)
		}
	}
	last := progress[len(progress)-1]
	if last.Text != finalText {
		t.Fatalf("last progress frame text = %d bytes, want the full %d-byte final summary", len(last.Text), len(finalText))
	}
	if maxTotal := 4 * len(last.Text); totalPayload > maxTotal {
		t.Fatalf("cumulative progress payload = %d bytes, want <= 4× the final summary (%d bytes)", totalPayload, maxTotal)
	}
	if totalPayload >= hostapi.DefaultMaxSubscriberBytes/64 {
		t.Fatalf("cumulative progress payload = %d bytes, want far below the %d-byte subscriber budget",
			totalPayload, hostapi.DefaultMaxSubscriberBytes)
	}

	// The stalled subscription survived: it is still open, was never told to
	// resync, and the manager's overflow counter never moved.
	if sub.Closed() {
		t.Fatalf("the subscription was closed (reason %q) by a long compaction", sub.CloseReason())
	}
	if got := f.m.Stats().Overflow; got != 0 {
		t.Fatalf("Stats().Overflow = %d, want 0", got)
	}

	// The replay ring still covers the whole epoch: resuming from afterSeq=0
	// replays every progress frame plus the terminal compaction frame, which
	// would be truncated if 32 MB of unthrottled frames had evicted the ring.
	replay := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: sessionID, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	if replay.EventsTruncated {
		t.Fatal("the replay ring no longer covers afterSeq=0: the compaction stream evicted it")
	}
	replayedProgress, replayedCompaction := 0, 0
	for _, ev := range replay.Replay {
		switch ev.Type {
		case hostapi.EventTypeCompactionProgress:
			replayedProgress++
		case hostapi.EventTypeCompaction:
			replayedCompaction++
		}
	}
	if replayedProgress != len(progress) || replayedCompaction != 1 {
		t.Fatalf("replay carried %d progress + %d compaction frames, want %d + 1",
			replayedProgress, replayedCompaction, len(progress))
	}
	t.Logf("stalled subscriber: %d deltas (%d bytes) -> %d progress frames, %d cumulative payload bytes, overflow=%d",
		deltas, len(finalText), len(progress), totalPayload, f.m.Stats().Overflow)
}
