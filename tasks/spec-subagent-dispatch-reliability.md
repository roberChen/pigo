# Sub-agent 派发可靠性、终态交付与日志可观测性方案（v6）

> 状态：设计稿 v6（已按首轮 F1–F13、v2 B1–B9、v3 R1–R9、v4 V1–V3、v5 W1–W2 修订；待复审）
> 范围：`runtime` sub-agent 派发/执行/交付、`agenttool` 重试与结果语义、`agenthost`/`repl`/`tui`/ACP/remote host 空闲投递、`log/slog` 日志与查询工具。
> 约束：不改变既有 ACP/host 公共 wire schema；保持现有 sub-agent session、任务输出、工具边界与信任语义；所有测试 hermetic，不写真实 `$PIGO_HOME`。

## 1. 问题与根因

用户现象：`/jobs` 与状态栏都没有正在运行的 sub-agent，但前台 `task`（sync）仍在等待；其中一种场景是 `task` toolcall 触发了重试，也有其他场景。要求：触发 subagent 的 toolcall 禁止任何重试；subagent 无论正常结束、异常中断或失败都必须能返回主 agent（主 agent 等待、对话中、空闲）；失败必须带足够详细信息；用标准库 `log/slog` 记录并可让 agent 查询运行日志与会话 log。

根因：

1. `agenttool.runToolWithRetry` 对所有工具统一重试 transient error；`runtime.SubAgentTool.Execute` 返回 error 后会再次派发同一 toolcall，造成重复 child、状态覆盖与结果丢失。
2. `/jobs` 只遍历 `SubAgentJobs.List()`（仅 async job）；sync run 从不进入 `jobs` map。状态栏 `LiveSnapshot` 依赖 `watchChild`，但它在信号量等待、打开子 session、构建 RunConfig 之后才调用；process isolation 完全不注册 live/job。因此排队/启动/process 等待/重试期间前台 `task` 在等待但 UI 为空。
3. 终态交付丢失路径：`deliverCompleted` 对 `runCtx.Err()!=nil` 的 job 直接标 delivered 并跳过；`FollowUpMessages` 只在主 run 的 follow-up seam 被调用，空闲无驱动；sync child 与父 ctx 绑定，父取消/子失败时只剩 generic tool error；`TaskOutputTool` 对失败 job 返回裸 Go error 丢结构细节；process RPC 错误丢失 `SubAgentRunResult` 中的 child session/partial；`spec.Timeout` 未在 process 模式应用。
4. 现有只有 `internal/diag` stderr 诊断，无结构化运行日志与查询工具。

## 2. 冻结的设计决策

- **重试禁止**：`SubAgentTool`（通用 `task` 与命名 agent tool）与 `TaskOutputTool` 永不重试；`ToolRetryPolicy` + 终态 `IsError` 结果双保险。
- **唯一权威 run 记录**：sync/async/process 共用 `SubAgentJobs` 中同一个 `subAgentRun`；`/jobs`、`LiveSnapshot`、状态栏、`task_output`、outcome inbox 都从它投影，禁止第二份会覆盖的 live/job 状态。
- **唯一 outcome ID 与多 outcome**：`OutcomeID = "out-" + 32 位 crypto/rand hex`；消息/结果/批次使用复数 `OutcomeIDs []string`，每 outcome 独立 lease/token；`ToolCallID/JobID` 仅为查找属性。
- **Durable commit**：outcome 先写 durable pending，reserve→append→父 session durable persist 成功后移入 delivered；无 durable session 在 append 后内存 commit 并标 `Durable=false`；恢复时扫描完整 session JSONL（含压缩前历史）的 OutcomeIDs 去重。
- **每 run 固定源会话存储**：`subAgentRun` 在派发时捕获不可变 `OriginSessionID/OriginStateBase/OutcomeStore`；共享 registry 持有 per-session store 映射；`/new`/`/resume` 只写/投递各自源会话。
- **投递事务**：sync tool result、steering、follow-up、idle auto-run、REPL synthetic run、task_output 全部按 outcome reserve lease → append → driver durable persist → commit；abort/panic 前 release；ack 用不可被 afterToolCall 覆盖的 `OutcomeIDs`，不依赖 `Details`；sync/task_output 结果返回前先 acquire lease 并记 out-of-band ledger。
- **空闲策略（用户已确认）**：本地 TUI/REPL `AutoIdle`；remote TUI 仅在 owner 已连接且服务端显式 opt-in 时启用（`Spec.OwnerAttached`/`OwnerWake`，detach 仅取消 auto-run）；**ACP 因 `session/prompt` 协议限制始终 `Deferred`，下一次 prompt run 安全边界投递**（明确文档例外）；ownerless 永不自动运行。
- **进程隔离 RPC v2**：内部 `subagent/run` 返回结构化终态（含失败）；应用 `spec.Timeout`；父侧捕获有界脱敏 stderr/退出/信号/RPC code；child 只写 `tentative` 崩溃保险，父按冻结优先级合并后写权威 pending；`--subagent-rpc` 不默认 Configure 日志，按请求显式 LogDir/LogLevel 建 per-request context logger。
- **日志**：`log/slog` JSON，每进程独立目录/shard；每进程只清理自己的目录；死 owner 用新 `internal/processlock` 非阻塞 TryLock+heartbeat 回收；默认 discard，显式 Configure 才落盘；记录上限 64 KiB；context logger 支持并发测试。
- **工具**：`log_read`/`session_log` 只读、绑定当前 session 血缘；`session_log` 真正有界流式扫描（超大行不整行分配）且聚合扫描预算、只在完整行边界输出；`log_read` 单一 JSON envelope 与聚合预算；公共 ACP/host wire 无变更。

## 3. 详细设计

### 3.1 禁止 subagent 派发 toolcall 重试

新增 `agentcore.ToolRetryPolicy { Retryable() bool }`。

- `agenttool.runToolWithRetry`：解析 `MaxToolRetries` 后，若工具实现 `ToolRetryPolicy` 且 `Retryable()==false`，强制 `retryCap=0`；其他工具保持原策略。
- `*runtime.SubAgentTool`、`*runtime.TaskOutputTool` 实现 `Retryable() bool { return false }`。
- `AgentToolResult` 增加 `IsError bool`、`OutcomeIDs []string`（internal additive）；`runTool` 在 `Execute` 返回 nil error 时采用 `result.IsError`，executor 在 `AfterToolCall` 之后把 `OutcomeIDs` 复制到 `ToolResultMessage.OutcomeIDs`（hook 不能覆盖该字段）。
- 运行期终态失败：`SubAgentTool`/`TaskOutputTool` 返回 `AgentToolResult{Content: 详细文本, Details: outcome, IsError: true, OutcomeIDs: outcomeIDs}, nil`；executor 不重试、不换成 generic error、不丢结构化信息。早期参数/模式/配置校验错误仍返回清晰 Go error（同样受非重试保护）。

### 3.2 单一权威 active run / job / live 生命周期

`SubAgentJobs` 使用统一 `subAgentRun`：

```go
type subAgentRun struct {
    RunID           string   // sync: parent tool_call_id；async: job id（显示/兼容）
    OutcomeID       string
    Agent, Description, Mode, Isolation, State, Activity string
    StartedAt, FinishedAt time.Time
    OriginSessionID string   // 派发时父会话；不可变
    OriginStateBase string
    ScopeKind       string   // "session" | "ephemeral"
    ScopeToken      string   // session: 稳定 per-session token；ephemeral: 私有随机 token
    OwnerScope      any
    RunMarker       *subAgentRunMarker
    ChildSessionID  string
    Digest          *subAgentDigest // nil-safe
}
```

