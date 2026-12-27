# 上下文压缩连续性与预算治理规格

## 背景

一次长会话中自动压缩之后，模型丢失了当前任务，清空 todo 并调用 `question` 反问用户要做什么。复盘得到的不是单一 bug，而是一条故障链：

1. **直接原因（已确认）**：Responses wire 静默丢弃 `agentcore.CompactionMessage`。
   - `internal/provider/responses.go` 的 `encodeResponsesMessage` 没有 `CompactionMessage` 分支，`messageContent` 也没有该分支；`messageText` 因而返回空，整条检查点编码为 `nil`。
   - Chat wire（`providers.go: encodeOpenAIMessage`）和 Anthropic wire（`encodeAnthropicMessage`）都通过 `AsUserMessage()` 正确回放检查点。
   - 独立探针已复现：含检查点的请求在 Responses 编码后 `SUMMARY MISSING ON RESPONSES`。DeepSeek 默认 wire 是 `ProtocolOpenAIResponses`（`deepseek-flash`）。
   - 精确事故 wire 仍属**推断**：Responses driver 也会把 `assistant.api` 写成 `"openai"`，session 元数据无法区分 Chat 与 Responses；但 Responses-drop 是当前代码可复现的缺陷。
2. **事故放大器**：
   - 压缩后保留的 tail 只有 assistant / tool 结果，没有任何真实 `UserMessage` 锚点；
   - 最新的人类排队/steering 请求只存在于检查点的 `userInstructions.verbatim` 中，因为持久化通常发生在整个 run 结束（`agenthost/turn.go`），从未作为独立 user entry 落盘。
3. **独立问题**：
   - 摘要输出没有可靠硬上限：`StopReasonLength` 未被当作失败，Chat/Responses 忽略 summarization 显式设置的 `max_tokens`；41 次压缩中摘要长度**无界、频繁超长、非单调波动**（峰值 159,794 字符，不是严格单调增长）；
   - Anthropic usage 未计入 `cache_creation_input_tokens` / `cache_read_input_tokens`，低估上下文，可能导致压缩过晚（MiniMax Anthropic-compatible gateway 是否完全遵循同一语义需实机验证，不将其作为事故直接原因）。

事故中清空 todo 的 assistant entry id 为 `2e8a435d`，其 `responseId` 为 `3cf59b0e-4df7-457a-899b-bfa1ba866234`。

本规格要求同时交付 P0（wire 修复、真实请求先落盘后压缩、摘要 cap/截断保护、任务锚点）和 P1（Anthropic cache usage、提示词收敛），并以可重复的编码 wire 回归与 faux-provider 端到端模拟作为主要证据。

## 目标与非目标

**目标**

1. 所有支持的 wire（Chat、Responses、Anthropic）都不静默丢弃 `CompactionMessage`；检查点正文、standing instructions、verbatim 请求与锚点出现在正确历史位置，工具调用/结果顺序不被破坏。
2. 真实用户请求必须先独立持久化，才允许被纳入自动/手动压缩的摘要前缀；持久化失败或切点越过已持久化边界时拒绝压缩，保持原上下文。
3. 每次压缩后的活跃上下文都具备独立于检查点文本的任务锚点：优先以低成本移动 cut 保留整个当前 turn（B2-lite），否则复制最近的真实用户请求（B4）。
4. 摘要输出有软目标、硬上限与字节保险；`StopReasonLength` 视为失败；一次严格重试后仍超限则失败且不安装。提示词按优先级预算产出，不再鼓励无限累积。
5. Anthropic usage 汇总 cache read/create token，使上下文计量准确；不改变 wire schema。
6. 覆盖三 wire 保真、锚点、连续性模拟、截断/重试/失败、持久化、Anthropic usage 的回归测试。

**非目标**

- 不把 `checkpoint.md` 扩展为技术事实归档/检索系统。
- 不引入独立 `CurrentRequest` 文件协议、复杂任务状态机，或把结构化 `CurrentRequest` 塞进 `CompactionMessage`（B1）。
- 不做每轮提醒注入（B3）；如未来需要仅作辅助，不替代 durable anchor。
- 不大幅调整压缩调度策略（阈值/触发时机）。
- 不为普通主对话强加输出上限；只约束已显式设置 `max_tokens` 的 summarization 请求。
- 不修改 `tasks/spec-acp-osc.md`；不改变 ACP schema/能力声明。

