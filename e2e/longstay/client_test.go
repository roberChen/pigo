package main

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/hostapi/legacy"
)

func TestHandleOutcomeAcceptsCompactedTail(t *testing.T) {
	r := &runner{cfg: Config{Scenario: ScenarioNormal}, mock: &mockLLM{failedTokens: make(map[string]bool)}}
	s := &clientState{runner: r, attempt: 1, running: true}
	s.trace = &turnTrace{token: "compacted-token", summary: true}
	s.handleOutcome(turnOutcome{
		attempt: 1,
		token:   "compacted-token",
		result:  hostapi.PromptResult{Text: "working on compacted-token (stage 2)"},
	})
	if got := r.metrics.turnsCompacted.Load(); got != 1 {
		t.Fatalf("turnsCompacted = %d, want 1", got)
	}
	if got := r.metrics.protocolErrors.Load(); got != 0 {
		t.Fatalf("protocolErrors = %d, want 0", got)
	}
	if s.running {
		t.Fatal("compacted outcome left the client running")
	}
}

func TestFinishTraceAcceptsOneLateReportStage(t *testing.T) {
	old := currentProfile
	t.Cleanup(func() { currentProfile = old })
	if err := configureProfile(Config{Tools: "read", AvgToolCalls: 1, CallsPerStage: 1, ThinkingBlocks: 1}); err != nil {
		t.Fatalf("configureProfile: %v", err)
	}
	token := "late-report-token"
	mock := &mockLLM{failedTokens: make(map[string]bool)}
	// planRounds = 1 (one tool stage) here, so the plan expects 1 + 1 = 2
	// assistant messages; a late report adds exactly one more.
	planStages := 1 + planRounds(token)
	r := &runner{cfg: Config{Scenario: ScenarioNormal}, mock: mock}
	s := &clientState{runner: r, attempt: 1, connected: true}
	s.trace = &turnTrace{token: token, stage: planStages + 1, pending: map[string]plannedCall{}, results: map[string]hostapi.SessionEvent{}, active: true}

	// Without the late-report record, one extra stage is an unexplained
	// incomplete turn (the pre-fix behaviour).
	s.finishTrace(s.trace)
	if got := r.metrics.turnsUnverified.Load(); got != 1 {
		t.Fatalf("turnsUnverified without a recorded late report = %d, want 1", got)
	}

	// With the mock's record of the report folded into the turn, the extra stage
	// is accepted and counted.
	mock.recordLateReportStage(token, planRounds(token)+1)
	s.trace = &turnTrace{token: token, stage: planStages + 1, pending: map[string]plannedCall{}, results: map[string]hostapi.SessionEvent{}, active: true}
	s.finishTrace(s.trace)
	if got := r.metrics.turnsLateReport.Load(); got != 1 {
		t.Fatalf("turnsLateReport = %d, want 1", got)
	}
	if got := r.metrics.turnsUnverified.Load(); got != 1 {
		t.Fatalf("turnsUnverified after the late report = %d, want 1 (unchanged)", got)
	}
	if got := r.metrics.turnsVerified.Load(); got != 1 {
		t.Fatalf("turnsVerified = %d, want 1", got)
	}
}

func TestHandleOutcomeAcceptsLateReportFinalText(t *testing.T) {
	old := currentProfile
	t.Cleanup(func() { currentProfile = old })
	if err := configureProfile(Config{Tools: "read", AvgToolCalls: 1, CallsPerStage: 1, ThinkingBlocks: 1}); err != nil {
		t.Fatalf("configureProfile: %v", err)
	}
	token := "late-report-final"
	mock := &mockLLM{failedTokens: make(map[string]bool)}
	lateStage := planRounds(token) + 1
	mock.recordLateReportStage(token, lateStage)
	r := &runner{cfg: Config{Scenario: ScenarioNormal}, mock: mock}
	s := &clientState{runner: r, attempt: 1, running: true}
	s.handleOutcome(turnOutcome{
		attempt: 1,
		token:   token,
		result:  hostapi.PromptResult{Text: finalText(token, lateStage)},
	})
	if got := r.metrics.protocolErrors.Load(); got != 0 {
		t.Fatalf("protocolErrors = %d, want 0 for a late-report final answer", got)
	}
	if got := r.metrics.completed.Load(); got != 1 {
		t.Fatalf("completed = %d, want 1", got)
	}
}