- `beginRun(info)` 生成 `RunID`/`OutcomeID`（async 同时分配唯一 `job-N`；OutcomeID 全局唯一）并返回 `runHandle`；`Finish(outcome)` 用 `sync.Once` 幂等完成：构造 outcome → 持久化到源会话 store → 更新终态索引 → 清除 active live → 广播 changed → 写日志。所有调用方 `defer handle.Finish(...)`；`SubAgentTool`/async goroutine/`runChild` 边界 recover panic 为 `ErrorClass=panic` outcome + stack 日志。
- preflight（args、mode、spec.Resolve、Isolation、async `Jobs!=nil`、process Model 非空、NewRunConfig 等）全部在 `beginRun` 前完成；之后的失败（信号量取消、session 打开、process spawn）由 defer Finish 生成 `cancelled`/`setup` outcome，不泄漏 active 行。
- 状态：`queued`（含并发信号量等待）→ `starting`（session/process 准备）→ `running`（StartRun/RPC 已发出）→ `finalizing`（保存子 session/构造 outcome/持久化）→ Finish 后移除 active。重复 active RunID 拒绝（typed error + 日志），终态后允许顺序复用。
- 投影：`LiveSnapshot()` 从 active `subAgentRun` 生成，nil digest 返回 tokens=0/blocks=nil（`setChildActivity`/`unwatch` nil-safe）；`FormatJobs` 列出 async job（兼容现有布局）+ active foreground run（sync/process，含各阶段、mode/isolation/activity/elapsed/description），running 计数含 foreground，RunID 不重复；`SubAgentsSnapshot()` 复用 `LiveSnapshot()`；`task_output` 仍只管理 async job id，数据来自同一权威记录。

### 3.3 终态 outcome、详细失败与脱敏

```go
type ErrorCause struct { Class, Message, Unwrap string }
type SubAgentOutcome struct {
    OutcomeID, RunID, ToolCallID, JobID, Agent, Description, Mode, Isolation string
    Status, ErrorClass, Error, StopReason, ErrorMessage string
    ErrorCauses []ErrorCause
    Report string; ReportBytes int64; ReportTruncated bool
    Durable bool; PersistError string
    ChildSessionID, ParentSessionID string
    ScopeKind, ScopeToken string // session scope shared across runs/resume; ephemeral private
    StartedAt, FinishedAt time.Time; DurationMS int64
    LogDir, LogPath, SessionPath, Command string
    ChildPID int; ExitCode *int; Signal string; RPCErrorCode int
    StderrTail, Stack string
}
```

- 取消原因：`context.WithCancelCause`/`context.Cause` 与哨兵 `ErrSubAgentTimeout`、`ErrSubAgentCancelled`、`ErrSubAgentShutdown`、`ErrProcessExited`、`ErrRPC`；错误链展开到 `ErrorCauses`（≤16 层）；`Status`/`ErrorClass` 区分 timeout/cancelled/shutdown/process/provider/aborted/setup/persist/panic。
- 失败/取消路径保留 final/partial text；保存子 session 失败记 `ErrorClass=persist`（status failed + report 保留）；`saveErr` 不忽略。
- 大小：`Report≤256KiB`（`ReportBytes/ReportTruncated`）、`StderrTail≤32KiB`、`Error≤8KiB`、`Stack≤8KiB`、outcome JSON≤512KiB；完整内容留在子 session/log。模型可见顺序：status/errorClass → agent/mode/isolation → outcomeId/toolCallId/jobId → error/errorCauses → stopReason/errorMessage → childSessionId/logDir/logPath/sessionPath/command/childPid/exit/signal/RPC/stderr摘要 → partial report（截断标记），保证 executor 100k head/tail clip 保留关键字段；成功报告保持原格式，`Details` 始终带完整 outcome。
- `internal/redact` 确定模式（Authorization/Bearer、x-api-key、sk-/ghp_/AKIA/AIza token、URL key/token/signature/secret、env `*_KEY=`、PEM 私钥），用于日志/stderr/error/outcome；不记录完整 prompt/assistant 正文（仅长度/hash/摘要）。
- Outcome 同时用于 sync 结果、`task_output` 失败结果（`IsError:true`+outcome）、follow-up 文本和 durable inbox。

### 3.4 原子投递事务、durable inbox、lease 与并发契约

#### 3.4.1 Durable storage（per-run 源会话）

- 目录：`SubAgentOutcomeStore` 使用当前 `session.SessionStateBase(sessionStoreDir, parentSessionID)`（`<sessionStoreDir>/state/<sessionID>`，不依赖未来 C9 v4）；不可用/符号链接/创建失败降级进程内 store：`Durable=false`、`PersistError=原因`、内存 outcome 保留并记 diag/日志（不静默丢）。
- `subAgentRun` 捕获不可变 `OriginSessionID/OriginStateBase/*SubAgentOutcomeStore`；共享 `SubAgentJobs` 持有 `stores map[sessionID]*SubAgentOutcomeStore`/索引；终态只写 origin store。`/new` 不迁移旧 pending，`/resume A` 从 A store 恢复 pending；`/btw`/SDK/embedded 无持久父会话使用 ephemeral store（`OriginSessionID=""`, `Durable=false`），绝不写主会话 store。
- 文件布局：`tentative/`（仅 process child 崩溃保险）、`pending/`、`reserved/<id>.lease`、`delivered/`；索引由文件名/目录扫描重建（`jobID/toolCallID -> outcomeID`）；schema `Version:1`。
- 写入：目录 0700/文件 0600，拒绝 symlink/非目录（复用 A1 `os.Root`/no-follow 辅助）；临时文件 write → fsync file → rename（no-replace）→ fsync 目录（`syncDirRoot`）；pending→delivered 同理 rename+fsync 两目录。同 OutcomeID 幂等；损坏文件跳过并记日志/`diag`。
- **lease 与独立 owner liveness（不依赖日志）**：每个 `SubAgentOutcomeStore` 在自己的 state base 下持有 `owners/<OwnerInstance>.lock` 与 `owners/<OwnerInstance>.meta`（pid/instance/start/heartbeat）；进程首次使用该 store 时**先**用 `internal/processlock` 的非阻塞 TryLock 获取 owner.lock（持有到进程/store 生命周期），写 meta，之后才可获取任何 lease。`reserved/<id>.lease` JSON `{Version, OutcomeID, LeaseToken(128-bit random), OwnerInstance, OwnerLockPath, OwnerPID, ReservedAt, ExpiresAt, HeartbeatAt}`；**`ExpiresAt` 仅告警/续租提醒，owner 活着时永不抢占**：仅当对 `owners/<OwnerInstance>.lock` TryLock 成功（证明原 owner 进程已死）且心跳过期，或显式 Release 后才回收 pending。lease 获取原子可见：写入临时文件并 fsync 后以 no-replace（`os.Link`，不支持时 `O_CREATE|O_EXCL` 完整写入+fsync）发布；扫描器遇到不可解析/空 lease 文件视为“获取中”，只要 owner.lock 被持有就跳过，仅在 owner 已死时清理。Commit/Release 校验 LeaseToken/OwnerInstance；被回收后旧 token 失败，原 owner 检测到失效不得再追加重复消息（追加前校验 lease；已 append 则以完整 session OutcomeIDs 去重为准）。同一进程多个 store 各自拥有独立 owner.lock/OwnerInstance。outcome store I/O 绝不在 `stateMu`/`SubAgentJobs.mu` 内。
- 持久化失败/容量：`Finish` 持久化失败 → `Durable=false/PersistError`、内存保存并广播、日志记录。pending 不因容量自动删除；每会话 pending 运维上限（默认 256 MiB/10,000 文件）：达到上限新写入返回 `ErrOutcomeInboxFull`，outcome 保留内存 `Durable=false+PersistError`，写日志/diag/`/status`/`log_read` 告警，绝不静默丢弃。
- 双写合并：child 只写 `tentative/<id>.json`；父 transport 成功后读取 tentative，按 §3.7 冻结优先级合并，由父原子写权威 pending 并删除 tentative；child 崩溃未回应时父以 tentative（若有）+ process 元数据合成 pending；启动恢复将遗留 tentative 提升为 pending。仅父写 pending/delivered。

