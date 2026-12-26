package tui

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// Stage D2a row-source tests (spec §12.1 "rowsource" and "行缓存总量"): every
// blockRowSource class must render Rows(0,total) row-for-row identical to its
// full rendering, arbitrary Rows(s,e) must equal a slice of that rendering, a
// huge block must keep only a bounded index (tooBig), sparse checkpoints must
// stay correct, and End/Home/random windows must render only intersecting
// segments.

// rsChunkBytes saves and restores renderChunkBytes for a test.
func rsChunkBytes(t *testing.T, value int) {
	t.Helper()
	old := renderChunkBytes
	renderChunkBytes = value
	t.Cleanup(func() { renderChunkBytes = old })
}

// rsBudgetRows saves and restores rowCacheBudgetRows for a test.
func rsBudgetRows(t *testing.T, value int) {
	t.Helper()
	old := rowCacheBudgetRows
	rowCacheBudgetRows = value
	t.Cleanup(func() { rowCacheBudgetRows = old })
}

// rsAll renders a source's entire row array through its windowed API.
func rsAll(src blockRowSource, theme Theme, width int) []string {
	return src.Rows(theme, width, 0, src.TotalRows())
}

// rsFullPlain is the reference rendering of plain text: WrapToWidth split into
// rows, with the styler applied per row.
func rsFullPlain(text string, width int, style rowStyler) []string {
	rows := wrapPlainRows(sanitizeTerminal(text), width)
	if style != nil {
		rows = styleRows(rows, style)
	}
	return rows
}

func rsAssertRows(t *testing.T, what string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d rows, want %d", what, len(got), len(want))
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s: row %d = %q, want %q", what, i, got[i], want[i])
		}
	}
}

// rsAssertSlices verifies that a spread of arbitrary windows matches slices of
// the full rendering, including the last single row.
func rsAssertSlices(t *testing.T, name string, src blockRowSource, theme Theme, width int, full []string) {
	t.Helper()
	total := src.TotalRows()
	if total != len(full) {
		t.Fatalf("%s: TotalRows = %d, want %d", name, total, len(full))
	}
	rsAssertRows(t, name+" Rows(0,total)", src.Rows(theme, width, 0, total), full)
	if total == 0 {
		return
	}
	rng := rand.New(rand.NewSource(7))
	for i := 0; i < 25; i++ {
		s := rng.Intn(total)
		e := s + 1 + rng.Intn(maxInt(total-s, 1))
		if e > total {
			e = total
		}
		rsAssertRows(t, fmt.Sprintf("%s Rows(%d,%d)", name, s, e), src.Rows(theme, width, s, e), full[s:e])
		// RowText is defined as Rows(row,row+1)[0].
		row := rng.Intn(total)
		if got, want := src.RowText(theme, width, row), full[row]; got != want {
			t.Fatalf("%s RowText(%d) = %q, want %q", name, row, got, want)
		}
	}
	// Out-of-range windows are empty, never a panic.
	if rows := src.Rows(theme, width, total, total+5); len(rows) != 0 {
		t.Fatalf("%s Rows past end returned %d rows", name, len(rows))
	}
	if row := src.RowText(theme, width, total); row != "" {
		t.Fatalf("%s RowText past end = %q", name, row)
	}
}

func TestRowSourceSmallBlockMatchesFullRender(t *testing.T) {
	theme := DefaultTheme()
	text := "\x1b[31mred\x1b[0m prose line\n\nsecond paragraph with CJK 内容 and more words\nlast"
	width := 18
	full := rsFullPlain(text, width, rawStyler())
	src := newTextRowSource(theme, text, width, rowStyleRaw)
	if _, ok := src.(*rowsCacheSource); !ok {
		t.Fatalf("small block source = %T, want class-1 rowsCacheSource", src)
	}
	if rowSourceTooBig(src) {
		t.Fatal("small block reported tooBig")
	}
	rsAssertSlices(t, "small", src, theme, width, full)

	// Styled rows match applying the theme style to the plain reference.
	styled := newTextRowSource(theme, text, width, rowStyleAssistant)
	wantStyled := make([]string, len(full))
	for i, row := range full {
		wantStyled[i] = theme.Assistant.Render(row)
	}
	rsAssertSlices(t, "styled-small", styled, theme, width, wantStyled)

	// Empty text still renders the single empty row WrapToWidth produces.
	empty := newTextRowSource(theme, "", width, rowStyleRaw)
	if empty.TotalRows() != 1 {
		t.Fatalf("empty source TotalRows = %d, want 1", empty.TotalRows())
	}
}

func TestRowSourceTextSegmentationMatchesFullRender(t *testing.T) {
	theme := DefaultTheme()
	rsChunkBytes(t, 64)
	width := 24
	text := strings.Repeat("alpha beta gamma delta epsilon zeta eta theta\n", 40) +
		"\n\n" + strings.Repeat("界", 200) + "\n" + strings.Repeat("longline ", 120) + "\n\ntail\n"
	full := rsFullPlain(text, width, rawStyler())

	src := newChunkedTextRows(text, width, rawStyler())
	if !src.tooBig() {
		t.Fatal("chunked source reported tooBig=false")
	}
	if src.idx.chunks <= 1 {
		t.Fatalf("chunked source has %d segments, want segmentation", src.idx.chunks)
	}
	if src.idx.totalRows() != len(full) {
		t.Fatalf("index total = %d, want %d (wrappedRowCount must mirror WrapToWidth)", src.idx.totalRows(), len(full))
	}
	if got := wrappedRowCount(sanitizeTerminal(text), width); got != len(full) {
		t.Fatalf("wrappedRowCount = %d, want %d", got, len(full))
	}
	if want := rsExpectedTextChunks(sanitizeTerminal(text), width, 64); !slices.Equal(src.idx.starts, want) {
		t.Fatalf("segment boundaries = %v, want %v", src.idx.starts, want)
	}
	probe := &rowSourceProbe{}
	setRowSourceProbe(src, probe)
	rsAssertSlices(t, "segmented", src, theme, width, full)
	if probe.segmentRenders == 0 {
		t.Fatal("full render did not render any segment")
	}

	// Chunk boundaries always land on a wrapped line boundary: each segment
	// rendered alone concatenates to the whole-text wrap.
	var concat []string
	for seg := 0; seg < src.idx.chunks; seg++ {
		a, b := src.idx.segBounds(seg, src.sc)
		chunkRows := wrapPlainRows(chunkRenderText(sanitizeTerminal(text), a, b), width)
		concat = append(concat, chunkRows...)
	}
	rsAssertRows(t, "segment concatenation", concat, full)

	// A styled chunked source applies the style per row, so the segmented result
	// still equals styling the full rendering.
	styled := newChunkedTextRows(text, width, constantStyler(theme, rowStyleAssistant))
	wantStyled := make([]string, len(full))
	for i, row := range full {
		wantStyled[i] = theme.Assistant.Render(row)
	}
	rsAssertSlices(t, "segmented-styled", styled, theme, width, wantStyled)
}

