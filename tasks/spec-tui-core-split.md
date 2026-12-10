# TUI / Harness Core 拆分规格

> **状态：superseded。** 单进程解耦以 `tasks/spec-tui-host-split.md` 为准（它砍掉了本文的跨进程
> 信封协议、多 attach / owner-observer、会话级 Seq，事件直接复用 `agentcore.AgentEvent`）。
> 本文保留作为跨进程形态的设计参考：若将来真要做 socket 传输，§4 的传输与并发契约仍然有效。
>
> 原文状态：draft（实现前评审用）。目标是把 `internal/cli/tui` 从“装配者 + 执行者 + 渲染者”降级为“纯 UI”，
> 中间隔一层**可序列化的请求 + 事件**窄接口；本次先落地进程内 `chan` 传输，socket 是后续独立阶段。
> 组件盘点见 `tasks/spec-tui-core-components.md`；现有 host 架构见 `docs/architecture.md` §6。
> 本文是目标契约与阶段划分的唯一权威来源；组件文档不再复制协议定义。

## 1. 结论与边界

TUI 现在同时承担装配、执行、持久化和渲染：它直接导入 24 个 internal 包，`runSession` 持有 32 个字段，
实现 27 个方法的 `cli.Host`，并在 `buildConfig()` 中组装 `runtime.RunConfig`。拆分必须完成四件事：

1. **统一 Runner**：合并 TUI 会话装配与 `hostserver/envAgent` 的已有能力，不能在旁边再复制第四套 harness。
2. **搬走状态所有权**：`AgentContext`、store、live config、MCP/plugin/hooks/trust/memory、持久化游标等不再属于 UI。
3. **搬走命令执行**：UI 只保留 `/exit`、`/quit` 和 `/copy`；其余命令由 core 解析、执行或展开。
4. **删除 `cli.Host`**：REPL 最终也走同一个 core，不能继续保留另一份业务实现来绕过新接口。

量化验收：

| 指标 | 目标 |
|---|---|
| UI 能碰到的 harness 类型 | 0；不得持有 `agentCtx`、`store`、`live`、`mcp.Manager` 等字段 |
| 在 UI 执行的 harness 斜杠命令 | 0；UI 只做命令名→请求/弹层分派，不解析业务参数；`/exit`、`/quit`、`/copy` 是 UI 例外 |
| `cli.Host` | 删除，包括 REPL 的消费者 |
| Runner / 命令 / 持久化实现 | core 一份；TUI、REPL、hostserver 共用 |
| TUI internal 依赖白名单 | `core`、`agentcore`、`agenttool`（纯展示 DTO/常量）、`cli/ui`、`diag`、`clipboard`、`selfupdate`、`perf`；不得新增 harness 包 |

`cli/ui` 只作为终端展示和本地图片输入 helper 使用；`perf` 只采集客户端指标。诊断按传输隔离：同进程 chan 下
core 与 TUI 共用进程唯一的 `diag` sink（TUI collector），不得再把相同行包装成 EvDiag；跨进程 core 才由 host 适配器
把自己的 sink 转成 EvDiag。跨进程多会话下该 sink 只能尽力按当前装配上下文归属；无法可靠归属的行标为 host/global，
不得猜配到某个 SessionID，S6 需在会话级 seam 传入诊断 writer 才能精确路由。`builtinskills`、`cli/prompts`、`provider`、
`compaction`、`cli` 根包等数据依赖必须换成
core 快照或 UI 自有展示 helper，不能以“渲染需要”为理由留在白名单之外。`mcp.ToolNamePrefix` 等纯展示常量、
SkillParam 家族及参数转换、todo 卡片 DTO 分别移到 `cli/ui` 或 `agenttool` 的叶子展示层；`agenttool` 白名单不允许接触
Registry/Executor/Store。core 通过 `RemoteControl.Result.QR` 返回二维码文本，UI 不再导入 `remotecontrol`。

## 2. 现状实测与已确认缺陷

以下行号以 `7f2e805` 为盘点锚点，仅用于定位；实施时以符号和测试为准，不把行号当作稳定接口。
文件与行数的完整清单见组件文档。

### 2.1 状态与装配

`runSession` 的 32 个字段按职责为：

- 持久化：`store`、`header`、`curLeaf`、`persisted`、`compacted`；
- 上下文与配置：`agentCtx`、`live`、`opts`、`reloader`、`cwd`；
- 执行：`reg`、`mcp`、`reminders`、`schedule`、`jobs`、`dispatcher`、`hookDeps`、`onEvent`；
- 凭据与信任：`creds`、`trust`；
- 记忆与扩展：`memoryRoot`、`memstore`、`slash`、`skills`、`plugins`；
- 其它：`telemetry`、`cancelRun`、`cancelCompact`、`remote`、`lastBtw`、`lastBtwBase`、`pendingNotice`。

其中 `opts` 含有 `Version`、`InitialInput` 等 UI 配置；迁移时不能将整个 `Options` 机械搬进 core。
`buildConfig` 同时需要 provider、凭据、压缩计划、hooks、MCP、follow-up、权限门和工具注册表，必须先归入 Runner，
再迁移外层状态，否则“状态已下沉、装配仍在 UI”无法满足阶段验收。

### 2.2 命令归属

| 命令 | 目标归属与入口 |
|---|---|
| `/exit` `/quit` | UI 生命周期 |
| `/copy` | UI 剪贴板；数据来自 UI 的 `lastAssistantText` 缓存，见 §5.7 |
| `/model` `/models` `/think` `/effect` | `ListModels`、`FetchModels`、`SetModel`、`SetThinking`；弹层留 UI，别名随注册表保留 |
| `/compact` `/rebuild` `/reload` | 同名 core 请求 |
| `/new` `/resume` | `NewSession`、`ListSessions`、`Resume`；picker 留 UI |
| `/status` `/session` `/memory` `/perf` | `Status`、`SessionReport`、`MemoryReport`、`PerfReport` |
| `/skill` `/mcp` | `ListSkills`、`SelectSkills`、`ListMCP`、`SetMCP`；picker 和参数表留 UI |
| `/jobs` `/trust` | `Jobs`、`Trust` |
| `/remote-control` | `RemoteControl`，镜像协议见 §5.8 |
| `/goal` `/btw` `/dream` | `Goal`、`Btw`、`Dream`，不是无改造的代码搬家，见 §5.9 |
| `/fork` `/clone` `/tree` `/rewind` `/export` `/import` | 同名 core 请求 |
| `/help`、prompt 模板、插件命令、技能展开 | 统一 `InvokeCommand` |

当前 TUI 中 `/goal`、`/btw`、`/dream`、`/fork`、`/clone`、`/tree`、`/rewind`、`/export`、`/import`、`/copy`
静默失效；`/memory`、`/rebuild` 未注册，导致 help 和补全缺失。这些问题由命令下沉阶段明确修复并分别测试。

### 2.3 现状缺陷 D1–D8

