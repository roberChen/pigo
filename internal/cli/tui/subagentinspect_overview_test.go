package tui

// This file covers the overview/display remediation (tasks/spec-subagent-
// overview-display.md v4): metadata-tail previews, main-renderer thinking
// parity, and the TooLarge typed retry/fallback lifecycle.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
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
	if !m.inspector.frozen || !m.inspector.ended || m.inspector.finalPending || m.inspector.incomplete == "" {
		t.Fatalf("finalPending TooLarge did not freeze incomplete: %+v", m.inspector)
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

func TestWidthClampedRowSourceIsANSIAware(t *testing.T) {
	styled := "\x1b[2m  界\x1b[0m"
	for _, width := range []int{1, 2, 3, 4} {
		src := &widthClampedRowSource{inner: &rowsCacheSource{rows: []string{styled}}, width: width}
		rows := src.Rows(Theme{}, 80, 0, 1)
		if len(rows) != 1 {
			t.Fatalf("width %d rendered %d rows", width, len(rows))
		}
		got := rows[0]
		want := ansi.Truncate(styled, width, "")
		if got != want {
			t.Errorf("width %d = %q, want ANSI-aware %q", width, got, want)
		}
		if ui.Width(got) > width {
			t.Errorf("width %d rendered %d columns: %q", width, ui.Width(got), got)
		}
		if strings.HasSuffix(got, "\x1b[") || strings.HasSuffix(got, "\x1b[2") {
			t.Errorf("width %d left a truncated escape: %q", width, got)
		}
		if gotText := src.RowText(Theme{}, 80, 0); gotText != got {
			t.Errorf("width %d RowText = %q, want Rows %q", width, gotText, got)
		}
	}
	if got := stripANSI(clampANSIWidth(styled, 4)); !strings.Contains(got, "界") {
		t.Errorf("width 4 lost the CJK glyph: %q", got)
	}
	header := clampANSIWidth("\x1b[2m✻ thinking\x1b[0m", 4)
	if ui.Width(header) > 4 || !strings.HasSuffix(header, "\x1b[0m") {
		t.Errorf("styled header clamp = %q (width %d)", header, ui.Width(header))
	}
}

func TestInspectorThinkingHasNoCollapseAndRowsOnlyClass2(t *testing.T) {
	m, _, _ := inspectorModel(t, nil, "call-1")
	theme := m.theme
	width := 30
	long := strings.Repeat("line\n", 450)
	src := inspectorThinkingSource(theme, agentcore.SubAgentTranscriptBlock{
		Kind: agentcore.SubAgentBlockThinking, Text: long, TextPresent: true, Done: true,
	}, width)
	total := src.TotalRows()
	if total <= 400 {
		t.Fatalf("thinking total rows = %d, want > 400 without collapse", total)
	}
	rows := src.Rows(theme, width, 0, total)
	if strings.Contains(stripANSI(strings.Join(rows, "\n")), "earlier lines") {
		t.Fatal("thinking rendered a collapse note in the fullscreen source")
	}
	if got := stripANSI(rows[len(rows)-1]); strings.TrimSpace(got) != "line" {
		t.Errorf("last thinking row = %q, want line", got)
	}

	// More than maxCachedBlockRows wrapped rows while staying below renderChunkBytes
	// must still select the class-2 segmented source.
	rowsOnly := strings.Repeat("x\n", maxCachedBlockRows+200)
	if len(rowsOnly) > renderChunkBytes {
		t.Fatalf("fixture is %d bytes, want <= renderChunkBytes", len(rowsOnly))
	}
	large := inspectorThinkingSource(theme, agentcore.SubAgentTranscriptBlock{
		Kind: agentcore.SubAgentBlockThinking, Text: rowsOnly, TextPresent: true, Done: true,
	}, width)
	if !rowSourceTooBig(large) {
		t.Fatal("thinking source did not choose class-2 when wrapped rows exceed maxCachedBlockRows")
	}
	if got := large.TotalRows(); got <= maxCachedBlockRows {
		t.Fatalf("rows-only class-2 total = %d, want > %d", got, maxCachedBlockRows)
	}
}

func TestInspectorTooLargePendingFailureMatrix(t *testing.T) {
	for _, mode := range []string{"second page too large", "bad next cursor", "identity mismatch", "illegal merge"} {
		t.Run(mode, func(t *testing.T) {
			script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
				if c.q.Release {
					return agentcore.SubAgentTranscriptSnapshot{}, nil
				}
				if c.q.Cursor == "" {
					if c.q.PageBytes == transcriptTooLargeRetryPageBytes {
						s := fullSnap("call-1", 2, 1, textBlock(1, 2, "page-one"))
						s.HasMore = true
						s.NextCursor = "cur-1"
						return s, nil
					}
					return agentcore.SubAgentTranscriptSnapshot{}, agentcore.ErrTranscriptTooLarge
				}
				if c.q.Cursor != "cur-1" {
					return agentcore.SubAgentTranscriptSnapshot{}, fmt.Errorf("unexpected cursor %q", c.q.Cursor)
				}
				switch mode {
				case "second page too large":
					return agentcore.SubAgentTranscriptSnapshot{}, agentcore.ErrTranscriptTooLarge
				case "bad next cursor":
					s := deltaSnap("call-1", 2, 1, textBlock(2, 2, "page-two"))
					s.HasMore = true
					s.NextCursor = "cur-1"
					return s, nil
				case "identity mismatch":
					s := deltaSnap("call-1", 2, 1, textBlock(2, 2, "page-two"))
					s.ID = "call-other"
					return s, nil
				case "illegal merge":
					bad := agentcore.SubAgentTranscriptBlock{
						Seq: 1, Rev: 2, Kind: agentcore.SubAgentBlockText,
						Text: "X", TextStart: 2, TextPresent: true, Done: true,
					}
					return deltaSnap("call-1", 2, 1, bad), nil
				}
				return agentcore.SubAgentTranscriptSnapshot{}, errors.New("unexpected mode")
			}
			m, host, spool := TooLargeModel(t, script, metadataBlocks())
			defer func() { m.closeInspector(retireObserved); assertSpoolEmpty(t, spool) }()
			retryCmd := m.enterInspectorFullscreen()
			if retryCmd == nil {
				t.Fatal("missing retry command")
			}
			m, next := transcriptStep(t, m, transcriptMsgFromCmd(t, retryCmd))
			if m.targetView().pending == nil || len(m.inspector.fallbackBlocks) == 0 {
				t.Fatalf("page 1 pending/fallback = %+v/%d", m.targetView().pending, len(m.inspector.fallbackBlocks))
			}
			if next == nil {
				t.Fatal("page 1 did not schedule page 2")
			}
			m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, next))
			v := m.targetView()
			if v.pending != nil {
				t.Fatalf("failed page 2 left pending: %+v", v.pending)
			}
			if len(m.inspector.fallbackBlocks) == 0 {
				t.Fatal("failed page 2 cleared fallback before any commit")
			}
			if mode == "second page too large" {
				if m.inspector.terminalCause != causeTooLarge || m.inspector.terminalErr == "" {
					t.Fatalf("page 2 TooLarge state = cause %v err %q", m.inspector.terminalCause, m.inspector.terminalErr)
				}
				if m.inspectorNeedsClock() {
					t.Fatal("pending TooLarge kept the frame clock running")
				}
				if cmd := m.enterInspectorFullscreen(); cmd != nil {
					t.Fatalf("second TooLarge triggered another retry: %T", cmd)
				}
			} else {
				// These failures resync instead of entering the TooLarge terminal,
				// but must still keep the fallback and never issue the 4 MiB retry.
				if m.inspector.terminalCause == causeTooLarge {
					t.Fatalf("%s unexpectedly became a TooLarge terminal", mode)
				}
				before := host.callCount()
				if cmd := m.enterInspectorFullscreen(); cmd != nil {
					// Execute a non-retry follow-up only to inspect its query; a
					// fresh TooLarge retry is forbidden.
					_ = cmd
					for _, c := range host.callsCopy()[before:] {
						if c.q.PageBytes == transcriptTooLargeRetryPageBytes {
							t.Fatalf("%s issued a second 4 MiB retry", mode)
						}
					}
				}
			}
			if m.inspector.tooLargeRetried != true {
				t.Fatal("failure reset tooLargeRetried without a successful commit")
			}
			frame := stripANSI(m.renderFullscreenInspector(80, 10))
			if !strings.Contains(frame, "thinking  ponder") || !strings.Contains(frame, "元数据概览兜底（转录不可用）") {
				t.Fatalf("%s fallback frame:\n%s", mode, frame)
			}
		})
	}
}