## 设计

### P0-A：三 wire 检查点保真与输出上限转发

**Responses wire（`internal/provider/responses.go`）**

- `encodeResponsesMessage` 增加 `case agentcore.CompactionMessage`：与 Chat/Anthropic 一致，调用 `msg.AsUserMessage()`，然后走与 `UserMessage` 相同的 content-part/文本路径（含图片时走 `responsesImageParts`，否则 `messageText` 输出文本）。
- `messageContent` 增加 `CompactionMessage` 分支返回 `msg.AsUserMessage().Content`。
- 保持 `appendResponsesHistory` 对 tool result 批次的相邻性逻辑不变；检查点作为普通 user message 位于历史正确位置。
- 防回归不变量：对非空 `CompactionMessage`，三个 wire 的编码结果必须包含检查点文本；Responses 编码结果绝不为空 item。失败时应由测试/编码断言显式暴露，不允许静默吞掉。

**输出上限转发**

- `maxOutputTokensFor(req)` 已支持 `Config.Extra["max_tokens"]`。仅当调用方显式设置（summarization）时转发：
  - OpenAI Chat Completions：`encodeOpenAIRequest` 写入 `body["max_tokens"]`。
  - OpenAI Responses：`encodeResponsesRequest` 写入 `body["max_output_tokens"]`。
  - Anthropic：维持现有 `body["max_tokens"]`（含 effort dialect/cap 规则，不回归）。
- 未设置时保持原行为，不新增默认 cap。
- `StreamConfig.Extra` 的 key 继续使用 `max_tokens` 作为内部约定，driver 负责映射为各自 wire 字段。

**测试**

- 三 wire 编码回归：构造含 `CompactionMessage`（summary + `UserInstructions` digest + verbatim）与前后工具调用/结果的 `MessageList`，分别断言：
  - `SUMMARY_TOKEN_XYZ` 与 verbatim 文本存在；
  - 检查点在编码序列的正确位置；
  - 工具调用与 `function_call_output`/tool result 顺序不被破坏；
  - 旧检查点缺少 `UserInstructions` 时仍编码出 summary。
- 输出上限：Chat `max_tokens`、Responses `max_output_tokens`、Anthropic `max_tokens` 字段名与值正确；未设置时不出现该字段。

### P0-E：先持久化真实用户请求再压缩

**RunConfig seam（`internal/runtime/loop.go` 或 config）**

新增：

```go
// BeforeCompaction persists the live context before summarization and returns
// how many leading messages are now durable (-1 skips the check, nil skips).
BeforeCompaction func(ctx context.Context, msgs agentcore.MessageList) (persisted int, err error)
```

- 在 `maybeAutoCompact` 中，触发决策 `outcome.Compact` 之后、重试循环之前调用**一次**，传入当前 `agentCtx.Messages`。
  - 返回错误：发出 `CompactionStartEvent`（Attempt 1）与最终失败 `CompactionEvent`（`Retrying=false`，错误包装持久化失败），不调用摘要模型、不写 checkpoint、不改上下文；该失败是**永久**的（不重试）。
  - 记录 `persisted`（默认 -1 表示跳过检查）。
- 在 `attemptCompaction` 成功拿到 `res` 后、`writeCompactionCheckpoint` 和安装前检查：
  - `persisted >= 0 && res.FirstKeptIndex > persisted`：发出最终失败（`Retrying=false`，错误包装 `session.ErrCompactionCutUnsaved` 并带 cut/persisted 数值），不写 checkpoint、不安装，返回。
  - 只有通过检查才写 checkpoint、`RebuildContext`、安装并发出成功事件。
- `runtime.CompactContextWithProgress`（手动 `/compact`）和 `RebuildFromCheckpointWithProgress` 的无检查点回退路径也必须在摘要前调用 `BeforeCompaction`（若配置），并执行同样的 `FirstKeptIndex <= persisted` 检查；失败返回错误，上下文不变。
- nil hook 时跳过检查（子 agent、`/btw`、无 store 的调用方）。

**各驱动接线**

