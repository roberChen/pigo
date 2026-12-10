# TUI / Core 组件清单与交互矩阵

> 状态：draft。本文是 `tasks/spec-tui-core-split.md` 的**现状盘点附录**：列全 client 组件、现有 core/host
> 能力和迁移去向。目标协议、并发语义、配置、阶段及验收以主规格为唯一权威来源，本文不另定义一套请求或事件。
> 文件、行数与代码行号以 `7f2e805` 为盘点锚点，实施时按符号检索；后续代码变化不要求回写这些历史数字。

## 0. 总量与盘点修正

| 侧 | 范围 | 数量 |
|---|---|---:|
| client | `internal/cli/tui` 非测试 | 39 文件 / 15,365 行 |
| client | 测试 | 47 文件 / 12,362 行 |
| core 相关 | 原盘点的 20 个包，非测试 | 37,690 行 |
| 必须补充纳入 | `internal/hostserver` 的 Runner、会话与持久化 | 原总量未计 |

原 20 包：`agentcore`、`runtime`、`agenttool`、`provider`、`session`、`memory`、`mcp`、`hooks`、`plugin`、`trust`、
`compaction`、`cli/run`、`cli`、`cli/status`、`cli/memstatus`、`cli/perfcmd`、`cli/prompts`、`cli/goal`、`cli/btw`、
`remotecontrol`。这是原始行数统计口径；目标 core 还需纳入 `internal/dream`（Dream 报告）和
`internal/cli/config`（声明式启动/reload），它们未计入上述历史 37,690 行。

本盘点有两处必须修正：

1. `options.go`、`run.go` 不是纯渲染：前者持有 provider/tools/MCP/reloader 等启动输入，后者装配会话并读取 store
   生成退出提示。两者从 D 类移到 A 类。
2. 除 TUI 与 REPL 外，`hostserver` 已经实现 Runner/envAgent、模型切换、预算解析、权限、持久化与 replay。
   目标 core 必须合并这些能力，不能再从 TUI 复制一份后宣称“只有一份业务逻辑”。

修正后的 client 分类：**A/B/C 共 17 文件、6,745 行；D 类 22 文件、约 8,620 行。** 行数只用于估算工作量，
不用于计算“净减少”；是否删除代码取决于主规格的字段和测试契约。

---

# 第一部分：client 组件清单（39 文件）

## A. 装配、会话与入口（11 文件，3,249 行）— 业务下沉，UI 外壳拆分

| 组件 | 文件/符号 | 当前职责 | 目标处理 |
|---|---|---|---|
| `runSession` | `session.go:48` | 32 字段，持有 harness 与会话游标 | core Runner/Session；UI 只保留 Client |
| `newRunSessionWithStore` | `session.go:170` | store/header/context/live/trust/hooks/skills/plugins | 与 `hostserver/envAgent` 合并，不复制 |
| `buildConfig` | `session.go:415` | provider、凭据、compaction、hooks、MCP、follow-up、remote confirm | **最先迁**，统一 core Runner |
| `startRun` / `persist` / `interrupt` | `session.go:610/674/660` | prompt、图片、hook、run、取消、持久化 | core；保留部分结果持久化语义 |
| `applyReload` / `reloadCmd` | `reload.go` | 重装配 tools/prompt/hooks/MCP/live/slash | core；启动和 reload 共用声明式配置 |
| `newSession` | `new.go` | `/new` 重建会话 | `NewSession`；UI 替换 transcript/history |
| `resumeSession` / picker | `resume.go` | 列会话、恢复分支、重建 transcript | core 查询/恢复；picker 和渲染留 UI |
| `contextMeter` | `contextmeter.go` | 增量 token/usage/compaction 统计 | **计算和测试迁 core**，不是丢弃信息 |
| `gitInfo` | `gitinfo.go` | `exec git`、porcelain/numstat 解析 | core；保留 branch/ahead/files/ok 和解析测试 |
| `remoteSession` | `remotecontrol.go` | HTTP/WS、浏览器输入、镜像、权限门 | 服务与权限归 core；UI echo/显示按主规格 |
| `skillmcp.go` | `skillmcp.go` | picker/参数表 + skills/MCP 数据与操作 | 数据请求下沉，picker/表单留 UI |
| `host.go` | `host.go` | `cli.Host` 实现 + `renderSession` | Host 删除；`renderSession` 必须先迁报告层 |
| `options.go` | `Options` | 启动配置，也含 Version/InitialInput | 拆 core.Config 与 tui.Options，不能压成 6 字段 |
| `run.go` | `Run`/resume hint | collector、会话启动、退出提示 | UI 生命周期保留；store 查询改 State.Exists，格式化 helper 移到 cli/ui |

