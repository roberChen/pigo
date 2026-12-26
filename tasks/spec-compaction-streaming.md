# 压缩摘要的实时流式进度

## 背景

上下文压缩的摘要请求本身就是一次 LLM 调用，但在这次改动之前，它的推理与正文只在压缩**结束**时随 `compaction` 事件的 `Summary` 一起出现。长会话压缩可能持续数十秒，前端的 `Compacting conversation…` 因此是一个黑盒：用户不知道摘要模型是否在工作、卡住，还是已经写到了哪一段；自动重试时更看不出失败的那次曾经产出过什么。

本规格给压缩加上**与普通回复同等颗粒度**的过程显示：压缩进行中，把摘要模型的推理与正文以累计快照流式送到每个前端，同时完全不改变压缩的结果、检查点正文、事件信封或最终报告的既有形状。

## 目标与非目标

**目标**

1. 自动压缩、手动 `/compact`、`/rebuild` 的无检查点回退路径都能实时流式显示摘要的推理与正文。
2. 流式显示只是过程：压缩一结束（成功、失败、重试、被中断）就丢弃，最终展示仍是原有的检查点块/报告。
3. 重试按尝试（`attempt`）隔离：失败的尝试留下的半截输出不会和下一次尝试拼接。
4. 事件、主机帧与 wire 载荷都保持「累计快照」语义，消费方可以无状态替换渲染；空字段省略，不改变既有事件的形状。
5. 只发最终消息的 provider（无 partial 事件）不产生任何进度事件，行为与从前完全一致。

**非目标**

- 不新增配置开关（流式进度是无条件的，和普通回复的流式显示同一条原则）。
- 不把摘要内容计入 transcript/会话历史，不改变 `CompactionMessage`、`checkpoint.md` 或 `compaction` 事件。
- ACP 不回放、不暴露压缩进度（pigo 不声明 ACP 的 `session.compaction` 能力，见 `tasks/spec-acp-osc.md`）。

## 事件契约

`internal/agentcore/event.go` 新增 `CompactionProgressEvent`：

```go
type CompactionProgressEvent struct {
    Attempt  int         // 1 起算；0 表示生产方没有计数，按第一次读
    Thinking string      // 到目前为止的推理全文（累计，非增量）
    Text     string      // 到目前为止的正文全文（累计，非增量）
    Content  agentcore.ContentList // 顺序化的 provider 内容块快照（深拷贝）
}
```

- `EventType()` 为 `compaction_progress`，实现 `AgentEvent`。
- 只从 provider 的 partial 事件（start / thinking / text / tool-call）派生，**绝不**从终态 done/error 事件派生。
- 快照与上一次完全一致时跳过（不空发）。

## 压缩层

`internal/compaction/summary.go`：

- `SummaryProgress{Thinking, Text, Content}` 与 `ProgressFunc`。
- `GenerateSummaryOutputWithProgress(...)` 在排空 provider 流时派生快照；`GenerateSummaryOutput` 以 `nil` 回调委托，签名不变。
- `Content` 在交给回调前**再深拷贝一次**（`cloneProgressContent`），回调拥有的切片不能与 provider partial 或下一次比较用的快照共享可变字节；`ToolCallContent.Arguments` 是唯一持有字节的块，单独复制。
- **进度快照节流（限制 wire / 回环字节量）**：累计快照若每个 partial 都发，字节量是 O(n²)——2000 个 delta 的 16KB 摘要有约 32MB。因此排空循环在超过 `progressEagerBytes`（4096 字节）**或**超过 `progressEagerSnapshots`（8 个）后，改为按**翻倍阈值**合并：仅当新快照体量 `>= 2 × 上次已发体量`，或新快照**变小**（provider 改写 / 重置输出）时才发。体量按 `len(Thinking) + len(Text) + contentLen(Content)` 计算（`contentLen` 统计 text / thinking / tool-call 参数 / image 数据字节）。小流（字节与条数都在预算内）行为与未节流时逐字节一致；「与紧邻上一次 partial 完全相同则跳过」的变更检测不受影响（节流判断用 `lastEmitSize`，变更比较用 `last`；被节流掉的已变化快照仍更新 `last`，但不更新 `lastEmitSize`）。排空循环结束后若最后一帧仍被节流压着（`pendingFinal`），补发一次承载 `last` 完整累计全文的快照，使消费方的最终视图不会被停在更早的前缀；小流/已逐变化发出的流不补发，done-only 仍 0 快照。节流**不**改变最终摘要、不改变 done-only 静默语义、不改变任何终态事件。改写说明（OBSERVATION-4）：只有**变小**的改写无条件放行，同长度或略长的改写仍按翻倍阶梯压到下一次翻倍或结束补发。
- `internal/compaction/compact.go` 新增 `CompactWithProgress(...)`；`Compact` 以 `nil` 回调委托。

