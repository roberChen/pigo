# P7 开发方案：工具交互面

> 权威契约：`tasks/spec-tui-host-split.md` §4.9（工具交互面）、§4.6 第 2 步（关停先分离附件）、§8 P7、
> §9 的 G21/G22、D19。
> 配套测试方案：[P7-test.md](P7-test.md)。
> 前置：**P3 已合并**（`agentHost` 存在、`buildConfig(b)` 里 `ToolExecutorConfig` 装配点就位、`Close` 七步就位）。
> 与 P4–P6 无关（可并行；**不能与 P3 并行**）。提交：独立 commit。

## 1. 目标 / 非目标

**目标**

- 落地 in-process 工具的交互面：host 侧 `AttachTool`/`WaitAttached`/`Send`/`Detach`/`Views`/`End` 的
  broker 实现（P1 的 `AttachTool` 骨架换成真实实现）。
- 把工具执行与附件接线（一处）：`ToolExecutorConfig.OnToolCall` + 顺序调整（登记 → `ToolStart` → `Execute`）。
- 通用 `onUpdate` 桥（未取 session 的工具也有文本视图）。
- 关停先分离附件。
- TUI 侧：`ToolStart` 即附着、持续消费 `Views`、`ToolEnd` 后清理；`toolcard` 增加"可交互"态；
  未知 `Kind` 渲染 `View.Text`。
- 机械守卫 `TestP7_NoToolNames`：host 不得按工具名分支（D19）。

**非目标**

- **不碰任何工具的实现**（`bash`/`read`/`terminal` 等）；框架只认识形状（`Kind`/`Data` 由工具自定），不认识工具。
- **不再改 `agentcore`**：`ToolView`/`ToolInput`/`ToolSession`/`Holder`/`ToolCallAttachment`/`ErrDetached`
  已在 P1 落好；不改 `AgentTool.Execute` 签名。
- `agenttool` 不新增对 `agenthost` 的 import。
- 不把工具名投影进 `ServerStatus.Name` 或任何命令分派。

## 2. 改动面（不是"零改动"）

| 包 | 改动 |
|---|---|
| `agentcore` | **P1 已落好**；P7 不再改 |
| `agenttool` | (a) `ToolExecutorConfig` 加 `OnToolCall` 字段，类型是**函数** `func(call agentcore.AgentToolCall) agentcore.ToolCallAttachment`（nil 即旧行为；**不要**写成 `agentcore.ToolCallAttachment` 本身——字段要能存 `h.newToolCallAttachment` 这个方法值）；(b) 在已有 `onUpdate := func(partial)` 外面套一层"桥接 or 透传"；(c) 把"发 `ToolStart` → `Execute`"调成"登记附件 → 发 `ToolStart` → `Execute`" |
| `agenthost` | `interact.go` 的 broker 实现 |
| `tui` | `toolcard` 增加"可交互"态（第 5 步；与 P5 的命令投影无关）|

## 3. 5 步（唯一顺序）