### A1. `runSession` 的 32 个字段

| 类别 | 字段 |
|---|---|
| 持久化 | `store` `header` `curLeaf` `persisted` `compacted` |
| 上下文 | `agentCtx` |
| 配置与目录 | `live` `opts` `reloader` `cwd` |
| 工具 | `reg` `mcp` |
| 执行接缝 | `reminders` `schedule` `jobs` `dispatcher` `hookDeps` `onEvent` |
| 凭据/信任 | `creds` `trust` |
| 记忆 | `memoryRoot` `memstore` |
| 扩展 | `slash` `skills` `plugins` |
| 遥测 | `telemetry` |
| 取消 | `cancelRun` `cancelCompact` |
| 旁路 | `remote` `lastBtw` `lastBtwBase` `pendingNotice` |

`opts` 内部混有 UI 数据，因此“32 个字段全部可以直接搬 core”不成立。迁移验收不是字段改名，而是 UI 不再持有
`agentCtx/store/live` 等 harness 字段，同时 Version、`--image` 预填和退出提示行为不变。

## B. 桥接与消息（2 文件，289 行）— core pump + UI 纯适配

| 组件 | 当前职责 | 目标处理 |
|---|---|---|
| `bridge.go` | `StartRun`/`DrainStream` → `tea.Msg`，含背压、ask channel、perf.RunEnd | run/pump 归 core；TUI 只剩 `core.Event` → `tea.Msg` |
| `msgs.go` | 流式文本、turn、tool、compaction、sub-agent、remote 等消息 | 保留 UI 消息形状，但字段由完整 core.Event 填充 |

现有 bridge 与 `hostapi.EventMapper` **不是“只差 OnText 和 ask channel”**。host mapper 当前还丢 telemetry、
compaction start、tool Details、turn ToolResults 等 TUI 必需数据，并把 thinking 改成 delta。复用 mapper 前必须做无损矩阵。

## C. 命令与混合状态（4 文件，3,207 行）— 业务下沉，交互保留

| 文件 | 当前职责 | 目标处理 |
|---|---|---|
| `model.go` | 消息分发、键位、16 条拦截命令、running/compact UI 状态 | 事件渲染和键位留下；命令转 Client |
| `compactstate.go` | 手动压缩粘性重试键盘状态 | core 提供 Outcome/Text/Error；Attempt 由 UI 在重试时递增，Enter/Esc 状态留 UI |
| `slash.go` | 注册表构建 + 菜单补全 | 注册表/ResolveOutcome 下沉；菜单消费 `ListCommands` |
| `modelpicker.go` | 模型弹层 + ApplyModelSwitch/预算 | 弹层留下；数据改 core.ModelChoice/State |

`runSlash` 中 harness 命令的 UI 特例只有 `/exit`、`/quit`、`/copy`；模型、技能、MCP 的裸命令仍可打开纯 UI picker，
但 picker 的列表查询和选择后的变更都通过 Client。其余命令通过主规格的 `InvokeCommand` 或专用请求；
`ListCommands` 只负责列表，**不能替代 Action/Prompt/Hybrid 的解析和执行**。