- **agenthost**（`internal/agenthost/assemble.go: buildConfig`）：
  - 仅当 `h.store != nil` 时接线闭包：调用 `h.persist()`，错误返回 `0, err`；`h.store == nil` 返回 `-1, nil`。
  - persist 成功后读取当前绑定 `b.persisted`（在 `stateMu` 下，注意不要持锁调用 `h.persist()`，它会自行取锁）；绑定已切换时返回 `-1, nil`。
  - `h.persist()` 在 run goroutine 上是安全的（loop 为唯一写入者）；自动压缩时它必须先把已进入 `agentCtx.Messages` 的排队/steering/follow-up 用户消息写入 session tree，再允许摘要。
  - 手动 `/compact` 与 `/rebuild`（`compact.go`）：在摘要前调用 `h.persist()`；持久化失败则直接返回错误，不开始摘要。安装结果后再次 `h.persist()`；若失败，回滚 `b.agentCtx.Messages` 与 `b.compacted`，不发布 `ViewChanged`/`Compaction` 帧，返回错误。checkpoint.md 只在安装并持久化成功后写入（把 `writeCompactionCheckpoint` 从 runtime helper 提前写出或暴露 helper，顺序由 host 控制）。
- **headless**（`internal/cli/headless/headless.go`、`session.go`）：
  - `headlessSession` 增加 `compacted bool` 标记；在 `cfg.OnEvent` 包一层，遇到成功的 `CompactionEvent`（`ErrorMessage == ""`）置位。
  - `BeforeCompaction` 调用 `hs.persist(agentCtx)`，返回 `hs.persisted`；失败返回错误，终止压缩。
  - `persist` 的压缩路径条件为 `hs.compacted || hs.persisted > len(agentCtx.Messages)`；成功后清 `compacted`。锚点可能使重建列表长度 ≥ persisted，因此不能只靠长度判断。
- **REPL**（`internal/cli/repl/repl.go`、`internal/cli/persist.go`、`internal/cli/host.go`）：
  - `streamRun`、`runManualCompact`、`runManualRebuild` 改为接收 `*replDeps`（当前按值传递，压缩后游标不更新）；同步更新测试调用点。
  - 在 `internal/cli/persist.go` 提供返回 error 的持久化 helper（如 `PersistTurnErr(out, h)` 或 `PersistCompactedTurn`），`BeforeCompaction` 路径不向 stdout 打印，只返回错误。
  - 增加 compaction 已完成标记（如 `cli.Host` 增加 `Compacted() bool` / `SetCompacted(bool)`，由 `replDeps`、`reportHost`、测试 fake 实现；或可选接口）。`PersistTurn` 判定压缩路径的条件为 `h.Compacted() || h.Persisted() > len(msgs)`，成功后清除标记。
  - REPL 在 OnEvent 中检测成功的 `CompactionEvent` 置位；手动 `/compact`、`/rebuild` 成功替换上下文后也置位并立即持久化。
- **goal**（`internal/cli/goal/goal.go`）：
  - 接线 `BeforeCompaction` 调用 error-returning persist helper 并返回 `host.Persisted()`。
  - 在 `chainGoalEvent` / `drainGoalStream` 中检测成功 `CompactionEvent` 并 `SetCompacted(true)`；run 结束 `PersistTurn` 使用压缩路径。
- **btw / sub-agents** 无 store：不接线（nil hook）。

**`AppendCompactedContext` 语义（`internal/session/resume.go`）**

- 移除 `offset+covered > len(path)` 的静默 clamp。
- 新增导出错误 `var ErrCompactionCutUnsaved = errors.New("session: compaction cut point is not in the persisted session")`。
- 不满足条件一律返回包装后的 `ErrCompactionCutUnsaved`，**不**追加、不线性重写：
  - 空 msgs、首条不是 `CompactionMessage` 或 `CoveredMessages <= 0`；
  - 无持久化路径（空 path 或文件不存在）；
  - `cutIdx := offset + covered - 1` 越界（`cutIdx < offset || cutIdx >= len(path)`）；
  - 切点 entry 不在活动路径上（`PathToLeaf(entries, cutID)` 为空）。
