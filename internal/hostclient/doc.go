// Package hostclient is the client side of the v2 host protocol: connect to a
// running `pigo serve`, complete the hello handshake and drive sessions over
// the local socket (spec-host-standard-interface §7.1).
//
// It is deliberately thin: production imports are the standard library plus
// internal/hostapi and internal/hostpath. A UI links this package and gets
// framing, request correlation, reverse-request dispatch, the event pipeline
// and the typed method wrappers; it never imports internal/hostserver or
// internal/agenthost, so a UI binary does not link the run assembly (providers,
// tools, MCP, memory). guard_test.go pins that dependency surface (§3.5).
//
// Threading model (mirrors the server, §5.1):
//
//   - One goroutine reads the socket and classifies every inbound JSON-RPC
//     message: a response completes the waiter for its id, a server-initiated
//     request (id "srv-…") runs its registered handler on its own goroutine, and
//     an `event` notification enters the bounded local event pipeline.
//   - Writes are serialized by one mutex, one JSON message per line.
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
// The HTTP transport (POST /v2/rpc + SSE) lands in P6 behind the same API.
package hostclient
