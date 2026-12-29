package agenthost

// This file implements the host-level regression tests for the compaction
// continuity spec (P0-B/P0-E): queued steering input is persisted before an
// automatic compaction can fold it into a checkpoint, a persistence failure
// aborts compaction without touching the context, and manual /rebuild rolls the
// live context back (publishing no frames) when its install-persist fails.

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/session"
)

// compactSteeringProvider drives a first tool-call turn followed by a plain
// answer, and blocks inside the summarizer request so a test can observe what
// is on disk before the summary is produced.
type compactSteeringProvider struct {
	mu           sync.Mutex
	mainCalls    int
	summaryCalls int
	summarizing  chan struct{}
	summaryOnce  sync.Once
	release      chan struct{}
	releaseOnce  sync.Once
}

func newCompactSteeringProvider() *compactSteeringProvider {
	return &compactSteeringProvider{summarizing: make(chan struct{}), release: make(chan struct{})}
}

func (p *compactSteeringProvider) Name() string             { return "compact-steer" }
func (p *compactSteeringProvider) Models() []provider.Model { return nil }

func (p *compactSteeringProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	if req.Context.SystemPrompt == compaction.SUMMARIZATION_SYSTEM_PROMPT {
		p.mu.Lock()
		p.summaryCalls++
		p.mu.Unlock()
		p.summaryOnce.Do(func() { close(p.summarizing) })
		select {
		case <-p.release:
			return textStream(ctx, "## Goal\ncompacted"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	p.mu.Lock()
	call := p.mainCalls
	p.mainCalls++
	p.mu.Unlock()
	if call == 0 {
		msg := agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			StopReason: agentcore.StopReasonToolUse,
			Content:    agentcore.ContentList{agentcore.NewToolCallContent("gate-1", "gate", json.RawMessage(`{"description":"hold"}`))},
		}
		s := provider.NewAssistantMessageEventStream(0)
		go func() { _ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg}); s.Close() }()
		return s, nil
	}
	return textStream(ctx, "done"), nil
}

func (p *compactSteeringProvider) releaseSummary() {
	p.releaseOnce.Do(func() { close(p.release) })
}

func (p *compactSteeringProvider) counts() (main, summary int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mainCalls, p.summaryCalls
}

// TestAutoCompactionPersistsQueuedSteeringBeforeSummary pins the ordering that
// failed in the incident: a steering prompt typed while a tool batch was open
// must reach the session file as its own user entry before the summarizer runs.
func TestAutoCompactionPersistsQueuedSteeringBeforeSummary(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store := newFakeStore()
	prov := newCompactSteeringProvider()
	gate := &gatedTool{started: make(chan struct{}), release: make(chan struct{})}
	h, err := New(Spec{
		Model:         "compact-steer",
		ProviderName:  "compact-steer",
		Provider:      prov,
		Tools:         []agentcore.AgentTool{gate},
		Approve:       true,
		ContextWindow: autoCompactWindow,
		SessionStore:  store,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	// Seed a conversation that already exceeds the trigger; the new tool turn
	// pushes it over so auto-compaction fires when the turn settles.
	hh.binding.agentCtx.Messages = agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("u", autoCompactUserChars))}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn,
			Content: agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("a", autoCompactAssistantChars))}},
	}

	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "initial"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit(initial) = (%+v, %v), want SubmitStarted", res, err)
	}
	select {
	case <-gate.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the gated tool batch never started")
	}
	res, err := h.Submit(context.Background(), SubmitRequest{Raw: "STEER_BEFORE_COMPACT"})
	if err != nil || res.State != SubmitQueued {
		t.Fatalf("Submit(steering) = (%+v, %v), want SubmitQueued", res, err)
	}
	close(gate.release)

	select {
	case <-prov.summarizing:
	case <-time.After(10 * time.Second):
		t.Fatal("auto-compaction never reached the summarizer")
	}

	// While the summarizer is blocked, the steering prompt must already be a
	// durable user entry and no compaction checkpoint may be on disk yet.
	_, entries, err := store.LoadEntries(hh.binding.header.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	foundSteer := false
	for _, e := range entries {
		if _, isCompaction := e.Message.(agentcore.CompactionMessage); isCompaction {
			t.Fatal("a compaction checkpoint was persisted before the summary was produced")
		}
		if u, ok := e.Message.(agentcore.UserMessage); ok && agentcore.ContentToText(u.Content) == "STEER_BEFORE_COMPACT" {
			foundSteer = true
		}
	}
	if !foundSteer {
		t.Fatalf("steering prompt was not persisted before summarization: entries=%d", len(entries))
	}

	prov.releaseSummary()
	waitFor(t, "the compacting run to finish", func() bool { return log.count(isDoneFrame) == 1 })

	if len(hh.binding.agentCtx.Messages) == 0 {
		t.Fatal("context is empty after run")
	}
	if _, ok := hh.binding.agentCtx.Messages[0].(agentcore.CompactionMessage); !ok {
		t.Fatalf("context[0] = %T, want the compaction checkpoint", hh.binding.agentCtx.Messages[0])
	}
	if !compaction.HasAnchorableUser(hh.binding.agentCtx.Messages) {
		t.Fatal("compacted context has no anchorable user")
	}
	main, summary := prov.counts()
	if main != 2 || summary != 1 {
		t.Fatalf("provider calls = main %d, summary %d, want 2/1", main, summary)
	}
}

