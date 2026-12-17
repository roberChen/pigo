package tui

// Tests for the TUI side of the question tool: the panel the operator sees, the
// answer paths (numbered option, multi-select, typed text, cancel), the review step
// that must be confirmed before answers are released, the asker that bridges the
// run goroutine to the message loop, and the Prompter wiring the run's asker is
// installed through (TestAskViaPrompterTool).

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
)

// askTestModel builds a sized model and puts it in the running state a real run
// would have while a question is pending.
func askTestModel(t *testing.T) Model {
	t.Helper()
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	m.running = true
	m.spinner.begin(time.Now(), "")
	m.relayout()
	return m
}

// askOneQuestion asks a single question and returns the model plus the reply channel.
func askOneQuestion(t *testing.T, question string, options ...string) (Model, chan agentcore.AskResponse) {
	t.Helper()
	m := askTestModel(t)
	reply := make(chan agentcore.AskResponse, 1)
	m = apply(t, m, questionAskedMsg{
		questions: []agentcore.AskQuestion{{Question: question, Options: options}},
		reply:     reply,
	})
	if m.ask == nil {
		t.Fatal("questionAskedMsg should open the panel")
	}
	return m, reply
}

// received drains the reply channel, failing when the panel has not submitted.
func received(t *testing.T, reply <-chan agentcore.AskResponse) agentcore.AskResponse {
	t.Helper()
	select {
	case got := <-reply:
		return got
	case <-time.After(50 * time.Millisecond):
		t.Fatal("the panel did not submit an answer")
		return agentcore.AskResponse{}
	}
}

// notSubmitted asserts the panel is still holding the answers.
func notSubmitted(t *testing.T, reply chan agentcore.AskResponse) {
	t.Helper()
	select {
	case got := <-reply:
		t.Fatalf("the panel submitted before review was confirmed: %+v", got)
	default:
	}
}

// TestAskPanelShowsQuestionAndAnswersWithOption verifies the panel renders the
// question with its suggested answers and that a digit picks that option. The digit
// alone must not submit: the batch goes through the review screen first.
func TestAskPanelShowsQuestionAndAnswersWithOption(t *testing.T) {
	m, reply := askOneQuestion(t, "Deploy now?", "yes", "no")

	content := screenTextOf(m)
	for _, want := range []string{"Deploy now?", "1) yes", "2) no", "Enter review"} {
		if !hasText(content, want) {
			t.Fatalf("panel missing %q:\n%s", want, content)
		}
	}

	m = apply(t, m, tea.KeyPressMsg{Code: '2', Text: "2"})
	notSubmitted(t, reply)

	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter}) // to the review
	if m.ask == nil || m.ask.stage != askStageReviewing {
		t.Fatalf("Enter should move to the review stage, stage = %v", m.ask.stage)
	}
	review := screenTextOf(m)
	if !hasText(review, "→ no") {
		t.Fatalf("review should show the chosen option:\n%s", review)
	}

	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter}) // submit
	if got := received(t, reply); len(got.Answers) != 1 || strings.Join(got.Answers[0].Selected, ",") != "no" {
		t.Errorf("answer = %+v, want option no", got)
	}
	if m.ask != nil {
		t.Error("the panel should close once submitted")
	}
	if !m.input.Focused() || m.ask != nil {
		t.Error("the composer should be handed back after submission")
	}
}

// TestAskPanelAcceptsTypedAnswer verifies free-text answering: keys edit the
// composer and the typed buffer rides along as the answer's text.
func TestAskPanelAcceptsTypedAnswer(t *testing.T) {
	m, reply := askOneQuestion(t, "Which branch?")

	m = typeText(t, m, "release/2.0")
	if got := m.input.Value(); got != "release/2.0" {
		t.Fatalf("composer = %q, want the typed answer", got)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter}) // review
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter}) // submit

	got := received(t, reply)
	if len(got.Answers) != 1 || got.Answers[0].Text != "release/2.0" {
		t.Errorf("answer = %+v, want the typed text", got)
	}
	if m.input.Value() != "" {
		t.Errorf("composer should clear after answering, got %q", m.input.Value())
	}
}

