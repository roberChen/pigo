// This file holds the shared helpers of the hostmanager contract tests: the
// frame drains that assert on a subscription, the resume/history call wrappers
// and the live-session lookup. They keep the individual test files focused on
// the observable values they assert.
package hostmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/session"
)

// frameTimeout bounds one drain. It is a liveness bound, not a timing
// assertion: a passing test never waits for it.
const frameTimeout = 5 * time.Second

// nextFrame reads one frame from a subscription with a bounded wait.
func nextFrame(t *testing.T, sub *Subscription) OutFrame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), frameTimeout)
	defer cancel()
	frame, err := sub.Next(ctx)
	if err != nil {
		t.Fatalf("Subscription.Next: %v", err)
	}
	return frame
}

// drainUntilEnd reads every queued frame of a subscription until its stream
// ends, failing on the wait deadline.
func drainUntilEnd(t *testing.T, sub *Subscription) []OutFrame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), frameTimeout)
	defer cancel()
	var out []OutFrame
	for {
		frame, err := sub.Next(ctx)
		if errors.Is(err, ErrSubscriptionEnded) {
			return out
		}
		if err != nil {
			t.Fatalf("Subscription.Next: %v", err)
		}
		out = append(out, frame)
	}
}

// liveSession resolves a registered session (test seam).
func liveSession(t *testing.T, f *fixture, id string) *Session {
	t.Helper()
	s := f.m.session(id)
	if s == nil {
		t.Fatalf("session %s is not registered", id)
	}
	return s
}

// resumeResult calls session.resume and returns the typed result.
func resumeResult(t *testing.T, f *fixture, lease string, params hostapi.WireSessionResumeParams) hostapi.WireResumeResult {
	t.Helper()
	res := f.mustCall(lease, hostapi.MethodSessionResume, params)
	out, ok := res.(hostapi.WireResumeResult)
	if !ok {
		t.Fatalf("resume returned %T", res)
	}
	return out
}

// historyResult calls session.history and returns the typed page.
func historyResult(t *testing.T, f *fixture, lease string, params hostapi.WireSessionHistoryParams) hostapi.WireHistoryPage {
	t.Helper()
	res := f.mustCall(lease, hostapi.MethodSessionHistory, params)
	out, ok := res.(hostapi.WireHistoryPage)
	if !ok {
		t.Fatalf("history returned %T", res)
	}
	return out
}

// eventData decodes a frame's data payload into dst.
func eventData(t *testing.T, ev *hostapi.WireEvent, dst any) {
	t.Helper()
	if ev == nil {
		t.Fatal("nil event")
	}
	if err := json.Unmarshal(ev.Data, dst); err != nil {
		t.Fatalf("event %s data %s: %v", ev.Type, string(ev.Data), err)
	}
}

// sequencedFrames filters the sequenced events out of a frame list.
func sequencedFrames(frames []OutFrame) []*hostapi.WireEvent {
	out := make([]*hostapi.WireEvent, 0, len(frames))
	for _, f := range frames {
		if f.Event != nil && f.Event.IsSequenced() {
			out = append(out, f.Event)
		}
	}
	return out
}

// controlFrames filters the unsequenced control notifications out of a frame list.
func controlFrames(frames []OutFrame) []*hostapi.WireEvent {
	out := make([]*hostapi.WireEvent, 0, len(frames))
	for _, f := range frames {
		if f.Event != nil && f.Event.IsControl() {
			out = append(out, f.Event)
		}
	}
	return out
}

// eventTypes projects the event types of a frame list.
func eventTypes(frames []OutFrame) []string {
	out := make([]string, 0, len(frames))
	for _, f := range frames {
		if f.Event != nil {
			out = append(out, f.Event.Type)
		}
	}
	return out
}

// assertContiguousSeq asserts that the sequenced events of frames are exactly
// first..first+len-1 in order and share the session and epoch.
func assertContiguousSeq(t *testing.T, frames []OutFrame, first uint64, sessionID, epoch string) {
	t.Helper()
	seqs := sequencedFrames(frames)
	for i, ev := range seqs {
		want := first + uint64(i)
		if ev.Seq != want {
			t.Fatalf("frame %d (%s) seq = %d, want %d", i, ev.Type, ev.Seq, want)
		}
		if sessionID != "" && ev.SessionID != sessionID {
			t.Fatalf("frame %d sessionId = %q, want %q", i, ev.SessionID, sessionID)
		}
		if epoch != "" && ev.Epoch != epoch {
			t.Fatalf("frame %d epoch = %q, want %q", i, ev.Epoch, epoch)
		}
	}
}

// emitAndWait publishes one event and waits until the hub assigned its seq, so
// tests never have to sleep for a frame to arrive.
func emitAndWait(t *testing.T, f *fixture, sessionID string, host *fakeHost, ev agenthost.Event) uint64 {
	t.Helper()
	want := sessionSeq(f, sessionID) + 1
	host.emit(ev)
	waitFor(t, func() bool { return sessionSeq(f, sessionID) >= want })
	return want
}

// hubHistoryLen / hubViewRev / hubRingLen read the hub's immutable shadow
// under its own lock (white-box assertions of the §4.4 shadow rules).
func hubHistoryLen(h *SessionHub) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.history)
}

func hubViewRev(h *SessionHub) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.viewRev
}

func hubRingLen(h *SessionHub) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.ring)
}

func hubPartial(h *SessionHub) *Partial {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.partial
}

// userMsg builds a minimal user message for a scripted history list.
func userMsg(text string, ts int64) agentcore.UserMessage {
	return agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(text)},
		Timestamp: ts,
	}
}

