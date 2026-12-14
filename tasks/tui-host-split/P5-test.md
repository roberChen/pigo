# P5 测试方案：命令下沉

> 权威来源：`tasks/spec-tui-host-split.md` §8 P5、§9 的 G10（`TestG10_SkillBlocked`）、G12、G18（Projection）、
> G19（Render）。
> 配套开发方案：[P5-dev.md](P5-dev.md)。

## 1. 测试目标

1. 命令投影最终版（`TestVisibleCommands`）：过滤 REPL-only、追加 `rebuild`/`memory`、动态命令保留、
   `/status` 仍统计全量。
2. 未实现的 REPL-only 命令在 TUI 报 `ErrUnsupported` + `"unsupported in the TUI"`（`TestUnsupported`）。
3. `TestG18_Projection`、`TestG19_Render`、`TestG10_SkillBlocked`（tui）。
4. G10 的 host 半（`TestG10_Matrix`/`TestG10_Slash`）仍全绿。
5. REPL 未波及（`go test ./internal/cli/repl/`）。
6. `TestAskPanel*` 恒等 15、`TestAskViaChannelRoundTrip` 仍在。

## 2. 测试清单

| 测试名（强制）| 位置 | 断言要点 |
|---|---|---|
| `TestVisibleCommands` | `internal/cli/tui` | 表驱动：遍历 `Host.Commands()` 全量逐个断言在/不在投影；**另起若干条按名字逐一断言** `rebuild`、`memory`、`mcp`、`jobs`、`sh`、`trust` 在投影里（前两者不在注册表；后四条是"条目不进 `BuildSlashRegistry`、只由后装注册产出"——遍历差集发现不了漏项，必须按名断言，否则假绿）；再断言动态命令进入投影、`/status` 仍统计全量 |
| `TestUnsupported` | `internal/cli/tui` | 遍历 10 条 REPL-only 命令（`/copy /import /export /tree /rewind /fork /clone /dream /goal /btw`），断言 `Invoke` 返回 `ErrUnsupported` 且 UI 提示 `unsupported in the TUI`；动态命令不受影响 |
| `TestG18_Projection` | `internal/cli/tui` | 同一份 `Commands()` 在最终版下剔除 REPL-only 并追加 `rebuild`/`memory` |
| `TestG19_Render` | `internal/cli/tui` | `SkillParam.Syntax()` 与 runtime 逐参等价、渲染文本等价 |
| `TestG10_SkillBlocked` | `internal/cli/tui` | 两个压缩态的 UI 拒绝格：不产生 prompt、`Submit` 计数 0、UI 本地提示 `command unavailable: <op> in progress`（`<op>` 取 `Snapshot.Operation`）|
| （回归）`TestG10_Matrix` / `TestG10_Slash` | `internal/agenthost` | 仍全绿（P4 的 host 半）|
| （回归）`TestVisibleCommands_P3Identity` | — | **P5 应已删除**；守卫不再要求它 |

## 3. G 矩阵映射

| G | 阶段 | 本阶段负责 |
|---|---|---|
| G10 | P4/agenthost + P5/tui | `TestG10_SkillBlocked`（tui）；`TestG10_Matrix`/`TestG10_Slash` 由 P4 保持 |
| G12 | P5/repl | `go test ./internal/cli/repl/`（REPL 未波及）；另断言 repl 有测试（`-list . \| grep '^Test'`）|
| G18 | P4+P5/tui | `TestG18_Projection`（tui）；`TestG18_Picker` 由 P4 保持 |
| G19 | P4+P5/agenthost+tui | `TestG19_Render`（tui）；`TestG19_Host`/`TestG19_SkillDetail` 由 P4 保持 |

## 4. 夹具 / 测试钩子

- **`TestVisibleCommands`**：用 fake `Host` 或真实 host 的 `Commands()`；`implementedByTUI` 的 19 条与
  `tuiOnlyCommands` 的 2 条都要有显式断言（按名）。
- **`TestUnsupported`**：可直接调用 `h.Invoke(ctx, "/fork")` 或 model 的 `runSlash` 路径，断言错误与提示文案。
- **`TestG10_SkillBlocked`**：fake Host 进入 `OpAutoCompact` / `OpCompactAttempt`（通过 `Snapshot.Operation`），
  触发 `/skill <name>`，断言不产生 prompt、`Submit` 计数 0、本地提示。
- **`TestG19_Render`**：对同一组 `SkillParam` 分别用 `SkillParam.Syntax()` 与 `runtime` 逐参比较。

## 5. 存在性守卫（spec 原文）

