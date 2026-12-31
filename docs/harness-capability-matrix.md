# Harness 能力矩阵与对标基线

> 状态：living document（活文档）。本文由 US-001（#247）产出，是 harness engineering 路线图的对标基线。后续每个 US（#248–#253）在落地时应回到本文更新对应行的"现状"与"缺口"状态。
>
> 关联文档：
> - PRD：`tasks/prd-harness-engineering.md`（六个维度的原始盘点与 User Story 定义）
> - pi 源码映射：`tasks/research-pi-agent-loop-go-mapping.md`（TS→Go 控制流与钩子契约）

## 什么是 harness engineering

一个 Agent 的质量不只取决于底层大模型，还取决于包裹在模型外面那层"脚手架"（harness）：上下文如何组织、工具结果如何裁剪、失败如何重试、任务如何被引导（steering）、长会话如何压缩、危险操作如何设护栏。本文中 **harness 层** 指：

- `internal/runtime`——loop（两层循环 + 六钩子）、prompt（系统提示分层）、compaction（自动压缩）；
- `internal/agenttool`——tool executor（三段式执行）与各具体工具；
- `internal/provider/transport`——连接期重试与流式失败模型。

即所有"非模型推理本身"的编排逻辑。

## 对标来源约定

- **pi**：源码精读自 `/Users/chaoyuepan/ai/pi`（映射见 `research-pi-agent-loop-go-mapping.md`）。当无法定位到精确 pi 源码行时，本文描述"被对标的行为"而非杜撰文件路径。
- **Claude Code (CC)**：以其公开可观察的 harness 行为为准（system-reminder 语义、工具输出裁剪、结构化遥测等），不引用非公开实现。

## 能力矩阵总览

| # | 维度 | 现状 | 已验证的现有实现（pigo 源码） | 主要缺口 | 优先级 | US / Issue |
|---|------|------|------------------------------|----------|--------|------------|
| 1 | 上下文管理 | 部分 | 系统提示三层分层；**base 指令含 Context discipline（先检索再分段读、不重复读、输出不进回复等）且不再复述工具指南**；**技能默认紧凑索引（name + 一句话摘要 ≤160B + location，`[skills] index` 可切 names/full）**；`GetSteeringMessages` / `PrepareNextTurn` / `ShouldStopAfterTurn` / `GetFollowUpMessages` 钩子；阈值自动压缩；**请求视图旧工具结果折叠（microcompact：触发点 75% 处按确定性消息估算把陈旧大结果换成稳定占位符，保护最近 6 条/错误/question/task/task_output/todo/技能正文读取/小结果/图像，持久历史与压缩输入不变，压缩触发与遥测按折叠后的视图计）**；**多提醒合并为一条 `<system-reminder>` 共享前导**；压缩中摘要的推理与正文实时流式可见（TUI / REPL / stream-json / host v2 `compaction.progress`）；压缩检查点带**用户指令区**（`## User Instructions`：滚动摘要 + 本窗口原话，见 §自动压缩），长会话多次压缩不丢原始要求；摘要超限不再永久失败（第一轮流式 → 全量 transcript + 第一轮结果的一次同模型重写 → 确定性硬截断/最小检查点 + 提示/降级元数据；provider 异常中断并保持等待重试压缩态） | **MCP 工具声明仍全量常驻每次请求**（延迟加载/`tool_search` 未实现）；AGENTS.md 为静态一次性注入 | **P0**（MCP 延迟加载） | US-002 → #248；`tasks/spec-compaction-overlimit.md`；`tasks/research-context-management.md` |
| 2 | 工具结果裁剪 | **已完成**（US-003/004 落地 + 上下文管控刷新） | `read` 2000 行 / **50 KiB 双上限**（页脚报实际停止位置与下一个 offset，长行 rune 安全）；**`grep`/`find`/`ls` 200 条 + grep 单行 500 字节**；`webfetch` 字节 + **40 KiB** Markdown 上限（rune 安全）；`bash` 输出 30 KB 字节上限（US-003/#249）；executor 层统一字节预算 `clipToolResultContent` + `MaxResultBytes`（100 KB 兜底，US-004/#250）；**请求视图过期结果折叠**在压缩前回收大结果 | 无 artifact spool / 单个结果"超限落盘 + 指针"；子 Agent 报告 inline 上限未收紧 | ~~P0~~ 已闭环 | US-003 → #249<br>US-004 → #250<br>`tasks/research-context-management.md` |
| 3 | 韧性与重试 | **已完成**（US-006 落地） | 传输层连接期重试（仅 429/503/529，尊重 Retry-After，绝不重放已消费流）；工具执行失败分类 + 有限重试（`isRetryableToolError` / `MaxToolRetries`，退避可被 ctx 取消，2026-09 刷新确认） | 无 | ~~P1~~ 已闭环 | US-006 → #252 |
| 4 | Steering & 中断 | 部分 | `GetSteeringMessages` 每轮工具执行后注入 | steering 触发/来源较薄；无标准化运行时中断—引导 UX | P2 | 记录于本文（见 §Steering），并入 US-002 注入机制协同 |
| 5 | 子 Agent 编排 | 较完整 | `SubAgentTool`、goroutine/process 两种隔离、`RunSubAgentOnce`；`task` 派发必须显式给定精确 provider/model（`list_models` 工具列出可用配对、窗口与来源，未知/默认 128K 窗口被拒）；子 Agent 可观测性（规格 `tasks/spec-tui-subagent-display.md`）：常驻底部状态栏新增可点击的 `◈ N` 子 Agent 项，点击后在状态栏上方展开可切换的状态抽屉、`task` 卡完整下发参数、预览/全屏查看器按需拉取完整转录（`session.subagentTranscript`，可选能力 `SubAgentTranscriptHost`，不扩 `Host` 36 方法）、runtime `subAgentDigest` + 实例 spool 溢出（`min(32 MiB, 128 MiB/n)`，每会话 256 MiB 配额含 64 MiB 保留）、TUI `viewStore`（8 MiB RAM + 32 MiB 临时文件，`viewsMaxDisk` 160 MiB）+ 有界 `blockRowSource`/`lineWindow`、retired 最终快照与按 `watchId` 的 pin/Release | 基本满足，本轮不作为重点（可观测性细节已落地；ACP 不投影子会话、process 隔离子 Agent 不建状态行/不可查看） | — | 不在本轮范围（PRD Non-Goal） |
| 6 | 可观测性 | **已完成**（US-005 落地 + #569 契约化） | 事件流（`AgentEvent` 含 `CompactionEvent` / `CompactionStartEvent` / `CompactionProgressEvent`——压缩期间以累计快照实时流式送出摘要的推理与正文）；headless stream-json 导出；plugin `OnEvent` 钩子；结构化遥测累计器（轮次/工具耗时/截断/compaction/上下文占用，`internal/runtime/telemetry.go`）；版本化导出 schema（`TelemetrySummary`，`pigo.telemetry/v1`）+ golden 一致性测试（#569）；TUI 侧消费 `internal/agenthost` 的事件面与投影（`ToolUpdate` 已从事件面删除，工具进度走与具体工具无关的附件通道，见 `tasks/spec-tui-host-split.md` §4.9）；子 Agent 完整转录按需查看（状态栏子 Agent 项、可切换状态抽屉、预览抽屉、全屏查看器；`session.subagentTranscript` 只读方法 + 4 个 wire DTO） | OTel/外部后端导出仍属 Non-Goal | ~~P1~~ 已闭环 | US-005 → #251<br>#569（契约化） |
| 7 | 安全护栏 | 部分 | trust 三态（目录信任 + 副作用工具确认）；`--approve`；host 传输侧护栏（P6）：`--http` 默认关闭且默认只绑 loopback、远程需 `--http-allow-remote`+TLS、owner/observer 双 token、Host/Origin/CORS 门、cwd 白名单与 `session.invoke` 命令白名单、`/sh` 需命令白名单与 `--http-allow-shell` 双开关、`/trust` 永不远程可达、`--approve` 仅本地 socket 会话（只读部署用 `--http-deny-side-effects`）；远程 TUI 的只读观察者（P7）：observer token 的 attach 只拿到观察者角色，界面对观察者写明只读并本地拒绝提交与取消、Esc 退出、退出只 detach 不关会话，属主的权限/提问面板仍由同一对操作员通道回答（无答案即拒绝，`internal/cli/tui/readonly.go`、`internal/hostremote`） | 与 harness 其他机制未打通；无按工具/操作粒度的统一策略入口 | P2 | 记录于本文（见 §安全护栏），协同设计留作后期 US |
| 8 | ACP server（stdio） | **已完成（A1+A2）** | `pigo acp`（`cmd/pigo/acpcmd.go` 装配；`internal/acp` 实现）：ndjson 上的 ACP v1 server，**每个 ACP 会话就是一个 `agenthost.Host`**（会话循环、工具、权限门、hooks、MCP、memory、sub-agent、JSONL 持久化全复用）。已实现 `initialize` / `authenticate` / `session/new` / `session/prompt` / `session/set_mode` / `session/set_config_option` / `session/close`，通知 `session/cancel` 与入站 `$/cancel_request`，出站 `session/update`（文本/思考/工具卡片/usage/notice）与 `session/request_permission`（固定三选项、fail-closed）、`elicitation/create`（`form`，能力门控）；**A2 已落地**：`session/load`（不活跃会话先同步回放历史再启动事件泵；活跃会话走 emit gate 回放——泵继续消费并缓冲帧、历史写完后按序 flush、期间有新帧则 flush 后 `-32900` 并保持 `idle`）、`session/resume`（不回放；活跃会话校验 MCP 规范化快照）、`session/list`（store + 活跃会话覆盖、`updatedAt`/`sessionId` 降序、`cwd` 过滤、键游标、每页 50）、`session/set_title`（规范化 + 200 runes、立即持久化）、`session/delete`（活跃先 close 成功再删、未知 id 幂等 `{}`）；客户端 MCP 的**规范化快照**（transport 归一、`env`/`headers` 排序、`args` 保序）只存内存、不写 JSONL；同一会话 prompt 按**读循环到达顺序** FIFO 串行（`NoQueue` + 取消所有者/决策屏障；到达序由 `internal/jsonrpc` 的 `ConnConfig.OnInboundArrival` 钩子保证）；客户端 `mcpServers` 经 `run.WithMCPServers` 合并、`--no-tools` 忽略客户端 MCP、参数校验 `-32602`；`--read-only` 只给 `plan`；stdout 只有 JSON-RPC（诊断走 `diag.Diagf`）；不适用启动参数以退出码 2 拒绝。验证：`internal/acp/*_test.go`（协议契约、会话状态机、权限/提问、到达序边界、走查诊断、响应字段集合、A1 对抗与真实 host 端到端；A2 的回放/加载/列表/标题/删除/MCP 快照/elicitation 边界：`replay_test.go`、`session_load_test.go`、`session_load_active_test.go`、`session_load_cancel_test.go`、`session_list_test.go`、`session_title_test.go`、`session_delete_test.go`、`mcpsnapshot_test.go`、`elicitation_boundary_test.go`）、`cmd/pigo/acpcmd_test.go`（参数面与退出码）、`internal/acp/soak_test.go`（`PIGO_SOAK=1` 门控的进程内长稳，纳入 CI 进程内长稳） | **A3 与基线外**：客户端 `fs/*` / `terminal/*` 桥接、sub-agent 子会话投影、`session/options`/`fork`/`set_model`、`additionalDirectories`/`systemPrompt`/初始 `configOptions`、ACP 的 HTTP/WebSocket 传输、ACP 会话内热重载；真实编辑器（Zed 等）手工验收与真实 provider 联网 e2e 未做（验证来自自动化测试） | P1 | `tasks/spec-acp-osc.md` §7 工作流 A（A1+A2 已落地，A3 待做） |
| 9 | 终端状态/恢复（OSC 7501 / OSC 7577） | **已完成（B1+B2）** | OSC 7501（Program Status）：`Model.programStatus()`（`internal/cli/tui/programstatus.go`）按固定优先级每帧产出唯一状态并接到 `View()` 的两条返回路径——quitting→`done`("Session closed") > 权限→`blocked`(kind=permission) > 提问→`blocked`(kind=question) > 压缩门控→`blocked` > 运行/维护/compact/shell busy/后台 subagent→`working` > `idle`；公共字段 `app=pigo`、`title=pigo`、根记录 `id=""`，`title`/`message` 在线上经 x/ansi base64 编码，消息是固定常量（不含 prompt/路径/命令/输出），后台 sub-agent 用 `m.subagents.active()` 计数而不逐帧采样 `SubAgentsSnapshot()`。OSC 7577（Program Resume）：`BuildProgramResume` + `Model.programResume()`（`internal/cli/tui/programresume.go`）在五个条件全满足时产出 `<abs pigo> [安全 flag...] --resume <sessionId>` + 绝对 cwd；`cmd/pigo/resumeargs.go` 从已解析 `cliOptions` 白名单重建 `ResumeArgs`（排除 `--api-key`/`-k`、`--cwd`/`-C`、`-p`/`--print`、`--image`、`--output-format`、`--resume`/`--continue`、`--list-sessions`、`--no-tui`、`--github-*`、`--subagent-rpc`、`--dream*`、`--version`、`--credential`；含控制字符/非法 UTF-8 的 flag 对整对丢弃并走 `diag`；可执行路径取绝对 `os.Executable()`，失败回退裸名 `pigo`），并在 `dispatch` 启动本地 TUI 时注入 `tui.Options.ResumeExecutable`/`ResumeArgs` | **限制**：`pigo attach --tui` 暂不注入恢复命令（只报 OSC 7501）；`--api-key` 不恢复（恢复进程靠环境/config/pigorc/凭据文件）；SIGINT 且 stdin 非 TTY / panic / `Program.Kill()` / 外部 ctx 取消不渲染最后一帧（终端可能留过期记录），而 SIGTERM 保留、用户主动退出清除、SIGHUP/崩溃保留；仅 title-only（`session/set_title` seed）会话恢复为空对话；恢复不保证未完成 turn 的流式内容；超过 64 参数或 2048 字节的报告由 x/ansi 先 clear 再 report（pigo 不截断）；`OSC7577_TOKEN` 只由终端设置、渲染层读取，pigo 不读取不记录；OSC 7511 不实现（无公开规范）；不使用 `error` 状态 | ~~P1~~ 已闭环 | `tasks/spec-acp-osc.md` §7 工作流 B（B1+B2 已落地） |

