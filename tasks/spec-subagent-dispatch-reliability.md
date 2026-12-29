# Sub-agent 派发可靠性、终态交付与日志可观测性方案（v3）

> 状态：设计稿 v3（按首轮 F1–F13 与 v2 复审 B1–B9 修订；待复审）
> 范围：`runtime` sub-agent 派发/执行/交付、`agenttool` 工具重试与结果语义、`agenthost`/`repl`/`tui`/ACP/remote host 空闲投递、`log/slog` 日志基础设施与日志查询工具。
> 约束：不改变既有 ACP/host 公共 wire schema；保持现有 sub-agent session、任务输出、工具边界与信任语义；所有测试 hermetic，不写真实 `$PIGO_HOME`。

## 1. 问题与根因

用户现象：`/jobs` 与状态栏都没有正在运行的 sub-agent，但前台 `task`（sync）仍在等待；其中一种场景是 `task` toolcall 触发了重试，也有其他场景。要求：触发 subagent 的 toolcall 禁止任何重试；subagent 无论正常结束、异常中断或失败都必须能返回主 agent（主 agent 等待、对话中、空闲）；失败必须带足够详细信息；用标准库 `log/slog` 记录并可让 agent 查询运行日志与会话 log。

已确认代码根因：

1. `agenttool.runToolWithRetry` 对所有工具统一重试 transient error；`runtime.SubAgentTool.Execute` 返回 error 后会再次派发同一 toolcall，造成重复 child、状态覆盖与结果丢失。
2. `/jobs` 只遍历 `SubAgentJobs.List()`（仅 async job）；sync run 从不进入 `jobs` map。状态栏的 `LiveSnapshot` 依赖 `watchChild`，但 `watchChild` 在信号量等待、打开子 session、构建 RunConfig 之后才调用；process isolation 完全不注册 live/job。于是排队/启动/process 等待/重试期间前台 `task` 在等待但 UI 为空。
3. 终态交付存在丢失路径：`deliverCompleted` 对 `runCtx.Err()!=nil` 的 job 直接标 delivered 并跳过（取消/异常不返回主 agent）；`FollowUpMessages` 只在主 run 的 follow-up seam 被调用，空闲时没有驱动；sync child 与父 ctx 绑定，父取消/子失败时结果可能只剩 generic tool error；`TaskOutputTool` 对失败 job 返回裸 Go error，丢失结构细节；process RPC 错误丢失 `SubAgentRunResult` 中的 child session/partial 信息；`spec.Timeout` 未在 process 模式应用。
4. 现有只有 `internal/diag` 的 stderr 诊断，无结构化运行日志与查询工具。

## 2. 冻结的设计决策

- **重试禁止**：`SubAgentTool`（通用 `task` 与所有命名 agent tool）与 `TaskOutputTool` 永不重试；`ToolRetryPolicy` + 终态 `IsError` 结果双保险。
- **唯一权威 run 记录**：sync/async/process 共用 `SubAgentJobs` 中同一个 `subAgentRun`；`/jobs`、`LiveSnapshot`、状态栏、`task_output`、outcome inbox 都从它投影，禁止第二份会覆盖的 live/job 状态。
- **唯一 outcome ID**：`OutcomeID = "out-" + 32 位 crypto/rand hex`，与 `ToolCallID/JobID` 分离；后者仅为查找属性，不作 inbox 主键。
- **Durable commit**：outcome 先写 durable pending，经 reserve/append 进入主历史后仍保持 pending/committing；**只有父 session 的持久化成功后才把 outcome 移入 delivered**；无 durable session 的调用方在内存 append 后 commit 并标 `Durable=false`。恢复时用完整 session JSONL（含压缩前历史）中的 OutcomeID 去重。
- **每 run 固定源会话存储**：`SubAgentRun` 在派发时捕获不可变的 `OriginSessionID`、`OriginStateBase`、`OutcomeStore`；共享 registry 存 per-session store/index 映射；跨 `/new`/`/resume` 只写/只投递各自源会话。
- **投递事务**：所有自动注入（sync tool result、steering、follow-up、idle auto-run、REPL synthetic run、task_output）都必须 reserve → 消息 append → 父 session durable persist → commit；abort/panic 在 commit 前 release。ack 使用不可被 afterToolCall 覆盖的 `OutcomeID` 字段，不依赖 `Details`。
- **空闲策略（用户已确认）**：本地 TUI/REPL 启用 `AutoIdle`；remote TUI 仅在 owner 已连接且服务端显式 opt-in 时启用；**ACP 因 `session/prompt` 协议限制始终 `Deferred`，空闲结果在下一次 prompt run 的安全边界投递**（明确文档例外）；ownerless remote 永不自动运行。
- **进程隔离 RPC v2**：内部 `subagent/run` 协议返回结构化终态（含失败）；应用 `spec.Timeout`；父侧捕获有界脱敏 stderr/退出/信号/RPC code；child 只写 `tentative` 崩溃保险，父侧合并后写权威 pending。
- **日志**：`log/slog` JSON，每进程独立目录/shard（不共享文件轮转）；每进程只清理自己的 shard；默认 discard，显式 Configure 才落盘；日志记录上限 64 KiB；context 可注入局部 logger 支持并发测试。
- **工具**：`log_read` 与 `session_log` 只读、绑定当前 session 血缘；`session_log` 使用真正有界流式扫描（超大行不整行分配）并有总扫描预算；`log_read` 输出单一 JSON envelope；公共 ACP/host wire 无变更。

## 3. 详细设计

### 3.1 禁止 subagent 派发 toolcall 重试

新增 `agentcore.ToolRetryPolicy`：

```go
type ToolRetryPolicy interface { Retryable() bool }
```