- **D1**：上述 10 条命令在 TUI 命中空 Action 后静默无操作。
- **D2**：`/memory`、`/rebuild` 不在注册表。
- **D3**：remote confirm 使用第二个 `trust.Manager`，内存态 session trust 与主会话不同步。
- **D4**：UI 重算 token 预算，缺少与 loop 一致的约束。
- **D5**：core 独立进程后，本地 `diag.Collector` 收不到 core 诊断。
- **D6**：`perf.RunEnd` 在 UI 进程执行，进程拆分后归属错误。
- **D7**：UI 直接 `exec git`，远端 core 场景会读错工作树。
- **D8**：TUI 仅为 `SessionStore` 反向依赖 `headless`。

D1–D8 是迁移验收项，不允许以“重构保持行为不变”为理由继续保留。除 Dn 外，以下是**明确登记的行为变化**，
必须有独立 golden/验收，不能混入“无差异”断言：

- trust disabled 时 `/trust` 从“未知命令”改为 `CodeUnavailable`；运行中 SetModel/SetThinking 的抽屉点击改为显示
  CodeBusy（可在 UI 禁用），不再允许修改下一轮配置。
- `/new`/owner `Resume` 在旧 tail 持久化失败时拒绝切换；进程内 TUI 退出先 `CloseSession`（取消并持久化活动操作）
  再 `Client.Close`，不再直接丢弃未收尾的内存 tail。detach-only API 仍保留给其它 client。
- `/copy` 的 History 重建读取完整分支而非仅最后 checkpoint 后的模型上下文；compaction 后可恢复更早的可见 assistant
  回复。这是与 client 缓存模型一致的修正。
- remote 增加 `input_result`，有界输入队列拒绝新输入而不静默丢最旧；S6 的 host Seq 改为会话级、observer 范围扩展，
  owner detach 时 pending 权限/Ask 立即拒绝，均走协议版本升级并更新 host 回归测试。
- D6 修复后 run-end 的 PIGO_PERF 摘要只含 core 阶段，不再混入 `tui.*`；这些客户端阶段只在 `/perf` 双端合并报告中出现。

除 Dn 与本清单外，行为应保持不变。

## 3. 目标架构与包依赖

```text
┌──────────────────────────────────────────────────────────┐
│ client（TUI / REPL / attach / web / IM）                  │
│ 输入、弹层、渲染、剪贴板、本地图片读取、客户端 perf        │
└───────────────────────┬──────────────────────────────────┘
                        │ 单会话 Client{Call, Events, Close}
             ┌──────────┴───────────┐
             │ chanClient（本次）    │ hostclient（后续）
             └──────────┬───────────┘
┌───────────────────────┴──────────────────────────────────┐
│ core：Runner · 会话 · 命令 · 持久化 · 权限 · 状态投影     │
│ 合并原 TUI Runner 与 hostserver/envAgent 的能力            │
└───────────────────────┬──────────────────────────────────┘
                        │ 复用，不复制
       agentcore runtime agenttool provider session compaction
       memory mcp hooks plugin trust diag perf cli/run 等下层
```

本次不要求把 `cli/run` 物理搬包。它已被 REPL、headless、hostserver 等使用，应作为 core 的下层装配库复用；
`LiveConfig`、持久化 helper、报告渲染器也允许在过渡期留在下层 `cli` 包。**禁止的是 core 依赖
`internal/cli/{tui,repl,headless}` 前端，不是禁止一切 `internal/cli/*`。** 若以后要抽成中性包，另立机械搬包任务。

`hostserver` 最终只负责连接、鉴权、会话路由和 `hostapi` 编解码；`envAgent` 的装配、执行、模型切换与持久化归入 core。
S1 必须增加 core ↔ hostapi 的映射表，防止第三套协议漂移。

## 4. 传输、会话和并发的基本契约

### 4.1 Client 形状

```go
type Client interface {
    // Call 可并发调用；ctx 只控制本地等待，不隐式取消 core 中的业务操作。
    Call(ctx context.Context, req Request) (Reply, error)
    // Close 后 Events 关闭；接收方必须用 value, ok 两值接收并停止等待，不能读零值空转。
    Events() <-chan Event
    // Close 只关闭本次 attach，不等价于 CloseSession。
    Close() error
}

type Request struct {
    Kind   RequestKind     `json:"kind"`
    Params json.RawMessage `json:"params,omitempty"`
}

type Reply struct {
    Result json.RawMessage `json:"result,omitempty"`
    Error  *Error          `json:"error,omitempty"`
}

type Event struct {
    Kind      EventKind       `json:"kind"`
    SessionID string          `json:"sessionId"`
    StreamID  string          `json:"streamId,omitempty"` // 空为 main；/btw 为 side-thread id
    TurnID    string          `json:"turnId,omitempty"`
    Seq       uint64          `json:"seq,omitempty"`
    Payload   json.RawMessage `json:"payload,omitempty"`
}
```

顶层协议不得含 `func`、`chan`、`error`、指向可变 harness 状态的共享指针或 `any` 装的 Go 专属类型。每一 Kind 都有具名
Params/Result/Event payload 结构和显式 JSON tag；`Call` 的 ctx 是唯一本地 deadline 来源，Request 不再另设 `Deadline`。
chan 边界与 socket 一样按值隔离：所有 slice/map/`json.RawMessage` 均深拷贝，不能因同进程而共享底层数组。
`agentcore.ContentList`、`agentcore.Message`、`agentcore.MessageList`、`agentcore.AssistantMessage` 只作为有稳定 JSON 形状的
值 DTO 复用（含嵌套 Usage 指针时也复制其值），不得夹带 `AgentContext`、Store、Provider 或函数；API 检查使用这份明确
白名单，而不是机械禁止所有指针。History 固定为 `agentcore.MessageList`，并与其余 DTO 一起参加 round-trip 和深拷贝测试；
其中 ToolResultMessage.Details 虽在运行期为 `any`，wire 上只视为 JSON 值，测试按规范化 JSON 比较，不断言 Go 动态类型
（如 float64/int 或 struct/map）不变，client 也不得依赖这些运行期具体类型。
`Reply.Error` 至少保留 `Code`、`Message`、`Data string`，覆盖 `CodeBusy`、`CodeForbidden`、`CodeNotFound`、
`CodeInvalidParams`、`CodeInternal` 和 `CodeUnavailable`。

Client 构造时**不绑定会话**；`Config.ResumeID` 只是启动提示。client 启动必须先调用无参 `NewSession{}`（空 ID）或
`Resume{ID:Config.ResumeID, AfterSeq:0}` 完成绑定，拿到 `{State, History, InputHistory}` 后才渲染首屏。
此后一个 Client 在任一时刻只绑定一个会话，`NewSession`/`Resume` 原子重绑；对当前已绑定的同一 ID、同一 owner
再次 Resume 保持现有 host 行为，返回 `CodeBusy`。所有会话级请求隐式作用于该绑定，事件仍带 `SessionID` 供适配器校验。
一个 core 会话可有多个 attach：一个 owner 和若干只读 observer。
除 Snapshot/ListSessions/Resume(observer=true)/读取事件外，所有会改变会话或会话资源的请求都只允许 owner，
包括 CloseSession、Compact、InvokeCommand、Goal 和 Btw；只追加 remote 镜像内容的 `RemoteControl{Action:"echo"}` 是 observer 也可提交的例外。

