# TUI → `agenthost` 拆分：完整执行流程（开发 / 测试 / 派发）

本文是 `tasks/tui-host-split/README.md` 的**执行手册**：定义谁来做、按什么顺序做、怎么测、
怎样把工作派发给子 agent、以及每道门禁怎么判。协议本身以 `tasks/spec-tui-host-split.md` 为准，
各阶段的改动与测试细节以 `Pn-dev.md` / `Pn-test.md` 为准。

## 0. 一句话流程

```
基线检查 → P1 → P2 → P3 → P4 → P5 → P6 → P7 → 终验
           每个阶段：派发开发 → 自测 → 独立验收 → 独立评审 → 修复循环 → 提交
```

- **Orchestrator（主 agent）** 只做编排、集成、复跑门禁、提交；**不把"验收"委托出去后的结果当结论**。
- 每个阶段以**独立 commit** 落地；**P3 是一个 commit**（内部 8 步）。
- 每个阶段退出前必须同时满足：阶段验收命令 + 存在性守卫 + `go build/vet` + `go test -race ./...`
  + 评审无阻断 +（P3/P7）手工冒烟。
- 子 agent 报告"已通过"**不算通过**；Orchestrator 或独立 Verifier 必须**亲自重跑**验收命令。

## 1. 角色与权限

| 角色 | 谁 | 可写代码 | 职责 |
|---|---|---|---|
| **Orchestrator** | 主 agent（本会话） | 是（仅集成/修复冲突/提交）| 维护阶段状态；建分支/worktree；派发；复跑门禁；提交；处理阻塞决策；终验 |
| **Dev** | 子 agent（每阶段一个）| 是 | 按 `Pn-dev.md` 实现、按 `Pn-test.md` 写测试、自跑阶段验收、报告偏差 |
| **Reviewer** | 子 agent（只读）| 否 | 对照 spec / `Pn-dev.md` 关键约束 / `Pn-test.md` 假绿清单审 diff，输出阻断项 |
| **Verifier** | 子 agent（只读 + bash）| 否 | 原样执行 `Pn-test.md` 的验收命令与守卫，报命令级结果（不解释、不修）|

**派发参数基线**

| 角色 | mode | isolation | tools | timeout | 备注 |
|---|---|---|---|---|---|
| Dev（P1/P2/P5/P6）| sync 或 async | goroutine | 默认（含 edit/write/bash）| 1800s | 改动面小，可 sync |
| Dev（P3）| async / 同 session 续跑 | **goroutine**（需要 session 续跑与 async，process 二者不支持）| 默认 | 3600s | 8 步用 `session_id` 连续派发 |
| Dev（P4/P7）| async | goroutine | 默认 | 2400–3600s | 改动面大 |
| Reviewer | sync | goroutine | `read`, `grep`, `find`（可加 `bash` 以便 `git diff`）| 600s | **禁止写**；只报问题 |
| Verifier | sync | goroutine（或 process，若不需要续跑）| `read`, `grep`, `find`, `bash` | 900s | 只执行命令，不改文件 |
| 只读调研（可选）| sync | process（环境隔离）| `read`, `grep`, `find` | 300s | 用便宜模型（可选），产出摘要 |

> `task` 工具注意：`isolation="process"` 不支持 `session_id` 续跑与 `async`；需要这两者时用 `goroutine`。

## 2. 阶段流水线（每阶段固定 7 步）

| 步 | 名称 | 执行者 | 输入 | 输出 / 判据 |
|---|---|---|---|---|
| 0 | **Preflight** | Orchestrator | 上阶段已提交、工作树干净 | 建阶段分支（或确认当前分支）；跑一次基线 `go build ./... && go vet ./...`；确认 `todo` 里本阶段为 `in_progress` |
| 1 | **Dev 实现** | Dev（子 agent）| `Pn-dev.md` + `Pn-test.md` + spec 对应章节 | 代码 + 测试 + 自跑结果 + 报告（含偏差与阻塞）|
| 2 | **自测与回传** | Dev | 同上 | 跑完阶段验收命令，失败自行修到绿；报告附命令输出摘要 |
| 3 | **独立验收** | Verifier（子 agent，只读）| 阶段验收命令原文 | 逐条命令 exit code + 关键输出；任何失败 → 回 1（续同一 Dev session）|
| 4 | **独立评审** | Reviewer（子 agent，只读）| `git diff` + `Pn-dev.md` 关键约束 + `Pn-test.md` §9 假绿清单 + spec | verdict（approve / changes-requested）+ 阻断项列表（文件:行 + 原因 + 对应文档条目）|
| 5 | **修复循环** | Dev → Verifier/Reviewer | 阻断项 | 阻断项清零；最多 3 轮；仍不清零 → 升级给用户 |
| 6 | **提交与收口** | Orchestrator | 全绿 + 无阻断 | 复跑全局门槛 `go build ./... && go vet ./... && go test -race ./...`；`git commit`（见 §7）；`todo` 标完成；P3/P7 记录手工冒烟结果 |

