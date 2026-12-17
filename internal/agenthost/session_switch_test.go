package agenthost

// Tests for the round-1 review fixes around session switches, the replayed
// history and the concurrency of configuration write-back:
//
//   - /new resets the context-usage readout and /resume derives it from the
//     resumed context, instead of reporting the previous session's figures;
//   - SessionView()/Reload views replay the pre-checkpoint prefix followed by
//     the live context, so turns produced after a resume are never dropped;
//   - the resume hint is computed off stateMu (the store's Exists does os.Stat);
//   - a session switch carries the reloaded skill set, not the launch-time one;
//   - turnConfigFromLive merges only the fields a command changed onto the
//     freshly loaded generation, so a concurrent reload is never reverted.

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/session"
)

// TestSessionSwitchResetsUsage proves /new starts with no context readout and
// /resume derives one from the resumed context. Before the fix, switchSession
// left h.usageInfo alone and the new session reported the old session's tokens.
func TestSessionSwitchResetsUsage(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store := newFakeStore()
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "answer"},
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)
	ctx := context.Background()

	if res, err := h.Submit(ctx, SubmitRequest{Raw: "hello"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "the run to finish", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	after := h.Snapshot().Usage
	if !after.Known || after.Used == 0 {
		t.Fatalf("Usage after a run = %+v, want Known and Used > 0", after)
	}

	res, err := h.NewSession(ctx)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if got := res.View.Snapshot.Usage; got != (UsageInfo{}) {
		t.Fatalf("Usage after /new = %+v, want the zero value (a fresh session has no context)", got)
	}
	if got := h.Snapshot().Usage; got != (UsageInfo{}) {
		t.Fatalf("Snapshot.Usage after /new = %+v, want the zero value", got)
	}

	// Seed a stored session and resume it: the readout is derived from that
	// conversation rather than left at zero or carried from the prior session.
	seeded := []agentcore.Message{userMsg("older turn")}
	if _, err := store.AppendBranch(storeHeader("resumed-target"), "", seeded); err != nil {
		t.Fatalf("seed stored session: %v", err)
	}
	resumed, err := h.Resume(ctx, "resumed-target")
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	want := usageForMessages(seeded)
	if got := resumed.View.Snapshot.Usage; got != want {
		t.Fatalf("Usage after /resume = %+v, want %+v computed from the resumed context", got, want)
	}
	if !want.Known || want.Used == 0 {
		t.Fatalf("fixture: usageForMessages(seeded) = %+v, want Known and Used > 0", want)
	}
}

// TestResumedHistoryTracksNewTurns proves a resumed session's replay grows with
// the live context. Before the fix the startup snapshot was returned forever, so
// turns produced after the resume were missing from SessionView and /reload.
func TestResumedHistoryTracksNewTurns(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store := newFakeStore()
	header := storeHeader("resume-session")
	msgs := agentcore.MessageList{
		userMsg("first"),
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("second")}},
		compactionMsg("the summary", 2),
		userMsg("third"),
	}
	if _, err := store.AppendBranch(header, "", msgs); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "fourth"},
		ResumeID:     header.ID,
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New(resume): %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "fifth"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	waitFor(t, "the resumed run to finish", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})

	view, err := h.SessionView()
	if err != nil {
		t.Fatalf("SessionView: %v", err)
	}
	// 4 seeded messages + the new user prompt + the assistant reply.
	if len(view.History) != 6 {
		t.Fatalf("SessionView.History has %d messages, want 6 (seed + new turn)", len(view.History))
	}
	if _, ok := view.History[5].(agentcore.AssistantMessage); !ok {
		t.Fatalf("SessionView.History[5] is %T, want the new assistant reply", view.History[5])
	}
	if got := agentcore.ContentToText(view.History[5].(agentcore.AssistantMessage).Content); got != "fourth" {
		t.Fatalf("last history text = %q, want the reply produced after the resume", got)
	}
	// The prefix still starts with the pre-checkpoint conversation.
	if got := agentcore.ContentToText(view.History[0].(agentcore.UserMessage).Content); got != "first" {
		t.Fatalf("history prefix changed: first message is %q, want first", got)
	}
	if hh.replayPrefix == nil {
		t.Fatal("the resumed binding lost its replay prefix")
	}
}

// blockingExistsStore blocks the first Exists call until release, so a test can
// observe whether stateMu is held across the disk check.
type blockingExistsStore struct {
	SessionStore
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingExistsStore) Exists(id string) bool {
	if b.armed.Load() {
		b.once.Do(func() {
			close(b.entered)
			<-b.release
		})
	}
	return b.SessionStore.Exists(id)
}

