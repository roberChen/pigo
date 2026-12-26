# Client ↔ Host 标准接口设计（socket / HTTP）

> 状态：已实现（P0–P7 全部落地；P0 契约冻结，Kimi K3.1 与 MiniMax-M4 独立对抗性评审均 PASS，见 §12）
> 依据：`tasks/spec-tui-host-split.md`（已落地的单进程 TUI/host 拆分）、`tasks/spec-tui-core-split.md`（已 superseded 的跨进程设计，其 §4/§6 仍是参考）、`docs/architecture.md §6`（现有 `hostserver` / `hostapi` / `hostclient` 守护进程）。
>
> **术语澄清**：本文中的 “socks” 按 **OS socket** 理解，即 Unix domain socket / Windows named pipe（已有 `internal/hostpath`）与 loopback TCP。字面意义的 **SOCKS5 是明确的 non-goal**：它是字节流代理协议，不携带帧、会话、权限或反向请求语义，不是 client↔host 的接口形状。需要远程穿透时使用 `ssh -L`、反向代理或 TLS 直连，不在 pigo 内实现 SOCKS5。

---

## 1. 结论与目标

### 1.1 一句话结论

把当前的“两套 host 实现 + 一组进程内 Go 类型”演进为：

> **一个会话内核（`internal/agenthost`）+ 一个多会话宿主管理器（`internal/hostmanager`）+ 一个版本化的可序列化契约（`internal/hostapi` v2）+ 多个薄传输适配器（本地 NDJSON socket、HTTP/JSON-RPC + SSE、可选 WebSocket）。**

接口标准化的关键不在传输，而在**先统一语义、再统一消息模型**。否则只是新增第三/第四套语义。

### 1.2 目标

1. 任意 UI（TUI、REPL、Web、编辑器、`pigo attach`）通过同一套契约驱动 host；UI 不再自行装配 provider / 工具 / 会话。
2. 一份会话内核：删除 `hostserver.Factory` / `AgentSpec` / `envAgent` / `sessionState` 这套重复实现，`hostserver` 只保留连接、鉴权、编解码。
3. 一份可序列化协议：所有方法、事件、错误、能力有显式 schema；禁止 `any` / `error` / `func` / `chan` / `*runtime.Skill` 过线。
4. 跨进程语义可恢复：会话级单调 `Seq`（按 `epoch` 重置）、有界回放、**租约（lease）+ 原子订阅（subscription）**、断线重连、慢消费者按订阅重同步，不丢不重。
5. 标准传输：本地保留 Unix socket / Windows named pipe 的 NDJSON；对外提供 **HTTP + JSON-RPC 2.0 + SSE**；两者共用同一消息模型、同一套 lease/subscription 语义。
6. 安全默认值：本地 socket 是可信同用户边界；HTTP 默认只绑 loopback，远程强制 TLS + 显式开关 + capability 校验；`/sh`、`Invoke`、`/trust`、历史读取按角色与显式白名单授权；远程 prompt 不读取 host 本地图片路径；`session.create` 的 `cwd` 受 allowlist 约束。
7. TUI 的本地进程内快路径保留；同一套 TUI 代码可通过 `agenthost.Host` 远程适配器连到 host。

### 1.3 非目标（明确不做）

- **SOCKS5**；**WebSocket 作为主传输**（仅作为后续可选绑定，不引入第二套语义）；**REST 资源 API 作为第二套契约**（v2 的 HTTP 绑定就是 JSON-RPC 2.0 over POST + SSE；若将来需要 REST facade，只能是薄映射）。
- **多租户 / 多用户**。安全边界是单个 OS 用户；不做跨用户共享 host；token/lease 只是角色与客户端隔离，不是强多租户。
- **远程注入装配对象**。`Spec.Provider`、`Tools`、`MCP`、`Plugins`、`APIKey`、`Reloader`、`Trust`、测试 barrier 永不过线。
- **把进程内 `agenthost.Host` 替换成通用 RPC 接口**。进程内快路径保留，TUI 默认零拷贝读 Snapshot；wire 是另一层，用守卫测试保证两边方法/事件一一映射。
- **新增 UI 功能**（`/goal`、`/btw`、`/fork`、`/tree`、`/rewind`、`/remote-control`）。
- **修改 REPL / headless / `cli.Host`**（除非 TUI 远程化需要共同的下层装配，且复用 `run.SetupEnvIn`）。
- **把 `AttachTool` 当第一版必需项**。它有独立的幂等输入与多客户端输入权问题，作为可选 capability（P7）落地。
- **单条 SSE 承载全部会话**。SSE 是每 `(lease, session)` 一条流；浏览器连接数限制通过 HTTP/2 或每 tab 独立 lease 缓解，不做复用协议。

### 1.4 关键裁决（ADR 摘要）

| ID | 问题 | 裁决 | 说明 |
|---|---|---|---|
| D1 | 唯一会话内核 | `internal/agenthost` | `hostserver` 内部实现退役，仅留传输；禁止第四套 Runner |
| D2 | 运行中第二次 prompt | **排队**（`SubmitQueued`），维护期才 `busy` | 采用 `agenthost` 状态矩阵；`hostapi` v1 的 “prompts are not queued” 在 v2 废止 |
| D3 | 运行中 `SetModel`/`SetThinking` | **允许，写 pending，下一轮生效** | 与 `agenthost.setters` 一致；Snapshot 暴露 `Pending`；维护/尝试期仍 `busy` |
| D4 | Resume/Attach 形状 | 统一 `session.resume {sessionId, afterSeq, mode}`；它是一次 **hub.attach + subscription**，返回 `{role, state, epoch, subscriptionId?, history?, historyNextOffset?, historyComplete?, historySnapshotId?, replay?, replayFrom, replayTo, eventsTruncated, partial?}` | 不再区分 “UI replay” 与 “context seed”；socket 直接使用订阅，HTTP 用 `subscriptionId` 打开 SSE，杜绝 replay→live 间隙 |
| D5 | 事件顺序 | 会话级单调 `Seq` 由 hub 单出口分配；`epoch` 标识会话实例；**新 epoch 从 1 重新开始**；无序号控制通知（`state.changed`/`tool.view`/`tool.closed`/`resync.required`/`stream.ready`/`server.shutdown`/反向请求）不占 Seq、不进回放环 | 升级 `spec-tui-host-split §4.1` 的“不承诺跨面顺序”；只有**有序号流**承诺连续无缺口 |
| D6 | 背压 | 每个订阅者独立有界队列；**满则只摘除该会话订阅并发送 `resync.required`**，不关闭整条连接、不静默丢增量、不反压 run；进程内 TUI 仍阻塞不丢 | 不合并/丢弃 `text.delta`；慢消费者按订阅重连恢复；HTTP SSE 流断开即该订阅进入重连宽限/重同步 |
| D7 | 权限 | 权限门下沉到 `agenthost`（`Spec.Approver` + 不依赖 dispatcher 的 `AuthorizeToolCall` 回调 seam）；**按内建工具身份分类**（`agentcore.ToolSafety` 可选接口，缺省/未知/MCP/plugin/自定义一律视为有副作用需询问）；仅 `read_only` 与 `session`（会话内编排）豁免批准；子 agent 继承同一门；owner 才能作答；超时/取消/控制流不可达且首开窗口与重连宽限耗尽/socket EOF 或 lease 释放默认拒绝；`always` 只作用当前会话、不写 `trust.json` | 修复当前 `agenthost` 无交互式权限门、子 agent/MCP/plugin 绕过的问题；避免按名称/复制白名单清单导致漂移与同名绕过 |
| D8 | `Invoke` / `/sh` / `/trust` | `session.invoke` 需要显式 `invoke` capability + **命令白名单**；`/sh` 必须**同时**满足：白名单包含 `/sh` 且获得 `shell` capability（`--http-allow-shell`），二者为 AND；`/trust` **永不**通过远程 invoke 暴露；HTTP 默认关闭 invoke 与 shell；本地 socket 默认授予 `invoke` 与 `shell`（仍受 owner/状态矩阵约束） | 避免把 shell/信任持久化等入口变成远程 RCE/提权 |
| D9 | 协议版本 | `Version = 2`，不保留 v1 双语义；旧版客户端/服务端得到可操作的版本错误 | 避免维护两套互斥语义；`pigo serve` 重启升级即可；v1 hello 对未知版本返回 `-32602` 不关连接，v2 客户端必须把它识别为“旧 host” |
| D10 | 工具交互 | 作为 capability（`tools.attach`）；单附件、排他、输入幂等键、重连不复活；未知 `Kind` 降级 `Text`；**`tool.view`/`tool.closed` 不进 Seq/回放环**，附件私有 `viewSeq` conflating | 保留 `spec-tui-host-split §4.9` 的框架无关契约；避免高频视图挤占回放环/回放失效附件 |
| D11 | HTTP 认证与 lease | 统一 **lease 模型**（见 D13）；Bearer 优先；SSE 用短时 ticket（EventSource 不能设 header）；默认 loopback；非 loopback 强制 TLS + `--http-allow-remote` | 不把长期 token 放进 URL；DNS rebinding / CSRF / Origin / Host 校验 |
| D12 | 长操作 | `compact`/`rebuild`/`reload`/`fetchModels`/`invoke /sh` 保持同步 RPC，但 op 生命周期独立于调用方 ctx；HTTP 超时放宽；通过状态/事件恢复 | 不为此发明第二套 operation API；断线不取消 op |
| D13 | 客户端身份与所有权 | 所有会话 owner 绑定到一个 **随机 `leaseId`**；socket 的连接创建租约、断开即释放；HTTP 通过 `hello` 创建/续租，后续请求携带 `X-Pigo-Lease`，SSE ticket 也绑定 lease；租约**滑动 TTL（默认 60s）**，任何合法 RPC、ticket 签发、SSE 打开以及**服务端成功写出**的 SSE 心跳/事件续租（写失败/写超时即断流且不续租）；过期或 `client.detach` 释放 owned 会话并拒绝/清空 pending 反向请求 | 单一模型，删除早先的 attachId/principal/clientId 草案；解决 HTTP 崩溃后会话永久被占用、反向请求无投递目标的问题 |
| D14 | 运行中历史 | `agenthost` 在 `Host.Events()` 同通道按序先发内部 `ViewChanged` 帧（仅 hub 消费，不上 wire、不占 Seq、映射白名单本地）；hub 据此维护不可变 `history`；`Partial` 只由已排序事件派生；`Host.HistorySnapshot()` 仅用于无 run 时的初值/本地调用；`session.history` 对 hub 的不可变 history 快照分页，`session.resume` 只返回一页并给出 `historyNextOffset`/`historySnapshotId` | 历史与事件共享唯一有序边界，消除 history/partial/replay 重复或缺口；大历史不靠单个 32 MiB 包 |
| D15 | 远程 prompt 内容 | wire `session.prompt` 接受结构化 `content`（图片内联 base64，有大小上限）与 `text`；**远程路径绝不调用 `ui.BuildUserContent` 读取 host 本地路径**；本地进程内 TUI 保持原图片路径语法 | 阻断远程借 `![...](path)`/`@image:path` 读取 host 任意图片文件 |
| D16 | cwd / 工具边界 | HTTP 下会话的**最终有效 cwd**必须位于服务端 `--http-allowed-cwds` 内（`EvalSymlinks` 后校验）：`session.create` 校验请求 cwd；`session.resume` 校验会话已记录/持久化的 cwd；`session.list` 过滤不可访问 cwd 的会话。空 cwd 解析为 host 启动目录，并在配置了 allowlist 时同样受检。HTTP 默认不授予 invoke/shell；可选 `--http-deny-side-effects` 使非 `read_only` 工具（含 `session` 编排）一律直接拒绝 | 防止远程任意目录/任意命令，也防止通过 resume 接管本地创建的历史会话绕过 allowlist；权限门仍按 D7 逐工具询问 |
| D17 | 反向请求关联 | 服务端生成随机 `requestId`（≥128 bit），JSON-RPC `id` 固定为 `"srv-"+requestId`，pending 表以 `requestId` 为主键（响应按 `id` 去前缀关联），校验 principal/lease/session/epoch；不信任客户端自报的 run/turn 字段；只投递给 owner lease 的**控制流**（socket 连接或 HTTP 控制订阅）；无控制流立即 deny/error；重复/迟到响应幂等忽略（HTTP 204） | 反向请求不可能被 observer/其他 lease 伪造或误投递 |
| D18 | `state.changed` | 不占 Seq、不进回放环；payload `{rev, state?}`；`Rev` 唯一来源是 `agenthost.Snapshot.Rev`（由 `agentHost.rev` 单计数器在 `publishSnapshotLocked` 递增；`notice`/`queue.update`/`reload.notice` 的 `rev` 也取自同一 `agentHost.rev`，由 `publishLocked` 递增），manager 透传不自行维护；`state` 仅在 ≤64 KiB 时内联，否则客户端按 `rev` 调 `session.state`；客户端只对同类 `rev` 做单调去重（`State.Rev` ↔ `State.Rev`；事件 `rev` ↔ 同类事件），**不得跨类比较** | 防止全量 State 挤占回放预算；消除 Rev 归属歧义 |

---

## 2. 现状与问题

### 2.1 两套 host 实现的硬对照

| 维度 | `internal/agenthost`（TUI 当前使用） | `internal/hostserver` + `hostapi`（`pigo serve/attach`） |
|---|---|---|
| 会话模型 | 一个 `agentHost` 仅拥有一个会话（`host.go`） | `Server` 多连接、多会话、owner/observer |
| 装配 | `Spec` 由调用方预装配：`Provider`、`Tools`、`MCP`、`Plugins`、`Reloader`、测试 barrier | `Factory`/`AgentSpec`/`DefaultFactory`/`envAgent` 自建第二套 `run.SetupEnvIn` 装配 |
| 运行中 prompt | `startRunLocked` 入队，返回 `SubmitQueued` | `st.running` → `CodeBusy`，协议注释写死 “Prompts are not queued” |
| 运行中配置切换 | `permitConfigWrite` 不检查 `h.run`，写 `desired`，下一轮生效 | `switchModel` 运行中返回 `CodeBusy` |
| Cancel | 无参；取消 run + `compactAttempt` + `rebuild` | 按 session；只取消 turn |
| Resume | `SessionView()` 返回 Snapshot + History，无回放 | `resume` 返回 Messages + `turnId` + `eventSeq` + `Events`；**`eventSeq` 每 turn 归零**（`hostserver/session.go:startTurn`） |
| 事件 | 15 类密封 Go 类型；`TextDelta` 增量、`ThinkingDelta` 累计；无会话级 Seq、无回放 | `SessionEvent` 有数值 `seq` 但只覆盖当前 turn；`maxReplayEvents=4096` |
| 背压 | `eventChanCap=64`，阻塞不丢帧 | `hostclient` 本地队列淘汰 + `event_queue_overflow`；连接写有 2s 超时 |
| 反向请求 | `Prompter` 仅服务 `question`（`prompt.go`）；**无交互式权限门** | `permission_request` / `permission.decide` + 会话级 `alwaysApproved` |
| 工具交互 | `AttachTool` 返回 `Views <-chan` / `Send func` / `Detach func`，排他 | 无 |
| 传输 | 进程内 channel | NDJSON over Unix socket / named pipe；`hostpath` 平台抽象；`0600` + token |
| 装配上下文 | `assemble.go` 用 `os.Getwd()`；每 host 新建 `trust.NewManager`；无 `Spec.Cwd` | 按 `cwd` 建会话；`run.SetupEnvIn(cwd, …)` |
| 协议 DTO | 几乎无 JSON tag；带 `any`、`error`、`func`、`chan`、`*runtime.Skill` | 有 JSON tag，但 `hostapi/events.go` 为了 `IsThinkingUpdate` 直接 import `internal/provider`，`hostclient` 实际传递拉入大量装配包 |

### 2.2 必须解决的阻塞

1. **语义互斥**：排队 vs busy、pending vs busy、Cancel 范围、Resume 形状、权限有无、工具交互有无。任一适配器都会在某一侧撒谎。
2. **事件不可恢复**：`agenthost` 没有会话级 Seq/回放；`hostserver` 的 Seq 每 turn 归零。断线重连无法续传；慢消费者可能丢增量。
3. **事件无序承诺**：`spec-tui-host-split §4.1` 明确“不承诺跨面顺序”。网络客户端需要按一个有序流派生投影。
4. **权限缺口与绕过面**：`agenthost` 未安装 `BeforeToolCall` 信任/权限门（只有 hooks 的 trust 门控，且装配处仅当 `b.dispatcher != nil` 才安装 `run.InstallSeams`）；`spec-tui-host-split §2` 已记录 TUI 拆分后无交互式 trust 确认。更重要的是：`internal/cli/run/agents.go` 的 `agentPlan.spec` 给子 agent **新建** `RunConfig` 并只装 hooks，子 agent 拥有 bash/write/edit 等完整工具集，**不继承父权限门**；`trust.SideEffectTools` 仅含 `bash/write/edit`，MCP/plugin/未知工具一律不入门。远程化后会放大为绕过审批的洞。
5. **可序列化缺口**：`Done.Err error`、`ToolEnd.Details any` + `DetailsShared`、`ToolStart.Input map[string]any`、`agentcore.ToolResultMessage.Details any`（History 内含）、`Snapshot` 的 `trust.Decision` 枚举、`SkillParam.Syntax()`、`Skills() []*runtime.Skill`、`ToolAttachment` 的 channel/func 都无法直接上线；原计划复用 `agentcore.MessageList` 与“禁止 `any`”冲突，必须定义独立 wire History DTO 与转换器（含 Details 降级）。
6. **事件恢复与历史不可得**：`agenthost.SessionView()` 经 `withReport(true)` 在 `h.run != nil` 时一律 `ErrBusy`，而运行中重连/截断恰恰需要 History；`Partial` 若只有文本/thinking 无法补足已完成的 turn/tool 结果。`agenthost` 的 `txQueueSoftLimit` 会折叠相邻 `QueueUpdate`（`Rev` 跳号，但 hub 分配 Seq 时不应因此出现 Seq 空洞）。`close` 时 `drainer` 会丢弃事件（`Done.saveWarning` 可能在 close 路径丢失），`agenthost.Close` 本身不返回 saveWarning/close 明细；TUI 的 `closeGrace=13s` 只是前端 ctx 预算，`agenthost` 对 run/maintenance 的等待是**无界**的，只有 `/sh`/jobs 默认各 `2s`（`close.go:defaultCloseGrace`）。
7. **多会话资源与信任存储**：`assemble.go` 依赖 `os.Getwd()`；每 host 新建 `trust.NewManager`，多会话并发 `/trust` 会各自整文件覆盖 `trust.json`（`manager.go:saveLocked`）；`jobs`/`shell`/`bashJobs`/`reminders` 从 `Spec.Tools` 派生；`diag.Install` 是进程级单 sink；`SubAgentJobs.deliverCompleted` 不按会话过滤；关闭一个会话可能共享关闭 plugin/MCP/memory。多会话前必须理清所有权并共享单一 trust manager。
8. **`Invoke` / `/sh` / `/trust` 的权限面**：`agenthost/commands.go` 注册 `/sh` 直接执行会话 shell 命令，`/trust` 会 `SetDecision` 持久化 `trust.json`；`/mcp`/`/jobs` 同样敏感。远程暴露等于 RCE/提权入口，不能用单个粗粒度 `invoke` capability 覆盖。
9. **远程 prompt 的本机文件读取**：`agenthost.Submit` 调用 `ui.BuildUserContent`，会把 `![...](path)`/`@image:path` 当本机路径用 `imageload.Load` 读取并 base64 发送给模型；远程 `session.prompt` 若原样走这条路，等于任意本地图片读取/外泄通道，且错误信息可探测文件存在性。
10. **客户端重量**：`hostclient` 声称不链接装配，但 `hostapi/events.go` 导入 `provider` 破坏了这一点。
11. **v1 的实际协商行为**：v1 `handleHello` 对 `version > Version` 返回 `-32602`（不关连接），不会返回 `version:1` 的结果；v2 客户端必须把“hello 返回 invalid params/未知版本错误”识别为旧 host，不能期待结构化降级。

### 2.3 为什么不能直接包一层 HTTP / 直接扩 `hostapi`

- 直接包 `agenthost`：单会话、无权限/无子 agent 继承、`SessionView` 忙时不可读、无 Seq/回放、事件阻塞反压 run、DTO 不可序列化、`Spec` 带 Go 对象、远程 prompt 可读本地图片；HTTP 只能得到 `CodeBusy` 语义或丢帧语义二选一，且暴露 `/sh`/`/trust` 风险。
- 直接扩 `hostapi`：它的 `Factory/envAgent/sessionState` 是第二套 Runner；`eventSeq` 每 turn 归零；`prompt` 是“整轮结束才回包”的长 RPC；未覆盖队列、压缩、报告、命令、技能、模型目录、工具附件、Ask；且 `permissionGate` 仅覆盖内建 `SideEffectTools`，同样存在子 agent/MCP/plugin 绕过。继续扩会把新能力散落两套。

---

## 3. 目标架构

### 3.1 分层图

```text
┌────────────────────────────────────────────────────────────────────┐
│ 客户端：TUI（本地/远程）· REPL · pigo attach · Web UI · 编辑器       │
│  本地快路径：直接调用 agenthost.Host（进程内）                        │
│  远程路径：hostclient（socket / HTTP）→ RemoteHost 适配 agenthost.Host │
└───────────────────────────────┬────────────────────────────────────┘
                                │ hostapi v2：JSON-RPC 2.0 消息模型
        ┌───────────────────────┴────────────────────────┐
        │ 传输适配器                                      │
        │  internal/hostserver：NDJSON over socket/pipe   │
        │  internal/hosthttp  ：JSON-RPC over POST + SSE  │
        │  （可选）WebSocket binding（P7+）               │
        └───────────────────────┬────────────────────────┘
                                │ 调用 manager / 路由
┌───────────────────────────────▼────────────────────────────────────┐
│ internal/hostmanager                                                │
│  ├─ SessionManager：id 预留/注册、owner/observer、detach/adopt、TTL  │
│  ├─ SpecFactory：按 Config 为每会话构造 agenthost.Spec（含 Cwd）      │
│  ├─ SessionHub（每会话）：单出口 Seq、回放环、Partial、State 推送      │
│  ├─ RequestRouter：ask/permission/tool 反向请求、超时/断线拒绝        │
│  └─ ResourceManager：会话级 resources 生命周期、空闲回收、关停         │
└───────────────────────────────┬────────────────────────────────────┘
                                │ 复用
┌───────────────────────────────▼────────────────────────────────────┐
│ internal/agenthost（唯一会话内核）                                   │
│  Host 接口 + Event + Snapshot + 队列/门禁/压缩/命令/报告/工具附件      │
└───────────────────────────────┬────────────────────────────────────┘
                                │ 复用，不复制
   runtime · cli/run · provider · session · hooks · mcp · memory · plugin · trust · compaction
```

### 3.2 包与职责

| 包 | 状态 | 职责 |
|---|---|---|
| `internal/agenthost` | 改造 | 唯一会话状态机；补 `Spec.Cwd`、`Spec.Trust`（共享单实例）、`Spec.Approver` + 全工具权限门（含子 agent 继承）、`Snapshot.Rev`、`HistorySnapshot()`、`CloseResult()`、`CancelDetailed()`、每会话资源所有权、事件/状态发布钩子；保留 `Host` 进程内接口 |
| `internal/hostapi` | 升级 v2 | 唯一 wire 契约：JSON-RPC 2.0 信封、DTO（含独立 wire History/Message、`WireContentList`、`WireAsk*`、`WireTrustDecision`）、方法/事件名、错误码、能力、schema、限制常量。**只依赖 stdlib**；移除对 `agentcore`/`provider` 的依赖；`EventMapper` 移出或退役 |
| `internal/hostwire` | 新增 | `agentcore` ↔ `hostapi` wire DTO 转换器：`ToWireMessages`/`ToWireContentList`/`ToAgentContentList`/`ToWireAskRequest`/`FromWireAskResponse`/`ToWireTrustDecision` 等；含 `Details` 降级/上限与非法 arguments 规则；**只依赖 `hostapi`+`agentcore`+`trustdecision`+stdlib**（不导入 `agenthost`），供 `hostmanager`/`hostremote` 调用（`agenthost` 不导入 `hostwire`/`hostapi`） |
| `internal/trustdecision` | 新增 | stdlib-only 叶子：三态 `Decision`（`Undecided`/`Trusted`/`Untrusted`）与 `String()`；`internal/trust` 用类型/常量别名再导出（`type Decision = trustdecision.Decision`），现有调用方编译不变 |
| `internal/hostconvert` | 新增 | `agenthost` DTO ↔ wire 转换：`WireSnapshot`/`WireState`/`WireEvent`/`WireOutcome`/`WireCloseResult`/`WireCancelResult`/`WireCompactionEvent`/`WireTelemetryEvent`/`WireQueuedPrompt`；只依赖 `agenthost`+`hostapi`+`hostwire`+stdlib，供 `hostmanager`（编码）与 `hostremote`（解码）调用 |
| `internal/toolsafety` | 新增 | `ToolSafetyOf(agentcore.AgentTool) agentcore.ToolSafetyClass`（内建类型身份校验）；只依赖 `agentcore`+stdlib（`reflect`），**不**导入 `agenttool`/`runtime` |
| `internal/hostmanager` | 新增 | 多会话管理、**lease（租约）与 subscription（原子订阅）**、SessionHub（Seq/回放环/Partial/History 投影/分页）、owner/observer、资源工厂与回收、反向请求路由、`state.changed`、会话 ID 预留、cwd/命令白名单、关停 |
| `internal/hostserver` | 瘦身 | 仅保留 NDJSON socket/pipe 的分帧、鉴权（`hello` token + 连接绑定 lease）、写队列、连接到订阅的映射；把方法路由委托给 `hostmanager`；删除 `Factory/AgentSpec/envAgent/sessionState/permissionGate/switchModel/appendTail` |
| `internal/hosthttp` | 新增 | HTTP 服务器：JSON-RPC over POST `/v2/rpc`、SSE `/v2/events`、`/v2/host`、`/v2/schema`、`/healthz`、鉴权/ticket/lease/TLS/Origin/Host/限流、SSE 保活与 subscription 重连；只做传输与安全，不含业务语义 |
| `internal/hostclient` | 改造 | 轻量客户端（仅依赖 `hostapi` + `hostpath` + stdlib）：socket 与 HTTP 两种 Dial、**lease 管理**、请求关联、通知/反向请求分发、事件队列与 `FlushEvents`、HTTP SSE 订阅/重连；不 import `agenthost` |
| `internal/hostremote` | 新增 | 把 `hostclient` 适配成 `agenthost.Host`：State 缓存（按 `Rev`）、事件泵、历史分页/重建、工具附件、Ask/Permission 回调；供 TUI 远程模式使用。依赖 `hostclient`+`hostapi`+`hostwire`+`hostconvert`+`agenthost` DTO；不进入 `hostclient` |
| ~~`internal/hosttest`~~ | 未创建（实现偏差） | 计划中的 conformance/cross-transport 共享测试包没有单独落地：三路径跨传输等价与 socket/HTTP 契约对等直接落在 `internal/hostserver/equivalence_test.go`、`equivalence_http_test.go`、`contract_parity_test.go`，TUI 本地/远程等价在 `internal/cli/tui/remote_equivalence_test.go`（见 §9.1、§9.4；验收项 TC-TUI-011 已覆盖） |
| `internal/cli/hostcmd` | 改造 | `pigo serve --http`、`pigo attach` v2、token/lease/状态文件、HTTP 启停与状态展示、cwd/命令白名单 flags |
| `internal/hostpath` | 保留 + 扩展 | 现有 socket/pipe 端点、状态/token 文件原子性；新增 HTTP 状态/token 文件辅助（不改变现有 API） |
| `internal/cli/tui` | 改造（P2/P7） | 本地 `agenthost.Host` 路径不变；**P2 增加本地 permission 确认弹层/Approver**；P7 增加远程模式（仅 `pigo attach --tui`）走 `hostremote`；工具附件与权限 UI 适配协议 |

**退役清单**：`hostserver.Factory`、`AgentSpec`、`Agent`（旧语义）、`DefaultFactory`、`envAgent`、`sessionState`、`permissionGate`、`switchModel`、`appendTail`、`hostapi.EventMapper`、`hostapi` turn 级 `Seq`、`hostapi` v1 `prompt` 长 RPC 语义、`hostapi` 对 `provider` 的导入、`hostapi` 直接复用 `agentcore.MessageList` 作为 wire 类型。

**保留复用**：`hostpath` 的 `Listen/Dial/Probe/CleanEndpoint`、Windows DACL/owner 校验、`client.detach` 握手思想、`maxReplayEvents` 的回放教训、`Server.lastIDTime` 的 ID 单调思路、`permissionTable` 的等待表语义。

### 3.3 `agenthost` 的必要改造

以下改动不改变本地 TUI 的可观察行为，**除权限默认 fail-closed 这一项**（必须与 TUI 确认弹层同一批发布，见 §8 P2），并为 manager 提供必要 seam：

1. **`Spec.Cwd`**：新增显式工作目录；为空才回退 `os.Getwd()`。`assemble.go` 的 `cwd` 改读 `spec.Cwd`。多目录会话的前提；cwd allowlist 由 manager 强制（见 §5.4）。
2. **`Spec.Trust`（共享持久化存储，不承载会话级授权）**：新增可选的 `*trust.Manager`；非 nil 时 `assemble` 直接复用，不再每 host 新建。`hostmanager` 持有一个 manager 传给所有会话，消除多实例整文件覆盖 `trust.json` 的竞态。空值时沿用装配默认（解析 cwd 的 trust，行为与旧实现一致），**不跳过权限门**。
   - **会话级授权归 `agenthost` 独有**：`alwaysApproved`（permission `Always`）与 `sessionTrusted`（`Spec.Approve` 初值、`/trust once`）是 `agentHost` 的 `stateMu` 字段，**绝不调用 `trust.Manager.SetSessionTrust`/`IsTrusted`**（该 manager 的 session map 按目录全局共享，会让同 cwd 其他会话/HTTP 会话被静默放行）。**`Spec.Approve` 只在构造期作为初值写入 `sessionTrusted`，此后所有判定（含 `wireHooks`）只读 `sessionTrusted`/`alwaysApproved`/持久化决策，不再回读 `h.spec.Approve`**。权限判定只查询 `mgr.NearestTrustDecision(cwd).Decision == trust.Trusted`（持久化决策）或本会话 `sessionTrusted`/`alwaysApproved`。
   - **owner 变化清理**：manager 在 owner lease 释放/接管时调用 `Host.ClearSessionGrants()`（新增本地 seam），**职责写死（无参数、语义唯一）**：**无条件**清空本会话 `sessionTrusted` 与 `alwaysApproved`，并**重新解析 hooks 集合并重建 dispatcher/`onEvent` 链**（按清空后的 `sessionTrusted || 持久化 Trusted` 重新 `run.ResolveHookSet`/`run.BuildDispatcher`），同时**重建 command catalog**（`buildCommandSurface`/`commandCatalogOf`，`ProjectTrusted` 改为 `sessionTrusted || 持久化`；在短 `stateMu` 临界区替换 `commandCatalog`，使 `session.commands` 不再暴露旧 trusted 下的 project tier 命令/模板）；**不重发 `SessionStart`、不换 binding/history、不换 `epoch`/`Seq`/`ViewRev`**；
   - **策略转换串行化与锁序（实现可行性写死）**：`agentHost` 新增内部 `policyMu sync.Mutex`（**权限门从不获取 `policyMu`**），仅用于串行化 `SetDenySideEffects`、`ClearSessionGrants`、`/trust on|off|once`、`switchSession` 清授权等策略转换；锁序固定 `policyMu → stateMu`。状态字段（`denySideEffects`/`sessionTrusted`/`alwaysApproved`）只在**短 `stateMu` 临界区**内更新；hooks/catalog 重建**必须在释放 `stateMu` 之后**（仍可持有 `policyMu`）执行并安装——因为现有 `wireHooks` 会自行 `stateMu.Lock()`，`buildCommandSurface` 注释明确要求 `stateMu` 已释放（磁盘 I/O），**禁止**持 `stateMu` 调用它们（否则自死锁或持锁做 I/O）；**不得**给无参 `ClearSessionGrants()` 增加“按调用方保留 `sessionTrusted`”的分支语义（`/trust once` 走同一 `policyMu` 下的私有转换辅助）。**在飞 run 窗口写死**：`run.InstallSeams` 的 tool seams 捕获启动时的 dispatcher，重建的 hooks 对之后的 run 生效，已启动 run 的剩余工具调用保留旧 dispatcher 至该 run 结束（owner 接管仅在 idle 允许，故新 owner 不会遇到该窗口；同会话运行中 `/trust off` 的收敛发生在下一 run）；**pending reminder 清理写死**：重建 hooks 同时丢弃旧 hooks 的 `SessionStart` 注册的 pending one-shot reminder（保留 todo/goal 等非 hook provider；`ReminderRegistry` 增加按来源/名称移除或 host 单独持有 hook one-shot，不得把旧 trusted project hook 的 `additionalContext` 带入新 owner/非 trusted 上下文）；无 owner 的 ownerless 会话也不保留旧 owner 的授权。**接管（含 HTTP owner 接管本地 `--approve` 创建的 ownerless 会话）后不得从 `Spec.Approve` 复原 `sessionTrusted`**，已按 trusted 解析的 project hooks 必须随 hooks 重建而失效；本地单进程 TUI 无 owner 变化，行为不变。
   - **`/trust` 命令**：`on`/`off`/`status` 照旧读写共享持久化决策（仅本地 socket，HTTP 永不暴露）；host 侧 `on`/`off` **只调用 `mgr.SetDecision`**，不再调用 `mgr.SetSessionTrust`/`mgr.ClearSessionTrust`（host 进程内该 session map 恒空；白盒断言其长度/内容不变）；写入持久化决策后调用 `Host.ClearSessionGrants()`（清会话授权、重建 hooks 与 command catalog；`/trust on` 后因持久化 Trusted 生效，`/trust off` 后失效；不重发 `SessionStart`、不换 binding/epoch/Seq/ViewRev）；`once` 改为设置当前会话的 `sessionTrusted`（不写 `trust.Manager.session`，不影响同 cwd 其他会话）：在同一 `policyMu` 串行转换内，于**一个 `stateMu` 临界区**完成“清空 `sessionTrusted`/`alwaysApproved`（丢弃旧 one-shot）→ 置 `sessionTrusted=true`”，**释放 `stateMu` 后**重建 hooks/catalog，再短 `stateMu` 临界区安装（不与 owner 释放的 `ClearSessionGrants()` 交错；不得给无参 `ClearSessionGrants()` 附加“按调用方保留 `sessionTrusted`”的分支语义）；**置位在清理之后**；不重发 `SessionStart`、不换 binding/epoch/Seq/ViewRev；结果 `sessionTrusted=true`、`alwaysApproved=false`、hooks/catalog 按 trusted 解析。快照 `TrustInfo` 增加 `SessionTrusted`/`AlwaysApproved`（或等效有效态）供 UI 展示。
3. **`Spec.Approver` 与权限门**：
   ```go
   type PermissionRequest struct {
       CallID, ToolName string
       InputPreview     string // 由**最终** call.Arguments 经 trust.ToolCallSummary 截断得到的单行摘要，供 UI 展示
       Cwd              string
   }
   type PermissionDecision struct { Allow bool; Always bool }
   type Approver interface {
       ApproveTool(ctx context.Context, req PermissionRequest) (PermissionDecision, error)
   }
   ```
   - **超时与等待**：`Spec.PermissionTimeout`（0=默认 60s；负值=不设超时，等待到应答/断线/取消；正值为显式值）与 `Spec.AskTimeout`（0=默认 300s；负值=不设超时；正值为显式值）分别约束 Approver 与 Prompter 的等待；宿主用派生 `context.WithTimeout` 调 Approver，ctx 取消/超时即拒绝。wire `permission.request.timeoutMs`/`ask.request.timeoutMs` 是服务端下发的单次生效值（默认来自上述配置，受服务端最大值限制；`0` 仅当配置为负值时表示不设超时）；客户端只展示，不可覆盖。`hello.limits.permissionTimeoutMs`/`askTimeoutMs` 是服务端本次配置的生效默认/最大上限值（负值配置 → `0`；0/缺省 → 60000/300000）。`pigo serve --permission-timeout` 写 `Spec.PermissionTimeout`（0 取默认 60s；v1 的 `0=无限等待` 在 v2 改为负值；写入 CHANGELOG）；`--ask-timeout` 写 `Spec.AskTimeout`（新增 flag，见 §7.3）。
   - **安装位置（两段式，防止 hook 改写参数绕过审批）**：`run.InstallSeams` 的 `BeforeToolCall` 链负责 hooks（PreToolUse 的 block/`updatedInput` 参数改写）；权限门**不**装在同一条 `BeforeToolCall` 链上，而是装到新的 `agenttool.ToolExecutorConfig.AuthorizeToolCall` seam，签名固定为 `agentcore.AuthorizeToolCallFunc = func(ctx context.Context, call agentcore.AgentToolCall, tool agentcore.AgentTool) *agentcore.BeforeToolCallDecision`。执行器先完成 `BeforeToolCall`、应用 `UpdatedInput` 并重新通过 schema 校验，再把**最终 `call.Arguments` 与已解析的 `tool`** 传给 `AuthorizeToolCall`，之后才执行工具。**挂载点写死**：调用发生在 `prepareToolCall` 成功返回之后、`OnToolCall` 附件注册与 `ToolExecutionStartEvent` 发出**之前**（`internal/agenttool/tool_executor.go` 中当前 `prepareToolCall` 返回后立即 `OnToolCall` 注册附件与 `defer att.End()`、随后发 `ToolExecutionStartEvent`）；因此被拒绝的调用不注册附件、不发出 `tool.start`、不可 `tool.attach`。**拒绝/短路收尾写死**：所有“调用从未开始”的路径——未知工具、`prepareArguments` 失败、schema 校验失败、`BeforeToolCall` block、`AuthorizeToolCall` block——一律按 `finalizeToolCallWithoutEnd` 收尾（不注册附件、不发 `tool.start`、也**不发 `tool.end`**），工具错误结果消息照常返回、模型可继续；不得走 `finalizeToolCall` 产生孤立 `tool.end`（`internal/agenttool/tool_executor.go:65-71` 的 `prep != nil → finalizeToolCall` 需改为 `finalizeToolCallWithoutEnd`，相关旧测试同步更新）。因此审批看到的永远是最终生效的参数与已解析的工具对象；PreToolUse hook 在批准后改写参数不再可能。回调返回的 `UpdatedInput` 被忽略（参数改写只允许 `BeforeToolCall`）；`PermissionRequest.InputPreview` 由最终参数经 `trust.ToolCallSummary` 计算。`buildConfig` **必须在 `if b.dispatcher != nil` 之外无条件安装**该 `AuthorizeToolCall`（当前 `run.InstallSeams` 只在有 dispatcher 时调用）；无 dispatcher 时同样生效。
   - **工具解析**：执行器只解析一次 `ToolRegistry.Get(call.Name)`。未注册/`Get` 失败 → 在 `prepareToolCall` 即返回 `unknown tool` 错误结果，**不调用** `AuthorizeToolCall`/`Approver`、不执行工具；`Get` 成功则把**同一个 `tool` 对象**传给 `AuthorizeToolCall` 并用于执行，回调**不**按名字重查以免 TOCTOU。`ToolSafetyOf(nil)` 仍防御性返回 `side_effect`（供单测/未来路径）。
   - **判定谓词（默认拒绝，按工具身份而非名称）**：`trust.SideEffectTools` 只含 `bash/write/edit`，不足以覆盖 MCP/plugin/未知工具，且按名称匹配会被同名工具绕过。新增可选接口与判定：
     ```go
     // agentcore:
     type ToolSafetyClass string
     const (
         ToolSafetyReadOnly   ToolSafetyClass = "read_only"   // 只观察/询问，不改 host 或会话状态
         ToolSafetySession    ToolSafetyClass = "session"     // 只改会话内编排状态，无 host/进程/文件副作用
         ToolSafetySideEffect ToolSafetyClass = "side_effect" // host 文件/进程/网络写或未分类
     )
     type ToolSafety interface { Safety() ToolSafetyClass }
     type AuthorizeToolCallFunc func(ctx context.Context, call AgentToolCall, tool AgentTool) *BeforeToolCallDecision
     // agentcore 只提供 NormalizeToolSafety：未知/空值返回 side_effect。
     // internal/toolsafety（新增的叶子适配包，仅 import agentcore + stdlib；不 import agenttool/runtime）实现：
     //   func ToolSafetyOf(tool agentcore.AgentTool) ToolSafetyClass
     ```
     `ToolSafetyOf` 只信任「内建具体类型」上的 `Safety()`：取 `reflect.TypeOf(tool)`，若为指针先 `Elem()` 解引用（Go 的 `Type.PkgPath()` 对指针类型返回空串，必须先解引用），再同时校验 `t.PkgPath()` 等于 `"github.com/roberChen/pigo/internal/agenttool"` 或 `"github.com/roberChen/pigo/internal/runtime"`（限定符字符串比较，不 import 这两个包），然后做接口断言并 `NormalizeToolSafety`。`tool` 为 nil 时返回 `side_effect`。**身份判定看的是动态具体类型**：外部类型（即使在外部包里嵌入 `*agenttool.ReadTool` 从而提升了 `Safety()` 方法）其动态类型不在上述包内 → `side_effect`；MCP、plugin、`agent/tools.go` 的 `customToolAdapter`、自定义/未知工具同样一律 `side_effect`，同名（`read`/`webfetch`/`todo`/`bash`）不豁免。未来若在内建包内新增包装器，必须在包装器类型上显式实现并转发被包装工具的 `Safety()`，否则默认按 `side_effect` 处理（测试覆盖）。
     每个内建工具在自身类型上实现 `Safety()`（单一事实来源，不再维护按名称的 map，避免与工具集合漂移）。**完整内建分类表（以实现与穷举测试为准）**：
     | 分类 | 内建工具（JSON 名）与具体类型 | 说明 |
     |---|---|---|
     | `read_only` | `read`(`*agenttool.ReadTool`)、`view_image`(`*agenttool.ViewImageTool`)、`grep`(`*agenttool.GrepTool`)、`find`(`*agenttool.FindTool`)、`ls`(`*agenttool.LsTool`，当前未注册进 `BuiltinToolsIn`)、`webfetch`(`*agenttool.WebFetchTool`)、`websearch`(`*agenttool.WebSearchTool`)、`pigo_config`(`*agenttool.ConfigTool`)、`bash_jobs`(`*agenttool.BashJobsTool`)、`question`(`*agenttool.QuestionTool`) | 不写用户文件/进程/网络，也不改会话状态。`question` 只经 `Prompter` 询问操作员，不走 `Approver`。`read`/`view_image`/`webfetch`/`websearch` 的信息暴露风险由角色与 token 边界承担（见 §7）。**不存在独立的 `glob` 工具**（glob 只是 `grep`/`find` 的参数）。 |
     | `session` | `todo`(`*agenttool.TodoTool`)、`bash_output`(`*agenttool.BashOutputTool`，推进 job 已读游标)、`schedule_create`/`schedule_list`/`schedule_delete`(`*agenttool.scheduleCreateTool` 等)、`goal_complete`/`goal_blocked`(`*agenttool.GoalCompleteTool`/`*agenttool.GoalBlockedTool`)、`task_output`(`*runtime.TaskOutputTool`)、`task` 与配置定义的子 agent 工具（`*runtime.SubAgentTool`，`task` 由 `runtime.NewTaskTool` 构造） | 只修改会话内 todo/提醒/goal/job 注册表、推进背景 job 已读游标或派生本次会话的子 agent；不直接产生 host 文件/进程副作用。豁免批准，但 `--http-deny-side-effects` 下仍拒绝（非只读）。子 agent 的每次工具调用必须再过同一个门；进程隔离子 agent 未实现转发前 fail-closed（见下）。 |
     | `side_effect`（需批准） | `bash`(`*agenttool.BashTool`)、`kill_bash`(`*agenttool.BashKillTool`)、`write`(`*agenttool.WriteTool`)、`edit`(`*agenttool.EditTool`)、`memory_search`(`*agenttool.MemorySearchTool`，首次查询以 `ReconcileFirst` 懒写 pigo 自有记忆索引)；以及所有未通过内建身份校验或未实现 `ToolSafety` 的工具（MCP 含 resource/prompt、plugin、`agent` SDK 自定义工具、未知/同名 stub） | 未信任且无会话授权/Approver 时阻断；同名内建名不构成豁免。 |
     工具集合各来源核对：`run.BuiltinToolsIn`（read/view_image/write/edit/grep/find/bash/bash_output/kill_bash/bash_jobs/todo/question/webfetch/websearch）+ `SetupEnv` 追加内建（memory_search、pigo_config、schedule_*、task_output、task/自定义 agent）+ `runtime.NewTaskTool` + goal run 追加（goal_complete/goal_blocked）；另有已声明未注册的 `agenttool.LsTool`。plugin/扩展/MCP 工具是外部类型，动态类型不在内建包 → 一律 `side_effect`，不属内建分类表。新增内建工具必须实现 `Safety()` 并加入穷举测试。
   - **实时读取写死**：权限门（`AuthorizeToolCall` 闭包）**每次工具调用**都在短 `stateMu` 临界区实时读取当前 `denySideEffects`、`sessionTrusted`、`alwaysApproved` 与持久化决策，**不得**按 run 捕获这些值的快照，也**不得**获取 `policyMu`（否则会被 `stateMu` 外的 hooks/catalog 重建阻塞）；仅 hooks `dispatcher`（及其 tool seams）按 run 捕获、在飞 run 保留旧 seams 至该 run 结束。因此 owner 释放在 run 启动之后发生时（以及重建暂停期间），后续工具调用立即看到新的 `denySideEffects`/会话授权并返回拒绝，不阻塞于重建。
   - 判定顺序（**写死，互斥短路**）：
     1. `ToolSafetyOf(tool) == read_only` → 放行（不经 Approver；`--http-deny-side-effects` 下仍可用）；
     2. 若本会话**当前运行期策略** `denySideEffects == true`（初值来自 `Spec.DenySideEffects = 服务端 --http-deny-side-effects`，由 manager 在 owner 取得/释放时通过本地 seam `Host.SetDenySideEffects(bool)` 切换：HTTP owner/ownerless → flag 值、本地 owner → false，见 §5.4）且分类不是 `read_only`（含 `session` 与 `side_effect`）→ **直接阻断**（不发起 permission 请求；即使本会话已授权/`always`/持久化已信任，owner 也不能放宽只读限制）；
     3. `ToolSafetyOf(tool) == session` → 放行（会话内编排豁免批准，仍受步骤 2 约束）；
     4. 本会话 `sessionTrusted || alwaysApproved` 或持久化 `mgr.NearestTrustDecision(cwd).Decision == trust.Trusted` → 放行（持久化信任只绕过审批，**不能**绕过步骤 2 的 `denySideEffects`；ownerless 且 `denySideEffects=true` 时步骤 2 已直接阻断）；
     5. 否则调 `Approver`（受 `Spec.PermissionTimeout` 约束）：`Allow=true` 放行，`Always` 设**当前会话** `alwaysApproved`（不写 `trust.json`，不调用 `trust.Manager.SetSessionTrust`）；无 Approver、超时、取消、owner 控制流不可达且首开窗口/重连宽限已耗尽（socket EOF 或 lease 释放立即视为不可达）、Approver 返回错误 → **阻断**，返回带解释文案的 `BeforeToolCallDecision{Block:true}`（与 `hostserver.denyMessage` 一致）。**HTTP SSE 短暂断流但仍在 `reconnectGrace` 内不视为不可达**（继续排队，见 §4.7/§5.2）。
     `Spec.Approve` 只在构造期置本会话 `sessionTrusted`（仅覆盖本会话，不影响同 cwd 的其他会话；不写持久化状态）；**HTTP 传输创建的会话 `Spec.Approve` 必须为 `false`**，且 owner 变更/接管清空后不得复原（`--approve` 不作用于 HTTP，见 §3.4 `SpecFactory`）；未知 `ToolSafetyClass` 值按 `side_effect` 处理。
   - **会话级授权生命周期（写死，单一 seam + 三种调用形态）**：
     - **`ClearSessionGrants()` 无参数、语义唯一**：无条件清空 `sessionTrusted` 与 `alwaysApproved` → 按 `sessionTrusted || 持久化 Trusted` 重建 hooks 集合与 command catalog → 丢弃旧 hooks 的 pending `SessionStart` one-shot；**不重发 `SessionStart`、不换 binding/history、不换 `epoch`/`Seq`/`ViewRev`**；不得按调用方特判“保留 `sessionTrusted`”。
     - **owner lease 释放/变更/接管**：在 `policyMu` 下先 `SetDenySideEffects(...)`（按 §5.4，短 `stateMu` 置 deny）并 `ClearSessionGrants()`（短 `stateMu` 清空两项授权、`stateMu` 外重建 hooks/catalog），完成后才对外标记 ownerless；不得先清授权后设 deny；**禁止持 `stateMu` 重建**。
     - **`/trust off`**：写入持久化 Untrusted 后调用 `ClearSessionGrants()`（结果两者皆 false、hooks/catalog 非 trusted）。
     - **`/trust on`**：写入持久化 Trusted 后调用 `ClearSessionGrants()`（结果两者皆 false，但持久化 Trusted 使 hooks/catalog 重新 trusted；不重发 `SessionStart`、不换 binding/epoch/Seq/ViewRev）。
     - **`/trust once`**：在**同一次 `policyMu` 串行转换**内，于一个短 `stateMu` 临界区先清空 `sessionTrusted`/`alwaysApproved`（丢弃旧 one-shot）再置 `sessionTrusted=true`，**释放 `stateMu` 后**重建 hooks/catalog（结果 `sessionTrusted=true`、`alwaysApproved=false`、hooks/catalog trusted）；**置位必须在清理之后**；整个转换与 owner 释放/接管的 `ClearSessionGrants()` 互斥（不交错）；不得反向、不得给无参 `ClearSessionGrants()` 加保留分支。
     - **`/new` 与 `/resume` 的 `switchSession`**：**不调用重建 hooks 版的 `ClearSessionGrants()`**（避免与 `switchSession` 自身的 hooks 重建/`SessionStart` 重复或顺序错位）；必须在 `h.wireHooks` **之前**清空 `sessionTrusted` 与 `alwaysApproved`（新会话不继承旧授权），由 `switchSession` 正常路径构建新 binding/reminders、`wireHooks` 按清空后的信任解析 hooks 并 `SessionStart` 恰好一次；顺序写死：清授权 → 新 binding + 新 reminder registry → `wireHooks`。
     - **在飞 run**：按上条保留启动时捕获的旧 tool seams/dispatcher 至该 run 结束；权限门闭包不缓存策略（见下）。
     - 持久化 `trust.Manager` 的 session map 不参与判定、也不算可写状态。
   - **子 agent 继承**：在 `internal/cli/run/agents.go` 的 `agentBuildContext` 增加显式字段 `authorize agentcore.AuthorizeToolCallFunc`；`agentPlan.spec` 的 `factory` 新建子 `RunConfig` 时把它赋给 `cfg.Batch.ToolExecutorConfig.AuthorizeToolCall`（与父 run 同一闭包、同一会话授权/Approver）；hooks 仍走 `InstallToolSeams`（`BeforeToolCall`）。`ChildToolSetIn` 保持现有减集（排除 `task`/`question`）但保留其他完整工具集；子 agent 的 bash/write/MCP/plugin 调用同样询问并只被 owner 作答。**进程隔离子 agent**（`--subagent-rpc`）在父/子 RPC 尚未支持权限转发前，子进程必须在 `internal/cli/headless/subagent_rpc.go` 的 `RunConfig` 上安装同一 `ToolSafetyOf` 驱动的 fail-closed `AuthorizeToolCall`：仅 `read_only` 放行，`session` 与 `side_effect` 一律拒绝并说明；转发实现后改为走父 host 的 owner pending 表。对应测试见 TC-PERM-016/017/026。
   - **TUI 行为**：TUI 本地在 P2 一并实现 `Approver` 弹层（允许/拒绝/本会话允许）；`--approve` 走 `Spec.Approve`（本会话 `sessionTrusted`），agenthost/TUI 路径不再用共享 `trust.Manager.SetSessionTrust` 作为会话授权（REPL/headless 保持现状，不在本 spec 改动范围）；`/trust on|off` 仍写共享持久化决策，`/trust once` 改由 host 设置当前会话 `sessionTrusted`（`trust.RegisterCommand` 需接受 host 的会话级回调或由 host 自己注册命令）；`wireHooks` 的 hooks 信任判定改为 `sessionTrusted || 持久化 Trusted`（`Spec.Approve` 已作为构造期初值写入 `sessionTrusted`，不得再直接参与判定），不再调用 `trust.Manager.IsTrusted`（它读共享 session map）；HTTP 接管本地会话时因 `ClearSessionGrants()` 清空 `sessionTrusted` **并重建 hooks**，已按 trusted 解析的 hooks 失效、判定转为非 trusted。**hooks 信任入参统一由 host 注入**：`run.Reloader`/`run.Reload` 的 `ResolveHookSet` 与 `internal/cli/run/agents.go` 的 `InheritHooks` 不得再隐式调用 `run.Trusted(cwd)`，改由 host 提供 `sessionTrusted || 持久化 Trusted`（`ReloadSettings.HookTrusted` / `agentBuildContext.hooksTrusted`，均为 `*bool`：**nil = 未指定回退 `run.Trusted(cwd)` 旧行为**，避免 REPL/headless/旧 hostserver 等调用方因零值静默关闭 project hooks；`agenthost` 必须显式传非 nil，值来自 `sessionTrusted || 持久化`）；需同步审计的其余 `ResolveHookSet` 调用方：`internal/cli/repl/repl.go:252`（保留其 `trust.IsTrusted` 计算并显式传入）、`internal/cli/headless/headless.go:111`、`internal/cli/headless/subagent_rpc.go:131`、`internal/hostserver/runner.go:245`、`internal/cli/run/config_info.go:362`、`internal/cli/run/live_config.go:46`（可显式传 `run.Trusted(cwd)` 或留 nil 回退，结果不变）；`run.Trusted(cwd)` 仅允许上述 non-agenthost 调用方显式使用或作 nil 回退，agenthost 路径禁止；`internal/agenthost/commands.go` 的 `ProjectTrusted` 同样改为 `sessionTrusted || 持久化 Trusted`。若宿主未提供 Approver 且未信任，副作用工具拒绝并提示 `/trust`（写入 CHANGELOG）。
4. **`Snapshot.Rev` 与 `OnSnapshotChanged`**：`agentHost.rev` 是 `stateMu` 下的**单一单调计数器**，`publishSnapshotLocked`（未 frozen 时）与 `publishLocked`（`Notice`/`QueueUpdate`/`ReloadNotice`）各递增一次；**frozen 后 `publishSnapshotLocked` 早退，不再递增 `rev`、不再产生新 `state.changed`**；`Snapshot.Rev` 取发布时的 `h.rev`，是 wire `State.Rev` 与 `state.changed.rev` 的**唯一来源**（manager 不自行维护 Rev）；事件帧 `rev` 同样取自 `h.rev`。两类 `rev` 共享计数器但**分属不同命名空间**：客户端对 `State.Rev`/`state.changed.rev` 做单调去重，对事件帧 `rev` 做同类单调去重，**不得跨类比较**。`Spec.OnSnapshotChanged func()`（非阻塞信号，可选）在发布末尾调用，manager 去抖 50ms 后发 `state.changed`。`SubAgentsSnapshot` 版本保持原语义，wire 另带 `subAgentsVersion`。
5. **历史/视图恢复 seam（解决运行中 `SessionView` ErrBusy，且与事件共享唯一有序边界）**：
   - 新增内部事件 `ViewChanged{History agentcore.MessageList, Complete bool, ViewRev uint64}`：只发给 Hub（映射表标为本地/内部，不产生 wire 帧、不占 Seq、不回放给客户端）。**任何使已提交历史内容实际改变的路径（含 `replayPrefix` 更新、binding 切换导致消息列表变化时；binding 切换本身不是充分条件）**都必须在 `stateMu` 内深拷贝已提交历史、递增 `ViewRev` 并同步投入 `events` 通道（与公开事件同序），且**先于**对应公开帧：
     - bind/重装/`switchSession` 后（历史内容实际改变时）；`reload` 仅更换 binding 而消息列表未变时**不**发 `ViewChanged`、不递增 `ViewRev`、旧 `historySnapshotId` 偏移不受影响；
     - **在 `turn.go` 追加用户消息之后、`runtime.StartRun` 之前**（此时 `run.started` 帧已按现有顺序先发出；被 UserPromptSubmit hook 阻断的 prompt 不追加用户消息、不发 `ViewChanged`，只在 `Done{Err}` 结束）；
     - 每个 `TurnEnd` 回调内、**在 `TurnEnd` 帧发出之前**（此时助手消息与工具结果已追加）；
     - `settleCompaction` 成功后、**在 `Compaction` 帧发出之前**（自动压缩）；
     - **手动 `Host.Compact` 成功应用（`res.Applied`）时**：必须先替换 `b.agentCtx.Messages` 并发送 `ViewChanged`，**再**发 `Compaction` 帧（现有 `internal/agenthost/compact.go:189` 先 `b.onEvent(res.Event)`、`:199` 才 `b.agentCtx.Messages = res.Messages`，实现必须调整为“先更新 history + 发 `ViewChanged`，再发 `Compaction` 帧”）；**`NoOp` 路径保持现状：仍发 `Compaction` 帧，但不改历史、不发 `ViewChanged`、不递增 `ViewRev`**；失败同样不改历史、不发 `ViewChanged`；
     - **手动 `Host.Rebuild` 成功时**：在替换 `b.agentCtx.Messages`（`compact.go:241`）后、返回 `RebuildResult` 前必须发 `ViewChanged`（Rebuild 无公开 `Compaction` 帧；可用同一内部 `ViewChanged` 帧，不需要新 wire 事件）；失败/`NoOp` 不改历史；
     - run 结束后、**在 `Done` 帧发出之前**。
     Hub 在任意 wire `seq` 处的 history 因此精确等于该 seq 之前已提交的消息，无需轮询、无竞态；例外是 `run.started` 所在 `seq`：此时用户消息尚未提交（在 hook 通过后追加），用户提示由 `run.started.content`/`partial.userPrompt` 表达，随后的 `ViewChanged` 才把它写入 history。
   - 新增只读 seam `Host.HistorySnapshot() HistorySnapshot{History, Complete, ViewRev}`（`stateMu` 下返回深拷贝）；只用于**无运行中 run** 时的初值（会话创建、idle 接管、从 store 恢复）与本地调用方。运行中的 history 一律来自 Hub 已消费的 `ViewChanged`。
   - `Host.SessionView()` 保持 idle-only（忙时 `ErrBusy`）；wire 运行中重建只使用 Hub 的 `history` + `partial`，不再调用 `SessionView`。
   - Hub 用不可变 history 快照提供分页（`session.history`）：`historySnapshotId` 绑定某个 `ViewRev` 的不可变切片（默认最多 32 份、TTL 5 分钟，均可配；按 LRU 淘汰、会话最终化/移出注册表或 `host.shutdown` 时清理（`closing` 期间仍保留以支持分页读取）；`session.resume` 替换订阅**不**清理旧快照），页内偏移跨 turn/压缩保持稳定。`Partial` 只表示**当前未完成 run**，由 Hub 从有序事件派生（`run.started{userPrompt/content}` → `text.delta`/`thinking.delta`/`tool.start`/`tool.end`/`turn.end`），不重复保存已提交 turn；完成 turn 随 `ViewChanged` 进入 history（先后顺序：`ViewChanged` → `TurnEnd` 帧）。
5a. **结构化 prompt 内容 seam（实现 D15）**：
   - `SubmitRequest` 增加 `Content agentcore.ContentList`（可选）；**不引入** `RawContent` 标志，结构化路径由 `Content` 非空判定。当 `Content` 非空时，`Submit` **跳过** `ui.BuildUserContent` 与图片路径解析，直接深拷贝使用 `Content`；`Raw`/`Display` 不拼入消息内容（`Display` 仅用于队列/UI 展示，缺省时回退 `Raw`）。若同时携带 `Skills`，先由 host 按现有 `<skill ...>` 框架生成技能文本（与 `ComposePrompt` 同一渲染，不拼接 `Raw`、不调用图片解析），作为独立 text 块前置到 `Content` 之前，再追加 `Content` 块。`QueuedPrompt.Content` 保持该结构化内容并在排队/自动 reload/恢复路径原样传递（不重新解析）。
   - 当 `Content` 为空时：本地调用方仍用 `Raw`（保留 `ui.BuildUserContent` 的 `![...](path)`/`@image:path` 行为）；wire 路径**绝不**走此分支——manager 把 `session.prompt.text` 作为**单个纯文本块**（再前置技能块）先构造出非空 `Content`，再调用 `Submit`。`session.prompt` 的 `text` 与 `content` 至少一个非空，否则 `INVALID_PARAMS (-32602)`；两者同时提供时 `text` 仅作展示/摘要，不追加到消息内容（除非 `content` 自身含 text 块）。
   - wire 路径把 `session.prompt.content` 经 `hostwire.ToAgentContentList` 转成 `agentcore.ContentList` 后以 `SubmitRequest.Content` 提交；`SubmitRequest.Content` 需深拷贝，避免调用方之后修改；`Display` 取 `session.prompt.display`，缺省时取 `text`（若为空再取 `content` 的首个文本块摘要）。
   - `manifest`/`SubmitResult` 不变；`history`/`TurnEnd` 会回显该 user message 的 `WireContentList`（图片内联/大小受上限）。
   - 测试：本地路径语法仍读图；wire 路径对相同文本不读 host 本地文件、只接受内联块；技能块为独立前置块且顺序固定（TC-PROMPT-* / TC-SEC-011/016/017）。

6. **关闭与取消 seam**：
   - `Host.Close(ctx)` 保留；新增 `Host.CloseResult() CloseResult`（在 finalizer 完成后有效；`CloseResult{SaveWarning error, PersistErr error, ResumeHint string, Closed bool}` 或等价结构；wire `WireCloseResult.saveWarning` 由 `PersistErr`（优先）或 `SaveWarning` 转 `WireError`，两者都非空时以 `PersistErr` 为 `saveWarning`；`Closed` 映射 `ok`，`ResumeHint` 映射 `resumeHint`；本地调用方仍可分别读取 `PersistErr`/`SaveWarning`），供 `session.close`/`host.shutdown` 返回 `saveWarning`，避免 close 期间 `Done` 被 drainer 丢弃导致信息缺失。
   - 明确 grace 事实：`agenthost` 只对 `/sh` 与 jobs 有界（默认各 `2s`，`Spec.Graces`），对 run/maintenance 的等待**无界**；overall close 超时由 manager 的 ctx/`SessionCloseGrace`（建议默认 15s，可配置）控制。TUI 的 `closeGrace=13s` 仅是前端等待预算，不是 agenthost 语义。超时返回 `ERR_DEADLINE (1008)`，会话保持 `closing`，最终化在后台继续，重试 `session.close` 等待结果；不要承诺“超时后立即释放 ID”。
   - 新增 `Host.CancelDetailed() CancelResult{Stopped bool, Running bool, Operation string, RunID string}`（或等价 seam），从 `stateMu` 内读取当前 run/maintenance 的真实状态并取消；`Operation` 枚举固定为 `run`/`compact-attempt`/`rebuild`/`shell`/`reload`/`mcp`/`fetch`/`new-resume`（与 §4.3 一致，空串表示无活动操作）；与展示投影 `Snapshot.Operation` 的映射写死：`run`←`prompt`/`auto-compact`；`shell`←`Snapshot.ShellBusy`（`Snapshot.Operation` 无 `shell` 值）；`reload`←`reload`/`auto-reload`；`compact-attempt`/`rebuild`/`mcp`/`fetch`/`new-resume` 1:1；`idle`/`attempts-between` → 无活动操作；`Stopped=true` 表示确有可取消操作被取消、`Running=true` 表示操作仍在收尾；wire `session.cancel` 不依赖“仅作展示”的 `Snapshot.Operation`。不再暴露虚构的 `turnId`。
7. **每会话资源所有权**：
   - `SpecFactory` 为每个会话构造独立 `Tools`、`MCP`、`Plugins`、`Memory`、`Shell`、`SubAgentJobs`、`Reloader`、`SessionStore`，以及共享的 `Trust`；禁止把一个 `Tools` 切片实例交给两个 `agentHost`（会共享 jobs 注册表；`deliverCompleted` 不按会话过滤）。
   - 资源归属写死：`Spec.Tools`/`MCP`/`Plugins`/memory/`Shell`/`SubAgentJobs`/`SessionStore` 均为**每会话独占**并由 `agenthost.Close` 负责关闭（不新增 `Spec.Resources`/`CloseResources`）；跨会话共享的只有 `Spec.Trust`（持久化决策）、`Approver`/`Prompter` 与无状态的 provider client。manager 让每会话独立打开资源，避免关一个会话影响全体。
   - 修复/隔离 `SubAgentJobs.deliverCompleted`：把 jobs 注册表变为会话私有，或让 `deliverCompleted` 按 session 过滤；测试两会话并发子 agent 不串报告（TC-LIFE-004）。
8. **事件与状态发布钩子（只增加观察，不改变语义）**：
   - `events` 通道保持现有 `eventChanCap=64` 阻塞语义（TUI 快路径不变）；manager 的 hub 在独立 goroutine 里排空，且 hub 自身写队列/回放不阻塞该 goroutine。
   - `txQueueSoftLimit` 的 `QueueUpdate` 折叠保持显示语义；wire 上 manager 只对真正收到的事件分配 Seq，因此折叠只造成 `Rev` 跳跃，不造成 Seq 空洞（测试 TC-SEQ-009/016）。
   - `Close` 的 `ErrCloseTimeout`、`ResumeHintBeforeClose` 保留（`ResumeHintBeforeClose` 是本地 seam，wire 经 `CloseResult.ResumeHint`→`session.close.resumeHint` 映射，不列入映射守卫的本地白名单）；manager 在 `session.close`/`host.shutdown` 中复用最终化逻辑。
   - 事件字段补齐：`agenthost.RunStarted` 增加 `Content agentcore.ContentList`（用户消息的结构化内容，深拷贝），`agenthost.CompactionStart` 增加 `Reason string`/`TokensBefore int`（来源 `agentcore.CompactionStartEvent`，见 `event.go:147-157`）；二者由 `hostconvert` 映射到 wire `run.started.content`/`compaction.start.reason/tokensBefore`。
9. **`Prompter` 泛化与关联**：保留 `Prompter.Ask`（question 工具）；manager 实现一个 `Prompter`，把 Ask 变成反向 JSON-RPC 请求；权限走 `Approver`。TUI 本地的 `channelPrompter` 不变。wire 关联字段由 manager 生成随机 `requestId`；不依赖 `AskRequest`/`Approver` 签名提供 runId/turnId（如需展示可读字段，由 manager/hub 当前状态补充，不作为安全键）。
10. **`Spec` 不新增 wire 字段**：`Cwd`、`Trust`、`Approver`、`Approve`、`PermissionTimeout`、`AskTimeout`、`MaxDetailsBytes`、`Graces`、`DenySideEffects`（构造期初值按会话传输设置：HTTP 传输会话 = `--http-deny-side-effects` 值，本地 socket 会话 = `false`；运行期经本地 seam `Host.SetDenySideEffects(bool)` 随当前 owner 传输/ownerless 切换：HTTP owner 或 ownerless → flag 值、本地 owner → false；manager 必须在任何 `session.create`/`session.resume` 返回前完成该 seam 调用（`policyMu` 下，按 §3.3 锁序），本地会话创建后立即调 `bash`/`todo` 不受 deny 影响）、`OnSnapshotChanged` 都是进程内构造输入；远端只能通过 `SessionConfig` 选择 cwd/model/provider 名称等安全可序列化字段，由 `SpecFactory` 在服务端解析凭据、工具策略与装配。**远端不得提供 `Spec.Provider`/`Tools`/`MCP`/`Plugins`/`APIKey`/`Trust`。**

### 3.4 多会话 `hostmanager`

`hostmanager` 是 host 进程的唯一业务入口，负责：

- **会话注册表**：`map[sessionID]*Session`；`Session` 持有 `*agenthost.Host`、`Spec` 来源、`SessionHub`、`ownerLease`/`observers`（leaseId 集合）、`permTable`、`lifecycle`、`lastActivity`、`epoch`、`idReservation`、hub 的不可变 history 视图。**不持有 `alwaysApproved`/`sessionTrusted`**（归 `agenthost`；manager 只在 owner 释放/变更时调用 `Host.ClearSessionGrants()`）。
- **Lease 管理**：`leases map[leaseID]*Lease`；每个 lease 记录 principal（token 身份/角色）、能力、创建/最近活动时间、owned/observed 会话、打开的 control subscription。`hello` 创建或续租；任何带 `X-Pigo-Lease` 的合法 RPC、ticket 签发、SSE 打开，以及**服务端成功写出**的 SSE 心跳/事件续租（滑动 TTL，默认 60s）；写失败/写超时即视为断流且不续租。lease 过期或 `client.detach` 时：对每个 owned 会话**先**在 `policyMu` 下执行 `Host.SetDenySideEffects(flag)` 与 `Host.ClearSessionGrants()`（§5.4/§3.3：状态先更新、hooks/catalog 在 `stateMu` 外重建），**再**将其置为 ownerless（**不取消正在运行的 turn**）；移除 observed 会话，令该 lease 的全部 pending ask/permission 失败（permission 拒绝、ask 错误），释放其 control subscription（SSE 流关闭/重连宽限结束）。`session.detach`/`client.detach` 不回退已运行的 run；空闲会话随后进入 idle TTL。
- **SessionHub 与 Subscription（原子 replay→live）**：
  - 每会话一个 hub，独占 `agenthost.Host.Events()` 消费者；对每个**有序号事件**分配会话级 `Seq`（新 `epoch` 从 1 开始；同 epoch 内单调递增）。
  - 回放环保存**不可变**事件条目（append 时复制 payload，分块或 COW 列表；不原地修改旧元素）；`attach(afterSeq)` 在 hub 锁内只取 `epoch`、`lastSeq`、ring 的只读切片头、`partial`（不可变 COW 快照引用）与 `history` 引用，**锁外**序列化/深拷贝。ring 默认 4096 条且 ≤8 MiB，按字节与条数双限；优先保留当前 turn 的事件。
  - `Subscription`：`hub.attach` 返回的原子订阅对象，包含 `id`（随机）、`fromSeq`、`replayTo`、`replay`、`partial`、`epoch`、有界实时队列（默认 4096 条/8 MiB）、control 标记（HTTP 控制流）。socket 上 subscription 绑定连接并由连接写循环排空；HTTP 上 `session.resume` 返回 `subscriptionId`，由 `GET /v2/events?subscription=<id>` 排空，**从创建起就缓冲 live 事件**，保证与 replay 无间隙（详见 §5.2）。
  - 订阅者溢出/慢消费者：**只摘除该 subscription 并发送 `resync.required {sessionId, lastSeq, reason}`（无序号控制通知）**，不关闭整条连接、不影响同连接其他会话；HTTP 则结束该 SSE 流（或标记重连宽限耗尽）；绝不阻塞 hub/agent loop，不静默丢 `text.delta`。
  - Hub 维护 `history`：创建/idle 接管时用 `Host.HistorySnapshot()` 取初值；之后只在消费到内部 `ViewChanged` 帧时原子替换为新的不可变 history（不分配 Seq、不下发 wire）；`ViewChanged` 与公开事件同通道且先于对应的 `TurnEnd`/`Compaction`/`Done` 帧，因此任意 `seq` 边界上 history 与事件不会重复或缺口。
  - `Partial`（仅当前未完成 run，由 Hub 从有序事件派生）：`{runId, userPrompt, content?, text, thinking, tools:[{id,name,status,input,rawArgs,resultPreview}]}`（无已完成 turn）；**`Partial` 与 ring/history 一样采用不可变（COW）快照**：每个有序事件派生新的 partial 值并原子替换，旧 subscription/attach 持有旧引用、锁外序列化不读取被修改的 map/slice；`RunStarted` 清空并开始，`text.delta`/`thinking.delta` 累计，`tool.start`/`tool.end` 更新工具状态（含 `input`/`rawArgs`/`resultPreview`，可重建工具卡），`Done` 清空。**不保存已完成 turn**：`TurnEnd` 之前 `ViewChanged` 已把该 turn 写入 history；客户端重建时 history + partial 拼接不会重复。compaction 成功后的 history 以随后的 `ViewChanged` 为准，Hub 清空已被折叠的 partial turn/tool 状态。用于回放截断/重连精确重建。
  - `State`：`State{Snapshot, SubAgents, SubAgentsVersion, Rev, ResumeHint}`（wire 再带 `resumeHint`）；`Rev = Snapshot.Rev`（唯一来源 agenthost）。`state.changed` 是**无序号控制通知**（不进 Seq/回放环），payload 为 `{rev, state?}`，`state` 序列化 ≤64 KiB 时内联，否则仅 `rev` 由客户端调 `session.state`；50ms 去抖合并；客户端按 rev 单调去重。`resume` 返回的 `State` 是权威基线。
  - `history` 投影/分页：Hub 在 attach 锁内捕获当前不可变 history（按 `ViewRev` 固定）并分配 `historySnapshotId`；`session.resume` 返回第一页（`includeHistory=true`）+ `historyNextOffset` + `historyComplete` + `historySnapshotId`；`session.history {snapshotId, offset}` 从同一不可变快照取页，运行中/压缩/新消息不会改变已固定快照的偏移。大历史不触发 32 MiB 单包限制；客户端在打开/续接事件流前取完历史（HTTP）或与回放一起处理（socket）。
- **ID 预留与单调性**：复用 `hostserver` 的 `lastIDTime`/reservation/tombstone 思想：create 在调用 Factory 前预留 ID；并发 create 不撞 ID；运行中 close 等持久化完成再释放 agent；写盘失败回滚 reservation。
- **`SpecFactory`**：`NewSession(ctx, SessionConfig) (agenthost.Host, error)`（`agenthost.New` 返回接口 `Host` 与 `error`；不存在额外的 `Guard` 资源句柄——资源归 host 关闭）。`SessionConfig` 仅含 `Cwd`、`Model`、`ProviderName`、`Title`、`SessionID`、`ResumeHistory`（如有）；provider 凭据、工具、MCP、plugin、trust 由服务端配置解析，绝不来自客户端。`Cwd` 必须存在且为目录；相对路径以 host 启动目录为基准解析为绝对路径。**cwd 授权由 manager 在传输入口统一执行**（§5.4）：`session.create` 校验请求 cwd；`session.resume` 在加载/接管后校验会话的有效 cwd（防止本地 socket 创建或历史遗留会话被 HTTP resume 绕过）；`session.list` 过滤当前连接不允许的 cwd。空 cwd 解析为 host 启动目录；HTTP 配置了 `--http-allowed-cwds` 时 host 启动目录也必须在 allowlist 内，否则空 cwd 请求同样拒绝。本地 socket 保持同用户可指定任意已存在目录（可配置收紧）。`SpecFactory` 为每会话生成独立资源，注入共享 `Trust` 与 `Approver`（默认 fail-closed，P4 起路由到 owner reverse request），并按会话传输设置 `Spec.DenySideEffects` 初值（HTTP 传输会话 = 服务端 `--http-deny-side-effects` 开关值；本地 socket 会话恒为 `false`）/`PermissionTimeout`/`AskTimeout`；运行期 deny 策略由 manager 在 owner 取得/释放时调用 `Host.SetDenySideEffects(bool)` 切换（HTTP owner → flag 值；本地 socket owner → `false`；**owner 释放/无 owner → flag 值**，绝不设 `false`——因为判定顺序第 4 步的持久化 `Trusted` 先于第 5 步 Approver，ownerless 并不等于 fail-closed，设 `false` 会让 `--http-deny-side-effects` 被持久化信任绕过）——**不重装会话、不换 `epoch`、不重置 `Seq`**；manager 必须在 `session.create`/`session.resume` 返回前完成一次 `SetDenySideEffects(...)`（在 `policyMu` 下，遵循 §3.3 锁序），不得让本地 socket 会话以 deny=true 进入首个 turn。**HTTP 传输入口创建的会话 `Spec.Approve` 恒为 `false`，绝不继承 `pigo serve --approve`**（`--approve` 只作用于本地 socket 会话）；`--approve` 与 `--http` 同时配置时启动不失败，但必须经 `diag.Diagf`/启动日志输出明确告警（`--approve` 不适用于 HTTP 会话），HTTP owner 的 `side_effect` 工具仍走 `permission.request` 或 `--http-deny-side-effects` 直接拒绝。
- **生命周期**：
  - `session.create` / `session.resume` 成功后登记会话并绑定 `ownerLease`。
  - owner lease 过期/断连/`detach` → 自动释放所有权（不取消正在跑的 turn；清理 pending ask/permission 并拒绝/报错；**顺序写死**：在 `policyMu` 下先 `Host.SetDenySideEffects(flag)` 并 `Host.ClearSessionGrants()`（状态更新在短 `stateMu`，hooks/catalog 重建在 `stateMu` 外、按 §3.3），再对外标记 ownerless）；observer 订阅保留到其 lease 释放或会话关闭。
  - 无 owner、无运行中 turn、无 observers 的会话进入空闲计时（默认 5 分钟，可配置），到期后关闭 agent 资源；持久化历史仍可用 `session.resume` 重新装配。
  - `session.close`（owner）：取消当前操作（run 或 maintenance）→ 等收尾/持久化部分结果（受 manager `SessionCloseGrace` 约束，默认 15s）→ 从 `Host.CloseResult()` 取 `saveWarning` → 发 `session.closed` → 释放资源 → 从注册表移除（保留磁盘文件）。超时返回 `ERR_DEADLINE (1008)`，会话保持 `closing`，后台继续最终化，可重试 `session.close`；**不保证超时后立即可复用 ID**，tombstone 直到最终化结束（测试 TC-SESSION-013 按此断言）。
  - `host.shutdown`：停止接受新请求 → 取消所有会话当前操作 → 按 grace 并行等待 → 持久化并释放 → 关闭监听/HTTP → 移除状态文件。
  - 持久化失败必须体现在 `done.saveWarning` / `session.close` 结果（来自 `CloseResult`）/ 错误中，不能只写 diag。
- **`session.cancel`**：使用 `Host.CancelDetailed()` 结果返回 `{cancelled, running, operation, runId}`；不读展示用的 `Snapshot.Operation` 作控制依据。
- **信任与命令**：manager 持有一个 `trust.Manager` 仅作持久化决策存储（**P5/P6 改动面删除 `serve.go` 启动时的 `mgr.SetSessionTrust(cwd)`**——`--approve` 只经 `Spec.Approve` 进入本地会话，共享 manager 的 session map 不再写入）；`/trust` 只允许本地 socket（或未来显式审计方法），HTTP 永不暴露；`/trust on`/`/trust off`/`/trust once` 的 host 侧只调用 `SetDecision` 或本会话 `sessionTrusted`（并重建 hooks/catalog），不调用共享 manager 的 session map（`SetSessionTrust`/`ClearSessionTrust` 在 host 进程内不再被调用）；`session.invoke` 在本地 socket 默认允许全部命令（仅受 owner/状态矩阵约束；前端拦截命令返回 `ERR_UNSUPPORTED`），HTTP 只允许命中 `--http-invoke-allow` 白名单的命令；`/sh` 在 HTTP 同时需要白名单命中与 `shell` capability（AND）；`/trust` 永不远程。
- **诊断归属**：`diag.Install` 仍是进程级 sink，但 manager 提供按 session 归属的 writer（`diag.Writer()` 进入会话的 HookDeps 已带 session ID；无法归属的标为 host/global），不猜配到某个会话；`PIGO_DEBUG` 下输出到 host 日志而非 stdout。

### 3.5 依赖方向与守卫

```text
agentcore ← agenttool ← agenthost ← hostmanager ← hostserver / hosthttp
                                      ↖ hostremote ← cli/tui
agentcore + hostapi + trustdecision → hostwire（agentcore↔wire）→ hostmanager / hostremote
agenthost + hostapi + hostwire → hostconvert（agenthost DTO↔wire）→ hostmanager / hostremote
agentcore → toolsafety（内建类型身份）
hostapi ← hostclient（轻量：hostapi + hostpath + stdlib）
hostapi ← hostserver / hosthttp / hostmanager
hostserver → hosthttp（import 无条件；仅 `--http` 装配时由 hostserver 启动并管理其生命周期；hosthttp 不 import hostserver，单向）
```

- `hostclient` **不得**导入 `agenthost`、`runtime`、`provider`、`agenttool`、`cli/*`（新增 import guard 测试，类似 `tui/layers_test.go`）。
- `hostmanager` 不导入 `hostserver` / `hosthttp`；传输层不直接导入 `runtime`/`provider`（只经 manager）。
- `hostapi` **只依赖 stdlib**，不导入 `agentcore`/`provider`/`runtime`/`cli/*`/`trust`/`trustdecision`；**不复用任何含 interface、`any`、缺 JSON tag 的 agentcore 类型作为 wire 类型**：`ContentList` 是 `[]agentcore.Content` 接口、`AskQuestion`/`AskAnswer` 无 JSON tag、`ToolResultMessage.Details any` 违反禁止 `any`。所有 wire DTO 与 wire 枚举常量在 `hostapi` 内独立定义并带显式 JSON tag（`WireContent`/`WireContentList`、`WireAsk*`、`WireMessage`、`WireThinkingLevel`、`WireTrustDecision` 等）。`agentcore` ↔ wire 的转换器集中在新增叶子包 `internal/hostwire`（只依赖 `hostapi` + `agentcore` + `trustdecision`；不依赖 provider/runtime/cli/agenthost/hostmanager/hostserver/hosthttp/hostclient）；`agenthost` DTO ↔ wire 的转换器在 `internal/hostconvert`（只依赖 `agenthost` + `hostapi` + `hostwire` + stdlib）；`ToolSafetyOf` 在 `internal/toolsafety`（只依赖 `agentcore` + stdlib）；见 §4.9。
- 守卫：
  - 反射/AST 测试：`hostapi` 所有导出的 wire struct 字段不得是 `any`/`error`/`func`/`chan`/`interface`（含 `[]interface`/interface 切片）或指向可变 harness 状态的指针；不得有未导出 JSON tag 的字段；不得直接引用 `trust.*` 类型。
  - 映射表守卫：`agenthost.Host` 的每个方法必须在 `hostapi` 映射表（或明确的“仅本地”清单：`Skills`/`HistorySnapshot`（仅无 run 初值）/`ClearSessionGrants`/`SetDenySideEffects`；`ResumeHintBeforeClose` 经 `CloseResult.ResumeHint`→`session.close.resumeHint` 映射，不列本地白名单）中出现；`agenthost.Event` 的每个具体类型必须有 wire 映射（含无序号控制通知映射）。
  - 依赖守卫：`hostapi` 只允许 stdlib（不得含 `internal/agentcore`/`internal/provider`/`internal/trust`/`internal/trustdecision`/`internal/runtime`/`internal/cli/*`）；`trustdecision` 只允许 stdlib；`hostwire` 只允许 `internal/hostapi`/`internal/agentcore`/`internal/trustdecision`/stdlib（不得含 provider/runtime/cli/agenthost/hostmanager/hostserver/hosthttp/hostclient）；`hostconvert` 只允许 `internal/agenthost`/`internal/hostapi`/`internal/hostwire`/stdlib；`toolsafety` 只允许 `internal/agentcore`/stdlib；`hostclient` 不包含 `internal/agenthost`/`internal/provider`/`internal/runtime`/`internal/agenttool`/`internal/cli/*`。
  - 事件/方法 schema 文件与代码生成/校验测试同步。

---

## 4. 协议设计（`hostapi` v2）

### 4.1 消息模型：JSON-RPC 2.0

v2 采用 **JSON-RPC 2.0** 作为唯一消息层，本地 NDJSON 与 HTTP 共用：

```jsonc
// 客户端 → 服务端请求
{"jsonrpc":"2.0","id":"c-1","method":"session.prompt","params":{...}}

// 服务端 → 客户端响应（成功/失败）
{"jsonrpc":"2.0","id":"c-1","result":{...}}
{"jsonrpc":"2.0","id":"c-1","error":{"code":1003,"message":"...","data":{...}}}

// 服务端 → 客户端通知（会话事件）
{"jsonrpc":"2.0","method":"event","params":{
  "type":"text.delta","sessionId":"s1","epoch":"e-...","seq":42,
  "runId":"r1","data":{"delta":"hello"}}}

// 服务端 → 客户端反向请求（需要客户端作答；id 以 "srv-" 前缀与客户端 id 区分）
{"jsonrpc":"2.0","id":"srv-1","method":"permission.request","params":{...}}

// 客户端 → 服务端对反向请求的响应（HTTP 上 POST 到 /v2/rpc；socket 上写同一行）
{"jsonrpc":"2.0","id":"srv-1","result":{"allow":true,"always":false}}
```

规则（受控的 JSON-RPC 2.0 profile）：

- `id`：JSON-RPC 允许字符串或数字；pigo 服务端接受两者并原样回传（客户端推荐字符串）；响应按 `id` 关联，**客户端不得依赖数组顺序**。服务端反向请求的 `id` 形如 `srv-<随机>`（实现上 `id = "srv-" + requestId`），与客户端 id 空间隔离；客户端响应必须原样回传该 `id`（服务端去掉 `srv-` 前缀得到 pending 主键 `requestId`，见 §4.7）。
- 通知（无 `id`）：**只用于服务端→客户端**（事件/控制/反向请求以外）。客户端通知不被接受（忽略且不产生响应）；所有客户端 RPC 必须带 `id`。
- 批量：HTTP/socket 支持数组 batch，**仅允许客户端请求**（不允许把对反向请求的响应混进 batch）；空数组返回 `-32600`；上限 64 项。服务端按输入顺序**严格串行**执行 batch 内各项（前一项完成再执行下一项；不并发），并按相同顺序返回结果数组；客户端必须按 `id` 关联、不依赖数组顺序。
- socket 连接上 `hello` 必须作为**单独的**第一条请求，不能放进 batch；未认证前其他方法返回 `ERR_UNAUTHORIZED (1001)`。HTTP 上每个请求独立认证（Bearer），不要求连接首条为 `hello`；`hello` 用于创建/续租 lease，同样不能放进 batch。
- 所有方法按 `method` 名大小写敏感分派；未知方法返回 `-32601`，**不得关闭连接**。
- 所有字符串/敏感字段不写日志；错误 `message` 面向用户，`data` 结构化。
- `maxFrameBytes`：socket 单行与 HTTP 请求体默认 32 MiB；超限 → `ERR_PAYLOAD_TOO_LARGE (1016)`（HTTP 413）并关闭 socket 连接/拒绝 HTTP 请求。
- 纯响应（对反向请求的响应）在 HTTP 上独立 POST：接受/重复/迟到/未知一律返回 `204 No Content`（幂等，不泄露 pending 表）；socket 上迟到/未知响应行被忽略。

HTTP 绑定（同一消息，无第二套语义；路径统一为 `/v2/*`）：

| 端点 | 方法 | 作用 |
|---|---|---|
| `/v2/rpc` | POST | 接收单个 JSON-RPC 请求、请求 batch，或对反向请求的单个响应。请求 `Content-Type: application/json`（`application/json-rpc` 可接受）。`200` 返回 JSON-RPC 响应；纯响应返回 `204`；认证/HTTP 层错误用 HTTP 4xx（见 §5.2）。 |
| `/v2/events` | GET | SSE 事件流。参数 `subscription=<id>`（必须来自 `session.resume/create` 的原子订阅）+ 可选 `ticket=<short-TTL>` 或 Bearer；**不接受 `afterSeq`**（出现 `afterSeq` 查询参数即 `400` 拒绝且不建立流，规则见 §5.2）；支持 `Last-Event-ID: <epoch>:<seq>`。响应 `text/event-stream`。 |
| `/v2/host` | GET | 认证后的 host 元数据/能力（`host.status` 的同一结构 + `capabilities`/`http`；不含 token/lease 明细）；`/healthz` 无认证返回 `200 ok`。 |
| `/v2/schema` | GET | 返回 JSON Schema / 方法清单（只读、无业务状态；需认证）。 |

**为什么不做 REST 资源路由**：REST + SSE 需要为同一组操作再维护一套路径、方法、状态码与 DTO 映射，并容易与 socket 的 JSON-RPC 语义漂移。JSON-RPC 2.0 是明确的标准，且天然覆盖请求/响应、通知与批量；HTTP 提供标准传输层（方法、头、SSE、TLS）。（如未来需要 OpenAPI/REST facade，只能是薄包装，不能改变语义。）

### 4.2 版本与能力协商

```go
const Version = 2
```

`hello`（socket 客户端第一条请求，必须独立发送，是 socket 上唯一允许在未认证前调用的方法；HTTP 上按请求 Bearer 认证，`hello` 仅用于创建/续租 lease，不是连接首条前提）：

```jsonc
// params
{"version":2,"token":"<required on socket; optional if HTTP Authorization header>",
 "client":"pigo-tui/0.1","leaseId":"<optional; HTTP 续租>"}
// HTTP 请求可同时携带 X-Pigo-Lease: <leaseId>（与 params.leaseId 二选一）
// result
{"version":2,"minVersion":2,"pid":123,"build":"...","startedAt":"...",
 "leaseId":"<random opaque id>","leaseTtlMs":60000,
 "capabilities":["events.seq","events.replay","events.sse","lease","subscription",
                 "permission","ask","queue","observer","http",
                 "state.push","history.page","reports","skills","models.fetch"], // tools.attach 仅 P7 落地后授予；invoke/shell/tls/history 按开关与角色变化；history.page 仅在本 lease 可读历史时出现（observer 需 --http-observer-history）
 "limits":{"maxFrameBytes":33554432,"maxReplayEvents":4096,"maxReplayBytes":8388608,
           "maxSubscriberEvents":4096,"maxSubscriberBytes":8388608,
           "maxHistoryPageBytes":4194304,"maxInlineImageBytes":8388608,"maxInlineImages":4,
           "maxHistorySnapshots":32,"maxDetailsBytes":262144,
           "permissionTimeoutMs":60000,"askTimeoutMs":300000,
           "batch":64,"leaseTtlMs":60000,"sessionIdleTtlMs":300000,"subTtlMs":30000},
 "transport":"socket"|"http"}
```

规则：

- 服务端拒绝 `version != 2` 的客户端：`ERR_VERSION_UNSUPPORTED (1012)`，消息给出版本区间；认证失败则 `ERR_UNAUTHORIZED (1001)` 并关闭连接（socket）。**v1 服务端**对 `version > 1` 返回 `-32602` 且不关连接；v2 客户端收到 `hello` 的 `-32602`/`-32601` 或缺少 `version` 时，必须显示可操作提示（“host speaks protocol v1; restart pigo serve or upgrade pigo”），不尝试半兼容。
- 能力是**加法**的：客户端只在能力存在时调用；服务端对未启用能力的请求返回 `ERR_UNSUPPORTED (1010)` 或 `ERR_UNAVAILABLE (1005)`，不得静默降级。
- `capabilities` 是本次连接/lease 实际授予的能力（受 token 角色与**服务端开关**影响）；`hello` 后任何方法若超出授予能力 → `ERR_FORBIDDEN (1004)` / `ERR_UNAVAILABLE (1005)`（见 §4.5）。
- 固定能力：`events.seq`、`events.replay`、`lease`、`subscription`、`queue`、`observer`、`state.push`、`history.page`、`reports`、`skills`、`permission`、`ask`（P4 起始终支持；默认 fail-closed）。**`hello` 的 `capabilities` 是本 lease 级；`GET /v2/host` 的 `capabilities` 是 principal（token 角色）级、不含 lease 级 `history.page`；JSON-RPC `host.status` 不返回 `capabilities`（`WireHostStatus` 字段冻结，能力见 `hello`/`GET /v2/host`）**。**`history.page` 仅在本次 lease 实际可读历史时宣告**：owner 恒有；observer 仅当同时被授予 `history` 能力（`--http-observer-history`）时宣告；observer 无 `history` 能力时 `capabilities` 不含 `history.page` 且调用 `session.history` 返回 `ERR_FORBIDDEN`。`tools.attach` 为 P7 能力：P7 落地前不在 `capabilities` 中宣告，服务端收到 `tool.*` 返回 `ERR_UNAVAILABLE (1005)`；P7 落地后对 owner 授予。
- `history` 是 observer token 的可选能力（由 `--http-observer-history` 授予；owner token 始终可读 `session.history`，不需要该能力字符串）：持有它时 observer 只可读 `session.history`，`session.view` 仍因角色被拒；未持有时 observer 调用 `session.history` 或 `resume {includeHistory:true}` 返回 `ERR_FORBIDDEN`。
- 传输相关：`events.sse`、`http`、`tls`（HTTP 监听启用时）；socket 上没有 `events.sse` 也可正常订阅。
- 配置开关：`invoke`（本地 socket 连接默认授予；HTTP 仅当存在非空 `--http-invoke-allow` 白名单时）、`shell`（本地 socket 连接默认授予但 `/sh` 仍需命中命令白名单且开启本地 shell；HTTP 仅当白名单包含 `/sh` **且**显式 `--http-allow-shell` 时）、`models.fetch`（provider 支持拉取模型时）、`batch`。`--http-allow-shell` 单独出现不授予 `shell`/不使 `/sh` 可调。
- **`invoke` 只表示 `session.invoke` 可用，且请求行必须命中服务端命令白名单**；白名单匹配规则写死：取 `strings.TrimSpace(line)` 的**第一个空白分隔 token**（含前导 `/`）做**精确匹配**，其后的参数忽略（不参与匹配，也不影响授权）；空行 → `ERR_INVALID_PARAMS`；未命中 → `ERR_FORBIDDEN`（HTTP 未授予 `invoke` → `ERR_UNAVAILABLE`）；`/sh` 必须同时命中白名单且启用 `shell`（AND；缺一即 `ERR_FORBIDDEN`/`ERR_UNAVAILABLE`）；`/trust` 永远不可远程调用（即使出现在白名单也拒绝）；`/mcp`/`/jobs` 等敏感命令不作为默认白名单成员。
- 服务端在 `hello` 返回 `leaseId`（socket 上同时绑定连接；HTTP 上客户端须在后续请求携带 `X-Pigo-Lease` 或 `params.leaseId`；ticket 只用于打开 SSE，不用于推导 RPC lease）。`hello` 的 `limits` 即 §4.2 示例字段全集（无 `callbackCaps`/`controls`）；lease 的续租/TTL/释放规则见 §5.2/§6.2。

### 4.3 方法清单与 `agenthost.Host` 映射

标记：**L** = 仅本地进程内方法（不上 wire）；**W** = 上线方法；**G** = 需要高权限 capability；**M** = 修改状态。**HTTP 上所有会话级方法必须携带 `X-Pigo-Lease`（或在 `params.leaseId`），服务端据此确定 owner/observer 身份与续租；socket 上 lease 绑定连接，可省略。**

| `agenthost.Host` / 职责 | v2 方法 | 参数（要点） | 结果（要点） | 备注 |
|---|---|---|---|---|
| `Snapshot` + `SubAgentsSnapshot` | `session.state` | `sessionId` | `State{snapshot（含 rev）, subAgents, subAgentsVersion, rev, resumeHint}` | 读；任意时刻；`Rev` 来自 `Snapshot.Rev` |
| `ResumeHint` | 同上（`State.resumeHint`） | — | — | 也可从 `session.state` 拿到 |
| `ResumeHintBeforeClose` | `session.close` 结果字段 | — | `resumeHint` | 仅关闭时冻结值 |
| `Commands` | `session.commands` | `sessionId` | `{commands:[CommandInfo]}` | 读 |
| Hub history 分页（`HistorySnapshot` 仅无 run 初值） | `session.history` | `{sessionId, offset?, limitMessages?, maxBytes?, snapshotId?}` | `WireHistoryPage{messages:[WireMessage], nextOffset, complete, snapshotId, pageOversize?, contentOmitted?}` | 任意时刻（含 run 中）；每页软上限 `maxHistoryPageBytes`，单条超大消息独占一页并 `pageOversize=true`（>32 MiB 单条降级 `contentOmitted`）；`snapshotId` 固定分页视图（缺省时新建并在结果返回；来自 `resume.historySnapshotId` 时沿用）；owner 或持有显式 `history` 能力的 token 才能读 |
| `SessionView` | `session.view` | `sessionId` | `{snapshot, history, historyComplete, subAgents...}` | 读；**仅 idle**（忙时 `ERR_BUSY`）；历史脱敏/角色限制；大历史请用 `session.history` |
| `StatusReport`/`SessionReport`/`MemoryReport`/`PerfReport` | `session.report` | `{sessionId, kind:"status"\|"session"\|"memory"\|"perf", reset?:bool}` | `{text}` | 读（`perf reset` 是写，仅 owner）；`reset=true` 仅对 `kind:"perf"` 合法，其它 kind 携带 `reset=true` → `ERR_INVALID_PARAMS (-32602)`；忙时按 §4.10 |
| `Submit` / `SubmitRequest.Content` | `session.prompt` | `{sessionId, text, content?: WireContentList（结构化内容，图片内联 base64）, display?（仅展示；缺省取 text，再缺省取首个文本块摘要）, skills?:[{name,args}], clientPromptID}` | `{state:"started"\|"queued"\|"awaiting_reload", runId?, queueId?}`（`WireSubmitResult`） | **立即返回**；流式走事件；幂等键必填；**远程不解析 text 中的本地图片路径**；inline image 总量 ≤ `maxInlineImageBytes` |
| `CancelDetailed()` | `session.cancel` | `{sessionId}` | `{cancelled:bool, running:bool, operation?:string, runId?:string}`；`operation` ∈ `run`/`compact-attempt`/`rebuild`/`shell`/`reload`/`mcp`/`fetch`/`new-resume`（空/缺省表示无活动操作） | 取消 run / compact / rebuild / `/sh`；reload/mcp/fetch 不可取消返回 `cancelled:false, running:true`；不返回虚构 `turnId`（`CancelDetailed` 的 `Running` 对应 wire `running`） |
| `NewSession` | `session.create` | `{cwd?, model?, title?, clientRequestID?, subscribe?:bool}` | `{session: WireSessionInfo, state: WireState, epoch, replay, replayFrom, replayTo, subscriptionId?, subTtlMs?, partial?}`（`WireCreateResult`；新会话：`replay=[]`、`replayFrom=0`、`replayTo=0`、无活动 run 时 `partial` 字段**省略**（不是 `null`）、无 history） | 创建即成为 owner；`clientRequestID` 幂等；`cwd` 受 allowlist（§5.4）；`subscribe` 默认 true：HTTP 返回 `subscriptionId` 供 SSE，socket 自动绑定连接；`subscribe=false` 时不创建订阅且不返回 `subscriptionId`/`subTtlMs` |
| `Resume` + `hub.attach` | `session.resume` | `{sessionId, mode?:"owner"\|"observer"\|"auto", afterSeq?, includeHistory?, maxBytes?, subscribe?:bool}` | `WireResumeResult{role, state, epoch, subscriptionId?, subTtlMs?, history?, historyNextOffset?, historyComplete?, historySnapshotId?, replay, replayFrom, replayTo, eventsTruncated, partial?}`（`replay` 恒为数组；无活动 run 时 `partial` 字段省略，不用 `null`） | 一次原子 attach；socket 自动绑定订阅；HTTP 返回 `subscriptionId` 供 SSE；`afterSeq` 缺省 0；`includeHistory` 缺省：owner 为 `afterSeq==0`、observer 无 `history` 能力时为 `false`（显式 `true` → `ERR_FORBIDDEN`）、observer 有 `history` 能力时同 owner；`includeHistory=false` 或 observer 无 `history` 能力时 `history`/`historyNextOffset`/`historyComplete`/`historySnapshotId` 全部省略（不输出空数组或 false 占位）；`true` 时返回第一页（起点固定为 0，**无 `historyOffset` 入参**）并固定 `historySnapshotId`，即使 `afterSeq!=0` 也按完整重建优先，且 `replay=[]`、`replayFrom=replayTo=lastSeq`、`eventsTruncated` 反映 ring 是否覆盖 `afterSeq`；`maxBytes` 语义同 `session.history`；`subscribe` 默认 true；`subscribe=false` 时**不创建/不替换**订阅，也不返回 `subscriptionId`/`subTtlMs`，已有订阅保持不变，后续需 `subscribe=true` 或再次 resume 才能收事件 |
| `ListSessions` | `session.list` | `{limit?}` | `{sessions:[WireSessionSummary]}`；`WireSessionSummary{id,cwd,model,preview,updatedAt}` | 仅返回本 lease 可见会话（own/observed/ownerless/持久化；隐藏其他 lease 拥有的）；`limit` 缺省或 0 = 50、负数 → `ERR_INVALID_PARAMS`、>200 夹到 200（上限 200）；HTTP 下过滤有效 cwd 不在 `--http-allowed-cwds` 内的会话（§5.4）；observer 只看到 ownerless/已公开的只读摘要 |
| `Close` + `CloseResult()` | `session.close` | `{sessionId}` | `WireCloseResult{ok, resumeHint, saveWarning?}`（`ok=CloseResult.Closed`；`saveWarning` 由 `CloseResult.PersistErr`（优先）或 `SaveWarning` 转 `WireError`） | 取消并持久化；owner only；**超时返回 JSON-RPC 错误 `ERR_DEADLINE (1008)`（不返回成功结果）**，会话保持 `closing`，可重试；重复/并发 close 幂等返回同一结果（§4.6）；最终化完成后结果在结果缓存内仍幂等（§6.4） |
| `Close`（host） | `host.shutdown` | `{}` | `{ok, timedOut, error?:WireError}`（`WireShutdownResult`） | 取消所有并优雅退出；owner token 或本地 socket 控制连接（`host.shutdown` 不接受 observer；见 §4.2 角色）；`ok=true,timedOut=false` 成功；grace 超时 best-effort 返回 `ok=false,timedOut=true`（连接先关闭则客户端读到 EOF）；非超时的部分失败用 `error`（`WireError`）；不返回 JSON-RPC `ERR_DEADLINE` |
| `Compact` | `session.compact` | `{sessionId}` | `CompactResult` | 同步 RPC；可被 `session.cancel` 取消 |
| `Rebuild` | `session.rebuild` | `{sessionId}` | `RebuildResult` | 同步；可取消 |
| `Reload` | `session.reload` | `{sessionId}` | `ReloadResult` | 同步；有大小上限；结果太大可返回摘要+客户端重取（见 §4.9） |
| `SetModel` | `session.setModel` | `{sessionId, model}` | `SetResult{snapshot, text}` | 运行中写 pending；维护期 `ERR_BUSY` |
| `SetThinking` | `session.setThinking` | `{sessionId, thinking}` | `SetResult` | 同上 |
| `SetMCP` | `session.setMCP` | `{sessionId, name, on}` | `SetResult` | 仅 idle；否则 `ERR_BUSY` |
| `FetchModels` | `session.fetchModels` | `{sessionId}` | `FetchResult` | 网络 I/O；仅 idle；**不可取消**（`session.cancel` 返回 `cancelled:false, running:true`，按 §4.10 与现实现） |
| `ListModels` | `session.listModels` | `{sessionId}` | `{models:[ModelChoice]}` | 读 |
| `ListSkills` | `session.listSkills` | `{sessionId}` | `{skills:[SkillRef]}` | 读 |
| `Skills()` | **L**（不上线） | — | — | 返回 `[]*runtime.Skill`，用 `listSkills`/`skillDetail` 替代 |
| `ClearSessionGrants()` / `SetDenySideEffects(bool)` | **L**（不上线） | — | — | 仅 manager 内部本地 seam：清会话授权+重建 hooks / 运行期 deny 策略切换（§3.3/§5.4）；不映射 wire、不占 Seq、不可由远端直接调用 |
| `SkillDetail` | `session.skillDetail` | `{sessionId, name}` | `{skill: SkillInfo}` | `SkillParam` 用纯值 `{index, rest, default, placeholder}` |
| `ComposePrompt` | `session.composePrompt` | `{sessionId, prompt, skills}` | `ComposedPrompt` | 读/纯计算；**不做本地图片读取** |
| `Invoke` | `session.invoke` | `{sessionId, line}` | `WireOutcome` | **G** `invoke` + 行首 token 必须命中命令白名单（规则见 §4.2）；`/sh` 另需 `shell`；`/trust` 永不远程；返回 `ERR_NOT_A_COMMAND`/`ERR_FORBIDDEN`/`ERR_UNAVAILABLE`；前端拦截命令（`/exit`/`/compact`/`/reload`/`/new`/`/resume`/`/status` 等，`commands_registry.go:443-444`）不走 `session.invoke`（返回 `ERR_UNSUPPORTED`），客户端使用对应显式方法 |
| `AttachTool` | `tool.attach` + 控制通知/请求 | 见 §4.8 | `WireToolAttachment{attachmentId, callId, closed}` | **G** `tools.attach`；owner only；`tool.view` 无序号 |
| 可选能力 `SubAgentTranscriptHost`（不在 `Host` 接口） | `session.subagentTranscript` | `WireSubAgentTranscriptParams{sessionId, id, rev?, instance?, known?:[{seq, rev, textLen?, argsLen?, resultLen?, diffLen?}], cursor?, pageBytes?, watchId?, pin?, release?, pinSeq?}` | `WireSubAgentTranscriptResult`（见 §4.9 DTO 清单） | 只读；按需拉取子 agent 的完整转录（增量/不可变分页/最终快照，含 pin 与 Release）；owner 或持显式 `history` 能力的 observer；**不新增 capability 字符串、不改变 `agenthost.Host` 的 36 方法**；host 不支持时 `ERR_UNSUPPORTED (1010)` |
| `Events` | 事件流（socket 通知 / SSE） | — | — | 有序号事件 + 无序号控制通知；见 §4.4 |

**可选能力 `session.subagentTranscript`**：不扩 `agenthost.Host`（36 方法冻结），而是新增可选接口 `agenthost.SubAgentTranscriptHost`（`SubAgentTranscript(ctx, sessionID, id, agentcore.SubAgentTranscriptQuery)`）；`*agentHost` 与 `*hostremote.Host` 实现它，`hostmanager` 与 TUI 以类型断言使用，缺失时返回 `ERR_UNSUPPORTED (1010)` 并让前端降级（旧 host 一次性探测并缓存 `unsupported`）。它**不新增 capability 字符串**：授权与 `session.history` 相同（owner，或持显式 `history` 能力的 observer），由 `sessionForRead` 统一校验会话可见性。错误映射：`ERR_NOT_FOUND (1002)` 的 `data.reason` 为 `subagent_not_found` 或 `transcript_cursor_expired`（不可与既有 `ERR_NO_SUCH_CALL` 合并）；`ERR_PAYLOAD_TOO_LARGE (1016)` 的 `data.reason` 为 `payload_too_large`（页预算按最终返回 snapshot 的精确 JSON 字节测量，并用 64 字节占位 id 检查真实 `hostapi.Response` 整帧加换行 ≤ `maxFrameBytes`）；`context.Canceled`/`DeadlineExceeded` 映射为 `ERR_CANCELLED (1015)`/`ERR_DEADLINE (1008)`；`ERR_FORBIDDEN (1004)`/`ERR_CLOSED (1007)`/`ERR_LEASE_EXPIRED (1018)` 等沿用既有映射。转换器放在 `internal/hostwire/subagent_transcript.go`（只依赖 `hostapi`+`agentcore`+stdlib）；`hostconvert` 不参与。

其他 host 方法：

| 方法 | 参数 | 结果 | 说明 |
|---|---|---|---|
| `hello` | `{version, token?, client?, leaseId?}`（HTTP 可带 `X-Pigo-Lease`） | `WireHelloResult`（含 `leaseId`、`leaseTtlMs`、能力、限制） | 必须独立第一条；认证/版本协商/创建或续租 |
| `host.status` | `{}` | `WireHostStatus{pid, build, startedAt, sessions, socket?, http?, daemon}` | 读；不泄露 token/lease 明细；**不含 `capabilities`**（能力看 `hello`/`GET /v2/host`） |
| `host.issueEventTicket` | `{sessionId, subscriptionId, ttlMs?}` | `WireEventTicket{ticket, expiresAt, sessionId, subscriptionId, role}` | 仅供 HTTP SSE；必须携带 `X-Pigo-Lease`；绑定 `(lease, session, subscription, role)`，`role` 固定取该 lease 在此会话的角色（owner/observer），客户端不得指定 |
| `host.issueToken` | `{role, capabilities, sessionIds?, ttlMs?}` | `WireIssueTokenResult{token, expiresAt}` | 可选（P7）；仅 owner token 或本地 socket 控制连接；能力 token（独立 principal/lease）；token 本身即新 principal；授予能力 = 请求能力 ∩ 调用者可委托能力（`Capabilities` 字符串交集；owner 因角色可读历史（`CanReadHistory()`），可把 `history` 收窄委托给签发的 observer token；observer 仍不能签发；`reports`/`skills` 等 capability 串虽存在，但 `CanReport`/`CanView`/`CanControl` 只按 `IsOwner()` 判定、不读这些串，因此它们不授予任何角色派生权限、不参与角色派生能力委托，只有 `history` 因 `CanReadHistory()` 同时接受 owner 角色与 `history` 串而可委托；方向永不放大）；角色不得越权（observer 不能签发 owner token）；`sessionIds` 只能覆盖调用者可访问会话；调用者自身带 `sessionIds` 作用域时，新 token 作用域必须是调用者作用域的子集，空/省略 `sessionIds` 一律 `ERR_FORBIDDEN`（不能借签发逃出作用域），越界 id 拒绝且不泄露存在性；token 不写日志/事件 |
| `client.detach` | `{reason?}` | `WireDetachResult{ok, detached:int, watching:int}` | 释放本 lease 全部 owned/observed 会话并取消其 pending 反向请求；不关闭 agent/run；HTTP 后 lease 仍有效但无会话（可再次 create/resume）；重复调用幂等返回 `detached:0` |
| `session.detach` | `{sessionId, reason?}` | `{ok}` | 单会话 detach（等价 `client.detach` 子集）：own 会话置 ownerless、移除 observer 关系、失败该会话的 pending ask/permission、移除该会话订阅；不影响 lease 的其它会话；owner/observer 均可 |

**方法命名约定**：`host.*` 宿主级；`session.*` 会话级；`tool.*` 工具交互；`ask.*`/`permission.*` 仅作为服务端反向请求方法；事件统一 `method:"event"`，`params.type` 区分。

### 4.4 事件清单、无序号控制通道与会话级 Seq

事件分两类：

1. **有序号事件**（sequenced）：`method:"event"`，带 `sessionId`、`epoch`、`seq`；进入回放环，按会话级 Seq 连续交付。
2. **无序号控制通知**（control）：`method:"event"`（无 `seq`），不进入回放环、不重放、可重复；用于状态刷新、工具交互、流控制与反向请求。

```jsonc
// 有序号事件
{"jsonrpc":"2.0","method":"event","params":{
  "type":"text.delta","sessionId":"s1","epoch":"e-7f3a...","seq":42,
  "runId":"r1","data":{"delta":"hello"}}}
// 无序号控制通知（示例：state.changed）
{"jsonrpc":"2.0","method":"event","params":{
  "type":"state.changed","sessionId":"s1",
  "data":{"rev":17,"state":{...}}}}
```

| `agenthost.Event` | `type` | `data` 要点 | 通道 |
|---|---|---|---|
| `RunStarted` | `run.started` | `{prompt, runId, content?: WireContentList}`（`content` 来自 `agenthost.RunStarted.Content`，为原始结构化用户消息；`Partial` 据此派生 `userPrompt`/`content`） | 有序号 run |
| `TextDelta` | `text.delta` | `{delta}`（增量；**不可合并/丢失**） | 有序号 run，高频 |
| `ThinkingDelta` | `thinking.delta` | `{text}`（累计值，替换语义） | 有序号 run，高频 |
| `TurnEnd` | `turn.end` | `{message: WireAssistantMessage, results:[WireToolResult]}` | 有序号 run，大包 |
| `ToolStart` | `tool.start` | `{id, name, input: json.RawMessage, rawArgs}` | 有序号 run |
| `ToolEnd` | `tool.end` | `{id, ok, result, details?: json.RawMessage, detailsOmitted?}` | 有序号 run，大包 |
| `SubAgentProgress` | `subagent.progress` | `{id, desc, activity, tokens, blocks, startedAt}` | 有序号 run，高频 |
| `SubAgentEnd` | `subagent.end` | `{id}` | 有序号 run |
| `CompactionStart` | `compaction.start` | `{attempt, reason?, tokensBefore?}`（来自 `agenthost.CompactionStart{Reason,TokensBefore,Attempt}`） | 有序号 run |
| `CompactionProgress` | `compaction.progress` | `WireCompactionProgressData`：`{attempt, thinking?, text?, content: WireContentList}`（累计快照，`content` 始终为数组；来自 `agenthost.CompactionProgress{Attempt,Thinking,Text,Content}`，自动压缩按尝试带 `attempt`，手动 `/compact`、`/rebuild` 回退 `runId` 为空且 `attempt: 1`） | 有序号 run |
| `Compaction` | `compaction` | `WireCompactionEvent`：`{reason, tokensBefore, tokensAfter, summarizedCount, keptCount, errorMessage?, summary?, attempt, retrying}`（独立值 DTO，不直接复用 `agentcore.CompactionEvent`） | 有序号 run |
| `Telemetry` | `telemetry` | `WireTelemetryEvent`：`{turns, toolDurationsMs, truncationCount, compactionCount, contextUtilization, contextTokens, contextWindow}`（独立值 DTO） | 有序号 run |
| `Done` | `done` | `{error?: WireError, saveWarning?: WireError}`（`WireError{code,message,data?}`；`error` 映射取消→1015、run 失败→1019，`saveWarning`→1020；见 §4.5） | 有序号 run 终态 |
| `Notice` | `notice` | `{rev, text}` | 有序号 session |
| `QueueUpdate` | `queue.update` | `{rev, items:[WireQueuedPrompt]}`；`WireQueuedPrompt{id, text, display, content: WireContentList}` | 有序号 session |
| `ReloadNotice` | `reload.notice` | `{rev, text}` | 有序号 session |
| （wire 新增） | `session.closed` | `{reason, sessionId}`；`reason` ∈ `closed`/`shutdown`/`idle-expired`/`replaced` | 有序号 session 终态 |
| （wire 新增） | `state.changed` | `{rev, state?}`；`rev` 来自 `Snapshot.Rev`；`state` 仅 ≤64 KiB 内联 | **无序号 control** |
| （wire 新增） | `resync.required` | `{sessionId, lastSeq, reason}`；`reason` ∈ `overflow`/`replaced`/`detached`/`lease-released`/`epoch-mismatch`/`sequence-gap`（按订阅发送，无 Seq） | **无序号 control** |
| （wire 新增） | `stream.ready` | `{epoch, fromSeq, lastSeq, eventsTruncated, subscriptionId?}`；**`fromSeq` = 本连接首个将发送的 seq**：首次打开为 `replayTo+1`；带 `Last-Event-ID N` 续传为 `N+1`；拒绝路径为 `lastSeq+1` 且 `eventsTruncated:true` 并随后发 `resync.required` 关闭；SSE 只发送 `seq >= fromSeq` 的 live 事件，不在 SSE 重复发送 `replay` | **无序号 control** |
| （wire 新增） | `tool.view` | 见 §4.8（附件私有 `viewSeq`，conflating） | **无序号 control** |
| （wire 新增） | `tool.closed` | `{attachmentId, callId, reason}`；`reason` ∈ `ended`/`detached`/`closed`/`overflow`/`lease-released` | **无序号 control** |
| （wire 新增） | `server.shutdown` | `{reason}`；`reason` ∈ `shutdown`/`signal`；宿主级事件：`sessionId` 字段**可省略**（非会话事件） | **无序号 control** |

**Seq 规则（写死）**：

1. `Seq` 在**同一 `epoch` 内**从 1 开始单调递增；不因换轮、压缩、重连、resume 重置。**新 `epoch`（宿主重启/会话重装）重新从 1 开始**；客户端先比较 `epoch`，不同则丢弃旧 `lastSeq`/`Last-Event-ID`。
2. 同一有序号事件广播给多个订阅者时 `Seq` 相同。
3. 对同一订阅者，有序号事件交付序列必须是**连续区间**（无缺口、无重复）；不按 Seq 合并事件。慢消费者触顶 → 摘除该订阅并发送 control `resync.required`（不关闭连接/不影响其他订阅），客户端重新 `session.resume`。
4. 无序号 control 通知（`state.changed`、`tool.view`、`tool.closed`、`resync.required`、`stream.ready`、`server.shutdown`、反向请求）不占 Seq、不进回放环、不保证重放；客户端必须幂等处理（`state.changed` 按 rev 去重；`tool.view` 按 viewSeq 丢弃旧帧）。`state.changed` 的去抖/合并发生在产生阶段（50ms 窗口）。
5. `resync.required` 之后服务端**只**结束/摘除对应订阅（HTTP 结束该 SSE 流，socket 移除该会话订阅），客户端必须重新 `session.resume`；其他会话订阅保持。
6. 未知 `type` 必须被客户端忽略（前向兼容），不得报错或断流；未知字段忽略。
7. 有序号事件顺序由 hub 单出口决定（升级 `spec-tui-host-split §4.1` 的“不承诺跨面顺序”）；control 通知与有序号事件交织时只保证显式关系：`tool.closed` 在 `tool.end` 之前发出；`session.closed` 之后该会话事件流结束；`stream.ready` 是 SSE 的第一帧。
8. `agenthost` 的 `txQueueSoftLimit` 折叠相邻 `QueueUpdate` 只导致 `Rev` 跳跃，manager 仍按实际收到的帧分配 Seq，**不产生 Seq 空洞**。
9. `state.changed` 的 `rev` 唯一来源是 `agenthost.Snapshot.Rev`；payload 的 `state` 只在序列化 ≤64 KiB 时内联，否则客户端收到 `rev` 后调用 `session.state`；客户端按 `rev` 单调更新缓存。

**回放、历史、Partial 与重建规则**：

- `SessionHub` 保留不可变 `ring`（默认 4096 条且 ≤8 MiB，按字节/条数双限，可配置；优先保留当前 turn 的事件）。`session.resume/attach {afterSeq}` 在 hub 锁内确定 `epoch`、`lastSeq`、回放区间、`partial` 与 `history` 引用，**锁外**序列化。
- **完整重建路径**（客户端请求 `includeHistory=true`，如 owner 在 `afterSeq==0` 时的缺省值或 epoch 变化后的重建）：`resume` 在 hub 锁内捕获一份不可变 `HistorySnapshot` 并分配短生命周期 `historySnapshotId`（manager 默认保留最多 `maxHistorySnapshots=32` 份、TTL 5 分钟；按 LRU 淘汰、会话最终化/移出注册表或 `host.shutdown` 时清理（`closing` 期间仍保留）；订阅替换**不**清理），返回 `history` 第一页（含当前 run 的用户提示与已完成的 turn；不依赖 `SessionView`）、`historyNextOffset`、`historyComplete`、`historySnapshotId`、`partial`（当前未完成 turn 的 text/thinking/tools）；客户端先取完其余历史页（`session.history {snapshotId}`），再渲染 `history` + `partial`。此时 `replay` 恒为 `[]`、`replayFrom=replayTo=lastSeq`、`eventsTruncated` 仅反映 ring 是否能覆盖请求的 `afterSeq`（仅供诊断）；客户端**不得再应用任何 replay**，避免与 history 重复；后续 live 从 `lastSeq+1` 开始。
- **增量路径**（客户端已有截至 `afterSeq` 的历史，`includeHistory=false`）：`resume` 返回 `replay` 覆盖 `afterSeq+1..lastSeq`，`replayFrom`/`replayTo`，`eventsTruncated`；客户端应用 `replay`（`seq > afterSeq`）并叠加 `partial` 的进行中状态。
  - 若 `afterSeq == lastSeq`：`replay=[]`，`replayFrom=replayTo=lastSeq`。
  - 若 ring 完整覆盖：`replay=[...]`，`eventsTruncated=false`。
  - 若已被淘汰：`eventsTruncated=true`，`replay=[]`；客户端**回退到完整重建路径**（重新 `session.resume {afterSeq:0}` 或调用 `session.history` + `partial` + 实时 `seq > replayTo`）。
- 无论哪条路径，后续实时有序号事件都从 `replayTo+1` 开始，无重复/无缺口；`replay` 只在 RPC 响应中交付，HTTP 的 subscription 从 attach 起缓冲 `seq > replayTo` 的 live，与响应中的 replay/history 原子衔接（§5.2）。
- `afterSeq` 缺省为 0；`includeHistory` 缺省：owner 为 `afterSeq == 0`；observer 有 `history` 能力时同 owner，无 `history` 能力时为 `false`（显式 `true` → `ERR_FORBIDDEN`）。`includeHistory=true` 时以完整重建为准（返回 history 第一页 + `historySnapshotId`；`replay=[]`、`replayFrom=replayTo=lastSeq`，客户端不得再应用任何 replay）；`includeHistory=false` 时走增量 replay，且 `history`/`historyNextOffset`/`historyComplete`/`historySnapshotId` 字段全部省略（不输出空数组/false 占位）。`subscribe=false` 只做 attach/状态查询，不创建或替换订阅；若已有活动订阅则保持原订阅不变（不会因查询而中断事件流）。回放环按字节 LRU 淘汰。
- `afterSeq` 校验：`afterSeq < 0` 或同一 `epoch` 下 `afterSeq > lastSeq` → `ERR_INVALID_PARAMS`；客户端不得发送。若响应 `epoch` 与客户端记录的 `epoch` 不同，客户端必须**丢弃旧状态与本次 `replay`/`partial`**，改用 `{afterSeq:0, includeHistory:true}` 发起完整重建（重连规则见 §6.3）。
- `session.resume` 与 `session.history` 的 `historySnapshotId`/`snapshotId`：两者是**同一个不透明 id**（resume 返回的 `historySnapshotId` 可直接作为 `session.history.snapshotId` 分页请求参数；`session.history` 新建快照时返回的 `snapshotId` 同样可用于后续页）；快照在 TTL（默认 5 分钟）/有界缓存（默认 32 份）内有效，清理仅发生在 LRU 淘汰、会话最终化/移出注册表或 `host.shutdown`（`closing` 期间仍可读）；过期/未知 snapshotId → `ERR_NOT_FOUND (1002)`（消息说明需重新 resume/新建 snapshot），不回退到当前 history。
- `Partial` 形状（可序列化）：
  ```jsonc
  {"runId":"r1","userPrompt":"...","content":[...],"text":"...","thinking":"...",
   "tools":[{"id":"c1","name":"bash","status":"running|done|error","input":{...},"rawArgs":"...","resultPreview":"..."}]}
  ```
  `history` 与 `partial` 的分界：`agenthost` 的 shadow 在 run 开始（追加用户消息后）、每个 `TurnEnd` 后、自动/手动 compaction 后、手动 rebuild 后、run 结束后刷新，且 `ViewChanged` 先于对应的 `TurnEnd`/`Compaction`/`Done` 送达（手动 rebuild 无 `Compaction` 帧，仍发 `ViewChanged`）；因此 `history` 包含当时已提交的全部消息（含已完成的 turn），`partial` **不包含任何已完成 turn**（不设 `turns` 字段），只补当前未完成 turn 的流式文本/thinking/工具状态。`Partial` 为空时**省略该字段**（不输出 `null`；`WireCreateResult`/`WireResumeResult` 均按此规则）。
- **Partial 与 history 的去重/渲染规则（写死）**：`Partial` 只描述当前未完成 turn；正常 prompt 时 `ViewChanged` 在 `run.started` 之后、追加用户消息之后（`runtime.StartRun` 之前）把当前 run 的用户消息写入 `history`，因此客户端用 `history + partial` 重建时**不得再次渲染 `partial.userPrompt`/`partial.content`**（history 已包含该用户消息；仅按 `runId` 对齐到未完成 assistant/tool 状态）。`partial.userPrompt`/`partial.content` 仅用于 `includeHistory=false`、`replayTo=run.started.seq` 或 live 场景的展示与去重键；若 history 因竞态尚未包含该用户消息（如恰在 `run.started` 与后续 `ViewChanged` 之间），客户端按 `runId` 只补一次，不得与 history 的最后一条 user 消息重复。

### 4.5 错误码

JSON-RPC 标准码 + host 区间；HTTP 传输层映射：

| 名称 | 数值 | 含义 | 典型触发 |
|---|---|---|---|
| `PARSE_ERROR` | -32700 | JSON 解析失败 | 畸形 JSON |
| `INVALID_REQUEST` | -32600 | 非请求/缺字段/批量非法 | 缺 `method`、数组超限 |
| `METHOD_NOT_FOUND` | -32601 | 未知方法 | `__nope__` |
| `INVALID_PARAMS` | -32602 | 参数解码/校验失败 | 缺 `sessionId`、非法枚举 |
| `INTERNAL_ERROR` | -32603 | 内部错误（不泄露栈/密钥） | panic 恢复后 |
| `ERR_UNAUTHORIZED` | 1001 | 未 `hello`/token 错误 | 未认证先调方法 |
| `ERR_NOT_FOUND` | 1002 | 会话/资源不存在或不可见 | 未知 session、未知 `snapshotId`/资源、已最终化关闭的 ID（close 结果缓存过期后）；**反向请求响应中的未知/迟到/跨 lease 一律不返回本错误**（HTTP `204` / socket 忽略，见 §4.1/§4.7） |
| `ERR_BUSY` | 1003 | 状态矩阵不允许 | 维护期 prompt、运行期 compact |
| `ERR_FORBIDDEN` | 1004 | 角色/归属不允许 | observer 写操作、他人 owned 会话 |
| `ERR_UNAVAILABLE` | 1005 | 能力/配置未启用 | 关闭 daemon 前台、未启用 capability |
| `ERR_CONFLICT` | 1006 | 状态冲突 | 同 `clientPromptID`/`clientRequestID` 不同 payload、`tool.input` 同 `inputSeq` 不同 payload（`tool.attach` 冲突用 `ERR_ATTACHED`） |
| `ERR_CLOSED` | 1007 | 会话/host 正在或已经关闭 | close 后调用 |
| `ERR_DEADLINE` | 1008 | 操作超时 | close grace 到期、请求超时 |
| `ERR_NOT_A_COMMAND` | 1009 | `session.invoke` 不是 slash 命令 | `/nope` |
| `ERR_UNSUPPORTED` | 1010 | 不支持的命令/能力 | 不支持的命令形态、observer 观察受限 |
| `ERR_DETACHED` | 1011 | 连接/附件已 detach | 工具已分离 |
| `ERR_VERSION_UNSUPPORTED` | 1012 | 协议版本不匹配 | v1/v3 |
| `ERR_ATTACHED` | 1013 | call 已被其他连接附着 | `tool.attach` 冲突 |
| `ERR_NO_SUCH_CALL` | 1014 | 工具调用不存在/已结束 | attach 过期 call |
| `ERR_CANCELLED` | 1015 | 请求被主动取消 | cancel/timeout |
| `ERR_PAYLOAD_TOO_LARGE` | 1016 | 帧/日志/DTO/图片/历史页超限 | 32 MiB 上限、inline image、history page |
| `ERR_INTERNAL_TIMEOUT` | 1017 | 内部等待超时 | 后台关闭超时等 |
| `ERR_LEASE_EXPIRED` | 1018 | HTTP lease 缺失/过期/不属于本 principal | 请求未带有效 `X-Pigo-Lease`、TTL 到期；客户端应重新 `hello` |
| `ERR_RUN_FAILED` | 1019 | run 因 provider/tool/内部错误失败（非取消） | `done.error` |
| `ERR_PERSIST_FAILED` | 1020 | 会话持久化写失败 | `done.saveWarning`、`session.close.saveWarning`、`session.close` 结果告警 |

映射到 Go sentinel：`ErrUnauthorized`→1001、`ErrNotFound`→1002、`ErrBusy`→1003、`ErrForbidden`→1004、`ErrUnavailable`→1005、`ErrConflict`→1006、`ErrClosed`→1007、`ErrCloseTimeout`→1008、`ErrNotACommand`→1009、`ErrUnsupported`→1010、`ErrDetached`→1011、`ErrVersionUnsupported`→1012、`ErrAttached`→1013、`ErrNoSuchCall`→1014、`ErrCancelled`→1015、`ErrPayloadTooLarge`→1016、`ErrInternalTimeout`→1017、`ErrLeaseExpired`→1018、`ErrRunFailed`→1019、`ErrPersistFailed`→1020；未知错误→-32603（message 用泛化文案，细节写 diag）。

HTTP 状态：JSON-RPC 应用错误按 JSON-RPC 惯例返回 **HTTP 200 + error 对象**；纯响应 POST 接受/重复/迟到/未知（含仅含过期/未知反向响应的请求）一律 `204`，不返回错误对象也不改变 pending 状态；仅无法解析为 JSON-RPC 的 HTTP 体 → `400`；传输层错误：`401` 缺/错 Bearer/`hello` token 或无效/过期 ticket；`403` Origin/Host 校验拒绝（在进入 RPC 前；角色/归属/能力拒绝一律为 HTTP 200 + JSON-RPC `ERR_FORBIDDEN (1004)`/`ERR_UNAVAILABLE (1005)`，不是 HTTP 403）、`404` 未知路径、`405` 方法不对、`413` 超限、`415` Content-Type、`429` 限流、`503` 正在关停。JSON-RPC `-32700` 若能被解析出 `id` 仍返回 200 error；完全无法解析则 400。

### 4.6 幂等、重试与取消

- **`session.prompt`**：`clientPromptID` 必填，非空、≤128 字节。manager 维护有界幂等表（每会话默认 1024 项 / TTL 1h）：
  - 幂等表按 **`(sessionId, clientPromptID)`** 索引（同一 session 生命周期内）；同 ID 同 payload（`text`、`content`、`display`、`skills` 规范化后比较）→ 返回首次受理的 `{state, runId?, queueId?}`，**不重复追加用户消息**；幂等重放只用于让客户端知道“已被受理”，**不代表当前仍在队列/运行**（队列项可能已出队/完成；客户端应以 `session.state`/事件为准）；
  - 同 ID 不同 payload → `ERR_CONFLICT (1006)`；
  - 服务端重启/会话重装后幂等表清空：重试可能重复提交；客户端不得自动重试 prompt（与 superseded spec §4.2 一致）。
  - `content` 为结构化 wire 内容（文本/图片内联）；**manager 不把 `text` 交给 `ui.BuildUserContent` 解析本地图片路径**；`content` 与 `skills` 同时出现时，host 把技能展开后的文本块置于内容前部（与本地 `ComposePrompt` 的语义一致），并在测试中固定顺序。inline 图片总量 > `maxInlineImageBytes` → `ERR_PAYLOAD_TOO_LARGE`。
- **`session.create`**：可选 `clientRequestID`。幂等表作用域写死为 **`(principal, clientRequestID)`**：同一 principal 下同 ID 返回同一 `SessionInfo`（在 reservation/结果表 TTL 内，且返回前重新做当前连接的 cwd 可见性校验）；幂等重放**不创建第二个会话**，仍按本次调用 `subscribe` 为调用方建立/替换订阅并返回最新 `State`（若原会话已 close/过期 → `ERR_CLOSED`/`ERR_NOT_FOUND` 并清除该幂等项；若原会话已被其他 lease 拥有 → `ERR_FORBIDDEN`，不接管）；不同 principal（不同 token）即使 ID 相同也各自创建；ID 与请求的 `cwd/model/title` 不同 payload → `ERR_CONFLICT`；`subscribe` 不参与 payload 比较。`cwd` 校验按 §5.4，校验失败不留下 reservation。
- **`tool.input`**：`inputSeq` 单调；服务端对 `inputSeq <= lastAcceptedSeq` 返回 `{ok:true, duplicate:true}` 而不重复入队；同序号不同 payload 返回 `ERR_CONFLICT`。
- **只读与幂等方法**：`session.state`/`history`/`list`/`commands`/`reports`/`hello` 可安全重试；`session.cancel`、`client.detach`、`session.detach` 幂等（重复调用返回一致结果）；`session.close` 幂等——重复/并发调用等待同一次最终化并返回同一结果（`saveWarning` 相同），**不**返回 `ERR_CLOSED`；`ERR_CLOSED (1007)` 只用于 `closing` 期间启动新操作（`session.prompt`/`compact`/`rebuild`/`reload`/`setModel`/`setThinking`/`setMCP`/`fetchModels`/`invoke`/`tool.attach`）；`closing` 期间仅允许 `session.state`/`session.history`/`session.close`/`session.detach`（`session.resume` 及一切写/启动类方法 → `ERR_CLOSED (1007)`；`session.close` 幂等）；最终化完成移出注册表后访问已关闭 ID 的方法返回 `ERR_NOT_FOUND (1002)`（`session.resume` 从磁盘恢复为新 epoch；`session.close` 仅在其结果缓存 TTL 内幂等返回同一 `WireCloseResult`，过期后 `ERR_NOT_FOUND`）。
- **取消**：`session.cancel` 使用 `Host.CancelDetailed()`，取消当前 run、`/sh`（`running:true`）或可取消的 maintenance（仅 compact/rebuild；reload/mcp/fetch 不可取消，按 §4.10）；取消是异步的，最终结果通过 `done` / RPC 结果与状态确认；对不可取消 op 返回 `{cancelled:false, running:true, operation:...}`。无 `turnId` 字段。
- **ctx 语义**：RPC 请求没有传输层 deadline 字段；HTTP/客户端超时只是调用方本地放弃等待。`session.prompt` 异步返回，本地超时不影响已受理的 run；`compact`/`rebuild` 的 op 生命周期由 host 的 `opCtx` 控制，调用方断线不取消（但 op 可被 `session.cancel` 取消）；`reload`/`fetchModels` 不可取消（断线后继续完成，可通过 `session.state`/`session.report` 观察）；`/sh` 可被 `session.cancel` 取消（`running:true`）。
- **lease 重试**：HTTP 请求返回 `ERR_LEASE_EXPIRED (1018)` 时，客户端应重新 `hello` 取得新 lease，再 `session.resume`；不要盲目重放 prompt（prompt 幂等表按 `(sessionId, clientPromptID)`、随会话生命周期，不跨会话/会话重装）。
- **禁用自动重试**：客户端库不得对 `session.prompt` 自动重试；只对幂等键已保证幂等的请求可按策略重试。

### 4.7 反向请求：`ask` 与 `permission`

两者都是**服务端发起的 JSON-RPC 请求**（带 `srv-` id），客户端通过正常响应通道答复：

```jsonc
// Ask（question 工具）；字段与 hostapi 的独立 DTO WireAsk* 一一对应
{"jsonrpc":"2.0","id":"srv-12","method":"ask.request","params":{
  "sessionId":"s1","requestId":"<128-bit random, server-generated; id=srv-+requestId>",
  "questions":[{ "question":"...", "options":["..."], "multi":false }],
  "timeoutMs": 300000}}
// 客户端响应：answers 与 questions 按索引一一对应（AskResponse.Answers）
{"jsonrpc":"2.0","id":"srv-12","result":{"answers":[{"selected":["..."],"text":"free-form"}]}}
// 或错误：{"jsonrpc":"2.0","id":"srv-12","error":{"code":1015,"message":"cancelled"}}

// Permission
{"jsonrpc":"2.0","id":"srv-13","method":"permission.request","params":{
  "sessionId":"s1","requestId":"<128-bit random, server-generated; id=srv-+requestId>",
  "callId":"c7","toolName":"bash","summary":"rm -rf /tmp/x","cwd":"/work/proj","timeoutMs":60000}}
{"jsonrpc":"2.0","id":"srv-13","result":{"allow":true,"always":false}}
```

> Permission DTO 固定为：`WirePermissionRequest{sessionId, requestId, callId, toolName, summary, cwd, timeoutMs}`、`WirePermissionResponse{allow, always}`（`summary` 由最终 `call.Arguments` 经 `trust.ToolCallSummary` 计算，`cwd` 为会话有效 cwd；不传原始 `Arguments`/路径详情）。
> Ask DTO 固定为：`WireAskQuestion{question, options, multi}`（JSON tag 显式，**不含** `header`；`agentcore.AskQuestion` 目前无 `header`）；`WireAskAnswer{selected, text}`（**不含** `question`/`custom`；按索引对应）。若未来 `AskQuestion` 增加字段，必须先在此处升级 schema。转换器 `hostwire.ToWireAskRequest(agentcore.AskRequest)` / `hostwire.FromWireAskResponse(hostapi.WireAskResponse)` 位于 `internal/hostwire`（由 `hostmanager`/`hostremote` 调用；`agenthost` 不导入 `hostwire`/`hostapi`），`hostapi` 只定义值类型。

规则：

- **投递目标**：只投递给**当前 owner lease 的控制流**。socket 的控制流是连接本身；HTTP 的控制流是该 lease 为会话打开的 SSE 订阅（`session.resume` 返回的 `subscriptionId` 对应的流）。observer 不接收也不得回答。若 owner 在会话上没有可用的控制订阅/连接（SSE 尚未打开且仍在首开窗口内 → 排入该 subscription 控制队列；SSE 已断开且仍在 `reconnectGrace` 内 → 继续排入该 subscription 控制队列，重连后按序送达；首开窗口过期、宽限耗尽、订阅因溢出/替换被移除、lease 释放、请求 `timeoutMs` 到期 → **立即** permission 拒绝 / ask 返回错误），绝不无限等待；宽限期内原请求的超时计时不暂停、不重置。
- **排队窗口**：HTTP 上 `session.resume` 会先创建 subscription（带 `subTtlMs` 首开窗口，默认 30s）；在窗口内 SSE 尚未打开时，反向请求排入该 subscription 的控制队列，流打开后按序下发。SSE 流断开后若仍在 `reconnectGrace`（默认 30s）内，控制队列继续有效，反向请求排入队列并在重连后**仅送达一次**；首开窗口过期、宽限耗尽、订阅被移除、lease 释放或请求 `timeoutMs` 到期 → 失败。socket 连接即控制流，无此窗口/宽限。**控制队列有界**：默认最多 64 条/256 KiB（可配；条数按 pending 反向量计，字节按序列化 JSON 载荷计）。**淘汰策略写死**：拒绝触发超限的**新请求**，保留已排队 pending（permission 拒绝、ask 报错并记 `diag`）；绝不淘汰已入队项、绝不无限增长。**已送达标记**：每条 pending 记录 `deliveredAt`；新连接接管/重连只补发**未送达**项，已送达项不重发；对已送达项的重复/迟到响应仍按幂等处理（HTTP `204`/socket 忽略）。
- **关联与安全**：`requestId` 由服务端生成（≥128 bit 随机），pending 表以服务端生成的 `requestId` 为主键（JSON-RPC `id` 固定为 `"srv-"+requestId`，客户端响应携带该 `id`，服务端去 `srv-` 前缀查表）；不信任客户端自报的 `runId`/`turnId`。响应必须来自**同一 owner lease**、同一会话且 `epoch` 匹配；observer/其他 lease 的响应被忽略（不泄露 pending 状态）。客户端不能在 batch 中发送响应（§4.1）。
- 反向请求的 `timeoutMs`：`0` 视为“未设超时/等待到应答、断线或取消”（仅当配置 `Spec.PermissionTimeout`/`Spec.AskTimeout` 为负值时服务端才下发 `0`；默认配置下发 60000/300000）；客户端不得据此自行延长，服务端仍按上限与取消/断线规则收尾。
- `ask` 由 `agenthost.Prompter` 调用触发；响应 `answers` 的数量必须等于 `questions` 的数量，长度不符或字段缺失按错误响应处理（工具得到错误结果，不截断/补齐）；socket EOF、lease 释放/过期、detach、订阅移除/宽限耗尽、超时或取消时 `Prompter.Ask` 返回错误（HTTP SSE 短暂断流但 `reconnectGrace` 仍有效时继续排队，见 §4.7/§5.2）。TUI 本地仍用 `channelPrompter`；远程适配器把 `ask.request` 转给 TUI 的 ask 通道。
- `permission` 由 `Spec.Approver` 触发；`allow=true, always=true` 只设置**当前会话** `alwaysApproved`，不写 `trust.json`；`always=false` 仅本次放行；`deny` 或任何错误/超时/无控制流/控制流不可达（socket EOF 或 lease 释放/过期立即视为不可达；HTTP SSE 断流仅当 `reconnectGrace` 耗尽或订阅被移除）→ 阻断并返回解释文本（与 `hostserver.denyMessage` 一致）。**权限门默认拒绝（deny-on-error）**。
- `timeoutMs`：由服务端按 `Spec.AskTimeout`/`Spec.PermissionTimeout` 计算后**下发**（ask 默认 300000，permission 默认 60000，受服务端最大值限制）；客户端只展示/计时提示，不可通过响应覆盖。**权限请求的 `summary` 由最终 `call.Arguments` 经 `trust.ToolCallSummary` 生成**（在 hook `UpdatedInput` 与 schema 重校验之后），与 `PermissionRequest.InputPreview` 同源。超时后服务端取消请求并令对应 ask 报错/permission 拒绝；之后到达的响应按幂等忽略（HTTP 204 / socket 忽略）。
- 同一会话允许多个并行工具调用，因此可同时有多个 pending permission/ask（各自 id）；取消 run、关闭会话、owner lease 释放时全部失败并清理 pending。
- 反向请求的 HTTP 传输：通过控制 SSE 流下发；客户端响应独立 `POST /v2/rpc`（body 为单个 JSON-RPC response）→ 服务端返回 `204`（重复/迟到/未知同样 204）。socket 传输直接写一行响应。服务端按 `id` 关联；重复响应忽略，首次决定生效。
- 反向请求**不分配会话 Seq**，也不进入回放环（重连不重放已送达请求，仅按 `deliveredAt` 补发未送达 pending 项；已送达项的重复/迟到响应仍幂等忽略；未决请求按上述队列/宽限规则收尾）。

### 4.8 工具交互 wire 协议（capability `tools.attach`）

保留 `spec-tui-host-split §4.9` 的框架无关契约：host 不解释 `Kind`/`Data`；`Text` 必须可用。**工具交互走无序号控制通知，不占 Seq、不进回放环。**

```jsonc
// 客户端 → 服务端
{"jsonrpc":"2.0","id":"c-9","method":"tool.attach","params":{"sessionId":"s1","callId":"c7"}}
// → {"attachmentId":"a-1","callId":"c7","closed":false}

// 服务端 → 客户端控制通知
{"jsonrpc":"2.0","method":"event","params":{"type":"tool.view","sessionId":"s1",
  "data":{"attachmentId":"a-1","callId":"c7","viewSeq":5,
          "kind":"terminal","text":"plain fallback","data":{...},"dataOmitted":false}}}
{"jsonrpc":"2.0","method":"event","params":{"type":"tool.closed","sessionId":"s1",
  "data":{"attachmentId":"a-1","callId":"c7","reason":"ended"}}} // reason 枚举见 §4.4

// 客户端 → 服务端
{"jsonrpc":"2.0","id":"c-10","method":"tool.input","params":{"sessionId":"s1","attachmentId":"a-1","inputSeq":1,
  "input":{"kind":"key","data":{"bytes":"..."}}}}
{"jsonrpc":"2.0","id":"c-11","method":"tool.detach","params":{"sessionId":"s1","attachmentId":"a-1"}}
// → tool.input: {"ok":true} | {"ok":true,"duplicate":true}
// → tool.detach: {"ok":true}（未知附件幂等）
// DTO 类型：WireToolInput.input / WireToolViewData.data 为 json.RawMessage（不透明 JSON 值，无 any/interface）
```

规则：

- `tool.attach` 只能在活调用存在时成功；不存在/已结束 → `ERR_NO_SUCH_CALL (1014)`；同一调用已有附件 → `ERR_ATTACHED (1013)`；observer → `ERR_FORBIDDEN`；没有可用控制订阅/连接 → `ERR_UNAVAILABLE (1005)`。附件绑定到当前 lease 的控制流；在订阅首开窗口内可排队视图。
- `viewSeq` 是附件内单调序号；`tool.view` 是 **conflating 控制通知**：服务端只保留最新一条；客户端按 `viewSeq` 丢弃旧帧，**允许 viewSeq 跳跃**。`Data` 必须 JSON 可序列化，超限/失败时置 `dataOmitted:true`，`Text` 仍可用。因为不进有序号流，conflation 不会造成 Seq 空洞。
- `tool.input` 是无界 FIFO（保留 `agentcore.ToolSession.Recv` 的“不丢输入”语义），wire 侧有 `inputSeq` 幂等与每附件上限（默认 4096 条/1 MiB，超限返回 `ERR_PAYLOAD_TOO_LARGE` 或拒绝新输入，不静默丢最旧）；未知/已关闭/过期 `attachmentId` → `ERR_NO_SUCH_CALL (1014)`（`tool.detach` 对未知附件幂等返回 `{ok:true}`）；observer → `ERR_FORBIDDEN`；lease 失效 → `ERR_LEASE_EXPIRED`。
- 重连不复活：附件绑定连接/订阅；`client.detach`/`session.detach`/连接断开/lease 过期/订阅溢出/`tool.detach`/调用结束都触发 `Views` 关闭（对工具即 `Detached()`），并发送（若可达）`tool.closed`。重连后降级为 `tool.start`/`tool.end` 的文本视图，不重新 attach 同一 call（与本地“一次附着不重置”一致）。
- `tool.view`/`tool.closed` 的发送顺序：`tool.closed` 必须在 `tool.end` 有序号事件**之前**写出（沿用本地 `att.End()` 先于 `ToolExecutionEndEvent` 的顺序）；Web/远程客户端以 `tool.closed` 作为面板关闭信号。`tool.view`/`tool.closed` 不重放，断线期间丢失的视图以 `tool.end` 文本为准。
- 未授予 `tools.attach` 能力的 host/客户端：TUI 远程模式不展示交互面板，只渲染 `Text`/`tool.end`。

### 4.9 DTO 与序列化规则

1. **禁止上 wire**：`any` 字段（改为 `json.RawMessage` 或具名 DTO）、`error`（改为 `WireError{code,message,data?:json.RawMessage}`）、`func`、`chan`、`*runtime.Skill`、`Spec` 构造对象、`session.Store`/`MCP Manager`/`Plugin Manager`。
2. **JSON 编码约定**：所有导出 wire struct 字段必须有显式 JSON tag；时间统一 RFC3339Nano 字符串（UTC 规范化），**唯一例外**是 `WireMessage.timestamp`（Unix 毫秒整数，与 `agentcore` 消息一致）；枚举用字符串；未知字段忽略。
3. **独立 wire History/Message 与 Content DTO**：**不得**直接把 `agentcore.MessageList` / `agentcore.ContentList` / `agentcore.ToolResultMessage.Details any` 作为 wire 类型。定义：
   - `WireContent`：`{type:"text"|"thinking"|"toolCall"|"image", text?, thinking?, toolCallId?, name?, arguments?:json.RawMessage, imageData?, mimeType?}`（**值结构体，无 interface**；非法 `arguments` 按字符串编码规则与 `agentcore.ToolCallContent.MarshalJSON` 对齐）；
   - `WireContentList []WireContent`（静态类型切片，满足反射守卫）；
   - `WireMessage`：`role` ∈ `user|assistant|toolResult|compaction`，公共字段 `role`、`content: WireContentList`、`timestamp`（**Unix 毫秒整数**，与 `agentcore` 消息一致；wire 其余时间字段用 RFC3339Nano UTC 字符串）、`origin?`、`contentOmitted?`（消息级降级标记，见第 9 条；任何 role 均可出现）；user 可带 `origin`；assistant 带 `api/provider/model/usage?:WireTokenUsage/stopReason?/errorMessage?/responseModel?/responseId?`（`WireAssistantMessage`）；toolResult 带 `toolCallId/toolName/isError/details?:json.RawMessage/detailsOmitted?`/`contentOmitted?`（`WireToolResult`）；compaction 带 `summary/tokensBefore?/coveredMessages?/userInstructions?:WireUserInstructionBlock/details?:json.RawMessage`；
   - 转换器集中在 `internal/hostwire`：`ToWireMessages(agentcore.MessageList)`、`ToWireContentList(agentcore.ContentList)`、`ToAgentContentList(hostapi.WireContentList)`（结果加 `error` 或降级说明）、`ToWireAskRequest`、`FromWireAskResponse`、`ToWireTrustDecision`。它们逐字段拷贝/深拷贝，对 `Details` 按第 4 条降级。`hostapi` 不导入 `agentcore` 或任何接口/含 `any` 类型；`agenthost` 不导入 `hostapi`/`hostwire`；`hostmanager`/`hostremote` 负责调用 `hostwire`，`agenthost` 自有 DTO 经 `hostconvert` 转换。
   - **`agenthost` 自有 DTO 的转换器**（`hostwire` 不导入 `agenthost`，故单独成包）集中在 `internal/hostconvert`：`WireSnapshot`/`WireState`（含 `ResumeHint`）、`WireEvent`（全部 `agenthost.Event` 具体类型，含 `ViewChanged` 的本地/内部映射）、`WireOutcome`（`Outcome`）、`WireCloseResult`（`CloseResult`）、`WireCancelResult`（`CancelDetailed`）、`WireCompactionEvent`、`WireTelemetryEvent`、`WireQueuedPrompt`；由 `hostmanager`（编码）与 `hostremote`（解码）调用。
   - **DTO 清单（冻结）**：除第 3 条外，wire 另需独立值类型（全部显式 JSON tag，无 `any`/`error`/interface）：
     - 内容/消息：`WireContent`/`WireContentList`/`WireMessage`/`WireAssistantMessage`/`WireToolResult`/`WireTokenUsage{inputTokens, outputTokens}`/`WireUserInstructionBlock{summary, verbatim}`；
     - Ask/Permission：`WireAskRequest`/`WireAskQuestion`/`WireAskAnswer`/`WireAskResponse`/`WirePermissionRequest`/`WirePermissionResponse`；
     - 快照/状态：`WireSnapshot`（子 DTO `WireSessionInfo`/`WireModelInfo`/`WireBudgetInfo`/`WireToolInfo`/`WireUsageInfo`/`WireCompactionInfo`/`WireSkillRef`/`WireSkillInfo`/`WireSkillParam`/`WireServerStatus`/`WireGateSnapshot`/`WireReloadState`/`WireCommandInfo`/`WireModelChoice`/`WireSessionSummary`/`WireSubAgentSnapshot`/`WireSubAgentBlock`/`WireToolTiming`/`WireComposedPrompt`）/`WireTrustInfo`/`WireTrustDecision`（`undecided`/`trusted`/`untrusted`）/`WireState`/`WireSessionView`；
     - 事件/分页：`WireEvent{type, sessionId, epoch?, seq?, runId?, data: json.RawMessage}`（`data` 为具名事件 DTO：`WireRunStartedData`/`WireTextDeltaData`/`WireThinkingDeltaData`/`WireTurnEndData`/`WireToolStartData`/`WireToolEndData`/`WireSubAgentProgressData`/`WireSubAgentEndData`/`WireCompactionStartData`/`WireDoneData`/`WireNoticeData`/`WireQueueUpdateData`/`WireReloadNoticeData`/`WireSessionClosedData`/`WireStateChangedData`/`WireResyncRequiredData`/`WireStreamReadyData`/`WireToolViewData`/`WireToolClosedData`/`WireServerShutdownData`；`compaction` 事件的 data 为 `WireCompactionEvent`，`telemetry` 事件的 data 为 `WireTelemetryEvent`（不另设 data DTO））/`WirePartial{runId, userPrompt, content, text, thinking, tools}`/`WirePartialTool{id, name, status, input: json.RawMessage, rawArgs, resultPreview}`/`WireCompactionEvent`/`WireTelemetryEvent`/`WireQueuedPrompt`/`WireHistoryPage`；
     - 子 agent 转录（可选能力 `session.subagentTranscript`）：`WireSubAgentTranscriptParams`、`WireSubAgentBlockVersion`、`WireSubAgentTranscriptBlock`、`WireSubAgentTranscriptResult`。字段与 JSON tag 与 `agentcore.SubAgentTranscript*` 逐字段一致（`WireSubAgentTranscriptBlock` 沿用既有 `WireSubAgentBlock` 的命名空间前缀但携带分片偏移 `textStart`/`argsStart`/`resultStart`/`diffStart`、`*Present`/`*More` 与诚实标志 `omitted`/`liveCapped`；`blocks` 始终为数组）；`internal/hostapi/subagent.go` 只声明常量与 DTO、不 import `agentcore`，与 `agentcore` 的常量一致性由 `hostwire` 测试锚定；转换器在 `internal/hostwire/subagent_transcript.go`；
     - 方法结果：`WireHelloResult`/`WireHostStatus`/`WireEventTicket`/`WireIssueTokenResult`/`WireDetachResult`/`WireShutdownResult`/`WireCreateResult`/`WireResumeResult`/`WireCommandsResult`/`WireListSessionsResult`/`WireListModelsResult`/`WireListSkillsResult`/`WireSkillDetailResult`/`WireReportResult`/`WireSubmitResult`/`WireSetResult`/`WireFetchResult`/`WireCompactResult`/`WireRebuildResult`/`WireReloadResult`/`WireOutcome`/`WireCloseResult`/`WireCancelResult`/`WireError{code,message,data?}`；
     - 工具交互：`WireToolAttachment`/`WireToolView`/`WireToolClosed`/`WireToolInput{attachmentId, inputSeq, input: json.RawMessage}`/`WireToolInputResult`；`WireToolView.data`/`WireToolViewData.data` 为 `json.RawMessage`（`dataOmitted` 时省略或空）；不透明 JSON 一律 `json.RawMessage`，禁止 `any`/map[string]any 透传。
     - 枚举：`WireThinkingLevel`（`off`/`minimal`/`low`/`medium`/`high`/`xhigh`/`max`）。
     `WireTelemetryEvent.toolDurationsMs` 为 `map[string]WireToolTiming`，`WireToolTiming{count,totalMs}`。任何方法的结果字段不得为 `any`/`error`/interface；`WireEvent.data`、`WireError.data`、`WirePartialTool.input`、`WireToolInput.input`、`WireToolViewData.data` 统一使用 `json.RawMessage` 承载具名/不透明 JSON 值；解码方按 `type` 分派并在未知类型时忽略。
   - History 分页与 `TurnEnd`、`session.view`、`ReloadResult.View`、`session.prompt.content` 统一使用该 DTO。
4. **`Details`**：
   - 序列化为 `json.RawMessage`，上限默认 256 KiB/字段（`Spec.MaxDetailsBytes`/manager 配置项；无 CLI flag）；超过或 `json.Marshal` 失败 → 不发送原文，置 `detailsOmitted=true` 并给简短说明；`DetailsShared` 仅 host 内部，不出现在 wire。
   - 客户端不得依赖 `Details` 解码后的 Go 动态类型（`float64` vs `int`、struct vs map）；TUI 的 toolcard 做类型容错。转换器必须测试 `Details` 为 nil、普通 JSON、超大值、不可序列化值（如含 `func`/`chan` 的自定义 struct——检测并降级，不能 panic）。
5. **Prompt 图片/内容**：`session.prompt` 的 `content` 用 `WireContentList`（`text`/`image` 块；image 为 base64 + mime，客户端内联提供）；服务端校验 MIME/大小/数量（≤ `maxInlineImageBytes`、张数 ≤ `maxInlineImages`），拒绝本地路径形式，返回 `INVALID_PARAMS (-32602)`/`ERR_PAYLOAD_TOO_LARGE (1016)`。`session.prompt.text` 的语义固定为：**`content` 为空时**它是单个纯文本块的正文；**`content` 非空时**它仅作展示/摘要，不追加到消息内容（`display` 缺省取 `text`，再缺省取 `content` 首个文本块摘要）；任何情况下 **wire 路径不调用 `ui.BuildUserContent`**。本地进程内 `Submit` 保留原 `Raw` 图片路径语法。`ComposePrompt`/`ReloadResult` 的文本/技能投影不得触发本机图片读取。
6. **`TrustInfo.Decision`**：三态枚举 `Undecided`/`Trusted`/`Untrusted`（**没有 `disabled` 枚举值**）的唯一定义与 `String()` 方法一起移到 stdlib-only 叶子 `internal/trustdecision`（`type Decision int`；常量与 `String()` 均在 `trustdecision` 定义，Go 不能在别名类型上声明方法）；`internal/trust` 用类型/常量别名再导出（`type Decision = trustdecision.Decision`；`Undecided/Trusted/Untrusted` 常量别名），现有 `trust` 调用方与 `TrustInfo.Decision` 保持兼容（`internal/trust` 本身仍导入 runtime/agentcore，不能被 `hostwire` 导入）；`Manager.SetDecision` 等现有方法留在 `trust`。wire 用 `WireTrustDecision` 字符串（`undecided`/`trusted`/`untrusted`）；`hostapi` 定义自己的字符串常量与 `WireTrustInfo{enabled, found, decision, sessionTrusted, alwaysApproved}`，**不导入 `trust`/`trustdecision`**；`enabled=false` 表示信任子系统不可用（此时 `decision` 仍为 `undecided`）。映射由 `internal/hostwire.ToWireTrustDecision` 完成（入参 `trustdecision.Decision`），映射表测试覆盖全部枚举值与未知字符串（归一化为 `undecided`）。
7. **`SkillParam`**：wire 保持 `{index, rest, default, placeholder}`（由 host 预渲染 `Syntax()` 的占位符），不把方法/函数依赖带上线。
8. **`Skills()`** 不上线；`SkillInfo.Body` 仅在 `session.skillDetail` 返回，不进入每帧 `State`。
9. **`SessionView.History` / `ReloadResult.View` / `session.history`**：
   - 全部走 `WireMessage` 转换；深拷贝在转 DTO 前完成；
   - `session.history` 分页（`offset`/`limitMessages`/`maxBytes`，每页软上限 ≤ `maxHistoryPageBytes` 默认 4 MiB；`maxBytes` 缺省或 0 = `maxHistoryPageBytes`、负数 → `ERR_INVALID_PARAMS`、有效值夹在 `[1 KiB, maxHistoryPageBytes]`；**单条消息序列化后超过软上限时允许一页只含该消息**，并在响应中置 `pageOversize=true`，但硬上限仍为协议帧 32 MiB；若单条 > 32 MiB 则该条以 `contentOmitted=true`+文本占位降级，不直接断流），返回 `WireHistoryPage{messages, nextOffset, complete, snapshotId, pageOversize?, contentOmitted?}`；`limitMessages` 缺省或 0 = 200、负数 → `ERR_INVALID_PARAMS`、>1000 夹到 1000；`offset` 缺省 0，语义为**不可变 history 快照内的 0-based 消息索引**，负数 → `ERR_INVALID_PARAMS`；`complete=true` 等价于 `nextOffset` 已到达快照末尾；`contentOmitted` 是页级布尔（本页任一消息被降级即 true），被降级的该条 `WireMessage` 同时置 `contentOmitted=true` 并以文本占位；缺省 `snapshotId` 时新建快照并在结果返回；无论 `maxBytes` 多小，只要还有消息，每页至少前进一条消息，不产生空页死循环；`offset` 超界返回空页且 `complete=true`；`offset` 非法（负数）→ `ERR_INVALID_PARAMS`；过期/未知 `snapshotId` → `ERR_NOT_FOUND (1002)`。`session.view` 仅 idle 且受单包上限，超大时建议客户端改用 `session.history`；
   - `ReloadResult` 可包含 `view`；若超过上限，host 将 `view` 置 `null` 并置 `viewOmitted=true`，客户端随后调 `session.history`/`session.view`（测试覆盖）。
10. **`Empty` 集合**：所有列表 DTO 统一序列化为 `[]`（初始化空切片），不输出 `null`（除明确可空的 `state?`/`details`/`error?`/`saveWarning?` 等可选字段；`partial` 无活动 run 时省略而非 `null`）；测试断言。
11. **`snapshot`/`state`**：`State{snapshot, subAgents, subAgentsVersion, rev, resumeHint}` 中 `snapshot` 使用既有 Snapshot 的稳定 DTO + `Rev`；不得包含 API key/credential/内部指针；`Skills` 只放 `SkillRef`，正文只在 `skillDetail`。
12. **`Outcome`（`session.invoke`）**：`WireOutcome{text, prompt?, action, compact?, rebuild?, reload?}` 与 `agenthost.Outcome{Text, Prompt, Action, Compact, Rebuild, Reload}` 一一对应：`action=true` 表示命令作为 action 执行（不启动 run）；`prompt` 非空且 `action=false` 是 prompt-command 形态，客户端把 `prompt` 作为下一条用户输入提交（沿用 TUI `startPrompt`）；`compact/rebuild/reload` 为结构化结果（`WireCompactResult{applied,noOp,summary,event?:WireCompactionEvent,saveWarning?:WireError}`、`WireRebuildResult{summary,body}`、`WireReloadResult{view?:WireSessionView,summary,skills,removed,viewOmitted?}`；`reload` 若超限置 `viewOmitted=true`/`view=null`）。不返回 Go 接口/函数/channel；`/sh` 结果文本上限与 `tool.end` 相同（超限标记截断）。
13. **schema**：`internal/hostapi/schema.go`（或 `schema.json`）列出方法→params/result 类型、事件 data 类型、错误码、能力；CI 测试校验 golden 示例与 schema 一致，并检查 `Host`/`Event` 映射完整。
14. **安全**：错误消息不得包含 token、API key、provider 原始响应；`host.status`/`State` 不包含凭据；`Snapshot` 不含 APIKey；`state.changed` 的 `state` 若超过 64 KiB 不内联；日志只走 `diag` 或 host 日志文件，不写客户端事件；`Details`/History/错误不得回显 host 本地图片路径（远程 prompt 不读路径）。

### 4.10 状态语义矩阵（wire 视图）

沿用 `spec-tui-host-split §4.3` 的内部状态，wire 只暴露结果：

| 操作 | idle | prompt / auto-compact | compact-attempt | attempts-between | maintenance（reload/rebuild/mcp/fetch/new-resume） | `/sh` in-flight |
|---|---|---|---|---|---|---|
| `session.state` / `session.commands` / `listModels` / `listSkills` / `skillDetail` / `composePrompt` / `session.list` | 读 | 读 | 读 | 读 | 读 | 读 |
| `session.history` | 读 | 读 | 读 | 读 | 读 | 读 |
| `session.subagentTranscript` | 读 | 读 | 读 | 读 | 读 | 读 |
| `session.view` | 读 | `ERR_BUSY` | `ERR_BUSY` | `ERR_BUSY` | `ERR_BUSY` | `ERR_BUSY` |
| `session.report` | 读 | `ERR_BUSY` | `ERR_BUSY` | 读（`perf reset` 仅 owner） | `ERR_BUSY` | `ERR_BUSY` |
| `session.prompt` | `started` | `queued` | `queued` | `queued` | 除 auto-reload 合并 pending 外 `ERR_BUSY` | `ERR_BUSY`（`/sh` 占住入口） |
| `session.cancel` | `cancelled:false` | 取消 run，`true` | 取消本次尝试，`true` | `false` | rebuild → `true`；其余 `false` | 取消 `/sh`，`true` |
| `session.compact` | 执行 | `ERR_BUSY` | `ERR_BUSY` | 执行（retry） | `ERR_BUSY` | `ERR_BUSY` |
| `session.rebuild` / `session.reload` / `session.setMCP` / `session.fetchModels` | 执行 | `ERR_BUSY` | `ERR_BUSY` | `ERR_BUSY` | `ERR_BUSY` | `ERR_BUSY` |
| `session.create` / `session.resume`（新会话绑定） | 执行 | 对新会话执行；不影响本 lease 已 owned 的其他会话 | 同左 | 同左 | 同左 | 同左 |
| `session.setModel` / `session.setThinking` | 执行 | **允许**（写 pending，下一轮生效） | `ERR_BUSY` | `ERR_BUSY` | `ERR_BUSY` | `ERR_BUSY` |
| `session.invoke` | 按命令白名单 | 按命令（只读/白名单命令可用；写命令受 capability/命令白名单约束） | 按命令 | 按命令 | `ERR_BUSY` | `ERR_BUSY` |
| `tool.attach` | `ERR_NO_SUCH_CALL` | 仅当前 run 的活调用 | `ERR_NO_SUCH_CALL` | `ERR_NO_SUCH_CALL` | `ERR_NO_SUCH_CALL` | `ERR_NO_SUCH_CALL` |
| `session.close` | 执行（幂等） | 取消并等待（幂等） | 可调 | 可调 | 可调 | 取消并等待 |
| `session.detach` / `client.detach` | 执行 | 执行（不取消 run） | 执行 | 执行 | 执行 | 执行（不取消 `/sh`） |
| `host.shutdown` | 执行 | 取消所有 | 执行 | 执行 | 执行 | 取消所有 |

补充：

- `reporting > 0` overlay 按 `spec-tui-host-split §4.3`：写操作/启动 op 返回 `ERR_BUSY`，纯读投影可用；`session.prompt` 走同一套。
- `session.prompt` 的 `state` 是 `agenthost.SubmitState` 的稳定字符串；`SubmitRefused` + nil error 的内部态不得出现在 wire；若内部拒绝且无错误，映射为 `ERR_BUSY` 或 `ERR_CLOSED`（按 closing 判定）。
- 状态判断以 host 内部 `Snapshot` 派生为准；客户端不得通过 `Snapshot.Operation` 字符串判断控制逻辑（wire 文档同样声明 `operation` 仅展示）。`session.cancel.operation` 与 `Snapshot.Operation` 的映射写死：`run`←`prompt`/`auto-compact`；`shell`←`Snapshot.ShellBusy`；`reload`←`reload`/`auto-reload`；`compact-attempt`/`rebuild`/`mcp`/`fetch`/`new-resume` 1:1；`idle`/`attempts-between` → 无活动操作（缺省）。
- 取消语义以 §4.3/§4.6 为准：`session.cancel` 可取消 run、`/sh`、compact-attempt、rebuild；`reload`/`mcp`/`fetch`/`new-resume` 不可取消（返回 `cancelled:false, running:true, operation`）。

---

## 5. 传输层设计

### 5.1 本地传输：NDJSON over socket / named pipe

- 复用 `internal/hostpath`：POSIX `server.sock` (`0600`)；Windows `\\.\pipe\pigo-<hash>`（owner-only DACL + 客户端校验 owner）；token 文件 `server.token` (`0600`)；状态文件 `server.json`；单实例探测/陈旧清理。
- 每个 JSON-RPC 消息一行 JSON（NDJSON），UTF-8，无内嵌换行（`\n` 转义）；`maxLineBytes` 默认 32 MiB。批量仅允许请求（§4.1），响应按 `id` 关联。
- 连接建立后第一条必须是 `hello`（携带 token）；`hello` 成功即创建一个 **connection lease**（`leaseId` 返回给客户端，但 socket 上 lease 绑定连接，后续方法无需再传）；未认证前除 `hello` 外一律 `ERR_UNAUTHORIZED`；认证失败/版本不支持 → 回复错误并关闭连接（防暴力枚举与半兼容）。
- 并发：读循环为每条消息起独立 handler goroutine（或 worker pool，保证 `cancel`/反向响应/`client.detach` 不被长请求阻塞）；写由连接级 `writeMu` 串行化；响应与通知可交错（靠 `id`/`method` 区分）。
- 事件下发：一个连接可拥有多个会话（`session.create` 多次），每个会话对应一个绑定该连接的 subscription；`session.resume` 原子返回 replay + 后续 live，`session.create` 也可随后 resume/订阅。有序号事件写入同一连接时按 hub 分配 Seq 顺序；**单个 subscription 队列溢出只摘除该会话订阅并尽量发送 `resync.required`，不关闭连接、不影响同连接其他会话**；只有连接写阻塞超过 `writeGrace`（默认 2s）才关闭该连接（所有订阅移除，lease 释放）。慢消费者不得阻塞 hub/agent loop。
- `client.detach`：先完成释放（本 lease 全部 owned → ownerless；observers 移除；pending ask/permission 拒绝/报错；subscription 移除）再回包。**v2 明确语义：detach 后连接与 lease 仍有效，可再次 `session.create`/`session.resume`；** 客户端也可在回包后关闭连接（EOF 释放幂等，不会重复释放已被新连接接管的会话）。连接 EOF 同样触发释放，**不取消运行中的 turn**。此点与 v1 `hostserver.conn` 的“detached 连接拒绝后续工作”有意不同：v1 的既有测试在 P5 迁移并改为断言 v2 语义（TC-COMPAT-005）；若实现选择返回致命错误则必须同步修改本 spec 与全部 lease/detach 测试，不得两种行为并存。
- 心跳：socket 连接存活即 lease 存活；可用 `ping`/`pong` 或 rely on 传输保活；`host.status` 可探活。
- 认证失败关闭连接；畸形 JSON（`-32700`）、未知方法（`-32601`）、无效参数（`-32602`）均不立即断连（除认证失败）；超大行 → `ERR_PAYLOAD_TOO_LARGE` 并关闭（防内存耗尽）。
- `session.detach` 只释放该会话；lease 仍可创建/恢复其他会话。

### 5.2 HTTP 绑定：JSON-RPC 2.0 over POST + SSE

**启用与绑定**：

- 默认不启用 HTTP。`pigo serve --http 127.0.0.1:0`（或显式 `host:port`）启用；端口为 0 时由内核选空闲端口并写入 `server.json`：
  ```json
  {"pid":123,"version":"...","startedAt":"...","socket":"/path/server.sock",
   "http":{"addr":"127.0.0.1:54321","scheme":"http","tls":false}}
  ```
- **默认只允许 loopback**（`127.0.0.0/8`、`::1`）。非 loopback 地址必须同时给出 `--http-allow-remote` 与 TLS 配置（`--http-tls-cert/--http-tls-key`；或未来自签+指纹），否则启动失败（错误说明）。
- HTTP token（**P6 必须有 owner 与 observer 两个来源**）：
  - Owner token：`http.token`，启用 HTTP 时生成高熵随机 token（≥256 bit），写入状态目录 `http.token`（`0600`，Windows 用受保护 DACL/同 `hostpath` 写文件实现），默认角色 `owner`。`--http-token-file <path>` 可指定既有文件以支持编排；文件必须满足权限检查（所有者当前用户、无全局读写）。授予能力由服务端开关决定：`invoke`、`shell` 默认不授予。
  - Observer token：`--http-observer-token-file <path>` 指定时加载/校验该文件（权限检查同上）；未指定时启动生成 `http.observer.token`（`0600`）。角色固定为 `observer`，仅只读/观察能力；`--http-observer-history` 额外授予 `history` 能力（只允许 `session.history`）。`--http-token-role owner|observer` 可把主 token 的角色显式定为 observer（用于单 token 只读部署），默认 `owner`。
  - `host.issueToken` 是 P7 可选动态签发，不是 P6 observer token 的前提。
  - 启动日志与 `pigo serve status` 只打印 token 文件路径而非 token 本身（**不新增**打印 token 的 flag；需要 token 的脚本直接读 0600 文件）。**不同 token = 不同 principal；同一 token 下不同 lease 也是不同客户端**（见下）。

**身份模型：lease（唯一裁决，§5.2 不再保留其他草案）**：

1. **`hello` 创建或续租 lease**：请求可带 `X-Pigo-Lease` 或 `params.leaseId`。有效 lease（同一 principal、未过期）则续租并返回同一 `leaseId`；否则创建随机 `leaseId` 并返回。`hello` 响应带 `leaseTtlMs`。HTTP 上每个请求以 Bearer 独立认证，不要求连接首条为 `hello`；缺少 lease 的 `session.*` 请求返回 `ERR_LEASE_EXPIRED (1018)`（不是 `ERR_UNAUTHORIZED`）。
2. **后续请求**：HTTP 上所有 `session.*` 方法必须携带 `X-Pigo-Lease: <leaseId>`（或 `params.leaseId`）；缺失/过期/不属于本 principal → `ERR_LEASE_EXPIRED (1018)`（JSON-RPC 应用错误，HTTP 200 响应体 error 对象，不是 HTTP 401）。`host.status`/`/v2/host` 不需要 lease；`host.issueEventTicket` 需要 lease（用于绑定订阅）。
3. **滑动 TTL**：默认 60s（`--lease-ttl` 可配）。任何合法 RPC、ticket 签发、SSE 打开，以及**服务端成功写出 SSE 心跳/事件**（`write` 返回成功）都刷新 `lastActivity`；心跳/事件写失败、`WriteTimeout` 或连接错误即视为该 SSE 流断开（进入重连宽限，**不续租**）；后台每 10s（可配）扫描过期 lease。
4. **lease 过期或 `client.detach`**：统一执行 `releaseLease(lease)`：
   - 对每个该 lease 拥有的会话：先在 `policyMu` 下执行 `Host.SetDenySideEffects(flag)` 与 `Host.ClearSessionGrants()`（§5.4/§3.3；状态在短 `stateMu` 更新，hooks/catalog 在 `stateMu` 外重建），再 `ownerLease = nil`（ownerless）；**不取消运行中的 turn**；
   - 移除该 lease 的 observers；
   - 清空/失败该 lease 的全部 pending ask/permission（permission 拒绝、ask 返回错误）；
   - 移除该 lease 的全部 subscription（SSE 流得到 `resync.required` 或关闭；重连宽限立即结束）；
   - 保留会话本身（可被其他 lease `resume` 接管/观察），随后按 idle TTL 回收。
   - `client.detach` 后 lease 仍可有效（客户端可再次 create/resume）；过期 lease 不可复用，需重新 `hello`。
5. **同一 token 多客户端**：每个浏览器 tab/进程用自己的 lease（hello 不共享 leaseId）。不同 lease 之间按 owner/observer 隔离；不提供同 lease 多写者互斥。一个 lease 可以拥有多个会话。
6. **SSE 订阅断开不等于释放 owner**：POST 可能仍在用，owner 仍绑定 lease；由 lease TTL/`client.detach`/`session.detach` 释放。连接崩溃/半开连接在服务端**成功写出**心跳/事件期间仍会续租（直至每帧 write deadline 超时或 TCP 写失败），一旦写阻塞/超时即断流且不续租；因此最多占用到 **lease TTL + 单帧写超时（15s）+ 宽限**（默认约 60s + 15s + 30s），不会无限占用。

**Subscription（原子 replay→live，解决 SSE 竞态）**：

- `session.create`（新会话：`epoch` 新建、`lastSeq=0`、`replay=[]`、`replayFrom=replayTo=0`、无活动 run 时 `partial` 字段省略、不返回 history）或 `session.resume`（返回 `subscriptionId`（随机）、`replayTo`、`replay`、`partial?`、`history` 第一页与 `subTtlMs`；`subscribe` 默认 true）在 hub 锁内完成 attach。subscription 从创建起就把 `seq > replayTo` 的实时事件放入自己的有界队列（默认 4096 条/8 MiB），**在 SSE 打开前不会丢**；`replay` 只在 RPC 响应中交付，**不在 SSE 重复发送**。
- 对同一 `(lease, session)`，新的 `session.resume {subscribe:true}` 是**唯一控制订阅**：服务端创建新 subscription，并令旧 subscription 收到 `resync.required` 后关闭/移除（避免多条控制流）。observer 同 lease 也一样；一个 `(lease, session)` 同时最多一个活动 subscription。
- `GET /v2/events?subscription=<id>` 打开流（出现 `afterSeq` 查询参数一律 `400` 拒绝且不建立流）：首次打开先发控制通知 `stream.ready {epoch, fromSeq: replayTo+1, lastSeq, eventsTruncated}`（`fromSeq` 为首个将发送的 seq），随后只排空 subscription 缓冲区中 `seq > replayTo` 的 live 事件（以及后续实时事件）；**`replay` 已在 `session.resume` 响应中交付，SSE 不重复发送 `seq <= replayTo` 的事件**。订阅的实时队列从 attach 起缓冲，因此 RPC 响应中的 `replay`/`history` 与 SSE live 无缺口无重复。
- **首开窗口**：subscription 创建后 `subTtlMs`（默认 30s）内必须被 SSE 打开；超时则移除，之后打开返回 `410 Gone`。反向请求在窗口内可排入 subscription 的控制队列，流打开后按序下发；窗口超时后立即失败。
- **断线重连宽限**：SSE 流断开后 subscription 保留 `reconnectGrace`（默认 30s）并继续缓冲 live 事件（有界）。EventSource 用同一 URL 自动重连并带 `Last-Event-ID: <epoch>:<seq>`：
  - 若 epoch 与当前一致且 `seq` 在 `[replayTo, lastSeq]` 内：先发 `stream.ready {epoch, fromSeq: seq+1, lastSeq, eventsTruncated:false}`，再从 `seq+1` 继续（丢弃缓冲中 `<= seq` 的项），不重放已确认事件；
  - 若 epoch 不同或 `seq` 超出范围：先发 `stream.ready {eventsTruncated:true, epoch, fromSeq: lastSeq+1, lastSeq}`，再发送 `resync.required` 并关闭；客户端必须调用 `session.resume`（不要相信旧订阅）；
  - 宽限超时、缓冲溢出或 subscription 被替换：移除订阅并关闭流（`resync.required` 若可写）；客户端 `session.resume` 新建订阅。
- `Last-Event-ID` 与 `afterSeq` 的优先级（写死）：**`/v2/events` 只接受 `subscription`，不接受 `afterSeq`**；`session.resume` 的 `afterSeq` 决定 replay 起点，SSE 重连的 `Last-Event-ID` 仅在上述订阅重连规则内使用。这样 EventSource 自动重连不会与显式 `afterSeq=0` 冲突。显式全量重建必须新建 subscription（新 `session.resume`）。
- SSE 帧：
  ```
  id: e-7f3a:42
  data: {"jsonrpc":"2.0","method":"event","params":{"type":"text.delta",...}}
  ```
  - **只有有序号事件设置 `id: <epoch>:<seq>`**；无序号控制通知（`state.changed`/`tool.view`/`tool.closed`/`resync.required`/`stream.ready`/`server.shutdown`）、反向请求（`ask.request`/`permission.request`）以及保活注释**不带 `id:`**，因此浏览器 `Last-Event-ID` 始终是最后一个已交付的有序号事件。
  - 不加 `event:` 字段（默认 `message`），`type` 在 `data` 里；未知类型忽略；每 15s 发 `: ping\n\n` 保活（可配置）。
  - 响应头：`Content-Type: text/event-stream; charset=utf-8`、`Cache-Control: no-cache`、`Connection: keep-alive`、`X-Accel-Buffering: no`；首帧可先发送 `retry: 2000`。
- **慢消费者**：subscription 队列满 → 发送 `resync.required`（若可写）并关闭该 SSE 流，移除 subscription（不保留重连宽限）。绝不阻塞 hub/agent loop，不静默丢 `text.delta`；其他会话/lease 不受影响。
- **浏览器连接数**：每 `(lease, session)` 只有一条 SSE 流，避免单会话开 4 条流占满同源 6 连接；多会话建议 HTTP/2 或每 tab 独立 lease；服务端默认限制每 lease 并发 SSE ≤4、每 principal 并发流 ≤16（可配），超限 429/`ERR_*`。文档明确 HTTP/1.1 6 连接限制与部署建议（HTTP/2、反代、独立端口）。
- **控制流与反向请求**：owner lease 对某会话的订阅即其控制流。反向请求只经该 SSE 流下发；客户端以独立 `POST /v2/rpc` + `Authorization: Bearer` + `X-Pigo-Lease: <leaseId>` 响应（ticket 不能用于 RPC）。无控制订阅/首开窗口过期/宽限耗尽/订阅被移除时，permission 立即拒绝、ask 立即报错（§4.7）；SSE 流断开但仍在 `reconnectGrace` 内时，反向请求继续排入该 subscription 的控制队列，重连后按序送达（仅一次），原请求超时计时继续。

**端点实现**：

- `POST /v2/rpc`：
  - `Content-Type: application/json`（`application/json-rpc` 可接受）；请求体上限 32 MiB；批量 ≤64，批量仅含请求；纯响应（对反向请求）独立 POST。
  - 认证：`Authorization: Bearer <http.token>`；不通过 → `401`（不返回业务细节）。`session.*` 还需 `X-Pigo-Lease`，不通过 → 200 + `ERR_LEASE_EXPIRED (1018)`（定为 JSON-RPC 应用错误，避免与 token 混淆；测试固定）。
  - 请求体为单个 JSON-RPC 请求、请求 batch，或单个反向响应。响应按 `id` 关联（数组顺序服务端保持输入序，客户端不依赖）。纯响应 POST 接受/重复/迟到/未知一律 `204 No Content`。
  - JSON-RPC 应用错误返回 HTTP 200 + error 对象；仅无法解析的 body → 400；超限 → 413；方法不允许（非 POST）→ 405。
  - 长 RPC（compact/rebuild/reload/fetchModels/invoke）不设置过短的服务器写超时：`http.Server.WriteTimeout=0` 或足够长（例如 15 分钟）；`ReadHeaderTimeout` 10s；`ReadTimeout` 60s（请求体读取）。**SSE 每帧写使用独立 write deadline**（建议 15s，与保活心跳一致）：写超时即视为断流（不续租、进入重连宽限、释放写 goroutine），避免半开连接永久挂起。文档提示反向代理关闭响应缓冲/提高超时。
- `GET /v2/events?subscription=<id>[&ticket=<ticket>]`：
  - 认证：`Authorization: Bearer`（CLI/curl）；浏览器 `EventSource` 不能设 header：先 `host.issueEventTicket {sessionId, subscriptionId}`（需已认证的 POST + `X-Pigo-Lease`）取得短时 `ticket`，再 `GET /v2/events?subscription=...&ticket=...`。Ticket：≥128 bit 随机、默认 TTL 10 分钟（可配；请求 `ttlMs` 超上限夹到配置最大值）、绑定 `(lease, session, subscription, role)`、可重复使用直到过期或订阅移除，**不可用于 `/v2/rpc`**，不写日志；被 `session.close`/`host.shutdown`/lease 释放/订阅替换时失效。**绝不把长期 token 放 URL**。
  - 同一订阅可签发多张有效 ticket；签发新 ticket 不使旧 ticket 立即失效（旧 ticket 仍到自身 `expiresAt` 或被 `session.close`/`host.shutdown`/lease 释放/订阅替换撤销）。ticket 只在**建立 SSE 流**时校验；已建立的流在 ticket 过期后继续存在，不因 TTL 主动断开。
  - **ticket 过期与 EventSource 重连**：浏览器原生 `EventSource` 只会重连同一 URL，无法自行换 ticket。契约写死：同一 URL 在 ticket 过期后重连返回 `401/403`；客户端必须监听 `onerror`，在 `readyState === CLOSED` 或连续重连失败/距离 `expiresAt` 临近（<60s）时用新的 `host.issueEventTicket` 换取新 ticket 并**新建 EventSource**（同 `subscription`，若已超过重连宽限则改为重新 `session.resume`）。测试覆盖“ticket 过期后旧 URL 重连被拒 → 客户端刷新 ticket/重新 resume 成功”。
  - 校验：Bearer/ticket 无效或过期 → `401`；Origin/Host 拒绝、已认证但 scope 不匹配（ticket/lease/session/subscription/role）→ `403`（未知 subscription 与跨 scope 同样返回 `403`，不泄露存在性）；本 scope 订阅已被移除/首开窗口过期/宽限耗尽 → `410`。
  - 同一订阅只允许一条活跃 SSE 连接；重复打开同一订阅（旧连接未失效）→ 新连接接管并将旧连接 `resync.required`/关闭（定为**新连接接管**以支持快速重连，测试覆盖）。
  - 可选 cookie 会话（仅内置 Web UI，P7）：`HttpOnly; SameSite=Strict; Secure`（TLS 下），每个请求校验 CSRF 双提交 token 与 `Origin`；ticket 仍可用；cookie 模式下可用于 `POST /v2/rpc` 响应反向请求（需 CSRF 双提交）。
  - **ticket-only 浏览器客户端的反向请求（写死）**：ticket 不可用于 `/v2/rpc`；仅持 ticket 的客户端无法回答 `permission.request`/`ask.request`，因此其会话上的 permission **一律 fail-closed 拒绝**、ask 返回错误（不悬挂），直到客户端改用 Bearer（CLI/curl）或 P7 cookie 模式（含 CSRF）。UI 必须在收到此类失败时提示需要可应答凭据。
- `GET /v2/host`：认证后返回与 `host.status` 相同字段（`{pid, build, startedAt, sessions, socket?, http?, daemon}`）并附 **principal 级** `capabilities`（不含 lease 级 `history.page`；无 token/lease 明细；`http` 含 `{addr,scheme,tls}`）。
- `GET /v2/schema`：认证后返回 JSON Schema/方法表（可缓存）。
- `GET /healthz`：无认证，`200 ok`（不含敏感信息）。
- 关停：`host.shutdown` 后对所有 SSE 发送 `server.shutdown`、结束流、释放订阅/lease，再关闭 HTTP listener（有界等待）。

**HTTP 与 socket 的语义差异（唯一差异）**：

| 维度 | socket | HTTP |
|---|---|---|
| lease 生命周期 | 连接存活即 lease 存活；EOF 立即 `releaseLease` | `hello` 创建，`X-Pigo-Lease` 续租，TTL 默认 60s；`client.detach` 提前释放 |
| 事件通道 | 连接本身；`session.resume` 返回 replay + live | 连接无关；`session.resume` 返回 `subscriptionId`，`GET /v2/events` 排空 |
| 反向请求响应 | 连接写一行 JSON-RPC response | 独立 `POST /v2/rpc`（Bearer + `X-Pigo-Lease`），返回 204 |
| 崩溃恢复 | 连接断开即 ownerless | 最多等 lease TTL（默认 60s） |

除表中差异外，所有业务语义（状态机、事件、Seq/回放、权限、角色、幂等、关闭）完全一致；跨传输等价测试白名单仅允许上述差异（TC-HTTP-*、§9.4）。


### 5.3 WebSocket（可选，P7+）

- 不作为 v2 必需；若增加，仅作为同一 JSON-RPC 消息模型的另一种 transport binding：`GET /v2/ws`（Upgrade），一条 WebSocket 承载双向 JSON-RPC（请求/响应/通知/反向请求），不再需要 SSE + ticket 分离。
- 安全要求与 HTTP 相同（TLS、Origin、token 不在 URL、连接数限制）；不得发明 WebSocket 专属方法/事件。
- 连接建立后的 lease 与 HTTP lease 同义（可显式 `hello` 创建/续租，连接存活即续租，断开进入 TTL 或立即释放——定为立即释放，与 socket 一致）；订阅规则同 §4.4/§5.2。
- 触发条件：浏览器/编辑器需要低延迟双向（尤其 `tool.input`/`tool.view`），或 SSE 的 POST+ticket 不便时。实现前需单独评审连接级 lease 与并发限制。

### 5.4 安全模型

**本地 socket / named pipe（默认，同用户边界）**：

- 目录 `0700`、socket `0600`、token/state 文件 `0600`/受保护 DACL、Windows 管道 owner 校验、单实例探测；沿用现有。
- `hello` token 常数时间比较；认证失败/版本不支持即关连接；`hello` 前不允许任何方法。
- `/sh`、`Invoke`（本地默认允许全部命令，含 `/trust`）、`session.setModel` 等本地可用（保持 TUI/attach 行为）；仍受状态矩阵与权限门约束：未信任目录且 `ToolSafetyOf(tool)` 不是 `read_only`/`session` 的工具必须经 TUI/客户端 `Approver` 确认，`always` 仅当前会话；按工具身份（trait）而非名称判定。
- `diag`/日志不写 token、API key、provider 响应体、ask 答案。

**HTTP（默认关闭）**：

1. **绑定**：默认仅 loopback；非 loopback 要求 `--http-allow-remote` + TLS（证书/私钥）；拒绝明文远程。`/healthz` 无认证，其余端点需认证。
2. **认证与 lease**：Bearer token（`http.token` 文件 `0600`，常量时间比较）；每个 `/v2/rpc` 请求校验；`session.*` 必须携带有效 `X-Pigo-Lease`（缺失/过期 → 1018），lease 绑定 principal 且滑动 TTL 默认 60s（§5.2）；SSE 用 Bearer 或短时 ticket（ticket 绑定 lease/session/subscription，默认 TTL 10 分钟，可重复使用至过期，不可调用 RPC，不写日志，可撤销）。`client.detach` 释放该 lease 的会话与 pending 请求；lease 过期自动释放（不取消运行中 turn）。SIGTERM 关停清理 `server.json`/`server.token`/`http.token`/`http.observer.token`。**同 token 不同 lease 是不同客户端**，owner 冲突按 lease 判定。
3. **浏览器安全**：`Host` 头必须匹配已配置监听地址/端口（loopback 绑定时接受 `127.0.0.1:<port>`/`localhost:<port>`/`[::1]:<port>` 别名），否则 `403`（防 DNS rebinding）；`Origin` 若存在：与请求 `Host` 同源（scheme/host/port 完全一致）允许，跨源仅在 `--http-cors-origins` 允许列表内，`Origin: null` 拒绝；默认不返回 CORS 头；如开启 CORS，只允许显式 origin 且带 `Vary: Origin`。Cookie 模式（若启用，仅 P7 内置 Web UI）加 `HttpOnly`、`SameSite=Strict`、`Secure`（TLS 下），每个写请求校验 CSRF 双提交 token；Bearer 模式天然不受 CSRF 影响，但仍校验 Host/Origin。
4. **能力与角色**：
   - `observer`（或未授予控制能力的 token）：只能 `session.state`/`session.list`（仅可见）、`session.resume {mode:"observer"}`、`/v2/events`（observer 订阅）；不能 `session.prompt`/`cancel`/`close`/`compact`/`rebuild`/`reload`/`set*`/`invoke`/`tool.attach`/回答 ask/permission。`session.view`/`session.history`/`session.report` 默认拒绝（历史/报告可能含文件内容）；仅当显式授予 `history` 能力时 observer 可读 `session.history`（`session.view` 仍 owner-only）。**observer token 不能通过 `session.resume {mode:"owner"}`/`auto` 升级为 owner（`ERR_FORBIDDEN`）；只有 owner token 的 lease 可创建/接管 owner 会话。**
   - `owner`：可控制；`invoke` 与 `shell` 仍需服务端显式开启。**`session.invoke` 需同时满足 capability `invoke` 与命令白名单**（`--http-invoke-allow`，默认空/不授予）；**`/sh` 的授权是 AND：`/sh` 必须列入 `--http-invoke-allow` 且开启 `--http-allow-shell`**，任一缺失即拒绝，`--http-allow-shell` 本身不使 `/sh` 可调；**`/trust` 永远不可通过远程 invoke 调用**；`/mcp`/`/jobs`/`/model` 等优先走显式方法，不默认列入 invoke 白名单。开启 shell 时在 host 日志/审计记录命令摘要（不记敏感内容）。
   - **`cwd` allowlist**：`--http-allowed-cwds`（逗号/重复配置；默认空）。规则写死：
     - 有效 cwd = 请求 cwd（`session.create`）或会话已记录/持久化的 cwd（`session.resume`）；空 cwd 解析为 host 启动目录。
     - 默认（allowlist 为空）：只允许 host 启动目录（空 cwd 等价于此）；显式非空且不同的 cwd → `ERR_FORBIDDEN`。
     - 配置 allowlist 后：有效 cwd 必须解析为绝对路径、`EvalSymlinks` 后等于允许目录或位于其下，否则 `ERR_FORBIDDEN`；空 cwd（host 启动目录）也必须命中 allowlist，否则拒绝。
     - `session.resume` 无论 `mode` 为 `owner`/`observer`/`auto` 都重新校验；`session.list` 只返回当前连接通过 cwd 校验的会话。
     - 符号链接、`..`、大小写/平台路径规范化均按真实路径判定；本地 socket 保持同用户可指定任意已存在目录（可选收紧）。
   - **工具边界**：权限门按 `agentcore.ToolSafety` 分类覆盖：`read_only`/`session` 内建工具豁免批准；其余（`side_effect` 内建、所有 MCP/plugin/自定义/未知工具，缺 trait 默认 `side_effect`）必须审批；未信任目录且无 Approver/无控制流 → 拒绝。`--http-deny-side-effects` 开启时由 manager 为 HTTP 传输会话注入 `Spec.DenySideEffects=true`（未开启时为 `false`；本地 socket 会话初值恒为 `false`），只放行 `read_only`，`session` 与 `side_effect` 均直接拒绝（即使 owner 已授权/确认，也不发起反向请求），用于只读/浏览用途。作用域规则（**写死，运行期可切换、免重装**）：`Spec.DenySideEffects` 仅是构造期初值，HTTP 会话 `= (服务端 --http-deny-side-effects 开启)`、本地 socket 会话 `= false`，不是“传输为 HTTP 就强制 true”；manager 在 `create`/`resume` 返回前完成一次 `Host.SetDenySideEffects(...)`。运行期策略 `agentHost.denySideEffects` 由本地 seam `Host.SetDenySideEffects(bool)`（不映射 wire）在 owner 变化时切换，**不重装会话、不换 `epoch`、不重置 `Seq`/`ViewRev`**：
     - HTTP owner 创建会话或接管 ownerless idle（含从 store 加载）时：`SetDenySideEffects(flag)`（未开启 flag → `false`，HTTP 会话的 `side_effect` 工具走 `permission.request` 由 owner 批准；开启 → `true`，只放行 `read_only`）；
     - 本地 socket owner 创建/接管时：`SetDenySideEffects(false)`（本地策略）；
     - owner 释放/变为 ownerless 时：`SetDenySideEffects(flag)`（**不得设 `false`**；`flag=true` 时即使目录持久化 `Trusted`、无 owner/无 Approver 也必须继续只放行 `read_only`——判定顺序第 4 步持久化信任先于第 5 步 Approver，ownerless 不是 fail-closed；owner 释放不取消在飞 turn，剩余 `side_effect`/`session` 调用被步骤 2 直接阻断）；**释放路径时序写死（`policyMu` 串行化，重建必须在 `stateMu` 外）**：在 `policyMu` 下先用短 `stateMu` 临界区更新 `denySideEffects=flag` 并清空 `sessionTrusted`/`alwaysApproved`（状态更新完成的瞬间权限门即读到新策略），**释放 `stateMu` 后**在 `stateMu` 外重建 hooks/catalog（`wireHooks` 自取 `stateMu`、`buildCommandSurface` 要求 `stateMu` 已释放，**禁止持 `stateMu` 重建**；权限门不取 `policyMu`，重建期间不阻塞且立即按新 deny 拒绝），安装后**再**将会话对外标记为 ownerless/从释放路径返回；**不得**先清授权后设 deny（权限门每次调用实时读取，期间 `deny=false` + 持久化 `Trusted` 会放行）；
     - **observer 不受 deny flag 影响**（只读观察，不能调用工具/作答权限）：HTTP ownerless running/idle 会话仍允许 observer 订阅，不因 `--http-deny-side-effects` 返回 `ERR_FORBIDDEN`；
     - **不存在“策略不匹配 → `ERR_FORBIDDEN`”**：接管 idle 一律允许并按上述切换策略；ownerless & running 的 owner 接管仍按 §6.1 返回 `ERR_BUSY`、`auto` 返回 observer 角色。
     `--http-deny-side-effects` 也拒绝 `session.invoke` 的 `/sh`（按非 `read_only` 处理）。注意 `read`/`view_image`/`webfetch` 等 `read_only` 工具仍可读取 host 文件或访问网络：owner token 等价主机控制权，仅应授予可信客户端；需要只读浏览时使用 observer 或 `--http-deny-side-effects` + 独立账号/OS 沙箱。
   - **权限/信任存储**：全 host 共享一个 `trust.Manager`（`Spec.Trust`）仅作持久化决策；会话级 `sessionTrusted`/`alwaysApproved` 在 `agentHost` 内、owner 变更即清空并重建 hooks（并丢弃旧 hooks 的 pending SessionStart one-shot；在飞 run 保留旧 seams 至该 run 结束，见 §3.3）；`/new`/`/resume` 在 `wireHooks` 前清空授权、由 `switchSession` 正常重建并重发 `SessionStart`；HTTP 绝不暴露 `/trust` 持久化写入；`always` 仅当前会话内存态；**`pigo serve --approve` 不预授信任何 HTTP 会话**（HTTP 会话 `Spec.Approve=false`，`--approve` 仅本地 socket 生效；同时配置时 `diag` 告警）。
   - **远程 prompt 内容**：只接受内联 `content`（图片 base64，MIME/大小/数量限制）；`text` 中的 `![...](path)`/`@image:path` 在 wire 路径按普通文本处理，**不读 host 本地文件**；错误不回显路径。`session.composePrompt` 同样不做图片读取。
5. **请求限制**：请求体/帧 32 MiB；批量 64（仅请求）；inline 图片 ≤ `maxInlineImageBytes`（默认 8 MiB，总数/张数另限）；history 页 ≤ `maxHistoryPageBytes`（默认 4 MiB）；每 lease 并发 SSE ≤4、每 principal ≤16；每 token 并发请求上限（如 64）；速率限制（如 100 RPC/s，可配置）；超限 429/`ERR_PAYLOAD_TOO_LARGE`/`ERR_BUSY`。
6. **防信息泄漏**：错误/日志不包含 token/lease id/api key/敏感路径；`host.status`/`/v2/host` 不返回 token/lease 明细；`/healthz` 只返回 ok；`/v2/schema` 需认证；`state.changed` 的 `state` 超 64 KiB 不内联；HTTP 响应不含 `Server` 版本指纹（可选）。
7. **远程暴露清单**：README/启动日志明确说明开启非 loopback 的风险；推荐通过 SSH 隧道/tailscale/反代访问；`--http-allow-remote` 不应默认打开；默认不授予 invoke/shell、cwd 仅 host 启动目录。
8. **多租户**：不做；单 OS 用户/单 token 边界；不同 token/lease 只是角色与客户端隔离，不是强多租户；observer 与 owner 应使用不同 token（`host.issueToken` 或配置）以避免角色混淆。
9. **`host.issueToken`（P7 可选）**：仅 owner token 或本地 socket 控制连接可调；授予能力 = 请求能力 ∩ 调用者**可委托能力**：先按 principal 的 `Capabilities` 字符串求交，再补上**按角色已实际持有、且对目标角色由 capability 串控制**的 `history`——owner 的 `CanReadHistory()` 恒真，因此 HTTP owner（即使 token 未带 `history` 串）也可把 `history` 收窄委托给签发的 observer token（`ResolveIssuedToken` 用记录里的 role+capabilities 重建 principal，observer+`history` 由 `CanReadHistory()` 放行读历史）；`reports`/`skills` 等 capability 串虽存在，但对应的角色派生权限（`CanReport`/`CanView`/`CanControl`）只按 `IsOwner()` 判定、不读这些串，因此它们不授予任何角色派生权限、不参与“角色派生能力委托”；只有 `history` 因 `CanReadHistory()` 同时接受 owner 角色与 `history` 串而可委托，**任何情况下不放大**。`role` 不得越权（observer 不能签发 owner token）；`sessionIds` 只能覆盖调用者可见/可访问会话；调用者自身带 `sessionIds` 作用域时，新 token 作用域必须是调用者作用域的子集，空/省略 `sessionIds` 一律 `ERR_FORBIDDEN`（不能借签发逃出作用域），越界 id 拒绝且不泄露存在性；新 token 作为新 principal（不继承调用者 lease）；token 不写日志/响应头/事件。

### 5.5 兼容性与弃用

- `hostapi.Version = 2`；v1 与 v2 不共存：
  - **v1 客户端 → v2 服务端**：v1 客户端发送 `hello {version:1}`（或缺失版本）；v2 服务端返回 `ERR_VERSION_UNSUPPORTED (1012)`，消息给出版本区间（2..2），并关闭 socket 连接；客户端得到可操作错误（升级 `pigo attach`/重启 `pigo serve`）。
  - **v2 客户端 → v1 服务端**：v1 `handleHello` 对 `version > 1` 返回 `-32602` 且**不关闭连接**；v2 客户端看到 `hello` 返回 `-32602`（或结果无 `version`/`leaseId`/`capabilities`）时，必须识别为旧 host，提示 “host speaks protocol v1; restart pigo serve or upgrade pigo”，不发送后续 v2 请求、不尝试半兼容。测试用一个 v1 行为 shim 覆盖（TC-COMPAT-002）。
  - 本地 socket 文件名不变（`server.sock`/named pipe）；由 `hello` 版本协商。HTTP 端点统一 `/v2/rpc`、`/v2/events`、`/v2/host`、`/v2/schema`、`/healthz`；旧 `/v1/*` 路径不存在（404），避免任何路径级 v1 兼容幻觉。
  - 状态文件 `server.json` 增加用不到的旧字段兼容：v2 新增 `http` 字段；`server.token` 不变；新增 `http.token`；`hostpath.ReadState` 忽略未知字段，旧数据可读。
- `client.detach` 能力保留；`CapabilityClientDetach` 名称改为 `client.detach` 继续；旧 `permission.decide` 方法移除（JSON-RPC 响应替代）；旧 `EventMapper`/`SessionEvent` 移除；`hostapi` 中 `ToolUpdate` 事件不在 v2 中（`agenthost` 本就不发；`tool.view` 为新 capability）。
- 迁移步骤：同一二进制内 `pigo serve` 与 `pigo attach` 同步升级；滚动升级要求重启 daemon（文档 + 错误提示）；`hostclient`/`hostremote` 不维护 v1。
- 不提供 v1 兼容层，避免维护两套互斥语义。若未来需要，只能在明确映射表下作为单独的 legacy adapter，不得影响 v2 契约。

---

## 6. 多会话与多客户端语义

### 6.1 会话生命周期

```text
create/resume ──► live(owned by lease) ──lease 过期 / detach / socket EOF──► live(ownerless) ──run 结束 + 无 observer──► idle TTL ──► closed(resources released)
      │                    │                                                                                          │
      │                    ├─session.close（取消 + 持久化）────────────────────────────────────────────────────────────┴─► persisted 文件保留
      │                    └─socket EOF / lease 释放/过期/detach/订阅移除/宽限耗尽 → 不取消运行中的 turn，pending ask/permission 立即失败；HTTP SSE 断流但 reconnectGrace 内继续排队（owner/pending 保留）
      └─host.shutdown ─► 全部关闭 + 释放所有 lease/subscription
```

- 创建成功即绑定 `ownerLease`；`session.create` 返回 `State`（初始快照）、`subscriptionId`（若 `subscribe` 开启，默认是）。socket 上 subscription 绑定连接；HTTP 上客户端须打开对应 SSE（§5.2）。
- 运行中的 turn 由 host 拥有，与客户端连接/lease 无关；客户端断开/lease 过期不取消 turn，只有 `session.cancel`/`session.close`/`host.shutdown` 取消。
- 断线/detach/lease 过期时：owner 置空（ownerless）；socket EOF/lease 释放/过期/`detach` 时 owner 置空、该 lease 的 pending ask/permission 立即失败（ask 报错、permission 拒绝）；HTTP SSE 短暂断流但 lease 未释放、仍在 `reconnectGrace` 内时 **owner 不释放、pending 不失败**（继续排队，重连后仅送达一次）；正在运行的工具不中断；事件继续进入 hub/回放环与仍存活的 observer 订阅。
- 会话空闲且无 owner、无 observer、无运行中 run 时，进入 idle TTL（默认 5 分钟；`--session-idle-ttl`）；到期后关闭 agent 释放资源；磁盘会话保留，可再 `session.resume`。
- `session.resume` 模式错误矩阵（写死；同一 lease 重复 resume 幂等；新 subscription 替换旧 subscription）：
  - 会话不存在且无持久化文件 → `ERR_NOT_FOUND (1002)`；存在持久化文件但已最终化关闭 → 从 store 载入为新 epoch（受 cwd 校验约束）。
  - 角色由 token 决定：observer token 的客户端不能通过 `mode:"owner"` 或 `auto` 成为 owner（`ERR_FORBIDDEN`）；只有 owner token 的 lease 才能创建/接管 owner 会话（本地 socket 连接视为 owner token）。
  - `auto`（默认）：owned by other lease → `ERR_FORBIDDEN`；owned by same lease → 幂等返回当前状态/新订阅（不重复装配；必要时用新 subscription 替换旧流）；ownerless & running → 作为 observer 返回，`role:"observer"`；ownerless & idle → 接管为 owner（仅 owner token；observer token → `ERR_FORBIDDEN`），加载/复用 agent；不存在 live → 从 store 加载，装为 owner（仅 owner token）。
  - `owner`：owned by other lease → `ERR_FORBIDDEN`；owned by same lease → 幂等返回（即使 running，不重复装配）；ownerless & running → `ERR_BUSY`；ownerless & idle → 接管为 owner；从 store 加载或接管 idle。接管/创建按 §5.4 以 `Host.SetDenySideEffects(...)` 切换运行期 deny 策略（HTTP owner → flag；本地 owner → false；owner 释放/ownerless → flag），**不重装、不换 epoch/Seq**；observer token 调 `mode:"owner"` → `ERR_FORBIDDEN`。
  - `observer`：owned by other lease / owned by same lease 时不改变现有 owner，仅建立/替换观察订阅（同一 lease 重复 resume 幂等）；ownerless & running → 允许，`role:"observer"`；ownerless & idle → **允许**，`role:"observer"` 只读（无 run 时 `partial` 省略；history 按 `history` 能力，默认 false；owner token 可随后 `mode:"owner"` 接管，observer 关系保持只读）。
  - `includeHistory`：observer token 无 `history` 能力时缺省 `false`（即使 `afterSeq==0`）；显式 `includeHistory:true` 且无 `history` 能力 → `ERR_FORBIDDEN`；缺省/`false` 时 `history*` 字段省略；有 `history` 能力时按 owner 缺省规则返回历史第一页（`afterSeq==0` 默认 `true`）。
  - turn 结束后 observer token 仍不能升级 owner（`ERR_FORBIDDEN`），owner token 的新 lease 可在 ownerless idle 时以 `mode:"owner"` 接管。
- `session.list`：返回本 lease 可见的 live 会话（own/observed + ownerless + persisted 摘要）；**隐藏其他 lease 拥有/观察的 live 会话**；不返回其他 principal 的私有内容（单用户边界下 token 分离仅角色隔离）。
- 持久化：继续使用 `internal/session` 分支追加模型；run 结束追加；压缩后 `PersistCompactedContext`；`session.close`/`host.shutdown` 持久化部分结果；写失败在 `done.saveWarning`/close 结果（`CloseResult`）/错误中。
- 会话 ID：`session.NewID` 微秒精度；manager 用 reservation + `lastIDTime` 防并发撞号；create 失败回滚名称；运行中 close 保留 tombstone 等持久化最终化完成。

### 6.2 所有权与权限

- 一个会话同一时刻最多一个 owner lease；ownerless running 会话只能由 observer 观察，owned 会话也可按 `mode:"observer"` 建立只读订阅（多 observer 允许，不影响 owner）；一个 `(lease, session)` 最多一个控制订阅；observer token 不能成为 owner（§6.1）。
- owner 才能：`session.prompt`、`cancel`、`compact`、`rebuild`、`reload`、`setModel/Thinking/MCP`、`fetchModels`、`invoke`（若有 capability + 白名单）、`session.close`、`tool.attach`、回答 ask/permission、读 `session.view`/`report`/`history`（默认）。
- 只读：`session.state`、`session.list`、`commands`、`listModels`、`listSkills`、`skillDetail`、`composePrompt`、`session.subagentTranscript`；observer 仅 `state`/`list`（及显式 `history` 能力下的 `session.history` 与 `session.subagentTranscript`）。
- lease 过期/`detach`/socket EOF 不删除会话；owner token 的其他 lease 可接管 ownerless idle 或观察 running（运行中）；升级 owner 需重新 resume（仅 owner token）。
- 权限门：host 共享一个 `trust.Manager`（`Spec.Trust`）**仅存持久化决策**；每个 `agentHost` 独有内存态 `sessionTrusted`（`Spec.Approve`/`/trust once`）与 `alwaysApproved`（permission `always:true`），在 `stateMu` 下读写，owner lease 释放/接管时由 manager 调用 `Host.ClearSessionGrants()` 清空。`/trust on|off` 写持久化决策，`/trust once` 仅当前会话；`/trust` 命令**只允许本地 socket**（HTTP 永不暴露）；同 cwd 多会话互不影响，远程 `always` 绝不持久化。
- 权限谓词：按 `agentcore.ToolSafety` 分类；`read_only`/`session` 内建工具豁免，`side_effect` 及缺 trait 的 MCP/plugin/自定义/未知工具默认需审批；子 agent（goroutine 与进程隔离）继承/转发同一门；无 Approver/无控制流/超时/控制流不可达（socket EOF/lease 释放立即不可达；HTTP SSE 仅宽限耗尽或订阅移除后不可达）/错误 → 拒绝；`--http-deny-side-effects` 通过运行期策略 `Host.SetDenySideEffects` 仅放行 `read_only`，其余直接拒绝（随 owner 传输切换，observer 不受影响，见 §5.4）。
- 子 agent：goroutine 隔离子配置安装父门链；进程隔离子 agent 经 `--subagent-rpc` 把 permission/ask 转发回父 host 的 owner，未实现前对未豁免工具默认拒绝（fail-closed）。
- 角色/能力：observer 无写权限；owner 仍需 `invoke` capability + 命令白名单；`/sh` 另需 `shell`；`/trust` 永不可远程；`/mcp`/`/jobs` 等敏感命令未列白名单则拒绝。

### 6.3 断线重连与客户端重同步

- 客户端记录 `(epoch, lastSeq, role, leaseId)`；HTTP 还记录 `subscriptionId`。
- **socket 重连**：
  1. 新连接 `hello` 创建新 lease；旧连接 EOF 已释放旧 lease（会话 ownerless，运行 continue）；
  2. `session.resume {sessionId, mode:"auto", afterSeq:lastSeq, includeHistory:false}`（或 epoch 变化时 `afterSeq:0, includeHistory:true`）；
  3. 若 `role` 变成 observer（运行中 ownerless），继续只读订阅；turn 结束后再次 resume `{mode:"owner"}` 接管；
  4. 若 `eventsTruncated=true`：回退完整重建（`includeHistory:true` / `session.history` 分页 + `partial`），再接收 `seq > replayTo` 的实时事件；
  5. 若 epoch 变化：丢弃旧状态，`afterSeq:0` 全量重建。
- **HTTP 重连**（客户端崩溃/进程重启或 lease 过期）：
  1. `hello`（带旧 `X-Pigo-Lease`；过期则服务端创建新 lease，旧 lease 的 owner 已释放）；
  2. `session.resume {sessionId, mode:"auto", afterSeq:lastSeq, includeHistory:...}` → 得到新 `subscriptionId`、`history` 第一页、`historyNextOffset`、`partial`、`replay`、`replayTo`、`epoch`；
  3. 完整重建：先循环 `session.history {snapshotId, offset}` 取完历史页（`snapshotId` 来自 resume，固定分页视图），再渲染 history + partial；**不得应用 `seq <= replayTo` 的 replay**；
  4. 增量重建：应用 returned replay（`seq > afterSeq`）；若 `eventsTruncated=true`，改用完整重建；
  5. 打开 `GET /v2/events?subscription=<id>`（Bearer 或 ticket）；收到 `stream.ready {epoch, fromSeq: replayTo+1, lastSeq, eventsTruncated}` 后直接接收 live `seq > replayTo`（`fromSeq` 即首个将发送的 seq）（`replay` 已在 resume 响应中处理，SSE 不重发）；若服务端返回 `resync.required`/流结束，重新 `session.resume`。
- **EventSource 自动重连（同订阅宽限内）**：不调用 RPC；携带 `Last-Event-ID: <epoch>:<seq>` 重开同一 URL；服务端按 §5.2 从 `seq+1` 续传或发送 `resync.required` 让客户端重新 `session.resume`。显式全量重建必须新建订阅，不依赖 `Last-Event-ID` 覆盖 `afterSeq`。
- 重连不重新发送 prompt；客户端不得自动重试未被确认的 prompt（幂等键只在同一 session 生命周期有效）。
- 本地 socket `client.detach` 后再断开由新连接 resume；服务端在 detach 回包前完成释放，避免与 EOF 竞争。HTTP `client.detach` 释放该 lease 的会话但不删除磁盘会话。**同一 `(principal, leaseId)` 在 detach 后可继续复用**（socket 连接绑定 lease；HTTP 下一次 `hello` 带旧 leaseId 续租或新建）。detach 后再次 create/resume 会重新建立 owner/subscription；若原会话在 detach 后已被另一 lease 接管，则按 owner 冲突返回 `ERR_FORBIDDEN`。

### 6.4 关闭顺序

`session.close`（owner）：

1. 标记 closing（拒绝新操作；`session.state`/`session.history` 仍可读；`session.prompt` → `ERR_CLOSED`）；
2. 取消当前 run / maintenance / shell；等待收尾——`agenthost` 只对 `/sh` 与 jobs 有界（默认各 2s），run/maintenance 等待无界；manager 用 `SessionCloseGrace`（默认 15s）的 ctx 约束整体等待；
3. 等待持久化部分结果；从 `Host.CloseResult()` 取 `saveWarning`（`PersistErr` 优先、否则 `SaveWarning`；避免 close 期间 `Done` 被 drainer 丢弃而丢失信息）；
4. 发 `session.closed{reason}` 给观察者/owner（若流仍开）并关闭事件订阅；
5. 释放资源（MCP/plugins/memory/shell/jobs）并移除注册表（保留磁盘文件）；
6. 返回 `WireCloseResult{ok, resumeHint, saveWarning?}`（`ok=CloseResult.Closed`）；超时返回 JSON-RPC 错误 `ERR_DEADLINE (1008)`（不返回成功结果），会话保持 `closing`、后台最终化继续、tombstone 保留至最终化完成（**不承诺超时后立即可复用 ID**）；可重试 `session.close`（幂等，等待真实结果）。最终化完成后移出注册表，但 `session.close` 的结果在结果缓存（默认有界 1024 项 / TTL 1h，可配）内仍幂等返回同一 `WireCloseResult`，过期后访问该 ID 返回 `ERR_NOT_FOUND (1002)`（与 §4.6/TC-SESSION-025 一致）。

`host.shutdown`：

1. 停止接受新 RPC/新连接；向所有连接/SSE 发送 `server.shutdown` 控制通知；
2. 取消所有会话当前操作，按 grace 并行收尾与持久化；
3. 关闭 socket 监听 / HTTP 服务器（停止接受连接，等待在途请求有界时间）；
4. 释放所有 lease/subscription；清理状态文件（`server.json`、`server.token`、`http.token`），释放端口/管道；
5. 超时 best-effort 返回 `{ok:false, timedOut:true}`（若连接已关闭则客户端读 EOF；不返回 JSON-RPC `ERR_DEADLINE`）；非超时的部分失败在结果 `error` 字段（`WireError`）；进程退出码由 CLI 决定（现有 `serve stop` 行为）。

进程收到 SIGINT/SIGTERM 走同一路径；关闭期间事件可丢（与 `spec-tui-host-split §4.1` 一致），最终状态以 `session.state`/`session.history`/持久化为准。

---

## 7. 客户端与 TUI 适配

### 7.1 `hostclient`（轻量传输客户端）

- 依赖：`hostapi` + `hostpath` + stdlib；**禁止** `agenthost`/`provider`/`runtime`/`agenttool`/`cli/*`。
- `Options`：`Transport`（socket / http）、`Endpoint`/`URL`、`Token`/`TokenFile`、`HTTPClient`、超时、lease 续租/重连参数；`Connect`/`Dial` 返回统一 `Client`。`Connect` 内部执行 `hello`（HTTP 带已有 lease 以续租），保存 `leaseId` 并在每个 HTTP 请求自动加 `X-Pigo-Lease`。
- 功能：
  - 请求/响应关联（按 `id`，不依赖 batch 顺序）、请求 batch（仅请求）、响应/通知/控制通知/反向请求分发；
  - 反向请求处理器注册：`OnRequest(method, handler)`（`ask.request`、`permission.request`）；未注册处理器时自动返回错误（ask 报错、permission deny），确保 fail-closed；HTTP 上响应走独立 `POST /v2/rpc` 并返回 204，socket 上写一行；
  - **事件订阅**：`Resume`/`Subscribe` 由上层调用 `session.resume` 取得 `subscriptionId`（HTTP）或连接绑定订阅（socket）；暴露有序号事件流 + control 回调（`OnControl`）；上层处理 `resync.required`/`stream.ready`/`state.changed`/`tool.view`；`session.history` 分页辅助 `FetchHistory(ctx, sessionID)`。
  - HTTP SSE 客户端：用 Bearer（CLI）或 `host.issueEventTicket` → `ticket=`（浏览器/EventSource）；解析 `id: <epoch>:<seq>` 与 `data:`；收到 `resync.required` 或流关闭（超出宽限）后由上层重新 `session.resume`；**不得静默重放 prompt**。
  - 有界本地事件队列与 overflow 通知（保留现有行为）；overflow 时客户端必须视为流不可信并重新 `session.resume`（按 `afterSeq` 增量或完整重建）；`FlushEvents` 排序栅栏。
  - `Close`：socket 执行 `client.detach` 握手（服务端先释放再回包）；HTTP 执行 `client.detach` RPC（释放本 lease 会话）并关闭 SSE；不删除磁盘会话。
  - 错误映射：`WireError` → Go error（保留 Code/Message/Data）；`ERR_LEASE_EXPIRED` 触发一次 `hello` 重新取 lease，由上层决定是否 `session.resume`。
- **不**在 `hostclient` 内做 State/History 缓存或 TUI 投影（那是 `hostremote` 的职责）。

### 7.2 TUI 远程适配器（`internal/hostremote`）

- 实现 `agenthost.Host`（或 TUI 当前使用的子接口）；远程实现与本地 `agentHost` 可互换；依赖 `hostclient` + hostapi DTO。
- **State 缓存**：`Snapshot()` / `SubAgentsSnapshot()` / `ResumeHint()` / `Commands()` 同步返回缓存；初装来自 `session.state`/`session.resume` 的 `State`；之后由 `state.changed {rev, state?}`（按 rev 丢弃旧值；`state` 省略时按 rev 调 `session.state`）、变更类 RPC 返回（`SetResult.Snapshot` 等）、`Done`/`QueueUpdate` 后刷新。缓存加锁；不能同步发 RPC。
- **事件泵**：由适配器 goroutine 读网络，把有序号事件转为 `agenthost.Event` 投递到本地 channel（容量 64，保持 TUI 现有阻塞语义；慢 TUI 只阻塞适配器队列/触发 overflow 重同步，不阻塞 host）。
  - `done.error` 还原为 Go error；`tool.end.details` 还原为 `any`（JSON 值；TUI 渲染容错）；`thinking.delta` 保持累计语义；控制通知不进该 channel，分别处理。
  - 收到 `epoch` 变化或 `eventsTruncated`：丢弃重复状态，按 §6.3 执行完整重建（`session.history` 分页 + `partial`）或增量 replay，再重新绑定事件。
  - 完整重建时忽略 `seq <= replayTo` 的 replay；增量重建时应用 `replay`；未知事件忽略。
  - **P7 实现记录（重建交接，`internal/hostremote/events.go`、`internal/agenthost/rebuild.go`、`internal/cli/tui/resync.go`）**：完整重建走可选能力 `Rebuilds() <-chan agenthost.RebuildSnapshot`（不属于 `agenthost.Host`；本地 host 与测试 host 均不实现、也从不发 `RebuildReady`）。适配器把一次权威快照（`History` 已提交历史 + `Tail` 未完成那一轮的思考/正文/工具当前状态）原子地交给前端，并在有序事件流里插入 `agenthost.RebuildReady{Generation}` 作为带内栅栏——它只是适配器内部帧，永不上线（不在 wire DTO 中）；前端在事件流走到该帧时按 `Generation` 取出对应快照，一次性把 transcript 重置为「历史 + 尾巴」（思考块排在正文块之前，与 live 流的块序一致）。快照同样是运行状态的权威：`Tail` 缺失（或 `RunID` 为空，不是在飞 run）表示宿主在该点没有在飞 run，前端若还在显示一轮运行就必须像正常 `Done` 那样结束它——释放卡住的 ask/permission 面板、清 `running`、停 spinner，但不编造错误/「Run ended」行（快照不携带错误）；快照之后才开始的 run 作为栅栏后的 `RunStarted` 帧重新武装运行态。闸门归属规则（P7 复核修复）：投递闸门在同一时刻只有一个拥有者——attach/会话切换，或一次重建（`rebuild()` 在拿到 `rebuildMu` 后、任何网络调用之前自行关闸，因此后台 resync 循环与前台 lease 恢复直接调用都成立）；闸门关闭期间的 live 帧全部进 `pending` 缓冲，开闸时（重建提交后 / `applyAttach` 落定游标后）按与 live 帧相同的排序规则重放（重复丢弃、连续投递、缺口或换 epoch 再次 resync，绝不静默丢缓冲）。重建单飞：重建或 attach 期间到来的请求记为 `resyncAgain` 恰好一轮后续——resync 循环在成功轮后立即执行（不占三次失败重试预算、成功后不退避），直接重建在收尾时提升为新的循环，attach 由 `applyAttach` 开闸后调度；直接重建失败时恢复原闸门状态并重放缓冲，仍置位的 `forceHistory` 交给正常协调器（提升一轮循环），不会把流永久关死。`pending` 缓冲溢出丢帧同时置 `forceHistory` 与 `resyncAgain`，保证被丢的尾部帧（`Done` 亦然）由下一轮强制历史重建补回。`forceHistory` 规则：适配器自己的队列（`eventQueueCap`）或闸门关闭期间的 pending 缓冲（`pendingCap`）丢帧后，游标已越过该帧、增量 replay 补不回来，下一次重建必须请求权威历史（`includeHistory:true`）；该标记**只在权威历史真正取到并提交（历史页取完、快照发布）时消费**——重建中途失败（resume / subscribe / history 分页出错）保持置位，重试仍请求历史；重建期间的新丢帧使代数（`forceHistoryGen`）递增，旧快照的清零被跳过、留到下一轮重建再请求历史；无 `history` 能力的 observer 不消费它（保持置位，仍走增量路径）。增量重建（游标有效、回放覆盖）不产生快照，仍按 diff 合成 `partial`。会话与循环的所有权（P7 复核修复二）：`sessionGen` 在建立会话时递增（Open 的 attach 与每次 `switchTo`），重建在取闸时捕获它与会话 id，之后每一处写入（订阅安装、缓存、游标、快照/栅栏、闸门、租约记录、缓冲重放）都在 `seqMu` 下复核；被切换取代的重建以 `errRebuildSuperseded` 干净退出，不写新会话状态、不发旧会话语义的快照/栅栏/失败通知。循环所有权令牌 `loopGen` 由 `beginLoopLocked` 递增（切换时无条件递增以孤立旧循环），只有令牌匹配的循环才能清理 `resyncBusy`/`resyncAgain` 或上报最终失败；`failResyncLoop` 用 `resyncReqGen` 区分「本轮之前就有的请求」与「本轮之后新到的请求」——后者不被清掉而是提升为一轮全新预算的循环。闸门拥有者用显式枚举区分：attach、重建（循环或直接）、以及循环耗尽三次预算后的 `gateOwnerDead`——死闸门保留关闭与 `forceHistory` 并只上报一次 `could not resynchronize`，新的触发（`resync.required`、`stream.ready`、出站或 pending 溢出）会原子地（`beginLoopLocked` 在同一 `seqMu` 持有内关闸并夺取所有权）复活一轮新循环；`maybePromoteLocked` 的交接同样关闸，不存在开闸到新循环首轮之间的窗口。重试预算只计失败轮：成功轮后的排队轮立即执行、不占预算也不退避。`applyAttach` 订阅失败时（切换路径 `heal=true`）交出闸门并把恢复交给同一协调器（正常三次预算与失败通知）；`Open` 的 attach 失败不治愈（Open 随后关闭半连接适配器）。`subscribeWithGen` 在建立 SSE 订阅后复核会话代际，防止切换中途装上旧订阅；`switchTo` 清除旧会话的 `forceHistory`/`resyncAgain`/`pending`/游标并把 `sessionGen`/`loopGen` 递增，使旧会话的未决请求不会被误用到新会话。**已知窗口（`selfResyncWindow`，`internal/hostremote/events.go`）**：自身 `session.create`/`session.resume` 后 2s 内把 `replaced`/`detached` 的 `resync.required` 当作这次自身 attach 的同步应答而忽略，避免自喂食重建循环；代价是这 2s 内不自动重同步；最坏情况是延迟到下一次面向会话的写 RPC/新订阅的 `ERR_FORBIDDEN` 暴露（不会静默丢数据；不声称 renew 会报错、不声称自动重同步，用户可重新 attach）。
- **`AttachTool`**：发送 `tool.attach`；返回本地 `ToolAttachment`（`Views` 由 control `tool.view` 通知喂入，conflating，按 `viewSeq` 丢弃旧帧；`Send`→`tool.input`，`Detach`→`tool.detach`）；`tool.closed` 关闭 `Views`。未授予 capability/无控制流 → 返回 `ErrUnsupported`（TUI 降级为文本卡片）。
- **Ask/Permission**：注册 `hostclient` 反向请求处理器；`ask.request` → TUI 现有 ask 通道；`permission.request` → TUI 确认 UI（P2 本地已新增弹层，P7 复用）；超时/关闭时回复错误/拒绝。`always` 只影响当前会话 UI 状态与 host 会话内存态。
- **模式切换**：`NewSession`/`Resume` 远程实现调用 `session.create`/`session.resume` 创建/切换会话与新订阅；旧会话 `session.detach`（或按语义 close）后再绑定新订阅；`Close` 发送 `session.close` 并等待其完成（读取 `CloseResult`），再 `client.Close`（`client.detach` + 关闭 SSE）。
- **本地路径不变**：`tui.Run` 默认用 `agenthost.New`；远程模式（仅由 `pigo attach --tui` 经 `--http`/`server.json`/`--token-file` 定位并构造适配器）时用 `hostremote`。两条路径跑同一份 TUI 测试脚本（§9.4）。
- 本地 TUI 的 `Approver` 在 P2 与权限门同批落地；远程 TUI 的 permission 弹层复用同一组件并在 P7 接入。

### 7.3 入口与 CLI

- `pigo serve`：
  - 保持默认本地 socket/pipe；
  - 新增 flags：
    - `--http <addr>`（如 `127.0.0.1:8787`；`0` 选空闲端口）、`--http-allow-remote`（非 loopback 必需）、`--http-tls-cert`/`--http-tls-key`；
    - `--http-invoke-allow <cmd,cmd>`（`session.invoke` 命令白名单，默认空 → 不授予 `invoke`；`/trust` 永远拒绝；`/sh` 必须同时列入本白名单与 `--http-allow-shell`）；
    - `--http-allow-shell`（允许 `/sh` 的第二个开关；生效条件为白名单含 `/sh` **且**本 flag 开启；默认关闭）；
    - `--http-allowed-cwds <dir,dir>`（HTTP 会话的最终有效 cwd 必须位于其中；`create` 校验请求、`resume` 校验已记录 cwd、`list` 过滤；默认空 → 只允许 host 启动目录，且显式空 cwd 也解析为 host 启动目录）；
    - `--http-deny-side-effects`（HTTP 非只读工具一律拒绝，即使 owner 确认或持久化目录已信任；运行期经 `Host.SetDenySideEffects` 随 owner 传输切换：HTTP owner/ownerless → flag 值、本地 owner → false；observer 不受影响）；
    - `--http-cors-origins`、`--http-token-file`、`--http-token-role owner|observer`、`--http-observer-token-file`、`--http-observer-history`；
    - `--permission-timeout <dur>`（写 `Spec.PermissionTimeout`：0=默认 60s；负值=不设超时；正值为显式值；v1 的 `0=无限等待` 在 v2 改为负值，写入 CHANGELOG）、`--ask-timeout <dur>`（写 `Spec.AskTimeout`：0=默认 300s；负值=不设超时）；
    - `--lease-ttl`（默认 60s）、`--reconnect-grace`（默认 30s）、`--session-idle-ttl`（默认 5m）、`--session-close-grace`（默认 15s）、`--sub-ttl`（默认 30s）。
  - `pigo serve status` 输出 socket、pid、会话数、HTTP 监听地址/tls（不打印 token/lease）；`pigo serve stop` 通过 socket 发 `host.shutdown`（如启用 HTTP 也可选 HTTP，但 socket 优先）。
  - `--approve` 作用域：仅作用于本地 socket 会话（`Spec.Approve=true` → 构造期初值 `sessionTrusted`）；HTTP 会话恒 `Spec.Approve=false`，被 HTTP owner 接管的本地会话在 owner 变更时清空 `sessionTrusted` 且不复原；`--approve` 与 `--http` 同时配置时启动不失败，但必须输出明确告警（`diag`/启动日志）。
  - 启动时生成/校验 token 文件权限（POSIX 0600 / Windows 当前用户 DACL）；空闲端口写入 `server.json`。
- `pigo attach`（含 `--tui` 远程 TUI 入口）：升级到 v2；`--http http://...` 或自动读取 `server.json` 的 http 地址；`--token-file`；保持行式 UI、`--list`、`--resume`；新增 `--tui`（通过 `hostremote` 启动 TUI，复用现有入口）。**定稿（P7）：远程 TUI 的用户入口唯一为 `pigo attach --tui`，不新增 `pigo tui` 子命令、不新增主命令 `--connect` flag**；默认本地交互模式不改变。
- 文档：`README.md`（所有 flag/env）、`docs/architecture.md §6` 重写为 v2 架构、`CHANGELOG.md`、`config.toml.example`（如新增配置项）；HTTP 安全提示单列（默认 loopback、owner=控制权、cwd/命令 allowlist、不要暴露 `/trust`/`/sh`）。**P7 核对（TC-COMPAT-008）**：P7 未新增任何 `config.toml` 键（`--tui`/`--http*`/lease/issued-token 均为 CLI flag 或程序化 `hostmanager.Config`），`config.toml.example` 无需改动。

---

## 8. 实现规划

> 依赖顺序：P0 → P1 → P2 → P3 → P4 → P5 → P6 → P7。P6 依赖 P3/P5；P7 依赖 P4/P6；P5 的 socket 端可先于 P6 合并。每个阶段必须有独立测试并保持 `go build/vet/test -race` 全绿。**P2 的权限 fail-closed 必须与 TUI 确认弹层同一批发布**（否则未信任目录会全面拒绝，造成回归）。

### P0｜ADR 与契约冻结（文档）

- 产出：本 spec 评审通过；更新 `docs/architecture.md §6` 的“后续”章节指向本 spec；确定 `hostapi` v2 方法/事件/错误/能力/限制的冻结清单（本文件 §4）。
- 不改代码。
- 退出：独立评审（MiniMax-M4 / Kimi K3.1）通过，所有 P0 决策无歧义。

### P1｜协议包 v2 与 DTO 守卫

改动面：
- `internal/hostapi`：重写 `wire.go`（受控 JSON-RPC 2.0 信封、批量仅请求、错误类型）、`payloads.go`（全部 DTO 加 JSON tag、移除 `any`/`error`/`func`/`chan`/interface；**新增独立 `WireContent`/`WireContentList`/`WireMessage`/`WireAssistantMessage`/`WireToolResult`/`WireAskRequest`/`WireAskQuestion`/`WireAskAnswer`/`WireAskResponse`/`WirePermissionRequest`/`WirePermissionResponse`/`WireSessionSummary`/`WireToolTiming`/`WireThinkingLevel`/`WireTrustDecision`/`WireTrustInfo`；`hostapi` 只依赖 stdlib，不再 import `agentcore`**）、`events.go`（移除 `EventMapper` 与 `provider` 导入；区分有序号事件与无序号 control 类型）、新增 `schema.go`/`capabilities.go`/`errors.go`/`limits.go`（含 lease/subscription/history/命令白名单字段）。
- `internal/trustdecision`（新增）：stdlib-only 三态 `Decision`；`internal/trust` 用类型/常量别名再导出。
- `internal/hostwire`（新增）：`ToWireMessages`/`ToWireContentList`/`ToAgentContentList`/`ToWireAskRequest`/`FromWireAskResponse`/`ToWireTrustDecision` 转换器，含 `Details` 降级/上限、非法 arguments 与 `ToolCallContent.MarshalJSON` 对齐；只 import `hostapi`+`agentcore`+`trustdecision`+stdlib（不导入 `agenthost`/`trust`）。
- `internal/hostapi/*_test.go`、`internal/hostwire/*_test.go`：round-trip、golden、反射/AST 守卫（禁止 any/error/func/chan；`hostapi` 只依赖 stdlib）、映射表守卫、错误映射表、History/Details 降级、batch 规则、转换往返/全枚举映射。
- `internal/hostclient`：先保留旧 API 可编译或同步改为 v2 客户端骨架（可拆分 PR：P1a 协议包，P1b 客户端）。

验收/退出：
- `go list -deps ./internal/hostapi` 只含 stdlib（不含 `agentcore`/`provider`/`trust`/`trustdecision`/`runtime`/`cli/*`）；`go list -deps ./internal/trustdecision` 只含 stdlib；`go list -deps ./internal/hostwire` 只含 `hostapi`/`agentcore`/`trustdecision`/stdlib（不含 `trust`/`provider`/`runtime`/`cli/*`/`agenthost`/`hostmanager`/`hostserver`/`hosthttp`/`hostclient`）；`hostclient` 不含 `agenthost`/`provider`/`runtime`/`cli/*`。
- 反射/AST 守卫通过；每个 `Host` 方法与 `Event` 类型有映射或显式本地白名单；`agentcore.MessageList`/`agentcore.ContentList`/`agentcore.AskRequest`/`trustdecision.Decision` 不出现在 wire 字段；`ViewChanged` 标为本地/内部映射。
- JSON round-trip 覆盖空值/大值/`Details` 降级（不可序列化、超限）/**独立** `WireTrustDecision`/`WireTrustInfo` 字符串枚举/`SkillParam`/History 分页/`WireContentList` 图片（含 toolCall 非法 arguments 的往返）；`hostapi` 不引用任何 `agentcore`/`trust` 类型作为字段类型；转换器测试位于 `internal/hostwire`。

风险：中低；主要是旧包导入改造。估算：协议包 + 测试 ~1400–2000 行。

### P2｜`agenthost` 核心准备 + 本地 TUI 权限确认（同一批）

改动面：
- `Spec.Cwd`（`spec.go`、`assemble.go`）：显式工作目录，移除 `os.Getwd()` 硬依赖；`New`/`assemble` 校验。
- `Spec.Trust`（共享单实例）：`assemble` 优先使用注入的 `*trust.Manager`，不再每 host 新建；nil 时沿用装配默认解析（不跳过权限门）。
- `Spec.Approver` 与**全工具权限门**（新文件 `permission.go` 或 `assemble.go`/`config.go`）：
  - `PermissionRequest`/`PermissionDecision`/`Approver`；`alwaysApproved` 字段（stateMu 保护，仅会话内）；`Spec.Approve` 仅在构造期作为初值置本会话 `sessionTrusted`（仅覆盖本会话，不影响同 cwd 的其他会话；不写持久化；owner 变更/接管清空后不复原）；
  - **`agentcore.ToolSafety` 内建类型身份分类（取代 `trust.SideEffectTools` 与按名白名单）**：新增 `agentcore.ToolSafetyClass`/`ToolSafety`/`NormalizeToolSafety` 与叶子包 `internal/toolsafety`（仅依赖 `agentcore`+stdlib）：`ToolSafetyOf(agentcore.AgentTool) agentcore.ToolSafetyClass`；`agenttool`/`runtime` 中所有内建工具实现 `Safety()`（`read_only`/`session`/`side_effect`，完整表见 §3.3 第 3 条）；判定同时校验具体类型属于内建包（拒绝同名、外部实现 `Safety()` 或嵌入内建工具的 wrapper）→ 否则 `side_effect` 进权限门；判定顺序严格按 §3.3 第 3 条（`read_only` → deny-side-effects → `session` → 会话/持久化信任 → Approver）；新增 `internal/agenthost/permission_test.go` 穷举 `run.BuiltinToolsIn` + `SetupEnv` 追加工具/子 agent/goal 工具的分类与名称覆盖，防漂移；
  - `buildConfig` 在 `if b.dispatcher != nil` **之外**无条件安装 `Batch.ToolExecutorConfig.AuthorizeToolCall` 权限门；hooks 仍由 `run.InstallSeams` 装到 `BeforeToolCall`（先执行，权限门看到最终参数）；无 Approver/超时/取消/错误 → deny 文案；
  - **AgentCore/执行器 seam**：`agentcore.AuthorizeToolCallFunc` + `agenttool.ToolExecutorConfig.AuthorizeToolCall`（执行器先 `Get` 一次、`BeforeToolCall`/`UpdatedInput`/schema 重校验后调用，未知工具在 `prepareToolCall` 返回错误且不调用回调，回调返回的 `UpdatedInput` 忽略）；
  - **子 agent 继承**：`internal/cli/run/agents.go` 的 `agentBuildContext` 增加 `authorize agentcore.AuthorizeToolCallFunc`，`agentPlan.spec` 新建子 `RunConfig` 时赋给 `Batch.ToolExecutorConfig.AuthorizeToolCall`（与父 run 同一闭包）；进程隔离子 agent 未实现 RPC 转发前对 `side_effect`（及 `session`）工具 fail-closed，仅 `read_only` 可执行；转发实现后复用 owner pending 表；
  - **TUI 本地 Approver 弹层**（`internal/cli/tui`）：允许/拒绝/仅本会话允许；`--approve`/已信任目录直接放行；补测试与 CHANGELOG（行为变化）。
  - **hooks 信任与 `/trust once`（P2 必做）**：`wireHooks` 改为 `sessionTrusted || 持久化 Trusted`（不读 `spec.Approve`/`IsTrusted`）；新增内部 `policyMu` 串行化策略转换（锁序 `policyMu → stateMu`；权限门不取 `policyMu`）；`ClearSessionGrants()` 在短 `stateMu` 无条件清 `sessionTrusted`+`alwaysApproved`，在 `stateMu` **之外**重建 hooks 集合与 command catalog 再短临界区安装（不重发 SessionStart、不换 binding/epoch/Seq/ViewRev；丢弃旧 hook one-shot；**不得持 `stateMu` 调用 `wireHooks`/`buildCommandSurface`**）；`trust.RegisterCommand` 接受 host 回调：`/trust on`/`/trust off` 只 `mgr.SetDecision`（不调用 `SetSessionTrust`/`ClearSessionTrust`）后调用 `ClearSessionGrants()`；`/trust once` 在同一 `policyMu` 转换内、一个 `stateMu` 临界区先清空再置 `sessionTrusted=true`，`stateMu` 外重建 hooks/catalog（结果 trusted、`alwaysApproved=false`；不得串行调用公共 `ClearSessionGrants()` 后再单独置位）；`commands.go:59` 的 `ProjectTrusted` 改为 `sessionTrusted || 持久化`；`run.Reload`（`reload.go:203`）与子 agent `InheritHooks`（`agents.go:374`）的 hooks 信任入参由 host 注入（`ReloadSettings.HookTrusted`/`agentBuildContext.hooksTrusted`），不再调用 `run.Trusted(cwd)`；`Host.SetDenySideEffects(bool)` 运行期策略与 `denySideEffects` 读取接入权限门。
- `SubmitRequest.Content` 结构化内容路径：`Submit` 跳过 `ui.BuildUserContent`；技能块前置；排队/reload 保留；测试本地/远程两条路径。`RunStarted.Content` 与 `CompactionStart.Reason/TokensBefore` 事件字段补齐（见 §3.3 第 8 条）。
- `Spec.OnSnapshotChanged` 与 `Snapshot.Rev`：`publishSnapshotLocked` 递增；通知非阻塞。
- **历史恢复 seam**：`Host.HistorySnapshot()`（返回 `{History, Complete, ViewRev}`；仅作为无 run 初值/本地调用；`ClearSessionGrants` 亦为本地 seam，不映射 wire）与内部 `ViewChanged{History, Complete, ViewRev}` 事件（**仅在历史内容实际改变时**于 bind/重装/`switchSession` 后、手动 Compact/Rebuild 成功后、run goroutine 追加用户消息后（`run.started` 帧之后、`runtime.StartRun` 之前）、`TurnEnd` 前、自动/手动 compaction 后、`Done` 前等安全点深拷贝并在 `stateMu` 内递增 `ViewRev` 后同步入 `events` 通道；内容不变的 bind/`reload` 不发送、不递增 `ViewRev`、旧 `historySnapshotId` 偏移不变）；不改 `SessionView` 忙时语义；测试运行中多次 turn/截断/尚未落盘/`ViewChanged` 先于 `TurnEnd` 等场景。**分页由 `hostmanager` Hub 在 P3 对不可变 history 快照实现**（`historySnapshotId`、有界缓存 + TTL，会话关闭/`host.shutdown` 时清理；订阅替换不清理）；`agenthost` 不新增 `HistoryPage`。
- **关闭/取消 seam**：`Host.CloseResult()`（`SaveWarning`/`PersistErr`/`ResumeHint`/`Closed`、最终持久化/关闭明细）；`Host.CancelDetailed()`（`Stopped/Running/Operation/RunID`；Operation 枚举见 §3.3 第 6 条；`Cancel()` 扩展为同时取消在飞 `/sh`，当前实现只取消 compactAttempt/rebuild）；manager 的 `SessionCloseGrace` 语义（`agenthost` 仅 `/sh`/jobs 2s 有界，run/maint 无界）；不承诺超时立即可复用 ID。
- `Spec.Trust`/资源所有权：每会话独立 `Tools/MCP/Plugins/Memory/Shell/SubAgentJobs/Reloader/SessionStore`，均由 `agenthost.Close` 关闭（**不新增** `Spec.Resources`/`CloseResources`/`OwnResources`）；`SubAgentJobs` 会话私有或过滤；`diag` 归属。
- `Prompter` 不变；`New` 签名尽量不改；`Spec` 不放 wire 字段。
- 测试：权限矩阵（内建分类穷举、同名不豁免、MCP/plugin/未知、allow/deny/always/timeout/no-approver、无 dispatcher、hook 改写后审批、TOCTOU、子 agent goroutine/process、TUI 弹层）、`Cwd`、Trust 共享、`Snapshot.Rev`、HistorySnapshot/`ViewChanged` 顺序、CloseResult、CancelDetailed、`go test -race`。

验收/退出：
- 现有 TUI/agenthost 测试全绿（除权限收紧的预期变更）；新增权限矩阵与全部 seam 测试。
- 不改变事件语义/通道容量/关闭顺序（除 CloseResult/CancelDetailed 附加）。
- TUI 本地未信任目录不再“无确认直接拒绝/绕过”：弹层可用，`--approve` 路径通过。

风险：高（装配/信任/子 agent）；小步 PR：P2a Cwd/Trust/Snapshot.Rev，P2b 权限门 + TUI 弹层 + 子 agent，P2c 历史/关闭/取消/资源。估算 ~1200–2000 行（含测试）。

### P3｜`hostmanager`：多会话、Lease/Subscription、Hub、历史、所有权、生命周期

改动面：
- 新包 `internal/hostmanager`：
  - `Manager`（配置、SpecFactory 注入、会话表、lease 表、ID reservation、生命周期、TTL/lease 过期、关闭、cwd allowlist、命令白名单/工具策略）。
  - 新增 `internal/hostconvert`（`agenthost` DTO ↔ wire；仅依赖 `agenthost`+`hostapi`+`hostwire`+stdlib）供 manager 编码与 `hostremote` 解码；`agenthost` 不导入 `hostapi`/`hostwire`。
  - `Session`（`*agenthost.Host`、hub、ownerLease/observers、perm 表、epoch、状态、history 影子读取；**不持有** `alwaysApproved`/`sessionTrusted`，它们归 `agenthost`）。
  - `Lease`（principal、能力、owner/observed、control subscription、lastActivity）；`releaseLease` 统一语义（不取消 run、失败 pending、移除订阅）；**owner 释放/接管时在 `policyMu` 下先 `Host.SetDenySideEffects(...)`（按 §5.4：HTTP owner/ownerless → flag、本地 owner → false）并 `Host.ClearSessionGrants()`（短 `stateMu` 清授权、`stateMu` 外重建 hooks/catalog），再对外标记 ownerless；`session.create`/`session.resume` 返回前完成一次 `SetDenySideEffects(...)`（本地 owner → false）**。
  - `SessionHub`（不可变 ring、Seq、Partial、History 投影/分页与 `historySnapshotId` 有界快照、control 通知 `state.changed`/`resync.required`/`stream.ready`、subscription 队列与溢出、锁外序列化）。
  - `Subscription`（原子 attach/replay/live、首开窗口、重连宽限、替换、控制队列）；socket 绑定连接、HTTP 由传输层拿 `subscriptionId`。
  - `Approver`/`Prompter` 的 **fail-closed 默认实现**（P3 阶段所有 run 不可绕过权限；P4 替换为反向请求路由）。
  - 全部方法实现（`session.create/list/resume/history/close/state/view/prompt/cancel/...`）与 `session.invoke` 命令白名单校验；传输层只调用。
  - 反向请求/权限请求路由骨架（P4 完整接线）；`releaseLease` 清理 pending。
- 测试：manager 单测（真实 agenthost + faux provider）、Seq/epoch 重置/回放/截断/Partial/History 分页与快照 pinning/清理、订阅溢出只摘除该订阅、control 不占 Seq、慢消费者不阻塞 run、多会话隔离、lease 过期/释放、owner/observer/detach/adopt、TTL、关闭顺序/CloseResult、幂等表、ID 并发、cwd/命令白名单。
- 需要 `SpecFactory` 抽象，便于测试注入脚本化会话；生产实现放 `hostmanager` 或 `internal/hostfactory`，复用 `run.SetupEnvIn`，与 `hostserver.DefaultFactory` 合并后删除旧实现。

验收/退出：
- 无传输层也能跑 manager 契约测试（通过直接方法调用或内存 transport）。
- 事件 Seq 单调连续（同 epoch）、回放一致、慢消费者不阻塞 run；`go test -race` 无泄漏。
- 运行中 `session.resume` 能取到 History/Partial；`eventsTruncated` 下完整重建测试通过。
- 旧 `hostserver` 暂未切换时两套并存但冻结：P3 先新增 manager 与测试，P5 切换传输并删除旧实现；期间 `pigo serve` 仍走旧路径（不新增功能）。

风险：高（并发/生命周期/历史）；估 ~2200–3500 行。建议按 hub/lease/manager/历史拆 PR。

### P4｜权限与反向请求（Ask / Permission）远程路由

改动面：
- `hostmanager.RequestRouter`：把 `agenthost` 的 `Prompter.Ask` 与 `Approver.ApproveTool` 变成反向 JSON-RPC 请求；只投递给 owner lease 的控制流（socket 连接或 HTTP 控制订阅）；**首开窗口与 `reconnectGrace` 内排队；窗口/宽限耗尽、订阅移除、lease 释放、socket EOF 立即失败**；超时/取消/无控制流拒绝/报错；`ask` 错误/回答结构转换。
- 服务端随机 `requestId`（≥128 bit）、pending 表校验 principal/lease/session/epoch；重复/迟到响应幂等；observer/其他 lease 响应忽略。
- `permission.allow`/`always` 的路由与响应语义（`always` 写 `agenthost` 会话级 `alwaysApproved`，不写 `trust.json`）；会话关闭/取消时清理 pending；`/trust` 不进 remote。
- 删除 `hostserver.permissionGate`/`permissionTable`/`alwaysApproved` 的重复实现（在 P5 绑定后删除）；保留 `trust.ToolCallSummary` 复用；静态门由 `agenthost` 的 `AuthorizeToolCall` 承担。
- 测试：P3/P4 权限矩阵、反向请求并发、无控制流/断线/超时/取消/重复/伪造/跨 lease、observer 不可回答、`always` 仅会话级（另一会话/另一 lease 仍需询问）、子 agent/MCP/plugin 请求也走同一路由；HTTP 控制队列由 P6 复用。

验收/退出：
- 权限门只有一个实现（`agenthost` + manager 路由）；P3 的 fail-closed 默认实现被真实路由替换后仍有测试兜底。
- 反向请求在 socket 与内存 transport 上测试通过；HTTP 在 P6 用同一套 conformance 测试。
- TUI 本地 Approver 已在 P2 完成；P4 不阻塞 P2 发布。

风险：中高（安全语义）；估 ~900–1500 行。

### P5｜本地 socket v2 传输 + `hostclient`/`attach` 迁移

改动面：
- `internal/hostserver`：
  - 连接层改为受控 JSON-RPC 2.0 NDJSON；`hello` v2/能力/限制/connection lease；认证/token；`client.detach`；批量仅请求；`maxLineBytes`；写队列；**连接绑定 subscription**；单 subscription 溢出只摘除该会话订阅（发送 `resync.required`），连接写阻塞超时则断开连接并释放 lease。
  - 全部方法转调 `hostmanager`；删除旧 `Factory/AgentSpec/envAgent/sessionState/switchModel/appendTail/permissionGate` 与旧 `hostapi.EventMapper` 使用。
  - `releaseLease`：EOF/detach/超时释放 owned → ownerless、移除 observer、失败 pending、关闭订阅、不取消运行中 turn；**释放/接管路径在 `policyMu` 下先 `Host.SetDenySideEffects(...)`（ownerless 保持 flag 值，见 §5.4）并 `Host.ClearSessionGrants()`（短 `stateMu` 清授权、`stateMu` 外重建 hooks/catalog），再对外标记 ownerless；`session.create`/`session.resume` 返回前完成一次 `SetDenySideEffects(...)`（本地 owner → false）；并行 `releaseLease` 扫描与 `session.resume` 由 `policyMu` 串行保证不交错**。
  - `session.invoke` 本地默认允许全部命令（含 `/trust`/`/sh`）以保持 TUI/attach 行为，但需 `invoke` 能力与 owner；HTTP 白名单与 `/sh` 的 AND 规则在 P6 生效。
- `internal/hostclient`：v2 socket 客户端；lease 管理；请求/通知/control/反向请求分发；订阅/resume/history 分页；`FlushEvents`；`client.detach`；`pigo attach` 迁移（prompt 异步 + 事件泵 + 反向请求处理器 + 队列/resume + 权限应答 + `--tui` 远程 TUI 入口）。
- `internal/cli/hostcmd`：`serve` 使用新 manager/传输；`attach` 适配 v2（`prompt` 立即返回，等 `done` 事件；权限用反向请求响应；旧 `permission.decide` 移除）；`pigo serve status/stop` 适配；**删除 `serve.go` 启动时的 `mgr.SetSessionTrust(cwd)`**（`--approve` 仅经 `Spec.Approve` 作用于本地会话）；`--approve` 与 `--http` 同时配置时经 `diag`/启动日志告警。
- 退役旧代码与旧测试：重写/迁移 `hostserver/*_test.go`、`hostclient/*_test.go`、`hostcmd/*_test.go`；保留 `hostpath` 测试。
- 兼容测试：v1 客户端 `hello` 到 v2 服务端 → 1012 + 关闭；v2 客户端到 v1 行为 shim（`hello` 返回 -32602）→ 可操作提示；`server.json` 兼容；`client.detach` 后同连接再次 create/resume 的 v2 语义（与 v1 有意不同，CHANGELOG 记录）。

验收/退出：
- 完整 socket 端到端：create/resume/history/prompt/stream/done/queue/cancel/report/compact/reload/close/detach/observer/adopt/lease/订阅溢出/重连 全部通过；同一脚本与进程内 agenthost 规范化等价（事件类型/关键 data；Seq/epoch 与耗时除外）。
- `pigo serve --daemon` + `pigo attach` 真进程 e2e 通过。
- 旧 v1 测试删除/迁移，无死代码。

风险：高（最大回归面）；估 ~1800–2800 行 + 测试重写。

### P6｜HTTP + SSE 传输与安全

改动面：
- 新包 `internal/hosthttp`：
  - `Server` 启动/停止、`/v2/rpc`、`/v2/events`、`/v2/host`、`/v2/schema`、`/healthz`；与 `hostmanager` 对接；不实现业务逻辑。
  - 认证（Bearer、`X-Pigo-Lease`、ticket、常量时间、token 文件权限/读取）、TLS 配置、loopback 检查、Host/Origin/CORS/CSRF（cookie 可选）、限流/大小/并发限制（每 lease ≤4 SSE、每 principal ≤16）、SSE 保活/重连 id 格式/`Last-Event-ID` 规则/订阅宽限、慢消费者关闭、`server.shutdown`、优雅关停。
  - Lease 生命周期（hello 创建/续租、TTL 扫描、`releaseLease`）、`host.issueEventTicket` 绑定 `(lease, session, subscription, role)`、反向请求响应 POST 204。
  - 运行期 deny 策略：manager 在 owner 取得/释放时（`policyMu` 下，先于对外标记 ownerless）调用 `Host.SetDenySideEffects(...)`（HTTP owner 或 ownerless → `--http-deny-side-effects` 值；本地 owner → `false`；ownerless 不得设 `false`，防持久化信任绕过）；observer 订阅不受 flag 影响。
- `internal/hostpath`/`hostcmd`：`--http*` flags（含 `--http-invoke-allow`、`--http-allow-shell`、`--http-allowed-cwds`、`--http-deny-side-effects`、`--http-allow-remote`、TLS、token-file、**observer token file/角色**、TTL/宽限）、`http.token`/`http.observer.token`、`server.json.http`、`serve status` 展示、拒绝非 loopback 明文；**HTTP 会话 `Spec.Approve=false` 与 `serve.go` 的 `SetSessionTrust(cwd)` 删除落地**；`--approve`+`--http` 同时配置的启动告警（`diag`/日志）。
- `internal/hostclient` HTTP 传输（POST `/v2/rpc` + SSE 客户端 + 订阅/票据/`Last-Event-ID` 重连/lease 续租）。
- 测试：`httptest`/真实 listener 的安全矩阵、subscription 原子 replay→live、首开窗口、重连宽限、ticket、lease 过期/释放、Origin/Host/CORS、cwd allowlist/符号链接、命令白名单/`/trust`/`/sh`、图片内联/本地路径不读、慢消费者、并发/批量、长请求、HTTP 与 socket 契约一致（同一 conformance suite）。
- 文档：安全模型、curl 示例、ticket/lease 流程、TLS/反代/HTTP2 注意事项。

验收/退出：
- HTTP 与 socket 跑同一契约测试，规范化结果一致（唯一差异：lease 生命周期/事件通道/反向响应/崩溃恢复，见 §5.2 表；测试显式覆盖该差异）。
- 安全测试全绿：默认 loopback；非 loopback 无 TLS 拒绝；token 不在 URL；过期/越权 ticket 拒绝；lease 过期释放 owner/pending 且不取消 run；Host/Origin/CSRF 校验；observer 默认不能写/读 history（显式授予 `history` 能力时仅可读 `session.history`）；`/sh`、`/trust` 默认不可达；cwd 越权拒绝。
- 浏览器 EventSource 最小 demo（可选手工/文档）可连接并接收事件（测试用 HTTP 客户端模拟 SSE）。

风险：中高（安全面/LEASE/SSE）；估 ~1800–2800 行 + 安全测试。

### P7｜工具交互 wire、TUI 远程化与收尾

改动面：
- `tool.attach`/`tool.input`/`tool.detach`/`tool.view`/`tool.closed` 在 manager/hub/传输实现；**control 通知不进 Seq/回放环**；`viewSeq` conflating；输入幂等与上限；单附件/排他；与 `agenthost.AttachTool` 对接；无 capability/控制流降级。
- `internal/hostremote`：`agenthost.Host` 适配器（State 缓存按 Rev、事件泵、History 分页/重建、Ask/Permission、AttachTool、Invoke、close/resume 切换、控制通知）；`internal/cli/tui` 的远程模式接入（仅 `pigo attach --tui` 入口）；`toolcard`/`ask`/`permission` UI 适配；未知事件忽略；`Details` JSON 值容错。
- `host.issueToken`（可选，动态签发）与 P6 已提供的 observer token 配合；多客户端测试（socket 不同连接 + HTTP 不同 token/lease）。
- 文档/status：`README.md`、`docs/architecture.md`、`CHANGELOG.md`、`docs/harness-capability-matrix.md`（如涉及 harness 能力）；更新旧 TUI 本地 trust 缺陷记录。
- 可选：WebSocket binding（独立 PR，不阻塞 v2 发布）。

验收/退出：
- TUI 本地路径零回归；远程路径与本地对同一脚本产生相同 transcript/事件；
- 工具附件端到端（attach/view/input/detach/closed、幂等、慢消费者/重连降级）；
- 权限弹层/Ask 远程往返；`observer`/多 token/多 lease 隔离；
- 全量 `go build ./...`、`go vet ./...`、`go test -race ./...`、`GOOS=windows go vet ./...`、相关 `hostpath`/`hostcmd` Windows 手工测试（文档化）。

风险：中高（UI + 工具通道）；估 ~1200–2000 行。

### 总体验收（Definition of Done）

1. 仓库只有一套会话装配/执行实现（`agenthost` + `hostmanager`）；`hostserver` 无业务逻辑/无 `Factory/envAgent/sessionState`。
2. `internal/hostapi` v2 全量 schema、能力、错误码、映射守卫、独立 wire History/Details 转换测试通过；禁止类型无过线。
3. socket 与 HTTP 两种传输对同一会话脚本通过同一 conformance suite；lease/subscription 原子衔接、Seq（按 epoch 重置）、回放/截断/重连/慢消费者/History 分页测试通过。
4. 权限门唯一且 fail-closed，覆盖内建/MCP/plugin/子 agent；`Invoke`/`/sh`/`/trust` 远程默认关闭与白名单生效；cwd allowlist、远程 prompt 不读本地图片路径；observer 无写权限；安全测试通过。
5. TUI 默认本地行为保持（除权限默认收紧并配确认弹层这一已记录变化）；远程 TUI 可用；`pigo serve`/`attach` 双向可用。
6. 文档更新：`README.md`（flags/token/lease/HTTP 安全）、`docs/architecture.md §6`、`CHANGELOG.md`；本 spec 状态改为 implemented 或分阶段更新。
7. `go build ./...` / `go vet ./...` / `go test -race ./...` 全绿；`GOOS=windows go vet ./...` 通过；Windows 平台测试按仓库惯例跳过/文档化。

---

## 9. 测试手段

### 9.1 测试分层与基础设施

| 层级 | 手段 | 位置 |
|---|---|---|
| 协议单元 | DTO JSON round-trip、golden、错误码映射、能力/版本、schema 校验、反射/AST 禁止类型、映射表完整性 | `internal/hostapi/*_test.go` |
| 内核单元 | faux/scripted `Provider` 驱动一次完整 run；`agenthost` 状态矩阵/队列/门禁/压缩/权限/HistorySnapshot/CloseResult/CancelDetailed；`hostmanager` lease/subscription/hub/seq/回放/历史分页/所有权/TTL | `internal/agenthost/*_test.go`、`internal/hostmanager/*_test.go` |
| 传输契约 | 同一套 conformance suite 参数化跑 socket、HTTP（以及内存 transport 若可）；同一脚本对比进程内/远程规范化输出 | `internal/hostserver/contract_parity_test.go`、`equivalence_test.go`、`equivalence_http_test.go`（原计划 `internal/hosttest` 未单独成包，见 §9.3 注）、`internal/hosthttp` |
| 端到端 | 真实二进制/daemon：`pigo serve --daemon` + `pigo attach`/HTTP 客户端；`curl` 示例转成测试（httptest 或进程内） | `internal/cli/hostcmd/*_test.go`、`cmd/pigo/*_test.go` |
| 故障注入 | 可控写阻塞/断连/panic/超时/慢订阅者；subscription 队列溢出；回放环淘汰；lease 过期；权限超时/断线/无控制流；持久化失败 | 各包测试用 fake conn/httptest/脚本化 store |
| 安全 | token/lease/ticket/权限/Origin/Host/CSRF/TLS/loopback/角色矩阵/`/sh`/`/trust`/命令白名单/cwd allowlist/图片路径/大小上限/信息泄漏 | `internal/hosthttp/security_test.go`、`hostserver/security_test.go` |
| 并发/泄漏 | `go test -race`；并发 prompt/cancel/attach/resume/close；goroutine 泄漏检测（现有模式）；连接/订阅/lease 清理 | 各包 |
| 进程内长稳（P0–P7 host 栈） | 环境变量门控（`PIGO_SOAK=1`，`PIGO_SOAK_DURATION`/`PIGO_SOAK_SEED`）的 `-race` 循环长稳，覆盖 P0–P7 host 栈：`TestSoak_HostLifecycle`（`agenthost` 状态机）、`TestSoak_TUIEventLoop`（本地 TUI）、`TestSoak_RemoteHost`（`hostremote` 适配器）、`TestSoak_HostStack`（`hostserver` socket + HTTP/SSE 传输）、`TestSoak_TUIRemote`（远程 TUI） | `internal/agenthost/soak_test.go`、`internal/cli/tui/soak_test.go`、`internal/hostremote/soak_test.go`、`internal/hostserver/soak_test.go`、`internal/cli/tui/soak_remote_test.go`；由 `.github/workflows/soak.yml` 运行，按可 grep 的计数标记（`agenthost soak: rounds=`、`tui soak: cycles=`、`hostremote soak: rounds=`、`hostserver soak: rounds=`、`tui remote soak: cycles=`）校验确实执行 |
| 跨传输等价 | 同一脚本在 in-process agenthost、socket、HTTP 上运行，规范化事件序列与关键 RPC 结果；忽略 `seq`/`epoch`/时间/ID 等易变字段；白名单 lease 生命周期/事件通道差异 | `internal/hostserver/equivalence_test.go`（直调 vs socket）、`equivalence_http_test.go`（第三条路径 HTTP+SSE，`TestHTTPWireStreamMatchesDirectAndSocketStreams`）、`contract_parity_test.go`；TUI 侧 `internal/cli/tui/remote_equivalence_test.go` |
| 手工/文档 | `curl -N` SSE、`EventSource` ticket 流程、TLS 自签/反代、`pigo serve status/stop` | `docs`/README 附例，不依赖 CI |

### 9.2 测试约定（沿用仓库）

- 测试与源码同包（需要测未导出 seam 时）；跨传输 harness 可用独立测试辅助包（仅测试导入）。
- 不触碰真实状态：`t.Setenv("PIGO_HOME", t.TempDir())`；host 状态目录用 `t.TempDir()`；不读真实 `~/.pigo`/`~/.agents`/trust。
- 无外部网络/凭据：使用脚本化 provider/fake factory；HTTP 用 loopback 的 `httptest` 或临时 listener，不访问外网。
- Windows 相关：只对传输/文件权限/DACL 的用例加平台守卫；其余走 `hostpath` 抽象；CI 跑 Linux，`GOOS=windows go vet ./...` 必须过。
- 诊断：测试中用 `diag` 的临时 collector 或静默；不写真实 stderr（遵守 `diag.Diagf` 规则）。
- 并发：所有涉及 channel/goroutine 的测试用 `-race`；关闭 channel 用两值接收；`Close` 幂等测试重复调用。
- 金样：golden 放 `testdata/`；更新方式明确（如 `-update` flag），禁止手改无解释。`internal/hostapi` 的 DTO golden 已落盘在 `internal/hostapi/testdata/golden/`（每个注册 DTO 一个 `<Type>.json`，信封 `{type, body}`，由源码内 `goldenExamples()` 确定性生成）；再生成命令：`go test ./internal/hostapi -run TestGoldenFilesOnDisk -update`（幂等，二次运行无 diff）；`TestGoldenFilesOnDisk` 不 skip，并校验磁盘文件与 `goldenExamples()` 经 `writeGoldenFiles` 产出的精确字节串**整文件字节一致**（含信封与 body，任一漂移即提示 `-update`），信封解码与 body 解码均开启 `DisallowUnknownFields`（多余键被抓），目录中缺少或多余的 `.json` 条目都报错并提示 `-update`（`-update` 会一并清除目录中的其它残留条目）。

### 9.3 关键测试装置

1. **`internal/hosttest` conformance harness**：
   > 实现说明（偏差）：该包最终**未单独创建**。下面所述的 `TransportFactory`/`Script`/`Normalize` 职责由 `internal/hostserver` 内的 `equivSocketFactory`（`equivalence_test.go`）、`runHTTPPath`（`equivalence_http_test.go`）、`parityTransport`（`contract_parity_test.go`）承担，TUI 层由 `internal/cli/tui/remote_harness_test.go` 提供本地/远程双宿主夹具；跨传输等价（TC-TUI-011/§9.4）与 socket/HTTP 契约对等均由这些测试直接断言，行为无缺口。
   - `TransportFactory` 接口：启动一个 host 进程内实例（真实 `hostmanager` + `agenthost` + 脚本化 provider/factory），返回客户端（socket/HTTP）；HTTP 返回 `subscription` 级 SSE 客户端；socket 直接使用连接订阅。
   - `Script`：预定义操作序列（hello/lease、create、resume（完整/增量）、history 分页、prompt、cancel、report、compact、reload、close、detach、observer/adopt、permission/ask 应答、tool attach/input）；输出录制的 RPC 结果 + 事件流 + 订阅 `stream.ready`。
   - `Normalize`：去掉 `seq`/`epoch`/`runId`/`toolCallId`/时间/耗时；对控制通知按 rev/viewSeq 归并；比较事件类型序列、key payload 与最终历史。
2. **脚本化会话/Provider**：
   - 复用 `internal/runtime` 的 faux provider 思路（脚本化 `AssistantMessageEvent`、工具调用、thinking、compaction、subagent 事件）；或 manager 测试注入 fake `Session` 实现，避免真实 provider；优先真实 `agenthost` + faux provider 以覆盖状态机/队列/权限/HistorySnapshot。
   - 工具调用用测试工具（`echo`/`ask`/`slow`/`big-output`/`side-effect`/`mcp-like`/`unknown`），可配置延迟/失败/取消；子 agent 测试覆盖 goroutine 与进程隔离。
3. **可控传输与订阅**：
   - socket 用 `net.Pipe`/真实临时 socket；HTTP 用 `httptest.NewServer` / `httptest.NewTLSServer` 或自建 listener（支持 `--http 127.0.0.1:0` 端口发现）。
   - 故障包装：`blockingConn`（写阻塞）、`closingConn`（在事件 N 后断开）、`slowReader`（不读/慢读触发 subscription 溢出）、`flakyStore`（持久化失败）、`panickingApprover`、可注入 `slowHistory`。
   - subscription 检验器：断言 `stream.ready`、replay→live 无缺口、`Last-Event-ID` 续传、宽限期缓冲、首开窗口过期、新订阅替换旧订阅。
4. **反向请求测试客户端**：注册 `ask.request`/`permission.request` 处理器，记录请求与响应；支持延迟/拒绝/断线/重复/迟到/伪造 lease/超时场景；HTTP 响应走独立 POST 并断言 204。
5. **SSE 测试客户端**：基于 `net/http` 读取 `text/event-stream`，解析 `id:`/`data:`/注释，区分带 id 的有序号事件与无 id 的 control；支持 `Last-Event-ID` 重连、主动取消、ticket 获取；不依赖浏览器。另用 `EventSource` 语义模拟器自动重连（无 RPC）验证宽限内续传与宽限外 `resync.required`。
6. **Schema/golden 校验器**：读取 `testdata/*.json`，对照 `hostapi` 类型 round-trip 与 schema；反射/AST 守卫作为独立测试；`ToWireMessages` 对不可序列化/超限 `Details` 的降级校验。`internal/hostapi` 的磁盘 golden 在 `internal/hostapi/testdata/golden/`（每个注册 DTO 一个 `<Type>.json`，信封 `{type, body}`），由 `go test ./internal/hostapi -run TestGoldenFilesOnDisk -update` 确定性生成并与源码内 `goldenExamples()` 保持一致（`TestGoldenFilesOnDisk` 不 skip、逐文件做 `{type, body}` 信封 + 注册表存在 + `DisallowUnknownFields` 解码校验）。

### 9.4 跨传输等价测试

- 同一 `Script` 至少在 3 条路径执行：
  1. 进程内 `agenthost` 直接调用（TUI 快路径）；
  2. `hostmanager` + socket NDJSON（连接绑定 lease/订阅）；
  3. `hostmanager` + HTTP JSON-RPC + SSE（lease + subscription）。
- 比较：
  - 事件类型与顺序（规范化后）；`text.delta` 拼接结果、`thinking.delta` 最终值、工具 start/end、compaction、done 的错误/告警；
  - RPC 结果（snapshot 关键字段、队列状态、报告文本规范化换行、错误码、历史分页结果）；
  - 持久化后的会话文件内容（消息数/角色/文本；允许时间/ID 规范化）。
- 已知差异必须白名单并测试：**lease 生命周期（socket 连接级 vs HTTP TTL）、事件通道（连接 vs SSE subscription）**、`seq`/`epoch` 绝对值、`transport` 字段、ticket/首开窗口/重连宽限。不得用“忽略差异”掩盖业务差异（例如历史重建、权限、状态矩阵、关闭结果必须一致）。

### 9.5 故障注入与并发

- 在 run 的每个关键点断开连接/SSE：`run.started` 后、`text.delta` 多个后、`tool.start` 后、`tool.end` 后、`turn.end` 后、`compaction` 中、`done` 前/后；重连后检查历史/partial/replay 不丢不重。
- 慢消费者：subscription 暂停读取直到队列溢出 → 收到 `resync.required`/流关闭 → 该会话订阅被移除而连接/其他会话保持；重新 `session.resume`（增量或完整）恢复。ring 足够时续传，不足时 `eventsTruncated` + history/partial 重建。
- 取消：在 prompt/auto-compact/compact/rebuild/ `/sh` 各阶段调 `session.cancel`；断开连接/lease 过期后无法 cancel（需接管）；运行继续；接管后 cancel/close。
- 反向请求：权限等待中取消、owner lease 过期/断连、无控制流、SSE 首开窗口过期、超时、重复回答、迟到回答、观察者/其他 lease 尝试回答、伪造 requestId/srv id。
- 持久化失败：store 写失败时 `done.saveWarning`、`session.close` 返回 `CloseResult` 的告警/错误、会话不丢；close 期间 `Done` 被丢弃时仍能拿到 `saveWarning`。
- panic 恢复：`agenttool` 的 `runTool` 已有工具 panic 恢复；需补测的是 Provider/hook/manager/hub goroutine 的 panic 隔离——recover 后对应 RPC `-32603`、连接可继续或安全断开、不泄露栈；不得杀 host。
- 关停：运行中 `host.shutdown`/SIGTERM；检验关闭顺序、持久化部分结果、lease/subscription 清理、连接/SSE 关闭、文件清理、goroutine 退出。
- 进程内长稳（补充上述故障注入与并发场景）：P0–P7 host 栈另由环境变量门控（`PIGO_SOAK=1`）的进程内长稳循环压测，随 `.github/workflows/soak.yml` 在 `-race` 下运行，并以可 grep 的计数标记校验确实跑过：`TestSoak_RemoteHost`（`internal/hostremote`，真实 `hostmanager`+`hosthttp`+`hostclient` 之上的远程适配器附加/重建/租约与反向请求）、`TestSoak_HostStack`（`internal/hostserver`，socket 与 HTTP+SSE 传输）、`TestSoak_TUIRemote`（`internal/cli/tui`，真实远程栈上的 TUI ask/权限面板、resize、中断与 `/new`）。

---

## 10. 测试用例

> 编号规则：`TC-<域>-<序号>`。每个用例都应能在 CI 中执行（除注明“手工/可选”）。阶段列为首次必须通过的阶段。

### 10.1 协议与 DTO（TC-PROTO）

| 编号 | 用例 | 步骤/输入 | 期望 | 阶段 |
|---|---|---|---|---|
| TC-PROTO-001 | JSON-RPC 请求/响应 round-trip | 每个方法代表参数/结果 | 序列化→反序列化相等；无未知字段丢失 | P1 |
| TC-PROTO-002 | JSON-RPC 错误形状 | 构造 `-32602`、`1003` 等 | `error{code,message,data}` 完整；`data` 可反序列化 | P1 |
| TC-PROTO-003 | 未知方法不关连接 | 先 `hello` 认证成功，再发 `no.such`，再发一个合法方法 | 返回 `-32601`；连接仍可用 | P1 |
| TC-PROTO-004 | 批量请求 | 2 个请求 + 1 个通知；空数组；65 项；把反向请求响应混入 batch；把 `hello` 放进 batch | 响应数组按输入顺序对应；通知无响应项；空数组/65 项/混入响应/批量 hello → `-32600`（hello 规则）| P1 |
| TC-PROTO-005 | 禁止上线的 Go 类型 | 反射/AST 遍历 `hostapi` 导出 struct 与字段 | 无 `any`/`error`/`func`/`chan`/interface（含 interface 切片）/未白名单指针/`trust.*`；全部 JSON tag；wire 字段不出现 `agentcore.MessageList`/`ContentList`/`AskRequest` | P1 |
| TC-PROTO-006 | `Host`/`Event` 映射完整 | 遍历 `agenthost.Host` 方法、`Event` 具体类型（含内部 `ViewChanged`） | 每个有 wire 映射或显式本地白名单；白名单只精确等于 `Skills`/`HistorySnapshot`（仅无 run 初值）/`ClearSessionGrants`/`SetDenySideEffects`（本地 seam）与内部 `ViewChanged`（`ResumeHintBeforeClose` 经 `CloseResult.ResumeHint` 映射到 `session.close.resumeHint`，不算本地）；断言 `SetDenySideEffects` 无任何 wire 方法对应，避免实现者为过守卫而暴露远端策略控制；`CloseResult`/`CancelDetailed` 必须有独立 wire 映射（关闭/取消失败路径测试） | P1/P2 |
| TC-PROTO-007 | `Details` 降级 | 构造不可 JSON 序列化的 `Details`；构造超大 `Details` | 返回 `detailsOmitted=true`；`result` 仍可读；不 panic/不泄露内部类型 | P1 |
| TC-PROTO-008 | `Details` 正常 JSON | map/slice/数字/字符串/嵌套 | 客户端得到等价 JSON 值；不依赖 Go 类型 | P1 |
| TC-PROTO-009 | `WireTrustInfo.Decision` 枚举 | 生成 `trustdecision.Undecided`/`Trusted`/`Untrusted` 与 `enabled=false`；另测未知字符串 | wire 为 `undecided`/`trusted`/`untrusted`（无 `disabled` 值；`enabled=false` 时 decision 仍为 `undecided`）；`hostapi` 自立不导入 `trust`；映射回 Go 枚举一致；未知字符串归一化为 `undecided` | P1 |
| TC-PROTO-010 | `SkillParam` 纯值 | 带 `Syntax()` 的参数 | wire 为 `{index,rest,default,placeholder}`，无函数/方法依赖 | P1 |
| TC-PROTO-011 | wire 消息转换 round-trip | `ToWireMessages` 转换含 thinking/tool calls/images 的 `agentcore.MessageList`；含不可序列化/超限 `Details` | 客户端得到独立 `WireMessage`/`AssistantMessage` JSON（无 Go 类型）；`Details` 标准化/降级 `detailsOmitted`；图片引用/内联正确 | P1 |
| TC-PROTO-012 | 依赖守卫 | `go list -deps ./internal/hostapi`、`./internal/hostwire`、`./internal/hostclient` | `hostapi` 只含 stdlib（不含 `agentcore`/`provider`/`trust`/`trustdecision`/`runtime`/`cli/*`）；`trustdecision` 只含 stdlib；`hostwire` 只含 `hostapi`/`agentcore`/`trustdecision`/stdlib（不含 `trust`/provider/runtime/cli/agenthost/hostmanager/hostserver/hosthttp/hostclient）；`hostclient` 不含 `agenthost`/`provider`/`runtime`/`agenttool`/`cli/*` | P1 |
| TC-PROTO-013 | 版本协商 | 客户端 version=1/2/3；服务端 version=2 | 1/3 返回 `1012` 及区间；2 成功 | P1/P5 |
| TC-PROTO-014 | 能力门槛 | 对未授予 `invoke`/`shell` 的连接调用对应方法 | 返回 `ERR_UNAVAILABLE/ERR_FORBIDDEN`（按 §4.5），不执行副作用 | P1/P6 |
| TC-PROTO-015 | schema 与 golden 一致 | 跑 schema 校验器 | 所有 golden 示例通过 schema；缺字段/错类型被抓 | P1 |
| TC-PROTO-016 | History DTO 分页 | 构造大历史，`session.history {offset,limitMessages}` 多页、空历史、非法/超界 offset、极小 `maxBytes`、过期/未知 `snapshotId`、单条超大消息 | 独立 wire History 无 `MessageList`/`any`；`nextOffset`/`complete` 正确；软上限 4 MiB，单条超大独占一页 `pageOversize=true`（>32 MiB `contentOmitted`）；每页至少前进一条；跨页不重不漏；非法 offset `ERR_INVALID_PARAMS`、无效 snapshotId `ERR_NOT_FOUND` | P1/P3 |
| TC-PROTO-017 | 错误码映射表 | 遍历 sentinel 构造错误 | `ErrLeaseExpired`→1018 等所有映射与 §4.5 一致；未知错误只给泛化文案，细节进 `diag` | P1 |
| TC-PROTO-018 | `HistorySnapshot` 与 `CancelDetailed`/`CloseResult` 线形 | 运行中/超时/持久化失败场景 | 线形字段完整（`saveWarning`/`cancelled`/`running`/`operation`/`runId`；`operation` 枚举见 §3.3 第 6 条）；无内部 `error` 类型 | P1/P2 |
| TC-PROTO-019 | 图片与限制字段 | 内联图片超限、超张数、`Details` 超限、JSON 数字边界 | 按 limits 明确拒绝或截断/降级；不 panic；schema 表达限制 | P1/P6 |
| TC-PROTO-020 | 独立 wire Content/Ask/Trust 转换 | `ToWireContentList`/`ToAgentContentList` 覆盖 text/thinking/toolCall（合法/非法 arguments）/image；`ToWireAskRequest`/`FromWireAskResponse` 覆盖多问题/多选/空答案；`WireTrustInfo` 全枚举 | 转换往返一致（非法 arguments 与 `ToolCallContent.MarshalJSON` 字符串规则一致）；`hostapi` 不出现 `agentcore.ContentList`/`AskRequest`/`trustdecision.Decision` 字段；`TrustDecision` 全枚举映射一致；未知字段忽略 | P1 |

### 10.2 事件 Seq、回放、Partial（TC-SEQ）

| 编号 | 用例 | 步骤/输入 | 期望 | 阶段 |
|---|---|---|---|---|
| TC-SEQ-001 | 跨 turn 单调 | 同一会话连续 2 个 run（含工具、压缩事件） | `seq` 从 1 连续递增，跨 turn 不重置、不重复 | P3 |
| TC-SEQ-002 | 订阅者顺序一致 | 两个订阅者同时订阅 | 收到同一事件相同 `seq`；各自顺序一致 | P3 |
| TC-SEQ-003 | 正常回放 | 订阅→记录到 seq N→断开→`resume {afterSeq:N}` | 仅收到 `seq>N` 的新事件；无重复无缺失 | P3 |
| TC-SEQ-004 | 回放完整区间 | 记录 1..K 后断开，`resume {afterSeq:0, includeHistory:false}`（ring 足够） | `replay` 1..K，`eventsTruncated=false`，`replayTo=K`，随后实时事件从 K+1 起 | P3 |
| TC-SEQ-005 | 回放淘汰截断 | 发超过 ring 字节/条数的事件后 `resume {afterSeq:0, includeHistory:true}`（完整重建路径）；另测 `includeHistory:false` 的增量路径 | `includeHistory:true`：`eventsTruncated=true`（仅诊断）、`replay=[]`、`replayFrom=replayTo=lastSeq`、返回 history 第一页/`historySnapshotId` 与 `partial`（若运行中），客户端不得应用 replay 并可重建；`includeHistory:false`：`eventsTruncated=true`、`replay=[]`、无 `history*` 字段，客户端回退完整重建 | P3 |
| TC-SEQ-006 | 当前 turn 优先保留 | 旧 turn 大量事件 + 当前 turn 少量事件 | ring 中当前 turn 事件保留；旧事件先淘汰 | P3 |
| TC-SEQ-007 | 运行中 attach | 运行中 `resume {afterSeq:0}`（ownerless 场景为 observer；observer token 无 `history` 能力） | 返回 `role=observer`、`state.snapshot.running=true`、`partial` 与 replay；`history*` 字段省略；实时后续连续 | P3 |
| TC-SEQ-008 | epoch 变化 | 关闭并重启 host（同一持久化会话），或会话重装 | `epoch` 不同；客户端走全量重建；旧 `Last-Event-ID` 不导致错配 | P3/P5 |
| TC-SEQ-009 | 事件顺序单出口 | 触发 Notice + RunStarted + QueueUpdate | wire 上按 hub 分配的 Seq 顺序可解释；不出现重复序号 | P3 |
| TC-SEQ-010 | 未知事件忽略 | 服务端注入未知 `type` 的事件（测试用） | 客户端不报错、不断流、继续处理后续事件 | P3/P7 |
| TC-SEQ-011 | `state.changed` 去抖与 Rev 关系（含 frozen） | 快速触发多次 Snapshot 发布与 `notice`/`queue.update`/`reload.notice` 事件；另测 frozen/closing 期间发布 | 50ms 窗口内合并为少数 `state.changed`；`State.Rev`/`state.changed.rev` 单调递增且与同刻 `Snapshot.Rev` 一致；事件帧 `rev` 与 `State.Rev` 同源同一 `agentHost.rev` 计数器；客户端只做同类去重、不跨类比较；frozen 后不再递增 `rev`/不再产生新 `state.changed`；最终缓存最新 | P3 |
| TC-SEQ-012 | `done` 后事件 | `done` 后紧跟 `queue.update`/下一轮 `run.started` | 客户端清该 run 状态但继续接收；不把 `done` 当流结束 | P3/P7 |
| TC-SEQ-013 | control 通知不占 Seq | 在两次有序事件之间注入 `state.changed`/`tool.view`/`resync.required`/反向请求 | 有序事件 `seq` 仍连续；回放不含 control；control 可重复/可不重放 | P3/P7 |
| TC-SEQ-014 | `stream.ready` 首帧与衔接 | HTTP 订阅：`session.resume` 响应已带 `replay` 与 `partial`（`includeHistory=true` 时另带 `history` 第一页）；打开 SSE 先收到 `stream.ready {epoch,fromSeq:replayTo+1,...}`，随后直接 live | `stream.ready` 为首帧；SSE 不重复发送 `seq <= replayTo` 的事件；live 从 `replayTo+1` 起无缺口无重复；`seq <= replayTo` 的重复帧被客户端丢弃/不重复应用 | P3/P6 |
| TC-SEQ-015 | 新订阅替换旧订阅 | 同 lease 再次 `session.resume`（新 `subscriptionId`） | 旧订阅被原子替换并收到结束/关闭；新订阅从声明位置无缝续传；旧流不再收事件 | P3/P6 |
| TC-SEQ-016 | epoch 重置 Seq | 关闭后重开同 ID（新 epoch），连续 2 个 run | 新 epoch 的 `seq` 从 1 开始；旧 `Last-Event-ID`/旧订阅被拒绝/触发重建 | P3/P6 |
| TC-SEQ-017 | 回放淘汰后完整重建 | 发超 ring 事件后，带 `afterSeq:0` resume 且 `includeHistory:true` | `eventsTruncated=true`、`replay=[]`、返回分页 history/partial 与 `replayTo`；按 history+partial 重建后 live 从 `replayTo+1` 接续 | P3/P6 |
| TC-SEQ-018 | 回放环当前 turn 保留（并发） | 运行中大量输出 + 旧 turn 交错 | 当前 turn 事件优先保留；重建结果与进程内 transcript 等价；无重复/缺文本 | P3 |
| TC-SEQ-019 | Partial 不可变快照并发 | 高频 `text.delta`/`thinking.delta`/`tool.start`/`tool.end` 更新与大量并发 `session.resume`/attach（`-race`） | 每个返回的 `partial` 自身一致（不撕裂/不读到更新中的 map/slice）；与对应 `replayTo`/history 快照边界一致；无数据竞争；旧 subscription 持旧引用不受新事件影响 | P3/P6 |
| TC-SEQ-020 | 维护期 compaction/rebuild 与 prompt 的 history 更新 | 通过进程内 `Host.Events()` 订阅或 hub 测试钩子断言内部 `ViewChanged`：手动 `session.compact`（成功/`NoOp`/失败）与 `session.rebuild` 成功后立即 `session.resume{includeHistory:true}` 与 `session.history`；UserPromptSubmit hook 阻断 prompt；正常 prompt；`reload` 不改历史 | 成功 compact/rebuild 后 Hub history 等于压缩/重建后的消息（不残留已折叠消息）；`ViewChanged` 先于 `Compaction` 帧；`NoOp` 仍有 `Compaction` 帧但无 `ViewChanged`、history 不变；`Rebuild` 无 `Compaction` 帧也有 history 更新；hook 阻断 prompt 时 history 不含 user message 且不发 `ViewChanged`；正常 prompt 时 `ViewChanged` 在 `run.started` 之后、首个 `text.delta` 之前，`replayTo=run.started.seq` 时 history 不含 user message、其后含；reload 不改历史不发 `ViewChanged`；分页快照不串页 | P2/P3 |

### 10.3 并发、队列、取消与背压（TC-CONC）

| 编号 | 用例 | 步骤/输入 | 期望 | 阶段 |
|---|---|---|---|---|
| TC-CONC-001 | 运行中第二次 prompt | run 进行中 `session.prompt` | 返回 `state=queued` + `queueId`；不 `ERR_BUSY`；发送 `queue.update`；当前 run 完成后自动启动 | P3/P5 |
| TC-CONC-002 | 队列执行顺序 | 排队 A、B，当前 run 完成 | 依次启动 A、B；每次 `queue.update` 剩余项正确 | P3 |
| TC-CONC-003 | 维护期拒 prompt | reload/rebuild/mcp/fetch 进行中 `session.prompt` | `ERR_BUSY`；队列/`Rev` 不变；不产生 run | P3 |
| TC-CONC-004 | auto-reload 合并 pending | auto-reload 中 `session.prompt` | 返回 `awaiting_reload`；reload 后以原 ID 启动；只启动一次 | P3 |
| TC-CONC-005 | 运行中 setModel pending | run 中 `setModel`/`setThinking` | 成功；`State.Pending` 变更；当前 run 仍用旧配置；下一轮用新配置 | P3/P5 |
| TC-CONC-006 | 维护期 setModel busy | reload/compact-attempt/attempts-between 中 `setModel` | `ERR_BUSY`；`Pending`/applied 不变 | P3 |
| TC-CONC-007 | cancel run（Detailed） | run 中 `session.cancel` | 返回 `{cancelled:true,running:true,operation:"run",runId}`；run 取消收尾；`done.error.code=1015`（`ERR_CANCELLED`）标明取消；持久化部分结果 | P3 |
| TC-CONC-008 | cancel compact/rebuild | maintenance 中 `cancel` | compact/rebuild 可取消（`true`）；reload/mcp/fetch 不可取消（`false`, `running=true`） | P3 |
| TC-CONC-009 | cancel 幂等/空闲 | idle 或已取消后再 `cancel` | `cancelled=false`；不报错；不产生额外事件 | P3 |
| TC-CONC-010 | prompt 幂等 | 同 `clientPromptID` 同 payload 连发两次；不同 payload 同 ID | 同 payload 返回同一结果、只入队/启动一次；不同 payload → `ERR_CONFLICT` | P3 |
| TC-CONC-011 | 并发多请求不阻塞 | 一边流式 run，一边并发发 cancel/state/permission 响应 | 控制请求及时处理；不等待 run 结束；无死锁 | P3/P5 |
| TC-CONC-012 | 慢 subscription 溢出 | 订阅者停止读取直到队列满 | **只移除该 `(lease,session)` 订阅**并收 `resync.required`；同一连接其他会话/其他订阅不受影响；run 继续；重新 resume 恢复 | P3/P5/P6 |
| TC-CONC-013 | 慢订阅者不丢文本 | 慢读后重连且 ring 足够 | 拼接的 `text.delta` 与完整运行文本一致；无缺字 | P3/P5/P6 |
| TC-CONC-014 | 关闭幂等 | 并行/重复 `session.close` | 只执行一次关闭；所有调用返回一致结果；不发重复 `session.closed` | P3 |
| TC-CONC-015 | goroutine 泄漏 | 开/关连接、订阅、attach、run 多轮 | goroutine 数回到基线；无阻塞 channel 泄漏 | P3/P5/P6 |
| TC-CONC-016 | lease 过期与 turn 运行 | owner 无活动超过 TTL，期间 run 运行 | lease 过期；owner 置空、pending 权限/ask 失败；turn **不取消**；observer 可接管观察；重连 owner 可自动接管 idle | P3/P6 |
| TC-CONC-017 | 关闭与并发请求竞态 | 多个 goroutine 同时 prompt/cancel/close/resume/history/state | 状态机一致；无数据竞争/死锁；`CloseResult` 不丢 `saveWarning`；最终化完成且 tombstone 清理后 ID 可按正常规则复用 | P3 |
| TC-CONC-018 | 权限等待不阻塞其他 RPC/事件 | 权限/ask pending 时并发 state/history/cancel/另一会话 prompt | 均及时响应；事件继续；取消/关闭能立即终结 pending | P3/P4 |
| TC-CONC-019 | 批量并发语义 | 一个 batch 同时含 prompt + cancel + state | 按输入顺序/明确的串行化执行，结果自洽；不出现 half-started run | P3/P5/P6 |

### 10.4 会话、所有权与多客户端（TC-SESSION）

| 编号 | 用例 | 步骤/输入 | 期望 | 阶段 |
|---|---|---|---|---|
| TC-SESSION-001 | create 成功 | `session.create {cwd, model, title}` | 返回 `session`、State、新 `epoch`、`subscriptionId`（`replayTo=0`、无 history/partial）；连接/lease 成为 owner；HTTP 首开窗口内 SSE 收到 `stream.ready` 后的实时事件；cwd 记录正确 | P3/P5/P6 |
| TC-SESSION-002 | create 幂等重试 | 同 `clientRequestID` 连发两次 | 返回同一会话；只创建一个；store 无重复 | P3 |
| TC-SESSION-003 | create 并发 ID | 并发 50 个 create | ID 唯一；无相同 ID 覆盖；reservation 清理正确 | P3 |
| TC-SESSION-004 | 无效 cwd | 不存在/非目录/cwd 为空 | 空 cwd 解析为 host 启动目录；不存在/非目录返回 `ERR_INVALID_PARAMS`；不留下半初始化会话 | P3 |
| TC-SESSION-005 | 他人 owned | 连接 A create；连接 B `resume`（auto/owner） | `ERR_FORBIDDEN`；不泄露会话内容；A 不受影响 | P3/P5 |
| TC-SESSION-006 | owner lease 释放而 run 继续（区分 socket EOF / HTTP lease 过期 / HTTP SSE 短暂断流） | A create+prompt；socket EOF 与 HTTP lease 过期（不 detach）各测；另测 HTTP SSE 短暂断流但在 `reconnectGrace` 内后重连 | socket EOF / HTTP lease 过期 → run 继续、pending permission 拒绝/ask 错误、会话 ownerless、无 owner 时 observer 可订阅；释放后 `Snapshot.TrustInfo.SessionTrusted/AlwaysApproved=false` 且 `denySideEffects` 按 §5.4（HTTP ownerless=flag 值，本地=持久化策略不变）；HTTP SSE 短暂断流期间 **owner 不释放、pending 不失败**，重连后仅送达一次 | P3/P5/P6 |
| TC-SESSION-007 | ownerless 观察（运行/空闲）与 owned 观察 | 上述运行中 B `resume {mode:"observer"}`；ownerless idle 会话 `mode:"observer"`（observer token）；owned 会话另一 lease `mode:"observer"`；另测显式 `includeHistory:true`（无 `history` 能力） | 三种场景均 `role=observer`；ownerless idle 返回只读 state、`partial` 省略、不报错；缺省 `includeHistory=false`（`history*` 省略）；显式 `includeHistory:true`（无 `history` 能力）→ `ERR_FORBIDDEN`；只读；不能 prompt/cancel/close/approve/成为 owner；不改变原 owner | P3 |
| TC-SESSION-008 | ownerless idle 接管 | A 的 run 完成且断开后 owner token 的 B `resume {mode:"owner"}` | 接管成功；不重复装配磁盘 transcript；`includeHistory` 缺省为 true（`afterSeq==0`）返回历史/状态/snapshotId | P3 |
| TC-SESSION-009 | 同客户端重复 resume | A 对自己 owned 的会话 `resume` | 幂等返回当前状态；不重复注册/不重置 | P3 |
| TC-SESSION-010 | observer 升级 | turn 结束后 ownerless；observer token 的 lease 调 `resume {mode:"owner"}`；另用 owner token 的新 lease 调 `mode:"owner"` | observer token 仍 `ERR_FORBIDDEN`（不能升级）；owner token 的新 lease 接管成为 owner，旧 observer 关系/列表清理（其他 observer 保留只读）；原 observer lease 后续写操作仍被拒 | P3 |
| TC-SESSION-011 | detach 语义 | socket owner `session.detach`；HTTP owner `client.detach` | 释放该 lease 的 owner/观察与订阅；run 继续；pending 收敛；detach 回包前释放完成，新连接可立即 resume/observe | P3/P5/P6 |
| TC-SESSION-012 | session.close | idle/running 下 owner close | 取消 run、持久化部分结果、发 `session.closed`、释放资源；再次调用幂等返回同一最终结果（不返回 `ERR_CLOSED`）；磁盘保留 | P3 |
| TC-SESSION-013 | close grace 超时 | 用阻塞工具使收尾超时（`SessionCloseGrace` 到期） | 返回 `ERR_DEADLINE (1008)`；会话保持 `closing`；后台最终化继续；tombstone 保留至完成，期间不承诺立即可复用 ID；重试 `session.close` 幂等等待结果；不泄漏 | P3 |
| TC-SESSION-014 | idle TTL 回收 | 无 owner/observer/run，等待 TTL | 资源释放、注册表移除；持久化仍可 resume；有 observer/run 时不回收 | P3 |
| TC-SESSION-015 | list 可见性 | A 拥有 S1；B 拥有 S2；ownerless S3；持久化 S4 | 各自 list 能看到自己的 + ownerless/持久化（按设计），看不到对方 owned；权限正确 | P3/P5 |
| TC-SESSION-016 | host.shutdown | 多会话运行中 shutdown | 停止新请求、`server.shutdown` 通知、取消/持久化/释放、关闭监听、清理状态文件；成功 `{ok:true,timedOut:false}`；grace 超时 best-effort 返回 `{ok:false,timedOut:true}`（连接先关则 EOF），不返回 JSON-RPC `ERR_DEADLINE` | P3/P4 |
| TC-SESSION-017 | session.list 与 limit | limit 省略/0/1/N/201/负数 | 省略或 0 → 默认 50；1/N 原样；>200 夹到 200；负数 → `ERR_INVALID_PARAMS`；顺序稳定；不泄密 | P3 |
| TC-SESSION-018 | 持久化恢复 | close 后重启 host，`resume` 同 ID | 历史与消息一致；cwd/model 恢复；新 epoch；seq 从 1 开始 | P3/P5 |
| TC-SESSION-019 | lease 续租与过期 | HTTP lease 持续活动；另一个 lease 放任过期 | 活动 lease 续租成功；过期 lease 释放 owner/subscription；不取消 run | P3/P6 |
| TC-SESSION-020 | 运行中/维护期 `session.resume` 带历史 | run 已产生多 turn 且消息尚未落盘；另测手动 compact/rebuild 后立即 `resume {includeHistory:true}`，新客户端 `resume {includeHistory:true}` | 返回运行中安全点 history 第一页（含未落盘消息）+ `partial` + `replayTo`；维护期改写后 history 为最新（见 TC-SEQ-020）；随后分页 `session.history` 得到其余；无缺无重 | P2/P3/P6 |
| TC-SESSION-021 | 运行中 `session.resume` 不带历史 | 同上，`includeHistory:false` | 返回 `partial` + replay；`history`/`historyNextOffset`/`historyComplete`/`historySnapshotId` 字段省略（不是空数组/false 占位）；`partial` 不含已提交 turn（无 `turns` 字段），只含当前未完成 turn 的 text/thinking/tools；客户端可按需调 `session.history` | P2/P3/P6 |
| TC-SESSION-022 | History 分页一致性与边界 | 运行中/维护期翻页，期间 append/自动或手动压缩/rebuild 发生；用 resume 返回的 `snapshotId`；另测 `offset<0`、超界 offset、`maxBytes` 极小/极大、过期/未知 `snapshotId`、单条消息 >4 MiB 与 >32 MiB、reload 不改历史期间翻页并显式断言 `ViewRev` 与旧 `historySnapshotId` 偏移不变 | 偏移基于不可变快照；新消息/压缩/rebuild 不改变旧 offset；reload 不改历史时旧 `snapshotId` 偏移不变；complete/nextOffset 稳定；`offset<0` → `ERR_INVALID_PARAMS`；超界返回空页 `complete=true`；`maxBytes` 夹在 `[1KiB,maxHistoryPageBytes]`，每页至少前进一条不循环；单条超软上限独占一页 `pageOversize=true`，>32 MiB 该条 `contentOmitted=true` 不破帧；未知/过期 snapshotId → `ERR_NOT_FOUND`；快照有界并可清理 | P2/P3 |
| TC-SESSION-023 | ownerless idle 接管（lease 级） | A 释放 lease 后 owner token 的 B（或同 principal 新 lease）`resume {mode:"owner"}` | 单一 owner；复用/加载 agent 不重复装配 transcript；旧 lease 操作被拒；observer token 的 lease 请求 `mode:"owner"` → `ERR_FORBIDDEN` | P3/P6 |
| TC-SESSION-024 | close 期间 `Done` 被丢弃仍取 saveWarning | close 时 run 并发结束、事件通道满/丢弃 `Done`；store 写失败 | `CloseResult.SaveWarning` 返回告警；RPC 结果不丢告警；会话已落盘可 resume | P2/P3 |
| TC-SESSION-025 | 关闭后访问 | closing 期间发 prompt/compact/setModel/tool.attach；最终化完成移出注册表后发 prompt/state/history/attach；随后 `session.resume` 同 ID；结果缓存过期后重试 `session.close` | closing 期间写操作/启动 op 返回 `ERR_CLOSED (1007)`，`state`/`history` 仍可读；移出注册表后返回 `ERR_NOT_FOUND (1002)`（不重开会话）；`resume` 从磁盘恢复为新 epoch；`session.close` 在结果缓存 TTL 内幂等返回同一 `WireCloseResult`，过期后 `ERR_NOT_FOUND` | P3/P5/P6 |
| TC-SESSION-026 | resume 参数与 epoch 校验 | `afterSeq=-1`、同 epoch `afterSeq>lastSeq`；恢复后返回 epoch 与客户端记录不同 | 前两者 `INVALID_PARAMS (-32602)`（不是 `ERR_CONFLICT`）；epoch 变化时客户端丢弃旧状态与 replay/partial 并以 `afterSeq:0,includeHistory:true` 完整重建，不重复/错配 | P2/P3/P6 |

### 10.5 权限与 Ask（TC-PERM / TC-ASK）

| 编号 | 用例 | 步骤/输入 | 期望 | 阶段 |
|---|---|---|---|---|
| TC-PERM-001 | 已信任目录放行 | 目录 trusted，调用 bash/write | 不询问；执行正常 | P2 |
| TC-PERM-002 | `Spec.Approve` 放行 | 未信任但 `Approve=true` | 不询问；执行正常 | P2 |
| TC-PERM-003 | 未信任无 Approver | 未信任，`Approver=nil`，调用副作用工具 | 拒绝；工具结果含解释文案；不执行 | P2 |
| TC-PERM-004 | 允许一次 | Approver 返回 `Allow:true, Always:false` | 工具执行；下次仍需询问 | P2/P4 |
| TC-PERM-005 | 拒绝 | Approver 返回 `Allow:false`（含拒绝时 `tool.start`/`tool.end`/附件断言） | 工具不执行；不发出 `tool.start`、也不发出 `tool.end`；不注册附件、`tool.attach` 返回 `ERR_NO_SUCH_CALL`/不可附着；partial 中不出现该 callId；返回 deny 文案；模型可继续 | P2/P4 |
| TC-PERM-006 | always 会话级 | `Allow:true, Always:true` 后同会话再调用；另开新会话调用 | 同会话后续不再询问；新会话仍需询问；`trust.json` 未变 | P2/P4 |
| TC-PERM-007 | 超时拒绝 | `PermissionTimeout` 到期；随后发送迟到 answer（HTTP 与 socket 各测） | 拒绝；pending 表清理；HTTP 迟到响应返回 `204`（不改变决定、不泄露 pending），socket 迟到响应被忽略；首次决定不变 | P4 |
| TC-PERM-008 | owner 断线与宽限差异 | 权限等待中：socket 连接 EOF；HTTP lease 释放/过期；HTTP SSE 短暂断开但在 `reconnectGrace` 内后重连 | socket EOF / lease 释放/过期 → 立即拒绝；run 可继续；ask 同理返回错误；HTTP SSE 断流但在宽限内**不立即失败**，重连后仅送达一次（与 TC-PERM-034 交叉验证） | P4/P6 |
| TC-PERM-009 | 取消 run 拒绝 | 权限等待中 `session.cancel` | 拒绝；等待表清空；不阻塞关闭 | P4 |
| TC-PERM-010 | observer 不能回答 | observer 发送权限响应（HTTP POST /v2/rpc 与 socket 各测） | HTTP 返回 `204`（幂等忽略，不泄露 pending）；socket 忽略；不改变首次决定；observer 调 `session.state` 仍只读 | P4/P6 |
| TC-PERM-011 | `read_only`/`session` 内建工具不询问 | `read`/`view_image`/`grep`/`find`/`webfetch`/`websearch`/`pigo_config`/`bash_jobs`/`question`（以及若注册的 `ls`）；`todo`/`bash_output`/`schedule_*`/`goal_*`/`task`/`task_output`/配置定义的子 agent 工具 | 不产生 permission `Approver` 调用（`question` 只走 Prompter）；直接执行 | P2 |
| TC-PERM-012 | 权限请求只发 owner | owner+observer（observer 场景） | 仅 owner 收到 `permission.request`；observer 不收到 | P4 |
| TC-PERM-013 | 全工具默认需审批 | 未信任：`bash`/`kill_bash`/`write`/`edit`/`memory_search`（`ReconcileFirst` 懒写索引）；MCP 工具（含 resource/prompt）、plugin 工具、自定义/未知工具；以及名为 `read`/`view_image`/`webfetch`/`todo` 的 MCP/plugin/自定义 stub | 均进入权限门并被询问；无 Approver/无控制流时拒绝；`ToolSafetyOf` 对缺 trait 类型返回 `side_effect`；同名不豁免 | P2/P4 |
| TC-PERM-014 | 无 dispatcher 也生效 | 构造无 BeforeToolCall dispatcher 的 host，未信任目录调用写工具 | `buildConfig` 仍安装 `ToolExecutorConfig.AuthorizeToolCall`；权限门触发/拒绝；不会因 `if b.dispatcher != nil` 跳过权限门 | P2 |
| TC-PERM-015 | Approver 错误/取消/超时 fail-closed | Approver 返回错误、ctx 取消、超时 | 工具不执行；错误文案可读；pending 清理；run 可继续 | P2/P4 |
| TC-PERM-016 | goroutine 子 agent 继承权限门 | 主会话未信任，父调 `task`/配置子 agent（`session` 豁免，不询问）；子 agent 调 `read` 与 `write` | 父 spawn 不询问；子 `read` 不询问；子 `write` 触发同一权限请求/拒绝；不能绕过；`always` 仅该会话且 `trust.json` 不变 | P2 |
| TC-PERM-017 | 进程隔离子 agent fail-closed | 进程隔离子 agent 未实现 RPC 转发时调未豁免工具 | 默认拒绝并说明；只读工具可用；不向外写副作用 | P2 |
| TC-PERM-018 | TUI 本地确认弹层 | 本地未信任目录触发写工具；选允许/拒绝/仅本会话允许 | 弹层显示；允许执行；拒绝不执行；仅本会话允许后续不再问；`--approve` 路径不问 | P2 |
| TC-PERM-019 | `Spec.Approve` scope | `Approve=true` 仅置本会话 `sessionTrusted`（仅覆盖本会话） | 本会话放行；同 cwd 的其他会话仍询问；其他 cwd 仍询问；`trust.json` 不写 permanent | P2 |
| TC-PERM-020 | pending 清理释放 lease | 权限等待中 owner lease 过期/`client.detach`/`session.close` | pending 立即拒绝并从表移除；迟到回答被忽略；无 goroutine 泄漏 | P4 |
| TC-PERM-021 | HTTP 禁用副作用（含 ownerless+持久化信任） | `--http-deny-side-effects` 下 owner 调 `bash`/`write`、`todo`/`schedule_create`/`task`/`task_output`、`read`/`grep`/`question`；另：cwd 持久化 `Trusted`、owner `prompt` 后立即 `detach`/lease 过期使会话 ownerless 且 run 继续，随后工具调用 `bash`/`write`/`todo` | 前两组（`side_effect` 与 `session`）均不发起反向请求直接拒绝（即使 owner 已有 session/always 授权或目录持久化 `Trusted`）；`read_only` 仍可用；flag 判定先于授权/Approver；ownerless + 持久化 `Trusted` + flag 开启时 `side_effect`/`session` 仍直接拒绝、不执行、不发起 `permission.request`（步骤 2 先于步骤 4）；白盒断言权限门闭包不缓存策略（run 启动后 owner 释放，下一次工具调用即时读到 deny/授权变化） | P6 |
| TC-PERM-022 | 权限文案安全 | 拒绝/超时/无控制流返回 | 文案含可操作指引（TUI/`--approve`/trust）；不泄露 token/路径敏感信息/栈 | P2/P4/P6 |
| TC-PERM-023 | ask/permission 与关闭竞态 | Ask/permission pending 时并发 close/cancel/shutdown | 所有 pending 收敛为失败/拒绝；不阻塞 close；RPC 不悬挂 | P3/P4 |
| TC-PERM-024 | 内建工具分类穷举 | 遍历 `run.BuiltinToolsIn` 与 `SetupEnv` 追加工具（`memory_search`→`side_effect`、`pigo_config`→`read_only`、`schedule_*`→`session`、`task_output`/`task`→`session`；自定义 agent 为 `*runtime.SubAgentTool`）、goal run 追加（goal_complete/goal_blocked→`session`）；另遍历 `agenttool.LsTool`（`read_only`） | 每个内建工具类型实现 `Safety()` 且 `toolsafety.ToolSafetyOf(tool)` 与 §3.3 第 3 条分类表逐项一致；无遗漏；名称集合与代码清单一致（不存在 `glob`） | P2 |
| TC-PERM-025 | 身份而非名称 | 注册未实现 `ToolSafety` 的 stub，`Name()` 分别返回 `read`/`webfetch`/`todo`/`bash`；再注册一个包装内建 `ReadTool` 但未转发 `Safety()` 的 wrapper | 前四者 `ToolSafetyOf` 均为 `side_effect` 并进入权限门；未转发 trait 的 wrapper 也按 `side_effect`（不得按名放行）；裸内建 `ReadTool` 仍 `read_only` | P2 |
| TC-PERM-026 | 进程隔离子 agent 分类 | 进程子 agent（未实现 RPC 转发时）调 `read`/`todo`/`bash` | `read` 可执行；`todo`/`bash` 等非 `read_only` 在未转发前默认拒绝并说明（fail-closed）；不得按名称豁免；转发实现后走父 owner pending 表 | P2 |
| TC-PERM-027 | 判定顺序互斥 | 未信任目录 + `--http-deny-side-effects` + 会话 `sessionTrusted`/`alwaysApproved`/持久化 trusted；分别调 `read`、`todo`、`bash` | `read` 放行；`todo`（`session`）与 `bash` 均直接拒绝且不发起 `Approver`/反向请求；即使会话已授权也不能绕过 deny-side-effects；未开 deny 时 `todo` 放行（不询问）、`bash` 走信任/Approver | P2/P6 |
| TC-PERM-028 | 未知 Safety 值/外部实现 Safety | 内建 stub 返回非法 `ToolSafetyClass("x")`；外部类型实现 `Safety() { return read_only }`；外部类型嵌入 `*agenttool.ReadTool` | 非法值按 `side_effect`；外部类型即使实现/提升 Safety 也按 `side_effect` 进入权限门（内建身份校验）；不 panic | P2 |
| TC-PERM-029 | hook 改写参数后审批看到的最终值 | PreToolUse hook 在 `BeforeToolCall` 阶段返回 `UpdatedInput`（例如把 `write` 的路径改到未授权目录）；`Approver` 断言 `PermissionRequest`/最终 `call.Arguments` 与 `InputPreview`；回调返回 `UpdatedInput` 时其必须被忽略；另测改写后 schema 非法 | `AuthorizeToolCall` 在 schema 重校验之后调用，收到最终 `UpdatedInput`；`PermissionRequest.InputPreview` 与 wire `permission.request.summary` 均由最终参数经 `trust.ToolCallSummary` 生成；`AuthorizeToolCall` 返回的 `UpdatedInput` 不生效；审批可基于最终参数拒绝；schema 非法直接失败不调用 `Approver`；不存在批准后再被 hook 改写 | P2 |
| TC-PERM-030 | 注册表解析与 TOCTOU | 执行器在 `Get` 后、`AuthorizeToolCall` 前并发 `Unregister`/`Register` 同名工具 | 执行器只解析一次；回调拿到的 `tool` 与执行器将要运行的是同一对象；不按名字二次解析；无数据竞争 | P2 |
| TC-PERM-031 | 未知工具/未注册工具与 prepare 短路收尾 | 运行期工具被移除后模型仍发出同名 tool call；另测 schema 非法与 `BeforeToolCall` hook block；另直接调 `ToolSafetyOf(nil)` | 未注册/`Get` 失败 → 在 `prepareToolCall` 返回 `unknown tool` 错误结果，**不调用** `AuthorizeToolCall`/`Approver`、不执行工具；三条短路路径均**不发 `tool.start`/不发 `tool.end`**、不注册附件、partial 无该 callId；`ToolSafetyOf(nil)` 防御性返回 `side_effect`；错误文案可读；不 panic | P2 |
| TC-PERM-032 | `AuthorizeToolCall` 与 `BeforeToolCall` 顺序与收尾 | 同时安装 hook（改参数）与权限门；hook block 与权限门 deny 分别触发 | 顺序固定为：schema 校验 → `BeforeToolCall` hook（含 `UpdatedInput` 再校验）→ `AuthorizeToolCall` 权限门 → 执行；hook block 时不调用 Approver、不发 `tool.start`/`tool.end`；权限门 deny 时不执行工具、不发 `tool.start`/`tool.end`、不注册附件 | P2 |
| TC-PERM-033 | 会话级授权清理、hooks/command catalog 重建与 reminder 清理 | 分别设置 `sessionTrusted`/`alwaysApproved` 后触发：①owner lease 释放/接管；②`/trust off`；③`/trust on`；④`/trust once`；⑤`/new`、`/resume` 走 `switchSession`；project hook 的 `SessionStart` 注入 `additionalContext`（尚未消费）后触发清理；project 层模板/命令存在时断言 `session.commands`；在飞 run 中触发 `/trust off` 并在随后工具调用观察探针；另在 owner 变更后新 owner 调 side-effect 工具 | ①owner 变化：`ClearSessionGrants()` 无条件清 `sessionTrusted` 与 `alwaysApproved`，重建 hooks 与 command catalog（project hooks 不再执行、`session.commands` 不再含 project tier 命令/模板、不重发 `SessionStart`、不换 binding/epoch/Seq/ViewRev）；②`/trust off`：同上两者皆 false、hooks/catalog 非 trusted；③`/trust on`：持久化 Trusted 后 `ClearSessionGrants()`，两者为 false 但 hooks/catalog trusted；④`/trust once`：同一 `policyMu` 转换内在单 `stateMu` 临界区先清后置（不与 owner 释放交错），结果 `sessionTrusted=true`、`alwaysApproved=false`、hooks/catalog trusted；⑤`/new`/`/resume`：`wireHooks` 前授权已清空、新 hooks 按清空后信任解析、`SessionStart` 恰好一次；旧 hooks 的 pending `SessionStart` one-shot 被丢弃、新 owner 首个 turn 的 provider context 不含旧文本，todo/goal provider 保留；在飞 run 保留旧 seams 至 run 结束（已知窗口，owner 接管只在 idle）；owner 变化、`/trust once`、`/new`、`/resume` 均不写 `trust.json`，`/trust on`/`/trust off` 仅写入持久化决策 `Trusted`/`Untrusted` 且均不写共享 `trust.Manager.session` map；`/trust on`/`/trust off` 不再调用 `ClearSessionTrust`/`SetSessionTrust`，白盒断言 session map 长度与内容不变；重建在 `stateMu` 之外（屏障期间 `stateMu.TryLock()` 成功、权限门不阻塞）；`ClearSessionGrants` 无 wire 映射 | P2 |
| TC-PERM-034 | 宽限期权限请求只送达一次与控制队列上界 | HTTP SSE 断开进入 `reconnectGrace` 后触发 permission 请求；重连后收到请求并回答；另测请求 `timeoutMs` 先于重连到期、宽限先耗尽/订阅被替换、重连后迟到响应、新连接接管时已送达项不重发、控制队列第 65 条与超过 256 KiB | 宽限期内请求排入控制队列，重连后仅送达一次（不重复、不丢失）；已送达项在接管时只补发未送达项；**超限时拒绝新入队请求、保留既有 pending**（前 64 条仍按序送达，第 65 条/超字节请求立即拒绝并记 `diag`）；请求超时先到期 → permission 拒绝；宽限耗尽/订阅替换 → 立即拒绝；迟到/重复响应 HTTP `204` 且首次决定不变 | P4/P6 |
| TC-PERM-035 | `--http-deny-side-effects` 运行期策略切换（免重装/ownerless 保持） | `--http-deny-side-effects` 开启时：⓪本地 socket 创建会话后立即调 `bash`/`todo`；①本地 socket 创建会话 → detach → HTTP owner `resume{mode:"owner"}` 接管 idle → 调 `bash`/`todo`；②HTTP observer 订阅本地 running/ownerless 会话；③未开 flag 时 HTTP owner 接管本地 ownerless idle → 调 `bash`；④从 store 加载的 HTTP 会话调 `bash`；⑤cwd 持久化 `Trusted`，HTTP owner `prompt` 后立即 `detach`/lease 过期（run 继续）→ 后续 `bash`/`todo`；⑥本地 socket owner 的 running 会话（前置态白盒注入：`alwaysApproved=true` 且 cwd 持久化 `Trusted`——先在 Undecided 目录经 Approver 取 `always`，再由测试直接写 `trust.json` 并重载 manager；**不得**经 `/trust on` 构造），在 `stateMu` 外的 hooks/catalog 重建处设置测试屏障暂停，触发 owner 释放并在屏障未释放时立即发起后续工具调用 | ⓪本地 socket 会话 `create` 返回前已完成 `SetDenySideEffects(false)`，`bash`/`todo` 走本地策略（不被 deny 拦截）；①接管成功且 **epoch/Seq 不重置**、不重新装配；`bash` 与 `todo` 直接拒绝、不发起反向请求；②observer 订阅成功（只读，不受 deny flag 影响）；③未开 flag 时接管成功且 `bash` 走 `permission.request` 并经 owner 批准；④store 加载路径同样只读；⑤ownerless 期间仍为 flag 值（非 false），`bash`/`todo` 直接拒绝、不发起 `permission.request`、不执行；⑥本地 running owner 释放时先设 deny/清授权再对外 ownerless；重建暂停期间 `stateMu.TryLock()` 成功、权限门不阻塞，后续 `bash`/`todo` 立即直接拒绝（即使旧 `alwaysApproved=true`、持久化 `Trusted`）、不执行、不发起 `permission.request`，解除屏障后仍拒绝（负向对照：故意先清授权后设 deny 时本用例必须失败）；无“策略不匹配 → ERR_FORBIDDEN” | P6 |
| TC-ASK-001 | Ask 往返 | 测试工具发起 question；客户端应答 | 工具收到答案；事件流有对应结果 | P4 |
| TC-ASK-002 | 多问题/多选 | 一次请求含多问题/多选答案 | 答案顺序与问题对应；字段完整 | P4 |
| TC-ASK-003 | Ask 超时 | 客户端不应答超时 | `Prompter.Ask` 返回错误；工具得到错误结果；不挂死 | P4 |
| TC-ASK-004 | Ask 取消/断线与宽限差异 | run cancel；socket EOF；lease 释放/过期；HTTP SSE 断流但在 `reconnectGrace` 内 | cancel / socket EOF / lease 释放立即返回错误；HTTP 宽限内继续排队、重连后仅送达一次（与 TC-ASK-007 交叉验证）；迟到答案被忽略 | P4/P6 |
| TC-ASK-005 | 无控制流/ownerless | 无 owner lease 的远程 Ask（runner 无人 attach 或 lease 过期） | 立即返回错误，不阻塞 run；无 panic；错误映射一致 | P2/P4 |
| TC-ASK-006 | 重复/迟到响应 | 同 srv id 发送两次/超时后发送/伪造 id/跨 lease 响应（HTTP 与 socket 各测） | 幂等；不重复投递；HTTP 一律 `204` 且不改变 pending/决定；socket 忽略；不泄露 pending 存在性；不 panic | P4 |
| TC-ASK-007 | Ask 首开窗口与宽限 | HTTP SSE 尚未建立时 Ask 发生（首开窗口内建立）；SSE 断开后宽限期内产生 Ask/permission 并重连；另测首开窗口过期与宽限耗尽 | 首开窗口内请求排队并在 SSE attach 后送达；宽限期内请求继续排队并在重连后**仅送达一次**；首开窗口过期/宽限耗尽/订阅移除 → 立即失败（permission 拒绝、ask 报错）；原请求超时计时不暂停 | P4/P6 |
| TC-ASK-008 | 跨 lease/跨会话不串答 | owner A 的 Ask，租约 B/其他会话客户端响应 | 被忽略/拒绝；答案只投递给 A 会话对应请求；不泄露 pending 存在性 | P4/P6 |
| TC-ASK-009 | 答案数量/结构校验 | 对 2 个问题只返回 1 个答案、多返回、缺 `selected`/`text`、答案顺序错位 | 数量不符或字段非法按错误响应处理（工具得到错误结果，不截断/补齐）；正确数量按索引对应；不 panic | P4 |

### 10.6 工具交互（TC-TOOL）

| 编号 | 用例 | 步骤/输入 | 期望 | 阶段 |
|---|---|---|---|---|
| TC-TOOL-001 | attach 活调用 | ToolStart 后 `tool.attach` | 成功；返回 attachmentId；收到最新 `tool.view` | P7 |
| TC-TOOL-002 | attach 不存在/已结束 | 未知 callId/工具已结束 | `ERR_NO_SUCH_CALL` | P7 |
| TC-TOOL-003 | 重复 attach | 同一 call 两个连接/重复 attach | 第二个 `ERR_ATTACHED`；首个不受影响 | P7 |
| TC-TOOL-004 | conflating 最新 | 工具快速发多帧，客户端慢读 | 客户端最终看到最新视图；`viewSeq` 递增；旧帧可被覆盖 | P7 |
| TC-TOOL-005 | 输入 FIFO | 发多条 `tool.input` | 工具按顺序收到；不丢 | P7 |
| TC-TOOL-006 | 输入幂等 | 同 `inputSeq` 重发（同/不同 payload） | 同 payload 返回 duplicate 且不重复入队；不同 payload `ERR_CONFLICT` | P7 |
| TC-TOOL-007 | detach | 客户端 `tool.detach` | 工具 `Detached()` 关闭；`Views` 关闭；不可重 attach | P7 |
| TC-TOOL-008 | 工具结束顺序 | 工具结束 | `tool.closed` 先于 `tool.end`；前端关闭面板；之后 attach `ERR_NO_SUCH_CALL` | P7 |
| TC-TOOL-009 | 未知 Kind 降级 | 发 `Kind:"weird"` 的视图 | 客户端渲染 `Text`；不丢弃；不报错 | P7 |
| TC-TOOL-010 | 重连不复活 | attach 中断开重连 | 旧附件关闭；新连接可看到 `tool.start`/`tool.end` 文本，不再收到旧 view；不 crash | P7 |
| TC-TOOL-011 | 无 capability | 未授予 `tools.attach` | `ERR_UNAVAILABLE`/本地降级文本；不影响 run | P7 |
| TC-TOOL-012 | 大数据/不可序列化 | `Data` 超限/不可序列化 | `dataOmitted=true`；`Text` 仍送达；有上限不 OOM | P7 |
| TC-TOOL-013 | observer 不可 attach | observer 调 `tool.attach` | `ERR_FORBIDDEN` | P7 |
| TC-TOOL-014 | 无控制流 attach | 无可用控制订阅/连接时 `tool.attach` | `ERR_UNAVAILABLE (1005)`；工具继续运行不受影响；重连后仅见文本 | P7 |
| TC-TOOL-015 | 附件输入上限/并发 | 并发 attach、超 4096 条/1 MiB 输入、`tool.input` 与 tool.end 竞态 | 单附件排他（`ERR_ATTACHED`）；超限拒绝新输入而非静默丢；结束后输入得 `ERR_NO_SUCH_CALL`/`ERR_CLOSED` | P7 |
| TC-TOOL-016 | 权限/关闭与附件 | pending 附件时 `session.close`/lease 过期/订阅溢出 | `Views` 关闭（工具见 `Detached()`）；发 `tool.closed`（可达时，reason 对应枚举）；无泄漏 | P7 |

### 10.7 本地 socket 传输（TC-SOCK）

| 编号 | 用例 | 步骤/输入 | 期望 | 阶段 |
|---|---|---|---|---|
| TC-SOCK-001 | 认证流程 | 未 hello 发 `session.list`；错误 token 发 `hello`；正确 token 发 `hello` | 未认证方法返回 `ERR_UNAUTHORIZED (1001)`（不执行方法）；错误 token 返回 `ERR_UNAUTHORIZED` 并关闭连接；正确 token 成功建立连接/lease | P5 |
| TC-SOCK-002 | 首条非 hello | `hello` 前发任意方法（含未知方法） | 一律 `ERR_UNAUTHORIZED (1001)`（未认证不进入方法分派）；按 §5.1 不执行任何会话操作 | P5 |
| TC-SOCK-003 | NDJSON 分帧 | 一条消息一行、含换行转义/大 payload | 正确解析；`maxLineBytes` 超限报错并断开 | P1/P5 |
| TC-SOCK-004 | 并发请求 | 长 RPC 与 `cancel`/`session.state` 并发 | 并发处理；响应按 id 关联；不阻塞 | P5 |
| TC-SOCK-005 | 批量请求/响应 | 数组请求含通知 | 响应按序；通知无响应 | P5 |
| TC-SOCK-006 | 慢写断开 | 客户端不读，服务端写阻塞超过 grace；同连接其他会话慢于单项订阅 | 先仅摘除溢出订阅；连接写阻塞超时则断开连接并释放 lease；run 不阻塞；无泄漏 | P5 |
| TC-SOCK-007 | `client.detach` 握手 | detach 后立即新连接 resume | detach 回包前释放完成；新连接不因 EOF 竞争失败 | P5 |
| TC-SOCK-008 | 畸形 JSON/超大行 | 垃圾行、超 32MiB 行 | `-32700`/错误；超大行断开；不崩溃/不 OOM | P5 |
| TC-SOCK-009 | 平台端点 | POSIX 0600 / 路径长度回退 / 陈旧清理；Windows DACL/owner（平台测试/手工） | 沿用现有 `hostpath` 测试；全部通过 | P5 |
| TC-SOCK-010 | 单实例 | 已有 host 再启动 | 报告已运行（pid）；不破坏现有 socket | P5 |
| TC-SOCK-011 | hello 建立连接 lease/订阅 | `hello` 后创建/订阅两会话；检查 `leaseId`/`subscriptionId` | 返回 lease/capabilities/limits；连接绑定 lease；两会话事件独立编号/控制 | P5 |
| TC-SOCK-012 | 连接级 lease 释放 | 一条连接拥有 S1/S2，EOF；另一条连接接管 | 两会话 ownerless；pending 失败；run 继续；EOF 不取消 run；无重复释放 | P5 |
| TC-SOCK-013 | 多会话订阅溢出隔离 | 同连接订阅 S1/S2，阻塞 S1 的发送 | S1 收 `resync.required` 并移除订阅；S2 事件继续；连接不断；重新 resume 恢复 | P5 |
| TC-SOCK-014 | v1 hello → 1012 并关闭 | 发送 `hello {version:1}` 或缺失 version | 返回 `ERR_VERSION_UNSUPPORTED (1012)` + 区间；socket 关闭；不执行任何会话操作 | P5 |

### 10.8 HTTP + SSE 传输与安全（TC-HTTP / TC-SEC）

| 编号 | 用例 | 步骤/输入 | 期望 | 阶段 |
|---|---|---|---|---|
| TC-HTTP-001 | 默认绑定 | 启动 `pigo serve --http 127.0.0.1:0` | 仅监听 loopback；状态文件写 http 地址/端口；端口可用 | P6 |
| TC-HTTP-002 | 非 loopback 无 TLS | `--http 0.0.0.0:port`（无 allow/TLS） | 启动失败并给出原因 | P6 |
| TC-HTTP-003 | 非 loopback+TLS+allow | 配置 cert/key + allow | 启动成功；HTTP 拒绝明文，HTTPS 成功（证书可验证） | P6 |
| TC-HTTP-004 | Bearer 认证 | 无/错/正确 token 调 `/v2/rpc` | 401/401/200 | P6 |
| TC-HTTP-005 | JSON-RPC 错误为 200 | 正确 token，非法 params | HTTP 200 + error `-32602` | P6 |
| TC-HTTP-006 | Content-Type/大小 | 非 JSON Content-Type；超大 body | 415 / 413；不进入 handler | P6 |
| TC-HTTP-007 | 批量 over HTTP | 数组请求 | 数组响应按序；通知省略；空/超限 `-32600` | P6 |
| TC-HTTP-008 | SSE 基本流 | 创建/提示后 `GET /v2/events`（Bearer） | 收到 `text/event-stream`；事件 JSON-RPC notification；`id` 递增 | P6 |
| TC-HTTP-009 | SSE ticket 绑定与复用 | `host.issueEventTicket {sessionId,subscriptionId}` → `GET /v2/events?subscription=&ticket=`；错/过期/跨 session/跨 subscription/跨 role；未知 subscription；同订阅签两张 ticket；已建立流跨过 expiresAt；订阅被移除/首开窗口过期 | 有效 ticket 可建立连接并可重复用于同订阅重连；两张有效 ticket 均可建立连接（新连接接管旧流）；**状态码写死**：ticket 无效/过期或 Bearer 无效 → `401`；ticket 有效但 scope 不匹配（session/subscription/role，含未知 subscription，不泄露存在性）→ `403`；本 scope 订阅已移除/首开窗口过期/宽限耗尽 → `410`；已建立的长连接在 ticket 过期后仍继续（不主动断流）；换订阅或 lease 释放/close 后全部 ticket 失效 | P6 |
| TC-HTTP-010 | ticket 不可调 RPC | 用 ticket 调 `/v2/rpc` | 401 | P6 |
| TC-HTTP-011 | Last-Event-ID 续传 | 断开后在宽限内带 `Last-Event-ID: <epoch>:<seq>` 重连同订阅；另带 `afterSeq=N` 查询参数请求 `/v2/events` | 仅收到 `seq>N` 的后续事件；控制通知无 id；`/v2/events` 出现 `afterSeq` 返回 `400` 且不建立流 | P6 |
| TC-HTTP-012 | SSE 重连与 epoch/越界 | 重启 host 或 gap 超范围后用旧 `Last-Event-ID`；宽限超时后重开 | `stream.ready{eventsTruncated:true}` + `resync.required` 后关闭；客户端调用 `session.resume` 重建；不静默错配 | P6 |
| TC-HTTP-013 | 反向请求 | 权限/ask 通过 SSE 下发；客户端 POST 响应 | 正确关联 srv id；结果生效；重复响应幂等 | P6 |
| TC-HTTP-014 | 慢 SSE 消费者 | 单 subscription 不读直到队列满；同 lease 另一会话正常 | 该流收到 `resync.required`/关闭并移除订阅（无宽限）；另一会话不受影响；run 不阻塞；重新 resume 可恢复 | P6 |
| TC-HTTP-015 | 长 RPC | compact/reload/rebuild/invoke 超短超时 | 服务端不提前断开；可配置；客户端可重连/查询状态 | P6 |
| TC-HTTP-016 | 关停/健康检查 | `/healthz` 无认证；`host.shutdown` | healthz 200 ok；关停后连接关闭、状态文件清理 | P6 |
| TC-HTTP-017 | Origin/Host | `Origin: https://evil`、`Host: evil`、`Origin: null` | 默认拒绝（403）；允许列表内 origin 成功 | P6 |
| TC-HTTP-018 | CORS | 预检 OPTIONS / 响应头 | 默认无 CORS；开启后仅允许列表且带 `Vary: Origin` | P6 |
| TC-HTTP-019 | 原子 replay→live 与首开窗口 | `resume` 后延迟打开 SSE（窗口内）；期间产生事件；窗口外打开 | 窗口内先收 `stream.ready`，随后仅收到订阅缓冲的 live 事件（`seq > replayTo`；`replay` 已在 resume 响应中交付，SSE 不重发），无缺口无重复；窗口外 `410 Gone`；resume 可重建 | P6 |
| TC-HTTP-020 | 断线宽限与替换 | SSE 断开 20s 后重连；同订阅双开新连接；同 lease 再 resume 新订阅 | 宽限内续传；新连接接管并关闭旧连接；新订阅替换旧订阅并让旧订阅 `resync.required` | P6 |
| TC-HTTP-021 | lease 缺失/过期/越权 | `session.*` 不带/带错/带过期 `X-Pigo-Lease`；用 A lease 访问 B 会话 | HTTP 200 + `ERR_LEASE_EXPIRED (1018)` 或 `ERR_FORBIDDEN`；不按租约串访；token 错仍 401 | P6 |
| TC-HTTP-022 | SSE 帧 id/方向 | 检查有序事件带 `id: epoch:seq`；control/ticket/反向请求/心跳不带 id；未知类型 | 符合规则；保活注释；未知类型客户端忽略不崩 | P6 |
| TC-HTTP-023 | 纯响应 POST 与解析错误 | 对反向请求响应 POST、重复/未知响应、畸形 JSON、非 POST、非 JSON Content-Type | 响应一律 204（未知/迟到不报）；畸形 400；方法 405；Content-Type 415；不泄露业务细节 | P6 |
| TC-HTTP-024 | 并发/速率限制 | 单 lease >4 SSE、principal >16、请求洪峰 | 429/`ERR_*`；已有会话/流稳定；无 OOM；限制可配置 | P6 |
| TC-HTTP-025 | 控制流不可用 | SSE 宽限结束后发生 permission/ask；首开窗口已过 | permission 拒绝、ask 报错；不悬挂；后续 resume 恢复 | P6 |
| TC-HTTP-026 | ticket 过期后的 EventSource 重连 | 模拟浏览器：流在 ticket 过期后断开，先用旧 URL 重连，再用新 ticket 新建订阅流；另测宽限已过 | 旧 URL 401/403；客户端用新 ticket 重连或重新 `session.resume` 成功；不丢历史（按重建规则）；token 不落 URL | P6/P7 |
| TC-HTTP-027 | 半开连接不续租与单帧写超时 | 模拟半开 SSE 连接：客户端不读且缓冲未满（写入成功）；缓冲满/写阻塞触发每帧 write deadline（15s）；另测正常心跳；均超过 `leaseTtlMs` | 写入成功/心跳成功才续租（缓冲未满时不读仍可续租）；写阻塞/超时即视为断流进入宽限且**不续租**；lease 到期后 ownerless（`SessionTrusted/AlwaysApproved=false`、`denySideEffects` 按 §5.4），其他 lease 可接管；写 goroutine 不永久挂起 | P6 |
| TC-HTTP-028 | ticket-only 客户端反向请求 | 仅持 ticket 的浏览器客户端触发 permission/ask（无 Bearer、无 cookie） | permission 一律 fail-closed 拒绝、ask 返回错误（不悬挂）；不要求把长期 token 放入 JS；P7 cookie 模式（含 CSRF）时可 `POST /v2/rpc` 应答；客户端收到可操作提示 | P6/P7 |
| TC-SEC-001 | observer 权限矩阵 | 用 `--http-observer-token-file`/`http.observer.token` 的 observer token 调 prompt/cancel/close/invoke/setModel/tool.attach/view/history，以及 `session.resume {mode:"owner"}`/`auto` 接管 ownerless idle 会话 | 全部 `ERR_FORBIDDEN`（JSON-RPC 200 + 1004，不是 HTTP 403）；`state`/`list`/events 可用；显式 `--http-observer-history` 时仅 `session.history` 可读；不能成为 owner | P6 |
| TC-SEC-002 | `/sh` 默认关闭 | 开启 HTTP 但未 `--http-allow-shell`，owner 调 `session.invoke {"/sh echo hi"}` | 不执行；`ERR_UNAVAILABLE`/`ERR_FORBIDDEN`；无 shell 副作用；`/trust` 即使允许命令也永不可用 | P6 |
| TC-SEC-003 | 命令白名单 | HTTP 默认调任意 `session.invoke`；配置 `--http-invoke-allow` 后调白名单内/外命令 | 默认全部拒绝（除显式允许）；仅白名单命令执行；`/sh` 另需 shell 开关；`/trust` 永不通过 | P6 |
| TC-SEC-004 | 历史敏感 | observer 调 `session.view`；另无 `history` 能力的 observer 调 `session.history` | 一律 `ERR_FORBIDDEN`（不返回 History 正文/空壳）；owner 或显式 `history` 能力才可读 `session.history` | P6 |
| TC-SEC-005 | token 不泄露 | hello/status/错误/日志/响应头 | 不出现 `http.token`/`server.token`/API key；URL 中无长期 token | P6 |
| TC-SEC-006 | token 文件权限 | 检查 `http.token`/`server.token` 权限/DACL | 当前用户可读，其他用户不可读写；权限不符可拒绝启动 | P5/P6 |
| TC-SEC-007 | 跨 principal 隔离 | 两个不同 token 的 owner 客户端各自 create+prompt；另测一方断开后的 ownerless 会话与持久化会话 | 各自 **owned** 会话互不可见/不可控；各自 detach 不影响对方；ownerless/persisted 会话按 §6.1 对其他 lease 可见并可由 owner token 接管（不违反隔离） | P6/P7 |
| TC-SEC-008 | 限流/并发上限 | 超过并发/速率上限 | 429/`ERR_*`；服务稳定；不 OOM | P6 |
| TC-SEC-009 | 大字段/日志 DoS | 超大 Details/日志/请求 | 有上限；不 panic；不无限内存 | P1/P6 |
| TC-SEC-010 | DNS rebinding / CSRF | 浏览器 cookie 模式（若实现）或 Bearer 模式 | Host/Origin/CSRF 校验正确；Bearer 不需 CSRF 但拒绝跨源 CORS 默认 | P6 |
| TC-SEC-011 | HTTP prompt 不读本地图片路径 | HTTP prompt 内联 `file://`/本地路径图片或路径遍历 | 只接受 inline 图片数据；拒绝/忽略本地路径读取；不泄露宿主机文件 | P6 |
| TC-SEC-012 | cwd 默认共享/allowlist | 创建会话指定 allowlist 外 cwd、`..`、符号链接逃逸；`session.resume` 接管历史会话；`session.list` 过滤 | 默认仅 host cwd；越权一律 `ERR_FORBIDDEN`（路径非法/不存在才 `ERR_INVALID_PARAMS`）；符号链接按真实路径校验；`resume` 重新校验有效 cwd；`list` 不返回越权会话 | P6 |
| TC-SEC-013 | 历史敏感/observer 能力与 `history.page` 宣告 | observer 无 `history` 能力读 `session.history`/`view`；分别查 `hello`（lease 级）、`GET /v2/host`（principal 级）与 JSON-RPC `host.status`；授予 `--http-observer-history` 后同测；owner 对照 | observer 无 `history` 时 `hello` 的 `capabilities` **不含 `history.page`** 且读 `session.history`/`view` 被拒；授予 `history` 后 `hello` 含 `history.page` 且仅 `session.history` 可读；`GET /v2/host` 为 principal 级、不含 lease 级 `history.page`；`host.status` 不含 `capabilities` 字段（字段冻结）；owner 的 `hello` 恒含 `history.page`；分页受 `maxHistoryPageBytes`；不泄露其他 lease | P6 |
| TC-SEC-014 | TLS 与 token 文件 | 非 loopback 无 TLS/仅 TLS；token 文件权限宽松 | 启动失败/仅 HTTPS；权限不符拒绝启动或清理；不打印 token | P6 |
| TC-SEC-015 | 旧 `/v1/*` 路径 | GET/POST `/v1/events`、`/v1/rpc` | 404；无路径级兼容；未知路径不泄露路由列表 | P6 |
| TC-SEC-016 | wire 结构化 prompt 不读路径 | `session.prompt {text:"![x](/etc/passwd)", content:[inline image/text]}`；`content` 为空但 text 含路径 | `content` 路径不调用 `ui.BuildUserContent`、不读 host 文件；仅内联块进入消息；text 中路径按普通文本；错误不泄露文件存在性 | P2/P4/P6 |
| TC-SEC-017 | 本地路径语法保留 | 进程内 TUI `Submit` 使用 `![...](path)`/`@image:path` | 仍读取本地图片并按原语义附到消息；wire 与本地路径行为严格区分 | P2 |
| TC-SEC-018 | observer token 来源与权限 | 1) 未指定文件启动 → 生成 `http.observer.token` 0600；2) `--http-observer-token-file` 权限 0644/他人所有；3) `--http-token-role observer`；4) `--http-observer-history` | 1) 文件存在 0600 且 observer 调用受限于只读；2) 拒绝启动或拒绝使用该文件；3) 主 token 为 observer 且不能写、不能通过 resume 成为 owner；4) 仅 `session.history` 可读、`session.view` 仍拒；`status` 只打印路径 | P6 |
| TC-SEC-019 | `host.issueToken` 授权交集与防越权 | owner token 与本地 socket 调 `host.issueToken {role, capabilities, sessionIds?, ttlMs?}`；HTTP owner（不含 `history` 串）请求 observer token + `history`；窄调用者请求未持有的能力；另 observer token 尝试签发 owner token / 未授予能力 / 他人会话 | 授予能力 = 请求能力 ∩ 调用者可委托能力（不放大）：HTTP owner 可把 `history` 收窄委托给 observer token（解析后 observer+`history` 可 `session.history`、不可 `session.prompt`），窄调用者不能放大，本地 socket 既有行为不回归；observer 不能签发 owner token（`ERR_FORBIDDEN`）；`sessionIds` 仅限调用者可访问会话（越界 `ERR_FORBIDDEN`、不泄露存在性）；调用者自身带 `sessionIds` 作用域时，新 token 作用域必须是调用者作用域的子集，空/省略 `sessionIds` 一律 `ERR_FORBIDDEN`（不能借签发逃出作用域）；新 token 作为新 principal/lease（不继承调用者 lease）；token 不出现在日志/事件/响应头；本地 socket 控制连接默认可签发 | P7 |
| TC-SEC-020 | `--approve` 与 `--http` 隔离（含接管/hooks 重建/reload/子 agent） | `pigo serve --approve --http ...`（未开 `--http-deny-side-effects`）下 HTTP owner 调 `bash`/`write`；本地 socket 会话调同一工具；另测同时开 `--http-deny-side-effects`；再测本地 `--approve` 创建 → detach → HTTP owner `resume{mode:"owner"}` 接管 → 调 side-effect 工具（并断言 hooks 探针计数为 0，即 project hooks 不再执行）；`--approve` 会话 `session.reload` 后 hooks 仍 trusted；子 agent `inheritHooks` 与父会话 `sessionTrusted` 一致；REPL/headless reload 后 project hooks 仍按持久化信任解析（`HookTrusted=nil` 回退旧行为）；另测 HTTP owner 接管本地 ownerless idle 会话后调 `bash` | HTTP 会话 `Spec.Approve=false`：仍产生 `permission.request`（或 deny-side-effects 下直接拒绝），不静默预授信；HTTP owner 接管本地 `--approve` 会话后 `sessionTrusted` 不恢复、hooks 判定为非 trusted、工具仍询问；本地 socket 保持 `--approve` 免询问；未开 deny 时 HTTP 接管后仍可 `permission.request` 并批准；启动日志/`diag` 出现明确告警 | P6 |

### 10.9 结构化 Prompt（TC-PROMPT）

| 编号 | 用例 | 步骤/输入 | 期望 | 阶段 |
|---|---|---|---|---|
| TC-PROMPT-001 | 技能+结构化内容顺序 | `session.prompt {skills:[...], content:[text,image]}`；另测 `text`+`content` 同时提供、仅 `text`、仅 `content`、两者皆空 | 技能块为独立前置 text 块，content 块按序在后；重放/队列/reload 后顺序不变；`QueuedPrompt.Content` 不丢；`text`+`content` 时 `text` 仅展示不追加；`display` 缺省取 `text`，再缺省取首个文本块摘要；全空 → `INVALID_PARAMS (-32602)` | P2/P3 |
| TC-PROMPT-002 | `SubmitRequest.Content` 直通 | 构造 `agenthost.SubmitRequest{Content: ...}`（绕过 Raw 解析）；修改调用方原切片后检查消息；`Content=[]` 且 `Raw="![x](path)"` | 不调用 `ui.BuildUserContent`；消息内容与 Content 等价（深拷贝、不受后续修改影响）；Content 为空时回退既有 Raw 路径（本地读图）；无 `RawContent` 标志 | P2 |

### 10.10 TUI 与客户端适配（TC-TUI）

| 编号 | 用例 | 步骤/输入 | 期望 | 阶段 |
|---|---|---|---|---|
| TC-TUI-001 | 本地路径零回归 | 既有 TUI 全量测试 | 全部通过；快路径行为不变（除权限收紧记录项） | P2–P7 |
| TC-TUI-002 | 远程事件渲染 | 同一脚本经 socket/HTTP 运行 TUI 适配器 | transcript 与本地一致；附件/工具卡正常 | P7 |
| TC-TUI-003 | 同步 Snapshot | 在 Update/View 中读 `Snapshot()` | 立即返回缓存；不发 RPC；不阻塞 UI goroutine | P7 |
| TC-TUI-004 | 状态缓存更新 | 服务端发 `state.changed`（乱序/旧 Rev） | 只接受新 Rev；旧丢弃；最终状态正确 | P7 |
| TC-TUI-005 | 队列显示 | 运行中提交第二条 | TUI 显示队列项；`queue.update` 后正确；完成后自动执行 | P7 |
| TC-TUI-006 | 重连重建 | 运行中断开 TUI 客户端并重连 | 历史+partial+后续事件正确拼接；不重复/不丢文本 | P7 |
| TC-TUI-007 | 权限弹层 | 未信任目录触发 side-effect 工具 | TUI 弹确认；允许/拒绝/always 行为与本地一致 | P2/P7 |
| TC-TUI-008 | Ask 面板 | question 工具经远程反向请求 | TUI 显示问题、回答、工具收到答案 | P7 |
| TC-TUI-009 | 工具附件 | 远程 attach 工具卡、输入、结束 | 最新视图、输入幂等、关闭信号正确；未知 Kind 显示 Text | P7 |
| TC-TUI-010 | 退出关闭 | TUI 退出 | 发 `session.close`/`client.detach`；host 会话持久化/释放；无泄漏 | P7 |
| TC-TUI-011 | 本地/远程等价 | 同 faux 脚本比较本地与远程事件/文本 | 规范化一致；仅 seq/时间/传输差异 | P7 |
| TC-TUI-012 | 未知事件/Details 容错 | 注入未知事件类型/Details 异构 JSON | TUI 忽略/容错渲染；不崩 | P7 |
| TC-TUI-013 | 远程权限弹层 | 远程未信任目录触发写工具（socket/HTTP） | 弹层显示；允许/拒绝/always 往返；远程 always 仅会话级；owner lease 断线 → 显示拒绝/失败 | P7 |
| TC-TUI-014 | 远程运行中历史恢复 | TUI 在 run 中断线重连（含 `eventsTruncated`） | 先排空/重建 history+partial，忽略 `seq<=replayTo`，再渲染 live；transcript 不重复不缺口 | P7 |
| TC-TUI-015 | observer 只读 UI | observer 连接远程 TUI | 不显示/禁用 prompt/cancel/close/权限/attach；仅渲染状态与事件（history 按能力） | P7 |
| TC-TUI-016 | lease 过期提示 | HTTP 远程 TUI 的 lease 过期 | 自动重新 hello/resume 或可操作提示；不丢当前 transcript；不静默错误 | P7 |
| TC-TUI-017 | 控制通知乱序/丢失 | 注入乱序/丢失 `tool.view`、`state.changed`、`tool.closed` | 按 viewSeq/rev 去重；`tool.closed` 关面板；缺失时以 `tool.end` 文本兜底；不崩 | P7 |

### 10.11 兼容、关停与故障（TC-COMPAT / TC-LIFE）

| 编号 | 用例 | 步骤/输入 | 期望 | 阶段 |
|---|---|---|---|---|
| TC-COMPAT-001 | v1 客户端连 v2 | 发 v1 hello/method | `ERR_VERSION_UNSUPPORTED (1012)` + 可操作提示；socket 随后关闭；不误解析/不执行操作 | P5 |
| TC-COMPAT-002 | v2 客户端连 v1 服务端 | v1 行为 shim 对 hello 返回 `-32602` 且不关连接 | 客户端识别旧 host，提示“host speaks protocol v1; restart pigo serve or upgrade pigo”；不发后续 v2 请求；不半兼容 | P5 |
| TC-COMPAT-003 | v1 测试退役 | 旧 hostserver/hostclient 测试迁移 | 无 v1 专属断言残留；行为变化有 golden/说明 | P5 |
| TC-COMPAT-004 | 状态文件 | 旧 `server.json` 无 http 字段；新写含 http | 旧 reader 兼容；新 reader 处理缺失 | P5/P6 |
| TC-COMPAT-005 | `client.detach` 兼容 | 既有 detach 握手测试迁移；detach 后同连接再次 create/resume | 释放语义保持（ownerless/observer 移除/pending 失败/订阅移除）；新连接可立即 resume；同连接可再次 create/resume（v2 有意变更，测试显式断言）；重复 detach 幂等为空操作 | P5 |
| TC-COMPAT-006 | 升级需重启 | 运行旧 daemon，启动新 client | 明确提示，不静默错误 | P5 |
| TC-COMPAT-007 | v1 REST/JSONL 协议残留 | v1 旧方法/路径（如 `/v1/*`、`permission.decide`、旧 `event` 枚举） | 不存在/`-32601`/404；旧客户端先被 1012 拦在 hello；无半兼容 | P5/P6 |
| TC-COMPAT-008 | README/文档契约 | 文档列出的 flags/token/lease/HTTP 安全/端点 | 与实现一致；`config.toml.example` 如涉及同步 | P7 |
| TC-LIFE-001 | 关停顺序 | 运行中 `host.shutdown`/SIGTERM | 拒新请求→取消→持久化→`server.shutdown`→释放→清理文件；顺序可观察 | P3/P5 |
| TC-LIFE-002 | 关闭期间事件与 `Done` 丢弃 | 关停/关闭中发事件且 `Done` 被丢弃；`CloseResult` 可读 | 事件可丢；持久化/`saveWarning`/最终状态仍通过 `CloseResult` 正确取得；不报假成功 | P2/P3 |
| TC-LIFE-003 | 子 agent job 关闭 | 后台 job 运行中 close | 有界等待；超时记录；不永久挂起；报告不串会话 | P3 |
| TC-LIFE-004 | 跨会话隔离 | 两会话同 cwd/不同 cwd、并发工具/MCP/plugin | 工具集/jobs/记忆/关闭互不串；关闭一个不影响另一个 | P3 |
| TC-LIFE-005 | 持久化失败 | 注入 store 写失败（run-end/close） | `done.saveWarning`/close 错误可见；会话可继续；不损坏旧文件 | P3 |
| TC-LIFE-006 | goroutine panic 隔离 | Provider/hook/manager/hub goroutine panic（测试注入）；工具 panic | 工具由 `agenttool.runTool` 恢复；其他 goroutine recover 后对应 RPC `-32603`/安全断开；host 不崩；不泄露栈 | P5/P6 |
| TC-LIFE-007 | 取消/超时清理 | 并发大量 attach/detach/cancel/close | 无 goroutine/channel 泄漏；pending 表清空；内存有界 | P3–P7 |
| TC-LIFE-008 | 诊断归属 | 多会话并发且 `PIGO_DEBUG=1` | 诊断行带可归属 session 或 host/global；不串会话；不写 stdout 污染机器模式 | P3 |
| TC-LIFE-009 | 跨 principal/lease 隔离 | 两个 token 各多 lease、并发 create/prompt/close/overflow | 会话列表/所有权/事件/权限请求/关闭互不串；各自关闭不影响对方 | P6/P7 |
| TC-LIFE-010 | 关闭/过期中历史可见性 | `closing`/tombstone 期间 `session.history`（含已固定 snapshotId）、`session.resume`、`session.close` 重试、写操作 | `session.history`/`state` 可读（snapshot 分页稳定）；写操作/启动 op → `ERR_CLOSED (1007)`；`session.close` 幂等等待同一结果；最终化完成移出注册表后一般方法 → `ERR_NOT_FOUND (1002)`，`session.resume` 从磁盘恢复为新 epoch，`session.close` 在结果缓存 TTL 内仍幂等返回同一 `WireCloseResult`；不悬挂 | P2/P3 |
| TC-LIFE-011 | Manager ID reservation | 并发 create + close + resume 同时间戳/ID | 无 ID 碰撞/绕过 tombstone；失败回滚无残留；高并发无数据竞争 | P3 |

### 10.12 过程性/手工/可选

| 编号 | 用例 | 内容 | 期望 | 阶段 |
|---|---|---|---|---|
| TC-MANUAL-001 | curl SSE 完整流 | `hello`→`session.create/resume` 得 `subscriptionId`→`curl -N -H "Authorization: Bearer $TOKEN" .../v2/events?subscription=...`→再 POST prompt | 终端先收 `stream.ready` 再实时收到 SSE 文本；无 SDK 可用；文档步骤可复现 | P6 |
| TC-MANUAL-002 | 浏览器 EventSource | ticket 流程 + `new EventSource` | 可接收事件；断线后重新取 ticket；不在 URL 放长期 token | P6/P7 |
| TC-MANUAL-003 | TLS/反代 | 自签/正式证书 + 反代关闭缓冲 | 握手/流式正常；`X-Accel-Buffering` 生效；文档一致 | P6 |
| TC-MANUAL-004 | Windows 手工 | 管道/DACL/owner 校验、`GOOS=windows go vet` | 通过或按仓库惯例 skip 记录 | P5 |

> 覆盖统计：协议/DTO 20，Seq/回放 20，并发/背压 19，会话/所有权 26，权限 35 + Ask 9 = 44，工具 16，socket 14，HTTP 28 + SEC 20 = 48，结构化 Prompt 2，TUI 17，兼容 8 + LIFE 11 = 19，手工 4；共 249 条（实施时可按等价类合并，但**不得删除关键断言**：Seq/回放/截断、subscription 溢出隔离、lease 过期不取消 run、权限 fail-closed 与工具分类穷举/同名不豁免/子 agent/MCP/plugin、HTTP 隔离/原子 replay→live/重连宽限/cwd allowlist/命令白名单、历史运行中分页、跨传输等价、`CloseResult`/关闭顺序）。

---

## 11. 风险与缓解

| 风险 | 影响 | 缓解 |
|---|---|---|
| 统一 `agenthost` 装配/关闭/全局状态，回归面大 | 现有 TUI/长稳/会话持久化回归 | P2/P3 小步 PR；先保留旧 hostserver 路径直到 P5；双路径 golden；`go test -race ./...`；长稳 smoke；`HistorySnapshot` 用 run goroutine 安全点 + 锁内拷贝 |
| 事件 Seq/回放/subscription/lease 实现复杂，可能死锁或泄露 | 断线丢帧、UI 卡死、run 阻塞、多客户端串话 | hub 单 goroutine 独占、锁序固定（不持锁做 I/O）、subscription 独立有界队列（溢出只摘订阅）、manager lease 生命周期测试、宽限/替换/Last-Event-ID 测试、faux provider 端到端 |
| HTTP 安全面（token/URL/Origin/CSRF/TLS/DNS rebinding） | 远程 RCE / 信息泄露 | 默认 loopback + 默认禁用 `/sh`/invoke；安全测试矩阵；TLS 强制；Host/Origin 校验；评审 checklist；README 警告 |
| 在飞 run 保留启动时捕获的旧 hooks tool seams（触发源：owner 释放/lease 过期/`/trust off`/`ClearSessionGrants` 可在运行中发生；owner **接管**仅在 idle；hooks/catalog 新解析在下一 run 生效） | 运行中释放/`/trust off` 后剩余工具调用仍可能执行旧 trusted project hooks | 已知窗口已写入 §3.3/§5.4/TC-PERM-033；状态更新在短 `stateMu`、hooks/catalog 在 `stateMu` 外重建，权限门每次调用实时读取策略，授权/deny 变化即时生效；owner 接管要求 idle，新 owner 不继承；后续如需运行中收敛可在 run 边界重装 seams |
| 权限门改变 TUI 本地行为（未信任目录默认拒绝），且必须与 TUI 弹层同批发布 | 用户操作阻塞/回归 | P2b 同批发布权限门+TUI 确认弹层；明确记录 CHANGELOG；`--approve`/`/trust` 指引；子 agent/MCP/plugin/无 dispatcher 矩阵；未转发 RPC 的进程隔离子 agent fail-closed；golden 覆盖 |
| 两套 transport 语义漂移 | 客户端行为不一致 | 同一消息模型 + 同一 conformance suite + 跨传输等价测试；显式记录 HTTP lease 差异 |
| History/Details 大包或不可序列化、运行中影子历史竞态 | OOM、UI 崩、协议失败、历史缺/重 | 独立 wire DTO + 分页上限；`Details` 降级 `detailsOmitted`；run goroutine 安全点深拷贝+不可变快照；分页测试；测试注入不可序列化值/超限值 |
| 长 RPC 在 HTTP 代理被截断 | compact/reload 超时失败 | op 独立于调用方 ctx；状态/事件可恢复；放宽服务端超时；文档提示反代配置；测试超时重连 |
| 旧 v1 客户端/daemon 混用 | 解析失败/误操作 | v1 hello → 1012 并关闭；v2 client 识别 v1 的 `-32602` 可操作提示；旧 `/v1/*` 404；明确升级需重启文档；不静默半兼容 |
| `Spec`/资源跨会话共享导致串话 | 多会话泄漏/关闭一个影响全体 | 每会话独立 `SpecFactory`；jobs 过滤；资源关闭归属测试；`hostmanager` 所有权单测 |
| `hostapi`/`hostclient` 依赖重新变重 | 轻客户端失效 | import guard 测试；P1 移除 `provider`；`hostremote` 隔离 |
| 工作量/周期大 | 半成品合并 | 严格阶段退出标准；P1/P2/P3 可独立合并但默认不切换流量；P5 完整切流；每阶段评审 |

---

## 12. 评审记录

| 轮次 | 评审模型 / 方式 | 结论 | 阻塞问题与处理 |
|---|---|---|---|
| Kimi R1 | Kimi K3.1（`k3.1-pro`）独立只读子 agent 对抗评审 | FAIL | 阻塞项：B1 运行中无法取得承诺的完整 History（`SessionView` 忙时 `ERR_BUSY`，且 `Partial` 不含已完成 turn）；B2 SSE 自动重连无法原子完成 replay→live；B3 HTTP 所有权与反向请求路由存在多套互斥方案且无活性信号；B4 反向请求关联字段不可实现、重复/迟到响应的 204 与 `ERR_NOT_FOUND` 冲突；B5 wire DTO 与禁止 `any` 冲突；MAJOR：close grace 事实错误（`agenthost` 仅 `/sh`/jobs 2s 有界，run/maintenance 无界）、close 期间 drainer 会丢 `Done`/`saveWarning`、hub 锁内拷贝 ring、权限门未覆盖子 agent/MCP/plugin、回放截断重建不可实现。处理：本 spec 已补 `ViewChanged` + `Host.HistorySnapshot()` + 不可变 history 分页、`includeHistory` 完整重建路径、lease/subscription 原子模型、`requestId` 主键与 204 幂等、独立 `WireMessage`/`WireContent` 与 `Details` 降级、`CloseResult`/`CancelDetailed`、权限门按内建类型身份分类并继承到子 agent/进程隔离子 agent、ring 锁外拷贝与仅摘除溢出订阅等（见 §3.3/§4.4/§4.6/§4.7/§4.9/§5.2/§6.4）。 |
| MiniMax R1 | MiniMax-M4（`minimax`）独立只读子 agent 对抗评审 | FAIL | 4 BLOCKER / 15 MAJOR：B1 HTTP ownership/lease 模型自相矛盾且无 TTL/心跳；B2 权限门不覆盖子 agent 且不覆盖 MCP/plugin；B3 回放截断后的重建路径不可实现（`Partial` 无 turn/tool 结果、`SessionView` 运行中 `ERR_BUSY`）；B4 hub 锁内拷贝 8 MiB ring/溢出关整条连接会阻塞 run 且误杀其他会话；另有 `/v1/*` 与 `/v2/*` 混用、batch 非标准、`ask.timeoutMs:0`、§4.10 缺 `/sh` 列、权限门须在 `if b.dispatcher != nil` 之外安装等。处理：统一 lease 滑动 TTL 模型并写死 `X-Pigo-Lease`/释放语义、subscribe/订阅溢出只摘该会话订阅、`Host.HistorySnapshot()` 与 `ViewChanged`、`ToolExecutorConfig.AuthorizeToolCall` 两段式权限门与子 agent/进程隔离子 agent 继承、每会话资源独占、端点统一 `/v2/*`、batch 仅请求且串行执行等（见 §3.3/§3.5/§4.1/§4.4/§4.10/§5.2/§6.2）。 |
| Kimi R2 | Kimi K3.1（`k3.1-pro`）独立只读子 agent 对抗评审 | FAIL | 无 BLOCKER；MAJOR：R2-M01 SSE 断流宽限期内反向请求语义与 §4.7 冲突（已统一：首开窗口/重连宽限内继续排入控制队列、重连后仅送达一次、超时计时不暂停；强化 TC-ASK-007、新增 TC-PERM-034）；R2-M02 锁外读取的 `Partial` 未规定不可变（已写死 COW 不可变快照；新增 TC-SEQ-019）；MINOR：R2-m01 删除 `session.state` 分页参数误写；R2-m02 observer 存在条件与 resume 矩阵冲突（已改为 owned 会话也可 observer 只读订阅）；R2-m03 socket 认证/方法分派测试冲突（已固定未认证一律 1001、先 hello 再测未知方法）；R2-m04 迟到/伪造反向响应测试残留 `ERR_NOT_FOUND`/`ERR_FORBIDDEN`（已统一 HTTP 204、socket 忽略）。 |
| MiniMax R2 | MiniMax-M4（`minimax`）独立只读子 agent 对抗评审 | FAIL | BLOCKER：B1′ 维护期手动 compact/rebuild 的 `ViewChanged` 触发点遗漏（`Compact` 先发 `Compaction` 帧后改 Messages；`Rebuild` 无帧不更新 history），已补全触发点清单并要求实现调整顺序/补帧（TC-SEQ-020、扩展 TC-SESSION-020/022）；MAJOR：M-01 `pigo serve --approve` 会静默预授信 HTTP 会话绕过远程权限门，已写死 HTTP 会话 `Spec.Approve=false`、`--approve` 仅本地 socket 生效并告警（TC-SEC-020）；MINOR：m-01 Rev 单一计数器与两命名空间澄清（TC-SEQ-011）、m-02 心跳仅成功写出才续租/半开连接不续租（TC-HTTP-027）、m-03 `ERR_NOT_FOUND` 去除无效 requestId（TC-PROTO-017 交叉）、m-04 ticket-only 客户端反向请求 fail-closed/需 P7 cookie（TC-HTTP-028）、m-05 observer 允许 ownerless idle 只读（TC-SESSION-007）、m-06 控制队列上界 64 条/256 KiB 与 `deliveredAt` 只补发未送达（TC-PERM-034）、m-07 `AuthorizeToolCall` 挂载点写死在 `prepareToolCall` 后/附件注册与 `tool.start` 前（TC-PERM-005）、m-08 §3.3 step 5/D7 断线措辞对齐宽限（TC-PERM-008/ASK-004）、m-09 `history.page` 仅在可读历史时宣告（TC-SEC-013）、m-10 TC-SEC-007 owned/ownerless 可见性对齐。 |
| Kimi R3 | Kimi K3.1（`k3.1-pro`）独立只读子 agent 对抗评审 | FAIL | 无 BLOCKER；MAJOR：R3-M01 P4 与 TC-PERM-008/TC-ASK-004 仍残留“断线立即失败”与宽限期排队冲突，已改为区分为 socket EOF/lease 释放立即失败、HTTP SSE 宽限内继续排队（与 TC-PERM-034/ASK-007 交叉验证）。MINOR：无。R2 其余 6 项核实关闭。 |
| MiniMax R3 | MiniMax-M4（`minimax`）独立只读子 agent 对抗评审 | FAIL | 无 BLOCKER；MAJOR：MAJOR-R3-01 §3.3 `RunStarted` 之前发 ViewChanged 与 `turn.go` 实际顺序冲突，已改为在追加用户消息之后、`runtime.StartRun` 之前且 `run.started` 之后，并修正 hub 不变式与 §4.4 去重规则、扩展 TC-SEQ-020；MAJOR-R3-02 §5.4 “HTTP owner 强制 DenySideEffects=true”与 §3.3/§3.4/TC-SEC-020 矛盾，已改为 `DenySideEffects = (服务端 --http-deny-side-effects)`；MAJOR-R3-03 `Spec.Approve` 仍留在 hooks 判定且 HTTP 接管本地 `--approve` 会话可绕过，已写死 `Spec.Approve` 仅作构造期初值、hooks 只读 `sessionTrusted`/持久化、接管清空不复原、P5/P6 删除 `serve.go` 的 `SetSessionTrust(cwd)`，扩展 TC-SEC-020；MINOR：R3-01 续租措辞同步、R3-02 补 SSE 每帧写 deadline 并修正 §5.2 第 6 条、R3-03 TC-SEC-013 拆 lease/principal 级断言、R3-04 控制队列超限拒绝新请求、R3-05 拒绝走 `finalizeToolCallWithoutEnd` 不发 `tool.end`（TC-PERM-005）、R3-06 手动 Compact `NoOp` 仍发 Compaction 帧但不发 ViewChanged（TC-SEQ-020）、R3-07 `reload` 不改历史不发 ViewChanged（TC-SESSION-022）、R3-08 frozen 后不递增 rev 且 §4.2 示例加注。 |
| Kimi R4 | Kimi K3.1（`k3.1-pro`）独立只读子 agent 对抗评审 | FAIL | 无 BLOCKER；MAJOR：R4-M01 §4.7/§6.1/§6.2 仍把 HTTP SSE 短暂断流泛化为“owner 断开/立即失败”，已统一限定为 socket EOF/lease 释放/过期/detach/订阅移除/宽限耗尽，并扩展 TC-SESSION-006 区分三种场景；MINOR：m-01 D13/§3.4 续租措辞同步为“成功写出才续租”；m-02 控制队列超限策略写死为拒绝新请求、保留既有 pending（TC-PERM-034）；m-03 TC-SEC-013 修正为查 `hello`/`GET /v2/host`（`host.status` 无 capabilities）。R1/R2 项核实关闭，结构检查通过（248 唯一 TC）。 |
| MiniMax R4 | MiniMax-M4（`minimax`）独立只读子 agent 对抗评审 | FAIL | 无 BLOCKER；MAJOR：MAJOR-R4-01 `--http-deny-side-effects` 下 HTTP 接管/observer 语义自相矛盾且无重装流程（已改为运行期可切换策略 `Host.SetDenySideEffects(bool)`：随 owner 传输在 owner 取得/释放时切换，免重装、不换 epoch/Seq，observer 不受影响，删除“策略不匹配 ERR_FORBIDDEN”，新增 TC-PERM-035）；MAJOR-R4-02 owner 接管后 hooks 信任失效无实现路径（已写死 `ClearSessionGrants()` 同步重建 hooks（不重发 SessionStart、不换 binding/epoch），reload/子 agent `InheritHooks`/`ProjectTrusted` 改用 host 注入的 `sessionTrusted \|\| 持久化`，扩展 TC-SEC-020/TC-PERM-033）；MINOR：R4-01 §6.1 图断线措辞、R4-02 `host.status` 无 capabilities 而 `GET /v2/host` 为 principal 级（TC-SEC-013 三查）、R4-03 prepare 短路统一 `finalizeToolCallWithoutEnd` 不发孤立 `tool.end`（TC-PERM-031/032）、R4-04 P2/P5/P6 与 §7.3 改动面补齐（hooks/trust/serve.go SetSessionTrust 删除/--approve+--http 告警）、R4-05 ViewChanged 触发措辞改为“历史内容实际改变”并补 reload 断言。 |
| Kimi R5 | Kimi K3.1（`k3.1-pro`）独立只读子 agent 对抗评审 | PASS | 无 BLOCKER/MAJOR；1 MINOR：§12 评审记录对 R3-08 章节引用不准确（frozen/Rev 规范实际在 §3.3 第 4 条与 TC-SEQ-011；已修正记录并确认 §4.2 示例只加注 `history.page`）。R4 的 1 MAJOR + 3 MINOR、MiniMax R3 的 3 MAJOR + 8 MINOR 核实关闭；结构检查通过（当时 248 唯一 TC）。 |
| MiniMax R5 | MiniMax-M4（`minimax`）独立只读子 agent 对抗评审 | FAIL | 无 BLOCKER；MAJOR-R5-01 `--http-deny-side-effects` 在 owner 释放/ownerless 时被设为 false，结合判定 step 4 持久化 `Trusted` 先于 step 5 Approver，可无审批执行 `side_effect`（已改为 ownerless 保持 flag：HTTP owner/ownerless → flag、本地 owner → false，删除“无 owner 因无 Approver 仍 fail-closed”的错误理由；扩展 TC-PERM-021/035 覆盖持久化 Trusted + ownerless 运行中 turn）。MINOR：R5-01 `SetDenySideEffects` 纳入本地白名单（§3.5/§4.3/TC-PROTO-006）；R5-02 在飞 run 保留旧 tool seams 至 run 结束（实现按 run 捕获闭包）；R5-03 `ClearSessionGrants()` 丢弃旧 hooks 的 pending `SessionStart` one-shot；R5-04 P3/P5 补 `ClearSessionGrants()`/`SetDenySideEffects()` 调用点；R5-05 `HookTrusted`/`hooksTrusted` 改为 `*bool`（nil 回退 `run.Trusted`）并列出其余 `ResolveHookSet` 调用方；R5-06 拆分 owner 变化/`/trust off`（重建 hooks）与 `/new`·`/resume`（`wireHooks` 前清授权，`switchSession` 正常重建并重发 SessionStart）。 |
| Kimi R6 | Kimi K3.1（`k3.1-pro`）独立只读子 agent 对抗评审 | PASS | 无 BLOCKER/MAJOR；2 MINOR：R6-01 新增 `Host.SetDenySideEffects` 未纳入本地映射白名单（已纳入 §3.5/§4.3/TC-PROTO-006）；R6-02 P2 历史恢复 seam 仍保留 `ViewChanged` 无条件触发旧表述（已改为仅历史内容实际改变时触发，内容不变 bind/reload 不递增）。MiniMax R4 的 2 MAJOR + 5 MINOR 与 Kimi R5 MINOR 核实关闭；结构检查通过（249 唯一 TC，表格无错位）。 |
| MiniMax R6 | MiniMax-M4（`minimax`）独立只读子 agent 对抗评审 | FAIL | 无 BLOCKER；MAJOR-R6-01 `ClearSessionGrants()` 职责写死“清 `sessionTrusted`”与 `/trust once` “先置位后仅清 `alwaysApproved`”自相矛盾且无参 seam 无法区分（已定为单一无参语义：无条件清 `sessionTrusted`+`alwaysApproved`+重建 hooks/command catalog+丢弃旧 hook one-shot；`/trust once` 改为先 `ClearSessionGrants()` 再置 `sessionTrusted=true` 并重建；`/trust on`/`/trust off` 写入持久化后调用 `ClearSessionGrants()`；TC-PERM-033 按五条路径拆分断言）。MINOR：R6-01 权限门实时读取写死（不随 run 捕获策略，仅 hooks dispatcher 按 run 捕获）；R6-02 `ClearSessionGrants()` 同步重建 command catalog（`ProjectTrusted` 同步，TC-PERM-033 断言 `session.commands`）；R6-03 `/trust on` 纳入重建路径（TC-PERM-033）；R6-04 本地 socket 会话构造期初值 `Spec.DenySideEffects=false` 且 manager 在 `create`/`resume` 返回前完成 `SetDenySideEffects`（TC-PERM-035⓪）；R6-05 TC-PROTO-006 补分隔符；R6-06 §12 轮次编号去歧义（改为 `Kimi Rn`/`MiniMax Rn`）；§11 补在飞 run 旧 seams 已知窗口。 |
| Kimi R7 | Kimi K3.1（`k3.1-pro`）独立只读子 agent 对抗评审 | PASS | 无 BLOCKER/MAJOR；1 MINOR 与 MiniMax R6-01 同源（`/trust once` 清场语义歧义），随 MAJOR-R6-01 统一修复；MiniMax R5 的 1 MAJOR + 6 MINOR 与 Kimi R6 的 2 MINOR 核实关闭；结构检查通过（249 唯一 TC）。 |
| MiniMax R7 | MiniMax-M4（`minimax`）独立只读子 agent 对抗评审 | PASS | 无 BLOCKER/MAJOR；4 MINOR：R7-01 §12 表格被空行截断且 MiniMax R3/R4 行序颠倒（已删空行并按序重排）；R7-02 `/trust once` 清后置未写死原子性（已写死在单一 `stateMu` 临界区完成清空→置位→重建，不得与 owner 释放交错）；R7-03 §5.4 首句改为“flag 开启时注入 true，未开启为 false”；R7-04 P3/P5 改动面补“`create`/`resume` 返回前完成一次 `SetDenySideEffects`（本地 owner → false）”。MiniMax R6 的 1 MAJOR + 6 MINOR 核实关闭；结构检查通过（249 唯一 TC）。 |
| Kimi R8 | Kimi K3.1（`k3.1-pro`）独立只读子 agent 对抗评审 | FAIL | 无 BLOCKER；MAJOR R8-M01 owner 释放时 `SetDenySideEffects(flag)` 与 `ClearSessionGrants()` 先后顺序未写死，本地 running owner 先清授权后设 deny 期间 `deny=false` + 持久化 `Trusted` 可放行（已写死在单一 `stateMu` 临界区先设 deny/清授权，再对外标记 ownerless；§3.3/§3.4/§5.4/P3/P5 同步；TC-PERM-035⑥ 增加本地 running owner + 持久化 Trusted + 屏障断言）；MINOR：R8-m01 TC-PERM-033 的 `trust.json` 断言与 `/trust on\|off` 冲突（已限定 owner 变化/`/trust once`/`/new`/`/resume` 不写，`/trust on\|off` 分别写 `Trusted`/`Untrusted` 且不写共享 session map）。Kimi R7 MINOR 与 MiniMax R6 全部项核实关闭。 |
| MiniMax R8 | MiniMax-M4（`minimax`）独立只读子 agent 对抗评审 | PASS | 无 BLOCKER/MAJOR；7 MINOR：R9-m01 原“同一 stateMu 临界区重建 hooks/catalog”不可实现且与屏障测试冲突（已改为新增内部 `policyMu` 串行化策略转换、锁序 `policyMu → stateMu`，状态在短 `stateMu` 更新、hooks/catalog 必须在释放 `stateMu` 后重建并安装，禁止持 `stateMu` 调用 `wireHooks`/`buildCommandSurface`；权限门不取 `policyMu`，重建期间不阻塞）；R9-m02 TC-PERM-035⑥ 前置态不可达（已写明白盒注入 setup、不得经 `/trust on` 构造，并加负向对照）；R9-m03 P2 未同步 `/trust once` 原子性（已改为同一 `policyMu` 转换内单 `stateMu` 临界区清后置、`stateMu` 外重建，禁止串行调用公共 `ClearSessionGrants()` 后再置位）；R9-m04 §5.2/§3.4 `releaseLease` 清单缺 deny/清授权及顺序（已补“先在 policyMu 下 SetDenySideEffects+ClearSessionGrants 再标 ownerless”，并用扩展 TC-SESSION-006/TC-HTTP-027 断言）；R9-m05 §11 风险行补 owner 释放/lease 过期触发源；R9-m06 §12 记录改为按轮次排序、交叉引用自洽；R9-m07 host 侧 `/trust on\|off` 明确只调用 `SetDecision`、不再调用 `SetSessionTrust`/`ClearSessionTrust`，TC-PERM-033 加 session map 白盒断言。Kimi R8 的 1 MAJOR + 1 MINOR 核实关闭。 |
| Kimi R9 | Kimi K3.1（`k3.1-pro`）独立只读子 agent 对抗评审 | PASS | 无 BLOCKER/MAJOR；2 MINOR：R9-m01 TC-PERM-035⑥ 屏障期间“立即拒绝”与持锁重建冲突（已随 policyMu/off-stateMu 重建方案消解，并明确断言 `stateMu.TryLock()` 成功与不阻塞）；R9-m02 P2 `/trust once` 未同步单一临界区（已同步）。Kimi R8-M01 与 R8-m01、MiniMax R7 的 4 MINOR 核实关闭；结构检查通过（249 唯一 TC）。 |
| Kimi 总验收 | Kimi K3.1 Pro（`k3.1-pro` / `kimi-coding`）独立只读子 agent 总验收 | PASS | 无 BLOCKER/MAJOR；DoD 1–7 通过；实际执行 `go build ./...`、`go vet ./...`、`GOOS=windows go vet ./...`、`gofmt -l internal cmd`、`go test -race -count=1 ./...` 均通过（全量 53 ok，无失败、无 race）。2 个非阻塞 MINOR：① `internal/hostmanager/seq_replay_test.go:6-16` 文件头仍保留过时的“expected to fail”描述（`TestReplayRingStaysWithinItsEventBudget`、`TestResumeHistoryFirstPageUsesTheConfiguredPageBudget` 现均通过）；② `internal/hostclient/events_pipeline_test.go` 与 `overflow_test.go` 有 6 个规格外 `TC-EVT-*` 标签（TC-EVT-001/004/008/009/011/014），干扰 249 条规格 TC 的机械追踪。TC-MANUAL-001/003 未现场执行真实 curl/TLS 反代，TC-MANUAL-004 的 Windows 原生测试按 DoD7 跳过并已文档化，均不构成条件性通过。 |
| MiniMax 总验收 | MiniMax-M4（`minimax`）独立只读子 agent 总验收 | PASS | 无 BLOCKER/MAJOR；DoD 1–7 通过；实际执行 go build/vet/GOOS=windows go vet/gofmt/go test -race -count=1 ./... 均通过（62 包中 53 ok、9 no test files、0 FAIL，约 20s），另以 -race -count=3 覆盖 hostremote/hostmanager/hosthttp/hostserver/hostclient/tui 无 flake，四条等价性测试显式复跑 PASS。5 个非阻塞 MINOR：① `internal/hostapi/schema_test.go:211` 的 `TestGoldenFilesOnDisk` 因 `internal/hostapi/testdata/golden` 不存在而 `t.Skip`（源码内 `goldenExamples()` 语义等价且更强，spec §9.2 的“金样放 testdata/”偏差未记录）；② `internal/hostmanager/issuedtoken.go:238-247` 的 `host.issueToken` 按 principal 的 `Capabilities` 字符串求交、不含角色派生能力（`CanReadHistory()`），HTTP owner 无法把 history 委托给签发的 observer token（方向 fail-closed），建议在 spec/代码注释写死语义；③ `internal/hostremote/events.go:610-640` 的 `selfResyncWindow` 2s 启发式属可接受权衡，建议在 spec §7.2 记录已知窗口；④ `tasks/spec-tui-host-split.md` 第 59/1020 行旧“TUI 缺交互式 trust 确认”缺陷记录未标注已由 P2 修复；⑤ `internal/hostserver/server.go:54-64` 的 `Config.Factory` 与被退役 `hostserver.Factory` 同名（实为 `hostmanager.SpecFactory`），且依赖图未画 `hostserver → hosthttp`（单向、无违规）。Kimi 与 MiniMax 交叉确认的关键不变量均真实存在。 |
| 清理复审 | MiniMax-M4（`minimax`）独立只读子 agent 对抗复审（P7 后非阻塞 MINOR 清理） | PASS | 无 BLOCKER/MAJOR，无剩余非阻塞项。清理并复审 7 项 MINOR（4 轮复审）：① `internal/hostmanager/seq_replay_test.go` 头注释从“expected to fail”改为 P3 回归说明；② `internal/hostclient` 移除 6 个规格外 `TC-EVT-*` 标签（`TC-SEQ-010`/`TC-SEQ-013` 按实际断言标注，其余标为 hostclient 内部补充用例）；③ `internal/hostapi/testdata/golden/` 落盘 122 个 DTO golden，`TestGoldenFilesOnDisk` 不再 skip，校验整文件字节一致 + 信封与 body `DisallowUnknownFields`，`-update` 幂等，spec §9.2/§9.3 同步；④ `host.issueToken` 写死“可委托能力 = principal `Capabilities` ∩ 请求 + owner 角色派生的 `history`（收窄委托给 observer，永不放大）”；对抗复审另发现并修复既有安全缺口：`sessionAccessible` 补调用者自身 `SessionIDs` 作用域门、作用域调用者只能签发子集且空/省略 `sessionIds` 一律 `ERR_FORBIDDEN`（无法借签发逃出作用域），新增 `TestIssueTokenSessionScopeCannotWiden` 8 子测试；⑤ `selfResyncWindow` 2s 已知窗口写入 §7.2、`docs/architecture.md` §6.7 与 `events.go` 注释（措辞准确：不自动重同步，延迟到下一次会话写/re-attach 的 `ERR_FORBIDDEN` 暴露，不静默丢数据）；⑥ `tasks/spec-tui-host-split.md` 三处旧 TUI trust 缺陷记录加“已修复（host 标准接口 P2）”注记（指向 `channelApprover`）；⑦ `hostserver.Config.Factory` 更名 `SpecFactory`，依赖图补 `hostserver → hosthttp`（import 无条件，仅 `--http` 时启动，单向）。顺带修复既有测试等待竞态 flake（`internal/agenthost/g23_wiring_test.go` 与 `g15_autoreload_test.go` 同时等 pump 面与 sequencer 面帧，仅改测试，生产代码零改动）。实际验证：`gofmt -l internal cmd` 空、`go build ./...`/`go vet ./...`/`GOOS=windows go vet ./...` 通过、全量 `go test -race -count=1 ./...` 多次全绿、golden `-update` 幂等。 |
> 修改规则：每轮评审给出 `PASS` 或 `FAIL/CONDITIONAL` + 编号的阻塞问题；作者逐条修改文档/计划并在本节记录处理；只有所有评审模型给出 `PASS`（或所有阻塞项关闭且复审通过）才进入实现阶段 P0 退出。
