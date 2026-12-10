# TUI / Host 单进程解耦方案

> 状态：draft（评审用）。范围**只做单进程**：不引入跨进程传输、不合并 `hostserver`、不改动 REPL / headless /
> `hostserver` / `cli.Host`。目标是把 `internal/cli/tui` 从"装配者 + 执行者 + 持久化者 + 渲染者"降为"纯 UI"，
> 中间隔一层 `internal/agenthost`。
>
> 与 `tasks/spec-tui-core-split.md` 的关系：那份文档假定合并 hostserver、可序列化信封、进程内 chan → socket 演进、
> 多 attach / owner-observer / 会话级 Seq。本方案在其基础上**砍掉跨进程相关全部内容**，事件直接复用
> `agentcore.AgentEvent`，命令用具名方法而非信封。旧文档应标记为 superseded（见 §9）。

## 1. 问题陈述

单进程下 TUI **就是** host。`runSession`（`internal/cli/tui/session.go`，33 个字段、43 个方法）同时承担：

1. 会话装配（`buildConfig` 组 `runtime.RunConfig`）；
2. 执行（pump + `DrainStream`）；
3. 持久化（`persist` → `AppendBranch` / `PersistCompactedContext`）；
4. 配置域（`live` / `mcp` / `trust` / `dispatcher` / `jobs` / `schedule` / `reminders`）；
5. 实现 `cli.Host`（27 个访问器，只为 `/status` 之类读状态）。

真正的耦合不是"TUI 调了 host 的方法"，而是 **UI goroutine 直接读写 host 状态**：

| 耦合点 | 位置 | 后果 |
|---|---|---|
| `m.session.persist()` | `model.go:893`、`model.go:971` | UI 线程写盘；正确性只靠"pump 已结束"的注释约定 |
| `m.session.agentCtx.Messages` | `model.go:1711`、`model.go:1754` | UI 线程读模型上下文 |
| `m.session.live.ContextWindow` | `contextmeter.go:237` | UI 自行参与预算判断 |
| `m.session.mcp` / `syncMCPTools()` | `model.go:840` | UI 触发 MCP 重连 |
| `m.session.jobs.LiveSnapshot()` | `subagent_jobs.go:21` | UI 轮询 host 注册表 |
| `questionAskedMsg{reply chan}` | `ask.go:380` | host 反向请求直接塞进 tea 通道 |
| 15 处 `if line == "/xxx"` | `model.go:1628–1862` | 命令解析与业务执行散在 UI |

实测：非测试代码中 `m.session.` 出现 **58** 次；`internal/cli/tui` 引入 **25** 个 internal 包，
其中 `runtime`(14)、`cli`(13)、`provider`(11)、`mcp`(8)、`session`(7)、`run`(7)、`prompts`(7) 都是 harness 或状态包。
完整清单见附录 A。

## 2. 范围

**做**

- 新建 `internal/agenthost`，持有会话状态、执行、持久化、配置域、命令分派。
- TUI 只保留输入、渲染、弹层、剪贴板、本地图片、客户端 perf。
- 事件复用 `agentcore.AgentEvent`；反向请求走 `Prompter` 接口。

**不做（明确排除）**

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
	// 只读投影
	Snapshot() Snapshot
	StatusReport() string
	SessionReport() string
	MemoryReport() string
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
	// Confirm 是副作用工具确认。当前 TUI 未安装 BeforeToolCall（见 §6 P5），
	// 保留该方法是契约完整性所需，也是 hostserver 权限路径的对应物。
	Confirm(ctx context.Context, req ConfirmRequest) (Confirmation, error)
}

type ConfirmRequest struct {
	ToolName string
	Subject  string // 给人看的摘要：路径 / 命令 / description
	Preview  string
}

type Confirmation struct{ Approved, Always bool }
```

Host 构造时注入。TUI 侧实现在新文件 `adapter.go`，内部仍是"msg + reply channel"，但 tea 不再外泄。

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
| D5 | `/status` `/session` `/memory` 由 host 生成文本 | 现有 `cli/status`、`cli/memstatus` 已是独立渲染器，可直接复用；UI 不必碰 `memstore`/`agentCtx` | UI 侧读快照自行渲染（逻辑重复两份） |
| D6 | 只在 `agenthost` 与 `tui` 之间划界，不搬 `cli/run` | `cli/run` 已被四端使用，物理搬包是另一件事，会放大本方案的失败面 | 新建中性 `internal/harness`（超出本次范围） |

## 6. 分阶段实施

依赖关系：

```text
P1 契约骨架 ──► P2 物理搬迁 ──┬─► P3 读侧收窄 ──┐
   (纯新增)      (机械移动)    └─► P5 反向请求 ──┴─► P6 执行/持久化 ──► P7 清理+守卫
