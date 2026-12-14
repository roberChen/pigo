# P5 开发方案：命令下沉（不删共享注册表，做唯一投影）

> 权威契约：`tasks/spec-tui-host-split.md` §4.3（visibleCommands/`replOnly`）、§8 P5。
> 配套测试方案：[P5-test.md](P5-test.md)。
> 前置：P4 已合并。提交：独立 commit。

## 1. 目标 / 非目标

**目标**

1. `visibleCommands(commands []CommandInfo) []CommandInfo` 从 P3 的恒等版改成**最终投影**：
   **过滤后的注册表 ∪ TUI-only 条目**。
2. 三处消费者改用投影：①`/help`；②补全；③`runSlash` fallback 对未实现命令报 `"unsupported in the TUI"`。
3. 把剩余的 `runtime.Skill`/`runtime.SkillParam`/`runtime.SplitArgs`/`runtime.SkillParams`/`runtime.SkillParamArgs`
   调用点 DTO 化 → `agenthost` 的纯值 helper。
4. 新增 `TestVisibleCommands`、`TestUnsupported`、`TestG18_Projection`、`TestG19_Render`、`TestG10_SkillBlocked`。
5. P3 的 `TestVisibleCommands_P3Identity` 随恒等版**删除**。

**非目标**

- **不删共享注册表**；REPL 真实实现 `/fork` `/clone` `/tree` `/rewind` `/export` `/import` `/copy`
  与 `/dream` `/goal` `/btw`，不动（`repl.go:386-438`, `:480-508`）。
- **不注入共享注册表**：`rebuild`/`memory` 是 TUI-only 元数据，不注册（否则 REPL `/help` 多两条）。
- 执行侧已在 P3 3a0 完成（`h.Invoke`、删 `Model.slash`、`runtime.SlashAction` → `Outcome.Action`），
  本阶段不重复。
- `SkillListing`/`ParamHint` 的实现搬迁已在 P4（P5 只复核调用点）。
- 不改 `Host` 接口（`Outcome.Action` 字段在 P1 已定义）。

## 2. 改动清单

### 2-1 `visibleCommands` 最终版（`internal/cli/tui`，如 `commands.go`）

```go
var implementedByTUI = map[string]bool{ /* 19 个已注册内置 */ }
var tuiOnlyCommands = []CommandInfo{
	{Name: "rebuild", Description: "rebuild the conversation context", SourceLabel: "builtin", TUIOnly: true},
	{Name: "memory",  Description: "inspect persistent memory",          SourceLabel: "builtin", TUIOnly: true},
}

func visibleCommands(commands []CommandInfo) []CommandInfo {
	out := make([]CommandInfo, 0, len(commands)+len(tuiOnlyCommands))
	for _, c := range commands {
		if c.SourceLabel != "builtin" || implementedByTUI[c.Name] {
			out = append(out, c)
		}
	}
	return append(out, tuiOnlyCommands...)
}
```

- `implementedByTUI` 的 19 个**已注册**内置：
  `help model models think effect skill mcp status session perf compact reload resume new trust sh jobs quit exit`。
- TUI-only（未注册）：`rebuild`、`memory`。
- 不实现（不在投影）：`/copy /import /export /tree /rewind /fork /clone /dream /goal /btw`；
  输入时报 `"unsupported in the TUI"`（`Invoke` 返回 `ErrUnsupported`）。
- **动态命令**（`SourceLabel != "builtin"`：plugin/user/settings/CLI/project）一律保留，走 `Invoke`，
  保持内建遮蔽与 hybrid `Text + Prompt`。
- **`/status` 不走投影**：`status.go:226-240` 从全量 `Slash().List()` 统计 `SourcePlugin`/`SourceUser`，
  语义不同；保留全量并单独固定 golden。

### 2-2 三处消费者

| 消费者 | 改动 |
|---|---|
| `/help` | 用 `visibleCommands(commands)`；`(source: ...)` 直接用 `TierLabel`（等价于 `registry.go:436-447` 的 `c.Tier.String()`）|
| 补全 | 遍历投影 |
| `runSlash` fallback | 对未实现命令报 `"unsupported in the TUI"` |

### 2-3 DTO 化（P5 全部剩余的点）

