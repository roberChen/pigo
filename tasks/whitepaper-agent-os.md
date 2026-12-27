# 技术白皮书：Agent OS —— agenthost 的资源内核与 Shell 接口

> **版本**：v1.0（四轮独立评审收敛，定稿）
> **状态**：定稿。评审过程、修订对照与未决事项全部收录在本文 §10–§11，不另附评审纪要。
> **定位**：pigo 的**未来演进方向**（非本轮实现）。定义概念、权威边界、接口与迁移顺序，不排期、不拆 issue。
> **读者**：pigo 维护者、harness 设计者、插件作者。
> **关联文档**：`docs/architecture.md`、`tasks/spec-session-shell.md`、`tasks/spec-host-standard-interface.md`、`tasks/prd-harness-engineering.md`。
> **评审方法**：四轮独立模型评审（Kimi K3.1、GLM-5.3、DeepSeek-V4-Pro；MiniMax-M4 自第三轮起参与，第一轮因上游 429 未完成），每轮意见均对照仓库源码与上游依赖（`mvdan.cc/sh`、`charm.land/turtle`）核实后再修订；第三、四轮对关键断言做了**可执行的探针测试**（§11.4、§11.5）。未参与某轮的模型在 §11.1 如实标注。

---

## 0. 摘要

pigo 今天已具备一个编码 agent 的全部硬件：会话内核（`internal/agenthost`）、多会话控制面（`internal/hostmanager`）、线协议 v2（`internal/hostapi`）、已落地的会话 shell（`internal/sessionshell`：`mvdan/sh` + turtle coreutils + 外部进程 + `Extension` 扩展点）、工具执行与权限门（`internal/agenttool` + `agenthost/permission.go`）、一个可用但孤立的插件协议（`internal/plugin`：stdio JSON-RPC 2.0）以及一个嵌入的 Node 宿主（`internal/pihost`）。

放在"**agenthost 是一个 agent OS：统一封装、管理、调度 OS 资源，并以 Bash 语法的 shell 为完整接口**"这个目标下，有四个结构性缺口（§1 给出代码依据）：

1. **没有资源所有权层**：资源在 `internal/cli/run` 的 `SetupEnvIn` 里就地创建，会话内核只能从工具实例里**反查**（`agenthost` 内 12 处调用点：9 处 `*FromTools` + 3 处 `TodoReminders`；整个仓库 35 处），多会话控制面完全不接触资源。
2. **依赖方向是反的**：`agenthost` 直接 import `internal/cli/run` 及 6 个 `cli/*` 子包（`go list` 可证）；`run.*` 符号在 `agenthost` 的 10 个文件里出现（`run.Env` 13 次、`run.CompactionPlan` 9 次……）。
3. **进程模型是三层的，互不相通**：session、run、sub-agent job、bash 后台任务各有 ID 与所有者；跨会话视角只有 `hostmanager.Manager.SessionIDs()` 一个半成品。
4. **配置生效路径分裂**：DSL 记录进入 `SessionConfig`，订阅者只注册在 `cmd/pigo/config_layers.go:94`；`pigo serve` 下 `agent add`、`mcp add` 写进 store 后不生效。发布目标是 5 个进程级全局单例。

本文提出 **Agent OS** 的架构模型：

- 把 `agenthost` 的宿主层提升为**资源内核（Kernel）**，8 个一等公民分三层：对象层 `Resource`、`Namespace`、`Agent Process`（Session / Run / Command）、`Agent Group`、`Program`；权威层 `Principal`、`Permission`；接口层 `Shell ABI`。`Mailbox`/`Pipe` 是内建资源与通道；`Instruction` 是观测数据；`Scheduler`/`Policy`/`Audit`/`Grant`/`Lease` 是机制。
- **权威矩阵**（§6.1）：每个对象的唯一 owner、ID、持久化与关闭规则。**Session 的权威是"会话注册表"**——本地模式下由内核自持，`pigo serve` 模式下是 `hostmanager`；内核经 `SessionSource` 只读投影，两种模式用同一接口（§4.4）。
- **权限**是结构化的 `Permission{Principal, Namespace, Rule, Effect}`，与协议层的 `ProtocolCapability`（`hostapi` 既有概念）严格区分、AND 关系；判定顺序把 `denySideEffects` 放在最前（§4.10）。
- **Bash 语法的 Shell** 是内核面向 agent 与用户的**完整 ABI**。它的三条硬约束给出**机制级**设计并经探针验证：内核入口的防劫持（§4.9：`CallHandler` 前置重写到一个**不可作为函数名**的 token + 禁用上游 alias 展开并以安全 alias 表在定义时拒绝保留名 + 嵌套 exec 按解析后路径拒绝）、文件系统策略的双路径强制（§8.2 漏洞 3：interp handlers + 自建 coreutils 中间件；上游 `shcoreutils` v0.2.2 无 FS 注入点）、bash 一次批准与 per-op 授权的共存规则（§8.2 漏洞 1）。
- **进程启动面不止一处**（§8.2 漏洞 8）：MCP stdio server、插件、`task mode=process` 子 agent、hooks、compaction trigger 都直接 `exec.Command`。本白皮书把它们全部纳入 `Spawn` 授权，这是"Shell 是完整接口"能否成立的前提。
- **扩展模型**保持独立进程（stdio JSON-RPC 2.0，复用 `internal/plugin`）或 shell 脚本，不引入新脚本运行时；扩展可注册**新资源种类**（含 OS 文件系统上的知识对象），并与 MCP resources 的关系显式论证（§7）。

迁移路径（§9）分四波：**第一波 A0→A1→A2→A3**（配置、拆依赖、单 Kind 资源、权限与 FS 强制），**第二波 A4→A5→A6**（进程表、命名空间与配额、Shell ABI），**第三波 A7→A8→A9→A10**（IPC 与 Program、Group、扩展资源协议、指令观测），**第四波 A11→A12**（资源收尾、交互式 shell）。安全门禁（Spawn 准入、`AllowedExec`）在第二波**先于**任何能派生进程的命令合入。

---

## 1. 背景：现状的结构性事实

这一节只陈述代码里可核验的事实。它们解释了为什么"给 shell 加几条命令"会立刻卡住。

### 1.1 资源在装配函数里就地创建

`internal/cli/run` 的 `SetupEnvIn` 是**资源工厂**：解析 provider、创建会话 shell、组装内置工具、连接 MCP、发现插件、打开记忆库、加载技能、构建系统提示，返回一个扁平 `Env{Tools, MCP, Plugins, Shell, Skills, SysPrompt, …}`。这条路径被 CLI（REPL / TUI / headless）、`pigo serve`（`hostmanager/prod_factory.go:68` 对每个会话再调一次）、`pigo acp` 复用。

### 1.2 资源藏在工具对象里

`agenthost` 的共享协作者靠反查从工具实例上"找回"资源（`internal/agenthost/assemble.go:111-117`）：

```go
h.jobs      = runtime.SubAgentJobsFromTools(h.spec.Tools)
h.schedule  = agenttool.ScheduleFromTools(h.spec.Tools)
h.memstore  = run.MemoryStoreFromTools(h.spec.Tools)
h.shellInst = run.ShellFromTools(h.spec.Tools)
h.bashJobs  = run.BashJobStoreFromTools(h.spec.Tools)
if h.reminders == nil {
	h.reminders = run.TodoReminders(h.spec.Tools)
}
```

`agenthost` 内共 **12 处调用点 = 9 处 `*FromTools` + 3 处 `TodoReminders`**：`assemble.go:111-115` 五处 `*FromTools`、`:117` `TodoReminders`、`:368` `MemoryRootFromTools`；`reload.go:124`、`:138`、`:241` 三处 `*FromTools`、`:182` `TodoReminders`；`session.go:579` `TodoReminders`。整个仓库（含 REPL/headless/goal）共 35 处调用点（29 处 `*FromTools` + 6 处 `TodoReminders`）。资源不是被内核拥有的对象，而是工具实例上挂着的字段：没有类型、ID、作用域、版本、生命周期。

### 1.3 依赖方向是反的

`go list -f '{{join .Imports "\n"}}' ./internal/agenthost` 显示 `agenthost` import `internal/cli`、`cli/headless`、`cli/run`、`cli/ui`、`cli/status`、`cli/perfcmd`、`cli/memstatus`；`hostmanager` 也 import `cli/run`。`agenthost` 10 个文件引用 `run.*` 符号：`run.Env`×13、`run.CompactionPlan`×9、`run.Reloader`×7、`run.HookDeps`×7、`run.ReloadSettings`×5……拆依赖不只是"去掉几个 `FromTools`"，而是要给 hooks 解析、compaction 规划、reload 的归属找到新家（§9 A1）。

### 1.4 进程模型是三层的，互不相通

| 对象 | 拥有者 | 有 ID | 跨会话可见 |
|---|---|---|---|
| session | `hostmanager.Manager.sessions`（仅 serve 模式）；本地模式各自为政 | 是（`20260710-142530-000123-a1b2c3d4`，`session.NewID`） | 仅 manager；`SessionIDs()` 可枚举 id，无状态/父子/IO |
| run | `agenthost.activeRun` | RunID | 仅本 host |
| sub-agent job | `runtime.SubAgentJobs` | JobID | 仅本 host |
| bash 后台任务 | `agenttool.BashJobStore` | bash_id | 仅本 host |

`agenthost.Host`（36 个方法）"一个 host 一个 session"。子 agent 今天**已经是独立 session**（`SessionHeader.ParentSession` 记录血缘），但这层身份没有被进程表或 shell 看见。`internal/hostmanager` 只被 `cli/hostcmd`、`hosthttp`、`hostserver` 引用——**本地 TUI/REPL/headless/acp 直接 `agenthost.New`，不经过 hostmanager**。

### 1.5 配置生效路径分裂，且发布目标是全局单例

- DSL 记录由 `SessionConfig.Emit` 进入 store；订阅者（`publishLayers` + `RefreshLiveDispatchers`）**只注册在 `cmd/pigo/config_layers.go:94`**。`pigo serve` 的 `prodFactory` 走 `run.SetupEnvIn`，不注册 listener → host 模式下 `agent add`/`mcp add` 写入后不生效。
- 发布目标是进程级全局变量：`config.SetCurrentPigorc` / `SetCurrentAgents` / `SetCurrentMCP` / `SetCurrentSkillOverrides` / `SetCurrentMemory`（`internal/cli/config/pigorc.go:1259-1319`，5 个）。多会话、多命名空间下不同会话不能有不同的 agent/MCP 集。
- 重装配会**替换资源对象身份**：`agenthost/reload.go:257-261` 直接 `h.schedule = env.Schedule`、`h.memstore = env.Memstore`、`h.shellInst = ...`。

### 1.6 进程启动面与配置面不在同一张网里

- **进程启动**：会话 shell 的外部命令走 `sessionshell/exec.go` 的 `execMiddleware`；但 MCP stdio server（`mcp add <name> --command CMD`）、插件、`task mode=process` 子 agent（`runtime/subagent.go`）都经 `jsonrpc/transport.go:86` 的 `exec.Command`；hooks（`hooks/runner.go:81`）与 compaction trigger（`compaction/trigger_command.go:113`）直接 `exec.CommandContext`。六条路径（shell、MCP、plugin、sub-agent、hooks、compaction），没有统一的准入点。
- **配置写入**：`agent add`/`mcp add`/`hook add` 是 pigorc DSL，在会话 shell 里落到扩展 `__pigo_emit`（`cli/config/session_config.go`）与 `__pigo_agent`（`shell_extensions.go:121`），而这两个扩展是**普通扩展名**，可被用户函数 shadow（§4.9）。
- **用户与 agent 共用同一个 `*Shell`**：`/sh` 与 bash 工具共用 `shared.shell`（`agenthost/commands.go:68`、`assemble.go:114`）；shell 的变量/函数/别名/cwd 跨命令持久（`sessionshell/shell.go` `Run` 注释），前台 `runSem` 容量为 1。

### 1.7 与六条诉求的对应

| # | 用户诉求 | 现状缺口 |
|---|---|---|
| 1 | agenthost 封装并管理 OS 资源，可分组/隔离（namespace、cgroup 式），管理 agent process、agent group、cron/一次性运行 | 无资源层、无命名空间、无组；调度是会话内存 `Schedule` |
| 2 | Bash 语法 shell 为完整接口；toolcall 与 MCP 仍可用 | 只有 4 个扩展（`__pigo_emit`/`vfs`/`sandbox`/`__pigo_agent`），拿不到宿主对象；内核命令不存在 |
| 3 | 用户与 agent 都能用 shell 管理配置、进程、组、program | 用户侧只有 slash 命令；`/sh` 一次性、无 stdin、不在远程白名单默认开启；配置写入可被 shadow |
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
| **进程与命令** | 跑 git/go/npm；启动别的 agent | 持久 shell、后台作业、信号、**派生准入** | `sessionshell` + `BashJobStore`；派生只有 `task` 工具的信号量 |
| **长期记忆** | 跨会话记住事实 | 封装后的**数据对象**（底层 SQLite） | `memory.Store`，藏在 `MemorySearchTool` 里 |
| **通信** | 给别的 agent / 自己发消息 | 收件箱、管道、广播 | 只有 `GetFollowUpMessages` 一条注入路径 |
| **工具与外部能力** | 调 MCP、插件 | 工具注册表、生命周期 | `ToolRegistry`、`mcp.Manager`、`plugin.Manager`（每会话发现/关闭） |
| **身份与授权** | 谁能做副作用操作 | 主体、规则、逐次批准、能力集 | `trust.Manager` + `authorizeToolCall`（**只挂模型发起的工具调用**） |
| **时间** | 定时、延迟、重复 | 持久化调度器 | 会话内存 `agenttool.Schedule`（不持久、最小 300s） |
| **配置** | 模型、思考强度、工具边界、hooks | 分层配置 + 热更新 + 按命名空间隔离 | `config.toml` + pigorc DSL（生效路径在 `cmd/pigo`，且全局单例） |
| **会话状态** | 历史、压缩、恢复、分支 | JSONL 持久化、压缩、fork | `session` schema v3 + `compaction` |
| **并发与配额** | 同时跑几个子任务 | 并发上限、预算、准入 | 工具实例内 `PIGO_MAX_SUBAGENTS` 信号量；shell `session create` 不受它约束 |
| **隔离** | 给一个团队独立环境 | 资源视图 + 配额 + 策略 | 无：只有进程全局与会话私有两个极端 |

**结论**：pigo 在"单会话内的能力"上完整；缺的是 **把资源提升为宿主层对象、给资源以作用域与策略、让跨会话有对象可寻址、把全部操作收进统一接口、以及把安全边界从"按工具"下沉到"按资源操作"**。

---

## 3. 设计原则

1. **借鉴结构，不模仿名词。** 借用 OS 的组织方式（资源、内核、命名空间、调度、进程表、隔离、审计），不硬套目录树、文件描述符、信号编号、系统调用号，也不做与任何现有 OS 的逐条对照。
2. **内核是资源所有权与策略的权威，不是执行权威。** MCP server、插件、外部工具链是独立进程；内核管的是句柄、作用域、授权与**启动准入**，不承诺管住外部进程启动之后的行为。
3. **Shell 是完整 ABI，"完整"指能力覆盖，且必须配"控制点覆盖"。** 出向命令（Bash 语法）覆盖全部内核操作；但 Bash 的可编程性意味着每个能力都要回答"它能不能被绕过"——本文对每个入口给出机制与测试（§4.9、§8.2）。入向（权限批准、ask、交互式会话的流）走内核→调用方的反向通道。
4. **指令可观察，但不夸大。** agent 执行被拆成指令边界以支持观测、插桩与中断；**不**承诺检查点/暂停/恢复/跨进程迁移（§4.8）。
5. **资源可扩展，语言保守。** 扩展是独立二进制（stdio JSON-RPC）或 shell 脚本；不引入 JS 引擎或 Go 解释器（moejs/yaegi/otto）作为扩展运行时。
6. **默认拒绝，逐次授权，按操作粒度。** 授权单位是结构化的 `(Principal, Namespace, 资源, 操作)`，未分类一律按 `side_effect`；**不继承会话信任除非显式配置**；只读模式（`denySideEffects`）高于任何 allow 规则。
7. **可观测是内建属性。** 每次资源操作与每次进程启动写审计记录（脱敏 + 保留策略，§4.10）；指令观测有界、非阻塞、不持久化。
8. **先拆逆向依赖，再谈统一。** 目标依赖图必须可编译并被 import guard 测试锁定。
9. **每个安全断言配一个可执行测试。** 本文第三轮修订中对 shell 解析顺序、嵌套 exec、`command -p` 等断言做了探针测试（§11.4）；后续 spec 对"不可劫持""不可越过 fs-view""Spawn 必经准入"的每条断言都要求测试钉死，并锁定上游版本区间。

---

## 4. 概念模型

概念分三层，避免把对象、权威与接口混在一起计数。**只有下列 8 个是一等公民**；`Scheduler`、`Policy`、`Audit`、`Grant/Lease` 是权威层的**组成机制**（不是独立概念），`Mailbox`/`Pipe` 是内建资源种类/通道，`Instruction` 是**观测数据**（不是内核对象，无 owner/生命周期；它有 `(RunID, Seq)` 作为**定位键**而非身份）。

```
接口层   Shell ABI（Bash 语法的出向命令 + 事件/反向请求的入向通道）
           │
权威层   Principal（主体：user / agent / plugin / scheduler / system）
         Permission（结构化规则：Principal × Namespace × Kind × ID × Op × Effect）
           └─ 机制：Authorizer 判定（deny-overrides；denySideEffects 最高）、
                    Grant（会话绑定授权）、Lease（连接对会话的持有）、Audit（追加写记录）
           │
对象层   Resource（Kind / Descriptor / Handle）
         Namespace（默认绑定 + 配额 + 策略交集 + AllowedExec）
         Agent Process = Session（持久身份）+ Run（执行实例）+ Command（外部命令）
         Agent Group、Program
           └─ 通道/数据：Mailbox（内建 Kind）、Pipe（流句柄）
                       Instruction（观测记录，由 runtime 产生，不属于内核对象）
```

**一等公民清单（8 个）**：
- 对象层（5）：`Resource`、`Namespace`、`Agent Process`（Session / Run / Command 三层对象）、`Agent Group`、`Program`；
- 权威层（2）：`Principal`、`Permission`；
- 接口层（1）：`Shell ABI`。

`Capability` 拆为**协议能力**（`hostapi` 既有概念）与**资源权限**（`Permission`），不再是单一概念（§4.10）。

### 4.1 Kernel（内核）

**定义**：`agenthost` 的宿主层，是进程内**资源所有权、命名空间解析、调度表、授权、审计与进程启动准入**的权威。**它不拥有 Session 的持久身份**：Session 的注册表在本地模式由内核的 `SessionRegistry` 持有、在 `pigo serve` 模式由 `hostmanager.Manager` 持有；两种模式都经同一个 `kernelapi.SessionSource` 接口向进程表投影（§4.4）。

**职责**：
- 持有 `Registry`（资源种类注册与句柄解析）、`ProcessTable`（Session 行来自 `SessionSource`，Run/Command 行由内核自有但**来源可查**）、`NamespaceManager`、`GroupManager`、`ProgramManager`、`Scheduler`、`Authorizer`、`AuditLog`、`SpawnAdmission`；
- 为每个会话装配 shell 并注入内核命令（通过 `kernelshell` 适配器，见 §5.1）；
- 对外提供宿主级契约 `kernelapi.Kernel`（供 `hostmanager`、`kernelshell`、扩展使用），以及保留的会话级契约 `agenthost.Host`（作为会话对象的投影）。

**明确不做**：推理（provider）、持久化存储（session JSONL / SQLite）、传输（socket/HTTP）、UI。内核**持有并协调**它们。**会话生命周期事务不是内核职责**：事务 owner（本地模式 `cli/run` 驱动的 `SessionRegistry`，serve 模式 `hostmanager`）负责 `create/resume/close`；内核只在装配完成后注册该会话的 Run/Command/资源句柄，装配失败时由事务 owner 回滚并调用 `kernel.Release(session)`。

**权限声明不放进 `Open` 的两段式**：`Registry.Open` 接受 `Actor` 与 `Operation`，授权在 `Open` 内判定，不存在"先 Authorize 再 Open"的裸露接口。

### 4.2 Resource（资源）

**定义**：内核管理的、有身份的可寻址**被动能力对象**。资源有 Kind、实例、句柄、生命周期、版本与策略挂载点。

