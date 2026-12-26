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
       ├─ internal/hostserver    本地传输（socket / 命名管道）与进程生命周期
       ├─ internal/hosthttp      HTTP + SSE 传输（`--http` 时启用）
       ├─ internal/hostmanager   唯一业务入口（lease / 会话 / 订阅 / 反向请求 / ticket）
       └─ internal/hostclient    任意 UI 使用的客户端库（socket + HTTP 两种传输）
  └─ internal/acp            pigo acp：stdio 上的 ACP v1 server（每会话一个 agenthost.Host）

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
internal/jsonrpc              JSON-RPC 2.0 连接层（MCP / plugin / process 隔离子 agent / ACP stdio）
internal/acp                  ACP v1 服务端：线协议 DTO、会话状态机与 prompt FIFO、权限/提问适配、session/load 回放与生命周期方法（load/resume/list/set_title/delete）
internal/hostapi              v2 线协议契约：信封、DTO、方法/事件表、错误码、能力、限额、schema（只依赖 stdlib）
internal/hostpath             host 的磁盘 footprint：状态目录、endpoint、token、状态文件、单实例锁
internal/hostmanager          host 唯一业务入口：租约、会话、hub/订阅、反向请求、SSE ticket
internal/hosthttp             HTTP + SSE 传输：POST /v2/rpc、GET /v2/events、鉴权与浏览器安全门
internal/hostclient           host 的轻量客户端：socket / HTTP 两种传输（只依赖 hostapi + hostpath + stdlib）
agent/                        唯一可导入的公开 SDK
```

依赖方向是单向的，箭头只向下：

```
cmd/pigo → internal/cli/{tui,repl,headless,run,hostcmd}
         → internal/hostserver → internal/cli/run → internal/runtime
         → internal/agenttool → internal/provider / internal/compaction
         → internal/agentcore（叶子，依赖极少）
