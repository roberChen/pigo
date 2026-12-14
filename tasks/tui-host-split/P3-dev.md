# P3 开发方案：搬迁（单次提交，内部 8 步）

> 权威契约：`tasks/spec-tui-host-split.md` §4.1–§4.8（尤其 §4.4 队列、§4.6 关停/持久化判据、§4.7 并发、
> §4.8 接线）、§5（装配输出）、§8 P3。
> 配套测试方案：[P3-test.md](P3-test.md)。
> 前置：P1、P2 已合并。提交：**一个 commit**（内部 8 步；第 3、4 步的"可构建"只在提交前校验）。

## 1. 目标 / 非目标

**目标**

- 把 `runSession` 的状态、装配（`buildConfig`）、slash 装配、执行（pump/DrainStream/translate）、
  `Events()`/sequencer、持久化、队列、门禁、关停、并发**整体搬进 `internal/agenthost`**。
- 入口切到 `agenthost.New(spec, prompter)`：`tui.Run(ui, spec)`、`NewModel(ui, h, history, askCh)`。
- TUI 退化为纯 UI：不再持有 `runSession`/`m.session`/`m.slash`/`m.queue`（3a0 删除字段，UI 侧 grep `m.session` 归零）；
  所有 `m.live` 读点/赋值在 3a0 清零（`TestNoLiveFieldAccess` 建立），字段声明在 P4 删。
- 本阶段必须是**整仓可构建、`go vet` 零报错、`go test -race ./...` 全绿**。

**非目标**

- 命令面收窄与 `SkillParam` 换型（P4/P5）；`Commands()` 的可见命令在 P3 仍是**全量**
  （`visibleCommands` 恒等版）。
- `runtime.SubAgentJobs.ShutdownAndWait` 之外的任何 runtime 改动（它属本阶段 3f）。
- 工具交互面（P7）。

## 2. 8 步执行顺序（唯一权威）

| # | 步 | 内容 | 完成标志 |
|---|---|---|---|
| 1 | **3a** 状态与装配 | 状态、`buildConfig`、**slash 注册表装配**、`Commands()` 的 DTO 投影（含 `TierLabel`/`SourceLabel`）、`commandLive` 临时对象工厂；四个报告 `StatusReport`/`SessionReport`/`MemoryReport`/`PerfReport`、`ListSkills`、`SubAgentsSnapshot` | host 能独立建链并回答 `Commands()`，UI 仍走旧路径 |
| 2 | **3b-i** host 执行与事件 | `pump`/`DrainStream`/翻译表/`Events()`/sequencer 在 host 内落地 | host 可产出事件，尚无订阅者 |
| 3 | **3a0** 入口切换 | `Run(ui, spec)`、`Options` 瘦身、`NewModel(ui, h, history, askCh)`（第三个参数 `history`，`Init` **只武装 `waitAsk`**）、`h.Commands()` 接入、`resumeHint`/`resumeHintFrozen`、`ComposePrompt` 的 host 实现、两批"为了编译必须提前"的读侧、`Submit`/`NewSession`/`Resume`/`Close` 骨架（`Close` 只置 `closing` + `run.cancel`/`maint.cancel`，**不 `close(events)`、不调 `ShutdownAndWait`**）| 整仓可构建（提交前校验） |
| 4 | **3b-ii** UI 事件接线 | `Model` 改 `waitHostEvent`（替换 `model.go:2124-2132` 的 per-run `runCh`）；`ToolUpdate` 已从事件面删除，本步不接任何工具帧 | **整仓从此持续可构建** |
| 5 | **3c** 持久化 | 4 个调用点 + `Done.SaveWarning` | |
| 6 | **3f** runtime seam | `(*SubAgentJobs) ShutdownAndWait(ctx) error`（**必须先于 3d**：3d 的 `Close` 第 6 步要用它）| |
| 7 | **3d** 队列·门禁·关停·并发 | §4.4 / §4.6 / §4.7（含 §4.3 的 `Invoke` 门禁）| |
| 8 | **3e** 命令展示收尾 | `/help` 用 `visibleCommands()`（恒等版）；`/new` `/resume` `/reload` 刷新缓存 | |

