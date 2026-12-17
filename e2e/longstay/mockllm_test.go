package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/runtime"
)

func TestResolveDynamicArgumentsUsesCurrentTurn(t *testing.T) {
	m := &mockLLM{}
	body := []byte(`{"messages":[
		{"role":"user","content":"old turn [[longstay:old-token]]"},
		{"role":"tool","content":"scheduled sched-1 (session-local)\nbash_id: bash_1"},
		{"role":"user","content":"current turn [[longstay:current-token]]"},
		{"role":"tool","content":"scheduled sched-7 (session-local)"},
		{"role":"tool","content":[{"type":"text","text":"bash_id: bash_9"}]},
		{"role":"user","content":"<system-reminder>background</system-reminder>"}
	]}`)
	plan := replyPlan{Text: "current", Calls: []plannedCall{
		{Name: "schedule_delete", Arguments: `{"id":"{{LAST_SCHEDULE_ID}}"}`},
		{Name: "kill_bash", Arguments: `{"bash_id":"{{LAST_BASH_ID}}"}`},
	}}
	resolved, err := m.resolveDynamicArguments(plan, body)
	if err != nil {
		t.Fatalf("resolveDynamicArguments: %v", err)
	}
	if got, want := resolved.Calls[0].Arguments, `{"id":"sched-7"}`; got != want {
		t.Errorf("schedule arguments = %s, want %s", got, want)
	}
	if got, want := resolved.Calls[1].Arguments, `{"bash_id":"bash_9"}`; got != want {
		t.Errorf("bash arguments = %s, want %s", got, want)
	}
}

func TestResolveDynamicArgumentsRejectsStaleID(t *testing.T) {
	m := &mockLLM{}
	body := []byte(`{"messages":[
		{"role":"user","content":"old turn [[longstay:old-token]]"},
		{"role":"tool","content":"scheduled sched-1 (session-local)"},
		{"role":"user","content":"current turn [[longstay:current-token]]"},
		{"role":"tool","content":"unrelated result"}
	]}`)
	plan := replyPlan{Text: "current", Stage: 2, Calls: []plannedCall{
		{Name: "schedule_delete", Arguments: `{"id":"{{LAST_SCHEDULE_ID}}"}`},
	}}
	_, err := m.resolveDynamicArguments(plan, body)
	if err == nil || !strings.Contains(err.Error(), "current-turn schedule_create") {
		t.Fatalf("resolveDynamicArguments error = %v", err)
	}
}

func TestRecordDynamicIDUsesLatestResult(t *testing.T) {
	ids := make(map[string]string)
	recordDynamicID(ids, "schedule_create", "scheduled sched-2\nscheduled sched-11")
	recordDynamicID(ids, "bash", "bash_id: bash_3\nbash_id: bash_8")
	arguments, err := resolvePlannedArguments(`{"id":"{{LAST_SCHEDULE_ID}}","bash_id":"{{LAST_BASH_ID}}"}`, ids)
	if err != nil {
		t.Fatalf("resolvePlannedArguments: %v", err)
	}
	if want := `{"id":"sched-11","bash_id":"bash_8"}`; arguments != want {
		t.Fatalf("arguments = %s, want %s", arguments, want)
	}
}

func TestPlanTokenAndStageSkipsSystemReminders(t *testing.T) {
	var req chatRequest
	body := []byte(`{"messages":[
		{"role":"system","content":"pigo"},
		{"role":"user","content":"prompt [[longstay:client-1/turn-2/attempt-3]]"},
		{"role":"assistant","content":"working stage 0"},
		{"role":"tool","content":"result"},
		{"role":"user","content":"<system-reminder>background state</system-reminder>"},
		{"role":"assistant","content":"working stage 1"},
		{"role":"tool","content":"result"},
		{"role":"user","content":[{"type":"text","text":"<system-reminder>new state</system-reminder>"}]}
	]}`)
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	token, stage := planTokenAndStage(req)
	if token != "client-1/turn-2/attempt-3" || stage != 2 {
		t.Fatalf("planTokenAndStage = %q, %d", token, stage)
	}
	if isSummarizationRequest(req) {
		t.Fatal("ordinary pigo request detected as summarization")
	}
}

func TestSummarizationRequestDetectedDespiteTranscriptMarker(t *testing.T) {
	var req chatRequest
	body := []byte(`{"messages":[
		{"role":"system","content":"You are a context summarization assistant. Summarize only."},
		{"role":"user","content":"<conversation>[User]: prompt [[longstay:client-1/turn-2/attempt-3]]</conversation>"}
	]}`)
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if !isSummarizationRequest(req) {
		t.Fatal("summarization request was not detected")
	}
	token, _ := planTokenAndStage(req)
	if token == "" {
		t.Fatal("summary metadata token should remain available for diagnostics")
	}
}

