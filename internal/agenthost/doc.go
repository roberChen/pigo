// Package agenthost is the single-process host that sits between the agent loop
// and any front-end (spec-tui-host-split). It owns the session: which run or
// maintenance operation is in flight, the input queue and its gate, the
// configuration generation that applies to the next run, and the one event
// channel every front-end reads. Front-ends drive it through the Host interface
// (§4.3) and never reach into the runtime, the session store or the MCP manager
// themselves.
//
// The public surface is deliberately contract-shaped:
//
//   - Host (§4.3) — the command face: projections, execution, maintenance,
//     configuration, and the tool-interaction port.
//   - Event (§4.1) — the sealed event face. Twelve run-scoped frames, three
//     session-scoped frames carrying a monotonic revision, and the internal
//     ViewChanged frame that keeps history ordered with the public stream. A
//     front-end asserts on these directly instead of translating
//     agentcore.AgentEvent.
//   - Snapshot and the DTOs in snapshot.go (§6) — immutable value copies. The
//     host never hands a front-end a pointer into its own state.
//   - Prompter (§4.5) — the reverse request face, for the one case where the
//     host has to ask the operator something mid-run.
//   - Spec (§8) — the harness-side construction input, split out of the
//     front-end's own options.
//
// The ownership boundary is one-way: agentcore ← agenttool ← agenthost ←
// cli/tui. Nothing under internal/cli/tui, internal/cli/prompts or cmd may be
// imported here, and agenttool never imports this package.
package agenthost
