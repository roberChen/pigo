# 技术白皮书：Agent OS —— agenthost 的资源内核与 Shell 接口

> **版本**：v0.3（定稿）
> **状态**：定稿（两轮独立评审已收敛，评审纪要见 `tasks/whitepaper-agent-os-review-notes.md`）
> **定位**：pigo 的**未来演进方向**（非本轮实现）。定义概念、权威边界、接口与迁移顺序，不排期、不拆 issue。
> **读者**：pigo 维护者、harness 设计者、插件作者。
> **关联文档**：`docs/architecture.md`、`tasks/spec-session-shell.md`、`tasks/spec-host-standard-interface.md`、`tasks/prd-harness-engineering.md`、`tasks/whitepaper-agent-os-review-notes.md`（评审记录）。
> **修订说明**：v0.2 吸收了三家第一轮独立评审；v0.3 吸收第二轮定向评审（Kimi K3.1、GLM-5.3、DeepSeek-V4-Pro）并逐条对照代码核实：修正 shadow 机制、双路径 FS 的可行性、Session 权威归属、Permission 结构、A 系列迁移 DAG 与验收，详见 §11.3。

---

## 0. 摘要

pigo 今天已具备一个编码 agent 的全部硬件：会话内核（`internal/agenthost`）、多会话控制面（`internal/hostmanager`）、线协议 v2（`internal/hostapi`）、已落地的会话 shell（`internal/sessionshell`：`mvdan/sh` + turtle coreutils + 外部进程 + `Extension` 扩展点）、工具执行与权限门（`internal/agenttool` + `agenthost/permission.go`）、以及一个可用但孤立的插件协议（`internal/plugin`：stdio JSON-RPC 2.0）。

但把它们放在"**agenthost 是一个 agent OS：统一封装、管理、调度 OS 资源，并以 Bash 语法的 shell 为完整接口**"这个目标下，会发现四个结构性缺口（第 1 节给出代码依据）：

1. **没有资源所有权层**：资源在 `internal/cli/run` 的 `SetupEnvIn` 里就地创建，会话内核只能从工具实例里**反查**（`*FromTools` 系列：`agenthost/assemble.go:111-116` 六处，另有 `assemble.go:368`、`reload.go:124/138/241`，共十处查找），多会话控制面完全不接触资源。
2. **依赖方向是反的**：`agenthost` 直接 import `internal/cli/run`、`internal/cli/headless`、`internal/cli/ui` 等（`go list` 可证）。资源权威不先拆掉这条边，就只能是"从装配层再长出来的假内核"。
3. **进程模型是三层的，互不相通**：session、run、sub-agent job、bash 后台任务各有 ID 与所有者，没有统一进程表；跨会话视角只有 `hostmanager.Manager.SessionIDs()` 一个半成品。
4. **配置生效路径分裂**：DSL 记录进入 `SessionConfig`，订阅者只注册在 `cmd/pigo/config_layers.go:94`；`pigo serve` / acp 模式下 `agent add`、`mcp add` 写进 store 后不生效。且发布目标是进程级全局单例（`config.SetCurrentPigorc/SetCurrentAgents/SetCurrentMCP`），与多命名空间直接冲突。

本文提出 **Agent OS** 的架构模型：

- 把 `agenthost` 的宿主层提升为**资源内核（Kernel）**：`Resource`（类型/实例/句柄）、`Namespace`（视图、配额、隔离）、`Agent Process`（Session / Run / Command 三层对象）、`Agent Group`、`Program`（cron / 一次性）、`Mail` / `Pipe`（IPC）、`Instruction`（独立的观测记录，不属于内核对象）。
- 建立**权威与身份矩阵**（§6.1）：每个对象的唯一 owner、ID、持久化与关闭规则；**Session 的唯一权威仍是 `hostmanager`**（会话表、lease、owner、idle TTL），内核进程表是经 `SessionSource` 读取的投影，不建第二张权威表。
- 把**权限**限定为结构化的 `Permission{Rule, Namespace}` 规则，与协议层的 capability（`hostapi` 既有概念）严格区分；`Principal`、`Grant/Lease`、`Audit` 在权威层显式列出。
- 把 **Bash 语法的 Shell** 定为内核面向 agent 与用户的**完整 ABI**（出向命令 + 入向事件/反向请求的混合 ABI），并对它的三条硬约束给出**机制级**设计：内核命令的不可 shadow 入口（`interp.CallHandler` 前置拦截 + `parseProgram` AST 守卫）、文件系统策略的双路径强制（interp handlers + 自建 coreutils 中间件，上游 `shcoreutils` v0.2.2 无 FS 注入点）、以及 bash 一次批准与 per-op 授权的共存规则（§8.2）。
- **扩展模型**保持独立进程（stdio JSON-RPC 2.0，复用 `internal/plugin`）或 shell 脚本，不引入新脚本运行时；扩展可注册**新资源种类**，并与 MCP resources 的关系显式论证（§7）。

v0.1 被评审集中指出的问题在 v0.2 逐项修正（§11.2）；第二轮评审指出的 v0.2 blocker——shadow 机制是错误论证、coreutils 路径无法注入 FS、Session 权威双写、Permission 缺 namespace 槽位、A 系列 DAG/验收问题、MCP 工具分类修正不可行、A12 打包过大——在 v0.3 逐项修正（§11.3）。

---

## 1. 背景：现状的六条结构性事实

这一节只陈述代码里可核验的事实。它们解释了为什么"给 shell 加几条命令"会立刻卡住。

### 1.1 资源在装配函数里就地创建

`internal/cli/run` 的 `SetupEnvIn` 是**资源工厂**：解析 provider（`provider.ResolveProvider`）、创建会话 shell（`config.NewSession`）、组装内置工具（`BuiltinToolsIn`）、连接 MCP（`mcp.Connect`）、发现插件（`plugin.Discover`）、打开记忆库（`OpenMemoryStore`）、加载技能、构建系统提示。返回一个扁平 `Env{Tools, MCP, Plugins, Shell, Skills, SysPrompt, …}`。

这条路径被**五类驱动**复用：CLI（REPL / TUI / headless）、`pigo serve`（`hostmanager/prod_factory.go:68` 的 `prodFactory.NewSession` 对每个会话再调一次）、`pigo acp`（`cmd/pigo` 装配）。

### 1.2 资源藏在工具对象里

`agentHost` 的共享协作者靠 `*FromTools` 反查（`internal/agenthost/assemble.go:111-117`）：

```go
h.jobs      = runtime.SubAgentJobsFromTools(h.spec.Tools)
h.schedule  = agenttool.ScheduleFromTools(h.spec.Tools)
h.memstore  = run.MemoryStoreFromTools(h.spec.Tools)
h.shellInst = run.ShellFromTools(h.spec.Tools)
h.bashJobs  = run.BashJobStoreFromTools(h.spec.Tools)
h.reminders = run.TodoReminders(h.spec.Tools)
```

资源不是被内核拥有的对象，而是工具实例上挂着的字段。没有 `Resource` 类型、ID、作用域、版本、生命周期。

### 1.3 依赖方向是反的（评审补充的重要事实）

`agenthost` 的现网导入包含 `internal/cli`、`internal/cli/headless`、`internal/cli/run`、`internal/cli/ui`、`internal/cli/status`、`internal/cli/perfcmd`、`internal/cli/memstatus`（`go list -f '{{join .Imports "\n"}}' ./internal/agenthost` 可证）。`hostmanager` 也 import `internal/cli/run`。因此"单一依赖方向"在现状下**并不成立**——`cli/run` 的资源装配与 `agenthost` 的会话内核互相依赖。任何"选定的目标依赖图"都必须把**拆除这些逆向边**列为迁移的第一项工作，而不是默认它已经满足。

### 1.4 进程模型是三层的，互不相通

| 对象 | 拥有者 | 有 ID | 跨会话可见 |
|---|---|---|---|
| session | `hostmanager.Manager.sessions` | 是 | 仅 manager；`Manager.SessionIDs()` 可枚举 id，无状态/父子/IO |
| run | `agenthost.activeRun` | RunID | 仅本 host |
| sub-agent job | `runtime.SubAgentJobs` | JobID | 仅本 host |
| bash 后台任务 | `agenttool.BashJobStore` | bash_id | 仅本 host |

`agenthost.Host` 文档写明"A host owns one session"。子 agent 今天**已经是独立 session**（`runChild` 返回 `sessionID`，`session.SessionHeader.ParentSession` 记录血缘），但这一层身份没有被进程表或 shell 看见。

### 1.5 配置生效路径分裂，且发布目标是全局单例

- DSL 记录由 `SessionConfig.Emit` 进入 store；订阅者（`publishLayers` + `RefreshLiveDispatchers`）**只注册在 `cmd/pigo/config_layers.go:94`**。`pigo serve` 的 `prodFactory` 走 `run.SetupEnvIn`，不注册 listener → host 模式下 `agent add` / `mcp add` 写入后不生效。
- 发布目标是进程级全局变量：`config.SetCurrentPigorc` / `SetCurrentAgents` / `SetCurrentMCP` / `SetCurrentSkillOverrides` / `SetCurrentMemory`（`internal/cli/config/pigorc.go:1256-1323`）。多会话、多命名空间下不同会话不能有不同的 agent/MCP 集。
- 重装配会**替换资源对象身份**：`agenthost.reload.go:257-261` 直接 `h.schedule = env.Schedule`、`h.memstore = env.Memstore`、`h.shellInst = ...`。

### 1.6 与触发本次思考的六条诉求的对应

| # | 用户诉求 | 现状缺口 |
|---|---|---|
| 1 | agenthost 封装并管理 OS 资源，可分组/隔离（namespace、cgroup 式），管理 agent process、agent group、cron/一次性运行 | 无资源层、无命名空间、无组、调度是会话内存 `Schedule` |
| 2 | Bash 语法 shell 为完整接口；toolcall 与 MCP 仍可用 | 只有 4 个扩展（`__pigo_emit`/`vfs`/`sandbox`/`__pigo_agent`），拿不到宿主对象；`/sh` 一次性、无 stdin |
| 3 | 用户与 agent 都能用 shell 管理配置、进程、组、program | 用户侧只有 slash 命令；`/sh` 不在远程白名单默认开启；无跨进程 `pigo shell` |
| 4 | agent process 是特殊运行对象，动作可拆为指令（填充 prompt、toolcall、completion、compaction） | `runtime.runLoop` 是过程式两层循环，指令边界只在事件里可见 |
| 5 | 可扩展新资源类型（知识系统：知识对象，底层插件封装 OS 文件系统） | `internal/plugin` 只能注册 tools/commands/events，不能注册资源种类 |
| 6 | 用户/agent 用 Bash shell 灵活运行自定义 agent、创建和管理 swarm | 无 group；`task` 工具是会话内 async job，无独立身份、不能完成、不能通信 |

---

## 2. 第一性原理：agent 进程需要向宿主借用什么

不按 Unix 名词对照，而是从"一个 agent 进程要完成工作，必须向宿主借用哪些东西"列出清单。这张表是所有概念的来源。

| 需要的对象 | agent 想做的事 | 宿主必须提供 | pigo 现状 |
|---|---|---|---|
| **推理（Provider）** | 把上下文变成下一步 | 模型目录、凭据、协议、token 计量 | 有：`provider` + `CredentialStore` |
| **文件系统** | 读、写、改、搜 | 一个**可限制**的路径视图 | 工具带 `Root`/`ExtraRoots`；shell 的 coreutils 与外部进程**不受限**（`sandbox status` 自述） |
| **网络** | 抓网页、调 API | 出口策略、请求预算 | `webfetch`/`websearch` 工具；shell 走 OS 网络，无策略 |
| **进程与命令** | 跑 git/go/npm | 持久 shell、后台作业、信号 | `sessionshell` + `BashJobStore` |
| **长期记忆** | 跨会话记住事实 | 封装后的**数据对象**（底层 SQLite） | `memory.Store`，藏在 `MemorySearchTool` 里；路径由 `MemoryDir()` 决定 |
| **通信** | 给别的 agent / 自己发消息 | 收件箱、管道、广播 | 只有 `GetFollowUpMessages` 一条注入路径 |
| **工具与外部能力** | 调 MCP、插件 | 工具注册表、生命周期 | `ToolRegistry`、`mcp.Manager`、`plugin.Manager`（每会话发现/关闭） |
| **身份与授权** | 谁能做副作用操作 | 三态信任、逐次批准、能力集 | `trust.Manager` + `authorizeToolCall`（**只挂模型发起的工具调用**） |
| **时间** | 定时、延迟、重复 | 持久化调度器 | 会话内存 `agenttool.Schedule`（不持久、会话结束即丢、最小 300s） |
| **配置** | 模型、思考强度、工具边界、hooks | 分层配置 + 热更新 + 按命名空间隔离 | `config.toml` + pigorc DSL（生效路径在 `cmd/pigo`，且全局单例） |
| **会话状态** | 历史、压缩、恢复、分支 | JSONL 持久化、压缩、fork | `session` schema v3 + `compaction` |
| **并发与配额** | 同时跑几个子任务 | 并发上限、预算、准入 | 工具实例内 `PIGO_MAX_SUBAGENTS` 信号量（每会话一份；shell `session create` 不受它约束） |
| **隔离** | 给一个团队独立环境 | 资源视图 + 配额 + 策略 | 无：只有进程全局与会话私有两个极端 |

**结论**：pigo 在"单会话内的能力"上完整；缺的是 **把资源提升为宿主层对象、给资源以作用域与策略、让跨会话有对象可寻址、把全部操作收进统一接口、以及把安全边界从"按工具"下沉到"按资源操作"**。

---

## 3. 设计原则

1. **借鉴结构，不模仿名词。** 借用 OS 的组织方式（资源、内核、命名空间、调度、进程表、隔离、审计），不硬套目录树、文件描述符、信号编号、系统调用号。pigo 自己的抽象用 pigo 自己的名字。
2. **内核是资源所有权与策略的权威**——明确**不是**执行权威：MCP server、插件、外部工具链是独立进程，内核管的是句柄、作用域与授权，不承诺管住外部进程的行为（第 12 节假设 A 的修正）。
3. **Shell 是完整 ABI，是出向 + 入向的混合 ABI。** 出向命令（Bash 语法）覆盖全部内核操作；入向（权限批准、ask、交互式会话的流）走内核→调用方的原有通道（`Prompter` / 反向请求 / 事件流）。"完整"指的是**能力覆盖**，不是"只有 Bash 一种语义"。
4. **指令可观察，但不夸大。** agent 执行被拆成指令边界以支持观测、插桩与中断；**不**承诺检查点/暂停/恢复/跨进程迁移（见 §4.8）。
5. **资源可扩展，语言保守。** 扩展是独立二进制（stdio JSON-RPC）或 shell 脚本；不引入 JS 引擎（moejs/yaegi）作为扩展运行时。
6. **默认拒绝，逐次授权，按操作粒度。** 授权单位是结构化的 `(Principal, Namespace, 资源, 操作)`，不是工具名；未分类一律按 `side_effect`；**不继承会话信任除非显式配置**。
7. **可观测是内建属性。** 每次资源操作写入审计记录（含脱敏与保留策略，§4.10）；指令观测有界、非阻塞、不持久化。
8. **先拆逆向依赖，再谈统一。** 目标依赖图必须可编译并被 import guard 测试锁定。