// assistantFromPlan builds the persisted assistant message one planned stage
// would produce: its text, its thinking and its tool calls, in that order.
func assistantFromPlan(p replyPlan) agentcore.AssistantMessage {
	msg := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn}
	if p.Thinking != "" {
		msg.Content = append(msg.Content, agentcore.NewThinkingContent(p.Thinking))
	}
	if p.Text != "" {
		msg.Content = append(msg.Content, agentcore.NewTextContent(p.Text))
	}
	for i, call := range p.Calls {
		msg.Content = append(msg.Content, agentcore.NewToolCallContent(
			"call-"+strconv.Itoa(i), call.Name, json.RawMessage(call.Arguments)))
	}
	return msg
}

// TestVerifyTranscriptAcceptsLateBackgroundReport pins the end-of-run transcript
// check for a late background report: a report from an earlier turn's job is
// counted and does not clear the current token, and the extra stage it triggers
// is validated against the deterministic plan like any other stage.
func TestVerifyTranscriptAcceptsLateBackgroundReport(t *testing.T) {
	old := currentProfile
	t.Cleanup(func() { currentProfile = old })
	if err := configureProfile(Config{Tools: "read", AvgToolCalls: 1, CallsPerStage: 1, ThinkingBlocks: 1}); err != nil {
		t.Fatalf("configureProfile: %v", err)
	}
	token := "late-verify-token"
	rounds := planRounds(token)

	var msgs agentcore.MessageList
	msgs = append(msgs, agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent("soak prompt " + markerPrefix + token + markerSuffix)},
	})
	for stage := 0; stage < rounds; stage++ {
		msgs = append(msgs, assistantFromPlan(planFor(token, stage, true)))
	}
	msgs = append(msgs, assistantFromPlan(planFor(token, rounds, true)))
	msgs = append(msgs, agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content: agentcore.ContentList{agentcore.NewTextContent(
			"A background sub-agent you started has finished.\njob: job-1 (agent: task, ran 1s)\ntask: longstay auto\nstatus: done\nreport:\nTASK-REPORT-MARKER")},
		Origin: agentcore.UserMessageOriginSubAgentReport,
	})
	msgs = append(msgs, assistantFromPlan(planFor(token, rounds+1, true)))

	r := &runner{cfg: Config{Scenario: ScenarioNormal}, mock: &mockLLM{}}
	s := &clientState{runner: r}
	s.verifyTranscript(msgs)

	if got := r.metrics.protocolErrors.Load(); got != 0 {
		t.Fatalf("protocolErrors = %d, want 0 for a late-report transcript", got)
	}
	if got := r.metrics.taskLateReports.Load(); got != 1 {
		t.Fatalf("taskLateReports = %d, want 1", got)
	}
	if got := r.metrics.transcriptsVerified.Load(); got != 1 {
		t.Fatalf("transcriptsVerified = %d, want 1", got)
	}
}

