package agenthost

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// startTranscriptHost starts the existing gated background-child fixture and
// returns its stable public id. No transcript-specific runtime internals are
// needed in this package: the test crosses the same real jobs registry used in
// production.
func startTranscriptHost(t *testing.T) (*agentHost, string) {
	t.Helper()
	h, fx := newBackgroundJobHost(t)
	res, err := h.Submit(context.Background(), SubmitRequest{Raw: "start a transcript child"})
	if err != nil || res.State != SubmitStarted {
		t.Fatalf("Submit = (%+v, %v), want SubmitStarted", res, err)
	}
	select {
	case <-fx.child.started:
	case <-time.After(10 * time.Second):
		t.Fatal("background child did not start")
	}
	var id string
	waitFor(t, "a live transcript target", func() bool {
		rows, _ := h.SubAgentsSnapshot()
		if len(rows) == 1 {
			id = rows[0].ID
			return id != ""
		}
		return false
	})
	return h, id
}

func TestSubAgentTranscriptHostNormalAndErrors(t *testing.T) {
	h, id := startTranscriptHost(t)

	// The explicit session id is intentionally unrelated to the active session:
	// the local host ignores it and uses the registry that survives switches.
	snap, err := h.SubAgentTranscript(context.Background(), "captured-old-session", id,
		agentcore.SubAgentTranscriptQuery{WatchID: "watch-1", Pin: true, PinSeq: 1})
	if err != nil {
		t.Fatalf("SubAgentTranscript: %v", err)
	}
	if snap.ID != id || snap.Instance == 0 || !snap.Pinned || snap.Blocks == nil {
		t.Fatalf("snapshot = %+v, want addressed, pinned instance with non-nil blocks", snap)
	}
	foundPrompt := false
	for _, block := range snap.Blocks {
		if strings.Contains(block.Text, "inspect the repository") {
			foundPrompt = true
		}
	}
	if !foundPrompt {
		t.Fatalf("snapshot omitted the delegated prompt: %+v", snap.Blocks)
	}

	if _, err := h.SubAgentTranscript(context.Background(), "s", "missing", agentcore.SubAgentTranscriptQuery{}); !errors.Is(err, agentcore.ErrNoSuchSubAgent) || !errors.Is(err, ErrNoSuchSubAgent) {
		t.Fatalf("missing target error = %v, want the shared no-such-sub-agent sentinel", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.SubAgentTranscript(ctx, "s", id, agentcore.SubAgentTranscriptQuery{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled transcript error = %v, want context.Canceled", err)
	}

	// Same-value aliases are part of the public optional-capability contract.
	if ErrNoSuchSubAgent != agentcore.ErrNoSuchSubAgent ||
		ErrTranscriptCursorExpired != agentcore.ErrTranscriptCursorExpired ||
		ErrTranscriptTooLarge != agentcore.ErrTranscriptTooLarge {
		t.Fatal("agenthost transcript sentinels are not agentcore same-value aliases")
	}
}

func TestSubAgentTranscriptHostNilAndClosed(t *testing.T) {
	h := &agentHost{}
	if _, err := h.SubAgentTranscript(context.Background(), "s", "id", agentcore.SubAgentTranscriptQuery{}); !errors.Is(err, ErrNoSuchSubAgent) {
		t.Fatalf("nil jobs error = %v, want ErrNoSuchSubAgent", err)
	}
	h.closing = true
	if _, err := h.SubAgentTranscript(context.Background(), "s", "id", agentcore.SubAgentTranscriptQuery{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("closing host error = %v, want ErrClosed", err)
	}
}

func TestSubAgentTranscriptHostConcurrentQueries(t *testing.T) {
	h, id := startTranscriptHost(t)
	const (
		workers = 12
		rounds  = 12
	)
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := 0; round < rounds; round++ {
				snap, err := h.SubAgentTranscript(context.Background(), "old-session", id,
					agentcore.SubAgentTranscriptQuery{})
				if err != nil {
					errs <- err
					return
				}
				if snap.ID != id || snap.Blocks == nil {
					errs <- errors.New("concurrent transcript returned an invalid snapshot")
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent query: %v", err)
	}
}
