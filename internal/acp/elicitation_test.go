package acp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// This file tests the question adapter (spec-acp-osc §3.10, §3.2): the form
// capability gate, the request schema built from an AskRequest, the
// accept/decline/cancel handling and the answer reconstruction (single select,
// multi select, free text, q<i>_text and malformed values).

func TestFormElicitationCapabilityMatrix(t *testing.T) {
	cases := []struct {
		name string
		caps map[string]any
		want bool
	}{
		{"form empty object", map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}, true},
		{"form plus url null", map[string]any{"elicitation": map[string]any{"form": map[string]any{}, "url": nil}}, true},
		{"elicitation empty", map[string]any{"elicitation": map[string]any{}}, false},
		{"form null", map[string]any{"elicitation": map[string]any{"form": nil}}, false},
		{"url only", map[string]any{"elicitation": map[string]any{"url": map[string]any{}}}, false},
		{"no elicitation", map[string]any{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := startPeer(t, factoryReturning(newFakeHost()), nil)
			p.initialize(tc.caps)
			if got := p.server.clientSupportsFormElicitation(); got != tc.want {
				t.Errorf("supportsFormElicitation = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNoticesCapability(t *testing.T) {
	cases := []struct {
		name string
		caps map[string]any
		want bool
	}{
		{"notices object", map[string]any{"session": map[string]any{"notices": map[string]any{}}}, true},
		{"notices null", map[string]any{"session": map[string]any{"notices": nil}}, false},
		{"no session caps", map[string]any{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := startPeer(t, factoryReturning(newFakeHost()), nil)
			p.initialize(tc.caps)
			if got := p.server.clientSupportsNotices(); got != tc.want {
				t.Errorf("clientSupportsNotices = %v, want %v", got, tc.want)
			}
		})
	}
}

// askInRun runs Prompter.Ask inside the scripted run and returns its result.
func askInRun(h *fakeHost, prompter agenthost.Prompter, req agentcore.AskRequest) (<-chan agentcore.AskResponse, <-chan error) {
	okCh := make(chan agentcore.AskResponse, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := prompter.Ask(context.Background(), req)
		if err != nil {
			errCh <- err
			return
		}
		okCh <- resp
	}()
	return okCh, errCh
}

func TestElicitationUnsupported(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	// No elicitation capability declared.
	p.initialize(map[string]any{})
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	errCh := make(chan error, 1)
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		_, err := req.Prompter.Ask(context.Background(), agentcore.AskRequest{
			Questions: []agentcore.AskQuestion{{Question: "Pick a colour", Options: []string{"red", "blue"}}},
		})
		errCh <- err
		h.endRun(runID, nil)
	}
	host.mu.Unlock()

	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "ask me"))
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatalf("Ask must fail without the elicitation.form capability")
		}
		if !strings.Contains(err.Error(), "this client does not support interactive questions (elicitation.form)") {
			t.Errorf("error = %q, want the documented message", err.Error())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Ask did not return")
	}
	mustResult(t, <-promptCh)
}

