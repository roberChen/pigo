# 子 agent 概览、完整历史与帧上限显示修复设计（v4）

本文件记录子 agent 显示问题和“转录片段超过协议帧上限”导致空白的修复设计。
按项目约定，先完成独立只读设计评审；评审通过后单独提交设计，再实现、门禁、
独立实现审查。本文件是 `tasks/spec-tui-subagent-display.md` v14 的显示契约修订
（amendment），不修改冻结的 v14 文件本身。

> 修订状态：v3 经 Kimi 设计审核 REJECT（报告
> `/tmp/pigo-spec-reports/design-review-subagent-overview-display-kimi-v3.md`）。
> v4 修正：fallback 仅在单页/末页成功提交可用 view 时清理（多页 HasMore 期间
> 保留）；明确 fallback 的 live/retire 快照、条数上限与 header 元数据；thinking
> 先 sanitize 再裁尾部换行并显式选择 class-2；固定 `clipDetail` 预算耗尽且只剩
> 可 trim 尾部时的省略号规则；删除冗余 `fallbackErr`。v3 的其余设计保留。

## 1. 问题与现状

### 1.1 概览显示完整 transcript 且卡在开头

`internal/cli/tui/subagentinspect.go` 的 `renderSubagentPreview` 调用
`inspectorPreviewBody`，后者遍历完整 transcript 的 `v.order` 并调用
`viewBlockSource` 渲染真实消息/工具卡/thinking 行。预览正文固定为
`layout.previewContentRows` 行，总从 `v.order[0]` 取每块头部；长 user prompt、
多行 thinking/text 会占满窗口，后续块不可见。

用户要求恢复旧版（`9b4b763`/`ea6c2eb` 之后）的概览：一行一个消息块，显示
块类型（text/thinking/tool_call 具体工具名）+ description + 实际 token 数；
只有点击/Enter 进入全屏后才显示完整内容。

### 1.2 text/thinking 概览缺少 description

`internal/runtime/subagent_digest.go` 的 `metaBlockForWire` 当前对
`TextContent`/`ThinkingContent` 只设置 `Kind` 与 `Tokens`，不设置 `Detail`。
`agentcore.SubAgentBlock.Detail` 的契约（`internal/agentcore/event.go`）本就允许
“the opening text of a text/thinking block”，上限 `SubAgentDetailMaxRunes=160`；
历史 `ea6c2eb` 也填过 `clipDetail`。`subagentpanel.go` 的
`formatSubAgentBlock` 仍存在，但 `costOnly` 抑制了 text/thinking description 与
运行中省略号。

### 1.3 全屏完整历史与主 agent 的 thinking 不一致

全屏已通过 `inspectorBlockSource` 支持 `SubAgentBlockText`/
`SubAgentBlockThinking`，并非没有分支。真实差异：

- thinking 是自建 `✻ thinking` header + 未缩进正文，缺主 transcript
  `renderThinking`/`thinkingRows` 的两格缩进与相同尾部换行规则；
- 全屏 body 行没有最终 ANSI-aware 宽度裁剪；`newPrefixedTextRowSource` 在
  width-2 wrap 后固定加两格前缀，窄屏（如 width=3 + CJK）可能超宽；
- 未裁剪尾部换行的 `blk.Text` 会比主 agent 多出尾部空行，改变 `rowIndex`、
  footer 行号与 follow/scroll；
- 缺真实 runtime `thinking + text` 经 Transcript 到全屏的端到端回归；
- 大块 thinking 若直接整段 `WrapToWidth` + `strings.Split` 会物化全部行，
  破坏 v14 的行缓存/内存有界目标。

### 1.4 “转录片段超过协议帧上限”导致概览或完整内容空白

TUI 的 `handleTranscriptErr` 将 `agentcore.ErrTranscriptTooLarge` 映射为
`settleTerminal("转录片段超过协议帧上限", "")`。当前行为：

- 预览/全屏首次拉取失败时 `targetView` 尚未提交任何块，预览正文为空；
- `enterInspectorFullscreen` 在 `terminalErr != ""` 时不发请求，全屏也空白；
- 分页中途失败时普通 pending 不会被 `settleTerminal` 清理（只有
  `finalPending` 会），既占临时文件又让 `inspectorNeedsClock` 继续运行；