`Resume{Observer:false}` 是显式接管：已有其他 owner 时返回 `CodeForbidden`（与现有 host 一致），只有 ownerless 会话可被接管；owner detach
后角色不自动转移，等待中的权限/Ask 立即按拒绝处理，已启动的 run 按现有 orphan-run 规则继续。Reply 返回生效的
`Observer`。`NewSession`/owner `Resume` 切换前，若当前绑定会话有活动操作则返回 `CodeBusy`；否则只 detach
旧会话而不隐式 CloseSession。chan 与 socket 共用这套规则，owner/observer 的核心单测在 S1/S3 就执行，S6 只补真实传输测试。

### 4.2 并发、 busy 与控制通道

- `Call` 必须与 `Events()` 消费并发安全；即使事件通道已满，`Cancel`、`AnswerAsk`、`AnswerPermission` 仍须被处理。
- 一个会话同一时刻只有一个改变上下文的操作（Prompt/Compact/Rebuild/Goal/Btw 等）；第二个返回 `CodeBusy`，不排队。
  Btw 运行时 `State.Operation="btw"`，`State.OperationTurnID` 和 Cancel Result 指向 side run；Resume 的 Running/OperationTurnID 同样指当前唯一操作。
- 只读查询可并发，但不得在 run 写 `AgentContext` 时直接读取它；core 从安全游标或快照生成结果。
- `SetModel`、`SetThinking`、MCP/skill/trust/reload 等改变下一轮配置的操作在 run 中返回 `CodeBusy`，除非其现有契约明确允许。
- `Cancel` 返回 `{OK, Running, TurnID}`；取消的是当前操作，不限于普通 Prompt。core 等 run 收尾并持久化部分结果后，
  再发终态事件和完成 Prompt Reply。
- `Call` 的 ctx 到期只表示本地不再等待；UI 的 Esc/Ctrl+C 必须另发 `Cancel`。socket 断线也不隐式取消 run。
- 不得透明重试 Prompt。响应丢失时通过 `Resume`/`Snapshot`/replay 判断结果，避免重复追加用户消息。

### 4.3 序号、背压、恢复与 overflow

- `Seq` 在**一个 core 会话的整个生命周期**单调递增、不复用；同一事件广播给各 attach 时保持相同 Seq。
  S6 的 hostapi 适配必须升级为该会话级 Seq；现有 hostapi 每 turn 从 1 重排的 SessionEvent.Seq/EventSeq 不兼容，
  需协议版本升级，不能靠映射表假装相同。owner+observer 与 ownerless-running-only 的差异同属 S6 版本化扩展。
- `ResumeParams{ID, AfterSeq, Observer}` 原子完成“快照 + 有界 replay + 订阅注册”。Reply 含
  `State`、`History`、`InputHistory`、`Replay`、`ReplayTo`、`EventsTruncated`、`Running`、`OperationTurnID`、`Observer`。
  客户端只接收 `Seq > ReplayTo` 的后续事件，保证快照与实时流之间不丢不重。
- 进程内 chan：有界、阻塞、不丢帧；`Close` 能唤醒发送和接收方。慢 UI 会有意反压 run。
- socket：允许有界本地队列只淘汰可重建的 `EvText`/`EvThinking` 增量；生命周期、工具终态、权限、Ask 不得淘汰。
  收到终态或重新 Snapshot 后必须能修复被省略的增量。
- `EvOverflow` 是 **client 本地合成事件**，无 core Seq，不计入“单调无缺口”检查。core Seq 检查针对实际收到事件；
  overflow 后必须重同步，不得宣称流仍完整。
- 权限/Ask 使用独立控制队列，不能被文本洪峰饿死；每个请求有 id、TurnID、StreamID，断线/超时/取消时默认拒绝或返回错误。

### 4.4 Prompt 与关停

`Prompt` 保持现有 host 语义：**流式事件在调用期间到达，Reply 在整轮完成后返回终态**，不是“受理后立即只回 TurnID”。
Params 为 `{Content agentcore.ContentList, Text string, ClientPromptID}`；`Text` 是包含 `[Image #N]` 等 UI 占位的
原始展示文本，Content 是供模型使用的结构化正文。本地图片由 client 读成可序列化 content，core 不读取 client 路径；
`EvUserPrompt.Text` 必须原样采用 `Text`（空时仅用于旧 client 的兼容，退化为 ContentToText）。
`Content` 是供模型使用的原始结构化输入（技能块尚未注入），core 在接受 Prompt 时按当前 `SkillSelection{Name, Args}` 用现有 `ExpandArgs` 和 `<skill>` 包裹
规则组装模型上下文；args 顺序和技能选择顺序都保留，缺失技能按现有规则跳过。Prompt 被接受后才清空一次性 selection；
CodeBusy/参数错误等拒绝不得清空。`EvUserPrompt.Text` 仍是用户输入原文，不能展示模型收到的 skill 包裹；
组合逻辑和 `skillmcp` 对应测试迁 core。

Result 为 `{TurnID, Text, StopReason, Error, Persisted}`。这里的 `Persisted` 仅表示本轮结果已持久化（无新增且文件已存在也算），
与快照中的 `Session.Exists` 不同。`ClientPromptID` 用于 UI 对 `EvUserPrompt` 去重，不暗示自动重试安全。

`CloseSession` 的顺序：拒绝新操作 → cancel 当前操作 → 等 run 收尾 → 持久化部分回合 → 发 `EvRunEnd`（若有）和
`EvSessionClosed` → 释放会话级 Context/cursor/Goal/side-thread/remote lease，并按 §6 释放 Env lease → 关闭事件流。
`Client.Close` 仅 detach；正在执行的 run 默认继续，除非调用方先显式 Cancel。ownerless 会话在无活动 run、后台 job、
observer 和其它 lease 后可释放运行时状态；持久化历史仍可从 Store Resume。`/new`/owner `Resume` 在 detach 前先持久化
旧 tail，失败则拒绝切换。host 进程关闭另发 `EvServerShutdown`。持久化失败必须出现在 Reply/终态中，不能只写 debug 日志后报告成功。

## 5. 数据契约

以下表格是请求和事件全集；新增 Kind 必须同时修改表、具名类型和 JSON round-trip 测试。除 client-only 的
EvOverflow 外，每个 core 事件还必须有 hostapi 映射；EvOverflow 只测本地合成与 JSON 形状。
数量以代码枚举为准，不在标题中硬编码。

### 5.1 State 与公共快照类型

`State` 是 UI 状态栏、抽屉和 picker 的唯一 harness 数据源，按域拆分但可一次获取：

```text
State {
  Session {ID, Cwd, CreatedAt, UpdatedAt, Exists, IsSubAgent} // Exists 表示会话文件已存在
  Model   {ID, Provider, Protocol, ProtocolLabel, Thinking}
  Budget  {ContextWindow, InputBudget, TriggerPoint, TriggerSource, Reserve, Fraction}
  Usage   Usage
  Tools   []ToolInfo
  Skills  []SkillInfo        // 含 Virtual、参数 schema、Selected、SelectedArgs；不含技能正文
  MCP     []ServerStatus     // core 自有可序列化形状
  Trust   {Enabled, Trusted, Source}
  Running bool
  Operation string            // prompt/compact/rebuild/reload/goal/btw/...
  OperationTurnID string       // 当前独占操作；EvAgentStart/TurnEnd 中的 TurnID 则是该操作内的 LLM turn
}

Usage {
  Used, ProviderTokens, AppendedTokens, StreamingTokens int
  Measured bool
  Compactions int
  LastCompaction {Reason, TokensBefore, TokensAfter, Known bool}
}
```

