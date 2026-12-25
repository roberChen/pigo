# SPEC：ACP Server 与终端 Agent 状态协议（OSC 7501 / OSC 7577）

> 状态：设计草案（第 4 轮独立评审修订版，v4），未实现。
> 日期：2026-12-05。
> 关联：`internal/acp`（新增）、`internal/jsonrpc`（扩展双向连接）、`cmd/pigo/acpcmd.go`（新增）、`internal/session`（标题、删除、写锁与 ID 校验）、`internal/agenthost`（`SubmitRequest.NoQueue`、`WithdrawQueued`、`SetModel` 错误语义、`SetThinking` 参数校验、resume 空 Cwd 采用、标题/cwd 事务性保留、`NewContext`）、`internal/cli/run`/`internal/plugin`/`internal/mcp`/`internal/cli/config`（每会话 MCP 注入、可取消装配与错误回滚）、`internal/cli/tui`（OSC 7501/7577）、`README.md`、`docs/harness-capability-matrix.md`。
> 协议参考：
> - Agent Client Protocol（ACP）schema v1：<https://agentclientprotocol.com/protocol>。**固定版本**：`agentclientprotocol/agent-client-protocol` commit `e4c973c63b19c751af3160be7e8a48d62ea64cc5`（2026-12-23）的 `agent-client-protocol-schema` v1（crate `1.26.1`）。已核对 pinned schema：`session/new`、`session/load`、`session/resume`、`session/close`、`session/list`、`session/delete`、`session/set_title`、`session/set_mode`、`session/set_config_option`、`session/prompt`、`session/cancel`、`session/update`、`session/request_permission`、`elicitation/create`（`mode:"form"` + `requestedSchema`）均存在；`sessionCapabilities` 含 `list`、`resume`、`close`、`delete`、`title`、`options`（基线声明 `list`/`resume`/`close`/`delete`/`title`，**不声明** `options`）。错误码：`-32700`=ParseError、`-32600`=InvalidRequest、`-32601`=MethodNotFound、`-32602`=InvalidParams、`-32603`=InternalError、`-32800`=RequestCancelled、`-32000`=AuthRequired、`-32002`=ResourceNotFound（带 `data.sessionId`）；pigo 自定义的 `-32900`（SessionBusy）位于 ACP 保留区间之外，见 §3.1。实现前以该 commit 的 schema 字段名为准，并把用到的 DTO 冻结在 `internal/acp/protocol.go` 的协议契约测试里。
> - Program Status Protocol（OSC 7501）：<https://www.superlogical.com/rex/docs/build/program-status>。
> - Program Resume Protocol（OSC 7577）：<https://www.superlogical.com/rex/docs/build/program-resume>。
> - Bubble Tea v2.2.0 / `x/ansi` v0.12.0 已原生提供 `View.ProgramStatus`、`View.ProgramResume` 及签名序列；`SetProgramResume` 的边界行为以 `x/ansi@v0.12.0/programresume.go` 为准（见 §6.3）。

## 1. 背景、目标与结论

pigo 目前有三个前端：headless（`-p` / `stream-json`）、line REPL（`--no-tui`）和 Bubble Tea TUI。它们都消费同一个 `agenthost.Host`，但缺少两类外部集成面：

1. **编辑器/IDE 内 Agent**：外部客户端（Zed、支持 ACP 的 Neovim 插件等）需要通过标准协议启动 pigo、创建会话、流式接收文本/思考/工具调用、在需要时向人请求权限与回答问题，并能列出、恢复、重命名、关闭、删除会话。这对应 **Agent Client Protocol（ACP）**。
2. **终端内 Agent 状态**：终端模拟器无法知道 TUI 是空闲、在跑、等待用户授权/回答、完成或失败；终端重启/崩溃后也无法自动恢复 pigo 会话。这对应 **OSC 7501**（Program Status）与 **OSC 7577**（Program Resume），Bubble Tea v2.2.0 已支持，pigo 只需在 `View` 中报告正确字段。

结论与边界：

- 新增 `pigo acp` 子命令，作为 **stdio 上的 ACP v1 server** 运行；不新增网络监听、不新增 daemon、不引入 Go 语言 ACP SDK，只实现所需协议子集（DTO 位于 `internal/acp/protocol.go`，传输复用扩展后的 `internal/jsonrpc`）。
- ACP 的每个会话对应一个 `agenthost.Host`；会话的循环、工具、权限门、hooks、MCP、memory、sub-agent、会话持久化全部复用现有路径，**不复制** `run.SetupEnvIn` / runtime 装配逻辑，也**不把 pigo 的 `hostapi` 暴露成 ACP 类型**。
- TUI 直接使用 Bubble Tea v2.2 的 `ProgramStatus` / `ProgramResume` 字段；不给 TUI 增加新的协议实现，也不直接向 stdout 写控制序列（遵循 AGENTS.md：诊断走 `diag.Diagf`，终端输出由 Bubble Tea 渲染器统一管理）。
- 基线不做客户端文件系统/终端桥接（`fs/*`、`terminal/*`），不做 ACP HTTP/WebSocket 传输，不把 sub-agent 投影成 ACP 子会话，不做 `session/fork`、`session/set_model`、`additionalDirectories`、`systemPrompt`、`session/options` 支持；后续阶段见 §7 A3，相关风险见 §12。

### 1.1 关键决策摘要

| # | 决策 | 说明 |
|---|---|---|
| D1 | `pigo acp`，stdio ndjson，UTF-8，stdout 只输出 JSON-RPC | 启动不发送额外 banner/ready 行；客户端主动 `initialize`。机器模式要求 stdout/stderr 干净：状态和错误通过 JSON-RPC；诊断走 `diag.Diagf`（默认静默）。 |
| D2 | ACP 会话 = `agenthost.Host`，每会话独立装配 | 使用 `run.SetupEnvInContext(ctx, cwd, …)` + `agenthost.NewContext(ctx, spec, prompter)`；ctx 贯穿 shell/plugin/MCP 初始化与 hook 构建，取消即中止装配并回滚已创建资源。无 `Reloader`（不自动热重载），所以每 ACP 会话在同一模型配置下稳定运行；模型/thinking 可通过 ACP config option 切换。 |
| D3 | 会话 ID 即 pigo 会话 ID | `session/new` 预分配 `session.NewID(time.Now())` 并作为 `agenthost.Spec.SessionID`；磁盘仍为 `~/.pigo/sessions/<id>.jsonl`（schema v3），ACP 不另存一份会话。所有 ACP 入口与 `Store` 路径方法统一校验安全 ID（§4.5）。 |
| D4 | 协议版本 v1，能力按已实现子集声明 | `loadSession: true`、`promptCapabilities`（image true、audio false、embeddedContext true）、`mcpCapabilities`（http/sse true）、`sessionCapabilities`（`list`、`resume`、`close`、`delete`、`title`）；**不声明** `options`、`fork`、`additionalDirectories`、`systemPrompt` 等未实现能力。协议版本/能力字段在协议测试中冻结。 |
| D5 | 流式映射以 host 事件为唯一来源 | `TextDelta` → `agent_message_chunk`；`ThinkingDelta`（累计值差分）→ `agent_thought_chunk`；`ToolStart`/`ToolEnd` → `tool_call`/`tool_call_update`；`TurnEnd` 补齐漏掉的最终文本/思考/结果，并记录 `StopReason`/`ErrorMessage`；`Telemetry` → `usage_update`；`Done` → prompt 响应。 |
| D6 | 权限走 ACP `session/request_permission` | 选项固定 `allow_once` / `allow_always` / `reject_once`；`allow_always` 只授予 **host 的会话级授权**（`PermissionDecision{Allow:true, Always:true}`，实际为 session-wide 所有 side-effect 工具），不写 `trust.json`。ACP 会话默认禁用权限超时（`PermissionTimeout: -1`），连接断开/取消时 fail-closed。交互请求按会话串行化（ctx 感知的信号量，取消可唤醒等待者）。 |
| D7 | 问题工具走 ACP `elicitation/create`（form） | 仅当客户端 `initialize` 声明 `clientCapabilities.elicitation` 为对象且 `form` 键显式存在且非 null（`{}` 计入支持）时转发；否则 `Prompter.Ask` 返回“不支持交互提问”的错误，`question` 工具得到错误结果，agent 继续，不阻塞会话。 |
| D8 | ACP modes：`default` / `plan`；另可 `--read-only` 锁死 `plan` | `plan` 即 `host.SetDenySideEffects(true)`，只允许 `read_only` 工具；`default` 恢复启动时的 `DenySideEffects` 值。`--read-only` 下只提供 `plan` 且任何切出尝试 `-32602`。modes 为兼容字段，同时以 `configOptions` 的 `mode` 选项暴露（configOptions 优先）。 |
| D9 | `configOptions` 暴露 mode / model / thinking | `session/new|load|resume` 返回 `configOptions`（`mode`、`model`、`thinking`）与 legacy `modes`；`session/set_config_option` 接受 `mode`、`model`、`thinking` 三个 `configId`。不实现 `session/set_model`、`session/options` 或 boolean 选项。 |
| D10 | 不桥接客户端 fs/terminal | pigo 工具继续在本地 cwd 内运行，保留现有权限门、hooks、tool policy 和 `--allowed-tools`/`--disallowed-tools` 边界。ACP client caps 仅记录，供后续阶段使用。 |
| D11 | `session/list` 读 pigo session store | 新增可选的 `SessionHeader.Title`（v3 增量字段，不升版本），新增 `Store.SetTitle` / `SetTitleSeed` / `Store.Delete`；`Save`/`SaveEntries` 对**已存在文件**始终保留持久 `Title`（Title 只由 SetTitle/SetTitleSeed 修改，入参永不清除/覆盖），**持久 `Cwd` 非空时永远保留（入参永不覆盖），仅持久为空时采纳非空入参**；resume 空 `Cwd` 采用请求 cwd。列表合并活跃内存会话，支持 `cwd` 过滤、游标分页；排序 `UpdatedAt desc, SessionID desc`。 |
| D12 | 客户端 MCP servers 合并进当前会话 | `session/new|load|resume` 的 `mcpServers` 转成 `mcp.ServerConfig`（stdio 同时接受无 `type` 与 `"type":"stdio"`），通过新增的 `run.WithMCPServers` 合并（同名客户端配置覆盖全局配置）；每会话保留规范化快照用于 resume 一致性校验（transport 规范化为 `stdio`/`http`/`sse`）；全局 `config.toml`/pigorc 的 MCP 仍然生效。 |
| D13 | OSC 7501 由 TUI `View` 直接报告 | 升级 Bubble Tea v2.2.0 + `x/ansi` v0.12.0（已验证仅依赖变更即可编译并通过 TUI 测试）。状态优先级：quitting(done) > 权限/提问(blocked) > 压缩门控(blocked) > 运行/维护/后台任务(working) > idle。状态判断只读 Model 与 `Snapshot()`，**不逐帧调用 `SubAgentsSnapshot()`**（后台任务用事件驱动的 `m.subagents.active()`）。 |
| D14 | OSC 7577 仅在本地 TUI 且会话已持久化时报告 | 报告命令为 `<abs pigo> [安全的启动 flags...] --resume <sessionID>`，cwd 为绝对路径；**绝不**把 `--api-key`、`--cwd`、`-p`、`--image`、内部 flags 放进恢复命令。用户正常退出时按 Bubble Tea 约定在最后 View 置 `ProgramResume=nil` 清除记录；崩溃/终端关闭时保留最后一次记录供终端重启恢复；恢复参数经 UTF-8/控制字符校验，非法参数对整对丢弃。 |
| D15 | 标题与删除不做跨会话级联 | 删除会话只删目标 JSONL；sub-agent 子会话文件不级联删除，避免误删共享 store 中的其他会话。 |
| D16 | 错误码遵循 pinned ACP schema + 单一自定义码 | 未知/不活跃会话 → `-32002` + `data.sessionId`；会话忙 → `-32900`（不在 ACP 保留区间）；无效参数/ID/游标/配置/模式/标题 → `-32602`；`session/close`、`session/delete` 对合法但不存在/已关闭会话幂等返回 `{}`；初始化前只接受 `initialize`。 |
| D17 | prompt 并发由适配器显式 FIFO 队列串行化 | 不使用容量 1 channel 令牌；显式 mutex+slice+per-waiter channel + 读循环到达 ticket 有序入队；提交前等 host 空闲（派生状态：`!Busy && !Running && !ShellBusy && !Gate.Active && !Reload.InProgress`，不使用展示用 `Operation`），使用新增 `SubmitRequest.NoQueue` 避免进入 host 队列；`SubmitQueued` 兜底立即 `WithdrawQueued` 并失败 `-32900`，`SubmitAwaitingReload` 视为 host 契约违背（`diag`+`-32603`）；不再按 `Content` 匹配 `RunStarted`；`session/cancel` 为会话级（排队项全部 `cancelled`+活动 run 取消），`$/cancel_request` 只针对目标 waiter/run；取消结果由取消决策屏障（`cancelSettled`/`cancelConfirmed`）确定。 |
| D18 | 停止原因来自 `TurnEnd.Message.StopReason` | `Done.Err` 非 nil 包括 host 合成错误（无 binding / hook 阻止 / 无 provider）与 `DrainStream` 返回的 stream/result 错误（异常关闭时 `ErrStreamIncomplete`）；provider 失败/取消/截断以 terminal assistant message 的 `StopReason`（`error`/`aborted`/`length`）经 `TurnEnd` 到达；流 emit 失败导致 run 无 `TurnEnd` 且 `Done.Err == nil` 时视为取消。最终 `stopReason` 由 waiter 收尾在 `promptMu` 下结合泵记录的事实与取消决策屏障一次性判定：`Done.Err != nil`→`-32603`（若 `cancelConfirmed` 则 `cancelled`）、`length`→`max_tokens`、`aborted` 或 `cancelConfirmed` 或无 `TurnEnd`→`cancelled`、`error`→`-32603`、`end_turn`/`tool_use`/空→`end_turn`。 |
| D19 | 标题立即持久化，无 dirty/延迟 flush | `session/set_title` 规范化后立即在 `Store` 全局写锁内写盘（内部 unlocked helper，无自死锁）；活跃未落盘会话原子建立 header-only 文件；返回 `{"title": stored}` 前必须已持久化；空标题/无效 ID → `-32602`；未知 → `-32002`；非活跃持久会话也可重命名。 |
| D20 | TUI 生命周期精确化 | 用户主动退出（`m.quitting=true`）→ 最后 View `done` + `ProgramResume=nil`（清除）；SIGTERM → Bubble Tea 转 `QuitMsg` 正常退出，最后 View 保留记录（状态为最后非 done 值）；SIGINT 非 TTY/panic/Kill/外部 ctx 取消 → 无 final render/flush（记录可能过期/保留）；SIGHUP/终端关闭 → 记录保留。 |

## 2. 总体架构

```
                          ┌────────────────────────────┐
                          │        cmd/pigo            │
                          │  acp 子命令 / dispatch     │
                          └─────────────┬──────────────┘
                                        │
        ┌───────────────────────────────┼────────────────────────────────┐
        │                               │                                │
┌───────▼────────┐              ┌───────▼────────┐              ┌────────▼────────┐
│  internal/acp  │              │ internal/cli/  │              │  headless /     │
│  ACP server    │              │     tui        │              │  repl（不变）    │
│  (stdio ACP)   │              │ View.Program-  │              │                 │
└───────┬────────┘              │ Status/Resume  │              └─────────────────┘
        │ 每会话一个             └───────┬────────┘
        │ agenthost.Host                 │ 复用同一 Host
        └───────────────┬────────────────┘
                        │
              ┌─────────▼──────────┐
              │ internal/agenthost │  事件流 / 权限门 / Ask / 持久化 / MCP / 子 Agent
              └─────────┬──────────┘
                        │
       ┌────────────────┼─────────────────────┐
       │                │                     │
┌──────▼──────┐  ┌──────▼───────┐     ┌───────▼───────┐
│ internal/   │  │ internal/run │     │ internal/     │
│ runtime +   │  │ SetupEnvIn   │     │ session       │
│ agenttool   │  │ + MCPServers │     │ Store/Title/  │
│             │  │              │     │ ID/写锁        │
└─────────────┘  └──────────────┘     └───────────────┘
```

两条工作流互不依赖：

- **ACP 工作流**：编辑器 → stdio JSON-RPC → `internal/acp` → `agenthost.Host` → 现有 runtime。
- **OSC 工作流**：本地 TUI 运行中 → `Model.View()` 返回 `ProgramStatus` / `ProgramResume` → Bubble Tea 渲染器发 OSC 7501 / OSC 7577；不经过 ACP，也不影响 REPL/headless。

### 2.1 包与文件职责

| 路径 | 职责 |
|---|---|
| `internal/jsonrpc/conn.go`（新增） | 通用双向流 JSON-RPC 连接（stdio/pipe）：ndjson 读写、原始 envelope 解码（`id: null` 视为无 id）、并发入站处理、出站请求与响应关联、通知、错误、行上限、关闭清理。复用现有 `ID`/`Error`/`Request`/`Response`，不改 `Client` 语义。 |
| `internal/acp/doc.go` | 包说明，点名实现 ACP v1 server。 |
| `internal/acp/protocol.go` | ACP wire DTO：initialize、session 方法、ContentBlock、SessionUpdate、Permission、Elicitation、模式/配置项、错误码。纯 stdlib + 自有类型，**不引用 `agenthost`/`agentcore` 类型**，保持线协议与内部模型隔离。 |
| `internal/acp/translate.go` | ACP ↔ `agentcore` 的内容块、工具 kind/title、文本/思考差分、历史回放、工具结果映射。 |
| `internal/acp/server.go` | `Server`：连接、initialize 握手、能力协商、方法分发、并发请求、关闭。 |
| `internal/acp/session.go` | `session`：host 生命周期状态机（loading/idle/running/replaying/closing/closed）、统一状态准入、prompt FIFO 队列（ticket 有序）、`CancelDetailed` 取消确认、事件泵、replay 帧缓冲、tool card 状态、标题、mode、config options。 |
| `internal/acp/permission.go` | `Approver` 实现：发 `tool_call` pending + `session/request_permission`，映射 decision；ctx 感知的会话内交互信号量。 |
| `internal/acp/elicitation.go` | `Prompter` 实现：`question` 批次 → `elicitation/create` form；解析 accept/decline/cancel、单选/多选/自由文本。 |
| `internal/acp/host.go` | `Options`、`HostFactory`、`HostRequest`、`HostSession`/`Host` 装配契约；`cmd/pigo` 实现真实工厂，测试实现 fake 工厂。 |
| `cmd/pigo/acpcmd.go` | `pigo acp` 子命令：pflag FlagSet、changed-func 配置解析、拒绝不适用参数、默认 store、真实 `HostFactory`、信号上下文、`acp.Run`。 |
| `internal/cli/tui/programstatus.go` | `Model.programStatus()`：UI 状态 → OSC 7501 `ProgramStatus`（纯 Model + Snapshot）。 |
| `internal/cli/tui/programresume.go` | `Model.programResume()`、`BuildProgramResume()`；安全恢复参数由 `cmd/pigo` 注入。 |
| `internal/cli/tui/model.go` / `run.go` / `options.go` | `View()` 报告状态/恢复字段；`Options` 增加恢复命令字段并在启动前注入；`RunWithHost` 透传。 |
| `internal/session/session.go`（及测试） | `SessionHeader.Title`、`ValidateID`、`Store` 写锁、唯一临时文件、`SetTitle`/`SetTitleSeed`/`Store.Delete`、标题/cwd 保留、无效文件名跳过。 |
| `internal/agenthost/host.go` / `assemble.go` / `outcome.go` / `session.go` / `turn.go` | 新增 `NewContext(ctx, spec, p)`（`New` 为 background 包装），`assemble(ctx)`/`wireHooks(ctx)` 传递 ctx 到 `DispatchSessionStart`；`SubmitRequest.NoQueue`（在 reporting/auto-reload/compactAttempt/run/gate/changed 分支返回 `SubmitRefused+ErrBusy`，不入队/不合并；`ensureQueueIDLocked` 覆盖真实入队、首次 reload parking、merge、失败回队）；`*agentHost` 可选方法 `WithdrawQueued(queueID)`（不进 `Host` 接口）；`SetModel` 解析失败返回 `ErrModelUnresolvable`；`SetThinking` 校验枚举；resume 空 `Cwd` 采用 `Spec.Cwd`；持久化保留持久 Title/Cwd。 |
| `internal/agenthost/commands_registry.go` / `setters.go` | 抽出返回 error 的模型切换辅助（保留命令文本路径）；`SetThinking` 枚举校验；`modelChoices` 行为不变（ACP 端补当前/Pending）。 |
| `internal/hostapi` / `internal/hostconvert` | **无 wire 变更**（不新增 `RunStarted.QueueID`；`WithdrawQueued` 仅为本地 `*agentHost` 的可选方法，不进 `Host` 接口、不进入 wire）。`hostmanager` 的 `session.set_model` 错误映射补充 `ErrModelUnresolvable → CodeInvalidParams`。 |
| `internal/cli/run/options.go` / `run.go`、`internal/plugin`、`internal/mcp`、`internal/cli/config` | 新增 `run.SetupEnvInContext(ctx, …)`（`SetupEnvIn` 为 background 包装）、`run.CloseEnv(env)` 幂等清理与 `run.WithMCPServers([]mcp.ServerConfig)`；`plugin.DiscoverContext`/`LoadContext`、`mcp` transportFactory/`Connect`/`connectServer`/`buildTools` 接收 ctx，`config.NewSessionContext` 的 prelude 用 ctx 执行；`setupEnv` 错误路径按逆序回滚已创建资源。 |
| `cmd/pigo/config_layers.go` / `main.go` | 新增 `resolveConfigWithChanged(flags, cwd, sess, changed func(string) bool)`；`resolveConfig` 保留为 `flagCommandLineChanged` 包装；`applyFileConfig` 已接受 changed func。 |

## 3. ACP 线协议契约

### 3.1 传输、JSON-RPC 与错误码

- 传输：`os.Stdin` / `os.Stdout`；每条消息一行 UTF-8 JSON（`\n` 结尾）；ACP 标准 ndjson。
- JSON-RPC 2.0 信封；协议要求 `jsonrpc: "2.0"`。`id` 支持 number/string；通知无 id。不实现 batch array（收到数组返回 `-32600`）。
- **ID 语义**：连接读写器先用原始 envelope 判断 `id` 是否存在以及是否为 `null`；显式 `"id": null` 一律视为“无 id”（不可解析为数值 0）。入站数值 `0` 是合法 id；出站请求 id 从 1 开始递增。通知永不响应；未知通知记 `diag.Diagf` 后忽略。
- 消息上限：默认 16 MiB，ACP 连接可配置为 64 MiB（图片内联 base64 与历史回放可能较大）；**超限行是致命错误**：best-effort 写一条 `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,...}}` 后关闭连接，不静默截断。无法解析为 JSON 的行同样返回 `-32700`（id 为 null）并继续；写错误关闭连接。
- **核心并发规则**：读循环不能被入站请求 handler 阻塞——prompt handler 会调用 `session/request_permission` / `elicitation/create` 等出站请求，而它们的响应必须由同一个读循环读取。因此：
  - 入站 **request** 每个在独立 goroutine 中处理，响应按 id 写回；`session/prompt` 的到达顺序在进入 goroutine 前由读循环分配 ticket（保证 FIFO 顺序）。
  - 入站 **notification** 在读循环中快速处理（`session/cancel`/`$/cancel_request` 只在会话锁内做标记/成为取消 owner，`host.CancelDetailed()` 在锁外调用，不等待）。
  - 入站 **response** 直接投递给出站请求等待者；未知/过期 id 丢弃并 `diag`。
  - 出站写由连接写锁串行化；每条消息原子一行。`Call(ctx)` 在 ctx/连接关闭时移除等待者并返回 `ErrClosed`；告警：通知写不阻塞读循环（队列写或带锁直接写，阻塞视为连接故障）。
- **错误码表**（集中在 `errors.go` 映射）：

| code | 名称 | 用途 |
|---|---|---|
| `-32700` | ParseError | 非法 JSON / 超限行（随后关闭）。 |
| `-32600` | InvalidRequest | 非法请求对象、batch、未初始化前的非 `initialize` 请求、重复 `initialize`。 |
| `-32601` | MethodNotFound | 未实现方法（含 `session/options`、`session/fork`、`session/set_model`、`fs/*`、`terminal/*`）。 |
| `-32602` | InvalidParams | 缺字段/类型错误、非法 ID 语法、非法游标、未知 mode/configId/配置值、空标题（规范化后）、cwd 不匹配、MCP 不一致/非法、能力未声明的非空 setup 字段、非字符串配置值、指向子会话的非 cancel 请求。 |
| `-32603` | InternalError | 运行错误/存储失败/关闭超时等内部失败；提示消息做敏感信息清理。 |
| `-32800` | RequestCancelled | `$/cancel_request` 取消进行中的 `session/load`/`session/resume`（及 `session/new` 构建）时返回；`session/prompt` 被 `$/cancel_request` 或 `session/cancel` 取消时按 ACP 返回有效响应 `{"stopReason":"cancelled"}`（不返回 `-32800`）。 |
| `-32000` | AuthRequired | 未使用（无认证方式）。 |
| `-32002` | ResourceNotFound | 未知或不活跃会话（`data: {"sessionId": "<id>"}`）：`session/prompt`、`session/load`、`session/resume`、`session/set_mode`、`session/set_config_option`、`session/set_title`。`close`/`delete` 对合法但未知/已删除会话**幂等成功**。 |
| `-32900` | SessionBusy（pigo 自定义） | 会话被占用/忙：`load` 活跃会话非空闲、生命周期状态 `loading`/`replaying`/`closing` 下的任何会话请求、host `ErrBusy`（含 `NoQueue` 拒绝）、配置切换运行冲突等。该码不在 ACP 保留区间 `-32768..-32000` / `-32899..-32800` 内。 |