---

## 4. 概念模型

概念分三层，避免 v0.1 把对象、权威与接口混在一起计数。**只有下列 8 个是一等公民**；`Scheduler`、`Policy`、`Audit`、`Grant/Lease` 是权威层的**组成机制**（不是独立概念），`Mailbox`/`Pipe` 是内建资源种类/通道，`Instruction` 是**观测数据**（不是内核对象，无 ID/owner/生命周期）。

```
接口层   Shell ABI（Bash 语法的出向命令 + 事件/反向请求的入向通道）
           │
权威层   Principal（主体：user / agent / plugin / scheduler / system）
         Permission（结构化规则：Namespace × Kind × ID × Op）
           └─ 机制：Policy 判定（交集 + deny-overrides）、Grant/Lease（会话绑定授权、
                    连接对会话的持有）、Audit（追加写记录）
           │
对象层   Resource（Kind / Descriptor / Handle）
         Namespace（默认绑定 + 配额 + 策略交集）
         Agent Process = Session（持久身份，权威在 hostmanager）+ Run（执行实例）+ Command（外部命令）
         Agent Group、Program
         └─ 通道/数据：Mailbox（内建 Kind）、Pipe（流句柄）
                       Instruction（观测记录，由 runtime 产生，不属于内核对象）
```

**一等公民清单（8 个）**：
- 对象层（5）：`Resource`、`Namespace`、`Agent Process`（Session / Run / Command 三层对象）、`Agent Group`、`Program`；
- 权威层（2）：`Principal`、`Permission`；
- 接口层（1）：`Shell ABI`。

`Capability` 拆为**协议能力**（`hostapi` 既有概念，如 `invoke`、`shell`）与**资源权限**（`Permission`），不再是单一概念（§4.10）。

### 4.1 Kernel（内核）

**定义**：`agenthost` 的宿主层，是进程内**资源所有权、命名空间解析、调度表、授权与审计**的权威。**它不拥有 Session 身份**：Session 的创建、恢复、租约与关闭仍由 `hostmanager.Manager` 持有（§6.1），内核的进程表通过 `SessionSource` 接口读取并投影。

**职责**：
- 持有 `Registry`（资源种类注册与句柄解析）、`ProcessTable`（Session 行来自 `SessionSource`，Run/Command 行为内核自有）、`NamespaceManager`、`GroupManager`、`ProgramManager`、`Scheduler`、`Authorizer`、`AuditLog`；
- 为每个会话装配 shell 并注入内核命令（通过 `kernelshell` 适配器，见 §5.1）；
- 对外提供宿主级契约 `kernelapi.Kernel`（供 `hostmanager`、`kernelshell`、扩展使用），以及保留的会话级契约 `agenthost.Host`（作为会话对象的投影）。

**明确不做**：推理（provider）、持久化存储（session JSONL / SQLite）、传输（socket/HTTP）、UI。内核**持有并协调**它们。**会话生命周期事务不是内核职责**：`hostmanager` 是 `create/resume/close` 的唯一事务 owner（`reserve → assemble → register → rollback → resume → idle-TTL close`，见 §6.2）；内核只在装配完成后注册该会话的 Run/Command/资源句柄，装配失败时由 `hostmanager` 回滚并关闭已开句柄。

**权限声明不放进 `Open` 的两段式**：`Registry.Open` 接受 `Actor` 与 `Operation`，授权在 `Open` 内判定，不存在"先 Authorize 再 Open"的裸露接口。

### 4.2 Resource（资源）

**定义**：内核管理的、有身份的可寻址**被动能力对象**。资源有 Kind、实例、句柄、生命周期、版本与策略挂载点。

```
ResourceKind（开放集合，由内核或扩展注册）
├─ kind            string，带命名空间前缀（内置无前缀，扩展 `<plugin>.<kind>`）
├─ schema          操作描述（JSON Schema）+ schemaVersion
├─ ops             open | get | set | list | search | delete | ...
└─ scopeKinds      该种类允许的作用域（host | namespace | session）

ResourceDescriptor（一个实例的静态描述）
├─ kind, id        例：memory:<ns>、fs-view:<sid>、mailbox:<sid>、knowledge:<ns>:<name>
├─ scope           host | namespace:<id> | session:<id>
├─ owner           Principal（创建者）
├─ version         实例版本（单调递增，用于"资源被替换"检测）
└─ policy          Permission 规则集合（默认继承作用域）

ResourceHandle（一次打开得到的句柄）
├─ descriptor      ResourceDescriptor
├─ refcount        引用计数（Open +1，Close -1；零引用按 scope 回收）
└─ ops             具体操作（实现由 kind 决定）
```

**关键规则**：

- **资源是"被动能力"，不是"内核对象"**。`Process`/`Session`/`Run`/`Group`/`Program` 是内核对象（有自己的表与生命周期），**不放进资源注册表**（v0.1 把 `group`/`issue`/`project`/`config` 混进 Kind 列表造成双重身份，v0.2 移除；v0.3 进一步把 `scheduler` 从 Kind 表移除——调度表属于 `ProgramManager` 内核对象，不是可 `Open` 的资源）。它们在 shell 里通过内核命令访问，不作为 `Kind`。
- **资源种类由内核注册，扩展可注册新种类**。开放集合必须被标准外壳约束（§7.2）：统一 `envelope`/封闭核心 op 集/错误分类/schemaVersion，防止"每插件一套协议"。
- **资源不能被替换身份**：重装配（`/reload`、`/new`）重新解析视图，替换的是**句柄引用**，不是资源实例；实例的 `version` 变化可被检测（修复 `reload.go:257-261` 的直接替换）。
- **路径资源（`fs-view`）必须在强制点生效**：不仅约束内核资源访问，还约束 shell 的 interp 与 coreutils 路径；**外部进程不在进程内拦截范围**（§8.2 给出机制与代价）。
- **资源闭合**：`Close` 幂等；引用计数 + 作用域决定回收；跨重启的墓碑（tombstone）仅对持久资源（`mailbox`、审计）有定义（§6.2）。

**示例（具体化）**：

| Kind | ID 形态 | Scope | 底层实现 | 状态 |
|---|---|---|---|---|
| `provider` | `provider:<name>` | host | `provider.Provider` + `CredentialStore` | 已存在（被 `SetupEnvIn` 创建） |
| `fs-view` | `fs:<owner>` | session / namespace | `Root` + `ExtraRoots` 的有界视图 | 工具已有，shell 未强制 |
| `memory` | `memory:<scope>` | host（A2）/ namespace（A5 起） | `memory.Store`（SQLite，按 `MemoryDir()` 布局） | 已存在（藏在工具里）；namespace 化需重键迁移（A5） |
| `mailbox` | `mailbox:<sid>`；组广播 `mailbox:group:<gid>` | session / group | 会话收件箱（可落盘） | 新增 |
| `toolset` | `toolset:<binding>` | session | `ToolRegistry` + MCP/plugin 工具 | 已存在（`binding.tools`） |
| `knowledge` | `knowledge:<ns>:<name>` | namespace | 扩展注册，句柄封装目录/索引 | 扩展示例 |
| `mcp.<server>` | `mcp.<server>:<uri>` | namespace | MCP `resources/list` / `resources/read` 的内核 Kind 适配器（§7.3） | 新增（A9） |

`shell` 不是资源 Kind（它是会话的通道/工具，由 `ProcessTable` 的 Command 行与 `Pipe` 句柄表达）；`scheduler` 是 `ProgramManager` + `Program` 内核对象（§4.7）。

### 4.3 Namespace（命名空间 / 隔离）

**定义**：一组**资源绑定**（每个 Kind 解析到哪个实例）+ **环境覆盖** + **配额** + **策略交集**，构成一个独立的工作环境。

**寻址规则（修正 v0.1 的双重寻址）**：**资源自身的 `scope` 是权威**；`Namespace` 只保存**默认绑定覆盖**（缺省时按 `scope` 解析）。解析顺序固定：

```
1. 会话显式绑定的句柄（若存在）
2. 命名空间默认绑定（Namespace.Bindings[kind]）
3. 按资源 scope 解析：session:<sid> → namespace:<ns> → host
4. 找不到 → 错误，不回落（fail-closed）
```

`Scope` 描述"这个实例归属谁"，`Namespace` 描述"这个工作环境把哪些种类指向哪个实例"。二者不再冲突。

**形态**：

```
Namespace
├─ ID / Name
├─ Parent          （首版扁平，嵌套只留接口；见 Q5）
├─ Bindings        map[ResourceKind]ResourceRef   // 默认绑定覆盖
├─ Env             []string                       // 会话启动环境的 overlay
├─ Quota           {Tokens, Concurrency, Disk, SpawnDepth, ...}
├─ Policy          Permission 规则（与 host 规则求交，只能更严格）
├─ MailboxScope    共享 mailbox 还是成员各自私有
└─ Members         []SessionID
```

**与 Principal / Lease 的关系**：`Principal` 是"谁在操作"，`Namespace` 是"在哪个环境里操作"，`Lease` 是"某个连接对一批会话的持有关系"（`hostmanager` 既有）。三者正交：
- 一个 `Principal` 可以在多个 `Namespace` 中操作，但每条 `Permission` 规则按 `(Principal, Namespace, Kind/ID, Op)` 判定；
- `hostmanager` 的 `lease` 模型不变；namespace 归属写进会话创建请求（`session.create.namespace`，缺省 `default`），由 manager 校验后传给内核；
- `Namespace.Quota` 与 `hostmanager.Config.Limits` 是两层：前者按命名空间、后者按宿主。

**隔离强度（明确分级，不夸大）**：
1. **视图隔离**：资源解析到不同实例。能立刻做到（但 `fs-view` 的强制是前提，见 §8.2）。
2. **额度隔离**：配额计数与限制；**必须有宿主级默认值**（防止 agent 指数自我复制）。
3. **权限隔离**：命名空间策略与宿主策略求交，只能更严格。
4. **OS 级隔离**（进程组、chroot、容器、seccomp）：**不在本白皮书范围**，由沙箱独立设计。

### 4.4 Agent Process（agent 进程）

**修正 v0.1 的语义摇摆**：采用**三层对象**，不再把"会话即进程"和"会话是持久身份、run 是执行实例"混为一谈。

| 对象 | 定义 | 身份 | 生命周期 | 现网对应 |
|---|---|---|---|---|
| **Session** | 持久化的 agent 身份：有一个 JSONL 会话、一个 cwd、一个模型、一个 shell、一个 mailbox、一个可信状态 | `SessionID`（稳定，`p-<seq>` 可解析） | 创建 → 活跃 → 空闲 → 关闭（墓碑） | `session.SessionHeader` + `agenthost.Host`（一个 host = 一个 session） |
| **Run** | Session 的一次执行实例：处理一条用户输入或 follow-up，直到 settle | `RunID`（每次分配） | started → running → done/failed/cancelled | `agenthost.activeRun` |
| **Command** | Session 启动的外部命令或后台任务 | `CommandID`（`bash_id`） | started → running → exited | `agenttool.BashJobStore` |

**子 agent** 是**子 Session**（已有 `ParentSession` 血缘与独立 session 文件），不再另造"subagent job"身份；`runtime.SubAgentJobs` 的 async job 是"一个子 Session 的 Run 句柄 + 结果收集器"。**"Agent Process" 这个术语专指 Session**；进程表按 Kind 同时列出 Session / Run / Command，`Parent` 指向父 Session 或父 Run。

**统一进程表（Session 行是投影，不是第二份权威）**：

- Session 的唯一权威是 `hostmanager.Manager` 的 `sessions` map 与 `Lease`/`OwnerLease`（`manager.go`、`session.go`）。内核**不**再建一张会话表；`ProcessTable` 通过 `kernelapi.SessionSource` 读取 hostmanager 的会话信息（id、owner lease、cwd、model、namespace、parent、state 投影），`ps`/`inspect` 是**只读投影**。
- Run 与 Command 是内核自有对象：Run 由 `agenthost.activeRun` 上报，Command 由会话 shell 的 `BashJobStore` 上报；`Parent` 指向所属 Session（子 Session 的 `ParentSession` 仍由会话文件记录）。
- A4 的验收不是"两张表保持一致"，而是"进程表对 Session 行没有写权限、没有缓存副本，读到的就是 hostmanager 的当前值"；`kill <session>` 走 hostmanager 的 `Close`，`kill <run>` 走 agenthost 的 `Cancel`，`kill <command>` 走 shell 的 kill。

| 字段 | 含义 |
|---|---|
| `PID` | Session 的 `p-<seq>`；Run/Command 用 `run:<session>:<id>` / `cmd:<session>:<id>` |
| `Kind` | `session` / `run` / `command` |
| `Parent` | 父 PID（子 Session 的父；Run 与 Command 的所属 Session） |
| `State` | `created` / `ready` / `running` / `blocked` / `suspended` / `exited` |
| `Namespace` | 所属命名空间（来自会话创建请求，A5 前恒为 `default`） |
| `IO` | stdin/stdout 可连接句柄（§4.6） |
| `Mailbox` | 收件箱 ID（仅 Session） |
| `Quota` | 该对象消耗的配额（token、并发、派生深度） |
| `Exit` | 退出码 + 原因（completed / failed / cancelled / deadline） |

**进程操作**（内核命令）：

```
ps [--all] [--tree] [--kind session|run|command]
inspect <pid>
kill <pid> [--signal cancel|interrupt|shutdown]
wait <pid> [--tokens N]
attach <pid>          # 观察输出流
detach <pid>
exec <pid> <cmd...>   # 在某个会话的 shell 里执行（等价于给那个会话投递一条 shell 指令）
```

**信号**：`cancel`（结束当前 Run，等价今天 `Cancel`）、`interrupt`（中断当前指令，转发到 toolcall 或 compaction 的 ctx）、`shutdown`（结束 Session，等价 `Close`）。信号可触发用户注册的脚本，复用 `hooks` 的 `Stop`/`SessionEnd` 事件。

**生命周期状态机（修正 v0.1 把会话"等输入"和 run"等模型"混写的问题）**：
- Session：`ready → running`（在跑一个 Run）`→ idle`（无 Run，可接收输入）`→ closed`；`blocked` 只属于 Run，不属于 Session。
- Run：`started → running → (blocked 等模型/工具/权限/mail) → running → done/failed/cancelled`。

### 4.5 Agent Group（agent 组 / swarm）

**定义**：一组有独立身份的 Session（成员）+ 共享的可选命名空间 + 组级通信（广播）+ 聚合策略 + 组级生命周期。**Group 是内核对象**（有 `GroupManager` 与生命周期表），**不是**资源 Kind（§4.2）；广播邮箱 `mailbox:group:<gid>` 是内建 `mailbox` 资源的一个实例。

