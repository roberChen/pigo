# TUI / Host 单进程解耦方案

> 状态：draft（评审用）。范围**只做单进程**：不引入跨进程传输、不合并 `hostserver`、不改动 REPL / headless /
> `hostserver` / `cli.Host`。目标是把 `internal/cli/tui` 从"装配者 + 执行者 + 持久化者 + 渲染者"降为"纯 UI"，
> 中间隔一层 `internal/agenthost`。
>
> 与 `tasks/spec-tui-core-split.md` 的关系：那份文档假定合并 hostserver、可序列化信封、进程内 chan → socket 演进、
> 多 attach / owner-observer / 会话级 Seq。本方案在其基础上**砍掉跨进程相关全部内容**，事件直接复用
> `agentcore.AgentEvent`，命令用具名方法而非信封。旧文档已在头部标记为 superseded。

**修订记录**

| 版本 | 变更 | 本文基线（实测） |
|---|---|---|
| v1 | 初稿 | `runSession` 33 字段 / 43 方法；15 处拦截；58 处 `m.session.`；25 个 internal 包；测试 16 文件 4509 行 |
| v2 | 移除 `/remote-control`（`e7240d9`，-3230 行）后重新校准；修正 `/copy` 不在 TUI 的事实；补充"注册了但静默失效"的命令清单 | **32 字段 / 41 方法；14 处拦截；44 处 `m.session.`；24 个 internal 包；测试 15 文件 4360 行** |
| v3 | **重排阶段**：发现 pump 是事件流唯一生产者、asker 在 pump 处注入，故"执行"不能与"状态"分开搬，且 `Prompter` 须先落地。合并原 P2+P6 为新 P3，原 P5 提前为新 P2；`Prompter` 去掉无实现者的 `Confirm`；补 `ResumeHint` 与 `cli/prompts` 符号级拆分 | 同上（代码未变） |

`/remote-control`（局域网 WebSocket 镜像 + 手机端确认）已从代码库删除，原因见提交 `e7240d9`：
它是第三套不共享的协议、把监听器生命周期塞进 UI，且会迫使本次拆分先决定"网络面属于谁"。
其 PRD/SPEC 保留在 `tasks/{prd,spec}-remote-control.md` 作为设计记录，已标注"已移除"。
对本次拆分的直接影响：`Prompter` 只保留 `Ask`——原本唯一需要"确认"语义的正是这个功能，
去掉它之后 TUI 再没有任何 `BeforeToolCall` 安装点（TUI 从来没有终端确认门，见 §6 P3 的说明）。

## 1. 问题陈述

单进程下 TUI **就是** host。`runSession`（`internal/cli/tui/session.go`，32 个字段、41 个方法）同时承担：

1. 会话装配（`buildConfig` 组 `runtime.RunConfig`）；
2. 执行（pump + `DrainStream`）；
3. 持久化（`persist` → `AppendBranch` / `PersistCompactedContext`）；
4. 配置域（`live` / `mcp` / `trust` / `dispatcher` / `jobs` / `schedule` / `reminders`）；
5. 实现 `cli.Host`（27 个访问器，只为 `/status` 之类读状态）。

真正的耦合不是"TUI 调了 host 的方法"，而是 **UI goroutine 直接读写 host 状态**：

| 耦合点 | 位置 | 后果 |
|---|---|---|
| `m.session.persist()` | `model.go:888`、`model.go:966` | UI 线程写盘；正确性只靠"pump 已结束"的注释约定 |
| `m.session.agentCtx.Messages` | `model.go:1680`、`model.go:1723` | UI 线程读模型上下文 |
| `m.session.live.ContextWindow` | `contextmeter.go:237` | UI 自行参与预算判断 |
| `m.session.mcp` / `syncMCPTools()` | `model.go:835` | UI 触发 MCP 重连 |
| `m.session.jobs.LiveSnapshot()` | `subagent_jobs.go:21` | UI 轮询 host 注册表 |
| `questionAskedMsg{reply chan}` | `ask.go:380` | host 反向请求直接塞进 tea 通道 |
| 14 处 `if line == "/xxx"` | `model.go:1598–1813` | 命令解析与业务执行散在 UI |

实测：非测试代码中 `m.session.` 出现 **44** 次；`internal/cli/tui` 引入 **24** 个 internal 包，
其中 `runtime`(14)、`cli`(13)、`provider`(11)、`mcp`(8)、`session`(7)、`run`(7)、`prompts`(7) 都是 harness 或状态包。
完整清单见附录 A。

