# TUI / Host 单进程解耦方案

> 状态：定稿。范围**只做单进程**：不引入跨进程传输、不合并 `hostserver`、不改动 REPL / headless /
> `hostserver` / `cli.Host`。目标是把 `internal/cli/tui` 从"装配者 + 执行者 + 持久化者 + 渲染者"降为"纯 UI"。
>
> 与 `tasks/spec-tui-core-split.md` 的关系：那份文档假定合并 hostserver、可序列化信封、chan → socket 演进、
> 多 attach / owner-observer / 会话级 Seq，已 superseded（其中的"事件直接复用 `agentcore.AgentEvent`"等设计不再适用，
> 本文事件面见 §4.1）。本方案砍掉跨进程相关全部内容。
>
> **文件引用约定**：裸文件名按上下文归属——`internal/cli/tui/` 的文件在 TUI 正文中直接写裸名；其余包在首次出现或易混处写包前缀（`cli/run/run.go`、`cli/prompts/registry.go`、`internal/session/session.go`、`trust/interactive.go`）。§8 P1 的 `SessionStore` 依据列表（`session.go:837` 等）指 `internal/session/`；slash 装配段的 `registry.go`/`skillmcp.go` 指 `internal/cli/prompts/`；`run.go:267` 等指 `internal/cli/run/`。

## 1. 问题陈述

单进程下 TUI **就是** host。`runSession`（`internal/cli/tui/session.go`，**32 字段 / 41 方法**）同时承担：
会话装配、执行（pump + `DrainStream`）、持久化、配置域，并实现 `cli.Host`（接口 **27** 个方法；
`tui/host.go` 有 **28** 个，多一个私有 `renderSession`）。

真正的耦合是 **UI goroutine 直接读写 host 状态**：

| 耦合点 | 位置 | 后果 |
|---|---|---|
| `m.session.persist()` | `model.go:888,966`、`new.go:62`、`resume.go:248` | UI 线程写盘 |
| `agentCtx.Messages` | `model.go:1680,1723`；`cli/status/status.go:117-121` 经 adapter 读 | 共享可变指针 |
| `live`（无锁） | `cli/liveconfig.go:6-8` 自述 "carries no lock"；`session.go:239-242` 的 imagecap 闭包每次工具调用读它 | 配置无代际 |
| `m.session.mcp` | `skillmcp.go:513,516,767,788,801,812,822` | 耦合点（抽屉与工具表同源） |
| `syncMCPTools()` | `model.go:835` | UI 触发 MCP 重连 |
| `jobs.LiveSnapshot()` | `runtime/subagent_jobs.go:302-323`；`model.go:575-589` 每 120ms | UI 轮询注册表 |
| `questionAskedMsg{reply chan}` | `ask.go:380-393` | 反向请求塞进 tea 通道 |
| **14 + 1 处** `if line == "/xxx"` | `model.go:1598-1813`、`compactstate.go:200` | 命令解析与业务散在 UI |
| `m.queue = &s.queue` | `model.go:307`、`resume.go:295` | UI 与 session 共享队列 |
| `m.compacting`（sticky） | `compactstate.go:34-53` | 队列释放条件由 UI 持有 |

实测：非测试 `m.session.` **46** 次；直接 import **23** 个 internal 包（`cli/config` 仅测试）。见附录 A。

> **window 事实更正**：现状 `contextWindowKnown()` 只判 `live.ContextWindow > 0`（`statuspanel.go:540-542`），
> **不区分真实窗口与 fallback**。`internal/cli/run/compaction_plan.go:119-132` 会把 `<=0` 替换为 `DefaultContextWindow`，
> 未知模型由 `provider/limits.go:227-250` 回落 128K + `LimitsFallback` 再写回，因此该 bool 基本恒真。
> 本方案不沿用该 bool，改携带 `LimitsSource`（§6）。

## 2. 范围

**做**

- 新建 `internal/agenthost`：会话状态、执行、持久化、配置生效、命令分派、输入队列、压缩门禁、
  事件 sequencer、sub-agent 投影。
- TUI 只保留输入、渲染、弹层、剪贴板、本地图片、客户端 perf、帧时钟、ask 面板。
- 反向请求走 `Prompter`；事件由 host 定义。
- **工具交互面**（§4.9）：一条与具体工具无关的双向通道（`ToolSession` + `AttachTool`），
  供终端、编辑器、任意富交互工具使用。框架不认识 `Kind`，不判断哪些工具可交互。

**不做（明确排除）**

- 恢复已删除的 `/remote-control`（`e7240d9`）；跨进程 / socket / 多 attach / Seq；`hostserver` 合并；`hostapi` 修改。
- REPL / headless / `cli.Host` 的演进；`cli/prompts` 共享注册表的删除或改造；`cli/run` 物理搬包。
- 新增 TUI 功能（`/goal` `/btw` `/fork` `/tree` `/rewind` 等）。
- 为跨进程预留 JSON 编解码。
- **任何具体工具的实现**（terminal / 编辑器 / 看板…）：§4.9 只提供通道，不提供工具；
  也不提供 PTY 仿真、前端组件 DSL、多附件仲裁。
- **修复既有缺陷**：jobs 注册表跨会话共享导致的报告串话（§4.2）、TUI 无交互式 trust 确认。
  两者在本文成稿时记录在案，本次不改行为；其中「TUI 无交互式 trust 确认」**已在 host 标准接口 P2 修复**
  （`tasks/spec-host-standard-interface.md` P2 / `internal/cli/tui/permission.go` 的 `channelApprover`（实现 `agenthost.Approver`）
  交互式权限确认弹层），jobs 串话仍按本文记录。**唯一豁免**：`applyReload` 后补 `AttachImageCapability`
  （§9.10 第 3 条）——它不修就会出现"新工具假定支持图片"的真回归，且改动只有一行。

## 3. 目标架构

```go
func tui.Run(ui Options, spec agenthost.Spec) error {
	collector := diag.Collect(diag.DebugEnabled())
diag.Install(collector)          // ① 先装：trust/hooks 诊断要进 collector
	defer diag.Install(nil)                      // ⑥ 退出后恢复全局 sink
	askCh := make(chan agenthost.AskMsg, 4)      // ② 与 prompter 共享；永不关闭
	h, err := agenthost.New(spec, newChannelPrompter(askCh))
	if err != nil {
		// alt-screen 尚未进入：把收集到的诊断吐到 stderr，再返回。
		// 注意：collector 只在 PIGO_DEBUG 下保留行（tui/run.go:34-36 + diag/collector.go:42-56），
		// Close 之后也要 drain 一次：finalize 的 jobs 超时、reload/MCP 关闭失败全在 collector 里，
	// 不 drain 用户看不到。
	// 所以 agenthost.New 在**自己已经失败**时把 trust/hooks 警告 errors.Join 进返回的 error；
		// 单独失败仍走 diag（non-fatal，与现状一致，不能因此让 TUI 起不来）。
		for _, line := range collector.Drain() { fmt.Fprintln(os.Stderr, line) }
		return err
	}
	// ③ 启动 resume 的首屏 history（与 /resume 共用 replay 代码）；非 resume 时为 nil
	var history agentcore.MessageList
	if spec.ResumeID != "" {
		if view, verr := h.SessionView(); verr == nil { history = view.History }
	}
	_, runErr := tea.NewProgram(NewModel(ui, h, history, askCh).withDiag(collector)).Run()
	ctx, cancel := context.WithTimeout(context.Background(), closeGrace)
	closeErr := h.Close(ctx)
	// 关停期诊断（jobs 超时、reload/MCP 关闭失败）也要 drain，否则用户看不到
	for _, line := range collector.Drain() { fmt.Fprintln(os.Stderr, line) }                     // ④
	cancel()
	// 两种 hint 在关停后都返回冻结值，所以这里不需要分支。
	// hint 已是字符串；非空才打印（等价于现状 cli.PrintResumeHint 的效果）。
	if hint := h.ResumeHintBeforeClose(); hint != "" { fmt.Fprintln(os.Stdout, hint) }
	// 关停超时（ErrCloseTimeout / job grace）只告警，不影响退出码——否则 Ctrl+D 退出
	// 会因为一个后台 job 没在 2s 内停而变成 exit 1。
	if errors.Is(closeErr, agenthost.ErrCloseTimeout) {
		fmt.Fprintf(os.Stderr, "pigo: %v\n", closeErr)
		closeErr = nil
	}
	return errors.Join(runErr, closeErr)
}

// Options 只有 UI 字段；Host 与 AskCh 由 NewModel 的独立参数传入，避免自嵌套。
type Options struct{ Version, InitialInput string }
```

`closeGrace` = **13s**（内有两处各 2s 的有界等待 + 余量）。这是**名义余量**，不是硬性上界：
它让生产调用方通常晚于内部阶段超时，从而"已启动的 reload/MCP 允许跑完"能真正生效；
但 `sendWG.Wait` 无超时、goroutine 调度也不受该算式约束，调用方 ctx 到期仍会返回 `ErrCloseTimeout`。

顺序不能反：`agenthost.New` 的 trust/hooks 诊断
（`session.go:247-249,306-318`）必须进 collector；`withDiag` 让 Model 能把它折进 transcript
（`tui/run.go:33-37`、`tui/diag.go:43-59`）。

```text
┌──────────────────────────────────────────────────────────┐
│ internal/cli/tui —— 纯 UI                                 │
│  Model / transcript / 弹层 / 输入 / 剪贴板 / 帧时钟 / ask 面板 │
└──────────────┬───────────────────────────────────────────┘
               │ ① 命令：具名方法（tea.Cmd 内调用，立即返回）
               │ ② 事件：<-chan agenthost.Event（有序）
               │ ③ 反向请求：askCh <- AskMsg（Prompter 内部用）
               │ ④ 投影：Snapshot / SubAgentsSnapshot / Commands
┌──────────────▼───────────────────────────────────────────┐
│ internal/agenthost —— 会话 · 执行 · 持久化 · 配置 · 命令 · 队列 · 门禁 │
└──────────────┬───────────────────────────────────────────┘
               │ 复用，不复制
   runtime · cli/run · provider · session · hooks · mcp
   memory · plugin · trust · compaction · cli/{status,memstatus,perfcmd}
```

## 4. 契约

### 4.1 事件面

**不能用 `agentcore.AgentEvent`**：正文增量由 `DrainStream` 的 `printed` 游标算出，经独立 `OnText` 交付
（`internal/runtime/render.go:63-73`），`MessageUpdateEvent` 只带累计消息（`agentcore/event.go:65-68`）。

```go
type Event interface{ isHostEvent() }

// —— run-scoped ——
type RunStarted     struct{ RunID, Prompt string }
type TextDelta      struct{ RunID, Delta string }
type ThinkingDelta  struct{ RunID, Text string }          // 累计值
type TurnEnd        struct{ RunID string
                            Message agentcore.AssistantMessage
                            Results []agentcore.ToolResultMessage }
type ToolStart      struct{ RunID, ID, Name string; Input map[string]any; RawArgs string }
type ToolEnd struct {
	RunID, ID string
	OK        bool
	Result    string
	Details   any
	// DetailsShared 为 true 表示 Details 含无法深拷贝的第三方引用，
	// 未做递归复制（内置 map/slice 一律完整复制，此时为 false）。
	DetailsShared bool
}
// 工具交互**不产生事件帧**：内容与生命周期都走 §4.9 的独立附件通道。
// 理由：附着是前端本地的决定，host 无需广播；工具结束时 `Views` 关闭即是信号。
//
// > **删除影响面（查过实际消费者，别猜）**：`agentcore.ToolExecutionUpdateEvent` 今天有两个消费者——
> `internal/cli/tui/bridge.go:75`（转成 `toolUpdateMsg`，而 `model.go:658` **直接丢弃**）与
> `internal/hostapi/events.go:65`（转成 `SessionEventToolUpdate`）。**后者不受本次删除影响**：
> `hostapi.EventMapper` 消费的是 `agentcore.AgentEvent` 流，**不经过 `agenthost.Event`**。
> 所以 P3–P6 期间没有任何界面会失去实时进度；真正的"工具进度可视化"是 P7 新增的能力，不是回归。

**`ToolUpdate` 已从事件面删除**（不是"保留但不用"）：`agentcore.ToolExecutionUpdateEvent`
// 不翻译成任何 `agenthost.Event`。旧的 TUI 分支（`model.go:658`）本来就丢弃它，
// 所以对用户无可感知变化；这是内部变更，不构成对外破坏：`internal/agenthost` 是新内部包，`internal/hostapi` 仍照常发出 `tool_update`（CHANGELOG 记一条）。
// `agentcore.ToolExecutionUpdateEvent` 本身**保留**——它是 `EmitFunc` 的 wire 类型，
// 由 §4.9 的 `onUpdate` 桥消费，不出 `Events()`。
type SubAgentProgress struct{ RunID, ID, Desc, Activity string
                              Tokens int; Blocks []agentcore.SubAgentBlock
                              StartedAt time.Time }
type SubAgentEnd    struct{ RunID, ID string }
type CompactionStart struct{ RunID string; Attempt int }
type Compaction     struct{ RunID string; Ev agentcore.CompactionEvent }
type Telemetry      struct{ RunID string; Ev agentcore.TelemetryEvent }

type Done           struct{ RunID string; Err, SaveWarning error }

// —— session-scoped，带单调 revision ——
type Notice         struct{ Rev uint64; Text string }   // 无 RunID：不属于任何 run
type QueueUpdate    struct{ Rev uint64; Items []QueuedPrompt }
// 没有 GateUpdate：Gate 只经 Snapshot 原子携带（§6），不再有第二条通路。
type ReloadNotice   struct{ Rev uint64; Text string }
```

**`Done` 的准确语义**：

> `Done` 是**该 `RunID` 的最后一个 run-scoped 帧**，不是整个通道的最后一帧。

`QueueUpdate` / `ReloadNotice` / 下一轮 `RunStarted` 都合法地出现在 `Done` 之后。
UI 收到 `Done{RunID}` 只清该 run 的状态，**继续** `waitHostEvent`。

**两个发送面与顺序**：run-scoped 帧由 pump 直接 `emit`（同一 run 内天然有序）；session-scoped 帧由唯一的
sequencer dispatcher 发送（§4.7）。两者**不承诺全局相对顺序**，因此没有任何帧依赖跨面顺序。



**RunID**：**只在真正启动 pump 的同一临界区内分配**（host 生命周期唯一）。因此
`SubmitQueued` 与 `SubmitAwaitingReload` 返回空 `RunID`——前者的 prompt 多数会被当作 steering 消息
消费掉（`loop.go:367-373`），后者的 run 要等 reload 结束才启动，两者都不可能用到这个 ID。
pump 的第一个动作是 `emit(RunStarted{RunID: run.runID, Prompt: run.prompt.Text})`。
```go
// 由 startRunLocked 在锁内 `go h.pump(run)` 启动（锁内只 go，不同步等待）。
//
// **命名约定（只在本函数内）**：形参 `run` 遮蔽了包 `internal/cli/run`。解法是给包起别名
// `runcli "github.com/roberChen/pigo/internal/cli/run"`，`pump` 体内包引用写 `runcli.X`、
// 运行实例写 `run.X`。**别名是文件级的**：`pump` 放单独文件（`pump.go`），该文件只导入
// `runcli`；其他文件（`buildconfig.go` 等）正常 `import ".../internal/cli/run"`、照写 `run.X`。
// 同一个文件里不能两种写法并存。
func (h *agentHost) pump(run *activeRun) {
	// **第一件事**：登记完成闭包。任何 return / panic 都必须走到它——
	// 否则 h.run 永远非 nil，Close 的第 2 步（等 run.done）会永久挂起。
	fin := sync.OnceFunc(func() {
		// ①锁外算 changed（5 次 stat）——与 §4.7 的"不跨 I/O 持锁"一致。
		changed := h.reloader != nil && h.reloader.Changed()
		h.stateMu.Lock()
		if h.run == run { h.run = nil }
		// ②同一临界区内接续：清 run + pop + 登记下一个 run 不许出现空窗（§4.4 的原子性要求）。
		//    guard 与 maybeResumeLocked **完全一致**（六项，含 /sh）：直接复用它，别另写一份。
		h.maybeResumeLocked(changed)
		h.publishSnapshotLocked()
		h.stateMu.Unlock()
		close(run.done)                 // 锁外关闭：finalizer 醒来时快照已是终态
	})
	// 与 §4.6 的配合：finalizer 第 1a 步先置 `closing`，所以 fin 的接续 guard 必然失败，
	// 它不会在关停期间再起一个 run；`run.done` 也只关一次（`sync.OnceFunc`）。
	defer fin()
	h.emit(RunStarted{RunID: run.runID, Prompt: run.prompt.Text})
	// …UserPromptSubmit hook（§4.4）→ runtime loop → 转发事件 → emit(Done{...})
	// 所有路径都 `return`，由上面的 `defer fin()` 收尾。
}
```
`SubmitResult` 与事件到达的先后不定，UI 一律以事件为准。`RunID` 只标注归属、不用于过滤。

**`Done.SaveWarning`**：run-end 的 `persist` 失败不塞进 `Err`，UI 显示 `"Session save failed: ..."`
（与 `model.go:956-968` 一致）。

**`Notice` 是 session-scoped**：由 host 在相应时点（目前是启动 pump 之前，以及 `pump` 内 hook
阻断时）经 `publishLocked(Notice{Text})` 入 `txq`
（与其它 session 帧一样分配 `Rev`，由 dispatcher 投递），不带 `RunID`、不参与 run 内顺序；UI 只当
system 行追加。**没有跨面顺序承诺**（`Notice` 与 `RunStarted` 谁先到不保证；hook 阻断场景下
两者几乎同时产生）。pump 的第一个动作仍是 `emit(RunStarted)`——它是第一个 run 生命周期帧。

**关停期间的事件可丢**：finalize 第 1b 步置 `closed=true` 之后 `emit` 直接返回（§4.6）；1a–1b 之间仍投递。**不承诺** `ReloadNotice`
在关停期间必达；关停期间的最后状态只以 `closeErr` 与关停完成后的 `Snapshot` 为准。

**背压**：容量 64 有界通道，正常运行时阻塞、绝不丢弃；`Close` 期间例外。

**翻译表搬家**：`bridge.go:47-92` 的 `switch`、`argsToMap`（`bridge.go:94-121`）、`rawToolArgs`
（返回 `string`，含空对象过滤与按 rune 截断，`toolcard.go:205-227`）移入 `agenthost/translate.go`。
UI 直接对 `agenthost.Event` 断言。

### 4.2 后台 sub-agent：事件 + 同一 registry 的只读投影

现状两条路并存，缺一不可：

1. run 内：`newStreamHandler` 把 `SubAgentProgressEvent`/`SubAgentEndEvent` 翻成 tea 消息（`bridge.go:79-82`），
   **即时**创建/更新/退休（`model.go:663-684`）。
2. run 结束后：detached job 仍活着，UI 每 120ms 用 `LiveSnapshot()` 采样（`model.go:575-589`、
   `runtime/subagent_jobs.go:302-323`）。

```go
// 原子读取：快照与版本一次拿到。
SubAgentsSnapshot() (items []SubAgentSnapshot, version uint64)
```

- run 内 progress/end **走事件**；缓存是**同一份 registry**（sync + async 都在内，
  `runtime/subagent_jobs.go:302-323`）的只读投影。二者同源，不双写真值。
- `version` = 对完整投影（id/desc/activity/tokens/blocks/startedAt）的稳定摘要。
  `Desc` 只在 `watchChild` 初始化（`runtime/subagent_jobs.go:256-265`）写入、运行中不变，**不为它单列测试**。
- UI 帧时钟：`len(items) > 0` 就续 `tickSpinner`；end 走事件通道，不依赖 tick。
- `Done` 时的清理（`model.go:937-942`）用同一投影。`liveSeen` 与"tool-start 尚未注册"保护原样保留。

**既有缺陷（记录，不修）**：`jobs` 由 `tui/session.go:265`（`runtime.SubAgentJobsFromTools(opts.Tools)`；driver 侧对应 `cli/run/run.go:216-218`）创建一次，`/new` 经 `opts.Tools = s.agentCtx.Tools`
（`new.go:36`）继承；`deliverCompleted` 不按会话过滤（`runtime/subagent_jobs.go:391-419`），旧会话完成的报告
会被新会话消费。这是**当前行为**，保持等价。G13 断言"与现状一致"，另开 issue。

### 4.3 命令面 `Host` 与状态矩阵

实现类型固定命名为 `agentHost`（接口叫 `Host`，Go 不允许在接口上定义方法）：

```go
// var _ Host = (*agentHost)(nil); var _ cli.Host = (*agentHost)(nil)

type Host interface {
	// 投影（原子发布，任意时刻可读）
	Snapshot() Snapshot
	SubAgentsSnapshot() ([]SubAgentSnapshot, uint64)
	ResumeHint() string
	ResumeHintBeforeClose() string
	Commands() []CommandInfo

	// 需要独占状态
	SessionView() (SessionView, error)
	StatusReport() (string, error)
	SessionReport() (string, error)
	MemoryReport() (string, error)
	PerfReport(reset bool) (string, error)   // reset 对应 /perf reset（agenthost.ResetArg）

	// 会话与执行
	Submit(ctx context.Context, req SubmitRequest) (SubmitResult, error)
	Cancel() bool
	NewSession(ctx context.Context) (SessionResult, error)
	Resume(ctx context.Context, id string) (SessionResult, error)
	ListSessions(ctx context.Context, limit int) ([]SessionSummary, error)
	Close(ctx context.Context) error

	// 维护（Compact/Rebuild 在入口内建 opCtx，详见下文"可取消 ctx 的来源"）
	Compact(ctx context.Context) (CompactResult, error)
	Rebuild(ctx context.Context) (RebuildResult, error)
	Reload(ctx context.Context) (ReloadResult, error)

	// 配置
	SetModel(ctx context.Context, id string) (SetResult, error)
	SetThinking(ctx context.Context, l agentcore.ThinkingLevel) (SetResult, error)
	SetMCP(ctx context.Context, name string, on bool) (SetResult, error)
	FetchModels(ctx context.Context) (FetchResult, error)
	ListModels(ctx context.Context) ([]ModelChoice, error)
	ListSkills() []SkillRef                      // 轻量投影（含 Hint），与 Snapshot.Skills 同源
	Skills() []*runtime.Skill                    // 原始切片（只读）；3a0 为了让 availableSkills() 原样编译而保留，
	                                             // P4 换型后仍留作 cli.Host 适配（§5）
	SkillDetail(name string) (SkillInfo, bool)   // 按需取正文 + 参数（参数表单用）
	ComposePrompt(prompt string, skills []SkillSelection) (ComposedPrompt, error)
	Invoke(ctx context.Context, line string) (Outcome, error)

	// 工具交互面（§4.9）。与具体工具无关：host 不解释 Kind / Data。
	// **不带 ctx**：UI 本地调用，无取消/超时语义；错误只有 `ErrNoSuchCall` / `ErrAttached` / `ErrClosed`（§4.9 + §4.3 closing 列）。
	AttachTool(callID string) (ToolAttachment, error)

	Events() <-chan Event
}
```

**可取消 ctx 的来源**

`Compact` / `Rebuild` 的 `ctx` 参数只用于"调用方愿意等多久"；op 自身的生命周期由 host 创建的
`opCtx` 控制：

```go
func (h *agentHost) startMaint(kind maintKind) (context.Context, func(ok bool, cause error), error) {
	opCtx := context.Background()            // 不受调用方 ctx 影响
	var cancel context.CancelFunc
	switch kind {
	case maintCompactAttempt, maintRebuild:  // 只有这两种可取消
		opCtx, cancel = context.WithCancel(opCtx)
	}
	h.stateMu.Lock()
	m, err := h.startMaintLocked(kind, opCtx, cancel)   // 所有前置检查只有这一份
	h.stateMu.Unlock()
	if err != nil {
		if cancel != nil { cancel() }
		return nil, nil, err
	}
	var once sync.Once
	// fin(ok, cause)：幂等。正常/提前 return/panic 都要调；panic 路径用 defer fin(false, nil)。
	fin := func(ok bool, cause error) {
		once.Do(func() {
			if cancel != nil { cancel() }
			h.stateMu.Lock()
			if h.maint == m { h.maint = nil }
			if kind == maintCompactAttempt {
				if ok {
					h.gate = GateSnapshot{}                      // 成功：归零
				} else {
					h.gate.Active, h.gate.Automatic = true, false // 失败/取消：保留 attempts-between
					if cause != nil { h.gate.LastErr = cause.Error() } else { h.gate.LastErr = "" }
					// LastErr 是 string；Attempt 保留
				}
			}
			h.publishSnapshotLocked()
			h.stateMu.Unlock()
			close(m.done)                                // 锁外关闭：finalizer 醒来时快照已是终态
			// compactAttempt 的接续由调用方在 fin() 之后显式做（见下），这里排除以免双接续；
			// autoReload 的 payload 不在队列，也由调用方接续。
			if kind != maintAutoReload && kind != maintCompactAttempt {
				changed := h.reloader != nil && h.reloader.Changed()
				h.stateMu.Lock()
				h.maybeResumeLocked(changed)             // 唯一接续钩子：非压缩 maint 结束后必须调
				h.stateMu.Unlock()
			}
		})
	}
	return opCtx, fin, nil
}
// startMaintLocked：调用方已持 stateMu。检查见下文顺序表。
func (h *agentHost) startMaintLocked(kind maintKind, opCtx context.Context, cancel context.CancelFunc) (*activeMaint, error) {
	m := &activeMaint{kind: kind, cancel: cancel, done: make(chan struct{})}
	if h.closing {                       // stateMu 保护的 bool，不是 atomic.Bool
		return nil, ErrClosed
	}
	if h.reporting > 0 {                 // 报告在飞：静默语义要求 op 让路
		return nil, ErrBusy
	}
	if h.run != nil || h.maint != nil || h.shell != nil {  // 起 maint 与 run/shell 互斥（/sh 可与 run 并存）
		return nil, ErrBusy
	}
	if kind != maintCompactAttempt && h.gate.Active {  // attempts-between 只允许 compact
		return nil, ErrBusy
	}
	if kind == maintCompactAttempt {     // 不变式：compact-attempt ⇒ gate.Active
		// Attempt 递增、LastErr 清空——与现状 compactstate.go:249-250 的
		// `attempt++; lastErr = ""` 等价。
		h.gate.Active, h.gate.Automatic = true, false
		h.gate.Attempt++
		h.gate.LastErr = ""
	}
	h.maint = m
	h.publishSnapshotLocked()            // 登记即发布：Snapshot.Operation 才是新 op
	return m, nil
}

// 完成闭包即 startMaint 返回的第二个值：正常返回、提前 return、panic 三种路径都要调
// `fin(...)`；`sync.Once` 保证只生效一次。**错误必须带进来**：
//     defer func() { fin(false, err) }()   // err 是命名返回值，panic 时为 nil
//     res, err := h.compact(opCtx)
//     if err == nil { fin(true, nil); ... }
// **compact 成功后的接续必须先调 fin()**（清 `h.maint` + 归零 gate + 发布），再锁外算 changed、
// 再取锁 `startRunLocked(changed, nil)`——否则 `startRunLocked` 还会看到 `h.maint == m`
// 并走 compactAttempt 行，队首 prompt 永不启动。失败路径同样先 fin(false, err)（保留
// attempts-between），但**不接续**（等用户按 Enter retry）。调用方写成：
//     defer func() { fin(false, err) }()   // err 为命名返回值
//     res, err := h.compact(opCtx)
//     if err == nil { fin(true, nil); changed := h.reloader != nil && h.reloader.Changed()
//                     h.stateMu.Lock(); h.startRunLocked(changed, nil); h.stateMu.Unlock() }
```
**自动 reload 的触发条件**：**每个起 run 的路径在取 `stateMu` 之前**先算
`changed := h.reloader != nil && h.reloader.Changed()`（`Changed()` 是 5 次 `os.Stat`，
`reload.go:111-118,140-152,251-257`——**不能放进临界区**，否则每帧 `Snapshot()` 都要等它，
NFS/慢盘上直接卡帧），把 `changed` 作为入参传给 `startRunLocked(changed, nil)` / `maybeResumeLocked(changed)`。
锁内**只**根据这个布尔做分支：为真则不登记 run，改登记 `maintAutoReload` 并 `go h.runAutoReload(m)`。

**"compact 成功后接续"这个特殊点**：它在 `startMaint` 的完成闭包里，而那是持锁段。做法是
**闭包解锁后再算**：完成闭包只做"清 `h.maint` + 发布"，解锁后算 `changed := h.reloader != nil &&
h.reloader.Changed()`，再取锁调 `startRunLocked(changed, nil)`。中间那一小段允许 `withReport` 进入
（它的 defer 会在 `reporting` 归零时把队首 pop 起来），这正是 `maybeResumeLocked` 兜底要接住的场景，不需要额外的 `resuming` 标记。这与现状等价——今天 `startNextQueuedPrompt` → `startPrompt` → `configChanged()`
（`model.go:1536-1548`、`:1956-1962`、`reload.go:44-48`）就是每条起 run 的路径都查磁盘。

因此 `startMaint` 要拆成两层，否则持锁段里没法调它（Go 互斥量自死锁）：

```go
// startMaintLocked：调用方**已持** stateMu。五项检查 + 登记 + 发布。**不需要 changed**——
// 它只登记 maintenance，与"起 run"无关。
func (h *agentHost) startMaintLocked(kind maintKind, opCtx context.Context, cancel context.CancelFunc) (*activeMaint, error)
// startMaint：加锁 → 调 Locked → 解锁；第二返回值是 fin(ok, cause)。
func (h *agentHost) startMaint(kind maintKind) (context.Context, func(ok bool, cause error), error)

// startRunLocked：调用方**已持** stateMu。所有"起 run"的路径都走它。
// pending 非 nil 表示"这是 Submit 刚送来的那条"（此时不吃"队列空"分支）；nil 表示从队列 pop。
// 前置检查（顺序固定）。四元组 = (State, *activeRun, queueID, error)；
// queueID 只在"本次把 pending append 进队列"时非 0（取 pending.ID），其余恒 0：
//   closing              → (SubmitRefused, nil, 0, ErrClosed)   // err != nil 时 State/QueueID 无意义
//   reporting > 0 && h.shell == nil
//                        → pending != nil（Submit 路径）→ append 进队列 + QueueUpdate +
//                          (SubmitQueued, nil, pending.ID, nil)；pending == nil（pop 路径）→
//                          (SubmitRefused, nil, 0, nil)，留给 withReport/invokeGate 的兜底
//   h.maint != nil && h.maint.kind == maintAutoReload
//                        → pending != nil：合并进 maint.payload + (SubmitAwaitingReload, nil, 0, nil)
//                          pending == nil：(SubmitRefused, nil, 0, nil)
//   h.maint != nil && h.maint.kind == maintCompactAttempt
//                        → pending != nil：append + QueueUpdate + (SubmitQueued, nil, pending.ID, nil)
//                          pending == nil：(SubmitRefused, nil, 0, nil)
//   h.maint != nil（其余 5 个 kind：reload/rebuild/mcp/fetch/newResume）
//                        → (SubmitRefused, nil, 0, ErrBusy)
//   h.run != nil          → pending != nil：append + QueueUpdate + (SubmitQueued, nil, pending.ID, nil)
//                          pending == nil：(SubmitRefused, nil, 0, nil)
//   h.shell != nil        → pending != nil：ErrBusy（不 append、不 QueueUpdate，队列与 Rev 不变）
//                           pending == nil：(SubmitRefused, nil, 0, nil)
//                           // 放在 run 之后：prompt 期 `/sh` 与 run 可并存，Submit 应入队。
//                           // reporting 行已加 `&& h.shell == nil`，所以"报告在飞 + /sh"落在这里。
//   gate.Active          → pending != nil：append 进队列 + QueueUpdate + (SubmitQueued, nil, pending.ID, nil)
//                          pending == nil： (SubmitRefused, nil, 0, nil)  // 不碰队列
//   pending == nil 且队列空 → (SubmitRefused, nil, 0, nil)     // 什么都不做；changed 也不登记
// 通过后：changed 为真 → 登记 maintAutoReload，返回 (SubmitAwaitingReload, nil, 0, nil)，
// 并把 pending（Submit 路径）或本次锁内 pop 出的项（pop 路径）**按原 ID** 存进 maint.payload
// （不分配新 ID）；
// **pop 路径必须同锁内 `publishLocked(QueueUpdate{Items: 剩余项})`**——否则 UI 那条"待执行"会永远留着；
// **pop 必须发生在 changed 判定之后**，否则该项两边都不在、输入丢失。
// 否则取正文 p（pending != nil ? *pending : pop()）：分配 RunID、run.prompt = p、
// 登记 h.run、publishSnapshotLocked，**pop 路径同锁内补 publishLocked(QueueUpdate)**
// （队伍少了一条，UI 必须看到），最后 `go h.pump(run)`（锁内只 `go`，不同步等待）
// → 返回 (SubmitStarted, run, 0, nil)。
// 六条到达路径（Submit/Done 后 pop/auto-reload 完成/compact 接续/报告归零//sh 收尾）共用
// 这一个出口，正文一律取 run.prompt。
func (h *agentHost) startRunLocked(changed bool, pending *QueuedPrompt) (SubmitState, *activeRun, uint64, error)
// queueID 只有 SubmitQueued 非 0（`SubmitAwaitingReload` 的 pending 直接进 maint.payload，
// 故返回 0 避免 UI 等一条永不到来的队列项）。⚠ pop 路径压进 payload 的项**曾经**在队列里，
// 那次 pop 必须已发过 QueueUpdate；"不进 Items"只针对 Submit 路径的 payload。
```

**`closing` 的临界区规则适用于所有"启动 run / pump"的路径**，不只 `startMaint`：

| 路径 | 必须在同一个 `stateMu` 临界区内完成 |
|---|---|
| `Submit` 的 idle 分支 | 在**同一临界区**内 `changed := ...`（锁外先算好）→ `startRunLocked(changed, req)`；`SubmitQueued`/`SubmitAwaitingReload` 由它的返回值直接转译，不再内联一套 |
| `Done` 之后从队列 pop 启动下一轮 | **清 `h.run` + pop + 分配 `RunID` + 登记下一个 `h.run` 必须在同一个临界区**——否则中间会出现 `run==nil && maint==nil` 的窗口，`withReport` 可以合法插入，随后 pop 路径自己撞上 `reporting>0`。窗口消失后，这条路径上 `reporting>0` 永远不成立 |
| `maintAutoReload` 完成后启动 pending | 同上 |
| `startMaint` | 检查 `closing` + `reporting` → 登记 `h.maint` |
| `maintCompactAttempt` 成功后启动队列 | **清 `h.maint` + 发布在完成闭包的锁内段；解锁后算 `changed`，再取锁调 `startRunLocked(changed, nil)`**。`ErrClosed` 时放弃（队列已作废）；**`State==SubmitRefused && err==nil`**（报告在飞，pop 路径） 时留给 `withReport` 的 defer 兜底——**不要**判 `errors.Is(err, ErrBusy)`，这条路径的 err 是 nil。窗口由 `maybeResumeLocked` 覆盖，不再要求同临界区 |

否则 finalizer 取走等待集之后，仍可能有一条路径"检查过 `closing==false`、还没登记"就插进来启动
pump，其后续帧被 `emit` 静默丢弃，UI 永远等不到 `Done`。

`closing` 用 `stateMu` 保护的普通 `bool`（`Close` 在 `stateMu` 内置 true），**不用 `atomic.Bool`**
——锁提供的是"与登记的顺序"，而不只是可见性。

要点：`cancel` 只对 `maintCompactAttempt` / `maintRebuild` 非 nil；完成闭包用 `sync.Once` + `defer Unlock`，
所以**正常返回、提前 return、panic 三种路径**都会关闭 `m.done` 并释放锁。**同步规则**：finalizer 在
`stateMu` 内一次性取走"待等待 op 集合"（`run.done` + 当前 `maint.done`），然后锁外等待；完成闭包
在 `stateMu` 内清 `h.maint` 并发布终态快照，解锁后才 `close(m.done)`。
因此 finalizer **要么**在清之前取到了 `m`（就一定会等到它的 `done`），**要么**在清之后运行
（此时该 op 已发布终态、只剩 `close(done)` 这一步，不再改任何状态）——两种交错都安全。

- `Compact`：`opCtx` 传给 compaction 请求（现状 `session.go:572-574` 已有 `context.WithCancel`，
  这里只是把它登记进 `maint.cancel`）。
- `Rebuild`：**现状用 `context.Background()`**（`session.go:521-529`），该 ctx 真的流进摘要请求
  （`runtime/rebuild.go:124-126`）。改为传 `opCtx`——这是 `opCtx` 改造里唯一影响 TUI 行为的一处
  （只影响"取消时更快返回"，不改变成功路径）；整体用户可见改动见 §9.10。
- `Reload`/`MCP`/`Fetch`/`NewResume`：`maint.cancel == nil`（不可取消），Close **等待**它们。

**状态建模：run 与维护 op 正交**。

"prompt 内 auto-compact"不是独立活动态——`maybeAutoCompact` 在**同一个 run 的 ctx 与 cfg 内**同步执行
（`loop.go:423-461`），而 UI 在自动压缩期间仍允许普通 run 键位（`compactstate.go:44-46,82-85`）。
若把它当成独立 `opKind`，`SetModel`/`Cancel`/`Close` 的语义会随实现选择而漂移。因此用两个正交字段：

```go
// 至多一个前台 run。phase 表示它当前在做什么，run 的身份（RunID/cancel）不变。
type activeRun struct {
	runID  string
	prompt QueuedPrompt   // 本条 run 的正文（Submit 的 pending 或锁内 pop 出的项）
	cancel context.CancelFunc
	phase  runPhase   // phasePrompt | phaseAutoCompact
	// done 在 pump goroutine 完全退出（含 Done 帧）后关闭。关闭规则同 maint：
	// 锁内清 h.run + 发布快照 → 解锁 → close(done)，sync.OnceFunc 幂等。
	done   chan struct{}
}

// 至多一个维护 op（与 run 互斥，见下）。
type maintKind int
const (
	// 没有 maintNone 零值：空闲由 `maint == nil` 表示，避免 nil 与零值两种表示并存。
	maintCompactAttempt maintKind = iota // 手动 /compact 的一次尝试（含两次尝试之间的 sticky 门禁）
	maintAutoReload       // Submit 前的自动 reload
	maintReload
	maintRebuild
	maintMCP
	maintFetch
	maintNewResume
)
type activeMaint struct {
	kind    maintKind
	cancel  context.CancelFunc // 仅 maintCompactAttempt / maintRebuild 非 nil
	done    chan struct{}
	payload *QueuedPrompt      // 仅 maintAutoReload：合并进来的 pending（后到覆盖 Text/Display）
}
```

`Host` 的活动槽只有 `run *activeRun` 与 `maint *activeMaint` 两个（另有 `gate` 表 sticky 门禁、第三槽 `shell`，以及 `binding`/`desired`/`applied`/`txq`/`attachments` 等字段）。
**派生规则**（实现必须照此，不能各自解释）：

| 情形 | 等价的"状态" |
|---|---|
| `run == nil && maint == nil && !gate.Active` | idle |
| `run != nil && run.phase == phasePrompt` | prompt |
| `run != nil && run.phase == phaseAutoCompact` | **prompt**（继承 prompt 的全部语义，只额外让 `Snapshot.Operation` 显示 `auto-compact`） |
| `maint != nil && maint.kind == maintCompactAttempt` | compact-attempt（此时必然 `gate.Active`） |
| `run == nil && maint == nil && gate.Active` | attempts-between |
| `maint != nil && maint.kind` ∈ {autoReload, reload, rebuild, mcp, fetch, newResume} | maintenance |

**`run.phase` 的转移（必须按此实现）**

| 触发 | `run.phase` | `gate` |
|---|---|---|
| `CompactionStart{RunID}`（**每次尝试**都发，含重试；写 `Active/Automatic`，`Attempt` 取 `CompactionStartEvent.Attempt`——host 不得再 `++`；`startMaintLocked` 的 `++` 只服务手动 compact-attempt，与本行无关——**保留** `LastErr`） | `phaseAutoCompact` | `{Active:true, Automatic:true, Attempt:n}` |
| `Compaction{Ev.Retrying=true}` | 不变 | 只更新 `Attempt`/`LastErr` |
| `Compaction{Ev.Retrying=false}`（成功或最终失败） | 回到 `phasePrompt` | 归零 |
| `Done{RunID}`（兜底，覆盖被中断的压缩） | 回到 `phasePrompt` | 归零 |

`Snapshot.Operation` 与 `Snapshot.Gate` 在**同一次原子发布**里更新，因此不会出现
"`Operation=prompt` 而 `Gate.Active=true` 且无 attempt"这种派生表覆盖不到的组合。

**兜底规则**：

- `maintenance` 时：所有写方法 `ErrBusy`；`Submit` 返回 `ErrBusy`（**不是**入队——现有 UI 在维护期直接拒绝，
  `model.go:1480-1485`）；`Snapshot`/`SubAgentsSnapshot`/`ResumeHint`/`Commands` 可读。
  唯一例外：`maintAutoReload` 时 `Submit` 允许，且**合并**进同一个 pending（§4.4）。
- auto-compact 阶段**继承 prompt**：`Submit` 入队、`SetModel`/`SetThinking` 允许（pending）、
  `Cancel` 取消**同一个 run**（`run.cancel`）。阶段结束后 `phase` 回到 `phasePrompt`，
  **不新建 run、不丢 RunID**。
- `maintCompactAttempt` 与 `phaseAutoCompact` 是**两回事**：前者是手动 `/compact`、与 run 互斥；
  后者在 run 内。

| 方法 | idle | prompt（含 auto-compact） | compact-attempt | attempts-between | maintenance |
|---|---|---|---|---|---|
| `Snapshot` / `SubAgentsSnapshot` / `ResumeHint` / `Commands` | 读 | 读 | 读 | 读 | 读 |
| `SessionView` | 读 | `ErrBusy` | `ErrBusy` | `ErrBusy` | `ErrBusy` |
| `StatusReport` / `SessionReport` / `MemoryReport` / `PerfReport` | 读 | `ErrBusy` | `ErrBusy` | **读** | `ErrBusy` |
| `Submit` | 启动 | 入队 | 入队 | 入队 | `ErrBusy`（`maintAutoReload` 除外：合并 pending） |
| `Cancel` | false | 取消 `run.cancel` | 取消本次尝试（门禁保持） | false | **`maintRebuild` → true（调 `maint.cancel`）；其余 → false**（§4.6） |
| `Compact` | 执行 | `ErrBusy` | `ErrBusy` | 执行（retry） | `ErrBusy` |
| `Rebuild` / `Reload` / `SetMCP` / `FetchModels` | 执行 | `ErrBusy` | `ErrBusy` | `ErrBusy` | `ErrBusy` |
| `NewSession` / `Resume` | 执行 | `ErrBusy` | `ErrBusy` | `ErrBusy` | `ErrBusy` |
| `SetModel` / `SetThinking` | 执行 | **允许**（pending） | `ErrBusy` | `ErrBusy` | `ErrBusy` |
| `ListModels` / `ListSkills` / `Skills` / `SkillDetail` / `ComposePrompt` | 读 | 读 | 读 | 读 | 读（`ListModels` 的 fetched-id 判定读 `desired`；`Skills`/`SkillDetail`/`ComposePrompt` 读 binding 的 `skills`） |
| `AttachTool` | `ErrNoSuchCall` | 附着（仅该 run 的活调用） | `ErrNoSuchCall` | `ErrNoSuchCall` | `ErrNoSuchCall` |
| `Invoke` | 按命令 | 按命令 | 按命令 | 按命令 | `ErrBusy` |
| `Close` | 执行 | 可调（幂等，返回同一 error） | 可调 | 可调 | 可调（幂等） |
| `Events` | 读 | 读 | 读 | 读 | 读（关停后返回已关闭的 chan） |
| `ListSessions` | 读 | 读 | 读 | 读 | 读（幂等） |
| `ResumeHintBeforeClose` | 读（Close 前为 `""`） | 读 | 读 | 读 | 读（Close 开始时拍下并冻结的值；Close 前未冻结，返回 `""`） |

**`reporting > 0` overlay**：**所有会改写 host 状态的项**（写方法 + 启动 op）在 `reporting > 0` 时
返回 `ErrBusy`——包括 `Compact`/`Rebuild`/`Reload`/`SetMCP`/`SetModel`/`SetThinking`/`FetchModels`/
`NewSession`/`Resume`。（`Submit` 不在此列，见下。）原因：报告在锁外读
`reg`/`telemetry`/store，op 同时改写它们就是竞争。**纯投影读不受影响**（`Snapshot`/`Events`/
`ListModels`/`ListSkills`/`SkillDetail`/`ComposePrompt`/`ListSessions`/`ResumeHint*`——它们没有
error 返回值，也没有竞争面）。`Invoke` 的降级必须**在 resolve 之前**判，否则闭包已经把 `desired` 写了：

```go
// invokeGate 一次持锁完成全部准入判定（避免 TOCTOU）。**不租 reporting**——否则
// /compact /new /resume /reload /rebuild /mcp /models fetch 会先把自己计成"报告在飞"，
// 再被 startMaint 的 reporting>0 拒掉，永远不可用。
// 写命令的互斥由它自己持有的 Host 方法负责（startMaint 在那一步才查 reporting）。
func (h *agentHost) invokeGate(line string) (release func(), err error) {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	switch {
	case h.closing:
		return nil, ErrClosed
	case h.shell != nil && commandWrites(line):
		return nil, ErrBusy                       // /sh 在飞：只拦会写 host 状态的命令
	case h.maint != nil && h.maint.kind != maintCompactAttempt:
		return nil, ErrBusy                       // reload/rebuild/mcp/fetch/new-resume/auto-reload
	case h.maint != nil || (h.gate.Active && h.run == nil):
		// 只有压缩两态（尝试在飞 / 两轮之间）才用 allowlist。attemptInFlight 只按
		// maint.kind 判——**不能**用 gate.Attempt>0 代替。
		inFlight := h.maint != nil && h.maint.kind == maintCompactAttempt
		if !compactingAllows(line, inFlight) { return nil, ErrBusy }
	case h.reporting > 0 && commandWrites(line):
		return nil, ErrBusy                       // 报告在飞 + 本命令会写 host 状态；auto-compact 期不拦
	}
	return func() {}, nil
}

func (h *agentHost) Invoke(ctx context.Context, line string) (Outcome, error) {
	name, rest := splitSlash(line)          // 与 ResolveOutcome 同口径；name 在此可见
	release, err := h.invokeGate(line)
	if err != nil { return Outcome{}, err }
	defer release()
	// 分派命中即返回：不建 commandLive、不 commit delta（这些命令改的是 host 状态）。
	if out, ok, err := h.dispatchCommand(ctx, name, rest); ok { return out, err }
	// …其余：makeCommandLive → buildCommandRegistry
	//   out, err := reg.ResolveOutcome(line)
	//   if err != nil || !out.Handled { return Outcome{}, ErrNotACommand }
	//   if out.Kind == runtime.SlashAction && replOnly[name] { return Outcome{}, ErrUnsupported }
	//   → commitCommandDeltaFrom(live, baseline)
}
// commandWrites **只判"会不会写 host 状态"**（决定 reporting>0 时的降级）。写 → true：
//   /model /think /effect /mcp /new /resume /reload /rebuild /compact /trust /models fetch
// 只读 → false（commandWrites 不检查 reporting；但四个报告经 withReport，仍会互斥）：
//   /models /status /session /memory /perf /help /exit …
// slash 的四态准入**不**从这里派生，见下面的 compactingAllows。
// **/trust 在写栏**（它改 trust store，报告会读 Snapshot.Trust）。
// /sh **进写栏**（commandWrites 返回 true）；它改共享 shell 状态（变量/环境/函数/别名/cwd，
// `sessionshell/shell.go:13-25`）且同步阻塞最长 2min。调用方放独立 goroutine（不占 Invoke 的
// "立即返回"）；**输出只走 `Outcome.Text`**（不另发 `Notice`，否则 UI 会重复一行）。
// `h.shell *activeShell{ done chan struct{}; cancel context.CancelFunc }` 是**第三个等待槽**
// （**`h.shell` 只表示"在飞登记的 `/sh`"**；跑命令用的 shell 实例是 §5 的 `shell` 字段
// `*sessionshell.Shell`，装配时取一次。两者不是同一个东西，别混）：
// §4.6 第 2 步先 cancel、第 3 步再**有界**等 done（`ShellGrace`，默认 2s）；`Snapshot.ShellBusy = h.shell != nil`。
// **登记与收尾都必须在 `stateMu` 内**（与 run/maint 同规则）：
//   登记：复检 `closing`（→ `ErrClosed`，不登记不发布）+ `if h.shell != nil { return ErrBusy }`（不许覆盖在飞登记）
//         + 建 `opCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)`（超时文案要与 `prompts.RunShellCommand` 一致；但它自建 Background ctx、`finalize` 取消不到，只能在 host 侧重写）+ 写 `h.shell` + 发布，再解锁跑 **shell 实例的方法**：`code := sh.Run(opCtx, rest, sessionshell.RunOptions{Stdout: &out, Stderr: &out})`
//         （`shell.go:235`；`sessionshell` **没有**包级 `Run`，包级只有 `Exit`/`RunOnce`/`New`）
//         **`sh` 由 host 自持**（§5 的 `shell *sessionshell.Shell`，装配时 `run.ShellFromTools(b.tools)` 取一次）
//         `out` 是 `bytes.Buffer`，跑完后 `ShellResult.Text = out.String()`；超时分支置 `TimedOut = true`
//         并在 `Text` 尾部追加 "…(timed out)"；`code != 0` 只写进 `Text`，**不**算 host 错误。
//         **三条守卫**（搬迁时别丢，`prompts/shell.go:48-58` 现在就有）：
//           ①`rest` 空 → 返回 `usage: /sh <command>`（**不**跑 shell）；
//           ②`sh == nil`（`--no-tools` / 工具未接线，`options.go:57-68` 返回 nil）→
//             `/sh: this session has no shell (tools are disabled)`；**不得**对 nil 调 `sh.Run`（`shell.go:235` 解引用 `s.runSem`，会 panic）；
//           ③超时（`opCtx` 到期）→ `TimedOut = true`。
//   收尾：锁内 `h.shell = nil` + 发布 → 解锁 `close(done)`（`sync.Once`）→ **锁外**算 `changed`
//         → **再取 `stateMu`** 调 `maybeResumeLocked(changed)`（否则 `/sh` 期间被拒的队首 prompt
//         永远没人 pop）。`close(done)` 必须在重新取锁之前。
// **/effect 别漏**：独立注册条目、与 /think 共用 thinkAction。
// **不改 `prompts/registry.go` 的 `/models` 闭包**（它是 `cli/prompts` 的**共享**注册表，REPL 也用它；
// §2 明写"不做共享注册表的删除或改造"）。TUI 侧靠分派表在 `ResolveOutcome` **之前**命中
// `/models fetch`，闭包根本走不到；REPL 保持原行为。
// **分派匹配口径**：去前导 `/` → `IndexAny(" \t")` 切出 `name` 与 `rest`（`rest` 再做 `TrimSpace`）。
// 表项是 **(name, restPolicy)**，不是只比 name。五种策略：
// 命中语义：`dispatchCommand` 返回 `(out, ok, err)`；`ok=true` 表示"这条命令归 host"——
// **包括 usage 拒绝**（`EmptyOnly`/`Keyword` 的 rest 非空 → `ok=true, out.Text=usage, err=nil`）。
// `ok=false` 有三种：表内无此 name（`/help` `/model` `/think`…）、`Exact` 不匹配
// （裸 `/models`、`/models fetch xyz`）、`NonEmpty` 的 rest 为空（裸 `/mcp`）——都交给 registry。
//
// **result → Outcome 映射**（命中项必须逐类写死）：
//   `/new` `/resume`：**不在分派表**——UI 直接调 `h.NewSession`/`h.Resume`（`Outcome` 装不下
//                     `SessionResult.View`），裸 `/resume` 是 UI 的 picker。
//   `/models fetch`：`FetchResult.Text → Outcome.Text`。
//   `/sh`：`ShellResult.Text → Outcome.Text`（类型见 §6 的 `ShellResult`）。
//   `/compact`：`Outcome{Text: r.Summary, Compact: &r}`——UI 用 `r.Event` 更新 compaction card、
//               用 `r.SaveWarning` 报保存失败（**不能**只留 Text）
//   `/rebuild`：`Outcome{Text: r.Summary, Rebuild: &r}`——卡片正文取 `r.Body`，摘要行取 `r.Summary`
//   `/reload`：`Outcome{Text: strings.Join(r.Summary, "\n"), Reload: &r}`
//   `/status` `/session` `/memory` `/perf`：这几个 Host 方法直接返回 `string` → `Outcome.Text`
//   usage 拒绝：`Outcome{Text: usage}`；出错：`return Outcome{}, err`。
//   Exact("fetch") ——`/models fetch` 仅 `rest == "fetch"` 命中；裸 `/models` 与 `fetch xyz`
//                    回落 registry（与现状等价，不额外收紧）。
//   Any            ——`/sh`：`rest` **原样透传**（`runShell(ctx, rest) (ShellResult, error)`）。
//   Keyword        ——`/perf`：只接受 `reset`（经 `agenthost.ResetArg`，3a 上移的纯值版），其余非空 → usage。
//   EmptyOnly      ——`/compact` `/reload` `/rebuild` `/status` `/session` `/memory`：`rest` 非空时
//                    返回 usage 文案，**不回落 registry**（这些 Host 方法不收参数）。
//   NonEmpty       ——`/mcp`：`rest` 非空 → 按下面 `strings.Fields` 解析成 `(name, on)` 再
//                    `h.SetMCP(ctx, name, on)`；`rest` 为空 → **不命中**，
//                    回落 registry 的 picker 混合命令。
// splitSlash(line)：(name, rest)。无前导 `/`（或空/纯空白）→ ("", "")；
// 有 `/` 时 name 取 `/` 与首个 ` \t` 之间（**小写不折叠**），rest 去首尾空白。
// `Invoke("")`/`Invoke("/")`/纯空白 → name=="" → 直接返回 ErrNotACommand（不进 invokeGate）。
// 大小写：registry 的 `ResolveOutcome` 是**大小写敏感**的（`r.commands[name]` 直接查表）；
// 分派表也不折叠，保持一致——不要在这里 ToLower。
// **例外**：`compactingAllows` 的四态准入沿用现状的 `ToLower`（`compactstate.go:136`），
// 它判的是"哪个命令被允许"，与匹配哪些命令无关；`/HELP` 在压缩态仍按 `/help` 放行。
// 切分要先 `TrimLeft(" \t")`（与 `slashcommand.go:381-392` 同），再 `IndexAny`。
// **/skill 归 UI 拦截**（model.go:1626,1629,1638 在 registry 之前），host 不判它。
//
// **slash 的四态准入不从这里派生**，由 host 谓词 `compactingAllows(line, attemptInFlight)` 给
// （语义搬自 compactstate.go:130-149，另外补上现状在 allowlist **之前**的特判
// `/compact → !attemptInFlight`：exit/quit/help 恒真、status/session/memory/perf 在 !inFlight 放行、
// /compact 在 !inFlight 放行、其余拒绝）。

```
四个报告之间互斥
（同为 `reporting>0` 时第二个 `ErrBusy`）。**`Submit` 的 idle/attempts-between 分支遇 `reporting>0`
改为入队并返回 `SubmitQueued`**（队列只追加，不碰报告读的字段），不要静默丢弃输入。

**`closing` 列**（关停已开始，`Close` 已在 `stateMu` 内置 `closing=true`）：

| 类别 | `closing` 下的行为 |
|---|---|
| 写方法（`Submit`/`NewSession`/`Resume`/`Compact`/`Rebuild`/`Reload`/`SetMCP`/`SetModel`/`SetThinking`/`FetchModels`） | `ErrClosed` |
| `Invoke`（**含只读命令**：`invokeGate` 先判 `closing`） | `ErrClosed` |
| `AttachTool` | `ErrClosed`（已有附件在关停第 2 步被分离） |
| `Cancel` | `false` |
| `SessionView`、`StatusReport`/`SessionReport`/`MemoryReport`/`PerfReport` | `ErrClosed`（与 §4.7 的"报告须 `!closing`"一致） |
| `Snapshot`/`SubAgentsSnapshot`/`Commands`/`ResumeHint*`/`ListSessions`/`ListModels`/`ListSkills`/`Skills`/`SkillDetail`/`ComposePrompt` | 可读 |
| `Events` | 返回已关闭的 chan；UI 读到零值 `Event` 即视为流结束、**不再 re-arm**（否则 tea.Cmd 空转） |

**`Close` 完成后**：`Snapshot`/`Commands` 返回关停前的冻结副本；`SubAgentsSnapshot` 调用时采样；`ShutdownAndWait` 正常返回后为空投影，但 grace 超时的残留 job 仍可能被采样到；`ResumeHint()` 与
`ResumeHintBeforeClose()` 都返回 `resumeHintFrozen`（关停后不再重算、不查 store）——否则超时路径会打印空 hint。

`Invoke` **先走 host 自持的分派表**（`/compact /reload /rebuild /memory /session /status /perf /sh /models-fetch`——前几个在
registry 里的 `Action` 是空函数（`registry.go:453-484` 自述 "never reached"）或干脆没注册
（`/memory` `/rebuild`）；后两个的理由见下。
`/sh`、`/models fetch`、`/mcp <rest>` 也进分派表（`/mcp` 用 `NonEmpty`，裸形式回落 registry）：
- `/mcp` 带参若走 registry 闭包，`maintMCP`/`OpMCP`/`syncMCPTools`/快照发布全都不会发生
  （闭包只改 manager，delta 为空）——`Snapshot.MCP`/`Snapshot.Tools` 会停在旧值。
  分派表把 `rest` 按 `strings.Fields` 切成 `name` + 可选 `verb`：先在 `Snapshot.MCP` 里查
  `name`，**未命中直接返回** `mcp: unknown server %q` + 服务器列表（不调 `SetMCP`、不取反）；
  命中后 `on|enable|start` → true、`off|disable|stop` → false、缺省或 `toggle` → 取该 server 的
  `Active` 取反，再调 `h.SetMCP(ctx, name, on)`。
  **裸 `/mcp` 归 UI**（picker 拦截，与 `/model` 同）：host 的 `dispatchCommand` 对它返回
  `ok=false`；**带参形式绝不回落**（带参必命中 `NonEmpty`），`ok=false` 的裸形式只有 UI
  未拦截时才会落到 registry 的 `/mcp`（只读列表，不改状态）。prompt 期的拒绝由 host 侧
  `idleOnly(line)` 负责（3d 把现状 `slashNeedsIdleContext` 的名单 `model.go:1581-1591` 搬进来）；
  压缩两态与 `reporting`/`closing` 由 `invokeGate` 负责；UI 不再保留该 guard。
  `idleOnly(line) bool` 的名单取自 `model.go:1584-1587`（`mcp`/`memory`/`status`/`perf`/`session`/`compact`/
  `rebuild`/`reload`/`resume`/`new`）。判据与现状 `model.go:1605` 一致：**只在 run 在飞
  （`h.run != nil`，即 prompt/auto-compact）时拒绝**——`dispatchCommand` 命中后判
  `if h.run != nil && idleOnly(line) { return Outcome{}, ErrBusy }`。**压缩两态不归它判**：
  compact-attempt / attempts-between 全权交给 `invokeGate` 的 `compactingAllows`（`/compact` 的 retry
  特判与 `!attemptInFlight` 的 `/status` 放行不得在这里被提前拦掉）。
  未知 verb 与未知 server 的文案直接对齐 `ApplyMCPCommand`
  （`internal/cli/prompts/skillmcp.go:128`，函数体 `:129-163`）：
  `mcp: unknown server %q` + 服务器列表、`mcp: unknown action %q (want on|off|toggle)`，不静默取反。

- `/models fetch` 的 `Action` 签名是 `func(args string) string`，**没有 ctx、没有 error**，
  塞不进 `ErrBusy`；只有走 `h.FetchModels(ctx)` 才有唯一守卫。
- `/sh` 的 ctx 由 prompts 闭包内部自建（`shell.go:56`），host 拿不到它 → `finalize` 无法 cancel。
  走 `h.runShell(ctx, args)` 才能把 opCtx 的所有权收回 host。

**`/jobs` `/trust` 继续走 registry**：闭包捕获 host 独占对象（jobs / trust），装配时注入即可。**再**落到 `registry.ResolveOutcome` 处理模板/插件/`/model`/`/think` 这类有真实闭包的。它**不自带一套 allowlist**：分派后仍复用 §4.3 的派生状态判定。
`SelectSkills` 不在 Host 上（UI 草稿态）。

**slash 四态矩阵**（与现状 `slashNeedsIdleContext` `model.go:1581-1591` + `compactingCommandAllows` 对齐；
"依据"列的 idleOnly 指 host 搬入后的 `idleOnly(line)` 谓词，它**只在 prompt 列生效**（`h.run != nil`）；compact 两列的判定机制是 `invokeGate` 的 `compactingAllows`。`auto-compact` 列与 prompt 列相同，表中省略）

| 命令 | prompt | compact-attempt | attempts-between | 依据 |
|---|---|---|---|---|
| `/exit` `/quit` | **UI 本地**（不经 `Invoke`） | 同左 | 同左 | 同左——`model.go:1598-1600` 现在就拦截；`invokeGate` 不判它们 |
| `/help` | 允许 | 允许 | 允许（`compactingAllows` 恒真） | allowlist 首分支 |
| `/status` `/session` `/memory` `/perf` | 拒绝 | 拒绝 | 允许 | prompt 列：`idleOnly`；compact 两列：`compactingAllows`（`!attemptInFlight`） |
| `/model` `/think` `/effect` | 允许 | 拒绝 | 拒绝 | allowlist 未含 |
| **`/models`（查看/筛选）** | 允许 | 拒绝 | 拒绝 | 只读 `ListModels` |
| **`/models fetch`** | **拒绝** | **拒绝** | **拒绝** | 与 `FetchModels` 同判据（会写 desired catalog） |
| **`/compact`** | 拒绝 | 拒绝（`retryCompaction` no-op） | **允许 → retry** | prompt 列：`idleOnly`；compact 两态：`compactstate.go:200-205` 在 allowlist 之前特判 |
| `/mcp` `/rebuild` `/reload` | 拒绝 | 拒绝 | 拒绝 | prompt 列：`idleOnly`；compact 两列：`compactingAllows` 未含 |
| `/resume` `/new` | **UI 直调** `Host.Resume`/`NewSession`（不进 `Invoke`） | 同左 | 同左 | `Host` 自身按矩阵返回 `ErrBusy`/`ErrClosed` |
| `/trust` `/sh` `/jobs` | 允许 | 拒绝 | 拒绝 | prompt 列：不在 `idleOnly`；compact 两列：`compactingAllows` 未含 |
| `/skill` | **UI 草稿**，不产生 prompt | **UI 拒绝** | **UI 拒绝** | 执行方 = **UI**（`model.go:1626-1640` 在 registry 前拦截）；host 看不见它，`commandWrites` 也不含它 |

> `/rebuild` 的 TUI 特判在 **`model.go:1794`**（`compactstate.go:200` 是 `/compact` retry，两者不要混淆）。

### 4.4 运行中输入队列（含门禁与自动 reload）

现状：运行中输入进 FIFO（`model.go:1510-1526`）；两个 seam 都 drain——工具批次后
`GetSteeringMessages`（`loop.go:367-373`）与结束前 `GetFollowUpMessages`（`loop.go:330-340`，
人类队列优先，`session.go:452-464`）；门禁是 sticky compacting（`compactstate.go:34-53`）；
pop 后启动下一轮（`model.go:1536-1548`）。

```go
type QueuedPrompt struct {
	ID     uint64
	Text   string                 // compose 后的正文（hook、prompt 模板、steering 都用它）
	Content agentcore.ContentList // 已解析的图片引用等；由 Submit 在锁外 `ui.BuildUserContent` 产出
	Display string
}
// `Content` 是 `ui.BuildUserContent(Text)` 的结果（`(ContentList, error)`），**必须随队列项一起带**：
// 只带字符串会在入队/接续后丢掉本地图片。`Submit` 在锁外构造它；`pump` 用它作为首轮 user message
// 的 Content（`Text` 只用于 hook / 显示）。
// ID 由 host 的 nextQueueID（uint64、stateMu 保护）分配。**分配点唯一**：`Submit` 在取 `stateMu`
// 之后、调 `startRunLocked` 之前，为一条**新的** pending 分配一次（`h.nextQueueID++; p.ID = h.nextQueueID`）。
// `startRunLocked` 自己不分配 ID，只读 `pending.ID`，按去向写进队列 / `maint.payload` /
// 原样返回为 `SubmitResult.QueueID`。之后这条 prompt 的任何流转（合并、被 pop 进 `maint.payload`、
// 从 payload 起 run、再回队）**一律复用原 ID，绝不重新分配**。

type SubmitRequest struct {
	Raw     string
	Skills  []SkillSelection
	Display string
}
// 调用方不带 Content：正文一律由 host 从 Raw+Skills compose 出来，再由 host 解析成
// `QueuedPrompt.Content`（调用方自带已规范化内容会绕开 compose 与技能块）。
// `activeRun.prompt` 是 `QueuedPrompt` 值，因此 Content 自然随 run 传递。
type SubmitState int
const (
	SubmitQueued SubmitState = iota
	SubmitStarted
	SubmitAwaitingReload
	SubmitRefused       // 不启动、不入队；`err` 说明原因（`ErrClosed` / `ErrBusy` / nil）。
	                    // 它就是"这次没起 run"的统一信号，pop 路径大量返回它（内部用）。
	                    // **是否要把 payload 重新入队，由调用路径自己的契约决定**（不能只看 err）：
	                    // auto-reload 的失败分支必须回队（见 §4.4）；`closing` 不回；hook 阻断发生在
	                    // run 内（`Done{Err}`），不走这条。
)
type SubmitResult struct{ State SubmitState; RunID string; QueueID uint64 }
// QueueID 只对 SubmitQueued 非 0（Start/AwaitingReload/Refused 均为 0）：
// AwaitingReload 的 pending 直接进 maint.payload，从不进 QueueUpdate.Items。
// 合并进 autoReload 的 pending 时保留首个 ID（后到的整体覆盖 Text/Content/Display，不重新分配）——
// 它本身仍返回 0，ID 只用于 maint.payload 内部的稳定标识。
```

**唯一构造顺序**：

```text
Raw ──ComposePrompt(Skills)──► composed ──ui.BuildUserContent(composed.Prompt)──► QueuedPrompt{Text: composed.Prompt, Content: 结果, Display: Raw}
                           └─► Display = Raw（若调用方显式传了 Display 则用它）
```

**先构造 Content 再 compose 会丢技能块**，顺序写死在 host 内。

**`BuildUserContent` 返回 error 时：降级为纯文本，不拒绝提交**（现状就是
`session.go:478-481`：`content = ContentList{NewTextContent(item.prompt)}`）。理由：坏图片引用
（路径失效、格式不支持）不该让整句话发不出去；`Text` 已经在 `ComposedPrompt` 里，
降级后语义完整。**唯一的区别**：降级时 `QueuedPrompt.Content` 不含图片块，用户看到的是
"图片没带上但话发出去了"，不是"提交失败"。不要为此新增 `SubmitState`。

**`UserPromptSubmit` hook 必须保留**（现状 `session.go:654-665`），位置是 **pump 内、首轮请求之前**
——与现状 `startPrompt` 完全同点，因此六条起 run 的路径**自动全覆盖**，且每条 run 只跑一次：

```go
// pump 内、**`buildConfig()` 之前**（锁外）——顺序写死，否则 hook 回写的 `h.reminders`
// 进不了本次 run（现状 `session.go:654-665` 就是这个顺序，buildConfig 在 `:675` 的 startRun 实参里）。
// 完整顺序：emit(RunStarted)（pump 首发）→ UserPromptSubmit hook → buildConfig() →
//          applied.Store + 发布 → StartRun：

if h.dispatcher != nil {
	pc := runtime.RunConfig{Reminders: h.remindersSnapshot()}   // 自取 stateMu、锁内拷指针（字段赋值有保护；providers 靠"StartRun 前才 Register"的时序）
	if block, reason := runcli.DispatchUserPromptSubmit(ctx, h.dispatcher, &pc, h.hookDeps, run.prompt.Text); block {
		h.stateMu.Lock(); h.reminders = pc.Reminders
		h.publishLocked(Notice{Text: "prompt blocked by hook: " + reason})   // 唯一 sequencer
		h.stateMu.Unlock()
		h.emit(Done{RunID: run.runID, Err: fmt.Errorf("prompt blocked by hook: %s", reason)})
		return                                                       // 不产生请求、不写会话
	}
	h.stateMu.Lock(); h.reminders = pc.Reminders; h.stateMu.Unlock()
}
```

- **`Notice` 一律经 `publishLocked`**（session-scoped 帧只能由唯一 sequencer dispatcher 发送，
  `Rev` 也必须单调）；因此这里要**短暂取一次 `stateMu`**，发完立刻解锁——与 `reminders` 回写
  合并成同一次临界区。
- **阻断的语义**：`RunStarted` 已发、随即 `Done{Err}`——保持"每个 `RunID` 有起有终"的不变式；
  不 append user message、不写会话、不计入队列（该项已从队列 pop 出）。
- **入队的 prompt 不提前跑 hook**：`Submit` 在 prompt/gate/`reporting>0` 期只入队，hook 等它
  真正启动时（pump 内）再跑——这正是现状行为，也保证"一条 prompt 只跑一次 hook"。
- `SubmitResult` **不需要** `HookBlocked` 字段（阻断发生在 run 内，通过 `Done{Err}` 表达；
  auto-reload 的兜底因此也不会误判）。

**队列状态机**

| 条件（派生状态） | Submit | drain/pop |
|---|---|---|
| idle | 启动，`SubmitStarted` | pop 禁止 |
| prompt（含 auto-compact） | 入队 + `QueueUpdate`，`SubmitQueued` | 允许（两个 seam） |
| 门禁 active | 入队 + `QueueUpdate`，`SubmitQueued` | 禁止，直到门禁解除 |
| `maintAutoReload` | 登记/合并 pending，`SubmitAwaitingReload` | 禁止 |
| 其它 maintenance | `ErrBusy` | 禁止 |
| idle / attempts-between **且 `reporting>0`** | 入队 + `QueueUpdate`，返回 `SubmitQueued`（仅当 `shell == nil`；`reporting>0` 且 `/sh` 在飞按 `startRunLocked` 顺序落到 `/sh` 行 → `ErrBusy`） | 禁止（`withReport` 的 defer 在归零时接续） |
| **`/sh` 在飞（`ShellBusy`）** | **无 activeRun 时 `ErrBusy`**（避免新 run 与 `/sh` 抢同一个前台 shell 槽）；prompt 期与 run 可共存，按 prompt 行入队（`startRunLocked` 的 `h.run != nil` 在前、`h.shell != nil` 在后），返回 `SubmitQueued` | 禁止 |
| closing | `ErrClosed` | 禁止，队列丢弃 |

**`maintAutoReload`：不可取消**

`Spec.Reloader` 的类型改为 **agenthost 自持的窄接口**（不是 `*run.Reloader`）：
```go
type Reloader interface {
	Changed() bool
	// Reload 阻塞直到装配完成（不可取消）。失败时返回 err。
	Reload() (ReloadOutcome, error)
}
// ReloadOutcome 就是 `run.ReloadResult` 的字段集（`reload.go:72-77`），**不裁剪**——
// applyReload 需要 Env（Tools/SysPrompt/Skills/Plugins/Memory/Schedule/Provider…）、
// Settings（模型/协议/记忆开关/ToolPolicy）、Hooks 与 Summary 全部四个字段。
type ReloadOutcome struct {
	Env      run.Env
	Settings run.ReloadSettings
	Hooks    hooks.HookSet
	Summary  []string
}
```
测试注入"阻塞到测试释放才返回"的 fake 就能稳定停住；生产用下面这个适配器包 `*run.Reloader`。

**适配器必须导出**（`cmd/pigo/main.go` 在包外，拿不到未导出的 `runReloader`）。
**`Reload()` 必须先判 nil**（`(*run.Reloader).Reload()` 的四条失败路径全部 `return nil, err`，
`reload.go:160/166/171/182`；无条件解引用 = 每次失败必 panic，而失败分支是 G15 的必测路径）：

```go
// 两个方法都要转发（接口要 Changed() bool + Reload()）
type runReloader struct{ r *run.Reloader }

func NewRunReloader(r *run.Reloader) Reloader { return runReloader{r: r} }

func (a runReloader) Changed() bool {
    return a.r != nil && a.r.Changed()
}

func (a runReloader) Reload() (ReloadOutcome, error) {
    if a.r == nil { return ReloadOutcome{}, errors.New("reload is not wired in this run") }
    r, err := a.r.Reload()
    if r == nil { return ReloadOutcome{}, err }
    return ReloadOutcome{Env: r.Env, Settings: r.Settings, Hooks: r.Hooks, Summary: r.Summary}, err
}
```

main.go 那一行的写法：`Reloader: agenthost.NewRunReloader(opts.reloader)`——
传**已有的 `*run.Reloader` 值**（`main.go:328` 的 `opts.reloader = newReloader(...)`），
**不要**写 `&run.Reloader{...}`（它的 `load/watched/stamps/mu/current` 全未导出，包外填不了）。
包一层的理由：`Spec` 收 `agenthost.Reloader`（`Reload() (ReloadOutcome, error)`），
与 `*run.Reloader` 的 `Reload() (*run.ReloadResult, error)` **签名不同**。

`Reloader.Reload()` 没有 context（`reload.go:154-180`），且**返回前就关闭旧 MCP 与"新配置关掉 memory"时的 Memory 并写
`r.current`**（`reload.go:209-229`）。因此它与手动 reload 同属"不可取消"：

- `activeMaint` 的 `cancel` 仅在 `maintCompactAttempt` / `maintRebuild` 时非 nil；其余 maintenance 为 nil（不可取消）。
- `Cancel()` 在 `maintAutoReload`（以及除 `maintRebuild` 外的全部 maintenance）返回 **false**，
  且**不改变** pending：不启动、不丢弃。（`maintRebuild` 返回 true 并调 `maint.cancel`，见 §4.6。）
- `Close()` 等待它完成（§4.6）。
- reload 结束后（成功应用 / 失败发 `ReloadNotice` 并保留旧配置）**两者都继续**该 pending prompt
  （与 `model.go:791-792,817-819` 一致）：完成闭包里清 `h.maint` + 发布，解锁后算 changed，再
  取锁调 **`startRunLocked(appliedChanged, m.payload)`**（把 payload 当 pending 传入，**不要**传 nil——
  传 nil 会去 pop 队列，丢掉这条）。**判据写死为 `State == SubmitRefused && !errors.Is(err, ErrClosed)`**
  （窗口里被 `/reload` `/sh` 抢先时会返回 `SubmitRefused`，**err 可能是 `ErrBusy`**，不能要求
  `err == nil`；`SubmitQueued`/`SubmitAwaitingReload` **已经**入队/入 payload，重复 append 会跑两遍）：
  在**同一临界区**把 `m.payload` append 进队列 + `publishLocked(QueueUpdate)`；
  `ErrClosed` 时放弃（队列已作废）。
  **回队细节写死**：append 的是**同一个 `m.payload` 指针**——**复用**它已有的 `ID`
  （`nextQueueID` **不**再自增）、`Text`/`Content`/`Display` 原样、追加到队列**尾部**；
  `m.maint` 此时已在完成闭包的锁内段清空，**不要**再碰它。
  然后**仍持锁**调 `maybeResumeLocked(appliedChanged)`（它是"调用方持 `stateMu`"的薄包装，
  不要再取一次锁），最后解锁。绝不能只检查 `err == nil` 就认为启动了。**`appliedChanged` 只反映"本次 reload 是否真的应用了"**：
  成功路径用 `changed`；**失败路径必须用 `false`**——否则 `recordStamps()` 没跑（`reload.go:224`
  只在成功时调）、`Changed()` 仍为 true，会再次登记 `maintAutoReload` → 无限循环、prompt 永不启动。随后由 `startRunLocked` 分配 `RunID`、`go pump`、发
  `RunStarted`——**最终只启动一次 run**。
- 若在 `maintAutoReload` 期间再次 `Submit`：**合并**进同一个 pending（后到的**整体替换** `Text`/`Content`/`Display`——它是后一条 Submit 的完整产物，不是拼接），
  返回 `SubmitAwaitingReload`），不排队第二条——这与现状"reload 期间 UI 处于 `running` 且
  `startPrompt` 只带一个字符串"一致。

- 工具批次后：先 drain FIFO，非空则返回并 `QueueUpdate`。
- 结束前：包装 `GetFollowUpMessages`，先 drain FIFO；空则 `run.FollowUps(shared.jobs, schedule)`。
- 一轮 `Done` 后：队列非空 **且** 门禁解除 **且** 未 closing → 原子 `pop` + `QueueUpdate` + 启动下一轮。
- 手动 compact 成功后走同一接续方法；自动 compact 的各分支按 `model.go:767,770,875,953` 释放门禁。

### 4.5 反向请求面 `Prompter`

```go
type AskMsg struct {
	Req   agentcore.AskRequest
	Reply chan agentcore.AskResponse // buffered 1
}
type Prompter interface {
	Ask(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error)
}
```

- `tui.Run` 创建 `askCh`（**容量 4**：`question` 串行发起，4 足以吸收一次连发；满了 `Ask` 阻塞，
  由 ctx 兜底），同一个通道交给 `newChannelPrompter(askCh)` 与 `NewModel(ui, h, history, askCh)`（非 resume 时 `history == nil`）。
- **UI 是单面板**：`Model.ask` 只有一个槽位，run 结束/关停时置 nil；第 2 条 ask 排在 `askCh`
  里等到第 1 条答复。关停时在飞 ask 随 `run.cancel` 返回 `context.Canceled`（§4.6 第 2 步）。
- `Prompter.Ask`：`select { case askCh <- AskMsg{...}: case <-ctx.Done(): }`，再 `select` 等 `reply` 或 ctx。
- `Model.Init` 武装 `waitHostEvent(h.Events())` 与 `waitAsk(askCh)`，**每条 ask 处理后重新武装**。
- **`askCh` 永不关闭**：`select` 不能让向已关闭 channel 的发送变安全，所有权定死为"由 GC 回收"。

只有一个方法：host 需问人的场景只有 `question` 工具。**准确表述**：TUI 缺的是*交互式 trust 确认*，
不是"没有 `BeforeToolCall` 安装点"——`run.InstallSeams` 经 PreToolUse hook 安装（`hooks_install.go:91`（`InstallSeams`）、`:100-112`（`InstallToolSeams`））。
**已修复（host 标准接口 P2）**：该「TUI 缺交互式 trust 确认」的缺口已由
`tasks/spec-host-standard-interface.md` P2 落地为 `internal/cli/tui/permission.go` 的
`channelApprover`（实现 `agenthost.Approver`）交互式权限确认弹层；此处保留的是本文成稿时的历史描述。

### 4.6 关停协议 `Close(ctx)`

**finalizer 有独立生命周期**：它不借用任何调用者的 ctx；调用者 ctx 只控制"本次等待多久"。

```go
func (h *agentHost) Close(ctx context.Context) error {
	h.closeOnce.Do(func() { go h.finalize() })
	if err, ok := h.tryClose(); ok { return err }
	select {
	case <-h.closeDone: return h.closeErr
	case <-ctx.Done():
		if err, ok := h.tryClose(); ok { return err }   // 到期后复查，避免随机性
		return ErrCloseTimeout
	}
}

func (h *agentHost) tryClose() (error, bool) {
	select {
	case <-h.closeDone: return h.closeErr, true
	default: return nil, false
	}
}
```

**`finalize` 没有"放弃等待"分支**——它一路走到 `close(closeDone)`。调用方的 ctx 只是**本次等待**的
预算，不是 finalizer 的放弃点；因此不可取消 op 永久挂死时 finalizer 也永久等待，生产入口靠自己的
ctx 在 13s 返回 `ErrCloseTimeout`，随后进程退出、finalizer 被回收。

**`finalize()` 内部没有"超时后放弃"的分支**，第 3 步与第 6 步两处有界等待：

| 阶段 | 等待 | 超时 |
|---|---|---|
| 1c 等报告静默（`<-ch`） | **无界**（等所有在飞报告做完 I/O） | 无 |
| 2 等活动 op（`run.done` / `maint.done`） | **无界**（等真正退出） | 无 |
| 3 `shell.done` | `ShellGrace`（默认 2s；`sh == nil` 跳过；已先 `cancel()`） | 记进 `closeErr`（**同样 `errors.Join(ErrCloseTimeout, …)`**），继续 |
| 4 `sendWG.Wait` | **无界**，但必然收敛：`drop` 已关闭，任何在途 sender 的 `select` 会立即走 `<-drop`；drainer 同时在消费 | 无 |
| 6 `jobs.ShutdownAndWait` | `JobGrace`（默认 2s） | 记进 `closeErr`（**以 `errors.Join(ErrCloseTimeout, err)` 形式**），继续 |

**`Graces` 只有 `Job` 与 `Shell` 两个字段**；finalizer 的其它等待（run/maint 退出、sendWG）都无界。
第 4 步**不能设超时**：若超时后 `close(events)`，已 `Add` 但尚未离开 `select` 的 sender 会
在"向已关闭通道发送"上 panic。第 6 步可以设超时：残留 job 仍会 `emit`，但第 1b 步已置
`closed=true`，那些 `emit` 直接返回，不会阻塞 `ShutdownAndWait`。

**发送侧：sender WG + drop，锁不跨阻塞发送**

```go
func (h *agentHost) emit(ev Event) {
	h.emitMu.Lock()
	if h.closed { h.emitMu.Unlock(); return }
	h.sendWG.Add(1)
	h.emitMu.Unlock()
	defer h.sendWG.Done()
	select {
	case h.events <- ev:
	case <-h.drop:
	}
}
```

**finalize 顺序**

1. **a. 关闭入口**——在 `stateMu` 内 `closing = true`（普通 bool）、
   `h.resumeHintFrozen = h.resumeHint`（**纯值拷贝**，判据见下）、`ch := h.reportIdle`、
   `run, maint, sh := h.run, h.maint, h.shell`（**这三个字段都归 `stateMu` 保护**，锁外再读就是
   数据竞争；后面一律用局部变量）。写方法从此 `ErrClosed`；队列不再 pop、不再启动新 run。
   **b. 先装 drainer**——在 `emitMu` 内 `closed = true`、`close(drop)`，再启动可停止 drainer
   （与 `emit` 的 `sendWG.Add` 同锁，因此 `Wait` 开始后不会再出现 `Add`）。
   drainer 的作用是**丢弃缓冲里的残留帧**（否则第 5 步 `close(events)` 前它们没人消费；
   `emit` 的 `select` 不会死锁，因为 `drop` 已关）：
   ```go
   go func() {
       defer close(drained)
       for {
           select {
           case <-h.events:
           case <-h.stopDrain: return
           }
       }
   }()
   ```
   **c. 等报告静默**——解锁后 `<-ch`（无界）。放在 b 之后是保险：`withReport` 与 run 互斥，
   报告本身不 `emit`，但将来若有会 `emit` 的报告，没有 drainer 就会在缓冲满时死锁。
2. **先分离所有工具附件**（§4.9）：取 `attachmentMu` 摘出全部附件、**解锁**，再逐个在锁外调
   `shutdown()`（它内部持锁完成"标记 detached + 两次 close"，`sync.Once` 幂等）——
   让工具的 `Recv` 立刻返回 `ErrDetached`、`Send` 变成空操作。**必须在取消 ctx 之前做**：
   工具可能正卡在 `Recv` 里等一个永不来的输入，直接关通道是最短的唤醒路径
   （`run.cancel` 也会结束它，但两条路径都要有，不依赖单一路径）。然后取消**可取消**的活动状态——`run`（无论 `phase`
   是 prompt 还是 auto-compact，取消同一个 `run.cancel`）、`maint` 为 `maintCompactAttempt`/`maintRebuild` 时 `maint.cancel`、
   **`sh.cancel()`（`sh != nil` 时）**；
   `question` 工具的 ctx 由 `run.cancel` 派生，随之结束（host 不另持 Ask ctx）；
   **等待**不可取消的维护 op（`maintReload`/`maintAutoReload`/`maintMCP`/`maintFetch`/`maintNewResume`）
   完成。finalizer 必须等所有生产者真正退出（`run.done`、`maint.done`）才进第 3 步。
3. **`/sh` 的有界等待**——仅当 `sh != nil`：
   `select { case <-sh.done: case <-time.After(graces.Shell):
   closeErr = errors.Join(closeErr, fmt.Errorf("%w: shell", ErrCloseTimeout)) }`。
   `sh == nil` 时**整步跳过**（绝大多数关停走这条，不能白等 2s 或 nil 解引用）。
   `graces.Shell` 零值取 2s。超时后**不等待、继续**；它的收尾仍安全，因为第 7 步的 `frozen`
   会让之后的 `publishSnapshotLocked` 变成空操作，`maybeResumeLocked` 也会被 `closing` 挡住。
4. `sendWG.Wait()`；`close(stopDrain)`；`<-drained`。
5. `close(events)`。
6. `jobCtx, cancel := context.WithTimeout(context.Background(), graces.Job)`;
   `jobs.ShutdownAndWait(jobCtx)`; `cancel()`。
7. 在 `stateMu` 内 `h.frozen.Store(h.snapshot.Load())`（`snapshot atomic.Pointer[Snapshot]`、
   `frozen atomic.Pointer[Snapshot]`），此后 `Snapshot()` = `if f := h.frozen.Load(); f != nil { return *f }; return *h.snapshot.Load()`
   （`frozen` 在关停前恒 nil，必须兜底到 `snapshot`）；`Commands()` **仍读 `commandCatalog`**
   （纯值、`Close` 不改它，没有 `frozenCommands` 一说）；
   `publishSnapshotLocked` 在 `h.frozen.Load() != nil` 时**直接 return**（避免与只读副本竞争）。
   `New` 末尾必须 `h.publishSnapshotLocked()` 首发布（`Load()` 恒非 nil）。
   **`ShellBusy` 保持真实值**：若 `/sh` 超出 `ShellGrace` 仍在跑，冻结快照里就是 `true`——
   这是有意的（"关停时仍有后台 shell"），不是残留 bug；UI 此时已在退出，不再渲染。
   然后设 `closeErr`、`close(closeDone)`。

**`resumeHintFrozen` 的取值判据**：`resumeHint` 只在"切换完成后仍生效的 binding 的会话 `persist`
成功，且 `curLeaf` 或 `persisted` **有变化**"时重算并冻结。`/new` `/resume` 里"保存旧会话"那一次
发生在 binding 切换**之前**，用 `h.maint.kind == maintNewResume` 期间抑制；判据不能写成"前进"，
因为压缩分支会把 `persisted` 设成**更小**的值（`session.go:708-716`）。`/resume` 装配成功即把目标
会话的 hint 直接冻结（目标已在盘上），与现状"resume 后不聊也打印"等价。

**为什么"等待"而非"丢弃"**：`Reloader.Reload()` 在返回前就关闭旧 MCP（`reload.go:212-216`）与"新配置关掉 memory"时的 Memory（`:217-219`）；**Plugin 不会被关闭**（`cli/run/run.go:264-270` 显式复用）
并写 `r.current`；`SetMCP` 直接执行 `mgr.Enable/Disable`（`skillmcp.go:169-190`）。副作用发生在返回之前，
丢弃返回值无法撤销。`closing` 之后**不再启动新的** reload/MCP；已启动的允许跑完并应用
（它关闭的是旧资源，此时没有别的使用者）。

### 4.7 并发模型：配置生效 + 事件 sequencer

**不可变 `turnConfig`**

```go
type turnConfig struct {
	ProviderName, Model, BaseURL, Protocol string
	Provider     provider.Provider
	Thinking     agentcore.ThinkingLevel
	Shell        *sessionshell.Shell // 指针共享：policy command 要在同一 shell 上跑
	Plan         run.CompactionPlan  // 值；ResponseMeta 强制 nil（见下）
	Fetched      []ModelChoice
	FetchedAt    time.Time
}
```

**`LiveConfig` 12 字段映射表**（必须逐项交代，不能"隐去"）：

| `LiveConfig` 字段 | 归宿 |
|---|---|
| `Model` | `turnConfig.Model` |
| `ProviderName` | `turnConfig.ProviderName` |
| `Provider` | `turnConfig.Provider` |
| `BaseURL` | `turnConfig.BaseURL` |
| `Protocol` | `turnConfig.Protocol` |
| `ThinkingLevel` | `turnConfig.Thinking` |
| `ContextWindow` | **派生**：`turnConfig.Plan.ContextWindow`（不再独立存储，避免两处打架） |
| `Compaction` | `turnConfig.Plan`（`run.CompactionPlan` 值） |
| `Shell` | `turnConfig.Shell`（`*sessionshell.Shell`，指针共享，不拷贝内部状态） |
| `configGen` | **删除**：改为每次 `buildConfig` 都重算 plan（见下） |
| `FetchedModels []string` | → `turnConfig.Fetched []ModelChoice`；`FetchModels` 写入时就补齐 `Provider/Label`（把 `prompts.ModelChoices` 的解析上移到 host），否则 `SetModel` 的 fetched-id 判定与 `/models` 的 label 有两份真相 |
| `FetchedAt` | `turnConfig.FetchedAt` |

**`configGen` 的决定**：现有 `SyncConfig` 用 `gen == l.configGen` 去重（`cli/liveconfig.go:97-107`）。
`buildConfig` **每次 run 只跑一次**（与现状一致：`session.go:675` 只在 `startRun` 时调；run 期间
不重建——见下方"为什么不是每 turn"），重算 `PlanCompaction` 是纯内存计算（无 I/O），
因此**有意删除该优化**，每次 `buildConfig` 都基于 `config.CurrentGeneration()` 重算 plan。
删除 `SyncConfig` 的调用（它还会写 `configGen` 与 `RefreshCompaction`）。

**为什么不是每 turn 重建**（写死，否则会写出编不过的设计）：`runtime.StartRun` 收的是
`RunConfig` **按值**，`agentLoop`/`runLoop` 各拿一份副本；`PrepareNextTurn` 返回的 `TurnUpdate`
只有 `Messages/SystemPrompt/Tools/Model/ThinkingLevel` 五个字段，**换不了** `Provider`/`Stream`/
`GetAPIKey`/`Batch`/`Compaction`。要做到"每 turn 换整层配置"，必须给 `TurnUpdate` 加字段——
那是 runtime 的行为扩张，而本 spec 的 runtime 改动**只有** `ShutdownAndWait`（§8 P3 的 3f）。
所以保持现状语义：**配置在下一次 run 生效**。`PrepareNextTurn` **只**承担 MCP 刷新
（§4.7 的包装），**不**承担配置代际切换，**也不**用来装 seam——
它的签名 `func(ctx, agentCtx) *TurnUpdate` 拿不到 `*RunConfig`，装不了 seam（写了也是 no-op）；
而且 `InstallSeams` 是**链式叠加**的（`hooks_install.go:107-109`、`hooks_stop.go:86`），
重复装会让 hook 派发 N 次。**seam 只在 `buildConfig` 里装一次**，与现状 `session.go:442-444` 一致。

**`Spec.ContextWindow` 必须每次传**：`buildConfig` 内的 plan 解析要写成
`run.PlanCompaction(name, model, run.WithShell(shell), run.WithContextWindow(spec.ContextWindow))`。
只设置 `Spec.ContextWindow` 而漏传 Option，会退回模型推断的窗口（`compaction_plan.go:119-122`），
G07 ⑤ 就永远触发不了自动压缩。

**`ResponseMeta` 的装配顺序**：

```go
// Snapshot 不投影 Plan；applied.Plan.ResponseMeta 恒 nil。runtime.RunConfig 没有 Plan 字段，
// 只有 AttachCompaction 写出的 ContextWindow/Compaction/Trigger/ResponseMeta。
plan := desired.Plan                    // 值拷贝；desired 可能带着构造时分配的 ResponseMeta
plan.ResponseMeta = nil                 // 双保险
if plan.PolicyCommand != "" {
	plan.ResponseMeta = agentcore.NewResponseMeta()   // run-local
}
run.AttachCompaction(&runCfg, plan)     // 唯一安装点；它会无条件覆盖 cfg.ResponseMeta
```

原因：`PlanCompaction` 在构造时就会填 `plan.ResponseMeta`（`compaction_plan.go:199-205`），
而 `AttachCompaction` 无条件 `cfg.ResponseMeta = plan.ResponseMeta`（`compaction_plan.go:215-222`）。
**若直接 `AttachCompaction(&cfg, snapshot.Plan)`，新建的 meta 根本不会被使用**——transport 每请求
`Reset()` 并复用它（`stream_response.go:140-151`），跨 run 可变共享就回来了。

**`Trigger` 的生命周期**：`compaction.TriggerFunc` 是函数值，捕获 `CommandTrigger{Session: shell, cwd}`
（`trigger_command.go:57-60`）。`Shell` 与 `cwd` 是跨 binding 的长期对象，只共享指针，不深拷贝。

**catalog 一律读 `desired`**：`FetchModels` 写 `desired.Fetched`；
`ListModels` 与 `SetModel` 的 fetched-id 判定读 `desired.Fetched`——否则 `/models fetch` 后立即选择
网关私有模型会漏掉 fetched-catalog 分支（`registry.go:256-271`）。`applied` 只服务正在执行的 run
与 `Snapshot.Model`。

**reload 覆盖 pending 同名字段**：reload 读磁盘配置，代表更新的用户意图。

**imagecap 探针重接**：

```go
h.imageCap = func() bool {
	cfg := h.applied.Load()
	return cfg != nil && provider.ModelSupportsImages(cfg.ProviderName, cfg.Model)
}
```

`AttachImageCapability` 是**逐工具**安装（`cli/run/run.go:513-529`），零值即"假定支持"
（`read_tool.go:57-67`）。**每条替换 `agentCtx.Tools` 的路径都必须重接**：首次装配、
`applyReload`（`reload.go:57-63` 换整套工具）、`NewSession`/`Resume` 的新 binding、其它替换点。

**事件 sequencer**

```go
func (h *agentHost) publishLocked(ev Event) {   // 调用方必须持有 stateMu
	h.rev++
	switch e := ev.(type) {
	case QueueUpdate:  e.Rev = h.rev; ev = e
	case ReloadNotice: e.Rev = h.rev; ev = e
	case Notice:       e.Rev = h.rev; ev = e
	default: panic("publishLocked: run-scoped event")   // 只有这三类走 sequencer
	}
	h.txq = append(h.txq, ev)
	// 有界：超过 256 条时把相邻的 QueueUpdate 合并成一条（保留最新 Rev），绝不阻塞。
	if len(h.txq) > 256 { h.txq = compactQueueUpdates(h.txq) }
	select {
	case h.txSignal <- struct{}{}:
	default:
	}
}
```

- `compactQueueUpdates` 的算法（≤10 行）：从左到右扫，把**连续的** `QueueUpdate` 折叠成一条
  （`Rev` 取最新、`Items` 取最后一条的），非 `QueueUpdate` 条目（`ReloadNotice` 等）**原位保留、
  不合并、不丢弃**；因此 256 是"软上限"，纯 `ReloadNotice` 风暴仍会增长（实际不会发生）。
- `New` 内 `make` **五个**通道：`events`（cap 64）、**`txSignal`（cap 1）**、`stopDrain`、`drained`、
  **`drop`（无缓冲，由 finalize 第 1b 步 `close`）**——`drop` 漏建就是 nil channel，
  `close(nil)` 让**每次 `Close` 必 panic**，且 `emit` 的 `case <-h.drop` 永不就绪
  （§4.6 第 4 步的"必然收敛"也随之不成立）；
  然后启动 dispatcher（`publishLocked` 往 `txSignal` 发的是非阻塞 `select/default`，所以 cap 1 够）；
  **事件 drainer 不在此启动**——它由 finalize 第 1b 步启动（否则从第一帧就与 UI 抢 `events`，
  事件被静默吞掉）。dispatcher 的循环是 `select { case <-txSignal: 取走 txq 逐条 emit;
  case <-stopDrain: return }`，与 drainer 共用停止信号；第 4 步 `close(stopDrain)` 后两者都
  退出，`<-drained` 只等 drainer，dispatcher **不 join**（`closed` 已保证它的 `emit` 是空操作）。
  **残留帧有意丢弃**。

- `ev = e`：值类型断言拿到副本，不写回就丢了 `Rev`。
- `txSignal` 用 `select/default`；dispatcher 每次醒来**在 `stateMu` 内只把 `txq` 整体取走并清空，解锁后**再逐条 `emit`。
- dispatcher 是唯一的 session-scoped 发送者，且**必须经 `emit`**（纳入 `sendWG`）。
- run-scoped 帧由 pump 直接 `emit`；两个面不承诺全局相对顺序。

- **`Snapshot()` 只读原子发布的不可变快照，绝不从 `h.run` / `h.maint` 现场派生 `Operation`，
  也不在锁内做 MCP/jobs 采样。** 发布点分两类——
  **状态转移（4 个）**：run 登记、maint 登记、run 完成闭包、maint 完成闭包；
  **字段变化**：**装配完成（`New` `/new` `/resume` `/reload`）：先在锁外调
`tc, _ := buildConfig(candidate)`（见下"签名"，第一个返回值就是 `*turnConfig`），
再进临界区做「切 binding → `applied.Store(tc)` → `publishSnapshotLocked()`」**（`buildConfig` 内部会取 `stateMu` 读 `remindersSnapshot`，锁内调会自死锁）、**`applied`（pump 在 `startRun` 之前 `buildConfig` 后 `atomic.Pointer.Store`，
紧接一次 `publishSnapshotLocked()`——否则 `Snapshot.Model.Budget` 要等到 run 结束才更新）**、
**`/trust` 返回后（锁外采 `TrustInfo`，锁内存储 + 发布）**、
**run 结算 `UsageInfo`（`Done` 之前，同一临界区）**、**`ReloadNotice` 生成点（写 `ReloadState` + 发布）**、
**`/sh` 起、止（写 `h.shell` 与 `ShellBusy`）**、`SetModel`/`SetThinking`/`FetchModels` 写完 `desired` 后、**`Invoke` 里
  `commitCommandDeltaFrom` 合并 delta（非空时）**、`SetMCP`（`syncMCPTools` 之后）、
  MCP 刷新包装、以及**三个压缩帧**：`CompactionStart`、`Compaction{Retrying=true}`（改
  `Gate.Attempt/LastErr`）、`Compaction{Retrying=false}`（`Gate` 归零）。登记点若漏发布，
  `Operation` 会停在旧值；Gate 变更点若漏发布，`Gate.Attempt/LastErr` 会滞后一拍。 `publishSnapshotLocked()` 的输入是
  `binding(header/skills/tools)/**toolsSnapshot**/**mcpStatus**/**shell**/run/maint/gate/desired/applied/usageInfo/telemetry/trustInfo/
  reloadState/commandCatalog` 的**快照引用**——`Operation`/`Gate`
  由清理后的三态派生（调用前 `h.maint` 已置 nil，所以不可能再发布 activity），其余字段直接取已发布值。
  `TelemetryHolder.Fold` **只在 `stateMu` 内调用**（`internal/cli/telemetry.go:14-20` 是类型定义、`:60` 的 `Fold` 直接写 map，全文无锁）；
  binding 切换、`applied.Store` 与发布在同一临界区——**但 `buildConfig()` 在临界区之外**（上一条）。
  锁外构造之所以安全：装配完成时**没有在飞 run**（run 期 `NewSession`/`Resume`/`Reload` 都返回
  `ErrBusy`），且维护期写命令被 `invokeGate`/`withReport` 挡掉，期间 `desired` 与 binding 字段都没有别的写者。

  **`binding` 与 `desired`**（`binding` 是 §5 归属为 `binding` 的字段集合；`desired` 是配置目标值）：

  ```go
  type binding struct {
  	header     session.SessionHeader
  	agentCtx   *agentcore.AgentContext  // 工具集 + CompletionRequest 的来源；run 期由 run goroutine 改写
  	reg        *agenttool.ToolRegistry  // mcp.Manager.BindRegistry 绑定的实例（不是从 agentCtx.Tools 派生）
  	tools      []agentcore.AgentTool    // 本 binding 的工具集；run.ShellFromTools/run.TodoReminders 用它
  	skills     []*runtime.Skill         // 每次装配重读盘
  	memoryRoot string                   // run.MemoryRootFromTools(b.tools)
  	hookDeps   run.HookDeps
  	dispatcher *hooks.Dispatcher
  	slashReg   *runtime.SlashRegistry   // 只服务 cli.Host.Slash()；Invoke 用每次重建的临时注册表
  	telemetry  *cli.TelemetryHolder
  	onEvent    func(agentcore.AgentEvent)
  	curLeaf    string
  	persisted  int
  	compacted  bool
  }
  ```

  - `plugins` / `mcp` / `memstore` / `jobs` / `schedule` / `reminders` 是 host 持有的 `shared` 字段（§5），
    **不在 `binding` 里**；`toolsSnapshot` / `mcpStatus` / `shell` / `bashJobs` 是 host 自持字段（§5），
    **不在 `binding` 里**。
  - `desired` 与 `applied` 同型：`desired atomic.Pointer[turnConfig]`；写用 `Store`、读用 `Load`，
    `stateMu` 只保证"读-改-写"成对（`SetModel`/`SetThinking`/`FetchModels`/`commitCommandDeltaFrom` 持锁）；
    `publishSnapshotLocked` 在 `stateMu` 内 `Load` 两者算 `Pending`。
  - 下文伪代码里的 `h.dispatcher` / `h.hookDeps` 即当前 binding 的 `b.dispatcher` / `b.hookDeps`；
    `pump` 在启动时把当前 binding 取一份带出。

  **`buildConfig` 的签名**（写死，一次调用同时产出"给 `StartRun` 的"和"给 `applied`/快照的"）：
  ```go
  // 返回 (applied 快照, /* runtime 配置 */)
  func (h *agentHost) buildConfig(b *binding) (*turnConfig, runtime.RunConfig)
  ```
  - 第一个返回值是 **`*turnConfig`**（§4.7 已定义），直接 `applied.Store(tc)`（`applied` 是
    `atomic.Pointer[turnConfig]`，不接受值）。
  - 第二个是交给 `runtime.StartRun` 的完整 `RunConfig`（含 `Batch`/`Reminders`/`Compaction`/
    `LoopConfig`）——它**不进** `applied`，只活这一次调用。
  - 两个值由同一次读取产出，避免"applied 与 run 用不同代际"。
  装配完成那次传**候选新 binding**（`NewSession`/`Resume`/`Reload` 在锁外构造的那个），
  所以它读的是新 `reg`/`SessionID`/`memoryRoot`/`tools`/`hookDeps`/`skills`，**不是**切换前的旧值。
  pump 那次传**当前 binding**（`h.binding`，在 `stateMu` 内取一次指针后带出去）。
  只有 `reminders` 与 `desired` 仍走 host 自己的访问器（`h.remindersSnapshot()` / `h.desired.Load()`）。
  这样"锁外构建"与下面"目录构建时机"表的"用新 binding 的 `skills` + host 的 `plugins`（外加 `desired` 里的
  model/provider 当 `live`）"是同一条规则——**`live` 字段本身已删除**（§5），
  `BuildSlashRegistry` 要的 `*cli.LiveConfig` 由 `desired` 现场合成（§5 的 `Live()` 适配层）。
- **`Snapshot.Tools` 只读 host 自持的 `toolsSnapshot []agentcore.AgentTool`，绝不读 `agentCtx.Tools`。** 原因：
  `agentCtx.Tools` 在 run 期间由 **run goroutine** 改写（`loop.go:372-373` 的 `PrepareNextTurn` →
  `:645` 的 `agentCtx.Tools = *upd.Tools`，不持 host 锁），而 `publishSnapshotLocked` 在 `stateMu` 内
  读它 → 数据竞争，且 `PrepareNextTurn` 发布的是刷新前的列表，`Snapshot.Tools` 会永久落后一轮。
  **只有一份权威：`toolsSnapshot []agentcore.AgentTool`**。`Snapshot.Tools` 由它在
  `publishSnapshotLocked()` 里派生 `[]ToolInfo`（纯值、无 I/O，锁内做安全）。
  **注意 `/sh` `/jobs` `/mcp` 不读它**——那几条命令用的是装配期重取的冻结实例（见 §8 P3 的「四条后装命令的取值口径」表）。
  `agentCtx.Tools` 只是 run goroutine 的执行副本。三个发布点：**装配完成**、**`syncMCPTools`**、
  **MCP 刷新包装**（`PrepareNextTurn` 返回 true 时）。
- **`Snapshot.MCP` 的来源是 `mcpStatus []ServerStatus`**，在**同样的三个时机**（装配完成 /
  `SetMCP` / MCP 刷新包装）于**取 `stateMu` 之前**采样 `mgr.Statuses()`（`mcp.go:502-511`，持
  manager 锁）、锁内存储 + 发布。`Statuses()` 只受 `Enable/Disable` 影响，与 `syncMCPTools` 无关。
  `[]ServerStatus{Name,Active,Tools,Error}` 推不出 `[]AgentTool`，必须单独存一份——否则 MCP 抽屉
  要么读不到，要么只能在 `stateMu` 内调 `Statuses()`（违反"不嵌套 manager 锁"）。
- **`SetMCP` 的变化点必须三步**：①`mgr.Enable/Disable`（锁外）→ ②`mgr.Statuses()` 锁外采样 →
  ③取 `stateMu`：存 `mcpStatus` + `syncMCPTools()`（按 manager 顺序重建 `agentCtx.Tools` 并增删
  `reg`）+ `publishSnapshotLocked()`。只发布不对齐时，`/mcp <srv> on` 之后新工具进不了下一轮
  `CompletionRequest`（模型看不到、调不到），而抽屉显示 active + N tools——功能回归。
  这也正是现状 `model.go:835` 干的事，§4 之前整段漏掉了它。
- **MCP 状态在变化点发布**（`SetMCP` 完成、`/mcp` 命令结束、`reload`/`/new`/`/resume` 装配完成、
  每轮 `PrepareNextTurn` 里 `Refresh` 返回 true 时——`cli/run/run.go:907-944`/`mcp.go:741-770`；
  该包装在 run goroutine 上按序做三步：①`mgr.Refresh` 后算好新列表 → ②取 `stateMu` 存
  `toolsSnapshot` + 发布 → ③把同一列表放进 `TurnUpdate.Tools` 返回）。
  **它不装 seam**——`InstallSeams` 在 `buildConfig` 里装一次（§4.8），理由见 §4.7「为什么不是每 turn」。
  **不写"MCP 事件"**：`setChangeHandler` 没有调用者 → `onChange` 恒 nil → 通知不会主动推给我们；
  `markDirty`/`takeDirty` 只是脏标记，靠 `Refresh` 轮询消费（`mcp.go:266-283,747-759`）），
  不由 `Snapshot()` 现场
  `Statuses()`（`mcp.go:511` 会持 manager 锁，与 §4.3"任意时刻可读"冲突）。
  见 §4.2 与 §11 第 3 条：`Snapshot` 原子发布；`SubAgentsSnapshot`（jobs）调用时采样——`version` 是当前投影的稳定摘要（随投影变化而变化，**不是**调用计数），`len(items)==0` 时 UI 仍按 tick 轮询。

**三把锁**：`stateMu`（run/maint/gate、队列、revision、txq、**commandCatalog 指针**、**`toolsSnapshot`/`mcpStatus`/`shell`（`h.shell` 是 `*activeShell` 在飞登记；§5 的 `shell` 是 `*sessionshell.Shell`，装配后只读、不需要锁）**、`binding`、`desired`/`applied`（`atomic.Pointer`，读写走 `Load`/`Store`，`stateMu` 只保证成对切换）、`closing`、`reminders`、`resumeHint`/`resumeHintFrozen`、`frozen`、`trustInfo`、`usageInfo`、`reloadState`、`reporting`/`reportIdle`）；`emitMu`（`closed`/`drop` 与 `sendWG.Add`）；**`attachmentMu`（§4.9 的 `attachments` 登记表与全部附件槽）**。
**都不跨 provider 请求 / MCP 连接 / 事件发送持有。**

**锁序固定 `stateMu → attachmentMu → emitMu`**：反向一律禁止（`attachmentMu` 内绝不取 `stateMu`，
`emitMu` 内绝不取另两把）；`stateMu` 内只允许 `go` 启动
goroutine（`startRunLocked` 里的 `go h.pump(run)`），**绝不同步等待**。MCP manager 锁与 `stateMu`
不嵌套：`mgr.Enable/Disable`、`Refresh` 在锁外；`syncMCPTools` + `publishSnapshotLocked` 在锁内，
且只从 idle 可达。

**所有权与静默（quiescence）**：`agentCtx`/`applied`/`registry`/`binding` 由 host 独占。
报告（`StatusReport` 等）的独占性用**静默语义**表达，不用"goroutine 身份"——因为 idle 态根本
没有 op goroutine，调用者只能是 UI goroutine：

原语（**五处**调用点：四个报告 + `SessionView` 用 `strict=true` 的严格变体）。**不变式**：`reporting == 0` ⟺ `reportIdle` 已关闭。

```go
// reportInputs 是 withReport 在锁内一次性取出、供报告在锁外读取的只读对象集。
// 它与"发布输入面"（publishSnapshotLocked 的输入）不是同一组：这里的字段对应四个报告与
// SessionView 在锁外实际访问的对象。
type reportInputs struct {
	store     SessionStore
	reg       *agenttool.ToolRegistry
	telemetry *cli.TelemetryHolder
	memstore  *memory.Store
	header    session.SessionHeader
	reminders *runtime.ReminderRegistry
	cwd       string
	desired   *turnConfig           // desired.Load() 的值
	applied   *turnConfig           // applied.Load() 的值
	trustInfo TrustInfo
	history   agentcore.MessageList // 仅 SessionView：锁内深拷贝
}

// New 里：
//   h.reportIdle = make(chan struct{}); close(h.reportIdle)   // 初始即"空闲"

// withReport 是**唯一**入口（`SessionView` 传 strict=true）；不暴露 begin/end 两段，
// 避免"返回与 defer 之间"的窗口，也与 `startMaint` 的 `defer Unlock` 策略统一。
func (h *agentHost) withReport(strict bool, fn func(reportInputs) error) (err error) {
	var snap reportInputs
	err = func() error {
		h.stateMu.Lock()
		defer h.stateMu.Unlock()              // panic 也释放
		if h.closing { return ErrClosed }
		if h.run != nil || h.maint != nil || h.reporting > 0 || (strict && h.gate.Active) {
			return ErrBusy    // 四个报告之间也互斥
		}
		h.reporting++
		if h.reporting == 1 { h.reportIdle = make(chan struct{}) }
		snap = h.takeReportInputsLocked()     // 只取指针/浅拷贝
		return nil
	}()
	if err != nil { return err }

	defer func() {                            // 锁外 I/O 结束后减计数；panic 也执行
		changed := h.reloader != nil && h.reloader.Changed()   // **锁外**算（5 次 stat）
		h.stateMu.Lock()
		defer h.stateMu.Unlock()
		h.reporting--
		if h.reporting == 0 {
			close(h.reportIdle)
			h.maybeResumeLocked(changed)      // 续跑兜底：队列非空 ∧ 门禁解除 ∧ 未 closing
		}
	}()
	return fn(snap)
}
```

- 两段临界区都用 `defer Unlock`，与 `startMaint` 的策略一致。
- 锁内只剩"检查 + 计数 + 取指针"；`takeReportInputsLocked` 只读指针，**唯一例外**是 `SessionView` 的 `history`——它必须在锁内深拷贝（`MessageList` 会被 run goroutine 改写），这是允许锁内 O(n) 复制的**唯一**一处。
- `startMaint` 与 `startRunLocked` 在 `stateMu` 内除检查 `closing` 外还要
  `if h.reporting > 0 { return ErrBusy }`（`startMaint` 与 op 类调用），`startRunLocked` 对
  `pending != nil` 自己转 append + `SubmitQueued`（见其前置表）。
- **续跑兜底**：`withReport` 的 defer 在 `reporting` 减到 0 时调 `maybeResumeLocked(changed)`
  （`changed` 在取锁前算好，与其它起 run 路径同口径）——若
  "队列非空 ∧ 门禁解除 ∧ 未 closing"，在同一临界区内补一次接续（等价于 `Done` 后的 pop 路径）。
  没有这条，idle 瞬间触发的 `/status` 会把队首 prompt 永久搁死。
- **`maybeResumeLocked(changed bool)` 是薄包装**（持 `stateMu` 调用；`changed` 由调用方锁外算好）：
  `if h.closing || h.reporting > 0 || h.run != nil || h.maint != nil || h.gate.Active ||
      h.shell != nil { return }`——**这一组必须与 `startRunLocked` 的前置表逐项对齐**（含 `/sh`），
  否则 `/sh` 收尾时可能撞上刚登记的 run。
  然后 `h.startRunLocked(changed, nil)` 并忽略返回值。`gate.Active` 必须在这里挡掉——否则会以
  `pending == nil` 落进 `startRunLocked` 的 gate 分支返回 `SubmitRefused`（门禁未解除，起 run 没有意义）。**除 `publishSnapshotLocked()` 与 `publishLocked(QueueUpdate{…})`（只入
  `txq`，不阻塞）外不得做任何 I/O**——不 `buildConfig`（它会 `SyncConfig`/`AttachCompaction`/
  `AttachMCP`）、不建 `agentCtx`、不 `emit`。pump 的第一个动作才是 `emit(RunStarted)`。
- **`finalize` 的顺序**：第 1 步在 `stateMu` 内**同时**置 `closing = true` 并取
  `ch := h.reportIdle`；解锁后、第 2 步之前 `<-ch`。措辞不能说"第 1 步之前"——那时 `closing`
  还没置，新报告仍会进来并把 `reportIdle` 重建，`finalize` 就会等在旧 channel 上。
- `SessionView` 的准入与四个报告**不同**：它在 `attempts-between`（`gate.Active`）也返回 `ErrBusy`，
  所以它调 `withReport(true, …)`（见 §4.3 方法矩阵 `SessionView` 那一行）。

UI 永远拿不到这些指针，只拿深拷贝值。

### 4.8 迁移时必须保留的接线（逐条核对，漏一条就是功能静默丢失）

`runSession` 是**整体搬进** `agenthost`，下面这些副作用都跟着搬——但施工时最容易"顺手删掉"，
所以逐条列出，并各给一条测试归属：

| 接线 | 现状位置 | 迁移要求 | 测试 |
|---|---|---|---|
| `SessionStart` 分发 + 一次性 reminders 回写 | `session.go:294-318` | 装配完成（`New` / `/new` / `/resume`）时调 `DispatchSessionStart(source)`，回写 `ssCfg.Reminders` | G23 |
| `SessionEnd` / `PreCompact` / 插件事件观察链 | `session.go:303-318,611-613`；`bridge.go:55-60` | 组建 `plugin.NewEventNotifier` + `hooks.NewHookNotifier`，每个 `AgentEvent` **先观察再翻译**；手动 compact 也调；reload 重建 | G23 |
| `PreToolUse` / `PostToolUse` / `Stop` | `session.go:442-444` 的 `run.InstallSeams`（在 `buildConfig` 内，每次 run 一次） | **在 `buildConfig` 里装一次**（与现状 `session.go:442-444` 完全一致）。**不要**搬到 `PrepareNextTurn`：它的签名拿不到 `*RunConfig`，装不了；而且 `InstallSeams` 是链式叠加的（`hooks_install.go:107-109`、`hooks_stop.go:86`），重复装会让每个工具调用派发 N 次 hook | G23 |
| `UserPromptSubmit` | `session.go:654-665` | **pump 内、首轮请求之前**（§4.4）；阻断 → `Notice` + `Done{Err}`、不写会话 | G23 |
| Todo / Memory 提醒注册与逐轮注入 | `session.go:263,432`；`cli/run/run.go:532-556` | **host 持有**（不在 binding 里）；装配完成时**仅当 `h.reminders == nil`** 才用 `run.TodoReminders(b.tools)` 新建——`reload` 复用在飞实例（`reload.go:65-68`，注释写死"只在没有时才建，否则 todo 进度提醒会丢"），`/new` `/resume` 是**新会话**（先把 `h.reminders` 置 nil 再建）；**每次 run 由 `buildConfig(b)` 写进 `RunConfig.Reminders`**——读法写死为 `Reminders: h.remindersSnapshot()`（自取 `stateMu`、锁内拷指针；**不要**裸读 `h.reminders`，见下表注）。每 turn 的注入由 runtime 的 `TransformContext` 包装负责（`loop.go:152-154`），host 不再逐轮写 | G23 |
| `telemetry.Fold` | `model.go:730` 一处（`case telemetryMsg`）；`/new` `/resume` 由新装配**重建** `cli.NewTelemetryHolder()`（`session.go:271`），**不调** `Reset`（`Reset()` 只有 REPL 调） | 全部**只在 `stateMu` 内**调用（§4.7） | G04 |
| `persist` 四个调用点 | `session.go` 的 `/new` `/resume` 保存、run-end、compact 后 | 见 §4.6 的 `ResumeHint` 判据 | G08 |
| `jobs` 注册/退休 | `subagent_jobs.go` | `SubAgentsSnapshot` 采样 + `ShutdownAndWait` | G13/G17 |
| `AttachImageCapability` + 图片提示 | `session.go:239-242`；`pendingNotice` | 装配 + `applyReload` 都要补（§9.10 第 3 条） | G16 |

> **`remindersSnapshot()` 的锁语义**：`ReminderRegistry` 是**指针**（`loop.go:94-98`），
> 内部 `providers []ReminderProvider` 无锁、也没有 `Clone`（`reminder.go:81-104`），
> 包外"值拷贝"不可能。所以**不要**声称锁保护了 `providers`——锁只保护 `h.reminders` 这个字段的赋值。
> 真正的安全论据是**时序**：`hooks_prompt.go:48-53` / `hooks_session.go:46-49` 的 `Register`
> 只发生在 **pump 里、`StartRun` 之前**（此刻没有 run 在读它），之后的 `buildConfig` 只是把同一个
> 指针装进 `RunConfig`。**禁止**在 run 进行中 `Register`——真要支持，得给 `ReminderRegistry` 加锁，
> 那是 runtime 的改动，不在本 spec（P3 的 3f 只改 `ShutdownAndWait`）。
> 命名不能带 `Locked` 后缀（本 spec 里 `*Locked` 表示"调用方已持锁"）；推论：`buildConfig()` 必须在
> `stateMu` **之外**调用（§4.7 "`stateMu` 内不 `buildConfig`"），`sync.Mutex` 不可重入。

**判定**：P3 的 `TestNoSessionFieldAccess` 之外，再加一条**编译期**保证——上面每一处调用在
`agenthost` 里都必须存在（P6 的 `grep` 检查：`DispatchSessionStart`、`DispatchUserPromptSubmit`、
`InstallSeams`、`TodoReminders`、`NewEventNotifier` 各至少 1 处）。

### 4.9 工具交互面（与具体工具无关）

**设计目标**：`agenthost` / `agentcore` **不认识任何具体工具**，也不判断"哪种工具可以交互"。
框架只提供一条**每工具调用一条**的双向通道；"通道里传什么"由工具与前端用 `Kind` 自行约定。

| 部件 | 谁实现 | 内容 |
|---|---|---|
| tool 侧 | `agentcore` | `ToolSession`，**经 ctx 取**（不改 `AgentTool.Execute` 签名，与既有 `WithAskUser` 同一手法） |
| host 侧 | `agenthost` | `AttachTool(callID)` → `ToolAttachment`：**conflating** 视图流 + **非阻塞**输入 |
| UI 侧 | 各前端 | **按 `Kind` 渲染自己的组件**；不认识就降级成 `Text` |

#### tool 侧（`agentcore`）

```go
type ToolView struct {
	Kind string  // 工具自定的视图类型名（如 "terminal"）；**host 不解释，前端按它分派**
	Text string  // **必须**可用的纯文本降级：无附件 / 未知 Kind 时前端只显示它
	Data any     // Kind 的载荷；必须 JSON 可序列化（`[]byte` 自动 base64）
}
type ToolInput struct {
	Kind string  // 前端与工具约定（"key" / "resize" / "answer" / …）
	Data any     // JSON 可序列化；`key` 用不透明字节
}
type ToolSession interface {
	Attached() bool                               // 当前是否有前端附着
	Send(v ToolView)                              // **无返回值**：永不报错、永不阻塞
	// Recv：输入是**无界 FIFO**（不丢输入；前端按键产生的量远小于内存上限，
	// 且丢了就是数据损坏）。阻塞到"队列非空 / 分离 / ctx 结束"。
	// **错误优先级**：分离/结束 → 一律 ErrDetached（**先于** ctx.Err()），
	// 否则 ctx.Err()。关停同时触发两者，这样工具侧只需判一种。
	Recv(ctx context.Context) (ToolInput, error)
	Detached() <-chan struct{}                    // 附着被解除时关闭；幂等，只关一次
	// WaitAttached 最多等 d 等前端附着，返回是否已附着。
	// 存在理由：Execute 比前端附着更早，单看 Attached() 几乎总会误判成"没人要"。
	// 实现规则（写死，消除"最后一次 Attached() 该不该再读"的歧义）：
	//   1. 进入时先读一次 Attached()，true 直接返回 true（d<=0 也走这条）；
	//   2. 否则 select 在 {附着信号, Detached(), ctx.Done(), timer.C} 上等；
	//   3. 只有"附着信号"与"timer.C" 两条分支**再读一次 Attached()** 并返回它
	//      （定时器与附着同时就绪时算成功）；
	//   4. Detached() 与 ctx.Done() 分支一律返回 false。
	WaitAttached(ctx context.Context, d time.Duration) bool
}
// 「是否已被工具认领」在 ToolSessionHolder 上，不在 ToolSession 上（见下）。
// 取 session 不认领；工具首次调用返回值的 Send 才置位 claimed。
func ToolSessionFromContext(ctx context.Context) (ToolSession, bool)   // 注入见下方 holder
```

**铁律**：

1. **首次交互前先取 session、再决定是否等待**（两步都要，缺一即可能 nil 解引用）：
   ```go
   s, ok := agentcore.ToolSessionFromContext(ctx)
   if !ok || !s.WaitAttached(ctx, d) { /* 走非交互路径 */ }
   ```
   **`ok == false` 是常态**，不是异常：`emit == nil`、`OnToolCall == nil`（headless / 旧路径）、
   host 正在 `closing` 这三种情况都不登记附件，ctx 里根本没有 session。
   此时**不得**对 nil session 调 `WaitAttached`/`Send`/`Recv`。
   单看一次 `Attached()` 就降级是**错的**——`Execute` 早于前端附着，那样几乎总会降级。
   `d` 由工具定（建议 500ms–2s）；headless 下它就是一次固定延迟，所以**必须短**。
   降级路径本身就是 headless / REPL / 面板没开时的默认行为（`question` 今天就是这个形状）。
2. `Send` **没有错误返回值**——工具里没有"发送失败"这个分支要处理。**"no-op" 的准确含义是
   "不报错、不阻塞、不影响工具"，不是"丢弃"**：它**总是**写 conflating 槽（登记之后槽就在收，
   与 `Attached()` 无关），所以工具在附着前 emit 的最后一帧，前端附着后立刻就能读到。
   这样 `Send` 只有一条代码路径（写槽），不需要 `if !attached { return }` 分支，
   也不会有"丢帧还是缓冲"的第二种读法。
3. `Recv` 在未附着时**立刻**返回 `ErrDetached`，**不是**"阻塞到 ctx 结束"——
   否则 headless 下工具会白等到整轮取消。
4. **host 不读 `Kind`、不校验 `Data`**；只有**前端**按 `Kind` 分派。这一条是"框架不关注工具功能"
   的全部含义：host 只知道 `{Kind, Text, Data}` 这个形状。

#### 接线（依赖方向，写死）

```
agentcore ← agenttool ← agenthost ← cli/tui      （单向；agenthost 绝不反向被 agenttool import）
```

`agenttool` **不能** import `agenthost`（会成环），所以接线口定义在 `agentcore`，
`agenthost` 实现它，`tool_executor` 只认接口：

```go
// agentcore —— 每个工具调用一个，由 host 实现
type ToolCallAttachment interface {
	Wrap(ctx context.Context) context.Context   // 注入带 ToolSession 的 ctx
	OnUpdate(partial AgentToolResult)           // 桥接；实现内部判 holder.Claimed()，认领了就 no-op
	End()                                       // 摘表 + shutdown（幂等）
}
```

`ToolExecutorConfig` 新增**一个**字段（`agenttool` 侧，类型来自 `agentcore`）：

```go
// OnToolCall 由 host 注入；nil 表示不做附件（headless / 旧路径 / 测试）
OnToolCall func(call agentcore.AgentToolCall) agentcore.ToolCallAttachment
```

`tool_executor.go` 的改动全在包内（`executeToolCall` / `runToolWithRetry` / `runTool`），不外溢到任何导出签名：

```go
// executeToolCall 里的**位置**写死：
//   1) prepareToolCall 先跑（未知工具 / 参数校验失败 / hook block 都在这里短路，
//      那些调用根本没有"执行"，不该有附件）；
//   2) prepare 成功后，**登记**（`OnToolCall`）——必须在 emit(ToolExecutionStartEvent) **之前**，
//      否则前端收到 ToolStart 立刻附着会拿到 ErrNoSuchCall；
//   3) `defer` 兜底，保证任何 return 路径都撤登记（含上面两种 early return）；
//   4) `emit == nil` 时不登记：没有 ToolStart 前端就不可能知道这个 call，
//      登记了只会留一个永远没人附着、也永远没人关的附件。
var att agentcore.ToolCallAttachment
if cfg.OnToolCall != nil && emit != nil { att = cfg.OnToolCall(call) }
if att != nil {
    ctx = att.Wrap(ctx)                              // 之后 emit / Execute 用的都是这个 ctx
    defer func() { if att != nil { att.End() } }()    // 兜底（捕获变量，不是它在 defer 时的值）
}
if emit != nil {                                   // emit 可为 nil（`ExecuteToolCalls(..., nil)` 是真实路径）
    if err := emit(ctx, ...StartEvent{...}); err != nil {
        return errorToolResult(call, "aborted before execution: "+err.Error()), false  // defer 会撤登记
    }
}
// att 必须沿调用链传下去：executeToolCall → runToolWithRetry → runTool 各加一个
// `att agentcore.ToolCallAttachment` 形参（都是包内函数，签名变更不外溢）。
// runTool：把“桥接 or 透传”放在已有 onUpdate 外面
onUpdate := func(partial agentcore.AgentToolResult) {
    if att != nil { att.OnUpdate(partial) }     // 内部判 Claimed()，认领过就 no-op
    if emit == nil { return }
    _ = emit(ctx, agentcore.ToolExecutionUpdateEvent{...})
}
```

**登记与 `emit(ToolStart)` 都在 `if emit != nil` 之内**：nil emit 时**整段跳过**（不登记、不发
Start）——`ExecuteToolCalls(ctx, cfg, calls, nil)` 是真实路径（测试与部分批处理），
无守卫会 nil 函数调用 panic。

**附件必须在 `ToolExecutionEndEvent` 之前关闭**（顺序写死，否则 G22⑤ 会 flaky）：
`runToolWithRetry` 返回后、调 `finalizeToolCall` 之前，显式
`if att != nil { att.End(); att = nil }`，再 `return finalizeToolCall(...)`。
理由：前端把"`Views` 关闭"当作这一路结束的信号（§4.9「不产生任何事件帧」），若 End 先到而
`Views` 后关，中间窗口里就会出现"工具已结束但仍可附着"。`att = nil` 让上面的 defer 变空操作；
`End()` 本身也幂等（`sync.Once`），两重保险。

`OnUpdate` 由实现决定"这一帧走不走桥"（看 `holder.Claimed()`），`tool_executor` 不判断。

**接线点只有一个：`buildConfig(b)` 里的 `cfg.Batch.ToolExecutorConfig.OnToolCall`**。

> **更正一个易犯的错**：host **不**调用 `agenttool.ExecuteToolCalls`，也**不**拥有执行器的 `emit`。
> P3 的路径是 `runtime.StartRun(ctx, agentCtx, cfg)` → `DrainStream`，工具批次由 **runtime 内部**
> 用 `cfg.Batch` 执行、事件经 **stream** 出来（`loop.go:309`、`:186` 的 `emitFrom`）。
> 所以"发布失败"不是 host 能判的东西——它就是 **`emit` 返回非 nil**，成因有两种：
**run ctx 已取消**、或 **stream 已关**（`ErrStreamClosed`；`Emit` 的 `select` 在两个 case 同时就绪时
随机选，所以"cancel ⇒ 必失败"**不成立**，别拿它做确定性断言）。`tool_executor.go:65-67` 据此走
`errorToolResult`。**不要**发明 `h.toolEmit`。

落地就两行：
```go
// agenthost 的 buildConfig(b *binding)（§4.7"签名"）里，工具执行配置加一个字段：
Batch: agenttool.BatchConfig{
    ToolExecutorConfig: agenttool.ToolExecutorConfig{
        Registry:   b.reg,                       // **binding 派生**；不要写 h.registry（没这个字段）
        // P3 阶段**完全不写这个字段**（字段是 P7 才加的）；P7 填：
        //   OnToolCall: h.newToolCallAttachment,
        // ... 其余既有字段；凡 binding 派生字段一律取 `b.`，
        //     只有 `reminders`/`desired` 走 host 访问器（§4.7"签名"）
    },
},
```

`OnToolCall` 必须是**工具无关**的：它拿到 `call` 只用来当**键**（`call.ID`），不读 `call.Name`。

**两个类型，别混**：

```go
// 1) attachment：**同时**实现 agentcore.ToolSession（工具侧看的东西）
//    它的 h/callID/views/detachedCh/attachCh/inputs/inputWake/seq/attached/ended/detached/once 见下面的字段表。
func (a *attachment) Attached() bool
func (a *attachment) Send(v agentcore.ToolView)
func (a *attachment) Recv(ctx context.Context) (agentcore.ToolInput, error)
func (a *attachment) Detached() <-chan struct{}
func (a *attachment) WaitAttached(ctx context.Context, d time.Duration) bool

// 2) toolCallAttachment：实现 agentcore.ToolCallAttachment（执行器侧看的东西），
//    持有 attachment + holder（"认领没认领"只有它知道）
type toolCallAttachment struct {
	att    *attachment
	holder *agentcore.ToolSessionHolder      // ← 就是它让 OnUpdate 能判 Claimed()
}
func (t *toolCallAttachment) Wrap(ctx context.Context) context.Context {
	return agentcore.WithToolSession(ctx, t.holder)
}
func (t *toolCallAttachment) OnUpdate(p agentcore.AgentToolResult) {
	if t.holder.Claimed() { return }         // 工具自己发过帧 → 不桥接（不双写）
	t.att.Send(agentcore.ToolView{Kind: "", Text: agentcore.ContentToText(p.Content)})   // 即下文"Send"那套发布算法
}
func (t *toolCallAttachment) End() {
	t.att.h.stateMu.Lock()                   // 锁序 stateMu → attachmentMu
	t.att.h.attachmentMu.Lock()
	if t.att.h.attachments[t.att.callID] == t.att { delete(t.att.h.attachments, t.att.callID) }
	t.att.ended = true
	t.att.h.attachmentMu.Unlock()
	t.att.h.stateMu.Unlock()
	t.att.shutdown()                         // 锁外：shutdown 自取 attachmentMu
}
```

**构造顺序**（`OnToolCall` 的实现，即 `h.newToolCallAttachment`）：建 `attachment`（channel 就绪）→
`NewToolSessionHolder(att)` → 组 `toolCallAttachment{att, holder}` → 在 `stateMu → attachmentMu`
下复检 `closing`（已关则返回**字面 `nil`**，**绝不可**返回 `(*toolCallAttachment)(nil)`——
执行器靠 `if att != nil` 判空，typed nil 会让判空失效并在 `att.Wrap` 上 panic）并 `attachments[call.ID] = att` → 返回 **`&toolCallAttachment{att, holder}`**。
（三个方法都是**指针接收者**，返回值会不满足 `agentcore.ToolCallAttachment`——登记表里存的仍是
`*attachment`，与外层包装是两件事。）

**为什么不需要第二个 seam**：`agenthost` 本来就 import `agentcore`，所以 `attachment` 直接实现
`agentcore.ToolSession` 就行——不需要 `ToolSessionBackend`/`NewToolSession` 之类的桥。
`agentcore` 只定义**接口**，`agenthost` 交出两个实现它的具体类型（`attachment` 实现工具侧接口，
`toolCallAttachment` 实现执行器侧接口），`agentcore` 里没有任何代码知道它们长什么样。

#### 附着顺序（消除启动竞态的三条保证）

`Execute` 在前端附着之前就开始，所以"工具一上来就看 `Attached()`"必然误判。三条保证合起来消除它：

| # | 保证 | 落点 |
|---|---|---|
| 1 | **登记附件 → 发 `ToolStart` → 调 `Execute`**，三步严格有序 | `tool_executor.go:65` 今天只保证"`ToolStart` 先于 `Execute`"；**登记必须提到 `ToolStart` 之前**，否则前端收到 `ToolStart` 立刻附着会拿到 `ErrNoSuchCall`。这是 P7 改 `tool_executor` 的**顺序部分**；完整改动面见 §4.9「接线」与 P7 改动面清单（还有 `OnToolCall` 字段、`att` 透传、`OnUpdate` 桥） |
| 2 | 前端**默认在收到 `ToolStart` 时附着**（成本只是一个缓冲 1 的通道），不需要用户先点 | TUI `toolcard`（P7 第 5 步） |
| 3 | 工具用 `WaitAttached` 而不是单次 `Attached()` | 铁律 1 |

三者缺一即有竞态：缺 1 → `ErrNoSuchCall`；缺 2 → 永远等不到；缺 3 → 立即降级。

#### host 侧

```go
type ToolAttachment struct {
	Views  <-chan ToolViewFrame   // **conflating**：缓冲 1 + 覆盖，只保留最新一条
	Send   func(agentcore.ToolInput) error  // 非阻塞；未附着 / 已分离 → ErrDetached
	Detach func()                 // 幂等；返回时保证两个 channel 都已关闭
}
// 工具侧 `ToolView` 不带 Seq；Seq 由 host 在发布时分配，前端用它丢弃自己读到的旧值。
type ToolViewFrame struct {
	Seq  uint64
	View agentcore.ToolView
}
```

- **为什么单开一条通道而不进 `Events()`**：终端类输出的频率是"每次 Write 一条"，而 `events`
  是 cap 64、阻塞发送、由 `sendWG` 管生命周期（§4.1/§4.6）。塞进去要么阻塞 agent loop，
  要么破坏关停协议。conflating 通道**绕开这两条不变式**，语义上又正好等于"实时输出只要最新状态"。
- **不产生任何事件帧**：附着/分离是**前端本地的决定**，host 无需广播；工具结束时 `Views` 被关闭
  即是信号。前端自己知道自己附着了什么，不需要 host 回告。
- **`Seq` 由 host 在发布时分配**（工具不填），在 `attachmentMu` 内自增 → 严格单调。
  前端可用它丢弃自己读到的旧值。
- **附着前的视图不丢**：见铁律 2——`Send` 总是写槽，`Attached()` 只影响 `Recv` 与
  `WaitAttached` 的判定，不影响 `Send` 的写入。所以"工具在附着前 emit 的帧"就在槽里，
  前端附着后立刻读到最新一条。**只有一条写路径**，不存在"丢 or 缓冲"的二选一。
- **同一 call 至多一个附件**：重复附着**同一个** call → `ErrAttached`。host **不**限制
  "一个前端能附几个 call"——并发工具各占一个附件是合法的（见前端契约里的焦点规则）。
- **有效期**：**登记之后（早于 `ToolStart`）到 `att.End()` 之前**（`End()` 在 `ToolExecutionEndEvent`
  之前跑，所以对前端而言就是"`ToolStart` 之后、`ToolEnd` 之前"）。调用结束后 `AttachTool` → `ErrNoSuchCall`；
  已有附件被关闭（`Views` 关闭、`Send` → `ErrDetached`、`Detached()` 关闭）。
- **`Detach()` 之后不能再附着同一 call**：`attached` 标志**不清零**，再附着返回 `ErrAttached`。
  理由：工具可能已经在 `Detached()` 上收尾，重新进入等于"同一调用两个生命周期"。
  想重开面板就等下一次工具调用。
- **登记表归属**：`attachments map[string]*attachment` 是 `agentHost` 字段（与 `txq`/`sendWG` 同层），
  **不进 §5 的 32 字段**——那张表是 `runSession` 的会话状态，附件是 host 的运行期资源。

**`attachment` 的字段**（形状写死，免得实现者猜）：

```go
type attachment struct {
	h          *agentHost                 // 回指：取 attachmentMu 与登记表（Send/Recv/shutdown 都经它）
	callID     string
	views      chan ToolViewFrame        // 缓冲 1（conflating）；不加环形缓冲
	detachedCh chan struct{}             // Detached()
	attachCh   chan struct{}             // 附着信号：close 一次，WaitAttached 等它
	inputs     []agentcore.ToolInput     // 无界 FIFO（不丢输入）
	inputWake  chan struct{}             // 入队后 close-and-replace，广播唤醒 Recv
	seq        uint64
	attached   bool
	ended      bool
	detached   bool
	once       sync.Once
}
```

conflating 的"先抽后投"不需要额外字段：两次非阻塞 `select` 即可（见下）。**不要**换成环形缓冲。

**并发与关闭协议**（本节唯一的并发难点，写死）：

```
两把锁：
  stateMu       —— 已有（§4.7）
  attachmentMu  —— **唯一一把** *sync.Mutex*，同时保护
                   `h.attachments`（登记表）**与**每个槽的 slot / seq / detached / 两个 channel
锁序：stateMu → attachmentMu。持有 attachmentMu 时**绝不**取 stateMu。
锁内唯一允许的 channel 操作是**非阻塞**的 `select { case ch <- v: default: }`；
任何可能阻塞的收发都必须在锁外。
```

> **不做"每附件一把锁"**：登记表与槽必须在同一把锁下，否则"查表拿到槽"与"`End()` 摘表"
> 会竞争（正是"附着成功但没人关"的来源）。键盘焦点最多一个、并发附件通常也就一两个，全局锁的争用可以忽略。

- **`Send`**（run goroutine）：`a.h.attachmentMu.Lock()`
  → 若 `detached` 则解锁返回 → **先抽走未读旧帧** `select { case <-a.views: default: }`
  → `a.seq++` 并投递 `select { case a.views <- ToolViewFrame{seq, v}: default: }`
  → 解锁。
  **"先抽后投"是这个语义的关键**：缓冲 1 的通道如果已有一条未读值，直接投递会失败、
  于是留下的是**最旧**的一条。先抽再投，保证前端永远看到**最新**一条（G21② 就是这个断言）。
  两步都是非阻塞 `select`，所以在锁内执行是安全的。
- **`sendInput`（前端 → 工具，`ToolAttachment.Send`）**：
  ```go
  func (a *attachment) sendInput(v agentcore.ToolInput) error {
      a.h.attachmentMu.Lock()
      defer a.h.attachmentMu.Unlock()
      if !a.attached || a.detached || a.ended { return ErrDetached }
      a.inputs = append(a.inputs, v)     // 无界 FIFO，不丢
      close(a.inputWake)                 // 广播：唤醒所有在等 Recv
      a.inputWake = make(chan struct{})  // 立刻换新的，下次入队再广播
      return nil
  }
  ```
  `close-and-replace` 是**广播**的标准写法：`Recv` 在锁外 `select` 旧 `inputWake`，被 close 后
  重取锁复检队列。**不能用 `sync.Cond`**（它不能与 `ctx` 一起 select）。
> **`Recv` 不依赖 `ctx` 取消来唤醒**：`Close` 第 2 步的 `shutdown()` 会 `close(detachedCh)`，
> `Recv` 的 `select` 直接等它，所以"先分离、后 `cancel`"的顺序**已经足够**唤醒卡在 `Recv` 里的工具
> （即便工具的 execute ctx 是某个不会被 `run.cancel` 触达的子 ctx）。G22③ 断言的正是这一点。
> 不要为了"保证唤醒"再给附件派生独立的 session ctx——那会多一条生命周期。

- **`Recv`（工具侧）**：
  ```go
  func (a *attachment) Recv(ctx context.Context) (agentcore.ToolInput, error) {
      for {
          a.h.attachmentMu.Lock()
          if !a.attached || a.detached || a.ended {
              a.h.attachmentMu.Unlock(); return agentcore.ToolInput{}, agentcore.ErrDetached
          }
          if len(a.inputs) > 0 {                 // 有货：取一条就返回
              v := a.inputs[0]; a.inputs = a.inputs[1:]
              a.h.attachmentMu.Unlock(); return v, nil
          }
          wake, det := a.inputWake, a.detachedCh  // 快照后解锁再等
          a.h.attachmentMu.Unlock()
          select {
          case <-wake:       continue          // 有新输入（或别人抢走）→ 回到锁内复检
          case <-det:        return agentcore.ToolInput{}, agentcore.ErrDetached
          case <-ctx.Done():                     // **分离优先于 ctx**：复检一次再决定
              a.h.attachmentMu.Lock()
              gone := a.detached || a.ended || !a.attached
              a.h.attachmentMu.Unlock()
              if gone { return agentcore.ToolInput{}, agentcore.ErrDetached }
              return agentcore.ToolInput{}, ctx.Err()
          }
      }
  }
  ```
  三个要点：**锁外阻塞**、**唤醒后一定回锁复检**（否则会丢输入）、**错误优先级写死**
  （`ErrDetached` 先于 `ctx.Err()`，§4.6 关停同时触发两者时工具只需判一种）。
- **`Attached()` / `WaitAttached`**：`Attached()` 就是 `a.attached && !a.detached && !a.ended`（锁内读）；
  `WaitAttached` 按 §4.9 的四条实现规则，等 `a.attachCh`（附着时 `close` 一次）。
- **`close`（唯一实现，`sync.Once` 包住全部）**：
  ```go
  func (a *attachment) shutdown() {          // 三处并发调用都走它
      a.once.Do(func() {
          a.h.attachmentMu.Lock()           // 与在途 Send 串行化
          a.detached = true
          close(a.views); close(a.detachedCh)
          a.h.attachmentMu.Unlock()
      })
  }
  ```
  **`once.Do` 必须包含整个状态转换与两个 `close`**——只包标记的话，并发调用方会在
  `Do` 返回前就看到 `detached=true` 而 channel 还没关（G21④ 会 flaky）。
  `sync.Once.Do` 会阻塞并发调用方直到首个调用返回，因此三处并发关闭后
  `Detach` 返回时两个 channel **一定**已关闭。
  注意：`shutdown` 自己**取锁**，所以调用方必须在**锁外**调它（不能持着 `attachmentMu`）。
- **登记**（`OnToolCall` → 建附件入表）也必须复检 `h.closing`：已 `closing` 则返回 `nil`（等价"这个
调用没有附件"，整条路径退化为旧行为）。否则会出现"`Close` 已摘完表，这个附件随后登记进去、永不关闭"。
锁序同 `AttachTool`：`stateMu → attachmentMu`。
- **`AttachTool`（UI goroutine）按锁序同时持两把锁**，消除"判定后被执行器侧的 `att.End()` 抢走"的窗口：
  ```go
  // 错误优先级写死：closing → ErrClosed（永远先于 ErrNoSuchCall）；
  //                无此 call / 已结束 → ErrNoSuchCall；已附着 → ErrAttached。
  h.stateMu.Lock()
  defer h.stateMu.Unlock()
  if h.closing { return ToolAttachment{}, ErrClosed }
  h.attachmentMu.Lock()
  defer h.attachmentMu.Unlock()
  a := h.attachments[callID]                 // 与登记/End() 同一把锁，无窗口
  if a == nil || a.ended { return ToolAttachment{}, ErrNoSuchCall }
  if a.attached { return ToolAttachment{}, ErrAttached }
  a.attached = true
  close(a.attachCh)                          // 唤醒 WaitAttached；由 attached false→true 保证只关一次
  return ToolAttachment{Views: a.views, Send: a.sendInput, Detach: a.shutdown}, nil
  ```
  **签名不带 `ctx`**：`AttachTool(callID)`（§4.3 的接口定义就是不带）。它是 UI goroutine 上的
  本地调用，没有取消/超时语义，带 `ctx` 只会让人以为它可取消。
- **`ToolEnd`（host 事件面）不是附件清理点**：附件由执行器侧的 `att.End()`（§4.9「接线」）
  在 `ToolExecutionEndEvent` **之前**关掉，所以 `ToolEnd` 事件到达时 `attachments` 里已经没有它。
  其他路径（发布失败 / panic recover / 未来新增的 early return）由 `defer att.End()` 兜底——两处都幂等。
  host 处理 `ToolEnd` 事件本身只清 run 状态，**不要再碰 `attachments`**。
- **`Close` 第 2 步**：取 `attachmentMu` 摘出全部附件 → 解锁 → 逐个 `a.shutdown()`。
- **没有任何路径在持锁时做阻塞操作**（`shutdown` 自己取锁，所以调用方必须先解锁）——
  否则与 §4.7 的"锁内只允许 `go`、绝不同步等待"冲突。

#### 通用 `onUpdate` 桥（让既有工具零改动获得实时视图）

每个工具调用的 `onUpdate(agentcore.AgentToolResult)` 都被 host 包一层：

- 工具**没有认领** session → host 自动把它转成
  `agentcore.ToolView{Kind: "", Text: agentcore.ContentToText(partial.Content)}` 推进附件。**因此任何已经在 emit partial 的工具（`bash` 就是）不改一行就获得实时视图**，
  前端按 `Kind==""` 渲染纯文本。
- 工具**认领了** session（即已经通过它 `Send` 过）→ host **不再桥接**（避免同一路输出被写两次），富视图由工具自己 `Send`。仅 `ToolSessionFromContext` 取到 session 不算认领，否则「先探测、后降级」的工具会静默掉光 host 的通用进度桥。

**判据必须是可观察的，且能跨包**。用 `agentcore` 侧的 holder（host 建、工具取、host 读）：

```go
// agentcore
type ToolSessionHolder struct{ inner ToolSession; claimed atomic.Bool }
func NewToolSessionHolder(s ToolSession) *ToolSessionHolder
func (h *ToolSessionHolder) Claimed() bool
func WithToolSession(ctx context.Context, h *ToolSessionHolder) context.Context
func ToolSessionFromContext(ctx context.Context) (ToolSession, bool)  // 返回包装后的 session，不置位 claimed；首次 Send 才置位
```

host 自己 `NewToolSessionHolder` 并保留指针，桥接逻辑读 `holder.Claimed()`——
**不能**靠再调一次 `ToolSessionFromContext`（那恒为 true，会把所有工具的桥接都跳过）。
契约：工具应在 `Execute` 开头取 session；取 session 本身不认领，所以即使它在首个 `onUpdate` 之后才取，
桥接仍会继续，直到它真正 `Send` 出第一帧为止（自己的富视图开始后 host 才停止桥接，不丢内容也不翻倍）。

#### 降级阶梯（本面唯一的"框架承诺"）

| 情况 | 行为 |
|---|---|
| 工具没调 `ToolSessionFromContext` | 不产生任何交互；普通工具，零成本（进度仍走 `onUpdate` 桥） |
| **ctx 里没有 session**（`ok == false`：`emit==nil` / `OnToolCall==nil` / host `closing`） | 工具**必须**直接走非交互路径；调 `WaitAttached`/`Send`/`Recv` 会 nil 解引用 |
| 工具调了，但没人附着（headless / REPL / 面板没开） | `WaitAttached` 超时 → 工具走非交互路径；`Send` 仍**写槽**（不报错、不阻塞），只是没人读、`Recv` 立刻 `ErrDetached`；`Text` 与最终 `Result` 照常进 `ToolEnd` |
| 前端附着得晚（`ToolStart` 送达后几百 ms） | `WaitAttached` 等到即进入交互——**这就是它存在的原因** |
| 前端不认识 `Kind` | **必须**渲染 `View.Text`，不得丢弃 |
| 前端短暂离开 | `Detach()`；工具收到 `Detached()`，应自行收尾（不视为 run 失败） |
| run 被取消 / 关停 | `run.cancel` + §4.6 第 2 步的分离，两条路径都让 `Recv` 返回 |

#### 边界（诚实写明，不隐瞒）

- conflating **只保证通道不积压，不限制生产者成本**。`bash` 每次 `Write` 仍调
  `j.buf.String()` 做全量拷贝、`bytes.Buffer` 也无上限（`bash_background.go:46,88`），
  大输出下仍是 O(n²)。**改这个属于 bash 工具自身**（§2 不做）；框架只保证"前端不会被淹"。
- **不做 PTY / 终端仿真**：`ToolInput{Kind:"key"}` 是**不透明字节**，向 pipe 写 `0x03`
  **不会**产生 SIGINT。交互式终端的 PTY、resize、信号语义由工具自己负责，框架只搬字节。
- 不保证 `ToolView` 与 `ToolStart`/`ToolEnd`/`TextDelta` 的**跨面顺序**（与 §4.1 一致）。
- 不把 `ToolView` 落进会话文件（交互内容不是对话历史；最终结论走 `ToolEnd.Result`）。

#### 前端契约

**TUI 的落地形状**（写死，免得实现者猜 Bubble Tea 的接线；**所有 `agenthost` 类型/接口在 `tui` 包内
都要写全 `agenthost.` 前缀**——`tui` 没有裸的 `Host`/`SkillRef`/`SkillSelection`/`ToolViewFrame`
这些本地类型）：

```go
// 两种本地消息（`waitToolView` 只会产生这两种；附着失败在 attachTool 里就静默返回了）
type toolViewMsg struct{ callID string; frame agenthost.ToolViewFrame }   // 一帧视图
type toolViewsClosedMsg struct{ callID string }                 // Views 关闭（ToolEnd / Detach / Close）

// 附着：收到 Event 里的 ToolStart 就调
func (m *Model) attachTool(callID string) tea.Cmd {
    att, err := m.h.AttachTool(callID)
    if err != nil { return nil }               // ErrNoSuchCall/ErrAttached/ErrClosed：静默，不打扰用户
    m.attachments[callID] = att
    m.attachOrder = append([]string{callID}, m.attachOrder...)   // 焦点栈（见下）
    if m.focusCall == "" { m.focusCall = callID }   // 首个附着者拿键盘
    return waitToolView(callID, att.Views)      // 起一个阻塞读
}

// 每读一帧就 re-arm 一次（Bubble Tea 的标准模式：一个 Cmd 只读一次）
func waitToolView(callID string, ch <-chan agenthost.ToolViewFrame) tea.Cmd {
    return func() tea.Msg {
        f, ok := <-ch
        if !ok { return toolViewsClosedMsg{callID} }
        return toolViewMsg{callID, f}
    }
}
```

`Update` 里，两条**都要先判"这个 call 还在不在"**——`§4.9` 明确不保证视图面与 `ToolEnd` 的
跨面顺序，所以晚到帧是**正常现象**，不是异常：

```go
case toolViewMsg:
    att, alive := m.attachments[msg.callID]
    if !alive { return m, nil }                    // 晚到帧：附件已被 ToolEnd 清掉 → 丢弃，别再 re-arm
    if msg.frame.Seq <= m.lastSeq[msg.callID] {     // 乱序兜底：只丢这一帧，**必须继续 re-arm**
        return m, waitToolView(msg.callID, att.Views)
    }
    m.lastSeq[msg.callID] = msg.frame.Seq
    m.renderToolView(msg)                          // 或转给 toolcard
    return m, waitToolView(msg.callID, att.Views)  // re-arm（用 map 里的活句柄，不用消息里的）

case toolViewsClosedMsg:
    m.dropAttachment(msg.callID)                   // 见下
    return m, nil
```

**为什么必须 `alive` 判定**：晚到帧携带的 `callID` 已不在 `m.attachments` 里时，若照旧
`waitToolView(callID, att.Views)` 用零值 `att`，会去读一个 **nil channel**，那条 Cmd 永久阻塞。

`dropAttachment(callID)` 是唯一清理点（`toolViewsClosedMsg`、`ToolEnd`、用户 `Detach` 都调它）：
`delete(m.attachments)` + `delete(m.lastSeq)` + 从焦点栈里摘掉 + 按规则迁移焦点。

**焦点需要一个顺序栈**（map 遍历顺序实现不了"最近一次附着的仍存活 call"）：

```go
m.attachOrder []string   // 附着顺序，后进在前；只存仍存活的 callID
```

`attachTool` 成功时 `m.attachOrder = append([]string{callID}, m.attachOrder...)`；
`dropAttachment` 时从切片里删除该 id。焦点迁移就取 `m.attachOrder[0]`。

**焦点规则**（多路视图，单键盘）：

| 事件 | 焦点去向 |
|---|---|
| 首个附着 | 新附着的 call |
| 又附着一个（已交互中或未交互） | **不变**——用户正在看的不被打断 |
| 用户显式切换（Tab / 面板点击） | 切到目标 call；纯前端状态 |
| 焦点 call 结束或 `Detach` | 退到"最近一次附着的仍存活 call"；没有则回 composer |
| 全部结束 | 回 composer，`focusCall = ""` |

**`ToolEnd` 也要清理，且走同一个 `dropAttachment(callID)`**：即使没收到 `toolViewsClosedMsg`
（例如从未附着），`ToolEnd` 到达时也必须调 `dropAttachment` ——它是**唯一**清理点
（`attachments` / `lastSeq` / `attachOrder` / 焦点四处一起改）。**不要**在这里直接
`delete(m.attachments, ...)`，那会留下 `lastSeq` 与 `attachOrder` 的孤儿条目，焦点迁移也会错。
re-arm 链由 `alive` 判定 + channel 关闭自然终结，不需要显式取消。

- 键盘归属是**前端本地状态**：附着时把按键改道给 `Send`，分离时还回 composer。
  host 不参与，因此 `Snapshot` **不新增字段**。
- **视图可以多路，键盘只有一个焦点**：前端可以同时附着多个 call（否则并发工具里只有第一个
  能交互，其余白等 `WaitAttached` 后降级），但同一时刻只有**一个**聚焦 call 接收键盘；
  切换焦点是前端本地状态，host 与工具都不感知（工具只看到"我这一路没有输入"）。
- `Detach` 与"取消整个 run"是两件事：前者只离开面板，后者走 `Cancel`（§4.3）。
- **未知 `Kind` 必须渲染 `View.Text`**，不得丢弃。

## 5. 会话状态归属（32 字段完整表）

| 字段 | 归属 | 说明 |
|---|---|---|
| `store` `creds` `cwd` `trust` `reloader` | shared | 进程级依赖，不随 reload 换 |
| `memoryRoot` | binding | 由 `run.MemoryRootFromTools(opts.Tools)` 取（`session.go:276`、`reload.go:74`），`/rebuild` 靠它找 checkpoint（`session.go:527-529`）——**不是** `memstore` 的派生 |
| `mcp` | shared（跨 binding 存活，reload 换新实例） | MCP 每次 `connectMCP` 新建并关闭旧的（`cli/run/run.go:283-291`、`reload.go:212-216`） |
| `skills` | **binding**（随 binding 一起换） | 每次重读盘（`cli/run/run.go:342`），所以 `Snapshot.Skills` 的来源是 binding，不是 shared |
| `plugins` `memstore` `jobs` `schedule` `reminders` | shared（reload **复用同一实例**） | 实测：plugins 复用（`cli/run/run.go:267-270`）、memory 仅"新配置关掉 memory"时才关（`cli/run/run.go:177-184`）、jobs 复用（`cli/run/run.go:211-215`）、schedule 复用（`cli/run/run.go:254-259`）、reminders 仅 nil 时新建（`reload.go:65-68`）——**`/new` `/resume` 例外**：那是新会话，先置 nil 再按新 `b.tools` 建（§4.8）。**不要**按"整体替换"处理，否则会重复 `plugin.Discover` 或丢掉后台 children |
| `header` `agentCtx` | binding | `/new` `/resume` 替换；`agentCtx` 是工具集 + `CompletionRequest` 的来源 |
| `reg` | binding | **独立字段，不是派生值**：`mcp.Manager.BindRegistry(reg)` 绑定的是这个实例（`session.go:291`、`reload.go:121`），`mcp.go:668-680` 存指针并在 Enable/Disable/Refresh 直接改它（`mcp.go:488-493,609-627,764-771`），**不碰 `agentCtx.Tools`**；后者由 `syncMCPTools`（`session.go:331-383`）事后对齐。装配后必须重新 Bind；`cli.Host.Registry()` 直接返回它 |
| `toolsSnapshot` `mcpStatus` `shell` `bashJobs` | **host 自持**（不在 §5 的 32 字段里，同 `attachments`） | `toolsSnapshot`：`Snapshot.Tools` 的唯一真源（**不读 `agentCtx.Tools`**，它在 run 期间被改写）；`mcpStatus`：`Snapshot.MCP` 的来源（锁外采样 `Statuses()`）；`shell`：`*sessionshell.Shell`，装配时 `run.ShellFromTools(b.tools)` 取一次，`/sh` 用它跑命令（nil = `--no-tools`，见 §4.3 的三条守卫）；`bashJobs`：`*agenttool.BashJobStore`，同样装配时 `run.BashJobStoreFromTools(b.tools)` 取一次（`/jobs` 用）。**这几个字段都在每次装配（`/new` `/resume` `reload`）时按新 binding 重取**，不是"进程级只取一次" |
| **`Live()` 适配层** | 派生（不存字段） | `cli.Host` 要求 `Live() *cli.LiveConfig`，而 `cli/status.RunStatus` 用它 4 次（`status.go:117` 起）。做法：由 `desired` **现场合成**一个只读 `*cli.LiveConfig`（Model/Provider/BaseURL/Protocol/ThinkingLevel 取 `desired`，ContextWindow/Compaction 取 `desired.Plan`）。注释写死"报告路径只读、任何写回都是 bug" |
| `Notifier()`/`Goal()`/`Input()`/`ConfirmMu()` | 恒返回 nil | 现状 `tui/host.go:40,43,48,49` 就是 `return nil`——`/goal`/`/btw` 只在 REPL（§2 排除），不搬 |
| `NotifierHandle()` | ← binding 的 `onEvent` | **不是 nil**（`tui/host.go:41`）；`cli.Host` 27 方法之一，别当死方法删 |
| `Skills()` | 返回 `skills` 原始切片（**只读**） | `cli.Host` 要 `[]*runtime.Skill`；`Snapshot.Skills`/`ListSkills()` 是 `SkillRef` 投影。`SkillRef.Builtin ← builtinskills.IsVirtual(skill.Path)`（`skillmcp.go:259`）在**装配时冻结** |
| `Store()` 适配层 | 派生 | 注入 fake `SessionStore` 时返回 nil；`ResumeHint()` 相应降级（`cli.PrintResumeHint` 要具体 `*session.Store`） |
| `telemetry` `hookDeps` `onEvent` | binding | 每次装配重建（`telemetry` 由 `/new` `/resume` 新装配重建 holder，不调 `Reset`；见 §4.8） |
| `slash` → `slashReg` | binding | **不是删除**：`cli.Host.Slash()` 必须返回真实 `*runtime.SlashRegistry`（`cli/status` 从 `Slash().List()` 统计 `SourcePlugin`/`SourceUser`），而 `commandCatalog` 是纯值、投影不出来。做法：装配/`/new`/`/resume`/`reload` 时与 `commandCatalog` **同在锁外构建、同一次发布安装**，只服务 `cli.Host.Slash()`；`Invoke` 仍用每次重建的临时注册表 |
| `dispatcher` | binding | 由含 SessionID 的 `HookDeps` 构造（`hooks_install.go:30-37`），每次装配重建 |
| `curLeaf` `persisted` `compacted` | binding | 持久化游标（`persisted` 是 **int**） |
| `live` | **删除** | 拆成 `desired`/`applied turnConfig`（§4.7） |
| `cancelRun` `cancelCompact` | host 状态 | 并入 `run.cancel` / `maint.cancel`；`maint.cancel` 仅 compact-attempt/rebuild 非 nil，原 `cancelCompact` 对应前者，rebuild 的取消是新增 host 状态 |
| `pendingNotice` | host op 状态 | 发 `Notice` |
| `queue` | host 状态 | §4.4 |
| `opts` | **拆分** | UI 字段 → `tui.Options`；harness → `agenthost.Spec` |
| `lastBtw` `lastBtwBase` | **保留** | `cli.Host`（`host.go:84-87`）要求 `LastBtw/SetLastBtw/LastBtwBase/SetLastBtwBase`，§2 又不改 `cli.Host`；TUI 无消费者，值保持零值 |

> 注：`binding.tools`（§4.7 的 `binding` 字段，= 本次装配传入的 `Spec.Tools`/`opts.Tools` 快照，与 run 期被改写的 `agentCtx.Tools` 分开）是 `binding` 的派生字段，不占本表的 32 字段账。
>
> 注：`shared` 表示"由 host 持有、跨 binding 存活"，**不**表示可跨 binding 复用状态——
> `dispatcher` 虽由 host 持有，仍随 binding 重建。

## 6. 快照 DTO

```go
type SessionView struct {
	Snapshot     Snapshot
	History      agentcore.MessageList // 仅供 replay
	// 无 InputHistory：输入归 UI，UI 用 cli.UserInputs(view.History) 播种
}
```

**`Snapshot` 16 字段的来源**（与 §5 的 32 字段对应；未进 `Snapshot` 的 26 个见下段）：

| 字段 | 唯一来源 | §5 对应 / 说明 |
|---|---|---|
| `Session` | `binding.header`（ID/Cwd/CreatedAt/UpdatedAt/IsSubAgent） | `session` 的只读投影 |
| `Model` | `applied`（`atomic.Pointer[turnConfig]`）→ `publishSnapshotLocked` 是**唯一**转换点（`ModelInfo` 取 `cfg.ProviderName/Model/Protocol/Thinking`，`BudgetInfo` 取 `cfg.Plan.TriggerInfo` 与 `Plan.LimitsSource`） | `live` 的规范化投影 |
| `Pending` | `desired` 与 `applied` 不同时（**只比** ID/Provider/Protocol/Thinking/Budget；`Fetched`/`FetchedAt` 不参与） | `live` 的目标值；每次新建 |
| `Usage` | `usageInfo`（run 结算后在锁内 `h.usageInfo = ...` 再发布；其余发布点读该字段，**不重算**） | `telemetry` 的投影 |
| `Tools` | `toolsSnapshot` | `agentCtx.Tools` 不可直接读 |
| `Skills` | `binding`（每次重读盘） | `m.session.skills` |
| `MCP` | `mcpStatus`（锁外采样） | `m.session.mcp` |
| `Trust` | `trust` manager（**shared**；`/trust` 返回后锁外采样 `TrustInfo`） | `m.session.trust` |
| `Busy`/`Running`/`InputQueueable`/`CompactOwnsKeyboard`/`ShellBusy` | 派生（§4.3） | `m.running`/`m.compacting` 的替代 |
| `Operation`/`Gate` | `run`/`maint`/`gate` 登记点 | `m.compacting` |
| `Reload` | `maint` 登记/完成闭包 + `ReloadNotice` 生成点（写 `ReloadState`） | `live` 的 reload 状态 |

**未进 `Snapshot` 的字段及其通路**（§5 共 32 个；被投影消费 6 个：`header`/`live`/`telemetry`/
`skills`/`mcp`/`trust`，其余 **26** 个——`agentCtx` 仅 run 执行副本，`Snapshot.Tools` 的真源是
host 自持的 `toolsSnapshot`）：`queue`→`QueueUpdate`；`jobs`→`SubAgentsSnapshot`；
`memstore`→四个报告；`curLeaf`/`persisted`/`compacted`→无 UI 消费者（只服务 `ResumeHint`）；
`agentCtx`/`reg`/`store`/`reloader`/`plugins`/`memoryRoot`/`creds`/`cwd`/`schedule`/`reminders`/
`hookDeps`/`onEvent`/`slash`/`dispatcher`/`cancelRun`/`cancelCompact`/`pendingNotice`/`opts`/
`lastBtw`/`lastBtwBase`→host 内部（`opts`/`lastBtw` 仍为 `cli.Host` 保留）。

```go
type Snapshot struct {
	Session   SessionInfo
	Model     ModelInfo        // applied
	Pending   *ModelInfo  // 每次发布 new(ModelInfo)，禁止原地改（否则冻结副本被同步修改）       // desired，与 applied 不同才非 nil
	Usage     UsageInfo
	Tools     []ToolInfo
	Skills    []SkillRef   // 轻量：正文/参数只能经 SkillDetail(name) 取；ListSkills 返回同款 SkillRef，无正文
	MCP       []ServerStatus
	Trust     TrustInfo
	// UI 的 4 个谓词（由 Operation 派生）+ 1 个独立字段 ShellBusy（来源 h.shell != nil）：
	//   Busy = {prompt, auto-compact, compact-attempt, maintenance（6 kind）}
	//          // = 现状 m.running 的语义：spinner 转、13+ 处抑制守卫生效。
	//          // **排除 idle 与 attempts-between**（`compactstate.go:34-44` "the spinner stops"）。
	//   InputQueueable = {idle, prompt, auto-compact, compact-attempt, attempts-between, auto-reload}
	//          // = 输入**应交给 host** 的集合。**排除** maintenance 的其余 5 个 kind——那些本地
	//          // 丢弃纯 prompt，但**斜杠命令与 /exit /help 仍转给 Invoke**。
	//          // idle 必须在内，否则第一次输入就被本地丢掉；
	//          // 最终判定仍由 Submit 给出（idle → 启动，maintenance → ErrBusy）。
	//   CompactOwnsKeyboard = {compact-attempt, attempts-between}
	// Running 只表示"存在 activeRun 且它拥有输入权（Cancel 作用于 run.cancel）"：
	//   Running = Operation ∈ {prompt, auto-compact}
	// compact-attempt 与 rebuild 也有取消权，但它们不是 run，不进入 Running。
	// spinner 用 Busy，不用 Running：现状 /compact /rebuild /reload /mcp /fetch /new 都会转。
	// 唯一例外是 attempts-between（两轮尝试之间 spinner 停、改画 compactingStatusLine）。
	Busy                bool
	Running             bool
	InputQueueable      bool   // **UI 判定 = InputQueueable && !ShellBusy（两项都要读）**
	CompactOwnsKeyboard bool
	ShellBusy           bool   // /sh 在飞（不计入 Busy；不从 InputQueueable 派生）
	Operation Operation        // 展示投影；控制判定用 §4.3 的派生状态
	Gate      GateSnapshot     // 与 Operation 同一次原子发布
	Reload    ReloadState
}

// Operation 是 Snapshot 的**展示投影**，不是控制态：控制判定永远用 §4.3 的派生状态。
// 其中 auto-compact 是 prompt 的细分（交互语义与 prompt 相同），
// reload/auto-reload/rebuild/mcp/fetch/new-resume 是 maintenance 的细分。
type Operation string
const (
	OpIdle           Operation = "idle"
	OpPrompt         Operation = "prompt"
	OpAutoCompact    Operation = "auto-compact"      // run.phase == phaseAutoCompact
	OpCompactAttempt Operation = "compact-attempt"
	OpAttemptsBetween Operation = "attempts-between" // sticky 门禁、无 attempt
	OpReload         Operation = "reload"
	OpAutoReload     Operation = "auto-reload"
	OpRebuild        Operation = "rebuild"
	OpMCP            Operation = "mcp"
	OpFetch          Operation = "fetch"
	OpNewResume      Operation = "new-resume"
)

type SessionInfo struct{ ID, Cwd string; CreatedAt, UpdatedAt time.Time; IsSubAgent bool }
// 无 Exists：`Exists(id)` 是磁盘 I/O，不能进发布路径；`resumeHint` 在 persist 成功时算好并冻结
type ModelInfo   struct{ ID, Provider, Protocol string; Thinking agentcore.ThinkingLevel; Budget BudgetInfo }
type ToolInfo    struct{ Name, Description string }   // 无 Enabled：agenttool 里没有启用/禁用概念
type ServerStatus struct{ Name string; Active bool; Tools int; Error string } // 与 mcp.ServerStatus 同名，避免机械替换时改名
type TrustInfo   struct{ Enabled, Found bool; Decision trust.Decision }
// Found ← trust.Manager.NearestTrustDecision(cwd).Found；Found=false ⇒ Decision=Undecided
// 没有 Path：`Result.Path` 是命中的祖先目录、`DefaultPath()` 是另一个值，都不是展示所需。
// internal/trust 是**三**值（Undecided/Trusted/Untrusted），无 State；Enabled 表达 trust==nil 的"已禁用"

// At 是 host 观察到成功 CompactionEvent 的本地时间；agentcore.CompactionEvent 本身没有时间戳，
// replay 的历史压缩没有来源，此时为零值。
// 单位是 token，与 CompactionEvent.TokensBefore/After 一致；渲染用 >0 区分未知。
type CompactionInfo struct{ Reason string; Before, After int; At time.Time }

type BudgetInfo struct {
	LoopWindow    int      // ← TriggerInfo.Window
	LimitsSource  string   // ← provider.LimitsSource 的原始字符串，UI 不改写
	FallbackInUse bool     // ← LimitsSource == provider.LimitsFallback
	InputBudget   int      // ← TriggerInfo.Budget
	TriggerPoint  int      // ← TriggerInfo.Point
	Reserve       int      // ← TriggerInfo.Reserve
	Fraction      float64  // ← TriggerInfo.Fraction
	TriggerSource string   // ← string(TriggerInfo.Source)
	TriggerDetail string   // ← 渲染后的可读文本
}

// 唯一填充点：run 结束时用 EstimateContextTokens + provider usage 结算一次，随 Done 发布；
// 流式期间 UI 读本地 ctxMeter，不回写。
type UsageInfo struct {
	Known, Measured bool
	// 无 Streaming：逐 token 的流式增量不进快照（否则每个 TextDelta 都要发布一次）。
	// UI 用本地 TextDelta 增量叠加，注释写死"仅 UI 本地，不回写 host"。
	Used, Provider, Appended, Compactions int
	LastCompaction *CompactionInfo
}

// SkillInfo 必须是"渲染 + 参数表单"都够用的值：skillargs.go 现在读
// s.Frontmatter.Name / s.Body 并调 runtime.SkillParams(s.Body)（skillargs.go:56-61），
// picker 还按 s.Path 判断 built-in。因此 DTO 需要 Body（供 host 的 SkillParams 解析）
// 与 Name/Description；Path 不暴露，只用 Builtin 布尔。
// SkillRef 是 Snapshot 里用的**轻量**投影：状态面板只需这些（statuspanel.go:207-234,717-737）。
// SkillRef 不含 Body：正文与参数**只能**走 SkillDetail(name)，不进每帧快照——
// 否则每次 gate/queue 变化发布都要 clone 全部正文。
type SkillRef struct {
	Name, Description      string
	Builtin                bool
	DisableModelInvocation bool
	// Hint 由 host 在**构建 binding 时**调用一次 (*runtime.Skill).ParamHint() 并冻结；
	// publishSnapshotLocked 直接复用该字符串，UI 不重算、不重新拼接
	// （picker 每行渲染用，tui/skillmcp.go:265）。断言：SkillRef.Hint == skill.ParamHint()。
	Hint                   string
}

// SkillInfo 是**按需**返回的完整值（参数表单用）。
type SkillInfo struct {
	SkillRef
	Body   string       // 技能正文；参数占位符由 host 的 SkillParams 解析
	Params []SkillParam
}

// SkillParam 带方法（不是纯数据）：Syntax() 由 Index/Rest 计算，
// 内部调用 runtime 的同一实现，避免把格式化逻辑复制到 UI。
func (p SkillParam) Syntax() string
// 与 runtime.SkillParam 同构；不冗余存 Syntax——UI 由 Index/Rest 调同一纯函数生成。
// 空 Params 表示无参数技能，UI 合成 free-text Rest 槽（skillargs.go:61-67）。
type SkillParam struct{ Index int; Rest bool; Default string }
type SkillSelection struct{ Name string; Args []string }
type ComposedPrompt struct{ Prompt string; Used, Missing []string }

type SubAgentSnapshot struct{ ID, Desc, Activity string; Tokens int
                              Blocks []agentcore.SubAgentBlock; StartedAt time.Time }

type GateSnapshot struct{ Active, Automatic bool; Attempt int; LastErr string }
type ReloadState  struct{ InProgress bool; LastErr string; Summary []string; At time.Time }

type SessionResult struct{ View SessionView; PreviousSaveErr error }
type CompactResult struct{ Applied, NoOp bool; Summary string
                           Event *agentcore.CompactionEvent; SaveWarning error }
type RebuildResult struct{ Summary, Body string }
type ReloadResult  struct{ View SessionView; Summary []string; Skills []SkillInfo; Removed []string }
type SetResult     struct{ Snapshot Snapshot; Text string }   // 无 Notices（SlashOutcome 只有 Message）
type FetchResult   struct{ Models []ModelChoice; Text string }
type ShellResult   struct{ Text string; TimedOut bool }   // /sh 的输出与超时标记
// —— 工具交互面（§4.9）。host 只搬形状，不解释 Kind/Data ——
// agentcore（tool session 侧）
type ToolView      struct{ Kind, Text string; Data any }
type ToolInput     struct{ Kind string; Data any }
type ToolSession   interface { Attached() bool; Send(ToolView); Recv(ctx) (ToolInput, error); Detached() <-chan struct{}; WaitAttached(ctx, time.Duration) bool }
type ToolSessionHolder struct{ /* inner ToolSession; claimed atomic.Bool */ }
func NewToolSessionHolder(ToolSession) *ToolSessionHolder
func (*ToolSessionHolder) Claimed() bool
func WithToolSession(ctx, *ToolSessionHolder) context.Context
func ToolSessionFromContext(ctx) (ToolSession, bool)
// agenthost（前端侧）
type ToolViewFrame struct{ Seq uint64; View agentcore.ToolView }
type ToolAttachment struct {
	Views  <-chan ToolViewFrame
	Send   func(agentcore.ToolInput) error
	Detach func()
}
// agentcore（**执行器与 host 之间的接线口**，§4.9「接线」；为什么在 agentcore：
// agenttool 不能 import agenthost，会成环）
type ToolCallAttachment interface {
	Wrap(ctx context.Context) context.Context   // 注入带 ToolSession 的 ctx
	OnUpdate(partial AgentToolResult)           // 内部判 Claimed()；认领过就 no-op
	End()                                       // 幂等：摘表 + shutdown
}
var ErrDetached = errors.New("tool session detached")  // 权威定义在 agentcore；agenthost 侧 `var ErrDetached = agentcore.ErrDetached`

type Outcome struct {
	Text, Prompt string
	Action       bool
	// 结构化结果：只有对应命令非 nil，UI 用它更新卡片/计量条（不要从 Text 反解）
	Compact *CompactResult   // /compact
	Rebuild *RebuildResult   // /rebuild
	Reload  *ReloadResult    // /reload
}
// 无 Notices（同 SetResult）。
// 未命中（非 slash / 未知命令）= ErrNotACommand；已注册但 TUI 不实现 = ErrUnsupported。
// 实现：用**已切出的 name**（与分派表同口径）配一份 host 自持的 `replOnly` 集合
// （fork/clone/tree/rewind/export/import/copy/dream/goal/btw——registry 里是空 Action，只为 /help 列出）：
//   out, err := reg.ResolveOutcome(line)
//   if err != nil { return Outcome{}, ErrNotACommand }      // 未知命令统一映射
//   if out.Handled && out.Kind == runtime.SlashAction && replOnly[name] {
//       return Outcome{}, ErrUnsupported
//   }
// `SlashOutcome` 没有 Source 字段，别写 out.Source。
// 哨兵都在 agenthost：ErrBusy / ErrClosed / ErrCloseTimeout / ErrNotACommand / ErrUnsupported /
//   ErrAttached / ErrNoSuchCall。
// **`ErrDetached` 的权威定义在 `agentcore`**（`agentcore.ErrDetached`）——因为
// `agentcore.ToolSession.Recv` 会返回它，工具侧必须能 `errors.Is` 而不 import host（那会反向依赖）。
// `agenthost` 侧写 `var ErrDetached = agentcore.ErrDetached` 供前端复用，两处是**同一个值**。
// `ErrAttached`（重复附着）与 `ErrNoSuchCall`（call 已结束）只由 host 产生，留在 agenthost。
// **注意 `ToolSession.Send` 没有错误返回**（它总是写 conflating 槽，只是不报错/不阻塞），
// 因此没有 `ErrStalled`，工具侧也没有"发送失败"分支。
// UI 文案（`errors.Is` 分派，**不要**直接打印 err）：
//   ErrBusy        → "command unavailable: <op> in progress"，`<op>` =
//                    Operation != idle ? Operation : (ShellBusy ? "shell" : "report")
//   ErrClosed      → "session is closing"
//   ErrNotACommand → 保留具体文本：`fmt.Sprintf("unknown command %q", line)`（UI 侧拼，host 不带命令名）
//   ErrUnsupported → "unsupported in the TUI"

// CommandInfo 携带预渲染的标签，UI 不接触 runtime 枚举。
// /help 的 "(source: ...)" 实际只用 Tier.String()（registry.go:436-447、repl/interactive.go:334），
// 所以 TierLabel 是它唯一的来源；SourceLabel 取自 SlashCommandSource（builtin/plugin/user），
// 目前只有 /status 一类统计需要，值为空时 UI 不渲染。
type CommandInfo struct {
	Name, ArgumentHint, Description string   // 无 Aliases：SlashCommand 没有该字段，/effect 是独立条目
	TierLabel   string // 直接来自 runtime.Tier.String()：builtin/project/global/package/settings/cli
	SourceLabel string // 直接来自 runtime.SlashCommandSource.String()（builtin/plugin/user）
	TUIOnly     bool
}
type ModelChoice   struct{ Provider, ID, Label string }
// SessionSummary 是 /resume 列表的一行。字段取自 session.SessionSummary 的
// Header{ID,Cwd,Model,UpdatedAt} 与 Preview（session.go:691-694）。
type SessionSummary struct {
	ID, Cwd, Model, Preview string
	UpdatedAt               time.Time
}
```

**`/resume` 列表的渲染适配**

现有 `cli.DescribeSession(sum session.SessionSummary, now time.Time) string`
（`sessionlist.go:22-34`）收的是 session 包类型，新 DTO 传不进去；直接在 UI 里转回
`session.SessionSummary` 又会把 P6 要删的 `session` 依赖带回来。做法是在 `cli` 里抽一个**纯值**函数：

```go
// DescribeSessionValues 是 DescribeSession 的纯值核心；两处共享同一份格式化逻辑，
// 避免 TUI 与 REPL 的输出漂移（G02 断言的 `/resume` 行由它产生）。
func DescribeSessionValues(id, cwd, model, preview string, updatedAt, now time.Time) string

// 旧签名保留给 REPL，内部委托：
func DescribeSession(sum session.SessionSummary, now time.Time) string {
	return DescribeSessionValues(sum.Header.ID, sum.Header.Cwd, sum.Header.Model,
		sum.Preview, sum.Header.UpdatedAt, now)
}
```

picker 的状态改为 `[]agenthost.SessionSummary`；`current` 标记直接用 `ID`。
store → DTO 的映射就是逐字段拷贝（`Header.ID/Cwd/Model/UpdatedAt` + `Preview`）。

**失败矩阵**

| 主操作 | 旧会话保存 | 结果 |
|---|---|---|
| 装配成功 | 成功 | 切换，`PreviousSaveErr=nil` |
| 装配成功 | 失败 | **切换**，`PreviousSaveErr` 非空 → UI 告警 |
| 装配失败 | 任意 | **不切换**，返回 error（同 `new.go:65-69`） |

**深拷贝规则**：`ContentList` 逐元素复制并 clone `json.RawMessage`；`MessageList` 按具体类型 clone；
`ToolStart.Input` 递归复制 map；`TelemetryEvent.ToolDurationsMs` 复制 map；
**`ToolEnd.Details` 的内置类型（`map[string]any` / `[]any` / `[]TodoItem` 等）在 translate 时递归复制**
——edit（`edit_tool.go:140`）与 todo（`todo_tool.go:158`）会塞 map/slice，UI 的 diff/todo 渲染读它们。
无法识别的第三方类型保持原样，并在该事件上标注 `DetailsShared`，G11 不对其断言。

## 7. 关键决策

| # | 决策 | 理由 | 否决 |
|---|---|---|---|
| D1 | 命令具名方法 | 进程内无序列化收益 | 信封协议 |
| D2 | 事件 channel + `askCh` | 事件单向、提问要等答复 | 提问塞进 Events |
| D3 | host 自定义 `Event`，内部算 delta | 增量不在 `AgentEvent` 里 | 复用 `AgentEvent` |
| D4 | `persist` 下沉（4 个调用点） | 消掉 UI 对 store 的引用 | 保留 `Persist()` |
| D5 | 互斥用 run/maint 正交状态 + 派生表 + 兜底（`/sh` 是独立第三槽，可与 run 并存） | run 与维护 op 互斥；manual compact attempt 必然 `gate.Active`，run 内 auto-compact 也可 `gate.Active`；其余 maintenance 不与 run/gate 并存 | 单维 opKind 枚举 |
| D6 | 只在 agenthost/tui 划界 | `cli/run` 已被四端使用 | 新建 `internal/harness` |
| D7 | 队列与执行同属 host | `m.queue = &s.queue` | UI 队列 |
| D8 | `Submit` 立即返回，不同步 `emit`（入队路径只做非阻塞 `QueueUpdate`） | 避免被背压卡住 | 提交时同步 emit |
| D9 | sub-agent：run 内事件 + 同 registry 投影 | 现状两条路都必要 | 只留其一 |
| D10 | `RunID` 只标注、不过滤 | 串行通道已足够 | UI 缓存到 `RunStarted` |
| D11 | 配置 = 完整 `turnConfig` + atomic 发布；`configGen` 删除 | `LiveConfig` 无锁；重算 plan 是纯内存 | 只存 Settings / 保留 SyncConfig |
| D12 | `Close(ctx)` + 唯一 finalizer；jobs 与 `/sh` 两个有界 grace（`JobGrace`/`ShellGrace`），其余等待无界；reload/MCP **等待** | 副作用在返回前已发生；调用方 ctx 只限制本次等待 | "丢弃结果" |
| D13 | jobs 跨会话串话**保持现状** | 既有缺陷，改它会改变行为 | 顺手修 |
| D14 | session 帧走唯一 sequencer；`Done` 只界定 run | 两个发送面无法建全局顺序 | "Done 是全通道末帧" |
| D15 | `askCh` 永不关闭 | `select` 挡不住 send-on-closed | 定义关闭者 |
| D16 | `/rebuild` 与 `/memory` 是 TUI-only 命令元数据，不进共享注册表 | 加进注册表会改变 REPL 的 `/help` | 注册后过滤 |
| D17 | auto-reload 与手动 reload 同属不可取消 | `Reloader.Reload()` 无 ctx 且返回前已产生副作用 | 给 auto-reload 设 cancel |
| D18 | 工具交互走**独立 conflating 通道**（`AttachTool`），不进 `events` | `events` 是 cap 64 + 阻塞发送 + `sendWG`；高频输出塞进去要么卡 loop 要么破关停协议。conflating 语义正好等于"实时输出只要最新状态" | 塞进 `Events()` 并给它加合并 |
| D19 | 框架对工具交互**只知道形状，不知道语义**（`Kind`/`Data` 由工具与前端约定） | 否则每加一个交互工具就要改 host；违反"框架不关注具体工具功能" | 在 host 里注册工具类型表 |

## 8. 分阶段实施

```text
P1 契约 ──► P2 Prompter ──► P3 搬迁 ──► P4 读侧收窄 ──► P5 命令下沉 ──► P6 清理
 (纯新增)      (小步)     (单次提交,8 步)   (串行)          (串行)
```

线性依赖。**各阶段可独立向前提交（独立 commit，且每阶段结束时整仓可构建）；回滚必须逆序。**
（P7 只依赖 P3，见本节末尾；各阶段的施工手册与测试方案在 `tasks/tui-host-split/README.md`，
本文仍是协议的唯一权威。）

### P1 契约骨架（纯新增，零接线）

**新增** `internal/agenthost/{host,event,prompt,snapshot,outcome,errors,spec,clone,config,sequencer,store,translate,interact}.go`
（`interact.go` 只放 §4.9 的**类型**；broker 实现属 P7）。

**同时新增** `internal/agentcore/toolsession.go`：`ToolView`/`ToolInput`/`ToolSession`（接口）/
`ToolSessionHolder` + `NewToolSessionHolder`/`Claimed`/`WithToolSession`/`ToolSessionFromContext`、
`ToolCallAttachment`（**接口**）、`var ErrDetached`。
**"空实现"的正确含义**：`ToolCallAttachment` 与 `ToolSession` 都是**接口**，P1 只落接口本身，
**不需要**任何 no-op 类型；P7 才提供唯一的实现（`agenthost.attachment` / `agenthost.toolCallAttachment`）。
P1 阶段的 `OnToolCall` 恒为 `nil`，所以没有"空实现"被调用。

`Spec` 与 `Options` 的拆分（`cmd/pigo/main.go:689-723` 的实际 **20** 个字段）：

| 归属 | 字段 |
|---|---|
| `agenthost.Spec`（18 + 3 可选 + 6 测试字段） | Model / ProviderName / Provider / BaseURL / APIKey / Protocol / ThinkingLevel / Tools / SysPrompt / ResumeID / Approve / Skills / Plugins / MCP / ConfigPrompts / CliPrompts / NoPromptTemplates / `Reloader`（**`agenthost.Reloader` 接口**，main.go 用 `agenthost.NewRunReloader(opts.reloader)` 包一层）；可选 `SessionStore`（默认 `*session.Store`）、`Graces`（默认零值）、`ContextWindow`（0 = 由模型推断；对应 `run.WithContextWindow`，`agents.go:213` 已有先例——G07 ⑤ 用它声明 32768） |
| `tui.Options`（2） | Version / InitialInput |
| 新接线参数（不是 main.go 现有字段） | `Host`、`AskCh`（由 `NewModel` 单独接收） |

**可选字段 `Graces`**（生产字段；零值即默认 2s）：

```go
// Graces.Job 只覆盖第 6 步 jobs.ShutdownAndWait 的等待上限；零值=默认 2s。
// finalizer 的其它等待（run/maint 退出、sendWG）都无界。
// 它只为 G07 能把"jobs 关停超时"这一路径测出来而存在，不改变正常行为。
type Graces struct{ Job, Shell time.Duration }
```

**测试钩子**：`Spec` 另有六个 test-only 字段（**不含** `Graces`），生产为零值：

```go
// QueueBarrier 是 G05 的 test-only 同步点：在"队列已变更、stateMu 已释放、
// drain 取快照之前"调用。生产为 nil。
type QueueBarrierPhase int
const (
	BarrierBeforeEnqueue QueueBarrierPhase = iota // Submit 在取 stateMu **之前**（队列尚未追加）
	BarrierBeforeDrainSnapshot                    // Done 后 pop 侧发 QueueUpdate 之前
)
// 调用点（都必须在锁外）：①`Submit` 在 `h.stateMu.Lock()` 之前调 BarrierBeforeEnqueue；
// ②`Done` 后 pop 的分支在**取 `h.stateMu` 之前**调 BarrierBeforeDrainSnapshot（读队列前）。
// G05 的两种交错：①阻塞 BeforeDrainSnapshot（Submit 已入队）→ "Submit 先" [A]→[]；
// ②阻塞 BeforeEnqueue（pop 尚未发生）→ "release 先"：队列保持 []、Submit 走 idle、
// 恰好一次 RunStarted、Rev 不变。
QueueBarrier func(phase QueueBarrierPhase)
// EmitBarrier：G07①"已 Add、尚未进 select"的 sender 停点。生产为 nil。
EmitBarrier func()
// ShellFinishBarrier：G07⑦ 让 /sh 收尾停在 close(done) 之前。生产为 nil。
ShellFinishBarrier func()
// ReportBarrier：G07④ 让"一个报告在飞"变得确定。**两次调用都必须在锁外**：
//   start —— 在 `withReport` 的首次临界区**解锁并成功返回之后**、报告 I/O 之前；
//   end   —— 在报告 I/O 结束后、`withReport` 的 defer 递减 `reporting` **之前**（仍不持锁）。
// 若插在守卫临界区内，G07④ 会在 start 阻塞时用写方法/Close 去拿同一把锁 → 死锁。
ReportBarrier func(phase string)
// ReloadBarrier：G15/G07③ 的 gated reload。在 `h.reloader.Reload()` 调用的**前后**各调一次
// （phase="before"/"after"），让测试能稳定停在 maintenance 态。生产为 nil。
ReloadBarrier func(phase string)
// JobShutdownBarrier：G07⑦ 的 jobs grace 用例。在 `jobs.ShutdownAndWait(jobCtx)` 的调用前后
// 各调一次（phase=before/after），让测试能固定"仍在等待"与"已退出"两相位。生产为 nil。
JobShutdownBarrier func(phase string)
```

**P1 必须落地、不允许施工者自行发明的类型**（其余细节可按 Go 习惯命名）：

| 名字 | 出处 / 形式 |
|---|---|
| `Spec` | 上表 18 + 3 可选 + **6** 测试字段（`QueueBarrier`/`EmitBarrier`/`ShellFinishBarrier`/`ReportBarrier`/`ReloadBarrier`/`JobShutdownBarrier`；`QueueBarrierPhase` 是配套的**类型**），字段名与 `cmd/pigo/main.go` 一一对应 |
| `New(spec Spec, p Prompter) (Host, error)` | 返回**接口值**（`Host` 是接口，`*agentHost` 是唯一实现）；失败返回 `nil, err` |
| `Host` | §4.3 的**完整**方法集（含 `Skills()`、`AttachTool`）。**`AttachTool` 的方法骨架必须在 P1 就落**，否则 `*agentHost` 不满足 `Host`、P1 的 `go build ./...` 直接红：`func (h *agentHost) AttachTool(string) (ToolAttachment, error) { return ToolAttachment{}, ErrNoSuchCall }`（P1 阶段 `attachments` 永远空，所以 `ErrNoSuchCall` 就是正确语义；broker 在 P7 换掉这个函数体） |
| `Event` 及 12 + 3 个具体帧 | §4.1 |
| `Snapshot`/`SessionInfo`/`ModelInfo`/`UsageInfo`/`ToolInfo`/`SkillRef`/`SkillInfo`/`SkillParam`/`ServerStatus`/`TrustInfo`/`GateSnapshot`/`ReloadState`（`Pending` 是 `Snapshot` 的 **`*ModelInfo` 字段**，不是独立类型） | §6 |
| `*Result`（`SessionResult`/`CompactResult`/`RebuildResult`/`ReloadResult`/`SetResult`/`FetchResult`/`ShellResult`）与 `Outcome` | §6 |
| `SubmitRequest`/`SubmitResult`/`SubmitState`/`QueuedPrompt`/`SessionSummary`/`ModelChoice` | §4.4 / §6 |
| `activeRun`/`activeShell`/`activeMaint`/`maintKind`/`runPhase` | §4.3 |
| 哨兵 `ErrBusy`/`ErrClosed`/`ErrCloseTimeout`/`ErrNotACommand`/`ErrUnsupported`/`ErrAttached`/`ErrNoSuchCall`（agenthost）与 **`ErrDetached`（`agentcore` 权威定义，agenthost 处同值别名）** | §6 |
| `SessionView`、`Operation`（`OpIdle`/`OpPrompt`/`OpAutoCompact`/`OpCompactAttempt`/`OpAttemptsBetween`/`OpReload`/`OpAutoReload`/`OpRebuild`/`OpMCP`/`OpFetch`/`OpNewResume`，见 §6）、`CompactionInfo`、`BudgetInfo`、`SkillInfo`、`SkillSelection`、`ComposedPrompt`、`SubAgentSnapshot`、`CommandInfo` | §6 |
| `Prompter`、`AskMsg` | §4.5 |
| `ToolView`、`ToolInput`、`ToolSession`、`ToolSessionHolder` + `NewToolSessionHolder`/`Claimed`/`WithToolSession`/`ToolSessionFromContext`（**agentcore 侧**）、`ToolViewFrame`、`ToolAttachment`、**`ToolCallAttachment`**（**接口已在 P1 由 `agentcore/toolsession.go` 定义；唯一实现在 P7**）、哨兵 `ErrAttached`/`ErrDetached`/`ErrNoSuchCall` | §4.9 / §6 |
| `runPhase`（`phasePrompt`/`phaseAutoCompact`） | §4.3 |
| `replOnly map[string]bool`、`nextQueueID uint64` | §4.3，包内私有 |
| `reportInputs`（`withReport` 的入参结构，字段与四个报告 / `SessionView` 在锁外读取的对象一一对应，**不是**发布输入面） | §4.7 |
| `binding`、`desired atomic.Pointer[turnConfig]` | §4.7：`binding` 的字段集合见 §4.7 的类型定义；`desired` 与 `applied` 同型（`applied atomic.Pointer[turnConfig]`）|
| `QueueBarrierPhase` + **六个** test-only 字段 | 本节 |

**`Spec.SessionStore`：用真实签名**

```go
// SessionStore 是 *session.Store 的窄接口，只为 G09 的失败注入与测试隔离。
// 生产值直接是 *session.Store（它已满足以下全部方法）。
type SessionStore interface {
	AppendBranch(header session.SessionHeader, parentLeafID string, msgs agentcore.MessageList) (string, error)
	AppendCompactedContext(header session.SessionHeader, leafID string, msgs agentcore.MessageList) (leaf string, appended bool, err error)
	Save(header session.SessionHeader, msgs agentcore.MessageList) error
	LoadEntries(id string) (session.SessionHeader, []session.Entry, error)
	LoadPath(id string) (session.SessionHeader, []session.Entry, error)
	Summaries(limit int) ([]session.SessionSummary, error)
	Exists(id string) bool
}
```

依据：`session.go:837`、`resume.go:98`、`session.go:421`、`session.go:561`、`resume.go:35`、
`session.go:700`、`session.go:409`。**不含** `Load`（返回 `MessageList` 而非 active-leaf 路径；
resume 必须走 `LoadPath`，见 `tui/session.go:189`），也不含 `SaveEntries`（未被 TUI 使用）。
`persist()` 的 Save fallback 之后要用 `LoadEntries` 重算游标（`cli/persist.go:76-83`）。

**P1 实施口径（定稿）**

- **`Host` 其余方法在 P1 全部是 panic 桩**：仅 `AttachTool` 返回 `ToolAttachment{}, ErrNoSuchCall`；`Events()` 返回
  在 `New` 中创建的 channel；其余 29 个方法 `panic("agenthost: <Method> not implemented before P3")`。
  `New` 只建骨架字段与通道（`events` cap 64、`txSignal` cap 1、`stopDrain`、`drained`、`drop`）并返回
  `(h, nil)`；不启动 dispatcher/drainer、不读盘。
- **`sequencer.go` 按 §4.7 实现 `publishLocked` 与 `compactQueueUpdates`**（含 `default: panic` 与值类型断言
  写回 `Rev`）；P1 的"sequencer 值拷贝"测试即断言该语义。
- **`translate.go` 只放翻译表注释**，不定义任何函数签名；翻译函数与实现归 P3。
- **`reportInputs` 在 P1 先落空结构体占位**（注释写明字段与四个报告 / `SessionView` 锁外读取面一一对应），P3 填充字段。
- **`Reloader` 接口与 `NewRunReloader`**（包装 `*run.Reloader`）在 P1 落地；两个方法都判 `nil`，`Reload()` 的
  四条失败路径都 `return nil, err`。
- **`clone.go` 的内置 `Details` 类型**含 `map[string]any`/`[]any`/`[]agenttool.TodoItem`（允许 `agenthost` import
  `internal/agenttool`）；无法识别的第三方类型原样返回并标 `DetailsShared`。
- **`turnConfig` 与 `applied`**：`turnConfig` 按 §4.7 定义；`applied` 是 `atomic.Pointer[turnConfig]`，
  `ResponseMeta` 位于 `Plan.ResponseMeta`（每次 `buildConfig` 值拷贝后置 nil 并新建 run-local——P3 实现）。
  P1 的"turnConfig 发布"测试验证 `applied.Store`/`Load` 同一指针与两次 `NewResponseMeta()` 指针独立。
- **`SkillParam.Syntax()` 直接调 `runtime.SkillParam{...}.Syntax()`**（同一实现，避免格式漂移）。

**验收**

```bash
go build ./... && go vet ./...
go test ./internal/agenthost/   # sealed 断言 + clone + turnConfig 发布 + sequencer 值拷贝 + 错误码
```

### P2 Prompter 接线（小步，**只接 prompter**）

P2 是真正的"小步"：**旧 `newRunSession` + 旧 pump 原样保留**，只把 asker 换成接口，不动
`Options`/`Run` 签名与 `agenthost.New`（31 个测试文件调用 `NewModel`、35 个用 `Options{...}` 字面量；
执行搬迁要到 P3 才发生）。

**改动**

| 文件 | 改动 |
|---|---|
| `internal/cli/tui/prompter.go`（新） | `channelPrompter{ch}`，保留 `askViaChannel` 全部逻辑（发送 + 等 reply + ctx 取消） |
| `internal/cli/tui/bridge.go` | `pump` 的 `WithAskUser(ctx, askViaChannel(ch))`（`bridge.go:165-170`）改为 `WithAskUser(ctx, p.Ask)`，`p` 由调用方传入 |
| `internal/cli/tui/session.go` | **不改**：`channelPrompter` 在 `bridge.startRun` 内创建（`ch` 在那里），`session.go` 的调用点保持原样；**`Options`、`Run` 签名、`NewModel` 一律不动** |
| `internal/cli/tui/bridge.go`（另一半） | `startRun` 在 `ch := newEventChan()`（`bridge.go:167`）之后建 `p := newChannelPrompter(ch)`，再传给 `pump` |

- 不做"run 结束清空"；不关闭 `askCh`（P2 阶段它仍是 per-run 的 `ch`（`chan tea.Msg`），消息是既有的 `questionAskedMsg`；`AskMsg` 与 `chan agenthost.AskMsg` 从 P3 起才落地，见 P3 再改成长期 `askCh`）。
- 新增 `question` 工具 → fake Prompter 端到端测试（走**现有** pump 路径，不依赖 P3）。

**验收**

```bash
go build ./... && go vet ./...          # Options/Run 未变，整仓与测试包都应可构建
go test ./internal/cli/tui/ -run '^TestAsk'
go test ./internal/cli/tui/ -list '^TestAskViaPrompterTool$' | grep -qx '^TestAskViaPrompterTool$' \
  || { echo "missing TestAskViaPrompterTool"; exit 1; }
# G06 没有 TestG06_ 单测：它的产物就是 15 条 TestAskPanel* + TestAskViaChannelRoundTrip
test "$(go test ./internal/cli/tui/ -list '^TestAskPanel' | grep -c '^TestAskPanel')" -eq 15 \
  || { echo "G06 ask panel tests changed"; exit 1; }
go test ./internal/cli/tui/ -list '^TestAskViaChannelRoundTrip$' | grep -qx '^TestAskViaChannelRoundTrip$' \
  || { echo "missing TestAskViaChannelRoundTrip"; exit 1; }
```

### P3 搬迁（**单次提交**，内部 8 步）

**执行顺序（唯一权威）**——3b 必须拆成两半，否则 3a0 切入口时 `Events()` 还没落地：

| # | 步 | 内容 | 完成标志 |
|---|---|---|---|
| 1 | **3a** 状态与装配（含四个报告 `StatusReport`/`SessionReport`/`MemoryReport`/`PerfReport`、`ListSkills`、`SubAgentsSnapshot`） | 状态、`buildConfig`、**slash 注册表装配**、`Commands()` 的 DTO 投影（含 `TierLabel`/`SourceLabel`）、`commandLive` 临时对象工厂 | host 能独立建链并回答 `Commands()`，UI 仍走旧路径 |
| 2 | **3b-i** host 执行与事件 | `pump`/`DrainStream`/翻译表/`Events()`/sequencer 在 host 内落地 | host 可产出事件，尚无订阅者 |
| 3 | **3a0** 入口切换（**含 `Submit`/`NewSession`/`Resume`/`Close`/`ResumeHint*` 的骨架**——否则删 `Model.session` 后编不过；3d 补门禁/队列/关停/并发）**+ `ComposePrompt` 的 host 实现（`Submit` 的唯一构造顺序依赖它，不能等 P4）+ 两批"为了编译必须提前"的读侧**：`ListModels`/`SetModel` 与**全部** `m.live` 读点（picker/statuspanel/contextmeter/`thinkingLabel`/fallback/`/perf`/statuspanel 的 nil 守卫）、`Host.Skills() []*runtime.Skill`（供 `availableSkills()` 原样返回，技能换型仍留 P4） | `Run(ui, spec)`、`Options` 瘦身、`NewModel(ui, h, history, askCh)`（**第三个**参数 `history agentcore.MessageList`，供启动 resume 的首屏 replay；`Init` **只武装 `waitAsk`**）、`h.Commands()` 接入、`resumeHint`/`resumeHintFrozen`（§4.6 判据）。**`Close` 骨架 = 置 `closing` + `run.cancel`/`maint.cancel`，不 `close(events)`、不调 `ShutdownAndWait`**（关停七步属 3d、seam 属 3f） | 整仓可构建（仅在提交前校验） |
| 4 | **3b-ii** UI 事件接线（`ToolUpdate` 已从事件面删除，工具进度改走 §4.9 的附件通道；本步不接任何工具帧） | `Model` 改 `waitHostEvent`（替换 `model.go:2124-2132` 的 per-run `runCh`） | **整仓从此持续可构建**（提交前校验） |
| 5 | **3c** 持久化 | 4 个调用点 + `Done.SaveWarning` | |
| 6 | **3f** runtime seam | `ShutdownAndWait`（**必须先于 3d**：3d 的 `Close` 第 6 步要用它） | |
| 7 | **3d** 队列·门禁·关停·并发 | §4.4 / §4.6 / §4.7 | |
| 8 | **3e** 命令展示收尾 | `/help` 用 `visibleCommands()`；`/new` `/resume` `/reload` 刷新缓存 | |

- 第 1 步必须先做：3a0 删掉 `Options` 的 harness 字段后，`newSlashRegistry(opts, live)`
  （`slash.go:44-72`，调用点 `model.go:280`、`session.go:270`、`reload.go:124`）就编不过。
- 第 2 步必须早于第 3 步：3a0 的 `NewModel` 需要 `Events()` 已存在（虽然 3a0 只武装 `waitAsk`，
  `waitHostEvent` 全部归 3b-ii）。
- 第 3 步时 UI 仍用旧 `runCh`——但它的数据源（`session.go` 的 `buildConfig`）已在第 1 步搬走，
  所以旧路径只是薄壳，能编过。
- P3 是**单次提交**：第 3、4 步的完成标志只在提交时校验，中间步不要求各自可构建。
- **3a0 必须顺带做完的读侧**（否则 P3 自己编不过/测试不绿，属反向依赖）：
  ①`live` 构造被删后**所有** `m.live` 读点必须有替代，因此 `ListModels`/`SetModel` 与下列
  读点**全部**进 3a0（不是只 picker/statuspanel 四处）：`modelpicker.go:292,297,303,318,321-323`、
  `statuspanel.go:124-127,156（nil 守卫）,159,173,424-425,517-541`、
  `contextmeter.go:237-244,273-276`、`model.go:1980-1981`（`thinkingLabel`）、
  `model.go:1846-1849`（fallback）、`model.go:1721,1722,1724`（`/perf` 的
  `m.live.CompactionDetail()`/`ContextWindow` 解引用，改走 `PerfReport`）；
  ②**同时删掉 UI 侧的会话绑定**：`Model.withSession`（`model.go:300-310`）与它设的三条字段
  `m.queue = &s.queue`、`startRunFn = s.startRun`、`interruptFn = s.interrupt`（`model.go:307-309`、
  `resume.go:294-297` 同样的调用点）。替代：`Submit` 走 `h.Submit`、Esc/Ctrl+C 走 `h.Cancel()`
  （`interruptFn` 的两个生产调用点 `ask.go:434`、`compactstate.go:229` 一并改调 `h.Cancel()`）。
  **不删这三条，第 3/4 步的 `go build ./...` 会报 `undefined: runSession`**（`runSession` 已整体搬走）。
  ③`availableSkills()` 仍返回 `[]*runtime.Skill`（下游 `skillmcp.go:63,78,186`、
  `skillargs.go:51,56`、`composeWithSkills:694-723`、`model.go:803` 要 `Frontmatter/ExpandArgs`），
  3a0 通过 `Host.Skills() []*runtime.Skill` 维持原签名，**类型换型仍留 P4**。
  ④`TestNoLiveFieldAccess` 因此也归 3a0（P4 只是复核，不再新增读点）。
- 3a0 的 `Close` 骨架**只做**：`closing = true`（锁内）→ `run.cancel`/`maint.cancel` → 返回。
  **不要**在骨架里 `close(events)`：`events` 的关闭必须走完整七步（§4.6 第 1b/4/5 步，
  即 `closed`+`close(drop)` → `sendWG.Wait` → `close(events)`），那部分是 3d；骨架提前关会让
  3b-ii 的 UI 立刻收到流结束。

**3a 的 MCP 链路下沉**（不补则 P6 的 `mcp` deny 与 `TestNoSessionFieldAccess` 必挂——
实测 tui 里仍有 7 处 `m.session.mcp`）

`toggleMCPCmd`（`skillmcp.go:803` 的 `prompts.SetMCPActive`）、`runMCPCommand`（`:825` 的
`prompts.ApplyMCPCommand`）、`mcpStatuses()`（`:512` 的 `[]mcp.ServerStatus`）以及
`:513,516,767,788,801,812,822` 对 `m.session.mcp` 的直接引用，全部改走 `h.SetMCP(ctx, …)` + `Snapshot.MCP`；
**6 处 `mcp.ServerStatus` 的换型归 P3**（`skillmcp.go:286,296,320,398,400,512`）——`mcpStatuses()`（`:512`）改走 `Snapshot.MCP` 后，picker 的 286/296/320/398/400 必须同批换型，否则 P3 编不过。P6 的步骤③只剩 `toolcard.go` 的 `ToolNamePrefix`。

**3a0 入口切换与 `Options` 瘦身**（必须在第 3 步的位置做，即 3a 与 3b-i 之后、3b-ii 之前）

| 文件 | 改动 |
|---|---|
| `internal/cli/tui/options.go` | `Options` 只留 Version / InitialInput；18 个 harness 字段移入 `agenthost.Spec` |
| `internal/cli/tui/run.go` | `Run(ui Options, spec agenthost.Spec)`；建长期 `askCh`；`agenthost.New(spec, prompter)`；`.withDiag(collector)` + `defer diag.Install(nil)`（先 `diag.Install(collector)` 再 defer 恢复）；`New` 失败时 drain collector 到 stderr；显式 `Close` + hint 顺序 |
| `cmd/pigo/main.go` | 按 §8 P1 的 18+2 拆分传参 |
| `internal/cli/tui/model.go` | `NewModel(ui, h, history, askCh)`（`history == nil` 表示非 resume）；`Init` **本步只武装 `waitAsk`**（`waitHostEvent` 归 3b-ii，避免与旧 `runCh` 双读）；`model.go:1983` 的 `m.opts.ThinkingLevel` 改读 `Snapshot.Model.Thinking`。prompter 由 `Run` **作为参数**传进执行接线（P2 已建立的接口路径），**不新增 `Host.Prompter()`** |
| `internal/cli/tui/slash.go` | 补全与菜单改读 `commands []CommandInfo` 缓存（由 `h.Commands()` 填充）；**执行路径改调 `h.Invoke`**，`Model.slash` 字段在本步删除 |
| `internal/cli/tui/model.go:280` | `slash: newSlashRegistry(opts, live)` → `commands: h.Commands()`（`slash` 字段同时删除） |
| `internal/cli/tui/model.go:262-271,270,284` | `live := &cli.LiveConfig{…}`、`live.RefreshCompaction()`、`live: live` 一并删除（`Options` 瘦身后编不过；留着会让 `m.live` 非 nil 而掩盖后续解引用） |
| `internal/cli/tui/model.go:314` / `:795` / `resume.go:298` | 三处 `m.live = …` 赋值**删除**（字段在 P4 删） |
| picker 的 `[]session.SessionSummary` | **3a0 一并换成 `[]agenthost.SessionSummary`**（`resume.go:32,38`、`model.go` 的 picker 字段与 `applySessionList`）——否则 `TestNoSessionFieldAccess` 在 3a0 建立时就命中 `session.` 限定符 |
| `internal/cli/tui/run.go` 的**启动 resume** | `--resume`/`Spec.ResumeID` 时，`Run` 在 `NewModel` 之前调 `h.SessionView()`，把 `View.History` 作为 `NewModel` 的**第三个**参数 `history` 传入（首屏 replay），并用 `cli.UserInputs(View.History)` 播种输入历史。**与 `/resume` 共用同一段 replay 代码**。 |
| `internal/cli/tui/new.go` / `resume.go` 的**会话切换** | **必须整段移植**（不是只调 Host）：`/new` 与 `/resume`（含 picker/带参）成功后要 ①`h.NewSession`/`h.Resume` 拿 `SessionResult.View`；②清 transcript、tool cards、sub-agent rows；③按 `View.History` replay；④用 `cli.UserInputs(View.History)` 播种输入历史；⑤`PreviousSaveErr` 非 nil 时显示 "Session save failed:"。对应 UI 测试见 G14 的 UI 半 |
| 其余 `m.session.*` 调用点 | **3a0 一次改完**（含 `/memory` `model.go:1684`（直接调 `h.MemoryReport()`，不要在 P3 用 `Snapshot` 拼）、`/status` `:1705`、`/perf` `:1718-1727`、`/session` `:1746`、`new.go:26-41,52,65` 的 `sessionOptions()`、`resume.go:251,294`）：`compactCmd`（`model.go:1776,1786`）、`rebuildCmd`（`:1798,1807`）、`reloadCmd`/`configChanged`（`:1817,1826,1955,1961`）、`compactstate.go:244,255`、`contextmeter.go:237-244`、`m.session.skills`（`model.go:803`、`skillmcp.go:504-505`）、`m.session.jobs`（`subagent_jobs.go:16,21`）→ `h.Compact/Rebuild/Reload`、`Snapshot`、`h.ListSkills`、`SubAgentsSnapshot`。**`Model.session` 字段与 `TestNoSessionFieldAccess` 一并前移到 P3**——否则 P3 单次提交编不过 |
| `internal/cli/tui/model.go:1684` / `:1718,1727` | `memstatus.RunMemory(..., m.live.CompactionDetail())` 与 `/perf` 的无条件解引用改读 `Snapshot`——否则 P3 删掉 `live` 构造后这两个命令会 panic（`go test -race ./...` 测不到，没有测试走这两个分支） |
| `internal/cli/tui/model.go:315` / `:796` / `resume.go:299` | 三处 `m.slash = …` 赋值删除，改为刷新 `m.commands = h.Commands()` |
| `internal/cli/tui/model.go:2348` | `m.menu.refresh(..., m.slash)` → `m.menu.refresh(..., m.commands)` |
| `internal/cli/tui/model.go:1853` / `skillmcp.go:850` | `outcome.Kind == runtime.SlashAction` → `Outcome.Action` |
| 测试 | 31 个调用 `NewModel` / 35 个用 `Options{...}` 的文件按 §9 的 **B 清单**迁移（机械替换为 `NewModel(Options{Version:...}, h, nil, askCh)`（第三个参数是首屏 history，测试传 nil） 与 `Spec` 字段）；**A 清单的 22 个文件也必须在 P3 完成**——`newRunSession*` 有 10 文件 19 处调用，`3a` 把它移进 `agenthost` 后测试包就编不过 |

`Options` 瘦身的真实影响面（实测，不是估计）：非测试代码在 `banner.go:63-66`、`statusbar.go:97-99`、
`session.go:172-315`、`new.go:30-41`、`resume.go:250`、`slash.go:45-72`、`skillmcp.go:507` 读这些字段——
**它们此时都已随 3a/3b 搬进 host，改读 `Snapshot`/`Spec`**。
注意 `skills` 的**类型**还没换：`availableSkills()` 与 `m.session.skills` 在 3a0 仍走
`Host.Skills() []*runtime.Skill`（保原签名），`[]SkillRef` 的换型在 **P4**——所以此刻**不要**
把它们改成 `h.ListSkills()`（那是 `[]SkillRef`）。

**3a 状态与装配**（字段归属见 §5）：

| 真实位置 | 内容 |
|---|---|
| `session.go` | `newRunSessionWithStore` / `buildConfig` / 游标 / `persist` / `compact` / `rebuild` / `syncMCPTools`（`501-638`、`331-383`） |
| `slash.go` | `newSlashRegistry` / `newSlashRegistryFor`（`44-72`）。它读 `live`（`BuildSlashRegistry(live, …)`）与 `Options` 的 **8** 个字段（`ProviderName`/`APIKey`/`Skills`/`Plugins`/`MCP`/`ConfigPrompts`/`CliPrompts`/`NoPromptTemplates`）+ `Tools`（`/jobs`、`/sh` 的数据源）。搬进 host 后：8 个字段取自 `Spec`；**`Tools` 这一项整个消失**——`BuildSlashRegistry` 没有 Tools 形参 （`registry.go:95`），`opts.Tools` 在 `slash.go` 里只喂 `:69` `/jobs` 与 `:72` `/sh`， 而那两条命令的实例改由 §8 P3 的「四条后装命令的取值口径」表给出（装配期按新 binding 重取， **不在 `Invoke` 里读 `h.toolsSnapshot`**——那既不持锁也会拿到与 bash 工具不同的实例）。 |

**`live` 不能直接换成 `applied turnConfig`**：`BuildSlashRegistry` 的形参是
`*cli.LiveConfig`（`registry.go:95-98`），而命令闭包**直接修改它**——`/model` 写
`live.Model/Provider/...`（`registry.go:264-269`）、`/think` 写 `live.ThinkingLevel`（`:414`）、
`/models fetch` 写 `live.FetchedModels/FetchedAt`（`:231-232`）。`applied` 是不可变快照，接不进去。

因此 host 额外维护一个**命令投影层**：

`commandLive` **不是 host 的长期字段**——那会变成一个无锁共享可变对象，而运行中 `/model` 与
run goroutine 的 `buildConfig` 会并发（`LiveConfig` 自述 "carries no lock"，`cli/liveconfig.go:6-8`）。
它必须是**单次命令执行域内的临时值**：

```go
// 每次执行命令时创建，命令返回后即丢弃；不跨命令、不跨 goroutine 共享。
func (h *agentHost) makeCommandLive() (live, baseline *cli.LiveConfig)   // 见下方 delta 说明
```

流程：

1. **在 `stateMu` 内**从 `desired` 深拷贝出一个新 `*cli.LiveConfig`（含 `FetchedModels` 切片），释放锁。
2. 只在**当前命令 goroutine** 内使用它（`Invoke` 的调用栈），闭包可以随意读写。
3. 命令返回后，**只提交本命令实际改过的字段**（delta）。全量写回即使拆成 8 次赋值，仍会拿副本里
   的旧值覆盖并发命令的更新（`/model` 与 `/think` 并发时必然丢一个）。提交时**重新加载最新 `desired`**：

```go
// makeCommandLive 返回**两份**：可写的 live，以及同一起点的只读 baseline。
// baseline 必须在这里就捕获（含 Fetched 切片的深拷贝）——提交时再读 desired 当基线是错的：
// 那会把并发命令已提交的字段识别成"自己的反向 delta"，正是要避免的丢更新。
func (h *agentHost) makeCommandLive() (live, baseline *cli.LiveConfig)

// commitCommandDeltaFrom 比较 live 与 baseline，只把**真正变化**的字段合并进最新 desired。
// 这是**唯一**的提交入口（`Invoke` 用 `defer` 调它）。不再有"闭包显式报告改了哪组"的第二条路：
// 两条路的口径不同（显式报告 vs diff），正是 `/model` 与 `/think` 并发丢更新的复发点。
func (h *agentHost) commitCommandDeltaFrom(live, baseline *cli.LiveConfig)
```

diff 只认真正变化的字段；只读查询、校验失败、fetch 失败都产生空 delta。
4. **`commandLive.Compaction` / `commandLive.ContextWindow` 一律不写回**：闭包里的 `RefreshCompaction`
   只是为了命令内部自洽；`desired.Plan` 必须由统一的 `buildConfig` 用
   `WithContextWindow(spec.ContextWindow)` 重算，否则会把缺 Option 的 Plan 带进 desired。
5. `applied` 永远不被命令触碰（`desired` 才是命令的写入目标）。装载点两处：装配完成
   （`New` `/new` `/resume` `/reload` 各一次）与 **pump 在每次 run 的 `startRun` 之前**把
   `buildConfig` 的结果 store 到 `applied`（`atomic.Pointer`，不持 `stateMu`），紧随的
   `publishSnapshotLocked` 才反映到 `Snapshot.Model`；imagecap 探针读的也是它。
   **不是每 turn**——理由见 §4.7「为什么不是每 turn 重建」。

`ListModels`、model picker 等读路径**不读 `commandLive`**——它们读 `desired`（§4.7 "catalog 一律读 desired"）。

被拆掉的文件与去向：

| 原文件 | 去向 |
|---|---|
| `session.go:159` | `headless.SessionStore()` 的用法随之迁走 |
| `tui/host.go` | **整个文件删除**：`runSession` 与 `cli.Host` 适配（`var _ cli.Host = (*runSession)(nil)`，`:29`）整体并入 `agenthost`；`renderSession`（`:61-92`）同迁。不删的话 P4 的 `TestNoLiveFieldAccess` 会命中 `host.go:79-80`，P6 的 `session/hooks/trust/plugin/runtime/cli/run` 六条 deny 也永远归不了零 |
| `compactstate.go` | sticky 门禁（迁为 `gate`） |
| `reload.go` | `applyReload`（含 imagecap 重接）；**删 `:139` 的 `var _ = (*runtime.Skill)(nil)`**（它只是保 import 的占位，搬走 `applyReload` 后必须一并删，否则 P6 的 `runtime` deny 归不了零）；**`reload.go` 只保留 tea 侧**：host 提供阻塞的 `Reload(ctx) (ReloadResult, error)`；`reloadDoneMsg`/`reloadCmd` 留在 tui（载荷换成 `agenthost.ReloadResult`，可重命名为 `waitReload`）。**`agenthost` 不得 import bubbletea** |

**3b 执行与事件**：pump + `DrainStream` + `perf.RunEnd` → `turn.go`；翻译表 → `translate.go`；
`Events()`/sequencer 按 §4.1/§4.7；UI 改为 `waitHostEvent`（替换 `model.go:2124-2132` 的 per-run `runCh`）。

**3c 持久化**

| 时机 | 现状 | 之后 |
|---|---|---|
| run 结束 | `model.go:966` | `Done` 之前；失败 → `Done.SaveWarning` |
| 手动 compact | `model.go:888` | **仅 `Applied`** 时；失败 → `SaveWarning` |
| `/new` | `new.go:62` | 返回前；失败 → `PreviousSaveErr`（切换仍发生） |
| `/resume` | `resume.go:248` | 同上 |
| `resume.go:40,190,219`（`store.Summaries`、`loadSessionsCmd(*session.Store)`）、`:225`（`cli.ResolveSessionArg`）、picker 结构里的 `[]session.SessionSummary` | 全部改走 `h.ListSessions` / `SessionSummary` DTO，UI 不再碰 `*session.Store` | `loadSessionsCmd` → `h.ListSessions(ctx, limit)`；`ResolveSessionArg` 抽纯值版（或 TUI 本地实现）；picker 改 `[]agenthost.SessionSummary`。先换签名再删 import |

**`/rebuild` 不立即落盘**（`model.go:899-922` 现状无 persist），保持。
**自动 compact 的 `compacted=true`** 现由 UI 在事件分支设（`model.go:772`），迁到翻译层：
只在成功 `CompactionEvent` 设置。

**3d 队列 · 门禁 · reload 状态 · 关停 · 并发**：§4.4/§4.6/§4.7 落地；**§4.3 的 `Invoke` 门禁也在这里**：
`h.reporting > 0 && commandWrites(line)` → `ErrBusy`（`invokeGate` 最后一条 case）、`compactingAllows(line, attemptInFlight)`、
`closing` → `ErrClosed`，并把 `slashNeedsIdleContext`（`model.go:1581-1591`）的语义搬进 host。
**`m.queue = &s.queue` 的删除已前移到 3a0**（与 `withSession` 一起删，否则 `runSession` 搬走后
第 3 步就编不过——见 3a0 的第②条）；本步只管 host 侧的队列语义。
`Commands()` 的 Model 缓存已在 3a0 接入，本步不重复接线。

**3e 命令展示收尾（只迁展示侧）**

`Commands()` 缓存与其消费者已在 3a0 接入；本步让 `/help` 改走 `visibleCommands(commands)`，
并补 `/new` `/resume` `/reload` 后的缓存刷新。

**本步的 `visibleCommands` 是恒等版**（`return commands`）——P3 的可见命令必须保持全量，
否则会提前改变命令面、破坏 §8 P3 的"可见命令仍全量"基线（`TestVisibleCommands_P3Identity`）。P5 才把它替换成"过滤 + 追加
`rebuild`/`memory`"的最终版。

基线测试固定名 **`TestVisibleCommands_P3Identity`**（`internal/cli/tui`），断言
`visibleCommands(h.Commands())` 返回全量且顺序不变；进 P3 的存在性守卫，P5 时随恒等版删除。

**执行侧在 3a0 就切到 `h.Invoke`**。不设过渡访问器 `SlashRegistryForUI()`：注册表闭包**永久捕获**
构造时传入的 `live`（`registry.go:381-427`），UI 直接 `ResolveOutcome` 就绕过了 `Host.Invoke` 与
`commitCommandDeltaFrom`，过渡期里 `/model` `/think` 的更新根本进不了 `desired`。

正确做法：3a0 把两处 fallback（`model.go:1832-1836`、`skillmcp.go:831-838`）改为
`h.Invoke(ctx, line)`，`m.slash` 字段随之**在这一步删除**（`model.go:315,796`、`resume.go:299`）。

`Host.Invoke` 的内部实现（3a 落地）。**模板/插件命令的"元数据"必须缓存，执行闭包不缓存**：
`BuildSlashRegistry`（`registry.go:95-155`）每次都会扫全局/settings/CLI/project 模板并解析文件，
把它放进每条命令的执行路径既浪费 I/O，又会让执行面与 `/help`/补全出现"不同代际"的偏差。
缓存的是**扫盘结果**（名字/来源/描述/层级/顺序，即 `CommandInfo`），**不是** `func` 闭包——
见下文 `commandCatalog` 的定义。做法：

- 装配时（及 `/new` `/resume` `reload` 后）**加载一次**模板/插件命令，存为不可变的
  `commandCatalog`；`Commands()` 与补全都消费它。
- 每次 `Invoke` 只**重建内存注册表**：内建闭包绑定本次 `live`，**模板/插件条目由 host 用
  `h.plugins` 与模板目录重新注册**（`BuildSlashRegistry` 的 `opts` 参数；`commandCatalog` 只是
  **元数据**（名字/来源/描述/顺序），不含可执行闭包——从 catalog"复制"执行器会丢掉插件 RPC）。
**目录在装配完成之后、锁外构建，临界区内只安装**（下表）；**不是**在 `stateMu` 里构建——
`BuildSlashRegistry` 是 I/O（见下文"为什么把构建放在锁外"）。也**不**前移到 `Reload()` 之前：
`cli/run/run.go:267-270` 明确在 reload 时复用 `state.Plugins`（注释"Plugins are processes: restarting
them on a reload would drop their in-memory state"），`tool_state.go:56` 也把它带进
`ToolStateFromEnv`，所以 `reload.go:220-222` 的 `env.Plugins != next.Plugins` 恒假、`Close()`
从不执行；真正被替换关闭的只有 MCP（`reload.go:212-216`）和"新配置关掉 memory"时的 `Memory`，
而这两者**都不是命令源**（`/mcp` 是内建命令，实现走 `h.SetMCP`；技能命令按名字引用）。因此目录里
没有会失效的闭包引用，装配成功之后再构建即可。

| 时机 | 行为 |
|---|---|
| 所有场景（`New`、`/new`、`/resume`、`reload`） | 装配成功后，**先在锁外**用新 binding 的 `skills` + host 的 `plugins` + `desired` 合成的 `*cli.LiveConfig`（§5 的 `Live()` 适配层）调一次 `BuildSlashRegistry`，**再补注册四条后装命令**（见下），一起冻结成**纯值** `commandCatalog`；随后在切绑定 + 发布快照的**同一个 `stateMu` 临界区**内**只做指针安装与发布**（`buildConfig()` 已在锁外跑完） |

**为什么把构建放在锁外**：`BuildSlashRegistry`（`registry.go:95-155`）会扫
`~/.pigo/{commands,prompts}`、settings/CLI 的 prompt 路径、project 目录并解析文件，是实打实的 I/O。
在 `stateMu` 里做它会让每帧 `Snapshot()`、`Submit`、报告入口全部阻塞（模板目录大的时候可达秒级），
并与 §4.7"不跨 I/O 持锁"直接冲突。

`commandCatalog` 因此必须是**纯值元数据**：`[]CommandInfo`（名字 / 来源 / 描述 / 层级 / 顺序），
**不含任何执行闭包**——`CommandInfo` 里没有 `func` 字段。执行时（`Invoke`）才用 `h.plugins`、
模板目录与内建表**重新注册**一个临时 `*runtime.SlashRegistry`，闭包绑定本次 `live`。
这样"锁外构建、锁内安装"才安全，且插件 RPC 不会因为缓存而失效。

**四条"后装命令"的条目必须在 catalog 里**（`/mcp` `/jobs` `/sh` `/trust`）：它们**不在**
`BuildSlashRegistry` 里（`registry.go:95-156` 只做 live/plugin/skill/template），现状是后装的
（`tui/slash.go:65` `RegisterMCPCommand`、`:69` `RegisterJobsCommand`、`:72` `RegisterShellCommand`、
`tui/session.go:285` `trust.RegisterCommand`；`prompts/jobs.go:10`、`prompts/shell.go:9` 的注释也这么说）。
**漏掉它们 = `/help` 与补全少四条**，而 `TestVisibleCommands` 只遍历 `Host.Commands()`，
差集里发现不了（假绿）。
所以：catalog 的构建要用 `newSlashRegistryFor` 的**同一套注册**把四条也产出元数据。
**只有 `/sh` 与带参 `/mcp` 的执行路径改走分派表**；`/jobs` `/trust` 与裸 `/mcp` 仍由临时注册表执行
（见下表）。"不进 catalog"指的是**实例**，不是**条目**。

**四条后装命令的取值口径**：

| 命令 | 走哪条路 | 依赖（都是**装配期按新 binding 取**的实例） |
|---|---|---|
| `/sh` | **host 分派表**（§4.3，`h.runShell`） | §5 的 `shell *sessionshell.Shell` = `run.ShellFromTools(b.tools)` |
| `/jobs` | **registry**（§4.3 明写"`/jobs` `/trust` 继续走 registry"） | **两个都要**：`bashJobs *agenttool.BashJobStore`（`run.BashJobStoreFromTools(b.tools)`）+ `subJobs *runtime.SubAgentJobs`（§5 的 `jobs`）。**`RegisterJobsCommand(reg, bashJobs, subJobs)`——实现搬进 `agenthost`**（`commands_jobs.go`），签名同现状（`jobs.go:28`） |
| `/mcp` | **带参走分派表**（`/mcp <rest>`）；**裸 `/mcp` 回落 registry** 列服务器 | §5 的 `mcp *mcp.Manager`；**`RegisterMCPCommand(reg, mgr)` 实现搬进 `agenthost`**（`commands_mcp.go`，签名同 `skillmcp.go:112`） |
| `/trust` | **registry** | trust manager **+ `cwd`**：`trust.RegisterCommand(reg, mgr *trust.Manager, cwd string)`（`interactive.go:146`），**在 `internal/trust`，`agenthost` 可直接调**；`cwd` 装配期注入 |


**依赖方向写死（只防一个环：`agenthost` ↔ `cli/prompts`）**：

- `agenthost` **不 import `cli/prompts`**。所以要搬进 `agenthost` 的**整支 slash 装配**远不止三个
  `Register*`——`BuildSlashRegistry`（`registry.go:95`）连同它依赖的 `PromptTemplateSources`、`LoadPromptPaths`、
  `RegisterPluginCommands`（`:172`）、`RegisterLiveCommands`（`:381`）、`RegisterSkillCommands`
  （`skillmcp.go:26`），以及 `RegisterJobsCommand` / `RegisterMCPCommand` / `RegisterShellCommand`，
  **全部搬进 `host`**（`agenthost/commands/*.go`，签名与现状一致）。`cli/prompts` 侧原样留一份给 REPL
  （§2 不删包），两份**各自演进**是接受的代价。
  **排期**：这一支属于 **3a 的 slash 装配**（`BuildSlashRegistry` 调用点），不是 P4。
  注意 `registry.go:381-397` 的 `/models fetch` 闭包**搬过去也照样不改**——host 里是复制品，
  TUI 侧根本走不到它（分派表先命中），REPL 继续用 `cli/prompts` 那份。
- `cli/prompts` 也**不 import `agenthost`**——`SkillListing` 的实现同样搬到 `agenthost`（P4）。
  **但 `SkillListing` 会撞名**：P3 搬过去的 `RegisterSkillCommands`（`skillmcp.go:26-48`）内部有两处
  `SkillListing(skills)`（`:34,43`），形参是 `[]*runtime.Skill`；P4 又要导出
  `SkillListing([]SkillRef)`。Go 没有重载 → 在 `agenthost` 里拆成两个函数：
  **私有 `skillListingRuntime([]*runtime.Skill) string`**（给 `RegisterSkillCommands` 用，P3 搬过去时顺手改名）
  + **导出 `SkillListing([]SkillRef) string`**（给 TUI 用，P4 加）。两份渲染逻辑相同，
  等 `RegisterSkillCommands` 彻底不再收 `[]*runtime.Skill` 时可以合并。
- **`trust` / `mcp` / `sessionshell` / `agenttool` 都允许 `agenthost` import**（它们是叶子，方向正确）：
  `trust.RegisterCommand`（`internal/trust`）**直接调即可**，不用搬。
  注意 §8 的 10/14 allow-deny 表约束的是 **`cli/tui` 的生产 imports**，不是 `agenthost` 的。

这样两个包之间没有边，P3 的"host 装四条命令"与 P4 的"`SkillListing` 收 `[]SkillRef`"就不会成环。

四条都是**装配期冻结的实例**，**不在每次 `Invoke` 重建**——`/jobs` `/trust` 每次 `Invoke` 重建的是
**临时注册表**，注入的仍是这几个冻结实例（`h.buildCommandRegistry(live)` 只换闭包绑定的 `live`）。
**不能读 `agentCtx.Tools`**——它是 run goroutine 私有的执行副本，而 `/sh` `/jobs` 在 prompt 期也允许调用，读它就是竞争。

**目录构建是逐条目容错的，永不整体失败**：一个坏模板、一个启动失败的插件，记 `diag.Diagf`
并跳过该条，不影响装配、不产生"要不要切换"的语义。**但要注意**：`BuildSlashRegistry`（`registry.go:95-155`）遇到坏模板是 `return reg, err`
（`LoadUserCommandsDir` 在 `slashcommand.go:441-466` 对任一 `.md` 读/解析失败就早退）。所以
**err 非 nil 时记 `diag.Diagf` 并继续用返回的部分 registry**（现状 `slash.go:57-66` 就是这么做的），
不中止装配、也不丢弃已加载的部分。因此：

- 不需要 `ReloadResult{Err}`，不需要"先在候选代加载"，也不需要"代际"概念来判断同代/跨代。
- 不会出现"binding 是新的、catalog 是旧的"——两者在同一次发布里。

`Commands()` 与补全**只读** `commandCatalog`（纯值，`/help` 的列表与顺序以它为准）；
`Invoke` 用同一份 catalog 做**名字/策略**判定（分派表与 `replOnly`），**执行**则由临时注册表完成
（内建闭包 + 从 `h.plugins` 重建的模板/插件条目）——所以两者的命令集合必然一致，但执行器不是缓存的。

```go
func (h *agentHost) Invoke(ctx context.Context, line string) (Outcome, error) {
	name, rest := splitSlash(line)   // 与 ResolveOutcome 同口径
	if name == "" { return Outcome{}, ErrNotACommand }   // ""/"/"/纯空白
	// 门禁在**一次**临界区里读完（3a 骨架 + 3d 落地）。**不租 reporting**（见 §4.3 的自锁说明）。
	release, err := h.invokeGate(line)
	if err != nil { return Outcome{}, err }
	defer release()                                // 空操作（将来接续必须调 maybeResumeLocked）
	// 分派表：/compact /reload /rebuild /memory /session /status /perf /sh /models /mcp…
	// 命中即走 host 方法，**不建 commandLive**；其余走 registry。
	if out, ok, err := h.dispatchCommand(ctx, name, rest); ok { return out, err }

	live, baseline := h.makeCommandLive()          // live = 可写副本；baseline = 同一起点的只读副本
	defer func() { h.commitCommandDeltaFrom(live, baseline) }()

	reg := h.buildCommandRegistry(live)            // 只重建内存注册表；模板/插件条目**本次重新注册**（扫盘结果来自 catalog，闭包本次新建）
	out, err := reg.ResolveOutcome(line)           // 注意：双返回值
	if err != nil || !out.Handled {
		return Outcome{}, ErrNotACommand           // 未知命令/非 slash 行统一映射
	}
	if out.Kind == runtime.SlashAction && replOnly[name] {
		return Outcome{}, ErrUnsupported           // 已注册但 TUI 不实现
	}
	return Outcome{
		Text:   out.Message,                       // SlashOutcome 的字段名是 Message，不是 Text
		Prompt: out.Prompt,
		Action: out.Kind == runtime.SlashAction,
	}, nil
}
```

依据：`ResolveOutcome(input string) (SlashOutcome, error)`（`slashcommand.go:380`），
`SlashOutcome{Handled, Kind, Prompt, Message}`（`:191-196`）。

这样每次 `Invoke` 的闭包写的是自己的 `live`，返回后立刻 delta 提交——P3–P4 的真实执行路径
与 P5 之后的路径**同一条**，不存在"过渡期绕过提交"的缺口。`Commands()` 是独立的只读投影。

**P3 阶段的可见命令仍是全量**（含 REPL-only 命令）：这与现状一致（`slash.go:117` 现在就是遍历全量
`reg.List()`），**不是回归**；过滤在 P5。加一条基线测试锁住"P3 仍全量"，防止有人提前过滤或忘了过滤。

**G20 的 golden 必须在本阶段抓取**：`renderSession`（`tui/host.go:61-92`）随 `host.go` 整文件删除，
P4 之后就抓不到了。P3 结束前从旧路径生成并提交
`internal/agenthost/testdata/g20/{status,session,memory,perf,perf-reset}.golden`（`cli/status`、
`renderSession`、`cli/memstatus.RunMemory`、`cli/perfcmd`），人工审核后入库。

**3f runtime 小改**：新增 `(*SubAgentJobs) ShutdownAndWait(ctx) error`
（`runtime/subagent_jobs.go:96` 现只 cancel）。**唯一** runtime 改动；REPL（`repl.go:241`）与 headless
（`headless.go:95`）继续只 cancel，不需要改。

**验收**（只含 P3 范围）

```bash
go build ./... && go vet ./... && go test -race ./...
# host 侧 golden（G02 是渲染 golden，不在本循环里）
go test -race ./internal/agenthost/ -run '^TestG(01|03|04|05|07|08|09|11|13|14|15_P3|23)_'
go test -race ./internal/cli/tui/ -run '^TestG14_SwapSession$'
go test ./internal/cli/tui/ -list '^TestG14_SwapSession$' | grep -qx '^TestG14_SwapSession$' \
  || { echo "missing TestG14_SwapSession"; exit 1; }
for id in 01 03 04 05 07 08 09 11 13 14 15_P3 23; do
  go test ./internal/agenthost/ -list "^TestG${id}_" | grep -q "^TestG${id}_" \
    || { echo "missing G${id}"; exit 1; }
done
# 渲染 golden：独立命令 + 独立存在性守卫（第 4 步之后 tui 测试包才可编译）
go test -race ./internal/cli/tui/ -run '^TestG02_'
go test ./internal/cli/tui/ -list '^TestG02_' | grep -q '^TestG02_' || { echo "missing G02"; exit 1; }
go test -race ./internal/cli/tui/ -run '^TestAskRearm$'        # G06 的 P3 段
go test ./internal/cli/tui/ -list '^TestAskRearm$' | grep -qx '^TestAskRearm$' \
  || { echo "missing TestAskRearm"; exit 1; }
# P3 可见命令基线（"仍全量"不变式）：可被整条删除而全绿，必须单独守卫
go test -race ./internal/cli/tui/ -run '^TestVisibleCommands_P3Identity$'
go test -race ./internal/cli/tui/ -run '^TestNoSessionFieldAccess$'
go test ./internal/cli/tui/ -list '^TestNoSessionFieldAccess$' | grep -qx '^TestNoSessionFieldAccess$' \
  || { echo "missing TestNoSessionFieldAccess"; exit 1; }
! grep -rnE 'm\.session\b' internal/cli/tui/*.go || { echo "m.session still referenced"; exit 1; }
for f in status session memory perf perf-reset; do
  test -s internal/agenthost/testdata/g20/$f.golden || { echo "missing g20/$f.golden"; exit 1; }
done
go test ./internal/cli/tui/ -list '^TestVisibleCommands_P3Identity$' | grep -qx '^TestVisibleCommands_P3Identity$' \
  || { echo "missing TestVisibleCommands_P3Identity"; exit 1; }
```

通过条件：**host 侧 G01、G03、G04、G05、G07、G08、G09、G11、G13、G14、G23** +
**tui 侧 G02**；G06 的 P2 段属 P2、`TestAskRearm` 属本阶段；`TestG15_P3_AutoReload` 在本阶段；G16/G17/G18(Picker)/G20 与 `TestG15_P4_OverridePending` 属 P4；G12、G18(Projection) 属 P5；G19 的 host 半属 P4、tui 半属 P5。另加手工冒烟 7 条。
其中 **G07（关停）在本阶段执行**——`Close` 在 3d 落地，不能留到后面。
UI 自 P3 起不再读 `m.session`。

**手工冒烟**：①跨压缩长会话；②`Esc` 中断只落已产生部分；③`/new` 旧 tail 先落盘；
④`/compact` 中断后 `/compact` retry；⑤后台 sub-agent 跨 run 报告与退休；⑥提问面板在 run 中作答；
⑦运行中连续输入两条（一条 steering、一条 `Done` 后接续）。

### P4 读侧收窄

**本阶段两件事**：①读侧换型（字段与 `m.session.*` 的搬迁已在 3a0 到位；**技能换型是本阶段才做的**——
3a0 只把数据源从 `m.session.skills` 换成 `Host.Skills() []*runtime.Skill`，类型仍是
`[]*runtime.Skill`，这里才换成 `[]SkillRef` + `h.ListSkills()`；
`TestNoLiveFieldAccess` 的读点替换已在 3a0 到位）；把 `availableSkills()` 的 `[]*runtime.Skill`
换成 `[]SkillRef` +
`h.SkillDetail()`，**并在同一批**：
- **四处** `prompts.FindSkill`（`skillargs.go:56`、`skillmcp.go:570`、`skillmcp.go:702`、`model.go:803`）→
  `h.SkillDetail(name)`（返回 `(SkillInfo, bool)`；`SkillRef` 不含正文，正文只能经这个 Host 方法取）；
  **四处对结果的 `!= nil` 判空一并改成 `!ok`**（`skillargs.go:57`、`skillmcp.go:571,703`、`model.go:803`）；
- `availableSkills()`（`skillmcp.go:503`）的返回类型 `[]*runtime.Skill` → `[]SkillRef`，连带改
  `skillmcp.go:63,78,186`、`skillargs.go:51 open()` 的形参；
- `composeWithSkills`（`skillmcp.go:694-723`，要 `s.Frontmatter.Name`/`s.ExpandArgs`，`SkillRef` 没有）
  → 直接改调 `h.ComposePrompt(raw, sels)`。**`sels` 必须转成 `[]agenthost.SkillSelection`**：
`m.selectedSkills` 的元素类型是 tui 私有的 `selectedSkill{Name, Args}`（`skillmcp.go:40-43`），
虽然字段一模一样，**但它们是两个命名类型，不能直接赋值**——逐项转：

```go
sels := make([]agenthost.SkillSelection, len(m.selectedSkills))
for i, s := range m.selectedSkills { sels[i] = agenthost.SkillSelection{Name: s.Name, Args: s.Args} }
```

（§4.3 的签名是 `ComposePrompt(prompt string, skills []SkillSelection) (ComposedPrompt, error)`，
这里的 `skills` 就是 `[]SkillSelection`，**不是** `availableSkills()` 的 `[]SkillRef`。
**P4 一次做完，P5 不再动这处**。）

**`skillargs.go:51 open()` 怎么拿到 Host**：它是 `(*skillArgForm).open(skills, sels)`，
**不是 Model 方法、作用域里没有 `h`**。形参改成
`open(h agenthost.Host, skills []agenthost.SkillRef, sels []selectedSkill)`（**包限定写全**：
`internal/cli/tui` 里没有裸的 `Host`/`SkillRef`，照写会 `undefined`）。
**唯一调用点在 `skillmcp.go:600`**（`m.skillArgForm.open(m.availableSkills(), sels)`，在
`openSkillArgs` 里），必须同批改。
（它内部只有 `FindSkill:56`、`s.Frontmatter.Name:60,71`、`runtime.SkillParams(s.Body):61`——
**没有** `IsVirtual`；`IsVirtual` 只在 `skillmcp.go:259` 与 `statuspanel.go:219,723`。）

不改上面这些点，P4 就编不过（`prompts.FindSkill` 收 `[]*runtime.Skill`，换型后收不了 `[]SkillRef`）。

**`[]*runtime.Skill` → `[]SkillRef` 还会强制改下面四类点，一并归 P4（否则 P4 结束不满足"整仓可构建"）**：

| 点 | 改成 |
|---|---|
| `skillmcp.go:265` 的 `s.ParamHint()` | `s.Hint`（`SkillRef` 只有 `Hint`，没有方法） |
| `skillmcp.go:572` 的 `prompts.SkillListing(skills)` | `agenthost.SkillListing(skills)`——**实现搬进 host**（`cli/prompts` 不能 import `agenthost`，否则成环）。**注意重名**：P3 搬过去的 `RegisterSkillCommands` 内部还在调 `SkillListing([]*runtime.Skill)`（`skillmcp.go:34,43` 两处）。Go 不支持重载，所以**拆成两个**：私有 `skillListingRuntime([]*runtime.Skill) string` 供 `RegisterSkillCommands` 用，导出 `SkillListing([]SkillRef) string` 供 UI 用——见 §4.8 的依赖方向段 |
| `skillmcp.go:259`、`statuspanel.go:219,723` 的 `builtinskills.IsVirtual(s.Path)` | `s.Builtin`（`SkillRef` 没有 `Path`；`Builtin` 装配时由 `IsVirtual` 冻结，见 §5） |
| **元素级** `s == nil` 判空 5 处（`skillmcp.go:112,198,251`、`statuspanel.go:215,720`） | `SkillRef` 是值类型，**直接删掉这个判空**——生产上切片不含 nil 元素（`LoadSkillsDir`/`LoadBuiltinSkills` 解析失败即 `continue`，从不 append nil），删掉不会多出空行；**不要**照抄 `!= nil`，那编不过 |
| **`s.Frontmatter.*` 全读点**（`skillmcp.go:116,117,163,198,199,255,258,262,590`、`skillargs.go:60,71`、`statuspanel.go:218,227,229`，共 14 处；第 15 处 `skillmcp.go:709` 在 `composeWithSkills` 内，由上一条整段替换覆盖） | `SkillRef`/`SkillInfo` 都**没有** `Frontmatter`：`s.Frontmatter.Name`→`s.Name`、`s.Frontmatter.Description`→`s.Description`；`current()`（`:186`）的调用点 `:159` 同批改 |

P5 只留**不涉及类型**的部分：`SkillParams`/`SkillParamArgs`/`SkillParam.Syntax()`/`SplitArgs`/G19 的行为断言
（`SkillListing`/`ParamHint` 的**实现搬迁**已在 P4 完成，P5 只复核调用点）。

**这张表是穷尽的**：`[]*runtime.Skill` → `[]SkillRef` 之后，凡是读 `Skill` 独有成员的地方都编不过，
上面五类之外若还有，P4 结束时 `go build ./...` 会直接报出来——**别把它们推到 P5/P6**。

**共享闭包原样保留**：`internal/cli/prompts/registry.go:381-397` 的 `/models fetch` 闭包**不改**
（§2 明写不动共享注册表；REPL 也用它）。TUI 侧靠分派表在 `ResolveOutcome` 之前命中
`/models fetch` → `h.FetchModels(ctx)`，闭包根本走不到。因此 `desired.Fetched` 只由 host 的
`FetchModels` 写（`[]ModelChoice`），不会被 `[]string` 污染。

**trust 的构造方式写死**：`agentHost` 内部用 `trust.NewManager(trust.DefaultPath())`（`DefaultPath`
读 `PIGO_HOME`，`manager.go:104-107`），**失败（坏 JSON）→ `mgr = nil`**（G19 ①）；**缺文件 → 可用空 manager**（`manager.go:128-131` 的 `os.IsNotExist → return m, nil`，G19 ②）。
**`Spec` 不设 trust 字段**——否则 G19 的两夹具全废。

**本阶段还要在 host 内实现 2 个方法**：`SkillDetail`/`SetThinking`。
（`ComposePrompt` **已在 3a0 实现**——`Submit` 的唯一构造顺序（§4.4 的"唯一构造顺序"）就要调它，不能等到 P4；
`ListModels`/`SetModel` 也已前移到 3a0；`SessionView` 的方法体在 3a，P4 只切调用点；
`FetchModels` 的 host 实现在 3a（`/models fetch` 走分派表），P4 只补 `TestG16_FetchModels` 的断言。
§4.3 只给了签名与互斥列，3a–3f 步骤表没排这 2 个，所以 P4 不是纯"读侧改造"。）

**注意**：`StatusReport`/`SessionReport`/`MemoryReport`/`PerfReport` 由 **3a** 实现——
P3 的 `/status` `/memory` `/perf` 改读 `Snapshot` 时会直接调它们。`Snapshot` 里没有消息条数与
`m.live.ContextWindow` 的原始值，所以这四个方法（以及 `ListSkills`/`SubAgentsSnapshot`）**归 3a 实现**，
P4 只做读侧替换。

**`SessionView` 的归属**：DTO（`type SessionView`）与**读方法 `SessionView()` 的方法体**都在 3a；
`NewSession`/`Resume` 的 `SessionResult.View` 从 3a 起就是真值；**3a0 的启动 resume 就会调它**
（见 §3 的 `tui.Run`）。P4 只**复核**其余调用点（若还有），不新增实现。

**另加一条 host 侧报告 golden**（G20，属 P4）：`TestG20_ReportGolden` 用
`go test ./internal/agenthost/ -run '^TestG20_ReportGolden$' -update` 再生成
（`-update` 是该测试文件自己的 `flag.Bool`，仓库原本没有此约定）——抓取时把
`time.Now`、耗时、`over …/snapshot …` 这几行替换成固定占位（`<elapsed>`），比较前同样归一化；
**不整段逐字节比**。四个报告**五份** golden（`PerfReport(reset=true)` 单列 `perf-reset.golden`），P3 删除旧实现前
从旧路径抓取——`StatusReport`←`cli/status`、`PerfReport`←`cli/perfcmd`、
`SessionReport`←`tui/host.go:61-92 renderSession`、`MemoryReport`←`cli/memstatus.RunMemory`（`model.go:1684`）。
**不要**写成"与现有输出逐字节比"——host 的实现本来就是调这些包，那样比是恒真式。`ListModels` 的 `Provider/Label` 补齐与
`SetModel` 的 fetched-id 判定并入 `TestG18_Picker`。没有这条，A 清单把 `status_test`/`perf_test`/
`statuspanel_test` 改成 fake Host 之后，四个报告的正文就完全没人守了。

- UI 不再读 `m.session.*`；读侧按 §4.3 矩阵。
- **以下读点的替换已在 3a0 完成**，本阶段只**复核**（预期数据源列在括号里），不再修改代码：
  `statuspanel.go:124-127,156,159,173,424-425,517-541`（`Snapshot.Model`/`Model.Budget`/
  `h.ListModels` 缓存）、`contextmeter.go:237-244,273-276`（`Snapshot.Model.Budget`）、
  `modelpicker.go:292,297,303,318,321-323`（`h.ListModels` + `h.SetModel`）、
  `model.go:1721,1722,1724`（`PerfReport`）、`model.go:1980-1981,1846-1849`
  （`Snapshot.Model.Thinking`/`Snapshot.Model`）。
- **`TestNoLiveFieldAccess` 已在 3a0 随读点替换一起建立**（同款 AST 门禁，字段名 `live`），
  这里只复核它仍零命中，防止旧配置读点回流。
- `SubAgentsSnapshot()` 由帧时钟轮询；`spinner.go` 的 120ms 保留。
- **model picker 两端走 Host（3a0 已改完）**：打开端用 `h.ListModels(ctx)` + `Snapshot.Model.ID`，
  提交端用 `h.SetModel(ctx, id)` + `SetResult.Text`/`Snapshot`。P4 复核 `modelpicker.go` 内无 `live` 读点。
- `cli/status.RunStatus`、`cli/memstatus.RunMemory`、`cli/perfcmd` 的调用点
  （`model.go:1684`（memory）、`:1705`（status）、`:1718-1727`（perf））改为
  `h.MemoryReport()` / `h.StatusReport()` / `h.PerfReport(agenthost.ResetArg(line))`（`agenthost.ResetArg` 已在 3a 上移，单一实现）。这三个包因此从 TUI 消失——
  P6 把它们列进 deny 才有依据。
- 追加 G15/G16/G17/G18_Picker 的验收（依赖 `maintAutoReload`、配置生效与投影原子性）。
- **5 项行为断言**（不只"能编译"；`ListModels`/`SetModel` 已在 3a0，`SessionView`
  的**方法**也在 3a，P4 只切调用点、不新增实现）：`TestG16_ComposePrompt`（`ComposedPrompt{Used,Missing}`）、
  `TestG19_SkillDetail`（正文与参数）、`TestG16_SessionView`（与 3a 的 DTO 同真值）、
  `TestG16_ConfigApply` 覆盖 `ListModels` 的 `Provider/Label` 补齐与 `SetModel`/`SetThinking`
  的 `SetResult.Text`、`TestG16_FetchModels`（写 `desired.Fetched []ModelChoice`）。

**验收**

```bash
go build ./... && go vet ./... && go test -race ./...     # 每阶段都必须整仓通过
go test -race ./internal/cli/tui/ -run '^TestNoSessionFieldAccess|^TestNoLiveFieldAccess|^TestG18_Picker'
go test -race ./internal/agenthost/ -run '^TestG10_|^TestG15_P4_|^TestG16_|^TestG17_|^TestG19_(Host|SkillDetail)|^TestG20_'
go test -race ./internal/cli/tui/
for name in TestG10_Matrix TestG10_Slash TestG15_P4_OverridePending \
            TestG16_ConfigApply TestG16_ComposePrompt TestG16_SessionView TestG16_FetchModels \
            TestG17_Projection TestG19_Host TestG19_SkillDetail TestG20_ReportGolden \
            TestG14_ReplayStart TestG23_Wiring; do
  go test ./internal/agenthost/ -list "^$name$" | grep -qx "^$name$" || { echo "missing $name"; exit 1; }
done
for name in TestNoSessionFieldAccess TestNoLiveFieldAccess TestG18_Picker; do
  go test ./internal/cli/tui/ -list "^$name$" | grep -q "^$name$" || { echo "missing $name"; exit 1; }
done
```

**注意**：`TestG10_Matrix` / `TestG10_Slash` 的守卫用完整名 `^TestG10_Matrix$` / `^TestG10_Slash$`
（P6 的循环也是 `^$name$`），两者都必须是独立函数，不再拆前缀。

**包归属**：**G10 的 host 半**（`TestG10_Matrix`/`TestG10_Slash`）在 **`internal/agenthost`**（tui 半是 `TestG10_SkillBlocked`）（要驱动 host 的私有
run/maint 状态）；`TestNoSessionFieldAccess` 与 `TestNoLiveFieldAccess` 都在 `internal/cli/tui`（扫 UI 源码）；
**两者都在 3a0 建立**（删 `Model.session` / `live` 构造的同一步），P4 只复核、不新增。

两个新增测试的实现要点：

- **`TestNoSessionFieldAccess`**：用 `go/types`（`go/parser` + `types.Info.Selections`）扫
  `internal/cli/tui/*.go`（排除 `_test.go`），只拒绝**字段选择**：
  `info.Selections[sel] != nil && info.Selections[sel].Kind() == types.FieldVal && sel.Sel.Name == "session"`。
  **不能**用 `sel.Sel.Name == "session"` 的朴素判据——它会误伤包级限定符。**P3 之后 tui 内应无
  `session.` 限定符**（`host.go` 已删，`resume.go:32,38` 也已换 DTO），所以 3a0 建立时即可直接断言
  "零命中"，不需要任何豁免例子（P4 只复核）；用 `FieldVal` 细化仍是对的，能区分"字段"与"包名"。
  另断言扫描文件数 > 0。
- **`TestG10_Matrix` / `TestG10_Slash`**：放 `internal/agenthost`，表驱动覆盖 §4.3 两张表的每一行
  （maintenance 按 6 个 kind 分列，不压成一列）。

**关于 `runtime import = 0`**：**不放在 P4**。P3/P4 换型后，非测试侧只剩 `skillargs.go` 7 处
（`:26,51,61,66,94,103,111`）与 `skillmcp.go:63,78,186,503,584`；`slash.go` 与 `model.go:1853` 已在
3a0 换掉，`reload.go:139` 已删。P4 之后 = `skillargs.go:26,61,66,94,103,111` + `skillmcp.go:584`（7 行），P5 之后归零。
P4 的判据：`m.session`/`live` 归零（AST）、§4.3 矩阵行为、2 个新方法（`SkillDetail`/`SetThinking`；`ComposePrompt` 在 3a0 已实现，也在判据里一并断言）的行为断言、G15–G20 全绿。

### P5 命令下沉（不删共享注册表，做唯一投影）

REPL 真实实现 `/fork` `/clone` `/tree` `/rewind` `/export` `/import` `/copy`（`repl.go:386-438`）
与 `/dream` `/goal` `/btw`（`repl.go:480-508`），共享注册表不动。

**投影 = 过滤后的注册表 ∪ TUI-only 条目**：

```go
var implementedByTUI = map[string]bool{ /* 19 个已注册内置，见下 */ }
// TUI 独有、不在共享注册表的命令：只有元数据，不注入注册表（否则会改变 REPL /help）。
var tuiOnlyCommands = []CommandInfo{
	{Name: "rebuild", Description: "rebuild the conversation context", SourceLabel: "builtin", TUIOnly: true},
	{Name: "memory", Description: "inspect persistent memory", SourceLabel: "builtin", TUIOnly: true},
}

// commands 由 Model 的 Host 缓存传入；返回投影后的可见集合。
func visibleCommands(commands []CommandInfo) []CommandInfo {
	out := make([]CommandInfo, 0, len(commands)+len(tuiOnlyCommands))
	for _, c := range commands {
		// 动态命令（plugin / user 模板 / settings / CLI / project）一律保留：
		// 它们由 Invoke 执行，且原本就在 /help 与补全里出现。
		if c.SourceLabel != "builtin" || implementedByTUI[c.Name] {
			out = append(out, c)
		}
	}
	return append(out, tuiOnlyCommands...)
}
```

内置集合（19 个**已注册** + `rebuild`、`memory` 两个 TUI-only）：
`help model models think effect skill mcp status session perf compact reload resume new trust sh jobs
quit exit`（已注册）；`rebuild`、`memory`（未注册）。

- **`/rebuild` 与 `/memory` 都未注册**（`registry.go` 无这两条；TUI 特判分别在 `model.go:1794`
  与 `model.go:1684`），靠 `tuiOnlyCommands` 补，**不注入共享注册表**——否则 REPL `/help` 会多两条。
- `/copy /import /export /tree /rewind /fork /clone /dream /goal /btw` 不实现 → 不在投影，
  输入时报 `"unsupported in the TUI"`。
- **动态命令**（plugin/user/settings/CLI/project）进入投影并走 `Invoke`，保持内建遮蔽与 hybrid
  `Text + Prompt`；未知命令仍报 resolver 错误。
- **`/status` 不走投影**：`status.go:226-240` 从全量 `Slash().List()` 统计 SourcePlugin/SourceUser，
  语义不同；保留全量并单独固定 golden。

**`TestUnsupported`**：遍历 10 条 REPL-only 命令，断言 `Invoke` 返回 `ErrUnsupported` 且 UI 提示
`unsupported in the TUI`；动态命令不受影响。

**三处消费者**：①`/help` 用 `visibleCommands()`，`(source: ...)` 直接用 `TierLabel`
（等价于 `registry.go:436-447` 的 `c.Tier.String()`）；②补全遍历投影；③`runSlash` fallback
对未实现命令报错。

**执行侧已在 P3 3a0 完成，本阶段不重复**。3a0 就把两处 fallback 切到 `h.Invoke`、
删掉 `Model.slash`、把两处 `runtime.SlashAction` 判据换成 `Outcome.Action`。P5 只剩 **DTO 化**：

| 现状 | 替换为 |
|---|---|
| `skillargs.go` / `skillmcp.go` 的 `runtime.Skill`/`SkillParam` | 改读 `SkillInfo`/`SkillParam`（**`slash.go` 已在 P3 3a0 换型，不在这里**） |
| `skillmcp.go:584` 的 `runtime.SplitArgs`（**唯一调用点**；`slash.go` 没有它） | 改成 `agenthost.SplitArgs` 的纯值 helper |
| `skillargs.go:61` 的 `runtime.SkillParams` | `agenthost.SkillParams(body string) []SkillParam` |
| `internal/cli/prompts/skillmcp.go:69-98` 的 `SkillListing`（读 `DisableModelInvocation` 在 `:82`）；调用点 `internal/cli/tui/skillmcp.go:572` | **P4 已搬进 `agenthost`** 并改成收 `[]SkillRef`（值类型，`DisableModelInvocation` 从 `SkillRef` 读）；本阶段只复核调用点，`cli/prompts` 侧那份留给 REPL |
| `skillmcp.go:265` 的 `ParamHint()` | **P4 已改**为 `SkillRef.Hint`；本阶段只复核（等价测试守住：`Hint == (*runtime.Skill).ParamHint()`） |
| `model.go:1505` 的**调用点**（`composeWithSkills` 在 **P4** 整段改调 `h.ComposePrompt`（见 P4 的"同一批"表），这里只复核） | 改调 `h.ComposePrompt(raw, sels)` → `ComposedPrompt{Prompt, Used, Missing}`；UI 只用 `Missing` 清 chips |
| `skillargs.go:103` 的 `runtime.SkillParamArgs` | `agenthost.SkillParamArgs(params []SkillParam, values []string) []string` |


**上表是 P6 能让 `runtime` 归零的前提**，缺任何一项 `layers_test.go` 都会失败。

`Outcome` 因此补一个字段：`Action bool`（对应 `SlashKind` 的 `SlashAction`——
`runtime/slashcommand.go:172-179` 只有 `SlashPrompt`/`SlashAction` 两值，bool 一一对应）。

**`Invoke` 的前置条件**：只接受以 `/` 开头的行。非 `/` 输入不经过 `Invoke`，直接走
`Submit`——现有 `ResolveOutcome` 对非命令返回 `Handled=false`，若把裸输入交给 `Invoke`
会被误报 `unknown command`。

**验收**

```bash
go build ./... && go vet ./... && go test -race ./...
go test ./internal/cli/repl/                                      # REPL 未波及
go test ./internal/cli/repl/ -list . | grep -q '^Test' || { echo "repl has no tests"; exit 1; }
go test ./internal/agenthost/ -run '^TestG10_'
go test ./internal/cli/tui/ -run '^TestVisibleCommands|^TestUnsupported|^TestG18_Projection|^TestG19_Render|^TestG10_SkillBlocked'
test "$(go test ./internal/cli/tui/ -list '^TestAskPanel' | grep -c '^TestAskPanel')" -eq 15 \
  || { echo "G06 ask panel tests changed"; exit 1; }
go test ./internal/cli/tui/ -list '^TestAskViaChannelRoundTrip$' | grep -qx '^TestAskViaChannelRoundTrip$' \
  || { echo "missing TestAskViaChannelRoundTrip"; exit 1; }
for name in TestUnsupported TestG18_Projection TestG19_Render TestG10_SkillBlocked; do
  go test ./internal/cli/tui/ -list "^$name$" | grep -qx "^$name$" || { echo "missing $name"; exit 1; }
done
go test ./internal/cli/tui/ -list '^TestVisibleCommands$' | grep -qx '^TestVisibleCommands$' \
  || { echo "missing TestVisibleCommands (P3 的 _P3Identity 不能顶替)"; exit 1; }
for n in TestG10_Matrix TestG10_Slash; do
  go test ./internal/agenthost/ -list "^$n$" | grep -qx "^$n$" || { echo "missing $n"; exit 1; }
done
```

`TestVisibleCommands` 表驱动：遍历 `Host.Commands()` 全量逐个断言在/不在投影；**另起若干条**按名字
逐一断言 `rebuild`、**`memory`**、**`mcp`**、**`jobs`**、**`sh`**、**`trust`** 在投影里
（前两者不在注册表里，后四条是"条目不进 `BuildSlashRegistry`、只由后装注册产出"——
遍历差集发现不了漏项，必须按名字断言，否则假绿）；再断言动态命令进入投影、`/status` 仍统计全量。

### P6 清理与守卫

- **不删除** `lastBtw` / `lastBtwBase`：`cli.Host`（`internal/cli/host.go:84-87`）要求
  `LastBtw/SetLastBtw/LastBtwBase/SetLastBtwBase`，而 §2 明确不改 `cli.Host`，`cli/btw`、`cli/goal`、
  `cli/status` 都在用。改为在 host 里保留字段并加注释"P5 后无 TUI 消费者"。
- **实施顺序**（决定 `layers_test.go` 何时落地）：①`skillargs.go`/`skillmcp.go`/`slash.go` 改用
  `SkillInfo`/`SkillParam`/`CommandInfo`（P5 已做）；②四处 `FindSkill` → `h.SkillDetail` 与三处
  `builtinskills.IsVirtual` → `SkillRef.Builtin` **都已在 P4** 完成（见 P4 的"同一批"表），本阶段只复核；
  ③`toolcard.go` 的 `mcp.ToolNamePrefix` → TUI 本地常量；④最后才落 `layers_test.go` 并断言最终集合。
  （`skillmcp.go` 的 6 处 `[]mcp.ServerStatus` 已并入 P3，见 P3 的 MCP 下沉——P6 不要再做一遍。）
- **依赖守卫改为 Go 测试** `internal/cli/tui/layers_test.go`（仓库已有 `exec.Command("go", ...)` 先例，
  `repl/plugin_commands_test.go:107`）：

```go
// 1) exec.CommandContext + 超时 + 继承环境；失败时输出 CombinedOutput。
// 2) `go test` 的 cwd 是包目录，所以写 `go list -f '{{join .Imports "\n"}}' .`
//    （写 `./internal/cli/tui` 会解析成包内相对路径而失败）。取**生产代码** imports
//    （`.Imports` 不含 `TestImports`；结论也限定为「非测试文件」）。
// 3) 分三类，各自的匹配规则不同（不能统一用前缀）：
//    a. 标准库：无 "." 的第一段（"fmt"、"strings"…）→ 豁免，不参与比对。
//    b. 外部包：含 "." 且不以 "github.com/roberChen/pigo/" 开头 → 必须在显式 allow-set 里，
//       **精确相等**匹配。tui 当前恰好 6 条，逐条列出（不能写 "bubbles"）：
//         charm.land/bubbles/v2/key
//         charm.land/bubbles/v2/textarea
//         charm.land/bubbletea/v2
//         charm.land/lipgloss/v2
//         github.com/charmbracelet/glamour
//         github.com/charmbracelet/x/ansi
//       注：`clipimage.go:50` 还 import 了 stdlib 的 `runtime`（`runtime.GOOS`），
//       按规则 a 豁免，与 deny 的 `internal/runtime` 不冲突。
//    c. 内部包：以 "github.com/roberChen/pigo/internal/" 开头 → 取后半段后**精确相等**匹配
//       allow-set。**禁止前缀匹配**：否则 "cli" 会吞掉 "cli/run"、"cli/status" 等 deny 项。
// 4) 测试自带正/负例（一个本该通过的 allowed 包、一个本该失败的 deny 包），
//    防止规则写错后永远通过。
```

**验收**

```bash
go build ./... && go vet ./... && go test -race ./...
go test ./internal/cli/tui/ -list '^TestLayers' | grep -q '^TestLayers' || { echo "missing TestLayers"; exit 1; }
# 全量逐 ID 守卫：任何一条被删都报警（G12 例外，走 repl 检查）
go test ./internal/cli/repl/                                      # G12：REPL 未波及
# 按包分组，防止"放错包也全绿"
for name in TestNoSessionFieldAccess TestNoLiveFieldAccess TestUnsupported TestVisibleCommands \
            TestG10_SkillBlocked TestG14_SwapSession TestG18_Picker TestG18_Projection TestG19_Render; do
  go test ./internal/cli/tui/ -list "^$name$" | grep -qx "^$name$" \
    || { echo "missing tui/$name"; exit 1; }
done
for name in TestG10_Matrix TestG10_Slash TestG15_P3_AutoReload TestG15_P4_OverridePending \
            TestG16_ConfigApply TestG16_ComposePrompt TestG16_SessionView TestG16_FetchModels \
            TestG17_Projection TestG19_Host TestG19_SkillDetail TestG20_ReportGolden \
            TestG14_ReplayStart TestG23_Wiring; do
  go test ./internal/agenthost/ -list "^$name$" | grep -qx "^$name$" \
    || { echo "missing agenthost/$name"; exit 1; }
done
go test ./internal/cli/repl/ -list . | grep -q '^Test' || { echo "repl has no tests"; exit 1; }
# G06 的产物是 TestAskPanel*，不按 TestG06_ 命名
go test ./internal/agenthost/ ./internal/cli/tui/ -list '^$' >/dev/null || { echo "build failed"; exit 1; }
for id in 01 02 03 04 05 07 08 09 10 11 13 14 15 16 17 18 19 20 23; do
  n=$(go test ./internal/agenthost/ ./internal/cli/tui/ -list "^TestG${id}_" | grep -c "^TestG${id}_" || true)
  test "$n" -gt 0 || { echo "missing G$id"; exit 1; }
done
go test ./internal/cli/tui/ -list '^TestAskRearm$' | grep -qx '^TestAskRearm$' || { echo "missing TestAskRearm"; exit 1; }
# §4.8 的接线必须真的搬过去了（漏一条就是功能静默丢失）
for sym in DispatchSessionStart DispatchUserPromptSubmit InstallSeams TodoReminders NewEventNotifier; do
  grep -rq "$sym" internal/agenthost/ || { echo "missing wiring: $sym"; exit 1; }
done
# G06 常驻：P6 也要保证那 15 条还在
test "$(go test ./internal/cli/tui/ -list '^TestAskPanel' | grep -c '^TestAskPanel')" -eq 15 \
  || { echo "G06 ask panel tests changed"; exit 1; }
go test ./internal/cli/tui/ -list '^TestAskViaChannelRoundTrip$' | grep -qx '^TestAskViaChannelRoundTrip$' \
  || { echo "missing TestAskViaChannelRoundTrip"; exit 1; }
go test ./internal/cli/tui/ -run '^TestLayers'
```

**allow-set 的口径**：迁移**前**的基线是 10 allow + 13 必删 = 23（实测 `go list` 吻合；迁移前的 10 = 下表 10 项去 `agenthost`、加 `builtinskills`）；
迁移**后** `agenthost` 必然被 import，而 `cli/prompts` 的**全部调用点都被指派替换**
（**这张表约束的是 `cli/tui` 的 import 集合，不是"仓库里删除这个包"，也不是 `agenthost` 的依赖**——REPL 仍在用
`cli/prompts`（`repl/interactive.go:20`），§2 也明确把"共享注册表的删除或改造"列为不做）
（`slash.go:57-72` → P3 入 host；`skillmcp.go:803,825` → `h.SetMCP`；`skillmcp.go:570,702`、
`skillargs.go:56`、`model.go:803` → **P4 的 `h.SkillDetail`**（四处同批，P5/P6 只复核）；`modelpicker.go:297,321`、`statuspanel.go:159` → **3a0 的**
`ListModels`/`SetModel`，P4 只复核），最终没有消费者。所以**最终集合是 10 allow + 14 禁止**：

| 集合 | 成员 |
|---|---|
| 允许（迁移后 10） | `agenthost` `agentcore` `provider` `agenttool` `compaction` `diag` `perf` `cli` `cli/ui` `selfupdate` |
| 必须消失（**`cli/tui` 的生产 imports 里**，迁移后 14） | `runtime` `session` `cli/run` `hooks` `trust` `memory` `plugin` `mcp` `builtinskills` `cli/prompts` `cli/headless` `cli/memstatus` `cli/status` `cli/perfcmd` |

**picker 的类型换型在 3a0，不是 P4**（P4 只复核）：`prompts.ModelChoice` 的唯一产出点是
`modelpicker.go:297` 与 `statuspanel.go:159`；3a0 把这两处改成 `h.ListModels(ctx)`
（返回 `[]agenthost.ModelChoice`，§6 的 `ModelChoice` 是独立类型、不是别名），所以消费侧
`modelpicker.go:36,37,50,185,187` 与 `statuspanel.go:161` 必须**同批**换型——否则 3a0 本身就编不过。
这与 3a0 的"整仓可构建"门禁一致。本阶段末尾只是让 **`cli/tui` 不再 import `cli/prompts`**；
该包本身保留：REPL 继续用它；`agenthost` 若需要 `BuildSlashRegistry` 之类的函数，
**把实现搬进 host（3a 的 slash 装配）**，而不是 import 它——但这是"搬实现"，不是"删包"。

**本阶段只复核**：`skillmcp.go:259`、`statuspanel.go:219,723` 三处 `builtinskills.IsVirtual`
**已在 P4** 改成 `SkillRef.Builtin`（`SkillRef` 没有 `Path`，换型时就编不过，不能等到 P6）；
`Builtin` 在装配时由 `builtinskills.IsVirtual` 冻结而来（见 §5）。本阶段由 `agenthost` 自己
调一次 `IsVirtual` 完成冻结，之后 `builtinskills` 从 allow 移入禁止列表。
`layers_test.go` 断言的是**最终**集合（10 allow + 14 禁止），不是迁移前的 10/13。

**`mcp` 的落地方式**：`ServerStatus` 的 6 处换型已在 **P3**（见 3a 的 MCP 下沉）完成；
P6 只剩 `toolcard.go:298,310` 的 `ToolNamePrefix` → TUI 本地常量（值需与 mcp 包一致，一条测试守住）。
不要把它投影进 `ServerStatus.Name`——前者是工具名前缀、后者是服务器名。

**compaction 的边界**：token 估算保留在 UI（`contextmeter.go` 的流式增量需要它），
`TriggerDetail/Source` 走 DTO。

- 更新 `docs/harness-capability-matrix.md`、`AGENTS.md` layout 表（新增 `internal/agenthost`）。
- **README / AGENTS 需记 §4.9 的通用能力**（"工具可以向前端提供交互面板"，`Kind`/`Data` 由工具自定），
  并在 CHANGELOG 记一条：`ToolUpdate` 事件被移除（改为 §4.9 的附件通道），
  对用户**无可感知变化**（TUI 此前本就丢弃该帧），且属于内部变更（`internal/hostapi` 仍照常发出 `tool_update`），不构成对外破坏。

### P7 工具交互面（**依赖 P3**，与 P4–P6 无关）

**前置**：P3 已完成（`agentHost` 存在、`buildConfig(b)` 里 `ToolExecutorConfig` 的装配点就位、`Close` 七步就位）。
注意 **`onUpdate` 桥本身是 P7 做的**（改动面 b + 步骤 3），不是 P3 的前置产物。
**与 P4–P6 无关**：那是 UI 读侧收窄与命令下沉，互不影响。

**改动面（说清楚，别当成"零改动"）**：

- `agentcore`：**P1 已经落好**（`ToolView`/`ToolInput`/`ToolSession`/`Holder`/`ToolCallAttachment`/`ErrDetached`），
  P7 **不再改** `agentcore`，也不动 `AgentTool.Execute`。
- `agenttool`：**三个工具无关的改动**——(a) `ToolExecutorConfig` 加一个 `OnToolCall` 字段，类型是
  **函数** `func(call agentcore.AgentToolCall) agentcore.ToolCallAttachment`（§4.9「接线」的原文），
  nil 即旧行为；**不要把字段类型写成 `agentcore.ToolCallAttachment` 本身**——那是接口，字段要能保存
  `h.newToolCallAttachment` 这个方法值；(b) 在已有的 `onUpdate := func(partial)` 外面套一层
  "桥接 or 透传"；(c) 把"发 `ToolStart` → `Execute`"调成"登记附件 → 发 `ToolStart` → `Execute`"
  （见"接线"与"附着顺序"保证 1）。**不碰任何工具的实现**，也不新增对 `agenthost` 的 import。
- `agenthost`：新增 `interact.go` 的实现（broker）。
- `tui`：`toolcard` 增加"可交互"态（P7 第 5 步；与 P5 的命令投影无关）。

即使 P7 推迟，P1–P6 的收益不受影响；但**它不能与 P3 并行**。

**内容**

| # | 步 | 内容 | 完成标志 |
|---|---|---|---|
| 1 | broker 与并发协议 | `attachments map[string]*attachment`（`agentHost` 字段）、`AttachTool`、conflating 槽（缓冲 1 + 覆盖 + **host 分配** `Seq`）、`attachmentMu` + `sync.Once` 关闭协议（**锁内只做非阻塞 channel 操作**：抽旧帧 / 投新帧 / 两次 close；阻塞收发一律锁外） | G21 H1/H2、①④⑤⑧ |
| 2 | 与工具执行的接线 | **接线只有一处**：`buildConfig()` 里设 `cfg.Batch.ToolExecutorConfig.OnToolCall = h.newToolCallAttachment`（§4.9「接线」）。host **不**持有执行器的 `emit`（它由 runtime 的 `emitFrom` 提供，`loop.go:309`），所以**不要**写 emit 适配器。把 `tool_executor` 的顺序改成 **登记 → `emit(ToolExecutionStartEvent)` → `Execute`**，登记时即建 holder，`att.Wrap(ctx)` 紧跟登记、在 `emit(ToolStart)` **之前**执行；在 `finalizeToolCall`（发 `ToolEnd`）**之前**调 `att.End()` 关闭附件（§4.9「接线」的顺序段）。**"发布失败"的定义写死**：执行器的 `emit`（`agentcore.EmitFunc`，由 runtime 提供，**不是** host 的 `h.emit`）返回非 nil（成因：run ctx 已取消，或 stream 已关；**不是**等价关系，`Emit` 的 `select` 会随机选）。此时**不调 `Execute`**，`defer att.End()` 负责撤登记（`End()` 内部 `stateMu → attachmentMu`，锁内摘表 + 标 `ended`，解锁后 `shutdown()`），并沿用执行器既有的错误模型返回：`return errorToolResult(call, "aborted before execution: "+err.Error()), false`（`tool_executor.go:65-67` 现在就是这个写法）。**"签名不变"指的是返回类型与错误模型**： `executeToolCall` 仍返回 `(agentcore.ToolResultMessage, bool)`、仍**不**返回 Go error； 包内形参按 §4.9「接线」加 `att agentcore.ToolCallAttachment`（不外溢到任何导出签名）。不得留下"已登记但永不执行"的僵尸附件（**G21⑦ / `TestG21_PublishFail`** 兜住；⑤ 是重复附着与并发格） | 前端在 `ToolStart` 里附着**不会**拿到 `ErrNoSuchCall`（`TestG21_AttachRace`） |
| 3 | **通用 `onUpdate` 桥** | 未取 session 的工具：`onUpdate(AgentToolResult)` → `agentcore.ToolView{Kind:"", Text: agentcore.ContentToText(partial.Content)}` 推进附件；取了 session 的工具跳过桥接（不双写） | G21⑥ |
| 4 | 关停 | §4.6 第 2 步的"先分离所有附件" | G22③ |
| 5 | 前端（TUI） | 收到 `ToolStart` 即 `AttachTool` 并持续消费 `Views`、`ToolEnd` 后清理（保证 2）。`toolcard` 增加"可交互"态：附着时按键改道给 `Send`、`Detach` 后还回 composer；**未知 `Kind` 渲染 `View.Text`** | `TestG22_Render`（在 `./internal/cli/tui/`） + 手工冒烟；`TestG21_AutoAttach` 归 **`./internal/agenthost/`**（host 侧 `WaitAttached` 用例，见 G21 H1），不在本步 |

**验收**

```bash
go build ./... && go vet ./... && go test -race ./...
go test -race ./internal/agenthost/ -run '^TestG21_|^TestG22_'
for name in TestG21_Interact TestG21_AutoAttach TestG21_AttachRace TestG21_PublishFail TestG22_Degrade; do
  go test ./internal/agenthost/ -list "^$name$" | grep -qx "^$name$" || { echo "missing $name"; exit 1; }
done
go test ./internal/cli/tui/ -list '^TestG22_Render$' | grep -qx '^TestG22_Render$' \
  || { echo "missing TestG22_Render"; exit 1; }
# 框架无关性 D19：AST 静态检查（grep 不可靠：原始字符串、常量间接、拼接都会假绿）
go test ./internal/agenthost/ -run '^TestP7_NoToolNames$' \
  || { echo "出现具体工具名分支"; exit 1; }
go test ./internal/agenthost/ -list '^TestP7_NoToolNames$' | grep -qx '^TestP7_NoToolNames$' \
  || { echo "missing TestP7_NoToolNames"; exit 1; }
```

> 最后一条是 D19 的机械保证：**框架只认识形状，不认识工具**。
>
> 规格：`TestP7_NoToolNames` 用 `go/ast` 解析 **`internal/agenthost` 的全部生产 `.go`**
> （跳过 `_test.go`），做**两条**检查：
>
> **①结构判据（主，不会误报）**：host 不得按工具名分支。即禁止
> `x.Name == "..."` / `x.ToolName == "..."` / `switch call.Name { case "..." }` 这类
> 以 **`ToolName` 或 `call.Name` 选择子**与字符串字面量（或字符串常量）比较的 AST 形状。
> 判据落到节点类型：`*ast.BinaryExpr`（`==`/`!=`）与 `*ast.SwitchStmt`/`*ast.CaseClause`，
> 一侧是 `SelectorExpr`（`Sel.Name` ∈ {`Name`, `ToolName`}），另一侧是字符串字面量/常量。
> **这一条才是 D19 的实质**："host 不看工具名"，而不是"host 里不能出现这些词"。
>
> **②字面量 denylist（辅，窄）**：只收**只可能是工具名、不可能是斜杠命令名**的标识符——
> `bash bash_output kill_bash bash_jobs read view_image write edit multiedit grep find
> webfetch websearch todo task task_output memory_search`。
> **不收 `mcp` 与 `terminal`**：`/mcp` 是**命令**（§4.3 的分派表必须写 `"mcp"`），
> `terminal` 是 §4.9 例子里的 `Kind`，二者都会误报；它们交给①的结构判据兜住
> （若真写成 `call.Name == "mcp"`，①照样红）。
> 不做子串匹配、不扫注释（`ast.BasicLit` 本就不含注释）。
> **常量处理**：`const terminalKind = "terminal"` 这类**无显式命名类型**的常量**照扫**；
> 只豁免 `*ast.ValueSpec.Type != nil && 类型名 != "string"` 的具名类型枚举
> （如 §6 的 `OpMCP Operation = "mcp"`）——它们不可能出现在①的比较里。
>
> **为什么不扫 `agentcore`**：`internal/agentcore/calldescription.go:49-64` 的
> `selfDescribingTools` 是**合法**的工具名清单（它是"哪些工具的 schema 不需要描述参数"的
> 跨工具策略，不是"按工具分支行为"）。把它算进来会让这条守卫从第一天就红。
> 守卫要守的是 **host 不得按工具分支**，所以范围就是 `agenthost`。

## 9. 测试策略与行为一致性

**现有测试分两份清单**：A 是直接依赖待迁私有状态的文件，B 是只需迁移 `NewModel`/`Options` 签名的文件。

**A. 直接依赖待迁私有状态的 21 个文件**：

```text
bridge_test.go, compact_test.go, compactstate_test.go,
resume_compaction_test.go, session_test.go, reload_test.go,
compaction_plan_sequence_test.go, new_test.go, resume_test.go,
promptqueue_test.go, skillargs_test.go, skillmcp_test.go, slash_test.go,
status_test.go, contextmeter_test.go, modelpicker_test.go, statuspanel_test.go,
resumehint_test.go, model_vim_test.go, subagent_jobs_test.go,
rebuildcard_test.go
```

每文件二选一：改为 Host 公开断言，或删除并由对应 golden 覆盖。**不得**为保留私有访问造 adapter。

**以下 3 个文件移出 A 清单**（实测不碰待迁的私有状态：`ask_test.go` 只碰 `m.ask`/`m.input`/
`m.running`；`input_test.go`、`transcript_content_test.go` 既不迁移字段也不调
`newRunSession`/`buildConfig`）。只需按 B 清单迁移签名：

```text
input_test.go, transcript_content_test.go, ask_test.go
```

**A 块共 22 个文件**（21 条既有 + `perf_test.go`）。`perf_test.go:60` 调 `newStreamHandler`
（`bridge.go:47`），翻译层 3b-i 搬进 `agenthost` 后必须改断言目标，所以它属 A 不属 B。
原 25 个里移出 3 个（`input_test.go`、`transcript_content_test.go`、`ask_test.go`）= 22。
**以本块列出的文件名为准。**

**尤其是 `ask_test.go`**：G06 的全部内容就是它的 15 条 `TestAskPanel*` + `TestAskViaChannelRoundTrip`。
若按 A 的"改为 Host 公开断言或删除"执行，G06 会被清零。所以 G06 必须在 P5/P6 各留一条常驻存在性
守卫（`-list '^TestAskPanel' | grep -c '^TestAskPanel'` 恒等于 15；**不要用 `wc -l`**——`-list` 会
多输出一行 `ok`，实测是 16 行）。**P2/P5/P6 三处**：每处都要 `grep -c '^TestAskPanel'` 恒等 15，**外加** `TestAskViaChannelRoundTrip` 的
`grep -qx`（P5/P6 也要，否则该用例被删也全绿）。

**B. 受 `NewModel` / `Options` 签名影响的 35 个文件**（实测；P3 3a0 必须一起迁移，否则测试包编译不过）：

```text
ask_test.go, banner_test.go, cardnav_test.go, compact_test.go,
compactioncard_nav_test.go, compactioncard_test.go, compactstate_test.go,
contextmeter_test.go, diag_test.go, input_test.go, model_test.go,
model_vim_test.go, modelpicker_test.go, new_test.go, perf_test.go,
promptqueue_test.go, rebuildcard_test.go, reload_test.go,
resume_compaction_test.go, resume_test.go, session_test.go, skillargs_test.go,
skillmcp_test.go, slash_test.go, spinner_test.go, status_test.go,
statusbar_test.go, statuspanel_test.go, subagent_jobs_test.go,
thinking_stream_test.go, toolcard_test.go, transcript_bench_test.go,
transcript_content_test.go, transcript_hostile_output_test.go, transcript_test.go
```

其中 `model_test.go:39`、`spinner_test.go:112`、`statusbar_test.go:14` 等直接用
`Options{Model:...}` / `Options{ThinkingLevel:...}` 构造——必须改传 `Spec` 或从 `Snapshot` 取。
迁移后加编译守卫：`go test -run '^$' ./internal/cli/tui/`（编译整个测试包、不跑测试）必须通过。

`bridge_test.go` 的翻译覆盖**搬到 `internal/agenthost`**（测 `agenthost.Event`），
`TestWaitForEvent` 删除（UI 另测 `waitHostEvent`）。

**golden 来源必须区分**

| 类别 | 来源 |
|---|---|
| 渲染（G02）、JSONL（G03）、旧 tea 消息序列 | 在**旧实现**上生成基线，人工审核 |
| 新契约帧（`RunStarted`/`RunID`/`QueueUpdate.Rev`/`Done.SaveWarning`/`Snapshot.Pending`） | **按契约手写**并经评审——旧实现没有这些 |

**固定输入**：`summaryProvider`（compact 成功）；新增失败/阻塞 provider；`queueScriptProvider` +
gated tool；多 chunk provider（固定 chunk 序列、合法/非法 JSON 参数、usage、error，并记录每次
`CompletionRequest`）。**归一化**：`run-1`/`call-1` 固定映射；时间戳置零；耗时只比存在性。

**统一命名 `TestG01_...` … `TestG23_...`**，两个例外：G12 只是「跑 repl 整包」、无同名单测；
G06 的产物是既有的 15 条 `TestAskPanel*` + `TestAskViaChannelRoundTrip`（改名会破坏「恒等 15」），
验收用计数而非前缀。
每阶段按前缀选取；防零匹配改为**逐 ID 存在性断言**（`for id in 01 02 …; go test ./internal/agenthost/ ./internal/cli/tui/ -list "^TestG${id}_" | grep -q "^TestG${id}_"`），
不要用 `grep -c '^TestG'`——那只数总数，丢一条、多一条都察觉不到。

| ID | 阶段/包 | 产物 | 比较粒度 |
|---|---|---|---|
| G01 | P3/agenthost | 事件流 | 完整序列 + payload；**逐帧**比 `TextDelta` 边界；`ThinkingDelta` 累计；`ToolStart.RawArgs`（截断后）；`ToolEnd`；`SubAgentProgress.Blocks`；`Done.SaveWarning`；**`ResponseMeta` 跨 run 不复用**（**前置**：夹具必须装配 compaction policy command，使 `PolicyCommand != ""`，否则两个都是 nil、"不同"必假）——连续两个 run 的 `cfg.ResponseMeta` 指针不同（`runtime.RunConfig` 只有 `ResponseMeta`；`Meta` 是 `provider.StreamConfig` 的字段，别写错），且第一个被 Reset 后第二个仍干净 |
| G02 | P3/tui | 渲染（**`internal/cli/tui`**） | 固定 width/theme/color；**三帧**：`OpPrompt`、`OpAutoCompact`、**`OpAttemptsBetween`**（断言 spinner 停、显示 `compactingStatusLine`、输入可打）：tool card、compaction card、**rebuild card 正文**、**reload 逐行摘要**、thinking、sub-agent blocks、**`/help` 的 `(source: ...)` 行**、`/resume` 列表一行（时间 · 项目 · 模型 · 首条 prompt）。**`Operation` 三帧**：fake Host 的 `Snapshot()` 依次返回 `OpPrompt` / `OpAutoCompact` / `OpAttemptsBetween`，第一帧写死 `Busy=true`/`Running=true`/`InputQueueable=true`/`Gate.Active=false`；第二帧 `OpAutoCompact` 写死 `Busy=true`/`Running=true`/`InputQueueable=true`/`Gate{Active:true,Automatic:true,Attempt:1}`；两帧只允许标签不同（"交互语义相同"由 G10 证明）；第三帧写死 `Operation=attempts-between`、`Busy=false`、`Running=false`、`InputQueueable=true`、`CompactOwnsKeyboard=true`、`Gate{Active:true, Automatic:false, Attempt:1, LastErr:"boom"}`，断言 spinner 停、显示 `compaction failed (attempt 1): boom (context left unchanged · Enter retries · Esc quits)`。**fake Host 用嵌入接口的最小写法**：`type fakeHost struct{ agenthost.Host; … }`——只覆写本用例实际调用的 `Snapshot`/`Commands`/`ListSessions`，未覆写的为 nil（误用即 panic，正好暴露越界）。另含 G08 的 UI 侧断言（`Done{Err:nil, SaveWarning:非nil}` → 显示 `Session save failed:` 且不报 run 失败）。**G02 只放 P3 能执行的内容**——投影切换与 picker 归 G18 |
| G03 | P3/agenthost | JSONL | 解析每行；**先生成旧→新 id 映射，再同时重写 id 与 parentId**，比较边集合；entry 顺序、role/content/stopReason/usage、`CoveredMessages`；第二次 compact 挂载点（`session/resume.go:117-140`） |
| G04 | P3/agenthost | usage/telemetry | `UsageInfo`（`Known`/`Measured` 真值表）+ `LastCompaction` + `TelemetryEvent` + **fold 累计**：同一会话两个 run 累加；`/new` `/resume` 后新 holder 归零重新累加 |
| G05 | P3/agenthost | 队列与门禁 | 移植 `promptqueue_test.go:104-126,199-253`；auto/manual compact 全分支；门禁期间入队；成功接续；`Done` 后 pop + `QueueUpdate`。**交错时序按线性化顺序断言两种合法序列**：现有夹具（`queueScriptProvider` + gated tool）只能稳定覆盖 "Submit 先"，证明不了 release 先的情形——用 `Spec.QueueBarrier`（§8 P1，生产 nil）在"Submit 已入队 / pop 尚未发生"两个相位插入同步点，分别固定：①Submit 先 → `[A]`→`[]`； ②release 先（`BarrierBeforeEnqueue` 阻塞到 pop 完成）→ 队列保持 `[]`、`Submit` 走 idle 分支返回 `SubmitStarted`、恰好一次 `RunStarted`、`Rev` 不变（不经过入队/出队）。**barrier 不得在锁内调用**（会死锁）；**报告结束接续**：idle 期一个报告在飞时 `Submit` → 返回 `SubmitQueued`，报告返回后队首被 pop 并发 `RunStarted`（`maybeResumeLocked`）。**`Cancel` 保留队列**（§11.4）：prompt 期 `Cancel` 后队列长度与 `Rev` 不变，随后 `Submit` 能接续（`Done` 后 pop + `RunStarted`） |
| G06 | P2+P3/tui | 交互往返 | **P2 段**：`TestAskPanel*` 15 条 + `TestAskViaChannelRoundTrip` + `question` → fake Prompter；**P3 段**：`waitAsk` 的重新武装（依赖 P3 的 `NewModel(ui, h, history, askCh)` 与 `Init`，P2 时还是 per-run `ch`，落不了地）。P3 段用专名 **`TestAskRearm`**（不以 `TestAskPanel` 开头，免得破坏恒等 15），P3 验收加 `-run '^TestAskRearm$'` 与 `-list` 守卫 |
| G07 | P3/agenthost | 关停 | 七组：①满通道 + 多生产者 + **"已 `Add` 但卡在 `select` 前"的 sender（test-only barrier）**（确认 `drop` 关闭后它退出、`close(events)` 不 panic）；②并发/重复 Close 同一 error；③**gated reload 三态**——释放前 Close 不完成、短 ctx 返回 `ErrCloseTimeout` 而 finalizer 仍在等、**调用方** ctx 到期后释放 reload、finalizer 最终完成 `closeDone`；④**`reporting` 归零**——用 `ReportBarrier("start")` 卡住一个 `/status` 报告，**Close 之前**（`reporting>0`、一个报告在飞）断言 idle 列的写方法返回 `ErrBusy`（**两类除外**：`Submit` → `SubmitQueued`，见 G05；只读 `Invoke`（`commandWrites=false`，如 `/models`、`/help`）照常）；再启动 `Close`，断言它不完成、**期间**同一批写方法改为 `ErrClosed`（`closing` 优先），报告结束后最终完成；⑤**`phaseAutoCompact` 相位**——自动压缩进行中 Close，断言同一个 `run.cancel` 被调用（provider/compact ctx 为 `Canceled`）、finalizer 完成、无第二个 run。⑥**`Close` 之后** `ResumeHint() == ResumeHintBeforeClose()`（夹具签名 `newStoreFixture(t) (*session.Store, string)`：每例 `t.TempDir()` + `t.Setenv("PIGO_HOME", …)`，**禁包级共享与 `t.Parallel`**；Close 后在本例目录内改写/移走会话文件再读，断言仍等于冻结值、不 panic）。⑦**关停后快照冻结**：用 test-only 钩子把 `/sh` 收尾卡在 `close(done)` **之前**（这样第 3 步真的会等它），`Close` 返回后断言 `Snapshot`/`Commands` 与 `Close` 前深等、`Operation` 不回退、不 panic；再补一组**grace 到期**：`ShellFinishBarrier` 拖过 `ShellGrace`、`JobShutdownBarrier("before")` 配一个**忽略 ctx 的** gated job（`subagent_jobs_test.go:48-80` 的 `inspectionProvider` 会在 `ctx.Done()` 时退出，`ShutdownAndWait` 先 cancel 就卡不住；必须用一份"只在测试显式释放后才返回" 的 provider）卡住 `ShutdownAndWait` 直到 `JobGrace` 到期——断言 `Close` 返回的 error `errors.Is(ErrCloseTimeout)`、仍正常返回（不 panic、不挂死），随后 `JobShutdownBarrier("after")` 释放夹具。`JobGrace`/`ShellGrace` 经 `Spec.Graces{Job, Shell}` 注入（零值=2s），不真实等待；`-race` |
| G08 | P3/agenthost | 保存失败（**`internal/agenthost`**） | 注入 persist 失败：`/new`/`/resume` 切换 + `PreviousSaveErr`；装配失败不切换；双失败只报装配失败；**run-end 失败 → `Done.SaveWarning` 非 nil 且 `Err` 为 nil**。UI 侧的 `Session save failed:` 文案断言在 G02（G08 不跑 UI）；**`ResumeHint`**（**用真实 `*session.Store` + 临时 `PIGO_HOME`**，fake 只用于失败注入例）：当前会话 persist 成功后非空、`persist` 失败分支不变；`/new` `/resume` 保存旧会话时**不**冻结旧 id；**无变化**（`curLeaf`/`persisted` 都没动）**不**冻结；**压缩分支** `persisted` 变小仍冻结 |
| G09 | P3/agenthost | 持久化原子性 | **前置**：host 必须**内联**这三步，不能调用 `cli.PersistCompactedContext(store *session.Store, ...)`（`persist.go:67`）——它收具体类型，窄接口传不进去，失败注入会失效。三条路径**不是并列可叠加**的分支（`session.go:708-734`）：①普通 tail 走 `AppendBranch`；②可附加 checkpoint 走 `AppendCompactedContext`；③只有 `AppendCompactedContext` 返回 `(appended=false, err=nil)` 才 fallback 到 `Save` + `LoadEntries` 重算游标。按**前置条件**分别构造三组：尾追加失败 / 可附加 checkpoint 失败 / 无 checkpoint 触发 `false,nil` 后 `Save` 失败；另加 `LoadEntries` 成功与失败两例。断言原子替换、游标不提前推进（`Save` 成功而 `LoadEntries` 失败时游标允许为空）、重试不重复追加、no-op 不产生新 id |
| G10 | P4/agenthost + P5/tui | 互斥矩阵（`TestG10_Matrix`/`TestG10_Slash` 在 agenthost；`TestG10_SkillBlocked` 在 tui） | 逐**方法** × 全部派生状态：idle / prompt / auto-compact / compact-attempt / attempts-between / **maintenance 按 6 个 kind 分列**（reload/auto-reload/rebuild/mcp/fetch/new-resume，不压成一列——`Cancel` 与 `Rebuild` 的取消语义按 kind 分叉）；**逐 slash 命令** × 四态（§4.3 两表每一行）；**两条不变式**：`maint.kind == maintCompactAttempt ⇒ gate.Active`、`attempts-between ⇒ Cancel() == false`；**`Running`/`InputQueueable`/`CompactOwnsKeyboard` 真值**：**5 态 + maintenance 6 kind 共 11 格**逐格断言——`Running` 只在 `{prompt, auto-compact}` 为 true、`InputQueueable` 在 `{idle, prompt, auto-compact, compact-attempt, attempts-between, auto-reload}` 为 true、`CompactOwnsKeyboard` 只在 `{compact-attempt, attempts-between}` 为 true；`idle` 下只有 `InputQueueable=true`；maintenance 的 6 个 kind 里 `auto-reload` 的 `InputQueueable=true`、其余 false；`Busy` 只在 `{prompt,auto-compact,compact-attempt,maintenance}` 为 true（**idle 与 attempts-between 为 false**，与 G02 第三帧的"spinner 停"一致）；**`Cancel` 按 kind 分叉**：rebuild 返回 true 且 `maint.cancel` 被调用，reload/auto-reload/mcp/fetch/new-resume 返回 false；**运行中经 `Invoke`**：`/model` 与 `/think` 断言 `desired`（即 `Snapshot.Pending`）已更新、`applied` 与当前 run 的 `CompletionRequest` 仍是旧代际、**下一次 run** 才切换（§4.7"为什么不是每 turn"）（覆盖 `commandLive → desired` 的写回路径，G16 只测直接 setter）；**idle 下 `/mcp x on`**：断言 `Snapshot.Tools` 含新工具（`toolsSnapshot` + `syncMCPTools` 两步都生效），再 `Submit` 一轮断言该轮 `CompletionRequest` 带上它（run 中 `SetMCP` 本就 `ErrBusy`）；**`/models fetch` 在 prompt 中必须被拒绝**（§4.3：`FetchModels` 在 run/尝试中 `ErrBusy`），断言返回 `ErrBusy`、`desired`/`applied` 均未变、无新 `CompletionRequest`；`/models fetch` 只在 idle 下成功并写 `desired.Fetched`（host 内部字段；`Snapshot.Pending` 只投影 ID/Provider/Protocol/Thinking/Budget，`Fetched` 无投影——这一格允许直接读 `h.desired`）；`/compact` 尝试中拒绝且不新增请求、两次之间恰好一次 retry；`/skill` **host 不拦截**（UI 是唯一防线）：`Invoke("/skill <known>")` 返回 `Prompt != ""`（REPL 语义）；两个压缩态的 UI 拒绝格由 **`TestG10_SkillBlocked`（P5，`internal/cli/tui`）** 覆盖（断言：不产生 prompt、`Submit` 计数 0、UI 本地提示 `command unavailable: <op> in progress`，`<op>` 取 `Snapshot.Operation`）。**`/sh` 在飞**：`Snapshot.ShellBusy=true`、`Busy` 不变、**idle/attempts-between/门禁期 + `/sh` 在飞**时 `Submit` 返回 `ErrBusy`、**prompt 期 + `/sh` 在飞**时 `Submit` 返回 `SubmitQueued`（队列 +1）（`ShellBusy` 是独立开关，**不**改 `InputQueueable` 的派生式；`startRunLocked` 的 `h.run != nil` 在前、`h.shell != nil` 在后）、`Close` 在 `ShellGrace` 内等到它退出（先 `cancel`）；`Close` 期间 `/sh` 不再登记（`runShell` 持锁复检 `closing`）；**`/sh` 结束接续**：prompt 期 `Submit` 入队 → `/sh` 在飞时 `Done` 的 pop 被 `h.shell != nil` 拒 → `/sh` 收尾的 `maybeResumeLocked` pop + `RunStarted`。另断言「无 activeRun 的 `/sh` 期直接 `Submit` = `ErrBusy`，队列长度/`Rev`/`desired` 均不变」。**usage 与 `/mcp` 反馈（表驱动）**：`/status foo` `/session foo` `/memory foo` `/perf foo` 各返回 usage 文案（`ok=true`、`err=nil`、`Text` 非空、不产生 run）；`/mcp nope on` → `mcp: unknown server` + 列表；`/mcp x bogus` → `mcp: unknown action`。 **`/sh` 在飞时的命令分类**：只读 `/help` `/models` `/status` `/jobs` 返回 `err=nil`（`commandWrites=false`）；**写命令 `/model` `/compact` `/trust` `/reload` 返回 `ErrBusy`**（`/trust` 在写栏）。 **`Gate.LastErr`**：compact-attempt 失败 → attempts-between 帧 `Attempt` **保持最后失败编号**且 `LastErr` 非空（`CompactionStart` 不清）；**进入**新 attempt 时 `Attempt++` 并清 `LastErr`（与 `retryCompaction` 的 `attempt++; lastErr=""` 一致） |
| G11 | P3/agenthost | 深拷贝 | 变异快照/事件不影响 host；**`ToolEnd.Details` 的内置 map/slice 递归复制**（排除 `DetailsShared`） |
| G12 | P5/repl | REPL 未波及 | `go test ./internal/cli/repl/` |
| G13 | P3/agenthost | 跨会话后台 | **锁现状**（`/new` `/resume` 后旧 job 的完成报告可被新会话消费；这是已登记的跨会话串话缺陷，issue 修复时**同步反转断言**）。**夹具**：`gatedChild`（复用 `internal/cli/tui/subagent_jobs_test.go:48-80` 的 gated job 写法）——先 `Start` 并等到 `SubAgentsSnapshot()` 出现该 live 行，再 `/new`/`/resume` 切换，然后释放 gate，**并在新会话里显式 `Submit` 一次**让 follow-up 被消费（完成报告只经 `GetFollowUpMessages` 拉取，不会主动推送）。断言：新会话的那一轮拿到旧 job 的完成报告（现状）、live 行切换期间不丢、最终退休（`len(items)` 归零）。**必须有 gate**，否则"恰好在切换后完成"的时序无法确定。 |
| G14 | P3/agenthost + tui | resume 上下文起点 + 切换 | **host 半（P3，`TestG14_ReplayStart`，`internal/agenthost`）**：replay 用完整 `History`；下一次请求只含 `MessagesSinceLastCompaction`；JSONL 只追加、父节点是原 active tip。**UI 半（P3，`TestG14_SwapSession`）**：**启动 resume**（`Spec.ResumeID` 非空）后首屏 transcript 已 replay、输入历史已播种；`/new` 后 transcript 清空、输入历史清空；`/resume` 后 transcript 按 `View.History` 重放（含 tool card）、输入历史被播种；`PreviousSaveErr != nil` 时显示 `Session save failed:` 且会话已切换 |
| G15 | P3+P4/agenthost | 自动 reload | 成功 → 新装配 + 继续 pending；失败 → notice + 旧配置 + 仍继续 pending；**`maintAutoReload` 期间 `Cancel` 返回 false 且 pending 不变**、无 `RunStarted`；期间再次 `Submit` 合并（不排第二条）；**reload 覆盖 pending**：pending model=A、磁盘 model=B → 最终请求为 B，失败分支保持 A。**分两段、两个测试名**：`TestG15_P3_AutoReload`（P3，成功/失败/`Cancel()==false`/`Submit` 合并，不依赖 P4）、`TestG15_P4_OverridePending`（P4，覆盖 pending，要 `SetModel`） |
| G16 | P4/agenthost | 配置生效（`TestG16_ConfigApply`） | `SetModel`/`SetThinking`/`FetchModels` 的 desired→applied 时序（`Fetched` 无 `Snapshot.Pending` 投影，这一格允许直接读 `h.desired`）；**代际口径**：run 期间的改动（`SetModel`/`SetThinking`）只更新 `desired` 与 `Snapshot.Pending`， **当前 run 保持旧 `applied`**；`buildConfig` 在**下一次 run 启动时**重算（§4.7"为什么不是每 turn"）， 所以断言口径是"`Done` 之后 `Snapshot.Model` 仍是旧值；**下一次 `Submit` 之后**变成新值"。 **不要**断言"下一 turn 生效"——那需要扩 `TurnUpdate`，本 spec 不做。**imagecap 用黑盒行为断言**（正反两条都要：只测拒绝会被"探针永远 false"的坏实现假阳性）：`view_image` 在 false 时返回含拒绝原因的单文本结果（`view_image_tool.go:83-102`）、true 时返回 `ImageContent`；`read` 用临时小 PNG，false 时无 `ImageContent`、true 时有（`read_tool.go:158-177`）。**这三格都必须在下一次 `Submit` 起的 run 内执行工具**（不是 idle 期直接调工具）——探针读 `h.applied`（§4.7 的 imagecap 探针段），而 `applied` 只在"装配完成"与"pump 在 `startRun` 前 `buildConfig` 后 Store"两处更新（§4.7 的 `applied` 装载点段）；idle 期 `SetModel` 只动 `desired`，探针**不变是预期**。 分别在 ①模型切换后对旧工具、②reload 替换后对新工具、③`/new`/`/resume` 后对新工具 各做一次 false→true 往返（`AttachImageCapability` 只 type-switch 这两个具体类型，`cli/run/run.go:518-529`，无法用 fake 观察探针调用）；按 Content 判别，**不能**按 error/`IsError`（两者都是 nil）。**复用已 Attach 的同一工具指针**：`buildConfig` 不重建工具，模型切换与 `/new` `/resume` 都仍是同一批 （`new.go:30-41` 回填 `opts.Tools = s.agentCtx.Tools`）；**reload 会换整套工具**（`reload.go:62-63` 取 `ReloadResult.Env.Tools`），新指针只能从 host 内部取。注意：从 registry 取回的是**同一个接口值** （`internal/agenttool/registry.go:82`），风险不是"指针不同"，而是 **3a 必须在 `applyReload` 里补 `run.AttachImageCapability`**——现状只被 `session.go:239` 调用一次，reload 后的新工具会是 "假定支持图片"的零值。`-race` |
| G17 | P4/agenthost | 投影（`TestG17_Projection`） | 每次 `items, v := SubAgentsSnapshot()` 后立即断言 `v == digest(items)`（digest 按固定顺序覆盖 ID/Desc/Activity/Tokens/全部 Blocks/StartedAt）；并发读写循环检测撕裂 |
| G18 | P4+P5/tui | TUI/Host 接线（**分阶段**） | `TestG18_Projection`（属 P5，`internal/cli/tui`）：同一份 `Commands()` 在最终版下剔除 REPL-only 并追加 `rebuild`/`memory`。P3 的「仍全量」基线另有专名 `TestVisibleCommands_P3Identity`，不在本项。`TestG18_Picker`（属 P4，**也在 `internal/cli/tui`**——它要断言渲染）：fake Host 断言选中后恰好一次 `SetModel(ctx,id)`，并渲染其 `SetResult.Text`/`Snapshot`（G16 只测 host 侧代际） |
| G19 | P4+P5/agenthost+tui | 技能/信任投影等价 | `TestG19_Host` 与 `TestG19_SkillDetail`（**P4，agenthost**）：`SkillRef.Hint == (*runtime.Skill).ParamHint()`、`TrustInfo` 三值 + 两夹具（`PIGO_HOME`=临时目录：无 `trust.json` → 空 store ②`Enabled=true,Found=false,Undecided`；预置坏 JSON → `NewManager` 失败 → `trust==nil` ①`Enabled=false,Found=false,Undecided`；**不要**把 `Enabled` 写成 `!Found`）。`TestG19_Render`（**P5，tui**）：`SkillParam.Syntax()` 与 runtime 逐参等价、渲染文本等价 |
| G20 | P4/agenthost | 报告正文 golden（`TestG20_ReportGolden`） | 四个报告**五份** golden（`PerfReport` 含 reset 变体）：`internal/agenthost/testdata/g20/{status,session,memory,perf,perf-reset}.golden`，**P3 删除旧实现前**从 `cli/status` / `tui/host.go:61-92 renderSession` / `cli/memstatus.RunMemory` / `cli/perfcmd` 抓取并人工审核。**禁止**在测试里直接调这四个包（那样比是恒真式）；`ListModels` 的 `Provider/Label` 补齐并入 `TestG18_Picker` |
| G21 | P7/agenthost | 工具交互面（`TestG21_Interact`） | **附着握手三格（H1/H2/H3）**：H1 工具调 `WaitAttached(ctx, 1s)`，测试在 `ToolStart` 之后 **200ms** 才附着 → 返回 `true` 且进入交互路径（`TestG21_AutoAttach`）；H2 不附着 → 返回 `false` 且 **elapsed ≥ d**（证明等满了 1s，不是立即降级）；**上界不设墙钟阈值**——实现若永久阻塞会撞 `-timeout`，比脆弱的"< 1.2s"更可靠；H3 测试在 `ToolStart` 回调里**同步**调 `AttachTool` → 断言不返回 `ErrNoSuchCall`（`TestG21_AttachRace`，守"登记先于 `ToolStart`"）；**工具交互面（`TestG21_Interact`）**： **框架无关性**：用两个**假的** Kind（`"alpha"`/`"beta"`）驱动，断言 host 对二者行为完全一致（不读 Kind、不读 Data）。断言：①`Attached()==false` 时 `Recv` **立刻** `ErrDetached`——用**语义**断言而非墙钟：`Recv(ctx)` 传入一个 **1 小时**的 deadline，若实现是"阻塞到 ctx 结束"则测试会挂到 `-timeout` 而不是绿； 正常实现应在此前返回（**不**断言具体毫秒数，避免调度抖动假红）。`Send` 不报错、不阻塞、不 panic（它会写槽，但**没人读**，所以不影响任何观察）；②附着后 `Send` 推 `Views`，**缓冲 1 + 覆盖**（连发 100 条，收端只见最新一条，`ToolViewFrame.Seq` 严格单调且由 host 分配）；③`Recv` 收到 `ToolInput`：附件是**进程内 channel，不做 JSON 编解码**，所以 `Data` 里的 `[]byte` **原样**出来（同一个底层数组内容，不是 base64 字符串）；`Data` 必须 JSON 可序列化只是为了 **将来**跨进程/日志可编码，本格不断言编码（那条另有一条 `json.Marshal` 单测）；④`Detach()` 返回后：`ToolAttachment.Send` → `ErrDetached`、`ToolSession.Send` → **no-op 且不 panic**（它没有返回值）、`Recv` → `ErrDetached`、`Views` 与 `Detached()` **都已关闭**（并发 `Detach`×3 + `att.End()` 一起调：`-race` 下不 panic 且各只关一次；**在 `Detach` 返回后立即再发 100 次 `Send` 也不得 panic**——这是"`once.Do` 包住整个关闭"的断言）；⑤重复附着 → `ErrAttached`；call 结束后附着 → `ErrNoSuchCall`；**`AttachTool` 与 `att.End()` 并发**（`-race` 循环 1000 次；`End()` 是执行器侧那个，不是 host 的 `ToolEnd` 事件处理）→ 要么 `ErrNoSuchCall`、要么得到一个会被立刻关闭的附件，**不得出现"附着成功但没人关"**；⑥**`onUpdate` 桥 + conflating 两格**：(a)**有屏障**（每次 partial 后先读走一帧再 emit 下一帧）→ 不认领 session 的工具 emit 3 次 ⇒ 收到 3 帧 `Kind==""`、`Seq` 严格递增 1,2,3；(b)**无屏障**（连发 3 次后一次性读）⇒ 只读到 **1 帧**，且是**第 3 次**的内容（断言 `Text` 与 Seq 都等于最后一次）——这格才是 conflating 的定义，别把它写成收 3 帧；一个**认领了**（`holder.Claimed()==true`）的工具 → host 不桥接（收到次数与它 `Send` 的次数一致，不翻倍）；再补一格：工具在**首个 `onUpdate` 之后**才取 session → 取 session 不认领，桥接照旧；直到工具首次 `Send` 之后才不再桥接（不丢内容、不翻倍）；⑦**emit 失败即撤登记**（`TestG21_PublishFail`，白盒；做法见表下注）：断言①`Execute` 没被调用；②`len(h.attachments)==0`；③被 stash 的附件 `views`/`detachedCh` 都已关闭；④结果 `IsError=true` 且文本含 `aborted before execution`。**不要**用"cancel run ctx"制造失败——那个不确定。⑧`Send` 在无读者时**不阻塞**：在**同一个 goroutine** 里连发 1000 条后继续往下执行——若它会阻塞， 测试直接挂到 `-timeout`（不用墙钟阈值）； |
| G22 | P7/agenthost + tui | 交互的降级与关停（`TestG22_Degrade` 在 agenthost；`TestG22_Render` 在 tui） | ①**无附件（三格，别混）**：(a) **不调 `ToolSessionFromContext`** 的普通工具 → **零额外等待**，`ToolEnd.Result` 含文本；(b) **调了但 `ok==false`**（不登记附件的路径）→ 立即走非交互、**零等待**、不 panic；(c) **拿到 session** 的工具 → `WaitAttached` 等满 `d` 后返回 `false`、走非交互路径，断言 **`elapsed ≥ d`**（证明等满了、不是立即降级）且结果仍完整；**上界不设墙钟阈值**（与 G21 H2 同口径：永久阻塞由 `-timeout` 兜住，比 `< d+200ms` 稳）。别把 (b)(c) 混成一格，也别写成"没有额外等待"——(c) 的等待是契约的一部分，只要求它**有界**；②**tui 的未知 Kind**：`TestG22_Render` 用 fake 消费者喂 `ToolView{Kind:"nope", Text:"hi"}`，断言渲染出 `"hi"`（契约要求降级，不得丢弃）；③**关停**：工具卡在 `Recv` 时 `Close` 必须完成——断言 `Close` 在预算内返回、工具 `Recv` 得到 `ErrDetached`、`Views` 关闭、无 goroutine 泄漏；④`AttachTool` 在 `closing` 时返回 `ErrClosed`；⑤**`ToolEnd` 到达时** `Views`/`Detached()` 已关闭、再 `AttachTool` 得 `ErrNoSuchCall` （这不是时序巧合：§4.9「接线」要求 `att.End()` 在 `ToolExecutionEndEvent` **之前**执行） |
| G23 | P3/agenthost | 接线（`TestG23_Wiring`） | ①`SessionStart` 分发 + 一次性 reminders 进首轮；②`UserPromptSubmit` 阻断 → `Notice` + `Done{Err}` 且不写会话；③`InstallSeams` 每 run 只装一次（一次工具调用只派发一次 hook）；④`/new` 后 `TodoReminders` 重建；⑤`SessionEnd`/`PreCompact`/插件观察链：每个 `AgentEvent` 先观察再翻译，手动 compact 也调（`AttachImageCapability` 的装配/reload 行为由 G16 覆盖，不在本条） |

**G21 ⑦ 的做法（表里写不下）**：**不要**用"cancel run ctx"制造 emit 失败——
`EventStream.Emit` 是 `select { case ch <- ev: return nil; case <-ctx.Done(): return ctx.Err() }`
（`event_stream.go:89-93`），两个 case 同时就绪时 Go **随机**选；pump 一直在 `DrainStream` 收，
所以 cancel 后有约一半概率走 `nil` 分支、`Execute` 照常被调用 → 断言①④ flaky。
确定性的白盒做法：

```go
// 测试内（同包）：b 是测试自己搭的 binding，calls 只放**一条**且工具能在 b.reg 查到并通过校验。
_, rc := h.buildConfig(b)                     // 只读构建，不启动 run
var stashed *toolCallAttachment
inner := rc.Batch.ToolExecutorConfig.OnToolCall
rc.Batch.ToolExecutorConfig.OnToolCall = func(c agentcore.AgentToolCall) agentcore.ToolCallAttachment {
    a := inner(c); stashed = a.(*toolCallAttachment); return a   // 同包测试可读 att.views
}
rc.Batch.ForceSequential = true               // 字段在 BatchConfig 上，不是 Runtime.RunConfig
boom := func(context.Context, agentcore.AgentEvent) error { return errors.New("boom") }
msgs, _ := agenttool.ExecuteToolCalls(ctx, rc.Batch, calls, boom)   // emit 必失败
```

**不要**改成走 `Submit` 的公开路径：`Spec` 没有覆盖 `OnToolCall` 的钩子（那 6 个 test-only 字段都是
其他用途），硬走公开路径只能自己发明注入方式，而 P1 明令不许发明。

**G07 ⑤ 进入 `phaseAutoCompact` 的五个前置**（表里写不下，单独列；只超阈值不够）：

1. `EstimateContextTokens > 16384`。32768 窗口、`ReserveTokens=16384`、`TriggerFraction=0.8` 时，
   `ExplainTrigger` 取三者最小：`32768-16384 = 16384` vs `round(32768×0.8) = 26214` → **16384**
   （`tokens.go:302-320`；`point := Budget-Reserve` 只在 fraction **更小**时才被替换）。
2. `FindCutPoint(..., KeepRecentTokens=20000).FirstKeptIndex > 0`——默认 `KeepRecentTokens=20000`，
   若 `FirstKeptIndex==0` 则 `compact.go:77-85` **不发摘要请求**、直接 no-op，可分流 provider 永远等不到。
3. 不能被 assistant 的 `Usage` 覆盖估算：`EstimateContextTokens` 优先用最后一条 assistant 的非零
   `Usage`（`tokens.go:170-201`）。首轮 assistant 必须**不填 `Usage`**，并断言 `LastUsageIndex == -1`。
4. `cfg.Compaction.Enabled == true` 且 `cfg.ContextWindow > 0`——`maybeAutoCompact` 首行就是这么
   守的（`loop.go:423-424`），两个条件都要。
5. plan 解析出的 `TriggerTokens`/`MaxInputTokens` 必须为 **0**——它们非 0 会把 `point` 压低
   （`tokens.go:247-248,302-303`），于是**在更早的 turn 就触发**、与夹具断言的 `16384` 不符；
   `MaxInputTokens` 还会缩小 Budget。
   这两个值是 `CompactionSettings` 的字段、由 `PlanCompaction` 从 model limits/config 解析，
   **不是 `Spec` 的字段**，注入方式要在夹具里写清（`Spec.ContextWindow=32768` 经
   `WithContextWindow` 进 plan，其余留零值）。

可行夹具：约 7000 token 的 user + **≥ 21000 token** 的 assistant（`Usage` 全零），合计 > 28000 > 16384；
assistant 必须**严格大于** `KeepRecentTokens=20000`，否则估算略低时 `FindCutPoint` 会一路退到 i=0、
`FirstKeptIndex==0` → `compact.go:77-85` no-op、摘要请求永不发出。**显式断言 `FirstKeptIndex > 0`**，
再以"摘要请求已进入"作为 Close 的同步点。

**固定环境**：`PIGO_HOME`/`PIGO_SKILLS_DIR`/cwd/skills/plugins/MCP/model registry/color/width 固定；
禁止真实网络、真实时间、真实 provider。

## 9.10 行为改动清单（有意为之）

> §4.9（P7）**不改变任何现有用户可见行为**：它只新增能力；`ToolUpdate` 从事件面删除，
> 但 TUI 此前就丢弃该帧（`model.go:658`），因此没有界面差异。这是内部变更（`internal/hostapi` 仍照常发出 `tool_update`），不构成对外破坏。

- **`/models fetch` 在 prompt 期改为 `ErrBusy`**：现状是允许的（`model.go:1614-1620` 明写
  `/models fetch|<provider>` "keep their command behavior"）。这是本次的主要收紧项。
- `Rebuild` 改为接收 `opCtx`（可取消）。
- **顺手修：`applyReload` 补 `run.AttachImageCapability`**。现状只在装配时调一次（`session.go:239-242`），
  reload 后的新工具 `ImagesSupported == nil` 即"假定支持"，纯文本模型会被塞图。这是**修复既有缺陷**，
  与 §2"不做"清单并列登记。
- **退出会阻塞**：现状 Ctrl+D 立即返回（`run.go:54-56` 只 cancel 不等）；改后有两处**有界**等待
  （`JobGrace` 2s + `ShellGrace` 2s，合计 4s），其余等待（run/maint/`sendWG`）无界；生产入口
  用 13s 的 ctx 兜底，到点返回 `ErrCloseTimeout` 但仍 exit 0。
- **`task` 的工具进度改为「每子轮重置 + 翻倍节流」**：`task` 的 `onUpdate` 在单个子轮内仍是累积全文（消费者按替换语义渲染），但进入下一子轮即重置，使实时卡片最后显示的文本与 `ToolEnd` 的最终报告一致，不再出现"看着 A+B、结束只剩 B"的收缩；输出按字节翻倍阈值节流（首帧、之后每翻倍一次、子轮结束强制刷新），长回答总写入量从 O(N²) 降到 O(N)。
- **工具进度契约写明为替换式累积**：`internal/hostapi` 的 `tool_update`、SDK 的 `ToolExecutionUpdateEvent` 与 `onUpdate` 文档都明确 `result` 是截至当前时刻的完整可渲染状态（不是增量），外部消费者必须替换而不是追加。
- **工具执行器补齐两处边界**：`OnToolCall` 返回 typed-nil 实现按无附件处理（不再让接口非 nil 判定通过后在 `Wrap` 处 panic）；`ToolExecutionStartEvent` 发布失败时仍运行 `AfterToolCall`，保持与已执行的 `PreToolCall` 成对（但不发孤立的 `ToolExecutionEndEvent`）。
- **host 关闭时释放当前一代资源**：`Close` 的 finalizer 在子 Agent 任务退出后、快照冻结前关闭当前 `plugins`/`mcp`/`memstore`；此前 `/reload` 关闭的是旧一代，驱动层的 defer 只知道首代，当前一代会泄漏。
- **maintenance 期输入由"静默丢弃"改为 host 返回 `ErrBusy`**：现状 `model.go:1483` 在
  `m.running && m.runCh == nil` 时直接 return（连 `/exit` `/help` 一起吞）。改后由 `Snapshot.InputQueueable && !Snapshot.ShellBusy` 决定**纯 prompt** 交给 host 还是本地丢弃（后者**不清空草稿**、提示 `<op> in progress`）；
  **斜杠命令与 `/help` 在任何状态下都转给 `Invoke`**，由 host 回 `ErrBusy`，UI 提示；`/exit` `/quit` 仍由 UI 直接退出，
  其它被 host 拒的斜杠命令由 UI 显示 `command unavailable: <op> in progress`。
- **`/sh` 在飞期间只拦写命令**：现状 `/sh` 在前端 goroutine 同步执行（最长 2min 整段 UI 冻结），
  期间所有按键都不经过 host；改后 `/sh` 在 host 后台跑，读命令（`/help` `/models` `/status`
  等）照常可用，写命令返回 `ErrBusy`。
- **compact-attempt 期（尝试在飞）的输入由"丢弃"改为"入队"**：现状在**按键层**就吞掉了——
  `compactingOwnsKeyboard()` 为真时 `handleCompactingKey`（`compactstate.go:169-173`，仅 `compactAttemptInFlight` 时）对除
  `ctrl+d/ctrl+c/esc/enter` 外的按键直接 return，composer 连字符都收不到。改后 composer **解冻**，
  输入入队（`CompactOwnsKeyboard` 仍控制方向键归属）。**UI 两半都要测**（G02）：
  maintenance 期 `Snapshot{InputQueueable:false}` 时输入后草稿仍在、`Submit` 调用数为 0；
  compact-attempt 期 `Snapshot{InputQueueable:true}` 时字符能进 composer。
- **`/perf` `/status` `/session` `/memory` 的多余参数由"被忽略"改为 usage 拒绝**：现状
  `model.go:1668,1695,1714` 直接忽略参数（`perfcmd.go:41-43` 只借参数识别 `reset`）；改后
  `/status foo` 变成一条 usage 文案。属有意收紧。
- **`/mcp <name> [on|off|toggle]` 由 host 解析**：现状 `ApplyMCPCommand` 自己解析
  （`cli/prompts/skillmcp.go:129-163`），host 版必须给出同样三种反馈（启用/禁用/未知 server 列表），
  否则是同一条命令两套文案。

## 10. 文档更新

- `cmd/pigo/main.go`（**只做 Spec 装配**；`askCh` 在 `Run` 内创建，main 不接触）、
  `internal/cli/tui/run.go`（`Run(ui, spec)`、
  `withDiag` + `Install(nil)`、显式 Close、hint 顺序）、`internal/cli/tui/options.go`（字段瘦身）。
- 新增文件 `internal/cli/tui/prompter.go`、`internal/agenthost/` 的包级文档，以及 agenthost 对
  `cli.Host`（27 方法）的适配说明。
- **`commandLive` 的 desired/applied 边界与回写规则**（每命令临时对象、delta 提交、Plan 不写回）。
- `Host.Invoke` 的"每命令临时 `commandLive` + baseline diff + delta 提交"语义（P3 起是除 `/new` `/resume` `/exit` `/quit` 外唯一执行路径），
  以及两张表：`commandWrites`（只判"会不会写 host 状态"，供 `reporting>0` 降级）与
  `compactingAllows`（slash 四态准入），以及 `invokeGate` 的 resolve 前门禁。
- **命令目录的缓存生命周期**：`commandCatalog` 在装配/`/new`/`/resume`/`reload` **成功后**于
  **锁外**一次性构建（纯值，逐条目容错，坏条目 `diag.Diagf` 跳过），再在切绑定的同一 `stateMu`
  临界区内安装与发布。`Invoke` 只重建内存注册表。**目录与绑定在同一次发布里切换**（不存在"目录是新代、绑定是旧代"的中间态）。
- **P3→P5 的 `visibleCommands` 行为切换**：P3 是恒等版（全量），P5 换成"过滤 + 追加
  `rebuild`/`memory`"。断言分两处：**`TestVisibleCommands_P3Identity`**（P3 全量）、
  **`TestG18_Projection`**（P5 过滤），外加 P5 的 `TestVisibleCommands`；**不是 G02，也不是 G10**
  （G02 只放 P3 可执行的渲染，G10 的 host 半是互斥矩阵（tui 半是 `TestG10_SkillBlocked`，P5））。
- **`cli/sessionlist.go` 的 `DescribeSession`** 与 resume picker 的 DTO 适配。
- P5 投影与 `TierLabel`/`SourceLabel`、`Outcome.Action`、P6 allow-set + `layers_test.go`、§9 golden 维护说明。
- **CHANGELOG 要覆盖 §9.10 的全部条目**（含 `/sh` 只拦写命令、`/mcp` 的 host 解析）；
  另需在文档里写明 `askCh` 容量 4 与 `txq` 上限 256：`/models fetch` 收紧、`Rebuild` 收 `opCtx`、maintenance 期
  输入改为可见 `ErrBusy`、compact-attempt 期输入改为入队、退出会阻塞、`applyReload` 补 imagecap。
- **`CHANGELOG.md`**：P5 是用户可见的命令面变化，需一条记录。
- `docs/harness-capability-matrix.md`（标明 REPL 未迁移）、`AGENTS.md` layout 表。
- 为既有缺陷各开 issue：jobs 跨会话串话、TUI 无交互式 trust 确认、`contextWindowKnown` 的 fallback 失真
  （该谓词仍被 `statuspanel.go:305` 调用（`:536-541` 定义）；P4 把它改读 `Snapshot.Model.Budget` 后即可删除，issue 需注明"仅对 REPL/未迁移路径成立"）。
  其中「TUI 无交互式 trust 确认」**已修复（host 标准接口 P2）**，见
  `tasks/spec-host-standard-interface.md` P2 / `internal/cli/tui/permission.go` 的
  `channelApprover`（实现 `agenthost.Approver`）交互式权限确认弹层，不再需要开 issue；jobs 串话与 `contextWindowKnown` 两项仍按本文开 issue。
- README **需要更新**：P5 改变 TUI 的命令可见面——`/help` 与补全不再列出
  `/fork /clone /tree /rewind /export /import /copy /dream /goal /btw`，输入它们报
  `"unsupported in the TUI"`。这是用户可见变化（无新增功能）。注意 `README.md:551` 附近是**一段散文**
  （不是表格），核对范围写"该段 + 命令文档"。**不要**去断言 README 的 REPL 命令清单里必须有
  `/dream` `/goal` `/btw`——实测那一段是 REPL 命令表、本来就没有这三条（只在别处顺带提及），
  照那个写法会把正确内容改错。改为"在 TUI 章节补一句与 REPL 的差异"。

## 11. 已定案

1. 自动 reload 失败**仍继续** pending；`maintAutoReload` 不可取消，`Cancel` 返回 false。
2. `Outcome` 不携带 `tea.Cmd` 或任何具体 UI 动作（UI 动作在前端拦截）；`Action bool` 仅表示
   `SlashAction` 的分类，不是 UI 指令。
3. `Snapshot` 走 atomic 发布（**MCP 在变化点重新发布**，不在 `Snapshot()` 里采样）；
   **`SubAgentsSnapshot`（jobs）调用时采样**。
4. `Cancel` 保留队列并允许接续；`Close` 丢弃队列并禁止接续。
5. `RunID` 在**启动 pump 的同一临界区**内分配；`SubmitQueued`/`SubmitAwaitingReload` 返回空；`RunStarted` 由 pump 首发。分配点**唯一**（`startRunLocked`）；到达它的六条路径：`Submit` 的 idle 分支、`Done` 后 pop、auto-reload 完成后、compact 成功后接续、`withReport` 归零时的 `maybeResumeLocked`、**`/sh` 收尾的 `maybeResumeLocked`**。（`invokeGate` 的 `release` 是空操作；将来若要接续，必须调 `maybeResumeLocked`，不得自行 `startRunLocked`。）
6. sub-agent：run 内事件 + 同 registry 投影；不为 `Desc` 变化单列测试。
7. 互斥用 run/maint 正交状态：maintenance 时写操作 `ErrBusy`、`Submit` `ErrBusy`；两个例外——
   `maintAutoReload` 时 `Submit` 合并进 pending，`maintRebuild` 时 `Cancel` 返回 true 并取消。
   auto-compact 继承 prompt 语义。
8. reload 覆盖 pending 的同名字段。
9. `Done` 只界定 run，不界定通道。
10. `askCh` 永不关闭。
11. `/rebuild` 与 `/memory` 是 TUI-only 命令元数据，不写入共享注册表。
12. `configGen` 删除；每次 `buildConfig` 重算 plan。
13. `desired`/`applied` 的 `Plan` **可能**带着构造时分配的 `ResponseMeta`（`compaction_plan.go:199-205`
    在 `PolicyCommand != ""` 时无条件填）；`buildConfig` 在值拷贝后**强制置 nil**，run-local meta 在
    `AttachCompaction` 之前建立，绝不从快照带出。
14. `Close` 期间的 session 事件可丢，最终状态以 `closeErr` + 完成后的 `Snapshot` 为准。

## 附录 A：实测依赖与规模

| 项 | 实测 |
|---|---|
| `runSession` | 32 字段 / 41 方法 |
| `cli.Host` 接口 / `tui/host.go` 实现 | **27** / **28**（多一个私有 `renderSession`） |
| 非测试 `m.session.` | **46**（`grep -o`；`run.go:77` 一行两次） |
| 直接 internal imports | **23**（`go list .Imports`；`cli/config` 仅测试） |
| `compaction.EstimateContextTokens` | **4 处调用**（`contextmeter.go:88,138`、`host.go:69`、`session.go:523`）；`contextmeter.go` 内**另有 2 处注释**（`:13,39`） |
| `m.session.store` | **5**（`run.go:77`、`resume.go:190,219,251`、`new.go:65`） |
| TUI 测试 | 49 文件 / 12991 行 |
| `TestAskPanel*` | **15** 条（`-list` 输出 16 行，含末尾 `ok`） |
| `line == "/<cmd>"` | `model.go` **14 行 / 15 次比较**（`1598-1813`；`:1618` 一行两次）+ `compactstate.go:200` |
| `cli/prompts` 引用 | 12 个不同符号 |
| `LiveConfig` 字段 | **12**（见 §4.7 映射表） |

**23 个直接 internal imports**：

```text
agentcore, agenttool, builtinskills, cli, cli/headless, cli/memstatus,
cli/perfcmd, cli/prompts, cli/run, cli/status, cli/ui, compaction, diag,
hooks, mcp, memory, perf, plugin, provider, runtime, selfupdate, session, trust
```

> 复现：`go list -f '{{join .Imports "\n"}}' ./internal/cli/tui | grep pigo/internal | sed 's|.*pigo/||' | sort`
> 与 `grep -rho 'm\.session\.' $(ls internal/cli/tui/*.go | grep -v _test) | wc -l`。
> 说明：`newStreamHandler` 在 `bridge.go:47`；`Blocks` 是 `[]SubAgentBlock`；`rawToolArgs` 返回 `string`；
> `persisted` 是 `int`；`SkillParam.Rest` 是 `bool`；`/effect` 是 `/think` 别名；`/compact` 两次尝试之间允许
> retry；`/skill` 只操作 UI 草稿；`/rebuild` 特判在 `model.go:1794`（未注册）；
> `compaction.Settings` 应为 `compaction.CompactionSettings`。