> 优先级判据：**P0** = 影响面最大、是长任务上下文溢出/CC 标志能力的直接诱因；**P1** = 支撑鲁棒性度量与错误恢复；**P2** = 次优先级，本文仅记录、协同设计后期展开。
>
> **2026-12 新增维度**（ACP server 与终端状态协议）：本表新增维度 8（ACP server（stdio））与维度 9（终端状态/恢复 OSC 7501/7577），规格见 `tasks/spec-acp-osc.md`。维度 8 的 A1 与 A2 均已落地：`pigo acp` 以 stdio ndjson 讲 ACP v1，每个 ACP 会话是一个 `agenthost.Host`（复用会话循环、工具、权限门、hooks、MCP、memory、sub-agent 与 JSONL 持久化），已实现 `initialize`/`authenticate`/`session/new`/`session/load`/`session/resume`/`session/list`/`session/set_title`/`session/delete`/`session/close`/`session/prompt`/`session/set_mode`/`session/set_config_option` 与 `session/cancel`、`$/cancel_request`、`session/update`、`session/request_permission`、`elicitation/create`，同会话 prompt 按读循环到达顺序 FIFO 串行（`NoQueue` + 取消所有者/决策屏障），客户端 `mcpServers` 合并进本会话并保留规范化快照；A2 追加了 `session/load` 的历史回放（不活跃在启动泵之前，活跃走 emit gate 不丢帧）、`session/resume`（不回放、MCP 快照一致性）、`session/list`（store + 活跃覆盖、键游标分页）、`session/set_title`（规范化 + 200 runes、立即持久化）与 `session/delete`（活跃先 close 成功再删、未知 id 幂等），`initialize` 的能力声明与方法集现已一致。维度 9 的 B1（OSC 7501 状态）与 B2（OSC 7577 恢复命令 + 安全参数白名单 + README 终端集成说明）均已落地：TUI 每帧报告 OSC 7501 状态（含退出前 `state=done`），会话落盘后报告 OSC 7577 恢复命令（用户主动退出清除、SIGTERM/崩溃/终端关闭保留；恢复命令由白名单重建，不含 `--api-key`、`--cwd`、`-p`、`--image` 等，控制字符/非法 UTF-8 的 flag 对整对丢弃；`--api-key` 不恢复；`pigo attach --tui` 暂不注入；OSC 7511 不实现）。对既有维度的影响：两个新维度都不改变维度 1–7 的行为——ACP 的权限/提问复用维度 7 的同一条权限门（`allow_always` 只授该会话、不写 trust.json），问题工具在 ACP 下走 `elicitation/create` 而不是 TUI 提问面板。
>
> **2026-12 刷新**（子 Agent 可观测性与查看器）：落地 `tasks/spec-tui-subagent-display.md`。运行中的子 Agent 不再只在旧的内联列表里显示：常驻底部状态栏不再被覆盖，而是新增可点击的 `◈ N` 子 Agent 项（为 0 时隐藏），点击后在状态栏上方展开可切换的状态抽屉（每行 spinner/序号/描述/活动/耗时/tokens，最多 6 行 + 溢出摘要；抽屉未打开时不占行，结束即移除、最后一个结束后自动关闭并恢复原状态栏逐字节内容），`task` 卡在报告上方完整列出下发参数与 prompt（折叠与展开一致），点击状态行或选中 Enter 打开预览抽屉、再 Enter/点击进入全屏查看器（与主 transcript 同套样式但无行数/参数截断，`Tab`/`Shift+Tab` 切换、滚动与尾部跟随、阻塞层挂起、Esc 退出；已结束子 Agent 只在结束当下全屏打开时拉取最终快照并冻结，退出后不可重开）。完整转录按需经 v2 只读方法 `session.subagentTranscript` 拉取（可选接口 `agenthost.SubAgentTranscriptHost`，不扩 `Host` 36 方法、不新增 capability，权限同 `session.history`），runtime 以 `subAgentDigest` 维护完整块并受 `min(32 MiB, 128 MiB/n)` 与每会话 256 MiB 实例 spool（64 MiB 保留）约束，TUI 以 `viewStore`（8 MiB RAM + 32 MiB 临时文件，合计 ≤160 MiB）与有界 `blockRowSource`/`lineWindow` 承载。对 harness 的影响主要在维度 5（子 Agent 编排：可见性与转录按需可查）与维度 6（可观测性：`session.subagentTranscript` + 4 个 wire DTO）；process 隔离子 Agent 不建状态行、不可查看，ACP 仍不投影子会话。规格见 `tasks/spec-tui-subagent-display.md`。
>
> **2026-12 刷新**（远程 TUI，P7）：`pigo attach --tui` 把同一套 `internal/cli/tui` 接到远程会话上——`internal/hostremote` 把已连接（本地 socket 或 HTTP + SSE）的 `hostclient` 适配成 `agenthost.Host`，`tui.RunWithHost` 与本地入口共用同一条运行尾巴，`ask.request` / `permission.request` 走与本地相同的 `OperatorChannels` 面板。对 harness 的影响仍在维度 7：observer token 的远程 TUI 是**只读**的（界面对观察者顶部写明只读、本地拒绝提交/取消、Esc 直接退出、退出只 `session.detach` 不关闭属主会话），属主侧的权限确认依然「没有答案就是拒绝」；重建（`resync.required` → 权威历史）以 host 的记录为准重置对话区，未提交那一轮的流式尾巴保留。工具交互 wire（`tool.attach` / `tool.input` / `tool.detach`）已随 P7 落地，`tools.attach` 只授予 owner。
>
> **2026-12 刷新**（host 协议 v2 与本地传输）：`pigo serve` / `pigo attach` 迁到 v2 线协议（`internal/hostapi`，受控 JSON-RPC 2.0 NDJSON）与 `internal/hostmanager` 业务层；`internal/hostserver` 只剩本地传输（POSIX unix socket / Windows 命名管道，统一由 `internal/hostpath` 给出），新增单实例建议锁（`server.lock`）与 daemon 就绪标记（`.daemon-ready`）。会话属于创建它的**租约**（本地即连接），`session.prompt` 立即返回并排队（不再报 busy），输出是带 `epoch` + 递增 `seq` 的有序事件流（`done` 结束一轮），运行中可只读观察并在 turn 结束后接管。**修正 2026-11 的两处描述**：非信任目录的副作用工具确认与 `question` 工具提问不再是事件，而是服务端发起的反向请求 `permission.request` / `ask.request`（id 带 `srv-` 前缀，走会话属主的控制流）；`pigo serve --approve` 不再使用共享的 `trust.Manager` session map，只经会话的 `Spec.Approve` 对本地 socket 会话生效、随 owner 变化清除。`session.setModel` 在 turn 运行中写为 pending（下一轮生效），只有压缩/重建/重载等维护操作期间才返回 `ERR_BUSY`（取代 2026-11 的 `CodeBusy` 说法）。`internal/hostapi/legacy` 与旧的 `hostserver` 实现已删除；v1 host 需要重启。设计见 `docs/architecture.md` §6，规格见 `tasks/spec-host-standard-interface.md`（P0–P7 已落地）。**P6 为 harness 安全护栏加上的东西**：第二条传输 `pigo serve --http`（`POST /v2/rpc` + `GET /v2/events` SSE，复用同一个 `hostmanager`）默认关闭、默认只绑 loopback，非 loopback 必须 `--http-allow-remote` 加 TLS；owner / observer 是两个独立 token（`http.token` / `http.observer.token`，只对当前用户可读，日志只打印路径）；租约在 HTTP 上是滑动 TTL（默认 60s，由合法 RPC、ticket 签发、SSE 打开与成功写出的帧续租）；Host / Origin / CORS 三道浏览器安全门跑在鉴权之前；cwd 白名单（默认只允许 host 启动目录，符号链接解析后判定）、`session.invoke` 命令首 token 白名单、`/sh` 需命令白名单与 `--http-allow-shell` 双开关、`/trust` 永不远程可达；`--approve` 只作用于本地 socket 会话（与 `--http` 同时给会告警，HTTP 会话从不预授信副作用工具并在接管时清空会话授权），只读部署用 `--http-deny-side-effects`；wire 路径上的 prompt 只接受内联 `content`，不读 host 本地图片路径。也就是说，维度 7 的护栏不再只由持久信任存储与终端提问承担，而是多了一道可远程暴露、默认全关的传输边界。
>
> **2026-11 刷新**（UI / Host 拆分）：新增常驻 host 能力——`pigo serve`（前台 / `--daemon` / `status` / `stop`）把 provider、工具、会话与持久化收进单个守护进程，`pigo attach` 作为行式客户端经本地传输（POSIX 上的 unix socket，Windows 上的命名管道，统一收敛在 `internal/hostpath`）驱动它，协议见 `internal/hostapi`、设计见 `docs/architecture.md` §6。对 harness 的影响集中在维度 7（安全护栏）：非信任目录的副作用工具确认由终端提问改为 `permission_request` 事件交给**会话属主连接**回答，无答案（超时 / 取消 / 断开）一律拒绝；`serve --approve` 的 session trust 授予 server 实际使用的那个 `trust.Manager`。其余维度行为不变。
>
> **2026-12 刷新**（TUI / host 拆分）：`internal/cli/tui` 的运行时状态、run 装配与命令目录整体搬进新的 `internal/agenthost`——每个 run 的状态机、`Snapshot`/`Commands`/`Skills`/`SessionView` 投影、`Invoke` 的单一路径（每命令临时对象 + baseline diff + delta 提交）与 `AttachTool` 交互通道；TUI 只读投影，不再持有 runtime 对象。`internal/cli/tui` 的生产 import 集合由 `internal/cli/tui/layers_test.go` 的 `TestLayers` 钉死（10 allow / 14 deny：不再 import `runtime`、`session`、`cli/run`、`hooks`、`trust`、`memory`、`plugin`、`mcp`、`builtinskills`、`cli/{prompts,headless,memstatus,status,perfcmd}`）。**REPL 未迁移**：`--no-tui` 的行式 REPL 仍走 `internal/cli/run` 与 `internal/cli/prompts`，命令可见面、hooks 与压缩行为不变。影响维度 6（可观测性）：TUI 消费的事件面收敛为 `agenthost.Event`，`ToolUpdate` 已从事件面删除——工具进度改走与具体工具无关的附件通道（`agentcore.ToolSession`；`Kind`/`Data` 由工具与前端自定、host 不解释，前端遇到未知 `Kind` 降级为 `Text`），对用户无可感知变化（旧 TUI 本就丢弃该帧）；这是内部变更，不构成对外破坏——`internal/agenthost` 是新内部包；线协议本身随后由 host 协议 v2 重定义（见上面的 2026-12 host 协议刷新与 `tasks/spec-host-standard-interface.md`）：v2 事件流用 `tool.start` / `tool.end` 表示一次工具调用的起止，**不再有 `tool_update` 帧**，工具进度的持续输出走附件通道（P7 的 `tool.attach` / `tool.input` / `tool.detach` 与无序号控制通知 `tool.view` / `tool.closed`，已随 P7 落地）。TUI 的命令可见面同步收窄：`/help` 与补全只列它真正实现的命令，REPL-only 的内置命令输入报 `unsupported in the TUI`；`/rebuild`、`/memory` 由 TUI 自己补进列表。维度 7（安全护栏）行为不变：非信任目录的副作用工具确认仍由 host 的提问通道承担。技术规格见 `tasks/spec-tui-host-split.md`。
>
> **2026-11 长稳刷新**：`go tool longstay` 在 Windows 命名管道与 Linux unix socket 上运行同一对多 host/client 场景，除生命周期与事件连续性外，还按可配置强度执行真实 shell/后台任务、文件写改、图片、回环 webfetch、memory、todo 和 schedule 工具，逐阶段核对 thinking/正文/参数、工具结果、磁盘后置条件及最终 transcript；动态任务与提醒 ID 只取当前 turn 的真实结果。`task` 覆盖同步/异步子 Agent、真实嵌套 read、job 列表/等待/批量 fan-in/wait_all、自动 follow-up、失败传播、progress/done 和父子 session transcript，并可用 `-require-task-coverage` 强制每类证据出现。
>
> **2026-11 刷新**（会话内切模型）：host 协议新增 `session.setModel`，在**空闲**会话内换模型而不重建会话——工具、memory、MCP、hook 与对话保留，只替换每轮使用的 model/provider/stream，并**按新模型重新解析压缩计划**（窗口、输入预算、触发点，都在会话自己的 cwd 里解析，因为策略命令属于那个目录）。行的维度 1（上下文管理）因此多一条保证：压缩阈值不再只在新进程启动时正确，切换模型后也正确；`LiveConfig.RefreshCompaction` 是 REPL/TUI 侧同一件事的唯一配对点（`/model`、`/reload`、`/btw` 都经过它），host 侧则由 `envAgent.SetModel` 承担。进行中的 turn 以 `CodeBusy` 拒绝切换：那一轮已按旧模型预算决定过是否压缩（v2：turn 运行中 `session.setModel` 记为 pending，下一轮生效；仅压缩/重建/重载等维护操作期间返回 `ERR_BUSY`，见上面的 2026-12 host 协议刷新）。长稳的 `-model-switch-every` 用 mock 实际收到的请求（而不是 RPC 成功）证明新模型真的在作答。
>
> **2026-10 刷新**（#546）：provider 层的三种线上协议收敛到 `internal/provider/turn.go` 的共享 `assistantTurn`；新增跨协议一致性测试作为回归网。Responses driver 从 `openai-go` SDK 切换为自有 SSE 解码器 + 共享 transport，`go.mod` 随之移除该依赖及 4 个传递依赖。协议选择与 `--protocol openai/resp_api` 的用户可见行为不变。
>
> **2026-12 刷新**（会话 shell）：一个会话现在只有**一套** bash 执行环境（`internal/sessionshell`，取代每次调用各建一个解释器的 `internal/shellrun`）。pigorc 求值、bash 工具、hooks、compaction 策略命令与新的 `/sh` 斜杠命令都跑在它上面，状态（变量/函数/别名/工作目录）跨命令保留，shell 选项/trap/位置参数不保留；前台命令（bash 工具、hook、pigorc、`/sh`）串行地**直接在 root shell 上执行**、不派生子 shell，被中断时保留已执行的部分（bash 语义）；前台超时默认**强制中断**（Ctrl-C 语义，已执行部分保留），只有显式 `backgroundable` 的调用才在超时后转入后台并继续占用 shell；`run_in_background` 是非阻塞入口，跑在状态副本上并发执行、不写回。bash 工具新增 `description`，TUI 工具卡与 sub-agent 概览用它标识一次调用。子 session（子 Agent）每次 spawn 从会话已提交状态 fork 一个**子 shell**（看得到父会话的 `export`，改不到父会话），子 shell 归属 fork 它的 shell，`Close()` 递归关闭整棵树。影响维度 5（子 Agent 编排：子 Agent 的 bash 环境与父会话隔离但继承其已提交状态）与维度 7（安全护栏：会话 shell 仍不是 OS 沙箱，目录访问限制留作后续迭代）。阶段二把 shell 变成面向 agent 的封装：pigorc DSL（`option`/`hook`/`provider`/`model`/`agent`/`mcp`）改为会话 shell 的 harness 命令，记录进会话级**实时配置存储**并即时通知 harness——hooks 下一条分发即用、provider/model 注册表即时更新、压缩计划下一轮重解析；`vfs`（只读 `pigo://` 树）、`agent list`、`sandbox status`（如实报告边界）成为 shell 内命令。工具准入边界、MCP 连接、skills 覆盖、sub-agent 工具仍需重新装配（`/reload`）才生效。技术规格见 `tasks/spec-session-shell.md`。
>
> **2026-09 刷新**（issue #572）：US-003/004（工具结果统一预算）、US-006（工具失败分类重试）、US-005（结构化遥测）均已落地，对应行的"现状/主要缺口"已改写为闭环状态。基线之外新落地且影响对标结论的能力：公开 SDK 包（#554）、SDK 结构化事件与自定义工具（#563）、裸 Provider 名解析（#564）、会话级定时提醒（#565）、在线模型发现（#566）、GitHub review webhook（#567）、凭证引用与子进程环境清洗（#568）、遥测导出契约（#569）、会话分享导出（#570）、沙箱文档（#571）。