```bash
go test ./internal/cli/repl/ -list . | grep -q '^Test' || { echo "repl has no tests"; exit 1; }
for name in TestUnsupported TestG18_Projection TestG19_Render TestG10_SkillBlocked; do
  go test ./internal/cli/tui/ -list "^$name$" | grep -qx "^$name$" || { echo "missing $name"; exit 1; }
done
go test ./internal/cli/tui/ -list '^TestVisibleCommands$' | grep -qx '^TestVisibleCommands$' \
  || { echo "missing TestVisibleCommands (P3 的 _P3Identity 不能顶替)"; exit 1; }
for n in TestG10_Matrix TestG10_Slash; do
  go test ./internal/agenthost/ -list "^$n$" | grep -qx "^$n$" || { echo "missing $n"; exit 1; }
done
test "$(go test ./internal/cli/tui/ -list '^TestAskPanel' | grep -c '^TestAskPanel')" -eq 15 \
  || { echo "G06 ask panel tests changed"; exit 1; }
go test ./internal/cli/tui/ -list '^TestAskViaChannelRoundTrip$' | grep -qx '^TestAskViaChannelRoundTrip$' \
  || { echo "missing TestAskViaChannelRoundTrip"; exit 1; }
```

## 6. 验收命令（spec §8 P5）

```bash
go build ./... && go vet ./... && go test -race ./...
go test ./internal/cli/repl/                                      # REPL 未波及
go test ./internal/cli/repl/ -list . | grep -q '^Test' || { echo "repl has no tests"; exit 1; }
go test ./internal/agenthost/ -run '^TestG10_'
go test ./internal/cli/tui/ -run '^TestVisibleCommands|^TestUnsupported|^TestG18_Projection|^TestG19_Render|^TestG10_SkillBlocked'
test "$(go test ./internal/cli/tui/ -list '^TestAskPanel' | grep -c '^TestAskPanel')" -eq 15 \
  || { echo "G06 ask panel tests changed"; exit 1; }
go test ./internal/cli/tui/ -list '^TestAskViaChannelRoundTrip$' | grep -qx '^TestAskViaChannelRoundTrip$' \
  || { echo "missing TestAskViaChannelRoundTrip"; exit 1; }
for name in TestUnsupported TestG18_Projection TestG19_Render TestG10_SkillBlocked; do
  go test ./internal/cli/tui/ -list "^$name$" | grep -qx "^$name$" || { echo "missing $name"; exit 1; }
done
go test ./internal/cli/tui/ -list '^TestVisibleCommands$' | grep -qx '^TestVisibleCommands$' \
  || { echo "missing TestVisibleCommands (P3 的 _P3Identity 不能顶替)"; exit 1; }
for n in TestG10_Matrix TestG10_Slash; do
  go test ./internal/agenthost/ -list "^$n$" | grep -qx "^$n$" || { echo "missing $n"; exit 1; }
done
```

## 7. 回归保护

- `go test -race ./...` 全绿。
- `go test ./internal/cli/repl/` 全绿（REPL 未动）。
- P4 的 G 项全部仍绿（G10 host 半、G15_P4、G16、G17、G18_Picker、G19 host 半、G20）。
- `TestAskPanel*` 15 条、`TestAskViaChannelRoundTrip`、`TestAskViaPrompterTool`、`TestAskRearm` 仍存在且绿。
- `TestVisibleCommands_P3Identity` 已删（不再要求）。

## 8. 本阶段不测什么

- 依赖边界 / allow-deny 集合 / `TestLayers` / grep 守卫 → P6。
- 工具交互面（G21/G22）→ P7。
- 命令的执行语义（`Invoke` 门禁、`/compact`、`/mcp` 等）→ P3/P4 已覆盖。

## 9. 假绿 / 假红陷阱

- **假绿（`TestVisibleCommands`）**：只遍历 `Host.Commands()` 的差集 → `mcp`/`jobs`/`sh`/`trust` 不在
  `BuildSlashRegistry`，漏项发现不了。**必须按名字断言** 6 条（`rebuild`、`memory`、`mcp`、`jobs`、`sh`、`trust`）。
- **假绿**：用 `TestVisibleCommands_P3Identity` 顶替 `TestVisibleCommands`（守卫用完整名 `^TestVisibleCommands$`）。
- **假绿（`TestUnsupported`）**：只测 `Invoke` 返回错误，不测 UI 文案 `unsupported in the TUI`。
- **假红**：`-run '^TestVisibleCommands'` 会同时匹配 `_P3Identity`；确认后者已删。
- **假红（`TestG19_Render`）**：逐参比较时忘了比较 `Rest`/`Default` 字段。
- **假绿（`TestG10_SkillBlocked`）**：只看"没产生 prompt"，不检查 `Submit` 计数 0 与提示文案。