## 2. 范围

**做**

- 新建 `internal/agenthost`，持有会话状态、执行、持久化、配置域、命令分派。
- TUI 只保留输入、渲染、弹层、剪贴板、本地图片、客户端 perf。
- 事件复用 `agentcore.AgentEvent`；反向请求走 `Prompter` 接口。

**不做（明确排除）**

- 恢复 `/remote-control`（已删除，见上方修订记录）。
- 跨进程 / socket / 多 attach / owner-observer / 会话级 Seq。
- `hostserver` 的合并；`hostapi` 的修改。
- REPL / headless / `cli.Host` 的演进（`cli.Host` 保留给 REPL，TUI 不再实现它）。
- `cli/run` 物理搬包（它作为 agenthost 的下层装配库复用）。
- 新增 TUI 功能（`/goal` `/btw` `/fork` 等仍不在 TUI 提供）。

## 3. 目标架构

```text
cmd/pigo
  ├─ run.SetupEnv(...)                         装配（不变）
  ├─ agenthost.New(agenthost.Spec{...}, prompter)   ← Host 拥有会话
  └─ tui.Run(tui.Options{...}, h)               ← UI 只拿接口
```

```text
┌──────────────────────────────────────────────────────┐
│ internal/cli/tui —— 纯 UI                            │
│  Model / transcript / 弹层 / 输入 / 剪贴板 / 客户端 perf │
│  只依赖 agenthost 接口 + agentcore 值类型               │
└──────────────┬───────────────────────────────────────┘
               │ ① 命令：具名方法，tea.Cmd 内同步调用
               │ ② 事件：<-chan agentcore.AgentEvent，单向
               │ ③ 反向请求：Prompter，阻塞等答复
┌──────────────▼───────────────────────────────────────┐
│ internal/agenthost —— 会话 · 执行 · 持久化 · 配置 · 命令 │
│  拥有 agentCtx / live / store / mcp / jobs / trust…    │
└──────────────┬───────────────────────────────────────┘
               │ 复用，不复制
   runtime · cli/run · provider · session · hooks · mcp
   memory · plugin · trust · compaction · cli/{status,memstatus,perfcmd}
```

原则：**Host 拥有状态，UI 拥有渲染**。UI 拿到的只有值类型快照与事件。

## 4. 三个契约

### 4.1 命令面 `agenthost.Host`

```go
type Host interface {
	// 只读投影：全部是值，UI 拿到即可渲染，不需要再持有 harness 类型
	Snapshot() Snapshot
	StatusReport() string
	SessionReport() string
	MemoryReport() string
	ResumeHint() string
	LiveSubAgents() []SubAgentSnapshot
	Jobs() []JobInfo

	// 会话生命周期
	Prompt(ctx context.Context, content agentcore.ContentList, text string) (PromptResult, error)
	Cancel() bool
	NewSession(ctx context.Context) (Snapshot, error)
	Resume(ctx context.Context, id string) (Snapshot, error)
	ListSessions(ctx context.Context, limit int) ([]SessionSummary, error)
	Close() error

	// 维护
	Compact(ctx context.Context) (CompactResult, error)
	Rebuild(ctx context.Context) (RebuildResult, error)
	Reload(ctx context.Context) (ReloadResult, error)

	// 配置
	SetModel(ctx context.Context, id string) (Snapshot, error)
	SetThinking(ctx context.Context, level agentcore.ThinkingLevel) (Snapshot, error)
	ListModels(ctx context.Context) ([]ModelChoice, error)
	ListSkills() []SkillInfo
	SelectSkills(items []SkillSelection) (Snapshot, error)
	ListMCP() []ServerStatus
	SetMCP(ctx context.Context, name string, on bool) (Snapshot, error)

	// 命令
	Commands() []CommandInfo
	Invoke(ctx context.Context, line string) (Outcome, error)

	// 事件
	Events() <-chan agentcore.AgentEvent
}
```

### 4.2 事件面：复用 `agentcore.AgentEvent`

不新增事件类型。TUI 现有的 `bridge.go:37 newStreamHandler` 已经在做 `AgentEvent → tea.Msg` 的翻译，
只需把来源从"本地 pump"改成 `host.Events()`：