#### 3.4.2 Delivery transaction API、多 outcome 与 durable commit

```go
type DeliveryLease struct { OutcomeID, Token, OriginSessionID string }
type DeliveryBatch struct {
    Messages   []agentcore.AgentMessage
    Leases     []DeliveryLease // 每 outcome 独立 lease/token；可共享 batch token 但每个 lease 文件记录同一 token
    Appended   func()
    Release    func()
    DurableAck func()
}
type RunConfig struct {
    ReserveSteeringMessages func(ctx, agentCtx) *DeliveryBatch
    ReserveFollowUpMessages func(ctx, agentCtx) *DeliveryBatch
    OnToolResultsAppended   func(ctx, agentCtx, results []agentcore.ToolResultMessage)
    OnToolResultsDiscarded  func(ctx, results []agentcore.ToolResultMessage)
    OnMessagesPersisted       func(ctx, msgs agentcore.MessageList)
    OnMessagesPersistenceFailed func(ctx, msgs agentcore.MessageList, err error)
    OnLoopExit                func(ctx)
}
```

- **多 outcome 字段（冻结）**：`AgentToolResult.OutcomeIDs []string`、`ToolResultMessage.OutcomeIDs []string`、`UserMessage.OutcomeIDs []string`（JSON `outcomeIds,omitempty`）；coalesced user message 与 `task_output {job_ids/wait_all}` 可携带多个 OutcomeIDs；`OnMessagesPersisted` 扫描全部 IDs。
- **lease 状态机（冻结）**：`reserved`（lease 已取得、尚未 append）→ `appended`（消息已在 agentCtx/record，等待父 session 持久化）→ `persisting`（driver save 进行中，仅内存标记）→ `delivered`（durable commit）或 `persist_failed`/`released`。`persist_failed` 表示“已 append 且仍在当前内存上下文，但本次持久化失败”：**不得回到可被 Reserve 的 pending**；同时在该会话的 in-memory suppression ledger 记 OutcomeID（当前进程内不再注入），durable pending 文件保持。loop 只负责 `reserved→appended` 及 loop 退出时释放仍是 `reserved` 的未 append 项；driver 负责 `appended→persisting→delivered/persist_failed`；未安装持久化回调的 driver 不可用于 durable store。
- **同步/task_output 预留**：`SubAgentTool`/`TaskOutputTool` 返回带 OutcomeIDs 结果前调用 `jobs.ReserveOutcomes(ids, ownerRunID, callID)`，逐 outcome 获取 lease（`reserved`）。若多 outcome 中任一 lease 获取失败（被另一消费者持有），立即 Release 本次已获取的全部 lease 并返回明确错误/失败结果，不留下孤立 lease。把 `(callID, outcomeID, token)` 记入非模型可见 out-of-band ledger（不写 Details）。`OnToolResultsAppended` 校验 ledger：有效则标 `appended`；OutcomeID 不在 ledger/校验失败则保持 pending 并记日志/diag，绝不标 delivered 或静默忽略。结果未 append（abort/emit 失败/panic）由 `OnToolResultsDiscarded` 释放仍未 append 的 lease；多 job task_output 与 sync 失败路径均一 outcome 一 lease。
- **DeliveryBatch 流程（W1 冻结）**：`Reserve*` 逐 outcome 获取 lease（`reserved`），不移动文件；loop append+record 后 `Appended()`（`appended`，并记入内存 suppression ledger），append 前 abort/panic → `defer Release()`（`released`）。loop 结束时只释放仍未 `appended` 的 reservation，**绝不释放已 appended 的 lease**。driver 的**每次**持久化尝试调用恰一个回调：
  - 成功 → `OnMessagesPersisted(ctx, persistedMsgs)`：`persistedMsgs` 必须是**本次成功写入磁盘的确切消息切片/尾部**（不是全上下文；BeforeCompaction 全量保存则传实际写入的上下文）。扫描其中全部 OutcomeIDs：任何在对应 origin 会话、状态为 `pending/appended/persist_failed/committing` 的 OutcomeID 都视为**已由磁盘证明持久化**，原子移动 `pending→delivered` 并清 lease/内存抑制；**不因 lease token 已在中间失败时失效而拒绝提交**（token 仅用于活跃写所有权校验）。已 delivered 的 ID 幂等跳过。
  - 失败/取消/未保存关闭 → `OnMessagesPersistenceFailed(ctx, attemptedMsgs, err)`：若 OutcomeID 已在成功持久化中 delivered 则 no-op；否则若该 OutcomeID 已 `appended` 且仍在当前内存上下文，则转 `persist_failed`（保留 in-memory suppression，**不释放成可被当前进程再 Reserve 的 pending**；durable pending 文件保持）；若从未 append，则释放 lease 回 `pending`。`BeforeCompaction` 保存失败走同一规则：消息仍在内存上下文，故 `persist_failed`，run 可继续；随后 end-of-run `h.persist()` 成功时，`OnMessagesPersisted(ctx, persistedMsgs)` 按实际 persistedMsgs 直接交付已持久化的 OutcomeID，即使先前 lease 已释放/token 失效。
  - `persist_failed` 并在本 run 结束时仍无成功保存：当前进程继续通过 in-memory suppression 不重复注入（主 agent 已看到内存消息）；durable pending 保留，进程退出/重启后新进程加载 pending 并重新投递（除非 session 磁盘上已有该 OutcomeID）。in-memory suppression 在会话切换/resume/上下文被替换时清空；不阻止恢复投递。
  - 无 durable session（`Durable=false`）append 后立即 `DurableAck`（无需持久化回调）。save 失败/崩溃在 append 后、delivered 前：pending 仍在；启动加载 pending 扫描**完整 session JSONL（含压缩前全部 entries）**的 OutcomeIDs，已存在则标 delivered，否则重新投递（at-least-once + full-history dedupe）。Commit/Release 幂等且校验 token。
- **loop/driver 回调职责（冻结）**：`RunConfig` 不再使用语义含混的 `OnRunExit(persisted bool)`；改为：
  - `OnLoopExit(ctx)`（runtime loop 退出时调用）：只释放仍未 `appended` 的 reservations/tool leases；不判断持久化结果；
  - `OnMessagesPersisted(ctx, persistedMsgs)` 与 `OnMessagesPersistenceFailed(ctx, attemptedMsgs, err)`（driver 每次持久化尝试调用恰一；未持久化 driver 不调用）；
  - `OnToolResultsDiscarded(ctx, results)`（loop 在 tool result 未 append 时调用）。
  reserve → append/Appended → loop exit（仅释放未 appended）→ driver save success/failure → commit/release 的完整顺序由测试强制。
