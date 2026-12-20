package agenthost

// Tests for the structured prompt content seam and the snapshot revision hook
// (spec-host-standard-interface §3.3 items 4 and 5a; TC-PROMPT-001,
// TC-PROMPT-002, TC-SEC-016).
//
// Three rules are pinned here:
//
//   - SubmitRequest.Content is used verbatim and deep-copied: the host never
//     calls ui.BuildUserContent on that path, so a path in Raw is plain text and
//     is never read. An empty Content keeps the local image-reference path.
//   - Selected skills render as one leading text block using the same framing as
//     ComposePrompt, with the caller's content blocks after it, in order; the
//     queue keeps that structured content intact.
//   - Snapshot.Rev comes from the same agentHost.rev counter that numbers the
//     session-scoped frames, advances on every live publish (including the
//     initial one), never advances once frozen, and OnSnapshotChanged is
//     signalled on each publish.

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/runtime"
)

// tinyPNG is a minimal 1x1 PNG (valid signature + IHDR) so the image survives
// the wire sanitizer in a queued turn's model request.
var tinyPNG = []byte{
	0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
	0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4,
	0x89,
}

// TestP2_SubmitStructuredContent pins TC-PROMPT-002 and TC-SEC-016: a non-empty
// Content bypasses ui.BuildUserContent entirely, so a local path in Raw is never
// read, the supplied blocks survive a deep copy, and the skills render as one
// leading text block.
func TestP2_SubmitStructuredContent(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	skills := []*runtime.Skill{
		{Frontmatter: runtime.SkillFrontmatter{Name: "review", Description: "review a change"}, Body: "Review $1."},
	}
	prov := &recordingProvider{reply: "answer"}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     prov,
		Skills:       skills,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	content := agentcore.ContentList{
		agentcore.NewTextContent("look at this"),
		agentcore.NewImageContent(base64.StdEncoding.EncodeToString(tinyPNG), "image/png"),
	}
	// Raw carries a path that does not exist: on the structured path it must
	// never be parsed or read, otherwise Submit would fail or leak existence.
	res, err := h.Submit(context.Background(), SubmitRequest{
		Raw:     "![x](/no/such/file.png)",
		Content: content,
		Skills:  []SkillSelection{{Name: "review", Args: []string{"diff"}}},
	})
	if err != nil {
		t.Fatalf("Submit(structured): %v", err)
	}
	if res.State != SubmitStarted {
		t.Fatalf("Submit state = %v, want SubmitStarted", res.State)
	}

	// Mutate the caller's slice immediately after Submit returns: the host must
	// have deep-copied it, so neither the queued prompt nor RunStarted changes.
	content[0] = agentcore.NewTextContent("MUTATED")

	waitFor(t, "the run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})

	var started RunStarted
	found := false
	for _, ev := range log.snapshot() {
		if rs, ok := ev.(RunStarted); ok {
			started = rs
			found = true
		}
	}
	if !found {
		t.Fatal("no RunStarted frame recorded")
	}
	// Skills first (one leading text block), then the caller's blocks in order.
	if len(started.Content) != 3 {
		t.Fatalf("RunStarted.Content has %d blocks, want 3 (skill + text + image): %#v", len(started.Content), started.Content)
	}
	first, ok := started.Content[0].(agentcore.TextContent)
	if !ok {
		t.Fatalf("RunStarted.Content[0] = %T, want a skill text block", started.Content[0])
	}
	if !strings.Contains(first.Text, `<skill name="review" args="diff">`) {
		t.Fatalf("leading block lost the skill framing:\n%s", first.Text)
	}
	if !strings.Contains(first.Text, "Review diff.") {
		t.Fatalf("leading block lost the expanded skill body:\n%s", first.Text)
	}
	if tc, ok := started.Content[1].(agentcore.TextContent); !ok || tc.Text != "look at this" {
		t.Fatalf("RunStarted.Content[1] = %#v, want the caller's text block (unmutated)", started.Content[1])
	}
	if img, ok := started.Content[2].(agentcore.ImageContent); !ok || img.MimeType != "image/png" {
		t.Fatalf("RunStarted.Content[2] = %#v, want the caller's image block", started.Content[2])
	}
	for _, c := range started.Content {
		if tc, ok := c.(agentcore.TextContent); ok && strings.Contains(tc.Text, "/no/such/file.png") {
			t.Fatalf("Raw path leaked into the message content: %q", tc.Text)
		}
	}
	// The committed user message carries the same blocks (deep-copied again at
	// the append, so the frame and the context do not alias).
	hh.stateMu.Lock()
	msgs := cloneMessageList(hh.binding.agentCtx.Messages)
	hh.stateMu.Unlock()
	var user agentcore.UserMessage
	for _, m := range msgs {
		if u, ok := m.(agentcore.UserMessage); ok {
			user = u
		}
	}
	if len(user.Content) != 3 {
		t.Fatalf("user message content has %d blocks, want 3", len(user.Content))
	}
}

// TestP2_SubmitEmptyContentKeepsLocalImagePath pins the other half of
// TC-PROMPT-002: with no structured Content the local path still parses image
// references and reads the referenced file, so existing callers are unchanged.
func TestP2_SubmitEmptyContentKeepsLocalImagePath(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "pixel.png")
	if err := os.WriteFile(path, tinyPNG, 0o644); err != nil {
		t.Fatalf("write png: %v", err)
	}
	prov := &recordingProvider{reply: "answer"}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     prov,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "look ![a pixel](" + path + ")"}); err != nil {
		t.Fatalf("Submit(local image): %v", err)
	}
	waitFor(t, "the run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})
	hh.stateMu.Lock()
	msgs := cloneMessageList(hh.binding.agentCtx.Messages)
	hh.stateMu.Unlock()
	var user agentcore.UserMessage
	for _, m := range msgs {
		if u, ok := m.(agentcore.UserMessage); ok {
			user = u
		}
	}
	if !agentcore.ContentHasImage(user.Content) {
		t.Fatalf("local image path did not attach the image: %#v", user.Content)
	}
}

