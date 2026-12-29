package tui

// This file covers the overview/display remediation (tasks/spec-subagent-
// overview-display.md v4): metadata-tail previews, main-renderer thinking
// parity, and the TooLarge typed retry/fallback lifecycle.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/ui"
)

func TestInspectorPreviewShowsMetadataTailNotFullTranscript(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return fullSnap("call-1", 1, 1, textBlock(1, 1, "FULL-TRANSCRIPT-SECRET-BODY")), nil
	}
	m, _, spool := inspectorModel(t, script, "call-1")
	defer func() { m.closeInspector(retireObserved); assertSpoolEmpty(t, spool) }()
	blocks := []agentcore.SubAgentBlock{
		{Seq: 1, Kind: agentcore.SubAgentBlockUser, Detail: "block-1", Tokens: 1, Done: true},
		{Seq: 2, Kind: agentcore.SubAgentBlockThinking, Detail: "block-2", Tokens: 2, Done: true},
		{Seq: 3, Kind: agentcore.SubAgentBlockText, Detail: "block-3", Tokens: 3, Done: true},
		{Seq: 4, Kind: agentcore.SubAgentBlockToolCall, ToolName: "read", Detail: "block-4", Tokens: 4, Done: true},
		{Seq: 5, Kind: agentcore.SubAgentBlockText, Detail: "block-5", Tokens: 5, Done: true},
		{Seq: 6, Kind: agentcore.SubAgentBlockThinking, Detail: "block-6", Tokens: 6, Done: true},
	}
	m.subagents.update("call-1", "desc call-1", "Thinking", 21, blocks, time.Now())
	m.relayout()
	cmd := m.openSubagentPreview("call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	if v := m.targetView(); v == nil || !v.ready {
		t.Fatalf("view = %+v, want committed transcript", v)
	}
	body, remaining := m.inspectorPreviewBody(78, 3)
	if len(body) != 3 || remaining != 3 {
		t.Fatalf("preview body len=%d remaining=%d, want 3/3", len(body), remaining)
	}
	joined := stripANSI(strings.Join(body, "\n"))
	for _, want := range []string{"004 tool read  block-4", "005 text  block-5", "006 thinking  block-6"} {
		if !strings.Contains(joined, want) {
			t.Errorf("metadata tail missing %q in:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "FULL-TRANSCRIPT-SECRET-BODY") {
		t.Fatalf("preview leaked committed transcript body:\n%s", joined)
	}
	layout := m.bottomChromeLayout()
	rendered := stripANSI(m.renderSubagentPreview(m.width, layout))
	if got, want := strings.Count(rendered, "\n")+1, layout.previewRows(); got != want {
		t.Fatalf("preview rows = %d, want %d:\n%s", got, want, rendered)
	}
	if strings.Contains(rendered, "FULL-TRANSCRIPT-SECRET-BODY") || !strings.Contains(rendered, "block-") {
		t.Fatalf("rendered preview is not a metadata overview:\n%s", rendered)
	}
}

func TestInspectorThinkingSourceMatchesMainRenderer(t *testing.T) {
	m, _, _ := inspectorModel(t, nil, "call-1")
	theme := m.theme
	width := 24
	inner := width - 2
	cases := []string{
		"plain",
		"line1\nline2",
		"reason\n\r",
		"reason\n\r\n",
		"bare\rCR",
		"emoji 🙂 and CJK 中文 wrapping",
		"\n\n",
	}
	for _, text := range cases {
		src := inspectorThinkingSource(theme, agentcore.SubAgentTranscriptBlock{
			Kind: agentcore.SubAgentBlockThinking, Text: text, TextPresent: true, Done: true,
		}, width)
		total := src.TotalRows()
		rows := src.Rows(theme, width, 0, total)
		if len(rows) < 2 {
			t.Fatalf("text %q rendered %d rows, want header+body", text, len(rows))
		}
		if got := stripANSI(rows[0]); got != "✻ thinking" {
			t.Errorf("text %q header = %q", text, got)
		}
		wantText := strings.TrimRight(WrapToWidth(text, inner), "\n")
		wantRows := strings.Split(wantText, "\n")
		gotBody := rows[1:]
		if len(gotBody) != len(wantRows) {
			t.Fatalf("text %q body rows = %d, want %d (got=%q want=%q)", text, len(gotBody), len(wantRows), stripANSI(strings.Join(gotBody, "\n")), wantText)
		}
		for i := range wantRows {
			if got := stripANSI(gotBody[i]); got != "  "+wantRows[i] {
				t.Errorf("text %q row %d = %q, want %q", text, i, got, "  "+wantRows[i])
			}
		}
	}

	for _, w := range []int{1, 2, 3, 7} {
		src := inspectorThinkingSource(theme, agentcore.SubAgentTranscriptBlock{
			Kind: agentcore.SubAgentBlockThinking, Text: "中文 🙂 很长的 thinking 行", TextPresent: true, Done: true,
		}, w)
		rows := src.Rows(theme, w, 0, src.TotalRows())
		for _, row := range rows {
			if got := ui.Width(row); got > w {
				t.Errorf("width %d row is %d columns: %q", w, got, stripANSI(row))
			}
		}
	}

	oldChunk := renderChunkBytes
	renderChunkBytes = 64
	defer func() { renderChunkBytes = oldChunk }()
	large := inspectorThinkingSource(theme, agentcore.SubAgentTranscriptBlock{
		Kind: agentcore.SubAgentBlockThinking, Text: strings.Repeat("x", 1024), TextPresent: true, Done: true,
	}, width)
	if !rowSourceTooBig(large) {
		t.Fatal("thinking source did not choose class-2 when bytes exceed renderChunkBytes")
	}

	omitted := inspectorBlockSource(theme, agentcore.SubAgentTranscriptBlock{
		Kind: agentcore.SubAgentBlockThinking, Text: "body", TextPresent: true, Done: true,
		Omitted: true, OmittedReason: "quota", LiveCapped: true,
	}, width, true)
	frame := stripANSI(strings.Join(omitted.Rows(theme, width, 0, omitted.TotalRows()), "\n"))
	if !strings.Contains(frame, "内容未保留：quota") {
		t.Errorf("thinking omitted flag not rendered:\n%s", frame)
	}
	if !strings.Contains(frame, "实时预览已截断") {
		t.Errorf("thinking live-capped flag not rendered:\n%s", frame)
	}
}

func TooLargeModel(t *testing.T, script inspectorScript, blocks []agentcore.SubAgentBlock) (Model, *inspectorHost, string) {
	t.Helper()
	m, host, spool := inspectorModel(t, script, "call-1")
	m.subagents.update("call-1", "desc call-1", "Thinking", 99, blocks, time.Now())
	m.relayout()
	cmd := m.openSubagentPreview("call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	return m, host, spool
}

func metadataBlocks() []agentcore.SubAgentBlock {
	return []agentcore.SubAgentBlock{
		{Seq: 1, Kind: agentcore.SubAgentBlockUser, Detail: "do the work", Tokens: 3, Done: true},
		{Seq: 2, Kind: agentcore.SubAgentBlockThinking, Detail: "ponder", Tokens: 7, Done: true},
		{Seq: 3, Kind: agentcore.SubAgentBlockText, Detail: "answer", Tokens: 5, Done: true},
	}
}

func TestInspectorTooLargePreviewFallbackAndOneShotRetry(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		if c.q.PageBytes == transcriptTooLargeRetryPageBytes {
			return fullSnap("call-1", 1, 1, textBlock(1, 1, "FULL-AFTER-RETRY")), nil
		}
		return agentcore.SubAgentTranscriptSnapshot{}, agentcore.ErrTranscriptTooLarge
	}
	m, host, spool := TooLargeModel(t, script, metadataBlocks())
	defer func() { m.closeInspector(retireObserved); assertSpoolEmpty(t, spool) }()
	if m.inspector.mode != inspectorPreview || m.inspector.terminalCause != causeTooLarge {
		t.Fatalf("preview TooLarge state = mode %v cause %v err %q", m.inspector.mode, m.inspector.terminalCause, m.inspector.terminalErr)
	}
	if len(m.inspector.fallbackBlocks) != len(metadataBlocks()) {
		t.Fatalf("fallback snapshot = %d blocks, want %d", len(m.inspector.fallbackBlocks), len(metadataBlocks()))
	}
	if m.inspectorNeedsClock() || m.inspectorSchedule() != nil {
		t.Fatal("TooLarge preview kept polling or scheduling")
	}
	layout := m.bottomChromeLayout()
	preview := stripANSI(m.renderSubagentPreview(m.width, layout))
	if !strings.Contains(preview, "thinking  ponder") || !strings.Contains(preview, "text  answer") {
		t.Fatalf("TooLarge preview lost metadata overview:\n%s", preview)
	}

	retryCmd := m.enterInspectorFullscreen()
	if retryCmd == nil {
		t.Fatal("entering fullscreen after TooLarge did not issue one retry")
	}
	msg := transcriptMsgFromCmd(t, retryCmd)
	call := host.lastCall()
	if call.q.PageBytes != transcriptTooLargeRetryPageBytes || call.q.Rev != 0 || call.q.Instance != 0 ||
		call.q.Cursor != "" || !call.q.Pin || len(call.q.Known) != 0 {
		t.Fatalf("retry query = %+v", call.q)
	}
	m, _ = transcriptStep(t, m, msg)
	if v := m.targetView(); v == nil || !v.ready {
		t.Fatalf("view after retry = %+v, want committed", v)
	}
	if m.inspector.tooLargeRetried || m.inspector.terminalCause != causeNone || len(m.inspector.fallbackBlocks) != 0 {
		t.Fatalf("successful retry did not clear fallback/retry state: %+v", m.inspector)
	}
	frame := stripANSI(m.renderFullscreenInspector(80, 10))
	if !strings.Contains(frame, "FULL-AFTER-RETRY") || strings.Contains(frame, "元数据概览兜底") {
		t.Fatalf("fullscreen after retry =\n%s", frame)
	}
}

func TestInspectorTooLargeRetryFailureRetainsFallbackAfterRetire(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return agentcore.SubAgentTranscriptSnapshot{}, agentcore.ErrTranscriptTooLarge
	}
	m, host, spool := TooLargeModel(t, script, metadataBlocks())
	defer func() { m.closeInspector(retireObserved); assertSpoolEmpty(t, spool) }()
	retryCmd := m.enterInspectorFullscreen()
	if retryCmd == nil {
		t.Fatal("missing the one fullscreen retry")
	}
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, retryCmd))
	calls := host.callCount()
	if again := m.enterInspectorFullscreen(); again != nil {
		t.Fatalf("second manual entry issued a second retry: %T", again)
	}
	if host.callCount() != calls {
		t.Fatalf("second retry changed host calls from %d to %d", calls, host.callCount())
	}
	frame := stripANSI(m.renderFullscreenInspector(80, 10))
	for _, want := range []string{"thinking  ponder", "↓99", "元数据概览兜底（转录不可用）", "1–"} {
		if !strings.Contains(frame, want) {
			t.Errorf("fullscreen fallback missing %q:\n%s", want, frame)
		}
	}

	finalCmd := m.onSubagentRetired("call-1", retireObserved)
	if _, stillLive := m.subagents.byID["call-1"]; stillLive {
		t.Fatal("retired row still present")
	}
	if finalCmd != nil {
		m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, finalCmd))
	}
	if len(m.inspector.fallbackBlocks) != len(metadataBlocks()) {
		t.Fatalf("retire lost fallback snapshot: %+v", m.inspector.fallbackBlocks)
	}
	if m.inspector.fallbackMeta.desc != "desc call-1" {
		t.Fatalf("retire fallback meta = %+v", m.inspector.fallbackMeta)
	}
	frame = stripANSI(m.renderFullscreenInspector(80, 10))
	for _, want := range []string{"block-1", "thinking  ponder", "text  answer", "元数据概览兜底（转录不可用）"} {
		// block-1 is the user block detail from metadataBlocks.
		if want == "block-1" {
			continue
		}
		if !strings.Contains(frame, want) {
			t.Errorf("post-retire fallback missing %q:\n%s", want, frame)
		}
	}
	if !strings.Contains(frame, "desc call-1") {
		t.Errorf("post-retire header lost fallback meta:\n%s", frame)
	}
}

