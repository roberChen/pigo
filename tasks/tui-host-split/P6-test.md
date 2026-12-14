# P6 测试方案：清理与守卫

> 权威来源：`tasks/spec-tui-host-split.md` §8 P6 的验收与 allow/deny 表。
> 配套开发方案：[P6-dev.md](P6-dev.md)。

## 1. 测试目标

1. `internal/cli/tui` 生产 imports 恰好落在最终集合：10 allow + 14 禁止（`TestLayers`）。
2. 全量逐 ID 守卫：G01–G23（G06/G12 例外形式）任何一条被删都报警，且"放错包"也能发现。
3. §4.8 的接线符号真的搬进 `internal/agenthost`（grep 守卫）。
4. 既有测试全部仍在：`TestAskPanel*` 15 条、`TestAskViaChannelRoundTrip`、`TestAskRearm` 等。
5. 文档更新到位（`AGENTS.md`、`README.md`、`docs/harness-capability-matrix.md`、`CHANGELOG.md`）。

## 2. 测试清单

| 测试 / 守卫 | 强制? | 位置 | 断言要点 |
|---|---|---|---|
| `TestLayers` | 强制名 | `internal/cli/tui/layers_test.go` | `exec.CommandContext` + 超时 + 继承环境；`go list -f '{{join .Imports "\n"}}' .`（cwd 是包目录）；取 `.Imports`（生产，不含 `TestImports`）；分三类：a 标准库豁免（无 `.` 的第一段；注意 `clipimage.go` 的 stdlib `runtime` 按 a 豁免）；b 外部包含 `.` 且非 `github.com/roberChen/pigo/` → 精确匹配 6 条外部 allow；c 内部包 `github.com/roberChen/pigo/internal/` → 取后半段**精确相等**匹配 10 allow、拒绝 14 deny；**自带正/负例**（一个 allowed 包应通过、一个 deny 包应失败）|
| `toolcard` 常量测试 | 建议（如 `TestToolNamePrefix`）| `internal/cli/tui/toolcard_test.go` | TUI 本地常量值 == mcp 包的 `ToolNamePrefix`（一条守住即可）|
| （守卫）G 全量逐 ID | 强制（命令）| — | 对 `id in 01 02 03 04 05 07 08 09 10 11 13 14 15 16 17 18 19 20 23`（排除 06/12）断言 `-list "^TestG${id}_" \| grep -c "^TestG${id}_" > 0` |
| （守卫）按包分组逐名 | 强制（命令）| — | tui 组 9 个 + agenthost 组 14 个，按完整名 `^name$` |
| （守卫）§4.8 接线 grep | 强制（命令）| — | `DispatchSessionStart`、`DispatchUserPromptSubmit`、`InstallSeams`、`TodoReminders`、`NewEventNotifier` 各在 `internal/agenthost/` 至少 1 处 |
| （守卫）G06 常驻 | 强制（命令）| — | `TestAskPanel` 计数恒等 15；`TestAskViaChannelRoundTrip`、`TestAskRearm` 存在 |
| （守卫）G12 repl | 强制（命令）| — | `go test ./internal/cli/repl/` 全绿；`-list . \| grep '^Test'` 非空 |

## 3. G 矩阵映射（整体收口）

| G | 归属 | 守卫 |
|---|---|---|
| G01 | P3/agenthost | `TestG01` |
| G02 | P3/tui | `TestG02` |
| G03 | P3/agenthost | `TestG03` |
| G04 | P3/agenthost | `TestG04` |
| G05 | P3/agenthost | `TestG05` |
| G06 | P2+P3/tui | `TestAskPanel*`（15）+ `TestAskViaChannelRoundTrip` + `TestAskViaPrompterTool` + `TestAskRearm` |
| G07 | P3/agenthost | `TestG07` |
| G08 | P3/agenthost | `TestG08` |
| G09 | P3/agenthost | `TestG09` |
| G10 | P4/agenthost + P5/tui | `TestG10_Matrix`、`TestG10_Slash`（agenthost）+ `TestG10_SkillBlocked`（tui）|
| G11 | P3/agenthost | `TestG11` |
| G12 | P5/repl | `go test ./internal/cli/repl/` |
| G13 | P3/agenthost | `TestG13` |
| G14 | P3/agenthost + tui | `TestG14_ReplayStart`（host）+ `TestG14_SwapSession`（tui）|
| G15 | P3+P4/agenthost | `TestG15_P3_AutoReload` + `TestG15_P4_OverridePending` |
| G16 | P4/agenthost | `TestG16_ConfigApply`/`ComposePrompt`/`SessionView`/`FetchModels` |
| G17 | P4/agenthost | `TestG17_Projection` |
| G18 | P4+P5/tui | `TestG18_Picker` + `TestG18_Projection` |
| G19 | P4+P5/agenthost+tui | `TestG19_Host` + `TestG19_SkillDetail` + `TestG19_Render` |
| G20 | P4/agenthost | `TestG20_ReportGolden` |
| G21 | P7/agenthost | `TestG21_*`（P7 加入）|
| G22 | P7/agenthost + tui | `TestG22_Degrade` + `TestG22_Render`（P7 加入）|
| G23 | P3/agenthost | `TestG23_Wiring` |

