package agenthost

// Shared fixtures for the queue, gate, close and background tests of step 3d
// (spec-tui-host-split §4.4, §4.6, §4.7). They are deliberately small and
// behaviour-only: an event log that records the frame stream, a liveness wait
// that never uses a wall-clock threshold, three providers, and a hand-driven
// Reloader.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
)

// eventLog drains a host's event channel on its own goroutine and keeps every
// frame in arrival order. Tests assert on the recorded stream instead of reading
// the channel themselves, so a frame is never lost to a select race between the
// test and a helper.
type eventLog struct {
	mu     sync.Mutex
	frames []Event
	closed bool
}

func newEventLog(h *agentHost) *eventLog {
	l := &eventLog{}
	go func() {
		for ev := range h.Events() {
			l.mu.Lock()
			l.frames = append(l.frames, ev)
			l.mu.Unlock()
		}
		l.mu.Lock()
		l.closed = true
		l.mu.Unlock()
	}()
	return l
}

// snapshot returns a copy of the frames recorded so far.
func (l *eventLog) snapshot() []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Event(nil), l.frames...)
}

// count counts the recorded frames that match.
func (l *eventLog) count(match func(Event) bool) int {
	n := 0
	for _, ev := range l.snapshot() {
		if match(ev) {
			n++
		}
	}
	return n
}

// streamsClosed reports whether the host's event channel has been closed, i.e.
// the drain goroutine saw end of stream.
func (l *eventLog) streamsClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// waitFor polls cond until it holds. It is a liveness wait, not a timing
// assertion: the deadline is generous and the interval short, so a pass means
// "this happened", never "this happened fast enough".
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// runStartedMatches counts the RunStarted frames for one prompt text.
func runStartedMatches(frames []Event, prompt string) int {
	n := 0
	for _, ev := range frames {
		if rs, ok := ev.(RunStarted); ok && rs.Prompt == prompt {
			n++
		}
	}
	return n
}

// queueUpdates returns the recorded QueueUpdate frames in arrival order. The
// dispatcher is their only sender, so their order is the publication order.
func queueUpdates(frames []Event) []QueueUpdate {
	var out []QueueUpdate
	for _, ev := range frames {
		if q, ok := ev.(QueueUpdate); ok {
			out = append(out, q)
		}
	}
	return out
}

// notices returns the recorded Notice texts.
func notices(frames []Event) []string {
	var out []string
	for _, ev := range frames {
		if n, ok := ev.(Notice); ok {
			out = append(out, n.Text)
		}
	}
	return out
}

// reloadNotices returns the recorded ReloadNotice texts.
func reloadNotices(frames []Event) []string {
	var out []string
	for _, ev := range frames {
		if n, ok := ev.(ReloadNotice); ok {
			out = append(out, n.Text)
		}
	}
	return out
}

// textStream builds a one-chunk assistant stream carrying text. It is the
// minimal provider answer: one Text event and one Done event.
func textStream(ctx context.Context, text string) *provider.AssistantMessageEventStream {
	msg := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
	}
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamTextEvent{Partial: msg})
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		s.Close()
	}()
	return s
}

// failThenReplyProvider fails its first `failures` stream calls and answers with
// a fixed text afterwards. It is a summarizer that is down once and then
// recovers: the first manual /compact fails (the gate sticks), the retry
// succeeds, and the run that follows gets a real reply.
type failThenReplyProvider struct {
	mu       sync.Mutex
	calls    int
	failures int
	reply    string
}

func (p *failThenReplyProvider) Name() string             { return "fail-then-reply" }
func (p *failThenReplyProvider) Models() []provider.Model { return nil }

func (p *failThenReplyProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	p.calls++
	n := p.calls
	p.mu.Unlock()
	if n <= p.failures {
		return nil, errors.New("summarizer down")
	}
	return textStream(ctx, p.reply), nil
}

func (p *failThenReplyProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// blockingProvider holds the first stream call open until the call's context is
// cancelled and then returns the context error — the "prompt in flight doing
// nothing" fixture. The loop ends through the stream error path without
// consulting the steering seam, so a Cancel is the only way out and the queue
// behind the run is popped after the run ends, exactly as the spec's
// "Cancel keeps the queue" case requires. Later calls answer normally so the
// run that follows the pop can finish.
type blockingProvider struct {
	mu      sync.Mutex
	calls   int
	started chan struct{}
	reply   string
}

func (p *blockingProvider) Name() string             { return "blocking" }
func (p *blockingProvider) Models() []provider.Model { return nil }

func (p *blockingProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	p.calls++
	n := p.calls
	p.mu.Unlock()
	if n == 1 {
		if p.started != nil {
			close(p.started)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	reply := p.reply
	if reply == "" {
		reply = "answer"
	}
	return textStream(ctx, reply), nil
}

func (p *blockingProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// fakeReloader is a Reloader a test drives by hand: Changed reports the flag the
// test set, Reload blocks until the test releases it and then returns the
// outcome or the error the test chose.
//
// A successful reload clears the changed flag, which is what the real driver's
// recordStamps does; a failed one leaves it set, which is exactly the trap the
// auto-reload's appliedChanged exists for (re-checking a flag that is still true
// would register another reload forever).
type fakeReloader struct {
	mu        sync.Mutex
	changed   bool
	out       ReloadOutcome
	err       error
	release   chan struct{}
	entered   chan struct{}
	enterOnce sync.Once
	reloads   int
}

func newFakeReloader() *fakeReloader {
	return &fakeReloader{entered: make(chan struct{})}
}

func (r *fakeReloader) Changed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.changed
}

func (r *fakeReloader) setChanged(v bool) {
	r.mu.Lock()
	r.changed = v
	r.mu.Unlock()
}

func (r *fakeReloader) setOutcome(out ReloadOutcome, err error) {
	r.mu.Lock()
	r.out, r.err = out, err
	r.mu.Unlock()
}

func (r *fakeReloader) block() {
	r.mu.Lock()
	r.release = make(chan struct{})
	r.mu.Unlock()
}

func (r *fakeReloader) unblock() {
	r.mu.Lock()
	ch := r.release
	r.release = nil
	r.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (r *fakeReloader) reloadCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reloads
}

func (r *fakeReloader) Reload() (ReloadOutcome, error) {
	r.mu.Lock()
	r.reloads++
	release := r.release
	r.mu.Unlock()
	r.enterOnce.Do(func() { close(r.entered) })
	if release != nil {
		<-release
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err == nil {
		r.changed = false
	}
	return r.out, r.err
}
