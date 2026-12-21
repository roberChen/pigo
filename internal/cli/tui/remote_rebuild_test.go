package tui

// This file pins the remote full-rebuild handoff end to end through the real
// stack (spec-host-standard-interface §7.2, TC-TUI-006, TC-TUI-014): a real
// hostserver/hostmanager/agenthost session streaming a long answer over the
// socket and HTTP transports, the real hostclient and internal/hostremote
// adapter, and the TUI model. The model stops reading while the burst streams,
// so the adapter's own bounded queue drops frames and forces an authoritative
// history rebuild (forceHistory): one RebuildSnapshot ordered by an in-band
// RebuildReady fence.
// The unfinished turn's streamed text must converge to exactly one copy — the
// old two-reader handoff duplicated or lost it — and the rest of the run must
// finish cleanly.

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostremote"
)

// TestTUIRemoteRebuildOverflowConverges drives a real remote run whose burst
// overflows the adapter's outbound queue while the TUI is not reading, then
// drains the model through the resulting full rebuild and the end of the run.
func TestTUIRemoteRebuildOverflowConverges(t *testing.T) {
	for _, wire := range []tuiTransport{tuiSocketTransport, tuiHTTPTransport} {
		t.Run(string(wire), func(t *testing.T) { runRemoteRebuildOverflow(t, wire) })
	}
}

// runRemoteRebuildOverflow is the scenario for one wire.
func runRemoteRebuildOverflow(t *testing.T, wire tuiTransport) {
	// The burst must exceed the adapter's outbound queue (eventQueueCap = 1024)
	// plus the 64-slot events channel the pump fills before blocking.
	const burst = 1200

	cwd := t.TempDir()
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)

	burstDone := make(chan struct{})
	hold := make(chan struct{})
	chunks := make([]string, 0, burst+2)
	chunks = append(chunks, "hel", "lo")
	var full strings.Builder
	full.WriteString("hello")
	for i := 0; i < burst; i++ {
		chunks = append(chunks, "!")
		full.WriteString("!")
	}
	wantText := full.String()

	factory := &tuiHostFactory{
		newProvider: func() *tuiScriptProvider {
			return &tuiScriptProvider{turns: []tuiTurn{{chunks: chunks, burstDone: burstDone, hold: hold}}}
		},
		tools: func(string) []agentcore.AgentTool { return nil },
	}
	fixture := startTUIHost(t, factory, cwd, home, wire == tuiHTTPTransport)
	client := fixture.connect(t, wire)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := hostremote.Open(ctx, hostremote.Options{Client: client, Cwd: cwd})
	if err != nil {
		t.Fatalf("hostremote.Open: %v", err)
	}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer ccancel()
		_ = h.Close(cctx)
	})

	m := newRemoteTUIModel(t, h, nil)
	if m.rebuildCh == nil {
		t.Fatal("the remote model was not wired to the adapter's Rebuilds() channel")
	}

	m = submitPrompt(t, m, "stream a long answer")

	// Wait until the provider has emitted every chunk, without reading the host
	// events channel: the pump fills its 64-slot channel and blocks, the adapter
	// queue (1024) piles up the spare frames and drops the excess, and the next
	// rebuild must therefore fall back on authoritative history.
	select {
	case <-burstDone:
	case <-time.After(tuiRemotePromptTimeout):
		t.Fatal("the scripted provider never emitted its burst")
	}
	eventChanCap := cap(m.h.Events())
	bufferDeadline := time.Now().Add(10 * time.Second)
	for len(m.h.Events()) < eventChanCap {
		if time.Now().After(bufferDeadline) {
			t.Fatalf("the adapter never buffered frames while the model was not reading (buffered=%d)", len(m.h.Events()))
		}
		time.Sleep(2 * time.Millisecond)
	}
	// The channel is full and the pump is parked on its next send; give the wire
	// and the dispatcher time to route the rest of the burst into the adapter's
	// own queue so the overflow has certainly happened before draining starts.
	time.Sleep(300 * time.Millisecond)

	var (
		events        []agenthost.Event
		sawFence      bool
		resetToBanner bool
		textDeltas    int
		released      bool
	)
	deadline := time.After(tuiRemotePromptTimeout)
