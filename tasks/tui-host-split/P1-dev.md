# P1 开发方案：契约骨架（纯新增，零接线）

> 权威契约：`tasks/spec-tui-host-split.md` §4.1–§4.3（类型）、§4.4（队列与 `Reloader`）、§4.5（`Prompter`）、
> §4.7（并发契约）、§4.9（工具交互类型）、§5（归属）、§6（DTO）、§8 P1。
> 配套测试方案：[P1-test.md](P1-test.md)。
> 前置：无（基于当前 main）。提交：独立 commit。

## 1. 目标 / 非目标

**目标**

- 落地 `internal/agenthost` 的公共契约：`Host` 接口、`Event` 帧、`Snapshot`/DTO、`Outcome` 与 `*Result`、
  哨兵错误、`Prompter`/`AskMsg`、`Spec`（18 + 3 + 6）、`SessionStore` 窄接口、`Reloader` 与导出适配器
  `NewRunReloader`、`Graces`、`turnConfig`、`publishLocked`/`compactQueueUpdates`、`activeRun`/`activeShell`/
  `activeMaint`/`maintKind`/`runPhase`、`reportInputs`、`replOnly`、`nextQueueID`、`ToolViewFrame`/`ToolAttachment`。
- 落地 `internal/agentcore/toolsession.go`（工具侧交互面类型，P7 使用）。
- `New(spec Spec, p Prompter) (Host, error)` 可编译可调用；`AttachTool` 先留骨架
  `return ToolAttachment{}, ErrNoSuchCall`。
- 全仓 `go build ./...`、`go vet ./...` 通过；**没有任何生产代码 import `internal/agenthost`**
  （除自身与测试）。

**非目标（留给后续阶段）**

- host 的任何运行时行为（pump、队列、门禁、关停、并发、reload、装配、`buildConfig`）→ P3。
- 读侧换型、`Options` 瘦身、`NewModel` 签名变更、入口切换 → P3 的 3a0。
- broker / 工具交互面的真实实现 → P7。
- 任何 slash 装配、`commands_*.go` 搬迁、`SkillListing`/`ResetArg`/`ResolveSessionArg` → P3/P4（`ResetArg` 在 3a 上移）。
- `runtime.SubAgentJobs.ShutdownAndWait` → P3 的 3f（P1 不碰 `runtime`）。
- 修改任何现有生产文件（P1 不触碰 `internal/cli/`、`cmd/`、其它既有文件）。

## 2. 新增文件清单（全部新增，不修改现有文件）