// historyTexts projects a wire message list onto the first text block of each
// message, which is what the history assertions compare.
func historyTexts(msgs []hostapi.WireMessage) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		text := ""
		for _, c := range m.Content {
			if c.Type == agentcore.ContentTypeText {
				text = c.Text
				break
			}
		}
		out = append(out, text)
	}
	return out
}

// writePersistedSession writes a session transcript the manager can reload by
// id, and returns the id. The header records the cwd (required for the allow
// check) and the model the resumed assembly must be configured with.
func writePersistedSession(t *testing.T, f *fixture, id, model, prompt string) string {
	t.Helper()
	if f.m.store == nil {
		t.Fatal("the manager has no session store")
	}
	now := f.clock.Now()
	header := session.SessionHeader{
		ID:        id,
		CreatedAt: now,
		UpdatedAt: now,
		Model:     model,
		Cwd:       f.cwd,
	}
	if err := f.m.store.Save(header, agentcore.MessageList{userMsg(prompt, 1)}); err != nil {
		t.Fatalf("save persisted session %s: %v", id, err)
	}
	return id
}

// plantSessionFile writes a transcript directly at an explicit path, bypassing
// the store's id validation. It exists for the traversal tests: Store.Save now
// refuses an id like "../escape-persisted" (session.ValidateID), so the file a
// traversal would reach has to be planted at its resolved path by hand — the
// point being that a *missing* validation would still load it.
func plantSessionFile(t *testing.T, path, id, prompt string) {
	t.Helper()
	now := time.Now().UTC()
	header := session.SessionHeader{
		Version:   session.SchemaVersion,
		ID:        id,
		CreatedAt: now,
		UpdatedAt: now,
	}
	entry := session.Entry{
		ID:        "escape-entry-1",
		Timestamp: now,
		Message:   userMsg(prompt, 1),
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	if err := enc.Encode(header); err != nil {
		t.Fatalf("encode planted header: %v", err)
	}
	if err := enc.Encode(entry); err != nil {
		t.Fatalf("encode planted entry: %v", err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("plant session file %s: %v", path, err)
	}
}

// installDelivery installs a router delivery hook that reports every request as
// handed to a live control stream. It is what makes router.register keep a
// pending row: a request whose delivery fails is removed from the table again
// (§4.7), so a test that wants a pending request must provide a control stream.
// The hook is removed when the test ends.
func installDelivery(f *fixture) {
	f.t.Helper()
	f.m.router.SetDelivery(func(*pendingRequest) bool { return true })
	f.t.Cleanup(func() { f.m.router.SetDelivery(nil) })
}

// emitView hands the hub an internal ViewChanged frame. The frame carries no
// Seq and is never published, so tests wait on the history shadow instead.
func emitView(host *fakeHost, vc agenthost.ViewChanged) { host.emit(vc) }

// replayFrames wraps replay events as frames so the eventTypes projection can
// be reused on a replay slice.
func replayFrames(evs []hostapi.WireEvent) []OutFrame {
	out := make([]OutFrame, 0, len(evs))
	for i := range evs {
		out = append(out, OutFrame{Event: &evs[i]})
	}
	return out
}

// resumeHistory reconstructs the whole history the full-rebuild path promises:
// the resume returns the first page of a pinned snapshot, and the client pages
// the rest with session.history{snapshotId, offset} until historyComplete.
func resumeHistory(t *testing.T, f *fixture, lease, sessionID string, res hostapi.WireResumeResult) []hostapi.WireMessage {
	t.Helper()
	if res.History == nil {
		t.Fatal("includeHistory=true returned no history page")
	}
	out := append([]hostapi.WireMessage(nil), (*res.History)...)
	offset := 0
	if res.HistoryNextOffset != nil {
		offset = *res.HistoryNextOffset
	}
	complete := res.HistoryComplete != nil && *res.HistoryComplete
	for pages := 0; !complete; pages++ {
		if pages > 50 {
			t.Fatal("history paging did not terminate")
		}
		page := historyResult(t, f, lease, hostapi.WireSessionHistoryParams{
			SessionID: sessionID, SnapshotID: res.HistorySnapshotID,
			Offset: offset, LimitMessages: 10,
		})
		out = append(out, page.Messages...)
		offset = page.NextOffset
		complete = page.Complete
	}
	return out
}

// hubRingBytes reads the ring's accounted byte size under the hub lock.
func hubRingBytes(h *SessionHub) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ringBytes
}

// stateOf calls session.state and returns the authoritative state.
func stateOf(t *testing.T, f *fixture, lease, sessionID string) hostapi.WireState {
	t.Helper()
	res := f.mustCall(lease, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: sessionID})
	out, ok := res.(hostapi.WireState)
	if !ok {
		t.Fatalf("session.state returned %T", res)
	}
	return out
}

// agentcoreMessages builds a committed-history list of user texts, with the
// timestamps 1..n so a test can tell the messages apart by content and order.
func agentcoreMessages(texts ...string) agentcore.MessageList {
	msgs := make(agentcore.MessageList, 0, len(texts))
	for i, txt := range texts {
		msgs = append(msgs, userMsg(txt, int64(i+1)))
	}
	return msgs
}

// writePersistedSessionAt writes a session transcript whose header records an
// explicit cwd, so the allowlist tests can plant sessions inside and outside an
// allowed root.
func writePersistedSessionAt(t *testing.T, f *fixture, id, cwd, model, prompt string) string {
	t.Helper()
	if f.m.store == nil {
		t.Fatal("the manager has no session store")
	}
	now := f.clock.Now()
	header := session.SessionHeader{
		ID:        id,
		CreatedAt: now,
		UpdatedAt: now,
		Model:     model,
		Cwd:       cwd,
	}
	if err := f.m.store.Save(header, agentcore.MessageList{userMsg(prompt, 1)}); err != nil {
		t.Fatalf("save persisted session %s: %v", id, err)
	}
	return id
}