## D. 渲染与本地交互（22 文件，约 8,620 行）— 保留但更换数据来源

`transcript.go`、`toolcard.go`、`statuspanel.go`、`vim.go`、`input.go`、`statusbar.go`、`subagentpanel.go`、
`skillargs.go`、`streamwrap.go`、`theme.go`、`lines.go`、`cardnav.go`、`ask.go`、`spinner.go`、`sanitize.go`、
`markdown.go`、`selection.go`、`compactioncard.go`、`banner.go`、`clipimage.go`、`diag.go`、`doc.go`。

保留不等于零修改：

- `toolcard.go` 需要 tool `Details`、raw args；`compactioncard.go` 需要 Summary/ErrorMessage/Attempt/Retrying。
- `statuspanel.go` 需要完整 Usage/Budget/SkillInfo/ModelChoice，不再读 live 或 compaction 包。
- `ask.go` 面板留下，reply channel 改 `AnswerAsk`。
- `banner.go` 的 Version/selfupdate 留 UI，protocol label 等数据由 State 提供。
- `diag.go` 只处理 client 本地 collector；chan 下 core 共用该 sink，跨进程 core 诊断由 EvDiag 进入。
- `clipimage.go` 的本地图片读取留 UI，Prompt 发送可序列化 Content，而非让远端 core 读本地路径。

---

# 第二部分：core/host 能力清单

## E. 执行与状态下层

| 包 | 可复用能力 | 迁移约束 |
|---|---|---|
| `agentcore` | Message/Content/AgentEvent/Ask/AgentContext | 运行期类型不自动等于 wire 类型；Ask 补显式 wire 形状 |
| `runtime` | RunConfig、StartRun、DrainStream、SlashRegistry、Reminder/SubAgentJobs | core 适配，不让 UI 装配 RunConfig |
| `agenttool` | Registry、Batch、Schedule、GoalState、工具结果 | GoalState 必须唯一；Details 要跨协议保留 |
| `provider` | Provider、StreamFn、CredentialStore、model capability | core 持有；UI 不解析 provider/budget |
| `compaction` | token 估算、budget、plan | core 唯一计算；Usage 与 loop 同源 |
| `session` | Store、header、branch、fork、import/export | core 持有写游标；History 与模型上下文分开 |
| `memory` / `mcp` / `hooks` / `plugin` / `trust` | 各自的 Manager/Store/Dispatcher | Env 默认会话私有；仅同 client 会话切换可显式 handoff lease，绝不按 cwd/config 跨会话共享 |

## F. 装配、报告与已有 Runner

| 包 | 已有能力 | 必须注意的边界 |
|---|---|---|
| `cli/run` | `SetupEnvIn`、Env、RunConfig helper、Reloader | 本次作为 core 下层复用，不机械搬包、不破坏现有 importer |
| `cli` | LiveConfig、`PersistTurn`/`PersistCompactedContext`、input history、resume hint | core 可用下层 helper；`PersistTurn` 也要去掉 Host 参数，UI 不读 store/live；resume hint 改 State |
| `cli/status` | `/status` 纯文本报告 | 实际只使用 **9 个不同的 Host 方法**；S5 前改接 core DTO，删除最后 Host 依赖 |
| `cli/memstatus` / `cli/perfcmd` | memory/perf 报告 | perf 必须合并 client/core 两侧进程指标 |
| `cli/prompts` | 注册表、ResolveOutcome 所需构建、model/skill 数据 | core 构建和执行；UI 只拿 DTO |
| `cli/goal` | Goal 状态与自动轮次决策 | stdin、writer、Host、持久化外壳不可直接跨进程复用 |
| `cli/btw` | side context 和后续问题语义 | `cli.Editor` 改 Btw start/open/ask/close；不是“免费获得” |
| `remotecontrol` | server/bridge/render | 镜像 echo 与远端 Prompt 要有协议；trust manager 唯一 |
| **`hostserver`（含 envAgent/sessionState）** | envAgent 装配 Runner/SetModel；sessionState/server 负责权限、持久化、replay | **S2 一并归入 core Runner**，hostserver 只保留传输与路由 |

