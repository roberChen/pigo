# pigo 架构：分层、数据流与 UI / Host 拆分

> 本文描述 pigo 的**现状架构**（第一～五节），以及把它演进为 **UI / Host 拆分**（第六节）的设计与落地方式。文中的路径、类型名与函数名都可以直接在仓库里检索到；新增能力时请同步更新本文。

## 1. 分层总览

```
cmd/pigo                     flag 解析 + dispatch（唯一的进程入口）
  └─ internal/cli/run        run 装配：provider、工具、prompt、hooks、skills、MCP、memory
       ├─ internal/cli/tui        全屏 Bubble Tea UI
       ├─ internal/cli/repl       行式 REPL（手写行编辑器）
       └─ internal/cli/headless   -p / stream-json / 会话恢复 / --subagent-rpc
  └─ internal/cli/hostcmd    pigo serve / pigo attach（UI / Host 拆分的入口）
       ├─ internal/hostserver    常驻 host 守护进程（一个 host 一个进程）
       └─ internal/hostclient    任意 UI 使用的客户端库

internal/runtime              agent loop、prompt 组装、compaction、sub-agent、skills、slash
internal/agentcore            核心类型：消息、content block、事件、AgentTool、AgentContext
internal/agenttool            内置工具 + 注册表/执行器（三阶段执行、JSON-Schema 校验、重试、裁剪）
internal/provider             Provider 接口、OpenAI / Anthropic 线协议、SSE、认证、预设目录
internal/compaction           切点选择、摘要、token 预算
internal/session              append-only JSONL 会话持久化（schema v3，id/parentId 树）
internal/trust                目录信任三态
internal/hooks                用户 shell hooks（9 类事件）
internal/plugin / pkgmgr / pihost   外部插件、pi 生态包安装、内嵌 Node host
internal/memory / dream       SQLite + FTS5 持久记忆、LLM 归纳整理
internal/perf                 热路径阶段耗时/字节数采集（无条件记录，/perf 与 PIGO_PERF 读取）
internal/jsonrpc              子进程 JSON-RPC 2.0（MCP / plugin / process 隔离子 agent）
agent/                        唯一可导入的公开 SDK
```

依赖方向是单向的，箭头只向下：

```
cmd/pigo → internal/cli/{tui,repl,headless,run,hostcmd}
         → internal/hostserver → internal/cli/run → internal/runtime
         → internal/agenttool → internal/provider / internal/compaction
         → internal/agentcore（叶子，依赖极少）
internal/{runtime,cli/tui,cli/repl,cli/perfcmd,session} → internal/perf（叶子）
```

`internal/agentcore` 是最底层：它不认识 provider，也不认识 runtime。任何跨层的“能力”都通过 `agentcore` 的类型（`AgentEvent`、`AgentTool`、`AgentContext`）或函数字段（`BeforeToolCall`、`GetFollowUpMessages`）表达，而不是反向 import。

## 2. 一次 run 的数据流

1. `cmd/pigo` 解析 flag，`resolveConfig` 叠加 `pigorc` 与 `~/.config/pigo/config.toml`（CLI > 文件 > 默认）。
2. `run.SetupEnv` 装配 `Env`：解析 provider、按 cwd 构造内置工具、加载 skills/plugins/MCP/memory、应用 `--allowed-tools`/`--disallowed-tools` 边界、拼出 system prompt（含 `AGENTS.md` 逐层注入）。
3. 驱动方（REPL / TUI / headless / host）把用户消息追加进 `agentcore.AgentContext.Messages`，然后：

```go
stream := runtime.StartRun(ctx, agentCtx, cfg)          // 生产者 goroutine
final, err := runtime.DrainStream(ctx, stream, handler) // 消费者，永远 drain 完
```

4. loop 内层：流式 assistant 消息 → `agenttool.BatchConfig` 三阶段执行工具（registry 校验 → `BeforeToolCall`/trust/hooks → 执行 → `AfterToolCall`）→ 结果追加 → 继续；无工具调用后由 `GetFollowUpMessages` 决定外层是否再跑。
5. 每个事件同时经 `StreamHandler.OnEvent` 分发给 UI、plugin notifier、telemetry、hooks。`DrainStream` 顺带把 ttft、分片间隔、每轮吞吐与消费者耗时记进 `internal/perf`（tui 侧记 Update/View/reflow/bridge 背压，loop 侧记请求组装与上下文估算），`/perf` 只负责把这些数字排版出来。
6. 会话以分支追加方式落盘：`AppendBranch(header, curLeaf, tail)`；压缩后改用 `PersistCompactedContext`。

