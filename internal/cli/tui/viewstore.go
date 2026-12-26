package tui

// This file implements the sub-agent transcript body storage and merge
// primitives (spec-tui-subagent-display §8.2/§8.3/§6.5/§8.8, Stage D2a).
//
// A sub-agent's transcript can be far larger than the terminal: a child that
// greps a large tree or writes a long report streams megabytes of text. The TUI
// therefore never keeps a view's block bodies in memory without a bound. A
// viewStore gives each viewed target a hard RAM budget (viewMemoryBudget = 8
// MiB) plus a local temporary-file spill area capped at viewSpoolQuota = 32 MiB
// of *physical* file size. When the resident bodies exceed the RAM budget the
// least recently used block is appended to the temp file as one JSON line and
// dropped from memory; Get reads it back on demand.
//
// The file is append-only, so replacing a block or spilling it again leaves a
// dead record behind. Dead bytes are tracked (DiskBytes() == liveBytes +
// deadBytes, which is the physical file size the quota and viewsMaxDisk bound)
// and reclaimed by compact(), which rewrites only the live records into a new
// temp file after closing the handle, atomically renames it into place and
// reopens it (Windows cannot rename over an open file). Re-spilling a block
// whose content has not changed (same rev and field lengths) reuses its
// existing record and produces no dead bytes at all, so scrolling back and
// forth over an unchanged transcript never grows the file.
//
// Every method is called from the TUI's single Update goroutine. tea.Cmd
// closures never touch a viewStore (spec §8.8); an async index command receives
// immutable string-header aliases copied out by Get instead.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
)

// Storage budgets and bounds (spec §8.2). These are the single package-level
// declarations of the viewStore constants; Stage D2b's inspector wiring reads
// them rather than declaring a second set.
const (
	// viewMemoryBudget is the resident body budget of one view store (8 MiB).
	viewMemoryBudget = 8 << 20
	// viewSpoolQuota is the physical temp-file quota of one view store (32 MiB).
	viewSpoolQuota = 32 << 20
	// viewMaxBlockBytes is the largest single block body the store will keep
	// (8 MiB). A bigger block is replaced locally by an honest omitted
	// placeholder; the server's own flags are never altered.
	viewMaxBlockBytes = 8 << 20
	// viewsMaxDisk bounds the summed physical spool size of every view store
	// (4 committed views + at most 1 global pending store, 160 MiB).
	viewsMaxDisk = 5 * viewSpoolQuota
	// viewOmittedReason is the local placeholder reason used when a block body
	// cannot be stored within viewMaxBlockBytes or the spool quota.
	viewOmittedReason = "查看器内存/磁盘预算超限"
	// viewSpoolDeadFloor is the minimum dead-byte level that triggers a
	// compaction (the other trigger is deadBytes > spoolQuota/4).
	viewSpoolDeadFloor = 64 << 10
)

// viewBlockMeta is the metadata of one stored block (spec §8.2). `flags` keeps
// the authoritative block flags/metadata the server sent, with the four body
// fields emptied and their Present flags cleared, so metadata-only walks (the
// row-count index, knownVersions) never read or retain a body.
type viewBlockMeta struct {
	seq           int
	rev           uint64
	flags         agentcore.SubAgentTranscriptBlock
	byteLen       int
	textLen       int
	argsLen       int
	resultLen     int
	diffLen       int
	bodyValid     bool
	omitted       bool
	omittedReason string
}

// storedBlock is one block's metadata plus the location of its body: resident
// in RAM (body != nil) and/or in the temp file at off/size. A size > 0 means a
// live record exists in the file, so DiskBytes counts it even while the body is
// also resident after a Get (that is what lets re-spilling reuse the record).
type storedBlock struct {
	meta       viewBlockMeta
	body       *agentcore.SubAgentTranscriptBlock
	off        int64
	size       int
	lastUse    uint64
	spilledRev uint64
}

// storeProbe is the optional test probe of a viewStore. Production stores carry
// a nil probe.
type storeProbe struct {
	sets, gets, spills, compactions int
	peakMem, peakDisk               int
	spillBytes                      int
	indexAliasBytes                 int
}

// viewStore is the block-body storage of one transcript view (committed or
// pending). See the file comment for the budget and compaction contract.
type viewStore struct {
	dir        string
	memBudget  int
	spoolQuota int
	entries    map[int]*storedBlock
	order      []int // ascending seq
	memBytes   int
	file       *os.File
	path       string // current temp file path (replaced by compact)
	viewDir    string // per-store temp directory removed by Close
	liveBytes  int    // bytes of live records (the sum of storedBlock.size)
	deadBytes  int    // bytes of superseded records still in the file
	useSeq     uint64
	probe      *storeProbe
	closed     bool
}