| # | 步 | 内容 | 完成标志 |
|---|---|---|---|
| 1 | broker 与并发协议 | `attachments map[string]*attachment`（`agentHost` 字段）、`AttachTool` 真实实现、conflating 槽（缓冲 1 + 覆盖 + **host 分配** `Seq`）、`attachmentMu` + `sync.Once` 关闭协议（**锁内只做非阻塞 channel 操作**：抽旧帧 / 投新帧 / 两次 close；阻塞收发一律锁外）| G21 H1/H2、①④⑤⑧ |
| 2 | 与工具执行的接线 | **接线只有一处**：`buildConfig()` 里设 `cfg.Batch.ToolExecutorConfig.OnToolCall = h.newToolCallAttachment`（§4.9「接线」）。host **不**持有执行器的 `emit`（由 runtime 的 `emitFrom` 提供，`loop.go:309`），**不要**写 emit 适配器。执行器顺序：**登记 → `emit(ToolExecutionStartEvent)` → `Execute`**；登记时即建 holder；`att.Wrap(ctx)` 紧跟登记、在 `emit(ToolStart)` **之前**执行；在 `finalizeToolCall`（发 `ToolEnd`）**之前**调 `att.End()` 关闭附件（§4.9 的顺序段）。**"发布失败"的定义写死**：执行器的 `emit`（`agentcore.EmitFunc`，由 runtime 提供，**不是** host 的 `h.emit`）返回非 nil（成因：run ctx 已取消，或 stream 已关；**不是**等价关系，`Emit` 的 `select` 会随机选）。此时**不调 `Execute`**，`defer att.End()` 负责撤登记（`End()` 内部 `stateMu → attachmentMu`，锁内摘表 + 标 `ended`，解锁后 `shutdown()`），并沿用执行器既有的错误模型返回 `errorToolResult(call, "aborted before execution: "+err.Error()), false`（`tool_executor.go:65-67` 现在就是这个写法）。`executeToolCall` 仍返回 `(agentcore.ToolResultMessage, bool)`、仍不返回 Go error；包内形参按 §4.9「接线」加 `att agentcore.ToolCallAttachment`（不外溢到任何导出签名）。不得留下"已登记但永不执行"的僵尸附件（G21⑦ / `TestG21_PublishFail` 兜住）| G21 H3、⑤⑦ |
| 3 | **通用 `onUpdate` 桥** | 未取 session 的工具：`onUpdate(AgentToolResult)` → `agentcore.ToolView{Kind:"", Text: agentcore.ContentToText(partial.Content)}` 推进附件；取了 session 的工具跳过桥接（不双写）| G21⑥ |
| 4 | 关停 | §4.6 第 2 步的"先分离所有附件" | G22③ |
| 5 | 前端（TUI） | 收到 `ToolStart` 即 `AttachTool` 并持续消费 `Views`、`ToolEnd` 后清理（保证 2）。`toolcard` 增加"可交互"态：附着时按键改道给 `Send`、`Detach` 后还回 composer；**未知 `Kind` 渲染 `View.Text`** | `TestG22_Render`（`./internal/cli/tui/`）+ 手工冒烟 |

> `TestG21_AutoAttach` 归 `./internal/agenthost/`（host 侧 `WaitAttached` 用例），**不在第 5 步**。

## 4. 关键约束

- **框架无关性 D19**：host 不得按工具名分支——只认识形状（`Kind`/`Data`），不认识工具。
  由 `TestP7_NoToolNames`（AST）机械守住：
  - ①结构判据（主）：禁止 `x.Name == "..."` / `x.ToolName == "..."` / `switch call.Name { case "..." }` 这类
    以 `ToolName` 或 `call.Name` 选择子与字符串字面量（或字符串常量）比较的 AST 形状。
  - ②字面量 denylist（辅，窄）：`bash bash_output kill_bash bash_jobs read view_image write edit multiedit
    grep find webfetch websearch todo task task_output memory_search`。
    **不收 `mcp` 与 `terminal`**（`/mcp` 是命令、`terminal` 是例子里的 `Kind`，会误报；它们交给①兜住）。
  - 不扫 `agentcore`（`calldescription.go:49-64` 的 `selfDescribingTools` 是合法的跨工具策略）。
  - 范围：`internal/agenthost` 的全部**生产** `.go`（跳过 `_test.go`）；不做子串匹配、不扫注释；
    无显式命名类型的常量照扫，只豁免具名类型枚举（如 `OpMCP Operation = "mcp"`）。
- **附着顺序保证**：登记先于 `ToolStart`；`att.Wrap(ctx)` 在 `emit(ToolStart)` 之前；`att.End()` 在 `finalizeToolCall`
  之前。这样 `TestG21_AttachRace`（在 `ToolStart` 回调里同步 `AttachTool`）不会返回 `ErrNoSuchCall`。
