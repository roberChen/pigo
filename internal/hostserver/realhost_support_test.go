// This file holds the live-host half of the hostserver test harness: a
// loopback OpenAI-compatible endpoint whose every reply is scripted by the test
// (including a stream that parks after its first delta so a cancel has
// something real to interrupt), plus the fixture that starts a host server on
// top of a real agenthost — through the production SpecFactory by default.
//
// The existing tests in transport_test.go drive a scripted fake host, which is
// the right tool for the transport's own contract (framing, status codes,
// ordering of closes). The tests built on this fixture prove the other half:
// that the standard interface carries what a *real* session runtime actually
// produces, and that the wire stream equals the stream the same host emits
// in-process.
package hostserver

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

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostmanager"
	"github.com/roberChen/pigo/internal/provider"
)

const (
	// realLoopModel is a model id no preset knows, so the production factory
	// resolves the provider purely from the configured protocol and base URL.
	realLoopModel = "pigo-loopback-model"
	// realLoopAPIKey stands in for a credential; the loopback endpoint never
	// checks it, but the production wiring still has to pass one through.
	realLoopAPIKey = "test-key"
	// realWaitTimeout bounds every wait in these tests. A real host spawns real
	// goroutines and (with the production tool set) a session shell, so the
	// bound is generous: on a failure it is a hang guard, not a pace setter.
	realWaitTimeout = 20 * time.Second
)

// llmReply is one scripted assistant reply. A non-empty ToolName makes it a
// tool call (with ToolArgs streamed as two argument fragments, the shape a
// real provider emits); otherwise it is Text streamed as two content deltas.
// The token counts, when set, ride the final chunk as `usage`.
type llmReply struct {
	Text   string
	Tool   string
	Args   string
	ToolID string
	InTok  int
	OutTok int
}

// scriptedLLM is a loopback OpenAI-compatible chat-completions endpoint driven
// call by call from the test: every request takes its reply from the script
// channel, and a request that arrives with nothing scripted parks until the
// test supplies one (or the client cancels). That makes "the model was called"
// and "the model replied" two separate, observable moments — no sleeps and no
// ordering assumptions.
type scriptedLLM struct {
	srv   *httptest.Server
	model string

	script chan llmReply
	closed chan struct{}
	once   sync.Once

	mu          sync.Mutex
	chats       int
	bodies      []string
	cancelled   int
	gateHold    chan struct{}
	gateEntered chan struct{}
}

func newScriptedLLM(t *testing.T, model string) *scriptedLLM {
	t.Helper()
	l := &scriptedLLM{
		model:  model,
		script: make(chan llmReply, 64),
		closed: make(chan struct{}),
	}
	l.srv = httptest.NewServer(http.HandlerFunc(l.serve))
	t.Cleanup(func() {
		l.once.Do(func() { close(l.closed) })
		l.srv.Close()
	})
	return l
}

func (l *scriptedLLM) baseURL() string { return l.srv.URL + "/v1" }

// push queues one reply for the next chat completion.
func (l *scriptedLLM) push(rep llmReply) {
	l.script <- rep
}

// gateNext parks the next scripted reply after its first SSE frame: the test
// receives on the returned channel once that frame has been flushed, and the
// stream only finishes after release. The gate is one-shot.
func (l *scriptedLLM) gateNext() (entered <-chan struct{}, release func()) {
	enteredCh := make(chan struct{})
	hold := make(chan struct{})
	l.mu.Lock()
	l.gateHold, l.gateEntered = hold, enteredCh
	l.mu.Unlock()
	var once sync.Once
	return enteredCh, func() { once.Do(func() { close(hold) }) }
}

// chatCount reports how many chat completions have arrived (a request parked on
// an empty script counts: it has reached the model endpoint).
func (l *scriptedLLM) chatCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.chats
}

// requestBodies returns the captured request bodies in arrival order.
func (l *scriptedLLM) requestBodies() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.bodies...)
}

// cancelCount reports how many parked streams ended because the client
// cancelled rather than because the test released them.
func (l *scriptedLLM) cancelCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cancelled
}