func TestRowSourceTooBigDoesNotRetainRows(t *testing.T) {
	theme := DefaultTheme()
	rsChunkBytes(t, 128)
	width := 12
	// Enough rows to cross maxCachedBlockRows at this width.
	text := strings.Repeat("abcdefghijklmnop ", 3000)
	src := newTextRowSource(theme, text, width, rowStyleRaw)
	if !rowSourceTooBig(src) {
		t.Fatalf("large block source = %T tooBig=%v, want segmented class", src, rowSourceTooBig(src))
	}
	chunked, ok := src.(*chunkedTextRows)
	if !ok {
		t.Fatalf("large source = %T, want *chunkedTextRows", src)
	}
	if chunked.idx.chunks < 2 {
		t.Fatalf("chunks = %d, want > 1", chunked.idx.chunks)
	}
	// The index keeps one row count per segment, not total row strings.
	if len(chunked.idx.chunkRows) > chunked.idx.chunks || len(chunked.idx.starts) != chunked.idx.chunks+1 {
		t.Fatalf("index shape: chunkRows=%d starts=%d chunks=%d", len(chunked.idx.chunkRows), len(chunked.idx.starts), chunked.idx.chunks)
	}
	full := rsFullPlain(text, width, rawStyler())
	if src.TotalRows() != len(full) {
		t.Fatalf("TotalRows = %d, want %d", src.TotalRows(), len(full))
	}
	rsAssertSlices(t, "tooBig", src, theme, width, full)
}

func TestRowSourceStreamingGrowthKeepsTailCost(t *testing.T) {
	theme := DefaultTheme()
	rsChunkBytes(t, 64)
	width := 8
	text := "stream start " + strings.Repeat("seed ", 80) + "\n"
	src := newChunkedTextRows(text, width, rawStyler())
	probe := &rowSourceProbe{}
	src.setRowSourceProbe(probe)
	if src.idx.chunks < 3 {
		t.Fatalf("seed source has %d segments, want several", src.idx.chunks)
	}
	sealed := append([]int(nil), src.idx.starts[:src.idx.chunks-1]...)

	for step := 0; step < 25; step++ {
		delta := fmt.Sprintf("delta-%02d %s\n", step, strings.Repeat("abcdefgh ", 6))
		text += delta
		src.appendText(delta)
		full := rsFullPlain(text, width, rawStyler())
		if src.TotalRows() != len(full) {
			t.Fatalf("step %d: TotalRows = %d, want %d", step, src.TotalRows(), len(full))
		}
		if !slices.Equal(src.idx.starts[:len(sealed)], sealed) {
			t.Fatalf("step %d: append rescanned sealed segments", step)
		}
		rsAssertSlices(t, fmt.Sprintf("growth-%d", step), src, theme, width, full)

		// Reading the tail re-renders only the last open segment(s).
		probe.segmentRenders = 0
		probe.segmentAccesses = nil
		n := 4
		if n > len(full) {
			n = len(full)
		}
		got := src.Rows(theme, width, len(full)-n, len(full))
		rsAssertRows(t, "tail", got, full[len(full)-n:])
		if probe.segmentRenders > 3 {
			t.Fatalf("step %d: tail window rendered %d segments, want <= 3", step, probe.segmentRenders)
		}
	}
}

func TestRowSourceWidthChangeAndDoneFlip(t *testing.T) {
	theme := DefaultTheme()
	previous := markdownStyled
	markdownStyled = func() bool { return true }
	t.Cleanup(func() { markdownStyled = previous })

	text := "# Heading\n\n- alpha\n- beta\n\n```go\nfunc main() {}\n```\n\nclosing paragraph with enough words to wrap\n"
	widths := []int{12, 40, 23}
	seen := map[int]int{}
	for _, width := range widths {
		plain := newTextRowSource(theme, text, width, rowStyleRaw)
		full := rsFullPlain(text, width, rawStyler())
		rsAssertSlices(t, fmt.Sprintf("plain-w%d", width), plain, theme, width, full)
		seen[width] = plain.TotalRows()

		// Done flips the block to Markdown: the plain rows (literal "# Heading")
		// are replaced by the Markdown layout at the same width.
		md := newMarkdownRowSource(theme, text, width)
		mdRows := rsAll(md, theme, width)
		reference := markdownRows(text, width) // small source: one cached segment
		rsAssertRows(t, fmt.Sprintf("markdown-w%d", width), mdRows, reference)
		if rowSourceTooBig(md) {
			t.Errorf("small Markdown source at width %d was segmented", width)
		}
		if strings.Contains(strings.Join(mdRows, "\n"), "# Heading") {
			t.Errorf("width %d: Markdown did not render the heading", width)
		}
	}
	if seen[12] == seen[40] {
		t.Errorf("row count did not change between widths 12 and 40: %d", seen[12])
	}
}

// rsFenceBalanced reports whether pos is outside a fenced code block: the
// fences opened and closed within src[:pos] are balanced.
func rsFenceBalanced(src string, pos int) bool {
	inFence := false
	var fenceChar byte
	fenceLen := 0
	for start := 0; start < pos; {
		nl := strings.IndexByte(src[start:], '\n')
		lineEnd := len(src)
		next := len(src)
		if nl >= 0 {
			lineEnd = start + nl
			next = lineEnd + 1
		}
		line := src[start:lineEnd]
		lead := strings.TrimLeft(strings.TrimRight(line, " \t\r"), " ")
		indent := len(line) - len(lead)
		if !inFence {
			if indent <= 3 && (strings.HasPrefix(lead, "```") || strings.HasPrefix(lead, "~~~")) {
				ch := lead[0]
				n := 0
				for n < len(lead) && lead[n] == ch {
					n++
				}
				inFence, fenceChar, fenceLen = true, ch, n
			}
		} else if indent <= 3 && len(lead) >= fenceLen && lead[0] == fenceChar {
			rest := strings.TrimLeft(lead[fenceLen:], string(fenceChar))
			if strings.TrimSpace(rest) == "" {
				inFence = false
			}
		}
		if next <= start {
			break
		}
		start = next
	}
	return !inFence
}

// rsExpectedUnits is an independent implementation of the Markdown safe-split
// rule: byte offsets right after every blank line that is outside a fenced code
// block, always starting at 0 and ending at len(src).
func rsExpectedUnits(src string) []int {
	units := []int{0}
	inFence := false
	var fenceChar byte
	fenceLen := 0
	pos := 0
	for pos < len(src) {
		nl := strings.IndexByte(src[pos:], '\n')
		lineEnd := len(src)
		next := len(src)
		if nl >= 0 {
			lineEnd = pos + nl
			next = lineEnd + 1
		}
		line := src[pos:lineEnd]
		trimmedRight := strings.TrimRight(line, " \t\r")
		lead := strings.TrimLeft(trimmedRight, " ")
		indent := len(trimmedRight) - len(lead)
		if !inFence {
			switch {
			case indent <= 3 && (strings.HasPrefix(lead, "```") || strings.HasPrefix(lead, "~~~")):
				ch := lead[0]
				n := 0
				for n < len(lead) && lead[n] == ch {
					n++
				}
				inFence, fenceChar, fenceLen = true, ch, n
			case strings.TrimSpace(line) == "":
				units = append(units, next)
			}
		} else if indent <= 3 && len(lead) >= fenceLen && lead[0] == fenceChar {
			if strings.TrimSpace(strings.TrimLeft(lead[fenceLen:], string(fenceChar))) == "" {
				inFence = false
			}
		}
		pos = next
	}
	if units[len(units)-1] != len(src) {
		units = append(units, len(src))
	}
	return units
}