- 初始化前规则：只接受 `initialize`；其他请求返回 `-32600`；通知忽略。重复 `initialize` 返回 `-32600`。`authenticate` 在初始化后返回 `{}`。
- 子会话规则（pigo 不发布 `subagent_update`）：未知子会话按未知会话 `-32002` 处理；`session/list` 隐藏 `IsSubAgent` 会话；若客户端用子会话 ID 发起非 `session/cancel` 请求，按 ACP 要求返回 `-32602`（实现上若 store/内存识别到 `IsSubAgent` 头则优先 `-32602`）。
- 不声明未实现能力；客户端未声明能力时不得调用对应方法（如 `session/options` 返回 `-32601`）。
- `$/cancel_request`（pinned 协议级通知，`{requestId}`；ACP 允许但非必须支持）：基线**支持**请求级取消，且**只作用于目标请求**：
  - 入站（client → agent）：`conn` 为每个进行中的入站请求登记可取消句柄（`session/prompt`、`session/load`、`session/resume`、`session/new`）。收到 `$/cancel_request {requestId}` 时查找对应请求并触发其取消：
    - 目标为 `session/prompt`：只取消该请求对应的 waiter/run（`cancelPromptWaiter(target)`，见 §3.5）。目标在排队时只移除该 waiter；目标正在运行时只针对其 `RunID` 调用 `CancelDetailed()` 并校验 `Operation==CancelOpRun && RunID==目标 waiter.runID`；**不得**影响会话内其他 waiter 或无关 run；返回 `{"stopReason":"cancelled"}`。
    - 目标为 `session/load`/`session/resume`/`session/new`：取消该请求的 ctx（中止工厂构建/回放，见 §4.1 的可取消装配），清理后返回 `-32800`（RequestCancelled）。
    - 未知/已结束的 `requestId` 忽略并 `diag.Diagf`；通知本身不写响应。
  - 出站（agent → client）：某个 run 被取消时，**只**对属于该 run 且仍 pending 的 `elicitation/create` 与 `session/request_permission` 出站调用发送 best-effort `$/cancel_request {requestId: <出站 id>}`（未连接/已关闭则跳过）；对应 `Call` 的 ctx 同时取消，迟到响应丢弃；其他 run/会话的交互不受影响。客户端对 permission 仍 MUST 回复 `cancelled`（ACP 规定）；`$/cancel_request` 是额外传播，不依赖客户端实现。

### 3.2 `initialize`

客户端请求（示例字段，按 schema v1 校验）：

```json
{
  "protocolVersion": 1,
  "clientCapabilities": {
    "fs": {"readTextFile": true, "writeTextFile": true},
    "terminal": true,
    "elicitation": {"form": {}},
    "session": {"configOptions": {"boolean": {}}}
  },
  "clientInfo": {"name": "zed", "version": "0.200.0"}
}
```

pigo 响应：

```json
{
  "protocolVersion": 1,
  "agentCapabilities": {
    "loadSession": true,
    "promptCapabilities": {"image": true, "audio": false, "embeddedContext": true},
    "mcpCapabilities": {"http": true, "sse": true},
    "sessionCapabilities": {
      "list": {},
      "resume": {},
      "close": {},
      "delete": {},
      "title": {}
    }
  },
  "agentInfo": {"name": "pigo", "title": "pigo", "version": "<build.version>"},
  "authMethods": []
}
```

要点：

- `protocolVersion`：只支持整数 `1`。客户端发送 `1` 返回 `1`；发送其他版本时仍响应协议版本 `1`（不报错），由客户端决定是否继续或断开。
- `agentInfo.version` 来自 `cmd/pigo` 注入的 `Options.Version`（ldflags 的 `main.version` 或 `dev`）。
- `promptCapabilities`：`text` 始终支持（schema 无单独字段）；`image: true`（ACP image block 可映射到 `agentcore.ImageContent`，base64 内联）；`audio: false`；`embeddedContext: true`（支持 `resource` 内联文本/图片与 `resource_link` 文本化）。
- `loadSession: true` 表示支持 `session/load`；`sessionCapabilities` 声明 `list`/`resume`/`close`/`delete`/`title`；**不声明** `options`（不实现 `session/options`，也不接受 setup 的 `configOptions` 初始值），不声明 `fork`、`additionalDirectories`、`systemPrompt`、`subagents`、`auth` 等未实现能力。
- `authenticate`：无认证方式；收到时返回 `{}`（兼容客户端空调用），实际 provider 凭据仍从环境变量 / `~/.config/pigo/config.toml` / pigorc / `--api-key` 解析。凭据缺失在首次 prompt 时表现为运行错误（见 §3.5），不写 stdout 日志；provider 解析失败在 `session/new` 或首次 prompt 表现为 JSON-RPC 错误。
- 重复 `initialize` 返回 `-32600`；客户端 `clientCapabilities` 存入 `Server.clientCaps`：
  - form elicitation 支持判定（与 pinned `ElicitationCapabilities::supports_form() = form.is_some()` 一致）：`clientCapabilities.elicitation` 为对象，且其 `form` 键**显式存在且非 null**（`{}` 计入支持；`{"form":{}}` 是文档化的标准声明）。`elicitation` 省略/null/`{}`、`form: null`、`form` 类型错误、仅 `url`、`{"form":null,"url":null}` 均视为不支持。
  - `clientCapabilities.session.configOptions.boolean` 记录但基线不输出 boolean 选项。
  - `clientCapabilities.session.notices` 记录（省略/null 不支持，`{}` 或非 null 对象即支持）；支持时按 §3.6 把 host `Notice` 映射为 ACP `notice`，未声明时不发送。
  - `fs`/`terminal`/`subagents` 仅记录供后续阶段，不改变本地工具行为。

### 3.3 会话方法总览

| 方法 | 方向 | 说明 |
|---|---|---|
| `initialize` | client → agent | 能力协商；见 §3.2。 |
| `authenticate` | client → agent | 空实现，返回 `{}`。 |
| `session/new` | client → agent | 创建新会话与 host；返回 `sessionId`、`modes`、`configOptions`。 |
| `session/load` | client → agent | 恢复持久化会话，先同步回放历史 update，再返回 `modes`、`configOptions`（响应无 `sessionId`）。 |
| `session/resume` | client → agent | 恢复/附加会话但不回放历史；返回 `modes`、`configOptions`。 |
| `session/list` | client → agent | 列出可恢复会话；支持 `cwd` 与 `cursor`；返回 `sessions`、`nextCursor`。 |
| `session/delete` | client → agent | 关闭（若活跃，等待 finalizer）并删除会话 JSONL；未知/已删除幂等 `{}`。 |
| `session/close` | client → agent | 关闭活跃 host 并移出内存，不删文件；未知/不活跃幂等 `{}`。 |
| `session/set_title` | client → agent | 规范化并立即持久化标题；返回 `{"title": stored}`；支持非活跃持久会话。 |
| `session/set_mode` | client → agent | 在可用 modes 间切换（`default`/`plan`）。 |
| `session/set_config_option` | client → agent | 改 `mode`/`model`/`thinking`；返回最新 `configOptions`。 |
| `session/prompt` | client → agent | 提交用户提示；等待本轮结束，返回 `stopReason`。 |
| `session/cancel` | client → agent（通知） | 取消当前运行与排队中的 prompt；无响应。 |
| `$/cancel_request` | client → agent / agent → client（通知） | 协议级请求取消：入站取消进行中的 prompt/load/resume/new；出站取消 pending 的 elicitation/permission（见 §3.1）。 |
| `session/update` | agent → client（通知） | 流式文本/思考/工具/用量/模式等更新。 |
| `session/request_permission` | agent → client（请求） | 权限请求；等待 `outcome`。 |
| `elicitation/create` | agent → client（请求） | 问题工具的交互表单；等待 `action` + `content`。 |

未列出的方法（包括 `session/options`、`session/fork`、`session/set_model`、`fs/*`、`terminal/*`）返回 `-32601`；`session/options` 因不声明 `options` 能力必须返回 `-32601`。

> 方法名/字段名以实施时固定的 ACP schema v1（commit `e4c973c6…`）为准；若该版本字段名有差异，以 pinned schema 为准调整 `protocol.go` 与协议契约测试，架构与语义不变。

### 3.4 `session/new` / `load` / `resume` / `close` / `delete`

公共请求字段：

- `cwd: string`：必填，必须为已存在的绝对目录（`filepath.IsAbs` 且 `os.Stat` 为目录）；pigo 用 `filepath.Clean` 后的路径，不做 symlink 解析，保留用户路径。`session/load`/`resume` 时，若已存 header 的 `Cwd` 非空，必须与清理后的请求 `cwd` 完全相等，否则 `-32602`；**旧 session 的 `header.Cwd` 为空视为未知，接受请求 cwd**（不拒绝），并在 host resume 时把请求 cwd 采纳为会话 cwd（`header.Cwd` 缺失时由 host 的 `buildBinding` 以 `Spec.Cwd` 回填并随下一次持久化写回，保证 close 后仍在 `session/list` 可见）；活跃会话以请求 cwd 为准。`session/new` 一律用请求 cwd。
- `mcpServers?: McpServer[]`：可选；默认 `[]`（pinned schema 标记 `mcpServers`、`args`、`env`、`headers` 为 required，但带 null-default/宽松语义；pigo 接受省略/null 是**有意宽松超集**，由协议契约测试冻结）。校验与规范化见 §4.4；唯一 `name`；stdio（`name`+`command` 非空，接受无 `type` 与 `"type":"stdio"` 两种写法，可选 `args`/`env` 数组）或远程（`type: "http"|"sse"` + `url` + 可选 `headers` 数组）二选一，其他 `type` → `-32602`；env/headers 每项 `name`/`value` 非空；非法 → `-32602`。
- `additionalDirectories?: string[]`：基线**仅接受省略或空数组**；非空 → `-32602`，错误信息明确 `additionalDirectories is not supported yet`。
- `systemPrompt?: {mode, content?}`：因不声明 `systemPrompt` 能力，**非空对象 → `-32602`**（省略/null 接受）。
- `configOptions?: InitialSessionConfigOption[]`：因不声明 `options` 能力，**非空数组 → `-32602`**（省略/null/`[]` 接受）。

`session/new`：

```json
// request
{"cwd": "/repo", "mcpServers": []}
// response
{
  "sessionId": "20261205-120000-123456-abcdef12",
  "modes": {"currentModeId": "default", "availableModes": [
    {"id": "default", "name": "Default", "description": "Normal tools with permission prompts."},
    {"id": "plan", "name": "Plan", "description": "Read-only: side-effecting tools are denied."}
  ]},
  "configOptions": [ ... ]
}
```

- 预分配 `session.NewID(time.Now())`（格式满足安全 ID），传给 `agenthost.Spec.SessionID`；文件在该会话第一次持久化时创建（与现有行为一致）；`set_title` 可提前 seed header（§3.12）。
- `--read-only` 时只返回 `plan`，`currentModeId: "plan"`。
- 会话创建失败（cwd 无法访问、`SetupEnvInContext` provider 解析/组件初始化错误、MCP 参数错误、`agenthost.NewContext` 错误、请求 ctx 取消）返回 JSON-RPC 错误（参数类 `-32602`、内部/环境类 `-32603`、请求取消 `-32800`），不保留半成品会话；资源清理由两层责任完成：`setupEnv` 在错误路径回滚其本次创建且尚未移交的资源，`HostFactory` 仅在 `agenthost.NewContext` 失败时关闭 `env`（`run.CloseEnv` 幂等，见 §4.1）。
- 凭据缺失不会在 `agenthost.NewContext` 失败；首次 prompt 时以运行错误返回（见 §3.5/§3.8）。

`session/load`：

- 请求含 `sessionId`、`cwd`、`mcpServers`。先校验 ID 语法（§4.5，非法 → `-32602`）。
- 会话必须存在于 store 或当前内存；否则 `-32002` + `data.sessionId`；子会话 → `-32602`。
- 若会话已在内存中：
  - 仅当会话状态为 `idle` 且无 active/queued prompt、无运行中维护、无后台 sub-agent（`!Snapshot().Busy && !Running && !ShellBusy && !Gate.Active && !Reload.InProgress` 且 `SubAgentsSnapshot()` 为空；`Operation` 仅作展示，不作准入）时允许：在 `lifeMu` 下置 `replaying`，通过事件泵的 emit gate **暂停 update 写出但继续消费并缓冲帧**（见 §4.2，不丢帧）；通过 `HistorySnapshot()` 取历史，在无新帧到达的前提下同步写出全部历史 update；随后恢复 gate 并按原顺序 flush 缓冲帧（若有），最后置 `idle` 并返回 `modes`/`configOptions`；不重建 host。若回放期间已有新帧到达（说明 host 并非真正空闲，且 `HistorySnapshot` 可能已同时包含新消息），则不丢弃这些帧：先恢复 gate、按原顺序 flush 已缓冲帧（此时不等待 host 收敛，避免死锁），返回 `-32900` 并保持 `idle`；host 的真实 run 继续运行，客户端可稍后重试 load。不重建 host。
  - 任何非 `idle` 状态（`loading`/`replaying`/`closing`/`running` 或非空闲）→ `-32900`（SessionBusy）。因忙被拒绝的活跃 `load` 不改变会话状态（仍为 `idle`）。
- 若不在内存：在会话 map 中放置 `loading` 占位（重复 load 返回 `-32900`，任何其他会话请求返回 `-32900` 而非未知）；用 `ResumeID` + 请求 cwd 创建 host；取得 `HistorySnapshot().History`；**在启动事件泵前**同步回放全部历史（§3.7）；启动事件泵、置为 `idle` 并发布到可服务状态；最后返回响应（响应只含 `modes`、`configOptions`，schema 的 `LoadSessionResponse` 无 `sessionId`）。任何一步失败清理 host 与 map 占位并返回错误。
- 非活跃 `load` 回放期间（`loading`）**尚未启动事件泵**；活跃 `load` 回放期间（`replaying`）**既有事件泵继续运行**并经由 emit gate 缓冲帧（不得停止消费，否则 `host.go` 64 槽事件通道会阻塞 host）。两种状态该会话都不接受 prompt/mode/config（`-32900`），避免事件与历史交错。

`session/resume`：

- 与 `load` 相同的参数校验与会话定位，但**不回放历史**。
- 若已在内存：会话处于 `loading`/`replaying`/`closing` → `-32900`；`idle`/`running`（无排队 prompt）可直接返回当前 `modes`/`configOptions`，但要求传入的 `mcpServers` 与已建立快照一致：空 `mcpServers`/省略 = 保持不变并接受；非空且规范化后与快照**完全不同** → `-32602`；规范化比较忽略 server 顺序，env/headers 按 key 排序比较，args 保序，transport 归一化为 `stdio`/`http`/`sse`（见 §4.4）。
- 若不在内存：`loading` 占位 → 创建 host（`ResumeID`，不带客户端 MCP 或按请求注入；取消语义与清理同 `load`）→ 不启动回放 → 启动事件泵 → 置 `idle` 后返回 `modes`/`configOptions`。若 `mcpServers` 为空，只使用全局配置的 MCP；客户端 MCP 不持久化在 JSONL，因此非活跃 resume 无法恢复之前的客户端 server。
- 会话不存在 → `-32002` + `data.sessionId`；子会话 → `-32602`；cwd 规则同 `load`。

`session/close`：

- 校验 `sessionId` 语法；非法 → `-32602`。合法但不存在/不活跃（含已关闭）→ `{}`（幂等成功）。
- 活跃（含 `loading`/`replaying`）：在生命周期锁下置为 `closing`，从可服务 map 入口移除/拒绝新请求；等效一次 `session/cancel`（见 §3.5），然后等待 `host.Close(ctx)`（使用有界 grace，默认取 `Options.CloseGrace` 或 15s）。`loading` 且 host 尚未构建完成时没有 `host` 可关闭：取消该 `HostFactory` 的 ctx，等待其构建 goroutine 收敛（工厂必须已清理其创建的资源，§4.1），再清理 map 占位并返回 `{}`；这与 `replaying`/`idle`/`running`（host 已存在，走 cancel + `host.Close`）不同。`session/cancel` 通知**不**中止 `loading` 构建（取消对象是 prompt turn；构建中会话只是自然收到 `-32900`），中止构建只由 `session/close`/`session/delete`/该请求的 `$/cancel_request`/连接关闭触发。
  - `Close` 正常返回（含 `CloseResult` 的 `SaveWarning`/`PersistErr`）：等待事件泵退出（`pumpDone`，有界），最终移除会话并返回 `{}`。`CloseResult.PersistErr` 若存在只记 `diag`（不因保存警告失败；仅 `Close` 返回非 nil 错误时才映射 `-32603`）。
  - `ErrCloseTimeout` 或其他错误 → `-32603`；finalizer 仍在后台运行，会话保持 `closing` 直到 finalizer 完成（后续 `close` 再次等待/返回结果；不再作为可服务会话）。
- 关闭失败资源仍尽力释放；prompt 等待者与交互等待者由泵/关闭路径以 cancelled/closed 结束（§4.2）。
- `session/close` 只针对内存中的活跃会话语义；仅落盘的会话合法但“不活跃” → `{}`（与 ACP “Closing a session that does not exist still succeeds” 一致；客户端用 `session/delete` 删除持久化会话）。

`session/delete`：

- 先校验 `sessionId`（安全 ID 规则 §4.5，非法 → `-32602`）。
- 若活跃：走 `close` 路径；若 close 超时/失败 → `-32603` 且**不删除文件**（finalizer 可能稍后落盘，避免竞争）；仅在 close 成功完成并移除会话后执行 `Store.Delete(id)`。
- 若仅落盘：`Store.Delete(id)`；不存在/已删除 → `os.ErrNotExist` 映射为幂等 `{}`。
- 存在/成功删除或本就不存在：返回 `{}`。只删目标会话文件；不删 sub-agent 子会话文件（D15）。

### 3.5 `session/prompt` 与 `session/cancel`

`session/prompt` 请求：

```json
{"sessionId": "...", "prompt": [
  {"type": "text", "text": "Fix the failing test"},
  {"type": "image", "data": "<base64>", "mimeType": "image/png"}
]}
```

处理流程：

1. 校验 `sessionId` 语法（非法 → `-32602`）、会话存在且活跃（未知/不活跃 → `-32002` + `data.sessionId`；生命周期状态 `loading`/`replaying`/`closing` → `-32900`，统一准入见 §4.2）；校验 `prompt` 非空且每个 block 均可转换（见 §3.8）；非法输入 `-32602`，不进入 host。
2. **每会话 FIFO 串行**：适配器维护显式队列（`promptMu` + slice + 每个 waiter 的 `chan promptResult`），读循环在启动 handler goroutine 之前分配到达 ticket；**入队本身在读循环内完成**（或在 `promptMu` 下按键 ticket 有序插入），保证同会话请求入队顺序与读循环接收顺序一致；同一时刻只有一个 prompt 被派发到 host。不使用容量 1 的 channel 令牌。后续请求在队列中等待，不依赖 host 内队列。
3. 转换为 `SubmitRequest{Content: agentcore.ContentList, Display: 文本摘要, NoQueue: true}`（`NoQueue` 为新增字段，见 §4.1/§4.2）；`Display` 取文本块拼接（用于转录/标题预览），不重复解析图片路径。
4. 派发该 waiter 时（仍持有会话队列锁做出“正在提交”状态变更）：
   - 若 waiter 已被 `session/cancel` 标记取消（且不在运行），不调用 host，直接返回 `{"stopReason":"cancelled"}`。
   - 否则等待 host 空闲（**只使用派生状态，不用展示用 `Snapshot().Operation`**）：`!Snapshot().Busy && !Snapshot().Running && !Snapshot().ShellBusy && !Snapshot().Gate.Active && !Snapshot().Reload.InProgress`（`fin` 在 `Done` 之后才发布空闲快照，所以紧接 `Done` 的下一次提交必须等这一拍，或容忍 `ErrBusy` 重试）；取消标记在等待期间到达则返回 `cancelled`。等待有界（例如 5s 轮询/条件变量；超时映射 `-32900`）。
   - 调用 `host.Submit(context.Background(), req)`（`Submit` 的 `ctx` 不用于 run ctx，见 §4.1）：
     - `SubmitStarted`：记录 `activeRunID = res.RunID`，标记 waiter 为 running，等待该 run 的 `Done`（或等待者被取消/会话关闭）。
     - `SubmitQueued`：`NoQueue:true` 下必须不出现；若因 host 缺陷/竞态仍出现，**立即**调用可选 `WithdrawQueued(res.QueueID)` 撤回该项，并以 `-32900` 拒绝该 prompt（若 waiter 已取消则返回 `cancelled`）。**不等待 `RunStarted`/`QueueID`、不跟踪 host 队列、绝不按 `Content` 匹配**——host 的 steering/follow-up 消费队列项时不会发新的 `RunStarted`，等待会挂死。host 未实现可选 `WithdrawQueued` 或返回 false（项已被消费/未知）时记录 `diag` 并返回 `-32603`（明确失败，不静默遗留）。
     - `SubmitAwaitingReload`：`NoQueue:true` 下同样必须不出现（ACP 不安装 Reloader，§4.1）。`SubmitAwaitingReload` 的 `QueueID` 恒为 0，没有可传给 `WithdrawQueued` 的标识，因此**不尝试撤回/清理 payload**：按 host 契约违背处理，记录 `diag.Diagf` 并以 `-32603` 失败该 prompt（不挂死、不按 Content 匹配）。首次 auto-reload parking 的 payload 现已有非零 ID（§4.1 `ensureQueueIDLocked`），但 ACP 不依赖它做关联。
     - `SubmitRefused`（`ErrBusy`/`ErrClosed`/nil）或错误：`ErrClosed` → `-32002`（会话已关闭）；`ErrBusy` → `-32900`；其他 → `-32603`。
   - 取消竞争：`Submit` 调用期间 `session/cancel` 或 `$/cancel_request` 可能到达。取消处理器在 `promptMu` 下设置 waiter 的 `cancelRequested`；此时 waiter 仍处于 `submitting`（尚无 `runID`），**不**建立屏障也不调用 `CancelDetailed`（见下“取消所有者”）。派发器在 `Submit` 返回、重新取锁时若发现 `cancelRequested` 且拿到 `SubmitStarted`：绑定 `runID`、标记 `running`，成为取消所有者——先在 `promptMu` 下置 `cancelPending=true`（若未置），释放锁调用 `host.CancelDetailed()`，校验 `Operation==CancelOpRun && RunID==waiter.runID` 后重新取锁写 `cancelConfirmed`、清 `cancelPending`、广播 `cancelSettled`，若 `doneRecorded` 则 `finalizeWaiterLocked`；若 `Done` 已先到达且已被泵结算（`finished=true`，说明 run 实际自然结束），则不再取消、保留真实结果；保证“先取消、后启动”的 run 被立即取消，且不会在取消确认前被误判为 `end_turn`。
5. 事件泵处理该 run 的 `TextDelta`/`ThinkingDelta`/`ToolStart`/`ToolEnd`/`TurnEnd`/`Telemetry`/`Done`；`Done` 先补齐并清理工具卡片与最终 update，再通知 prompt 等待者，保证所有 `session/update` 先于 `session/prompt` 响应写出。`Done` 后派发器还会等待 host 快照回到空闲（或下一次提交时等待）再派发下一个排队 prompt。
6. 响应（`stopReason` 与错误映射；事实来源 = 事件泵为该 run 记录的 `TurnEnd.Message.StopReason`/`ErrorMessage` + `Done.Err` + **实际取消确认**，见 §3.8）：
   - **取消决策屏障与取消所有者（R3-01）**：`stopReason` 的最终判定不在事件泵内做，而是由 waiter 结算函数 `finalizeWaiterLocked(w)` 在 `promptMu` 下一次性完成；它必须同时等到“泵已记录该 run 的终态事实（`doneRecorded`）”和“任何进行中的取消决策已落地（`!cancelPending`）”。协议：
     - `beginCancelLocked(w) bool`：`promptMu` 下调用；若 `w.cancelPending` 已为真 → 返回 false（已有取消所有者，调用方只设置 `cancelRequested` 后返回，不重复决策）；否则置 `w.cancelPending=true`、若 `w.cancelSettled == nil` 则创建 `make(chan struct{})`，返回 true。**只有 owner** 可以清除屏障并结算。
     - owner（针对正在运行的 waiter：`session/cancel` / `$/cancel_request` 处理器；针对 `submitting` waiter：派发器在 `Submit` 返回后）释放 `promptMu` 调用 `host.CancelDetailed()`；重新取锁：若 `Stopped==true && Operation==CancelOpRun && RunID==w.runID` 则 `w.cancelConfirmed=true`；置 `w.cancelPending=false`，若 `w.cancelSettled != nil` 则关闭并置 nil（唤醒所有等待者）；若 `w.doneRecorded` 则 `finalizeWaiterLocked(w)`；否则返回，由泵在收到 `Done` 时结算。
     - 泵收到 `Done`：`promptMu` 下写入事实（`doneErr`、`hadTurnEnd`、最后 `TurnEnd.StopReason`/`ErrorMessage`、`SaveWarning`）并 `doneRecorded=true`；若 `w.cancelPending` 为真则**不结算**、直接返回（owner 收尾后会结算）；否则 `finalizeWaiterLocked(w)`。
     - 等待 `cancelSettled` 的观察者（`session/close` 需要等待在途取消落地时）只在 `promptMu` 下观察到 `cancelPending==true` 时捕获 channel，在锁外 `select` 该 channel / ctx；owner 关闭 channel 后唤醒。
     - 因 ACP 每会话至多一个活动 waiter（FIFO 串行），同一时刻至多一个 owner 在调用 `CancelDetailed`；`promptMu` 保证 owner 的屏障设置在 `CancelDetailed` 之前完成，泵被 `promptMu` 串行化后必然看到 `cancelPending` 或 `doneRecorded`。因此不存在“`CancelDetailed()` 已返回 `Stopped==true`，但泵先看到 `Done` 并据多轮 `tool_use` 返回 `end_turn`”的窗口。
   - **取消判定以实际取消为准**：取消方在锁外调用 `host.CancelDetailed()`；仅当 `Stopped == true`，且（对运行中的 waiter）`Operation == CancelOpRun` 且 `RunID == waiter.runID` 时才把该 waiter 标记 `cancelConfirmed`。`Done` 由 `emitDone` 在标记 `run.finished` 后发出，因此“`Done` 已自然结束但 waiter 尚未结算时收到 cancel”得到 `Stopped == false`——此时**保留真实结果**（`end_turn`/`max_tokens`/`-32603`），不得改写为 `cancelled`。
   - `finalizeWaiterLocked(w)` 判定顺序（`w` 已完成提交/取消决策）：`Done.Err != nil` → 若 `cancelConfirmed` 则 `{"stopReason":"cancelled"}`，否则 `-32603`（消息取 `Done.Err` 文本，清理密钥/换行）；否则若 `cancelConfirmed` 或最后一个 `TurnEnd.Message.StopReason == "aborted"` 或无任何 `TurnEnd` → `{"stopReason":"cancelled"}`；否则 `StopReason == "error"` → `-32603`（消息取 `ErrorMessage` 或通用“run failed”）；否则 `length` → `max_tokens`；否则 `end_turn`/`tool_use`/空 → `end_turn`。结算后置 `finished=true` 并唤醒 waiter（`done` channel / `sync.Cond`）。
   - **无 `TurnEnd` 的取消路径**：run 在流中途被取消时 loop 的 `finish()` 只在上下文中记录 `aborted` 终态并关闭流，`DrainStream` 返回 `nil`（`Done.Err == nil`），且可能没有 `TurnEnd`；因此“该 run 没有任何 `TurnEnd` 帧”本身即取消信号（正常完成/错误总有 `TurnEnd`）。取消相关路径下 `Done.Err` 通常不携带 `context.Canceled`（不要据此判断）；但 `DrainStream` 返回的其他 stream/result 错误（如异常关闭的 `ErrStreamIncomplete`）会原样进入 `Done.Err`，按上面的 `Done.Err != nil` 分支处理。
   - `Done.SaveWarning` 不使 run 失败：记录 `diag.Diagf`，仍按上述确定 stopReason。
   - `max_turn_requests` / `refusal` 当前 runtime 不产生；基线不发送这两种 stopReason（保留扩展点）。

