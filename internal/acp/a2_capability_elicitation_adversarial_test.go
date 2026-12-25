package acp

// Independent adversarial tests for the client-capability gate that decides
// whether pigo may send form elicitation (spec-acp-osc §3.2, D7) and for the
// question adapter's "no options means free text" schema rule (§3.10).
//
// Spec §3.2 lists the exact unsupported shapes: elicitation absent/null/{}, a
// null `form`, a `form` of the wrong type, url-only and both-null. protocol.go
// freezes that matrix in ElicitationCapability.SupportsForm() — but the gate the
// server actually consults must agree with it, or pigo sends elicitation/create
// to a client that never declared form support and the question tool waits for
// an answer that will never come (the ACP adapter has no Ask timeout by design).

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// TestA2FormElicitationGateMatchesTheFrozenPredicate pins spec §3.2: a `form`
// member that is present but not an object (`"yes"`, 7, true, []) is a wrong
// typed capability, which the spec matrix classifies as NOT supported — the same
// answer ElicitationCapability.SupportsForm() freezes.
func TestA2FormElicitationGateMatchesTheFrozenPredicate(t *testing.T) {
	cases := []struct {
		name string
		caps map[string]any
		want bool
	}{
		{"form object", map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}, true},
		{"form string", map[string]any{"elicitation": map[string]any{"form": "yes"}}, false},
		{"form number", map[string]any{"elicitation": map[string]any{"form": 7}}, false},
		{"form bool", map[string]any{"elicitation": map[string]any{"form": true}}, false},
		{"form array", map[string]any{"elicitation": map[string]any{"form": []any{}}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := startPeer(t, factoryReturning(newFakeHost()), nil)
			p.initialize(tc.caps)
			got := p.server.clientSupportsFormElicitation()
			// Cross-check the frozen predicate on the same declaration so the two
			// cannot drift apart silently.
			if frozen := p.server.clientCaps.Elicitation.SupportsForm(); frozen != tc.want {
				t.Fatalf("frozen SupportsForm() = %v, want %v (test bug)", frozen, tc.want)
			}
			if got != tc.want {
				t.Errorf("clientSupportsFormElicitation() = %v for clientCapabilities.elicitation = %v, want %v (spec §3.2: a wrong-typed `form` is not form support)",
					got, tc.caps["elicitation"], tc.want)
			}
		})
	}
}

// TestA2NonObjectFormNeverReachesTheWire is the behavioural half of the same
// rule: with clientCapabilities.elicitation = {"form": "yes"} the question
// adapter must fail with the documented unsupported error and must not send an
// elicitation/create the client never advertised.
func TestA2NonObjectFormNeverReachesTheWire(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(map[string]any{"elicitation": map[string]any{"form": "yes"}})
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	type askResult struct {
		resp agentcore.AskResponse
		err  error
	}
	asked := make(chan askResult, 1)
	stop := make(chan struct{})
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		resp, err := req.Prompter.Ask(context.Background(), agentcore.AskRequest{
			Questions: []agentcore.AskQuestion{{Question: "Q"}},
		})
		asked <- askResult{resp, err}
		h.endRun(runID, nil)
	}
	host.mu.Unlock()

	// Answer any outbound request the server sends, so a gate that wrongly lets
	// the question through is reported as a failure instead of hanging the test.
	var sent []string
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		for {
			select {
			case m := <-p.reqs:
				sent = append(sent, m.Method)
				p.respond(m.ID, map[string]any{"action": ElicitationActionAccept, "content": map[string]any{"q1": "ok"}})
			case <-stop:
				return
			}
		}
	}()

	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "ask"))
	var got askResult
	select {
	case got = <-asked:
	case <-time.After(5 * time.Second):
		close(stop)
		t.Fatalf("Ask did not return (the question was sent to a client that did not declare form elicitation)")
	}
	mustResult(t, <-promptCh)
	close(stop)
	<-answered

	if got.err == nil {
		t.Fatalf("Ask succeeded with clientCapabilities.elicitation = {\"form\":\"yes\"} (answer %+v, outbound requests %v)", got.resp, sent)
	}
	if !strings.Contains(got.err.Error(), "does not support interactive questions") {
		t.Errorf("Ask error = %q, want the documented unsupported-question error", got.err.Error())
	}
	if len(sent) != 0 {
		t.Errorf("outbound requests sent to a client without form elicitation: %v", sent)
	}
}

