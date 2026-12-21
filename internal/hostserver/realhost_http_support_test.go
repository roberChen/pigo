// This file is the HTTP half of the live-host test harness (§9.4): the
// counterpart of the socket helpers in realhost_support_test.go for a host
// started with --http. Every helper is transport chrome only — it opens the
// client, mints the session and drains the SSE subscription — so the tests
// built on it drive the very same hostmanager + hostserver + hostconvert code
// on both wires and can compare the two streams event by event.
//
// What differs between the transports is whitelisted by §9.4 and is the only
// thing the tests never compare: the lease lifetime (connection vs sliding
// TTL), the event channel (connection vs SSE subscription), the absolute
// seq/epoch values and the ticket/first-open window. Nothing about the
// business payload — events, snapshot, history, error codes, persisted
// transcript — is normalised away.
package hostserver

import (
	"context"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostclient"
)

// connectHTTP opens an HTTP-transport connection to the fixture host: the base
// URL comes from the state file's http block and the bearer token from the
// owner token file the host generated. The fixture must have been started with
// HTTPAddr (see startRealHostServer's mutate argument).
func (h *realHost) connectHTTP(label string) *hostclient.Client {
	h.t.Helper()
	c, err := hostclient.Connect(hostclient.Options{
		Transport:   hostclient.TransportHTTP,
		Dir:         h.dir,
		TokenFile:   h.srv.OwnerTokenPath(),
		Client:      label,
		CallTimeout: 15 * time.Second,
	})
	if err != nil {
		h.t.Fatalf("connect %s over HTTP: %v", label, err)
	}
	h.t.Cleanup(func() { _ = c.Close() })
	return c
}

// connectHTTPWithEvents opens an HTTP connection whose sequenced events are
// appended to the returned log. HTTP only delivers events once a subscription
// is open (SSE), so the caller opens the subscription from the
// session.create/session.resume answer before expecting anything in the log.
func (h *realHost) connectHTTPWithEvents(label string) (*hostclient.Client, *wireLog) {
	h.t.Helper()
	c := h.connectHTTP(label)
	log := newWireLog()
	c.OnEvent(log.add)
	return c, log
}

// createSessionHTTP creates a session over HTTP in the fixture's cwd and
// returns both ids the answer carries: the session id and the subscription id
// the caller opens the SSE stream with. A session.create over HTTP always
// subscribes (the host default), so a missing subscription id is a contract
// failure, not a variation.
func (h *realHost) createSessionHTTP(t *testing.T, c *hostclient.Client, opts hostclient.CreateOptions) (sessionID, subID string) {
	t.Helper()
	if opts.Cwd == "" {
		opts.Cwd = h.cwd
	}
	created, err := c.CreateSession(context.Background(), opts)
	if err != nil {
		t.Fatalf("session.create over HTTP: %v", err)
	}
	if created.Session.ID == "" {
		t.Fatalf("session.create over HTTP returned no session id: %+v", created)
	}
	if created.SubscriptionID == "" {
		t.Fatalf("session.create over HTTP returned no subscription id: %+v", created)
	}
	return created.Session.ID, created.SubscriptionID
}

// openSubscription opens the SSE stream of one subscription and closes it when
// the test ends. The host buffers the subscription from session.create, so
// events emitted before this call are replayed rather than lost; opening it
// before the first prompt still keeps the test deterministic.
func (h *realHost) openSubscription(t *testing.T, c *hostclient.Client, sessionID, subID string) *hostclient.Subscription {
	t.Helper()
	sub, err := c.Subscribe(context.Background(), hostclient.SubscribeOptions{
		SubscriptionID: subID,
		SessionID:      sessionID,
	})
	if err != nil {
		t.Fatalf("subscribe over HTTP: %v", err)
	}
	t.Cleanup(func() { _ = sub.Close() })
	return sub
}
