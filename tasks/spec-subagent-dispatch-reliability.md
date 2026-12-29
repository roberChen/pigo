# Sub-agent 派发可靠性、终态交付与日志可观测性方案

> 状态：设计稿（待独立审查）
> 范围：`runtime` sub-agent 派发/执行/交付、`agenttool` 工具重试与结果语义、`agenthost`/`repl`/`tui` 空闲投递、`log/slog` 日志基础设施与日志查询工具。
> 约束：不改变既有 ACP/host 公共 wire schema；保持现有 sub-agent session、任务输出、工具边界与信任语义；所有测试 hermetic，不写真实 `$PIGO_HOME`。

## 1. 问题与根因

用户现象：

- `/jobs` 与状态栏都没有显示正在运行的 sub-agent，但前台 `task`（sync）仍在等待。
- 场景之一：`task` toolcall 触发了重试；也存在其他场景。
- 要求：触发 subagent 的 toolcall 禁止任何重试；subagent 无论正常结束、异常中断或失败都必须能返回主 agent；主 agent 无论正在等待、正在对话还是空闲都必须最终收到；失败必须带足够详细信息；需要用标准库 `log/slog` 记录并让 agent 查看日志和会话 log。

代码定位出的根因：

1. **工具层自动重试会把派发再执行一次**：`agenttool.runToolWithRetry` 对所有工具统一重试 transient error。`runtime.SubAgentTool.Execute` 返回 error 后，executor 可能再次调用同一个 `task`/命名 agent toolcall，导致重复派发、旧 run 状态被覆盖、部分 run 无人等待或结果丢失。
2. **sync/process run 没有统一进入任务/活动注册表**：
   - `/jobs` 的 `FormatJobs` 只遍历 `SubAgentJobs.List()`（仅 async `subAgentJob`），sync run 从未进入 `jobs` map，因此 `/jobs` 看不到；
   - status bar 使用 `SubAgentJobs.LiveSnapshot()`，但 `watchChild` 在 `runChild` 取得信号量、打开子 session、构建 RunConfig 之后才调用；信号量排队、session 打开、process 启动阶段没有任何 live 条目；
   - process isolation 路径完全不调用 `watchChild` / jobs registry，sync process 等待期间 `/jobs` 与状态栏均不可见。
3. **终态交付存在多条丢失路径**：
   - `SubAgentJobs.deliverCompleted` 对 `runCtx.Err() != nil` 的 job 直接标记 delivered 并跳过，因此取消/中断/异常终态不会返回主 agent；
   - `FollowUpMessages` 只在主 run 的 follow-up seam 被调用；主 run 已结束进入空闲后，新完成的 async child 没有驱动者唤醒主 agent（agenthost 空闲、REPL 等输入时都不触发）；
   - sync child 与父 ctx 绑定；父 ctx 取消/中断或子 run 异常时，失败结果可能只经过 generic tool error 被包装，丢失子 session id、partial report、stop reason、错误链、stderr 等细节；
   - `TaskOutputTool` 对失败 job 直接返回 Go error，经过 `runTool` 被改写为通用 `tool failed: ...`，丢失结构化细节并可能再次触发重试；
   - process RPC 失败只保留单行 error string，缺少子进程 stderr/退出信息/子 session 关联；panic 在 tool executor 层才被吞成通用文本。
4. **日志缺失**：当前只有 `internal/diag` 的非致命 stderr diagnostics，没有结构化、可查询的运行日志；派发、子 run、工具重试、终态交付和空闲唤醒没有可关联的 `session_id/tool_call_id/job_id/child_session_id` 字段。

## 2. 总体设计

### 2.1 禁止 subagent 派发 toolcall 的任何重试

新增 `internal/agentcore` 工具重试策略接口，不引入包循环：

```go
// ToolRetryPolicy lets a tool opt out of the agenttool executor's transient
// error retry loop. Tools that do not implement it keep the existing policy.
type ToolRetryPolicy interface {
    Retryable() bool
}
```

- `internal/agenttool/tool_executor.go` 的 `runToolWithRetry` 在读取 `MaxToolRetries` 后检查工具：
  - 若 `tool` 实现 `agentcore.ToolRetryPolicy` 且 `Retryable() == false`，本次调用强制 `retryCap = 0`，只执行一次；
  - 不改变其他工具的重试策略；`MaxToolRetries < 0` 语义保持。