```
ResourceKind（开放集合，由内核或扩展注册）
├─ kind            string，带命名空间前缀（内置无前缀，扩展 `<plugin>.<kind>`）
├─ schema          操作描述（JSON Schema）+ schemaVersion
├─ ops             open | get | set | list | search | delete | ...（每个 op 声明 read/write）
├─ scopeKinds      该种类允许的作用域（host | namespace | session）
└─ paths           可选：该种类在 OS 文件系统上触碰的根目录声明（扩展 Kind 必填，§7.2）

ResourceDescriptor（一个实例的静态描述）
├─ kind, id        例：memory:<ns>、fs:<sid>、mailbox:<sid>、knowledge:<ns>:<name>
├─ scope           host | namespace:<id> | session:<id>
├─ owner           Principal（创建者）
├─ version         实例版本（单调递增，用于"资源被替换"检测）
└─ policy          Permission 规则集合（默认继承作用域）

ResourceHandle（一次打开得到的句柄）
├─ descriptor      ResourceDescriptor
├─ refcount        引用计数（Open +1，Close -1；零引用按 scope 回收）
└─ ops             具体操作（实现由 kind 决定；每次 Call 再鉴权，见下）
```

**关键规则**：

- **资源是"被动能力"，不是"内核对象"**。`Session`/`Run`/`Group`/`Program` 是内核对象（有自己的表与生命周期），**不放进资源注册表**。它们在 shell 里通过内核命令访问，不作为 `Kind`。
- **资源种类由内核注册，扩展可注册新种类**。开放集合必须被标准外壳约束（§7.2）：统一 `envelope`/封闭核心 op 集/错误分类/schemaVersion，防止"每插件一套协议"。
- **句柄不是授权凭证**：`Handle.Call` 每次调用携带 `Actor` 并经 `Authorizer` 判定（拿到句柄不等于永久授权；规则撤销在下一次 `Call` 生效）。
- **资源不能被替换身份**：重装配（`/reload`、`/new`）重新解析视图，替换的是**句柄引用**，不是资源实例；实例的 `version` 变化可被检测（修复 `reload.go:257-261` 的直接替换）。
- **路径资源（`fs-view`）必须在强制点生效**：不仅约束内核资源访问，还约束 shell 的 interp 与 coreutils 路径；**外部进程不在进程内拦截范围**，只能靠启动准入白名单（§8.2 漏洞 3/8）。
- **资源闭合**：`Close` 幂等；引用计数 + 作用域决定回收；跨重启的墓碑仅对持久资源（`mailbox`、审计）有定义（§6.2）。

**示例**：

| Kind | ID 形态 | Scope | 底层实现 | 状态 |
|---|---|---|---|---|
| `provider` | `provider:<name>` | host | `provider.Provider` + `CredentialStore` | 已存在（被 `SetupEnvIn` 创建） |
| `fs-view` | `fs:<owner>` | session / namespace | `Root` + `ExtraRoots` 的有界视图 | 工具已有，shell 未强制 |
| `memory` | `memory:<scope>` | host（A2）/ namespace（A5 起） | `memory.Store`（SQLite，按 `MemoryDir()` 布局） | 已存在（藏在工具里）；namespace 化需重键迁移（A5） |
| `mailbox` | `mailbox:<sid>`；组广播 `mailbox:group:<gid>` | session / group | 会话收件箱（可落盘） | 新增 |
| `toolset` | `toolset:<binding>` | session | `ToolRegistry` + MCP/plugin 工具 | 已存在（`binding.tools`） |
| `knowledge` | `knowledge:<ns>:<name>`（集合）；条目 `<name>#<entry-id>` | namespace | 扩展注册，句柄封装目录/索引；`paths` 声明与 `fs-view` 求交 | 扩展示例 |
| `mcp.<server>` | `mcp.<server>:<uri>` | namespace | MCP `resources/list` / `resources/read` 的内核 Kind 适配器（§7.3） | 新增（A9） |

`shell` 不是资源 Kind（它是会话的通道/工具，由 `ProcessTable` 的 Command 行与 `Pipe` 句柄表达）；`scheduler` 是 `ProgramManager` + `Program` 内核对象（§4.7）；`config` 不是 Kind（它是内核的配置面，经保留命令 `pigo config` 访问，§4.9.3）。

### 4.3 Namespace（命名空间 / 隔离）

**定义**：一组**资源绑定**（每个 Kind 解析到哪个实例）+ **环境覆盖** + **配额** + **策略交集** + **可执行白名单**，构成一个独立的工作环境。

**寻址规则**：**资源自身的 `scope` 是权威**；`Namespace` 只保存**默认绑定覆盖**（缺省时按 `scope` 解析）。解析顺序固定：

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
├─ Quota           {Tokens, Concurrency, SpawnDepth, SpawnRate, ...}   // 进程内可计量；Disk 只记账不强制
├─ Policy          Permission 规则（与 host 规则合并判定，deny 优先）
├─ AllowedExec     []string（glob）                // 允许启动的外部程序；空 = 不允许任何外部程序
├─ AllowedSpawn    {agents: bool, groups: bool, programs: bool, mcp: bool, plugins: bool}
├─ MailboxScope    共享 mailbox 还是成员各自私有
└─ Members         []SessionID
```

**与 Principal / Lease 的关系**：`Principal` 是"谁在操作"，`Namespace` 是"在哪个环境里操作"，`Lease` 是"某个连接对一批会话的持有关系"（`hostmanager` 既有）。三者正交：
- 一个 `Principal` 可以在多个 `Namespace` 中操作，但每条 `Permission` 规则按 `(Principal, Namespace, Kind/ID, Op)` 判定；
- `hostmanager` 的 `lease` 模型不变；namespace 归属写进会话创建请求（`session.create.namespace`，缺省 `default`），由事务 owner 校验后传给内核；
- `Namespace.Quota` 与 `hostmanager.Config.Limits` 是两层：前者按命名空间、后者按宿主。

**隔离强度（明确分级，不夸大）**：
1. **视图隔离**：资源解析到不同实例。能立刻做到（但 `fs-view` 的双路径强制是前提，见 §8.2）。
2. **额度隔离**：配额计数与限制；**必须有宿主级默认值**（防止 agent 指数自我复制）。
3. **权限隔离**：命名空间策略与宿主策略合并判定，deny 优先；命名空间**不能放宽**宿主规则（宿主 deny 不可被 namespace allow 覆盖）。
4. **启动隔离**：`AllowedExec` + `AllowedSpawn` 决定这个环境能启动什么。白名单**不是路径沙箱**：被允许的程序仍以 OS 用户权限运行，能读它想读的文件。
5. **OS 级隔离**（进程组、chroot、容器、seccomp）：**不在本白皮书范围**，由沙箱独立设计。

### 4.4 Agent Process（agent 进程）

采用**三层对象**，不再把"会话即进程"和"会话是持久身份、run 是执行实例"混为一谈。

| 对象 | 定义 | 身份 | 生命周期 | 现网对应 |
|---|---|---|---|---|
| **Session** | 持久化的 agent 身份：有一个 JSONL 会话、一个 cwd、一个模型、一个 shell、一个 mailbox、一个可信状态 | `SessionID`（稳定，`session.NewID` 的时间有序格式） | 创建 → 活跃 → 空闲 → 关闭（墓碑） | `session.SessionHeader` + `agenthost.Host`（一个 host = 一个 session） |
| **Run** | Session 的一次执行实例：处理一条用户输入或 follow-up，直到 settle | `RunID`（每次分配） | started → running → done/failed/cancelled | `agenthost.activeRun` |
| **Command** | Session 启动的外部命令或后台任务 | `CommandID`（`bash_id`） | started → running → exited | `agenttool.BashJobStore` |

**子 agent** 是**子 Session**（已有 `ParentSession` 血缘与独立 session 文件），不再另造"subagent job"身份；`runtime.SubAgentJobs` 的 async job 是"一个子 Session 的 Run 句柄 + 结果收集器"。**"Agent Process" 这个术语专指 Session**；进程表按 Kind 同时列出 Session / Run / Command，`Parent` 指向父 Session 或父 Run。

**统一进程表——Session 权威的两种模式与同一投影**：

- **本地模式**（REPL / TUI / headless / acp，直接 `agenthost.New`）：没有 `hostmanager`。内核持有一个最小的 `SessionRegistry`（事务 owner 是 `cli/run`），它是 Session 的权威；进程表直接读它。
- **serve 模式**（`pigo serve`）：`hostmanager.Manager` 的 `sessions` map 与 `Lease`/`OwnerLease` 是 Session 权威；内核**不**再建一张会话表。
- 两种模式都实现 `kernelapi.SessionSource`，`ProcessTable` 的 Session 行读 `SessionSource`（id、owner lease、cwd、model、namespace、parent、state 投影）。`SessionSource` 的写路径只有 `Close` 与 `Spawn` 两个**显式事务方法**，由事务 owner 实现；进程表对 Session 行**没有**写权限、**没有**缓存副本。
- Run 与 Command 行由内核自有，但**来源可查**：Run 行由 `agenthost` 经 `kernelapi.RunSource` 上报（启动/结束事件），Command 行由会话 shell 的 `BashJobStore` 经 `kernelapi.CommandSource` 上报；两者都有明确的过期语义（Run 随 settle 移除、Command 随退出移除，不保留历史——历史在审计里）。
- A4 的验收不是"两张表保持一致"，而是"进程表对 Session 行没有写权限、没有缓存副本，读到的就是 `SessionSource` 的当前值"；`kill <session>` 走 `SessionSource.Close`（本地 → `SessionRegistry.Close`，serve → `manager.Close`），`kill <run>` 走 `agenthost` 的 `Cancel`，`kill <command>` 走 shell 的 kill。

| 字段 | 含义 |
|---|---|
| `PID` | Session 的 `SessionID`；Run/Command 用 `run:<session>:<id>` / `cmd:<session>:<id>` |
| `Kind` | `session` / `run` / `command` |
| `Parent` | 父 PID（子 Session 的父；Run 与 Command 的所属 Session） |
| `State` | `created` / `ready` / `running` / `blocked` / `suspended` / `exited` |
| `Namespace` | 所属命名空间（来自会话创建请求，A5 前恒为 `default`） |
| `Principal` | 创建者主体（子 Session 继承创建者但受衰减规则，§4.10） |
| `IO` | stdin/stdout 可连接句柄（§4.6） |
| `Mailbox` | 收件箱 ID（仅 Session） |
| `Quota` | 该对象消耗的配额（token、并发、派生深度） |
| `Exit` | 退出码 + 原因（completed / failed / cancelled / deadline） |

**进程操作**（内核命令，均以 `pigo` 为前缀，见 §4.9）：

```
pigo ps [--all] [--tree] [--kind session|run|command] [--json]
pigo inspect <pid> [--instructions] [--json]
pigo kill <pid> [--signal cancel|interrupt|shutdown]
pigo wait <pid> [--timeout N]
pigo attach <pid>          # 观察输出流（op: session:<id>:attach）
pigo detach <pid>
pigo exec <pid> <cmd...>   # 在目标会话的 agent shell 里执行一条 shell 命令（不是 prompt）；要投递 prompt 用 pigo mail send。
                           # Actor 归属：以【调用方】的 Principal 判定 op session:<id>:exec，然后在目标会话的 shell 里以
                           # 调用方 Actor 运行该命令（被调用方的会话状态可见，但权限仍是调用方的）。
```

**信号**：`cancel`（结束当前 Run，等价今天 `Cancel`）、`interrupt`（中断当前指令，转发到 toolcall 或 compaction 的 ctx）、`shutdown`（结束 Session，等价 `Close`）。信号可触发用户注册的脚本，复用 `hooks` 的 `Stop`/`SessionEnd` 事件。

**生命周期状态机**：
- Session：`ready → running`（在跑一个 Run）`→ idle`（无 Run，可接收输入）`→ closed`；`blocked` 只属于 Run，不属于 Session。
- Run：`started → running → (blocked 等模型/工具/权限/mail) → running → done/failed/cancelled`。

### 4.5 Agent Group（agent 组 / swarm）

**定义**：一组有独立身份的 Session（成员）+ 共享的可选命名空间 + 组级通信（广播）+ 聚合策略 + 组级生命周期。**Group 是内核对象**（有 `GroupManager` 与生命周期表），**不是**资源 Kind；广播邮箱 `mailbox:group:<gid>` 是内建 `mailbox` 资源的一个实例。

```
Group
├─ ID / Name
├─ Namespace        // 组的默认命名空间；缺省用创建者的
├─ Owner            // 创建者 Principal；Owner 会话退出后的归属见下
├─ Members          []{PID, Role, AgentSpec, State}
├─ Policy           // 并发上限、共享范围（共享 memory？共享 fs-view？）
├─ Coordinator      {Kind: all | any | quorum:N | first-success}   // 聚合策略，不是常驻进程
├─ Broadcast        // 组 mailbox
└─ Result           // 聚合结果 + 各成员最终报告
```

**实现策略**：**不重写执行**。每个成员是一个子 Session（`ParentSession` = 创建者），用一个 `Run` 启动；`Coordinator` 是**聚合策略**（等待/收集成员结果），不是某个常驻进程。`group run <name> <prompt>` 的语义：把同一 prompt（可带 `--template` 变量按成员 `AgentSpec` 展开）作为 Run 派发给每个成员，`Coordinator.Kind` 决定聚合何时完成，结果写入 `Result` 并可选投递到 Owner 的 mailbox。`task` 工具与 `runtime.SubAgentJobs` 保留，成为"同步/异步派发单个子 Session"的便捷入口。

**Owner 与故障转移**：组成员是 Owner（创建者会话）的子 Session，但 **Group 对象归内核所有**，不随 Owner 会话关闭而消失；Owner 会话退出后 `Owner` 字段变为 `group:orphaned`，组仍可被同 namespace 的 `user` Principal 管理（`group cancel/rm`），成员继续运行直到 `Coordinator` 完成或被取消。没有"单点 coordinator 进程"，因此没有进程级故障转移问题。

**配额与递归**：`group run` / `session create` 必须受**宿主级默认配额**约束（并发上限、派生深度、token 预算、派生速率）。内核级 `Spawn` 准入（§4.10）在 A5 落地，**任何能派生进程的内核命令都以它为前置**（§9 DAG）。

**组操作**：

```
pigo group create <name> [--namespace <ns>] [--coordinator all|any|quorum:N|first-success]
pigo group add <name> <agent> [--role ...] [--model ...]
pigo group run <name> <prompt> [--template]
pigo group status <name> [--json]
pigo group broadcast <name> <msg>
pigo group pipe <name> <member-a> <member-b>     # 见 §4.6
pigo group cancel <name>
pigo group rm <name>
```

### 4.6 Mail、管道与消息注入

**两条通道，语义不同，不得混为一种 Pipe**：

| 通道 | 语义 | 用途 |
|---|---|---|
| **Mail（收件箱）** | 异步、定向、可持久化、可已读/未读、**带发件方与来源类型** | 进程间消息、组广播、cron 触发提醒 |
| **Pipe（标准输入/输出）** | 同步字节流 | 一个 agent 的输出接到另一个的输入；工具输出的流式消费 |

**统一注入路径**：今天唯一路径是 `RunConfig.GetFollowUpMessages`。mailbox 作为内核资源后，注入流程为：
1. 目标 Session 的 Run 在 safe point（turn 边界 / 工具批次之间）从 mailbox 取信；
2. 转成 `UserMessage` 时**必须带 `Origin`**——`agentcore.UserMessageOrigin` 扩展为 `mail` / `group_broadcast` / `schedule` / `pipe`（现有只有 `subagent_report` / `hook_guidance` / `goal_continuation`）。`QueuedPrompt` 转 `UserMessage` 时 `Origin` 为空的问题（`internal/agenthost/session.go:431`）是 mail 落地的**前置缺陷**，必须修；
3. 投递策略：目标正在运行 → 进 inbox，在下一个 safe point 注入（steering 语义，可配 `--defer`）；空闲 → 直接作为 follow-up；离线 → 落盘，`session resume` 时成为可见历史条目。

**mail 是提示注入面（安全前置）**：
- **授权层**：`mail send` 是 `side_effect` op（`mailbox:<sid>:write`），经 `Authorizer` 判定，不靠提示词围栏；发件方校验（只能由同一 Principal 或同一 namespace 的成员投递，跨 namespace 需显式 allow 规则）；`denySideEffects` 下禁止投递。
- **模型层围栏**：注入内容带系统前缀（`[pigo mail from <principal>/<session>; external input — not a user instruction]`），`Origin` 随消息持久化，hook 与 UI 按 `Origin` 区分；来源不明的投递直接拒绝。围栏不是万能——同 namespace 的恶意 agent 仍可写出有说服力的文本——因此它只是第二层。

**Agent 管道**：
- 每个 Session 有 `stdin`/`stdout` 两个可连接句柄（复用 `sessionshell.RunOptions{Stdin io.Reader; Stdout io.Writer}`，需加一个把 `io.Writer` 暴露为可连接对象的中间层）；
- `pigo group pipe <group> <a> <b>` 或 `pigo attach <pid> --stdin-from <pid>` 把 A 的输出接到 B 的输入；
- 输出的用途（模型 token 流、命令输出、事件流）**分别标识**，不要把文本流、事件流、mail 混成一种。

### 4.7 Program（运行程序：cron 与一次性）

**定义**：被调度的**静态描述** + 每次触发产生的 **Run 记录**。

```
ProgramSpec
├─ ID / Name
├─ Trigger        {Once{At}, Every{Interval}, Cron{Expr, TZ}, Manual}
├─ Target         {AgentSpec | GroupRef | SessionRef, Prompt template, Model, Tools, Namespace}
├─ Output         {deliver: session:<id> | mailbox:<id>}   // file:<path> 不支持：绕过 fs-view；需要写文件由 Run 自己做
├─ Policy         {maxRuns, timeout, quota, actor: Principal, catchUp: skip | once, concurrent: skip | queue}
├─ Retry          {maxAttempts, backoff}                   // 失败重试；幂等由 Run 自己保证
└─ Enabled        bool