// TestResumeHintOffLock proves the resume hint's store check runs outside
// stateMu: while Exists is parked, a lock-taking host call (Cancel) still
// completes instead of waiting for the filesystem.
func TestResumeHintOffLock(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	inner := newFakeStore()
	store := &blockingExistsStore{
		SessionStore: inner,
		entered:      make(chan struct{}),
		release:      make(chan struct{}),
	}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		SessionStore: store,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	// Seed an outgoing message so persist has work to do (and recomputes the
	// hint) before the switch assembles.
	hh.binding.agentCtx.Messages = agentcore.MessageList{userMsg("unsaved tail")}

	store.armed.Store(true)
	done := make(chan error, 1)
	go func() {
		_, err := h.NewSession(context.Background())
		done <- err
	}()
	select {
	case <-store.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the store's Exists was never called")
	}

	// stateMu must be free while Exists is parked: Cancel takes it and must
	// return promptly.
	cancelDone := make(chan bool, 1)
	go func() { cancelDone <- h.Cancel() }()
	select {
	case <-cancelDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Cancel blocked while store.Exists was parked: stateMu is held across the disk check")
	}

	close(store.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("NewSession did not finish after the store was released")
	}
}

// TestSessionSwitchCarriesReloadedSkills proves /new and /resume carry the
// current (possibly reloaded) skill set instead of resurrecting Spec.Skills.
func TestSessionSwitchCarriesReloadedSkills(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "ok"},
		Skills:       []*runtime.Skill{skillFixture("alpha")},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)

	if _, err := hh.applyReload(ReloadOutcome{Env: run.Env{
		Skills: []*runtime.Skill{skillFixture("alpha"), skillFixture("beta")},
	}}); err != nil {
		t.Fatalf("applyReload: %v", err)
	}
	if got := len(h.ListSkills()); got != 2 {
		t.Fatalf("skills after reload = %d, want 2", got)
	}
	if _, err := h.NewSession(context.Background()); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	names := map[string]bool{}
	for _, s := range h.ListSkills() {
		names[s.Name] = true
	}
	if !names["alpha"] || !names["beta"] {
		t.Fatalf("skills after /new = %v, want the reloaded set [alpha beta]", names)
	}
}

// TestTurnConfigFromLiveMergesOntoNewerGeneration proves the delta merge: a
// command's change is applied on top of the freshly loaded generation, so a
// concurrent reload that moved the model/endpoint/catalog is not reverted.
func TestTurnConfigFromLiveMergesOntoNewerGeneration(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	hh := newTestHost(t)

	// The command read live/baseline from the pre-reload generation and changed
	// only the thinking level.
	live, baseline := hh.commandLive()
	live.ThinkingLevel = agentcore.ThinkingHigh

	// In between, a reload installed a newer generation.
	prev := hh.desired.Load()
	newer := *prev
	newer.Model = "reloaded-model"
	newer.ProviderName = "reloaded-provider"
	newer.BaseURL = "https://reloaded.example/v1"
	newer.Protocol = "anthropic"
	newer.Thinking = agentcore.ThinkingLow
	newer.Fetched = []ModelChoice{{Provider: "reloaded-provider", ID: "m1", Label: "m1"}}
	newer.FetchedAt = time.Now()

	next, changed := hh.turnConfigFromLive(live, baseline, &newer)
	if !changed || next == nil {
		t.Fatal("turnConfigFromLive reported no change for a thinking-level edit")
	}
	if next.Model != "reloaded-model" {
		t.Errorf("next.Model = %q, want the reloaded model (stale live must not overwrite it)", next.Model)
	}
	if next.ProviderName != "reloaded-provider" {
		t.Errorf("next.ProviderName = %q, want the reloaded provider", next.ProviderName)
	}
	if next.BaseURL != "https://reloaded.example/v1" || next.Protocol != "anthropic" {
		t.Errorf("next endpoint = (%q, %q), want the reloaded values", next.BaseURL, next.Protocol)
	}
	if len(next.Fetched) != 1 || next.Fetched[0].ID != "m1" {
		t.Errorf("next.Fetched = %+v, want the reloaded catalog", next.Fetched)
	}
	if next.Thinking != agentcore.ThinkingHigh {
		t.Errorf("next.Thinking = %q, want the command's high", next.Thinking)
	}

	// A model switch resolves the plan for the merged generation.
	live2, baseline2 := hh.commandLive()
	live2.Model = "switched-model"
	live2.ProviderName = "test-provider"
	next2, changed2 := hh.turnConfigFromLive(live2, baseline2, &newer)
	if !changed2 {
		t.Fatal("turnConfigFromLive reported no change for a model switch")
	}
	if next2.Plan.Model != "switched-model" {
		t.Errorf("next2.Plan.Model = %q, want a plan resolved for the switched model", next2.Plan.Model)
	}
	if next2.BaseURL != "https://reloaded.example/v1" {
		t.Errorf("next2.BaseURL = %q, want the reloaded endpoint preserved", next2.BaseURL)
	}
}