---

## 维度 1：上下文管理

### 现有实现（已验证）

- **系统提示三层分层** —— `internal/runtime/prompt.go` 的 `BuildSystemPrompt`：
  1. base instruction（含 todo 引导），
  2. 环境块（工作目录、`GOOS/GOARCH`、日期），
  3. 从 `Root` 到 `WorkingDir` 的 AGENTS.md 链，general→specific 拼接，
  外加 `AppendInstructions`（`--append-system-prompt`）。
- **每轮钩子** —— `internal/runtime/loop.go`：
  - `GetSteeringMessages`（`loop.go` `afterTurn`，`hadToolExecution` 为真时于每轮工具执行后拉取并注入下一轮之前），
  - `PrepareNextTurn`（返回 `TurnUpdate`，可换 Messages / SystemPrompt / Tools / Model / ThinkingLevel），
  - `ShouldStopAfterTurn`、`GetFollowUpMessages`（外层循环）。
- **自动压缩** —— `loop.go` `maybeAutoCompact` + `internal/compaction/compact.go`：按 `ShouldCompact(tokens, ContextWindow, settings)` 触发，阈值为 `contextWindow - ReserveTokens`（默认 `ReserveTokens = 16384`，见 `internal/compaction/tokens.go`）。
- **压缩是粘性的（重试到成功）** —— `internal/runtime/compaction_retry.go`：阈值一旦越过，压缩失败不再是"非致命地继续"——上下文仍超预算，下一轮只会再撞一次阈值，于是每次失败都照常发 `CompactionEvent{ErrorMessage, Attempt, Retrying: true}`（失败仍可观测），再按 250ms→8s 指数退避重试，直到一次成功；`nothing to compact` 视为收束（重试改变不了）。等待绑定 run 的 context，中断 run 立刻结束重试并补发 `Retrying: false` 的最终失败，前端不会卡在"正在压缩"。摘要调用里的 panic 被 `attemptCompaction` 的 `recover` 转成可重试错误，不让一次适配器 bug 拖垮整个 run。TUI 的手动 `/compact` 同样粘性（`internal/cli/tui/compactstate.go`）：失败后停在压缩态、spinner 槽位显示 `compaction failed (attempt N): … · Enter retries · Esc quits`，Enter 或再敲 `/compact` 从头重试（失败尝试不写任何东西，重试即重新摘要原始历史）；输入框只收 `/status` `/session` `/memory` `/perf`（仅两次尝试之间）与 `/help` `/exit`，提问在击键层被挡下；`Ctrl+D`／`/exit` 永远可用，`Ctrl+C`／`Esc` 有尝试在飞时先中止、无尝试在飞时退出。stream-json 信封同步带 `attempt` / `retrying`（`compaction_start` 亦带 `attempt`），CI 可区分"还在重试"与"最终失败"。
- **检查点的用户指令区** —— `internal/compaction/userinstructions.go` + `agentcore.UserInstructionBlock`：技术摘要是有损的模型叙述，每轮重压缩又会在更薄的输入上重写；为防原始要求随压缩次数漂移，检查点额外持久化 `## User Instructions` 区，由两半组成——**滚动摘要**（`### Standing instructions`，同一次摘要调用顺带产出，把上一版回灌进 `<previous-user-instructions>` 因而累积；模型漏写时保留上一版而非清空）与**本窗口原话**（`### Verbatim requests (this window)`，由代码提取、不经模型）。指令的判定是保守的：`agentcore.UserMessage.IsSynthetic` 排除 harness 注入的用户角色消息（子 agent 后台报告、`Stop` hook 驳回指导语、`/goal` 续跑提醒），`/skill` 选择附带的整份 `SKILL.md` 展开也被剔除。预算：单条 1000 字符、整块约 6000 字符，超预算时最老条目先退化（已被滚动摘要吸收），最新要求始终完整；指令区计入 `EstimateTokens` 的 `CompactionMessage` 分支与 `compaction` 事件的 `tokensAfter`。落盘为 `checkpoint.md` 正文末尾的 Markdown 区（`ExtractUserInstructionsSection` 反向解析；旧文件按纯摘要加载），`/rebuild`、`/resume`、`CompactionMessage.Text()`、transcript 标记、HTML 导出与 `dream` 蒸馏均读整节；`PriorCheckpoint` 让 `/compact` 与自动压缩接续上一检查点而非重新开始。
- **检查点的技术细节（上一轮的发现）** —— `internal/compaction/summary.go`：摘要最容易丢的不是"做了什么"，而是"上一轮发现了什么"（某写法为何行不通、真实报错、从哪个函数续写、哪条命令带哪些 flag 跑通），这些只存在于对话里、任何文件都没有。三处配合按住所：①**位置可寻**——`serializeConversation` 在最后一条有正文的用户消息前插 `lastTurnDivider`（`--- most recent turn below (the work continues after this window) ---`），窗口本身即该回合或该消息无正文时不插；两套模板的 `<analysis>` 段解释该行并要求"分隔线之后全分辨率、之前按需压缩"，测试 `TestPromptsDescribeLastTurnDivider` 钉住提示词与常量的契约。②**问对问题**——`## Critical Context` 占位符点名四类：最近一轮的非显然发现、带 flag 的原样命令、文件内可续写位置（路径 + 函数/符号/行区）、环境事实（版本/工作目录/服务或 fixture）。③**命令可重跑**——命令必须是能照抄执行的形态，改述即失效。④**发现不许被压缩掉**——两套模板各加一节 `## Files & Code Map`（常量 `codeMapHeading`，两套模板与测试共享，防止只改一处导致第二次重压缩把该节丢掉）：记"每个文件里有什么"而不是"动过它"——文件的目的、关键符号、正在改的区域、**只读来排除的文件也照记**（"查过，不在这里"本身就是结论），并说明 harness 自己会附 `<read-files>`/`<modified-files>` 裸路径清单，故该节只写路径解释不了的东西。RULES 同时补三条行为约束：下一读者不该重新发现任何已确立的事实（**长度不够时压缩行文、永不压缩发现**）、先给地图再讲故事、被排除的路线连同排除方式一起写清（没写下来的死路会再走一遍）；更新模板另有"既有发现是最后才允许丢的"与"'不再是当前任务'不等于'不再相关'"。测试 `TestPromptsKeepTheCodeMapHeading` / `TestPromptsKeepSectionOrder` / `TestPromptsForbidReExploration` 钉住标题、位置与规则。另：`truncateForSummary` 由"只留头部"改为**保留首尾、丢中间**（首行说明跑了什么，末行说明结果如何），切点对齐 rune 与行边界以避免 CJK/emoji 乱码与半行。对照 crush 的 summary 模板（点名文件、精确命令、行号）补齐。
- **易失上下文的边界**：指令区刻意排除 harness 注入的易失消息（见下节缺口），使"压缩时丢弃易失 reminder"与"保留用户要求"互不冲突——前者按 `Origin` 过滤掉，后者逐字保留。