关键契约：

- **事件是唯一的上行通道**。UI 不轮询 loop 内部状态；`AgentEvent` 已经覆盖 message/turn/tool/compaction/subagent/telemetry。
- **DrainStream 必须排空**，即使写失败也要继续 drain，否则生产者 goroutine 会阻塞（`render.go` 的 no-leak 契约）。
- **诊断只走 `diag.Diagf`**。TUI 会装 `diag.Collector`，机器模式（`-p`、`stream-json`）要保持 stdout/stderr 干净。
- **会话游标**（`curLeaf` + `persisted`）由驱动方持有，loop 只改 `agentCtx.Messages`。

## 3. 三种前端如何复用同一套装配

| 前端 | 入口 | 装配方式 | 输出 |
|---|---|---|---|
| `-p` / `stream-json` | `headless.Run` | `run.SetupEnv` + `runtime.RunHeadless` | stdout 文本或 NDJSON |
| TUI | `tui.Run` | `run.SetupEnv` + `tui.startRun` | alt-screen |
| REPL | `repl.Run` | `run.SetupEnv` + `streamRun` | 行式 |

三者都调用 `run.NewConfig` 构造 `runtime.RunConfig`（provider stream、`GetAPIKey`、`Batch`、follow-up、MCP 刷新），并在每轮把 hooks seam 装到**当轮新建的** cfg 上（`run.InstallSeams`）。

`pigo serve` 是同一套装配的第四个驱动方，但不再直接持有 runner：`hostserver` 只做传输，`hostmanager` 是唯一的业务入口（`spec-host-standard-interface` P3/P5），每个会话由 `agenthost`（单进程内 TUI 使用的同一个会话内核）驱动。`hostmanager` 的生产 `SpecFactory` 经 `run.SetupEnvIn` + `run.InstallDriverHooks` 装配每个会话，因此 `SessionEnd` / `PreCompact` 与其它前端一致。**不要**只取 dispatcher 而丢掉第二个返回值——那会让 host 会话静默少两个 hook 点。

`internal/cli/host.go` 定义 `Host` 接口，让 `/goal`、`/btw`、`/status` 这些控制命令读写会话状态而不依赖 `replDeps` 具体聚合体。

## 4. 并发与会话

- 一个 `AgentContext` 只能被一个 goroutine 驱动；`agent.Session` 明确不并发安全。
- 后台 sub-agent（`mode: "async"`）通过 `runtime.SubAgentJobs` 注册表把结果从 follow-up seam 送回主会话。
- 门控工具在 `BeforeToolCall` 上串联：trust 优先、hooks 其后，`--approve` 不能放宽注册层的工具边界。

## 5. 测试地图

| 关注点 | 入口 |
|---|---|
| loop 全链路 | `internal/runtime/faux_provider_test.go`（脚本化 Provider，真实 `StreamFnFromProvider`） |
| 工具执行器 | `internal/agenttool/*_test.go` |
| 会话持久化/树 | `internal/session/*_test.go` |
| hooks | `internal/hooks/*_test.go`（真实 shell，临时目录） |
| host 协议 | `internal/hostapi/*_test.go`、`internal/hostserver/*_test.go`、`internal/hostclient/*_test.go` |
| 公开 SDK | `agent/*_test.go` |

约定：测试不碰真实用户状态，读 `~/.pigo` 的用例必须 `t.Setenv("PIGO_HOME", t.TempDir())`。

## 6. UI / Host 拆分

### 6.1 目标

- **UI 只负责交互**：TUI、Web UI、IM 机器人都是 host 的客户端，不自己装配 provider / 工具 / 会话。
- **一台主机一个 host 进程**：所有执行都发生在常驻守护进程内，UI 崩溃或断开不影响正在跑的 turn。
- **一个接口**：所有 UI 说同一套 `internal/hostapi` 线协议（v2，受控 JSON-RPC 2.0）。
- **会话隔离**：会话属于创建它的**租约**（lease）；本地 socket 上一条连接就是一个租约。两个 UI 同时 attach 不会互相看到或打断对方的 turn。

