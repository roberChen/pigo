package tui

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// Stage D2a storage tests (spec §12.1 "viewStore"): the RAM budget, the physical
// disk quota, dead-byte driven compaction, honest local omission, record reuse,
// Close cleanup, discard/commit lifecycle, viewsMaxDisk accounting and the
// mergeBlocks differential between a plain map adapter and the real store.

func vsTestBlock(seq int, rev uint64, text string) agentcore.SubAgentTranscriptBlock {
	return agentcore.SubAgentTranscriptBlock{
		Seq: seq, Rev: rev, Kind: "text", Text: text, TextPresent: true,
	}
}

// vsAssertBody compares the fields a round trip must preserve exactly.
func vsAssertBody(t *testing.T, got, want agentcore.SubAgentTranscriptBlock) {
	t.Helper()
	if got.Seq != want.Seq || got.Rev != want.Rev || got.Kind != want.Kind {
		t.Fatalf("block identity mismatch: got seq=%d rev=%d kind=%q, want seq=%d rev=%d kind=%q",
			got.Seq, got.Rev, got.Kind, want.Seq, want.Rev, want.Kind)
	}
	if got.Text != want.Text || got.Args != want.Args || got.Result != want.Result || got.Diff != want.Diff {
		t.Fatalf("block %d body mismatch: text %d/%d bytes, args %d/%d, result %d/%d, diff %d/%d",
			want.Seq, len(got.Text), len(want.Text), len(got.Args), len(want.Args),
			len(got.Result), len(want.Result), len(got.Diff), len(want.Diff))
	}
}

// vsDirEmpty asserts the injected spool parent has no leftover files.
func vsDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read spool dir: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("spool dir %s not empty after cleanup: %v", dir, names)
	}
}

// vsDirFiles counts files under dir (recursively) so a test can prove a record
// file really exists before Close.
func vsDirFiles(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk spool dir: %v", err)
	}
	return n
}

func TestViewStoreSmallBudgetsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store := newViewStore(dir, 512, 8192)
	store.probe = &storeProbe{}
	defer store.Close()

	const blocks = 24
	want := make([]agentcore.SubAgentTranscriptBlock, blocks)
	for i := 0; i < blocks; i++ {
		// Multi-byte content so byte accounting cannot be confused with rune counts.
		want[i] = agentcore.SubAgentTranscriptBlock{
			Seq:    i,
			Rev:    uint64(i + 1),
			Kind:   "text",
			Text:   fmt.Sprintf("块%02d ", i) + strings.Repeat("内容", 30),
			Args:   fmt.Sprintf("args-%02d", i),
			Result: strings.Repeat("r", 40),
			Diff:   "+add\n-del\n",
			Failed: i%3 == 0,
			Tokens: i,
		}
	}

	for i, b := range want {
		store.Set(b)
		if store.MemBytes() > 512 {
			t.Fatalf("after Set(%d) memBytes = %d, want <= 512", i, store.MemBytes())
		}
		if store.DiskBytes() > 8192 {
			t.Fatalf("after Set(%d) diskBytes = %d, want <= 8192", i, store.DiskBytes())
		}
	}
	if store.probe.spills == 0 {
		t.Fatal("small RAM budget never spilled a block")
	}
	if store.Len() != blocks {
		t.Fatalf("Len = %d, want %d", store.Len(), blocks)
	}
	if got := store.SeqOrder(); len(got) != blocks || got[0] != 0 || got[blocks-1] != blocks-1 {
		t.Fatalf("SeqOrder = %v", got)
	}

	// Every block round-trips byte for byte, whether it was resident or spilled.
	for i, b := range want {
		got, ok := store.Get(i)
		if !ok {
			t.Fatalf("Get(%d) missing", i)
		}
		vsAssertBody(t, got, b)
		if got.Failed != b.Failed || got.Tokens != b.Tokens {
			t.Errorf("Get(%d) lost flags: %+v", i, got)
		}
		if store.DiskBytes() > 8192 {
			t.Fatalf("after Get(%d) diskBytes = %d, want <= 8192", i, store.DiskBytes())
		}
		store.SpillUntil(512)
		if store.MemBytes() > 512 {
			t.Fatalf("after SpillUntil memBytes = %d, want <= 512", store.MemBytes())
		}
	}

	// Meta reads lengths without a body; Iterate walks in seq order.
	meta, ok := store.Meta(3)
	if !ok {
		t.Fatal("Meta(3) missing")
	}
	if meta.seq != 3 || meta.rev != 4 || meta.textLen != len(want[3].Text) ||
		meta.argsLen != len(want[3].Args) || meta.resultLen != len(want[3].Result) ||
		meta.diffLen != len(want[3].Diff) || !meta.bodyValid {
		t.Errorf("Meta(3) = %+v", meta)
	}
	var visited []int
	store.Iterate(func(m viewBlockMeta) { visited = append(visited, m.seq) })
	if len(visited) != blocks || visited[0] != 0 || visited[blocks-1] != blocks-1 {
		t.Errorf("Iterate order = %v", visited)
	}
}