### 缺口

**无通用 `system-reminder` 动态上下文注入机制。** 当前无法按轮次注入待办状态、文件状态变化、预算告警等"易失上下文"。AGENTS.md 经 `BuildSystemPrompt` 一次性拼进系统提示后即固定，`prompt.go` 不含任何按轮次刷新的注入路径。

- **对标出处**：Claude Code 的 `<system-reminder>` 机制——按轮次注入被明确标注为"背景上下文而非用户指令"的易失消息（todo 列表状态、文件变更提示等），且不污染持久化会话历史。pi 侧对应"每轮工具执行后的 steering/上下文回调"语义（`research-pi-agent-loop-go-mapping.md` §3.2、§4 的 `getSteeringMessages` / `transformContext` 钩子契约）。
- **优先级**：**P0**（影响面最大，是 CC harness 的标志性能力）。
- **落地**：**US-002 → #248**。技术方向：复用 loop.go 已有的 `GetSteeringMessages` / `PrepareNextTurn` 钩子注入，避免新增并行注入路径；reminder 内容须标注为背景上下文，且与 compaction 协同——压缩时可安全丢弃易失 reminder，不被误纳入结构化摘要。

---

## 维度 2：工具结果裁剪

### 现有实现（已验证）

各工具自带的特化上限：