**顺序理由**

- 第 1 步必须先做：3a0 删掉 `Options` 的 harness 字段后，`newSlashRegistry(opts, live)`
  （`slash.go:44-72`，调用点 `model.go:280`、`session.go:270`、`reload.go:124`）就编不过。
- 第 2 步必须早于第 3 步：3a0 的 `NewModel` 需要 `Events()` 已存在。
- 第 3 步时 UI 仍用旧 `runCh`——但它的数据源（`session.go` 的 `buildConfig`）已在第 1 步搬走，旧路径只是薄壳。
- 第 6 步（3f）必须先于第 7 步（3d）。

## 3. 3a：状态与装配（含 slash 装配、MCP 下沉）

### 3a-1 状态与装配搬迁

| 原位置 | 内容 |
|---|---|
| `session.go` | `newRunSessionWithStore` / `buildConfig` / 游标 / `persist` / `compact` / `rebuild` / `syncMCPTools`（`501-638`、`331-383`）|
| `slash.go` | `newSlashRegistry` / `newSlashRegistryFor`（`44-72`）→ 搬进 `agenthost`（见 3a-2）|
| `tui/host.go` | **整个文件删除**：`runSession` 与 `cli.Host` 适配（`var _ cli.Host = (*runSession)(nil)`）、`renderSession`（`:61-92`）整体并入 `agenthost`。不删的话 3a0 建立的 `TestNoLiveFieldAccess` 命中 `host.go:79-80`，P6 的六条 deny 永远归不了零 |
| `compactstate.go` | sticky 门禁 → 迁为 `gate` |
| `reload.go` | `applyReload`（含 imagecap 重接）→ host；**删 `:139` 的 `var _ = (*runtime.Skill)(nil)`**；`reload.go` 只保留 tea 侧：host 提供阻塞的 `Reload(ctx) (ReloadResult, error)`，`reloadDoneMsg`/`reloadCmd` 留在 tui（载荷换成 `agenthost.ReloadResult`）。**`agenthost` 不得 import bubbletea** |

### 3a-2 slash 装配全部搬进 `agenthost`

依赖方向写死（只防一个环：`agenthost` ↔ `cli/prompts`）：

- `agenthost` **不 import `cli/prompts`**。所以整支 slash 装配一起搬进 `agenthost`（`commands/*.go`，签名同现状）：
  `BuildSlashRegistry`（`registry.go:95`）连同 `PromptTemplateSources`、`LoadPromptPaths`、
  `RegisterPluginCommands`（`:172`）、`RegisterLiveCommands`（`:381`）、`RegisterSkillCommands`
  （`skillmcp.go:26`），以及 `RegisterJobsCommand` / `RegisterMCPCommand` / `RegisterShellCommand`。
  `cli/prompts` 侧**原样留一份给 REPL**（§2 不删包，两份各自演进是接受的代价）。
- `cli/prompts` 也**不 import `agenthost`**。
- **`SkillListing` 撞名**：`agenthost` 里拆成私有 `skillListingRuntime([]*runtime.Skill) string`（给
  `RegisterSkillCommands` 用，P3 搬过去时顺手改名）+ 导出 `SkillListing([]SkillRef) string`（P4 加）。
- `trust` / `mcp` / `sessionshell` / `agenttool` 都允许 `agenthost` import：`trust.RegisterCommand`
  （`internal/trust`）直接调即可，不用搬。

**四条"后装命令"的条目必须在 catalog 里**（`/mcp` `/jobs` `/sh` `/trust`），它们不在 `BuildSlashRegistry` 里：

| 命令 | 走哪条路 | 依赖（装配期按新 binding 取，冻结实例）|
|---|---|---|
| `/sh` | **host 分派表**（`h.runShell`）| `run.ShellFromTools(b.tools)` |
| `/jobs` | **registry** | `bashJobs`（`run.BashJobStoreFromTools(b.tools)`）+ `subJobs`（`runtime.SubAgentJobs`）；`RegisterJobsCommand` 实现搬进 `agenthost`（`commands_jobs.go`）|
| `/mcp` | **带参走分派表**（`SetMCP`）；**裸 `/mcp` 回落 registry** 列服务器 | `mcp *mcp.Manager`；`RegisterMCPCommand` 实现搬进 `agenthost`（`commands_mcp.go`）|
| `/trust` | **registry** | `trust.RegisterCommand(reg, mgr, cwd)`，`cwd` 装配期注入 |

