# 子 agent 历史显示为空修复设计（非法 UTF-8 / 超协议长度）

本文件记录在 `tasks/spec-context-integrity-followup.md` v29 之后新增的
subagent 历史显示问题修复方案。实现前先完成设计评审，评审通过后再改代码；每个
批次单独提交、推送并由独立只读 agent 审查。

> 修订状态：v3 经 Kimi 实现审核 commit `006098b` REJECT（报告
> `/tmp/pigo-spec-reports/impl-subagent-history-fix-kimi.md`）后追加两项实现
> 约束：① 流式 `MessageUpdate` 的公开 metadata 也必须经过统一规范化；② 非法
> ID 规范化后的 U+FFFD 扩展必须与 hostmanager 校验一致（支持规范形式，不能
> 让已注册目标不可达）。v1/v2 原有设计保留。

## 0. v3 补充约束（实现审核闭环）

### 0.1 所有 metadata 更新路径统一规范化

`streamAssistant` 的 existing-block 分支必须和 `appendBlock` 使用同一个
`normalizeSubAgentBlock` 辅助函数：在 `metaBlockForWire` 之后、写入
`d.blocks[idx]` / `d.fblocks[idx].meta` / `LiveSnapshot` / progress 事件之前
规范化 `Kind/ToolCallID/ToolName/Detail/Result`。任何直接赋值 metadata 的路径
（包括 `appendMessage`、流式 update、tool result 合并）都不得留下原始非法字节。
回归测试必须走真实 `MessageStart -> MessageUpdate/MessageEnd`，并检查
`LiveSnapshot` 与进度块中 `ToolName/Detail/Result/image metadata` 的逐字节
规范化结果（不是只测试 `appendFullBlock`）。

### 0.2 规范 ID 的长度与 hostmanager 校验

继续使用逐字节 U+FFFD 规范化，因为缓存、线缆和恢复后的 JSON 必须一致；非法
字节扩展为 3 字节后，hostmanager 的目标 ID 校验必须接受这一**规范形式**：

- `len(id) <= 256` 直接接受（保持现有行为）。
- 若 `len(id) > 256`，仅当该 ID 处于 canonical 扩展形态时接受：包含 U+FFFD
  且 `utf8.RuneCountInString(id) <= 256` 且 `len(id) <= 256*3`。
- 对纯合法超长 ID（如 257 个 `'i'`）继续按现有 `id is too long` 拒绝，不修改
  既有验证测试；对 canonical rune 数超过 256 的超长原始 ID，`SubAgentTool.Execute`
  在注册前直接拒绝，不创建 hostmanager 无法查询的子 agent。
- `SubAgentTool.Execute`、tool-call 构造、registry、progress/end 与 Transcript
  返回的同一规范 ID 均可被 hostmanager 接受；不会注册一个查询时必被拒绝的
  目标。边界测试覆盖 raw 长度 255/256、单个和多个非法字节、raw 与 canonical
  remote 查询，以及 progress/end/LiveSnapshot 身份一致性。

### 0.3 追加测试要求

- 精确 field-end 测试同时覆盖 `budget=L` 与 `budget=L-1`、四字段实际发出的
  `<field>More` 布尔值、最大合法部分片段和最终完整页。
- spool 测试直接断言 `spoolRef.rawTextLen/rawArgsLen/rawResultLen/rawDiffLen`
  与规范化 rehydrate 后的字段长度逐项一致。
- hostmanager 多字段测试对 args 做完整逐字节比较（不是前缀/最小长度）。
- TUI 测试必须用真实 runtime `SubAgentJobs.Transcript` 产生的分页（含非法
  UTF-8 与超大 `args/result/diff`）驱动 `applyFirstPage/applyPendingResponse`，
  断言一次提交、完整字段、规范 `Known` 长度和最终 `ErrTranscriptTooLarge` 行为。