```

P3 与 P5 可并行。每阶段独立提交、独立验收、独立回滚。

### P1 契约骨架（纯新增，零接线）

**目标**：把接口与 DTO 落到纸面并编译通过，无人 import。

**新增**

```text
internal/agenthost/host.go       Host / Prompter 接口
internal/agenthost/snapshot.go   Snapshot 及全部投影 DTO
internal/agenthost/outcome.go    Outcome / Picker / CommandInfo
internal/agenthost/prompt.go     ConfirmRequest / Confirmation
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
**风险**：无。成本是接口签名会在 P2–P6 微调，这是预期内的。

### P2 物理搬迁（机械移动，行为零变化）

**目标**：`tui.runSession` → `agenthost.Session`，逻辑一行不改。

**先拆 3 个 tea 耦合点**（它们是搬迁的唯一障碍，都在 `session.go`）：

| 方法 | 现值 | 处理 |
|---|---|---|
| `rebuildCmd() tea.Cmd` | `session.go:515` | 留在 `tui`，改调 `host.Rebuild(ctx)` 并包 `rebuildDoneMsg` |
| `compactCmd() tea.Cmd` | `session.go:586` | 留在 `tui`，改调 `host.Compact(ctx)` 并包 `compactDoneMsg` |
| `startRun() (chan tea.Msg, tea.Cmd)` | `session.go:652` | 留在 `tui`，改为 `pump(host.Events())`（P6 完成） |

**移入 `agenthost`**（`session.go` 872 行中的主体）：

```text
session.go   会话装配 + buildConfig + persist + 游标（curLeaf/persisted/compacted）
compact.go   compact() 实现
rebuild.go   rebuild() 实现
reload.go    applyReload / configChanged
mcp.go       syncMCPTools
reports.go   renderSession
prompt.go    Prompter 的调用点（P5 接入）
```

`host.go`（92 行：27 个 `cli.Host` 访问器 + `renderSession`）暂时保留：它实现 `cli.Host`，供 REPL 侧命令使用；TUI 侧在 P3/P4 之后
不再需要它，P7 删除。

**字段可见性**：33 个字段中除 `opts`（含 UI 字段，需拆分）与 `queue`/`pendingNotice`/`cancelRun` 等执行态外，
其余直接转为 `Session` 的字段。`lastBtw`/`lastBtwBase` 在 TUI 恒为零值（`session.go` 注释已说明），
搬迁时直接删除，不引入死字段。

**验收**

```bash
go build ./... && go vet ./... && go test -race ./...
```

判定标准是**现有测试原样通过**：16 个测试文件（合计 4509 行）直接构造 `runSession` / `newRunSessionWithStore`，
它们是"行为零变化"的证明。测试需要同步改为构造 `agenthost.Session`（纯机械重命名），断言保持不动。

**为何不断功能**：纯移动。失败模式是编译错误，不是运行时行为。
**风险**：中——改动面广。回滚为单次 `git revert`。

### P3 读侧收窄（Snapshot / 报告 / 投影）

**目标**：UI 不再直接读 host 字段。

| 现在 | 改为 |
|---|---|
| `m.session.agentCtx.Messages`（`model.go:1711,1754`） | `host.Snapshot().Usage` |
| `m.session.live.ContextWindow`（`contextmeter.go:237`） | `Snapshot().Budget.ContextWindow` |
| `m.session.memstore` / `memoryRoot` / `header.ID`（`model.go:1708-1710`） | `host.MemoryReport()`（复用 `cli/memstatus`） |
| `m.session.renderSession(&buf)`（`model.go:1777`） | `host.SessionReport()` |
| `/status` 内联读 5 字段（`model.go:1726`） | `host.StatusReport()`（复用 `cli/status`，但把入参从 `cli.Host` 改为 `Snapshot`） |
| `m.session.jobs.LiveSnapshot()`（`subagent_jobs.go:21`） | `host.LiveSubAgents()` |
| `m.session.telemetry.Fold(...)`（`model.go:734`） | host 内部折叠；UI 从 `Snapshot().Usage` 读 |

**`cli/status` 的改造**：`RunStatus(out io.Writer, host cli.Host)` 依赖 27 方法的 `cli.Host`。改为
`RenderStatus(out io.Writer, snap agenthost.Snapshot, extra StatusExtras)`。REPL 侧调用点改为从自己的
`replDeps` 构造同一个 `Snapshot`——**注意：REPL 不在本次范围**，因此过渡期保留 `RunStatus` 原签名，
新增 `agenthost.RenderStatus`，P7 之后再统一。