> **G21/G22 不属 P6**（P7 才加）。P6 的 `id` 循环里没有 `21 22`；若 P7 已并行落地，按 P7 验收补跑。

## 4. 夹具 / 测试钩子

- `TestLayers` 不依赖任何 fake；`go list` 的输出就是断言输入。正/负例用**规则函数**直接测（喂入假 import 名）。
- 其余全是命令守卫，无需夹具。

## 5. 存在性守卫（spec 原文）

```bash
go test ./internal/cli/tui/ -list '^TestLayers' | grep -q '^TestLayers' || { echo "missing TestLayers"; exit 1; }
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
for id in 01 02 03 04 05 07 08 09 10 11 13 14 15 16 17 18 19 20 23; do
  n=$(go test ./internal/agenthost/ ./internal/cli/tui/ -list "^TestG${id}_" | grep -c "^TestG${id}_" || true)
  test "$n" -gt 0 || { echo "missing G$id"; exit 1; }
done
for sym in DispatchSessionStart DispatchUserPromptSubmit InstallSeams TodoReminders NewEventNotifier; do
  grep -rq "$sym" internal/agenthost/ || { echo "missing wiring: $sym"; exit 1; }
done
test "$(go test ./internal/cli/tui/ -list '^TestAskPanel' | grep -c '^TestAskPanel')" -eq 15 \
  || { echo "G06 ask panel tests changed"; exit 1; }
go test ./internal/cli/tui/ -list '^TestAskViaChannelRoundTrip$' | grep -qx '^TestAskViaChannelRoundTrip$' \
  || { echo "missing TestAskViaChannelRoundTrip"; exit 1; }
```

## 6. 验收命令（spec §8 P6）

```bash
go build ./... && go vet ./... && go test -race ./...
go test ./internal/cli/tui/ -list '^TestLayers' | grep -q '^TestLayers' || { echo "missing TestLayers"; exit 1; }
go test ./internal/cli/repl/                                      # G12：REPL 未波及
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
go test ./internal/agenthost/ ./internal/cli/tui/ -list '^$' >/dev/null || { echo "build failed"; exit 1; }
for id in 01 02 03 04 05 07 08 09 10 11 13 14 15 16 17 18 19 20 23; do
  n=$(go test ./internal/agenthost/ ./internal/cli/tui/ -list "^TestG${id}_" | grep -c "^TestG${id}_" || true)
  test "$n" -gt 0 || { echo "missing G$id"; exit 1; }
done
go test ./internal/cli/tui/ -list '^TestAskRearm$' | grep -qx '^TestAskRearm$' || { echo "missing TestAskRearm"; exit 1; }
for sym in DispatchSessionStart DispatchUserPromptSubmit InstallSeams TodoReminders NewEventNotifier; do
  grep -rq "$sym" internal/agenthost/ || { echo "missing wiring: $sym"; exit 1; }
done
test "$(go test ./internal/cli/tui/ -list '^TestAskPanel' | grep -c '^TestAskPanel')" -eq 15 \
  || { echo "G06 ask panel tests changed"; exit 1; }
go test ./internal/cli/tui/ -list '^TestAskViaChannelRoundTrip$' | grep -qx '^TestAskViaChannelRoundTrip$' \
  || { echo "missing TestAskViaChannelRoundTrip"; exit 1; }
go test ./internal/cli/tui/ -run '^TestLayers'
```

## 7. 回归保护

- `go test -race ./...` 全绿。
- 文档检查（人工/CI）：
  - `docs/harness-capability-matrix.md` 更新了对应能力行。
  - `AGENTS.md` 的 layout 表有 `internal/agenthost` 行。
  - `README.md` / `AGENTS.md` 记了 §4.9 的通用能力（工具→前端交互面板，`Kind`/`Data` 工具自定）。
  - `CHANGELOG.md` 记了 `ToolUpdate` 事件被移除（对第三方前端是 breaking change；对用户无可感知变化）。

## 8. 本阶段不测什么

- G21/G22（工具交互面）→ P7。
- 执行语义/渲染细节 → 各前序阶段已覆盖。

## 9. 假绿 / 假红陷阱

- **假绿（`TestLayers`）**：规则写错（如前缀匹配）后"全部通过"——必须带正/负例自检。
- **假绿（`TestLayers`）**：用 `TestImports` 而不是 `.Imports` → 测试文件里的旧 import 让测试假红；反过来若取错字段让 deny 项漏检则假绿。
- **假红**：把 stdlib `runtime`（`clipimage.go`）判为 deny 的 `internal/runtime`。
- **假绿（G 全量逐 ID）**：只按名字在单个包 `-list`，会漏"放错包"——必须按包分组用完整名 `^name$`。
- **假绿（grep 接线）**：符号在 `internal/agenthost/` 的注释里出现也算命中；实现时应确保是真实调用（必要时 grep 排除注释）。
- **假绿（G06 计数）**：`-list` 输出多一行 `ok`；用 `grep -c '^TestAskPanel'`（不用 `wc -l`）。
- **假红**：P7 并行落地时 `TestG21`/`TestG22` 已在仓库，但 P6 的 `id` 循环不含 21/22——这是预期，不是缺失。
