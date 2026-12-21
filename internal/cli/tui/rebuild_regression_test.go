package tui

// Regression tests for the remote full-rebuild handoff at the TUI seam
// (resync.go, spec-host-standard-interface §7.2, TC-TUI-006, TC-TUI-014).
//
// The host double here mirrors the two-channel seam internal/hostremote exposes
// to the TUI (an ordered Events stream carrying the in-band RebuildReady fence
// and a one-entry Rebuilds snapshot channel) and a live AttachTool, so the
// snapshot lookup, the reset, the tail restore and the attachment bookkeeping
// are exercised on the same path a remote session uses.
//
// The defect these pin: the old second-reader design could replay the live tail
// on top of the authoritative transcript ("hel" + "hello" -> "helhello") or lose
// it entirely, depending on which reader won. Applying the snapshot at its own
// RebuildReady frame makes the result independent of the frame order: frames
// before the fence are behind the reset, frames after it fold onto the rebuilt
// transcript, and the next live delta continues the same stream cursor.

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// rebuildWireHost is a realistic remote-host double: it publishes the same
// events/rebuilds channel pair internal/hostremote does and hands out a live
// attachment per tool call so the model's attachment bookkeeping is exercised.
type rebuildWireHost struct {
	*fakeHost
	events   chan agenthost.Event
	rebuilds chan agenthost.RebuildSnapshot

	attMu sync.Mutex
	atts  map[string]*rebuildWireAttachment
}

// rebuildWireAttachment is one live attachment handed out by AttachTool.
type rebuildWireAttachment struct {
	views    chan agenthost.ToolViewFrame
	once     sync.Once
	detached atomic.Bool
}

func newRebuildWireHost() *rebuildWireHost {
	return &rebuildWireHost{
		fakeHost: &fakeHost{},
		events:   make(chan agenthost.Event, 64),
		rebuilds: make(chan agenthost.RebuildSnapshot, 1),
		atts:     map[string]*rebuildWireAttachment{},
	}
}

func (h *rebuildWireHost) Events() <-chan agenthost.Event { return h.events }

func (h *rebuildWireHost) Rebuilds() <-chan agenthost.RebuildSnapshot { return h.rebuilds }

func (h *rebuildWireHost) AttachTool(callID string) (agenthost.ToolAttachment, error) {
	h.attMu.Lock()
	defer h.attMu.Unlock()
	if _, ok := h.atts[callID]; ok {
		return agenthost.ToolAttachment{}, agenthost.ErrAttached
	}
	a := &rebuildWireAttachment{views: make(chan agenthost.ToolViewFrame, 1)}
	h.atts[callID] = a
	return agenthost.ToolAttachment{
		Views: a.views,
		Send:  func(agentcore.ToolInput) error { return nil },
		Detach: func() {
			a.once.Do(func() {
				a.detached.Store(true)
				close(a.views)
			})
		},
	}, nil
}

// attached reports whether callID was attached at least once.
func (h *rebuildWireHost) attached(callID string) bool {
	h.attMu.Lock()
	defer h.attMu.Unlock()
	_, ok := h.atts[callID]
	return ok
}

// detached reports whether the attachment for callID was detached.
func (h *rebuildWireHost) detached(callID string) bool {
	h.attMu.Lock()
	a := h.atts[callID]
	h.attMu.Unlock()
	return a != nil && a.detached.Load()
}

// newRebuildWireHarness builds a sized model over the realistic rebuild host.
func newRebuildWireHarness(t *testing.T) (*testHarness, *rebuildWireHost) {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	host := newRebuildWireHost()
	m := NewModel(Options{}, host, nil, nil)
	stripBanner(&m)
	h := newTestHarnessForModel(t, m)
	h.resize(120, 60)
	return h, host
}

// publishSnapshot puts one snapshot in the host's one-entry rebuild channel.
func (h *rebuildWireHost) publishSnapshot(t *testing.T, snap agenthost.RebuildSnapshot) {
	t.Helper()
	select {
	case h.rebuilds <- snap:
	default:
		t.Fatalf("the rebuild channel is full; the snapshot %d was not drained", snap.Generation)
	}
}

