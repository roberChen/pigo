# 压缩总结超限恢复与降级兜底设计（v7）

本文件定义“压缩总结内容过长导致会话持续无法继续”的修复方案。按项目约定，先完成独立只读设计评审，评审通过后再提交设计并实现。本文件是
`tasks/spec-context-integrity-followup.md`（v29）的**当前单次调用压缩路径专项热修订**，不是对 C1 分块压缩的重新设计；明确的修订范围见 §10。

修订记录：v1 经 MiniMax-M4、DeepSeek-V4-Pro 独立评审均 REJECT；v2 补齐 loop/host/TUI 的 provider 异常中断与粘性门控、错误分类、草稿捕获、链式压缩输入、fit 兜底、可恢复性元数据和测试矩阵；v3 根据 MiniMax-M4 二轮评审（N-01..N-21）修正 TUI 事件流可达性、快照顺序、TUI 命令白名单、取消/上下文语义、`Compact` fit 预算归属、`/rebuild` 降级元数据边界、第一轮裁剪记录、失败判据矛盾、`BudgetExhausted`、`CarryForward`、章节标题与测试归属；v4 根据 MiniMax-M4 v3 评审（V-01..V-14）与 DeepSeek-V4-Pro v3 评审（N-1）修正远程快照同步例外、setter 门禁、配置门禁拆分、重写格式失败判定及若干精度项；v5 根据 v4 评审修正 hostremote 锁外同步刷新（避免 seqMu 自重入死锁）、setter/命令门禁统一、格式失败候选优先级及若干精度项；v6 根据 v5 评审修正远程刷新失败时不再保守伪造 provider 门控（改为 resync 到权威快照后再投递），并明确 in-flight/ between-attempts 命令与 setter 门禁分层；v7 不再为远程 provider-held 引入任何同步刷新/锁或重同步机制，改用既有 wire `retrying` 字段作为“压缩态未释放、等待显式重试”的兼容载体（无 schema 变更），并修正 setter 门禁对普通 run 的回归。

## 1. 目标、非目标与硬约束

### 1.1 目标

1. **摘要内容超限永不永久失败**：第一轮/重写/装配检查/`CheckPostCompactionFit` 的摘要侧超限，最终必须通过“一次重写 → 确定性硬截断 → 最小确定性检查点 + fit 收缩”安装可用的检查点并让会话继续。
2. **第一轮正常流式**：不新增客户端流中预算守卫；只有 provider 硬输出上限（`StopReasonLength`）或 provider/transport 异常结束流。
3. **一次重写，不重试**：第一轮结果超限/不可用时，保留第一轮草稿，只发起**一次**同模型、同 provider 的重写（rewriteOnce）。不存在 strict 重试、二次 rechunk、多轮 condense 或自动重试循环。**显式偏离**：若在保留全部真实用户输入、裁光最早非用户输入并收窄输出上限后，重写 prompt 仍放不进模型窗口，则不发送超限请求，允许 0 次重写并直接进入 §6 硬截断（H1 仍由硬截断/最小检查点保证）；这是对“必须有一次重写”的唯一已声明例外。
4. **重写输入顺序**：固定规则放 system prompt；user 正文顺序为可选 `<previous-summary>` / `<previous-user-instructions>` → `<transcript>`（压缩窗口全量 transcript，超长时按 §5.2 裁剪）→ `<first_summary>`（第一轮草稿，始终最后）。
5. **不切换模型/provider**：同一次压缩内的第一轮与重写固定使用当前已解析的同一模型、provider、endpoint 与流配置；不尝试备用模型，不因超限/失败切换 provider。
6. **重写失败 → 硬截断 + 提示安装**：内容/长度/空输出/格式失败（重写输出缺失可识别 `## ` 标题、未闭合分析/指令标签、重复或非末尾指令块等，见 §5.3）时，对已有候选总结做确定性硬截断并附加显式 marker/提示；无可用总结时使用最小确定性检查点。
7. **Provider 异常 → 直接中断会话并保持压缩模式**：不重试、不换模型、不硬截断、不安装检查点、不修改上下文；拥有压缩门控的 host/TUI（本地和远程）保持压缩门控/等待重试状态，直到 operator 显式修复后重试。
8. **可恢复性**：所有截断/省略都产生显式 marker、机器可读的降级元数据与提示；完整原始历史仍保留在 session JSONL，供后续会话历史搜索/查看工具及 A1 artifact 捞回。

### 1.2 非目标

- 不实现会话历史搜索/查看工具，也不新增会话 schema 版本；只为它保留稳定、可定位的 marker 与 `Coverage`/消息范围信息。
- 完整粘性压缩门控只覆盖已有门控载体的 host/TUI（本地与远程）；REPL/headless/子代理/ACP 的 provider 异常行为按 §7.3 矩阵声明，不新增私有持久门控。
- 不实现 v29 C1 的 48 分块/256 调用模型、C11 的 A1 归档裁 tail、C2 的完整 `outCap` 迭代；当前单次调用路径与这些规格的接续见 §10。
- 不新增“备用模型总结”或模型择优策略；不改变正常 assistant 流式输出/工具执行语义。
- 不把 provider 异常伪装成可继续的最小检查点。

### 1.3 冻结不变量