**规则**

- 第 3 步（Verifier）必须在 Dev 停止写文件之后跑；第 4 步（Reviewer）与第 3 步可并行（都只读）。
- 第 1 步失败（Dev 报阻塞）→ Orchestrator 先判断是"缺信息"还是"需用户决策"：前者读文档补全后**用 `session_id` 续跑同一 Dev**；后者用 `question` 问用户，再续跑同一 session。
- 第 6 步之前 Orchestrator **不得**在未复跑门禁的情况下采信子 agent 的"已通过"。

## 3. 派发规范

### 3.1 必填的派发载荷（prompt 必须自包含）

子 agent 上下文是全新的，**不能假设它看过本会话**。每个 Dev/Reviewer/Verifier 的 prompt 至少包含：

1. **仓库与范围**：工作目录 `/root/projects/pigo`（或 worktree 路径）；本阶段分支。
2. **权威文档指针（写路径）**：`tasks/spec-tui-host-split.md` 的哪些 §；`tasks/tui-host-split/Pn-dev.md`；
   `tasks/tui-host-split/Pn-test.md`。
3. **允许改动／禁止改动**（文件与包边界；例如"P4 不得改 `Host` 接口"、"P3 不得 import bubbletea"）。
4. **必须产出的测试名**（强制名逐条列出；不要只说"按测试文档写"）。
5. **必须运行的命令**（完整命令块，要求原样执行并回报输出摘要）。
6. **已知陷阱**（从 `Pn-test.md` §9 摘 2–4 条最相关的）。
7. **报告格式**（见 §3.3）。
8. **结束条件**：什么算完成；遇到什么应停下报告而不是猜。

### 3.2 派发决策树

```
需要改仓库文件？
├─ 否 → 需要执行命令验证？ → Verifier 子 agent（sync，只读+bash）
│        └─ 否 → Reviewer 子 agent（sync，read/grep/find）
└─ 是 → 同一 worktree 已有写者在跑？ → 否 → Dev 子 agent（按规模选 sync/async）
                                     └─ 是 → 排队，或给第二个写者开独立 git worktree（见 §3.4）
需要跨多步延续上下文（P3）？ → 首次 async 派发，后续同样 prompt 传 `session_id`
需要环境隔离且不需要续跑/async？ → isolation="process"
```

### 3.3 统一报告格式（要求子 agent 按此返回）

```text
STATUS: done | blocked | failed
BRANCH/WORKTREE: <path or branch>
FILES CHANGED:
- path (new|modified|deleted) — 一句话
TESTS ADDED:
- TestName (包路径) — 对应 G 项或守卫
COMMANDS RUN:
- `<cmd>` → exit 0 | exit N（首条失败输出 ≤20 行）
SPEC DEVIATIONS:
- 无 | 条目（文档 § 与原因）
BLOCKERS / OPEN QUESTIONS:
- 无 | 条目（需要谁决定）
NEXT: 建议下一步（可选）
```

- Reviewer 的 `STATUS` 用 `approve` / `changes-requested`，`BLOCKERS` 逐条给"文件:行 + 触犯的约束条目"。
- Verifier 的 `STATUS` 用 `pass` / `fail`，`COMMANDS RUN` 逐条列 exit code（**不许**只说"全绿"）。

### 3.4 并发与 worktree 规则

