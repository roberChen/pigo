package tui

// This file covers the cached-view eviction and close-release paths of the
// sub-agent transcript inspector (spec tasks/spec-tui-subagent-display.md §8.3,
// §8.2 rule 8, §12.1; acceptance observation O4). It drives the real Model so
// the LRU cap, the defensive viewsMaxDisk ceiling (committed and pending
// stores alike), the metadata-only retention on close, and the re-sync after a
// reopen are all pinned end to end with injected small budgets.

import (
	"strings"
	"testing"
)

// evictableScript answers every target with one block large enough to spill
// under the tiny RAM budget the tests inject below.
func evictableScript() inspectorScript {
	body := textBlock(1, 1, strings.Repeat("line\n", 100))
	return blockScript(body)
}

// smallSpillBudgets injects a RAM budget tiny enough that every committed view
// spills its block into its own spool temp directory.
func smallSpillBudgets(m Model) Model {
	m.inspector.memoryBudget = 64
	m.inspector.spoolQuota = 4096
	return m
}

// TestInspectorViewLRUEvictsOldestAndDeletesSpool covers evictInspectorViews:
// opening a fifth target evicts the least recently used view, closes and
// deletes its store, and keeps the cache at inspectorMaxViews entries.
func TestInspectorViewLRUEvictsOldestAndDeletesSpool(t *testing.T) {
	m, _, spool := inspectorModel(t, evictableScript(), "a", "b", "c", "d", "e")
	m = smallSpillBudgets(m)

	for _, id := range []string{"a", "b", "c", "d", "e"} {
		m = previewReady(t, m, id)
	}
	if got := len(m.inspector.views); got != inspectorMaxViews {
		t.Fatalf("cached views = %d, want %d", got, inspectorMaxViews)
	}
	if len(m.inspector.viewOrder) != inspectorMaxViews {
		t.Fatalf("viewOrder = %v, want %d entries", m.inspector.viewOrder, inspectorMaxViews)
	}
	if _, ok := m.inspector.views["a"]; ok {
		t.Fatal("the least recently used view 'a' survived past the LRU cap")
	}
	for _, id := range []string{"b", "c", "d", "e"} {
		v := m.inspector.views[id]
		if v == nil || !v.ready || v.store == nil {
			t.Fatalf("view %q = %+v, want a committed cached view", id, v)
		}
	}
	// The evicted store's temp directory is gone: exactly one per retained view.
	if entries := spoolEntries(t, spool); len(entries) != inspectorMaxViews {
		t.Fatalf("spool entries after LRU eviction = %d, want %d (one per retained view)", len(entries), inspectorMaxViews)
	}
	if rel := m.closeInspector(retireObserved); rel == nil {
		t.Fatal("closing the inspector returned no Release")
	}
	assertSpoolEmpty(t, spool)
}

// TestInspectorEnforceViewsDiskTrimsOldestView covers the defensive
// viewsMaxDisk ceiling with injected budgets. The trim runs oldest-first,
// counts pending stores in the sum, resets trimmed views to ready=false, and
// deletes their temp files while leaving the newest view intact.
func TestInspectorEnforceViewsDiskTrimsOldestView(t *testing.T) {
	t.Run("committed views", func(t *testing.T) {
		m, _, spool := inspectorModel(t, evictableScript(), "a", "b")
		m = smallSpillBudgets(m)
		m = previewReady(t, m, "a")
		va := m.inspector.views["a"]
		vaStore := va.store
		m = previewReady(t, m, "b")
		vb := m.inspector.views["b"]
		if vaStore == nil || vb == nil || vb.store == nil {
			t.Fatal("fixture did not commit two view stores")
		}
		if entries := spoolEntries(t, spool); len(entries) != 2 {
			t.Fatalf("fixture spool entries = %d, want 2", len(entries))
		}
		// A ceiling below the summed physical size forces exactly the oldest
		// view's store to be closed; the newer view fits on its own.
		m.inspector.viewsMaxDiskSeam = vb.store.DiskBytes() + 1
		m.enforceViewsDisk()

		if !vaStore.closed {
			t.Fatal("enforceViewsDisk did not close the oldest view's store")
		}
		if va.store != nil || va.ready || va.rev != 0 || va.instance != 0 || va.pending != nil {
			t.Fatalf("trimmed view = store:%v ready:%v rev:%d instance:%d pending:%v, want reset",
				va.store, va.ready, va.rev, va.instance, va.pending)
		}
		if va.meta.desc != "desc a" {
			t.Fatalf("trimmed view lost its metadata index: desc=%q", va.meta.desc)
		}
		if vb.store == nil || !vb.ready || vb.store.closed {
			t.Fatalf("enforceViewsDisk also dropped the newest view: %+v", vb)
		}
		if entries := spoolEntries(t, spool); len(entries) != 1 {
			t.Fatalf("spool entries after trim = %d, want 1", len(entries))
		}
		if rel := m.closeInspector(retireObserved); rel == nil {
			t.Fatal("closing after trim returned no Release")
		}
		assertSpoolEmpty(t, spool)
	})

	t.Run("pending store counts toward the sum", func(t *testing.T) {
		m, _, spool, v := pendingFixture(t, true)
		if v.pending == nil || v.pending.store == nil || v.pending.store.DiskBytes() == 0 {
			t.Fatal("fixture has no spilling pending store")
		}
		// A ceiling below the pending store's own size discards it.
		m.inspector.viewsMaxDiskSeam = 1
		m.enforceViewsDisk()
		if v.pending != nil {
			t.Fatalf("enforceViewsDisk kept the over-budget pending store: %+v", v.pending)
		}
		assertSpoolEmpty(t, spool)
	})
}

