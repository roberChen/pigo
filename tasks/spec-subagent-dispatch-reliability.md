# Sub-agent 派发可靠性、终态交付与日志可观测性方案（v2）

> 状态：设计稿 v2（已按首轮 Kimi 设计审查 F1–F13 修订，待复审）
> 范围：`runtime` sub-agent 派发/执行/交付、`agenttool` 工具重试与结果语义、`agenthost`/`repl`/`tui`/ACP/remote host 空闲投递、`log/slog` 日志基础设施与日志查询工具。
> 约束：不改变既有 ACP/host 公共 wire schema；保持现有 sub-agent session、任务输出、工具边界与信任语义；所有测试 hermetic，不写真实 `$PIGO_HOME`。

## 1. 问题与根因

用户现象：`/jobs` 与状态栏都没有正在运行的 sub-agent，但前台 `task`（sync）仍在等待；其中一种场景是 `task` toolcall 触发了重试，也有其他场景。

已确认代码根因：

1. `agenttool.runToolWithRetry` 对所有工具统一重试 transient error；`runtime.SubAgentTool.Execute` 返回 error 后会再次派发同一 toolcall，造成重复 child、状态覆盖与结果丢失。
2. `/jobs` 只遍历 `SubAgentJobs.List()`（仅 async job）；sync run 从不进入 `jobs` map。状态栏的 `LiveSnapshot` 依赖 `watchChild`，但 `watchChild` 在信号量等待、打开子 session、构建 RunConfig 之后才调用；process isolation 完全不注册 live/job。于是排队/启动/process 等待/重试期间前台 `task` 在等待但 UI 为空。
3. 终态交付存在丢失路径：`deliverCompleted` 对 `runCtx.Err()!=nil` 的 job 直接标 delivered 并跳过（取消/异常不返回主 agent）；`FollowUpMessages` 只在主 run 的 follow-up seam 被调用，空闲时没有驱动；sync child 与父 ctx 绑定，父取消/子失败时结果可能只剩 generic tool error；`TaskOutputTool` 对失败 job 返回裸 Go error，丢失结构细节；process RPC 错误丢失 `SubAgentRunResult` 中的 child session/partial 信息；`spec.Timeout` 未在 process 模式应用。
4. 现有只有 `internal/diag` 的 stderr 诊断，无结构化运行日志与查询工具。

## 2. 冻结的设计决策

- **重试禁止**：触发 subagent 的 `SubAgentTool`（通用 `task` 与所有命名 agent tool）以及 subagent 控制面 `TaskOutputTool` 永不重试；工具层通过 `ToolRetryPolicy` 与终态结果错误 `IsError` 双保险。
- **单一权威 run 记录**：sync/async/process 全部使用 `SubAgentJobs` 内同一个 `subAgentRun` 记录；`/jobs`、`LiveSnapshot`、状态栏、`task_output`、outcome inbox 都从它或其持久化投影派生，禁止维护互相覆盖的第二份 live/job 状态。
- **唯一 outcome ID**：`OutcomeID = "out-" + 32位 crypto/rand hex`，与 `ToolCallID`/`JobID` 分离；`ToolCallID`/`JobID` 只是查找属性，不作为 inbox 主键。
- **投递事务**：所有自动注入（sync tool result、steering、follow-up、idle auto-run、REPL synthetic run、task_output）必须使用 reserve → 消息真正提交 → commit 的原子流程；未 commit 前 abort/release，绝不提前 ack。
- **持久 outcome inbox**：终态先写入会话级 durable inbox（`<sessionStateBase>/subagent-outcomes/`，无 session store 时退化为进程内并明确不承诺跨进程持久），再进入交付/投递；关闭/重启/取消不丢 pending outcome。
- **空闲自动运行按前端能力显式开启**：默认 `Deferred`（只在下次 run 的安全边界投递）；仅本地交互式 TUI / REPL 可开启 `AutoIdle`；ACP 与 remote host 默认/强制 `Deferred`，ownerless 时禁跑。
- **日志**：`log/slog` JSON 日志写入每个进程独立的 shard 文件（禁止跨进程共享单文件轮转）；默认 discard，显式 Configure 后才落盘；所有测试通过 `t.Cleanup` 安装局部 sink。
- **无需改公共 ACP/host wire schema**：新增内部 origin/outcome 字段仅在 `agentcore`/session JSONL 内部持久化，翻译到公共 wire 时保持兼容或省略；process 隔离使用内部 `subagent/run` RPC v2 扩展，不属于公共 ACP/host协议。

## 3. 详细设计

### 3.1 禁止 subagent 派发 toolcall 重试

新增 `agentcore.ToolRetryPolicy`：

```go
type ToolRetryPolicy interface { Retryable() bool }
```

