package mcp

// Tests for the context threading added for the ACP host factory
// (spec-acp-osc §4.1, R3-03): Connect checks ctx before each server and threads
// it into the transport setup, the initialize handshake and the capability
// listing, so a cancelled build stops dialing, closes whatever it opened and does
// not record the cancellation as a broken server.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

// ctxBlockingTransport is a transport whose chosen method blocks until the
// caller's context is done, then reports ctx.Err(). Everything else succeeds,
// so a test can hang exactly one step (the handshake or the capability listing).
type ctxBlockingTransport struct {
	name string
	// blockMethod is the method that never completes until ctx is done.
	blockMethod string
	// blockOnRequest, when true, blocks inside Call before answering that method so
	// the test observes the cancel mid-call. Unused when blockMethod is empty.
	mu     sync.Mutex
	closed bool
	calls  []string
}

func newCtxBlockingTransport(name, blockMethod string) *ctxBlockingTransport {
	return &ctxBlockingTransport{name: name, blockMethod: blockMethod}
}

func (t *ctxBlockingTransport) Call(ctx context.Context, method string, _ any) (json.RawMessage, error) {
	t.mu.Lock()
	t.calls = append(t.calls, method)
	block := method == t.blockMethod
	t.mu.Unlock()
	if block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	switch method {
	case "initialize":
		return json.RawMessage(`{"protocolVersion":"` + ProtocolVersion + `","serverInfo":{"name":"ctx-demo"},"capabilities":{"tools":{}}}`), nil
	case "tools/list":
		return json.RawMessage(`{"tools":[]}`), nil
	}
	return json.RawMessage(`{}`), nil
}

func (t *ctxBlockingTransport) Notify(string, any) error { return nil }

func (t *ctxBlockingTransport) Close() error {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	return nil
}

func (t *ctxBlockingTransport) isClosed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

func (t *ctxBlockingTransport) callCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.calls)
}

// installTransportFactory replaces the package transport factory for one test and
// returns the transports it handed out, keyed by server name, plus the contexts
// it saw.
func installTransportFactory(t *testing.T, make func(ctx context.Context, cfg ServerConfig) (Transport, error)) (*[]string, *[]context.Context) {
	t.Helper()
	original := transportFactory
	t.Cleanup(func() { transportFactory = original })
	var mu sync.Mutex
	var names []string
	var seenCtx []context.Context
	transportFactory = func(ctx context.Context, cfg ServerConfig, _ io.Writer) (Transport, error) {
		mu.Lock()
		names = append(names, cfg.Name)
		seenCtx = append(seenCtx, ctx)
		mu.Unlock()
		return make(ctx, cfg)
	}
	return &names, &seenCtx
}

