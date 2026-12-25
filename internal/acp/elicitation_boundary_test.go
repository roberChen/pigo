package acp

// This file tests the boundaries of the question adapter (spec-acp-osc §3.10,
// §4.3) that the main elicitation tests do not reach: the 4000-rune field cap,
// the 16000-rune message cap (counted in runes, not bytes), the 20-option cap,
// a batch larger than the tool's own 10-question cap, the empty batch, the
// fail-closed guard outside a run, malformed content shapes and the interaction
// gate that serializes two questions asked at the same time.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/jsonrpc"
)

// newCaptureConn builds a connection whose every write lands in a buffer.
func newCaptureConn() *jsonrpc.Conn {
	return jsonrpc.NewConn(jsonrpc.ConnConfig{Reader: strings.NewReader(""), Writer: &syncBuffer{}})
}

func TestElicitationFieldCapsAndOptionCap(t *testing.T) {
	questions := make([]agentcore.AskQuestion, 0, 12)
	for i := 0; i < 12; i++ {
		opts := make([]string, 30)
		for j := range opts {
			opts[j] = "opt-" + itoa(i) + "-" + itoa(j)
		}
		questions = append(questions, agentcore.AskQuestion{
			Question: strings.Repeat("é", maxElicitationFieldRunes+500),
			Options:  opts,
		})
	}
	// A free-text question has no q<i>_text companion field.
	questions = append(questions, agentcore.AskQuestion{Question: "free text"})
	// A multi-select question offers the same 20 options inside its items.
	questions = append(questions, agentcore.AskQuestion{
		Question: "many",
		Options:  []string{"a", "b"},
		Multi:    true,
	})

	req := buildElicitationRequest("sess-caps", agentcore.AskRequest{Questions: questions})
	if req.Mode != ElicitationModeForm || req.SessionID != "sess-caps" {
		t.Fatalf("request header = %+v", req)
	}
	// 12 option questions get q<i> + q<i>_text, the multi one gets both and the
	// free-text one gets q<i> only.
	const wantProps = 12*2 + 2 + 1
	if len(req.RequestedSchema.Properties) != wantProps {
		t.Fatalf("properties = %d, want %d", len(req.RequestedSchema.Properties), wantProps)
	}
	for i := 0; i < 12; i++ {
		qid := "q" + itoa(i+1)
		p, ok := req.RequestedSchema.Properties[qid]
		if !ok {
			t.Fatalf("missing property %s", qid)
		}
		if got := len([]rune(p.Title)); got != maxElicitationFieldRunes {
			t.Errorf("%s title is %d runes, want the cap %d", qid, got, maxElicitationFieldRunes)
		}
		if got := len(p.Enum); got != maxElicitationOptions {
			t.Errorf("%s enum has %d options, want the cap %d", qid, got, maxElicitationOptions)
		}
		if p.Enum[0] != "opt-"+itoa(i)+"-0" || p.Enum[19] != "opt-"+itoa(i)+"-19" {
			t.Errorf("%s enum = %v, want the first 20 options in order", qid, p.Enum)
		}
		if strings.Contains(p.Description, "opt-"+itoa(i)+"-20") {
			t.Errorf("%s description names an option past the cap: %q", qid, p.Description)
		}
		if got := len([]rune(p.Description)); got > maxElicitationFieldRunes {
			t.Errorf("%s description is %d runes, want at most %d", qid, got, maxElicitationFieldRunes)
		}
		if _, ok := req.RequestedSchema.Properties[qid+"_text"]; !ok {
			t.Errorf("%s is missing its free-text companion", qid)
		}
	}
	if _, ok := req.RequestedSchema.Properties["q13_text"]; ok {
		t.Errorf("a free-text question got a q13_text companion field")
	}
	free, ok := req.RequestedSchema.Properties["q13"]
	if !ok || free.Type != SchemaTypeString || free.Enum != nil {
		t.Errorf("free-text property = %+v, want a plain string", free)
	}
	multi, ok := req.RequestedSchema.Properties["q14"]
	if !ok || multi.Type != SchemaTypeArray || multi.Items == nil {
		t.Fatalf("multi-select property = %+v, want an array with items", multi)
	}
	if len(multi.Items.Enum) != 2 || multi.Items.Enum[0] != "a" {
		t.Errorf("multi-select items = %+v, want the offered options", multi.Items)
	}

	// The message is capped at 16000 runes plus the truncation marker.
	if got := len([]rune(req.Message)); got <= maxElicitationMessage {
		t.Errorf("message is %d runes, want the cap applied", got)
	}
	if !strings.HasSuffix(req.Message, "\n… [truncated]") {
		t.Errorf("message does not end with the truncation marker: %q", req.Message[len(req.Message)-40:])
	}
	if got := len([]rune(strings.TrimSuffix(req.Message, "\n… [truncated]"))); got != maxElicitationMessage {
		t.Errorf("message body is %d runes, want %d", got, maxElicitationMessage)
	}
}

