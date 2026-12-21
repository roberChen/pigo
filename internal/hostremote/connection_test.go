package hostremote

// Tests for the connection-loss report (TC-TUI-013): when the client
// connection dies while a run is live, the adapter closes the run out with one
// failed Done frame; an idle connection, a deliberate Close, and a real Done
// that won the race stay untouched.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
)

// TestConnectionLossReportUnit pins the pure report rules without a transport.
func TestConnectionLossReportUnit(t *testing.T) {
	t.Run("a live run gets one failed Done", func(t *testing.T) {
		h := newUnitHost()
		h.markLiveRun("r1")
		h.reportConnectionLost()
		h.reportConnectionLost()

		q := drainQueue(h)
		if len(q) != 1 {
			t.Fatalf("queued frames = %d, want exactly one Done", len(q))
		}
		d, ok := q[0].(agenthost.Done)
		if !ok {
			t.Fatalf("queued frame = %T, want Done", q[0])
		}
		if d.RunID != "r1" {
			t.Fatalf("Done.RunID = %q, want r1", d.RunID)
		}
		if !errors.Is(d.Err, errConnectionLost) {
			t.Fatalf("Done.Err = %v, want %v", d.Err, errConnectionLost)
		}
	})

	t.Run("an idle connection reports nothing", func(t *testing.T) {
		h := newUnitHost()
		h.reportConnectionLost()
		if q := drainQueue(h); len(q) != 0 {
			t.Fatalf("idle loss queued %v, want nothing", q)
		}
	})

	t.Run("a closing adapter reports nothing", func(t *testing.T) {
		h := newUnitHost()
		h.markLiveRun("r1")
		h.mu.Lock()
		h.closing = true
		h.mu.Unlock()
		h.reportConnectionLost()
		if q := drainQueue(h); len(q) != 0 {
			t.Fatalf("closing adapter queued %v, want nothing", q)
		}
	})

	t.Run("a real Done after the synthesized one is dropped once", func(t *testing.T) {
		h := newUnitHost()
		h.markLiveRun("r1")
		h.reportConnectionLost()
		drainQueue(h)

		if !h.dropDuplicateDone("r1") {
			t.Fatal("the real Done for the reported run was not dropped")
		}
		if h.dropDuplicateDone("r1") {
			t.Fatal("the duplicate filter fired twice for one run")
		}
		if h.dropDuplicateDone("r2") {
			t.Fatal("a Done for another run was dropped")
		}
	})

	t.Run("a real Done that arrives first suppresses the report", func(t *testing.T) {
		h := newUnitHost()
		h.markLiveRun("r1")
		h.clearLiveRun()
		h.reportConnectionLost()
		if q := drainQueue(h); len(q) != 0 {
			t.Fatalf("a run already ended by Done still produced %v", q)
		}
	})
}

// TestMiniredConnectionLossClosesTheLiveRun pins the end-to-end path: a run is
// live, the client connection dies, and the adapter delivers one failed Done
// instead of leaving the front-end running forever.
func TestMiniredConnectionLossClosesTheLiveRun(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	sink := collectEvents(h)
	host := m.factory.last(t)

	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "go"})
	waitUntil(t, "the run started reached the front-end", func() bool {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		for _, ev := range sink.events {
			if rs, ok := ev.(agenthost.RunStarted); ok && rs.RunID == "r1" {
				return true
			}
		}
		return false
	})

	// Drop the connection without closing the adapter: the session is left
	// running host-side, and the front-end has to be told it lost the stream.
	if err := c.Close(); err != nil {
		t.Fatalf("client Close: %v", err)
	}
	waitUntil(t, "the connection-loss Done reached the front-end", func() bool {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		for _, ev := range sink.events {
			if d, ok := ev.(agenthost.Done); ok {
				return d.RunID == "r1" && errors.Is(d.Err, errConnectionLost)
			}
		}
		return false
	})
}

// TestMiniredConnectionLossWhileIdleIsSilent is the other half: a connection
// that dies with no run in flight produces no synthetic Done.
func TestMiniredConnectionLossWhileIdleIsSilent(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	sink := collectEvents(h)

	if err := c.Close(); err != nil {
		t.Fatalf("client Close: %v", err)
	}
	// The watcher exits once the client is gone; give it time to (not) report.
	time.Sleep(150 * time.Millisecond)
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, ev := range sink.events {
		if _, ok := ev.(agenthost.Done); ok {
			t.Fatalf("an idle connection produced a Done: %#v", ev)
		}
	}
}

// TestWaitConnectionStopsOnClose pins that Close stops the watcher without a
// report: the adapter is halted before the client connection ends.
func TestWaitConnectionStopsOnClose(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Close waits for bgWG, so reaching here means the watcher returned without
	// blocking forever on a connection it no longer reads.
	time.Sleep(50 * time.Millisecond)
}