## 运行时

- `internal/runtime/loop.go`：`maybeAutoCompact` 在每次尝试开始发 `CompactionStartEvent` 后，用 `stampCompactionProgress(attempt, ...)` 把摘要快照包成带 `Attempt` 的 `CompactionProgressEvent` 并从 loop 的 emit 发出；回调同步跑在排空 goroutine 上，`emit` 尊重取消。
- `attemptCompaction` / `runCompaction` 增加 `compaction.ProgressFunc` 参数。
- `CompactContextWithProgress`（`manual_compact.go`）以 `Attempt: 1` 转发进度；`CompactContext` 委托。
- `RebuildFromCheckpointWithProgress`（`rebuild.go`）只在无检查点回退（真正调用摘要模型的那条路）转发进度并带 `Attempt: 1`；检查点加载是本地操作，不发任何进度。`RebuildFromCheckpoint` 委托。
- `internal/runtime/headless.go`：`eventEnvelope` 为 `compaction_progress` 输出 `attempt`（>0 时）、`thinking` / `text`（非空时），信封沿用 `type` 判别式；终态 `compaction` 信封不变。

## 主机 / 协议层

- `internal/agenthost/event.go`：新增 `CompactionProgress{RunID, Attempt, Thinking, Text, Content}`，`isHostEvent`。
- `translate.go`：`CompactionProgressEvent -> CompactionProgress`，`Content` 深拷贝。
- `compact.go`：手动 `compact` 与 `rebuild` 的摘要回退直接发 `CompactionProgress` 帧，`RunID` 为空、`Attempt: 1`；**不发** `CompactionStart`（本地 TUI 把 `CompactionStart` 当作自动压缩开始，会劫持它的手动粘性状态）。进度回调在发帧**之前**先把原始 `agentcore.CompactionProgressEvent` 交给会话的观察者链（`hs := h.hookSurfaceSnapshot(b)` 在启动摘要前取一次快照；顺序与自动路径 `turn.go` 的「观察者先看原始事件、再翻译成帧」一致）。因此插件订阅 `compaction_progress` 也能收到手动 `/compact` 与 `/rebuild` 回退的进度；`hooks.HookNotifier` 自然忽略该类型。`hs` 是持锁取出的值拷贝，调用 `hs.onEvent` 或 `h.emit` 时都不持 `stateMu`；终态 `CompactionEvent` 的观察者调用与帧顺序不变。已知边界（OBSERVATION-2）：`pigo serve` 上手动压缩进行中 owner 断开并经 `becomeOwnerless` 清授权时，这一窄窗口内的进度与终态事件仍发给断开前的链——与自动路径「整轮 run 使用同一份 `hs`」语义一致；`/trust`、reload、ownership 接管在 maint 期间均被拒绝。
- `internal/hostapi`：新增有序号事件类型 `compaction.progress` 与 DTO：

```go
type WireCompactionProgressData struct {
    Attempt  int             `json:"attempt"`
    Thinking string          `json:"thinking,omitempty"`
    Text     string          `json:"text,omitempty"`
    Content  WireContentList `json:"content"` // 始终是数组，绝不 null
}
```

  `SequencedEventTypes`、`EventDataTypes`、`EventTable()`、`HostEventTypeMap` 同步登记，golden 文件 `testdata/golden/WireCompactionProgressData.json` 钉住 JSON 形状。
- `internal/hostconvert`：`ToWireEvent` / `FromWireEvent` 双向映射；`Content` 走 `hostwire.ToWireContentList` / `ToAgentContentList`，畸形内容报错。

## 前端

### TUI（`internal/cli/tui`）

- `agenthost.CompactionProgress` 翻译为 `compactionProgressMsg`。**路由有门控**：`RunID != ""`（自动压缩）无条件路由；`RunID == ""`（手动 `/compact` 与 `/rebuild` 回退）**仅当 `Model.manualMaintInFlight` 为真时路由**，否则丢弃该帧但仍返回 `m.waitHostEvent()` 重新武装 reader（返回 `nil` 会断掉帧链）。
  为什么需要门控（D1）：手动命令的结果是 `tea.Cmd` 回复（`compactDoneMsg` / `rebuildDoneMsg`），而 host 的 `CompactionProgress` 帧由独立的 reader 一次一帧读取。完成消息先到、迟到的进度帧后到时，若照旧写入就会在空闲 TUI 里**重建**刚被清掉的实时压缩块并永久残留。自动压缩不受影响：它的 `CompactionStart` / `CompactionProgress` / `Compaction` 都走同一条有序通道。
  `manualMaintInFlight` 生命周期：置位点 —— `/compact` 分发（`m.running = true` 之后）、`/rebuild` 分发、粘性重试 `retryCompaction()`；清除点 —— `compactDoneMsg` 与 `rebuildDoneMsg` 顶部、`recoverBusyDisplay` 按 host 快照复位（`OpCompactAttempt` / `OpRebuild` → true，其余与 idle → false）、会话切换 `swapToSession`、权威重建 `applyRebuildSnapshot`。`adoptHostOperation`（attach 路径）**不**置位：附着到别的客户端正在做的手动压缩时该帧被丢弃（不显示，也不会残留）。
