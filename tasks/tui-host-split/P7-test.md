# P7 测试方案：工具交互面

> 权威来源：`tasks/spec-tui-host-split.md` §8 P7 的验收、§9 的 G21/G22、D19。
> 配套开发方案：[P7-dev.md](P7-dev.md)。

## 1. 测试目标

1. 附着握手三格（G21 H1/H2/H3）：自动附着、等满超时、`ToolStart` 回调内同步附着不 `ErrNoSuchCall`。
2. 工具交互面（G21 ①–⑧）：框架无关（假 Kind）、conflating、进程内字节透传、`Detach` 后语义、
   重复/结束附着、`AttachTool` 与 `End()` 并发、`onUpdate` 桥、`Send` 无读者不阻塞、发布失败撤登记。
3. 无附件三格（G22①）与关停（G22③④⑤）；TUI 未知 Kind 降级渲染（G22②）。
4. D19 的 AST 守卫 `TestP7_NoToolNames`。

## 2. 测试清单

| G | 测试函数名（强制）| 位置 | 断言要点 |
|---|---|---|---|
| G21 H1 | `TestG21_AutoAttach` | `internal/agenthost` | 工具调 `WaitAttached(ctx, 1s)`，测试在 `ToolStart` 之后 **200ms** 才附着 → 返回 `true` 且进入交互路径 |
| G21 H2 | `TestG21_*`（可并入 `TestG21_AutoAttach` 或单列）| `internal/agenthost` | 不附着 → 返回 `false` 且 **elapsed ≥ d**；**上界不设墙钟阈值**（永久阻塞会撞 `-timeout`）|
| G21 H3 | `TestG21_AttachRace` | `internal/agenthost` | 测试在 `ToolStart` 回调里**同步**调 `AttachTool` → 不返回 `ErrNoSuchCall`（守"登记先于 `ToolStart`"）|
| G21 | `TestG21_Interact` | `internal/agenthost` | 用两个**假的** Kind（`"alpha"`/`"beta"`）驱动，断言 host 对二者行为完全一致（不读 Kind、不读 Data）。① `Attached()==false` 时 `Recv` **立刻** `ErrDetached`（语义断言：传 1 小时 deadline，正常实现应在此之前返回；不断言具体毫秒）；`Send` 不报错、不阻塞、不 panic；② 附着后 `Send` 推 `Views`，**缓冲 1 + 覆盖**（连发 100 条，收端只见最新一条，`ToolViewFrame.Seq` 严格单调且由 host 分配）；③ `Recv` 收到 `ToolInput` 的 `Data` 里 `[]byte` **原样**出来（不是 base64）；另有一条 `json.Marshal` 单测；④ `Detach()` 返回后：`ToolAttachment.Send → ErrDetached`、`ToolSession.Send → no-op 不 panic`、`Recv → ErrDetached`、`Views` 与 `Detached()` 都已关闭（并发 `Detach`×3 + `att.End()`：`-race` 不 panic 且各只关一次；`Detach` 返回后立即再发 100 次 `Send` 不得 panic——`once.Do` 包住整个关闭）；⑤ 重复附着 → `ErrAttached`；call 结束 → `ErrNoSuchCall`；`AttachTool` 与 `att.End()` 并发（`-race` 循环 1000 次）→ 要么 `ErrNoSuchCall`、要么拿到会被立刻关闭的附件，不得"附着成功但没人关"；⑥ `onUpdate` 桥 + conflating：(a) 有屏障（每次 partial 后先读走一帧再 emit）→ 不认领 session 的工具 emit 3 次 ⇒ 3 帧 `Kind==""`、Seq 1,2,3；(b) 无屏障（连发 3 次后一次性读）⇒ 只读到 **1 帧**且是**第 3 次**的内容（Text 与 Seq 都等于最后一次）；认领了（`holder.Claimed()==true`）的工具 → 不桥接（收到次数与 `Send` 次数一致，不翻倍）；工具在首个 `onUpdate` 之后才取 session → 第一帧走桥接、之后不桥接（不丢内容）；⑧ `Send` 在无读者时不阻塞（同一 goroutine 连发 1000 条后继续往下执行）|
| G21⑦ | `TestG21_PublishFail` | `internal/agenthost`（白盒）| `emit` 失败即撤登记：① `Execute` 没被调用；② `len(h.attachments)==0`；③ 被 stash 的附件 `views`/`detachedCh` 都已关闭；④ 结果 `IsError=true` 且文本含 `aborted before execution`。**不要**用"cancel run ctx"制造失败（不确定）|
| G22① | `TestG22_Degrade` | `internal/agenthost` | 无附件三格（别混）：(a) 不调 `ToolSessionFromContext` 的普通工具 → **零额外等待**，`ToolEnd.Result` 含文本；(b) 调了但 `ok==false`（不登记附件）→ 立即走非交互、零等待、不 panic；(c) 拿到 session 的工具 → `WaitAttached` 等满 `d` 后返回 `false`、走非交互路径，断言 **elapsed ≥ d** 且结果仍完整；上界不设墙钟阈值。**别把 (b)(c) 混成一格**，也别说 (c) "没有额外等待"（等待是契约的一部分，只要求有界）；同时覆盖关停检查：③ 工具卡在 `Recv` 时 `Close` 必须完成（预算内返回、`Recv` 得 `ErrDetached`、`Views` 关闭、无 goroutine 泄漏）；④ `AttachTool` 在 `closing` 时返回 `ErrClosed`；⑤ `ToolEnd` 到达时 `Views`/`Detached()` 已关闭、再 `AttachTool` 得 `ErrNoSuchCall`（`att.End()` 在 `ToolExecutionEndEvent` 之前）|
| G22② | `TestG22_Render` | `internal/cli/tui` | 用 fake 消费者喂 `ToolView{Kind:"nope", Text:"hi"}`，断言渲染出 `"hi"`（契约要求降级，不得丢弃）|
| D19 | `TestP7_NoToolNames` | `internal/agenthost` | `go/ast` 解析 `internal/agenthost` 全部生产 `.go`（跳过 `_test.go`）：①结构判据——禁止 `x.Name == "..."`/`x.ToolName == "..."`/`switch call.Name { case "..." }`（`ToolName` 或 `call.Name` 选择子 vs 字符串字面量/常量）；②字面量 denylist（窄）——`bash bash_output kill_bash bash_jobs read view_image write edit multiedit grep find webfetch websearch todo task task_output memory_search`；**不收 `mcp`/`terminal`**；不扫 `agentcore`；不子串匹配、不扫注释；具名类型枚举豁免、无显式命名类型的常量照扫 |

