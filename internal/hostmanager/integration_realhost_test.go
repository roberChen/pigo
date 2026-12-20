// This file holds the live-host integration contract tests (spec-host-standard-
// interface §4.3, §4.8, §6.4, §11): the manager driven end to end against a
// *real* agenthost, a real session store on disk and a loopback model endpoint.
//
// The fake-host contract tests prove the manager's own state machine; these
// prove the wiring that only a real host can show: an id the manager handed out
// becomes the id on disk, a persisted transcript reloads under the same id with
// its history, and cancel/close release a run that is genuinely parked in a
// provider stream.
package hostmanager

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/provider"
)

const (
	loopProviderName = "loopintegration"
	loopModelID      = "loop-model"
	loopAPIKey       = "test-key"
)

// loopLLM is a loopback OpenAI-compatible endpoint that answers with a scripted
// assistant text and can hold a request open mid-stream so a cancel has
// something real to interrupt.
type loopLLM struct {
	srv *httptest.Server

	mu     sync.Mutex
	chats  int
	bodies []string
	reply  string
	// hold, when non-nil, parks the chat handler until it is closed or the
	// request is cancelled; entered is closed when such a request arrives.
	hold    chan struct{}
	entered chan struct{}
}

func newLoopLLM(t *testing.T) *loopLLM {
	t.Helper()
	l := &loopLLM{reply: "hello from pigo"}
	l.srv = httptest.NewServer(http.HandlerFunc(l.serve))
	t.Cleanup(l.srv.Close)
	return l
}

func (l *loopLLM) baseURL() string { return l.srv.URL + "/v1" }

func (l *loopLLM) setReply(text string) {
	l.mu.Lock()
	l.reply = text
	l.mu.Unlock()
}

// gateNext parks the next chat completion until release is called and returns a
// channel closed once that request has arrived.
func (l *loopLLM) gateNext() (entered chan struct{}, release func()) {
	entered = make(chan struct{})
	hold := make(chan struct{})
	l.mu.Lock()
	l.hold, l.entered = hold, entered
	l.mu.Unlock()
	var once sync.Once
	return entered, func() { once.Do(func() { close(hold) }) }
}

func (l *loopLLM) chatCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.chats
}

func (l *loopLLM) requestBody(n int) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n <= 0 || n > len(l.bodies) {
		return ""
	}
	return l.bodies[n-1]
}

func (l *loopLLM) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]string{{"id": loopModelID}},
		})
		return
	}
	body, _ := io.ReadAll(r.Body)
	l.mu.Lock()
	l.chats++
	n := l.chats
	l.bodies = append(l.bodies, string(body))
	// The gate is one-shot: taking it clears it, so a later request is served
	// normally and the entered channel is closed exactly once.
	reply, hold, entered := l.reply, l.hold, l.entered
	l.hold, l.entered = nil, nil
	l.mu.Unlock()

	if hold != nil {
		close(entered)
		select {
		case <-hold:
		case <-r.Context().Done():
			// The client cancelled: end without a terminal chunk, exactly like a
			// dropped upstream connection.
			return
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	half := len(reply) / 2
	fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":%q}}]}\n\n",
		n, loopModelID, reply[:half])
	if flusher != nil {
		flusher.Flush()
	}
	fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n",
		n, loopModelID, reply[half:])
	fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n", n, loopModelID)
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

// realHostFactory is a SpecFactory that builds real agenthosts whose provider is
// the loopback endpoint.
type realHostFactory struct {
	baseURL string

	mu    sync.Mutex
	cfgs  []SessionConfig
	hosts []agenthost.Host
}