- 成功路径：使用切点 entry id 作为父节点调用 `appendBranchLocked(header, cutEntryID, msgs)`（保留被摘要前缀作为 sibling branch，不删除历史）。
- 更新 `TestAppendCompactedContextFallsBack`：over-count 期望 `errors.Is(err, ErrCompactionCutUnsaved)` 且 store 未变；无 covered count / 非 checkpoint 上下文也返回错误而非静默回退（同步移除 `cli.PersistCompactedContext` 与 `agenthost.persistCompacted` 的 `store.Save` 线性回退，返回错误）。
- 测试：cut 越过 persisted 拒绝；fork/stale leaf 下 cut 不在活动路径返回 sentinel；成功 attach 不丢被摘要历史。

**持久化测试**

- 排队 steering prompt 立即触发自动压缩：先出现真实 user 持久化 entry，再出现 compaction；当前请求仍在 active context。
- follow-up 注入路径重复同样断言。
- store 写入失败：不替换上下文、不生成覆盖当前 user 的 checkpoint、不重试。
- `FirstKeptIndex > persisted` 被拒绝且无写入。
- REPL/headless/agenthost/goal 接线测试。

### P0-B：独立任务锚点（B4 + limited B2-lite）

**Origin 与 anchor 定义（`internal/agentcore/message.go`、新 `internal/compaction/anchor.go`）**

- 新增常量 `UserMessageOriginCompactionCarryForward = "compaction_carry_forward"`；`UserMessage.IsSynthetic()` 继续以 `Origin != ""` 判定，因此 carry-forward 仍为 synthetic（不进入 verbatim ledger、不按人类输入渲染）；增加 `IsCompactionCarryForward()` helper。
- anchorable user 定义：`UserMessage` 且（`Origin == ""` 或 `Origin == UserMessageOriginCompactionCarryForward`），且 content 非空（至少一个非空文本块或图片块）。`Origin` 为 subagent_report / hook_guidance / goal_continuation 等的 synthetic 消息**不可**作为锚点。
- `CarryForwardUser(src)`：深拷贝 `ContentList`（含图片 `Data`）、`Timestamp`、文本，`Origin` 设为 carry-forward；不得与源消息共享可变切片。提供 JSON round-trip 测试。

**B2-lite cut 调整（`CompactWithProgress`，在 `FindCutPointForWire` 之后）**

- 计算 `start := prevCompactionIndex + 1`（下限 0）。
- 仅当 `settings.KeepRecentTokens > 0` 时尝试；保持 `KeepRecentTokens == 0` 的原语义。
- 若原 tail `msgs[cut.FirstKeptIndex:]` 已含 anchorable 则不移动。
- 在 `msgs[start:cut.FirstKeptIndex)` 中找最新 anchorable `u`。仅当全部满足时把 cut 前移到 `u`：
  - `u > start`（摘要窗口仍非空，`u == start` 会变成 no-op）；
  - 原 tail 无 anchorable；
  - `EstimateTokensForWire(msgs[u:])` 之和（wire-aware，考虑 `replaysThinking`）`<= settings.KeepRecentTokens`。
- 移动后 `cut.FirstKeptIndex = u`、`TurnStartIndex = -1`、`IsSplitTurn = false`。不得无条件保留巨型工具输出 turn；预算不足时回退 B4。

**B4 carry-forward 锚点**

- `CompactionResult` 增加 `CarryForward *agentcore.UserMessage`。
- cut 确定后：
  - 若 `msgs[cut.FirstKeptIndex:]` 含 anchorable（真实或 carry-forward）→ `CarryForward = nil`；
  - 否则取摘要窗口 `msgs[start:cut.FirstKeptIndex]` 中最新 anchorable（carry-forward 本身也计入，保证重复压缩仍只有一份），深拷贝到 `CarryForward`；
  - 可选 legacy 回退：若找不到 anchorable 且 `prevInstructions` 有 `Verbatim`，取最后一条构造纯文本 carry-forward（用于无锚点的旧检查点）；都没有则 nil。
