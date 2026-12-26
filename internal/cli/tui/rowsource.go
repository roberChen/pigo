package tui

// This file implements the bounded row-source contract of the fullscreen
// inspector (spec-tui-subagent-display §8.8, Stage D2a).
//
// The inspector can show the child's whole transcript: any number of blocks,
// each potentially megabytes long. Materialising every block as a []string of
// wrapped rows would make memory O(transcript) and would re-render every block
// on every scroll. Instead every block is mapped to a blockRowSource that can
// report its row count and render only a window of its rows. Three classes
// exist, and each one is used automatically:
//
//  1. Small blocks keep their full row array (<= maxCachedBlockRows = 2048), and
//     a view's combined cache never exceeds rowCacheBudgetRows = 8192 rows.
//  2. Larger plain-text blocks (assistant prose, thinking, tool output, user
//     text, arguments, diffs) are segmented into ~renderChunkBytes (16 KiB)
//     source slices that always begin on a fresh wrapped display line. Only the
//     row count of each segment is kept; rendering a window touches only the
//     segments intersecting it, so a random jump is O(intersecting segments)
//     rather than O(block). Because each segment starts at column zero and a
//     line boundary, styling each segment's wrapped rows independently and
//     concatenating them is row-for-row identical to wrapping the whole text
//     once — the property the tests pin down.
//  3. Markdown (and tool cards) are segmented at top-level safe boundaries
//     (blank lines outside fenced code blocks) instead of at arbitrary lines, so
//     a fence or a table is never split across the boundary; a segment that is
//     still bigger than a chunk falls back to class 2 with a dim hint. A
//     toolCard exposes its content as ordered sections (cardSections) and
//     composes them through cardRowSource, which renders only the sections a
//     window intersects.
//
// rowIndex maps a global row coordinate across blocks (with the one-row gap
// between them) using a checkpoint every blockPrefixStride (64) blocks, so a
// jump costs at most 63 block lookups and never re-renders preceding blocks.
// lineWindow keeps only the rows within one viewport of its offset
// (<= 3*viewport+2 rows).
//
// A row source is an immutable snapshot for one (theme, width, content)
// tuple: the owner rebuilds it when any of those changes (the view's render
// cache key carries rev/width/done/flags for exactly this reason). Rows still
// accepts the theme and width arguments of the shared interface so every class
// is interchangeable.

import (
	"sort"
	"strings"
	"unicode/utf8"
)

// Row-source bounds and test seams (spec §8.2). renderChunkBytes and
// rowCacheBudgetRows are variables so tests can inject small values and force
// the sparse-index, segmentation and eviction paths with tiny fixtures.
const (
	// maxCachedBlockRows is the largest whole-block row array kept for one block.
	maxCachedBlockRows = 2048
	// maxRowIndexEntries bounds one block's segment index (dense segment rows,
	// or sparse checkpoints plus their cumulative row counts).
	maxRowIndexEntries = 4096
	// blockPrefixStride is how many blocks share one rowIndex prefix checkpoint.
	blockPrefixStride = 64
	// mdPlainHint marks a Markdown segment too large to render as Markdown: it
	// is shown as plain text with this dim hint on its first row.
	mdPlainHint = "（大块 Markdown 以纯文本分段显示）"
)

var (
	// renderChunkBytes is the source-byte target of one segmented row-source
	// segment (16 KiB). Tests inject a small value to force segmentation.
	renderChunkBytes = 16 << 10
	// rowCacheBudgetRows is the per-view whole-block row cache budget (8192
	// rows). Tests inject a small value to exercise farthest-first eviction.
	rowCacheBudgetRows = 8192
)

// blockRowSource is one block's row source (spec §8.8): it reports its total
// row count and renders only the rows in [start,end). TotalRows and Rows must
// agree for one (rev, width, done, ...) key; memory stays bounded.
type blockRowSource interface {
	TotalRows() int
	Rows(theme Theme, width, start, end int) []string
	RowText(theme Theme, width, row int) string
}

// rowStyle names the theme style of a row. It resolves against the Theme when
// the source is built, so callers never hand-pick lipgloss styles.
type rowStyle int

const (
	rowStyleAssistant rowStyle = iota
	rowStyleSystem
	rowStyleBody
	rowStyleError
	rowStyleWarn
	rowStyleSuccess
	rowStyleAccent
	rowStyleDiffAdd
	rowStyleDiffDel
	rowStyleDiffHunk
	rowStyleDiffCtx
	rowStyleRaw
)

// styleRow renders one plain row with the named theme style.
func styleRow(theme Theme, style rowStyle, row string) string {
	switch style {
	case rowStyleAssistant:
		return theme.Assistant.Render(row)
	case rowStyleSystem:
		return theme.System.Render(row)
	case rowStyleBody:
		return theme.ToolBody.Render(row)
	case rowStyleError:
		return theme.Error.Render(row)
	case rowStyleWarn:
		return theme.Warn.Render(row)
	case rowStyleSuccess:
		return theme.Success.Render(row)
	case rowStyleAccent:
		return theme.Accent.Render(row)
	case rowStyleDiffAdd:
		return theme.DiffAdd.Render(row)
	case rowStyleDiffDel:
		return theme.DiffDel.Render(row)
	case rowStyleDiffHunk:
		return theme.DiffHunk.Render(row)
	case rowStyleDiffCtx:
		return theme.DiffCtx.Render(row)
	default:
		return row
	}
}

// rowStyleForCardLine maps a tool card line kind onto the shared row palette.
func rowStyleForCardLine(k cardLineKind) rowStyle {
	switch k {
	case lineDim:
		return rowStyleSystem
	case lineGood:
		return rowStyleSuccess
	case lineWarn:
		return rowStyleWarn
	case lineBad:
		return rowStyleError
	case lineAccent:
		return rowStyleAccent
	case lineDiffAdd:
		return rowStyleDiffAdd
	case lineDiffDel:
		return rowStyleDiffDel
	case lineDiffHunk:
		return rowStyleDiffHunk
	case lineDiffCtx:
		return rowStyleDiffCtx
	case lineBody:
		return rowStyleBody
	default:
		return rowStyleBody
	}
}

// rowStyler turns one plain wrapped row into its final styled row.
type rowStyler func(row string) string

// constantStyler builds a row styler for one style, optionally prefixed inside
// the styled span (the shape a tool card's indented sections use).
func constantStyler(theme Theme, style rowStyle) rowStyler {
	return func(row string) string { return styleRow(theme, style, row) }
}

// prefixedStyler styles prefix+row, matching the existing card sections whose
// gutter is inside the styled span.
func prefixedStyler(theme Theme, style rowStyle, prefix string) rowStyler {
	return func(row string) string { return styleRow(theme, style, prefix+row) }
}

// rawStyler leaves rows untouched.
func rawStyler() rowStyler { return func(row string) string { return row } }

// rowSourceProbe counts rendering work for tests. Segment-access assertions use
// segmentRenders (class-2 segment renders), markdownRenders (class-3 segment
// renders) and sectionRenders (card sections rendered).
type rowSourceProbe struct {
	segmentRenders  int
	segmentAccesses []int
	markdownRenders int
	sectionRenders  int
	rowsCalls       int
	totalCalls      int
}