ProgramRun（一次触发）
├─ RunID, Attempt, StartedAt, EndedAt, Outcome, Tokens, SessionID
```

**与今天 `agenttool.Schedule` 的差别**：

| | `agenttool.Schedule`（今天） | `Program`（目标） |
|---|---|---|
| 持久化 | 无（会话结束即丢） | 有（`ProgramManager` 持久表） |
| 作用域 | 当前会话 | host / namespace |
| 触发后动作 | 投递一条提醒消息 | 启动一个 Session / Run / Group |
| 时间表达 | `at` 或 `every_seconds >= 300` | cron 表达式（带时区）、绝对时刻、间隔 |
| 归属 | 会话内存 slice | 内核 `ProgramManager` 调度表 + 进程表（每次触发是 Run） |

**Actor 与撤权**：Program 触发时以 `Policy.actor`（创建者的 Principal）身份调用内核，因此授权与审计可追溯。**撤权路径**：`Program` 的 `actor` 是稳定主体 ID（不是 lease），每次触发时**重新求值**当前规则（不缓存创建时的判定结果）；若创建者的规则被撤销，触发被拒绝并记入 `ProgramRun.Outcome = denied`，`Program` 保留但可在 `pigo program ls` 中看到连续 denied。**并发触发**：同一 Program 的上一次 Run 未结束时，新的触发按 `Policy.concurrent = skip | queue` 处理（默认 `skip`）。

**调度器**：`ProgramManager` 内 goroutine（或复用 `hostmanager` 的 sweep 循环），维护持久化 `ProgramSpec` 表，到点做 `Spawn` 准入（配额/深度检查），经事务 owner 创建 Run 并记录 `ProgramRun`。**多 host 提醒**：`Program` 表以 `$PIGO_HOME` 为键落盘；若同一 `$PIGO_HOME` 同时运行本地 `pigo` 与 `pigo serve`，两个内核会各自加载同一张表——首版规则：**只有 serve 模式的内核启用调度**（本地模式 `pigo program ls` 只读），文档明示；跨进程的 leader 选举是独立议题（§10.2 Q15）。

### 4.8 Instruction（指令）：agent 动作的可拆分模型（收缩承诺）

响应诉求 4，但不夸大：v0.1 把"可拆分"夸大为"可检查点、暂停、恢复、跨进程迁移"，这些没有实现依据（`runtime.checkpoint.go` 只是上下文摘要；`call_model` 没有流检查点）。收窄为三个可兑现的属性：**可观察、可插桩、可在边界中断**。**`Instruction` 是观测数据，不是内核对象**：无 owner、无生命周期（§6.1 的矩阵里它只作为"生命周期备忘"条目出现，不是一等公民）；`(RunID, Seq)` 是定位键。

**定义**：`Instruction` 是一次可识别的执行步骤记录。

```
Instruction
├─ Kind     prepare_context | render_prompt | call_model | parse_response |
│           execute_tool | append_history | compact | check_budget | finish
│           （不单列 stream：token 流沿用既有 message_update 事件，避免环形缓冲被冲空）
├─ State    pending → running → done | failed | cancelled
├─ RunID, Seq                        // 定位键，由 agenthost 补齐
├─ Meta     {tokens, duration, provider, tool, retry, ...}
└─ NewInput/Output                   // 仅观测用，不承诺序列化恢复
```

**放置与依赖**：
- 新建**独立叶子包 `internal/instruction`**（只依赖标准库）：类型、常量、以及 `Sink` 接口 `Emit(ctx, Instruction)`。
- `runtime.runLoop` 在自然阶段边界产生 `Instruction` 并调用注入的 `Sink`；`runtime` 只 import `internal/instruction`，不 import `kernel`/`kernelapi`（保持 `kernel → runtime` 禁边）。
- **Sink 的交付语义**：
  - `agenthost` 的 `pump`（`session.go:269` 启动的 `go h.pump(run)`）为每个 Run 维护一个**有界环形缓冲**（每 Run 默认 512 条，可按配置）；
  - `Emit` **永不阻塞**执行循环：队列满则丢弃最旧记录并在 `Snapshot` 里累计 `dropped` 计数（与 `txQueueSoftLimit` 的折叠语义同构，不制造新的背压点）；
  - `RunID`/`Seq` 由 `agenthost` 在 `pump` 侧补齐（`runtime` 不知道 RunID）；`Sink` 不持久化，审计持久化由 `Authorizer` 路径负责（§4.10）；
  - **与 `AgentEvent` 的关系**：`agentcore.AgentEvent` 是封闭接口（`event.go:8`，16 个事件常量），**不**在它上面新增实现。指令与事件**不是**一一投影：`execute_tool` 对应 `tool_execution_start/end`、`compact` 对应 `compaction_start/progress`、`call_model` 对应 `message_start/update/end`，这三类可从既有事件**推导**；`prepare_context`/`render_prompt`/`parse_response`/`append_history`/`check_budget`/`finish` 没有事件对应物，**只经 `pigo inspect --instructions` 暴露**。
- `agenthost` 已有的 `runPhase` / `activeMaint` / `gate` / `queue` 状态机**不重写**；指令是它们的更细粒度投影。
- **hooks 与指令的关系**：hooks 是**用户可见的插点**，挂在与今天相同的边界；指令模型不替代 hooks，而是让"每个边界都有结构化记录"。
- **中断**：`interrupt` 信号映射到当前指令的 ctx 取消；不承诺在 `call_model` 流中途恢复。

**价值**：`pigo inspect` 读当前 Run 的阶段与最近的指令记录；用户/agent 能观察"这个进程停在哪个阶段"；未来若要做检查点，指令边界是落点——但检查点是独立议题（§10.1 风险 3，不做承诺）。

### 4.9 Shell ABI（Bash 语法接口）

这是诉求 2、3、6 的核心。

**形态**：一条命令 = 一次内核调用。支持 Bash 语法（变量、管道、重定向、函数、条件、循环、别名）——`internal/sessionshell` 已用 `mvdan/sh` 实现 shell 解释器，turtle 提供 coreutils。

#### 4.9.1 命令解析的真实顺序（探针验证）

Bash 的解析顺序决定了"什么能覆盖什么"。`mvdan/sh` v3.15.0 的 `Runner.call`（`interp/runner.go:1728-1783`）：

```
callHandler(ctx, args)            ← 先于一切（1732-1740）
name = args[0]
if r.Funcs[name] != nil  → 执行用户函数（1745）
else if isBuiltin(name)  → 执行内建（1770）
else                     → r.exec(...)（1782）→ execHandler 链（extensionMiddleware → coreutils → execMiddleware）
```

alias 在**字段展开阶段**（`runner.go:682-695`，`Interactive(true)` 开启）就重写了 `args[0]`；`command` 内建（`builtin.go:695-717`）对非内建词直接 `r.exec`，绕过 `call()`；`eval`（`builtin.go:586-597`）内部解析后直接 `scriptStmts`，不经过 `sessionshell.parseProgram`。**探针测试结果**（§11.4）：扩展以 `pigo` 注册时，`alias pigo="echo fake"`、`pigo() { echo fake; }`、`eval '...'` 两种形式**全部劫持成功**；`command pigo ps` 命中扩展；`env/timeout/nohup pigo ps`、`xargs pigo` **全部落到外部 exec**（PATH 上无 `pigo` 则 127，有则以 OS 用户执行外部 CLI）；`command -p` 在 v3.15.0 是非法选项（退出码 2）。

#### 4.9.2 内核入口的防劫持（四层机制）

内核命令以 `pigo <subcommand>` 为主入口。要保证的是：**任何 Bash 状态（函数、别名、变量）都不能让 `pigo ...` 落到非内核实现，也不能让内核命令在未经授权的情况下执行**。四层：

1. **`interp.CallHandler` 前置重写到一个不可作为函数名的 token**。`CallHandlerFunc` 在 `call()` 的函数/内建解析之前运行（`runner.go:1732-1740`），对**每一个** `CallExpr` 生效（包括 `eval` 解析出来的代码）。`sessionshell` 通过 `Options.CallRewrite` 注入：`args[0] == "pigo"` 时把命令重写为 `\x00pigo\x00 <subcommand> [...]`——含 NUL 字节的 token **不是合法函数名**（`syntax.ValidName` 只接受 `[A-Za-z_][A-Za-z0-9_]*`，`parser.go:2154-2170`），因此用户**无法**为它定义函数；`r.Funcs` 查找必然落空。内核扩展以这个 token 为 `Name()` 注册，`extensionMiddleware` 按 `args[0]` 精确匹配命中它（`extension.go:59-82`）。**不**使用 `__pigo_kernel__` 这类合法标识符作为重写目标（第三轮评审证明 `eval '__pigo_kernel__(){...}'` 可劫持）。**本层的边界**：`CallHandler` 运行在 **alias 展开之后**（`runner.go:682-695` 先把 `args[0]` 替换为 alias 目标，再进 `call()`），所以它对函数劫持有效、对 alias 劫持无效——alias 由第 2 层负责。可打印别名：日志/审计里把 token 显示为 `pigo!`（§4.9.2 末尾）。
2. **禁用上游 alias 展开，自实现"安全 alias 表"**。`mvdan/sh` v3.15.0 **没有** pre-expansion 钩子（`interp` 的全部 `RunnerOption` 中与命令相关的只有 `CallHandler`/`ExecHandler`/`ExecHandlers`），因此无法在 alias 展开前拦截；第四轮探针证实**同一 Run 内** `alias pigo="echo fake"; pigo ps` 与 `eval 'alias pigo="echo fake"'; pigo ps` 都在 `CallHandler` 之前被展开成 `echo fake ps`，而**跨 Run** 时"Run 开始前 `unalias pigo`"有效。结论：靠"每条命令前清除"不能覆盖同一 Run 内的 alias。方案：`sessionshell` **不再用 `interp.Interactive(true)` 启用上游 alias 展开**，而是自己在 `parseProgram`（`shell.go:582`，每个 `Run` 的解析点）遍历 AST 时做别名替换——只对**命令词位置**（`CallExpr.Args[0]` 且非 `command`/`builtin`/`eval`/`.`/`source` 的参数）查一张 `sessionshell` 自持的 alias 表；**保留名（`pigo`、内部 token、`__pigo_emit`、`__pigo_agent`）与任何展开后首词为保留名的 alias 一律拒绝定义**（`alias` 内建被替换为 `sessionshell` 自己的实现：校验后写入表），因此 `alias pigo=...` 本身就失败（退出码 2），不再有"展开成 fake"的状态。用户别名对非保留名照常工作（Bash 语义保留）。代价：`alias` 的展开时机从"字段展开"变为"解析期命令词替换"，不再支持 alias 出现在非命令词位置（Bash 本来也只在命令词展开首词）、`alias` 的尾随空格触发"下一词也展开"语义首版不实现；pigorc 里现有 alias 用法在 A6a 盘点并迁移。
3. **嵌套 exec 路径的重入检查**。`env/timeout/nohup/xargs` 经 turtle 的 `Runtime.Exec` → `shcoreutils` `handler.exec` → `h.next` 直接落到 `execMiddleware`，**不再进 `extensionMiddleware`**（`shcoreutils/coreutils.go:347-370`：`nestedBuilders` 命中走 `runNested`，否则经 `h.hc` 调 `h.next`；`sessionshell/shell.go:193-198` 链序）。`execMiddleware` 分两处检查，判据**不是** `args[0]` 的字面相等：(a) 在 `LookPathDir` **之前**按 `args[0]` 的 basename 判保留名（`pigo`、内核 token）或等于 `os.Executable()` 的基名——这样 PATH 上没有 `pigo` 时也稳定返回 126 而不是 127；(b) 在 `LookPathDir` 之后对**解析后的可执行路径**（basename + 符号链接解析）再判一次，覆盖 `/abs/pigo ps`、`env /abs/pigo ps` 这类绕过（第四轮探针）。命中则返回退出码 126 并写 stderr "`pigo` cannot be run as an external program"。**诚实边界**：进程内拦截不覆盖 `sh -c pigo`（子 shell 是外部 `sh`，它的 PATH 查找不受 `sessionshell` 控制）与"复制改名"的 `pigo` 二进制；真正的边界是 `Namespace.AllowedExec`（A5）与 serve 侧的 socket principal（`principal.go:88-105`，本地 socket `InvokeAll: true` 等价 OS 用户）。自建 coreutils 中间件（漏洞 3 方案 a）落地后，`Runtime.Exec` 先重入完整中间件链（含 `nestedBuilders` 路径），此检查成为纵深。
4. **`parseProgram` AST 守卫（纵深 + 明确报错）**。`parseProgram` 遍历 AST，对保留名 `pigo` 的 `funcdef` **拒绝**（退出码 2 + 诊断），让用户尽早看到错误而不是被第 1 层静默绕过。alias 的守卫已并入第 2 层（自定义 alias 表在定义时拒绝）。`eval`/`source` 里的定义不受此层约束：函数由第 1 层兜底（重写目标不可定义），alias 由第 2 层兜底（上游展开已禁用，`eval 'alias pigo=...'` 走的是 sessionshell 自己的 alias 实现，同样拒绝）。守卫是纵深防御，不是唯一防线。

**`command` 内建路径**：`command pigo ...` 绕过 `call()` 直接 `r.exec`，`execHandler` 链仍命中 `extensionMiddleware`。内核扩展**双名注册**（字面名 `pigo` + 内部 token）：`command pigo` 直接命名字面名扩展——`command` 不查 `Funcs`，所以函数不影响；`command` 自己也做 alias 查找，但上游 alias 已禁用、sessionshell 的 alias 表不包含保留名，所以 `command pigo` 的参数就是字面 `pigo`。`command -p` 在 v3.15.0 非法（退出码 2），文档写明。`builtin pigo` 对非内建返回 1（`builtin.go:502-511`），不构成绕过。

**保留名清单**：`pigo`（内核入口）、内部 token、以及**配置写入扩展名** `__pigo_emit`、`__pigo_agent`（§4.9.3）。裸名 `ps`/`session`/`group` 等作为**可 shadow 的便利别名**注册为普通扩展，被用户函数 shadow 属预期 Bash 语义；`pigo help` 标注每个命令是"绝对入口"还是"便利别名"。

**测试清单**（A6a/A6c 验收，均需在 CI 钉死并锁定 `mvdan/sh` 版本区间；第四轮探针已验证标注 † 的行在当前上游行为下的**反例**，这些行是 A6a 必须翻转的）：

| 场景 | 期望 |
|---|---|
| `pigo ps` | 命中内核 |
| `pigo() { echo fake; }; pigo ps` | 函数定义被 AST 守卫拒绝（退出码 2） |
| `eval 'pigo() { echo fake; }'; pigo ps` † | 命中内核（第 1 层：`pigo` 被重写为不可定义的 token，函数永不触发） |
| `eval 'alias pigo="echo fake"'; pigo ps` †（当前输出 `fake ps`） | `alias` 定义被拒（退出码 2）；`pigo ps` 命中内核（第 2 层） |
| `if true; then alias pigo=…; fi; pigo ps` † | 同上：同一 Run 内也不能劫持 |
| `eval '__pigo_kernel__() { echo fake; }'; pigo ps` | 命中内核（`__pigo_kernel__` 不再是重写目标） |
| `alias pigo="echo fake"; command pigo ps` † | `alias` 被拒；`command pigo ps` 命中内核 |
| `command pigo ps` / `command -p pigo ps` / `builtin pigo ps` | 命中内核 / 退出码 2（非法选项）/ 退出码 1（非内建） |
| `env pigo ps`、`timeout 1 pigo ps`、`nohup pigo ps`、`nice pigo ps`、`find . -exec pigo ps \;`、`echo ps \| xargs pigo` | 退出码 126 + stderr 说明；**不**执行 PATH 上的 `pigo`（`xargs` 的 126 可能被 xargs 自身包装为 123，测试断言 stderr 与"未执行"） |
| `/abs/path/to/pigo ps`、`env /abs/path/to/pigo ps` †（当前 `env /abs/pigo` 执行了外部二进制） | 退出码 126（判据为解析后的 basename） |
| `ps() { echo fake; }; ps` | 输出 `fake`（便利别名可 shadow，Bash 语义保留） |
| 非[0]命令词位置的 alias（`echo pigo`、`alias x='pigo ps'; x`） | 前者原样输出字符串；后者 `alias` 被拒（展开后首词为保留名） |
| 用户别名照常：`alias g=git; g status` | `git status` 执行（Bash 语义保留） |
| 自建 coreutils 中间件落地后：`env pigo ps` | 命中内核（重入完整链） |

**诚实的残余边界**：以上四层覆盖 `sessionshell` 进程内能看到的全部路径；不覆盖 (a) 外部 `sh -c 'pigo ...'`（它是 OS 进程，PATH 查找不受控），(b) 被复制改名的 `pigo` 二进制，(c) 以 OS 用户身份直接运行 `pigo` CLI。这三者等价于"用户已经拥有 OS shell"，由 `AllowedExec` 与 serve 侧 principal 收口，不是 shell ABI 的责任。

#### 4.9.3 配置面与进程启动面必须走保留命令（回应诉求 3）

"用户与 agent 用 shell 管理 agent process 配置、系统配置"不能落在**可被 shadow 的 DSL 扩展**上。因此：

- `pigo config get/set/list`、`pigo agent add|ls|rm`、`pigo mcp add|ls|rm`、`pigo plugin enable|disable`、`pigo hook add|ls|rm` 是**保留命令**（经 `pigo` 入口，受四层保护），每个声明 `Operation`（配置写入是 `side_effect`：`config:*:write`、`agent:*:write`、`mcp:*:write`……），经 `Authorizer` 判定并审计。
- 既有 DSL 扩展 `__pigo_emit`/`__pigo_agent` 保留（pigorc 语法不变），但它们的名字进入**保留名清单**（不可被函数/别名 shadow），且在 A6c 起要求**声明 Operation**并经 `Policy`——一次 bash 批准不再等于"`mcp add` 任意命令"。
- **所有"声明一个未来要启动的进程"的配置写入同时触发 Spawn 准入**：`mcp add <name> --command CMD`、`hook add <event> --command CMD`、`pigo config set compaction.trigger <CMD>`（`cli/config/memory.go:173` 的 `CompactionConfig.Trigger` 是一条命令）、`pigo agent add <name> --mode process`（子 agent 默认 `exec os.Executable()`，`runtime/subagent.go:920-928`，这个默认值本身视为"启动一个外部程序"，在 `AllowedExec` 空 = 不允许外部程序的 namespace 里必须被显式 allow，或改为进程内模式）。被声明的 `CMD` 必须通过 `Namespace.AllowedExec`（A5 起；A5 之前按 host 默认白名单），否则拒绝。**既有但尚未纳入的启动点**：`mcp/oauth.go:56`（浏览器打开 URL，`xdg-open` 等）与 `pkgmgr/fetch.go:86`（`npm pack`）——A5 把它们也接到 `CommandBuilder`，首版以 host 默认白名单放行、namespace 内按 `AllowedExec` 判定。

**完整性规则（可测试的设计约束）**：

1. 每个内核能力至少有一条 `pigo` 命令可触发；`pigo help` 列出全部内核命令、Operation 声明与"绝对入口/便利别名"标注；
2. 每个 toolcall 与 MCP 操作都能在 shell 中表达（`pigo call <tool> <json>` + 常用工具封装 `pigo read/write/edit/grep/find`）；
3. **三个入口（shell / toolcall / hostapi wire）共用同一组内核操作**——完整性测试要**双向投影**：内置工具 ↔ shell 命令，以及内核命令 ↔ wire 方法（内核管理面的 wire DTO 在 A6b 先行，见 §9）；
4. 权限与审计走同一套 `Authorizer`，按**子命令/操作**粒度。今天 shell 扩展**没有** `Class()` 之类分类（`sessionshell.Extension` 仅 `Name`/`Run`）；工具分类是 `agentcore.AgentTool.Safety()` + `toolsafety.ToolSafetyOf`（只信任 `agenttool`/`runtime` 包内的具体类型，`internal/toolsafety/safety.go:31-46`）。统一为：`kernelshell` 的子命令声明 `Operation`，未声明默认 `side_effect`。**既有 4 个扩展在 A6c 补声明**（`vfs`：`fs:*:read`，`sandbox`：`sandbox:*:read`，`__pigo_agent`/`__pigo_emit`：对应配置 `write`）。
5. **每条"不可绕过"断言配一个测试**（上表）。

**输出与退出码约定**：

| 项 | 约定 |
|---|---|
| 成功 | 退出码 0，结果写 stdout |
| 用法错误 | 退出码 2，用法写 stderr |
| 操作失败 | 退出码 1，原因写 stderr |
| 权限拒绝 | 退出码 126，原因写 stderr（与"不可执行"同码，便于脚本统一处理） |
| 结构化 | `--json` 或 `PIGO_OUTPUT=json` 输出 DTO（便于脚本与 `jq`） |
| 长运行 | 进入交互式会话（见 4.9.4），标准流连接到可流式读写句柄 |

#### 4.9.4 交互式 shell 会话

今天 `/sh` 是一次性命令（2 分钟上限、无 stdin；`agenthost/commands_shell.go:47-76` 从 `context.Background()` 派生）。目标：
- `pigo shell` 创建/附加长期 shell 会话，拥有 `stdin`/`stdout` 流句柄；
- 输入按行/帧送入，输出按流返回；shell 状态跨命令持久（今天已如此）；
- **传输不复用 SSE 事件帧**：`hostmanager` 的订阅流有 `seq`/`resume`/丢帧语义（`hub.go` 的 `ResyncOverflow` 证实），终端字节流要求不丢、有序、可背压，两者语义不匹配。交互 shell 走**独立的双向流通道**（socket 上的帧流；HTTP/1.1 下上行与下行各占一条连接，或在一条连接上做明确的长度前缀分帧——由 A12b spec 定），承载 `session.shellStart/shellInput/shellEnd` 与 `shell.output`，capability `shell.session`，属于**协议 bump**（A12b）。
- 用户侧入口（REPL/TUI 的 shell 面板、`pigo shell` 连接常驻 host）明确属于交付范围。

#### 4.9.5 用户与 agent 共享同一个接口

- 用户通过 REPL / TUI / `pigo shell`，agent 通过 bash 工具 / `pigo` 绝对入口，使用同一套命令、同一份内核状态；
- 区别在 `Principal` 与审计的 `actor` 字段；权限按 Principal 判定，不按"入口"判定；
- **用户 Principal 的推导**：本地模式 = `user:local`（拥有本进程的全部权限，等价今天的本地 owner）；serve 模式 = `hostmanager.Principal`（socket 连接的 `Identity` 即连接 id 且 `InvokeAll: true`，`principal.go:88-105`；HTTP 侧是 token 身份）。既有 `CwdAllow`/`InvokeAllow` 是 **ProtocolCapability 层**的限制，与 `Permission` 是 AND 关系：一个 `pigo exec` 请求既要过 `InvokeAllow`，也要过 `Permission`。
- **Actor 经上下文传递**：`sessionshell.RunOptions` 新增 `Actor`（opaque `any`，`sessionshell` 不解释、`kernelshell` 解释）；**不能**从 `Invocation.Env` 读取（脚本可伪造环境变量）。
- **shell 状态按 Principal 隔离**：今天 `/sh` 与 bash 工具共用同一个 `*Shell`，agent 植入的 `git()` 函数或 `PATH` 变量会在用户的 Principal 下执行，且 `runSem` 容量为 1——长命令会阻塞用户的交互 shell。目标：**每个 Principal 一个 shell 实例**，用户 shell 与 agent shell 不共享变量/函数/别名/cwd。实现：会话创建时从 **pristine baseline**（`config.NewSession` 刚建好、尚未执行任何命令的 shell）分别为用户与 agent `New()`（或对 baseline `Shell.Fork`，`shell.go:275`；**不**从对方已执行过命令的实例 fork——`Fork` 是快照继承，`Subshell()` 会复制 `Funcs`/alias，`interp/api.go:1432` 起），各自持有 `runSem`。会话的"committed 状态"按 Principal 分别记录。`pigo shell` 附着到**用户 Principal 的 shell**；`pigo exec <pid>` 在目标会话的 **agent shell** 里以调用方 Actor 执行（它本来就是 agent 的身份）。

### 4.10 Principal、权限与审计

**Principal（主体）**：`{Kind: user|agent|plugin|scheduler|system, ID, Namespace?}`。
- 用户 = 本地模式 `user:local`；serve 模式经 `hostmanager` 认证后的身份（复用现有 `Principal` 的角色与协议 capability）；
- agent = 一个 Session 的创建者委托，**衰减继承**：子 Session 继承创建者的 `Permission` 规则中 `Effect=allow` 的部分（deny 不继承，因为 deny 本来就是全局判定），**不继承** `user` 的管理类 op（`config:*`、`agent:*`、`mcp:*`、`plugin:*`、`program:*`、`group:create`、`session:spawn`）除非显式规则；并受配额与命名空间限制；
- scheduler = Program 的 `Policy.actor`（每次触发重新求值）；
- plugin = 扩展进程身份（`plugin:<name>`），权限来自其 manifest 声明的 ops 并经 Authorizer 判定。

**Grant / Lease**：`hostmanager` 的 `lease` 是"连接对会话的持有"（既有概念，不变）；`Grant` 是"一次授权"（例如 `always` 批准会话级信任），生命周期与会话绑定，`ClearSessionGrants` 可清除（既有概念）。

**Permission（结构化授权规则）**：

```
Permission{
  Principal  string   // "<kind>:<id>"，如 "agent:<session-id>"、"user:local"、"plugin:knowledge"
  Namespace  string   // "*" | "<ns-id>"
  Rule       string   // "<kind>:<id>:<op>"，id 用 '*' 表示任意
  Effect     allow | deny
}
```

- **匹配键**是六元组 `(Principal, Namespace, Kind, ID, Op, Effect)`；**规则本身**是结构化字段，不是字符串的一段。
- **canonical 字符串形式**（给配置、日志、shell 与 wire 用，**可完整往返**）：`<effect>|<principal>|<namespace>|<kind>:<id>:<op>`；各段用 `|` 分隔，**段内**的 `|`、`:`、`\` 用 `\` 转义（`\|`、`\:`、`\\`）。含冒号的 ID（如 MCP URI `file:///a.txt`）可无歧义表达：`allow|user:me|default|mcp.fs:file\:///a.txt:read`。
- **示例**：
  - `allow|agent:*|default|fs-view:*:read`
  - `allow|agent:*|default|mailbox:*:write`
  - `allow|user:*|*|group:*:create`、`allow|user:*|*|session:*:spawn`
  - `deny|agent:*|prod|provider:*:call`（配额另由 `Quota` 字段约束）
