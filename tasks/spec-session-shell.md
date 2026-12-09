# SPEC：会话 shell（session shell）

> 状态：阶段一已落地；阶段二 2a/2b/2c 已落地（实时配置存储、hooks 热更新、`vfs`/`sandbox`/`agent list`），`agent run/kill/status`、目录限制、工具边界/MCP/skills/sub-agent 工具的下一轮重新装配仍待实现。
> 关联：`internal/sessionshell`（实现）、`README.md` §会话 shell、`docs/harness-capability-matrix.md`（2026-12 刷新）。

## 1. 背景与目标

重构前，一个会话里有几个"执行 bash 的地方"，就有几个互不相干的解释器：`pigorc` 求值、bash 工具的每一次调用、每一个 hook、compaction 的策略命令，各自调用 `internal/shellrun.Run` 新建一个 `mvdan/sh` 解释器。结果是：

- 状态不互通：pigorc 里 `export` 的变量、定义的函数、`cd` 到的目录，bash 工具看不到；反过来也一样。
- 配置命令无法在会话内生效：`option` / `hook add` / `agent add` 这些 DSL 只存在于 pigorc 求值那一次运行的 prelude 里，且结果通过临时目录里的 records 文件回传、启动时读一次。
- 每个执行者各自决定环境与目录，行为容易漂移。

目标模型（类比 terminal 与 host）：**host 为每个 session 提供一个 shell，作为面向 agent 的系统封装；UI 与 agent host 之上运行 agent 的 session。任何与 bash 执行有关的功能都由同一个 shell 提供。**

阶段一交付"统一 shell"；阶段二交付"shell 作为 agent harness 的扩展面"（定义/运行/管理 agent、虚拟文件、目录限制、配置命令实时生效）。

## 2. 架构

```
┌───────────────────────────────────────────────┐
│ agent 交互 UI（REPL / TUI / headless / SDK）   │  上层
└───────────────┬───────────────────────────────┘
                │  tool call / hook / 斜杠命令 / 配置脚本
┌───────────────▼───────────────────────────────┐
│ session shell（internal/sessionshell）         │  下层：面向 agent 的系统封装
│  mvdan/sh 解释器 + turtle coreutils           │
│  + 外部程序（PATH，独立进程组）                 │
│  + harness 扩展命令（阶段二）                   │
└───────────────────────────────────────────────┘
```

一个 session 拥有**一个** `*sessionshell.Shell`。执行者与接线点：

| 执行者 | 入口 | 语义 |
|---|---|---|
| pigorc 求值 | `config.LoadPigorcIn(shell, …)` / `EvaluatePigorcIn` | 前台命令；状态进入会话 |
| bash 工具（前台） | `agenttool.BashTool.Shell` | 前台命令；状态进入会话 |
| bash 工具（`run_in_background`） | `Shell.StartBackground` | 状态副本；并发；不写回 |
| bash 工具（前台超时转后台） | `Shell.Start` + `Run.Detach` | detach：继续跑在副本上、释放 shell、不写回 |
| hooks | `hooks.Runner.Session`（`hooks.WithShell`） | 前台命令；`PIGO_*` 为 per-run overlay |
| compaction 策略命令 | `compaction.CommandTrigger.Session` | 前台命令 |
| `/sh <command>` | `prompts.RegisterShellCommand` | 前台命令（2 分钟上限） |
| 子 Agent（goroutine） | `Shell.Fork()`，每次 spawn 一个 | 独立 shell，种子为父会话已提交状态 |
| 子 Agent（process / `--subagent-rpc`） | 每个请求一个 `Shell` | 独立进程、独立 shell |
| 无会话的调用方（测试 / SDK 嵌入） | `sessionshell.RunOnce` | 一次性 shell |

`internal/shellrun` 已删除：所有执行统一走会话 shell，`RunOnce` 是唯一的无状态入口。

## 3. 状态模型