// rsExpectedSegments merges adjacent safe units greedily into segments of at
// most chunkBytes, leaving a single oversized unit as its own segment.
func rsExpectedSegments(src string, chunkBytes int) []int {
	units := rsExpectedUnits(src)
	segs := []int{0}
	segStart, lastEnd := 0, 0
	for _, end := range units[1:] {
		if end <= lastEnd {
			continue
		}
		if lastEnd > segStart && end-segStart > chunkBytes {
			segs = append(segs, lastEnd)
			segStart = lastEnd
		}
		lastEnd = end
	}
	if lastEnd > segStart || len(segs) == 1 {
		segs = append(segs, lastEnd)
	}
	return segs
}

// rsExpectedTextChunks is an independent implementation of the plain-text
// segment rule: every boundary is the first display-line closure at or after
// chunkBytes of source (or the end of the source).
func rsExpectedTextChunks(src string, width, chunkBytes int) []int {
	if src == "" {
		return []int{0, 0}
	}
	starts := []int{0}
	for pos := 0; pos < len(src); {
		end := len(src)
		i, cur, first := pos, 0, true
	scan:
		for i < len(src) {
			if src[i] == '\n' {
				i++
				if i-pos >= chunkBytes {
					end = i
					break scan
				}
				cur, first = 0, true
				continue
			}
			r, size := utf8.DecodeRuneInString(src[i:])
			if !first && cur+runeWidth(r) > width {
				if i-pos >= chunkBytes {
					end = i
					break scan
				}
				cur = 0
			}
			cur += runeWidth(r)
			first = false
			i += size
		}
		starts = append(starts, end)
		pos = end
	}
	return starts
}

func TestRowSourceMarkdownFenceSafeSegmentation(t *testing.T) {
	theme := DefaultTheme()
	rsChunkBytes(t, 96)
	width := 30
	var b strings.Builder
	b.WriteString("# Title\n\n")
	for i := 0; i < 4; i++ {
		fmt.Fprintf(&b, "Paragraph %d with some prose long enough to wrap.\n\n", i)
	}
	// A short fence stays whole inside one Markdown segment.
	b.WriteString("```\nsmall code line\n```\n\n")
	for i := 0; i < 4; i++ {
		fmt.Fprintf(&b, "After %d with more prose that also wraps at this narrow width.\n\n", i)
	}
	// A fence bigger than chunkBytes must stay whole too: it becomes one
	// oversized segment (plain fallback), never several Markdown pieces.
	b.WriteString("```\n")
	for i := 0; i < 10; i++ {
		fmt.Fprintf(&b, "long fenced body line %02d\n", i)
	}
	b.WriteString("```\n\nfinal paragraph\n")
	src := b.String()

	md := newMarkdownRowSource(theme, src, width)
	ms, ok := md.(*markdownRowSource)
	if !ok {
		t.Fatalf("large Markdown source = %T, want *markdownRowSource", md)
	}
	if !ms.tooBig() {
		t.Fatal("large Markdown source reported tooBig=false")
	}
	if len(ms.segs) < 2 {
		t.Fatalf("Markdown source has %d segments, want > 1", len(ms.segs))
	}

	// The segmentation is pinned against an independent implementation of the
	// safe-split rule, so an arbitrary (fence-unsafe) split is caught.
	wantBounds := rsExpectedSegments(src, 96)
	if len(ms.segs) != len(wantBounds)-1 {
		t.Fatalf("segments = %d, want %d", len(ms.segs), len(wantBounds)-1)
	}
	for i, seg := range ms.segs {
		if seg.start != wantBounds[i] || seg.end != wantBounds[i+1] {
			t.Fatalf("segment %d = [%d,%d), want [%d,%d)", i, seg.start, seg.end, wantBounds[i], wantBounds[i+1])
		}
	}

	plainSegs := 0
	for i, seg := range ms.segs {
		text := src[seg.start:seg.end]
		// No boundary falls inside a fenced block: the block is never split.
		if !rsFenceBalanced(src, seg.start) || !rsFenceBalanced(src, seg.end) {
			t.Errorf("segment %d [%d,%d) starts or ends inside a fenced block", i, seg.start, seg.end)
		}
		if rsFenceBalanced(src, seg.end) && !rsFenceBalanced(src, seg.start) {
			t.Errorf("segment %d opens a fence it does not close", i)
		}
		if seg.plain != nil {
			plainSegs++
			// Only an oversized single safe unit may fall back to plain text, and
			// it still contains the whole fence.
			if seg.end-seg.start <= 96 {
				t.Errorf("segment %d fell back to plain text at %d bytes, want <= 96", i, seg.end-seg.start)
			}
			if got := strings.Count(text, "```"); got != 2 {
				t.Errorf("plain fallback segment %d has %d fence lines, want the whole 2-line fence", i, got)
			}
			continue
		}
		if seg.end-seg.start > 96 {
			t.Errorf("segment %d length %d exceeds chunkBytes without a plain fallback", i, seg.end-seg.start)
		}
		if got := strings.Count(text, "```"); got != 0 && got != 2 {
			t.Errorf("Markdown segment %d has %d fence lines, want 0 or a whole 2-line fence:\n%s", i, got, text)
		}
		if seg.rows > maxCachedBlockRows {
			t.Errorf("segment %d rows = %d", i, seg.rows)
		}
	}
	if plainSegs != 1 {
		t.Errorf("oversized-fence segments = %d, want exactly 1", plainSegs)
	}
	if !strings.Contains(src[ms.segs[0].start:ms.segs[0].end], "# Title") {
		t.Errorf("first segment lost the document start")
	}

	// The canonical rendering of a large Markdown block is the concatenation of
	// each segment's markdownRows output (with the dim hint for the plain one).
	var reference []string
	for i := range ms.segs {
		seg := &ms.segs[i]
		if seg.plain != nil {
			reference = append(reference, theme.System.Render(mdPlainHint))
			reference = append(reference, seg.plain.Rows(theme, width, 0, seg.plain.TotalRows())...)
			continue
		}
		reference = append(reference, markdownRows(src[seg.start:seg.end], width)...)
	}
	rsAssertSlices(t, "markdown-segmented", md, theme, width, reference)

	// Uncached segments (the huge-block path) render only when a window
	// intersects them: a 3-row window at the top touches at most two segments.
	for i := range ms.segs {
		ms.segs[i].cached = nil
	}
	probe := &rowSourceProbe{}
	setRowSourceProbe(md, probe)
	rows := md.Rows(theme, width, 0, 3)
	rsAssertRows(t, "markdown top window", rows, reference[:3])
	if probe.markdownRenders == 0 || probe.markdownRenders > 2 {
		t.Errorf("first window rendered %d Markdown segments, want 1..2", probe.markdownRenders)
	}
	last := len(reference) - 3
	rows = md.Rows(theme, width, last, len(reference))
	rsAssertRows(t, "markdown bottom window", rows, reference[last:])
	if probe.markdownRenders > 4 {
		t.Errorf("bottom window total Markdown renders = %d, want <= 4", probe.markdownRenders)
	}
}