func (f *realHostFactory) NewSession(_ context.Context, cfg SessionConfig) (agenthost.Host, error) {
	spec := agenthost.Spec{
		Model:             loopModelID,
		ProviderName:      loopProviderName,
		Provider:          provider.NewOpenAICompatibleProvider(f.baseURL, nil),
		BaseURL:           f.baseURL,
		APIKey:            loopAPIKey,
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
	h, err := agenthost.New(spec, cfg.Prompter)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.cfgs = append(f.cfgs, cfg)
	f.hosts = append(f.hosts, h)
	f.mu.Unlock()
	return h, nil
}

// newRealHostFixture wires a manager to a real factory, a real session store
// under a private PIGO_HOME, and the wall clock (the agenthost runs real
// goroutines and real timers, so the fake clock would only skew them).
func newRealHostFixture(t *testing.T, srv *loopLLM, sessionsDir string, mutate ...func(*Config)) (*fixture, *realHostFactory) {
	t.Helper()
	factory := &realHostFactory{baseURL: srv.baseURL()}
	cfg := func(c *Config) {
		c.SessionsDir = sessionsDir
		c.Factory = factory
		c.Clock = systemClock{}
		c.Approve = true
		c.SessionCloseGrace = 15 * time.Second
		c.Diagf = func(format string, args ...any) { t.Logf("hostmanager diag: "+format, args...) }
	}
	f := newFixture(t, append([]func(*Config){cfg}, mutate...)...)
	return f, factory
}

// TestIntegrationRealHostTurnCancelCloseResume is the live-host end-to-end
// contract: a real turn produces text.delta frames up to a clean done, a cancel
// interrupts a parked provider stream, close persists the transcript under the
// id the manager handed out, and a fresh manager reloads that id with its
// history — the resume talking to the model with the earlier conversation.
func TestIntegrationRealHostTurnCancelCloseResume(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	sessionsDir := filepath.Join(home, "sessions")

	// The manager resolves custom providers through the registry, so the loopback
	// endpoint is registered under a private name for the length of the test.
	presets := []provider.PresetModel{{ID: loopModelID, DisplayName: loopModelID}}
	if err := provider.RegisterCustomProvider(provider.ProviderSpec{
		Name:           loopProviderName,
		Protocol:       provider.ProtocolOpenAI,
		DefaultBaseURL: "http://127.0.0.1:1/v1",
	}, presets, loopAPIKey); err != nil {
		t.Fatalf("RegisterCustomProvider: %v", err)
	}
	t.Cleanup(func() { provider.UnregisterCustomProvider(loopProviderName) })

	srv := newLoopLLM(t)
	f, _ := newRealHostFixture(t, srv, sessionsDir)
	lease := f.localLease()

	// ---- create -------------------------------------------------------------
	created := f.create(lease)
	id := created.Session.ID
	if id == "" {
		t.Fatal("create returned an empty session id")
	}
	if created.Session.Cwd != f.cwd {
		t.Fatalf("created cwd = %q, want the startup cwd %q", created.Session.Cwd, f.cwd)
	}
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no live subscription")
	}

	// ---- one real turn ------------------------------------------------------
	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: id, Text: "ping", ClientPromptID: "p1",
	}); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	frames := collectUntilDone(t, sub, 20*time.Second)
	if got := frameTypes(frames); !containsString(got, hostapi.EventTypeRunStarted) || !containsString(got, hostapi.EventTypeDone) {
		t.Fatalf("first turn frames = %v, want run.started … done", got)
	}
	if text := textDeltas(t, frames); text != "hello from pigo" {
		t.Fatalf("streamed text = %q, want the loopback reply %q", text, "hello from pigo")
	}
	var done hostapi.WireDoneData
	eventData(t, doneFrame(t, frames), &done)
	if done.Error != nil {
		t.Fatalf("done error = %+v, want a clean turn", done.Error)
	}
	if done.SaveWarning != nil {
		t.Fatalf("done saveWarning = %+v, want none: the real store is writable", done.SaveWarning)
	}
	if got := srv.chatCount(); got != 1 {
		t.Fatalf("chat requests after one turn = %d, want 1", got)
	}
	if body := srv.requestBody(1); !strings.Contains(body, "ping") {
		t.Fatalf("the model request did not carry the prompt: %.300s", body)
	}
	// (The id the host reports in its own snapshot is pinned separately by
	// TestIntegrationCreateIDIsTheHostSessionID.)
	state := stateOf(t, f, lease, id)
	if state.Snapshot.Session.ID == "" {
		t.Fatal("session.state reports no session id")
	}
	if state.Snapshot.Running {
		t.Fatal("a session that finished its turn is still running")
	}

	// ---- a cancel interrupts a parked provider stream -----------------------
	entered, release := srv.gateNext()
	defer release()
	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: id, Text: "hang", ClientPromptID: "p2",
	}); err != nil {
		t.Fatalf("prompt while parked: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		t.Fatal("the second prompt never reached the model")
	}
	waitFor(t, func() bool { return stateOf(t, f, lease, id).Snapshot.Running })
	cancelRes := f.mustCall(lease, hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireCancelResult)
	if !cancelRes.Cancelled {
		t.Fatalf("cancel = %+v, want cancelled=true", cancelRes)
	}
	// The cancelled run still ends with a done frame: a client never has to guess
	// whether the run is over.
	cancelFrames := collectUntilDone(t, sub, 20*time.Second)
	if doneFrame(t, cancelFrames) == nil {
		t.Fatalf("no done frame after cancel: %v", frameTypes(cancelFrames))
	}
	waitFor(t, func() bool { return !stateOf(t, f, lease, id).Snapshot.Running })
	release()

	// ---- close persists the transcript under the manager's id ---------------
	closeRes := f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireCloseResult)
	if !closeRes.OK {
		t.Fatalf("close = %+v, want ok", closeRes)
	}
	if closeRes.ResumeHint == "" {
		t.Fatal("close returned no resume hint")
	}
	if closeRes.SaveWarning != nil {
		t.Fatalf("close saveWarning = %+v, want none", closeRes.SaveWarning)
	}
	if f.m.session(id) != nil {
		t.Fatal("the closed session is still registered")
	}
	// The transcript on disk is named by the host's own session id, and the resume
	// hint names the same id: that is what a client can `--resume` later.
	// (TestIntegrationCreateIDIsTheHostSessionID pins that this id is also the one
	// session.create handed out.)
	persistedID := onlyPersistedID(t, f, lease)
	transcript := filepath.Join(sessionsDir, persistedID+".jsonl")
	header, err := f.m.store.LoadHeader(persistedID)
	if err != nil {
		t.Fatalf("load the persisted transcript %s: %v", transcript, err)
	}
	if header.ID != persistedID || header.Model == "" {
		t.Fatalf("persisted header = %+v, want a real header for %s", header, persistedID)
	}
	if !strings.Contains(closeRes.ResumeHint, persistedID) {
		t.Fatalf("close resumeHint = %q, want it to name the persisted id %q", closeRes.ResumeHint, persistedID)
	}

	// ---- a fresh manager reloads that id with its history --------------------
	f2, factory2 := newRealHostFixture(t, srv, sessionsDir)
	lease2 := f2.localLease()
	resumed := resumeResult(t, f2, lease2, hostapi.WireSessionResumeParams{
		SessionID: persistedID, Mode: hostapi.ResumeModeOwner,
		IncludeHistory: ptrBool(true), Subscribe: ptrBool(false),
	})
	if resumed.Role != hostapi.RoleOwner {
		t.Fatalf("resume role = %q, want owner", resumed.Role)
	}
	if resumed.State.Snapshot.Session.ID != persistedID {
		t.Fatalf("resume reports id %q, want the persisted %q", resumed.State.Snapshot.Session.ID, persistedID)
	}
	if resumed.History == nil || len(*resumed.History) == 0 {
		t.Fatal("resume returned no history for a session that completed two turns")
	}
	historyText := joinedMessageText(*resumed.History)
	if !strings.Contains(historyText, "ping") {
		t.Fatalf("replayed history does not contain the persisted prompt: %q", historyText)
	}
	if !strings.Contains(historyText, "hello from pigo") {
		t.Fatalf("replayed history does not contain the persisted answer: %q", historyText)
	}
	factory2.mu.Lock()
	var resumedWith string
	for _, cfg := range factory2.cfgs {
		if cfg.SessionID == persistedID && cfg.Resume {
			resumedWith = cfg.SessionID
		}
	}
	factory2.mu.Unlock()
	if resumedWith != persistedID {
		t.Fatalf("the factory was never asked to resume %q (got %q)", persistedID, resumedWith)
	}

	// The reloaded session keeps working, and its next request carries the earlier
	// conversation: this is the same session, not a look-alike.
	before := srv.chatCount()
	if _, err := f2.call(lease2, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: persistedID, Text: "again", ClientPromptID: "p3",
	}); err != nil {
		t.Fatalf("prompt on the resumed session: %v", err)
	}
	waitFor(t, func() bool { return srv.chatCount() > before })
	if body := srv.requestBody(before + 1); !strings.Contains(body, "ping") || !strings.Contains(body, "again") {
		t.Fatalf("the resumed session's request lost the earlier conversation: %.300s", body)
	}
	waitFor(t, func() bool { return !stateOf(t, f2, lease2, persistedID).Snapshot.Running })
	if closeRes2 := f2.mustCall(lease2, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: persistedID}).(hostapi.WireCloseResult); !closeRes2.OK {
		t.Fatalf("close of the resumed session = %+v", closeRes2)
	}
}