- 预览阶段错误永久阻止全屏尝试，且没有明确的 metadata fallback 生命周期。

对当前默认 `PageBytes=0` 的真实 runtime/hostmanager/大块/多字段/spool 分页
探针已经能成功；本轮不把“页预算装不下一个块”误判为 `Omitted`（正文并没有
丢失，正确行为是继续分页或返回真实 `ErrTranscriptTooLarge`）。本轮修复定位为：
**TUI 在真实收到 `ErrTranscriptTooLarge` 时仍显示概览、保留已提交内容、允许一次
有界的手工全屏重试，并最终提供 metadata 兜底；正常分页不得降级/丢字节。**

## 2. 目标与非目标

### 2.1 目标

1. 预览抽屉（概览）显示**有界元数据消息链**：一行一个块，含序号、类型/具体
   工具名、description、状态/失败标记与 token 数；不含完整正文/thinking/
   工具 args/result/diff。
2. 概览按**最新块尾部窗口**显示；早期块省略时 hint 精确显示 `… 还有 N 块`；
   不再卡在开头。
3. 只有点击/Enter 进入全屏后才显示完整 transcript；全屏 text/thinking 与主
   agent 对应块语义一致（仍不套 6/400 行折叠上限）。
4. 恢复 text/thinking 元数据 description，使用**固定扫描预算**的有界实现，
   不随流式正文长度重复全文扫描；完整正文仍只在 `fblocks`/transcript 中。
5. 收到 `ErrTranscriptTooLarge` 时不出现空白：概览显示 metadata；全屏保留已
   提交内容、允许一次手工全屏重试，仍失败则显示自洽的 metadata fallback；
   正常可分页内容绝不降级、不丢字节。
6. 保持 D2 请求状态机、分页、pin/Release、delta merge、行缓存/内存预算、
   键盘/鼠标/几何及既有错误矩阵（除明确列出的 TooLarge 手工重试 amendment）。

### 2.2 非目标

- 不改变 `session.subagentTranscript` wire shape、host 冻结方法集、分页/快照
  基本协议、`Omitted` 字段语义（仍只表示真实 spool/配额丢失）。
- 不在页面预算不足时用 `Omitted` 跳过块；不为页预算错误伪造未保留。
- 不改变主 agent transcript 渲染、折叠/滚动行为。
- 不在概览里放完整正文或完整工具 args/result/diff。
- 不提供概览滚动；完整内容由全屏滚动/跟随查看。
- 不改变每块 token 估算算法；不把它说成 provider 精确 usage。

## 3. 设计

### 3.1 概览数据源与尾部 metadata 窗口

预览目标读取 `row := m.subagents.byID[m.inspector.targetID]` 的
`row.blocks`（`[]agentcore.SubAgentBlock`）：

- `subagentPanel.observe` 在 progress 更新时复制 metadata slice，任一字段
  变化触发 relayout；job ID 迁移移动 row 并补旧 blocks。
- 正常 retire 关闭预览；never-live sweep 可能暂缺 row，因此 `row==nil` 或
  `row.blocks` 空显示占位 `(no message blocks yet)`。
- 预览正文不调用 `viewBlockSource`、不读取 `viewStore` 正文；transcript fetch
  状态机继续为 header 状态、pin/Release、全屏无缝切换运行。

统一行（`formatSubAgentBlock`，单行、`TruncateToWidth` 到宽度）：

`NNN <label>  <detail>[  ✗ <result>][  …][ · <N> tok]`

标签：`user`、`text`、`thinking`、`tool <ToolName>`、`result <ToolName>`
（孤立结果）、`image`、`compaction`；未知 kind 用空格替换 `_`。description
来自有界 `Detail`（§3.2）；失败工具保留 `✗`/result 摘要；未完成且非 user
追加 `…`；`Tokens>0` 追加 `· <humanizeInt(Tokens)> tok`，0 不显示。每块
token 是 digest 的 `EstimateContentTokensForWire` 启发式估算（工具结果合入
tool_call）；header 的 tokens 是 digest 总上下文（usage 聚合 + trailing +
pending），两者分别说明，不称为 provider-exact。

