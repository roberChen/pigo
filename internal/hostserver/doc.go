// Package hostserver is the local (socket / named pipe) transport of the v2
// host protocol (spec-host-standard-interface §5.1, §8 P5).
//
// It is a thin layer on purpose. Everything that knows about sessions, leases,
// subscriptions, events and reverse requests lives in internal/hostmanager; this
// package only
//
//   - owns the host's on-disk footprint through internal/hostpath (socket,
//     token, state file, single-instance probe),
//   - speaks NDJSON over the endpoint: one JSON-RPC 2.0 message per line,
//   - authenticates the first hello against the bearer token and binds the
//     connection to one lease for its lifetime,
//   - runs every request on its own goroutine and writes every response,
//     notification and reverse request through one ordered writer goroutine, so
//     a blocked client can never stall the manager or another connection,
//   - drains the subscriptions a session.create / session.resume hands back,
//   - releases the lease on EOF without cancelling the running turn (§6.1).
//
// The dependency rule is one-way (§3.5): hostserver imports hostmanager, never
// the other way round, and never the agent runtime (agenthost, agentcore,
// providers, tools) that the manager's factory does. That is what keeps the
// transport testable without a provider.
package hostserver