// TestFinishTraceAcceptsMultipleLateReportStages pins the generalised
// allowance: one extra stage per late report, not exactly one. The number of
// extra stages the turn may run follows from the stage index the mock recorded,
// so two late reports answered in two extra stages verify instead of being
// reported as an unexplained incomplete turn.
func TestFinishTraceAcceptsMultipleLateReportStages(t *testing.T) {
	old := currentProfile
	t.Cleanup(func() { currentProfile = old })
	if err := configureProfile(Config{Tools: "read", AvgToolCalls: 1, CallsPerStage: 1, ThinkingBlocks: 1}); err != nil {
		t.Fatalf("configureProfile: %v", err)
	}
	token := "two-late-reports"
	mock := &mockLLM{failedTokens: make(map[string]bool)}
	rounds := planRounds(token)
	planStages := 1 + rounds
	// Two reports arrived mid-turn: the second was seen on the request of the
	// second extra stage, so the allowance is (rounds+2)-rounds = 2.
	mock.recordLateReportStage(token, rounds+1)
	mock.recordLateReportStage(token, rounds+2)
	r := &runner{cfg: Config{Scenario: ScenarioNormal}, mock: mock}
	s := &clientState{runner: r, attempt: 1, connected: true}

	// Ending after either extra stage is a verified turn.
	for _, extra := range []int{1, 2} {
		s.trace = &turnTrace{token: token, stage: planStages + extra, pending: map[string]plannedCall{}, results: map[string]hostapi.SessionEvent{}, active: true}
		s.finishTrace(s.trace)
	}
	if got := r.metrics.turnsVerified.Load(); got != 2 {
		t.Fatalf("turnsVerified = %d, want 2 (one per accepted extra stage)", got)
	}
	if got := r.metrics.turnsLateReport.Load(); got != 2 {
		t.Fatalf("turnsLateReport = %d, want 2", got)
	}
	if got := r.metrics.lateReportStages.Load(); got != 3 {
		t.Fatalf("lateReportStages = %d, want 3 (1 + 2 extra stages)", got)
	}
	if got := r.metrics.turnsUnverified.Load(); got != 0 {
		t.Fatalf("turnsUnverified = %d, want 0", got)
	}

	// Past the allowance the turn is still unexplained.
	s.trace = &turnTrace{token: token, stage: planStages + 3, pending: map[string]plannedCall{}, results: map[string]hostapi.SessionEvent{}, active: true}
	s.finishTrace(s.trace)
	if got := r.metrics.turnsUnverified.Load(); got != 1 {
		t.Fatalf("turnsUnverified past the allowance = %d, want 1", got)
	}
}

// TestHandleOutcomeAcceptsEveryLateReportFinalText covers the reply check for a
// turn that ended after more than one extra stage: every stage between the plan
// and planRounds+allowance is a legitimate final answer, and one past it is
// still a mismatch.
func TestHandleOutcomeAcceptsEveryLateReportFinalText(t *testing.T) {
	old := currentProfile
	t.Cleanup(func() { currentProfile = old })
	if err := configureProfile(Config{Tools: "read", AvgToolCalls: 1, CallsPerStage: 1, ThinkingBlocks: 1}); err != nil {
		t.Fatalf("configureProfile: %v", err)
	}
	token := "late-report-final-multi"
	mock := &mockLLM{failedTokens: make(map[string]bool)}
	rounds := planRounds(token)
	mock.recordLateReportStage(token, rounds+2)
	if got := (&runner{cfg: Config{Scenario: ScenarioNormal}, mock: mock}).lateReportAllowance(token); got != 2 {
		t.Fatalf("lateReportAllowance = %d, want 2", got)
	}

	for _, extra := range []int{0, 1, 2} {
		r := &runner{cfg: Config{Scenario: ScenarioNormal}, mock: mock}
		s := &clientState{runner: r, attempt: 1, running: true}
		s.handleOutcome(turnOutcome{
			attempt: 1,
			token:   token,
			result:  hostapi.PromptResult{Text: finalText(token, rounds+extra)},
		})
		if got := r.metrics.protocolErrors.Load(); got != 0 {
			t.Fatalf("extra stage %d: protocolErrors = %d, want 0", extra, got)
		}
	}

	r := &runner{cfg: Config{Scenario: ScenarioNormal}, mock: mock}
	s := &clientState{runner: r, attempt: 1, running: true}
	s.handleOutcome(turnOutcome{
		attempt: 1,
		token:   token,
		result:  hostapi.PromptResult{Text: finalText(token, rounds+3)},
	})
	if got := r.metrics.protocolErrors.Load(); got != 1 {
		t.Fatalf("protocolErrors past the allowance = %d, want 1", got)
	}
}