func TestViewStoreOversizedBlockIsOmittedWithReason(t *testing.T) {
	dir := t.TempDir()
	store := newViewStore(dir, 1<<20, 1<<20)
	defer store.Close()

	// One byte over the per-block ceiling: an honest local placeholder, with the
	// server's own flags left untouched.
	big := strings.Repeat("x", viewMaxBlockBytes+1)
	b := agentcore.SubAgentTranscriptBlock{
		Seq: 1, Rev: 7, Kind: "text", Text: big, TextPresent: true,
		Failed: true, Interrupted: true, Tokens: 42,
	}
	store.Set(b)

	meta, ok := store.Meta(1)
	if !ok {
		t.Fatal("oversized block not recorded")
	}
	if !meta.omitted || meta.bodyValid {
		t.Errorf("meta = %+v, want omitted and bodyValid=false", meta)
	}
	if meta.omittedReason != viewOmittedReason {
		t.Errorf("omitted reason = %q, want %q", meta.omittedReason, viewOmittedReason)
	}
	// The stored server flags are not rewritten by the local omission.
	if meta.flags.Omitted || meta.flags.OmittedReason != "" {
		t.Errorf("local omission altered the server flags: %+v", meta.flags)
	}
	if !meta.flags.Failed || !meta.flags.Interrupted || meta.flags.Tokens != 42 {
		t.Errorf("local omission lost server flags: %+v", meta.flags)
	}

	got, ok := store.Get(1)
	if !ok {
		t.Fatal("Get(1) missing")
	}
	if !got.Omitted || got.OmittedReason != viewOmittedReason {
		t.Errorf("Get(1) = Omitted %v reason %q, want local placeholder", got.Omitted, got.OmittedReason)
	}
	if got.Text != "" {
		t.Errorf("omitted placeholder retained %d text bytes", len(got.Text))
	}
	if !got.Failed || !got.Interrupted || got.Tokens != 42 {
		t.Errorf("Get(1) lost server flags: %+v", got)
	}
	if store.MemBytes() != 0 || store.DiskBytes() != 0 {
		t.Errorf("omitted block consumed budgets: mem=%d disk=%d", store.MemBytes(), store.DiskBytes())
	}

	// A locally omitted block never enters Known, so the server resends it whole.
	view := &subagentTranscriptView{id: "t", store: store, order: []int{1}}
	if known := view.knownVersions(); len(known) != 0 {
		t.Errorf("knownVersions included an omitted block: %+v", known)
	}
}