- `agenttool.runToolWithRetry`：解析 `MaxToolRetries` 后，若工具实现 `ToolRetryPolicy` 且 `Retryable()==false`，强制 `retryCap=0`；其他工具保持原策略。
- `*runtime.SubAgentTool`、`*runtime.TaskOutputTool` 实现 `Retryable() bool { return false }`。
- `AgentToolResult` 增加 `IsError bool json:"isError,omitempty"` 与 `OutcomeID string json:"outcomeId,omitempty"`（均为 internal additive）；`runTool` 在 `Execute` 返回 nil error 时采用 `result.IsError`，并把 `OutcomeID` 原样复制到 `ToolResultMessage.OutcomeID`（见 3.4.2）。
- 运行期终态失败由 `SubAgentTool`/`TaskOutputTool` 返回 `AgentToolResult{Content: 详细文本, Details: outcome, IsError: true, OutcomeID: outcome.OutcomeID}, nil`；executor 不会重试、不会改成 generic error、不会丢失结构化信息。早期参数/模式/配置校验错误仍返回清晰 Go error（同样受非重试保护）。

### 3.2 单一权威 active run / job / live 生命周期与可见性

`SubAgentJobs` 使用统一 `subAgentRun`：

```go
type subAgentRun struct {
    RunID           string   // sync: parent tool_call_id；async: job id（显示/兼容）
    OutcomeID       string   // 唯一终态 ID
    Agent           string
    Description     string
    Mode            string   // sync | async
    Isolation       string   // goroutine | process
    State           string   // queued | starting | running | finalizing | done | failed | cancelled | timeout
    Activity        string
    StartedAt       time.Time
    FinishedAt      time.Time
    OriginSessionID string   // 派发时父会话；不可变
    OriginStateBase string   // 派发时父会话 state base；不可变
    OwnerScope      any
    RunMarker       *subAgentRunMarker
    ChildSessionID  string
    Digest          *subAgentDigest // nil-safe（process/尚未启动）
}
```

- **单一 owner**：`SubAgentJobs.beginRun(info)` 生成 `RunID`/`OutcomeID`（async 同时分配唯一 `job-N`；OutcomeID 全局唯一），返回 `runHandle`；`Finish(outcome)` 用 `sync.Once` 幂等完成：构造 outcome → 持久化到源会话 store → 更新终态索引 → 清除 active live → 广播 changed → 写日志。所有调用方 `defer handle.Finish(...)`，`SubAgentTool`/async goroutine/`runChild` 边界 recover panic 为 `ErrorClass=panic` outcome + stack 日志。
- **preflight 顺序**：静态校验（args、mode、spec.Resolve、Isolation、async `Jobs!=nil`、process Model 非空、NewRunConfig 等）全部在 `beginRun` 前完成；之后的失败（信号量取消、session 打开、RunConfig、process spawn）由 defer Finish 生成 `cancelled`/`setup` outcome，不泄漏 active 行。
- **状态**：registration 即 `queued`（含并发信号量等待）；准备 session/process 为 `starting`；`StartRun`/RPC 发出为 `running`；子 run 结束进入 `finalizing`（保存子 session/构造 outcome/持久化）；Finish 后移出 active 视图，终态由 outcome/job history 提供。
- **单一投影**：`LiveSnapshot()` 从 active `subAgentRun` 生成，nil digest 返回 tokens=0/blocks=nil（`setChildActivity`/`unwatch` 全部 nil-safe）；`FormatJobs` 列出 async job（兼容现有布局）+ active foreground run（sync/process，queued/starting/running/finalizing、mode/isolation/activity/elapsed/description），running 计数包含 foreground，同一 RunID 不重复；`SubAgentsSnapshot()` 继续使用 `LiveSnapshot()`；`task_output` 仍只管理 async job id，但数据来自同一权威记录。重复 active RunID 被拒绝（typed error + 日志），终态后允许顺序复用。

### 3.3 终态 outcome、详细失败与脱敏

`SubAgentOutcome`（runtime 导出；tool `Details` 可序列化）：

```go
type ErrorCause struct {
    Class   string `json:"class"`
    Message string `json:"message"`
    Unwrap  string `json:"unwrap,omitempty"`
}
type SubAgentOutcome struct {
    OutcomeID       string       `json:"outcomeId"`
    RunID           string       `json:"runId"`
    ToolCallID      string       `json:"toolCallId,omitempty"`
    JobID           string       `json:"jobId,omitempty"`
    Agent           string       `json:"agent"`
    Description     string       `json:"description,omitempty"`
    Mode            string       `json:"mode"`
    Isolation       string       `json:"isolation"`
    Status          string       `json:"status"`            // done|failed|cancelled|timeout
    ErrorClass      string       `json:"errorClass,omitempty"` // provider|aborted|timeout|cancelled|shutdown|process|setup|persist|panic
    Error           string       `json:"error,omitempty"`
    ErrorCauses     []ErrorCause `json:"errorCauses,omitempty"`
    StopReason      string       `json:"stopReason,omitempty"`
    ErrorMessage    string       `json:"errorMessage,omitempty"`
    Report          string       `json:"report,omitempty"`
    ReportBytes     int64        `json:"reportBytes,omitempty"`
    ReportTruncated bool         `json:"reportTruncated,omitempty"`
    Durable         bool         `json:"durable"`
    PersistError    string       `json:"persistError,omitempty"`
    ChildSessionID  string       `json:"childSessionId,omitempty"`
    ParentSessionID string       `json:"parentSessionId,omitempty"`
    StartedAt       time.Time    `json:"startedAt"`
    FinishedAt      time.Time    `json:"finishedAt"`
    DurationMS      int64        `json:"durationMs"`
    LogDir          string       `json:"logDir,omitempty"`
    LogPath         string       `json:"logPath,omitempty"`
    SessionPath     string       `json:"sessionPath,omitempty"`
    Command         string       `json:"command,omitempty"`
    ChildPID        int          `json:"childPid,omitempty"`
    ExitCode        *int         `json:"exitCode,omitempty"`
    Signal          string       `json:"signal,omitempty"`
    RPCErrorCode    int          `json:"rpcErrorCode,omitempty"`
    StderrTail      string       `json:"stderrTail,omitempty"`
    Stack           string       `json:"stack,omitempty"`
}
```