窗口规则 `inspectorPreviewBody(width,maxRows)`：

- `maxRows <= 0`：空 body，`remaining=len(blocks)`。
- `len(blocks) <= maxRows`：按 Seq 升序全显示，`remaining=0`。
- `len(blocks) > maxRows`：显示**最后 `maxRows` 个块**，`remaining=
  len(blocks)-maxRows`（早期被省略数）；hint 复用
  `… 还有 N 块 · Enter 全屏 · ↑/↓ 切换 · Esc 关闭`。
- 行内容 `theme.System.Render(TruncateToWidth(formatSubAgentBlock(block),width))`；
  空 blocks 且 `maxRows>0` 显示占位；总行数仍由 `renderSubagentPreview` 补齐为
  `layout.previewRows()`。
- live 同 Seq 更新（Detail/Result/Tokens/Done）与 append 经 relayout 重渲染；
  不篡改 `v.meta`。header live 字段优先 row，fetch/loading/final/pin/error
  状态取 inspector/view；允许 live 已推进而 transcript 未到的短暂状态，不改
  fetch 状态机。

### 3.2 有界 `clipDetail`（精确保留旧语义）

实现一个**固定输入扫描预算**的 `clipDetail`（内部常量
`subAgentDetailMaxScanBytes = 8 << 10`，不导出；`SubAgentDetailMaxRunes=160`
不变）。语义必须与旧实现逐项一致：

- 以 `\n` 分行（不把 `\r` 当换行）；跳过首个非空行前的空行/全空白行；只取
  **首个非空行**，后续行永不影响结果，也不产生省略号。
- 旧 sanitize：tab→空格，其它 C0 控制字符与 DEL 删除（包括 `\r`）；随后
  `TrimSpace`（Unicode whitespace 剥离行首尾）。逐 rune 处理，不调用
  `strings.Split`，不对整行构造完整 `[]rune`。
- 首个非空行经 sanitize/TrimSpace 后：≤160 runes 原样返回；>160 runes 返回
  前 159 runes + `…`（总数 ≤160，省略号包含在上限内）；恰好 160 runes 后仅
  剩被 trim 的空白/被删除控制字符时不加 `…`。
- 预算规则（无歧义）：只有在**扫描预算内已确认**首个非空行结束，或已读到换行/
  EOF 且其后只有可 trim 内容时，才确定“不截断”；若在首个非空行内耗尽
  `subAgentDetailMaxScanBytes` 且尚未遇到换行/EOF，无法确认行尾只剩可 trim
  内容，按截断处理：已收集 ≥160 runes 时输出前 159 runes + `…`；已收集
  <160 runes 时输出已收集 runes + `…`（若已有任何内容）；完全没有非空内容则
  返回 ""。因此 `160 个 x + 超过 8KiB 的无换行尾随空格` 在预算耗尽时加 `…`
  （这是有界扫描对病理无换行尾部的明确取舍）；而在预算内确认 `160 个 x` 后
  只剩空格的普通输入不加 `…`。控制字符删除/空白 trim 同样遵循“预算内确认才
  免省略号”规则。
- 扫描预算内没有非空行则返回 ""；这是有界 preview 契约，所有调用方
  （text/thinking/toolSubject/toolResultDetail/user prompt）统一遵守；旧小样本
  golden 不变。
- **非法 UTF-8**：不得先对全文 `NormalizeUTF8`。bounded iterator 逐字节推进：
  合法 UTF-8 rune 完整解码（跨扫描边界时不切半个 rune）；每个非法字节按
  `agentcore.NormalizeUTF8` 规则生成一个 U+FFFD rune；合法 U+FFFD 原样保留；
  `…` 只在上述行截断条件触发。预算按**输入字节**计，输出 rune 上限 160。
- 每次 `metaBlockForWire` 最坏扫描/分配有固定上界；累计流式更新线性而非 O(n²)。
  添加 `-benchmem` 长单行/多行/前导空白基准或分配断言，不设脆弱墙钟阈值。