> 修订状态：v2 经 Kimi 设计审核 PASS（报告
> `/tmp/pigo-spec-reports/design-review-subagent-fix-kimi-v2.md`），其 v1
> REJECT 报告为 `/tmp/pigo-spec-reports/design-review-subagent-fix-kimi.md`。
> v2 已补齐字段 `More` 精确边界、最终页游标定价、目标 ID 规范化，以及真实
> inspector/真实帧上限回归。v3 仅追加 v3 实现审核后的上述约束，不改变 v2 的
> 其余设计。

## 1. 问题一：GBK 等非法 UTF-8 导致 transcript desync

### 现状与根因

子 agent 的转录内容来自 provider/工具输出，可能包含 GBK 或其他非法 UTF-8 字节。
当前链路在多个位置对同一字符串使用不同的字节语义：

1. `internal/runtime/subagent_digest.go`、`subagent_digest_full.go` 直接把原始字符串
   放进 `SubAgentTranscriptBlock`，并以原始字节长度记录 `Known` 的
   `TextLen/ArgsLen/ResultLen/DiffLen`、delta 前缀和分页游标。
2. 远端协议经 `encoding/json` 传输时，非法字节会被替换成 U+FFFD，实际线缆字节数
   与原始偏移不再一致；进程内（本机）host 则保留原始非法字节直接交给 TUI。
3. `internal/cli/tui/viewstore.go` 的 `mergeField` 明确拒绝非法 UTF-8，返回
   `mergeResync`；分页游标也可能落在 `utf8.RuneStart` 为 false 的字节上，被 runtime
   判为 `ErrTranscriptCursorExpired`。两者反复触发 resync，已提交视图始终为空，表现
   为历史显示为空。
4. 此外子 agent 的公共目标 ID（同步子 agent 使用父 tool-call ID）也是字符串；若该
   ID 含非法 UTF-8，远端 JSON 会把传入查询的 ID 变成规范化后的字节，而本机 registry
   仍以原始字节为 key，导致远端解析不到目标、历史同样显示为空。

### 设计

#### 1.1 统一 UTF-8 规范化语义

在 `agentcore` 增加纯函数形式的规范化辅助（本轮不使用会折叠连续非法字节的
`strings.ToValidUTF8`）：

- 逐 Unicode rune 扫描字符串；遇到非法 UTF-8 时每次消费一个非法字节并输出一个
  U+FFFD，合法 rune（包括本来就是合法 U+FFFD 的输入）原样保留。
- 该语义与 `encoding/json` 对非法 UTF-8 的逐字节替换一致，因此本机 registry、远端
  JSON 线缆和恢复后的 session 消息得到同一份规范字节；也避免本机 `ToValidUTF8`
  折叠两个非法字节而远端保留两个 U+FFFD 的身份冲突。
- 规范化是幂等的；实现提供 `NormalizeUTF8`（可见文本）与
  `CanonicalSubAgentID`（公共目标 ID）两个语义清晰的入口。

所有长度、前缀、游标、`Known` 与 JSON 线缆编码必须基于规范化后的字节。规范化发生
在进入 transcript 或公共目标身份之后、任何比较/计长/记录 base 之前。

#### 1.2 transcript 内容规范化入口

在 `internal/runtime` 的所有 transcript 写入入口应用 `NormalizeUTF8`：

- `fullFromContent` 的 `Text/Args`；
- `setWholeBlock` 的 `Text/Args/Result/Diff/OmittedReason` 及
  `Kind/ToolCallID/ToolName/ImageMime`；
- `setField` 的 `value`；
- `appendBlock` 写入 metadata 的 `Kind/ToolCallID/ToolName/Detail`，以及
  `toolResult` 等通过 `setWholeBlock/setField` 的路径；
- `transcriptMeta` / `setIdentity` / snapshot 的 `Description/Activity`。

规范化不改变空字符串语义。`spoolRef.raw*Len`、`escLen`、`baseLen` 和
`Known` 全部由同一份规范化后的字符串计算；spool 读出后不再二次替换字节，避免
`raw*Len` 与 body 长度不一致。旧进程内无持久化索引可恢复；即使读到一个损坏/旧
spool ref，也按既有规则诚实 omission，而不是在 `readBody` 私自改变长度。

