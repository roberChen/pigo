package runtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
)

func newTranscriptFixture(t *testing.T, id, body string) (*SubAgentJobs, *subAgentDigest) {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	r := NewSubAgentJobs()
	d := newSubAgentDigest(nil, body)
	r.watchChild(id, "description", time.Unix(1, 2), d)
	t.Cleanup(r.ShutdownTranscript)
	return r, d
}

func transcriptFullBody(t *testing.T, r *SubAgentJobs, id string, q agentcore.SubAgentTranscriptQuery) agentcore.SubAgentTranscriptSnapshot {
	t.Helper()
	first, err := r.Transcript(context.Background(), id, q)
	if err != nil {
		t.Fatalf("Transcript first page: %v", err)
	}
	if q.PageBytes > 0 {
		raw, _ := json.Marshal(first)
		if len(raw) > q.PageBytes {
			t.Fatalf("first page = %d bytes, budget %d", len(raw), q.PageBytes)
		}
	}
	all := first
	all.Blocks = nil
	for _, block := range first.Blocks {
		mergeTranscriptTestBlock(&all, block)
	}
	for pages := 0; first.HasMore; pages++ {
		if pages > 200 {
			t.Fatalf("too many pages; cursor=%q next=%q blocks=%d", q.Cursor, first.NextCursor, len(first.Blocks))
		}
		if first.NextCursor == "" {
			t.Fatal("HasMore without cursor")
		}
		q.Cursor = first.NextCursor
		q.PageBytes = 99999999 // cursor fixes the original budget
		next, err := r.Transcript(context.Background(), id, q)
		if err != nil {
			t.Fatalf("Transcript continuation: %v", err)
		}
		if next.Resync || next.Unchanged {
			t.Fatalf("continuation flags = resync %v unchanged %v", next.Resync, next.Unchanged)
		}
		r.mu.Lock()
		raw, _ := json.Marshal(next)
		budget := 0
		var cur transcriptCursor
		if rawCur, decodeErr := base64.RawURLEncoding.DecodeString(q.Cursor); decodeErr == nil && json.Unmarshal(rawCur, &cur) == nil {
			if snap := r.snapshots[cur.S]; snap != nil {
				budget = snap.pageBytes
			}
		}
		r.mu.Unlock()
		if budget > 0 && len(raw) > budget {
			t.Fatalf("continuation = %d bytes, budget %d", len(raw), budget)
		}
		for _, block := range next.Blocks {
			mergeTranscriptTestBlock(&all, block)
		}
		first = next
	}
	all.HasMore, all.NextCursor = false, ""
	return all
}

func mergeTranscriptTestBlock(all *agentcore.SubAgentTranscriptSnapshot, in agentcore.SubAgentTranscriptBlock) {
	idx := -1
	for i := range all.Blocks {
		if all.Blocks[i].Seq == in.Seq {
			idx = i
			break
		}
	}
	if idx < 0 {
		all.Blocks = append(all.Blocks, in)
		return
	}
	out := &all.Blocks[idx]
	values := []*string{&out.Text, &out.Args, &out.Result, &out.Diff}
	incoming := []string{in.Text, in.Args, in.Result, in.Diff}
	starts := []int{in.TextStart, in.ArgsStart, in.ResultStart, in.DiffStart}
	presents := []bool{in.TextPresent, in.ArgsPresent, in.ResultPresent, in.DiffPresent}
	for i := range values {
		if !presents[i] {
			continue
		}
		if starts[i] == 0 {
			*values[i] = incoming[i]
		} else if starts[i] == len(*values[i]) {
			*values[i] += incoming[i]
		} else {
			panic(fmt.Sprintf("bad fragment start %d for %d bytes", starts[i], len(*values[i])))
		}
	}
	out.More = in.More
	out.TextMore, out.ArgsMore, out.ResultMore, out.DiffMore = in.TextMore, in.ArgsMore, in.ResultMore, in.DiffMore
}

func TestTranscriptFullDigestMatchesInitialAndSettledBodies(t *testing.T) {
	prior := agentcore.MessageList{
		digestUserText("prior user"),
		digestAssistant(agentcore.NewThinkingContent("think"), agentcore.NewTextContent("answer"),
			agentcore.NewToolCallContent("c1", "read", json.RawMessage(`{"path":"a"}`))),
		agentcore.ToolResultMessage{ToolCallID: "c1", ToolName: "read", Content: agentcore.ContentList{agentcore.NewTextContent("file")}, Details: map[string]string{"diff": "patch"}},
		agentcore.CompactionMessage{Summary: "summary"},
	}
	d := newSubAgentDigest(prior, "next")
	state := d.transcriptState()
	if len(state.blocks) != 6 { // user + 3 assistant contents + compaction + prompt
		t.Fatalf("full blocks = %d, want 6", len(state.blocks))
	}
	for i, block := range state.blocks {
		if block.full.Seq != block.meta.Seq || block.full.Kind != block.meta.Kind {
			t.Errorf("block %d metadata/full mismatch: %+v / %+v", i, block.meta, block.full)
		}
	}
	if got := state.blocks[0].full.Text; got != "prior user" {
		t.Errorf("user full text = %q", got)
	}
	if got := state.blocks[1].full.Text; got != "think" {
		t.Errorf("thinking full text = %q", got)
	}
	call := state.blocks[3].full
	if call.Args != `{"path":"a"}` || call.Result != "file" || call.Diff != "patch" || !call.ResultDone {
		t.Errorf("full tool call = %+v", call)
	}
	if got := state.blocks[4].full.Text; got != "summary" {
		t.Errorf("compaction text = %q", got)
	}
	if state.blocks[len(state.blocks)-1].full.Text != "next" {
		t.Error("delegated prompt missing from full digest")
	}
}