func TestRowSourceMarkdownOversizedSegmentFallsBackToPlain(t *testing.T) {
	theme := DefaultTheme()
	rsChunkBytes(t, 96)
	width := 40
	fence := "```\n" + strings.Repeat("func f() { println(\"inside a very long fenced block\") }\n", 30) + "```\n"
	src := "intro paragraph\n\n" + fence + "\ntail paragraph\n"

	md := newMarkdownRowSource(theme, src, width)
	ms, ok := md.(*markdownRowSource)
	if !ok {
		t.Fatalf("source = %T, want *markdownRowSource", md)
	}
	foundPlain := false
	var reference []string
	for i, seg := range ms.segs {
		if seg.plain != nil {
			foundPlain = true
			gotRows := ms.renderSegmentRange(&ms.segs[i], 0, seg.rows)
			if len(gotRows) != seg.rows {
				t.Fatalf("plain segment rows = %d, want %d", len(gotRows), seg.rows)
			}
			if gotRows[0] != theme.System.Render(mdPlainHint) {
				t.Errorf("plain fallback first row = %q, want dim hint", gotRows[0])
			}
			body := seg.plain.Rows(theme, width, 0, seg.plain.TotalRows())
			rsAssertRows(t, "plain fallback body", gotRows[1:], body)
			if len(body) == 0 || !strings.Contains(strings.Join(body, "\n"), "func f()") {
				t.Errorf("plain fallback lost the fenced content")
			}
			reference = append(reference, gotRows...)
			continue
		}
		reference = append(reference, markdownRows(src[seg.start:seg.end], width)...)
	}
	if !foundPlain {
		t.Fatal("oversized fenced segment did not fall back to plain text")
	}
	rsAssertSlices(t, "markdown-plain-fallback", md, theme, width, reference)
	// Rows inside the oversized segment still render only intersecting chunks.
	probe := &rowSourceProbe{}
	setRowSourceProbe(md, probe)
	start := ms.prefix[1] + 10
	rows := md.Rows(theme, width, start, start+2)
	rsAssertRows(t, "plain fallback window", rows, reference[start:start+2])
	if probe.segmentRenders == 0 {
		t.Fatal("window inside plain fallback rendered no chunk segment")
	}
	if probe.segmentRenders > 3 {
		t.Errorf("window inside plain fallback rendered %d segments, want <= 3", probe.segmentRenders)
	}
}

func TestRowSourceSparseChunkIndex(t *testing.T) {
	theme := DefaultTheme()
	rsChunkBytes(t, 8)
	width := 12
	line := "0123456789\n"
	text := strings.Repeat(line, 6000) // ~66 KiB, > maxRowIndexEntries segments
	src := newChunkedTextRows(text, width, rawStyler())
	if src.idx.chunks <= maxRowIndexEntries {
		t.Fatalf("chunks = %d, want > maxRowIndexEntries (%d)", src.idx.chunks, maxRowIndexEntries)
	}
	if src.idx.dense() {
		t.Fatal("huge chunk count stayed dense")
	}
	if src.idx.stride <= 1 {
		t.Fatalf("sparse stride = %d, want > 1", src.idx.stride)
	}
	// The sparse index fits its entry budget: checkpoints only, for both arrays.
	if n := len(src.idx.prefix); n > maxRowIndexEntries+1 {
		t.Errorf("sparse prefix entries = %d, want <= %d", n, maxRowIndexEntries+1)
	}
	if n := len(src.idx.starts); n > maxRowIndexEntries+1 {
		t.Errorf("sparse checkpoint starts = %d, want <= %d", n, maxRowIndexEntries+1)
	}
	if n := len(src.idx.chunkRows); n > maxRowIndexEntries+1 {
		t.Errorf("sparse chunkRows entries = %d, want <= %d", n, maxRowIndexEntries+1)
	}

	full := rsFullPlain(text, width, rawStyler())
	if src.TotalRows() != len(full) {
		t.Fatalf("sparse TotalRows = %d, want %d", src.TotalRows(), len(full))
	}
	rsAssertSlices(t, "sparse", src, theme, width, full)

	// Every row resolves through the checkpoint rescan to its exact text.
	for i := 0; i < len(full); i++ {
		if got := src.RowText(theme, width, i); got != full[i] {
			t.Fatalf("sparse RowText(%d) = %q, want %q", i, got, full[i])
		}
	}
}

// rsScriptedSource is a deterministic block source that counts Rows calls, so
// the global-range tests can prove untouched blocks are never asked to render.
type rsScriptedSource struct {
	rows  []string
	calls int
}

func (s *rsScriptedSource) TotalRows() int { return len(s.rows) }

func (s *rsScriptedSource) Rows(_ Theme, _, start, end int) []string {
	s.calls++
	if start < 0 {
		start = 0
	}
	if end > len(s.rows) {
		end = len(s.rows)
	}
	if end <= start {
		return nil
	}
	return s.rows[start:end]
}

func (s *rsScriptedSource) RowText(theme Theme, width, row int) string {
	rows := s.Rows(theme, width, row, row+1)
	if len(rows) == 0 {
		return ""
	}
	return rows[0]
}

func TestRowSourceEndHomeRandomRendersIntersectingSegments(t *testing.T) {
	theme := DefaultTheme()
	rsChunkBytes(t, 64)
	width := 6
	// A single long block whose segments each carry many rows at this narrow width.
	text := strings.Repeat("abcdefghij", 900) + "\n"
	src := newChunkedTextRows(text, width, rawStyler())
	full := rsFullPlain(text, width, rawStyler())
	if src.TotalRows() != len(full) {
		t.Fatalf("TotalRows = %d, want %d", src.TotalRows(), len(full))
	}
	if len(full) < 200 {
		t.Fatalf("fixture too small: %d rows", len(full))
	}
	probe := &rowSourceProbe{}
	setRowSourceProbe(src, probe)

	windows := []struct {
		name  string
		start int
	}{
		{"home", 0},
		{"end", len(full) - 10},
		{"middle", len(full) / 2},
		{"quarter", len(full) / 4},
	}
	for _, w := range windows {
		probe.segmentRenders = 0
		probe.segmentAccesses = nil
		got := src.Rows(theme, width, w.start, w.start+10)
		rsAssertRows(t, w.name, got, full[w.start:w.start+10])
		if probe.segmentRenders == 0 {
			t.Fatalf("%s window rendered no segment at all", w.name)
		}
		if probe.segmentRenders > 3 {
			t.Errorf("%s window rendered %d segments, want <= 3 (accesses %v)", w.name, probe.segmentRenders, probe.segmentAccesses)
		}
	}
}