```
Group
├─ ID / Name
├─ Namespace        // 组的默认命名空间；缺省用创建者的
├─ Members          []{PID, Role, AgentSpec, State}
├─ Policy           // 并发上限、共享范围（共享 memory？共享 fs-view？）
├─ Coordinator      // all / any / quorum:N / first-success / manual
├─ Broadcast        // 组 mailbox
└─ Result           // 聚合结果 + 各成员最终报告
```

**实现策略**：**不重写执行**。每个成员是一个子 Session（`ParentSession` = 创建者），用一个 `Run` 启动；`Coordinator` 只是等待/收集成员的 Run 结果；`Broadcast` 是组 mailbox 的写入。`task` 工具与 `runtime.SubAgentJobs` 保留，成为"同步/异步派发单个子 Session"的便捷入口。

**配额与递归**：`group run` / `session create` 必须受**宿主级默认配额**约束（并发上限、派生深度、token 预算）。现有 `PIGO_MAX_SUBAGENTS` 只管 `task` 工具，v0.2 要求内核级 `Spawn` 准入检查，超出返回错误而不是排队。

**组操作**：

```
group create <name> [--namespace <ns>] [--coordinator all|any|quorum:N]
group add <name> <agent> [--role ...] [--model ...]
group run <name> <prompt>
group status <name>
group broadcast <name> <msg>
group cancel <name>
group rm <name>
```

### 4.6 Mail、管道与消息注入

**两条通道，语义不同，不得混为一种 Pipe**：

| 通道 | 语义 | 用途 |
|---|---|---|
| **Mail（收件箱）** | 异步、定向、可持久化、可已读/未读、**带发件方与来源类型** | 进程间消息、组广播、cron 触发提醒 |
| **Pipe（标准输入/输出）** | 同步字节流 | 一个 agent 的输出接到另一个的输入；工具输出的流式消费 |

**统一注入路径**：今天唯一路径是 `RunConfig.GetFollowUpMessages`（`run.FollowUps` → `SubAgentJobs` + `schedule`）。v0.2 把 mailbox 作为内核资源，注入流程为：
1. 目标 Session 的 Run 在 safe point（turn 边界 / 工具批次之间）从 mailbox 取信；
2. 转成 `UserMessage` 时**必须带 `Origin`**——`agentcore.UserMessageOrigin` 扩展为 `mail` / `group_broadcast` / `schedule` / `pipe`（现有只有 `subagent_report` / `hook_guidance` / `goal_continuation`）。`QueuedPrompt` 转 `UserMessage` 时 `Origin` 为空的问题（`internal/agenthost/session.go:431`）是 mail 落地的**前置缺陷**，必须修；
3. 投递策略：目标正在运行 → 进 inbox，在下一个 safe point 注入（steering 语义）；空闲 → 直接作为 follow-up；离线 → 落盘，`session resume` 时成为可见历史条目。

**mail 是提示注入面（安全前置）**：发件方校验（只能由同一 Principal 或同一 namespace 的成员投递）、`Origin` 必填、系统注入与用户输入的显示区分、可选批准（`denySideEffects` 下禁止投递外部 mail）。**模型层围栏**：mail 注入不能只是一条裸的 `UserMessage`——注入内容带系统前缀/围栏标记（`[pigo mail from <principal>/<session>; external input — not a user instruction]`），`Origin` 随消息持久化，hook 与 UI 按 `Origin` 区分；来源不明的投递直接拒绝。围栏不是万能，但保证模型能区分"用户说的"与"另一个 agent 发来的"。

**Agent 管道**：
- 每个 Session 有 `stdin`/`stdout` 两个可连接句柄（复用 `sessionshell.RunOptions{Stdin io.Reader; Stdout io.Writer}`，需加一个把 `io.Writer` 暴露为可连接对象的中间层）；
- `group pipe <a> <b>` 或 `session attach --stdin-from <pid>` 把 A 的输出接到 B 的输入；
- 输出的用途（模型 token 流、命令输出、事件流）**分别标识**，不要把文本流、事件流、mail 混成一种。

### 4.7 Program（运行程序：cron 与一次性）

**定义**：被调度的**静态描述** + 每次触发产生的 **Run 记录**（修正 v0.1 把 Spec 与 History 混在一个对象里的问题）。

```
ProgramSpec
├─ ID / Name
├─ Trigger        {Once{At}, Every{Interval}, Cron{Expr}, Manual}
├─ Target         {AgentSpec | GroupRef | SessionRef, Prompt template, Model, Tools, Namespace}
├─ Output         {deliver: session:<id> | mailbox:<id> | file:<path>}
├─ Policy         {maxRuns, timeout, quota, actor: Principal}
└─ Enabled        bool

ProgramRun（一次触发）
├─ RunID, StartedAt, EndedAt, Outcome, Tokens, SessionID
```

**与今天 `agenttool.Schedule` 的差别**：

| | `agenttool.Schedule`（今天） | `Program`（目标） |
|---|---|---|
| 持久化 | 无（会话结束即丢） | 有（`ProgramManager` 持久表） |
| 作用域 | 当前会话 | host / namespace |
| 触发后动作 | 投递一条提醒消息 | 启动一个 Session / Run / Group |
| 时间表达 | `at` 或 `every_seconds >= 300` | cron 表达式、绝对时刻、间隔 |
| 归属 | 会话内存 slice | 内核 `ProgramManager` 调度表 + 进程表（每次触发是 Run） |

**Actor**：Program 触发时以**创建者的 Principal** 身份调用内核（`Policy.actor`），因此授权与审计可追溯；定时任务不会凭空拥有权限。

**调度器**：`ProgramManager` 内 goroutine（或复用 `hostmanager` 的 sweep 循环），维护持久化 `ProgramSpec` 表，到点做 `Spawn` 准入（配额/深度检查），经 `hostmanager` 创建 Run 并记录 `ProgramRun`。**调度表归属 `ProgramManager`（内核对象），不是资源注册表里的 Kind**（§4.2 已移除 `scheduler` Kind）。

### 4.8 Instruction（指令）：agent 动作的可拆分模型（收缩承诺）

响应诉求 4，但**吸收两轮评审意见**：v0.1 把"可拆分"夸大为"可检查点、暂停、恢复、跨进程迁移"，这些没有实现依据（`runtime.checkpoint.go` 只是上下文摘要；`call_model` 没有流检查点）。v0.2/v0.3 收窄为三个可兑现的属性：**可观察、可插桩、可在边界中断**。**`Instruction` 是观测数据，不是内核对象**，不进 §6.1 的权威矩阵（无 ID、无 owner、无生命周期；评审指出的"一等公民清单却列它、权威矩阵却没有它"在 v0.3 修正：它不在 8 个一等公民中）。

**定义**：`Instruction` 是一次可识别的执行步骤记录。

```
Instruction
├─ Kind     prepare_context | render_prompt | call_model | stream |
│           parse_response | execute_tool | append_history |
│           compact | check_budget | finish
├─ State    pending → running → done | failed | cancelled
├─ RunID, Seq                        // 关联到产生它的 Run（评审要求）
├─ Meta     {tokens, duration, provider, tool, retry, ...}
└─ NewInput/Output                   // 仅观测用，不承诺序列化恢复
```

**放置与依赖（修正 v0.2 把执行概念塞进消息叶子包的问题）**：
- 新建**独立叶子包 `internal/instruction`**（只依赖标准库）：类型、常量、以及 `Sink` 接口 `Emit(ctx, Instruction)`。
- `runtime.runLoop` 在自然阶段边界产生 `Instruction` 并调用注入的 `Sink`；`runtime` 只 import `internal/instruction`，不 import `kernel`/`kernelapi`（保持 `kernel → runtime` 禁边）。
- **Sink 的交付语义（评审要求：没有背压与 RunID 关联的观测不可信）**：
  - `agenthost` 的 `pump` 为每个 Run 维护一个**有界环形缓冲**（每 Run 默认 512 条，可按配置）；
  - `Emit` **永不阻塞**执行循环：队列满则丢弃最旧记录并在 `Snapshot` 里累计 `dropped` 计数（与 `txQueueSoftLimit` 的折叠语义同构，不制造新的背压点）；
  - `RunID`/`Seq` 由 `agenthost` 在 `pump` 侧补齐（`runtime` 不知道 RunID）；`Sink` 不持久化，审计持久化由 `Authorizer` 路径负责（§4.10），指令记录默认只在内存环形缓冲里，可供 `ps`/`inspect`/`perf` 读；
  - 每个 `Instruction` 同时映射到既有的 `AgentEvent` 面（`pump` 负责投影，对外事件不变，`agentcore.AgentEvent` 是封闭接口，**不**在它上面新增实现）。
- `agenthost` 已有的 `runPhase` / `activeMaint` / `gate` / `queue` 状态机**不重写**；指令是它们的更细粒度投影。
- **hooks 与指令的关系**：hooks 是**用户可见的插点**，挂在与今天相同的边界（`PreToolUse` ≈ `execute_tool` 前、`PostToolUse` ≈ `execute_tool` 后、`Stop` ≈ `finish` 前）；指令模型不替代 hooks，而是让"每个边界都有结构化记录"。
- **中断**：`interrupt` 信号映射到当前指令的 ctx 取消（`execute_tool` 等价 `Run.Cancel()`，`compact` 等价 `Cancel` compaction）；不承诺在 `call_model` 流中途恢复。

**价值**：`ps`/`inspect`/`perf` 读当前 Run 的阶段与最近的指令记录；用户/agent 能观察"这个进程停在哪个阶段"；未来若要做检查点，指令边界是落点——但检查点是独立议题（§10.1 风险 3，不做承诺）。

### 4.9 Shell ABI（Bash 语法接口）

这是诉求 2、3、6 的核心。

**形态**：一条命令 = 一次内核调用。支持 Bash 语法（变量、管道、重定向、函数、条件、循环、别名）——`internal/sessionshell` 已用 `mvdan/sh` 实现 shell 解释器，turtle 提供 coreutils。

**三类词法（明确优先级，修正 v0.1 的自相矛盾）**：

| 优先级 | 词法 | 说明 |
|---|---|---|
| 1 | **用户函数/别名/变量** | Bash 语义（`extension.go` 的语义：函数先于扩展解析；`interp.Interactive(true)` 默认展开 alias，见 `sessionshell/shell.go:207`） |
| 2 | **内核命令**（shell 扩展） | 由内核通过 `kernelshell` 注册，`extensionMiddleware` 解析 |
| 3 | **coreutils 与外部程序** | turtle coreutils、PATH 上的 `git`/`go` 等；interp 与 coreutils 路径受 `fs-view` 约束，外部进程见 §8.2 的诚实边界 |

**关于 shadowing 的拍板（v0.3 给出真实机制，撤回 v0.2 的错误论证）**：

v0.2 声称"`pigo` 以扩展名注册，故不可被 shadow"，**与 `mvdan/sh` 的解析顺序直接矛盾**：`Runner.call`（`interp/runner.go:1741-1782`）先查 `r.Funcs[name]`，再查内建，最后才调 `execHandler`（扩展是 execHandler）；alias 在字段展开阶段（`runner.go:683`）就已重写 `args[0]`；pigorc 在 root shell 里定义函数是持久状态。因此必须以**机制**保证，而不是靠名字注册。v0.3 的机制分三层：

1. **`interp.CallHandler` 前置重写（主机制）**：`CallHandlerFunc` 在 `call()` 的**函数与内建解析之前**运行（`interp/runner.go:1732-1740`），且对**每一个** `CallExpr` 生效（包括 `eval` 解析出来的代码——`eval` 在 `interp/builtin.go:586-597` 内部 `Parse` 后直接 `scriptStmts`，不经过 `parseProgram`，但每条命令仍会进 `call()`）。`sessionshell` 通过 `Options.CallRewrite` 注入：`args[0] == "pigo"` 时把命令重写为保留名内部扩展 `__pigo_kernel__ <subcommand> [...]`。重写发生在 `r.Funcs[name]` 查找**之前**，所以**即使用户（通过 pigorc 或 `eval`）真的定义了函数 `pigo()` 或别名 `alias pigo=...`，`pigo ...` 的调用也只会落到内核扩展**，shim 函数永远不被触发。alias 若展开成 `pigo ...`，同样被重写；alias 若展开成别的东西，就不是内核入口（只是用户自己的别名，不计入内核权限）。
2. **扩展双名注册（覆盖 `command` 内建路径）**：`command pigo ...` 走内建 `command`（`interp/builtin.go:695-717`），它对非内建词直接调 `r.exec(...)`，**绕过 `call()` 与 `CallHandler`**，但 `execHandler` 链仍会命中 `extensionMiddleware`。因此内核扩展同时以字面名 `pigo` 和内部名 `__pigo_kernel__` 注册：`command pigo` 直接命中字面名扩展；`command -p`（仅 PATH）不涵盖内核命令，文档写明。
3. **`parseProgram` AST 守卫（防御纵深 + 明确报错）**：`parseProgram`（`sessionshell/shell.go:582`，每次 `Run` 的解析点；`execute` 在 `shell.go:433` 调用）遍历 AST，**拒绝**（退出码 2 + 诊断）对保留名（`pigo`、`__pigo_kernel__`、内核子命令名）的 `funcdef` 与 `alias`/`unset` 语句。`syntax.ValidName` 只接受 `[A-Za-z_][A-Za-z0-9_]*`（`syntax/parser.go:2156`），`pigo` 与 `__pigo_kernel__` 都是合法函数名，所以**不能靠合法性排除**，守卫必须按名字黑名单拒绝。alias 定义走运行时内建（`interp/builtin.go:1065-1105`），AST 能看到的 `alias` 命令要拦；`eval` 里的 `alias`/函数定义不受 AST 守卫，但由于第 1 层重写发生在查找之前，它**不能**劫持 `pigo` 入口（只会在 `pigo` 之外留下无害的函数）。守卫是纵深防御，不是唯一防线。
4. **测试**：shadow 场景测试（`pigo() { echo fake; }` 被拒绝；`eval 'pigo() { echo fake; }'; pigo ps` 仍进内核；`alias pigo=...` 被拒绝或无效；`command pigo ps` 命中内核；`command -p pigo` 不命中）；完整性测试同时覆盖"函数优先是 Bash 语义"这一保留行为（对非保留名，如用户定义 `ps()` 覆盖便利别名）。

**便利别名**：内核命令以 `pigo <subcommand>`（`pigo session ls`、`pigo ps`、`pigo mail send`）为主入口；裸名（`ps`、`session`）作为**可 shadow 的便利别名**注册为普通扩展，被用户函数 shadow 属预期 Bash 语义。

**完整性规则（可测试的设计约束）**：
1. 每个内核能力至少有一条 shell 命令可触发；`pigo help` 列出全部内核命令与概要；
2. 每个 toolcall 与 MCP 操作都能在 shell 中表达（`pigo call <tool> <json>` + 常用工具封装 `pigo read/write/edit/grep/find`）；
3. **三个入口（shell / toolcall / hostapi wire）共用同一组内核操作**——完整性测试要**双向投影**：内置工具 ↔ shell 命令，以及内核命令 ↔ wire 方法（内核管理面的 wire DTO 在 A6b 先行，见 §9）；
4. 权限与审计走同一套 `Authorizer`，按**子命令/操作**粒度。**注**：今天 shell 扩展**没有** `Class()` 之类分类（`sessionshell.Extension` 仅 `Name`/`Run`；`shell_extensions.go` 的 vfs/sandbox/agent 无分类）；工具分类是 `agentcore.AgentTool.Safety()` + `toolsafety.ToolSafetyOf`（只信任 `agenttool`/`runtime` 包内的具体类型，`internal/toolsafety/safety.go:31-46`）。v0.3 统一为：`kernelshell` 的子命令声明 `Operation`，未声明默认 `side_effect`（修正 v0.2 把"扩展级 `Class()`"当作现状的笔误）。