`Usage.Used` 必须等于 `ProviderTokens + AppendedTokens + StreamingTokens`。core 收到或产生新 Usage 时同步更新内部 State；
Snapshot/EvSession 与最近一次 EvUsage 使用同一份值，UI 不得分别缓存两个权威数字。Budget 的默认值由 core 按现有
`DefaultContextWindow` 规则解析，UI 不自行补默认值；0 只表示确实未知。

`SkillInfo`、`ModelChoice`、`CommandInfo`、`ChangedFile` 等均为 core 自有 wire 类型，不暴露 runtime/prompts/mcp 的指针。
`ChangedFile` 固定包含 `{Path, Code, Added, Removed, Counts, Binary}`；其它 picker DTO 在 S1 按现有渲染字段逐一声明。
`Resume` 另返回完整展示用 `History` 和已经过滤 synthetic/空文本、连续重复去重的 `InputHistory`；所有返回 History 的
Rebuild/Fork/Clone/Tree/Rewind/Import 请求也必须带同一规则的 InputHistory，因此 TUI 不再需要 `cli.UserInputs`。
退出提示由 UI 根据 `Session.Exists/IsSubAgent/ID` 和本地 `os.Args[0]` 生成，不再读取 store；`ResumeCommand` 及其
`programName/shellArg` helper 下沉到 `cli/ui`，REPL 与 TUI 共用，保证提示文本不变。

### 5.2 会话与执行请求

| 请求 | Params | Result / 说明 |
|---|---|---|
| `Snapshot` | — | `State` |
| `Prompt` | `{Content, Text, ClientPromptID}` | 同步终态 `{TurnID, Text, StopReason, Error, Persisted}`；事件流另推送 |
| `Cancel` | — | `{OK, Running, TurnID}` |
| `Compact` | — | `{Outcome: applied\|noop\|failed, Text, Error, Compaction CompactionInfo}`；失败是业务结果，不是 RPC Error |
| `Rebuild` | — | `{Outcome: applied\|noop\|failed, Text, Error, Summary, Body, Compaction CompactionInfo, History, InputHistory}`；重建 transcript、回忆与 `/copy` |
| `Reload` | — | `{State, Messages []string, Changes []string}` |
| `NewSession` | `{}` | `{State, History, InputHistory}` |
| `ListSessions` | `{Limit}` | `[]SessionSummary` |
| `Resume` | `{ID, AfterSeq, Observer}` | §4.3 的恢复快照 |
| `CloseSession` | — | 幂等；按 §4.4 顺序关停 |

core 持有“完整会话历史”和“从最后 checkpoint 开始的模型上下文”两份视图，Reply 的 History 用于 transcript，
不能直接拿模型上下文代替，否则恢复时会丢展示历史。NewSession/Resume 继承当前生效配置（含 model/think/reload），
不是启动 Config 的快照；Resume 的 SystemPrompt 优先使用会话 header，空时才使用当前配置。

### 5.3 命令、模型、技能和 MCP 请求

| 请求 | Params | Result / 说明 |
|---|---|---|
| `InvokeCommand` | `{Line}` | `{Handled, Kind: action\|prompt\|call\|picker, Message, Prompt, Call, Picker, State}`；Call=`{Kind, Params}` |
| `ListCommands` | — | `[]CommandInfo`，含 description/argumentHint/source/tier |
| `SetModel` | `{ID}` | `{State, ModelInfo, Text}`；预算和现有结果文案由 core 生成 |
| `SetThinking` | `{Level}` | `{State, Text}`；确认文案由 core 生成 |
| `ListModels` | — | `[]ModelChoice`，含 protocol/image support 等展示字段 |
| `FetchModels` | `{Provider}` | `[]ModelChoice` 或兼容现有 catalog 结果 |
| `ListSkills` | — | `[]SkillInfo` |
| `SelectSkills` | `{Items []SkillSelection}` | `{State, Text}`；`SkillSelection{Name, Args []string}` 顺序敏感，空 Items 清空 |
| `ListMCP` | — | `[]ServerStatus` |
| `SetMCP` | `{Name, On}` | `{State, Message}`；InvokeCommand 负责无动词 toggle、on/off 别名和未知动作错误 |

`InvokeCommand` 是所有 slash 行的唯一业务解析入口，Result 是现有 `SlashOutcome` 的超集：

- `action`：已有状态变更完成，`Message` 为报告；纯显示 Action 也在这里完成。
- `prompt`：模板/技能/插件 hybrid 的展开结果；UI 先显示 `Message`，在本地解析图片引用后发 `Prompt`。
- `call`：core 已解析出专用请求，`Call={Kind, Params}`；UI 原样发出，可补充只有 client 知道的 `ClientReport`，不得再解析参数。
  Kind 不得再是 `InvokeCommand`，避免递归分派；执行后的 Reply 按对应请求处理。
- `picker`：尚未发生业务变更，`Picker={Kind: models|skills|mcp|sessions|tree|rewind, Arg, Text}` 加按 Kind 的具名
  `Models/Skills/MCP/Sessions/Items` 字段（tree/rewind 共用 `[]PickerItem{ID,Text}`），不使用 `any`。仅
  `Interaction.PanelCommands=true` 时可返回 picker；text-only client 对同一行仍返回原注册表的 action/prompt 结果。

除 UI-reserved 外，**包括裸命令和带参形式在内的每一行 slash 都先发给 InvokeCommand**。`/skill <name> [args]`
在 panel 模式返回 `picker{Kind:skills}`，core 已用现有 SplitArgs/FindSkill 解析并放入有序 `SkillSelection`；
SkillInfo 提供 `Params []SkillParam{Index,Rest,Default}` 参数 slot。表单按现有规则预填，提交时调用 core 的 SkillParamArgs 等价函数把
values 转成 Args，再通过 SelectSkills 保存；参数槽发现/values↔Args 的纯 helper 下沉 `cli/ui`，正文展开只留 core。
`/skill clear|none|off` 在 panel 模式返回 `call(SelectSkills{Items:nil})`，text 模式保留原说明。
`/resume <n|id|prefix>` 由 core 用现有 ResolveSessionArg 规则解析，Resume.Params.ID 只收最终 ID。
`/mcp <name>` 无动词按当前 Active 取反，别名 on/off/toggle 与错误文本沿用 ApplyMCPCommand。

因此 `/model <id>`、`/models fetch`、`/mcp server on`、`/perf reset`、tree/rewind 参数和 Import/Export 路径都由 core 解析。
`/exit`、`/quit`、`/copy` 是 UI-reserved，不应传入 core；若误传，返回 `CodeUnavailable` 和明确提示，不能命中空 Action。
未知命令或参数错误返回 `Reply.Error{Code:CodeInvalidParams, Message:原有错误文本}`，UI 原样展示，不以空结果静默成功。
`Handled=false` 只用于非 slash 普通输入；`ListCommands` 只负责 help/补全列表，不负责执行。

### 5.4 查询、交互与会话树请求