`session/cancel`（通知）：

- `sessionId` 缺失/未知：忽略并 `diag.Diagf`；子会话 ID：忽略。
- 对匹配活跃会话（**会话级取消**，`cancelSession`）：在 `promptMu` 内把队列中**所有** waiter 标记 `cancelled` 并移除（立即唤醒返回 `{"stopReason":"cancelled"}`）；对活动 waiter 置 `cancelRequested=true`。若活动 waiter 正在运行（有 `runID`）：`beginCancelLocked` 成为 owner（已 pending 则只置标记并返回），释放锁后调用一次 `host.CancelDetailed()`，重新取锁按 `Stopped==true && Operation==CancelOpRun && RunID==waiter.runID` 写 `cancelConfirmed`、清 `cancelPending`、广播 `cancelSettled`，若 `doneRecorded` 则 `finalizeWaiterLocked`。若活动 waiter 处于 `submitting`（尚无 `runID`）：取消方只置标记并返回，**不调用** `host.CancelDetailed()`；派发器在 `Submit` 返回后按同一 owner 协议取消并结算（见 §3.5 第 4/6 步）。若只有排队 waiter，不调用 `host.CancelDetailed()`。
- 不等待、不写响应；`host.Cancel` 明确**不触碰 host 自己的队列**（ACP 不使用 host 队列，见 `NoQueue`），因此不需要撤回 host 排队项；`SubmitQueued` 兜底在派发器内立即 `WithdrawQueued`（§3.5 第 4 步），取消路径无需处理。
- 会话级取消只影响当前会话的 prompt turn 及其排队项；不影响其他会话或该会话后续新 prompt（waiter 各自携带取消标记，不使用全局 generation）。owner 在屏障落地后等待 `Done`/泵终态（由 `finalizeWaiterLocked` 统一结算）：`cancelConfirmed` → `cancelled`；`Stopped == false` 说明 run 已自然结束或无可取消操作，保留真实结果。取消该 run 时，只对属于该 run 的 pending 交互出站调用发 best-effort `$/cancel_request` 并取消其 `Call` ctx（§3.1）。
- `$/cancel_request {requestId}`（**请求级取消**，`cancelPromptWaiter(target)`；见 §3.1）指向进行中的 `session/prompt` 请求时，**只**取消该请求的目标 waiter：目标仍在队列 → 仅从队列移除该 waiter 并置 `cancelled`，唤醒其等待者返回 `{"stopReason":"cancelled"}`，**不调用 `host.CancelDetailed()`、不影响当前运行或其他 waiter**；目标正在运行 → 仅对该目标 `beginCancelLocked` 成为 owner，并在锁外调用 `host.CancelDetailed()`，仅当 `Operation == CancelOpRun && RunID == target.runID` 时标 `cancelConfirmed`（不会取消别的 run）；目标处于 `submitting` → 仅置 `cancelRequested`，由派发器在 `Submit` 返回后按 owner 协议取消并结算。注意 `host.CancelDetailed()` 是 host 级操作；若目标 waiter 正在运行且 host 同时有维护操作，只有 `Operation==CancelOpRun` 且 `RunID` 匹配才会计入该 waiter，其他 waiter 的结果保持各自事实。
- `$/cancel_request` 指向进行中的 `session/load`/`session/resume`/`session/new` 时，取消该请求的 ctx 并返回 `-32800`（见 §3.1/§4.1）。`session/cancel` 通知**不**作用于 `loading` 构建（§3.4）。

### 3.6 `session/update` 映射

所有会话通知形如：

```json
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"...","update":{...}}}
```

| host / 适配器事实 | ACP `update.sessionUpdate` | 字段要点 |
|---|---|---|
| 用户提示/历史用户消息 | `user_message_chunk` | `content`（text/image block）；回放时按稳定可选 `messageId`。实时 prompt 不由 agent 回显（客户端已显示），基线实时 turn 不发 `user_message_chunk`。 |
| `TextDelta` | `agent_message_chunk` | `content: {type:"text", text: delta}`；每 turn 同一可选 `messageId`（如 `asst-<runID>-<turn>`，schema 中 `messageId` 可选，协议测试冻结是否省略）。 |
| `ThinkingDelta`（累计值） | `agent_thought_chunk` | `content: {type:"text", text: delta}`；按前缀差分，只发新增后缀。 |
| `TurnEnd` 的最终 `Message`（文本/思考） | `agent_message_chunk` / `agent_thought_chunk`（补齐） | 若流式 delta 漏发，则补发缺失后缀；已完整发出则不重复。 |
| `ToolStart` | `tool_call`（首次）或 `tool_call_update`（若权限卡片已创建） | `toolCallId`、`title`（工具名 + 参数摘要）、`kind`、`status: in_progress`、`rawInput`、可选 `locations`。 |
| `ToolEnd` | `tool_call_update` | `status: completed`（`OK`）或 `failed`（`!OK`）；`content` 为文本结果（有上限，见下）。 |
| 权限请求（`Approver` 被调用） | `tool_call`（先发） | `status: pending`、`title` 为“工具名: InputPreview 摘要”、`rawInput` 为 `{"preview": InputPreview}`（`PermissionRequest.InputPreview` 是字符串，无结构化 args）；随后发 `session/request_permission`。 |
| `TurnEnd.Results` 中未在 tool card 出现过的结果（如被权限/策略阻止：该路径不产生 `ToolStart`/`ToolEnd`） | `tool_call` / `tool_call_update` | 无卡片则发 `tool_call`（带 `title`=工具名、`status: failed`、内容为错误文本）；pending 卡片则 `tool_call_update` failed。 |
| `Done` 时仍未完成的卡片 | `tool_call_update` | `status: failed`，内容说明“run ended before tool completed”/cancelled。 |
| `Telemetry` | `usage_update` | `used = Ev.ContextTokens`；`size = Ev.ContextWindow`；当 `ContextWindow <= 0` 时不发该 update。一次 run 多次遥测以最后一次为准（或 schema 允许时逐次）。不伪造 0 值。 |
| `SubAgentProgress` / `SubAgentEnd` | （基线忽略） | 父 `task` 工具卡片保持 `in_progress`，子进度不映射为独立 update；后续阶段可映射为 ACP subagent 或工具内容更新。 |
| `CompactionStart` / `Compaction` | （基线忽略） | 自动压缩静默完成；后续阶段按客户端能力发 `compaction_update`。 |
| `Notice` | 客户端声明 `clientCapabilities.session.notices`（`{}`）时发 `notice`（`severity: "warning"`、`title`=截断后的 Notice.Text，trim 后为空时回退 `"Notice"` 以保证 schema `minLength: 1`、无 `description`）；未声明时 `diag.Diagf` 并忽略 | 不把 hook 提示/诊断伪装成 assistant 文本；`notice` 仅在客户端声明能力时发送（pinned 要求）；不伪造 severity 子类型。 |
| `ReloadNotice` | （基线忽略，`diag.Diagf`） | 热重载在 ACP 不可达（无 reloader）。 |
| 模式变更 | `current_mode_update` | `{currentModeId: modeId}`；`session/set_mode` 成功后发（`set_config_option` 改 mode 也发）。 |
| 配置变更 | 响应返回 `configOptions` | 不另发 update（避免与响应重复）；需要时后续补充 `config_option_update`。 |
| `session/set_title` | 可选 `session_info_update` | 基线跳过（响应已返回规范化标题）；后续可发。 |

细节：

- **文本与思考补齐算法**（每 run + 每 turn）：
  - `TextDelta` 直接追加到 `turnText` 并作为 `agent_message_chunk` 发出。
  - `ThinkingDelta.Text` 是累计值：维护 `thinkingEmitted`。若新值以 `thinkingEmitted` 为前缀，发差量后缀并更新；若旧值以新值为前缀，忽略；否则（provider 重置）把新值视为新 thought chunk 发出并将 `thinkingEmitted` 设为新值（不重发旧前缀）。
  - `TurnEnd`：从 `Message.Content` 提取 `TextContent`/`ThinkingContent` 并拼接为 `full`：
    - `full` 以当前已发内容为前缀 → 只发后缀；
    - 已发内容已包含 `full`（相等或更长）→ 不发；
    - `full` 为空且已发内容为空 → 不发；
    - 其他异常不一致 → 仅在当前已发内容为空时发 `full`，否则记 `diag` 不重复发送。
  - 每 `TurnEnd` 后重置 `turnText`、`turnThinking`，并记录该 turn 的 `StopReason`/`ErrorMessage` 供 §3.5 使用。
- **messageId**：普通消息 chunk 的 `messageId` 在 schema 中为可选；回放用稳定 `msg-<entryOrdinal>`（同一历史重复 load 得到相同 id）；实时用 `msg-<runID>-<turnIndex>` 或 `asst-<runID>`；同一 turn 的所有 chunk 使用同一 `messageId`。实现可省略，但协议测试必须冻结选择。
- **工具标题与 kind**：
  - `title`：人类可读，优先“工具名: 参数摘要”（例如 `bash: go test ./...`、`read: internal/acp/server.go`）；无摘要则为工具名。摘要来自 `Input` 的首个主参数（`command`/`path`/`file_path`/`pattern`/`query`/`description`）或 `RawArgs` 首行，按 rune 截断到约 120 字符。
  - `kind` 映射（已核对工具名）：`read`/`view_image`/`ls` → `read`；`write`/`edit` → `edit`；`bash`/`bash_output`/`kill_bash`/`bash_jobs` → `execute`；`grep`/`find`/`memory_search`/`schedule_list`/`todo` → `search`；`webfetch`/`websearch` → `fetch`；`task` 子 Agent 及其余工具（`question`、`config`、`goal_*`、`schedule_*`）→ `other`。
  - `locations`：若输入含 `path`/`file_path`，解析为 cwd 根的绝对路径（仅在目录根内且存在时附加），可带 1-based `line`；解析失败省略。
  - `rawInput`：`ToolStart.Input` 非 nil 时原样作为 JSON 对象；否则若 `RawArgs` 是合法 JSON 则内嵌，否则包装为 `{"raw": "<truncated>"}`。权限请求路径的 `rawInput` 仅含 `{"preview": "<InputPreview>"}`（或省略），不伪造结构化参数。
- **被阻止的调用**：权限/策略拒绝发生在 `ToolExecutionStartEvent` 之前，因此被拒调用**没有** `ToolStart`/`ToolEnd`，只在 `TurnEnd.Results` 出现错误结果——据此发 `tool_call`（`status: failed`）或更新已有 pending 卡片（§3.9）。权限门被持久 trust / `--approve` 绕过时不产生权限请求卡片。
- **工具结果内容上限**：`ToolEnd.Result` 作为 `content: [{type:"content", content:{type:"text", text: ...}}]` 发送；为保护编辑器，按 UTF-8 安全截断到 64 KiB，并附加 `\n… [truncated; full result is in the session transcript]`。会话文件仍保存完整（按 pigo 现有裁剪逻辑）。
- **工具卡片幂等**：`map[toolCallId]*toolCard` 记录是否已发 `tool_call`、是否 finalized；重复 `ToolStart`/`ToolEnd`/权限请求不得重复发同一 `tool_call`，后续一律走 `tool_call_update`。卡片 map 由会话短锁保护（权限 goroutine 与泵共享；或统一由 `emitMu` 串行化卡片状态更新）。
- **`usage_update`**：`used`/`size` 必须为非负整数且 `size > 0`；不发 0 值。`cost` 基线不提供。

### 3.7 历史回放（`session/load`）

按 `HistorySnapshot().History` 的顺序遍历消息，在返回 `session/load` 响应**之前**同步写出所有 `session/update` 通知：

| 消息 | 回放 update |
|---|---|
| `UserMessage`（真实用户） | `user_message_chunk` 逐 content block（text/image）；若内容为空则跳过。 |
| `UserMessage` 且 `Origin != ""`（`subagent_report` / `hook_guidance` / `goal_continuation`） | **仍作为 `user_message_chunk` 回放**（pinned 的 `session/load` 要求 MUST replay entire conversation；省略会让后续 assistant 回复悬空）；在首个 text block 前不伪造“user”标签（客户端自行展示）。基线记录此偏差说明：这些是 harness 注入但属于对话历史的条目。 |
| `AssistantMessage` 的 `ThinkingContent` | `agent_thought_chunk`；`Redacted` 或内容为空的块跳过（不伪造占位文本）。 |
| `AssistantMessage` 的 `TextContent` | `agent_message_chunk`。 |
| `AssistantMessage` 的 `ToolCallContent` | `tool_call`（`toolCallId=ID`、`title`/`kind`/`rawInput=Arguments`、`status: in_progress` 或 `pending`）；登记卡片。 |
| `ToolResultMessage` | 找对应 `toolCallId` 卡片发 `tool_call_update`（`completed`/`failed` + 内容：`Content` 中的 text/image 块按 ACP 内容块映射；长度按实时工具结果同一上限截断）；找不到则发 `tool_call`（`status: failed`/`completed`）补卡片。 |
| `CompactionMessage` | 跳过（基线不改写为客户端 update）。 |
| 其余/未知消息 | 跳过并 `diag.Diagf`。 |

- 回放结束时，对仍未闭合的历史工具卡片发 `tool_call_update` `status: failed`（“interrupted/unknown result”），保证客户端不悬挂。
- `CompactionMessage` 的跳过属于有意偏差（pigo 基线不使用 ACP `compaction` 能力，且不声明 `session.compaction`；pinned 要求仅在客户端声明该能力时回放 compaction update）。
- `messageId` 回放用稳定序号（`msg-<entryOrdinal>` 或 entry ID 派生），同一历史重复 load 得到相同 id；实时 chunk 用 run 派生 id。
- 回放期间**不启动事件泵**（非活跃 load），避免历史与新事件交错；`session/load` 的响应在所有回放通知之后写出。活跃会话回放时通过 emit gate **暂停 update 写出但泵继续消费并缓冲帧**，回放完成或检测到新帧后恢复并按原顺序 flush（§4.2，不丢帧），防止并发 turn 插入回放流。
- 回放可能很大：按消息逐条 `Notify`（连接写锁保证行原子性），不把整个回放缓存成超大字符串。客户端断开/ctx 取消则中止并关闭会话。
- `session/resume` 不回放；客户端自行决定是否展示历史。

### 3.8 内容块、工具与停止原因

**入站 prompt 内容块** → `agentcore.ContentList`：

| ACP block | 处理 |
|---|---|
| `{"type":"text","text":"..."}` | `TextContent`；直接保留。 |
| `{"type":"image","data":"<base64>","mimeType":"image/..."}` | `ImageContent`（`NewImageContent(data, mimeType)`）；校验 mime 为 image 且 data 非空（可 base64 校验）。 |
| `{"type":"resource","resource":{"uri":"...","mimeType":"text/...","text":"..."}}` | 内联文本 → `TextContent`（可加 URI 前缀注释）；`blob` 且 mime 为 `image/*` → `ImageContent`；文本资源 blob 经 UTF-8 校验后转文本；其他二进制返回 `-32602`。 |
| `{"type":"resource_link","uri":"...","name":"..."}` | 转 `TextContent`，形如 `[resource_link: <name>] <uri>`；模型仍通过本地工具读取可访问文件。 |
| `{"type":"audio",...}` | 不支持（`audio:false`），返回 `-32602`。 |
| 未知 type / 缺字段 | `-32602`。 |

**出站内容**：assistant 文本/思考与工具结果统一用 text content block；图片结果若后续 `ToolEnd` 暴露结构化图片再扩展。所有字符串保持 UTF-8，控制字符按 JSON 编码。

**停止原因**（schema 5 值：`end_turn`、`max_tokens`、`max_turn_requests`、`refusal`、`cancelled`）：

- 唯一事实来源是 `TurnEnd.Message.StopReason` + `ErrorMessage`（由事件泵记录最后一次 `TurnEnd`），加上 `Done.Err` 与 `CancelDetailed().Stopped` 的取消确认。`Done.Err` 非 nil 包括两类来源：host 合成错误（no session binding、prompt blocked by hook、no provider configured）与 `DrainStream` 返回的 stream/result 错误（例如事件流异常关闭且未设置结果时的 `ErrStreamIncomplete`，`runtime/render.go:149-155`、`agentcore/event_stream.go:114-132`，经 `agenthost/turn.go:168-206` 原样进入 `Done`）；provider 失败、取消、截断通常以 terminal assistant message 的 `StopReason`（`error`/`aborted`/`length`）到达 `TurnEnd`（TUI 也据此渲染，`Done.Err` 并非主通道）。
- **流 emit 取消路径**：emit 被 ctx 取消时 loop 的 `finish()` 只在上下文中记录 `aborted` 终态并关流，`DrainStream` 返回 `nil`；因此 `Done.Err` **不会**是 `context.Canceled`，该 run 可能**没有任何 `TurnEnd` 帧**。规则：无 `TurnEnd` 且无 `Done.Err` → `cancelled`。
- 映射见 §3.5 第 6 步：`Done.Err != nil` → `-32603`（若 `cancelConfirmed` 则 `cancelled`）；`end_turn`/`tool_use`/空 → `end_turn`；`length` → `max_tokens`；`aborted`、`cancelConfirmed` 或无 `TurnEnd` → `cancelled`；`error` → JSON-RPC `-32603`。所有映射在 waiter 结算（取消决策屏障解除后）一次性完成。
- prompt 空数组返回 `-32602`（与 ACP 要求至少一个 block 一致）。

### 3.9 权限请求（`session/request_permission`）

`Approver` 实现由 `HostFactory` 注入 host：

1. 收到 `agenthost.PermissionRequest{CallID, ToolName, InputPreview string, Cwd}`。
2. 发 `session/update`：`tool_call`（`toolCallId=CallID`、`status: pending`、`title="<tool>: <preview>"` 截断、`kind` 按 §3.6、`rawInput` 为 `{"preview": InputPreview}`）。若该调用已有卡片只更新。
3. 获取会话级交互槽（ctx 感知信号量，与 elicitation 共享；见 §4.3）：等待期间可被 `ctx` 取消（run cancel/close/conn close）或达到排队上限；若已取消或排队已满 → 直接返回错误（fail-closed），不发请求。成功取得槽后发 `session/request_permission`：

```json
{
  "sessionId": "...",
  "toolCall": { "toolCallId": "...", "title": "...", "kind": "execute", "status": "pending", "rawInput": {"preview": "..."} },
  "options": [
    {"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
    {"optionId": "allow_always", "name": "Allow all side-effecting tools for this session", "kind": "allow_always"},
    {"optionId": "reject_once", "name": "Reject", "kind": "reject_once"}
  ]
}
```

4. 解析响应（`RequestPermissionResponse.outcome` 是**嵌套的 tagged outcome 对象**；wire 形状为 `result.outcome = {"outcome":"selected","optionId":"..."}` 或 `result.outcome = {"outcome":"cancelled"}`，见 pinned `tool-calls.mdx:178-204`）：
   - `result.outcome = {"outcome":"selected","optionId":"allow_once"}` → `{Allow:true, Always:false}`
   - `selected/allow_always` → `{Allow:true, Always:true}`（host 的 `Always` 设置 session-wide `alwaysApproved`，即本会话此后所有 side-effect 工具免问；不写 `trust.json`）
   - `selected/reject_once` → `{Allow:false}`
   - `result.outcome = {"outcome":"cancelled"}` 或 `selected` + 未知 `optionId` 或格式非法（含把 outcome 写成扁平字符串）→ 返回错误（fail-closed 拒绝），对未知 optionId/格式记 `diag`；**不**按名称模糊匹配放宽权限。测试向量必须使用嵌套形状并拒绝扁平/缺失 `outcome` 变体的 malformed 响应。
5. 选项不包含 `reject_always`；客户端回应 `reject_always`/未知选项按拒绝处理。
6. 运行取消/关闭/连接断开时 `conn.Call` ctx 被取消 → 返回错误（拒绝）；卡片在 `Done`/关闭清理为 `failed`。按 ACP 要求，客户端收到 `session/cancel` 时应对所有 pending `session/request_permission` 回复 `cancelled` outcome；agent 若在取消后收到迟到的 `selected` 响应，仍按响应处理或（若 run 已结束）忽略，并在 `Done` 前不阻塞响应。

**权限边界事实（必须写入实现/README）**：

- 权限门在工具调用 `prepareToolCall` 阶段、`ToolExecutionStartEvent` 之前执行；被拒绝/阻止的调用不会产生 `ToolStart`/`ToolEnd`，只出现在 `TurnEnd.Results`；ACP 据此前向知识（§3.6）补 `tool_call` failed。
- 一个 assistant 消息的多个工具调用并行执行，可能并发进入权限门；交互槽（§4.3）将逐个弹出 `session/request_permission`，先来先服务，取消可唤醒排队者。
- 若 cwd 被持久 trust（`trust.json` Trusted）或 `--approve`/会话已授权（`sessionTrusted`/`alwaysApproved`），host **不调用** `Approver`，ACP 客户端不会收到 `session/request_permission`；`--read-only`/plan 下 side-effect 工具被直接拒绝而不询问。`allow_always` 是会话级、覆盖所有 side-effect 工具的授权；`Allow:false` 不改变授权状态。
- `PermissionTimeout`/`AskTimeout` 在 ACP 会话中设置为负值（无超时，由取消/关闭终结），因此客户端不响应时运行停在权限门，直到 `session/cancel` 或连接关闭。

### 3.10 问题工具（`elicitation/create`）

`Prompter.Ask(ctx, AskRequest)` 仅当 `initialize` 协商到客户端支持 form elicitation（`clientCapabilities.elicitation` 为对象且其 `form` 键显式存在且非 null，`{}` 计入支持；见 §3.2）时可用。否则返回错误 `"this client does not support interactive questions (elicitation.form)"`，由 `question` 工具转为工具错误结果，agent 继续。

- 请求构造（单个 `elicitation/create` 批处理，对应 `AskRequest.Questions`）：
  - `sessionId`：当前会话（scope 为 Session）；`mode: "form"`（schema `ElicitationMode` tag 为 `mode`，取值 `form`/`url`）；`message`（required）：所有问题的可见文本（编号列出，按协议长度上限截断并在末尾注明截断）。
  - `requestedSchema`：`{"type":"object","properties":{...}}`，扁平 object + 原始类型字段（不嵌套对象/数组；字段名仅字母数字下划线）。每个问题 `i`（从 1 开始）生成：
    - `q<i>`：`type:"string"`，`title` 为问题文本（截断至协议上限），`description` 包含选项列表与填写说明。
      - 无选项：自由文本字段。
      - 有选项且 `!Multi`：单选用 `enum: [options...]`（字符串枚举，`StringPropertySchema` 支持 `enum`）；客户端也可填非枚举值（宽松解析时进入 `Text`）。
      - 有选项且 `Multi`：`type:"array"` + `items: {"type":"string","enum":[...]}`（`MultiSelectPropertySchema`/`StringMultiSelectItems`；字段 `title`/`description` 说明多选），或为兼容简单客户端降级为 `type:"string"` + `description` 要求逗号分隔选项并在响应按逗号解析（协议测试冻结选择；基线的 form 客户端若支持 array 则优先 array）。
    - `q<i>_text`（仅当 `Options` 非空时生成）：`type:"string"`，`title:"Other answer (optional)"`，用于在不提供枚举/多选时补充自由文本，或与选项同时作答。
  - `required` 省略（允许空提交；`AskAnswer.IsEmpty` 由 question 工具处理）。