不在 `viewstore.mergeField` 中放宽非法 UTF-8 拒绝规则，不修改既有
`viewstore_test.go` 的 bad-utf8 断言。source 规范化后，TUI 收到的都是合法字符串，
现有拒绝逻辑只用于防御违反协议的远端。

#### 1.3 公共目标 ID 规范化

公共目标 ID 必须从最早产生它的公共 tool-call 边界开始规范化，而不是只在
`Transcript` 读侧修补：

1. `agentcore.NewToolCallContent` 在构造 `ToolCallContent` 时规范化 `ID`。provider
   的 OpenAI/Anthropic 响应解析和 `hostwire` 构造都走这一构造点；若存在其它生产
   路径直接构造 tool call，改走同一个构造/规范化辅助。session JSON 读取由
   `encoding/json` 得到逐字节 U+FFFD 结果，与本规范化一致。
2. `SubAgentTool.Execute` 入口先把传入的 `id` 规范化一次，之后同步路径的
   `executeGoroutine` / `runChild`、`SubAgentProgressEvent`、`SubAgentEndEvent`、
   `watchChild`、`unwatchChild` 都只使用这一份规范 ID。异步作业使用既有 ASCII
   `job-N` ID，同样走统一入口。
3. `SubAgentJobs.watchChild`、`setChildActivity`、`unwatchChild`、`Transcript` 在作为
   registry/map key 前再次规范化请求 ID（防御旧调用方或直接调用者）；`Transcript`
   返回的 snapshot `ID`、`LiveSnapshot` 的 `ToolCallID` 均为规范 ID。TUI 的目标迁移
   `migrateID` 使用 progress/end 中同一规范 ID。
4. 保持 provider 内部 tool-result 与 tool-call 的 ID 匹配一致：在消息进入
   agentcore/provider 边界时就规范化 tool-call ID，而不是在工具执行器临时改 ID；
   避免 assistant 消息里的原始 ID 与 ToolResult 的规范 ID 不匹配。

若两个不同的非法原始 ID 规范化后相同，按现有“同一公共 ID 重用”语义处理（旧视图
失效、新实例覆盖）；不静默创建永远无法查询的子 agent。

### 回归测试

- `internal/runtime`：
  - 用 GBK 字节（如 `0xC4 0xE3 0xBA 0xC3`）、孤立续字节和连续非法字节构造
    prompt、text、args、result、diff、metadata（`Kind/ToolCallID/ToolName/
    ImageMime/Description/Activity/OmittedReason`）以及目标 ID；断言所有 snapshot
    字段 `utf8.ValidString`，连续非法字节按逐字节 U+FFFD 语义规范化。
  - 对含非法字节的大内容执行多页拉取，强制经过 spool（settled > active cap），
    再 rehydrate、继续 cursor，并发送 `Known` delta；断言每页不超预算、游标不失效、
    spool raw*Len 与规范化 body 长度一致、拼接结果等于规范化完整文本、delta 前缀
    追加不 desync。
  - 本地与远端（真实 `hostmanager`/wire JSON 路径）分别测试含单个与连续非法字节的
    子 agent 目标 ID：registry 查找、progress/end、snapshot ID、transcript 请求全部
    使用同一规范 ID；远端不因 JSON 替换而返回 `ErrNoSuchSubAgent`。
- `internal/cli/tui`：保留现有非法 UTF-8 拒绝测试；新增由真实分页/规范化块驱动的
  状态机测试（见 §2 回归测试）。

## 2. 问题二：内容过大导致超协议长度

### 现状与根因

`internal/runtime/subagent_transcript.go` 的 `transcriptPageBuilder.buildPage` 在整块
放不下时进入字段切分路径，存在三个独立缺陷：