- `metaBlockForWire` 恢复 `Detail = clipDetail(c.Text)` /
  `clipDetail(c.Thinking)`；`normalizeSubAgentBlock` 继续统一规范化 Detail；
  full transcript 正文由 `fullFromContent` 独立保存，不从 Detail 反建。

### 3.3 全屏完整历史与主 agent 对齐（含大块有界行源）

全屏继续渲染完整 `SubAgentTranscriptBlock`，不因概览改用 metadata 而过滤。

1. `SubAgentBlockText`：保持 Done 后 `newMarkdownRowSource`，流式
   `newStyledTextRowSource(rowStyleAssistant)`，不截断正文。
2. `SubAgentBlockThinking` 新增 `inspectorThinkingSource`，与主
   `renderThinking`/`thinkingRows` 的文本阶段对齐：
   - 正常宽度（width≥3）：gutter = 两格 `"  "`，inner = max(1,width-2)；
     窄宽度（width<3）降级 gutter = min(2,max(0,width-1))，inner =
     max(1,width-gutter)，保证仍有可读正文而不只是越界/全 prefix。
   - **顺序**：先按主 `WrapToWidth` 的同一 sanitizer 执行 `sanitizeTerminal(text)`
     一次（删除 `\r` 及其它控制字符），再 `strings.TrimRight(sanitized,"\n")`，
     然后以 inner 宽度 wrap。不得先 TrimRight 再 sanitize（`"reason\n\r"` 会
     多出空行）；结果必须与主 renderer 的
     `TrimRight(WrapToWidth(text, inner),"\n")` 行级对拍（含 `"\n\r"`、
     `"\n\r\n"`、bare CR）。header 为 `✻ thinking`（System 样式）；body 每行
     在 System span 内加 gutter 前缀；无主 transcript 的 6/400 行折叠。
   - **class-2 选择**：`newStyledTextRowSource` 当前只按 `wrappedRowCount >
     maxCachedBlockRows` 选择 class-2；thinking 构造器必须显式检查
     `len(trimmed) > renderChunkBytes || wrappedRowCount(trimmed, inner) >
     maxCachedBlockRows`，满足任一条件就用 `chunkedTextRows` 分段索引（不物化
     整块行数组），否则用 class-1 `rowsCacheSource`。不得声称现有构造器已按
     bytes 自动选择。所有 `TotalRows`/异步索引/`Rows`/最终渲染由同一个 source
     产生。
   - 最终每个 body/header 行用现有 ANSI-aware 宽度处理保证
     `ui.Width(row) <= width` 且 UTF-8 完整；窄宽度测试断言仍可读或诚实截断，
     不允许固定 prefix+CJK 越界。
   - `Omitted`/`LiveCapped` 仍只由数据诚实标志触发并显示原有提示，不因样式
     绕过。
3. 不改变 user/tool/compaction/image 逻辑；保留 tool args/result/diff 完整显示与
   全屏滚动/跟随/Home/End/阻塞层挂起等 v14 行为。

### 3.4 帧上限错误的 TUI 状态机与 metadata fallback（不修改 `Omitted`）

**服务端分页**：保持现有精确记账、rune 二分、delta/spool/pin 和 `Omitted`
语义。正常块（包括单字段/多字段大块、转义/CJK/spool/大量小块）必须逐字节分页
重建，绝不因页预算把正文改为 `Omitted`；病理极小帧仍按 v14 返回
`ErrTranscriptTooLarge`。本轮增加 default `PageBytes=0`、hostmanager 最小页/
最大页 clamp、24/64 字节请求 id 的真实 runtime 逐字节回归，防止“全 Omitted
假绿”；不新增 page-budget Omitted，也不跳过块游标。

**TUI typed 状态**（新增最小字段，删除冗余 `fallbackErr`）：