// TestP2_QueuedStructuredContentSurvives pins TC-PROMPT-001's queue half: a
// structured prompt submitted while a turn is in flight keeps its content blocks
// in order, its display falls back to the first text block summary, and the
// drained user message still carries the image.
func TestP2_QueuedStructuredContentSurvives(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	prov := &gateScriptProvider{}
	gate := &gatedTool{started: make(chan struct{}), release: make(chan struct{})}
	h, err := New(Spec{
		Model:        "queue-test",
		ProviderName: "queue-test",
		Provider:     prov,
		Tools:        []agentcore.AgentTool{gate},
		// gate is a test-local type -> side_effect; approve so the batch runs.
		Approve: true,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	if res, err := h.Submit(context.Background(), SubmitRequest{Raw: "initial"}); err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit(initial) = (%+v, %v), want SubmitStarted", res, err)
	}
	select {
	case <-gate.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the tool batch never started")
	}

	content := agentcore.ContentList{
		agentcore.NewTextContent("queued  structured"),
		agentcore.NewImageContent(base64.StdEncoding.EncodeToString(tinyPNG), "image/png"),
	}
	res, err := h.Submit(context.Background(), SubmitRequest{Content: content})
	if err != nil || res.State != SubmitQueued {
		t.Fatalf("Submit(structured queued) = (%+v, %v), want SubmitQueued", res, err)
	}
	// Mutate the caller slice after Submit: the queued copy must stand.
	content[0] = agentcore.NewTextContent("MUTATED")

	waitFor(t, "the QueueUpdate for the queued prompt", func() bool {
		ups := queueUpdates(log.snapshot())
		return len(ups) > 0 && len(ups[len(ups)-1].Items) == 1
	})
	ups := queueUpdates(log.snapshot())
	item := ups[len(ups)-1].Items[0]
	if item.Display != "queued structured" {
		t.Fatalf("queued Display = %q, want the first text block summary", item.Display)
	}
	if len(item.Content) != 2 {
		t.Fatalf("queued Content has %d blocks, want 2: %#v", len(item.Content), item.Content)
	}
	if tc, ok := item.Content[0].(agentcore.TextContent); !ok || tc.Text != "queued  structured" {
		t.Fatalf("queued Content[0] = %#v, want the unmutated text block", item.Content[0])
	}
	if _, ok := item.Content[1].(agentcore.ImageContent); !ok {
		t.Fatalf("queued Content[1] = %T, want the image block", item.Content[1])
	}

	close(gate.release)
	waitFor(t, "the run to end", func() bool {
		return log.count(func(ev Event) bool { _, ok := ev.(Done); return ok }) == 1
	})

	// The drained steering message carries the image block intact.
	hh.stateMu.Lock()
	msgs := cloneMessageList(hh.binding.agentCtx.Messages)
	hh.stateMu.Unlock()
	foundImage := false
	for _, m := range msgs {
		if u, ok := m.(agentcore.UserMessage); ok && agentcore.ContentHasImage(u.Content) {
			foundImage = true
		}
	}
	if !foundImage {
		t.Fatalf("queued structured image was dropped on drain: %#v", msgs)
	}
}

// TestP2_FirstTextBlockSummary pins the display fallback helper used when a
// structured prompt has neither Display nor Raw: first non-empty text block,
// whitespace collapsed, rune-truncated to 80.
func TestP2_FirstTextBlockSummary(t *testing.T) {
	if got := firstTextBlockSummary(nil); got != "" {
		t.Fatalf("firstTextBlockSummary(nil) = %q, want empty", got)
	}
	imgOnly := agentcore.ContentList{agentcore.NewImageContent("aGk=", "image/png")}
	if got := firstTextBlockSummary(imgOnly); got != "" {
		t.Fatalf("firstTextBlockSummary(image only) = %q, want empty", got)
	}
	got := firstTextBlockSummary(agentcore.ContentList{
		agentcore.NewImageContent("aGk=", "image/png"),
		agentcore.NewTextContent("  hello\n\tworld  "),
	})
	if got != "hello world" {
		t.Fatalf("firstTextBlockSummary = %q, want %q", got, "hello world")
	}
	long := agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("é", 100))}
	got = firstTextBlockSummary(long)
	if runes := []rune(got); len(runes) != 81 || runes[80] != '…' {
		t.Fatalf("long summary = %q (%d runes), want 80 runes plus an ellipsis", got, len(runes))
	}
}

