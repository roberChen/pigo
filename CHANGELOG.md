# Changelog

All notable changes to **pigo** are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

pigo is a Go re-implementation of the [pi](https://pi.dev) AI coding agent — a
command-line coding assistant with both a headless script mode and an
interactive REPL/TUI.

- **Summary over-limit recovery no longer deadlocks compaction.**
  The first summarization still streams normally; when its result is oversized,
  empty or hits the provider output limit, compaction keeps the full transcript
  followed by the first-round result and performs one same-model rewrite. If the
  rewrite also fails (length, empty, invalid format), the best existing summary
  is deterministically hard-truncated with an explicit marker and installed; a
  minimal deterministic checkpoint is the last fallback. Real user inputs are
  preserved during transcript trimming (only the oldest non-user groups are
  dropped, with tool call/result pairing intact). Provider/transport errors
  during summarization abort the run without retrying, switching models or
  installing a checkpoint, while the host/TUI stays in provider-held compaction
  mode (`retrying: true` on the wire, explicitly retried by the operator).

## [Unreleased]

### Added
- **DeepSeek Search API backend for `websearch`.**
  When `DEEPSEEK_API_KEY` is set (and neither `TAVILY_API_KEY` nor
  `BRAVE_API_KEY` is), the websearch tool queries DeepSeek's official
  `POST https://api.deepseek.com/v1/tools/search` endpoint with bearer auth and
  maps the model-facing `summary` (falling back to `snippet`) into the existing
  title/URL/summary result format; the keyless DuckDuckGo fallback remains last.
  DeepSeek search is triggered only by the environment variable, is billed per
  successful request, and failures (including 401/402) return an error instead of
  falling back to DuckDuckGo.
- **Task subagent dispatch now requires explicit provider and model names.**
  The generic `task` tool requires both `provider` and `model` on every call;
  neither is inferred or inherited silently, and a bare provider shorthand in
  `model` is rejected. A new read-only `list_models` built-in tool lists all
  registered providers and catalog/declared models (including custom providers),
  their resolved context windows and limit sources, and supports an optional
  `provider` filter. A task dispatch whose pair would fall back to the
  conservative 128K window is rejected unless the call states `context_window`
  or the model's limits are declared. This prevents guessed providers/models from
  silently using the 128K default while keeping custom models workable.
- **Subagent dispatch reliability, structured `slog` logging and log-viewing tools.**
  Subagent-triggering tool calls (`task`, `task_output`) opt out of the executor
  retry loop, so a dispatch can never leave a hidden retried child while the
  parent waits. Foreground sync/process dispatches now appear in `/jobs`,
  `LiveSnapshot` and the status bar from dispatch until settlement, and every
  terminal child outcome (done, error, abort, cancel, timeout) carries a
  structured `SubAgentOutcome` (status, error class/causes, stop reason, child
  session, partial report, `outcome_id`) surfaced in failure results and
  follow-ups. `task_output` failures carry the same detail. Local TUI hosts
  and the line REPL enable idle AutoIdle delivery of completed reports;
  remote `pigo serve` hosts stay Deferred unless `--subagent-auto-idle` is
  passed, and then only for an attached owner (owner detach cancels only the
  synthetic auto-run). `/btw` side threads use a private ephemeral sub-agent
  job registry and tool view. Added a per-process stdlib `log/slog` JSONL logging foundation
  (`internal/logging`, `internal/processlock`, `internal/redact`) with bounded
  rotation, redaction and safe permissions, instrumentation for subagent
  dispatch/run/jobs, the agent loop, tool retries and the CLI, plus the
  read-only `log_read` and `session_log` tools (bounded JSON envelopes; current
  session/descendant authorization).
- **Editor/IDE front-end: `pigo acp` (Agent Client Protocol v1 over stdio).** The
  new subcommand runs pigo as an ACP agent a client such as Zed or an ACP-aware
  Neovim plugin launches as a subprocess: ndjson JSON-RPC 2.0 on stdin/stdout,
  one `agenthost.Host` per ACP session assembled through the same
  `run.SetupEnvInContext` + `agenthost.NewContext` path every other front-end
  uses, so the loop, tools, permission gate, hooks, MCP servers, memory,
  sub-agents and JSONL persistence are reused rather than re-implemented, and
  `sessionId` is the pigo session id. It serves `initialize`,
  `authenticate`, `session/new`, `session/prompt`, `session/set_mode`,
  `session/set_config_option` and `session/close` plus the `session/cancel` /
  `$/cancel_request` notifications; a session's prompts are serialized by the
  adapter's own FIFO (every submit carries `NoQueue`, so the host's input queue
  is not used), permission prompts become `session/request_permission`
  (`allow_once` / `allow_always` / `reject_once`, with `allow_always` scoped to
  the session and never written to `trust.json`), question batches become one
  form-mode `elicitation/create` when the client declared
  `clientCapabilities.elicitation.form`, and `--read-only` locks a session to
  the `plan` mode. stdout carries protocol messages only — diagnostics go
  through `diag.Diagf` — and flags that make no sense for a stdio server (`-p`,
  a positional prompt, `--resume`, `--continue`, `--list-sessions`, `--no-tui`,
  `--image`, `--cwd`, a non-`text` `--output-format`, `--github-*`,
  `--subagent-rpc`, `--dream*`) are refused with exit code 2.
  The session lifecycle methods are served as well. `session/load` replays the
  persisted conversation as `session/update` notifications before it answers:
  an inactive session writes the history before its event pump starts, while an
  active one replays behind a paused emit gate that keeps buffering live frames
  and flushes them in order — if a frame arrives during the replay the buffered
  frames are flushed first and the load answers `-32900`, leaving the session
  idle. `session/resume` answers without replaying and checks that a non-empty
  `mcpServers` list matches the canonical snapshot the session was started
  with; `session/list` merges the session store with the live sessions and
  pages with an opaque key cursor (50 per page); `session/set_title`
  normalizes and persists a title (200 runes max); `session/delete` closes an
  active session before removing its file and is idempotent for unknown ids.
  The declared `agentCapabilities` (`loadSession`, `sessionCapabilities.
  {list,resume,close,delete,title}`) now match the served method set —
  `session/options`, `session/fork`, `session/set_model`, `fs/*` and
  `terminal/*` still answer `-32601`. Client `mcpServers` are kept as a
  canonical in-memory snapshot for the active-session consistency check and
  are not written to the session JSONL. The history replay deliberately skips
  a compaction checkpoint (pigo does not declare `session.compaction`) and
  replays synthetic user turns (`Origin != ""`) as `user_message_chunk`,
  because the pinned `session/load` requires the whole conversation.
- **HTTP + SSE host transport (`pigo serve --http`).** The v2 host protocol is no
  longer socket-only: `pigo serve --http 127.0.0.1:0` (or an explicit `host:port`)
  binds an opt-in HTTP endpoint on top of the same `hostmanager`. The startup line
  prints `pigo HTTP endpoint: <scheme>://<addr> (owner token file: …; observer
  token file: …)`, `pigo serve status` appends `, http <scheme>://<addr>`, and
  `server.json` gains an `http:{addr,scheme,tls}` block carrying the address the
  kernel actually bound. `POST /v2/rpc` speaks the same JSON-RPC 2.0 as the socket
  (single request, batch ≤64, or a pure response to a reverse request that always
  answers `204`) behind `Authorization: Bearer` plus `X-Pigo-Lease`;
  `GET /v2/events?subscription=<id>` is the SSE event channel (Bearer **with
  `X-Pigo-Lease` matching the subscription's owner lease** — another lease of the
  same token is a different client and gets `403` — or a short-lived
  `host.issueEventTicket` ticket, `Last-Event-ID: <epoch>:<seq>` reconnect inside
  the grace window, a refused reconnect that gets `resync.required` also enters
  that grace, `id:` only on sequenced events, `: ping` keepalive); `GET /v2/host` returns `host.status` plus the principal-level
  capability set (never the lease-level `history.page`), `GET /v2/schema` the frozen
  schema, and `GET /healthz` an unauthenticated `ok`. Unknown paths and every
  `/v1/*` path answer `404`; JSON-RPC application errors stay HTTP 200 with an error
  object (a missing lease is `ERR_LEASE_EXPIRED (1018)`, not `401`), while
  HTTP-level refusals use `401/403/404/405/413/415/429/503`. HTTP is loopback-only
  by default; a non-loopback address requires both `--http-allow-remote` and TLS
  (`--http-tls-cert`/`--http-tls-key`), and a plaintext remote start is refused
  naming the missing piece. Credentials are the owner token (`http.token`,
  `0600`/per-user DACL, generated on start; `--http-token-file` to use an existing
  owner-only file, `--http-token-role owner|observer` to make the main token
  read-only) and the observer token (`http.observer.token` or
  `--http-observer-token-file`; `--http-observer-history` grants `session.history`
  only, `session.view` stays owner-only). A token is a principal: a different token
  is a different principal, and the same token with different leases is different
  clients. Startup output and `serve status` print token file paths, never values,
  and a token file that is not owner-only fails the start. The lease is TTL-bound
  here (sliding `--lease-ttl`, default 60s) instead of connection-bound: `hello`
  creates or renews it, every valid RPC, ticket issue, SSE open and successfully
  written heartbeat or event renews it, a blocked or failed SSE write is a broken
  stream (no renewal, reconnect grace), and expiry releases the owner, pending
  reverse requests and subscriptions without cancelling a running turn.
  Subscriptions still deliver replay→live atomically inside the first-open window
  (`--sub-ttl`), survive a dropped stream for `--reconnect-grace`, are taken over by
  a newer connection, and resync a slow consumer; tickets are bound to
  `(lease, session, subscription, role)`, reusable until expiry (default 10m, capped
  by `--event-ticket-ttl`) or subscription removal, never valid on `/v2/rpc`, and a
  ticket-only stream settles reverse requests fail-closed. Browser safety gates run
  before authentication (`Host` must match the bound listener — a wildcard listener
  accepts any host name on the listener's port — `Origin: null` is refused,
  cross-origin only when exactly listed in `--http-cors-origins`, no CORS headers by
  default, and an `OPTIONS` preflight carries CORS capability headers only for an
  allowlisted cross-origin), and the remote-exposure policy lives in the manager:
  `--http-invoke-allow` first-token command allowlist (empty grants no invoke),
  `/sh` behind `/sh` in that list **and** `--http-allow-shell`, `/trust` never
  reachable, `--http-allowed-cwds` (default: the host startup directory, symlinks
  resolved, enforced on create/resume/list), and `--http-deny-side-effects` for
  read-only deployments. Limits: 32 MiB body/frame, batch 64, ≤4 SSE streams per
  lease and ≤16 per principal, ≤64 concurrent RPCs per principal, 100 RPC/s with a
  burst of 200 (`429` + `Retry-After`), a 15s per-frame SSE write deadline and a 15s
  heartbeat. `internal/hosthttp` is the new package; `hostserver` wires it in when
  `--http` is set, HTTP shuts down last (after the manager released every lease),
  and the token files the host generated belong to the footprint removed on a clean
  stop while operator-supplied `--http-token-file` / `--http-observer-token-file`
  files are never deleted, even when they sit inside the state directory. Client:
  `hostclient` gained `TransportHTTP` behind the same API (POST `/v2/rpc`, SSE
  `Subscribe` sending `X-Pigo-Lease` with `Last-Event-ID` reconnect, reverse-request
  replies as a POST that answers `204`, a background lease renewer for idle clients,
  and a wildcard `http.addr` (`0.0.0.0` / `::`) normalized to loopback before
  dialing), and
  `pigo attach --http [URL]` / `--token-file` attaches over HTTP (`--http` alone
  reads the `http` block from `server.json`; `--list` works too). New `serve` flags:
  `--http`, `--http-allow-remote`, `--http-tls-cert`, `--http-tls-key`,
  `--http-invoke-allow`, `--http-allow-shell`, `--http-allowed-cwds`,
  `--http-deny-side-effects`, `--http-cors-origins`, `--http-token-file`,
  `--http-token-role`, `--http-observer-token-file`, `--http-observer-history`,
  `--lease-ttl`, `--reconnect-grace`, `--session-idle-ttl`, `--session-close-grace`,
  `--sub-ttl` and `--event-ticket-ttl`. Cross-transport conformance tests drive the
  same script in-process, over the socket and over HTTP, and compare the event
  stream, the RPC answers and the model requests.
- **`/models fetch` asks the running provider what it actually serves.** The preset
  catalog is static, so an id a gateway added yesterday could not be selected, and
  the alternative — a pigorc that curls `/v1/models` on every launch — bakes
  today's answer into tomorrow's configuration. `/models fetch` queries the live
  endpoint instead (`GET {base}/models` on either wire protocol — `{base}` is the
  same value chat posts to, so an Anthropic base that already ends in `/v1` yields
  `/v1/models`; the protocol selects only the auth header, and the key is the one
  the run already resolves), reports the count plus the first few ids, and
  caches them on the session: they lead the `/models` picker marked `(fetched)`,
  and `/model <id>` then switches to one **and stays on the gateway that served
  it** rather than being routed to OpenRouter by the usual heuristic. Nothing is
  written to any config file — the catalog lives only for the session — and a
  failed fetch (unknown provider, non-200, unexpected response shape) explains why
  and leaves the static presets usable. The request is capped at 10s. The endpoint
  is resolved the way chat requests resolve it (flag/config base URL, the
  provider's base-URL env vars, then the registry default), so a provider
  retargeted with `<PROVIDER>_BASE_URL` is discovered at that gateway instead of
  probing the vendor's public host with the gateway's key.
- **A user-supplied compaction policy for gateways that report their own
  accounting.** `[compaction] trigger` (or `option compaction.trigger`) runs a
  shell command before each turn with one JSON document on stdin — the context
  size, the input budget, the trigger point, the last `usage` block, and a bounded
  record of the upstream response (status, sanitized headers, raw payload tails) —
  and reads `{"compact":true|false,"reason":"..."}` from stdout. It exists for
  providers whose accounting pigo cannot interpret: a non-standard usage field, a
  remaining-quota header, a per-request budget in the response body. The policy is
  consulted only to *add* a reason to compact: `{"decide":false}`, a non-zero
  exit, an unparseable reply, or a 10s timeout contributes no opinion, so the
  fixed threshold still decides and a broken policy can never leave an over-budget
  context uncompacted.
- **A compaction checkpoint now remembers what the user actually asked for.**
  Compaction preserved the *work* (a model-written summary) but not the
  *requirements*, so every re-compaction rewrote the summary from a thinner
  input and the user's original constraints — "never touch `deploy/`", "keep the
  public API stable" — eroded away over a long session. A checkpoint now carries
  a `## User Instructions` section alongside the technical summary, built from
  two halves that age differently. The **rolling digest** is produced by the same
  summarization call that writes the summary: the previous checkpoint's digest is
  fed back in `<previous-user-instructions>`, so it accumulates and can only be
  replaced deliberately — a model that omits the block on one turn keeps the
  previous version instead of erasing it. The **verbatim half** is extracted from
  the compacted window by code and never passes through the model, so the most
  recent round of requests is exactly what the human typed. Only real user turns
  count: harness-injected user-role messages (background sub-agent reports, the
  guidance a blocking `Stop` hook feeds back, `/goal` continuation nudges) are
  now tagged with an `Origin` and skipped, and a `/skill` selection's whole
  `SKILL.md` expansion is stripped down to the prompt the user wrote. The section
  is budgeted like everything else that rides every request — 1000 chars per
  request, ~6000 chars overall, oldest entries degrading first because the digest
  already absorbed them — and its cost is included in the compaction token
  estimate, so it cannot become a silent thumb on the context meter. It travels
  with the checkpoint everywhere: `checkpoint.md` stores it as a trailing
  Markdown section (still greppable and hand-editable; old files load as
  summary-only), `/rebuild` and `/resume` reload it, `CompactionMessage.Text()`
  replays it, and the TUI/REPL transcript marker, HTML export and `dream`
  distillation all show it. `/compact` and auto-compaction now continue from the
  last checkpoint in context, so a manual compaction after an auto one
  consolidates rather than restarts the ledger.
- **A compaction now streams the summary as it is written instead of sitting
  silent until it finishes.** The summarization request is an LLM call like any
  other, but its reasoning and answer used to be invisible until the whole
  checkpoint landed, leaving "Compacting conversation…" as a black box while a
  long session was condensed. Every changed partial the summary stream produces
  is now published as a cumulative `CompactionProgressEvent` (`thinking` + `text`
  + the ordered content snapshot, deep-copied; stamped with the 1-based
  `attempt`). Automatic compaction forwards it from the loop (each retry starts
  its own attempt), and `/compact` and `/rebuild`'s no-checkpoint fallback pass
  the same snapshots through `CompactContextWithProgress` /
  `RebuildFromCheckpointWithProgress`. Front-ends render it live: the TUI shows
  the reasoning-then-answer in two dedicated streaming blocks that never disturb
  a normal reply, and discards them whenever the attempt starts or settles (new
  attempt, retry report, final result, manual done, rebuild done, run end) so the
  final display stays the compaction card; the REPL prints only the new suffix of
  each snapshot (reasoning dim, answer plain) after `Compacting conversation…`,
  then starts the existing accounting report on a fresh line — `/compact` and
  `/rebuild` do the same. `stream-json` gains a `compaction_progress` event
  (`attempt` when counted, plus whichever of `thinking`/`text` is non-empty), and
  the plugin `OnEvent` payload carries the same fields — the manual `/compact`
  and `/rebuild` fallback progress is handed to the session's observer chain
  before its frame, so a subscribed plugin sees those snapshots too. The
  cumulative snapshots are thinned by a doubling threshold once they pass 4 KiB
  of snapshot weight (`thinking + text + content`, so pure text counts twice) or
  8 published frames (only a snapshot at least twice the last published size, or
  one the provider rewrote shorter, goes out): a 16 KiB summary streamed as 2000
  deltas would otherwise push ~32 MB of cumulative text through the host wire and
  its bounded replay ring. When the stream ends with a changed snapshot still
  withheld, one catch-up snapshot carrying the full cumulative output is
  published so a live view never stops at an earlier prefix. An ordinary short
  summary still publishes every change, and the throttle changes neither the
  summary nor any terminal event. Nothing changes for a provider that only returns a finished message (no
  partial events, no progress events), and the terminal `compaction`
  event/report keeps its previous shape. Host protocol v2 adds the sequenced
  `compaction.progress` frame (`WireCompactionProgressData{attempt, thinking?,
  text?, content}`) for remote front-ends; manual `/compact` and `/rebuild`
  frames carry an empty `runId` and `attempt: 1` (the terminal manual
  `compaction` event still reports the producer-uncounted `attempt: 0`).
- **`/perf` says which stage is slow instead of leaving it to guesswork.** "Output
  gets slower once the conversation is long" is usually not the provider: every
  streamed delta re-renders the whole transcript, and that cost grows with the
  history while the provider's does not. pigo now records the latency and size of
  the stages a streaming turn crosses — `stream.ttft` / `stream.gap` /
  `stream.turn` (provider, with throughput in chars/s), `drain.concat` /
  `drain.on_text` (delta accounting and the hand-off to the front-end),
  `tui.update` / `tui.view` / `tui.reflow` (split into `tui.render_all` and
  `tui.viewport_set`, the part that is proportional to the whole transcript) /
  `tui.block_render` / `tui.bridge.send_wait` (run-goroutine back-pressure while
  the UI catches up), and the per-turn work that scales with history
  (`llm.build_request`, `context.estimate`, `session.append`). Recording is
  unconditional — a flag set before the slow run is a flag nobody set — and costs
  a map lookup per observation, and a turn's streaming ends at `message_end`
  rather than at the loop's `turn_end`, so a long tool call is never charged to
  the model's throughput. `/perf` prints the table (calls / total / mean / p95 /
  max / bytes) with a hotspot line, the session facts it must be read against
  (messages, context occupancy, transcript size, last-turn throughput) and a
  reading guide; `/perf reset` zeroes the
  counters so one reproduction can be measured cleanly. `PIGO_PERF=1` emits a
  one-line summary per run through `diag` (so `-p` / `stream-json` stdout stays
  clean, and the TUI folds it into the transcript); `PIGO_PERF_LOG=<path>` (honored
  when `PIGO_PERF` is set) appends that report as one JSON line for soak and
  benchmark diffs.