- 响应处理（`ElicitationAction` tag 为 `action`，取值 `accept`/`decline`/`cancel`；`content` 为 `map[string]ElicitationContentValue`，取值为 String/Integer/Number/Boolean/StringArray）：
  - `action: "accept"` → 读取 `content`，按问题顺序重建 `AskResponse.Answers`：
    - `Options` 为空：`Text = trim(string(content["q<i>"]))`，`Selected` 为空；非字符串/缺失 → 按字符串化或空处理（非字符串值对 string 字段返回错误）。
    - `Options` 非空且单选：`q<i>` 若精确等于某个 option → `Selected=[option]`；否则若非空 → `Text = q<i>`；若 `q<i>_text` 非空 → 追加/覆盖到 `Text`（两者都非空时用两个空格连接）；选项之外的输入一律进 `Text`，不伪造 `Selected`。
    - `Options` 非空且 `Multi`：若 content 是字符串数组 → 每段 trim 后精确匹配 option 进 `Selected`（去重、保持选项展示顺序），否则非空段进 `Text`；若是字符串 → 按逗号拆分后同上；`q<i>_text` 追加到 `Text`。
    - 未知键忽略，非字符串值（对 string 字段）/类型错误返回错误。
  - `action: "decline"` / `"cancel"` → 返回错误（“user declined”/“cancelled”），question 工具转为错误结果；不自动重问。
  - 出站错误/连接关闭/ctx 取消 → 返回错误。
- 与权限请求共用每会话交互槽（§4.3），ctx 感知，先来先服务；等待期间没有超时（`AskTimeout: -1`），由取消/关闭结束。
- 无 elicitation 能力时的错误路径必须是普通工具错误（question 工具记录错误结果，agent 继续），不能终止会话或把连接卡住。

### 3.11 模式与配置项（configOptions 优先）

**configOptions**（`session/new|load|resume` 返回，以及 `session/set_config_option` 响应）：

```json
[
  {
    "id": "mode",
    "name": "Session Mode",
    "description": "Controls how the agent requests permission",
    "category": "mode",
    "type": "select",
    "currentValue": "default",
    "options": [
      {"value": "default", "name": "Default", "description": "Normal tools with permission prompts."},
      {"value": "plan", "name": "Plan", "description": "Read-only: side-effecting tools are denied."}
    ]
  },
  {
    "id": "model",
    "name": "Model",
    "category": "model",
    "type": "select",
    "currentValue": "deepseek/deepseek-chat",
    "options": [{"value": "deepseek/deepseek-chat", "name": "DeepSeek Chat"}]
  },
  {
    "id": "thinking",
    "name": "Thinking",
    "category": "thought_level",
    "type": "select",
    "currentValue": "medium",
    "options": [
      {"value": "off", "name": "Off"},
      {"value": "minimal", "name": "Minimal"},
      {"value": "low", "name": "Low"},
      {"value": "medium", "name": "Medium"},
      {"value": "high", "name": "High"},
      {"value": "xhigh", "name": "XHigh"},
      {"value": "max", "name": "Max"}
    ]
  }
]
```

- `mode`：选项 `default`/`plan`；`--read-only` 时仅 `plan` 且 `currentModeId: "plan"`；初始 mode 为 `--read-only ? plan : default`。
- `model`：`currentValue` 取 `Snapshot().Pending.ID`（若有）否则 `Snapshot().Model.ID`；选项来源 = `host.ListModels(ctx)`（本地目录，不联网：fetched 先行、presets 随后）+ **无条件并入**当前 `Snapshot().Model.ID` 与 `Pending.ID`（`ListModels` 目录不保证含 `--model`/自定义 id），按 id 去重；目录超过 100 项时仅保留当前/Pending + 前 99 项（保证当前值永远存在）；`name` 取目录 label（缺省 id）。不把凭据/provider key 名称放入选项。
- `thinking`：全部 7 个 `agentcore.ThinkingLevel` 值（`off|minimal|low|medium|high|xhigh|max`）；`currentValue` 取 Pending/当前 `Thinking`；若为空（初次解析失败或手工构造）回退到 `off`（保证 `currentValue` 始终在该 select 的 options 集合内，满足 schema `SessionConfigValueId` 语义）。**运行时事实（已核对代码）**：pinned 树中 `ThinkingLevelMap` 只是模型元数据（`internal/provider/provider_interface.go`），请求构造直接转发 `cfg.ThinkingLevel`（`internal/runtime/stream_response.go`）并使用 provider 自身固定映射；**没有**统一的“按模型忽略/降级”消费者。因此契约只承诺：`SetThinking` 校验 7 值枚举并写入 desired；provider 是否支持某档位由其自身编码决定（可能忽略或拒绝）；README 说明该限制，不在 ACP 侧伪造降级。后续若引入运行时映射另立任务。
- **不输出 boolean 选项**（schema 要求客户端声明 `session.configOptions.boolean` 才可输出；基线统一 select）。
- **legacy `modes`** 与 `session/set_mode` 保留兼容（`modes` 结构 `currentModeId` + `availableModes`），与 configOptions 的 `mode` 同步；不声明 `sessionCapabilities.options`（因此不接受 setup 的 `configOptions` 初始值，也不实现 `session/options`）。

**`session/set_mode {sessionId, modeId}`**：

- 校验 ID/会话（未知/不活跃 → `-32002`；`loading`/`replaying`/`closing` → `-32900`）；校验 `modeId` 在可用集合；`--read-only` 下切非 `plan` → `-32602`。
- 成功：`default` → `host.SetDenySideEffects(initialDeny)`（会话启动时的 DenySideEffects 值；非 `--read-only` 时为 false）；`plan` → `host.SetDenySideEffects(true)`；更新内存 mode；发 `session/update` `current_mode_update`；返回 `{}`。
- mode 为会话内存态，不随 JSONL 持久化；重新 `load`/`resume` 重置为初始 mode（客户端可再次设置）。
- 运行中切换按 `SetDenySideEffects` 现有语义允许（写 desired/policy，下一工具调用生效）。

**`session/set_config_option {sessionId, configId, value}`**（schema 扁平 `value`：`{"value":"..."}`；`set_config_option` 请求字段为 `configId`）：

- 校验 ID/会话（未知/不活跃 → `-32002`；`loading`/`replaying`/`closing` → `-32900`）。
- `value` 必须为字符串（`{"type":"boolean",...}` 或非字符串 → `-32602`；基线不输出 boolean 选项）。
- `configId == "mode"` → 与 `session/set_mode` 同逻辑（成功后发 `current_mode_update`）。
- `configId == "model"`：
  - 先校验值在本次广告的 `model` 选项值集合（当前/Pending/目录）内；不在 → `-32602`（防止未知 id 落入 OpenRouter 兜底路由）。
  - 调用 `host.SetModel(ctx, value)`；`SetModel` 对无法解析的模型/provider 返回 `agenthost.ErrModelUnresolvable`（见 §4.1 host seam）。错误映射：`ErrBusy` → `-32900`，`ErrClosed` → `-32002`，`ErrModelUnresolvable` → `-32602`，**其他未知错误 → `-32603`**（不把内部失败伪装成 InvalidParams）。
  - 调用后再核验 `Snapshot().Pending/Model` 的目标是否等于请求值（防止 host 静默未切换）；不等 → `-32602`。不解析 `SetResult.Text`。
- `configId == "thinking"`：校验为 7 个枚举之一，否则 `-32602`；调用 `host.SetThinking`；错误映射：`ErrBusy` → `-32900`，`ErrClosed` → `-32002`，`ErrInvalidThinking` → `-32602`，**其他未知错误 → `-32603`**。
- 未知 `configId` → `-32602`。
- 成功返回 `{configOptions}`（完整最新列表，`currentValue` 取 Pending 否则 Model；若 Pending 因 `ErrBusy` 未变则列表反映旧值）。
- 运行中改配置：使用 host `permitConfigWrite` 语义（`SetModel`/`SetThinking` 允许运行时写 desired；host 只有在 sticky compaction gate 无运行等情况下返回 `ErrBusy` → `-32900`）。

### 3.12 会话列表、标题与删除

**`session/list`**：

- 请求：`{cwd?: string, cursor?: string}`（均可省略）。`cwd` 若提供必须为绝对路径（清理后比较），过滤 `header.Cwd` 完全相等；`cursor` 解析见下。
- 数据源：
  - 持久化：`session.Store.Summaries(0)`（`ListResumable` + `Preview`），排除 `IsSubAgent`；跳过 `Cwd` 为空的历史会话（`SessionInfo.cwd` 为必填绝对路径，无法诚实填写——除非该会话当前活跃在内存中，则以活跃 cwd 报告）；跳过无效文件名。
  - 活跃内存会话（含未落盘）：以内存 `sessionId`/`cwd`/`title`/`updatedAt` 覆盖同 ID 的持久化项（去重，活跃优先）；未落盘会话 `updatedAt` **固定为会话创建时的 `CreatedAt`**（会话创建时捕获一次并存在内存，绝不使用请求时间，保证换页期间游标键稳定）；`cwd` 为请求的会话 cwd。`loading`/`replaying` 不列出（未就绪）；`closing` 不列出（视为关闭中）；`idle`/`running` 列出。
- 排序：`UpdatedAt` 降序；同时间（按纳秒/完整时间比较）按 `SessionID` 降序（稳定）；ACP 端统一排序（`Store.Summaries` 只按 UpdatedAt 排序，不足以做游标）。
- 分页：每页 50；`cursor` 是不透明 base64url（内容 `{"updatedAt":"<RFC3339Nano>","sessionId":"<id>"}`），表示上一页最后一项；下一页从严格小于该键的项开始（按上述排序键）；返回 `nextCursor` 仅当还有更多项。
  - 游标校验：base64url 解码失败、JSON 非法、缺字段、`updatedAt` 无法按 `time.RFC3339Nano` 解析、`sessionId` 非法 → `-32602`。
- 会话项：

```json
{
  "sessionId": "...",
  "cwd": "/repo",
  "title": "标题或首条提示预览",
  "updatedAt": "2026-12-05T12:00:00Z"
}
```

  - `title`：`header.Title` 优先；否则 `Preview` 的首行截断（约 80 runes）；都空则省略该字段（`omitempty`）。活跃会话优先内存 `title`，未落盘且无标题时用第一条用户消息预览。
  - `updatedAt`：header 的 `UpdatedAt`（UTC，RFC3339Nano 字符串）；活跃未落盘会话用不可变的创建时间（`CreatedAt`），不用请求时间。
  - 不返回 sub-agent 子会话；无匹配时返回空数组 `[]`（不得为 null）。

**`session/set_title`**：

- 请求：`{sessionId, title}`（schema `SetSessionTitleRequest`；`title` 不可为 null）。
- 规范化：去掉控制字符、首尾空白并将内部连续空白（含换行/制表）折叠为单个空格，限制 200 runes（超出截断）。规范化后为空 → `-32602`（ACP 要求空标题返回 InvalidParams；不能清除标题）。
- 校验 ID 语法（`-32602`）；会话必须存在于内存或 store，否则 `-32002` + `data.sessionId`；子会话 → `-32602`。
- **忙准入**：活跃会话处于 `loading`/`replaying`/`closing` 时返回 `-32900`（统一准入见 §4.2）；`idle`/`running` 允许（不阻塞运行中的 turn）；不活跃的持久会话允许。
- 持久化（立即、无 dirty/延迟 flush）：
  - 若会话活跃且已有文件：调用 `Store.SetTitle(id, title)`（全局写锁内重新读取当前文件 → 设置 `header.Title` → 原子重写，保留树/entries/header 其余字段；改名前已存在的并发持久化已在此锁内串行）。
  - 若会话活跃但尚未落盘（fresh session 无文件）：调用 `Store.SetTitleSeed(header, title)`；它在同一锁内检查文件：不存在则创建 **header-only** 文件（`SessionHeader{ID, CreatedAt, UpdatedAt, Model, Provider, SystemPrompt, Cwd, Title}`；entries 为空；仅在新建文件时写入 `Cwd`，已存在文件保留其持久 `Cwd`）；已存在（例如 host 刚完成首次持久化）则转为对当前文件执行 `setTitleLocked`（保留真实 header/树，不覆写为 seed header）。之后 host 的 `AppendBranch`/压缩 `Save` 在文件基础上追加，Title 保留规则见 §4.5。若 seed 失败返回 `-32603`。
  - 若会话不活跃但已持久化：调用 `Store.SetTitle(id, title)`（内部读-改-写，无需调用方先 `LoadHeader` 再写，避免 TOCTOU）；`os.ErrNotExist` → `-32002`；其他失败 `-32603`。
  - 更新内存 `session.title`（若活跃）并返回 `{"title": stored}`（实际存储的规范化值）；响应只在持久化成功后返回。
- 运行中 `set_title` 允许（不阻塞 turn）；与 host 的 append/压缩 Save 在 Store 写锁内串行，且 **Title 只能由 `SetTitle`/`SetTitleSeed` 修改**：`Save`/`SaveEntries` 对已存在文件永不覆盖持久 `Title`（入参 Title 被忽略），因此 host 携带的旧 `header.Title` 不会回写覆盖并发标题（§4.5）。
- 持久化格式：`SessionHeader.Title string \`json:"title,omitempty"\``（位于 header 行；schema 版本仍为 3；旧读者忽略该字段）。
- 注意 `SetTitle`/`SetTitleSeed` 不修改 `UpdatedAt`（重命名不改变“最近使用”排序；列表排序仍按 `UpdatedAt`）。
- `session_info_update` 通知为可选项，基线不发送（响应已返回规范化标题）。

**`session/delete`**：见 §3.4；未知/已删除幂等 `{}`；活跃先 close 成功再删；不级联子会话。

**子会话**：`session/list` 不返回；指向子会话的 `session/prompt`/`load`/`resume`/`close`/`delete`/`set_title`/`set_mode`/`set_config_option` 返回 `-32602`；`session/cancel` 忽略。

## 4. ACP 内部设计

### 4.1 装配契约（`internal/acp/host.go`）

```go
type Options struct {
    Version           string
    Factory           HostFactory
    Store             *session.Store // nil -> session.OpenDefaultStore()
    ReadOnly          bool           // --read-only：只提供 plan，且禁止切出
    PermissionTimeout time.Duration  // 0 采用 ACP 默认（无超时 → -1）
    AskTimeout        time.Duration
    CloseGrace        time.Duration  // 0 -> 15s（session/close 等待 finalizer 的有界 grace）
}

type HostRequest struct {
    SessionID  string               // 新建：预分配 ID；恢复：待恢复 ID
    Resume     bool
    Cwd        string
    MCPServers []mcp.ServerConfig   // 已校验并转换的客户端 server
    ReadOnly   bool                 // 初始 deny-side-effects
    Approver   agenthost.Approver
    Prompter   agenthost.Prompter
}

type HostFactory func(ctx context.Context, req HostRequest) (agenthost.Host, error)
```

`cmd/pigo/acpcmd.go` 的真实工厂：

1. `run.SetupEnvInContext(ctx, req.Cwd, opts.model, opts.baseURL, opts.protocol, opts.provider, opts.apiKey, opts.noTools, opts.noSkills, opts.systemPrompt, opts.appendSystemPrompt, opts.memory.Memory.Enabled, run.NewToolPolicy(opts.allowedTools, opts.disallowedTools), run.WithMCPServers(req.MCPServers))`（`ctx` 为请求上下文；`SetupEnvIn` 保留为 `context.Background()` 包装，现有调用方不变）；
   - `--no-tools` 时 `SetupEnvInContext` 不连接 MCP（现有语义）；客户端 `mcpServers` 被忽略并记 `diag`。
   - 失败或 `ctx` 取消时，`setupEnv` 自身回滚本次创建的资源（见下），返回 `(Env{}, err)`；成功时所有资源所有权移交 `Env`。
2. 构造 `agenthost.Spec`：
   - `Model/ProviderName/Provider/BaseURL/APIKey/Protocol/ThinkingLevel/Tools/SysPrompt/Cwd` 来自 opts + env；`Cwd` 始终为请求 cwd（恢复旧会话时 host 在 `buildBinding` 内于存储 `header.Cwd == ""` 时采纳该值并回写，见下）；
   - `SessionID`（新建）或 `ResumeID`（恢复）；
   - `Approver = req.Approver`，`Prompter = req.Prompter`；
   - `PermissionTimeout`/`AskTimeout` 为负值（无超时，由取消/关闭终结）；
   - `DenySideEffects = req.ReadOnly`；
   - `Approve = opts.approve`（显式 CLI/config 的信任种子；ACP 的 `allow_always` 不写持久 trust）；
   - **`SessionStore = Options.Store`**（若为 nil 则用工厂内打开的同一个 `*session.Store`），保证 host 持久化与 ACP 的 list/title/delete 使用同一 store；
   - 共享一个 `*trust.Manager`（默认路径）供所有会话使用；
   - `Skills/Plugins/MCP/Memory/Schedule/SubAgentJobs` 来自 env；`ConfigPrompts/CliPrompts/NoPromptTemplates` 来自 opts；
   - `OnSnapshotChanged` 可置 nil（ACP 事件泵只需 host Events；状态变化通过事件与 prompt 响应体现）。
3. 不设置 `Reloader`（热重载留待后续；`/reload` 在 ACP 中不可用；`SubmitAwaitingReload` 不可达）。
4. 调用 `agenthost.NewContext(ctx, spec, prompter)`（`New` 保留为 `context.Background()` 包装；`NewContext` 的 `assemble(ctx)`/`wireHooks(ctx)` 把 ctx 传到 `DispatchSessionStart`，见表下）。若 `NewContext` 失败或 `ctx` 取消：host 未构造成功、尚未接管资源，工厂调用 `run.CloseEnv(env)` 关闭 `env.MCP`/`env.Plugins`/`env.Memory`/`env.Shell`（各非 nil 才关，幂等、按逆序）后返回错误；`ctx.Err() != nil` 时返回 `ctx.Err()`（ACP 映射 `-32800`）。成功时由 host 的 finalizer 关闭这些资源（`agenthost/close.go` 第 6b 步），工厂不得再关。注意 `agenthost.NewContext` 不会因 provider 凭据缺失失败（provider 已在 `SetupEnvInContext` 解析；缺 key 在首次 run 以 `Done.Err` 报告）；cwd 无效或 `SetupEnvInContext` 失败会在 `session/new` 报错。
5. `Options.Store` 不为 nil 时，工厂使用它；`Spec.SessionStore` 同样注入它，避免 host 自行打开默认 store 而与 ACP 的 list/title/delete 分歧。

**可取消装配与资源回滚（R3-03 / R3-04）**：

- `HostFactory(ctx, req)` 契约：必须把 `ctx` 贯穿所有可阻塞初始化，并在 `ctx` 取消或任何错误时先释放本次已创建的全部资源再返回（不把构建泄漏到后台）。
- `run.SetupEnvInContext(ctx, …)` → `setupEnv(ctx, …)`：
  - 命名返回值 `(env Env, err error)`；本地记录本次**新创建**的资源（`shell`、`memStore`、`mgr`、`mcpMgr`；`state != nil` 时复用的 `state.Shell`/`state.Memory`/`state.Plugins` 不记录、不关闭）；`defer` 在 `err != nil` 时按创建逆序关闭已记录资源（`mcpMgr.Close()` → `mgr.Close()` → `memStore.Close()` → `shell.Close()`），成功时清空列表。因此 provider 解析失败、append 指令读取失败、tool-policy 校验失败、skills/prompt 构建失败、ctx 取消等**每一条**错误路径都不会泄漏 shell/插件/MCP/memory（修复 `run.go:143-162,271-333` 只返回空 `Env` 导致调用方无法清理的问题）。
  - `run.CloseEnv(env Env)`（导出辅助）：按 `env.MCP` → `env.Plugins` → `env.Memory` → `env.Shell` 顺序关闭非 nil 字段并返回 joined error；只在 host 未成功接管时由工厂调用一次（两层所有权明确：`SetupEnvInContext` 失败 → 自清；`agenthost.NewContext` 失败 → 工厂 `CloseEnv`；成功 → host finalizer）。
  - **ctx 传递点**（全部实际使用，而不是仅外围提前返回）：
    - shell 创建：`config.NewSessionContext(ctx, cwd, nil)`（`NewSession` 包装 background），prelude 用 `s.Shell.Run(ctx, …)`；取消返回 `ctx.Err()` 并关闭 shell。
    - 插件：`plugin.DiscoverContext(ctx, dir, warn, stderr)` / `plugin.LoadContext(ctx, …)`（`Discover`/`Load` 包装 background），handshake 用 `context.WithTimeout(ctx, initTimeout)`；管理取消视为中止（关闭已加载插件并返回 `ctx.Err()`），而不是当作单插件失败跳过。
    - MCP：`connectMCP(ctx, config.CurrentMCP(), diag.Writer())` 使用 `setupEnv` 的 `ctx`；`mcp.Connect(ctx, …)` 在每个 server 前检查 `ctx.Err()`（取消即停止后续 server）；`transportFactory` 签名改为 `func(ctx context.Context, cfg ServerConfig, logw io.Writer) (Transport, error)`（`defaultTransport`/`newTransport` 同步；更新 mcp 包 5 处测试桩：`capabilities_test.go:80,148,213`、`mcp_test.go:216`、`toggle_test.go:30`）；`defaultTransport` 的 SSE setup 用 `context.WithTimeout(ctx, 30*time.Second)`（替换 `transport.go:72` 的 background）；`connectServer` 用 `m.buildTools(ctx, client)` → `client.ListTools(ctx)`（替换 `mcp.go:638` 的 background）；`NewClient` 已接收 ctx；连接/握手取消时关闭 transport 并返回 `ctx.Err()`。`Connect` 返回后 `setupEnv` 检查 `ctx.Err()`，非 nil 则走错误回滚关闭已连接的 `mcpMgr`。`Enable(ctx)` 已传 ctx，自动受益。
    - hook 装配：`agenthost.NewContext(ctx, spec, p)` → `assemble(ctx)` → `wireHooks(ctx, b, resume)` → `run.DispatchSessionStart(ctx, …)`（替换 `assemble.go:387` 的 background）；hook 运行器的 `ctx` 取消按现有 `Runner.Run` 语义终止命令。`New(spec,p)` 保留为 background 包装，其它调用方零改动。
    - 非阻塞步骤（provider 解析、append 指令、内置工具、skills 读取、`ResolveHookSet`、`buildCommandSurface`、`buildBinding`）只在阶段边界检查 `ctx.Err()`，不引入额外 goroutine。
  - `HostFactory` 失败时的资源计数保证：每个已创建资源恰好 `Close` 一次（`setupEnv` 失败自清；`agenthost.NewContext` 失败由工厂 `CloseEnv` 清；成功由 host finalizer 清）。

**Host 缝隙（`internal/agenthost` 变更）**：

- `SubmitRequest` 增加 `NoQueue bool`：
  - 在 `startRunLocked` 中，当 `NoQueue` 为真且本应入队/合并时（reporting 窗口、`maintCompactAttempt`、`maintAutoReload` payload、`h.run != nil`、`shell != nil`、`h.gate.Active`、`changed && reloader != nil`），改为返回 `SubmitRefused, nil, 0, ErrBusy`（清语义包装），不写 `h.queue`、不发 `QueueUpdate`、不触碰 `maint.payload`、**不分配队列 ID**。空闲路径与 `pending == nil` 的 pop 路径保持不变。新增字段对现有调用方零值不可见（默认 false），现有测试不变。
  - **队列 ID 惰性分配（统一 helper，R3-05）**：移除 `Submit` 顶部的 `session.go:84-85`（`h.nextQueueID++; p.ID = h.nextQueueID`），新增 `ensureQueueIDLocked(p *QueuedPrompt)`：仅当 `p.ID == 0` 时 `h.nextQueueID++; p.ID = h.nextQueueID`。**每一处**产生可携带 prompt 的路径都经它分配/保留 ID：
    1. 真实入队：`enqueueLocked(p *QueuedPrompt) uint64` → `ensureQueueIDLocked(p)` → append → `publishQueueLocked` → 返回 `p.ID`（调用方据此返回 `SubmitQueued` 的 `QueueID`）。
    2. 首次 auto-reload parking：`startRunLocked` 的 `changed && h.reloader != nil` 分支（`session.go:194-211`）在 `m := &activeMaint{… payload: &p}` 之前 `ensureQueueIDLocked(&p)`——这是最早漏掉的分配点；`SubmitAwaitingReload` 的 `SubmitResult.QueueID` 仍为 0（`outcome.go:164-172` 语义不变：payload 不在队列里，前端不按 `QueueID` 等待）。
    3. reload payload 合并：`mergeReloadPayloadLocked` 保留既有 payload 的 ID（`keep := payload.ID`；若 `keep == 0`（旧/异常状态）则对新 merged 调 `ensureQueueIDLocked`）。
    4. reload 失败回队：`runAutoReload`（`session.go:617-628`）`h.enqueueLocked(*payload)` 保留 payload 的非零 ID（`ensureQueueIDLocked` 变为 no-op）。
    因此“ID 分配一次、跨 merge/回队复用”的不变量成立；被 `NoQueue` 拒绝的 `Submit` 不推进 `nextQueueID`；`SubmitStarted` 的 `QueueID == 0` 不变。现有测试只断言非零/相等；`g15_autoreload_test.go` 增补 `pendingReloadID() != 0` 断言。
  - `Submit` 的 `ctx` 不用于 run ctx（host 运行仍以 `context.Background()` + `Cancel` 控制），ACP 取消通过 §3.5/§4.2 的显式同步处理。
  - `SubmitAwaitingReload` 只在 `reloader != nil` 时可达；ACP 不安装 `Reloader`（§4.1 第 3 条），因此 `NoQueue` 下该分支不可达；若发生按 §3.5 第 4 步视为契约违背（`diag` + `-32603`，不尝试撤回）。`runAutoReload` 的失败回退（`session.go:617-628`）在普通前端的非 `NoQueue` 路径保持原语义且 ID 稳定。