// TestP2_SnapshotRevAndOnSnapshotChanged pins §3.3 item 4: one shared revision
// counter, Snapshot.Rev sourced from it, a live publish bumping it once per
// publish, a frozen publish doing nothing, and the non-blocking notification.
func TestP2_SnapshotRevAndOnSnapshotChanged(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	var notifications int
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "answer"},
		OnSnapshotChanged: func() {
			notifications++
		},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)

	// New assembles and publishes the initial snapshot: exactly one bump and one
	// signal, and Snapshot.Rev equals the counter.
	if hh.revSnapshot() != 1 {
		t.Fatalf("rev after New = %d, want 1", hh.revSnapshot())
	}
	if got := h.Snapshot().Rev; got != 1 {
		t.Fatalf("Snapshot.Rev after New = %d, want 1", got)
	}
	if notifications != 1 {
		t.Fatalf("OnSnapshotChanged calls after New = %d, want 1", notifications)
	}

	// A desired-configuration write publishes a new snapshot and advances both
	// the counter and the snapshot's Rev together.
	if _, err := h.SetThinking(context.Background(), agentcore.ThinkingHigh); err != nil {
		t.Fatalf("SetThinking: %v", err)
	}
	revAfterSet := hh.revSnapshot()
	if revAfterSet <= 1 {
		t.Fatalf("rev after SetThinking = %d, want above 1", revAfterSet)
	}
	if got := h.Snapshot().Rev; got != revAfterSet {
		t.Fatalf("Snapshot.Rev = %d, want the counter value %d", got, revAfterSet)
	}
	if notifications != 2 {
		t.Fatalf("OnSnapshotChanged calls = %d after one setter publish, want 2", notifications)
	}

	// Session-scoped frames share the same counter and always sit above the
	// snapshot revision that was published before them.
	hh.stateMu.Lock()
	hh.publishLocked(Notice{Text: "n"})
	hh.stateMu.Unlock()
	if got := hh.revSnapshot(); got <= revAfterSet {
		t.Fatalf("rev after a sequencer frame = %d, want above %d", got, revAfterSet)
	}
	if got := h.Snapshot().Rev; got != revAfterSet {
		t.Fatalf("a sequencer frame moved Snapshot.Rev from %d to %d", revAfterSet, got)
	}

	// Once the snapshot is frozen, a publish is a no-op: no counter bump, no
	// notification, no snapshot change.
	hh.stateMu.Lock()
	hh.frozen.Store(hh.snapshot.Load())
	hh.stateMu.Unlock()
	revFrozen := hh.revSnapshot()
	snapFrozen := h.Snapshot()
	notesFrozen := notifications
	hh.stateMu.Lock()
	hh.publishSnapshotLocked()
	hh.stateMu.Unlock()
	if got := hh.revSnapshot(); got != revFrozen {
		t.Fatalf("publish after freeze moved rev from %d to %d", revFrozen, got)
	}
	if notifications != notesFrozen {
		t.Fatalf("publish after freeze notified: %d -> %d", notesFrozen, notifications)
	}
	if got := h.Snapshot(); got.Rev != snapFrozen.Rev {
		t.Fatalf("frozen snapshot Rev changed: %d -> %d", snapFrozen.Rev, got.Rev)
	}
}