// TestAskPanelMultiSelect verifies a multi-select question toggles options with
// Space and numbers, keeps the menu order, and reports every chosen option.
func TestAskPanelMultiSelect(t *testing.T) {
	m := askTestModel(t)
	reply := make(chan agentcore.AskResponse, 1)
	m = apply(t, m, questionAskedMsg{
		questions: []agentcore.AskQuestion{{
			Question: "Which features?",
			Options:  []string{"auth", "billing", "reports"},
			Multi:    true,
		}},
		reply: reply,
	})

	// Space on the highlighted first option, then the number for the third.
	m = apply(t, m, tea.KeyPressMsg{Code: ' ', Text: " "})
	m = apply(t, m, tea.KeyPressMsg{Code: '3', Text: "3"})
	content := screenTextOf(m)
	for _, want := range []string{"[x] auth", "[ ] billing", "[x] reports"} {
		if !hasText(content, want) {
			t.Fatalf("multi-select rendering missing %q:\n%s", want, content)
		}
	}
	// Toggling the same option twice deselects it.
	m = apply(t, m, tea.KeyPressMsg{Code: '3', Text: "3"})
	if content := screenTextOf(m); strings.Contains(content, "[x] reports") {
		t.Fatalf("re-toggling should deselect the option:\n%s", content)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: '3', Text: "3"})

	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	got := received(t, reply)
	if len(got.Answers) != 1 || strings.Join(got.Answers[0].Selected, ",") != "auth,reports" {
		t.Errorf("answer = %+v, want auth and reports", got)
	}
}

// TestAskPanelSingleSelectReplaces verifies a second pick replaces the first in a
// single-select question, so it can never submit two options.
func TestAskPanelSingleSelectReplaces(t *testing.T) {
	m, reply := askOneQuestion(t, "Deploy now?", "yes", "no")
	m = apply(t, m, tea.KeyPressMsg{Code: '1', Text: "1"})
	m = apply(t, m, tea.KeyPressMsg{Code: '2', Text: "2"})
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := received(t, reply); strings.Join(got.Answers[0].Selected, ",") != "no" {
		t.Errorf("answer = %+v, want only the last picked option", got)
	}
}

// TestAskPanelBatchAnswersEachQuestion verifies a batch asks the questions in order,
// keeps every answer, and submits them together.
func TestAskPanelBatchAnswersEachQuestion(t *testing.T) {
	m := askTestModel(t)
	reply := make(chan agentcore.AskResponse, 1)
	m = apply(t, m, questionAskedMsg{
		questions: []agentcore.AskQuestion{
			{Question: "Which database?", Options: []string{"postgres", "sqlite"}},
			{Question: "Anything else?"},
		},
		reply: reply,
	})

	if content := screenTextOf(m); !strings.Contains(content, "question 1/2") {
		t.Fatalf("header should count the batch:\n%s", content)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: '1', Text: "1"})
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter}) // next question
	if content := screenTextOf(m); !strings.Contains(content, "question 2/2") {
		t.Fatalf("panel should have moved to the second question:\n%s", content)
	}
	m = typeText(t, m, "add an index")
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter}) // review
	if content := screenTextOf(m); !hasText(content, "→ postgres") || !hasText(content, "→ add an index") {
		t.Fatalf("review should list both answers:\n%s", content)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter}) // submit

	got := received(t, reply)
	if len(got.Answers) != 2 {
		t.Fatalf("answers = %+v, want two", got.Answers)
	}
	if strings.Join(got.Answers[0].Selected, ",") != "postgres" || got.Answers[1].Text != "add an index" {
		t.Errorf("answers = %+v, want them aligned with their questions", got.Answers)
	}
}