```go
for ev := range host.Events() {
	switch e := ev.(type) {
	case agentcore.MessageUpdateEvent:      // 仅思考增量
	case agentcore.ToolExecutionStartEvent:
	case agentcore.ToolExecutionUpdateEvent:
	case agentcore.ToolExecutionEndEvent:
	case agentcore.TurnEndEvent:            // TUI 走 OnTurnEnd 语义
	case agentcore.CompactionEvent:
	case agentcore.SubAgentProgressEvent:
	case agentcore.SubAgentEndEvent:
	case agentcore.TelemetryEvent:
	}
}
```

**为什么可行**：该类型已是 sealed interface（`agentcore/event.go`）、纯数据、四种驱动共用。复用它是本方案
最大的简化——不新增协议，不写 round-trip 测试，不维护映射表。

命令的完成（reload / compact / rebuild）**不进事件流**：它们是同步返回值，UI 在 `tea.Cmd` 里调用后回一个
`reloadDoneMsg` / `compactDoneMsg` / `rebuildDoneMsg`，与现状一致。

### 4.3 反向请求面 `agenthost.Prompter`

```go
type Prompter interface {
	// Ask 阻塞至用户答复或 ctx 结束（question 工具）
	Ask(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error)
}
```

只有一个方法，是刻意的：目前 host 需要问人的场景只有 `question` 工具一种。工具权限确认
（`BeforeToolCall`）在 TUI 里从来没有安装过——`session.go` 的注释写明"the TUI has no stdin prompt
to confirm side-effect tool calls on"，副作用工具按启动时的 trust 直接执行。原先唯一用过这条路径的
`/remote-control` 已删除（见修订记录）。

因此**不预先加入 `Confirm`**：没有实现者的接口方法会在评审里被合理质疑，而将来要加也只是给
`Prompter` 增加一个方法（实现者只有 TUI 一个，改动可控）。若未来要给 TUI 补上权限门，那是独立任务，
本方案只在 §6 P3 把它记为既有缺口。

注入方式：P2 先在 `tui/prompter.go` 里把现有 `askViaChannel` 包成类型（仍在 UI 内）；
P3 搬迁时改为构造期传给 `agenthost.New(spec, prompter)`。两种形态下内部都是"msg + reply channel"，
tea 不外泄。

### 4.4 快照 DTO

```go
type Snapshot struct {
	Session   SessionInfo      // ID / Cwd / CreatedAt / UpdatedAt / Exists / IsSubAgent
	Model     ModelInfo        // ID / Provider / Protocol / Thinking
	Budget    BudgetInfo       // ContextWindow / InputBudget / TriggerPoint / TriggerSource
	Usage     UsageInfo        // Used / Provider / Appended / Streaming / Compactions
	Tools     []ToolInfo
	Skills    []SkillInfo
	MCP       []ServerStatus
	Trust     TrustInfo
	Running   bool
	Operation string           // prompt / compact / rebuild / reload / ...
}
```

约束：所有 DTO 为纯值类型，不含指向 host 内部状态的指针，`agentcore.MessageList` 作为值使用。
这一条是为将来可能的跨进程留门（那时只加编解码，不改契约），但**本方案不实现跨进程**。

## 5. 关键决策

| # | 决策 | 理由 | 否决的替代方案 |
|---|---|---|---|
| D1 | 命令用具名方法，不用 `Request{Kind, json.RawMessage}` | 进程内无序列化收益；具名 Result 类型安全；信封会立刻带来断言与 round-trip 成本 | 旧 spec 的信封协议（其价值在 socket，已被排除） |
| D2 | 事件走 channel，反向请求走接口 | 方向相反：事件 1→N 不等待，Ask 1→1 必须等。混在一条流会重演 `questionAskedMsg` 塞 tea 通道的扭曲 | 统一信封 + correlation id |
| D3 | 复用 `agentcore.AgentEvent` | 已是 sealed、纯数据、四驱动共用；TUI 已有翻译层 | 新 `agenthost.Event`（重复造） |
| D4 | `persist` 下沉，绑定在 `Prompt` 返回前 | 消掉 UI 对 `store` 的 5 处引用；正确性不再依赖注释约定 | 保留 `Persist()` 让 UI 调（状态所有权仍在 UI） |
| D5 | `/status` `/session` `/memory` 由 host 生成文本 | 三个报告已有独立渲染器，不必在 UI 里重写；UI 因此不碰 `memstore`/`agentCtx`。`cli/memstatus.RunMemory` 只收原始值，可直接复用；`cli/status.RunStatus` 目前收 `cli.Host`，需按 P3 改造 | UI 侧读快照自行渲染（逻辑重复两份） |
| D6 | 只在 `agenthost` 与 `tui` 之间划界，不搬 `cli/run` | `cli/run` 已被四端使用，物理搬包是另一件事，会放大本方案的失败面 | 新建中性 `internal/harness`（超出本次范围） |

