package acp

// Independent re-verification of the five A2 defect fixes (F-A2-1..F-A2-5),
// written against spec-acp-osc §3.2, §3.10, §3.12 and the frozen predicates in
// protocol.go. These tests exist to catch an incomplete or regressive fix:
//
//   - F-A2-1/F-A2-2: the capability gates agree with the frozen predicates over
//     the whole matrix (object / null / absent / wrong type), and a wrong-typed
//     declaration really sends no elicitation/create and no notice frame;
//   - F-A2-3: a nil AND an empty (non-nil) options slice both build a free-text
//     field and rebuild a free-text answer — on the schema side and the answer
//     side together — while non-empty options keep matching/falling back;
//   - F-A2-4: the cursor is a key, not a "first page" flag: zero-time cursors in
//     a mixed and an all-zero listing page strictly below their key, an empty
//     cursor still starts at page 1, and nextCursor walks the whole listing
//     exactly once;
//   - F-A2-5: a persisted session whose header records no cwd stays invisible
//     when it is not live (existing semantics), is listed with its live cwd plus
//     its stored Title/UpdatedAt when it is live (before and after session/load),
//     and every returned row carries a non-empty cwd.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	sessionstore "github.com/roberChen/pigo/internal/session"
)

// ---------------------------------------------------------------------------
// F-A2-1 / F-A2-2 — capability gates vs the frozen predicates
// ---------------------------------------------------------------------------

// TestA2FixFormElicitationGateMatchesFrozenPredicateOverMatrix re-verifies
// F-A2-1 after the fix: the gate the server consults and the frozen
// ElicitationCapability.SupportsForm() must give the same answer for every
// declaration shape in spec §3.2 — an object is support, everything else
// (absent, null, wrong type) is not.
func TestA2FixFormElicitationGateMatchesFrozenPredicateOverMatrix(t *testing.T) {
	cases := []struct {
		name string
		caps map[string]any
		want bool
	}{
		{"no capabilities", map[string]any{}, false},
		{"elicitation null", map[string]any{"elicitation": nil}, false},
		{"elicitation empty object", map[string]any{"elicitation": map[string]any{}}, false},
		{"form null", map[string]any{"elicitation": map[string]any{"form": nil}}, false},
		{"form empty object", map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}, true},
		{"form object with url null", map[string]any{"elicitation": map[string]any{"form": map[string]any{}, "url": nil}}, true},
		{"form object with url object", map[string]any{"elicitation": map[string]any{"form": map[string]any{}, "url": map[string]any{}}}, true},
		{"url only", map[string]any{"elicitation": map[string]any{"url": map[string]any{}}}, false},
		{"form string", map[string]any{"elicitation": map[string]any{"form": "yes"}}, false},
		{"form string of braces", map[string]any{"elicitation": map[string]any{"form": "{}"}}, false},
		{"form number", map[string]any{"elicitation": map[string]any{"form": 7}}, false},
		{"form bool", map[string]any{"elicitation": map[string]any{"form": true}}, false},
		{"form array", map[string]any{"elicitation": map[string]any{"form": []any{}}}, false},
		{"form array of objects", map[string]any{"elicitation": map[string]any{"form": []any{map[string]any{}}}}, false},
		// Unknown sibling members must not change the answer.
		{"form object with unknown siblings", map[string]any{"elicitation": map[string]any{"form": map[string]any{"schema": map[string]any{}}, "extra": 1}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := startPeer(t, factoryReturning(newFakeHost()), nil)
			p.initialize(tc.caps)

			got := p.server.clientSupportsFormElicitation()
			frozen := p.server.clientCaps.Elicitation.SupportsForm()
			if frozen != tc.want {
				t.Fatalf("frozen SupportsForm() = %v, want %v (test bug in the table)", frozen, tc.want)
			}
			if got != tc.want {
				t.Errorf("clientSupportsFormElicitation() = %v for %v, want %v", got, tc.caps["elicitation"], tc.want)
			}
			if got != frozen {
				t.Errorf("gate (%v) and frozen predicate (%v) disagree for %v", got, frozen, tc.caps["elicitation"])
			}
			// The session-level helper the question adapter actually consults
			// must follow the server gate. The probe session is deliberately not
			// registered in the server's table: shutdown waits for live sessions.
			sess := newSession(p.server, "caps-probe", t.TempDir())
			if s := sess.supportsElicitation(); s != tc.want {
				t.Errorf("session.supportsElicitation() = %v, want %v", s, tc.want)
			}
		})
	}
}