// probeCarrier is implemented by every source that can report work to a probe.
type probeCarrier interface {
	setRowSourceProbe(p *rowSourceProbe)
}

// setRowSourceProbe attaches p to src and every nested source it composes. It
// is a no-op for sources that cannot report (a cached small source still
// counts its Rows calls).
func setRowSourceProbe(src blockRowSource, p *rowSourceProbe) {
	if c, ok := src.(probeCarrier); ok {
		c.setRowSourceProbe(p)
	}
}

// rowSourceTooBig reports whether src uses the segmented class (it does not
// retain the block's full row array).
func rowSourceTooBig(src blockRowSource) bool {
	if t, ok := src.(interface{ tooBig() bool }); ok {
		return t.tooBig()
	}
	return false
}

// rowSourceTotalRows is a nil-safe TotalRows.
func rowSourceTotalRows(src blockRowSource) int {
	if src == nil {
		return 0
	}
	return src.TotalRows()
}

// rowSourceRowText is a nil-safe RowText.
func rowSourceRowText(src blockRowSource, theme Theme, width, row int) string {
	if src == nil {
		return ""
	}
	return src.RowText(theme, width, row)
}

// ---------------------------------------------------------------------------
// Class 1: cached small-block source
// ---------------------------------------------------------------------------

// rowsCacheSource is the class-1 source: it holds every rendered row of a
// block that fits maxCachedBlockRows.
type rowsCacheSource struct {
	rows  []string
	probe *rowSourceProbe
}

// newRowsCacheSource wraps already rendered rows.
func newRowsCacheSource(rows []string) *rowsCacheSource {
	return &rowsCacheSource{rows: rows}
}

// TotalRows returns the cached row count.
func (s *rowsCacheSource) TotalRows() int { return len(s.rows) }

// Rows returns the [start,end) slice of the cached rows. It allocates nothing
// (the slice aliases the cached array).
func (s *rowsCacheSource) Rows(_ Theme, _, start, end int) []string {
	if s.probe != nil {
		s.probe.rowsCalls++
	}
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

// RowText returns one cached row.
func (s *rowsCacheSource) RowText(theme Theme, width, row int) string {
	rows := s.Rows(theme, width, row, row+1)
	if len(rows) == 0 {
		return ""
	}
	return rows[0]
}

// tooBig reports false: every row is cached.
func (s *rowsCacheSource) tooBig() bool { return false }

func (s *rowsCacheSource) setRowSourceProbe(p *rowSourceProbe) { s.probe = p }

// ---------------------------------------------------------------------------
// Wrapping helpers that mirror WrapToWidth exactly
// ---------------------------------------------------------------------------

// effectiveWrapWidth clamps a wrap width the way the greedy wrapper treats it.
func effectiveWrapWidth(width int) int {
	if width < 1 {
		return 1
	}
	return width
}

// wrappedRowCount returns how many rows strings.Split(WrapToWidth(src,width),
// "\n") would produce, without allocating the wrapped string. src must already
// be sanitized. It replicates WrapToWidth's greedy wrapLine rule: a newline is
// inserted before a rune that would overflow the current display line, except
// for the first rune of a source line, which is always written.
func wrappedRowCount(src string, width int) int {
	width = effectiveWrapWidth(width)
	rows := strings.Count(src, "\n") + 1
	cur := 0
	first := true
	for _, r := range src {
		if r == '\n' {
			cur = 0
			first = true
			continue
		}
		rw := runeWidth(r)
		if !first && cur+rw > width {
			rows++
			cur = 0
		}
		cur += rw
		first = false
	}
	return rows
}

// wrapPlainRows wraps already-sanitized text exactly like WrapToWidth and
// splits the result into rows.
func wrapPlainRows(src string, width int) []string {
	width = effectiveWrapWidth(width)
	return strings.Split(WrapToWidth(src, width), "\n")
}

// styleRows applies style to every row.
func styleRows(rows []string, style rowStyler) []string {
	if style == nil {
		return rows
	}
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = style(row)
	}
	return out
}

// wrapStyledRows wraps text and styles each row independently; styling per row
// (rather than the joined block) is what keeps the styled rows identical when a
// block is later segmented and rendered segment by segment.
func wrapStyledRows(src string, width int, style rowStyler) []string {
	return styleRows(wrapPlainRows(src, width), style)
}

// ---------------------------------------------------------------------------
// Class 2: segmented plain-text source
// ---------------------------------------------------------------------------

// textScanner is the shared segmentation state of one text source: the
// sanitized source, its wrap width and the chunk target. boundary and rows
// reproduce the segmentation and row count of any segment from its byte start,
// which is what lets a sparse chunk index recompute a segment without keeping
// every boundary.
type textScanner struct {
	src        string
	width      int
	chunkBytes int
}

// newTextScanner normalizes the scanner bounds.
func newTextScanner(src string, width, chunkBytes int) textScanner {
	if width < 1 {
		width = 1
	}
	if chunkBytes < 1 {
		chunkBytes = 1
	}
	return textScanner{src: src, width: width, chunkBytes: chunkBytes}
}

// chunkRenderText returns the text a segment renders: src[start:end], minus the
// single trailing newline that only served as the line boundary (the next
// segment starts fresh on a new display line, and keeping the newline would add
// a spurious empty row). The final segment keeps its trailing newline so the
// whole-block rendering keeps the empty tail row WrapToWidth would produce.
func chunkRenderText(src string, start, end int) string {
	if start < 0 {
		start = 0
	}
	if end > len(src) {
		end = len(src)
	}
	if end <= start {
		return ""
	}
	if end < len(src) && src[end-1] == '\n' {
		end--
	}
	return src[start:end]
}