- **取消原因区分**：使用 `context.WithCancelCause`/`context.Cause` 与哨兵：`ErrSubAgentTimeout`、`ErrSubAgentCancelled`、`ErrSubAgentShutdown`、`ErrProcessExited`、`ErrRPC`；错误链展开到 `ErrorCauses`（最多 16 层），`Status`/`ErrorClass` 明确区分。
- **保留 partial/report**：`runChild`、`RunSubAgentOncePersisted`、process RPC 失败/取消路径也必须返回已产生的 final/partial text；保存子 session 失败写入 `ErrorClass=persist`（status=failed 并保留 report）；`saveErr` 不再忽略。
- **大小与模型可见顺序**：`Report` 上限 256 KiB（`ReportBytes`/`ReportTruncated`）；`StderrTail` 32 KiB；`Error` 8 KiB；`Stack` 8 KiB；outcome JSON ≤ 512 KiB；完整内容留在子 session/log。模型文本顺序：`status/errorClass` → agent/mode/isolation → `outcomeId/toolCallId/jobId` → error/errorCauses → stopReason/errorMessage → childSessionId/logDir/logPath/sessionPath/command/childPid/exit/signal/RPC code/stderr摘要 → partial report（截断标记），确保 executor 100k head/tail clip 保留关键字段；成功报告保持原格式，`Details` 始终带完整 outcome。
- **脱敏**：新增 `internal/redact` 提供确定模式（Authorization/Bearer、x-api-key、sk-/ghp_/AKIA/AIza token、URL key/token/signature/secret 查询参数、env `*_KEY=`、PEM 私钥），应用日志、stderr、error、outcome；不记录完整 prompt/assistant 正文（仅长度/hash/摘要）。`Durable:false` 时 `PersistError` 记录原因。
- Outcome 同时用于 sync 结果、`task_output` 失败结果（`IsError:true` + outcome）、follow-up 文本和 durable inbox。

### 3.4 原子投递事务、durable inbox 与并发契约

#### 3.4.1 Durable storage（per-run 源会话）

- 目录：`SubAgentOutcomeStore` 使用当前 `session.SessionStateBase(sessionStoreDir, parentSessionID)`（当前实现 `<sessionStoreDir>/state/<sessionID>`，不依赖未来 C9 v4）；不可用/符号链接/创建失败时降级进程内 store：`Durable=false`、`PersistError=原因`、仍保留内存 outcome 并记 diag/日志（不静默丢）。
- `subAgentRun` 在派发时捕获不可变 `OriginSessionID`、`OriginStateBase`、`*SubAgentOutcomeStore`；共享 `SubAgentJobs` 持有 `stores map[sessionID]*SubAgentOutcomeStore`/索引；completed run 只写自己的 origin store。host watcher/`task_output`/`session_log` 以当前 binding session ID + owner scope 解析对应 store；`/new` 不迁移旧 pending，`/resume A` 从 A store 恢复 pending。
- 文件布局：`tentative/<outcomeID>.json`（仅 process child 崩溃保险）、`pending/<outcomeID>.json`、`reserved/<outcomeID>.lease`、`delivered/<outcomeID>.json`；索引由文件名/目录扫描建立（`jobID/toolCallID -> outcomeID`，启动重建）；schema `Version:1`。
- 写入：目录 `0o700`、文件 `0o600`，拒绝 symlink/非目录（复用 A1 `os.Root`/no-follow 辅助）；临时文件写入 → fsync file → rename 到目标（no-replace）→ fsync 目标目录（`syncDirRoot`）；pending→delivered 同理 rename + fsync 两目录。同一 OutcomeID 幂等；损坏文件跳过并记录日志/`diag`，不阻塞启动。
- **lease**：`reserved/<id>.lease` JSON `{Version, OutcomeID, LeaseToken(随机128位), OwnerPID, OwnerInstance, ReservedAt, ExpiresAt}`；通过 `O_CREATE|O_EXCL` 原子获取；Commit/Release 必须校验 LeaseToken；过期/owner 进程已死（启动或周期扫描，使用跨平台 lock/heartbeat 判定）时回收 lease 回 pending。lease 获取/提交 I/O 不得在 `stateMu`/`SubAgentJobs.mu` 内执行。
- **持久化失败**：`Finish` 持久化失败 → `Durable=false`、`PersistError`、内存保存并广播（仍可投递当前进程），日志记录；不得假装 durable 已写。
- **双写合并**：child 只写 `tentative/<id>.json`；父 transport 成功后读取 tentative，按 3.7 的确定性字段优先级合并 child 字段（session/partial/stop/error/provider）与父字段（command/pid/exit/signal/RPC/stderr/logPath），由父原子写入权威 `pending/<id>.json` 并删除 tentative。child 崩溃未返回 RPC 时，父以已有 tentative + process 元数据合成 pending；启动恢复也把遗留 tentative 提升为 pending（保留 child 字段，process 字段空）。仅父写 pending/delivered，删除“verify equal or keep first”。

#### 3.4.2 Delivery transaction API 与 durable commit

新增 runtime 类型/loop seam（保留旧 seam 兼容未迁移调用方）：

```go
type DeliveryBatch struct {
    Messages   []agentcore.AgentMessage
    OutcomeIDs []string
    LeaseToken string
    // Appended marks the in-memory append; Release is called if the loop exits
    // before append; DurableAck is called by the driver AFTER the parent session
    // write succeeds (or immediately after append when Durable=false).
    Appended func()
    Release  func()
    DurableAck func()
}

type RunConfig struct {
    ReserveSteeringMessages func(ctx context.Context, agentCtx *agentcore.AgentContext) *DeliveryBatch
    ReserveFollowUpMessages func(ctx context.Context, agentCtx *agentcore.AgentContext) *DeliveryBatch
    OnToolResultsAppended   func(ctx context.Context, agentCtx *agentcore.AgentContext, results []agentcore.ToolResultMessage)
    // OnMessagesPersisted is called by each driver after its durable session save
    // succeeds (BeforeCompaction save or end-of-run save); it commits outcomes for
    // every persisted UserMessage/ToolResultMessage with OutcomeID.
    OnMessagesPersisted func(ctx context.Context, msgs agentcore.MessageList)
}
```