### 6.2 传输与握手

传输按平台选择，线协议完全相同；平台差异全部收敛在 `internal/hostpath` 里（`endpoint.go` + `endpoint_posix.go` / `endpoint_windows.go`），`hostserver`、`hostclient`、`hostcmd` 只跟一个不透明的 endpoint 字符串和 `Listen` / `Dial` / `Probe` / `CleanEndpoint` 打交道。

```
POSIX                          Windows
unix socket  server.sock  (0600)  named pipe  \\.\pipe\pigo-<hash>   (owner-only DACL)
token 文件    server.token (0600)  token 文件  server.token (owner-only DACL)
状态文件      server.json         状态文件    server.json  {pid, version, startedAt, socket}
单实例锁      server.lock         单实例锁    server.lock
```

- 一行一个 JSON-RPC 2.0 对象（NDJSON）：请求带 `id` + `method` + `params`，响应按 `id` 关联；事件是 `method:"event"` 的通知（无 `id`），分**有序号事件**（带 `epoch` + `seq`，进入回放环）与**无序号 control 通知**（`state.changed` / `resync.required` / `stream.ready` / `tool.view` / `tool.closed` / `server.shutdown`，不进回放）两类；服务端发起反向请求的 `id` 带 `srv-` 前缀（`permission.request` / `ask.request`）。协议版本是 2：`hello` 协商版本并返回租约 id、能力面与限额；v1 客户端拿 `ERR_VERSION_UNSUPPORTED (1012)` 后被关闭。
- 批量请求只含请求（最多 64 条，`hello` 必须单独发送），按序执行并返回一个数组；未知方法回 `-32601` 且**不**关闭连接；单行上限 `maxFrameBytes`（默认 32 MiB）。
- 连接建立后的第一条消息必须是 `hello`，携带 token；不通过则关闭连接。endpoint 的所有者限制是主防线（POSIX 上是 socket 的 `0600` 位，Windows 上是只含当前用户一条 ACE 的受保护 DACL + 拒绝远程客户端），token 是对“同用户但误连”的显式确认。Windows 上 token 文件本身同样只授权当前用户（`os.Chmod` 在 Windows 只能切换只读位，因此写文件时直接设置受保护 DACL）；客户端 `Dial` 之后还会校验管道的 owner 是当前用户——管道名在全局命名空间里，其他本地用户可以抢先创建同名管道，校验 owner 才能避免把 token 发过去。
- 单实例：`listen` 前先拿状态目录的 OS 建议锁（`hostpath.Lock` → `server.lock`），两个进程同时启动也只会有一个 host；残留的锁文件不带锁，崩溃后下一次启动直接接手。随后仍会 `Probe` 已有 endpoint：能连上说明已有守护进程，直接退出并报告它的 pid。Windows 上监听者尚未进入 `Accept` 时探测会失败（命名管道只在 `Accept` 挂起时可连接），因此第二次 `Listen` 的 “名字被占用” 错误同样映射成“已有 host 在运行”。

两种传输的语义差异都被抽象掉了，但值得记住原因：

