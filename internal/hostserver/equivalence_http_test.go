// This file extends the §9.4 cross-transport equivalence contract
// (equivalence_test.go) to the third path the spec names: the same Script
// driven through hostmanager + HTTP JSON-RPC + SSE. TestWireStreamMatchesDirectHostStream
// compares the in-process agenthost against the socket; this file compares
// both of them against the HTTP path as well.
//
// The comparison is the same one, line for line: event types and order
// (normalised for run/tool-call/queue ids), text.delta concatenation (the
// deltas are compared individually, so a merged frame fails), thinking.delta,
// tool start/end, done errors/warnings, telemetry counts — and the model
// request bodies all three paths sent.
//
// Whitelisted differences (§9.4) — deliberately NOT compared:
//   - lease lifetime (socket connection vs HTTP sliding TTL) and the event
//     channel (connection vs SSE subscription);
//   - the absolute seq and epoch values (assigned by the hub per subscription);
//   - the `transport` field and the ticket/first-open window (subTtlMs);
//   - per-session subscription ids — socket has no SSE subscription to open.
//
// Nothing about the business payload (events, deltas, tool results, done
// errors, model requests) is normalised away.
package hostserver

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
)

// TestHTTPWireStreamMatchesDirectAndSocketStreams is §9.4 for the HTTP path:
// a real agenthost driven through the manager + hostserver + SSE subscription
// emits the same sequenced event stream, and sends the model the same
// requests, as (a) the same agenthost driven in-process and (b) the same
// agenthost driven over the socket.
func TestHTTPWireStreamMatchesDirectAndSocketStreams(t *testing.T) {
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "hello.txt"), []byte("line one\nline two\n"), 0o644); err != nil {
		t.Fatalf("write fixture file: %v", err)
	}

	directLLM := newScriptedLLM(t, realLoopModel)
	equivalenceScript(directLLM)
	directEvents, directBodies := runDirectPath(t, directLLM, cwd)

	socketLLM := newScriptedLLM(t, realLoopModel)
	equivalenceScript(socketLLM)
	socketEvents, socketBodies, socketSessionID := runSocketPath(t, socketLLM, cwd)

	httpLLM := newScriptedLLM(t, realLoopModel)
	equivalenceScript(httpLLM)
	httpEvents, httpBodies, httpSessionID := runHTTPPath(t, httpLLM, cwd)

	// Both wire paths produce a real sequenced stream: seq starts at 1, is
	// dense, and every event carries the session id and epoch the hub assigned.
	requireDenseSequencedStream(t, "socket", socketEvents, socketSessionID)
	requireDenseSequencedStream(t, "http", httpEvents, httpSessionID)

	// All three runs must have produced the shape this test is about, or an
	// accidental all-empty stream would compare equal.
	requireEventMix(t, "direct", directEvents)
	requireEventMix(t, "socket", socketEvents)
	requireEventMix(t, "http", httpEvents)

	directCanon := normalizeStream(directEvents)
	socketCanon := normalizeStream(socketEvents)
	httpCanon := normalizeStream(httpEvents)

	if !reflect.DeepEqual(directCanon, socketCanon) {
		t.Fatalf("socket stream differs from the direct host stream\n--- direct ---\n%s\n--- socket ---\n%s",
			strings.Join(directCanon, "\n"), strings.Join(socketCanon, "\n"))
	}
	if !reflect.DeepEqual(directCanon, httpCanon) {
		t.Fatalf("HTTP stream differs from the direct host stream\n--- direct ---\n%s\n--- http ---\n%s",
			strings.Join(directCanon, "\n"), strings.Join(httpCanon, "\n"))
	}
	if !reflect.DeepEqual(socketCanon, httpCanon) {
		t.Fatalf("HTTP stream differs from the socket stream\n--- socket ---\n%s\n--- http ---\n%s",
			strings.Join(socketCanon, "\n"), strings.Join(httpCanon, "\n"))
	}

	// What reached the model is part of the contract: the same messages, the
	// same tools and the same system prompt. The session id is the one thing
	// that legitimately differs (the manager allocates it); it is replaced.
	directReqs := canonicalBodies(directBodies, "equiv-direct-session")
	socketReqs := canonicalBodies(socketBodies, socketSessionID)
	httpReqs := canonicalBodies(httpBodies, httpSessionID)
	if !reflect.DeepEqual(directReqs, socketReqs) {
		t.Fatalf("the model saw different requests on the direct and socket paths (%d direct, %d socket)\n--- direct ---\n%s\n--- socket ---\n%s",
			len(directReqs), len(socketReqs),
			strings.Join(directReqs, "\n"), strings.Join(socketReqs, "\n"))
	}
	if !reflect.DeepEqual(directReqs, httpReqs) {
		t.Fatalf("the model saw different requests on the direct and HTTP paths (%d direct, %d HTTP)\n--- direct ---\n%s\n--- HTTP ---\n%s",
			len(directReqs), len(httpReqs),
			strings.Join(directReqs, "\n"), strings.Join(httpReqs, "\n"))
	}
}