- **同一 worktree 同时只允许一个写者**（Dev 或 Orchestrator）。
- 只读角色（Reviewer/Verifier）可在 Dev 停止写入后并发跑；不要在一个 Dev 正在改同一包时跑 Reviewer。
- **默认串行**：P1 → P2 → P3 → P4 → P5 → P6 → P7。
- **可选并行（P7 与 P4–P6）**：P7 只依赖 P3。若并行，必须：
  1. 从 P3 提交点建 `git worktree add ../pigo-p7 tui-host-split/p7`；
  2. 两个 worktree 各跑各的 Dev/Verifier；
  3. 在 P6 提交后由 Orchestrator 做 fan-in（merge/rebase），**重跑 P7 验收 + 全量 `go test -race ./...`**；
  4. 冲突高发区预先告知双方：`agenthost/host.go`、`buildConfig`/`applyReload`、`Close` 路径、
     `internal/cli/tui/model.go`——P7 不要顺手重排这些区域。
  5. 若冲突或返工超过 1 轮，放弃并行，改为 P6 后在主线补 P7。
- 并行不适用于 P3（单提交、8 步、触及全仓）；P4/P5/P6 彼此串行（同包、读侧→命令面→依赖收口）。

## 4. Prompt 模板

### 4.1 Dev 子 agent（首次）

```text
你是本阶段的实现者（Dev），在仓库 /root/projects/pigo 工作（分支 <branch>）。
任务：执行 tasks/tui-host-split/<Pn-dev.md> 的全部改动并补齐 <Pn-test.md> 的测试。

必读（照做，不要凭记忆）：
- tasks/spec-tui-host-split.md 的 <§...>
- tasks/tui-host-split/<Pn-dev.md>（目标/改动清单/步骤/关键约束/完成标志）
- tasks/tui-host-split/<Pn-test.md>（测试清单/存在性守卫/假绿陷阱）
- 仓库根 AGENTS.md 的编码与测试约定

边界：
- 只改以下文件/包：<...>；禁止改：<...>
- 强制测试名：<逐条>
- 禁止：<本阶段陷阱，例如 P4 不得改 Host 接口 / P3 不得 import bubbletea>

测试时注意：
- <从 Pn-test.md §9 摘 2-4 条最相关假绿>

完成后必须自行运行（原样）：
<Pn-test.md §6 的命令块>
若失败，修到通过；无法通过或发现文档矛盾时停下，按报告格式回报 blocked。

报告格式：
<§3.3 的模板>
```

### 4.2 Dev 子 agent（P3 续跑 / 修复续跑）

```text
继续同一任务（session 已续）。本次只做：<第 N 步 / 修复以下阻断项>。
上一轮结果：<摘要或阻断项逐条>。
完成判据：<该步完成标志 / 阻断项清零>。
必须重跑：<相关命令>。报告格式同上，并注明未变更的边界是否保持。
```

- 传 `session_id` 让子 agent 保留实现上下文；**不要**开新 session 重讲一遍（P3 尤其）。
- 每轮修复后仍由 Verifier/Reviewer 重新验证，不采信 Dev 自述。

### 4.3 Reviewer 子 agent（只读）

```text
你是独立评审者（只读，不得编辑任何文件）。仓库 /root/projects/pigo，分支 <branch>。
评审范围：`git diff <base>..HEAD`（或未提交 diff）。
对照：
- tasks/tui-host-split/<Pn-dev.md> 的"关键约束 / 完成标志"
- tasks/tui-host-split/<Pn-test.md> 的"测试清单 / 假绿陷阱"
- tasks/spec-tui-host-split.md 的 <§...>

重点检查（逐条给出通过/不通过）：
1. <约束 1>
2. <约束 2>
3. 测试是否覆盖强制名与守卫；是否存在假绿写法（<列出该阶段陷阱>）
4. 是否触碰禁止边界（<...>）

输出：STATUS: approve | changes-requested；BLOCKERS: 逐条（文件:行 + 触犯条款 + 修复建议）；
NON-BLOCKING: 可选建议。不要修改文件。
```

### 4.4 Verifier 子 agent（只读 + bash）