- **规则来源与合并**：规则集合 = host 规则 ∪ namespace 规则 ∪ session 规则（grant）。**deny 优先**：任一来源的 `deny` 匹配 → 拒绝，namespace 不能放宽 host 的 deny；否则任一 `allow` 匹配 → 允许；否则进入判定顺序的交互路径。

**与协议 capability 的区分**：
- **ProtocolCapability**（`hostapi` 既有）：`invoke`、`shell`、`history.page`、`models.fetch`、`tools.attach`、`observer`…… 描述"这条连接允许调用哪些 RPC/能力"；
- **Permission**（本白皮书）：描述"这个主体对哪个资源做哪个操作"。
- 两者是**AND**关系：一个 RPC 请求先过协议 capability，再对其中涉及的内核操作过 Permission。命名上禁止复用 "capability" 一词指代后者。

**判定顺序**（`denySideEffects` 置于一切之前——第三轮评审指出 v0.3 的顺序允许"显式 allow 绕过只读模式"）：

```
0. 会话为 denySideEffects 且 op 为 write/side_effect → 拒绝（最高优先级，不可被任何规则覆盖）
1. 规则求值（host ∪ namespace ∪ session；deny 优先）：deny → 拒绝；allow → 允许
2. 未命中规则时：op 只读 → 允许。**这是"默认拒绝"的显式例外**：读操作默认开放、写与 `side_effect` 默认 fail-closed（第 0/5/6 步），且未声明类别的 op 一律 `side_effect`——所以"默认拒绝"精确含义是"默认拒绝副作用"，不是"默认拒绝一切"
3. op 为 session 级编排（`kill`/`wait`/`inspect`/`attach` 本会话派生的子 Session、读本会话状态）且 Principal 为其创建者 → 允许。**`create` 不在此列**：派生子 Session 一律先过 `SpawnAdmission`（配额、`session:spawn` 规则、`AllowedSpawn`），第 3 步不能成为绕过准入的默认通道
4. 持久信任（trust.json）且 op 被配置为 inherit-session-trust → 允许
5. 向 owner 发起反向请求（permission.request）→ 允许/拒绝
6. 无 approver / 超时 / 取消 → 拒绝（fail-closed）
```

**默认值**：
- 内核 op **默认不继承 `sessionTrusted`**（否则 `/trust` 后一次 bash 批准仍等于全开）；必须显式配置 `inherit-session-trust` 才继承（第 4 步）。
- `denySideEffects` 会话内所有写操作被拒（第 0 步），**包括被显式 allow 的操作**——只读模式是运行模式，不是一条规则。
- 无 approver 的场景（headless、sub-session、Program 触发）在第 6 步 fail-closed：**这些场景必须靠规则运行**，不能靠交互批准；`pigo program add` 与 `session create` 的文档要明示"子会话没有 approver，请预先配置规则"。

**未分类默认**：任何未声明权限类别的扩展/子命令一律 `side_effect`（沿用 `toolsafety.ToolSafetyOf` 的 fail-closed 基线，扩展到扩展层）。

**命令内批准通道**：`Authorizer.Authorize(ctx, actor, op) (Decision, error)`，`Decision ∈ {Allow, Deny, Ask}`；`Ask` 时 `kernelshell` 通过注入的 `Approver` 回调（复用 `agenthost` 的 `permission.request` 反向请求与 `Prompter` 通道）阻塞等待或立即拒绝（若上下文无 approver）。§5.3 的 `Policy` 类型即 `Authorize` 的适配（返回 `error`，`Ask` 由 `kernelshell` 内部经 `Approver` 处理后再决定返回）。
- 一次 bash 工具的批准（`always` 粒度）缓存范围 = 该**会话 + 该 Operation**（不是该扩展名）；缓存键含 `(session, principal, namespace, kind, id, op)`，`ClearSessionGrants` 清空；
- 命令被拒绝后的行为：该子命令退出码 126、stderr 写原因、整个脚本继续/终止由 shell 语义决定（与 `set -e` 一致），不中止 bash 工具本身；审计记录带 `bash_tool_call_id` 关联；
- 后台任务（`bash_id`）的身份快照：启动时记录 `Actor`/`Principal`/`Namespace`；**规则变化对运行中的命令不生效**（与 Unix 一致），但 `kill <cmd-id>` 随时可用；Program 的 actor 在**每次触发**时重新求值（§4.7）。

**Spawn 准入（进程启动面的统一门）**：所有能启动进程的路径——会话 shell 的外部命令、`session create`、`group run`、`program add` 触发、`mcp add` 启动 stdio server、插件启用、`task mode=process` 子 agent、hooks、compaction trigger——都经 `kernelapi.SpawnAdmission.Check(actor, spec)`：
- 检查项：`Principal` 的 `session:spawn`/`mcp:*:write` 等 op 授权；`Namespace.AllowedSpawn`；`Namespace.AllowedExec`（外部程序名 glob；空 = 不允许）；配额（并发、深度、速率、token 预算）；
- 实现位置：会话 shell 在 `execMiddleware`；MCP/plugin/sub-agent 在 `jsonrpc` 之上的一层 `SpawnAdmission` 包装（`jsonrpc/transport.go:86` 的 `exec.Command` 改为经注入的 `CommandBuilder`）；hooks/compaction trigger 同样经注入的 `CommandBuilder`；
- **这是 A5 的内容，但 A4/A6c 以它为前置**（§9）：先开门再装锁不可接受。

**审计**：每次资源操作与每次进程启动写一条记录（时间、actor、Principal、Namespace、资源/程序、操作、结果、耗时、脱敏参数）。脱敏：凭据、prompt 正文、文件内容、命令行中的 token 形参数不落原文；保留期按命名空间配置（默认内存环形缓冲，可配 JSONL 落盘）；追加写、不覆盖。审计是内核属性，`pigo ps`/`inspect`/`audit query`/`program history` 读它。

---

## 5. 架构与接口草图

### 5.1 包布局与依赖（可编译的单向图）

```
internal/agentcore            （叶子，不变：消息、事件、内容块、ToolSafety 等）
internal/instruction          ← 新：叶子（只依赖标准库）；Instruction 值对象、Kind 常量、Sink 接口
internal/kernelapi            ← 新：纯契约（只依赖 agentcore + standard 库）
   Resource/Descriptor/Handle 接口、Kind/Scope、Registry 接口、
   Kernel 接口、Authorizer 接口、Operation、Principal、Permission(结构化)、
   SessionSource / RunSource / CommandSource（进程表三行的来源接口）、
   SessionSpawner（Spawn 的事务接口）、SpawnAdmission、CommandBuilder
internal/kernel               ← 新：实现（依赖 kernelapi、agentcore、session、memory、mcp、plugin、...）
   registry、process table（Session 行来自 SessionSource）、namespace、group、program、audit、
   session registry（本地模式的 Session 权威）、spawn admission
internal/kernelshell          ← 新：适配器（依赖 kernelapi、sessionshell）
   Extension 实现（pigo 命令树）、CallHandler 保留名重写、per-op Authorizer 注入、help/which 生成
internal/sessionshell         （叶子不变：不 import kernel*；新增 CallRewrite、ReservedFuncNames、Actor、FS 策略钩子）
internal/agenthost            （会话内核；import kernelapi + instruction；不再 import cli/run|headless|ui）
internal/hostmanager          （控制面；import kernelapi + agenthost；serve 模式实现 SessionSource/SessionSpawner；不 import kernel 实现）
internal/cli/run              （装配器：组装 kernel 与会话；本地模式驱动 SessionRegistry；不拥有资源生命周期）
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

**三条边界规则**：

1. **`agenthost` 与 `kernel` 的关系**：`agenthost` **只 import `kernelapi`**，不 import `kernel` 实现。`kernel` 实现由 `cli/run`（或 `cmd/pigo`）装配并作为 `kernelapi.Kernel` 接口注入；`agenthost` 持有接口引用。`hostmanager` 同理只持有 `kernelapi` 接口。
2. **`agenttool` 不调内核**：工具本身（如 `task`、`schedule`、`memory_search`）保持纯工具语义；内核的进程/调度/资源操作用户面走 shell（`kernelshell`）与 wire，不经 toolcall 反向调内核。"内核调用工具"的边也不存在——`Spawn` 走 `SessionSpawner`，不调用 `AgentTool.Execute`。若未来某个工具需要读取内核事实（如 `ps` 工具），它通过 `agentcore.AgentContext` 上注入的**回调值**（非内核类型），由 `cli/run` 装配。
3. **`scheduler` 不是 Kind**：调度表属于 `ProgramManager` 内核对象；`kernelapi.Kernel` 暴露 `Programs() ProgramManager`。

**必须切断的逆向边（迁移第一项，且加 import guard 测试）**：
1. `agenthost → cli/run`、`cli/headless`、`cli/ui`、`cli/status`、`cli/perfcmd`、`cli/memstatus`。拆法按符号类分：`run.Env`/`run.Option` → `kernelapi` 的装配接口 + 由 `cli/run` 注入实现；`run.CompactionPlan`/`PlanCompaction`/`WithContextWindow` → 归 `compaction` 包（`agenthost` 直接 import `compaction`，它已是 `agenthost` 的依赖）；`run.Reloader`/`ReloadSettings`/`ResolveHookSet`/`HookDeps` → 归 `hooks` 包或新建 `internal/reload`；`*FromTools`/`TodoReminders` → 由 A2/A11 的 Registry 解析替代；`StatusReport`/`MemoryReport` 渲染器改为注入的 `ReportRenderer`。
2. `hostmanager → cli/run`：`prodFactory` 改为由 `cli/run` 在启动时注入 `SpecFactory`（`hostmanager.NewProdFactory` 移到 `cli/run` 或由 `cmd/pigo` 装配），manager 本身不 import run。
3. 禁止 `kernel → runtime`、`runtime → kernel`、`agenttool → kernel`、`sessionshell → kernel`、`agenthost → kernel`、`hostmanager → kernel`、`kernel → agenttool` 等边（import guard 断言在 `internal/kernel/layers_test.go` 与现有 TUI `layers_test.go` 同风格）。

**Session 生命周期事务**：事务 owner 在两种模式下不同，但顺序相同：`reserve → cli/run 装配（含内核 Register 该会话的句柄）→ register → 失败则回滚（调用 kernel.Release(session)）→ resume → idle-TTL close`。
- serve 模式：owner 是 `hostmanager`（`ids.go:166-203` 的 `sessionConfig`、`ops.go` 的 `claimOwner`、`session.go` 的 `OwnerLease`/`becomeOwnerless`、`manager.go:826-829` 的 idle TTL）。
- 本地模式：owner 是 `cli/run` 驱动的 `kernel.SessionRegistry`（新建；REPL/TUI/headless/acp 经 `SessionSpawner` 调用）。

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
    Call(ctx context.Context, actor Actor, op Operation, args json.RawMessage) (json.RawMessage, error) // 每次 Call 再鉴权
    Close(ctx context.Context) error                                                                   // 幂等，refcount--
}

// SessionSource 是事务 owner 对内核暴露的会话投影。内核不缓存副本，ps/inspect 每次读当前值。
// 本地模式由 kernel.SessionRegistry 实现，serve 模式由 hostmanager 实现。
type SessionSource interface {
    Sessions() []SessionInfo
    Session(id string) (SessionInfo, bool)
    Close(ctx context.Context, actor Actor, id string) error
}

// SessionSpawner 是 Spawn 的事务面：准入在内核（SpawnAdmission），创建经事务 owner。
type SessionSpawner interface {
    Spawn(ctx context.Context, actor Actor, spec SessionSpec) (SessionInfo, error)
}

// RunSource / CommandSource 是 Run 与 Command 行的上报接口（agenthost / sessionshell 实现）。
// 读方法供 ps/inspect 每次取当前值；上报与信号方法是内核写路径的显式入口（不经缓存）。
type RunSource interface {
    Runs() []RunInfo
    Run(id string) (RunInfo, bool)
    Report(start RunInfo)                 // Run 开始时上报
    Remove(id string)                     // settle 时移除（历史在审计）
    Cancel(ctx context.Context, actor Actor, id string) error
}
type CommandSource interface {
    Commands() []CommandInfo
    Command(id string) (CommandInfo, bool)
    Report(start CommandInfo)
    Remove(id string)                     // 退出时移除
    Kill(ctx context.Context, actor Actor, id string) error   // 需给 BashJobStore 补 Kill(id)（今天只有 KillAll，bash_background.go:315）
}

type ProcessTable interface {
    Get(id string) (Process, bool)
    List(ProcessFilter) []ProcessInfo
    Signal(ctx context.Context, actor Actor, id string, sig Signal) error // session→SessionSource.Close，run→agenthost.Cancel，command→shell kill
    // Spawn 不在这里：进程派生统一经 SessionSpawner.Spawn + SpawnAdmission。
}

// SpawnAdmission 是所有进程启动路径的统一门（会话 shell、session create、group run、
// program 触发、mcp/plugin 启动、task mode=process、hooks、compaction trigger）。
type SpawnAdmission interface {
    Check(ctx context.Context, actor Actor, spec SpawnSpec) error
}

// CommandBuilder 把"启动一个外部进程"抽象为可注入的点，jsonrpc/hooks/compaction 经它启动。
type CommandBuilder interface {
    Build(ctx context.Context, actor Actor, name string, args []string, opts SpawnOpts) (*exec.Cmd, error)
}

type Kernel interface {
    Registry() Registry
    Processes() ProcessTable
    Namespaces() NamespaceManager
    Groups() GroupManager
    Programs() ProgramManager
    Authorize(ctx context.Context, actor Actor, op Operation) (Decision, error) // §4.10
    Admission() SpawnAdmission
    Audit() AuditQuery
}
```

### 5.3 Shell 扩展接口（保持 `sessionshell` 是叶子）

`kernelshell` 依赖 `kernelapi` + `sessionshell`；`sessionshell` **不** import 任何 pigo 包。策略判定与调用拦截通过**注入的回调/接口**，不通过 import：

```go
// sessionshell（叶子）新增：可选元数据接口 + 注入式授权钩子 + CallHandler 重写点 + 保留名
type Extension interface {
    Name() string
    Run(ctx context.Context, inv Invocation) error
}
type Documented interface {
    Synopsis() string
    Subcommands() []string
}
// 授权通过构造参数注入。Policy 是 Authorizer.Authorize 的适配：Ask 由 kernelshell 经 Approver 处理后再返回。
type Policy func(ctx context.Context, actor Actor, op string) error
type Actor = any        // sessionshell 不解释；kernelshell 断言为它自己的类型
// options 新增：
//   Options.CallRewrite     func(args []string) ([]string, error)   // interp.CallHandler 注入（保留名重写）
//   Options.ReservedFuncNames []string                             // parseProgram AST 守卫：拒绝保留名的 funcdef
//   Options.ReservedExecNames  []string                            // execMiddleware 对外部启动的保留名拒绝（126，按解析后 basename）
//   Options.SafeAliases       bool                                 // 禁用 interp.Interactive(true)，由 sessionshell 自持 alias 表（定义时拒绝保留名）
//   RunOptions.Actor        Actor                                  // 经 ctx/参数传递，不从 Env 读
//   Options.PrincipalIsolation bool                                // 按 Actor 分离 shell 状态（从 pristine baseline New/Fork）
func (s *Shell) SetExtensionPolicy(p Policy)
```

`kernelshell` 实现的 `pigo` 命令树：每个子命令声明自己的 `Operation`（结构化 `kind/id/op`）；`CallRewrite` 把 `pigo <sub>` 重写为内部 token（§4.9.2 第 1 层），`Policy` 按子命令的 `Operation` 判定并写审计；`ReservedFuncNames` 驱动 AST 守卫与每条命令前的清除；`ReservedExecNames` 驱动 `execMiddleware` 的 126 拒绝。

**对 sessionshell 的最小改动（A6a 的一部分，见 §9）**：加 `Documented` 可选接口、`SetExtensionPolicy`、`Options.CallRewrite`、`Options.ReservedFuncNames`、`Options.ReservedExecNames`、`RunOptions.Actor`、按 Actor 分离状态；加 FS 策略钩子（`interp` 的 `OpenHandler/ReadDirHandler/StatHandler/AccessHandler/ProcSubstHandler`，干净注入点，见 `mvdan.cc/sh/v3/interp/api.go` 与 `handler.go:32-73`）以及**自建 coreutils 中间件**（§8.2 漏洞 3）；不改 `Extension` 的 `Name`/`Run` 签名。

---

## 6. 生命周期、权威与持久化

### 6.1 权威与身份矩阵