func TestRowSourceGlobalRowIndexMapping(t *testing.T) {
	theme := DefaultTheme()
	const blocks = 150
	sources := make([]blockRowSource, blocks)
	idx := &rowIndex{}
	idx.setGap(1)
	idx.reset(blocks)
	var ref []string
	refBlockStart := make([]int, blocks)
	for i := 0; i < blocks; i++ {
		n := 1 + i%5
		rows := make([]string, n)
		for j := 0; j < n; j++ {
			rows[j] = fmt.Sprintf("b%03d-r%d", i, j)
		}
		sources[i] = &rsScriptedSource{rows: rows}
		idx.setBlockRows(i, n)
		refBlockStart[i] = len(ref)
		ref = append(ref, rows...)
		if i < blocks-1 {
			ref = append(ref, "") // the one-row gap between blocks
		}
	}
	if idx.total() != len(ref) {
		t.Fatalf("rowIndex total = %d, want %d", idx.total(), len(ref))
	}
	for i := 0; i < blocks; i++ {
		if got := idx.blockStart(i); got != refBlockStart[i] {
			t.Fatalf("blockStart(%d) = %d, want %d", i, got, refBlockStart[i])
		}
	}

	// Brute-force the expected mapping and check locate on every global row.
	for row, want := range ref {
		bi, local, inGap, scanned := idx.locateCounted(row)
		if want == "" {
			if !inGap {
				t.Fatalf("row %d: expected gap, got block %d local %d", row, bi, local)
			}
		} else if inGap {
			t.Fatalf("row %d: unexpected gap (block %d)", row, bi)
		} else if got := sources[bi].RowText(theme, 0, local); got != want {
			t.Fatalf("row %d: located (%d,%d) => %q, want %q", row, bi, local, got, want)
		}
		if scanned > blockPrefixStride {
			t.Fatalf("row %d: scanned %d blocks, want <= %d (one checkpoint stride)", row, scanned, blockPrefixStride)
		}
	}

	rsAssertRows(t, "global full", renderRowRange(sources, idx, theme, 0, 0, len(ref)), ref)

	// A window in the middle renders only the blocks intersecting it.
	for i := range sources {
		sources[i].(*rsScriptedSource).calls = 0
	}
	start := refBlockStart[100] + 1
	end := start + 4
	rsAssertRows(t, "global window", renderRowRange(sources, idx, theme, 0, start, end), ref[start:end])
	rendered := 0
	for i, s := range sources {
		if s.(*rsScriptedSource).calls == 0 {
			continue
		}
		rendered++
		if i < 98 || i > 103 {
			t.Errorf("block %d rendered for a window inside blocks 100..102", i)
		}
	}
	if rendered == 0 || rendered > 6 {
		t.Errorf("rendered %d blocks for a 4-row window, want only the intersecting ones", rendered)
	}

	// Random windows equal slices of the reference, and growing a block updates
	// the coordinates in place.
	rng := rand.New(rand.NewSource(11))
	for i := 0; i < 20; i++ {
		s := rng.Intn(len(ref))
		e := s + 1 + rng.Intn(30)
		if e > len(ref) {
			e = len(ref)
		}
		rsAssertRows(t, fmt.Sprintf("global random %d,%d", s, e), renderRowRange(sources, idx, theme, 0, s, e), ref[s:e])
	}
	oldBlock2 := 1 + 2%5 // 3 rows
	idx.setBlockRows(2, 9)
	if got, want := idx.total(), len(ref)+9-oldBlock2; got != want {
		t.Fatalf("after setBlockRows total = %d, want %d", got, want)
	}
	if got := idx.blockStart(3); got != refBlockStart[3]+9-oldBlock2 {
		t.Errorf("blockStart(3) after update = %d, want %d", got, refBlockStart[3]+9-oldBlock2)
	}
	// Out-of-range rows locate to -1 instead of panicking.
	if bi, _, _ := idx.locate(-1); bi != -1 {
		t.Errorf("locate(-1) block = %d, want -1", bi)
	}
	if bi, _, _ := idx.locate(idx.total()); bi != -1 {
		t.Errorf("locate(total) block = %d, want -1", bi)
	}
}