```text
你是独立验收者（不得编辑任何文件）。仓库 /root/projects/pigo，分支 <branch>。
原样执行以下命令（不要改写、不要跳过）并逐条回报 exit code 与关键输出：
<完整命令块：全局门槛 + Pn-test.md §5 存在性守卫 + §6 验收命令>
额外检查（只读）：<本阶段特有的 grep/AST/计数守卫>
输出：STATUS: pass | fail；COMMANDS RUN 逐条 `cmd` → exit code（失败时附 ≤20 行输出）；
不要尝试修复；如发现命令本身与文档不符，标注为 blocked 并引用文档位置。
```

## 5. 各阶段执行要点

| 阶段 | 规模 | 派发方式 | 关键门禁（除全局门槛外）| 特别说明 |
|---|---|---|---|---|
| **P1** | M | Dev(sync, 1800s) + Verifier + Reviewer | `go test ./internal/agenthost/ ./internal/agentcore/`；"零接线" grep 守卫；`Spec` 计数（27 = 18+3+6）；`ErrDetached` 同值；sealed/clone/turnConfig/sequencer/错误码 | 只新增，不改现有生产文件；`Host` 接口在此定型，后续不得改 |
| **P2** | S | Dev(sync, 1800s) + Verifier + Reviewer | `TestAskPanel*` 恒等 15；`TestAskViaPrompterTool`；`Options`/`Run`/`NewModel` 未变 | `git diff --stat` 应只含 `prompter.go`/`bridge.go`/`session.go`/`ask_test.go` |
| **P3** | XL | 单个 Dev 会话（async，`session_id` 续跑 8 步）+ Verifier + Reviewer + 手工冒烟 | P3 验收块全量；`! grep -rnE 'm\.session\b'`；`host.go` 已删；5 份 G20 golden；`runtime` 只加 `ShutdownAndWait`；`TestG15_P3_AutoReload`；`TestG23_Wiring`；`TestWaitForEvent` 已删 | **单提交**；8 步按 `Pn-dev.md` §2 顺序；每完成一个 checkpoint（步 1–2、3–4、5–6、7、8）由 Orchestrator 记录；步 1–2 不要求可构建，步 3–4 完成后必须可构建（并持续到收口）；7 条手工冒烟必须做 |
| **P4** | L | Dev(async, 3000s) + Verifier + Reviewer | P4 验收块；`TestNoSessionFieldAccess`/`TestNoLiveFieldAccess` 零命中；技能换型五类点；trust 两夹具；G20 golden 比对；`m.session` 零命中 | 不得把技能换型推到 P5；不得改 `Host` 接口；`Spec` 不设 trust 字段 |
| **P5** | M | Dev(sync/async, 2000s) + Verifier + Reviewer | P5 验收块；`TestVisibleCommands` 存在；`TestVisibleCommands_P3Identity` 已删；REPL 绿；TUI 无 `internal/runtime` import | `rebuild`/`memory` 不注入共享注册表；`/status` 仍统计全量 |
| **P6** | M | Dev(sync, 2000s) + Verifier + Reviewer | `TestLayers`；10 allow + 14 deny；G 全量逐 ID 守卫；§4.8 五符号 grep；`TestAskPanel`=15；文档更新 | `TestLayers` 必须带正/负例；不得删 `lastBtw`；不得删 `cli/prompts` 包 |
| **P7** | L | 默认在 P6 后 Dev(async, 3000s)；可选 worktree 并行（见 §3.4）| P7 验收块；`TestP7_NoToolNames`；G21/G22；手工冒烟（交互面板、`Detach` 还键）| 不改 `agentcore`；不碰任何工具实现；`OnToolCall` 是函数字段；不能与 P3 并行 |

### 5.1 P3 的 checkpoint 派发（推荐节奏）

P3 是唯一需要跨多轮续跑的阶段。建议这样切 dispatch（都用同一个 Dev `session_id`）：