## 3. G 矩阵映射（P7）

| G | 阶段 | 本阶段负责 |
|---|---|---|
| G21 | P7/agenthost | `TestG21_Interact`、`TestG21_AutoAttach`、`TestG21_AttachRace`、`TestG21_PublishFail`（H1/H2/H3 为附着握手；②③④⑤⑥⑧ 并入 `TestG21_Interact`，⑦ 为 `TestG21_PublishFail`）|
| G22 | P7/agenthost + tui | `TestG22_Degrade`（agenthost）+ `TestG22_Render`（tui）|
| D19 | P7/agenthost | `TestP7_NoToolNames` |

## 4. 夹具 / 测试钩子

- **两个假 Kind**：`"alpha"`/`"beta"` 驱动同一套工具交互路径；断言 host 行为一致（不读 Kind/Data）。
- **附着握手**：测试在 `ToolStart` 之后 200ms 附着（`TestG21_AutoAttach`）或在 `ToolStart` 回调里同步附着
  （`TestG21_AttachRace`）。
- **`TestG21_PublishFail`**（白盒，spec 说"做法见表下注"）：让执行器的 `emit` 在登记后失败，断言撤登记。
- **`TestG22_Render`**：fake 消费者喂 `ToolView{Kind:"nope", Text:"hi"}`。
- **手工冒烟**：交互工具面板在 run 中可用、`Detach` 后按键还回 composer、`ToolEnd` 后状态清理。

