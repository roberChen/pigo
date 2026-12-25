package tui

// This file implements the OSC 7501 / OSC 7577 leg of the in-process TUI soak
// (spec-acp-osc §6.2–§6.4, §8.2). The local soak injects the same options a
// command-line launch passes (ResumeExecutable + whitelisted ResumeArgs), so
// every cycle exercises the View's ProgramStatus/ProgramResume on real model
// states: idle, working, blocked permission/question/compaction, done on quit,
// nil resume before persistence, non-nil after a clean turn, cleared on /new,
// and refreshed for the new session id. The remote soak (pigo attach --tui)
// deliberately injects no executable and asserts ProgramResume stays nil while
// still reporting valid OSC 7501 status on the same states.
//
// The assertions compare the View fields, the pure Model mapping and the
// x/ansi encoding (using a fake resume token passed directly to x/ansi; the
// real OSC7577_TOKEN is never read) — the renderer-level sequence tests remain
// the single-shot proof of the Bubble Tea wire integration.

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/roberChen/pigo/internal/agenthost"
)

// soakResumeToken is the fake signing token used to prove the report pigo
// builds is encodable. It is handed straight to x/ansi, never via the process
// environment.
const soakResumeToken = "tui-soak-fake-resume-token"

// soakExpectedProgramStatus independently recomputes the OSC 7501 priority
// table from the model and its snapshot (spec-acp-osc §6.2), so a mapping
// regression fails the soak instead of the soak agreeing with itself.
func soakExpectedProgramStatus(m Model) (tea.ProgramState, tea.ProgramStatusKind, string) {
	if m.quitting {
		return tea.ProgramStateDone, "", programStatusMsgClosed
	}
	if m.permission != nil {
		return tea.ProgramStateBlocked, tea.ProgramStatusKindPermission, programStatusMsgPermission
	}
	if m.ask != nil {
		return tea.ProgramStateBlocked, tea.ProgramStatusKindQuestion, programStatusMsgQuestion
	}
	snap := m.snapshot()
	if m.compactionNeedsAttention(snap) {
		return tea.ProgramStateBlocked, "", programStatusMsgCompaction
	}
	if m.running || snap.Busy || snap.ShellBusy || operationIsWork(snap.Operation) || m.subagents.active() > 0 {
		return tea.ProgramStateWorking, "", programStatusMsgWorking
	}
	return tea.ProgramStateIdle, "", programStatusMsgReady
}

// soakAssertProgramStatus checks every field of the OSC 7501 report, its
// priority-table answer, and (optionally) that x/ansi can encode it.
func soakAssertProgramStatus(t *testing.T, m Model, what string, encode bool) {
	t.Helper()
	ps := m.programStatus()
	if ps == nil {
		t.Fatalf("%s: programStatus() = nil", what)
	}
	wantState, wantKind, wantMsg := soakExpectedProgramStatus(m)
	if ps.State != wantState || ps.Kind != wantKind || ps.Message != wantMsg {
		t.Fatalf("%s: programStatus = {state=%q kind=%q msg=%q}, want {state=%q kind=%q msg=%q}",
			what, ps.State, ps.Kind, ps.Message, wantState, wantKind, wantMsg)
	}
	if ps.App != programStatusApp || ps.Title != programStatusTitle || ps.ID != "" {
		t.Fatalf("%s: programStatus identity = app=%q title=%q id=%q, want app=%q title=%q root id",
			what, ps.App, ps.Title, ps.ID, programStatusApp, programStatusTitle)
	}
	if ps.HasProgress || ps.Progress != 0 {
		t.Fatalf("%s: programStatus progress = %d (has=%v), want an indeterminate bar", what, ps.Progress, ps.HasProgress)
	}
	if ps.State == tea.ProgramStateError || ps.State == tea.ProgramStateClear {
		t.Fatalf("%s: programStatus state = %q, which the baseline never reports", what, ps.State)
	}
	if ps.Kind != "" && ps.State != tea.ProgramStateBlocked {
		t.Fatalf("%s: programStatus kind = %q with state = %q, want no kind outside blocked", what, ps.Kind, ps.State)
	}
	if encode {
		seq := ansi.SetProgramStatus(*ps)
		if seq == "" || !strings.HasPrefix(seq, "\x1b]7501;state="+string(ps.State)) {
			t.Fatalf("%s: ansi.SetProgramStatus(%+v) = %q, want an OSC 7501 sequence", what, *ps, seq)
		}
	}
}

