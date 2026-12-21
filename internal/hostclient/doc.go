// Package hostclient is the client side of the v2 host protocol: connect to a
// running `pigo serve`, complete the hello handshake and drive sessions over
// either transport — the local socket (the default) or HTTP + SSE
// (spec-host-standard-interface §5.2, §7.1).
//
// It is deliberately thin: production imports are the standard library plus
// internal/hostapi and internal/hostpath. A UI links this package and gets
// framing, request correlation, reverse-request dispatch, the event pipeline
// and the typed method wrappers; it never imports internal/hostserver or
// internal/agenthost, so a UI binary does not link the run assembly (providers,
// tools, MCP, memory). guard_test.go pins that dependency surface (§3.5).
//
// Threading model (mirrors the server, §5.1, §5.2):
//
//   - Socket: one goroutine reads the socket and classifies every inbound
//     JSON-RPC message: a response completes the waiter for its id, a
//     server-initiated request (id "srv-…") runs its registered handler on its
//     own goroutine, and an `event` notification enters the bounded local event
//     pipeline. Writes are serialized by one mutex, one JSON message per line.
//   - HTTP: every request is one POST /v2/rpc with `Authorization: Bearer` and
//     `X-Pigo-Lease`, answered on its own goroutine so a caller's deadline never
//     cancels host work. Events arrive on GET /v2/events (SSE) per subscription
//     (Subscribe): sequenced events carry `id: <epoch>:<seq>` and reach OnEvent,
//     control notifications reach OnControl, reverse requests are answered with a
//     standalone response POST (204). A background renewer sends hello before
//     the advertised lease TTL expires; a dropped stream reconnects with
//     Last-Event-ID inside the reconnect grace. Both transports feed the same
//     pipeline, so callbacks see the same shapes.
//   - Events are delivered to callbacks by one dispatcher goroutine, so a
//     callback may call back into the client (answering a prompt, cancelling a
//     turn) without deadlocking the reader.
//   - Reverse-request handlers run off the reader, so a slow permission prompt
//     never stalls responses or events.
//
// Two event channels, never mixed (§4.4): sequenced events (epoch + seq) reach
// OnEvent/OnSessionEvent; unsequenced control notifications (state.changed,
// resync.required, stream.ready, tool.view, tool.closed, server.shutdown) reach
// OnControl only. Control notifications never enter the ordered event stream.
package hostclient