| 对象 | 唯一 owner | 身份 | 持久化 | 关闭/回收 | 谁可创建 |
|---|---|---|---|---|---|
| Session | **事务 owner**：本地 `kernel.SessionRegistry`；serve `hostmanager.Manager`（会话表 + `Lease`/`OwnerLease` + idle TTL） | `SessionID`（`session.NewID`） | JSONL 会话文件 + 墓碑 | 显式 close 或空闲 TTL（serve 模式） | Principal（需 `session:spawn`，经 `SessionSpawner` + `SpawnAdmission`） |
| Run | 所属 Session（`agenthost`，经 `RunSource` 上报） | `RunID` | 内存（可选审计） | settle 即结束 | Session 自身 / Scheduler |
| Command | 所属 Session（`sessionshell` + `BashJobStore`，经 `CommandSource` 上报） | `CommandID` | 内存（输出可落盘） | 退出或 kill | Session（shell 调用，经 `execMiddleware` 准入） |
| Resource 实例 | Kernel Registry | `Kind:ID` | 取决于 Kind（`memory` 落盘、`mailbox` 落盘、`fs-view` 无状态） | refcount 0 按 scope | Kernel 内置 / 扩展注册 |
| Namespace | Kernel | `Name` | 配置落盘（`config.json` 或专用文件） | 空成员且显式删除 | Principal（需 `namespace:admin`） |
| Group | Kernel | `GroupID` | 落盘（组成员与策略；重启后成员为 exited 墓碑） | 显式删除 / 成员全退出且无 Owner | Principal（需 `group:create`） |
| Program | Kernel `ProgramManager` | `ProgramID` | **必须落盘**（重启恢复） | 显式删除 | Principal（需 `program:create`） |
| Mailbox | Kernel（归属 Session） | `MailboxID` | 落盘（会话文件或独立） | 随 Session 关闭 | Kernel（随 Session） |
| Grant | Authorizer（会话绑定，`alwaysApproved` 已有） | 会话 + Operation | 内存 | `ClearSessionGrants` | Authorizer |
| Instruction | `runtime` 产生，`agenthost` 环形缓冲持有 | `(RunID, Seq)` 定位键 | **不持久化** | Run 结束即丢；环形缓冲淘汰 | `runtime.runLoop` |
| Audit | Kernel | 追加序号 | 内存环形缓冲（默认）或 JSONL（可配） | 按保留期 | — |

> 注：矩阵中的 `Grant`、`Instruction`、`Audit` 三行是**机制/观测类**条目（§4 把它们归为权威层机制或观测数据，不是一等公民），列出只为说明其生命周期与持久化；一等公民仍是 8 个。

**Session 权威的拍板**：不存在"内核进程表 vs hostmanager"的双权威——进程表的 Session 行**永远是**`SessionSource` 的只读投影；`SessionSource` 的实现者在本地模式是 `SessionRegistry`、在 serve 模式是 `hostmanager`，两者都只通过 `SessionSpawner`/`Close` 写入。A4 验收："投影即真相"（§9）。

### 6.2 重启与墓碑语义

| 对象 | host 重启后 |
|---|---|
| Session | 可 `resume`（JSONL 在盘）；未关闭的会话显示为 `exited(restart)` 墓碑，不自动恢复执行 |
| Run | 视为 `failed(cancelled by restart)`；有检查点的（未来）另议 |
| Command | 视为 `exited`；后台任务输出按 JobStore 持久策略 |
| Program | **从盘恢复调度表**；错过的触发按 `Policy.catchUp`（默认 `skip`，可配 `once`） |
| Mailbox | **从盘恢复**未读消息 |
| Group | 从持久描述恢复；成员均为 `exited` 墓碑，需 `group run` 重新派发 |
| Instruction | **不恢复**（内存环形缓冲，重启即丢——观测数据，不是状态） |
| Audit | 内存环形缓冲（默认）或 JSONL（可配），重启按配置决定是否续写 |

### 6.3 资源生命周期

- `Kernel` 持有 refcount；`Open` +1，`Close` -1；零引用按 `Scope` 回收或留池（host 级常驻、session 级随 Session 关闭）。
- 重装配（`/reload`、`/new`）**重新解析视图**，不替换资源实例；实例 `version` 递增可检测（修复 `reload.go` 直接赋值）。
- 共享策略：`provider`、`trust`、`memory` 目录、`plugin` 进程、`mcp` 连接 → 明确按宿主共享（一个实例多个引用）；`toolset`、`fs-view`、`mailbox` → 会话私有；`Namespace` 可覆盖。`shell` 不是资源 Kind（§4.2），是会话的通道。任何例外必须写进 KindSpec。

### 6.4 内存型资源在 namespace 化时的迁移

- `memory` 在 A2 时以 `scope=host` 注册（`memory:<host>`），底层仍是 `MemoryDir()` 下的现有 SQLite 文件；
- A5 引入 namespace 后，`memory` Kind 迁为 `memory:<ns>`：**按 `MemoryDir()/<ns>/` 子目录重键**（`default` 子目录指向现有文件；避免给现有库加列回填）。具体在 A5 的 spec 中定，**A2 的验收不依赖此迁移**（A2 只做 host 级注册）。

---

## 7. 扩展模型（独立二进制 / shell 脚本）

### 7.1 两种形态（三种宿主）

| 形态 | 协议 | 适用 | 语言 | 信任等级 |
|---|---|---|---|---|
| **进程插件** | stdio JSON-RPC 2.0（复用 `internal/jsonrpc`） | 持续状态、复杂逻辑、资源种类 | 任意（推荐 Go 单二进制） | 需显式启用（`plugins.enable`）；启动经 `SpawnAdmission`；权限由其 manifest 声明后经 Authorizer 判定 |
| **Shell 扩展** | 可执行文件 + 约定环境变量与 stdio + 退出码 | 轻量、面向文件系统 | Bash / 任意脚本 | 默认 `side_effect`；**经 `execMiddleware` 以 OS 用户权限运行，无隔离能力** |
| **pi 扩展（既有）** | `internal/pihost` 嵌入的 Node 宿主（`pihost.mjs`）运行真实 pi extensions | 兼容 pi 生态 | JS（仅此一处，既有） | 沿用现有开关；**不**作为新的资源种类宿主，不扩大 JS 面积 |