## 6. 分阶段实施

依赖关系：

```text
P1 契约骨架 ──► P2 Prompter 接线 ──► P3 搬迁 ──┬─► P4 读侧收窄 ──┐
   (纯新增)        (小，仍在 UI 内)   (状态+执行)  └─► P5 命令下沉 ──┴─► P6 清理+守卫
```

P4 与 P5 可并行。每阶段独立提交、独立验收、独立回滚。

**为什么这个顺序不能再改**（三个实测约束）：

1. `pump` 是事件流的**唯一生产者**（`bridge.go:129`：`StartRun` + `DrainStream` + `perf.RunEnd`），
   而它需要 `buildConfig()`（装配）与 `persist()`（收尾）。**执行无法与状态分开搬**——分开就意味着
   UI 要么拿到 `runtime.RunConfig`（泄露 harness 类型），要么调用过渡期的 `Persist()`（状态所有权又回到 UI）。
2. asker 是在 pump 处注入的（`bridge.go:170`：`WithAskUser(ctx, askViaChannel(ch))`）。pump 一旦进 host，
   它就必须通过接口拿 asker，所以 **`Prompter` 必须先于搬迁存在**。
3. 因此 P2 只做"把 `askViaChannel` 收成接口并在原地注入"，P3 才能在搬 pump 的同时不引入 tea 依赖。

### P1 契约骨架（纯新增，零接线）

**目标**：把接口与 DTO 落到纸面并编译通过，无人 import。

**新增**

```text
internal/agenthost/host.go       Host 接口
internal/agenthost/prompt.go     Prompter（Ask）
internal/agenthost/snapshot.go   Snapshot 及全部投影 DTO
internal/agenthost/outcome.go    Outcome / Picker / CommandInfo
internal/agenthost/errors.go     CodeBusy / CodeUnavailable / ...
internal/agenthost/spec.go       Spec（cmd/pigo 传入的装配参数）
```

**`Spec` 与 `tui.Options` 的拆分**：`cmd/pigo` 现在给 `tui.Options` 传 20 个字段，其中 18 个属于 harness：

| 归属 | 字段 |
|---|---|
| `agenthost.Spec` | Model / ProviderName / Provider / BaseURL / APIKey / Protocol / ThinkingLevel / Tools / SysPrompt / ResumeID / Approve / Skills / Plugins / MCP / ConfigPrompts / CliPrompts / NoPromptTemplates / Reloader |
| `tui.Options` | Version（banner）/ InitialInput（composer 预填）/ Host |

**验收**

```bash
go build ./...
go test ./internal/agenthost/          # DTO 深拷贝 + JSON round-trip + 错误码文本
grep -rn '"internal/agenthost"' internal/ --include=*.go | grep -v 'internal/agenthost/'   # 必须为空
```

**为何不断功能**：无接线，删目录即回滚。
**风险**：无。成本是接口签名会在 P3–P5 微调，这是预期内的。

### P2 Prompter 接线（小步，仍在 UI 内）

**目标**：把 `askViaChannel` 从"bridge 内部临时构造"变成"经接口注入"，为 P3 铺路。

**改动**

- `runSession` 增加一个 `prompter Prompter` 字段（`tui` 包的私有小接口或直接用 `agenthost.Prompter`）。
- `startRun` 在创建 `ch` 之后设置 `s.prompter = &channelPrompter{ch: ch}`，然后把
  `pump(WithAskUser(ctx, askViaChannel(ch)), …)` 改成 `pump(WithAskUser(ctx, s.prompter.Ask), …)`。
- `channelPrompter`（新文件 `tui/prompter.go`）就是原来的 `askViaChannel` 逻辑，只是包成类型。
- run 结束时清空 `s.prompter`，避免指向已关闭的 channel。

**验收**

```bash
go test ./internal/cli/tui/ -run 'TestAsk'
grep -n "askViaChannel" internal/cli/tui/*.go      # 只剩 prompter.go 内部使用
```

