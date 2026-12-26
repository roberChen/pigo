// This file is the independent test of the host's compaction streaming face:
// the translator turns an agentcore.CompactionProgressEvent into a
// CompactionProgress frame carrying the run id and a deep-cloned Content list,
// a manual /compact streams CompactionProgress frames (empty RunID, Attempt 1)
// followed by its existing Compaction frame and never a CompactionStart, and a
// manual /rebuild streams the same frames only on its no-checkpoint fallback.
package agenthost

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
)

// cumulativeHostProvider streams thinking and text in growing cumulative
// partials, so a compaction or rebuild summarization has snapshots to forward.
type cumulativeHostProvider struct {
	thinkingChunks []string
	textChunks     []string
	calls          int
}

func (p *cumulativeHostProvider) Name() string             { return "cumulative-host" }
func (p *cumulativeHostProvider) Models() []provider.Model { return nil }

func (p *cumulativeHostProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.calls++
	finalText := strings.Join(p.textChunks, "")
	final := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent(finalText)},
	}
	s := provider.NewAssistantMessageEventStream(len(p.thinkingChunks) + len(p.textChunks) + 3)
	go func() {
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}})
		var thinkSoFar strings.Builder
		for _, chunk := range p.thinkingChunks {
			thinkSoFar.WriteString(chunk)
			_ = s.Emit(ctx, provider.StreamThinkingEvent{Partial: agentcore.AssistantMessage{
				RoleField: agentcore.RoleAssistant,
				Content:   agentcore.ContentList{agentcore.NewThinkingContent(thinkSoFar.String())},
			}})
		}
		thinking := thinkSoFar.String()
		var textSoFar strings.Builder
		for _, chunk := range p.textChunks {
			textSoFar.WriteString(chunk)
			_ = s.Emit(ctx, provider.StreamTextEvent{Partial: agentcore.AssistantMessage{
				RoleField: agentcore.RoleAssistant,
				Content: agentcore.ContentList{
					agentcore.NewThinkingContent(thinking),
					agentcore.NewTextContent(textSoFar.String()),
				},
			}})
		}
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
		s.Close()
	}()
	return s, nil
}

// progressFramesOf returns every CompactionProgress frame in arrival order.
func progressFramesOf(frames []Event) []CompactionProgress {
	var out []CompactionProgress
	for _, ev := range frames {
		if cp, ok := ev.(CompactionProgress); ok {
			out = append(out, cp)
		}
	}
	return out
}

// TestTranslateCompactionProgressFrameIsIndependent proves the translator
// boundary copies the ordered Content list (and its raw tool-call argument
// bytes) so an agentcore event mutated after translation cannot rewrite the
// frame a front-end keeps.
func TestTranslateCompactionProgressFrameIsIndependent(t *testing.T) {
	tr, got := collect("run-42")
	args := json.RawMessage(`{"path":"a.go"}`)
	content := agentcore.ContentList{
		agentcore.NewThinkingContent("step 1"),
		agentcore.NewTextContent("partial"),
		agentcore.NewToolCallContent("c1", "read", args),
	}
	tr.OnEvent(agentcore.CompactionProgressEvent{
		Attempt:  3,
		Thinking: "step 1",
		Text:     "partial",
		Content:  content,
	})
	if len(*got) != 1 {
		t.Fatalf("frames = %d, want 1: %#v", len(*got), *got)
	}
	frame := (*got)[0]
	cp, ok := frame.(CompactionProgress)
	if !ok {
		t.Fatalf("frame = %T, want CompactionProgress", frame)
	}
	if cp.RunID != "run-42" {
		t.Errorf("RunID = %q, want run-42", cp.RunID)
	}
	if cp.Attempt != 3 || cp.Thinking != "step 1" || cp.Text != "partial" {
		t.Errorf("frame = %+v, want attempt 3 / step 1 / partial", cp)
	}
	if len(cp.Content) != 3 {
		t.Fatalf("Content = %d blocks, want 3", len(cp.Content))
	}
	// Rewrite the source list and its argument bytes after translation.
	content[0] = agentcore.NewThinkingContent("mutated")
	content[2] = agentcore.NewToolCallContent("c1", "read", json.RawMessage(`{"path":"z.go"}`))
	args[0] = 'X'
	if tc, ok := cp.Content[0].(agentcore.ThinkingContent); !ok || tc.Thinking != "step 1" {
		t.Errorf("frame Content[0] = %#v, want step 1 (clone leaked)", cp.Content[0])
	}
	if tool, ok := cp.Content[2].(agentcore.ToolCallContent); !ok || string(tool.Arguments) != `{"path":"a.go"}` {
		t.Errorf("frame Content[2] = %#v, want the original argument bytes", cp.Content[2])
	}

	// A progress event with no content still translates (an empty snapshot is a
	// valid frame: a front-end may render the attempt's start).
	tr2, got2 := collect("run-43")
	tr2.OnEvent(agentcore.CompactionProgressEvent{Attempt: 1})
	if len(*got2) != 1 {
		t.Fatalf("empty-content event produced %d frames, want 1", len(*got2))
	}
	if cp2, ok := (*got2)[0].(CompactionProgress); !ok || cp2.Attempt != 1 || len(cp2.Content) != 0 {
		t.Fatalf("empty-content frame = %#v", (*got2)[0])
	}
}