// onlyPersistedID returns the single id session.list reports from the store
// (the sessions this test's manager has no live session for).
func onlyPersistedID(t *testing.T, f *fixture, lease string) string {
	t.Helper()
	res := f.mustCall(lease, hostapi.MethodSessionList, hostapi.WireSessionListParams{}).(hostapi.WireListSessionsResult)
	if len(res.Sessions) != 1 {
		t.Fatalf("session.list after close = %+v, want exactly one persisted session", res.Sessions)
	}
	return res.Sessions[0].ID
}

// TestIntegrationCreateIDIsTheHostSessionID pins the one id a client is given:
// the id session.create returns must be the id the runtime runs under — the id
// in the session's own state, the name of the transcript on disk, and the id a
// later session.resume accepts (§4.3, §6.4, §6.1). A client that only ever sees
// the wire id must be able to close a session and resume it again.
func TestIntegrationCreateIDIsTheHostSessionID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	sessionsDir := filepath.Join(home, "sessions")
	presets := []provider.PresetModel{{ID: loopModelID, DisplayName: loopModelID}}
	if err := provider.RegisterCustomProvider(provider.ProviderSpec{
		Name:           loopProviderName,
		Protocol:       provider.ProtocolOpenAI,
		DefaultBaseURL: "http://127.0.0.1:1/v1",
	}, presets, loopAPIKey); err != nil {
		t.Fatalf("RegisterCustomProvider: %v", err)
	}
	t.Cleanup(func() { provider.UnregisterCustomProvider(loopProviderName) })

	srv := newLoopLLM(t)
	f, _ := newRealHostFixture(t, srv, sessionsDir)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID

	// One response, one id: the create result's session.id and the snapshot inside
	// its own state must agree.
	if got := created.State.Snapshot.Session.ID; got != id {
		t.Fatalf("create handed out id %q while the same response's state reports %q: "+
			"the manager's allocated id is not the id the host runs under (Spec has no SessionID, and neither "+
			"factory adopts cfg.SessionID for a fresh session)", id, got)
	}
	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: id, Text: "ping", ClientPromptID: "p1",
	}); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	waitFor(t, func() bool { return srv.chatCount() >= 1 })
	f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})

	// The transcript must be on disk under the id the client was given…
	if _, err := os.Stat(filepath.Join(sessionsDir, id+".jsonl")); err != nil {
		entries, _ := os.ReadDir(sessionsDir)
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("no transcript at %s after close (store holds %v): the client-known id cannot be resumed", id+".jsonl", names)
	}
	// …and resuming it must work.
	resumed := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner,
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	if resumed.State.Snapshot.Session.ID != id {
		t.Fatalf("resumed id = %q, want %q", resumed.State.Snapshot.Session.ID, id)
	}
}