- `agenttool.runToolWithRetry`：读取 `MaxToolRetries` 后，若 `tool` 实现 `ToolRetryPolicy` 且 `Retryable()==false`，强制 `retryCap=0`（只执行一次）；其他工具保持原策略。
- `*runtime.SubAgentTool`、`*runtime.TaskOutputTool` 实现 `Retryable() bool { return false }`。
- `AgentToolResult` 新增 `IsError bool json:"isError,omitempty"`。`agenttool.runTool` 在 `Execute` 返回 nil error 时使用 `result.IsError` 作为工具结果错误标志；`runToolWithRetry` 对 `(result,nil)` 不重试。
- 运行期终态失败由 `SubAgentTool` / `TaskOutputTool` 返回 `AgentToolResult{Content: 详细文本, Details: outcome, IsError: true}, nil`，不再返回裸 Go error，因此不会被 executor 包装成 generic 文本、不会触发重试、不会丢失 Details。早期参数/模式/配置校验错误仍可返回清晰 Go error（同样受 `Retryable()==false` 保护）。
- 任何其他层（runtime subagent、provider transport、session retry）不得对 subagent 派发做重放；provider 自身流重试只影响单次模型请求，不会重新调用 `SubAgentTool.Execute`。

### 3.2 单一权威 active run / job / live 生命周期与可见性

在 `SubAgentJobs` 中用统一 `subAgentRun` 记录替代“sync 仅 live + async 仅 job”的分裂：

```go
type subAgentRun struct {
    RunID          string   // sync: parent tool_call_id；async: job id（仅显示/兼容）
    OutcomeID      string   // 唯一终态 ID
    Agent          string
    Description    string
    Mode           string   // sync | async
    Isolation      string   // goroutine | process
    State          string   // queued | starting | running | finalizing | done | failed | cancelled | timeout
    Activity       string
    StartedAt      time.Time
    FinishedAt     time.Time
    ParentSessionID string
    OwnerScope     any
    RunMarker      *subAgentRunMarker
    ChildSessionID string
    Digest         *subAgentDigest // 可为 nil（process/尚未启动）
}
```

- **唯一 owner**：`SubAgentJobs.beginRun(specInfo)` 生成 `RunID`/`OutcomeID`（async 同时分配唯一 `job-N`；若 registry 重启复用 job 号，OutcomeID 仍唯一），返回 `runHandle`；`runHandle.Finish(outcome)` 用 `sync.Once` 幂等完成：写 durable inbox、更新终态索引、清除 active live、广播 `changed`、写日志。所有调用方用 `defer handle.Finish(...)`，并在 `SubAgentTool`/`startBackground` goroutine/`runChild` 边界 `recover` panic 转为 `ErrorClass=panic` 的 outcome + stack 日志，绝不泄漏 active 行或让进程崩溃。
- **preflight 顺序**：先做所有不产生可见 run 的静态校验（args 解码、mode、`spec.Resolve`、`Isolation`、`Jobs!=nil` for async、process `Model` 非空、`NewRunConfig!=nil` 等），通过后才 `beginRun`；`beginRun` 之后的失败（信号量取消、session 打开、RunConfig、process spawn）全部由 defer Finish 生成 outcome（`cancelled`/`setup`），不泄漏。
- **状态**：registry 创建即 `queued`（记录排队原因，信号量等待在此状态）；开始准备 session/process 为 `starting`；`StartRun`/RPC 发出为 `running`；子 run 结束进入 `finalizing`（保存子 session/构造 outcome/持久化）；Finish 后从 active 视图移除（终态由 outcome/job history 提供）。
- **单一投影**：
  - `LiveSnapshot()` 从 `subAgentRun` 的 active 记录生成；`Digest==nil` 时 tokens=0/blocks=nil（`LiveSnapshot`/`setActivity`/`unwatch` 全部 nil-safe）；process run 显示 activity（`process starting`/`process running`），不伪造 transcript。
  - `FormatJobs`：列出所有 async job（含终态，兼容现有布局）+ active foreground/subagent run（sync/process，含 queued/starting/running/finalizing、mode、isolation、activity、elapsed、description）；running 计数包含 active foreground run；async 行不再与 run 重复（同一权威记录按 `RunID` 去重）。
  - `SubAgentsSnapshot()` 继续使用 `LiveSnapshot()`，自动包含 sync/process/queued 阶段。
  - `task_output` 继续只管理 async job id，但数据来自同一权威记录；`TaskOutputTool` 的列表/等待/结果查询语义保持，错误改为结构化结果（见 3.3）。