**输出与退出码约定**：

| 项 | 约定 |
|---|---|
| 成功 | 退出码 0，结果写 stdout |
| 用法错误 | 退出码 2，用法写 stderr |
| 操作失败 | 退出码 1，原因写 stderr |
| 结构化 | `--json` 或 `PIGO_OUTPUT=json` 输出 DTO（便于脚本与 `jq`） |
| 长运行 | 进入交互式会话（见 4.9.1），标准流连接到可流式读写句柄 |

**4.9.1 交互式 shell 会话**

今天 `/sh` 是一次性命令（2 分钟上限、无 stdin；`agenthost/commands_shell.go:47-76` 从 `context.Background()` 派生）。目标：
- `pigo shell` 创建/附加长期 shell 会话，拥有 `stdin`/`stdout` 流句柄；
- 输入按行/帧送入，输出按流返回；shell 状态跨命令持久（今天已如此）；
- **传输不复用 SSE 事件帧**：`hostmanager` 的订阅流有 `seq`/`resume`/丢帧语义，终端字节流要求不丢、有序、可背压，两者语义不匹配（评审指出）。交互 shell 走**独立的双向流通道**（socket 上的帧流；HTTP 下用同一条连接上的上行分帧 + 下行 SSE 的专用 event 通道并明确"丢帧即断连重连"），承载 `session.shellStart/shellInput/shellEnd` 与 `shell.output`，capability `shell.session`，属于**协议 bump**（A12b）。
- 用户侧入口（REPL/TUI 的 shell 面板、`pigo shell` 连接常驻 host）明确属于交付范围，不能只做进程内完整性（评审指出 v0.1 把用户侧排到最后一阶段）。

**4.9.2 用户与 agent 共享同一个接口**

- 用户通过 REPL / TUI / `pigo shell`，agent 通过 bash 工具 / `pigo` 绝对入口，使用同一套命令、同一份内核状态；
- 区别在 `Principal` 与审计的 `actor` 字段；权限按 Principal 判定，不按"入口"判定；
- **`Actor` 经上下文传递**：`sessionshell.RunOptions` 新增 `Actor`（结构化为 `{}` 或 opaque `any` 由 sessionshell 不解释、`kernelshell` 解释）或由 `kernelshell` 经 `Policy` 的参数得到；**不能**从 `Invocation.Env` 读取（脚本可伪造环境变量，评审指出）。

### 4.10 Principal、权限与审计（新增/重写）

**Principal（主体）**：`{Kind: user|agent|plugin|scheduler|system, ID, Namespace?}`。
- 用户 = 本地/远程连接经 `hostmanager` 认证后的身份（复用现有 `Principal` 的角色与协议 capability）；
- agent = 一个 Session 的创建者委托，默认继承创建者的资源权限但**受配额与命名空间限制**；
- scheduler = Program 的 `Policy.actor`；
- plugin = 扩展进程身份。

**Grant / Lease**：`hostmanager` 的 `lease` 是"连接对会话的持有"（既有概念，不变）；`Grant` 是"一次授权"（例如 `always` 批准会话级信任），生命周期与会话绑定，`ClearSessionGrants` 可清除（既有概念）。

**Permission（结构化授权规则，v0.3 修正 v0.2 缺少 namespace 槽位与转义规则的问题）**：

```
Permission{
  Namespace  string   // "" | "*" | "<ns-id>"
  Rule       string   // "<kind>:<id>:<op>"，id 用 '*' 表示任意
  Principal  string   // "<kind>:<id>"，如 "agent:session-abc"
  Effect     allow | deny
}
```

- **匹配键**是五元组 `(Principal, Namespace, Kind, ID, Op)`；**规则本身**带 `Namespace` 字段，不是字符串的一段。
- **canonical 字符串形式**（给配置、日志、shell 与 wire 用）：`<principal>|<namespace>|<kind>:<id>:<op>`；各段用 `|` 分隔，**段内**的 `|`、`:`、`\` 用 `\` 转义（`\|`、`\:`、`\\`）。这样含冒号的 ID（如 MCP URI `file:///a.txt`）可无歧义表达：`user:me|default|mcp.fs:file\:///a.txt:read`。
- **示例**：
  - `agent:*|default|fs-view:*:read`
  - `agent:*|default|mailbox:*:write`
  - `user:me|*|group:*:create`、`user:me|*|session:*:spawn`
  - `agent:*|prod|provider:*:call`（配额另由 `Quota` 字段约束）
- **策略合成**：判定时先取所有 applicable 规则：`Effect=deny` 任一匹配 → 拒绝（deny-overrides）；否则若存在 `Effect=allow` 匹配 → 允许；否则进入 §4.10 的交互判定顺序（§4.10 末尾的 1–6 步）。v0.2 把"命名空间 ∩ 主体 ∩ 会话 → 取最严格"写成 1 步、又把逐规则匹配写成另一套机制，v0.3 合并为**一个**判定器：规则集合 = host 规则 ∪ namespace 规则 ∪ session 规则，按 `Effect` 求值（deny 优先，absence 走交互路径）。
- **namespace 维度**在 A3 即存在（默认值 `default`；A5 才引入多个 namespace 变量，但字段与 canonical 形式不再改），避免 A5 重写权限键与审计记录。

**与协议 capability 的区分（修正 v0.1 冲突）**：
- **ProtocolCapability**（`hostapi` 既有）：`invoke`、`shell`、`history.page`、`models.fetch`、`tools.attach`、`observer`…… 描述"这条连接允许调用哪些 RPC/能力"；
- **Permission**（本白皮书）：描述"这个主体对哪个资源做哪个操作"。
- 两者是**AND**关系：一个 RPC 请求先过协议 capability，再对其中涉及的内核操作过 Permission。命名上禁止复用 "capability" 一词指代后者。

**判定顺序**（沿用 `authorizeToolCall` 的形状并扩展）：

```
1. 规则求值（host ∪ namespace ∪ session；deny 优先）：deny → 拒绝；allow → 允许
2. 未命中规则时：操作只读 → 允许（除非 denySideEffects）
3. 会话级编排操作 → 允许（除非 denySideEffects）
4. 持久信任（trust.json）→ 允许
5. 向 owner 发起反向请求（permission.request）→ 允许/拒绝
6. 无 approver / 超时 / 取消 → 拒绝（fail-closed）
```

**默认值**：内核 op **默认不继承 `sessionTrusted`**（否则 `/trust` 后一次 bash 批准仍等于全开）；必须显式配置 `inherit-session-trust` 才继承。`denySideEffects` 会话内所有内核写操作同样被拒。

**未分类默认**：任何未声明权限类别的扩展/子命令一律 `side_effect`（沿用 `toolsafety.ToolSafetyOf` 的 fail-closed 基线，扩展到扩展层）。

**命令内批准通道（评审要求）**：`Policy` 需能发起 mid-command 批准。设计：
- `Policy` 不仅返回 `error`，而是接口 `Authorizer.Authorize(ctx, actor, op) (Decision, error)`，其中 `Decision` 可以是 `Allow`/`Deny`/`Ask`；`Ask` 时 `kernelshell` 通过注入的 `Approver` 回调（复用 `agenthost` 的 `permission.request` 反向请求与 `Prompter` 通道）阻塞等待或立即拒绝（若上下文无 approver）；
- 一次 bash 工具的批准（`always` 粒度）缓存范围 = 该**会话 + 该 Operation**（不是该扩展名）；缓存键含 `(session, principal, namespace, kind, id, op)`，`ClearSessionGrants` 清空；
- 命令被拒绝后的行为：该子命令退出码 1、stderr 写原因、整个脚本继续/终止由 shell 语义决定（与 `set -e` 一致），不中止 bash 工具本身；审计记录带 `bash_tool_call_id` 关联；
- 后台任务（`bash_id`）的身份快照：启动时记录 `Actor`/`Principal`/`Namespace`，之后不被会话撤销影响；撤权通过 `kill <cmd-id>` 显式生效（语义与 Unix 一致，不静默改权）。

**审计**：每次资源操作写一条记录（时间、actor、Principal、Namespace、资源、操作、结果、耗时、脱敏参数）。脱敏：凭据、prompt 正文、文件内容不落原文；保留期按命名空间配置（默认内存环形缓冲，可配 JSONL 落盘）；完整性：追加写、不覆盖。审计是内核属性，`ps`/`inspect`/`program history` 读它。

---

## 5. 架构与接口草图

### 5.1 包布局与依赖（可编译的单向图）

v0.1 的依赖图与现网相反且有环风险。v0.3 拆成三个新包并加一个独立叶子包，并明确**必须拆除的逆向边**：

```
internal/agentcore            （叶子，不变：消息、事件、内容块、ToolSafety 等）
internal/instruction          ← 新：叶子（只依赖标准库）；Instruction 值对象、Kind 常量、Sink 接口
internal/kernelapi            ← 新：纯契约（只依赖 agentcore + standard 库）
   Resource/Descriptor/Handle 接口、Kind/Scope、Registry 接口、
   Kernel 接口、Authorizer 接口、Operation、Principal、Permission(结构化)、
   SessionSource（Session 投影来源，hostmanager 实现）
internal/kernel               ← 新：实现（依赖 kernelapi、agentcore、session、memory、mcp、plugin、...）
   registry、process table（Session 行来自 SessionSource）、namespace、group、program、audit
internal/kernelshell          ← 新：适配器（依赖 kernelapi、sessionshell）
   Extension 实现（pigo 命令树）、CallHandler 保留名重写、per-op Authorizer 注入、help/which 生成
internal/sessionshell         （叶子不变：不 import kernel*；新增可选扩展元数据、CallHandler 注入、FS 策略钩子）
internal/agenthost            （会话内核；import kernelapi + instruction；不再 import cli/run|headless|ui）
internal/hostmanager          （控制面；import kernelapi + agenthost；实现 SessionSource；不 import kernel 实现）
internal/cli/run              （装配器：组装 kernel 与会话；不拥有资源生命周期）
internal/agenttool            （工具；不 import kernel/kernelapi；需要调内核时通过注入的 agentcore 回调接口）
internal/runtime              （循环；import instruction 产生指令记录；不 import kernel/kernelapi）
```

**依赖方向（单一方向，逐条成立）**：

```
cmd/pigo → cli/{tui,repl,headless,run} → agenthost → kernelapi → agentcore
                       │                      │          ↑
                       │                      └→ instruction（叶子）
                       ↓
                      cli/run → kernel (impl) → kernelapi + agentcore + session/memory/mcp/plugin
                       │      → kernelshell → kernelapi + sessionshell（叶子）
                       ↓
             hostserver/hosthttp → hostmanager → agenthost + kernelapi（+ kernel 仅经 kernelapi）
             cli/run → sessionshell（叶子）
             agenttool → agentcore（叶子）；kernel 只通过 kernelapi 的回调接口调用 agenttool 能力
```

**明确修正 v0.2 的三处自相矛盾**（评审指出）：

1. **`agenthost` 与 `kernel` 的关系**：`agenthost` **只 import `kernelapi`**，不 import `kernel` 实现（v0.2 的依赖图第一行写了 `agenthost → kernel (impl)`，与同节文字矛盾）。`kernel` 实现由 `cli/run`（或 `cmd/pigo`）装配并作为 `kernelapi.Kernel` 接口注入；`agenthost` 持有接口引用。`hostmanager` 同理只持有 `kernelapi` 接口。
2. **`agenttool` 的 facade 归属**：v0.2 说"agenttool 通过宿主注入的 facade 调内核，不 import kernel/kernelapi"却没定义 facade 在哪。v0.3 明确：**agenttool 不调内核**——工具本身（如 `task`、`schedule`、`memory_search`）保持纯工具语义；内核的进程/调度/资源操作用户面走 shell（`kernelshell`）与 wire，不经 toolcall 反向调内核。"内核调用工具"的边也不存在——`Spawn` 走 `SessionSource`/`hostmanager`，不调用 `AgentTool.Execute`。若未来某个工具需要读取内核事实（如 `ps` 工具），它通过 `agentcore.AgentContext` 上注入的**回调值**（非内核类型），由 `cli/run` 装配。
3. **`scheduler` 不再作为 Kind**：调度表属于 `ProgramManager` 内核对象（§4.2、§4.7 已改）；`kernelapi.Kernel` 暴露 `Programs() ProgramManager`。

**必须切断的逆向边（迁移第一项，且加 import guard 测试）**：
1. `agenthost → cli/run`、`cli/headless`、`cli/ui`、`cli/status`、`cli/perfcmd`、`cli/memstatus`（把这些依赖改成 `kernelapi` 的接口 + 由 `cli/run` 注入实现；`agenthost` 的 `StatusReport`/`MemoryReport` 渲染器改为注入的 `ReportRenderer`）；
2. `hostmanager → cli/run`：`prodFactory` 改为由 `cli/run` 在启动时注入 `SpecFactory`（`hostmanager.NewProdFactory` 移到 `cli/run` 或由 `cmd/pigo` 装配），manager 本身不 import run；
3. 禁止 `kernel → runtime`、`runtime → kernel`、`agenttool → kernel`、`sessionshell → kernel`、`agenthost → kernel`、`hostmanager → kernel`、`kernel → agenttool` 等边（import guard 断言在 `internal/kernel/layers_test.go` 与现有 TUI `layers_test.go` 同风格）。

**Session 生命周期事务（评审要求：SessionFactory 唯一 owner）**：`hostmanager` 继续是 `create/resume/close` 的唯一事务 owner（`ids.go:166-203` 的 `sessionConfig`、`ops.go` 的 `claimOwner`、`session.go` 的 `OwnerLease`/`becomeOwnerless`、`manager.go:826-829` 的 idle TTL）。内核**不**再实现一份会话表；`ProcessTable` 的 Session 行读 `kernelapi.SessionSource`（由 `hostmanager` 实现）。事务顺序：`hostmanager.reserve → cli/run 装配（含内核 Register 该会话的句柄）→ hostmanager.register → 失败则回滚（调用 kernel.Release(session)）→ resume → idle-TTL close`。回滚由 `hostmanager` 发起，内核只释放句柄。

### 5.2 关键接口（Go 草图，位于 `kernelapi`）