**跨命令保留**：变量（含 `export`）、函数、别名、当前工作目录。

**不跨命令保留**（每条命令都是一段完整脚本）：

- shell 选项：`set -e/-u/-x/-f/-a/-n`、`pipefail`、`shopt`（dotglob/extglob/globstar/lastpipe/nocaseglob/nullglob）。每条命令前复位到基线，别名展开保持开启（会话 shell 是"登录 shell"而非脚本）。
- trap：命令结束后的 undo 程序执行 `trap - EXIT ERR`。
- 位置参数：每条命令前清空。
- per-run 环境 overlay（hooks 的 `PIGO_SESSION_ID` 等、pigorc 的 `PIGO_RC_*`）：命令结束后按运行前捕获的值还原（原先不存在则 `unset`）。
- 目录覆盖（`RunOptions.Dir`）：命令结束后 `cd` 回 shell 自己的目录。

## 4. 并发与所有权模型

前台命令（bash 工具、hook、pigorc 求值、`/sh`）**直接在 root shell 上执行**，不派生副本：命令就是 shell 在执行，它改的状态就是会话的状态——与交互式提示符一致。

1. **前台串行**（`runSem`，ctx 可中断）：没有并发写，所以没有合并；等待 shell 的调用方在自己的 ctx 到期时得到 130。
2. **被中断的命令保留已执行的部分**（bash 语义）。中断不会回滚。
3. **超时默认强制中断**：`timeout_ms`（默认 2 分钟，上限 10 分钟）到达即取消该 run（Ctrl-C 语义），shell 立即空闲。只有调用方显式声明 `backgroundable: true` 时才改为转入后台任务——此时命令仍跑在 root shell 上，slot 持有到它结束或被 kill。非阻塞入口是 `run_in_background`。

子 shell 只有两类，都是 root 的**子节点**：

- `StartBackground`：从 `committed`（上一条前台命令完成时的快照）取副本，并发执行，从不写回。
- `Fork()`：**进程内**子 session（goroutine 隔离子 Agent）的 shell，种子同样是 `committed`，因此父会话的 `export` 对子可见，子的改动不回写。
- **独立 session**：`process` 隔离子 Agent（`--subagent-rpc`）是**另一个 session**，它在自己进程里新建 root shell，与父会话的 shell **无任何关联**——没有父子链接、不继承会话 shell 的状态、父的 `Close()` 也不会关它（它随子进程退出而消失）。父进程也**不为它构造** run config，所以 process 模式不会 fork 出用不到的 shell（见 `TestSubAgentProcessModeFake` 的显式断言）。

**所有权**：`Fork` 把子登记进父的 `children`；`Close()` 递归关闭整棵子树；已关闭的 shell 拒绝执行（返回 130）。

读取状态（`Dir` / `Lookup` / `Environ`）读的是提交后的镜像，不阻塞正在运行的命令。

## 5. 包与 API

`internal/sessionshell`：

- `New(Options{Dir, Env, Extensions, Middlewares}) (*Shell, error)`
- `(*Shell).Run(ctx, script, RunOptions) int` / `Start(...) *Run`：前台
- `(*Shell).StartBackground(ctx, script, RunOptions) *Run`：后台副本
- `(*Shell).Fork() *Shell`：子 shell
- `(*Shell).Dir() / Lookup(name) / Environ()`：已提交状态
- `(*Shell).Close()`：取消在跑的 run，并递归关闭 fork 出的子 shell
- `(*Shell).Parent() / ChildCount()`：所有权链接
- `(*Run).Done() / ExitCode() / Cancel()`
- `RunOptions{Stdin, Stdout, Stderr, Dir, Env}`（`Env` 为 per-run overlay）
- `RunOnce(ctx, script, Options, RunOptions) int`：无状态入口
- `Extension`（`Name` / `Run(ctx, Invocation)`）+ `Exit(code)`：harness 扩展命令的接缝（阶段二填充）