- `transcript.setCompactionProgress(thinking, text)` 写入**两个专用流式块**（思考块 id `compact-think`，正文块），各自维护流式游标；思考块始终排在正文块之前，即使 provider 先发正文。它们与普通 turn 的 `activeAssistant` / `activeThinking` 完全独立，互不扰动。
- 所有布局/缓存判定（`assemble`、`rowsCurrent`、`blockRows`、`blockView`、`renderRev`）统一走 `isStreaming(i)`，压缩块与普通流式块使用同一套渲染器。
- `clearCompactionStreaming()` 在两个块存在时移除它们、重映射仍活跃的流式索引、清空行缓存并重排；在 `compactionStartMsg`、`compactionMsg`（重试报告与最终结果）、`compactDoneMsg`、`rebuildDoneMsg`、`runEndMsg` 中调用，因此过程输出绝不会活过一次尝试。最终展示仍是既有的检查点卡片/失败块。
  **例外**：`compactDoneMsg` / `rebuildDoneMsg` 的错误是 `agenthost.ErrBusy` 时**不**清块——被拒的手动尝试没有产生也没有拥有任何进度，屏上的实时块属于真正占用会话的操作（通常是正在跑的一轮里的自动压缩），清掉会把仍在进行的流抹白；此时只清 `manualMaintInFlight` 并照旧恢复 spinner / running 状态。成功、no-op 与一般失败仍清块。
- `/rebuild` 与 `/compact` 有同一条本地 `m.running` 守卫：run 在飞时输入就当场拒绝（`(rebuild unavailable while a run is in progress)`），不启动 spinner、不返回命令、不置 `manualMaintInFlight`。
- 两个专用块只按 `Thinking` / `Text` 渲染，**不**按 `Content` 逐块保序：块顺序被规范化为「思考在前、正文在后」，tool-call / image 块不显示。
- 压缩快照经 `streamRender.ingestSnapshot` 喂入：除了变短，**更长且非前缀的改写**（节流跳变或 provider 整体改写累计文本）也会重置游标，实时块显示新快照全文而不是旧前缀拼新文本；普通 turn 的逐 delta `ingest` 保持 O(delta)，不受影响。

### REPL（`internal/cli/repl`）

- `compactionstream.go` 的 `compactionStream` 维护两个已打印长度游标与「是否有未换行输出」标志；`progress` 只打印每个累计快照的**新增后缀**——推理用暗色（`ui.Dim`），正文用普通样式；`newSuffix(prev, cur)` 在新快照不以旧快照为前缀时（新尝试或缩短的 partial）整段视为新增。
- `event` 是自动路径与测试共用的单一入口：`CompactionStartEvent` 关闭残余行并重置游标、打印 `Compacting conversation…`；`CompactionProgressEvent` 打印后缀；`CompactionEvent` 先 `finish()` 另起一行再调既有 `ui.RenderCompaction`。
- 手动 `/compact` 与 `/rebuild` 在各自打印固定提示后，把 `CompactContextWithProgress` / `RebuildFromCheckpointWithProgress` 的回调接到 `stream.progress`，最后 `finish()` 后打印既有报告。

### stream-json / plugin

- `compaction_progress` 信封：`{type:"compaction_progress", attempt?, thinking?, text?}`；空字段省略。
- plugin `OnEvent` 收到的是同一个 `agentcore.CompactionProgressEvent`，`eventPayload`（`internal/plugin/events.go`）的字段口径与 stream-json 信封一致：`attempt`（>0 时）、`thinking`（非空时）、`text`（非空时），空字段省略——订阅 `compaction_progress` 的插件收不到 `data:{}`。自动路径的进度经 loop 的 emit 进入 agenthost 观察者链到达 plugin；手动 `/compact` 与 `/rebuild` 回退的进度也**先送观察者链再发 `CompactionProgress` 帧**（见「主机 / 协议层」）。

## 不变量