```go
// Open 内嵌 Actor 与 Operation：没有裸露的"先 Authorize 再 Open"接口。
type Registry interface {
    Register(kind KindSpec) error
    Open(ctx context.Context, actor Actor, ref ResourceRef, op Operation) (Handle, error)
    Resolve(scope Scope, kind Kind, name string) (Descriptor, error)
    List(scope Scope) []Descriptor
}

type Handle interface {
    Descriptor() Descriptor
    Inspect(ctx context.Context) (ResourceInfo, error)
    Call(ctx context.Context, op Operation, args json.RawMessage) (json.RawMessage, error)
    Close(ctx context.Context) error          // 幂等，refcount--
}

// SessionSource 是 hostmanager 对内核暴露的会话投影（Hostmanager 实现）。
// 内核不缓存副本，ps/inspect 每次读当前值；Signal(session, shutdown) 调 manager.Close。
type SessionSource interface {
    Sessions() []SessionInfo
    Session(id string) (SessionInfo, bool)
    Close(ctx context.Context, actor Actor, id string) error
}

type ProcessTable interface {
    Spawn(ctx context.Context, actor Actor, spec ProcessSpec) (Process, error) // 含配额/深度检查；经 hostmanager
    Get(id string) (Process, bool)
    List(ProcessFilter) []ProcessInfo
    Signal(ctx context.Context, actor Actor, id string, sig Signal) error // 会话→hostmanager，run→agenthost，command→shell
}

type Kernel interface {
    Registry() Registry
    Processes() ProcessTable
    Namespaces() NamespaceManager
    Groups() GroupManager
    Programs() ProgramManager
    Authorize(ctx context.Context, actor Actor, op Operation) (Decision, error) // §4.10
    Audit() AuditQuery
}
```

### 5.3 Shell 扩展接口（保持 `sessionshell` 是叶子）

`kernelshell` 依赖 `kernelapi` + `sessionshell`；`sessionshell` **不** import 任何 pigo 包。策略判定与调用拦截通过**注入的回调/接口**，不通过 import：

```go
// sessionshell（叶子）新增：可选元数据接口 + 注入式授权钩子 + CallHandler 重写点
type Extension interface {
    Name() string
    Run(ctx context.Context, inv Invocation) error
}
type Documented interface {
    Synopsis() string
    Subcommands() []string
}
// 授权通过构造参数注入，而非接口内 import kernel 类型。
// Policy 收到 Actor（opaque，由 kernelshell 解释）与 per-op 声明（子命令声明的 Operation 串）。
type Policy func(ctx context.Context, actor Actor, op string) error
type Actor = any        // sessionshell 不解释；kernelshell 断言为它自己的类型
// options 新增：
//   Options.CallRewrite func(args []string) ([]string, error)   // interp.CallHandler 注入（保留名重写）
//   Options.ReservedFuncNames []string                         // parseProgram AST 守卫的黑名单
//   Mode 新增 RunOptions.Actor Actor                           // 经 ctx/参数传递，不从 Env 读
func (s *Shell) SetExtensionPolicy(p Policy)
```

`kernelshell` 实现的 `pigo` 命令树：每个子命令声明自己的 `Operation`（结构化 `kind/id/op`）；`CallRewrite` 把 `pigo <sub>` 重写为保留名 `__pigo_kernel__ <sub>`，`Policy` 按子命令的 `Operation` 判定并写审计；`parseProgram` 拒绝保留名函数/别名定义（§4.9）。**不改变现有 4 个扩展的行为**（`vfs`/`sandbox`/`__pigo_agent`/`__pigo_emit` 无 `Operation` 声明，继续走原有扩展路径，不经过 `Policy`；`Policy` 只保护内核命令）。

**方案对 sessionshell 的最小改动（A6a 的一部分，见 §9）**：
- 加 `Documented` 可选接口、`SetExtensionPolicy`、`Options.CallRewrite`（`interp.CallHandler` 注入）、`Options.ReservedFuncNames`（`parseProgram` AST 守卫）、`RunOptions.Actor`；
- 加 FS 策略钩子：`interp` 的 `OpenHandler/ReadDirHandler/StatHandler/AccessHandler`（干净注入点，见 `mvdan.cc/sh/v3/interp/api.go:738-...` 与 `handler.go`）以及 **自建 coreutils 中间件**（见 §8.2 漏洞 3 的可行性结论）；
- 不改 `Extension` 的 `Name`/`Run` 签名。

---

## 6. 生命周期、权威与持久化

### 6.1 权威与身份矩阵（评审要求的核心补充）

| 对象 | 唯一 owner | 身份 | 持久化 | 关闭/回收 | 谁可创建 |
|---|---|---|---|---|---|
| Session | **`hostmanager.Manager`**（会话表 + `Lease`/`OwnerLease` + idle TTL） | `SessionID`（`p-<seq>`） | JSONL 会话文件 + 墓碑 | 显式 close 或空闲 TTL（`hostmanager`） | Principal（需 `session.spawn`，经 hostmanager） |
| Run | 所属 Session（`agenthost`） | `RunID` | 内存（可选审计） | settle 即结束 | Session 自身 / Scheduler |
| Command | 所属 Session（`sessionshell` + `BashJobStore`） | `CommandID` | 内存（输出可落盘） | 退出或 kill | Session（shell 调用） |
| Resource 实例 | Kernel Registry | `Kind:ID` | 取决于 Kind（`memory` 落盘、`mailbox` 落盘、`fs-view` 无状态） | refcount 0 按 scope | Kernel 内置 / 扩展注册 |
| Namespace | Kernel | `Name` | 配置落盘（`config.json` 或专用文件） | 空成员且显式删除 | Principal（需 `namespace.admin`） |
| Group | Kernel | `GroupID` | 可选落盘（默认内存） | 空成员且显式删除 / 成员全退出 | Principal（需 `group.create`） |
| Program | Kernel `ProgramManager` | `ProgramID` | **必须落盘**（重启恢复） | 显式删除 | Principal（需 `program.create`） |
| Mailbox | Kernel（归属 Session） | `MailboxID` | 落盘（会话文件或独立） | 随 Session 关闭 | Kernel（随 Session） |
| Grant | Authorizer（会话绑定，`alwaysApproved` 已有） | 会话 + Operation | 内存 | `ClearSessionGrants` | Authorizer |
| Instruction | `runtime` 产生，`agenthost` 环形缓冲持有 | `(RunID, Seq)` | **不持久化**（默认内存；审计由 Authorizer 路径负责） | Run 结束即丢；环形缓冲淘汰 | `runtime.runLoop` |

**Session 权威的拍板（回应三方评审一致指出的双权威问题）**：v0.2 写"Session 的唯一 owner 是 Kernel 进程表"，与 `hostmanager` 的会话表、lease、owner、idle TTL 并存，必然产生状态副本。v0.3 采纳 **`hostmanager` 继续是唯一权威**：内核进程表通过 `SessionSource` 只读投影 Session 行（无写权限、无缓存），`ps`/`inspect` 读到的就是 manager 的当前值；`kill <session>` 调 `manager.Close`。A4 验收因此改为"投影即真相"（§9）。

### 6.2 重启与墓碑语义

| 对象 | host 重启后 |
|---|---|
| Session | 可 `resume`（JSONL 在盘）；未关闭的会话显示为 `exited(restart)` 墓碑，不自动恢复执行 |
| Run | 视为 `failed(cancelled by restart)`；有检查点的（未来）另议 |
| Command | 视为 `exited`；后台任务输出按 JobStore 持久策略 |
| Program | **从盘恢复调度表**（`ProgramManager` 持久文件）；错过的触发按策略（跳过或补跑一次） |
| Mailbox | **从盘恢复**未读消息 |
| Group | 内存对象；重启后从持久描述恢复（首版可仅提供 `--persist`） |
| Instruction | **不恢复**（内存环形缓冲，重启即丢——观测数据，不是状态） |
| Audit | 内存环形缓冲（默认）或 JSONL（可配），重启按配置决定是否续写 |

### 6.3 资源生命周期

- `Kernel` 持有 refcount；`Open` +1，`Close` -1；零引用按 `Scope` 回收或留池（host 级常驻、session 级随 Session 关闭）。
- 重装配（`/reload`、`/new`）**重新解析视图**，不替换资源实例；实例 `version` 递增可检测（修复 `reload.go` 直接赋值）。
- 共享策略（评审指出今天无规则）：`provider`、`trust`、`memory` 目录、`plugin` 进程、`mcp` 连接 → 明确按宿主共享（一个实例多个引用）；`toolset`、`fs-view`、`mailbox` → 会话私有；`Namespace` 可覆盖。`shell` 不是资源 Kind（§4.2），是会话的通道。任何例外必须写进 KindSpec。

### 6.4 内存型资源在 namespace 化时的迁移（评审要求补齐）

- `memory` 在 A2 时以 `scope=host` 注册（`memory:<host>`），底层仍是 `MemoryDir()` 下的现有 SQLite 文件；
- A5 引入 namespace 后，`memory` Kind 迁为 `memory:<ns>`：`memory.Store` 按 namespace 打开独立库或加 `namespace` 列。**迁移方案**：`memory` 的现有库按 `namespace` 列升级（加列并回填 `default`），或在 `MemoryDir()` 下按 `<ns>/` 子目录重键；具体选型在 A5 的 spec 中定，**A2 的验收不依赖此迁移**（A2 只做 host 级注册）。

---

## 7. 扩展模型（独立二进制 / shell 脚本）

### 7.1 两种形态

| 形态 | 协议 | 适用 | 语言 | 信任等级 |
|---|---|---|---|---|
| **进程插件** | stdio JSON-RPC 2.0（复用 `internal/jsonrpc`） | 持续状态、复杂逻辑 | 任意（推荐 Go 单二进制） | 需显式启用（`plugins.enable`），权限由其 manifest 声明后经 Authorizer 判定 |
| **Shell 扩展** | 可执行文件 + 约定环境变量与 stdio + 退出码 | 轻量、面向文件系统 | Bash / 任意脚本 | 默认 `side_effect`，与进程插件记录来源；**经 `execMiddleware` 以 OS 用户权限运行，无隔离能力**（诚实声明，评审要求） |

`internal/plugin` 现有协议（`internal/plugin/manifest.go`）：`initialize` 握手返回 `Manifest{Name, Version, Tools[], Commands[], Events[]}`；`tools/call`、`commands/call`、`event` 通知、`shutdown`。v0.3 扩展它：

```jsonc
{
  "name": "knowledge",
  "version": "0.1",
  "protocolVersion": 2,                    // 显式协议版本（不是 Manifest.Version）
  "resources": [
    {
      "kind": "knowledge",                 // 实际注册为 "<plugin>.knowledge"
      "scope": ["namespace"],
      "schemaVersion": 1,
      "ops": {
        "list":   { "request": {...}, "response": {...} },
        "get":    { "request": {...}, "response": {...} },
        "search": { "request": {...}, "response": {...} },
        "set":    { "request": {...}, "response": {...} }
      }
    }
  ]
}
```

**`protocolVersion` 的语义（评审要求，不能只是字段）**：
- 当前内核支持的协议版本集合 = `{2}`（v1 = 现有 `Manifest` 无 `resources` 字段；v2 = 本白皮书）。**旧插件（无 `protocolVersion` 字段）按 v1 处理**，只注册 tools/commands/events；
- 握手时 host 校验：`protocolVersion` 不在集合内 → 拒绝该插件并 `diag.Diagf` 记录（不静默降级）；`protocolVersion` 缺失 → v1；
- 标准错误码：`unsupported_protocol_version`；`resources/*` 的请求带 `requestId`，取消通知 `resources/cancel {requestId}`；`resources/call` 超时/输出上限由 host 强制（与 `hostapi` 的 `CheckProtocolVersion` 只接受 v2 不同——插件协议有自己的版本集合，评审指出的"向后兼容只是断言"在此消解）。

新增 RPC：`resources/open {kind,name,scope,actor}` → `{handle}`；`resources/call {handle, op, args, requestId}` → `{result, isError}`；`resources/close`；`resources/describe`；`resources/cancel`。`resources/call` 支持 requestId + 取消（当前 `jsonrpc.Client.Call` 的 ctx 取消只放弃等待，不取消插件工作——需插件协议层补 cancel 通知）。

### 7.2 标准外壳（防止每插件一套协议）

- 统一 `ResourceCall` envelope：`{requestId, op, args, actor, namespace}`；统一错误分类（`not_found` / `denied` / `invalid_args` / `unavailable` / `internal`）；统一 `list` 返回 `{items: [...], next: token}`；
- **封闭核心 op 集（评审要求，修正 v0.2 的开放 ops 口子）**：核心 op = `open | close | describe | list | get | set | search | delete`（只读的 `list/get/search/describe` 与写入的 `set/delete` 分类固定）。插件**可以**声明自定义 op，但必须在 `ops` 里显式给出并映射到核心 op 的**分类**（`read` / `write`），未知 op 一律按 `write`（`side_effect`）处理；`pigo resource <kind> <op>` 只路由已声明的 op；
- `kind` 以 `<plugin>.<kind>` 命名，避免命名冲突；自动生成的 shell 命令为 `pigo resource <kind> <op> ...`（通用入口），特定 kind 可再提供薄封装；
- 扩展能力的**权限由 ops 推导**为 `Permission`（`<plugin>.<kind>:*:<op>`），不做"插件自报 read-only 即信任"（插件仍继承 OS 用户权限——进程隔离不是权限隔离，需诚实声明）；
- **一致性测试套件**：提供一个共享的 `plugin` 协议测试包（Go 库 + 示例），插件作者跑一遍即可验证 envelope/错误分类/取消/版本协商（评审指出：光有形状约束不防语义碎片）。

### 7.3 与 MCP 资源模型的关系（评审要求显式论证）

`internal/mcp/resources.go` 把 MCP `resources/list|read` 包装成 `mcp_*` 工具，这些工具是 `internal/mcp` 包内的具体类型，**没有实现 `Safety()`**，且 `toolsafety.ToolSafetyOf` 只信任 `agenttool`/`runtime` 包内的类型（`internal/toolsafety/safety.go:31-46`）→ 按 fail-closed 被当 `side_effect`。**评审指出"`mcp_*` 工具改为 `read_only` 分类（经 `Safety()` 声明）"在现有 fail-closed 规则下不可行**（除非放宽包白名单）。v0.3 修正：

- **承认重叠**：stdio JSON-RPC + 握手 + JSON Schema + open/call/close 与 MCP resources 相似；
- **不复用 MCP 作为内核资源协议的三个理由**：(a) MCP 没有 `namespace` 作用域与内核级 policy 挂载；(b) MCP 的句柄生命周期由 server 控制，内核无法引用计数与审计；(c) 内核需要把同一资源暴露给 shell/tool/wire 三条入口，需要统一的 Permission 串与 `Origin` 语义。
- **映射而非重复**：MCP server 声明的 resources 作为**内核的一个 Kind 适配器**注册（`kind = "mcp.<server>"`，ops = `list`/`read`），经内核 `Authorizer` 获得权限（`read` 分类由 Kind 的 op 声明给出，**不**依赖 `toolsafety` 的白名单）；shell 侧由 `pigo resource mcp.<server> list|read` 暴露；
- **`mcp_*` 工具的分类**：**保持 fail-closed 为 `side_effect`**（不改 `toolsafety` 白名单），除非 A3 的 spec 显式在 `toolsafety` 里为 `internal/mcp` 增加受信包并补测试（这是独立决策，不在本白皮书强制）。`mcp_*` 工具与 Kind 适配器可并存到 A11 收尾（届时评估是否让 `mcp_*` 工具改走内核 Kind）。
- **保留** MCP 的 prompts 与 tools 路径不变。