| 现状 | 替换为 |
|---|---|
| `skillargs.go` / `skillmcp.go` 的 `runtime.Skill`/`runtime.SkillParam` | `SkillInfo`/`SkillParam`（`slash.go` 已在 P3 3a0 换型）|
| `skillmcp.go:584` 的 `runtime.SplitArgs`（**唯一调用点**）| `agenthost.SplitArgs` 纯值 helper |
| `skillargs.go:61` 的 `runtime.SkillParams` | `agenthost.SkillParams(body string) []SkillParam` |
| `skillmcp.go:572` 的 `agenthost.SkillListing` | 复核调用点（实现 P4 已搬）|
| `skillmcp.go:265` 的 `ParamHint()` | 复核已改为 `SkillRef.Hint`（等价测试守住）|
| `model.go:1505` 的 `composeWithSkills` 调用点 | 复核已改调 `h.ComposePrompt(raw, sels)`（P4 完成）|
| `skillargs.go:103` 的 `runtime.SkillParamArgs` | `agenthost.SkillParamArgs(params []SkillParam, values []string) []string` |

**上表是 P6 让 `runtime` 归零的前提**，缺任何一项 `layers_test.go` 都会失败。

- `Outcome` 的 `Action bool` 对应 `SlashKind` 的 `SlashAction`（`runtime/slashcommand.go:172-179` 两值
  `SlashPrompt`/`SlashAction` 与 bool 一一对应）；已在 P1 定义。
- `Invoke` 的前置条件：只接受以 `/` 开头的行；非 `/` 输入直接走 `Submit`（现有 `ResolveOutcome` 对非命令
  返回 `Handled=false`，把裸输入交给 `Invoke` 会误报 `unknown command`）。

## 3. 实施步骤

1. 写 `visibleCommands` 最终版与 `implementedByTUI`/`tuiOnlyCommands`；把 P3 恒等版替换掉。
2. 三处消费者（`/help`、补全、`runSlash` fallback）接投影。
3. 删掉 `TestVisibleCommands_P3Identity`。
4. DTO 化表里的所有点；`SplitArgs`/`SkillParams`/`SkillParamArgs` 的纯值版放进 `agenthost`。
5. 写 `TestVisibleCommands`、`TestUnsupported`、`TestG18_Projection`、`TestG19_Render`、
   `TestG10_SkillBlocked`。
6. 跑 P5 验收。

## 4. 关键约束

- P5 结束后 **`internal/cli/tui` 生产 imports 里 `internal/runtime` 归零**（`go list -f '{{join .Imports "\n"}}' .`
  应查不到 `github.com/roberChen/pigo/internal/runtime`）。
- `rebuild`/`memory` **不在注册表**；遍历 `Host.Commands()` 的差集发现不了漏项，must 按名断言。
- `TUIOnly: true` 只标记元数据；不要把 TUI-only 条目注入 `cli/prompts` 共享注册表。
- `/status` 统计走全量（别改成投影）。
- `TestVisibleCommands` 必须存在；`TestVisibleCommands_P3Identity` 必须已删（且守卫里不再要求它）。
- 不要动 `repl`；`go test ./internal/cli/repl/` 必须绿。
- `TestAskPanel*` 恒等 15、`TestAskViaChannelRoundTrip` 仍存在。

## 5. 验收命令（spec §8 P5）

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

## 6. 完成标志

- [ ] 上述验收命令全绿；`go test -race ./...` 全绿。
- [ ] `visibleCommands` 最终版（过滤内建 + 追加 `rebuild`/`memory`），`TestVisibleCommands_P3Identity` 已删。
- [ ] TUI 生产 imports 无 `internal/runtime`。
- [ ] `TestVisibleCommands` 按名断言 `rebuild`/`memory`/`mcp`/`jobs`/`sh`/`trust` 在投影里。
- [ ] `/status` 仍统计全量。
- [ ] REPL 未受影响。

## 7. 常见错误

- 把 `rebuild`/`memory` 注入共享注册表 → REPL `/help` 多两条。
- 只遍历 `Host.Commands()` 的差集做断言 → 漏掉 `mcp`/`jobs`/`sh`/`trust`（它们不在 `BuildSlashRegistry`，
  只由后装注册产出），假绿。
- 忘了删 `TestVisibleCommands_P3Identity` → 恒等版与最终投影断言并存、误导后人；守卫只认 `^TestVisibleCommands$`，不会因此变红。
- 把 `/status` 也改成投影 → `SourcePlugin`/`SourceUser` 统计语义丢失。
- 在 P5 还去改 `composeWithSkills` 的调用路径（P4 已改完）→ 重复改动/冲突。
- 忘了 `skillmcp.go:584` 的 `runtime.SplitArgs`（唯一调用点）→ P6 `layers_test` 失败。
- `Invoke` 把非 `/` 输入当命令 → 裸 prompt 被误报 `unknown command`。