- 重复 `RunID` 在 active 期间被 `beginRun` 拒绝（typed error + 日志）而不是替换旧记录；正常顺序复用 ID 在终态后允许。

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
    ChildSessionID  string       `json:"childSessionId,omitempty"`
    ParentSessionID string       `json:"parentSessionId,omitempty"`
    StartedAt       time.Time    `json:"startedAt"`
    FinishedAt      time.Time    `json:"finishedAt"`
    DurationMS      int64        `json:"durationMs"`
    LogPath         string       `json:"logPath,omitempty"`
    SessionPath     string       `json:"sessionPath,omitempty"`
    Command         string       `json:"command,omitempty"`
    ExitCode        *int         `json:"exitCode,omitempty"`
    Signal          string       `json:"signal,omitempty"`
    RPCErrorCode    int          `json:"rpcErrorCode,omitempty"`
    StderrTail      string       `json:"stderrTail,omitempty"`
    Stack           string       `json:"stack,omitempty"`
}
```

- **取消原因区分**：使用 `context.WithCancelCause`/`context.Cause` 与显式 cause 哨兵：
  - `ErrSubAgentTimeout`（`spec.Timeout` 或外层 deadline）、`ErrSubAgentCancelled`（父/用户/关闭取消）、`ErrSubAgentShutdown`（会话 Shutdown）、`ErrProcessExited`（进程退出/信号）、`ErrRPC`（RPC code）；错误链逐层展开到 `ErrorCauses`；`Status` 与 `ErrorClass` 明确区分 timeout/cancelled/shutdown/process/provider/aborted/setup/persist/panic。
- **保留 partial/report**：`runChild`、`RunSubAgentOncePersisted`、process RPC 在失败/取消路径也返回已产生的最终/partial text（不得因 error 丢弃）；保存子 session 的错误写入 `ErrorClass=persist`（若最终 run 成功但保存失败，内容仍成功但 `Error`/详情记录 persist warning，状态按约定为 failed 或 done+warning——冻结为：保存失败使 `Status=failed, ErrorClass=persist`，同时保留 report/partial）。
- **大小与渲染顺序**：
  - `Report` 上限 256 KiB（`ReportBytes` 记真实字节、`ReportTruncated` 标记）；`StderrTail` 32 KiB；`Error` 8 KiB；`Stack` 8 KiB；`ErrorCauses` 最多 16 层；outcome JSON 整体上限 512 KiB。超出时完整内容留在子 session/log，outcome 携带 `ChildSessionID`/`LogPath`/`SessionPath` 指引。
  - 模型可见失败文本按以下顺序，确保 executor 的 100k head/tail clip 仍保留关键字段：`status/errorClass` → agent/mode/isolation → `outcomeId/toolCallId/jobId` → `error` + `errorCauses` → stopReason/errorMessage → childSessionId/logPath/sessionPath/command/exit/RPC/stderr摘要 → partial report（带 truncated 标记）。
  - 成功报告保持原格式；`Details` 始终携带完整结构化 outcome（含成功字段）。
- **敏感信息**：新 `internal/redact`（或 `internal/logging.Redact`）提供确定模式：`Authorization`/`Bearer`、`x-api-key`、`sk-`/`ghp_`/`AKIA`/`AIza...` token、URL `key/token/signature/secret` 查询参数、env `*_KEY=...`、PEM 私钥块；对日志、stderr tail、error message 应用；不记录完整 prompt/assistant 正文（明确只记长度/摘要）。脱敏函数有单元测试，不能只写“不记录凭据”而不实现。
- Outcome 同时用于 sync 结果、async `task_output` 结果（失败返回 `IsError:true` 结果 + outcome）、follow-up 文本和持久 inbox。

### 3.4 原子投递事务与 durable outcome inbox

#### 3.4.1 Durable storage

`runtime.SubAgentOutcomeStore` 位于父会话 state base：`<sessionStateBase>/subagent-outcomes/`（`session.SessionStateBase(sessionStoreDir, parentSessionID)`；C9 v4 迁移/复制时随 stateBase 一起保留；无 session store/无 parent session 时使用进程内 store，并在 outcome `Durable:false` 标明不承诺重启持久）：

- 文件布局：`pending/<outcomeID>.json`、`delivered/<outcomeID>.json`；`delivered` 仅移动原子 rename，保留用于 `task_output`/`session_log {job_id}` 查询；另存 `index.json` 或按文件扫描建立 `jobID -> outcomeID`/`toolCallID -> outcomeID` 索引（文件名包含 outcomeID，重启扫描重建；不依赖内存）。
- 写入：`0o700` 目录/`0o600` 文件，临时文件+fsync+原子 rename（no-replace），拒绝 symlink/非目录 state base（复用 A1 的 `os.Root`/目录安全工具）；schema `Version:1`；同一 OutcomeID 幂等（重复写校验相等或保留首个）。
- 写入时机：任何终态在 `runHandle.Finish` 时先持久化 pending outcome 成功后再广播/投递（持久化失败仍保留内存记录并记 `diag`/日志，但不假装已持久；`Durable:false`/错误记录在 outcome；不能静默丢）。process 隔离时 child 若已拿到 `InboxDir`/`OutcomeID`，也在 RPC 返回前写一次（父写同 ID 幂等，崩溃窗口仍可恢复）。
- 启动/加载：`NewSubAgentJobs`/host/REPL/headless 装配时加载当前 `ParentSessionID` 的 `pending` outcomes（及有界 delivered 索引）；损坏文件跳过并记日志/`diag`；不因坏文件阻塞主流程。
- 会话切换/重命名：outcome 带 `ParentSessionID`；自动投递只对当前 session id（以及无 session id 的直接测试）生效；`/new` 不自动把旧 session 的 outcome 注入新 session；`/resume` 回旧 session 时从 durable pending 恢复投递；显式 `task_output` 仅解析当前 session/owner scope 内的 job/outcome（保持原有直接调用测试可用）；这是有意的行为收紧，需更新相应旧测试。

#### 3.4.2 Delivery transaction API

新增 runtime 层 reservation 类型与 loop seam（保留旧字段兼容未迁移调用方）：

```go
type DeliveryBatch struct {
    Messages []agentcore.AgentMessage
    // Commit is called ONLY after every message was appended to the history and
    // recorded in this run; Release is called if the loop exits/panics before commit.
    Commit  func()
    Release func()
}