- **不新增 `RunStarted.QueueID`**（撤回 v2 设计）：host 的 steering/follow-up 消费队列项（`drainQueuedPrompts`，`assemble.go:531-557`）不会发新的 `RunStarted`，任何按 `QueueID` 等待起跑的关联都会挂死。ACP 改为「`NoQueue` + 兜底立即 `WithdrawQueued` + `-32900` 失败」（§3.5 第 4 步）。因此 `hostapi`/`hostconvert`/golden 均无变更。
- `WithdrawQueued(queueID uint64) bool`：**不加入 `agenthost.Host` 接口**（该接口的方法集被 `host_test.go` 的 `hostMethodNames`/方法数 36 冻结，且 wire 适配层/测试 fake 无需实现）。`internal/acp` 定义可选接口 `type queueWithdrawer interface { WithdrawQueued(uint64) bool }`，对 `agenthost.Host` 做类型断言；只有本地 `*agentHost` 实现该可选方法（`session.go`）：
  - 在 `stateMu` 下从 `h.queue` 删除 ID 匹配项并 `publishQueueLocked`；若该 ID 等于 pending reload payload 的 ID 则把 payload 置空并返回 true；未知 ID 返回 false。`session/prompt` 的 `SubmitQueued` 兜底使用；fake host 未实现该接口时记录 `diag` 并直接以 `-32603` 失败（不遗留等待）。
- `SetModel` 错误语义：`applyModelSwitch` 抽成返回 `(text string, err error)`；新增哨兵 `agenthost.ErrModelUnresolvable`；`SetModel(ctx,id)` 在 provider 解析失败/空 id 时返回包裹 `ErrModelUnresolvable` 的 error（而不只是文本失败句）；**仅** `SetModel` 走错误返回，命令文本路径 `/model <id>`（`registerLiveCommands` 的闭包仍调 `applyModelSwitch` 取文本）与 `Invoke` 的文本输出保持“成功文本”行为。受影响调用方逐项核对：`hostmanager/ops.go:1133`（`session.set_model`）把 `ErrModelUnresolvable` 经 `hostError` 映射为 `CodeInvalidParams`（`-32602`，需在 `hostmanager/errors.go` 增加 case）；`hostapi.ToWireError` 对未知错误默认 `-32603` 的兜底保持不变；TUI picker（`modelpicker.go:327`）已是 `if err != nil → addSystem(slashErrorMessage(err))`，会显示错误文本而不是成功文本（README/变更说明记录此行为差异）。`ErrBusy`/`ErrClosed` 仍由 `permitConfigWrite` 返回。
- `SetThinking` 校验：拒绝空值与非 7 个 `agentcore.ThinkingLevel` 枚举外的值（返回 `ErrInvalidThinking`，映射 `-32602`）；仍只拒绝 `permitConfigWrite` 的 `ErrBusy`/`ErrClosed`；不按模型校验（provider 自身编码决定是否接受；无统一运行时降级，见 §3.11）。
- **空 `Cwd` 旧会话采纳**：`buildBinding` 的 resume 分支（`assemble.go:277-290`）在 `hh.Cwd == ""` 且 `h.cwd != ""` 时把 `header.Cwd = h.cwd`（`Spec.Cwd` 即请求 cwd）；下一次 `AppendBranch`/`Save` 把它写回文件，close 后 `session/list` 仍可见。`load`/`resume` 的 cwd 匹配规则见 §3.4（非空必须相等；空视为未知接受并采纳）。
- `Spec.SessionStore` 已有；ACP 工厂注入以共享 store。

启动配置：

- `pigo acp` 在启动时通过 `resolveConfigWithChanged(opts, cwd, nil, fs.Changed)` **一次**完成配置加载（`resolveConfig` 内部已调用 `loadConfigLayers`，其中 `sess == nil` 不安装 live pigorc 监听；不要再额外调用 `loadConfigLayers`，否则会重复发布 provider/pigorc env/MCP 表）。这条路径发布全局 pigorc / `config.toml` / providers / MCP / memory 表；**不为每个会话重新执行项目 `.pigorc`**。会话 cwd 的项目 `.pigo/config.json` 与 hooks 仍由 host 的 `ResolveConfig` 按 cwd/trust 处理（现有行为）。
- `--help`/`--version` 由统一 flag 处理；`pigo acp` 如带不适用参数（见 §5），启动前报 usage 并以退出码 2 结束（不进入协议）。
- 不初始化 pigorc session shell（`opts.shell` 为 nil；`SetupEnvInContext` 为每会话创建/拥有 shell，ctx 取消时自行关闭）；诊断默认静默，`PIGO_DEBUG` 才写 stderr；stdout 仅 JSON-RPC。
- 信号：`signal.NotifyContext(SIGINT, SIGTERM)` + 连接 EOF 触发优雅关闭。

### 4.2 会话状态机与并发

每个 `session` 持有：

- 生命周期状态（`stateMu` 保护）：`loading`（构造 host，仅 new/load/resume 期间）、`idle`、`running`、`replaying`（历史回放中）、`closing`、`closed`；`load`/`resume`/`close`/`delete`/`prompt`/`set_mode`/`set_config_option` 共享同一生命周期锁 `lifeMu` 或状态机转换，防止“空闲检查→回放”与“提交 prompt”竞争（Kimi F-07）。
- **统一准入谓词**（所有会话请求共用，避免各方法各列一套而漏掉 `replaying`）：
  - `busyLifecycle(state) := state ∈ {loading, replaying, closing}` → 任何会话请求（除 `close`/`delete`/`list` 的清理入口）返回 `-32900`；`closed`/不存在 → `-32002`（`close`/`delete` 合法幂等 `{}`）。
  - `session/prompt`、`set_mode`、`set_config_option`、`resume`、活跃 `load` 都必须先过 `busyLifecycle`；`session/list` 只列 `idle`/`running`；`session/set_title` 允许 `idle`/`running`（以及不活跃持久会话），在 `loading`/`replaying`/`closing` 时 `-32900`。`session/load`（非活跃）只在 map 中无项时进入 `loading`。
  - 活跃 `load` 因忙拒绝（`-32900`）时**不改变状态**（仍为 `idle`）；已在 `loading`/`replaying` 时重复 load 直接 `-32900`。
- `host agenthost.Host`；`conn *jsonrpc.Conn`；`store *session.Store`；`cwd string`；`readOnly bool`；`mcpSnapshot []mcp.ServerConfig`（规范化，§4.4）；`initialDeny bool`（`--read-only` ? true : false）；`mode string`（`default`/`plan`）；`title string`（内存覆盖，可选）。
- `cancelGen atomic.Uint64`：仅作 `session/cancel` 诊断/日志计数（不参与正确性）；取消标志按 waiter 记录。不再使用全局 generation 判定取消。
- `pumpDone chan struct{}`：host 事件泵退出信号；`pumpStop`/关闭路径见下。
- `emitMu sync.Mutex`：保证同一会话的 `session/update` 写出顺序（事件泵与权限/elicitation goroutine 共用）；只做连接写，不持 `stateMu`。
- **emit gate（回放帧缓冲，R3-02）**：`gateMu sync.Mutex` + `pendingCond *sync.Cond` 保护 `emitPaused bool`、`pendingUpdates []frame` 与 `pendingOverflow bool`（`maxPendingFrames = 1024`）。**固定锁序 `emitMu → gateMu`**（两个锁都只做内存/短写操作，不跨 host 调用），确保历史 update、缓冲帧与实时帧严格有序：
  - `sess.emit(frame)`（事件泵与权限/elicitation goroutine 共用）：先取 `emitMu`，再取 `gateMu`；若 `!emitPaused` → 释放 `gateMu`、在 `emitMu` 下写连接、释放 `emitMu`；若 `emitPaused` 且未满 → 追加到 `pendingUpdates`、释放 `gateMu` 与 `emitMu` 返回；若已满 → 置 `pendingOverflow=true`、广播 `pendingCond`，释放两锁后在 `pendingCond` 等待直到 `!emitPaused`（**不丢帧、不增长缓冲**；replay 处理溢出时不等待 host 收敛，因此不会死锁），醒来后重新按上述流程尝试写出。
  - `flushFrames()`（由 replay 在所有历史 update 写完后调用）：取 `emitMu`，再取 `gateMu`，置 `emitPaused=false`、交换整个 `pendingUpdates` 并清 `pendingOverflow`，释放 `gateMu`；**仍持 `emitMu`** 按原顺序逐帧写连接，释放 `emitMu`，最后 `pendingCond.Broadcast()` 唤醒因溢出阻塞的 emit。
  - 因为 `emit` 在暂停时绝不写连接、`flush` 在释放 `emitMu` 前写完所有缓冲帧，历史 update（replay 直接按同一 `emitMu` 同步写出）→ 缓冲帧 → 释放 gate 后的实时帧三段严格有序，无重复/乱序。`emitPaused` 期间**绝不停止泵**：泵继续从 `host.Events()` 读取并翻译，帧进缓冲。
- `interaction *interactionGate`：ctx 感知信号量（§4.3），串行化 `request_permission` 与 `elicitation/create`。
- 显式 prompt 队列：`promptMu sync.Mutex`、`promptQueue []*promptWaiter`、`promptActive *promptWaiter`、`dispatcherRunning bool`；`promptWaiter{done chan promptResult; cancelled bool; cancelRequested bool; cancelPending bool; cancelConfirmed bool; submitting bool; running bool; finished bool; runID string; ticket uint64; queueID uint64; doneErr error; hadTurnEnd bool; lastStop string; lastErrMsg string; saveWarning error; cancelSettled chan struct{}}`。`promptResult{stopReason string; err error; isErr bool}`。取消决策屏障协议见 §3.5 第 6 步：`cancelPending` 期间泵只记录事实不结算；取消方写 `cancelConfirmed` 并清 `cancelPending`、广播 `cancelSettled`，再调 `finalizeWaiterLocked`；`cancelSettled` 惰性创建、每次取消结算后关闭并置 nil。
- `cards map[string]*toolCard`（toolCallId → 卡片状态），由会话短锁或 `emitMu` 保护；turn 文本/思考游标、最后 `StopReason`/`ErrorMessage`、usage 只在事件泵 goroutine 访问（卡片状态由权限 goroutine 与泵共用，通过锁）。

**生命周期操作规则**：

- `session/new`：在 map 中创建 `loading` 占位 → host 构建 +（无需回放）→ 置 `idle` 并发布；失败移除占位。
- `session/load`（非活跃）：map 中 `loading` 占位（重复/并发请求得 `-32900`）→ 用请求 ctx 构建 host（可取消装配 §4.1）→ 取历史 → 置 `replaying`，同步回放（直写连接，`emitMu`）→ 启动事件泵 → 置 `idle`；若期间收到 `session/close`/该请求的 `$/cancel_request`/连接关闭则中止构建或回放、清理占位与 host 并返回错误（取消 → `-32800`）；`session/cancel` 不中止 load。
- `session/load`（活跃，R3-02 修订）：在 `lifeMu` 下检查状态与 quiescence：状态必须 `idle`、`promptQueue` 空、`promptActive == nil`、`!Snapshot().Busy && !Running && !ShellBusy && !Gate.Active && !Reload.InProgress`（不使用展示用 `Operation`）、`SubAgentsSnapshot()` 为空；否则 `-32900` 且保持 `idle`。满足后执行**不丢帧的回放协议**：
  1. 置 `replaying`，在 `gateMu` 下清空 `pendingUpdates`/`pendingOverflow`、置 `emitPaused=true`（既有事件泵继续消费，帧进入缓冲，不填满 host 通道）。
  2. 取 `h := HistorySnapshot()`。若 `gateMu` 下已有新帧进入缓冲（`len(pendingUpdates) > 0 || pendingOverflow`），说明 host 并非真正空闲且 `h.History` 可能已包含新消息：**不中止、不丢弃**；跳到第 5 步（恢复 + flush + `-32900`）。
  3. 无新帧：按 §3.7 同步写出 `h.History` 的全部历史 update（直写 `emitMu`，不经过缓冲）。
  4. 写完再检查 `gateMu`：若仍无新帧且 `!pendingOverflow` → 置 `emitPaused=false`、置 `idle`、返回成功（缓冲为空，无需 flush）。
  5. 若第 3/4 步之间或第 2 步时已有新帧：调用 `flushFrames()`（`emitMu → gateMu` 锁序下置 `emitPaused=false` 并按原顺序写出全部缓冲帧，随后唤醒被 `pendingCond` 阻塞的 emit 直写），置 `idle` 并**立即返回 `-32900`**（不回退已写历史、不重试、不等待 host 收敛——等待会与阻塞在 emit 的泵死锁；host 的真实 run 继续运行，客户端收到历史 + 完整实时帧，可稍后重试 load）。若 overflow 发生，同样走此路径（已缓冲帧全部 flush，阻塞的 emit 醒来后直写，一帧不丢）。
  6. 若回放被请求 ctx 取消/连接断开：调用 `flushFrames()`（不丢帧；连接已断则忽略写错误），置 `idle` 或按 close 路径清理，返回 `-32800`（若连接仍在）。
  - 不丢帧论证：缓冲期间所有实时帧都进入 `pendingUpdates` 或被 `pendingCond` 背压阻塞而非丢弃；`emitMu → gateMu` 固定锁序保证历史 update → 缓冲帧 → 释放 gate 后的实时帧三段严格有序且无重复；replay 在第 5 步一次 `flushFrames()` 后立即放开 gate 并返回 `-32900`，不等待任何 host 收敛。`emitPaused` 只影响本会话的 `session/update` 输出；`HistorySnapshot()` 是原子读，不阻塞 host。
- `session/resume`（活跃）：校验状态为 `idle`/`running`（`loading`/`replaying`/`closing` → `-32900`）；校验 MCP 快照（空=不变；非空必须规范化相等，否则 `-32602`）；返回当前 `modes`/`configOptions`。
- `session/resume`（非活跃）：同 load 但不回放；`loading` → host 构建 → 启动事件泵 → `idle`；构建期间 `session/close`/该请求 `$/cancel_request`/连接关闭中止并清理（`-32800`），`session/cancel` 不中止。
- `session/close`：在 `lifeMu` 下置 `closing`（拒绝新请求；保留 map 项至 finalizer 完成，或移入 `closingSessions` 状态供再次 close 等待）→ 若处于 `loading` 且构建未完成：取消工厂 ctx 并等待构建 goroutine 收敛（资源由工厂回滚，§4.1），清理占位后返回 `{}`；否则 → 激活取消（§3.5 会话级语义：排队 waiter 立即 `cancelled`；活动 waiter 置 `cancelRequested`，若正在运行则由 close 的取消调用成为 owner 调用 `host.CancelDetailed()` 并落地屏障，若处于 `submitting` 则只置标记、由派发器在 `Submit` 返回后作为 owner 取消；close 若观察到 `cancelPending` 可等 `cancelSettled` 后结算）→ 等待 `host.Close(ctx)`（有界 grace）→ 等 `pumpDone`（有界 grace，pump 退出后关闭工具卡片并失败任何残余 waiter）→ 置 `closed` 并移除。超时/错误返回 `-32603`，finalizer 继续，状态保持 `closing` 直到完成（后续 close 感知并等待/返回结果）。
- `session/delete`：若活跃，先按 close 完成（含 `loading` 取消构建；成功后才 `Store.Delete`）；若仅落盘，校验 ID 后 `Store.Delete`（`os.ErrNotExist` → 幂等 `{}`）。
- `session/set_title`：在 `lifeMu` 下读取会话（活跃/持久）；活跃会话在 `loading`/`replaying`/`closing` 时 `-32900`；执行 §3.12 的 Store 操作；不改变生命周期状态；不阻塞运行中的 turn（Store 写锁只与 host 持久化短临界区互斥）。

**事件泵**（每会话一个 goroutine）：

```
for {
  select {
  case ev, ok := <-host.Events():
      if !ok { failAllWaiters(cancelled/closed); finalizeOpenCards(failed); close(pumpDone); return }
      switch ev:
        RunStarted: 绑定当前待绑定的直启 waiter（唯一 active run；不存在队列关联）；重置 turn 状态；记录 run 状态
        TextDelta/ThinkingDelta/TurnEnd/ToolStart/ToolEnd/Telemetry: 翻译并 emit（经 sess.emit(frame)：若 emitPaused 进 pendingUpdates/背压，否则写连接）
        Done: 补齐卡片 -> 发最终 update（经 sess.emit）-> promptMu 下记录事实到 waiter（doneErr/hadTurnEnd/lastStop/lastErrMsg/saveWarning，doneRecorded=true）-> 若 waiter.cancelPending 则只保留事实不结算（owner 落地屏障后结算），否则 finalizeWaiterLocked(waiter) 并唤醒 -> 等待下一步
        Notice: clientCaps.session.notices 时发 ACP notice（§3.6），否则 diag
        ReloadNotice/...: diag/忽略
        ViewChanged/QueueUpdate/SubAgent*/Compaction*: 忽略（基线）
  case <-pumpStop: finalizeOpenCards(failed); close(pumpDone); return
  }
}
```

- **终态规则（Kimi F-02 / MiniMax F2）**：`host.Close` 启动的 finalizer 会安装 drainer 与设置 `closed=true`（`emit` 变为 no-op），因此 `Done` 可能永远不到达泵。泵必须把 **`Events()` 通道关闭** 与 **`pumpStop`** 视为终态：失败所有等待中的 prompt waiter（`{"stopReason":"cancelled"}` 若 close/cancel，或连接关闭错误）、释放队列、将未完成工具卡片发 `tool_call_update` failed。不能假设 `Done` 必达。
- 泵只读 host 事件并写连接；不调用会阻塞的 host 方法（`Snapshot` 为原子读，可在派发器/UI 用）。
- `session/cancel`/`$/cancel_request` 不等待泵：在 `promptMu` 下设置目标 waiter 的 `cancelRequested`；若 waiter 正在运行（有 `runID`）则通过 `beginCancelLocked` 成为取消 owner（已有 owner 时只置标记并返回），锁外调用 `host.CancelDetailed()`，重新取锁写入 `cancelConfirmed`（仅 `Stopped==true` 且 `Operation==CancelOpRun && RunID==waiter.runID`）并清 `cancelPending`、广播 `cancelSettled`，若 `doneRecorded` 则调用 `finalizeWaiterLocked`（否则泵在收到 `Done` 时结算）。若 waiter 仍处于 `submitting`（尚无 `runID`），取消方只置标记、不建屏障也不调 `CancelDetailed`，由派发器在 `Submit` 返回后作为 owner 取消（§3.5）。泵在 `Done` 时若 `cancelPending` 为真只记录事实、不结算，从而消除“取消已确认但先返回 `end_turn`”的窗口。`Done` 已自然结束（`Stopped == false`）→ 保留真实结果（§3.5 第 6 步）。取消 run 时只对该 run 仍 pending 的交互出站调用发 best-effort `$/cancel_request` 并取消其 `Call` ctx（§3.1）。`session/cancel` 取消会话内全部排队 waiter + 当前 run；`$/cancel_request` 只取消目标 waiter（见 §3.5）。
- **prompt 派发器**（每会话一个 goroutine 或由 waiter 抢锁派发）：
  1. 取 `promptMu`，若 `promptActive == nil && len(promptQueue) > 0` 取队首 waiter（读循环 ticketed 有序入队，保证到达顺序），标 `submitting`，释放锁。
  2. 若 waiter 已取消 → 置结果 `cancelled`，唤醒。
  3. 等 host 空闲：`!Busy && !Running && !ShellBusy && !Gate.Active && !Reload.InProgress`（派生状态；`fin` 在 `Done` 后发布空闲，需等待下一拍；取消则退出 `cancelled`；有界超时 `-32900`）。
  4. 调 `host.Submit(context.Background(), SubmitRequest{Content, Display, NoQueue:true})`（`ctx` 不用于 run ctx；见 §4.1）。
  5. 取 `promptMu` 重新检查取消标记：若在提交前/提交中被取消且已得到 `RunID`（且未被泵的自然结束结算），若 `!cancelPending` 则置 `cancelPending=true`（成为 owner；已有 owner 则只等 `cancelSettled`/结算），锁外 `host.CancelDetailed()`，校验 `Operation==CancelOpRun && RunID==waiter.runID` 后写 `cancelConfirmed`、清 `cancelPending` 并广播 `cancelSettled`，若 `doneRecorded` 则 `finalizeWaiterLocked`；若 `Submit` 失败映射错误并唤醒 waiter；若 `SubmitStarted` 标 `running`/`runID`；若 `SubmitQueued` **立即** `WithdrawQueued` 并以 `-32900`/`cancelled` 失败（不等待、不关联）；若 `SubmitAwaitingReload` 视为契约违背：`diag` + `-32603`（§3.5 第 4 步，不尝试撤回）；若 `SubmitRefused+ErrBusy` 可短暂重试一次或 `-32900`。
  6. `Done` 到达：泵记录事实（`doneRecorded=true`）；取消决策未落地（`cancelPending`）则只保留事实等待 owner 收尾；决策落地后 `finalizeWaiterLocked` 一次性算出 `promptResult` 并唤醒 waiter。泵/派发器等待 host 快照空闲（或下次提交时等待）再派发下一个。
  - 等待/取消都使用 per-waiter `done` channel；队列唤醒与结果投递在 `promptMu` 下完成，不持有锁做 host 调用或连接写。
- **不存在 `queued` waiter 状态**（`NoQueue` 下 host 队列不参与 ACP）：收到 `SubmitQueued` 是 host 契约违背/竞态，按 §3.5 第 4 步立即撤回并失败，绝不遗留或按 `Content` 匹配；`SubmitAwaitingReload` 同属契约违背（`diag` + `-32603`）。
- 泵退出后（`Events()` 关闭或 `pumpStop`），server 关闭时等待 `pumpDone`（有界 grace，避免挂死）。

**错误与响应顺序**：

- prompt 的 `session/update` 全部由泵（或权限/elicitation 的 emit）写入连接；泵在 `Done` 时先完成最终 update，再关闭 waiter；prompt handler 收到 waiter 后返回响应。`Done` 前最终 update 在 waiter 通知前入队（`emitMu` 保证同会话 update 顺序）。
- 取消/关闭时，`finalizeWaiterLocked` 按 §3.5 第 6 步一次性判定（`cancelConfirmed` 优先于多轮 `tool_use`；`Done.Err != nil` 时 `cancelConfirmed` → `cancelled`，否则 `-32603`）；若 `Done` 已自然结束（`CancelDetailed.Stopped == false`）则保留真实结果；若连接已关闭，响应无法送达，忽略写错误并清理。
- `flushTitle` 不再需要（D19 立即持久化）。

### 4.3 权限/问题适配器与交互闸门

- `interactionGate`（每会话）：`chan struct{}` 容量 1 + `waiters int` 计数（由 `mu` 保护）；`Acquire(ctx) (release func(), bool)` 使用 `select` 在发送到槽、`ctx.Done()`、或等待者上限（例如 8）之间选择：
  - 已取消/ctx 结束 → 立即返回 false（fail-closed），不排队；
  - 等待者上限达到 → 返回错误/拒绝（避免无限排队；记录 `diag`）。
  - 这替代普通 `sync.Mutex`，确保 `session/cancel` / close 取消 run ctx 后，正在等槽的第二个工具权限请求能被唤醒并拒绝（Kimi F3）。工具调用并行（同一 assistant 消息多个 side-effect 工具）会并发进入门，因此该路径是真实且必须覆盖的。
- `acpApprover{sess}` 实现 `agenthost.Approver`：
  - 检查会话状态与连接；发 pending 卡片（`tool_call` 状态 pending，`rawInput` 为 `{"preview": InputPreview}`）；调用 `sess.interaction.Acquire(ctx)`；成功后 `conn.Call(ctx, "session/request_permission", params, &resp)`；解析嵌套 `outcome`；释放槽（defer）。
  - `ctx` 取消/连接关闭时返回错误（fail-closed）；并发请求按到达顺序取得槽。
- `acpPrompter{sess}` 实现 `agenthost.Prompter`：无 form elicitation 能力 → 直接错误（不取槽）；否则 `interaction.Acquire(ctx)` + `conn.Call(ctx, "elicitation/create", ...)`；解析 `action`/`content`；释放槽。
- 权限/问题在 host 的 goroutine 中同步调用；若会话关闭，`ctx` 由 run cancel/Close 取消；`Close` 会取消运行并解除排队/等待（`conn.Call` ctx 取消 + 交互槽 ctx 感知）。权限/elicitation 产生的 `tool_call`/`tool_call_update` 等 update 一律经 `sess.emit(frame)` 写出，因而在活跃 load 的 emit gate 暂停期间同样进入 `pendingUpdates` 缓冲而非绕过 gate（与泵帧保持顺序、不丢帧）。
- `AllowAlways`：`PermissionDecision{Allow:true, Always:true}`，host 记会话级 `alwaysApproved`（所有 side-effect 工具）；ACP 不调用 `ClearSessionGrants`；不写 `trust.json`。`--approve`/持久 trust 使 `Approver` 不被调用（§3.9）。
- `PermissionTimeout`/`AskTimeout` 在 ACP 会话中为负值（无超时）；若未来需要上限，用 `Options` 显式配置并测试 deny 的 fail-closed 路径。

### 4.4 MCP 合并与规范化快照

`internal/mcp.ServerConfig` 映射：