- `runtime.SubAgentTool` 实现 `Retryable() bool { return false }`。这覆盖通用 `task` 与所有由配置生成的命名 agent tool（它们都是 `*runtime.SubAgentTool`）。
- `runtime.TaskOutputTool` 也实现 `Retryable() bool { return false }`：等待/读取不是幂等瞬时 IO，重试会造成二次阻塞；即使后续将其错误改为结果返回，也保持控制面不重试。
- 派发层的非重试保障是**双保险**：
  1. executor 接口禁止重试；
  2. `SubAgentTool`/`TaskOutputTool` 的运行期终态失败改为 `AgentToolResult{IsError: true}`（见 2.3），`Execute` 返回 `nil` error，走 `(result, nil)` 的“终态不重试”分支，同时保留结构化 `Details`。
- 早期参数/模式/配置校验错误仍返回清晰的 Go error（不触发重试，因为 `Retryable()==false`），避免破坏既有参数错误契约。

### 2.2 统一 active run 注册表与可见性

在 `runtime.SubAgentJobs`（已经是会话级共享注册表）中增加 foreground run 记录，而不是新建另一个生命周期不一致的注册表：

```go
type SubAgentRun struct {
    ID               string   // sync: parent tool_call_id；async: job id
    Agent            string
    Description      string
    Mode             string   // "sync" | "async"
    Isolation        string   // "goroutine" | "process"
    State            string   // "queued" | "starting" | "running" | "finalizing" | "done" | "failed" | "cancelled" | "timeout"
    Activity         string
    StartedAt        time.Time
    ParentSessionID  string
    ChildSessionID   string
    JobID            string   // async only
    OwnerScope       any      // by value/opaque token, 与 job ownerScope 相同
    RunMarker        *subAgentRunMarker
}
```

设计要点：

- `BeginRun(info)` 在 `SubAgentTool.Execute` 解析完 args/mode/spec 后、**任何可能阻塞的动作之前**调用（信号量等待、打开子 session、进程启动之前）；同 ID 已 active 时返回 typed error（日志记录并拒绝重复派发，防止 retry/重复 call 覆盖），不静默替换旧 run。
- 状态迁移：
  - `queued`：等待并发信号量（记录 queued 原因/起点）；
  - `starting`：打开子 session、构建 RunConfig、准备 goroutine/process；
  - `running`：`StartRun` 已启动 / 子进程 RPC 已发出；
  - `finalizing`：子 loop 已结束，正在保存子 session、构造终态、投递；
  - `done|failed|cancelled|timeout`：终态写入 outcome 后从 active 注册表移除（或转为终态快照，供 brief 查询）。
- `live` / `LiveSnapshot`：
  - 每个 active run 都有 live 视图（sync 使用 tool call id，async 使用 job id）；digest 在子 loop 启动前可为 nil，`LiveSnapshot` 对 nil digest 返回 tokens=0/blocks=nil，不 panic；
  - process isolation 也注册 live 条目，activity 为 `process starting` / `process running`，不伪造子 transcript blocks；
  - 子 loop 的 progress 事件仍更新 digest；`unwatchChild` 在终态后移除 live 条目，转入 retired/inspector 逻辑保持现有语义。
- `/jobs` 展示：
  - `FormatJobs` 在现有 background jobs 列表之外，增加 active foreground sub-agent run 行（`mode`, `isolation`, `state/activity`, elapsed, description）；
  - `running` 计数包含 active foreground run；`/jobs running` 显示正在等待/运行的 sync task；
  - 现有 async job 行与失败/完成状态保持兼容；`task_output` 仍管理 async jobs（不改变其 job id/查询语义），但文档明确 `/jobs` 与状态栏包含 sync。
- 状态栏 `SubAgentsSnapshot()` 继续采样 `LiveSnapshot()`，因此自动包含 queued/starting/running/finalizing 的 sync/process child；不再出现“前台 task 在跑但状态栏为空”。

### 2.3 终态 outcome 与详细失败信息

引入不可变终态记录 `SubAgentOutcome`（放在 `internal/runtime`，并作为 tool `Details` 的可 JSON 序列化结构）：

