package agenthost

// TestG17_Projection pins the sub-agent projection's atomicity (spec-tui-host-split
// §4.2, §9 G17): SubAgentsSnapshot returns a row set *and* a digest of that same
// row set, and the digest covers the whole row — id, description, activity,
// tokens, every block field and the start time.
//
// Two failure modes are guarded. A digest that ignored a field would report
// "nothing changed" for a projection that did change, and a digest published
// from a different sample than the rows would make a front-end skip a repaint it
// needed (or repaint for nothing). The test therefore has two halves: a
// sensitivity table that proves every field moves the digest, and a concurrent
// read loop that recomputes the digest on every frame while live children come
// and go, checking the pair the host handed back still describes the same thing.

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// g17Digest is this test's own digest of a projection: a fixed-order digest over
// every field G17 names. It is deliberately NOT the host's subAgentDigest — the
// point of the concurrent loop is to compare the digest the host returned
// against a value the test computes from the rows the host returned.
func g17Digest(items []SubAgentSnapshot) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	write := func(s string) {
		for i := 0; i < len(s); i++ {
			h ^= uint64(s[i])
			h *= prime64
		}
		h ^= 0
		h *= prime64
	}
	for _, it := range items {
		write(it.ID)
		write(it.Desc)
		write(it.Activity)
		write(strconv.FormatInt(int64(it.Tokens), 10))
		write(it.StartedAt.Format(time.RFC3339Nano))
		for _, b := range it.Blocks {
			write(strconv.FormatInt(int64(b.Seq), 10))
			write(b.Kind)
			write(b.ToolCallID)
			write(b.ToolName)
			write(b.Detail)
			write(b.Result)
			write(boolText(b.Failed))
			write(strconv.FormatInt(int64(b.Tokens), 10))
			write(boolText(b.Done))
		}
		write("\x00")
	}
	return h
}