// TestA2NoticesGateMatchesTheFrozenPredicate pins spec §3.2 for
// clientCapabilities.session.notices: only a present, non-null OBJECT counts.
// A wrong-typed declaration (true / "yes" / 7) must not enable ACP `notice`
// frames — the frozen predicate already says so.
func TestA2NoticesGateMatchesTheFrozenPredicate(t *testing.T) {
	cases := []struct {
		name string
		caps map[string]any
		want bool
	}{
		{"notices object", map[string]any{"session": map[string]any{"notices": map[string]any{}}}, true},
		{"notices bool", map[string]any{"session": map[string]any{"notices": true}}, false},
		{"notices string", map[string]any{"session": map[string]any{"notices": "yes"}}, false},
		{"notices number", map[string]any{"session": map[string]any{"notices": 7}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := startPeer(t, factoryReturning(newFakeHost()), nil)
			p.initialize(tc.caps)
			if frozen := p.server.clientCaps.Session.SupportsNotices(); frozen != tc.want {
				t.Fatalf("frozen SupportsNotices() = %v, want %v (test bug)", frozen, tc.want)
			}
			if got := p.server.clientSupportsNotices(); got != tc.want {
				t.Errorf("clientSupportsNotices() = %v for clientCapabilities.session = %v, want %v",
					got, tc.caps["session"], tc.want)
			}
		})
	}
}

// TestA2ElicitationEmptyOptionsSliceIsAFreeTextField pins spec §3.10: a question
// with no options becomes a free-text field. An empty (but non-nil) Options
// slice is still "no options": the schema must be a plain string, not a
// single-select whose enum is an empty array (which strict form renderers
// reject and which no option can match).
func TestA2ElicitationEmptyOptionsSliceIsAFreeTextField(t *testing.T) {
	req := buildElicitationRequest("s-empty", agentcore.AskRequest{Questions: []agentcore.AskQuestion{
		{Question: "single no options", Options: []string{}},
		{Question: "multi no options", Options: []string{}, Multi: true},
	}})
	single, ok := req.RequestedSchema.Properties["q1"]
	if !ok {
		t.Fatalf("missing q1: %+v", req.RequestedSchema.Properties)
	}
	if single.Enum != nil {
		t.Errorf("q1 carries enum %v, want none: an empty option list is a free-text question", single.Enum)
	}
	if strings.Contains(single.Description, "Choose one of") {
		t.Errorf("q1 description = %q, want the free-text shape", single.Description)
	}
	multi, ok := req.RequestedSchema.Properties["q2"]
	if !ok {
		t.Fatalf("missing q2: %+v", req.RequestedSchema.Properties)
	}
	if multi.Type != SchemaTypeString || multi.Items != nil {
		t.Errorf("q2 = %+v, want a free-text string (no items with an empty enum)", multi)
	}
	if _, has := req.RequestedSchema.Properties["q1_text"]; has {
		t.Errorf("q1_text was generated for a question with no options")
	}
	if _, has := req.RequestedSchema.Properties["q2_text"]; has {
		t.Errorf("q2_text was generated for a question with no options")
	}
	// The encoded form must stay a flat object of primitive fields (§3.10).
	raw, err := json.Marshal(req.RequestedSchema)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	if strings.Contains(string(raw), `"enum":[]`) {
		t.Errorf("schema contains an empty enum array: %s", raw)
	}
}