func TestViewStoreReusesUnchangedRecordNoDeadBytes(t *testing.T) {
	dir := t.TempDir()
	store := newViewStore(dir, 512, 8192)
	store.probe = &storeProbe{}
	defer store.Close()

	const blocks = 12
	want := make([]agentcore.SubAgentTranscriptBlock, blocks)
	for i := 0; i < blocks; i++ {
		want[i] = vsTestBlock(i, uint64(i+1), strings.Repeat(fmt.Sprintf("%c", 'a'+i), 300))
		store.Set(want[i])
	}
	if store.probe.spills == 0 {
		t.Fatal("no spill occurred")
	}

	retrace := func(pass int) {
		t.Helper()
		for i := blocks - 1; i >= 0; i-- {
			got, ok := store.Get(i)
			if !ok {
				t.Fatalf("pass %d Get(%d) missing", pass, i)
			}
			vsAssertBody(t, got, want[i])
			store.SpillUntil(512)
		}
	}

	// The first pass may write a record for a block that was still RAM-only
	// after the fill, which is a live record and not dead bytes.
	retrace(0)
	if store.DeadBytes() != 0 {
		t.Fatalf("first retrace produced dead bytes: %d", store.DeadBytes())
	}
	spillsAfterFirst := store.probe.spills
	diskAfterFirst := store.DiskBytes()

	// Scrolling back and forth over unchanged content must reuse every record:
	// no new records, no dead bytes, no compaction.
	for pass := 1; pass < 5; pass++ {
		retrace(pass)
	}
	if store.DeadBytes() != 0 {
		t.Errorf("unchanged retrace produced dead bytes: %d", store.DeadBytes())
	}
	if store.probe.compactions != 0 {
		t.Errorf("unchanged retrace compacted %d times, want 0", store.probe.compactions)
	}
	if store.DiskBytes() != diskAfterFirst {
		t.Errorf("unchanged retrace changed disk usage: %d -> %d", diskAfterFirst, store.DiskBytes())
	}
	if store.probe.spills != spillsAfterFirst {
		t.Errorf("unchanged retrace spilled %d more records, want record reuse", store.probe.spills-spillsAfterFirst)
	}
	if store.DiskBytes() != store.LiveBytes() {
		t.Errorf("DiskBytes = %d, LiveBytes = %d, want equal with no dead bytes", store.DiskBytes(), store.LiveBytes())
	}
}

func TestViewStoreCompactClosesHandleRenamesAndReopens(t *testing.T) {
	dir := t.TempDir()
	store := newViewStore(dir, 512, 8192)
	store.probe = &storeProbe{}
	defer store.Close()

	const blocks = 10
	want := make(map[int]agentcore.SubAgentTranscriptBlock)
	for i := 0; i < blocks; i++ {
		b := vsTestBlock(i, 1, strings.Repeat("v", 400))
		want[i] = b
		store.Set(b)
	}

	// Churn every block so dead records accumulate, then compact directly.
	for i := 0; i < blocks; i++ {
		b := want[i]
		b.Rev = 2
		b.Text = strings.Repeat(fmt.Sprintf("%d", i), 400)
		want[i] = b
		store.Set(b)
		store.SpillUntil(512)
	}
	if store.file == nil {
		t.Fatal("store has no spool file after spilling")
	}
	beforeHandle := store.file
	beforePath := store.path
	compactionsBefore := store.probe.compactions
	if err := store.compact(); err != nil {
		t.Fatalf("compact: %v", err)
	}
	if store.probe.compactions != compactionsBefore+1 {
		t.Errorf("compactions probe = %d, want %d", store.probe.compactions, compactionsBefore+1)
	}
	// The handle was closed and reopened at the same (renamed-into-place) path.
	if store.file == nil {
		t.Fatal("compact left the store without a file handle")
	}
	if store.file == beforeHandle {
		t.Error("compact reused the old file handle, want close -> rename -> reopen")
	}
	if store.path != beforePath {
		t.Errorf("compact moved the record path: %q -> %q", beforePath, store.path)
	}
	if store.DeadBytes() != 0 {
		t.Errorf("compact left %d dead bytes", store.DeadBytes())
	}
	if store.DiskBytes() != store.LiveBytes() {
		t.Errorf("after compact DiskBytes %d != LiveBytes %d", store.DiskBytes(), store.LiveBytes())
	}
	for i := 0; i < blocks; i++ {
		got, ok := store.Get(i)
		if !ok {
			t.Fatalf("after compact Get(%d) missing", i)
		}
		vsAssertBody(t, got, want[i])
		store.SpillUntil(512)
	}
}

func TestViewStoreCloseRemovesTempFiles(t *testing.T) {
	dir := t.TempDir()
	store := newViewStore(dir, 256, 4096)
	for i := 0; i < 8; i++ {
		store.Set(vsTestBlock(i, uint64(i+1), strings.Repeat("z", 200)))
	}
	if got := vsDirFiles(t, dir); got == 0 {
		t.Fatal("spilling created no temp file")
	}
	store.Close()
	if store.DiskBytes() != 0 || store.MemBytes() != 0 || store.Len() != 0 {
		t.Errorf("after Close: disk=%d mem=%d len=%d, want zeros", store.DiskBytes(), store.MemBytes(), store.Len())
	}
	if _, ok := store.Get(0); ok {
		t.Error("Get after Close returned a block")
	}
	if store.SeqOrder() != nil {
		t.Errorf("SeqOrder after Close = %v, want nil", store.SeqOrder())
	}
	vsDirEmpty(t, dir)
	// Closing twice is safe.
	store.Close()
}