**`commandCatalog` 是纯值元数据**：装配成功后**先锁外**用新 binding 调一次 `BuildSlashRegistry`，
补注册四条后装命令，冻结成 `commandCatalog`（`[]CommandInfo`，名字/来源/描述/层级/顺序，**不含闭包**）；
随后在切绑定 + 发布快照的**同一个 `stateMu` 临界区**内只做指针安装与发布。`buildConfig()` 已在锁外跑完。

- `Commands()` 与补全只读 `commandCatalog`；`Invoke` 用同一份 catalog 做名字/策略判定（分派表与
  `replOnly`），**执行**由临时注册表完成（内建闭包绑定本次 `live`，模板/插件条目由 `h.plugins` 与模板目录重新注册）。
- 目录构建**逐条目容错、永不整体失败**：`BuildSlashRegistry` 返回 `err != nil` 时记 `diag.Diagf`
  并继续用返回的部分 registry（不改装配、不中止）。
- `commandLive` **不是长期字段**：每次 `Invoke` 创建可写副本 `live` + 同起点只读 `baseline`，
  命令返回后 `commitCommandDeltaFrom(live, baseline)` 把改动并回 `desired`（`Rev` 由 `publishLocked` 分配；
  delta 语义见 §4.3）。`BuildSlashRegistry` 的闭包直接改 `live`（`/model`、`/think`、`/models fetch`），
  所以 `live` 必须每次新建，不能存字段。
- `Invoke` 开头 `name, rest := splitSlash(line)`（三态：无 `/`、空、纯空白 → `ErrNotACommand`）；
  未知命令/非 slash → `ErrNotACommand`；`out.Kind == runtime.SlashAction && replOnly[name]` → `ErrUnsupported`；
  `Outcome{Text: out.Message, Prompt: out.Prompt, Action: out.Kind == runtime.SlashAction}`。
  （`SlashOutcome` 字段名是 `Message`，不是 `Text`。）

### 3a-3 MCP 链路下沉

`toggleMCPCmd`（`skillmcp.go:803` 的 `prompts.SetMCPActive`）、`runMCPCommand`（`:825` 的
`prompts.ApplyMCPCommand`）、`mcpStatuses()`（`:512`）以及 `:513,516,767,788,801,812,822` 对
`m.session.mcp` 的直接引用，全部改走 `h.SetMCP(ctx, …)` + `Snapshot.MCP`；
**6 处 `mcp.ServerStatus` 的换型归 P3**（`skillmcp.go:286,296,320,398,400,512`）。
P6 的步骤③只剩 `toolcard.go` 的 `ToolNamePrefix`。

### 3a-4 四个报告与投影

- `StatusReport`/`SessionReport`/`MemoryReport`/`PerfReport` 在 host 内实现（内容分别调
  `cli/status`、`renderSession`、`cli/memstatus.RunMemory`、`cli/perfcmd` 的等价逻辑——
  `renderSession` 随 `host.go` 一起搬走）。
- `PerfReport` 复用 `agenthost.ResetArg`（`perfcmd.ResetArg` 的纯值版在 3a 上移进 `agenthost`，单一实现；P4 只复核）。
- `ListSkills`、`SubAgentsSnapshot`（`ListModels`/`SetModel` 在 3a0）。
- `Commands()` 的 DTO 投影（含 `TierLabel`/`SourceLabel`）。
- **G20 golden 必须在删除旧实现前抓取**：从旧路径生成并提交
  `internal/agenthost/testdata/g20/{status,session,memory,perf,perf-reset}.golden`
  （`cli/status`、`renderSession`、`cli/memstatus.RunMemory`、`cli/perfcmd`），人工审核后入库。
  `TestG20_ReportGolden` 本身属 P4。