func TestTranscriptDigestPartialSettleAndInterrupted(t *testing.T) {
	d := newSubAgentDigest(nil, "work")
	call := agentcore.NewToolCallContent("call", "bash", json.RawMessage(`{"command":"ls"}`))
	d.observe(agentcore.MessageStartEvent{Message: digestAssistant(call)})
	d.observe(agentcore.MessageEndEvent{Message: digestAssistant(call)})
	state := d.transcriptState()
	full := state.blocks[1].full
	if !full.Done || full.ResultDone || full.Interrupted {
		t.Fatalf("MessageEnd call flags = done %v resultDone %v interrupted %v", full.Done, full.ResultDone, full.Interrupted)
	}
	rev := state.rev
	d.observe(agentcore.MessageEndEvent{Message: digestAssistant(call)})
	if got := d.transcriptState().rev; got != rev {
		t.Fatalf("duplicate MessageEnd rev = %d, want %d", got, rev)
	}
	d.observe(agentcore.ToolExecutionUpdateEvent{ToolCallID: "call", PartialResult: agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent("partial")}, Details: map[string]any{"diff": "partial diff"},
	}})
	state = d.transcriptState()
	full = state.blocks[1].full
	if full.Result != "partial" || full.Diff != "partial diff" || full.Interrupted || full.ResultDone {
		t.Fatalf("partial update full = %+v", full)
	}
	d.observe(agentcore.ToolExecutionUpdateEvent{ToolCallID: "call", PartialResult: agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("partial two")}}})
	d.observe(agentcore.ToolExecutionEndEvent{ToolCallID: "call", ToolName: "bash", Result: agentcore.AgentToolResult{Content: agentcore.ContentList{}}})
	state = d.transcriptState()
	full = state.blocks[1].full
	if full.Result != "" || !full.ResultDone || full.Failed || full.Interrupted {
		t.Fatalf("empty successful settle = %+v", full)
	}
	rev = state.rev
	d.observe(agentcore.ToolExecutionUpdateEvent{ToolCallID: "call", PartialResult: agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("late")}}})
	d.observe(agentcore.ToolExecutionEndEvent{ToolCallID: "call", ToolName: "bash", Result: agentcore.AgentToolResult{}})
	if got := d.transcriptState(); got.rev != rev || got.blocks[1].full.Result != "" {
		t.Fatalf("late update/repeated end mutated digest: rev %d result %q", got.rev, got.blocks[1].full.Result)
	}
	d.observe(agentcore.ToolExecutionUpdateEvent{ToolCallID: "unknown", PartialResult: agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("ignored")}}})
	if got := d.transcriptState().rev; got != rev {
		t.Fatalf("unknown update rev = %d, want %d", got, rev)
	}
	d.markDone()
	if d.transcriptState().blocks[1].full.Interrupted {
		t.Error("settled call became interrupted")
	}
}

func TestTranscriptDigestMarkDoneInterruptsOnlyRunningCall(t *testing.T) {
	d := newSubAgentDigest(nil, "work")
	call := agentcore.NewToolCallContent("running", "bash", nil)
	d.observe(agentcore.MessageStartEvent{Message: digestAssistant(call)})
	d.observe(agentcore.MessageEndEvent{Message: digestAssistant(call)})
	before := d.transcriptState()
	d.markDone()
	after := d.transcriptState()
	if !after.done || !after.blocks[1].full.Interrupted || after.rev <= before.rev {
		t.Fatalf("markDone state = done %v block %+v rev %d -> %d", after.done, after.blocks[1].full, before.rev, after.rev)
	}
	rev := after.rev
	d.markDone()
	if got := d.transcriptState().rev; got != rev {
		t.Fatalf("repeated markDone rev = %d, want %d", got, rev)
	}
}

func TestTranscriptUnchangedDeltaAndKnownAppend(t *testing.T) {
	r, d := newTranscriptFixture(t, "child", "prompt")
	d.observe(agentcore.MessageStartEvent{Message: digestAssistant(agentcore.NewTextContent("abc"))})
	first, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{})
	if err != nil || len(first.Blocks) != 2 {
		t.Fatalf("full sync = %+v, %v", first, err)
	}
	unchanged, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{Rev: first.Rev, Instance: first.Instance})
	if err != nil || !unchanged.Unchanged || unchanged.Blocks == nil {
		t.Fatalf("unchanged = %+v, %v", unchanged, err)
	}
	oldRev := first.Rev
	d.observe(agentcore.MessageUpdateEvent{Message: digestAssistant(agentcore.NewTextContent("abcdef"))})
	delta, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{
		Rev: oldRev, Instance: first.Instance,
		Known: []agentcore.SubAgentBlockVersion{{Seq: first.Blocks[1].Seq, Rev: first.Blocks[1].Rev, TextLen: 3}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if delta.Resync || delta.HasMore || len(delta.Blocks) != 1 {
		t.Fatalf("delta = %+v", delta)
	}
	block := delta.Blocks[0]
	if block.Text != "def" || block.TextStart != 3 || !block.TextPresent || block.TextMore {
		t.Fatalf("append delta = %+v", block)
	}
}

func TestTranscriptPagingExactBudgetAndUnicode(t *testing.T) {
	body := strings.Repeat("界\"\\\n\t\x01<&>\u2028", 100)
	r, _ := newTranscriptFixture(t, "child", body)
	const budget = 600
	got := transcriptFullBody(t, r, "child", agentcore.SubAgentTranscriptQuery{PageBytes: budget})
	if got.Blocks[0].Text != body {
		t.Fatalf("paged body differs: got %d bytes want %d", len(got.Blocks[0].Text), len(body))
	}
}

func TestTranscriptCursorValidationAndMaximumEncoding(t *testing.T) {
	r, _ := newTranscriptFixture(t, "child", strings.Repeat("x", 4000))
	first, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{PageBytes: 500})
	if err != nil || !first.HasMore {
		t.Fatalf("first = %+v, %v", first, err)
	}
	for _, mutate := range []func(*agentcore.SubAgentTranscriptQuery){
		func(q *agentcore.SubAgentTranscriptQuery) { q.Cursor = "bad" },
		func(q *agentcore.SubAgentTranscriptQuery) { q.WatchID = "other" },
		func(q *agentcore.SubAgentTranscriptQuery) {
			q.Cursor = encodeCursor(transcriptCursor{V: 99, S: "s-1"}, true)
		},
		func(q *agentcore.SubAgentTranscriptQuery) {
			q.Cursor = encodeCursor(transcriptCursor{V: 1, S: "s-1", M: 32}, true)
		},
	} {
		q := agentcore.SubAgentTranscriptQuery{Cursor: first.NextCursor}
		mutate(&q)
		if _, err := r.Transcript(context.Background(), "child", q); !errors.Is(err, agentcore.ErrTranscriptCursorExpired) {
			t.Errorf("cursor error = %v, want expired", err)
		}
	}
	if _, err := r.Transcript(context.Background(), "other", agentcore.SubAgentTranscriptQuery{Cursor: first.NextCursor}); !errors.Is(err, agentcore.ErrTranscriptCursorExpired) {
		t.Fatalf("cross-target cursor error = %v", err)
	}
	max := transcriptCursor{V: 1, S: "s-18446744073709551615", B: math.MaxInt32, T: math.MaxInt32, A: math.MaxInt32, R: math.MaxInt32, D: math.MaxInt32, M: 31}
	if got := len(encodeCursor(max, true)); got > agentcore.SubAgentTranscriptMaxCursorBytes {
		t.Fatalf("maximum cursor = %d bytes", got)
	}
}