run 装配：`run.Option` / `run.WithShell(sh)` 贯穿 `SetupEnv`、`SetupEnvIn`、`NewConfig`、`PlanCompaction(In)`；`Env.Shell`、`ToolState.Shell`（reload 保持同一 shell）；`run.ShellFromTools(tools)` 供前端与 `/sh` 取 shell。

## 6. 已知限制

- `>(cmd)` 进程替换与 `exec` 保留重定向写的是 runner 的"原始流"，即 shell 的共享间接层：前台命令期间它指向当前命令的 sink；后台/ detach 的命令若使用 `>(cmd)`，输出可能落到当时前台命令的 sink（`<(cmd)` 不受影响）。
- 子 shell 在**会话结束**时随父一起关闭；单次 spawn 结束时不会立即回收（一次状态副本的内存，直到会话结束）。
- 进程隔离子 Agent（`--subagent-rpc`）是独立 session：它的 shell 种子是**进程环境**（含启动时 pigorc `export` 应用到的 `os.Setenv`），而不是会话 shell 的状态。因此会话进行中临时 `export` 的变量不会传到它——这是"独立 session"的自然结果，不是缺陷。
- 会话 shell **不是 OS 沙箱**：外部程序以用户权限运行；目录访问限制与虚拟文件属于阶段二（见下）。

## 7. 阶段二

### 已落地

1. **会话级实时配置存储**（`config.SessionConfig` + `config.Session`）：DSL 的 `__pigo_emit` 从"写记录文件、启动时读一次"改为会话 shell 上的 harness 扩展，记录即时进入存储并通知 harness；prelude 在会话创建时装入 shell，所以 `option` / `hook add` / `provider add` / `model add` / `agent add` / `mcp add` 在 bash 工具、hook、`/sh` 里与在 pigorc 文件里等价。
2. **即时生效**：`cmd/pigo` 在存储变化时重新发布进程级配置（provider/model 注册表、agents、MCP 定义、skills 覆盖、memory/compaction 表）；`run.RefreshLiveDispatchers` 把新的 hook 集合装进会话正在用的 dispatcher（下一条分发即生效）；`cli.LiveConfig.SyncConfig` 在每轮开始时按配置代次重新解析压缩计划（REPL/TUI 已接入）。
3. **harness 命令**：`vfs cat|ls|stat`（只读 `pigo://` 树，`builtinskills.ReadDirVirtual` 为新增）、`agent list`（读会话实时配置）、`sandbox status`（如实报告当前不做路径限制）。

### 待实现

1. `agent run` / `kill` / `status`：需要把 sub-agent 注册表接进会话 shell（当前命令如实报告未接线）。
2. 工具准入边界、MCP 连接、skills 覆盖、sub-agent 工具、系统提示词的**下一轮重新装配**（当前需 `/reload` 或新会话）。
3. 目录访问限制：`sandbox` 目前只有 `status`；真正的策略需要自建 turtle coreutils 中间件注入策略 FS（`shcoreutils` 固定使用 `fsx.SystemFS`），并覆盖 interp 的 Open/ReadDir/Stat handler。
4. `pigo://` 在 coreutils（`cat`/`ls` 等）里直接可读：当前通过 `vfs` 命令与 shell 内建路径读取。

## 8. 测试

- `internal/sessionshell/shell_test.go`：无系统 shell 运行、状态跨命令、选项/trap/位置参数不泄漏、overlay 与目录覆盖的可见与还原、后台副本并发且不写回、detach、取消不写回、fork 隔离、前台串行、扩展命令、语法错误。
- `internal/agenttool`：bash 工具前台/后台/超时转后台/取消。
- `internal/cli/prompts/shell_test.go`：`/sh` 跑在会话 shell 上、失败状态、无 shell 时的提示。
- 各驱动既有测试（`go build ./... && go vet ./... && go test -race ./...` 全绿）。