func TestElicitationShortMessageIsNotTruncated(t *testing.T) {
	req := buildElicitationRequest("s", agentcore.AskRequest{Questions: []agentcore.AskQuestion{
		{Question: "first"},
		{Question: "second"},
	}})
	if req.Message != "1. first\n2. second" {
		t.Errorf("message = %q, want the numbered questions", req.Message)
	}
	if strings.Contains(req.Message, "truncated") {
		t.Errorf("a short message was truncated")
	}
	// A question containing a newline stays readable in the message (only the
	// property title is collapsed).
	req = buildElicitationRequest("s", agentcore.AskRequest{Questions: []agentcore.AskQuestion{
		{Question: "line one\nline two"},
	}})
	if req.RequestedSchema.Properties["q1"].Title != "line one line two" {
		t.Errorf("title = %q, want the collapsed question", req.RequestedSchema.Properties["q1"].Title)
	}
}

func TestElicitationAnswerBoundaries(t *testing.T) {
	multi := agentcore.AskRequest{Questions: []agentcore.AskQuestion{
		{Question: "pick", Options: []string{"one", "two", "three", "a,b"}, Multi: true},
	}}
	single := agentcore.AskRequest{Questions: []agentcore.AskQuestion{
		{Question: "pick", Options: []string{"alpha", "beta"}},
	}}
	free := agentcore.AskRequest{Questions: []agentcore.AskQuestion{{Question: "say"}}}

	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	cases := []struct {
		name    string
		req     agentcore.AskRequest
		content map[string]json.RawMessage
		sel     []string
		text    string
		wantErr string
	}{
		{"array entry with a comma matches verbatim", multi, map[string]json.RawMessage{"q1": raw(`["a,b"]`)}, []string{"a,b"}, "", ""},
		{"comma string splits", multi, map[string]json.RawMessage{"q1": raw(`"one, two"`)}, []string{"one", "two"}, "", ""},
		{"unknown entries become text", multi, map[string]json.RawMessage{"q1": raw(`["one","custom","more"]`)}, []string{"one"}, "custom, more", ""},
		{"duplicates collapse and keep the offered order", multi, map[string]json.RawMessage{"q1": raw(`["three","one","three"]`)}, []string{"one", "three"}, "", ""},
		{"blank entries are ignored", multi, map[string]json.RawMessage{"q1": raw(`[""," one ", "  "]`)}, []string{"one"}, "", ""},
		{"empty array means no answer", multi, map[string]json.RawMessage{"q1": raw(`[]`)}, nil, "", ""},
		{"null field means no answer", multi, map[string]json.RawMessage{"q1": raw(`null`)}, nil, "", ""},
		{"text companion joins the selection", multi, map[string]json.RawMessage{"q1": raw(`["one"]`), "q1_text": raw(`" plus this "`)}, []string{"one"}, "plus this", ""},
		{"text companion alone is free text", multi, map[string]json.RawMessage{"q1_text": raw(`"only text"`)}, nil, "only text", ""},
		{"padded option still matches", single, map[string]json.RawMessage{"q1": raw(`"  beta  "`)}, []string{"beta"}, "", ""},
		{"single unknown is free text", single, map[string]json.RawMessage{"q1": raw(`"gamma"`)}, nil, "gamma", ""},
		{"single text companion appends", single, map[string]json.RawMessage{"q1": raw(`"alpha"`), "q1_text": raw(`"more"`)}, []string{"alpha"}, "more", ""},
		{"free text is trimmed", free, map[string]json.RawMessage{"q1": raw(`"  spaced  "`)}, nil, "spaced", ""},
		{"free text missing is empty", free, nil, nil, "", ""},
		{"array with a non-string element", multi, map[string]json.RawMessage{"q1": raw(`["one", 2]`)}, nil, "", "must be an array of strings"},
		{"array given a number", multi, map[string]json.RawMessage{"q1": raw(`7`)}, nil, "", "must be a string or an array of strings"},
		{"text companion given an object", single, map[string]json.RawMessage{"q1": raw(`"alpha"`), "q1_text": raw(`{}`)}, nil, "", "must be a string"},
		{"unknown keys are ignored", single, map[string]json.RawMessage{"q1": raw(`"alpha"`), "q9": raw(`"nope"`)}, []string{"alpha"}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			answers, err := answersFromElicitation(tc.req, CreateElicitationResponse{
				Action:  ElicitationActionAccept,
				Content: tc.content,
			})
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("expected an error mentioning %q", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("error = %q, want it to mention %q", err.Error(), tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(answers) != len(tc.req.Questions) {
				t.Fatalf("answers = %d, want %d", len(answers), len(tc.req.Questions))
			}
			got := answers[0]
			if len(got.Selected) != len(tc.sel) {
				t.Fatalf("selected = %v, want %v", got.Selected, tc.sel)
			}
			for i := range tc.sel {
				if got.Selected[i] != tc.sel[i] {
					t.Errorf("selected = %v, want %v", got.Selected, tc.sel)
					break
				}
			}
			if got.Text != tc.text {
				t.Errorf("text = %q, want %q", got.Text, tc.text)
			}
		})
	}

	// One answer per question, in the order the questions were asked.
	many := agentcore.AskRequest{Questions: []agentcore.AskQuestion{
		{Question: "one", Options: []string{"a", "b"}},
		{Question: "two"},
		{Question: "three", Options: []string{"x", "y"}, Multi: true},
	}}
	answers, err := answersFromElicitation(many, CreateElicitationResponse{
		Action: ElicitationActionAccept,
		Content: map[string]json.RawMessage{
			"q1": raw(`"b"`),
			"q2": raw(`"typed"`),
			"q3": raw(`["y","x"]`),
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(answers) != 3 {
		t.Fatalf("answers = %d, want 3", len(answers))
	}
	if answers[0].Selected[0] != "b" || answers[1].Text != "typed" {
		t.Errorf("answers = %+v", answers)
	}
	// The multi answer keeps the offered order, not the client's order.
	if len(answers[2].Selected) != 2 || answers[2].Selected[0] != "x" {
		t.Errorf("multi answer = %+v, want the offered order", answers[2])
	}
}

func TestElicitationEmptyBatchReturnsImmediately(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	// No elicitation capability at all: an empty batch must still be a no-op
	// success, not the unsupported error.
	p := startPeer(t, factory, nil)
	p.initialize(map[string]any{})
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	done := make(chan struct{})
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		resp, err := req.Prompter.Ask(context.Background(), agentcore.AskRequest{})
		if err != nil {
			t.Errorf("Ask with no questions: %v", err)
		}
		if len(resp.Answers) != 0 {
			t.Errorf("answers = %v, want none", resp.Answers)
		}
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
		t.Fatalf("an outbound request was sent for an empty batch: %s", m.Method)
	default:
	}
}

func TestElicitationOutsideAnActiveRunFailsClosed(t *testing.T) {
	srv := newListServer(nil)
	srv.clientCaps = ClientCapabilities{Elicitation: &ElicitationCapability{Form: json.RawMessage(`{}`)}}
	sess := newSession(srv, "no-run", t.TempDir())
	sess.conn = newCaptureConn()
	// No pump, no prompt waiter: nothing could ever cancel an interactive
	// request, so Ask must refuse before touching the connection.
	_, err := (&acpPrompter{sess: sess}).Ask(context.Background(), agentcore.AskRequest{
		Questions: []agentcore.AskQuestion{{Question: "anyone there?"}},
	})
	if err == nil {
		t.Fatalf("Ask outside a run succeeded")
	}
	if !strings.Contains(err.Error(), "no active run") {
		t.Errorf("error = %q, want the fail-closed refusal", err.Error())
	}
}

func TestElicitationMalformedResponseShape(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any
	}{
		{"content is a string", map[string]any{"action": ElicitationActionAccept, "content": "not an object"}},
		{"content is an array", map[string]any{"action": ElicitationActionAccept, "content": []any{"q1"}}},
		{"action is a number", map[string]any{"action": 7}},
		{"result is a string", map[string]any{"action": map[string]any{"nested": true}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := startAskRun(t, agentcore.AskRequest{Questions: []agentcore.AskQuestion{{Question: "Q"}}})
			srvReq := run.peer.nextServerRequest()
			run.peer.respond(srvReq.ID, tc.body)
			select {
			case err := <-run.errCh:
				if err == nil {
					t.Fatalf("Ask succeeded for a malformed response (%s)", tc.name)
				}
				if !strings.Contains(err.Error(), "elicitation") {
					t.Errorf("error = %q, want it to name the elicitation call", err.Error())
				}
			case resp := <-run.okCh:
				t.Fatalf("Ask returned %+v for a malformed response (%s)", resp, tc.name)
			case <-time.After(5 * time.Second):
				t.Fatalf("Ask did not return")
			}
			run.finish()
		})
	}
}

// TestElicitationConcurrentQuestionsSerialize pins the interaction gate: two
// questions asked at the same time do not reach the client at once — the second
// waits for the first answer and then gets its own elicitation/create, and each
// Ask receives the answer to the question it actually sent.
func TestElicitationConcurrentQuestionsSerialize(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(map[string]any{"elicitation": map[string]any{"form": map[string]any{}}})
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	type result struct{ question, answer string }
	type outcome struct {
		r   result
		err error
	}
	done := make(chan outcome, 2)
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, _ string, _ agenthost.SubmitRequest) {
		start := make(chan struct{})
		for _, q := range []string{"first?", "second?"} {
			go func(q string) {
				<-start
				resp, err := req.Prompter.Ask(context.Background(), agentcore.AskRequest{
					Questions: []agentcore.AskQuestion{{Question: q}},
				})
				if err != nil {
					done <- outcome{err: err}
					return
				}
				done <- outcome{r: result{question: q, answer: resp.Answers[0].Text}}
			}(q)
		}
		close(start)
	}
	host.mu.Unlock()
	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))

	askOf := func(m rpcMsg) (CreateElicitationRequest, string) {
		t.Helper()
		var form CreateElicitationRequest
		if err := json.Unmarshal(m.Params, &form); err != nil {
			t.Fatalf("decode elicitation/create: %v", err)
		}
		// The message is "1. <question>"; the question is what identifies the Ask.
		return form, strings.TrimPrefix(form.Message, "1. ")
	}

	firstReq := p.nextServerRequest()
	firstForm, firstQuestion := askOf(firstReq)
	// While the first question is unanswered no second one may be on the wire.
	select {
	case extra := <-p.reqs:
		t.Fatalf("a second request (%s) was sent before the first question was answered", extra.Method)
	case <-time.After(80 * time.Millisecond):
	}
	p.respond(firstReq.ID, map[string]any{
		"action":  ElicitationActionAccept,
		"content": map[string]any{"q1": "answer to " + firstQuestion},
	})

	secondReq := p.nextServerRequest()
	_, secondQuestion := askOf(secondReq)
	if secondQuestion == firstQuestion {
		t.Fatalf("the second question repeated %q", firstQuestion)
	}
	if secondQuestion != "first?" && secondQuestion != "second?" {
		t.Fatalf("second question = %q", secondQuestion)
	}
	p.respond(secondReq.ID, map[string]any{
		"action":  ElicitationActionAccept,
		"content": map[string]any{"q1": "answer to " + secondQuestion},
	})

	answers := map[string]string{}
	for i := 0; i < 2; i++ {
		select {
		case out := <-done:
			if out.err != nil {
				t.Fatalf("Ask failed: %v", out.err)
			}
			answers[out.r.question] = out.r.answer
		case <-time.After(5 * time.Second):
			t.Fatalf("an Ask never returned")
		}
	}
	for _, q := range []string{"first?", "second?"} {
		if want := "answer to " + q; answers[q] != want {
			t.Errorf("Ask(%q) got %q, want %q", q, answers[q], want)
		}
	}
	_ = firstForm
	host.endRun("run-1", nil)
	mustResult(t, <-promptCh)
}