## 4. 3b：执行与事件（3b-i / 3b-ii）

- `pump` + `DrainStream` + `perf.RunEnd` → `turn.go`；翻译表 → `translate.go`；
  `Events()`/sequencer 按 §4.1/§4.7。
- **每个 `AgentEvent` 先观察再翻译**（`plugin.NewEventNotifier` + `hooks.NewHookNotifier`，见 §4.8）。
- `ToolUpdate` 已从事件面删除：`agentcore.ToolExecutionUpdateEvent` **不翻译成任何 `agenthost.Event`**
  （该类型**保留**——它是 `EmitFunc` 的 wire 类型，由 §4.9 的 `onUpdate` 桥消费，不出 `Events()`）；
  删掉 `tui/bridge.go:75` 的翻译分支；3b-ii 不接任何工具帧。
- **删除 `TestWaitForEvent`**（`internal/cli/tui/bridge_test.go`）：翻译覆盖搬到 `internal/agenthost`
  测 `agenthost.Event`；UI 侧另测 `waitHostEvent`。
- 3b-ii：`Model` 改 `waitHostEvent(h.Events())`（替换 `model.go:2124-2132` 的 per-run `runCh`）。

## 5. 3a0：入口切换与 `Options` 瘦身（必须在第 3 步的位置做）

### 5-1 文件改动表

| 文件 | 改动 |
|---|---|
| `internal/cli/tui/options.go` | `Options` 只留 `Version` / `InitialInput`；18 个 harness 字段移入 `agenthost.Spec` |
| `internal/cli/tui/run.go` | `Run(ui Options, spec agenthost.Spec)`；建长期 `askCh`（**容量 4**）；`agenthost.New(spec, prompter)`；`diag.Install(collector)` + `defer diag.Install(nil)`；`New` 失败时 drain collector 到 stderr；显式 `Close` + hint 顺序 |
| `cmd/pigo/main.go` | 按 §8 P1 的 18+2 拆分传参（`NewRunReloader`）|
| `internal/cli/tui/model.go` | `NewModel(ui, h, history, askCh)`（`history == nil` 表示非 resume）；`Init` **只武装 `waitAsk`**；`model.go:1983` 的 `m.opts.ThinkingLevel` 改读 `Snapshot.Model.Thinking`；prompter 由 `Run` 作为参数传进执行接线（**不新增 `Host.Prompter()`**）|
| `internal/cli/tui/slash.go` | 补全与菜单改读 `commands []CommandInfo`（由 `h.Commands()` 填充）；执行路径改调 `h.Invoke`，`Model.slash` 删除 |
| `internal/cli/tui/model.go:280` | `slash: newSlashRegistry(opts, live)` → `commands: h.Commands()` |
| `internal/cli/tui/model.go:262-271,270,284` | `live := &cli.LiveConfig{…}`、`live.RefreshCompaction()`、`live: live` 一并删除 |
| `model.go:314` / `:795` / `resume.go:298` | 三处 `m.live = …` 赋值删除（字段在 P4 删）|
| `model.go:315` / `:796` / `resume.go:299` | 三处 `m.slash = …` 赋值删除，改为刷新 `m.commands = h.Commands()` |
| `model.go:2348` | `m.menu.refresh(..., m.slash)` → `m.menu.refresh(..., m.commands)` |
| `model.go:1853` / `skillmcp.go:850` | `outcome.Kind == runtime.SlashAction` → `Outcome.Action` |
| picker 的 `[]session.SessionSummary` | 3a0 一并换成 `[]agenthost.SessionSummary`（`resume.go:32,38`、picker 字段与 `applySessionList`）|
| `run.go` 启动 resume | `Spec.ResumeID != ""` 时 `Run` 在 `NewModel` 之前调 `h.SessionView()`，把 `View.History` 作为第三参 `history` 传入，并用 `cli.UserInputs(View.History)` 播种输入历史；与 `/resume` 共用 replay 代码 |
| `new.go` / `resume.go` 会话切换 | **整段移植**：`h.NewSession`/`h.Resume` 拿 `SessionResult.View` → 清 transcript/tool cards/sub-agent rows → 按 `View.History` replay → 播种输入历史 → `PreviousSaveErr != nil` 显示 `Session save failed:` |
| 其余 `m.session.*` 调用点 | **3a0 一次改完**：`compactCmd`（`model.go:1776,1786`）、`rebuildCmd`（`:1798,1807`）、`reloadCmd`/`configChanged`（`:1817,1826,1955,1961`）、`compactstate.go:244,255`、`contextmeter.go:237-244`、`m.session.skills`（`model.go:803`、`skillmcp.go:504-505`）、`m.session.jobs`（`subagent_jobs.go:16,21`）→ `h.Compact/Rebuild/Reload`、`Snapshot`、`h.ListSkills`、`SubAgentsSnapshot` |
| `model.go:1684` / `:1705` / `:1718-1727` | `/memory` → `h.MemoryReport()`（**不要用 `Snapshot` 拼**，它没有消息条数）、`/status` → `h.StatusReport()`、`/perf` → `h.PerfReport(agenthost.ResetArg(line))`——否则删掉 `live` 构造后这三条命令会 panic（没有测试走这些分支）|
| `model.go:1983` | 读 `Snapshot.Model.Thinking` |
| 测试（A/B 清单） | 31 个调用 `NewModel` / 35 个用 `Options{...}` 的文件按 §9 的 **B 清单**迁移；**A 清单的 22 个文件也必须在 P3 完成**（`newRunSession*` 10 文件 19 处调用随 3a 搬走）|