func TestTranscriptPinDecisionTableAndRelease(t *testing.T) {
	r, _ := newTranscriptFixture(t, "A", strings.Repeat("a", 4000))
	d := newSubAgentDigest(nil, strings.Repeat("b", 4000))
	r.watchChild("B", "B", time.Now(), d)
	q := agentcore.SubAgentTranscriptQuery{WatchID: "W", Pin: true, PinSeq: 1, PageBytes: 500}
	a, err := r.Transcript(context.Background(), "A", q)
	if err != nil || !a.Pinned || !a.HasMore {
		t.Fatalf("pin A = %+v, %v", a, err)
	}
	oldCursor := a.NextCursor
	// Equal sequence on another target is idempotent, not a move.
	q.PinSeq = 1
	b, err := r.Transcript(context.Background(), "B", q)
	if err != nil || b.Pinned {
		t.Fatalf("equal-seq cross-target = %+v, %v", b, err)
	}
	r.mu.Lock()
	if got := r.pins["W"].targetID; got != "A" {
		t.Fatalf("pin moved to %s", got)
	}
	r.mu.Unlock()
	// A newer sequence moves the pin and invalidates A's old cursor.
	q.PinSeq = 2
	b, err = r.Transcript(context.Background(), "B", q)
	if err != nil || !b.Pinned {
		t.Fatalf("pin B = %+v, %v", b, err)
	}
	if _, err := r.Transcript(context.Background(), "A", agentcore.SubAgentTranscriptQuery{WatchID: "W", Cursor: oldCursor}); !errors.Is(err, agentcore.ErrTranscriptCursorExpired) {
		t.Fatalf("old cursor after move = %v", err)
	}
	// Stale non-Pin reads neither move the pin nor advance its sequence.
	stale := agentcore.SubAgentTranscriptQuery{WatchID: "W", PinSeq: 1}
	if _, err := r.Transcript(context.Background(), "A", stale); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	if r.pins["W"].targetID != "B" || r.pinSeqSeen["W"].seq != 2 {
		t.Fatal("stale Pin=false request changed ordering state")
	}
	r.mu.Unlock()
	// A stale release is ignored; the newer release succeeds without deleting spool.
	if _, err := r.Transcript(context.Background(), "B", agentcore.SubAgentTranscriptQuery{WatchID: "W", Release: true, PinSeq: 1}); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	_, stillPinned := r.pins["W"]
	r.mu.Unlock()
	if !stillPinned {
		t.Fatal("stale Release removed pin")
	}
	release, err := r.Transcript(context.Background(), "missing", agentcore.SubAgentTranscriptQuery{WatchID: "W", Release: true, PinSeq: 3})
	if err != nil || release.Blocks == nil || release.Pinned {
		t.Fatalf("release short circuit = %+v, %v", release, err)
	}
}

func TestTranscriptRetiredMatchesLiveAndSurvivesRelease(t *testing.T) {
	r, _ := newTranscriptFixture(t, "child", strings.Repeat("retired ", 2000))
	live := transcriptFullBody(t, r, "child", agentcore.SubAgentTranscriptQuery{PageBytes: 800, WatchID: "W", Pin: true, PinSeq: 1})
	r.unwatchChild("child")
	retired := transcriptFullBody(t, r, "child", agentcore.SubAgentTranscriptQuery{PageBytes: 800, WatchID: "W", Pin: true, PinSeq: 1})
	if len(retired.Blocks) != len(live.Blocks) || retired.Blocks[0].Text != live.Blocks[0].Text || !retired.Done {
		t.Fatalf("retired/live differ: retired=%+v live=%+v", retired, live)
	}
	r.mu.Lock()
	dir := r.spoolDir
	r.mu.Unlock()
	if dir == "" {
		t.Fatal("retirement did not freeze a spool")
	}
	if _, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{WatchID: "W", Release: true, PinSeq: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("Release deleted instance spool: %v", err)
	}
	unchanged, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{Rev: retired.Rev, Instance: retired.Instance})
	if err != nil || !unchanged.Unchanged || !unchanged.Done {
		t.Fatalf("retired unchanged = %+v, %v", unchanged, err)
	}
}