// viewSpoolRecord is one JSON line in a view store's temp file. The four body
// fields are the only content kept; metadata lives in viewBlockMeta. Seq and
// Rev let a readback detect a stale or corrupt record instead of returning
// another block's text.
type viewSpoolRecord struct {
	Seq    int    `json:"s"`
	Rev    uint64 `json:"r"`
	Text   string `json:"t,omitempty"`
	Args   string `json:"a,omitempty"`
	Result string `json:"r2,omitempty"`
	Diff   string `json:"d,omitempty"`
}

// newViewStore builds a store for one view. dir is the parent temp directory
// ("" selects os.TempDir(); tests inject t.TempDir()); memBudget/spoolQuota are
// test seams (<= 0 selects viewMemoryBudget/viewSpoolQuota). No file is created
// until the first spill.
func newViewStore(dir string, memBudget, spoolQuota int) *viewStore {
	if dir == "" {
		dir = os.TempDir()
	}
	if memBudget <= 0 {
		memBudget = viewMemoryBudget
	}
	if spoolQuota <= 0 {
		spoolQuota = viewSpoolQuota
	}
	return &viewStore{
		dir:        dir,
		memBudget:  memBudget,
		spoolQuota: spoolQuota,
		entries:    make(map[int]*storedBlock),
	}
}

// metaFlags returns b with the four body fields emptied and their Present flags
// cleared, which is what viewBlockMeta.flags stores.
func metaFlags(b agentcore.SubAgentTranscriptBlock) agentcore.SubAgentTranscriptBlock {
	b.Text, b.Args, b.Result, b.Diff = "", "", "", ""
	b.TextPresent, b.ArgsPresent, b.ResultPresent, b.DiffPresent = false, false, false, false
	return b
}

// bodyFields returns a block carrying only the four body fields.
func bodyFields(b agentcore.SubAgentTranscriptBlock) agentcore.SubAgentTranscriptBlock {
	return agentcore.SubAgentTranscriptBlock{Text: b.Text, Args: b.Args, Result: b.Result, Diff: b.Diff}
}

// blockMeta derives the stored metadata of b with the local budget rules
// applied: a body larger than viewMaxBlockBytes is replaced by a local omitted
// placeholder (bodyValid=false, reason set) while the server's own flags stay
// untouched in flags.
func blockMeta(b agentcore.SubAgentTranscriptBlock) viewBlockMeta {
	meta := viewBlockMeta{
		seq:       b.Seq,
		rev:       b.Rev,
		flags:     metaFlags(b),
		textLen:   len(b.Text),
		argsLen:   len(b.Args),
		resultLen: len(b.Result),
		diffLen:   len(b.Diff),
		bodyValid: true,
	}
	meta.byteLen = meta.textLen + meta.argsLen + meta.resultLen + meta.diffLen
	if meta.byteLen > viewMaxBlockBytes {
		meta.omitted = true
		meta.bodyValid = false
		meta.omittedReason = viewOmittedReason
	}
	return meta
}

// Len reports the number of blocks in the store.
func (s *viewStore) Len() int { return len(s.entries) }

// MemBytes reports the bytes of block bodies currently resident in RAM. It
// stays within memBudget except while a single block is being read back for
// rendering (spec §8.2).
func (s *viewStore) MemBytes() int { return s.memBytes }

// DiskBytes reports the physical temp-file size: liveBytes + deadBytes. It is
// the quantity the spool quota and viewsMaxDisk bound, and it is 0 after Close.
func (s *viewStore) DiskBytes() int { return s.liveBytes + s.deadBytes }

// LiveBytes reports the bytes of records still referenced by a stored block.
func (s *viewStore) LiveBytes() int { return s.liveBytes }

// DeadBytes reports the bytes of superseded records waiting for compaction.
func (s *viewStore) DeadBytes() int { return s.deadBytes }

// SeqOrder returns the stored block seqs in ascending order. The returned slice
// is a copy so a caller can iterate while the store is mutated.
func (s *viewStore) SeqOrder() []int {
	if len(s.order) == 0 {
		return nil
	}
	out := make([]int, len(s.order))
	copy(out, s.order)
	return out
}

// Meta returns a block's metadata without reading or retaining its body.
func (s *viewStore) Meta(seq int) (viewBlockMeta, bool) {
	e, ok := s.entries[seq]
	if !ok {
		return viewBlockMeta{}, false
	}
	return e.meta, true
}

// Iterate calls fn for every block's metadata in seq order.
func (s *viewStore) Iterate(fn func(meta viewBlockMeta)) {
	if fn == nil {
		return
	}
	for _, seq := range s.order {
		if e := s.entries[seq]; e != nil {
			fn(e.meta)
		}
	}
}