// TestA2FixNoticesGateMatchesFrozenPredicateOverMatrix is the same re-verification
// for F-A2-2: only a present, non-null object `session.notices` counts, and the
// gate agrees with ClientSessionCaps.SupportsNotices().
func TestA2FixNoticesGateMatchesFrozenPredicateOverMatrix(t *testing.T) {
	cases := []struct {
		name string
		caps map[string]any
		want bool
	}{
		{"no capabilities", map[string]any{}, false},
		{"session null", map[string]any{"session": nil}, false},
		{"session empty object", map[string]any{"session": map[string]any{}}, false},
		{"notices null", map[string]any{"session": map[string]any{"notices": nil}}, false},
		{"notices empty object", map[string]any{"session": map[string]any{"notices": map[string]any{}}}, true},
		{"notices bool", map[string]any{"session": map[string]any{"notices": true}}, false},
		{"notices string", map[string]any{"session": map[string]any{"notices": "yes"}}, false},
		{"notices string of braces", map[string]any{"session": map[string]any{"notices": "{}"}}, false},
		{"notices number", map[string]any{"session": map[string]any{"notices": 7}}, false},
		{"notices array", map[string]any{"session": map[string]any{"notices": []any{}}}, false},
		// configOptions is unrelated and must not enable notices.
		{"configOptions only", map[string]any{"session": map[string]any{"configOptions": map[string]any{"boolean": map[string]any{}}}}, false},
		{"notices object with configOptions", map[string]any{"session": map[string]any{"notices": map[string]any{}, "configOptions": map[string]any{}}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := startPeer(t, factoryReturning(newFakeHost()), nil)
			p.initialize(tc.caps)

			got := p.server.clientSupportsNotices()
			frozen := p.server.clientCaps.Session.SupportsNotices()
			if frozen != tc.want {
				t.Fatalf("frozen SupportsNotices() = %v, want %v (test bug in the table)", frozen, tc.want)
			}
			if got != tc.want {
				t.Errorf("clientSupportsNotices() = %v for %v, want %v", got, tc.caps["session"], tc.want)
			}
			if got != frozen {
				t.Errorf("gate (%v) and frozen predicate (%v) disagree for %v", got, frozen, tc.caps["session"])
			}
			sess := newSession(p.server, "caps-probe", t.TempDir())
			if s := sess.supportsNotices(); s != tc.want {
				t.Errorf("session.supportsNotices() = %v, want %v", s, tc.want)
			}
		})
	}
}

// TestA2FixWrongTypedFormSendsNoElicitationOverProtocol is the behavioural half
// of F-A2-1: for every wrong-typed (or absent) declaration the question adapter
// fails closed with the documented error and nothing reaches the wire; the
// object declaration still works.
func TestA2FixWrongTypedFormSendsNoElicitationOverProtocol(t *testing.T) {
	unsupported := []struct {
		name string
		caps map[string]any
	}{
		{"no elicitation", map[string]any{}},
		{"elicitation null", map[string]any{"elicitation": nil}},
		{"form null", map[string]any{"elicitation": map[string]any{"form": nil}}},
		{"form string", map[string]any{"elicitation": map[string]any{"form": "yes"}}},
		{"form number", map[string]any{"elicitation": map[string]any{"form": 7}}},
		{"form bool", map[string]any{"elicitation": map[string]any{"form": true}}},
		{"form array", map[string]any{"elicitation": map[string]any{"form": []any{}}}},
		{"url only", map[string]any{"elicitation": map[string]any{"url": map[string]any{}}}},
	}
	for _, tc := range unsupported {
		t.Run(tc.name, func(t *testing.T) {
			sink := captureDiag(t)
			host := newFakeHost()
			factory, reqs := captureHostRequest(t, host)
			p := startPeer(t, factory, nil)
			p.initialize(tc.caps)
			id, _ := newTestSession(t, p, t.TempDir())
			req := <-reqs

			type askOutcome struct {
				resp agentcore.AskResponse
				err  error
			}
			done := make(chan askOutcome, 1)
			host.mu.Lock()
			host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
				resp, err := req.Prompter.Ask(context.Background(), agentcore.AskRequest{
					Questions: []agentcore.AskQuestion{{Question: "Q", Options: []string{}}},
				})
				done <- askOutcome{resp: resp, err: err}
				h.endRun(runID, nil)
			}
			host.mu.Unlock()

			promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
			select {
			case out := <-done:
				if out.err == nil {
					t.Fatalf("Ask succeeded (%+v) without form support (capabilities %v)", out.resp, tc.caps)
				}
				if !strings.Contains(out.err.Error(), "does not support interactive questions") {
					t.Errorf("Ask error = %q, want the documented unsupported message", out.err.Error())
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("Ask did not return")
			}
			mustResult(t, <-promptCh)

			// Nothing interactive reached the wire.
			select {
			case m := <-p.reqs:
				t.Errorf("a server request (%s) was sent without form support: %s", m.Method, m.Params)
			case <-time.After(150 * time.Millisecond):
			}
			// A refused capability is not a protocol error: any diagnostic must
			// mention the unsupported capability, never a jsonrpc failure.
			if s := sink.String(); strings.Contains(s, "jsonrpc") {
				t.Errorf("unexpected jsonrpc diagnostic: %q", s)
			}
		})
	}

	// Positive control: the object declaration still opens the form.
	t.Run("form object sends the elicitation", func(t *testing.T) {
		host := newFakeHost()
		factory, reqs := captureHostRequest(t, host)
		p := startPeer(t, factory, nil)
		p.initialize(map[string]any{"elicitation": map[string]any{"form": map[string]any{}}})
		id, _ := newTestSession(t, p, t.TempDir())
		req := <-reqs

		okCh := make(chan agentcore.AskResponse, 1)
		errCh := make(chan error, 1)
		host.mu.Lock()
		host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
			resp, err := req.Prompter.Ask(context.Background(), agentcore.AskRequest{
				Questions: []agentcore.AskQuestion{{Question: "Q", Options: []string{}}},
			})
			if err != nil {
				errCh <- err
				h.endRun(runID, nil)
				return
			}
			okCh <- resp
			h.endRun(runID, nil)
		}
		host.mu.Unlock()

		promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
		elic := p.nextServerRequest()
		if elic.Method != MethodElicitationCreate {
			t.Fatalf("server request = %q, want %q", elic.Method, MethodElicitationCreate)
		}
		p.respond(elic.ID, map[string]any{
			"action":  ElicitationActionAccept,
			"content": map[string]any{"q1": "free answer"},
		})
		select {
		case err := <-errCh:
			t.Fatalf("Ask failed with form support: %v", err)
		case resp := <-okCh:
			if len(resp.Answers) != 1 || resp.Answers[0].Text != "free answer" {
				t.Errorf("answer = %+v, want the free-text answer", resp.Answers)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("Ask did not return")
		}
		mustResult(t, <-promptCh)
	})
}