// countRoleBlocks counts transcript blocks with the given role.
func countRoleBlocks(m Model, role blockRole) int {
	n := 0
	for _, b := range m.transcript.blocks {
		if b.role == role {
			n++
		}
	}
	return n
}

// rebuildHistory is the committed conversation the snapshots below deliver: one
// user turn, one assistant answer and one finished tool call with its result.
func rebuildHistory() agentcore.MessageList {
	return agentcore.MessageList{
		userText("committed prompt"),
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content: agentcore.ContentList{
				agentcore.NewTextContent("committed answer"),
				agentcore.NewToolCallContent("call-0", "read", []byte(`{"path":"x.go"}`)),
			},
			StopReason: agentcore.StopReasonToolUse,
		},
		agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "call-0",
			ToolName:   "read",
			Content:    agentcore.ContentList{agentcore.NewTextContent("file body")},
		},
	}
}

// rebuildTail is the authoritative unfinished turn: the same text the front-end
// may already have seen part of ("hel"), the thinking that goes with it, a tool
// call history already committed (call-0, must not be duplicated) and one live
// running call (call-1).
func rebuildTail() *agenthost.TurnTail {
	return &agenthost.TurnTail{
		RunID:    "run-1",
		Prompt:   "go",
		Text:     "hello",
		Thinking: "half a thought",
		Tools: []agenthost.TurnTailTool{
			{ID: "call-0", Name: "read", Input: map[string]any{"path": "x.go"}, Status: "done", Result: "file body"},
			{ID: "call-1", Name: "bash", Input: map[string]any{"cmd": "ls"}, Status: "running"},
		},
	}
}