| 工具 | 上限常量（源码） | 值 |
|------|------------------|----|
| `read` | `readToolMaxLines` / `readToolMaxBytes`（`read_tool.go`） | 2000 行 / 50 KiB；单行 `readToolMaxLineLen` = 2000 字节；页脚给下一个 offset |
| `grep`/`find`/`ls` | `searchMaxResults`（`search_tool.go`） | 200 条匹配/条目；grep 单行 500 字节 |
| `webfetch` | `webFetchMaxBytes` / `webFetchMaxMarkdown`（`webfetch_tool.go`） | 响应体 5 MiB / 渲染 Markdown 40 KiB |

### 缺口

**缺口 2a：`bash` 工具输出无字节上限。** `internal/agenttool/bash_tool.go` 只有 `bashDefaultTimeout`（2min）与 `bashMaxTimeout`（10min）两个**时间**上限；`streamWriter` 把 stdout/stderr 全量累积进 `combined bytes.Buffer` 并原样作为结果内容返回，**没有任何字节上限或 head/tail 截断**。单条命令的海量输出（如 `cat` 大文件、冗长构建日志）可直接撑爆上下文。

- **对标出处**：pi 的工具输出裁剪——超阈值时保留 head + tail 预览、中间以明确的 `[truncated N bytes]` 标注（被对标行为，参见 `research-pi-agent-loop-go-mapping.md` 对工具结果整形的描述；pi 对流式工具输出统一做尾部保护）。
- **优先级**：**P0**（长任务上下文溢出的直接诱因）。
- **落地**：**US-003 → #249**。方向：新增 `bashMaxOutputBytes` 常量（可经配置层调整），超限时保留首尾预览 + `[truncated N bytes]` 标注，截断须发生在结果进入上下文之前。

**缺口 2b：executor 层无统一工具结果预算。** `internal/agenttool/tool_executor.go` 的 `prepare→execute→finalize` 三段式中，`finalizeToolCall` 只做 `afterToolCall` 字段级覆盖，**不对结果内容施加任何字节预算**。裁剪逻辑散落在各工具自身，任何未自带上限的工具（现在的 `bash`，以及未来新增工具）都能绕过裁剪。

- **对标出处**：pi 的统一结果整形——在执行器/批处理的结果整形阶段施加统一上限，各工具特化上限作为更严格的内层约束（`research-pi-agent-loop-go-mapping.md` §3.4 finalize 阶段 + PRD Technical Considerations "裁剪单点"）。
- **优先级**：**P0**。
- **落地**：**US-004 → #250**。方向：在 `tool_executor.go` 的结果整形阶段实现单一裁剪点，新增可配置的单条工具结果字节预算；`read` 行数、`search` 条数、`webfetch` 字节等特化上限作为更严格的内层约束继续生效。

---

## 维度 3：韧性与重试

### 现有实现（已验证）

- **连接期重试** —— `internal/provider/transport.go` 的 `connect`：仅在 **429 / 503 / 529**（`statusTooManyRequestsCF`）时重试，尊重 `Retry-After`（`retryAfter` 解析秒数或 HTTP-date），默认 `defaultMaxConnectRetries = 2`。网络层错误经 `isRetryableNetErr` 仅对超时类重连。
- **绝不重放已消费的流** —— `NewRequest` 每次连接重新构造请求；一旦 `pump` 开始流式读取，所有运行时失败都编码为终态 `StreamErrorEvent`（双失败模型），不再作为 Go error 返回、更不重放。
- **截断保护** —— `loop.go` `failToolCallsFromTruncatedMessage`：`stopReason == length` 时把该消息所有 tool call 判失败并回喂固定文案，让模型重发。
- **协议无关的单轮累加** —— `internal/provider/turn.go` 的 `assistantTurn`：三种线上协议（OpenAI Chat / Anthropic Messages / OpenAI Responses）共用同一累加器，块顺序、空块丢弃、usage 与 stop_reason 映射只实现一次；`turn_test.go` 的跨协议一致性用例把同一逻辑轮次喂给三个真实解码器并断言输出相同。Responses driver 亦已改为在共享 transport 上直接解析 SSE，不再依赖 `openai-go`，因此与其余 driver 共享连接期重试、idle/stall 看门狗与双失败模型。

### 缺口

**无工具执行失败的分类与有限重试。** `tool_executor.go` 的 `runTool` 把工具错误（及 panic）一律转成 `IsError` 结果一次性返回，**不区分瞬态（临时 IO/网络）与终态错误，也不重试**。传输层的连接期重试语义与工具层无关联。

- **对标出处**：pi 的错误恢复——工具执行错误按"瞬态可重试 vs 终态不可重试"分类，可重试类别按有限次数重试（`research-pi-agent-loop-go-mapping.md` §4 钩子契约中"不得抛错"→安全回退语义 + PRD FR-8）。
- **优先级**：**P1**。
- **落地**：**US-006 → #252**。约束：可重试类别按有限次数重试、绝不无限循环；传输层现有连接期重试语义必须保持不变（仍仅 429/503/529、尊重 Retry-After、绝不重放已消费的流，见 PRD FR-9）。

---

## 维度 4：Steering & 中断

### 现有实现（已验证）

- `GetSteeringMessages` 在 `loop.go` `afterTurn` 中，于每轮工具执行后（`hadToolExecution` 为真）拉取并注入下一轮之前——对标 pi 的"agent 干活时插话"的 per-turn steering 语义。
- `GetFollowUpMessages` 在内层循环settled 后（外层循环）拉取——对标 pi 的"排队等 agent 干完再继续"语义。两者走同一注入路径，捞取时机不同。

### 缺口

steering 的触发/来源较薄；无标准化的运行时中断—引导 UX。

- **对标出处**：pi 的 steering/follow-up 双时机注入（`research-pi-agent-loop-go-mapping.md` §3.2）与 Claude Code 运行中可插话/引导的交互模型。
- **优先级**：P2。
- **落地**：本文记录，不单独开 US；与 **US-002（#248）** 的 system-reminder 注入机制协同——两者都经 `GetSteeringMessages` / `PrepareNextTurn` 注入路径，实现时统一考虑，避免注入路径分裂。

---

## 维度 5：子 Agent 编排

### 现有实现（已验证）

`internal/runtime/subagent.go`：`SubAgentTool` 将 `SubAgentSpec` 适配为普通 `AgentTool`；支持 **goroutine**（默认，进程内）与 **process**（`pigo --subagent-rpc` 子进程 + stdio JSON-RPC）两种隔离；`RunSubAgentOncePersisted` 为进程子 Agent 的执行核心（`RunSubAgentOnce` 为其无会话薄封装），goroutine 模式走 `runChild`；子 Agent 作为并行工具可并发运行，失败作为 tool error 回传父循环。派发必须声明 `mode`：`sync` 就地等待报告，`async` 立即返回 job id 并由 `task_output` 收取/等待（`job_ids`+`wait` 批次屏障、`wait_all`），报告也作为 follow-up 消息回灌；process 隔离仅支持 `sync`，但 `sync` 运行与 goroutine 子 Agent 一样持久化自己的子会话（父进程经 RPC 转发会话 id、存储目录、`ContextWindow` 与压缩策略；`PIGO_*` 环境变量仍被清洗）并支持用 `session_id` 续跑（压缩检查点与 carry-forward 锚点同样落盘）。