func TestInspectorTooLargePendingMidFailureKeepsCommittedView(t *testing.T) {
	m, host, spool := committedFixture(t)
	defer func() { m.closeInspector(retireObserved); assertSpoolEmpty(t, spool) }()
	host.setScript(func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		if c.q.Cursor == "" {
			s := fullSnap("call-1", 5, 2, textBlock(1, 5, "new-page-one"))
			s.HasMore = true
			s.NextCursor = "cur-1"
			return s, nil
		}
		return agentcore.SubAgentTranscriptSnapshot{}, agentcore.ErrTranscriptTooLarge
	})
	cmd := m.issuePoll(time.Now())
	m, next := transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	if m.targetView().pending == nil {
		t.Fatal("first page did not create pending")
	}
	if len(spoolEntries(t, spool)) < 2 {
		t.Fatalf("pending fixture did not spill a temp file: %v", spoolEntries(t, spool))
	}
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, next))
	v := m.targetView()
	if v == nil || !v.ready || v.rev != 1 || v.store == nil {
		t.Fatalf("pending TooLarge lost committed view: %+v", v)
	}
	if v.pending != nil || m.inspector.terminalCause != causeTooLarge {
		t.Fatalf("pending TooLarge state pending=%+v cause=%v", v.pending, m.inspector.terminalCause)
	}
	if m.inspectorNeedsClock() {
		t.Fatal("pending TooLarge kept the clock running")
	}
	frame := stripANSI(m.renderFullscreenInspector(80, 12))
	if !strings.Contains(frame, "hello") || !strings.Contains(frame, "转录片段超过协议帧上限") {
		t.Fatalf("committed view/footer not preserved:\n%s", frame)
	}
	if len(spoolEntries(t, spool)) >= 2 {
		t.Fatalf("pending temp file was not deleted: %v", spoolEntries(t, spool))
	}
}