- **The host's permission gate now asks the TUI operator instead of silently
  denying, and classifies tools by identity rather than name.** A side-effect
  tool call in an untrusted directory used to have no way to ask a human (the
  TUI path went straight to a denial), while the ad-hoc name list could be
  bypassed by a tool that merely called itself `read`. The gate
  (`internal/agenthost`) now keys on a built-in `ToolSafety` trait validated
  against the concrete type declared in `agenttool`/`runtime`:
  `read_only` and session-scoped orchestration tools run without asking;
  `side_effect` built-ins and every MCP/plugin/custom/unknown tool — including a
  same-named stub or a wrapper that does not forward the trait — go through the
  approval seam. The TUI installs a local `Approver` that shows a confirmation
  panel above the composer (`Allow once` / `Allow for this session` / `Deny`,
  defaulting the highlight to Deny; `y`/`a`/`n`/`Esc` also answer). `always`
  lasts only for the session and never writes `trust.json`, `--approve` seeds
  only that session, timeout/cancel/error fail closed, and a denied call emits no
  `tool.start`/`tool.end` frames and runs no tool. Goroutine sub-agents inherit
  the same gate; the process-isolated sub-agent (`--subagent-rpc`) admits only
  `read_only` tools until permission forwarding exists. New `Spec.Approver`,
  `Spec.PermissionTimeout`, `Spec.Cwd`, `Spec.Trust`, `Spec.DenySideEffects` and
  `Host.SetDenySideEffects` carry the policy, and `agentcore.AuthorizeToolCall` /
  `agenttool.ToolExecutorConfig.AuthorizeToolCall` install it after PreToolUse
  hooks on the final arguments. Untrusted TUI sessions therefore no longer
  "deny without asking": the panel is shown and `--approve` skips it.
- **The host's local transport is protocol v2 (JSON-RPC 2.0 over the socket) and
  `pigo attach` / `hostclient` speak it.** `pigo serve` and `pigo attach` now use
  the host manager through the v2 control profile
  (`spec-host-standard-interface`):
  - `hello` negotiates version 2 and returns the lease id, capabilities, limits
    and transport; requests are correlated by `id`, batches run in order and
    answer with one array, an unknown method answers `-32601` without closing
    the connection, and `maxFrameBytes` (32 MiB) bounds every line. A v1 client
    that sends `hello` with another version (or no version) gets
    `ERR_VERSION_UNSUPPORTED (1012)` and the socket closes. A v2 client that
    meets a v1 host (`hello` answering `-32601`/`-32602`, or a result that is not
    a v2 handshake) reports "host speaks protocol v1; restart pigo serve or
    upgrade pigo" and sends nothing further; `pigo serve status` and
    `pigo serve stop` print the same hint for a live v1 host instead of
    misreporting it as stale or absent. **A running v1 daemon must be restarted
    after upgrading.**
  - The server keeps a bounded outbound queue per connection, isolates a
    per-subscription overflow with `resync.required` (only that subscription is
    dropped; the connection and its other sessions keep streaming), enforces the
    frame cap, runs request batches, recovers a panicking handler per request
    and per batch item into `-32603` with the generic message, and orders
    `host.shutdown` so clients see `server.shutdown` before the transport closes.
  - A connection's lease lives as long as the connection: on the local socket
    the lease never expires from idle time, so a connected client keeps its
    sessions owned. (The HTTP transport's sliding TTL arrives with the HTTP
    transport.)
  - `pigo attach` is rewritten for v2: `session.prompt` returns immediately and
    the turn's event stream is rendered until `done`; permission confirmations
    are answered as reverse requests (`y`/`a`/`n`, fail-closed on EOF or
    disconnect); `ask.request` fails closed with an error; a running session can
    be observed read-only and is adopted once its turn settles;
    `resync.required` re-subscribes without resending a prompt;
    `ERR_LEASE_EXPIRED (1018)` triggers a one-shot renew-and-resume recovery;
    `session.closed` is terminal and exits cleanly; `--list` shows the sessions
    visible to the connection; and `--cwd`/`--model` reach `session.create`.
  - `pigo serve` uses the host manager directly: `--approve` applies only to the
    session spec and no longer writes the shared trust store, the state directory
    is created `0700`, the token and socket are `0600`, and a single-instance
    lock refuses a second host on the same directory.
  - `hostclient` is rewritten for v2: hello/rehello lease handling, request
    correlation, reverse-request dispatch with fail-closed defaults, separate
    sequenced-event and control channels, a bounded event queue with an overflow
    notice, `FlushEvents`, request batching (`CallBatch`), history paging, typed
    method wrappers and v1-host detection. Its production imports stay
    `hostapi`, `hostpath` and the standard library, pinned by a guard test. The
    longstay soak harness now drives the v2 client.
- **Remote TUI: `pigo attach --tui`.** The full-screen TUI can now drive a session
  living in a `pigo serve` host instead of a local one. `internal/hostremote.Host`
  adapts an already-connected `hostclient` (local socket/pipe or HTTP + SSE) to
  the `agenthost.Host` contract — cached projections, the event pump, reverse
  requests as `Prompter`/`Approver`, the tool-attachment channel, the
  authoritative history of a rebuild and the granted role — and `tui.RunWithHost`
  runs the same model over it as `tui.Run` does locally, sharing one
  `runWithHost` tail (diag collector, program, `Close` grace, resume hint) and one
  pair of operator channels (`tui.OperatorChannels`) so `ask.request` and
  `permission.request` reach the same panels with the same fail-closed rules.
  `--tui` refuses a non-terminal stdout and cannot be combined with `--list`; the
  line client is unchanged and `--dir`/`--http`/`--token-file`/`--cwd`/`--model`
  mean the same thing in both front-ends. Two new optional host capabilities keep
  the local TUI untouched (neither the local host nor any test host implements
  them): `Rebuilds() <-chan agenthost.RebuildSnapshot` lets the adapter hand over
  one authoritative snapshot after a full rebuild (epoch change, ring truncation,
  overflow — including the adapter's own queue dropping a frame, which the
  advanced cursor cannot replay back; that drop flag is consumed only when a
  rebuild actually commits the authoritative history, so a failed rebuild
  attempt or another drop during the rebuild makes the retry ask for it again;
  the adapter's delivery gate is owned by one reconciler at a time — attach or
  a rebuild, whichever path started it — so live frames are buffered rather
  than overtaking a snapshot or landing before its fence, the buffer is
  replayed through the normal ordering rules when the gate opens instead of
  being discarded, a request raised while a rebuild or attach is in flight
  becomes exactly one queued round, and a pending-buffer overflow both raises
  the drop flag and queues the forced-history round that recovers the dropped
  tail; a session switch supersedes an in-flight rebuild by generation and
  orphans the old resync loop by ownership token, keeping a newer queued round
  instead of clearing it at a loop's final failure, leaving a spent gate dead
  until a new trigger revives a fresh loop, and healing a switch's failed
  attach through the same coordinator) —
  the committed history plus the
  unfinished turn's tail (thinking, text, live tool cards) — and an in-band
  `agenthost.RebuildReady` frame in the event stream orders it, so the TUI replaces its transcript with history + tail
  atomically and exactly once: the reset cannot race live frames, later deltas
  continue the same stream cursors, and the adapter adopts the tail so a live
  delta is emitted exactly once. A snapshot with no live tail (absent, or a tail
  naming no run) also ends any run state the TUI was still showing — releasing
  a blocked ask/permission panel, clearing `running` and parking the spinner,
  with no invented error line — because the host has no run in flight at that
  point in the stream; a run started later arrives as a post-fence `RunStarted`
  frame and re-arms it. An incremental rebuild still diffs the partial
  against what the front-end was given and sends only the unseen frames. And
  `ReadOnly() bool` gates an observer session: the screen says it is read-only,
  submits and cancels are refused locally instead of round-tripping to
  `ERR_FORBIDDEN`, Esc quits
  rather than cancelling somebody else's run, and quitting detaches instead of
  closing the owner's session. The adapter also falls back to `mode=observer` when
  `session.resume` in auto mode is refused, and re-observes for its own rebuilds
  (an observer lease owns nothing, so the auto path would be refused).
- **Tool-interaction wire and dynamic tokens (P7).** The v2 protocol now serves
  the tool-interaction channel and `host.issueToken`:
  - `tool.attach` / `tool.input` / `tool.detach` are implemented by
    `hostmanager` behind the `tools.attach` capability, which is granted to
    owner tokens and local socket connections only (an observer is refused with
    `ERR_FORBIDDEN` and can never open a tool panel). An attachment is bound to
    one live call and to the owner lease's control stream; `tool.view` is a
    conflating, ordered (`viewSeq`) control notification and `tool.closed` is
    emitted strictly before the sequenced `tool.end` frame (call end, detach,
    close, lease release, subscription replacement/overflow). `tool.input` is an
    idempotent, bounded FIFO keyed by `inputSeq` (duplicate payload → `ok` +
    `duplicate:true`, conflicting payload → `ERR_CONFLICT`, over the per-
    attachment cap → `ERR_PAYLOAD_TOO_LARGE`). Neither control notification
    enters the sequenced ring or a replay.
  - `host.issueToken` mints a dynamic token that is a new principal and lease:
    owner-only, the requested capabilities are intersected with the caller's
    granted set and the role cannot escalate, optional `sessionIds` can only
    name sessions the caller can already reach, and `ttlMs` is clamped to the
    manager's `IssuedTokenTTL` (default 24h; omitted → 10m). The token value
    never appears in a log, event, `host.status` or schema, and the HTTP
    transport resolves an issued Bearer token through the manager's dynamic
    registry after the static tokens.
  - `hostclient` gains typed `AttachTool` / `ToolInput` / `DetachTool` /
    `IssueToken` wrappers, and the remote TUI adapter (`internal/hostremote`)
    drives tool cards over the attachment channel.
- **Sub-agent observability: status area, preview drawer and full-screen
  transcript viewer.** A running sub-agent used to be a floating inline list of
  metadata rows with no way to see what it actually wrote; now the harness has
  three layers with separate data paths and lifetimes (`tasks/spec-tui-subagent-display.md`):
  - A **persistent `◈ N` item on the bottom status bar** carries live
    sub-agents while the bar itself always stays the last row. Clicking the item
    opens (or closes) a status drawer above the bar — one row per sub-agent in
    dispatch order, with spinner, index/total, description, current activity
    such as `Editing internal/auth.go`, elapsed time and context tokens, up to
    six rows plus a non-clickable `… N more running` summary; narrow terminals
    drop optional columns in a fixed order without splitting CJK/emoji. The
    drawer takes no rows while closed and keeps updating in the background; a
    finished sub-agent's row is removed immediately, and once the last one goes
    the drawer closes automatically, the `◈ N` item disappears, and the bar is
    byte-for-byte what it was before any child ran (its model/thinking/context/
    file fields kept updating throughout). Explicitly process-isolated `task`
    calls create no row and cannot be viewed; a task resolved to process
    implicitly is demoted to "unregistered" after a 5s startup grace rather than
    faking a transcript.
  - The **`task` tool card** now lists every argument that was actually
    dispatched — `mode`, `prompt`, `description`, `agent`, `model`, `provider`,
    `thinking_level`, `isolation`, `timeout`, `context_window`, `session_id`,
    `tools`, `system_prompt` and any unknown key — verbatim and unclipped, in
    both collapsed and expanded states, with the report still rendered as
    Markdown under a 10/40-line budget; named sub-agent cards keep their old
    rendering, and an unparseable argument JSON is shown raw.
  - Clicking a status row in the open drawer (after selecting it with `↑`/`↓`
    and pressing `Enter` while the composer is empty) opens a **preview drawer**
    above the status drawer showing the header metadata and the first rows of
    the transcript, then
    `Enter` (or a click on the drawer) opens a **full-screen viewer** with the
    same block styles as the main agent (user input, thinking, Markdown, tool
    cards, diffs, todos, compaction checkpoints, image placeholders) but none
    of the main transcript's row/argument/omission budgets. `Tab`/`Shift+Tab`
    cycles live sub-agents, arrows/`PgUp`/`PgDn`/`Home`/`End` and the wheel
    scroll (tail-follow resumes at `End` and pauses on scroll-up), blocking
    overlays (ask/permission/compacting/picker/menu/tool view) suspend the
    viewer until they close, and `Esc` backs out to the preview or exits. A
    finished sub-agent is fetched one last time and frozen only when the viewer
    is open at the moment it ends; there is no reopen entry after closing.
  - The full transcript is fetched **on demand** over a new read-only v2 method
    `session.subagentTranscript` via the optional interface
    `agenthost.SubAgentTranscriptHost` (the frozen 36-method `Host` interface is
    unchanged, and there is no new capability string — authorization matches
    `session.history`: owner, or an observer granted the explicit `history`
    capability). Requests carry a bounded `Known` block list (≤16) plus `rev`/
    `instance` for deltas, or an immutable snapshot `cursor` for paging; any
    multi-page response is a pinned snapshot accumulated client-side and
    committed only on its last page, with per-page budgets measured against the
    exact serialized JSON and a whole-frame `maxFrameBytes` check in the
    manager. Errors stay classified (`subagent_not_found` vs
    `transcript_cursor_expired`, `payload_too_large`, cancellation/deadline) and
    an old host answers `ERR_UNSUPPORTED`, which the TUI probes once and turns
    into a fixed degradation notice (the status drawer still works).
  - The runtime keeps full blocks per live sub-agent in `subAgentDigest` on the
    event path (never reading `childCtx.Messages`), bounded to
    `min(32 MiB, 128 MiB/n)` resident per instance and spilling settled blocks
    to a per-session instance spool with a 256 MiB quota (64 MiB reserved for
    retired final snapshots and paging snapshots); a live block's preview is
    capped at 2 MiB and flagged `LiveCapped` until its authoritative settled
    event replaces it. Retired sub-agents keep a bounded final snapshot (4
    entries / 60s / 16 MiB) pinned per `watchId` (60s, 8 viewers, newcomer
    rejected rather than evicting), and `Release` only drops that `watchId`'s
    pin and snapshots — never the spool. On the TUI side every viewed target is
    hard-bounded to 8 MiB RAM plus a 32 MiB `0600` temp-file overflow (8 MiB
    per block, 4 views + at most 1 paging store, ≤160 MiB disk with LRU
    eviction), rendered through bounded `blockRowSource` row sources (≤2048
    cached rows per block, ≤8192 per view, 16 KiB source-chunk segmentation for
    large blocks and fence-safe sections for Markdown/tool cards) with a
    full-screen `lineWindow` of at most `3×viewport+2` rows; anything dropped is
    labeled honestly as `omitted`, never fabricated.