// TestRebuildConvergesTailOnceAcrossOrders is the duplication regression: the
// transcript already holds the streamed prefix "hel", and the authoritative
// snapshot carries history + tail "hello". In every frame order the rebuilt
// transcript must hold exactly one "hello" (no "helhello", no "helhel"), one
// thinking block, no duplicated committed tool card, one card per live tail
// tool, and a live delta after the fence must continue the same stream cursor.
func TestRebuildConvergesTailOnceAcrossOrders(t *testing.T) {
	cases := []struct {
		name string
		// pre are the frames the ordered stream delivered ahead of the
		// RebuildReady fence (they are behind the reset).
		pre []agenthost.Event
		// post are the frames delivered after the fence (they fold onto the
		// rebuilt transcript).
		post      []agenthost.Event
		wantFinal string
	}{
		{
			name: "stale pre-fence deltas are replaced by the reset",
			pre: []agenthost.Event{
				agenthost.TextDelta{RunID: "run-1", Delta: "hel"},
				agenthost.TextDelta{RunID: "run-1", Delta: "lo"},
				agenthost.ThinkingDelta{RunID: "run-1", Text: "half"},
			},
			post:      []agenthost.Event{agenthost.TextDelta{RunID: "run-1", Delta: " world"}},
			wantFinal: "hello world",
		},
		{
			name: "a full restatement before the fence still lands once",
			pre: []agenthost.Event{
				agenthost.TextDelta{RunID: "run-1", Delta: "hel"},
				agenthost.TextDelta{RunID: "run-1", Delta: "hello"},
			},
			post:      []agenthost.Event{agenthost.TextDelta{RunID: "run-1", Delta: "!"}},
			wantFinal: "hello!",
		},
		{
			name: "frames after the fence continue the rebuilt cursors",
			pre:  []agenthost.Event{agenthost.TextDelta{RunID: "run-1", Delta: "h"}},
			post: []agenthost.Event{
				agenthost.TextDelta{RunID: "run-1", Delta: " world"},
				agenthost.ThinkingDelta{RunID: "run-1", Text: "half a thought, and more"},
				agenthost.TextDelta{RunID: "run-1", Delta: "!"},
			},
			wantFinal: "hello world!",
		},
		{
			name:      "a front-end that missed every delta gets the whole tail",
			pre:       nil,
			post:      []agenthost.Event{agenthost.TextDelta{RunID: "run-1", Delta: " again"}},
			wantFinal: "hello again",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, host := newRebuildWireHarness(t)
			for _, ev := range tc.pre {
				h.apply(hostEventMsg{ev: ev})
			}
			// The front-end has seen the streamed prefix before the rebuild.
			if len(tc.pre) > 0 && liveAssistantText(h.m) == "" {
				t.Fatalf("precondition: no live assistant text before the rebuild (transcript:\n%s)", h.transcript())
			}

			host.publishSnapshot(t, agenthost.RebuildSnapshot{
				Generation: 1,
				History:    rebuildHistory(),
				Tail:       rebuildTail(),
			})
			h.apply(hostEventMsg{ev: agenthost.RebuildReady{Generation: 1}})

			if got := liveAssistantText(h.m); got != "hello" {
				t.Fatalf("live assistant text right after the fence = %q, want %q exactly once", got, "hello")
			}
			if got := liveThinkingText(h.m); got != "half a thought" {
				t.Fatalf("live thinking text right after the fence = %q, want %q exactly once", got, "half a thought")
			}
			// History's assistant block plus the single streaming tail block.
			if n := countRoleBlocks(h.m, roleAssistant); n != 2 {
				t.Fatalf("assistant blocks after the fence = %d, want 2 (committed answer + one live tail)", n)
			}
			if n := countRoleBlocks(h.m, roleThinking); n != 1 {
				t.Fatalf("thinking blocks after the fence = %d, want 1", n)
			}
			// One committed tool card from history plus the one live tail tool;
			// the tail's restatement of call-0 must not add a second card.
			if n := countRoleBlocks(h.m, roleTool); n != 2 {
				t.Fatalf("tool blocks after the fence = %d, want 2 (call-0 from history + live call-1)", n)
			}
			card0, ok := h.m.toolCards["call-0"]
			if !ok {
				t.Fatal("the committed tool card call-0 is missing from the model")
			}
			if card0.state != cardSuccess {
				t.Errorf("committed card call-0 state = %v, want the card seeded from history", card0.state)
			}
			if _, ok := h.m.toolCards["call-1"]; !ok {
				t.Fatal("the live tail tool card call-1 is missing from the model")
			}
			if _, held := h.m.attachments["call-1"]; !held {
				t.Fatalf("the live tail tool call-1 is not attached: %v", h.m.attachments)
			}
			if !host.attached("call-1") {
				t.Fatal("the live tail tool call-1 never reached AttachTool")
			}
			if got := countOccurrences(h.transcript(), "committed prompt"); got != 1 {
				t.Errorf("committed prompt appears %d times, want 1:\n%s", got, h.transcript())
			}
			if got := countOccurrences(h.screenText(), "hello"); got != 1 {
				t.Errorf("the painted frame repeats the answer %d times:\n%s", got, h.screenText())
			}

			for _, ev := range tc.post {
				h.apply(hostEventMsg{ev: ev})
			}
			if got := liveAssistantText(h.m); got != tc.wantFinal {
				t.Errorf("live assistant text after the post-fence frames = %q, want %q", got, tc.wantFinal)
			}
			if n := countRoleBlocks(h.m, roleAssistant); n != 2 {
				t.Errorf("a post-fence delta opened a second streaming block: assistant blocks = %d", n)
			}
			if n := countRoleBlocks(h.m, roleThinking); n != 1 {
				t.Errorf("a post-fence thinking update duplicated the thinking block: blocks = %d", n)
			}
			if got := liveThinkingText(h.m); !strings.HasPrefix(got, "half a thought") {
				t.Errorf("live thinking text after the post-fence frames = %q, want the cumulative chain once", got)
			}
			if got := countOccurrences(h.screenText(), "hello"); got != 1 {
				t.Errorf("after the post-fence frames the painted frame repeats the answer %d times:\n%s", got, h.screenText())
			}
		})
	}
}