| 轮 | 交给 Dev 的内容 | 交付判据（Dev 自报 + Orchestrator 记录）|
|---|---|---|
| 1 | 步 1–2：3a（状态/装配/slash 装配/MCP 下沉/四报告）+ 3b-i（执行与事件）| host 可建链、回答 `Commands()`；`Events()` 存在；G20 golden 已从旧路径抓取入库（未断言）|
| 2 | 步 3–4：3a0 入口切换 + 3b-ii 事件接线 | `Run(ui, spec)`/`NewModel(ui,h,history,askCh)` 接通；`m.session`/`m.slash` 删除；所有 `m.live` 读点/赋值清零（字段声明在 P4 删）；`go build ./...` 可过 |
| 3 | 步 5–6：3c 持久化 + 3f `ShutdownAndWait` | 持久化四调用点 + 判据；`runtime/subagent_jobs.go` 只加 seam |
| 4 | 步 7：3d 队列·门禁·关停·并发 | 关停七步、队列、自动 reload、Invoke 门禁落齐 |
| 5 | 步 8：3e 命令展示收尾 + P3 测试补齐 | `TestVisibleCommands_P3Identity`；G01–G15 + G23 测试与守卫齐 |
| 6 | 修复循环 | Verifier 全绿 + Reviewer 无阻断 + 7 条手工冒烟 |

- Orchestrator 在第 2 轮结束后亲自跑一次 `go build ./... && go vet ./...`（确认"从此可构建"），失败则续跑同一 Dev 修。
- 第 6 轮通过后 Orchestrator 复跑 P3 验收块与 `go test -race ./...`，然后**一次提交**。
- 手工冒烟：若环境有 TTY，由 Orchestrator 逐条执行并记录；若没有，记录为"待用户在本地执行"并在最终报告中标明，不得伪称已做。

### 5.2 P7 的并行选项（可选）

只有在用户明确要求提速时采用；默认串行（P6 后做 P7）。并行规则见 §3.4，fan-in 后必须重跑：
`go build ./... && go vet ./... && go test -race ./...` + P7 验收块 + P6 的 `TestLayers` + P6 存在性守卫。

## 6. 测试执行策略

### 6.1 命令分层（从快到慢）

1. **编译/静态**：`go build ./... && go vet ./...`（任何提交前必跑）。
2. **包内快循环**（Dev 自测）：`go test -race ./internal/agenthost/`、`go test -race ./internal/cli/tui/`
   或 `-run '^TestGxx_'`。
3. **阶段验收**：`Pn-test.md` §6 原文（含 `-race` 与否照原样）。
4. **存在性守卫**：`Pn-test.md` §5 原文；用完整名 `^Name$` / `grep -c '^TestAskPanel'`；
   不要求 `-race` 的命令按原文执行。
5. **全量回归**：`go test -race ./...`（约 20s，每阶段收口必跑）。
6. **AST / grep 门禁**：`TestNoSessionFieldAccess`、`TestNoLiveFieldAccess`、`TestLayers`、
   `TestP7_NoToolNames`、`! grep -rnE 'm\.session\b' internal/cli/tui/*.go`、
   §4.8 接线 grep。
7. **手工冒烟**：P3 的 7 条、P7 的交互面板/`Detach`；由 Orchestrator 执行并记录。

### 6.2 防假绿纪律（Reviewer 必查）

- **不采信子 agent 的"全绿"**：必须由 Verifier 或 Orchestrator 重跑，并且看 exit code 与匹配计数。
- **守卫必须独立存在**：`TestVisibleCommands_P3Identity` 可被整条删除而其余全绿——所以有 `-list` 守卫；
  `TestG02_` 在 tui 包可编译前零匹配——所以独立跑且独立守卫。
- **计数用 `grep -c` 不用 `wc -l`**：`go test -list` 末尾多一行 `ok`。
- **AST 门禁不用 grep 代替**（字段访问、工具名分支、allow/deny 三分类）。
- **每个阶段的假绿清单**（`Pn-test.md` §9）逐条交给 Reviewer；Dev 必须针对清单自检。
- **golden 不许在测试里调被比较的旧包**；时间/耗时要归一化。
- **强制测试名与 G 项编号**：新增/改名先对照 `Pn-test.md` 清单与 spec §9，不随意改前缀。
- **计划内删除两处**：P3 删 `TestWaitForEvent`（翻译覆盖搬进 `internal/agenthost`）、P5 删 `TestVisibleCommands_P3Identity`；其余强制名全程保留（P6 全量逐 ID 守卫兜底）。

### 6.3 测试隔离约定（子 agent 也须遵守）

- 任何读 `~/.pigo` 的测试 `t.Setenv("PIGO_HOME", t.TempDir())`。
- 不联网、不依赖真实凭据；可选二进制缺失时 `t.Skip`。
- 测试放同包（`package agenthost` / `package tui`，非 `_test` 后缀），除 spec 指定的 tui 测试外。
- Hook 测试用临时目录、真实 shell（按 `AGENTS.md`）。
- 不写 `os.Stderr`，非致命诊断走 `diag.Diagf`。