// TestAskPanelReviewEditGoesBack verifies the review is a checkpoint: "e" returns to
// the highlighted question and the correction replaces the earlier answer.
func TestAskPanelReviewEditGoesBack(t *testing.T) {
	m, reply := askOneQuestion(t, "Which branch?", "main", "release")
	m = apply(t, m, tea.KeyPressMsg{Code: '1', Text: "1"}) // main
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = apply(t, m, tea.KeyPressMsg{Code: 'e'}) // back to the question
	if m.ask == nil || m.ask.stage != askStageAnswering {
		t.Fatalf("e should return to the question, stage = %v", m.ask.stage)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: '2', Text: "2"}) // release
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := received(t, reply); strings.Join(got.Answers[0].Selected, ",") != "release" {
		t.Errorf("answer = %+v, want the corrected option", got.Answers)
	}
}

// TestAskPanelCancelInterruptsRun verifies Esc abandons the batch and interrupts the
// run, which unblocks the question tool with a cancellation error.
func TestAskPanelCancelInterruptsRun(t *testing.T) {
	m, reply := askOneQuestion(t, "Delete the branch?")
	host := &fakeHost{}
	m.h = host

	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.ask != nil {
		t.Error("Esc should dismiss the panel")
	}
	if host.cancelled == 0 {
		t.Error("Esc while a question is pending should interrupt the run")
	}
	notSubmitted(t, reply)
}

// TestAskPanelCtrlCCancels verifies Ctrl+C is the same abort as Esc while the panel
// is up, instead of being swallowed as text input.
func TestAskPanelCtrlCCancels(t *testing.T) {
	m, _ := askOneQuestion(t, "Delete the branch?")
	host := &fakeHost{}
	m.h = host
	m = apply(t, m, tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if m.ask != nil || host.cancelled == 0 {
		t.Errorf("Ctrl+C should cancel the question (ask=%v cancelled=%d)", m.ask != nil, host.cancelled)
	}
}

// TestAskPanelClearedOnRunEnd verifies a run that ends (canceled elsewhere, or
// errored) never leaves a dangling panel over the composer.
func TestAskPanelClearedOnRunEnd(t *testing.T) {
	m, _ := askOneQuestion(t, "Still there?")
	m = apply(t, m, runEndMsg{})
	if m.ask != nil {
		t.Error("run end should clear the pending question")
	}
}

// TestAskPanelReservesRows verifies the panel takes exactly its rows out of the
// transcript so the shell keeps exactly Height rows while it is up.
func TestAskPanelReservesRows(t *testing.T) {
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	base := m.transcript.viewportHeight()

	m.ask = newAskPrompt([]agentcore.AskQuestion{{Question: "Deploy now?", Options: []string{"yes", "no"}}}, make(chan agentcore.AskResponse, 1))
	m.relayout()
	rows := m.ask.rows(m.theme, m.width, m.height)
	if rows != 5 { // header, question, two options, hint
		t.Errorf("panel rows = %d, want 5", rows)
	}
	if got := m.transcript.viewportHeight(); got != base-rows {
		t.Errorf("transcript height with the panel up = %d, want %d (base %d - %d rows)", got, base-rows, base, rows)
	}
	if got := strings.Count(m.View().Content, "\n"); got != 19 {
		t.Errorf("newline count = %d, want 19 (20 rows)", got)
	}
}

// TestAskPanelBudget verifies the panel is capped on a tall terminal and shrinks on
// a short one instead of squeezing the transcript to nothing.
func TestAskPanelBudget(t *testing.T) {
	cases := []struct{ height, want int }{
		{4, 2}, {10, 6}, {20, 10}, {60, 18}, {100, 18},
	}
	for _, tc := range cases {
		if got := askPanelRows(tc.height); got != tc.want {
			t.Errorf("askPanelRows(%d) = %d, want %d", tc.height, got, tc.want)
		}
	}
}

// TestAskPanelScrollsLongQuestion verifies a question longer than the panel is
// scrollable rather than clipped: PgUp/PgDn move the window and stop at the ends.
func TestAskPanelScrollsLongQuestion(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&b, "line %02d\n", i)
	}
	m, _ := askOneQuestion(t, strings.TrimSpace(b.String()))

	if content := screenTextOf(m); !strings.Contains(content, "line 01") {
		t.Fatalf("the first line should be visible:\n%s", content)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyPgDown})
	content := screenTextOf(m)
	if strings.Contains(content, "line 01") {
		t.Fatalf("PgDn should scroll the question text:\n%s", content)
	}
	// Scrolling to the very end clamps instead of running past the text, and the
	// hint tells the operator there is more to see.
	for i := 0; i < 40; i++ {
		m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyPgDown})
	}
	content = screenTextOf(m)
	if !strings.Contains(content, "line 40") {
		t.Fatalf("scrolling to the end should reveal the last line:\n%s", content)
	}
	for i := 0; i < 40; i++ {
		m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyPgUp})
	}
	content = screenTextOf(m)
	if !strings.Contains(content, "line 01") {
		t.Fatalf("scrolling back should reveal the first line:\n%s", content)
	}
}