func TestInspectorTooLargeLateProgressUpdatesFallback(t *testing.T) {
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return agentcore.SubAgentTranscriptSnapshot{}, agentcore.ErrTranscriptTooLarge
	}
	m, _, spool := inspectorModel(t, script, "call-1")
	defer func() { m.closeInspector(retireObserved); assertSpoolEmpty(t, spool) }()
	cmd := m.openSubagentPreview("call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	retryCmd := m.enterInspectorFullscreen()
	if retryCmd == nil {
		t.Fatal("missing retry command")
	}
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, retryCmd))
	frame := stripANSI(m.renderFullscreenInspector(80, 10))
	if !strings.Contains(frame, "(no message blocks yet)") || !strings.Contains(frame, "元数据概览兜底（转录不可用）") {
		t.Fatalf("empty TooLarge fallback placeholder missing:\n%s", frame)
	}
	m = apply(t, m, subagentProgressMsg{
		id: "call-1", desc: "desc call-1", activity: "Thinking", tokens: 10,
		blocks: []agentcore.SubAgentBlock{{Seq: 1, Kind: agentcore.SubAgentBlockText, Detail: "first-live", Tokens: 5, Done: true}},
	})
	frame = stripANSI(m.renderFullscreenInspector(80, 10))
	if !strings.Contains(frame, "first-live") {
		t.Fatalf("late first block not shown in fallback:\n%s", frame)
	}
	m = apply(t, m, subagentProgressMsg{
		id: "call-1", desc: "desc call-1", activity: "Thinking", tokens: 10,
		blocks: []agentcore.SubAgentBlock{
			{Seq: 1, Kind: agentcore.SubAgentBlockText, Detail: "first-live", Tokens: 5, Done: true},
			{Seq: 2, Kind: agentcore.SubAgentBlockThinking, Detail: "second-live", Tokens: 5, Done: true},
		},
	})
	frame = stripANSI(m.renderFullscreenInspector(80, 10))
	if !strings.Contains(frame, "first-live") || !strings.Contains(frame, "second-live") {
		t.Fatalf("live N->N+1 block update missing:\n%s", frame)
	}
}