- **driver 持久化点**：agenthost `BeforeCompaction` 的 `h.persist()` 与 pump 结束持久化：每次尝试成功调用 `OnMessagesPersisted`（传本次实际保存的消息），失败调用 `OnMessagesPersistenceFailed`；REPL `PersistTurnErr`/compaction 后同理；headless `headlessBeforeCompaction` 与结束 `hs.persist` 后同理；goal 同理。`/btw`、无 session store 的 SDK/embedded 不要求这两回调，显式 ephemeral store/`Durable=false`，append 后 `DurableAck`，绝不写主 store。持久化 driver 未安装成功/失败回调是测试失败项。
- **锁与 I/O 顺序**：禁止在 `stateMu`/`SubAgentJobs.mu` 内做 outcome store 文件 I/O；锁顺序仅 `stateMu → SubAgentJobs.mu` 短内存快照；outcome store 独立 mutex 且绝不调用 host/jobs 回调。`Finish`/`Commit` 在 jobs.mu 下只更新内存，persist/fsync 锁外，完成后短锁发布/broadcast。
- **幂等去重**：OutcomeIDs/Origin 以 `omitempty` 写入 session JSONL（旧 reader 忽略；compact 保留磁盘历史）；显式 `task_output` 重读 delivered 仍返回结果但不重复注入。

### 3.5 前端能力矩阵、远程 owner 契约、空闲投递与 busy 主 agent

| 前端 | 空闲自动运行 | 说明 |
|---|---|---|
| 本地 TUI（本地 agenthost） | `AutoIdle` | `cmd/pigo` 本地交互装配显式设置 |
| REPL | `AutoIdle` | 单主循环 select + 人类输入优先 |
| remote TUI | 仅 owner attached + 服务端显式 opt-in `AutoIdle` | `Spec.OwnerAttached` + owner wake；detach 仅取消 auto-run；不改公共 wire |
| ACP | 始终 `Deferred`（用户确认的协议例外） | 空闲结果 durable pending，下一次 prompt run 的安全边界投递；无未请求 run/模型调用 |
| headless | 无空闲态 | 活跃 run 内投递；退出后 pending durable；不承诺退出后自动驱动 |
| `/btw`、无 session SDK/embedded | 无持久空闲 | ephemeral store、`Durable=false`、私有 `ScopeToken`/`SubAgentJobs` 视图；append 后立即 commit，绝不写主会话 inbox 或读取主会话 jobs |

- **host owner 契约（冻结）**：`agenthost.Spec` 增加 `SubAgentDelivery`（`Deferred` 默认/`AutoIdle`）、`OwnerAttached func() bool`（nil=本地 host 恒有 owner；实现读取原子 owner lease，不在内部反取 host 锁）、`OwnerWake func() <-chan struct{}`。**hostmanager 拥有并维护 wake channel**：每次 attach/detach/lease change 关闭旧 channel 并替换新 channel；host watcher 采用“先捕获 channel，再检查 `OwnerAttached`”防丢唤醒（与 `queueWakeCh` 同模式）。`cmd/pigo` 本地 TUI 设 `AutoIdle`；ACP 强制/保持 `Deferred`；hostserver 默认 `Deferred`，仅服务端显式 opt-in 且 watcher 启动前调用 `OwnerAttached()` 为真才允许 `AutoIdle`；hostmanager 不反向嵌套 host 锁。owner detach：唤醒/停止新 auto-run；取消当前 `activeRun.autoRun==true` 的 auto-run（cause `ErrOwnerDetached`；未提交则 Release，已 append/persist 保持/按 dedupe）；不取消人类 run/async child。
- **Synthetic origin/API**：`QueuedPrompt{Origin, OutcomeIDs}`；`RunInput{Prompt, Content, Origin, OutcomeIDs}`；pump/drain/REPL 把 Origin 写入 `UserMessage.Origin`（`subagent_report`）、OutcomeIDs 写入 `UserMessage.OutcomeIDs`；synthetic report 默认绕过 `UserPromptSubmit` 交互 hook，仍走 loop/工具/持久化/rewind。
- **agenthost/TUI AutoIdle watcher（两阶段，完整谓词）**：
  1. stateMu 短锁检查完整 idle predicate（`!closing, run==nil, maint==nil, !gate.Active, shell==nil, reporting==0`）+ owner/session，捕获 generation；释放锁，不读盘。
  2. outcome store 获取 per-outcome lease/reserve 当前源会话 pending（fsync 锁外）。
  3. 再取 stateMu：**重新评估完整 idle predicate** 并校验 generation（所有可能改变 idle 的操作——`withReport`、`startMaint`、shell start/finish、gate 变化、reload、session switch、Submit/Cancel、run start/finish、owner change——都递增 generation）；全部满足才在同一临界区调用 `startRunLocked(... synthetic pending ..., noQueue=true)`。
  4. 仅 `SubmitStarted` 保持 lease；`Queued/AwaitingReload/Refused` 一律 Release lease（不把 synthetic 塞入人类队列/ reload payload）。Close/Cancel/Submit 递增 generation 并唤醒 watcher。
  5. pump 在 synthetic message append 且 parent session 持久化成功后 `OnMessagesPersisted` durable commit；append 前拒绝/hook/Close → Release。
- **REPL**：主循环 select `localCh` 与 completion signal；严格人类输入优先（先非阻塞检查 localCh，有输入先处理）；否则 pending outcome reserve 并 `streamRunInput`（Origin=subagent_report, OutcomeIDs）自动运行，打印 `[subagent report]`，走同一 persist/rewind；reader goroutine 阻塞输入时仍能被 completion signal 唤醒；auto-run 被 Ctrl-C 取消且未持久化 → Release 且不自动重试；run 中完成由 reserve steering/follow-up 处理。
- **busy 主 agent**：不打断正在流的 assistant/tool 调用；每个 tool batch 后的 steering 安全边界注入合并 outcome 批次（人类 steering/队列优先）；无 tool call 时在 inner loop settle 的 follow-up 边界注入。
- **Deferred**：ACP/未 opt-in remote/ownerless 的 pending 留在源会话 durable inbox；下一次 prompt run 安全边界以 synthetic 消息投递（不额外 run），或用户显式 `task_output`；`/new` 不投递旧 session，`/resume` 恢复。

### 3.6 自动运行防循环/失败策略

- 所有 pending outcomes 合并成一个 synthetic run；同一时间最多一个自动 run；每个用户 prompt turn 后最多 `MaxIdleAutoRuns`（默认 3）连续空闲自动 run（自动 run 再派发 async child 也受约束）；达到上限发布 `Notice`，pending 保留。
- 人类 prompt 提交重置计数；用户显式取消自动 run 时禁用后续自动 run 直到下一次人类输入（outcome 保留、autoSuppressed，不自动重试）；启动被拒/Close/session switch 保留 pending。
- 自动 run 使用 host 配置的 Approver；无交互 owner/拒绝即按拒绝；`question` 在 `Origin=subagent_report` 自动 run 中拒绝并返回明确文本，避免无人值守挂起。

### 3.7 Process isolation RPC v2、超时、stderr、日志与双写合并

