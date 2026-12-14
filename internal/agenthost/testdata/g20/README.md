# G20 report goldens

These five files were captured **from the old implementation** during P3, before
`internal/cli/tui/host.go` was deleted (spec §8 P3 / G20). P3 commits them
frozen; P4 adds `TestG20_ReportGolden`, which renders the host's four reports and
compares them here. Do not edit them again without a human reviewing the diff.

## Capture inputs (fixed)

- `PIGO_HOME` = a fresh temp dir; session store = a fresh temp dir.
- model `test-model`, provider `test-provider`, thinking `medium`,
  system prompt `system prompt`, `--approve` (trusted).
- session header: id `session-fixed`, created/updated `2024-01-02T03:04:05Z`.
- messages: one user `hello`, one assistant `hi there` (no usage).
- no skills, no plugins, no MCP servers, no memory store (disabled), no
  telemetry, cwd measured from the repo root.
- `perf` goldens were captured after `perf.Reset()` so no stage rows are present.

## Normalisations applied at capture time

P4 must apply the same two before comparing, because they are environment or
wall-clock values, not report content:

- the absolute working directory is replaced by `<CWD>` (it appears in `/status`
  under `project & environment` → `cwd:`);
- the `/perf` header fragment `(over …, snapshot …)` becomes
  `(over <span>, snapshot <clock>)` (the elapsed span and the wall clock at
  snapshot time cannot be compared).

Source paths at capture time: `cli/status.RunStatus`, `tui/host.go` `renderSession`,
`cli/memstatus.RunMemory`, `cli/perfcmd.RunPerf` (`perf` and `perf reset`).