- `RebuildContext(msgs, now)`：返回 `[checkpoint] + [carry-forward?] + msgs[FirstKeptIndex:]`，其中插入前再次确认 tail 无 anchorable（防御性去重，重复调用/已含 user 的 tail 不产生两份锚点）。
- `/rebuild` 的 `rebuildFromLoadedCheckpoint`（`internal/runtime/rebuild.go`）：
  - **leading checkpoint 情况**：若输入 `msgs[0]` 已是 `CompactionMessage`（活跃上下文 `[checkpoint, ...]`），忽略可能过期的 `cp.Watermark`，取 `w = 1` 折叠该 leading checkpoint，保留 `msgs[1:]`（含已有锚点/tail）；重新选择/规范化为至多一个锚点。
  - **完整历史情况**：维持 `cp.Watermark` clamp 到 `[0, len(msgs)]`（`TestRebuildFromCheckpoint_ClampsStaleWatermark` 保持语义）。
  - 锚点选择：tail `msgs[w:]` 有 anchorable 则不插入；否则取 `msgs[:w]` 最新 anchorable；否则从 `cp.UserInstructions.Verbatim` 最后一条回退；否则 nil。
  - `Watermark = w`（leading 情况为 1），`SummarizedCount = w`，`KeptCount = len(msgs)-w`。
- 计数修正：自动压缩、`ManualCompaction`、rebuild fallback 使用 `summarized = res.FirstKeptIndex`、`kept = len(msgs) - res.FirstKeptIndex`（不再用 `len(rebuilt)-1`，锚点不算 retained 原始消息）。`CompactionEvent.SummarizedCount/KeptCount` 同步。
- 去重与渲染：
  - `ExtractUserInstructions`、`cli.UserInputs` 已跳过 synthetic；carry-forward 继续被跳过，不重复记账/回忆。
  - 回放层（TUI `seedTranscript`、REPL `replayTranscript`、btw `replaySideHistory`、ACP `replayHistory`）明确跳过 carry-forward（原请求会从压缩前历史回放），避免重复/暗淡提示；在文档中记录该偏差。
  - 自动压缩、`/compact`、`/rebuild`、resume 共用锚点逻辑。
- 子 agent：不复制父 agent 的锚点；子 agent 的 delegated prompt 本身即当前任务；续跑已有子会话时应用其自身压缩规则。

**测试**

- tail 无真实 user、synthetic-only tail、image-only user、最新 user 在 prefix、三类 synthetic 不做锚点、无真实 user。
- 深拷贝/无别名、JSON round-trip。
- B2-lite 移动/不移动条件（u==start、tail 已有 anchor、预算不足、KeepRecentTokens==0）。
- 连续 ≥3 次压缩/重建后仅一份有效锚点；`/compact`、`/rebuild`、resume、Anthropic→Responses provider 切换、子 agent 新/续会话。
- leading checkpoint 忽略过期 watermark；legacy verbatim 回退。
- 计数 `SummarizedCount`/`KeptCount` 准确。

### P0-C：摘要硬上限、长度截断处理与提示词收敛

**常量与 maxTokens（`internal/compaction/summary.go`）**

- `maxSummaryOutputTokens = 8192`（软目标）、`hardSummaryOutputTokens = 12288`（硬上限）、`maxSummaryBytes = 64 * 1024`（UTF-8 字节保险）。
- `maxTokens` 取以下最小值：`(reserveTokens*8)/10`、`model.MaxOutputTokens`、输入预算约束、现有 `inputBudgetTokens/3`、`hardSummaryOutputTokens`（>=0，0 表示不设）。
- 保持 `TestGenerateSummaryMaxTokensCap`（reserve 16384、model max 5000 → 5000）；默认 0.8*16384=13107 现被硬上限压到 12288。
- `extra["max_tokens"] = maxTokens` 保持不变；由 P0-A 转发到各 wire。

**失败语义与重试**

- 新增 `var ErrSummaryTruncated = errors.New("compaction: summary output exceeded budget")`。
- `StopReasonLength` 必须视为失败（返回包装 `ErrSummaryTruncated`），不得作为成功检查点。
- `stripAnalysis` / `splitUserInstructions` 之后，以及最终装配后（summary + file ops + 渲染后的 user instructions）检查：
  - 估算 token `ceilDiv(len(bytes), 4) > hardSummaryOutputTokens`，或字节数 `> maxSummaryBytes` → 返回 `ErrSummaryTruncated`。
  - 事故中的 159,794 字符摘要必须被测试明确判为不可接受。