// TestAutoCompactionPersistFailureAbortsWithoutSummarizing verifies that a
// failed pre-compaction persist is permanent: no summarizer call, no checkpoint,
// and the original context stays installed.
func TestAutoCompactionPersistFailureAbortsWithoutSummarizing(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store := newFakeStore()
	store.failBranch = contextDeadlineErr("boom: disk full")
	prov := newAutoCompactProvider()
	h, err := New(Spec{
		Model:         "compact-test",
		ProviderName:  "compact-test",
		Provider:      prov,
		ContextWindow: autoCompactWindow,
		SessionStore:  store,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: prov.prompt}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "the run to end after the persist failure", func() bool { return log.count(isDoneFrame) == 1 })

	// The provider only records calls; a summarizer call would be call 2.
	if got := prov.requestCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 (no summarizer call after persist failure)", got)
	}
	var compactions []Compaction
	for _, ev := range log.snapshot() {
		if c, ok := ev.(Compaction); ok {
			compactions = append(compactions, c)
		}
	}
	if len(compactions) != 1 {
		t.Fatalf("Compaction frames = %d, want 1 permanent failure: %+v", len(compactions), compactions)
	}
	if compactions[0].Ev.Retrying || !strings.Contains(compactions[0].Ev.ErrorMessage, "disk full") {
		t.Fatalf("Compaction event = %+v, want a permanent persist failure", compactions[0].Ev)
	}
	for _, m := range hh.binding.agentCtx.Messages {
		if _, ok := m.(agentcore.CompactionMessage); ok {
			t.Fatal("a checkpoint was installed despite the persist failure")
		}
	}
}

// contextDeadlineErr is a tiny error helper so this file needs no extra wrapper
// type; the message is what the assertions match.
func contextDeadlineErr(msg string) error { return &stringError{msg: msg} }

type stringError struct{ msg string }

func (e *stringError) Error() string { return e.msg }

// TestRebuildPersistFailureLeavesContextAndFramesUntouched verifies the manual
// /rebuild path persists before rewriting and emits no ViewChanged/Compaction
// frames when that persistence fails.
func TestRebuildPersistFailureLeavesContextAndFramesUntouched(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store := newFakeStore()
	store.failBranch = contextDeadlineErr("boom: rebuild save failed")
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "fake",
		Provider:     &textReplyProvider{text: "## Goal\nrebuilt"},
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)
	hh.binding.agentCtx.Messages = fatMessages(40, 4000)
	before := len(hh.binding.agentCtx.Messages)

	if _, err := hh.Rebuild(context.Background()); err == nil || !strings.Contains(err.Error(), "rebuild save failed") {
		t.Fatalf("Rebuild error = %v, want the injected persistence failure", err)
	}
	if got := len(hh.binding.agentCtx.Messages); got != before {
		t.Fatalf("context length = %d, want %d (unchanged)", got, before)
	}
	if hh.binding.compacted {
		t.Fatal("compacted flag stayed set after a refused rebuild")
	}
	frames := log.snapshot()
	if got := len(viewFrames(frames)); got != 0 {
		t.Fatalf("ViewChanged frames = %d, want 0 after a refused rebuild", got)
	}
	if indexOfFrame(frames, func(ev Event) bool { _, ok := ev.(Compaction); return ok }) >= 0 {
		t.Fatal("Compaction frame emitted for a refused rebuild")
	}
}

// TestRebuildInstallPersistFailureRollsBack verifies the post-install persist
// failure of /rebuild restores the previous live context and publishes nothing.
func TestRebuildInstallPersistFailureRollsBack(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store := newFakeStore()
	store.failCompacted = contextDeadlineErr("boom: rebuild attach failed")
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "fake",
		Provider:     &textReplyProvider{text: "## Goal\nrebuilt"},
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)
	hh.binding.agentCtx.Messages = fatMessages(40, 4000)
	before := append(agentcore.MessageList(nil), hh.binding.agentCtx.Messages...)

	if _, err := hh.Rebuild(context.Background()); err == nil || !strings.Contains(err.Error(), "rebuild attach failed") {
		t.Fatalf("Rebuild error = %v, want the injected attach failure", err)
	}
	if got := len(hh.binding.agentCtx.Messages); got != len(before) {
		t.Fatalf("context length = %d, want %d after rollback", got, len(before))
	}
	if hh.binding.compacted {
		t.Fatal("compacted flag stayed set after a rolled-back rebuild")
	}
	frames := log.snapshot()
	if got := len(viewFrames(frames)); got != 0 {
		t.Fatalf("ViewChanged frames = %d, want 0 after a rolled-back rebuild", got)
	}
	if indexOfFrame(frames, func(ev Event) bool { _, ok := ev.(Compaction); return ok }) >= 0 {
		t.Fatal("Compaction frame emitted for a rolled-back rebuild")
	}
}