// TestA2FixWrongTypedNoticesSendsNoNoticeFrame is the behavioural half of
// F-A2-2: a wrong-typed `session.notices` must produce no notice frame, while
// the object declaration still does.
func TestA2FixWrongTypedNoticesSendsNoNoticeFrame(t *testing.T) {
	runOne := func(t *testing.T, caps map[string]any) bool {
		t.Helper()
		host := newFakeHost()
		p := startPeer(t, factoryReturning(host), nil)
		p.initialize(caps)
		id, _ := newTestSession(t, p, t.TempDir())

		respCh := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
		waitFor(t, "the prompt to reach the host", func() bool { return host.submitCount() == 1 })
		host.emit(agenthost.Notice{Text: "a notice"})
		host.emit(agenthost.TurnEnd{
			RunID:   "run-1",
			Message: agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("ok")}, StopReason: agentcore.StopReasonEndTurn},
		})
		host.endRun("run-1", nil)
		mustResult(t, <-respCh)

		seen := false
		for {
			m, ok := p.nextNote(200 * time.Millisecond)
			if !ok {
				return seen
			}
			if strings.Contains(string(m.Params), `"notice"`) {
				seen = true
			}
		}
	}

	wrongTyped := []struct {
		name string
		caps map[string]any
	}{
		{"notices bool", map[string]any{"session": map[string]any{"notices": true}}},
		{"notices string", map[string]any{"session": map[string]any{"notices": "yes"}}},
		{"notices number", map[string]any{"session": map[string]any{"notices": 7}}},
		{"notices array", map[string]any{"session": map[string]any{"notices": []any{}}}},
		{"notices null", map[string]any{"session": map[string]any{"notices": nil}}},
		{"no session capability", map[string]any{}},
	}
	for _, tc := range wrongTyped {
		t.Run(tc.name, func(t *testing.T) {
			if runOne(t, tc.caps) {
				t.Errorf("a notice frame was sent with %v", tc.caps["session"])
			}
		})
	}
	t.Run("notices object sends the notice", func(t *testing.T) {
		if !runOne(t, map[string]any{"session": map[string]any{"notices": map[string]any{}}}) {
			t.Errorf("no notice frame was sent although the client declared session.notices: {}")
		}
	})
}

// ---------------------------------------------------------------------------
// F-A2-3 — empty vs non-empty options: schema and answer round trip
// ---------------------------------------------------------------------------