func TestRowSourceLineWindowBoundedAndFollow(t *testing.T) {
	theme := DefaultTheme()
	const blocks = 20
	sources := make([]blockRowSource, blocks)
	idx := &rowIndex{}
	idx.setGap(1)
	idx.reset(blocks)
	var ref []string
	for i := 0; i < blocks; i++ {
		n := 7
		rows := make([]string, n)
		for j := 0; j < n; j++ {
			rows[j] = fmt.Sprintf("block-%02d-row-%d", i, j)
		}
		sources[i] = &rsScriptedSource{rows: rows}
		idx.setBlockRows(i, n)
		ref = append(ref, rows...)
		if i < blocks-1 {
			ref = append(ref, "")
		}
	}
	const viewport = 8
	maxWindow := 3*viewport + 2

	checkWindow := func(label string, w *lineWindow) {
		t.Helper()
		if len(w.rows) > maxWindow {
			t.Fatalf("%s: window holds %d rows, want <= %d", label, len(w.rows), maxWindow)
		}
		if len(w.rows) >= len(ref) {
			t.Fatalf("%s: window kept the whole transcript (%d rows)", label, len(w.rows))
		}
		start := w.offset - w.margin
		if start < 0 {
			start = 0
		}
		wantEnd := w.offset + viewport
		if wantEnd > w.total {
			wantEnd = w.total
		}
		if w.rowStart > w.offset || w.rowStart+len(w.rows) < wantEnd {
			t.Fatalf("%s: window [%d,%d) does not cover viewport [%d,%d)", label, w.rowStart, w.rowStart+len(w.rows), w.offset, wantEnd)
		}
		if got := w.visibleRows(viewport); len(got) != viewport {
			t.Fatalf("%s: visibleRows = %d rows, want %d", label, len(got), viewport)
		} else {
			for i, row := range got {
				at := w.offset + i
				want := ""
				if at < len(ref) {
					want = ref[at]
				}
				if row != want {
					t.Fatalf("%s: visible row %d (global %d) = %q, want %q", label, i, at, row, want)
				}
			}
		}
		// Only blocks intersecting the window were rendered.
		for i, s := range sources {
			s := s.(*rsScriptedSource)
			if s.calls > 1 {
				t.Fatalf("%s: block %d rendered %d times in one sync", label, i, s.calls)
			}
		}
	}

	w := &lineWindow{}
	syncLineWindow(w, sources, idx, theme, 0, viewport)
	if w.total != len(ref) {
		t.Fatalf("window total = %d, want %d", w.total, len(ref))
	}
	if w.offset != 0 {
		t.Fatalf("initial offset = %d, want 0", w.offset)
	}
	checkWindow("initial", w)

	// Follow keeps the tail visible.
	w.followTail(viewport)
	if !w.follow || w.offset != len(ref)-viewport {
		t.Fatalf("followTail: follow=%v offset=%d, want true/%d", w.follow, w.offset, len(ref)-viewport)
	}
	rsResetCalls(sources)
	syncLineWindow(w, sources, idx, theme, 0, viewport)
	checkWindow("follow", w)

	// Home/PgUp/PgDn/wheel only move the offset and pause following.
	w.scrollLineHome(viewport)
	if w.offset != 0 || w.follow {
		t.Fatalf("home: offset=%d follow=%v", w.offset, w.follow)
	}
	rsResetCalls(sources)
	syncLineWindow(w, sources, idx, theme, 0, viewport)
	checkWindow("home", w)

	w.pageLineDown(viewport)
	if w.offset != viewport || w.follow {
		t.Fatalf("pageDown: offset=%d follow=%v, want %d/false", w.offset, w.follow, viewport)
	}
	rsResetCalls(sources)
	syncLineWindow(w, sources, idx, theme, 0, viewport)
	checkWindow("pageDown", w)

	w.wheelLineScroll(1, viewport)
	if w.offset != viewport+wheelRows {
		t.Fatalf("wheel down: offset=%d, want %d", w.offset, viewport+wheelRows)
	}
	rsResetCalls(sources)
	syncLineWindow(w, sources, idx, theme, 0, viewport)
	checkWindow("wheel", w)

	w.wheelLineScroll(-2, viewport)
	if want := viewport + wheelRows - 2*wheelRows; w.offset != want {
		t.Fatalf("wheel up: offset=%d, want %d", w.offset, want)
	}
	rsResetCalls(sources)
	syncLineWindow(w, sources, idx, theme, 0, viewport)
	checkWindow("wheel-up", w)

	// End jumps to the last page and re-arms following.
	w.scrollLineEnd(viewport)
	if !w.follow || w.offset != len(ref)-viewport {
		t.Fatalf("end: offset=%d follow=%v, want %d/true", w.offset, w.follow, len(ref)-viewport)
	}
	rsResetCalls(sources)
	syncLineWindow(w, sources, idx, theme, 0, viewport)
	checkWindow("end", w)
	for i, s := range sources {
		if i < blocks-3 && s.(*rsScriptedSource).calls != 0 {
			t.Fatalf("End jump rendered far block %d", i)
		}
	}

	// A growing transcript keeps the tail visible while following and leaves a
	// paused reader where they were.
	grown := append([]blockRowSource(nil), sources...)
	grownRows := make([]string, 12)
	for j := range grownRows {
		grownRows[j] = fmt.Sprintf("new-block-row-%d", j)
	}
	grown = append(grown, &rsScriptedSource{rows: grownRows})
	newTotal := idx.total() + idx.gap + len(grownRows)
	idx.setBlockRows(blocks, len(grownRows))
	if idx.total() != newTotal {
		t.Fatalf("grown total = %d, want %d", idx.total(), newTotal)
	}
	w.afterAppend(idx.total(), viewport)
	if !w.follow || w.offset != idx.total()-viewport {
		t.Fatalf("afterAppend following: offset=%d follow=%v, want %d", w.offset, w.follow, idx.total()-viewport)
	}
	w.scrollLineHome(viewport)
	idx.setBlockRows(blocks, len(grownRows))
	w.afterAppend(idx.total(), viewport)
	if w.follow || w.offset != 0 {
		t.Fatalf("afterAppend paused: offset=%d follow=%v, want 0/false", w.offset, w.follow)
	}

	// Clearing releases everything.
	w.clear()
	if w.total != 0 || w.offset != 0 || w.rows != nil || w.valid {
		t.Fatalf("clear left state: %+v", *w)
	}
}

func rsResetCalls(sources []blockRowSource) {
	for _, s := range sources {
		if sc, ok := s.(*rsScriptedSource); ok {
			sc.calls = 0
		}
	}
}

func TestRowSourceUserTurnMatchesRenderUserTurn(t *testing.T) {
	theme := DefaultTheme()
	text := "first line of the paste\n\n  indented line with CJK 内容 and more\n" + strings.Repeat("tail ", 40)
	for _, width := range []int{20, 60} {
		src := newUserTurnRowSource(theme, text, width)
		full := strings.Split(renderUserTurn(theme, text, width), "\n")
		rsAssertSlices(t, fmt.Sprintf("user-turn-w%d", width), src, theme, width, full)
	}
	// A huge paste stays segmented instead of materialising every row.
	rsChunkBytes(t, 128)
	big := strings.Repeat("pasted content line with words\n", 1400)
	src := newUserTurnRowSource(theme, big, 30)
	if !rowSourceTooBig(src) {
		t.Fatal("huge user turn was not segmented")
	}
	full := strings.Split(renderUserTurn(theme, big, 30), "\n")
	rsAssertSlices(t, "user-turn-big", src, theme, 30, full)
}

func TestRowSourceRowCacheBudget(t *testing.T) {
	theme := DefaultTheme()
	// Twelve blocks of ~1000 rows each: 12000 rows exceeds the 8192-row budget.
	blockText := func(i int) string {
		lines := make([]string, 1000)
		for line := range lines {
			lines[line] = fmt.Sprintf("block %02d line %04d", i, line)
		}
		return strings.Join(lines, "\n")
	}
	sources := make([]blockRowSource, 12)
	full := make([][]string, 12)
	for i := range sources {
		sources[i] = newTextRowSource(theme, blockText(i), 40, rowStyleRaw)
		if len(sources[i].Rows(theme, 40, 0, sources[i].TotalRows())) != 1000 {
			t.Fatalf("block %d rows = %d, want 1000", i, sources[i].TotalRows())
		}
		full[i] = rsAll(sources[i], theme, 40)
	}

	cache := map[int]cachedBlockRender{}
	// The viewport sits on block 0, so the highest block keys are farthest away.
	for i := range sources {
		rows := rsAll(sources[i], theme, 40)
		evicted := rowCacheStore(cache, i, cachedBlockRender{rev: 1, width: 40, rows: rows}, 0)
		_ = evicted
		if total := rowCacheTotal(cache); total > rowCacheBudgetRows {
			t.Fatalf("after block %d cache total = %d, want <= %d", i, total, rowCacheBudgetRows)
		}
	}
	if got := rowCacheTotal(cache); got > rowCacheBudgetRows {
		t.Fatalf("final cache total = %d, want <= %d", got, rowCacheBudgetRows)
	}
	// Farthest blocks were dropped whole and marked tooBig; nearer ones remain.
	for i := 0; i < 8; i++ {
		if rows := rowCacheBlockRows(cache, i); len(rows) != 1000 {
			t.Errorf("near block %d cache rows = %d, want 1000", i, len(rows))
		}
	}
	for i := 8; i < 12; i++ {
		e := cache[i]
		if len(e.rows) != 0 || !e.tooBig {
			t.Errorf("far block %d not evicted: rows=%d tooBig=%v", i, len(e.rows), e.tooBig)
		}
		// The evicted block re-renders correctly from its segmented source.
		rsAssertRows(t, fmt.Sprintf("re-render %d", i), sources[i].Rows(theme, 40, 0, sources[i].TotalRows()), full[i])
	}

	// An injected small budget evicts relative to the viewport key.
	rsBudgetRows(t, 2500)
	small := map[int]cachedBlockRender{}
	for i := 0; i < 5; i++ {
		rows := make([]string, 1000)
		rowCacheStore(small, i, cachedBlockRender{rev: 1, rows: rows}, 2)
	}
	if got := rowCacheTotal(small); got > 2500 {
		t.Fatalf("injected budget cache total = %d, want <= 2500", got)
	}
	if len(rowCacheBlockRows(small, 2)) != 1000 {
		t.Error("viewport block was evicted")
	}
	if len(rowCacheBlockRows(small, 4)) != 0 || len(rowCacheBlockRows(small, 0)) != 0 {
		t.Error("farthest blocks were not evicted first")
	}

	// A single block over maxCachedBlockRows is never cached as rows.
	rsBudgetRows(t, 8192)
	huge := map[int]cachedBlockRender{}
	rowCacheStore(huge, 0, cachedBlockRender{rev: 1, rows: make([]string, maxCachedBlockRows+1)}, 0)
	if len(rowCacheBlockRows(huge, 0)) != 0 || !huge[0].tooBig {
		t.Error("oversized block row array was cached")
	}
}