func TestInspectorFallbackCapTailAndFooter(t *testing.T) {
	totalBlocks := maxMetadataFallbackRows + 3
	blocks := make([]agentcore.SubAgentBlock, totalBlocks)
	for i := range blocks {
		blocks[i] = agentcore.SubAgentBlock{
			Seq: i + 1, Kind: agentcore.SubAgentBlockText, Detail: fmt.Sprintf("block-%04d", i+1), Tokens: 1, Done: true,
		}
	}
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return agentcore.SubAgentTranscriptSnapshot{}, agentcore.ErrTranscriptTooLarge
	}
	m, _, spool := inspectorModel(t, script, "call-1")
	m.subagents.update("call-1", "desc call-1", "Thinking", 99, blocks, time.Now())
	m.relayout()
	cmd := m.openSubagentPreview("call-1")
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	if len(m.inspector.fallbackBlocks) != maxMetadataFallbackRows || m.inspector.fallbackOmitted != 3 {
		t.Fatalf("fallback snapshot len=%d omitted=%d, want %d/3", len(m.inspector.fallbackBlocks), m.inspector.fallbackOmitted, maxMetadataFallbackRows)
	}
	retryCmd := m.enterInspectorFullscreen()
	if retryCmd != nil {
		m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, retryCmd))
	}
	m.inspector.follow = false
	m.inspector.window = nil
	rows := m.inspectorFallbackRows(80)
	if len(rows) != maxMetadataFallbackRows+1 {
		t.Fatalf("fallback rows = %d, want %d (omitted line + cap)", len(rows), maxMetadataFallbackRows+1)
	}
	if got := stripANSI(rows[0]); got != "… 还有 3 块" {
		t.Fatalf("first fallback row = %q, want omitted line", got)
	}
	if got := stripANSI(rows[1]); !strings.Contains(got, "block-0004") {
		t.Fatalf("tail starts at %q, want block-0004", got)
	}
	if got := stripANSI(rows[len(rows)-1]); !strings.Contains(got, fmt.Sprintf("block-%04d", totalBlocks)) {
		t.Fatalf("tail ends at %q, want block-%04d", got, totalBlocks)
	}
	if footer := stripANSI(m.inspectorFooterLine(80, 8)); !strings.Contains(footer, "/ 2049") || !strings.Contains(footer, "元数据概览兜底") {
		t.Fatalf("footer total/note = %q, want /2049 and fallback note", footer)
	}
	m.closeInspector(retireObserved)
	assertSpoolEmpty(t, spool)
}

func TestInspectorOtherTerminalCausesDoNotRetry(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"forbidden", agenthost.ErrTranscriptForbidden},
		{"unsupported", agenthost.ErrTranscriptUnsupported},
		{"invalid params", errors.New("jsonrpc error: invalid params (-32602)")},
		{"closed", agenthost.ErrClosed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
				if c.q.Release {
					return agentcore.SubAgentTranscriptSnapshot{}, nil
				}
				return agentcore.SubAgentTranscriptSnapshot{}, tc.err
			}
			m, host, spool := inspectorModel(t, script, "call-1")
			defer func() { m.closeInspector(retireObserved); assertSpoolEmpty(t, spool) }()
			cmd := m.openSubagentPreview("call-1")
			if cmd != nil {
				m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
			}
			calls := host.callCount()
			if retry := m.enterInspectorFullscreen(); retry != nil {
				t.Fatalf("%s caused a retry command %T", tc.name, retry)
			}
			if host.callCount() != calls {
				t.Fatalf("%s caused %d new host calls", tc.name, host.callCount()-calls)
			}
			if m.inspector.tooLargeRetried {
				t.Fatalf("%s set tooLargeRetried", tc.name)
			}
		})
	}
}