// TestAskPanelEmptyEnterNeedsReview verifies a stray Enter cannot tell the model the
// user said nothing: it moves on, and the empty answer is visible on the review
// screen, which must be confirmed separately.
func TestAskPanelEmptyEnterNeedsReview(t *testing.T) {
	m, reply := askOneQuestion(t, "Which branch?")
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.ask == nil || m.ask.stage != askStageReviewing {
		t.Fatalf("Enter should reach the review, stage = %v", m.ask.stage)
	}
	if content := screenTextOf(m); !strings.Contains(content, "(no answer)") {
		t.Fatalf("the review should call out the unanswered question:\n%s", content)
	}
	notSubmitted(t, reply)
}

// TestAskPanelDigitRange verifies only digits within the option list are treated as
// picks; anything else types into the composer.
func TestAskPanelDigitRange(t *testing.T) {
	m, _ := askOneQuestion(t, "Deploy now?", "yes", "no")
	m = typeText(t, m, "5")
	if got := m.input.Value(); got != "5" {
		t.Errorf("an out-of-range digit should be typed, composer = %q", got)
	}
}

// TestAskViaChannelRoundTrip verifies the bridge asker: the batch arrives on the run
// channel, the answers flow back, and a canceled run unblocks it instead of waiting
// forever.
func TestAskViaChannelRoundTrip(t *testing.T) {
	ch := make(chan agenthost.AskMsg, askChanCap)
	ask := askViaChannel(ch)

	done := make(chan agentcore.AskResponse, 1)
	var askErr error
	go func() {
		resp, err := ask(context.Background(), agentcore.AskRequest{Questions: []agentcore.AskQuestion{{Question: "Which one?"}}})
		askErr = err
		done <- resp
	}()

	msg := <-ch
	if len(msg.Req.Questions) != 1 || msg.Req.Questions[0].Question != "Which one?" {
		t.Errorf("questions = %+v, want the asked question", msg.Req.Questions)
	}
	msg.Reply <- agentcore.AskResponse{Answers: []agentcore.AskAnswer{{Selected: []string{"that one"}}}}

	select {
	case resp := <-done:
		if askErr != nil || len(resp.Answers) != 1 || strings.Join(resp.Answers[0].Selected, ",") != "that one" {
			t.Fatalf("asker returned (%+v, %v), want the answer", resp, askErr)
		}
	case <-time.After(time.Second):
		t.Fatal("asker did not return after the answer was delivered")
	}

	// A canceled run must not leave the tool waiting for an answer.
	ctx, cancel := context.WithCancel(context.Background())
	canceled := make(chan error, 1)
	go func() {
		_, err := ask(ctx, agentcore.AskRequest{Questions: []agentcore.AskQuestion{{Question: "abandoned"}}})
		canceled <- err
	}()
	<-ch // the batch reaches the UI, but the operator never answers
	cancel()
	select {
	case err := <-canceled:
		if err == nil {
			t.Error("a canceled run should report an error instead of a blank answer")
		}
	case <-time.After(time.Second):
		t.Fatal("asker did not unblock when the run was canceled")
	}
}

