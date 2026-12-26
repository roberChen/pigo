# 评审纪要：Agent OS 技术白皮书

> 对应白皮书：`tasks/whitepaper-agent-os.md`（v0.3）
> 记录时间：2026-12-26
> 评审方式：独立并行评审（Kimi K3.1 / GLM-5.3 / DeepSeek-V4-Pro），第一轮评审 v0.1，第二轮定向评审 v0.2，均对照仓库代码核对。MiniMax-M4 未完成（上游 429 / 空输出）。

## 0. 结论一览

| 轮次 | 版本 | 三家结论 | 是否定稿 |
|---|---|---|---|
| 第一轮 | v0.1 | Kimi CONDITIONAL；GLM 方向对需收敛；DeepSeek 方向有价值但不可实施 | 否 → 修订为 v0.2 |
| 第二轮 | v0.2 | Kimi CONDITIONAL；GLM CONDITIONAL；DeepSeek CONDITIONAL | 修订为 v0.3（逐条关闭 blocker） |

第二轮三家一致指出的 v0.2 问题集中在：`pigo` 不可 shadow 是错误论证、双路径 FS 的 coreutils 侧不可行、Session 双权威、`Permission` 缺 namespace/转义、A 系列 DAG 与验收倒置、MCP `Safety()` 不可行、A12 打包过大。v0.3 已全部在文档中给出结论（见白皮书 §11.3 修订对照）。

## 1. 第一轮评审（v0.1）

### 1.1 评审 A —— Kimi K3.1（kimi-coding / `k3.1-pro`）

- **结论**：CONDITIONAL。
- **主要意见**：
  - 概念数量与身份不清（"五个一等公民"实列 8 个）。
  - `Capability` 与 `hostapi` 既有概念冲突。
  - 依赖图有环，且与现网依赖方向相反。
  - 安全漏洞 5 条：bash 工具一次批准全开、用户函数 shadow、跨 namespace 读、递归派生、`Class()` 粒度。
  - 迁移阶段排序倒置（P1 应在 P0 前、P3 依赖 P9、P7 标"独立"、P9 是最好的纵向切片却最后）。
  - 三个被挑战假设：Shell 作为统一安全入口、统一 Registry 即所有权、Instruction 可暂停/恢复。

### 1.2 评审 B —— GLM-5.3（zai）

- **结论**：方向对、需收敛。
- **主要意见**：五条硬伤（概念数量、Capability 冲突、Resource 维度冗余、Instruction 与 hooks 重叠、用户诉求 1 的"资源分组"未答）；P3/P9 依赖倒置；MCP resources 关系未论证；缺持久化与重启语义。

### 1.3 评审 C —— DeepSeek-V4-Pro（deepseek）

- **结论**：方向有价值，但 v0.1 不可实施。
- **主要意见**：
  - 现状核对：`agenthost` 反向 import `cli/run`、`hostmanager` 也 import `cli/run`；`Manager.SessionIDs()` 存在；配置发布是进程级全局单例。
  - `kernel ↔ agenttool`、`kernel ↔ sessionshell`、`kernel ↔ runtime` 存在环。
  - P1（拆逆向依赖）应先于 P0（资源层）。
  - 安全：批准一次 bash 即可全开内核命令；双路径 FS 必须，只做内核资源隔离是纸面隔离；`Class()` 粒度。
  - 迁移：缺 wire 管理面、缺插件协议阶段、缺拆依赖阶段。

### 1.4 评审 D —— MiniMax-M4（minimax）

- **结论**：未完成。上游 429 / 空输出，待重跑。

### 1.5 v0.2 处理结果

白皮书 §11.2 逐项记录了 14 条修订（概念三层与 8 个一等公民、Resource/Namespace 寻址、Session/Run/Command 三层对象、Authority matrix、依赖拆包、A0–A12 重排、安全六条、扩展协议与 MCP 关系、持久化语义等）。

## 2. 第二轮评审（v0.2）

### 2.1 评审 A2 —— Kimi K3.1