- `DeliveryBatch` 流程：
  1. `Reserve*` 从源 store 获取 lease，返回待交付消息与 OutcomeIDs；不移动文件到 delivered。
  2. loop 把消息 append 到 `agentCtx.Messages` 并 `record`；随后调用 `Appended()`（标记内存已追加、lease 保持，outcome 状态为 pending/committing）。若 append 前 panic/abort/取消 → `defer Release()` 释放 lease。
  3. driver 的 durable save 成功后调用 `OnMessagesPersisted`；它扫描传入消息的 `UserMessage.OutcomeID`/`ToolResultMessage.OutcomeID`，核验 lease token/owner 后把对应 outcome 原子移动到 `delivered/` 并释放 lease。无 durable session（`Durable=false`）时 driver/loop 在 append 成功后立即调用 `DurableAck`。
  4. 若 session save 失败/崩溃在 append 后、delivered 前：pending 仍在；重启时加载 pending，扫描**完整 session JSONL（含压缩前所有 entry，不只看 active context）**中所有 OutcomeID，若已存在则直接标 delivered（去重）；否则重新投递。该 at-least-once + full-history dedupe 保证不丢，且不会重复注入已持久化的报告。
- **sync tool result / task_output**：`SubAgentTool`/`TaskOutputTool` 生成 outcome 后写入 `AgentToolResult.OutcomeID`（非 Details）；executor 在 `AfterToolCall` 之后把它复制到 `ToolResultMessage.OutcomeID`（`AfterToolCall` 不能覆盖该字段）；loop append/record tool results 后调用 `OnToolResultsAppended` 标记内存提交（lease 保持），driver 持久化成功后 `OnMessagesPersisted` 才 durable delivered。`TaskOutputTool` 自身不直接 mark delivered。
- **driver 持久化点**：agenthost 在 `BeforeCompaction` 的 `h.persist()` 与 pump 结束时持久化后调用；REPL 在 `PersistTurnErr`/compaction 持久化后；headless 在 `headlessBeforeCompaction` 与结束 `hs.persist` 后；goal/btw/SDK 通过 `run.NewConfig` 安装同一 `OnMessagesPersisted`（SDK 无持久化则 `Durable=false` 立即 commit）。每个 driver 测试必须断言该回调被调用；缺失时 outcome 保持 pending（可恢复，不丢）。
- **lease 获取/Commit 的锁与 I/O 顺序**：禁止在 `stateMu` 或 `SubAgentJobs.mu` 内做 outcome store 文件 I/O。锁顺序只允许 `stateMu → SubAgentJobs.mu` 的短内存快照；outcome store 使用独立 mutex 且绝不反向调用 host/jobs 回调。`Finish`/`Commit` 在 jobs.mu 下只更新内存状态，persist/fsync 在锁外做，完成后再短锁发布/broadcast；host watcher 采用 3.5 的两阶段检查（不持 stateMu 做磁盘 I/O）。
- **幂等去重**：`OutcomeID` 写入 `UserMessage.OutcomeID`/`ToolResultMessage.OutcomeID`（`omitempty`，旧 reader 忽略，session JSONL 向后兼容）；`Origin=subagent_report` 仍持久化；commit 前失败重投，已 persisted 的消息通过 OutcomeID 扫描去重；显式 `task_output` 重读 delivered 记录仍返回结果但不重复注入。

### 3.5 前端能力矩阵、空闲投递与 busy 主 agent

用户已确认的能力矩阵：

| 前端 | 空闲自动运行 | 说明 |
|---|---|---|
| 本地 TUI（`cmd/pigo` 本地 agenthost） | `AutoIdle` | `cmd/pigo` 本地交互装配显式设置；关闭/取消/cap 受 3.6 约束 |
| REPL | `AutoIdle` | 单主循环 select + 人类输入优先 |
| remote TUI | 仅 owner attached + 服务端显式 opt-in `AutoIdle` | 无 owner 或未 opt-in 时 `Deferred`；owner detach 后停止自动运行；不改公共手shake/wire |
| ACP | 始终 `Deferred`（用户确认的协议例外） | `session/prompt` 严格请求作用域；空闲结果保留 durable pending，在下一次 prompt run 的 steering/follow-up 安全边界投递；不产生未请求 run/模型调用 |
| headless | 无空闲态 | 活跃 run 内按 steering/follow-up 投递；退出后 pending 保留 durable，供后续 resume/查询 |
| direct SDK / 无 host | `Durable=false` 内存投递 | 无 session store 时在 append 后立即 commit；明确不承诺跨进程恢复 |

- host 配置：`agenthost.Spec.SubAgentDelivery`（`Deferred` 默认 / `AutoIdle` 仅显式）；`cmd/pigo` 本地 TUI 设 `AutoIdle`；ACP 工厂强制/保持 `Deferred`；hostserver 默认 `Deferred`，仅在服务端显式 opt-in 且 `ownerAttached()` 为真时允许 `AutoIdle`，detach 后 watcher 不再启动新 run（已在运行的可取消）。remote TUI 启用需单独服务端 opt-in；不修改公共 ACP/host wire schema。
- **Synthetic origin/API**：`QueuedPrompt` 增加内部 `Origin string`、`OutcomeIDs []string`；`RunInput{Prompt, Content, Origin, OutcomeIDs}`；pump/drain/REPL 把 Origin 写入 `UserMessage.Origin`（`subagent_report`）、OutcomeID 写入 `UserMessage.OutcomeID`。synthetic report 默认绕过 `UserPromptSubmit` 交互 hook（避免无人值守 hook 阻塞/重试），仍走正常 loop、工具、持久化/rewind。
- **agenthost/TUI AutoIdle 两阶段 watcher**：session 生命周期 completion watcher（随 host 创建/关闭；reload 不重复）。收到 changed 后：
  1. `stateMu` 短锁检查 `closing/run/maint/gate/shell/reporting/owner/session`，捕获 idle generation token + 当前 binding session/store；不在锁内读盘。
  2. 释放 stateMu，在 outcome store 获取 lease/reserve 当前源会话的 pending outcomes（fsync 在锁外）。
  3. 再取 stateMu 校验 generation 未变（无 Submit/Cancel/Close/session switch），未变则创建 synthetic `QueuedPrompt` 启动 run；否则 Release lease 并重试/退出。Close/Cancel/Submit 递增 generation 并唤醒 watcher；不持 stateMu 做 I/O。
  4. pump 在 synthetic user message append+persist 之后通过 `OnMessagesPersisted` commit；hook 拒绝/启动被拒/Close 在 append 前 Release。