子 Agent 可观测性（`tasks/spec-tui-subagent-display.md`）：宿主 `runtime/subagent_digest.go` 在事件路径上维护每个子 Agent 的完整转录块并受 `min(32 MiB, 128 MiB/n)` 驻留与每会话 256 MiB 实例 spool（含 64 MiB 保留给 retired/分页快照）约束；`SubAgentJobs.Transcript` 提供按 `rev`/`instance`/`Known` 的 delta 与不可变分页快照、retired 最终快照（4 项/60s/16 MiB）与按 `watchId` 的 pin（8 个/60s）与 `Release`。宿主接口以可选接口 `agenthost.SubAgentTranscriptHost` 暴露（不扩 `Host` 36 方法），跨进程经 v2 只读方法 `session.subagentTranscript`（权限同 `session.history`，无新 capability）。TUI 在常驻底部状态栏新增可点击的 `◈ N` 子 Agent 项，点击后在状态栏上方展开可切换的状态抽屉（最多 6 行 + 溢出摘要、spinner、选中/预览高亮；抽屉未打开时不占行，结束即移除、最后一个结束后自动关闭并恢复原状态栏逐字节内容），`task` 卡完整展示下发参数与 prompt；点击状态行或选中后 Enter 打开预览抽屉，再 Enter 进入全屏查看器（无行数/参数截断预算、`Tab`/`Shift+Tab` 切换、`↑`/`↓`/`PgUp`/`PgDn`/`Home`/`End`/滚轮滚动与尾部跟随、阻塞层挂起与恢复），视图存储受 8 MiB RAM + 32 MiB 临时文件与 `viewsMaxDisk` 160 MiB 约束，渲染走有界 `blockRowSource`/`lineWindow`。

### 状态

基本满足需求。**不在本轮范围**（PRD Non-Goals 明确：不改动 subagent.go）。此处仅记录现状，无缺口条目、无 US 编号。已结束子 Agent 退出查看器后不再可重开；process 隔离子 Agent 不建状态行、不可查看（配置面隐式解析为 process 时 5s 宽限后按未注册降级）；ACP 仍不投影子会话。

---

## 维度 6：可观测性

### 现有实现（已验证）

- **事件流** —— `internal/agentcore/event.go`：10 种 `AgentEvent`（`agent_start/end`、`turn_start/end`、`message_start/update/end`、`tool_execution_start/update/end`）+ `CompactionEvent`（含 `TokensBefore` / `TokensAfter` / `SummarizedCount` / `KeptCount` / `ErrorMessage`，以及 `Summary`——这次写出的检查点正文，也就是压缩后模型每轮真正携带的那份文本；`Attempt` 为 1 起算的尝试序号、`Retrying` 表示"这次失败之后还会再试"，重试期间两者让消费方区分中间报告与最终结论）。
- **导出途径** —— `internal/runtime/headless.go`：stream-json 模式把每个事件序列化输出（`CompactionEvent` 导出 `tokensBefore` / `tokensAfter` / `summary` 等字段）；plugin `OnEvent` 钩子观察每个事件，`compaction` 负载同样带 `summary`。
- **压缩报告** —— 同一份 `Summary` 在三个前端可见，不必打开 `checkpoint.md`：TUI 渲染成无边框的**上下文块**（`internal/cli/tui/compactioncard.go`，表头为 token/消息计数，正文为检查点全文并**按 Markdown 渲染**——与助手回复同一套 glamour 渲染，先渲染再按行预算截断，可折叠展开；`/resume` 重放、`/rebuild` 与手动 `/compact` 复用同一张卡片，TUI 与 REPL 的 `/compact` 走同一个 `runtime.CompactContext`——它复用 loop 的摘要路径（含 `PriorCheckpoint` 接续）、把摘要落成会话检查点，并把结果作为带 `manual` reason 的 `CompactionEvent` 交给 PreCompact hook），REPL 打印计数行 + 缩进的正文预览（`internal/cli/ui/compactionrender.go`，上限 30 行并提示剩余行数）。计数本身来自 `compaction.EstimatePostCompactionTokens`（`internal/compaction/tokens.go`）：压缩后的 `tokensAfter` 必须**实测重建后的消息表**（逐条求和），不能沿用保留尾部里那条 assistant 的 provider usage——usage 记录的是"产生它的那次请求"的大小，而保留尾部产生于切点之前，那次请求仍带着刚被折叠掉的前缀，照搬会把压缩前的大小再报一遍（`90,502 → 90,500`）。三条路径（自动压缩、`/compact`、`/rebuild`）共用该度量，且下一轮 provider usage 回来后会自然校正。卡片 id 是 transcript 条目的身份：重放检查点走 `compaction-replay-<n>` 独立命名空间，`revealCard` 按卡片指针而非 id 字符串定位，因此展开/点击不会跳到另一张卡片。
- **token 计量** —— `agentcore.Usage{InputTokens, OutputTokens}`（`message.go`）挂在 assistant 消息上。
- **子 Agent 转录可观测性** —— 常驻状态栏上的 `◈ N` 项与可切换状态抽屉由既有的轻量 `SubAgentProgressEvent` / `SubAgentsSnapshot` 驱动；完整转录只在预览抽屉/全屏查看器打开时通过 `session.subagentTranscript` 按需拉取（增量/不可变分页/最终快照，见维度 5），事件流与回放环不承载正文。`Task` 卡完整展示下发参数与 prompt；失败/截断/溢出（`omitted`/`LiveCapped`）均如实标注而不伪造内容。

### 缺口

**无结构化 harness 遥测的统一采集。** 现有事件流虽能承载数据，但缺少统一采集：每轮工具耗时、截断发生次数、压缩发生次数（`CompactionEvent` 可数但未聚合）、上下文 token 占用率（`Usage` 已有原料但未换算为占用率）都没有统一的度量点或 summary 导出。没有度量就无法验证 PRD 4C-b 的鲁棒性指标。

- **对标出处**：Claude Code 的结构化遥测/会话度量（轮次、工具耗时、上下文利用率）——公开可观察的 headless 度量行为。pi 侧对应 `AgentEvent` 事件族承载 usage/turn 信息（`research-pi-agent-loop-go-mapping.md` §1.3 事件全集）。
- **优先级**：**P1**（是 4C-b 鲁棒性指标的前提）。
- **落地**：**US-005 → #251**。方向：优先扩展现有 `AgentEvent` 事件族，headless 下经 stream-json 暴露；至少一项指标在 headless 模式下可被脚本读取；不引入外部遥测后端（Prometheus/OTLP 等属 Non-Goal）。

---

## 维度 7：安全护栏

### 现有实现（已验证）

- **trust 三态** —— `internal/trust/manager.go`：`Undecided` / `Trusted` / `Untrusted`，按目录持久化，控制副作用工具（bash/write/edit）是否需确认。
- **`--approve`** —— `cmd/pigo/run.go`：为启动目录授予 session 级信任，跳过首次信任提示与逐次确认（对标 pi 的 `--approve/-a`）。

### 缺口

trust 与 harness 其他机制（executor 裁剪、reminder 注入、遥测）未打通；无按工具/按操作粒度的统一策略入口。当前信任是目录级二元开关，无法表达"某工具需确认、某工具免确认"的细粒度策略。

- **对标出处**：Claude Code 按工具/操作粒度的权限策略入口（allow/deny/confirm 规则）；pi 的 `beforeToolCall` block 钩子作为统一策略挂载点（`research-pi-agent-loop-go-mapping.md` §4）。
- **优先级**：P2。
- **落地**：本文记录，本 PRD 不展开设计（PRD Non-Goal：不改动 trust 既有交互模型）。安全护栏与 harness 协同留作后期 US；若届时范围较大，可能需单独 PRD——此判断作为路线图待决项交由维护者，不属于本文可自行敲定的实现细节。

---

## 维度 8：ACP server（stdio）

### 现有实现（已验证）

