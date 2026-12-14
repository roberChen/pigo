package agenthost

// Shared fixture for the P4 host tests (spec-tui-host-split §8 P4: G15's P4
// half, G16 and G18's host-side assertions).
//
// The three tests behind it need a *real* model switch, and /model resolves a
// provider from the registry rather than keeping the one the host was assembled
// with. So the fixture is a loopback OpenAI-compatible endpoint plus a private
// provider name pointing at it: after a switch the run still talks to the test,
// which is what lets the tests assert on the CompletionRequests a generation
// switch does (or does not) produce.
//
// Nothing here leaves the machine: httptest listens on 127.0.0.1 and the server
// is closed by t.Cleanup.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/roberChen/pigo/internal/provider"
)

// p4ChatMessage is one message of a chat request, as far as the fixture cares:
// its role and its flattened text. The role is what tells a fresh turn from the
// turn that follows a tool result.
type p4ChatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// p4ChatRequest is the part of a chat completion request the tests assert on.
type p4ChatRequest struct {
	Model    string          `json:"model"`
	Messages []p4ChatMessage `json:"messages"`
}

// endedWithToolResult reports whether the conversation already carries the
// answer to the tool call of this turn. It looks at the last two messages rather
// than the last one because a tool result that *contains an image* is encoded as
// a role:"tool" entry followed by a role:"user" entry carrying the picture — so
// the final role is "user" exactly when the tool handed the model a picture.
func (r p4ChatRequest) endedWithToolResult() bool {
	n := len(r.Messages)
	if n == 0 {
		return false
	}
	if r.Messages[n-1].Role == "tool" {
		return true
	}
	return n >= 2 && r.Messages[n-1].Role == "user" && r.Messages[n-2].Role == "tool"
}

// p4Reply is one scripted assistant answer: either plain text, or a tool call.
type p4Reply struct {
	Text     string
	ToolID   string
	ToolName string
	ToolArgs string
}

// p4Server is a loopback OpenAI-compatible endpoint: POST .../chat/completions
// answers with the scripted reply, GET .../models answers with the fetched
// catalog. Every chat request is recorded in arrival order with its model id.
type p4Server struct {
	srv *httptest.Server

	mu     sync.Mutex
	chatN  int
	models []string
	// fetched is what GET /models answers with.
	fetched []string
	// holdFetch, when non-nil, makes GET /models wait until it is closed, and
	// fetchEntered is closed once such a request arrives: that is how a
	// /models fetch is observed in flight without sleeping.
	holdFetch    chan struct{}
	fetchEntered chan struct{}
	fetchOnce    sync.Once
	// chat, when set, decides the answer per request; nil answers plain text.
	chat func(n int, req p4ChatRequest) p4Reply
}

// newP4Server starts the fixture; it is shut down with the test.
func newP4Server(t *testing.T) *p4Server {
	t.Helper()
	s := &p4Server{}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

// baseURL is the endpoint a provider is pointed at ("…/v1"), so the driver posts
// to "…/v1/chat/completions" and discovers "…/v1/models".
func (s *p4Server) baseURL() string { return s.srv.URL + "/v1" }

// setChat installs the reply script.
func (s *p4Server) setChat(fn func(n int, req p4ChatRequest) p4Reply) {
	s.mu.Lock()
	s.chat = fn
	s.mu.Unlock()
}

// blockFetch holds the next GET /models open until release is called, and
// returns a channel that is closed when the request arrives. It is the fetch's
// gate: the fetch is a network wait, so the only way to observe it in flight is
// to hold the endpoint.
func (s *p4Server) blockFetch() (entered chan struct{}, release func()) {
	entered = make(chan struct{})
	hold := make(chan struct{})
	s.mu.Lock()
	s.holdFetch = hold
	s.fetchEntered = entered
	s.mu.Unlock()
	var once sync.Once
	return entered, func() { once.Do(func() { close(hold) }) }
}

// setFetched is what GET /models answers with.
func (s *p4Server) setFetched(ids []string) {
	s.mu.Lock()
	s.fetched = append([]string(nil), ids...)
	s.mu.Unlock()
}

// requestModels returns the model id of every chat request, in order.
func (s *p4Server) requestModels() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.models...)
}