- 重试一次（strict retry）：
  - 在 `maybeAutoCompact` 或摘要生成层对 `ErrSummaryTruncated` 做且仅做一次重试；重试提示追加更严格的压缩要求（明确预算、优先保留当前请求/约束/进行中/下一步、压缩低价值历史），上限取 `min(maxSummaryOutputTokens, firstCap)`；进度事件沿用一致的 `Attempt` 计数（前端已有“缩短/非前缀快照即重置”逻辑）。
  - 仍超限则永久失败：`maybeAutoCompact` 将 `ErrSummaryTruncated` 视为与 `ErrNoRoomForConversation` 同类的永久失败（`Retrying=false`，不安装）；手动 `/compact`、`/rebuild` fallback 返回错误，上下文不变，不写 checkpoint。
- 辅助部分限额：
  - `formatFileOperations` 每个文件列表块上限约 `maxFileListChars = 6000` 字符，超限保留前缀并追加确定性标记 `… (+K more)`（`TestFormatFileOperations` 的小输入精确输出不变）。
  - instruction digest 上限约 `maxInstructionDigestChars = 6000`，安全截断；`Verbatim` 继续使用现有 6000 字符预算，不挤爆主摘要。

**提示词收敛**

- 把“PRESERVE all existing information / A discovery is never the line to cut”改为有界、有优先级的规则：
  - 明确检查点有 token/字节预算；
  - 当前任务与验收标准置前；
  - 当前 turn 最高分辨率；
  - 已完成事项压缩为一行账本；
  - 同义 discovery 去重；
  - 可重新读取的代码事实不必永久全文保存；
  - 只保留影响后续工作的决策、错误和验证证据；
  - 当前任务不得被历史 discovery 挤掉。
- 必须保留现有测试断言的字符串/结构：
  - 两个模板含 `rediscover`、`## Goal`、`## Constraints & Preferences`、`## Progress`、`## Key Decisions` < `## Files & Code Map` < `## Errors & Failed Attempts`、`## Next Steps`、`## Critical Context`、`## User Instructions` 相关 addendum、`Do NOT continue the conversation`、`Do NOT call any tools`、`<analysis>…</analysis>`、`--- most recent turn below`；
  - 首轮模板含 “most recent turn / exact invocations / Where to resume inside a file / Environment facts”，更新模板含 “newest messages / Critical Context”；
  - `PromptInstructionsAddendum` 保持存在。
- 提示词尺寸守护测试：
  - 首轮固定部分 `len(SUMMARIZATION_SYSTEM_PROMPT)+len(summarizationPrompt)+len(PromptInstructionsAddendum)+len("<conversation>\n")+len("\n</conversation>\n\n") <= 8800`（为 2700/2800 小窗口测试留出 >256 字符 transcript 预算）；
  - 更新固定部分（含 `<previous-summary>` 包装）`<= 6000`。
  - 现有实测首轮约 7629，更新约 5092 字符，改写需保持接近。

**测试**

- `StopReasonLength` 拒绝；一次 strict retry 成功/失败；失败不安装不写 checkpoint；159,794 字符拒绝；64 KiB guard；超限 token guard；文件列表/digest cap；prompt 优先级/尺寸/子串测试；小窗口现有测试保持通过。

### P1-D：Anthropic cache usage

- `internal/provider/anthropic.go`：`anthropicUsage` 增加 `CacheCreationInputTokens` / `CacheReadInputTokens`（JSON `cache_creation_input_tokens` / `cache_read_input_tokens`）；修正当前与协议相反的注释。
- Anthropic `input_tokens` 不含 cache 字段；总 prompt = `input_tokens + cache_creation + cache_read`。
- `AnthropicDecoder` 维护按分量零值保留的累加器（`input`, `cacheCreation`, `cacheRead`, `output`），跨 `message_start` 与 `message_delta` 合并：delta 省略 cache 字段不清零旧值；delta 只带部分 input 不缩小已有总量。`assistantTurn.usage(totalInput, output)` 继续以 `Usage.InputTokens` 表示完整 prompt，所有下游（`compaction.calculateContextTokens`、`runtime/subagent_digest.go`、`agenthost/session.go`、hostwire/hostapi）自动正确，不新增 schema 字段。
- 测试：cache read/write/uncached 求和；delta 省略 cache 保留；delta input 无 cache 不缩小；现有 `TestAnthropicDecoderToolUseStream`（input 42/output 57）等保持通过。