| ACP `McpServer` | `mcp.ServerConfig` |
|---|---|
| `{name, command, args?, env?: [{name,value}]}` 或 `{..., type:"stdio"}`（stdio；pinned `deserialize_stdio_server` 接受无 tag 与 `"stdio"`） | `Name`, `Command`, `Args`, `Env` map, `Transport: "stdio"`（或 `""` 让 mcp 自动选 stdio；规范化快照统一写 `"stdio"`） |
| `{name, url, headers?: [{name,value}], type: "http"\|"sse"}`（`type` 必须为 `http`/`sse`） | `Name`, `URL`, `Headers` map, `Transport`（`http`→`""`，`sse`→`"sse"`） |

- 校验（`-32602`）：`name` 非空且唯一；stdio 必须 `command` 非空且无 `url`（`type` 为省略、null 或 `"stdio"`；其他 tag → `-32602`，重复字段等 malformed 按 JSON 解码失败）；远程必须 `url` 非空且无 `command`，`type` 必须为 `"http"` 或 `"sse"`；`args`/`env`/`headers` 省略或 null 视为空（pinned schema 的 required 字段带宽松默认，pigo 作为有意的宽松超集接受省略，契约测试冻结）；`env`/`headers` 项 `name` 非空（value 允许空串）；schema 文档称 command 为绝对路径但基线不强制（与 mcp 现有校验一致）；非法 → `-32602`。
- 客户端 server 名与 `config.CurrentMCP()` 同名：客户端配置覆盖同名全局项（`run.WithMCPServers` 实现按 Name 覆盖/追加），并 `diag.Diagf` 记录覆盖；不把客户端配置写回配置存储。
- `--no-tools` 时 `SetupEnvInContext` 不连接 MCP（与现有语义一致）；client `mcpServers` 被忽略并记 `diag`，保持 `--no-tools` 的硬边界。
- 连接失败：沿现有 MCP 模式，单个 server 失败不使整会话失败；状态在 host Snapshot.MCP 中可见；`diag.Diagf` 记录；不把客户端 MCP 的 headers/env 值写入日志。若所有客户端 server 都因无效参数失败，只有参数校验失败才 `-32602`；连接失败是运行时状态。
- MCP 工具受 `--allowed-tools`/`--disallowed-tools` 约束（`SetupEnvInContext` 的 `SetToolFilter` 现有逻辑）。
- **规范化快照**（用于 `session/resume` 一致性校验，Kimi F-11）：
  - 每个活跃会话保存 `[]mcp.ServerConfig` 规范化副本：按 `Name` 排序；`Transport` 归一化为 `"stdio"`（command 型）或 `"sse"`/`"http"`（url 型：空→`"http"`）——**不把 stdio 归一化为 http**；`Env`/`Headers` 转成排序后的 `(name,value)` 列表；`Args` 保序；忽略 `TimeoutSeconds`/`OAuth`/`Disabled` 等非 ACP 字段（零值）。
  - `session/load|resume` 活跃路径：`mcpServers` 省略/空 → 保持原快照、接受；非空 → 规范化比较，相等接受，不等 `-32602`（错误信息说明不能静默更换活跃会话 MCP）。
  - 非活跃 resume：快照来自请求（空则无客户端 server）；客户端 MCP 不持久化在 JSONL，因此之后 resume 不再恢复旧客户端 server（文档说明）。
- headers/env 值不作为日志/错误消息内容。

### 4.5 标题与 store 交互（`internal/session` 硬化）