**为何不断功能**：纯内联改造，逻辑逐行搬移；`TestAskPanel*` 十条用例覆盖提问/多选/取消/清空。
**风险**：低。

### P3 搬迁（状态 + 装配 + 执行 + 持久化）

**目标**：`tui.runSession` → `agenthost.Session`，**pump 与 persist 一并搬走**；UI 只留 tea 适配。

这是本方案唯一的大步骤，因为上述约束 1 决定它不可再拆。

**移入 `agenthost`**

```text
session.go   会话装配 + buildConfig + persist + 游标（curLeaf/persisted/compacted）
turn.go      pump：StartRun + DrainStream + persist + perf.RunEnd（来自 bridge.go:129）
compact.go   compact()
rebuild.go   rebuild()
reload.go    applyReload / configChanged
mcp.go       syncMCPTools
reports.go   renderSession
```

**`Host` 的执行方法在本阶段成形**

```go
// 在 A 调用一次；事件经 Events() 推送；返回前完成 persist。
func (s *Session) Prompt(ctx context.Context, content agentcore.ContentList, text string) (PromptResult, error)
func (s *Session) Cancel() bool
func (s *Session) Events() <-chan agentcore.AgentEvent
```

`Prompt` 内部顺序与现在完全一致：`UserPromptSubmit` hook（可 block）→ append user msg →
`StartRun` → `DrainStream`（事件发往 `Events()`）→ `perf.RunEnd` → `persist()`。注意 hook 的 block 分支
必须保留：它现在直接返回一个只含 `runEndMsg` 的 channel，搬迁后改为返回带 `Error` 的 `PromptResult`。

**留在 `tui` 的三件薄壳**

| 现在 | 之后 |
|---|---|
| `startRun() (chan tea.Msg, tea.Cmd)` | 起一个 goroutine 调 `host.Prompt`，同时把 `host.Events()` 翻译成 tea.Msg 灌入同一个 channel；结束发 `runEndMsg` |
| `compactCmd()` / `rebuildCmd()` | 包一层 `tea.Cmd`，调 `host.Compact` / `host.Rebuild`，回 `compactDoneMsg` / `rebuildDoneMsg` |
| `Model.Update` 的 `runEndMsg` 分支（`model.go:966`） | 不再调 `m.session.persist()`（`Prompt` 已做），只做 UI 收尾 |

`bridge.go` 的 `newStreamHandler`（AgentEvent → tea.Msg 的翻译表）**原样保留**，只是来源从
`DrainStream` 的直接回调改为 `host.Events()` 的循环。这是本次搬迁中最值得保持不动的一段代码。

**字段可见性**：32 个字段中除 `opts`（含 UI 字段）与 `queue`/`pendingNotice`/`cancelRun` 等纯执行态外，
其余转为 `Session` 字段。`lastBtw`/`lastBtwBase` 在 TUI 恒为零值（`session.go` 注释已说明），直接删除。

**验收**

```bash
go build ./... && go vet ./... && go test -race ./...
grep -rn 'm\.session\.persist' internal/cli/tui/*.go | grep -v _test   # = 0
grep -c 'tea\.' internal/agenthost/*.go                                # = 0
```

判定标准是**现有测试原样通过**：15 个测试文件（合计 4360 行）直接构造 `runSession` / `newRunSessionWithStore`，
它们是"行为零变化"的证明。测试改为构造 `agenthost.Session`（纯机械重命名），断言一行不动。

**手工冒烟（并发相关，必须做）**

1. 长会话跨压缩后继续；
2. `Esc` 中断后 `persist` 只写入已产生的部分；
3. `/new` 切换时旧会话 tail 先落盘；
4. `/compact` 期间中断（`cancelCompact` 语义要保留）；
5. 后台 sub-agent 报告跨 run 投递；
6. 提问面板（`question` 工具）在 run 中打开并作答。

**为何不断功能**：pump 与 persist 的代码逐行搬移，顺序不变。失败模式是编译错误或既有测试失败。
**风险**：高——但这是唯一能把边界画对的一步。回滚为单次 `git revert`。

### P4 读侧收窄（Snapshot / 报告 / 投影）

**目标**：UI 不再直接读 host 字段。