func TestTranscriptSpoolFitRehydrateAndLiveCapped(t *testing.T) {
	r, d := newTranscriptFixture(t, "child", "prompt")
	r.childBudget = 16
	r.aggregateBudget = 16
	r.activeBlockCap = 8
	d.setOwner(r)
	d.observe(agentcore.MessageStartEvent{Message: digestAssistant(agentcore.NewTextContent("0123456789abcdefghijklmnopqrstuvwxyz"))})
	d.fit(16)
	state := d.transcriptState()
	d.mu.Lock()
	resident := d.bytes
	d.mu.Unlock()
	if !state.blocks[1].full.LiveCapped || len(state.blocks[1].full.Text) > 8 || resident > 16 {
		t.Fatalf("active fit = bytes %d block %+v", resident, state.blocks[1].full)
	}
	final := digestAssistant(agentcore.NewTextContent("authoritative full body"))
	d.observe(agentcore.MessageEndEvent{Message: final})
	d.fit(16)
	state = d.transcriptState()
	if state.blocks[1].full.LiveCapped {
		t.Fatal("authoritative settle retained LiveCapped")
	}
	got := transcriptFullBody(t, r, "child", agentcore.SubAgentTranscriptQuery{})
	if got.Blocks[1].Text != "authoritative full body" {
		t.Fatalf("rehydrated text = %q", got.Blocks[1].Text)
	}
}

func TestTranscriptJSONEscapeDifferential(t *testing.T) {
	// Every C0 control plus the explicit two-byte escapes, HTML-sensitive runes,
	// U+2028/U+2029, valid U+FFFD, isolated invalid bytes and mixed strings. The
	// accounting must equal encoding/json byte for byte for the whole string and
	// for every production cursor boundary (DecodeRuneInString step; an invalid
	// byte consumes one byte and also satisfies utf8.RuneStart).
	controls := make([]byte, 0x20)
	for b := 0; b < 0x20; b++ {
		controls[b] = byte(b)
	}
	values := []string{
		"ascii", "界😀", "\"\\\b\f\n\r\t", string(controls), "<>&", "\u2028\u2029",
		string([]byte{0xff}), "\ufffd", string([]byte{0xff, 0xfe}),
		"A\xffB", "mixed \x00<\b\f&>\u2028\xff\ufffd end", "",
	}
	for _, value := range values {
		_, spans := scanEscapes(value)
		if got := jsonStringLen(value); got+2 != len(mustMarshalJSON(t, value)) {
			t.Fatalf("whole string %q accounted %d, marshal %d", value, got+2, len(mustMarshalJSON(t, value)))
		}
		for off := 0; off <= len(value); {
			raw := mustMarshalJSON(t, value[:off])
			if got := jsonStringLenWithSpans(off, spans) + 2; got != len(raw) {
				t.Fatalf("prefix %q:%d accounted %d, marshal %d", value, off, got, len(raw))
			}
			if off == len(value) {
				break
			}
			_, size := utf8.DecodeRuneInString(value[off:])
			off += size
		}
		for i := 0; i < len(value); {
			out, consumed := jsonEscapeAt(value, i)
			if consumed <= 0 || out <= 0 {
				t.Fatal("jsonEscapeAt made no progress")
			}
			i += consumed
		}
	}
}

func mustMarshalJSON(t *testing.T, value string) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestTranscriptPinFullDoesNotEvict(t *testing.T) {
	r, _ := newTranscriptFixture(t, "child", "body")
	for i := 0; i < agentcore.SubAgentPinMax+1; i++ {
		watch := fmt.Sprintf("w-%d", i)
		got, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{WatchID: watch, Pin: true, PinSeq: 1})
		if err != nil {
			t.Fatal(err)
		}
		if got.Pinned != (i < agentcore.SubAgentPinMax) {
			t.Fatalf("pin %d = %v", i, got.Pinned)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.pins) != agentcore.SubAgentPinMax {
		t.Fatalf("pins = %d", len(r.pins))
	}
}

func TestTranscriptWatchHistoryBounded(t *testing.T) {
	r, _ := newTranscriptFixture(t, "child", "body")
	for i := 0; i < 30; i++ {
		if _, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{WatchID: fmt.Sprintf("w%d", i), Release: true, PinSeq: 1}); err != nil {
			t.Fatal(err)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.releasedAt) > 16 || len(r.pinSeqSeen) > 16 {
		t.Fatalf("watch history = released %d seen %d", len(r.releasedAt), len(r.pinSeqSeen))
	}
}

func TestTranscriptSpoolReaperAndShutdown(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	r := NewSubAgentJobs()
	d := newSubAgentDigest(nil, "body")
	r.watchChild("child", "desc", time.Now(), d)
	r.unwatchChild("child")
	r.mu.Lock()
	dir, lockPath := r.spoolDir, r.spoolDirLock.path
	r.mu.Unlock()
	if dir == "" {
		t.Fatal("no spool created")
	}
	r.releaseSpoolLockForTest()
	old := time.Now().Add(-2 * agentcore.SubAgentSpoolReapGrace)
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatal(err)
	}
	other := NewSubAgentJobs()
	other.watchChild("other", "other", time.Now(), newSubAgentDigest(nil, "body"))
	other.unwatchChild("other")
	defer other.ShutdownTranscript()
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan dir still exists: %v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan lock still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "subagent-spool")); err != nil {
		t.Fatalf("spool root removed: %v", err)
	}
}

func TestTranscriptShutdownFailureKeepsLockForReaper(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	r := NewSubAgentJobs()
	d := newSubAgentDigest(nil, "body")
	r.watchChild("child", "desc", time.Now(), d)
	r.unwatchChild("child")
	r.mu.Lock()
	dir, lockPath := r.spoolDir, r.spoolDirLock.path
	r.spoolRemoveAll = func(string) error { return errors.New("injected") }
	r.mu.Unlock()
	r.ShutdownTranscript()
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("failed shutdown removed dir: %v", err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("failed shutdown removed lock: %v", err)
	}
	lock, _, err := openSpoolLock(lockPath, false)
	if err != nil {
		t.Fatalf("shutdown left OS lock held: %v", err)
	}
	_ = lock.release()
}