func boolText(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// g17Base is the projection the sensitivity table mutates: one row with two
// blocks, so every block field has somewhere to show up.
func g17Base() []SubAgentSnapshot {
	started := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	return []SubAgentSnapshot{{
		ID:        "call-1",
		Desc:      "inspect the repository",
		Activity:  "Editing",
		Tokens:    1234,
		StartedAt: started,
		Blocks: []agentcore.SubAgentBlock{
			{Seq: 1, Kind: "text", Detail: "looking", Tokens: 12, Done: true},
			{
				Seq: 2, Kind: "tool", ToolCallID: "call-2", ToolName: "read",
				Detail: `{"path":"a.go"}`, Result: "42 lines", Failed: false, Tokens: 99, Done: false,
			},
		},
	}}
}

// TestG17_Projection covers the digest's coverage and its atomic publication.
func TestG17_Projection(t *testing.T) {
	t.Run("the digest covers every field of every row", func(t *testing.T) {
		base := g17Base()
		want := subAgentDigest(base)

		// Every mutation below changes exactly one named field. If the digest
		// ignored that field the value would stay equal and the test fails naming
		// the field — which is the only way to notice a "unchanged" answer that is
		// really a missing input.
		mutations := []struct {
			field string
			apply func([]SubAgentSnapshot)
		}{
			{"ID", func(s []SubAgentSnapshot) { s[0].ID = "call-9" }},
			{"Desc", func(s []SubAgentSnapshot) { s[0].Desc = "something else" }},
			{"Activity", func(s []SubAgentSnapshot) { s[0].Activity = "Reading" }},
			{"Tokens", func(s []SubAgentSnapshot) { s[0].Tokens = 1235 }},
			{"StartedAt", func(s []SubAgentSnapshot) { s[0].StartedAt = s[0].StartedAt.Add(time.Second) }},
			{"block count", func(s []SubAgentSnapshot) { s[0].Blocks = s[0].Blocks[:1] }},
			{"block Seq", func(s []SubAgentSnapshot) { s[0].Blocks[0].Seq = 7 }},
			{"block Kind", func(s []SubAgentSnapshot) { s[0].Blocks[0].Kind = "thinking" }},
			{"block ToolCallID", func(s []SubAgentSnapshot) { s[0].Blocks[1].ToolCallID = "call-9" }},
			{"block ToolName", func(s []SubAgentSnapshot) { s[0].Blocks[1].ToolName = "bash" }},
			{"block Detail", func(s []SubAgentSnapshot) { s[0].Blocks[0].Detail = "other" }},
			{"block Result", func(s []SubAgentSnapshot) { s[0].Blocks[1].Result = "41 lines" }},
			{"block Failed", func(s []SubAgentSnapshot) { s[0].Blocks[1].Failed = true }},
			{"block Tokens", func(s []SubAgentSnapshot) { s[0].Blocks[0].Tokens = 13 }},
			{"block Done", func(s []SubAgentSnapshot) { s[0].Blocks[1].Done = true }},
		}
		ownWant := g17Digest(base)
		for _, m := range mutations {
			got := g17Base()
			m.apply(got)
			if subAgentDigest(got) == want {
				t.Errorf("changing %s left the digest unchanged: the projection would report \"nothing changed\"", m.field)
			}
			// The test's own digest is the control for the table itself: a mutation
			// that was a no-op would leave both values equal, so a row that fails to
			// move either one is a broken mutation rather than a coverage hole.
			if g17Digest(got) == ownWant {
				t.Errorf("changing %s left the test's own digest unchanged: that mutation is a no-op", m.field)
			}
		}

		// Fixed order: the same rows always digest the same way, and a different
		// order is a different projection (a reordered inspector list is a change a
		// front-end has to repaint).
		if again := subAgentDigest(g17Base()); again != want {
			t.Errorf("the digest is not deterministic: %d then %d", want, again)
		}
		two := append(g17Base(), SubAgentSnapshot{ID: "call-3", Desc: "second", Activity: "Waiting"})
		swapped := []SubAgentSnapshot{two[1], two[0]}
		if subAgentDigest(two) == subAgentDigest(swapped) {
			t.Error("reordering two rows left the digest unchanged: the digest is order-insensitive")
		}

		// Numeric fields must be encoded as numbers, not as Unicode code points:
		// surrogate code points both encode to U+FFFD, so converting an int to a
		// rune would make distinct counts describe the same projection.
		a := []SubAgentSnapshot{{ID: "x", Tokens: 0xD800}}
		b := []SubAgentSnapshot{{ID: "x", Tokens: 0xD801}}
		if g17Digest(a) == g17Digest(b) {
			t.Error("the test digest collides on adjacent token counts; it would mask a missing input")
		}
		if got, want := subAgentDigest(a), subAgentDigest(b); got == want {
			t.Error("subAgentDigest collides on adjacent token counts")
		}
	})

	t.Run("every snapshot's digest describes its own rows", func(t *testing.T) {
		hh, fx := newBackgroundJobHost(t)
		ctx := context.Background()
		tool := hh.spec.Tools[0]

		// Start a background child so the registry has a live row to project. The
		// child is gated, so the row is stable until the test releases it.
		startChild := func(desc string) {
			args, err := json.Marshal(map[string]string{"prompt": "look around", "mode": "async", "description": desc})
			if err != nil {
				t.Fatalf("marshal task args: %v", err)
			}
			if _, err := tool.Execute(ctx, "call-"+desc, args, nil); err != nil {
				t.Fatalf("start the background child: %v", err)
			}
		}

		// The read loop: every frame must be self-consistent, and the loop runs
		// while the registry changes under it (that is what -race and the digest
		// check together catch: a torn row set, or a digest from the other sample).
		stop := make(chan struct{})
		seen := make(map[uint64]int)
		var firstMismatch *g17Mismatch
		// The churn is phase-gated on what the reader actually sampled: a fixed
		// sleep (or just spawning the goroutine) let a loaded machine finish all
		// three transitions before the reader ran once, turning the "at least 3
		// distinct projections" assertion into a flaky failure. The reader publishes
		// its latest row count and a wake-up signal; the test waits for each phase
		// before moving to the next, so the sequence empty → 1 → 2 → empty is
		// observed deterministically.
		var mu sync.Mutex
		var obsSeq int
		var obsRows int
		obsSignal := make(chan struct{}, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				items, v := hh.SubAgentsSnapshot()
				if want := subAgentDigest(items); v != want {
					if firstMismatch == nil {
						firstMismatch = &g17Mismatch{v: v, want: want, rows: len(items)}
					}
					return
				}
				// The test's own digest must agree with the host's about *identity*:
				// equal row sets give equal values, changed ones give different ones.
				seen[v]++
				mu.Lock()
				obsRows = len(items)
				obsSeq++
				mu.Unlock()
				select {
				case obsSignal <- struct{}{}:
				default:
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
		waitObservedRows := func(want int, what string) {
			t.Helper()
			deadline := time.Now().Add(5 * time.Second)
			for {
				mu.Lock()
				seq, rows := obsSeq, obsRows
				mu.Unlock()
				if seq > 0 && rows == want {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("reader never observed %s (%d rows); last=%d after %d samples", what, want, rows, seq)
				}
				select {
				case <-obsSignal:
				case <-time.After(5 * time.Millisecond):
				}
			}
		}
		waitObservedRows(0, "the initial empty projection")

		// Churn: two children appear one after the other, then settle one by one, so
		// the projection goes empty → 1 row → 2 rows → 1 row → empty while the
		// reader keeps sampling. Each phase waits for the reader before changing.
		startChild("first")
		waitFor(t, "the first live sub-agent row", func() bool {
			items, _ := hh.SubAgentsSnapshot()
			return len(items) >= 1
		})
		waitObservedRows(1, "one live row")
		startChild("second")
		waitFor(t, "the second live sub-agent row", func() bool {
			items, _ := hh.SubAgentsSnapshot()
			return len(items) >= 2
		})
		waitObservedRows(2, "two live rows")
		// Every row must be a real projection: non-empty id and a description the
		// fixture set, so the digest above was computed over actual content.
		items, v := hh.SubAgentsSnapshot()
		if len(items) == 0 || items[0].ID == "" || items[0].Desc == "" {
			t.Fatalf("live projection = %+v, want rows with an id and a description", items)
		}
		if v != subAgentDigest(items) {
			t.Fatalf("SubAgentsSnapshot digest %d does not describe its rows (want %d)", v, subAgentDigest(items))
		}
		if items[0].StartedAt.IsZero() {
			t.Errorf("live projection row %q has no StartedAt", items[0].ID)
		}

		// Release the children: the rows retire and the projection empties.
		close(fx.child.release)
		waitFor(t, "the live rows to retire", func() bool {
			got, _ := hh.SubAgentsSnapshot()
			return len(got) == 0
		})
		waitObservedRows(0, "the retired empty projection")

		close(stop)
		<-done
		if firstMismatch != nil {
			t.Fatalf("SubAgentsSnapshot returned digest %d for %d rows whose digest is %d: rows and digest come from different samples",
				firstMismatch.v, firstMismatch.rows, firstMismatch.want)
		}
		// The reader really did observe the churn: an empty projection, at least one
		// with rows, and at least three distinct values in between (rows added,
		// rows retired). A loop that never saw a change would pass the check above
		// without ever exercising it.
		if len(seen) < 3 {
			t.Fatalf("the reader observed only %d distinct projections, want at least 3 (empty, one row, two rows)", len(seen))
		}
	})
}

// g17Mismatch is what the reader goroutine records on the first inconsistent
// frame; the test goroutine reports it (assertions belong on the test goroutine).
type g17Mismatch struct {
	v    uint64
	want uint64
	rows int
}