- **REPL**：`runREPL` 主循环 select `localCh` 与 `SubAgentJobs` completion signal；严格人类输入优先（先非阻塞检查 localCh，若有输入先处理人类）；否则当 pending outcome 存在时 reserve 并 `streamRunInput`（Origin=subagent_report）自动运行，打印 `[subagent report]` 标记，走同一 persist/rewind；reader goroutine 阻塞输入时仍能被 completion signal 唤醒；auto-run 被 Ctrl-C 取消且未 commit → Release，不自动重试；run 进行中的完成由 reserve steering/follow-up 处理。
- **busy 主 agent**：不打断正在流的 assistant/tool 调用；在每个 tool batch 后的 steering 安全边界注入一个合并 outcome 批次（人类 steering/队列优先）；若无 tool call 则在 inner loop settle 的 follow-up 边界注入。测试 busy tool loop 在安全边界收到。
- **保留的 Deferred 语义**：ACP/未 opt-in remote/ownerless 的 pending outcome 留在源会话 durable inbox；下一次 prompt run 的 steering/follow-up 以 synthetic 消息投递（避免额外 run），或用户显式 `task_output` 读取；`/new` 不投递旧 session outcome，`/resume` 恢复。

### 3.6 自动运行防循环/失败策略

- 所有 pending outcomes 合并成一个 synthetic run；同一时间最多一个自动 run。
- 每个用户 prompt turn 后最多 `MaxIdleAutoRuns`（默认 3）连续空闲自动 run；自动 run 再派发 async child 并结束也受该上限约束；达到上限后发布 `Notice`，不再自动启动（pending 保留）。
- 人类 prompt 提交重置计数；用户显式取消自动 run 时禁用后续自动 run 直到下一次人类输入（outcome 保留、autoSuppressed，不自动重试）；启动被拒/Close/session switch 保留 pending。
- 自动 run 使用 host 配置的 Approver；无交互 owner/拒绝即按拒绝；`question` 工具在 `Origin=subagent_report` 的自动 run 中拒绝并返回明确文本，避免无人值守挂起。

### 3.7 Process isolation RPC v2、超时、stderr、日志与双写合并

内部 `subagent/run`（非公共 ACP/host schema；同一 pigo binary self-spawn，保留 v1 字段兼容）：

- `SubAgentRunParams` 增加：`RPCVersion=2`、`OutcomeID`、`ToolCallID`、`JobID`、`ParentSessionID`、`TimeoutMS`、`LogDir`、`LogLevel`、`InboxDir`、`TentativeDir`、`Correlation`；**不传递 `LogShard`**（每进程自己生成 shard）。
- `SubAgentRunResult` 扩展：`Text, PartialText, SessionID, Status, ErrorClass, StopReason, ErrorMessage, ErrorCauses, ReportBytes, ReportTruncated, Durable, LogDir, LogPath, SessionPath, StderrTail, ChildPID`；成功与失败都返回 JSON-RPC result（失败不丢结构化信息）；旧 `Text/SessionID` 字段保留。
- `RunSubAgentOncePersisted`：失败/取消也返回 partial/session/log；`context.WithCancelCause` + `Status/ErrorClass` 区分 timeout/cancelled/shutdown/provider/aborted/persist；`SubAgentSessionRun` 增加 logger/correlation 字段，使 child 日志带 `parent_session_id/tool_call_id/job_id/outcome_id/child_session_id`；保存错误为 `persist` 并保留 report。
- 父侧 `defaultProcessCall`：用带 cause 的 `context.WithTimeout` 全程应用 `spec.Timeout`（启动+RPC）；并发安全有界 stderr ring（32 KiB、脱敏）；记录 command/child pid/exit code/signal/RPC code/logDir/logPath；reap/close 后再构造 outcome；child 只写 `tentative/<OutcomeID>.json`（崩溃保险），父成功后读取 tentative 并按确定性优先级合并：
  - **父覆盖/补充**：command、exit code、signal、RPC code、stderr tail、logDir/logPath、Durable/PersistError；
  - **child 保留**：child session ID、partial/report、stop reason、errorMessage、provider error class；
  - 写权威 `pending/<id>.json` 并删除 tentative；child crash 未回应时父以 tentative（若有）+ process 元数据合成 pending；启动恢复将遗留 tentative 提升为 pending。仅父写 pending/delivered。
- 测试：process 失败/取消/timeout/child crash/stderr 抓取脱敏/child session ID/日志关联/RPC 结构化结果/child-parent 双写字段逐项断言。

### 3.8 标准库 `log/slog` 日志架构（跨进程安全、hermetic）

新增 `internal/logging`：