| 请求 | Params | Result / 说明 |
|---|---|---|
| `AnswerPermission` | `{RequestID, TurnID, StreamID, Approve, Always}` | 仅 owner；四元组定位权限门；Always 只用于目录信任型权限 |
| `AnswerAsk` | `{AskID, TurnID, StreamID, Answers []core.AskAnswer}` | 仅 owner；四元组定位问题批次，core DTO 均有显式 tag |
| `Trust` | `{Dir, Decision: on\|off\|once\|status}` | `{State, Text}`；on/off 持久化，once 仅 session，status 只读；disabled 返回 CodeUnavailable |
| `Status` | — | `{Text}` |
| `SessionReport` | — | `{Text}`；迁移 `renderSession`，不与 `/status` 混为一个报告 |
| `MemoryReport` | — | `{Text}` |
| `PerfReport` | `{Reset, ClientReport core.PerfSnapshot}` | `{Text, CoreReset, ClientReset}`；PerfSnapshot 为带 tag 的稳定 DTO，见 §5.8 |
| `Jobs` | `{RunningOnly}` | `{Text}` |
| `Files` | — | `GitInfo{Branch, Ahead, Files, OK}` |
| `Fork` / `Clone` / `Tree` / `Rewind` | `{Arg}` | `{State, History, InputHistory, Text}`，按需返回报告 |
| `Export` / `Import` | `{Path, Arg}` | `{State, History, InputHistory, Path, Text}`；保持现有导出覆盖语义，不新增确认 |
| `Goal` | `{Line}` | `GoalResult{Outcome: control\|finished, Text, GoalID, Status, FinalTurnID, StopReason, Error}`；finished 在整个 Goal 暂停/结束时返回，main 事件流逐 turn 推送 |
| `Btw` | `{Action, ThreadID, Text}` | `{ThreadID, Exists, History, Done, Text, StopReason, Error}`；Action=start/open/ask/close；Done 仅表示本次 ask 完成，不删除可重开的 side context |
| `Dream` | `{Arg}` | `{Text}`；长任务按现有 dream 超时/子进程语义执行，Cancel 可取消，进度经 EvNotice，运行中占用会话操作槽 |
| `RemoteControl` | `{Action, Text}` | `{URL, Status, Text, QR}`；Action=start/stop/status/echo；浏览器输入不经 client Call |

**本地权限模式保持现状，不新增 TUI 权限弹层：** TUI 的本地普通 run 沿用今天的 trust/--approve 行为，未信任目录
不安装逐调用 BeforeToolCall；只有启用 remote 时才安装权限门并由配对浏览器处理。REPL 则通过
`EvPermission`/`AnswerPermission` 实现其现有 stdin 确认，host attach 保持 owner 权限门。该模式是 Runner/Client
的显式装配输入，不根据 UI 名称猜测，Goal/Btw 继承所属会话的同一模式。`EvAsk` 与权限不同：TUI 的 question tool
始终使用现有 Ask 面板，不受此选择影响。

### 5.5 运行事件

| 事件 | 具名载荷与语义 |
|---|---|
| `EvSession` | 完整 `State`；模型、预算、skills、MCP、trust、session header 等变化后发送 |
| `EvUserPrompt` | `{Text, Origin, ClientPromptID}`；广播 client/remote 提交的 prompt，本地方按 ClientPromptID 去重；synthetic turn 不发 |
| `EvBusy` | `{Running, Operation, TurnID}` |
| `EvAgentStart` / `EvAgentEnd` | `{TurnID}` / `{TurnID}` |
| `EvText` | `{Delta}`，严格为新增后缀 |
| `EvThinking` | `{Delta}`，严格为新增后缀；TUI 适配器累积后调用 setThinking |
| `EvTurnEnd` | `{Message AssistantMessage, ToolResults []ToolResult}` |
| `EvToolStart` | `{ToolCallID, Name, Arguments json.RawMessage, RawArguments string}` |
| `EvToolUpdate` | `{ToolCallID, Name, PartialContent}` |
| `EvToolEnd` | `{ToolCallID, Name, Content, Details json.RawMessage, IsError}` |
| `EvCompactionStart` | `{Reason, TokensBefore, Attempt}` |
| `EvCompaction` | `{TokensBefore, TokensAfter, Summarized, Kept, Summary, ErrorMessage, Attempt, Retrying, Reason}` |
| `EvUsage` | `{Usage, Budget}`；产生时机见 §5.6；side StreamID 只描述 side 上下文，不覆盖主 Usage |
| `EvSubAgent` / `EvSubAgentEnd` | `{ToolCallID, Description, Activity, Tokens}` / `{ToolCallID}` |
| `EvTelemetry` | core 自有 Telemetry 结构，字段等价 `agentcore.TelemetryEvent` |
| `EvPermission` | `{RequestID, ToolName, Summary, TimeoutMS}`；仅 PermissionMode=ask/owner 的 owner 接收；none 模式不发，remote 副本走 bridge |
| `EvAsk` | `{AskID, Questions []core.AskQuestion, TimeoutMS}`；AskMode=client 的 owner 接收，DTO 有显式 JSON tag |
| `EvNotice` | `{Text}`；普通通知、Goal 状态和 side-thread 文本提示 |
| `EvDiag` | `{Line}`；仅跨进程 host 适配器产生；chan 下同进程 collector 直接收集，不重复发事件 |
| `EvFiles` | `GitInfo`；core 在绑定/Resume/New 后及各 EvRunEnd 前刷新，Files 请求可主动重查；运行中不轮询 |
| `EvRunEnd` | `{TurnID, StopReason, Error, Persisted}`；每个被接受操作在成功/失败/取消后恰好一次，用于复位 UI |
| `EvSessionClosed` / `EvServerShutdown` | `{Reason}` |
| `EvOverflow`（client-only，不进入 core→hostapi 映射） | `{Dropped}`；仅 client 本地合成，无 Seq |

`CompactionInfo` 复用 EvCompaction 的完整具名字段。手动 Compact/Rebuild/Goal 的发起方以 Reply 为唯一渲染来源；
core 对这些内容不向发起 stream 重发 EvCompaction/EvNotice，只广播状态/Usage 和给其他 attach 的必要事件，避免双渲染。
`LastCompaction.Known` 表示是否存在 last；存在时 TokensAfter=0 仍表示 after 未知。

`ToolResult` 含 `ToolCallID`、`ToolName`、`Content`、
`Details json.RawMessage`、`IsError`、`Timestamp`。
工具结果的非 JSON Details 要降级为诊断 + 文本，不能让整个事件编码失败。Ask 不直接复用无 JSON tag 的运行期类型。
`StreamID` 将 `/btw` 的同类事件路由到 side-thread；权限/Ask 同样带 StreamID，不能误答到 main run。

### 5.6 Usage：迁移计算，不是删除信息

`contextMeter` 的 UI 持有者删除，但其计算与测试迁到 core。core 在以下时机发 `EvUsage`：
接受 prompt、流式增量（可合并但不能改变最终值）、turn end、compaction、telemetry、new/resume/rebuild、model/budget 变化。
使用与 `compaction.EstimateContextTokens` 相同的“最后一个有效 provider usage + 后续估算”规则，并保留三段拆分、
`Measured`、压缩次数和最后一次压缩详情。UI 只做百分比、文案和布局，不再导入 `compaction`。