```go
type SubAgentOutcome struct {
    ID                string    `json:"id"`
    ToolCallID        string    `json:"toolCallId,omitempty"`
    JobID             string    `json:"jobId,omitempty"`
    Agent             string    `json:"agent"`
    Description       string    `json:"description,omitempty"`
    Mode              string    `json:"mode"`
    Isolation         string    `json:"isolation"`
    Status            string    `json:"status"`            // done/failed/cancelled/timeout
    ErrorClass        string    `json:"errorClass,omitempty"` // provider/aborted/timeout/cancelled/process/setup/persist/panic
    Error             string    `json:"error,omitempty"`      // full human-readable detail
    StopReason        string    `json:"stopReason,omitempty"`
    ErrorMessage      string    `json:"errorMessage,omitempty"`
    Report            string    `json:"report,omitempty"`     // final text or partial text
    ChildSessionID    string    `json:"childSessionId,omitempty"`
    ParentSessionID   string    `json:"parentSessionId,omitempty"`
    StartedAt         time.Time `json:"startedAt"`
    FinishedAt        time.Time `json:"finishedAt"`
    DurationMS        int64     `json:"durationMs"`
    StderrTail        string    `json:"stderrTail,omitempty"`  // process only, bounded + redacted
    LogPath           string    `json:"logPath,omitempty"`
    SessionPath       string    `json:"sessionPath,omitempty"`
}
```

- 每个终态都构造 outcome：
  - 正常完成：`Status=done`，`Report` 为最终 assistant 文本；
  - assistant 终态 `StopReasonError`：`Status=failed`，`ErrorClass=provider`，保留 `ErrorMessage`、final text/partial、子 session id；
  - `StopReasonAborted`：`Status=failed`，`ErrorClass=aborted`；
  - 上层 ctx cancel：`Status=cancelled`，`ErrorClass=cancelled`，保留已产生的 partial/report；
  - `spec.Timeout` 到期：`Status=timeout`，`ErrorClass=timeout`，保留 partial、错误原因与 elapsed；
  - process JSON-RPC/transport/exit 失败：`Status=failed`，`ErrorClass=process`，包含命令、RPC error code/message、stderr tail、子 session id（若已返回）；
  - session open/save、RunConfig、semaphore 等 setup 失败：`Status=failed`/`cancelled`，`ErrorClass=setup`/`cancelled`；
  - panic：`SubAgentTool`/`runChild` 边界 recover，转为 `Status=failed`、`ErrorClass=panic`，记录 stack（日志），返回可读错误，不把 panic 留给 executor 变成通用文本。
- 详细失败渲染 `formatSubAgentOutcome(outcome)`：
  - 文本包含：agent、mode/isolation、tool_call/job id、status/errorClass、started/finished/duration、stop reason + error message、完整 error chain、child session id、日志路径、partial report（如果存在）、process stderr tail（如果存在）；
  - 成功结果保持现有报告格式，可附加结构化 `Details`（jobId/sessionId/agent/mode/isolation）；不改变成功报告主要语义。
- `AgentToolResult` 增加可选 `IsError bool` 字段（`omitempty`）：
  - `agenttool.runTool`/`runToolWithRetry` 在 `Execute` 返回 nil error 时采用 `result.IsError` 作为工具结果 IsError；
  - `SubAgentTool.Execute` 对运行期终态失败返回 `AgentToolResult{Content: detailedText, Details: outcome, IsError: true}, nil`，因此 executor 不重试、不把内容替换成 `tool "task" failed: ...`；
  - `TaskOutputTool` 失败 job 同样返回 `IsError: true` 结果 + 完整 outcome/details（`job_id`/`job_ids`/`wait` 路径），不再返回裸 Go error；`batchJobResult` 内嵌失败详情。
  - 既有其他工具不使用 `IsError`，零值行为不变。
- 失败信息字段包括 `childSessionId`，主 agent 可以立刻用 `session_log` 查看完整子会话；`logPath`/`jobId`/`toolCallId` 可继续用 `log_read` 查询。
- 敏感信息：日志/outcome 不记录 API key、Authorization header、完整 prompt 默认内容；stderr/log 文本经过统一 credential-shape redaction（复用/host 侧实现）并做大小上限（保留头尾，不丢弃错误分类与关键行）。

### 2.4 终态投递保证：等待、对话中、空闲三种状态

核心原则：**subagent 只要有终态，就必须进入会话级 outcome inbox；投递是显式的、可确认的，不因主 run 取消/结束而丢弃。**