| | POSIX | Windows |
|---|---|---|
| endpoint 形态 | 状态目录下的 socket 文件 | `\\.\pipe\` 命名空间里的管道 |
| 名称来源 | 状态目录路径；超过 ~100 字节时回退成临时目录里的哈希名 | 状态目录**绝对路径的哈希**（管道名任何本地用户都能枚举，明文路径会泄露目录布局） |
| 后缀 `server.sock` | 普通情况下就是它 | 没有后缀，也没有文件 |
| 崩溃残留 | socket 文件留下，需要 `Probe` + 删除 | 管道随监听者消失，无残留 |
| 清理 | `Footprint` 含 socket 文件、token、状态、锁与 `.daemon-ready` | `Footprint` 只有 token/状态/锁/ready 文件，`CleanEndpoint` 是 no-op |
| 权限 | socket 文件 `0600` | 管道 DACL `D:P(A;;GA;;;<user SID>)`；token/状态文件同样是仅当前用户的受保护 DACL |
| 客户端校验 | 无（文件权限已隔离） | 连接后校验管道 owner 必须是当前用户，拒绝同名管道冒充 |
| 并发/关闭 | — | 命名管道只在 `Accept` 挂起时可连接；`Serve` 返回前必须等完 shutdown 清理，否则进程退出会留下 token/state 文件 |

命名管道的实现依赖 `github.com/Microsoft/go-winio`；`InputBufferSize` / `OutputBufferSize` 提到 64 KiB，否则一条几 MB 的 resume 结果会退化成大量 4 KiB 往返。Windows 分支不参与 CI（仓库只在 Linux 上跑测试），但 `GOOS=windows go vet ./...` 是必须过的门；在 Windows 上手工运行 `go test ./internal/hostpath ./internal/hostclient ./internal/hostserver ./internal/cli/hostcmd` 也应全绿（`endpoint_windows_test.go` / `file_windows_test.go` 覆盖管道、ACL 与原子写）。

### 6.3 方法（v2）

完整、冻结的方法表见 `internal/hostapi/schema.go`（`MethodTable`，同时是 `GET /v2/schema` 的内容与守卫测试的核对对象）。类型化客户端入口见 `internal/hostclient/methods.go`。主要方法：

| 方法 | 作用 |
|---|---|
| `hello` | 独立的首条请求：协商版本、校验 token、创建或续租一个 lease，返回能力面与限额 |
| `host.status` | pid / 版本 / 会话数（不含能力、token、lease 细节） |
| `host.shutdown` | 优雅退出：先结束所有会话并释放 lease 再回包（`pigo serve stop`） |
| `host.issueEventTicket` | 签发 SSE 一次性 ticket（HTTP，P6） |
| `client.detach` | 释放本 lease 拥有的会话（置无主）、观察、未决反向请求与订阅；**lease 与连接仍有效** |
| `session.detach` | 会话级放手：属主释放或观察者退出 |
| `session.create` | 新建会话；本 lease 成为 owner；可幂等（`clientRequestID`） |
| `session.list` | 列出本 lease 可见的会话：自己拥有/观察的、无主的、以及磁盘上可恢复的摘要 |
| `session.resume` | attach：按 `afterSeq` 做增量回放或完整重建；运行中的无主会话以只读 observer 身份加入 |
| `session.close` | 结束会话并释放（`session.closed` 为终态；磁盘历史保留） |
| `session.state` / `session.view` / `session.history` / `session.commands` / `session.report` | 快照与投影读取：`history` 分页（`limitMessages` / `maxBytes` / `snapshotId`），`commands` 列可见斜杠命令 |
| `session.prompt` | 提交一轮，**立即返回** `started` / `queued` / `awaiting_reload`；运行中的第二次 prompt 排队而不是 busy；`clientPromptID` 幂等 |
| `session.cancel` | 取消当前 run，返回 `{cancelled, running, operation, runId}`；run 以 `done.error = ERR_CANCELLED (1015)` 结束 |
| `session.compact` / `session.rebuild` / `session.reload` | 维护操作；期间与运行中的 `setModel` 互斥（`ERR_BUSY`） |
| `session.setModel` | 切模型/供应商；重解析压缩计划并返回权威预算；turn 中记为 pending |
| `session.setThinking` / `session.setMCP` | 推理级别与 MCP 开关（同样支持 pending） |
| `session.fetchModels` / `session.listModels` / `session.listSkills` / `session.skillDetail` / `session.composePrompt` | 模型与技能查询、提示词模板组装 |
| `session.invoke` | 调用斜杠命令 / 控制操作（owner + `invoke` 能力；HTTP 另需白名单，P6） |
| `permission.request`（反向） | 服务端 → 客户端：非信任目录的副作用工具确认；id 带 `srv-` 前缀 |
| `ask.request`（反向） | 服务端 → 客户端：`question` 工具提问；id 带 `srv-` 前缀 |

`tool.attach` / `tool.input` / `tool.detach` 已进入冻结表，但 `tools.attach` 能力在 P7 才宣告（此前返回 `ERR_UNAVAILABLE`）；`host.issueToken` 同样是 P7 可选方法。

### 6.4 事件

所有事件都是 `method:"event"` 通知（无 `id`），由 `WireEvent.Type` 区分。分两类，**永不混流**：

- **有序号事件**（带 `epoch` + `seq`，`seq` 在 epoch 内从 1 连续递增，跨 turn / 压缩 / 重连都不重置，进入会话回放环）：`run.started`、`text.delta`、`thinking.delta`、`turn.end`、`tool.start`、`tool.end`、`subagent.progress`、`subagent.end`、`compaction.start`、`compaction`、`telemetry`、`done`、`notice`、`queue.update`、`reload.notice`、`session.closed`。
- **无序号 control 通知**（无 `epoch`/`seq`，不进回放，可重复、幂等）：`state.changed`、`resync.required`、`stream.ready`、`tool.view`、`tool.closed`、`server.shutdown`。

`epoch` 在会话重开（或宿主重启后恢复同一持久化会话）时更换，客户端据此走完整重建、不把旧 `Last-Event-ID` 接到新 epoch。回放环与订阅队列都有界（默认 4096 条 / 8 MiB）：慢订阅者只会被摘除该 `(lease, session)` 订阅并收到 `resync.required`，同连接其它会话与正在跑的 run 不受影响；`session.resume` 的 `eventsTruncated` 只在增量回放被淘汰时置位（`afterSeq=0` 的完整重建返回 history 页时仅作诊断）。反向请求（`permission.request` / `ask.request`）不在事件流里，走同一条有序控制流、独立队列。

### 6.5 服务端结构

```
hostserver.Server            —— 传输与鉴权（internal/hostserver）
  ├─ 状态目录 / endpoint（hostpath：socket 或命名管道、token、state、单实例锁）
  ├─ Server.Serve：监听、accept、hello 鉴权、每连接一个 conn
  └─ conn：NDJSON 读循环 + 有序写 goroutine（每请求独立 goroutine）
        │  Hello(principal) / Call(ctx, leaseID, method, params)
        ▼
