// This file tests the progress throttle: a summarization stream below
// progressEagerBytes still publishes every change, a long stream is thinned by
// the doubling threshold so its cumulative snapshots stay O(final size) instead
// of O(n²), a snapshot still withheld when the stream ends is delivered by one
// catch-up callback carrying the full cumulative text, a shrinking (rewritten)
// snapshot is never swallowed, and the throttle changes nothing about the
// returned summary or the done-only silence.
package compaction

import (
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
)

// growingTextStream builds a stream of n text partials, each appending one
// chunk, so the cumulative text grows to len(chunk)*n before the final message.
func growingTextStream(n int, chunk string) []provider.AssistantMessageEvent {
	events := make([]provider.AssistantMessageEvent, 0, n)
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString(chunk)
		events = append(events, provider.StreamTextEvent{
			Partial: progressMsg(agentcore.NewTextContent(b.String())),
		})
	}
	return events
}

// TestProgressThrottleKeepsSmallStreamsEager pins the lower half of the ladder:
// a stream that never reaches progressEagerBytes publishes every change, so an
// ordinary summary's frame sequence is byte-for-byte what it was before the
// throttle existed.
func TestProgressThrottleKeepsSmallStreamsEager(t *testing.T) {
	// 8 chunks of 100 bytes: the cumulative text peaks well under 4096.
	chunk := strings.Repeat("a", 100)
	events := growingTextStream(8, chunk)
	got, out, err := collectProgress(t, progressStream(events, progressSummaryFinal("final"), nil))
	if err != nil {
		t.Fatalf("GenerateSummaryOutputWithProgress: %v", err)
	}
	if len(got) != len(events) {
		t.Fatalf("small-stream snapshots = %d, want every one of the %d changes", len(got), len(events))
	}
	for i, snap := range got {
		want := strings.Repeat("a", 100*(i+1))
		if snap.Text != want {
			t.Errorf("snapshot[%d] text length = %d, want %d (cumulative, unthrottled)", i, len(snap.Text), len(want))
		}
	}
	if out == nil || out.Summary != "final" {
		t.Fatalf("summary output = %+v, want the done message's summary", out)
	}
}

// TestProgressThrottleCapsLongStreams proves the O(final) bound: a 2000-delta
// stream that grows to ~16 KiB publishes only a handful of cumulative snapshots
// (one per doubling past the eager threshold), their total size stays far below
// 4× the final text, and the catch-up snapshot that ends the stream carries the
// full cumulative answer rather than an earlier prefix.
func TestProgressThrottleCapsLongStreams(t *testing.T) {
	const deltas = 2000
	const chunk = "01234567" // 8 bytes → 16,000 bytes of cumulative text
	events := growingTextStream(deltas, chunk)
	finalText := strings.Repeat(chunk, deltas)
	got, out, err := collectProgress(t, progressStream(events, progressSummaryFinal(finalText), nil))
	if err != nil {
		t.Fatalf("GenerateSummaryOutputWithProgress: %v", err)
	}
	if out == nil || out.Summary != finalText {
		t.Fatal("the returned summary changed under the throttle")
	}
	if len(got) == 0 {
		t.Fatal("a long stream published no snapshot at all")
	}
	if len(got) > 16 {
		t.Fatalf("snapshots = %d, want <= 16 (throttled past %d bytes, not one per delta)", len(got), progressEagerBytes)
	}
	total := 0
	for i, snap := range got {
		total += progressSize(snap)
		// Every snapshot is a cumulative prefix of the stream: never a fragment
		// and never a bare suffix.
		if snap.Text == "" || !strings.HasPrefix(finalText, snap.Text) {
			t.Fatalf("snapshot[%d] (len %d) is not a cumulative prefix of the final text", i, len(snap.Text))
		}
	}
	// Both sides measured the same way: the sum of what went out against the
	// weight the finished summary would have had as one snapshot.
	if maxTotal := 4 * progressSize(got[len(got)-1]); total > maxTotal {
		t.Fatalf("cumulative snapshot bytes = %d, want <= 4× the last snapshot's %d bytes", total, progressSize(got[len(got)-1]))
	}
	t.Logf("throttle: %d deltas (%d bytes) -> %d snapshots, %d cumulative bytes (final snapshot %d bytes)",
		deltas, len(finalText), len(got), total, progressSize(got[len(got)-1]))
	// The stream ends with the full cumulative answer: a snapshot the throttle
	// withheld is delivered by the catch-up callback, so a consumer's last view
	// is never left at an earlier prefix.
	last := got[len(got)-1]
	if last.Text != finalText {
		t.Fatalf("last snapshot length = %d, want the full %d-byte final text", len(last.Text), len(finalText))
	}
	// Snapshots are strictly increasing in size: the ladder never re-sends a
	// shorter cumulative snapshot for a growing stream.
	for i := 1; i < len(got); i++ {
		if len(got[i].Text) <= len(got[i-1].Text) {
			t.Fatalf("snapshot[%d] length %d does not grow past snapshot[%d] length %d",
				i, len(got[i].Text), i-1, len(got[i-1].Text))
		}
	}
}