// boundary returns the byte offset where the segment starting at start ends:
// the first display-line closure after at least chunkBytes of source, or the
// end of the source. Each segment therefore starts at column zero on a fresh
// display line, so wrapping it in isolation yields the same rows the whole-text
// wrap does for that range.
func (s textScanner) boundary(start int) int {
	if start >= len(s.src) {
		return len(s.src)
	}
	i := start
	cur := 0
	first := true
	for i < len(s.src) {
		if s.src[i] == '\n' {
			i++
			cur = 0
			first = true
			if i-start >= s.chunkBytes {
				return i
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(s.src[i:])
		if r == utf8.RuneError && size == 1 {
			size = 1
		}
		rw := runeWidth(r)
		if !first && cur+rw > s.width {
			// The display line closes just before byte i.
			if i-start >= s.chunkBytes {
				return i
			}
			cur = 0
		}
		cur += rw
		first = false
		i += size
	}
	return len(s.src)
}

// rows returns the number of rows the segment [start,end) renders to.
func (s textScanner) rows(start, end int) int {
	return wrappedRowCount(chunkRenderText(s.src, start, end), s.width)
}

// textChunkBounds returns the segment boundaries of src (len = chunks+1). An
// empty source yields one zero-length segment so it still reports the single
// empty row WrapToWidth produces.
func textChunkBounds(src string, width, chunkBytes int) []int {
	if len(src) == 0 {
		return []int{0, 0}
	}
	sc := newTextScanner(src, width, chunkBytes)
	starts := []int{0}
	pos := 0
	for pos < len(src) {
		next := sc.boundary(pos)
		if next <= pos {
			next = len(src)
		}
		starts = append(starts, next)
		pos = next
	}
	return starts
}

// segScanner is the scanning surface a chunkIndex needs to recompute segments
// that a sparse index does not store.
type segScanner interface {
	boundary(start int) int
	rows(start, end int) int
}

// chunkIndex is the sparse segment index of one large block (spec §8.2): it
// maps a row offset to a segment and keeps the metadata bounded by
// maxRowIndexEntries.
//
// When dense (stride == 1) starts holds every segment boundary and chunkRows
// holds each segment's row count, with prefix holding the cumulative row count
// (len = chunks+1). When sparse (segments > maxRowIndexEntries) stride doubles
// until the checkpoint count fits: starts holds only each checkpoint segment's
// byte start, prefix holds the cumulative rows before it (len = checkpoints+1)
// and chunkRows aliases the same cumulative values, so locating a row rescans
// at most stride segments of the source.
type chunkIndex struct {
	chunkRows []int
	prefix    []int
	stride    int
	chunks    int
	starts    []int
}

// buildChunkIndex builds a dense or sparse index from the dense boundaries and
// per-segment row counts.
func buildChunkIndex(starts []int, counts []int, maxEntries int) chunkIndex {
	chunks := len(starts) - 1
	if chunks < 0 {
		chunks = 0
	}
	if maxEntries < 2 {
		maxEntries = 2
	}
	if chunks <= maxEntries {
		idx := chunkIndex{stride: 1, chunks: chunks}
		idx.starts = make([]int, chunks+1)
		copy(idx.starts, starts[:chunks+1])
		idx.chunkRows = make([]int, chunks)
		copy(idx.chunkRows, counts[:chunks])
		idx.prefix = make([]int, chunks+1)
		for i := 0; i < chunks; i++ {
			idx.prefix[i+1] = idx.prefix[i] + idx.chunkRows[i]
		}
		return idx
	}
	// Sparse: double the checkpoint stride until both arrays fit the budget.
	stride := 2
	for (chunks+stride-1)/stride+1 > maxEntries {
		stride *= 2
	}
	numCP := (chunks + stride - 1) / stride
	idx := chunkIndex{stride: stride, chunks: chunks}
	idx.starts = make([]int, numCP)
	idx.prefix = make([]int, numCP+1)
	acc := 0
	for i := 0; i < chunks; i++ {
		if i%stride == 0 {
			j := i / stride
			idx.starts[j] = starts[i]
			idx.prefix[j] = acc
		}
		acc += counts[i]
	}
	idx.prefix[numCP] = acc
	// Sparse chunkRows carries only the checkpoint cumulative values.
	idx.chunkRows = idx.prefix
	return idx
}

// dense reports whether per-segment counts are stored.
func (c *chunkIndex) dense() bool { return c.stride <= 1 }

// totalRows returns the indexed total.
func (c *chunkIndex) totalRows() int {
	if len(c.prefix) == 0 {
		return 0
	}
	return c.prefix[len(c.prefix)-1]
}

// segBounds returns the byte range of one segment.
func (c *chunkIndex) segBounds(seg int, sc segScanner) (int, int) {
	if seg < 0 {
		seg = 0
	}
	if c.dense() {
		if seg+1 >= len(c.starts) {
			return 0, 0
		}
		return c.starts[seg], c.starts[seg+1]
	}
	j := seg / c.stride
	if j >= len(c.starts) {
		return 0, 0
	}
	pos := c.starts[j]
	for i := j * c.stride; i < seg; i++ {
		pos = sc.boundary(pos)
	}
	return pos, sc.boundary(pos)
}

// segRows returns one segment's row count.
func (c *chunkIndex) segRows(seg int, sc segScanner) int {
	if c.dense() {
		if seg < 0 || seg >= len(c.chunkRows) {
			return 0
		}
		return c.chunkRows[seg]
	}
	a, b := c.segBounds(seg, sc)
	return sc.rows(a, b)
}

// locate maps a global row to its segment and the row's offset within it.
func (c *chunkIndex) locate(row int, sc segScanner) (seg, local int) {
	if c.chunks <= 0 || len(c.prefix) == 0 {
		return 0, 0
	}
	if row < 0 {
		row = 0
	}
	total := c.totalRows()
	if row >= total {
		row = total - 1
	}
	if row < 0 {
		return 0, 0
	}
	if c.dense() {
		lo, hi := 0, c.chunks-1
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if c.prefix[mid] <= row {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		return lo, row - c.prefix[lo]
	}
	numCP := len(c.prefix) - 1
	lo, hi := 0, numCP-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if c.prefix[mid] <= row {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	j := lo
	acc := c.prefix[j]
	pos := c.starts[j]
	for i := j * c.stride; i < c.chunks; i++ {
		next := sc.boundary(pos)
		rows := sc.rows(pos, next)
		if row < acc+rows {
			return i, row - acc
		}
		acc += rows
		pos = next
		if acc > row {
			break
		}
	}
	return c.chunks - 1, 0
}

// chunkedTextRows is the class-2 source: it keeps the source text and a
// segment row-count index, never the rendered rows.
type chunkedTextRows struct {
	sc    textScanner
	style rowStyler
	idx   chunkIndex
	probe *rowSourceProbe
}

// newChunkedTextRows segments src (which is sanitized here) and builds the row
// index. It is used both directly for large plain blocks and as the plain
// fallback of an oversized Markdown segment.
func newChunkedTextRows(src string, width int, style rowStyler) *chunkedTextRows {
	src = sanitizeTerminal(src)
	chunkBytes := renderChunkBytes
	if chunkBytes < 1 {
		chunkBytes = 1
	}
	c := &chunkedTextRows{sc: newTextScanner(src, width, chunkBytes), style: style}
	c.build()
	return c
}

// build computes the dense segment boundaries and row counts and then compacts
// them into the (possibly sparse) chunkIndex.
func (c *chunkedTextRows) build() {
	starts := textChunkBounds(c.sc.src, c.sc.width, c.sc.chunkBytes)
	counts := make([]int, len(starts)-1)
	for i := range counts {
		counts[i] = c.sc.rows(starts[i], starts[i+1])
	}
	c.idx = buildChunkIndex(starts, counts, maxRowIndexEntries)
}

// appendText grows the source by appending suffix and rescans only the last
// (open) segment, keeping every sealed segment's boundaries and row counts.
// That is what makes a streaming block cheap to extend: a delta touches the
// tail (~renderChunkBytes) instead of the whole block. A sparse index (only
// reachable with a tiny injected renderChunkBytes, since a production block is
// capped at viewMaxBlockBytes = 8 MiB, i.e. at most 512 dense segments) or a
// suffix whose sanitizing interacted with the existing text falls back to a
// full rebuild.
func (c *chunkedTextRows) appendText(suffix string) {
	if suffix == "" {
		return
	}
	grown := sanitizeTerminal(c.sc.src + suffix)
	if !strings.HasPrefix(grown, c.sc.src) {
		c.sc.src = grown
		c.build()
		return
	}
	if c.sc.src == grown {
		return
	}
	if !c.idx.dense() || c.idx.chunks == 0 {
		c.sc.src = grown
		c.build()
		return
	}
	c.sc.src = grown
	sealed := c.idx.chunks - 1
	starts := make([]int, 0, c.idx.chunks+4)
	counts := make([]int, 0, c.idx.chunks+4)
	starts = append(starts, c.idx.starts[:sealed+1]...)
	counts = append(counts, c.idx.chunkRows[:sealed]...)
	pos := starts[sealed]
	for pos < len(grown) {
		next := c.sc.boundary(pos)
		if next <= pos {
			next = len(grown)
		}
		starts = append(starts, next)
		counts = append(counts, c.sc.rows(pos, next))
		pos = next
	}
	if len(starts) == 1 {
		starts = append(starts, len(grown))
		counts = append(counts, c.sc.rows(starts[0], starts[1]))
	}
	c.idx = buildChunkIndex(starts, counts, maxRowIndexEntries)
}

// TotalRows returns the block's total row count.
func (c *chunkedTextRows) TotalRows() int {
	if c.probe != nil {
		c.probe.totalCalls++
	}
	return c.idx.totalRows()
}

// tooBig reports true: the full row array is not retained.
func (c *chunkedTextRows) tooBig() bool { return true }

func (c *chunkedTextRows) setRowSourceProbe(p *rowSourceProbe) { c.probe = p }

// renderSegment wraps and styles one segment, reporting the render to the probe.
func (c *chunkedTextRows) renderSegment(seg int) []string {
	a, b := c.idx.segBounds(seg, c.sc)
	rows := wrapPlainRows(chunkRenderText(c.sc.src, a, b), c.sc.width)
	if c.style != nil {
		rows = styleRows(rows, c.style)
	}
	if c.probe != nil {
		c.probe.segmentRenders++
		c.probe.segmentAccesses = append(c.probe.segmentAccesses, seg)
	}
	return rows
}

// Rows renders only the segments intersecting [start,end).
func (c *chunkedTextRows) Rows(_ Theme, _, start, end int) []string {
	if c.probe != nil {
		c.probe.rowsCalls++
	}
	total := c.idx.totalRows()
	if start < 0 {
		start = 0
	}
	if end > total {
		end = total
	}
	if end <= start {
		return nil
	}
	out := make([]string, 0, end-start)
	seg, local := c.idx.locate(start, c.sc)
	row := start
	for row < end && seg < c.idx.chunks {
		segRows := c.idx.segRows(seg, c.sc)
		if local >= segRows {
			seg++
			local = 0
			continue
		}
		take := segRows - local
		if take > end-row {
			take = end - row
		}
		rows := c.renderSegment(seg)
		hi := local + take
		if hi > len(rows) {
			hi = len(rows)
		}
		if local < hi {
			out = append(out, rows[local:hi]...)
		}
		row += take
		seg++
		local = 0
	}
	return out
}

// RowText returns one row.
func (c *chunkedTextRows) RowText(theme Theme, width, row int) string {
	rows := c.Rows(theme, width, row, row+1)
	if len(rows) == 0 {
		return ""
	}
	return rows[0]
}

// ---------------------------------------------------------------------------
// Class 3: Markdown source with fence-safe segmentation
// ---------------------------------------------------------------------------

// markdownUnitBounds returns the byte offsets at which a top-level safe
// Markdown split may occur: right after a blank line that is outside a fenced
// code block. bounds always starts at 0 and ends at len(src).
func markdownUnitBounds(src string) []int {
	bounds := []int{0}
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
				inFence = true
				fenceChar = ch
				fenceLen = n
			case strings.TrimSpace(line) == "":
				bounds = append(bounds, next)
			}
		} else if indent <= 3 && len(lead) >= fenceLen && lead[0] == fenceChar {
			same := true
			for i := 0; i < fenceLen; i++ {
				if lead[i] != fenceChar {
					same = false
					break
				}
			}
			rest := strings.TrimLeft(lead[fenceLen:], string(fenceChar))
			if same && strings.TrimSpace(rest) == "" {
				inFence = false
			}
		}
		pos = next
	}
	if bounds[len(bounds)-1] != len(src) {
		bounds = append(bounds, len(src))
	}
	return bounds
}

// markdownSegmentBounds greedily merges adjacent safe units into segments of at
// most chunkBytes. A single safe unit larger than chunkBytes (a giant fenced
// block or one huge table) becomes its own oversized segment.
func markdownSegmentBounds(src string, chunkBytes int) []int {
	if chunkBytes < 1 {
		chunkBytes = 1
	}
	bounds := markdownUnitBounds(src)
	segs := []int{0}
	segStart := 0
	lastEnd := 0
	for i := 1; i < len(bounds); i++ {
		end := bounds[i]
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

// markdownSegment is one segment of a large Markdown block.
type markdownSegment struct {
	start  int
	end    int
	rows   int
	cached []string         // materialised rows for a small Markdown segment
	plain  *chunkedTextRows // class-2 fallback for an oversized segment
}

// markdownRowSource is the class-3 Markdown source. The canonical rendering of
// a large Markdown block is the concatenation of each segment's markdownRows
// output (spec §8.8); a source that fits renderChunkBytes is a single cached
// segment rendered once.
type markdownRowSource struct {
	theme      Theme
	src        string
	width      int
	chunkBytes int
	segs       []markdownSegment
	prefix     []int
	total      int
	probe      *rowSourceProbe
}

// newMarkdownRowSource builds the canonical Markdown row source for src at
// width. A source that fits one chunk and maxCachedBlockRows becomes a class-1
// cached source rendered exactly as the main transcript renders it.
func newMarkdownRowSource(theme Theme, src string, width int) blockRowSource {
	width = effectiveWrapWidth(width)
	chunkBytes := renderChunkBytes
	if chunkBytes < 1 {
		chunkBytes = 1
	}
	if len(src) <= chunkBytes {
		rows := markdownRows(src, width)
		if len(rows) <= maxCachedBlockRows {
			return &rowsCacheSource{rows: rows}
		}
	}
	m := &markdownRowSource{theme: theme, src: src, width: width, chunkBytes: chunkBytes}
	m.build()
	return m
}

// build segments src, counting each segment's rows (rendering Markdown once per
// segment) and keeping only the counts plus small cached rows.
func (m *markdownRowSource) build() {
	bounds := markdownSegmentBounds(m.src, m.chunkBytes)
	m.segs = make([]markdownSegment, 0, len(bounds)-1)
	for i := 0; i+1 < len(bounds); i++ {
		seg := markdownSegment{start: bounds[i], end: bounds[i+1]}
		text := m.src[seg.start:seg.end]
		if len(text) > m.chunkBytes {
			seg.plain = newChunkedTextRows(text, m.width, constantStyler(m.theme, rowStyleAssistant))
			seg.rows = seg.plain.TotalRows() + 1 // the dim hint row
		} else {
			rows := markdownRows(text, m.width)
			seg.rows = len(rows)
			if seg.rows <= maxCachedBlockRows {
				seg.cached = rows
			}
		}
		m.segs = append(m.segs, seg)
	}
	m.prefix = make([]int, len(m.segs)+1)
	for i, seg := range m.segs {
		m.prefix[i+1] = m.prefix[i] + seg.rows
	}
	m.total = m.prefix[len(m.segs)]
}

// TotalRows returns the indexed total.
func (m *markdownRowSource) TotalRows() int {
	if m.probe != nil {
		m.probe.totalCalls++
	}
	return m.total
}

// tooBig reports true: large Markdown never keeps a whole-block row array.
func (m *markdownRowSource) tooBig() bool { return true }

func (m *markdownRowSource) setRowSourceProbe(p *rowSourceProbe) {
	m.probe = p
	for i := range m.segs {
		if m.segs[i].plain != nil {
			m.segs[i].plain.setRowSourceProbe(p)
		}
	}
}

// renderSegmentRange renders [local, local+count) rows of one segment.
func (m *markdownRowSource) renderSegmentRange(seg *markdownSegment, local, count int) []string {
	if count <= 0 {
		return nil
	}
	if seg.plain != nil {
		out := make([]string, 0, count)
		if local == 0 {
			out = append(out, m.theme.System.Render(mdPlainHint))
			local = 1
			count--
			if count <= 0 {
				return out
			}
		}
		rows := seg.plain.Rows(m.theme, m.width, local-1, local-1+count)
		return append(out, rows...)
	}
	rows := seg.cached
	if rows == nil {
		rows = markdownRows(m.src[seg.start:seg.end], m.width)
		if m.probe != nil {
			m.probe.markdownRenders++
		}
	}
	hi := local + count
	if hi > len(rows) {
		hi = len(rows)
	}
	if local >= hi {
		return nil
	}
	return rows[local:hi]
}

// Rows renders only the segments intersecting [start,end).
func (m *markdownRowSource) Rows(_ Theme, _, start, end int) []string {
	if m.probe != nil {
		m.probe.rowsCalls++
	}
	if start < 0 {
		start = 0
	}
	if end > m.total {
		end = m.total
	}
	if end <= start {
		return nil
	}
	out := make([]string, 0, end-start)
	seg := sort.Search(len(m.segs), func(i int) bool { return m.prefix[i+1] > start })
	row := start
	for row < end && seg < len(m.segs) {
		s := &m.segs[seg]
		if s.rows <= 0 {
			seg++
			continue
		}
		local := row - m.prefix[seg]
		if local < 0 {
			local = 0
		}
		take := s.rows - local
		if take > end-row {
			take = end - row
		}
		rows := m.renderSegmentRange(s, local, take)
		out = append(out, rows...)
		row += take
		seg++
	}
	return out
}

// RowText returns one row.
func (m *markdownRowSource) RowText(theme Theme, width, row int) string {
	rows := m.Rows(theme, width, row, row+1)
	if len(rows) == 0 {
		return ""
	}
	return rows[0]
}

// ---------------------------------------------------------------------------
// Composite helpers
// ---------------------------------------------------------------------------

// prefixRowSource prepends a fixed string to every row of an inner source
// without changing its row count. The prefix sits outside the row's own style,
// matching the "  " indent of Markdown card bodies.
type prefixRowSource struct {
	inner  blockRowSource
	prefix string
}

// newPrefixRowSource wraps inner.
func newPrefixRowSource(inner blockRowSource, prefix string) *prefixRowSource {
	return &prefixRowSource{inner: inner, prefix: prefix}
}

// TotalRows delegates to the inner source.
func (p *prefixRowSource) TotalRows() int { return p.inner.TotalRows() }

// Rows prefixes the inner rows.
func (p *prefixRowSource) Rows(theme Theme, width, start, end int) []string {
	rows := p.inner.Rows(theme, width, start, end)
	if p.prefix == "" {
		return rows
	}
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = p.prefix + row
	}
	return out
}

// RowText returns one prefixed row.
func (p *prefixRowSource) RowText(theme Theme, width, row int) string {
	return p.prefix + p.inner.RowText(theme, width, row)
}

// tooBig reports whether the inner source is segmented.
func (p *prefixRowSource) tooBig() bool { return rowSourceTooBig(p.inner) }

func (p *prefixRowSource) setRowSourceProbe(probe *rowSourceProbe) {
	setRowSourceProbe(p.inner, probe)
}

// hangingPrefixRowSource gives an inner unstyled source a hanging indent: row 0
// is prefixed with first and every later row with cont (the shape an expanded
// argument value uses, where continuation rows line up under the value column).
// style, when non-nil, is applied after prefixing so the gutter shares the
// value's style.
type hangingPrefixRowSource struct {
	inner blockRowSource
	first string
	cont  string
	style rowStyler
}

// newHangingPrefixRowSource wraps inner with a first-row prefix and a
// continuation prefix.
func newHangingPrefixRowSource(inner blockRowSource, first, cont string, style rowStyler) *hangingPrefixRowSource {
	return &hangingPrefixRowSource{inner: inner, first: first, cont: cont, style: style}
}

// TotalRows delegates to the inner source.
func (h *hangingPrefixRowSource) TotalRows() int { return h.inner.TotalRows() }

// Rows prefixes and styles the inner rows.
func (h *hangingPrefixRowSource) Rows(theme Theme, width, start, end int) []string {
	rows := h.inner.Rows(theme, width, start, end)
	if len(rows) == 0 {
		return nil
	}
	out := make([]string, len(rows))
	for i, row := range rows {
		prefix := h.cont
		if start+i == 0 {
			prefix = h.first
		}
		out[i] = prefix + row
	}
	if h.style != nil {
		out = styleRows(out, h.style)
	}
	return out
}

// RowText returns one prefixed and styled row.
func (h *hangingPrefixRowSource) RowText(theme Theme, width, row int) string {
	rows := h.Rows(theme, width, row, row+1)
	if len(rows) == 0 {
		return ""
	}
	return rows[0]
}

// tooBig reports whether the inner source is segmented.
func (h *hangingPrefixRowSource) tooBig() bool { return rowSourceTooBig(h.inner) }

func (h *hangingPrefixRowSource) setRowSourceProbe(p *rowSourceProbe) {
	setRowSourceProbe(h.inner, p)
}

// newTextRowSource builds a plain-text row source: class 1 (cached rows) while
// the block renders to at most maxCachedBlockRows rows, otherwise class 2 (a
// renderChunkBytes segment index that retains no rows).
func newTextRowSource(theme Theme, text string, width int, style rowStyle) blockRowSource {
	return newStyledTextRowSource(theme, text, width, constantStyler(theme, style))
}

// newStyledTextRowSource is newTextRowSource with an arbitrary row styler (a
// per-line palette such as diffs or todos, or an indented gutter).
func newStyledTextRowSource(theme Theme, text string, width int, style rowStyler) blockRowSource {
	width = effectiveWrapWidth(width)
	src := sanitizeTerminal(text)
	if wrappedRowCount(src, width) <= maxCachedBlockRows {
		return &rowsCacheSource{rows: wrapStyledRows(src, width, style)}
	}
	chunkBytes := renderChunkBytes
	if chunkBytes < 1 {
		chunkBytes = 1
	}
	c := &chunkedTextRows{sc: newTextScanner(src, width, chunkBytes), style: style}
	c.build()
	return c
}

// newPrefixedTextRowSource builds a plain-text source whose rows are
// style(prefix+row); wrapWidth applies to the source text before the gutter so
// continuation rows line up under the prefix (the shape the task dispatch and
// thinking blocks use).
func newPrefixedTextRowSource(theme Theme, text string, wrapWidth int, style rowStyle, prefix string) blockRowSource {
	return newStyledTextRowSource(theme, text, wrapWidth, prefixedStyler(theme, style, prefix))
}

// newUserTurnRowSource renders a user block exactly like renderUserTurn (a "▌
// you" gutter row, then one bar-prefixed styled row per wrapped line) while
// keeping long pastes segmented.
func newUserTurnRowSource(theme Theme, text string, width int) blockRowSource {
	bar := theme.User.Render("▌")
	header := bar + " " + theme.Accent.Render("you")
	inner := width - 2
	if inner < 1 {
		inner = 1
	}
	body := newStyledTextRowSource(theme, strings.TrimRight(text, "\n"), inner,
		func(row string) string { return bar + " " + theme.User.Render(row) })
	return newSectionsRowSource([]cardSection{
		{name: "user-header", kind: cardSectionHeader, rows: newRowsCacheSource([]string{header})},
		{name: "user-body", kind: cardSectionBody, rows: body},
	})
}

// ---------------------------------------------------------------------------
// Global row coordinates: rowIndex
// ---------------------------------------------------------------------------

// rowIndex is the view-level global row coordinate (spec §8.2/§8.8): each
// block's own row count plus gap rows between consecutive blocks, with one
// prefix checkpoint every blockPrefixStride (64) blocks. Mapping a global row
// therefore rescans at most 63 block counts, and a jump to End/Home never
// re-renders a preceding block.
type rowIndex struct {
	blockRows []int // own rows of each block (no gap), aligned with view.order
	prefix    []int // checkpoint at each blockPrefixStride blocks, plus a sentinel total
	gap       int   // rows between consecutive blocks (0 or 1)
	totalRows int
	valid     bool
}

// setGap sets the number of blank rows between consecutive blocks and
// invalidates the prefix checkpoints.
func (r *rowIndex) setGap(gap int) {
	if gap < 0 {
		gap = 0
	}
	if r.gap == gap && r.valid {
		return
	}
	r.gap = gap
	r.valid = false
}

// reset resizes the index to n zero-row blocks, keeping the gap setting.
func (r *rowIndex) reset(n int) {
	if n < 0 {
		n = 0
	}
	r.blockRows = make([]int, n)
	r.prefix = nil
	r.totalRows = 0
	r.valid = false
}

// ensure rebuilds the checkpoints if they are stale.
func (r *rowIndex) ensure() {
	if !r.valid {
		r.rebuild()
	}
}

// rebuild recomputes every checkpoint and the total in O(blocks).
func (r *rowIndex) rebuild() {
	n := len(r.blockRows)
	r.prefix = make([]int, 0, n/blockPrefixStride+2)
	acc := 0
	for i := 0; i < n; i++ {
		if i%blockPrefixStride == 0 {
			r.prefix = append(r.prefix, acc)
		}
		acc += r.blockRows[i]
		if i < n-1 {
			acc += r.gap
		}
	}
	r.prefix = append(r.prefix, acc)
	r.totalRows = acc
	r.valid = true
}

// len reports the number of indexed blocks.
func (r *rowIndex) len() int { return len(r.blockRows) }

// setBlockRows records one block's own row count, growing the index as needed
// and shifting the affected checkpoints by the delta (O(blocks/64)).
func (r *rowIndex) setBlockRows(i, rows int) {
	if i < 0 {
		return
	}
	if rows < 0 {
		rows = 0
	}
	if i >= len(r.blockRows) {
		grown := make([]int, i+1)
		copy(grown, r.blockRows)
		r.blockRows = grown
		r.blockRows[i] = rows
		r.valid = false
		r.rebuild()
		return
	}
	old := r.blockRows[i]
	if old == rows && r.valid {
		return
	}
	r.blockRows[i] = rows
	if !r.valid || len(r.prefix) == 0 {
		r.rebuild()
		return
	}
	delta := rows - old
	for j := i/blockPrefixStride + 1; j < len(r.prefix); j++ {
		r.prefix[j] += delta
	}
	r.totalRows += delta
}

// total returns the global row count of every block plus the gaps between them.
func (r *rowIndex) total() int {
	r.ensure()
	return r.totalRows
}

// blockStart returns the global row on which block i begins. For i >= len it
// points just past the last block's trailing gap row.
func (r *rowIndex) blockStart(i int) int {
	r.ensure()
	n := len(r.blockRows)
	if n == 0 || i <= 0 {
		return 0
	}
	if i >= n {
		return r.totalRows + r.gap
	}
	j := i / blockPrefixStride
	if j >= len(r.prefix) {
		return r.totalRows
	}
	acc := r.prefix[j]
	for k := j * blockPrefixStride; k < i; k++ {
		acc += r.blockRows[k]
		if k < n-1 {
			acc += r.gap
		}
	}
	return acc
}

// locate maps a global row to (blockIdx, localRow); inGap is true when the row
// is one of the blank gap rows after blockIdx. A row outside [0,total) returns
// blockIdx -1.
func (r *rowIndex) locate(row int) (blockIdx, local int, inGap bool) {
	blockIdx, local, inGap, _ = r.locateCounted(row)
	return
}

// locateCounted is locate plus the number of block entries scanned, which the
// tests use to prove the checkpoint stride bounds lookup work.
func (r *rowIndex) locateCounted(row int) (blockIdx, local int, inGap bool, scanned int) {
	r.ensure()
	n := len(r.blockRows)
	if n == 0 || row < 0 || row >= r.totalRows {
		return -1, 0, false, 0
	}
	lo, hi := 0, len(r.prefix)-2
	if hi < 0 {
		hi = 0
	}
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if r.prefix[mid] <= row {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	acc := r.prefix[lo]
	for i := lo * blockPrefixStride; i < n; i++ {
		scanned++
		if row < acc+r.blockRows[i] {
			return i, row - acc, false, scanned
		}
		acc += r.blockRows[i]
		if i < n-1 {
			if row < acc+r.gap {
				return i, row - acc, true, scanned
			}
			acc += r.gap
		}
	}
	return -1, 0, false, scanned
}

// renderRowRange renders the global rows [start,end) from the per-block
// sources, touching only the blocks intersecting the range (located through the
// row index) and, inside each block, only the intersecting segments. Gap rows
// between blocks render as empty rows so global coordinates stay stable.
func renderRowRange(sources []blockRowSource, idx *rowIndex, theme Theme, width, start, end int) []string {
	if idx == nil || len(sources) == 0 || end <= start {
		return nil
	}
	total := idx.total()
	if total <= 0 {
		return nil
	}
	if start < 0 {
		start = 0
	}
	if end > total {
		end = total
	}
	if end <= start {
		return nil
	}
	out := make([]string, 0, end-start)
	row := start
	for row < end {
		bi, local, inGap := idx.locate(row)
		if bi < 0 || bi >= len(sources) {
			// Nothing more to map: pad so the coordinate range stays whole.
			out = append(out, "")
			row++
			continue
		}
		if inGap {
			next := idx.blockStart(bi + 1)
			n := next - row
			if n < 1 {
				n = 1
			}
			if n > end-row {
				n = end - row
			}
			for i := 0; i < n; i++ {
				out = append(out, "")
			}
			row += n
			continue
		}
		src := sources[bi]
		rows := src.TotalRows()
		if local >= rows {
			// Degenerate zero-row block: jump past it.
			next := idx.blockStart(bi + 1)
			if next <= row {
				next = row + 1
			}
			if next > end {
				next = end
			}
			for row < next {
				out = append(out, "")
				row++
			}
			continue
		}
		take := rows - local
		if take > end-row {
			take = end - row
		}
		got := src.Rows(theme, width, local, local+take)
		out = append(out, got...)
		row += take
		if len(got) < take {
			for i := len(got); i < take; i++ {
				out = append(out, "")
			}
		}
	}
	if len(out) > end-start {
		out = out[:end-start]
	}
	return out
}

// ---------------------------------------------------------------------------
// Tool card sections (class 3, sectioned)
// ---------------------------------------------------------------------------

// cardSectionKind names a section's role inside a tool card.
type cardSectionKind int

const (
	cardSectionHeader cardSectionKind = iota
	cardSectionArgs
	cardSectionBody
	cardSectionDiff
	cardSectionTodo
	cardSectionView
	cardSectionFooter
)

// cardSection is one ordered slice of a tool card's rows (spec §8.8): a name, a
// kind and an independently bounded row source.
type cardSection struct {
	name string
	kind cardSectionKind
	rows blockRowSource
}

// cardRowSource composes a tool card's sections behind one blockRowSource. It
// keeps the section prefix sums, so Rows renders only the sections (and, inside
// them, only the segments) intersecting the requested window.
type cardRowSource struct {
	sections []cardSection
	prefix   []int
	total    int
	probe    *rowSourceProbe
}

// newSectionsRowSource builds a row source over ordered sections. Empty
// sections (nil or zero-row) are kept out of the prefix math but not dropped
// from sections so indexes remain stable.
func newSectionsRowSource(sections []cardSection) *cardRowSource {
	c := &cardRowSource{sections: sections}
	c.rebuild()
	return c
}

// rebuild computes the section prefix sums.
func (c *cardRowSource) rebuild() {
	c.prefix = make([]int, len(c.sections)+1)
	for i, s := range c.sections {
		n := 0
		if s.rows != nil {
			n = s.rows.TotalRows()
		}
		c.prefix[i+1] = c.prefix[i] + n
	}
	c.total = c.prefix[len(c.sections)]
}

// TotalRows returns the summed section rows.
func (c *cardRowSource) TotalRows() int {
	if c.probe != nil {
		c.probe.totalCalls++
	}
	return c.total
}

// tooBig reports true when any section uses the segmented class.
func (c *cardRowSource) tooBig() bool {
	for _, s := range c.sections {
		if rowSourceTooBig(s.rows) {
			return true
		}
	}
	return false
}

func (c *cardRowSource) setRowSourceProbe(p *rowSourceProbe) {
	c.probe = p
	for _, s := range c.sections {
		setRowSourceProbe(s.rows, p)
	}
}

// Rows renders only the sections intersecting [start,end).
func (c *cardRowSource) Rows(theme Theme, width, start, end int) []string {
	if c.probe != nil {
		c.probe.rowsCalls++
	}
	if start < 0 {
		start = 0
	}
	if end > c.total {
		end = c.total
	}
	if end <= start {
		return nil
	}
	out := make([]string, 0, end-start)
	sec := sort.Search(len(c.sections), func(i int) bool { return c.prefix[i+1] > start })
	row := start
	for row < end && sec < len(c.sections) {
		s := c.sections[sec]
		secRows := c.prefix[sec+1] - c.prefix[sec]
		if secRows <= 0 || s.rows == nil {
			sec++
			continue
		}
		local := row - c.prefix[sec]
		if local < 0 {
			local = 0
		}
		take := secRows - local
		if take > end-row {
			take = end - row
		}
		if c.probe != nil {
			c.probe.sectionRenders++
		}
		got := s.rows.Rows(theme, width, local, local+take)
		out = append(out, got...)
		row += take
		if len(got) < take {
			for i := len(got); i < take; i++ {
				out = append(out, "")
			}
		}
		sec++
	}
	if len(out) > end-start {
		out = out[:end-start]
	}
	return out
}

// RowText returns one row.
func (c *cardRowSource) RowText(theme Theme, width, row int) string {
	rows := c.Rows(theme, width, row, row+1)
	if len(rows) == 0 {
		return ""
	}
	return rows[0]
}

// ---------------------------------------------------------------------------
// Per-view row cache budget (cachedBlockRender)
// ---------------------------------------------------------------------------

// cachedBlockRender is one view's cached render of a block (spec §8.2). rows is
// populated only while the whole block fits maxCachedBlockRows and the view's
// rowCacheBudgetRows; otherwise tooBig marks that the block is rendered through
// its segmented source.
type cachedBlockRender struct {
	rev, width int
	done       bool
	more       bool
	omitted    bool
	liveCapped bool
	childDone  bool
	rows       []string
	tooBig     bool
}

// rowCacheTotal returns the rows held by a whole-block row cache.
func rowCacheTotal(cache map[int]cachedBlockRender) int {
	total := 0
	for _, e := range cache {
		total += len(e.rows)
	}
	return total
}

// rowCacheEvict drops whole-block row arrays farthest from viewportKey until
// the cache holds at most budget rows. Those blocks fall back to their
// segmented source (tooBig), which re-renders them on demand. It returns the
// number of rows released.
func rowCacheEvict(cache map[int]cachedBlockRender, viewportKey, budget int) int {
	if budget < 0 {
		budget = 0
	}
	total := rowCacheTotal(cache)
	evicted := 0
	for total > budget {
		farKey := -1
		farDist := -1
		farRows := 0
		for k, e := range cache {
			n := len(e.rows)
			if n == 0 {
				continue
			}
			dist := k - viewportKey
			if dist < 0 {
				dist = -dist
			}
			if dist > farDist || (dist == farDist && (n > farRows || (n == farRows && k > farKey))) {
				farKey, farDist, farRows = k, dist, n
			}
		}
		if farKey < 0 {
			break
		}
		e := cache[farKey]
		evicted += len(e.rows)
		total -= len(e.rows)
		e.rows = nil
		e.tooBig = true
		cache[farKey] = e
	}
	return evicted
}

// rowCacheStore installs one block's render into the cache, enforcing the
// per-block bound (a row array longer than maxCachedBlockRows is dropped and
// marked tooBig) and the per-view budget (rowCacheBudgetRows, evicting whole
// blocks farthest from viewportKey). It returns the number of rows evicted
// (including rows dropped from the incoming entry).
func rowCacheStore(cache map[int]cachedBlockRender, key int, entry cachedBlockRender, viewportKey int) int {
	if cache == nil {
		return 0
	}
	evicted := 0
	if len(entry.rows) > maxCachedBlockRows {
		evicted += len(entry.rows)
		entry.rows = nil
		entry.tooBig = true
	}
	if old, ok := cache[key]; ok {
		evicted += len(old.rows)
	}
	cache[key] = entry
	evicted += rowCacheEvict(cache, viewportKey, rowCacheBudgetRows)
	return evicted
}

// rowCacheBlockRows returns the rows cached for one block (nil when the block
// is not cached or fell back to its segmented source).
func rowCacheBlockRows(cache map[int]cachedBlockRender, key int) []string {
	e, ok := cache[key]
	if !ok {
		return nil
	}
	return e.rows
}

// ---------------------------------------------------------------------------
// lineWindow: bounded inspector viewport
// ---------------------------------------------------------------------------

// The inspector fields of lineWindow live in lines.go alongside the transcript
// fields so the type stays one declaration. These helpers implement the
// bounded fullscreen viewport of spec §8.8: offset is the top global row,
// rows holds only [offset-margin, offset+viewport+margin) (margin = viewport,
// so at most 3*viewport+2 rows), and every scroll key only moves offset before
// syncLineWindow refills the window from the intersecting blocks.

// clear resets the window completely (used when leaving fullscreen or switching
// target).
func (w *lineWindow) clear() { *w = lineWindow{} }

// maxLineOffset is the largest top row that still fills the viewport.
func (w *lineWindow) maxLineOffset(viewport int) int {
	if viewport < 1 {
		viewport = 1
	}
	if max := w.total - viewport; max > 0 {
		return max
	}
	return 0
}

// clampLineOffset clamps offset into [0, max(0,total-1)] (spec §8.8).
func (w *lineWindow) clampLineOffset(viewport int) {
	if w.total <= 0 {
		w.offset = 0
		return
	}
	if w.offset < 0 {
		w.offset = 0
	}
	if w.offset > w.total-1 {
		w.offset = w.total - 1
	}
}

// setTotal updates the global row count and viewport, re-clamps the offset and
// invalidates the cached rows so the next sync refills them.
func (w *lineWindow) setTotal(total, viewport int) {
	if viewport < 1 {
		viewport = 1
	}
	if total < 0 {
		total = 0
	}
	if w.total != total || w.margin != viewport {
		w.valid = false
	}
	w.total = total
	w.margin = viewport
	w.viewport = viewport
	w.clampLineOffset(viewport)
}

// followTail scrolls to the bottom and arms tail-following.
func (w *lineWindow) followTail(viewport int) {
	w.follow = true
	w.offset = w.maxLineOffset(viewport)
	w.valid = false
}

// afterAppend re-anchors the window after the content grew: following keeps the
// tail visible, a paused reader stays where they were (clamped).
func (w *lineWindow) afterAppend(total, viewport int) {
	w.setTotal(total, viewport)
	if w.follow {
		w.offset = w.maxLineOffset(viewport)
	}
	w.valid = false
}

// scrollGlobalRows moves the offset by delta rows (positive scrolls down) and
// pauses tail-following, per spec §8.8. Landing on the tail re-arms it: "End 或
// 滚到底 → follow=true", the same rule the main transcript applies with
// follow = AtBottom() after a scroll.
func (w *lineWindow) scrollGlobalRows(delta, viewport int) {
	if viewport < 1 {
		viewport = 1
	}
	w.offset += delta
	w.clampLineOffset(viewport)
	w.follow = w.offset >= w.maxLineOffset(viewport)
	w.valid = false
}

// scrollLineHome jumps to the first row.
func (w *lineWindow) scrollLineHome(viewport int) { w.scrollGlobalRows(-w.total, viewport) }

// scrollLineEnd jumps to the last page and resumes tail-following.
func (w *lineWindow) scrollLineEnd(viewport int) {
	w.follow = true
	w.offset = w.maxLineOffset(viewport)
	w.valid = false
}

// pageLineUp scrolls up one viewport.
func (w *lineWindow) pageLineUp(viewport int) { w.scrollGlobalRows(-viewport, viewport) }

// pageLineDown scrolls down one viewport.
func (w *lineWindow) pageLineDown(viewport int) { w.scrollGlobalRows(viewport, viewport) }

// wheelLineScroll applies n mouse-wheel notches (positive = down), reusing the
// shared wheelRows step of the transcript viewport.
func (w *lineWindow) wheelLineScroll(notches, viewport int) {
	if notches == 0 {
		return
	}
	w.scrollGlobalRows(notches*wheelRows, viewport)
}

// windowRange returns the global row range [start,end) the window caches for
// its current offset: the viewport plus one viewport of margin on each side,
// bounded by total and by 3*viewport+2 rows.
func (w *lineWindow) windowRange(viewport int) (start, end int) {
	if viewport < 1 {
		viewport = 1
	}
	if w.total <= 0 {
		return 0, 0
	}
	w.clampLineOffset(viewport)
	margin := w.margin
	if margin < 0 {
		margin = viewport
	}
	maxWin := 3*viewport + 2
	start = w.offset - margin
	if start < 0 {
		start = 0
	}
	end = w.offset + viewport + margin
	if end > w.total {
		end = w.total
	}
	if end-start > maxWin {
		end = start + maxWin
		if end > w.total {
			end = w.total
		}
		if end < w.offset+viewport {
			end = w.offset + viewport
			if end > w.total {
				end = w.total
			}
			start = end - maxWin
			if start < 0 {
				start = 0
			}
		}
	}
	return start, end
}

// setWindowRows stores freshly rendered rows covering [start, ...).
func (w *lineWindow) setWindowRows(rows []string, start int) {
	w.rows = rows
	w.rowStart = start
	w.valid = true
}

// visibleRows returns exactly viewport rows for painting: the rows covering
// [offset, offset+viewport) padded with empty strings past the end.
func (w *lineWindow) visibleRows(viewport int) []string {
	if viewport < 1 {
		return nil
	}
	out := make([]string, viewport)
	for i := 0; i < viewport; i++ {
		out[i] = w.rowAt(i, viewport)
	}
	return out
}

// rowAt returns the i-th visible row ("" when out of range or not synced).
func (w *lineWindow) rowAt(i, viewport int) string {
	if !w.valid || viewport < 1 {
		return ""
	}
	idx := w.offset - w.rowStart + i
	if idx < 0 || idx >= len(w.rows) {
		return ""
	}
	return w.rows[idx]
}

// syncLineWindow refills the window from the intersecting blocks: it clamps the
// offset against the row index total, computes the bounded global range and
// renders only that range (each block rendering only its intersecting
// segments). It returns the rendered rows.
func syncLineWindow(w *lineWindow, sources []blockRowSource, idx *rowIndex, theme Theme, width, viewport int) []string {
	if viewport < 1 {
		viewport = 1
	}
	total := 0
	if idx != nil {
		total = idx.total()
	}
	w.setTotal(total, viewport)
	start, end := w.windowRange(viewport)
	rows := renderRowRange(sources, idx, theme, width, start, end)
	w.setWindowRows(rows, start)
	return rows
}
