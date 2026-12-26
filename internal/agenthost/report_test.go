package agenthost

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// Tests for the reports and the read-only projections (report.go): telemetry
// folding, the report window's exclusivity, and the four report renderings.
//
// The G20 golden comparison belongs to P4; here the assertions are structural —
// the reports render, they read the values the host took under the lock, and two
// reports cannot overlap.

// TestG04_TelemetryFold covers the accumulator half of G04: telemetry folds into
// one holder for the session, /status shows the accumulated numbers, and /new and
// /resume build a fresh holder rather than resetting the old one — while the
// outgoing session's readout is reset from the Snapshot.Usage side as well.
func TestG04_TelemetryFold(t *testing.T) {
	h := newTestHost(t)
	h.foldTelemetry(agentcore.TelemetryEvent{
		Turns:           1,
		ToolDurationsMs: map[string]agentcore.ToolTiming{"bash": {Count: 1, TotalMs: 10}},
	})
	h.foldTelemetry(agentcore.TelemetryEvent{
		Turns:           2,
		ToolDurationsMs: map[string]agentcore.ToolTiming{"bash": {Count: 2, TotalMs: 30}},
	})
	holder := h.binding.telemetry
	if holder == nil {
		t.Fatal("the binding has no telemetry holder")
	}
	if got := holder.CumulativeTurns(); got != 3 {
		t.Fatalf("cumulative turns = %d, want 3", got)
	}
	if got := holder.CumulativeToolDurations()["bash"].Count; got != 3 {
		t.Fatalf("cumulative bash calls = %d, want 3", got)
	}
	report, err := h.StatusReport()
	if err != nil {
		t.Fatalf("StatusReport: %v", err)
	}
	if !strings.Contains(report, "since session start:") || strings.Contains(report, "no telemetry yet") {
		t.Fatal("/status does not show the folded telemetry")
	}
	if !strings.Contains(report, "bash") {
		t.Fatalf("/status telemetry section names no tool:\n%s", report)
	}

	// /new on the live host builds a fresh holder: the counters start empty
	// rather than inheriting the session being left.
	oldHolder := h.binding.telemetry
	if _, err := h.NewSession(context.Background()); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if h.binding.telemetry == oldHolder {
		t.Fatal("/new reused the outgoing session's telemetry holder")
	}
	if got := h.binding.telemetry.CumulativeTurns(); got != 0 {
		t.Fatalf("a session created by /new starts with %d turns, want 0", got)
	}
	if got := h.Snapshot().Usage; got != (UsageInfo{}) {
		t.Fatalf("Snapshot.Usage after /new = %+v, want the zero value", got)
	}

	// /resume does the same: a fresh holder, and the readout derives from the
	// resumed conversation.
	store := newFakeStore()
	seeded := agentcore.MessageList{userMsg("older turn")}
	if _, err := store.AppendBranch(storeHeader("g04-resume"), "", seeded); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	h.store = store
	beforeResume := h.binding.telemetry
	if _, err := h.Resume(context.Background(), "g04-resume"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if h.binding.telemetry == beforeResume {
		t.Fatal("/resume reused the outgoing session's telemetry holder")
	}
	if got := h.binding.telemetry.CumulativeTurns(); got != 0 {
		t.Fatalf("a session created by /resume starts with %d turns, want 0", got)
	}
	if got, want := h.Snapshot().Usage, usageForMessages(seeded); got != want {
		t.Fatalf("Snapshot.Usage after /resume = %+v, want %+v", got, want)
	}
}

// TestP3_ReportsRender proves each report renders text from the host state and
// that PerfReport's reset form is the one that clears the counters.
func TestP3_ReportsRender(t *testing.T) {
	h := newTestHost(t)
	if _, err := h.StatusReport(); err != nil {
		t.Fatalf("StatusReport: %v", err)
	}
	sess, err := h.SessionReport()
	if err != nil {
		t.Fatalf("SessionReport: %v", err)
	}
	if !strings.Contains(sess, "session:") || !strings.Contains(sess, "messages:") {
		t.Fatalf("SessionReport = %q, want the session summary", sess)
	}
	if _, err := h.MemoryReport(); err != nil {
		t.Fatalf("MemoryReport: %v", err)
	}
	perf, err := h.PerfReport(false)
	if err != nil {
		t.Fatalf("PerfReport: %v", err)
	}
	if !strings.Contains(perf, "performance:") {
		t.Fatalf("PerfReport = %q, want the performance report", perf)
	}
	if strings.Contains(perf, "counters cleared") {
		t.Fatal("PerfReport(false) must not report cleared counters")
	}
	resetPerf, err := h.PerfReport(true)
	if err != nil {
		t.Fatalf("PerfReport(true): %v", err)
	}
	if !strings.Contains(resetPerf, "counters cleared") {
		t.Fatal("PerfReport(true) must report cleared counters")
	}
}

// TestP3_ReportExclusive proves the report window: while one report is in
// flight a second one is refused with ErrBusy, and the window closes afterwards.
// The ReportBarrier is the test-only stop the spec puts inside the window.
func TestP3_ReportExclusive(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	spec := Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		ReportBarrier: func(phase string) {
			if phase != "start" {
				return
			}
			// Only the first report stops at the barrier; the one that follows
			// the window must run straight through.
			once.Do(func() {
				close(entered)
				<-release
			})
		},
	}
	h, err := New(spec, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hh := h.(*agentHost)

	done := make(chan error, 1)
	go func() {
		_, err := hh.StatusReport()
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the report never reached its barrier")
	}
	if _, err := hh.SessionReport(); !isErr(err, ErrBusy) {
		close(release)
		<-done
		t.Fatalf("SessionReport while a report is in flight = %v, want ErrBusy", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("the first report failed: %v", err)
	}
	// The window is closed: the next report is admitted again.
	if _, err := hh.SessionReport(); err != nil {
		t.Fatalf("SessionReport after the report window closed: %v", err)
	}
}

// TestP3_Projections pins ListSkills/Skills/SkillDetail and SubAgentsSnapshot on
// an empty session: no skills, no background jobs, and a stable digest.
func TestP3_Projections(t *testing.T) {
	h := newTestHost(t)
	if got := h.ListSkills(); len(got) != 0 {
		t.Fatalf("ListSkills = %v, want empty", got)
	}
	if got := h.Skills(); len(got) != 0 {
		t.Fatalf("Skills = %v, want empty", got)
	}
	if _, ok := h.SkillDetail("nope"); ok {
		t.Fatal("SkillDetail found a skill in an empty set")
	}
	items, v1 := h.SubAgentsSnapshot()
	if len(items) != 0 {
		t.Fatalf("SubAgentsSnapshot = %v, want empty", items)
	}
	_, v2 := h.SubAgentsSnapshot()
	if v1 != v2 {
		t.Fatalf("digest changed for an unchanged empty projection: %d != %d", v1, v2)
	}
}

// TestRenderSessionDerivesWireCapabilityFromHeader verifies the /session
// estimate stays wire-aware even when no turn config is resolved: the header
// still names the provider, so an OpenAI session must not count historical
// thinking while an Anthropic one does.
func TestRenderSessionDerivesWireCapabilityFromHeader(t *testing.T) {
	msgs := agentcore.MessageList{
		userMsg("hello"),
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content: agentcore.ContentList{
				agentcore.NewThinkingContent(strings.Repeat("t", 400)), // 100 tokens
				agentcore.NewTextContent("abcdefgh"),                   // 2 tokens
			},
		},
	}
	for _, tc := range []struct {
		provider string
		want     int
	}{
		{"openai", 4},
		{"anthropic", 104},
	} {
		header := storeHeader("s1")
		header.Provider = tc.provider
		var out bytes.Buffer
		renderSession(&out, header, nil, msgs)
		want := "tokens (est): " + fmt.Sprint(tc.want)
		if !strings.Contains(out.String(), want) {
			t.Errorf("provider %s: session report = %q, want %q", tc.provider, out.String(), want)
		}
	}
}