S3 切换前用旧 meter 录制 golden，逐场景比较“旧 UI 读数 == 新 core Usage”；最终只有 core 一份计算，不能长期保留双实现互相校验。

### 5.7 `/copy` 的 UI 数据通路

`/copy` 不进入 core 请求表。TUI 和 REPL 都在 client 适配层维护 `lastAssistantText`：

1. 只消费 **main stream（`StreamID==""`）** 的 `EvTurnEnd`；assistant 文本 trim 后非空就更新，side `/btw` 不覆盖主回复。
   空响应不覆盖上一条可复制文本；取消前没有任何 TurnEnd 也不清缓存，已产生的 aborted 非空 TurnEnd 与现状一样可复制。
2. NewSession 清空；Resume/Import/Fork/Clone/Tree/Rewind，以及任何返回新 History 的操作，都从完整 History 重取最后一条
   非空 main assistant 文本，不能保留已离开分支的缓存。
3. 多客户端下，其他 client 的 owner 侧产生的 main `EvTurnEnd` 也更新缓存。
4. `/copy` 只调用本地 `clipboard.Copy`；不可用时保留现有“打印文本 + 提示”的降级行为。

这样 core 无需知道终端剪贴板，也不需要为复制新增 State 字段或 RPC；本地和远端 core 都写到用户终端所属机器的剪贴板。

### 5.8 remote-control 与 perf 的跨进程边界

- remote WS server 固定位于 core；client 的 RemoteControl 仅 start/stop/status/echo，不存在 input action。
  transcript 镜像内容来自 client 的 `RemoteControl{Action:"echo", Text}`；core 保存有界回放环并推浏览器。
  client 可在不改变可见顺序的前提下合并相邻 echo，避免每个 text delta 都产生一次 RPC；UI 本地通知仍按原位置 echo。
  配对浏览器是该 core 会话内部的备用控制端，不是普通 observer：其 prompt 以 `Origin="remote"` 接受，广播 `EvUserPrompt` 给 TUI。
  浏览器输入沿用现有“可提交 prompt 或 slash 行”的行为：core 内部按 owner 身份走 Prompt/InvokeCommand，不能用
  RemoteControl echo 伪造执行权限；InputID 关联 remote 的 `input_result{InputID,Accepted,Error}` 回帧，busy/参数错误
  通过该帧及 output 回显拒收原因。输入队列有界时必须先回 Accepted=false，不能静默丢最旧输入。
  浏览器和 owner 可对同一 `RequestID+TurnID+StreamID` 提交权限答案，
  core 用 pending table 保证首个有效答案生效、重复或迟到答案返回 `CodeNotFound`，且任一答复路径都不绕过会话信任。
  `EvPermission` 只发给 PermissionMode=ask/owner 的 owner；none 模式的本地 TUI 不接收、无权限面板，浏览器副本只经
  配对 remote bridge 发送。禁止再建 trust manager。
- `/perf` 由 client 上传可序列化的本地 perf 快照，core 合并自身 run/provider/session 指标后渲染。
  只有 `Reset=true` 才清零：core 成功清理后返回 `CoreReset=true`，其 `Text` 只描述 core 结果；client 收到成功 Reply
  后再清本地，并在 client 层结果中设置 `ClientReset`、向 Text 追加本地清理结果行。core Reply 中的 ClientReset=false
  仅表示尚未执行本地清理；请求失败时两侧都不应由 client 擅自清理。run-end 摘要只包含 core 阶段，UI 阶段只在 `/perf`
  合并报告中出现。进程内 chan 可优化共享实现，但协议结果必须与 socket 相同。

### 5.9 `/goal`、`/btw` 不是免费迁移

- GoalState 移入 core；goal tools 与 reminder provider 绑定同一个实例。原先写 `io.Writer` 的状态/进度映射为
  `EvNotice` 和正常 main run 事件；stdin 确认改为 EvPermission/EvAsk（目录信任的 Always 仅用于 permission）。
  执行型 Goal Reply 等整个 Goal 完成、暂停或 budget-limited 后返回，其中 Text/StopReason 对应 FinalTurnID，
  不把第 1 轮误报成整个 Goal 终态；保留现有“整段 Goal 结束时一次持久化”的规则，取消时在收尾后仍持久化已产生内容，
25 轮上限保留。
- `/btw` 不再依赖 `cli.Editor`。core 保存 ephemeral side context 和 thread id，client 用 `Btw{start/open/ask/close}`
  驱动后续问题；`StreamID` 区分 side/main 事件。裸 `/btw` 通过 `open` 返回当前 side History；没有现存 thread 时
  `Exists=false` 并返回原有用法提示。`close` 只结束 UI 的 side-thread 交互，保留最后一次 context 以维持现有裸
  `/btw` 重开语义；重启进程仍可丢弃 side thread。core 在每次 start/ask 时重读会话默认配置与 `btw.json` 的
  model/thinking 覆盖，行为与现有 ResolveBtwSettings 一致。
- REPL 的 line-editor follow-up 是 client 对同一 Btw 协议的适配，不属于 core。
- 因此 `cli/goal`、`cli/btw` 可以复用解析和决策函数，但其 Host、stdin、writer 和持久化外壳必须重写并新增交互测试。

## 6. 启动配置与资源所有权

不再把 20 字段压成不完整的 6 字段。`core.Config` 至少覆盖：

```text
Cwd, Model, ProviderName, BaseURL, Protocol, APIKey, ResumeID
BuildVersion // pigorc 的 PIGO_VERSION；banner 仍读 UI Version
ThinkingLevel, Approve
Interaction {
  PermissionMode: none|ask|owner
  AskMode: none|client
  PanelCommands: bool
  ApproveGrantsSessionTrust: bool
}
NoTools, NoSkills, MemoryEnabled, ToolPolicy
SystemPrompt, AppendSystemPrompt
ConfigPrompts, CliPrompts, NoPromptTemplates
Reload {Enabled, WatchedFiles, FlagOverrides}
```

`FlagOverrides` 必须区分“flag 未设置”和“显式设置零值”。core 的配置加载器负责 file < flag 的同一优先级和 watched-file
reload；不得传入不可序列化的 `run.Reloader` 或 callback。cmd 可以把已解析的启动值交给 core，但必须同时提供声明式 reload
输入，保证 `/reload` 与重新启动走同一配置解析逻辑。

TUI 自己保留 `Version`、`InitialInput`、主题等 UI Options；core.Config.BuildVersion 仅用于配置层注入
`PIGO_VERSION`，与 banner 的显示值来自同一构建版本，但不能省略。core 的配置加载器复用下层 `cli/config`，
保留 file < flag 和显式零值优先级。

交互装配固定为：TUI=`PermissionMode:none, AskMode:client, PanelCommands:true, ApproveGrantsSessionTrust:false`；
REPL=`ask, client, false, true`；host attach=`owner, none, false, false`。TUI 的 `--approve` 继续只影响 hook trusted
判定，不因统一 Runner 而让 remote 跳过确认；REPL 才按现有行为授予 session trust。首启 REPL 的目录/父目录选择由
client 的 Ask 流程再调用 `Trust{Dir,Decision}` 实现，core 不读 stdin。`PanelCommands` 仅影响 InvokeCommand 是否可返回
picker，不能从 UI 名称猜测。

