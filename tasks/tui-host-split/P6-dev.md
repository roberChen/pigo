# P6 开发方案：清理与守卫

> 权威契约：`tasks/spec-tui-host-split.md` §4.8（接线）、§8 P6 的 allow/deny 表与验收。
> 配套测试方案：[P6-test.md](P6-test.md)。
> 前置：P5 已合并。提交：独立 commit。

## 1. 目标 / 非目标

**目标**

1. 让 `internal/cli/tui` 的**生产 imports** 落到最终集合：**10 allow + 14 禁止**。
2. 新增 `internal/cli/tui/layers_test.go`（`TestLayers`）：用 `go list` 取生产 imports，按三类规则断言。
3. 收尾杂项：
   - `toolcard.go` 的 `mcp.ToolNamePrefix` → TUI 本地常量（值需与 mcp 包一致，一条测试守住）。
   - `agenthost` 装配时调一次 `builtinskills.IsVirtual` 冻结 `SkillRef.Builtin`（若 P4 还没冻结）。
   - host 里保留 `lastBtw`/`lastBtwBase` 字段并加注释"P5 后无 TUI 消费者"（**不删除**）。
4. 文档更新：`docs/harness-capability-matrix.md`、`AGENTS.md` layout 表（新增 `internal/agenthost`）、
   README / AGENTS 记 §4.9 的通用能力、CHANGELOG 记 `ToolUpdate` 事件被移除。
5. 全量逐 ID 守卫（`TestG01`–`TestG23`，G06/G12 例外）与 §4.8 接线 grep 守卫。

**非目标**

- 不改 `cli.Host`（`lastBtw` 相关的四个方法仍在）。
- 不删 `internal/cli/prompts` 包（REPL 仍在用；`repl/interactive.go:20`）；本阶段只让 `cli/tui` 不再 import 它。
- `agenthost` 的依赖不受 allow/deny 表约束（该表只约束 `cli/tui` 的生产 imports）。
- `skillmcp.go` 的 6 处 `[]mcp.ServerStatus` 已在 P3 完成，**不要再做一遍**。
- 工具交互面（P7）；执行语义（P3/P4 已做）。

## 2. 最终 allow/deny 集合（`internal/cli/tui` 生产 imports）

| 集合 | 成员 |
|---|---|
| 允许（10）| `agenthost` `agentcore` `provider` `agenttool` `compaction` `diag` `perf` `cli` `cli/ui` `selfupdate` |
| 必须消失（14）| `runtime` `session` `cli/run` `hooks` `trust` `memory` `plugin` `mcp` `builtinskills` `cli/prompts` `cli/headless` `cli/memstatus` `cli/status` `cli/perfcmd` |

规则（`layers_test.go`）：

1. `exec.CommandContext` + 超时 + 继承环境；失败时输出 `CombinedOutput`。
2. cwd 是包目录 → `go list -f '{{join .Imports "\n"}}' .`（不要写 `./internal/cli/tui`）。取 `.Imports`（不含 `TestImports`）。
3. 三类分别匹配（不能统一用前缀）：
   - **a. 标准库**：无 `.` 的第一段 → 豁免（注意 `clipimage.go:50` import 了 stdlib 的 `runtime`（`runtime.GOOS`），按本条豁免，与 deny 的 `internal/runtime` 不冲突）。
   - **b. 外部包**：含 `.` 且不以 `github.com/roberChen/pigo/` 开头 → 必须在显式 allow-set 里，**精确相等**；tui 当前恰好 6 条：
     `charm.land/bubbles/v2/key`、`charm.land/bubbles/v2/textarea`、`charm.land/bubbletea/v2`、
     `charm.land/lipgloss/v2`、`github.com/charmbracelet/glamour`、`github.com/charmbracelet/x/ansi`。
   - **c. 内部包**：以 `github.com/roberChen/pigo/internal/` 开头 → 取后半段后**精确相等**匹配 allow-set；
     **禁止前缀匹配**（否则 `cli` 吞掉 `cli/run`、`cli/status` 等 deny 项）。
4. 测试自带正/负例（一个本该通过的 allowed 包、一个本该失败的 deny 包），防规则写错后永远通过。

## 3. 实施顺序（决定 `layers_test.go` 何时落地）

1. 复核：`skillargs.go`/`skillmcp.go`/`slash.go` 已改用 `SkillInfo`/`SkillParam`/`CommandInfo`（P5）；
   `FindSkill` → `h.SkillDetail`、`IsVirtual` → `SkillRef.Builtin`（P4）。
2. 复核 `agenthost` 装配时冻结 `SkillRef.Builtin`（调一次 `builtinskills.IsVirtual`），此后 `builtinskills` 才移入禁止列表。
3. `toolcard.go` 的 `mcp.ToolNamePrefix` → TUI 本地常量（`toolcard.go:298,310`）；不要投影进 `ServerStatus.Name`。
   **加一条测试**守住常量值与 mcp 包一致。
4. 确认 tui 无 `cli/prompts`、`cli/headless`、`cli/memstatus`、`cli/status`、`cli/perfcmd` 等的残余 import。
5. 最后落 `layers_test.go` 并断言最终集合（10 allow + 14 禁止）。
6. 更新文档（见 §1 第 4 条）。
7. 跑 P6 验收。

## 4. 关键约束

- **不删除** `lastBtw`/`lastBtwBase`：`cli.Host`（`internal/cli/host.go:84-87`）要求四个方法，
  §2 不改 `cli.Host`，`cli/btw`/`cli/goal`/`cli/status` 都用；只在 host 里加注释。
