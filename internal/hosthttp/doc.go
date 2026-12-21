// Package hosthttp is the HTTP + SSE transport and security layer of the v2 host
// protocol (spec-host-standard-interface §5.2, §5.4, §8 P6b).
//
// It is a thin transport on purpose. Everything that knows about sessions,
// leases, subscriptions, events, tickets and reverse requests lives in
// internal/hostmanager; this package only
//
//   - binds the loopback (or explicitly allowed, TLS-protected) listener and
//     resolves the owner and observer tokens (§5.2, §5.4),
//   - authenticates every request against those tokens in constant time and
//     derives the hostmanager.Principal of the request (never from client
//     input),
//   - serves the five endpoints of the binding: POST /v2/rpc (single request,
//     request batch or pure reverse-request response), GET /v2/events (SSE),
//     GET /v2/host, GET /v2/schema and the unauthenticated GET /healthz,
//   - enforces the browser security rules (Host matching against the bound
//     listener, Origin same-origin / allowlist, no CORS by default), the body
//     and Content-Type limits and the per-principal rate and concurrency limits,
//   - drains the manager's Subscriptions over SSE: stream.ready, per-frame write
//     deadlines, : ping keep-alives, Last-Event-ID resumes, new-connection
//     takeover, the slow-consumer overflow close, the ticket-only fail-closed
//     answer to reverse requests and the sliding lease renewal only after a
//     write actually succeeded,
//   - maps the manager's sentinels onto the frozen HTTP status codes of §4.5
//     and §5.2 (401/403/404/405/413/415/429/503; JSON-RPC application errors are
//     HTTP 200 + error object, a pure reverse-request response is always 204),
//   - coordinates shutdown with the manager: the listener stops accepting as
//     soon as host.shutdown starts, active streams drain the server.shutdown and
//     session.closed frames the manager publishes, and the HTTP server is then
//     shut down with a bounded grace.
//
// The dependency rule is one-way: hosthttp imports hostmanager, hostapi,
// hostpath and diag, never the agent runtime or a client package. Token values
// are never logged, never echoed in an error, a response body or a header, and
// never kept in Server once their SHA-256 digest is computed.
package hosthttp