// TestInspectorCloseReleasesOtherCachedViewStoresAndReopenResyncs pins the
// close contract (spec §8.2 rule 8, §8.3 release points, R5/N5-8): closing the
// inspector deletes every cached store's temp files even while other rows are
// still live, keeps only the metadata index of the other views, and a reopen
// re-syncs from Rev=0 instead of accepting Unchanged against a lost store.
func TestInspectorCloseReleasesOtherCachedViewStoresAndReopenResyncs(t *testing.T) {
	m, host, spool := inspectorModel(t, evictableScript(), "a", "b")
	m = smallSpillBudgets(m)
	m = previewReady(t, m, "a")
	va := m.inspector.views["a"]
	vaStore := va.store
	if vaStore == nil {
		t.Fatal("view a has no store")
	}
	// Derive the row index and row-source cache of a so the close assertions
	// prove they are dropped too.
	_ = m.buildViewIndex(va, 80, false)
	if len(va.order) == 0 || va.rows.total() == 0 {
		t.Fatal("fixture did not derive view a's row index")
	}
	m = previewReady(t, m, "b")
	vbStore := m.inspector.views["b"].store
	if vbStore == nil {
		t.Fatal("view b has no store")
	}
	if entries := spoolEntries(t, spool); len(entries) != 2 {
		t.Fatalf("fixture spool entries = %d, want 2", len(entries))
	}

	if rel := m.closeInspector(retireObserved); rel == nil {
		t.Fatal("closeInspector returned no Release")
	}
	assertSpoolEmpty(t, spool)
	if !vaStore.closed || !vbStore.closed {
		t.Fatalf("closeInspector left a cached store open: a=%v b=%v", vaStore.closed, vbStore.closed)
	}
	if m.inspector.views["b"] != nil {
		t.Fatal("closeInspector kept the current target's view")
	}
	// The other cached view keeps its metadata index only.
	if m.inspector.views["a"] == nil {
		t.Fatal("closeInspector dropped the other view's metadata index")
	}
	if va.store != nil || va.pending != nil || va.ready || va.rev != 0 || va.instance != 0 {
		t.Fatalf("retained metadata view = store:%v pending:%v ready:%v rev:%d instance:%d, want metadata only",
			va.store, va.pending, va.ready, va.rev, va.instance)
	}
	if va.meta.desc != "desc a" {
		t.Fatalf("retained metadata lost desc: %q", va.meta.desc)
	}
	if len(va.order) != 0 || va.rows.total() != 0 || va.cache != nil || va.sources != nil ||
		va.counted != nil || va.indexing != nil || va.bySeq != nil {
		t.Fatalf("retained view kept derived indices: order=%v rows=%d cache=%v sources=%v counted=%v indexing=%v bySeq=%v",
			va.order, va.rows.total(), va.cache, va.sources, va.counted, va.indexing, va.bySeq)
	}

	// Reopening a starts a full sync from Rev=0 rather than trusting the stale
	// metadata entry.
	cmd := m.openSubagentPreview("a")
	if cmd == nil {
		t.Fatal("reopening a closed-inspector target issued no fetch")
	}
	_ = transcriptMsgFromCmd(t, cmd)
	call := host.lastCall()
	if call.targetID != "a" {
		t.Fatalf("reopen request target = %q, want a", call.targetID)
	}
	if call.q.Rev != 0 || call.q.Instance != 0 || len(call.q.Known) != 0 || call.q.Cursor != "" {
		t.Fatalf("reopen query = %+v, want a full sync from Rev=0", call.q)
	}
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	if v := m.targetView(); v == nil || !v.ready || v.rev != 1 || v.instance != 1 || v.store == nil {
		t.Fatalf("reopened view = %+v, want a committed re-sync", v)
	}
	// The re-synced view spilled again; closing empties the spool once more.
	if len(spoolEntries(t, spool)) == 0 {
		t.Fatal("re-synced view did not spill under the tiny budget")
	}
	_ = m.closeInspector(retireObserved)
	assertSpoolEmpty(t, spool)
}