1. `fragment := out` 仍带着该块所有字段的完整剩余后缀。`longestFittingFieldPrefix`
   会 marshal `fragment` 作为基准大小，未切分兄弟字段污染预算；同时 `next` 把所有
   字段偏移都改成 `fragment.XStart + len(fragment.X)`。一个同时有较大 `Args`、
   `Result`、`Diff` 的工具块无法分页，最终返回 `ErrTranscriptTooLarge`。
2. 字段切分 helper 对“字段在本页走到末尾”的候选仍按 `More=true` 的稀疏公式定价，
   没有扣除 `,"textMore":true` / `,"argsMore":true` / `,"resultMore":true` /
   `,"diffMore":true` 成员；在精确预算边界上，明明合法的一页可能被拒绝并返回
   `ErrTranscriptTooLarge`。
3. 整块 trial 用入口 offsets 计算 `HasMore`，即使该块是最后一个块且发完整块后就是
   最终页，也先把它按带 `HasMore` 和 `NextCursor` 的续页定价；因此可能把可容纳的
   最终页误判为超预算并进入字段切分/失败路径。

TUI 收到 `ErrTranscriptTooLarge` 后以“转录片段超过协议帧上限”终止并保留空历史。
hostmanager 的帧上限检查只是最后防线，根因在 runtime 分页构造和预算模型。

### 设计

#### 2.1 片段只包含本页实际发出的字段

修改 `buildPage` 的字段切分构造：

1. 进入切分路径时从 `out` 复制 `fragment`，先清空
   `Text/Args/Result/Diff` 以及各字段的 `Present/More/Start`，只保留块级元数据
   （`Seq/Rev/Kind/...`）。
2. 逐个字段尝试 `longestFittingFieldPrefix(page, fragment, field, value, off, budget, cur)`；
   传入的 `fragment` 其他字段为空，基准大小只包含块元数据与当前字段的单 rune。
3. 选中字段后只写该字段的 fragment 值与 `Present=true/More=(cut<len)`，设置
   `fragment.More=true`；不再把未发出字段的原始后缀带入响应。
4. 下一页游标以 `cur` 为起点，**仅**调用
   `setCursorOffset(&next, selectedField, cut)` 推进实际发出的字段偏移；其余字段保持
   `cur` 原值。禁止继续使用四条批量赋值（那会把未选中字段的重置偏移归零）。
   `next.M` 继续由 `fragmentMoreMask(fragment)` 生成。
5. 保持最终 `sizer.candidate` 与 `json.Marshal(page) <= budget` 的硬校验不变；所有
   分页响应仍满足既有 `SubAgentTranscriptPageBytes` / hostmanager 帧上限与
   `SubAgentTranscriptFrameReserve` 约束。

#### 2.2 精确字段末尾与最终页定价

1. `longestFittingFieldPrefix` 在进入分页搜索前，先构造“当前字段从 `off` 到
   `len(value)` 全部发出”的**精确候选**（该字段 `More=false`、`Present=true`、正确的
   绝对 `Start` 与 `NextCursor`，块 `More=true` 以继续剩余内容），直接
   `json.Marshal` 测量；若不超过 budget 立即返回 `len(value)`。这样字段末尾
   `,"<field>More":true` 被移除后的真实大小一定被考虑，不依赖可能少算成员长度的
   稀疏公式。
2. 仅当完整字段放不下时，才在 `< len(value)` 的 rune 边界中二分搜索；这些候选的
   `fieldMore` 均为 true，与单 rune 基线一致，使用现有稀疏公式可精确成立。若完整
   字段都放不下，binary search 不会因为“末尾更便宜”而错过合法切点。
3. 对 `buildPage` 的整块 trial，发完整块后当前块必然结束，因此
   `trial.HasMore` 应只取决于 `cur.B < len(blocks)-1`（是否还有后续块），不再用入口
   `offsets` 计算；当 `cur.B == len(blocks)-1` 时构造的是无 `HasMore`、无
   `NextCursor`、块/字段均无残留 `More` 的**真实最终候选**并按此精确测量。只有它
   也放不下才进入字段切分。