- **结论**：CONDITIONAL。
- **意见摘要**：
  1. "`pigo` 以扩展名注册因此不可 shadow"与代码矛盾：`Runner.call` 先查 `Funcs`，再内建，最后 `execHandler`；alias 在字段展开时已重写；`eval` 不经过 `parseProgram`；`command` 内建绕过 `call()`。
  2. `fs-view` 双路径：interp handlers 可行；`shcoreutils@v0.2.2` 无 FS 注入点（`commandBuilders` 未导出、`newRuntime` 硬编码 `SystemRuntime`/`SystemFS`），需自建中间件或上游 `WithFS`。
  3. Session 双权威：Kernel 进程表 vs `hostmanager` 的会话表/lease/idle TTL。
  4. `Permission` 串 `kind:id:op` 缺 namespace 槽位与转义规则，且"策略交集"与"逐规则匹配"关系不清。
  5. A2 验收含 A3/A7 内容且称"5 个 Kind"实为 4 个；A3 依赖 A5 的 namespace；A6 前置（actor/入口/wire DTO）不齐；A10 依赖 A4；A12 打包过大；A0/A1 不可能并行。
  6. 现状代码无 `Class()` API；`*FromTools` 实为 9 处（含 `TodoReminders`）。
- **定稿 blocker**：5 条（shadow 真实机制；Permission namespace/转义；A2 进程内验收与 memory 迁移；Session 权威拍板；FS 双路径可行性与默认值）。

### 2.2 评审 B2 —— GLM-5.3

- **结论**：CONDITIONAL。
- **意见摘要**：
  1. §5.1 自相矛盾（依赖图写 `agenthost → kernel (impl)`，文字说只 import `kernelapi`）。
  2. `agenttool` 的 facade 无家可归；`scheduler` 既是内核对象又列 Kind；`mailbox` 缺组广播 ID；`shell` 共享策略但不在 Kind 表。
  3. `Permission` 的 namespace 维度未定；MCP URI 含冒号需转义。
  4. A2 验收跨进程 `pigo` 依赖 A6/A12；memory Kind 在 A5 前为 namespace 的迁移未提。
  5. `Policy(ctx, ext, args)` 拿不到 Principal；`Invocation` 无 actor，不能从 Env 读。
  6. bash 一次批准与 per-op 共存需补默认值（内核 op 默认不继承 `sessionTrusted`、`denySideEffects` 约束、远程 AND 门不豁免）。
  7. 扩展 ops 开放集合 + `protocolVersion` 无语义；缺一致性测试。
  8. MCP `mcp_*` 改 `read_only` 在 `toolsafety` fail-closed 下不可行。
  9. A12 复用 SSE 订阅/背压/回放的假设与终端字节流语义不匹配。
- **定稿 blocker**：5 条（同上，另含 A0 per-session 语义与 SSE 复用证伪）。

### 2.3 评审 C2 —— DeepSeek-V4-Pro

- **结论**：CONDITIONAL。
- **意见摘要**：
  1. FromTools 实为 9 处（`assemble.go:111-115` + 368 + `reload.go:124/138/241`）。
  2. `Instruction` 放 `agentcore` 与"agentcore 是叶子包"冲突（执行概念进消息包）；`AgentEvent` 封闭，需独立 Sink、RunID 关联、背压与保留责任。
  3. `kernelshell` 注入 Policy 不破坏 `Extension` 签名，但 `Invocation` 无 actor、`Policy` 拿不到 Operation/Principal；`eval` 绕过 AST 守卫。
  4. A3 抢在 namespace 前；A6 缺 wire DTO/入口/actor 前置；A10 标独立但依赖 A4；A12 太大。
  5. mail 模型层围栏不足（同 ns 的 agent 仍能以 `UserMessage` 注入）。
  6. kernel op 默认继承 `sessionTrusted` 风险；缺 mid-command 批准通道；后台任务身份/撤权未闭合。
  7. shell 脚本"默认 side_effect"只是门禁不是隔离。
- **定稿 blocker**：5 条（shadow、Session 权威、A 系列、FS、批准通道与 mail 围栏）。

## 3. v0.3 关闭情况（对照白皮书 §11.3 / §12）