// waitCancels blocks until the endpoint has observed n client cancellations.
// The handler notices the closed connection a moment after the runtime has
// already ended the cancelled run, so this is the one endpoint fact that has to
// be waited for rather than checked.
func (l *scriptedLLM) waitCancels(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(realWaitTimeout)
	for l.cancelCount() < n {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %d cancelled stream(s); observed %d", realWaitTimeout, n, l.cancelCount())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (l *scriptedLLM) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]string{{"id": l.model}},
		})
		return
	}
	body, _ := io.ReadAll(r.Body)
	l.mu.Lock()
	l.chats++
	n := l.chats
	l.bodies = append(l.bodies, string(body))
	hold, entered := l.gateHold, l.gateEntered
	l.gateHold, l.gateEntered = nil, nil
	l.mu.Unlock()

	var rep llmReply
	select {
	case rep = <-l.script:
	case <-r.Context().Done():
		l.noteCancel()
		return
	case <-l.closed:
		return
	}

	frames := l.framesFor(n, rep)
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	write := func(f string) {
		fmt.Fprint(w, f)
		if flusher != nil {
			flusher.Flush()
		}
	}
	if hold != nil {
		// Park mid-stream: the first frame is on the wire before the test is
		// told, so a cancel from here interrupts a stream that really started.
		write(frames[0])
		close(entered)
		select {
		case <-hold:
		case <-r.Context().Done():
			l.noteCancel()
			return
		case <-l.closed:
			return
		}
		frames = frames[1:]
	}
	for _, f := range frames {
		write(f)
	}
}

func (l *scriptedLLM) noteCancel() {
	l.mu.Lock()
	l.cancelled++
	l.mu.Unlock()
}

// sseFrame renders one chat-completion chunk as a server-sent event.
func sseFrame(chunk map[string]any) string {
	raw, err := json.Marshal(chunk)
	if err != nil {
		panic(err)
	}
	return "data: " + string(raw) + "\n\n"
}

// framesFor renders one scripted reply as OpenAI chat-completion SSE frames.
func (l *scriptedLLM) framesFor(n int, rep llmReply) []string {
	id := fmt.Sprintf("chatcmpl-%d", n)
	chunk := func(choices []any) map[string]any {
		return map[string]any{"id": id, "model": l.model, "choices": choices}
	}
	finish := func(reason string) map[string]any {
		c := chunk([]any{map[string]any{"delta": map[string]any{}, "finish_reason": reason}})
		if rep.InTok > 0 || rep.OutTok > 0 {
			c["usage"] = map[string]any{"prompt_tokens": rep.InTok, "completion_tokens": rep.OutTok}
		}
		return c
	}

	if rep.Tool != "" {
		toolID := rep.ToolID
		if toolID == "" {
			toolID = fmt.Sprintf("call_%d", n)
		}
		args := rep.Args
		if args == "" {
			args = "{}"
		}
		half := len(args) / 2
		first := chunk([]any{map[string]any{"delta": map[string]any{
			"role": "assistant",
			"tool_calls": []any{map[string]any{
				"index": 0, "id": toolID, "type": "function",
				"function": map[string]any{"name": rep.Tool, "arguments": args[:half]},
			}},
		}}})
		second := chunk([]any{map[string]any{"delta": map[string]any{
			"tool_calls": []any{map[string]any{
				"index":    0,
				"function": map[string]any{"arguments": args[half:]},
			}},
		}}})
		return []string{sseFrame(first), sseFrame(second), sseFrame(finish("tool_calls")), "data: [DONE]\n\n"}
	}

	half := len(rep.Text) / 2
	first := chunk([]any{map[string]any{"delta": map[string]any{
		"role": "assistant", "content": rep.Text[:half],
	}}})
	second := chunk([]any{map[string]any{"delta": map[string]any{
		"content": rep.Text[half:],
	}}})
	return []string{sseFrame(first), sseFrame(second), sseFrame(finish("stop")), "data: [DONE]\n\n"}
}

// ---------- wire event log ----------

// wireLog collects the sequenced events one client receives in arrival order
// and lets a test wait for a condition over them without polling.
type wireLog struct {
	mu      sync.Mutex
	events  []hostapi.WireEvent
	changed chan struct{}
}

func newWireLog() *wireLog { return &wireLog{changed: make(chan struct{})} }

func (l *wireLog) add(ev hostapi.WireEvent) {
	l.mu.Lock()
	l.events = append(l.events, ev)
	close(l.changed)
	l.changed = make(chan struct{})
	l.mu.Unlock()
}

func (l *wireLog) snapshot() []hostapi.WireEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]hostapi.WireEvent(nil), l.events...)
}

// snapshotAndWait returns the events received so far together with the channel
// that closes on the next arrival. Both are read in one critical section: a
// snapshot taken separately from the wait channel could miss an event appended
// in between and then sleep on a channel nobody will close until the next one.
func (l *wireLog) snapshotAndWait() ([]hostapi.WireEvent, <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]hostapi.WireEvent(nil), l.events...), l.changed
}

// waitFor blocks until pred holds over the events received so far, returning
// the matching snapshot.
func (l *wireLog) waitFor(t *testing.T, what string, pred func([]hostapi.WireEvent) bool) []hostapi.WireEvent {
	t.Helper()
	deadline := time.Now().Add(realWaitTimeout)
	for {
		events, changed := l.snapshotAndWait()
		if pred(events) {
			return events
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out after %s waiting for %s; events so far: %v", realWaitTimeout, what, eventTypes(events))
		}
		select {
		case <-changed:
		case <-time.After(remaining):
		}
	}
}