// omittedBlock builds the local honest placeholder for an omitted block: the
// server's own flags are preserved, and a local omission adds Omitted=true with
// the local reason (never overwriting a server-supplied omission reason).
func (s *viewStore) omittedBlock(e *storedBlock) agentcore.SubAgentTranscriptBlock {
	out := e.meta.flags
	out.Seq = e.meta.seq
	out.Rev = e.meta.rev
	if !out.Omitted {
		out.Omitted = true
		out.OmittedReason = e.meta.omittedReason
	}
	return out
}

// recordBytes encodes b as one temp-file JSON line.
func recordBytes(seq int, rev uint64, b agentcore.SubAgentTranscriptBlock) ([]byte, error) {
	raw, err := json.Marshal(viewSpoolRecord{Seq: seq, Rev: rev, Text: b.Text, Args: b.Args, Result: b.Result, Diff: b.Diff})
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// Set writes or replaces one block's body. Replacing an entry whose old record
// is on disk marks that record dead. After writing, the resident bodies are
// spilled back to memBudget.
func (s *viewStore) Set(b agentcore.SubAgentTranscriptBlock) {
	if s.closed {
		return
	}
	if s.entries == nil {
		s.entries = make(map[int]*storedBlock)
	}
	if s.probe != nil {
		s.probe.sets++
	}
	meta := blockMeta(b)
	if old, ok := s.entries[b.Seq]; ok {
		s.dropEntry(old)
	} else {
		idx := sort.SearchInts(s.order, b.Seq)
		s.order = append(s.order, 0)
		copy(s.order[idx+1:], s.order[idx:])
		s.order[idx] = b.Seq
	}
	e := &storedBlock{meta: meta}
	if !meta.omitted {
		body := bodyFields(b)
		e.body = &body
		s.memBytes += meta.byteLen
	}
	s.useSeq++
	e.lastUse = s.useSeq
	s.entries[b.Seq] = e
	s.notePeak()
	if s.memBytes > s.memBudget {
		s.SpillUntil(s.memBudget)
	}
}

// dropEntry releases an entry's resident body and marks its disk record dead.
func (s *viewStore) dropEntry(e *storedBlock) {
	if e.body != nil {
		s.memBytes -= e.meta.byteLen
		e.body = nil
	}
	if e.size > 0 {
		s.liveBytes -= e.size
		s.deadBytes += e.size
		e.size = 0
		e.off = 0
	}
}

// markOmitted replaces an entry's body with a local omitted placeholder. It
// never alters the server's own flags (stored separately in meta.flags).
func (s *viewStore) markOmitted(e *storedBlock, reason string) {
	if e.body != nil {
		s.memBytes -= e.meta.byteLen
		e.body = nil
	}
	if e.size > 0 {
		s.liveBytes -= e.size
		s.deadBytes += e.size
		e.size = 0
		e.off = 0
	}
	e.meta.omitted = true
	e.meta.bodyValid = false
	if e.meta.omittedReason == "" {
		e.meta.omittedReason = reason
	}
}

// Get returns a block. A resident block is returned directly; a spilled one is
// read back from the temp file and placed in RAM, spilling other blocks first so
// the resident budget holds. A locally omitted block yields its honest
// placeholder with Omitted=true.
func (s *viewStore) Get(seq int) (agentcore.SubAgentTranscriptBlock, bool) {
	e, ok := s.entries[seq]
	if !ok {
		return agentcore.SubAgentTranscriptBlock{}, false
	}
	s.useSeq++
	e.lastUse = s.useSeq
	if s.probe != nil {
		s.probe.gets++
	}
	if e.meta.omitted {
		return s.omittedBlock(e), true
	}
	if e.body == nil && e.size > 0 {
		body, err := s.readRecord(e)
		if err != nil {
			s.markOmitted(e, viewOmittedReason)
			return s.omittedBlock(e), true
		}
		// Make room for the readback by spilling the least recently used other
		// blocks; the block being read is never its own victim.
		if s.memBytes > s.memBudget-e.meta.byteLen {
			s.spillUntilExcept(s.memBudget-e.meta.byteLen, e)
		}
		b := body
		e.body = &b
		s.memBytes += e.meta.byteLen
	}
	out := e.meta.flags
	out.Seq = e.meta.seq
	out.Rev = e.meta.rev
	if e.body != nil {
		out.Text, out.Args, out.Result, out.Diff = e.body.Text, e.body.Args, e.body.Result, e.body.Diff
	}
	s.notePeak()
	return out, true
}

// readRecord reads and validates one spilled record.
func (s *viewStore) readRecord(e *storedBlock) (agentcore.SubAgentTranscriptBlock, error) {
	if s.file == nil {
		return agentcore.SubAgentTranscriptBlock{}, errors.New("viewstore: spool file closed")
	}
	buf := make([]byte, e.size)
	if _, err := s.file.ReadAt(buf, e.off); err != nil {
		return agentcore.SubAgentTranscriptBlock{}, err
	}
	var rec viewSpoolRecord
	if err := json.Unmarshal(bytesTrimNewline(buf), &rec); err != nil {
		return agentcore.SubAgentTranscriptBlock{}, err
	}
	if rec.Seq != e.meta.seq || rec.Rev != e.meta.rev {
		return agentcore.SubAgentTranscriptBlock{}, fmt.Errorf("viewstore: stale record for seq %d", e.meta.seq)
	}
	body := agentcore.SubAgentTranscriptBlock{Text: rec.Text, Args: rec.Args, Result: rec.Result, Diff: rec.Diff}
	if len(body.Text) != e.meta.textLen || len(body.Args) != e.meta.argsLen ||
		len(body.Result) != e.meta.resultLen || len(body.Diff) != e.meta.diffLen {
		return agentcore.SubAgentTranscriptBlock{}, errors.New("viewstore: record length mismatch")
	}
	return body, nil
}

// bytesTrimNewline drops the single trailing newline recordBytes appends.
func bytesTrimNewline(b []byte) []byte {
	if n := len(b); n > 0 && b[n-1] == '\n' {
		return b[:n-1]
	}
	return b
}

// SpillUntil spills resident bodies, oldest use first, until memBytes <= budget
// or no block can be spilled.
func (s *viewStore) SpillUntil(budget int) { s.spillUntilExcept(budget, nil) }

// spillUntilExcept is SpillUntil with one entry exempt (the block currently
// being read back).
func (s *viewStore) spillUntilExcept(budget int, keep *storedBlock) {
	for s.memBytes > budget {
		var victim *storedBlock
		for _, seq := range s.order {
			e := s.entries[seq]
			if e == nil || e == keep || e.body == nil || e.meta.byteLen == 0 {
				continue
			}
			if victim == nil || e.lastUse < victim.lastUse {
				victim = e
			}
		}
		if victim == nil {
			return
		}
		s.spillEntry(victim)
	}
}

// deadLimit is the dead-byte level above which a new record triggers a
// compaction. It scales with the quota so small test quotas stay meaningful.
func (s *viewStore) deadLimit() int {
	limit := s.spoolQuota / 4
	if limit < viewSpoolDeadFloor {
		limit = viewSpoolDeadFloor
	}
	return limit
}

// spillEntry appends one resident block's body to the temp file and releases
// the RAM copy. An unchanged block whose record is still live reuses that
// record and appends nothing, so it produces no dead bytes.
func (s *viewStore) spillEntry(e *storedBlock) {
	if e.body == nil {
		return
	}
	n := e.meta.byteLen
	if e.size > 0 && e.spilledRev == e.meta.rev &&
		len(e.body.Text) == e.meta.textLen && len(e.body.Args) == e.meta.argsLen &&
		len(e.body.Result) == e.meta.resultLen && len(e.body.Diff) == e.meta.diffLen {
		// Content unchanged since the record was written: keep the record.
		e.body = nil
		s.memBytes -= n
		return
	}
	if err := s.ensureFile(); err != nil {
		s.markOmitted(e, viewOmittedReason)
		return
	}
	rec, err := recordBytes(e.meta.seq, e.meta.rev, *e.body)
	if err != nil {
		s.markOmitted(e, viewOmittedReason)
		return
	}
	// The superseded record (if any) becomes dead before the compaction
	// decision, so compaction can actually reclaim it and make room.
	if e.size > 0 {
		s.liveBytes -= e.size
		s.deadBytes += e.size
		e.size = 0
		e.off = 0
	}
	newSize := len(rec)
	if s.needsCompact(newSize) {
		if cerr := s.compact(); cerr != nil {
			s.markOmitted(e, viewOmittedReason)
			return
		}
	}
	if s.liveBytes+newSize > s.spoolQuota {
		// Even after compaction the live bodies plus this record do not fit:
		// keep an honest placeholder instead of exceeding the quota.
		s.markOmitted(e, viewOmittedReason)
		return
	}
	off := int64(s.liveBytes + s.deadBytes)
	if _, werr := s.file.WriteAt(rec, off); werr != nil {
		s.markOmitted(e, viewOmittedReason)
		return
	}
	e.off = off
	e.size = newSize
	e.spilledRev = e.meta.rev
	e.body = nil
	s.memBytes -= n
	s.liveBytes += newSize
	if s.probe != nil {
		s.probe.spills++
		s.probe.spillBytes += newSize
	}
	s.notePeak()
}

// needsCompact applies the dead-byte driven compaction triggers of spec §8.2:
//   - the incoming record would not fit beside the live bodies,
//   - dead bytes have accumulated past max(spoolQuota/4, 64 KiB), or
//   - the physical file (live + dead) would exceed the quota.
func (s *viewStore) needsCompact(newSize int) bool {
	if s.file == nil {
		return false
	}
	if s.liveBytes+newSize > s.spoolQuota {
		return true
	}
	if s.deadBytes > s.deadLimit() {
		return true
	}
	return s.liveBytes+s.deadBytes+newSize > s.spoolQuota
}

// ensureFile lazily creates the per-store temp directory and record file. The
// directory is removed wholesale by Close, so a closed store leaves its parent
// directory empty.
func (s *viewStore) ensureFile() error {
	if s.closed {
		return errors.New("viewstore: closed")
	}
	if s.file != nil {
		return nil
	}
	if s.viewDir == "" {
		dir, err := os.MkdirTemp(s.dir, "pigo-tui-view-*")
		if err != nil {
			return err
		}
		s.viewDir = dir
	}
	f, err := os.CreateTemp(s.viewDir, "view-*.jsonl")
	if err != nil {
		return err
	}
	s.file = f
	s.path = f.Name()
	return nil
}

// compact rewrites the live records into a fresh temp file, closes the current
// handle, atomically renames the new file into place and reopens it. Offsets
// are updated in place and deadBytes resets to 0, so DiskBytes() == liveBytes.
func (s *viewStore) compact() error {
	if s.closed || s.file == nil {
		return nil
	}
	type span struct {
		e      *storedBlock
		off    int64
		size   int
		newOff int64
	}
	var spans []span
	for _, seq := range s.order {
		e := s.entries[seq]
		if e != nil && e.size > 0 {
			spans = append(spans, span{e: e, off: e.off, size: e.size})
		}
	}
	tmp, err := os.CreateTemp(s.viewDir, "view-*.jsonl")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	live := 0
	buf := make([]byte, 0)
	for i := range spans {
		sp := &spans[i]
		if cap(buf) < sp.size {
			buf = make([]byte, sp.size)
		} else {
			buf = buf[:sp.size]
		}
		if _, rerr := s.file.ReadAt(buf, sp.off); rerr != nil {
			cleanup()
			return rerr
		}
		if _, werr := tmp.Write(buf); werr != nil {
			cleanup()
			return werr
		}
		sp.newOff = int64(live)
		live += sp.size
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	// Windows refuses to rename over an open file, so the handle must be closed
	// before the atomic replace (spec §8.2/§14).
	if err := s.file.Close(); err != nil {
		_ = os.Remove(tmpName)
		s.file = nil
		return err
	}
	s.file = nil
	if err := os.Rename(tmpName, s.path); err != nil {
		_ = os.Remove(tmpName)
		// Best-effort reopen of the original file so the store stays usable.
		if f, oerr := os.OpenFile(s.path, os.O_RDWR, 0600); oerr == nil {
			s.file = f
		}
		return err
	}
	f, err := os.OpenFile(s.path, os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	s.file = f
	for i := range spans {
		spans[i].e.off = spans[i].newOff
	}
	s.liveBytes = live
	s.deadBytes = 0
	if s.probe != nil {
		s.probe.compactions++
	}
	s.notePeak()
	return nil
}

// notePeak records the transient high-water marks for tests.
func (s *viewStore) notePeak() {
	if s.probe == nil {
		return
	}
	if s.memBytes > s.probe.peakMem {
		s.probe.peakMem = s.memBytes
	}
	if d := s.DiskBytes(); d > s.probe.peakDisk {
		s.probe.peakDisk = d
	}
}

// Close closes and deletes the temp file and its per-store directory, and drops
// every entry. DiskBytes is 0 afterwards and the parent spool directory is left
// empty.
func (s *viewStore) Close() {
	if s.closed {
		return
	}
	s.closed = true
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	if s.viewDir != "" {
		_ = os.RemoveAll(s.viewDir)
	}
	s.viewDir = ""
	s.path = ""
	s.entries = nil
	s.order = nil
	s.memBytes = 0
	s.liveBytes = 0
	s.deadBytes = 0
}

// viewsDiskBytes totals the physical spool size of the supplied stores. The
// result is what viewsMaxDisk bounds (committed and pending stores alike).
func viewsDiskBytes(stores ...*viewStore) int {
	total := 0
	for _, s := range stores {
		if s == nil {
			continue
		}
		total += s.DiskBytes()
	}
	return total
}

// viewsDiskOver reports whether the combined physical spool size exceeds max.
func viewsDiskOver(stores []*viewStore, max int) bool {
	return viewsDiskBytes(stores...) > max
}

// trimViewsDisk enforces the viewsMaxDisk ceiling defensively: it closes stores
// in oldest-first order until the combined physical size fits, returning how
// many were closed. It never closes a store that has already been closed.
func trimViewsDisk(oldestFirst []*viewStore, max int) int {
	closed := 0
	for _, s := range oldestFirst {
		if viewsDiskBytes(nonNilStores(oldestFirst)...) <= max {
			break
		}
		if s == nil || s.closed {
			continue
		}
		s.Close()
		closed++
	}
	return closed
}

// nonNilStores filters the nil entries out so viewsDiskBytes can be variadic.
func nonNilStores(stores []*viewStore) []*viewStore {
	out := make([]*viewStore, 0, len(stores))
	for _, s := range stores {
		if s != nil {
			out = append(out, s)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// blockSet and mergeBlocks (spec §6.5 / §8.2)
// ---------------------------------------------------------------------------

// blockSet is the storage interface the merge algorithm works through, so unit
// tests can drive mergeBlocks against a plain map adapter and compare it with
// the budgeted, spilling viewStore (spec §8.2).
type blockSet interface {
	Get(seq int) (agentcore.SubAgentTranscriptBlock, bool)
	Set(b agentcore.SubAgentTranscriptBlock)
	SeqOrder() []int
}

// metaReader is the optional metadata surface mergeBlocks uses to recognise a
// locally omitted block, which it treats as a full replacement rather than a
// merge failure (spec §6.5, N-5). Both viewStore and memBlockSet implement it.
type metaReader interface {
	Meta(seq int) (viewBlockMeta, bool)
}

// mergeOutcome is the enum mergeBlocks and the response applier return.
type mergeOutcome int

const (
	mergeOK mergeOutcome = iota
	mergeResync
	mergeTerminal
)

// mergeBlocks merges incoming blocks into dst using the §6.5 field rules and
// returns the seqs it wrote plus the outcome. Merging is validated first and
// written second, so a failure leaves the already-stored blocks untouched
// ("尽量不改已有块").
//
// Field rules for each of text/args/result/diff:
//   - Start == 0 && Present: replace with the incoming value.
//   - Start == 0 && !Present: keep the old value.
//   - Start == len(existing): append (rune-boundary and UTF-8 checked).
//   - anything else (or an unknown seq with Start > 0): mergeResync.
//
// A block that is locally omitted (bodyValid == false) is treated as a full
// replacement whatever Start says, because the client never reported a prefix
// for it in Known.
func mergeBlocks(dst blockSet, blocks []agentcore.SubAgentTranscriptBlock) (touched []int, out mergeOutcome) {
	if dst == nil {
		return nil, mergeOK
	}
	metas, _ := dst.(metaReader)
	type pendingWrite struct {
		seq   int
		block agentcore.SubAgentTranscriptBlock
	}
	writes := make([]pendingWrite, 0, len(blocks))
	seen := make(map[int]bool, len(blocks))
	order := make([]int, 0, len(blocks))

	for _, inc := range blocks {
		existing, exists := dst.Get(inc.Seq)
		var meta viewBlockMeta
		haveMeta := false
		if metas != nil {
			meta, haveMeta = metas.Meta(inc.Seq)
		}
		if exists && !haveMeta {
			// Adapters that do not expose metadata are assumed to hold a valid
			// body (the memory adapter does expose it).
			meta.bodyValid = true
		}
		fullReplace := exists && haveMeta && !meta.bodyValid

		if !exists && (inc.TextStart > 0 || inc.ArgsStart > 0 || inc.ResultStart > 0 || inc.DiffStart > 0) {
			return nil, mergeResync
		}

		text, ok := mergeField(existing.Text, inc.Text, inc.TextStart, inc.TextPresent, fullReplace)
		if !ok {
			return nil, mergeResync
		}
		args, ok := mergeField(existing.Args, inc.Args, inc.ArgsStart, inc.ArgsPresent, fullReplace)
		if !ok {
			return nil, mergeResync
		}
		result, ok := mergeField(existing.Result, inc.Result, inc.ResultStart, inc.ResultPresent, fullReplace)
		if !ok {
			return nil, mergeResync
		}
		diff, ok := mergeField(existing.Diff, inc.Diff, inc.DiffStart, inc.DiffPresent, fullReplace)
		if !ok {
			return nil, mergeResync
		}

		merged := existing
		merged.Seq = inc.Seq
		if inc.Kind != "" || !exists {
			merged.Kind = inc.Kind
		}
		if inc.ToolCallID != "" || !exists {
			merged.ToolCallID = inc.ToolCallID
		}
		if inc.ToolName != "" || !exists {
			merged.ToolName = inc.ToolName
		}
		// Authoritative flags/metadata from the server (spec §6.5).
		merged.Rev = inc.Rev
		merged.ImageMime = inc.ImageMime
		merged.ImageBytes = inc.ImageBytes
		merged.Failed = inc.Failed
		merged.Done = inc.Done
		merged.ResultDone = inc.ResultDone
		merged.Interrupted = inc.Interrupted
		merged.Tokens = inc.Tokens
		merged.More = inc.More
		merged.Omitted = inc.Omitted
		merged.OmittedReason = inc.OmittedReason
		merged.LiveCapped = inc.LiveCapped
		merged.TextMore = inc.TextMore
		merged.ArgsMore = inc.ArgsMore
		merged.ResultMore = inc.ResultMore
		merged.DiffMore = inc.DiffMore
		merged.TextStart = inc.TextStart
		merged.ArgsStart = inc.ArgsStart
		merged.ResultStart = inc.ResultStart
		merged.DiffStart = inc.DiffStart
		merged.TextPresent = inc.TextPresent
		merged.ArgsPresent = inc.ArgsPresent
		merged.ResultPresent = inc.ResultPresent
		merged.DiffPresent = inc.DiffPresent
		merged.Text = text
		merged.Args = args
		merged.Result = result
		merged.Diff = diff

		writes = append(writes, pendingWrite{seq: inc.Seq, block: merged})
		if !seen[inc.Seq] {
			seen[inc.Seq] = true
			order = append(order, inc.Seq)
		}
	}
	for _, w := range writes {
		dst.Set(w.block)
	}
	sort.Ints(order)
	return order, mergeOK
}

// mergeField applies one field's §6.5 merge rule. fullReplace is set for a
// locally omitted block, whose incoming fragment is accepted as a replacement
// regardless of Start (N-5).
func mergeField(existing, val string, start int, present, fullReplace bool) (string, bool) {
	if fullReplace {
		if present {
			if !utf8.ValidString(val) {
				return "", false
			}
			return val, true
		}
		return existing, true
	}
	switch {
	case start == 0 && present:
		if !utf8.ValidString(val) {
			return "", false
		}
		return val, true
	case start == 0:
		return existing, true
	case start == len(existing):
		if start > 0 && !utf8.ValidString(existing) {
			return "", false
		}
		if !utf8.ValidString(val) {
			return "", false
		}
		joined := existing + val
		if !utf8.ValidString(joined) {
			return "", false
		}
		return joined, true
	default:
		// Middle insert, out-of-range offset or a split inside a rune.
		if start > 0 && start < len(existing) && !utf8.RuneStart(existing[start]) {
			return "", false
		}
		return "", false
	}
}

// memBlockSet is the unbudgeted map adapter used to differential-test
// mergeBlocks against the real viewStore. It derives viewBlockMeta through the
// same blockMeta helper so both adapters agree byte for byte.
type memBlockSet struct {
	blocks map[int]agentcore.SubAgentTranscriptBlock
	metas  map[int]viewBlockMeta
}

// newMemBlockSet returns an empty memory adapter.
func newMemBlockSet() *memBlockSet {
	return &memBlockSet{
		blocks: make(map[int]agentcore.SubAgentTranscriptBlock),
		metas:  make(map[int]viewBlockMeta),
	}
}

// Get returns the stored block in the same shape viewStore.Get does.
func (m *memBlockSet) Get(seq int) (agentcore.SubAgentTranscriptBlock, bool) {
	meta, ok := m.metas[seq]
	if !ok {
		return agentcore.SubAgentTranscriptBlock{}, false
	}
	out := meta.flags
	out.Seq = meta.seq
	out.Rev = meta.rev
	if meta.omitted {
		if !out.Omitted {
			out.Omitted = true
			out.OmittedReason = meta.omittedReason
		}
		return out, true
	}
	b := m.blocks[seq]
	out.Text, out.Args, out.Result, out.Diff = b.Text, b.Args, b.Result, b.Diff
	return out, true
}

// Set stores one block.
func (m *memBlockSet) Set(b agentcore.SubAgentTranscriptBlock) {
	meta := blockMeta(b)
	m.metas[b.Seq] = meta
	if meta.omitted {
		delete(m.blocks, b.Seq)
		return
	}
	m.blocks[b.Seq] = bodyFields(b)
}

// SeqOrder returns the stored seqs ascending.
func (m *memBlockSet) SeqOrder() []int {
	out := make([]int, 0, len(m.metas))
	for seq := range m.metas {
		out = append(out, seq)
	}
	sort.Ints(out)
	return out
}

// Meta returns one block's metadata.
func (m *memBlockSet) Meta(seq int) (viewBlockMeta, bool) {
	meta, ok := m.metas[seq]
	return meta, ok
}

// ---------------------------------------------------------------------------
// View and pending storage types (spec §8.2)
// ---------------------------------------------------------------------------

// transcriptMeta is the header metadata of one target's transcript.
type transcriptMeta struct {
	desc      string
	activity  string
	tokens    int
	startedAt time.Time
	done      bool
}

// metaFromSnapshot converts a snapshot's header fields.
func metaFromSnapshot(snap agentcore.SubAgentTranscriptSnapshot) transcriptMeta {
	return transcriptMeta{
		desc:      snap.Description,
		activity:  snap.Activity,
		tokens:    snap.Tokens,
		startedAt: snap.StartedAt,
		done:      snap.Done,
	}
}

// viewPending is the multi-page full-sync accumulator. At most one exists at a
// time; its store is a real viewStore and counts toward viewsMaxDisk. On the
// final page the committed view adopts the store wholesale (no copy).
type viewPending struct {
	fromFinal   bool
	targetID    string
	instance    uint64
	rev         uint64
	meta        transcriptMeta
	done        bool
	store       *viewStore
	expectedCur string
	pages       int
}

// subagentTranscriptView is the per-target view: the committed block store plus
// the row-count/metadata index the inspector renders from. Stage D2b drives it;
// this stage owns the storage lifecycle (store, pending, commit, knownVersions).
type subagentTranscriptView struct {
	id       string
	instance uint64
	rev      uint64
	meta     transcriptMeta
	store    *viewStore
	bySeq    map[int]int
	order    []int
	pending  *viewPending
	ready    bool
	rows     rowIndex
	chunks   map[int]*chunkIndex
	indexing map[int]bool
	cache    map[int]cachedBlockRender
	resyncs  int

	// Stage D2b row-source cache (additive). sources holds one bounded
	// blockRowSource per block seq, counted records that its total has been
	// installed in rows (or is being computed by an async indexing batch), and
	// idxWidth is the width rows was derived at. All three are dropped by
	// clearIndices so a commit/resync/close re-derives them from scratch.
	sources  map[int]blockRowSource
	counted  map[int]bool
	idxWidth int
}

// clearIndices drops every derived index and cached render. The stores
// themselves are owned by store/pending and closed by commit/discard paths.
func (v *subagentTranscriptView) clearIndices() {
	v.rows = rowIndex{}
	v.chunks = nil
	v.indexing = nil
	v.cache = nil
	v.bySeq = nil
	v.order = nil
	v.sources = nil
	v.counted = nil
	v.idxWidth = 0
}

// commit adopts a finished multi-page pending snapshot: the old committed store
// is closed (deleting its temp files) and the pending store becomes the
// committed one without copying. The pending slot is cleared.
func (v *subagentTranscriptView) commit(p *viewPending) {
	if p == nil {
		return
	}
	if v.store != nil && v.store != p.store {
		v.store.Close()
	}
	v.store = p.store
	p.store = nil
	v.instance = p.instance
	v.rev = p.rev
	v.meta = p.meta
	v.meta.done = p.done
	v.ready = true
	v.resyncs = 0
	v.pending = nil
	v.clearIndices()
}

// commitSingle adopts a store built from a single-page snapshot (or delta) and
// discards any pending accumulator.
func (v *subagentTranscriptView) commitSingle(snap agentcore.SubAgentTranscriptSnapshot, store *viewStore) {
	if v.store != nil && v.store != store {
		v.store.Close()
	}
	v.store = store
	v.instance = snap.Instance
	v.rev = snap.Rev
	v.meta = metaFromSnapshot(snap)
	v.ready = true
	v.resyncs = 0
	if v.pending != nil {
		discardPending(v)
	}
	v.clearIndices()
}

// discardPending is the single place a pending accumulator is thrown away: its
// store is closed (deleting temp files) and the slot cleared.
func discardPending(view *subagentTranscriptView) {
	if view == nil || view.pending == nil {
		return
	}
	if view.pending.store != nil {
		view.pending.store.Close()
		view.pending.store = nil
	}
	view.pending = nil
}

// knownVersions builds the bounded Known tail for a poll (spec §8.2, N-5): the
// last at most SubAgentTranscriptKnownMax blocks with a valid body, using the
// per-field lengths from viewBlockMeta so no body is ever read. A locally
// omitted block is skipped so the server re-sends it as a full replacement.
func (v *subagentTranscriptView) knownVersions() []agentcore.SubAgentBlockVersion {
	if v == nil || v.store == nil {
		return nil
	}
	var out []agentcore.SubAgentBlockVersion
	for i := len(v.order) - 1; i >= 0 && len(out) < agentcore.SubAgentTranscriptKnownMax; i-- {
		seq := v.order[i]
		meta, ok := v.store.Meta(seq)
		if !ok || !meta.bodyValid || meta.omitted {
			continue
		}
		out = append(out, agentcore.SubAgentBlockVersion{
			Seq:       seq,
			Rev:       meta.rev,
			TextLen:   meta.textLen,
			ArgsLen:   meta.argsLen,
			ResultLen: meta.resultLen,
			DiffLen:   meta.diffLen,
		})
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}
