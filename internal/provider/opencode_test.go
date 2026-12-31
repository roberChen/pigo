// This file implements the tests for the OpenCode Zen / Go gateway wiring: both
// registry entries must point at the /v1 chat route and carry the
// x-opencode-session header on every request. Getting either wrong is fatal at
// the wire (405 / 400 MissingSessionID), so this is asserted against a captured
// request, not just the spec table.
package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// TestOpenCodeSpecsDeclareSessionHeaderAndV1Route checks the registry metadata
// for both OpenCode gateways.
func TestOpenCodeSpecsDeclareSessionHeaderAndV1Route(t *testing.T) {
	for _, tc := range []struct{ name, url string }{
		{"opencode", "https://opencode.ai/zen/v1"},
		{"opencode-go", "https://opencode.ai/zen/go/v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, ok := LookupProviderSpec(tc.name)
			if !ok {
				t.Fatalf("LookupProviderSpec(%q): not in registry", tc.name)
			}
			if spec.DefaultBaseURL != tc.url {
				t.Errorf("DefaultBaseURL = %q, want %q", spec.DefaultBaseURL, tc.url)
			}
			if got := spec.ExtraHeaders[openCodeSessionHeader]; got != openCodeSessionID {
				t.Errorf("ExtraHeaders[%q] = %q, want the process session id %q", openCodeSessionHeader, got, openCodeSessionID)
			}
			if got := spec.ExtraHeaders["User-Agent"]; !strings.HasPrefix(got, "pigo") {
				t.Errorf("ExtraHeaders[User-Agent] = %q, want a pigo user agent", got)
			}
		})
	}
	if !strings.HasPrefix(openCodeSessionID, "pigo-") {
		t.Errorf("session id = %q, want a pigo- prefix", openCodeSessionID)
	}
	// The session id is shared process-wide so routing affinity survives across
	// the two gateways and every run built from them; each spec still gets its own
	// map so no two specs can ever mutate a shared one.
	a, b := openCodeExtraHeaders(), openCodeExtraHeaders()
	if a[openCodeSessionHeader] != b[openCodeSessionHeader] {
		t.Errorf("session id must be stable within a process: %q vs %q", a[openCodeSessionHeader], b[openCodeSessionHeader])
	}
	a["User-Agent"] = "mutated"
	if b["User-Agent"] == "mutated" {
		t.Error("openCodeExtraHeaders must return an independent map per call")
	}
}

// TestOpenCodeGoRequestCarriesSessionHeader drives ResolveNamedProvider for
// opencode-go against a local capture server and asserts the header and path the
// driver actually sent — the same resolution path --provider takes.
func TestOpenCodeGoRequestCarriesSessionHeader(t *testing.T) {
	cs := newCaptureServer(t, openaiToolCallSSE)
	env := func(key string) string {
		switch key {
		case "OPENCODE_API_KEY":
			return "oc_sk_test"
		case "OPENCODE_GO_BASE_URL":
			return cs.srv.URL
		}
		return ""
	}
	p, name, err := ResolveNamedProvider("opencode-go", "glm-5.4", "", "", env)
	if err != nil {
		t.Fatalf("ResolveNamedProvider: %v", err)
	}
	if name != "opencode-go" {
		t.Fatalf("provider name = %q, want opencode-go", name)
	}
	stream, err := p.StreamCompletion(context.Background(), CompletionRequest{
		Model:   "glm-5.4",
		Context: LlmContext{Messages: agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")}}}},
		Config:  StreamConfig{APIKey: "oc_sk_test"},
	})
	if err != nil {
		t.Fatalf("StreamCompletion: %v", err)
	}
	if _, _ = drainStream(t, stream); cs.headers == nil {
		t.Fatal("capture server saw no request")
	}
	if got := cs.headers.Get(openCodeSessionHeader); got != openCodeSessionID {
		t.Errorf("%s header = %q, want the process session id %q", openCodeSessionHeader, got, openCodeSessionID)
	}
	if got := cs.headers.Get("User-Agent"); !strings.HasPrefix(got, "pigo") {
		t.Errorf("User-Agent = %q, want a pigo user agent", got)
	}
	if cs.path != "/chat/completions" {
		t.Errorf("path = %q, want /chat/completions", cs.path)
	}
	if auth := cs.headers.Get("Authorization"); auth != "Bearer oc_sk_test" {
		t.Errorf("Authorization = %q, want the Bearer token", auth)
	}
}