1. **累计而非增量**：每个 `Thinking` / `Text` 都是到该刻为止的全文；消费方可以整体替换渲染，也可以像 REPL 一样只取后缀。
2. **尝试隔离**：`Attempt` 与 `CompactionStartEvent.Attempt` / `CompactionEvent.Attempt` 同一计数；新尝试的第一帧必然重置前端的游标/块。
3. **过程不落盘**：进度事件从不进入 transcript、会话 JSONL、检查点文件或 `compaction` 终态事件。
4. **终态不变**：没有 partial 的 provider 仍只发 `compaction_start` 与 `compaction`；`compaction` 事件的字段集合、`Summary` 与重试语义不变。
5. **内存安全**：每个跨层边界（compaction → runtime → agenthost → wire/前端）都深拷贝 `Content`，回调与消费方都不与 provider partial 共享可变字节。
6. **手动帧不带 `CompactionStart`**：手动 `/compact` 的进度帧 `RunID` 为空，不触发自动压缩状态机。
7. **字节有界且末帧完整**：累计快照超过 `progressEagerBytes` / `progressEagerSnapshots` 后按翻倍阈值合并，流结束时对被压住的最后一帧补发一次完整累计全文快照；长摘要的累计进度字节为 O(final size)（实测 2000 delta / 16KB 为 16 帧 / 约 65KB 快照字节，即约 4 倍最终体量，仍远小于 8 MiB 回放环），不会挤掉 host 回放环与订阅队列；小流行为逐字节不变，节流只影响「发了多少帧」，不影响任何内容、终态或结果。
8. **手动进度同样可见于观察者**：手动 `/compact`、`/rebuild` 回退的每个进度快照先过观察者链（plugin `OnEvent` / hook 分发器），再发帧；终态 `CompactionEvent` 仍只过一次。

## 验证

- `internal/compaction/progress_test.go`：累计快照、推理/正文拼接、深拷贝、done-only 不发进度、`CompactWithProgress` 转发。
- `internal/runtime/compaction_progress_test.go`：自动压缩带 `Attempt`、手动 `Attempt: 1`、`/rebuild` 回退流式而检查点路径静默、`compaction_progress` 信封。
- `internal/agenthost/compaction_progress_test.go`：翻译时的深拷贝、手动压缩发进度且不发 `CompactionStart`。
- `internal/hostconvert/compaction_progress_test.go` + `internal/hostapi/testdata/golden/WireCompactionProgressData.json`：wire 往返、空 `content` 为数组、畸形内容报错。
- `internal/cli/tui/compaction_progress_test.go`：专用块布局、先正文后推理仍排在后面、不扰动普通 turn、清理后的索引重映射、所有收束路径都丢弃、帧路由。
- `internal/cli/repl/compaction_progress_test.go`：后缀游标不重复打印、换行、替换重置、`event` 序列、`/compact` 与 `/rebuild` 回退的流式输出顺序。
- `internal/compaction/progress_throttle_test.go`：小流逐变化发出、2000 delta / 16KB 长流的快照数上界（<= 16）、累计体量上界（<= 4× 末帧）与**末帧等于最终全文**（结束补发）、翻倍阶梯表、改写（变短）快照不被吞、`contentLen` 计入 tool 参数与 image 载荷、结束补发对 eager 小流与 done-only 均为 no-op。
- `internal/plugin/events_test.go`：`eventPayload` 的 `compaction_progress` 字段与空字段省略（`TestEventPayloadCompactionProgress`）；真插件订阅后收到 `attempt/thinking/text` 的端到端投递（`TestEventNotifierDeliversCompactionProgress`）。
- `internal/agenthost/compaction_progress_frames_test.go`：手动 `/compact` 与 `/rebuild` 回退时观察者链观察到 `CompactionProgressEvent`（`Attempt: 1`、内容），终态仍是单个 `CompactionEvent`，检查点路径 0 次。
- `internal/cli/tui/compaction_progress_test.go`：另覆盖更长非前缀改写（`TestTranscriptCompactionProgressReplacesLongerNonPrefixRewrite`）——实时块替换为整段新文本，随后前缀扩展仍追加、变短改写仍重置。
- `internal/cli/tui/compaction_stream_ui_test.go`：`ErrBusy` 拒绝不清别人的实时块（`compactDoneMsg` / `rebuildDoneMsg` 两例）、一般失败仍清块、run 在飞时 `/rebuild` 被本地拒绝。
- `internal/hostmanager/compaction_stream_backpressure_test.go`：端到端回归（MINOR-4）——真实 agenthost + manager 跑 2000 delta / 16KB 手动压缩，唯一订阅者打开但不消费（停滞）；断言无 `resync.required`、`Stats().Overflow == 0`、进度帧 `<= 24`、累计载荷 `<= 4×` 最终摘要且末帧为完整摘要、回放环仍覆盖 `afterSeq=0`（探针验证：去掉节流时该测试以 `resync.required{overflow}` 失败）。
- `internal/agenthost/compaction_progress_frames_test.go`：另覆盖观察者与帧的先后（`TestManualCompactionObservesBeforeEmittingFrame`）——在观察者回调内挂起，断言此刻 `CompactionProgress` / `Compaction` 帧尚未发出（探针验证：先发帧再观察时测试失败）。