type RunConfig struct {
    // existing GetSteeringMessages/GetFollowUpMessages remain for non-subagent callers
    ReserveSteeringMessages func(ctx context.Context, agentCtx *agentcore.AgentContext) *DeliveryBatch
    ReserveFollowUpMessages func(ctx context.Context, agentCtx *agentcore.AgentContext) *DeliveryBatch
    // OnToolResultsCommit runs on the loop goroutine after tool results have been
    // appended to agentCtx.Messages and recorded, before/independent of emit.
    OnToolResultsCommit func(ctx context.Context, agentCtx *agentcore.AgentContext, results []agentcore.ToolResultMessage)
}
```

Loop 规则（`runLoop`/`afterTurn`）：

1. **Steering 边界**（工具批次执行并 append/record tool results 之后、下一次模型请求之前）：优先调用 `ReserveSteeringMessages`；实现先 drain 人类 steering/队列，若有人类消息则返回人类批次（无 outcome reserve）；否则 reserve 最多一个合并 outcome 批次。loop `append → record → Commit`，`defer Release` 处理 panic/abort。旧 `GetSteeringMessages` 在 `ReserveSteeringMessages==nil` 时保持原行为。
2. **Follow-up 边界**（inner loop 自然结束、无 tool call）：优先 `ReserveFollowUpMessages`；顺序为人类 queued prompt → pending outcomes 批次 → 其他 follow-up（schedule/旧接口）；append→record→Commit，abort/panic Release。`WithFollowUpWake` 保留人类输入抢占；reserve 实现需在捕获 changed/wake 后重新检查 pending，避免丢失唤醒。
3. **Sync tool 结果提交**：`SubAgentTool.Execute` 生成 outcome 后把 `OutcomeID` 放入 `Details` 且**不 ack**；loop 在正常 append/record `toolResults` 后调用 `OnToolResultsCommit`，该回调调用 `jobs.AckOutcomesFromResults(results)`（按 Details 中 OutcomeID 从 pending 标 delivered/移入 delivered）。若 loop 在 append 前取消/panic/emit 失败/父 run 消失，outcome 仍是 pending，由下次 follow-up/空闲投递，不丢；若 append 后进程崩溃，durable pending 重启会再投递（at-least-once + 下文 dedupe）。
4. **task_output 结果提交**：TaskOutput 返回的 `Details` 带 OutcomeID(s)，同样通过 `OnToolResultsCommit` 在结果真正进入主历史后才 ack；`TaskOutputTool` 本身不直接改 delivered。
5. **幂等/去重**：`OutcomeID` 写入合成报告消息的稳定前缀/内部字段（`UserMessage.Origin=subagent_report` + `OutcomeID` 可选内部字段或固定 `outcome-id:` 行，冻结为 `UserMessage` 新增 `OutcomeID string json:"outcomeId,omitempty"`）；加载 session/恢复时扫描已有 origin=subagent_report 的 OutcomeID，把其 pending inbox 记录标 delivered，避免 crash/retry 后重复注入。显式 `task_output` 重读已 delivered 记录仍返回相同结果但不重复注入。
6. 所有生产 driver（`run.NewConfig`、agenthost、REPL、headless、goal、btw、SDK）必须安装 `Reserve*` 与 `OnToolResultsCommit`；直接使用 runtime 的调用方若传入 Jobs 但未安装，测试/文档明确 outcome 保留 pending（不会静默丢）。

### 3.5 前端能力矩阵、空闲投递与 busy 主 agent

新增 host 配置（内部 additive，公共 ACP/host wire 不变）：

```go
type SubAgentDeliveryMode int
const (
    SubAgentDeliveryDeferred SubAgentDeliveryMode = iota // 默认/ACP/remote：只在下次 run 安全边界投递
    SubAgentDeliveryAutoIdle                               // 仅本地交互前端显式开启
)
```

`agenthost.Spec.SubAgentDelivery` 默认 `Deferred`；`cmd/pigo` 本地 TUI 装配显式设 `AutoIdle`；ACP 工厂与 remote host server 强制/默认 `Deferred`（不因 host 内部 watcher 启动未请求 run）。`AutoIdle` watcher 仅在 host 空闲且 owner attached 时动作；remote ownerless 会话不启动。`Deferred` 下 pending outcome 保留，ACP 下一次 prompt-scoped run 的 steering/follow-up 会把它作为 synthetic 消息注入（在 prompt 对应 run 内，不产生未请求 run），或用户 `task_output` 显式读取。增加 ACP/remote detach 回归测试：child 完成不产生 unsolicited `RunStarted`/provider 调用，下一次 prompt 可收到 outcome。

**Synthetic origin 与 API**：

- `QueuedPrompt` 增加内部 `Origin string`、`OutcomeIDs []string`；pump/drain 把 `Origin` 写入 `UserMessage.Origin`（`subagent_report`）；公开 ACP/host 翻译不改变 wire schema（AutoIdle 仅本地；若 Remote 以后支持需另审协议）。
- 新增 `RunInput{Prompt, Content, Origin, OutcomeIDs}`；REPL `streamRunInput` 与 host synthetic run 使用它：synthetic report **不触发 UserPromptSubmit 交互 hook**（hook 面向人类 prompt；避免 idle run 被 hook block/无限重试），但仍走正常 loop/工具/持久化/rewind 流程；人类输入仍走原 hook 路径。
- **agenthost/TUI AutoIdle**：session 生命周期 completion watcher（随 host 创建、随 Close 停止、reload 不重复启动）；收到 changed 后 `stateMu` 下检查 `closing/run/maint/gate/shell/reporting/owner`，若可启动且无人类 queue：把当前 jobScope + 当前 ParentSessionID 的全部可投递 outcomes coalesce 成一个 synthetic `QueuedPrompt` 启动 run；先 reserve，pump 在 append+commitCurrentView 后调用 Commit（若 hook/启动被拒绝或 Close → Release）；运行中完成的 outcome 由当前 run 的 steering/follow-up seam 投递，不额外启动。
- **REPL**：`runREPL` 主循环改为 select `localCh`（人类输入）与 completion signal；严格优先级：先非阻塞 drain 人类输入（含 reader 已就绪行），有人类输入则处理人类输入；否则若有 pending outcome 再 reserve 并 `streamRunInput`（Origin=subagent_report）自动运行；打印明确 `[subagent report]` 标记，走同一 persistence/rewind；auto-run 被 Ctrl-C 取消且未 commit → Release，不自动重试（见 3.6）；reader goroutine 阻塞在输入时仍能通过 completion signal 驱动。run 进行中的完成由 reserve steering/follow-up 处理。
- **busy 主 agent**：不打断正在流的 assistant/tool 调用；在每个 tool batch 后的 steering 安全边界注入一个合并 outcome 批次（人类 steering/队列优先），若主 agent 无 tool call 则在 inner loop settle 的 follow-up 边界注入。计划语义为“安全边界尽快”，并有 busy-tool-loop 测试。
- **headless**：无交互空闲态；活跃 run 内按 steering/follow-up 投递（取消/失败也投递）；run 结束后退出前关闭，pending outcomes 保留在 durable inbox 并记录日志，不宣称进程退出后自动驱动。

### 3.6 自动运行防循环/失败策略

- 所有 pending outcomes 合并成一个 synthetic run；同一时间最多一个自动 run。
- 自动运行计数：每个用户 prompt turn 后最多 `MaxIdleAutoRuns`（默认 3）连续空闲自动 run；自动 run 若又派发 async child 并结束，仍受该上限约束；达到上限后不再自动启动，发布 `Notice` 说明 pending outcome 可通过下次用户输入或 `task_output` 获取。
- 人类 prompt 提交时重置计数；用户显式取消自动 run 时禁用后续自动 run 直到下一次人类输入（outcome 保留但 `autoSuppressed`，不自动重试）；启动被拒绝/hook 不触发（synthetic 绕过 human hook）/Close 时保留 pending，不即时循环重试。
- 自动 run 期间遇到 approval/question：使用 host 配置的 Approver；无交互 owner/拒绝时按拒绝处理（不挂起等待）；`question` 工具在 `Origin=subagent_report` 的自动 run 中拒绝并返回明确文本，避免无人值守死锁。

### 3.7 Process isolation RPC v2、超时、stderr 与日志传递

内部 `subagent/run` 协议升级（非公共 ACP/host schema；同一 pigo 二进制 self-spawn，保留 v1 兼容字段）：

- `SubAgentRunParams` 增加：`RPCVersion int`（2）、`OutcomeID`、`ToolCallID`、`JobID`、`ParentSessionID`、`TimeoutMS`、`LogDir`、`LogLevel`、`LogShard`/`InboxDir`（显式传递，不依赖被 scrub 的 `PIGO_*` 环境变量）。
- `SubAgentRunResult` 扩展为结构化终态（成功与失败都返回 JSON-RPC result，不把失败信息丢在 error string）：
  `Text`、`PartialText`、`SessionID`、`Status`、`ErrorClass`、`StopReason`、`ErrorMessage`、`ErrorCauses`、`ReportBytes`、`ReportTruncated`、`LogPath`、`SessionPath`、`StderrTail`、`Durable`；同时保留旧 `Text/SessionID` 字段。
- `RunSubAgentOncePersisted` 在失败/取消路径也返回结构化 result + partial/session/log；使用 `context.WithCancelCause`，区分 `ErrSubAgentTimeout` / `ErrSubAgentCancelled` / `ErrSubAgentShutdown`；保存失败归为 `persist`。
- 父侧 `defaultProcessCall`：
  - 用带 cause 的 `context.WithTimeout` 应用 `spec.Timeout`（含子进程启动/RPC 全程）；
  - 捕获子进程 stderr 到有界、并发安全、脱敏的 ring buffer（默认 32 KiB，头尾保留），不再默认丢弃；
  - 收集 command、退出码、signal、JSON-RPC error code；reap/close 后再构造 outcome；
  - 将 `InboxDir`/`OutcomeID` 传给 child，child 可写 durable outcome；父侧幂等落盘；
  - 子进程日志使用显式 `LogDir`（见 3.8），不依赖 `PIGO_HOME` 环境变量；`log_read` 可按 `ToolCallID/JobID/ParentSessionID/ChildSessionID` 关联。
- 测试：process 失败/取消/timeout/child crash/stderr 抓取与脱敏/child session ID 保留/日志关联/RPC v2 结构化失败，以及 `spec.Timeout` 在 process 模式生效。

### 3.8 标准库 `log/slog` 日志架构（跨进程安全、hermetic）

新增 `internal/logging`：

- **不使用共享单文件轮转**。每个 pigo 进程写自己的 shard：`<LogDir>/pigo-<pid>-<startUnixNano>-<part>.jsonl`；`LogDir` 默认 `$PIGO_HOME/logs`（`PIGO_HOME` 未设时 `~/.pigo/logs`），但 **默认 logger 为 discard，直到 CLI/应用显式 `logging.Configure(Config{LogDir, Level, ...})`**。测试/子库不 Configure 就不会碰真实 home；测试用 `logging.ConfigureForTest(t, dir)` 安装局部 handler 并在 `t.Cleanup` 关闭/恢复（不做会并行竞争的全局 `slog.SetDefault` 变更；生产 `logging.L()` 返回受 mutex/atomic 保护的 logger，测试可注入）。
- 每进程 shard 写满 16 MiB 后在同一进程内新建下一个 `<part>`（`O_CREATE|O_EXCL` 唯一名）；不 rename 其他进程/自己正在使用的文件，Windows 无共享句柄 rename 冲突。每个 shard 默认保留策略（例如最多 32 个/约 512 MiB，按最旧 shard 清理，只删除非当前打开文件；日志清理失败仅 diag）。
- 安全创建：验证 LogDir 是真实目录（`Lstat`，拒绝 symlink/非目录，权限 0700）；文件 0600；`O_NOFOLLOW`/平台等价方式打开（Windows 检查 reparse point / 拒绝符号链接）；不接受可指向日志目录外的任意 `PIGO_LOG_FILE` 覆盖（删除该逃生口；测试通过显式 Config/LogDir；process child 通过参数显式 `LogDir`，但不接受不在受控 root 下的路径）。
- 写入：互斥锁 + 追加 + 立即 flush；每行 `log/slog` JSON（`time`, `level`, `msg`, `pid`, `seq` 本地递增，及调用方字段）。失败降级 discard 一次 `diag`，不影响运行。
- 字段约定：`component`, `event`, `session_id`, `parent_session_id`, `subagent`, `tool_call_id`, `job_id`, `outcome_id`, `child_session_id`, `mode`, `isolation`, `status`, `error_class`, `error`, `duration_ms`, `attempt`, `retryable`, `log_path`, `part`.
- 脱敏：所有 `error`/stderr/字段写入前经 `redact`；不写 API key/Authorization/prompt/完整正文（只记长度/hash/摘要）。
- 首期插桩：
  - subagent：`SubAgentTool.Execute`/`startBackground`/`beginRun`/semaphore/`runChild`/`executeProcess`/`defaultProcessCall`/`RunSubAgentOncePersisted`/`SubAgentJobs.Finish`/outcome 持久化与投递/空闲 wake/auto-run；
  - agent loop：`runLoop` 开始/结束/取消/panic、turn 开始/结束、`streamAssistantResponse` 请求/终态/取消（不含正文）、`agenttool.runToolWithRetry` 每次 attempt/错误分类/是否可重试、`ExecuteToolCalls` 批次/abort、compaction 触发/尝试/失败/安装、session persist 失败；
  - 保留 `diag` 处理用户可见/调试简报；日志不写 stdout/stderr。

### 3.9 `log_read` 与 `session_log` 工具契约

两个只读内置工具，`Safety()==ToolSafetyReadOnly`、`ExecutionMode()==ToolExecutionParallel`，注册到 `run.BuiltinTools`（子 agent 可用），纳入 `--allowed-tools`、README 工具表与配置参考；输出走 executor 标准预算。

#### `log_read`
Schema：
```json
{
  "type":"object",
  "properties":{
    "lines":{"type":"integer","minimum":1,"maximum":2000,"default":200},
    "min_level":{"type":"string","enum":["debug","info","warn","error"],"default":"info"},
    "component":{"type":"string"},
    "session_id":{"type":"string"},
    "parent_session_id":{"type":"string"},
    "job_id":{"type":"string"},
    "tool_call_id":{"type":"string"},
    "subagent":{"type":"string"},
    "since":{"type":"string","description":"RFC3339Nano，包含下界"},
    "until":{"type":"string","description":"RFC3339Nano，不包含上界"},
    "max_bytes":{"type":"integer","minimum":1024,"maximum":1048576,"default":65536}
  },
  "additionalProperties":false
}
```
- 实现：按当前配置的 LogDir 固定 root 安全扫描 shard；启动时快照文件列表+各自 size，只读到快照 offset（不跟随运行中新增/轮转，保证一致快照）；忽略最后不完整行并报告 `partial_tail_skipped`；按记录 `time` 排序（相同时间按 pid/seq），过滤条件后再取最后 `lines` 条；当前目录不可用/未配置时返回明确空结果（不报错）。
- 行超出 `max_bytes` 或 JSON 损坏时，不输出截断的半行 JSON，而输出合法包装对象 `{"truncated":true,"bytes":N,"sha256":"...","preview":"..."}`；总输出超 `max_bytes` 时保留时间上最新的内容并在头部元数据标注 `skipped`/`truncated`；输出头部包含 `log_dir/returned/matched/truncated/partial_tail_skipped/time_range`，正文每行 JSON 可解析；不返回凭据，文本经 `redact`。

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
    "max_bytes":{"type":"integer","minimum":1024,"maximum":1048576,"default":65536}
  },
  "additionalProperties":false
}
```
- 授权：工具绑定当前 `agentcore.SessionIDFromContext(ctx)` + 当前 session store 实例；若给 `session_id`，必须是当前 session 或经 header `ParentSession`/`SubAgent` 递归验证的 descendant sub-agent；无关 session 明确拒绝。`job_id` 只解析当前 session 所属 durable outcome 索引中的 child session；不存在/过期返回明确错误。`session_id` 与 `job_id` 二选一，均为空默认当前 session。
- 分页/流式：不调用 `LoadEntries` 全量加载；新增有界流式扫描 `session.ScanEntriesBounded(ctx, store, id, opts)`（基于 C9 `readJSONLine`，按 `offset/limit/tail/max_bytes/max_entry_bytes` 读取，tail 用有界 ring）；默认输出 64 KiB、最多 200 条，单条 entry 超过 `max_entry_bytes`（默认 256 KiB）时读取并跳过正文，输出 `{omitted:true, bytes:N, sha256:...}` 占位，不加载整条大行；返回 `offset/next_offset/returned/total_hint/truncated/session_id/agent/parent_session_id/leaf` 元数据。
- 非法参数（负 offset、limit/tail 越界、二者同用、无权限）返回清晰错误；`format=text` 输出用 `<session-content untrusted="true" ...>` 等明确边界包裹，提示内容不可信；`format=json` 输出合法 JSON 对象且整体受 `max_bytes` 限制（超限时减少返回条目并标 `truncated`，绝不输出截断的非法 JSON）。对已知 credential-shape 文本做 `redact`；保留失败/取消消息、stopReason/error、tool call/result 细节；`include_tools=false` 过滤 tool call/result。

