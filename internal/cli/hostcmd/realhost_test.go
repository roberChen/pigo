// This file is the live-host half of the hostcmd harness: a loopback
// OpenAI-compatible endpoint that answers with scripted SSE text and can hold a
// request open mid-stream, plus a SpecFactory that builds real agenthosts on top
// of it (the shape internal/hostmanager/integration_realhost_test.go uses).
//
// The tests that need production's own streaming, persistence and queueing —
// resume a persisted transcript, observe and adopt a running turn, queue a
// second prompt, cancel a parked stream — use this fixture, because a scripted
// host would only prove the test's own event sequence.
package hostcmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostmanager"
	"github.com/roberChen/pigo/internal/hostserver"
	"github.com/roberChen/pigo/internal/provider"
)

const (
	realProviderName = "hostcmdloop"
	realModelID      = "hostcmd-model"
	realAPIKey       = "test-key"
)

// loopLLM is a loopback OpenAI-compatible endpoint. It holds one configured
// request open mid-stream so a test can synchronise on "the turn is running"
// without a sleep, and it can cancel that request from the client side (a
// cancelled run closes the connection).
type loopLLM struct {
	srv *httptest.Server

	mu      sync.Mutex
	chats   int
	reply   string
	bodies  []string
	hold    chan struct{}
	entered chan struct{}
	// midHold/midEntered park a request *after* its first delta was flushed,
	// which is the shape a late attach has to reconstruct: the host has already
	// streamed part of the reply and holds the rest.
	midHold    chan struct{}
	midEntered chan struct{}
}

func newLoopLLM(t *testing.T) *loopLLM {
	t.Helper()
	l := &loopLLM{reply: "hello from the model"}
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
// channel that receives once that request has arrived.
func (l *loopLLM) gateNext() (entered chan struct{}, release func()) {
	entered = make(chan struct{})
	hold := make(chan struct{})
	l.mu.Lock()
	l.hold, l.entered = hold, entered
	l.mu.Unlock()
	var once sync.Once
	return entered, func() { once.Do(func() { close(hold) }) }
}

// gateMidStream parks the next chat completion after its first delta has been
// written and flushed, so a test can attach to a turn whose reply is already
// half-streamed. It returns a channel that receives once that first delta is on
// the wire and a release func that lets the rest of the reply through.
func (l *loopLLM) gateMidStream() (streamed chan struct{}, release func()) {
	streamed = make(chan struct{})
	hold := make(chan struct{})
	l.mu.Lock()
	l.midHold, l.midEntered = hold, streamed
	l.mu.Unlock()
	var once sync.Once
	return streamed, func() { once.Do(func() { close(hold) }) }
}

// requestBodies returns the chat-completion request bodies in arrival order, so a
// test can assert what the model was actually sent.
func (l *loopLLM) requestBodies() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.bodies...)
}

func (l *loopLLM) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]string{{"id": realModelID}},
		})
		return
	}
	body, _ := io.ReadAll(r.Body)
	l.mu.Lock()
	l.bodies = append(l.bodies, string(body))
	l.chats++
	n := l.chats
	reply, hold, entered := l.reply, l.hold, l.entered
	midHold, midEntered := l.midHold, l.midEntered
	// The gates are one-shot: taking one clears it, so a later request is served
	// normally and the entered channel fires exactly once.
	l.hold, l.entered = nil, nil
	l.midHold, l.midEntered = nil, nil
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
		n, realModelID, reply[:half])
	if flusher != nil {
		flusher.Flush()
	}
	if midHold != nil {
		// The first delta is out: hold the rest until the test says so. This is
		// the state a late attach has to reconstruct from history + partial.
		close(midEntered)
		select {
		case <-midHold:
		case <-r.Context().Done():
			return
		}
	}
	fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n",
		n, realModelID, reply[half:])
	fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n", n, realModelID)
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

// realFactory builds real agenthosts whose provider is the loopback endpoint.
type realFactory struct {
	baseURL string
}

func (f *realFactory) NewSession(_ context.Context, cfg hostmanager.SessionConfig) (agenthost.Host, error) {
	spec := agenthost.Spec{
		Model:             realModelID,
		ProviderName:      realProviderName,
		Provider:          provider.NewOpenAICompatibleProvider(f.baseURL, nil),
		BaseURL:           f.baseURL,
		APIKey:            realAPIKey,
		Cwd:               cfg.Cwd,
		Approve:           cfg.Approve,
		Trust:             cfg.Trust,
		Approver:          cfg.Approver,
		PermissionTimeout: cfg.PermissionTimeout,
		AskTimeout:        cfg.AskTimeout,
		DenySideEffects:   cfg.DenySideEffects,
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
	return h, nil
}

// startRealHost runs a host whose sessions are real agenthosts on the loopback
// endpoint. The manager's SessionsDir is left empty so it lists the same
// $PIGO_HOME/sessions store the hosts persist into.
func startRealHost(t *testing.T, llm *loopLLM, mutate ...func(*hostserver.Config)) *hostFixture {
	t.Helper()
	factory := &realFactory{baseURL: llm.baseURL()}
	cfg := baseHostConfig(t, factory)
	// A real host finalizes its runs before closing; the grace is generous so a
	// slow machine cannot turn that into a deadline error.
	cfg.SessionCloseGrace = 15 * time.Second
	for _, m := range mutate {
		m(&cfg)
	}
	return serveTestHost(t, cfg, nil)
}