- **每进程独立目录**：`LogDir` 默认 `$PIGO_HOME/logs`（未设时 `~/.pigo/logs`），但**默认 logger 为 discard，直到 CLI/应用显式 Configure**。每进程独立目录 `<LogDir>/p-<pid>-<startUnixNano>/`，内含 `part-<N>.jsonl`；每 shard 16 MiB 后创建新 part；**每进程只清理自己目录下的旧 shard**，绝不删除其他进程目录。启动/周期扫描可用跨平台 lock/heartbeat 判定 owner 已退出后才回收死进程目录（使用仓库已有跨平台锁辅助；活的进程永不被删，Windows 无共享句柄 rename/unlink 冲突）。
- **进程隔离传递**：RPC 只传 `LogDir`/`LogLevel` 与 correlation，不传 `LogShard`；child 启动后创建自己的 `p-<childPID>-...` 目录/part，并在结果返回 LogDir/LogPath/ChildPID；child 日志通过 correlation 字段可由父 `log_read` 关联。
- **安全创建**：验证 LogDir 为真实目录（`Lstat`，拒绝 symlink/非目录，0700）；文件 0600；`O_NOFOLLOW`/Windows reparse point 拒绝；删除任意 `PIGO_LOG_FILE` 覆盖；不接受日志目录外路径；process child 的 LogDir 由父显式传入且需为受控 root。
- **记录大小**：写入前限制单条 JSON 记录 ≤ 64 KiB；超大字符串字段按 head/tail 截断并附 `truncated`/`field_truncated` 包装（合法 JSON），脱敏后写入；不写完整 prompt/assistant 正文（长度/hash/摘要）。
- **测试注入与生产 bootstrap**：
  - 新增 context logger：`logging.WithLogger(ctx, logger)` / `logging.FromContext(ctx)`；runtime/agenttool/tools 在有 ctx 的路径优先使用 context logger，支持测试局部注入而不改全局、可并发/t.Parallel。
  - 无 ctx 的生产初始化由入口显式调用 `logging.Configure(Config{LogDir,Level})` **每个进程恰好一次**：`cmd/pigo` 各模式（REPL/TUI/headless/ACP/`--subagent-rpc`/`serve`）、hostserver daemon；process child 在 RPC 处理启动时使用参数 LogDir/Level；`logging.L()` 在未 Configure 时返回 discard。测试用 `logging.ConfigureForTest(t, dir)` 安装局部 handler + `t.Cleanup`；全局注入测试不得 `t.Parallel`，优先 context logger；断言未 Configure 的测试不创建 `~/.pigo/logs`。
- **字段**：`component,event,session_id,parent_session_id,subagent,tool_call_id,job_id,outcome_id,child_session_id,mode,isolation,status,error_class,error,duration_ms,attempt,retryable,log_path,pid,seq`；所有 error/stderr 经 `redact`。
- **首期插桩**：subagent `Execute`/`startBackground`/`beginRun`/semaphore/`runChild`/`executeProcess`/`defaultProcessCall`/`RunSubAgentOncePersisted`/`Finish`/outcome 持久化与投递/空闲 wake/auto-run；agent loop `runLoop` 开始/结束/取消/panic/turn、`streamAssistantResponse` 请求/终态/取消（无正文）、`runToolWithRetry` 每次 attempt/错误分类/可重试、`ExecuteToolCalls` 批次/abort、compaction 触发/尝试/失败/安装、session persist 失败。保留 `diag` 做简短非致命提示；日志不写 stdout/stderr。

### 3.9 `log_read` 与 `session_log` 工具契约

只读内置工具，`Safety()==ToolSafetyReadOnly`、`ExecutionMode()==ToolExecutionParallel`，注册 `run.BuiltinTools`（子 agent 可用），纳入 `--allowed-tools`/README/配置参考；输出走 executor 标准预算。

#### `log_read`
Schema：
```json
{
  "type":"object",
  "properties":{
    "lines":{"type":"integer","minimum":1,"maximum":2000,"default":200},
    "min_level":{"type":"string","enum":["debug","info","warn","error"],"default":"info"},
    "scope":{"type":"string","enum":["session","all"],"default":"session","description":"session = 当前会话及后代子会话；无当前会话上下文时 all"},
    "component":{"type":"string"},
    "session_id":{"type":"string"},
    "parent_session_id":{"type":"string"},
    "job_id":{"type":"string"},
    "tool_call_id":{"type":"string"},
    "subagent":{"type":"string"},
    "since":{"type":"string","description":"RFC3339Nano 包含下界"},
    "until":{"type":"string","description":"RFC3339Nano 不包含上界"},
    "max_scan_bytes":{"type":"integer","minimum":1048576,"maximum":67108864,"default":33554432},
    "max_bytes":{"type":"integer","minimum":1024,"maximum":1048576,"default":65536}
  },
  "additionalProperties":false
}
```
- 固定输出为**单一合法 JSON 文档**：`{"meta":{"log_dir":...,"returned":N,"matched":M,"truncated":bool,"scan_truncated":bool,"partial_tail_skipped":bool,"time_min":...,"time_max":...},"records":[{...}]}`。无 records 时 records 为空数组；总 JSON 输出受 `max_bytes` 限制（从最旧记录开始丢弃并更新 meta，meta 自身有界；min 1024 也能构成合法 JSON）。
- 文件扫描：固定 LogDir root（no-follow），启动时快照所有进程目录/文件列表与各自 size，只读到快照 offset；忽略每文件末尾不完整行并置 `partial_tail_skipped`；按记录 `time`/pid/seq 合并排序；超过 `max_scan_bytes` 或时间预算时停止扫描并置 `scan_truncated`（不无界读 512 MiB）。
- 授权：`scope=session`（有 ctx session id 时默认）仅允许当前 session 及其递归 descendant subagent 的 `session_id/parent_session_id/child_session_id` 记录；`scope=all` 或无当前 session 上下文时允许全局运维日志（不返回会话内容）。显式 `session_id` 在 session scope 下必须通过血缘校验。行 JSON 损坏或单行 > `max_bytes` 时输出合法包装 `{"truncated":true,"bytes":N,"sha256":"...","preview":"..."}`，不输出截断的半行 JSON；所有文本经 `redact`（不输出凭据）。