drive:
	for {
		select {
		case ev, ok := <-m.h.Events():
			if !ok {
				t.Fatalf("host event channel closed before Done (frames: %v)", summarizeRebuildFrames(events))
			}
			events = append(events, ev)
			next, _ := updateModel(t, m, hostEventMsg{ev: ev})
			m = next
			switch ev.(type) {
			case agenthost.TextDelta:
				textDeltas++
			case agenthost.RebuildReady:
				sawFence = true
				// The snapshot is applied at its own fence: the transcript was
				// rebuilt (applyRebuildSnapshot re-adds the banner the harness
				// stripped) and the unfinished turn is live in one stream cursor.
				if got := liveAssistantText(m); got == "" {
					t.Fatalf("the rebuilt transcript has no live tail after the fence (frames: %v)", summarizeRebuildFrames(events))
				}
				resetToBanner = countRoleBlocks(m, roleBanner) > 0
				if m.pendingRebuild != nil {
					t.Fatalf("the fence did not consume its snapshot: %+v", m.pendingRebuild)
				}
				if !released {
					released = true
					// Let the host finish the turn now that the rebuild happened.
					close(hold)
				}
			case agenthost.Done:
				break drive
			}
			// Fail fast if the rebuild never happens: the run is held open, so
			// waiting for Done would only hide the missing fence behind a timeout.
			if !sawFence && textDeltas >= len(chunks) {
				if !released {
					released = true
					close(hold)
				}
				t.Fatalf("the adapter never rebuilt (frames=%d, text.delta=%d of %d chunks; the queue overflow should have forced a history rebuild)",
					len(events), textDeltas, len(chunks))
			}
		case <-deadline:
			if !released {
				close(hold)
			}
			t.Fatalf("the run did not finish within %s (frames: %v)", tuiRemotePromptTimeout, summarizeRebuildFrames(events))
		}
	}
	if !released {
		close(hold)
	}

	if !sawFence {
		t.Fatalf("no RebuildReady fence was delivered (frames: %v)", summarizeRebuildFrames(events))
	}
	if !resetToBanner {
		t.Error("the RebuildReady fence did not apply the snapshot (the transcript was not reset)")
	}
	// The overflow really dropped frames: the model saw fewer text deltas than
	// the provider emitted, which is exactly what made the rebuild necessary.
	if textDeltas >= len(chunks) {
		t.Fatalf("the model saw %d of %d text deltas: the overflow path was not exercised", textDeltas, len(chunks))
	}

	// The answer converged to exactly one copy: one assistant block whose body is
	// the whole authoritative text, never "helhello" or a duplicated tail.
	var answers []string
	for _, b := range m.transcript.blocks {
		if b.role == roleAssistant {
			answers = append(answers, b.text)
		}
	}
	if len(answers) != 1 {
		t.Fatalf("assistant blocks after the run = %d, want 1 (the rebuilt tail, finalized): %q", len(answers), answers)
	}
	if answers[0] != wantText {
		if len(answers[0]) > 64 || len(wantText) > 64 {
			t.Fatalf("assistant text after the run = %d bytes, want %d bytes (prefix %q, want prefix %q)",
				len(answers[0]), len(wantText), prefix(answers[0], 16), prefix(wantText, 16))
		}
		t.Fatalf("assistant text after the run = %q, want %q", answers[0], wantText)
	}
	text := transcriptText(m.transcript)
	if got := strings.Count(text, "hello"); got != 1 {
		t.Fatalf("the transcript repeats the answer prefix %d times, want 1:\n%s", got, prefix(text, 160))
	}
	if got := strings.Count(answers[0], "!"); got != burst {
		t.Fatalf("the answer holds %d trailing chunks, want %d", got, burst)
	}
	if m.running {
		t.Error("model still running after Done")
	}
	if m.ask != nil || m.permission != nil {
		t.Errorf("a panel outlived the run: ask=%+v permission=%+v", m.ask, m.permission)
	}
}

// summarizeRebuildFrames condenses a burst of frames into per-kind counters so
// a failure message stays readable even after a thousand text deltas.
func summarizeRebuildFrames(events []agenthost.Event) string {
	counts := map[string]int{}
	var order []string
	for _, ev := range events {
		name := "other"
		switch ev.(type) {
		case agenthost.RunStarted:
			name = "run.started"
		case agenthost.TextDelta:
			name = "text.delta"
		case agenthost.RebuildReady:
			name = "rebuild.ready"
		case agenthost.TurnEnd:
			name = "turn.end"
		case agenthost.Done:
			name = "done"
		}
		if counts[name] == 0 {
			order = append(order, name)
		}
		counts[name]++
	}
	var b strings.Builder
	b.WriteString("total=")
	b.WriteString(strconv.Itoa(len(events)))
	for _, name := range order {
		b.WriteString(" ")
		b.WriteString(name)
		b.WriteString("=")
		b.WriteString(strconv.Itoa(counts[name]))
	}
	return b.String()
}

// prefix returns at most n bytes of s for a failure message.
func prefix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