// TestRebuildGenerationHandlingRegression pins the generation fence: a snapshot
// newer than the frame being processed is held until its own fence (applying it
// early would put later state under earlier frames), an older stale snapshot is
// dropped rather than applied at a newer fence, and a fence without any matching
// snapshot leaves the transcript alone.
func TestRebuildGenerationHandlingRegression(t *testing.T) {
	t.Run("a newer snapshot is held until its own fence", func(t *testing.T) {
		h, host := newRebuildWireHarness(t)
		host.publishSnapshot(t, agenthost.RebuildSnapshot{
			Generation: 3,
			History:    agentcore.MessageList{userText("third rebuild")},
			Tail:       &agenthost.TurnTail{RunID: "run-3", Text: "third tail"},
		})
		h.apply(hostEventMsg{ev: agenthost.RebuildReady{Generation: 2}})

		if strings.Contains(h.transcript(), "third rebuild") {
			t.Fatalf("a superseded fence applied the newer snapshot early:\n%s", h.transcript())
		}
		if h.m.pendingRebuild == nil || h.m.pendingRebuild.Generation != 3 {
			t.Fatalf("the newer snapshot was not held for its own fence: %+v", h.m.pendingRebuild)
		}
		h.apply(hostEventMsg{ev: agenthost.RebuildReady{Generation: 3}})
		if !strings.Contains(h.transcript(), "third rebuild") {
			t.Fatalf("the held snapshot was not applied at its own fence:\n%s", h.transcript())
		}
		if got := liveAssistantText(h.m); got != "third tail" {
			t.Errorf("live assistant text = %q, want the held snapshot's tail", got)
		}
		if h.m.pendingRebuild != nil {
			t.Errorf("pending snapshot not cleared after applying it: %+v", h.m.pendingRebuild)
		}
	})

	t.Run("an older stale snapshot is dropped at a newer fence", func(t *testing.T) {
		h, host := newRebuildWireHarness(t)
		h.m.transcript.addUser("existing turn")
		host.publishSnapshot(t, agenthost.RebuildSnapshot{
			Generation: 1,
			History:    agentcore.MessageList{userText("stale history")},
		})
		h.apply(hostEventMsg{ev: agenthost.RebuildReady{Generation: 2}})

		if strings.Contains(h.transcript(), "stale history") {
			t.Fatalf("a stale snapshot was applied at a newer fence:\n%s", h.transcript())
		}
		if !strings.Contains(h.transcript(), "existing turn") {
			t.Fatalf("a fence with no matching snapshot wiped the transcript:\n%s", h.transcript())
		}
		if h.m.pendingRebuild != nil {
			t.Fatalf("a stale snapshot was held instead of dropped: %+v", h.m.pendingRebuild)
		}
		// The snapshot that really belongs to generation 2 still applies.
		host.publishSnapshot(t, agenthost.RebuildSnapshot{
			Generation: 2,
			History:    agentcore.MessageList{userText("fresh history")},
		})
		h.apply(hostEventMsg{ev: agenthost.RebuildReady{Generation: 2}})
		if !strings.Contains(h.transcript(), "fresh history") {
			t.Fatalf("the matching snapshot was not applied:\n%s", h.transcript())
		}
	})

	t.Run("a fence with no snapshot at all is a no-op", func(t *testing.T) {
		h, _ := newRebuildWireHarness(t)
		h.m.transcript.addUser("kept")
		h.apply(hostEventMsg{ev: agenthost.RebuildReady{Generation: 9}})
		if !strings.Contains(h.transcript(), "kept") {
			t.Fatalf("a fence without a snapshot changed the transcript:\n%s", h.transcript())
		}
	})
}