`SubAgentJobs` 增加 outcome inbox：

- 每个终态先写入 `outcomes[id]`（不可变，保留直到 ack/delivered）；`changed` 广播同时覆盖“终态可用”，现有 async job `jobs` map 可继续用于 `task_output` 兼容。
- **取消/异常不再跳过**：删除 `deliverCompleted` 中 `runCtx.Err()!=nil` 的跳过分支；cancelled/timeout/failed 同样生成 follow-up 消息，内容使用 2.3 的详细失败格式。
- **sync 等待路径**：
  - 父 toolcall 仍在等待：`SubAgentTool.Execute` 等待 child 终态，返回结构化结果（成功/失败均含详情）；返回成功即视为本次 tool result 已投递并 ack，避免之后重复注入。
  - 若父 ctx 已取消、父 loop 不再能接收 tool result，或子进程在父退出后仍有终态：outcome 保留在 inbox，由下一次 run 的 follow-up 或空闲 watcher 投递（实现中通过 `ctx.Err()`/提交状态判断，确保不丢也不重复）。
  - `TaskOutputTool` 读取已结束 async job 视为显式投递并 ack（保持现有“读到即已投递”规则）；读取 failed job 也 ack 但返回完整失败详情。
- **async/后台路径**：
  - `FollowUpMessages` 优先投递 inbox 中所有未投递终态（按完成顺序，scope 过滤，owner scope 兼容）；包括失败/取消/超时；**不再等待或要求 job 未取消**。
  - 对仍有 pending 的 async job，保留现有等待/`WithFollowUpWake` 人类输入抢占语义；当 job 结束（任何状态）时广播唤醒并投递。
  - 投递 ack 时机：`FollowUpMessages` 返回消息给 loop 后，loop 在把消息 append 到 `agentCtx.Messages` 时才算真正交付；实现用 `ReserveDeliveries`/`AckDeliveries`（或等价事务）避免“标记 delivered 后 run 取消/append 失败导致丢失”。`task_output` 返回结果后 ack。
- **主 agent 空闲状态投递**：
  - `SubAgentJobs` 暴露只读 completion signal（基于现有 `changed` 广播，例如 `CompletionSignal()` / `WaitCompletion(ctx)`），以及按 scope 取 pending outcomes 的接口。
  - **agenthost / TUI（含远程 host）**：host 启动一个 session 生命周期完成 watcher（随 host 创建/重载维护、随 Close 停止）。收到完成信号后，在 `stateMu` 下检查是否真正空闲（`run==nil && maint==nil && gate不阻塞 && shell==nil && reporting==0 && closing==false`），若空闲且有当前 jobScope 的未投递 outcome，则：
    - 将 outcomes 作为合成 `QueuedPrompt`（`Origin=subagent_report`，显示为后台 subagent 报告，不被误认为人类输入）启动一个自动 follow-up run；模型收到详细报告/失败信息并可继续处理；
    - host 正在运行/维护/对话时不做额外启动，由当前 run 的 `FollowUpMessages` 在安全边界投递；
    - 竞争保护：outcome 先 reserve，pump 提交合成 user message 后 ack；若启动被拒绝/Close，释放 reserve，不丢 outcome；
    - 自动 run 使用 host 的 run/kill/Close 生命周期，可被用户取消；取消后 outcome 仍保留并可下次投递（不重复已提交内容）。
  - **REPL**：保持单线程 line 输入模型，主循环使用 `select` 同时等待本地/远程输入与 `SubAgentJobs` completion signal；空闲时收到未投递 outcome，直接构造合成 follow-up 消息并调用同一条 `streamRun` 路径（打印清晰的 `[subagent report]` 标记、持久化），用户下一次输入在 run 后继续；run 进行中的完成仍由现有 `FollowUpMessages` 处理。
  - **headless**：无“空闲交互态”；一次 run 活跃期间的 follow-up 等待语义保留，并修复取消/失败 job 也投递；run 结束后进程退出前清理/关闭，不再产生“主 agent 仍存在但丢失结果”的情况。关闭时尚未投递的 outcome 尽力写入日志/子 session，供恢复时查询。
- **投递幂等**：每个 outcome 有唯一 ID 和 `delivered`/`reserved` 状态，同一终态不会同时作为 tool result、follow-up 和 `task_output` 重复出现；重复调用 `task_output` 仍可读取已确认结果（兼容现有语义），但不会再次自动注入。