// TestManualCompactProgressFramesOrderAndShape proves the manual /compact frame
// stream: CompactionProgress frames (RunID empty, Attempt 1) whose snapshots
// are cumulative and whose last one carries the full summary, then the existing
// Compaction{RunID: ""} result — with no CompactionStart anywhere.
func TestManualCompactProgressFramesOrderAndShape(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := &cumulativeHostProvider{
		thinkingChunks: []string{"weigh", "ing"},
		textChunks:     []string{"## Goal\n", "folded summary"},
	}
	h, err := New(Spec{Model: "test-model", ProviderName: "fake", Provider: prov}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)
	hh.binding.agentCtx.Messages = fatMessages(40, 4000)

	if _, err := hh.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	waitFor(t, "the manual compaction result frame", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Compaction); return ok }) >= 1
	})
	if prov.calls != 1 {
		t.Fatalf("provider calls = %d, want 1 summarization call", prov.calls)
	}
	frames := log.snapshot()

	var progress []CompactionProgress
	compactionAt, progressAt, startAt := -1, -1, -1
	for i, ev := range frames {
		switch f := ev.(type) {
		case CompactionProgress:
			progress = append(progress, f)
			if progressAt < 0 {
				progressAt = i
			}
		case CompactionStart:
			if startAt < 0 {
				startAt = i
			}
		case Compaction:
			if compactionAt < 0 {
				compactionAt = i
			}
		}
	}
	if startAt >= 0 {
		t.Fatalf("manual /compact must not emit CompactionStart; frame stream = %v", frameKinds(frames))
	}
	if len(progress) != 4 {
		t.Fatalf("CompactionProgress frames = %d, want 4: %+v", len(progress), progress)
	}
	if !(progressAt >= 0 && progressAt < compactionAt) {
		t.Fatalf("frame order = progress@%d compaction@%d, want progress before the result", progressAt, compactionAt)
	}
	want := []struct {
		thinking, text string
	}{
		{"weigh", ""},
		{"weighing", ""},
		{"weighing", "## Goal\n"},
		{"weighing", "## Goal\nfolded summary"},
	}
	for i, w := range want {
		p := progress[i]
		if p.RunID != "" {
			t.Errorf("progress[%d].RunID = %q, want empty for a manual compaction", i, p.RunID)
		}
		if p.Attempt != 1 {
			t.Errorf("progress[%d].Attempt = %d, want 1", i, p.Attempt)
		}
		if p.Thinking != w.thinking || p.Text != w.text {
			t.Errorf("progress[%d] = (%q, %q), want (%q, %q)", i, p.Thinking, p.Text, w.thinking, w.text)
		}
	}
	last := progress[len(progress)-1]
	if len(last.Content) != 2 {
		t.Fatalf("last progress Content = %d blocks, want 2", len(last.Content))
	}
	if _, ok := last.Content[0].(agentcore.ThinkingContent); !ok {
		t.Errorf("last Content[0] = %T, want ThinkingContent", last.Content[0])
	}
	if _, ok := last.Content[1].(agentcore.TextContent); !ok {
		t.Errorf("last Content[1] = %T, want TextContent", last.Content[1])
	}

	// The existing manual Compaction frame must still be there, with RunID "".
	var result *Compaction
	for _, ev := range frames {
		if c, ok := ev.(Compaction); ok {
			cc := c
			result = &cc
		}
	}
	if result == nil {
		t.Fatal("manual /compact emitted no Compaction frame")
	}
	if result.RunID != "" {
		t.Errorf("Compaction.RunID = %q, want empty for a manual compaction", result.RunID)
	}
	if result.Ev.ErrorMessage != "" || !strings.Contains(result.Ev.Summary, "folded summary") {
		t.Errorf("Compaction.Ev = %+v, want the successful summary", result.Ev)
	}
	if result.Ev.Reason != "manual" {
		t.Errorf("Compaction.Ev.Reason = %q, want manual", result.Ev.Reason)
	}
}