#### `session_log`
Schema：
```json
{
  "type":"object",
  "properties":{
    "session_id":{"type":"string"},
    "job_id":{"type":"string"},
    "offset":{"type":"integer","minimum":0,"default":0},
    "limit":{"type":"integer","minimum":1,"maximum":200,"default":50},
    "tail":{"type":"integer","minimum":1,"maximum":200},
    "format":{"type":"string","enum":["text","json"],"default":"text"},
    "include_tools":{"type":"boolean","default":true},
    "max_entry_bytes":{"type":"integer","minimum":1024,"maximum":1048576,"default":262144},
    "max_scan_bytes":{"type":"integer","minimum":1048576,"maximum":67108864,"default":33554432},
    "max_bytes":{"type":"integer","minimum":1024,"maximum":1048576,"default":65536}
  },
  "additionalProperties":false
}
```
- **授权与无上下文策略**：绑定当前 `agentcore.SessionIDFromContext(ctx)` + 装配时 session store；显式 `session_id` 必须是当前 session 或 header `ParentSession/SubAgent` 递归验证的 descendant；无关/未知拒绝。`job_id` 只解析当前 session 的 durable/live outcome 索引中的 child session；无当前 session 上下文时 `session_log` 返回明确错误（除非当前进程明确提供单一会话的 store 绑定，如 process child 已设 SessionID）。`session_id` 与 `job_id` 二选一，均为空默认当前 session（无上下文则报错）。
- **真正有界流式扫描**（新增 `session.ScanEntriesBounded`，**不复用整行 `readJSONLine` 作为大行跳过实现**）：从 `bufio.Reader` 按固定 32 KiB chunk 读取，维护有界头/尾缓冲；正常 entry 行分块解码，超大行 > `max_entry_bytes` 时继续丢弃 chunk 直到换行（同时校验 C9 64 MiB 上限），记录 `bytes/sha256` 并输出 `{omitted:true,bytes:N,sha256:"..."}`，**绝不分配整条大行**；总读取受 `max_scan_bytes`（默认 32 MiB）和扫描时间预算约束，超限返回 `scan_truncated=true`/`next_byte_offset`；`offset/limit` 从前向扫描游标读，`tail` 从快照 EOF 向前分块扫描最多 `max_scan_bytes`，未达文件开头时标注 `scan_truncated`；`total_hint` 仅在扫描完整已知时给出且 `total_known` 标明。
- 输出：`format=json` 为单一合法 JSON `{"meta":{session_id,agent,parent_session_id,leaf,offset,next_offset,returned,total_known,total_hint,truncated,scan_truncated},"entries":[...]}`，按 `max_bytes` 逐条裁剪并重算 meta，min 1024 仍合法；`format=text` 用 `<session-content untrusted="true" ...>` 明示不可信内容边界。保留失败/取消消息、stopReason/error、tool call/result；`include_tools=false` 过滤 tool 类；已知 credential-shape 内容经 `redact`；非法参数（负 offset、越界、offset/tail 同用等）返回清晰错误。

### 3.10 保留、task_output、会话身份与兼容性

- Outcome 生命周期：`pending` → `reserved`（lease 文件，token/pid/instance/expiry，过期/owner 死亡回收）→ `delivered`（父 session durable 后原子移动并保留）。pending 永不因容量清理（除显式会话删除）；delivered 保留上限（每 session 最多 1000 条或 7 天，按最旧清理，保留 child session/log 引用），超限清理不影响 pending。
- `task_output`：继续支持 job_id 列表/等待/读取；数据来自统一 run/job/outcome；读取已 delivered 仍返回结果（不重复注入）；失败 job 返回 `IsError:true` 结果 + 完整 outcome；按当前 session/owner scope 过滤/解析，跨 `/new` 的旧 session job 不进入新 session 交付（`/jobs` 可按 owner scope/源 session 显示/标记，或仅当前 session；冻结为：`/jobs` 显示当前 session + 当前 owner scope 的 active/background，旧 session 由 `/resume` 查看）。
- OutcomeID/Origin：`UserMessage.OutcomeID`/`ToolResultMessage.OutcomeID`/`Origin` 以 `omitempty` 写入 session JSONL；旧 reader 忽略；compact 不删除磁盘历史；重启去重扫描**完整 session JSONL（含压缩前 entries）**；`session_log` 可显示 Origin/OutcomeID；`task_output`/`session_log job_id` 通过 durable outcome 索引解析 delivered/pending。
- 关闭/重启：Close/REPL exit/headless defer 在停止新 run 后确保 pending durable 已写；Shutdown 取消子 run 的终态写入源 store；进程退出后不自动驱动，但恢复（resume）后主 agent 可收到 pending；ACP Deferred 例外在 README 明确。
- 行为变化记录在 README/CHANGELOG：subagent 不重试；失败结构化 `IsError`；取消/失败投递；`/jobs`/状态栏显示 sync/process；本地 TUI/REPL AutoIdle、remote owner-attached opt-in、ACP Deferred；`log_read`/`session_log` 工具与 `--allowed-tools`；`PIGO_LOG_LEVEL`/日志目录；旧测试若依赖重复尝试、Details ack、跨 session 自动投递需按新契约更新并注明原因。

## 4. 实施批次

### 批次 S1：重试禁止 + 单一 run 生命周期 + outcome/durable inbox/事务 + 详细失败 + slog 基础（含派发/loop 插桩）
1. `ToolRetryPolicy`、`AgentToolResult.IsError/OutcomeID`、executor/loop `OnToolResultsAppended`/`OnMessagesPersisted`；
2. 单一 `subAgentRun`/`beginRun`/`runHandle.Finish`/preflight/panic/nil-safe digest、`/jobs`/`LiveSnapshot`；
3. `SubAgentOutcome`/`ErrorCause`/redact/失败渲染、process RPC v2/超时/stderr/日志 correlation/tentative 合并；
4. durable per-session store/lease/commit-after-persist、delivery reserve/append/commit、full-session dedupe、task_output 结构化失败；
5. `internal/logging` 每进程目录/shard、安全创建、record cap、context logger/Configure bootstrap，插桩 subagent/loop/tool/compaction；driver `OnMessagesPersisted` 接线（agenthost/REPL/headless/goal/btw/SDK）；
6. 测试、文档、独立审查。