`cli.Host` 是多个消费者的并集，27 个方法中 TUI 有 4 个 nil 桩（Notifier、Goal、Input、ConfirmMu）。
应按 core 能力替换消费者，而不是把 27 个方法压成另一个共享上帝接口。REPL 的 goal/btw/status 也必须最终迁移。

---

# 第三部分：关键交互矩阵

每条只记录现状证据和目标落点；具体字段以主规格 §4–§6 为准。

| # | 现状交互 | 不可直接跨进程的部分 | 目标处理 |
|---|---|---|---|
| I1 | `/memory` 传 Store + MessageList | 活指针、并发读上下文 | core 从安全游标或快照生成 `{Text}` |
| I2 | `buildConfig` 组装 RunConfig | 多个 func、共享句柄 | **S2a 首先归 Runner**，并与 envAgent 合并 |
| I3 | `StartRun(ctx,*AgentContext,cfg)` | 指针、函数、run 所有权 | core 执行；Prompt 同步终态 Reply + 流式事件 |
| I4 | StreamHandler/AgentEvent → tea.Msg | host mapper 有损、thinking 语义不同 | core.Event 无损映射；文本和思考均为 suffix delta |
| I5 | `questionAskedMsg.reply chan` | Go channel、缺少超时/归属 | EvAsk/AnswerAsk + StreamID/TurnID + 取消/拒绝 |
| I6 | TUI `persist()` 持有 Store/cursor | 共享游标、部分回合收尾 | core 唯一写入；失败进入 Reply/终态，不只记诊断 |
| I7 | 模型切换改 LiveConfig 并重算预算 | live 指针、client 重算 | SetModel 返回 State+budget；运行中 CodeBusy |
| I8 | `/status` 读 Host | 共享内存图 | core 文本报告；快照和报告职责分离 |
| I9 | `/goal` `/btw` 自己起 run | stdin、Editor、writer、Host | 按主规格重做事件和 side-thread 交互 |
| I10 | memory/perf/jobs 报告 | Store/进程全局 perf | core 报告；perf 合并客户端快照 |
| I11 | TUI 构建 SlashRegistry | closure 捕获 live/skills/plugins/MCP/tools | core 构建；InvokeCommand 保留 SlashOutcome |
| I12 | skills/MCP picker 直读 manager | 活对象和连接 | List/Set 请求 + EvSession；picker 留 UI |
| I13 | contextMeter 重算 usage | 双实现、信息比 EvUsage 初稿多 | 计算迁 core；保留三段、Measured、压缩历史 |
| I14 | UI `exec git` | 机器/工作树错误 | core GitInfo；保留 branch/ahead/files/ok |
| I15 | UI 内 remote server + 第二 trust manager | 权限分裂、镜像没有数据通路 | 唯一 trust；echo、浏览器 Prompt、CodeBusy 明确 |
| I16 | 本地 diag.Collector、进程唯一 sink | 跨进程不可见；同进程重复转发会回环 | chan 共用 TUI collector；跨进程 host sink 转 EvDiag，不能重复渲染 |
| I17 | banner 读 selfupdate 本地缓存；pigorc 读 PIGO_VERSION | banner 是 UI；配置层仍需构建版本 | banner Version 留 UI；core.Config.BuildVersion 注入配置，二者同源 |
| I18 | TUI 为 SessionStore 依赖 headless | 反向依赖 | core 打开 store，修 D8 |
| I19 | TUI 实现 27 方法 Host、4 个 nil 桩 | 错误抽象、REPL 耦合 | 全部消费者迁 core 后删除；renderSession 先保留 |
| I20 | UI/core perf 都写进程全局 | 远端后归属不同 | RunEnd 归 core；PerfReport 合并双端并定义 Reset |