### 2.5 结构化日志（标准库 `log/slog`）

新增 `internal/logging` 包：

- 使用 `log/slog` + `slog.NewJSONHandler`（每行一个 JSON 对象），全局单例通过 `sync.RWMutex`/`atomic.Pointer` 访问；不写 stdout/stderr，避免破坏 TUI 与 machine modes。
- 日志文件：`$PIGO_HOME/logs/pigo.log`（`PIGO_HOME` 未设置时 `~/.pigo/logs/pigo.log`）；目录 0700、文件 0600；环境变量：
  - `PIGO_LOG_LEVEL`：`debug|info|warn|error`，默认 `info`；
  - `PIGO_LOG_FILE`：显式覆盖路径（用于测试/子进程共享 sink）；相对路径拒绝或按默认根解析；
- 写入器：进程内互斥；追加写；简单大小轮转（例如单文件 16 MiB，保留 `.1`，不超过约 32 MiB），每次写入 flush；打开失败不阻塞 pigo，降级为 discard + 一次 `diag.Diagf`（不向 stderr 直接打印）。
- 方便测试：提供 `logging.InstallForTest(t)`/`Reset`（或按 `PIGO_HOME` 重新初始化）并支持并发测试隔离；全局 logger 在测试中可通过 `slog.SetDefault`/注入 handler；生产代码只调用 `logging.L()`。
- 统一字段（强制包含在相关事件）：`component`、`event`、`session_id`、`parent_session_id`、`subagent`、`mode`、`isolation`、`tool_call_id`、`job_id`、`child_session_id`、`status`、`error_class`、`error`、`duration_ms`、`log_path`。
- 安全：不记录 API key/Authorization/凭据；不默认记录完整 prompt/响应正文；错误字符串和 process stderr 做 credential-shape 脱敏与长度上限（保留首尾/关键行）。

首批插桩位置（按用户要求先覆盖 subagent 派发与 agent 运行）：

1. **Subagent 派发/执行**：
   - `SubAgentTool.Execute`：收到调用、解析 mode、spec 解析、重复 ID、BeginRun、完成/失败/取消；
   - `startBackground`：创建 job、owner scope、job id、启动；
   - `runChild`：semaphore queued/granted/cancelled、session open/continue、RunConfig、StartRun、DrainStream 结果、保存 session、终态；
   - `executeProcess` / `defaultProcessCall`：命令/参数摘要（不记凭据）、spawn、RPC 调用、退出/错误/stderr 摘要；
   - `RunSubAgentOncePersisted`：子进程内 run 开始/结束/失败/保存；
   - `SubAgentJobs`：Start/finish/watch/unwatch、outcome 写入、reserve/ack、FollowUpMessages、idle wake、cancel。
2. **Agent loop 运行**：
   - `runLoop`：agent_start/agent_end/cancel/panic、turn_start/turn_end、模型与 provider（不记 key）；
   - `streamAssistantResponse`：请求开始、stream 终态 StopReason/error（不含正文）、取消；
   - `agenttool.runToolWithRetry`：每次 attempt、错误分类、是否可重试、最终结果（尤其 retryable=false 的 subagent 工具）；
   - `agenttool.ExecuteToolCalls`：批次开始/结束、aborted；
   - `runtime` auto/manual compaction：触发、尝试、失败/永久失败、安装；
   - 各前端 session 持久化失败/成功摘要（不记消息正文）。
- 与 `diag` 分工：`diag` 继续负责用户可见/调试的简短非致命提示；slog 负责结构化操作日志与故障溯源；日志不替代现有 stderr/stdout 输出契约。

### 2.6 Agent 查看日志与会话 log 的工具

新增两个只读内置工具（遵循 lowercase_underscore；注册在 `run.BuiltinTools`，子 agent 也可用；加入 `--allowed-tools` 文档与 README 工具表）：

1. **`log_read`**：查询结构化运行日志（`$PIGO_HOME/logs/pigo.log` 及轮转文件）
   - 参数：`lines`（默认 200，最大 2000）、`level`（最低级别）、`component`、`session_id`、`job_id`、`subagent`、`since`（RFC3339 或相对时长）、`until`、`max_bytes`（默认 64 KiB，上限 1 MiB）；
   - 语义：从新到旧或旧到新？明确为“返回最后 N 条匹配的格式化/JSON 行，保持时间顺序”，响应头给 `matched/returned/truncated/log_path/time_range`；超 `max_bytes` 按最旧优先截断并明确标记（不静默丢）；不跟随文件、不支持写。
   - 安全/权限：只读工具，不读取凭据；对结果做 secret redaction；不得跟踪符号链接或越出日志根目录；不存在日志文件时返回明确空结果而非 error。