// TestConfigCommandDoesNotRevertConcurrentReload drives a configuration write
// through the host with a barrier between its read of the desired generation and
// its commit, and releases a reload inside that window. Before the rebase fix
// the commit copied the whole stale live configuration onto the new generation,
// silently reverting the reload's model, endpoint, protocol and compaction plan.
func TestConfigCommandDoesNotRevertConcurrentReload(t *testing.T) {
	cases := []struct {
		name         string
		run          func(*agentHost) error
		wantModel    string
		wantProvider string // empty skips the provider and thinking checks
		wantPlan     bool
	}{
		{
			name: "SetThinking",
			run: func(h *agentHost) error {
				_, err := h.SetThinking(context.Background(), agentcore.ThinkingHigh)
				return err
			},
			wantModel:    "reloaded-model",
			wantProvider: "reloaded-provider",
		},
		{
			name: "Invoke /think",
			run: func(h *agentHost) error {
				_, err := h.Invoke(context.Background(), "/think high")
				return err
			},
			wantModel:    "reloaded-model",
			wantProvider: "reloaded-provider",
		},
		{
			name: "SetModel",
			run: func(h *agentHost) error {
				_, err := h.SetModel(context.Background(), "openai/gpt-4o")
				return err
			},
			wantModel: "openai/gpt-4o",
			wantPlan:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PIGO_HOME", t.TempDir())
			reloader := newFakeReloader()
			reloader.setOutcome(ReloadOutcome{
				Env: run.Env{
					Tools:        []agentcore.AgentTool{namedTool{"reloaded_tool"}},
					Provider:     &textReplyProvider{text: "ok"},
					ProviderName: "reloaded-provider",
					SysPrompt:    "reloaded prompt",
				},
				Settings: run.ReloadSettings{
					Model:    "reloaded-model",
					BaseURL:  "https://reloaded.example/v1",
					Protocol: "anthropic",
					Thinking: string(agentcore.ThinkingLow),
				},
				Summary: []string{"reloaded from disk"},
			}, nil)

			entered := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			h, err := New(Spec{
				Model:         "test-model",
				ProviderName:  "test-provider",
				ThinkingLevel: agentcore.ThinkingMedium,
				Provider:      &textReplyProvider{text: "ok"},
				SessionStore:  newFakeStore(),
				Reloader:      reloader,
				CommandCommitBarrier: func() {
					once.Do(func() { close(entered) })
					<-release
				},
			}, nil)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			t.Cleanup(func() { _ = h.Close(context.Background()) })
			hh := h.(*agentHost)

			done := make(chan error, 1)
			go func() { done <- tc.run(hh) }()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the configuration write never reached its commit barrier")
			}

			// The reload completes while the write is parked between its read of
			// the desired generation and the commit of its delta.
			if _, err := h.Reload(context.Background()); err != nil {
				t.Fatalf("Reload while the write was parked: %v", err)
			}
			if got := hh.desired.Load(); got.Model != "reloaded-model" || got.BaseURL != "https://reloaded.example/v1" {
				t.Fatalf("reload did not install its generation: %+v", got)
			}

			close(release)
			if err := <-done; err != nil {
				t.Fatalf("configuration write: %v", err)
			}

			got := hh.desired.Load()
			if got.Model != tc.wantModel {
				t.Errorf("desired.Model = %q, want %q", got.Model, tc.wantModel)
			}
			if tc.wantProvider != "" && got.ProviderName != tc.wantProvider {
				t.Errorf("desired.ProviderName = %q, want %q (the reload's provider was reverted)", got.ProviderName, tc.wantProvider)
			}
			if got.BaseURL != "https://reloaded.example/v1" {
				t.Errorf("desired.BaseURL = %q, want the reloaded endpoint preserved", got.BaseURL)
			}
			if got.Protocol != "anthropic" {
				t.Errorf("desired.Protocol = %q, want the reloaded protocol preserved", got.Protocol)
			}
			if tc.wantProvider != "" && got.Thinking != agentcore.ThinkingHigh {
				t.Errorf("desired.Thinking = %q, want the command's high preserved on the reloaded generation", got.Thinking)
			}
			if tc.wantPlan && got.Plan.Model != tc.wantModel {
				t.Errorf("desired.Plan.Model = %q, want a plan resolved for the merged model %q", got.Plan.Model, tc.wantModel)
			}
		})
	}
}

// storeHeader builds a minimal session header for a seeded store entry.
func storeHeader(id string) session.SessionHeader {
	now := time.Now().UTC()
	return session.SessionHeader{
		ID:        id,
		CreatedAt: now,
		UpdatedAt: now,
		Model:     "test-model",
		Provider:  "test-provider",
	}
}