### 5-2 必须顺带做完的读侧（否则 P3 编不过 / 测试不绿）

1. `live` 构造被删后**所有** `m.live` 读点必须有替代，因此 `ListModels`/`SetModel` 与下列读点**全部**进 3a0：
   - `modelpicker.go:292,297,303,318,321-323`
   - `statuspanel.go:124-127,156`（nil 守卫）,`159,173,424-425,517-541`
   - `contextmeter.go:237-244,273-276`
   - `model.go:1980-1981`（`thinkingLabel`）
   - `model.go:1846-1849`（fallback）
   - `model.go:1721,1722,1724`（`/perf` 的 `CompactionDetail()`/`ContextWindow` 解引用）
2. **同时删掉 UI 侧的会话绑定**：`Model.withSession`（`model.go:300-310`）及它设的三条字段
   `m.queue = &s.queue`、`startRunFn = s.startRun`、`interruptFn = s.interrupt`
   （`model.go:307-309`、`resume.go:294-297` 同样的调用点）。替代：`Submit` 走 `h.Submit`、Esc/Ctrl+C
   走 `h.Cancel()`（`interruptFn` 的两个生产调用点 `ask.go:434`、`compactstate.go:229` 一并改调 `h.Cancel()`）。
   **不删这三条，第 3/4 步 `go build ./...` 会报 `undefined: runSession`**。
3. `availableSkills()` 仍返回 `[]*runtime.Skill`（下游 `skillmcp.go:63,78,186`、`skillargs.go:51,56`、
   `composeWithSkills:694-723`、`model.go:803` 要 `Frontmatter/ExpandArgs`）；3a0 通过
   `Host.Skills() []*runtime.Skill` 维持原签名，**类型换型留 P4**。
4. `TestNoLiveFieldAccess` 归 3a0 建立（同款 AST 门禁，字段名 `live`）。
5. **`TestNoSessionFieldAccess` 也在 3a0 建立**（删除 `Model.session` 的同一步）；P4 只复核。

### 5-3 `Close` 骨架（3a0 只做）

`closing = true`（锁内）→ `run.cancel` / `maint.cancel` → 返回。

**不要**在骨架里 `close(events)`：`events` 关闭必须走完整七步（§4.6 第 1b/4/5 步，3d 落地）。
骨架提前关会让 3b-ii 的 UI 立刻收到流结束。

### 5-4 `ComposePrompt` 与 `ResumeHint*`

