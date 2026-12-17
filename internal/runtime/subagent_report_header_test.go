package runtime

// This file pins the background sub-agent report header as a shared contract
// (soak follow-up). The sentence is the only thing in the wire messages that
// marks a user turn as a background job report — UserMessage.Origin is not
// serialized — so the longstay harness has to recognise a report from the text
// alone. It compares against SubAgentReportHeader; this test ties that constant
// to what the producer actually writes, so a rewording here cannot silently
// disable the harness's late-report detection.

import (
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

func TestSubAgentReportHeaderIsWhatTheMessageStartsWith(t *testing.T) {
	done := make(chan struct{})
	close(done)
	job := &subAgentJob{
		id:          "job-1",
		agent:       "task",
		description: "longstay auto",
		startedAt:   time.Now(),
		status:      JobDone,
		result:      "report body",
		done:        done,
	}

	raw := job.describeMessageLocked()
	msg, ok := raw.(agentcore.UserMessage)
	if !ok {
		t.Fatalf("describeMessageLocked returned %T, want agentcore.UserMessage", raw)
	}
	text := agentcore.ContentToText(msg.Content)
	if !strings.HasPrefix(text, SubAgentReportHeader+"\n") {
		t.Fatalf("report message starts with %q, want the shared header %q", firstLine(text), SubAgentReportHeader)
	}
	if msg.Origin != agentcore.UserMessageOriginSubAgentReport {
		t.Errorf("Origin = %v, want UserMessageOriginSubAgentReport", msg.Origin)
	}
	// The harness matches the whole sentence, so the exported value has to be
	// that sentence and not a prefix of it.
	if !strings.HasSuffix(SubAgentReportHeader, ".") {
		t.Errorf("SubAgentReportHeader = %q, want the full sentence", SubAgentReportHeader)
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