- `SessionHeader` 增加 `Title string \`json:"title,omitempty"\``（header 行；schema 版本仍为 3；旧读者忽略）。
- **ID 安全**：新增 `session.ValidateID(id string) error`：
  - 非空；长度 ≤ 128；只允许 `[A-Za-z0-9._-]`；拒绝 `.`、`..` 以及任何含 `..` 子串的 ID；拒绝 `/`、`\` 与路径分隔符/控制字符；`NewID` 生成值均满足。
  - 在 **所有** 取 sessionId 的入口校验：`session/new`（预分配值合理）、`prompt`、`load`、`resume`、`close`、`delete`、`set_title`、`set_mode`、`set_config_option`（非法 → `-32602`）；以及 `Store` 的所有路径方法（`path`/`Exists`/`Save`/`SaveEntries`/`Load`/`LoadEntries`/`LoadHeader`/`LoadPath`/`Append`/`AppendBranch`/`Fork`/`SetTitle`/`SetTitleSeed`/`Delete`/`Preview`/`loadHeader`）防御性校验（非法返回 error；读取跳过/报错）。`FileName` 保持 `id+".jsonl"` 但在 `DefaultDir` 外不再接受任意 id。`allHeaders`/`Summaries` 跳过文件名非法的 `.jsonl`。
  - 校验 `header.ID` 与文件名 stem 一致；不一致拒绝读取/写入（返回 error），避免伪造 header 写入任意路径。
- **写锁、锁组合与原子写（N-04）**：
  - `Store` 增加一个**全局**非重入写锁 `mu sync.Mutex`（不是 per-ID：同时简化 `Fork` 跨源/目标两 ID 的锁序问题）。约定：**公开方法只做参数校验 → 取锁 → 调内部 `...Locked`/unlocked helper**；所有 helper 假定锁已持有且**不**再取锁。现有组合调用改为直接调 helper，避免自死锁：`Append → appendLocked`（内部调 `loadLocked`/`saveLocked`）、`AppendBranch → appendBranchLocked`（内部调 `loadEntriesLocked`/`saveEntriesLocked`）、`Fork → forkLocked`（内部调 `loadEntriesLocked`/`saveEntriesLocked`）、`AppendCompactedContext → appendCompactedLocked`（内部调 `loadEntriesLocked`/`appendBranchLocked`）、`SetTitle → setTitleLocked`、`SetTitleSeed → setTitleSeedLocked`、`Save → saveLocked`、`SaveEntries → saveEntriesLocked`、`Delete → deleteLocked`。`AppendCompactedContext` 的公开入口仍取一次锁。纯 `Load*`/`Preview`/`Exists`/`Summaries` 在锁外读文件（原子 rename 保证读不到半文件；`Summaries` 逐文件读 header 不要求一致快照）。
  - `atomicWrite` 使用 `os.CreateTemp(s.dir, id+".*.tmp")` 生成唯一临时文件（不再用固定 `<id>.jsonl.tmp`），成功后 `os.Rename` 覆盖，失败清理；`os.CreateTemp` 的唯一名 + rename 保证并发写者不互相覆盖半成品。
  - **Title 与 Cwd 所有权**：`SessionHeader.Title` 只能由 `SetTitle`/`SetTitleSeed` 修改。`Save`/`SaveEntries` 对**已存在文件**（无论入参 `header.Title` 是否为空）一律保留文件中当前的 `Title`（入参 Title 被忽略）；新文件（`os.ErrNotExist`）才可采用入参 Title（通常为空）。`Cwd` 采用**持久非空胜出**（R3-06）：若已存在文件的 `header.Cwd` 非空，则无论入参 `header.Cwd` 是否为空都保留持久值（入参永不覆盖）；仅当持久 `Cwd` 为空时才采纳入参中的非空 `Cwd`（两者都空则保持空）。因此 host 持有的旧 `header` 副本（`session.go:647-677` 在写盘前拷贝 `b.header`）或早期请求草稿都不能把更晚/更权威的持久 `Cwd` 改回去；首次 `SetTitleSeed` 或旧空 `Cwd` 会话采纳请求 cwd（§4.1 `buildBinding`）属于“持久为空时采纳非空入参”，符合该规则。`Title` 同理：持久 `Title` 由 `SetTitle`/`SetTitleSeed` 独占，`AppendBranch`/压缩 `Save` 不会用陈旧标题覆盖新标题（N-03）。
- **Store API**：

```go
func (s *Store) SetTitle(id, title string) error
// 校验 ID（与 header.ID 一致性）；公开入口取 s.mu；调 setTitleLocked(id, title)：
//   loadEntriesLocked 读取现有 header + entries；文件不存在返回 os.ErrNotExist；
//   header.Title = title（title 非空；规范化由调用方完成）；UpdatedAt 不变；
//   原子重写（保留 Version/SchemaVersion、entries 原样、header 其余字段）。
func (s *Store) SetTitleSeed(header SessionHeader, title string) error
// 校验 header.ID 与 title；公开入口取 s.mu；调 setTitleSeedLocked：
//   文件不存在 → 创建 header-only 文件（entries 空），Title=title，Version=SchemaVersion，
//     CreatedAt/UpdatedAt 保留/补当前时间；
//   文件已存在 → 改调 setTitleLocked(id, title)（保留真实 header/树，绝不覆写为 seed header）。
func (s *Store) Delete(id string) error
// 校验 ID；公开入口取 s.mu；deleteLocked 删除 <id>.jsonl；不存在返回 os.ErrNotExist（调用方映射幂等 {}）。
```

- **事务性持久化（N-03 / R3-06）**：标题/条目在锁内不是“先读后写两次”，而是**单次持锁的读-改-写**：`appendBranchLocked`/`saveEntriesLocked`/`saveLocked` 在锁内读取文件当前 header（若存在），按以下合并规则生成待写 header——`Title`：存在文件时始终取持久值（入参忽略）；`Cwd`：持久非空 → 取持久值，持久为空 → 取入参非空值；其余字段以入参为准——然后写入新的 header+entries。因 `SetTitle` 也用同一 `s.mu` 并在锁内改 header，任一交错下最终文件的 `Title` 都是最后一次 `SetTitle` 写入的值，条目不丢，`Cwd` 不会被陈旧副本回退（与执行顺序线性化）。`SetTitle`/`SetTitleSeed` 不改 `Cwd`。
- **标题写入策略（D19）**：ACP `session/set_title` 规范化后立即调用 `SetTitleSeed`（活跃未落盘）或 `SetTitle`（已落盘/非活跃持久）；失败返回错误，不返回成功。没有 `dirtyTitle`/延迟 flush；`session/list` 直接读 `Store.Summaries` + 活跃内存覆盖。
- **与 host 持久化竞争**：
  - host 的 `AppendBranch`/压缩 `Save` 在同一个 `Store` 锁内做合并读-改-写，且 Title 只由 `SetTitle*` 修改，因此运行中 `set_title` 与 `Done` 前持久化（或压缩重写）线性化，不互相覆盖条目或抹掉标题（Kimi F-10 / F-06 / N-03）。
  - `session/close` 顺序：先 `host.Close`（finalizer 完成最终 persist）→ 再等待泵退出；`set_title` 若与 close 并发，由 Store 锁串行；close 完成前不删除文件。
- `Store.LoadHeader` 已存在；`LoadPath` 对 header-only 文件返回 header + 空 entries；`AppendBranch` 空 entries 可继续追加。
- `session/delete` 与 host finalizer：先 `host.Close(ctx)` 成功（finalizer 已 persist 完毕）才 `Store.Delete`；超时不删除（§3.4）。

## 5. `pigo acp` CLI 与配置

- 入口：`cmd/pigo/main.go` 在 host/session/package 子命令旁增加 `acp` 识别（`pigo acp [flags]`，与 `serve`/`attach` 一样先被剥离）；`runACPCommand` 放在 `cmd/pigo/acpcmd.go`，测试单独覆盖参数解析。
- flags：使用独立 `pflag.NewFlagSet("acp", flag.ContinueOnError)` 并复用 `registerFlags(fs, &opts)`（与 `pigo serve` 模式一致）；新增 `--read-only`（仅 ACP；固定 `plan` 模式，拒绝切回 `default`）。
- **配置优先级（Kimi F-12）**：`applyFileConfig(opts, cfg, changed func(string) bool)` 已接受 changed 函数，但 `resolveConfig`（`cmd/pigo/config_layers.go:143`）硬编码了 `flagCommandLineChanged`（读取全局 `flag.CommandLine`）。新增：

```go
func resolveConfigWithChanged(flags cliOptions, cwd string, sess *config.Session, changed func(string) bool) (cliOptions, []string)
```

  `resolveConfig` 保留为 `resolveConfigWithChanged(flags, cwd, sess, flagCommandLineChanged)` 包装；`pigo acp` 只调用一次 `resolveConfigWithChanged(opts, cwd, nil, fs.Changed)`（内部已执行 `loadConfigLayers` 且 `sess == nil` 不安装 live pigorc 监听），**不得**再额外调用 `loadConfigLayers`（重复发布会泄漏 provider/pigorc env/MCP 表）。保证 CLI > config.toml > default 的优先级与 `--model`/`--api-key`/`--allowed-tools` 显式值不被 config.toml 覆盖。`pigo serve` 的同类潜在问题不在本 SPEC 范围（记录在 §12）。
- 拒绝/忽略启动参数：通过 `fs.Changed`/`fs.Visit` + `fs.Args()` 检查：`-p/--print`、位置参数 prompt、`--resume`、`--continue`、`--list-sessions`、`--no-tui`、`--image`、`--output-format`（仅非默认显式时）、`--github-review`/`--github-webhook-*`、`--subagent-rpc`、`--dream`/`--dream-dry-run`、`--cwd`（ACP cwd 由每个 `session/new` 指定）。若显式传入上述不适用参数：写 stderr 用法错误并退出 2（不进入协议）；`--help`/`--version` 允许。
- 配置加载：通过上述一次 `resolveConfigWithChanged(opts, cwd, nil, fs.Changed)` 完成（启动 cwd；不安装 pigorc 监听）；`opts.shell` 不创建/不传入（每会话 `SetupEnvInContext` 创建 shell 并受请求 ctx 控制，取消时回滚）；`opts.reloader` 不安装（`host` 的 `SubmitAwaitingReload` 因此不可达，见 §4.1）。
- 启动错误：`acp.Run` 返回错误时 `cmd/pigo` 写 stderr 并返回非零；协议已启动后所有错误走 JSON-RPC。stdout 永远不接受 `fmt.Printf`/日志；`diag` 默认静默。
- 关闭：stdin EOF 或信号 → `Server.Shutdown(ctx)`：停止接收、取消所有会话运行、关闭所有 host（有界 grace，默认 15s，仿照 TUI `closeGrace` 的预留）、等待泵；单个关停错误 `diag` 记录但不破坏已退出状态；进程返回 0（除非启动错误）。
- README：新增 ACP 小节（命令、示例编辑器配置、权限/mode/config 说明、`--read-only`、限制）；`docs/harness-capability-matrix.md` 增加 ACP 与终端 OSC 两行；`config.toml.example` 无需新增键（除非后续增加 ACP 专属配置）。

## 6. OSC 7501 / OSC 7577 设计

### 6.0 OSC 7511 说明（事实核对）

调研期间未找到可公开访问的 OSC 7511 规范或其与 pigo 的稳定语义对应（检索到的编号多与终端状态协议无关）。本 SPEC 将其视为未公开/可能为笔误的编号，**不实现 7511**；基线仅实现有公开文档与库支持的 OSC 7501（Program Status）与 OSC 7577（Program Resume）。若后续确认 7511 的规范与终端支持情况，再单独立项（见 §12 开放问题）。

### 6.1 依赖升级（已验证）

`go.mod` 调整为：

- `charm.land/bubbletea/v2` `v2.0.8` → `v2.2.0`
- `github.com/charmbracelet/x/ansi` `v0.11.7` → `v0.12.0`
- 间接依赖由 `go mod tidy` 更新：`ultraviolet`、`colorful`、`go-runewidth`、`xo/terminfo`。
- 依赖升级 spike 已在独立副本（`/tmp/pigo-osc`）确认：`go build ./...`、`go test ./internal/cli/tui` 通过，无需改现有 TUI 代码；仓库当前 `go.mod` 仍是旧版本，实施 B0 时升级并跑全量 `go vet ./...`、`go test -race ./...`。

Bubble Tea v2.2 的 `View` 新增：

```go
v.ProgramStatus = m.programStatus() // OSC 7501；类型 tea.ProgramStatus（ansi/uv 别名）
v.ProgramResume = m.programResume() // OSC 7577；类型 *tea.ProgramResume
```

- 终端不支持时忽略；`ProgramStatus` 无需 token；`ProgramResume` 仅在终端设置 `OSC7577_TOKEN` 时由 Bubble Tea 渲染器发出；**pigo 代码不读取、不记录、不转发该 token**（token 只由渲染器从环境读取）。
- 状态在程序退出时不会被 Bubble Tea 自动清除（`ProgramStatus` 文档），因此必须在用户退出前把状态设为 `done`；`ProgramResume` 在崩溃/终端关闭时保留最后一次非 nil 值，在用户正常退出时置 nil 清除（见 §6.4）。`x/ansi` 的 `SetProgramStatus` 对 Title/Message 做 UTF-8 清洗、控制字符替换空格、截断到协议上限（Title 192 / Message 2048）；`ProgramStatus.ID` 要求 `[/A-Za-z0-9_.+-]` 分段且总长 ≤128；`App` 需 `[A-Za-z0-9_.+-]{1,32}`。
- 渲染器选择事实：非 TTY/普通 buffer 输出在未使用 `tea.WithoutRenderer()` 时仍使用 cursed renderer（`nilRenderer` 只在 `WithoutRenderer` 时使用），因此基于 `tea.WithOutput(&buf)` + `tea.WithEnvironment(...)` + `tea.WithInput(nil)` 的渲染器测试可以直接断言 OSC 序列（无需 pty 回退）。

### 6.2 OSC 7501 状态映射

`Model.programStatus() *tea.ProgramStatus` 为纯函数式映射（只读 Model 与 `m.snapshot()`，不修改状态；**不调用 `SubAgentsSnapshot()`**）：

| 优先级 | 条件 | State | Kind | Message（示例） |
|---|---|---|---|---|
| 1 | `m.quitting` | `done` | — | `"Session closed"` |
| 2 | `m.permission != nil` | `blocked` | `permission` | `"Waiting for permission"` |
| 3 | `m.ask != nil` | `blocked` | `question` | `"Waiting for your answer"` |
| 4 | host 压缩门控等待用户（`Snapshot().Operation == OpAttemptsBetween`，或 `m.compactingOwnsKeyboard()` 为真且无进行中 attempt；结合 `Snapshot().CompactOwnsKeyboard`） | `blocked` | 无 | `"Compaction needs attention"` |
| 5 | `m.running` 或 `Snapshot().Busy` 或 `Snapshot().ShellBusy` 或 `Snapshot().Operation` 属于维护/压缩中（`OpPrompt`/`OpAutoCompact`/`OpCompactAttempt`/`OpReload`/`OpAutoReload`/`OpRebuild`/`OpMCP`/`OpFetch`/`OpNewResume`）或后台 sub-agent 活跃（`m.subagents.active() > 0`） | `working` | — | `"Working"` |
| 6 | 其他 | `idle` | — | `"Ready"` |

- 公共字段每次都带上：`App: "pigo"`、`Title: "pigo"`、`ID: ""`（root 记录）；`State` 必填。
- 后台任务判断使用 TUI 事件维护的 `m.subagents.active()`（`subagentPanel.active() = len(p.order)`，非逐帧调用 `SubAgentsSnapshot()`，避免每帧取 `stateMu` + job registry 锁并深拷贝 `Blocks`；Kimi F-16）。`SubAgentsSnapshot()` 仍只在 tick/resync/refresh 时调用。
- `Title`/`Message` 不含用户 prompt、文件内容、命令、路径或凭据；权限/提问的 message 保持通用（可在后续版本加安全摘要）。`ID` 为空，无需路径化。
- `working`/`blocked` 不设置 `HasProgress`（不确定进度）；后续可用具体百分比。
- `error` 状态当前不主动使用：常规 run 失败后 TUI 仍可继续使用，host 回到 idle；TUI 进程级启动失败时还没进入 alt-screen。若未来出现进程内致命状态，应映射 `error` 并在退出前保持可见。
- `quitting` 的现有提前返回必须设置状态/清除恢复记录：
  ```go
  if m.quitting {
      v := tea.View{AltScreen: true}
      v.ProgramStatus = m.programStatus() // done
      v.ProgramResume = nil               // 清除恢复记录
      return v
  }
  ```
- 其他 View 返回路径统一附加：
  ```go
  v := tea.View{Content: content, AltScreen: true, MouseMode: tea.MouseModeCellMotion}
  v.ProgramStatus = m.programStatus()
  v.ProgramResume = m.programResume()
  return v
  ```
- 可选的 `View.ProgressBar`（OSC 9;4）不纳入基线；后续若加入，在 `programStatus` 同一函数中派生，避免重复读 Snapshot。

### 6.3 OSC 7577 恢复命令

`Options` 增加（仅本地 TUI 使用；`attach --tui` 暂不注入）：

```go
type Options struct {
    // ... 现有字段 Version / InitialInput ...
    ResumeExecutable string   // 绝对路径或 bare name；空 = 不报告 OSC 7577（如远程 attach）
    ResumeArgs       []string // 已过滤的安全启动参数（不含 --resume <id>）
}
```

命令构造（`internal/cli/tui/programresume.go`）：

```go
func BuildProgramResume(executable string, dir string, args []string, sessionID string) *tea.ProgramResume
// Args = [executable] + args + ["--resume", sessionID]
// Dir = dir（仅当 filepath.IsAbs(dir) 时设置；否则空，让终端选目录）
```

`Model.programResume()` 条件（全部满足才返回非 nil）：

1. `!m.quitting`（用户正常退出时置 nil → Bubble Tea 发 clear，避免终端以后无端重启已退出的 TUI）；
2. `m.h != nil`；
3. `m.opts.ResumeExecutable != ""`（本地 TUI 在启动时注入；测试显式注入；远程 attach 不注入则只有 OSC 7501）；
4. `m.h.ResumeHint() != ""`（host 已持久化至少一轮，或 ACP `set_title` 已为该会话建立 header-only 文件；`/new` 后未落盘、保存失败、尚未运行且未 seed 时不报告；title-only 会话恢复后为空对话，README 说明）；
5. session id 非空（取 `m.h.Snapshot().Session.ID`；`/new`、`/resume` 切换后随快照变化；与 `ResumeHint` 保持一致）。

恢复命令的 `Dir`：`m.cwd`（`NewModel` 解析的绝对 cwd；`--cwd` 在启动时已 `os.Chdir`，因此目录稳定）。若 `m.cwd` 非绝对则省略（x/ansi 要求 Dir 为空或绝对；非绝对会返回空序列）。

**安全启动参数（`cmd/pigo` 注入）**：在 `dispatch` 启动本地 TUI 前，由 `cmd/pigo` 根据已解析的 `cliOptions` 构造 `ResumeArgs`（**白名单重建**，不做原始 `os.Args` 透传）：

- 保留（仅当有值时）：`--model`、`--provider`、`--base-url`、`--protocol`、`--thinking-level`、`--allowed-tools`（可重复）、`--disallowed-tools`（可重复）、`--system-prompt`、`--append-system-prompt`（可重复）、`--prompt-template`（可重复）；
- 保留布尔：`--no-tools`、`--no-skills`、`--no-prompt-templates`、`--approve`（仅当显式/有效为 true）；
- 明确排除：`--api-key`/`-k`（**绝不进入 OSC 报告**）、`--cwd`/`-C`（用 `Dir` 表达）、`-p/--print`、`--image`、`--output-format`、`--resume`/`--continue`、`--list-sessions`、`--no-tui`、`--github-*`、`--subagent-rpc`、`--dream*`、`--version`；
- **参数卫生（Kimi F-13）**：x/ansi 的 `SetProgramResume` 要求所有 Args 为有效 UTF-8 且不含控制字符（`unicode.IsControl`，包括换行/制表），Args[0] 为绝对路径或不以 `-` 开头的 bare name，Dir 为空或绝对路径；任一非法则返回空序列，渲染器随后发 **clear**（静默禁用恢复）。因此构造器必须逐项校验：包含控制字符/非法 UTF-8 的 flag 对（例如多行 `--append-system-prompt` 值）**整对丢弃**并 `diag` 记录（不传给终端，不截断成错误值）；`ResumeExecutable` 非法（非绝对且非 bare name/含控制字符）时禁用报告（`ResumeExecutable = ""`）；执行路径优先 `os.Executable()` 的绝对路径，失败回退 bare `pigo`。
- 不传环境变量（终端恢复时环境可能不同）；若用户只通过 `--api-key` 提供凭据，恢复进程需依赖环境变量/config/pigorc，README 说明。
- 大小边界事实（x/ansi v0.12）：当参数 > 64 个或报告序列 > 2048 字节时，`SetProgramResume` 先输出 **clear 序列 + 超限报告**（不是“clear 后无法报告”）；终端不支持/拒绝超限报告时不会恢复旧命令。pigo 不做静默截断，保持行为透明。

**Token 安全**：`OSC7577_TOKEN` 只由终端设置、由 Bubble Tea 渲染器读取并用于签名；pigo 不读取它，不把它写入日志、会话、恢复参数或错误信息。测试使用假 token 验证输出（通过 `tea.WithEnvironment` 注入），不读取真实环境变量。

**正常退出 vs 信号/崩溃/终端关闭（MiniMax F-17，精确化）**：

- **用户主动退出**（TUI 内 Ctrl+C 原始序列/Ctrl+D/`/quit` 等把 `m.quitting=true` 的路径）：最后 View 的 `ProgramStatus=done`、`ProgramResume=nil` → Bubble Tea 发 `state=done` 与 OSC 7577 clear；alt-screen 退出后 `printResumeHint` 仍在滚动区打印 `pigo --resume <id>`，用户可手动恢复。
- **SIGTERM**：Bubble Tea 将 SIGTERM 转为 `QuitMsg` 在事件循环中先于 `Update` 处理（模型未见 `m.quitting=true`）→ 走 graceful final render/flush：最后 View 的 `ProgramResume` 仍为 **非 nil（保留记录）**，`ProgramStatus` 为最后非 done 值（idle/working/blocked）。这符合 x/ansi “终端关闭/终止时保留恢复命令”的指引，但与“正常退出清除”不同。
- **SIGINT 且 stdin 非 TTY / panic / `Program.Kill()` / 外部 ctx 取消**：Bubble Tea 返回 `ErrInterrupted` 或直接 kill，不渲染 final View、不 flush renderer → 无 `done` 状态与 clear，终端可能保留过期记录（终端行为决定）；pigo 不额外写控制序列。
- **SIGHUP / 终端窗口关闭 / 进程崩溃**：没有机会渲染 final View；最后一次 View 中的 `ProgramStatus` 与 `ProgramResume` 记录保留；终端重启后可按记录执行恢复命令，恢复上次已持久化的会话（当前未完成 turn 的已流式内容可能丢失，因为持久化只在 turn 结束时提交；README 说明）。
- 若终端实现不自动重启，`OSC 7577` 仍为终端后续的恢复 UI 提供命令；pigo 不依赖终端行为。

### 6.4 生命周期与跨功能交互

- **会话切换**（`/new`、`/resume`、`/fork` 等）：`m.h` 或其快照 session ID 改变；`h.ResumeHint()` 在新会话首次持久化前为空 → `programResume` 变为 nil（Bubble Tea 清除旧记录），持久化后更新为新 ID。`printResumeHint` 仍保持现有逻辑。
- **ACP 与 OSC 互不影响**：ACP 是独立 `pigo acp` 进程，无 Bubble Tea 渲染器，不报告 OSC；TUI 不启动 ACP server。
- **REPL/headless**：不是 alt-screen TUI，不改变输出；机器模式 stdout/stderr 干净性不受 OSC 影响。
- **诊断**：OSC 实现不写 `os.Stderr`；状态/恢复构建失败（例如无 cwd、非法参数）静默省略字段（参数卫生丢弃可记 `diag`，但仅在 PIGO_DEBUG）；View 每帧不调用 `diag`。
- **性能**：`View` 每帧调用 `programStatus`/`programResume`；只读 Snapshot 字段与 Model 字段（`m.subagents.active()` 是 O(1) 内存读），避免 O(history) 工作与 `SubAgentsSnapshot()` 深拷贝；Bubble Tea 对相同状态/恢复命令做相等比较，不重复发送序列。

## 7. 实施阶段

两个工作流可并行；每阶段结束跑 `go build ./... && go vet ./... && go test -race ./...`（至少目标包 + 全量）。

### 工作流 A：ACP Server

**A0 — 基础设施与契约**

1. 依赖：`internal/jsonrpc/conn.go` 双向连接（复用现有 ID/Error/Request/Response；原始 envelope 解析 `id:null`；补 `Serve`/`Call`/`Notify`、并发 handler、单行写锁、64 MiB 行上限、超限致命关闭、关闭清理）；扩展/更新包注释；测试并发请求/出站请求不阻塞读循环/关闭清理/非法 JSON/超限/id null。
2. `internal/session`：`SessionHeader.Title`、`ValidateID`、Store 单写锁/unlocked helper/唯一临时文件、`SetTitle`/`SetTitleSeed`/`Delete`、`Save`/`SaveEntries` 的 `Title` 持久值胜出与 `Cwd` 持久非空胜出、`allHeaders` 跳过非法文件名；测试标题持久化/删除/旧版本读写兼容/并发写/路径穿越/陈旧 header 不能回退 Title 与 Cwd。
3. `internal/agenthost`：`SubmitRequest.NoQueue`（含 `ensureQueueIDLocked` 惰性分配：真实入队/首次 reload parking/merge/失败回队）；`*agentHost` 可选方法 `WithdrawQueued`（不改 `Host` 方法集）；`NewContext(ctx, spec, p)`（`New` 包装，`assemble`/`wireHooks`/`DispatchSessionStart` 传 ctx）；`SetModel` 解析失败返回 `ErrModelUnresolvable`；`SetThinking` 枚举校验；resume 空 `Cwd` 采用；持久化保留持久 Title/Cwd；测试 queue 拒绝/ID 不推进与 reload parking `pendingReloadID() != 0`、SetModel/SetThinking 错误、SetTitle/Cwd 与 persist 竞争（Save/SaveEntries 不回写陈旧值）、NewContext ctx 取消。
4. `internal/cli/run` + `internal/plugin` + `internal/mcp` + `internal/cli/config`：`SetupEnvInContext(ctx, …)`/`run.CloseEnv(env)`/`WithMCPServers` 合并与规范化；`setupEnv` 每一条错误路径按逆序回滚本次创建的资源；`plugin.DiscoverContext`/`LoadContext`、`config.NewSessionContext` prelude ctx、`mcp` transportFactory/`Connect`/`connectServer`/`buildTools`/`defaultTransport` SSE ctx；测试 ctx 取消不泄漏（shell/plugin/MCP/memory）、同名覆盖、空列表、`--no-tools` 不连接、tool policy 过滤。
5. `internal/acp/protocol.go` + 协议契约测试：冻结 initialize/session/content/update/permission/elicitation/configOptions 的 JSON 形状与能力结构（含 `title` 能力、无 `options`、嵌套 outcome、扁平 set_config_option value）。

**A1 — 核心 ACP 可用（可以接编辑器跑通）**

6. `internal/acp`: `Server` 握手与分发（错误码表、初始化规则、子会话规则、入站 `$/cancel_request` 与出站交互取消）、`session/new`、`session/prompt`（文本 + 图片、FIFO 队列、取消所有者与决策屏障、stopReason 映射）、事件泵文本/思考/工具映射、`session/cancel`、`session/close`（终态/超时/finalizer 等待/loading 构建取消）、`session/set_mode`、`session/set_config_option`（mode/model/thinking）、权限 `request_permission`（ctx 感知交互槽）、`StopReason`。
7. `cmd/pigo/acpcmd.go`：pflag FlagSet、`resolveConfigWithChanged`、拒绝不适用参数、真实 `HostFactory`（ctx 贯穿装配、共享 Store、WithMCPServers、失败 `CloseEnv` 回滚）、`pigo acp` 分发、信号/EOF 关闭、README ACP 初版。
8. 测试：fake host 协议测试（严格线格式、不泄漏内部类型）；真实 `agenthost.New` + 假 provider 的端到端会话（new → prompt → 文本/工具/权限 → Done → cancel）；并发 prompt 排队与取消（含取消发生在 Submit 竞争窗口）；`go build ./cmd/pigo` 手工用真实编辑器（Zed）验证。

**A2 — 会话生命周期与标题/列表/MCP/elicitation**

9. `session/load` 历史回放（含工具卡、思考、用户/assistant 消息、合成 Origin 消息按完整会话回放、仅 Compaction 消息跳过并注明偏差、未闭合卡片 finalize、活跃 load 的 emit gate 缓冲/flush 且检测到新帧返回 `-32900`）、`session/resume`（无回放，MCP 快照一致性，忙规则）、`session/list`（过滤/排序/游标/合并活会话/非法游标）、`session/set_title`（规范化/立即持久化/seed/非活跃重命名/忙准入）、`session/delete`（幂等/活跃先 close）。
10. MCP client servers 注入与校验、规范化快照；elicitation form（question 工具、单选/多选/自由文本）；`--read-only`；错误码与边界（连接关闭、存储失败、标题与 append 竞争、Events 关闭终态）。

**A3 — 可选后续（不在本次验收）**

- 客户端 `fs/read_text_file|write_text_file` / `terminal/*` 桥接（需新工具权限语义与快照/撤销设计；对不支持的客户端必须回退本地工具）。
- ACP subagents（`SubAgentProgress`/`SubAgentEnd` → 独立会话或工具卡片更新）。
- `compaction_update`、`notice`、`session/fork`、`session/set_model`、`session/options`、`additionalDirectories`、`systemPrompt`、`configOptions` 初始值、boolean config options、`pigo acp` HTTP/WebSocket 传输、热重载。
- 独立 ACP 客户端 e2e（外部二进制/编辑器，按 `host_e2e_test.go` 的 skip 模式）。

### 工作流 B：TUI OSC 状态/恢复

**B0 — 依赖升级**

1. `go.mod` 升级 Bubble Tea v2.2.0 / `x/ansi` v0.12.0 并 tidy；跑全量 test/vet/race；确认无现有 TUI 行为回归。

**B1 — OSC 7501 状态**

2. `internal/cli/tui/programstatus.go`：`Model.programStatus()` + 状态优先级（含 `m.subagents.active()`、`m.compactingOwnsKeyboard()`、quitting）；接入 `View()` 的所有返回路径（含 quitting 提前返回设为 done + resume nil）。
3. 测试：状态映射矩阵（无 host、idle、running、permission、ask、压缩门控（OpAttemptsBetween/compactingOwnsKeyboard）、维护/compact、shell busy、后台 subagent、quitting）；`View().ProgramStatus` 字段；`ProgramResume` 的 nil/非 nil 切换；Bubble Tea 渲染器级测试（`tea.WithEnvironment` 注入假 `OSC7577_TOKEN`、`tea.WithInput(nil)`、`tea.WithOutput(&buf)`，断言 OSC 7501 状态序列与 `state=done` 在退出前发出、OSC 7577 报告/清除序列出现；非 TTY 下 cursed renderer 仍工作）。

**B2 — OSC 7577 恢复**

4. `cmd/pigo` 增加安全 `ResumeArgs` 构造器（白名单，排除 `--api-key`/`--cwd`/`-p`/`--image`/内部 flags；丢弃含控制字符/非法 UTF-8 的 flag 对；绝对 `os.Executable()`，失败回退 `pigo`）；在 `dispatch` 启动本地 TUI 时注入 `tui.Options.ResumeExecutable`/`ResumeArgs`；`attach --tui` 暂不注入（文档说明）。
5. `internal/cli/tui/programresume.go`：`BuildProgramResume` + `Model.programResume()`；测试：
   - 无持久化 hint / 保存失败 / 未运行 → nil；
   - 持久化后 → Args 以绝对可执行路径开头、包含 `--resume <id>`、`Dir` 为绝对 cwd、不含 `--api-key`/`--cwd`/`-p`/`--image`；
   - 含换行/控制字符的 `--append-system-prompt` 参数对被丢弃且不导致整条报告变为 clear；
   - 会话切换后 ID 更新；quitting 时返回 nil（清除）；
   - 参数/报告长度边界：用 65 参数与超长值验证 x/ansi 的 clear+report 行为、不 panic。
6. README 增加终端集成说明（OSC 7501 状态含义、OSC 7577 恢复条件/退出与信号生命周期/安全参数/`--api-key` 不恢复）。

## 8. 测试计划

所有测试 hermetic：设置 `t.Setenv("PIGO_HOME", t.TempDir())`，不读真实配置/凭据/trust；不联网（用 fake provider / 本地 loopback MCP mirror 现有测试模式）；不依赖真实终端（渲染器测试用 buffer + 假 env）。

### 8.1 ACP

- **协议/传输**：
  - ndjson 解析/序列化、id 类型（数字/字符串）、`id:null` 视为无 id、通知无响应、未知方法 `-32601`、非法 JSON `-32700`、未初始化调用 `-32600`、重复 initialize、batch；
  - 入站请求并发处理不阻塞读循环；handler 内的出站 `Call` 能与入站响应/通知正常交错（权限/问题路径的关键回归）；
  - 超限行返回 `-32700` 后关闭且不静默截断；
  - 关闭时 pending 出站调用全部返回 `ErrClosed`；慢 handler 不泄漏（WaitGroup/关闭 grace）。
- **错误码**：`-32002`（带 `data.sessionId`）未知/不活跃会话；`-32900` 忙（含 `loading`/`replaying`/`closing` 下所有会话请求）；`-32602` 非法参数/ID/游标/配置/标题/cwd/MCP；`close`/`delete` 幂等；子会话 `-32602`；`session/options` `-32601`；`$/cancel_request` 入站取消 prompt 返回 `cancelled`、取消 load/resume 返回 `-32800`、未知 requestId 忽略且不产生响应；取消运行/关闭时对 pending 交互出站调用发出 `$/cancel_request`。
- **翻译**：
  - prompt content blocks（text/image/resource/resource_link/audio/错误 MIME）；
  - thinking 累计差分（追加、重置、空、重复）；
  - TurnEnd 补齐文本/思考（delta 漏发、完整、异常不一致）；
  - 工具卡状态机（ToolStart/ToolEnd、权限先发卡片、TurnEnd blocked 结果、Done 清理、重复事件不重发 tool_call、无 ToolStart 的被拒调用）；
  - 停止原因（`TurnEnd.StopReason` 的 end_turn/length/error/aborted + `Done.Err` 的 host 合成错误与 `ErrStreamIncomplete` + `SaveWarning` + 无 `TurnEnd` 且 `Done.Err == nil` → cancelled + `CancelDetailed.Stopped == false` 保留真实结果 + 取消决策屏障：fake host 在 `CancelDetailed` 返回 `Stopped==true` 前同步/并发投递 `Done(end_turn)`，最终仍为 `cancelled`；owner 为 `submitting` waiter 时由派发器取消且不早退 `end_turn`）；
  - 历史回放（用户/assistant 文本思考工具/合成消息/结果配对/未知消息/未闭合卡片/messageId 稳定）。
- **会话**：
  - `session/new` cwd 校验、mcp 校验、额外目录/系统提示/初始配置拒绝、能力协商（含 title、不含 options；elicitation form 判定矩阵：`{"form":{}}`/`{"form":{},"url":null}` 支持，`{}`/null/`form:null`/仅 `url` 不支持；`session.notices` 声明时才发 notice）；
  - FIFO 串行（显式队列顺序可测）与取消：排队 B 在 cancel 后不提交宿主；排队中 prompt 立即返回 cancelled；取消发生在 Submit 竞争窗口时刚启动的 run 被立即取消且不被误判 `end_turn`；`session/cancel` 与 `$/cancel_request` 的取消所有者互不重复调用 `CancelDetailed`；取消后新 prompt 正常；
  - `session/load` 忙拒绝、回放先于响应（记录型连接断言写入顺序）、`resume` 不回放、replay 不启动泵/loading 占位拒绝并发请求、活跃 load emit gate 暂停写但不丢帧（注入新帧：历史+缓冲帧全部写出、有序无重复、返回 `-32900`；溢出 >1024 帧时 emit 背压不丢帧不 panic）；
  - `session/list` 过滤 sub-agent、空 cwd 旧会话、cwd 过滤、分页/游标/排序（同时间戳 tie-break、非法游标）、活会话覆盖/未落盘；resume 空 `Cwd` 旧会话采纳请求 cwd 并在持久化后可列出；`Store` 对已存在文件在入参 `Cwd` 为空或非空时均保留持久非空 `Cwd`（陈旧 header 不回退）（`session` store 层单测 + `agenthost` 单测）；
  - `set_title` 规范化/空标题 `-32602`/立即落盘/活跃未落盘 seed/非活跃重命名/未知 `-32002`；`delete`（活跃先 close/仅落盘/不存在幂等/close 超时不删）；`close`（幂等/超时不移除/events 关闭终态）；
  - 标题与 host 持久化竞争：运行中 set_title 后 TurnEnd/压缩 Save 不抹标题（Save/SaveEntries 忽略入参 Title）；SetTitleSeed 在文件已存在时退化为 SetTitle（不覆写树）；Store 单锁 read-modify-write 线性化（`-race`）；SetTitle 不改 UpdatedAt；未落盘活跃会话的 `updatedAt` 跨 `list` 分页稳定；`set_title` 在 `loading`/`replaying`/`closing` 返回 `-32900`；
  - 提交 `SubmitQueued` 兜底：fake host 强制返回 `SubmitQueued` 时立即 `WithdrawQueued` 且 prompt 返回 `-32900`（不挂死、不按 Content 匹配）；`SubmitAwaitingReload` 兜底返回 `-32603` + `diag`；`NoQueue` 拒绝不推进 `nextQueueID`、reload parking/merge/失败回队 ID 稳定（`agenthost` 单测断言）；fake host 未实现可选 `queueWithdrawer` 时失败 `-32603`；
  - `$/cancel_request`：入站取消进行中的 prompt → `{"stopReason":"cancelled"}`；取消 load/resume/new → `-32800`；未知/已结束 requestId 忽略；取消 run 时 pending 的 elicitation/permission 出站调用收到 `$/cancel_request` 且迟到响应丢弃；
  - Notice 映射：客户端声明 `clientCapabilities.session.notices` 时 host `Notice` → ACP `notice`（severity=warning、title 非空截断）；未声明时 `diag` 丢弃；
  - 合成 Origin 的消息（`subagent_report`/`hook_guidance`/`goal_continuation`）在 `session/load` 回放中作为 `user_message_chunk` 出现，CompactionMessage 跳过；
  - `session/load` 活跃拒绝保持 `idle`；忙统一 `busyLifecycle`；`replaying` 时 prompt/set_mode/set_config_option 均 `-32900`。
- **Host 与配置**：
  - `SetModel`：空 id/provider 不可解析返回 `ErrModelUnresolvable`；`/model` 斜杠命令文本路径保持原文案；TUI picker 展示错误行；`hostmanager/ops.go` 的 `session.set_model` 把 `ErrModelUnresolvable` 映射为 `CodeInvalidParams`（wire 回归）；`SetThinking` 拒绝空与非法枚举；
  - `resolveConfigWithChanged`：pigo acp 路径对 `[providers]`/pigorc/MCP 只发布一次（无重复副作用）；CLI 显式 flag 不被 config.toml 覆盖；
  - 可取消装配与资源回滚：`SetupEnvInContext` 在 provider 解析失败/append 指令失败/tool-policy 失败/ctx 取消时关闭本次创建的 shell/plugin/MCP/memory（无泄漏）；plugin 管理取消视为中止；MCP `Connect`/`defaultTransport`/`connectServer`/`buildTools` 使用调用方 ctx（取消立即停止后续 server 并关闭 transport）；`agenthost.NewContext` 把 ctx 传到 `DispatchSessionStart` 并在取消时中止；`HostFactory` 在 `NewContext` 失败时 `CloseEnv` 一次、成功时不关闭；
  - `session/new`/`load`/`resume` 的 `$/cancel_request` 在构建/回放阶段返回 `-32800` 且无泄漏（fake factory 阻塞直到 ctx 取消，断言已创建资源被清理、占位被移除）；`session/close` 在 `loading` 时取消构建并清理占位。
- **人机交互**：
  - 权限选项映射（嵌套 outcome，`result.outcome = {"outcome":"selected",...}` / `{"outcome":"cancelled"}`）与扁平/缺失/未知 optionId fail-closed；`allow_always` 只影响会话不写 trust（并记录 session-wide 语义）；无超时等待但取消/关闭解除；ctx 感知交互槽在并发工具权限请求下可被取消唤醒；
  - 被持久 trust/`--approve` 绕过的路径不产生权限请求；
  - elicitation：无能力→错误；有 form→schema/accept/decline/cancel、单选枚举/多选数组或字符串/自由文本/`q<i>_text`、问题批次对齐、content 值类型错误。
- **真实装配 e2e**（包内/integration）：
  - `agenthost` + 可编程 fake provider（可复用/参照 runtime 的 faux 思路）跑 new→prompt→工具→permission→done；确认会话文件写入、resume 可读、NoQueue 行为；
  - e2e 中的 `HostFactory` 走真实 `run.SetupEnvInContext` + `agenthost.NewContext` 路径（fake provider，`PIGO_HOME=t.TempDir()`），断言 shell/plugin/MCP/memory 在成功时由 host 关闭、在失败/取消时由工厂回滚（无泄漏）；
  - 以 `go run`/构建二进制启动 `pigo acp` 的冒烟测试可选（需要 provider 或 fake）；核心逻辑用 HostFactory 注入避免网络。
- **边界**：连接断开时运行取消与 host 关闭；stdin EOF 正常退出；并发 session（两个会话同时运行、互不串 update）；写客户端错误/关闭不 panic；关闭时 drainer 吞掉 Done 的 waiter 终态。

### 8.2 OSC

- `Model.programStatus()` 矩阵（见 B1 测试列表），断言 `App`/`Title`/`ID`/状态/kind/message 及不含敏感文本、不调用 `SubAgentsSnapshot()`（可用计数/结构断言）。
- `View()` 在 quitting/正常/各状态返回正确字段；`ProgramResume` 在 quitting 为 nil、无 hint 为 nil、持久化后非 nil、切换会话更新。
- `BuildProgramResume` 参数构造：绝对可执行、安全 args 白名单（在 `cmd/pigo` 的单测覆盖每个排除项：`--api-key`、`-k`、`--cwd`、`-C`、`-p`、`--image`、`--resume`、内部 flags）、控制字符/非法 UTF-8 参数对丢弃、`Dir` 绝对、`--resume <id>` 在末尾。
- Bubble Tea 渲染器集成：构造真实 `tea.Program`（buffer 输出 + 假 token 环境）或复用 `renderer` 测试方式，断言 OSC 7501 序列在状态变化时发出、`state=done` 在退出前发出、OSC 7577 在 `ProgramResume` 变化时报告/清除、超限时 clear+report（使用假 token；真实 `OSC7577_TOKEN` 绝不读取/断言）。
- 回归：依赖升级后现有 TUI 快照/渲染/输入/悬挂测试全过；`go test -race ./internal/cli/tui ./cmd/pigo`。

### 8.3 回归与验收

- `go build ./...`
- `go vet ./...`
- `go test -race ./...`（重点：`./internal/acp/... ./internal/jsonrpc/... ./internal/session/... ./internal/agenthost/... ./internal/cli/run/... ./internal/cli/tui/... ./cmd/pigo`）
- 手工验收：
  1. 在支持 ACP 的编辑器配置 `pigo acp`，新建会话、流式文本、思考、工具调用、权限允许/拒绝、问题表单、取消、加载历史、列表、恢复、重命名、关闭、删除。
  2. `pigo acp --read-only` 确认写工具被拒绝且无法切出 plan。
  3. 客户端 MCP server 出现在 `/mcp` 状态且工具可用；非法的 MCP 请求返回 `-32602`。
  4. 终端（支持 OSC 7501/7577，或抓包/伪终端验证序列）观察 idle/working/blocked(permission/question)/done、用户退出清除恢复记录、`kill -9` 或关闭终端后记录保留且命令可恢复会话。
  5. `pigo --no-tui` 与 `pigo -p` 输出不受影响；`PIGO_DEBUG` 诊断只到 stderr。
  6. 非编辑器方法（`session/list`/`resume`/`set_title`/`delete`/`close` 等）由脚本化 ACP 客户端覆盖；Stock 编辑器验收只验证其实际调用的方法（Kimi F-14 风险缓解）。

## 9. 兼容性与安全性

- **协议兼容**：ACP v1 最小实现；版本/字段以 pinned schema（commit `e4c973c6…`）为准；不实现的 capability 不声明；未知客户端能力忽略；客户端关闭连接后清理所有会话资源。`session/list`/`resume`/`close`/`delete`/`set_title`/`set_mode`/`set_config_option` 均为 pinned schema v1 方法（已核对），`session/options` 不实现且不声明 `options`。
- **ID 与路径**：所有 sessionId 入口（new/prompt/load/resume/close/delete/set_title/set_mode/set_config_option）与 `Store` 全部路径方法校验 `ValidateID`；拒绝空、`/`、`\`、`..`、非白名单字符；`header.ID` 与文件名 stem 校验；路径穿越（`../`、绝对路径、符号链接逃逸不在 store 内）被拒绝；cwd 必须绝对存在；工具仍受 cwd 根限制；`additionalDirectories` 不支持时显式报错。
- **错误语义**：未知/不活跃会话 `-32002`+`data.sessionId`；忙 `-32900`；参数 `-32602`；关闭/删除幂等；不把认证错误伪装成忙，不把未知会话伪装成参数错误。
- **权限边界**：ACP 不绕过 `--allowed-tools`/`--disallowed-tools`（注册层结构边界）与 `DenySideEffects`；`allow_always` 仅会话级（session-wide side-effect 授权）；`--approve` 仍可由操作员显式提供；`plan`/`--read-only` 只读；持久 trust/`--approve` 下不弹出权限（README 说明）；权限/问题无超时，但取消、关闭、连接断开必 fail-closed；交互槽 ctx 感知且排队有上限。
- **并发安全**：会话生命周期状态机 + 显式 FIFO prompt 队列 + 取消所有者/决策屏障；Event 通道关闭是泵的终态；Store 全局写锁 + unlocked helper + 唯一临时文件 + 原子 rename；标题立即持久化，host 保存持久值胜出（Title 及非空 Cwd 不被陈旧副本覆盖）；`Done` 后等待 host idle 再提交，避免把 prompt 塞进 host 队列；活跃 load 用 emit gate 不丢帧，检测到新帧即 flush 并返回 `-32900`。
- **资源生命周期**：`SetupEnvInContext` 失败自回滚；`HostFactory` 在 `agenthost.NewContext` 失败时 `CloseEnv`；成功后由 host finalizer 关闭；每个资源恰好关闭一次；`HostFactory(ctx)` 的 ctx 贯穿 shell/prelude、plugin 发现/握手、MCP 连接/握手/列工具、hook 构建与取消时无后台泄漏。
- **凭据**：`--api-key` 只在进程内使用，不写日志、不进 JSON-RPC、不进 OSC 7577 恢复命令；MCP `headers`/`env` 值不写日志；ACP 错误消息避免回显密钥（provider 错误文本按 host 现有路径，实施时检查不额外拼接 API key）。
- **机器模式输出**：`pigo acp` stdout 只有 JSON-RPC；`diag` 默认静默，`PIGO_DEBUG` 才输出 stderr；TUI 不直接写控制序列，全部由 Bubble Tea 渲染器输出。
- **故障隔离**：单个会话 host 失败/关闭不影响其他会话；单个 MCP server 失败按现有模式跳过并报告状态；一个 prompt 运行错误不关闭连接；`session/close` 超时不移除会话、不删除文件。
- **终端隐私**：OSC 7501 仅报告状态/通用消息，不暴露 prompt、路径、命令或输出；OSC 7577 恢复命令参数白名单不含 secrets；`OSC7577_TOKEN` 不读取不记录；非法/控制字符参数被丢弃而非发送到终端。

## 10. 文档与状态更新

- `README.md`：新增 ACP 小节（`pigo acp`、能力、编辑器配置示例、权限/`--approve`/`--read-only`、modes/configOptions、MCP、限制、会话列表/标题/删除）；终端集成小节（OSC 7501 状态、OSC 7577 恢复行为与安全参数、退出/信号生命周期、崩溃/终端重启恢复、`--api-key` 不恢复）。
- `docs/harness-capability-matrix.md`：增加“ACP server（stdio）”“终端状态/恢复（OSC 7501/7577）”行及实现状态。
- `tasks/`：本 SPEC 落地后如有偏差，更新本文件或在后续任务追加决策记录；不修改 `config.toml.example` 除非新增 ACP 配置键。
- 代码注释遵循项目约定：新文件以 `// This file implements ...` 或 `// Package acp ...` 开头（引用本 SPEC 或 issue 编号）。

## 11. 验收清单

- [ ] `pigo acp` 能完成 initialize → session/new → prompt（文本/图片）→ 流式文本/思考/工具 → 权限请求 → done；stdout 无任何非 JSON-RPC 内容；能力字段冻结（含 `title`，不含 `options`）。
- [ ] `session/cancel` 能在运行中及排队中取消，并返回 `stopReason: "cancelled"`；取消与 Submit 竞争窗口不丢取消；取消后新 prompt 正常；`CancelDetailed.Stopped == false` 时保留真实结果；`Done.Err` 为空但 `TurnEnd.StopReason=error` 时映射 JSON-RPC 错误，`length`→`max_tokens`，无 `TurnEnd` 且 `Done.Err == nil` → `cancelled`。
- [ ] `session/load` 同步回放历史后再响应（合成 Origin 消息也回放，Compaction 跳过注明偏差）；`session/resume` 不回放且校验 MCP 快照（空 `Cwd` 旧会话采纳请求 cwd）；`session/list` 支持 cwd/游标/sub-agent 过滤/旧空 cwd；`set_title` 规范化后立即落盘（含未落盘 seed/非活跃）、`close`/`delete` 幂等，标题在 host 持久化后保留（Title 仅由 SetTitle* 修改），未落盘活跃会话 `updatedAt` 稳定。
- [ ] 权限选项按 §3.9 映射（嵌套 outcome），`allow_always` 只授予会话且不写 trust，取消/非法响应 fail-closed，并发工具权限可由取消唤醒；问题工具在支持/不支持 elicitation 的客户端上分别表单作答/优雅报错；`$/cancel_request` 入站取消与出站交互取消按 §3.1 工作；客户端声明 `session.notices` 时 `Notice` 映射为 ACP `notice`。
- [ ] 客户端 MCP servers 校验并注入（`type:"stdio"`/无 type 均接受，规范化快照 transport 为 `stdio`/`http`/`sse`）；`--read-only` 固定只读；configOptions（mode/model/thinking）可切换并反映最新值，`SetThinking.currentValue` 空时回退 `off`，未知模型返回 `-32602`（`ErrModelUnresolvable` 经 `hostmanager` 映射），`SetModel` 错误可传播，`SetThinking` 校验枚举。
- [ ] 所有 sessionId 入口与 Store 拒绝路径穿越；Store 并发写无数据丢失/临时文件冲突（单锁 read-modify-write；Save/SaveEntries 忽略入参 Title、持久非空 Cwd 胜出）；会话关闭时泵在 Events 关闭后结束所有 waiter 与卡片；`Submit` 的 `NoQueue` 拒绝不分配队列 ID（reload parking/merge/失败回队 ID 稳定）；
- [ ] 可取消装配：`session/new`/`load`/`resume` 在请求 ctx 取消（`$/cancel_request`/close/连接断开）时中止构建或回放、返回 `-32800`、回滚本次创建的资源且无泄漏；`session/load` 活跃回放在新帧到达时不丢帧、flush 后返回 `-32900`；取消在 `Submit` 竞争窗口与泵 `Done` 竞态下定论为 `cancelled`（取消所有者/屏障）。
- [ ] TUI `View` 正确报告 OSC 7501 各状态（含 quitting done）并在退出前报告 done；OSC 7577 在会话持久化后报告、用户退出清除、SIGTERM 保留、崩溃/终端关闭保留，恢复命令不含 secrets/瞬时参数，控制字符参数被丢弃。
- [ ] `pigo acp` 的 flags 优先级为 CLI > config.toml > default（只调用一次 `resolveConfigWithChanged`，无重复 `loadConfigLayers`），不适用参数以退出码 2 拒绝。
- [ ] `go build ./...`、`go vet ./...`、`go test -race ./...` 全绿；无联网/真实用户状态依赖。

## 12. 风险与开放问题

1. **ACP schema 版本/字段漂移**：ACP 仍在演进（协议版本、`sessionCapabilities`、`elicitation/create`、错误码细节）。缓解：已固定 commit `e4c973c6…`；实现前不升级 schema；`protocol.go` DTO 与契约测试冻结；不声明未实现能力。若上游变更 `SetSessionConfigOptionRequest`/`MessageId` 等字段，以 pinned schema 为准。
2. **ACP 客户端对 elicitation 的支持差异**：部分客户端不支持 form elicitation；基线返回工具错误让 agent 继续。需要在 README 说明，避免用户误以为 `question` 在所有客户端都可用。
3. **长历史回放/超大 prompt**：同步回放可能产生大量通知；使用连接写锁逐条写、允许取消、设置 64 MiB 上限。需要实测编辑器对大历史的接受度。
4. **无界面权限超时**：ACP 默认无超时，若客户端既不回答也不取消，运行会停在权限门；用户可通过 `session/cancel`/关闭客户端（host 取消）解除。后续可加可配置超时。交互槽排队上限避免无限堆积，但已占用槽的首个请求仍无限等待（符合设计）。
5. **标题并发写**：`set_title` 与 host 持久化并发依赖 `Store` 单一全局写锁 + “Title 仅由 SetTitle*/SetTitleSeed 修改、Save/SaveEntries 忽略入参 Title”规则；若未来 host 改为不经过 `Save`/`SaveEntries` 的整文件写入，标题可能丢失，需要回归测试守护。
6. **`pigo acp` 的配置作用域**：启动时只加载一次全局 pigorc/config.toml（经 `resolveConfigWithChanged`，不重复 `loadConfigLayers`、不安装 live pigorc 监听）；编辑器的会话 cwd 项目 `.pigorc` 不会被逐会话重新求值（与现有 `serve` 模型一致）。`pigo serve` 的 changed-func 潜在同类优先级问题不在本 SPEC 范围；若需要按会话 cwd 加载项目 pigorc，需要在后续版本设计进程级配置隔离。
7. **OSC 7577 退出策略**：基线按 Bubble Tea 文档在用户主动退出时清除记录，SIGTERM/崩溃/终端关闭保留；SIGINT 非 TTY/panic/Kill 无 final render 可能留下过期记录（终端行为）。若产品希望“干净退出后终端重启仍自动恢复”，只需将 quitting 时 `ProgramResume` 保留（策略变更，需评估终端自动重启体验）。
8. **`--api-key` 恢复**：安全策略排除 `--api-key`，若用户仅用该 flag 且未配置环境/文件凭据，恢复命令会认证失败；README 需明确。终端恢复时的环境变量（含 `OSC7577_TOKEN`）由终端/新进程环境决定。
9. **依赖升级**：Bubble Tea v2.2 + x/ansi v0.12 已在独立副本验证编译与 TUI 测试；实施时仍需全量 `-race` 与手工终端回归（键盘协议/渲染差异）。
10. **附加目录与客户端 fs/terminal**：基线拒绝 `additionalDirectories`/`systemPrompt`/初始 `configOptions` 且不桥接客户端能力；若编辑器强依赖这些（如使用未保存缓冲区或客户端终端），需要后续阶段实现，并重新设计权限/路径边界。
11. **thinking 档位无运行时降级**：pinned 树没有按模型 `ThinkingLevelMap` 忽略/降级的统一消费者；ACP 只校验枚举并转发，不支持该档位的 provider 可能忽略或失败，README 说明。
12. **MCP 宽松超集**：pinned schema 将 `mcpServers`/`args`/`env`/`headers` 标为 required 但带 null 默认；pigo 接受省略/null。协议契约测试冻结该超集，若上游收紧需同步调整。
13. **客户端不支持 elicitation 时 `question` 不可用**：与风险 2 相同；`{"form":{}}` 视为支持、`elicitation` 为 `{}`/省略/null/`form:null` 视为不支持；不支持时返回工具错误而非阻塞。
14. **空 `Cwd` 旧会话**：历史会话（或非 host 驱动写入）可能没有 `header.Cwd`；基线在 `session/list` 隐藏它们（除非活跃）；`session/load`/`resume` 接受请求 cwd 并由 host `buildBinding` 采纳回写（§4.1），下次持久化后即可按该 cwd 列出。若需要在不 resume 的情况下列出未知 cwd 的旧会话，需产品决定是否报告空 cwd 或推断目录。
15. **OSC 7511**：未找到公开规范；基线不实现。若后续确认其定义与终端支持，需要重新评估是否纳入。
16. **旧版 JSONL 与 v3 标题**：`Title` 为 v3 增量字段，旧读者忽略；若外部工具重写 session 文件丢弃未知字段，标题会丢失（pigo 自身 Store 保留）。跨工具互操作风险记录在此。
17. **`$/cancel_request` 的客户端差异**：ACP 允许忽略该通知；基线入站处理 prompt/load/resume/new、出站在取消时通知 pending 交互。客户端若不实现入站 `$/cancel_request`，`session/cancel` 与 `cancelled` outcome 仍是标准路径；若客户端不回复被取消的 `elicitation/create`，请求随 run ctx 取消而失败。
18. **取消所有者/屏障的复杂度**：`cancelPending`/`cancelSettled` 与 owner 规则是防“取消已确认却返回 end_turn”的关键；实现与评审必须逐路径核对（`session/cancel`、`$/cancel_request`、`session/close`、派发器 submitting 窗口、泵 `Done`、`Events` 关闭/pumpStop 终态），并保留竞争测试。
19. **活跃 load 的缓冲内存**：单会话最多缓冲 1024 帧后对 emit 背压等待；若客户端极慢或 host 持续产出，load 会返回 `-32900` 并恢复 flush；不设无限缓冲，避免内存放大。
20. **可取消装配的覆盖面**：`plugin.DiscoverContext`/`mcp` transportFactory 签名变更是跨包改动（含 5 处测试桩）；若遗漏某个后台 goroutine/transport close，取消 `session/new|load|resume` 仍可能泄漏资源，需用泄漏测试守护。