// TestAskPanelEnterCommitsHighlight verifies Enter on a menu answers with the
// highlighted option (what a menu implies), while typed text wins over it because
// it is the explicit answer.
func TestAskPanelEnterCommitsHighlight(t *testing.T) {
	m, reply := askOneQuestion(t, "Deploy now?", "yes", "no")
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown}) // highlight "no"
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := received(t, reply); strings.Join(got.Answers[0].Selected, ",") != "no" {
		t.Errorf("answer = %+v, want the highlighted option", got.Answers)
	}

	m, reply = askOneQuestion(t, "Which branch?", "main", "release")
	m = typeText(t, m, "feature/x")
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	got := received(t, reply)
	if got.Answers[0].Text != "feature/x" || len(got.Answers[0].Selected) != 0 {
		t.Errorf("answer = %+v, want the typed text only", got.Answers)
	}
}

// askFakePrompter is a Prompter that records the batch it is asked and answers
// from a test-controlled channel. The reply channel is buffered with capacity 1,
// per the contract (agenthost.AskMsg), so the test's send never blocks even if
// the asker has already gone away.
type askFakePrompter struct {
	asked chan agentcore.AskRequest  // buffered 1: the batch as it arrives
	reply chan agentcore.AskResponse // buffered 1: the operator's answers
}

// The fake stands in for the real prompter, so it must satisfy the same contract.
var _ agenthost.Prompter = (*askFakePrompter)(nil)

func newAskFakePrompter() *askFakePrompter {
	return &askFakePrompter{
		asked: make(chan agentcore.AskRequest, 1),
		reply: make(chan agentcore.AskResponse, 1),
	}
}

// Ask records the request and waits for the test to answer or the run to end.
func (p *askFakePrompter) Ask(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error) {
	p.asked <- req
	select {
	case resp := <-p.reply:
		return resp, nil
	case <-ctx.Done():
		return agentcore.AskResponse{}, ctx.Err()
	}
}

// askScriptProvider scripts one question-tool turn followed by a final text
// turn, recording every request so the test can check what the model saw.
type askScriptProvider struct {
	mu       sync.Mutex
	requests []provider.CompletionRequest
}

func (p *askScriptProvider) Name() string             { return "ask-test" }
func (p *askScriptProvider) Models() []provider.Model { return nil }

func (p *askScriptProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	call := len(p.requests)
	p.requests = append(p.requests, req)
	p.mu.Unlock()

	msg := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn}
	if call == 0 {
		msg.StopReason = agentcore.StopReasonToolUse
		msg.Content = agentcore.ContentList{agentcore.NewToolCallContent("ask-1", "question",
			json.RawMessage(`{"questions":[{"question":"Which database?","options":["postgres","sqlite"]}]}`))}
	} else {
		msg.Content = agentcore.ContentList{agentcore.NewTextContent("using postgres")}
	}
	stream := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = stream.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		stream.Close()
	}()
	return stream, nil
}

func (p *askScriptProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

// toolResultText is the last tool result the model received in request i, which
// is how the question tool's answer reaches the loop.
func (p *askScriptProvider) toolResultText(i int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i >= len(p.requests) {
		return ""
	}
	out := ""
	for _, m := range p.requests[i].Context.Messages {
		if tr, ok := m.(agentcore.ToolResultMessage); ok {
			out = agentcore.ContentToText(tr.Content)
		}
	}
	return out
}

// newAskToolRunConfig builds a run whose only tool is the question tool, driven
// by the scripted provider above.
func newAskToolRunConfig(t *testing.T, p *askScriptProvider) runtime.RunConfig {
	t.Helper()
	reg := agenttool.NewToolRegistry()
	if err := reg.Register(&agenttool.QuestionTool{}); err != nil {
		t.Fatalf("register question tool: %v", err)
	}
	return runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{Model: "ask-test", Stream: provider.StreamFnFromProvider(p)},
		Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg}},
	}
}

// newAskToolContext is the run context for one question-tool turn.
func newAskToolContext() *agentcore.AgentContext {
	return &agentcore.AgentContext{Messages: agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("set up the store")}},
	}}
}

// askAnswer builds the response an operator who picked one option sends back.
func askAnswer(answer string) agentcore.AskResponse {
	return agentcore.AskResponse{Answers: []agentcore.AskAnswer{{Selected: []string{answer}}}}
}