| Blocker | v0.3 处理 | 位置 |
|---|---|---|
| `pigo` 不可 shadow 的错误论证 | 三层机制：`interp.CallHandler` 前置重写（先于 `Funcs` 查找，覆盖 `eval`）→ `command` 路径双名注册（字面名 `pigo` + 内部名 `__pigo_kernel__`）→ `parseProgram` AST 守卫（纵深） | §4.9、§8.2 漏洞 2、§12 假设 A |
| `fs-view` 双路径可行性 | interp handlers 全量可注入；`shcoreutils@v0.2.2` 无 FS Option，列 (a) 自建中间件 / (b) 上游 `WithFS` / (c) argv 预检不推荐；A3 验收含降级标注；外部进程不在进程内拦截（`AllowedExec` 白名单） | §8.2 漏洞 3、§8.3、§9 A3、Q12 |
| Session 权威双写 | `hostmanager` 为唯一权威；内核 `ProcessTable` 的 Session 行经 `kernelapi.SessionSource` 只读投影；`SessionFactory` 事务顺序写明；A4 验收改为"投影即真相" | §4.1、§4.4、§5.1、§6.1、§9 A4 |
| `Permission` 缺 namespace/转义 | 结构化 `Permission{Namespace, Rule, Principal, Effect}`；canonical 串 `<principal>\|<namespace>\|<kind>:<id>:<op>` + `\` 转义（覆盖 MCP URI）；判定器合并为 deny-overrides + absence 走交互路径 | §4.10、§7.3 |
| A 系列 DAG/验收倒置 | A0→A1 串行；A2 缩到单 Kind（memory）单反查、进程内；A3 用默认 namespace；A6 拆 A6a/A6b/A6c；A10 依赖 A4；A12 拆 A12a/A12b；DAG 检查列末尾 | §9、§10.1 |
| MCP `Safety()` 不可行 | `mcp_*` 保持 fail-closed；MCP resources 作为 `mcp.<server>` Kind 适配器走自己的 op 分类；不改 `toolsafety` 白名单 | §7.3 |
| A12 挤在一起 / SSE 复用 | A12a 本地、A12b 远程 + `shell.session`；交互 shell 走独立双向流通道，不复用 SSE 订阅帧 | §4.9.1、§9 A12a/A12b、§10.1 风险 7、Q14 |
| Instruction 归类与背压 | 降级为观测数据（不在 8 个一等公民中）；独立叶子包 `internal/instruction`；有界环形缓冲 512 + 丢弃计数 + `RunID/Seq` 由 `agenthost` 补齐 | §4、§4.8、§6.1、§9 A10 |
| 默认信任继承 / mid-command 批准 | `Authorizer` 返回 `Allow\|Deny\|Ask`；`Ask` 走 `permission.request`；内核 op 默认不继承 `sessionTrusted`；`denySideEffects` 约束；缓存键含五元组；后台任务身份快照 | §4.10、§8.2 漏洞 1/7 |
| mail 模型层围栏 | 注入内容带系统前缀 + `Origin` 持久化 + 来源不明拒绝 | §4.6、§8.2 漏洞 4 |
| 扩展协议语义/ops/一致性 | `protocolVersion ∈ {2}`、缺省 v1、错误码；封闭核心 op 集 + 自定义 op 映射 read/write；一致性测试套件；shell 脚本无隔离能力声明 | §7.1、§7.2 |
| `*FromTools` 计数 | 改为 10 处（`assemble.go:111-116` 六处 + `368`、`reload.go:124/138/241`） | §1.2、§9、§10.1、§14 |
| `Class()` 笔误 | 注明现状无分类；`kernelshell` 子命令声明 `Operation`，未声明默认 `side_effect` | §4.9、§8.2 漏洞 6 |
| A0 per-session 语义 / memory 迁移 | A0 默认本会话，跨会话在 A5 定义；memory A2 为 host 级、A5 重键迁移方案写明 | §6.4、§9 A0/A5、Q13 |

## 4. 未决事项（待后续 spec 或实现前拍板）

1. **coreutils FS 强制路径**：(a) 自建中间件（98 个 programs 包）vs (b) 上游 `WithFS` patch —— Q12，A3 spec 定。
2. **`Namespace.AllowedExec` 默认值** —— A5 spec 定（空 = 不允许外部程序）。
3. **memory 在 namespace 化的迁移形态**（加列 vs 按 `<ns>/` 子目录）—— A5 spec 定。
4. **A0 配置视图跨会话传播语义** —— 默认本会话，A5 定义传播。
5. **`mcp_*` 工具是否在 A11 改走内核 Kind** —— A11 评估。
6. **MiniMax-M4 评审** —— 第一轮未完成；可在定稿前补跑（非阻塞：另外三家已覆盖主要意见）。
7. **文档范围外的真实实现**：NAS（chroot/namespace/seccomp/容器）留给独立沙箱设计，不在本白皮书承诺。

## 5. 评审方法备注

- 两轮评审均为独立子代理（fresh context），输入为白皮书全文 + 仓库路径，要求引用章节号与代码路径/函数名；第二轮为定向提问（逐项回查 + 目标问题清单）。
- 第二轮评审前，已用 `go list`、`grep` 与阅读 `mvdan.cc/sh`、`charm.land/turtle` 源码核实关键事实（`Runner.call` 解析顺序、`CallHandler` 时序、`eval`/`command`/`alias` 内建、`shcoreutils` 无 FS Option、`toolsafety` 包白名单等），据以修订 v0.3。