4. 若切分路径最终选中某个“恰好覆盖当前块剩余全部字段且是最后一块”的候选，
   等价于上述完整块候选；完整块已先按最终页测量，因此不会出现完整内容明明能作为
   最终页却被续页元数据拒绝的路径。最终 `json.Marshal(page)` 硬校验保留。

不改变 `Known` 前缀、delta、spool、pin/cursor 语义，不修改既有断言。

### 回归测试

- `internal/runtime`：
  - 一个工具调用块同时含大 `Args`、大 `Result`、大 `Diff`，总大小超过多页预算；
    用 `transcriptFullBody` 拉取全部分页；断言无 `ErrTranscriptTooLarge`、每页不超
    预算、三字段逐字节相等、游标逐页推进且不复用。
  - 覆盖单字段超大、两字段超大、spool（settled > active cap）路径。
  - 覆盖首片段与所有续片段形态：当前字段一次发完但兄弟字段未发、字段 `Start>0`
    续传、零长度字段、最后内容片段后接 metadata-only 最终块、非空页无法再容纳一个
    rune；断言未发字段保持入口 offset、已完成字段单独 `Present=false`。
  - 精确预算边界：对 Text/Args/Result/Diff 四字段分别从真实候选推导边界大小 `L`，
    设 `budget=L-1`，断言完整字段或可容纳片段成功且字段 `More` 成员精确计算；另设
    “带续页元数据超 1 字节、真实最终页可容纳”的用例，断言返回 `HasMore=false`、
    `NextCursor=""` 且内容完整。
- `internal/hostmanager`：
  - 复用 `TestManagerSubAgentTranscriptRealRuntimePaging` 的真实 runtime，同时覆盖
    `MaxFrameBytes=70KiB` 的最小 64KiB page clamp 和
    `min(MaxHistoryPageBytes, MaxFrameBytes-512)` 实际 manager cap；构造大
    `Args/Result/Diff` 工具块，逐页用 24 与 64 字节 request id 检查真实
    `hostapi.SuccessResponse` 加换行后的字节数不超过上限、无 `payload_too_large`，
    并拼接出完整内容。
- `internal/cli/tui`：把分页首片与续片喂给 `applyFirstPage` / `applyPendingResponse`，
  断言只提交一次、Text/Args/Result/Diff 非空完整、无残留 `More`、规范化后的
  `Known` 长度正确；保留现有 `ErrTranscriptTooLarge` 错误矩阵和 bad-UTF-8 断言。

## 3. 实施顺序、验证与评审

1. 先实现 `agentcore` 规范化辅助、tool-call/target ID 规范化与 runtime transcript
   入口规范化，补非法 UTF-8/ID（含本地+远端、spool、Known delta）测试；运行
   `go test -race ./internal/runtime ./internal/cli/tui -run 'Transcript|Subagent' -count=1`。
2. 再修复 `buildPage` 多字段切分、精确字段末尾与最终页定价，补 runtime、hostmanager
   与 TUI 状态机回归；运行相关包测试。
3. 更新 `CHANGELOG.md`（英文）如有必要，不修改冻结协议 DTO/常量/既有断言。
4. 完整门禁：`gofmt`、`go build ./...`、`go vet ./...`、`git diff --check`、
   `GOOS=windows go vet ./...`、`bash .github/scripts/selftest.sh`、
   `go test -race -count=1 ./...`。
5. 每个批次提交、推送，并交独立只读 reviewer（优先 Kimi K3.1 Pro；MiniMax-M4
   当前不可用时按用户批准由 Kimi PASS 决策）审查；评审意见修复至 PASS 后继续。

## 4. 非目标

- 不新增 GBK/Shift-JIS 解码器，不改变 provider 编码行为。
- 不放宽 TUI 协议合法性校验，不改变 host wire 的 maxFrame/page budget 常量。
- 不在本修复内完成 `tasks/spec-context-integrity-followup.md` 其余 A1/C/M 批次；
  本文件只覆盖 subagent 历史显示问题。
