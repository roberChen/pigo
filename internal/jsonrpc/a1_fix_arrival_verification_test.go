package jsonrpc

// Independent post-fix verification for the read-loop arrival hook added for
// defect A1-TEST-D1 (spec-acp-osc §3.5 step 2): the hook must observe a later
// request while an earlier request's handler is still running (that is the whole
// point — the read loop is not blocked by a slow handler), it must carry the
// same sequence number the handler sees, and a request refused with -32600 must
// not consume or announce one.
//
// Written by the independent test agent after the implementation's fix (the
// implementation's own regressions live in conn_arrival_test.go).

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

// TestA1FixArrivalSeenWhileEarlierHandlerRuns pins the concurrency contract: the
// arrival of request 2 is observed before request 1's handler returns.
func TestA1FixArrivalSeenWhileEarlierHandlerRuns(t *testing.T) {
	var mu sync.Mutex
	arrivals := map[string]uint64{} // method -> seq
	announced := make(chan string, 4)
	release := make(chan struct{})
	handlerStarted := make(chan struct{}, 1)

	_, p := newConnPeer(t, ConnConfig{
		OnInboundArrival: func(method string, _ json.RawMessage, seq uint64) {
			mu.Lock()
			arrivals[method] = seq
			mu.Unlock()
			announced <- method
		},
		Handler: func(_ context.Context, req InboundRequest) (any, error) {
			switch req.Method {
			case "slow":
				handlerStarted <- struct{}{}
				<-release // hold the first handler open
			}
			return map[string]any{"method": req.Method}, nil
		},
	})

	p.send(`{"jsonrpc":"2.0","id":1,"method":"slow"}`)
	select {
	case <-handlerStarted:
	case <-time.After(5 * time.Second):
		t.Fatalf("the slow handler never started")
	}
	// The first handler is still running; the second request must still be read
	// and announced at once.
	p.send(`{"jsonrpc":"2.0","id":2,"method":"fast"}`)
	deadline := time.After(5 * time.Second)
	for {
		select {
		case m := <-announced:
			if m == "fast" {
				goto arrived
			}
		case <-deadline:
			t.Fatalf("the second request's arrival was not observed while the first handler was still running")
		}
	}
arrived:
	mu.Lock()
	slowSeq, fastSeq := arrivals["slow"], arrivals["fast"]
	mu.Unlock()
	if slowSeq == 0 || fastSeq == 0 {
		t.Fatalf("arrival seqs = slow %d fast %d, want both non-zero", slowSeq, fastSeq)
	}
	if fastSeq <= slowSeq {
		t.Errorf("arrival seqs = slow %d fast %d, want the later request to carry the larger seq", slowSeq, fastSeq)
	}

	close(release)
	first := p.next()
	second := p.next()
	got := map[float64]bool{}
	for _, m := range []map[string]any{first, second} {
		if m["result"] == nil {
			t.Fatalf("response = %v, want a result", m)
		}
		if id, ok := m["id"].(float64); ok {
			got[id] = true
		}
	}
	if !got[1] || !got[2] {
		t.Fatalf("responses = %v and %v, want both id 1 and id 2 answered", first, second)
	}
}

// TestA1FixArrivalSeqMatchesHandlerAndIgnoresRefusal pins that the seq the hook
// reports is the one the handler is handed, and that a request refused for a
// duplicate in-flight id neither announces an arrival nor perturbs the handler's
// seq.
func TestA1FixArrivalSeqMatchesHandlerAndIgnoresRefusal(t *testing.T) {
	var mu sync.Mutex
	hookSeqs := map[string][]uint64{}
	handlerSeqs := map[string][]uint64{}
	release := make(chan struct{})
	started := make(chan struct{}, 1)

	_, p := newConnPeer(t, ConnConfig{
		OnInboundArrival: func(method string, _ json.RawMessage, seq uint64) {
			mu.Lock()
			hookSeqs[method] = append(hookSeqs[method], seq)
			mu.Unlock()
		},
		Handler: func(_ context.Context, req InboundRequest) (any, error) {
			mu.Lock()
			handlerSeqs[req.Method] = append(handlerSeqs[req.Method], req.Seq)
			mu.Unlock()
			if req.Method == "hold" {
				started <- struct{}{}
				<-release
			}
			return map[string]any{}, nil
		},
	})

	p.send(`{"jsonrpc":"2.0","id":7,"method":"hold"}`)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatalf("the holding handler never started")
	}
	// Duplicate in-flight id: refused with -32600 and must not be announced.
	p.send(`{"jsonrpc":"2.0","id":7,"method":"dup"}`)
	refused := p.next()
	if errObj, ok := refused["error"].(map[string]any); !ok || errObj["code"] != float64(codeInvalidRequest) {
		t.Fatalf("duplicate in-flight id answered %v, want -32600", refused)
	}
	mu.Lock()
	if n := len(hookSeqs["dup"]); n != 0 {
		t.Errorf("the refused duplicate was announced %d time(s)", n)
	}
	mu.Unlock()

	// A fresh request after the refusal: its seq must match what the handler
	// sees and must be higher than the held one's.
	p.send(`{"jsonrpc":"2.0","id":8,"method":"after"}`)
	close(release)
	_ = p.next() // the held request's response

	deadline := time.After(5 * time.Second)
	for {
		mu.Lock()
		done := len(handlerSeqs["after"]) == 1 && len(hookSeqs["after"]) == 1
		mu.Unlock()
		if done {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("the request after the refusal was not both announced and handled")
		case <-time.After(time.Millisecond):
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if hookSeqs["after"][0] != handlerSeqs["after"][0] {
		t.Errorf("hook seq %d != handler seq %d for the same request", hookSeqs["after"][0], handlerSeqs["after"][0])
	}
	if len(hookSeqs["hold"]) != 1 || hookSeqs["hold"][0] != handlerSeqs["hold"][0] {
		t.Errorf("held request: hook %v handler %v, want one matching seq", hookSeqs["hold"], handlerSeqs["hold"])
	}
	if hookSeqs["after"][0] <= hookSeqs["hold"][0] {
		t.Errorf("seqs = hold %d after %d, want the later request larger", hookSeqs["hold"][0], hookSeqs["after"][0])
	}
}