| 现在 | 改为 |
|---|---|
| `m.session.agentCtx.Messages`（`model.go:1680,1723`） | `host.Snapshot().Usage` |
| `m.session.live.ContextWindow`（`contextmeter.go:237`） | `Snapshot().Budget.ContextWindow` |
| `m.session.memstore` / `memoryRoot` / `header.ID`（`model.go:1677-1680`） | `host.MemoryReport()`（复用 `cli/memstatus`） |
| `m.session.renderSession(&buf)`（`model.go:1746`） | `host.SessionReport()` |
| `/status` 内联读 5 字段（`model.go:1695`） | `host.StatusReport()`（复用 `cli/status`，但入参从 `cli.Host` 改为 `Snapshot`） |
| `m.session.jobs.LiveSnapshot()`（`subagent_jobs.go:21`） | `host.LiveSubAgents()` |
| `m.session.telemetry.Fold(...)`（`model.go:730`） | host 内部折叠；UI 从 `Snapshot().Usage` 读 |

**`cli/status` 的改造**：`RunStatus(out io.Writer, host cli.Host)` 依赖 27 方法的 `cli.Host`。改为
`RenderStatus(out io.Writer, snap agenthost.Snapshot, extra StatusExtras)`。REPL 侧调用点需要从自己的
`replDeps` 构造同一个 `Snapshot`——**REPL 不在本次范围**，因此过渡期保留 `RunStatus` 原签名，
新增 `agenthost.RenderStatus`，两处并存，P6 之后再统一。

**验收**

```bash
grep -rn 'm\.session\.\(agentCtx\|live\|memstore\|memoryRoot\|telemetry\)' internal/cli/tui/*.go | grep -v _test  # = 0
go test ./internal/cli/tui/ -run 'TestStatus|TestMemory|TestSession|TestContextMeter'
```

**为何不断功能**：报告文本由原代码生成（整段搬移），只是调用点改变。
**建议**：动手前先为 `/status`、`/session`、`/memory` 拍 golden（输出逐字节比对），P4 结束时确认文本一致。

### P5 命令下沉（Invoke / Picker）

**目标**：`model.go` 的 14 处 `if line == "/xxx"`（`1598–1813`）变为表驱动。

```go
type Outcome struct {
	Message string   // 立即显示
	Prompt  string   // 非空则作为下一轮 prompt
	Picker  *Picker  // 非空则 UI 打开弹层
}

type Picker struct {
	Kind     string   // models | skills | mcp | sessions | tree | rewind
	Arg      string
	Models   []ModelChoice
	Skills   []SkillInfo
	MCP      []ServerStatus
	Sessions []SessionSummary
	Items    []PickerItem
}
```

**归属表**

| 命令 | 归属 |
|---|---|
| `/exit` `/quit` | **UI**（仅此一对，同一个分支；生命周期） |
| `/model` `/models` `/skill` `/mcp` `/resume` | UI 渲染弹层；Host 提供 `ListX` / `SetX` |
| `/new` `/compact` `/rebuild` `/reload` `/status` `/session` `/memory` | `Invoke` → Host 方法 |
| `/perf` | UI 合并本进程渲染统计 + Host 报告的 core 阶段 |
| `/help`、prompt 模板、插件命令、技能展开 | `Invoke` |

**现状缺口：注册了但静默失效的命令**

`prompts/registry.go:457-479` 为一批命令注册了空 Action（`func(string) string { return "" }`），只为 `/help`
能列出来；其中 TUI 没有拦截的分支因此"打进去毫无反应"：

| 命令 | TUI 现状 |
|---|---|
| `/fork` `/clone` `/tree` `/rewind` `/export` `/import` `/copy` `/goal` `/btw` `/dream` | 空 Action，静默无操作 |
| `/memory` `/rebuild` | 未注册，`/help` 与补全里都看不到（但被拦截，能用） |

P5 的处理原则：**命令必须有归属**，不允许继续"注册了但不实现"。二者取一：

- 由 `Invoke` 接上（需要 host 侧真正实现该功能——`/fork` `/tree` `/rewind` 等是会话树操作，属 host，工作量不小）；
- 或从注册表移除，让 `/help` 不再撒谎（最小改动）。

本方案选后者作为 P5 的默认动作，把"真正实现"留给后续独立任务：P5 的目标是解耦，不是补功能。
`/copy` 是纯 UI 能力（剪贴板），若要做属 UI 新增，同样不在本方案范围。

**验收**