func TestTranscriptConcurrentPinOrdering(t *testing.T) {
	r, _ := newTranscriptFixture(t, "A", "A")
	r.watchChild("B", "B", time.Now(), newSubAgentDigest(nil, "B"))
	var wg sync.WaitGroup
	for _, target := range []struct {
		id  string
		seq uint64
	}{{"A", 1}, {"B", 2}} {
		wg.Add(1)
		go func(target struct {
			id  string
			seq uint64
		}) {
			defer wg.Done()
			_, _ = r.Transcript(context.Background(), target.id, agentcore.SubAgentTranscriptQuery{WatchID: "W", Pin: true, PinSeq: target.seq})
		}(target)
	}
	wg.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pins["W"].targetID != "B" || r.pinSeqSeen["W"].seq != 2 {
		t.Fatalf("final ordering = %+v / %+v", r.pins["W"], r.pinSeqSeen["W"])
	}
}

func TestTranscriptDeltaOverBudgetDoesNotReadSpool(t *testing.T) {
	r, d := newTranscriptFixture(t, "child", strings.Repeat("p", 1200))
	d.observe(agentcore.MessageStartEvent{Message: digestAssistant(agentcore.NewTextContent("first"))})
	first, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{})
	if err != nil {
		t.Fatal(err)
	}
	d.observe(agentcore.MessageEndEvent{Message: digestAssistant(agentcore.NewTextContent("first"))})
	d.fit(0) // settle and spill both blocks
	before := r.spoolReads.Load()
	// An unchanged query always has zero reads; a large delta from an older rev
	// must reject by metadata before attempting a read.
	state := d.transcriptState()
	blocks := snapshotBlocksFromDigest(state.blocks)
	base := snapshotForState("child", state, false)
	_, size, err := r.buildDelta(context.Background(), base, state, blocks, agentcore.SubAgentTranscriptQuery{Rev: 1, Instance: first.Instance}, 500)
	if !errors.Is(err, agentcore.ErrTranscriptTooLarge) || size <= 500 {
		t.Fatalf("delta estimate = size %d err %v", size, err)
	}
	if got := r.spoolReads.Load(); got != before {
		t.Fatalf("over-budget delta read %d spool records", got-before)
	}
}

func TestTranscriptSpoolQuotaAndDeadByteCompaction(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	r := NewSubAgentJobs()
	r.spoolQuota = 8192
	r.spoolReserve = 1024
	t.Cleanup(r.ShutdownTranscript)
	full := agentcore.SubAgentTranscriptBlock{Seq: 1, Rev: 1, Done: true, ResultDone: true, Result: strings.Repeat("a", 512)}
	ref, err := r.appendBody(1, full, false)
	if err != nil || ref == nil {
		t.Fatalf("appendBody: %v", err)
	}
	r.mu.Lock()
	if r.spools[1].deadBytes != 0 {
		t.Fatal("single write created dead bytes")
	}
	ref.instanceOwned = false
	r.markDeadLocked(ref)
	spool := r.spools[1]
	if spool.deadBytes == 0 {
		t.Fatal("released unowned record not marked dead")
	}
	r.mu.Unlock()
	if err := r.compactSpool(1); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	if r.spoolBytes != 0 || spool.deadBytes != 0 || spool.fileSize != 0 {
		t.Fatalf("compaction accounting = spoolBytes %d dead %d size %d", r.spoolBytes, spool.deadBytes, spool.fileSize)
	}
	r.mu.Unlock()
	// Once the reserved live ceiling is full, a high-priority retired freeze can
	// still consume the reserve rather than being starved by live overflow.
	for i := 2; i < 20; i++ {
		_, _ = r.appendBody(uint64(i), full, false)
	}
	r.mu.Lock()
	used := r.spoolBytes
	r.mu.Unlock()
	if used > 8192-1024 {
		t.Fatalf("live writes consumed reserve: %d", used)
	}
	if _, err := r.appendBody(100, full, true); err != nil {
		t.Fatalf("priority write could not use reserve: %v", err)
	}
}

func TestTranscriptSinglePageDoesNotFreeze(t *testing.T) {
	r, _ := newTranscriptFixture(t, "child", "small")
	before := r.spoolWrites.Load()
	if _, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{}); err != nil {
		t.Fatal(err)
	}
	if got := r.spoolWrites.Load(); got != before {
		t.Fatalf("single-page full sync wrote %d records", got-before)
	}
}

func TestTranscriptSameIDReuseInvalidatesOldInstanceAndCursor(t *testing.T) {
	r, _ := newTranscriptFixture(t, "child", strings.Repeat("old", 1000))
	first, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{PageBytes: 500, WatchID: "W", Pin: true, PinSeq: 1})
	if err != nil || !first.HasMore {
		t.Fatalf("first = %+v, %v", first, err)
	}
	oldCursor := first.NextCursor
	r.unwatchChild("child")
	r.watchChild("child", "new", time.Now(), newSubAgentDigest(nil, "new"))
	fresh, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{Rev: first.Rev, Instance: first.Instance})
	if err != nil || !fresh.Resync || fresh.Instance == first.Instance {
		t.Fatalf("reused instance = %+v, %v", fresh, err)
	}
	if _, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{Cursor: oldCursor, WatchID: "W"}); !errors.Is(err, agentcore.ErrTranscriptCursorExpired) {
		t.Fatalf("old cursor = %v", err)
	}
}