// TestManualRebuildProgressOnlyWithoutCheckpoint proves /rebuild streams
// CompactionProgress frames (RunID empty, Attempt 1, no CompactionStart) when
// it falls back to the model, and emits none when a persisted checkpoint is
// loaded instead.
func TestManualRebuildProgressOnlyWithoutCheckpoint(t *testing.T) {
	t.Run("no checkpoint fallback streams", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		prov := &cumulativeHostProvider{
			thinkingChunks: []string{"fall", "back"},
			textChunks:     []string{"## Goal\n", "fallback summary"},
		}
		h, err := New(Spec{Model: "test-model", ProviderName: "fake", Provider: prov}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		log := newEventLog(hh)
		hh.binding.agentCtx.Messages = fatMessages(40, 4000)

		res, err := hh.Rebuild(context.Background())
		if err != nil {
			t.Fatalf("Rebuild: %v", err)
		}
		if !strings.Contains(res.Summary, "compaction (no checkpoint)") {
			t.Fatalf("Rebuild summary = %q, want the no-checkpoint fallback", res.Summary)
		}
		waitFor(t, "rebuild progress frames", func() bool {
			return log.count(func(ev Event) bool { _, ok := ev.(CompactionProgress); return ok }) >= 1
		})
		frames := log.snapshot()
		if indexOfFrame(frames, func(ev Event) bool { _, ok := ev.(CompactionStart); return ok }) >= 0 {
			t.Fatal("manual /rebuild must not emit CompactionStart")
		}
		progress := progressFramesOf(frames)
		if len(progress) != 4 {
			t.Fatalf("CompactionProgress frames = %d, want 4: %+v", len(progress), progress)
		}
		for i, p := range progress {
			if p.RunID != "" {
				t.Errorf("progress[%d].RunID = %q, want empty", i, p.RunID)
			}
			if p.Attempt != 1 {
				t.Errorf("progress[%d].Attempt = %d, want 1", i, p.Attempt)
			}
		}
		if progress[0].Thinking != "fall" || progress[len(progress)-1].Text != "## Goal\nfallback summary" {
			t.Errorf("snapshots = first thinking %q, last text %q", progress[0].Thinking, progress[len(progress)-1].Text)
		}
	})

	t.Run("checkpoint load streams nothing", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		prov := &cumulativeHostProvider{thinkingChunks: []string{"unused"}, textChunks: []string{"unused"}}
		h, err := New(Spec{Model: "test-model", ProviderName: "fake", Provider: prov}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		log := newEventLog(hh)

		root := t.TempDir()
		hh.binding.memoryRoot = root
		hh.binding.agentCtx.Messages = fatMessages(20, 4000)
		if err := runtime.WriteCheckpoint(hh.binding.header.ID, root, runtime.Checkpoint{
			Watermark: 4, Summary: "## Goal\nfrom a persisted checkpoint", CoveredMessages: 4,
		}); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}

		res, err := hh.Rebuild(context.Background())
		if err != nil {
			t.Fatalf("Rebuild: %v", err)
		}
		if !strings.Contains(res.Summary, "context rebuilt from checkpoint") {
			t.Fatalf("Rebuild summary = %q, want the checkpoint path", res.Summary)
		}
		if prov.calls != 0 {
			t.Fatalf("provider calls = %d, want 0 (the checkpoint is local)", prov.calls)
		}
		if got := progressFramesOf(log.snapshot()); len(got) != 0 {
			t.Fatalf("CompactionProgress frames = %d, want 0 for a checkpoint rebuild: %+v", len(got), got)
		}
	})
}