| 文件 | 内容 |
|---|---|
| `internal/agenthost/host.go` | `Host` 接口（§4.3 完整 31 个方法，含 `Skills()`、`AttachTool`）、`New(spec Spec, p Prompter) (Host, error)`、`*agentHost` 最小字段（`spec`、`prompter`、`stateMu`、`rev`、`txq`、`txSignal`、`events`、`stopDrain`、`drained`、`drop`、`binding *binding`、`desired atomic.Pointer[turnConfig]`、`applied atomic.Pointer[turnConfig]`、`nextQueueID uint64`）、`AttachTool` 骨架、其余 `Host` 方法桩、私有 `replOnly map[string]bool`、`activeRun`/`activeShell`/`activeMaint`/`maintKind`（7 常量）/`runPhase`（`phasePrompt`/`phaseAutoCompact`）、`reportInputs`（空结构体占位，P3 按 §4.7 填字段） |
| `internal/agenthost/event.go` | `Event` 接口（sealed：未导出 `isHostEvent()`）+ **12 个 run 帧**（`RunStarted`/`TextDelta`/`ThinkingDelta`/`TurnEnd`/`ToolStart`/`ToolEnd`/`SubAgentProgress`/`SubAgentEnd`/`CompactionStart`/`Compaction`/`Telemetry`/`Done`）+ **3 个 session 帧**（`Notice`/`QueueUpdate`/`ReloadNotice`）+ `QueuedPrompt` |
| `internal/agenthost/prompt.go` | `Prompter` 接口（`Ask(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error)`）、`AskMsg{Req agentcore.AskRequest; Reply chan agentcore.AskResponse}`（`Reply` 容量 1） |
| `internal/agenthost/snapshot.go` | `Snapshot`（16 字段）、`Snapshot.Pending *ModelInfo`、`Operation`（11 个 `Op*` 常量）、`SessionView`、`SessionInfo`、`ModelInfo`、`UsageInfo`、`ToolInfo`、`ServerStatus`、`TrustInfo`、`CompactionInfo`、`BudgetInfo`、`SkillRef`、`SkillInfo`、`SkillParam`（含 `Syntax() string`）、`SkillSelection`、`ComposedPrompt`、`SubAgentSnapshot`、`GateSnapshot`、`ReloadState`、`CommandInfo`、`ModelChoice`、`SessionSummary` |
| `internal/agenthost/outcome.go` | `Outcome{Text, Prompt string; Action bool; Compact *CompactResult; Rebuild *RebuildResult; Reload *ReloadResult}`、`SetResult{Snapshot; Text}`、`FetchResult{Models []ModelChoice; Text}`、`CompactResult{Applied, NoOp; Summary; Event *agentcore.CompactionEvent; SaveWarning error}`、`RebuildResult{Summary, Body}`、`ReloadResult{View SessionView; Summary []string; Skills []SkillInfo; Removed []string}`、`ShellResult{Text; TimedOut}`、`SessionResult{View SessionView; PreviousSaveErr error}`、`ReloadOutcome{Env run.Env; Settings run.ReloadSettings; Hooks hooks.HookSet; Summary []string}`、`SubmitRequest{Raw string; Skills []SkillSelection; Display string}`、`SubmitResult{State SubmitState; RunID string; QueueID uint64}`、`SubmitState`（`SubmitQueued`/`SubmitStarted`/`SubmitAwaitingReload`/`SubmitRefused`，前者为 0）|
| `internal/agenthost/errors.go` | 哨兵：`ErrBusy`、`ErrClosed`、`ErrCloseTimeout`、`ErrNotACommand`、`ErrUnsupported`、`ErrAttached`、`ErrNoSuchCall`；`var ErrDetached = agentcore.ErrDetached`（同值别名，不新建错误值） |
| `internal/agenthost/spec.go` | `Spec`（18 必填 + 3 可选 + 6 test-only）、`Graces{Job, Shell time.Duration}`、`QueueBarrierPhase`（`BarrierBeforeEnqueue`/`BarrierBeforeDrainSnapshot`） |
| `internal/agenthost/clone.go` | 深拷贝辅助：`ContentList` 逐元素复制并 clone `json.RawMessage`；`MessageList` 按具体消息类型 clone；`ToolEnd.Details` 的内置类型（`map[string]any`/`[]any`/`[]agenttool.TodoItem`）递归复制，无法识别的第三方类型保持原样并标 `DetailsShared` |
| `internal/agenthost/config.go` | `turnConfig`（§4.7：`ProviderName/Model/BaseURL/Protocol/Provider/Thinking/Shell/Plan/Fetched/FetchedAt`）、`binding`（§4.7 的字段集合：`header`/`agentCtx`/`reg`/`tools`/`skills`/`memoryRoot`/`hookDeps`/`dispatcher`/`slashReg`/`telemetry`/`onEvent`/`curLeaf`/`persisted`/`compacted`）|
| `internal/agenthost/sequencer.go` | `publishLocked(ev Event)`（按 §4.7：`rev++`、赋 `Rev`、入 `txq`、>256 时 `compactQueueUpdates`、`non-blocking` 通知 `txSignal`、run-scoped 帧 `default: panic`）+ `compactQueueUpdates` |
| `internal/agenthost/store.go` | `SessionStore` 窄接口（7 方法，与 `*session.Store` 完全兼容） |
| `internal/agenthost/translate.go` | **只放翻译表文档注释**（`agentcore.AgentEvent` → `Event` 的映射表；函数实现归 P3，P1 不定义函数签名） |
| `internal/agenthost/interact.go` | `ToolViewFrame{Seq uint64; View agentcore.ToolView}`、`ToolAttachment{Views <-chan ToolViewFrame; Send func(agentcore.ToolInput) error; Detach func()}`（broker 实现归 P7） |
| `internal/agentcore/toolsession.go` | `ToolView`、`ToolInput`、`ToolSession`（接口，5 方法：`Attached() bool`、`Send(ToolView)`、`Recv(ctx) (ToolInput, error)`、`Detached() <-chan struct{}`、`WaitAttached(ctx, time.Duration) bool`）、`ToolSessionHolder` + `NewToolSessionHolder`/`Claimed`/`WithToolSession`/`ToolSessionFromContext`（取回 inner 并置 `claimed`）、`ToolCallAttachment`（接口：`Wrap(ctx) context.Context`、`OnUpdate(agentcore.AgentToolResult)`、`End()`）、`var ErrDetached = errors.New("tool session detached")` |