func TestViewStoreViewsMaxDiskAccounting(t *testing.T) {
	// The production ceiling is exactly five quotas (4 committed + 1 pending).
	if viewsMaxDisk != 5*viewSpoolQuota {
		t.Fatalf("viewsMaxDisk = %d, want 5*viewSpoolQuota = %d", viewsMaxDisk, 5*viewSpoolQuota)
	}
	const quota = 2048
	root := t.TempDir()
	stores := make([]*viewStore, 5)
	dirs := make([]string, 5)
	for i := range stores {
		dirs[i] = filepath.Join(root, fmt.Sprintf("view-%d", i))
		if err := os.MkdirAll(dirs[i], 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		stores[i] = newViewStore(dirs[i], 256, quota)
		for j := 0; j < 6; j++ {
			stores[i].Set(vsTestBlock(j, uint64(j+1), strings.Repeat(string(rune('a'+i)), 300)))
		}
		if stores[i].DiskBytes() > quota {
			t.Fatalf("view %d disk = %d, want <= %d", i, stores[i].DiskBytes(), quota)
		}
	}
	total := viewsDiskBytes(stores...)
	if total > 5*quota {
		t.Fatalf("five views total %d, want <= %d (scaled viewsMaxDisk)", total, 5*quota)
	}
	if viewsDiskOver(stores, 5*quota) {
		t.Errorf("viewsDiskOver(%d) = true for total %d", 5*quota, total)
	}
	// A defensive ceiling below the observed total evicts oldest-first until it
	// fits, and the evicted stores leave their temp dirs empty.
	limit := total / 2
	closed := trimViewsDisk(stores, limit)
	if closed == 0 {
		t.Fatal("trimViewsDisk closed nothing under a tight ceiling")
	}
	if got := viewsDiskBytes(stores...); got > limit {
		t.Errorf("after trim total = %d, want <= %d", got, limit)
	}
	for i := 0; i < closed; i++ {
		if stores[i].DiskBytes() != 0 {
			t.Errorf("trimmed store %d still holds %d disk bytes", i, stores[i].DiskBytes())
		}
		vsDirEmpty(t, dirs[i])
	}
	for _, s := range stores {
		s.Close()
	}
	for _, d := range dirs {
		vsDirEmpty(t, d)
	}
}

// TestViewStoreDiscardPendingAndCommitCleanup covers every storage discard path:
// Close, discardPending, commit (pending adopted, old committed closed) and
// commitSingle (pending closed). Each must leave its temp directory empty.
func TestViewStoreDiscardPendingAndCommitCleanup(t *testing.T) {
	root := t.TempDir()
	dirOf := func(name string) string {
		d := filepath.Join(root, name)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		return d
	}
	fill := func(store *viewStore, prefix string) {
		for i := 0; i < 6; i++ {
			store.Set(vsTestBlock(i, uint64(i+1), prefix+strings.Repeat("q", 200)))
		}
	}

	// 1. discardPending closes and deletes the pending store.
	committedDir := dirOf("committed-1")
	pendingDir := dirOf("pending-1")
	view := &subagentTranscriptView{id: "t", store: newViewStore(committedDir, 256, 4096)}
	defer view.store.Close()
	fill(view.store, "committed")
	view.pending = &viewPending{targetID: "t", store: newViewStore(pendingDir, 256, 4096), expectedCur: "c1", pages: 1}
	fill(view.pending.store, "pending")
	if vsDirFiles(t, pendingDir) == 0 {
		t.Fatal("pending store spilled nothing")
	}
	discardPending(view)
	if view.pending != nil {
		t.Error("discardPending left the pending slot set")
	}
	vsDirEmpty(t, pendingDir)
	discardPending(view) // idempotent

	// 2. commit adopts the pending store and closes the old committed store.
	committed2Dir := dirOf("committed-2")
	pending2Dir := dirOf("pending-2")
	view2 := &subagentTranscriptView{id: "t2", store: newViewStore(committed2Dir, 256, 4096)}
	fill(view2.store, "old")
	oldStore := view2.store
	pendStore := newViewStore(pending2Dir, 256, 4096)
	fill(pendStore, "new")
	view2.pending = &viewPending{
		targetID: "t2", instance: 9, rev: 12,
		meta:  transcriptMeta{desc: "fresh", tokens: 5},
		done:  true,
		store: pendStore, expectedCur: "cur", pages: 3,
	}
	view2.commit(view2.pending)
	if view2.store != pendStore {
		t.Fatal("commit did not adopt the pending store")
	}
	if view2.pending != nil {
		t.Error("commit left pending set")
	}
	if view2.store == oldStore || (view2.pending != nil && view2.pending.store == oldStore) {
		t.Error("old store still referenced after commit")
	}
	if oldStore.DiskBytes() != 0 {
		t.Errorf("commit left old store with %d disk bytes", oldStore.DiskBytes())
	}
	vsDirEmpty(t, committed2Dir)
	if !view2.ready || view2.rev != 12 || view2.instance != 9 || view2.meta.desc != "fresh" || !view2.meta.done {
		t.Errorf("commit state = ready=%v rev=%d instance=%d meta=%+v", view2.ready, view2.rev, view2.instance, view2.meta)
	}
	if got, ok := view2.store.Get(0); !ok || !strings.HasPrefix(got.Text, "new") {
		t.Errorf("committed store content = %q ok=%v", got.Text, ok)
	}
	view2.store.Close()
	vsDirEmpty(t, pending2Dir)

	// 3. commitSingle closes the old store and discards a pending accumulator.
	committed3Dir := dirOf("committed-3")
	pending3Dir := dirOf("pending-3")
	view3 := &subagentTranscriptView{id: "t3", store: newViewStore(committed3Dir, 256, 4096)}
	fill(view3.store, "old3")
	old3 := view3.store
	view3.pending = &viewPending{store: newViewStore(pending3Dir, 256, 4096)}
	fill(view3.pending.store, "pend3")
	singleDir := dirOf("single-3")
	single := newViewStore(singleDir, 256, 4096)
	fill(single, "single")
	view3.commitSingle(agentcore.SubAgentTranscriptSnapshot{ID: "t3", Instance: 4, Rev: 8, Description: "single", Done: true}, single)
	if view3.store != single || view3.pending != nil {
		t.Fatal("commitSingle did not adopt the single-page store or clear pending")
	}
	if old3.DiskBytes() != 0 {
		t.Errorf("commitSingle left old store with %d disk bytes", old3.DiskBytes())
	}
	vsDirEmpty(t, committed3Dir)
	vsDirEmpty(t, pending3Dir)
	if !view3.ready || view3.rev != 8 || view3.instance != 4 || view3.meta.desc != "single" {
		t.Errorf("commitSingle state = %+v", view3)
	}
	view3.store.Close()
	vsDirEmpty(t, singleDir)
}

// TestViewStoreMergeBlocksDifferential drives the same merge sequence through
// the memory adapter and through a real viewStore (with a tiny RAM budget so it
// spills) and requires identical results after every step.
func TestViewStoreMergeBlocksDifferential(t *testing.T) {
	mem := newMemBlockSet()
	store := newViewStore(t.TempDir(), 256, 1<<20)
	defer store.Close()

	step := func(name string, blocks []agentcore.SubAgentTranscriptBlock, wantOutcome mergeOutcome) {
		t.Helper()
		var touchedMem, touchedStore []int
		var outMem, outStore mergeOutcome
		touchedMem, outMem = mergeBlocks(mem, blocks)
		touchedStore, outStore = mergeBlocks(store, blocks)
		if outMem != wantOutcome || outStore != wantOutcome {
			t.Fatalf("%s: outcomes mem=%v store=%v, want %v", name, outMem, outStore, wantOutcome)
		}
		if fmt.Sprint(touchedMem) != fmt.Sprint(touchedStore) {
			t.Fatalf("%s: touched mem=%v store=%v", name, touchedMem, touchedStore)
		}
		if fmt.Sprint(mem.SeqOrder()) != fmt.Sprint(store.SeqOrder()) {
			t.Fatalf("%s: order mem=%v store=%v", name, mem.SeqOrder(), store.SeqOrder())
		}
		for _, seq := range mem.SeqOrder() {
			gotMem, okMem := mem.Get(seq)
			gotStore, okStore := store.Get(seq)
			if !okMem || !okStore {
				t.Fatalf("%s: seq %d present mem=%v store=%v", name, seq, okMem, okStore)
			}
			if gotMem.Seq != gotStore.Seq || gotMem.Rev != gotStore.Rev || gotMem.Kind != gotStore.Kind ||
				gotMem.Text != gotStore.Text || gotMem.Args != gotStore.Args ||
				gotMem.Result != gotStore.Result || gotMem.Diff != gotStore.Diff ||
				gotMem.Failed != gotStore.Failed || gotMem.Done != gotStore.Done ||
				gotMem.ResultDone != gotStore.ResultDone || gotMem.Interrupted != gotStore.Interrupted ||
				gotMem.Omitted != gotStore.Omitted || gotMem.OmittedReason != gotStore.OmittedReason ||
				gotMem.LiveCapped != gotStore.LiveCapped || gotMem.Tokens != gotStore.Tokens ||
				gotMem.More != gotStore.More {
				t.Fatalf("%s: seq %d diverged:\n mem=%+v\nstore=%+v", name, seq, gotMem, gotStore)
			}
			metaMem, okA := mem.Meta(seq)
			metaStore, okB := store.Meta(seq)
			if !okA || !okB || metaMem.textLen != metaStore.textLen || metaMem.argsLen != metaStore.argsLen ||
				metaMem.resultLen != metaStore.resultLen || metaMem.diffLen != metaStore.diffLen ||
				metaMem.bodyValid != metaStore.bodyValid || metaMem.omitted != metaStore.omitted ||
				metaMem.rev != metaStore.rev || metaMem.byteLen != metaStore.byteLen {
				t.Fatalf("%s: seq %d meta diverged: mem=%+v store=%+v", name, seq, metaMem, metaStore)
			}
		}
		// Once the readback transient is spilled away the store sits inside both
		// budgets (Get may hold one block above the RAM budget while rendering).
		store.SpillUntil(256)
		if store.MemBytes() > 256 || store.DiskBytes() > 1<<20 {
			t.Fatalf("%s: store budgets exceeded: mem=%d disk=%d", name, store.MemBytes(), store.DiskBytes())
		}
	}

	// Full replacement.
	step("replace", []agentcore.SubAgentTranscriptBlock{
		{Seq: 0, Rev: 1, Kind: "text", Text: "hello", TextPresent: true},
		{Seq: 1, Rev: 1, Kind: "tool_call", Args: `{"path":"a"}`, ArgsPresent: true, ToolName: "read", ToolCallID: "c1"},
	}, mergeOK)

	// Append suffix (Start == len(existing)).
	step("append", []agentcore.SubAgentTranscriptBlock{
		{Seq: 0, Rev: 2, Kind: "text", Text: " world", TextStart: 5, TextPresent: true},
		{Seq: 1, Rev: 2, Kind: "tool_call", Result: "file body", ResultStart: 0, ResultPresent: true, ResultDone: true, ToolName: "read"},
	}, mergeOK)

	// Present=false keeps the old value; authoritative flags still update.
	step("keep", []agentcore.SubAgentTranscriptBlock{
		{Seq: 0, Rev: 3, Kind: "text", TextPresent: false, Done: true, Tokens: 9},
	}, mergeOK)

	// A new block with Start==0 works; Data fields grow large enough to spill.
	step("large", []agentcore.SubAgentTranscriptBlock{
		{Seq: 2, Rev: 1, Kind: "text", Text: strings.Repeat("L", 900), TextPresent: true},
		{Seq: 3, Rev: 1, Kind: "text", Text: strings.Repeat("M", 300), TextPresent: true, Diff: strings.Repeat("D", 300), DiffPresent: true},
	}, mergeOK)

	// Middle insert and unknown-seq Start>0 are protocol violations.
	step("bad-middle", []agentcore.SubAgentTranscriptBlock{
		{Seq: 0, Rev: 4, Kind: "text", Text: "X", TextStart: 2, TextPresent: true},
	}, mergeResync)
	step("bad-unknown", []agentcore.SubAgentTranscriptBlock{
		{Seq: 99, Rev: 1, Kind: "text", Text: "X", TextStart: 3, TextPresent: true},
	}, mergeResync)
	step("bad-utf8", []agentcore.SubAgentTranscriptBlock{
		{Seq: 0, Rev: 5, Kind: "text", Text: "\xff\xfe", TextStart: 0, TextPresent: true},
	}, mergeResync)
	// The failed steps must not have changed anything (validated before write).
	step("unchanged-after-failure", nil, mergeOK)

	// A locally omitted block accepts a Start>0 fragment as a full replacement.
	over := agentcore.SubAgentTranscriptBlock{Seq: 5, Rev: 1, Kind: "text", Text: strings.Repeat("O", viewMaxBlockBytes+1), TextPresent: true}
	if _, out := mergeBlocks(mem, []agentcore.SubAgentTranscriptBlock{over}); out != mergeOK {
		t.Fatalf("mem oversized merge outcome = %v", out)
	}
	if _, out := mergeBlocks(store, []agentcore.SubAgentTranscriptBlock{over}); out != mergeOK {
		t.Fatalf("store oversized merge outcome = %v", out)
	}
	step("local-omitted-replace", []agentcore.SubAgentTranscriptBlock{
		{Seq: 5, Rev: 2, Kind: "text", Text: "replacement", TextStart: 10, TextPresent: true},
	}, mergeOK)
	got, ok := store.Get(5)
	if !ok || got.Text != "replacement" || got.Omitted {
		t.Fatalf("omitted block replacement = %+v ok=%v", got, ok)
	}
}

func TestViewStoreKnownVersionsBoundedTail(t *testing.T) {
	store := newViewStore(t.TempDir(), 1<<20, 1<<20)
	defer store.Close()
	const total = 20
	order := make([]int, 0, total)
	for i := 0; i < total; i++ {
		b := agentcore.SubAgentTranscriptBlock{
			Seq: i, Rev: uint64(i + 1), Kind: "text",
			Text: fmt.Sprintf("t%d", i), Args: "aa", Result: "rrr", Diff: "d",
			TextPresent: true, ArgsPresent: true, ResultPresent: true, DiffPresent: true,
		}
		store.Set(b)
		order = append(order, i)
	}
	view := &subagentTranscriptView{id: "v", store: store, order: order}
	known := view.knownVersions()
	if len(known) != agentcore.SubAgentTranscriptKnownMax {
		t.Fatalf("knownVersions len = %d, want %d", len(known), agentcore.SubAgentTranscriptKnownMax)
	}
	if known[0].Seq != total-agentcore.SubAgentTranscriptKnownMax || known[len(known)-1].Seq != total-1 {
		t.Errorf("known tail seqs = %d..%d, want ascending tail", known[0].Seq, known[len(known)-1].Seq)
	}
	for i := 1; i < len(known); i++ {
		if known[i-1].Seq >= known[i].Seq {
			t.Fatalf("knownVersions not ascending: %v", known)
		}
	}
	last := known[len(known)-1]
	if last.TextLen != len("t19") || last.ArgsLen != 2 || last.ResultLen != 3 || last.DiffLen != 1 {
		t.Errorf("known version lengths = %+v", last)
	}
	if last.Rev != 20 {
		t.Errorf("known version rev = %d, want 20", last.Rev)
	}
}

// TestViewStoreRecordChurn is the 20 MiB churn scenario of spec §12.1:
//
//   - fill 20 MiB with an 8 MiB RAM budget and a 32 MiB physical quota,
//   - retrace identically (negative control: no dead bytes, no compaction),
//   - retrace with changed content (compactions must happen),
//   - replay a 12 MiB variant,
//   - every Get returns the exact expected bytes and DiskBytes never exceeds the
//     quota at any step.
func TestViewStoreRecordChurn(t *testing.T) {
	if testing.Short() {
		t.Skip("churn test writes up to 32 MiB of spool data")
	}
	const (
		memBudget  = 8 << 20
		spoolQuota = 32 << 20
		blockSize  = 1 << 20
	)

	run := func(t *testing.T, blocks int) {
		dir := t.TempDir()
		store := newViewStore(dir, memBudget, spoolQuota)
		store.probe = &storeProbe{}
		defer func() {
			store.Close()
			vsDirEmpty(t, dir)
		}()

		expected := make([]string, blocks)
		for i := 0; i < blocks; i++ {
			expected[i] = strings.Repeat(string(rune('a'+(i%26))), blockSize)
			store.Set(agentcore.SubAgentTranscriptBlock{Seq: i, Rev: 1, Kind: "text", Text: expected[i], TextPresent: true})
			if store.DiskBytes() > spoolQuota {
				t.Fatalf("after Set(%d) disk = %d, want <= %d", i, store.DiskBytes(), spoolQuota)
			}
			if store.MemBytes() > memBudget {
				t.Fatalf("after Set(%d) mem = %d, want <= %d", i, store.MemBytes(), memBudget)
			}
		}

		verify := func(phase string) {
			t.Helper()
			for i := 0; i < blocks; i++ {
				got, ok := store.Get(i)
				if !ok {
					t.Fatalf("%s: Get(%d) missing", phase, i)
				}
				if got.Text != expected[i] {
					t.Fatalf("%s: Get(%d) text mismatch (%d/%d bytes)", phase, i, len(got.Text), len(expected[i]))
				}
				store.SpillUntil(memBudget)
				if store.DiskBytes() > spoolQuota {
					t.Fatalf("%s: after Get(%d) disk = %d, want <= %d", phase, i, store.DiskBytes(), spoolQuota)
				}
				if store.MemBytes() > memBudget {
					t.Fatalf("%s: after Get(%d) mem = %d, want <= %d", phase, i, store.MemBytes(), memBudget)
				}
			}
		}

		// Negative control: identical retrace reuses records.
		verify("identical")
		if store.DeadBytes() != 0 {
			t.Errorf("%d blocks: identical retrace dead bytes = %d, want 0", blocks, store.DeadBytes())
		}
		if store.probe.compactions != 0 {
			t.Errorf("%d blocks: identical retrace compactions = %d, want 0", blocks, store.probe.compactions)
		}

		// Mutated retrace: each block's rev and content change, so records are
		// superseded and dead bytes accumulate until compaction reclaims them.
		for i := 0; i < blocks; i++ {
			got, ok := store.Get(i)
			if !ok {
				t.Fatalf("mutate: Get(%d) missing", i)
			}
			got.Rev++
			expected[i] = fmt.Sprintf("%d:", i) + expected[i][2:]
			got.Text = expected[i]
			store.Set(got)
			store.SpillUntil(memBudget)
			if store.DiskBytes() > spoolQuota {
				t.Fatalf("mutate step %d: disk = %d, want <= %d", i, store.DiskBytes(), spoolQuota)
			}
		}
		verify("mutated")
		if store.probe.compactions == 0 {
			t.Errorf("%d blocks: mutated retrace never compacted", blocks)
		}
		// A compaction immediately after the churn reclaims every dead byte, so the
		// physical size equals the live size again.
		if err := store.compact(); err != nil {
			t.Fatalf("%d blocks: compact after churn: %v", blocks, err)
		}
		if store.DeadBytes() != 0 || store.DiskBytes() != store.LiveBytes() {
			t.Errorf("%d blocks: after compact disk=%d live=%d dead=%d", blocks, store.DiskBytes(), store.LiveBytes(), store.DeadBytes())
		}
		if store.DiskBytes() > spoolQuota {
			t.Errorf("%d blocks: post-compact disk = %d, want <= %d", blocks, store.DiskBytes(), spoolQuota)
		}
		verify("post-compact")
	}

	t.Run("20MiB", func(t *testing.T) { run(t, 20) })
	t.Run("12MiB", func(t *testing.T) { run(t, 12) })
}

// TestViewStoreNoDataRaceOnAliasedStrings documents the concurrency contract of
// spec §8.8: a block value returned by Get shares its strings with the store,
// and the store never mutates string bytes in place (Set only swaps headers), so
// a command goroutine may read the value while Update keeps mutating the store.
func TestViewStoreNoDataRaceOnAliasedStrings(t *testing.T) {
	dir := t.TempDir()
	store := newViewStore(dir, 256, 1<<20)
	defer store.Close()
	body := strings.Repeat("alias", 200)
	store.Set(vsTestBlock(0, 1, body))
	copied, ok := store.Get(0)
	if !ok {
		t.Fatal("Get(0) missing")
	}
	for i := 0; i < 20; i++ {
		store.Set(vsTestBlock(0, uint64(i+2), body+fmt.Sprint(i)))
		store.SpillUntil(256)
	}
	if copied.Text != body {
		t.Fatalf("aliased value changed: %q", copied.Text)
	}
	if got, _ := store.Get(0); !bytes.Equal([]byte(got.Text), []byte(body+"19")) {
		t.Fatalf("store content = %q", got.Text)
	}
}