func TestTranscriptReleaseAndLatePinSuppression(t *testing.T) {
	r, _ := newTranscriptFixture(t, "A", "A")
	r.watchChild("B", "B", time.Now(), newSubAgentDigest(nil, "B"))
	if _, err := r.Transcript(context.Background(), "A", agentcore.SubAgentTranscriptQuery{WatchID: "W", Release: true, Pin: true, PinSeq: 4}); err != nil {
		t.Fatal(err)
	}
	late, err := r.Transcript(context.Background(), "A", agentcore.SubAgentTranscriptQuery{WatchID: "W", Pin: true, PinSeq: 4})
	if err != nil || late.Pinned {
		t.Fatalf("late pin = %+v, %v", late, err)
	}
	newer, err := r.Transcript(context.Background(), "B", agentcore.SubAgentTranscriptQuery{WatchID: "W", Pin: true, PinSeq: 5})
	if err != nil || !newer.Pinned {
		t.Fatalf("newer pin = %+v, %v", newer, err)
	}
	// Legacy clients are suppressed only for the released target.
	if _, err := r.Transcript(context.Background(), "B", agentcore.SubAgentTranscriptQuery{WatchID: "legacy", Release: true}); err != nil {
		t.Fatal(err)
	}
	other, err := r.Transcript(context.Background(), "A", agentcore.SubAgentTranscriptQuery{WatchID: "legacy", Pin: true})
	if err != nil || !other.Pinned {
		t.Fatalf("legacy other target = %+v, %v", other, err)
	}
}

func TestTranscriptUnprotectedSnapshotCapacity(t *testing.T) {
	r, _ := newTranscriptFixture(t, "child", strings.Repeat("x", 20000))
	firsts := make([]agentcore.SubAgentTranscriptSnapshot, 0, 12)
	for i := 0; i < 12; i++ {
		page, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{PageBytes: 500})
		if err != nil || !page.HasMore {
			t.Fatalf("full sync %d = %+v, %v", i, page, err)
		}
		firsts = append(firsts, page)
	}
	r.mu.Lock()
	count := len(r.snapshots)
	r.mu.Unlock()
	if count > agentcore.SubAgentSnapshotCap {
		t.Fatalf("unprotected snapshots = %d", count)
	}
	if _, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{Cursor: firsts[0].NextCursor}); !errors.Is(err, agentcore.ErrTranscriptCursorExpired) {
		t.Fatalf("evicted cursor = %v", err)
	}
}

func TestTranscriptCursorRetryIdempotentAndTTLRefresh(t *testing.T) {
	r, _ := newTranscriptFixture(t, "child", strings.Repeat("x", 3000))
	now := time.Now()
	r.now = func() time.Time { return now }
	first, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{PageBytes: 500})
	if err != nil || !first.HasMore {
		t.Fatal(err)
	}
	q := agentcore.SubAgentTranscriptQuery{Cursor: first.NextCursor}
	one, err := r.Transcript(context.Background(), "child", q)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(agentcore.SubAgentSnapshotTTL - time.Second)
	two, err := r.Transcript(context.Background(), "child", q)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(one)
	b, _ := json.Marshal(two)
	if string(a) != string(b) {
		t.Fatal("same cursor returned different page")
	}
	now = now.Add(agentcore.SubAgentSnapshotTTL - time.Second)
	if _, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{Cursor: two.NextCursor}); err != nil {
		t.Fatalf("TTL was not refreshed by continuation: %v", err)
	}
}

func TestTranscriptUnpinnedWatchCursorAndStaleSnapshotProtection(t *testing.T) {
	r, _ := newTranscriptFixture(t, "child", strings.Repeat("x", 5000))
	first, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{WatchID: "W", PageBytes: 500})
	if err != nil || !first.HasMore {
		t.Fatal(err)
	}
	if _, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{WatchID: "W", Cursor: first.NextCursor}); err != nil {
		t.Fatalf("unpinned same-watch continuation: %v", err)
	}
	if _, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{WatchID: "other", Cursor: first.NextCursor}); !errors.Is(err, agentcore.ErrTranscriptCursorExpired) {
		t.Fatalf("cross-watch cursor = %v", err)
	}
	r.mu.Lock()
	key := ""
	for k, snap := range r.snapshots {
		if snap.watchID == "W" {
			key = k
		}
	}
	r.mu.Unlock()
	if key == "" {
		t.Fatal("missing unpinned viewer snapshot")
	}
	// A legitimate new sequence moves the pin and intentionally evicts the old
	// target's snapshot. A repeat cross-target request must not delete the
	// current target's snapshot created by a different, unpinned viewer request.
	r.watchChild("new", "new", time.Now(), newSubAgentDigest(nil, strings.Repeat("n", 5000)))
	if _, err := r.Transcript(context.Background(), "new", agentcore.SubAgentTranscriptQuery{WatchID: "W", Pin: true, PinSeq: 2, PageBytes: 500}); err != nil {
		t.Fatal(err)
	}
	current, err := r.Transcript(context.Background(), "new", agentcore.SubAgentTranscriptQuery{WatchID: "other", PageBytes: 500})
	if err != nil || !current.HasMore {
		t.Fatal(err)
	}
	r.mu.Lock()
	currentKey := ""
	for k, snap := range r.snapshots {
		if snap.watchID == "other" {
			currentKey = k
		}
	}
	r.mu.Unlock()
	if _, err := r.Transcript(context.Background(), "new", agentcore.SubAgentTranscriptQuery{WatchID: "W", Pin: true, PinSeq: 2, PageBytes: 500}); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	_, oldExists := r.snapshots[key]
	_, currentExists := r.snapshots[currentKey]
	r.mu.Unlock()
	if oldExists {
		t.Fatal("legitimate target move retained old snapshot")
	}
	if !currentExists {
		t.Fatal("repeat request deleted current-target snapshot")
	}
}