func TestRowSourceSmallBlockAllocationProbe(t *testing.T) {
	theme := DefaultTheme()
	text := strings.Repeat("small block line\n", 40) // well under maxCachedBlockRows
	src := newTextRowSource(theme, text, 30, rowStyleRaw)
	if rowSourceTooBig(src) {
		t.Fatal("small block was segmented")
	}
	if got := testing.AllocsPerRun(200, func() {
		_ = src.Rows(theme, 30, 5, 25)
	}); got != 0 {
		t.Errorf("small block Rows allocs = %v, want 0 (cached slice)", got)
	}
	if got := testing.AllocsPerRun(200, func() {
		_ = src.RowText(theme, 30, 7)
	}); got != 0 {
		t.Errorf("small block RowText allocs = %v, want 0", got)
	}
	// A segmented window allocates a bounded handful of slices, independent of
	// the block's size.
	rsChunkBytes(t, 256)
	big := newChunkedTextRows(strings.Repeat("segmented line of text here\n", 2000), 40, rawStyler())
	allocs := testing.AllocsPerRun(50, func() {
		_ = big.Rows(theme, 40, big.TotalRows()/2, big.TotalRows()/2+10)
	})
	if allocs > 60 {
		t.Errorf("segmented window allocs = %v, want a bounded handful", allocs)
	}
}

// rsNormalizedLines strips ANSI and trailing spaces from every line.
func rsNormalizedLines(rows []string) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = strings.TrimRight(stripANSI(row), " ")
	}
	return out
}

// rsCardInnerRows extracts the bordered card's interior rows from render()'s
// output (border columns and padding stripped).
func rsCardInnerRows(t *testing.T, rendered string) []string {
	t.Helper()
	lines := strings.Split(stripANSI(rendered), "\n")
	if len(lines) < 2 {
		t.Fatalf("rendered card has %d lines", len(lines))
	}
	inner := lines[1 : len(lines)-1]
	out := make([]string, len(inner))
	for i, ln := range inner {
		ln = strings.TrimPrefix(ln, "│")
		ln = strings.TrimSuffix(ln, "│")
		out[i] = strings.TrimRight(ln, " ")
	}
	return out
}

func TestRowSourceCardSectionsMatchRender(t *testing.T) {
	theme := DefaultTheme()
	width := 70
	inner := width - 2
	diff := "--- a/main.go\n+++ b/main.go\n@@ -1,3 +1,4 @@\n context\n-old line\n+new line\n+added\n"
	todoInput := map[string]any{"todos": []any{
		map[string]any{"content": "first task", "status": "completed"},
		map[string]any{"content": "second task", "status": "in_progress"},
		map[string]any{"content": "third task", "status": "pending"},
	}}

	markers := map[string][]string{
		"bash":              {"make test", "run the tests", "log line 1", "failure at the end"},
		"edit":              {"main.go", "updated main.go", "@@"},
		"todo":              {"first task", "second task", "third task"},
		"task":              {"audit", "line one", "indented line two", "line four", "read", "grep"},
		"task-interrupted":  {"half", "partial plain output", "second line"},
		"compaction":        {"context compacted", "summarized", "Goal", "keep this", "Progress"},
		"compaction-failed": {"context compacted", "summarizer error"},
		"unparsed":          {"args (unparsed)", "broken", "line two"},
	}
	cards := map[string]*toolCard{
		"bash": func() *toolCard {
			c := newToolCard("bash-1", "bash", map[string]any{"command": "make test", "description": "run the tests"})
			c.complete(cardWarn, parseToolResult("log line 1\nlog line 2\nfailure at the end"), "")
			return c
		}(),
		"edit": func() *toolCard {
			c := newToolCard("edit-1", "edit", map[string]any{"path": "main.go", "old_string": "old", "new_string": "new"})
			c.complete(cardSuccess, parseToolResult("updated main.go"), diff)
			return c
		}(),
		"todo": func() *toolCard {
			c := newToolCard("todo-1", "todo", todoInput)
			c.complete(cardSuccess, parseToolResult("ok"), "")
			return c
		}(),
		"task": func() *toolCard {
			c := newToolCard("task-1", "task", map[string]any{
				"description": "audit", "prompt": "line one\n  indented line two\n\nline four", "tools": []any{"read", "grep"},
			})
			c.completeText(cardSuccess, "## Report\n\n- finding one\n- finding two\n", "")
			return c
		}(),
		"task-interrupted": func() *toolCard {
			c := newToolCard("task-2", "task", map[string]any{"prompt": "partial", "description": "half"})
			c.state = cardInterrupted
			c.complete(cardInterrupted, parseToolResult("partial plain output\nsecond line"), "")
			return c
		}(),
		"compaction": func() *toolCard {
			c := newCompactionCard("c-1", compactionNote(1000, 200, 4, 1), "## Goal\n\n- keep this\n\n## Progress\n\n### Done\n- step", false)
			return c
		}(),
		"compaction-failed": func() *toolCard {
			c := newCompactionCard("c-2", compactionNote(1000, 1000, 0, 0), "summarizer error: context deadline exceeded", true)
			return c
		}(),
		"unparsed": func() *toolCard {
			return &toolCard{name: "task", rawArgs: "{\"prompt\": \"broken\nline two", state: cardRunning}
		}(),
	}

	for name, card := range cards {
		t.Run(name, func(t *testing.T) {
			src := newCardRowSource(theme, card, inner)
			got := rsAll(src, theme, inner)
			var want []string
			if card.contextText() {
				want = strings.Split(stripANSI(card.render(theme, width)), "\n")
			} else {
				want = rsCardInnerRows(t, card.render(theme, width))
			}
			rsAssertRows(t, name+" sections vs render", rsNormalizedLines(got), rsNormalizedLines(want))
			if len(got) == 0 {
				t.Fatalf("%s rendered no rows", name)
			}
			joined := strings.Join(rsNormalizedLines(got), "\n")
			for _, want := range markers[name] {
				if !strings.Contains(joined, want) {
					t.Errorf("%s sections missing %q:\n%s", name, want, joined)
				}
			}
			rsAssertSlices(t, name, src, theme, inner, got)
			// Rebuilding the row source yields the same rows (cache-key safety).
			again := rsAll(newCardRowSource(theme, card, inner), theme, inner)
			rsAssertRows(t, name+" rebuild", again, got)
		})
	}
}