### 3.10 保留、task_output 与生命周期

- Outcome 记录状态：`pending`（可投递）→ `reserved`（lease：持有者/过期时间）→ `delivered`（移动 delivered/ 并保留索引）；一次性/幂等；lease 过期（持有者崩溃）由下次加载回收回 pending。
- `task_output`：继续支持 job_id 列表/等待/读取；读取已 delivered 的 job 返回保存的结果（delivered 保留），读取失败 job 返回 `IsError:true` 结果 + 完整 outcome 详情；job_id 查找按当前 session/owner scope；不再因 delivered 删除内存/durable 记录；保留上限（每 session 最多 1000 条或 7 天，超出按最旧 delivered 清理并保留 child session/log 引用），pending 永不因容量清理（只可在显式会话删除时清理）。
- 重启/恢复：host/REPL/headless 启动时加载 pending；已存在 session 中 `Origin=subagent_report` 且 OutcomeID 匹配的记录会把对应 pending 标 delivered（崩溃后去重）；`/new` 不投递旧 session outcome，`/resume` 旧 session 恢复 pending；`session_log {job_id}` 通过 delivered/pending outcome 索引解析。
- 关闭：Close/REPL exit/headless defer 在停止新 run 后持久化 pending（不再把取消的 outcome 仅留内存）；Shutdown 取消子 run 产生的终态写入 durable inbox；不承诺进程退出后自动驱动，但保证恢复后主 agent 能收到。