// soakAssertProgramResume checks the OSC 7577 report against the five
// conditions and the command shape a local launch injects.
func soakAssertProgramResume(t *testing.T, m Model, what string, encode bool) {
	t.Helper()
	rec := m.programResume()
	hint := ""
	id := ""
	if m.h != nil {
		hint = m.h.ResumeHint()
		id = m.h.Snapshot().Session.ID
	}
	want := !m.quitting && m.h != nil && m.opts.ResumeExecutable != "" && hint != "" && id != ""
	if !want {
		if rec != nil {
			t.Fatalf("%s: programResume() = %+v, want nil (quitting=%v host=%v exe=%q hint=%q id=%q)",
				what, rec, m.quitting, m.h != nil, m.opts.ResumeExecutable, hint, id)
		}
		return
	}
	if rec == nil {
		t.Fatalf("%s: programResume() = nil, want a record (exe=%q hint=%q id=%q)", what, m.opts.ResumeExecutable, hint, id)
	}
	wantArgs := make([]string, 0, len(m.opts.ResumeArgs)+3)
	wantArgs = append(wantArgs, m.opts.ResumeExecutable)
	wantArgs = append(wantArgs, m.opts.ResumeArgs...)
	wantArgs = append(wantArgs, "--resume", id)
	if !slices.Equal(rec.Args, wantArgs) {
		t.Fatalf("%s: programResume Args = %q, want %q", what, rec.Args, wantArgs)
	}
	if n := countArg(rec.Args, "--resume"); n != 1 {
		t.Fatalf("%s: programResume Args = %q carries %d occurrences of --resume, want 1", what, rec.Args, n)
	}
	wantDir := ""
	if filepath.IsAbs(m.cwd) {
		wantDir = m.cwd
	}
	if rec.Dir != wantDir {
		t.Fatalf("%s: programResume Dir = %q, want %q", what, rec.Dir, wantDir)
	}
	if encode {
		seq := ansi.SetProgramResume(soakResumeToken, 4242, time.Unix(1, 0).UTC(), *rec)
		if seq == "" {
			t.Fatalf("%s: ansi.SetProgramResume(%+v) = \"\", want an OSC 7577 sequence", what, *rec)
		}
	}
}

// soakAssertViewOSC paints the frame and checks that View carries exactly the
// status/resume records the pure mapping produces, and that both can be
// encoded by x/ansi.
func soakAssertViewOSC(t *testing.T, m Model, what string) tea.View {
	t.Helper()
	v := m.View()
	ps := m.programStatus()
	if v.ProgramStatus == nil {
		t.Fatalf("%s: View().ProgramStatus = nil, want %+v", what, ps)
	}
	if *v.ProgramStatus != *ps {
		t.Fatalf("%s: View().ProgramStatus = %+v, want %+v", what, *v.ProgramStatus, *ps)
	}
	rec := m.programResume()
	switch {
	case rec == nil && v.ProgramResume != nil:
		t.Fatalf("%s: View().ProgramResume = %+v, want nil", what, v.ProgramResume)
	case rec != nil && v.ProgramResume == nil:
		t.Fatalf("%s: View().ProgramResume = nil, want %+v", what, rec)
	case rec != nil:
		if !slices.Equal(rec.Args, v.ProgramResume.Args) || rec.Dir != v.ProgramResume.Dir {
			t.Fatalf("%s: View().ProgramResume = %+v, want %+v", what, v.ProgramResume, rec)
		}
	}
	if seq := ansi.SetProgramStatus(*v.ProgramStatus); seq == "" {
		t.Fatalf("%s: View().ProgramStatus is not encodable: %+v", what, *v.ProgramStatus)
	}
	if v.ProgramResume != nil {
		if seq := ansi.SetProgramResume(soakResumeToken, 4242, time.Unix(1, 0).UTC(), *v.ProgramResume); seq == "" {
			t.Fatalf("%s: View().ProgramResume is not encodable: %+v", what, *v.ProgramResume)
		}
	}
	return v
}

// checkOSC is the cheap per-step assertion: pure mapping + report shape, no
// full frame render and no x/ansi allocation.
func (c *tuiSoakCycle) checkOSC(what string) {
	c.t.Helper()
	soakAssertProgramStatus(c.t, c.m, what, false)
	soakAssertProgramResume(c.t, c.m, what, false)
	c.ctr.oscChecks++
	if c.m.programResume() != nil {
		c.ctr.oscResumes++
	}
	if ps := c.m.programStatus(); ps != nil && ps.State == tea.ProgramStateBlocked {
		c.ctr.oscBlocked++
	}
}

// checkOSCView additionally paints the frame, compares View's OSC fields and
// proves both records are encodable by x/ansi.
func (c *tuiSoakCycle) checkOSCView(what string) tea.View {
	c.t.Helper()
	soakAssertProgramStatus(c.t, c.m, what, true)
	soakAssertProgramResume(c.t, c.m, what, true)
	v := soakAssertViewOSC(c.t, c.m, what)
	c.ctr.oscChecks++
	if v.ProgramResume != nil {
		c.ctr.oscResumes++
	}
	if v.ProgramStatus != nil && v.ProgramStatus.State == tea.ProgramStateBlocked {
		c.ctr.oscBlocked++
	}
	return v
}