```bash
grep -c 'if line == "/' internal/cli/tui/model.go     # = 1（只剩 /exit|/quit）
grep -n 'Action:      func(string) string { return "" }' internal/cli/prompts/registry.go  # = 0
go test ./internal/cli/tui/ -run 'TestSlash|TestSkill|TestMCP|TestModelPicker|TestCompact|TestReload'
go run ./cmd/pigo --no-tui                          # 手工：/help 列表与实际可用命令一致
```

**为何不断功能**：每个分支都有既有测试；流程为"先补测试 → 再删分支"。唯一的可见变化见 §9。

### P6 清理与守卫

**目标**：删除残留，用测试锁死边界。

**改动**

- 删 `tui/session.go`（内容已搬完）、`tui/host.go`（不再实现 `cli.Host`）。
- `tui.Options` 缩减为 `{Version, InitialInput, Host}`。
- 新增 import 白名单测试 `tui/arch_test.go`。

**白名单**

```text
agenthost   agentcore   agenttool(纯 DTO)
cli/ui      diag        perf
selfupdate  provider(纯函数：ModelSupportsImages 等)
```

**需要先做的纯展示抽取**（这些不是 harness 状态，但当前在 harness 包里）：

| 现状 | 去向 |
|---|---|
| `mcp.ToolNamePrefix`（3 处） | `agenttool`（纯常量） |
| `compaction.EstimateContextTokens`（6 处，contextmeter 用） | 改为读 `Snapshot().Usage` |
| `provider.ModelSupportsImages`（2 处，image gate） | 保留：纯函数；或移入 `agenttool` |
| `builtinskills`（3 处，skillmcp 用） | 改为 `Snapshot().Skills` 中的 `Virtual` 字段 |
| `cli/prompts`（12 个符号、23 处） | 见下方拆分 |

`cli/prompts` 的 23 处引用按性质拆成三类，P6 之前必须清空：

| 符号 | 处数 | 去向 |
|---|---|---|
| `ApplyModelSwitch` / `SetMCPActive` / `ApplyMCPCommand` | 3 | 业务逻辑 → `Host.SetModel` / `Host.SetMCP` |
| `BuildSlashRegistry` / `RegisterShellCommand` / `RegisterMCPCommand` / `RegisterJobsCommand` / `PromptTemplateSources` | 5 | 注册表构建 → Host 内部（P5 之后 UI 不再建注册表） |
| `ModelChoice` / `ModelChoices` / `FindSkill` / `SkillListing` | 11 | 展示 DTO 与查询 → `Host.ListModels()` / `Host.ListSkills()` 的返回值 |

**验收**

```bash
go build ./... && go vet ./... && go test -race ./...
grep -rn 'internal/\(session\|hooks\|mcp\|trust\|memory\|plugin\|runtime\|run\|headless\|prompts\)"' \
  internal/cli/tui/*.go | grep -v _test     # = 0
go test ./internal/cli/tui/ -run TestImportWhitelist
```

**为何不断功能**：前面的阶段已把依赖抽干，删除是验证而非冒险。


## 7. 阶段汇总

| 阶段 | 改动面 | 风险 | 独立验收 | 回滚 |
|---|---|---|---|---|
| P1 契约骨架 | 新增 ~430 行 | 无 | 编译 + DTO 测试 + 无人 import | 删目录 |
| P2 Prompter 接线 | 小（~40 行） | 低 | `TestAsk` 全绿 | 单次 revert |
| P3 搬迁（含执行） | **最大**（机械） | **高** | `-race` 全量原样通过 + 6 项冒烟 + `grep tea.` agenthost=0 | 单次 revert |
| P4 读侧收窄 | 中 | 低 | grep 归零 + golden | 单次 revert |
| P5 命令下沉 | 中 | 低 | 拦截数 = 1 + 无空 Action | 单次 revert |
| P6 清理+守卫 | 小 | 低 | import 白名单测试 | 单次 revert |

每阶段单独提交、合并即绿，下一阶段才开始。P3 之后每个阶段都有可执行的 grep 验收，不依赖主观判断。

**P3 是唯一的"大爆炸"步骤**，这不是偷懒，而是三个实测约束把它和其他步骤焊在了一起（见 §6 开头）。
若要进一步降低风险，唯一可行的做法是把 P3 拆成"同一次提交里可逐条 review 的若干 commit"
（装配 → 执行 → 持久化 → 报告），但它们的**合并点是同一个**：中间任何一个 commit 单独合入，
都会出现"状态在 host、执行在 UI"或反之的半成品。