## 13. 评审发现处理记录

### 13.1 第 2 轮修订（v2）

处理两份独立评审（Kimi K3.1 Pro F-01..F-11、MiniMax-M4 F1–F22）中经树/schema 核验成立的问题；以下映射到修订位置：

| 评审项 | 处理 | 修订位置 |
|---|---|---|
| Kimi F-01 / MiniMax F4（sessionId 路径穿越） | 全入口 + Store 方法 `ValidateID`，header.ID/stem 校验，列表跳过非法文件名 | §3.4、§4.5、§9 |
| Kimi F-02 / MiniMax F2（取消与关闭竞态、泵终态） | 显式 FIFO 队列/取消标记/Submit 后重检；泵把 Events 关闭/pumpStop 视终态；close 等待 finalizer | §3.5、§4.2、§8.1 |
| Kimi F-03（错误码） | `-32002`+data.sessionId、`-32900` busy、幂等 close/delete、子会话 `-32602` | §3.1、§3.4、§3.12、§9 |
| Kimi F-04（title 能力） | 声明 `sessionCapabilities.title: {}`；不声明 `options` | §3.2、§3.3、§3.11 |
| Kimi F-05（set_title 契约） | 返回 `{title}`、空标题 `-32602`、非活跃持久重命名 `-32002` 未知 | §3.12 |
| Kimi F-06 / F-07 / MiniMax F10（标题落盘/并发/生命周期锁） | 立即持久化 + seed header + Store 写锁/唯一临时文件 + 生命周期门控/close 顺序；无 dirty/deferred flush | §3.4、§3.12、§4.2、§4.5 |
| Kimi F-08（SetModel 错误） | host `SetModel` 解析失败返回 error；ACP 预校验 + 事后快照核验 | §3.11、§4.1 |
| Kimi F-09 / MiniMax F5（SubmitQueued/Content 匹配） | `NoQueue` 避免入队；兜底立即 `WithdrawQueued`（v3 撤回 `RunStarted.QueueID`）；绝不按 Content 匹配 | §3.5、§4.1、§4.2 |
| Kimi F-10（list 游标/合并） | 游标校验 `-32602`、RFC3339Nano、同时间 SessionID desc、活跃覆盖/空 cwd 规则 | §3.12 |
| Kimi F-11（MCP 快照比较） | 规范化快照 + 空/不一致规则 + 错误码 `-32602` | §3.4、§4.4 |
| MiniMax F1（Done.Err 缺 StopReason） | 以 `TurnEnd.Message.StopReason` 为主映射，`Done.Err` 为 host 合成错误 | §3.5、§3.6、§3.8 |
| MiniMax F3（interactionMu 不可取消） | ctx 感知交互槽 + 排队上限，工具并行路径覆盖 | §3.9、§4.3 |
| MiniMax F6/F7/F8（SetModel/SetThinking/modelChoices） | 同 F-08；`SetThinking` 枚举校验；当前/Pending 恒并入选项 | §3.11、§4.1 |
| MiniMax F9（Cancel 不碰队列） | `NoQueue` 下 ACP 不使用 host 队列；取消语义与 Done 先到保留真实结果 | §3.5 |
| MiniMax F11（旧空 Cwd） | 空 Cwd 视为未知接受；列表隐藏（活跃除外） | §3.4、§3.12、§12 |
| MiniMax F12（flags changed） | `resolveConfigWithChanged` + pflag FlagSet；优先级明确 | §5 |
| MiniMax F13（OSC 7577 静默失败/边界） | 参数卫生丢弃非法 flag 对；>64/2048 clear+report 描述修正 | §6.3 |
| MiniMax F14（非编辑器方法验收） | 已核对为 pinned v1 方法；脚本化客户端覆盖，Stock 编辑器验收范围注明 | §3.3、§8.3、§9 |
| MiniMax F15（load/prompt 回放竞争） | `loading` 占位拒绝并发；活跃回放暂停泵/emit | §3.4、§4.2 |
| MiniMax F16（每帧 SubAgentsSnapshot） | 改用 `m.subagents.active()` | §6.2、§6.4 |
| MiniMax F17（OSC 生命周期） | 精确区分用户退出/SIGTERM/SIGINT 非 TTY/panic/Kill/SIGHUP | §6.3、§6.4 |
| MiniMax F18（渲染器测试） | buffer 输出直接测试（cursed renderer 非 TTY 也工作） | §6.1、§7 B1、§8.2 |
| MiniMax F19（jsonrpc null/超限） | 原始 envelope 解析 null；出站 id 从 1；超限致命 `-32700` + close | §3.1、§7 A0 |
| MiniMax F20（SessionStore/provider 时机） | 工厂注入 `Spec.SessionStore`；说明 `agenthost.New` 不检查凭据，首次 run 报错 | §3.4、§4.1 |
| MiniMax F21（FIFO 令牌） | 显式队列替代 cap-1 channel | §3.5、§4.2 |
| MiniMax F22（权限卡片/allow_always/trust bypass） | 被拒无 ToolStart 从 TurnEnd.Results 补卡；session-wide `allow_always` 说明；trust/`--approve` 绕过说明 | §3.6、§3.9 |

已核对为不成立/已在上表吸收的评审陈述：`session/list`/`set_title` 等方法是真实 pinned v1 方法（非发明）；`ContentChunk.messageId` 可选；`PermissionRequest.InputPreview` 是字符串；runtime 不产生 `max_turn_requests`/`refusal`；`cmd/pigo` 使用 pflag 而非 stdlib `FlagSet.Changed`；TUI `Options` 仅 Version/InitialInput；`ProgramStatus` 字段名为 `Message`。

### 13.2 第 3 轮修订（v3）

处理第 2 轮独立评审（Kimi K3.1 Pro N-01..N-10、MiniMax-M4 N-01..N-13）中经树/pinned schema 核验成立的问题：

| 评审项 | 处理 | 修订位置 |
|---|---|---|
| Kimi N-01 / MiniMax N-02（elicitation 能力规则） | form 支持仅当 `clientCapabilities.elicitation` 为对象且 `form` 键存在非 null（`{}` 计入）；`{}`/null/`form:null`/仅 `url` 不支持 | §1.1 D7、§3.2、§3.10、§8.1、§12 |
| Kimi N-02 / MiniMax N-05、N-06（SubmitQueued/队列关联/NoQueue） | 丢弃 `RunStarted.QueueID`/hostapi 变更；`NoQueue` 拒绝不分配队列 ID（惰性分配）；兜底立即 `WithdrawQueued` 并 `-32900`/`-32603` 失败，不等待不按 Content 匹配；`WithdrawQueued` 作为 `*agentHost` 可选方法不进 `Host` 接口 | §1.1 D17、§2.1、§3.5、§4.1、§4.2、§7 A0、§8.1 |
| Kimi N-03 / N-04 / MiniMax N-08、N-10、N-11（Title/Cwd 事务与锁） | 单一全局非重入 `Store.mu` + unlocked helper（无自死锁）；Title 只由 `SetTitle*` 修改，`Save`/`SaveEntries` 忽略入参 Title（持久值永远胜出）；Cwd 持久非空胜出、持久空采纳入参；resume 空 Cwd 由 `buildBinding` 采纳 `Spec.Cwd` 并回写 | §1.1 D11/D19、§3.4、§3.12、§4.1、§4.5、§8.1、§11 |
| Kimi N-05 / MiniMax N-05（取消分类） | 以 `CancelDetailed().Stopped`+`RunID` 设置 `cancelConfirmed`；`Done.Err` 不携带 `context.Canceled`，流 emit 取消路径无 `TurnEnd` 且 `Done.Err == nil` → `cancelled`；`Stopped==false` 保留真实结果 | §1.1 D18、§3.5 第 6 步、§3.8、§4.2、§8.1、§11 |
| Kimi N-06（thinking 运行时） | 移除 `ThinkingLevelMap` 运行时降级断言；仅校验 7 值枚举并转发；provider 自身决定接受/忽略；`currentValue` 空回退 `off` | §1.1、§3.11、§4.1、§12 |
| MiniMax N-01 / N-13（`replaying` 准入与回放缓冲） | 统一 `busyLifecycle` 覆盖 loading/replaying/closing；列表仅 idle/running；活跃 load 忙拒绝保持 idle；emit gate 改为有界帧缓冲不丢帧；派生空闲状态替代 `Operation == OpIdle` | §3.4、§4.2、§8.1 |
| MiniMax N-03（`$/cancel_request`） | 基线支持：入站映射到 prompt 取消（返回 `cancelled`）与 load/resume/new 中止（`-32800`）；出站取消 pending elicitation/permission | §3.1、§3.3、§3.5、§4.2、§7 A1、§8.1、§11、§12 |
| MiniMax N-04（回放合成消息） | `Origin != ""` 的 `UserMessage` 仍作为 `user_message_chunk` 回放（完整会话）；仅 Compaction 跳过并注明偏差 | §3.7、§7 A2、§8.1、§11 |
| Kimi N-09 / MiniMax N-09（MCP） | 接受 `type:"stdio"` 与无 type；规范化 transport 为 `stdio`/`http`/`sse`；省略/null 为有意宽松超集并冻结契约测试 | §3.4、§4.4、§8.1、§11、§12 |
| MiniMax N-07（SetModel 调用方） | `applyModelSwitch` 返回 `(text, err)`；`ErrModelUnresolvable` 经 `hostmanager/errors.go` 映射 `CodeInvalidParams`；`/model` 文本路径不变、TUI picker 显示错误 | §2.1、§3.11、§4.1、§8.1 |
| MiniMax N-10（配置只加载一次） | `pigo acp` 仅调用 `resolveConfigWithChanged`（内部 `loadConfigLayers` 一次），不再额外调用 | §4.1、§5、§8.1、§11、§12 |
| Kimi N-10（未落盘会话游标键稳定） | 未落盘活跃会话 `updatedAt` 固定为创建时 `CreatedAt`，不用请求时间 | §3.12、§8.1、§11 |
| Kimi N-07（title-only seed 与 OSC 恢复） | 明确 title-only 会话可恢复为空对话（OSC 7577/ResumeHint 条件文案修正） | §6.3、§12 |
| MiniMax N-12（Notice 映射） | 客户端声明 `clientCapabilities.session.notices` 时发 ACP `notice`（warning + 截断 title），否则 diag 丢弃 | §3.2、§3.6、§4.2、§8.1、§11 |
| MiniMax N-11（FIFO ticket/空闲判定） | 读循环分配 ticket 并在锁内按 ticket 有序入队；等待 host 空闲用派生状态（`!Busy && !Running && !ShellBusy && !Gate.Active && !Reload.InProgress`） | §3.5、§4.2 |
| Kimi N-08（权限嵌套示例） | 保留并强调 `result.outcome = {"outcome":"selected","optionId":...}` / `{"outcome":"cancelled"}` 嵌套形状，拒绝扁平/malformed | §3.9、§8.1 |
| MiniMax N-13 / K-08（`Host` 方法集冻结） | `WithdrawQueued` 为可选本地接口；`Host` 方法集 36 个不变；hostapi/hostconvert/golden 无变更 | §2.1、§4.1、§7 A0 |

### 13.3 第 4 轮修订（v4）

处理第 3 轮独立评审（Kimi K3.1 Pro R3-01..R3-06、MiniMax-M4 R3-01..R3-06）中经代码/协议核验成立的问题：

| 评审项 | 处理 | 修订位置 |
|---|---|---|
| R3-01（取消竞态：确认前 pump 先结算 `end_turn`） | 引入取消决策屏障与唯一取消所有者（`beginCancelLocked`/`cancelPending`/`cancelSettled`/`doneRecorded`）；泵在 `cancelPending` 时只记录事实不结算；`submitting` waiter 只置标记，由派发器在 `Submit` 返回后作为 owner 取消；`session/close` 等观察者可等 `cancelSettled` | §1.1 D17、§3.5（处理流程/第 6 步/cancel 通知/`$/cancel_request`）、§4.2、§8.1、§11、§12 |
| R3-02（活跃 `session/load` 暂停泵丢帧/死锁） | emit gate 改为不丢帧缓冲：泵不停，`emit` 在暂停时入 `pendingUpdates`（上限 1024 后 `pendingOverflow` + `pendingCond` 背压）；回放检测到新帧立即恢复 gate、flush 全部缓冲帧并返回 `-32900`（不等待 host 收敛、不重试整次回放）；取消/断开也 flush | §1.1 D17、§3.4、§3.7、§4.2（emit gate/活跃 load 步骤/泵/close）、§8.1、§9、§11、§12 |
| R3-03 / R3-04（装配不可取消与错误路径资源泄漏） | `HostFactory(ctx)` 契约 + `run.SetupEnvInContext(ctx, …)`/`setupEnv(ctx)` 命名返回值 + defer 按逆序回滚本次创建资源 + 导出 `run.CloseEnv(env)` 两层所有权；ctx 贯穿 shell/prelude（`config.NewSessionContext`）、plugin（`DiscoverContext`/`LoadContext`）、MCP（`transportFactory`/`Connect`/`connectServer` 实际使用 ctx，`buildTools(ctx)`/`ListTools(ctx)`，SSE setup 从 background 换 ctx，更新 5 处测试桩）、hook 装配（`agenthost.NewContext` → `assemble(ctx)` → `DispatchSessionStart(ctx)`）；`session/close`/`delete` 在 `loading` 取消构建并等待收敛；`$/cancel_request` 取消构建/回放返回 `-32800` | §1.1 D2、§2.1、§3.1、§3.4、§4.1（工厂步骤/可取消装配）、§4.2（生命周期/close/delete）、§5、§7 A0/A1/A2、§8.1、§9、§11、§12 |
| R3-05（队列 ID 惰性分配遗漏 reload parking） | 移除 `Submit` 顶部无条件分配；新增 `ensureQueueIDLocked` 覆盖真实入队、首次 auto-reload parking、reload merge（保留既有 ID）、失败回队（保留 ID）；被 `NoQueue` 拒绝不推进 `nextQueueID`；`SubmitAwaitingReload` 的 `SubmitResult.QueueID` 仍为 0；`g15_autoreload_test.go` 增补 `pendingReloadID() != 0` | §1.1 D17、§2.1、§3.5、§4.1、§7 A0、§8.1、§11 |
| R3-06（Store 的 Cwd 合并与 SetTitleSeed 覆盖） | `Cwd` 改为持久非空胜出（入参永不覆盖持久非空值；持久空才采纳非空入参），`Title` 同样持久值胜出；`appendBranchLocked`/`saveEntriesLocked`/`saveLocked` 单次持锁合并规则明确；`SetTitleSeed` 仅在新建 header-only 文件时写 `Cwd`，已存在文件保留持久 `Cwd`；host resume 空 Cwd 采纳与 `buildBinding` 回写归属“持久为空时采纳非空入参”；补陈旧 header 不回退 `Cwd`/`Title` 测试 | §1.1 D11、§3.4、§3.12、§4.1、§4.5、§7 A0/A2、§8.1、§11 |
| R3-01/R3-02 关联（`Done.Err` 分类与 `set_title` 忙准入复核） | 复核并保持 v3 规则：`Done.Err` 含 host 合成错误与 `ErrStreamIncomplete`，取消路径 `Done.Err==nil` 且无 `TurnEnd`；`set_title` 在 `loading`/`replaying`/`closing` 返回 `-32900`；补对应测试 | §1.1 D18、§3.5、§3.8、§3.11、§3.12、§4.2、§8.1、§11 |