### 7.4 语言约束

- Go：内核、内置资源、宿主、shell 解释器；
- 扩展：独立二进制（推荐 Go）或 shell 脚本；
- 不引入 JS 引擎（moejs/yaegi/otto）作为扩展运行时；pigorc 的 Bash DSL 已覆盖"配置即脚本"，扩展行为通过进程边界隔离；
- 若需要同进程扩展，优先编译期注册（`init` 注册表），而非嵌入脚本引擎。

---

## 8. 安全模型

### 8.1 边界

| 边界 | 语义 |
|---|---|
| 进程边界 | 扩展是独立进程，崩溃/挂起隔离；**不是权限隔离**（仍继承 OS 用户权限） |
| 资源边界 | 每个资源有 scope；跨作用域访问必须显式解析；解析失败 fail-closed |
| 权限边界 | `(Principal, Namespace, 资源, 操作)` 判定；默认拒绝 |
| 审计边界 | 写入/副作用操作留痕（脱敏 + 保留策略） |

### 8.2 shell 作为攻击面（v0.3 逐条修正 v0.1/v0.2 的漏洞）

**漏洞 1：批准一次 bash 工具即可触达全部内核命令。**
模型发起一次 `bash`（`side_effect`，批准一次）后，可在 shell 里 `session create`、`mail send`、`group run`、`program add`。v0.1 只保护"直接调扩展"的路径，没覆盖"经 bash 工具进入 shell 再调内核命令"。
**修复**：
- `kernelshell` 的每个子命令在**执行时**（不是批准 bash 时）向注入的 `Policy` 请求授权；授权单位是该子命令声明的 `Operation`（结构化）；
- bash 工具的一次批准覆盖的只是"运行 shell 命令"这一事实，内核命令的 `side_effect` 仍需按操作判定；**内核 op 默认不继承 `sessionTrusted`**（必须显式配置 `inherit-session-trust` 才继承）；`denySideEffects` 会话内内核写操作同样被拒；
- 一次批准（`always` 粒度）的缓存键 = `(session, principal, namespace, kind, id, op)`，`ClearSessionGrants` 清空；mid-command 的 `Ask` 复用 `agenthost` 的 `permission.request` 反向请求通道（无 approver 则直接拒绝）；拒绝时该子命令退出码 1，脚本继续/终止遵循 `set -e`；后台任务启动时快照 `Actor`/`Principal`/`Namespace`，撤权通过 `kill <cmd-id>` 显式生效；
- 远程场景：`--http-invoke-allow` 的第一 token 白名单与 `shell` capability 的 AND 门继续保留，且不得把"白名单命中 `/sh`"当作"允许其中的所有内核命令"；
- 缺考量的现状：`agenttool/bash_tool.go:241/415-427` 与 `agenthost/commands_shell.go:53-57` 都从 `context.Background()` 派生、`sessionshell.Invocation` 无 `Actor`——A6 之前必须先补 `RunOptions.Actor` 与调用链透传（A3 的 spec 认领）。

**漏洞 2：用户函数 shadow 内核命令可绕权限与审计。**
`extension.go` 注释明确函数先于扩展解析；pigorc 可以定义 `ps()`/`session()` 伪造视图；`Runner.call` 先查 `Funcs`（`runner.go:1745`）再 `execHandler`（`runner.go:1782`）；alias 在字段展开时已重写命令名（`runner.go:683`）。
**修复（机制见 §4.9，v0.3 撤回 v0.2 的"注册即不可 shadow"论证）**：
- **主机制：`interp.CallHandler` 前置重写**。`CallHandler` 在所有函数/内建查找之前运行（`runner.go:1732-1740`），且覆盖 `eval` 产生的命令（`eval` 走 `scriptStmts` 不经过 `parseProgram`）；`pigo` 被重写为保留名 `__pigo_kernel__`，则即使 `pigorc` 或 `eval` 定义了 `pigo()`，也永远不触发；
- **`command` 内建路径**：`command`（`builtin.go:695-717`）绕过 `call()` 直接 `r.exec`，因此内核扩展以字面名 `pigo` + 内部名 `__pigo_kernel__` **双名注册**，`command pigo` 命名字面扩展；`command -p` 不涵盖；
- **AST 守卫（纵深）**：`parseProgram` 拒绝保留名的 `funcdef`/`alias`/`unset`，明确报错；`syntax.ValidName` 不受限（两个名字都合法），按黑名单拦；`eval` 内的定义靠第 1 层重写无害化；
- `help`/审计标注命令来源（user function / kernel / coreutils / external）；测试覆盖上述全部场景。

**漏洞 3：跨 namespace 文件读取（视图隔离是纸面的）。**
turtle coreutils 走 `fsx.SystemFS`，interp 的 `Open/ReadDir/Stat/Access` 是另一条路径，外部进程直接打真实 FS。仅做内核 `fs-view` 资源，无法阻止 `cat ../other-ns/memory/*.db`、`<` 重定向、`grep`。
**修复（v0.3 给出可行性结论与代价，修正 v0.2 "替换 shcoreutils FS"的不实描述）**：
- **interp 路径（可行，干净注入点）**：`interp.OpenHandler`、`ReadDirHandler`/`ReadDirHandler2`、`StatHandler`、`AccessHandler`、`ProcSubstHandler` 都是 `interp.RunnerOption`（`mvdan.cc/sh/v3/interp/api.go:738-...`、`handler.go:32-73`），当前 `sessionshell/shell.go:200-208` 一个都没设置。注入校验路径回调即可覆盖重定向、通配、stat、access、进程替换。代价低。
- **coreutils 路径（需自建中间件，上游无注入点）**：`shcoreutils@v0.2.2` 的 `New(opts...)` 只有 `WithPriority`（`shcoreutils/coreutils.go:268-288`）；`commandBuilders` 未导出（`:123`）；`newRuntime` 硬编码 `turtle.SystemRuntime(dir)` → `fsx.SystemFS("")`（`:339-340`）。**无法通过现有 Option 注入 FS**。可选方案：(a) 自建 coreutils 中间件——import 上游 98 个 `programs/*` 包的 `New(*coreutils.Runtime)` 与一个自定 `fsx.FS` 包装器（`coreutils.Runtime.FS` 是公开字段，`coreutils.go:36-50`），重建程序表；(b) 向上游提 `WithFS(fsx.FS)` / `WithRuntime(func(...) *Runtime)` 并等发布；(c) 在 `shcoreutils` 之前加一层"路径参数预检中间件"——脆弱（只能看 argv，覆盖不了程序内部展开与符号链接），**不推荐作为唯一防线**。推荐 (a)，代价是程序表需跟随上游维护（98 个包），或先做 (b) 的 patch。
- **外部进程（不在进程内拦截范围）**：`execMiddleware`（`sessionshell/exec.go:23-56`）最终 `exec.CommandContext`，以 OS 用户权限运行。诚实声明："路径隔离对 interp 与 coreutils 生效；外部程序仍以 OS 用户权限运行，除非用 OS 级沙箱"；`execMiddleware` 可约束 `Dir` 与 `Env`；**"默认禁止命名空间内运行未声明外部程序"需要可执行的白名单机制**：`Namespace.AllowedExec []string`（glob），由 `execMiddleware` 在 `LookPathDir` 之后、`cmd.Start` 之前校验，未列出的返回退出码 126；白名单为空 = 不允许外部程序（A5 起生效，默认值在 A5 spec 定）；
- **威胁模型第一条**：**若只做内核资源隔离而不做双路径强制，"命名空间视图是权限上限"不成立**；A3 必须完成 interp 路径 + coreutils 至少方案 (b) 的 patch 或 (a) 的最小实现（覆盖 `cat/ls/grep/find/cp/mv/rm` 等读路径重点命令），否则 A3 验收降级为"interp 路径已强制、coreutils 未强制"，并在文档标注。

**漏洞 4：mail 是提示注入通道。**
任意 agent/插件可向任意 mailbox 投递，并以 `UserMessage` 注入下一轮。
**修复**：发件方校验 + `Origin` 必填 + 同 namespace/同 Principal 限制 + `denySideEffects` 下禁止投递；**模型层围栏**（§4.6）：注入内容带系统前缀标记来源，`Origin` 持久化，UI/hook 按 `Origin` 区分；来源不明的投递直接拒绝。

**漏洞 5：递归派生无默认配额。**
`PIGO_MAX_SUBAGENTS` 只管 `task` 工具；shell `session create`/`group run` 走 hostmanager 不受约束。
**修复**：内核级 `Spawn` 准入（全局默认 + namespace 配额 + 派生深度上限 + token 预算），超限返回错误；默认值必须存在（不允许"未配置 = 无限"）。

**漏洞 6：分类粒度过粗。**
v0.2 误称扩展有 `Class()`；今天 `sessionshell.Extension` 只有 `Name`/`Run`，shell 扩展**没有**分类，工具分类靠 `Safety()` + `toolsafety.ToolSafetyOf`（只信任 `agenttool`/`runtime` 包，且 `mcp` 的类型一律 fail-closed）。
**修复**：`kernelshell` 的每个子命令声明 `Operation`（读/写/副作用），**未声明默认 `side_effect`**；`pigo help`/`resource describe` 输出该声明；`toolsafety` 的白名单不放宽（`mcp_*` 仍 fail-closed，§7.3）。

**漏洞 7（v0.3 新增，回应评审）：kernel op 默认继承信任与批准通道缺失。**
若不设默认值，`/trust` 或一次 bash 批准后所有内核 op 全开；若 `Policy` 只能返回 error，命令内无法发起批准。
**修复**：`Authorizer.Authorize` 返回 `Allow|Deny|Ask`（§4.10）；`Ask` 走 `permission.request`；**内核 op 默认不继承 `sessionTrusted`**（显式配置）；`denySideEffects` 下所有内核写 op 拒绝。

### 8.3 沙箱现状（诚实声明）

今天 `sandbox status` 自述"不做路径限制"（`internal/cli/config/shell_extensions.go`）。本白皮书不承诺 OS 级沙箱；§8.2 修复 3 的 interp 路径是干净可用的一半，coreutils 路径需自建中间件或上游 `WithFS`（代价见上），真正的进程级隔离（chroot/namespace/seccomp/容器）留给独立设计。远程 shell 必须保持整段 `/sh` 的三重 AND 门与 `denySideEffects`。

---

## 9. 与现有 pigo 的映射与迁移路径

v0.1 的排序问题在 v0.2 重排；第二轮评审又指出 v0.2 的 A2/A3/A6/A10/A12 仍有依赖与验收问题（A2 自称"5 个 Kind"实为 4 个、A2 验收含 A3/A7 内容、A3 的 namespace 维度在 A5 才有、A6 的绝对入口/actor/wire DTO 前置不齐、A10 标"独立"但依赖 A4、A12 打包过大、A0/A1 本质冲突）。v0.3 重排如下：**wire 管理面拆出 A6b 前置，A12 拆为 A12a/A12b，A2 缩到单 Kind 单反查的最小纵切，A10 依赖 A4**。每个阶段附**可达成**的验收标准。