2. **`session_log`**：读取持久化会话（含 subagent session）的完整可读记录
   - 参数：`session_id` 或 `job_id`（job_id 从 outcome 解析子 session id）、`offset`/`limit`（按消息条目分页）、`tail`（最后 N 条，与 offset 互斥）、`format`（`text` 默认 / `json`）、`include_tools`（默认 true）；
   - 语义：通过 `session.Store` 读取 active branch（`LoadPath` / `LoadEntries` 保持顺序），输出每条消息的 timestamp、role、origin、stopReason/error、tool call/result、文本/thinking 摘要（大内容有界裁剪并保留 artifact/详情指引）；支持读取隐藏的 subagent session（它是父 session 的直接子会话）；保留完整错误与状态，不把失败消息当空输出；返回 `session_id/agent/parent_session_id/leaf/total/returned/truncated` 元数据；
   - 安全/权限：只读，按 id 校验（`ValidateID`），不遍历任意目录，不返回凭据；内容可能含用户数据，工具输出走 executor 标准预算。
   - 可选辅助：`log_read` 支持按 `tool_call_id`/`child_session_id` 过滤；`task`/`task_output` 失败结果附带 `log_path` 与 `childSessionId`，主 agent 可直接用两个工具继续排查。

### 2.7 兼容性与行为变化

- `AgentToolResult` 新增 `IsError` 字段仅内部/向后兼容；未设置时保持现有行为。若公共 SDK/ACP wire 不暴露内部类型，不改变外部 schema。
- `/jobs` 新增 active foreground subagent 行，是用户可见行为增强；原有后台行/格式保持；相关 golden/测试按新行更新，不削弱既有断言。
- 取消的 async job 现在会作为失败/取消报告投递（以前被跳过）；这是用户要求的有意行为变更，需在 README/CHANGELOG 说明。
- subagent 失败不再自动重试，也不再用 generic `tool failed` 包装替换细节；旧测试若断言“重复尝试”或特定 error 文本需按新契约调整，并记录原因。
- 空闲自动 follow-up run 会出现在 REPL/TUI/agenthost 的 run 生命周其中（RunStarted/Done/持久化），用户可取消；不将报告伪装为人类输入（UserMessage.Origin 保持 `subagent_report`）。
- 日志文件默认产生在 `$PIGO_HOME/logs/`；未启用/目录不可写时降级而不影响运行；测试使用临时 `PIGO_HOME`，不触碰真实日志。
- C9 session 64 MiB 行上限不受本次改动影响；日志不是 session 行，单独轮转。

## 3. 实施批次

### 批次 S1：重试禁止 + 统一 run/outcome + 详细失败 + 等待/异步交付（含 slog 基础与派发/loop 插桩）
1. `agentcore.ToolRetryPolicy`、`AgentToolResult.IsError`；`agenttool` executor 支持非重试工具与结果错误；
2. `SubAgentTool`/`TaskOutputTool` 禁止重试；同步/process/async 统一 `BeginRun`/active 注册、`SubAgentOutcome` 构造与详细失败渲染；
3. `SubAgentJobs` outcome inbox、取消/失败不跳过、reserve/ack、async follow-up 投递；`/jobs`/`LiveSnapshot` 显示 sync/process run；
4. `internal/logging` slog 文件日志基础设施，先插桩 subagent 派发/执行与 agent loop/工具重试关键路径；
5. 回归测试与独立审查。

### 批次 S2：空闲投递 + 日志查询工具 + 文档
1. `SubAgentJobs` completion signal，agenthost/TUI 空闲自动 follow-up run，REPL idle select-wake；headless 终态清理；
2. `log_read`、`session_log` 工具注册、安全边界、README/`config.toml.example`/CHANGELOG/状态文档；
3. 跨前端测试、日志轮转/脱敏/分页/大内容测试、全量门禁与独立审查。