// TestProgressThrottledLadder pins progressThrottled itself: eager while the
// stream is small (both the byte budget and the burst budget), doubling past it,
// and never holding back a snapshot that shrank (a provider shortening or
// resetting its output). A same-length or slightly longer rewrite is held back
// like any other increment; the catch-up callback covers it at stream end.
func TestProgressThrottledLadder(t *testing.T) {
	cases := []struct {
		name         string
		emitted      int
		prevEmitSize int
		next         int
		want         bool
	}{
		{"first change is eager", 0, 0, 10, false},
		{"eager while under both budgets", progressEagerSnapshots - 1, 10, 20, false},
		{"eager up to the byte budget", 0, progressEagerBytes - 1, progressEagerBytes, false},
		{"past the byte budget, a small increment is held back", 0, progressEagerBytes, progressEagerBytes + 1, true},
		{"past the burst budget, a small increment is held back", progressEagerSnapshots, 10, 15, true},
		{"past the burst budget, exactly double ships", progressEagerSnapshots, 10, 20, false},
		{"past the byte budget, just under double is held back", 0, progressEagerBytes, 2*progressEagerBytes - 1, true},
		{"past the byte budget, exactly double ships", 0, progressEagerBytes, 2 * progressEagerBytes, false},
		{"past the byte budget, more than double ships", 0, progressEagerBytes, 3 * progressEagerBytes, false},
		{"a shrunk snapshot always ships", progressEagerSnapshots, 2 * progressEagerBytes, progressEagerBytes, false},
		{"a reset to empty always ships", progressEagerSnapshots, 2 * progressEagerBytes, 1, false},
		{"a huge first snapshot ships", 0, 0, 100 * progressEagerBytes, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := progressThrottled(tc.emitted, tc.prevEmitSize, tc.next); got != tc.want {
				t.Errorf("progressThrottled(%d, %d, %d) = %v, want %v",
					tc.emitted, tc.prevEmitSize, tc.next, got, tc.want)
			}
		})
	}
}