### 现有字段不可丢的最低集合

- `turnEndMsg`：AssistantMessage + ToolResults；空响应判断和 Usage 都依赖它。
- `toolEndMsg`：Content/result + Details；edit diff 不是可选装饰。
- `compactionStartMsg/compactionMsg`：Attempt、Retrying、ErrorMessage、Summary 与统计。
- `contextMeter`：provider/appended/streaming、Measured、compactions、last reason/before/after。
- `gitInfoMsg`：branch、ahead、files、ok；只回 ChangedFile 不够。
- `SlashOutcome`：Handled、Kind、Message、Prompt；插件 hybrid 同时有 Message 和 Prompt。
- Resume：完整展示 History、过滤后的 InputHistory、运行中 TurnID/AfterSeq/ReplayTo/replay/truncated。
- `/copy`：client 只从 main-stream EvTurnEnd 缓存最后一条非空 assistant 文本；New 清空，Resume/Tree/Rewind 等
  从 History 重建，side `/btw` 和空回复不覆盖。剪贴板调用和不可用时的文本降级留 UI，不新增 core RPC。

---

# 第四部分：文件级迁移清单（最终）

| 文件 | 动作 | 目标 |
|---|---|---|
| `session.go` | Runner、持久化、prompt、资源生命周期迁 core；transcript replay helper 可留 UI | `core` + 薄 client 适配 |
| `reload.go` | 配置和重装配迁 core；UI 只显示结果 | `core` |
| `new.go` / `resume.go` | 会话操作迁 core；picker、history 渲染留 UI | `core` + `tui` |
| `host.go` | `renderSession` 先迁报告层，再删除 Host 实现 | 删除 |
| `contextmeter.go` | 计算与不变量迁 core，发完整 EvUsage；UI 只投影 | `internal/core` 的 usage 实现文件 |
| `gitinfo.go` | git 执行与解析迁 core；状态栏消费 GitInfo | `internal/core` 的 gitinfo 实现文件；协议类型始终在 core 包 |
| `remotecontrol.go` | server/bridge/权限归 core；UI 显示和 echo 适配 | `core` + `tui` |
| `skillmcp.go` | 数据、带 args 的一次性选择和正文展开迁 core；picker/参数表留 UI | `core` + `tui` |
| `options.go` | 拆完整 core.Config 与 UI Version/InitialInput | 两侧各自配置 |
| `run.go` | core 启动、chan 共用 collector/跨进程 EvDiag、State.Exists；alt-screen/terminal 和 cli/ui 提示格式化留 UI | `core` + `tui` |
| `bridge.go` | run pump 归 core；保留 Event→tea.Msg 和背压适配 | `core` + `tui` |
| `msgs.go` | 保留 UI 值消息，按无损事件矩阵调整 | `tui` |
| `slash.go` | 注册表和解析迁 core；补全菜单留 UI | `core` + `tui` |
| `modelpicker.go` | 保留弹层，改 core.ModelChoice/State | `tui` |
| `compactstate.go` | core 操作三态；UI 保留 Attempt、Enter/Esc/allowlist 键盘状态 | `core` + `tui` |
| `model.go` | 命令业务移除；保留键位、渲染、lastAssistantText | `tui` |
| D 类 22 文件 | 保留渲染/本地交互，按数据源调整 | `tui` |

不再给“core 净增 2,700 行”或“contextmeter/gitinfo 净删除 576 行”的估算：前者把不同分类混算，后者把必须保留的
计算、解析和测试误写成净删除。工作量以本清单和阶段 golden 为准。

---

# 第五部分：47 个测试文件的完整迁移矩阵

下表逐名列全 47 个文件。`coretest.Fake` 只用于 UI 单测；S0 的真实链路 golden 跨阶段保留，不能随业务测试迁移而删除。