- 安装成功（包括降级安装）必须是一次真正的历史替换：`ErrorMessage == "" && !Retrying && SummarizedCount > 0`，从而触发 `OnHistoryCommit` 与 compacted 持久化路径；上下文、`FirstKeptIndex` 与持久化校验保持一致。
- `BeforeCompaction` 在第一次模型调用前持久化完整未压缩上下文的安全顺序不变。
- 失败/**Provider 异常**不安装检查点、不修改 `agentCtx.Messages`、不移动 `FirstKeptIndex`；`BeforeCompaction` 与 `ResponseMeta.MarkStale()` / `compactionBlocked` 在首次调用前已发生的既有 C14 行为保持不变。
- 取消（cancelled）不安装检查点、不移动 `FirstKeptIndex`，但既有 `finish()` 的 `recordCancelledTurn` 行为保持不变：它可能向上下文写入一条终态 assistant 消息（不是检查点），以保证 resume 能看到未回答的提问；取消的上下文断言必须与 provider 异常的“上下文完全不变”分开测试。
- 不移动 `FirstKeptIndex` 到更大的消息索引（C11 §3.12.1）；硬截断只缩检查点文本，不通过前移 cut 或静默丢弃 tail 来满足 fit。
- 不改 `tasks/spec-acp-osc.md`、冻结 host wire DTO 的必需字段或已有事件 JSON 字段语义；新增内部字段不得改变既有 wire 输出，除非以 `omitempty` 可选字段并同步 golden/兼容测试。

## 2. 错误分类与判定表

分类函数集中在 `internal/compaction`，所有调用方（自动、手动 `/compact`、`/rebuild`、子代理）使用同一分类，不能各自猜测错误字符串。

| 情形 | 判定 | 归类 | 行为 |
|---|---|---|---|
| `stream()` 构建失败、流 `StreamErrorEvent`、`Result(ctx)` 返回错误、HTTP 非 2xx、鉴权/限流/超时/网络/流读取错误 | transport/provider 层 | **provider exception** | 立即中断当前会话/run；同一次压缩不重试、不换模型、不硬截断、不安装；host/TUI 保持压缩模式 |
| `StopReasonError` 且 `ctx.Err() == nil` | provider 错误终端 | **provider exception** | 同上 |
| `StopReasonAborted` 且 `ctx.Err() == nil` | provider 主动 abort | **provider exception** | 同上 |
| provider adapter / compaction 调用 panic（经 recover） | 实现/运行时异常 | **provider exception**（记录 panic 堆栈日志） | 同上；不把它当内容失败硬截断 |
| `ctx.Err() != nil`（用户 Esc/Ctrl-C/Close）或取消导致的 `StopReasonError`/`StopReasonAborted` | 上下文取消 | **cancelled** | 中断当前 run；不重试、不安装、不移动 cut；既有 `recordCancelledTurn` 终态 assistant 行为保留（见 §1.3）；**结束压缩模式**（保持现有取消逃生舱与 `Retrying=false` 终态） |
| 第一轮/重写返回 `StopReasonLength` | 命中 provider 硬输出上限 | **内容超限** | 保留已生成草稿；第一轮 → 一次重写；重写 → 硬截断 |
| 正常 stop（`StopReason` 为 `end_turn`/`tool_use`/空字符串/其它非 `error`/`aborted`/`length` 值），但 `textOf` 去空白为空或只有 thinking（现有正常归一化语义不变；严格剥离规则只用于降级候选，见 §4） | 内容侧空/不可用 | **内容超限/不可用** | 第一轮 → 带空 `<first_summary>` 做一次重写；重写仍失败 → 硬截断/最小检查点 |
| 正常输出但 `checkSummaryBudget` 或装配检查超限 | 摘要内容超限 | **内容超限** | 第一轮 → 一次重写；重写 → 硬截断 |
| **(A) 配置门禁**：`budget.Disabled && EffectiveInputTokens < MinSummaryInputTokens(4096)`（`manual_compact.go`/`rebuild.go` 既有早退） | 配置不可用，自动压缩本就关闭且 `KeepRecentTokens` 未夹紧 | **配置/结构性错误** | **保留**现有清晰错误 `ErrNoRoomForConversation`（带 effective/min 信息）；不路由到最小检查点、不调用模型、不修改上下文 |
| **(B) prompt 预算不足**：`summary.go` 发起 provider 调用前 `ErrNoRoomForConversation`（固定 prompt 放不进输入预算） | pre-provider prompt 预算失败 | **内容/预算超限** | 不调用该轮 provider；第一轮 → **最小确定性检查点**（无草稿可截断）；重写 → 放弃重写，硬截断第一轮草稿 |
| 重写输出为空、仍超限、`StopReasonLength`、或**重写格式校验失败**（见 §5.3：无任何模板 `## ` 标题、未闭合 `<analysis>`/`<user-instructions>`、多个指令块或指令块后仍有非空白内容）；指令块缺失本身**不**失败 | 内容/格式侧重写失败 | **重写失败** | 不再调用模型；硬截断最佳候选；缺失指令块按既有 ledger 回退到 previous block 并记录降级提示 |
| 第一轮在摘要预算内，但重建上下文 `CheckPostCompactionFit` 失败 | fit 预算失败 | **fit 超限** | 先确定性收缩检查点（含最小检查点）再复检；仍失败才是结构性错误 `ErrCompactedContextStillTooLarge` |
| 最小检查点 + 保留 tail 仍超 `FitInputTokens`、`cut > persisted`、持久化失败 | 结构性不可能 | **structural** | 保持现有明确错误；不静默丢弃、不装伪检查点 |

补充判定：

- 空响应/只有 thinking 是**内容失败**，不是 provider 异常：当前 `summary.go` 已在正常 stop 时返回内容错误，本设计明确把它路由到重写/兜底，避免 provider 健康却永久死锁。
- “无法解析的响应”区分两层：transport/协议层解析失败属于 provider exception；HTTP 200 但文本无法形成总结属于内容失败。
- 重写失败的精确判据**仅限**：
  1. `StopReasonLength`；
  2. 重写 prompt 因预算放不下而未调用；
  3. 重写输出经 §5.3 格式校验失败：`strings.TrimSpace(summary) == ""`；或归一化后的 summary 正文中没有任何模板可识别的 `## ` 标题（`## Goal` / `## Constraints & Preferences` / `## Progress` / `## Key Decisions` / `## Files & Code Map` / `## Errors & Failed Attempts` / `## Next Steps` / `## Critical Context`）；或 `<analysis>` 开标签未闭合；或 `<user-instructions>` 开标签未闭合；或存在多于一个 `<user-instructions>` 块；或 `<user-instructions>` 闭合块之后仍有非空白内容；
  4. 最终装配/预算超限（`checkSummaryBudget` 或装配检查）。
  **不**要求所有 8 个标题齐全（只要求至少一个可识别标题）；指令块**缺失**不判失败，仍由 `buildUserInstructions` 按现行规则回退到 previous block（不是第一轮 digest，见 §9）并记录降级提示。判定表与补充判定冲突时以补充判定为准。
- 所有分类必须在 `ctx.Err()` 检查之后进行，确保用户取消优先于 provider 错误。

## 3. 总体状态机

```text
Compaction 开始（同一模型/provider；Attempt=1；不再有 strict 重试/自动重试）
  ├─ first summary（流式；当前 max_tokens 硬上限；流后检查）
  │    ├─ provider exception → §8 中断会话 + 保持压缩模式（不重写/不截断/不安装）
  │    ├─ cancelled → 结束压缩模式（不安装/不移动 cut；既有 recordCancelledTurn 终态行为保留）
  │    ├─ 正常可用且预算/fit 通过 → 安装（正常成功）
  │    ├─ 内容超限/StopReasonLength/空输出/ErrNoRoomForConversation
  │    │      └─ 若摘要 prompt 无空间（来源 B）：不调用模型，直接最小检查点（无草稿可截断；来源 A 配置门禁在调用前报错）
  │    │      └─ 否则保留 raw 草稿 → 一次 rewriteOnce
  │    │             ├─ provider exception → §8 中断会话 + 保持压缩模式
  │    │             ├─ cancelled → 结束压缩模式（同上）
  │    │             ├─ 重写成功且预算/fit 通过 → 安装（含输入裁剪 marker）
  │    │             └─ 重写失败（§2）→ hardTruncate 最佳候选 → 复用正常 CompactionResult 装配（含 CarryForward）→ fit 复检 → 安装
  │    └─ 摘要预算内但 fit 失败 → Compact 内确定性检查点收缩（含最小检查点）→ 复检 → 安装或 structural
  ├─ 无有效 cut point / 空窗口 → 发一个 Retrying=false、SummarizedCount=0 的 no-op 终态事件并清 gate
  └─ 任何安装（正常或降级）后若 post tokens 仍 ≥ TriggerTokens → 设置本地 RunConfig.budgetExhausted 抑制（§6.4）；结构性永久失败也设置该抑制，避免每 turn 重压缩
```

整次 `Compact` 在当前单次调用路径最多 **2 次 provider 调用**（第一次总结 + 一次重写）；`ErrNoRoomForConversation`、取消、provider 异常、重写 prompt 放不下时少于 2 次；没有第三次调用或隐式重试。重写 prompt 预算不足时允许 0 次重写（§1.1.3 的显式偏离），直接硬截断第一轮草稿。

## 4. 第一轮草稿捕获契约

当前 `generateSummaryOutputWithProgress` 在 `StopReasonLength`、预算超限和空输出时返回 `(nil, err)`，会丢失草稿；v3 改为返回可携带草稿的结果（实现可使用 `SummaryDraft` 或等价结构）：

- 字段至少包含：`Raw`（`textOf(final.Content)` 原文，保留文本与顺序）、`StopReason`、`ContentOverLimit`/`Truncated`、`Empty`、`Error`（如 transport 错误则不作为草稿返回）。
- `StopReasonLength`、`checkSummaryBudget` 失败、`ErrNoRoomForConversation` 以及正常 stop 但空文本时，调用方都能拿到 `Raw`（可为空）及分类；`compact.go` 不再因 `.err` 丢掉第一轮文本。
- 送入重写 `<first_summary>` 的内容是**未经 `stripAnalysis`/`splitUserInstructions` 修改的 raw 草稿**，以便模型看到完整第一轮结果（包括截断处）；空草稿用空字符串占位。
- **归一化作用域（避免静默改变正常路径）**：
  - 正常成功安装（第一轮可用或重写成功）继续使用现有 `stripAnalysis`/`splitUserInstructions` 语义，不改变其未闭合标签回退规则（`summary_analysis_test.go`、`userinstructions_test.go` 的现有断言保留）。
  - 只有进入 §6 降级候选（hard truncate/最小检查点）时才使用更严格的归一化：
    1. `stripAnalysis`；若 `<analysis>` 只有开标签而未闭合，截断发生在分析阶段，该候选可用 summary 视为空（不能把分析文本当总结安装）；原始 raw 仍保留在日志/session 中。
    2. `splitUserInstructions`；若 `<user-instructions>` 未闭合或被截断，从 summary 正文剥离该残余块；指令 ledger 按 `buildUserInstructions` 现行规则回退到 previous block（见 §9），并记录降级。
    3. 严格归一化后 `strings.TrimSpace(summary) == ""` 视为空候选；两个候选都空则最小检查点。
- 第一轮在流式阶段**不新增任何客户端预算中断**：当前预算检查本来就在流结束后（`summary.go` drain 后检查）；保留现有 `max_tokens` 计算（`computeSummaryMaxTokens`，受 reserve、模型上限、`hardSummaryOutputTokens` 与输入预算约束）。客户端 `max_tokens` 是 provider 硬生成上限的一部分，`StopReasonLength` 按内容超限处理；不另增流中截断。
- 第一轮 `checkSummaryBudget`（summary + instructions + file ops 的装配检查）失败时不能丢弃 `SummaryOutput`：保留 raw、归一化后的 summary、指令块、file ops 供重写/硬截断复用。
- 任何安装（普通或降级）若需追加裁剪 marker，**必须先追加 marker 再执行 `checkSummaryBudget`/装配检查**；若追加后超限，则转为 §6.2 确定性收缩，不能以超限摘要安装。
- **第一轮输入裁剪报告**：第一轮现有 `boundConversation` 丢弃 transcript part、以及 `truncateToFit` 截断 `<previous-summary>`/`<previous-user-instructions>` 时，草稿/结果必须携带 `FirstRoundTrimReport`（哪些 part/多少字节被丢弃、previous 段是否截断）。任何安装（普通或降级）若基于被裁剪的第一轮输入，都必须在 `CompactionDetails.Degradation` 记录 `FirstRoundTrimmed=true`、`FirstRoundOmittedBytes`、`FirstRoundOmittedParts`、`PreviousSummaryTrimmed`/`PreviousInstructionsTrimmed`，并在检查点 marker 与提示中说明“本检查点由被裁剪的第一轮输入生成”；不得静默安装。

## 5. 一次重写（rewriteOnce）

### 5.1 调用约束与输入顺序

- 只在第一轮属于“内容超限/空输出”且不是 `ErrNoRoomForConversation`、provider exception、cancelled 时发起；每次 `Compact` 最多一次。
- 固定使用第一轮同一 `model`、`provider`、endpoint、`SummaryStream`/认证与输出配置；不创建备用 stream，不换模型。
- **独立组装函数**，不复用当前会把 `base`/addendum 追加到末尾的第一轮 prompt 组装：
  - system prompt：固定的 rewrite 指令 + 正常总结的输出格式/11 节模板 + `PromptInstructionsAddendum`（要求末尾唯一 `<user-instructions>` 块）。固定规则与输出格式只放 system prompt。
  - user 正文严格按以下顺序，且 `<first_summary>` 必须是最后一段，其后不得再追加模板、addendum 或指令：
    1. 可选 `<previous-summary>...</previous-summary>`（链式压缩时保留上一检查点内容）；
    2. 可选 `<previous-user-instructions>...</previous-user-instructions>`；
    3. `<transcript>...</transcript>`（本次压缩窗口 `msgs[start:cut.FirstKeptIndex]` 的全量 transcript，必要时按 §5.2 裁剪）；
    4. `<first_summary>...</first_summary>`（第一轮 raw 草稿，最后）。
- 重写从 user 消息取全量 transcript；不得只给摘要而不给 transcript，也不得把第一轮结果放在 transcript 之前。
- 重写是用户不可见的第二次调用：不再次发 `CompactionStart`，不转发 `CompactionProgressEvent`（丢弃进度更新，保持 Attempt=1），避免 REPL/TUI 把重写当作新 attempt；日志记录 `phase=rewrite`，最终只发一个 `CompactionEvent`。
- 重写 system prompt 使用与第一轮相同的标准总结模板正文（8 个 `## ` 标题）与 `PromptInstructionsAddendum`，不套用 update 模板把 previous 内嵌正文的逻辑；previous 段只通过 §5.1 的前导标签传入。
- 重写不额外放宽输出上限，并允许用现有 `capOverride` 收窄：`rewriteMaxTokens = min(computeSummaryMaxTokens(...), maxSummaryOutputTokens=8192)`，若 `model.MaxOutputTokens > 0` 再取其较小值（零值表示未知，不当作 0 上限）；收窄 `max_tokens` 会按 `summaryRequestBudgetChars = (inputBudgetTokens - maxTokens - 1) * 4` 增加可用输入字符预算，且重写本身目标更短。绝不换模型/provider，也不放宽第一轮设置。

### 5.2 全量 transcript 与裁剪

重写请求必须包含压缩窗口的**全量 transcript**；只有当完整 prompt 超出模型输入预算时裁剪，且裁剪对象严格限定为**最早的非用户输入**。

定义（使用 `agentcore` 既有谓词）：

- **真实用户输入**：`agentcore.UserMessage` 且 `Origin == ""`（非 `IsSynthetic()`，排除 subagent report、hook guidance、goal continuation、compaction carry-forward、orphan tool result）；用户消息中的文本和图片/附件都完整保留（序列化为 `[image: ...]` 等既有 marker，不丢弃）。
- **非用户输入**：assistant 文本/thinking、tool call、tool result、图片/附件、`CompactionMessage`、所有 synthetic user message。
- **原子组**：一个 assistant 消息若含 tool call，则它与所有 `ToolCallID` 匹配的 `ToolResultMessage` 组成一个原子组；移除时整组移除，不能留下孤立 call 或孤立 result。孤立 tool result 自身为一个非用户单元。普通 assistant 文本/thinking 消息各自为一个非用户单元；synthetic user message 各自为一个非用户单元。
- 裁剪在 `[]agentcore.Message` 层进行（在序列化为 transcript 之前决定保留哪些消息），顺序确定性：按消息索引从最旧到最新寻找非用户单元，整组移除，直到 prompt 满足输入预算。重写使用**全量序列化**（不套用既有 `conversationPartsForWire` 的单 part `thinkingMaxChars`/`toolResultMaxChars` 截断）；保留消息的文本/thinking/tool 内容完整输出，只允许按 §5.2 整条/整组移除，不得在单条消息内部静默截断。
- 每次移除（或按确定性顺序合并后的若干非连续单元）在 transcript 中对应位置写入稳定 marker（包含被移除消息索引列表/区间、省略字节数、session 原文保留提示），索引不得用连续范围掩盖被保留的用户消息；例如：

```text
> [compaction: transcript trimmed for rewrite; omitted oldest non-user message groups at indices 1,2,4 (1234 bytes); full history retained in session JSONL]
```

- **绝不截断或移除真实用户输入**。如果所有非用户输入都移除后仍超出输入预算，则不调用 provider：归类为重写失败，直接进入 §6 硬截断（此时第一轮草稿仍然可用）。
- 输入预算计算必须使用现有 token/字符约定（`charsPerToken=4`，`summaryRequestBudgetChars`）：`budgetChars = summaryRequestBudgetChars(inputBudgetTokens, rewriteMaxTokens)`；先扣除 system prompt、rewrite 模板+addendum、标签包装、marker 预留与 `<first_summary>`。`<previous-summary>`/`<previous-user-instructions>` 如存在，按第一轮同样的份额上限（分别最多占剩余预算的 1/4 与 1/8）用新的确定性 UTF-8 安全裁剪函数截断并写 marker，截断字节记入 `Degradation.PreviousSummaryTrimmedBytes`/`PreviousInstructionsTrimmedBytes`；**不允许截断 `<first_summary>` 或真实用户输入**。剩余预算全部给 transcript；若扣除后的 transcript 预算为 0 或固定 prompt + 必要 previous/first 段本身放不下，视为重写失败（不调用 provider）。未知窗口（`budgetChars < 0`）不裁剪；链式压缩下 previous 段按比例截断是明确取舍，不因此放宽用户输入保留规则。
- 裁剪顺序与字节计算必须确定性、UTF-8 安全，不允许切碎 rune 或破坏消息边界；禁止复用 `boundConversation`/`truncateToFit`/`capFileListBlock` 作为生产裁剪实现（它们是 C1 §3.2.9/C2 §3.3.4 禁用的旧有损 helper）；新增纯函数并单测。

### 5.3 重写输出解析与失败判定

- 重写输出使用**重写专用格式校验**（不影响第一轮正常安装的既有语义）：
  1. `<analysis>` 只能成对出现；开标签未闭合 → 格式失败；闭合后 strip 出正文。
  2. `<user-instructions>` 若出现，必须恰好一个、成对闭合、位于全文末尾（闭合后只允许空白）；否则格式失败；完全缺失不是失败，由 `buildUserInstructions` 回退。
  3. 剥离 analysis 与合法末尾指令块后的 summary 正文必须至少包含一个模板可识别的 `## ` 标题（见 §2 补充判定）；否则格式失败。
  4. 格式失败归入 §2 “重写失败”，不安装该输出，进入 §6；该格式失败输出**不进入 §6.1 候选**（候选仍按“可用重写 partial/第一轮草稿”顺序选择，因此通常回退第一轮草稿）。
- 通过格式校验后，重写输出与第一轮正常安装使用同一正常归一化链路：`stripAnalysis` → `splitUserInstructions` → `buildUserInstructions`（缺失/不完整指令块按既有回退逻辑，回退到 previous block，不单独判失败，并记录降级）。
- 重写输出必须满足与第一轮相同的 `checkSummaryBudget` 与装配预算检查；若成功且 `CheckPostCompactionFit` 通过，则安装重写结果（`Summary`/`UserInstructions`/file ops）。
- 若重写输入发生过裁剪，安装的检查点必须在正文 marker 与 `CompactionDetails.Degradation` 中记录（重写成功也不能静默消失），并发出用户提示。
- 若重写输出通过 `checkSummaryBudget` 但 `CheckPostCompactionFit` 失败：进入 §6.2 第 6 步的确定性检查点收缩（含最小检查点）；不再次调用模型。
- 重写失败仅按 §2 的精确判据处理；失败后不再调用模型，直接进入 §6。

## 6. 硬截断与最小确定性检查点

### 6.1 候选选择

重写失败或来源 (B) 的 prompt 预算不足（`summary.go` 的 `ErrNoRoomForConversation`；来源 (A) 配置门禁不进入此处）时：

1. 重写输出非空且归一化后可用（即使超限/`StopReasonLength` partial）→ 候选为重写结果；
2. 否则第一轮草稿归一化后非空 → 候选为第一轮结果（优先保留 `StopReasonLength` 的 partial，不丢弃）；
3. 两者都无可用文本 → 构造最小确定性检查点（来源 (B) 的第一轮无草稿，直接到本分支）。

“已有总结”指当前可用的最佳总结候选：重写 partial 若存在优先（它基于全量 transcript + 第一轮结果），否则使用第一轮结果；第一轮草稿永不丢弃，未选为候选时其内容仍由 session JSONL 与降级元数据/marker 记录。

链式压缩时，`<previous-summary>`/`<previous-user-instructions>` 已进入重写 prompt；若重写无法进行，旧检查点原文仍在 session JSONL 与 `BeforeCompaction` 记录中，降级元数据与 marker 显式标识未完整保留，后续会话历史工具可恢复；不把旧摘要静默当作完整保真结果。

### 6.2 预算与结构优先级

当前常量口径（本热修订沿用，直至 C2 `outCap` 落地）：

- 单条检查点文本预算：`min(maxSummaryBytes=64KiB, hardSummaryOutputTokens=12288 × charsPerToken(4)) = 49152 bytes`；`checkSummaryBudget` 同时检查两者。
- 装配预算：`CompactionMessage{Summary: summaryWithFileOps, UserInstructions: instructions}.Text()` 必须通过 `checkSummaryBudget`。
- 输入预算：`summaryRequestBudgetChars(inputBudgetTokens, maxTokens)`，`maxTokens` 由 `computeSummaryMaxTokens` 决定；重写和第一轮使用相同规则。
- 安装 fit 预算：`CheckPostCompactionFit` 使用 `ResolvedBudget.FitInputTokens`（C15 单一预算模型）。
- 这些数值/函数集中在 `internal/compaction`，测试以它们为唯一真值，不另造新常量；C2/C1 落地后由同一函数替换为 `outCap`/`ResolvedBudget`，本设计不改调用方契约。

硬截断纯函数 `hardTruncateCheckpoint`（确定性、无模型调用）：

1. 输入候选归一化 summary、file ops 字符串、`UserInstructionBlock` 与预算上限。
2. 先保留用户指令 section 与文件操作列表的既有预算份额（`maxInstructionDigestChars`/`maxFileListChars` 的既有构造结果）；若仅这两者已超预算，则确定性裁剪文件清单条目（按 `computeFileLists` 的字母稳定排序保留前缀，不声称保留“最新”）和 instruction digest，附加 marker；仍不可行则进入最小检查点。**硬截断不额外删除 verbatim 用户请求**；`buildUserInstructions`/`applyVerbatimBudget` 既有 ledger 预算降级（最旧条目先降级/丢弃）保持不变，一旦发生须记入 `Degradation` 并在 marker/提示中说明。
3. summary 正文获得剩余预算（预留最终 marker 字节）。按模板真实的逐字 `## ` 标题与结构优先保留（`### ` 子节随父节整段保留或整段降级）：
   - 最新用户请求/目标：`## Goal`（含 carry-forward/最新真实用户输入）；
   - `## Constraints & Preferences`（含用户约束）；
   - `## Progress`（`### Done` / `### In Progress` / `### Blocked`）；
   - `## Next Steps`、`## Critical Context`；
   - `## Key Decisions`；
   - `## Files & Code Map`（含 `codeMapHeading` 契约；预算不足时至少保留该标题行 + marker，不静默丢失 contract heading）；
   - `## Errors & Failed Attempts` 及低优先级细节。
   能完整保留的章节整段复制；不能完整保留的章节在 UTF-8 rune 边界截断并写入 marker；不得裸切 `text[:n]`。若候选没有可识别章节，按上述优先级保留头部并截断尾部。
4. 在 summary 末尾追加固定格式 marker，包含省略字节数、被覆盖消息范围（`CoveredMessages`/cut 信息）与会话记录提示，例如：

```text
> [compaction: summary hard-truncated; omitted N bytes; covered messages START..K; full history retained in session JSONL; use session history tools to recover details]
```

5. 重新装配检查点并执行 `checkSummaryBudget`；若失败继续按同一优先级收缩，直至通过或降为最小检查点。
6. 对重建后的上下文执行 `CheckPostCompactionFit`。若失败，继续确定性收缩 summary（保留 marker，可逐步降为最小检查点）；**禁止**移动 `FirstKeptIndex` 或静默丢弃 tail（C11 §3.12.1）。唯一归属：`Compact`/`CompactWithProgress` 接收 `ResolvedBudget`（见 §11.1），由 `compact.go` 内的单一收缩循环完成这些复检，避免 loop/manual/rebuild 三处重复实现；runtime 调用方保留最终防御性检查。只有最小检查点 + 保留 tail 仍超 `FitInputTokens` 时，才返回结构性 `ErrCompactedContextStillTooLarge` 永久错误；该错误不是“摘要太长”导致的永久失败。
7. **降级装配尾部与正常路径一致**：任何降级结果都必须复用正常 `CompactionResult` 装配：保持 `FirstKeptIndex = cut.FirstKeptIndex`（不移动）、`TokensBefore`、`Details`（含 ReadFiles/ModifiedFiles 与 `Degradation`）、`CarryForward = selectCarryForward(msgs, start, cut.FirstKeptIndex, prevInstructions)`；重建后若保留 tail 没有可锚定用户消息且窗口/previous verbatim 存在可用锚点，仍由 `RebuildContext` 插入 carry-forward；纯 synthetic 无锚点会话保持现有无锚点行为，不承诺 `HasAnchorableUser` 恒真。

### 6.3 最小确定性检查点

当所有候选为空、归一化后无总结文本，或 `ErrNoRoomForConversation` 导致无法调用模型时，构造最小检查点（不调用模型）：

- 标题/first line 明确 `## Compaction Recovery` 或等价稳定结构；
- 包含最新真实用户请求（从窗口/上下文尾部取，UTF-8 安全截断）；
- 包含可用的 `UserInstructions`（previous block 或从窗口提取的 verbatim 用户请求，按既有 `applyVerbatimBudget` 规则处理；既有降级记入 `Degradation`）；
- 包含文件操作列表的预算内摘要；
- 包含明确 marker/提示：`summary generation unavailable or empty; installed minimal checkpoint; full history retained in session JSONL`；
- 经过与 §6.2 相同的装配预算、`checkSummaryBudget`、`CheckPostCompactionFit` 收缩；若最小检查点 + 保留 tail 仍不能 fit，才报结构性错误。

### 6.4 降级安装后的防循环

- 任何安装（正常或降级）成功后，如果重建后估计 token 仍 `>= TriggerTokens`，或发生结构性永久失败，设置 `RunConfig.budgetExhausted`（§3 与 §6.4 一致，不限于降级安装）（与 `compactionBlocked` 并列的新字段，语义对应 C11/C14 的 `BudgetExhausted`）：`maybeAutoCompact` 在 `compactionBlocked` 之后检查它在整个 run 内持续生效；`compactionBlocked` 仍按 response epoch 在每次成功 assistant response 后复位，**不得**用现有 `compactionBlocked` 代替它（多 turn 工具 run 中每 turn 会被清掉）。`budgetExhausted` 仅在新 run / 新真实用户 turn 构建新 `RunConfig` 时复位；显式 `/compact` 走手动路径，不检查该抑制（仍遵守同一压缩流程）；同 run 内续写/steering turn 不重复自动压缩。抑制生效期间若上下文继续增长越过 `FitInputTokens`，主 turn 会以 provider 错误结束当前 run；新 run 重新评估，不视为永久失败。
- 日志记录 `degraded=true`、`hard_truncated=true`、`omitted_bytes`、`rewrite_used`、`transcript_trimmed_messages`、`tokens_before/after`。
- 降级安装是成功安装：满足 §1.3 的 `ErrorMessage=="" && !Retrying && SummarizedCount>0`，触发 `OnHistoryCommit` 与 compacted 持久化；不得进入 retry 状态。

### 6.5 降级提示与 `checkpoint.md` / `/rebuild`

- 检查点正文 marker 随 `Summary` 一起写入 `checkpoint.md`；`/rebuild` 重放该检查点时 marker 必须保留，不得被当作完整保真摘要静默去掉。机器可读的 `CompactionDetails.Degradation` 只保证存在于**原始降级安装**写下的 session JSONL `CompactionMessage.Details`（权威来源）；`checkpoint.md` 现有 `Checkpoint` 结构不携带 `Details`，本热修订不新增 checkpoint frontmatter/schema，也不承诺 `/rebuild` 从 checkpoint.md 恢复 `Degradation`。`rebuildFromLoadedCheckpoint` 新写入的 session 条目也不携带 `Details`/`Degradation`（既有行为）；marker 必须写明原始降级条目仍在 session 树中（可按 covered 范围定位），避免未来历史工具误以为该重建条目是元数据来源。`Checkpoint`/`rebuildFromLoadedCheckpoint` 现有读取与 fit 行为不变。
- 现有 `PlanWarningKey` 去重不得吞掉重复的降级提示：host/REPL 的 `cfg.Notice` 路径按固定文案去重，因此降级提示文本必须包含可区分的 cut/省略字节数/trim 消息范围/compaction 序号（或对 compaction 降级提示使用不按固定文案去重的 Notice 通道）；headless 的 `runCfg.Notice` 无去重；测试覆盖同一 run 内连续两次降级各自可见。`maybeAutoCompact` 必须在降级安装后新增 `cfg.Notice(degradationText)` 调用点（现有 `cfg.Notice` 只用于 run 启动期 `cfg.Warnings`）。
- ACP 不映射 Compaction 帧的现状不改；降级 marker 仍在 session/检查点文本中，ACP 至少不能报告为错误或声称完整保真；可在会话文本读取时看到 marker。

## 7. 第二次模型调用之外：预算/事件/路径行为

### 7.1 Provider 异常：loop 中断

- `maybeAutoCompact` 必须能向 `afterTurn`/`runLoop` 返回中断信号（例如 `abortErr error`），由 `afterTurn` 返回 `stop=true`，`runLoop` 走一个 `finishWithError(err)` 路径退出；**不得用取消 `ctx` 实现中断**，否则 `finish()` 的 `recordCancelledTurn` 会向上下文追加终态 assistant 消息，违反“上下文不变”。
- `finishWithError(providerErr)`：不调用 `recordCancelledTurn`；保留已经产生的历史/journal 不变并保留 `syncProducedAssistantTail` 对既有终态 assistant 的同步；按事件流协议发 telemetry（及既有终态事件，如 `AgentEndEvent`）；调用 `stream.SetError(providerErr)` 作为唯一终态结果（不再调用 `SetResult`），使 `DrainStream`/`Done.Err` 携带 provider 异常；不发出成功 `CompactionEvent`。按 `EventStream.resultOnce` 语义，`Result()` 不再交付本次 run 已产出的消息（三个消费者 host `turn.go`、REPL、sub-agent 均不依赖该错误分支的 `Result()` 消息）；产出仍保留在 `agentCtx.Messages` 与 journal 中。
- `maybeAutoCompact` 在 provider 异常时发出一个终态 `CompactionEvent`：`ErrorMessage=provider error`、**`Retrying=true`**（既有 wire 字段，作为压缩态未释放/需 operator 显式重试的兼容载体；本轮无自动重试），并设置内部标记 `CompactionEvent.ProviderError=true`（仅内部日志/判定，不新增 wire 字段）；同时返回该错误触发 run 中断。host 同时以两条路径识别 provider-held：`settleCompaction` 收到 `Retrying=true`（或内部 `ProviderError`）是主路径；若事件因发送失败未送达，host 在 `DrainStream` 返回 `compaction.ErrProviderException` 时也必须在 `fin` 前设置 `run.compactionProviderHeld` 与 `Gate{Active:true, Automatic:true, LastErr:err.Error()}`，并发布快照，不能仅依赖事件。远程前端按既有 wire `retrying:true` 进入等待重试态。
- 不改变 `BeforeCompaction` 已持久化、`ResponseMeta.MarkStale()`、`compactionBlocked=true` 这些调用前状态；上下文 `agentCtx.Messages` 不因 provider 异常发生任何增删改。
- provider 异常期间已产生的第一轮/重写草稿不安装，但保留在内存/日志中；完整原始窗口已在 `BeforeCompaction` 落盘。

### 7.2 Provider 异常：host/TUI 保持压缩模式

拥有压缩门控的 host/TUI（本地与远程）按以下状态表实现：

| 时点 | 状态/动作 |
|---|---|
| auto compaction 开始 | host `enterAutoCompact`：`run.phase=phaseAutoCompact`，`GateSnapshot{Active:true, Automatic:true, Attempt:1}`；TUI 进入 automatic compacting |
| 正常成功/降级成功 | 发成功 `CompactionEvent`；`settleCompaction` 清 gate、`run.phase=phasePrompt`；TUI 结束 compacting，按成功安装显示（含降级提示） |
| 用户取消（在飞 attempt） | 发 `Retrying=false` 终态错误；清 gate、回到普通状态；TUI 结束 compacting（保留 Esc 逃生）。provider-held 已无在飞 run：Esc/Ctrl-C 走 `compactingInterrupt` 的“nothing in flight”分支直接退出进程（现有 TUI 行为），不要求先清 host 内存 gate；不新增“Esc 先清 gate 再退出” |
| provider 异常 | `settleCompaction` 识别 provider-held（内部 `ProviderError` 或既有 wire `Retrying=true` 且无自动重试路径）：保持 `GateSnapshot{Active:true, Automatic:true, Attempt:1, LastErr:provider error}`，设置 `run.compactionProviderHeld=true`，不改成普通 prompt phase；先 `publishSnapshotLocked()` 再返回让 translate 发终态 `CompactionEvent{Retrying:true, ErrorMessage:provider error}`；run 以 `SetError` 结束 |
| run 结束（provider 异常） | `pump` 的 `fin` 在 `run.compactionProviderHeld` 时**不调用 `clearAutoCompactGateLocked`**，**不调用 `maybeResumeLocked`**；在 `emitDone` 之前发布保留 gate 的快照（或依赖 `settleCompaction` 已发布的同一状态），保证收到 Done 时快照已是 `Gate.Active`；Done 带 provider 错误；排队 prompt 保持排队，不在未压缩上下文上启动 |
| TUI 终态 `CompactionEvent`（provider 异常） | **不再依赖快照判据**：`compactionMsg` 分支收到 `Retrying=true`（仅 provider-held 会产生）时，**不得走旧的 `failAutomaticCompact` 自动重试样式**，改为等待重试态 `active=true, automatic=false, attempt=ev.Attempt, lastErr=ev.ErrorMessage`，停止 spinner，显示失败卡片/系统行与“Enter/`/compact` 重试 · Esc 退出”；普通 prompt 仍被门控挡住。该分支本地/远程完全同源（wire `retrying:true`）。结构性永久失败/取消仍为 `Retrying=false`，走现有 `endCompact()` 路径（快照已由 host/本地或 wire 状态清除，不依赖事件顺序） |
| TUI `runEndMsg`（provider 异常） | 清理运行态后若 `m.compacting.active && m.compacting.automatic` 才结束自动压缩；provider-held 已由上一行设为 `automatic=false`，因此不会被 `runEndMsg` 误清除；保持等待重试态直到 operator 显式 Enter/`/compact` 成功或退出。若 `Retrying=true` 事件因异常未到达而 run 以 error 结束，TUI 仍按现有 `runEndMsg` 结束 automatic compacting（避免无门控载体时死锁），由下一 turn 重新触发；host 侧仍以 stream error fallback 保留 gate（见 §7.1） |
| 远程前端与 wire 载体 | 不新增任何 wire 字段/同步刷新/重同步机制。provider 异常时循环发出的终态 `CompactionEvent` 使用既有 wire 字段 **`Retrying=true`**（`ErrorMessage` 为 provider 错误）作为“压缩态未释放、需要 operator 显式重试”的兼容载体；本轮不产生自动重试，因此这是本版本中 `Retrying=true` 的唯一来源。`hostconvert.ToWireCompactionEvent` 继续原样映射该字段（schema/golden 仅在新增用例中出现 `retrying:true`，既有 false 输出不变）。远程 TUI 收到 `Retrying=true` 后与本地一样进入等待重试态（`active=true, automatic=false`），不依赖快照与事件的相对顺序；`Done` 后 `runEndMsg` 因 `automatic=false` 不会结束该状态。结构性失败/取消使用 `Retrying=false`，远程/本地都释放 gate |
| 操作员逃生 | suspended 状态允许集由 `agenthost.CompactingAllows(line, attemptInFlight)` 单一导出谓词定义，TUI `compactstate.go` 直接复用（TUI 对 `/compact` 的 Enter 特判保留），不再各自维护副本；允许 `/compact`（显式重试）、`/reload`（修复配置/key，允许后不自动清 gate）、`/model`、`/think`（仅显式 operator 修改，不是压缩内部换模型）、只读报告（`/status`/`/session`/`/memory`/`/perf`）、`/help`、`/exit`、`/quit`；`/resume`、`/new`、`/rebuild` 仍拒绝（避免绕过未压缩上下文）。`/reload` 在 `startMaintPrecheckLocked` 与 `CompactingAllows` 中对 `gate.Active` 放行且不清 gate；其余维护命令仍按 gate 拒绝。**门禁分层（host/TUI/setter 同源）**：`CompactingAllows(line, attemptInFlight)` 只在 `invokeGate` 的压缩态（`h.maint` 为手动 attempt，或 `gate.Active && run==nil` 的 between-attempts）使用。**between-attempts**（`attemptInFlight=false`）放行 `/compact`、`/reload`、`/model`、`/think`、只读报告、`/help`、`/exit`、`/quit`；**手动 attempt in flight**（`attemptInFlight=true`）只放行 `/help`、`/exit`、`/quit`（只读报告也不放行，维持现有语义），`/reload`/`/model`/`/think` 拒绝。普通 run（`h.run != nil`，含 auto compact 运行中）不进入 `CompactingAllows`，沿用现有 `idleOnly` 规则（普通模型/thinking 切换不受影响，保留 g10 矩阵测试）。`internal/agenthost/setters.go` 的 `permitConfigWrite`：移除对 `gate.Active && run==nil` 的一律拒绝，改为 between-attempts（`h.maint == nil && h.run == nil && h.gate.Active`，含 provider-held 与手动等待重试）放行 `SetModel`/`SetThinking` 且不清 gate；`h.maint != nil`、reporting、closing 仍拒绝；**普通 run 中仍按既有行为放行**。TUI `compactingCommandAllows`/`compactingEnter` 直接复用导出谓词；typed `/model`/`/think`、TUI 模型选择器与远程 `session.setModel`/`session.setThinking` 在压缩等待态一致 |
| 普通 prompt | `startRunLocked` 在 gate active 时只入队不启动；`maybeResumeLocked` 直接返回；直到成功后 gate 清除才恢复队列头 |
| 跨进程/重启 | gate 是内存状态，不新增会话 schema 持久化；重启/resume 后以当前未压缩上下文重新运行，超预算时再次触发自动压缩（若 provider 仍异常会再次中断）。该限制在文档与日志中明确，不伪装为持久化压缩模式 |

手动 `/compact` 在普通状态下失败的行为保持现有粘性 gate：provider 异常时 `fin(false)` 保持 active + LastErr、不安装；内容超限走共享的一次重写/硬截断路径并成功安装。

### 7.3 其他驱动与适用路径矩阵

| 路径 | 内容超限/空输出 | Provider 异常 | 机制 |
|---|---|---|---|
| 自动压缩（runtime auto） | 同 §3–§6，最终安装 | 通过 §7.1 `SetError` 中断 run；host 保持 gate（§7.2）；不重试/不安装 | `maybeAutoCompact` abort 信号 + host `compactionProviderHeld` |
| 手动 `/compact`（host） | 同 §3–§6，成功安装后清 gate | 返回错误；现有 `fin(false)` 保持 sticky gate + LastErr；不安装；operator Enter/`/compact` 重试 | `agenthost/compact.go` 既有粘性 gate + 共享 compaction |
| `/rebuild` 的 compaction 兜底 | 同 §3–§6，降级检查点可安装 | 返回错误，不安装；rebuild 失败；不自动重试 | `runtime/rebuild.go` 使用共享 `Compaction` |
| 子代理压缩 | 同 §3–§6 | 中断子代理 run 并返回错误；不安装、不重试；无 host gate | `runtime/subagent*.go` 使用共享 `Compaction` |
| REPL | 同 §3–§6，事件显示降级结果 | 中断当前 turn，显示 provider 错误；无 host gate，**不自动重试/不安装**；下一次输入触发的新 run 因上下文仍超预算会再次进入自动压缩并再次遇到 provider 异常；保留取消/退出逃生 | 共享 compaction；不新增 REPL 私有持久 gate |
| headless (`-p`/stream-json) | 同 §3–§6，输出降级成功事件（含 marker） | 以错误结束当前 run/进程（stream error），不安装、不重试；不保留进程内 gate | 共享 compaction + stream error |
| ACP | 同 §3–§6，ACP 不映射 compaction 帧的现状保持不变；检查点保留 marker | prompt 返回 provider 错误；不安装、不重试；无 gate | 共享 compaction + 既有 ACP 错误映射 |

说明：`tasks/spec-compaction-overlimit.md` 不新增 REPL/headless/ACP 的持久压缩门控；它们的“保持在压缩模式”语义限于不安装检查点、不假装继续、错误向上传播并在同一未压缩上下文上重新触发压缩。host/TUI 是唯一已有门控载体的驱动，按 §7.2 实现完整粘性等待重试。

### 7.4 事件、进度与降级安装不变量

- 第一轮 `CompactionStartEvent`（Attempt=1）与 `CompactionProgressEvent` 保持现状；重写不发 progress/start；整次压缩最终只发一个终端 `CompactionEvent`（成功/失败/取消/no-op）。no-op 仍发 `ErrorMessage==""`、`Retrying=false`、`SummarizedCount=0` 的终态事件并清 gate；新 TUI 守卫不得吞掉该分支。
- `CompactionEvent.Retrying` 字段保留既有 wire/stream-json 字段名，但语义明确为“压缩态未释放、需 operator 显式重试”：本路径不产生自动重试，成功/失败/取消/no-op 的终端事件为 `false`，只有 provider-held 的 provider 异常终态为 `true`。`CompactionEvent.ProviderError` 为内部可选字段（不进入 `WireCompactionEvent`）；`hostconvert` 将 `Retrying` 原样映射。`internal/runtime/compaction_retry.go` 的退避/panic-to-retry 逻辑不再用于压缩；保留文件/辅助符号直到确认无其他引用后清理，相关测试按 §11 更新。
- 降级安装必须满足：`ErrorMessage==""`、`Retrying=false`、`SummarizedCount>0`、`Summary` 包含 marker（如发生截断）；这保证 `notifyHistoryCommit`/`OnHistoryCommit`、`assemble.go`、`session.go` 的 compacted 持久化路径都走成功分支。
- 终端事件后 host/TUI 的 gate 清理只由成功安装或取消（以及 UI 手动成功）触发；provider 异常按 §7.1/§7.2 保留。

## 8. 可恢复性、机器可读降级元数据与提示

- `CompactionMessage` 不新增 schema 版本；在既有 opaque `CompactionDetails`（JSON）中增加 `omitempty` 的 `Degradation` 结构，至少记录：
  - `Kinds []string`（`omitempty`）：可同时包含 `rewrite_used` / `hard_truncated` / `minimal_checkpoint` / `transcript_trimmed` / `first_round_trimmed` / `format_failed`；布尔/整数字段为权威来源，`Kinds` 仅供摘要；
  - `RewriteUsed bool`、`HardTruncated bool`、`MinimalCheckpoint bool`；
  - `OmittedBytes int`、`TranscriptTrimmedMessages []int`、`TranscriptOmittedBytes int`；
  - `FirstRoundTrimmed bool`、`FirstRoundOmittedParts int`、`FirstRoundOmittedBytes int`、`FirstRoundPreviousSummaryTrimmedBytes int`、`FirstRoundPreviousInstructionsTrimmedBytes int`；
  - `PreviousSummaryTrimmedBytes int`、`PreviousInstructionsTrimmedBytes int`、`VerbatimItemsDropped bool`；
  - `FirstSummaryStopReason string`、`Notice string`。
  旧 reader 忽略未知字段；`CompactionDetails` 仍可解码现有 `ReadFiles`/`ModifiedFiles`。
- 摘要正文与 `checkpoint.md` 同时带显式 marker，包含省略字节数、`CoveredMessages`/cut 范围与“完整历史在 session JSONL”提示；`UserInstructions` 保留其已有结构，硬截断不**额外**删除 verbatim 条目，`applyVerbatimBudget` 既有预算降级（最旧条目先降级/丢弃）保持不变并记入 `Degradation`/marker。
- 为何不使用 `agentcore.OmittedRange`：该结构要求 artifact ref，本热修订的摘要硬截断是对模型输出文本的降级，不是对原始消息/块的归档省略；原始消息仍由 `BeforeCompaction` 与 session JSONL 完整保存。机器可读元数据放在 `CompactionDetails.Degradation`，并在 marker 中标消息范围。C11 未来的 tail 归档仍必须使用 artifact + `OmittedRange`，不因本设计放宽。
- 提示载波：
  - host/runtime：`maybeAutoCompact` 在任何带 Degradation（含普通安装被第一轮裁剪/previous 裁剪）的安装后调用 `cfg.Notice`（新增调用点）+ `CompactionEvent.Summary` marker + 日志；宿主/REPL 按 §6.5 处理 `PlanWarningKey` 去重，headless 无去重；
  - TUI/REPL：成功降级在压缩结果/系统提示中显示省略/恢复提示；provider 异常在等待状态显示 LastErr 与重试/退出提示；
  - headless：终端 `CompactionEvent` 的 `Summary` 含 marker；provider 异常以 error 结束；不新增 wire 字段；
  - ACP：不映射 compaction 帧的现状不变，至少不把降级/异常报告为完整成功；完整 marker 可从会话历史读取。

## 9. 链式压缩与 first-round prompt 关系

- 第一轮更新模板仍接收 `<previous-summary>`/`<previous-user-instructions>`（现有行为），保证第一轮尽量延续旧检查点；
- 重写输入为 `<previous-summary>`（若有）→ `<previous-user-instructions>`（若有）→ `<transcript>` → `<first_summary>`，其中第一轮结果始终最后；previous 段按 §5.2 的份额上限截断/扣除并记入 `Degradation`，不挤掉真实用户输入；裁光非用户输入仍放不下则重写失败 → 硬截断（链式压缩可用性下降是已知取舍，由 §6.1 候选 2/3 兜底）。
- `buildUserInstructions` 的 ledger 合并规则不变：模型未产出指令块时回退到 `prev.Summary`（previous block），**不是**第一轮 digest；重写缺指令块同样按此回退并记录降级；硬截断不**额外**删除 verbatim 条目（既有 `applyVerbatimBudget` 规则不变，降级记入元数据/marker）。

## 10. 与 v29 冻结规格的修订清单与适用边界

本文件是**当前单次调用实现**的热修订；C1 的分块摘要/覆盖审计/`condensePrior` 与 C11 的 A1 tail 归档尚未实现，本文件不实现它们，也不静默覆盖其长期契约：

- **取代** C1 §3.2.3 在当前单次调用路径上的 strict 重试/rechunk 与“绝不安装残缺输出”要求：第一轮内容超限/空/`StopReasonLength` 改走一次 `rewriteOnce` → 硬截断/最小检查点安装；仍保留结构性错误不安装。
- **修订** C1 §3.2.8 / 当前 loop 把 `ErrSummaryTruncated` 当永久失败的分类：摘要内容超限不再永久失败；`ErrCompactedContextStillTooLarge` 仅在最小检查点 + 保留 tail 仍无法 fit 等结构性情况下保留为永久错误。
- **例外许可** C1 §3.2.9/C2 §3.3.4 的“生产不调用旧有损 helper”禁令：允许为 rewrite transcript 裁剪、previous 段裁剪与检查点硬截断新增确定性纯函数；**仍禁止**新增实现复用 `boundConversation`/`truncateToFit`/`capFileListBlock`。第一轮 prompt 组装仍沿用现有 `boundConversation`/`truncateToFit`（v29 C1 §3.2.9/C2 §3.3.4 尚未落地，属既有技术债，不在本热修订范围），但必须把其裁剪报告写入 §4/§8 的降级元数据与 marker。
- **术语区分**：本文件的“一次精简/重写”实现名使用 `rewriteOnce`，不是 C1 §3.2.4 的 `condensePrior`；不改变 `condensePrior` 的未来协议。
- **调用计数**：当前单次路径每次 `Compact` 最多 2 次模型调用（first + rewriteOnce）；C1 分块落地后，终端输出阶段必须沿用本文件的“一次 rewrite + 硬截断”规则并与 `maxSummaryCalls`/`outCap` 重新对齐，不得在此热修订中声称覆盖 C1 的 48 块/256 调用预算。
- **fit 行为**：不移动 `FirstKeptIndex`；未来 C11 A1 归档裁 tail 仍是唯一允许的非检查点文本收缩方式（需 artifact + OmittedRange），本文件不实现该裁 tail。
- **修订** `tasks/spec-tui-host-split.md` §4.3 的 Done 清理自动压缩 gate 规则：provider-held（`CompactionEvent.Retrying=true`）时 `compactionMsg` 将自动压缩状态转为 `automatic=false` 的等待重试态，`runEndMsg` 的 Done 清理不得结束它；成功/取消/结构性失败仍按原规则清理。

## 11. 实现改动点与现有测试

### 11.1 代码触点

- `internal/compaction/summary.go`：草稿捕获 API（含 `FirstRoundTrimReport`）；重写独立 prompt 组装与预算器（含 previous 段份额裁剪、rewrite `max_tokens` 收窄）；精确错误分类（provider exception/cancelled/content/fit/structural）；降级候选严格归一化；硬截断与最小检查点纯函数；移除 strict addendum/retry 依赖（保留旧符号仅当兼容需要）。第一轮正常 `stripAnalysis`/`splitUserInstructions` 语义保持。
- `internal/compaction/compact.go`：`Compact`/`CompactWithProgress` 增加 `budget ResolvedBudget`（或等价 `fitTokens` 选项）并把 first → optional rewriteOnce → hardTruncate → fit shrink 单一收缩循环放在此处；每次候选装配都复用正常 `CompactionResult` 尾部（`FirstKeptIndex`/`TokensBefore`/`Details`/`CarryForward`）；不返回 `ErrSummaryTruncated` 作为内容超限终局；`CompactionDetails.Degradation` 装配与持久化；装配预算检查与 fit 顺序明确。
- `internal/compaction/budget.go` / `userinstructions.go`：预算/ledger helpers、fit 复检；不改既有 C15 预算公式与 `buildUserInstructions` 合并规则；`applyVerbatimBudget` 既有降级上报 `VerbatimItemsDropped`。
- `internal/runtime/loop.go`：`maybeAutoCompact` 返回 abort/error；移除对 `ErrSummaryTruncated` 的永久失败早退，并将摘要 prompt 无空间（来源 B）路由到最小检查点（来源 A 配置门禁不在此路径，自动压缩本就因 `Disabled` 关闭）；provider exception 走 `finishWithError` 与 `stream.SetError`（不调用 `SetResult`/`recordCancelledTurn`）；`CompactionEvent.ProviderError` 内部标记；新增 `RunConfig.budgetExhausted` 且不被 assistant response 复位；判定 fit 失败收缩所需预算在 `runCompaction` 传给 `Compact`；任何安装/结构性失败后登记抑制；任何 Degradation 非空的安装（普通或降级）都调用 `cfg.Notice`（含 per-run compaction ordinal 以避免同 run 重复文案被去重）；取消分支保持 `recordCancelledTurn` 与逃生。
- `internal/runtime/compaction_retry.go`：停用自动退避重试调用与相关测试断言；保留文件/辅助符号直到确认无其他引用后清理，不扩大删除范围；终端 `Retrying` 除 provider-held 外恒 false（provider-held 为 true）。
- `internal/runtime/manual_compact.go` / `internal/runtime/rebuild.go`：**保留** `budget.Disabled && EffectiveInputTokens < MinSummaryInputTokens` 的配置门禁错误（来源 A，不路由到最小检查点）；只有 `summary.go` 的 prompt 无空间错误（来源 B）进入共享最小检查点兜底。两者经 `runCompaction` 传入 `resolveRunBudget(cfg)` 给 `Compact`（无需在 manual/rebuild 重复解析预算）；保留最终结构性与持久化校验；取消/persisted 门禁语义不变。`internal/runtime/checkpoint.go` 与 `rebuildFromLoadedCheckpoint` 保持 marker（不新增 Details 字段）。
- `internal/agenthost/turn.go`：`run.compactionProviderHeld`；`settleCompaction` 识别 ProviderError 保留 gate/LastErr，并先发布快照再让 translate 发终态 Compaction 帧；`fin` 在 provider-held 时不清 gate、不 resume，并保证 `emitDone` 前快照已是 gate active。
- `internal/agenthost/compact.go` / `gate.go` / `publish.go` / `setters.go`：导出 `CompactingAllows`（TUI 复用）并在 `startMaintPrecheckLocked`/`compactingAllows` 按 §7.2 放行 suspended 集合（`/compact`/`/reload`/`/model`/`/think` 等，不自动清 gate）；`permitConfigWrite` 在 between-attempts（`h.maint==nil && h.run==nil && h.gate.Active`，含 provider-held 自动 gate 与手动等待重试 gate）放行 `SetModel`/`SetThinking`，attempt in flight 仍拒绝；manual compact 成功才清 gate；操作映射保持 `OpAttemptsBetween`。
- `internal/cli/tui/model.go` / `compactstate.go`：**`compactionMsg` 的 `Retrying=true` 分支**（唯一 provider-held 判据；**禁止**以快照 gate 作为 provider-held 判据；不得 `endCompact`，进入 `active=true, automatic=false` 等待重试态）、`runEndMsg` 不误清 `automatic=false` 的等待重试态（普通结束仍清理 automatic）；`adoptHostOperation` 已支持 `OpAttemptsBetween`；`compactingCommandAllows`/`compactingEnter` 与 host 白名单同源；provider 错误提示与重试/退出；标题/提示不声称成功。
- `internal/cli/repl/*` / `headless/*` / `acp/*`：按 §7.3 矩阵确认行为与提示；不需要新 gate/schema。
- `internal/agenthost/translate.go` / `internal/hostapi` / `internal/hostconvert`：不新增 wire 字段；`CompactionEvent.ProviderError` 不映射为新字段；provider 异常终态使用既有 `WireCompactionEvent.Retrying=true`（schema/golden 既有 false 输出不变，新增 true 用例），远程 TUI 以此进入等待重试态。`CompactionEvent.Retrying` 注释与 stream-json `retrying` 语义更新：本版本中 true 仅表示 provider-held 压缩态需 operator 显式重试，不表示自动重试。`internal/hostremote` 无需改动/无同步刷新或 resync 例外。
- `internal/runtime/loop.go` 的 `CompactionEvent`/`notifyHistoryCommit`：降级成功走成功分支；provider 异常不触发历史 commit/compact 持久化。

### 11.2 现有测试的有意变更

以下旧断言把“超限永久失败/自动重试”固化为契约，需按新语义更新并保留结构性错误覆盖：

- `internal/compaction/continuity_test.go:236` 的 `TestStrictRetryOnceAndRejectsOversized` 与同文件 `:231`/`:286`/`:299`/`:304` 的 `ErrSummaryTruncated` 永久路径断言：改为草稿捕获/一次 rewrite/hard truncate 成功安装，保留无 room/fit 结构性用例；
- `internal/runtime/compaction_continuity_test.go:199` 的 `TestAutoCompactionStopsOnSummaryTruncated`（改为降级安装成功）；`internal/runtime/compaction_test.go:250` 的 `TestCompactionRetryEnvelope`（`Retrying`/wire 语义更新）、`:281` 的 `TestAutoCompactionRetriesUntilItSucceeds`（改为 provider exception 直接中断 + 保持 gate，不重试）、`:355` 的 `TestAutoCompactionRetryStopsOnCancel`（取消结束压缩模式）；
- `internal/agenthost/continuity_test.go` 中压缩门控相关断言（provider 异常保留 gate，`fin` 不清 gate）；`internal/agenthost/gate_test.go:59-95` 的 `compactingAllows` 白名单；`internal/agenthost/autocompact_test.go:222` 的 `enterAutoCompact` 发布顺序；
- `internal/cli/tui/compactstate_test.go:190` 的 `TestAutoCompactionGateLastsExactlyAsLongAsItsRun` 与 `:231` 的 `TestAutoCompactionFinalFailureReleasesGate`：provider-held 时 `compactionMsg`/`runEndMsg` 均保持等待重试；结构性永久失败/取消仍释放门控；新增 TUI `compactingCommandAllows`/`compactingEnter` 放行 `/reload`/`/model`/`/think` 测试；
- `internal/compaction/summary_analysis_test.go`、`internal/compaction/userinstructions_test.go` 保留正常路径未闭合标签断言，并新增严格降级归一化与 verbatim/ledger 降级元数据断言；
- `internal/compaction/continuity_test.go:223` 的 `TestStopReasonLengthIsTruncationError`（改为草稿/重写语义）、`:404` 的 `TestStrictRetryCapIsMinOfSoftTargetAndFirstCap` 与 `:456` 的 `TestStrictRetryOnSmallWindowStillHasRoom`（移除 strict retry 断言，改为 rewrite 收窄/格式校验/golden）；`internal/runtime/compaction_test.go:406` 的 `TestCompactionRetryDelayIsCapped`（随退避逻辑停用而删除或改为不重试断言）；
- `internal/compaction/budget_test.go` / `summary_test.go` 中与 `truncatedWindowMarker`、`characters truncated` 相关的断言按第一轮裁剪报告/marker 更新；`internal/compaction/summary_detail_test.go`、`progress_*_test.go` 等直接调用 `Compact` 的位置参数调用点同步适配新增预算参数（`continuity_test.go:257/285/427/446/472` 等约 10 处及同类测试）；
- `internal/agenthost/setters_test.go`（或对应 setter 测试）新增 between-attempts（provider-held 自动 gate 与手动等待重试 gate）`SetModel`/`SetThinking` 放行、手动 attempt in flight 拒绝断言，并保留普通 run 中放行断言（g10 矩阵）：`internal/agenthost/g10_matrix_test.go` 不改其普通 run 契约；`internal/cli/tui/modelpicker` 相关测试覆盖 `/model` 选择器在等待重试态可用；
- `internal/hostapi` / `internal/runtime/headless` / `internal/hostconvert` 新增 `retrying:true` provider-held 事件 round-trip/golden 与 stream-json 语义断言；远程 TUI 收到 `retrying:true` 的等待重试测试（无需 hostremote 刷新改动）。

## 12. 测试计划与验收标准

### 12.1 测试矩阵

1. **分类矩阵**：transport build error、HTTP 4xx/5xx、鉴权、限流、超时、网络/流读取错误、`StopReasonError`（ctx 未取消）、`StopReasonAborted`（ctx 未取消）、adapter panic → provider exception（中断、不重试、不安装、保留压缩模式）；`ctx.Err()`/取消 → cancelled（结束压缩模式）；`StopReasonLength`/预算超限/空输出/只有 thinking/元素解析失败 → 内容失败。
2. **草稿捕获**：第一轮 `StopReasonLength` 非空/空、`checkSummaryBudget` 超限、装配超限各能保留 raw；重写 prompt 中 `<first_summary>` 包含精确 partial 文本（字节级断言）；空草稿使用空占位。
3. **重写输入**：全量 transcript 在前、`<first_summary>` 最后；`<previous-summary>`/`<previous-user-instructions>` 可选且顺序正确；system prompt 包含固定重写规则与 addendum；`<first_summary>` 后无模板/addendum 尾巴；模型/provider/endpoint 全程相同。
4. **transcript 裁剪**：超长时先移除最早 non-user 单元；真实用户输入（含图片-only）全部保留；synthetic user 视为 non-user；assistant+tool result 原子组不破；孤立 tool result 可移除；重写使用全量序列化（无 per-part thinking/tool 截断）；marker 含索引/字节数；非用户全移除后仍放不下 → 不调用 provider、直接硬截断；AST/调用图回归检查只断言**新增** rewrite/previous/hardTruncate 函数不调用 `boundConversation`/`truncateToFit`/`capFileListBlock`（第一轮既有调用不在此断言范围）。
5. **重写失败与硬截断**：重写 `StopReasonLength`/超限/空/无模板标题/未闭合 analysis 或 instructions/重复或非末尾指令块 → 选择重写候选或第一轮候选；正常安装追加裁剪 marker 后若超 `checkSummaryBudget` 转为降级收缩；UTF-8 安全、真实模板标题/`###` 子节优先级、`codeMapHeading` 处理、marker、装配 `checkSummaryBudget` 通过、fit 通过并安装；候选为空 → 最小检查点；第一轮裁剪报告（`FirstRoundTrimmed`/previous 截断）写入 `Degradation` 与 marker；降级结果在存在 anchorable user/prev verbatim 时 `CarryForward` 存在且重建后 `HasAnchorableUser` 为真（纯 synthetic 会话允许无锚点，保持现有行为）；确定性 golden（同输入同输出）。
6. **fit 分支**：第一轮摘要预算内但 fit 失败 → `Compact` 内单一收缩循环（传入 `ResolvedBudget`）验证；最小检查点 + tail 仍超 fit → `ErrCompactedContextStillTooLarge`；不移动 `FirstKeptIndex`；`cut > persisted`/持久化失败仍按结构性错误；来源 (A) `budget.Disabled` 配置门禁的 `/compact`、`/rebuild` 仍返回清晰配置错误（不静默装片段/不转为最小检查点）；来源 (B) prompt 无空间只走最小检查点。
7. **不重试/调用计数**：一次压缩最多 2 次 provider 调用；无 strict assertion/rechunk/多轮 condense；来源 (B) prompt 无空间第一轮 0 次调用直接最小检查点（来源 (A) 配置门禁不调用模型并返回配置错误）；重写 prompt 放不下时仅第一轮 1 次调用（显式 0 重写偏离）；rewrite `max_tokens` 收窄被使用且不放宽；无模型切换/备用模型调用。
8. **Provider 异常 run 语义**：第一轮与重写分别遇到 provider 异常 → `stream.SetError`/`Done.Err` 携带错误、无 `recordCancelledTurn` 追加、上下文完全不变、无检查点安装、无成功事件、`Result()` 不交付产出但上下文/journal 保留；`CompactionEvent` 内部 `ProviderError` 标记；host `settleCompaction` 收到 provider-held（`Retrying=true` 或内部 `ProviderError`）保持 gate 并先发布快照；`fin` 不清 gate、不 resume，排队 prompt 不启动；快照 `Gate.Active/Automatic/Attempt/LastErr` 正确；TUI `compactionMsg` 收到 `Retrying=true` 进入等待重试态（`automatic=false`），`runEndMsg` 不会结束它（`TestAutoCompactionFinalFailureReleasesGate`/`GateLastsExactlyAsLongAsItsRun` 更新）；远程 TUI 仅凭 wire `retrying:true` 同样进入等待重试态，**即使其缓存快照 gate 仍为 inactive/stale 也必须保持等待**（禁止读快照 gate 决定 provider-held 释放）；无需快照顺序/刷新；`/compact` 显式重试（provider 恢复后成功并恢复队列）；再次异常仍保持 gate；`/reload`/`/model`/`/think` 在 between-attempts 放行且不清 gate（手动 attempt in flight 拒绝，普通 run 行为不变）；TUI `/model` 选择器与远程 `session.setModel`/`session.setThinking`（`permitConfigWrite`）在 between-attempts 放行且不清 gate；`/resume`/`/new`/`/rebuild` 拒绝；在飞 attempt 取消结束压缩模式并清 gate（`recordCancelledTurn` 既有断言）；provider-held 下 Esc/Ctrl-C 退出进程。
9. **降级安装不变量与持久化**：硬截断/最小检查点成功事件满足 `ErrorMessage=="" && !Retrying && SummarizedCount>0`；`OnHistoryCommit` 被调用；session compacted 持久化成功；`checkpoint.md` 与 `/rebuild` 保留正文 marker（`Degradation` 以 session JSONL 为权威，不要求 `/rebuild` 恢复机器字段）；`CompactionDetails.Degradation` round-trip（含第一轮裁剪/previous 裁剪/verbatim 降级）；`maybeAutoCompact` 新增 `cfg.Notice` 调用点，同 run 连续降级提示不被 host/REPL `PlanWarningKey` 吞掉，headless 无去重；`RunConfig.budgetExhausted` 在一个多 turn run 内持续抑制（不被 assistant response 复位），新 run/新用户 turn 复位，手动 `/compact` 仍可尝试；`CarryForward` 装配断言。
10. **驱动矩阵**：manual `/compact`、`/rebuild` 兜底、子代理、REPL、headless、ACP 分别覆盖正常降级、provider 异常、取消/不重试语义（按 §7.3）。
11. **旧测试变更**：§11.2 清单全部更新并通过；新增 golden/字节级/配对/空输出/图片-only 用例。

### 12.2 验收标准

- 摘要内容超限（含 `StopReasonLength`、空输出、重写格式失败、来源 (B) prompt 无空间、装配超限）最终必有成功安装路径：一次 rewriteOnce（或已声明的 0 次重写偏离）→ 硬截断/最小检查点，绝不因摘要长度永久失败；结构性 fit/cut/持久化错误及来源 (A) 配置门禁除外并明确报错。
- 第一次总结保持流式且不新增客户端流中预算中断；重写严格一次、输入顺序 transcript 后接第一轮结果（previous 段仅在之前），不重试、不换模型/provider。
- 真实用户输入在 transcript 裁剪中始终保留；仅截断最早非用户输入、保持 tool 配对、marker 明确。
- provider 异常在 host/TUI 直接中断会话并保持压缩门控/等待重试状态；不重试、不换模型、不硬截断、不安装、不修改上下文；取消仍可结束压缩模式。
- 降级安装成功、可持久化、可 `/rebuild` 重放且保留正文 marker/提示（机器可读 `Degradation` 在 session JSONL）；完整历史可从 session JSONL 恢复。
- 门禁：`gofmt`、`go build ./...`、`go vet ./...`、`git diff --check`、`GOOS=windows go vet ./...`、`bash .github/scripts/selftest.sh`、`go test -race -count=1 ./...`，并完成独立实现审查 PASS。