// followUpCompactProvider holds its first turn open until the test releases it,
// answers the follow-up turn with a huge reply (past the trigger and past
// KeepRecentTokens, so the follow-up user turn lands in the summarized prefix),
// and blocks inside the summarizer so the test can inspect the session file
// while the summary is in flight.
type followUpCompactProvider struct {
	mu             sync.Mutex
	mainCalls      int
	summaryCalls   int
	firstStarted   chan struct{}
	firstRelease   chan struct{}
	firstOnce      sync.Once
	releaseFirstOn sync.Once
	summarizing    chan struct{}
	summaryOnce    sync.Once
	release        chan struct{}
	releaseOnce    sync.Once
	bigChars       int
}

func newFollowUpCompactProvider(bigChars int) *followUpCompactProvider {
	return &followUpCompactProvider{
		firstStarted: make(chan struct{}),
		firstRelease: make(chan struct{}),
		summarizing:  make(chan struct{}),
		release:      make(chan struct{}),
		bigChars:     bigChars,
	}
}

func (p *followUpCompactProvider) Name() string             { return "compact-followup" }
func (p *followUpCompactProvider) Models() []provider.Model { return nil }

func (p *followUpCompactProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	if req.Context.SystemPrompt == compaction.SUMMARIZATION_SYSTEM_PROMPT {
		p.mu.Lock()
		p.summaryCalls++
		p.mu.Unlock()
		p.summaryOnce.Do(func() { close(p.summarizing) })
		select {
		case <-p.release:
			return textStream(ctx, "## Goal\ncompacted"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	p.mu.Lock()
	call := p.mainCalls
	p.mainCalls++
	p.mu.Unlock()
	if call == 0 {
		p.firstOnce.Do(func() { close(p.firstStarted) })
		select {
		case <-p.firstRelease:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return textStream(ctx, "short reply"), nil
	}
	if call == 1 {
		return textStream(ctx, strings.Repeat("b", p.bigChars)), nil
	}
	return textStream(ctx, "done"), nil
}

func (p *followUpCompactProvider) releaseFirst() {
	p.releaseFirstOn.Do(func() { close(p.firstRelease) })
}

func (p *followUpCompactProvider) releaseSummary() {
	p.releaseOnce.Do(func() { close(p.release) })
}

func (p *followUpCompactProvider) counts() (main, summary int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mainCalls, p.summaryCalls
}

// TestAutoCompactionPersistsQueuedFollowUpBeforeSummary pins the follow-up
// counterpart of the steering regression: a prompt queued at the settle seam
// (after the inner loop ends, before the next turn starts) must reach the
// session file as its own user entry before an automatic compaction summarizes
// the turn it is part of.
func TestAutoCompactionPersistsQueuedFollowUpBeforeSummary(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store := newFakeStore()
	prov := newFollowUpCompactProvider(84000)
	h, err := New(Spec{
		Model:         "compact-followup",
		ProviderName:  "compact-followup",
		Provider:      prov,
		ContextWindow: autoCompactWindow,
		SessionStore:  store,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	// Seeded context is ~14000 tokens: under the 24576 trigger after the first
	// small reply, over it once the follow-up turn's huge reply lands.
	hh.binding.agentCtx.Messages = agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("u", 28000))}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn,
			Content: agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("a", 28000))}},
	}

	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "initial"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit(initial) = (%+v, %v), want SubmitStarted", res, err)
	}
	select {
	case <-prov.firstStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("the first turn never started")
	}
	// Queue the follow-up prompt while the first turn is in flight: it is drained
	// at the loop's follow-up seam after the inner loop settles, becoming the next
	// turn's input (the exact path the incident's queued prompts took).
	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "FOLLOW_UP_PROMPT"}); err != nil || res.State != SubmitQueued {
		t.Fatalf("Submit(follow-up) = (%+v, %v), want SubmitQueued", res, err)
	}
	prov.releaseFirst()
	select {
	case <-prov.summarizing:
	case <-time.After(10 * time.Second):
		t.Fatal("auto-compaction never reached the summarizer")
	}

	// While the summarizer is blocked, the follow-up user prompt must already be
	// a durable user entry and no checkpoint may be on disk yet.
	_, entries, err := store.LoadEntries(hh.binding.header.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	foundFollowUp := false
	for _, e := range entries {
		if _, isCompaction := e.Message.(agentcore.CompactionMessage); isCompaction {
			t.Fatal("a compaction checkpoint was persisted before the summary was produced")
		}
		if u, ok := e.Message.(agentcore.UserMessage); ok && agentcore.ContentToText(u.Content) == "FOLLOW_UP_PROMPT" {
			foundFollowUp = true
		}
	}
	if !foundFollowUp {
		t.Fatalf("follow-up prompt was not persisted before summarization: entries=%d", len(entries))
	}

	prov.releaseSummary()
	waitFor(t, "the compacting run to finish", func() bool { return log.count(isDoneFrame) == 1 })
	if _, ok := hh.binding.agentCtx.Messages[0].(agentcore.CompactionMessage); !ok {
		t.Fatalf("context[0] = %T, want the compaction checkpoint", hh.binding.agentCtx.Messages[0])
	}
	if !compaction.HasAnchorableUser(hh.binding.agentCtx.Messages) {
		t.Fatal("compacted context has no anchorable user")
	}
	main, summary := prov.counts()
	if main != 2 || summary != 1 {
		t.Fatalf("provider calls = main %d, summary %d, want 2/1", main, summary)
	}
}