cmd/pigo → internal/cli/hostcmd → internal/{hostserver,hosthttp,hostclient,hostmanager}
cmd/pigo → internal/acp → internal/{jsonrpc,agenthost,agentcore,session,mcp,diag}（装配在 cmd/pigo/acpcmd.go 里经 internal/cli/run）
hostserver / hosthttp → hostmanager（hostmanager 不 import 任何传输）
hostserver → hosthttp（import 无条件；仅 `--http` 装配时由 hostserver 启动并管理其生命周期；hosthttp 不 import hostserver，单向）
hostclient → hostapi + hostpath（+ 标准库）
internal/{runtime,cli/tui,cli/repl,cli/perfcmd,session} → internal/perf（叶子）
```

`internal/agentcore` 是最底层：它不认识 provider，也不认识 runtime。任何跨层的“能力”都通过 `agentcore` 的类型（`AgentEvent`、`AgentTool`、`AgentContext`）或函数字段（`BeforeToolCall`、`GetFollowUpMessages`）表达，而不是反向 import。

## 2. 一次 run 的数据流

1. `cmd/pigo` 解析 flag，`resolveConfig` 叠加 `pigorc` 与 `~/.config/pigo/config.toml`（CLI > 文件 > 默认）。
2. `run.SetupEnv` 装配 `Env`：解析 provider、按 cwd 构造内置工具、加载 skills/plugins/MCP/memory、应用 `--allowed-tools`/`--disallowed-tools` 边界、拼出 system prompt（含 `AGENTS.md` 逐层注入）。
3. 驱动方（REPL / TUI / headless / host / ACP）把用户消息追加进 `agentcore.AgentContext.Messages`，然后：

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

## 3. 各前端如何复用同一套装配

| 前端 | 入口 | 装配方式 | 输出 |
|---|---|---|---|
| `-p` / `stream-json` | `headless.Run` | `run.SetupEnv` + `runtime.RunHeadless` | stdout 文本或 NDJSON |
| TUI | `tui.Run` | `run.SetupEnv` + `tui.startRun` | alt-screen |
| REPL | `repl.Run` | `run.SetupEnv` + `streamRun` | 行式 |
| ACP（`pigo acp`） | `acp.Server`（`cmd/pigo/acpcmd.go` 装配） | 每会话 `run.SetupEnvInContext` + `agenthost.NewContext` | stdio ndjson（ACP v1） |

前三者都调用 `run.NewConfig` 构造 `runtime.RunConfig`（provider stream、`GetAPIKey`、`Batch`、follow-up、MCP 刷新），并在每轮把 hooks seam 装到**当轮新建的** cfg 上（`run.InstallSeams`）。

`pigo serve` 是同一套装配的第四个驱动方，但不再直接持有 runner：`hostserver`（本地 socket / 命名管道）与 `hosthttp`（`--http` 时的 HTTP + SSE）只做传输，`hostmanager` 是唯一的业务入口（`spec-host-standard-interface` P3/P5/P6），每个会话由 `agenthost`（单进程内 TUI 使用的同一个会话内核）驱动。`hostmanager` 的生产 `SpecFactory` 经 `run.SetupEnvIn` + `run.InstallDriverHooks` 装配每个会话，因此 `SessionEnd` / `PreCompact` 与其它前端一致。**不要**只取 dispatcher 而丢掉第二个返回值——那会让 host 会话静默少两个 hook 点。

`pigo acp` 是第五个驱动方，形态与 host 最接近：**每个 ACP 会话就是一个 `agenthost.Host`**，由 `internal/acp` 的 `HostFactory` 经 `run.SetupEnvInContext` + `agenthost.NewContext` 装配（与 `hostmanager` 的生产 `SpecFactory` 同一条路径），会话循环、工具、权限门、hooks、MCP、memory、sub-agent 与 JSONL 持久化全部复用，`sessionId` 就是 pigo 的会话 id。差异只在协议面：prompt 并发由适配器自己的 FIFO 队列串行（每次 `Submit` 带 `NoQueue`，不用 host 队列），权限走 `session/request_permission`、`question` 走 `elicitation/create`，事件流按 ACP `session/update` 投影（`spec-acp-osc`）。工作流 A 的 A1 与 A2 方法均已实现：`initialize` / `authenticate` / `session/new` / `session/load` / `session/resume` / `session/list` / `session/set_title` / `session/delete` / `session/close` / `session/prompt` / `session/set_mode` / `session/set_config_option`（外加 `session/cancel` 与 `$/cancel_request` 通知）——`session/load` 在回合前回放持久化历史（活跃会话走 emit gate 不丢帧），`session/resume` 不回放并校验客户端 MCP 的规范化快照；`session/options`、`session/fork`、`session/set_model`、`fs/*`、`terminal/*` 返回 `-32601`（A3 与基线外）。`internal/acp` 的 `replay.go` / `session_lifecycle.go` / `mcpsnapshot.go` 承载回放、生命周期方法与 MCP 快照，回放期间与 `session.go` 的 emit gate 配合。

`internal/cli/host.go` 定义 `Host` 接口，让 `/goal`、`/btw`、`/status` 这些控制命令读写会话状态而不依赖 `replDeps` 具体聚合体。

## 4. 并发与会话

- 一个 `AgentContext` 只能被一个 goroutine 驱动；`agent.Session` 明确不并发安全。
- 后台 sub-agent（`mode: "async"`）通过 `runtime.SubAgentJobs` 注册表把结果从 follow-up seam 送回主会话。
- 门控工具在 `BeforeToolCall` 上串联：trust 优先、hooks 其后，`--approve` 不能放宽注册层的工具边界。

### 4.1 子 Agent 可观测性：状态抽屉、按需转录与实例 spool

子 agent 的展示分成两层，各自有独立的数据通路与生命周期（规格：`tasks/spec-tui-subagent-display.md`）：

```
(1) 状态抽屉（只含运行中；点击常驻状态栏的 ◈ N 项展开）
   runtime subAgentDigest ──► SubAgentProgressEvent ──► TUI subagentPanel（metadata 行）
        │                         + SubAgentsSnapshot ──► 状态抽屉（点击常驻状态栏的 ◈ N 项展开）
        │
        │  (2) 按需完整转录（打开预览/全屏时；Pin=true, WatchID 会话级稳定）
        ▼
   SubAgentJobs.Transcript(ctx,id,q) ◄── agenthost.SubAgentTranscriptHost（可选接口，不在 Host 36 方法内）
        │                                        ▲
        │ 本地直连（ctx 可中止读）                │ hostremote（RPC：有界 Known/cursor/pageBytes/watchId/pin/pinSeq/release）
        ▼                                        │
   digest/spool ◄─ 不可变 pinned 快照（仅元数据+spoolRef）── page ──► hostmanager op ──► session.subagentTranscript
        │                                        │
        └─ 增量合并 blocks（append/replace） ──► TUI subagentInspector + viewStore（RAM 8 MiB + 临时文件 32 MiB）
                                                 ├► 预览抽屉（前 previewContentRows 行）
                                                 └► 全屏查看器（blockRowSource 分段/分节 + lineWindow ≤3×viewport+2）
```

- **状态抽屉**沿用现有的轻量 metadata 进度（`SubAgentProgressEvent` / `SubAgentsSnapshot`），每帧刷新成本与子 agent 数量成正比，不搬运正文；有运行中子 agent 时常驻底部状态栏保留并新增可点击的 `◈ N` 项，点击后在状态栏上方展开（或收起）子 agent 状态抽屉；抽屉未打开时不占屏幕行，最后一个子 agent 结束后自动关闭且状态栏逐字节恢复。
- **完整转录只在预览/全屏打开时按需拉取**：`session.subagentTranscript` 是 v2 只读方法，不进事件流、不占回放环；授权与 `session.history` 相同（owner 或持显式 `history` 能力的 observer），不新增 capability 字符串。请求带 `rev` + `instance` + 有界 `Known`（≤16 块版本）做 delta，或带不可变快照 `cursor` 分页；任何需要多页的响应都升级为 pinned 全量快照（`Resync=true`），客户端用 pending 累积、只接受匹配游标与身份的续页，收齐末页才提交。每页预算按最终返回 snapshot 的精确 JSON 字节测量（`pageBytes` 夹在 `[64 KiB, min(1 MiB, maxFrameBytes-512, maxHistoryPageBytes)]`），hostmanager 再用 64 字节占位 id 检查真实 `hostapi.Response` 整帧加换行 ≤ `maxFrameBytes`。
- **实例 spool 与内存预算**：`subAgentDigest`（`internal/runtime/subagent_digest.go`）在事件路径上维护每个 live 子 agent 的完整块，不读 `childCtx.Messages`（避免与子 loop 并发）；每实例驻留上限 `min(32 MiB, 128 MiB/n)`，超出的**已落定**块整块写入会话 spool 并释放内存、可完整读回；活跃块实时预览单块 ≤ 2 MiB 并置 `LiveCapped`，落定事件（`MessageEnd`/`ToolExecutionEnd`）以权威完整内容替换并清除该标志。spool 每会话配额 256 MiB（`SubAgentTranscriptSpoolQuota`），其中 64 MiB 保留给 retired 冻结与分页快照（`SpoolReserve`）；配额按当前占用计，记录删除即扣减；spool 归属实例，`Release` 只清该 `watchId` 的 pin 与快照、绝不删除 spool。`SubAgentJobs` 保留最近结束子 agent 的最终快照（有界 4 项 / 60s / 16 MiB），pin 按 `watchId` 归属（60s，最多 8 个活跃查看者，满则拒绝 newcomer 且不驱逐既有）。
- **TUI 侧存储与渲染**：`viewStore`（`internal/cli/tui/viewstore.go`）给每个被查看目标硬上界 8 MiB RAM + 32 MiB 临时文件溢出（单块上限 8 MiB，超限诚实置本地 `omitted`），同一时刻全局至多 1 个分页 pending store，view LRU 4，合计磁盘 ≤ 160 MiB（`viewsMaxDisk`）并在提交/LRU 时强制淘汰；`rowsource`（`internal/cli/tui/rowsource.go`）把每块映射为有界 `blockRowSource`（小块缓存 ≤2048 行/块、每 view ≤8192 行；大块按 16 KiB 源字节切在 wrap 行边界分段；Markdown/toolCard 按围栏安全边界分节，全屏 `lineWindow` 只留 ≤ `3×viewport+2` 行），异步索引命令只收不可变字符串头别名与纯值请求、只返回计数。投影/事件/视图/上下文的权限与顺序契约不变：TUI 只读投影，`viewStore` 与行缓存由 tea 主 goroutine 独占，命令绝不并发访问。

## 5. 测试地图

| 关注点 | 入口 |
|---|---|
| loop 全链路 | `internal/runtime/faux_provider_test.go`（脚本化 Provider，真实 `StreamFnFromProvider`） |
| 工具执行器 | `internal/agenttool/*_test.go` |
| 会话持久化/树 | `internal/session/*_test.go` |
| hooks | `internal/hooks/*_test.go`（真实 shell，临时目录） |
| host 协议 | `internal/hostapi/*_test.go`、`internal/hostserver/*_test.go`、`internal/hostmanager/*_test.go`、`internal/hosthttp/*_test.go`、`internal/hostclient/*_test.go` |
| ACP server | `internal/acp/*_test.go`（协议契约、会话状态机、权限/提问、历史回放与 emit gate、加载/恢复/列表/标题/删除、MCP 快照、elicitation 边界）、`cmd/pigo/acpcmd_test.go`（参数面与退出码） |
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

**HTTP + SSE（`--http`，默认关闭，§5.2）**

第二条传输与本地 socket 说的是同一套 JSON-RPC 2.0 消息，只是换了承载：`POST /v2/rpc` 收单请求、批量或对反向请求的纯响应（纯响应一律 `204`），`GET /v2/events?subscription=<id>` 用 Server-Sent Events 推同一份事件流。它由 `internal/hosthttp` 实现，`hostserver.Listen` 在本机 endpoint 绑好之后才启动它（失败就把整份 footprint 一起清掉），并把内核实际绑定的地址写进 `server.json` 的 `http:{addr, scheme, tls}` 块（`internal/hostpath` 拥有该文件与两个 HTTP token 的路径：`http.token` / `http.observer.token`）。默认关闭、默认只绑 loopback：非 loopback 必须**同时**给 `--http-allow-remote` 与 TLS（`--http-tls-cert`/`--http-tls-key`），明文远程在 `hosthttp.New` 就被拒绝。

- **认证**：每个请求带 `Authorization: Bearer <token>`；token 只留 SHA-256 摘要，比较是常数时间的，值不进日志、错误信息、`host.status`、`/v2/host` 或 `hello`。owner token 在 `http.token`，observer token 在 `http.observer.token`（都 `0600` / Windows 仅当前用户 DACL，写入前校验权限，不合格直接启动失败）；`--http-token-file` / `--http-observer-token-file` 读既有文件，**且清理状态目录时只删 host 自己生成的 token 文件，不删操作员指定的那两个——即使它们就放在状态目录里**（`hostpath.RemoveAllExcept`）；`--http-token-role observer` 把主 token 降为只读，`--http-observer-history` 只额外给 `session.history`（`session.view` 仍 owner-only）。**不同 token = 不同 principal；同一个 token 下不同 lease 仍是不同客户端**（principal 身份就是 token 摘要）。
- **lease 是 TTL 的**：`hello` 创建或续租（`X-Pigo-Lease` 头优先于 `params.leaseId`），滑动 TTL 默认 60s（`--lease-ttl`）。任何合法 RPC、ticket 签发、SSE 打开，以及**成功写出的** SSE 心跳/事件都会续租；写不出去（每帧 15s 写超时）就是断流——不续租，订阅进入重连宽限（`--reconnect-grace`，默认 30s）；被拒绝的 `Last-Event-ID` 续传在发完 `resync.required` 后同样进入宽限，客户端不回来就按宽限移除订阅。`session.*` 缺有效 lease 回 `ERR_LEASE_EXPIRED (1018)`（HTTP 200 + error 对象，不是 401）；`host.status` 与 `/v2/host` 不需要 lease；`client.detach` 提前释放（lease 仍有效）。
- **订阅与 ticket**：`session.create` / `session.resume` 返回 `subscriptionId`，订阅从 attach 那一刻起缓冲 live 事件，SSE 打开前不丢（首开窗口 `--sub-ttl`，默认 30s，过期即移除 → 之后打开回 `410`）。浏览器 `EventSource` 不能设 header，所以先经已认证 POST + lease 调 `host.issueEventTicket` 取短时 ticket（默认 10m，上限 `--event-ticket-ttl`；绑定 `(lease, session, subscription, role)`，可重复使用到过期或订阅移除，**不能**用于 `/v2/rpc`，不写日志），再 `GET /v2/events?subscription=…&ticket=…`。已建立的流不因 ticket 过期而断；只持 ticket 的客户端答不了反向请求，permission 当场 fail-closed 拒绝、ask 报错。Bearer 流必须带 `X-Pigo-Lease` 且等于订阅的 owner lease——同一个 token 下另一个 lease 也是不同客户端，会被 `403` 拒绝（`AuthorizeStream(principal, leaseID, subscriptionID)` 实现同一套 401/403/410 判定）。状态码：无效/过期凭据 `401`；凭据有效但 scope 不对（含未知订阅，不泄露存在性）`403`；订阅被移除 / 首开窗口过期 / 宽限耗尽 `410`。
- **SSE 帧**：只有有序号事件带 `id: <epoch>:<seq>`；控制通知（`stream.ready` / `resync.required` / `server.shutdown` 等）与反向请求都不带 `id:`；不发 `event:` 字段，流以 `retry: 2000` 开头，每 15s 一条 `: ping` 保活。重连带 `Last-Event-ID`：epoch 一致且 seq 在窗口内则从 `seq+1` 续传，否则发 `stream.ready{eventsTruncated:true}` + `resync.required` 后关闭。同一订阅只允许一条活跃流（新连接接管，旧流收 `resync.required`）。
- **浏览器安全门**（在鉴权与解析之前）：`Host` 必须匹配实际监听的地址与端口（loopback 监听接受 localhost / 127.x / ::1 别名），否则 `403`；绑通配地址（`0.0.0.0` / `::`，只在 `--http-allow-remote` + TLS 下允许）时没有单一主机名可钉，接受任意 Host 名但端口必须等于监听端口；`Origin: null` 拒绝；同源放行且**不发** CORS 头；跨源只有精确命中 `--http-cors-origins` 才放行并回 `Access-Control-Allow-Origin` + `Vary: Origin`；`OPTIONS` 预检只在同源/允许时 `204`，**只有命中允许列表的跨源预检才带 CORS 能力头**（`Access-Control-Allow-Methods` / `-Headers`），否则 `405`/`403`。`/healthz` 无认证、不受这些检查影响，只回 `ok`；`/v1/*` 与未知路径一律 `404`。
- **能力、cwd 与代理策略都在 `hostmanager`**（不在传输层）：owner 的 `invoke`/`shell` 只有 `--http-invoke-allow` 非空（`/sh` 还要再开 `--http-allow-shell`）才授予，`/trust` 永不可达；`--http-allowed-cwds` 为空时只允许 host 启动目录（`EvalSymlinks` 后比较，create/resume/list 全都校验）；`--http-deny-side-effects` 让 HTTP 会话与无主会话只放行 `read_only`；`--approve` 只给本地 socket 会话，`hostcmd` 在它与 `--http` 同时出现时打警告。
- **限额**：请求体/帧 32 MiB、批量 64；每 lease 并发 SSE ≤4、每 principal ≤16；每 principal 并发 `/v2/rpc` ≤64；每 principal 100 RPC/s（突发 200）→ `429` + `Retry-After`（body 是 `ERR_BUSY`）。HTTP server 的 `WriteTimeout` 是 0（长 RPC 不能被切），SSE 每帧用自己的 15s 写 deadline。

两种传输的语义差异（唯一允许的差异，也是跨传输等价测试的白名单）：

| 维度 | socket / 命名管道 | HTTP + SSE |
|---|---|---|
| 鉴权时机 | 连接首条 `hello` 带 token，失败即关连接 | 每个请求独立 Bearer，失败回 `401` |
| lease 生命周期 | 连接存活即 lease 存活；EOF 立即释放 | `hello` 创建，`X-Pigo-Lease` 续租，滑动 TTL 默认 60s；`client.detach` 提前释放 |
| 事件通道 | 连接本身；`session.resume` 返回 replay + live | 连接无关；`session.resume` 返回 `subscriptionId`，`GET /v2/events` 排空 |
| 反向请求响应 | 连接上写一行 JSON-RPC response | 独立 `POST /v2/rpc`（Bearer + `X-Pigo-Lease`），回 `204` |
| 崩溃恢复 | 连接断开即 ownerless | 最多等到 lease TTL（默认 60s）+ 单帧写超时 + 宽限 |

除此之外所有业务语义（状态机、事件与 seq/回放、权限、角色、幂等、关闭）完全一致。

### 6.3 方法（v2）

完整、冻结的方法表见 `internal/hostapi/schema.go`（`MethodTable`，同时是 `GET /v2/schema` 的内容与守卫测试的核对对象）。类型化客户端入口见 `internal/hostclient/methods.go`。主要方法：

| 方法 | 作用 |
|---|---|
| `hello` | 独立的首条请求：协商版本、校验 token、创建或续租一个 lease，返回能力面与限额 |
| `host.status` | pid / 版本 / 会话数（不含能力、token、lease 细节） |
| `host.shutdown` | 优雅退出：先结束所有会话并释放 lease 再回包（`pigo serve stop`） |
| `host.issueEventTicket` | 签发短时 SSE ticket（HTTP）：绑定 `(lease, session, subscription, role)`，过期或订阅被移除前可重复使用，**不能**用于 `/v2/rpc`，不写日志 |
| `host.issueToken` | 动态签发 token（可选，P7）：仅 owner token 或本地 socket 控制连接；返回的 token 是新 principal + 新 lease，能力 = 请求能力 ∩ 调用者已授予能力，角色不得越权，`sessionIds` 只能覆盖调用者可访问的会话，不写日志/事件 |
| `tool.attach` / `tool.input` / `tool.detach` | 工具交互 wire（P7，owner + `tools.attach`；`tool.view` / `tool.closed` 走无序号控制通知，`viewSeq` conflating，`inputSeq` 幂等） |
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
| `session.invoke` | 调用斜杠命令 / 控制操作（owner + `invoke` 能力；HTTP 上还需 `--http-invoke-allow` 首 token 白名单，`/sh` 再要 `--http-allow-shell`，`/trust` 永不可达） |
| `session.subagentTranscript` | 可选能力（`agenthost.SubAgentTranscriptHost`，不在 `Host` 的 36 方法里；不新增 capability 字符串，权限同 `session.history`）：按需拉取子 agent 完整转录（delta / 不可变分页 / 最终快照、pin 与 Release） |
| `permission.request`（反向） | 服务端 → 客户端：非信任目录的副作用工具确认；id 带 `srv-` 前缀 |
| `ask.request`（反向） | 服务端 → 客户端：`question` 工具提问；id 带 `srv-` 前缀 |

`host.issueEventTicket` 已随 P6 落地（HTTP 传输的 SSE ticket）；`host.issueToken` 与 `tool.attach` / `tool.input` / `tool.detach` 已随 P7 落地（`tools.attach` 能力只授予 owner，observer token 拿不到，所以观察者永远打不开工具面板）。

### 6.4 事件

所有事件都是 `method:"event"` 通知（无 `id`），由 `WireEvent.Type` 区分。分两类，**永不混流**：

- **有序号事件**（带 `epoch` + `seq`，`seq` 在 epoch 内从 1 连续递增，跨 turn / 压缩 / 重连都不重置，进入会话回放环）：`run.started`、`text.delta`、`thinking.delta`、`turn.end`、`tool.start`、`tool.end`、`subagent.progress`、`subagent.end`、`compaction.start`、`compaction.progress`、`compaction`、`telemetry`、`done`、`notice`、`queue.update`、`reload.notice`、`session.closed`。
- **无序号 control 通知**（无 `epoch`/`seq`，不进回放，可重复、幂等）：`state.changed`、`resync.required`、`stream.ready`、`tool.view`、`tool.closed`、`server.shutdown`。

`epoch` 在会话重开（或宿主重启后恢复同一持久化会话）时更换，客户端据此走完整重建、不把旧 `Last-Event-ID` 接到新 epoch。回放环与订阅队列都有界（默认 4096 条 / 8 MiB）：慢订阅者只会被摘除该 `(lease, session)` 订阅并收到 `resync.required`，同连接其它会话与正在跑的 run 不受影响；`session.resume` 的 `eventsTruncated` 只在增量回放被淘汰时置位（`afterSeq=0` 的完整重建返回 history 页时仅作诊断）。反向请求（`permission.request` / `ask.request`）不在事件流里，走同一条有序控制流、独立队列。

### 6.5 服务端结构

```
hostserver.Server            —— 本地传输与进程生命周期（internal/hostserver）
  ├─ 状态目录 / endpoint（hostpath：socket 或命名管道、server.token、server.json、单实例锁）
  ├─ Server.Serve：监听、accept、hello 鉴权、每连接一个 conn
  ├─ conn：NDJSON 读循环 + 有序写 goroutine（每请求独立 goroutine）
  └─ hosthttp.Server（--http 时启用的第二个传输，自己绑监听）

hosthttp.Server              —— HTTP + SSE 传输（internal/hosthttp）
  ├─ 鉴权：Bearer token（只存 SHA-256 摘要，常数时间比较）→ principal；角色与能力面
  ├─ 端点：POST /v2/rpc、GET /v2/events、GET /v2/host、GET /v2/schema、GET /healthz
  ├─ 浏览器安全门：Host 匹配、Origin、CORS 允许表、预检 OPTIONS（都跑在鉴权与解析之前）
  ├─ SSE：PeekStream/CommitStream 的 replay→live 排空、Last-Event-ID 重连、ticket 校验、每帧 15s 写 deadline
  ├─ 续租：打开流与成功写出的帧才 TouchLease；写失败即断流（不续租，进入重连宽限）
  ├─ 限额：每 principal 并发 RPC 门、令牌桶限流、每 lease / 每 principal SSE 计数
  └─ 生命周期：TLS 监听；注册 manager 关停钩子，关停时有界优雅关闭

  ── hostserver 与 hosthttp 都是薄传输，都只调 manager ──
  Hello(principal) / CallFor(ctx, principal, leaseID, method, params) /
  AuthorizeStream / ValidateEventTicket / TouchLease / ResolveResponse
        │
        ▼
hostmanager.Manager          —— 唯一的业务入口（internal/hostmanager）
  ├─ Lease：本地 socket 上一条连接一个租约（与连接同生命周期）；HTTP 上是 TTL 滑动租约
  ├─ Session：agenthost.Host + SessionHub + ownership（owner / observers）
  ├─ SessionHub：分配 epoch/seq、回放环、不可变 Partial、history 快照、订阅扇出
  ├─ Subscription：每个 (lease, session) 一条有界队列，输出版有序事件与反向请求
  ├─ RequestRouter：permission.request / ask.request 反向请求与应答路由
  ├─ eventTicketStore：SSE ticket 与已移除订阅的墓碑（401 / 403 / 410 三段判定）
  └─ SpecFactory ← hostmanager.NewProdFactory（run.SetupEnvIn + agenthost）
                    测试注入脚本化 SpecFactory，无需真实 provider/凭据/网络
```

- **职责分层**：`hostserver` 只做本地传输（端点、token 鉴权、NDJSON 编解码、有序写、租约释放）；`hosthttp` 只做 HTTP + SSE 传输（Bearer 鉴权、ticket 校验、Host/Origin/CORS、SSE 帧与重连、续租、限额、TLS、关停排空）——两者都不 import `agenthost` / `agentcore` / runtime / tools / CLI，也不持有任何会话状态。`hostmanager` 不 import 任何传输（socket / HTTP）或 UI；它只经由 `Host` 调用、调用 `Hello` 与 `CallFor` 等入口（`internal/hostmanager/guard_test.go` 的 `TestManagerDoesNotReachIntoATransport` 把 `hostserver`/`hosthttp`/`hostremote`/`hostclient`/`cli/tui` 都列进禁止名单，含传递闭包）。`hostclient` 只依赖 `hostapi` + `hostpath` + 标准库，UI 链接它不会把 run 装配拉进来（`internal/hostclient/guard_test.go` 钉住）。`hostserver` 的层映射守卫（`internal/hostserver/transport_test.go` 的 `TestTransportImportsStayWithinTheLayerMap`）已允许 `internal/hosthttp`，与 `hostapi` / `hostmanager` / `hostpath` / `diag` 并列；`hosthttp` 自身只 import 标准库 + `hostapi` + `hostmanager` + `hostpath` + `diag`（Windows 的 `token_windows.go` 另加 `golang.org/x/sys/windows` 读 DACL）。
- **HTTP 传输与关停顺序**：`hostserver.Listen` 先绑本地 endpoint、写 `server.token`，再 `hosthttp.New` + `Start`（失败就把整份 footprint 清干净），最后才写 `server.json`——因为 `http` 块要记内核实际绑定的地址。HTTP 侧把自己注册成 manager 的关停钩子：`host.shutdown` / 信号进来时先停止 accept（`onShutdown` 只关 listener，故意不关已接受的连接），等 manager 把所有 `server.shutdown` / `session.closed` 帧发完并释放完 lease（`ShutdownDone()`），再用 `ShutdownGrace`（5s）有界地优雅关闭，超时才强制 `Close`。`hostserver.cleanup` 在删文件之前先 `s.http.Wait()`：SSE 流是远程客户端收到关停帧的唯一通道，而 host 生成的 `http.token` / `http.observer.token` 也在要删的 footprint 里（`hostpath.Footprint` 与 `RemoveAll` 都包含这两个文件；`--http-token-file` / `--http-observer-token-file` 指定的外部文件经 `RemoveAllExcept` 保留）。
- **并发模型**：锁序固定为 `Manager.mu → Session.mu → hub.mu → Subscription.mu`，`Lease.mu` 是叶子锁；持有锁期间不做 factory 调用、host 调用或可能阻塞在 I/O 上的 channel 操作。每个请求在自己的 goroutine 里跑（读循环永不被长 turn 阻塞，否则 `cancel` / 反向请求应答 / `client.detach` 会死锁）；所有出站消息（响应、事件、反向请求）经同一有界写队列由单个写 goroutine 发送，慢客户端只会丢自己的帧，不会阻塞 manager 的 hub 或其它连接。
- **会话所有权**：会话属于创建它的 lease；`session.list` 只返回本 lease 可见的会话（自己拥有或观察的、无主的、磁盘上可恢复的摘要），他人拥有的会话按 not found 处理以免泄露存在性。owner 断开（EOF 或 `client.detach`）后会话变为无主、**运行中的 turn 不取消**；新租约通过 `session.resume` 以只读 observer 加入（先返回快照 + 有限回放，再按序推新事件；observer 不能 prompt/cancel/应答/close），turn 结束后再 resume 接管为 owner。`attach` 自动完成观察→接管；最后一个观察者离开后按空闲 TTL 回收无主会话。
- **事件序号与回放**：`epoch` + 会话级递增 `seq` 标识事件；回放环与订阅队列有界，溢出只摘除该会话订阅并发 `resync.required`，不影响其它会话或 run。完整重建（`afterSeq=0`）返回分页 history 与不可变 Partial，`eventsTruncated` 只是诊断；增量回放被淘汰才是真的缺口。
- **切模型与维护操作**：`session.setModel` 不重建会话，只替换每轮使用的 model / provider / stream，并**按新模型重新解析压缩计划**（在会话自己的 cwd 里解析，因为策略命令属于那个目录）；工具、memory、MCP、hook 与对话全部保留。turn 运行中切换记为 pending、下一轮生效；维护操作（compact / rebuild / reload / fetchModels 等）期间返回 `ERR_BUSY`。预算（窗口 / 输入预算 / 触发点 / 触发来源）随结果返回，客户端不自行重算。
- **反向请求**：非信任目录的副作用工具确认与 `question` 工具提问都转成反向请求发给会话属主的控制流。无答案（超时、run 取消、连接断开）一律拒绝 / 报错；`always` 只作用于当前会话（存在 agenthost 的会话态里），owner 变化时由 manager 清除；不写入共享信任存储。`--permission-timeout`（默认 60s，负数等到回答或取消）与 `--ask-timeout`（默认 300s，负数不设超时）控制等待上限。`pigo serve --approve` 只通过会话的 `Spec.Approve` 对本地 socket 会话生效。
- **装配与持久化**：每个会话经 `run.SetupEnvIn(cwd, …)` 以自身 cwd 为根装配，所以一个 host 进程可以服务任意目录下的会话；hook 与其它前端是同一套 9 个点（含 `SessionStart` / `UserPromptSubmit` / `SessionEnd` / `PreCompact`）。落盘复用 `internal/session` 的分支追加模型，压缩后改走 `PersistCompactedContext`；宿主重启后 `session.resume` 可以继续。
- **优雅退出**：`host.shutdown` 先让 manager 结束所有会话并释放 lease（等持久化收口），传输再写 `server.shutdown` 通知、切断连接、清理状态目录；`Manager.ShutdownDone()` 是传输等待 manager 收口的信号，避免在 transcript 还没写完时删掉状态目录。HTTP 侧同一套顺序：`server.shutdown` / `session.closed` 经 SSE 流带给远程客户端，随后是 manager 关停钩子触发的有界优雅关闭（5s），最后才删 `http.token` / `http.observer.token`。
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

**两种传输在同一个客户端 API 后面**：`hostclient` 的 `Options.Transport` 选 socket（默认，连接绑定租约与事件）或 HTTP（`TransportHTTP`）。HTTP 侧的差异全部收在 `internal/hostclient/http.go` 与 `http_sse.go` 里：每个请求都是一个带 Bearer 的 `POST /v2/rpc`，租约 id 走 `X-Pigo-Lease`；反向请求的应答是一个独立的 POST（纯响应 → `204`）；事件走 `Subscribe`（`GET /v2/events?subscription=<id>`，按 `subscriptionId` 每会话一条流，Bearer 流总带 `X-Pigo-Lease`——socket 则直接把事件推在连接上；`server.json` 里的通配绑定地址 `0.0.0.0`/`::` 在拨号前归一到 loopback `127.0.0.1`/`::1`），断流在宽限内带 `Last-Event-ID` 自动重连，`resync.required` 是终态信号；一个后台续租器在 TTL 到期前重新 `hello`，使空闲客户端不掉租约。HTTP 的 `401`/`403`/`404`/`405`/`413`/`415`/`429`/`503` 是传输层拒绝（`*ErrHTTPStatus`，带能对上的 `hostapi` 哨兵），JSON-RPC 应用错误仍是 `200` + error 对象，所以调用方看到的错误类型与 socket 一致。

`pigo attach --http`（不带值读 `server.json` 的 `http` 块，`--http http://host:port` 用显式 URL）+ `--token-file`（默认 `<dir>/http.token`，可指向 `http.observer.token` 做只读观察）就走这条路径：`session.create` / `session.resume` 之后立刻 `Subscribe`，`resync.required` 转成重新 `session.resume`（绝不重发 prompt），`replaced` 通知是本连接自己替换订阅引起的、直接忽略，连续多次致命流错误有上限（`maxSubFatalResyncs`）以免打转。行式界面、权限提问与 `--list` 在两种传输上行为一致；远程 TUI（`pigo attach --tui`）走同一条路径，见 §6.7。

### 6.7 远程 TUI（`pigo attach --tui`）

同一个 TUI、同一个 host 契约，中间只多一个适配器。`internal/hostremote.Host` 把一个已经 `hello` 过的 `hostclient.Client` 实现成 `agenthost.Host`：投影（`Snapshot` / `Commands` / `Skills` / `SessionView` / `HistorySnapshot`）读本地缓存，写操作走 RPC，事件流由 pump goroutine 喂进 `Events()`，`ask.request` / `permission.request` 反向请求交给构造时传入的 `Prompter` / `Approver`，`tool.attach` / `tool.input` / `tool.detach` 走附件通道，完整重建时把一个权威快照（已提交历史 + 未完成那一轮的尾巴）放进 `Rebuilds()`，并在事件流里按序插入一个 `RebuildReady` 帧来定位这次重置。入口在 `cmd/pigo/attachtui.go`：`hostclient.Connect`（连接参数与行式客户端同源，`hostcmd.ClientOptions`）→ `hostremote.Open`（决定 `session.create` 还是 `session.resume`，拿到角色、历史与第一条订阅）→ `tui.RunWithHost`（与 `tui.Run` 共用同一条 `runWithHost` 尾巴：diag collector、Bubble Tea 程序、`Close` 宽限、resume 提示）。本地与远程因此共用一份模型与一套面板，差异全部收在适配器里。

两条路径对 TUI 是**可选能力**，不是核心契约的一部分：`historyRebuildHost`（`Rebuilds() <-chan agenthost.RebuildSnapshot`，resync.go）与 `readOnlyHost`（`ReadOnly() bool`，readonly.go）。本地 `agenthost` 与所有测试用宿主都不实现它们、也从不发 `RebuildReady` 帧，所以本地 TUI 的行为一个字节都没变，重建与只读这两件事只有远程才发生。

子 agent 完整转录查询是第三条可选能力：`agenthost.SubAgentTranscriptHost`（不嵌入 `Host`，不改 36 方法冻结面），本地 `*agentHost` 与 `hostremote.Host` 都实现它；`hostremote` 用显式 `sessionId` 经 `hostclient.SubAgentTranscript` 调用 `session.subagentTranscript`，并把 wire 错误按专用 `mapTranscriptError` 分类（`ERR_NOT_FOUND` 按 `data.reason` 区分 `subagent_not_found` / `transcript_cursor_expired`；`ERR_PAYLOAD_TOO_LARGE`、本地 preflight 与 `context` 取消/超时各自映射，不并入 `ERR_NO_SUCH_CALL`）。缺失该能力的旧宿主由 TUI 一次性探测并缓存 `unsupported`，显示固定降级提示，状态抽屉照常显示。

- **重建即重置**：远程事件流会用完回放窗口，`resync.required` 或溢出之后 `hostremote` 重新 `session.resume`；游标作废（换 epoch / 回放被截断 / 适配器自己的队列或缓冲丢了帧，此时游标已越过那一帧、增量回放补不回来）时它要权威历史，并把**一个**快照（`agenthost.RebuildSnapshot`：已提交的 `History` + 未完成那一轮的 `Tail`，后者的正文/思考是累计值、工具是当前状态）放进 `Rebuilds()`，同时在有序事件流里插一个 `agenthost.RebuildReady` 帧。界面在事件流里走到该帧时按 `Generation` 取出对应快照，一次性把对话区替换成「历史 + 尾巴」（系统横幅与只读提示一并补上，卡片索引、上下文计费、状态栏计数重新播种）：帧之前的任何事件都被替换覆盖、不会叠加重发，帧之后的事件都落在这份状态上继续——旧设计里「事件通道 + `Rebuilds()` 两个独立读者」的竞态因此被消掉，历史与未完成轮次不重复、不丢失；未完成轮次的流式文本/思考重建为同一个 stream cursor，下一条 live delta 继续往里追加（不会开出第二个 assistant 块），历史里已有的工具卡不会被快照尾巴再插一张。适配器把 `Tail` 收进「已经给过前端什么」的记录，后续 live delta 因此只发增量。只有增量重建（游标仍有效、回放覆盖）才继续按差值合成 partial——那条路径事件仍按序走同一个通道，不需要重置。投递闸门（gate）任一时刻只有一个拥有者：attach / 切换会话，或者一次重建（无论由后台 resync 循环还是由前台 lease 恢复直接调用——`rebuild()` 自己持锁并在第一次网络调用之前关闸）。闸门关闭期间到达的有序帧全部进有界 `pending` 缓冲、绝不直接投递；闸门重开时（重建提交之后或 attach 落定游标之后）按同一条排序规则重放过缓冲——游标内的是重复、连续的照常投递、缺口或换 epoch 触发下一轮 resync，缓冲里的帧不会被静默丢弃，所以 live 帧既不会越过快照让游标回滚，`RebuildReady` 栅栏也一定落在所有重建后帧之前。重建单飞：重建期间到来的请求记成恰好一轮后续（`resyncAgain`），循环在成功一轮后立即执行下一轮（不计入失败三次的预算、也不退避），直接重建则在收尾时把它提升为新的 resync 循环；attach 期间到来的请求同样延后，由 `applyAttach` 开闸后调度。`pending` 缓冲溢出丢帧时既置 `forceHistory` 也排下一轮强制历史重建（`resyncAgain`），否则被丢掉的尾巴（尤其是 `Done`）永远不会被补回。丢帧标记（`forceHistory`）只在权威历史真正提交、快照发布的那一刻才被消费：重建中途失败（resume / subscribe / history 分页出错）保持置位，重试仍请求历史；重建期间又丢了帧会让代数递增，旧快照的清零被跳过、留到下一轮重建再请求历史——丢掉的帧不会因一次失败的重试或并发的再次丢帧而被永久漏掉。快照的尾巴按 live 流的块序还原（思考在正文之前），流式 token 估计在铺尾巴前归零，不会把旧前缀重复计入。快照同时是运行状态的权威：没有活动尾巴（`Tail` 为 nil 或 `RunID` 为空）说明宿主在该点没有在飞 run，界面若还在显示一轮运行就按一次干净的 `Done` 收尾——释放卡住的答题/权限面板（答题回当前答案、权限拒绝）、清掉 `running` 并停住 spinner，但不编造错误行（帧丢失可能恰好吞掉了那轮的 `Done`）；快照之后才开始的 run 以栅栏后的 `RunStarted` 帧重新武装。会话切换与在飞重建互斥且有代际保护：`sessionGen` 在建立会话时递增，重建在每一处写入前复核会话代际与会话 id，被切换取代时以 `errRebuildSuperseded` 干净退出（不写新会话的缓存/游标/快照/栅栏）；循环所有权令牌 `loopGen` 孤立旧循环，失败收尾用 `resyncReqGen` 区分并保留重建期间新到的请求（提升为一轮全新预算的循环）；闸门拥有者显式区分 attach / 重建 / 死闸门，循环耗尽三次预算后闸门保持关闭并只上报一次 `could not resynchronize`，新的溢出或 `resync.required` 触发会复活一轮新循环，且提升与复活都在同一 `seqMu` 持有内关闸、无开闸窗口；`applyAttach` 订阅失败时把会话交给同一协调器治愈（Open 的失败不治愈，随后关闭）。已知窗口：适配器在自身 attach 后 2s（`selfResyncWindow`）内忽略 `replaced`/`detached` 的 `resync.required`（避免自喂食重建循环）；若这 2s 内真被他人抢占，2s 窗口内不自动重同步，最坏情况是延迟到下一次会话写/重新 attach 时才被 `ERR_FORBIDDEN` 暴露（不会静默丢数据；不声称 renew 会报错、不声称自动重同步）。
- **只读观察者**：`session.resume` 在 auto 模式下对观察者 token（或已被别人拥有的会话）会回 `ERR_FORBIDDEN`，适配器于是退回 `mode=observer` 重试一次（有 `history` 能力才要历史），并把 host 授予的角色记下来供 `ReadOnly()` 使用。界面据此在顶部写明只读、本地拒绝提交（不送去 host 撞 `ERR_FORBIDDEN`，也不回显一条没人回答的用户消息）、Esc 直接退出而不是取消别人的轮次；`Close` 时观察者的 `session.close` 同样会被拒，适配器改为 `session.detach`——只读观察者的退出绝不会关掉属主的会话。观察者的重建也用 `mode=observer`，否则它自己的 resync 会撞上同一条 `ERR_FORBIDDEN`。

### 6.8 为什么新开包而不是扩展 jsonrpc

`internal/jsonrpc` 与 `exec.Cmd` 的 stdin/stdout 强绑定，且是 request/response 语义；host 需要的是长连接、多路会话、服务端主动推送事件、独立租约与订阅、可取消的 turn、反向请求。协议形状不同，复用会扭曲两边。

### 6.9 落地范围与后续

已落地（P0–P7 全部）：`internal/hostapi`（v2 线协议：信封、冻结 DTO/方法/事件/错误码/能力/限额/schema）、`internal/hostpath`（状态目录与跨平台 endpoint；P6 起还拥有 `http.token` / `http.observer.token` 两个 HTTP token 路径与 `server.json` 的 `http` 块）、`internal/hostconvert` 与 `internal/hostwire`（agenthost / agentcore ↔ wire DTO 转换）、`internal/hostmanager`（会话注册表、lease、hub/订阅、反向请求路由、幂等表、`SpecFactory` 与生产工厂；P6 起另有 SSE ticket 表、已移除订阅的墓碑、HTTP principal 的能力面与 cwd / 命令 / deny-side-effects 策略；P7 增加工具附件 broker、动态 token 注册表 `host.issueToken` 与 `tools.attach` 能力）、`internal/hostserver`（本地 socket / 命名管道传输，并在 `--http` 时挂上 HTTP 传输）、**`internal/hosthttp`**（HTTP + SSE 传输：Bearer 鉴权与 owner/observer token、`POST /v2/rpc`、`GET /v2/events`、`/v2/host`、`/v2/schema`、`/healthz`、Host/Origin/CORS 安全门、ticket 校验、SSE replay→live 与 `Last-Event-ID` 重连、限额、TLS、关停排空）、`internal/hostclient`（v2 客户端；P6 起同一个 API 后面有 socket 与 HTTP 两种传输；P7 增加 `IssueToken` / `ToolAttach` / `ToolInput` / `ToolDetach` 等封装）、`internal/cli/hostcmd` 与 `cmd/pigo`（`pigo serve` 前台 / `--daemon` / `stop` / `status`，`--http*` 与超时/宽限类标志，`--approve`+`--http` 与 `--http-allow-remote` 的启动告警，`serve status` 的 `, http <scheme>://<addr>`；`pigo attach` 行式客户端，含 `--list` / resume / 观察接管 / `--http [URL]` / `--token-file` / `--tui`）；**`internal/hostremote`**（把 `hostclient` 适配成 `agenthost.Host`：投影缓存、事件 pump、反向请求、附件通道、权威历史 `Rebuilds()`、角色 `ReadOnly()`、观察者 resume 回退与 detach 化关闭、重建/订阅重连）与**远程 TUI**（`pigo attach --tui`：`tui.RunWithHost` + 共享的 `OperatorChannels` + `RebuildReady` 驱动的重建快照替换 + 只读门，见 §6.7）；`e2e/longstay` 已迁移到 v2。`internal/hostapi/legacy` 与旧的 `hostserver` 全部退役。

测试面：`internal/hostapi/*_test.go`（信封、批量、错误码、schema 与守卫）、`internal/hostpath/*_test.go`（状态目录 / token / 状态文件原子写、单实例锁、`http_paths_test.go` 的两个 HTTP token 路径与 `http` 状态块；`endpoint_posix_test.go` 覆盖 socket 路径长度回退、权限位与陈旧 socket 清理，`endpoint_windows_test.go` 覆盖管道命名、大小写归一、DACL 与「管道无残留」语义）、`internal/hostmanager/*_test.go`（manager 生命周期、所有权、序号/回放、并发、反向请求、安全与守卫，含真实 agenthost 集成与脚本化工厂；P6 增加 `stream_test.go` 的订阅 peek/commit 无丢失与接管、`Last-Event-ID` 回放与墓碑，以及 `http_binding_test.go` 的 ticket 签发/绑定/夹取/撤销矩阵、`AuthorizeStream` 的 scope-vs-gone 判定、lease 门与能力面，`guard_test.go` 把 `hosthttp` 列入 hostmanager 的禁止 import）、`internal/hostconvert/*_test.go` 与 `internal/hostwire/*_test.go`（转换契约与依赖守卫）、`internal/hosthttp/*_test.go`（`server_test.go` 的配置校验 / token 解析与权限 / Host 门 / Origin+CORS / `/healthz` / `/v2/host` / `/v2/schema` / 关停排空，`rpc_test.go` 的请求体与 Content-Type 闸、hello 契约、批量与纯响应，`events_test.go` 的 SSE 帧与重连，`subscription_flow_test.go` 的首开窗口 / 接管 / ticket-EventSource 流程，`lease_lifecycle_test.go` 的 TTL 到期与半开写超时，`limits_test.go` 的限流与并发，`reverse_test.go` 的反向请求与 ticket-only fail-closed，`security_matrix_test.go` 的 observer 角色矩阵 / cwd 白名单 / 不泄露 token，`longrpc_panic_test.go` 的长 RPC 与 panic 隔离，`tls_test.go` 的 HTTPS 启动）、`internal/hostserver/*_test.go`（传输、流式、并发、溢出、生命周期、传输等价与真实 host 端到端，使用脚本化 LLM；P6 增加 `http_wiring_test.go` 的默认关闭 / 随机端口与状态块 / 明文远程拒绝 / 关停删 token 文件 / 策略透传，`http_policy_test.go` 的 `--approve` 仅本地与接管清授权）、`internal/hostclient/*_test.go`（脚本化对端、批量、事件管道、请求/应答、限额、兼容与生命周期；P6 增加 `http_transport_test.go`、`http_sse_test.go`、`http_e2e_test.go` 与 `http_testhost_test.go`）、`internal/cli/hostcmd/*_test.go`（attach 渲染、turn 中答题、观察与生命周期、真实 host、serve 生命周期与 daemon；P6 增加 `http_test.go` 的 HTTP attach / token 文件 / observer 矩阵 / serve `--http` 进程内端到端；`cmd/pigo/serve_attach_e2e_test.go` 覆盖真实进程的 serve/attach 端到端与 SIGTERM 干净退出，`cmd/pigo/hostcmd_http_flags_test.go` 钉住 `--http*` 标志面；P7 增加 `attach_remote_tui_test.go` 对真实 host 的观察者/属主 attach 与 detach 化关闭）。远程 TUI 的界面侧用例在 `internal/cli/tui`：`resync_test.go`（重建重置、活动尾巴保留、提交过的卡片不重复、读取链续挂、本地宿主不挂读取链）、`readonly_test.go`（只读提示、本地拒绝提交、Esc 退出、重建后提示仍在）、`channels_test.go`（`OperatorChannels` 两端接上面板）、`attachtui_test.go`（`--tui` 用法与终端门、`hostremote` 满足 TUI 的两个可选能力契约）。

§9.4 的跨传输一致性套件落在 `internal/hostserver`：`equivalence_test.go` 比对「进程内 agenthost 直调 vs socket」，`equivalence_http_test.go`（`TestHTTPWireStreamMatchesDirectAndSocketStreams`）把它扩到第三条路径「manager + HTTP JSON-RPC + SSE」并逐条比对事件序列、`text.delta` 拼接、`thinking.delta`、工具 start/end、`done` 错误与模型请求体；`contract_parity_test.go`（`TestSocketAndHTTPContractParity`）让 socket 与 HTTP 两个客户端对同一个真实 host 跑同一套 RPC 场景，比对 snapshot、history 分页、`session.report` 文本、错误码、`session.close` 形状与落盘 transcript。白名单差异只有 §9.4 列出的那些（lease 生命周期、事件通道、绝对 seq/epoch、订阅 id、ticket/首开窗口、`transport` 字段）。

平台相关用例的原则：只对**传输本身**的用例加平台守卫（POSIX 的 socket 文件 / 权限位、Windows 的管道 DACL），其余用例一律走 endpoint 抽象（`Probe` / `Footprint`），这样两端跑的是同一份契约，而不是各写一套。

后续：TUI 与 host 的解耦已完成单进程内的 `internal/agenthost` 边界（`tasks/spec-tui-host-split.md`）。跨进程按 `tasks/spec-host-standard-interface.md` 分阶段推进，P0–P7 全部落地；剩余：

- **收尾**：`-p --server`（headless 复用常驻 host）尚未提供；可选 WebSocket binding 属独立 PR，不阻塞 v2 发布。