## 兼容性与风险

- 旧 session / 旧 checkpoint 没有 `UserInstructions` 或 anchor：仍可编码、加载、重建；可选从 verbatim 回退。
- 新增 `Origin` 值向后兼容（optional JSON 字段）；未知 origin 按 synthetic 处理。
- 新 session 被旧二进制读取时未知字段被忽略；原始 user 副本仍可恢复。
- 锚点不得插入 toolCall 与 toolResult 之间：只位于 checkpoint 之后、tail 之前。
- `AppendCompactedContext` 不再静默 clamp；所有调用方（`cli.PersistCompactedContext`、`agenthost.persistCompacted`）去掉线性 `store.Save` 回退并把错误向上传播。
- 缓存/成本：durable anchor 只复制一条短 user 消息；不引入每轮 reminder；不保留巨型当前 turn。
- 主对话输出行为不变（仅显式 cap 的 summarization 记录）。
- 并发/锁：`BeforeCompaction` 不得在持有 `stateMu` 时调用会取 `stateMu` 的 `persist`；手动安装/持久化失败回滚需在锁内恢复上下文，不发布帧。

## 不变量

1. 任何支持的 wire 都不会静默吞掉非空 `CompactionMessage`。
2. 进入压缩范围的真实用户请求在摘要前已可独立恢复（durable user entry）；切点不得越过已持久化边界。
3. 每次压缩后的活跃上下文（checkpoint + 可选 carry-forward + tail）具备当前任务锚点，不依赖摘要模型自觉；至多一份有效锚点。
4. 摘要被 length 截断、超过 token/字节硬上限，或持久化失败时，不安装坏 checkpoint、不替换上下文。
5. Anthropic `Usage.InputTokens` 为完整 prompt（含 cache），下游计量不重复相加。
6. 自动、手动、rebuild、resume、provider/model 切换路径共享同一锚点与计数规则。

## 验证

- `internal/provider/`：三 wire 检查点编码保真（chat/responses/anthropic），`max_tokens`/`max_output_tokens` 字段断言，无 `UserInstructions` 旧检查点；Anthropic usage cache 合并测试。
- `internal/compaction/`：cut/锚点单元测试（B2-lite/B4、图片、synthetic-only、深拷贝、3+ 次压缩幂等）；`StopReasonLength`、strict retry、fail-without-install、159,794 字符拒绝、64 KiB、maxTokens 上限、文件列表/digest cap；提示词子串/顺序/尺寸/优先级测试；现有 `budget_test.go`（2700/2800 小窗口）保持通过。
- `internal/runtime/`：BeforeCompaction 调用顺序/失败中止/cut>persisted 拒绝；自动压缩锚点端到端（faux provider 记录每次实际编码后的请求，断言每请求含 checkpoint 或锚点；压缩后 60 个工具 turn 的缩减模拟）；`/compact`、`/rebuild`（含 leading checkpoint/过期 watermark/verbatim 回退）、resume、provider 切换；Anthropic→Responses 连续性；`SummarizedCount/KeptCount`。
- `internal/session/`：`AppendCompactedContext` 成功 attach、over-count 返回 `ErrCompactionCutUnsaved` 且文件不变、fork/stale leaf 错误、二次压缩 attach 位置正确。
- `internal/agenthost/`：自动压缩前先持久化排队 steering/follow-up user entry；persist 失败回滚/拒绝；手动 compact/rebuild 持久化失败回滚且不发帧；Host 持久化条件 `compacted || persisted > len(msgs)`。
- `internal/cli/`（repl/headless/goal）：`*replDeps` 调用点、error-returning persist、compacted 标记；headless 压缩后长度不缩时仍走压缩持久化路径；goal 接线；回放层跳过 carry-forward。
- 门禁：`go build ./...`、`go vet ./...`、`gofmt -l internal cmd`、`git diff --check`、`go test -race -count=1 ./...`、`GOOS=windows go vet ./...`。