## 7. 提交规范与进度跟踪

**提交信息**（Conventional Commits，英文；有 PR 号时加括号）：

| 阶段 | 建议提交信息 |
|---|---|
| P1 | `feat(agenthost): add host contract skeleton and tool session types` |
| P2 | `refactor(tui): route ask flow through Prompter interface` |
| P3 | `refactor(tui): move run session state and wiring into agenthost`（**单 commit**）|
| P4 | `refactor(tui): narrow snapshot reads and switch to SkillRef` |
| P5 | `feat(tui): project visible slash commands and drop runtime DTOs` |
| P6 | `test(tui): enforce import layers and wiring guards` |
| P7 | `feat(agenthost): add in-process tool interaction surface` |

**进度跟踪**

- Orchestrator 用 `todo` 工具维护阶段列表（P1…P7 各一项，外加"终验"），任一时刻只有一项 `in_progress`。
- 每阶段收口时把实际结果（提交 hash、验收是否通过、手工冒烟状态）写入阶段报告；
  如需跨会话恢复，可在 `tasks/tui-host-split/PROGRESS.md` 追加一行（可选，不强制）。
- 分支建议：`tui-host-split/p1` … `tui-host-split/p7`，或单一集成分支上每阶段一个 commit；
  P3 提交前用 squash 确保只有一个 commit。

## 8. 失败处理与回滚

| 情形 | 处理 |
|---|---|
| 阶段内测试失败（非阻断）| 续跑同一 Dev session，附失败输出与相关文档条目；修到绿后重新 Verifier |
| Reviewer 报阻断 | 续跑同一 Dev，逐条给阻断项；修复后重新 Verifier + Reviewer；最多 3 轮 |
| Dev 报 blocked（文档矛盾/缺信息）| Orchestrator 先查文档与代码；能自决则补全并续跑；需用户决策用 `question` 问，再续跑同一 session |
| 3 轮修复仍有阻断 | 停止并向用户升级（给出阻断项与已尝试的修复）；不提交 |
| P3 中途失败 | 不产生半成品提交；工作树保留/回退到 P3 之前；P3 之前已提交的 P1/P2 不受影响 |
| 阶段提交后发现回归 | 优先在该阶段内追加修复提交（同一阶段内可多次本地提交，P3 除外）；若影响跨阶段，回退到上一个通过提交并按阶段逆序回滚 |
| P7 并行合并冲突 | Orchestrator 先合 P4–P6，再 rebase P7；冲突超 1 轮则放弃并行，主线重做 P7 |
| 手工冒烟无法执行（无 TTY）| 记录"待人工"，在最终报告中明确标注；不阻塞已自动化的门禁，但终验时必须由用户确认 |

**回滚窗口**：P1/P2 是纯增量，回滚最干净；P3 之后只能整段回滚到 P3 之前（P4–P7 依赖 P3）。

## 9. 终验（全部阶段结束后）

由 Orchestrator 亲自执行（不复用子 agent 结论）：

1. `go build ./... && go vet ./... && go test -race ./...`。
2. 按 `tasks/spec-tui-host-split.md` §8 的 P3/P4/P5/P6/P7 验收块各重跑一遍存在性守卫（P6 的全量逐 ID
   守卫覆盖 G01–G23；G21/G22 走 P7 守卫）。
3. `TestLayers`（10 allow + 14 deny）、AST 门禁、§4.8 接线 grep、`m.session` grep。
4. 手工冒烟记录核对（P3 七条 + P7 交互面板/`Detach`）。
5. 文档更新核对：`AGENTS.md`（新增 `internal/agenthost` layout 行与 §4.9 能力说明）、
   `docs/harness-capability-matrix.md`、`README.md`、`CHANGELOG.md`（`ToolUpdate` 移除）。
6. 汇报：各阶段 commit、测试结果、遗留手工项、偏差清单。

**Definition of Done**：上述 6 项全部满足，且 `git status` 干净、每阶段恰好一个（P3 一个）最终提交、
无未处理的 Reviewer 阻断项。