func TestTranscriptConcurrentAppendReadAndCompaction(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	r := NewSubAgentJobs()
	t.Cleanup(r.ShutdownTranscript)
	const writers = 4
	const each = 20
	var wg sync.WaitGroup
	errs := make(chan error, writers*2)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				body := agentcore.SubAgentTranscriptBlock{Seq: w*each + i + 1, Rev: 1, Done: true, Text: fmt.Sprintf("%d/%d:%s", w, i, strings.Repeat("x", 100+i))}
				ref, err := r.appendBody(1, body, true)
				if err != nil {
					errs <- err
					return
				}
				got, err := r.readBody(context.Background(), ref)
				if err != nil || got.Text != body.Text {
					errs <- fmt.Errorf("read %d/%d: %v", w, i, err)
					return
				}
			}
		}(w)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			if err := r.compactSpool(1); err != nil {
				errs <- err
				return
			}
			time.Sleep(time.Microsecond)
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	r.mu.Lock()
	if len(r.spoolIndex) != writers*each {
		t.Fatalf("index records = %d", len(r.spoolIndex))
	}
	refs := make([]*spoolRef, 0, len(r.spoolIndex))
	for _, ref := range r.spoolIndex {
		refs = append(refs, ref)
	}
	r.mu.Unlock()
	for _, ref := range refs {
		if _, err := r.readBody(context.Background(), ref); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTranscriptActiveCapIndependentOfAggregateBudget(t *testing.T) {
	d := newSubAgentDigest(nil, "prompt")
	d.observe(agentcore.MessageStartEvent{Message: digestAssistant(agentcore.NewTextContent(strings.Repeat("x", 100)))})
	d.fit(1 << 20)
	d.mu.Lock()
	owner := d.owner
	d.mu.Unlock()
	if owner != nil {
		t.Fatal("unexpected owner")
	}
	// The default 2 MiB cap is not exceeded by this small standalone fixture;
	// directly exercise its configurable registry seam in the owning case.
	r := NewSubAgentJobs()
	r.activeBlockCap = 16
	t.Setenv("PIGO_HOME", t.TempDir())
	t.Cleanup(r.ShutdownTranscript)
	r.watchChild("child", "child", time.Now(), d)
	d.fit(1 << 20)
	state := d.transcriptState()
	if !state.blocks[len(state.blocks)-1].full.LiveCapped || len(state.blocks[len(state.blocks)-1].full.Text) > 16 {
		t.Fatalf("active cap not applied independently: %+v", state.blocks[len(state.blocks)-1].full)
	}
}

func TestTranscriptProtectedSnapshotSurvivesRetiredEviction(t *testing.T) {
	r, _ := newTranscriptFixture(t, "child", strings.Repeat("x", 4000))
	first, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{WatchID: "W", Pin: true, PinSeq: 1, PageBytes: 500})
	if err != nil || !first.HasMore {
		t.Fatal(err)
	}
	r.unwatchChild("child")
	r.mu.Lock()
	r.removeRetiredLocked("child")
	r.mu.Unlock()
	r.removeSpoolPaths()
	// Continue the immutable protected snapshot even though the public retired
	// entry is gone; its shared records and offsets must remain valid.
	for cur := first.NextCursor; cur != ""; {
		page, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{WatchID: "W", Pin: true, PinSeq: 1, Cursor: cur})
		if err != nil {
			t.Fatal(err)
		}
		cur = page.NextCursor
	}
}

func TestTranscriptSpoolRecordDedupAndFinalRefReclaim(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	r := NewSubAgentJobs()
	t.Cleanup(r.ShutdownTranscript)
	body := agentcore.SubAgentTranscriptBlock{Seq: 1, Rev: 1, Text: strings.Repeat("x", 1000)}
	a, err := r.appendBody(1, body, true)
	if err != nil {
		t.Fatal(err)
	}
	before := r.spoolWrites.Load()
	b, err := r.appendBodyContext(context.Background(), 1, body, true, true)
	if err != nil || a != b || r.spoolWrites.Load() != before {
		t.Fatalf("dedup = %p/%p writes %d/%d err %v", a, b, before, r.spoolWrites.Load(), err)
	}
	r.mu.Lock()
	a.instanceOwned = false
	r.releaseSnapshotRef(a)
	spool := r.spools[1]
	if spool.deadBytes == 0 {
		t.Fatal("final ref did not become dead")
	}
	r.mu.Unlock()
	r.removeSpoolPaths()
	r.mu.Lock()
	if r.spoolBytes != 0 || len(r.spoolIndex) != 0 {
		t.Fatalf("final ref occupancy = %d index %d", r.spoolBytes, len(r.spoolIndex))
	}
	r.mu.Unlock()
}