// observedProgress collects the agentcore events the binding's observer chain
// saw, under a mutex so the summarizer goroutine and the test never race.
type observedProgress struct {
	mu     sync.Mutex
	events []agentcore.AgentEvent
}

func (o *observedProgress) add(ev agentcore.AgentEvent) {
	o.mu.Lock()
	o.events = append(o.events, ev)
	o.mu.Unlock()
}

// progress returns the CompactionProgressEvents the observer saw, in order.
func (o *observedProgress) progress() []agentcore.CompactionProgressEvent {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []agentcore.CompactionProgressEvent
	for _, ev := range o.events {
		if p, ok := ev.(agentcore.CompactionProgressEvent); ok {
			out = append(out, p)
		}
	}
	return out
}

// terminals returns the CompactionEvents the observer saw, in order.
func (o *observedProgress) terminals() []agentcore.CompactionEvent {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []agentcore.CompactionEvent
	for _, ev := range o.events {
		if c, ok := ev.(agentcore.CompactionEvent); ok {
			out = append(out, c)
		}
	}
	return out
}

// TestManualCompactionProgressReachesObserverChain proves a plugin subscribed to
// compaction_progress hears about a manual /compact too: the host hands the raw
// CompactionProgressEvent to the binding's observer chain before it emits the
// frame (the same observe-then-frame order the automatic path keeps), the
// terminal event is still a single CompactionEvent, no CompactionStart is
// involved, and the frames are unchanged by the extra observer call.
func TestManualCompactionProgressReachesObserverChain(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := &cumulativeHostProvider{
		thinkingChunks: []string{"weigh", "ing"},
		textChunks:     []string{"## Goal\n", "observed summary"},
	}
	h, err := New(Spec{Model: "test-model", ProviderName: "fake", Provider: prov}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)
	hh.binding.agentCtx.Messages = fatMessages(40, 4000)

	// Install the observer before the compaction starts, the way a plugin
	// notifier is wired at assembly time. No hooks are configured here, so the
	// chain is empty and nothing else is overwritten.
	obs := &observedProgress{}
	installObserver(t, hh, obs.add)

	if _, err := hh.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	waitFor(t, "the manual compaction result frame", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Compaction); return ok }) >= 1
	})

	observed := obs.progress()
	if len(observed) != 4 {
		t.Fatalf("observer saw %d CompactionProgressEvents, want 4: %+v", len(observed), observed)
	}
	for i, p := range observed {
		if p.Attempt != 1 {
			t.Errorf("observed[%d].Attempt = %d, want 1", i, p.Attempt)
		}
	}
	if observed[0].Thinking != "weigh" || observed[len(observed)-1].Thinking != "weighing" {
		t.Errorf("observed snapshots = first thinking %q, last thinking %q",
			observed[0].Thinking, observed[len(observed)-1].Thinking)
	}
	if observed[len(observed)-1].Text != "## Goal\nobserved summary" {
		t.Errorf("last observed text = %q, want the full summary", observed[len(observed)-1].Text)
	}
	if len(observed[len(observed)-1].Content) != 2 {
		t.Errorf("last observed Content = %d blocks, want 2", len(observed[len(observed)-1].Content))
	}

	// The terminal report is still one CompactionEvent, and the observer's view
	// matches the frame stream: 4 progress frames, 1 Compaction, no Start.
	terminals := obs.terminals()
	if len(terminals) != 1 {
		t.Fatalf("observer saw %d CompactionEvents, want 1: %+v", len(terminals), terminals)
	}
	if terminals[0].Reason != "manual" {
		t.Errorf("observed terminal reason = %q, want manual", terminals[0].Reason)
	}
	frames := log.snapshot()
	if got := len(progressFramesOf(frames)); got != 4 {
		t.Errorf("CompactionProgress frames = %d, want 4 (the observer call must not change the frames)", got)
	}
	if indexOfFrame(frames, func(ev Event) bool { _, ok := ev.(CompactionStart); return ok }) >= 0 {
		t.Error("manual /compact must not emit CompactionStart")
	}
	if got := indexOfFrame(frames, func(ev Event) bool { _, ok := ev.(Compaction); return ok }); got < 0 {
		t.Error("manual /compact emitted no Compaction frame")
	}
}