hostmanager.Manager          —— 唯一的业务入口（internal/hostmanager）
  ├─ Lease：一条连接一个租约（本地 socket 上租约与连接同生命周期）
  ├─ Session：agenthost.Host + SessionHub + ownership（owner / observers）
  ├─ SessionHub：分配 epoch/seq、回放环、不可变 Partial、history 快照、订阅扇出
  ├─ Subscription：每个 (lease, session) 一条有界队列，输出版有序事件与反向请求
  ├─ RequestRouter：permission.request / ask.request 反向请求与应答路由
  └─ SpecFactory ← hostmanager.NewProdFactory（run.SetupEnvIn + agenthost）
                    测试注入脚本化 SpecFactory，无需真实 provider/凭据/网络
```

- **职责分层**：`hostserver` 只做传输（端点、token 鉴权、NDJSON 编解码、有序写、租约释放）；它不 import `agenthost` / `agentcore` / runtime / tools / CLI，也不持有任何会话状态。`hostmanager` 不 import 任何传输（socket / HTTP）或 UI；它只经由 `Host` 调用、调用 `Hello` 与 `Call` 两个入口。`hostclient` 只依赖 `hostapi` + `hostpath` + 标准库，UI 链接它不会把 run 装配拉进来（`internal/hostclient/guard_test.go` 钉住）。
- **并发模型**：锁序固定为 `Manager.mu → Session.mu → hub.mu → Subscription.mu`，`Lease.mu` 是叶子锁；持有锁期间不做 factory 调用、host 调用或可能阻塞在 I/O 上的 channel 操作。每个请求在自己的 goroutine 里跑（读循环永不被长 turn 阻塞，否则 `cancel` / 反向请求应答 / `client.detach` 会死锁）；所有出站消息（响应、事件、反向请求）经同一有界写队列由单个写 goroutine 发送，慢客户端只会丢自己的帧，不会阻塞 manager 的 hub 或其它连接。
- **会话所有权**：会话属于创建它的 lease；`session.list` 只返回本 lease 可见的会话（自己拥有或观察的、无主的、磁盘上可恢复的摘要），他人拥有的会话按 not found 处理以免泄露存在性。owner 断开（EOF 或 `client.detach`）后会话变为无主、**运行中的 turn 不取消**；新租约通过 `session.resume` 以只读 observer 加入（先返回快照 + 有限回放，再按序推新事件；observer 不能 prompt/cancel/应答/close），turn 结束后再 resume 接管为 owner。`attach` 自动完成观察→接管；最后一个观察者离开后按空闲 TTL 回收无主会话。
- **事件序号与回放**：`epoch` + 会话级递增 `seq` 标识事件；回放环与订阅队列有界，溢出只摘除该会话订阅并发 `resync.required`，不影响其它会话或 run。完整重建（`afterSeq=0`）返回分页 history 与不可变 Partial，`eventsTruncated` 只是诊断；增量回放被淘汰才是真的缺口。
- **切模型与维护操作**：`session.setModel` 不重建会话，只替换每轮使用的 model / provider / stream，并**按新模型重新解析压缩计划**（在会话自己的 cwd 里解析，因为策略命令属于那个目录）；工具、memory、MCP、hook 与对话全部保留。turn 运行中切换记为 pending、下一轮生效；维护操作（compact / rebuild / reload / fetchModels 等）期间返回 `ERR_BUSY`。预算（窗口 / 输入预算 / 触发点 / 触发来源）随结果返回，客户端不自行重算。
- **反向请求**：非信任目录的副作用工具确认与 `question` 工具提问都转成反向请求发给会话属主的控制流。无答案（超时、run 取消、连接断开）一律拒绝 / 报错；`always` 只作用于当前会话（存在 agenthost 的会话态里），owner 变化时由 manager 清除；不写入共享信任存储。`--permission-timeout`（默认 60s，负数等到回答或取消）与 `--ask-timeout`（默认 300s，负数不设超时）控制等待上限。`pigo serve --approve` 只通过会话的 `Spec.Approve` 对本地 socket 会话生效。
- **装配与持久化**：每个会话经 `run.SetupEnvIn(cwd, …)` 以自身 cwd 为根装配，所以一个 host 进程可以服务任意目录下的会话；hook 与其它前端是同一套 9 个点（含 `SessionStart` / `UserPromptSubmit` / `SessionEnd` / `PreCompact`）。落盘复用 `internal/session` 的分支追加模型，压缩后改走 `PersistCompactedContext`；宿主重启后 `session.resume` 可以继续。
- **优雅退出**：`host.shutdown` 先让 manager 结束所有会话并释放 lease（等持久化收口），传输再写 `server.shutdown` 通知、切断连接、清理状态目录；`Manager.ShutdownDone()` 是传输等待 manager 收口的信号，避免在 transcript 还没写完时删掉状态目录。
- **会话 ID 预留**：create/resume 在调用 factory 前预留会话 ID 阻止并发写；运行中 close 保留 tombstone，等持久化完成再释放；写盘失败回滚预留。

### 6.6 客户端（`pigo attach`）的并发契约

`attach` 是行式客户端，但它必须同时做多件事：读 stdin、渲染服务端推来的 delta、在 turn **运行中**回答权限问题、处理 `resync.required` 与观察中的 turn 结束。因此协议 v2 的 `session.prompt` 是**立即返回**的，客户端等的是事件流里的 `done`：

- 一个 goroutine 独占 stdin 并把它灌进 channel（`pumpLines`）；主循环是单个 `select`，同时处理五个来源：输入行、权限请求信号、运行中 turn 结束、观察中 turn 结束、resync 请求。单一循环（而不是嵌套的「等 turn 结束」循环）就是权限提问能在 turn 中途到达而不互相饿死的原因。
- `session.prompt` 立即返回 `started` / `queued` / `awaiting_reload`；turn 的输出走有序事件流，结局是 `done`。`turn.start` / `text.delta` 等事件按 `epoch` + `seq` 归属到 run，客户端用 run id 列表做关联。
- `hostclient` 的事件管道有界：有序事件进事件队列（溢出时发 `resync.required` / 触发重订阅，而不是静默丢字），control 通知走独立通道；反向请求处理器在独立 goroutine 上运行，慢渲染回调不会饿死授权。回调 panic 被隔离并计入 `CallbackErrors`。
- 权限问题的答案就是**下一条输入行**（stdin 天然有序，不会与问题竞争）；turn 运行期间键入的行进入本地的 `queued`，既可能是这个问题的答案，也可能是 turn 结束后要执行的下一条命令——不会被丢掉。`ask.request` 在行式客户端上显式以 JSON-RPC 错误应答（失败关闭：不伪造答案）。
- 运行中的会话 resume 后是只读 observer；`done` 之后再次 `session.resume` 接管为 owner（上限 `attachResumeGrace`，失败会报告）。`resync.required` 触发重订阅、绝不重发 prompt；遇到 `ERR_LEASE_EXPIRED` 先 `hello` 续租再重试。
- 权限等待不阻塞 reader：反向请求到达时主循环把问题渲染成 `[y]es / [a]lways / [N]o`；空输入、EOF、断开都是拒绝。`session.closed` 是终态：先让在途 turn 收尾，然后干净退出（历史仍在磁盘上）。
- Ctrl-C 取消当前 turn（空闲时断开连接）；`/exit`、Ctrl-D 在 turn 运行中先取消再断开。stdin 关闭时若还有未回答的权限请求，按拒绝处理（静默绝不放行）。

### 6.7 为什么新开包而不是扩展 jsonrpc

`internal/jsonrpc` 与 `exec.Cmd` 的 stdin/stdout 强绑定，且是 request/response 语义；host 需要的是长连接、多路会话、服务端主动推送事件、独立租约与订阅、可取消的 turn、反向请求。协议形状不同，复用会扭曲两边。

### 6.8 落地范围与后续

已落地（P0–P5）：`internal/hostapi`（v2 线协议：信封、冻结 DTO/方法/事件/错误码/能力/限额/schema）、`internal/hostpath`（状态目录与跨平台 endpoint）、`internal/hostconvert` 与 `internal/hostwire`（agenthost / agentcore ↔ wire DTO 转换）、`internal/hostmanager`（会话注册表、lease、hub/订阅、反向请求路由、幂等表、`SpecFactory` 与生产工厂）、`internal/hostserver`（本地 socket / 命名管道传输）、`internal/hostclient`（v2 客户端）、`internal/cli/hostcmd`（`pigo serve` 前台 / `--daemon` / `stop` / `status`，`pigo attach` 行式客户端，含 `--list` / resume / 观察接管）；`e2e/longstay` 已迁移到 v2。`internal/hostapi/legacy` 与旧的 `hostserver` 全部退役。

测试面：`internal/hostapi/*_test.go`（信封、批量、错误码、schema 与守卫）、`internal/hostpath/*_test.go`（状态目录 / token / 状态文件原子写、单实例锁；`endpoint_posix_test.go` 覆盖 socket 路径长度回退、权限位与陈旧 socket 清理，`endpoint_windows_test.go` 覆盖管道命名、大小写归一、DACL 与「管道无残留」语义）、`internal/hostmanager/*_test.go`（manager 生命周期、所有权、序号/回放、并发、反向请求、安全与守卫，含真实 agenthost 集成与脚本化工厂）、`internal/hostconvert/*_test.go` 与 `internal/hostwire/*_test.go`（转换契约与依赖守卫）、`internal/hostserver/*_test.go`（传输、流式、并发、溢出、生命周期、传输等价与真实 host 端到端，使用脚本化 LLM）、`internal/hostclient/*_test.go`（脚本化对端、批量、事件管道、请求/应答、限额、兼容与生命周期）、`internal/cli/hostcmd/*_test.go`（attach 渲染、turn 中答题、观察与生命周期、真实 host、serve 生命周期与 daemon；`cmd/pigo/serve_attach_e2e_test.go` 覆盖真实进程的 serve/attach 端到端与 SIGTERM 干净退出）。

平台相关用例的原则：只对**传输本身**的用例加平台守卫（POSIX 的 socket 文件 / 权限位、Windows 的管道 DACL），其余用例一律走 endpoint 抽象（`Probe` / `Footprint`），这样两端跑的是同一份契约，而不是各写一套。

后续：TUI 与 host 的解耦已完成单进程内的 `internal/agenthost` 边界（`tasks/spec-tui-host-split.md`）。跨进程按 `tasks/spec-host-standard-interface.md` 分阶段推进，P0–P5 已落地；剩余：

- **P6**：`internal/hosthttp`（HTTP + SSE 传输、ticket、observer/owner token、Host/Origin/TLS 安全、`--http*` 标志）与 `hostclient` 的 HTTP 传输。
- **P7**：工具交互 wire（`tool.attach` / `tool.input` / `tool.detach` 与 `tools.attach` 能力）、`internal/hostremote`、`pigo attach --tui` 远程 TUI、`host.issueToken`、收尾与文档。