// TestAskViaPrompterTool covers the P2 wiring end to end: the question tool asks
// through the run's Prompter (the same `WithAskUser(ctx, p.Ask)` + pump path
// bridge.startRun uses, no agenthost.Host involved), the operator's answer flows
// back as the tool result, and the run continues to its next turn.
//
// Two rounds share the one run path. The first uses a fake Prompter so the
// assertions can be made on the exact agentcore.AskRequest/AskResponse crossing
// the interface; the second uses the production channelPrompter, whose request
// arrives on the bridge channel as a questionAskedMsg — the message the panel
// answers.
func TestAskViaPrompterTool(t *testing.T) {
	t.Run("fake prompter", func(t *testing.T) {
		p := &askScriptProvider{}
		prompter := newAskFakePrompter()
		ch := newEventChan()
		go pump(agentcore.WithAskUser(context.Background(), prompter.Ask), ch, newAskToolContext(), newAskToolRunConfig(t, p), nil)

		var req agentcore.AskRequest
		select {
		case req = <-prompter.asked:
		case <-time.After(2 * time.Second):
			t.Fatal("the question tool never reached the Prompter")
		}
		if len(req.Questions) != 1 || req.Questions[0].Question != "Which database?" {
			t.Fatalf("Prompter received %+v, want the question the tool asked", req.Questions)
		}
		if len(req.Questions[0].Options) != 2 {
			t.Errorf("Prompter received %d options, want the tool's 2", len(req.Questions[0].Options))
		}

		prompter.reply <- askAnswer("postgres")

		// Drain the bridge exactly as the model does, up to the end of the run.
		deadline := time.After(2 * time.Second)
	draining:
		for {
			select {
			case msg := <-ch:
				if end, ok := msg.(runEndMsg); ok {
					if end.err != nil {
						t.Fatalf("run ended with %v", end.err)
					}
					break draining
				}
			case <-deadline:
				t.Fatal("the run did not finish after the Prompter answered")
			}
		}

		if got := p.callCount(); got != 2 {
			t.Fatalf("provider called %d times, want 2 (question turn, then final)", got)
		}
		if answer := p.toolResultText(1); !strings.Contains(answer, "postgres") {
			t.Fatalf("the Prompter's answer did not reach the tool result the model saw:\n%s", answer)
		}
	})

	t.Run("channel prompter", func(t *testing.T) {
		p := &askScriptProvider{}
		ch := newEventChan()
		// The production construction (Run): the channelPrompter's Ask is the run's
		// asker and each batch travels on the long-lived ask channel the model reads
		// with waitAsk.
		askCh := make(chan agenthost.AskMsg, askChanCap)
		prompter := channelPrompter{ch: askCh}
		go pump(agentcore.WithAskUser(context.Background(), prompter.Ask), ch, newAskToolContext(), newAskToolRunConfig(t, p), nil)

		deadline := time.After(2 * time.Second)
		answered := false
		for !answered {
			select {
			case ask := <-askCh:
				if len(ask.Req.Questions) != 1 || ask.Req.Questions[0].Question != "Which database?" {
					t.Fatalf("panel received %+v, want the question the tool asked", ask.Req.Questions)
				}
				ask.Reply <- askAnswer("postgres")
				answered = true
			case <-deadline:
				t.Fatal("the question tool never reached the panel")
			}
		}

		// The rest of the run, drained the way the model does, up to runEndMsg.
		drainDeadline := time.After(2 * time.Second)
		draining := true
		for draining {
			select {
			case msg := <-ch:
				if end, ok := msg.(runEndMsg); ok {
					if end.err != nil {
						t.Fatalf("run ended with %v", end.err)
					}
					draining = false
				}
			case <-drainDeadline:
				t.Fatal("the run did not finish after the panel answered")
			}
		}

		if got := p.callCount(); got != 2 {
			t.Fatalf("provider called %d times, want 2 (question turn, then final)", got)
		}
		if answer := p.toolResultText(1); !strings.Contains(answer, "postgres") {
			t.Fatalf("the panel's answer did not reach the tool result the model saw:\n%s", answer)
		}
	})
}