func TestRowSourceCardSectionsUnboundedSegmentsLargeSections(t *testing.T) {
	theme := DefaultTheme()
	rsChunkBytes(t, 256)
	width := 60
	inner := width - 2

	bigResult := strings.Repeat("tool output line with some text\n", 300) // > maxCachedBlockRows rows at narrow width? force via rows
	card := newToolCard("big", "bash", map[string]any{"command": "cat big.log"})
	card.unbounded = true
	card.complete(cardSuccess, parseToolResult(bigResult), strings.Repeat("+added line\n", 200))

	sections := card.cardSections(theme, inner)
	probe := &rowSourceProbe{}
	src := newSectionsRowSource(sections)
	setRowSourceProbe(src, probe)

	got := rsAll(src, theme, inner)
	// 300 result lines + 200 diff lines plus the header/args rows.
	if len(got) < 500 {
		t.Fatalf("unbounded card rows = %d, want the full output (300 result + 200 diff rows)", len(got))
	}
	joined := strings.Join(rsNormalizedLines(got), "\n")
	for _, want := range []string{"tool output line with some text", "+added line"} {
		if !strings.Contains(joined, want) {
			t.Errorf("unbounded card sections missing %q", want)
		}
	}
	for _, bad := range []string{"more lines", "lines omitted", "Ctrl+O", "see /export", "…"} {
		if strings.Contains(joined, bad) {
			t.Errorf("unbounded card sections contain %q", bad)
		}
	}
	// The sliced API matches slices of the full section rendering.
	rsAssertSlices(t, "unbounded-card", src, theme, inner, got)

	// A window inside the huge body section renders only that section.
	probe.sectionRenders = 0
	probe.segmentRenders = 0
	_ = src.Rows(theme, inner, 50, 60)
	if probe.sectionRenders > 2 {
		t.Errorf("window rendered %d sections, want <= 2", probe.sectionRenders)
	}

	// An enormous unbounded response keeps only a segment index.
	rsChunkBytes(t, 128)
	big := newToolCard("huge", "read", map[string]any{"path": "huge.log"})
	big.unbounded = true
	big.complete(cardSuccess, parseToolResult(strings.Repeat("0123456789abcdef\n", 2600)), "")
	hugeSections := big.cardSections(theme, 30)
	foundSegmented := false
	for _, s := range hugeSections {
		if rowSourceTooBig(s.rows) {
			foundSegmented = true
		}
	}
	if !foundSegmented {
		t.Fatal("huge unbounded response did not use a segmented section source")
	}
}

func TestRowSourceCardSectionsTaskDispatchSegmented(t *testing.T) {
	theme := DefaultTheme()
	rsChunkBytes(t, 256)
	width := 50
	inner := width - 2
	prompt := "first prompt line\n" + strings.Repeat("prompt payload line with words\n", 2200) + "last prompt line\n"

	card := newToolCard("task-big", "task", map[string]any{
		"description": "big dispatch", "prompt": prompt, "tools": []any{"read"}, "mode": "sync",
	})
	card.unbounded = true
	card.completeText(cardSuccess, "## Result\n\nshort report\n", "")

	src := newCardRowSource(theme, card, inner)
	got := rsAll(src, theme, inner)
	joined := strings.Join(rsNormalizedLines(got), "\n")
	for _, want := range []string{
		"description: big dispatch", "prompt:", "first prompt line", "last prompt line",
		"tools:", `["read"]`, "mode: sync", "## Result", "short report",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("unbounded task sections missing %q", want)
		}
	}
	rsAssertSlices(t, "task-dispatch-segmented", src, theme, inner, got)

	// The 400-line prompt is one segmented section, not a cached row array.
	segmentedArgs := false
	for _, s := range card.cardSections(theme, inner) {
		if s.kind == cardSectionArgs && rowSourceTooBig(s.rows) {
			segmentedArgs = true
		}
	}
	if !segmentedArgs {
		t.Error("large task dispatch arguments were not segmented")
	}

	// Bounded task cards keep the 10/40 report budgets unchanged.
	bounded := newToolCard("task-bounded", "task", map[string]any{"prompt": "audit", "description": "d"})
	bounded.completeText(cardSuccess, strings.Repeat("report line\n", 100), "")
	rows := rsAll(newCardRowSource(theme, bounded, inner), theme, inner)
	joinedBounded := strings.Join(rsNormalizedLines(rows), "\n")
	if !strings.Contains(joinedBounded, "more lines") {
		t.Error("bounded task report lost its hidden-lines hint")
	}
	if !strings.Contains(joinedBounded, "report line") {
		t.Error("bounded task report lost its body")
	}
}

// TestRowSourceCardSectionBodyFieldParity ensures a task card's Markdown body
// section renders the verbatim result text (the settled-body contract) and that
// an interrupted card renders it as plain text.
func TestRowSourceCardSectionBodyFieldParity(t *testing.T) {
	theme := DefaultTheme()
	previous := markdownStyled
	markdownStyled = func() bool { return true }
	t.Cleanup(func() { markdownStyled = previous })

	result := "## Findings\n\n  indented Markdown detail\n- **complete**\n"
	card := newToolCard("parity", "task", map[string]any{"prompt": "audit", "description": "audit"})
	card.completeText(cardSuccess, result, "")
	if card.body != result {
		t.Fatalf("settled body = %q, want verbatim result", card.body)
	}
	src := newCardRowSource(theme, card, 68)
	rows := rsAll(src, theme, 68)
	if !strings.Contains(strings.Join(rows, "\n"), "Findings") {
		t.Errorf("markdown body section lost the report heading:\n%s", strings.Join(rows, "\n"))
	}

	interrupted := newToolCard("parity-int", "task", map[string]any{"prompt": "audit"})
	interrupted.state = cardInterrupted
	interrupted.unbounded = true
	interrupted.complete(interrupted.state, parseToolResult(result), "")
	plainRows := rsAll(newCardRowSource(theme, interrupted, 68), theme, 68)
	plainText := stripANSI(strings.Join(plainRows, "\n"))
	if !strings.Contains(plainText, "## Findings") {
		t.Errorf("interrupted card body was rendered as Markdown:\n%s", plainText)
	}
}