- **入口与装配** —— `cmd/pigo/acpcmd.go`：`pigo acp` 拥有自己的 pflag FlagSet（`--read-only` 只在此处存在），只调用一次 `resolveConfigWithChanged(flags, cwd, nil, fs.Changed)`（不重复 `loadConfigLayers`），不适用的参数（`-p`、位置参数、`--resume`/`--continue`/`--list-sessions`/`--no-tui`/`--image`/`--cwd`/非 `text` 的 `--output-format`/`--github-*`/`--subagent-rpc`/`--dream*`）以退出码 2 拒绝且 stdout 为空。`HostFactory` 每次 `session/new` 走 `run.SetupEnvInContext(ctx, …)` + `agenthost.NewContext(ctx, spec, prompter)`，失败或取消时 `CloseEnv` 回滚；`PermissionTimeout`/`AskTimeout` 为 `-1`（无超时，由取消/关闭终结）。
- **线协议** —— `internal/acp/protocol.go`（冻结的 DTO / 错误码 / 方法常量 / 能力结构，`protocol_test.go` 以 19 个契约测试与 golden 钉死）＋ `internal/jsonrpc/conn.go`（双向连接：并发 handler、单行写锁、64 MiB 行上限、`$/cancel_request` 用的 `CancelInbound`，以及为到达序新增的 `ConnConfig.OnInboundArrival` 钩子）。
- **会话** —— `internal/acp/session.go`：生命周期状态机与统一准入（`loading/replaying/closing` → `-32900`，`closed`/不存在 → `-32002`）；每会话一个 `agenthost.Host`；显式 FIFO 队列（队列键为读循环到达 seq，派发器用 `ticketReady` 挡住"更早到达仍在解码"的情形）；取消所有者 + 决策屏障（`cancelPending`/`cancelConfirmed`/`cancelSettled`，`Done` 只记事实不抢先结算）；事件泵把 `TextDelta`/`ThinkingDelta`/`ToolStart`/`ToolEnd`/`TurnEnd`/`Telemetry`/`Notice`/`Done` 投影成 `session/update`（工具卡片幂等，`Events()` 关闭即终态）；`session/close` 幂等、有界 grace、`ErrCloseTimeout` 后可重试；`configOptions`（mode/model/thinking，model 列表预算 100，当前值与 pending 必在列）。
- **会话生命周期方法（A2）** —— `internal/acp/session_lifecycle.go`：`session/load`（不活跃会话在 `loading` 占位里建 host，**启动事件泵之前**同步回放历史，随后起泵并置 `idle`；活跃会话在 `lifeMu` 下确认 `idle` 且无排队/在跑 prompt、host 非忙且无后台 sub-agent 后置 `replaying`，走 `replay.go` 的 `replayActive`）、`session/resume`（与 `load` 共用校验与定位，但不回放；活跃会话校验 `mcpServers` 与快照一致）、`session/list`（store 会话与活跃会话合并去重、`updatedAt`/`sessionId` 降序、`cwd` 精确过滤、不透明键游标、每页 50）、`session/set_title`（规范化、200 runes 截断、空标题 `-32602`、活跃会话改内存并即时持久化/未落盘会话写 header seed）、`session/delete`（活跃会话先按 `session/close` 成功后删文件，仅落盘直接删，未知 id 幂等 `{}`、不级联子会话）。取消/关闭语义：`$/cancel_request` 与 `session/close` 中止进行中的构建或回放（该次请求返回 `-32800`），工厂迟到的 host 由 handler 自关。
- **历史回放与 emit gate** —— `internal/acp/replay.go`：按 `HistorySnapshot().History` 顺序逐条写 `session/update`（`user_message_chunk` / `agent_thought_chunk` / `agent_message_chunk` / `tool_call` / `tool_call_update`，稳定 `msg-<n>` messageId，未闭合工具卡片收尾为 `failed`）；`CompactionMessage` 跳过、合成 `Origin` user turn 仍回放（两处有意偏差，见 `README.md`）。emit gate（`emitMu → gateMu` 固定锁序、`emitPaused`/`pendingUpdates`/`pendingOverflow`/`maxPendingFrames = 1024`）：回放期间泵继续消费并缓冲帧、满则背压不丢帧，历史写完 `flushFrames` 按原序写出，期间有新帧则 flush 后 `-32900` 并保持 `idle`。
- **客户端 MCP 快照** —— `internal/acp/mcpsnapshot.go`：`mcpServers` 的规范化快照（transport 归一 `stdio`/`http`/`sse`、`env`/`headers` 按 key 排序、`args` 保序、server 顺序忽略），只存内存、**不写 JSONL**，用于活跃 `load`/`resume` 的一致性校验（空=保持，非空且不等 `-32602`）。
- **权限与提问** —— `internal/acp/permission.go`（交互槽 `interactionGate`，1 slot + 8 等待者上限，ctx 感知 fail-closed；`session/request_permission` 固定 `allow_once`/`allow_always`/`reject_once`，嵌套 outcome 解析，其余一律拒绝；出站交互登记，取消时对 pending 出站调用回发 best-effort `$/cancel_request`）＋ `internal/acp/elicitation.go`（`elicitation/create` 的 `form`，按 `clientCapabilities.elicitation.form` 能力门控，未声明时是普通工具错误而非协议错误）。
- **校验** —— `internal/acp/server.go`：`cwd` 必须是已存在的绝对目录；`additionalDirectories`/`systemPrompt`/初始 `configOptions` 非空即 `-32602`；`mcpServers` 唯一 `name`、stdio 与远程二选一、`env`/`headers` 每项 `name` 非空、`value` 可空串（§4.4，§3.4 的概述句与之冲突时以 §4.4 为准）；子会话 id 对所有非 cancel 请求（含 `session/close`、`load`/`resume`/`delete`/`set_title`）为 `-32602`；`load`/`resume` 的 `cwd` 必须与已存 header 的 `cwd` 相等（header 无 `cwd` 的旧会话接受并采纳请求 `cwd`）；`session/list` 的非法 `cursor` 与非法/非绝对 `cwd` 为 `-32602`；`session/set_title` 的空标题（规范化后）为 `-32602`；未知会话的 `prompt`/`set_mode`/`set_config_option`/`set_title`/`load`/`resume` 为 `-32002` + `data.sessionId`，而 `session/close` 与 `session/delete` 对未知/已删除会话幂等成功 `{}`。
- **测试** —— `internal/acp/` 34 个 `_test.go`（32 个断言文件 + 2 个脚手架/桩：`testmain_test.go` 让整包 hermetic，`PIGO_HOME` 指向临时目录；`testutil_test.go` 是 fake host / peer 夹具），共 288 个 `func Test*`（含 `TestMain`，即 287 个测试函数）：协议契约、线形状、响应字段集合、到达序边界、走查诊断、A1 对抗、真实 `agenthost` 端到端，加上 A2 的回放/emit gate（`replay_test.go`、`a2_replay_adversarial_test.go`）、非活跃与活跃加载（`session_load_test.go` / `session_load_active_test.go` / `session_load_cancel_test.go` / `a2_lifecycle_adversarial_test.go`）、列表与游标（`session_list_test.go` / `a2_list_cursor_adversarial_test.go`）、标题（`session_title_test.go` / `a1_store_title_adversarial_test.go`）、删除 `session_delete_test.go`、MCP 快照（`mcpsnapshot_test.go` / `a2_mcp_snapshot_test.go`）、elicitation 边界与交互槽（`elicitation_boundary_test.go` / `a2_capability_elicitation_adversarial_test.go` / `a2_interaction_slot_adversarial_test.go`）、缺陷修复复验 `a2_fix_reverification_test.go`）＋ `cmd/pigo/acpcmd_test.go`。

### 缺口

- A3 与基线外：客户端 `fs/*` 与 `terminal/*` 桥接、sub-agent 子会话投影、`session/options`/`fork`/`set_model`、`additionalDirectories`/`systemPrompt`/初始 `configOptions`、ACP 的 HTTP/WebSocket 传输、ACP 会话内热重载。
- 验证边界：真实编辑器（Zed 等）的手工验收与真实 provider 联网 e2e 未做——上述验证全部来自本地自动化测试（假 host 与真实 `agenthost` 端到端，provider 由进程内脚本化假实现替代，无网络）。
- A2 实现时确认的两处有意偏差（保留）：`CompactionMessage` 不回放（不声明 ACP `session.compaction`）、harness 注入的 `Origin` user turn 仍作为 `user_message_chunk` 回放（pinned `session/load` 要求回放整段对话）。

---

## 维度 9：终端状态/恢复（OSC 7501 / OSC 7577）

### 状态

**已完成（B1 + B2）**（`tasks/spec-acp-osc.md` §7 工作流 B）。TUI 在 alt-screen 上运行时同时报告两件事，均由 Bubble Tea 渲染器发出（pigo 不直接写控制序列）：