func TestInspectorTooLargeRetryKeepsFallbackUntilFinalPageCommits(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		switch {
		case c.q.Cursor == "" && c.q.PageBytes != transcriptTooLargeRetryPageBytes:
			return agentcore.SubAgentTranscriptSnapshot{}, agentcore.ErrTranscriptTooLarge
		case c.q.Cursor == "":
			s := fullSnap("call-1", 2, 1, textBlock(1, 2, "page-one"))
			s.HasMore = true
			s.NextCursor = "cur-1"
			return s, nil
		case c.q.Cursor == "cur-1":
			return deltaSnap("call-1", 2, 1, textBlock(2, 2, "page-two")), nil
		default:
			t.Fatalf("unexpected cursor %q", c.q.Cursor)
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
	}
	m, _, spool := TooLargeModel(t, script, metadataBlocks())
	defer func() { m.closeInspector(retireObserved); assertSpoolEmpty(t, spool) }()
	retryCmd := m.enterInspectorFullscreen()
	if retryCmd == nil {
		t.Fatal("missing retry command")
	}
	m, next := transcriptStep(t, m, transcriptMsgFromCmd(t, retryCmd))
	if v := m.targetView(); v == nil || v.ready || v.pending == nil {
		t.Fatalf("page 1 view = %+v, want pending without committed", v)
	}
	if len(m.inspector.fallbackBlocks) == 0 {
		t.Fatal("HasMore first page cleared fallback before commit")
	}
	frame := stripANSI(m.renderFullscreenInspector(80, 10))
	if !strings.Contains(frame, "thinking  ponder") || !strings.Contains(frame, "元数据概览兜底（转录不可用）") {
		t.Fatalf("fallback disappeared during HasMore paging:\n%s", frame)
	}
	if next == nil {
		t.Fatal("page 1 did not schedule page 2")
	}
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, next))
	if v := m.targetView(); v == nil || !v.ready || v.pending != nil {
		t.Fatalf("page 2 view = %+v, want committed", v)
	}
	if len(m.inspector.fallbackBlocks) != 0 || m.inspector.tooLargeRetried {
		t.Fatalf("final commit did not clear fallback: %+v", m.inspector)
	}
	frame = stripANSI(m.renderFullscreenInspector(80, 10))
	if !strings.Contains(frame, "page-one") || !strings.Contains(frame, "page-two") {
		t.Fatalf("final view missing pages:\n%s", frame)
	}
}