// checkOSC for the remote soak: attach never injects ResumeExecutable, so the
// resume record must always be nil while OSC 7501 stays mapped every frame.
func (c *remoteSoakCycle) checkOSC(what string) {
	c.t.Helper()
	soakAssertProgramStatus(c.t, c.m, "tui remote soak "+what, false)
	soakAssertProgramResume(c.t, c.m, "tui remote soak "+what, false)
	c.ctr.oscChecks++
	if c.m.programResume() != nil {
		c.ctr.oscResumes++
	}
	if ps := c.m.programStatus(); ps != nil && ps.State == tea.ProgramStateBlocked {
		c.ctr.oscBlocked++
	}
}

func (c *remoteSoakCycle) checkOSCView(what string) tea.View {
	c.t.Helper()
	soakAssertProgramStatus(c.t, c.m, "tui remote soak "+what, true)
	soakAssertProgramResume(c.t, c.m, "tui remote soak "+what, true)
	v := soakAssertViewOSC(c.t, c.m, "tui remote soak "+what)
	c.ctr.oscChecks++
	if v.ProgramResume != nil {
		c.ctr.oscResumes++
	}
	if v.ProgramStatus != nil && v.ProgramStatus.State == tea.ProgramStateBlocked {
		c.ctr.oscBlocked++
	}
	return v
}

// directedOSC drives the OSC lifecycle through real host turns once per cycle:
// the synthetic permission/compaction mappings, a real blocked question panel,
// persistence turning OSC 7577 on, /new clearing it until the new session is
// persisted, and the record following the new session id.
func (c *tuiSoakCycle) directedOSC() {
	// Synthetic permission panel: the mapping is front-end state, so no tool
	// call is needed to pin blocked(kind=permission) through View.
	c.m.permission = pendingPermission()
	c.checkOSCView("synthetic permission panel")
	c.m.permission = nil
	c.checkOSC("after clearing the synthetic permission panel")

	// Real question tool: the ask panel blocks with kind=question, then the
	// answered turn persists the session so OSC 7577 becomes reportable.
	reqBefore := c.gw.requestCount()
	c.submitLine("[ask] soak osc question")
	c.waitFor("ask panel for OSC blocked status", func() bool { return c.m.ask != nil })
	if ps := c.checkOSCView("real question panel"); ps.ProgramStatus == nil ||
		ps.ProgramStatus.State != tea.ProgramStateBlocked ||
		ps.ProgramStatus.Kind != tea.ProgramStatusKindQuestion {
		c.t.Fatalf("question panel status = %+v, want blocked kind=question", ps.ProgramStatus)
	}
	soakType(c.applyMsg, "soak")
	for i := 0; i < 2 && c.m.ask != nil; i++ {
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	}
	c.waitFor("the answered question turn to end", func() bool {
		return c.m.ask == nil && !c.m.running &&
			c.h.Snapshot().Operation == agenthost.OpIdle && c.gw.requestCount() > reqBefore
	})
	if hint := c.h.ResumeHint(); hint == "" {
		c.t.Fatal("ResumeHint is empty after a persisted question turn")
	}
	if rec := c.m.programResume(); rec == nil {
		c.t.Fatal("programResume() = nil after a persisted turn, want an OSC 7577 record")
	}
	c.checkOSCView("after persisted OSC turn")

	oldID := c.h.Snapshot().Session.ID
	if oldID == "" {
		c.t.Fatal("snapshot session id is empty before /new")
	}
	c.submitLine("/new")
	c.waitFor("the OSC session switch after /new", func() bool {
		id := c.h.Snapshot().Session.ID
		return id != "" && id != oldID && c.h.Snapshot().Operation == agenthost.OpIdle
	})
	if hint := c.h.ResumeHint(); hint != "" {
		c.t.Fatalf("ResumeHint = %q after /new, want empty for the fresh session", hint)
	}
	if rec := c.m.programResume(); rec != nil {
		c.t.Fatalf("programResume() = %+v after /new, want nil until the new session is persisted", rec)
	}
	c.checkOSCView("after /new")

	newID := c.h.Snapshot().Session.ID
	reqBefore = c.gw.requestCount()
	c.submitLine("soak osc after new")
	c.waitFor("the first turn of the new OSC session", func() bool {
		return !c.m.running && c.h.Snapshot().Operation == agenthost.OpIdle && c.gw.requestCount() > reqBefore
	})
	rec := c.m.programResume()
	if rec == nil {
		c.t.Fatal("programResume() = nil after the new session persisted a turn")
	}
	if n := len(rec.Args); n < 2 || rec.Args[n-2] != "--resume" || rec.Args[n-1] != newID {
		c.t.Fatalf("programResume Args = %q, want the new session id %q", rec.Args, newID)
	}
	c.checkOSCView("after persisting the new OSC session")
}