```go
type inspectorTerminalCause uint8 // none | tooLarge | other
type fallbackRowMeta struct { desc, activity string; tokens int; startedAt time.Time }
type subagentInspector struct {
    ...
    terminalErr      string
    terminalCause    inspectorTerminalCause
    tooLargeRetried  bool
    fallbackBlocks   []agentcore.SubAgentBlock // 有界静态副本（retire 后使用）
    fallbackOmitted  int                       // 快照之前被省略的块数
    fallbackMeta     fallbackRowMeta           // retire 后 header 用
}
```

- `handleTranscriptErr`：`ErrTranscriptTooLarge` → `settleTerminalCause(
  causeTooLarge,"转录片段超过协议帧上限")`；其它终态保持既有类型。
  `settleTerminal` 对**所有**终态统一：取消/清空 `current`、`discardPending(v)`
  （释放 pending store 临时文件）、清 `nextTry/starting/retry`、`pending=nil`；
  **不清 committed `v.store`**；只在 `finalPending` 时保留现有 incomplete 语义。
- `inspectorNeedsClock`：`terminalErr != ""` 且无当前请求/pending 时返回
  false；不因失败 pending 空转。`inspectorSchedule` 对 terminalTooLarge 不自动
  重试；仅其它可重试错误保持 backoff。
- **fallback 数据（live vs 静态快照）**：
  - 活动 row 存在时，预览与全屏 fallback 都优先实时读取当前 `row.blocks`，与
    概览一致；late progress 追加/更新会触发 relayout 并显示新块。
  - 捕获 `captureFallbackSnapshot(row)` 只保存**有界静态副本**：取最后
    `maxMetadataFallbackRows`（实现常量，建议 2048）个 `SubAgentBlock` 的拷贝，
    `fallbackOmitted = max(0,len(row.blocks)-len(copy))`，并保存
    `fallbackMeta{desc,activity,tokens,startedAt}`；不保存 row 指针。
  - TooLarge 终态且 row 存在时先捕获快照；`onSubagentRetired` 在 detach 之前，
    如果 inspector 的 target 匹配且尚未有可用 committed 内容/快照，则捕获/刷新
    快照；已有快照不丢。retire 后 row 不再存在，header 使用 `fallbackMeta`
    （缺失时使用通用目标/占位），body 使用静态 `fallbackBlocks`（含
    `fallbackOmitted`）。
  - **清理时机**：fallback/元数据快照只在**单页成功提交**（`applySinglePage`
    完成 `commitSingle`）或**多页末页成功提交**（`applyPendingResponse` 完成
    `v.commit(p)`）时清空；`HasMore=true` 的首页/中间页**不得**清空 fallback
    （`v.pending != nil` 不代表有 committed content）；`mergeResync`/`mergeTerminal`、
    身份/游标/merge 失败、pending 中途失败都不得清空。目标切换、session
    reset、close 时清空；成功提交后同时重置 `tooLargeRetried=false` 与
    terminal cause。任何成功响应只有在上述提交条件成立时才算“提交成功”。
- **预览**：正文始终由 §3.1 metadata 渲染（活动 row 优先，retire 后静态快照，
  nil row 占位）；TooLarge 时 hint/header 显示错误说明，绝不空白。
- **全屏一次手工重试**：`enterInspectorFullscreen` 若当前 `terminalCause ==
  tooLarge && !tooLargeRetried`：
  1. `discardPending`（已由 settle 清理，仍做幂等检查），保留 committed store；
  2. 置 `tooLargeRetried=true`，清 `terminalErr/terminalCause/errMsg/finalPending/
     frozen/ended`；`mode=fullscreen`、`follow=true`、清 lineWindow；
  3. 发起**一次**新请求：`q.Rev=0, Instance=0, Known=nil, Cursor=""`,
     `Pin=true, WatchID=ins.watchID, PinSeq=++ins.pinSeq`,
     `PageBytes=transcriptTooLargeRetryPageBytes`（TUI 常量 4 MiB；本地 host
     有界地使用该预算，远程 hostmanager 仍 clamp 到 `[Min, min(MaxHistoryPageBytes,
     MaxFrameBytes-512)]`，绝不绕过帧上限）。
  4. 第一页 `HasMore=true` 时仅建立 pending，**保留 fallback** 直到末页提交；
     末页/单页成功提交后才清 fallback 并重置 `tooLargeRetried`。再次
     TooLarge/其它终态则停止，保留 fallback，不再自动重试。
  5. 该重试仅由**人工进入全屏**触发；preview 的普通 frame clock 永不重试；
     目标切换/reset/success 时重置 `tooLargeRetried=false` 与 terminal cause；
     其他终态（Forbidden/Unsupported/InvalidParams/Closed）不重试。