- **OSC 7501 Program Status（B1）**：`internal/cli/tui/programstatus.go` 的 `Model.programStatus()` 按固定优先级每帧产出唯一状态，并在 `internal/cli/tui/model.go` 的 `View()` 两条返回路径上接入——quitting→`done`（`Session closed`） > 权限→`blocked` kind=permission > 提问→`blocked` kind=question > 压缩门控→`blocked`（无 kind） > 运行/自动压缩/维护/shell busy/后台 subagent→`working` > 其他→`idle`。公共字段 `app=pigo`、`title=pigo`、根记录 `id=""`；`title`/`message` 经 x/ansi 在线上以 base64 传输；消息是固定常量（不含 prompt、路径、命令或输出），不使用 `error` 状态；后台 sub-agent 用事件维护的 `m.subagents.active()` 计数，不逐帧调用 `SubAgentsSnapshot()`（避免每帧深拷贝）。`state=done` 在离开 alt-screen 之前发出（协议不在退出时自动清除记录）。
- **OSC 7577 Program Resume（B2）**：`internal/cli/tui/programresume.go` 的 `BuildProgramResume(executable, dir, args, sessionID)` 产出 `[executable, args..., "--resume", sessionID]`（`Dir` 仅在绝对时设置），`Model.programResume()` 在五个条件全满足时返回记录：`!quitting`、有 host、`Options.ResumeExecutable != ""`、`h.ResumeHint() != ""`（会话已持久化，或已由 ACP `session/set_title` 建立 header-only 文件）、`Snapshot().Session.ID` 非空。`Model.View()` 正常路径接入 `v.ProgramResume = m.programResume()`，quitting 路径保持 `nil`（清除）。`cmd/pigo/resumeargs.go` 从已解析的 `cliOptions` **白名单重建** `ResumeArgs`（保留有值的 `--model`/`--provider`/`--base-url`/`--protocol`/`--thinking-level`/`--system-prompt`、可重复的 `--allowed-tools`/`--disallowed-tools`/`--append-system-prompt`/`--prompt-template` 与为 true 的 `--no-tools`/`--no-skills`/`--no-prompt-templates`/`--approve`；排除 `--api-key`/`-k`、`--cwd`/`-C`、`-p`/`--print`、`--image`、`--output-format`、`--resume`/`--continue`、`--list-sessions`、`--no-tui`、`--github-*`、`--subagent-rpc`、`--dream*`、`--version`、`--credential`），并在 `cmd/pigo/main.go` 的 `dispatch` 启动本地 TUI 时注入 `tui.Options.ResumeExecutable`/`ResumeArgs`。可执行路径优先 `os.Executable()` 的绝对路径，失败回退裸名 `pigo`；路径无法被协议表示（既非绝对路径也非裸命令名，或含控制字符）时置空禁用报告。含控制字符/非法 UTF-8 的 flag 对**整对丢弃**并记 `diag`（只记 flag 名、不记值；未设 `PIGO_DEBUG` 时静默，设置了走 `diag` 默认输出 = stderr），`BuildProgramResume` 另有最后防线（任一参数不可编码则返回 nil，绝不产生半截命令）。
- **验证**：`internal/cli/tui/programstatus_test.go`（状态矩阵）、`programstatus_renderer_test.go`（渲染器级 OSC 7501）、`b1_programstatus_verify_test.go`（独立字面 oracle）、`internal/cli/tui/programresume_test.go`（参数构造、卫生、五条件、会话切换）、`programresume_renderer_test.go`（报告/切换/清除、不重发、65 参数与超长值 clear+report、QuitMsg(SIGTERM) 保留、InterruptMsg 无 final render、未落盘静默）、`b2_programresume_verify_test.go`（入参别名、每帧有界读取、真实 host 会话切换、相对 cwd、渲染器清除、基准）、`b2_programresume_savefail_verify_test.go`（真实 host + 失败 store 的保存失败 → nil）、`cmd/pigo/resumeargs_test.go`（白名单每个保留/排除项、控制字符整对丢弃 + diag、可执行路径回退与非法禁用、端到端喂给 `BuildProgramResume` + x/ansi 假 token 编码不产生 clear）、`b2_resumeargs_verify_test.go`（真实 `registerFlags`/pflag 解析全链路、默认值、含空格/Unicode 路径）。`b1_*`/`b2_*_verify_test.go` 为独立验证测试。进程内长稳 `internal/cli/tui/soak_osc_test.go` 在本地 soak 每帧断言 OSC 7501/7577、驱动「提问阻塞 → 持久化 → `/new` 清除 → 新会话再次落盘 → 退出 `done`/清除」，并在远程 soak 断言 OSC 7501 每帧有效且 OSC 7577 始终为 nil。渲染器测试用 `tea.WithEnvironment` 注入假 `OSC7577_TOKEN` 并对每个序列重算 MAC 验证签名，从不读取真实环境变量。

### 限制与边界

- `pigo attach --tui`（远程 TUI）**不注入** `ResumeExecutable`/`ResumeArgs`，只报告 OSC 7501（会话在远端 host 上，本地 cwd 也不是会话的 cwd）。
- `--api-key` / `-k` 不进入恢复命令：若用户只通过该 flag 提供凭据，恢复进程需依赖环境变量、`config.toml`、pigorc 或 `--credential`（README「终端集成」已说明）。
- 生命周期：用户主动退出清除记录；SIGTERM 保留；SIGHUP/终端关闭/崩溃保留；SIGINT 且 stdin 非 TTY、panic、`Program.Kill()`、外部 ctx 取消不渲染最后一帧，终端可能留下过期记录（pigo 不额外写控制序列）。
- 恢复的是上一次已落盘的会话：未完成 turn 已流式输出但未提交的内容会丢；title-only（`session/set_title` seed）会话恢复出来是空对话。
- 尺寸边界：>64 个参数或 >2048 字节的报告由 x/ansi 先发 clear 再发报告（终端拒绝超限报告时旧命令已被清掉），pigo 不静默截断。
- **`--resume <id>` 由当前实时会话 id 追加**；`ResumeArgs` 永不含它。
- `OSC7577_TOKEN` 只由终端设置、由 Bubble Tea 渲染器读取并用于签名；pigo 不读取、不记录、不转发。
- OSC 7511 经核对无公开规范，SPEC §6.0 决定不实现。
- 已知可选优化：`programStatus`/`programResume` 沿用值接收者，每帧各拷贝一次 `Model`（约 125 KB）；B1 验收 MINOR-3 实测 `programStatus()` ≈ 7 µs/帧，本轮实测 `programResume()` ≈ 1.9 µs/帧（144 B / 2 allocs，含 record 与 argv 切片）。拷贝是常数大小、非 O(history)，不违反 §6.4；后续可一并改为指针接收者。

---

## 核心结论（缺口优先级）

1. **通用动态上下文注入（system-reminder，P0，#248）** —— 影响面最大，CC harness 标志能力。
2. **工具结果裁剪预算（P0，#249 bash 字节上限 + #250 executor 统一预算）** —— 长任务上下文溢出的直接诱因，尤以 bash 输出无字节上限为最。
3. **harness 可观测性（P1，#251）** —— 没有度量就无法验证鲁棒性指标。
4. **韧性重试增强（P1，#252）、steering 强化 / 安全护栏协同（P2，本文记录）** —— 次优先级。

## US / Issue 映射速查

| US | Issue | 维度 | 优先级 |
|----|-------|------|--------|
| US-002 | #248 | 上下文管理（system-reminder） | P0 |
| US-003 | #249 | 工具结果裁剪（bash 字节上限） | ✅ 已落地 |
| US-004 | #250 | 工具结果裁剪（executor 统一预算） | ✅ 已落地 |
| US-005 | #251 | 可观测性（结构化遥测） | ✅ 已落地（+ #569 契约化） |
| US-006 | #252 | 韧性与重试（工具失败分类重试） | ✅ 已落地 |
| US-007 | #253 | 端到端鲁棒性验证场景（长会话压缩 + 大输出截断） | P1 |

> US-007（#253）是跨维度的端到端验证场景，断言压缩与截断机制正确触发、上下文未溢出，用 provider 桩/录制流、不依赖真实外部大模型。它验证维度 1（压缩）与维度 2（截断）的鲁棒性收益，故不单列进上表按维度归类，而在此单独标注。

> **长稳门禁（US-007 的持续形态）**：`.github/workflows/soak.yml` 在每次 push 与 PR 上跑 10 分钟、2 核、`-race` 的 `longstay`（14 客户端、平均 9 次工具调用、thinking、重连/接管/退出交错，mock 上游只给协议违例 400），每天北京时间 09:30 再跑满 2 小时（下限硬性校验，改小即失败），另加两平台 2 分钟冒烟。协议违例、传输错误、host 错误、事件缺口任一非零即失败，失败时 artifacts 里带摘要、protocol-errors.log、events.jsonl 尾部与客户端明细。首轮验收即为价值证明：它先后抓到回放空消息（`content: ""` 让会话永久 400）、取消后缺终止事件、prompt 回复早于会话置闲（下一轮撞 `a turn is already running`）。同一工作流随后运行 5 包进程内长稳 `PIGO_SOAK=1 go test -race -run '^TestSoak_' ./internal/agenthost/ ./internal/acp/ ./internal/cli/tui/ ./internal/hostremote/ ./internal/hostserver/`（最长 2 分钟），把 `agenthost` 状态机、`internal/acp` ACP stdio server（真实 host + JSON-RPC + 权限/提问/加载恢复/列表分页/取消与错误恢复）、本地 TUI 事件循环（帧桥、ask 面板、工具视图、维护与 Close，以及每帧 OSC 7501/7577 断言）、`internal/hostremote` 远程适配器（真实 `hostmanager` + `hosthttp` + `hostclient`）、`internal/hostserver` 的 socket 与 HTTP+SSE 传输，以及 `internal/cli/tui` 的远程 TUI（`TestSoak_TUIRemote`，`pigo attach --tui` 路径上的 ask/权限面板、resize、中断与 `/new`）都压在 `-race` 下循环执行；日志须同时出现 6 个计数标记（`agenthost soak: rounds=`、`acp soak: rounds=`、`tui soak: cycles=`、`hostremote soak: rounds=`、`hostserver soak: rounds=`、`tui remote soak: cycles=`），缺一即判该步失败；longstay 计划参数与工具契约同步（`description` 为绝大多数工具必填），避免长稳因计划过时而假失败。