// frameRecorder drains a host event channel on its own goroutine and answers
// snapshot queries that first consume everything already buffered, so a test
// can ask "has a frame of type T arrived yet?" without racing the sender.
type frameRecorder struct {
	events  chan Event
	queries chan chan map[string]int
	stop    chan struct{}
}

func newFrameRecorder(events chan Event) *frameRecorder {
	r := &frameRecorder{events: events, queries: make(chan chan map[string]int), stop: make(chan struct{})}
	go func() {
		counts := map[string]int{}
		for {
			select {
			case ev, ok := <-events:
				if !ok {
					// The host closed its channel; keep answering queries from the
					// counts collected so far until the test stops the recorder.
					events = nil
					continue
				}
				counts[frameTypeName(ev)]++
			case reply := <-r.queries:
				// Consume everything already buffered before answering: any frame
				// emitted before this query was issued is visible in the reply.
			drain:
				for events != nil {
					select {
					case ev, ok := <-events:
						if !ok {
							events = nil
							break drain
						}
						counts[frameTypeName(ev)]++
					default:
						break drain
					}
				}
				cp := make(map[string]int, len(counts))
				for k, v := range counts {
					cp[k] = v
				}
				reply <- cp
			case <-r.stop:
				return
			}
		}
	}()
	return r
}

func (r *frameRecorder) snapshot() map[string]int {
	reply := make(chan map[string]int, 1)
	r.queries <- reply
	return <-reply
}

func frameTypeName(ev Event) string {
	switch ev.(type) {
	case CompactionProgress:
		return "CompactionProgress"
	case Compaction:
		return "Compaction"
	default:
		return "other"
	}
}