// TestAskRearm covers the reader half of the ask bridge (spec-tui-host-split
// §4.5, P3): the channel is long-lived and there is one panel slot. The model
// stops reading askCh while a panel is open, so a second batch waits in the
// channel until the first is answered, and it re-arms waitAsk when the panel
// closes so the next question — the same run's next question, or a child's — is
// still delivered. Without the re-arm the first batch would be answered and the
// tool would then block forever on a reader that no longer exists.
func TestAskRearm(t *testing.T) {
	// NewModel over a host, exactly as Run does: the ask channel is the process's
	// long-lived one, never closed and never replaced.
	askCh := make(chan agenthost.AskMsg, askChanCap)
	m := NewModel(Options{}, &fakeHost{}, nil, askCh)

	// Init arms the reader alongside the rest of the process's commands.
	q1, reply1 := nextQuestion(t, m.Init(), askCh, "Which database?")
	if q1.reply == nil {
		t.Fatal("the batch reached the model without a reply channel")
	}
	if m.ask != nil {
		t.Fatal("no panel should be open before the first batch is folded in")
	}

	// Folding the batch in opens the panel. The reader is deliberately NOT
	// re-armed here: there is only one panel slot, and reading ahead would let a
	// second batch clobber the open panel and orphan its reply channel.
	next, afterOpen := m.Update(q1)
	m = next.(Model)
	if m.ask == nil {
		t.Fatal("the first batch should open the question panel")
	}
	if afterOpen != nil {
		if _, isAsk := tryQuestionAsked(afterOpen); isAsk {
			t.Fatal("the ask reader must not be re-armed while a panel is open")
		}
	}

	// That openness is what keeps a second batch buffered: the model refuses to
	// overwrite an open panel, and the reader is not listening on askCh.
	secondReply := make(chan agentcore.AskResponse, 1)
	askCh <- agenthost.AskMsg{
		Req:   agentcore.AskRequest{Questions: []agentcore.AskQuestion{{Question: "Which branch?"}}},
		Reply: secondReply,
	}
	if len(askCh) != 1 {
		t.Fatalf("askCh buffered %d pending batches, want 1", len(askCh))
	}

	// Answering the first batch (Enter to review, Enter to submit) closes the
	// panel and re-arms the reader.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.ask != nil {
		t.Fatal("submitting the review should close the panel")
	}
	if got := received(t, reply1); len(got.Answers) != 1 {
		t.Fatalf("first batch answer = %+v, want one", got.Answers)
	}

	// The re-armed reader is armed on the same channel and consumes the batch that
	// was waiting there, carrying its own reply channel (not the first's).
	rearm := m.waitAsk()
	if rearm == nil {
		t.Fatal("closing the panel must re-arm the ask reader")
	}
	q2 := runAskReader(t, rearm, secondReply, "Which branch?")
	if len(q2.questions) != 1 || q2.questions[0].Question != "Which branch?" {
		t.Fatalf("second batch = %+v, want the second question", q2.questions)
	}
	if q2.reply == nil {
		t.Fatal("the second batch arrived without a reply channel")
	}
	if q2.reply == q1.reply {
		t.Fatal("the second batch reused the first batch's reply channel")
	}
	if q2.reply != secondReply {
		t.Fatal("the second batch lost its own reply channel")
	}
}