// TestConnectCancelledContextDialsNothing pins the cheapest cancellation: with a
// context already cancelled nothing is built, dialed or registered, and no server
// is marked broken.
func TestConnectCancelledContextDialsNothing(t *testing.T) {
	names, _ := installTransportFactory(t, func(context.Context, ServerConfig) (Transport, error) {
		return newCtxBlockingTransport("unused", ""), nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m := Connect(ctx, []ServerConfig{{Name: "a", Command: "x"}, {Name: "b", Command: "y"}}, io.Discard)
	defer func() { _ = m.Close() }()

	if len(*names) != 0 {
		t.Fatalf("transports built = %v, want none for a cancelled context", *names)
	}
	if got := m.Servers(); len(got) != 0 {
		t.Fatalf("connected servers = %v, want none", got)
	}
	// Nothing was registered and nothing was marked broken: a cancelled build
	// touches no server at all.
	if sts := m.Statuses(); len(sts) != 0 {
		t.Fatalf("Statuses = %+v, want none (a cancelled build registers no server)", sts)
	}
}

// TestConnectStopsOnCancelledHandshake pins the per-server rule: the first
// server's handshake is cancelled mid-flight, its transport is closed, and the
// second server is never dialed.
func TestConnectStopsOnCancelledHandshake(t *testing.T) {
	first := newCtxBlockingTransport("a", "initialize")
	names, _ := installTransportFactory(t, func(_ context.Context, cfg ServerConfig) (Transport, error) {
		if cfg.Name == "a" {
			return first, nil
		}
		return newCtxBlockingTransport(cfg.Name, ""), nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	m := Connect(ctx, []ServerConfig{{Name: "a", Command: "x"}, {Name: "b", Command: "y"}}, io.Discard)
	defer func() { _ = m.Close() }()

	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("test setup: ctx.Err() = %v, want context.Canceled", ctx.Err())
	}
	if len(*names) != 1 || (*names)[0] != "a" {
		t.Fatalf("transports built = %v, want only the first server", *names)
	}
	if !first.isClosed() {
		t.Fatal("the cancelled server's transport was not closed")
	}
	if got := m.Servers(); len(got) != 0 {
		t.Fatalf("connected servers = %v, want none", got)
	}
	for _, st := range m.Statuses() {
		if st.Error != "" {
			t.Fatalf("server %q recorded error %q after a cancelled handshake, want none", st.Name, st.Error)
		}
	}
}

// TestConnectCancelledDuringToolListing pins the buildTools(ctx) half: the
// handshake succeeds, the capability listing is where the context expires, and
// the half-built client is closed instead of being registered.
func TestConnectCancelledDuringToolListing(t *testing.T) {
	first := newCtxBlockingTransport("a", "tools/list")
	names, _ := installTransportFactory(t, func(_ context.Context, cfg ServerConfig) (Transport, error) {
		if cfg.Name == "a" {
			return first, nil
		}
		return newCtxBlockingTransport(cfg.Name, ""), nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	m := Connect(ctx, []ServerConfig{{Name: "a", Command: "x"}, {Name: "b", Command: "y"}}, io.Discard)
	defer func() { _ = m.Close() }()

	if len(*names) != 1 {
		t.Fatalf("transports built = %v, want only the first server", *names)
	}
	if !first.isClosed() {
		t.Fatal("the client whose listing was cancelled was not closed")
	}
	if got := m.Servers(); len(got) != 0 {
		t.Fatalf("connected servers = %v, want none (the listing was cancelled)", got)
	}
	if got := first.callCount(); got == 0 {
		t.Fatal("the transport was never used")
	}
}

// TestConnectPassesItsContextToTheTransportFactory pins that the context is
// really handed down: the factory sees the caller's context, not
// context.Background().
func TestConnectPassesItsContextToTheTransportFactory(t *testing.T) {
	_, seen := installTransportFactory(t, func(_ context.Context, cfg ServerConfig) (Transport, error) {
		return newCtxBlockingTransport(cfg.Name, ""), nil
	})

	type ctxKey struct{}
	ctx := context.WithValue(context.Background(), ctxKey{}, "request-ctx")
	m := Connect(ctx, []ServerConfig{{Name: "a", Command: "x"}}, io.Discard)
	defer func() { _ = m.Close() }()

	if len(*seen) != 1 {
		t.Fatalf("factory calls = %d, want 1", len(*seen))
	}
	if got, _ := (*seen)[0].Value(ctxKey{}).(string); got != "request-ctx" {
		t.Fatalf("the transport factory's ctx value = %q, want the caller's %q", got, "request-ctx")
	}
}

// TestDefaultTransportHonoursCancelledContext pins the default transport: a
// cancelled context fails before spawning anything (the stdio path would launch
// a subprocess, the SSE path would wait on the network).
func TestDefaultTransportHonoursCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, cfg := range []ServerConfig{
		{Name: "stdio-demo", Command: "/bin/sh", Args: []string{"-c", "sleep 30"}},
		{Name: "sse-demo", URL: "http://127.0.0.1:1/sse", Transport: "sse"},
	} {
		tr, err := defaultTransport(ctx, cfg, io.Discard)
		if err == nil {
			_ = tr.Close()
			t.Fatalf("defaultTransport(%s) with a cancelled context succeeded, want an error", cfg.Name)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("defaultTransport(%s) error = %v, want context.Canceled", cfg.Name, err)
		}
	}
}

// TestEnableHonoursCancelledContext pins that the runtime switch path benefits
// from the same context threading: enabling a server with a cancelled context
// fails without dialing.
func TestEnableHonoursCancelledContext(t *testing.T) {
	names, _ := installTransportFactory(t, func(context.Context, ServerConfig) (Transport, error) {
		return newCtxBlockingTransport("unused", ""), nil
	})
	// Build a manager with the server disabled: no transport is built for it.
	m := Connect(context.Background(), []ServerConfig{{Name: "a", Command: "x", Disabled: true}}, io.Discard)
	defer func() { _ = m.Close() }()
	if len(*names) != 0 {
		t.Fatalf("a disabled server built a transport: %v", *names)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.Enable(ctx, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Enable(cancelled) = %v, want context.Canceled", err)
	}
	if len(*names) != 0 {
		t.Fatalf("Enable(cancelled) dialed the server: %v", *names)
	}
	if m.Active("a") {
		t.Fatal("Enable(cancelled) left the server active")
	}
}