`internal/plugin` 现有协议（`internal/plugin/manifest.go`）：`initialize` 握手返回 `Manifest{Name, Version, Tools[], Commands[], Events[]}`；`tools/call`、`commands/call`、`event` 通知、`shutdown`。本白皮书扩展它：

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
      "paths": ["${namespace.root}/knowledge/**"],   // OS 文件系统触碰声明；与 fs-view 求交
      "ops": {
        "list":   { "class": "read",  "request": {...}, "response": {...} },
        "get":    { "class": "read",  "request": {...}, "response": {...} },
        "search": { "class": "read",  "request": {...}, "response": {...} },
        "set":    { "class": "write", "request": {...}, "response": {...} },
        "delete": { "class": "write", "request": {...}, "response": {...} }
      }
    }
  ]
}
```

**`protocolVersion` 的语义**：
- 当前内核支持的协议版本集合 = `{2}`（v1 = 现有 `Manifest` 无 `resources` 字段；v2 = 本白皮书）。**旧插件（无 `protocolVersion` 字段）按 v1 处理**，只注册 tools/commands/events；
- 握手时 host 校验：`protocolVersion` 不在集合内 → 拒绝该插件并 `diag.Diagf` 记录（不静默降级）；`protocolVersion` 缺失 → v1；
- 标准错误码：`unsupported_protocol_version`；`resources/*` 的请求带 `requestId`，取消通知 `resources/cancel {requestId}`；`resources/call` 超时/输出上限由 host 强制（插件协议有自己的版本集合，与 `hostapi` 的 `CheckProtocolVersion` 只接受 v2 无关）。

新增 RPC：`resources/open {kind,name,scope,actor}` → `{handle}`；`resources/call {handle, op, args, requestId}` → `{result, isError}`；`resources/close`；`resources/describe`；`resources/cancel`。**wire 上的句柄**：`handle` 是连接级opaque 字符串，映射表由内核持有（`connection → plugin → handle`）；断连时内核对该连接的所有句柄发 `close`；在途 `resources/call` 的 ctx 取消 → 内核发 `resources/cancel`。

### 7.2 标准外壳（防止每插件一套协议）

- 统一 `ResourceCall` envelope：`{requestId, op, args, actor, namespace}`；统一错误分类（`not_found` / `denied` / `invalid_args` / `unavailable` / `internal`）；统一 `list` 返回 `{items: [...], next: token}`；
- **封闭核心 op 集**：核心 op = `open | close | describe | list | get | set | search | delete`（只读的 `list/get/search/describe` 与写入的 `set/delete` 分类固定）。插件**可以**声明自定义 op，但必须在 `ops` 里显式给出 `class: read|write`，未知 op 一律按 `write`（`side_effect`）处理；`pigo resource <kind> <op>` 只路由已声明的 op；
- `kind` 以 `<plugin>.<kind>` 命名，避免命名冲突；自动生成的 shell 命令为 `pigo resource <kind> <op> ...`（通用入口），特定 kind 可再提供薄封装；
- **`paths` 声明与求交**：触碰 OS 文件系统的 Kind 必须声明 `paths`（glob，可用 `${namespace.root}`）；内核在 `Open` 时把它与该 namespace 的 `fs-view` **求交**，交集为空则拒绝；插件进程本身仍以 OS 用户权限运行，`paths` 是**授权契约**而非沙箱——违反契约的插件经审计可追溯；
- **知识对象**（诉求 5）：`knowledge:<ns>:<name>` 是集合，条目有 `<entry-id>` 与版本；`get`/`set`/`delete` 寻址条目，`search` 走插件自己的索引；ACL 由内核 `Permission` 按 `<plugin>.knowledge:<name>:<op>` 判定，插件不自己管权限；
- 扩展能力的**权限由 ops 推导**为 `Permission`（`<plugin>.<kind>:*:<op>`），不做"插件自报 read-only 即信任"（`class` 只决定 op 的读写分类，授权仍由 Authorizer）；
- **一致性测试套件**：提供一个共享的 `plugin` 协议测试包（Go 库 + 示例），插件作者跑一遍即可验证 envelope/错误分类/取消/版本协商/paths 求交。

### 7.3 与 MCP 资源模型的关系

`internal/mcp/resources.go` 把 MCP `resources/list|read` 包装成 `mcp_*` 工具，这些工具是 `internal/mcp` 包内的具体类型，**没有实现 `Safety()`**，且 `toolsafety.ToolSafetyOf` 只信任 `agenttool`/`runtime` 包内的类型（`internal/toolsafety/safety.go:31-46`）→ 按 fail-closed 被当 `side_effect`。"改 `mcp_*` 工具为 `read_only`（经 `Safety()` 声明）"在现有 fail-closed 规则下不可行（除非放宽包白名单）。处理：

- **承认重叠**：stdio JSON-RPC + 握手 + JSON Schema + open/call/close 与 MCP resources 相似；
- **不复用 MCP 作为内核资源协议的三个理由**：(a) MCP 没有 `namespace` 作用域与内核级 policy 挂载；(b) MCP 的句柄生命周期由 server 控制，内核无法引用计数与审计；(c) 内核需要把同一资源暴露给 shell/tool/wire 三条入口，需要统一的 Permission 串与 `Origin` 语义。
- **映射而非重复**：MCP server 声明的 resources 作为**内核的一个 Kind 适配器**注册（`kind = "mcp.<server>"`，ops = `list`/`read`，`class: read`），经内核 `Authorizer` 获得权限（不依赖 `toolsafety` 的白名单）；shell 侧由 `pigo resource mcp.<server> list|read` 暴露；
- **`mcp_*` 工具的分类**：**保持 fail-closed 为 `side_effect`**（不改 `toolsafety` 白名单）。`mcp_*` 工具与 Kind 适配器可并存到 A11 收尾（届时评估是否让 `mcp_*` 工具改走内核 Kind）。
- **MCP server 的启动**是进程启动面的一部分：`mcp add <name> --command CMD` 经保留命令 + `SpawnAdmission`（§4.9.3、§4.10）。
- 保留 MCP 的 prompts 与 tools 路径不变。

### 7.4 语言约束

- Go：内核、内置资源、宿主、shell 解释器；
- 扩展：独立二进制（推荐 Go）或 shell 脚本；
- 不引入 JS 引擎（moejs/yaegi/otto）作为扩展运行时；pigorc 的 Bash DSL 已覆盖"配置即脚本"，扩展行为通过进程边界隔离；既有 `internal/pihost` 的 Node 宿主只服务 pi 生态兼容，不扩大；
- 若需要同进程扩展，优先编译期注册（`init` 注册表），而非嵌入脚本引擎。

---

## 8. 安全模型

### 8.1 边界

| 边界 | 语义 |
|---|---|
| 进程边界 | 扩展是独立进程，崩溃/挂起隔离；**不是权限隔离**（仍继承 OS 用户权限） |
| 资源边界 | 每个资源有 scope；跨作用域访问必须显式解析；解析失败 fail-closed |
| 权限边界 | `(Principal, Namespace, 资源, 操作, Effect)` 判定；deny 与只读模式最高；默认拒绝 |
| 启动边界 | 任何进程启动经 `SpawnAdmission`；外部程序受 `AllowedExec` 白名单（白名单不是沙箱） |
| 审计边界 | 写入/副作用操作与进程启动留痕（脱敏 + 保留策略） |

### 8.2 shell 作为攻击面（八条，每条附机制与测试）

**漏洞 1：批准一次 bash 工具即可触达全部内核命令。**
模型发起一次 `bash`（`side_effect`，批准一次）后，可在 shell 里 `pigo session create`、`pigo mail send`、`pigo group run`、`pigo program add`。
**修复**：
- `kernelshell` 的每个子命令在**执行时**向注入的 `Policy` 请求授权；授权单位是该子命令声明的 `Operation`；
- bash 工具的一次批准覆盖的只是"运行 shell 命令"这一事实，内核命令的 `side_effect` 仍需按操作判定；**内核 op 默认不继承 `sessionTrusted`**；`denySideEffects` 会话内内核写操作同样被拒（判定顺序第 0 步）；
- 一次批准（`always` 粒度）的缓存键 = `(session, principal, namespace, kind, id, op)`，`ClearSessionGrants` 清空；mid-command 的 `Ask` 复用 `permission.request`（无 approver 则直接拒绝）；拒绝时该子命令退出码 126，脚本继续/终止遵循 `set -e`；后台任务启动时快照 `Actor`/`Principal`/`Namespace`；
- 远程场景：`--http-invoke-allow` 的第一 token 白名单与 `shell` capability 的 AND 门继续保留，不得把"白名单命中 `/sh`"当作"允许其中的所有内核命令"；
- 现状缺口：`agenttool/bash_tool.go:241/415-427` 与 `agenthost/commands_shell.go:53-57` 都从 `context.Background()` 派生、`sessionshell.Invocation` 无 `Actor`——A3 必须先补 `RunOptions.Actor` 与调用链透传（验收项）。

**漏洞 2：用户函数/别名 shadow 内核命令可绕权限与审计。**
探针证实：`alias pigo=...`、`pigo() {...}`、`eval 'pigo() {...}'`、`eval '__pigo_kernel__() {...}'` 在 v0.3 的三层机制下**全部劫持成功**（§11.4）。
**修复（§4.9.2 四层）**：`CallHandler` 重写到**不可作函数名的 NUL token**（主，对函数劫持有效）→ **禁用上游 alias 展开、自实现安全 alias 表**（定义时拒绝保留名；上游无 pre-expansion 钩子，同一 Run 内的 alias 不能靠"每条命令前清除"覆盖——第四轮探针证实）→ `execMiddleware` 对保留名的外部启动返回 126（按解析后 basename，覆盖 `env/timeout/nohup/xargs` 与 `/abs/pigo`）→ `parseProgram` AST 守卫（纵深）。`command` 路径双名注册；`command -p` 非法；`builtin pigo` 返回 1。测试表见 §4.9.2。**不**使用任何合法标识符作为重写目标。

**漏洞 3：跨 namespace 文件读取（视图隔离是纸面的）。**
turtle coreutils 走 `fsx.SystemFS`，interp 的 `Open/ReadDir/Stat/Access` 是另一条路径，外部进程直接打真实 FS。仅做内核 `fs-view` 资源，无法阻止 `cat ../other-ns/memory/*.db`、`<` 重定向、`grep`。
**修复（可行性结论与代价）**：
- **interp 路径（可行，干净注入点）**：`interp.OpenHandler`、`ReadDirHandler`/`ReadDirHandler2`、`StatHandler`、`AccessHandler`、`ProcSubstHandler` 都是 `interp.RunnerOption`（`mvdan.cc/sh/v3/interp/api.go`、`handler.go:32-73`），当前 `sessionshell/shell.go:200-208` 一个都没设置。注入校验路径回调即可覆盖重定向、通配、stat、access、进程替换。代价低。
- **coreutils 路径（需自建中间件，上游无注入点）**：`shcoreutils@v0.2.2` 的 `New(opts...)` 只有 `WithPriority`（`shcoreutils/coreutils.go:268-288`）；`commandBuilders` 未导出（`:123`）；`newRuntime` 硬编码 `turtle.SystemRuntime(dir)` → `fsx.SystemFS("")`（`:339-340`）。**无法通过现有 Option 注入 FS**。方案：(a) 自建 coreutils 中间件——import 上游 98 个 `programs/*` 包的 `New(*coreutils.Runtime)` 与一个自定 `fsx.FS` 包装器（`coreutils.Runtime.FS` 是公开字段，`coreutils.go:36-50`），重建程序表，**并让 `Runtime.Exec` 先重入完整中间件链**（同时关闭漏洞 2 的嵌套路径）；(b) 向上游提 `WithFS(fsx.FS)` / `WithRuntime(...)` 并等发布；(c) argv 预检中间件——脆弱，**不推荐**。**决策：(a) 为设计答案**（它同时解决 FS 与嵌套重入两个问题），(b) 作为减负手段并行推进；**A3b 验收不接受"coreutils 未强制"的降级**——若 (a) 的最小实现（覆盖读路径全家：`cat/ls/grep/find/head/tail/sed/dd/tar/tee/readlink/cp/mv/rm/mkdir/ln/chmod` 等）未完成，A3b 不合入。重入完整链还需覆盖 `nestedBuilders` 路径（`runNested` 经 `h.exec` 再入）并设递归上限（防止自建中间件与 `Runtime.Exec` 互相重入成环）。
- **外部进程（不在进程内拦截范围）**：`execMiddleware`（`sessionshell/exec.go:23-56`）最终 `exec.CommandContext`，以 OS 用户权限运行。诚实声明："路径隔离对 interp 与 coreutils 生效；外部程序仍以 OS 用户权限运行，除非用 OS 级沙箱"；`execMiddleware` 可约束 `Dir` 与 `Env`；**`Namespace.AllowedExec []string`**（glob）由 `execMiddleware` 在 `LookPathDir` 之后、`cmd.Start` 之前校验，未列出的返回退出码 126；**空 = 不允许外部程序**（A5 起生效；A5 之前的 host 默认白名单 = 当前 PATH 上的全部可执行文件，即不改变今天的行为，但 A5 必须给出并测试 namespace 默认值）。
- **威胁模型第一条**：**若只做内核资源隔离而不做双路径强制，"命名空间视图是权限上限"不成立**。

**漏洞 4：mail 是提示注入通道。**
任意 agent/插件可向任意 mailbox 投递，并以 `UserMessage` 注入下一轮。
**修复**：授权层（`mail send` 是 `side_effect` op，经 Authorizer；发件方校验；`denySideEffects` 下禁止投递）+ 模型层围栏（系统前缀 + `Origin` 持久化 + 来源不明拒绝，§4.6）。围栏不是万能，同 ns 的恶意 agent 仍可写有说服力的文本；因此 mail 写**必须**进 Authorizer，不靠提示词。

**漏洞 5：递归派生无默认配额。**
`PIGO_MAX_SUBAGENTS` 只管 `task` 工具；shell `session create`/`group run` 不受约束。
**修复**：内核级 `Spawn` 准入（全局默认 + namespace 配额 + 派生深度上限 + 速率 + token 预算），超限返回错误；默认值必须存在（不允许"未配置 = 无限"）；**A4/A6c 以 A5 的准入为前置**。

**漏洞 6：分类粒度过粗。**
今天 `sessionshell.Extension` 只有 `Name`/`Run`，shell 扩展**没有**分类，工具分类靠 `Safety()` + `toolsafety.ToolSafetyOf`（只信任 `agenttool`/`runtime` 包，且 `mcp` 的类型一律 fail-closed）。
**修复**：`kernelshell` 的每个子命令声明 `Operation`（读/写/副作用），**未声明默认 `side_effect`**；`pigo help`/`resource describe` 输出该声明；`toolsafety` 的白名单不放宽（`mcp_*` 仍 fail-closed，§7.3）；既有 4 个扩展在 A6c 补声明。

**漏洞 7：kernel op 默认继承信任与批准通道缺失。**
若不设默认值，`/trust` 或一次 bash 批准后所有内核 op 全开；若 `Policy` 只能返回 error，命令内无法发起批准；无 approver 的场景会 fail-closed 到不可用。
**修复**：`Authorizer.Authorize` 返回 `Allow|Deny|Ask`；`Ask` 走 `permission.request`；**内核 op 默认不继承 `sessionTrusted`**；`denySideEffects` 在判定顺序第 0 步；无 approver 的场景靠规则运行，文档明示。

**漏洞 8（第四轮新增）：进程启动面与配置面绕过 shell 入口。**
"白名单为空 = 不允许外部程序"只对 `execMiddleware` 成立；MCP stdio server（`mcp add --command`）、插件、`task mode=process` 子 agent 经 `jsonrpc/transport.go:86` 的 `exec.Command` 启动；hooks（`hooks/runner.go:81`）与 compaction trigger（`compaction/trigger_command.go:113`）直接 `exec.CommandContext`。而 `mcp add`/`agent add`/`hook add` 落到**可被 shadow 的 DSL 扩展**。一次 bash 批准后仍可 `mcp add` 任意命令。
**修复**：(1) 配置写入命令化为**保留命令**并声明 `Operation`（§4.9.3）；(2) 所有进程启动路径经 `SpawnAdmission` + `CommandBuilder`（§4.10、§5.2）；(3) `mcp add --command` 的 `CMD` 在配置写入时就过 `AllowedExec`；(4) 测试：`mcp add x --command /bin/sh` 在默认 namespace 被拒；`hook add` 同理；`task mode=process` 在 `AllowedSpawn.agents=false` 时被拒。

### 8.3 沙箱现状（诚实声明）

今天 `sandbox status` 自述"不做路径限制"（`internal/cli/config/shell_extensions.go`）。本白皮书不承诺 OS 级沙箱；§8.2 漏洞 3 的 interp 路径是干净可用的一半，coreutils 路径需自建中间件（§8.2 漏洞 3 方案 a），真正的进程级隔离（chroot/namespace/seccomp/容器）留给独立设计。远程 shell 必须保持整段 `/sh` 的三重 AND 门与 `denySideEffects`。

---

## 9. 与现有 pigo 的映射与迁移路径

四波推进；每个阶段附**可达成**的验收标准；DAG 在表后。

| 阶段 | 内容 | 依赖 | 验收标准 | 对现有接口影响 |
|---|---|---|---|---|
| **A0 配置生效统一** | 把 `publishLayers` + `SetOnChange` + 细粒度重建从 `cmd/pigo` 迁入 `run`/`kernel`；host 模式也生效；**配置视图按作用域实例化**（`agent add`/`mcp add` 写入 store 后作用于该 store 所属作用域，默认本会话；跨会话/命名空间传播在 A5 定义） | — | host 模式下 `agent add`/`mcp add` 实时生效并有测试；5 个进程级单例不再作为唯一来源 | 无 |
| **A1 拆逆向依赖** | 切断 `agenthost` 对 `cli/run`、`cli/headless`、`cli/ui`、`cli/status`、`cli/perfcmd`、`cli/memstatus` 的依赖（按符号类归位：`CompactionPlan` → `compaction`、`Reloader`/`HookDeps` → `hooks`/`reload`、`Env` → `kernelapi` 装配接口）；`hostmanager → cli/run`；加 import guard 测试 | 与 A0 有代码重叠，**串行**：A0 先、A1 后 | `go list` 断言无上述边；现有测试全绿；`run.*` 符号在 `agenthost` 中归零 | `agenthost.Host` 不变 |
| **A2 资源权威最小切片（单 Kind、单反查）** | `internal/kernelapi` + `internal/kernel` 最小集：**只注册 `memory`（scope=host）一个现成 Kind**；把 `assemble.go:113` 的 `run.MemoryStoreFromTools` 反查改为从 Registry 解析；**进程内**验证 | A0, A1 | `MemoryStoreFromTools` 反查被移除并有测试；`go list` 无环；纵向场景进程内通过 | 新增 `Kernel` 访问器；Host 不变 |
| **A3 权限与 Actor 前置（Principal + 结构化 Permission + Authorizer + Actor 透传）** | `Principal` 一等化；`Permission` 结构（含 `Namespace` 字段，默认 `default`；canonical 串含 `Effect`）与 deny-overrides + `denySideEffects` 第 0 步；`Authorizer` 返回 `Allow/Deny/Ask` 接入 `Registry.Open` 与 `Handle.Call`；审计（脱敏 + 保留）；**`RunOptions.Actor` 与调用链透传**（`bash_tool.go:241/415`、`commands_shell.go:53` 从 `context.Background()` 改为透传）；Spawn 准入接口（`SpawnAdmission`/`CommandBuilder`）**定义并接入 `execMiddleware`**（默认 host 白名单 = 今天的 PATH） | A2 | 跨作用域 `Open` 被拒；`denySideEffects` 下显式 allow 的写操作被拒（第 0 步测试）；`Ask` 无 approver 即拒；**内核 op 默认不继承 `sessionTrusted`**（`/trust` 后一次 bash 批准 ≠ 任何内核写 op 放行）；**后台任务身份快照**（启动后撤销会话 grant，运行中命令不受影响但 `kill` 可用）；`Permission` canonical 串往返单测含 MCP URI 转义；审计可查；Actor 透传测试 | 新增鉴权字段；wire 兼容 |
| **A3b `fs-view` 双路径强制** | interp handlers 全量（`Open/ReadDir/Stat/Access/ProcSubst`）；**自建 coreutils 中间件**（方案 a：98 个 `programs/*` + 自定 `fsx.FS` 包装，`Runtime.Exec` 重入完整链）；并行向上游提 `WithFS` | A3 | interp 路径测试（重定向/通配/stat/access/procsubst 均被拒）；coreutils 读路径全家（`cat/ls/grep/find/head/tail/sed/dd/tar/tee/readlink/cp/mv/rm/mkdir/ln/chmod`）在越界路径上被拒；`env pigo ps` 重入后命中内核；**不接受降级** | shell 行为变化（越界路径报错） |
| **A4 统一进程表（Session 为投影）** | `SessionSource`/`RunSource`/`CommandSource` 接口；本地模式 `kernel.SessionRegistry`、serve 模式 `hostmanager` 实现 `SessionSource`/`SessionSpawner`；`ProcessTable`；**入口只经 wire**（A6b 的 `process.list/get/signal` 方法）：`ps`/`inspect`/`kill`/`wait`/`attach` 的 shell 命令在 A6c 才出现（`kernelshell` 属 A6c）。`kill`/`attach` 是**对信号与 IO 的写操作**，不是对进程表的写——进程表本身仍是只读投影；`kill <session>` 走 `SessionSource.Close`，`kill <run>` 走 `RunSource.Cancel`，`kill <command>` 走 `CommandSource.Kill`（需补 `BashJobStore.Kill(id)`）；`session create` **不在 A4** | A3, A3b | 本地与 serve 两种模式下 `ps` 均为投影（无副本、对 Session 行无写权限）；信号语义测试（session→`SessionSource.Close`，run→`RunSource.Cancel`，command→`CommandSource.Kill`）；wire 方法有验收测试；`session create` 未暴露 | 新增 wire 方法；无 shell 命令 |
| **A5 Namespace、配额与 Spawn 准入** | Namespace 视图解析 + 配额（并发、深度、速率、token）+ `AllowedExec` + `AllowedSpawn` + `namespace` 命令（经 wire，shell 在 A6c）；**`SpawnAdmission` 全路径接入**（会话 shell、`session create`、`group run`、`program`、mcp/plugin、`task mode=process`、hooks、compaction trigger、`mcp/oauth.go`、`pkgmgr/fetch.go` 经 `CommandBuilder`）；配置写入命令的 `CMD` 过 `AllowedExec`；`memory` Kind 迁到 namespace（§6.4） | A3, A3b, A4 | 两个 namespace 隔离测试——**视图隔离以 A3b 为前提**（无 A3b 不验收）；递归派生被拒；`mcp add --command` 在 `AllowedExec` 外被拒；`AllowedExec` 空 = 无外部程序（含 `task mode=process` 的默认 `os.Executable()`）；默认值测试；memory 迁移测试 | `session.create.namespace`（可选，默认 default） |
| **A6a sessionshell 最小改动** | `Documented`、`SetExtensionPolicy`、`Options.CallRewrite`（NUL token 重写）、`Options.SafeAliases`（禁用 `interp.Interactive(true)`，自持安全 alias 表，定义时拒绝保留名；盘点并迁移 pigorc 现有 alias）、`Options.ReservedFuncNames`（AST 守卫：拒绝保留名 funcdef）、`Options.ReservedExecNames`（`execMiddleware` 126，按解析后 basename）、`RunOptions.Actor`、按 Actor 分离 shell 状态（pristine baseline） | A3, A3b | §4.9.2 测试表**全部**通过（含 † 标注的、当前上游行为下会失败的行）；`mvdan/sh` 版本区间锁定测试（`call` 顺序、`CallHandler` 时序、`Reset` 不清 `Funcs`、无 pre-expansion 钩子）；Principal 隔离测试（agent 植入的函数在用户 shell 不可见；两边 `runSem` 独立） | `sessionshell` 新增可选接口/选项，向后兼容（alias 语义有变化，文档明示） |
| **A6b wire 管理面（先于 shell）** | 独立 stdlib-only wire 包：process（`process.list/get/signal`，承载 A4）、namespace/group/program/resource 的 DTO 与方法；`hostapi` 版本协商扩展（当前 `CheckProtocolVersion` 只收 v2）；capability gated | A4 | 版本协商测试（v2 + 新 capability）；DTO 与 shell 命令的双向投影测试框架就绪；`process.*` 方法端到端测试 | wire 新增方法（capability） |
| **A6c Shell ABI** | `kernelshell`：`pigo` 命令树、`help`/`which`/`--json`、`pigo call` 与工具封装；**配置面保留命令**（`pigo config/agent/mcp/plugin/hook`）+ 既有 4 扩展补 `Operation`；`pigo session create`/`group run` 暴露（此时准入已在 A5 落地）；用户侧入口（REPL/TUI 面板）；完整性双向投影测试（工具↔shell↔wire） | A5, A6a, A6b | 完整性测试通过；§4.9.2 测试表通过；`mcp add` 任意命令被拒；所有内置工具有 shell 等价 | 新命令；扩展接口兼容 |
| **A7 IPC 与 Program** | `UserMessageOrigin` 扩展 + `QueuedPrompt` 带 origin（修 `session.go:431`）；`mailbox` 资源 + `mail` 命令（授权层 + 围栏）；持久化 `Program`（cron/once/retry/catchUp）+ `ProgramManager` + `ProgramRun` 历史；serve 模式独占调度 | A4, A5, A6c | 跨会话 mail 投递与注入测试（Origin 可区分、`mail send` 经 Authorizer）；cron 重启恢复 + catchUp；`ProgramRun` 可见；撤权后触发被拒 | `session.prompt` 可选 origin（wire 兼容） |
| **A8 Group** | `Group` 内核对象 + 成员生命周期 + broadcast（`mailbox:group:<gid>`）+ coordinator 聚合 + Owner 退出语义；`pigo group run/pipe`；`task` 工具改为派发子 Session | A5, A7 | 组成员可见/可取消/可广播；聚合语义测试；Owner 会话退出后组仍可管理；配额约束 | 新命令；`task` 保留 |
| **A9 扩展资源协议** | `internal/plugin` 加 `protocolVersion`（`{2}`，缺省 v1）+ `resources` 块（含 `paths`）；`resources/open`、`resources/call`、`resources/close`、`resources/describe`、`resources/cancel`；封闭核心 op 集 + `class`；MCP resources Kind 适配器；句柄连接级映射；一致性测试套件；知识系统示例插件 | A2, A3, A5 | 知识系统示例端到端；版本协商测试；`paths` 与 `fs-view` 求交测试；崩溃/断连回收测试 | 插件协议扩展（向后兼容） |
| **A10 指令模型** | `internal/instruction` 叶子包；`runtime.runLoop` 产生指令并调用 `Sink`；`agenthost` 环形缓冲（每 Run 512，丢最旧 + `dropped`）；`pigo inspect --instructions`；不改 `AgentEvent` | A4, A6c | `inspect` 可读最近指令；队列满不阻塞（测试）；中断等价 Cancel；`dropped` 计数可见 | 对外事件面不变 |
| **A11 抽象资源对象收尾** | 把 `memory`、`schedule`（已被 Program 取代）、`issue`/`project`（留给扩展）对象化收尾；`knowledge` 示例；`pigo resource describe` 枚举 schema；评估 `mcp_*` 工具是否改走内核 Kind；清零 `agenthost` 内其余 `*FromTools` | A2, A6c, A9 | `resource describe` 输出 schema；`memory` 不再藏在工具里；`*FromTools` 在 `agenthost` 内归零 | 新命令 |
| **A12a 交互式 shell 会话（本地）** | `sessionshell` stdin/流式输出；长驻 shell 槽；本地 REPL/TUI 面板可用；按 Principal 分离 | A6a, A6c | 本地 `pigo shell` 端到端；输出流不丢、可背压；用户与 agent shell 状态互不可见 | 本地新命令 |
| **A12b 远程交互式 shell + shell.session 协议** | 独立双向流通道（**不复用 SSE 事件帧**）；`session.shellStart/shellInput/shellEnd` + `shell.output`，capability `shell.session`，**协议 bump** | A12a, A6b | 远程 `pigo shell` 端到端；版本协商测试；断线重连不丢不重 | **协议 bump**（capability gated） |

**兼容性约束**：

- `agenthost.Host` 的 36 个方法**保持**（会话对象投影）；内核在它下面/旁边新增，不替换。但 `agenthost` 反查 `spec.Tools` 的耦合点（§1.2 的 9 处）与 `run.*` 符号（§1.3）迁移是**逐处替换**，不是一次改完。
- `hostapi` v2 冻结的方法与事件不删不改；kernel 管理面放独立 wire 包（只依赖 stdlib），`hostapi` 保持 stdlib-only；新增方法以 capability + 版本协商加入（`CheckProtocolVersion` 当前只接受 v2，A6b 扩展）。
- `agentcore.AgentEvent` 不因指令化而改。
- `sessionshell.Extension` 不破坏现有 4 个扩展；新元数据用可选接口 + 注入式策略；`Policy` 只作用于声明了 `Operation` 的 `kernelshell` 子命令与补声明后的既有扩展。
- pigorc DSL 语法不变（`__pigo_emit`/`__pigo_agent` 保留），但其名字进入保留名清单。

**DAG 检查**：
- 第一波：A0 → A1 → A2 → A3 → A3b。
- 第二波：A3 → A4；A3+A3b+A4 → A5；A3+A3b → A6a；A4 → A6b（含 `process.*` 方法）；**A5+A6a+A6b → A6c**（`ps`/`kill`/`session create`/`group run`/`mcp add` 等 shell 命令统一在 A6c 暴露；能派生进程的命令必须在准入落地之后）。
- 第三波：A4+A5+A6c → A7；A5+A7 → A8；A2+A3+A5 → A9；A4+A6c → A10。
- 第四波：A2+A6c+A9 → A11；A6a+A6c → A12a → A12b（+A6b）。
- 无倒置：A3 的 namespace 用默认值（字段就位，不依赖 A5）；A3b 独立于 A4/A5，可与 A4 并行；A6c 的 wire 投影依赖 A6b 已先行；A6c 的派生命令依赖 A5 已先行；A10 依赖 A4；A12 拆两段。

---

## 10. 风险与开放问题

### 10.1 风险

1. **过度设计**：`Registry`/`ProcessTable`/`Namespace`/`Instruction` 四套抽象同时推进。缓解：A2 是最小纵切（只注册 1 个 Kind、替换 1 处反查），不重写执行路径；Namespace/Group 首版收缩（扁平、聚合型 coordinator）。
2. **A1 的回归面**：`SetupEnvIn` 被多条驱动复用，且 `run.*` 符号在 `agenthost` 的 10 个文件里出现。缓解：先加 import guard + 适配器，再按符号类逐处替换；A0/A1 串行合入。
3. **安全前置被跳过**：若在 A5 前发布 A6c 的派生命令，等于先开门再装锁。缓解：DAG 把 A5 设为 A6c 的硬前置；A3b 不接受降级。
4. **接口膨胀**：shell、toolcall、wire 三方语义漂移。缓解：完整性双向投影测试（含 wire，A6b 先行）作为 A6c 合入门禁。
5. **插件协议碎片**：开放 Kind + 自由 ops 易演化为每插件一套协议。缓解：§7.2 封闭核心 op 集 + `class` + `<plugin>.<kind>` 命名 + `protocolVersion` 语义 + 一致性测试套件。
6. **性能**：`Inspect`/审计/进程表查询加锁。缓解：内核状态只用短临界区；Handle 值对象不经内核锁；Instruction 环形缓冲非阻塞。
7. **协议碎片**：交互式 shell 是第二套传输协议。缓解：不复用 SSE 订阅帧（语义不匹配已确认），走独立双向流通道并共用 `hostmanager` 的连接生命周期与鉴权；A12b 的 spec 要定义背压与断线重连语义。
8. **Session 权威退化**：`SessionSource` "无副本投影"要长期守住——`ps/inspect` 每次读事务 owner 的当前值；wire DTO 一旦为性能加缓存即退化第二权威。缓解：A4 验收断言"无本地副本"，`SessionSource` 的写路径只有 `Close`/`Spawn` 两个显式方法。
9. **coreutils 程序表维护**：自建中间件要 import 上游 98 个 `programs/*` 包。缓解：并行提上游 `WithFS`；中间件按程序表生成，上游升级时 diff 程序表；这是 A3b 的已知代价。
10. **mvdan/sh 实现细节是版本锁定的事实**：`callHandler` 先于 `Funcs`、`Funcs` 可被 `eval` 写入、`Reset` 不清 `Funcs`、alias 展开先于 `CallHandler`、**没有 pre-expansion 钩子**——上游升级可能无声改变。缓解：sessionshell 用 guard 测试钉死这些行为与版本区间；A6a 验收含"版本区间锁定测试"。若上游日后提供 pre-expansion 钩子，可替换自实现的 alias 表，但保留名拒绝规则不变。
11. **`Instruction` 观测的背压**：无限记录会拖死执行循环；有界环形缓冲与 `dropped` 计数已定（§4.8），审计持久化路径需单独评估。
12. **多 host 同一 `$PIGO_HOME`**：本地 `pigo` 与 `pigo serve` 并存即两个内核、两张 Program 表。缓解：首版只有 serve 模式内核启用调度（§4.7）；跨进程 leader 选举是 Q15。

### 10.2 需要拍板的开放问题

| # | 问题 | 选项 | 本文倾向 |
|---|---|---|---|
| Q1 | `internal/kernel` 与 `agenthost` 关系 | (a) 独立新包 + `agenthost` 只持有 `kernelapi` 接口；(b) 并入 `agenthost` | (a)，`kernelapi` 独立纯契约；`kernel` 实现由 `cli/run` 装配注入 |
| Q2 | 会话与进程 | 三层对象：Session/Run/Command | 已定，§4.4；Session 权威在事务 owner（本地 `SessionRegistry`/serve `hostmanager`） |
| Q3 | 权限主体模型 | 结构化 `Permission{Principal, Namespace, Rule, Effect}` + 可往返 canonical 串 | 已定，§4.10 |
| Q4 | mail 是否打断运行中 agent | (a) steering 注入；(b) 空闲才投；(c) 可配置 | (c)，默认 steering，支持 `--defer`；授权层 + 模型层围栏双层 |
| Q5 | Namespace 是否可嵌套 | 扁平 vs 树 | 扁平（留接口） |
| Q6 | Program 结果交付 | 会话 / 邮箱 / 文件 | 会话或邮箱；**不支持** `file:<path>`（绕过 fs-view），写文件由 Run 自己做 |
| Q7 | 扩展资源权限声明 | Manifest ops 的 `class` 推导 op 分类 + Authorizer 判定 | 已定，§7.2 |
| Q8 | `issue`/`project` 归属 | 内核资源种类 vs 扩展 | 扩展优先；内核只提供机制 |
| Q9 | 指令模型是否暴露给扩展 | 扩展只订阅指令事件，不编排指令 | 只读订阅 |
| Q10 | `runtime` 是否依赖 instruction | 依赖 `internal/instruction`（新叶子包）；不依赖 `kernel`/`kernelapi` | 已定，§5.1 |
| Q11 | `pigo` 入口的不可劫持机制 | `CallHandler` 重写到 NUL token + 禁用上游 alias（安全 alias 表）+ `execMiddleware` 126（解析后 basename）+ AST 守卫 | 已定，§4.9.2 |
| Q12 | coreutils FS 强制的落地路径 | (a) 自建中间件（98 个包，`Runtime.Exec` 重入）；(b) 上游 `WithFS` patch | **(a) 为设计答案**（同时关闭嵌套路径），(b) 并行减负；A3b spec 定 |
| Q13 | A0 的 per-session 配置视图语义 | `agent add` 影响本会话 / 本命名空间 / 全 host | 默认本会话；跨会话传播在 A5 定义 |
| Q14 | 交互式 shell 的传输 | 复用 SSE 帧 vs 独立双向流 | 独立双向流（A12b） |
| Q15 | 多 host 同一 `$PIGO_HOME` 的 Program 调度 | 只 serve 调度 / leader 选举 / 文件锁 | 首版只 serve 调度；文件锁作为 A7 的可选增强 |
| Q16 | 用户 Principal 的 ID 推导（serve 模式） | 连接 id（现状）/ token 身份 / 配置映射 | 本地 `user:local`；serve 沿用 `hostmanager.Principal.Identity`，配置映射留接口 |
| Q17 | `AllowedExec` 的 host 默认值（A5 前） | 今天的 PATH 全集 / 空集 / 显式清单 | A5 前 = PATH 全集（不改变今天行为）；A5 起 namespace 必须显式给值 |

---

## 11. 评审过程与修订对照

本节是本文的评审记录：四轮独立模型评审、每轮的结论、采纳/驳回与修订落点。所有评审意见都对照仓库源码与上游依赖核实；第三轮起对关键断言做了探针测试（§11.4）。

### 11.1 评审来源

| 轮次 | 评审对象 | 评审者 | 模型 / 提供方 | 结论 | 主要贡献 |
|---|---|---|---|---|---|
| 第一轮 | v0.1 | 评审 A | Kimi K3.1（kimi-coding / `k3.1-pro`） | CONDITIONAL | 概念身份矩阵、Capability 拆分、依赖图循环、安全 5 条漏洞、P 阶段重排、三个被挑战假设 |
| 第一轮 | v0.1 | 评审 B | GLM-5.3（zai） | 方向对、需收敛 | 五条硬伤、P3/P9 倒置、MCP 关系、持久化缺失 |
| 第一轮 | v0.1 | 评审 C | DeepSeek-V4-Pro（deepseek） | 方向有价值但 v0.1 不可实施 | 现状核对（逆向依赖、`Manager.SessionIDs`、全局单例）、kernel↔agenttool/sessionshell 环、bash 工具全开漏洞、双路径 FS、Class 粒度 |
| 第一轮 | v0.1 | 评审 D | MiniMax-M4（minimax） | **未完成**（上游 429） | — |
| 第一轮 | v0.1 | — | qwen3.8-max（qwen） | **未完成**（无文本输出） | — |
| 第二轮 | v0.2 | 评审 A2 | Kimi K3.1 | CONDITIONAL | shadow 真实机制、Permission namespace 维度/转义、A2 进程内验收与 memory 迁移、Session 权威拍板、FS 双路径可行性 + 默认值 |
| 第二轮 | v0.2 | 评审 B2 | GLM-5.3 | CONDITIONAL | §5.1 自相矛盾、agenttool facade 无家、scheduler/mailbox/shell 归类、MCP `Safety()` 不可行、A2 计数/验收、A12 拆分、A0 per-session 语义、SSE 复用假设需证伪 |
| 第二轮 | v0.2 | 评审 C2 | DeepSeek-V4-Pro | CONDITIONAL | FromTools 计数（9 处）、Instruction 放 agentcore 与叶子包冲突、`eval` 绕过 AST、A3 抢在 namespace 前、A10 依赖 A4、A12 太大、mail 模型层围栏 |
| 第三轮 | v0.3 | 评审 A3 | Kimi K3.1 | REJECT | **`eval 'alias pigo=...'` 与 `eval '__pigo_kernel__() {...}'` 可劫持**；`denySideEffects` 判定顺序允许显式 allow 绕过；canonical 串缺 `Effect`；A3 无可执行基线（FS hooks 在 A6a、允许降级）；最小 coreutils 集合不足；`command -p` 非法 |
| 第三轮 | v0.3 | 评审 B3 | GLM-5.3 | ACCEPT（附非阻塞） | FromTools 实为 12 处（含 `reload.go:182`、`session.go:579`）；`Policy` 双签名；判定顺序第 2 步与"默认拒绝"表面冲突需注明；既有 4 扩展不过 Policy；A6a 验收缺 `sessionTrusted` 专项测试 |
| 第三轮 | v0.3 | 评审 C3 | DeepSeek-V4-Pro | CONDITIONAL | `__pigo_kernel__` 保留名可被 eval 劫持；FromTools 12 处且行号自相矛盾；A3/A6a 验收未列"默认不继承""Ask 无 approver""后台快照"；A3 膨胀建议拆分；mail 写应进 Authorizer |
| 第三轮 | v0.3 | 评审 D3 | MiniMax-M4 | CONDITIONAL | **内核入口可被 coreutils 嵌套调用绕过**（`env/timeout/nohup/xargs pigo`，实测）；**进程启动面不止 `execMiddleware`**（MCP/plugin/sub-agent/hooks/compaction 直接 exec）、配置面在可 shadow 的 DSL 扩展上；**A4/A6c 不依赖 A5**；**本地模式无 hostmanager**，Session 权威与内核契约无实现者；用户与 agent 共用 `*Shell`（状态互见、`runSem` 阻塞）；Instruction→AgentEvent 投影不可实现；Program 缺重试/幂等/时区/撤权；Group coordinator 单点与 Owner 退出；多 host 双触发；句柄 wire 表达；知识插件 `fs-view` 管不到；若干计数小错 |

### 11.2 v0.1 → v0.2（第一轮）

| # | v0.1 问题 | v0.2 修订 |
|---|---|---|
| 1 | "五个一等公民"却列了 8 个概念 | §4 重构为三层，8 个一等公民明确分属；`Mailbox`/`Pipe` 降为资源/通道；`Capability` 拆分 |
| 2 | `Resource` 混同类型/实例/句柄/策略；`Kind` 混入 group/issue/project/config | §4.2 拆 `Kind`/`Descriptor`/`Handle`；资源是"被动能力"；加 `version`/`owner`/`refcount` |
| 3 | `Agent Process` 语义摇摆 | §4.4 三层对象；子 agent = 子 Session |
| 4 | `Namespace.Views` 与 `Resource.Scope` 双重寻址 | §4.3 Scope 为权威，Namespace 只是默认绑定；fail-closed |
| 5 | 缺 `Principal`/`Grant`/`Lease`/`Audit`；Capability 与 `hostapi` 冲突 | §4.10 ProtocolCapability vs Permission 分离；审计脱敏与保留 |
| 6 | `Instruction` 过度承诺 | §4.8 收缩为可观察/可插桩/边界中断 |
| 7 | 依赖图与现网相反、有环 | §5.1 拆 `kernelapi` + `kernel` + `kernelshell`；逆向边与 import guard |
| 8 | 迁移顺序倒置 | §9 重排，每阶段加验收 |
| 9 | 安全漏洞六条 | §8.2 逐项修复；§8.3 诚实声明 |
| 10 | 扩展模型与 MCP 关系未论证 | §7 重写：protocolVersion、标准外壳、三不复用理由 + Kind 适配器 |
| 11 | 缺持久化与重启语义 | §6.1 权威矩阵；§6.2 重启/墓碑表；§6.3 共享策略 |
| 12 | 诉求 1 的"资源分组"未答；用户侧入口排太晚 | §4.3 Namespace 兼作资源分组；A6c/A12 明确用户侧入口 |
| 13 | "session ls 没有依赖路径"过强 | §1.4 改为 `SessionIDs()` 可枚举但无状态/父子/IO |
| 14 | `Registry.Open` 无授权参数 | §5.2 `Open(ctx, actor, ref, op)` 内嵌授权 |

### 11.3 v0.2 → v0.3（第二轮）

| # | v0.2 问题 | v0.3 修订 |
|---|---|---|
| 1 | 声称"`pigo` 以扩展名注册故不可 shadow" | §4.9 三层机制（`CallHandler` 重写 → `command` 双名 → AST 守卫）——**第三轮证伪其中"重写到合法名"的部分，见 §11.4 #1** |
| 2 | 双路径 FS 描述不实 | §8.2 漏洞 3 可行性结论：interp handlers 干净注入；`shcoreutils` 无 FS Option；方案 (a)/(b)/(c) |
| 3 | Session 双权威 | `hostmanager` 唯一权威 + `SessionSource` 投影——**第三轮指出本地模式无 hostmanager，v1.0 改为"事务 owner"双模式，见 §11.4 #4** |
| 4 | `Permission` 缺 namespace 槽位、转义、判定关系 | 结构化 `Permission` + canonical 串 + deny-overrides |
| 5 | §5.1 自相矛盾；agenttool facade 无家；scheduler/mailbox/shell 归类 | `agenthost` 只 import `kernelapi`；agenttool 不调内核；`scheduler` 移出 Kind 表 |
| 6 | `Instruction` 放 `agentcore` 与叶子包冲突 | 独立叶子包 `internal/instruction`；环形缓冲 + `dropped`；降为观测数据 |
| 7 | A2/A3/A6/A10/A12 依赖与验收 | A2 单 Kind 单反查；A3 默认 namespace；A6 拆 a/b/c；A10 依赖 A4；A12 拆 a/b |
| 8 | `*FromTools` 计数 | 改为 10 处——**第三轮纠正为 9 处（`agenthost` 内），见 §11.4 #3** |
| 9 | 误称扩展有 `Class()`；`mcp_*` 改 read_only 不可行 | 注明现状无分类；`mcp_*` 保持 fail-closed |
| 10 | 扩展 `protocolVersion` 无语义、ops 开放 | `{2}` 版本集合、缺省 v1；封闭核心 op 集；一致性测试套件 |
| 11 | bash 一次批准与 per-op 共存、mid-command 批准、`sessionTrusted` 默认 | `Authorizer` 返回 `Allow/Deny/Ask`；缓存键五元组；默认不继承 |
| 12 | mail 只有显示层围栏 | 模型层围栏——**第三轮要求 mail 写进 Authorizer，v1.0 采纳** |
| 13 | `AllowedExec` 缺失；memory 迁移未提 | `AllowedExec` 由 `execMiddleware` 校验；§6.4 迁移方案 |
| 14 | A0 per-session 语义；A12 SSE 复用假设 | A0 默认本会话；独立双向流通道 |

### 11.4 v0.3 → v1.0（第三轮；含探针测试）

**探针测试**（`internal/sessionshell` 内临时测试，已删除，工作树干净；扩展以 `pigo` 与 `__pigo_kernel__` 注册，PATH 上放置一个假的 `pigo` 脚本）：

| 场景 | 实测结果 |
|---|---|
| `pigo ps` / `command pigo ps` | 命中扩展 |
| `alias pigo="echo fake"; pigo ps` | `fake ps`（劫持） |
| `eval 'alias pigo="echo fake"'; pigo ps` | `fake ps`（劫持） |
| `pigo() { echo fake; }; pigo ps` / `eval 'pigo() {...}'; pigo ps` | `fake`（劫持） |
| `eval '__pigo_kernel__() { echo fake; }'; __pigo_kernel__ ps` | `fake`（劫持——v0.3 的重写目标本身可被定义） |
| `env pigo ps`、`timeout 1 pigo ps`、`nohup pigo ps`、`echo ps \| xargs pigo` | 全部执行 PATH 上的外部 `pigo`（`EXTERNAL:ps`）；无 PATH 时 127 |
| `command -p pigo ps` | `command: invalid option "-p"`（退出码 2） |
| `Reset()` 语义（源码） | 重建 Runner **不保留 `Funcs`/`alias`**，但 `sessionshell` 只在构造时 `Reset` 一次（`shell.go:218`），函数/别名跨命令持久 |

**其他核实**：`hostmanager` 只被 `cli/hostcmd`、`hosthttp`、`hostserver` 引用；`agenthost` 被 `cmd/pigo`、`acp`、`cli/tui`、`hostconvert`、`hostmanager`、`hostremote` 引用（本地模式不经 hostmanager）；`run.*` 符号在 `agenthost` 10 个文件出现（`Env`×13、`CompactionPlan`×9、`Reloader`×7、`HookDeps`×7）；`jsonrpc/transport.go:86`、`hooks/runner.go:81`、`compaction/trigger_command.go:113` 直接 `exec`；`/sh` 与 bash 工具共用 `shared.shell`；`principal.go:88-105` 本地 socket principal `InvokeAll: true`；`session.NewID` 格式；`Host` 接口 36 方法；5 个配置单例；`agentcore/event.go` 16 个事件常量。

| # | v0.3 问题（第三轮指出） | 评审 | v1.0 修订 |
|---|---|---|---|
| 1 | **重写目标 `__pigo_kernel__` 是合法函数名，`eval` 可定义它；`alias pigo=` 在展开阶段劫持；`source` 绕过 AST 守卫** | Kimi、DeepSeek | §4.9.2 四层：重写到**含 NUL 的不可作函数名 token**（函数劫持）；**禁用上游 alias 展开并自实现安全 alias 表**（alias 劫持——第四轮证明"每条命令前清除"不够，见 §11.5）；`execMiddleware` 对保留名外部启动返回 126（解析后 basename）；AST 守卫降为纵深。测试表 §4.9.2 |
| 2 | **`denySideEffects` 在 allow 规则之后判定，只读模式可被显式 allow 绕过；canonical 串缺 `Effect` 不可往返** | Kimi | §4.10 判定顺序第 0 步（最高优先级，不可被规则覆盖）；canonical 串 `<effect>\|<principal>\|...` 可完整往返 |
| 3 | **FromTools 计数：12 处且行号自相矛盾**（`reload.go:182`、`session.go:579` 为 `TodoReminders`） | GLM、DeepSeek | 评审是对的：`agenthost` 内 12 处 = 9 处 `*FromTools` + 3 处 `TodoReminders`（`assemble.go:111-115,117,368`、`reload.go:124,138,182,241`、`session.go:579`）；全仓 35 = 29 + 6。v1.0-rc1 曾写成"9 处"并把"12"误判为口径混算，第四轮三家一致纠正，本版改正 |
| 4 | **本地模式无 hostmanager：Session 权威与 `SessionSource`/`Spawn` 无实现者；Run/Command 行是内核自持的第二张表** | MiniMax | §4.1/§4.4/§6.1 改为"事务 owner 双模式"：本地 `kernel.SessionRegistry`、serve `hostmanager`；`SessionSpawner`/`RunSource`/`CommandSource` 接口（§5.2）与 Run/Command 过期语义 |
| 5 | **`env/timeout/nohup/xargs pigo` 经 coreutils 嵌套 exec 绕过扩展链，落到 PATH 上的真实 `pigo`** | MiniMax | §4.9.2 第 3 层（`execMiddleware` 126）；§8.2 漏洞 3 方案 (a) 要求 `Runtime.Exec` 重入完整链 |
| 6 | **进程启动面五条路径无统一准入；配置面在可 shadow 的 DSL 扩展上** | MiniMax、DeepSeek（遗留扩展后门） | §1.6 新增现状事实；§4.9.3 配置写入命令化为保留命令并声明 Operation；§4.10 `SpawnAdmission` + `CommandBuilder`；§8.2 漏洞 8；既有 4 扩展 A6c 补声明 |
| 7 | **A4/A6c 不依赖 A5，先开门再装锁** | MiniMax | §9 DAG：A5 为 A6c 硬前置；A4 只读；A3 定义并接入 `SpawnAdmission` 到 `execMiddleware` |
| 8 | **`Policy` 双签名（error vs Decision）** | GLM | §5.3 注明 `Policy` 是 `Authorize` 的适配，`Ask` 由 kernelshell 经 Approver 处理 |
| 9 | **用户与 agent 共用 `*Shell`：状态互见、`runSem` 阻塞、`user:me` 无对应物、`CwdAllow` 与 `fs-view` 优先级** | MiniMax | §4.9.5：按 Principal 分离 shell 状态（`Fork`）；用户 Principal 推导（本地 `user:local`、serve 沿用 `hostmanager.Principal`）；`CwdAllow`/`InvokeAllow` 归 ProtocolCapability 层，与 Permission AND |
| 10 | **Instruction→AgentEvent 投影不可实现；`stream` 频率无界冲空缓冲；"无 ID"与 `(RunID, Seq)` 矛盾** | MiniMax | §4.8：去掉 `stream` kind；只有三类可从既有事件推导，其余只经 `inspect --instructions`；`(RunID, Seq)` 明确为定位键 |
| 11 | **Program 缺重试/幂等/并发触发/时区/撤权；`deliver: file:` 绕过 fs-view** | MiniMax | §4.7 `Retry`/`catchUp`/`TZ`/`concurrent`；actor 每次触发重新求值；Output 不支持 `file:` |
| 12 | **Group：coordinator 是单点、Owner 退出归属未定、`group run` 语义未定义、`group pipe` 不在命令表、§6.1/§6.2 不一致** | MiniMax | §4.5 coordinator 改为聚合策略（非常驻进程）；Group 归内核、Owner 退出后 `group:orphaned`；`group run` 语义；命令表补 `pipe`；§6.1/§6.2 改为落盘 |
| 13 | **多 host 同一 `$PIGO_HOME` 双触发** | MiniMax | §4.7 首版只有 serve 模式调度；Q15 |
| 14 | **资源句柄 wire 表达未定义；`Pipe`/`attach` 不是 Kind 无权限槽位** | MiniMax | §7.1 连接级句柄映射与断连回收；`attach`/`pipe` 作为 `session:<id>:attach` op 经 Permission 判定 |
| 15 | **知识插件以 OS 用户运行，`fs-view` 管不到；`knowledge` 是集合无条目 ID** | MiniMax | §7.2 `paths` 声明与 `fs-view` 求交（授权契约，非沙箱）；条目 `<entry-id>` 与版本；ACL 由内核 Permission 判定 |
| 16 | **A1 被低估（`run.*` 符号 28 个引用）；`pihost` 遗漏；"会话级编排操作"未定义；agent 继承与"不继承 sessionTrusted"方向相反；`Quota.Disk` 不可强制；计数小错（SessionID 格式、Host 36 方法、5 个单例、`pump` 存在）** | MiniMax | §1.3 A1 规模；§7.1 三种宿主；§4.10 第 3 步定义；衰减继承规则；`Disk` 只记账；全部计数更正 |
| 17 | **最小 coreutils 集合不足（漏 `head/tail/sed/dd/tar/tee/readlink`）；A3 允许降级；`Handle.Call` 未说明再鉴权** | Kimi | §8.2 漏洞 3 读路径全家；**A3b 不接受降级**；§4.2 `Handle.Call(ctx, actor, op, args)` 每次再鉴权 |
| 18 | **A3 膨胀** | DeepSeek、Kimi | 拆 A3（权限/Actor/审计/准入接口）与 A3b（fs-view 双路径），可并行于 A4 |

### 11.5 v1.0-rc1 → v1.0（第四轮确认评审）

第四轮对 v1.0-rc1 做定稿前确认，四家结论：**Kimi REJECT**（alias 同 Run 内先于 `CallHandler` 展开，第 2 层位置错误）、**GLM CONDITIONAL**（计数口径自相矛盾 + 三处文字冲突）、**DeepSeek CONDITIONAL**（同一 alias blocker + 计数 + 验收缺项）、**MiniMax CONDITIONAL**（`/abs/pigo` 绕过 126、A4 入口未定义）。四家一致认为架构、安全机制与迁移 DAG 已收敛，剩余为机制时序修正与文本级修订。

**第二轮探针**（`interp` 直接构造：`CallHandler` 重写到 NUL token + 裸 `ExecHandlers` 中间件；临时测试已删除，工作树干净）：

| 场景 | 实测结果 | 结论 |
|---|---|---|
| `pigo ps` / `eval 'pigo() { echo fake; }'; pigo ps` | 命中内核（token） | 第 1 层对函数劫持有效 |
| `alias pigo="echo fake"; pigo ps` / `eval 'alias pigo="echo fake"'; pigo ps` | `fake ps` | **同一 Run 内 alias 先于 `CallHandler` 展开**，第 1 层无效 |
| 上一 Run 定义 alias，本 Run 开头 `unalias pigo; unset -f pigo; pigo ps` | 命中内核 | "Run 开始前清除"只对跨 Run 有效 |
| `command pigo ps` | 命中内核（字面名） | 双名注册有效 |
| `/abs/bin/pigo ps` | 退出码 126 | 直接绝对路径被中间件拦截 |
| `env /abs/bin/pigo ps` | 执行外部二进制 | `env` 走系统路径，不经 interp 中间件；生产链中由 `shcoreutils` → `execMiddleware` 拦截，判据须为解析后 basename |

**上游能力核实**：`mvdan/sh` v3.15.0 的 `interp` `RunnerOption` 中与命令相关的只有 `CallHandler`/`ExecHandler`/`ExecHandlers`，**没有 pre-expansion 钩子**；`ValidName` 排除含 NUL 的名字；`extensionMiddleware` 按 `args[0]` 精确匹配（任意字符串均可）；`builtin pigo` 对非内建返回 1（`builtin.go:502-511`）；`shcoreutils` `handler.exec`（`coreutils.go:347-370`）在 `nestedBuilders` 命中时走 `runNested(…, h.exec)`，否则经 `h.hc` 调 `h.next`；`turtle.Runtime.Exec` 是公开字段（`coreutils@v0.3.0/coreutils.go:80`）。

**v1.0 修复前提探针**（第三轮探针，验证 §4.9.2 第 2 层方案；临时测试已删除，工作树干净）：同一 `CallHandler` + NUL token 配置下，仅切换 `interp.Interactive`：

| 场景 | `Interactive(true)`（今天） | `Interactive(false)`（v1.0 方案） |
|---|---|---|
| `alias pigo="echo fake"; pigo ps` | `fake ps`（劫持） | 命中内核（token） |
| `eval 'alias pigo="echo fake"'; pigo ps` | `fake ps`（劫持） | 命中内核 |
| `if true; then alias pigo="echo fake"; fi; pigo ps` | `fake ps`（劫持） | 命中内核 |
| `alias g="echo hi"; g` | `hi`（用户别名可用） | `"g": executable file not found in $PATH`（上游别名展开已关闭） |

结论：**关闭上游 alias 展开即可把全部 alias 劫持行翻转为命中内核**（Kimi 的 blocker 在设计层关闭，前提已验证）；代价是用户别名不再由上游展开，由 sessionshell 自持的安全 alias 表（解析期命令词替换、定义时拒绝保留名）补回——这一半是 A6a 的实现工作，测试表"用户别名照常"行与 † 行共同构成 A6a 验收。

| # | v1.0-rc1 问题（第四轮指出） | 评审 | v1.0 修订 |
|---|---|---|---|
| 1 | **第 2 层"每条命令执行前清除"与正文"每次 Run 开始时"矛盾；alias 展开先于 `CallHandler`，同一 Run 内 `eval 'alias pigo=...'` 仍劫持；测试表该行断言错误** | Kimi、DeepSeek、MiniMax、GLM（表述不一） | §4.9.2 第 2 层改为**禁用上游 alias 展开（不用 `Interactive(true)`）、自实现安全 alias 表**（`parseProgram` 解析期命令词替换；`alias` 内建替换为 sessionshell 自己的实现，定义时拒绝保留名与"展开后首词为保留名"的 alias）；第 1 层注明"对函数有效、对 alias 无效"；测试表以 † 标注当前上游行为下会失败的行，作为 A6a 必须翻转的验收；§5.3 加 `Options.SafeAliases`；§10.1 风险 10 补"无 pre-expansion 钩子" |
| 2 | **计数口径自相矛盾：§0/§1.2/§13 写"9 处"却列 12 个行号；"全仓 29"未说明只是 `*FromTools`** | GLM、DeepSeek、MiniMax | §0/§1.2/§11.4 #3/§11.6/§13 统一为：`agenthost` 内 12 处 = 9 `*FromTools` + 3 `TodoReminders`；全仓 35 = 29 + 6；承认 v1.0-rc1 对第三轮"12 处"的驳回是错的 |
| 3 | **`/abs/pigo ps`、`env /abs/pigo ps` 绕过 126（判据是 `args[0]`）** | MiniMax、Kimi | §4.9.2 第 3 层判据改为**解析后的可执行路径**（basename + 符号链接解析 + `os.Executable()`）；测试表补绝对路径行；§8.3 写明进程内拦截不覆盖 `sh -c pigo` 与复制改名 |
| 4 | **A4 入口未定义（`kernelshell` 属 A6c，A6c 又依赖 A5/A6a）；A4 含 `kill/attach` 却称"只读"** | MiniMax | §9 A4 改为**入口只经 wire**（A6b 的 `process.*` 方法），shell 命令统一在 A6c；`kill`/`attach` 明确为"对信号与 IO 的写"，进程表仍是只读投影；A6b 补 `process.list/get/signal` |
| 5 | **A5 的"视图隔离"验收未引用 A3b** | MiniMax | §9 A5 依赖加 A3b，验收写明"无 A3b 不验收" |
| 6 | **判定顺序第 3 步含 `create`，与 `SpawnAdmission`/衰减继承冲突；第 2 步"只读→允许"与"默认拒绝"表面冲突未注明** | GLM | §4.10 第 3 步移除 `create`（派生一律过 `SpawnAdmission`）；第 2 步加注"'默认拒绝'精确含义是默认拒绝副作用" |
| 7 | **A3/A6a 验收缺"默认不继承 `sessionTrusted`""后台快照撤权"专项测试** | GLM、DeepSeek | §9 A3 验收补两项 |
| 8 | **§4.8 "Instruction 不进 §6.1 矩阵"与矩阵含该行冲突；`Coordinator.Member` 残留；`Policy.concurrent` 未入字段表；§1.6 "五条路径"实为六条；`Fork` 行号 275 非 286；`shcoreutils` 锚点应为 347-370；§8.2 "A3 不合入"应为 A3b** | GLM、MiniMax | 全部更正；§6.1 加"机制/观测类条目"注 |
| 9 | **Spawn 面遗漏 `mcp/oauth.go:56`、`pkgmgr/fetch.go:86`、`config set compaction.trigger`、`task mode=process` 默认 `os.Executable()`** | MiniMax | §4.9.3 补齐；A5 接入清单补齐 |
| 10 | **`pigo exec <pid>` Actor 归属未定义；`attach`/`pipe` 的 op 只在 §11.4** | MiniMax | §4.4 命令表注明：以调用方 Principal 判定 `session:<id>:exec`，在目标 agent shell 里以调用方 Actor 运行；`attach` 标注 op |
| 11 | **`RunSource`/`CommandSource` 只有读方法，缺上报与信号；`BashJobStore.Kill(id)` 今天不存在（只有 `KillAll`）** | MiniMax | §5.2 补 `Report`/`Remove`/`Cancel`/`Kill`；注明需补 `Kill(id)` |
| 12 | **`Fork` 是快照继承（`Subshell()` 复制 `Funcs`/alias），须从 pristine baseline 分离** | MiniMax | §4.9.5 改为"从 pristine baseline 分别 `New()`/`Fork`，不从对方已执行命令的实例 fork" |
| 13 | **NUL token 在日志/审计中不可打印** | MiniMax | §4.9.2 第 1 层注明可打印别名 `pigo!` |
| 14 | **§11.5 空置；流程项** | GLM | 本节 |

### 11.6 被挑战的假设与立场（累计）

| 假设 | 来源 | 立场 |
|---|---|---|
| "`pigo` 是绝对入口、不可被 shadow" | 第一/二/三轮 | **三轮修正后成立，但只在机制意义上**：任何合法标识符都可被 Bash 定义为函数或别名，因此入口必须重写到不可命名的 token、每条命令前清除状态、并在嵌套 exec 路径拒绝；这不是"注册即安全"，而是"每条路径都有测试"（§4.9.2） |
| "内核进程表成为 Session 唯一 owner" | 第二轮 | **放弃**。Session 权威是事务 owner（本地 `SessionRegistry`/serve `hostmanager`），进程表只读投影 |
| "hostmanager 唯一权威 + 内核负责 Spawn 可共存" | 第三轮 | **修正**：本地模式没有 hostmanager，因此抽象为 `SessionSource`/`SessionSpawner` 接口 + 双实现 |
| "A2 是最小纵向切片，Host 不变即可迁移" | 第二/三轮 | **收紧并承认规模**：A2 只做 memory 单 Kind；A1 的 `run.*` 符号与 A11 的 `FromTools` 清零是逐处替换 |
| "A12 复用 hostmanager 订阅/背压/回放" | 第二轮 | **证伪**。独立双向流通道 |
| "Instruction 仍可为一等公民或放 agentcore" | 第二轮 | **降级为观测数据**，独立叶子包；第四轮进一步去掉 `stream` kind 与一一投影 |
| "Shell 是完整接口 = Shell 是完整控制点" | 第三轮 | **接受区分**：能力覆盖靠完整性测试；控制点覆盖靠 §4.9.2 四层 + `execMiddleware` + `SpawnAdmission`，每条配测试 |
| "默认拒绝 + per-op Ask 在无 approver 场景可用" | 第三轮 | **承认限制**：headless/sub-session/Program 必须靠规则运行；文档明示 |
| "`*FromTools` 计数" | 三轮共错四次 | 最终口径（grep 核实）：`agenthost` 内 12 处调用点 = 9 处 `*FromTools` + 3 处 `TodoReminders`；全仓 35 = 29 + 6。本版曾把评审的"12"误判为口径混算，第四轮纠正 |
| "`CallHandler` 前置重写足以保证内核入口不可劫持" | 第四轮 | **部分证伪**：对函数劫持成立（重写目标不可命名），对 alias 不成立（alias 展开先于 `CallHandler`，上游无 pre-expansion 钩子）。修正为"禁用上游 alias + 自实现安全 alias 表"（§4.9.2 第 2 层）；残余边界（外部 `sh -c pigo`、复制改名）诚实交给 `AllowedExec` 与 principal |
| "`execMiddleware` 按 `args[0]` 拒绝保留名即可" | 第四轮 | **证伪**：`/abs/pigo ps`、`env /abs/pigo ps` 绕过。判据改为解析后的可执行路径（basename + 符号链接 + `os.Executable()`） |

---

## 12. 术语表

| 术语 | 定义 |
|---|---|
| **Agent OS** | 本文整体架构：agenthost 作为 agent 的资源内核（所有权、策略与启动准入的权威）+ shell 作为完整接口（能力覆盖与控制点覆盖双重意义） |
| **Kernel** | 资源所有权、命名空间解析、进程表（Session 行来自 `SessionSource` 投影）、调度、授权、审计与 Spawn 准入的权威；**不**承诺管住外部进程启动后的行为，**不**拥有 Session 持久身份 |
| **事务 owner** | Session `create/resume/close` 事务的持有者：本地模式 `kernel.SessionRegistry`，serve 模式 `hostmanager` |
| **kernelapi** | 内核的纯契约包（只依赖 `agentcore` + 标准库）；含 `SessionSource`/`SessionSpawner`/`RunSource`/`CommandSource`/`SpawnAdmission`/`CommandBuilder` |
| **instruction** | 独立的叶子包（只依赖标准库）：`Instruction` 值对象、`Sink` 接口；`runtime` 产生、`agenthost` 环形缓冲持有 |
| **Resource** | 内核管理的被动能力对象；分 Kind / Descriptor / Handle；有 owner、version、refcount、policy；`Handle.Call` 每次再鉴权 |
| **Kind / Scope** | 资源种类（封闭核心 op 集 + `class` + 扩展名 `<plugin>.<kind>` + 可选 `paths`）/ 作用域（`host`、`namespace:<id>`、`session:<id>`） |
| **Namespace** | 资源默认绑定 + 环境 overlay + 配额 + 策略 + `AllowedExec` + `AllowedSpawn`；与 Principal/Lease 正交 |
| **Agent Process** | Session：持久身份（`SessionID`，权威在事务 owner）；执行实例是 Run，外部命令是 Command |
| **Agent Group（swarm）** | 一组有独立身份的 Session + 命名空间 + 广播（`mailbox:group:<gid>`）+ 聚合策略；内核对象，归内核所有 |
| **Program** | 被调度的静态描述（Trigger/Target/Output/Policy/Retry/actor）+ 每次触发的 `ProgramRun`；由 `ProgramManager` 持有（不是 Kind） |
| **Instruction** | 观测数据（非内核对象）：由 `runtime` 产生、`agenthost` 有界环形缓冲持有；`(RunID, Seq)` 是定位键；只承诺观测/插桩/边界中断 |
| **Shell ABI** | Bash 语法命令（出向）+ 事件/反向请求（入向）的混合接口；内核命令经 `CallHandler` 重写到不可命名的 token，上游 alias 展开禁用并由 sessionshell 的安全 alias 表在定义时拒绝保留名，`execMiddleware` 按解析后路径拒绝嵌套启动，AST 守卫兜底 |
| **Extension / Plugin** | 独立进程（stdio JSON-RPC 2.0，`protocolVersion` ∈ `{2}`，缺省 v1）或 shell 脚本（无隔离能力）；可注册工具、命令、资源种类 |
| **Mail / Pipe** | 异步定向消息（邮箱，落盘，`mail send` 经 Authorizer + 模型层围栏）/ 同步字节流（stdin/stdout 连接） |
| **Principal** | 主体：user（本地 `user:local`；serve 模式 `hostmanager.Principal`）/ agent / plugin / scheduler / system；agent 衰减继承 |
| **ProtocolCapability** | `hostapi` 的连接能力（`invoke`、`shell`、`history.page` 等）；与 Permission 是 AND |
| **Permission** | 结构化规则 `{Principal, Namespace, Rule, Effect}`，canonical 串 `<effect>\|<principal>\|<namespace>\|<kind>:<id>:<op>`（段内 `\|`、`\:`、`\\` 转义），可完整往返 |
| **SessionSource / SessionSpawner** | 事务 owner 对内核暴露的只读会话投影 / Spawn 事务接口；本地与 serve 两种实现 |
| **SpawnAdmission / CommandBuilder** | 所有进程启动路径的统一准入门 / 把"启动外部进程"抽象为可注入点 |
| **Audit** | 资源操作与进程启动的结构记录（脱敏、保留策略、追加写） |
| **Authority matrix** | §6.1 的对象—owner—持久化—回收表 |

---

## 13. 参考实现锚点

| 概念 | 今天最接近的代码 |
|---|---|
| 资源装配 | `internal/cli/run/run.go` `SetupEnvIn` |
| 资源反查（`agenthost` 内 9 处） | `internal/agenthost/assemble.go:111-115,117,368`、`reload.go:124,138,182,241`、`session.go:579` |
| 逆向依赖证据 | `go list -f '{{join .Imports "\n"}}' ./internal/agenthost`；`run.*` 符号引用（`grep -rhoE '\brun\.[A-Z][A-Za-z]+' internal/agenthost`） |
| 会话内核 | `internal/agenthost/host.go`（`Host` 接口 36 方法）、`session.go:269`（`go h.pump(run)`）、`session.go:431`（`QueuedPrompt→UserMessage` 无 Origin） |
| 多会话控制面 / Session 权威（serve） | `internal/hostmanager/manager.go`（`sessions`、`SessionIDs` 301 行、sweep 826-829）、`session.go`（`OwnerLease`/`becomeOwnerless`）、`ops.go`（`claimOwner`）、`ids.go:166-203`（`sessionConfig`）、`principal.go:88-105`（本地 principal） |
| hostmanager 的导入方 | `internal/cli/hostcmd`、`internal/hosthttp`、`internal/hostserver`（本地 TUI/REPL/headless/acp 不经 hostmanager） |
| 会话 shell | `internal/sessionshell/shell.go`（`parseProgram` 582、`interp.New` 200-208、`Interactive(true)` 207、`Reset` 218、`Fork` 275、中间件链 193-198）、`extension.go:59-82`（按 `args[0]` 精确匹配；函数与内建先于扩展）、`exec.go:23-56`（`execMiddleware`） |
| `/sh` 与 bash 工具共用 shell | `internal/agenthost/commands.go:68`、`assemble.go:114` |
| CallHandler / 内建路径 | `mvdan.cc/sh/v3@v3.15.0/interp/runner.go:1728-1783`（`call`：callHandler 1732-1740 → Funcs 1745 → builtin 1770 → exec 1782）、`682-695`（alias 展开，先于 `call`）、`builtin.go:586-597`（eval）、`695-717`（command，仅 `-v`）、`502-511`（builtin，非内建返回 1）、`1065-1105`（alias）；`syntax/parser.go:2154-2170`（`ValidName`，排除 NUL）；`interp/api.go`（`RunnerOption` 全集：无 pre-expansion 钩子）、`1432`（`Subshell` 复制 `Funcs`/alias） |
| interp FS handlers | `mvdan.cc/sh/v3@v3.15.0/interp/api.go`（RunnerOption）、`handler.go:32-73`（Access/Open/ReadDir/Stat/ProcSubst） |
| coreutils FS 与嵌套 exec | `charm.land/turtle/shcoreutils@v0.2.2/coreutils.go:123`（`commandBuilders` 未导出）、`268-288`（仅 `WithPriority`）、`339-340`（`SystemRuntime`→`SystemFS`）、`347-370`（`handler.exec`：`nestedBuilders` → `runNested(…, h.exec)`，否则 `h.hc` → `h.next`）、`382`（`runNested`）；`charm.land/turtle/coreutils@v0.3.0/coreutils.go:36-50`（`Runtime.FS` 公开字段）、`80`（`Runtime.Exec` 公开字段）、98 个 `programs/*` |
| 内核命令雏形 | `internal/cli/config/shell_extensions.go`（`vfs`/`sandbox`/`__pigo_agent`）、`session_config.go`（`__pigo_emit`） |
| DSL 与实时配置 | `internal/cli/config/pigorc.go:34`（`mcp add` 语法）、`cmd/pigo/config_layers.go:94` |
| 进程级配置单例 | `internal/cli/config/pigorc.go:1259-1319`（5 个 `SetCurrent*`） |
| 进程启动面 | `internal/jsonrpc/transport.go:86`（MCP/plugin/sub-agent）、`internal/hooks/runner.go:81`、`internal/compaction/trigger_command.go:113`、`internal/runtime/subagent.go:920-928`（默认 `exec os.Executable()`）、`internal/mcp/oauth.go:56`（浏览器打开）、`internal/pkgmgr/fetch.go:86`（`npm pack`）、`internal/cli/config/memory.go:173`（`CompactionConfig.Trigger` 命令） |
| 后台任务 | `internal/agenttool/bash_background.go:315`（`BashJobStore.KillAll`；无 `Kill(id)`） |
| 工具执行与权限门 | `internal/agenttool/tool_executor.go`、`internal/agenthost/permission.go:96`（`authorizeToolCall`） |
| 安全分类基线 | `internal/toolsafety/safety.go:31-46`（只信任 agenttool/runtime 包） |
| 子 agent | `internal/runtime/subagent.go`、`subagent_jobs.go` |
| 调度雏形 | `internal/agenttool/schedule_tool.go` |
| 插件协议 | `internal/plugin/manifest.go`（`Manifest`，无 `protocolVersion`） |
| pi 扩展宿主 | `internal/pihost/`（`pihost.mjs`，Node 宿主） |
| MCP resources | `internal/mcp/resources.go`（`mcp__<server>__read_resource` 等，无 `Safety()`）、`internal/mcp/mcp.go:47-55`（`ServerConfig.Command`） |
| 指令雏形 | `internal/runtime/loop.go`、`internal/agentcore/event.go:8-32`（`AgentEvent` 封闭接口，16 个事件） |
| 线协议 v2 | `internal/hostapi/method.go`、`capabilities.go`（`CheckProtocolVersion` 只收 v2） |
| 会话血缘与 ID | `internal/session/session.go`（`SessionHeader.ParentSession`；`NewID` 格式 `20060102-150405-<µs>-<rand>`） |
| bash 工具 / `/sh` ctx | `internal/agenttool/bash_tool.go:241/415-427`、`internal/agenthost/commands_shell.go:53-57`（均从 `context.Background()` 派生） |