func TestLateReportStagePromptDetection(t *testing.T) {
	var req chatRequest
	body := []byte(`{"messages":[
		{"role":"system","content":"pigo"},
		{"role":"user","content":"old fail [[longstay:old-token]]"},
		{"role":"assistant","content":"final old-token done (2 stages)"},
		{"role":"user","content":"current prompt [[longstay:current-token]]"},
		{"role":"assistant","content":"working on current-token (stage 0)"},
		{"role":"tool","content":"result"},
		{"role":"assistant","content":"final current-token done (2 stages)"},
		{"role":"user","content":"A background sub-agent you started has finished.\njob: job-1 (agent: task, ran 1s)\ntask: longstay all-a\nstatus: done\nreport:\nTASK-REPORT-MARKER: NOTES-MARKER-LINE"}
	]}`)
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if !currentTurnHasSubAgentReport(req) {
		t.Fatal("late background report after the current prompt was not detected")
	}
	token, stage := planTokenAndStage(req)
	if token != "current-token" || stage != 2 {
		t.Fatalf("planTokenAndStage = %q, %d, want current-token, 2", token, stage)
	}

	// A report that belongs to an earlier turn (before the latest marker prompt)
	// must not be attributed to the current turn.
	var earlier chatRequest
	earlyBody := []byte(`{"messages":[
		{"role":"user","content":"A background sub-agent you started has finished.\njob: job-1 (agent: task, ran 1s)\ntask: longstay auto\nstatus: done\nreport:\nTASK-REPORT-MARKER"},
		{"role":"user","content":"current prompt [[longstay:current-token]]"},
		{"role":"assistant","content":"final current-token done (2 stages)"}
	]}`)
	if err := json.Unmarshal(earlyBody, &earlier); err != nil {
		t.Fatalf("decode earlier request: %v", err)
	}
	if currentTurnHasSubAgentReport(earlier) {
		t.Fatal("a report before the latest prompt was attributed to the current turn")
	}
}

func TestLateReportStageRecordedAndBounded(t *testing.T) {
	m := &mockLLM{}
	if got := m.lateReportStage("tok"); got != 0 {
		t.Fatalf("lateReportStage before any record = %d, want 0", got)
	}
	m.recordLateReportStage("tok", 4)
	m.recordLateReportStage("tok", 3) // a lower stage must not overwrite the max
	if got := m.lateReportStage("tok"); got != 4 {
		t.Fatalf("lateReportStage = %d, want 4", got)
	}
	m.recordLateReportStage("tok", 5)
	if got := m.lateReportStage("tok"); got != 5 {
		t.Fatalf("lateReportStage = %d, want 5", got)
	}
	m.recordLateReportStage("", 9)
	for i := 0; i < maxLateReports+10; i++ {
		m.recordLateReportStage("other-"+string(rune('a'+i%26))+strconv.Itoa(i), 3)
	}
	if len(m.lateReportByTok) > maxLateReports {
		t.Fatalf("late report map grew to %d, want <= %d", len(m.lateReportByTok), maxLateReports)
	}
}

// TestLateReportDetectionUsesProductionHeader pins that the mock's late-report
// detector keys on runtime.SubAgentReportHeader instead of a private copy of the
// sentence. The report message is built from the constant here, so the detector
// keeps working across a rewording upstream instead of silently never firing
// (which would show up only as a misleading reply_mismatch plus an unverified
// turn). TestLateReportStagePromptDetection keeps a literal copy of the wire
// text, so a rewording is still noticed.
func TestLateReportDetectionUsesProductionHeader(t *testing.T) {
	report := `{"role":"user","content":` + strconv.Quote(runtime.SubAgentReportHeader+
		"\njob: job-1 (agent: task, ran 1s)\ntask: longstay auto\nstatus: done\nreport:\n"+taskReportMarker) + `}`
	body := []byte(`{"messages":[
		{"role":"user","content":"current prompt [[longstay:current-token]]"},
		{"role":"assistant","content":"working on current-token (stage 0)"},
		` + report + `
	]}`)
	var req chatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if !currentTurnHasSubAgentReport(req) {
		t.Fatalf("a report carrying runtime.SubAgentReportHeader (%q) was not detected", runtime.SubAgentReportHeader)
	}
	if !autoTaskFollowUpSeen(req) {
		t.Fatal("autoTaskFollowUpSeen did not recognise the same report")
	}
}