## 5. 存在性守卫（spec 原文）

```bash
for name in TestG21_Interact TestG21_AutoAttach TestG21_AttachRace TestG21_PublishFail TestG22_Degrade; do
  go test ./internal/agenthost/ -list "^$name$" | grep -qx "^$name$" || { echo "missing $name"; exit 1; }
done
go test ./internal/cli/tui/ -list '^TestG22_Render$' | grep -qx '^TestG22_Render$' \
  || { echo "missing TestG22_Render"; exit 1; }
go test ./internal/agenthost/ -list '^TestP7_NoToolNames$' | grep -qx '^TestP7_NoToolNames$' \
  || { echo "missing TestP7_NoToolNames"; exit 1; }
```

## 6. 验收命令（spec §8 P7）

```bash
go build ./... && go vet ./... && go test -race ./...
go test -race ./internal/agenthost/ -run '^TestG21_|^TestG22_'
for name in TestG21_Interact TestG21_AutoAttach TestG21_AttachRace TestG21_PublishFail TestG22_Degrade; do
  go test ./internal/agenthost/ -list "^$name$" | grep -qx "^$name$" || { echo "missing $name"; exit 1; }
done
go test ./internal/cli/tui/ -list '^TestG22_Render$' | grep -qx '^TestG22_Render$' \
  || { echo "missing TestG22_Render"; exit 1; }
go test ./internal/agenthost/ -run '^TestP7_NoToolNames$' \
  || { echo "出现具体工具名分支"; exit 1; }
go test ./internal/agenthost/ -list '^TestP7_NoToolNames$' | grep -qx '^TestP7_NoToolNames$' \
  || { echo "missing TestP7_NoToolNames"; exit 1; }
```

## 7. 回归保护

- `go test -race ./...` 全绿。
- P3 的 `Close` 七步与 `buildConfig` 装配点未被破坏（P7 只加 `OnToolCall` 一处）。
- 已有 G 项（G01–G23）全绿。

## 8. 本阶段不测什么

- 任何具体工具（bash/terminal/...）的功能 → 不属框架。
- 跨进程交互面（`Data` 的 JSON 编码只做一条 `json.Marshal` 单测，不断言跨进程往返）。
- P4–P6 的读侧/命令面。

## 9. 假绿 / 假红陷阱

- **假绿（G21 H1/H2 墙钟）**：用 `< 1.2s` 这类上界 → 调度抖动假红；用**下界** `elapsed ≥ d`，上界交给 `-timeout`。
- **假绿（G21 ①④）**：`Recv` 传短 deadline，看不出"立刻 `ErrDetached`"与"阻塞到 ctx 结束"的区别；
  要传 **1 小时** deadline。
- **假绿（G21⑥ conflating）**：写成"收 3 帧" → 那是"有屏障"格；无屏障格必须只读到 1 帧（第 3 次内容）。
- **假绿（G21⑤）**：`AttachTool` 与 `End()` 并发循环次数太少 → 竞争检测不出；`-race` × 1000。
- **假绿（G22①）**：把 (b)(c) 混成一格，或写成"没有额外等待" → (c) 的等待是契约，必须断言 `elapsed ≥ d`。
- **假绿（G21 框架无关）**：只用一个 Kind 测或断言 Kind 名 → 要两个假 Kind 且断言行为一致。
- **假绿（D19）**：用 grep 查工具名 → 原始字符串、常量间接、拼接都会假绿；必须 AST。
  且 `terminal`/`mcp` 不入 denylist（会误报）。
- **假红（D19）**：把 `internal/agentcore` 的 `selfDescribingTools` 也算进 → 第一天就红；守卫范围是 `agenthost`。
- **假红（G22②）**：`TestG22_Render` 放错包（应在 `internal/cli/tui`）。
- **假绿（G22③）**：只断言 `Close` 返回，不检查 `Recv` 得 `ErrDetached`、`Views` 关闭、无 goroutine 泄漏。