**验收**

```bash
grep -rn 'm\.session\.\(agentCtx\|live\|memstore\|memoryRoot\|telemetry\)' internal/cli/tui/*.go | grep -v _test  # = 0
go test ./internal/cli/tui/ -run 'TestStatus|TestMemory|TestSession|TestContextMeter'
```

**为何不断功能**：报告文本由原代码生成（整段搬移），只是调用点改变。
**建议**：动手前先为 `/status`、`/session`、`/memory` 拍 golden（输出逐字节比对），P3 结束时确认文本一致。

### P4 命令下沉（Invoke / Picker）

**目标**：`model.go` 的 15 处 `if line == "/xxx"`（`1628–1862`）变为表驱动。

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
| `/exit` `/quit` `/copy` | **UI**（仅此 3 个；生命周期与剪贴板） |
| `/model` `/models` `/skill` `/mcp` `/resume` | UI 渲染弹层；Host 提供 `ListX` / `SetX` |
| `/new` `/compact` `/rebuild` `/reload` `/status` `/session` `/memory` | `Invoke` → Host 方法 |
| `/perf` | UI 合并本进程渲染统计 + Host 报告的 core 阶段 |
| `/help`、prompt 模板、插件命令、技能展开 | `Invoke` |

**顺带修复**：`/memory`、`/rebuild` 目前注册的是空 Action（`prompts/registry.go:461-470`），只为 `/help` 能列出，
实际不可用。P4 一并修好并补测试。

**验收**

```bash
grep -c 'if line == "/' internal/cli/tui/model.go     # ≤ 3
go test ./internal/cli/tui/ -run 'TestSlash|TestSkill|TestMCP|TestModelPicker|TestCompact|TestReload'
go run ./cmd/pigo --no-tui                          # 手工：/help 列表完整、/memory 可用
```

**为何不断功能**：每个分支都有既有测试；流程为"先补测试 → 再删分支"。

### P5 反向请求（Prompter）

**目标**：`askViaChannel`（`ask.go:380`）从 bridge 的 ctx 注入改为 `Prompter`。

**改动**

- `agenthost` 在 `runChild`/pump 处用 `spec.Prompter.Ask(...)` 代替 `agentcore.WithAskUser(ctx, ...)`。
- 新增 `tui/adapter.go`：实现 `Prompter`，内部仍是 msg + reply channel。
- Confirm 在单进程 TUI 下暂无安装点：`buildConfig` 不装 `BeforeToolCall`，副作用工具按启动时的 trust
  直接执行（与删除 `/remote-control` 之前的行为一致）。契约里保留 `Confirm` 是为了对齐 hostserver 的
  `permission_request`，不在本阶段接线。

**验收**

```bash
grep -c 'tea\.' internal/agenthost/*.go      # = 0
go test ./internal/cli/tui/ -run 'TestAsk|TestRemoteControl'
```

**为何不断功能**：channel 逻辑原样搬移，只是持有者从"每次 run 临时构造"变为"构造时注入"。
**这是 P6 的前置条件**：pump 进 host 后，Ask 必须能不经 tea 通道而到达 UI。

### P6 执行与持久化（风险最高）

**目标**：pump 与 persist 进 host。

```go
type PromptResult struct {
	TurnID     string
	Text       string
	StopReason agentcore.StopReason
	Error      string
	Persisted  bool
}
```

`Prompt` 内部：append user msg → `StartRun` → `DrainStream`（事件发往 `Events()`）→ `persist()` → 返回。

`Model.Update` 的 `runEndMsg` 分支（`model.go:971`）不再调 `m.session.persist()`；
`startRunFn` / `interruptFn` 两个 seam 退化为 `host.Prompt` / `host.Cancel`。

**验收**

```bash
grep -rn 'm\.session\.persist' internal/cli/tui/*.go | grep -v _test   # = 0
grep -rn 'startRunFn\|interruptFn' internal/cli/tui/*.go | grep -v _test   # 仅剩赋值或已删
go test -race ./internal/cli/tui/ ./internal/runtime/
```

**为何不断功能**：persist 时机从"runEndMsg 之后"移到"Prompt 返回前"，二者在 tea 循环中相邻。
**风险**：最高（并发正确性）。必须完成以下手工冒烟：

1. 长会话跨压缩后继续；
2. `Esc` 中断运行后 `persist` 只写入已产生的部分；
3. `/new` 切换时旧会话 tail 先落盘；
4. `/compact` 期间中断（`cancelCompact`）；
5. 后台 sub-agent 报告跨 run 投递。