func TestElicitationRequestSchemaAndAccept(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(map[string]any{"elicitation": map[string]any{"form": map[string]any{}}})
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	ask := agentcore.AskRequest{Questions: []agentcore.AskQuestion{
		{Question: "Describe the bug"},
		{Question: "Pick one", Options: []string{"alpha", "beta"}},
		{Question: "Pick many", Options: []string{"one", "two", "three"}, Multi: true},
	}}
	okCh := make(chan agentcore.AskResponse, 1)
	errCh := make(chan error, 1)
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		go func() {
			resp, err := req.Prompter.Ask(context.Background(), ask)
			if err != nil {
				errCh <- err
				return
			}
			okCh <- resp
		}()
	}
	host.mu.Unlock()

	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
	srvReq := p.nextServerRequest()
	if srvReq.Method != MethodElicitationCreate {
		t.Fatalf("server request = %q, want %q", srvReq.Method, MethodElicitationCreate)
	}
	var params CreateElicitationRequest
	if err := json.Unmarshal(srvReq.Params, &params); err != nil {
		t.Fatalf("decode elicitation request: %v (%s)", err, srvReq.Params)
	}
	if params.SessionID != id {
		t.Errorf("sessionId = %q, want %q", params.SessionID, id)
	}
	if params.Mode != ElicitationModeForm {
		t.Errorf("mode = %q, want form", params.Mode)
	}
	if !strings.Contains(params.Message, "1. Describe the bug") || !strings.Contains(params.Message, "3. Pick many") {
		t.Errorf("message = %q, want the numbered questions", params.Message)
	}
	if params.RequestedSchema.Type != SchemaTypeObject {
		t.Errorf("schema type = %q", params.RequestedSchema.Type)
	}
	if len(params.RequestedSchema.Required) != 0 {
		t.Errorf("required = %v, want omitted (an empty submission is legal)", params.RequestedSchema.Required)
	}
	props := params.RequestedSchema.Properties
	q1, ok := props["q1"]
	if !ok || q1.Type != SchemaTypeString || q1.Title != "Describe the bug" || len(q1.Enum) != 0 {
		t.Errorf("q1 = %+v", q1)
	}
	if _, has := props["q1_text"]; has {
		t.Errorf("q1_text must not exist for a free-text question")
	}
	q2, ok := props["q2"]
	if !ok || q2.Type != SchemaTypeString || len(q2.Enum) != 2 || q2.Enum[0] != "alpha" {
		t.Errorf("q2 = %+v", q2)
	}
	if q2.Description == "" || !strings.Contains(q2.Description, "alpha") {
		t.Errorf("q2 description = %q, want the options listed", q2.Description)
	}
	if _, has := props["q2_text"]; !has {
		t.Errorf("q2_text is missing for a question with options")
	}
	q3, ok := props["q3"]
	if !ok || q3.Type != SchemaTypeArray || q3.Items == nil || q3.Items.Type != SchemaTypeString || len(q3.Items.Enum) != 3 {
		t.Errorf("q3 = %+v", q3)
	}
	if _, has := props["q3_text"]; !has {
		t.Errorf("q3_text is missing for a multi-select question")
	}

	p.respond(srvReq.ID, map[string]any{
		"action": ElicitationActionAccept,
		"content": map[string]any{
			"q1":      "it crashes",
			"q2":      "beta",
			"q2_text": "when resizing",
			"q3":      []string{"one", "three"},
			"q3_text": "and maybe two",
		},
	})
	select {
	case resp := <-okCh:
		if len(resp.Answers) != 3 {
			t.Fatalf("answers = %+v, want 3", resp.Answers)
		}
		if resp.Answers[0].Text != "it crashes" || len(resp.Answers[0].Selected) != 0 {
			t.Errorf("answer 1 = %+v", resp.Answers[0])
		}
		if len(resp.Answers[1].Selected) != 1 || resp.Answers[1].Selected[0] != "beta" {
			t.Errorf("answer 2 selected = %v, want [beta]", resp.Answers[1].Selected)
		}
		if !strings.Contains(resp.Answers[1].Text, "when resizing") {
			t.Errorf("answer 2 text = %q, want the other answer", resp.Answers[1].Text)
		}
		if len(resp.Answers[2].Selected) != 2 || resp.Answers[2].Selected[0] != "one" || resp.Answers[2].Selected[1] != "three" {
			t.Errorf("answer 3 selected = %v, want [one three] in option order", resp.Answers[2].Selected)
		}
		if !strings.Contains(resp.Answers[2].Text, "and maybe two") {
			t.Errorf("answer 3 text = %q", resp.Answers[2].Text)
		}
	case err := <-errCh:
		t.Fatalf("Ask error: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatalf("Ask did not return")
	}
	host.endRun("run-1", nil)
	mustResult(t, <-promptCh)
}