// TestA2FixEmptyAndNilOptionsBuildTheSameFreeTextField re-verifies F-A2-3 on
// the schema side: a nil options slice and an empty non-nil one both produce a
// plain free-text string field — no enum, no items, no selection description and
// no q<i>_text companion — while an offered list keeps the enum and the
// companion field.
func TestA2FixEmptyAndNilOptionsBuildTheSameFreeTextField(t *testing.T) {
	req := agentcore.AskRequest{Questions: []agentcore.AskQuestion{
		{Question: "nil options", Options: nil},
		{Question: "empty options", Options: []string{}},
		{Question: "empty options multi", Options: []string{}, Multi: true},
		{Question: "one of", Options: []string{"alpha", "beta"}},
		{Question: "many of", Options: []string{"one", "two"}, Multi: true},
	}}
	form := buildElicitationRequest("sess", req)
	if form.Mode != ElicitationModeForm || form.RequestedSchema.Type != SchemaTypeObject {
		t.Fatalf("form = %+v", form)
	}
	props := form.RequestedSchema.Properties
	for _, qid := range []string{"q1", "q2", "q3"} {
		prop, ok := props[qid]
		if !ok {
			t.Fatalf("%s is missing: %+v", qid, props)
		}
		if prop.Type != SchemaTypeString {
			t.Errorf("%s type = %q, want a free-text string", qid, prop.Type)
		}
		if len(prop.Enum) != 0 {
			t.Errorf("%s enum = %v, want none (an empty enum makes the form unanswerable)", qid, prop.Enum)
		}
		if prop.Items != nil {
			t.Errorf("%s items = %+v, want none", qid, prop.Items)
		}
		if prop.Description != "" {
			t.Errorf("%s description = %q, want none (no selection hint without options)", qid, prop.Description)
		}
		if extra, has := props[qid+"_text"]; has {
			t.Errorf("%s_text = %+v, want absent for a question with no options", qid, extra)
		}
	}
	// Control: the offered lists are unchanged.
	if q4 := props["q4"]; q4.Type != SchemaTypeString || len(q4.Enum) != 2 || q4.Enum[0] != "alpha" {
		t.Errorf("q4 = %+v, want the single-select enum", q4)
	}
	if _, has := props["q4_text"]; !has {
		t.Errorf("q4_text is missing for a single-select question")
	}
	if q5 := props["q5"]; q5.Type != SchemaTypeArray || q5.Items == nil || len(q5.Items.Enum) != 2 {
		t.Errorf("q5 = %+v, want the multi-select array", q5)
	}
	if _, has := props["q5_text"]; !has {
		t.Errorf("q5_text is missing for a multi-select question")
	}

	// The same answers must round-trip through the answer side.
	got, err := answersFromElicitation(req, CreateElicitationResponse{
		Action: ElicitationActionAccept,
		Content: map[string]json.RawMessage{
			"q1":      json.RawMessage(`"typed for nil"`),
			"q2":      json.RawMessage(`"typed for empty"`),
			"q3":      json.RawMessage(`"typed for empty multi"`),
			"q4":      json.RawMessage(`"beta"`),
			"q4_text": json.RawMessage(`"and a note"`),
			"q5":      json.RawMessage(`["one","two"]`),
		},
	})
	if err != nil {
		t.Fatalf("answersFromElicitation: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("answers = %+v, want 5", got)
	}
	for i, want := range []string{"typed for nil", "typed for empty", "typed for empty multi"} {
		if got[i].Text != want || len(got[i].Selected) != 0 {
			t.Errorf("answer %d = %+v, want free text %q with no selection", i+1, got[i], want)
		}
	}
	if len(got[3].Selected) != 1 || got[3].Selected[0] != "beta" {
		t.Errorf("answer 4 selected = %v, want [beta]", got[3].Selected)
	}
	if !strings.Contains(got[3].Text, "and a note") {
		t.Errorf("answer 4 text = %q, want the q4_text note", got[3].Text)
	}
	if len(got[4].Selected) != 2 || got[4].Selected[0] != "one" || got[4].Selected[1] != "two" {
		t.Errorf("answer 5 selected = %v, want [one two]", got[4].Selected)
	}
}

// TestA2FixEmptyOptionsAnswerStaysFreeText pins the answer side of F-A2-3: with
// no options offered nothing is matched against an option list, so a value that
// happens to look like a choice is still free text, and the field type declared
// by the schema (string) is the one the answer side accepts.
func TestA2FixEmptyOptionsAnswerStaysFreeText(t *testing.T) {
	req := agentcore.AskRequest{Questions: []agentcore.AskQuestion{
		{Question: "empty options", Options: []string{}},
		{Question: "empty options multi", Options: []string{}, Multi: true},
	}}

	// A value equal to what used to be an option is free text now.
	got, err := answersFromElicitation(req, CreateElicitationResponse{
		Action: ElicitationActionAccept,
		Content: map[string]json.RawMessage{
			"q1": json.RawMessage(`"alpha"`),
			"q2": json.RawMessage(`"beta"`),
		},
	})
	if err != nil {
		t.Fatalf("answersFromElicitation: %v", err)
	}
	for i, want := range []string{"alpha", "beta"} {
		if got[i].Text != want || len(got[i].Selected) != 0 {
			t.Errorf("answer %d = %+v, want free text %q and no selection", i+1, got[i], want)
		}
	}

	// An empty submission leaves the answer empty (never a fabricated choice).
	got, err = answersFromElicitation(req, CreateElicitationResponse{Action: ElicitationActionAccept})
	if err != nil {
		t.Fatalf("answersFromElicitation (empty accept): %v", err)
	}
	for i, a := range got {
		if !a.IsEmpty() {
			t.Errorf("answer %d = %+v, want empty", i+1, a)
		}
	}

	// The schema declared a string field, so a non-string value is a malformed
	// response for that question (both questions declare string now).
	if _, err := answersFromElicitation(req, CreateElicitationResponse{
		Action:  ElicitationActionAccept,
		Content: map[string]json.RawMessage{"q2": json.RawMessage(`["beta"]`)},
	}); err == nil {
		t.Errorf("a JSON array was accepted for a free-text string field")
	}
}

// TestA2FixEmptyOptionsRoundTripOverProtocol drives the F-A2-3 boundary through
// a real connection: the schema written to the client for an empty options slice
// carries no enum/items/q<i>_text, and the accepted value comes back as Text.
func TestA2FixEmptyOptionsRoundTripOverProtocol(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(map[string]any{"elicitation": map[string]any{"form": map[string]any{}}})
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	ask := agentcore.AskRequest{Questions: []agentcore.AskQuestion{
		{Question: "Describe it", Options: []string{}},
		{Question: "List them", Options: []string{}, Multi: true},
		{Question: "Choose one", Options: []string{"red", "blue"}},
	}}
	okCh := make(chan agentcore.AskResponse, 1)
	errCh := make(chan error, 1)
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		resp, err := req.Prompter.Ask(context.Background(), ask)
		if err != nil {
			errCh <- err
			h.endRun(runID, nil)
			return
		}
		okCh <- resp
		h.endRun(runID, nil)
	}
	host.mu.Unlock()

	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
	srvReq := p.nextServerRequest()
	if srvReq.Method != MethodElicitationCreate {
		t.Fatalf("server request = %q, want %q", srvReq.Method, MethodElicitationCreate)
	}
	var params CreateElicitationRequest
	if err := json.Unmarshal(srvReq.Params, &params); err != nil {
		t.Fatalf("decode elicitation/create: %v", err)
	}
	props := params.RequestedSchema.Properties
	for _, qid := range []string{"q1", "q2"} {
		prop, ok := props[qid]
		if !ok {
			t.Fatalf("%s is missing from the wire schema: %s", qid, srvReq.Params)
		}
		if prop.Type != SchemaTypeString || len(prop.Enum) != 0 || prop.Items != nil || prop.Description != "" {
			t.Errorf("%s on the wire = %+v, want a plain free-text string field", qid, prop)
		}
		if _, has := props[qid+"_text"]; has {
			t.Errorf("%s_text appeared on the wire for a no-options question", qid)
		}
	}
	if raw := string(srvReq.Params); strings.Contains(raw, `"enum":[]`) || strings.Contains(raw, `"enum":null`) {
		t.Errorf("the wire schema carries an empty enum: %s", raw)
	}
	// Control: q3 still offers its two choices.
	if q3 := props["q3"]; len(q3.Enum) != 2 {
		t.Errorf("q3 on the wire = %+v, want the offered enum", q3)
	}

	p.respond(srvReq.ID, map[string]any{
		"action":  ElicitationActionAccept,
		"content": map[string]any{"q1": "it is slow", "q2": "one, two", "q3": "blue"},
	})
	select {
	case err := <-errCh:
		t.Fatalf("Ask failed: %v", err)
	case resp := <-okCh:
		if len(resp.Answers) != 3 {
			t.Fatalf("answers = %+v, want 3", resp.Answers)
		}
		if resp.Answers[0].Text != "it is slow" || len(resp.Answers[0].Selected) != 0 {
			t.Errorf("answer 1 = %+v, want free text", resp.Answers[0])
		}
		if resp.Answers[1].Text != "one, two" || len(resp.Answers[1].Selected) != 0 {
			t.Errorf("answer 2 = %+v, want free text (no option list was offered)", resp.Answers[1])
		}
		if len(resp.Answers[2].Selected) != 1 || resp.Answers[2].Selected[0] != "blue" {
			t.Errorf("answer 3 selected = %v, want [blue]", resp.Answers[2].Selected)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Ask did not return")
	}
	mustResult(t, <-promptCh)
}

// ---------------------------------------------------------------------------
// F-A2-4 — the cursor is a key, not a "first page" flag
// ---------------------------------------------------------------------------

// seedZeroTimeSession writes a persisted session whose header carries a zero
// updatedAt (the shape a legacy or hand-written file has).
func seedZeroTimeSession(t *testing.T, store *sessionstore.Store, id, cwd string) {
	t.Helper()
	if err := store.Save(sessionstore.SessionHeader{ID: id, Cwd: cwd}, nil); err != nil {
		t.Fatalf("seed zero-time session %s: %v", id, err)
	}
}

// TestA2FixZeroTimeCursorPagingMatrix re-verifies F-A2-4 over a mixed listing
// (non-zero rows plus 50 zero-time rows): the zero time is the smallest key of
// the (updatedAt desc, sessionId desc) order, so a zero-time cursor pages
// strictly below its key, a non-zero cursor does the same, an empty cursor is
// still page 1, and walking nextCursor visits every row exactly once.
func TestA2FixZeroTimeCursorPagingMatrix(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	const zeroRows = SessionListPageSize // 50 zero-time rows
	tJan2 := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	tJan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	seedPersisted(t, store, "n-002", cwd, "", tJan2, nil)
	seedPersisted(t, store, "n-001", cwd, "", tJan1, nil)
	for i := 0; i < zeroRows; i++ {
		seedZeroTimeSession(t, store, "z-"+pad3(i), cwd)
	}
	srv := newListServer(store)

	// Expected order: n-002, n-001, then z-049 .. z-000 (all zero time, id desc).
	full := make([]string, 0, zeroRows+2)
	full = append(full, "n-002", "n-001")
	for i := zeroRows - 1; i >= 0; i-- {
		full = append(full, "z-"+pad3(i))
	}

	// Page 1, no cursor: the first 50 rows, cursor = (zero, z-002).
	first, err := listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if got := listIDs(first); !equalStrings(got, full[:SessionListPageSize]) {
		t.Fatalf("page 1 = %v, want the first %d of the (updatedAt desc, sessionId desc) order", got, SessionListPageSize)
	}
	if first.Sessions[0].UpdatedAt != tJan2.UTC().Format(time.RFC3339Nano) {
		t.Errorf("page 1 first row updatedAt = %q, want the JAN-2 key", first.Sessions[0].UpdatedAt)
	}
	if first.Sessions[2].UpdatedAt != (time.Time{}).UTC().Format(time.RFC3339Nano) {
		t.Errorf("page 1 third row updatedAt = %q, want the zero-time key", first.Sessions[2].UpdatedAt)
	}
	if first.NextCursor == "" {
		t.Fatalf("page 1 has no nextCursor with %d rows left", len(full)-SessionListPageSize)
	}

	// Page 2 from that cursor: the two zero-time rows below (zero, z-002).
	second, err := listCall(t, srv, map[string]any{"cursor": first.NextCursor})
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if got := listIDs(second); !equalStrings(got, []string{"z-001", "z-000"}) {
		t.Fatalf("page 2 = %v, want [z-001 z-000] (strictly below the zero-time cursor key)", got)
	}
	if second.NextCursor != "" {
		t.Errorf("page 2 nextCursor = %q, want empty on the last page", second.NextCursor)
	}

	// An explicit empty cursor is still page 1.
	explicitEmpty, err := listCall(t, srv, map[string]any{"cursor": ""})
	if err != nil {
		t.Fatalf("session/list with an empty cursor: %v", err)
	}
	if got := listIDs(explicitEmpty); !equalStrings(got, full[:SessionListPageSize]) {
		t.Fatalf("empty cursor = %v, want the first page", got)
	}

	// A cursor naming the last non-zero row pages everything below it: the
	// remaining non-zero row plus all 50 zero-time rows = 51 rows, so one full
	// page and one more row.
	belowNonZero, err := listCall(t, srv, map[string]any{"cursor": encodeListCursor(tJan2, "n-002")})
	if err != nil {
		t.Fatalf("session/list below a non-zero cursor: %v", err)
	}
	if len(belowNonZero.Sessions) != SessionListPageSize {
		t.Fatalf("rows below the newest row = %d, want a full page of %d", len(belowNonZero.Sessions), SessionListPageSize)
	}
	wantBelow := append([]string{"n-001"}, full[2:SessionListPageSize+1]...)
	if got := listIDs(belowNonZero); !equalStrings(got, wantBelow) {
		t.Fatalf("rows below n-002 = %v, want %v", got, wantBelow)
	}
	if belowNonZero.NextCursor == "" {
		t.Fatalf("a full page with one row left has no nextCursor")
	}
	last, err := listCall(t, srv, map[string]any{"cursor": belowNonZero.NextCursor})
	if err != nil {
		t.Fatalf("last page: %v", err)
	}
	if got := listIDs(last); !equalStrings(got, []string{"z-000"}) {
		t.Fatalf("last page = %v, want [z-000]", got)
	}
	if last.NextCursor != "" {
		t.Errorf("last page nextCursor = %q, want empty", last.NextCursor)
	}

	// A cursor on the older non-zero row: all 50 zero-time rows follow, exactly
	// one full page and no nextCursor.
	belowOlder, err := listCall(t, srv, map[string]any{"cursor": encodeListCursor(tJan1, "n-001")})
	if err != nil {
		t.Fatalf("session/list below the older non-zero row: %v", err)
	}
	if got := listIDs(belowOlder); !equalStrings(got, full[2:]) {
		t.Fatalf("rows below n-001 = %v, want the 50 zero-time rows", got)
	}
	if belowOlder.NextCursor != "" {
		t.Errorf("a page of exactly %d rows has a nextCursor %q, want none", SessionListPageSize, belowOlder.NextCursor)
	}

	// Explicit zero-time cursors: the key decides, not a "first page" flag.
	zeroCursorCases := []struct {
		name   string
		id     string
		want   []string
		reason string
	}{
		{"above every zero-time row", "z-999", full[2:], "every zero-time id sorts below z-999"},
		{"between two zero-time rows", "z-002", []string{"z-001", "z-000"}, "only ids strictly below z-002 follow"},
		{"at the smallest zero-time row", "z-000", []string{}, "nothing sorts below the smallest key"},
		{"below every zero-time row", "a", []string{}, "no zero-time id sorts below a"},
	}
	for _, tc := range zeroCursorCases {
		t.Run("zero-time cursor "+tc.name, func(t *testing.T) {
			page, err := listCall(t, srv, map[string]any{"cursor": encodeListCursor(time.Time{}, tc.id)})
			if err != nil {
				t.Fatalf("session/list with a zero-time cursor: %v", err)
			}
			if got := listIDs(page); !equalStrings(got, tc.want) {
				t.Errorf("rows = %v, want %v (%s)", got, tc.want, tc.reason)
			}
			if page.NextCursor != "" {
				t.Errorf("nextCursor = %q, want empty (the result never exceeds one page)", page.NextCursor)
			}
		})
	}

	// Walking nextCursor from page 1 must visit every row exactly once.
	var walked []string
	cursor := ""
	for step := 0; step < 5; step++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		page, err := listCall(t, srv, params)
		if err != nil {
			t.Fatalf("walk step %d: %v", step, err)
		}
		walked = append(walked, listIDs(page)...)
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if !equalStrings(walked, full) {
		t.Errorf("cursor walk = %v, want %v (every row exactly once, in order)", walked, full)
	}
}

// TestA2FixZeroTimeCursorAllZeroListing re-verifies F-A2-4 on the all-zero
// listing (the shape that made a client loop over page 1 forever): 50 zero-time
// rows plus one, one page at a time.
func TestA2FixZeroTimeCursorAllZeroListing(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	const total = SessionListPageSize + 1
	for i := 0; i < total; i++ {
		seedZeroTimeSession(t, store, "z-"+pad3(i), cwd)
	}
	srv := newListServer(store)

	first, err := listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if len(first.Sessions) != SessionListPageSize || first.NextCursor == "" {
		t.Fatalf("page 1 = %d rows, nextCursor %q; want %d rows and a cursor", len(first.Sessions), first.NextCursor, SessionListPageSize)
	}
	second, err := listCall(t, srv, map[string]any{"cursor": first.NextCursor})
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if got := listIDs(second); !equalStrings(got, []string{"z-000"}) {
		t.Fatalf("page 2 = %v, want [z-000] (a cursor at the zero time pages below its key, it does not restart at page 1)", got)
	}
	if second.NextCursor != "" {
		t.Errorf("page 2 nextCursor = %q, want empty on the last page", second.NextCursor)
	}
	// The second page must not repeat any row of the first.
	seen := map[string]bool{}
	for _, id := range listIDs(first) {
		seen[id] = true
	}
	for _, id := range listIDs(second) {
		if seen[id] {
			t.Errorf("row %q appeared on both pages", id)
		}
	}
}

// ---------------------------------------------------------------------------
// F-A2-5 — legacy sessions whose header records no cwd
// ---------------------------------------------------------------------------

// TestA2FixLegacyEmptyCwdListMatrix re-verifies F-A2-5 and pins the semantics
// the fix had to preserve: a persisted session with no cwd in its header is
// invisible while it is not live, but a live one is listed with its live cwd
// plus the stored Title/UpdatedAt (never a fabricated creation time), and the
// cwd filter keeps working.
func TestA2FixLegacyEmptyCwdListMatrix(t *testing.T) {
	store := newTestStore(t)
	liveCwd := t.TempDir()
	otherCwd := t.TempDir()
	stored := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	const legacyID = "legacy-a"
	const plainID = "plain-b"

	// Legacy: a file with no cwd but a stored title and timestamp.
	if err := store.Save(sessionstore.SessionHeader{
		ID: legacyID, CreatedAt: stored.Add(-time.Hour), UpdatedAt: stored, Title: "Old Title",
	}, nil); err != nil {
		t.Fatalf("seed legacy session: %v", err)
	}
	// A normal persisted session, and a sub-agent transcript that must never
	// become a row.
	seedPersisted(t, store, plainID, otherCwd, "Plain", stored.Add(-48*time.Hour), nil)
	if err := store.Save(sessionstore.SessionHeader{
		ID: "sub-c", Cwd: otherCwd, SubAgent: "explorer", CreatedAt: stored, UpdatedAt: stored,
	}, nil); err != nil {
		t.Fatalf("seed sub-agent transcript: %v", err)
	}

	srv := newListServer(store)

	// 1. No live sessions: the empty-cwd file is not listed (existing semantics
	// preserved — a row must carry an absolute cwd).
	page, err := listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("session/list: %v", err)
	}
	if got := listIDs(page); !equalStrings(got, []string{plainID}) {
		t.Fatalf("rows with no live session = %v, want only %q (legacy empty-cwd and sub-agent rows stay invisible)", got, plainID)
	}
	for _, row := range page.Sessions {
		if row.Cwd == "" {
			t.Errorf("row %q has an empty cwd", row.SessionID)
		}
	}

	// 2. The legacy session becomes live: it is listed with the live cwd and the
	// stored title / UpdatedAt.
	addLiveSession(srv, legacyID, liveCwd, stateIdle, time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC), "", "")
	page, err = listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("session/list with the legacy session live: %v", err)
	}
	if got := listIDs(page); !equalStrings(got, []string{legacyID, plainID}) {
		t.Fatalf("rows with the legacy session live = %v, want [%s %s] (legacy first: newer stored UpdatedAt)", got, legacyID, plainID)
	}
	legacyRow := page.Sessions[0]
	if legacyRow.Cwd != liveCwd {
		t.Errorf("legacy cwd = %q, want the live cwd %q", legacyRow.Cwd, liveCwd)
	}
	if legacyRow.Title != "Old Title" {
		t.Errorf("legacy title = %q, want the stored title %q", legacyRow.Title, "Old Title")
	}
	if got, want := legacyRow.UpdatedAt, stored.UTC().Format(time.RFC3339Nano); got != want {
		t.Errorf("legacy updatedAt = %q, want the stored %q (never a fabricated creation time)", got, want)
	}

	// 3. The cwd filter applies to the legacy session through its live cwd.
	filtered, err := listCall(t, srv, map[string]any{"cwd": liveCwd})
	if err != nil {
		t.Fatalf("session/list cwd filter: %v", err)
	}
	if got := listIDs(filtered); !equalStrings(got, []string{legacyID}) {
		t.Fatalf("rows for cwd %q = %v, want [%s]", liveCwd, got, legacyID)
	}
	filtered, err = listCall(t, srv, map[string]any{"cwd": otherCwd})
	if err != nil {
		t.Fatalf("session/list cwd filter (other): %v", err)
	}
	if got := listIDs(filtered); !equalStrings(got, []string{plainID}) {
		t.Fatalf("rows for cwd %q = %v, want [%s]", otherCwd, got, plainID)
	}
	filtered, err = listCall(t, srv, map[string]any{"cwd": t.TempDir()})
	if err != nil {
		t.Fatalf("session/list cwd filter (unused): %v", err)
	}
	if len(filtered.Sessions) != 0 {
		t.Errorf("rows for an unused cwd = %v, want none", listIDs(filtered))
	}

	// 4. A live override title wins over the stored one.
	addLiveSession(srv, legacyID, liveCwd, stateIdle, time.Now().UTC(), "live title", "")
	page, err = listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("session/list with a live title: %v", err)
	}
	if got := page.Sessions[0].Title; got != "live title" {
		t.Errorf("title with a live override = %q, want %q", got, "live title")
	}
	// A second legacy file with no stored title falls back to the preview of the
	// first prompt, still with the stored UpdatedAt.
	stored2 := time.Date(2026, 3, 3, 3, 3, 3, 0, time.UTC)
	if err := store.Save(sessionstore.SessionHeader{
		ID: "legacy-e", CreatedAt: stored2.Add(-time.Hour), UpdatedAt: stored2,
	}, nil); err != nil {
		t.Fatalf("seed second legacy session: %v", err)
	}
	addLiveSession(srv, "legacy-e", liveCwd, stateIdle, time.Now().UTC(), "", "hello from the first prompt")
	page, err = listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("session/list with a preview-only legacy session: %v", err)
	}
	var previewRow *SessionInfo
	for i := range page.Sessions {
		if page.Sessions[i].SessionID == "legacy-e" {
			previewRow = &page.Sessions[i]
		}
	}
	if previewRow == nil {
		t.Fatalf("the live legacy session with a first prompt was not listed: %v", listIDs(page))
	}
	if previewRow.Title != "hello from the first prompt" {
		t.Errorf("preview fallback title = %q, want the first prompt preview", previewRow.Title)
	}
	if got, want := previewRow.UpdatedAt, stored2.UTC().Format(time.RFC3339Nano); got != want {
		t.Errorf("preview-only legacy updatedAt = %q, want the stored %q", got, want)
	}
	// The stored title still wins over the preview when both exist.
	var legacyRow2 *SessionInfo
	for i := range page.Sessions {
		if page.Sessions[i].SessionID == legacyID {
			legacyRow2 = &page.Sessions[i]
		}
	}
	if legacyRow2 == nil {
		t.Fatalf("the live legacy session vanished from the listing: %v", listIDs(page))
	}
	if legacyRow2.Title != "live title" {
		t.Errorf("legacy row title = %q, want the live override to win over the stored title", legacyRow2.Title)
	}
	if got, want := legacyRow2.UpdatedAt, stored.UTC().Format(time.RFC3339Nano); got != want {
		t.Errorf("legacy row updatedAt with a live override = %q, want the stored %q", got, want)
	}
	// Remove the second session so the remaining steps see only legacy-a.
	delete(srv.sessions, "legacy-e")

	// 5. A live legacy session that is closing is hidden entirely (not listed at
	// all, and its persisted row is hidden too).
	srv.sessions[legacyID].state = stateClosing
	page, err = listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("session/list with a closing legacy session: %v", err)
	}
	if got := listIDs(page); !equalStrings(got, []string{plainID}) {
		t.Errorf("rows with the legacy session closing = %v, want only %q", got, plainID)
	}

	// 6. An unpersisted live session still uses its immutable creation time,
	// never the request time.
	srv.sessions[legacyID].state = stateIdle
	created := time.Date(2026, 7, 7, 7, 7, 7, 0, time.UTC)
	addLiveSession(srv, "fresh-d", t.TempDir(), stateIdle, created, "fresh", "")
	page, err = listCall(t, srv, nil)
	if err != nil {
		t.Fatalf("session/list with an unpersisted session: %v", err)
	}
	var freshUpdatedAt string
	for _, row := range page.Sessions {
		if row.SessionID == "fresh-d" {
			freshUpdatedAt = row.UpdatedAt
		}
	}
	if freshUpdatedAt != created.Format(time.RFC3339Nano) {
		t.Errorf("unpersisted session updatedAt = %q, want its creation time %q", freshUpdatedAt, created.Format(time.RFC3339Nano))
	}
	// Every row still carries a non-empty cwd.
	for _, row := range page.Sessions {
		if strings.TrimSpace(row.Cwd) == "" {
			t.Errorf("row %q leaked an empty cwd", row.SessionID)
		}
	}
}