**Env 默认每个会话私有，绝不按 `{Cwd, 装配配置}` 跨会话池化：**
tools 中的 todo/bash/sub-agent registry、MCP/plugin/memory、image capability 和 rewind 快照都是会话态，不能因两个
会话配置相同而共享。每个新 host 会话都独立 SetupEnvIn 并取得自己的 lease；同 cwd、同配置的两个会话必须隔离。

唯一的复用路径是**同一 client 的 `/new`/owner `Resume` 显式 handoff**：旧会话没有活动前台操作且新会话使用同一
有效装配时，原子地把旧 lease、完整可变工具状态和后台 job registry 转交给新会话；旧会话同时 detach，不能再消费
FollowUps。即使旧后台任务仍在执行，也由新会话按现有 TUI 行为继续观察并接收报告。不能 handoff 给其它
client/observer/无关 host 会话；装配不同或无法安全转移时新会话使用独立 Env，不能共享 registry。
reload 按现有 ToolState 在同一会话内换新装配，旧 lease 由该会话的活动 run/后台任务引用，引用归零后幂等 Close。
ownerless 会话在无活动 run、后台执行、observer 后释放运行时与 lease，持久化历史仍可 Resume。

S2/S3 必须测试同 cwd 双会话的 todo/bash/MCP/plugin 隔离、同 client handoff 后旧后台报告只进入新会话、无法 handoff
时独立装配、reload 后旧后台任务完成、ownerless 回收和重复 Close。待处理但未执行的提醒不永久 pin Env。

## 7. 分阶段实施

每阶段独立 PR，并执行 `go build ./... && go vet ./... && go test -race ./...`。除明确修复的 Dn 外，
用 S0 金样证明行为不变；不能仅靠编译或 grep 验收。

### S0｜特征化基线与包边界

- 为现有 TUI 所有使用 `newRunSessionWithStore` 的真实会话测试录制规范化 golden，覆盖 transcript、picker、持久化、
  compaction/reload/resume、status 与 session JSONL 语义。时间、随机 ID、临时路径按固定规则归一化。
- **新增真实运行夹具**：在 `package tui` 内实现同形状脚本 provider（参照 runtime 的 faux_provider_test.go 及现有
  summaryProvider/blockingProvider；runtime 测试类型未导出，不能跨包引用），通过 `tui.Options.Provider` 注入并经旧
  `startRun`/`pump`/bridge 驱动真实 TUI Model，而不是只回放 tea.Msg。录制事件顺序、工具 Details/diff、Usage、错误、
  取消、自动/手动 compaction 和最终 transcript；这是 S0 的必交付物，旧测试没有覆盖的行为不能用 Fake 断言冒充基线。
  S3b 将夹具驱动端替换为 Client+core，继续使用同一 script、规范化断言和 golden 数据文件，不因旧 bridge 删除而失效。
- 盘点 core ↔ hostapi 映射和现有 `cli` 下层依赖；确认 core 不导入前端。
- 将 `options.go`、`run.go` 纳入装配迁移，而非误算为纯渲染。

### S1｜完整契约与 Fake

- 新建 core 请求/事件/State/错误/Config 类型、chan Client、coretest.Fake；每种 Kind 都有具名 payload，picker 按 Kind
  使用具名字段；core.AskQuestion/AskAnswer/PerfSnapshot 等运行期值均转为带显式 JSON tag 的 core DTO，不直接把无 tag
  结构体暴露到 wire。
- 增加所有事件的 JSON round-trip、禁止 func/chan/error/可变 harness 共享指针的 API 检查、hostapi 映射表，
  以及 chan 边界的 slice/map/RawMessage 深拷贝测试。
- core 不导入 `internal/cli/{tui,repl,headless}`；允许复用下层 `cli/run` 等。
- Fake 只用于 UI 单测，不作为行为等价证据。

### S2｜先统一 Runner，再迁状态

- **S2a**：把 TUI `buildConfig` 与 `hostserver/envAgent` 的装配合并为 core Runner，统一 provider、凭据、hooks、
  compaction、MCP、follow-up、权限、image capability、perf.RunEnd。
- **S2b**：Runner 吸收 store/live/header/cursor、new/resume、持久化和资源关闭；hostserver 改为使用 Runner。
- 此阶段 TUI 可暂用同进程 legacy adapter：它仅保存 core Runner 的会话视图，通过受控访问器执行原 runSession 操作，
  不再自行打开/装配第二份 store/Env；S3b 删除该 adapter。验收重点是 TUI 与 host 既有 golden 均不变，
  而不是提前追求 import 数字。

### S3｜core 能力齐备后，TUI 原子切流

- **S3a（core 先行，可独立 PR）**：实现现有 TUI 使用的全部请求和事件，包括报告、InvokeCommand、picker 数据、
  main-stream Ask/Permission、remote echo/浏览器输入、双端 Perf，以及 Goal/Btw/Dream 和会话树命令。
  此步不接 UI，现有 TUI golden 不变；core 自己的集成与契约测试必须先全绿。
- **S3b（一个切流 PR）**：TUI 通过完整 Config 创建未绑定 Client，再 NewSession/Resume 获得首屏 State/History/
  InputHistory；会话、命令、持久化、事件 pump、Ask、remote、perf 一次切换。picker/键盘/渲染留 UI；实现
  `lastAssistantText`；UI 改读 State/EvUsage/EvFiles，删除旧 `contextmeter.go` 和 `gitinfo.go` exec。
- **入口同步切换**：cmd 的 TUI 路径不再调用 `run.SetupEnv`，不再构造 Tools/Skills/Plugins/MCP/Reloader、不再
  `reloader.Seed(env)` 或 defer 关闭这些资源；只保留 flag/config 解析、图片参数校验、ResumeID 与纯 UI Options。
  S4 对 REPL 入口执行同样移除，避免 cmd 与 core 双开 Env。
- 修复 D1–D8；banner Version 与 `--image` 预填保持不变。不能先删 live/skills/mcp 后等下一阶段补命令，
  也不能让 question tool、remote 或 `/perf` 在切流 PR 中退化。
- **验收**：TUI 无 harness 字段，只做命令名→InvokeCommand/弹层分派；除 `/exit`、`/quit`、`/copy` 外不执行业务命令。
  新增 UI 面必须在切流 PR 同步交付：Goal 进度/控制、Btw side-thread 历史与输入、tree/rewind 选择、fork/clone 状态、
  import/export 路径解析与结果文本、remote start/status/QR 显示与 echo 位置；不允许只让 core 可用而 UI 再次静默。
  S0 全部 golden、core 集成、取消后部分持久化、通道打满时 Cancel/Answer、Goal/Btw side stream、remote/perf 测试全绿。

### S4｜REPL 共用 core

- REPL 的 line editor、输出、`/copy` 和 `/btw` 交互改成 Client 适配；Goal/Btw 不再使用 stdin/Host 外壳。
- 保留纯解析/展示 helper；REPL 与 TUI 使用相同 core 请求和 main/side 事件语义。
- **验收**：REPL+TUI 对同一 Script 产生等价核心事件与持久化结果，REPL 原有 golden 全绿。

### S5｜删除 Host 与旧路径