### 批次 S2：空闲投递策略 + log_read/session_log + 全量验收
1. `SubAgentDeliveryMode`/AutoIdle watcher 两阶段锁、ACP/remote 默认 Deferred/远端 owner+opt-in、REPL 优先级与 RunInput、busy steering、auto-run 上限/取消；
2. `log_read`/`session_log`（授权/流式扫描/单一 JSON envelope/脱敏/schema/Safety/README）、日志清理与跨进程/Windows/hermetic 测试；
3. 关闭/重启/crash/failpoint/session-switch 矩阵与全量门禁、独立审查。

## 5. 测试矩阵

- **重试**：非重试工具 transient error 只 1 次；`SubAgentTool`/`TaskOutputTool` sync/async/process 失败不重复派发/子 session；afterToolCall 清空/替换 Details 仍只一次 durable ack、不重复注入、不能伪造 OutcomeID；其他工具重试保持。
- **可见性/生命周期**：预检失败、信号量排队、session open、process spawn、运行、finalizing、panic、取消各阶段唯一 active 行；`/jobs`/`LiveSnapshot` sync/process 等待可见；async 不重复；RunID 冲突拒绝；digest nil 安全。
- **投递/durable commit**：crash/failpoint 矩阵覆盖 reserve→append→Appended→parent session save→durable commit→pending→delivered rename；sync/steering/follow-up/AutoIdle/task_output 各路径；append 前 abort/panic release 且仍 pending；append 后 save 前崩溃 → resume full-session OutcomeID dedupe；append 后 save 后崩溃 → delivered；无 session `Durable=false` 立即 commit；lease 过期/竞争消费者/owner 校验。
- **会话切换/store 所有权**：A 启动 child → `/new` B → child 完成（写 A store，不注入 B）→ `/resume A` 恢复 pending/投递；A child 完成于 `/resume B` 后回到 A；`task_output`/`session_log` 权限；A→B→A 的 `/jobs`/owner scope。
- **并发/锁**：watcher/Finish/Commit/Close/Cancel/Submit/会话切换 barrier 测试；验证 stateMu/SubAgentJobs.mu 内无 fsync/磁盘 I/O；锁顺序无死锁；重复 Commit 幂等；lease 释放。
- **process/双写**：超时全程生效；stderr 捕获/脱敏/大小；退出码/signal/RPC code；child crash-before-RPC 与正常失败双写：父字段覆盖/child 字段保留逐项断言；tentative 恢复；显式 LogDir/correlation，不依赖 PIGO_HOME；`log_read` 按 parent_session/tool_call/job/outcome 关联 child 日志。
- **前端**：本地 TUI/REPL AutoIdle 自动运行、Origin/OutcomeID 持久化、rewind、取消抑制、上限/递归 async 停止、审批/question 不挂起、人类输入优先级；remote TUI 仅 owner attached + 服务端 opt-in，detach 后无 unsolicited run；ACP 始终 Deferred（无未请求 run/无额外 provider 调用，下一 prompt 收到 pending）；ownerless 无自动 run；busy tool loop 在安全边界收到；多个 outcome coalesce。
- **日志**：slog JSON 可解析；多进程目录/shard 并发写；每进程只清自己；死 owner 回收需锁；活进程文件绝不被删；record >64KiB 截断合法 JSON；安全目录/symlink/no-follow/权限；默认 discard 不创建 ~/.pigo/logs；Configure 各入口一次；context logger 并发测试无全局竞争；脱敏模式；快照/partial tail/rotated part；log_read 单一 JSON 解析、过滤、scan budget、超行包装；session_log 64 MiB entry 流式跳过不分配整行、max_scan 截断、tail/offset、tiny max_bytes 合法 JSON、lineage 拒绝/descendant 允许、无 session 上下文错误、JSON/text 不可信边界、脱敏、compaction 后 OutcomeID dedupe。
- **门禁**：`gofmt`、`go build ./...`、`go vet ./...`、`git diff --check`、`GOOS=windows go vet ./...`、`bash .github/scripts/selftest.sh`、`go test -race -count=1 ./...`；关键包 `-count=5`；不削弱既有断言（行为变更处记录原因并更新）。

## 6. v2 复审 B1–B9 与首轮 F1–F13 处置索引

| Finding | 处置位置 |
|---|---|
| B1 ACP/remote idle | §2、§3.5 用户确认策略表：本地 TUI/REPL AutoIdle；remote 仅 owner attached + 服务端 opt-in；ACP 明确 Deferred 例外 |
| B2 commit 先于 durable persist | §3.4.2 reserve/append/Appended → driver `OnMessagesPersisted` durable commit；§3.10 full-session OutcomeID dedupe；crash/failpoint 矩阵 |
| B3 共享 registry 会话切换/store | §3.2/§3.4.1 per-run 不可变 OriginSessionID/StateBase/Store + per-session map；§3.10 `/new`/`/resume`/task_output 作用域 |
| B4 锁与 I/O 顺序 | §3.4.2 锁契约（不在 stateMu/jobs.mu 内 I/O）+ §3.5 watcher 两阶段 generation token |
| B5 日志清理/LogShard/测试注入 | §3.8 每进程目录只清自己、死 owner lock 回收、删除 LogShard、context logger + Configure 入口清单、64KiB 记录上限 |
| B6 session_log 扫描/预算/信封 | §3.9 真正 chunk 流式跳过超大行、max_scan_bytes/时间预算、单一 JSON envelope、log_read scope/scan budget |
| B7 mutable Details ack | §3.1/§3.4.2 `AgentToolResult/ToolResultMessage/UserMessage.OutcomeID` 非 Details，`OnMessagesPersisted` 校验 lease/ID |
| B8 lease/Durable schema | §3.3 `Durable/PersistError`；§3.4.1 reserved lease 文件/token/expiry/owner reclaim；测试 |
| B9 child/parent 双写 | §3.4.1/§3.7 child 只写 tentative，父权威合并优先级并写 pending；tentative 恢复测试 |