- **同一 call 至多一个附件**：重复附着同一个 call → `ErrAttached`；`Detach()` 后 `attached` 标志不清零，
  再附着返回 `ErrAttached`；无此 call/已结束 → `ErrNoSuchCall`。
- **锁内只做非阻塞 channel 操作**（抽旧帧/投新帧/两次 close）；阻塞收发一律锁外。
- host 不持有执行器的 `emit`；不要写 emit 适配器。
- 取 session 的工具不走 `onUpdate` 桥（避免双写）。
- `ErrDetached` 仍来自 `agentcore`（P1 已定）。
- 新增 Go 文件按 `AGENTS.md` 写英文文件头注释。

## 5. 验收命令（spec §8 P7）

```bash
go build ./... && go vet ./... && go test -race ./...
go test -race ./internal/agenthost/ -run '^TestG21_|^TestG22_'
for name in TestG21_Interact TestG21_AutoAttach TestG21_AttachRace TestG21_PublishFail TestG22_Degrade; do
  go test ./internal/agenthost/ -list "^$name$" | grep -qx "^$name$" || { echo "missing $name"; exit 1; }
done
go test ./internal/cli/tui/ -list '^TestG22_Render$' | grep -qx '^TestG22_Render$' \
  || { echo "missing TestG22_Render"; exit 1; }
# 框架无关性 D19：AST 静态检查（grep 不可靠：原始字符串、常量间接、拼接都会假绿）
go test ./internal/agenthost/ -run '^TestP7_NoToolNames$' \
  || { echo "出现具体工具名分支"; exit 1; }
go test ./internal/agenthost/ -list '^TestP7_NoToolNames$' | grep -qx '^TestP7_NoToolNames$' \
  || { echo "missing TestP7_NoToolNames"; exit 1; }
```

## 6. 完成标志

- [ ] P7 验收命令全绿；`go test -race ./...` 全绿。
- [ ] `AttachTool` 骨架换成真实 broker；`WaitAttached` 三格（G21 H1/H2/H3）行为正确。
- [ ] `ToolExecutorConfig.OnToolCall` 是函数字段，按 `buildConfig` 一处接线。
- [ ] 执行器顺序：登记 → `ToolStart` → `Execute`；`att.End()` 在 `ToolEnd` 之前。
- [ ] 关停先分离所有附件（G22③）。
- [ ] TUI：`ToolStart` 附着、消费 `Views`、`ToolEnd` 清理；未知 `Kind` 渲染 `View.Text`。
- [ ] `TestP7_NoToolNames` 通过（`agenthost` 无工具名分支）。
- [ ] 手工冒烟通过（交互工具面板在 run 中可用、`Detach` 后按键还回 composer）。

## 7. 常见错误

- 把 `OnToolCall` 字段类型写成 `agentcore.ToolCallAttachment` 而非函数值 → 存不下 `h.newToolCallAttachment`。
- 在 host 里写 `emit` 适配器或持有执行器 `emit` → 与 runtime 的 `emitFrom` 冲突。
- 执行器先 `emit(ToolStart)` 后登记 → `TestG21_AttachRace` 返回 `ErrNoSuchCall`。
- `Detach()` 之后把 `attached` 清零、允许同一 call 重新附着 → 语义错（`attached` 不清零；再附着返回 `ErrAttached`）。
- 锁内做阻塞收发 → 死锁/竞争。
- 在 `agenthost` 里写 `call.Name == "bash"` 或 `switch call.Name { case "terminal": }` → `TestP7_NoToolNames` 红。
- 把 `terminal` 加进字面量 denylist 或把 `mcp` 加进去 → 误报（`/mcp` 是命令、`terminal` 是 Kind）。
- 把 `agentcore` 的 `selfDescribingTools` 也算进守卫 → 第一天就红（那不在范围内）。
- 未取 session 的工具也走 `onUpdate` 桥 → 双写。
- `Detach` 后不把按键还回 composer → 交互态卡死。