- `ComposePrompt` 的 host 实现必须落在 3a0（`Submit` 的唯一构造顺序依赖它；**不能等 P4**）。
- `resumeHint`/`resumeHintFrozen` 按 §4.6 判据在 3a0 落地（见 G08 的断言）。

## 6. 3c：持久化（4 个调用点）

| 时机 | 现状位置 | 之后 |
|---|---|---|
| run 结束 | `model.go:966` | `Done` 之前；失败 → `Done.SaveWarning` |
| 手动 compact | `model.go:888` | **仅 `Applied`** 时；失败 → `SaveWarning` |
| `/new` | `new.go:62` | 返回前；失败 → `PreviousSaveErr`（切换仍发生）|
| `/resume` | `resume.go:248` | 同上 |

- **host 内联三步**（`AppendBranch` → `AppendCompactedContext` → `Save`+`LoadEntries` 重算游标），
  **不能调 `cli.PersistCompactedContext(store *session.Store, ...)`**（具体类型传不进窄接口，失败注入会失效）。
- `/rebuild` 不立即落盘（保持现状）。
- 自动 compact 的 `compacted=true` 现由 UI 事件分支设（`model.go:772`）→ 迁到翻译层：只在成功 `CompactionEvent` 设置。
- `resume.go:40,190,219`（`store.Summaries`、`loadSessionsCmd`）、`:225`（`cli.ResolveSessionArg`）、
  picker 结构里的 `[]session.SessionSummary` 全部改走 `h.ListSessions` / `SessionSummary` DTO / `ResolveSessionArg` 纯值版。

## 7. 3f：runtime 小改（唯一）

`runtime/subagent_jobs.go:96` 现只 cancel → 新增 `(*SubAgentJobs) ShutdownAndWait(ctx) error`。
**唯一** runtime 改动；REPL（`repl.go:241`）与 headless（`headless.go:95`）继续只 cancel，不改。
必须**先于 3d**（3d 的 `Close` 第 6 步要用它）。

## 8. 3d：队列 · 门禁 · 关停 · 并发

按 §4.4 / §4.6 / §4.7 落地；本步内容包括：

- 队列语义（`Submit`/`Cancel`/`SubmitQueued`/`SubmitAwaitingReload`、`SubmitResult`、`nextQueueID`、
  pop 同锁 `publishLocked(QueueUpdate)`、FIFO drain、`GetFollowUpMessages` 包装）。
- 门禁（`gate`/`run.phase`/`maint` 6 kind、自动 reload、`attempts-between`、`Cancel()` 语义、
  `Invoke` 门禁：`h.reporting > 0 && commandWrites(line) → ErrBusy`（`invokeGate` 最后一条 case）、
  `compactingAllows(line, attemptInFlight)`、`closing → ErrClosed`；`slashNeedsIdleContext` 名单搬成 host 的
  `idleOnly(line)` 谓词，**仅 `h.run != nil`（prompt/auto-compact）时拒绝**，压缩两态由 `compactingAllows`
  裁决，UI 不再保留该 guard）。
- 关停七步（§4.6，含 `close(drop)` → `sendWG.Wait` → `close(events)`、`reporting` 归零、
  `h.frozen = *h.snapshot.Load()`、`ShutdownAndWait`、`ErrCloseTimeout` 的 finalizer 语义）。
- 并发（`stateMu` 不跨 I/O、`buildConfig` 锁外、`publishSnapshotLocked`、sequencer、`ReportBarrier` 等）。
- 报告互斥（`reportIdle` 原语、`withReport`）。
- 自动 reload 的触发/接续（`startRunLocked(changed)`、`maybeResumeLocked(changed)`、
  `maintAutoReload` 的 pending 合并）。
- `fin` 的接续钩子（排除 `maintCompactAttempt`）。

## 9. 3e：命令展示收尾

- `/help` 改走 `visibleCommands(commands)`；本步的 `visibleCommands` 是**恒等版**（`return commands`）。
- `/new` `/resume` `/reload` 后刷新 `m.commands`（`h.Commands()`）。
- 基线测试 `TestVisibleCommands_P3Identity`（`internal/cli/tui`）：断言 `visibleCommands(h.Commands())`
  返回全量且顺序不变；进 P3 的存在性守卫，P5 时随恒等版删除。