// requireDenseSequencedStream asserts the stream is a real sequenced stream:
// seq starts at 1, is dense, and every event carries the session id and epoch
// the hub assigned. Control notifications are not sequenced and never reach
// this list (they go to OnControl, not OnEvent).
func requireDenseSequencedStream(t *testing.T, name string, events []hostapi.WireEvent, sessionID string) {
	t.Helper()
	var wantSeq uint64 = 1
	for _, ev := range events {
		if ev.Seq != wantSeq {
			t.Fatalf("%s event %s has seq %d, want %d (seqs: %v)", name, ev.Type, ev.Seq, wantSeq, eventTypes(events))
		}
		wantSeq++
		if ev.IsControl() {
			t.Fatalf("%s event %s has no seq; sequenced events must be numbered", name, ev.Type)
		}
		if ev.SessionID != sessionID {
			t.Fatalf("%s event %s carries sessionId %q, want %q", name, ev.Type, ev.SessionID, sessionID)
		}
		if ev.Epoch == "" {
			t.Fatalf("%s event %s carries no epoch", name, ev.Type)
		}
	}
}

// runHTTPPath drives the same two turns over HTTP JSON-RPC + SSE as a
// hostclient: the session is created over HTTP, its SSE subscription is opened
// before the first prompt, and the events arrive on the client's normal event
// pipeline with the hub's seq/epoch.
func runHTTPPath(t *testing.T, llm *scriptedLLM, cwd string) ([]hostapi.WireEvent, []string, string) {
	t.Helper()
	host := startRealHostServer(t, llm, &equivSocketFactory{baseURL: llm.baseURL()}, cwd, func(c *Config) {
		c.HTTPAddr = "127.0.0.1:0"
	})
	c, log := host.connectHTTPWithEvents("equivalence-http")
	sessionID, subID := host.createSessionHTTP(t, c, hostclient.CreateOptions{Cwd: cwd})
	host.openSubscription(t, c, sessionID, subID)
	ctx := context.Background()

	if res, err := c.SubmitPrompt(ctx, sessionID, eqPrompt1); err != nil {
		t.Fatalf("session.prompt 1 over HTTP: %v", err)
	} else if res.State != hostapi.SubmitStateStarted {
		t.Fatalf("session.prompt 1 over HTTP state = %q, want started", res.State)
	}
	log.waitFor(t, "first run done over HTTP", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 1
	})

	if res, err := c.SubmitPrompt(ctx, sessionID, eqPrompt2); err != nil {
		t.Fatalf("session.prompt 2 over HTTP: %v", err)
	} else if res.State != hostapi.SubmitStateStarted {
		t.Fatalf("session.prompt 2 over HTTP state = %q, want started", res.State)
	}
	events := log.waitFor(t, "second run done over HTTP", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 2
	})
	return trimThroughDone(events, 2), llm.requestBodies(), sessionID
}
