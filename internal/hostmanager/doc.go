// Package hostmanager is the host process's single business entry point for the
// v2 host protocol (spec-host-standard-interface §3.4, §8 P3).
//
// It owns everything a transport must not: the session registry, leases, the
// per-session event hub (session-level Seq, immutable replay ring, immutable
// Partial, history shadow and pinned history snapshots), subscriptions with
// their overflow rule, ownership and the deny-side-effects policy transitions,
// the cwd and invoke allowlists, the prompt/create idempotency tables, the
// reverse-request table that turns agenthost's permission/ask seams into
// permission.request/ask.request frames on the owner lease's control stream
// (§4.7), and the close and shutdown sequences.
//
// The transports (a local NDJSON socket, HTTP+SSE) call two rpc entry points:
// Hello to create or renew a lease, and Call (socket) or CallFor (HTTP, which
// resolves X-Pigo-Lease against the authenticated Bearer principal) for every
// other rpc method. They drain the Subscriptions the manager hands them; they
// never touch a session, a host or a snapshot directly. That is what keeps the
// same manager behind both transports and lets the contract tests run with no
// transport at all.
//
// The HTTP binding (§5.2) adds the pieces a streams transport needs: the SSE
// event tickets and their (lease, session, subscription, role) binding
// (host.issueEventTicket, ValidateEventTicket, AuthorizeStream, with the 401/403/
// 410 sentinels), the Lease helpers (TouchLease, LeaseIdentity), the effective
// HTTP metadata (SetHTTP, HostStatus, PrincipalCapabilities for GET /v2/host) and
// the Subscription stream APIs (AcquireStream/PeekStream/CommitStream, ResumeFrom,
// LastSeq, Opened) that make a failed write lossless, let a new connection take a
// subscription over and resume from Last-Event-ID inside the replay window.
//
// The package deliberately does not import hostserver, hosthttp or the TUI. Its
// production SpecFactory lives in prod_factory.go and reuses run.SetupEnvIn, the
// same assembly the CLI uses; the tests inject a scripted SpecFactory instead.
package hostmanager
