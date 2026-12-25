// Package acp implements a stdio server for the Agent Client Protocol (ACP), the
// protocol an editor or IDE uses to drive an agent as a subprocess.
//
// A pigo ACP session is one agenthost.Host: the session loop, the tool set, the
// permission gate, hooks, MCP servers, persistent memory, sub-agents and session
// persistence are all reused as they are — nothing about the harness is
// re-implemented here. The transport is ndjson over stdin/stdout, built on
// internal/jsonrpc (spec-acp-osc §2.1, §3.1); every ACP message is one line of
// JSON-RPC 2.0, and stdout carries nothing else.
//
// The files are split by responsibility:
//
//   - protocol.go — the ACP wire DTOs, method and error-code constants and the
//     capability structures. It is a pure contract: stdlib and this package's own
//     types only, never agenthost or agentcore, so the wire shape can be frozen by
//     a contract test (protocol_test.go) independently of the harness.
//   - server.go, session.go, translate.go, permission.go, elicitation.go, host.go
//     — the server (handshake, dispatch, concurrency), the per-session state
//     machine and prompt FIFO, the agentcore↔ACP translation, the Approver and
//     Prompter adapters, and the HostFactory contract.
//   - session_lifecycle.go — the session lifecycle methods (session/load,
//     session/resume, session/list, session/set_title, session/delete) and the
//     session/list cursor.
//   - replay.go — the session/load history replay: the translation of a
//     persisted conversation into the session/update stream a client replays
//     before it sees the load response (spec §3.7), and the active-session
//     replay protocol built on the emit gate (spec §4.2).
//   - mcpsnapshot.go — the canonical client MCP snapshot an active
//     session/load or session/resume compares its mcpServers against (§4.4).
//
// The protocol version is ACP v1. The DTOs are pinned to the schema at
// agentclientprotocol/agent-client-protocol commit
// e4c973c63b19c751af3160be7e8a48d62ea64cc5 (agent-client-protocol-schema 1.26.1);
// where pigo is deliberately a loose superset (a client may omit `args`, `env`,
// `headers` or `mcpServers` that the schema marks required) the contract test
// records it.
//
// Capabilities follow spec-acp-osc §3.2/D4: loadSession, promptCapabilities
// (image and embeddedContext, not audio), mcpCapabilities (http and sse) and
// sessionCapabilities (list, resume, close, delete, title).
// `sessionCapabilities.options` is deliberately NOT declared — pigo does not
// implement session/options and rejects the initial configOptions of session/new
// — so the field does not exist in the DTO at all.
//
// The declared capability set is what the dispatch table serves: initialize,
// authenticate, session/new, session/load, session/resume, session/list,
// session/set_title, session/delete, session/close, session/prompt,
// session/set_mode and session/set_config_option, plus the session/cancel and
// $/cancel_request notifications and the session/update,
// session/request_permission and elicitation/create outbound messages. The
// unimplemented methods (session/options, session/fork, session/set_model,
// fs/*, terminal/*) answer -32601.
//
// Diagnostics never go to stdout or stderr directly: they go through
// internal/diag, which is silent unless PIGO_DEBUG is set (AGENTS.md).
package acp