- **pending 中途 TooLarge**：`settleTerminal` 释放 pending、保留 committed；
  若已有 committed 内容则全屏继续显示它；无 committed 则显示 metadata fallback
  （活动 row 实时，否则静态快照）；不会把未提交 pending 冒充完整内容。
- **全屏 fallback 显示与 footer/滚动**：定义 `fallbackActive` =
  fullscreen 且无 committed content 且（活动 row.blocks 非空或静态 snapshot 非空
  或 `terminalCause == tooLarge`）。此时 `inspectorViewportRows` 从活动 row 或
  静态快照生成 `formatSubAgentBlock` 行（静态快照前加 `… 还有 N 块` 表示
  `fallbackOmitted`），放入**同一 `lineWindow`**（follow/Home/End/滚动与正常
  全屏一致，不伪造 rowIndex）；总行数 = omitted 行（若有）+ 显示块行数；
  `inspectorFooterLine` 用该总数计算真实 `first–last / total`，并加 note
  `元数据概览兜底（转录不可用）`；为空显示固定占位行。已有 committed 内容则
  继续渲染 committed view，footer 显示错误 note（保持既有错误矩阵“保留已有
  内容”）。活动 row 可超过快照上限时展示最后 `maxMetadataFallbackRows` 块并在
  行首加显式省略行，总行数仍一致；不改变正常 view 的行缓存。
- **retire**：全屏 retire 仍触发现有最终拉取；`onSubagentRetired` 在 detach 前
  捕获/刷新 fallback 静态快照与 header 元数据；若最终拉取 TooLarge，已捕获的
  fallback 保留并显示；若 finalPending 无 committed，则释放 pending、freeze
  incomplete，footer 显示错误/兜底；preview retire 仍按现有逻辑关闭。
- 不改变普通 `transcriptPoll`/page 身份校验、pin/Release、viewStore 预算。

### 3.5 v14 契约的精确 supersession

| v14 条款/示例 | 处置 | 替代语义 |
|---|---|---|
| §8.3/§8.7 预览正文从 transcript 顶部渲染前 `previewContentRows` 行（`tasks/spec-tui-subagent-display.md:1574,1652-1663`） | superseded | 预览正文改为 `row.blocks` metadata 尾部窗口（§3.1） |
| §8.3 预览/全屏共用 `blockRowSource`（`:1579`） | superseded for preview only | 全屏继续共用；预览用 `formatSubAgentBlock` 单行元数据 |
| v14 预览示例中的 transcript 正文 | superseded | 概览示例改为类型/工具名+description+token |
| §8.3/§8.4 `ErrTranscriptTooLarge` 终态停止轮询且永不重试（`:1072,1559`） | amended | 仍停止普通自动轮询/不自动重试；允许**人工进入全屏时一次**typed 有界重试，失败后 metadata fallback |
| v14 “单块大于预算不丢字节/只有病理极小帧报错/不静默丢内容”（`:2105,2108,2193`） | **继续有效** | 删除 page-budget Omitted；正常分页逐字节完整；`Omitted` 只表示真实 spool/配额丢失；fallback 明确标注不等于完整 transcript |
| §6.3 首页首单位连 1 rune 装不下/元信息超页 `ErrTranscriptTooLarge`（`:657-660`） | 保持（不改分页契约） | 仅由 TUI fallback + 一次手工重试兜底；不把预算不足改写成 Omitted |
| v14 其余条款（请求状态机、分页、pin/Release、delta、缓存/内存、全屏滚动/切换/错误矩阵等） | 继续有效 | 除上表外不变；失败 pending 释放与时钟停止是明确实现要求 |