## 10. §4.8 接线核对（漏一条就是功能静默丢失）

迁移时逐条核对，每条都在 `agenthost` 内存在：

| 接线 | 现状 | 迁移要求 | 测试 |
|---|---|---|---|
| `SessionStart` + 一次性 reminders 回写 | `session.go:294-318` | 装配完成（`New`/`/new`/`/resume`）时 `DispatchSessionStart(source)`，回写 `ssCfg.Reminders` | G23 |
| `SessionEnd`/`PreCompact`/插件事件观察链 | `session.go:303-318,611-613`；`bridge.go:55-60` | `plugin.NewEventNotifier` + `hooks.NewHookNotifier`，每个 `AgentEvent` **先观察再翻译**；手动 compact 也调；reload 重建 | G23 |
| `PreToolUse`/`PostToolUse`/`Stop` | `session.go:442-444` 的 `run.InstallSeams` | **在 `buildConfig` 里装一次**（不要搬去 `PrepareNextTurn`——签名拿不到 `*RunConfig`，且 `InstallSeams` 是链式叠加的）| G23 |
| `UserPromptSubmit` | `session.go:654-665` | **pump 内、首轮请求之前**（§4.4）；阻断 → `Notice` + `Done{Err}`、不写会话 | G23 |
| Todo/Memory 提醒注册与逐轮注入 | `session.go:263,432`；`cli/run/run.go:532-556` | **host 持有**（不在 binding 里）；装配完成时**仅当 `h.reminders == nil`** 才用 `run.TodoReminders(b.tools)` 新建（`reload` 复用在飞实例；`/new` `/resume` 先置 nil 再建）；每次 run 由 `buildConfig` 装进 `RunConfig` | G23 |
| `telemetry.Fold` | `model.go:730` 一处（`case telemetryMsg`）；`/new` `/resume` 由新装配**重建** `cli.NewTelemetryHolder()`（`session.go:271`），**不调** `Reset`（`Reset()` 只有 REPL 调） | 全部**只在 `stateMu` 内**调用（§4.7）| G04 |
| `persist` 四个调用点 | `session.go` | 见 §4.6 `ResumeHint` 判据（3c）| G08 |
| `jobs` 注册/退休 | `subagent_jobs.go` | `SubAgentsSnapshot` 采样 + `ShutdownAndWait` | G13/G17 |
| `AttachImageCapability` + 图片提示 | `session.go:239-242`；`pendingNotice` | 装配 + `applyReload` 都要补 | G16 |

`remindersSnapshot()` 的锁语义：锁只保护 `h.reminders` 字段赋值；**禁止在 run 进行中 `Register`**；
`buildConfig()` 必须在 `stateMu` 之外调用（`sync.Mutex` 不可重入）。

P6 会用 grep 检查 `DispatchSessionStart`、`DispatchUserPromptSubmit`、`InstallSeams`、`TodoReminders`、
`NewEventNotifier` 各至少 1 处存在。

## 11. 关键约束（本阶段特有）

- **`agenthost` 不得 import bubbletea**（`reload.go` 的 tea 侧留在 tui）。
- **`agenthost` 不得 import `cli/prompts`**；`cli/prompts` 不得 import `agenthost`。
- **`Host` 接口在 P1 已定型**：P3 不得改其签名/方法集。
- **`m.session` 在 3a0 之后不得再出现**（`! grep -rnE 'm\.session\b' internal/cli/tui/*.go`）。
- **`TestVisibleCommands_P3Identity` 是恒等版**：P3 的可见命令仍是全量，不许提前过滤。
- `Close` 骨架不 `close(events)`（3a0）；完整七步只在 3d。
- `runtime` 的改动只有 `ShutdownAndWait`（3f）。
- 四个报告在 3a 实现，G20 golden 在删除 `host.go` 之前抓取。

## 12. 验收命令（spec §8 P3）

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