### 3.11 兼容性与文档

- 行为变化（README/CHANGELOG 记录）：subagent 派发不重试；失败以详细结构化 `IsError` 结果返回；取消/失败 outcome 也会投递；`/jobs` 与状态栏显示 sync/process run；自动空闲投递仅本地交互前端启用，ACP/remote 默认延迟到下一次 prompt run；`task_output`/`session_log` 权限与保留规则收紧；新增 `log_read`/`session_log` 工具、`PIGO_LOG_LEVEL`/日志目录说明。
- 公共 ACP/host wire schema 不新增字段；内部 `UserMessage` 可选 OutcomeID 持久化在 session JSONL（向后兼容 omitempty），旧 reader 忽略；README 工具表/`--allowed-tools`/`config.toml.example`/`docs/harness-capability-matrix.md` 同步。
- `AgentToolResult.IsError` 仅内部 agentcore 字段，未设置保持原行为；SDK 公共类型不暴露 internal 类型。

## 4. 实施批次

### 批次 S1：重试禁止 + 单一 run 生命周期 + outcome/durable inbox + 交付事务 + 详细失败（含 slog 基础与派发/loop 插桩）
1. `agentcore.ToolRetryPolicy`/`AgentToolResult.IsError`；executor 非重试与结果错误；
2. 单一 `subAgentRun` 权威记录、`beginRun`/`runHandle.Finish`、panic recover、preflight、nil-safe digest、`/jobs`/`LiveSnapshot` 可见性；
3. `SubAgentOutcome`/`ErrorCause`/redact/失败渲染、process RPC v2/超时/stderr/日志关联；
4. durable inbox、reserve/commit delivery API、loop steering/follow-up、`OnToolResultsCommit`、取消/异常不跳过、task_output 结构化失败；
5. `internal/logging` slog shard 基础设施 + subagent/loop/tool/compaction 插桩；
6. 测试、README/CHANGELOG 初步更新、独立审查。