func TestTranscriptReaperFailedPriorAndMissingLock(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	old := now.Add(-2 * agentcore.SubAgentSpoolReapGrace)
	// A directory left by a failed prior reap must still be removed even though
	// its original jobs-<id> directory no longer exists.
	base := "jobs-prior"
	reap := filepath.Join(root, base+".reap-1")
	if err := os.Mkdir(reap, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reap, "1.jsonl"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(root, base+".lock")
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatal(err)
	}
	reapOrphanSpoolDirs(root, now)
	if _, err := os.Stat(reap); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("prior reap remains: %v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("prior lock remains: %v", err)
	}
	// Missing lock is never proof of death, even for a very old directory.
	missing := filepath.Join(root, "jobs-missing")
	if err := os.Mkdir(missing, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(missing, old, old); err != nil {
		t.Fatal(err)
	}
	reapOrphanSpoolDirs(root, now)
	if _, err := os.Stat(missing); err != nil {
		t.Fatalf("missing-lock directory removed: %v", err)
	}
}

func TestTranscriptReaperGraceAndLiveLockNegativeControls(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	for _, tc := range []struct {
		name string
		age  time.Duration
		live bool
	}{{"young", agentcore.SubAgentSpoolReapGrace / 2, false}, {"live", 2 * agentcore.SubAgentSpoolReapGrace, true}} {
		t.Run(tc.name, func(t *testing.T) {
			base := "jobs-" + tc.name
			dir := filepath.Join(root, base)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			lockPath := filepath.Join(root, base+".lock")
			if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			old := now.Add(-tc.age)
			if err := os.Chtimes(lockPath, old, old); err != nil {
				t.Fatal(err)
			}
			var live *spoolFileLock
			if tc.live {
				var err error
				live, _, err = openSpoolLock(lockPath, false)
				if err != nil {
					t.Fatal(err)
				}
				defer live.release()
			}
			reapOrphanSpoolDirs(root, now)
			if _, err := os.Stat(dir); err != nil {
				t.Fatalf("live/young directory removed: %v", err)
			}
		})
	}
}

func TestTranscriptSpoolReadFailureIsOmittedNotEmpty(t *testing.T) {
	r, d := newTranscriptFixture(t, "child", strings.Repeat("x", 5000))
	d.observe(agentcore.MessageStartEvent{Message: digestAssistant(agentcore.NewTextContent(strings.Repeat("y", 1000)))})
	d.observe(agentcore.MessageEndEvent{Message: digestAssistant(agentcore.NewTextContent(strings.Repeat("y", 1000)))})
	d.fit(0)
	r.mu.Lock()
	var refs []*spoolRef
	for _, ref := range r.spoolIndex {
		refs = append(refs, ref)
	}
	r.mu.Unlock()
	if len(refs) == 0 {
		t.Fatal("no spilled body")
	}
	for _, ref := range refs {
		r.mu.Lock()
		spool := r.spools[ref.key.instance]
		path := spool.path
		r.mu.Unlock()
		if err := os.WriteFile(path, []byte("not json\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	page, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{Rev: 0})
	if err != nil {
		t.Fatal(err)
	}
	omitted := 0
	for _, block := range page.Blocks {
		if block.Omitted {
			omitted++
			if block.Text != "" || block.Result != "" || block.TextPresent || block.ResultPresent {
				t.Fatalf("omitted block has misleading content: %+v", block)
			}
		}
	}
	if omitted == 0 {
		t.Fatalf("read failure was silently returned as complete: %+v", page.Blocks)
	}
}

func TestTranscriptPageSizerDifferential(t *testing.T) {
	page := agentcore.SubAgentTranscriptSnapshot{ID: "child", Instance: 3, Rev: 9,
		Description: "desc<>&", Activity: "act", StartedAt: time.Unix(1, 2).UTC(),
		Blocks: []agentcore.SubAgentTranscriptBlock{}, Resync: true}
	sizer := newTranscriptPageSizer(page)
	for i := 0; i < 12; i++ {
		block := agentcore.SubAgentTranscriptBlock{Seq: i + 1, Rev: uint64(i + 2), Kind: "text",
			Text: strings.Repeat("x", i) + "<\n\u2028", TextPresent: true,
			TextMore: i%2 == 0, More: i%3 == 0, Done: i%2 == 1}
		candidate := page
		candidate.HasMore = true
		candidate.NextCursor = encodeCursor(transcriptCursor{V: 1, S: "s-1", B: i + 1, T: i, M: 17}, true)
		size, ok := sizer.candidate(candidate, block)
		candidate.Blocks = append(append([]agentcore.SubAgentTranscriptBlock(nil), page.Blocks...), block)
		raw, err := json.Marshal(candidate)
		if err != nil || !ok || size != len(raw) {
			t.Fatalf("candidate %d accounted=%d actual=%d ok=%v err=%v", i, size, len(raw), ok, err)
		}
		sizer.commitTail()
		page = candidate
	}
}

func TestTranscriptConcurrentSlotCancellation(t *testing.T) {
	r, _ := newTranscriptFixture(t, "child", "body")
	// Occupy both non-cursor slots explicitly to make the scheduling assertion
	// deterministic and independent of filesystem speed.
	r.transcriptSlots <- struct{}{}
	r.transcriptSlots <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := r.Transcript(ctx, "child", agentcore.SubAgentTranscriptQuery{})
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("third request error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled request remained blocked on transcript slot")
	}
	<-r.transcriptSlots
	<-r.transcriptSlots
}

func TestTranscriptCursorRawJSONRoundTrip(t *testing.T) {
	cur := transcriptCursor{V: 1, S: "s-1", B: 1, T: 2, M: 17}
	encoded := encodeCursor(cur, true)
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	var got transcriptCursor
	if err := json.Unmarshal(raw, &got); err != nil || got != cur {
		t.Fatalf("cursor roundtrip = %+v, %v", got, err)
	}
}

// TestTranscriptConcurrentFitRegistrationAndEvents drives the child event path
// and registry-wide refits at the same time. The digest's owner is published by
// watchChild (r.mu -> d.mu) and fit passes must serialize per digest; without
// that, two fits on one digest race on owner and can both spill the same block.
func TestTranscriptConcurrentFitRegistrationAndEvents(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	r := NewSubAgentJobs()
	r.childBudget = 1024
	r.aggregateBudget = 1024
	t.Cleanup(r.ShutdownTranscript)
	d := newSubAgentDigest(nil, "prompt")
	r.watchChild("child", "description", time.Unix(1, 2), d)
	peer := func() *subAgentDigest {
		return newSubAgentDigest(nil, strings.Repeat("p", 512))
	}
	r.watchChild("peer", "peer", time.Unix(1, 2), peer())

	const iterations = 40
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			msg := digestAssistant(agentcore.NewTextContent(strings.Repeat("x", 400)))
			d.observe(agentcore.MessageStartEvent{Message: msg})
			r.fitLiveDigest("child", d)
			d.observe(agentcore.MessageEndEvent{Message: msg})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			r.unwatchChild("peer")
			r.watchChild("peer", "peer", time.Unix(1, 2), peer())
			r.fitAllLive()
		}
	}()
	wg.Wait()

	page, err := r.Transcript(context.Background(), "child", agentcore.SubAgentTranscriptQuery{})
	if err != nil {
		t.Fatalf("Transcript after concurrent fits: %v", err)
	}
	if len(page.Blocks) < 2 {
		t.Fatalf("child transcript lost blocks across concurrent fits: %d", len(page.Blocks))
	}
}