### P7 清理与守卫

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
| `mcp.ToolNamePrefix` | `agenttool`（纯常量） |
| `compaction.EstimateContextTokens`（contextmeter 用） | 改为读 `Snapshot().Usage` |
| `provider.ModelSupportsImages`（image gate） | 保留：纯函数；或移入 `agenttool` |
| `builtinskills`（skillmcp 用） | 改为 `Snapshot().Skills` 中的 `Virtual` 字段 |
| `cli/prompts`（弹层补全） | 改为 `Host.Commands()` + `Host.ListSkills()` |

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
| P1 契约骨架 | 新增 ~450 行 | 无 | 编译 + DTO 测试 + 无人 import | 删目录 |
| P2 物理搬迁 | 大（机械） | 中 | `go test -race ./...` 原样通过 | 单次 revert |
| P3 读侧收窄 | 中 | 低 | grep 归零 + golden | 单次 revert |
| P4 命令下沉 | 中 | 低 | 拦截数 ≤3 + 命令测试 | 单次 revert |
| P5 反向请求 | 小 | 中 | `grep tea.` = 0 | 单次 revert |
| P6 执行/持久化 | 中 | **高** | race 全量 + 5 项冒烟 | 单次 revert |
| P7 清理+守卫 | 小 | 低 | import 白名单测试 | 单次 revert |

每阶段单独提交、合并即绿，下一阶段才开始。P2 之后每个阶段都有可执行的 grep 验收，不依赖主观判断。

## 8. 测试策略

- **P2 的"零变化"证明**：16 个既有测试文件（4509 行）直接构造会话对象。搬迁时只改构造表达式，
  断言一行不动。这是整个计划最重要的一条约束——**不允许在 P2 顺手改行为**。
- **新增测试**：`internal/agenthost/*_test.go`
  - DTO 深拷贝（改返回值不影响内部状态）
  - `Snapshot()` 的 `Usage.Used == Provider + Appended + Streaming`
  - `Invoke` 的命令路由表（每条命令一条用例）
  - `Prompt` 的 persist 时机（`Persisted` 与实际文件一致）
  - `Prompter` 的取消语义（ctx 结束即返回错误，不泄漏 goroutine）
- **golden**：`/status`、`/session`、`/memory` 在 P3 前后逐字节比对。
- **race**：P2/P5/P6 必须 `-race` 全量。

## 9. 文档更新

- 本文档替代 `tasks/spec-tui-core-split.md` 的单进程部分；后者在头部加
  `> 状态：superseded（跨进程部分见 hostapi 文档；单进程解耦见 tasks/spec-tui-host-split.md）`。
- `docs/architecture.md` §6.8 的"后续：TUI 改为 host 客户端"更新为指向本文档的阶段计划。
- `docs/harness-capability-matrix.md` 对应行随每阶段更新（AGENTS.md 要求手工维护）。
- `README.md`：本方案不改变用户可见行为，P4 修复 `/memory` `/rebuild` 后需补一句说明。

## 10. 未决问题

1. **`cli/status` 的改造时机**：REPL 不在本次范围，过渡期会出现 `RunStatus(cli.Host)` 与
   `agenthost.RenderStatus(Snapshot)` 两个入口。接受一段时间的重复，还是顺手把 REPL 也切了？
   建议接受重复，避免范围蔓延。
3. **`tui.Options` 里 `NoPromptTemplates`**：它是 prompt 模板发现开关，属 harness 配置，应进 `Spec`；
   但弹层补全列表来自 `Host.Commands()`，因此 UI 侧不需要它。已在 §6 P1 按此分配。

## 附录 A：`internal/cli/tui` 当前的 internal 依赖（实测）

非测试文件去重后共 25 个：

```text
agentcore  agenttool  builtinskills  cli  cli/config  cli/headless
cli/memstatus  cli/perfcmd  cli/prompts  cli/run  cli/status  cli/ui
compaction  diag  hooks  mcp  memory  perf  plugin  provider
remotecontrol  runtime  selfupdate  session  trust
```

P7 的目标是只剩：`agenthost`、`agentcore`、`agenttool`（纯 DTO）、`cli/ui`、`diag`、`perf`、
`selfupdate`、`provider`（仅纯函数）。

按阶段消除的包：

| 阶段 | 消除 |
|---|---|
| P3 | `session`、`memory`、`compaction`、`cli/memstatus`、`cli/status` |
| P4 | `cli/prompts`、`builtinskills`、`cli/perfcmd`、`remotecontrol` |
| P5 | `hooks`、`trust` |
| P6 | `runtime`、`cli/run`、`mcp`、`plugin`、`cli`、`cli/headless`、`cli/config` |