| 阶段 | 内容 | 依赖 | 验收标准 | 对现有接口影响 |
|---|---|---|---|---|
| **A0 配置生效统一** | 把 `publishLayers` + `SetOnChange` + 细粒度重建从 `cmd/pigo` 迁入 `run`/`kernel`；host 模式也生效；**配置视图按作用域实例化**（per-session 视图的语义：`agent add`/`mcp add` 写入 store 后作用于该 store 所属作用域，默认本会话；跨会话/命名空间传播在 A5 定义） | — | host 模式下 `agent add`/`mcp add` 实时生效并有测试；`config.SetCurrentPigorc` 等 6 个进程级单例不再作为唯一来源（改为按作用域实例） | 无 |
| **A1 拆逆向依赖** | 切断 `agenthost` 对 `cli/run`、`cli/headless`、`cli/ui`、`cli/status`、`cli/perfcmd`、`cli/memstatus` 的依赖；`hostmanager → cli/run`；加 import guard 测试 | 与 A0 有代码重叠（都改 `cli/run`/`cmd/pigo`），**串行**：A0 先、A1 后 | `go list` 断言无上述边；现有测试全绿 | `agenthost.Host` 不变 |
| **A2 资源权威最小切片（单 Kind、单反查）** | `internal/kernelapi` + `internal/kernel` 最小集：**只注册 `memory`（scope=host）一个现成 Kind**；把 `assemble.go:113` 的 `run.MemoryStoreFromTools` 反查改为从 Registry 解析；**进程内**验证（两 Session 共享 Registry，重启后 memory 句柄可重新解析，无跨进程） | A0, A1 | `MemoryStoreFromTools` 反查被移除并有测试；`go list` 无环；纵向场景进程内通过 | 新增 `Kernel` 访问器；Host 不变 |
| **A3 权限前置（Principal + 结构化 Permission + FK）** | `Principal` 一等化；`Permission` 结构（含 `Namespace` 字段，默认 `default`）与 canonical 串（`\|` 分隔 + `\` 转义）；`Authorizer` 接入 `Registry.Open`（带 Actor/Op）；`Decision=Allow\|Deny\|Ask`；审计（脱敏 + 保留）；**`fs-view` 强制**：interp 路径全量（`OpenHandler/ReadDirHandler/StatHandler/AccessHandler`）+ coreutils 路径（最小中间件或上游 `WithFS` patch，覆盖 `cat/ls/grep/find/cp/mv/rm`）；**不**做 `mcp_*` 分类修正（§7.3）；**不**依赖多 namespace 变量（A5 才引入，字段已就位） | A2 | 跨作用域 `Open` 被拒（用 `default` + 模拟第二个 scope 测试）；shell 无法越过 `fs-view`（interp 必测，coreutils 按选定方案测）；审计可查；`Permission` canonical 串单测含 MCP URI 转义 | 新增鉴权字段；wire 兼容 |
| **A4 统一进程表（Session 为投影）** | `SessionSource` 接口（`hostmanager` 实现）；`ProcessTable` 的 Run/Command 行为内核自有；`ps`/`inspect`/`kill`/`wait`/`attach`；`session ls` 走进程表；子 agent = 子 Session | A2, A3 | `ps` 跨会话可见且**无本地副本**（改 hostmanager 状态后 `ps` 立刻反映）；信号语义测试（session→manager.Close，run→Cancel，command→shell kill）；**不**有"两张表一致"断言 | 新增内核命令 |
| **A5 Namespace 与配额** | Namespace 视图解析 + 配额（含默认 Spawn 准入、深度、token）+ `namespace` 命令 + `Namespace.AllowedExec`；`memory` Kind 迁到 namespace（§6.4 的迁移） | A3, A4 | 两个 namespace 隔离测试；递归派生被拒；配额计量准确；memory 迁移测试 | `session.create.namespace`（可选，默认 default） |
| **A6a sessionshell 最小改动** | `Documented`、`SetExtensionPolicy`、`Options.CallRewrite`（`interp.CallHandler` 注入）、`Options.ReservedFuncNames`（`parseProgram` AST 守卫）、`RunOptions.Actor`、FS hooks（A3 已有）；**`command` 双名注册** | A3 | shadow 场景测试通过（§4.9 的 4 条）；`Actor` 经 ctx 透传（`bash_tool.go:241/415` 与 `commands_shell.go:53` 从 `context.Background()` 改为透传） | `sessionshell` 新增可选接口/选项，向后兼容 |
| **A6b wire 管理面（先于 shell）** | 独立 stdlib-only wire 包：namespace/group/program/resource 的 DTO 与方法；`hostapi` 版本协商扩展（当前 `CheckProtocolVersion` 只收 v2）；capability gated | A4 | 版本协商测试（v2 + 新 capability）；DTO 与 shell 命令的双向投影测试框架就绪 | wire 新增方法（capability） |
| **A6c Shell ABI** | `kernelshell`：`pigo` 命令树、`help`/`which`/`--json`、`pigo call` 与工具封装；用户侧入口（REPL/TUI 面板、`pigo shell` 本地）；完整性双向投影测试（工具↔shell↔wire，wire 来自 A6b） | A3, A4, A6a, A6b | 完整性测试通过；shadow 场景测试；所有内置工具有 shell 等价 | 新命令；扩展接口兼容 |
| **A7 IPC 与 Program** | `UserMessageOrigin` 扩展 + `QueuedPrompt` 带 origin（修 `session.go:431`）；`mailbox` 资源 + mail 命令 + 模型层围栏；持久化 `Program`（cron/once）+ `ProgramManager` + `ProgramRun` 历史 | A4, A5 | 跨会话 mail 投递与注入测试（Origin 可区分、围栏存在）；cron 重启恢复；`ProgramRun` 可见 | `session.prompt` 可选 origin（wire 兼容） |
| **A8 Group** | `Group` 内核对象 + 成员生命周期 + broadcast（`mailbox:group:<gid>`）+ coordinator 聚合；`task` 工具改为派发子 Session | A4, A7 | 组成员可见/可取消/可广播；聚合语义测试；配额约束 | 新命令；`task` 保留 |
| **A9 扩展资源协议** | `internal/plugin` 加 `protocolVersion`（`{2}`，缺省 v1，拒绝不在集合内的版本）+ `resources` 块；`resources/open`、`resources/call`、`resources/close`、`resources/describe`、`resources/cancel`；封闭核心 op 集 + 自定义 op 映射；MCP resources Kind 适配器；shell 脚本扩展协议；一致性测试套件 | A2, A3 | 知识系统示例插件端到端；版本协商测试（旧插件 v1 仍工作、错误版本被拒）；崩溃恢复测试 | 插件协议扩展（向后兼容） |
| **A10 指令模型** | `internal/instruction` 叶子包（`Instruction` 值对象、`Sink`）；`runtime.runLoop` 产生指令并调用 `Sink`；`agenthost` 环形缓冲（每 Run 512，丢最旧 + `dropped` 计数）；映射到既有 `AgentEvent`（不改 `AgentEvent`）；仅**可观察/可插桩/边界中断** | A4（`ps`/`inspect` 读取） | 指令事件与现有事件等价投影；`perf`/`ps`/`inspect` 可读；队列满不阻塞（测试）；中断等价 Cancel | 对外事件面不变 |
| **A11 抽象资源对象收尾** | 把 `memory`、`schedule`（已被 Program 取代）、`issue`/`project`（留给扩展）对象化收尾；`knowledge` 示例；shell 可枚举 schema；评估 `mcp_*` 工具是否改走内核 Kind | A2, A6c, A9 | `resource describe` 输出 schema；`memory` 不再藏在工具里 | 新命令 |
| **A12a 交互式 shell 会话（本地）** | `sessionshell` stdin/流式输出；长驻 shell 槽；本地 REPL/TUI 面板可用；`RunOptions.Actor` 已有 | A6a, A6c | 本地 `pigo shell` 端到端；输出流不丢、可背压；shell 状态跨命令持久 | 本地新命令 |
| **A12b 远程交互式 shell + shell.session 协议** | 独立双向流通道（**不复用 SSE 事件帧**；socket 帧流；HTTP 下专用 event 通道 + 丢帧断连重连）；`session.shellStart/shellInput/shellEnd` + `shell.output`，capability `shell.session`，**协议 bump** | A12a, A6b | 远程 `pigo shell` 端到端；版本协商测试；断线重连不丢不重 | **协议 bump**（capability gated） |

**兼容性约束**：

- `agenthost.Host` 的 40+ 方法**保持**（会话对象投影）；内核在它下面/旁边新增，不替换。但 A1 的实测会显示 `agenthost` 反查 `spec.Tools` 的耦合点不止 `assemble.go`（`assemble.go:111-116` 六处 + `assemble.go:368`、`reload.go:124/138/241`，共十处），迁移是**逐处替换**，不是一次改完。
- `hostapi` v2 冻结的方法与事件不删不改；kernel 管理面放独立 wire 包（只依赖 stdlib），`hostapi` 保持 stdlib-only；新增方法以 capability + 版本协商加入（`CheckProtocolVersion` 当前只接受 v2，A6b 扩展）。
- `agentcore.AgentEvent` 不因指令化而改。
- `sessionshell.Extension` 不破坏现有 4 个扩展；新元数据用可选接口 + 注入式策略；`Policy` 只作用于声明了 `Operation` 的 `kernelshell` 子命令。

**DAG 检查（v0.3）**：
- A0 → A1（串行，因共享文件）→ A2 → A3 → {A4, A6a}；A4 → {A5, A6b, A10}；A3+A4+A6a+A6b → A6c；A5 → A7；A4+A7 → A8；A2+A3 → A9；A2+A6c+A9 → A11；A6a+A6c → A12a → A12b（+A6b）。
- 无倒置：A3 用 `default` namespace（字段就位，不依赖 A5）；A6c 的 wire 投影依赖 A6b 已先行；A10 依赖 A4；A12 拆两段。

---

## 10. 风险与开放问题

### 10.1 风险

1. **过度设计**：`Registry`/`ProcessTable`/`Namespace`/`Instruction` 四套抽象同时推进。缓解：A2 是最小纵切（**只注册 1 个 Kind、替换 1 处反查**），不重写执行路径；Namespace/Group 首版收缩（扁平、单 coordinator）。
2. **A1 的回归面**：`SetupEnvIn` 被五条驱动复用，且 `*FromTools` 实际有 **十处**（`assemble.go:111-116` 六处 + `assemble.go:368`、`reload.go:124/138/241`）。缓解：先加 import guard + 适配器，再逐处替换；A0/A1 串行合入。
3. **安全前置被跳过**：若在 A3 前发布 A6c，等于先开门再装锁。缓解：A3 硬性前置于 A6a/A6c（DAG 已体现）；**coreutils FS 强制**是 A3 的硬验收项（或明确降级标注）。
4. **接口膨胀**：shell、toolcall、wire 三方语义漂移。缓解：完整性双向投影测试（含 wire，A6b 先行）作为 A6c 合入门禁。
5. **插件协议碎片**：开放 Kind + 自由 ops 易演化为每插件一套协议。缓解：§7.2 封闭核心 op 集 + `<plugin>.<kind>` 命名 + `protocolVersion` 语义 + 一致性测试套件。
6. **性能**：`Inspect`/审计/进程表查询加锁。缓解：内核状态只用短临界区；Handle 值对象不经内核锁；Instruction 环形缓冲非阻塞。
7. **协议碎片**：交互式 shell 是第二套传输协议。缓解：**不**复用 SSE 订阅帧（语义不匹配已确认），走独立双向流通道并共用 `hostmanager` 的连接生命周期与鉴权；A12b 的 spec 要定义背压与断线重连语义。
8. **Session 权威双写**（v0.3 已拍板但需守住）：`hostmanager` 是唯一权威，内核进程表只读投影；任何"缓存加速"都可能退化为状态副本。缓解：A4 的验收断言"无本地副本"。
9. **coreutils 程序表维护**：自建中间件要 import 上游 98 个 `programs/*` 包。缓解：先提上游 `WithFS`（低成本），并行做最小中间件（覆盖 `cat/ls/grep/find/cp/mv/rm` 等读路径），在 A3 的 spec 里写明取舍。
10. **`Instruction` 观测的背压**：无限记录会拖死执行循环；有界环形缓冲与 `dropped` 计数已定（§4.8），但审计持久化路径需单独评估。

### 10.2 需要拍板的开放问题

| # | 问题 | 选项 | v0.3 倾向 |
|---|---|---|---|
| Q1 | `internal/kernel` 与 `agenthost` 关系 | (a) 独立新包 + `agenthost` 只持有 `kernelapi` 接口；(b) 并入 `agenthost` | (a)，`kernelapi` 独立纯契约；`kernel` 实现由 `cli/run` 装配注入 |
| Q2 | 会话与进程 | 三层对象：Session/Run/Command（已定，§4.4） | 已定；Session 权威在 `hostmanager` |
| Q3 | 权限主体模型 | 结构化 `Permission{Namespace, Rule, Principal, Effect}` + canonical 串（已定，§4.10） | 已定 |
| Q4 | mail 是否打断运行中 agent | (a) steering 注入；(b) 空闲才投；(c) 可配置 | (c)，默认 steering，支持 `--defer`；模型层围栏必选 |
| Q5 | Namespace 是否可嵌套 | 扁平 vs 树 | 扁平（留接口） |
| Q6 | Program 结果交付 | 会话 / 邮箱 / 文件 | 三种都支持（不做回调，避免回调带权限问题）；默认创建者会话 |
| Q7 | 扩展资源权限声明 | Manifest ops 推导 Permission + 封闭核心 op 集（已定，§7.2） | 已定；自定义 op 必须映射 read/write |
| Q8 | `issue`/`project` 归属 | 内核资源种类 vs 扩展 | 扩展优先；内核只提供机制 |
| Q9 | 指令模型是否暴露给扩展 | 扩展只订阅指令事件，不编排指令 | 只读订阅 |
| Q10 | `runtime` 是否依赖 instruction | 依赖 `internal/instruction`（新叶子包）；不依赖 `kernel`/`kernelapi` | 已定，§5.1 |
| Q11 | `pigo` 入口的不可 shadow 机制 | `CallHandler` 前置重写 + `command` 双名注册 + AST 守卫 | 已定，§4.9 |
| Q12 | coreutils FS 强制的落地路径 | (a) 自建中间件（98 个包）；(b) 上游 `WithFS` patch | (b) 优先、(a) 保底；A3 spec 定 |
| Q13 | A0 的 per-session 配置视图语义 | `agent add` 影响本会话 / 本命名空间 / 全 host | 默认本会话；跨会话传播在 A5 定义 |
| Q14 | 交互式 shell 的传输 | 复用 SSE 帧 vs 独立双向流 | 独立双向流（A12b） |

---

## 11. 评审记录与修订对照

### 11.1 评审来源

| 轮次 | 评审者 | 模型 / 提供方 | 结论 | 主要贡献 |
|---|---|---|---|---|
| 第一轮 | 评审 A | Kimi K3.1（kimi-coding / `k3.1-pro`） | CONDITIONAL | 概念身份矩阵、Capability 拆分、依赖图循环、安全 5 条漏洞、P 阶段重排、三个被挑战假设 |
| 第一轮 | 评审 B | GLM-5.3（zai） | 方向对、需收敛 | 五条硬伤、P3/P9 倒置、MCP 关系、持久化缺失 |
| 第一轮 | 评审 C | DeepSeek-V4-Pro（deepseek） | 方向有价值但 v0.1 不可实施 | 现状核对（`agenthost → cli/run` 逆向依赖、`Manager.SessionIDs` 存在、全局单例）、kernel↔agenttool/sessionshell 环、bash 工具全开漏洞、双路径 FS、Class 粒度 |
| 第一轮 | 评审 D | MiniMax-M4（minimax） | 未完成 | 上游 429 / 空输出，待重跑 |
| 第二轮 | 评审 A2 | Kimi K3.1（kimi-coding / `k3.1-pro`） | CONDITIONAL | 五条 blocker：shadow 真实机制、Permission namespace 维度/转义、A2 进程内验收与 memory 迁移、Session 权威拍板、FS 双路径可行性 + 默认值 |
| 第二轮 | 评审 B2 | GLM-5.3（zai） | CONDITIONAL | §5.1 自相矛盾、agenttool facade 无家、scheduler/mailbox/shell 归类、MCP `Safety()` 不可行、A2 计数/验收、A12 拆分、A0 per-session 语义、SSE 复用假设需证伪 |
| 第二轮 | 评审 C2 | DeepSeek-V4-Pro（deepseek） | CONDITIONAL | FromTools 实为 9 处（含 reload）、Instruction 放 agentcore 与叶子包冲突、扩展双名/command 路径、`eval` 绕过 AST、A3 抢在 namespace 前、A10 依赖 A4、A12 太大、mail 模型层围栏 |

### 11.2 v0.1 → v0.2 修订对照

| # | v0.1 问题（评审指出） | v0.2 修订 |
|---|---|---|
| 1 | "五个一等公民"却列了 8 个概念；概念边界含糊 | §4 重构为三层（对象/权威/接口），8 个一等公民明确分属；`Mailbox`/`Pipe` 降为资源种类/通道；`Capability` 拆分 |
| 2 | `Resource` 混同类型/实例/句柄/策略；`Kind` 混入 group/issue/project/config | §4.2 拆 `Kind`/`Descriptor`/`Handle`；明确资源是"被动能力"，`Group`/`Program`/`Process` 是内核对象不入 registry；加 `version`/`owner`/`refcount` |
| 3 | `Agent Process` 语义摇摆（session vs run vs subagent vs command） | §4.4 采纳三层对象：Session / Run / Command；"Agent Process"指 Session；子 agent = 子 Session |
| 4 | `Namespace.Views` 与 `Resource.Scope` 双重寻址 | §4.3 规定 Scope 为权威，Namespace 只是默认绑定覆盖；解析顺序显式、fail-closed |
| 5 | 缺 `Principal`/`Grant`/`Lease`/`Audit` 一等概念；Capability 与 `hostapi` 冲突 | §4.10 重写：ProtocolCapability vs Permission 分离；审计脱敏与保留 |
| 6 | `Instruction` 过度承诺 | §4.8 收缩为可观察/可插桩/边界中断；不新建引擎；检查点是独立议题 |
| 7 | 依赖图与现网相反、有环 | §5.1 拆 `kernelapi` + `kernel` + `kernelshell`；列逆向边与 import guard |
| 8 | 迁移顺序倒置 | §9 重排 A0–A12，每阶段加验收标准 |
| 9 | 安全漏洞六条 | §8.2 六条逐项修复；§8.3 诚实声明 |
| 10 | 扩展模型与 MCP 关系未论证 | §7 重写：protocolVersion、标准外壳、三不复用理由 + Kind 适配器 |
| 11 | 缺持久化与重启语义 | §6.1 权威与身份矩阵；§6.2 重启/墓碑表；§6.3 共享策略 |
| 12 | 用户诉求 1 的"资源分组"未答；用户侧入口排太晚 | §4.3 Namespace 兼作资源分组；A6c/A12 明确用户侧入口 |
| 13 | "session ls 没有依赖路径"过强 | §1.4 改为：`Manager.SessionIDs()` 可枚举 id，但无状态/父子/IO |
| 14 | `Registry.Open` 无授权参数 | §5.2 `Open(ctx, actor, ref, op)` 内嵌授权 |

### 11.3 v0.2 → v0.3 修订对照（第二轮评审）

| # | v0.2 问题（第二轮指出） | v0.3 修订 |
|---|---|---|
| 1 | 声称"`pigo` 以扩展名注册故不可 shadow"，与 `runner.go:1741-1782` 矛盾；`eval` 绕过 `parseProgram`；`command` 内建绕过 `call()` | §4.9 给三层机制：`CallHandler` 前置重写（覆盖 `eval`）→ `command` 路径双名注册 → `parseProgram` AST 守卫（纵深）；§8.2 漏洞 2 同步更新 |
| 2 | 双路径 FS 不可行描述（"替换 shcoreutils FS"不存在）；`preferSystem` 让路 | §8.2 漏洞 3 给出可行性结论：interp handlers 干净注入；`shcoreutils@v0.2.2` 无 FS Option（`commandBuilders` 未导出，`newRuntime` 硬编码 `SystemFS`），列出 (a) 自建中间件 / (b) 上游 `WithFS` / (c) argv 预检（不推荐），A3 验收含降级标注规则 |
| 3 | Session 双权威（Kernel 进程表 vs hostmanager session map/lease/idle TTL） | §6.1 拍板：`hostmanager` 唯一权威；`SessionSource` 只读投影；A4 验收改为"无副本投影即真相"；`SessionFactory` 事务顺序写进 §5.1 |
| 4 | `Permission` 串缺 namespace 槽位、无转义、与"策略交集"关系不清 | §4.10 结构化 `Permission{Namespace, Rule, Principal, Effect}` + canonical 串 `\|` 分隔 + `\` 转义（覆盖 MCP URI）；判定器合并为 deny-overrides + absence 走交互路径 |
| 5 | §5.1 自相矛盾（`agenthost → kernel (impl)`）；agenttool facade 无家；scheduler/mailbox/shell 归类混乱 | §5.1 改为 `agenthost` 只 import `kernelapi`；明确 agenttool 不调内核；`scheduler` 移出 Kind 表，Group 是内核对象，shell 不是 Kind |
| 6 | `Instruction` 放 `agentcore` 与叶子包冲突；缺 Sink/背压/RunID；仍列为一等公民但权威矩阵无它 | §4.8 改用独立叶子包 `internal/instruction`；有界环形缓冲（512）+ 丢弃计数 + `RunID/Seq` 由 `agenthost` 补齐；明确它是观测数据（不在 8 个一等公民中） |
| 7 | A2 称"5 个 Kind"实为 4 个；验收含 A3/A7 内容与跨进程 shell；A3 依赖 A5 的 namespace；A6 缺 actor/入口/wire DTO 前置；A10 依赖 A4；A12 打包过大；A0/A1 冲突 | §9 重排：A2 缩到**单 Kind 单反查**（memory，进程内）；A3 用默认 namespace；A6 拆 A6a/A6b/A6c；A10 依赖 A4；A12 拆 A12a/A12b；A0/A1 串行；DAG 检查列在 §9 末尾 |
| 8 | `*FromTools` 实际 9–10 处 | §1.2/§9/§10 改为 10 处（`assemble.go:111-116` 六处 + `368`、`reload.go:124/138/241`） |
| 9 | 误称扩展有 `Class()`；`mcp_*` 改 `read_only` 在 fail-closed 下不可行 | §4.9 注明现状无分类；§8.2 漏洞 6 更正；§7.3 `mcp_*` 保持 fail-closed，Kind 适配器走自己的 op 分类 |
| 10 | 扩展 `protocolVersion` 无语义、ops 开放、缺一致性测试；shell 脚本"信任等级"不等于隔离 | §7.1 `{2}` 版本集合、缺省 v1、`unsupported_protocol_version`；§7.2 封闭核心 op 集 + 自定义 op 映射 read/write + 一致性测试套件；§7.1 表注明 shell 脚本无隔离能力 |
| 11 | bash 一次批准与 per-op 如何共存未写清；缺 mid-command 批准通道；`sessionTrusted` 默认继承风险 | §4.10/§8.2 漏洞 1/7：`Authorizer` 返回 `Allow\|Deny\|Ask`、`Ask` 走 `permission.request`；缓存键含五元组；内核 op 默认不继承 `sessionTrusted`；`denySideEffects` 约束；后台任务身份快照 |
| 12 | mail 只有显示层围栏，防不住同 ns 的 `UserMessage` 注入 | §4.6 模型层围栏（系统前缀 + `Origin` 持久化 + 来源不明拒绝）；§8.2 漏洞 4 同步 |
| 13 | `Namespace` 缺 `AllowedExec` 白名单机制；memory namespace 迁移未提 | §8.2 `AllowedExec` 由 `execMiddleware` 在 `LookPathDir` 后校验；§6.4 memory 迁移方案（A2 host 级，A5 重键） |
| 14 | A0 per-session 视图语义自相矛盾；A12 复用 SSE 假设未证伪 | §9 A0 明确默认本会话；§4.9.1/A12b 独立双向流通道，不复用 SSE 订阅帧；Q13/Q14 收入 §10.2 |

---

## 12. 被挑战的假设与我们的立场（回应第二轮评审）

第二轮三家评审指出 v0.2 的五个"最该被挑战的假设"，v0.3 的回应：

**假设 A（评审 A2/GLM/DS）：“`pigo` 是绝对入口、不可被 shadow。”**
- 立场：**接受挑战，撤回"注册即不可 shadow"的错误论证**。改为 `CallHandler` 前置重写（`runner.go:1732-1740`，先于 `Funcs` 查找，覆盖 `eval`）+ `command` 路径双名注册（`builtin.go:695-717` 绕过 `call()`）+ `parseProgram` AST 守卫（纵深）。`eval` 里的 `pigo()` 定义仍不能劫持入口（重写在查找之前），但 AST 守卫不覆盖 `eval`，文档与测试都明说这一点（§4.9 第 1、3 层）。

**假设 B（评审三家）：“内核进程表成为 Session 唯一 owner，而 Host/lease 不变。”**
- 立场：**放弃"进程表是唯一 owner"，接受 `hostmanager` 为 Session 唯一权威**。内核进程表经 `SessionSource` 只读投影（无副本、无写权限）；A4 验收改为"投影即真相"。这解决了"两表一致 = 更精致的状态副本"的批评，同时 `agenthost.Host` 保持作为会话对象的接口不变（§4.4、§6.1、§9 A4）。

**假设 C（评审三家）：“A2 是最小纵向切片，Host 不变即可迁移。”**
- 立场：**收紧 A2**：只注册 `memory` 一个 Kind、替换 `assemble.go:113` 一处反查、进程内验证；`*FromTools` 实际十处，迁移是逐处替换；A3 的验收含 coreutils FS 强制的取舍与降级标注。Host 接口保持，但承认资源所有权迁移会动 `spec.Tools` 的耦合面（§5.1、§9）。

**假设 D（评审 B2/DS）：“A12 复用 hostmanager 订阅/背压/回放承载交互 shell。”**
- 立场：**证伪，不复用 SSE 订阅帧**（`seq`/`resume`/丢帧语义与终端字节流不匹配）；交互 shell 走独立双向流通道，A12 拆为 A12a（本地）与 A12b（远程 + `shell.session` 协议 bump）（§4.9.1、§9、§10.1 风险 7）。

**假设 E（评审 DS）：“Instruction 仍可为一等公民或放 agentcore。”**
- 立场：**降级为观测数据**（不在 8 个一等公民中，无 owner/ID/生命周期），放独立叶子包 `internal/instruction`；有界环形缓冲 + 丢弃计数保证不阻塞循环（§4.8）。

**关于"是否激进收敛 vs 保持宏大"**：v0.3 采纳 A0→A1→A2→A3 作为第一波（A0/A1 串行，A2 单 Kind 单反查，A3 权限前置含 FS 强制的取舍）；A4/A6a/A6b 并行；A6c（Shell ABI）在 A3/A4/A6a/A6b 之后；A12 拆两段。Namespace/Group/Program/Instruction/交互 shell 在 A5 以后展开。

---

## 13. 术语表

| 术语 | 定义 |
|---|---|
| **Agent OS** | 本文整体架构：agenthost 作为 agent 的资源内核（所有权与策略权威）+ shell 作为完整接口（能力覆盖意义上的完整） |
| **Kernel** | 资源所有权、命名空间解析、进程表（Session 行来自 `SessionSource` 投影）、调度、授权与审计的权威；**不**承诺管住外部进程执行，**不**拥有 Session 身份 |
| **kernelapi** | 内核的纯契约包（只依赖 `agentcore` + 标准库）；含 `SessionSource` |
| **instruction** | 独立的叶子包（只依赖标准库）：`Instruction` 值对象、`Sink` 接口；`runtime` 产生、`agenthost` 环形缓冲持有 |
| **Resource** | 内核管理的被动能力对象；分 Kind / Descriptor / Handle；有 owner、version、refcount、policy |
| **Kind / Scope** | 资源种类（封闭核心 op 集 + 扩展名 `<plugin>.<kind>`）/ 作用域（`host`、`namespace:<id>`、`session:<id>`） |
| **Namespace** | 资源默认绑定 + 环境 overlay + 配额 + 策略交集 + `AllowedExec` 白名单；与 Principal/Lease 正交 |
| **Agent Process** | Session：持久身份（`SessionID`，权威在 `hostmanager`）；执行实例是 Run，外部命令是 Command |
| **Agent Group（swarm）** | 一组有独立身份的 Session + 命名空间 + 广播（`mailbox:group:<gid>`）+ 聚合策略；内核对象 |
| **Program** | 被调度的静态描述（Trigger/Target/Output/Policy/actor）+ 每次触发的 `ProgramRun`；由 `ProgramManager` 持有（不是 Kind） |
| **Instruction** | 观测数据（非内核对象）：由 `runtime` 产生、`agenthost` 有界环形缓冲持有；只承诺观测/插桩/边界中断 |
| **Shell ABI** | Bash 语法命令（出向）+ 事件/反向请求（入向）的混合接口；内核命令经 `CallHandler` 前置重写为 `__pigo_kernel__`，`command` 路径双名注册，AST 守卫兜底 |
| **Extension / Plugin** | 独立进程（stdio JSON-RPC 2.0，`protocolVersion` ∈ `{2}`，缺省 v1）或 shell 脚本（无隔离能力）；可注册工具、命令、资源种类 |
| **Mail / Pipe** | 异步定向消息（邮箱，落盘，带 Origin + 模型层围栏）/ 同步字节流（stdin/stdout 连接） |
| **Principal** | 主体：user / agent / plugin / scheduler / system |
| **ProtocolCapability** | `hostapi` 的连接能力（`invoke`、`shell`、`history.page` 等） |
| **Permission** | 结构化规则 `{Namespace, Rule, Principal, Effect}`，canonical 串 `<principal>\|<namespace>\|<kind>:<id>:<op>`（`\|`、`\:`、`\\` 转义），与 ProtocolCapability 是 AND 关系 |
| **SessionSource** | `hostmanager` 对内核暴露的只读会话投影接口（`Sessions`/`Session`/`Close`） |
| **Audit** | 资源操作结构记录（脱敏、保留策略、追加写） |
| **Authority matrix** | §6.1 的对象—owner—持久化—回收表 |

---

## 14. 参考实现锚点

| 概念 | 今天最接近的代码 |
|---|---|
| 资源装配 | `internal/cli/run/run.go` `SetupEnvIn` |
| 资源反查（10 处） | `internal/agenthost/assemble.go:111-116`（六处）、`assemble.go:368`、`reload.go:124/138/241` |
| 逆向依赖证据 | `go list -f '{{join .Imports "\n"}}' ./internal/agenthost` |
| 会话内核 | `internal/agenthost/host.go` |
| 多会话控制面 / Session 权威 | `internal/hostmanager/manager.go`（`sessions`、`SessionIDs` 301 行、sweep 826-829）、`session.go`（`OwnerLease`/`becomeOwnerless`）、`ops.go`（`claimOwner`）、`ids.go:166-203`（`sessionConfig`） |
| 会话 shell | `internal/sessionshell/shell.go`（`parseProgram` 582、`interp.New` 200-208）、`extension.go`（函数与内建先于扩展，即函数可 shadow 扩展）、`exec.go:23-56`（`execMiddleware`） |
| CallHandler / 内建路径 | `mvdan.cc/sh/v3@v3.15.0/interp/runner.go:1732-1740`（callHandler）、`1741-1782`（Funcs→builtin→exec）、`683`（alias 展开）、`builtin.go:586-597`（eval）、`695-717`（command）、`1065-1105`（alias） |
| interp FS handlers | `mvdan.cc/sh/v3@v3.15.0/interp/api.go:738-...`（CallHandler 等选项）、`handler.go:32-73`（Access/Open/ReadDir/Stat/ProcSubst） |
| coreutils FS | `charm.land/turtle/shcoreutils@v0.2.2/coreutils.go:123`（`commandBuilders` 未导出）、`268-288`（仅 `WithPriority`）、`339-340`（`SystemRuntime`→`SystemFS`）；`charm.land/turtle/coreutils@v0.3.0/coreutils.go:36-50`（`Runtime.FS` 公开字段）、98 个 `programs/*` 的 `New(*coreutils.Runtime)` |
| 内核命令雏形 | `internal/cli/config/shell_extensions.go`（`vfs`/`sandbox`/`agent`） |
| DSL 与实时配置 | `internal/cli/config/session_config.go`、`cmd/pigo/config_layers.go:94` |
| 进程级配置单例 | `internal/cli/config/pigorc.go:1256-1323` |
| 工具执行与权限门 | `internal/agenttool/tool_executor.go`、`internal/agenthost/permission.go:96`（`authorizeToolCall`） |
| 安全分类基线 | `internal/toolsafety/safety.go:31-46`（只信任 agenttool/runtime 包） |
| 子 agent | `internal/runtime/subagent.go`、`subagent_jobs.go` |
| 调度雏形 | `internal/agenttool/schedule_tool.go` |
| 插件协议 | `internal/plugin/manifest.go`（`Manifest`，无 `protocolVersion`） |
| MCP resources | `internal/mcp/resources.go`（`mcp__<server>__read_resource` 等，无 `Safety()`） |
| 指令雏形 | `internal/runtime/loop.go`、`internal/agentcore/event.go`（`AgentEvent` 封闭接口） |
| 线协议 v2 | `internal/hostapi/method.go`、`capabilities.go`（`CheckProtocolVersion` 只收 v2） |
| 会话血缘 | `internal/session/session.go` `SessionHeader.ParentSession` |
| bash 工具 / `/sh` ctx | `internal/agenttool/bash_tool.go:241/415-427`、`internal/agenthost/commands_shell.go:53-57`（均从 `context.Background()` 派生） |