**通过条件**：host 侧 G01、G03、G04、G05、G07、G08、G09、G11、G13、G14、G23（`TestG14_ReplayStart`、`TestG23_Wiring`）+ tui 侧 G02；
G06 的 P2 段属 P2、`TestAskRearm` 属本阶段；`TestG15_P3_AutoReload` 在本阶段；
G16/G17/G18(Picker)/G20 与 `TestG15_P4_OverridePending` 属 P4；G12、G18(Projection) 属 P5；
G19 的 host 半属 P4、tui 半属 P5。

**手工冒烟 7 条**（验收必须做）：

1. 跨压缩的长会话。
2. `Esc` 中断只落已产生的部分。
3. `/new` 时旧 tail 先落盘。
4. `/compact` 中断后 `/compact` retry。
5. 后台 sub-agent 跨 run 报告与退休。
6. 提问面板在 run 中作答。
7. 运行中连续输入两条（一条 steering、一条 `Done` 后接续）。

## 13. 完成标志

- [ ] 上述验收命令全部通过（含 7 条手工冒烟）。
- [ ] `! grep -rnE 'm\.session\b' internal/cli/tui/*.go`。
- [ ] `internal/cli/tui/host.go` 已删除；`session.go`/`compactstate.go`/`reload.go` 的 host 侧已搬走。
- [ ] `TestNoSessionFieldAccess` 与 `TestNoLiveFieldAccess` 已建立。
- [ ] `TestWaitForEvent` 已删除（`internal/cli/tui/bridge_test.go`），翻译覆盖在 `internal/agenthost`。
- [ ] 5 份 G20 golden 已提交（`status`/`session`/`memory`/`perf`/`perf-reset`）。
- [ ] `runtime` 只新增 `ShutdownAndWait`。
- [ ] 代码里 `agenthost` 不 import `bubbletea`、`cli/prompts`；`cli/prompts` 不 import `agenthost`。
- [ ] 单次提交（`git log --oneline -1` 只有一个 commit 覆盖 P3）。

## 14. 常见错误

- **先删 `Options` 字段再搬 slash 装配** → `newSlashRegistry(opts, live)` 编不过。
- **3a 没搬 `BuildSlashRegistry` 而只搬三个 `Register*`** → `agenthost` import `cli/prompts`（成环）；
  且 `/help` 会少命令。
- **漏四条后装命令**（`/mcp /jobs /sh /trust`）→ `/help` 与补全少四条，而 `TestVisibleCommands` 只遍历
  `Commands()`，差集里发现不了（假绿）。
- **`commandCatalog` 缓存闭包** → 插件 RPC 失效/旧代际；必须只存纯值 `[]CommandInfo`。
- **在 `stateMu` 里 `BuildSlashRegistry`** → 扫盘 I/O 持锁，每帧/Submit/报告入口阻塞。
- **`commandLive` 存成 host 字段** → 无锁共享可变对象，与 `buildConfig` 并发。
- **3a0 不删 `withSession`/`m.queue = &s.queue`/`startRunFn`/`interruptFn`** → `undefined: runSession`。
- **3a0 就 `close(events)`** → 3b-ii 的 UI 立刻收到流结束；必须留到 3d 七步。
- **在 3c 调 `cli.PersistCompactedContext`** → 收具体 `*session.Store`，窄接口无法注入失败（G09 挂）。
- **3e 把 `visibleCommands` 提前写成过滤版** → 破坏 P3 的"仍全量"基线。
- **删 `reload.go:139` 的 `var _ = (*runtime.Skill)(nil)` 漏掉** → P6 的 `runtime` deny 归不了零。
- **3d 早于 3f** → `Close` 第 6 步调用不到 `ShutdownAndWait`。
- **`Invoke` 的 `SlashOutcome` 读 `Text`** → 字段名是 `Message`。
- **顺手删了 `agentcore.ToolExecutionUpdateEvent`** → 它必须保留（`EmitFunc` 的 wire 类型，P7 的 `onUpdate` 桥要用）；只删事件面的 `ToolUpdate` 翻译。
- **忘了删 `TestWaitForEvent`** → 翻译覆盖双份；必须删并向 `agenthost` 搬。