### 批次 S2：前端空闲投递策略 + REPL/host 集成 + 日志查询工具
1. `SubAgentDeliveryMode`、AutoIdle watcher、synthetic origin/`RunInput`、Deferred ACP/remote、REPL select-wake 与人类输入优先、busy steering、自动运行上限/取消策略；
2. `log_read`/`session_log`（授权、流式、脱敏、schema/Safety/README）、日志轮转/跨进程/Windows/hernetic 测试；
3. 跨前端/关闭重启测试、全量门禁与独立审查。

## 5. 测试矩阵（补充首轮审查要求）

- **重试**：`Retryable()==false` 的 transient error 只尝试 1 次；`SubAgentTool`/`TaskOutputTool` sync/async/process 失败不重复派发/不重复子 session；其他工具重试测试保持。
- **run 生命周期/可见性**：预检失败、信号量排队、session open、process spawn、运行、finalizing、panic、取消各阶段恰好一条 active 行；`/jobs`/`LiveSnapshot` 在 sync/process 等待时非空；async 不重复行；`RunID` 重复拒绝；所有 digest helper nil 安全。
- **交付事务**：loop 在 reserve 后 append 前 panic/abort/emit 失败 → release 且 outcome 仍 pending；append+commit 后去重；sync Execute 返回后 afterToolCall panic/loop 中断 → 不 ack 且可恢复；hook 对 synthetic 不阻塞；人类输入优先于 outcome；busy tool loop 在 tool batch 安全边界收到；task_output 仅在结果提交后 ack。
- **durable/唯一 ID**：重复 `call_1`/`job-1` 跨 run/session 的 outcome 独立；写入 pending→delivered 原子；重启加载 pending、损坏文件跳过、崩溃恢复去重；关闭/取消/失败/timeout/child crash 后 resume 可投递；headless 退出保留 pending；`/new`/`/resume` 作用域测试。
- **前端**：ACP 完成 child 无 unsolicited run/不耗模型调用，下次 prompt 收到 outcome；remote ownerless 不 auto-run；本地 TUI AutoIdle 自动 run 且可取消、持久化、Origin 保持；REPL 人类输入与 completion 竞争优先级、auto-run 取消、Origin/持久化/rewind；auto-run 上限/递归 async 链停止/审批与 question 不挂起；多个 outcome coalesce。
- **process**：超时生效；stderr 捕获/脱敏；结构化 RPC result 保留 partial/session/stop/error/log；child crash/exit/signal/RPC code；显式 LogDir/InboxDir，无 PIGO_HOME 泄漏；log_read 关联字段。
- **日志**：slog JSON 可解析；多进程 shard 并发写/轮转无 rename 冲突/Windows vet；安全目录/symlink/no-follow/权限；默认 discard 测试不触碰真实 home；脱敏模式；轮转/快照/partial tail；log_read 全过滤/界限/非法行包装；session_log 权限/descendant/流式大文件/tail/offset/JSON 合法边界/脱敏/不可信包裹。
- **门禁**：`gofmt`、`go build ./...`、`go vet ./...`、`git diff --check`、`GOOS=windows go vet ./...`、`bash .github/scripts/selftest.sh`、`go test -race -count=1 ./...`；关键包 `-count=5`；不削弱既有断言（行为变更处记录原因并更新测试）。