// TestRebuildDetachesOrphanedAttachments pins the attachment bookkeeping of the
// reset: an attachment whose card the authoritative snapshot no longer carries
// is detached and dropped, while a tail tool that is still live keeps the
// attachment chain it already had (a restated live call is not attached twice).
func TestRebuildDetachesOrphanedAttachments(t *testing.T) {
	h, host := newRebuildWireHarness(t)
	h.apply(hostEventMsg{ev: agenthost.ToolStart{RunID: "run-1", ID: "call-9", Name: "bash", Input: map[string]any{"cmd": "ls"}}})
	if _, held := h.m.attachments["call-9"]; !held {
		t.Fatalf("precondition: call-9 is not attached: %v", h.m.attachments)
	}

	// A rebuild whose history and tail no longer mention call-9.
	host.publishSnapshot(t, agenthost.RebuildSnapshot{
		Generation: 1,
		History:    agentcore.MessageList{userText("committed prompt")},
	})
	h.apply(hostEventMsg{ev: agenthost.RebuildReady{Generation: 1}})

	if _, held := h.m.attachments["call-9"]; held {
		t.Fatalf("the orphaned attachment survived the rebuild: %v", h.m.attachments)
	}
	if _, ok := h.m.toolCards["call-9"]; ok {
		t.Fatal("the orphaned tool card survived the rebuild")
	}
	if !host.detached("call-9") {
		t.Fatal("the orphaned attachment was not detached at the host")
	}
	if n := countRoleBlocks(h.m, roleTool); n != 0 {
		t.Fatalf("tool blocks after dropping the orphan = %d, want 0", n)
	}

	// A live tail tool that was already attached keeps exactly that attachment:
	// the rebuilt card is re-indexed but the host is not asked for a second one.
	h.apply(hostEventMsg{ev: agenthost.ToolStart{RunID: "run-2", ID: "call-10", Name: "bash", Input: map[string]any{"cmd": "pwd"}}})
	if !host.attached("call-10") {
		t.Fatal("precondition: call-10 never reached AttachTool")
	}
	host.publishSnapshot(t, agenthost.RebuildSnapshot{
		Generation: 2,
		History:    agentcore.MessageList{userText("committed prompt")},
		Tail: &agenthost.TurnTail{
			RunID: "run-2",
			Tools: []agenthost.TurnTailTool{{ID: "call-10", Name: "bash", Input: map[string]any{"cmd": "pwd"}, Status: "running"}},
		},
	})
	h.apply(hostEventMsg{ev: agenthost.RebuildReady{Generation: 2}})

	if _, held := h.m.attachments["call-10"]; !held {
		t.Fatalf("the restated live tail tool lost its attachment: %v", h.m.attachments)
	}
	if host.detached("call-10") {
		t.Fatal("a restated live tail tool was detached by its own rebuild")
	}
	if n := countRoleBlocks(h.m, roleTool); n != 1 {
		t.Fatalf("tool blocks after the restated tail = %d, want 1", n)
	}
}

// TestLocalHostNeverReadsRebuildsIndependently pins the local half of the
// capability contract (TC-TUI-001: zero regression on the local path): a host
// without Rebuilds()/RebuildReady has no rebuild channel, and even a stray
// RebuildReady frame cannot reset a transcript the local host built from live
// events — including a streaming assistant block and its thinking.
func TestLocalHostNeverReadsRebuildsIndependently(t *testing.T) {
	h := newTestHarnessWithFakeHost(t, &fakeHost{}, 100, 30)
	if _, ok := h.m.h.(historyRebuildHost); ok {
		t.Fatal("a plain fakeHost unexpectedly implements the rebuild capability")
	}
	if h.m.rebuildCh != nil {
		t.Fatalf("model over a local host got a rebuild channel: %T", h.m.h)
	}
	h.m.transcript.addUser("local prompt")
	h.m.transcript.appendDelta("local answer")
	h.m.transcript.setThinking("local thinking")
	h.m.relayout()

	h.apply(hostEventMsg{ev: agenthost.RebuildReady{Generation: 1}})
	if !strings.Contains(h.transcript(), "local prompt") {
		t.Fatalf("a RebuildReady frame reset a local transcript:\n%s", h.transcript())
	}
	if got := liveAssistantText(h.m); got != "local answer" {
		t.Errorf("live assistant text after a stray fence = %q, want local answer", got)
	}
	if got := liveThinkingText(h.m); got != "local thinking" {
		t.Errorf("live thinking text after a stray fence = %q, want local thinking", got)
	}
	if h.m.pendingRebuild != nil {
		t.Errorf("a local model buffered a rebuild snapshot: %+v", h.m.pendingRebuild)
	}
}
