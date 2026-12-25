// This file tests the read-loop arrival hook (ConnConfig.OnInboundArrival): the
// callback that lets a layer which must order concurrent handlers see each
// request the moment the read loop accepts it, before the handler goroutine
// starts (spec-acp-osc §3.5 step 2, §8.1).
package jsonrpc

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

// TestConnArrivalHookSeesEveryRequestInOrder pins the contract: the hook runs
// once per dispatched request, on the read loop, with the same sequence number
// the handler is handed, in the order the peer sent them, and strictly before
// the handler starts.
func TestConnArrivalHookSeesEveryRequestInOrder(t *testing.T) {
	var mu sync.Mutex
	var arrivals []uint64
	var arrivalMethods []string
	handlerSawArrival := make(chan bool, 3)

	_, p := newConnPeer(t, ConnConfig{
		OnInboundArrival: func(method string, _ json.RawMessage, seq uint64) {
			mu.Lock()
			arrivals = append(arrivals, seq)
			arrivalMethods = append(arrivalMethods, method)
			mu.Unlock()
		},
		Handler: func(_ context.Context, req InboundRequest) (any, error) {
			// The arrival must already be recorded when the handler runs.
			mu.Lock()
			seen := false
			for _, s := range arrivals {
				if s == req.Seq {
					seen = true
					break
				}
			}
			mu.Unlock()
			handlerSawArrival <- seen
			return map[string]any{"seq": req.Seq}, nil
		},
	})

	p.send(`{"jsonrpc":"2.0","id":1,"method":"first"}`)
	p.next()
	p.send(`{"jsonrpc":"2.0","id":2,"method":"second"}`)
	p.next()
	p.send(`{"jsonrpc":"2.0","id":3,"method":"third"}`)
	p.next()

	for i := 0; i < 3; i++ {
		select {
		case seen := <-handlerSawArrival:
			if !seen {
				t.Errorf("handler %d started before its arrival was announced", i)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("handler %d never ran", i)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(arrivals) != 3 {
		t.Fatalf("arrival hook calls = %d, want 3", len(arrivals))
	}
	if arrivals[0] >= arrivals[1] || arrivals[1] >= arrivals[2] {
		t.Errorf("arrival seqs = %v, want strictly increasing", arrivals)
	}
	for i, want := range []string{"first", "second", "third"} {
		if arrivalMethods[i] != want {
			t.Errorf("arrival %d method = %q, want %q", i, arrivalMethods[i], want)
		}
	}
}

// TestConnArrivalHookIgnoresNotificationsAndResponses pins that the hook is a
// request hook only: a notification (no id) and a response are not requests and
// must not be announced.
func TestConnArrivalHookIgnoresNotificationsAndResponses(t *testing.T) {
	var mu sync.Mutex
	var arrivals []string
	notes := make(chan string, 4)
	resp := make(chan *Response, 1)

	_, p := newConnPeer(t, ConnConfig{
		OnInboundArrival: func(method string, _ json.RawMessage, _ uint64) {
			mu.Lock()
			arrivals = append(arrivals, method)
			mu.Unlock()
		},
		OnNotification: func(method string, _ json.RawMessage) { notes <- method },
		Handler: func(_ context.Context, req InboundRequest) (any, error) {
			return map[string]any{"ok": true}, nil
		},
	})

	// A notification, then a response to nothing the conn is waiting for, then a
	// real request.
	p.send(`{"jsonrpc":"2.0","method":"note"}`)
	select {
	case m := <-notes:
		if m != "note" {
			t.Fatalf("notification = %q", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("notification was never delivered")
	}
	p.send(`{"jsonrpc":"2.0","id":99,"result":{"stray":true}}`)
	p.send(`{"jsonrpc":"2.0","id":1,"method":"real"}`)
	if msg := p.next(); msg["id"] != float64(1) {
		t.Fatalf("real request response = %v", msg)
	}
	_ = resp

	mu.Lock()
	defer mu.Unlock()
	if len(arrivals) != 1 || arrivals[0] != "real" {
		t.Fatalf("arrival hook calls = %v, want only the request %q", arrivals, "real")
	}
}

// TestConnArrivalHookNotCalledForRefusedDuplicateID pins that a request the
// read loop refuses before dispatch (a duplicate in-flight id) is not announced:
// an arrival nobody will ever handle would leave an ordering layer waiting.
func TestConnArrivalHookNotCalledForRefusedDuplicateID(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	var mu sync.Mutex
	var arrivals int

	_, p := newConnPeer(t, ConnConfig{
		OnInboundArrival: func(string, json.RawMessage, uint64) {
			mu.Lock()
			arrivals++
			mu.Unlock()
		},
		Handler: func(_ context.Context, _ InboundRequest) (any, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return map[string]any{}, nil
		},
	})

	p.send(`{"jsonrpc":"2.0","id":7,"method":"slow"}`)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("the first request never reached its handler")
	}
	// Same id while it is still in flight: refused by the transport (-32600).
	p.send(`{"jsonrpc":"2.0","id":7,"method":"dup"}`)
	msg := p.next()
	errObj, ok := msg["error"].(map[string]any)
	if !ok || errObj["code"] != float64(-32600) {
		t.Fatalf("duplicate-id response = %v, want -32600", msg)
	}
	close(release)
	p.next() // the first request's answer

	mu.Lock()
	defer mu.Unlock()
	if arrivals != 1 {
		t.Errorf("arrival hook calls = %d, want 1 (the refused duplicate must not be announced)", arrivals)
	}
}

// TestConnArrivalHookPanicIsIsolated pins that a panicking observer cannot take
// the read loop down: the request is still handled and answered.
func TestConnArrivalHookPanicIsIsolated(t *testing.T) {
	_, p := newConnPeer(t, ConnConfig{
		OnInboundArrival: func(string, json.RawMessage, uint64) { panic("observer blew up") },
		Handler: func(_ context.Context, req InboundRequest) (any, error) {
			return map[string]any{"method": req.Method}, nil
		},
	})

	p.send(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	msg := p.next()
	if msg["id"] != float64(1) || msg["result"] == nil {
		t.Fatalf("response after a panicking observer = %v, want a normal result", msg)
	}
	p.send(`{"jsonrpc":"2.0","id":2,"method":"again"}`)
	if msg := p.next(); msg["id"] != float64(2) {
		t.Fatalf("the read loop stopped after the observer panicked: %v", msg)
	}
}

// TestConnArrivalHookCanBeReplaced pins SetArrivalHandler: the handler installed
// after NewConn is the one that observes arrivals.
func TestConnArrivalHookCanBeReplaced(t *testing.T) {
	c, p := newConnPeer(t, ConnConfig{
		Handler: func(_ context.Context, _ InboundRequest) (any, error) { return map[string]any{}, nil },
	})
	var mu sync.Mutex
	var seen []string
	c.SetArrivalHandler(func(method string, _ json.RawMessage, _ uint64) {
		mu.Lock()
		seen = append(seen, method)
		mu.Unlock()
	})
	p.send(`{"jsonrpc":"2.0","id":1,"method":"after"}`)
	p.next()
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0] != "after" {
		t.Fatalf("arrival handler calls = %v, want [after]", seen)
	}
}
