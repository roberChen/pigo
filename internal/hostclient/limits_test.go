// This file tests the client's agreement with what hello advertises
// (spec-host-standard-interface §4.2, §4.6, §5.1, §7.1): an oversized request is
// refused locally against hello.limits.maxFrameBytes instead of being written
// and getting the connection closed, and a batch response never confuses the
// reader.
package hostclient

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// helloWithLimits answers the handshake with custom limits.
func helloWithLimits(limits hostapi.Limits) func(c *scriptedConn, f frame) {
	return func(c *scriptedConn, f frame) {
		c.respond(f, hostapi.WireHelloResult{
			Version:      hostapi.Version,
			MinVersion:   hostapi.MinVersion,
			PID:          4242,
			Build:        "scripted",
			StartedAt:    time.Unix(1700000000, 0).UTC(),
			LeaseID:      "l-1",
			LeaseTTLMs:   limits.LeaseTTLMs,
			Capabilities: hostapi.FixedCapabilities,
			Limits:       limits,
			Transport:    "socket",
		})
	}
}

// TestOversizedRequestFailsLocallyAndConnectionStaysUsable pins §4.2/§5.1: a
// frame larger than the host's advertised maxFrameBytes is never written (the
// host would answer ERR_PAYLOAD_TOO_LARGE and close the connection for lost
// framing); the call fails locally with an actionable error wrapping
// hostapi.ErrPayloadTooLarge and the connection stays usable.
func TestOversizedRequestFailsLocallyAndConnectionStaysUsable(t *testing.T) {
	h, dir := newScriptedHost(t)
	limits := hostapi.DefaultLimits()
	limits.MaxFrameBytes = 1024
	h.onHello(helloWithLimits(limits))
	h.on("test.small", func(c *scriptedConn, f frame) {
		c.respond(f, map[string]string{"ok": "yes"})
	})
	c := connectScripted(t, dir)

	big := strings.Repeat("x", 4096)
	if _, err := c.SubmitPrompt(context.Background(), "s1", big); err == nil {
		t.Fatal("an oversized session.prompt was accepted")
	} else {
		if !errors.Is(err, hostapi.ErrPayloadTooLarge) {
			t.Fatalf("error = %v, want it to wrap hostapi.ErrPayloadTooLarge", err)
		}
		if !strings.Contains(err.Error(), "1024") {
			t.Fatalf("error %q does not mention the host's limit", err)
		}
	}
	// Nothing was written for the refused prompt.
	for _, m := range h.methodsSeen() {
		if m == hostapi.MethodSessionPrompt {
			t.Fatalf("the oversized prompt still reached the host: %v", h.methodsSeen())
		}
	}
	// The connection is unaffected: a small request still round-trips.
	var out map[string]string
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.CallInto(ctx, "test.small", nil, &out); err != nil {
		t.Fatalf("test.small after the refused frame: %v", err)
	}
	if out["ok"] != "yes" {
		t.Fatalf("test.small result = %v", out)
	}
}