func TestElicitationFreeTextWhereOptionsWereOffered(t *testing.T) {
	cases := []struct {
		name     string
		question agentcore.AskQuestion
		content  map[string]any
		wantSel  []string
		wantText string
	}{
		{
			name:     "single select answered outside the options",
			question: agentcore.AskQuestion{Question: "Pick", Options: []string{"a", "b"}},
			content:  map[string]any{"q1": "something else"},
			wantText: "something else",
		},
		{
			name:     "single select other text only",
			question: agentcore.AskQuestion{Question: "Pick", Options: []string{"a", "b"}},
			content:  map[string]any{"q1_text": "typed"},
			wantText: "typed",
		},
		{
			name:     "multi select as a comma-separated string",
			question: agentcore.AskQuestion{Question: "Pick", Options: []string{"a", "b", "c"}, Multi: true},
			content:  map[string]any{"q1": "c, a"},
			wantSel:  []string{"a", "c"},
		},
		{
			name:     "multi select with an unknown entry",
			question: agentcore.AskQuestion{Question: "Pick", Options: []string{"a", "b"}, Multi: true},
			content:  map[string]any{"q1": []string{"b", "zzz"}},
			wantSel:  []string{"b"},
			wantText: "zzz",
		},
		{
			name:     "empty content is an empty answer",
			question: agentcore.AskQuestion{Question: "Say anything"},
			content:  map[string]any{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The question is asked from inside a run, the way the question tool
			// does: an interaction is only ever answered while its run is active.
			run := startAskRun(t, agentcore.AskRequest{Questions: []agentcore.AskQuestion{tc.question}})
			srvReq := run.peer.nextServerRequest()
			run.peer.respond(srvReq.ID, map[string]any{"action": ElicitationActionAccept, "content": tc.content})
			select {
			case resp := <-run.okCh:
				if len(resp.Answers) != 1 {
					t.Fatalf("answers = %+v", resp.Answers)
				}
				ans := resp.Answers[0]
				if len(ans.Selected) != len(tc.wantSel) {
					t.Errorf("Selected = %v, want %v", ans.Selected, tc.wantSel)
				} else {
					for i := range tc.wantSel {
						if ans.Selected[i] != tc.wantSel[i] {
							t.Errorf("Selected = %v, want %v", ans.Selected, tc.wantSel)
						}
					}
				}
				if ans.Text != tc.wantText {
					t.Errorf("Text = %q, want %q", ans.Text, tc.wantText)
				}
			case err := <-run.errCh:
				t.Fatalf("Ask error: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatalf("Ask did not return")
			}
			run.finish()
		})
	}
}

func TestElicitationDeclineCancelAndBadValues(t *testing.T) {
	cases := []struct {
		name    string
		body    map[string]any
		wantErr string
	}{
		{"decline", map[string]any{"action": ElicitationActionDecline}, "declined"},
		{"cancel", map[string]any{"action": ElicitationActionCancel}, "cancelled"},
		{"unknown action", map[string]any{"action": "maybe"}, "unknown action"},
		{"missing action", map[string]any{}, "unknown action"},
		{"string field given a number", map[string]any{"action": ElicitationActionAccept, "content": map[string]any{"q1": 42}}, "must be a string"},
		{"array field given a number", map[string]any{"action": ElicitationActionAccept, "content": map[string]any{"q1": 42}}, "must be a string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var q agentcore.AskQuestion
			if strings.HasPrefix(tc.name, "array") {
				q = agentcore.AskQuestion{Question: "Pick", Options: []string{"a"}, Multi: true}
			} else {
				q = agentcore.AskQuestion{Question: "Say something"}
			}
			run := startAskRun(t, agentcore.AskRequest{Questions: []agentcore.AskQuestion{q}})
			srvReq := run.peer.nextServerRequest()
			run.peer.respond(srvReq.ID, tc.body)
			select {
			case err := <-run.errCh:
				if err == nil {
					t.Fatalf("Ask succeeded for %s", tc.name)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("error = %q, want it to mention %q", err.Error(), tc.wantErr)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("Ask did not return")
			}
			run.finish()
		})
	}
}

// askRun is one prompt run whose autoRun body asks the client a question.
type askRun struct {
	peer   *testPeer
	host   *fakeHost
	id     string
	okCh   chan agentcore.AskResponse
	errCh  chan error
	prompt <-chan rpcMsg
}

// startAskRun starts a session/prompt run that calls Prompter.Ask from inside
// the run (the only place the question tool ever asks) and returns the handles
// a test needs to answer the elicitation/create and see Ask's result.
func startAskRun(t *testing.T, ask agentcore.AskRequest) *askRun {
	t.Helper()
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(map[string]any{"elicitation": map[string]any{"form": map[string]any{}}})
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	run := &askRun{
		peer:  p,
		host:  host,
		id:    id,
		okCh:  make(chan agentcore.AskResponse, 1),
		errCh: make(chan error, 1),
	}
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, _ string, _ agenthost.SubmitRequest) {
		go func() {
			resp, err := req.Prompter.Ask(context.Background(), ask)
			if err != nil {
				run.errCh <- err
				return
			}
			run.okCh <- resp
		}()
	}
	host.mu.Unlock()

	run.prompt = p.callAsync2(MethodSessionPrompt, promptText(id, "ask me"))
	return run
}

// finish ends the run and asserts the prompt itself succeeded.
func (r *askRun) finish() {
	r.host.endRun("run-1", nil)
	mustResult(r.peer.t, <-r.prompt)
}

func TestElicitationNotSentWhenUnsupported(t *testing.T) {
	// Without the capability the adapter must not send anything on the wire.
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(map[string]any{})
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	done := make(chan struct{})
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		_, _ = req.Prompter.Ask(context.Background(), agentcore.AskRequest{
			Questions: []agentcore.AskQuestion{{Question: "Q"}},
		})
		close(done)
		h.endRun(runID, nil)
	}
	host.mu.Unlock()

	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("Ask did not return")
	}
	mustResult(t, <-promptCh)
	select {
	case m := <-p.reqs:
		t.Fatalf("an outbound request was sent without the capability: %s", m.Method)
	default:
	}
}

func TestElicitationUnsupportedErrorIsPlainToolError(t *testing.T) {
	// The exact error text the question tool surfaces (spec §3.10).
	if got := errElicitationUnsupported.Error(); got != "this client does not support interactive questions (elicitation.form)" {
		t.Errorf("errElicitationUnsupported = %q", got)
	}
}

var _ = json.Marshal