### Changed
- **`pigo serve --approve` applies to local socket sessions only, and now says so
  when combined with `--http`.** HTTP sessions are never pre-approved
  (`Spec.Approve` stays false) and lose any session grants when the owner changes,
  while `--http-deny-side-effects` rejects every non-read-only tool for HTTP and
  ownerless sessions even with the owner's approval (observers are unaffected).
  `--http-allow-remote` prints a warning on start: a non-loopback endpoint belongs
  behind TLS and an SSH tunnel or reverse proxy.
- **`pigo serve stop` and a clean shutdown now also remove the HTTP token files.**
  `http.token` and `http.observer.token` are part of the host footprint, so shutdown
  deletes them along with the socket, `server.token` and `server.json`, and
  `serve stop` waits for them to disappear before reporting success. A token file
  supplied with `--http-token-file` / `--http-observer-token-file` lives outside the
  state directory and is left alone.
- **`hostserver.Config` and `hostcmd.ServeOptions` gained the HTTP fields**
  (`HTTPAddr`, `HTTPAllowRemote`, `HTTPTLSCertFile`/`HTTPTLSKeyFile`,
  `HTTPAllowedOrigins`, `HTTPInvokeAllow`, `HTTPAllowShell`, `HTTPDenySideEffects`,
  `HTTPTokenFile`, `HTTPTokenRole`, `HTTPObserverTokenFile`, `HTTPObserverHistory`,
  `EventTicketTTL`, plus `AllowedCwds` in `hostserver.Config` /
  `HTTPAllowedCwds` in `hostcmd.ServeOptions`). This is an internal API, and every
  field defaults to the safe value: HTTP disabled, loopback only, no invoke, no
  shell, host startup directory only.
- **`--permission-timeout` no longer treats `0` as "wait forever", and
  `--ask-timeout` is new.** Under the v2 permission gate, `--permission-timeout 0`
  selects the protocol default (60s); a negative value waits until the client
  answers or the turn is cancelled; a positive value is an explicit bound.
  `--ask-timeout` bounds an `ask.request`: `0` selects the default (300s) and a
  negative value sets no timeout.
- **A `client.detach` connection stays valid.** Under protocol v2 `client.detach`
  releases the lease's owned sessions, observers, pending reverse requests and
  subscriptions before it replies, and the connection and its lease remain
  usable: the same connection may create or resume again, and a repeated detach
  is an idempotent no-op. Connection EOF releases the lease the same way without
  cancelling a running turn. This replaces v1's "a detached connection refuses
  new work".

### Fixed
- **Thinking replay is now provenance- and completion-safe, and failed partial
  turns survive request repair.** Assistant streaming merge preserves both text
  and thinking blocks (deduplicating contained blocks while keeping final
  metadata and dropping only incomplete tool calls), and an error/abort keeps
  the partial thinking it streamed. Decoders now track explicit block completion
  and terminal verification: Anthropic thinking is Complete only after
  `content_block_stop`, OpenAI/Responses complete at their terminal event, and a
  clean EOF without a protocol terminal keeps the text but clears signatures and
  sets `TerminalVerified=false`; unclosed blocks, unpaired tool calls, or empty
  EOF turns are errors, while OpenAI's `[DONE]` sentinel is delivered as a real
  terminal event. Named Anthropic/OpenAI-compatible drivers now stamp their own
  provider identity in decoded messages so same-provider signed replay works and
  cross-gateway signatures cannot leak. Anthropic replays signed/redacted thinking only when it
  is complete, terminal-verified, non-aborted/error, has a signature and came
  from the current provider; otherwise it falls back to `[reasoning]` assistant
  text, and thinking-only turns use the same safe text fallback on all three
  wires. Request repair no longer deletes a non-empty failed assistant turn: it
  is recorded before recovery and retained in history, with only a completely
  empty error turn omitted and diagnosed.
- **Sub-agent overview now stays a bounded metadata history and renders complete
  text/thinking consistently.** The preview drawer no longer paints the leading
  rows of the full transcript (which could stall at the beginning); it renders
  the tail window of each block's type/tool name, bounded first-line description
  and actual token count; the preview may still fetch/maintain the transcript in
  the background, while the full transcript body is rendered only after opening
  the fullscreen viewer. Text and thinking metadata again carry
  their opening-line description via a fixed 8 KiB scan budget preserving the
  old single-line/160-rune/invalid-UTF-8 rules, and fullscreen thinking blocks
  now match the main renderer's sanitizer, trailing-newline handling, two-column
  gutter, CJK/emoji wrapping and bounded segmented row source. A transcription
  fragment that exceeds the protocol frame limit (`ErrTranscriptTooLarge`) no
  longer blanks the view: preview keeps the metadata overview, committed content
  is preserved, entering fullscreen performs at most one manual 4 MiB-budgeted
  full resync, and a still-failing target falls back to a bounded metadata view
  with an explicit footer note while normal paging remains byte-complete.