// chatCount is how many chat requests reached the endpoint.
func (s *p4Server) chatCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chatN
}

func (s *p4Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
		s.mu.Lock()
		hold, entered := s.holdFetch, s.fetchEntered
		ids := append([]string(nil), s.fetched...)
		s.mu.Unlock()
		if hold != nil {
			if entered != nil {
				s.fetchOnce.Do(func() { close(entered) })
			}
			// The request's own context bounds the wait: a cancelled fetch must not
			// leave the handler parked forever.
			select {
			case <-hold:
			case <-r.Context().Done():
			}
		}
		items := make([]map[string]string, 0, len(ids))
		for _, id := range ids {
			items = append(items, map[string]string{"id": id})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": items})
		return
	}

	body, _ := io.ReadAll(r.Body)
	var req p4ChatRequest
	_ = json.Unmarshal(body, &req)

	s.mu.Lock()
	s.chatN++
	n := s.chatN
	s.models = append(s.models, req.Model)
	decide := s.chat
	s.mu.Unlock()

	reply := p4Reply{Text: "answer"}
	if decide != nil {
		reply = decide(n, req)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	if reply.ToolName != "" {
		callID := reply.ToolID
		if callID == "" {
			callID = fmt.Sprintf("call-%d", n)
		}
		args := reply.ToolArgs
		if args == "" {
			args = "{}"
		}
		// One chunk carrying the whole call: enough for the decoder, and the
		// argument split across chunks is covered by the provider's own tests.
		fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":%q,\"type\":\"function\",\"function\":{\"name\":%q,\"arguments\":%q}}]}}]}\n\n",
			n, req.Model, callID, reply.ToolName, args)
		fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n", n, req.Model)
		fmt.Fprint(w, "data: [DONE]\n\n")
		return
	}
	text := reply.Text
	if text == "" {
		text = "answer"
	}
	fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":%q}}]}\n\n", n, req.Model, text)
	fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n", n, req.Model)
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// p4Model is one model a fixture gateway declares: its id and whether the model
// accepts image input (the per-model capability the tools read through the
// host's applied generation).
type p4Model struct {
	id     string
	vision bool
}

// p4Gateway registers a private provider name pointing at baseURL and declares
// its models, so /model <id> resolves to the loopback endpoint and
// ModelSupportsImages answers the test's wish. The provider and its declarations
// are removed with the test.
func p4Gateway(t *testing.T, name, baseURL string, models []p4Model) {
	t.Helper()
	presets := make([]provider.PresetModel, 0, len(models))
	decls := make([]provider.DeclaredModel, 0, len(models))
	for _, m := range models {
		presets = append(presets, provider.PresetModel{ID: m.id, DisplayName: m.id})
		vision := m.vision
		decls = append(decls, provider.DeclaredModel{ID: m.id, SupportsImages: &vision})
	}
	if err := provider.RegisterCustomProvider(provider.ProviderSpec{
		Name:           name,
		Protocol:       provider.ProtocolOpenAI,
		DefaultBaseURL: baseURL,
	}, presets, ""); err != nil {
		t.Fatalf("RegisterCustomProvider(%s): %v", name, err)
	}
	provider.RegisterDeclaredModels(name, decls)
	t.Cleanup(func() {
		provider.RegisterDeclaredModels(name, nil)
		provider.UnregisterCustomProvider(name)
	})
}

// p4Driver is the provider client a fixture host starts with: an OpenAI
// compatible driver pointed at the loopback endpoint, so the first run (before
// any /model switch) reaches the same scripted server.
func p4Driver(baseURL string) provider.Provider {
	return provider.NewOpenAICompatibleProvider(baseURL, nil)
}