// TestManualCompactionObservesBeforeEmittingFrame pins the observe-then-frame
// order the manual path promises (OBSERVATION-5) deterministically: the first
// progress and the terminal event block inside the observer callback, and while
// the callback is parked the host must not yet have emitted the matching frame.
// A recorder goroutine consumes the host's buffered event channel; a query
// drains anything already buffered, so an early emit is visible in the reply.
func TestManualCompactionObservesBeforeEmittingFrame(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := &cumulativeHostProvider{
		thinkingChunks: []string{"weigh", "ing"},
		textChunks:     []string{"## Goal\n", "ordered summary"},
	}
	h, err := New(Spec{Model: "test-model", ProviderName: "fake", Provider: prov}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	hh.binding.agentCtx.Messages = fatMessages(40, 4000)

	// Discard any frames published during assembly so the recorder starts clean.
	for {
		select {
		case <-hh.events:
			continue
		default:
		}
		break
	}
	rec := newFrameRecorder(hh.events)
	t.Cleanup(func() { close(rec.stop) })

	progressObserved := make(chan struct{})
	terminalObserved := make(chan struct{})
	releaseProgress := make(chan struct{})
	releaseTerminal := make(chan struct{})
	var onceProgress, onceTerminal, onceRelP, onceRelT sync.Once
	release := func(once *sync.Once, ch chan struct{}) {
		once.Do(func() { close(ch) })
	}
	// A failing assertion must not leave the observer parked inside Compact (a
	// Close would wait for it forever), so the cleanup releases both gates.
	t.Cleanup(func() {
		release(&onceRelP, releaseProgress)
		release(&onceRelT, releaseTerminal)
	})
	installObserver(t, hh, func(ev agentcore.AgentEvent) {
		switch ev.(type) {
		case agentcore.CompactionProgressEvent:
			onceProgress.Do(func() {
				close(progressObserved)
				<-releaseProgress
			})
		case agentcore.CompactionEvent:
			onceTerminal.Do(func() {
				close(terminalObserved)
				<-releaseTerminal
			})
		}
	})

	errCh := make(chan error, 1)
	go func() {
		_, cerr := hh.Compact(context.Background())
		errCh <- cerr
	}()

	// While the observer is parked inside the first progress callback, the
	// matching frame must not have been emitted yet.
	select {
	case <-progressObserved:
	case <-time.After(10 * time.Second):
		t.Fatal("the observer never saw the first CompactionProgressEvent")
	}
	if got := rec.snapshot()["CompactionProgress"]; got != 0 {
		t.Fatalf("a CompactionProgress frame was emitted before the observer's first progress callback returned: %d frame(s)", got)
	}
	release(&onceRelP, releaseProgress)

	// While the observer is parked inside the terminal callback, the public
	// Compaction frame must not have been emitted yet. (An applied compaction
	// may legitimately publish ViewChanged before the callback runs; only the
	// Compaction frame is under test.)
	select {
	case <-terminalObserved:
	case <-time.After(10 * time.Second):
		t.Fatal("the observer never saw the terminal CompactionEvent")
	}
	if got := rec.snapshot()["Compaction"]; got != 0 {
		t.Fatalf("a Compaction frame was emitted before the observer's terminal callback returned: %d frame(s)", got)
	}
	release(&onceRelT, releaseTerminal)

	select {
	case cerr := <-errCh:
		if cerr != nil {
			t.Fatalf("Compact: %v", cerr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Compact did not return after the observer callbacks were released")
	}
	// Every frame still arrives: four progress frames and one terminal frame.
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := rec.snapshot()
		if got["CompactionProgress"] == 4 && got["Compaction"] == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("frames after release = %d progress + %d compaction, want 4 + 1", got["CompactionProgress"], got["Compaction"])
		}
		time.Sleep(time.Millisecond)
	}
}

// TestManualRebuildProgressReachesObserverChain is the /rebuild twin: the
// no-checkpoint fallback streams its snapshots through the observer chain, and a
// checkpoint load (a local operation, no summarization) observes nothing.
func TestManualRebuildProgressReachesObserverChain(t *testing.T) {
	t.Run("no checkpoint fallback observes progress", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		prov := &cumulativeHostProvider{
			thinkingChunks: []string{"fall", "back"},
			textChunks:     []string{"## Goal\n", "observed rebuild"},
		}
		h, err := New(Spec{Model: "test-model", ProviderName: "fake", Provider: prov}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		hh.binding.agentCtx.Messages = fatMessages(40, 4000)

		obs := &observedProgress{}
		installObserver(t, hh, obs.add)

		res, err := hh.Rebuild(context.Background())
		if err != nil {
			t.Fatalf("Rebuild: %v", err)
		}
		if !strings.Contains(res.Summary, "compaction (no checkpoint)") {
			t.Fatalf("Rebuild summary = %q, want the no-checkpoint fallback", res.Summary)
		}
		observed := obs.progress()
		if len(observed) != 4 {
			t.Fatalf("observer saw %d CompactionProgressEvents, want 4: %+v", len(observed), observed)
		}
		if observed[0].Thinking != "fall" || observed[len(observed)-1].Text != "## Goal\nobserved rebuild" {
			t.Errorf("observed snapshots = first thinking %q, last text %q",
				observed[0].Thinking, observed[len(observed)-1].Text)
		}
		if len(obs.terminals()) != 0 {
			t.Errorf("a rebuild reports no CompactionEvent, observed %d", len(obs.terminals()))
		}
	})

	t.Run("checkpoint load observes nothing", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		prov := &cumulativeHostProvider{thinkingChunks: []string{"unused"}, textChunks: []string{"unused"}}
		h, err := New(Spec{Model: "test-model", ProviderName: "fake", Provider: prov}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)

		root := t.TempDir()
		hh.binding.memoryRoot = root
		hh.binding.agentCtx.Messages = fatMessages(20, 4000)
		if err := runtime.WriteCheckpoint(hh.binding.header.ID, root, runtime.Checkpoint{
			Watermark: 4, Summary: "## Goal\nfrom a persisted checkpoint", CoveredMessages: 4,
		}); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}

		obs := &observedProgress{}
		installObserver(t, hh, obs.add)

		if _, err := hh.Rebuild(context.Background()); err != nil {
			t.Fatalf("Rebuild: %v", err)
		}
		if got := len(obs.progress()); got != 0 {
			t.Fatalf("observer saw %d CompactionProgressEvents for a checkpoint rebuild, want 0", got)
		}
	})
}