## 6. 首轮审查 F1–F13 处置索引

| Finding | 处置位置 |
|---|---|
| F1 ACP/ownerless 空闲 auto-run | §2、§3.5 前端能力矩阵；默认 Deferred/ownerless 禁跑；TUI 显式 AutoIdle |
| F2 原子 reserve/commit | §3.4.2 DeliveryBatch/Reserve*/OnToolResultsCommit；synthetic 绕过 human hook |
| F3 durable outcome | §3.4.1 `SubAgentOutcomeStore` pending/delivered/重启恢复/lease |
| F4 outcome ID 冲突 | §2 OutcomeID crypto/rand；§3.3/3.4.1 主键与索引分离 |
| F5 process RPC/log/timeout | §3.7 RPC v2 结构化终态、stderr、Timeout、LogDir/InboxDir |
| F6 日志轮转/安全/测试隔离 | §3.8 per-process shard、安全目录、默认 discard、ConfigureForTest |
| F7 日志工具授权/有界 | §3.9 session 血缘授权、流式 ScanEntriesBounded、redact、schema |
| F8 active run 生命周期/重复 async | §3.2 单一权威记录、handle.Finish、preflight、panic recover、nil-safe |
| F9 REPL/origin/busy 边界 | §3.5 RunInput/Origin、优先级、synthetic hook 绕过、steering 安全边界 |
| F10 失败字段/redact/裁剪 | §3.3 扩展 Outcome/ErrorCauses/cancel cause/大小与文本顺序/redact |
| F11 自动 run 防循环 | §3.6 合并/上限/取消抑制/审批与 question 策略 |
| F12 保留/task_output/会话身份 | §3.10 session 作用域、delivered 保留上限、job 索引 |
| F13 工具契约细节 | §3.9 完整 schema、界限、非法行包装、UTF/JSON/快照/不可信包裹 |