## 8. 测试策略

- **P3 的"零变化"证明**：15 个既有测试文件（4360 行）直接构造会话对象。搬迁时只改构造表达式，
  断言一行不动。这是整个计划最重要的一条约束——**不允许在 P3 顺手改行为**。
- **新增测试**：`internal/agenthost/*_test.go`
  - DTO 深拷贝（改返回值不影响内部状态）
  - `Snapshot()` 的 `Usage.Used == Provider + Appended + Streaming`
  - `Invoke` 的命令路由表（每条命令一条用例）
  - `Prompt` 的 persist 时机（`Persisted` 与实际文件一致）
  - `Prompter` 的取消语义（ctx 结束即返回错误，不泄漏 goroutine）
- **golden**：`/status`、`/session`、`/memory` 在 P4 前后逐字节比对。
- **race**：P2/P3 必须 `-race` 全量（P2 改的是注入方式，P3 迁的是并发关键路径）。

## 9. 文档更新

- ~~标记 `tasks/spec-tui-core-split.md` 为 superseded~~ —— 已完成（v2）。
- ~~`docs/architecture.md` §6.8 的"后续"改为指向本文档~~ —— 已完成（v2）。
- `docs/harness-capability-matrix.md` 对应行随每阶段更新（AGENTS.md 要求手工维护）。
- `README.md`：P1–P4、P6 不改变用户可见行为。**P5 有一处可见变化**（见下），必须同步文档。

**P5 的用户可见变化（需单独验收，不能混进"行为不变"断言）**

| 变化 | 影响 |
|---|---|
| 从注册表移除空 Action 命令（`/fork` `/clone` `/tree` `/rewind` `/export` `/import` `/copy` `/goal` `/btw` `/dream`） | `/help` 与 Tab 补全里不再出现这些命令。它们**本来就点不动**，但"列着却无效"变成"不列出"，对用户是可见的 |
| 把 `/memory` `/rebuild` 加进注册表 | 两者从"能用但 `/help` 看不到"变成"列出来且能用" |

README 需要相应调整命令列表，并说明这些命令属于 REPL / 未来工作，TUI 不提供。

## 10. 未决问题

1. **`cli/status` 的改造时机**：REPL 不在本次范围，过渡期会出现 `RunStatus(cli.Host)` 与
   `agenthost.RenderStatus(Snapshot)` 两个入口。接受一段时间的重复，还是顺手把 REPL 也切了？
   建议接受重复，避免范围蔓延。
2. **`tui.Options` 里 `NoPromptTemplates`**：它是 prompt 模板发现开关，属 harness 配置，应进 `Spec`；
   但弹层补全列表来自 `Host.Commands()`，因此 UI 侧不需要它。已在 §6 P1 按此分配。

## 附录 A：`internal/cli/tui` 当前的 internal 依赖（实测）

非测试文件去重后共 24 个：

```text
agentcore  agenttool  builtinskills  cli  cli/config  cli/headless
cli/memstatus  cli/perfcmd  cli/prompts  cli/run  cli/status  cli/ui
compaction  diag  hooks  mcp  memory  perf  plugin  provider
runtime  selfupdate  session  trust
```

P6 的目标是只剩：`agenthost`、`agentcore`、`agenttool`（纯 DTO）、`cli/ui`、`diag`、`perf`、
`selfupdate`、`provider`（仅纯函数）。

按阶段消除的包：

| 阶段 | 消除 |
|---|---|
| P3（搬迁） | `runtime`、`cli/run`、`cli`、`mcp`、`plugin`、`hooks`、`trust`、`cli/headless`、`cli/config`、`session`（持久化随状态走） |
| P4（读侧收窄） | `memory`、`compaction`、`cli/memstatus`、`cli/status`（改为 agenthost 的报告方法） |
| P5（命令下沉） | `cli/prompts`、`builtinskills`、`cli/perfcmd` |

有一个具体的坑：`run.go:77` 的 `cli.PrintResumeHint(w, m.session.store, m.session.header)` 把
`*session.Store` 直接交给展示层。P3 之后 store 归 host，这条调用改为 `host.ResumeHint()`（返回
"如何回到该会话"的字符串，由 host 用同一个 helper 生成），tui 不再 import `session`。
同理，`cli` 根包的其它展示 helper 若仍需 store，一律按"host 生成文本、UI 负责输出"处理。