- 删除 `cli.Host`、TUI Host 空桩、REPL 独立业务适配及已被 core 取代的旧入口；`renderSession` 等先确认已有新消费者。
- `cli/status.RunStatus` 在删除 Host 前改为接收 core 快照 DTO，或把报告函数迁入 core；`cli.PersistTurn` 等持久化
  helper 也改为 core 会话参数，不能保留一个仅为通过编译而存在的 Host 适配接口。
- 清理旧 import 和重复测试，但保留 S0 的跨前端特征化 golden。
- **验收**：`cli.Host` 无引用；TUI/REPL 不再持有 harness 状态；全量 build/vet/race 和本地 chan 端到端测试通过。

### S6｜后续 socket 传输与多客户端（不在本次 chan 落地门槛内）

- hostserver 变成 core 的传输适配，扩展 hostapi 时保持既有方法/错误码兼容；新协议语义变化需版本化。
- 同一 Script 跑 chan 与 socket，比较规范化后的 Reply、事件 Kind 和关键字段；Seq 绝对值不必相同。
- 覆盖 owner/observer、AfterSeq replay、截断重同步、断线不取消、权限归属、慢消费者和双客户端 Prompt 广播。
- socket 未完成前不得宣称“两种传输已一致”，但也不能在 chan 协议中留下已知的不可序列化字段。

依赖关系：S0 → S1 → S2a → S2b → S3a → S3b → S4 → S5；S6 依赖 S2 的统一 Runner 和 S1 的契约，可在 S3 后并行，
但只有完成 S6 才算 host 全量迁移。S3a 可以按域拆多个 core-only PR；S3b 必须是一个完整切流 PR，
不能用“阶段内并行”为中间不可用状态开口。

## 8. 测试策略

### 8.1 测试分层

- **core 单测**：faux provider 驱动 turn、工具、compaction、取消、持久化、reload、模型切换和权限。
- **TUI 单测**：coretest.Fake 断言“发正确请求 + 给定事件正确渲染”；无需 provider、磁盘或 MCP。
- **新旧特征化测试**：S0 golden 每阶段运行；Fake 测试不能替代它。
- **host 回归**：现有 hostapi/hostserver/hostclient 测试继续跑，新能力先映射再扩展。
- 所有涉及 home/trust/session 的测试设置 `PIGO_HOME=t.TempDir()`，外部二进制和网络测试按仓库惯例 skip。

### 8.2 必增契约测试

1. **序列化矩阵**：每个 Request/Reply/Event 的代表值和错误值 round-trip；覆盖 Details、Ask、图片 content、非法工具参数降级。
2. **并发与 busy**：第二个 Prompt 返回 CodeBusy；他人 owner 接管返回 CodeForbidden；Events 打满时 Cancel/Answer 仍成功；
   1000 次并发/串行 Call 后 goroutine 稳定；chan 的 owner/observer 权限矩阵在 S1/S3 验证。
3. **关停顺序**：取消 → 部分持久化 → EvRunEnd → EvSessionClosed → 资源 Close；持久化失败可见；Close 解除背压无泄漏。
4. **事件完整性**：core Seq 单调无重复无缺口；overflow 无 Seq 且触发重同步；Resume 的快照/replay/live 交界不丢不重。
5. **渲染无损**：工具 diff、raw args、空响应、thinking 增量、compaction start/error/retry、usage 全字段、git branch/ahead。
6. **Usage 金样**：prompt/stream/turn/compaction/telemetry/resume/model-switch 与旧 meter 数值一致，且只由 core 计算。
7. **命令矩阵**：每条 help 中命令都有非空结果或明确 UI 行为；Action/Prompt/Hybrid、未知命令、参数错误均覆盖。
8. **`/copy`**：main/side 隔离、连续非空回复、空回复不清缓存、aborted 非空回复、new 清空、resume/tree/rewind 从
   History 重建、其他客户端 turn 更新、无 clipboard 降级；REPL 使用同一缓存规则。
9. **Goal/Btw**：权限路由、取消、输出事件、GoalState 唯一、side StreamID、裸 `/btw` 历史和 follow-up。
10. **remote/perf**：镜像与回放、远端 busy、单一 trust、双端指标合并和 reset 语义。
11. **启动配置**：未绑定启动后 NewSession/Resume 均返回首屏 State/History/InputHistory；图片 prompt 的 EvUserPrompt.Text
    保留 `[Image #N]`；flag 显式零值、PIGO_VERSION、no-tools/no-skills、prompt templates、approve、image prefill、
    reload 与冷启动一致；cmd 不再预装配/Seed/关闭第二套 Env。
12. **资源与传输细节**：同 cwd 双会话 Env 隔离、同 client handoff 后旧后台报告只进新会话、chan diag 不重复、
    手动 Compact/Rebuild 不双渲染、side Usage 不覆盖 main、每个被接受操作恰好一个 EvRunEnd、通道关闭用两值接收。

### 8.3 测试迁移清单

现有 47 个 TUI 测试文件必须逐项归类，不能只写总数。`gitinfo_test.go` 和 `compactioncard_nav_test.go` 是原矩阵遗漏项：
前者迁为 core GitInfo 解析/快照测试，后者保留为 UI 导航测试。`contextmeter_test.go` 迁成 core Usage 测试，
TUI 只保留 State/Usage → 文本和布局断言；`compactstate_test.go` 的键盘/allowlist/两段式中断留 UI，
`TestCompactingAttemptIsCancellable` 的等价断言迁 core（Cancel 中止 Compact 并返回 failed）。Compact 三态断言来自
`compact_test.go` 的命令部分并迁 core，不能按文件名机械搬迁。手动 Compact 的 Attempt 由 UI 在每次重试时递增。
`options/run` 相关启动与退出提示适配断言随入口更新；resume hint 的纯格式化测试留在 UI，并改测 `cli/ui` 共用 helper。

## 9. 风险与明确不做的事

| 风险 | 约束 |
|---|---|
| core 成为第四套 Runner | S2 必须同时吸收 `hostserver/envAgent`，并跑 host golden |
| 状态快照重新变成上帝对象 | 按域定义，UI 只读；高频 Usage 独立事件，State 变化才全量推送 |
| 用文本报告替代所有结构 | 仅 status/memory/session/jobs/perf 返回文本；picker 必须结构化 |
| 旧 host 协议被静默破坏 | 建映射表；兼容扩展，语义变化走版本，不靠“名字相同”宣称兼容 |
| 背压策略被混为一谈 | chan 阻塞不丢；socket 本地增量淘汰 + overflow 重同步，权限独立 |
| UI import 指标驱动错误搬包 | 使用 §1 白名单和“无 harness 字段”验收，不追求机械 ≤4 |
| 一次性重写难定位 | S0 金样 + 独立阶段；先 Runner，再 TUI，再命令/交互，最后 REPL |

- 本次不把 TUI 改成 socket RPC 客户端；S6 才验证两种传输一致。
- 不合并 `agentcore.AgentEvent` 与 core.Event：前者是运行期内部接口，后者是可序列化客户端协议。
- 不把 `runtime`/`agenttool`/`provider` 改成 UI 感知层；core 负责适配。
- 不为减少行数删除 Usage、Details、raw args、resume replay 等可见信息。
- 不用 grep 代替行为验收，不用 Fake 代替真实 core 集成测试，不在文档中维护易漂移的请求/事件数量。
