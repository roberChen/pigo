# AGENTS.md

pigo is a Go re-implementation of the [pi](https://pi.dev) coding agent: a CLI
coding assistant with a headless mode, a line REPL, a full-screen TUI, an
embeddable SDK, plus a Chinese-language book about its internals (`book/`).

Module: `github.com/roberChen/pigo`. Single Go module, no submodules, no
Makefile, no linter config, no code generation (`go:generate` appears nowhere).

## Commands

```bash
go build ./...                 # what CI does first
go vet ./...                   # CI gate; the only static check in the repo
go test -race ./...            # CI gate; whole suite runs in ~20s
go test ./internal/runtime/... # fastest loop for loop/prompt/compaction work

go build ./cmd/pigo            # produces ./pigo (gitignored) — same dir as the repo
go run ./cmd/pigo -p "prompt"  # headless run
go run ./cmd/pigo --no-tui     # line REPL instead of the Bubble Tea TUI
```

Requires Go 1.27+ (`go.mod` pins `go 1.27rc1`). Releases are cut by goreleaser
on `v*` tags (`.goreleaser.yaml`), which injects `main.version/commit/date` via
`-ldflags`; `go build` from source reports `dev`.

Book PDF: `bash book/build_pdf.sh` (needs pandoc + tectonic or a working
xelatex + rsvg-convert). Output and `book/images/*.pdf` are gitignored build
products; `book/README.md` documents the pipeline and its known engine issues.

## Layout and control flow

| Path | Role |
|---|---|
| `cmd/pigo/main.go` | Flag parsing and dispatch only. All real logic lives under `internal/cli/*`. |
| `internal/cli/run` | Run assembly: `SetupEnv` resolves provider, builds tools, discovers skills/plugins/memory, builds the system prompt, installs hooks. Both REPL and headless consume this one API — do not duplicate wiring in a driver. |
| `internal/agenthost` | The in-process host behind the TUI: per-run state machine, run assembly (the wiring the TUI's own session used to do), command dispatch, and the projections a front-end reads (`Snapshot`, `Commands`, `ListSkills`/`SkillDetail`, `SessionView`). `internal/cli/tui` reads those projections instead of runtime objects; its production imports are pinned by `internal/cli/tui/layers_test.go` (`TestLayers`). Not to be confused with `pigo serve` (`internal/hostapi`), the out-of-process host. |
| `internal/cli/{repl,tui,headless}` | The three front-ends. `tui` is Bubble Tea v2; `repl` is a hand-written line editor; `headless` covers `-p`, `stream-json`, session resume and the sub-agent RPC server. |
| `internal/runtime` | The agent loop (`loop.go`: inner turn loop + outer follow-up loop, all exits through `finish()`), system-prompt assembly (`prompt.go`), layered config (`config.go`), compaction wiring, sub-agents (`subagent.go`), skills, slash commands, telemetry. |
| `internal/agentcore` | Core types shared by every layer: messages, content blocks, events, `AgentTool`, `AgentContext`, tool execution modes. Leaf-ish; keep it dependency-light. |
| `internal/agenttool` | Built-in tools + the registry/executor (three-phase execution, JSON-Schema validation, batching, retries, output clipping). |
| `internal/shellrun` | In-process Bash interpreter (`mvdan/sh`) with pure-Go coreutils (`charm.land/turtle`), so `bash`, hooks, pigorc and command triggers need no system shell. |
| `internal/provider` | Provider interface, OpenAI and Anthropic wire protocols, SSE transport, auth, preset catalog, model-id → provider inference. |
| `internal/compaction` | Cut-point selection, summarization, token budget. |
| `internal/session` | Append-only JSONL session persistence (schema v3, id/parentId tree), export, share. |
| `internal/trust` | Tri-state directory trust (Trusted/Untrusted/Undecided) gating side-effect tools. |
| `internal/hooks` | User shell hooks (9 events), matcher, runner, protocol. |
| `internal/plugin`, `internal/pkgmgr`, `internal/pihost` | External plugins, `pigo install` of pi-ecosystem packages, and the embedded Node host (`pihost.mjs`) that runs real pi extensions. |
| `internal/memory`, `internal/dream` | Persistent memory (SQLite + FTS5, pure Go) and the LLM consolidation pass. |
| `agent/` | The only importable package: public SDK. Everything else is `internal/` on purpose. |
| `tasks/` | PRDs (`prd-*.md`) and technical specs (`spec-*.md`); `docs/harness-capability-matrix.md` is a living status doc. |
| `docs/` | Static HTML site plus generated-looking `issue#NNNN.html` pages; `docs/agent-loop-flowchart.html` and `docs/pigo-runtime.html` explain the loop. |

Data flow of one run: flags + `config.toml` → `cmd/pigo` dispatch →
`run.SetupEnv` (provider, tools, prompt, hooks) → `runtime` loop streams
assistant messages → tool calls go through `agenttool.BatchConfig` (registry
validation → `BeforeToolCall`/trust/hooks → execute → `AfterToolCall`) →
results are appended and the inner loop repeats until no tool calls, then
`GetFollowUpMessages` decides whether the outer loop runs again.

## Conventions that are not obvious from the code

- **Every file/package opens with a doc comment naming what it implements**, in
  the form `// This file implements X (US-014, #123)` or `// Package y ...`. The
  `US-*` / `FR-*` ids map to a PRD in `tasks/`. New features are expected to
  follow this; it is the primary way to find the rationale for a seam.
- **Language split**: Go code, comments, and commit messages are English; the
  `README.md`, `tasks/` PRDs, `book/` chapters, CI workflow comments and
  `.goreleaser.yaml` comments are Chinese. `CHANGELOG.md` is English. Match the
  file you are editing rather than translating it.
- **Commits** are Conventional Commits, English, with the landing PR number in
  parens when applicable (`feat(provider): ... (#574)`).
- **`internal/` is enforced by design.** The `agent` package is a deliberate
  narrow surface: no exported SDK signature may mention an `internal` type.
  Adding SDK capability means adding SDK-owned option/callback types, not
  re-exporting internals.
- **Tests live in the same package** (`package runtime`, not `runtime_test`) so
  unexported seams are testable; only genuinely external tests (`pihost` e2e)
  use the `_test` suffix. Test files are named after the concern, not the
  method (`loop_onstop_test.go`, `toolpolicy_setup_test.go`).
- **Tool names are lowercase, multi-word with underscores** (`bash_output`,
  `kill_bash`, `memory_search`, `schedule_create`); user-facing matching is
  case-insensitive so Claude Code spellings (`Read`) work.
- **Two bounded queues sit between the TUI and the host; their sizes are
  deliberate.** The front-end's ask channel is capped at 4 batches
  (`askChanCap` in `internal/cli/tui/run.go`): a batch of `question` calls plus a
  second child's batch fit without blocking the tool goroutine, and it is never
  closed because the front-end owns it for the process's lifetime. The host's
  session-scoped transmit queue is capped at 256 frames
  (`txQueueSoftLimit` in `internal/agenthost/host.go`): past that,
  `publishLocked` folds adjacent `QueueUpdate`s into the newest one
  (`compactQueueUpdates`), since a front-end only needs the current queue. The
  256 bound is soft — `ReloadNotice` and `Notice` frames are never merged or
  dropped — which is why the publisher still never blocks on the queue.
- **One TUI, two hosts.** `pigo attach --tui` runs the same `internal/cli/tui`
  model over a remote session: `internal/hostremote.Host` adapts a connected
  `hostclient` (socket or HTTP + SSE) to the `agenthost.Host` contract, and
  `tui.RunWithHost` owns the run with the same tail `tui.Run` uses locally
  (`runWithHost`: diag collector, program, `Close` grace, resume hint) and the
  same `tui.OperatorChannels` pair the host answers `ask.request` /
  `permission.request` through. Two behaviours are *optional capabilities* on the
  host, not part of `agenthost.Host`: `Rebuilds() <-chan agenthost.RebuildSnapshot`
  (a remote full rebuild — epoch change, ring truncation, or the adapter's own
  queue dropping a frame — hands over one authoritative snapshot: the committed
  history plus the unfinished turn's tail; an in-band `RebuildReady` frame
  in the event stream says where it belongs; the model replaces the transcript
  with it atomically, so the reset cannot race live frames and nothing is
  duplicated or lost; a snapshot with no live tail (nil, or a tail whose
  `RunID` is empty) also says the host has no run in flight, so a model still
  showing one ends it the way a clean `Done` does — blocked operator panels
  released, `running` cleared, spinner parked, no invented error line — and a
  later `RunStarted` frame after the fence re-arms it; the drop flag is consumed
  only when a rebuild actually
  commits that history, so a failed attempt or another drop during the rebuild
  makes the retry ask for history again; the delivery gate has one owner at a
  time — attach/switch or a rebuild (which closes it itself, loop-driven or
  direct lease recovery) — every frame buffered while it is closed is replayed
  through the normal ordering rules when it opens, a pending-buffer overflow
  both raises the drop flag and queues the next round, and a request made while
  a rebuild or attach is in flight becomes exactly one queued round rather than
  being dropped; a session switch supersedes an in-flight rebuild and orphans
  the old resync loop by generation/ownership token, a switch's failed attach
  heals through the same coordinator, and a loop that spends its retry budget
  leaves the gate dead until a new trigger revives a fresh loop) and
  `ReadOnly() bool` (an observer
  session says so,
  refuses submits/cancels locally, quits on Esc and detaches instead of
  closing). The local host and every test host deliberately implement neither,
  and never emit `RebuildReady` — do not add them there, or the local TUI starts
  resetting transcripts it built from events.
- **Never write diagnostics to `os.Stderr` directly — use `diag.Diagf`**
  (`internal/diag`). Non-fatal messages (bad config layer, plugin/MCP failure,
  disabled hooks, checkpoint write error) are silent by default and only emitted
  when `PIGO_DEBUG` is set. The TUI installs a `diag.Collector`, which turns them
  into queued lines the model folds into the transcript on the UI goroutine: a
  stray `fmt.Fprintln(os.Stderr, ...)` from a background goroutine (reload, MCP
  refresh, sub-agent) paints over the alt-screen frame and corrupts the display.
  Machine modes (`-p`, `stream-json`) must keep stdout/stderr clean, so a new
  diagnostic is a `diag.Diagf` call, never a `Printf` or a logger.

## Testing notes

- `internal/runtime/faux_provider_test.go` is the project's primary test seam
  for the loop: it is a real `Provider` that replays scripted
  `AssistantMessageEvent` turns through `StreamFnFromProvider`, covering deltas,
  hooks, truncation handling and ordering end to end. Prefer scripting faux turns
  over mocking loop internals.
- Tests must not touch the developer's real state. Anything reading
  `~/.pigo` / `~/.agents/skills` / trust is expected to set
  `t.Setenv("PIGO_HOME", t.TempDir())` (see `cmd/pigo/main_test.go`,
  `internal/trust/manager_test.go`).
- Long-stability is two layers: `go tool longstay` (real `pigo serve` over
  socket/pipe) and env-gated in-process soaks
  (`PIGO_SOAK=1 go test -race -run '^TestSoak_' ./internal/agenthost/ ./internal/cli/tui/ ./internal/hostremote/ ./internal/hostserver/`).
  When a change touches host/TUI state-machine, transport or event flows, add
  it to the matching scenario list: `internal/agenthost/soak_test.go`
  (`TestSoak_HostLifecycle`), `internal/cli/tui/soak_test.go`
  (`TestSoak_TUIEventLoop`, local TUI), `internal/cli/tui/soak_remote_test.go`
  (`TestSoak_TUIRemote`, the real remote stack over socket and HTTP+SSE),
  `internal/hostremote/soak_test.go` (`TestSoak_RemoteHost`) and
  `internal/hostserver/soak_test.go` (`TestSoak_HostStack`). All four packages
  run from `.github/workflows/soak.yml`, whose grep guard requires every marker
  line to appear in `inproc-soak.log`: `agenthost soak: rounds=`,
  `tui soak: cycles=`, `hostremote soak: rounds=`, `hostserver soak: rounds=`
  and `tui remote soak: cycles=`. Keep `-v` and those exact prefixes.
- External-tool tests (`internal/pihost/host_e2e_test.go`, requires `node` and
  the pi SDK) skip cleanly instead of failing; keep that pattern for anything
  needing network, credentials or an optional binary. The only `//go:build`
  tags are the `process_unix.go` / `process_windows.go` pair in
  `internal/shellrun` (process-group kill), and there are no network-dependent
  tests in the suite.
- **TUI tests use the unified harness** in `internal/cli/tui/testharness_test.go`:
  `newTestHarness`/`newTestHarnessWithFakeHost` for model construction (hermetic
  `PIGO_HOME`, banner stripped), `screenRows`/`screenTextOf`/`screenRowOf` for
  painted-frame reads, `typeCommand`/`runSlashNow`/`pumpSlash` for slash commands
  and tea.Cmd outcomes, and the `require*` helpers for frame-fit and transcript
  assertions. Prefer adding helpers there over per-file copies; the harness is
  covered by `testharness_selftest_test.go`.
- Hook tests execute real shell commands in temp dirs; keep hook tests hermetic
  the same way.

## Gotchas

- **`AGENTS.md` is injected into pigo's own system prompt.** `internal/runtime/prompt.go`
  concatenates every `AGENTS.md` from `PromptConfig.Root` down to `WorkingDir`,
  general → specific. `internal/cli/run/run.go` sets `Root = cwd`, so editing this
  file changes the behavior of any pigo/agent run started from the repo root.
  Nested `AGENTS.md` files are *not* picked up unless the walk includes them.
- **Two config systems coexist; do not confuse them.**
  - User-facing: `~/.config/pigo/config.toml` (TOML, `internal/cli/config`),
    overlaid by flags in `cmd/pigo/main.go`. Precedence: flag > file > default.
  - Internal layered config: `$PIGO_HOME/config.json` (global) and
    `./.pigo/config.json` (project), merged by `runtime.ResolveConfig`. Used for
    thinking level and hooks. Hooks *append-merge* across layers rather than
    overriding, and the project layer is ignored unless the directory is trusted.
  - `--allowed-tools`/`--disallowed-tools` replace their file counterparts
    wholesale (no merge), and deny wins. Filtering happens at tool registration,
    so the boundary is structural: `--approve` cannot widen it.
- **Internal-only flags exist**: `--subagent-rpc` (process-isolated sub-agent
  JSON-RPC server over stdio) and `--dream` / `--dream-dry-run`. Don't advertise
  them as user features or "fix" them into the normal dispatch path.
- **Session files are pigo's own JSONL**, not pi-compatible. `SessionHeader.Version`
  is 3; readers must keep migrating v1/v2 (bare message lines) as `readSession`
  does. Bumping the schema means handling the old shape.
- **Two isolation modes for sub-agents** (`goroutine` default, `process` via a
  child `pigo --subagent-rpc`); the child inherits a *scrubbed* environment, so
  credential-shaped env vars and `PIGO_*` do not leak into it.
- **Memory uses `modernc.org/sqlite`** (CGO-free); keep `CGO_ENABLED=0` builds
  working — goreleaser builds with it.
- **`internal/pihost` embeds `pihost.mjs` with `go:embed`** and writes it to disk
  at install time; it is lockstep with the binary, so never ship it separately.
- **README is the user-facing contract.** Every flag, tool, env var and slash
  command is documented there; adding or changing one without updating
  `README.md` (and usually `config.toml.example`) is considered incomplete.
- **Status docs are maintained by hand**: when landing a harness-level
  capability, update the corresponding row in `docs/harness-capability-matrix.md`
  (it explicitly says so). Larger features start as `tasks/prd-*.md` and get a
  `tasks/spec-*.md` before implementation.

## Adding things (observed patterns)

- **New built-in tool**: implement `agentcore.AgentTool` (`Name`, `Description`,
  `Schema` returning an inline JSON Schema, `ExecutionMode`, `Execute`) as
  `internal/agenttool/<name>_tool.go`; validate args through the registry rather
  than hand-parsing; register it in `run.BuiltinTools`; add the name to the
  README tool table and think about `--allowed-tools` docs.
- **New provider / model preset**: extend `internal/provider/presets.go` plus the
  resolution logic in `infer.go`/`resolve.go`; keys are referenced by env-var
  name only and are never embedded or logged.
- **New slash command**: `internal/runtime/slashcommand.go` (model/runtime) and
  `internal/cli/prompts/registry.go` (CLI-visible, used by the REPL). The host
  mirrors the same builtins in `internal/agenthost/commands_registry.go` (the
  TUI does not import `internal/cli/prompts`), so a new builtin has to be added
  in both places and registered in `implementedByTUI` in
  `internal/cli/tui/commands.go`: `/help` and completion list only the builtins
  the TUI implements, plus the TUI-only `/rebuild` and `/memory`, and a
  REPL-only builtin typed in the TUI is refused with "unsupported in the TUI".
- **Tool ↔ front-end interaction panels**: a tool reaches the attached
  front-end through `agentcore.ToolSession` (`ToolView{Kind, Text, Data}` out,
  `ToolInput{Kind, Data}` in), taken from the context so `AgentTool.Execute`
  keeps its signature. `Kind`/`Data` are agreed between the tool and the
  front-end only: the host never interprets them, and a front-end renders the
  kinds it knows and falls back to `Text` for the rest. Tool progress is not an
  event frame — there is no `ToolUpdate` on the host event face.
- **New layer between CLI and runtime**: put the contract in
  `internal/cli/host.go` (interfaces) and the assembly in `internal/cli/run`; the
  TUI's own state and assembly live in `internal/agenthost`, so `repl` and
  `headless` keep using one wiring path.