| 类别 | 测试文件 | 处理 |
|---|---|---|
| 纯 UI / 本地交互 | `banner_test.go` `cardnav_test.go` `compactioncard_nav_test.go` `compactioncard_test.go` `input_test.go` `input_vim_test.go` `model_vim_test.go` `rebuildcard_test.go` `resumehint_test.go` `sanitize_test.go` `selection_test.go` `skillargs_test.go` `spinner_test.go` `statusbar_test.go` `streamwrap_test.go` `subagentpanel_test.go` `theme_test.go` `thinking_stream_test.go` `throughput_bench_test.go` `toolcard_test.go` `toolcard_render_test.go` `transcript_test.go` `transcript_bench_test.go` `transcript_content_test.go` `transcript_hostile_output_test.go` `vim_test.go` | 保留；数据源换 core DTO。包含原矩阵遗漏的压缩卡导航用例；resume hint 格式化随 helper 迁 `cli/ui`。skillargs 的参数槽发现/values→Args 改测 core/helper；transcript_content 的 BridgeEmitsThinking 留 UI 验证后缀累积，不能整文件机械迁移 |
| core 业务迁移 | `bridge_test.go` `compact_test.go` `compaction_plan_sequence_test.go` `contextmeter_test.go` `gitinfo_test.go` `new_test.go` `reload_test.go` `remotecontrol_test.go` `resume_test.go` `resume_compaction_test.go` `session_test.go` | 业务部分迁 core，包含原矩阵遗漏的 git 解析用例；bridge 的 UI 适配/send_wait 留下。session 的 transcript/tool-card/sub-agent-note 重放、resume 的 picker/modal/layout/history、compact 的 drawer/run-refusal 用例留 UI，不按整文件搬迁。另保留 client+core 集成 golden |
| 面板 + 数据拆分 | `ask_test.go` `compactstate_test.go` `diag_test.go` `model_test.go` `modelpicker_test.go` `perf_test.go` `slash_test.go` `skillmcp_test.go` `status_test.go` `statuspanel_test.go` | UI 用 Fake 测请求和渲染；core 用 faux provider/临时 store 测真实行为。真实会话 status 用例进 S0 golden；bridge send_wait 留客户端；技能 chips 组合/args/一次性清空迁 core |

## 必补的测试接缝

1. **S0 golden 先存在再迁移**：事件、transcript、usage、持久化、错误与取消都要有旧实现基线。
2. **完整序列化矩阵**：每个 Kind、Ask、图片、Details、错误和非法参数降级 round-trip；不能以 grep `chan<-` 代替。
3. **真实 core 集成**：Fake 之外，client+core 用 faux provider 跑同一脚本；比较关键事件与 transcript，不只比较 Kind。
4. **背压/关停**：通道满时控制请求仍可完成；Close 可解除；取消后部分结果落盘再关闭资源；无 goroutine 泄漏。
5. **Usage 与渲染无损**：旧 meter 与新 Usage 数值一致；tool diff/raw args/compaction error/retry/thinking 不丢。
6. **多客户端（S6）**：owner/observer、权限归属、其他客户端 Prompt/TurnEnd 广播、AfterSeq 重放和截断重同步。
7. **`/copy`**：最后非空 main 回复、side `/btw` 不覆盖、空回复不覆盖、New 清空、Resume/Tree/Rewind 从 History 重建、
   aborted 非空回复可复制、其他客户端 turn 更新、clipboard 不可用降级。
8. **启动/reload**：完整 flag/file 配置、显式零值、PIGO_VERSION、prompt 模板、approve、no-tools/no-skills、图片预填与冷启动一致。
9. **资源与安全语义**：反复 new/resume/reload 的 Env lease、旧后台任务、不同 cwd、重复 Close；TUI 本地权限模式不变；
   `/trust once` 不落盘、off 清 session trust；技能 args 顺序与一次性展开；synthetic turn 不显示为用户发言。

至此，组件清单不再与主规格争夺协议定义；实现时若发现遗漏，先修改主规格契约和测试，再更新本附录的迁移去向。