// installObserver replaces the binding's observer chain with fn, under the
// state lock (the publish path reads the field under the same lock). It is only
// safe before a run or a maintenance operation starts, which is where the tests
// that use it call it; an already-installed chain means the fixture is wrong.
func installObserver(t *testing.T, hh *agentHost, fn func(agentcore.AgentEvent)) {
	t.Helper()
	hh.stateMu.Lock()
	defer hh.stateMu.Unlock()
	if hh.binding.onEvent != nil {
		t.Fatal("an unexpected observer chain is installed")
	}
	hh.binding.onEvent = fn
}

// TestManualCompactLongStreamIsThrottledOnTheWire proves the throttle reaches
// the host boundary: a 2000-delta, 16 KB summarization does not push 2000
// CompactionProgress frames (≈32 MB of cumulative text) into the host event
// channel and its replay ring — a handful of cumulative frames carry the stream,
// and their total payload stays within a small multiple of the finished summary.
// This is the O(n²) hazard the acceptance review measured at ~2008× the final
// text; the bound here is deliberately loose (<= 24 frames, <= 4× the final
// bytes) so it pins the shape, not the exact ladder.
func TestManualCompactLongStreamIsThrottledOnTheWire(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	const deltas = 2000
	const chunk = "01234567" // 8 bytes each → 16,000 bytes of final summary text
	chunks := make([]string, deltas)
	for i := range chunks {
		chunks[i] = chunk
	}
	prov := &cumulativeHostProvider{textChunks: chunks}
	h, err := New(Spec{Model: "test-model", ProviderName: "fake", Provider: prov}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)
	hh.binding.agentCtx.Messages = fatMessages(40, 4000)

	if _, err := hh.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	waitFor(t, "the manual compaction result frame", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Compaction); return ok }) >= 1
	})

	progress := progressFramesOf(log.snapshot())
	finalText := strings.Repeat(chunk, deltas)
	if len(progress) == 0 {
		t.Fatal("a long manual compaction emitted no CompactionProgress frame")
	}
	if len(progress) > 24 {
		t.Fatalf("CompactionProgress frames = %d, want <= 24 (one per doubling, not one per delta)", len(progress))
	}
	totalBytes := 0
	for i, p := range progress {
		totalBytes += len(p.Thinking) + len(p.Text)
		if !strings.HasPrefix(finalText, p.Text) {
			t.Fatalf("frame %d text (len %d) is not a cumulative prefix of the summary", i, len(p.Text))
		}
	}
	last := progress[len(progress)-1]
	if maxBytes := 4 * (len(last.Thinking) + len(last.Text)); totalBytes > maxBytes {
		t.Fatalf("cumulative progress payload = %d bytes, want <= 4× the last frame's %d bytes", totalBytes, maxBytes)
	}
	// The catch-up frame at stream end means the consumer's final view is the
	// full finished summary, not an earlier prefix the throttle withheld.
	if last.Text != finalText {
		t.Fatalf("last frame text = %d bytes, want the full %d-byte summary", len(last.Text), len(finalText))
	}
	t.Logf("wire: %d deltas (%d bytes) -> %d CompactionProgress frames, %d cumulative payload bytes",
		deltas, len(finalText), len(progress), totalBytes)
}