// TestProgressThrottleShipsARewrittenSnapshot proves the "shrank" escape hatch
// survives the drain loop: once past the threshold, a partial that rewrites the
// answer shorter still reaches the callback, so a front-end is never left
// showing text the model has already replaced.
func TestProgressThrottleShipsARewrittenSnapshot(t *testing.T) {
	big := strings.Repeat("x", 3*progressEagerBytes)
	events := []provider.AssistantMessageEvent{
		provider.StreamTextEvent{Partial: progressMsg(agentcore.NewTextContent(strings.Repeat("x", progressEagerBytes)))},
		provider.StreamTextEvent{Partial: progressMsg(agentcore.NewTextContent(big))},
		// A rewrite: shorter than the last published snapshot.
		provider.StreamTextEvent{Partial: progressMsg(agentcore.NewTextContent("short rewrite"))},
	}
	got, _, err := collectProgress(t, progressStream(events, progressSummaryFinal("short rewrite"), nil))
	if err != nil {
		t.Fatalf("GenerateSummaryOutputWithProgress: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("snapshots = %d, want 3 (the rewrite must not be swallowed): %+v", len(got), got)
	}
	if got[2].Text != "short rewrite" {
		t.Errorf("last snapshot text = %q, want the rewritten answer", got[2].Text)
	}
}

// TestProgressThrottleContentBytesCountTowardTheSize proves the size measure is
// not just Thinking+Text: tool-call argument bytes count too, so a stream of
// large tool calls is thinned by the same ladder.
func TestProgressThrottleContentBytesCountTowardTheSize(t *testing.T) {
	args := []byte(`{"blob":"` + strings.Repeat("y", progressEagerBytes) + `"}`)
	snap := SummaryProgress{Content: agentcore.ContentList{agentcore.NewToolCallContent("c1", "write", args)}}
	if got := contentLen(snap.Content); got != len(args) {
		t.Fatalf("contentLen = %d, want the tool-call argument bytes %d", got, len(args))
	}
	if got := progressSize(snap); got != len(args) {
		t.Fatalf("progressSize = %d, want %d", got, len(args))
	}
	img := SummaryProgress{Content: agentcore.ContentList{agentcore.NewImageContent("abc", "image/png")}}
	if got := progressSize(img); got != 3 {
		t.Fatalf("progressSize(image) = %d, want the 3 payload bytes", got)
	}
	if got := progressSize(SummaryProgress{Thinking: "12345", Text: "ab"}); got != 7 {
		t.Fatalf("progressSize(thinking+text) = %d, want 7", got)
	}
}

// TestProgressThrottleCatchUpEmitsWithheldFinalSnapshot pins the end-of-stream
// rule: when the last changed partial was withheld by the doubling ladder, the
// drain loop still delivers one final snapshot carrying that cumulative text, so
// a consumer's last view is the full output. A stream that already published its
// last change eagerly gets no extra callback.
func TestProgressThrottleCatchUpEmitsWithheldFinalSnapshot(t *testing.T) {
	big := strings.Repeat("a", 3000) // progressSize = 2*3000 = 6000 (> progressEagerBytes)
	first := big
	second := big + strings.Repeat("b", 3000) // exactly doubles: ships
	third := second + strings.Repeat("c", 10) // held back (12020 < 2*12000)
	repeated := third                         // unchanged: skipped, catch-up must not fire twice

	events := []provider.AssistantMessageEvent{
		provider.StreamTextEvent{Partial: progressMsg(agentcore.NewTextContent(first))},
		provider.StreamTextEvent{Partial: progressMsg(agentcore.NewTextContent(second))},
		provider.StreamTextEvent{Partial: progressMsg(agentcore.NewTextContent(third))},
		provider.StreamTextEvent{Partial: progressMsg(agentcore.NewTextContent(repeated))},
	}
	got, out, err := collectProgress(t, progressStream(events, progressSummaryFinal(third), nil))
	if err != nil {
		t.Fatalf("GenerateSummaryOutputWithProgress: %v", err)
	}
	if out == nil || out.Summary != third {
		t.Fatal("the returned summary changed under the throttle")
	}
	if len(got) != 3 {
		t.Fatalf("snapshots = %d, want 3 (two published + one catch-up): %+v", len(got), got)
	}
	if got[0].Text != first {
		t.Errorf("snapshot[0] length = %d, want %d", len(got[0].Text), len(first))
	}
	if got[1].Text != second {
		t.Errorf("snapshot[1] length = %d, want %d", len(got[1].Text), len(second))
	}
	if got[2].Text != third {
		t.Fatalf("catch-up snapshot length = %d, want the full %d-byte final partial", len(got[2].Text), len(third))
	}
	// The catch-up snapshot is deep-copied like any other: mutating it must not
	// reach the snapshot kept for comparison.
	if tc, ok := got[2].Content[0].(agentcore.TextContent); !ok || tc.Text != third {
		t.Errorf("catch-up Content[0] = %#v, want the full text", got[2].Content[0])
	}
}

// TestProgressThrottleCatchUpSkipsSmallStreams proves the catch-up is a no-op
// for an ordinary stream: every change was published eagerly, so the callback
// sequence is unchanged and no duplicate final snapshot appears.
func TestProgressThrottleCatchUpSkipsSmallStreams(t *testing.T) {
	events := growingTextStream(5, "hello")
	got, _, err := collectProgress(t, progressStream(events, progressSummaryFinal(strings.Repeat("hello", 5)), nil))
	if err != nil {
		t.Fatalf("GenerateSummaryOutputWithProgress: %v", err)
	}
	if len(got) != len(events) {
		t.Fatalf("small-stream snapshots = %d, want %d (no catch-up for an eager stream)", len(got), len(events))
	}
	// A done-only provider still emits nothing at all (no catch-up either).
	doneOnly, _, err := collectProgress(t, progressStream(nil, progressSummaryFinal("only done"), nil))
	if err != nil {
		t.Fatalf("done-only stream: %v", err)
	}
	if len(doneOnly) != 0 {
		t.Fatalf("done-only stream emitted %d snapshots, want 0", len(doneOnly))
	}
}