- **不删** `internal/cli/prompts`；`agenthost` 也不 import 它（P3 已把实现搬进 host）。
- allow/deny 表只约束 `cli/tui` 的生产 imports；不是"仓库里删除这个包"，也不是 `agenthost` 的依赖。
- `layers_test.go` 断言**最终**集合（10/14），不是迁移前的 10/13。
- `compaction` 定案：token 估算保留在 UI（`contextmeter.go` 的流式增量需要），`TriggerDetail`/`Source` 走 DTO。
- `runtime` 的生产 import 在 P5 后应归零；`clipimage.go` 的 stdlib `runtime` 是允许的（规则 a）。
- 文档必须同步（`AGENTS.md` 是 pigo 自己的系统 prompt，改动要谨慎、只加 layout 行与 §4.9 说明）。

## 5. 验收命令（spec §8 P6）

```bash
go build ./... && go vet ./... && go test -race ./...
go test ./internal/cli/tui/ -list '^TestLayers' | grep -q '^TestLayers' || { echo "missing TestLayers"; exit 1; }
# 全量逐 ID 守卫：任何一条被删都报警（G12 例外，走 repl 检查）
go test ./internal/cli/repl/                                      # G12：REPL 未波及
# 按包分组，防止"放错包也全绿"
for name in TestNoSessionFieldAccess TestNoLiveFieldAccess TestUnsupported TestVisibleCommands \
            TestG10_SkillBlocked TestG14_SwapSession TestG18_Picker TestG18_Projection TestG19_Render; do
  go test ./internal/cli/tui/ -list "^$name$" | grep -qx "^$name$" \
    || { echo "missing tui/$name"; exit 1; }
done
for name in TestG10_Matrix TestG10_Slash TestG15_P3_AutoReload TestG15_P4_OverridePending \
            TestG16_ConfigApply TestG16_ComposePrompt TestG16_SessionView TestG16_FetchModels \
            TestG17_Projection TestG19_Host TestG19_SkillDetail TestG20_ReportGolden \
            TestG14_ReplayStart TestG23_Wiring; do
  go test ./internal/agenthost/ -list "^$name$" | grep -qx "^$name$" \
    || { echo "missing agenthost/$name"; exit 1; }
done
go test ./internal/cli/repl/ -list . | grep -q '^Test' || { echo "repl has no tests"; exit 1; }
# G06 的产物是 TestAskPanel*，不按 TestG06_ 命名
go test ./internal/agenthost/ ./internal/cli/tui/ -list '^$' >/dev/null || { echo "build failed"; exit 1; }
for id in 01 02 03 04 05 07 08 09 10 11 13 14 15 16 17 18 19 20 23; do
  n=$(go test ./internal/agenthost/ ./internal/cli/tui/ -list "^TestG${id}_" | grep -c "^TestG${id}_" || true)
  test "$n" -gt 0 || { echo "missing G$id"; exit 1; }
done
go test ./internal/cli/tui/ -list '^TestAskRearm$' | grep -qx '^TestAskRearm$' || { echo "missing TestAskRearm"; exit 1; }
# §4.8 的接线必须真的搬过去了（漏一条就是功能静默丢失）
for sym in DispatchSessionStart DispatchUserPromptSubmit InstallSeams TodoReminders NewEventNotifier; do
  grep -rq "$sym" internal/agenthost/ || { echo "missing wiring: $sym"; exit 1; }
done
# G06 常驻：P6 也要保证那 15 条还在
test "$(go test ./internal/cli/tui/ -list '^TestAskPanel' | grep -c '^TestAskPanel')" -eq 15 \
  || { echo "G06 ask panel tests changed"; exit 1; }
go test ./internal/cli/tui/ -list '^TestAskViaChannelRoundTrip$' | grep -qx '^TestAskViaChannelRoundTrip$' \
  || { echo "missing TestAskViaChannelRoundTrip"; exit 1; }
go test ./internal/cli/tui/ -run '^TestLayers'
```

## 6. 完成标志

- [ ] `TestLayers` 存在并通过（10 allow + 14 禁止，含正/负例自检）。
- [ ] `go test -race ./...` 全绿；P6 验收命令全绿。
- [ ] `toolcard.go` 无 `mcp` import（本地常量 + 值一致性测试）。
- [ ] `agenthost` 装配时冻结 `SkillRef.Builtin`。
- [ ] §4.8 的 5 个接线符号 grep 命中。
- [ ] `docs/harness-capability-matrix.md`、`AGENTS.md`、`README.md`、`CHANGELOG.md` 已更新。
- [ ] 全量 G01–G23（除 G06/G12 的命名形式）有守卫。

## 7. 常见错误

- 把 allow/deny 表套到 `agenthost` 或当成"删包" → 误解范围；它只约束 `cli/tui` 的生产 imports。
- 用前缀匹配内部包（`cli` 吞掉 `cli/run`）→ 漏检 deny。
- 忘了 `go list` 在包目录下要写 `.`，写成 `./internal/cli/tui` 会失败。
- 把 stdlib `runtime`（`clipimage.go`）当 deny 的 `internal/runtime` → 假红。
- 在 `toolcard.go` 留一个本地常量但值不一致 → 测试（value check）应守住。
- 删除 `lastBtw`/`lastBtwBase` → `cli.Host` 四个方法编译失败。
- 忘了更新 `AGENTS.md`/README/CHANGELOG → 按仓库约定算未完成。
- 忘了 `TestLayers` 的正/负例自检 → 规则写错后永远通过（假绿）。