同步更新生产注释/测试说明：`subagentinspect.go` 预览/fullscreen 传播注释、
`subagentpanel.go` `formatSubAgentBlock` 说明；README/CHANGELOG 更新；不修改冻结
的 `tasks/spec-tui-subagent-display.md`。

### 3.6 隐私、远程与 token 语义

- `SubAgentBlock.Detail` 本就进入 `SubAgentProgressEvent.Blocks`（远程
  `SubAgentProgress` 与外部 `OnEvent`）；恢复 text/thinking 首行摘要增加同一
  字段的可见信息，但仍是单行、≤160 runes、≤8 KiB 扫描预算，不含完整正文。
  Detail 与 Result **各自**最多 160 runes（不是两者合计）。不声称整条链有固定
  字节上界；沿用现有工具 Detail/Result 的信任/授权模型，不新增字段/权限，不
  引入额外 secret redaction，但记录 text/thinking preview 是有意恢复行为。
- 新增远程 encode/decode 保真测试（text/thinking Detail、token、Done、
  Result/Failed）与 observer/外部 OnEvent 可见性回归；确认 headless stderr
  行只输出 Description/Activity。
- 每块 token 是 `EstimateContentTokensForWire` 启发式估算；header tokens 是
  digest 的总上下文估算（provider Usage 聚合 + trailing/pending），不声称逐块
  provider-exact。测试按 ASCII/CJK/工具结果合并/0 token 计算期望。

## 4. 交互与状态机不变量

- 概览不渲染正文/不读 viewStore 正文；后台 fetch 生命周期保持 v14。
- 尾部窗口最新块可见；早期块 hint 计数；maxRows 0/1 精确；单行不换行、
  宽度截断不拆 CJK/emoji；live 更新/append 自动重渲染。
- `ErrTranscriptTooLarge`：概览不空白；pending 释放、时钟停止、committed 保留；
  仅人工进入全屏允许一次 typed 重试；失败 fallback 的 footer/滚动/行数自洽；
  其它终态不重试；fallback 不冒充完整内容。
- 正常 paging 逐字节完整、无 page-budget Omitted、无静默丢失；真正 spool/配额
  丢失仍按 `Omitted` 显示。
- thinking 源使用统一 bounded class-1/class-2 行源；窄宽度 gutter 降级；全屏与
  主 agent 正常宽度文本/尾部换行一致；无 6/400 折叠但宽度不越界。
- 不修改并发/锁顺序、`subagentPanel.observe`、`handleSubagentTranscriptMsg` 身份
  校验、内存/磁盘预算和冻结接口。

## 5. 测试计划

### 5.1 runtime digest / clipDetail

- 旧 golden 精确保持：`clipDetail("\n\n  first line  \nsecond line") ==
  "first line"`；第二行不加省略号；tab/C0/DEL/`\r`/TrimSpace 规则；160/161
  runes、省略号含在 160 内、160 后仅空白不加省略号；8 KiB 预算边界（合法
  3/4 字节 rune 跨越、非法字节逐字节 U+FFFD、合法 U+FFFD、连续非法字节、最后
  非空行前大量空白/空行）；benchmark/-benchmem 证明流式 partial 不全文扫描。
- text/thinking `MessageStart→Update→End` metadata Detail 精确为有界 preview；
  full transcript Text 仍全文；更新 `TestSubAgentDigestInitialChain`、
  `TestTaskEmitsSubAgentProgress` 旧空 Detail 断言（注释记录行为变更原因）。
- 工具描述/result/user prompt 既有小样本行为保持；成功工具输出不进概览的
  负面控制保留。

### 5.2 TUI 概览与生命周期

- 通过 `subagents.observe`/`subagentProgressMsg` 真正填充 row.blocks，注入与
  transcript 不同正文：每块一行含类型/工具名/description/tokens；不含完整
  正文/完整结果；尾部窗口与 `… 还有 N 块`；`maxRows=0/1`、N<max/N=max/N>max、
  nil row/空 blocks 占位；同 Seq 字段更新/append；预览行数等于 layout；预览不
  调用 viewStore 正文。