> 如果 S1 审查认为范围过大，可按“重试+可见性+终态交付”和“slog+日志工具”拆成两个独立审查提交；本文件先冻结跨两者共享的类型与不变量。

## 4. 测试清单

### 4.1 重试禁止
- `runToolWithRetry`：未实现策略的 transient 工具仍重试；实现 `Retryable()==false` 的工具失败只调用一次（attempts=1），即使错误为 `context.DeadlineExceeded`/`ECONNRESET`；
- `SubAgentTool`/`TaskOutputTool` 的静态/行为测试；sync/async/process 派发失败不产生重复 run、不重复写子 session；
- 既有其他工具重试测试保持通过。

### 4.2 可见性（`/jobs` + 状态栏）
- sync goroutine 子任务在 semaphore 排队、session 打开、运行中、finalizing 阶段均出现在 `/jobs`（含 running 计数）与 `SubAgentsSnapshot`/`LiveSnapshot`；
- sync process 子任务等待 RPC 时同样出现，activity/状态正确；
- async 任务行为不回归；重复 active ID 被拒绝并有日志；
- 任务终态后 active 行移除，失败/完成结果仍可查询/投递；`/jobs` 现有 golden/测试更新（不削弱）。

### 4.3 终态交付
- 正常 async 完成：忙时 follow-up、空闲 agenthost/TUI auto-run、REPL idle wake 三种路径均把报告送回主 agent；不重复注入；
- 失败/异常/超时/取消（父取消、session shutdown 以外的用户显式取消、child timeout、process crash）均产生 outcome 并返回主 agent；取消不再被 `deliverCompleted` 跳过；
- 失败详情包含 status/errorClass/error chain/stopReason/errorMessage/childSessionId/partial/logPath/stderrTail（适用时），主 agent 能从文本和 `Details` 读取；
- sync 失败作为 `IsError` tool result 返回且不触发 retry；`TaskOutputTool` 失败返回完整详情；父 run 取消/结束边界不丢失 outcome；
- agenthost/TUI 空闲自动 run 的 RunStarted/Done/持久化、用户取消、与 human queue 竞争（human 输入优先/不丢报告）；
- REPL idle 自动 run 与键入输入竞争；headless 活跃 run 的取消/失败投递；
- 子 session 在失败/取消时仍保存已产生消息；resume/continue 可见。

### 4.4 日志与工具
- `logging`：slog JSON 行可解析，字段/level/轮转/大小上限/并发写安全；`PIGO_HOME` 临时目录隔离；不写 stdout/stderr；不记录 API key/Authorization；无 `$PIGO_HOME` 或不可写时降级；
- subagent 派发/执行、agent loop、tool retry、compaction 关键事件带关联字段（session_id/tool_call_id/job_id/child_session_id/status/error_class）；
- `log_read`：level/component/session/job/subagent/时间过滤、行数/字节界限、截断元数据、缺失文件、路径/符号链接安全、secret 脱敏；
- `session_log`：按 session_id 与 job_id 读取（含 subagent session）、text/json、offset/limit/tail、失败/取消消息与 tool call/result 完整呈现、大内容裁剪、非法 id 拒绝；
- 工具结果走统一预算/权限；不破坏 TUI/machine clean output。

### 4.5 全量门禁
`gofmt`、`go build ./...`、`go vet ./...`、`git diff --check`、`GOOS=windows go vet ./...`、`bash .github/scripts/selftest.sh`、`go test -race -count=1 ./...`；关键包 `-count=5`；所有测试 hermetic。

## 5. 待独立审查确认的问题

1. `SubAgentJobs` 统一 active run/outcome inbox 与 `subagent_job` 旧结构的兼容边界，是否会造成 `/jobs` 重复或 `task_output` 语义变化；
2. 空闲 auto-follow-up run 在 agenthost/TUI/REPL 的锁顺序、queue 优先级、取消/关闭竞争与 resume 后续行为；
3. sync tool result 与 outcome ack 的原子性，父取消/emit 失败时是否会丢或重复；
4. `AgentToolResult.IsError` 对既有工具/afterToolCall/SDK/ACP 的影响，以及 `TaskOutputTool` 错误契约变化；
5. slog 全局初始化、测试隔离、进程隔离 child 的日志 sink/环境变量传递、轮转与脱敏；
6. `log_read` / `session_log` 的工具名、参数、输出预算、安全边界与 README 契约。