// TestResumeNormalizesMissingAnchor verifies a resumed session whose checkpoint
// is followed by an assistant-only tail gains exactly one durable anchor, persisted
// under the checkpoint, so the next model request carries it and a second resume
// does not duplicate it.
func TestResumeNormalizesMissingAnchor(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	now := time.Now().UTC()
	header := session.SessionHeader{ID: session.NewID(now), CreatedAt: now, UpdatedAt: now, Model: "test-model", Provider: "resume-test", SystemPrompt: "sys"}
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("ORIGINAL_ASK")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("work")}},
		agentcore.CompactionMessage{RoleField: agentcore.RoleCompaction, Summary: "the summary", CoveredMessages: 2},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("tail reply")}},
	}
	if _, err := store.AppendBranch(header, "", msgs); err != nil {
		t.Fatalf("AppendBranch: %v", err)
	}

	prov := &countingTextProvider{text: "after resume"}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "resume-test",
		Provider:     prov,
		ResumeID:     header.ID,
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New(resume): %v", err)
	}
	hh := h.(*agentHost)
	log := newEventLog(hh)
	t.Cleanup(func() { _ = h.Close(context.Background()) })

	ctxMsgs := hh.binding.agentCtx.Messages
	if len(ctxMsgs) != 3 {
		t.Fatalf("resumed context = %d messages, want checkpoint + anchor + tail: %+v", len(ctxMsgs), ctxMsgs)
	}
	anchor, ok := ctxMsgs[1].(agentcore.UserMessage)
	if !ok || !anchor.IsCompactionCarryForward() || agentcore.ContentToText(anchor.Content) != "ORIGINAL_ASK" {
		t.Fatalf("resumed context[1] = %#v, want carry-forward ORIGINAL_ASK", ctxMsgs[1])
	}
	if hh.binding.curLeaf == "" {
		t.Fatal("resumed leaf is empty after anchor persistence")
	}

	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "next question"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "the resumed run to finish", func() bool { return log.count(isDoneFrame) == 1 })
	if got := prov.callCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}

	// Re-open the session: the anchor is already in the tail, so a second resume
	// is a no-op and carries exactly one anchor.
	prov2 := &countingTextProvider{text: "again"}
	h2, err := New(Spec{
		Model:        "test-model",
		ProviderName: "resume-test",
		Provider:     prov2,
		ResumeID:     header.ID,
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New(resume again): %v", err)
	}
	t.Cleanup(func() { _ = h2.Close(context.Background()) })
	hh2 := h2.(*agentHost)
	n := 0
	for _, m := range hh2.binding.agentCtx.Messages {
		if u, ok := m.(agentcore.UserMessage); ok && u.IsCompactionCarryForward() {
			n++
			if got := agentcore.ContentToText(u.Content); got != "ORIGINAL_ASK" {
				t.Errorf("second resume anchor = %q, want ORIGINAL_ASK", got)
			}
		}
	}
	if n != 1 {
		t.Fatalf("second resume carry-forward anchors = %d, want 1: %+v", n, hh2.binding.agentCtx.Messages)
	}
}

// countingTextProvider is textReplyProvider with a call counter, so the resume
// test can assert the provider was reached exactly once.
type countingTextProvider struct {
	text  string
	calls int
	mu    sync.Mutex
}

func (p *countingTextProvider) Name() string             { return "counting-text" }
func (p *countingTextProvider) Models() []provider.Model { return nil }

func (p *countingTextProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	return textStream(ctx, p.text), nil
}

func (p *countingTextProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}