// collectUntilDone reads frames until a done frame, failing on the deadline.
func collectUntilDone(t *testing.T, sub *Subscription, timeout time.Duration) []OutFrame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var out []OutFrame
	for {
		fr, err := sub.Next(ctx)
		if err != nil {
			t.Fatalf("waiting for a done frame (saw %v): %v", eventTypes(out), err)
		}
		out = append(out, fr)
		if fr.Event != nil && fr.Event.Type == hostapi.EventTypeDone {
			return out
		}
	}
}

func frameTypes(frames []OutFrame) []string { return eventTypes(frames) }

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// textDeltas concatenates every text.delta payload in order.
func textDeltas(t *testing.T, frames []OutFrame) string {
	t.Helper()
	var sb strings.Builder
	for _, fr := range frames {
		if fr.Event == nil || fr.Event.Type != hostapi.EventTypeTextDelta {
			continue
		}
		var d hostapi.WireTextDeltaData
		eventData(t, fr.Event, &d)
		sb.WriteString(d.Delta)
	}
	return sb.String()
}

func doneFrame(t *testing.T, frames []OutFrame) *hostapi.WireEvent {
	t.Helper()
	for _, fr := range frames {
		if fr.Event != nil && fr.Event.Type == hostapi.EventTypeDone {
			return fr.Event
		}
	}
	return nil
}

// joinedMessageText flattens the text blocks of a replayed history page.
func joinedMessageText(msgs []hostapi.WireMessage) string {
	var sb strings.Builder
	for _, m := range msgs {
		for _, c := range m.Content {
			if c.Type == "text" && c.Text != "" {
				sb.WriteString(c.Text)
				sb.WriteString("\n")
			}
		}
	}
	return sb.String()
}