- **Sub-agent history no longer opens empty when a child contains invalid UTF-8
  or oversized multi-field output.** Transcript bodies, metadata and the public
  sub-agent target ID are now canonicalized per invalid byte (matching
  `encoding/json`'s U+FFFD replacement) before any length, `Known` delta, spool
  or cursor offset is recorded, so GBK and other invalid bytes no longer cause
  TUI resync loops or remote lookup misses. Paged fragments now carry only the
  field emitted on that page and advance only that field's cursor; exact
  full-field and final-page candidates are measured before entering the
  splitter, so large `args`/`result`/`diff` blocks page instead of failing with
  `ErrTranscriptTooLarge`.
- **Queued input no longer waits for a running background sub-agent.** When the
  foreground run had finished its turns and was parked in the follow-up seam
  waiting for an async `task` job to complete, a prompt submitted in the
  meantime joined the queue but was not drained until the child finished. The
  wait is now armed with the host queue's wake channel, so human input wakes it
  immediately and is delivered as a follow-up (human input wins over a
  background report); the child keeps running and its report still arrives
  afterwards. The wake is captured before the queue check, so an enqueue racing
  with the wait cannot be missed.
- **Soak failure issues now carry the full failure evidence instead of a step
  name.** Previously an issue said which step failed and attached one log tail;
  a failing build, vet or unit test required opening the Actions run by hand,
  and a longstay failure hid the acceptance counters and the run's own
  configuration. Each failing step now writes `step-<id>.log` and its elapsed
  seconds via the new `.github/scripts/step-run.sh`, and `soak-report.sh` renders
  a richer issue body: run metadata (event, `run_attempt`, runner, Go version,
  race flag, seed, artifact name and link), a verdict digest listing the non-zero
  zero-tolerance counters, a step-results table with outcomes and durations, the
  full `summary.json` table, the `config.json` parameters (durations shown in
  seconds), a de-duplicated highlights block (`--- FAIL`, assertion lines,
  `panic:`, `WARNING: DATA RACE`, `::error::`, compile/vet errors), labeled
  per-step log sections (longstay failures also attach the host `server.log` and
  recent events), and a byte-budget guard that truncates at a line boundary so
  the body can never exceed GitHub's 65536-character issue limit. The rendered
  report is also stored as `evidence/soak-report.md` in the artifact, and
  rendering runs before the artifact upload so the linked artifact already
  contains it. `soak.yml` captures the toolchain version, per-step timings and
  step results (`evidence/steps.tsv`), and `.github/scripts/selftest.sh` covers
  the new sections, duplicate-log de-duplication and the workflow contracts.
- **The host attach/detach seam no longer drops events or races ownership.**
  - `client.detach` releases the connection's lease on the host *before* it
    replies: owned sessions become ownerless (a running turn keeps going),
    observers are removed, pending ask/permission requests fail, and the
    connection's subscriptions are dropped. `hostclient.Client.Close` sends it and
    waits (bounded at 1s) before tearing the socket down, so the release has
    completed by the time `Close` returns and a second client that immediately
    resumes the same session no longer fails with `CodeForbidden` because the old
    connection's EOF had not been processed yet. Under protocol v2 the connection
    and its lease stay valid after `client.detach`: the same connection may
    `session.create` or `session.resume` again, and a repeated `client.detach` is
    an idempotent no-op — this is a deliberate change from v1, where a connection
    that had detached refused new work. Connection EOF performs the same release
    without cancelling a running turn. `hostclient.FlushEvents(ctx)` remains an
    opt-in delivery barrier that blocks until every session event queued at the
    call has run through its subscriber.
  - A detached connection is no longer sent `session_closed` for the session it
    just released (that event would make `attach` print a misleading
    "session closed" line between the final output and its own detach line).
  - `agenthost.Cancel()` now returns `false` once a run's `Done` frame has been
    emitted, instead of cancelling a finished run's context.
  - Streamed assistant partial snapshots no longer carry a terminal
    `StopReason`: only `StreamDoneEvent` applies `end_turn`/`tool_use`. A cancel
    or failed emit landing between partial snapshots now marks the interrupted
    partial `aborted` (dropping half-streamed tool calls while preserving both
    text and thinking the user saw) instead of persisting it as a completed
    stage, and the runtime backfill defensively clears any stop reason on a
    snapshot.
- **Tool progress, shutdown, and the host/TUI seam now follow their contracts
  under load.** `task` streams its child's full current-turn text but resets at
  each child turn and throttles by a doubling byte threshold, so a long answer
  costs O(N) instead of O(N²) and the live card ends on the same answer as the
  final report; the `tool_update` wire/SDK docs now state the replace-not-append
  contract. The host finalizer closes the current-generation plugins, MCP
  connections and memory store (not just the initial assembly a reload
  replaced), the tool executor treats a typed-nil `OnToolCall` attachment as
  absent and still runs `AfterToolCall` when the Start frame fails to publish,
  and a tool session is claimed only by its first `Send`, so a lookup followed
  by graceful degradation no longer silences the host's generic progress bridge.
  The G17 projection digest test also encodes numeric fields without the rune
  collision that could mask a missing input.
- **The TUI no longer loses typing or mis-attributes clicks during a run.** Tool
  attachments only take the keyboard when a view explicitly opts in (`Focus` or
  the `input` kind), so ordinary tools leave the composer usable; a click is
  resolved against the painted frame's own clip offset, so top-trimming an
  over-tall shell cannot point at the wrong card; cancelling an ask or an
  awaiting-reload prompt returns focus to the composer; a queued run resumed
  before `compactDoneMsg` lands keeps its spinner; a delayed slash fallback
  carries its session id and is dropped after `/new`/`/resume`; and slash
  submissions now dismiss the status drawer and consume paste/image placeholders
  like ordinary prompts. The frame clock is armed once per message, and the TUI
  soak now also covers a real `Compaction` frame and checkpoint card instead of
  reporting zero compactions forever.
- **Host command edge cases are consistent.** `Reload` and `Resume` on a closed
  host answer `ErrClosed` before their cheap precondition errors, `/sh`
  cancelled by shutdown reports cancellation instead of the two-minute timeout,
  host usage rejections still set `Outcome.Action`, and the TUI host loads
  trusted `.pigo/prompts` project templates like the REPL. Regression tests pin
  each of these paths, including the painted-frame click map and project prompt
  discovery.
- **A model switch now carries its compaction budget with it.** Switching models
  changed `Model`, `ProviderName` and the provider, but left `Compaction` and
  `ContextWindow` at the previous model's values: the loop kept compacting
  against a window and trigger ladder that belonged to a model it was no longer
  talking to, so a switch to a model with a smaller input ceiling compacted too
  late and the next request was rejected by the endpoint. `LiveConfig.RefreshCompaction`
  is now the single place that pairs a model with its plan (window, input budget,
  trigger point and source), and every path that changes the model calls it:
  `/model <id>`, the `/model` picker and the fetched-catalog switch
  (`prompts.ApplyModelSwitch`), REPL and TUI `/reload`, and the initial REPL/TUI
  assembly. `/btw` resolves the plan for the model the **side** run actually
  talks to rather than inheriting the main conversation's, so a `btw.json` naming
  a smaller model cannot overflow before it compacts.
- **`session.setModel`: a live host session can change model without ending.**
  The host protocol gains `session.setModel`, which switches an **idle** session
  to another model (or bare provider name) in place: tools, memory, plugins, MCP
  connections, hooks and the conversation all survive, so no SessionStart hook
  replays and no resource is reopened. Only the per-turn streaming config (model,
  provider, stream, credential lookup) and a freshly resolved compaction plan are
  replaced, and the plan is resolved in the **session's own** working directory
  because a configured policy command belongs to that directory. The switch runs
  under the same session lock `prompt` uses to observe "idle", so it can neither
  land inside a running turn nor race a close, and a running turn answers
  `CodeBusy`. The result reports the budget the host resolved (window, input
  budget, trigger point and source), because only the host knows the layered
  `[checkpoint]`/`[compaction]` configuration, a per-model `compact_at` and any
  policy command — a client re-deriving it from the window alone would disagree
  with the loop it drives. An explicit `--provider` is honored on the switch, so
  a session started against a named gateway keeps using it instead of being
  re-routed by the model-id heuristic, and the model header is persisted
  immediately so a switch followed by a close does not leave the old model
  recorded. `hostclient.Client.SetModel` is the client entry point.

### Fixed
- **Auto-compaction now triggers on the model's input ceiling, not its advertised
  window.** Many gateways publish "max input + max output = W" (DeepSeek and
  others), so 80% of W is already past the largest request the model accepts: the
  trigger fired too late, the next request was rejected, and the run died on a
  limit the number in `/status` said was still far away. Token limits are now a
  pair — the combined `context_window` and a separate `max_input` input ceiling —
  and the trigger is the earlier of the reserve line and the `[checkpoint]
  thresholds` ladder measured against the **input budget**. Both numbers come from
  the built-in model table (or the 128K fallback) and can be pinned per model with
  `[[models]] context_window` / `max_input` / `compact_at` or the matching
  `model add --context-window / --max-input / --compact-at` pigorc flags.
- **`/status`, `/memory` and the TUI context drawer now agree with the loop.**
  Each driver previously assembled its own compaction settings, so the figures on
  screen could describe a different window than the one the run compared against —
  and a `/model` switch left the old model's window in place. One shared resolver
  (`run.PlanCompaction`) produces the plan every driver and every readout uses,
  re-resolving on a model switch. The drawer's percentage and threshold are
  computed from that same denominator, so the bar and the drawer can no longer
  disagree, and the threshold row names the rule that set it ("the 80% threshold
  ladder") instead of leaving the reader to subtract a reserve by hand.
- **`/models fetch` no longer reports an empty catalog as success, or loses the
  one it had.** A gateway that answers 200 in its own catalog shape
  (`{"result":...}`, `{"models":[...]}`, a paginated envelope) decoded into a
  zero-value list and produced "fetched 0 models" — overwriting a working session
  catalog with nothing while looking like a clean refresh. An empty result is now
  a failure that names the standard shape and points at registering the ids in a
  pigorc, and a failed fetch leaves the previously fetched catalog (and its
  timestamp) untouched.
- **`/models fetch` on an Anthropic endpoint asked for `/v1/v1/models`.** The
  version segment was appended to a base that already carried it, so discovery
  404'd on every Anthropic endpoint, built-in and custom alike. Both protocols now
  append `/models` to the base the driver posts to.
- **An aborted pigorc no longer unsets the launcher's environment.** The script
  runs with `set -eu`, and the harness dumps the exported environment a second time
  at the end to learn what the script exported or removed. When a statement failed
  (`set -e`) or the evaluation timed out, that second dump never happened, and the
  empty result was read as "the script unset everything": `HOME`, `PIGO_HOME` and
  every provider key went into the unset list and were removed from the process.
  One failing line — a `curl` to an unreachable model catalogue, a locked `pass` —
  therefore wiped the credentials and paths the rest of the launch needed, and the
  symptom appeared as an unrelated `openrouter: missing API key` or `session:
  cannot resolve the default store directory`. A missing dump is now "no evidence";
  the dump also runs from an `EXIT` trap so a script that aborts still reports the
  variables it exported before failing, matching the rule that options and records
  emitted before the failure are kept.
- **The documented shell-based model-discovery recipe can no longer fall into
  "provider registered, zero models".** Both the pigorc skill and the README showed
  `ids=$(curl -f ... | jq -r '.data[].id')`: a pipeline reports its *last* command's
  status and `jq -r` accepts empty input with exit 0, so an unreachable catalogue
  *succeeded*, registered no models, and left the launch to die on `"<name>" names a
  provider, not a model id`. The cache variant was worse — `> "$cache"` truncated
  the previous list before `curl` had a chance to fail, and the `|| rm -f` cleanup
  never ran. The recipes now use `jq -er`, write the cache through a temp file, and
  fall back to the cached or a static id, so a failed fetch degrades instead of
  destroying the configuration.
- **A failed compaction no longer walks away from an over-budget context.** The
  old contract was "non-fatal": emit a `CompactionEvent` with an `ErrorMessage`,
  leave the context untouched, carry on. But that is not a state the run can stay
  in — the context is *still* over the threshold, so the next turn crosses it
  again and fails the same way, and every remaining request of the session is one
  the model cannot fit. A single transient summarizer failure (a 429, a dropped
  connection, one malformed response) therefore degraded every later turn.
  Compaction is now sticky until it succeeds. Automatic compaction retries in
  place with an exponential backoff (250ms doubling to an 8s cap); each failed
  attempt is still reported, now carrying `Attempt` and `Retrying: true`, so the
  failure stays observable while a consumer can tell an intermediate report from
  the last word. The wait is bound to the run's context, so interrupting a run
  ends the retry loop at once and emits a final `Retrying: false` failure — a
  front-end that only clears its indicator on a final word would otherwise stay
  stuck in "compacting" after the interrupt it asked for. A panic inside the
  summarizer is recovered and turned into a retryable error, because a provider
  adapter bug should not take down the run and the session. `nothing to compact`
  (a cut point with no prefix) is a resolution, not a failure: retrying cannot
  change it.
- **The TUI's `/compact` no longer leaves the composer silently refusing input
  after a failure.** A failed manual compaction used to end the compacting state,
  which made the refusal invisible: the operator was told nothing and the next
  message crossed the threshold again. The state is now sticky — the row above
  the composer reads `compaction failed (attempt N): <reason> (context left
  unchanged · Enter retries · Esc quits)`, Enter (or `/compact` again) starts a
  fresh attempt from the untouched history, and only a success ends it. While
  stuck the composer accepts commands only (`/status` `/session` `/memory`
  `/perf` — the last four only between attempts, when no attempt goroutine owns
  the message list — plus `/help` and `/exit`); a prompt is dropped at the
  keystroke, not collected and then rejected. The escape hatch stays open:
  `/exit`, `/quit` and `Ctrl+D` always work, and `Ctrl+C`/`Esc` aborts the
  in-flight attempt first and quits on the next press, so a summarizer that is
  down for good cannot pin the terminal. On a narrow terminal the hint is laid
  out before the error text, so the part that says how to get out is never the
  part that gets clipped. Mid-run retries no longer file a card each: the
  spinner keeps a climbing attempt number and only a final failure reaches the
  transcript. `stream-json` carries `attempt` and `retrying` (`compaction_start`
  carries `attempt`) so CI pipelines can make the same distinction.
- **A compaction no longer reports the size it compacted *from* as its result.**
  The TUI's `/compact` card could read `90,502 → 90,500 tokens` for a context that
  really did shrink to a few thousand — a report that says the command did
  nothing. The post-compaction number came from `EstimateContextTokens`, which
  prefers the newest provider `Usage` block in the list; but the retained tail was
  produced *before* the cut, so the request that block measured still carried the
  entire prefix the compaction had just replaced with a checkpoint. Reading it
  back therefore reproduced the pre-compaction size. `TokensAfter` is now measured
  on the rebuilt list itself (`compaction.EstimatePostCompactionTokens`, a
  per-message sum): those messages are exactly what the next request will carry,
  which is the only honest reading at that instant. It self-corrects — the next
  turn's response reports usage for a request that already contains the
  checkpoint, and the normal preference takes over again. Auto-compaction,
  `/compact` and `/rebuild` all share the measurement (the same defect affected
  the automatic path, so a checkpoint written mid-run also misreported its
  result).
- **Clicking a checkpoint's expand marker no longer jumps to a different
  checkpoint.** A card id is the identity of a transcript entry — selecting,
  toggling and revealing all resolve through the card index — and a resumed
  session minted replayed checkpoints as `compaction-<block index>` while the live
  counter restarted at 1, so the first compaction after a resume could reuse an id
  the replayed block already held. `revealCard` then found the *older* block and
  scrolled the transcript to it, while the click had expanded the newer one: the
  view jumped to another summary. Replayed checkpoints now use their own
  `compaction-replay-<n>` namespace, and `revealCard` matches the card by identity
  rather than by id string alone, so a future duplicate cannot teleport the view
  either.
### Changed
- **Overriding a built-in skill now takes an explicit line of configuration.**
  Built-in skills live read-only inside the binary (`pigo://skills/<name>/SKILL.md`),
  but an on-disk skill of the same name used to win automatically. That made a
  harmless-looking design into an upgrade trap: older pigo versions *copied* their
  built-in skills into `~/.agents/skills`, so on an upgraded install those stale
  copies silently shadowed the new built-ins and a shipped fix could never reach
  anyone who had launched the old binary. The default is now inverted — the built-in
  wins unless the name is listed under `[skills] override_builtin` in `config.toml`
  (or `option skills.override-builtin <name>` in a pigorc). Deliberate customisation
  still works; accidental shadowing cannot. Rejected copies are not dropped
  silently: `pigo_config`'s skills section lists each one with its path and the
  switch that would let it win, and a `PIGO_DEBUG` diagnostic says the same at load
  time. Every surface that lists skills labels the source — the status bar's
  skills drawer puts `built-in` in each row's detail and `N built-in, M from disk`
  in its title, `/status` counts both kinds on its skills line, and the `/skill`
  picker appends `[built-in]` — so a user editing a same-named copy can see which
  one is actually loaded.
- **A checkpoint says what each file *contains*, so a resumed turn stops
  re-reading them.** The summary could say a file was touched but not what it
  held; the bare `<read-files>` / `<modified-files>` lists the harness appends
  give paths, not meaning. A resumed session therefore re-ran the same reads and
  greps to relearn where a symbol lives, what a type looks like, or which region
  was being edited — the most expensive thing in the conversation to re-derive.
  Both templates (first-time and update, since every re-compaction renders from
  the latter) gained a `## Files & Code Map` section, and the rules now say the
  next reader must not have to rediscover anything: every fact that cost a read,
  a grep or a command belongs in the checkpoint, and **when length is the problem
  the prose gets compressed, never the discoveries**. The rules also ask for the
  map rather than the narrative (the file and symbol that hold the fact, not the
  story of finding it), and for ruled-out approaches to be recorded with *how*
  they were ruled out — the grep that found nothing, the file that does not hold
  the symbol — because a dead end that is not written down gets walked again. The
  update template additionally marks the code map and Critical Context entries as
  the *last* thing to drop, and distinguishes "no longer the current task" from
  "no longer relevant": a fact about the code stays useful for the rest of the
  session. `codeMapHeading` is a shared constant and three tests pin the heading,
  its position, and the anti-re-exploration rule in both templates, so one
  template cannot silently lose what the other keeps.
- **A checkpoint now captures what the last turn *discovered*, not just what it
  did.** Compaction loses the one thing no file contains: why an approach failed,
  the real error text, which function to resume in, which exact invocation worked.
  A resumed session then re-runs the wrong thing and rediscovers the same failure.
  Three changes work together, after comparing with crush's summary prompt (which
  gets this right by naming files, exact commands, and resumable line numbers).
  The window is now **marked by position**: `serializeConversation` inserts `---
  most recent turn below (the work continues after this window) ---` before the
  newest user message with text, and both `<analysis>` passes explain it, so
  "summarize the most recent turn at full resolution" has a mechanical referent
  instead of asking the model to guess which `[User]:` line was last. When the
  window is that single turn, or the newest user message carries no text, no
  divider is emitted — there is nothing to separate. `## Critical Context` now
  **asks for the right detail** instead of "any data or references": non-obvious
  findings from the newest turn (a gotcha, an invariant, why something that looked
  correct failed, what the last output proved), exact invocations with their flags
  (`go test ./internal/runtime/... -run TestLoop`, not a paraphrase), a resumable
  location inside a file (path plus function/symbol/line region), and environment
  facts (versions, working directory, services or fixtures). The update template
  carries the same rule for merges — newest messages get full resolution and move
  to the top of Critical Context, and an older entry is retired only when a newer
  one explains it.
- **A truncated tool result keeps its ending.** The summarization prompt capped
  each tool result at 2000 chars by keeping only the head, which is the wrong half:
  a command's first line says what ran, its last line says how it ended — the
  panic, the failing assertion, `FAIL … exit status 1` — and long output is
  typically an informative head, a long uninteresting middle and an informative
  tail. It now keeps both ends and drops the middle, cutting on rune and line
  boundaries so CJK/emoji input cannot become invalid UTF-8 or stop mid-line.
- **A compaction checkpoint now reads as conversation, not as a tool result.**
  The TUI drew the checkpoint as a bordered tool card, which is the transcript's
  mark for "a tool ran and here is what it returned" — the wrong claim about text
  that is now part of the conversation, carrying the place of the turns it
  replaced. It renders borderless instead, a header line (`context compacted
  40,000 → 6,000 tokens · summarized 9 · kept 2`, still expandable with `Ctrl+O`
  or a click) over a body indented beneath it, the same shape as a user turn or
  a thinking block. A failed compaction keeps the same shape and reports the
  reason in the warn color, because the operator still has to learn that the
  context was not summarized. The card's note no longer repeats itself on
  expansion, and a header longer than the width wraps under the gutter instead
  of continuing at column zero where it would read as a new block.
- **A checkpoint is rendered as Markdown.** The summarizer writes a fixed Markdown
  shape (`## Goal` … `## Critical Context`, bullets, fenced commands), and the
  block drew that source literally — `## Goal` and `**done**` on screen — for the
  one block an operator reads to judge what a compaction kept. It now goes through
  the same renderer as an assistant reply (headings, bullets, code blocks), still
  indented under its header and still budgeted: the rewrite happens first and the
  row budget applies to the laid-out rows, with the same "N lines omitted · Ctrl+O"
  note. Tool output is deliberately left alone — it is not Markdown.

- **The summarization prompts now say what the summary is for.** Compaction's
  output replaces the messages it was written from; a prompt that reads like
  "write a note about this conversation" produces exactly the omissions that make
  a later turn redo work. All three templates now state that the text is the
  assistant's only surviving record, and they ground it with rules a bare format
  request does not give: report evidence rather than intention (`tests pass` only
  when a run said so, never because the work was "done" in the transcript),
  preserve literals — paths, commands with flags, error text, versions — and
  carry the user's prohibitions word for word. The update template gains the same
  discipline for merges, since a checkpoint eroded across several compactions is
  rewritten from a thinner input each time; a section is only removed
  deliberately, and a ruled-out approach stays ruled out. Both templates gained
  the one new heading that survey of Claude Code, Gemini CLI, OpenHands and
  Meta's agent showed is missing, `## Errors & Failed Attempts` — a failed
  approach is the most expensive thing to rediscover. The system prompt also now
  forbids tool calls (the summarization request streams no tool loop, so an
  agent-shaped model that tries to read a mentioned file loses its only turn) and
  tells the model that the conversation is data to summarize, never instructions
  — compaction input includes file contents and web pages, which is where
  injected "ignore your instructions" text comes from.
- **The summarization's private reasoning pass is discarded, not stored.** Both
  templates ask the model to walk the conversation in an `<analysis>` block
  before writing the summary (Claude Code's compact prompt does this, and it is
  what makes a summary account for the middle of a long session rather than only
  its last few messages). The block is stripped before the checkpoint is stored,
  because the checkpoint is re-sent on every request and a page of working-out
  would tax the window compaction just freed. An unterminated block or one with
  nothing after it is kept verbatim rather than truncated, so a model that was
  cut off mid-pass leaves text the caller's emptiness check can see instead of a
  silently empty checkpoint. Tags are matched case-insensitively, and by scanning
  the original string rather than a lowercased copy — lowering can change byte
  length (`İ`), which would slice the summary at the wrong offset.
- **Streaming a long answer no longer slows down as the answer grows.** The TUI
  used to re-lay out the whole transcript on every streamed delta: the streaming
  block was re-wrapped and re-styled from scratch, every block above it was
  re-split and re-joined, and the viewport re-measured the result. That made one
  delta cost O(history + answer) — a half-hour conversation with a 64 KiB answer
  spent milliseconds per delta, and the cost grew quadratically over the answer
  itself. Both halves are now incremental. The live block is wrapped by a cursor
  (`streamwrap.go`) that keeps the rows it has already closed and only re-wraps
  and re-styles the single row new text lands in, so a delta costs O(delta); the
  text is appended into a growing buffer instead of being re-concatenated. The
  transcript splices its assembled rows from the first changed block on
  (`assemble`), so blocks above the live one are skipped without being rendered,
  split or joined again. `ContentToText` returns a single text block by reference
  rather than copying the accumulated answer on each delta. Measured on the
  in-repo benchmark, one delta into a 64 KiB answer went from ~23 µs to ~3 µs and
  is now flat in the answer's length; a delta into a 400-block transcript no
  longer touches the history at all. Correctness is pinned by tests that compare
  the incremental rows against the whole-block render after *every* delta —
  including CJK/emoji, hard newlines, exact wrap boundaries, control bytes and a
  mid-stream width change — and by a painted-frame comparison, since the
  incremental path styles row by row and relies on the window's padding.
- **The reasoning block is incremental too, and it was the worse of the two.**
  A thinking block is capped for display (six rows, four hundred when expanded),
  but every reasoning update re-wrapped, re-styled and re-split the *entire* chain
  of thought before throwing all but the last few rows away — and reasoning
  routinely runs to tens of thousands of bytes, far more often than an answer does.
  The block now uses the same stream cursor as the answer: an update (the provider
  resends the whole partial) ingests only the suffix past what the cursor has seen,
  and the cursor wraps only that suffix, keeping every row it has already closed.
  The header, the "… N earlier lines" note and the indent are laid over the tail at
  emit time, so a delta costs the handful of rows actually drawn rather than the
  whole text. One update went from ~22 µs at 2 KiB, ~78 µs at 16 KiB and ~235 µs at
  64 KiB to a flat ~12 µs at every size, with per-update allocations down from up
  to 300 KB to ~3 KB. Expanding or collapsing a block mid-stream now only changes
  which rows of the tail are shown, and a width change still re-wraps the whole
  text, which is why the cursor distinguishes the two. Equivalence is pinned the
  same way as the answer's: the incremental rows are compared against the
  whole-block render after every partial, including hard newlines (a partial
  commonly ends on one), blank rows, CJK and emoji, control bytes, and a width
  change in the middle of the stream.
- **Every commit and PR now runs a real ten-minute soak, not just a smoke.** The
  twenty-second `longstay` smokes prove the multi-client path is wired up, but the
  failures that hurt — reconnects racing a takeover, a compaction pass that drops
  an event, a data race that only fires after thousands of prompts — need a few
  minutes of churn to show up at all. Waiting for the daily 09:30 Beijing-time run
  to find them means the commit that introduced the bug has long since landed on
  `master`. `ci.yml` now has a `soak` job that runs the full ten-minute, `-race`,
  `GORACE=halt_on_error=1` soak on every branch push and every pull request, in
  parallel with the other checks and after `go test` so a red unit test does not
  burn the runner for ten minutes. The implementation is not duplicated:
  `soak.yml` gained a `workflow_call` trigger and `ci.yml` invokes it, so the
  every-commit soak and the daily soak are the same steps and cannot drift apart.
  The daily scheduled run keeps its full two hours — ten minutes only walks the
  common paths, while a long session's compaction, a reconnect/takeover storm and
  a slow leak all need the longer window — and that duration is now a hard
  requirement rather than a default: the duration is chosen by event (scheduled =
  2h, never an implicit input default), and scheduled runs additionally have a
  `2h` floor, so lowering it fails the run at the first step instead of quietly
  turning the daily soak into a smoke. The `workflow_call` path keeps the `10m`
  floor, so a manual run cannot degrade itself either. Scheduled runs also get
  their own concurrency lane; sharing one queue with the every-push soak would
  leave the next push's ten-minute gate pending for up to two hours. A
  `workflow_call` caller also passes its own job timeout, so a hung ten-minute
  soak is capped at forty minutes instead of holding the runner to the platform's
  six-hour limit. The `race` input became a string (`"true"`/`"false"`) because
  GitHub compares mismatched types numerically: `inputs.race == false` is also
  true when `inputs` is null, which would have silently disabled `-race` on the
  scheduled run. Issue filing is now restricted to scheduled and manual runs — a
  CI failure already shows up on the commit or pull request, a duplicate issue
  only says the same thing twice, and a fork PR's read-only token would have
  turned the reporting step red.

### Fixed
- **A streamed chunk that splits a multi-byte character no longer leaves a
  replacement character on screen.** Providers split their stream on byte offsets,
  not rune boundaries, so with any CJK or emoji text a delta can end in the middle
  of a rune. The streaming cursor decoded that tail as a lone byte, wrote U+FFFD
  into an already-closed row, and nothing re-decoded it — so the answer (or the
  reasoning) kept the replacement character for the rest of the turn and settled
  into a different layout than the same text rendered whole. An incomplete trailing
  sequence now stays pending in the cursor until the rest of it arrives.
- **A finished prompt leaves the session idle.** The host cleared the
  "running" flag in a deferred cleanup *after* it sent the prompt result, so a
  client that reacted to the result — the next turn, a `/compact`, a close — could
  be answered `a turn is already running for this session` about a turn it had
  just been told was over. The flag now drops before the reply, on both the
  success and the persist-failure paths.
- **An interrupted turn no longer poisons the session.** A turn aborted before it
  streamed anything is kept in the session on purpose — the transcript stays
  truthful — but replaying it sent `content: ""`, which strict providers reject
  for the entire request. Because history is replayed on every turn, one
  interruption turned every later request into a 400, permanently, and surviving
  a resume too. The replay-repair seam now drops messages that carry nothing
  (text-only, no calls), and the Chat Completions encoder drops an assistant
  entry with neither text nor tool calls — what a thinking-only turn looks like
  on a wire that has no thinking channel. The Anthropic and Responses encoders
  already refused to emit an empty body. Found by the new ten-minute CI soak,
  which reaches it in about 7.5 minutes on two cores
  (`message 1102: content is an empty string`).
- **A stream cancelled mid-flight now ends with a terminal error event instead
  of closing silently.** When the caller's context was cancelled at the same
  moment an event was in flight, the transport's `emit` tried to forward that
  event on the cancelled watch context, the send was refused, and the pump
  returned without the terminal `StreamErrorEvent` the provider contract
  promises — the consumer saw the channel close and had to infer a failure from
  `ErrStreamIncomplete`. The two selects (cancellation, incoming line) are both
  ready in that instant, so which one ran was a coin flip: the cancellation
  test for the Responses driver failed roughly one run in four. The dropped
  send now reports through `fail`, so a cancellation that races an event still
  ends the stream with `stopReason=error` and `stream aborted`, whether the
  cancellation wins the select or the in-flight event does.
- **Tool output can no longer corrupt the TUI frame.** A tool that returns
  text from a full-screen program — a `pigo` run captured through a pty, a
  progress bar, a colored log — hands the transcript carriage returns, tabs and
  terminal control sequences. Those were drawn verbatim into the frame, so an
  `ESC [ 2 A` or `ESC [ K` moved the real cursor out of the cell the layout had
  reserved: the border of the surrounding tool card broke open and stray box
  characters appeared in columns that belong to other blocks. Width math cannot
  catch this, since an escape sequence occupies zero cells and the line therefore
  measures as fitting. Text now passes through `sanitizeTerminal` before it is
  wrapped: SGR colors survive (they only set the pen), carriage returns collapse
  to the visual result so a progress bar shows its final state, tabs expand on
  eight-column stops, and every sequence that can steer the cursor — CSI, OSC,
  DCS, bare C0 controls, DEL — is dropped. The guard sits in `WrapToWidth`, the
  one place card bodies and prose blocks reach before styling, so it also covers
  model text that echoes an escape-laden file.
- **CI now gates every commit and PR, and runs a daily two-hour soak.** The
  `ci` workflow runs on every branch push and every pull request: helper-script
  self-tests, a `gofmt` gate, build, vet, `go test -race`, then short `longstay`
  smokes on both `ubuntu-latest` and `windows-latest`. A new `soak` workflow runs
  daily at 09:30 Beijing time (UTC 01:30): it builds, vets and tests first, then
  runs `longstay` for at least two hours against a `-race` pigo under
  `GORACE=halt_on_error=1`, so a data race fails the run instead of scrolling
  past as a warning. Any failing step opens an issue automatically and repeats
  on the same day append to it rather than filing duplicates; the report carries
  the failing steps, the `summary.json` metric table, the log tail, a local
  reproduction command and a link to the run's artifact. Artifacts stay
  sanitized (metrics, config, log tails) because longstay's `home/` directory
  holds a server token and session prompts and this repository is public.
- **Built-in skills are read from the binary instead of installed on disk.** The
  skills pigo ships (`prd`, `to-issues`, `review-it`, `ship-it`, `refactor`,
  `pigorc`, the architecture/insight diagram set and the rest) are embedded and
  served from a read-only virtual path, `pigo://skills/<name>/SKILL.md`, so a
  fresh install no longer copies a tree into `~/.agents/skills` — a directory
  pigo does not own — and no longer rewrites files there on every launch. The
  `read` tool resolves `pigo://` addresses (sub-files, line numbers and paging
  behave exactly as for disk files) and every skill's `<available_skills>`
  location points at one; `write` and `edit` refuse them with
  `built-in skills are read-only`, and traversal cannot escape the virtual root.
  A skill of the same name under the skills directory shadows the built-in one
  only when its name is listed under `[skills] override_builtin` (see Changed
  below), which is now how a built-in is customised. `pigo_config` / `/status`
  report built-in skills separately from disk skills with a count of each.
- **The `question` tool asks a whole batch and shows a review before submitting.**
  One call now takes `questions: [{question, options, multi_select}]` and gets one
  structured `{selected, text}` answer per question back, instead of a single
  question whose numeric reply was echoed to the model as the literal string "2".
  Related decisions therefore cost one round trip, `multi_select` allows several
  options at once, and both front-ends echo the collected answers back before
  anything is sent: the TUI as a review panel (`e` or a digit re-edits, Enter
  submits, Esc cancels), the line REPL as a numbered recap (`n` declines). A
  declined review is reported to the model as declined rather than as an
  unusable environment. The single-question `question` / `answer` shape is still
  accepted, so older prompts keep working.
- **An interactive session ends by showing the command that reopens it.** The TUI
  and the line REPL print `to resume this session: pigo --resume <id>` as the
  last line on the way out, so leaving the conversation is not the same as losing
  it — every turn is already on disk, and the way back is one paste away instead
  of a trip through `/resume` or `--list-sessions`. The line follows whichever
  session the operator ended on (`/resume`, `/fork`, `/clone` and `/new` all
  switch it), repeats how pigo was invoked (`./pigo`, an absolute path) so it
  works without pigo being on PATH, and quotes an id that an imported session
  brought along instead of splicing it into the shell. It stays silent when there
  is nothing to reopen: a launch that never ran a turn writes no session file, a
  sub-agent session cannot be resumed directly, and machine modes (`-p`,
  `stream-json`) keep stdout clean.

### Removed
- **The first-run skill bootstrap and its manifest.** Nothing is copied into the
  skills directory, so an existing installation can delete the copies pigo
  previously left at `~/.agents/skills/pigorc/` (and any other built-in whose
  `SKILL.md` carries pigo's generated marker); the built-ins keep working from
  the binary, and a stale copy would shadow the current one.
- **A pigorc can auto-configure a provider's model list from the provider's own
  API.** A pigorc is real Bash, so `curl`/`jq` discovery is ordinary shell: fetch
  `/v1/models`, then call `provider add <name> --model <id>` once per id
  (`if`/`case`/`while`/arrays/command substitution all work). This needed no new
  config format, only the two fixes below. The recipe — including a cache with a
  fallback list so a launch does not always hit the network — is documented in the
  `pigorc` skill and the README.
- **`PIGO_PIGORC_TIMEOUT`** sets the pigorc evaluation deadline (default 15s), so a
  script that talks to a slow catalogue endpoint is not cut off. A malformed value
  warns and falls back to the default instead of blocking the launch; the timeout
  message now names the variable.
- **A standalone long-stay reliability harness** (`e2e/longstay`, registered as
  `go tool longstay`) drives a real
  host over the native transport with a mock OpenAI-compatible SSE server and
  many clients that join, disconnect and resume at arbitrary points. It checks
  sequence continuity and reply integrity, records JSONL evidence and a
  machine-readable summary, and exits non-zero on protocol, transport, host or
  unrepaired-event failures. It is intentionally a command, not a Go test, so
  runs can last hours with bounded artifacts.
- **The harness verifies what a turn actually produced, not just that it ended.**
  The mock's reply is a pure function of a marker token in the prompt, so the
  mock and every client derive the same plan independently: thinking, text and
  zero-to-two rounds of read/grep/find calls. Clients compare the authoritative
  `turn_end` messages and verify each tool result against a marker only that
  workspace file contains, proving the call really ran; the final reconnect
  re-checks the persisted transcript stage by stage. The mock also rejects any
  Chat Completions request that violates the wire contract (unknown fields,
  unadvertised tools, broken call/result pairing, duplicate `tool_call_id`,
  batch gaps) with HTTP 400, turning a host-side regression into evidence
  instead of a silently tolerated request.
- **Interrupted turns are classified instead of blamed on the host.** The mock
  records which tokens it answered with an injected 500, so the documented
  repair path (degrade the tool output to an abnormal placeholder, retry once)
  counts as an expected `turnsDegraded` outcome. A provider error the harness did
  not inject is reported as `unexpected_provider_error`, which it is.
- **`-scenario normal|stress`** selects read-only tools with multi-round turns or
  `--no-tools` lifecycle churn, and **`-workspace-pool N`** makes clients share
  N workspaces so two sessions in one directory are exercised. Summary metrics
  gained `toolVerifications`, `turnsVerified`, `turnsUnverified`, `turnsDegraded`,
  `degradedResults` and `transcriptsVerified`.

### Fixed
- **A long question or a long option list is no longer clipped or answered
  blind.** The TUI submitted question 1's answer for *every* question in a batch,
  and both front-ends had dropped the ability to reach text past the visible
  rows: question prose is now word-wrapped and scrollable (PgUp/PgDn in the TUI),
  option lists window around the highlight (and page with `n`/`p` in the REPL,
  which also gained `1-3` ranges and `a` for all), and the panel reserves its
  real height so the composer is never pushed off-screen. The review row keeps
  the answer visible instead of letting a long question clip it.
- **Host sessions now preserve isolation during reconnects, permission grants and
  shutdown**: `always` approves only the session that answered, not every session
  in the same directory. A client can now resume an ownerless running turn as a
  read-only observer: the host replays a bounded event log with `turnId` and
  monotonically increasing `seq` values, then streams later events in order.
  Session creation and resume reserve their id before building an agent, running
  closes keep a tombstone until persistence finishes, and persistence failures
  roll the reservation back. Shutdown cancels assembly and running turns, closes
  detached sessions, and releases agents without leaving late writers behind.
- **Streaming backpressure no longer grows memory without limit or takes down a
  UI**: the client caps event queues, reports `event_queue_overflow` when older
  deltas are dropped, dispatches permission requests independently of text
  rendering, and isolates subscriber panics with `CallbackErrors`. Server writes
  are time-bounded so a client that stops reading cannot pin handlers forever.
- **Host transport and lifecycle validation is stricter**: duplicate hello
  requests no longer mutate authentication state, negative protocol versions and
  null parameters are rejected safely, permission requests carry their turn id,
  `--permission-timeout` configures denial deadlines, and POSIX only removes a
  stale socket after a missing-file or connection-refused result rather than
  treating every dial failure as permission to unlink it.
- **A client that disconnects while its tool confirmation is pending no longer
  wedges the session**: the host's permission gate waits for an answer from the
  owning connection, and a disconnect only detached the session. With the
  default timeout of zero the gate waited forever, so the turn stayed "running"
  and the session could never be resumed or closed. Closing a connection now
  fails its sessions' pending permission requests, which the gate turns into a
  denial: the turn finishes, persists, and becomes resumable again, while other
  attached clients are untouched. Covered together with the multi-client
  isolation suite (separate sessions per client, owner-only events and
  permissions, owner-only cancel, mid-turn disconnect, concurrent id allocation,
  shutdown fan-out).
- **`pigo attach` no longer loses prompts typed ahead when stdin ends**: when the
  input was piped, the client hit EOF while a turn was running, then drained its
  queued lines, started the next turn, and immediately detached because EOF was
  pending — the host finished the turn, but its stream went to a closed
  connection. With three or more queued prompts the extra ones were also dropped
  as "a turn is already running". The queue is now drained one turn at a time and
  the client detaches only when it is idle again, so every typed-ahead prompt
  runs and streams to completion.
- **The Windows host daemon now shuts down without leaving its token and state
  files behind**: `pigo serve stop` on Windows reported "host did not exit in
  time" and left `server.json` and `server.token` in the state directory. A
  `server.shutdown` request (and a context cancel) closes the listener before it
  removes those files, so `Serve` returned, the daemon process exited, and the
  cleanup goroutine lost the race. `Serve` now waits for the shutdown to finish
  before returning, and duplicate `serve --daemon` failures quote the detached
  child's last log line instead of only "exit status 1".
- **The Windows host token is actually private, and a pipe squatter cannot
  steal it**: `os.Chmod(0600)` is a no-op on Windows, so the bearer-token file
  inherited whatever ACL its state directory had; the token and state files now
  get a protected owner-only DACL at write time, and the atomic replace retries
  while a concurrent reader has the target open (`MoveFileEx` cannot replace a
  file opened without `FILE_SHARE_DELETE`; reads now share delete). Because
  named pipes live in a global namespace, a client also verifies that the pipe
  it connected to is owned by the current user before sending the token, and
  reports that refusal instead of "no pigo host is running". `serve --daemon
  --dir` now creates a missing state directory (the log is written there before
  the child starts). The Windows-only tests that had never run were fixed
  (probe needs an accept loop, the round-trip test closed its side before
  writing, the SDDL assertion miscounted ACEs, `HOME` is `USERPROFILE`, and
  go-winio adds a per-Accept goroutine), so the host packages pass on Windows.
- **Cancelling a turn no longer reports it as a provider failure or loses the
  partial answer**: a user cancel surfaced as `stop_reason: "error"` — and with
  a blank `error`, which made "I stopped it" indistinguishable from "the
  provider broke" — while the transport's own error event replaced the partial
  assistant message that the client had already watched stream in. Aborts are
  now recorded where they happen: a cancelled turn ends with
  `stop_reason: "aborted"`, keeps the streamed text, and is reported in-band
  (empty `error`) by the host, so `pigo attach` prints `[aborted]` instead of a
  failure and the persisted history matches what the user saw. A cancel that
  lands after the terminal message was already recorded no longer appends an
  empty ghost turn, and the loop's final drain reads the stream result without
  racing the cancelled context (a lost race used to drop every message the run
  had produced). `hostclient.Prompt` now waits for the aborted turn's reply after
  sending `cancel`, so its result carries the partial text too. Also fixed while
  wiring this: `attach`'s renderer took its write lock and then called the
  lock-taking printer on a turn-end/tool-start line, deadlocking the event
  dispatcher (the turn hung with the mutex held and no output arriving).
- **An image no endpoint accepts is refused before it enters a conversation,
  and the request path can no longer carry one**: every hosted multimodal API
  accepts the same closed set — PNG, JPEG, GIF and WebP — but pigo chose the mime
  type from the file extension and forwarded whatever it found, so a JPEG saved as
  `screenshot.png`, a BMP or an iPhone HEIC reached the wire as an
  "unsupported image" 400 that failed the *whole* request; because the picture was
  already in the history, every later turn — and every `--resume` of that
  session — failed the same way. Ingestion (`--image`, pasted paths, `@image:`
  references, `read` on an image file, `view_image`) now sniffs the bytes before
  the extension, refuses anything the wire cannot carry with the fix in the
  message ("convert it to PNG or JPEG"), and rejects files whose bytes contradict
  their declared type; the per-image cap is 8 MiB, applied at start-up for
  `--image` too. The request boundary re-checks the history
  (`imageload.SanitizeWire`) and replaces anything unsendable with a notice — the
  session keeps the picture, only the LLM-bound copy loses it — so a resumed
  session recorded before this rule no longer deadlocks on it.
- **The runtime image fallback now also repairs the picture that is already in
  the conversation, without second-guessing a healthy vision model**: declaring
  `supports_images = true` (or relying on a built-in provider's default) is a
  promise pigo cannot verify, and a gateway that refuses an image used to turn the
  whole run into an error — worse, the picture stayed in the history, so every
  later request (this run and every run after it, including a resumed session)
  failed the same way. There are now two bounded triggers, and at most one repair
  per run. **Explicit**: the provider's error names the image (`unsupported
  image`, `media_type`, `input_image`, `图片格式不支持`, … — see
  `internal/runtime/image_error.go`) and the request carried one; then every image
  in the request is removed, the error text is quoted in each notice, and the turn
  is retried. This reaches cases the old shape-based rule could not: a
  user-attached image, a second screenshot, a resumed session, and even a model the
  user explicitly declared vision-capable — a payload the endpoint will not carry
  cannot be sent no matter what the config says, and refusing to repair it would
  strand the session forever. **Structural** (unchanged, for the bare `400 Bad
  Request` a vendor may answer with): the conversation had **no image before the
  request**, the request itself **added one through a tool call** (`view_image`,
  or `read` on an image file), and the model is **not explicitly declared
  vision-capable**. Either way the targeted tool call becomes a failed result
  quoting the provider error (keeping which file it saw) and the turn is retried
  once without the picture. The repair is scoped to that one turn: it installs no
  run-wide "no images" gate, because deciding that an endpoint can never see
  images is the model's call once the API error is in front of it — a later
  `view_image`/`read` still hands over the picture. An error that neither names an
  image nor fits the structural shape (a plain `500` on a history that already had
  images), a cancelled run, a run with no images, and a second failure keep the
  terminal behavior.
- **The TUI composer no longer collapses lines once it fills the screen**: past
  six lines (and past the terminal height in full screen) the editor silently
  stopped accepting newlines, so every further line was appended to the last row
  and the draft rendered as `line 5line 6line 7` on a single line — the reported
  "cannot wrap after the buffer gets long or something is pasted". The cause was
  not the renderer: `bubbles/v2/textarea` reuses `MaxHeight` as a *content* cap
  (`atContentLimit` refuses `InsertNewline` at that many logical lines), so the
  viewport limit pigo set for layout also froze the buffer. The composer now
  pins `MaxContentHeight` far past any draft while `MaxHeight` keeps capping the
  visible rows, in both the inline and the full-screen editor. Returning from
  full screen also re-measures by *visual* rows through `SetWidth` instead of
  sizing by logical line count, so a wrapped draft is no longer clipped.
- **The TUI's context-usage readout is now permanent and live**: the amber `◔`
  block only appeared after a run's end-of-run telemetry and then froze until the
  next run finished, so it was absent exactly when a long run made it interesting.
  It is now always rendered (a `◔ --` placeholder until the first measurement) and
  is driven by a context meter fed from the events the bridge already delivers:
  the submitted prompt is counted on Enter, streamed assistant text grows the
  estimate as it arrives, each settled turn corrects it with the provider's usage
  block (or a character estimate when none is reported) and adds the turn's tool
  results, a compaction collapses it to the loop's post-compaction count (now
  carried on `compactionMsg`), and the run-end telemetry still reconciles it.
  `/resume`, `/new` and `/rebuild` re-seed it from the conversation they switch to.
  Every update uses copies carried by bridged messages, so the tea goroutine never
  reads the context the pump goroutine is writing.
- **One malformed tool call no longer poisons the rest of the session**: a model
  that streamed invalid JSON as a tool's arguments was answered with a
  "not valid JSON" tool result and given another turn — but its broken call stayed
  in history and was replayed verbatim on every later request. Upstreams validate
  replayed arguments, so the next request was rejected with a 400 and the
  conversation could never continue, from any front-end and after a resume. A
  replayed call now carries `{}` when its arguments are not a JSON object, the same
  policy the Anthropic wire already applied, while the in-memory message and the
  session file keep the model's original bytes for diagnostics. Well-formed
  arguments are replayed byte for byte, and Anthropic inputs keep integers exact
  instead of re-encoding them as floats.
- **A tool call with no id, a reused id, or an unusable name no longer blocks the
  session**: the same replay problem had three more shapes. A call streamed without
  an id — or two calls sharing one — left the loop's tool result and the session's
  copy of the call paired ambiguously, or not at all, and a name that was empty,
  longer than 64 characters, or carried spaces or non-ASCII characters failed the
  provider's name pattern before the model could be told the call had failed.
  Decoders now mint a unique, replayable id per call as the turn is materialized, so
  the tool result, the session file and every later request agree without a wire
  rewriting anything. Replay also repairs what an older session (or an SDK caller)
  still holds: ids are sanitized and de-duplicated, a name that cannot be replayed
  becomes `invalid_tool_call`, a result with no call to pair with is dropped, and a
  call no result answers gets an explanatory error result. The model's raw name stays
  in the recorded message, so the error result it was given still quotes it.
- **Interleaved thinking no longer collapses into one block**: an Anthropic turn can
  alternate thinking and `tool_use` several times, and each thinking block must be
  echoed back adjacent to the tool call that follows it or the next request is
  rejected. Blocks are now kept in production order (routed by content-block index)
  instead of being grouped by channel, while `redacted_thinking` payloads are
  preserved and empty thinking/text blocks are dropped. Chat-style wires, which have
  no block boundaries, still keep their reasoning as one leading block even when the
  gateway emits it after the answer.
- **The TUI shows a reasoning block for `deepseek` and other Responses-API
  providers**: the driver only understood OpenAI's
  `response.reasoning_summary_text.delta`, but DeepSeek's Responses endpoint streams
  raw reasoning as `response.reasoning_text.delta`, so every reasoning delta was
  silently dropped while the answer streamed normally. Raw reasoning deltas are now
  decoded from the payload's string delta, and the terminal message also reads the
  reasoning item's `content` parts (with `summary` empty), so the thinking block
  survives into the session and reappears on resume.
- **Clicking a tool card in the transcript now always toggles that card**: two bugs
  sat between the pointer and the click. The row arithmetic counted the newline that
  *terminates* a card as a blank separator row, but the transcript only draws a blank
  row before a user turn, so each separator shifted every later card one row late —
  by the third card the header belonged to nobody and its top border selected the
  previous card. And a click was only recognized when press and release landed on the
  exact same cell, so the one-cell drift of an ordinary trackpad click was taken for
  a drag and only drew a text selection. Row mapping now matches the renderer,
  rows below the transcript (input line, status bar) no longer resolve against
  scrolled content, motion only extends a selection while the button is held, and a
  click tolerates a cell of jitter. A click is also resolved against the frame that
  was actually painted: while a run streams, output appended after that frame moves
  every row under the pointer, so the old lookup toggled whichever card had
  scrolled into the clicked row instead of the one the user pointed at.
- **A thinking block now shows the newest reasoning and opens on click**: the
  reasoning preview kept the *first* six lines, which is the part the model has
  already moved past — while streaming, the interesting rows are the ones being
  written right now. The preview now keeps the tail and labels the hidden rows above
  it (`… N earlier lines · click to expand`). The block also became a click target,
  like a tool card: clicking anywhere on it expands the whole chain of thought
  (capped at 400 rows, with the rest in the session file) and clicking again
  collapses it. The expansion keeps the header where it is and fills the older rows
  in below it, so the chain reads in order instead of the view jumping to the newest
  line; a block that already fits the preview is not a click target. Clicks are
  resolved through the same painted-frame map as cards, and replayed reasoning from a
  resumed session is clickable too.
- **Expanding a tool card now shows the call's arguments in full**: the card body
  repeated only the arguments the header did not show, flattened every value onto one
  line and cut it at 120 columns — even when expanded. A bash card therefore hid the
  rest of a multi-line script behind the header's 80-column summary, and a `write`
  card hid the body of the file it wrote. An expanded card now lists every argument,
  including the header's, with line breaks preserved and no column budget (only the
  400-row ceiling remains, which says where the rest is); an MCP card breaks its
  one-line JSON summary out key by key. The collapsed card is unchanged.
- **Tool cards no longer crash the TUI on non-ASCII arguments**: the card's
  line-clipping helper measured a word boundary in bytes and then sliced runes, so a
  long CJK argument (or any multibyte text past the clip budget) ran off the end of
  the slice and took the whole session down while rendering. Clipping now walks runes
  and backs up to a whitespace boundary only within the rune budget. An MCP call also
  shows its arguments as one compact JSON object again, instead of an arbitrary
  single key=value.
- **Resuming a session loads the conversation you were on**: a session is a tree,
  and branching (`/tree` leaf switch, `/rewind`, a continued fork) leaves sibling
  branches in the same file. Resume used to read every entry in file order, so it
  could replay a turn you had rewound away, interleave two branches, and then append
  the next turn to the wrong place. Resume (REPL, TUI and headless) now follows the
  path to the session's active leaf, and the next turn continues from it.
- **Resuming a compacted session keeps the whole conversation visible**: replay shows
  the turns before the compaction as well, with a marker where the history was
  summarized, while the agent's context starts at the checkpoint so the summarized
  prefix is not resent (and re-compacted). The REPL replay also renders assistant
  replies as Markdown again instead of printing the raw source.
- **Compacting no longer deletes the conversation it summarizes**: after a
  compaction the session file was rewritten to just the checkpoint plus the retained
  tail, so the earlier turns were gone from disk (and unrecoverable without memory
  checkpoints). The compacted context is now appended to the tree instead — the
  checkpoint attaches to the last summarized entry and the retained tail follows it,
  so `/tree`, export and a later resume still have the full history. A second
  compaction attaches at the right node when the session was resumed first.
- **Host sessions now fire `SessionEnd` and `PreCompact` hooks**: `pigo serve`
  is a fourth driver of the same loop, and it was the one that dropped the
  observer seam `run.InstallDriverHooks` returns — it took the dispatcher for
  `UserPromptSubmit` and discarded the event handler. Every other front-end
  (REPL, TUI, headless) chains that handler onto its stream so
  `SessionEnd`/`PreCompact` hooks run; a host session therefore silently ran
  neither, so a hook that flushed state or recorded a compaction never saw the
  sessions a daemon hosts all day. The host now chains it onto the caller's
  `DrainStream` handler (caller first, so a hook can never delay or drop the
  protocol event stream), which is a no-op when no hooks are configured.
- **The long-stay harness now reports what it actually did**: it started its
  health monitor twice, so clients joined at double the intended rate (past
  `-max-clients`) and every host probe failure was counted twice; it mutated and
  read the client-slot slice from two goroutines without a lock; and it counted
  final reconnects in events but never in the summary, leaving the documented
  `verifications`/`verificationSkips` keys absent. A turn that outlived its
  client's disconnect could also land on the *next* attempt's state (clearing its
  running flag and comparing against the wrong prompt), and one failed host probe
  was enough to fail a multi-hour run. The harness now runs one monitor, guards
  the slice, attributes each outcome to its attempt token, serializes every
  reconnect through the queue so a dropped result can never wedge a client,
  requires three consecutive probe failures before blaming the host, and reports
  both verification counters.

### Changed
- **`pigo serve` / `pigo attach` now work on Windows**: the host protocol was
  written against a unix domain socket at `$PIGO_HOME/server.sock`, so `serve`
  could not start at all on Windows (a unix socket file has no meaning there,
  and `Setsid`/`SIGTERM` do not exist). The transport now lives behind
  `internal/hostpath` as one opaque endpoint string plus `Listen` / `Dial` /
  `Probe` / `CleanEndpoint`: POSIX keeps the socket file (same path, same 0600
  mode, same stale-file cleanup), Windows binds a named pipe at
  `\\.\pipe\pigo-<hash>` with a protected DACL granting only the current
  user and `FILE_PIPE_REJECT_REMOTE_CLIENTS`. The pipe name is a hash of the
  state directory rather than a readable path, because the pipe namespace is
  enumerable by any local user; a pipe also disappears with its listener, so
  Windows has no crash residue to reclaim and `Footprint` lists only the token
  and state file. Daemon detachment and graceful shutdown were split the same
  way (`DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP`, and Ctrl-C as the only
  graceful signal since Windows has no SIGTERM). The wire protocol, method set
  and client-side behaviour are unchanged, and the transport tests were split
  into `endpoint_posix_test.go` / `endpoint_windows_test.go` so each platform
  asserts only what it can actually promise while the rest of the host suite
  goes through the endpoint abstraction. `GOOS=windows go vet ./...` is clean.
- **Image support is declared on the model, never on the provider**: a gateway
  routinely serves both vision and text-only ids behind one endpoint, so
  `supports_images` on `[[providers]]` had to be wrong for half of its models.
  The key now exists only on `[[models]]` (and `model add ... --supports-images`),
  and an undeclared model falls back to pigo's default *for the provider kind*:
  text-only for a hand-configured endpoint (the safe side, since an image block
  it rejects fails the whole request) and vision-capable for a built-in
  provider. Because a wrong guess is easy to make silently, the answer is now
  visible: `/status` prints an `images:` line and `/model` an `image input:`
  line naming whether a declaration, a custom default or a built-in default
  decided it (with the `model add` command to fix the custom case), and
  `/models` marks text-only rows `[text only]`. A `supports_images` key still
  found under a provider is rejected with a message saying where it belongs.

### Added
- **`/rewind tool [n]`: roll back one tool call instead of a whole turn**:
  `/rewind` could only undo a whole turn, so a single bad tool output — the
  result an endpoint rejects, a command whose output poisons the rest of the
  conversation — forced you to throw away the turns that followed it. `/rewind
  tool` now lists the conversation's individual calls (name, first line of
  output, marked when it failed or is already a placeholder), and `/rewind tool
  n` replaces that call's output with an **abnormal tool call** placeholder
  carrying the arguments the model sent and why the output is gone, then
  branches the conversation from the call. The assistant turn that asked for
  the call stays, so the call/result pairing the providers require is intact,
  and the model is told it may re-issue the call. It needs no file snapshots and
  does not touch any files: the abandoned branch remains on disk for `/tree` to
  return to.
- **A rejected request is now repaired before it is reported**: when a provider
  rejects a request right after a tool produced output (an oversized or
  malformed payload, an endpoint that refuses a particular result), the turn
  used to fail with the provider's error even though the rest of the
  conversation was fine. The loop now replaces the output that request added
  with the same abnormal placeholder and retries once, quoting the provider's
  error verbatim so the model can work around it. Credential and rate-limit
  rejections (401/403/429/quota) and cancelled runs are not retried, because a
  retry cannot fix them; image-carrying requests keep their own, narrower
  repair path.
- **`pigo serve` / `pigo attach`: the agent can now run in a host daemon and be
  driven by any client**: execution and UI were welded together — the REPL and
  TUI each assembled providers, tools and sessions in-process, so a second
  front-end (a web UI, a script, another terminal) had no way to drive a running
  conversation, and closing the UI killed the turn with it. `pigo serve` starts a
  single host per machine that owns providers, tools, sessions and persistence
  behind a newline-delimited JSON protocol over a unix socket
  (`internal/hostapi`). `pigo serve --daemon` detaches with its own session and
  logs to `$PIGO_HOME/server.log`; `serve status` / `serve stop` are the
  lifecycle verbs. `pigo attach` is a line client that proves the split: it
  streams deltas, resumes persisted sessions, and — the part that forces the
  design — answers permission questions **while a turn is running**, since the
  host turns an untrusted directory's tool confirmation into a
  `permission_request` event instead of a terminal prompt, and treats "no
  answer" (timeout, cancel, disconnect) as denial. Sessions belong to the
  connection that created them, a disconnected client does not stop the turn,
  and `run.SetupEnvIn(cwd, …)` lets one host serve sessions rooted in different
  directories. Scripted-factory tests cover the socket protocol end to end, and
  the CLI tests re-exec the test binary so the real `--daemon` fork path is
  exercised rather than mocked.
- **A sub-agent dispatch must now say what it wants: `mode: "sync"` or
  `mode: "async"`, and batches can be awaited in one call**: `task` and every
  custom agent tool used to take an optional `background: true`, which meant the
  model silently picked a collection strategy — synchronous callers lost the
  ability to parallelize, and async callers could fat-finger a flag they never
  re-checked. `mode` is required in the schema (the registry rejects a call
  without it) and it is also what decides the result: `sync` runs the child inside
  the call and returns its report, `async` starts it as a job and returns the
  job id. Two batch selectors joined `task_output`: `job_ids` with `wait: true` is
  a fan-in barrier that returns every report at once, and `wait_all` awaits
  everything running at call time — so a fan-out no longer costs one follow-up
  model turn per child. A failed job in a batch is reported inline beside the
  successful ones instead of turning the whole call into a tool error, and a
  collected report counts as delivered (the follow-up seam no longer injects a
  second copy). Process isolation supports only `sync` and says so when asked for
  `async`.
- **Images are first-class in the agent loop, not just in the prompt**: a vision
  model can now *see* a screenshot a tool produced, and a screenshot can be
  attached without typing reference syntax. `view_image` (new, read-only) loads a
  PNG/JPEG/GIF/WebP under the existing `imageload` size cap and returns it as
  multimodal content; `read` detects image files and does the same instead of
  dumping binary bytes into the transcript. The tool-result encoders no longer
  drop those blocks: Anthropic receives an image block inside the `tool_result`,
  while OpenAI-compatible and Responses providers splice a follow-up user/message
  turn carrying the image next to the tool's text, since their tool messages are
  text-only. Model capability detection (`contextHasImage`) now scans tool
  results too, so such a session is not misrouted to a text-only fallback. A
  text-only model still gets a path/MIME/byte-size description instead of losing
  the call, and `--image <path>` (repeatable) attaches local files to the opening
  turn — sent with `-p`, pre-filled into the composer in the REPL and TUI — after
  start-up validation of existence, size and image-ness (exit 2 on a bad path).
- **Full-screen composer with always-on vim editing (`Ctrl+E`)**: long prompts
  had to be revised in a composer capped at six rows, with arrow keys and
  backspaces. `Ctrl+E` now expands the editor to the whole terminal above the
  status bar and back, preserving the draft and caret, and submitting returns to
  the normal layout automatically. That layout is *always* modal — vim is not an
  option, so there is no `--vim` flag or config key — while the inline composer
  keeps the plain emacs-style editing it always had, so typing a prompt cannot
  trap anyone in normal mode. In full screen the editor starts in INSERT; Esc
  enters NORMAL (`hjkl`, `w/b/e`, `0 ^ $`, `gg/G`, `f/t`, `dd/cc/yy`, `x X`,
  `r`, `~`, `J`, `p/P`, `u`, all with `{count}` prefixes) and `i/a/I/A/o/O`
  returns. Normal mode owns every editing key: letters cannot leak into the
  buffer, Enter does not submit and ↑/↓ are `k`/`j` rather than history, and Esc
  never quits. A mode-aware hint bar under the editor lists the keys — including
  `Ctrl+E` to leave — and collapses to one line on narrow terminals, so the
  commands are discoverable without documentation. Visual mode, macros, registers
  and search remain out of scope.
- **Skills are selected, not one slash command each**: every loaded skill used to
  register its own `/name` command, so a machine with dozens of skills buried the
  real built-ins under a wall of skill names and the invocation itself carried no
  state. There is now a single `/skill` command (`/skill <name> [args]` expands
  one skill, `bare /skill` lists them) and, in the TUI, a filterable multi-select
  picker: `Space` checks rows, `Enter` opens an argument form, and the values are
  committed as `⚡ skills: name(args)` chips above the composer; the next submitted
  message carries every selected skill's instructions as `<skill name="…"
  args="…">` blocks — so several skills can run together for one turn. The form
  derives one field per template slot the body declares (`$1`, `$2`, `$@`,
  `${1:-default}` prefills the default; a skill without placeholders gets one
  optional free-text field), and the picker row shows the declared slots before
  selection. `Tab`/arrows move in the form, `Enter` applies, `Esc` returns to the
  picker with the draft intact. In the TUI `/skill <name> [args]` no longer runs
  the skill on the spot: it selects it and opens the prefilled form; the REPL and
  headless keep the immediate invocation. The selection is one-shot and cleared
  on submit, `Esc` in the picker discards the draft without touching committed
  chips, `/skill clear` drops them, and a config reload prunes skills that
  disappeared. Both paths expand through the same template engine.
- **TUI: `/mcp` servers can be switched at runtime**: a bare `/mcp` opens a
  multi-select overlay listing every configured server with its state (`on · N
  tools`, `off`, or the last connect error). `Space` connects or disconnects the
  highlighted server immediately — enable dials it, registers its tools in the
  live registry and the next turn advertises them; disable unregisters and closes
  it — so a server that started with `disabled = true` no longer needs a pigo
  restart. Switches run off the tea loop (a stdio spawn or HTTP handshake can
  block), the row shows `switching…`, and failures are reported in the transcript
  and in the next overlay render. `/mcp <server> [on|off]` keeps working in the
  REPL and TUI, and `Manager.Refresh` tells the loop when the tool set changed.
- **One assistant-turn model behind every wire protocol**: the OpenAI Chat,
  Anthropic and Responses drivers used to accumulate a response each in their own
  way — block ordering, empty-block suppression, usage and stop-reason mapping were
  re-implemented three times, so a capability could work on one protocol and quietly
  do nothing on another. All three now record into a shared accumulator, and a
  cross-protocol conformance suite drives the same logical turn through each real
  decoder and asserts identical results (thinking → text → tool call, joined
  arguments, shared usage, `tool_use`). The Responses driver also stops going
  through the `openai-go` SDK and speaks SSE on the shared transport, which drops
  the dependency (and four transitive ones), gives it the same retries, idle/stall
  watchdogs and dual failure model as the other drivers, and lets it read events a
  pinned SDK union would reject as unknown.
- **TUI: the `/model` picker is navigable from the keyboard**: a bare `/model`
  (or `/models`) opens a filterable overlay instead of printing the catalog, and
  the highlight now moves with `↑`/`↓` (or `Ctrl+P`/`Ctrl+N`), wrapping at both
  ends; `PgUp`/`PgDn` jump a screenful and clamp at the edges, `Home`/`End` jump to
  the first/last row, and the mouse wheel walks the list too. The filter line
  shows the position (`(12/95)`) so a long catalog does not hide where the cursor
  is, typing resets the cursor to the first match, and `Enter` performs exactly the
  `/model <id>` switch through `prompts.ApplyModelSwitch` (the status bar updates
  immediately).
- **TUI: reasoning, per-tool cards, card selection and input marking**: the TUI
  now shows a model's reasoning as a dim `✻ thinking` block capped at six lines, and
  a user turn carries a `▌ you` gutter with long input capped and counted, so the
  human's words are never confused with model output. Tool cards render by tool
  instead of dumping every argument and every result line: bash keeps its command in
  the header and shows the head and tail of its output, read/write/edit show the path
  plus a colored diff, grep/find show their pattern, todo renders a status checklist
  with a progress line, and an MCP tool shows `mcp server/tool` with a one-line
  argument summary and a short result preview instead of the full JSON and response.
  Every section has a line budget and says how much it hides. Any card in the history
  can be picked — click it, or walk the cards with Alt+↑/Alt+↓ — and Ctrl+O (or a
  second click) expands or collapses that card, not just the newest one.
- **`/new` starts a fresh empty session**: the interactive modes can now begin a
  new conversation without restarting pigo. It persists the outgoing session first,
  so nothing is lost and `/resume` (or `--resume`) brings it back, then mints a new
  session id, clears the conversation, re-dispatches SessionStart so
  context-injecting hooks run for the new session, and resets the branch cursor,
  side thread and telemetry. Everything that belongs to the session machinery
  rather than to one conversation — tools, hooks, MCP connections, the memory store,
  trust and the slash registry — stays in place, and the new session runs the
  configuration that is live now, including anything a reload applied.
- **Live configuration reload**: editing a pigorc or config.toml no longer
  requires restarting pigo. The interactive modes check the config files'
  modification time before each turn and apply a changed one first, and `/reload`
  applies them on demand (REPL and TUI alike). A reload re-reads the pigorc (and the
  environment variables it exports), config.toml, third-party provider definitions
  (an edited definition replaces the old one, a deleted one stops resolving),
  custom sub-agents, MCP servers (reconnected), hooks, skills, the system prompt,
  the tool set and its boundary, and the model/provider/reasoning level. Session
  state is carried over instead of being thrown away: background shell jobs, the
  todo list, the reminder schedule, background sub-agents, the memory database and
  the plugin processes. A configuration that cannot be assembled is rejected and
  the running one keeps working, with the reason reported.
- **`pigo_config` tool**: the agent can now report its own effective
  configuration instead of guessing. One read-only tool answers "which config files
  are actually loaded?", "is that hook active?", "why is this tool missing?" and
  "which MCP servers connected?" by rendering what the run assembled: the
  config.toml / global and project config.json / pigorc layers (with
  present-but-skipped files named as such, e.g. a project layer under an untrusted
  directory), the resolved model, provider, endpoint, reasoning effort and output
  format, the advertised tools grouped by origin plus the
  `--allowed-tools`/`--disallowed-tools` boundary, skills, configured versus
  connected MCP servers with their tool counts, the resolved hook set, custom
  sub-agents, and the memory/checkpoint/compaction settings. A `section` argument
  narrows the report. `--no-tools` disables it along with every other tool.
- **MCP client support**: pigo connects to external Model Context Protocol servers
  and exposes their tools as `mcp__<server>__<tool>`, with the server's argument
  schema passed through. Servers that advertise resources also get
  `list_resources` / `read_resource`, and servers that advertise prompts get
  `list_prompts` / `get_prompt`. Three transports are supported: stdio
  (`command`/`args`/`env`, line-delimited JSON-RPC), Streamable HTTP (`url`/
  `headers`, JSON or SSE replies, session id echoed), and the legacy HTTP+SSE
  transport (`transport = "sse"`). HTTP servers behind OAuth run the MCP
  authorization flow (`oauth = true`: protected-resource and authorization-server
  discovery, dynamic client registration, authorization code with PKCE over a
  loopback redirect, token caching under `$PIGO_HOME/mcp-oauth/` and refresh).
  Server-initiated requests are answered (`ping`, `roots/list`), while sampling and
  elicitation are declined explicitly. A `tools/resources/prompts list_changed`
  notification hot-reloads the affected tool set on the next turn instead of
  requiring a restart. Servers are configured with `[[mcp]]` tables in config.toml
  or `mcp add ...` / `mcp remove ...` in a pigorc (a project pigorc layers onto the
  global one, so it can add args/env/headers or disable a server without repeating
  the command). Connections happen during tool assembly, a server that fails to
  start or initialize is reported and skipped, `--no-tools` disables MCP like the
  other tools, results map text/image/embedded resources onto pigo content blocks,
  `isError` becomes a tool error, and per-request timeouts default to 60s. The
  generated configuration reference documents the fields and DSL automatically.
- **Built-in `pigorc` skill with a generated config reference**: pigo now ships a
  `pigorc` skill (installed to the skills directory on first run, invocable as
  `/pigorc`) whose hand-written `SKILL.md` covers the workflow and recipes, alongside
  a `reference.md` that is **regenerated from the running binary on every launch**.
  The reference is rendered from the code that implements the configuration — the
  `option` registry, provider and agent definition fields, the hook event list, the
  environment variables the code reads, and every registered CLI flag — so it cannot
  go stale. Coverage tests fail when a config.toml field, definition field, hook
  event, `PIGO_*` variable or CLI flag has no documented entry, and the generator only
  rewrites pigo's own skill directory (a user's hand-written skill of the same name
  is left untouched).
- **Background sub-agents**: a `task` / custom-agent call with `background: true`
  starts the child on its own goroutine and returns a job id immediately, so the
  parent can keep working. The report is delivered as a follow-up user turn when
  the child finishes (the run does not settle while a background child is still
  running, and waiting stops if the run is cancelled), and the new `task_output`
  tool lists jobs, reports status, or waits for one. Jobs run on the parent run's
  context, share the existing concurrency cap, persist their own session like any
  other sub-agent, and are rejected in process isolation (which has no resumable
  session). The tool registry, the follow-up seam and the goal loop are wired so
  reports reach the model wherever the run was started.
- **Custom sub-agents from the pigorc**: `agent add ...` / `agent hook ...` in
  the pigorc (the single source of truth for agent definitions; there is no
  config.toml agent table) define named agents the main agent dispatches as tools, each
  with its own system prompt, tool allow list, model, reasoning effort, timeout
  and isolation. A defined agent runs as a complete agent: it compacts like a
  top-level run and persists its own session, parented to the calling
  conversation and marked with the agent name. Those sessions are hidden from the
  resume listings and cannot be resumed directly; the parent continues one by
  passing the reported session id, which is also the documented fallback for a
  decision: sub-agents never get the `question` tool, the main agent asks the user
  and then continues the child. Agent hooks are the agent's own by default
  (`inherit_hooks` also runs the global/project set), tool-execution hooks and
  `SubagentStop` are wired on the child run, and a bad definition (unknown tool,
  isolation or thinking level, name collision) warns and is skipped.
- **Custom third-party providers from config**: `[[providers]]` tables in
  `config.toml` (and `provider add <name> ...` in a pigorc) register a gateway
  that is not in the built-in registry, after which it behaves like one:
  `--provider <name>` builds its driver from the declared protocol/base URL/auth
  scheme, listed `models` resolve by id, a bare `--model <name>` selects the
  first of them, and `/model` plus the preset picker list it. The API key comes
  from `env_var` (default `<NAME>_API_KEY`), a named credential reference, or an
  inline `api_key` that stays out of the process environment (the environment
  still wins, so keys rotate without editing config). `<NAME>_BASE_URL` overrides
  the endpoint as for built-ins; a name that collides with a built-in, a missing
  base URL or an unknown protocol warns and is skipped instead of aborting the
  launch.
- **`pigorc`: a Bash-script config layer**: `$PIGO_HOME/pigorc` (always) and
  `./.pigorc` (only in a trusted directory) are sourced by one `bash` process at
  startup, so includes, conditionals, variables and `$(command)` secrets work.
  Options (`option <key> <value>`) cover the whole `config.toml` surface — model,
  provider, endpoint, protocol, key or credential reference, thinking level,
  output format, system prompt, the tool boundary, prompt sources, and the
  memory/checkpoint/compaction/dream tables — and outrank the TOML file while an
  explicit CLI flag still wins. Hooks can be command hooks (`hook add <event>
  --matcher RE --timeout N --command CMD`) or **shell functions named after the
  event** (`PreToolUse() { ...; }`), which are wrapped as command hooks so they get
  the same stdin JSON, exit-code and timeout semantics; both merge into the
  existing trust-gated hook set. Exported variables are applied to the process, so
  provider keys, `<PROVIDER>_BASE_URL` and `PIGO_*` can be set from the script.
  Evaluation is best-effort: no bash, a failing script, an unknown option or a
  timeout prints a warning and never blocks the launch.
- **`question` tool (human-in-the-loop)**: the model can ask the operator a
  question through a tool call and continue with the answer. The TUI shows the
  question just above the composer (digit picks a suggested option, typing plus
  Enter answers, Esc cancels the run); the line REPL prints it and reads a line
  from the shared input, serialized with the tool-confirmation prompt. Runs
  without interactive input (headless `-p`, sub-agents, autonomous goals) get an
  actionable error result telling the model to proceed with a stated assumption
  instead of blocking. Questions always run sequentially so prompts never
  interleave, `--allowed-tools` / `--disallowed-tools` apply as for any tool, and
  the tool is withheld from sub-agents.
- **In-session session restore**: `/resume` lists the stored sessions with
  their age, project, model and first-prompt preview; the TUI opens a picker
  (arrows to move, Enter to load, Esc to cancel) and the line REPL accepts
  `/resume <n>` or `/resume <id>`. Loading swaps the live conversation in
  place — no restart — and replays its history. `pigo --list-sessions` now
  shows the same first-prompt preview.
- **Tool-level admission control**: `--allowed-tools` / `--disallowed-tools`
  (repeatable, comma-separated, case-insensitive) narrow the tool set handed to
  the model, filling the gap between the full set and `--no-tools`. Deny wins
  over allow on conflict; task sub-agents inherit the boundary; an unknown tool
  name aborts with exit code 2 instead of being silently ignored. Because
  filtering happens at the tool-registration layer — before the side-effect
  confirmation gate — `--approve` waives confirmation prompts but cannot widen
  the boundary. Also configurable as `allowed_tools` / `disallowed_tools` in
  `config.toml`.
- **Self-update**: `pigo update` with no package name (or flags-only calls such
  as `pigo update --check`) now upgrades the pigo binary itself to the latest
  GitHub Release, replacing the executable in place (with a `sudo` hint when the
  target path needs elevated permissions). (#465, #466, #468)
- **Startup upgrade hint**: the TUI banner shows the version row and, when a
  newer release is available, a `Run pigo update to upgrade` hint backed by a
  24h cached background release check. (#467)

### Fixed
- **Malformed tool-call arguments are recoverable**: when the model emits a
  tool call whose JSON does not parse (a truncated or corrupted call), the call
  is rejected with an explanatory error result that tells the model to re-issue
  it, the run continues, and the TUI card shows the payload that was actually
  sent. The stored arguments now survive session save/resume verbatim instead of
  coming back as a quoted blob, and the Anthropic request encoding degrades them
  to an empty object rather than `null`, which the API rejects.

### Changed
- **Restored conversations keep their tool activity**: resuming a session
  (startup `--resume` or `/resume`) rebuilds the same rich tool-call cards a
  live run showed — decoded arguments, status, response tree and diff —
  instead of a bare `· name` line.
- **`pigo update` semantics**: a no-argument `pigo update` no longer updates
  every installed package; it now self-updates the binary. Update packages
  individually with `pigo update <name>`. (#468)
- Internationalized the codebase: all user-facing strings and internal comments
  were translated from Chinese to English.
- Documented self-update and the revised `update` semantics in the README and
  the docs site.
- **The TUI's command surface now matches what the TUI can run.** `/help` and
  slash-command completion no longer list the builtins that only the line REPL
  implements — `/fork`, `/clone`, `/tree`, `/rewind`, `/export`, `/import`,
  `/copy`, `/dream`, `/goal`, `/btw` — and typing one of them in the TUI is
  refused with `unsupported in the TUI`; `/rebuild` and `/memory`, which the TUI
  implements but the shared registry does not know about, are listed by the TUI
  itself. Dynamic commands (plugin commands, prompt templates) are unaffected:
  they are still listed and still run. No new feature: a command in the list is
  now a command that works.
- **`ToolUpdate` is gone from the event face.** `agentcore.ToolExecutionUpdateEvent`
  is no longer translated into a host event (it stays as the wire type the
  per-run update callback carries). Tool progress belongs to the tool
  interaction channel instead: a tool can hand an attached front-end panels
  through `agentcore.ToolSession`, with `Kind`/`Data` agreed between the tool and
  the front-end and never interpreted by the host, and a front-end that does not
  know a `Kind` falls back to the view's plain `Text`. This is internal-only —
  `internal/agenthost` is a new internal package and the external protocol
  (`internal/hostapi`) still emits `tool_update`; for users there is no
  perceptible change — the TUI discarded that frame, so no live tool output is
  lost. The TUI's runtime state, run assembly and command catalog also moved into
  a new `internal/agenthost` package, and `internal/cli/tui`'s production imports
  are pinned (10 allowed, 14 forbidden, enforced by `TestLayers`); the REPL is
  unchanged and still uses `internal/cli/run`.
- **Maintenance-time and compaction-time input is answered instead of silently
  dropped.** While the host sat in maintenance (reload, MCP toggle, compact,
  rebuild) the TUI returned from `Update` on every key press — `/exit` and
  `/help` included. A pure prompt is now offered to the host: queued when
  `Snapshot.InputQueueable` says the host can take it, otherwise dropped locally
  **with the draft left in the composer** and an `<op> in progress` notice.
  Slash commands are forwarded to `Host.Invoke` in every state and the host
  answers `ErrBusy`, rendered as `command unavailable: <op> in progress`;
  `/exit` and `/quit` still quit locally. While a compaction attempt is in
  flight the composer is unfrozen for the same reason: what is typed queues
  instead of vanishing at the key layer (the arrow keys still belong to the
  compaction gate while it owns the keyboard). Two bounds sit behind this and
  are now written down in `README.md` and `AGENTS.md`: the front-end's ask
  channel holds 4 batches (`askChanCap`), and the host's session-frame queue
  folds adjacent `QueueUpdate`s past 256 frames (`txQueueSoftLimit`).
- **`/sh` runs on the host's background shell slot.** Typing `/sh` used to run
  the command on the front-end's goroutine, freezing the whole UI for up to two
  minutes. It now takes the host's shell slot: reads (`/help`, `/models`,
  `/status`, …) keep answering while it runs, and only write commands return
  `ErrBusy`.
- **`/models fetch` is refused while a run is in progress.** It reaches the
  network through the host's maintenance slot, so during a prompt it answers
  `ErrBusy` instead of racing the run.
- **Slash-command arguments are parsed host-side and no longer ignored.**
  `/perf`, `/status`, `/session` and `/memory` reject extra arguments with a
  `usage: /<cmd> (takes no arguments)` line; `/mcp <name> [on|off|toggle]` is
  parsed by the host with the same three answers the REPL gives (enabled,
  disabled, unknown server plus the list), so one command cannot end up with two
  texts. `Rebuild` also takes the operation's context now, so a rebuild is
  cancellable like the other maintenance operations.
- **Quitting the TUI waits, but only for a bounded time.** Ctrl+D used to return
  immediately. The host's close now waits for the `/sh` drain (`ShellGrace`) and
  for background job shutdown (`JobGrace`), 2s each — ~4s worst case — while the
  other waits (the run, maintenance, the send group) stay unbounded. The
  production entry point bounds the whole close with a 13s context: past that it
  returns `ErrCloseTimeout`, prints a warning and still exits 0.

### Fixed
- **`/reload` re-applies image capability to the tools it rebuilds.**
  `run.AttachImageCapability` was called during assembly only, so after a reload
  a text-only model was assumed to accept images and a pasted image was sent to
  it. The reload path now calls it the way the initial assembly does.

## [0.4.3] - 2026-07-31

### Added
- Generic **task tool** for sub-agent fan-out, with a concurrency semaphore and
  a nesting guard; advertised in the system prompt. (#454, #458)
- **Sub-agent progress reporting**: `SubAgentProgressEvent` and a context-carried
  progress emitter (#453), surfaced through a loop-injected emitter (#455),
  printed to stderr in headless mode (#457), and shown in a multi-line sub-agent
  status panel in the TUI. (#456)
- TUI prompt-history navigation, plus sub-agent panel and credential fixes.
- Subagent-orchestration PRD and SPEC.

## [0.4.2] - 2026-07-31

### Added
- **Remote control**: pair a phone/browser with a running REPL over LAN. Includes
  a pairing token and session credential store (#438), LAN address / free-port
  resolver (#439), terminal Unicode QR renderer (#440), HTTP + WebSocket server
  (#441), a REPL bridge seam (#442), a responsive web SPA (#444), and REPL
  wiring with server hardening. (#443, #445)
- `--cwd`/`-C` flag to run pigo as if launched in a given working directory.
- `/think` slash command to switch reasoning effort at runtime.

### Fixed
- Avoid a slice panic when persisting a session after compaction.
- Auto-scroll the TUI to the newest output on submit.

## [0.4.1] - 2026-07-30

### Added
- **User-extensible hooks**: core `internal/hooks` infrastructure (#417), layered
  `ConfigLayer.Hooks` with append-merge (#418), an `InstallHooks` assembly helper
  (#419), and wiring for PreToolUse/PostToolUse (#420), UserPromptSubmit with
  block + one-shot injection (#421), Stop/SubagentStop (#422), SessionStart (#423),
  and a `HookNotifier` for observer events (#424), converged across all six
  drivers (#425).
- Runnable hook examples, README Hooks section, and security notes (#426).
- `config.toml.example` template and a TUI screenshot for the README.

### Fixed
- Bound the hook runner timeout with `WaitDelay` so orphaned grandchildren can't
  block `Run`. (#437)
- Show tool arguments in the TUI tool-card header.

## [0.4.0] - 2026-07-29

### Added
- **Full-screen TUI** (Bubble Tea v2): skeleton with default entry gating (#384),
  theme layer and width-aware rendering (#385), a persistent bottom status bar
  (#386), an AgentEvent→`tea.Msg` bridge (#387), streaming transcript with
  viewport scrolling (#388), rich tool-call cards (#389), multi-line input with
  CJK editing and two-stage interrupt (#390), slash commands with an autocomplete
  popup (#391), and real run-seam binding with session resume/persistence. (#392)
- Startup logo + config splash, image paste (Ctrl+V/Cmd+V), multi-line paste
  collapsed into a placeholder, and mouse-selection copy.
- lipgloss v2 upgrade; slash-command registry sunk into `internal/cli/prompts`. (#393)
- TUI agent PRD and SPEC.

### Fixed
- Numerous TUI rendering fixes: scrollbar visibility and alignment across
  reflows, Shift+Enter newline reliability (with Ctrl+J/Alt+Enter fallbacks),
  CJK/IME input, terminal query-reply leakage into the input box, and blank-line
  turn separation. (#403–#416)

## [0.3.7] - 2026-07-28

### Added
- **Prompt templates**: shell-style arg tokenizer (#344) and expansion engine
  (#332) with tiered slash-command priority (#335), argument-hint frontmatter
  (#334), `--prompt-template`/`--no-prompt-templates` flags (#339), settings-tier
  `prompts` from `config.toml` (#338), project-level `.pigo/prompts` when trusted
  (#337), `~/.pigo/prompts` alongside legacy `~/.pigo/commands` (#336), and
  autocomplete/`/help` listings with argument-hint and source tier. (#340, #341)
- Install prompt packages to `~/.pigo/prompts`. (#342)
- Honor `~/.config/pigo/config.toml` over built-in defaults.

### Changed
- Large CLI refactor: `cmd/pigo/main.go` converged to a thin entry, with the REPL,
  `/status`, `/btw`, `/goal`, headless/subagent paths, pkgcmd, run-assembly,
  provider resolution, config loading, trust glue, and UI helpers each migrated
  into dedicated `internal/cli/*` packages. (#357–#369)

### Fixed
- Include the model in the Anthropic Messages request body.
- Gitignore pigo config files to avoid committing API keys.

## [0.3.6] - 2026-07-27

### Fixed
- Handle Ctrl+D/Ctrl+C as CSI-u reports in the REPL. (#329)
- Allow file tools to reach the advertised skills dir. (#327)
- Align the cursor with wide CJK runes in the line editor.

### Added
- Documented the interactive REPL and slash commands in `index.html`.

## [0.3.5] - 2026-07-27

### Added
- **Multi-line REPL input**: multi-line buffer with a cursor (#313), Shift+Enter
  newline / plain-Enter submit (#314), cross-line cursor movement and
  Home/End/Ctrl+A/E (#315), mid-line editing and line-merging backspace (#316),
  trailing-backslash line continuation (#317), full-line rendering with cursor
  repositioning (#318), and history record/restore. (#319)
- **Model-invoked skills**: name/description validation and
  disable-model-invocation (#301), a `FormatSkillsForPrompt` renderer (#302),
  `<available_skills>` injection into the system prompt (#303), and run-assembly
  wiring. (#304)
- `/status` slash command with env/credentials/telemetry sections and runtime
  config + context rendering, retaining telemetry across runs. (#291–#297)

## [0.3.4] - 2026-07-24

### Added
- **`/btw` side-thread**: command skeleton (#279), multi-turn follow-up and exit
  interaction (#280), bare `/btw` to reopen the most recent side thread (#281),
  and per-thread model/thinking overrides. (#282)
- **`/goal` autonomous mode** (mirrors pi-goal / Claude Code goal). (#278)
- Bundle built-in skills and install them on first run. (#277)
- Browse prior REPL inputs with up/down arrows on a blank line.

## [0.3.3] - 2026-07-24

### Added
- Render assistant replies as Markdown in the REPL. (#276)
- Cycle REPL input suggestions with the up/down arrows. (#275)

## [0.3.2] - 2026-07-24

### Added
- Recent-input suggestions in the REPL. (#274)

## [0.3.1] - 2026-07-24

### Added
- **pi-extension hosting**: an embedded Node host (`pihost.mjs`) to run pi
  extensions (#263), routing extension launchers through it (#264), plus
  `Plugin.CallCommand` / `Manager.Commands` command aggregation (#262) and
  `commands/call` wire types (#268), registering plugin commands as slash
  commands with prompt injection. (#265)

## [0.3.0] - 2026-07-23

### Added
- **Harness engineering**: a generic system-reminder dynamic-context injection
  mechanism (#248), a unified tool-result trimming budget in the tool executor
  (#250), structured harness telemetry collection (#251), and classification
  with bounded retries for tool-execution failures. (#252)
- `--thinking-level` flag with layered config resolution. (#246)
- **Model-name → provider inference**: an inference table (#234) wired into
  `resolveProvider` (#235) and documented in the README/`--help`. (#236)
- Output byte cap and head/tail preview truncation for the bash tool. (#249)
- Harness capability matrix and baseline docs; `internal` package diagrams.

### Fixed
- Model-quality degradation and strict-gateway compatibility issues. (#240–#244)

## [0.2.1] - 2026-07-22

### Added
- Chinese-market providers: Qianfan, Volcengine Ark, DashScope (Bailian), and
  Hunyuan. (#232)
- README architecture overview with the two-layer agent-loop flowchart and the
  runtime layering diagram.

## [0.2.0] - 2026-07-22

### Added
- **Provider registry**: a central registry as the single source of truth (#182),
  provider-derived API-key resolution (#183), a `--provider` flag to select a
  built-in provider (#184), base-URL override precedence (#185), and wiring for
  all OpenAI-protocol (#186) and Anthropic-Messages (#187) providers, with
  special-auth parameter validation. (#188)
- Curated model catalog expanded with 11 providers and curated models. (#189)
- **The companion book** *Writing the pi Agent in Go*: `book/` scaffolding with a
  pandoc + xelatex + ElegantBook build pipeline (#200), a full 10-chapter outline
  (#201), the introduction (#202), all chapters 1–10 and the afterword
  (#204, #212–#221), sample figures, and a PDF pipeline with SVG embedding. (#205)

### Changed
- Renamed `manual.html` to `index.html` and made the docs site bilingual (zh/en).

## [0.1.2] - 2026-07-20

### Added
- One-click install script (`install.sh`).
- REPL tool-status line coloring: green on success, red on failure.

## [0.1.1] - 2026-07-20

### Added
- CI GitHub Action and goreleaser support.

## [0.1.0] - 2026-07-20

Initial public release. pigo lands as a working Go re-implementation of the pi
coding agent.

### Added
- **Agent core**: an `EventStream` mechanism (#18), a tool registry with JSON
  Schema validation (#19), streaming backfill (#20), three-phase tool execution
  (#21), parallel & sequential batch tool execution (#22), and the two-layer
  agent loop `runLoop`. (#23)
- **Provider layer**: a unified `Provider` interface with a dual failure model
  (#25), a shared transport driver (SSE + retry + dual watchdogs) (#26),
  three-stage thinking normalization (#27), decoders for Anthropic Messages
  (#63), OpenAI-compatible (#29), and Gemini (#30), and the first concrete
  providers — Bedrock/OpenRouter/Ollama. (#33)
- **Built-in tools**: `read` (#34), `write` (#35), `edit` with diff (#36),
  `bash` with streaming/timeout/cancellation (#37), `grep`/`find`/`ls` honoring
  `.gitignore` (#38), `todo` task tracking (#127), and `webfetch`. (#128)
- **Model & auth**: a model registry and provider directory (#31), plus OAuth
  and API-key resolution. (#32)
- **Security**: an in-process sandbox gate and secret redaction. (#44)
- **Run modes**: a headless/stdio mode and the `pigo` CLI entry (#39),
  headless/stream-json runs carrying a session id with resume support (#176),
  and `--system-prompt` / `--append-system-prompt`. (#180)
- **System prompt & config**: system-prompt assembly with `AGENTS.md` injection
  (#40) and a layered configuration system. (#42)
- **Sessions**: local JSONL persistence and resume (#43); a session tree with
  id/parentId and v3 migration (#121); `/fork`, `/clone` (#122), `/tree`
  navigation (#123), `/export`/`/import` (#124), and `/copy` + `/session`. (#125)
- **Context compaction**: token accounting and trigger detection (#117),
  `FindCutPoint` (#118), summary generation with on-disk `CompactionEntry` (#119),
  and the `/compact` command with automatic loop compaction. (#120)
- **Extensibility**: sub-agent orchestration, skills, and slash-commands (#45);
  a plugin system with a subprocess JSON-RPC 2.0 protocol (#132) and lifecycle
  event subscription (#133); project trust (#134); and process-isolated
  sub-agent mode. (#135)
- **Package manager**: a lockfile and install-dir conventions (#154), `npm:<name>`
  reference parsing (#155), npm detection and content fetch (#156), pi package
  classification (#157), distribution of extensions (#158), skills (#159),
  prompts/commands (#160), and themes (#161), plus `pigo install` (#162),
  `list` + `uninstall` (#163), and `update`. (#164)
- **Interactive TUI** (bubbletea v2) with a lipgloss theme layer, width-aware
  rendering, Markdown output, streaming spinners, tool-call cards, viewport
  scrolling, role-styled transcripts, action slash-commands, and a model picker.
  (#41, #89–#95, #103)
- Image input as content blocks with two-provider encoding. (#126)
- Switched to `spf13/pflag` (#87) and split `internal/agent` into `agentcore`,
  `provider`, `agenttool`, and `runtime` leaf packages with a verified layering
  DAG. (#74–#79)

[Unreleased]: https://github.com/roberChen/pigo/compare/v0.4.3...HEAD
[0.4.3]: https://github.com/roberChen/pigo/compare/v0.4.2...v0.4.3
[0.4.2]: https://github.com/roberChen/pigo/compare/v0.4.1...v0.4.2
[0.4.1]: https://github.com/roberChen/pigo/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/roberChen/pigo/compare/v0.3.7...v0.4.0
[0.3.7]: https://github.com/roberChen/pigo/compare/v0.3.6...v0.3.7
[0.3.6]: https://github.com/roberChen/pigo/compare/v0.3.5...v0.3.6
[0.3.5]: https://github.com/roberChen/pigo/compare/v0.3.4...v0.3.5
[0.3.4]: https://github.com/roberChen/pigo/compare/v0.3.3...v0.3.4
[0.3.3]: https://github.com/roberChen/pigo/compare/v0.3.2...v0.3.3
[0.3.2]: https://github.com/roberChen/pigo/compare/v0.3.1...v0.3.2
[0.3.1]: https://github.com/roberChen/pigo/compare/v0.3.0...v0.3.1
[0.3.0]: https://github.com/roberChen/pigo/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/roberChen/pigo/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/roberChen/pigo/compare/v0.1.2...v0.2.0
[0.1.2]: https://github.com/roberChen/pigo/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/roberChen/pigo/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/roberChen/pigo/releases/tag/v0.1.0