- 生命周期矩阵：job ID 迁移（目标存在/不存在、blocks 空/非空）、close/reopen、
  retire 自动关闭、never-live sweep 后晚注册、远程 host wire round-trip + render；
  header live 字段与 fetch 状态的权威关系。
- 旧 preview/键盘/点击/布局测试保留；旧 leading-preview 断言改为 metadata 尾
  窗口契约断言，不删除负面控制。

### 5.3 全屏 text/thinking 对拍

- settled/streaming text/thinking：`""/"\n"/"reason\n"/"reason\n\n"` 行数与主
  renderer 一致；width 1/2/3/4 与普通宽度下 ASCII/CJK/emoji 行宽 ≤ width、
  UTF-8 不切坏、窄宽度仍有可读正文或明确占位；>6/>400 行 thinking 不折叠；
  Home/End/follow/rowIndex/footer/row cache/异步索引一致；大块走 class-2 不物化
  整段行数组；Omitted/LiveCapped 仍标注。
- 真实 runtime（channel 同步 child `thinking + text` 经 Jobs/Transcript 到 TUI）
  预览显示 metadata、全屏显示完整 text/thinking。

### 5.4 TooLarge/帧上限与正常分页

- runtime/hostmanager：默认 `PageBytes=0`、hostmanager 64KiB 最小页与 frame cap、
  24/64 字节 id、真实单块/多字段/转义/CJK/spool/大量小块逐字节重建 Text/Args/
  Result/Diff；断言无 `ErrTranscriptTooLarge`、无 page-budget Omitted、每页
  真实 `hostapi.SuccessResponse` 帧 ≤ MaxFrameBytes、无 `payload_too_large`；
  保留 fake over-page/病理极小帧/旧 host/权限/cursor 的既有负面控制。
- TUI：首次 TooLarge（预览有 metadata；进入全屏只重试一次，用 4MiB 有界预算，
  成功则完整显示/失败则 fallback）；**多页重试第一页 HasMore 保留 fallback，
  直到末页提交才清**；第二页中途 TooLarge/坏 cursor/merge 失败不丢 fallback
  且不触发第二次自动重试；pending 中途 TooLarge（pending 释放、临时文件删除、
  clock 停止、committed 保留或无 committed 时 fallback）；finalPending TooLarge；
  第二次不自动重试；目标切换/reset/成功提交重置重试与 fallback；
  Forbidden/Unsupported/InvalidParams/Closed 不重试。
- fallback 生命周期：live row（late progress 更新实时反映）、nil row、retire 后
  无 row（快照/blocks 上限/omitted 计数/header meta）、无 committed、有 committed、
  pending 失败；footer 行号/滚动/follow/占位一致；fallback 明确标注且不冒充
  完整 transcript；真实 spool loss 仍显示 Omitted。

### 5.5 门禁与旧断言迁移

- 更新 `internal/runtime/subagent_digest_test.go`、`progress_test.go`、
  `cli/tui/subagentpanel_test.go`、`toolcard_description_test.go`（将 cost-only
  测试改为 description 测试并保留成功工具输出不显示的负面控制）；更新过期注释。
- `gofmt`、`go build ./...`、`go vet ./...`、`git diff --check`、
  `GOOS=windows go vet ./...`、`bash .github/scripts/selftest.sh`、
  `go test -race -count=1 ./...`、G13 `/resume` `-race -count=10`。测试 hermetic。

## 6. 实施顺序与文档

1. 本设计 v4 经独立只读审查 PASS 后单独提交、推送设计文档。
2. 实现 runtime clipDetail/metadata → TUI thinking 行源/概览 → TooLarge typed
   状态机/fallback → 旧断言/测试/注释；避免同时由多个 agent 编辑同文件。
3. 关键包单测 + `-race`，再全仓门禁；修复回归。
4. README/CHANGELOG（英文）更新：概览 metadata 尾部窗口、全屏 text/thinking 对齐、
   TooLarge 一次手工重试与 fallback、正常分页无 page-budget Omitted；必要时更新
   架构/能力文档；不修改冻结 v14 文件、冻结 host 接口、`go.mod`。
5. 独立实现审查；修复至 PASS 后逐批 commit/push，禁止 force-push。