> `Reloader` 接口与 `NewRunReloader` 适配器放 `spec.go`（与 `ReloadOutcome` 一起）。
> 接口：`Changed() bool`、`Reload() (ReloadOutcome, error)`；适配器包装 `*run.Reloader`，`Changed()` 与 `Reload()`
> 都判 nil（`nil` 时 `Reload` 返回明确 error），四条失败路径都 `return nil, err`。

**明确不放入 P1 的名字**：`SkillListing` 归 P4，`ResetArg` 归 3a（`/perf` 分派需要，P4 只复核），`ResolveSessionArg` 归 P3，
`digest` 是 P4 的 G17 测试夹具；`PerfReport` 是 `Host` 方法（`(string, error)`）而非类型；`translate.go` 不定义导出函数。

## 3. 实施步骤（有序）

1. `internal/agentcore/toolsession.go`：落工具侧类型与 `ErrDetached`（权威定义）。`ToolSessionFromContext`
   返回 `h.inner` 并置 `h.claimed = true`；`ToolSessionHolder.Claimed()` 读 `claimed`。
2. `event.go`：落 12 + 3 帧与 `QueuedPrompt`；帧用未导出 `isHostEvent()` 密封。
3. `snapshot.go` + `outcome.go` + `errors.go`：DTO、结果类型、哨兵。
   - `Pending` 是 `Snapshot` 的字段（`*ModelInfo`），不是独立类型。
   - `Snapshot` 16 字段：`Session`、`Model`、`Pending`、`Usage`、`Tools`、`Skills`、`MCP`、`Trust`、
     `Busy`、`Running`、`InputQueueable`、`CompactOwnsKeyboard`、`ShellBusy`、`Operation`、`Gate`、`Reload`。
   - `SkillParam.Syntax()` 调 `runtime.SkillParam{Index: p.Index, Rest: p.Rest, Default: p.Default}.Syntax()`（同一实现，避免格式漂移）。
   - `TrustInfo.Decision` 类型是 `trust.Decision`。
4. `spec.go`：`Spec` 的 27 个字段（18 必填 + 3 可选 + 6 test-only）+ `Graces` + `QueueBarrierPhase`；
   `Reloader` 接口与 `NewRunReloader`（含 nil 判，纯值适配器，不在 P1 接线）。
5. `config.go` + `clone.go`：`turnConfig` 结构；深拷贝辅助（`clone.go` 可 import `internal/agenttool` 取 `TodoItem`，
   方向合法：`agentcore ← agenttool ← agenthost`）。
6. `store.go`：`SessionStore` 7 方法（`AppendBranch`/`AppendCompactedContext`/`Save`/`LoadEntries`/`LoadPath`/
   `Summaries`/`Exists`）。
7. `sequencer.go`：按 §4.7 实现 `publishLocked` 与 `compactQueueUpdates`。
8. `prompt.go` + `translate.go` + `interact.go`：`Prompter`/`AskMsg`；翻译表注释；`ToolViewFrame`/`ToolAttachment`。
9. `host.go`：`Host` 接口（§4.3 31 方法）+ `New`（只建骨架与通道，不启动 goroutine，返回 `h, nil`）+
   `AttachTool` 骨架（`ToolAttachment{}, ErrNoSuchCall`）+ 其余方法桩（`panic("agenthost: <Method> not implemented before P3")`）+
   私有类型 `activeRun`/`activeShell`/`activeMaint`/`maintKind`/`runPhase`/`reportInputs`/`replOnly`/`nextQueueID`。
   `var _ Host = (*agentHost)(nil)` 编译期断言。
10. 跑 `go build ./... && go vet ./...`，确认零接线；跑 `go test ./internal/agenthost/ ./internal/agentcore/`。

## 4. 关键约束

- **零接线**：`git diff` 中不应出现对现有文件的修改；新增文件只限上表 + 测试文件。
- **`ErrDetached` 定义在 `agentcore`**，`agenthost` 只做同值别名（`var ErrDetached = agentcore.ErrDetached`）。
- **`ToolAttachment.Send` 参数是 `agentcore.ToolInput`**（不是裸名）。
- **`ToolSession` 方法集固定为 5 个**：没有 `Attach` 方法；`ToolAttachment` 在 `agenthost`，不在 `agentcore`。
- **`Spec` 的 3 个可选字段**：`SessionStore`（默认 `*session.Store`，P3 装配时建）、`Graces{Job, Shell}`（默认零值）、
  `ContextWindow`（0 = 由模型推断；`run.WithContextWindow` 先例）。