// TestSecondAskBatchWaitsForOpenPanel verifies the single-panel contract from
// the Update side: a second questionAskedMsg that arrives while a panel is open
// does not overwrite it, and the first batch's reply channel stays reachable.
func TestSecondAskBatchWaitsForOpenPanel(t *testing.T) {
	m := askTestModel(t)
	first := make(chan agentcore.AskResponse, 1)
	second := make(chan agentcore.AskResponse, 1)
	m = apply(t, m, questionAskedMsg{
		questions: []agentcore.AskQuestion{{Question: "First?"}},
		reply:     first,
	})
	m = apply(t, m, questionAskedMsg{
		questions: []agentcore.AskQuestion{{Question: "Second?"}},
		reply:     second,
	})
	if m.ask == nil || m.ask.questions[0].Question != "First?" {
		t.Fatalf("open panel was clobbered: %+v", m.ask)
	}
	if m.ask.reply != first {
		t.Error("the open panel should keep the first reply channel")
	}

	// Answering the first batch still reaches the first tool; the second batch
	// remains queued for a re-armed reader until the panel opens again.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := received(t, first); len(got.Answers) != 1 {
		t.Fatalf("first answer = %+v, want one", got.Answers)
	}
	notSubmitted(t, second)
}

// tryQuestionAsked reports whether cmd (or a branch of its batch) immediately
// produces a questionAskedMsg, without blocking on a real channel read.
func tryQuestionAsked(cmd tea.Cmd) (questionAskedMsg, bool) {
	if cmd == nil {
		return questionAskedMsg{}, false
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	select {
	case msg := <-done:
		return unpackQuestionAsked(msg)
	case <-time.After(20 * time.Millisecond):
		return questionAskedMsg{}, false
	}
}

// unpackQuestionAsked looks for a questionAskedMsg inside a batch result.
func unpackQuestionAsked(msg tea.Msg) (questionAskedMsg, bool) {
	switch v := msg.(type) {
	case questionAskedMsg:
		return v, true
	case tea.BatchMsg:
		for _, c := range v {
			if c == nil {
				continue
			}
			if q, ok := tryQuestionAsked(c); ok {
				return q, true
			}
		}
	}
	return questionAskedMsg{}, false
}

// nextQuestion delivers one ask batch the way channelPrompter does and returns
// the questionAskedMsg the armed reader produces for it, plus the receive end of
// the reply channel it created so a test can assert what the panel sent back. A
// batch command is expanded and every branch is run, because what the model arms
// alongside the reader (the composer's focus, the git probe) is part of the same
// tea.Batch.
func nextQuestion(t *testing.T, cmd tea.Cmd, askCh chan agenthost.AskMsg, question string) (questionAskedMsg, chan agentcore.AskResponse) {
	t.Helper()
	// Deliver first: the channel is buffered precisely so the tool can ask without
	// waiting for the UI to be ready, and the reader is a blocking receive.
	reply := make(chan agentcore.AskResponse, 1)
	askCh <- agenthost.AskMsg{
		Req:   agentcore.AskRequest{Questions: []agentcore.AskQuestion{{Question: question}}},
		Reply: reply,
	}
	return runAskReader(t, cmd, reply, question), reply
}

// runAskReader runs an armed reader command and returns the questionAskedMsg it
// delivers, requiring want as the reply channel when it is non-nil. A batch
// command is expanded and every branch is run, because what the model arms
// alongside the reader (the composer's focus, the git probe) is part of the same
// tea.Batch.
func runAskReader(t *testing.T, cmd tea.Cmd, want chan<- agentcore.AskResponse, what string) questionAskedMsg {
	t.Helper()
	if cmd == nil {
		t.Fatal("the model armed no commands at all")
	}
	got := make(chan tea.Msg, 8)
	// A batch expands into its branches without running them; a single command
	// (tea.Batch compacts a one-branch batch into the branch itself) has already
	// run by now, so its message is the only result there is.
	msg := cmd()
	batch, isBatch := msg.(tea.BatchMsg)
	if isBatch {
		for _, c := range batch {
			if c == nil {
				continue
			}
			go func(c tea.Cmd) { got <- c() }(c)
		}
	} else {
		got <- msg
	}
	// A batch runs its branches concurrently; whichever one is the ask reader
	// answers with the batch, and nothing else the model arms produces one.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case msg := <-got:
			if q, ok := msg.(questionAskedMsg); ok {
				if want != nil && q.reply != want {
					t.Fatal("the batch carried a reply channel the asker did not create")
				}
				return q
			}
		case <-deadline:
			t.Fatalf("no armed command delivered the %q batch", what)
			return questionAskedMsg{}
		}
	}
}