// eventTypes is a compact rendering used in failure messages.
func eventTypes(events []hostapi.WireEvent) []string {
	out := make([]string, 0, len(events))
	for _, ev := range events {
		out = append(out, fmt.Sprintf("%s#%d", ev.Type, ev.Seq))
	}
	return out
}

// countType reports how many events of one type the list holds.
func countType(events []hostapi.WireEvent, typ string) int {
	n := 0
	for _, ev := range events {
		if ev.Type == typ {
			n++
		}
	}
	return n
}

// ---------- real host fixture ----------

// realHost is one running host server backed by real agenthosts.
type realHost struct {
	t      *testing.T
	srv    *Server
	dir    string
	socket string
	llm    *scriptedLLM
	cwd    string
}

// startRealHostServer runs a host server whose sessions are assembled by
// factory, with the server's own wiring (hostmanager + hostserver) fully
// production: nothing about the transport or the manager is stubbed.
func startRealHostServer(t *testing.T, llm *scriptedLLM, factory hostmanager.SpecFactory, cwd string, mutate ...func(*Config)) *realHost {
	t.Helper()
	// Hermetic: the session store, the shared trust store and the memory store
	// all resolve under PIGO_HOME.
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	cfg := Config{
		Dir:               dir,
		Factory:           factory,
		StartupCwd:        cwd,
		Approve:           true,
		SessionCloseGrace: 15 * time.Second,
	}
	for _, m := range mutate {
		m(&cfg)
	}
	srv := serveHost(t, cfg)
	return &realHost{t: t, srv: srv, dir: cfg.Dir, socket: srv.Socket(), llm: llm, cwd: cwd}
}

// prodFactory builds the production SpecFactory pointed at the loopback
// endpoint: real provider resolution, real built-in tools, real system prompt,
// real session shell and persistence. Only the model endpoint is scripted.
func prodFactory(llm *scriptedLLM) hostmanager.SpecFactory {
	return hostmanager.NewProdFactory(hostmanager.ProdConfig{
		Model:             llm.model,
		Protocol:          "openai",
		BaseURL:           llm.baseURL(),
		APIKey:            realLoopAPIKey,
		NoSkills:          true,
		Memory:            false,
		NoPromptTemplates: true,
	})
}

// startProdRealHost runs a real host whose sessions come from the production
// factory.
func startProdRealHost(t *testing.T, llm *scriptedLLM, cwd string, mutate ...func(*Config)) *realHost {
	t.Helper()
	return startRealHostServer(t, llm, prodFactory(llm), cwd, mutate...)
}

// connect opens a hostclient connection to the fixture host.
func (h *realHost) connect(label string) *hostclient.Client {
	h.t.Helper()
	c, err := hostclient.Connect(hostclient.Options{
		Dir:         h.dir,
		Client:      label,
		CallTimeout: 15 * time.Second,
	})
	if err != nil {
		h.t.Fatalf("connect %s: %v", label, err)
	}
	h.t.Cleanup(func() { _ = c.Close() })
	return c
}

// connectWithEvents opens a connection whose sequenced events are appended to
// the returned log.
func (h *realHost) connectWithEvents(label string) (*hostclient.Client, *wireLog) {
	h.t.Helper()
	c := h.connect(label)
	log := newWireLog()
	c.OnEvent(log.add)
	return c, log
}

// createSession creates a session in the fixture's cwd and fails the test if
// the host refuses it.
func (h *realHost) createSession(c *hostclient.Client) string {
	h.t.Helper()
	created, err := c.CreateSession(context.Background(), hostclient.CreateOptions{Cwd: h.cwd})
	if err != nil {
		h.t.Fatalf("session.create: %v", err)
	}
	if created.Session.ID == "" {
		h.t.Fatalf("session.create returned no session id: %+v", created)
	}
	return created.Session.ID
}

// builtinTools is the default built-in tool set rooted at cwd.
func builtinTools(cwd string) []agentcore.AgentTool {
	return run.BuiltinTools(cwd, false)
}

// directSpec is the Spec of a real agenthost whose provider is the loopback
// endpoint — the in-process shape the socket path is compared against. It is
// deliberately built from the same pieces the socket factory uses.
func directSpec(llm *scriptedLLM, cwd, sessionID string, tools bool) agenthost.Spec {
	spec := agenthost.Spec{
		Model:             llm.model,
		ProviderName:      "loopback",
		Provider:          provider.NewOpenAICompatibleProvider(llm.baseURL(), nil),
		BaseURL:           llm.baseURL(),
		APIKey:            realLoopAPIKey,
		Cwd:               cwd,
		Approve:           true,
		NoPromptTemplates: true,
		SessionID:         sessionID,
	}
	if tools {
		spec.Tools = builtinTools(cwd)
	}
	return spec
}