- `SubAgentRunParams` 增加：`RPCVersion=2`、`OutcomeID`、`ToolCallID`、`JobID`、`ParentSessionID`、`ScopeKind`、`ScopeToken`、`TimeoutMS`、`LogDir`、`LogLevel`、`InboxDir`、`TentativeDir`、`Correlation`；**不传 `LogShard`**（每进程自己生成目录/shard）。
- `SubAgentRunResult` 扩展：`Text, PartialText, SessionID, Status, ErrorClass, StopReason, ErrorMessage, ErrorCauses, ReportBytes, ReportTruncated, Durable, LogDir, LogPath, SessionPath, StderrTail, ChildPID；成功与失败都返回 JSON-RPC result（失败不丢结构信息）；保留旧 Text/SessionID。
- `RunSubAgentOncePersisted`：失败/取消也返回 partial/session/log；`context.WithCancelCause` + Status/ErrorClass 区分 timeout/cancelled/shutdown/provider/aborted/persist；`SubAgentSessionRun` 增加 correlation/logger 字段，child 日志带 `parent_session_id/tool_call_id/job_id/outcome_id/child_session_id`；保存错误 `persist` 且保留 report。
- 父侧 `defaultProcessCall`：带 cause 的 `context.WithTimeout` 全程应用 `spec.Timeout`；并发安全有界 stderr ring（32KiB、脱敏）；记录 command/child pid/exit code/signal/RPC code/logDir/logPath；reap/close 后再构造 outcome。
- **双写合并与冻结优先级**：child 只写 `tentative/<id>.json`；父成功后读 tentative，父写权威 pending 并删 tentative；child crash 无回应时父以 tentative（若有）+ process 元数据合成 pending；启动恢复提升遗留 tentative。父覆盖/补充：Command、ChildPID、ExitCode、Signal、RPCErrorCode、StderrTail、LogDir、LogPath、Durable、PersistError；child 保留：ChildSessionID、PartialText/Report、StopReason、ErrorMessage、ErrorCauses(child)。状态/错误分类：
  1. 父施加超时（`ErrSubAgentTimeout`）总是最终 `Status=timeout, ErrorClass=timeout`，child class/status 作为 ErrorCause 追加，保留 elapsed/limit；
  2. 无父超时但父 transport/RPC/exit 失败（无 child 终态 result）→ `Status=failed, ErrorClass=process`，保留 tentative 字段并追加 process cause；
  3. child 正常结构化终态且无父传输错误 → child Status/ErrorClass 胜出；非零退出/signal 追加 process cause，不改 child provider/aborted 分类（child 无终态则 process）；
  4. `ErrorCauses` 顺序固定为 child causes（根→叶）在前、parent cause 最后；Stack 取 child stack（若有）+ parent stack 摘要；Report/ChildSessionID 永不因 process 失败丢弃。
- 测试：process 失败/取消/timeout/child crash/stderr 抓取脱敏/child session ID/日志关联/RPC 结构化结果；child-cancel vs parent-timeout、child-fail+nonzero exit、crash tentative + parent merge 逐项断言。

### 3.8 标准库 `log/slog` 日志架构（跨进程安全、hermetic）

新增 `internal/logging` 与共享 `internal/processlock`（非阻塞 owner 存活判定）：

- 每进程独立目录：`LogDir` 默认 `$PIGO_HOME/logs`（未设 `~/.pigo/logs`），默认 logger 为 discard，直到显式 Configure。进程目录名固定为 `<LogDir>/p-<pid>-<startUnixNano>-r<reqSeq>/`（普通进程 reqSeq=0；`--subagent-rpc` 多请求每 request 递增 1），内含 `part-<N>.jsonl`、`owner.lock`、`owner.meta`（pid/instance/start/heartbeat）；每 shard 16MiB 后新 part；每进程只清理自己目录/shard。outcome store 的 owner.lock 位于自身 `<stateBase>/subagent-outcomes/owners/`，与日志无关并复用同一 `internal/processlock` 实现。
- 死 owner 回收（非阻塞协议）：`internal/processlock` 提供 Unix `flock(LOCK_EX|LOCK_NB)`、Windows `LockFileEx(LOCKFILE_FAIL_IMMEDIATELY)` 非阻塞 TryLock + heartbeat。进程创建目录后先获取并全程持有 owner.lock，定期更新 heartbeat；cleanup 对候选目录仅 TryLock（失败=活 owner，跳过，绝不阻塞），成功且 meta/heartbeat 过期才删除目录（Windows 删除失败保留重试）。不复用 `internal/session` 阻塞私有锁。
- 进程隔离/bootstrap 例外：RPC 只传 LogDir/LogLevel/correlation，不传 LogShard；child 收到请求后才建 `p-<childPID>-<startUnixNano>-r<reqSeq>/` 并在结果返回 LogDir/LogPath/ChildPID/SessionID。**`--subagent-rpc` 入口不调用默认 Configure**；RPC server 收到显式校验的 LogDir/LogLevel 后安装 per-request context logger；多请求不同 LogDir 时每 run 用自己目录 `p-<pid>-<startUnixNano>-r<reqSeq>`；无 LogDir 保持 discard，绝不回退真实 home。
- 生产 Configure 清单（每进程一次，无 home 则 discard+diag）：`cmd/pigo` REPL/TUI/headless/ACP 解析 home 后；`pigo serve`/hostserver daemon 启动时；`--subagent-rpc` 例外如上。`log_read` 使用 run 传入 LogDir，不依赖 env。
- 安全：LogDir 真实目录（Lstat 拒绝 symlink/非目录，0700）；文件 0600；`O_NOFOLLOW`/Windows reparse point 拒绝；删除任意 `PIGO_LOG_FILE` 覆盖；不接受日志目录外路径；child LogDir 必须是父传入受控 root。
- 记录大小：单条 JSON ≤64KiB；超大字符串字段按 UTF-8 安全 head/tail 截断 + `truncated/field_truncated` 包装为合法 JSON（66KiB error 测试）；脱敏后写入；不写完整 prompt/assistant 正文。
- 测试注入：`logging.WithLogger(ctx)`/`FromContext(ctx)`，runtime/agenttool/tools 优先 context logger（并发/t.Parallel 局部注入）；`logging.L()` 未 Configure 为 discard；`ConfigureForTest(t,dir)` + cleanup 恢复，禁止修改全局后并行；断言未 Configure 不创建 `~/.pigo/logs`。process child 对父传入 LogDir 做 canonical path/Lstat 校验（受限 root、拒绝 symlink/越界），多请求每 run 使用自己的 context logger，不做全局 Configure 竞争；`internal/processlock` 的 `owner.lock/.meta` 同样拒绝 symlink/替换，meta 无 lock 视为死/清理对象并测 crash-during-lock-create。
- 字段与插桩：`component,event,session_id,parent_session_id,subagent,tool_call_id,job_id,outcome_id,child_session_id,mode,isolation,status,error_class,error,duration_ms,attempt,retryable,log_path,pid,seq`；error/stderr 经 redact。首期插桩 subagent `Execute/startBackground/beginRun/semaphore/runChild/executeProcess/defaultProcessCall/RunSubAgentOncePersisted/Finish/持久化与投递/wake/auto-run`；agent loop `runLoop` 开始/结束/取消/panic/turn、`streamAssistantResponse` 请求/终态/取消（无正文）、`runToolWithRetry` attempt/分类/可重试、`ExecuteToolCalls` 批次/abort、compaction 触发/尝试/失败/安装、session persist 失败。保留 `diag` 简报；日志不写 stdout/stderr。

### 3.9 `log_read` 与 `session_log` 工具契约

只读内置工具，`Safety()==ToolSafetyReadOnly`、`ExecutionMode()==ToolExecutionParallel`，注册 `run.BuiltinTools`（子 agent 可用），纳入 `--allowed-tools`/README/配置参考；输出走 executor 标准预算。

#### `log_read`
Schema：
```json
{"type":"object","properties":{
 "lines":{"type":"integer","minimum":1,"maximum":2000,"default":200},
 "min_level":{"type":"string","enum":["debug","info","warn","error"],"default":"info"},
 "scope":{"type":"string","enum":["session","all"],"default":"session"},
 "component":{"type":"string"},"session_id":{"type":"string"},"parent_session_id":{"type":"string"},
 "job_id":{"type":"string"},"tool_call_id":{"type":"string"},"subagent":{"type":"string"},
 "since":{"type":"string"},"until":{"type":"string"},
 "max_scan_bytes":{"type":"integer","minimum":1048576,"maximum":67108864,"default":33554432},
 "max_bytes":{"type":"integer","minimum":1024,"maximum":1048576,"default":65536}
},"additionalProperties":false}
```
- 固定单一合法 JSON 输出：`{"meta":{"log_dir":...,"returned":N,"matched":M,"truncated":bool,"scan_truncated":bool,"partial_tail_skipped":bool,"time_min":...,"time_max":...},"records":[{...}]}`；总 JSON 受 `max_bytes` 限制（从最旧记录丢弃并更新 meta；meta 有界；min 1024 合法）。
- 聚合扫描预算：`max_scan_bytes` 是整个调用跨所有 shard/文件的总预算；预算边界只保留完整 JSON 行，丢弃不完整行并置 `scan_truncated/records_skipped`，绝不对半行 hash/输出；启动快照文件列表+size，只读到快照 offset；忽略文件末尾不完整行并置 `partial_tail_skipped`；按 time/pid/seq 排序。
- 授权：`scope=session`（有 ctx session id 时默认）仅允许当前 session 及递归 descendant subagent 的 `session_id/parent_session_id/child_session_id`；`scope=all` 或无 ctx session 允许全局运维日志（不返回会话正文）；显式 `session_id` 在 session scope 下必须通过血缘校验。行损坏或 >max_bytes 输出合法包装 `{"truncated":true,"bytes":N,"sha256":"...","preview":"..."}`；文本经 redact。

#### `session_log`
Schema：
```json
{"type":"object","properties":{
 "session_id":{"type":"string"},"job_id":{"type":"string"},
 "offset":{"type":"integer","minimum":0,"default":0},
 "limit":{"type":"integer","minimum":1,"maximum":200,"default":50},
 "tail":{"type":"integer","minimum":1,"maximum":200},
 "format":{"type":"string","enum":["text","json"],"default":"text"},
 "include_tools":{"type":"boolean","default":true},
 "max_entry_bytes":{"type":"integer","minimum":1024,"maximum":1048576,"default":262144},
 "max_scan_bytes":{"type":"integer","minimum":1048576,"maximum":67108864,"default":33554432},
 "max_bytes":{"type":"integer","minimum":1024,"maximum":1048576,"default":65536}
},"additionalProperties":false}
```
- 授权/无上下文：绑定当前 `agentcore.SessionIDFromContext(ctx)` + 装配时 session store（`/btw` 无主 session 上下文，只能读自己的 ephemeral scope 或报错，显式主 session id 拒绝）；显式 `session_id` 必须是当前 session 或 header `ParentSession/SubAgent` 递归验证的 descendant；无关/未知拒绝。`job_id` 只解析当前 session durable/live outcome 索引中的 child session；无当前 session 上下文返回明确错误（process child 若已设 SessionID 可用）；`session_id/job_id` 二选一，均为空默认当前 session（无上下文报错）。
- 真正有界流式扫描（新增 `session.ScanEntriesBounded`，不复用整行 `readJSONLine` 作为大行跳过）：固定 32KiB chunk 读取，有界头/尾缓冲；正常 entry 分块解码；完整超大行（>max_entry_bytes 且 ≤C9 64MiB）继续丢弃 chunk 到换行，流式计算整行 bytes/sha256，输出 `{omitted:true,bytes:N,sha256:"..."}`，不分配整行。**聚合 `max_scan_bytes`/时间预算是整次调用总预算，只在完整行边界输出**：预算在行中间耗尽时丢弃该不完整行，置 `scan_truncated=true` 并返回 `next_byte_offset`（该行起点；不输出部分 hash/JSON）。`offset/limit` 从快照起始前向扫描；`tail` 从快照 EOF 向后分块扫描最多 `max_scan_bytes`，预算切进行则丢弃不完整前段行，只返回完整行，`scan_truncated=true`、`partial_line_omitted=true`（若有）；**`next_byte_offset` 语义冻结**：始终指向“下一条未扫描/被省略完整行的起始字节偏移”（前向为下一未见行；后向 tail 为最早被省略行起点；若预算切在某行中间，则为该不完整行起点），不输出部分 hash/JSON；`total_hint` 仅完整扫描已知时给出并带 `total_known`。
- 输出：`format=json` 单一合法 JSON `{"meta":{session_id,agent,parent_session_id,leaf,offset,next_offset,returned,total_known,total_hint,truncated,scan_truncated,partial_line_omitted},"entries":[...]}`，按 `max_bytes` 裁剪 entries 并重算 meta，min 1024 合法；`format=text` 的 untrusted wrapper/header/omission 元数据同样计入 `max_bytes` 并做 UTF-8 安全截断；`format=text` 用 `<session-content untrusted="true" ...>`；保留失败/取消消息、stopReason/error、tool call/result；`include_tools=false` 过滤工具类；known credential-shape 经 redact；非法参数（负 offset/越界/offset 与 tail 同用等）返回清晰错误。

### 3.10 保留、task_output、会话身份、/btw 与 pending 边界

- Outcome 生命周期：`pending` → `reserved`（lease/token/owner liveness，仅死 owner 或显式 Release 回收，非 TTL 抢占）→ `delivered`（父 session durable 后原子移动并保留）。pending 不因容量自动清理（显式会话删除除外）；**容量按 per-session outcome store 独立计算**（shared `SubAgentJobs` 的 store map 每个 session 独立 quota；并发 Finish 在 store 锁内原子占额）：默认 256MiB/10000 文件，达上限新写入 `Durable=false/PersistError=ErrOutcomeInboxFull`，并同时产生用户可见 Notice（并向主 agent 返回明确 warning 文本）/日志/diag 告警（不静默、不删除已有 pending；内存 outcome 进程退出不可恢复须明示）；delivered 保留上限（每 session 最多 1000 条或 7 天，清理最旧但保留 child session/log 引用）。`Durable=false` 在 `task_output`/`log_read`/outcome 元数据中显式标明。
- **ScopeToken 分层（W2 冻结）**：区分两类 scope，不再把“每个 run 一个新 token”作为 `task_output` 过滤键：
  - **Session scope**：`{Kind:"session", SessionID: <parent session id>, Token: <stable per-session token>}`；同一 session 的所有普通 run 与 `/resume` 共享同一 `SessionID`/稳定 token（token 在会话 state/registry 上确定，跨 run/重启可重建；不随 run 改变）。这是 `TaskOutputTool`/`/jobs`/durable job index 的正常 scope：run 1 启动的 async job 在 run 2、`/resume` 后仍可按 `OriginSessionID` + Session scope 查询；owner scope 继续限制 host 所有者。`subAgentRun`、`SubAgentOutcome`、`SubAgentRunParams`、outcome/job index 均保存 `ScopeKind/ScopeToken/OriginSessionID`。
  - **Ephemeral scope**：`/btw` 与无持久父 session 的 SDK/embedded 每次创建私有随机 `{Kind:"ephemeral", Token}`，并显式构造**独立 ephemeral `SubAgentJobs`/工具视图**（`TaskOutputTool` 构造绑定或经 `agentcore.SubAgentScopeFromContext(ctx)` 解析该私有视图）；`OriginSessionID=""` 永不回退全局主 registry。`/btw` 的 `run.NewConfig`/工具装配不得注入 host 的共享 `SubAgentJobs`/`TaskOutputTool`；主会话 job 对 `/btw` 不可见、不可 `task_output`/`session_log`（`/btw` 的 `session_log` 无主会话上下文，显式主 session id 被拒绝或只读自己的 ephemeral scope）。direct/no-session 测试必须显式传入该 run 的 Jobs/Scope，不提供隐式 global scope。
  - `/btw` ephemeral store `Durable=false`、`OnMessagesPersisted` 非必需，append 后立即 commit；绝不写主会话 state base/durable inbox，也不在之后注入主会话；测试断言 `/btw` 主会话 state base 无 pending 文件、`task_output` 列出为空并拒绝主 job、`session_log` 拒绝主 session。
- `task_output`：继续支持 job_id 列表/等待/读取与跨 run/resume 的 session scope 查询（run 1 启动 async job 在 run 2、`/resume` 后仍可列出/等待/读取）；数据来自统一 run/job/outcome；读 delivered 仍返回结果（不重复注入）；失败 job 返回 `IsError:true` 结果 + 完整 outcome；解析时使用 `{Kind:"session", OriginSessionID+稳定SessionScopeToken}` + owner scope；`/jobs` 显示当前 session + 当前 owner scope 的 active/background（旧 session 由 `/resume` 查看）；多 job 结果带复数 OutcomeIDs；工具通过构造绑定或 `SubAgentScopeFromContext` 获取 scope/Jobs 视图，ephemeral `/btw` 使用私有视图。
- OutcomeID/Origin：`UserMessage.OutcomeIDs`/`ToolResultMessage.OutcomeIDs`/`Origin` 以 `omitempty` 写入 session JSONL；旧 reader 忽略；compact 保留磁盘历史；重启去重扫描**完整 session JSONL（含压缩前 entries）**；`session_log` 显示 Origin/OutcomeIDs；`task_output`/`session_log job_id` 通过 durable outcome 索引解析 delivered/pending。
- 关闭/重启：Close/REPL exit/headless defer 停止新 run 后确保 pending durable 已写；Shutdown 取消子 run 的终态写入源 store；进程退出后不自动驱动，但 resume 后主 agent 可收到 pending；ACP Deferred 例外在 README 明确。
- 行为变化记录 README/CHANGELOG：subagent 不重试；失败结构化 IsError；取消/失败投递；`/jobs`/状态栏显示 sync/process；本地 TUI/REPL AutoIdle、remote owner-attached opt-in、ACP Deferred；`log_read/session_log` 工具与 `--allowed-tools`；`PIGO_LOG_LEVEL`/日志目录；旧测试若依赖重复尝试、Details ack、跨 session 自动投递按新契约更新并注明原因。

## 4. 实施批次

### 批次 S1：重试禁止 + 单一 run 生命周期 + outcome/durable inbox/事务 + 详细失败 + slog 基础（含派发/loop 插桩）
1. `ToolRetryPolicy`、`AgentToolResult.IsError/OutcomeIDs`、executor/loop `OnToolResultsAppended/Discarded`、`OnLoopExit`、`OnMessagesPersisted`、`OnMessagesPersistenceFailed`；
2. 单一 `subAgentRun`/`beginRun`/`runHandle.Finish`/preflight/panic/nil-safe digest、`/jobs`/`LiveSnapshot`；
3. `SubAgentOutcome`/`ErrorCause`/redact/失败渲染、process RPC v2/超时/stderr/correlation/tentative 合并；
4. durable per-session store/lease/owner liveness、out-of-band ledger、commit-after-persist、full-session OutcomeIDs dedupe、task_output 多 outcome；
5. `internal/logging` 每进程目录/shard、`internal/processlock`、安全创建、record cap、context logger/Configure bootstrap，插桩 subagent/loop/tool/compaction；driver `OnMessagesPersisted` 接线；
6. 测试、文档、独立审查。

### 批次 S2：空闲投递策略 + log_read/session_log + 全量验收
1. `SubAgentDeliveryMode`/AutoIdle watcher 两阶段完整谓词、`Spec.OwnerAttached/OwnerWake`、hostmanager 接线、ACP/remote Deferred/owner+opt-in、REPL 优先级与 RunInput、busy steering、auto-run 上限/取消；
2. `log_read`/`session_log`（授权/流式扫描/单一 JSON envelope/脱敏/schema/Safety/README）、日志清理与跨进程/Windows/hermetic 测试；
3. 关闭/重启/crash/failpoint/session-switch 矩阵与全量门禁、独立审查。

## 5. 测试矩阵

- **重试/多 outcome/ack**：非重试工具 transient error 只 1 次；ReserveOutcomes 多 outcome 部分 lease 失败时释放已获取 lease 并报错/无孤立 lease；SubAgentTool/TaskOutputTool sync/async/process 失败不重复派发/子 session；afterToolCall 清空/替换 Details 仍按 ToolResultMessage.OutcomeIDs 一次 durable ack、不重复、不能伪造；`job_ids/wait_all` 2+ failed job 全部 ack；AutoIdle coalesce 3 outcomes 一个 UserMessage.OutcomeIDs 全 ack；sync/task_output append 失败/panic 释放 lease 且仍 pending；并发消费者只有一个取得 lease；其他工具重试保持。
- **可见性/生命周期**：预检失败、信号量排队、session open、process spawn、运行、finalizing、panic、取消各阶段唯一 active 行；`/jobs`/`LiveSnapshot` sync/process 等待可见；async 不重复；RunID 冲突拒绝；digest nil 安全。
- **投递/durable commit/lease（W1）**：BeforeCompaction save 失败（persist_failed + in-memory suppression）后 end-of-run `h.persist()` 成功 → 按实际 persistedMsgs 将 OutcomeID 直接 delivered、无重复注入、无 pending 残留；最终 save 失败但进程存活 → 不重复注入（in-memory suppression），durable pending 保留供重启后一次投递；成功回调后随后失败回调对已 delivered ID no-op；`persistedMsgs` 只提交实际持久化消息；crash/failpoint 矩阵覆盖 reserve→append/Appended→loop exit（仅释放未 append）→driver save success/failure→pending→delivered rename；sync/steering/follow-up/AutoIdle/task_output 各路径；append 前 abort/panic release；loop exit 后 save 成功仍可 commit；save 失败调用 `OnMessagesPersistenceFailed` 释放 lease 且下一 run 恰好投递一次；append 后 save 前崩溃 → resume full-session OutcomeIDs dedupe；save 后崩溃 → delivered；无 session `Durable=false` 立即 commit；lease 长模型 turn + 短 TTL + 活 owner 心跳不得被抢占；死 owner 才回收；token 失效原 owner 不重复 append；无日志配置的 durable store、同进程多 store、半写 lease 可见性、child tentative/owner lock 回收。
- **会话切换/store 所有权/scope（W2）**：main run 1 async job 在 run 2 与 `/resume` 后仍可 `task_output` 列出/等待/读取；A 启动 child → `/new` B → child 完成（写 A store，不注入 B）→ `/resume A` 恢复 pending/投递；A child 完成于 `/resume B` 后回到 A；`task_output/session_log` 权限；`/btw` 私有 ephemeral ScopeToken/Jobs 视图不可见主会话 job、`task_output` 列出为空/拒绝读取主 job、`session_log` 拒绝主 session、不写主 store；无 session 测试显式提供 Jobs/Scope；`SubAgentRunParams` 带 ScopeKind/ScopeToken。
- **并发/锁**：watcher/Finish/Commit/Close/Cancel/Submit/report/maint/shell/gate/session switch barrier 测试；stateMu/SubAgentJobs.mu 内无 fsync/磁盘 I/O；锁顺序无死锁；重复 Commit 幂等；lease 释放；phase-2 full idle predicate/generation 覆盖 `/status`、`/compact`、`/reload`、`/sh`、owner detach、human Submit；**OwnerWake 先捕获 channel 再检查 OwnerAttached 的防丢唤醒**；并发 Finish 在 pending 容量边界的原子配额；A→B→A 的 watcher/lease 清理。
- **process/双写**：超时全程生效；stderr 捕获/脱敏/大小；退出码/signal/RPC code；child crash-before-RPC 与正常失败双写：父字段覆盖/child 字段保留逐项断言；child-cancel vs parent-timeout、child-fail+nonzero exit、crash tentative + parent merge；tentative 恢复；显式 LogDir/correlation，不依赖 PIGO_HOME；`--subagent-rpc` scrubbed env + temp LogDir 不写真实 home；`log_read` 关联 child 日志。
- **前端**：本地 TUI/REPL AutoIdle 自动运行、Origin/OutcomeIDs 持久化、rewind、取消抑制、上限/递归 async 停止、审批/question 不挂起、人类输入优先级；remote TUI 仅 owner attached + 服务端 opt-in，owner attach/detach/change、detach 仅取消 auto-run、非 opt-in 无 unsolicited run；ACP 始终 Deferred（无未请求 run/无额外 provider 调用，下一 prompt 收到 pending）；ownerless 无自动 run；busy tool loop 安全边界收到；多 outcome coalesce。
- **日志/工具**：slog JSON 可解析；多进程目录/shard 并发写（命名 `p-<pid>-<start>-r<reqSeq>`）；每进程只清自己；非阻塞 TryLock+heartbeat 死 owner 回收 vs 活 owner 不删；record >64KiB UTF-8 安全截断合法 JSON（含 66KiB error）；安全目录/symlink/no-follow/权限；默认 discard 不创建 ~/.pigo/logs；Configure 各入口一次（`--subagent-rpc` 请求后 configure）；context logger 并发无全局竞争；脱敏；快照/partial tail/rotated part；log_read 单一 JSON 解析、聚合 scan budget、多 shard 预算、超行包装、scope 授权；session_log 64MiB entry 流式跳过不分配整行、后向 tail 预算中途切行不输出部分记录且 `next_byte_offset` 指向不完整/省略行起点、`partial_line_omitted`、max_scan 截断、tiny max_bytes 合法 JSON、lineage/descendant、无 session 上下文错误、JSON/text 不可信边界、脱敏、compaction 后 OutcomeIDs dedupe。
- **运维边界**：pending 容量上限触发告警/`Durable=false`/不删除已有 pending；`/btw` ephemeral 不落主 store；关闭/重启后 resume 投递。
- **门禁**：`gofmt`、`go build ./...`、`go vet ./...`、`git diff --check`、`GOOS=windows go vet ./...`、`bash .github/scripts/selftest.sh`、`go test -race -count=1 ./...`；关键包 `-count=5`；不削弱既有断言（行为变更处记录原因并更新）。

## 6. 设计审查处置索引

| Finding | 处置位置 |
|---|---|
| 首轮 F1–F13 | 已在 v2/v3 逐项解决：重试禁止、唯一 ID、单一 run、process RPC v2、日志 shard、session 血缘、auto-run 上限、失败详情、工具 schema |
| B1 ACP/remote idle | §3.5 用户确认矩阵 + `Spec.OwnerAttached/OwnerWake`/detach auto-run 契约 |
| B2 commit 先于 durable persist | §3.4.2 append→driver `OnMessagesPersisted` durable commit；§3.10 full-session OutcomeIDs dedupe；crash 矩阵 |
| B3 共享 registry 会话切换/store | §3.2/§3.4.1 per-run 不可变 OriginSessionID/StateBase/Store + per-session map |
| B4 锁与 I/O 顺序 | §3.4.2 锁契约 + §3.5 phase-2 完整谓词/generation |
| B5 日志清理/LogShard/测试注入 | §3.8 每进程目录只清自己、非阻塞 processlock、无 LogShard、context logger/Configure 清单、64KiB cap |
| B6 session_log 扫描/预算/信封 | §3.9 chunk 流式、聚合 max_scan、完整行边界、单一 JSON envelope、log_read scope/预算 |
| B7 mutable Details ack | §3.1/§3.4.2 `OutcomeIDs` 字段、out-of-band lease ledger、driver durable ack |
| B8 lease/Durable schema | §3.3 Durable/PersistError；§3.4.1 lease/owner liveness；§3.10 pending 上限 |
| B9 child/parent 双写 | §3.4.1/§3.7 child tentative、父权威合并与状态优先级 |
| R1 多 outcome/同步预留 | §3.4.2 `OutcomeIDs []string`、`DeliveryLease` 列表、ReserveOutcomes/out-of-band ledger、Discarded/RunExit 释放 |
| R2 remote owner 信号 | §3.5 `Spec.OwnerAttached/OwnerWake`、hostserver opt-in、detach 仅取消 auto-run |
| R3 --subagent-rpc bootstrap | §3.8 排除默认 Configure，请求显式 LogDir/LogLevel per-request/context logger |
| R4 lease expiry 抢占 | §3.4.1 TTL advisory + owner liveness；仅死 owner 回收；长 turn 短 TTL 测试 |
| R5 watcher phase-2 | §3.5 完整 idle predicate + 所有状态转移递增 generation + SubmitState 处理 |
| R6 process timeout/merge | §3.7 冻结父超时/transport/child 状态优先级与 ErrorCauses 顺序 |
| R7 dead-owner log reclaim | §3.8 `internal/processlock` 非阻塞 TryLock+heartbeat；活 owner 不删 |
| R8 tail/partial/log_read 预算 | §3.9 聚合预算、完整行边界、预算切行进丢弃+next_byte_offset、多 shard/tiny max_bytes |
| R9 /btw 与 pending 上限 | §3.10 `/btw` ephemeral、Durable=false、OnMessagesPersisted 非必需、pending 上限/告警 |
| V1 OnRunExit/lease 顺序 | §3.4.2 移除含混 OnRunExit(persisted)，冻结 reserved/appended/persisting/delivered/released；`OnLoopExit` 仅释放未 append、driver `OnMessagesPersisted`/`OnMessagesPersistenceFailed` 成功/失败恰好调用一次；顺序与 save fail 测试 |
| V2 owner liveness 独立锁 | §3.4.1 outcome store 自有 `owners/<OwnerInstance>.lock/.meta` + processlock，先锁后 lease；lease 原子发布/半写可见性/同进程多 store/无日志测试 |
| V3 /btw scope | §3.5/§3.10 每 run 不可变 ScopeToken + ephemeral Jobs/工具视图，空 session 不全局；主 job 不可见/不可 task_output；测试 |
| W1 中间持久化失败/提交 | §3.4.2 `persist_failed` + in-memory suppression、`OnMessagesPersisted(persistedMsgs)` 按磁盘证明直接交付、失败不释放内存已 append 项；失败→成功/最终失败测试 |
| W2 ScopeToken 分层 | §3.2/§3.3/§3.7 ScopeKind/ScopeToken；§3.10 session scope 稳定共享实现跨 run/resume task_output，ephemeral /btw 私有 Jobs/视图并拒绝主 job/session；测试 |