- **`Spec` 的 6 个 test-only 字段**全部是函数字段：`QueueBarrier`、`EmitBarrier`、`ShellFinishBarrier`、
  `ReportBarrier`、`ReloadBarrier`、`JobShutdownBarrier`；配套类型 `QueueBarrierPhase` 有 2 个常量。
  生产路径一律忽略它们。
- **`SessionStore` 窄接口**只含 §4.8/§8 P1 的 7 个方法；`store *session.Store` 直接满足；不含 `Load`/`SaveEntries`。
- **`Host` 的 import 边界**：允许引用 spec 列出的 `agentcore`、`*runtime.Skill`、`session.*`、`run.Env`、
  `run.ReloadSettings`、`hooks.HookSet`、`trust.Decision`、`provider.Provider` 等；**不得** import
  `internal/cli/tui`、`internal/cli/prompts`、bubbletea。`Host` 接口在 P1 定型，P3 不改签名/方法集。
- **`Event` 帧 sealed**：未导出方法，外部无法新增帧。
- **`publishLocked`** 只接受 `QueueUpdate`/`ReloadNotice`/`Notice`，其他帧 `panic`；`New` 建 5 个通道
  （`events` cap 64、`txSignal` cap 1、`stopDrain`、`drained`、`drop`），不启动 dispatcher/drainer（P3）。
- **`translate.go` 不定义函数**：只放翻译表注释；实现归 P3。
- **`reportInputs` 在 P1 先落空结构体**（注释写明字段与「四个报告 / `SessionView` 在锁外读取的对象」一一对应，**不是**发布输入面；见 §4.7），P3 填充。
- **文件头注释**：每个 `.go` 文件按 `AGENTS.md` 写英文 doc comment（`// Package agenthost ...` 只在包文档文件）。

## 5. 验收命令（spec §8 P1）

```bash
go build ./... && go vet ./...
go test ./internal/agenthost/ ./internal/agentcore/   # sealed 断言 + clone + turnConfig 发布 + sequencer 值拷贝 + 错误码
```

外加"零接线"守卫：

```bash
! grep -rn 'internal/agenthost' --include='*.go' internal/cli cmd || { echo "P1 不应接线"; exit 1; }
```

## 6. 完成标志

- [ ] `internal/agenthost` 与 `internal/agentcore/toolsession.go` 可编译并通过包测试。
- [ ] `go build ./... && go vet ./...` 通过。
- [ ] 全仓 `grep -rn 'internal/agenthost' --include='*.go' internal/cli cmd` 零命中。
- [ ] `var _ Host = (*agentHost)(nil)` 存在；`Host` 方法数 = §4.3（31）。
- [ ] `Spec` 字段数 = 18 + 3 + 6 = 27；`QueueBarrierPhase` 有 2 常量。
- [ ] 没有修改 `internal/runtime`、`internal/cli`、`cmd/`、其它既有文件。

## 7. 常见错误

- 在 `agenthost` 里写裸名 `ToolInput`（`agentcore.ToolInput` 才编得过）。
- 把 `Pending` 写成独立类型——它是 `Snapshot` 的字段。
- 把 `ErrDetached` 定义在 `agenthost`（必须 `agentcore`）。
- 把 `ToolAttachment` 放进 `agentcore`（它是 `agenthost` 的前端侧类型）。
- 给 `ToolSession` 加 `Attach` 方法（spec 固定 5 方法）。
- 提前接线（顺手把 `Options` 字段搬进 `Spec`、改 `tui.Run`）→ 破坏 P2 的可回滚性。
- 往 `Host` 加 spec 没有的方法（如 `Prompter()`）→ 违反 §4.5。
- `NewRunReloader` 不导出或漏判 `r == nil` → P3 的 `main.go` 或 G15 失败路径挂。
- 在 `translate.go` 定义一个导出 `Translate` 函数 → spec 未定义该签名，会固化公共 API。
- 在 P1 就把 `Host` 其余方法实现成真实逻辑或非 panic 桩 → P3 的装配语义无处落地；P1 只允许 `AttachTool` 骨架与其余方法 panic 桩。
- `publishLocked` 漏 `default: panic` 或未对值类型断言写回 `Rev` → 值拷贝语义丢失（G01/§4.7）。