// TestA2FixLegacyEmptyCwdAfterLoadOverProtocol is the same F-A2-5 boundary over
// a real connection: loading a legacy (no cwd) session makes session/list report
// the stored UpdatedAt and Title with the loaded cwd, and the cwd filter finds
// it.
func TestA2FixLegacyEmptyCwdAfterLoadOverProtocol(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	stored := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	const id = "20260101-000000-000000-legfix01"
	if err := store.Save(sessionstore.SessionHeader{
		ID: id, CreatedAt: stored.Add(-time.Hour), UpdatedAt: stored, Title: "Legacy stored",
	}, nil); err != nil {
		t.Fatalf("seed legacy session: %v", err)
	}
	p := startPeer(t, factoryReturning(newFakeHost()), withStore(store))
	p.initialize(nil)

	// Before the load the legacy session is invisible.
	resp := p.call(MethodSessionList, map[string]any{})
	mustResult(t, resp)
	var before ListSessionsResponse
	if err := json.Unmarshal(resp.Result, &before); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(before.Sessions) != 0 {
		t.Fatalf("a legacy session with no cwd and no live host was listed: %+v", before.Sessions)
	}

	mustResult(t, p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}))

	resp = p.call(MethodSessionList, map[string]any{})
	mustResult(t, resp)
	var after ListSessionsResponse
	if err := json.Unmarshal(resp.Result, &after); err != nil {
		t.Fatalf("decode list after load: %v", err)
	}
	if len(after.Sessions) != 1 || after.Sessions[0].SessionID != id {
		t.Fatalf("rows after load = %+v, want the loaded legacy session", after.Sessions)
	}
	row := after.Sessions[0]
	if row.Cwd != cwd {
		t.Errorf("cwd after load = %q, want %q", row.Cwd, cwd)
	}
	if row.Title != "Legacy stored" {
		t.Errorf("title after load = %q, want the stored title", row.Title)
	}
	if got, want := row.UpdatedAt, stored.UTC().Format(time.RFC3339Nano); got != want {
		t.Errorf("updatedAt after load = %q, want the persisted %q", got, want)
	}

	// The cwd filter reaches the loaded legacy session through its loaded cwd.
	resp = p.call(MethodSessionList, map[string]any{"cwd": cwd})
	mustResult(t, resp)
	var filtered ListSessionsResponse
	if err := json.Unmarshal(resp.Result, &filtered); err != nil {
		t.Fatalf("decode filtered list: %v", err)
	}
	if len(filtered.Sessions) != 1 || filtered.Sessions[0].SessionID != id {
		t.Errorf("filtered rows = %+v, want the loaded legacy session", filtered.Sessions)
	}
	resp = p.call(MethodSessionList, map[string]any{"cwd": t.TempDir()})
	mustResult(t, resp)
	var none ListSessionsResponse
	if err := json.Unmarshal(resp.Result, &none); err != nil {
		t.Fatalf("decode filtered list: %v", err)
	}
	if len(none.Sessions) != 0 {
		t.Errorf("rows for an unrelated cwd = %+v, want none", none.Sessions)
	}
}
