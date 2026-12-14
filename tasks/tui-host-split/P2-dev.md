# P2 开发方案：Prompter 接线（只接 prompter）

> 权威契约：`tasks/spec-tui-host-split.md` §4.5（`Prompter`/`AskMsg`）、§8 P2。
> 配套测试方案：[P2-test.md](P2-test.md)。
> 前置：P1 已合并（`agenthost.Prompter`/`AskMsg` 类型存在）。提交：独立 commit。

## 1. 目标 / 非目标

**目标**

- 把 `askViaChannel(ch)` 换成一个实现 `agenthost.Prompter` 的 `channelPrompter{ch}`，
  `pump` 通过 `WithAskUser(ctx, p.Ask)` 使用它。
- **旧 `newRunSession` + 旧 pump 原样保留**；`Options`、`Run` 签名、`NewModel` **一律不动**。
- 新增 `question` 工具 → fake `Prompter` 的端到端测试（走**现有** pump 路径，不依赖 P3）。

**非目标（留给 P3 及以后）**

- 不把 `askCh` 改成长期（P2 仍是 per-run 的 `ch`）；不做"run 结束清空"；不关闭 `askCh`。
- 不动 `Options`/`Run`/`NewModel` 的签名（那是 P3 的 3a0）。
- 不改 `AgentContext`/`runtime` 的 `AskUserFunc`（`channelPrompter.Ask` 内部调 `agentcore.WithAskUser` 路径适配）。
- 不改 `host.go` 与 `Host` 接口；P2 唯一新增的生产 import `internal/agenthost` 在
  `internal/cli/tui/prompter.go`（为了满足 `agenthost.Prompter` 接口）；`bridge.go` 只是调用
  `p.Ask`（方法值，签名与 `agentcore.AskUserFunc` 相同），不需要 import `agenthost`。

## 2. 改动清单

| 文件 | 改动 |
|---|---|
| `internal/cli/tui/prompter.go`（新） | `channelPrompter{ch chan tea.Msg}`，实现 `agenthost.Prompter`：`Ask(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error)`。**保留 `askViaChannel` 全部逻辑**（`ask.go:377-...`：发送 `askMsg`、等 reply、ctx 取消）。可保留 `askViaChannel(ch)` 作为薄包装（`return newChannelPrompter(ch).Ask`）以减少测试改动，或把 `ask_test.go` 一起切过去 |
| `internal/cli/tui/bridge.go` | `startRun` **签名不变**；在 `ch := newEventChan()` 之后建 `p := newChannelPrompter(ch)`，再 `pump(agentcore.WithAskUser(ctx, p.Ask), ch, agentCtx, cfg, onEvent)`（`bridge.go:165-171`）|
| `internal/cli/tui/session.go` | **不改**：`startRun` 调用点（`session.go:673`）保持原样（`startRun` 内部自建 prompter，返回的 `ch` 不变）|
| `internal/cli/tui/ask_test.go` | 适配新的签名/构造方式（保持 `TestAskPanel*` 15 条与 `TestAskViaChannelRoundTrip` 全绿）|

> **口径（写死）**：`channelPrompter` 在 `bridge.startRun` 内创建（`ch` 在那里），
> `startRun` 与 `session.go` 的签名/调用点**都不改**；`session.go` 只透传既有参数。

## 3. 实施步骤

1. 在 `internal/cli/tui/prompter.go` 写 `channelPrompter`：从 `ask.go:377-395` 起把
   `askViaChannel` 的逻辑原样搬进 `Ask(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error)`
   （P2 期间通道仍是 per-run 的 tea 通道 `ch`，消息仍是 `questionAskedMsg`；P3 的 3a0 才换成长期
   `askCh` + `agenthost.AskMsg`）。`askViaChannel` 可保留为 `newChannelPrompter(ch).Ask` 的薄包装。
2. `bridge.go` 的 `startRun`：`ch := newEventChan()` 之后 `p := newChannelPrompter(ch)`，
   `pump(agentcore.WithAskUser(ctx, p.Ask), ...)`。
3. `session.go`：**不改**（`startRun` 内部自建 prompter，调用点保持原样）。
4. 适配 `ask_test.go`（及任何直接调用 `askViaChannel` 的测试）。
5. 新增 `TestAskViaPrompterTool`（见 [P2-test.md](P2-test.md)）。
6. 跑 P2 验收。

## 4. 关键约束

- **不碰** `Options`、`Run` 签名、`NewModel`、`NewRunSession` 的对外签名；P2 后测试包必须仍能编译
  （31 个 `NewModel` 调用、35 个 `Options{...}` 字面量不动）。
- `askCh` **不关闭**；`channelPrompter` 不做 run 结束清空。
- `Prompter` 是接口（spec §4.5）：`type Prompter interface { Ask(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error) }`，
  `channelPrompter` 是**唯一**实现。
- `question` 工具走现有 `askViaChannel`/`prompter` 路径，不新增第二 I/O 路径。
- `Prompter.Ask` 的签名与 `agentcore.AskUserFunc` 相同，`p.Ask` 可直接传给 `agentcore.WithAskUser`；
  不要改 `agentcore.AskUserFunc`。

## 5. 验收命令（spec §8 P2）

```bash
go build ./... && go vet ./...
go test -race ./internal/cli/tui/ -run '^TestAskPanel'
go test -race ./internal/cli/tui/ -run '^TestAskPanel' -v 2>&1 | grep -c '^=== RUN   TestAskPanel' | grep -qx 15
go test -race ./internal/cli/tui/ -run '^TestAskViaChannelRoundTrip$'
go test -race ./internal/cli/tui/ -run '^TestAskViaPrompterTool$'
go test ./internal/cli/tui/ -list '^TestAskViaChannelRoundTrip$' | grep -qx '^TestAskViaChannelRoundTrip$'
go test ./internal/cli/tui/ -list '^TestAskViaPrompterTool$' | grep -qx '^TestAskViaPrompterTool$'
```

## 6. 完成标志

- [ ] `TestAskPanel*` 恰好 15 条，全绿。
- [ ] `TestAskViaChannelRoundTrip`、`TestAskViaPrompterTool` 全绿。
- [ ] `Options`/`Run`/`NewModel` 签名未变；`git diff` 只含本阶段改动文件。
- [ ] `go test -race ./...` 全绿。

## 7. 常见错误

- 顺手把 `askCh` 改成长期或把 `Options` 搬进 `Spec` → 破坏 P2 的"小步"性质。
- `channelPrompter` 直接调 `askViaChannel` 又保留了旧 `ask.go` 里 `askViaChannel` 的 `ch` 写入路径，
  造成两处发送（重复 `askMsg`）。
- 忘记 ctx 取消（原 `askViaChannel` 里的 `select { case <-ctx.Done(): ... }` 逻辑漏搬）。
- 在 P2 就把 `m.slash` / `m.session` 改掉 → 测试包会大面积编不过。
