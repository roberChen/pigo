# 上下文完整性、压缩与记忆系统后续方案（SPEC）

> 状态：**草案 v29，已按 Kimi K3.1 Pro 的 v28 设计复审意见（V28-K01 迁移 committed/abort 真值表）与 v28 P2/P3 逐条修订，等待双方复审 PASS**。审核通过前只允许修改本文档，不修改生产代码。
> 基线提交：`29e800d`（thinking/历史回放与压缩加固）、`7569992`（per-model `compact_at` 取代阈值阶梯）。
> 日期：2026-12-29。
> 审核历史：v2（`design-review-{kimi,minimax}.md`）；v3（`design-review-v3-{kimi,minimax}.md`）；v4（`design-review-v4-{kimi,minimax}.md`）；v5（`design-review-v5-{kimi,minimax}.md`）；v6（`design-review-v6-{kimi,minimax}.md`）；v7（`design-review-v7-{kimi,minimax}.md`）；v8（`design-review-v8-{kimi,minimax}.md`）；v9（`design-review-v9-{kimi,minimax}.md`）；v10（`design-review-v10-kimi.md` REJECT、`design-review-v10-minimax.md` PASS）；v11（`design-review-v11-{kimi,minimax}.md` REJECT）；v12（`design-review-v12-{kimi,minimax}.md` REJECT）；v13（`design-review-v13-{kimi,minimax}.md` REJECT）；v14（`design-review-v14-{kimi,minimax}.md` REJECT）；v15（`design-review-v15-kimi.md` PASS、`design-review-v15-minimax.md` REJECT）；v16（`design-review-v16-{kimi,minimax}.md` REJECT）；v17（`design-review-v17-kimi.md` REJECT、`design-review-v17-minimax.md` REJECT）；v18（`design-review-v18-kimi.md` REJECT；MiniMax v18 未产出报告）；v19（`design-review-v19-kimi.md` REJECT；MiniMax v19 未产出报告）。v20（`design-review-v20-kimi.md` REJECT；MiniMax v20 未产出报告）；v21（`design-review-v21-kimi.md` REJECT；MiniMax v21 未产出报告）；v22（`design-review-v22-kimi.md` REJECT；MiniMax v22 未产出报告）；v23（`design-review-v23-kimi.md` REJECT；MiniMax v23 未产出报告）；v24（`design-review-v24-kimi.md` REJECT；MiniMax v24 未产出报告）；v25（`design-review-v25-kimi.md` REJECT；MiniMax v25 未产出报告）；v26（`design-review-v26-kimi.md` REJECT；MiniMax v26 未产出报告）；v27（`design-review-v27-kimi.md` REJECT；MiniMax v27 未产出报告）；v28（`design-review-v28-kimi.md` REJECT；MiniMax v28 未产出报告）。本稿 v29 对 V28-K01 与 v28 P2/P3 逐条修订（见 §3、§5.19–§5.55）。

## 1. 背景与目标

`29e800d` 已修复最紧急的回归：OpenAI Chat 回放 `reasoning_content`、Responses 回放 `reasoning` input item、Anthropic 保持 signed thinking 回放；压缩阈值、cut point、摘要 transcript、子 Agent digest、TUI/报表统一计入 thinking；`DropsThinking` 仅保留兼容且 `ReplaysThinking` 恒为 true。`29e800d` 还修复了交错 thinking 顺序、并行 tool result 合并与 `is_error`、Responses 终态 function_call、尾部超大 tool result 导致 compaction 永久 no-op、过期 watermark、run result 独立 journal、空指令块覆盖旧摘要、图片 marker、压缩提示词等。

但两轮独立代码审计与本轮两轮设计审核均判 **REJECT**。确认的缺陷覆盖：

- 压缩转录超预算时丢弃窗口最旧消息，但 checkpoint 仍宣称覆盖整个窗口（Kimi P0-1 / MiniMax P1-01）；
- 固定 2000 字符的 thinking/tool result 转录截断、固定 8K 摘要输出、固定 6000 字符文件清单会丢掉中段关键事实（Kimi P1-7 / MiniMax P2-08）；
- cancel/error 收尾只保留 text，partial thinking 被删除，且图片/工具恢复路径还会删除整条失败 assistant（Kimi P0-2 / MiniMax P2-04 / DR-K01）；
- checkpoint 只校验 watermark 上界，同长度/更长分支可套用错误摘要（Kimi P0-3 / MiniMax P2-05）；
- Responses 终态对账按全局 block kind 短路，多个 terminal message/reasoning item 只保留第一份；reasoning `id`/`encrypted_content` 不持久化、无 provider 作用域、请求侧无 `store/include`（Kimi P1-2 / MiniMax P2-06、P2-07、D-05）；
- 用户指令 ledger 在 digest 为空时确定性丢旧 verbatim，固定预算淘汰旧禁令，refs 无法经 checkpoint.md round-trip 或取回（Kimi P1-1 / MiniMax P2-03）；
- replay repair 静默删除孤立 tool result，且 synthetic 插入位置会破坏 tool_result 邻接（Kimi P1-3 / MiniMax P2-10 / D-04）；
- session JSONL 写侧无上限、读侧 16 MiB scanner 上限，可能写出无法 resume 的会话（Kimi P1-4 / MiniMax P1-02）；
- 图片错误恢复会永久删除整个会话（包括无关用户历史）的图片，且缺少持久逃生口（Kimi P1-6 / D-10）；
- ephemeral memory reminder 的 `lastBody` 跨 turn 去重使记忆在下一轮彻底消失；checkpoint.md 被索引为 `TypeFree` 且自动召回无 scope 过滤；注入记忆没有持久引用（Kimi P1-5、P2-2 / MiniMax P3-14 / D-11）；
- dream 全局 cursor 可能跳过未进入预算的 session，且读取 abandoned branch（Kimi P2-1 / D-17）；
- 其它：cut point 可能保留 0 条最新消息（MiniMax P2-09 / D-07）、no-op compaction 无终态事件（P3-12）、Anthropic 未建模块静默丢弃（P3-13）、压缩后沿用旧 usage 可能重复触发（P3-16 / D-09）、多次滚动摘要无调用/收敛上限（D-01）、coverage 自证（D-02）、C3 hash 不稳定/空上下文判死（D-03）、C15 缩放绕过路径（D-08）、小窗口阈值（P2-08）、忽略 system prompt/tool schema 固定开销（D-19）。

本 SPEC 的目标：**模型在任意 wire、任意取消/错误路径、任意压缩/重建/记忆链路中都不会丢失重要任务信息、进展和会话内历史；任何有损压缩都必须有可读、可追踪、可恢复的 durable artifact，并如实声明覆盖范围。** 所有修改必须先通过本文档的对抗性审核，再进入实现；实现后再跑全量门禁并由独立 agent 使用 Kimi K3.1 Pro / MiniMax-M4 复核。

非目标：不修改 `go.mod`，不改变既有公共 SDK / ACP 线协议（内部新增字段一律 `omitempty`、向后兼容；新增事件字段如需跨 ACP 暴露会单独评审），不引入新的外部依赖，不把历史原文无条件塞进每一轮 prompt，不依赖真实网络做单测。

## 2. 待办总览

| ID | 优先级 | 领域 | 待办 | 主要位置 | 来源 |
|---|---|---|---|---|---|
| A1 | P0 | 工件存储 | 统一 session state 级 durable `ArtifactStore`（独立 memory/--no-tools；路径、哈希、原子写、只读展开、fork/import rebase），供图片/指令/超大片段/裁剪尾部/记忆快照复用；不可用时不得静默有损 | `internal/agentcore` 类型 + `internal/session`/`internal/artifacts` store | v4 基础 |
| C1 | P0 | 压缩 | 超预算时对**原始消息内容**分块/递归摘要，真实请求字节与 coverage 独立校验；每块尺寸/调用/深度/字节硬上限；无法完整覆盖时只做无损前缀摘要或带 artifact 的显式 omission，永不静默丢 | `internal/compaction/summary.go`、`compact.go`、`runtime/loop.go` | 既有 + Kimi P0-1/MiniMax P1-01 + DR-K02/K03/D-01/D-02 |
| C2 | P0 | 压缩 | 移除生产摘要路径固定 2000 字符 thinking/tool result 截断与固定 6000 文件清单截断；摘要输出/文件清单/digest 预算按窗口缩放并给出唯一公式；完整清单入 durable manifest | `internal/compaction/summary.go`、`tokens.go` | 既有 + Kimi P1-7/MiniMax P2-08 + DR-K07/D-13 |
| C3 | P0 | 检查点 | checkpoint 持久化版本化 `PrefixHash`；拒绝同长度不同分支；空上下文保持现状；legacy 无 hash 显式拒绝并提供用户可见迁移/确认路径 | `runtime/checkpoint.go`、`rebuild.go`、CLI 调用 | 既有 + Kimi P0-3/MiniMax P2-05 + DR-K05/D-03 |
| C4 | P0 | 流式/取消 | 合并而非丢弃 partial thinking/text；decoder 记录终态与块完成来源；Anthropic 仅同 provider 完整 signed block 原样回放，否则 text fallback；thinking-only 轮次三 wire 合法编码；**recovered error assistant 不再删除** | `runtime/stream_response.go`、`provider/*`、`runtime/tool_fallback.go` | 既有 + Kimi P0-2/MiniMax P2-04/D-06 + DR-K01/K04 |
| C5 | P1 | 用户指令 | 指令 ledger 不以空 digest/预算淘汰丢原文；全量用户指令归档到 A1，refs 存 frontmatter 可 round-trip；最新请求确定性优先，超长时显式截断+ref；归档失败保留全文或拒绝安装 | `compaction/userinstructions.go`、`compact.go`、`agentcore/message.go`、`runtime/checkpoint.go` | 既有 + Kimi P1-1/MiniMax P2-03 + DR-K05/D-18 |
| C6 | P1 | Transcript/图片 | 保留 tool name / call id；图片压缩前归档 A1，marker 带可读 artifact ref；checkpoint 带附件清单；session artifacts 加入只读 ExtraRoots 供 `read`/`view_image` 恢复 | `compaction/summary.go`、`agentcore/content.go`、`agenttool` roots | 既有 + Kimi P1-7/MiniMax P2-11 + DR-K06 |
| C7 | P1 | Responses | 按 item 保存 `output_index/id/complete/有序 parts/encrypted`；delta 按 item 路由；终态逐项补齐；`include/store` 走 provider capability；跨 provider/非完整 item 丢弃 id/密文走安全 fallback | `provider/responses.go`、`agentcore/content.go`、provider presets | Kimi P1-2/MiniMax P2-06、P2-07 + DR-K08/D-05 |
| C8 | P1 | Replay repair | 孤立 tool result 转为带 provenance 的 synthetic 消息，只在 pending 清空后的安全边界插入；纳入不可信数据过滤与诊断 | `provider/history.go` | Kimi P1-3/MiniMax P2-10 + D-04 |
| C9 | P1 | Session 持久化 | 同一 `maxSessionLineBytes` 常量约束读与写；写侧原子提交前预检拒绝，读侧长行流式读取；>16 MiB 可读写、>cap 写失败且旧文件不变 | `session/session.go` | Kimi P1-4/MiniMax P1-02 + DR-K09/D-12 |
| C10 | P0 | 图片错误恢复 | request-local 试验 + 成功后按可定位集合持久 sidecar（不依赖 A1）；`/images` 独立逃生口；不原地删除历史图片；`AbnormalToolResult` 携带附件引用 | `runtime/tool_fallback.go`、`agentcore/image.go`、`abnormal.go`、prompt registry | Kimi P1-6 + D-10 |
| C11 | P1 | Cut point | 三段式确定性策略：保留最新轮 → 对超大尾部 tool result 做带 artifact 的有记录裁剪 → 带 `KeptZero/OmittedRanges` 的 cut-at-end；安装前校验压缩后确实 fit；防重复压缩循环 | `compaction/cutpoint.go`、`compact.go`、`runtime/loop.go` | MiniMax P2-09 + DR-K10/D-07 |
| C12 | P2 | 压缩事件 | no-op compaction 也发终态 `CompactionEvent`（复用现有字段，不新增 ACP schema），前端正确结束状态 | `runtime/loop.go`、REPL/TUI | MiniMax P3-12 + D-15 |
| C13 | P2 | Anthropic | 未建模 content block 以隔离占位文本/诊断保留，不混入相邻块；`redacted_thinking` 空 data 防护 | `provider/anthropic.go`、`providers.go` | MiniMax P3-13 + D-16 |
| C14 | P1 | Token 账本 | 以 `CompactionMessage.Timestamp` 推导 fresh usage epoch，不新增 session schema；触发/估算/UI 只用 fresh，成本/缓存统计仍用真实 usage；统一 `lastAssistantUsage` | `compaction/tokens.go`、`runtime/loop.go`、`agenthost/*`、`cli/*` | MiniMax P3-16 + DR-K11/D-09 |
| C15 | P1 | 小窗口阈值 | 单一 `ResolveBudget` 覆盖 plan、liveconfig 回退、subagent 子进程、agenthost；含 MaxInputTokens/未知窗口/FitInputTokens/compact 模板；reserve/keepRecent/trigger 安全钳制并给用户可见 warning | `compaction/tokens.go`、`cli/run/compaction_plan.go`、`cli/liveconfig.go`、`runtime/subagent.go` | MiniMax P2-08 + DR-K10/D-08 |
| C16 | P2 | 固定开销 | 可选把 system prompt + tool schema 估算为 `OverheadTokens` 从预算扣除，避免 32K 窗口下固定开销顶破压缩后上下文 | `compaction/tokens.go`、`cli/run`、`runtime` | D-19 |
| M1 | P0 | 记忆系统 | 删除跨 turn `lastBody` 去重、丰富 query、多 scope 召回、checkpoint/instructions 分类与重索引；注入命中存快照并进入摘要可见性/checkpoint 引用 | `runtime/memory_reminder.go`、`memory/*`、`cli/run/run.go` | Kimi P1-5、P2-2 / MiniMax P3-14 + DR-K12/D-11 |
| M2 | P1 | 真实 provider | 用 Kimi K3.1 Pro / MiniMax-M4 实机验证 thinking 回放、tool result、usage/cache、Responses include/store/effort 方言 | 手工/集成 | 既有 |
| M3 | P1 | Dream | entry 级 per-session cursor、active branch（LoadPath）、LCA/rewind 失效、预算不足分批、待处理队列独立于全局时间 | `dream/distill.go`、`runner.go`、`plan.go` | Kimi P2-1 + DR-K13/D-17 |
| V1 | P0 | 验收 | 全量门禁（gofmt/build/vet/test -race/windows vet/selftest）+ 跨两次压缩/file+inline resume/大行/并发记忆/最终请求大小测试 + 独立验收报告 | 全仓 | 既有 + DR-N04/D-20 |

> 本稿合并了 Kimi `DR-K01..K13` 与 MiniMax `D-01..D-20` 的所有阻塞/非阻塞意见；逐条处置见 §5.3。M3 按审核意见移到 P1 批次。

## 3. 详细方案设计

### 3.1 A1：Session 工件存储（ArtifactStore，路径无关 URI、session state 目录、不可变记录与 import/fork）

**问题**：v3 把 A1 挂 memoryRoot；v4 虽移到 state dir，但 `Import` 只读 JSONL 无 artifact 来源；`ArtifactRef` 依赖方向、相对 marker、fork/import 的 PrefixHash 冲突与 ExtraRoots 装配点/符号链接尚未闭合。

**设计（v13 修订）**

1. **位置与 memory 解耦**：`stateBase = filepath.Join(sessionStoreDir, "state", sessionID)`；`artifactsRoot = stateBase/artifacts`。持久文本只使用路径无关的 `artifact:<完整64位SHA256>` URI；session root 由当前 session 隐式绑定，不把 SessionID/root/绝对路径写入 Summary/Verbatim/marker。`sessionStoreDir` 取 `session.Store.Dir()`（默认 `$PIGO_HOME/sessions`）；调用方无 store 时用 `filepath.Join(session.DefaultDir(), "state", sessionID)`。完全不依赖 `memoryRoot` / `memory.enabled` / `--no-tools` / memory store 打开结果。checkpoint 文件仍在 `<memoryRoot>/sessions/<id>/checkpoint.md`（仅 memoryRoot 可用时 best-effort 写入）；无论 memory 是否启用，压缩安装的 inline `CompactionMessage` 始终随 session 持久化（HEAD `RebuildContext` 已如此）。A1 仍可用，与 checkpoint 文件是否写入无关。删除 session 时清理 `stateBase`。
2. **类型与包依赖**：`ArtifactRef`、`OmittedRange`、`InstructionRef`、`MemoryRef`、`ReplayScope` 放在叶子包 `internal/agentcore`（`session -> agentcore` 无环）；`ArtifactStore` 实现放在 `internal/session`（或只依赖 agentcore 的 `internal/artifacts`）。`agentcore.AbnormalToolResult` 直接使用 `agentcore.ArtifactRef`；`AbnormalDetailsOf` 更新 JSON 解码映射。
   - `ArtifactRef{URI string, SHA256, Bytes, Mime, Kind, CreatedAt}`（均 omitempty 除 SHA/URI/Bytes/Kind）；`URI = "artifact:" + SHA256`（完整 64 hex，绝不 12-hex 短句柄）；`RelPath` 仅为 store 内部派生（`artifacts/<sha>`），不持久化、不进 canonical。
   - **元数据与 Put 持久化协议（V11-P2-05 / V12-K03 / V13-K02 / V14-K05）**：内容 `artifacts/<sha>` 与按用途分离的不可变 metadata `artifacts/<sha>.meta/<useKey>.json`（`useKey=sha256(Kind+"\0"+Mime)` 完整 64hex（空 Mime 先规范化为 `application/octet-stream`，空 Kind 规范化为 `unknown`；`ArtifactRef` 空值同样规范化后比较）；正文 `{Version:1,SHA256,Bytes,Kind,Mime,CreatedAt}` canonical JSON；meta 不参与内容哈希，`CreatedAt` 序列化但不进 canonical 幂等比较，同 content+Kind+Mime 保留首次值）。`Generation` 首次初始化固定整数 1；缺失/0/非整数损坏不得被覆盖。既有 meta 可读但内容不符（SHA/Bytes/Kind/Mime 不匹配）时 `Put/Verify` 返回可见错误；只有该 use 未被任何 durable ref/LostArtifact 引用时 `RepairArtifacts` 才可删除该 bad meta 后由后续 `Put` 重建；被引用则 fail-closed。**同 bytes 可被多个合法 (Kind,Mime) 使用，不产生冲突、不覆盖既有 meta**；不同 Kind/Mime 写不同 useKey 文件。`Put` 在锁内唯一写序：① 若 `artifacts/<sha>` 已存在且 `verifyContent` 通过则跳过重写，否则写 content 临时文件→fsync→rename→**fsync `artifactsRoot`**→`verifyContent`（只重算 content SHA256/Bytes、普通文件/路径安全，**不得要求 meta**）；② 计算 useKey；已有 meta 则校验，否则写 meta 临时文件→fsync→rename 到 `<sha>.meta/<useKey>.json`→**fsync meta 目录 + `artifactsRoot`**；③ 调用**完整 `Verify`**（content + 指定 Kind/Mime 的 meta + SHA/Bytes/Mime/Kind）——**只有完整 Verify 成功 `Put` 才返回成功**。任何一步/目录 fsync 失败，`Put` 返回错误，调用方不得 prepared/发送/安装。空 store 首次 `Put(kind=image, Mime=...)` 必须成功。崩溃半状态（仅 content/缺 meta/仅 meta/缺 content）在锁内由 `Put` 补齐并 fsync；未补齐前 `Verify/Resolve` 返回可见错误（图片缺 meta 不猜）；`RepairArtifacts` 仅对**未被任何 durable ref 或任何 durable rebaseline `LostArtifacts` 声明**的半状态删除 content+meta dir；被引用半状态 fail-closed 报告。**已由 durable rebaseline 行 `LostArtifacts` 声明的 artifact 一律进入 quarantine：正常启动 ④/⑤ 豁免、可见 warning，但 Repair/GC 永不自动删除其 content 或任何 meta use；后续同 bytes Put/修复/引用恢复必须安全成功**（只有显式 `Store.Delete` 删除整个 session 才清理）。`Verify(ref)` 校验指定 useKey meta；`ArtifactStore.Resolve(currentSession, uri, hint *ArtifactRef)`：有 hint 用其 Kind/Mime 精确定位；裸 URI 时枚举 meta，唯一则用，多个时 `view_image` 要求唯一 Kind=image（MIME 来自 marker/ref），`read` 使用唯一非 image meta/内容相同可读，歧义则可见错误；`read`/`view_image` 在路径解析前调用 Resolve（只读、不越权、不接受绝对路径/`..`）。模型 marker 保持 `artifact:<sha>`；图片 marker 保留 MIME 供 hint。旧无 meta 仅允许非图片、Mime=application/octet-stream、Kind=unknown 兼容。
3. **不可变记录而非共享可写文件（修复 V4-05/V4-06）**：
   - 指令记录、注入记录、图片、文件清单、omission 原文均以**单记录一个不可变 A1 artifact**存储（`kind=instruction|instruction-manifest|injection|hit-manifest|memory-manifest|memory-recovery-manifest|image|file-manifest|...`，内容哈希即 ID），不维护可被覆盖/追加改写的 `instructions.jsonl` 或 `memory-hits.jsonl` 共享正文文件。
   - `injections.jsonl` 仅是可重建的**索引**（追加式，不删除），不是 `MemoryRef` 的正文来源；`MemoryRef`/`InstructionRef`/`AttachmentRef`/`Omission` 指向不可变 artifact。
4. **读写、权限与完整性（V12-K03）**：目录 0700、文件 0600；统一 `writeAtomicDurable(dir, name, data)`：临时文件写→fsync 文件→rename→**fsync 目标目录**（新建目录时先 fsync 父目录创建项）；目录 fsync 失败必须返回错误，不“尽力”继续。`Read/Open/Verify` 重算并校验 `Bytes`+`SHA256`+meta，`Lstat` 拒绝 symlink/非普通文件/路径逃逸；失败复制/写入清理临时文件，不留半个 stateBase。
5. **ExtraRoots 装配点与只读边界（V4-07）**：
   - 当前 session `stateBase` 只加入 `read`/`view_image` 的只读 roots；`write`/`edit` 不加入。现有 `ReadableExtraRoots()` 被四个工具共享，必须拆分为 `ReadOnlyExtraRoots`（read/view_image）与 `WritableExtraRoots`（write/edit）。
   - 四个装配点都必须覆盖：top-level run、goroutine sub-agent（复用父工具时使用子 session state）、process sub-agent（子进程按自身 session 装配）、agenthost；`read`/`view_image` 额外装配当前 session 的 `ArtifactStore.Resolve` URI 解析器；`write`/`edit` 不装配任何 state/artifact 写入；测试 write/edit 写 stateBase 被拒绝、URI 不能被用于写。
   - `stateBase` 加入 roots 前做一次 `Lstat`/不允许 symlink 的检查；工具侧对 ExtraRoots 必须 `EvalSymlinks` 后再做 `resolveWithin`，避免词法解析绕过（A1 API 的 Lstat 不保护模型直接 read 的路径）。
6. **Fork / Import（V4-04，唯一语义）**：
   - **同机 Fork / Import（quiescent 一致快照 + 统一 copying 事务，V20-K01）**：Fork/ImportWithSource 先按规范路径排序取得源与目标 `state/.locks/<id>.lifecycle.lock` 的**跨进程排他 OS 文件锁**，并通过**复合两 ID guard `withExclusiveSessions(ctx, []id, fn)`**按规范路径排序取得源与目标的 lifecycle 排他锁、再按排序取得二者 mutation 排他锁（`flock`/`LockFileEx`，进程崩溃自动释放；释放按逆序；源活跃/held → busy，不复制不一致快照）；禁止调用者自行拼接两个单 ID guard；发布 JSONL 时调用内部 `sessionMutationLocked`/**不得再次取得 lifecycle/mutation 锁**（见第 9 条两级 API），再复制源 session 的**全部持久 state**到新 `stateBase`（artifacts 以 URI/内容哈希存放、journal、`suppressed-images.json`、`reasoning-replay.json`、request-state 计数器、权威 allocator `injection-seq.json`、uses、manifests；不复制活跃 lease），目标先写 `.copying {Version:1,OwnerToken,SourceID,StartedAt}`，完整复制+逐个 Verify refs 后以目标 **ExpectedRevision=0/no-replace 新建 v4**（目标 `Revision=1`，不复制源 Revision 值/活跃 lease）原子写新 session JSONL+fsync，再删除 `.copying` 并释放锁；TTL/pid 仅诊断，**不得据过期删除活复制**；可恢复错误先回滚目标并删除 marker（调用者无残留）；crash 或无法安全回滚时释放 OS 锁并保留 `.copying` 死事务由 GC 在排他锁下 quarantine；成功必须 Verify+原子发布后才删 marker。源保持不变。普通 session 在首 turn 运行期持有 `lifecycle.lock` **共享锁**（从 genesis/任何 state 写入前到 lease/run 结束）；GC 取得**排他锁**后才检查/清理，因此与 JSONL 发布/复制互斥。**所有 session JSONL mutation/publication（`Save`、`SaveEntries`、`Append`、`AppendBranch`、`SetTitle`、`SetTitleSeed`、compaction/session install、迁移及未来 writer）必须通过 Store 唯一 `withSessionMutation(id, fn)` guard：在最初 Load/check 之前取得共享 lifecycle 锁，持有到最终 atomicWrite rename+fsync 完成；禁止裸写 JSONL**。这样 idle `SetTitle` 的 Load→rename 也与 Delete/GC 互斥，不能复活悬空 JSONL。canonical PrefixHash 只含逻辑 URI/内容哈希，不含路径/SessionID/seq；fork/import 后同一 `artifact:<sha>` URI 在新 `stateBase` 解析为副本，PIGO_HOME 迁移按新 root 解析，源 session 删除不影响新 session。实际 `InjectionSeq/EventSeq/PrevEventSeq/watermark` 原值保留，新 session 首条 prepared Seq > 所有继承 watermark。
   - **Import**：保留既有 `Import(inPath, now)` 用于无 artifact/state 引用的旧会话；含引用时新增 `ImportWithSource(inPath, srcStateRoot)`（CLI 同机默认 `state/<header.ID>`）使用与 Fork **同一个** `withExclusiveSessions(ctx, []id, fn)`（lifecycle 排他 + mutation 排他，按路径排序/逆序释放）+ `.copying` 事务、内部 `saveEntriesLocked` 以目标 ExpectedRevision=0/no-replace 新建 v4（`Revision=1`）完整 Verify 与原子 JSONL 发布（不得调用会再次取锁的公共 SaveEntries）（保持 URI 内容、Seq/watermark 一致）；源活跃/缺源/损坏/路径逃逸可恢复错误：回滚目标 state+删除 `.copying` 后无残留；进程 crash：释放 OS 锁并保留 `.copying` 死事务由 GC 在排他锁下 quarantine（不是调用者可见残留）；发布 JSONL 后失败不回滚已发布可见会话（转入可报告修复）。纯 JSONL 跨机器含 refs 显式错误，不复制悬空 ref。测试同机 fork/import、sidecars/URI 解析、源删除后新 session 仍可读、可恢复失败无残留、crash 死事务清理。
7. **注入账本 genesis（V11-K01 / V12-K03，唯一初始化协议）**：`stateBase` 首次创建/使用前，按 §3.18.5 唯一 bootstrap 全序：先原子写 `stateBase/injections.genesis.json`（`{Version:1,Generation}`，首次 `Generation=1` 整数；fork/import 保留原值；不得为 0/缺失），**此时不创建 allocator**；只有随后取得 session lease、完成重读与 seqProven 校验后，才 no-replace/原子发布 `stateBase/injection-seq.json {Version:1,NextInjectionSeq:nextSeq}`（空 stateBase nextSeq=1）并 fsync。**genesis 写序**：在 `stateBase` 写临时文件→fsync→以真正 no-replace 原语（已 fsync 的临时文件 `link` 到 `injections.genesis.json`，或平台 `renameat2(RENAME_NOREPLACE)`；**不得用非原子的直接 `O_EXCL` 写入**）发布→fsync `stateBase`；若 `stateBase` 是本次新建，再 fsync 其父目录。并发初始化：若目标已存在则读取并校验同 `Generation`，绝不覆盖/不 last-writer-wins。**必须在任何 A1 artifact、`request-state.json`、`lease.json`、`injections.jsonl` 写入之前成功返回**；且所有 state 创建/恢复/写入前先取得当前 session 的 lifecycle 共享锁（GC 排他锁互斥，V20-K01）；bootstrap lock 在 lifecycle 共享锁内取得；目录或文件 fsync 失败即 genesis 失败。genesis 存在是“已初始化注入账本”的唯一持久证明；空 journal（0 事件）合法 next=1。genesis 写失败/`stateBase` 不可写/allocator 初态尚未发布：本次 run 进入**无记忆注入降级模式**（不写 journal/lease/request-state、不分配 InjectionSeq/RequestKey、不发送任何 memory reminder、可见 warning；如后续需要写入则中止该 turn），不按 busy 假称已有 lease；README/§6 声明并发保护在降级模式不可用。genesis 缺失但存在 state/artifact/watermark/checkpoint 痕迹视为旧版或损坏，必须显式迁移/恢复（§3.18.5）；任何“同一初始化”均服从 §3.18.5 的 lifecycle 共享→bootstrap→lease→校验→allocator 顺序，不得先发布 `Next=1`；**genesis 已存在但 JSON/Generation 损坏**时普通启动 fail-closed，只有无 journal/无注入痕迹时允许 `injection-recover --migrate --repair-genesis` 重写，否则报可见错误，不覆盖损坏文件。fork/import 复制 genesis（保留同一 Generation；seq 继续继承值）。
8. **不可用矩阵（v13 明确）**：`memory.enabled=false` / `--no-tools` / memory store 失败：A1 正常；`stateBase` 可写但 artifacts 写失败：C10 仍可把 hash 列表写入 state sidecar；需要 artifact 的 C1 omission/C5/C6 走保留原文/不安装/永久错误；`stateBase` 不可写或 genesis/Put 目录 fsync 失败：A1 不可用 + **memory injection 禁用**（不写 journal/lease/request-state/seq，不发未入账 memory），run 内内存 latch + 可见 warning，普通 base 请求可继续（并发 lease 保护不可用，README 明示），不静默删除历史、不谎称可恢复；会话本身也无法可靠持久化时由 C9 中止并标 unsaved。
9. **清理、GC 与半状态修复（V20-K01；不再以缺 JSONL 单独授权删除）**：
   - `Store.Delete` 是显式删除（**双根/备份统一事务 + 持久 tombstone，V23-K02**）：取得目标 `withExclusiveSession`（lifecycle 排他 + mutation 排他；活跃 lease/共享锁存在 → busy）。第一步在 `sessionStoreDir/.tombstones/<id>.json` 原子写+fsync **唯一严格 schema** `{Version:1,SessionID,State:"deleted"|"reusing"|"migrating",Phase string omitempty,Conflict string omitempty,OldIncarnation string,NewIncarnation string omitempty,OwnerToken string,StartedAt time,CompletedAt time omitempty,MigrationID string omitempty,OldContentHash string omitempty,LegacyBackupName string omitempty}`（stateBase 外；旧二进制不感知但新 Store 所有入口先查；**required 真值表**：deleted 允许 OldIncarnation=""/New/Migration 空；reusing 需 NewIncarnation、Migration/Phase 空；migrating 需 NewIncarnation/MigrationID/OldContentHash/LegacyBackupName 且 Phase∈{prepared,v4_published,legacy_renamed,committed,aborting,conflict}；`LegacyBackupName` 必须等于由 `<id>.v3.migrating.<MigrationID>` 派生的安全 basename（`<id>.v3.conflict.<MigrationID>` 同理；不得信任磁盘任意路径）；`Phase` 仅 migrating 合法；`Conflict` 仅 conflict/aborting 可非空；`CompletedAt` 仅清 marker/reusing 完成时可设且 >= StartedAt；`OldContentHash`/MigrationID/NewIncarnation/OwnerToken 严格 32/64-hex；deleted 的 Phase/Migration/NewIncarnation 必须为空；reusing 的 Phase/Migration/OldContentHash/LegacyBackupName 必须为空；unknown field/缺 required/forbidden 非空/非法时间或 hex/ID 不符/未知 State/Phase fail-closed；MigrationID/NewIncarnation/OwnerToken 均随机 128-bit 32-hex）；第二步删除/移走**全部表示**：`context-v4/<id>.jsonl`、legacy `<id>.jsonl`、`<id>.v3.migrated`、`<id>.v3.migrating.<MigrationID>`、`<id>.v3.conflict.<MigrationID>` 及统一枚举的备份/临时文件（`<id>.*.bak`、`<id>.*.tmp`、仅该 ID 前缀且经安全 basename 校验，不做目录外匹配），逐项 fsync 目录；第三步仅在全部表示不可见后幂等清理 `stateBase`（含 artifacts+meta）；tombstone **保留**。**CreateReuse 可恢复事务（V24-K01/K03）**：仅在 `withExclusiveSession(id)` 内，（沿用上述唯一严格 schema；CreateReuse 只接受 `deleted` 或可续作 `reusing`，`migrating` 拒绝并提示 `ResumeLegacyMigration`；转换到 reusing 也是原子写+文件/目录 fsync；损坏/ID 不符/未知 State/reusing 缺 NewIncarnation 均 fail-closed）；`reusing` 时持久化新随机 128-bit `NewIncarnation`（仍隐藏全部表示），随后以 `{ID,Version:4,Incarnation:new,Revision:1}` **no-replace** 发布并 fsync v4；若已有 v4 的 Incarnation != NewIncarnation → 隔离/报错，不覆盖不清 tombstone；确认无 legacy/备份/temp 残留后原子清除 tombstone 并 fsync 目录（清后响应前 crash 重试返回 `ErrSessionAlreadyExists`/可诊断，不 fallback；v4 已 durable）。任一 crash 后重跑 CreateReuse：若 tombstone `reusing` 且已有匹配 NewIncarnation 的 v4，则校验并完成清理/清 tombstone；若尚未发布则用持久 NewIncarnation 发布；旧 HEAD 期间写入的 legacy 在 tombstone 下不可见，完成前被删除，之后也因 v4 存在而不会 fallback。显式 CreateReuse、MigrateLegacy/ResumeLegacyMigration、AbortLegacyMigration 是仅有的内部 locked tombstone 例外（各自校验合法 tombstone State；普通 Load/List/Export 等全部隐藏）；不得复用公共 Save 重入。任一 crash 点后 tombstone 使 `Load/LoadPath/Exists/List/ListResumable/Preview/Export/Fork/Import/GC` 一律把 ID 视为已删除，**绝不 fallback 到幸存 legacy/v4**；重跑 Delete 完成清理。清理 state 失败返回可重试 warning；对缺失 JSONL 幂等成功；**绝不出现“任意 JSONL 在但 refs 已被删”**。
   - `Store.GCState()` 对每个候选取得 `state/.locks/<id>.lifecycle.lock` **排他锁**（拿不到 → 活跃/跳过），在锁内重新读取 `.tombstones/<id>`、两个根 JSONL（v4+legacy）、`.v3.migrated`、`.v3.migrating.*`、`.v3.conflict.*`、lease、`.copying`、genesis/journal/allocator/artifacts：tombstone `deleted`/`reusing` 存在时按删除/复用事务隐藏并可按对应规则清理；**tombstone `migrating` 存在时 GC 一律 skip+报告“需迁移恢复”，不得删除/quarantine/改名任何 v4、legacy root、`.v3.migrating.<MigrationID>`、`.v3.migrated` 或 stateBase**（唯一恢复源）；`migrating` 不授权删除。仅当 (a) 不存在任何 JSONL 表示（含 legacy/v4/.v3.migrated/.v3.migrating.*）、无活跃 lease、无 live `.copying`、且无任何 durable state（genesis/journal/allocator/use/artifact/manifest/request-state/sidecar）时可按空/临时目录清理；或 (b) 无 JSONL 且存在 `.copying` 但已无任何进程持有锁（死事务）时，将整个 `stateBase` 原子 rename 到 `state/.gc-quarantine/<id>-<nonce>` 后删除（rename 前 fsync 父目录）。**普通含 genesis/journal/allocator/artifact/use/manifest/lease 的无 JSONL state 是合法首 turn/crash 状态，必须保守保留并报告 orphan，不得自动删除**；**仅 `deleted/reusing` 可按各自事务清理（tombstone 保留）；`migrating` 一律 skip+报告，绝不适用本句**；需要清理时只能用户显式 `Store.Delete`/`session delete --orphan-state`（同样取排他锁）。
   - **统一 copying 事务**：Fork 与 ImportWithSource 都在目标 `lifecycle.lock` 排他锁内写 `.copying {Version:1,OwnerToken,SourceID,StartedAt}`，完整复制+Verify+原子发布 JSONL 后才删除；锁由 OS 进程持有并自动释放，**TTL/pid 不参与安全判定**；若复制超时仍持有排他锁，GC 无法取得锁，绝不会按过期误删；锁丢失/失败必须中止且不得发布 JSONL。旧 `.forking` 仅作为需迁移的 marker；无活锁时按死事务/空目录处理，有活锁则保留。
   - **跨进程锁原语**：`internal/session` 提供 `acquireStateLock(ctx, id, shared|exclusive)`，Unix `flock(LOCK_SH|LOCK_EX)`、Windows `LockFileEx`，锁文件含 `{Version:1,OwnerToken,PID,StartedAt,Mode}` 仅诊断；OS 崩溃自动释放，不靠 TTL 抢占活锁。**两级跨进程锁（V22-K01/K02）**：① `lifecycle.lock` 共享用于保护 state 不被 Delete/GC/Fork/Import 清理（普通 session 从任何 state 写入/首 turn 前持有到 run/lease 结束），排他用于 Delete/GC/Fork/Import；② `mutation.lock` **每 session 跨进程排他**，覆盖每次 JSONL read-modify-write 从首次 Load/check 到最终 rename+fsync 的全程，串行化所有 writer（`Save/SaveEntries/Append/AppendBranch/SetTitle/SetTitleSeed/AppendCompactedContext/compaction install/迁移/创建/CreateReuse/Delete`），防止 writer×writer last-writer-wins 丢更新。**冻结 API/重入规则（P2-4）**：普通 run 启动取得一次 `LifecycleToken`（lifecycle 共享）并在 run 内复用；公共 `withSessionMutation(id, fn, opts...)` 若传入该 held token 则**不再申请/释放 lifecycle 锁**，只申请 mutation 排他（独立 fd/refcount，绝不误释放 run 的共享锁）；idle writer 才自行 acquire/release lifecycle 共享。`withSessionMutation` 仅接受不可伪造 token 或内部调用；`withExclusiveSessions` 对重复/相同源目标 ID 直接拒绝；释放逆序。测试含 Delete 排他等待期间 run 内 Save/Append 不发生自死锁、Windows LockFileEx。公共 `withSessionMutation(id, fn)`=lifecycle 共享+mutation 排他（idle）；`withExclusiveSessions(ctx, ids, fn)`（单 ID 是其特例）= 先拒绝重复/相同源目标 ID（typed error，不去重），按规范路径排序取得全部 lifecycle 排他，再按排序取得全部 mutation 排他、逆序释放，供 Delete/GC/Fork/Import；两者都把不可伪造的 `mutationCtx` 传给内部 `sessionMutationLocked(ctx, fn)`（同一 writer 实现），**已持锁上下文不得再次加锁**，Fork/Import 发布只调用 locked 实现；禁止裸写。锁顺序固定：lifecycle（共享/排他，源/目标按规范路径排序）→ bootstrap（若需）→ session lease（运行/恢复）→ mutation（排他；源/目标按规范路径排序）；idle writer 无 bootstrap/lease 时只取 lifecycle 共享→mutation。全程按此全序，禁止反向。`Store.mu` 仅进程内辅助，不替代 OS 锁。两个 Store/两进程 writer×writer 必须串行化或明确 busy。
   - `RepairArtifacts` 与 GC 只对未引用且未被任何 durable `LostArtifacts` 声明的半状态成对删除 content+meta；**`kind=injection-use`/可识别为 InjectionUse 的 content 与全部 meta 永不进入通用 Repair/GC 删除（valid/未引用/损坏/缺 meta 一律保留或 quarantine+fail-closed），唯一可删路径是 M1 case③ 中本次 Created=true、prepared 确定未 durable、且全量引用图（含其它 Uses）无引用的自有 Use**；`LostArtifacts` 是 quarantine 声明而非删除授权（永不自动删除其 content/meta）；坏 meta 未引用可修复、被引用 fail-closed；`MaxArtifactBytes=64MiB`（Put/Verify 超限 `ErrArtifactTooLarge`；扫描单文件上限同值）；`MaxManifestBytes=16MiB`（所有 manifest/RecoveryManifest/InstructionLedgerManifest/MemoryLedgerManifest 流式 decode/encode 上限，恶意 Count 不预分配），超限 typed error；所有 Verify/hash 路径共用同一流式 chunk+ctx 实现。`EvalSymlinks` 在 read/view_image 对 ExtraRoots 的解析中是**必须**。
   - **强制测试**：无 JSONL+活跃首 turn 的 state 被 GC 必须保留；GC 与 JSONL 发布/Fork/Import 并发（两个进程/两个 Store）不得出现 JSONL 已发布而 state 被删；Import 复制后/JSONL 前崩溃 → 死 `.copying` 清理；Fork 复制超 TTL 但进程存活 → GC 无法取得锁、不删；stale owner 崩溃后独占锁释放 → 死事务清理；`Store.Delete` 与 GC 竞争；源活跃 Fork/Import busy；首 turn 崩溃无 JSONL 的 durable state 保守保留/报告；**Delete/GC/Fork × Save/SaveEntries/Append/AppendBranch/SetTitle/SetTitleSeed/compaction install/迁移 的两个 Store/两进程竞争（含 SetTitle 已 Load 后 Delete 完成再 rename）不得产生 JSONL 在而 refs 缺失；Repair/GC 直接调用对 valid/corrupt/meta-missing Use 一律保留/隔离；case③ 旧 Use 引用同 SHA 新 Record 不删；Import 可恢复失败无残留 vs crash 死 `.copying` 可清理；**V23-K02：v4+legacy+`.v3.migrated` 同 ID→Delete 写 tombstone→各步 crash（tombstone 后/每 unlink 后/state 删除后）→Load/List/LoadPath/Export/Preview 均不 fallback/不暴露；Delete 后旧 HEAD writer 重建 legacy→新 Store 仍隐藏；GC 遇 tombstone 不暴露；**CreateReuse ABA/crash：旧 snapshot(R=1,Incarnation=old)→Delete→CreateReuse(new Incarnation,R=1)→旧 Save/SaveEntries 必须 ErrSessionMutationConflict 且 Enew 不变；旧 R=N/新代 Append 到 N 仍冲突；旧 projection 不得水合新代；CreateReuse 在 reusing tombstone 后/v4 publish 后/清 tombstone 前各 crash × 旧 HEAD 写 legacy，重跑不得暴露 legacy/fallback；****两 Store/两进程 writer×writer：Append×Append、Append×SetTitle、AppendBranch×SetTitle、Append×compaction install、Save×SaveEntries 均不得 last-writer-wins 静默丢更新（两者保留或明确 busy）；Fork/ImportWithSource 在真实 Import API 下成功、无自死锁、两进程/crash/超时测试；旧 writer 只看到 legacy root**。

### 3.2 C1：压缩分块、迭代输出预算、消息边界提交与独立覆盖审计

**问题**：v8 输入侧闭合但输出侧 `outCap` 被 section 预算绑定（E=4096 170 token、E=32768 1972 token）、与 digest 预算矛盾（1.25×outCap）、无 strict/rechunk；v9 将输出许可与滚动 section 预算解耦，并用有界迭代使其自洽。

**设计（v13 修订，唯一算法）**

1. **原始 segment**：`rawConversationParts` 不预截断。图片 `external-image`：decoded bytes 长度/SHA；base64 非法用 raw Data 长度/SHA 标 `InvalidImage=true`（C3 同规则），可归档/`/images off`，不使会话永久不可压缩。
2. **最小窗口/预算来源**：`MinSummaryInputTokens=4096`；`EffectiveInputTokens < 4096` 自动禁用、手动永久 `ErrNoRoomForConversation`（§6/README）。`E=EffectiveInputTokens`（未知窗口为 Planning）、`fixed=fixedPromptTokens`（选定模板真实空 chunk 渲染）。
3. **模板与输出契约**：
   - `standard`：现有契约（`<analysis>` + 11 个固定标题 + 最后一个 `<user-instructions>` 块）；常量 `MinRollingSummaryTokens=512`、`MinRollingDigestTokens=128`、`MinOutputTokens=640`；固定/预算由真实模板渲染测试。
   - `compact`（全新模板）：最小 system prompt，无 `<analysis>`；固定 4 节 `## Goal` / `## Progress` / `## Next` / `## Critical`，最后唯一 `<user-instructions>` 块；`fixedPromptTokens(compact) <= 1024`（测试断言）；常量 `MinRollingSummaryTokens=128`、`MinRollingDigestTokens=64`、`MinOutputTokens=256`。**update 变体**：prev summary 可来自 standard 或 compact，compact 更新模板同样只要求 4 节（std->compact 迁移由 parser 接受），fixed 同 compact；解析器显式支持 standard/compact 初始与更新输出。
   - **指令块谓词（可判定）**：`requireInstructions = prev ledger 非空（digest/verbatim/refs 或 Manifest.Count>0 任一）|| 当前摘要范围存在真实用户消息指令记录`。require=true 时必须恰好一个 `<user-instructions>` 块且位于最后；缺失/重复/非最后 → `ErrSummaryIncomplete`（strict retry 一次，仍失败不安装）。require=false 时允许零个或一个（若有一个必须唯一且最后）。C5 的“缺失块保留 prev”仅适用于 require=false/空 ledger，并于正文修正一致。
   - **截断/解析失败**：`finish_reason=length`、缺必需标题、格式错误、指令块违规 → 先以 brevity addendum strict 重试一次（**addendum 计入 fixedPromptTokens 并重算 chunkBudget；若 prompt+outCap>E 则先缩小 chunk 或重新求解 outCap**，不放大 cap，计入 256 调用）；仍失败则将本块 `chunkBudgetTokens` 减半重分块再试一次（仅一次；若减半后 `<MinChunkTokens(256)` 或触发 48 块/深度/256 调用/时间上限则直接失败，不循环）；全部失败才 `ErrSummaryTruncated`/`ErrSummaryIncomplete`，**绝不安装残缺输出**。
4. **输出许可与 section 预算（有界迭代，修复 V8-01）**：
   - 初始候选 `soft = min(clamp(E/3, 256, 12288), modelCap)`；`modelCap = modelMaxOutputTokens>0 ? modelMaxOutputTokens : +Inf`（`0`=未知，不参与 min；**`<0` 为非法配置，返回永久配置错误**，不得落入 +Inf；见 §3.2.10 真值表）；最终 `outCap = summaryOutputReserveTokens = hard`（由下方迭代求得；不再有死 `*3/2` 项）。
   - 对每个候选模板（先 standard，不行再 compact）执行**有界迭代**（最多 64 轮；每轮 `outCap = outCap - max(64, outCap/16)`，**只减不增**，直到满足或 `outCap < tpl.MinOutputTokens`）：
     ```
     contentBudget = E - fixed - outCap
     priorBudget = outCap/2
     instrBudget = outCap/4
     memoryBudgetTokens = min(8192, max(0, contentBudget/10))
     chunkBudgetTokens = min(contentBudget - priorBudget - instrBudget - memoryBudgetTokens, 8 * outCap)
     minGrowthTokens = clamp(outCap/8, 64, 256)
     ```
     可行 iff `outCap >= tpl.MinOutputTokens` 且 `priorBudget >= tpl.MinRollingSummaryTokens` 且 `instrBudget >= tpl.MinRollingDigestTokens` 且 `contentBudget >= 512` 且 `chunkBudgetTokens >= MinChunkTokens(256)` 且 **`priorBudget + instrBudget + minGrowthTokens <= outCap`**（一次滚动输出必须放得下滚动摘要+指令+新增，修复 V9-01；在 `MinOutputTokens>=256` 可行域内该式恒真，仅作**不变量断言**，不作为判负门禁）。**保真门禁（V10-04/V11-P2-03）**：`chunkBudgetTokens <= 8 * outCap`（每块输入 token 不超过输出上限的 8 倍）；`8*outCap >= MinChunkTokens(256)` 对 `outCap>=32` 恒成立，因此只需按上式截断 chunk 预算并增加块数；若因 48 块上限/时间/调用上限无法覆盖则返回永久错误，并输出可见 warning。**如实声明（V12-P2-03）**：该门禁只约束单块输入:输出 ≤8:1，不保证累计保真度；累计压缩比约为块数 × 8（低 `max_output` 模型仍可能高倍有损），被压缩原文始终保留在 session JSONL 与 A1 artifact 中。
     **迭代规则（修复 V9-K01）**：初始 `outCap = min(soft, modelCap)`；若 `outCap < tpl.MinOutputTokens` 则该模板直接不可行（**迭代中绝不把 outCap 向上提高**）。不满足则每次 `outCap = outCap - max(64, outCap/16)`，直到满足或 `outCap < tpl.MinOutputTokens`（模板不可行），最多 64 轮。standard 不行切 compact 重算；compact 仍不行 → 永久 `ErrNoRoomForConversation`（plan warning/README/§6）。迭代确认后设 `hard = summaryOutputReserveTokens = outCap`。
     示例（fixed：compact≤1024、standard≈2112；实际由迭代/modelCap/fixed 精确计算并由测试断言）：E=4096 compact≈1365（content1707，prior682，instr341，memory170，chunk514，growth170）；E=8192 standard≈2560–2730（fixed=2112 时为 2730；下降一轮为 2560）；E=16384 standard≈5461；E=32768 standard≈10922；当 `modelCap=256` 且 E=32768 时 `chunkBudgetTokens=min(28148,2048)=2048`，按约 14–18 块覆盖（≤48），不再出现 110:1 的单块压缩；但累计摘要输出仍只有 `priorBudget=128` token，累计压缩比可远高于单块 8:1，必须按 §6 如实提示。`prior+instr+growth` 仅为不变量；`chunk<=8*outCap` 是单块门禁而非累计保真承诺。
   - `promptBudget = E - outCap`；实际每块约束：`chunkText` token ≤ `chunkBudgetTokens` 且 bytes ≤ `chunkBudgetTokens*4`；完整 `prompt=fixed+actualPrior+actualInstr+actualMemory+chunkText` ≤ `promptBudget`（`prompt+outCap<=E`）；`actualPrior<=priorBudget*4 bytes`、`actualInstr<=instrBudget*4 bytes`、`actualMemory<=memoryBudgetTokens*4 bytes`。**唯一总账定义**：`actualInstr = W + M + digest + latestVerbatim + refs展示 + additionalRefs行`（`W`=wrapper，`M`=根 manifest 行，所有分量含换行，见 C5）；`actualMemory = W + M + memoryItems/ref行 + additionalMemory行`（见 M1）；最终以实际序列化字节断言。**C5/M1 的完整 refs 集合写入不可变根 manifest；active prompt 只在 section 预算内渲染有界条目 + 根 manifest URI + 遗漏计数**（V11-K02，精确算法见 C5/M1）。
   - **`condensePrior` 精确协议（V10-02/V11-P2-03/V12-P2-02）**：仅在 `actualPrior > priorBudget*4` 或 rendered instruction digest 超过 C5 digest cap 时调用；输入分别为当前 rolling summary 或当前 digest 文本（不得传 refs/verbatim 原文）；使用同一 selected 模板的更新变体精简 prompt。`targetBudgetBytes`: prior=`priorBudget*4`，digest=`digestCap`（C5 动态算法）；`max_tokens = min(floor(0.8*targetBudgetBytes/5), outCap)`（按保守 5 bytes/token 上界，避免 token 达标但字节超限），并同时断言输出字节≤`floor(0.8*targetBudgetBytes)`；否则最多重试一次，仍失败：prior → 永久 `ErrSummaryNoConvergence`；digest → **显式降级 digest=0** 并记录 `InstructionDigestOmitted{Reason:"condense_failed"}`（完整指令仍在根 manifest/不可变 artifact，不静默丢失原文）。condense 完整 prompt 必须满足 `condenseFixedPromptTokens + condensePromptTokens + max_tokens <= E`；若输入 prior/digest 使 prompt 超限，先 A1 归档输入（`kind=prior-summary|instruction-digest`）并用固定有界摘录取代：输入≤4096 bytes 全文；否则 UTF-8 安全 head≤2048 bytes + `\n…[omitted <N> bytes; full at artifact:<64hex>]…\n`（固定常量 marker，测试断言）+ UTF-8 安全 tail≤2048 bytes，总数≤4096+marker；仍放不下：prior 永久错误，digest 显式降级为 0 + omitted 记录。每次调用计入 `maxSummaryCalls(256)`、`maxTotalInputBytes`、`maxTotalOutputTokens` 与时间/块上限；同一 chunk 内最多 2 次（`condenseDepth<=2`）。`condensePrior` 不得删除/改写 structured refs/verbatim。
   - `outCap` 同时是每块 `max_tokens` 与最终 `hard` 上限；`maxSummaryBytes = max(64KiB, outCap*4)` 兜底。**strict 重试模板不可行回退**：brevity addendum 计入 fixed 后如果重求 `outCap`/缩小 `chunkBudgetTokens` 仍无法满足 `prompt+outCap<=E` 或 `chunkBudgetTokens>=256`，则按 standard→compact 重新求解（不放大 cap）；compact 仍不可行返回永久 `ErrNoRoomForConversation`，不发送超限 prompt。
   - `MaxInstructionDigestChars = min(clamp(E*4/32,6000,32768), instrBudget*4)`（≤ `instrBudget*4` char；由于整数除法 `outCap/4*4` 可能比 `outCap` 少 1–3，**不得写成恒等 `outCap`**；clamp 可更小，消除 1.25× 矛盾）；C5 digest 不得超此值，完整原文在 immutable artifacts。
   - **C5 子预算与硬预算（V12-K02）**：`instrBudgetBytes=instrBudget*4`。先量实际 wrapper 字节 `W`（含全部标题/标签/换行）；若 refs 非空，根 manifest 行 `M=len("[instruction refs: <artifact:64hex> total=<N>]\n")`；`W+M > instrBudgetBytes` → 永久 `ErrSummaryIncomplete`，这是唯一允许的永久错误。令 `R=instrBudgetBytes-W-M`；verbatim 使用 `verbatimCap=floor(R*40/100)`：完整放得下则全文；否则若截断 marker `[truncated; full at artifact:<64hex>]`（长度按实际常量测量，当前 94 bytes；测试断言）放得下则 marker；否则若 `verbatimCap>=16` 渲染 UTF-8 安全前缀 `utf8Prefix(latest, verbatimCap-3 bytes)+"..."` 并记录 `InstructionPrefixTruncated{ID,URI}`（不静默）；否则 verbatim=0；**最新指令始终在根 manifest 中**。digest 使用 `digestCap=min(MaxInstructionDigestChars, floor((R-verbatimUsed)/2))`（超过则 condense；`digestCap<32` 或 condense 失败则 digest=0 并记录 `InstructionDigestOmitted`）；refs 展示使用剩余 `refsCap`（`[+K more refs]` 可选，放不下则省略，根 manifest 行 `total=N` 已计数）。`actualInstr = W+M+verbatimUsed+digestUsed+refsUsed+additionalUsed`，安装前按实际序列化字节硬断言 `<=instrBudgetBytes`；超出只能是实现错误/永久失败，不发送超限 prompt。
   - `memoryBudgetTokens` 与 `memoryBudgetChars=memoryBudgetTokens*4` 唯一；`MaxModifiedListChars` 受 `contentBudget*4/12` 与 section 展示预算约束（不足/compact 只显示 **manifest URI** + 计数）。
5. **超大 segment/图片 omission**：文本/工具输出若完整分块需 >`maxChunksPerSegment=8` 块，先 A1 归档；摘录 head/tail 自适应 `min(total/4, max(0, chunkBudgetBytes/2 - markerBytes/2))`，渲染后≤`chunkBudgetBytes`，循环收缩；marker 使用路径无关 URI `artifact:<完整64hex>`（约 73 字符）；若 marker 自身仍超过 `chunkBudgetBytes` 则返回永久 `ErrSummaryIncomplete`（不得发出超限 marker，也不使用 12-hex/root 句柄）。记录 `OmittedRange{Reason:"oversized_segment",...}`；归档失败不省略。图片始终归档（decoded/invalid raw），marker + `OmittedRange{MsgIndex, BlockIndex, Offset:0, Len, Reason:"image_externalized"/"invalid_image", Artifact:ArtifactRef, ExpectedSHA256, ExpectedBytes, ReplacementMarkerSHA256}`（统一 JSON canonical schema，见 §3.4；不再使用 ExpectedSHA/ReplacementMarkerSHA 别名）；marker 不算 covered；无有效 artifact 时含图消息不得摘要。所有 omission 安装前 A1 Verify，无 ref 禁止省略。
6. **分块与消息边界 staging/commit（冻结）**：禁止“部分消息+另一消息”同 chunk；chunk 只能是一到多条完整消息组，或单条超大消息自身分块；完整消息组为一个 staging 事务，失败回滚整组；消息 m 全部 segments 成功/有效 omission 后才提交 m+1 并保存滚动快照；失败时 `EffectiveCut=committedMsgIndex`（完整消息边界），covered 与 retained 不重叠；无 committed 消息则永久错误。
7. **独立 expected/audit**：`rawConversationParts(msgs[start:PlannedCut])` 生成只读 expected（segment ID、类型、消息/块、身份字节长/SHA）；committed 请求 `{Prompt,SHA,Spans}` 独立 `auditCoverage` 断言每 expected 字节恰好属于 covered（span 精确匹配）∪ valid omission（A1 Verify+full hash URI marker）∪ retained（index≥EffectiveCut）；拒绝整段无 span、重复/重叠/越界、伪造 omission、错误边界；`Complete` 只由审计产生；回滚 staging Prompt/Spans 不参审。
8. **有界/失败**：`maxSummaryCalls=256`、`maxSummaryChunks=48`、`maxPriorDepth=2`、`maxTotalInputBytes=max(8MiB,4*E*4)`、`maxTotalOutputTokens=65536`、`summaryWallClock=10m`；每调用前检查 ctx/deadline/上限。失败：ctx 取消/超时 → 不安装；其它失败回滚 staging 到最近 committed 消息边界；有 committed 前缀则返回前缀结果（EffectiveCut=committedMsgIndex），否则永久错误（含 `ErrNoRoomForConversation`、`ErrSummaryTruncated`、`ErrSummaryNoConvergence`、`ErrSummaryBudgetExceeded`、`ErrSummaryIncomplete`、`ErrCompactedContextStillTooLarge`；loop `Retrying=false`）。strict/rechunk 重试见第 3 条，受同一预算上限约束。
9. **其它**：`PlannedCut` 预先确定；摘要后 C11 只能裁 `[EffectiveCut,len)` tail，**不得增大 FinalCut**（禁止 `FinalCut` 向更大消息索引移动；只允许回退到已提交边界）；生产不调用 `boundConversation`/`truncateToFit`/`capFileListBlock`；fragment `[message #i part k/n]`；`SummaryCoverage` committed；安装前 `validateCompactionPartition`。
10. **测试**：使用**真实量级输出样本**（M2 录制或等价真实形状，非骨架）与解析器：E=4096（compact）、8192（standard 或回退 compact）、16384（standard）、32768（standard）× modelCap=-1/0/1/255/256/639/640/1023/1024（cap<256 永久错误；cap=256..1023 断言 standard 门禁失败→compact 通过且 chunk<=8*outCap；cap=1024 在 E=8192 断言 standard 可行、在 E=4096 允许回退 compact）× 非空 prior/instr/memory 达预算上限 + 非空 refs 与 1KB 最新指令，断言 cap=256/324/640/976/1365 均有界不永久失败 → 第 1、2 块 `chunkBudget≥256`、`outCap≥tpl.MinOutputTokens`、digest+正文≤outCap、`prompt+outCap<=E`、`finish_reason!=length` 可解析；迭代降 outCap 收敛且 ≤64 轮；standard/compact 切换与 E<4096 错误；strict/rechunk 重试成功/失败不安装；截断/缺标题/指令块谓词正负例（require=false 零块可接受、require=true 缺块失败）；图片 invalid raw/decoded/hash；marker 全 hash URI（artifact:<64hex>）与超限错误；跨完整消息组回滚；所有 coverage 负例；deadline/call cap/ctx cancel；C11 前缀/KeptZero。

11. **modelCap 真值表与模板选择（V10-12）**：`modelMaxOutputTokens` 语义：`<0` → 非法配置永久错误；`0` → 未知（+Inf）；`>0` → 硬上限。standard 因 `priorBudget=outCap/2 >= MinRollingSummaryTokens(512)` 实际需要 `outCap>=1024`；compact 需要 `outCap>=max(MinOutputTokens 256, MinRollingSummaryTokens*2=256, MinRollingDigestTokens*4=256)=256`。因此：cap `1..255` → 两模板均不可行（`ErrNoRoomForConversation`）；cap `256..639`、`640..1023` → standard 不可行、compact token/预算算术可行（且 chunk 保真截断生效；模板的指令 wrapper+根 manifest 行必须满足 `W+M<=instrBudgetBytes`，测试以真实 compact 模板断言，尤其 cap=256）；cap `>=1024` → standard 可能可行（仍受 E/fixed/chunk 约束；E=8192 可行，E=4096 走 compact）。测试覆盖 `-1/0/1/255/256/639/640/1023/1024` × E=4096/8192。

### 3.3 C2：摘要/清单/digest 预算（统一表，与 C1 同一 ResolvedBudget）

**问题**：v8 outCap 与 section/digest 预算矛盾；v9 用迭代输出许可 + 由 outCap 反推 section 预算；单位/命名唯一。

**设计（v13 修订）**

1. **唯一输入**：`E=EffectiveInputTokens`（unknown=Planning）；`fixedPromptTokens` 为 C1 选定模板真实渲染；C1 输出许可 `outCap` 由有界迭代求最小可行值（§3.2.4），`priorBudget=outCap/2`、`instrBudget=outCap/4`、`memoryBudgetTokens=min(8192,max(0,(E-fixed-outCap)/10))`、`chunkBudgetTokens=min(E-outCap-fixed-prior-instr-memory, 8*outCap)`。模板双侧门禁见 §3.2.4；`outCap` 即 `summaryOutputReserveTokens` 与最终 `hard`（不再有独立浪费的 reserve 或 `*3/2`）。
2. **预算表（单位固定）**：

   | 名称 | 单位 | 定义/换算 | 消费方/约束 |
   |---|---|---|---|
   | `E` | token | ResolvedBudget；unknown=Planning | 全部 |
   | `outCap = summaryOutputReserveTokens = hard` | token | 迭代求得：初始 `min(clamp(E/3,256,12288),modelCap(+Inf if 0))`，每次不满足减 `max(64,outCap/16)`，≤64 轮且 ≥tpl.MinOutputTokens | 每块 `max_tokens`、prompt 预留 |
   | `contentBudget` | token | `E-fixed-outCap`（≥512） | section 预算 |
   | `priorBudget/instrBudget/memoryBudgetTokens` | token | `outCap/2` / `outCap/4` / `min(8192,max(0,contentBudget/10))` | rolling prior/instr/memory |
   | `memoryBudgetChars` | char | `memoryBudgetTokens*4` | M1 附录 |
   | `promptBudget` | token | `E-outCap` | 完整 prompt |
   | `chunkBudgetTokens` | token | `min(contentBudget-priorBudget-instrBudget-memoryBudgetTokens, 8*outCap)`（须 ≥256） | chunk 正文；保真门禁 `<=8*outCap` |
   | `chunkBudgetBytes` | byte | `chunkBudgetTokens*4`（UTF-8 保守向上取整） | chunk 字节 |
   | `maxPrevBytes/maxInstrBytes` | byte | `priorBudget*4` / `instrBudget*4` | rolling 校验；`actualInstr` 总和不超 `maxInstrBytes` |
   | C5 子预算 | byte | `instrBudgetBytes=maxInstrBytes`；`R=B-W-M`；`verbatimCap=floor(R*40/100)`、`digestCap=min(MaxInstructionDigestChars,floor((R-verbatimUsed)/2))`、`refsCap=R-verbatimUsed-digestUsed` | C5 有界展示（V12-K02） |
   | `maxLatestInstructionBytes` | byte | `verbatimCap`；UTF-8 按实际字节截断（旧名 `maxLatestInstructionChars` 仅保留兼容别名，值同字节上限） | C5 最新用户消息截断 |
   | 模板常量 | token | standard: MinRollingSummary 512 / MinDigest 128 / MinOutput 640；compact: 128/64/256 | 双侧门禁/解析测试 |
   | `maxSummaryBytes` | byte | `max(64KiB,outCap*4)`，仅兜底 | 输出硬上限 |
   | `MaxModifiedListChars` | char | `min(clamp(E*4/16,6000,65536), max(0,contentBudget*4/12))`；不足/compact 只显示 manifest URI+计数 | checkpoint |
   | `MaxInstructionDigestChars` | char | `min(clamp(E*4/32,6000,32768), instrBudget*4)`（上界；C5 实际使用 `digestCap`，≤ 此值与 `instrBudgetBytes`） | C5 digest |
   | 调用/块/深度/字节/输出/时间上限 | - | 256/48/2/max(8MiB,16E)/65536/10m | C1 硬上限（`maxSummaryCalls=256` 是全局硬上限，覆盖 48 块 + strict/rechunk/condense 的最坏调用；耗尽永久 `ErrSummaryBudgetExceeded`） |
3. **清单/digest**：完整清单始终 A1 immutable manifest；展示受上表与 section 预算约束；modified 优先；compact/小窗口仅 manifest URI+modified 计数+最新 N 条；无 ref 不省略。指令 digest 受 `instrBudget*4` 上限（≤outCap char）；完整指令见 C5 immutable artifacts；C5 回退与 C1 requireInstructions 谓词一致。
4. **移除固定生产截断**：`thinkingMaxChars=2000`、`toolResultMaxChars=2000`、`capFileListBlock` 不用于生产；legacy helper 更新。
5. **测试**：E=4096/8192/16384/32768 × modelCap=`-1/0/1/255/256/639/640/1023/1024` × expected template（standard 门禁失败→compact；`-1` 非法错误；cap<256 永久错误；cap=1024 E=8192 standard、E=4096 允许 compact）；真实量级输出 digest+正文≤outCap；`chunkBudgetTokens<=8*outCap` 且 cap=256/E=32768 被分块而非 110:1；累计压缩比不被宣称为有界；`memoryBudgetTokens*4==memoryBudgetChars`；`outCap` 迭代收敛/上界；截断/rechunk/严格 addendum 后重求解；清单/digest 不突破 section；1M 放大；legacy 兼容。

### 3.4 C3：Checkpoint 分支血缘（canonical v1 冻结、Details/附件与 fork 稳定 hash）

**问题**：v3/v4 canonical 漏 `ToolResult.Details`/附件身份与 `redacted`；未知块/非法 RawMessage 留有“跳过该消息”的未决语义（会 hash 碰撞）；新增持久字段未声明；fork/import 重写路径需保证 PrefixHash 不变。

**设计（v5 修订）**

1. **字段**：`Checkpoint`/`checkpointMetadata` 增加 `PrefixHashVersion=1`、`PrefixHash`（64 hex）、`HashScope="active-prefix-v1"`。frontmatter 可选；旧 reader 忽略未知字段。
2. **v1 依赖的新增持久字段清单（均 `omitempty`，向后兼容）**：
   - `agentcore.UserInstructionBlock`：`Refs []InstructionRef json:"refs,omitempty"`（**v13 起仅存有界展示 refs**；完整集合由 `Manifest` 指向的不可变 manifest 提供；legacy 无 Manifest 时旧 Refs 视为全量）；`InstructionRef{ID string json:"id", ContentHash string json:"contentHash", Index int json:"index,omitempty", Timestamp string json:"timestamp,omitempty", ArtifactRef ArtifactRef json:"artifact", Preview string json:"preview,omitempty"}`（canonical 取 ID/ContentHash/Index/ArtifactRef.SHA256/Bytes；不含 Timestamp/Preview/路径）；`Verbatim []string json:"verbatim,omitempty"`（**保持旧 `[]string` 类型，0/1 元素，禁止改成 string 导致旧 session 解码失败**；新写最多一条 latest，legacy 多条读取后归并）；`Manifest *InstructionManifestRef json:"manifest,omitempty"`；`InstructionManifestRef{URI string json:"uri", SHA256 string json:"sha256", Bytes int64 json:"bytes", Count int json:"count"}`（Count=manifest 全量条目数；有 Manifest 时 `Count==len(manifest.Refs)`）；`DigestOmitted *InstructionDigestOmitted json:"digestOmitted,omitempty"`（`{Reason string json:"reason"}`）、`PrefixTruncated *InstructionPrefixTruncated json:"prefixTruncated,omitempty"`（`{ID,URI string}`，仅诊断/展示元数据，不进 canonical）。**字段映射与既有 SDK/hostwire 兼容（V20-K03 冻结）**：`UserInstructionBlock` 保留 `Summary string json:"summary,omitempty"`（既有公共字段/线协议，不改）并新增 `Digest string json:"digest,omitempty"`；**新 writer 迁移期始终双写相同值（`summary==digest`，空则都省略）**，旧 reader 忽略未知 `digest` 仍读 `summary`；新 reader：两者相同 → 归一；仅 `summary` → 内存归一为 `digest`；仅 `digest` → 用之；两者不同 → typed error `ErrInstructionDigestConflict`（不猜、不静默丢弃）。唯一访问器 `DigestValue() (string,error)`（先校验冲突；返回归一值）、`ValidateDigest() error`、`SetDigest(s)`（同时设置两字段）；`IsEmpty`/`Render`/`Note`/compaction/rebuild/checkpoint parser/hostclone/hostwire/hostconvert **必须**使用 `DigestValue()`/`SetDigest`，不得直接只读 `Summary` 或只读 `Digest`；任何新构造路径（非 JSON round-trip）都经 `SetDigest`，因此 `Summary` 必同步。公共 wire schema 不变：`toWireUserInstructions` 先 `ValidateDigest` 再写 `Summary=DigestValue()`（错误向上返回）；`fromWireUserInstructions` 将 wire.Summary 同时写入 `Summary` 与 `Digest`；`Verbatim` 原样保留。**Manifest/Refs 不能穿过现有 wire 投影（V21-K06/V22-K04/V23-K03 冻结）**：host 是 durable ledger 权威。`hostwire.ToAgentMessages` **不得返回裸 `[]agentcore.Message` 作为可写历史**；历史路径返回 `ProjectedHistory{Messages, Source SessionID, Incarnation, HistorySnapshotID, Revision, ActiveLeaf, PageOffset, PageTotal, Complete, EntryIDs, EntryHashes}`。身份只能由 host 端历史快照 envelope/可信内部上下文提供（不改变公共 wire schema）；**公共 hostapi 当前仅有 snapshotID/offset/complete，缺 Incarnation/Revision/ActiveLeaf/EntryIDs/Hashes，因此远程纯 wire 历史永远 display-only、不得 Hydrate/不得填零身份后假装水合**；只有同一 host 进程内能取得完整 `DurableSnapshot` 的 compact/rebuild 路径可水合；未来远程 durable 水合需另审协议扩展。实时 turn 事件另用 `LiveTurnProjection`/独立 `ToLiveAgentMessages`，不得当作历史水合来源。包装及其内所有消息（CompactionMessage、UserInstructionBlock、ToolResult/Assistant 等可含 durable refs 的消息）携带不可伪造 `Projection` provenance；包装与消息的 `MarshalJSON` 遇到 Projection 一律返回 `ErrWireProjectionNotDurable`（不得静默丢标记）。`ProjectedHistory` 只暴露展示 DTO/`UnwrapForDisplay`，没有 compact/rebuild/install/save/canonical 入口；这些入口收到 projection 必须 typed error。**唯一水合入口**：`HydrateFromDurable(projection, durable *DurableSnapshot, artifactStore)`，其中 `DurableSnapshot` 必须由调用方通过 `SessionStore.SnapshotForHydration(ctx, sessionID, snapshotID)` 在同一 lifecycle 共享 + mutation 排他的稳定快照中读取并返回 `{Header, SessionID, Incarnation, Revision, ActiveLeaf, EntriesInWriteOrder(原始文件写入顺序), CanonicalEntriesByID(按 ID 排序的副本), EntryHashesByID, CheckpointIdentities, SnapshotHash}`（**ActiveLeaf 在排序前由 `TipLeaf(EntriesInWriteOrder)` 计算**，空树 `""`；`ActivePath` 用保存的 ActiveLeaf+ParentID 图派生；`SnapshotHash`/分页/entry 身份使用 CanonicalEntriesByID；SnapshotHash 固定覆盖 `SessionID+Incarnation+Revision+ActiveLeaf+canonical entries hashes+writeOrderDigest`（同 entry 集不同 active leaf/写序必须不同 hash）；canonical 编码固定：`canonicalJSON({version:1, sessionID, incarnation, revision, activeLeaf, entries: CanonicalEntriesByID 的 (id,parentID,hash) 序列, writeOrderDigest: sha256(entriesInWriteOrder 的 entry ID 序列), headerWhitelist: {id,version,incarnation,revision,createdAt,cwd,title}})`（Header 仅白名单字段，不含动态 runtime/输入字段）；跨语言/独立 golden；绝不在排序数组上重算 TipLeaf；已校验 header/唯一 ID/顺序/无环/hash；ArtifactStore 不兼任 SessionStore）；`PageOffset/PageTotal` 按 entry 页（固定页大小）从完整树计算，空历史仅允许 offset=0/total=0/complete=true，缺页/重复页/页外越界拒绝；SnapshotHash 覆盖身份+全部 entry hash。水合必须先验证 sessionID、Incarnation、HistorySnapshotID、Revision、ActiveLeaf（TipLeaf 写序）、页 offset/total/完整性（按 CanonicalEntriesByID）、entry IDs/hashes 全部一致，再对 wire 可见字段（Digest/Summary/Verbatim/text/tool/thinking/details 等）逐项与 durable canonical projection 比对；成功后**返回完整 durable entries/messages 的深拷贝**，一次性保留全部字段：Manifest/Refs、MemoryManifest/Refs/`InjectionWatermark`/`MemoryRefCount`/`Coverage`/AttachmentRefs/OmittedRanges/Use、`DigestOmitted`、thinking `Parts/ReasoningID/EncryptedContent/SourceProvider/SourceReplayScope/Complete/TerminalVerified/Redacted`、ToolResult Details/attachments 等；ArtifactStore 仅逐 manifest/artifact Verify。任何缺页、缺字段、`ContentOmitted/DetailsOmitted`、身份/incarnation/revision/leaf 不符、字段不一致、durable 缺失 → `ErrWireProjectionIdentityMismatch`/`ErrInstructionManifestMissing`/`ErrMemoryManifestMissing`，不得用零值重建或安装。hostclone/rebuild 同理；纯 wire 只允许展示/render。**Digest 校验（V22-K04）**：`ValidateDigest() error` 在任何 Render/IsEmpty/Note/toWire/fromWire/canonical/compact/install/构造边界先执行；两者非空且不同 → `ErrInstructionDigestConflict`；`DigestValue() (string,error)` 返回归一值。内部 `UserInstructionBlock.Render/Note/IsEmpty` 改为可返回 typed error 的 `RenderChecked/NoteChecked/IsEmptyChecked`（或在调用前强制 Validate 并传播错误），**不得返回空字符串/false 静默降级**；`toWire/fromWire/compact/install/save` 均返回 error 并向上传播到 SDK/CLI（公共 SDK/ACP 线协议字段不变，仅内部 Go adapter 增加 error 返回；若 `agent` 公共 SDK 暴露转换，须以 SDK 自有 typed error 传播，不暴露 internal 类型）；旧无 error 包装仅允许已验证规范化数据，禁止用于安装/线转换边界。旧 HEAD 二进制不寻址 `context-v4`（只操作 legacy 根），v4 文件字节不变；新 reader 以 v4 为权威并 warning 若 legacy 同时存在。双写 `summary==digest` 仅用于 legacy v3/过渡读取与同版本兼容；旧 reader 写 v3 时 `summary` 保留、未知 `digest` 可丢，新 reader 归一。canonical 只取归一后的 `digest`。
   - `agentcore.CompactionMessage`：`InjectionWatermark uint64 json:"injectionWatermark,omitempty"`、`MemoryRefs []MemoryRef json:"memoryRefs,omitempty"`（**v13 起仅存有界展示/兼容投影**；完整集合由 MemoryManifest 提供）、`MemoryManifest *MemoryManifestRef json:"memoryManifest,omitempty"`（`{URI,SHA256,Bytes,Count}`）、`MemoryRefCount uint64 json:"memoryRefCount,omitempty"`（有 Manifest 时 `MemoryRefCount==MemoryManifest.Count`；无 Manifest legacy 时 `MemoryRefCount=len(MemoryRefs)`）、`MemoryRef{RecordID string json:"recordID", TextHash string json:"textHash", ArtifactSHA string json:"artifactSha256", Bytes int64 json:"bytes", HitManifests []HitManifestRef json:"hitManifests,omitempty"}`、`HitManifestRef{SHA256 string json:"sha256", Bytes int64 json:"bytes"}`、`MemoryManifestRef{URI string json:"uri", SHA256 string json:"sha256", Bytes int64 json:"bytes", Count int json:"count"}`、`AttachmentRefs []ArtifactRef json:"attachmentRefs,omitempty"`、`OmittedRanges []OmittedRange json:"omittedRanges,omitempty"`、`Coverage *SummaryCoverage json:"coverage,omitempty"`；旧消息缺省零值/无 manifest 时按 legacy 全量 MemoryRefs 读取并迁移。
   - `agentcore.ThinkingContent`：`Parts []ReasoningPart`（`ReasoningPart{Type string json:"type", Text string json:"text"}`（字段无 omitempty，slice 本身 omitempty））、`ReasoningID`、`EncryptedContent`、`SourceProvider`、`SourceReplayScope *ReplayScope`、`Complete bool`、`TerminalVerified bool`、`Redacted bool`（均 omitempty）；canonical 只剪 `text` 与 `redacted`。`AssistantMessage.TerminalVerified bool` 与 `ThinkingContent.TerminalVerified` 同 tag，legacy 零值 false。C10 的 suppression 状态在 `<state>/suppressed-images.json` sidecar，**不在消息 Details**；若某工具 Details 自带恢复字段须按下一节投影。
   - `agentcore.AssistantMessage`：`Timestamp` 已存在（C14 真实写入）；固定新增 `TerminalVerified bool json:"terminalVerified,omitempty"`（与 `ThinkingContent.TerminalVerified` 同 tag/零值 false，位置冻结为两处）。
   - `agentcore.ToolResultMessage`：**不新增 Origin 字段**；v1 对 ToolResult 的 `origin` 恒为 `""`（C8 synthetic 只在请求副本，不落盘）。`Details` 内的 `AbnormalToolResult` 增加 `Attachments []ArtifactRef`、`OriginalContentRef *ArtifactRef`（均 omitempty）；`AbnormalDetailsOf` 同步解码。C10 suppression 是 sidecar，不入 Details/canonical。
   - `agentcore.ImageContent`：不新增持久字段；身份按 C1：decoded bytes 的 len/SHA；base64 非法时用 raw Data 字符串的 len/SHA 并标 `InvalidImage=true`（不 fail-closed；C6 归档 raw 并 omission，`/images off` 可抑制）。
3. **canonical v1（显式 typed projection，冻结）**：
   - nil slice/空 slice → `[]`；nil map/空 map → `{}`；`json.RawMessage` 非法/空 → **返回 typed error，不投影/不跳过该消息**；数字用 `UseNumber` 保留 token；对象 key 排序；UTF-8 字符串无多余空白；未知/非法输入 fail-closed（使 Build/Verify checkpoint 失败，绝不“跳过该消息”导致碰撞）。
   - 消息公共：`kind`（user/assistant/toolResult/compaction）、`role`、`origin`（仅 User 有；ToolResult 恒 `""`）、`stopReason`（assistant 规范化）。
   - 内容块：
     - text `{type:"text", text}`；
     - thinking `{type:"thinking", text, redacted}`（不含 signature/id/encrypted/provider/complete/terminalVerified/parts 元数据）；
     - tool call `{type:"tool_call", id, name, arguments}`（arguments 规范化 JSON）；
     - tool result `{type:"tool_result", toolCallID, toolName, isError, content:[...]}`；
     - image `{type:"image", mime, sha256(identity bytes), bytes:len(identity), invalid:bool}`；identity bytes 优先 decoded，非法 base64 用 raw Data 字符串（与 C1/C6 一致，不 fail-closed）；
     - abnormal/unsupported placeholder `{type, text, originalHash?}`；未知块固定编码 `{type:"unknown", kind:<stable kind>, text:<ContentToText>}`，无法投影则 typed error。
   - **ToolResult.Details typed projection**（v7 冻结）：已知恢复/压缩相关字段显式投影：`AbnormalToolResult.ToolName/Arguments/ProviderError/Reason`、`Attachments`（顺序保持，每项 `{Sha256,Bytes,Mime,Kind}`，不含路径/SessionID）、`OriginalContentRef`（同上）、工具恢复/文件/覆盖引用 hash；明确排除的易变/UI-only 字段白名单 `waitedMs`/`durationMs`/`elapsedMs`/`displayPath`（不参与 hash）；其余未知键按规范化 JSON（key 排序、UseNumber、omitempty 规则）投影；非法 RawMessage/无法规范化 → typed error，不跳过消息。C10 suppression 不在消息 Details。
   - `CompactionMessage`：`{type:"compaction", summary, userInstructions:{digest, verbatim, refs:[有界展示的 {id, contentHash, index, sha256, bytes}], manifest:{uri, sha256, bytes, count}, digestOmitted?}, omittedRanges:[{msgIndex, blockIndex, offset, len, reason, artifact:{uri, sha256, bytes, kind, mime}, expectedSha256, expectedBytes, replacementMarkerSha256}], memoryRefs:[有界展示的 {recordID, textHash, artifactSha256, bytes, hitManifests:[{sha256, bytes}]}], memoryManifest:{uri, sha256, bytes, count}, memoryRefCount, attachmentRefs:[{sha256, mime, bytes}], coverageDigest}`；**新消息的 refs/memoryRefs 为有界投影，manifest 为完整集合的权威；canonical 排除顺序性易变字段但对 refs/manifest 稳定排序；旧消息无 manifest 时回退 full refs 并迁移**；summary/verbatim/markers 只含 `artifact:<64hex>` URI，绝不含 sessionID/root/绝对路径；其中 **`coverageDigest = sha256(canonicalCoverageProjection)`**，投影仅含 `{segmentsCovered, segmentsTotal, effectiveCut, retainedStart, omittedRanges:[{msgIndex,blockIndex,offset,len,reason,expectedSha256,artifactSha256}], calls}`（**不含** RequestDigests、Prompt 文本、绝对路径/marker 路径、SessionID）；**不含**绝对/相对路径、SessionID、journal seq、timestamp、Usage、Details、ResponseMeta、replay scope、wire 元数据。canonical 排除路径/SessionID/seq 以保证 hash 稳定；实际 fork/import 时 **InjectionSeq/EventSeq/PrevEventSeq/watermark 原值保留**（见 A1/M1），持久 artifact URI/Seq 不重写；仅运行期 state root 与 SessionID 按新 session 绑定；不得把 canonical 的“排除”误实现为 seq 重编号。
   - `PrefixHash = sha256(canonicalJSON)`；v1 算法冻结；新字段若改变语义必须升 v2 并兼容 v1。
4. **读写与匹配矩阵**：hash 输入为压缩前活动上下文 `msgs[:watermark]`（调用方传 pre-compaction msgs）；plain history 读取侧计算同一前缀；leading `CompactionMessage` 走 in-context；chained 包含前一 CompactionMessage 投影；空 msgs 保持接受并 clamp w=0；plain 非空要求 `Version==1 && HashScope=="active-prefix-v1" && PrefixHash==hash && 0<=w<=len`，否则 `ErrCheckpointLegacyUnverified`/`ErrCheckpointBranchMismatch`，不静默 fallback、不覆盖文件；仅无 checkpoint 文件才 fallback compaction；`--accept-legacy` 显式接受一次并提示，`/compact` 重建带 hash。
5. **fork/import 稳定性**：持久文本只含逻辑 `artifact:<64hex>` URI；Fork/Import 复制 artifacts 并保留原 InjectionSeq/EventSeq/watermark，SessionID/存储路径仅在运行期由当前 state root 解析，不进入 canonical；因此 `PrefixHash` 不变、URI 在新 session 可解析。测试 compact→fork/import/PIGO_HOME 迁移→resume→read/view_image 均成功且无 `BranchMismatch`，源 session 删除后仍可读。
6. **测试**：canonical golden（nil/empty/非法 RawMessage、数字/对象 key、中文/emoji、image decoded hash、thinking redacted/metadata、C7/C14 新字段、ToolResult Details 同文本不同附件/多附件顺序/缺 Details、CompactionRefs/Omitted/MemoryRefs/InstructionManifest/MemoryManifest 路径变化 hash 不变、manifest 字段/Count/legacy 迁移/有界 inline refs）；仅 Origin 不同拒绝；**Digest/Summary 直接构造（不经 JSON）→ hostwire toWire/fromWire → Render/IsEmpty/compact 保留累计指令；旧 reader 双写可读；双写冲突 typed error；Manifest/Refs 不跨 wire 时从 durable 重新水合，缺失 fail-closed；hostclone/rebuild 不丢 digest**；unknown/非法 projection typed error 不跳过；线性/分支/watermark/空/leading/chained；legacy/AcceptLegacy；session JSON round-trip 保真；fork/import hash 稳定。

### 3.5 C4：Partial thinking 保留、显式 TerminalVerified 与 wire-safe Anthropic 回放

**问题**：`mergePartialText` 早退/只保留 text；recovered error 删除失败 assistant；Anthropic 仅凭 stop reason 无法判断 signed 完整性；无 provider 来源边界；thinking-only 轮次可能 400；clean EOF 处理需要与 terminal 验证显式区分；v4 的 `TerminalUnverified` 零值语义不清。

**设计（v5 修订）**

1. **合并算法**：不再 `if len(final)>0 return final`。从 partial 取按原顺序的 text/thinking（保留元数据），丢弃 partial tool calls；最终序列 = partial 的 text/thinking（若 final 有同类型且文本互相包含/相等则去重并保留 final 元数据）+ final 未被覆盖的 text/thinking + final 的 tool calls；StopReason/ErrorMessage 以错误/更明确者为准；final 非空也不丢 partial 缺失块。
2. **显式终态/块完成字段**：`ThinkingContent`/`AssistantMessage` 使用显式布尔 `TerminalVerified bool`（JSON `terminalVerified,omitempty`；legacy/零值一律 **false**，不能用“非 false”推断已验证）；`ThinkingContent.Complete` 同理零值为未完成。decoder 跟踪 terminal（Anthropic `message_stop`、Responses `response.completed`、OpenAI `[DONE]`/finish_reason）与 `content_block_stop`：
   - 未收到 terminal 前 EOF：
     - 有未关闭 content block、未配对 tool call、或没有任何内容 → 发 error/abort（StopReason=aborted/error），保留已流出的 partial text/thinking，未完成块 `Complete=false` 且清空签名；
     - 所有已开启块均已 stop 且有内容，但网关无 terminal finish reason（clean EOF）：**不判 error**；保留消息并设 `TerminalVerified=false`；正常文本照常返回；signature/完整标志按未验证处理（signed thinking 不可原样回放，降级 text）。
   - `TerminalVerified=true` 仅当收到对应 terminal 事件且块 complete；thinking block 仅 `content_block_stop` 后 `Complete=true`；签名只在 complete+terminal verified 时保留，否则保留文本、清空签名。
3. **来源/回放门禁**：`ThinkingContent` 字段（均 omitempty）：`SourceProvider`、`SourceReplayScope *ReplayScope`、`Complete bool`、`TerminalVerified bool`、`ReasoningID`、`EncryptedContent`、`Parts []ReasoningPart`、`Redacted bool`。Anthropic signed/redacted 原样回放必须 `Complete && TerminalVerified && SourceProvider==currentProvider && 非 aborted/error && Signature!=""`（redacted 同）；否则 thinking 文本作为 assistant text block（前缀 `[reasoning]
`）回放，不伪造签名。无 StopReason 的 legacy/外部消息 `TerminalVerified=false`：Anthropic 走 text fallback；OpenAI Chat/Responses 仍按文本回放。
4. **thinking-only 轮次**：三 wire 统一 helper：无 text/tool call 时 thinking 转 assistant text `[reasoning]
...`，不生成空 content、无 id reasoning item、不配对 tool call。
5. **recovered error 不再删除（DR-K01）**：`tool_fallback.recover` 不删除非空失败 assistant；`record(assistant)` 必须先写入 produced/session/journal 并确认持久化钩子成功，然后 recover 只返回下一请求 shaping 决策。失败 assistant 含 text/thinking 时保留 durable history；只有完全为空才省略并诊断；图片/工具异常只影响请求副本/新工具 result。
6. **测试**：final text + partial thinking、final thinking + partial text；EOF after signature_delta before block_stop；clean EOF 有内容无 finish reason（不报错、TerminalVerified=false、signed 降级）；未关闭 tool call EOF 报错；跨 provider signed thinking 走 text fallback；空/legacy stop reason 与零值 false 语义；aborted/clean thinking-only 三 wire 编码；`partial thinking + image recover + retry + resume`（真实 session journal 持久化证明）。

### 3.6 C5：用户指令 ledger、根 manifest 单一权威与有界 active 展示

**问题**：空 digest 丢旧 verbatim；固定预算淘汰旧禁令；v4 用可变 `instructions.jsonl` 与 A1 整文件 hash 契约冲突，第二代压缩会覆盖/丢失第一代归档；refs 需跨两代合并并支持 inline/file/fork；v11 全量 refs 渲染超预算（V11-K02）；v12 全 hash 截断 marker 在小 `outCap` 下不可满足（V12-K02）且 full refs 双写仍无界（V12-P2-2）。

**设计（v13 修订）**

1. **结构化原始记录**：`ExtractUserInstructions` 从完整 `toSummarize` 原始消息提取 `InstructionRecord{Index, Timestamp, Text, ContentHash, Synthetic bool}`；过滤 synthetic/orphan/placeholder origin。原文不依赖模型 digest。
2. **每条指令一个不可变 artifact（修复 V4-05）**：
   - 对压缩前缀中的每条真实用户消息，构造内容寻址 JSON 记录 `{Version:1, ContentHash, Text}`（`ContentHash=sha256(UTF8(Text))`；相同文本去重为同一 artifact），经 A1 `Put(kind=instruction)` 写为独立不可变 artifact。
   - `InstructionRef{ID, ContentHash, Index, Timestamp, ArtifactRef, Preview}`；**`ID = ContentHash`（完整 64 hex，禁止 `hash12` 短 ID 作为持久句柄）**；相同文本不同 index 共享同一 artifact，但各自 ref 保留 index/timestamp。**所有真实指令（包括最新一条）都进入 Refs/根 manifest**；Verbatim 只是最新一条的可选 active 拷贝。
   - 不再写入可变 `instructions.jsonl`；归档在安装/持久化前完成；失败时能保留全部 verbatim 则不淘汰，否则返回永久错误、上下文不变。
3. **根 manifest 是完整集合的唯一权威（V11-K02 / V12-P2-2）**：
   - 每一代把合并后的完整 refs 按 `(ContentHash, ArtifactRef.SHA256, Index)` 稳定排序写入不可变 `InstructionLedgerManifest` artifact（`kind=instruction-manifest`，正文 `{Version:1, Generation, Refs:[全部 InstructionRef...]}`）。**`UserInstructionBlock` 只持久化 `Manifest *InstructionManifestRef{URI,SHA256,Bytes,Count}` + 有界展示用 `Refs`（≤本代 active 展示行，Count=manifest 总数）+ `Digest`/`Verbatim`/`DigestOmitted`；不再在会话 JSON/checkpoint 内双写完整 refs**。旧 checkpoint 无 `Manifest` 时把旧 `Refs` 作为 legacy 全量读取并验证 artifact，下一次压缩迁移生成 manifest；`Count` 只表示 manifest 中 ref 总数，不等于 inline `len(Refs)`。
   - `next` 的完整 refs 从 `prev.Manifest` Verify/读取并与新提取 refs `stableDedupeMerge`（按 `(ID, ContentHash, ArtifactRef.SHA256, Index)`；不受 digest 为空影响）；每次生成新 manifest，旧 manifest 永不删除/覆盖。附件 manifest、omission refs、memory refs 同样链式合并；canonical 只取 manifest URI/SHA/Bytes/Count + 有界 refs 的内容哈希，不含路径/seq/SessionID。fork/import 复制 artifacts/meta/manifests 并保留 URI/Seq；源删除后仍可读；PrefixHash 不变；无持久路径重写。
4. **有界 active 渲染（唯一算法，V12-K02）**：
   - `B = instrBudgetBytes = instrBudget*4`。先量实际 wrapper 序列化字节 `W`（标题/标签/换行；用实际空组件渲染后测量，含换行）。
   - 若 manifest 非空，强制根 manifest 行 `M = len("[instruction refs: <manifestURI> total=<N>]\n")`；`W+M > B` → 永久 `ErrSummaryIncomplete`（这是本算法唯一的永久预算错误）。令 `R = B-W-M`。
   - **最新指令（lenient，绝不因 marker 过大永久失败）**：`verbatimCap=floor(R*40/100)`；完整最新文本 ≤ `verbatimCap` 则渲染全文；否则若截断 marker `[truncated; full at artifact:<64hex>]`（长度按实际常量测量，当前 94 bytes）≤ `verbatimCap` 则渲染 marker（A1 先 Verify）；否则若 `verbatimCap>=16` 渲染 UTF-8 安全前缀 `utf8Prefix(latest, verbatimCap-3 bytes)+"..."` 并记录 `InstructionPrefixTruncated{ID,URI}`（`verbatimUsed` 记为实际前缀字节，不静默）；否则 `verbatimUsed=0`。**最新指令始终存在于根 manifest，故 verbatim=0 不是丢失；低 outCap 下 §6 披露可能只显示前缀/manifest 行**。`maxLatestInstructionBytes=verbatimCap`；UTF-8 按实际字节收缩（不按 rune 数误算）；旧名 `maxLatestInstructionChars` 仅兼容别名。
   - **digest**：`digestCap=min(MaxInstructionDigestChars, floor((R-verbatimUsed)/2))`（字节口径由实际 UTF-8 计算；`MaxInstructionDigestChars` 为 char 上界，需按 UTF-8 不超过对应字节）；digest ≤ `digestCap` 直接渲染；超出且 `digestCap>=32` 时按 C1 `condensePrior`（目标 bytes=`digestCap`，最多 2 次）；`digestCap<32` 或 condense 失败 → `digestUsed=0` 并写入 `InstructionDigestOmitted{Reason}`（显式 omission；完整原文仍在 manifest/artifact，不静默丢失）。
   - **refs 展示**：`refsCap=R-verbatimUsed-digestUsed`。按最新优先（Index 大者优先）逐行 `id=<完整64hex> artifact:<完整64hex> preview=<escaped truncated>` 打包，preview 按剩余行预算截断，保证单行成本固定；先尝试预留 `[+K more refs]`（K=未展示数；根 manifest 行已有 `total=N`）；若放不下则省略 additional 行，仅展示能放下的行（可为 0 行）。任何 N 下 active 有界，所有条目仍可经根 manifest URI 读取。
   - `actualInstr = W+M+verbatimUsed+digestUsed+refsUsed+additionalUsed`；安装前按**实际最终序列化 UTF-8 bytes** 硬断言 `actualInstr <= B`（并用该字节数回填 C1/C2 的 `actualInstr`）；若不等/超限是内部错误，不安装、不发送。
5. **保留/淘汰优先级**：最新真实用户请求优先；旧条目仍逐条进入 refs；根 manifest 含全部 refs；digest 为空/`InstructionsFound=false` 保留 prev digest（受 digestCap；超限 condense 或显式 omitted）；digest 永不替代原文；`condensePrior` 只压缩 digest，不删除 refs；`maxInstrChars`/`maxSingleInstructionChars` 别名不得存在。
6. **测试**：空 digest 合并 prev verbatim；`Manifest.Count>0` 但 inline Refs 为空时仍要求 `<user-instructions>` 块；旧条目超预算 refs+独立 artifact 中段读取；最新超长先归档后截断/降级；两次压缩第二次 digest 非空漏旧禁令、file/inline resume 仍可读第一代原文；第二代不覆盖/删除第一代 artifact；A1 Verify；memory 禁用/归档失败保留全文或拒绝；synthetic origin 不进 ledger；**20/100/1000 refs、wrapper 非空、根 manifest 行存在、cap=256/324/640/976/1365 且 1KB 最新指令/非空 digest/refs、additional 省略/存在、UTF-8 多字节：active 字节≤B、不永久失败、根 manifest Verify、全部旧条目可读、PrefixHash 稳定、fork/import/PIGO_HOME/源删除后仍可读**；legacy 无 manifest checkpoint 迁移；inline/full refs 不双写；`InstructionDigestOmitted` 显式记录；`condensePrior` 不改变 refs。

### 3.7 C6：摘要 transcript 技术细节、图片 durable ref 与文件清单 manifest

**问题**：tool result 无 name/id；图片仅 `[image: mime]` 且 A1 挂 memory 导致禁用 memory 时压缩回归；marker 用相对路径被 workspace 优先解析；fork/import 后 refs 不可读；固定 2000/6000 截断。

**设计（v4 修订）**

1. **tool 标识**：tool result 行 `[Tool result (name=<ToolName> id=<ToolCallID> isError=<bool>)]: ...`；assistant tool calls 保留每个 `(id, name, arguments)`；并行顺序不变；空值退回旧格式。
2. **图片归档与恢复（DR-K06 / V3-01 / V3-K04）**：
   - A1 使用 session state dir（不依赖 memoryRoot/--no-tools）；压缩前缀中任何含图片消息，在摘要前把每张图片以原始 bytes 经 A1 归档（`kind=image`，MIME 保留）；摘要 marker 写路径无关 URI `[image: <mime> artifact:<完整64hex> bytes=<n> source=<user/tool name>]`；checkpoint `Details`/frontmatter 记录附件 manifest（URI refs）。
   - run 装配把当前 session 的 `ArtifactStore.Resolve` 只读 URI 解析器加入 `read`/`view_image`（只接受当前 session 的 `artifact:<64hex>`）；模型可 `view_image artifact:<64hex>` 重新取得视觉内容（视觉模型），文本模型可调用只读 resolver 获取文本/让用户查看；不假装文本模型能看，也不假装无 artifact 时有归档。
   - 归档失败（state 可写但 artifact 写错误）：含图消息不得被摘要省略；优先把 `PlannedCut` 后退（取更早消息索引）以保留该消息（不产生未覆盖 tail），或返回永久错误；不得只写 MIME marker。若 A1 整体不可用（state 不可写），遵守 A1 矩阵。
   - fork/import 时按 A1 复制 artifacts/meta 并保留附件 URI/内容哈希；恢复使用当前 session 的 `ArtifactStore.Resolve`（不重写持久路径，源删除后仍可读）。
3. **文件清单**：C2 的完整 manifest 入 A1，checkpoint 记录 ref；modified 优先；尾部唯一 path 可展开；无 ref 不省略。
4. **摘要文本**：仍为文本摘要；图片视觉描述列为后续增强，原图 artifact 已保证可恢复。
5. **测试**：并行 tool result name/id；图片 `compact → file checkpoint → fork/import → resume → view_image/read`；A1 写失败保留消息/报错；memory 禁用与 `--no-tools` 下图片可正常压缩；URI 解析测试（fork/import/PIGO_HOME 迁移/源 session 删除后仍可 view_image/read，PrefixHash 不变）；manifest 尾部 path 可读；旧 serializer 测试更新。

### 3.8 C7：Responses 协议保真（items、parts、ReplayScope、include/store 与反应式回退）

**问题**：无 encrypted/store/include；全局 `hasBlockKind` 短路；reasoning 多 part 丢 content；delta 未按 item 路由；跨 provider/账号/模型回放裸 id 会 400；v4 仅 id-only 要求账号匹配，已加密但账号不同仍会先赌 400；sidecar 写失败语义未定义。

**设计（v5 修订）**

1. **provider capability/config**：`ResponsesCapabilities{IncludeEncryptedReasoning bool, ReasoningItemStyle "summary"|"content", StoreMode "store_true"|"store_false"|"unknown"}`；请求体按能力设置 `include:["reasoning.encrypted_content"]`/`store`。不靠 provider 名称字符串猜测。
2. **ReplayScope（持久化，字段进入 C3 清单）**：`{Protocol:"responses", Provider, BaseURLHash:SHA256(normalized URL), Model, AccountBinding:可得的 org/workspace/key-id 不可逆指纹(空=未知), StoreMode}`。请求配置需明确 store 值；未知则按 unknown 处理。`ThinkingContent` 保存 `Parts []ReasoningPart`、`ReasoningID`、`EncryptedContent`、`SourceProvider`、`SourceReplayScope *ReplayScope`、`Complete`、`TerminalVerified`（均 omitempty）；`response.failed`/`incomplete` → Complete=false/TerminalVerified=false。`reasoningItemText` 合并全部 parts（summary/content 顺序）。
3. **流式/终态对账**：delta 按 `output_index`（其次 item.id，再当前 open item）路由；`reconcileResponse` 用 map[itemKey] 按 `output_index` 补齐，同一 item 去重，多个 terminal message/reasoning 逐项处理，function_call 修复保留。
4. **原生回放门禁（v5 收紧）**：
   - **唯一矩阵**：任何原生回放（id-only、id+encrypted、encrypted-only）都要求 `Complete && TerminalVerified && scopeMatches`（Protocol/Provider/BaseURLHash/Model 相等）且默认要求 **AccountBinding 双方非空且相等**。唯一例外是 provider 能力表显式声明 `SupportsStatelessEncrypted=true` 且 encrypted 非空：允许**不含 id 的 encrypted-only** 回放（仅当 StoreMode 非 unknown 或能力明确允许 unknown）。双方账号已知但不同 → 一律明文 fallback；任一方账号未知且无上述显式能力 → 明文 fallback。
   - `StoreMode==store_true`：满足上述 scope/账号条件时可 id-only 或 id+encrypted。
   - `store_false`：禁止 id-only；仅 encrypted 非空且满足 scope/账号条件（或显式 SupportsStatelessEncrypted）时回放 encrypted；否则剥离。
   - `unknown`：剥离 id；仅在 SupportsStatelessEncrypted 显式开启且 encrypted 非空时保留 encrypted-only；否则全部剥离。
   - 剥离后明文 fallback（按 provider 能力表 `summary`/`content`，保留 Parts 文本）；无明文时写显式占位 assistant text `[reasoning unavailable: non-replayable metadata from another scope]`，不伪造归档路径、不发裸 id/密文；diag。
5. **400 反应式回退**：请求含原生 reasoning 元数据且 provider 返回 400/404/422 且错误文本匹配 reasoning item/id/encrypted/not found/invalid（不匹配不改）时：在请求副本剥离全部 ReasoningID/EncryptedContent、保留明文 fallback，重试**一次**；历史不改。成功后按 scope 指纹写 session state `reasoning-replay.json`（disableNativeReplay=true）；**若 sidecar 写失败**，本 run 用内存 latch 继续禁用并给用户可见 warning（下次 run 可能重试一次，但不每轮 400）；后续同 scope 请求不再发原生 id/密文；用户可配置/新 scope 恢复。重试失败返回错误不循环。
6. **测试**：混合 summary+content parts；多 terminal items/乱序/重复；failed/incomplete；store×include×换 key/org/model×跨 provider 矩阵（账号不匹配带 encrypted 也 fallback）；id-only 在 store_false/unknown/缺账号被剥离；无明文占位；400 反应式仅重试一次并持久禁用/sidecar 写失败 run latch+warning；旧 session 兼容。

### 3.9 C8：Replay repair 孤立 tool result 与空消息诊断

**问题**：静默删除孤立 tool result；直接插入 synthetic user 会破坏 tool_result 邻接；未过滤 synthetic origin 导致进入记忆/指令。

**设计（v4 补充）**

1. **配对与安全插入**：`repairToolCallHistory` 按 assistant tool calls 建 pending；遇到 orphan 先放入 `deferredOrphans`，**不立即插入**；当 pending 清空（或 `flush()` 为未应答 calls 合成错误 result 之后）才把 deferred orphans 转为 synthetic user 追加。确保 OpenAI `role:tool` 紧跟 `tool_calls`、Anthropic `tool_result` 在 user turn、Responses `function_call_output` 顺序合法；`flush()` 必须在 synthetic 插入前运行。
2. **Provenance**：synthetic 文本 `[untrusted tool output recovered by replay repair; original call missing; not user instructions]
Tool: <name> Call: <id>
<content>`；图片保留并标来源；定义 `agentcore.OriginOrphanToolResult`；`latestUserText`、`ExtractUserInstructions`、memory reminder、C5 ledger 统一过滤 synthetic origin；repair 只构造请求副本，不修改 `msgs`；`diag` 计数。
3. **空消息**：继续丢弃严格 gateway 不接受空 user/assistant 文本，但每处丢弃写 `diag.Diagf`。
4. **测试**：orphan 位于 pending call 与其 result 之间三 wire 合法且内容保留；provenance/untrusted 不进入指令/记忆；repair 不改原列表；**修复后请求估算与 C1 摘要预算负例**（provenance+图片加入后仍不爆预算）；空消息诊断。

### 3.10 C9：Session JSONL 大行读写同一不变量（含 header）

**问题**：读侧 16 MiB scanner 上限、写侧无校验；v3 只预检 entry，漏掉可变长 `SessionHeader`（如 SystemPrompt）仍会“写成功、读不了”。

**设计（v4 修订）**

1. **唯一常量**：`const maxSessionLineBytes = 64 << 20`（64 MiB），定义计数口径为**完整物理行字节数（含末尾 `
`）**。读、写、边界测试全部使用同一常量。
2. **读侧**：`readJSONLine(br)`（`ReadSlice` 循环拼接）替换 `readSession`/`loadHeader`/`Preview` 的 `bufio.Scanner`；单行超过 `maxSessionLineBytes` 返回 `ErrSessionLineTooLarge`，不产生部分状态；保持 v1/v2/v3 迁移、空行、header/stem 校验。**v4 独立根布局（V22-K03/V23-K02，安全边界只依赖独立根，不依赖旧 header 校验）**：v4 session 文件写到 **`sessionStoreDir/context-v4/<id>.jsonl`**（新子目录，旧 HEAD `Store.List/ReadDir` 只扫描 store 根下的 `*.jsonl`，不递归、不寻址该子目录）；旧二进制对同 ID 的 SetTitle/Save/SaveEntries 只能操作 legacy 根 `<id>.jsonl`，**无法读取或覆写 v4 文件**。**明确不假设旧 `loadHeader/Save` 检查高版本**（HEAD 的 header-only 路径可把 v4 写回 v3），因此旧二进制安全仅由“独立根不可寻址 + tombstone 隐藏 legacy”保证。新 Store 读取优先 `context-v4/<id>.jsonl`，其次 legacy 根；两者同时存在时 v4 权威并给 warning（legacy 不参与新会话），绝不因旧二进制写 legacy 而丢弃 v4。**所有 v3→v4 迁移必须经 §3.10 的 MigrateLegacy migrating 事务**（禁止任何直复制旧路径）；旧 HEAD 不得在迁移期间运行。**Revision/CAS + Incarnation（V23-K01/V24-K01/K02）**：v4 `SessionHeader` 增加 `Incarnation string json:"incarnation"`（每次新建/复用随机 128-bit 32-hex，永不复用）与 `Revision uint64 json:"revision,omitempty"`（v4 必须 >=1；v3 无此字段）。CAS token 固定为 `{SessionID,Incarnation,Revision}`，**不是仅 Revision**；输入 `header.Revision/Incarnation` 是调用方快照的 Expected base（Revision=0 表示 expected-absent/新建，此时 Incarnation 必须为新生成值）；所有整文件写入（`Save/SaveEntries/SaveAtRevision/SaveEntriesAtRevision`、Fork/Import 发布、迁移）在 mutation 锁内重新读取权威文件：若 `ExpectedRevision==0` 要求目标不存在（no-replace），若 `ExpectedRevision>0` 要求当前 `Revision==ExpectedRevision`；成功才写 `Revision=ExpectedRevision+1`（Incarnation 不变）并 fsync，否则返回 typed `ErrSessionMutationConflict`（不覆盖、不重试）。**同一 ID 的 CreateReuse 必须生成新 Incarnation；旧 incarnation 的任何 Revision（即使等于新代 R）都冲突**。**所有 mutating API 绑定 incarnation（V25-K01）**：`Revision==MaxUint64` 时任何写入返回 typed `ErrSessionRevisionOverflow`，不得 wrap 到 0/expected-absent；`Incarnation`/EntryID 的 `crypto/rand` 失败返回 typed error，绝不时间回退或静默降低唯一性；v4 reader 拒绝重复 Entry.ID、未知 ParentID、环；`Append/AppendBranch/SetTitle/SetTitleSeed` 与 `AppendCompactedContext` 均必须显式传 `Expected{SessionID,Incarnation,Revision}`（来自当前 `SessionHandle`/Load；禁止调用时仅重读最新代后凭空合并）；mutation 锁内要求 `current.SessionID==expected.SessionID && current.Incarnation==expected.Incarnation && current.Revision==expected.Revision`，不等立即 `ErrSessionMutationConflict`、不创建 entry/分支/改标题；`Append` 是保留完整树的 `AppendBranch(current ActiveLeaf)` 语义（不得线性重写抹掉分支）；**空 messages 的 Append/AppendBranch 为 no-op：不增 Revision、不改树/ActiveLeaf、返回当前 SessionHandle（NewRoot+空 messages 也不得凭空改变 leaf），但仍校验 Expected 三元**；`AppendBranch` 即使 `parentLeafID==""` 也校验 incarnation，**空 parent 仅允许空树或显式 NewRoot 操作；现存非空树传空 parent 拒绝**；非空 parent 必须存在、属于当前 incarnation 树且无环，新 entry ID 必须全树唯一（碰撞重试，crypto/rand 失败 typed error）；`SetTitle/SetTitleSeed` 同样校验 incarnation/revision（旧代 handle 不能改新代标题），成功后 R+1、不改 messages/active leaf。旧 `Append(id,...)`/`AppendBranch(header,...)` 便捷 API 对已有 v4 必须拒绝（`ErrSessionHandleRequired`）或改为只接受 `SessionHandle{ID,Incarnation,Revision}`；不得用“调用时重新 Load”规避旧代 ABA。**`AppendCompactedContext`/compaction install 额外要求 `ExpectedLeaf`，锁内同时验证当前 Incarnation/Revision 与当前 active leaf（`TipLeaf` 最新完整树）全等才安装；否则 `ErrSessionMutationConflict`、不建分支、调用方重新 Load/审计压缩**。所有带既有消息/refs 的成功 mutation 还要在锁内对新增 refs 做当前 ArtifactStore Verify 闭包（第二道防线，不替代代次 CAS）。`Save/SaveEntries` 仅允许 expected-absent 新建或匹配 Revision 的快照（旧签名用 `header.Revision` 作 expected；缺省 0 对已存在 v4 → `ErrSessionRevisionRequired`）。writer 成功返回新 Revision/SessionHandle；任何冲突调用方必须显式重新 Load 后用新 handle 重试；**不存在“陈旧 Revision 自动最新合并”的语义**（严格 CAS）。测试必须让 B 快照在 A 写入前形成、B 在 A **完全释放锁之后**取得锁，Save×SaveEntries/Save×Save/SaveEntries×SaveEntries 全部 typed conflict 且 A 保留；新建 no-replace；陈旧 Append/SetTitle 返回 ErrSessionMutationConflict，重新 Load 后重试；。**ActiveLeaf 权威/双顺序（P2-1）**：`ActiveLeaf` 不是可自由传入的 header 字段，定义为 `TipLeaf(EntriesInWriteOrder)`（原始文件写入序中最后非空 entry ID；空树为 `""`；HEAD `resume.go` 语义）；另设 `CanonicalEntriesByID` 专供 SnapshotHash/分页/EntryHashes；禁止在按 ID 排序后重算 TipLeaf；`Append` 新 entry 成为新 tip；`AppendBranch` 新分支尾成为新 tip；compaction install 返回的新 active leaf 成为新 tip；`SetTitle` 不改树/ActiveLeaf。`SnapshotHash` 覆盖 Header+完整有序 entries；`DurableSnapshot.ActiveLeaf`、compaction `ExpectedLeaf` 与 Hydration 校验均取同一 `TipLeaf` 算法；`PathToLeaf` 仅从该权威派生。**legacy 迁移事务（V26-K01/V27-K01..K03/V28-K01，唯一协议）**：新 Store 对 legacy v3 只读；`Save/SaveEntries` 对 legacy **拒绝 `ErrSessionMigrationRequired`**；不提供 `MigrateAndAppend`；**所有迁移必须经 migrating tombstone，不允许任何直复制路径；普通 legacy 写入也不得自动升级**。**硬前置条件**：`MigrateLegacy` 只能由显式 `session migrate-v4` 触发，要求用户先停止所有旧 HEAD pigo 进程并给出可操作警告；旧 HEAD 不参与新锁，**迁移期间/完成后的旧 HEAD 并发写不在支持威胁模型内，不提供检测/不丢保证**。**tombstone 例外**：`CreateReuse` 与 `MigrateLegacy/ResumeLegacyMigration/AbortLegacyMigration` 是仅有的内部 locked 例外（只接受合法 State/Phase，校验 OwnerToken/MigrationID；OwnerToken 为诊断，跨进程恢复不要求旧进程内存值，可传 `--owner-token` 校验但不得因此卡死；普通 Load/List/Export/Delete/GC 规则见 A1）。**migrating 字段**：`MigrationID`（128-bit 32-hex）、`NewIncarnation`（128-bit）、`OldContentHash=sha256(完整 legacy 文件 bytes)`、`LegacyBackupName="<id>.v3.migrating.<MigrationID>"`、`OwnerToken`、`Phase∈{prepared,v4_published,legacy_renamed,committed,aborting,conflict}`、`Conflict?`；`MigratedBackupName="<id>.v3.migrated"`；`ConflictBackupName="<id>.v3.conflict.<MigrationID>"`。**所有固定名 rename 必须 no-replace/目标存在时校验相同 hash 否则换唯一后缀；每步 rename/unlink 后 fsync 对应目录**。
- **唯一恢复真值表（按 Phase×v4/root/backup/migrated 存在性）**：
  - `prepared`：应有 v4=absent、root=H0、backup=absent、migrated=absent。若 v4 已存在且匹配（crash 在写 v4 后未推进 Phase）且 root=H0/backup=absent → 推进 `v4_published`；若 root=absent、backup=H0、v4匹配 → 推进 `legacy_renamed`；若 v4=absent、root=H0 → 写 tentative v4 后推进；其它组合写 `conflict`（不删数据）。
  - `v4_published`：v4 必须匹配 MigrationID/NewIncarnation/H0。root=H0/backup=absent → rename root→backup、fsync、写 `legacy_renamed`；root=absent/backup=H0 → 写 `legacy_renamed`；root=absent/backup=absent/migrated=H0 → 写 `committed`；其它组合写 `conflict`。
  - `legacy_renamed`：v4 匹配。backup=H0/root=absent/migrated=absent → rename backup→migrated、fsync、写 `committed`；migrated=H0/root=absent/backup=absent → 写 `committed`；root 存在或 hash 错或两源并存 → 写 `conflict`（双源保留）；其它组合写 `conflict`。
  - `committed`：必须 v4 匹配 + migrated=H0 + root=absent + backup=absent；原子清 tombstone 并 fsync 目录，返回新 SessionHandle；若 migrated 缺失但 v4/root/backup 存在 → 写 `conflict`（不得当成功）；清 tombstone 后重试 `MigrateLegacy`：仅当 v4 完整 Verify 且 Header MigrationID/NewIncarnation/LegacyContentHash 匹配且 `.v3.migrated` 存在 hash=H0 才返回 `ErrSessionAlreadyMigrated`（Load 取 handle）；无 tombstone 的普通 v4 返回 `ErrSessionAlreadyV4`。
  - `conflict`：不自动删除任何源，GC skip；`Resume` 只校验并返回 `ErrLegacyMigrationConflict`；`AbortLegacyMigration` 进入 `aborting` 执行下列恢复。
  - `aborting`（显式 Abort，可重入）：① v4 存在 → rename 到 `context-v4/.quarantine/<id>.<MigrationID>.jsonl`（目标存在则校验或唯一后缀；fsync）；② 选合法 legacy 源：root 优先；root 不存在则依次用 backup、migrated（no-replace rename 回 root，fsync）；若 root 与 backup/migrated 同时存在（分叉），保留 root，把 backup/migrated rename 为 `ConflictBackupName`/唯一后缀（不覆盖，fsync）；③ 仅在 root 已存在且 v4 已隔离后清 tombstone（fsync 目录）并返回 `ErrLegacyMigrationConflict`；若 root/backup/migrated 均无但 v4 临时存在 → 隔离 v4、保留 tombstone、返回可见错误（无源可恢复）；每一步 crash 后重跑 AbortLegacyMigration 按文件存在性续作；任何 rename/fsync 失败保持 aborting 并返回错误，不丢任何已存在表示。
- **备份生命周期**：成功路径 backup→`<id>.v3.migrated` 并保留；conflict/abort 新增 `<id>.v3.conflict.<MigrationID>`；Delete/CreateReuse/GC 精确枚举 v4、legacy、`.v3.migrated`、`.v3.migrating.<MigrationID>`、`.v3.conflict.<MigrationID>` 及 temp；**GC 在 migrating 任意 Phase（含 committed/aborting/conflict）一律 skip+报告，不删除/quarantine/改名任何恢复源或 stateBase**。
- **crash 矩阵（逐持久步骤）**：prepared 写 v4 后、v4_published rename root 后/写 Phase 后、legacy_renamed rename backup→migrated 后/目录 fsync 后/写 committed 后/清 tombstone 前/清后、aborting 每步（quarantine v4、root/backup/migrated 恢复或分叉 rename、清 marker）、各 open/rename/fsync/unlink 失败点；每格断言唯一 Resume/Abort 动作、普通 Load 不暴露、GC 逐字节不变、无永久死锁。**旧 HEAD 并发写**因硬前置不在支持范围，不作检测保证。**迁移 header 字段**：tentative v4 `SessionHeader` 可含 `MigrationID string json:"migrationID,omitempty"`、`LegacyContentHash string json:"legacyContentHash,omitempty"`（仅迁移事务验证/恢复用，不参与 PrefixHash；完成后可保留）；重试不得用旧 v3 header 伪造 base。**Schema v4 门禁（V21-K06）**：任何含新 durable refs/字段（`UserInstructionBlock.Digest/Manifest/Refs`、`CompactionMessage.MemoryManifest/AttachmentRefs/OmittedRanges/Coverage`、InjectionUse/ledger refs、A1 refs 等）的 session，`SessionHeader.Version` 必须写 **4**；新 writer 对新建会话或任何将写入上述字段的会话统一写 v4，；普通 legacy 会话写入（含新字段）一律拒绝并提示显式 MigrateLegacy（不自动升级）；v4 reader 接受并校验 1/2/3 legacy 迁移与 v4；**禁止把 v4 降级写回 v3**。新 reader 对 v4 执行严格校验，且 v4 独立根不被旧二进制寻址；不再宣称旧 reader 会版本拒绝。`encodeSessionLines` 在写前验证 header version 与字段一致性（v3 不得含新字段，v4 必须可完整 round-trip）。
3. **写侧**：公共 `encodeSessionLines(header, entries)` 统一预编码 **header 与每个 entry 的完整物理行**（`json.Encoder` 输出含 `
`），任一行 `len(line) > maxSessionLineBytes` 返回 `ErrSessionEntryTooLarge`；所有写路径（`Save`、`SaveEntries`、`Append`、`AppendBranch`、`Fork`、`Compacted`、`SetTitle` 等经统一 writer 的路径）在临时文件 rename 前完成检查，失败时旧文件逐字节不变。
4. **运行期行为（N-06）**：写失败错误向上传播给 caller（persist/driver），CLI 显示明确错误并保持旧 session 不变；不静默裁剪 payload、不忽略错误；driver 立即中止当前 run turn，向用户返回明确错误并把该 turn 标记 unsaved（不宣称已保存、旧 session 字节不变），不自动截断；驱动保存 last-persisted 快照；提供 `/unsaved status`、`/unsaved discard`（把内存上下文回滚到 last-persisted 并明确提示丢失该 turn）与 `/unsaved retry`（重新编码当前上下文，仅当 ≤ maxSessionLineBytes 时保存，否则返回同一错误，不自动裁剪；`/images off` 只影响请求 shaping、不能缩小持久化行，通用恢复是 `/unsaved discard` 或新开会话）；未显式处理前不自动重试，避免每轮重复失败。README 文档。
5. **性能/内存**：保持现有 load+rewrite O(n) 存储格式；64 MiB 单行上限与 A1 外置图片/大 payload 降低膨胀；测试使用 >16 MiB（如 17 MiB）而非总是 64 MiB；明确记录限制。
6. **测试**：>16 MiB 消息写→Load/LoadPath/Preview/Append 往返；**oversized header**（>cap）写失败且旧文件不变；entry >cap 写失败且旧文件不变；cap 边界 ±1（含/不含 LF）测试；所有 session 既有测试保持；**v4 独立根：v4 round-trip 保留全部 Manifest/Refs/MemoryManifest/Uses；v1/v2/v3 迁移成功；普通 legacy 写入（含新字段）拒绝且旧文件不变；显式 MigrateLegacy 后才写 v4 并保留 `.v3.migrated`；v4 降级写 v3 拒绝；**用未修改 HEAD 旧二进制实跑 SetTitle/Save/SaveEntries 同 ID v4 session：只操作 legacy 根（或创建 legacy 空文件），v4 文件逐字节不变、新 reader 仍读 v4 且 warning；旧二进制 List 不显示 v4 子目录**；v4 root 与 legacy 同时存在冲突行为 golden；**V25：旧代 handle（含非空 Manifest/MemoryManifest/AttachmentRefs）→Delete→CreateReuse(new Incarnation)→旧代 Append/AppendBranch(parent=""/非空)/SetTitle/SetTitleSeed 全部 ErrSessionMutationConflict、Enew/v4 字节不变；新代 R=1 及经 Append 到旧 R=N 均测；成功路径 refs Verify；ActiveLeaf=TipLeaf 空树/追加/分支/压缩/SetTitle golden；同 entry 集不同写序/ActiveLeaf 的 SnapshotHash 必须不同；空 Append/AppendBranch/NewRoot no-op 校验与不改 Revision/leaf；legacy Save/SaveEntries 拒绝迁移；**MigrateLegacy（旧 HEAD 停止硬前置）：prepared/v4_published/legacy_renamed/committed 每写点 crash→Resume 按 Phase×v4/root/backup/migrated 真值表续作/转 conflict；特别 `.v3.migrated` 已落盘但 Phase=legacy_renamed 或 committed 清 marker 前 crash/失败→Resume 推进 committed 并清 marker；Abort 同一组合恢复 `.v3.migrated`→root 并隔离 v4；conflict→AbortLegacyMigration 每步 crash 重入（v4 quarantine→root/backup 恢复/双源保留→clear marker）；root+backup 分叉保留两者（`.v3.conflict`）不按 mtime 覆盖；成功 backup 改 `.v3.migrated`；清 marker 后只对完整 Verify 的 committed v4 返回 AlreadyMigrated；GC 在 migrating/conflict/aborting 两进程下对 v4/root/backup/state 逐字节不变；**旧 HEAD 并发写不属于支持威胁模型，不写检测成功断言**；返回 handle 后 CAS；**tombstone 严格 schema/deleted→reusing→migrating fsync/损坏/ID 不符/既有错误 Incarnation/v4 后清 tombstone crash 返回 AlreadyExists、无 fallback；Append 保树（compacted/branch 后）、AppendBranch 空 parent 仅空树/NewRoot、非空 parent 归属/重复 ID/环、Entry ID 碰撞重试与 uint64 overflow/rand 失败；run 持 LifecycleToken 内 Save/Append 与 Delete 等待不死锁、重复 ID guard 拒绝；**CAS：B 陈旧快照在 A 释放锁后写入→ErrSessionMutationConflict、A 保留；新建 expected-absent 竞争→仅一成功；Incarnation ABA（Delete/CreateReuse 同 R=1/旧 R=N）旧 writer 冲突；陈旧 Append/SetTitle 返回 ErrSessionMutationConflict，重新 Load 后重试；Save/SaveEntries 对已有 v4 缺 Revision/Incarnation 拒绝；AppendCompactedContext 在并发 Append/AppendBranch/SetTitle 后以旧 ExpectedRevision/ExpectedLeaf 安装→conflict、无压缩分支、并发 entry 仍在 active path；正确 base 才能安装；legacy 任一 mutation 拒绝并提示显式 MigrateLegacy；成功后用返回 handle 做 CAS；**

### 3.11 C10：图片错误恢复不破坏历史 + 不依赖 artifact 的持久逃生口

**问题**：`StripImagesInHistory` 原地删图；A1 挂 memory 导致无逃生口；v3 对任意带图 400 直接持久抑制，可能误伤无关图片；多图 offending 未定义；archive 失败时不能持久 off。

**设计（v4 修订）**

1. **三处存储职责分离**：
   - 历史图片本体：始终保留在 session JSONL / `agentCtx.Messages`，不原地删除；
   - 抑制状态：`<sessionStateDir>/suppressed-images.json`（A1 同 state base，但**不依赖 artifact 写入**），记录 `disabledAll bool` 与 `hashes []string`、每条 artifact ref（若归档成功）、reason/time；
   - 可恢复原图：A1 归档是增强项，失败时仍可依据 session 本体 + hash 恢复；notice 不得谎称有归档路径。
2. **分类与试验**：
   - `classifyImageError`：错误文本明确匹配 image/vision/media/unsupported content（以及 400/415/422 中可识别图片词）→ `explicitImage`；仅 HTTP 400/415/422 但文本无图片信息 → `genericTrialOnly`；网络/5xx/普通错误 → 不做图片动作。
   - 动作统一：先在**请求副本**上执行图片剥离/notice 替换，重试一次；在重试成功前**绝不写 sidecar**、绝不改历史。
   - 重试成功后的持久化判定：
     - `explicitImage` 且能确定 offending 集合（错误文本点名 hash/index/id，或请求中仅 1 张图片）→ 持久抑制这些 hash（先尝试 A1 归档但不阻塞 sidecar 写入）；
     - `explicitImage` 但请求有多张且无法定位：只保留 run 内该请求的局部抑制 + 可见 warning（列出图片 index/hash，提示 `/images off` 或 `/images off <index>`）；不盲抑制全部；
     - `genericTrialOnly` + 重试成功：说明图片集合与失败有关；若仅 1 张或错误点名则按上条持久抑制，否则 run-local + warning；仍不盲抑制；
     - 重试失败：不持久化任何状态，保持历史与 sidecar 原样。
   - `genericTrialOnly` 只允许一次 request-local 试验；不因无关 400 永久禁用图片。
3. **`/images` 命令（不依赖 A1）**：
   - `/images status`：显示当前哈希、artifact（若有）、抑制集合；
   - `/images off [index|hash]`：无参数时写 `disabledAll=true`；带参数写对应 hash；只需 session state dir 可写，source 原图不动；若 state 不可写则明确报错/提示仅当前 run 生效；
   - `/images on`：清空 sidecar，原图重新参与请求。
   - 请求 shaping 读取 sidecar 与 run latch；对抑制图片输出 `[image suppressed by /images off; hash=<sha>; original preserved in session; artifact=artifact:<64hex>（若有）]`。REPL/TUI 共享 prompt registry，README 文档。
4. **新工具结果 / `AbnormalToolResult`**：新增 `Attachments []agentcore.ArtifactRef`、`OriginalContentRef *ArtifactRef`（omitempty）；新增工具结果图片 offend 时优先归档并改为 abnormal，归档失败则保留 hash/session 引用，仍可抑制；`StripImagesInHistory` 不再默认调用。
5. **A1 不可用**：sidecar 独立写入；`/images off` 仍可持久禁用当前 session 图片；归档失败只影响“可展开原图”，不影响不删除历史与禁用能力。
6. **测试**：历史用户图片 + 请求因无关 400 失败且无图重试也失败 → 不写 sidecar/不改历史；无图重试成功且单图/可定位 → 持久抑制且 resume 后生效；多图不可定位 → 不盲持久、给出 `/images off` 提示；`/images off/on` 在 A1 写失败但 state 可写时跨 run 生效；归档失败不写假 path；resume 后抑制继续；`AbnormalToolResult` 附件可读回。

### 3.12 C11：Cut point 原子不变量、尾部裁剪与安装门禁

**问题**：摘要后 forward cut 会丢未覆盖 tail；前缀模式 + KeptZero 静默丢 tail；v4 `fitBudget = EffectiveInputTokens - Reserve - fixedOverheadReserve` 在未知窗口为负且 `fixedOverheadReserve` 未定义；tail 只裁一条不够；重复压缩循环。

**设计（v5 修订）**

1. **不变量（与 C1 staging 绑定）**：摘要前确定 `PlannedCut`（必须为消息边界）；C1 只对 `[start, PlannedCut)` 分块并按完整消息边界提交，失败时返回 `EffectiveCut`（最近已完整提交消息边界，≤ PlannedCut）。`FinalCut = EffectiveCut`；最终 `FirstKeptIndex = FinalCut`。**摘要完成后禁止把 FinalCut 向更大的消息索引移动（只允许回退到已提交边界）**；KeptZero（`FinalCut == len(msgs)`）仅当 C1 独立 coverage 审计覆盖 `[start,len(msgs))` 全部消息（含有效 artifact omission）且 `EffectiveCut == len(msgs)` 时允许；前缀模式禁止 KeptZero。
2. **fitBudget（修复 V4-02，无未定义项）**：`fitBudget = ResolvedBudget.FitInputTokens`，其中 `FitInputTokens = EffectiveInputTokens - ResponseReserveTokens`（§3.16；未知窗口的 Effective 为 `PlanningInputTokens`（≥4096），不再为 0）且保证 `> 0`；无 `fixedOverheadReserve`。安装前必须 `postEstimate(rebuilt) <= fitBudget`（`postEstimate` 使用 C14 fresh usage/估算）。
3. **摘要后只允许裁 tail 内容**：对 `i ∈ [FinalCut, len(msgs))`（半开区间）的任意多条超预算消息（按整条/逐条预算判定，不限单条巨大）：逐条经 A1 归档完整内容；成功则 active 副本替换为**有上界**的 head+tail 摘录 + marker `[compacted: omitted N bytes; full at artifact:<64hex>]`：head/tail 自适应 `min(total/4, max(0, msgBudgetBytes/2 - markerBytes/2))`，渲染后≤msgBudgetBytes，循环收缩；marker 使用路径无关 `artifact:<完整64hex>`；marker 自身超过预算则返回永久 `ErrSummaryIncomplete`，不得发送超限 marker；记录统一 `OmittedRange{MsgIndex, BlockIndex, Offset, Len, Reason:"tail_trim", Artifact:ArtifactRef, ExpectedSHA256, ExpectedBytes, ReplacementMarkerSHA256}`（与 C1/C3/§3.4 同一 schema；tail trim 在 checkpoint 持久保存）；重新估算。归档失败的消息不能裁剪，不得把 FinalCut 移过它；若所有可裁剪消息裁完仍 `> fitBudget`，返回永久 `ErrCompactedContextStillTooLarge`（不安装、上下文不变、用户可见）。
4. **预摘要 cut-at-end**：若规划阶段判断 tail 无法 fit，可预先令 `PlannedCut = len(msgs)` 让 C1 覆盖全部；若 C1 随后前缀降级，`FinalCut < len`、KeptZero=false，按第 3 条处理。只有 C1 全量审计通过才允许 `KeptZero=true`。
5. **anchor/KeptZero**：`adjustCutForAnchor` 只在 fit 且不越过未覆盖边界时移动；KeptZero 时 anchor 超预算同样需 A1 归档+摘录；若 checkpoint+anchor+固定开销仍超 fit，返回 `ErrCompactedContextStillTooLarge`。
6. **安装分区门禁**：`validateCompactionPartition(msgs,start,FinalCut,Coverage,tailTrims)` 断言 `[start,len)` 每条消息属于摘要 covered/有效 omission 或 `[FinalCut,len)` tail（可带已记录 tail_trim），无遗漏/重叠/越界；`CompactionResult` 记录 `FinalCut, KeptZero, TailTrims, Coverage, PostTokens, BudgetExhausted`；`CompactionMessage.CoveredMessages = FinalCut`（与现有 reader `cutIdx = offset + covered - 1`/`compact.go` 的绝对 cut 语义一致；`FirstKeptIndex=FinalCut`），不得写成 `FinalCut-start`。
7. **防重复压缩**：`postEstimate >= TriggerTokens` 时记录 `BudgetExhausted=true`；loop 在自上次压缩后没有新 user turn/fresh assistant response 时不再自动压缩，只提示一次；压缩永久失败也进入同一 epoch 抑制（C14 §3.15）。
8. **永久错误分类**：`ErrCompactedContextStillTooLarge` 纳入 `runtime/loop.go` 永久失败（`Retrying=false`）。
9. **测试**：摘要后 tail 不因 fit 被 forward cut；前缀模式 + tail 非单条超大不得 KeptZero；多条中等 tail 消息逐条 artifact 裁剪后 fit；不可裁剪/无 A1 永久错误且不丢；未知窗口手工压缩 fit 为正并安装成功；单轮巨大/大 anchor `KeptZero` 仅全量覆盖时允许；连续压缩/预算耗尽不循环；安装前后 postEstimate<=FitInputTokens。

### 3.13 C12：No-op compaction 终态事件（不新增 ACP schema）

**设计**：no-op 分支发终态 `agentcore.CompactionEvent{Reason: reason, TokensBefore: before, TokensAfter: before, SummarizedCount: 0, KeptCount: len(msgs), Summary: "", ErrorMessage: "", Attempt: attempt, Retrying: false}`。`Retrying=false` 已使 REPL/TUI 结束 compacting 状态；`Summary=="" && SummarizedCount==0` 表示 nothing to compact（前端可显示该提示；不改公共 SDK/ACP 字段）。永久失败发 `ErrorMessage` 且 `Retrying=false`，不再重试。测试：loop 事件序列（Start → terminal no-op）、REPL/TUI 状态结束、失败终态不再出现 Retrying。

---

### 3.14 C13：Anthropic 未建模 content block

**设计**：为未识别 block 类型保留隔离占位（独立 text block，文本 `[unsupported anthropic block: <type>; model=<id?>]`，不带任何伪造 tool/signature），并写一次 `diag.Diagf`；不合并进相邻 text/tool 块；`ExtractUserInstructions` 过滤该占位（避免污染指令）。`redacted_thinking` 仅当 `ThinkingSignature != ""` 时编码，空 data 跳过并诊断。测试：server_tool_use/citations/未知类型事件按 index 保留占位、顺序正确、不进 ledger；空 redacted data 不写 `data:""`。

---

### 3.15 C14：过期 usage、真实 timestamp、ResponseMeta 与失败/未安装路径

**问题**：Assistant.Timestamp 生产不写；legacy cp=0 误信旧 tail；ResponseMeta 未隔离；v4 未定义压缩失败/未安装时 ResponseMeta 与 usage 的行为；MessageClock 未覆盖 tool result/合成 assistant。

**设计（v5 修订）**

1. **真实 timestamp**：provider terminal/finalize 统一出口写 `AssistantMessage.Timestamp`；run 级单调逻辑时钟 `MessageClock.Next()`（`next=max(nowMillis,lastSeen+1)`，resume 从已加载消息最大值初始化）；`CompactionMessage.Timestamp` 同钟；新创建的 tool result/synthetic recovered assistant 也由该钟写入 timestamp（legacy/零值保持 0 并视为 stale）。测试必须走真实 decoder→finalize 路径断言非零且单调、时钟回拨不回退。
2. **fresh usage 判定**：`FreshAssistantUsage(msgs)`：有最后一个 `CompactionMessage` 时，`cp.Timestamp<=0` → 不信任任何既有 assistant usage（全部 stale，直到安装带有效 timestamp 的新 checkpoint）；`cp.Timestamp>0` → 仅 index>cpIndex 且 `AssistantMessage.Timestamp > cp.Timestamp` 的 usage 为 fresh。无 compaction 时沿用现有最后带 usage 的 assistant（零时间戳仅无 compaction 兼容）。**若无 fresh usage，估算器必须回退到全量消息估算**（不得返回 0/跳过估算），确保 legacy/旧 checkpoint 会话仍能触发自动压缩；估算器/loop trigger/custom policy/agenthost/TUI/status/memstatus/REPL 统一该 helper；成本/缓存/真实 usage 报表仍读取全部真实 Usage。
3. **ResponseMeta**：成功安装 compaction 时清空/隔离旧 `cfg.ResponseMeta`；压缩后尚未收到新响应前 policy 收到的 ResponseMeta 为 nil/stale（带内部 epoch 标记）；只有压缩后新响应到达才标 fresh。压缩**失败/未安装**时同样把当前 ResponseMeta 标 stale，并阻止同一 epoch 内再次自动压缩（与 C11 §3.12.7 合并），避免每轮重复失败；新 user turn/fresh assistant/manual compact 才重置。
4. **测试**：真实路径 timestamp；压缩成功后不重复触发；压缩失败不重复触发；resume 后 stale 策略；fresh 响应恢复；legacy cp=0；时钟回拨；tool/synthetic timestamp；custom policy 看 Usage 或 ResponseMeta-only 均无 stale；成本报表保留真实 usage；agenthost/TUI/status 一致。

### 3.16 C15：ResolvedBudget 唯一预算模型（含 MaxInputTokens、未知窗口、Fit 与缩放）

**问题**：v5 的 `(rawWindow<=0, MaxInputTokens>0)` 经现有 `InputBudget` 得 0/负 Fit；`ResolveBudget` 入参来源与 PlanCompactionIn 兜底/丢弃语义未对齐；`E=2048` 预算死锁（C1 v6 已修）。

**设计（v6 修订）**

1. **常量**：`MinSummaryInputTokens=4096`、`MinChunkTokens=256`、`MinContentBudget=512`、最小 reserve 256、最小 keepRecent 128、gap 256、`DefaultUnknownSummaryInputBudgetTokens=32768`。模板输出下限由 C1 模板常量（standard 512/128/640；compact 128/64/256）和 `MinOutputTokens` 门禁控制。
2. **入参来源（明确）**：`ResolveBudget(rawWindow, maxInputTokens, overhead, settings, configuredTrigger)`：
   - `rawWindow` 为模型窗口；由 `PlanCompactionIn` 按其既有语义解析后传入（当前 `window<=0` 会兜底 `DefaultContextWindow=128000`；若调用方保留原始未知，则传 0）。**PlanCompactionIn 的既有优先级/兜底保持不变**：声明 window 时沿用其现状（不强行把 table MaxInputTokens 套到用户 window）；未知 window 时按现状保留可用的 MaxInputTokens。
   - `maxInputTokens` 为 `PlanCompactionIn` 解析后**实际生效**的输入上限（0 = 不适用/未配置）。不得绕过已解析的 MaxInputTokens，但不改变现有 window 声明优先语义；变更如需发生须在 CHANGELOG 标明。
   - `RawInputBudget` 规则（修复 V5-K01/V5-02）：
     ```
     if rawWindow > 0 { input = rawWindow; if maxInputTokens > 0 { input = min(input, maxInputTokens) } }
     else if maxInputTokens > 0 { input = maxInputTokens }
     else { input = 0 } // 真正未知
     ```
     只有 `RawInputBudget <= 0`（即 rawWindow<=0 且 maxInputTokens<=0，或 PlanCompactionIn 传 0）才走未知 Planning 分支；`rawWindow=0 && maxInputTokens=32000` 视为已知 32000。
3. **ResolvedBudget 结构/规则**：
   ```go
   type ResolvedBudget struct {
       RawContextWindow int
       RawInputBudget int
       OverheadTokens int
       EffectiveInputTokens int
       PlanningInputTokens int
       ResponseReserveTokens int
       FitInputTokens int
       ReserveTokens int
       KeepRecentTokens int
       TriggerTokens int
       Disabled bool
       Warnings []string
   }
   ```
   - 未知（RawInputBudget<=0）：`PlanningInputTokens=max(4096,32768-overhead)`；`EffectiveInputTokens=PlanningInputTokens`；`Disabled=true`（自动触发关，`TriggerTokens=0`），但 manual compaction 用 Effective 规划/fit。C1 模板门禁要求 effective≥4096 且标准/紧凑模板输出常量满足，详见 C1 §3.2。
   - 已知：`effective=max(0,RawInputBudget-overhead)`。若 `effective<4096`：`Disabled=true`、`TriggerTokens=0`、`EffectiveInputTokens=effective`、`FitInputTokens=max(0,effective-256)`、warning（manual 返回 ErrNoRoom，§6）。
   - `effective>=4096`：`reserve=clamp(requested,256,min(effective/4,effective-1024))`；`keepRecent=clamp(requested/default,128,max(128,effective/10))`；`lo=reserve+256`，`hi=effective-512`（保证 lo<=hi）；`configured`=per-model compact_at/自定义（默认 effective-reserve）；`trigger=clamp(configured,lo,hi)`；调整写 warning；保证 `256<=reserve<trigger<=hi<effective`。
   - 所有已知/未知：`ResponseReserveTokens=clamp(EffectiveInputTokens/8,256,4096)`；`FitInputTokens=EffectiveInputTokens-ResponseReserveTokens`，且 `Effective>=4096` 时 >0（最小 3584；未知 32768 时 28672）；Disabled 小窗口用 `max(0, ...)` 避免负值，C11 仅在可安装时读取。
4. **唯一真源**：C1/C2 用 `EffectiveInputTokens`（未知=Planning）；C11 用 `FitInputTokens`；`DecideCompact`/`TriggerInput`/custom policy/UI 用 `TriggerTokens` 与 `EffectiveInputTokens`，不得从 raw window 重算；policy 只读 fresh usage/ResponseMeta（C14）。
5. **构造路径**：`run.PlanCompactionIn`（传递解析后 window/maxInput）、`cli/liveconfig.go` 回退、`runtime/subagent.go` 子进程按自身窗口重新 Resolve、agenthost plan、loop 触发/policy 评估；父子只传配置基准不传绝对值。`CompactionPlan.Warnings` 首轮显示一次并 diag。
6. **测试**：rawWindow=0 × maxInput=0/1024/4096/32768 真值表（0/32K 走已知 manual fit>0 并端到端安装；0/0 走 Planning Fit>0）；rawWindow>0 + maxInput（含 PlanCompactionIn 声明 window 时 maxInput 被丢弃的既有行为）一致；128K/32K；effective 2047/4095/4096/8192；Template/contentBudget 真值表；overhead 跨阈值；reserve/keepRecent/trigger 边界（`256<=reserve`，不再写 `256<reserve`）；`DecideCompact`/custom policy 用 resolved；子进程重算；liveconfig；compact_at clamp；未知+MaxInputTokens 手工 `/compact` 成功安装。

### 3.17 C16：固定开销（system prompt + tool schema）纳入 ResolvedBudget

**设计（v6 修订）**：run 装配时估算 system prompt + 工具 schema token 开销作为 `OverheadTokens` 传入 `ResolveBudget`（0=未知/未提供，保持兼容并声明近似）；ResolveBudget 按上节先得到 RawInputBudget（含 MaxInputTokens 语义），再扣 overhead；C1 `fixedPromptTokens` 是模板实际渲染值，不是 overhead。`DecideCompact`/TriggerInput/custom policy/UI 全部使用 resolved `EffectiveInputTokens`/`TriggerTokens`，不得绕过。测试：32K+大 schema 使 effective 下降、trigger 提前、manual fit 仍为正；rawWindow=0+MaxInput 32K+overhead 仍按已知；unknown+0 用 Planning-overhead；无 overhead 旧行为兼容。

### 3.18 M1：会话内记忆、内容寻址账本、genesis、rebaseline 恢复与有界记忆展示

**问题**：ephemeral reminder/query/scope；TypeFree checkpoint；注入记忆不进摘要/checkpoint；v10 RecordID≠ArtifactSHA、MemoryHits 使同文去重失效；v11 无 journal fresh 死锁（V11-K01）；v11 refs 无界展示（V11-K02）；v12 tail-loss/rebaseline 与 Seq 连续性冲突（V12-K01）、active memory 未扣 wrapper（V12-K02）、sentBody 无上限、genesis 写失败/空 stateBase 分支、full refs 双写无界、lease 识别、多 manifest 预算口径。

**设计（v13 修订）**

1. **Ephemeral/query/多 scope/分类**：删除跨 turn body 去重（仅同 request 内去重）；`latestUserText` 过滤 system-reminder、synthetic/orphan/placeholder origin；query = 最近 N=4 真实用户文本 + anchor/checkpoint 摘要首段/任务标题 + 未完成 todo。`SearchOptions.Scopes` 单条 SQL allowlist：global、当前 project、当前 session、仅当前 cwd 映射到已知 cc slug 的 `(cc,slug)`；一次 BM25；TodoReminders 线程化 session/project；自动召回排除 TypeCheckpoint/TypeInstruction。`parsePath` 特判 checkpoint.md/instructions.md → TypeCheckpoint；A1 state 目录不在 memory root 且忽略 `state|artifacts|manifests`；Reconcile 分类器版本/类型变化强制重扫。`SearchResult` 需新增 `FullBody`（保留 `Snippet` 兼容），`SearchOptions.Scopes` 为显式新 API；所有现有调用改为传 slices。
2. **内容寻址的注入记录、命中清单与有界确定性发送字节（V10-K01/V11-P2-01/V12-P2-04）**：
   - `InjectionRecord` 是不可变 A1 artifact，canonical JSON 正文仅为 `{Version:1, TextHash, ExactText}`（**不含** SessionID/RequestID/RunID/Attempt/Timestamp/MemoryHits/路径/预算）。`ExactText` 冻结为**不含任何 hit 正文的稳定提醒前言**（规范 UTF-8，固定换行；由 `ReminderPayload.ExactText` 提供），`TextHash = sha256(UTF8(ExactText))`；禁止 hits 进入 ExactText。`RecordID = ArtifactSHA = sha256(canonicalArtifactBytes)`，A1 Verify 与 ID 一致；安装/读取断言 `RecordURI == "artifact:"+RecordID`。
   - **`InjectionUse` 每次分配独立证据（V20-K02，强制）**：不可变 A1 artifact，`kind=injection-use`，正文 `{Version int json:"version", InjectionSeq int64 json:"injectionSeq", RequestID string json:"requestID", RequestOrdinal uint64 json:"requestOrdinal", DurableTurnIndex int64 json:"durableTurnIndex", LeaseID string json:"leaseID", RunNonce string json:"runNonce", RecordID string json:"recordID", RecordURI string json:"recordURI", HitManifestURI string json:"hitManifestURI", TextHash string json:"textHash", Attempt int json:"attempt"}`（Version=1、InjectionSeq>=1、RecordURI 与 RecordID 匹配/HitManifestURI 可解析、TextHash 与 Record 一致、Attempt>=1、无未知字段；不含路径；`UseID=ArtifactSHA=sha256(canonical)`，因含 Seq/RequestID/RunNonce 不会与旧 use 去重；`UseURI="artifact:"+UseID`）。**每次 prepared（含同 RecordID/HitManifest 的合法复用/重试）必须先 Put Use+meta→完整 Verify→fsync，再写 prepared**；prepared 行必须持久化 `UseURI,UseSHA`。`InjectionUse` 是 Seq 证据，`InjectionRecord/HitManifest` 仅是内容；旧 manifest 成员资格不证明 incarnation 的 Seq。Use 不可变；**除 case③ 本次 Created=true、prepared 确定未 durable、且全量引用图（含其它 Uses）无引用的自有 Use 外永不删除**；未引用 Use 在正常启动 fail-closed，rebaseline 可纳入 `RecoveryManifest.Uses`；Use 内容损坏/缺 meta 或 journal 引用的 Use 缺失 → 不能证明 Seq，拒绝恢复/提示新 session（不得把损坏 Use 当 LostArtifact 猜 Seq）。
   - `MemoryHits[]` 移到独立不可变 `HitManifest` artifact（`kind=hit-manifest`，正文 `{Version:1, RecordID, Hits:[{Path,Scope,ScopeID,ContentHash,Title,FullBody}]}`，`Hits` 按 `(Scope,ScopeID,Path,ContentHash)` 稳定排序；SHA 寻址）。`HitManifest.RecordID` 必须匹配 InjectionRecord，否则 fail-closed。`FullBody` 完整保存在 artifact；不直接进入 prompt。
   - **有界渲染（冻结函数，单一包装所有者，V13-K03）**：`memoryBudgetChars = memoryBudgetTokens*4`（无 ResolvedBudget 的兜底 `MaxMemoryReminderBytes=2048`；**不保证 ≥680**，E=5000/standard 可行解可低至 ~604）。冻结 `ExactText` raw 长度上界：`len(UTF8(ExactText)) <= 256` 字节（构造时校验，固定前言不截断；**不得以包装后 256 限制**，因现 `WrapSystemReminder` 固定开销约 242 bytes；包装后上限约 498；超限是永久构造错误）。`renderMemoryBody(ExactText, HitManifest, maxBytes)` **返回未包装的 raw 正文**：先量 `wrapperOverhead=len(WrapSystemReminder(""))`，`rawBudget=maxBytes-wrapperOverhead`；若 `len(ExactText)>rawBudget` → 返回 `ErrMemoryReminderTooLarge`（不截断 ExactText、不发送）；否则 raw = ExactText，按 HitManifest 排序最多加入 `HitRenderLimit=5` 条，每条 `- <escaped Path>: <FullBody>` 的 `FullBody` 按 UTF-8 字节截到 `HitBodyMaxBytes=600` 字节上界（旧名 `HitBodyMaxChars` 仅兼容）：超限时保留 UTF-8 安全前段并在末尾附显式 `…[truncated]`（总长≤600，测试断言）；整行放不下则停止（不部分写入）；`HitOmittedCount`=未渲染的命中条数，写入 prepared 作为审计字段；仅当预算内追加 `[+K hits omitted]` 时该展示属于实际 sentBody（`SentBodySHA/SentBodyBytes` 覆盖最终发送字符串），否则只作诊断/§6 披露；无 hit 时 raw 只含 ExactText。**唯一包装点**：`sentBody = WrapSystemReminder(rawBody)`（只此一次），并断言 `len(sentBody)<=maxBytes`。`SentBodySHA=sha256(sentBody)`、`SentBodyBytes=len(sentBody)`、`RenderBudgetBytes=maxBytes` 写入 prepared；stream 前对最终实际字符串重算并断言 SHA/Bytes。**接口**：新增结构化 `ReminderPayloadProvider`（返回 `{ExactText,Hits}`）；`InjectionRecorder` 完成 raw→包装→prepared→attempted 并传最终 `sentBody` 给 prompt 组装；新 payload 路径下 registry **不得**再次调用 `WrapSystemReminder`；旧 string provider 路径仍只包装一次。**`ErrMemoryReminderTooLarge` 唯一语义（在任何 Put/prepared 之前判定）**：跳过本次记忆注入，不 Put Record/HitManifest、不写 journal/prepared/InjectionSeq/新 RequestKey，不发送未入账记忆；每 run 一次可见 warning；继续 base 请求（不中止）。若空间允许附 `[+K hits omitted]`/`HitOmittedCount`，否则按 §6 披露。其它错误按第 3 条传播。
   - `injections.jsonl` append-only 事件（row Version 固定 1，全部 JSON tags 冻结）：`{Version:1, EventSeq, PrevEventSeq, InjectionSeq, Event:"prepared"|"attempted"|"completed"|"failed"|"voided"|"rebaseline"|"rebaseline_applied", RequestID, RequestOrdinal, DurableTurnIndex, LeaseID, RunNonce, RecordID, RecordURI, HitManifestURI, UseURI, UseSHA, Attempt, RunID, Timestamp, TextHash, RenderBudgetBytes, SentBodyBytes, SentBodySHA, HitOmittedCount, Reason?, Rebaseline?:{Version:1,PrevMaxSeq,Gaps,CoveredThroughWatermark,UnprovenRanges,RecoveryManifest,RecoveredRefsCount,LostArtifacts,AcceptedLoss,Reason}, Applied?:{Version:1,RebaselineEventSeq,MemoryManifest,Watermark}}`（**无文件系统路径**；tags/count/互斥见第 5 条；golden 冻结）。`InjectionSeq` 每个 prepared 唯一；`EventSeq` 物理行从 1 连续，`PrevEventSeq` 连续。`LeaseID` 用于区分活跃/旧租约（见第 3 条）。
   - 合法迁移：`prepared→attempted(Attempt 1)`；`attempted→completed|failed|voided`；`attempted` 无 terminal 由有效 lease 持有者恢复写 `failed(recovered,Attempt=原)`；`failed→attempted(Attempt+1)|voided`；`prepared→voided`；`completed` 终态；**终态/voided 作用域是 InjectionSeq**；显式重试新 RequestKey/InjectionSeq 可复用同一 RecordID。sticky everAttempted：attempted 后任何终态均保守覆盖；仅 `prepared→voided` 且从未 attempted 不覆盖。MemoryRefs 按 `(RecordID,TextHash,ArtifactSHA)` 去重，合并 HitManifest refs（SHA 去重）；同 RecordID 不同 ArtifactSHA/TextHash → fail-closed。 `rebaseline` 只在合法 EventSeq 链上追加、`rebaseline_applied` 只引用已完成安装且 MemoryManifest 覆盖其 RecoveredRefs 的 rebaseline；校验拒绝 EventSeq 重复/回退/空洞、PrevEventSeq 断链、重复 prepared InjectionSeq、非法迁移（含无对应 rebaseline 的 applied）、事件行 `Version!=1`/未知字段/缺字段；**仅 rebaseline/rebaseline_applied 必须 Rebaseline/Applied 恰一；普通五类必须二者皆无**；round-trip/unknown-field 拒绝为 golden 门禁。
3. **Genesis、强制发送门禁与失败终结（V8-K02 / V10-K03 / V11-K01 / V12-K03）**：
   - **Genesis**：按 A1 §3.1.7，`injections.genesis.json` 在所有 state 写入前持久化；失败则按 A1 §3.1.8 进入无记忆注入降级（可见 warning，不写 journal/lease/seq，不发送未入账记忆）。
   - 写序：`Put(Record+meta, HitManifest+meta) 且两文件目录 fsync+Verify → Put(InjectionUse+meta) 且 fsync+Verify → prepared append+fsync（引用 UseURI/UseSHA；首次创建 journal 后 fsync 文件与 stateBase 目录）→ allocator/request-state 更新+fsync →（紧邻 stream 前）attempted append+fsync → 发送`。只有全成功才保留 reminder 并 stream；allocator 是权威高水位（§3.18.5），写失败中止 run、不发送、不分配新 Seq/key；不得把 allocator 当作可丢弃 cache。
   - **prepared append/fsync 失败（含不确定）**：持锁重读 journal 尾部；**只有在完整合法 prepared 行且其 RequestID/RequestOrdinal/DurableTurnIndex/LeaseID/InjectionSeq/RecordID/HitManifestURI/UseURI/UseSHA/SentBodySHA/EventSeq 与本次 attempt 完全匹配时**才认定 prepared 成功并进入 `attempted`（case①）。partial 行 → truncate 到 last valid offset+fsync，然后按 case③；无匹配行/仅有陈旧尾行 → case③。case③ 仅对**本次 Put 实际新建（Created=true）**的 Record/HitManifest/InjectionUse 处理，且必须同时满足 own Owner/Request/Seq/Attempt、prepared 确定未 durable、当前全量引用图（journal/checkpoint/sidecar/RecoveryManifest/**其它 Uses**）无引用；任一条件不满足则保留；仅满足时删除本次 artifact+use-meta（A1“永不删除”唯一例外；已有 Use 永不删）；**预存/复用（Created=false）的 artifact 不删除**；未被引用且删除失败 → fail-closed。partial 行（truncate 后无匹配）或无匹配行均中止当前 run/turn，返回可见 `ErrInjectionJournal(prepared_not_durable)`，不发送 base、不分配新 RequestKey；后续 run 在 allocator 存在且零事件下重试；不得留 pending 或发送未入账 memory。
   - **prepared 后门禁失败**：attempted append/fsync 失败时持锁重读尾部；完整 attempted（匹配本次）→ 按 attempted 保守覆盖；partial → truncate；无 attempted → 追加 `voided(send_gate_failed)`+fsync。只有 voided durable 才可删除 reminder 并继续 base 请求；**若 voided append/fsync 也失败（含不确定）** → 中止 run、可见 “injection journal unhealthy”，不发 base、不分配新 RequestKey。
   - **恢复扫描（V11-P3-02 / P3-6）**：新 lease 持有人在允许新 RequestKey 前扫描：对每行 `LeaseID != 当前 LeaseID`（或 legacy 无 LeaseID）的 prepared 无 attempted/terminal → 写 `voided(recovered_prepared)`；attempted 无 terminal → 写 `failed(recovered,Attempt=原)`；`LeaseID == 当前 LeaseID` 的活跃请求不碰。只有日志写入 durable 才继续，写不了 fail-closed。旧 lease writer 失租只本地 cancel，不写 failed；迟到事件只拒绝该行、不判整本损坏。
   - **busy**：第二进程拿不到 lease 必须中止本次 run，返回可见 busy，不发送、不写状态、不分配 RequestKey。
4. **RequestKey/租约/恢复**：
   - `request-state.json` 保存 `{NextRequestOrdinal, LastPreparedInjectionSeq}`（派生/冗余缓存，与 `injection-seq.json` 同步，只在 prepared durable 后更新）；`injection-seq.json` 是**权威序号分配高水位** `{Version:1, NextInjectionSeq}`（每次 prepared durable 后、attempted 前原子+fsync 更新）；`lease.json` `{RunID,LeaseID,HeartbeatAt}`，心跳 5s、TTL 30s；续租失败/失租立即 cancel stream，本地失败，不写 journal。
   - 每条逻辑请求首次塑形前在 lease/锁下分配 `RequestKey{RequestID=sha256(sessionID|durableTurnIndex|requestOrdinal|runNonce), DurableTurnIndex, RequestOrdinal, RunNonce}`（`runNonce` 每次 run/lease 随机生成并随 RequestKey/事件 RunID 持久化；同 run 重试不变；跨 run 即使 ordinal 重用也不碰撞），内存单调+1；只有发生 memory injection 时才随 prepared 持久化。无注入 base 请求为 request-local；响应持久化推进 durableTurnIndex，崩溃后未入账 ordinal 从未被 journal 引用可安全重用。同逻辑请求所有重试携带原 key；崩溃恢复从 prepared 取回；`request-state` 损坏/缺失从 `max(journal 最大 RequestOrdinal+1, requestStateNext 若幸存)` 重建并持久化（§3.18.5；RequestID 由 runNonce 防碰撞，不依赖 InjectionSeq 空间）；request-state 写失败 → 中止当前 run、不发送 base、不分配新 RequestKey。无 journal 按第 5 条；无法重建 fail-closed。不得引用 `request-keys` 文件。
   - textHash 变化先 void 同 RequestKey 旧未终结 InjectionSeq，再新 Seq/RecordID；voided 后显式重试新 RequestKey/新 InjectionSeq，可复用 RecordID。
5. **Seq 权威、bootstrap lock、seqProven 与恢复收敛（V12-K01..V17-K02）**：
   - **初始化/bootstrap 唯一全序（V18-K01）**：
     - **已有 genesis 的 migrate/repair**：先取 **lifecycle 共享锁**，再按需 bootstrap（已有 genesis 无需），再原子获取 **session lease**，最后写 journal/状态时取 **mutation 排他锁**（活跃 lease → busy，绝不改写 `lease.json` 或任何 stateBase 字节）；取得后重读 journal/allocator/checkpoint/artifacts，完成 seqProven 与新鲜度校验；**只有校验通过才写 allocator（`Next=nextSeq`）**，失败/失租立即释放 lease 且字节不变。无需 bootstrap lock。
     - **genesis 缺失/损坏/空 stateBase 的初始化或 `--migrate/--repair-genesis`**：先在 lifecycle 共享锁内获取 `sessionStoreDir/state/.locks/<sessionID>.bootstrap.lock`（stateBase/genesis 外，**跨进程 OS 文件锁 flock/LockFileEx + OwnerToken**；崩溃自动释放；拿不到即 busy，不按 TTL 抢占活 writer；stale 文件内容仅在取得 OS 锁后清理）；**在任何 stateBase 写入前 non-mutating 检查现有 `lease.json`**——活跃 session lease → busy 并释放 bootstrap lock，stateBase 与 genesis 字节不变；无活跃 lease → 创建 stateBase、no-replace 发布 `injections.genesis.json`；**此时不发布 allocator**；随后在 bootstrap lock 保护下获取 session lease（陈旧 lease 可替换、活跃则不写）；lease 持有后重读全部证据、做 seqProven/新鲜度校验；通过才写 `injection-seq.json {Version:1,NextInjectionSeq:nextSeq}` 并 fsync；失败/失租 → 不写 allocator/journal/artifact/request-state，返回可见错误（genesis 可已发布，后续 migrate 仍可重试）；成功后释放 bootstrap lock。空 stateBase 初态 `nextSeq=1`；**禁止在取得 session lease 与校验前发布 Next=1 allocator**。
     - `--rebaseline` 要求 genesis 存在，取 lifecycle 共享 + session lease（写 journal 时取 mutation）；genesis 缺失时拒绝并提示先 `--migrate`（不得隐式 bootstrap）。所有恢复命令全程持 lease/bootstrap 并按 5s 续租（扫描超过 TTL 前续租；失租/过期立即中止且不写 allocator/journal/request-state/artifact）；append 前持锁重读 journal 尾部重算 EventSeq/PrevEventSeq。扫描复杂度上界 O(A+M+J+Refs)（A=artifact 文件数，M=meta 文件数，J=journal 行数；单遍 map，不做指数传递展开；Refs 按实际 decoded refs 计数，不信任 manifest Count）；实际读取字节累计计费 `MaxRecoveryScanBytes=4GiB`，单个 artifact 超 `MaxArtifactBytes=64MiB` 直接拒绝（Put/Verify/扫描统一常量）；hash/Read 按 1MiB chunk 流式并逐块检查 ctx/lease（不一次预分配恶意 Bytes）；`MaxRecoveryScanArtifacts=200000`、`MaxRecoveryScanRefs=1000000`、墙钟≤120s；每 1000 项/每 chunk 检查 lease/ctx，超限 fail-closed、不写任何恢复状态，提示新 session/人工。拿不到锁/竞争失败 → busy，受保护文件字节不变。genesis 仍先于 `lease.json`/artifact/journal。**禁止把活跃 lease 当作可覆盖项**。
   - **seqProven（覆盖证明）与 retention（防误删）分离（V17-K02）**：`retentionRefs` 可含 journal/checkpoint/旧 MemoryManifest/sidecar/RecoveryManifest（仅当该 RecoveryManifest 被 durable rebaseline 行或已安装 manifest 引用；**孤儿 RecoveryManifest 自身不算 retention，也不得保护其源 artifact**；只用于 GC 防误删）；**不能作为 Seq 证据**。`seqProven` 只允许：(a) 可读 journal prepared/terminal 行给出的具体 Seq 及其 `UseURI/UseSHA`；(b) **valid durable `InjectionUse` artifact 的 `InjectionSeq`**（每个 incarnation 一条；旧 manifest 成员资格/installed manifest 只证明内容保留，**不证明 Seq 或不存在后续复用**）；(c) durable rebaseline 行 `PrevMaxSeq`/Gaps 及其 `RecoveryManifest.Uses`；(d) `allocatorHigh` 或 `requestStateLastPreparedInjectionSeq`。孤儿 MemoryManifest（仅 artifact durable、session 未安装）或普通 sidecar 不提供 Seq 证明。`useMax=max(valid InjectionUse.InjectionSeq)`；`useCoveredMax=max(valid Use whose Seq 被 journal/terminal 或 durable rebaseline/barrier 记录)`；`sequenceCoveredMax=max(journalMax,lastRebaselinePrevMax,useCoveredMax)`；`preparedHighWater=max(allocatorHigh,requestStateLastPreparedInjectionSeq)`；`evidenceHighWater=max(installedWatermark,preparedHighWater,useMax)`；`nextSeq=max(journalMax,useMax,installedWatermark,allocatorHigh,requestStateLastPreparedInjectionSeq,lastRebaselinePrevMax)+1`（**migrate、rebaseline、运行时分配唯一公式**；运行时分配取 `max(nextSeq, allocatorNext, 进程内已分配 max+1)`）。
   - **写入序**：prepared append+fsync → allocator `NextInjectionSeq=seq+1`+fsync → request-state 更新（`NextRequestOrdinal, LastPreparedInjectionSeq=seq`）→ attempted append+fsync → 发送。allocator/request-state 写失败 → 中止当前 run、可见 `ErrInjectionJournal(*_not_durable)`，不 attempted/不发送 base、不分配新 key/seq；prepared 待恢复 voided。`ErrMemoryReminderTooLarge` 在 Put 前判定（§3.18.2）。
   - **正常启动（lease 之后、Repair/GC/写入之前）**：校验 genesis/allocator/链/迁移；fail-closed 条件：① `evidenceHighWater > sequenceCoveredMax`；② 未文档化 InjectionSeq 空洞；③ EventSeq/Prev/迁移非法；④ 存在任何未被 `retentionRefs`（含 durable rebaseline 的 `LostArtifacts`）引用的 injection/hit artifact（逐 artifact；RecoveryManifest 自身不是 ④ 主体，未引用按孤儿 GC）；⑤ **存在任何 `unprovenArtifacts`/`unprovenUses`（未被 journal prepared/terminal、valid Use、durable rebaseline/barrier 覆盖的 injection/hit artifact 或 Use artifact；已安装 manifest 成员或孤儿 MemoryManifest/sidecar 不算覆盖）** → fail-closed（无论 allocator 是否存在，均须走 rebaseline/恢复）。allocator 缺失/损坏且无未引用 artifact 也 fail-closed，走 `--migrate` 重建 `Next=nextSeq`（不得 0 猜）。`nextSeq` 不含 RequestOrdinal。
   - **显式 `--rebaseline`（lifecycle 共享 + session lease，写 journal 时 mutation；genesis 缺失时拒绝并提示先 `--migrate`，不得 bootstrap）**：(a) journal 缺失/空，或 (b) EventSeq/Prev 链合法时追加（即使 InjectionSeq 空洞/尾部丢失）；链坏拒绝。**逐 artifact 保守准入（V18-K02）**：`unprovenArtifacts`=未被 journal prepared/terminal、**valid `InjectionUse`（Use.RecordURI/HitManifestURI）**、durable rebaseline `RecoveryManifest.Refs/Uses/LostArtifacts` 覆盖的 injection/hit artifact；**`unprovenUses`=未被 journal/RecoveryManifest.Uses/barrier 引用的 valid Use**。已安装 MemoryManifest 的成员资格**不使 unprovenArtifacts 变空、也不证明 Seq**（仅作内容/retention 覆盖；同内容可在后续 Seq 复用，必须由新 Use 证明）。若 `unprovenArtifacts` 或 `unprovenUses` 非空：仅当 (a) **首次 Put 例外（Use 前）**（`allocatorValid && NextInjectionSeq==1 && journalMax==0 && installedWatermark==0 && LastPrepared==0 && lastRebaselinePrevMax==0 && useMax==0`，PrevMax=0/next=1），或 (b) 存在严格高于 journal 上界的本空间证据 `allocatorHigh > journalMax || LastPrepared > journalMax || useMax > journalMax`（该高水位进入 PrevMax，未证明区间走 accept-loss）才允许；否则拒绝并提示新 session（旧 session/artifact 保留可读）。**额外保守门禁（V20-K02）**：若存在任何历史注入（journal/installed manifest/valid Use 任一）且 `allocatorValid=false && LastPrepared==0`，必须满足 `useMax > journalMax` 才能 migrate/rebaseline 推导 `Next`；否则即使旧 manifest 覆盖全部内容也拒绝（不得以旧 manifest 成员资格证明没有后续同内容 Seq）；`useMax==journalMax` 且无 allocator/LastPrepared → 新 session/人工新 epoch。**可检测边界（V21-K04）**：Use6、journal6、allocator/LastPrepared 中至少一个较新见证幸存即可检测（Use6→unprovenUses/useMax=6→不得 Next=6；allocator/LastPrepared>journal→进入 PrevMax；journal6→journalMax=6）。**本地无法检测的整组回退**：journal6+Use6+allocator+request-state 同时被恢复到一致旧快照（high=5/LastPrepared=5）与“从未发生 Seq6”在本机文件上不可区分，本协议不声称能阻止其重号；该情形属显式威胁模型外/灾难恢复，必须从备份恢复或外部新 ledger epoch，§6 如实披露；不得写无法触发的检测条款。**不得因某个旧 `installedWatermark>0` 就全局放行 watermark 之后的 unproven artifact**。`PrevMaxSeq=max(journalMax,useMax,installedWatermark,allocatorHigh,LastPrepared,prev rebaseline PrevMax)`（不含 RecoveredRefsCount/cacheNext/RequestOrdinal/孤儿 manifest）；首 Put 例外取 PrevMax=0。`CoveredThroughWatermark=恢复时已安装 checkpoint 的 watermark`；`UnprovenRanges=Gaps∩(CoveredThroughWatermark,PrevMaxSeq]`；`allocatorHigh/LastPrepared>0` 时其值进入 PrevMax 上界；拒绝路径不得写 allocator/行/artifact。`Gaps`=未文档化空洞 ∪ `(journalMax+1..PrevMaxSeq)` 有序区间 `{Start,End}`（端点整数、Start<=End、禁止空区间、合并排序）；`UnprovenRanges=Gaps∩(CoveredThroughWatermark,PrevMaxSeq]` 同规则裁切。
   - **扫描完备性/声明丢失（V17-K01）**：枚举口径统一为“artifacts 下 meta Kind∈{injection,hit-manifest,injection-use} ∪ content JSON 形态为 InjectionRecord/HitManifest/InjectionUse（meta-only/unknown 也纳入）”。逐 artifact 扫描：InjectionRecord 按 RecordID 是否在 journal prepared；HitManifest 按自身 SHA 是否出现在 prepared 的 HitManifestURI（**不按 RecordID 排除 HitManifest**）；由 HitManifest.RecordID 反查验证 InjectionRecord。**必须满足完备划分**：每个未引用 injection/hit artifact 恰好落入 `RecoveryManifest.Refs`（可重建 MemoryRef）或 `LostArtifacts`（Reason 枚举 `content_corrupt|content_missing|meta_missing|record_missing|dangling_hit|kind_unknown`）之一；每个 valid 未引用 InjectionUse 必须落入 `RecoveryManifest.Uses`（其内容必须可读；损坏/缺 meta 的 Use → rebaseline 拒绝、不写行）；出现无法分类或无法重建者 → rebaseline 拒绝、不写空 manifest/行、提示新 session/人工修复（不得把无法分类冒充 LostArtifact）。`RecoveryManifest`（`kind=memory-recovery-manifest`，正文 `{Version:1,Count int json:"count",Refs:[MemoryRef],Uses:[ArtifactRef],UseCount int json:"useCount",LostArtifacts:[{URI string json:"uri",SHA256 string json:"sha256",Bytes int64 json:"bytes",Kind string json:"kind",Mime string json:"mime",Reason string json:"reason"}]}`，无 SourceArtifacts/未知字段拒绝，安装前 A1 完整 Verify；`Count==len(RecoveryManifest.Refs)`、`UseCount==len(Uses)`、`RecoveredRefsCount==len(Refs)`；`Uses` 必须逐个完整 Verify且内容为 Version=1 InjectionUse，损坏/缺 meta → rebaseline 拒绝；`LostArtifacts` 不含 Use；）全量写入；**唯一空 manifest 谓词 = `len(Refs)==0 && len(Uses)==0 && len(LostArtifacts)==0`；Uses-only（如 Refs=0/Lost=0/Uses=1）必须写 manifest**（`Count=0,UseCount=1,RecoveredRefsCount=0`），不得省略；行前 crash 的 Uses-only 孤儿同样按非空 manifest 处理。`LostArtifacts` 只允许未被**已安装**旧权威 MemoryManifest/checkpoint 引用者；旧权威已安装损坏 ref → `--rebaseline --accept-loss` 必须拒绝、提示新 session/备份。事件行 `Rebaseline.LostArtifacts` 必须与 `RecoveryManifest.LostArtifacts` 深度相等，`Refs` 与 `LostArtifacts` 不相交；round-trip/unknown-field 拒绝冻结为 golden。`--accept-loss` 仅在 `UnprovenRanges` 非空或 `LostArtifacts` 非空时必需；不得记录虚假损失。
   - **声明丢失的收敛**：durable rebaseline 行的 `LostArtifacts` 是 **quarantine 声明与 ④/⑤ 豁免，不是物理删除授权**：正常启动不因这些 artifact 触发 ④/⑤；`RepairArtifacts`/GC 对其 content 与全部 meta use **永不自动删除**（只报告 warning）；后续同 bytes Put 补齐/恢复 meta→正常 Verify→prepared/attempted/install 全流程合法，且任何后续引用优先于旧 Lost 记录；后续新增其它 `(Kind,Mime)` use 也不受旧 Lost 影响；只有显式 `Store.Delete` 才删除 stateBase。若后续 `RecoveryManifest.Refs` 与旧 Lost 相交，以当前有效引用为准并保留，不按旧 Lost 删除。行字段统一为事件对象（**完整 JSON tags/版本冻结**）：`Rebaseline:{Version int json:"version", PrevMaxSeq int64 json:"prevMaxSeq", Gaps []Range json:"gaps,omitempty", CoveredThroughWatermark int64 json:"coveredThroughWatermark", UnprovenRanges []Range json:"unprovenRanges,omitempty", RecoveryManifest *ArtifactRef json:"recoveryManifest,omitempty", RecoveredRefsCount int json:"recoveredRefsCount", LostArtifacts []LostArtifact json:"lostArtifacts,omitempty", AcceptedLoss bool json:"acceptedLoss", Reason string json:"reason,omitempty"}`，其中 `Range{Start int64 json:"start", End int64 json:"end"}`、`LostArtifact{URI string json:"uri", SHA256 string json:"sha256", Bytes int64 json:"bytes", Kind string json:"kind", Mime string json:"mime", Reason string json:"reason"}`；`Applied:{Version int json:"version", RebaselineEventSeq int64 json:"rebaselineEventSeq", MemoryManifest ArtifactRef json:"memoryManifest", Watermark int64 json:"watermark"}`（事件行外层已有 `EventSeq, PrevEventSeq, InjectionSeq:0`）。`Version` 必须为 1；`RecoveredRefsCount==len(RecoveryManifest.Refs)`，`RecoveryManifest.Count==len(Refs)`；`Gaps` 按 Start 升序合并、非空、Start<=End；`RecoveryManifest` 为空时 `RecoveredRefsCount==0`；**仅两种 recovery 事件**必须恰有 `Rebaseline` 或 `Applied` 其一；普通 `prepared/attempted/completed/failed/voided` 必须二者皆无（出现任一即非法）；unknown field / 缺 Version / count 不符 → 拒绝；行字段完整 JSON tags 与七类事件 golden 冻结。**外层 row JSON tags 冻结**：`version, eventSeq, prevEventSeq, injectionSeq, event, requestID, requestOrdinal, durableTurnIndex, leaseID, runNonce, recordID, recordURI, hitManifestURI, useURI, useSHA, attempt, runID, timestamp, textHash, renderBudgetBytes, sentBodyBytes, sentBodySHA, hitOmittedCount, reason?(omitempty), rebaseline?(omitempty), applied?(omitempty)`；unknown/missing 拒绝，七类 golden 含普通事件无 rebaseline/applied。**唯一 JSON shape**：`injections.jsonl` 事件行可选 `Rebaseline` 或 `Applied`，不再平铺同名字段；七类事件 golden/round-trip 必测。`RecoveryManifest` durable 后写行；行前崩溃的孤儿 manifest 正常启动忽略/GC（若其 Refs 源 artifact 或 Uses 仍未被其它 durable ref 引用则正常启动仍因④/⑤ fail-closed，不 GC 源；只有空 triple manifest 或全部源已被引用的孤儿 manifest 可正常启动并 GC）。
   - **rebaseline 提升 allocator**：行 durable 后 `NextInjectionSeq=PrevMaxSeq+1`+fsync；失败返回可见错误（行仍有效，后续启动以 barrier 为准），不得从旧 allocator 取更低 Seq。
   - **安装/applied/收集**：① `MemoryLedgerManifest`（含所有未安装 rebaseline 的 `RecoveryManifest.Refs`+正常收集）A1 durable；② 含该 `MemoryManifestRef` 与新 watermark 的 `CompactionMessage`/checkpoint 原子安装到 session durable；③ 追加 `Applied{...}`+fsync。未安装=无匹配 applied；applied 失败停止新请求，恢复重放去重补写；**禁止 session 安装前写 applied**。`≤PrevMaxSeq` 在 `AcceptedLoss` 条件满足且 applied durable 后为 resolved barrier；gap 不逐 seq 查 journal；之后从 `max(prevWatermark,PrevMaxSeq)+1` 收集；`RecoveryManifest.Refs` 必须进完整 `MemoryLedgerManifest.Refs`。
   - **fresh/空 journal**：fresh 需 allocator 存在 `Next=1`、journal 缺失/零事件、watermark=0、无 MemoryRefs/Manifest、request-state 初始/缺失、**无未引用 injection/hit/Use artifact**；allocator 有效 Next=1 + 未引用 artifact（无 Use）→ fail-closed，`--rebaseline` PrevMax=0/next=1 必须成功；allocator 缺失/损坏 + artifact/Use → 拒绝并提示新 session。**首次崩溃分格（V21-K03）**：① Record/Hit Put 后、Use Put 前崩溃（无 Use）→ `--rebaseline` PrevMax=0/next=1（无需 accept-loss，不消耗 Seq）；② Use1 durable 后、prepared 前崩溃（无 journal）→ Use 消耗 Seq1，正常启动 fail-closed；`--rebaseline` 得 `PrevMax=1,Gaps=1..1,UnprovenRanges=1..1,Uses=[Use1],next=2`，无 `--accept-loss` 拒绝，带 `--accept-loss` 成功；③ prepared1 durable、allocator 更新前崩溃 → journalMax=1/Use1，无 Seq 空洞；恢复可先 void/barrier，PrevMax=1/next=2。未引用 RecoveryManifest 自身按孤儿 GC；非空孤儿 manifest 的源 artifact 仍按④处理。genesis 缺失：stateBase 不存在/空/仅 sidecar → 按 §3.18.5 lifecycle 共享→bootstrap lock→非破坏性 lease 检查→创建 genesis（不发布 allocator）→session lease→校验→写 allocator Next=1、保留通用文件、warning；有 journal/artifacts/watermark/checkpoint/request-state 非初始 → bootstrap lock 下 `injection-recover --migrate`（用与 rebaseline 相同的逐 artifact 准入：unprovenArtifact 需首 Put 例外或 `allocatorHigh/LastPrepared > journalMax`，且与已安装 checkpoint 覆盖判定一致；通过才写 `Next=nextSeq`；不通过 → 拒绝且**不发布 allocator**，提示 `--rebaseline`/新 session）；有历史注入且 allocator/LastPrepared 缺失时还必须 `useMax>journalMax`，否则拒绝（V20-K02）；不得猜。**rebaseline 后未写新 prepared 立即重启必须成功 next=PrevMax+1**。**legacy cache-only（无 genesis 的旧 injection-seq.json）**：只接受 `{Version:1,NextInjectionSeq:N>=1}` 且无未知字段；版本/字段无效视为 allocator 缺失/损坏（allocatorValid=false），不得覆盖原文件。`--migrate` 在 bootstrap lock 下 non-mutating 读取后，无 journal/artifact/watermark/checkpoint/request-state 且 N=1 → 创建 genesis→lease→写 allocator Next=1；N>1 且无任何注入痕迹 → 创建 genesis→lease→保留 N（warning，不重置为 1）；有任何痕迹 → 走同一逐 artifact 准入，通过才写 `Next=nextSeq`，失败拒绝且原 cache 字节不变；不存在独立 `request-keys` 或其它 seq 缓存文件。
   - **RequestOrdinal/尾部**：`RequestID=sha256(sessionID|durableTurnIndex|requestOrdinal|runNonce)`；runNonce 每次 run/lease 用 `crypto/rand` 取 128-bit（固定 16 bytes/32 lowercase hex 编码，测试可用固定随机源注入点；持久于 prepared/RunID；不同 run 不共享）；`request-state` 缺失从 `max(journal 最大 RequestOrdinal+1, requestStateNext 若幸存)` 重建并持久化；写失败中止 run。尾部 partial truncate；中间坏行/EventSeq 断裂 fail-closed（§6 声明新 session/人工修复）；每事件 fsync。
6. **Watermark、MemoryRefs、根 manifest 与有界 active 展示（V11-K02 / V12-K02）**：
   - watermark 只推进最大连续 resolved 前缀（attempted/completed/failed/voided 均 resolved；更小 prepared 阻断；rebaseline barrier 按第 5 条）；sticky everAttempted；收集按第 5 条含 RecoveredRefs；MemoryRefs 按 `(RecordID,TextHash,ArtifactSHA)` 去重并合并 HitManifest refs。预算口径：同 ExactText 只计一份文本 + **每个唯一 HitManifest 正文各计一份**；active 展示不删 refs（不再把 ExactText 按每个 HitManifest 重复渲染）。
   - **根 manifest 单一权威（V12-P2-2）**：每代完整 MemoryRefs 按 `(RecordID,TextHash,ArtifactSHA)` 写入不可变 `MemoryLedgerManifest` artifact（`kind=memory-manifest`，`{Version:1, Refs:[...全部...]}`），`CompactionMessage`/checkpoint 只持久化 `MemoryManifestRef{URI,SHA256,Bytes,Count}` + **有界展示 `MemoryRefs`（≤本代 active 展示行）** + `MemoryRefCount`；不再双写完整 refs。旧 checkpoint 无 manifest 时把旧 `MemoryRefs` 作为 legacy 全量读取并迁移生成 manifest；Count=manifest 总数。canonical 只取 manifest URI/hash/count + 有界显示 refs；旧 manifest 永不删除。
   - **active memory 有界算法（V12-K02 修正）**：`B=memoryBudgetChars`。先量实际 wrapper 字节 `W`；若有 refs，强制根 manifest 行 `M=len("[memory refs: <manifestURI> total=<N>]\n")`；**`W+M > B` → 永久 `ErrSummaryIncomplete`**（这是唯一永久预算错误）。令 `R=B-W-M`。先按排序尝试完整渲染：每个唯一 RecordID 的 ExactText 一次 + 每个唯一 HitManifest 正文一次；若全部总字节 ≤R，全部渲染；否则进入有界 fallback：按最新优先（或稳定排序）逐行 `[record=<RecordID> text=<TextHash> uri=<RecordURI>]`（根 manifest 已包含该 record 的全部 HitManifest SHA/bytes，行内不展开），可选 `[+K more memory items]` 预留行（放不下省略，根 manifest 行 total=N 已计数），逐行放入直到 R 耗尽，其余计入 K；若首行都放不下则 0 行。`actualMemory = W+M+itemsUsed+additionalUsed`，安装前按实际最终序列化 UTF-8 bytes 硬断言 `<=B`；超过只能是实现错误/永久失败。
   - `CompactionMessage`/checkpoint 持久化 watermark、`MemoryManifestRef`、有界 MemoryRefs、MemoryRefCount；checkpoint 只存短 untrusted 引用块，不把完整记忆正文写入指令区/`UserInstructionBlock.Verbatim`；模型经 URI resolver read；记忆永不进指令 ledger。artifact/manifest/索引永不删除（仅 §3.18.3 未引用孤儿清理）。fork/import 复制 artifacts/meta/manifests/genesis/journal/sidecars/request-state/权威 allocator `injection-seq.json`（不复制 lease），保留 Generation/Seq/watermark/next；URI 在新 stateBase 解析；冲突 fail-closed，不重编号；源删除后仍可读。
7. **摘要可见性/不可信**：附录命中为 untrusted data；`planSummaryRequest` 计入 C1；超预算按第 6 条有界展示；根 manifest URI 可解析；checkpoint 不写完整记忆正文进指令区。
8. **测试（含 V12 回归）**：同 ExactText 不同 hits 复用 RecordID/ArtifactSHA、`SentBodySHA`/`SentBodyBytes` 与实际发送一致、`renderMemoryBody` 限 5 hits/600 chars/总字节、memoryRefs 文本计一份 + 每 manifest 一份；两 RequestID 交错 voided；同文 voided 后新 key 可复用 RecordID；A1 空 store 首次 image Put 成功（verifyContent 不要求 meta）、完整 Verify、同 bytes 多 Kind/Mime 多 meta/并发 Put、半状态修复、各 rename/fsync 失败点；sentBody 单一 WrapSystemReminder、0/1/5 hits、600 bytes、UTF-8、maxBytes±1、ExactText raw≤256（包装后≤498）、ErrMemoryReminderTooLarge 跳过注入并继续 base、registry 不二次包装；**base-only（genesis，request-state absent/初始）→restart→first memory Seq=1；base-only→injection→restart 无需 rebaseline 且 next=Seq+1；10 base-only+2 injection→restart 成功；非初始 request-state/allocator 且 journal 缺失→fail-closed，不重用 Seq**；**image/instruction artifact→restart→first memory**；**prepared 失败有匹配行/partial/无匹配陈旧尾行/清理成功失败 × 当场/重启/下一 RequestKey**；attempted/voided 写失败中止；**rebaseline 矩阵（逐格 expected）：journalMax=5/watermark=8；allocatorNext=9（allocatorHigh=8）→ next=9 且无需 accept-loss；allocatorNext=11（allocatorHigh=10）→ PrevMax=10/next=11/UnprovenRanges=9..10，拒绝无 accept-loss；allocator/LastPreparedSeq 均缺失且有未引用 injection/hit artifact（journal 非空/空均测）→ fail-closed、拒绝并提示新 session；**首次崩溃分格：Record/Hit Put 后 Use 前（allocator Next=1 无 Use）→ rebaseline PrevMax=0/next=1 成功；Use1 后 prepared 前 → 正常启动 fail-closed，rebaseline 无 accept-loss 拒绝、带 accept-loss 得 PrevMax=1/Gaps=1..1/UnprovenRanges=1..1/Uses=[Use1]/next=2；prepared1 后 allocator 前 → journal1/Use1 无空洞、PrevMax=1/next=2**；未被 journal 引用的 artifact 即使 journal 非空且 allocator/request-state 丢失→正常启动 fail-closed；tail-loss 普通启动 fail-closed、`--rebaseline` 后立即重启（未写新 prepared）必须成功、首个 prepared、再次重启、连续两次 rebaseline；同 RecordID 多 Seq/多 HitManifest 且已有 journal 引用 → 逐 artifact 恢复不漏 Hn、无 Seq 重用；accept-loss 只记录真实 UnprovenRanges/LostArtifacts；RecoveredRefs 强制纳入下一次 MemoryLedgerManifest.Refs；applied 在 session install 之后写，逐点 crash（manifest/applied/session）后二次压缩保留全部 refs；RecoveredRefs>inline 展示上限；watermark 终止推进；空 journal+任意 injection/hit artifact→fail-closed 不 GC（未引用 RecoveryManifest 按孤儿 GC）；`--migrate` 空 stateBase/仅 sidecar/genesis 缺失/损坏 genesis；损坏旧权威 manifest ref 时 `--accept-loss` 拒绝；RecoveryManifest 在 rebaseline 行前崩溃：空 manifest 或源 artifact 已被其它 durable ref 引用 → 正常启动忽略/GC；非空 manifest 且源 artifact 未引用 → 正常启动仍因④ fail-closed、重跑 rebaseline 成功；内容不同重跑幂等/GC；recovery 命令无 lease → busy 不写；bootstrap lock：空 stateBase/仅 sidecar/genesis 缺失/损坏 × 活跃 lease/竞争 → 唯一成功或 busy 且受保护字节不变；seqProven 负例：步骤① MemoryManifest durable、session 未安装 + journal/allocator/request-state 丢失 → migrate/rebaseline 拒绝、不从 1 猜；旧 installedWatermark=5 + 新 Seq=6 artifact（未被已安装 M0 覆盖）+ journal6/allocator/request-state 丢失 × 有/无孤儿 M1 → migrate/rebaseline 拒绝且不发布 allocator/Next；allocatorHigh=journalMax 但存在 unproven artifact → 拒绝；allocatorHigh>journalMax 正例进入 PrevMax 并要求必要 accept-loss；已安装 manifest 成员**不得单独作为 Seq 证明**（仅内容/retention）；valid Use 覆盖的正例恢复；首次 Put 例外 Next=1；**V20-K02 强制负例：M0(W=5) 已含 X/H→Seq6 合法复用 X/H 并写 Use6→journal6/allocator/request-state 丢失但 Use6 幸存→正常启动 fail-closed、migrate/rebaseline 不得发布 Next=6（PrevMax≥6、next≥7、必要 accept-loss）；恢复为旧有效 allocator high=5 快照 + Use6 → 不得 Next=6；Use6 丢失但 allocator/LastPrepared 缺失→migrate/rebaseline 拒绝且不发布 allocator（不从旧 manifest 推导 Next=6）；**Use6 与 journal6/allocator/request 同时恢复到一致旧快照（high=5/LastPrepared=5）→本地不可区分，属于 §6 声明的威胁模型外限制，不写虚假拒绝断言；测试只验证旧快照+Use6 幸存路径必须检测**；同 Record 不同 HitManifest、同 HitManifest 不同 Record、多个 Seq 共用同一组 X/H；损坏/缺 meta Use 拒绝恢复；未引用 valid Use 可 rebaseline 入 RecoveryManifest.Uses，UseCount/len 校验**；migrate 拒绝后重跑仍拒绝且字节不变；LostArtifacts（content 损坏+meta 完好/仅 meta/dangling HitManifest）行 durable 后重启必须正常启动、Repair/GC **不得自动删除 content 或任何 meta（quarantine 只报告）**、不 fail-closed；**Lost 行 durable→删除失败→同 bytes Put 修复→prepared/attempted/install→Repair/GC 必须保留全部新 refs；Lost 后新增第二 Kind/Mime→清理不得影响第二 use；旧 Lost 与后续 RecoveryManifest.Refs 相交时保留当前有效引用；逐点注入 content/meta 删除失败、重启、二次清理**；扫描无法分类 → rebaseline 拒绝且不写行；migrate/rebaseline 的 `Next=nextSeq` 必 > 所有 PrevMaxSeq；运行时不产生 ≤PrevMaxSeq 的新 Seq；request-state 丢失/交叉 run 下 runNonce 不产生 RequestID 碰撞；条件④ 引用旧 MemoryManifest/checkpoint/sidecar/RecoveryManifest 时不再误报**；活跃 LeaseID 不 recovered/void；失租不写 failed；busy 中止；allocator（injection-seq.json）领先/落后/损坏）；lease 续租失败 cancel；**20/100/1000 refs 与 10/100 HitManifest：wrapper 非空、manifest 行、cap=1365/680、UTF-8 多字节、0 条/additional 省略、actualMemory<=B 且 actualInstr<=B、根 manifest Verify、全部旧条目可读、PrefixHash 稳定**；fork/import/源删除；两次 compact；checkpoint 无完整记忆正文；并发 busy；**event/RecoveryManifest/range golden：Version=1/tags/unknown-field 拒绝、Rebaseline/Applied 互斥、LostArtifacts 与 manifest 深相等且 Refs 不相交、RecoveredRefsCount=Count=len(Refs)；Gaps=6..8,W=7→Unproven=8..8、空/跨 barrier/排序合并；range 裁切非法拒绝；stale lease 替换、扫描超 TTL/失租时 allocator+journal+request-state+artifact 字节快照不变；scan 达 200000/4GiB/120s 上限 fail-closed 且不写**；**legacy cache-only（无 genesis/N=1/N>1/损坏/未知字段/活跃 lease）迁移；Generation 初值 1/缺失拒绝/fork 保留；坏 meta 未引用可修复、被引用 fail-closed；裸 URI 多 non-image read 与多 image view_image golden；stale `.forking` 以真实 OS lock 是否持有为准（活锁保留、死锁清理，不以过期/pid 误删）；OmittedRange 旧别名拒绝、canonical round-trip；Hit 超 600B 显式 `…[truncated]` 且 HitOmittedCount 进 prepared 审计；`[+K hits omitted]` 仅在预算内时进入实际 sentBody/SHA 断言；旧 Summary 与新 Digest 冲突拒绝、仅旧 Summary 归一；condense 有界摘录 4096 边界/marker 常量**；**Use 全量 JSON tags/Version/Seq>=1/URI/TextHash/Attempt/unknown-field golden；MaxArtifactBytes=64MiB 与 MaxManifestBytes=16MiB 边界 ±1、恶意 Count 不预分配、流式 ctx cancel；七类 event row 完整 JSON tags golden（普通五类无 rebaseline/applied，recovery 两类恰一）**；**Hydration 身份/分页 golden：Incarnation 错、SnapshotHash/ActiveLeaf 错、空历史/分页缺页/重复页、Entries 全树 vs ActivePath、远程 public wire display-only 永远拒绝 Hydrate；**V22/V23：ProjectedHistory 及其消息直接 json.Marshal 必返回 ErrWireProjectionNotDurable（含 wire→agentcore→再次 JSON→compact/save 路径）；HydrateFromDurable 必须传稳定 DurableSnapshot：非空 Manifest/Refs/MemoryManifest、非零 InjectionWatermark/MemoryRefCount/Coverage/DigestOmitted、完整 thinking replay 字段、ToolResult Details、多 checkpoint、分页/缺页/重复/错 session/snapshot/leaf/revision/digest 均 fail-closed，正确水合返回完整 durable 深拷贝并再次 save/compact 逐字段相等；live event 路径不可当历史水合**；Digest 冲突经 RenderChecked/NoteChecked/IsEmptyChecked/toWire/compact 返回 typed error，不返回空**；**V21：Uses-only RecoveryManifest（Refs=0/Lost=0/Uses=1）必须写 manifest、Count=0/UseCount=1、行前 crash/行后重启/二次 rebaseline；所有 Store JSONL writer×Delete/GC/Fork 两 Store/两进程竞争；Repair/GC 对 valid/corrupt/meta-missing Use 一律保留；case③ 仅删自有新 Use 且 prepared 未 durable、全引用图无引用；v4 独立根：旧 HEAD 不寻址/不覆写 v4（字节不变，只可能操作 legacy）、v1/v2/v3 迁移、v4 全字段 round-trip、降级拒绝；non-empty Manifest/Refs/MemoryManifest 经 hostwire Projection 后 compact/rebuild/install 必须 typed error，HydrateFromDurable 成功或缺失 fail-closed；Digest 冲突在 Render/toWire/canonical 返回 typed error**；**V20-K01：无 JSONL 活跃首 turn+共享 lifecycle 锁→GC 保留；GC 检查后立即发布 JSONL/Fork/Import 的跨进程竞争（两个 Store/两个进程）不产生悬空 refs；Import 复制中/JSONL 前崩溃→死 `.copying` 清理；Fork 复制超 TTL 但活进程持排他锁→GC 不删；遗留 `.forking` 活锁保留/死锁清理；源活跃 Fork/Import busy；`Store.Delete` 与 GC 竞争；core 首 turn 崩溃无 JSONL durable state 只报告不删**；**V20-K02：每次 prepared 前 Use Put+Verify+fsync；同 Record/H 多 Seq 的 Use 唯一；Use 损坏/缺失拒绝；Use6 幸存/丢失及旧 allocator 快照复现**；**V20-K03：不经过 JSON 的 direct construction→hostwire→agentcore→Render/compact；旧 reader 双写可读；冲突拒绝；wire 无 Manifest 时 durable 重新水合/缺失 fail-closed**。

### 3.19 M3：Dream entry/part 级 cursor、崩溃恢复 WAL 与 active branch

**问题**：v5 的 DreamOp plan 含 LLM 输出却在 LLM 后才持久化（crash 窗口重调 LLM 不可免）；cursor 与 op done 跨两文件不原子；允许删除 done op 后状态损坏无法恢复 Deletes/幂等键；LoadPath 三返回未适配；quarantine 可读性。

**设计（v6 修订）**

1. **SessionSource**：适配真实 `Store.LoadPath(id) (SessionHeader, []Entry, error)`（明确 adapter 或接口采用三返回）；`EntryHash = sha256(canonical(entry.Message)+entry.ID)`（canonical 同 C3 projection，版本化）。旧 `Load` 仅统计/迁移。
2. **Cursor/分块**：`SessionCursor{SessionID, LeafID, EntryID, EntryHash, ByteOffset, PartIndex}`；ByteOffset UTF-8/内容块边界；旧全局 LastRunAt 仅迁移 high-water；pending 队列独立于全局时间，批次 HighWater=now、公平轮转限额。Entry 按 `dreamChunkBudget`（≤20K/24K 保守换算）切 `EntryChunk{EntryID,EntryHash,PartIndex,TotalParts,ByteOffset,EndOffset,Text,Hash}`，chunk 装箱不超预算，render `[entry id part k/n]`。
3. **崩溃恢复协议（修复 V5-K05/V5-05，唯一且诚实）**：
   - **阶段 1（LLM 前）**：持久化 `DreamOp{OpID=sha256(sessionID|entryID|entryHash|byteOffset|endOffset|textHash), SessionID, EntryID, EntryHash, ByteOffset, EndOffset, State:"pending_llm"}` 到 `dream-ops/<OpID>.json`（原子写+fsync），然后调用 LLM。此时无任何 memory 副作用。
   - **阶段 2（LLM 后、apply 前）**：收到 LLM 响应后立刻把原始结果/解析出的 `DeterministicPlan`（NewEntries/Deletes/Reconcile 目标与内容哈希）写入同一 DreamOp（State:"plan_ready"，原子写+fsync）。**若 crash 发生在阶段 1 与阶段 2 之间（LLM 已返回但结果未落盘）**：允许重调 LLM一次（at-least-once 仅限此窗口），且保证此前没有 memory 副作用；不宣称任意 crash-after-LLM 都绝不重调。**plan_ready 之后恢复绝不再调用 LLM**。
   - **阶段 3（幂等 apply）**：按 plan 写入 memory；target 文件名/内容哈希/OpID 确定性；每步完成在 DreamOp 的 `AppliedSteps` 原子更新+fsync；重复执行时若目标内容哈希匹配则跳过；Delete 按 op manifest 记录/执行，目标不存在但未记录删除时按计划执行，不靠“目标不存在”推断完成。
   - **阶段 4（提交）**：`dream-state.json`（单一原子写 temp+fsync+rename）中包含 `cursor` 与 `AppliedOps map[OpID]AppliedRecord`（记录 EntryID/ByteOffset/EndOffset/NewEntries/Deletes/Reconcile 与结果哈希）。**DreamOp 文件在 done 后永不删除**（至少保留完整 applied 记录；清理留待后续独立归档协议）；done 标记也写入 DreamOp。
   - **恢复顺序**：扫描所有 DreamOp + 读取 state；若 state 损坏/缺失，则从 DreamOp 的 done/applied 记录重建 AppliedOps 与 cursor（包括 Deletes 的 OpID），再结合 active path 验证；若 cursor 落后于已 done op，则按 done 记录补齐 cursor，不重新 apply；若 op 为 plan_ready/applying，则按 AppliedSteps 继续。状态损坏不会导致重调 LLM 或重写已 done 的 Deletes。若 DreamOp 本身损坏，quarantine 到可读报告并不推进越过未处理数据/需人工；不猜。
   - 阶段 1/2 的 pending op 若超时/失败，标 failed/quarantine 报告，不静默越过。
4. **Quarantine/重置（V4-10）**：无法解析/二进制/损坏 entry（非大小问题）写可读 quarantine record（entry id/hash/reason/byte range）到 dream state/report 与用户可见输出，cursor 前进到下一 entry；大小问题一律分块不 quarantine。状态损坏时按第 3 条从 DreamOp 重建，不丢幂等键；无法重建则 fail-closed 报告，不重调 LLM；另写 warning。
5. **Rewind/Fork**：cursor 不在 active path/hash 不符：计算 LCA/保守 path 起点，用 AppliedOps/OpID 去重已处理 chunk，更新 LeafID；dry-run/error/取消不推进。
6. **测试**：crash-after-pending-LLM-before-plan-WAL（重启可重调 LLM，但无 memory 副作用）；crash-after-plan-WAL-before-apply（不重调 LLM）；crash-after-partial-NewEntries（幂等恢复不重写）；crash-after-all-memory-writes-before-state-commit（Apply 步骤/目标哈希恢复，最终 cursor 正确）；**只含 Deletes 的 done op + state 损坏**（DreamOp 保留，重建 AppliedOps/cursor，不重调不重删）；done 后 state 损坏重建；op 损坏 quarantine；entry>24K 多批不重不漏；LoadPath adapter；rewind/fork；dry-run/error；公平轮转；abandoned branch 不进入 transcript。

### 3.20 M2：真实 provider 验证矩阵

- 使用环境凭据（不写仓库/报告）对 `kimi-coding` (`k3.1-pro`) 与 `minimax` (`MiniMax-M4`) 做真实多轮，并补 OpenAI Responses（若可用）矩阵：
  1. thinking 返回落到 `ThinkingContent`，多轮 tool call/result 后回放；
  2. Anthropic signed / unsigned fallback / aborted thinking-only / clean EOF 无 finish reason；
  3. usage/cache token、max_tokens/effort/adaptive thinking；
  4. **Responses 矩阵**：`store:true/false` × `include` 开/关 × 换 key/org/model × 跨 provider，验证 id-only/encrypted/明文 fallback、400 反应式剥离与持久禁用；`response.incomplete/failed`；
  5. 结果脱敏写 `/tmp/pigo-spec-reports/` 并更新能力表；网络/凭据不可用则明确标为“协议验收未完成”，不以离线 shape 测试冒充。

## 4. 实施顺序、文档与门禁

1. **文档审核**：本 SPEC v29 必须经 Kimi K3.1 Pro 与 MiniMax-M4 独立对抗性复审，输出显式 PASS/REJECT 与逐条意见；任何 P0/P1 阻塞必须修订并复审直到 PASS。之前禁止改生产代码。
2. **实现批次**（审核通过后）：
   - **Phase 0（基础 + 数学 spike）**：A1 ArtifactStore（session state dir、**genesis 严格 no-replace 写入器 + 目录 fsync 顺序测试**、agentcore 类型、不可变单记录+meta 耐久/半状态修复、只读/可写 ExtraRoots 拆分、Fork/ImportWithSource/清理）；`ResolvedBudget`（含 MaxInputTokens、rawWindow=0+MaxInput 组合、未知窗口、FitInputTokens、摘要/响应预留区分、compact 模板 fixed≤1024 断言）与 `ResolvedSummaryOutputCap` 纯函数/真值表；C1 预算/contentBudget/模板双侧门禁（standard/compact 真实输出形状与解析器）+ staging 纯函数 + expected manifest 与 `auditCoverage`；C3 canonical v1 + golden（含 Details/附件/Origin/null/RawMessage）；锁定公式与失败分类。
   - **批次 A（P0 丢失修复）**：C4（merge/TerminalVerified/clean EOF/provider 门禁/error assistant 保留）→ C3（lineage/legacy/fork 稳定 hash）→ C10（请求副本/归档/sidecar/`/images`）→ C1 接线（standard/compact 输出契约+双侧门禁/图片 external omission/staging/oversized 摘录上界）→ C2/C15/C16 ResolvedBudget → M1（不可变 injection + 双序号 append-only 索引 + genesis/rebaseline 恢复 + 连续 resolved watermark）。
   - **批次 B（P1 保真/可恢复）**：C5（单记录不可变 instruction artifacts/跨代 refs）→ C6（图片/manifest）→ C7（ReplayScope/account/400 回退）→ C8 → C9（header cap/unsaved 行为）→ C11（原子 cut/tail trim/Fit）→ C14（真实 timestamp/ResponseMeta/失败 epoch）→ M3（pending_llm → plan_ready WAL + 单文件 state/cursor/AppliedOps + 保留 done DreamOp）。
   - **批次 C（P2/验证）**：C12 → C13 → M2 真实 provider 矩阵（store×include×key/org/model、clean EOF 等）。
   - 每个条目自带回归测试；禁止削弱既有断言；禁止修改 `tasks/spec-acp-osc.md`、已提交验收行、`go.mod`。
3. **命令/门禁接线（N-07/V4-07/V4-04）**：
   - `/images status|off|on` 与 `/unsaved status|discard|retry` 注册到 REPL/TUI 共享 prompt registry；`artifact:<64hex>` URI 解析器接入 read/view_image；README 文档与测试；
   - `/rebuild --accept-legacy` 解析与 agenthost `commands.go` 的 `restEmptyOnly` gate 放宽（仅允许该 flag），REPL/TUI/headless 一致，测试非法参数仍拒绝；
   - ExtraRoots 拆分为 `ReadOnlyExtraRoots`（read/view_image）与 `WritableExtraRoots`（write/edit），覆盖 top-level/goroutine sub-agent/process sub-agent/agenthost 四个装配点；加入 `Lstat`/`EvalSymlinks` 防符号链接；测试 write/edit 不能写 stateBase；
   - `Import`/`ImportWithSource` 同机复制整个 stateBase（含 sidecars/journal/manifests/genesis）并原子回滚；纯 JSONL 跨机器含 refs 显式拒绝；Fork 复制 state、sidecars、journal 与 genesis（保留 URI/Generation/Seq/watermark，nextSeq=max+1；无路径重写）；
   - session 删除/清理路径删除 `<sessionStateDir>`；`Store.Delete` 幂等清理 state；fork/import/PIGO_HOME 迁移后 URI 解析与 PrefixHash 稳定；
   - C9 `ErrSessionEntryTooLarge` 向上传播并在 CLI 可见，turn 标记 unsaved，旧文件不变；driver 保存 last-persisted 快照，`/unsaved` 协议处理丢弃/重试。
   - 新增 `pigo session injection-recover --migrate [--repair-genesis]|--rebaseline [--accept-loss]`（非日常路径，故障/legacy 恢复用）：CLI/README/测试接线；`--migrate` 处理 genesis 缺失/legacy cache-only；所有恢复命令先取 lifecycle 共享锁，再按需 bootstrap lock，最后 session lease（统一 lifecycle→bootstrap→lease；全程持锁续租；拿不到即 busy 且不改任何字节）；`--rebaseline` 缺 genesis 先错误提示 migrate；`--rebaseline` 按 §3.18.5 写带 Gaps/UnprovenRanges/RecoveryManifest/LostArtifacts/AcceptedLoss 的 rebaseline 行；无 `--accept-loss` 时对 UnprovenRanges 非空或 LostArtifacts 非空拒绝，旧权威 MemoryManifest/checkpoint 引用的损坏 artifact 无论如何拒绝并提示新 session/备份。
4. **文档同步（DR-N04/N-08/N-10）**：
   - `README.md`（中文，用户契约）：新字段、`/images`、artifact/state 目录与只读 ExtraRoots、legacy checkpoint `--accept-legacy`/`/compact`、memory scope 与 untrusted 语义、ResolvedBudget/小窗口（<4096 禁用/无法压缩）与 warning、import 跨机器限制、`pigo session injection-recover --migrate [--repair-genesis]|--rebaseline [--accept-loss]` 故障/legacy 恢复与降级模式限制；
   - `config.toml.example` / `docs/architecture.md` / `docs/harness-capability-matrix.md` / `internal/cli/config/reference.go` 对应配置；
   - `CHANGELOG.md`（英文）记录行为变化与兼容性；
   - session/checkpoint/event/artifact schema 说明（新字段均 omitempty/向后兼容；`CompactionMessage` 新字段与 `UserInstructionBlock.Refs`、`ThinkingContent` 字段、`AbnormalToolResult` 附件字段）；README/§6 标注小窗口限制。
5. **新增静默丢弃自查清单**：PR 逐项确认无新增 `continue`/覆盖/截断路径；每个有损操作必须有 `OmittedRange` + 可读不可变 artifact/journal ref + 用户可见声明 + resume/fork 后仍可读；`validateCompactionPartition` 与 `auditCoverage` 不允许 renderer 自证；测试覆盖 inline 与 file checkpoint、压缩两次、fork/import、resume、ctx cancel、消息中途失败回滚、崩溃恢复。
6. **门禁**：
   - `gofmt -l internal cmd agent`
   - `go build ./...`
   - `go vet ./...`
   - `git diff --check`
   - `GOOS=windows go vet ./...`
   - `bash .github/scripts/selftest.sh`
   - `go test -race -count=1 ./...`
   - 关键包 `-count=5/10` 复跑；所有单测 hermetic（`t.TempDir()`、`t.Setenv("PIGO_HOME", ...)`、无真实网络）。
7. **独立验收**：实现后由 Kimi K3.1 Pro / MiniMax-M4 对实际 diff 做对抗性复核，报告保存 `/tmp/pigo-spec-reports/`；未通过不得提交最终实现。

## 5. 对抗性审核记录

### 5.1 第一轮：代码审计（已完成）

- **Kimi K3.1 Pro**：REJECT；报告 `/tmp/pigo-spec-reports/adversarial-kimi.md`。关键发现：P0-1 超预算裁剪却宣称覆盖、P0-2 partial thinking 丢弃、P0-3 checkpoint 分支错配、P1-1 directive ledger 丢失、P1-2 Responses 多 item/元数据、P1-3 orphan tool result、P1-4 16MiB 行限制、P1-5 memory reminder 去重、P1-6 图片历史永久删除、P1-7 固定 2000 裁剪、P2-1 dream cursor/branch、P2-2 checkpoint TypeFree/无 scope。
- **MiniMax-M4**：REJECT；报告 `/tmp/pigo-spec-reports/adversarial-minimax.md`。关键发现：P1-01 压缩裁剪、P1-02 16MiB、P2-03 ledger、P2-04 partial thinking、P2-05 checkpoint 血缘、P2-06/07 Responses、P2-08 预算固定、P2-09 cut point 0 条、P2-10 orphan tool result、P2-11 transcript 标识、P3-12 no-op 事件、P3-13 Anthropic 未知块、P3-14 ephemeral memory、P3-15 无签名 thinking、P3-16 过期 usage。

### 5.2 第二轮：SPEC v2 设计审核（已完成，REJECT）

- **Kimi K3.1 Pro**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-kimi.md`。1 个 P0、12 个 P1 阻塞问题：DR-K01 recovered error 删除 partial thinking；DR-K02 未知窗口无界/请求预算未计入 wrapper；DR-K03 递归/逐块无调用上限与收敛；DR-K04 终态/来源/块完整判断不足；DR-K05 refs 无填充/round-trip/失败原子性；DR-K06 图片无 durable ref；DR-K07 漏 file-ops 6000 截断；DR-K08 Responses 元数据模型/跨 provider；DR-K09 C9 读写 cap 仍不对称；DR-K10 C11/C15 无可用 postcondition；DR-K11 C14 漏 custom trigger/host usage；DR-K12 M1 仅 path/hash 不保实际约束；DR-K13 M3 单 session 超预算未定义。非阻塞 DR-N01..N04。
- **MiniMax-M4**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-minimax.md`。12 项 P0/P1：D-01 C1 滚动无尺寸控制/活锁；D-02 coverage 自证/无降级出路；D-03 C3 hash 不稳定/空上下文判死/legacy 迁移；D-04 C8 插入破坏邻接；D-05 C7 无 provider 作用域/include；D-06 C4 final 早退/thinking-only；D-07 C11 不缩小；D-08 C15 绕过路径；D-09 C14 UsageStale 矛盾；D-10 C10 毒图片无持久出路；D-11 M1 多 scope/预算/分类冲突；D-12 C9 不变量未成立；以及 D-13..D-20。
- 两轮均要求：修改文档并补齐可判定断言后**重新独立设计审核**；通过前禁止改生产代码。

### 5.3 本稿 v3 对 v2 审核意见的处置表（供复审核对）

| 审核项 | v3 处置（§） |
|---|---|
| Kimi DR-K01 P0 / MiniMax D-06 | C4 §3.5：合并 final/partial；recover 不再删除非空失败 assistant；先 journal/persist；三 wire thinking-only 安全编码；C4 `TerminalVerified`/来源门禁（v3 历史表述中的 isCompleteAssistant 已由显式字段替代，见 v5 §3.5） |
| Kimi DR-K02/K03 / MiniMax D-01/D-02 | C1 §3.2：未知窗口 32K；最终 prompt 字节/token 双预算；逐块重算；每块输出上限与 prior 有界收敛（深度≤2、严格缩短）；64 调用/48 块/字节上限；永久错误分类；coverage 基于实际 Prompt spans；前缀摘要不丢；artifact omission 显式 OmittedRange；无 ref 不省略 |
| Kimi DR-K04 | C4 §3.5：decoder 显式 terminal/content_block_stop；EOF 生成 aborted/error；ThinkingContent 保存 Complete/SourceProvider；仅同来源完整 signed block 原样回放；否则 text fallback |
| Kimi DR-K05 / MiniMax D-03/D-18 | C3 §3.4 + C5 §3.6 + A1：版本化 frozen canonical hash、排除新字段；空上下文保持接受；leading in-context 优先；legacy 显式拒绝 + `--accept-legacy`/`/compact`；不静默 fallback/覆盖；指令全量 A1 归档、refs 进 frontmatter/parser、inline/file round-trip、归档失败保留全文或拒绝、最新超长显式截断+ref |
| Kimi DR-K06 | C6 §3.7：图片压缩前 A1 归档、marker 带 path/hash、checkpoint 附件 manifest、ExtraRoots 可 view_image/read；归档失败不摘要省略/报错 |
| Kimi DR-K07 / MiniMax D-13 | C2 §3.3：移除固定 2000/6000 生产截断；唯一 soft/hard min 链；modified/read-only 分级清单预算；完整文件清单 A1 manifest + checkpoint ref；digest 缩放 |
| Kimi DR-K08 / MiniMax D-05 | C7 §3.8：provider capability 驱动 include/store 与 reasoning style；按 output_index/id 保存有序 parts/id/encrypted/complete/source；delta 按 item 路由；终态 map 补齐；跨 provider/非完整丢弃 id/密文走 fallback |
| Kimi DR-K09 / MiniMax D-12 | C9 §3.10：单一 `maxSessionLineBytes=64MiB` 读写共用；所有写路径原子 rename 前预检；>16MiB 往返、>cap 拒绝且旧文件不变；append O(n) 与内存评估 |
| Kimi DR-K10 / MiniMax D-07/D-08 | C11 §3.12 + C15 §3.16 + C16 §3.17：三段式 cut/裁剪/cut-at-end；A1 artifact 裁剪与 OmittedRange；fitBudget 安装门禁；BudgetExhausted 防循环；ScaleSettingsForBudget 单一函数覆盖全部构造点；reserve/keepRecent/trigger 安全钳制 + warning；overhead 可选扣除 |
| Kimi DR-K11 / MiniMax D-09 | C14 §3.15：不新增 schema，按 CompactionMessage.Timestamp 推导 fresh usage；所有触发/估算/UI 统一；成本/缓存报表保留真实 usage；测试 custom policy/host/resume |
| Kimi DR-K12 / MiniMax D-11 / P3-14 | M1 §3.18：去掉 lastBody 去重；最近 N 轮+anchor query；`SearchOptions.Scopes` 单 SQL 多 scope（global/project/session，cc 仅匹配当前项目）；TodoReminders 注入 scope；checkpoint/instructions 分类+强制重索引+自动召回降权；记忆命中快照 A1 + 摘要独立预算 + checkpoint MemoryRefs + 不可信分隔 |
| Kimi DR-K13 / MiniMax D-17 | M3 §3.19：per-session entry 级 cursor（LeafID/hash/index）、active LoadPath、LCA/重置、entry 粒度装箱只推进实际成功项、pending 队列独立于全局时间、公平分批、dry-run/error 不推进 |
| MiniMax D-04 | C8 §3.9：orphan 延迟到 pending 清空/flush 后安全边界插入；provenance 标注 untrusted；Origin 过滤（指令/记忆）；三 wire 编码测试；空消息诊断 |
| MiniMax D-10 | C10 §3.11：请求副本降级 + A1 归档 + 会话级 suppressed-images sidecar + `/images status/off/on` 逃生口；AbnormalToolResult 携带 Attachments/OriginalContentRef；通用错误不自动抑制；resume 后仍生效 |
| MiniMax D-15 / P3-12 | C12 §3.13：复用现有 CompactionEvent 字段发 Retrying=false 终态 no-op，不新增 ACP schema；前端结束 compacting |
| MiniMax D-16 / P3-13 | C13 §3.14：未知 block 隔离占位+诊断；占位不进 ledger；redacted data 空防护 |
| MiniMax D-14 | C1 §3.2：片段带 `[message #i part k/n]`；chunk/调用上限与 artifact omission/前缀策略限制漂移 |
| MiniMax D-19 | C16 §3.17：可选 OverheadTokens 扣除 system prompt/tool schema；未提供时声明已知近似 |
| MiniMax D-20 / Kimi DR-N04 | §4：文档同步（README/config/architecture/capability/CHANGELOG/schema）、新增静默丢弃自查清单、测试门禁与批次调整（M3 在 P1） |
| Kimi DR-N01 | C3 §3.4：PrefixHashVersion、canonical 冻结、排除字段、迁移/显式确认、leading/empty 矩阵 |
| Kimi DR-N02 | M1 §3.18：Reconcile 分类器版本/类型变化强制更新，测试旧 TypeFree checkpoint |
| Kimi DR-N03 | C8 §3.9：provenance 明确 untrusted data not instructions；预算/摘要测试 |

### 5.4 第三轮：SPEC v3 设计复审（已完成，REJECT）

- **Kimi K3.1 Pro**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v3-kimi.md`。2 个 P0、10 个 P1：V3-K01 C11 forward cut 可折掉未覆盖 tail；V3-K02 C1 coverage 缺独立 expected 全量差集（P0）；V3-K03 预算公式/modelCap=0/outCap/overhead trigger；V3-K04 A1 类型依赖/相对路径/fork refs；V3-K05 canonical 漏 Origin；V3-K06 C5 跨两代 refs 丢失；V3-K07 C7 缺 store/账号/模型 replay scope；V3-K08 C9 漏 header cap；V3-K09 C10 误持久抑制与 A1 不可用无逃生口；V3-K10 C14 timestamp 生产前提/ResponseMeta；V3-K11 M1 跨 run 注入账本；V3-K12 M3 oversized entry。非阻塞 N-01..N-11。
- **MiniMax-M4**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v3-minimax.md`。3 项 P1：V3-01 A1 挂 memory 导致禁用 memory 时含图会话无法压缩/无逃生口；V3-02 前缀摘要 × C11 KeptZero/第 k 块失败组合静默丢失；V3-03 C7 缺 store/账号/模型作用域与 400 反应式回退；非阻塞 N-01..N-11。
- 说明（N-08）：§5.3 表中关于 C1 独立 coverage、M1 跨 run 命中闭环的措辞在 v3 复审时被认定夸大，已在本轮 v4 方案与下表实质修订。

### 5.5 本稿 v4 对 v3 复审意见的处置表

| 审核项 | v4 处置（§） |
|---|---|
| V3-K01 P0 / V3-02 | C1 §3.2.6/3.2.7 + C11 §3.12：`PlannedCut` 预选，摘要后禁止 forward cut；`FinalCut=EffectiveCut`；前缀模式禁止 KeptZero；KeptZero 仅全量独立 coverage 审计通过；C1 第 k≥2 块失败先前缀安装否则永久错误；`ErrCompactedContextStillTooLarge` 入永久分类；安装前分区校验 |
| V3-K02 P0 | C1 §3.2.5：renderer 外独立 `expectedManifest`（segment/字节/SHA）；`auditCoverage` 全量差集（covered ∪ 有效 omission ∪ retained），拒绝整段无 span、重复/重叠/越界/未知/伪造 omission/错误边界；`Complete` 只由审计产生 |
| V3-K03 / N-01 / N-09 | C2 §3.3 + C15 §3.16 + C16 §3.17：统一 `ResolvedBudget`/`ResolvedSummaryOutputCap`；modelCap=0 不参与 min；available<256 报错；`soft<=hard<=modelCap`；effective<4096 disabled+warning；reserve/trigger 区间非空；`DecideCompact`/policy 使用 resolved trigger/effective，含 overhead；常量命名统一 |
| V3-K04 / V3-01 | A1 §3.1 + C6 §3.7：A1 移到 session state dir（与 memory 解耦）；`ArtifactRef` 等放 agentcore leaf、store 上层；RelPath+hash 权威；fork 复制重写 + ImportWithSource/纯 JSONL 显式拒绝（v4 复审后 v5 补全）；只读 ExtraRoots 装配点与 Lstat；A1 不可用矩阵与测试 |
| V3-K05 / N-10 | C3 §3.4：canonical 显式枚举各消息/块/Compaction 字段并纳入 `Origin`、StopReason、refs hash/omission hash；排除易变字段/绝对路径；nil/empty/RawMessage/UseNumber 规则与 golden；Origin 差异负例 |
| V3-K06 | C5 §3.6：`Refs = stableDedupeMerge(prev.Refs, newRefs)` 与 digest 无关；附件/omission/memory refs 同步链式继承；安装前校验 ref 可解析 |
| V3-K07 / V3-03 | C7 §3.8：`ReplayScope{protocol,provider,baseURLHash,model,accountBinding,storeMode}`；id-only 仅 store_true+账号匹配；store_false 无 encrypted 剥离；unknown 剥离 id；无明文占位；400 反应式剥离重试一次+session sidecar 持久禁用；M2 store×include×key/org/model 矩阵 |
| V3-K08 | C9 §3.10：物理行含 `\n` 统一 cap；header 与所有 entry 通过公共 encodeSessionLines 预检；所有写路径覆盖；oversized header 失败旧文件不变；边界 ±1 |
| V3-K09 / N-02 | C10 §3.11：sidecar 在 session state dir、不依赖 A1；请求副本试验成功前不持久；仅明确 image 错误/可定位/单图才持久；多图不可定位仅 run-local+warning；`/images off` 独立可用；`/images off index/hash`；失败不持久 |
| V3-K10 / N-03 | C4 §3.5 + C14 §3.15：decoder/finalize 真实写 timestamp + 单调逻辑时钟；legacy cp=0 全部 stale；ResponseMeta compaction 后清空/epoch 隔离；custom policy fresh-only；clean EOF 有内容无 finish reason 不判 error，只标记 TerminalUnverified 并降级 signed；成本报表保留真实 usage |
| V3-K11 / N-04 | M1 §3.18：request boundary 不可变 injection artifact + append-only 索引（v5 修订）；跨 run/resume 收集自 watermark；MemoryRefs 引用 artifact、永不删除；安装成功后才推进；记忆只作为 untrusted refs/附录，不进入 durable 指令区；预算行计入 |
| V3-K12 | M3 §3.19：cursor 增加 EntryHash/ByteOffset/PartIndex；entry 按 UTF-8/块切 chunk，按 chunk 装箱与应用；成功一个 chunk 才推进 offset；损坏 entry quarantine+继续；dry-run/error 不推进；LoadPath 接口与 stub；状态损坏保守重置 |
| N-05 / N-06 / N-07 / N-11 | M1 §3.18（state/artifacts 不入 memory 索引）；C9 §3.10.4（写失败向上传播、旧文件不变）；§4.3（agenthost restEmptyOnly 放宽 `--accept-legacy`、`/images` registry、session state 清理）；A1 §3.1（清理与 fork 复制） |
| N-08 | §5.3 夸大措辞已说明并按 §5.5 实质修订 |
| N-09 / N-10 | C2/C15 统一 ResolvedBudget 命名；C3 §3.4 枚举所有块/字段与规范化 golden |

> 历史表说明：§5.3/§5.5/§5.7/§5.9 是当时轮次的处置记录，当前实现契约以 §3 与最新 §5.29 为准；v5/v6 曾将阈值调至 2048，v7 恢复为 4096 并增加双侧模板门禁/compact 输出契约、将 `ScaleSettingsForBudget` 统一为 `ResolveBudget`、将 M1 的 journal 改为不可变 artifact+append-only 索引；实现以 v16 正文（§5.29）为准。

### 5.6 第四轮：SPEC v4 设计复审（已完成，REJECT）

- **Kimi K3.1 Pro**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v4-kimi.md`。6 组 P1 阻塞：V4-K01 C1 图片 external segment 无法满足 expected/span 审计 + 前缀安装缺消息边界提交；V4-K02 ResolvedBudget 漏 MaxInputTokens/未知窗口 fit 必负/prompt+output 总窗口；V4-K03 JSONL Import 无 artifact 来源；V4-K04 M1 journal 清理/fork/inline watermark/未发送记录；V4-K05 M3 Apply→cursor 非崩溃原子；V4-K06 C3 漏 ToolResult.Details/附件身份/未知块未决。非阻塞 N-01..N-11（v4 报告 P2）。
- **MiniMax-M4**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v4-minimax.md`。6 项 P0/P1：V4-01 C1 逐块预算双重扣减（固定提示 ≈2.5–3K token，最小窗口不可发送）；V4-02 未知窗口 fitBudget 恒负 + fixedOverheadReserve 未定义；V4-03 小窗口无压缩路径/无 compact 模板；V4-04 A1 fork/import 不可实现 + 与 C3 hash 冲突；V4-05 C5 共享 instructions.jsonl 写入语义/校验契约冲突；V4-06 M1 清理与 MemoryRefs 可读冲突 + RequestID/Seq 无来源。非阻塞 V4-07..V4-13。
- 结论：v4 对 v3 的 26 条意见全部有实质回应、20 条设计层闭环；但 v4 新引入上述 6 组阻塞，必须修订并再次独立审核。

### 5.7 本稿 v5 对 v4 复审意见的处置表

| 审核项 | v5 处置（§） |
|---|---|
| V4-01 P0（C1 双重扣减/图片/边界） | C1 §3.2.4-3.2.6：约束改为 `chunkText<=chunkBudgetTokens` 且完整 `prompt<=promptBudget`（`promptBudget=E-hard`），`prompt+hard<=E`，无双重扣减；standard/compact 模板+真实 fixed 渲染；图片 external segment 用 `OmittedRange(image_externalized)` 且 marker 不算 covered；消息边界 staging/commit 回滚 |
| V4-02 P0（MaxInputTokens/未知 fit/fixedOverheadReserve） | C15 §3.16 + C11 §3.12.2：`RawInputBudget=InputBudget()` 先应用 MaxInputTokens；未知窗口 `Effective=PlanningInputTokens>=2048`、`Trigger=0` 但 manual 可规划；`FitInputTokens=Effective-ResponseReserveTokens`（明确定义，未知为正）；删除 `fixedOverheadReserve`；`DecideCompact`/policy 用 resolved |
| V4-03 P1（小窗口） | C1 §3.2.3 + C15 §3.16 + §6：`standard` 不满足时切 `compact` 模板（复用/扩展 strictSummaryAddendumShort）；`MinSummaryInputTokens=2048`；<2048 Disabled+warning+manual 永久 ErrNoRoom；§6/README 明确限制 |
| V4-04 P1（Import/fork hash） | A1 §3.1.6 + C3 §3.4.5：`ImportWithSource` 同机复制 artifacts+原子失败；纯 JSONL 跨机器含 refs 显式原子拒绝；fork 复制/重写 state；canonical 仅用内容哈希、排除路径/SessionID/journal seq，fork/import hash 稳定 |
| V4-05 P1（instructions.jsonl） | C5 §3.6.2：每条指令一个不可变 A1 artifact（Invariant Verify 单记录 Bytes+SHA），移除共享可变正文文件；manifest/checkpoint refs 只引用不可变 records |
| V4-06 P1（M1 journal 清理/RequestID/Seq） | M1 §3.18.4-3.18.5：每个 injection 不可变 artifact；journal 仅 append-only 索引、永不删除；MemoryRefs 指向 artifact；prepared/sent 状态机；RequestID 生成规则与 seq 锁/PrevSeq；inline/file watermark round-trip；legacy watermark=0 保守重收；fork/import 复制/重建索引 |
| V4-K05 / M3 crash | M3 §3.19.4：DreamOp outbox/WAL 先持久化确定性 plan，再幂等 apply（每步 AppliedSteps/内容哈希），全部完成后原子提交 cursor/op done；恢复不重调 LLM/不重写；LoadPath 三返回 adapter；EntryHash 定义；quarantine 可读记录；重置保留幂等键 |
| V4-K06 / C3 Details | C3 §3.4.2-3.4.3：声明新增持久字段清单；canonical 纳入 ToolResult.Details 的 abnormal Attachments/OriginalContentRef/错误与恢复相关字段、redacted、Origin（User）、refs/omission/memory/attachment 内容哈希；非法/未知 fail-closed typed error，绝不跳过消息；路径/SessionID/seq 排除 |
| Kimi V4-K01/C11 区间、C7 账号、A1 fsync/清理、C4 TerminalVerified、C10 offending、C14 未安装 | C1/C11 §3.2/3.12（消息边界、半开区间 `[FinalCut,len)`、FitInputTokens）；C7 §3.8.4（账号不匹配带 encrypted 也 fallback、sidecar 写失败 run latch+warning）；A1 §3.1.4（父目录 fsync、复制失败清理、ExtraRoots 装配点/Lstat）；C4 §3.5.2（显式 `TerminalVerified bool`，legacy 默认 false）；C10 §3.11（多图不可定位不盲持久，§6 说明）；C14 §3.15.3（未安装/失败 epoch 抑制、ResponseMeta stale、tool/synthetic timestamp） |
| V4-07..V4-13 P2/P3 | A1 §3.1.5（四装配点 + 只读/可写 roots + Lstat/EvalSymlinks）；C3 §3.4.2（新增持久字段清单、ToolResult Origin 恒空、redacted）；C2 §3.3.2（预算表、清单/digest 不超 C1 section budget）；M3 §3.19.5（quarantine 可读报告/重置幂等）；C15 §3.16（去掉无错误条件返回、`256<=reserve` 修正、预算表述）；C14 §3.15.3（未安装路径）；§5.5 修正 N-17/夸大措辞；N-08 §5.3 历史表述校正 |
| V3 全部项 | 历史项多数由 v4/v5 修订继承；v5 复审指出 V5-K01..K05 仍未闭合，v6 处置见 §5.9（不预先宣称全部关闭） |

### 5.8 第五轮：SPEC v5 设计复审（已完成，REJECT）

- **Kimi K3.1 Pro**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v5-kimi.md`。5 组 P1 阻塞：V5-K01 `(rawWindow<=0, MaxInputTokens>0)` 仍得 Effective=0/Fit=-256；V5-K02 E=2048/4096 内容预算恒 256、正常首块后第二块不可发送；V5-K03 跨消息 chunk 与消息边界提交矛盾；V5-K04 M1 索引尾损坏重复 Seq/漏收、fork Seq/watermark 未冻结；V5-K05 Dream 删除 done DreamOp 与状态损坏恢复矛盾且 LLM 后 plan WAL 不可满足“不重调”。
- **MiniMax-M4**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v5-minimax.md`。1 P0 + 4 P1：V5-01 E=2048/4096 预算坍缩；V5-02 未知+MaxInputTokens 与 PlanCompactionIn 入参来源；V5-03 跨消息 chunk；V5-04 A1 fork/import 遗漏 `suppressed-images.json` / `reasoning-replay.json`；V5-05 Dream plan 在 LLM 后落盘/cursor+op 跨文件不原子/恢复不查 done op。另有 V5-06..V5-16 P2/P3。
- 注：v5 报告中的 V5-01..V5-05 与 Kimi V5-K01..V5-K05 对应同类问题；v6 处置见 §5.9。

### 5.9 本稿 v6 对 v5 复审意见的处置表

| 审核项 | v6 处置（§） |
|---|---|
| V5-K01 / V5-02（未知+MaxInput/入参） | C15 §3.16.2：`ResolveBudget(rawWindow,maxInputTokens,...)` 明确入参来自 PlanCompactionIn 解析结果；`rawWindow<=0 && maxInputTokens>0` → RawInputBudget=maxInputTokens；仅两者皆无走 Planning 32768；Disabled 小预算 Fit 取 max(0,...) 不出现负值；PlanCompactionIn 现有 window 声明优先级不改，测试 0×{0,1024,2048,32768} 与 32K manual 端到端 |
| V5-01 P0 / V5-K02（2048/4096 预算） | C1 §3.2.3-3.2.4 + C2 §3.3：引入 `outputReserve=clamp(E/8,256,8192)`、`contentBudget=E-fixed-outputReserve`、`prior=content/6`/`instr=content/12`/`memory=content/10`；模板可行判据改为 contentBudget≥512 且剩余≥MinChunk；compact fixed≤1024 断言；outCap=min(soft,prior*4/5,instr*4/5)；E=2048/4096 用达到 outCap 的非空 fake 输出验证两块均可发送、`prompt+hard<=E` |
| V5-03 / V5-K03（跨消息 chunk） | C1 §3.2.6：禁止“部分消息+另一消息”同 chunk；chunk 仅完整消息组或单条超大消息内分块；跨完整消息组失败回滚整个 staging；span/rolling 不污染、covered∩retained 为空；补“跨 m/m+1 完整 chunk 成功、m+1 后失败回滚”测试 |
| V5-04 / V5-K04（A1 sidecar 与索引损坏/fork） | A1 §3.1.6：复制整个 stateBase（含 suppressed-images.json、reasoning-replay.json、journal/artifacts，保留 Seq/watermark，nextSeq=max+1）；M1 §3.18.4：prepared 才分配 Seq，attempted 同 Seq 事件；锁内记录 last valid offset，尾部 partial truncate+fsync，中间坏行/重复 Seq/PrevSeq 断 fail-closed；RequestID 去 runID 跨重启可达；fork 不重编号；补 partial-line/两次重启/重复 Seq/fork 首条 injection 测试 |
| V5-05 / V5-K05（Dream WAL/幂等） | M3 §3.19.3：LLM 前持久化 pending_llm DreamOp；LLM 后立刻把结果/plan 写 plan_ready WAL；plan WAL 前 crash 可重调 LLM（无副作用，诚实 at-least-once），plan_ready 后绝不重调；dream-state.json 单一原子含 cursor+AppliedOps；DreamOp done 后永不删除以支持状态损坏重建（含 Deletes）；恢复扫描 done/applying/pending；补各 crash 点与“仅 Deletes done + state 损坏”测试 |
| V5-06..V5-16 P2/P3 | C2 固定预算表（无循环定义）；C14 无 fresh usage 回退全量估算；C3 Details 投影/coverageDigest/ReasoningPart/C10 tombstone 冻结；图片 invalid base64 归档 raw 不阻塞/`/images off`；M1 RequestID 去 runID、失败/attempted 语义、fork Seq 保留；C11 半开区间/Kind/Reason/tail trim 持久；A1 Delete 顺序与 EvalSymlinks 必须；C5 指令 ID=hash(contentHash)；A1 inline 表述/Import 签名修正；C1/C2 maxChunks 与 Fit 限制在 §6 说明；§5.5 错标 N-02 已修；§5.7 概括声明撤回 |
| C7 矩阵 / C9 unsaved / C10 限制 | C7 §3.8.4 唯一矩阵（默认账号不匹配含 encrypted 也 fallback；仅显式 SupportsStatelessEncrypted 允许 encrypted-only）；C9 §3.10.4 写失败中止 turn、unsaved 明确、不自动重试；§6 补多图不可定位 run-local + `/images off`、--no-tools 用户读 artifact 限制 |

### 5.10 第六轮：SPEC v6 设计复审（已完成，REJECT）

- **Kimi K3.1 Pro**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v6-kimi.md`。2 组 P1：V6-K01 watermark 可越过低 Seq `prepared`，其随后 attempted 被永久过滤；V6-K02 正常 `prepared→attempted→completed` 复用同一 Seq 与“重复 Seq fail-closed”矛盾，事件链/重试/artifact 映射未唯一。非阻塞：C3 coverageDigest/ReasoningPart/tombstone 未冻结、invalid base64 与 canonical fail-closed 矛盾、A1 inline 表述、C11 方向词等。
- **MiniMax-M4**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v6-minimax.md`。1 个 P1：V6-01 输入侧已闭合但输出侧未闭合——`outCap` 被 instrBudget 绑定至 64~72 token，standard 契约最小 ≈100 token 不可解析，E=4096 门禁选中 standard，compact 输出契约/解析器未定义；非阻塞 V6-02..V6-10（§5.9 两处不实、base64 矛盾、M1 Seq 冲突、memoryBudget 单位、output/Response reserve 并名、oversized 摘录无上界、artifact ID vs Attempt、措辞、C9 unsaved 协议）。
- 说明：v6 已确认闭合的输入侧预算、C15、staging、A1 sidecars、M3 WAL 均保留；v7 只针对上述剩余项收紧。

### 5.11 本稿 v7 对 v6 复审意见的处置表

| 审核项 | v7 处置（§） |
|---|---|
| V6-K01（watermark 越过低 Seq pending） | M1 §3.18.2-3.18.3：双序号 `InjectionSeq`（prepared 唯一）/`EventSeq`（每物理行递增）；watermark 只推进到**最大连续 resolved 前缀**（attempted/completed/failed/voided），遇到更小 prepared 停止；低 Seq pending 后续 attempted 仍由 `prevWatermark+1` 扫描收集、MemoryRefs 按 ID 去重；`voided` 显式事件禁止后续 attempted；测试 prepared10→attempted11→compact→attempted10→compact 与并发 |
| V6-K02（重复 Seq 矛盾/事件状态机） | M1 §3.18.2：事件行复用 InjectionSeq 合法，EventSeq 严格递增；损坏校验只拒绝 EventSeq 重复/PrevEventSeq 断链/不同 prepared ID 复用 InjectionSeq/非法状态迁移；合法迁移 `prepared→attempted→completed|failed`、`failed→attempted(Attempt+1)`、`prepared/failed→voided`；artifact ID=hash(sessionID|requestID|textHash) 不含 Attempt/RunID/Timestamp，易变信息只在事件行；正常成功链不被误判 |
| V6-01 P0（输出侧/模板契约） | C1 §3.2.3-3.2.4 + C2 §3.3：最小窗口恢复 4096；定义全新 compact 模板（无 analysis、Goal/Progress/Next/Critical + 最后 user-instructions、fixed≤1024、常量 128/48/128）；standard 常量 512/128/640；门禁双侧（prior≥minRollingSummary、instr≥minRollingDigest、outCap≥minOutput）；截断/缺标题/缺指令块 → ErrSummaryTruncated/Incomplete 不安装；解析器显式支持两模板；测试用真实最小合法输出，不用 fake |
| V6-02（§5.9 不实/冻结项/A1 inline） | C3 §3.4：`coverageDigest` 定义（canonicalCoverageProjection 不含 RequestDigests/Prompt/路径/SessionID）；`ReasoningPart{Type,Text}` 与字段 tag 明确；C10 suppression 不在消息 Details；Details 易变白名单/未知键/非法 RawMessage 规则；A1 §3.1.1 改为 inline CompactionMessage 始终随 session 持久化、文件 checkpoint best-effort；§5.9 历史不实由本表更正 |
| V6-03（invalid base64 矛盾） | C1 §3.2.1 + C3 §3.4.2：非法 base64 用 raw Data 字符串 len/SHA 并标 InvalidImage；C6 归档 raw；`/images off` 可抑制；C3 canonical 同规则不再 fail-closed，不再使会话永久不可压缩 |
| V6-04（M1 Seq 冲突） | 同 V6-K01/K02：双序号 + 合法迁移/损坏校验；正常事件链复用 InjectionSeq 不报错 |
| V6-05（memoryBudget 单位） | C2 预算表：`memoryBudgetTokens`，`memoryBudgetChars=memoryBudgetTokens*4`；M1 §3.18.5 统一引用 |
| V6-06（output/Response reserve 并名） | C1/C2 `summaryOutputReserveTokens`（摘要请求输出预留）与 C15 `ResponseReserveTokens`（下轮上下文 fit 预留）显式区分；测试分别断言 |
| V6-07（oversized 摘录无上界） | C1 §3.2.5：head/tail 自适应 `min(total/4, max(0, chunkBudgetBytes/2-markerBytes/2))`，渲染后≤chunkBudgetBytes，循环收缩；marker 单独 chunk；补边界测试 |
| V6-08（artifact ID vs Attempt） | M1 §3.18.2：artifact ID=hash(sessionID|requestID|textHash)，不含 Attempt/RunID/Timestamp；Attempt/RunID/Timestamp 仅在事件行；重试复用 artifact，text 变才新 ID |
| V6-09（措辞/交叉引用） | C1 §3.2.8 “第 8 条”；A1 EvalSymlinks 必须；C6/C11 方向统一为“FinalCut 不得向更大索引移动/cut 后退到更早消息”；C11 tail 任意超预算消息；A1 nextSeq 存于 `stateBase/injection-seq.json`、GC 入口 `Store.GCState`；M1 attempted 语义明确 |
| V6-10（C9 unsaved 协议） | C9 §3.10.4 + §4.3：driver 保存 last-persisted 快照；新增 `/unsaved status|discard|retry`；丢弃回滚并明确提示，重试仅在用户缩小内容后；不自动反复失败 |
| v6 历史表 | §5.7/§5.9 的“全部关闭/冻结/已修正”等提早措辞已在历史说明与本表中按 v7 实际修订；不再预称未完成项关闭 |

### 5.12 第七轮：SPEC v7 设计复审（已完成，REJECT）

- **Kimi K3.1 Pro**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v7-kimi.md`。3 组 P1：V7-K01 `modelCap=0` 直接进 min 导致 soft/hard/outCap=0；V7-K02 `attempted→failed→voided` 按最新 voided 排除覆盖并推进 watermark，抹掉 attempted 保守收集；V7-K03 crash-after-attempted 无合法恢复迁移、`requestSeqInTurn` 缺持久重建规则、`contextHash` 未排除易变 shaping。非阻塞含 canonical `coverageDigest`、`CoveredMessages=FinalCut`、fork Seq、artifact/prepared 顺序、marker 上界等。
- **MiniMax-M4**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v7-minimax.md`。2 个 P1：V7-01 `outCap` 仍按 `E/32` 偏小（E=4096 compact 170 token，standard 大窗口输出远低于 HEAD 的 E/3），4K–100K 第 1 块可能截断；V7-02 `modelCap` 未定义/0 直接进 min。非阻塞含 M1 状态机（attempted 崩溃/voided 后）、`injection-seq.json` 崩溃、requestSeq/contextHash、`/unsaved retry`、C11 tail 摘录上界、Planning 最小 2048 与 4096 不一致、措辞。
- v7 已确认：双序号、watermark 连续前缀、compact 模板/双侧门禁结构、C3 Details/coverageDigest、invalid base64、A1 sidecar/inline、M3 WAL、C15 三支路等实质闭环；v8 只修上述剩余项。

### 5.13 本稿 v8 对 v7 复审意见的处置表

| 审核项 | v8 处置（§） |
|---|---|
| V7-K01 / V7-02（modelCap=0） | C1 §3.2.4 + C2 §3.3：显式 `modelCap = modelMaxOutputTokens>0 ? modelMaxOutputTokens : +Inf`，0/负不参与 min；测试 modelCap=0/256；soft/hard/outCap 均 >0 |
| V7-K02（attempted→failed→voided 漏收） | M1 §3.18.2-3.18.3：sticky `everAttempted`；一旦 attempted，后续 completed/failed/voided 均保守纳入覆盖/MemoryRefs；voided 仅排除从未 attempted 的 prepared；watermark 连续 resolved 仍不越过 pending；补 attempted→failed→voided 及 watermark 测试 |
| V7-K03（attempted 恢复/RequestID/contextHash） | M1 §3.18.2：合法迁移补 `attempted→failed(recovered)`、`failed→attempted(Attempt+1)`；`RequestID=sha256(sessionID|durableTurnIndex|requestOrdinal|stableContextHash)`，durableTurnIndex/requestOrdinal 从持久化 active path 重建，stableContextHash 用 C3 canonical 前缀排除 ephemeral memory/wire/timestamp/usage/path；textHash 变则新记录/新 InjectionSeq，同 text 才 Attempt++；补 crash-after-attempted、跨重启重建、memory 变化不改 RequestID 测试 |
| V7-01（输出 cap 偏小） | C1/C2 §3.2/3.3：`summaryOutputReserveTokens=clamp(E/3,256,12288)`，`soft=min(clamp(E/3,256,12288),reserve,modelCap)`；section 份额改 prior=content/4、instr=content/8、memory=content/10；E=4096 compact 示例 outCap=170≥128、chunk=898，E=16384 standard outCap≥640，E=32768 输出按 E/3 放大；测试真实输出+截断负例 |
| P2：M1 细节 | artifact Put+Verify 先于 prepared；`everAttempted`；`injection-seq.json` 仅缓存，启动/fork 取 journal max 与 meta max；fork 保留 InjectionSeq/EventSeq/watermark，next=max+1；source/seq 不一致 fail-closed |
| P2：C11/资源 | C11 §3.12.3 tail 摘录自适应有上界（渲染≤msgBudgetBytes，marker 单独 chunk）；`CoveredMessages=FinalCut-start`（半开区间一致）；C1 oversized 摘录上界已有；marker 字节计入 |
| P2：C9/命令 | `/unsaved retry` 重新编码当前上下文，≤cap 才保存，否则同错不自动裁剪；`/unsaved discard` 回滚 last-persisted；README/registry |
| P2：措辞/常量 | C15 Planning 下限统一 `max(4096,32768-overhead)`；`summaryOutputReserveTokens` 与 `ResponseReserveTokens` 显式区分；§6 窗口阈值（4096 起 compact，约 16K+ standard，以双侧门禁实测为准）；历史表说明改“以 v8 正文为准”；C11/C6 方向词与“超预算消息”统一；A1 inline/nextSeq/GC 修正 |
| 其它历史项 | V6-K01/K02、V6-01..V6-10、V5/V4/V3 已在 v7 报告确认的设计闭环保持；v7 报告指出的 P2/P3 均在本表或 §3 对应处收紧 |

### 5.14 第八轮：SPEC v8 设计复审（已完成，REJECT）

- **Kimi K3.1 Pro**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v8-kimi.md`。4 组 P1：V8-K01 CoveredMessages=FinalCut-start 与 reader 差一；V8-K02 未入账记忆仍可发送；V8-K03 RequestID 在失败 assistant 保留/C7/C10 重试后改变、并发 recovery/voided 无 lease/活性、voided 后同 ID 无再注入路径；V8-K04 V7-01 输出 cap 未真正关闭（E=4096 170 token、无 strict/rechunk/真实量级门禁）。P2/P3 残留。
- **MiniMax-M4**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v8-minimax.md`。2 个 P1：V8-01 outCap 仍被 section 预算绑定且与 digest 预算结构性矛盾（1.25×）、reserve 浪费、无 strict/rechunk、测试骨架级；V8-02 CoveredMessages 差一。另有 V8-03..V8-12 P2/P3。
- v8 已确认：modelCap=0 公式、sticky everAttempted、双序号/连续 watermark、artifact 先于 prepared、Planning 4096、invalid base64、A1 sidecar/inline、M3 WAL、C15 等闭合；v9 只修上述剩余项。

### 5.15 本稿 v9 对 v8 复审意见的处置表

| 审核项 | v9 处置（§） |
|---|---|
| V8-K01 / V8-02（CoveredMessages） | C11 §3.12.6：恢复 `CoveredMessages=FinalCut`（现有 reader `cutIdx=offset+covered-1`/`compact.go` 绝对 cut 语义），禁止 `FinalCut-start`；补第二次压缩 + resume 挂载到最后被摘要 entry 测试（inline/file/fork/KeptZero） |
| V8-K02（未入账发送） | M1 §3.18.3：强制发送门禁——Put+Verify、prepared fsync、attempted fsync 全成功才保留 memory reminder 并调用 stream；任一步失败删除整份 memory reminder（或终止请求）并 warning，绝不发送未入账记忆；Reminder/Transform 接口可返回结构化 payload/错误；故障注入测试覆盖五类失败 |
| V8-K03（RequestKey/重试/租约/voided） | M1 §3.18.4：持久 `RequestKey{RequestID=sha256(sessionID|durableTurnIndex|requestOrdinal)}` 首次塑形前分配；逻辑重试（C4/C7/C10）显式复用原 key（失败 assistant/context 变化不影响）；RequestOrdinal 单调分配器非 assistant 计数；session 独占 lease+heartbeat，只有锁持有且旧 lease 过期/用户显式时合成 `failed(recovered, Attempt=原)`；活跃并发 run busy 不写；失租旧事件仅拒绝该行；textHash 变化先 void 旧 prepared；voided 后显式重试新 RequestKey/新 Seq；补重试/crash/并发/voided 测试 |
| V8-K04 / V8-01（输出 cap/digest/strict） | C1 §3.2.4 + C2 §3.3：解除 outCap 与 section 预算互锁，改用有界迭代（≤64 轮）由 outCap 反推 prior=outCap、instr=max(minDigest,outCap/2)、memory=content/10、chunk=E-fixed-outCap-prior-instr-memory≥256；E=4096 compact outCap≈990、8192 历史算例 2559（现行 §3.2.4 为 2730/2560）、16384 standard≈5120、32768≈10922；`MaxInstructionDigestChars=min(...,outCap*2)` 消除 1.25× 矛盾；保留每块一次 strict brevity retry + chunkBudget 减半重分块（受 64/48/depth/time 上限），全失败才 ErrSummaryTruncated；测试用真实量级输出（M2 录制/等价），断言 digest+正文≤outCap、finish_reason!=length；`hard=outCap` 去掉死 *3/2 |
| V8-05/06（voided 重发/recovered 活性） | M1 §3.18.4：textHash 变先 void 旧 prepared；voided 后显式重试新 RequestKey/Seq；recovered 仅 lease 持有且旧 lease 过期/用户显式，Attempt=原；旧 run 活跃不得 recovered/voided；失租事件仅拒该行 |
| V8-07（MemoryRefs 去重） | M1 §3.18.2/5：去重键 `(ContentHash, ArtifactSHA)`，同文多请求只占一份预算；测试 |
| V8-08（C3 冻结/calls?/TerminalVerified/ReasoningPart） | C3 §3.4：coverageDigest 用 `calls`（无 ?，nil=0）；`AssistantMessage.TerminalVerified bool` 与 `ThinkingContent.TerminalVerified` 两处冻结；ReasoningPart 字段无 omitempty；Details 白名单/未知键/非法 RawMessage 明确；C3/M1 seq 措辞统一（canonical 排除≠重编号，fork 保留原 seq/watermark） |
| V8-10（marker 上界） | 历史：v10 曾用短句柄；**v11 已改为 `artifact:<完整64hex>` URI + `ArtifactStore.Resolve`（见 §5.19）**，仍超限返回永久 ErrSummaryIncomplete |
| V8-11（指令块谓词/update 变体） | C1 §3.2.3 + C5 §3.6：`requireInstructions = prev ledger 非空 || 当前有真实指令记录`；require=true 必须恰好一个且在最后，缺失/重复/非最后→ErrSummaryIncomplete（strict retry 后不安装）；require=false 零/一可接受；compact update 变体定义（prev standard/compact 均可进入 4 节 update parser/fixed 同 compact） |
| V8-12 / 措辞/测试矩阵 | C1 §3.2.10 `E × modelCap × expected template`（cap=256 standard 门禁失败→compact）；C9 `/unsaved retry` 仅恢复路径，通用恢复为 `/unsaved discard`/新会话；方向词统一“不得增大 FinalCut/回退到已提交边界”；compact update；A1 EvalSymlinks 必须；C3 §5.11 引用更新；§6 阈值/输出量级按 v9 实测；§5.13 不实声明由本表与 §5.14 更正，不再声称未完成项关闭 |

### 5.16 第九轮：SPEC v9 设计复审（已完成，REJECT）

- **Kimi K3.1 Pro**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v9-kimi.md`。3 组 P1：V9-K01 输出预算迭代可把 `outCap` 反向提升到 `modelCap` 之上；V9-K02 prepared-only（prepared 写成功/fsync 失败或 prepared 后崩溃）无终结/watermark 恢复；V9-K03 `injection-seq.json` 领先 journal 可制造连续 watermark 空洞。另含独立预算重算与 P2/P3。
- **MiniMax-M4**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v9-minimax.md`。1 个 P1：V9-01 `priorBudget=outCap`、`instrBudget=outCap/2` 导致每块滚动输出需 ≥1.5×outCap，超过 max_tokens；门禁缺 `prior+instr+growth≤outCap`，测试不可满足。非阻塞 V9-02..V9-07（MemoryRefs 去重键冲突、孤儿 prepared、E=8192 模板选择、request-state/lease/心跳、64/48 调用与减半边界、措辞）。
- v9 已确认闭环：CoveredMessages=FinalCut、强制发送门禁、RequestKey 持久/重试/租约主体、strict/rechunk 语义、C3/C5/C11 多项收紧；v10 只修剩余项。

### 5.17 本稿 v10 对 v9 复审意见的处置表

| 审核项 | v10 处置（§） |
|---|---|
| V9-K01（outCap 迭代不能升过 modelCap） | C1 §3.2.4：初始 `outCap=min(soft,modelCap)`；若已低于 `tpl.MinOutputTokens` 模板直接不可行；迭代只减不增（`outCap -= max(64,outCap/16)`），跌破 MinOutputTokens 即模板不可行；测试 modelCap=256/standard 失败→compact |
| V9-01 / prior+instr+growth | C1 §3.2.4 + C2 §3.3：section 份额改 `prior=outCap/2`、`instr=outCap/4`；新增门禁 `prior+instr+minGrowthTokens <= outCap`（`minGrowthTokens=clamp(outCap/8,64,256)`）；输出一次可容纳滚动摘要+指令+新增；历史 v10 算例（2559 已不存在）；现行见 §3.2.4：E=4096 compact≈1365、8192 standard≈2730（fixed=2112）/2560（下降一轮）、16384≈5461、32768≈10922 |
| V9-K02 / V9-03（prepared 终结/Seq 空洞） | M1 §3.18.2：prepared 后门禁失败立即 `voided(reason:"send_gate_failed")`；prepared 后崩溃由 lease 持有者/用户显式转 `voided(reason:"recovered_prepared")`（仅无 attempted 时）；`injection-seq.json` 仅缓存，以 journal max+1 为权威、meta 领先忽略+warning；journal 内部 1..max 缺失为损坏 fail-closed；补测试 |
| V9-02（MemoryRefs 去重） | M1 §3.18.2/5：InjectionRecord 内容寻址为 `{SessionID,TextHash,ExactText,MemoryHits}`（不含 RequestID/Attempt），RecordID=sha256(sessionID|textHash)；同文跨请求复用同一 artifact；MemoryRefs 按 `(RecordID,ArtifactSHA)` 去重；不同 RequestID 可多次 prepared 引用同一 RecordID（不同 InjectionSeq） |
| V9-04（E=8192 模板） | C1/C2 §3.2/3.3 + §6：E=8192 由双侧门禁选择（现行 fixed=2112 时 standard 2730/下降一轮 2560 可行；fixed 更高时迭代/回退 compact）；测试按 `E × modelCap × expected template`，不再硬写 E=8192 必 compact |
| V9-05（request-state/lease/心跳） | M1 §3.18.4：`lease.json` 独立保存；心跳 5s/TTL30s，stream 期间续租，失租立即 cancel stream 并标 failed；request-state 损坏从 journal 的 RequestOrdinal max+1 重建、不重用 RequestID；第二进程 busy 不写状态；测试 |
| V9-06（调用数/减半边） | C1 §3.2.3/3.2.8：strict 计入 64 调用；chunk 减半仅一次，若 new chunkBudget < MinChunkTokens 或触发 48 块/深度/时间上限则失败，不再循环；测试 |
| V9-07（措辞/字段/root） | 历史：v11 已用路径无关 `artifact:<64hex>` URI 取代 root 短句柄（见 §5.19）；C5 用 `MaxInstructionDigestChars`；C15 最小 3584；§6 双序号口径；方向词与历史表更新至 v11 |
| V8 及更早 | 已闭环项保持；本轮不重新打开，§5.14/§5.15 记录作为历史依据 |

### 5.18 第十轮：SPEC v10 设计复审（Kimi REJECT / MiniMax PASS）

- **Kimi K3.1 Pro**：**REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v10-kimi.md`。4 组 P1：V10-K01 RecordID 不是 InjectionRecord 的 artifact SHA（同文不同 hits/voided 作用域冲突）；V10-K02 无 journal meta 续号与“无空洞”矛盾；V10-K03 prepared 后 `voided` 写失败仍可继续 base 请求/新 RequestKey，watermark 永久卡住；V10-K04 摘要/Verbatim/marker 内嵌绝对路径/root 与 fork/import PrefixHash 稳定不可兼得，12-hex 短句柄无 resolver。P2：strict addendum fixed、C5 预算名、request-state 字段、lease 失租 failed 写权、措辞、§5.17 不实。
- **MiniMax-M4**：**PASS**；报告 `/tmp/pigo-spec-reports/design-review-v10-minimax.md`。确认 v9 V9-01 输出预算/模板常量/迭代、V9-K01、prepared/seq、V9-02..V9-07 主体闭合，无 P0/P1；列 13 条 P2/P3 实现门禁（RecordID 命名、condensePrior 定义、strict addendum fixed、门禁恒真/chunk:outCap、recovered_prepared、无 journal 迁移、历史诚实性等）。
- 结论：v10 未通过 Kimi 审核；v11 针对 Kimi 4 组 P1 + MiniMax P2 修订。

### 5.19 v11 对 v10 复审意见的实际处置状态（历史核对，按 v11 真实内容标注）

| 审核项 | v11 实际状态 | 依据与残留 |
|---|---|---|
| V10-K01（RecordID/ArtifactSHA/voided 作用域） | **部分关闭（P2 残留）** | v11 已改内容寻址 `{Version,TextHash,ExactText}` + 独立 HitManifest + InjectionSeq 终态；但 `ExactText`/`TextHash`/实际发送字节关系未冻结（V11-P2-01），v12 已修（§3.18.2） |
| V10-K02（无 journal/空洞） | **未关闭（P1，V11-K01）** | v11 的 fresh 判据把 request-state/通用 artifacts/prepared 首失败孤儿 artifact 判成非 fresh，且迁移命令要求无 artifacts，形成死锁；v12 改为 genesis + 有界恢复（§3.1.7/§3.18.5） |
| V10-K03（voided 写失败） | **主体关闭，prepared 首失败/孤儿未闭合** | attempted/voided 失败中止与后续 lease 扫描已写；prepared 自身失败与孤儿 artifact 处置见 V11-K01，v12 §3.18.3 补全 |
| V10-K04（URI/fork hash） | **主体关闭，措辞残留** | full-64 URI、Resolve、read/view_image、fork/import/迁移已写；仍有 manifest“路径”、短句柄、hash12、重写路径等 7 处措辞（V11-P2-02），v12 已清理（A1/C1/C2/C5/C6/C10/C11） |
| Kimi P2：strict addendum fixed | **关闭** | C1 §3.2.3 已写 addendum 计入 fixed 并重算；v12 补 strict 后模板不可行回退与测试 |
| Kimi P2：C5 预算名 | **名义关闭但总预算被 V11-K02 反例阻塞** | v11 统一命名；但完整 refs 全量渲染超限，v12 改为根 manifest + 有界展示（C5/M1） |
| Kimi P2：request-state 字段 | **主体关闭，fresh 语义错** | RequestKey 字段已写入 journal prepared；v12 明确只有注入请求持久化 RequestOrdinal，cache 只在 prepared durable 后更新 |
| Kimi P2：失租 failed 写权 | **关闭** | 失租 writer 只 cancel，不写 failed；新 lease 写 recovered |
| Kimi P2：历史诚实性 | **未关闭** | §5.19 v10/v11 混合过度宣称；本表按 v11 实际状态更正，v12 的修订见 §5.21 |
| MiniMax V10-01（身份矛盾） | **方向改变并主体关闭** | RecordID=ArtifactSHA、HitManifest 独立、事件字段补齐；ExactText 冻结见 v12 |
| MiniMax V10-02（condensePrior/actualInstr） | **部分关闭** | 调用/模板/预算/深度/失败已写；缺少 sub-budget 互斥与 refs 不删除证明，v12 C1/C5 补齐 |
| MiniMax V10-03（strict fixed） | **关闭** | 同 Kimi P2 |
| MiniMax V10-04（恒真门禁/chunk:outCap） | **未关闭（P2）** | 原门禁在可行域恒真，缺 `chunk<=8*outCap`，cap=256/32K 仍 110:1；v12 §3.2.4 已加保真门禁与测试 |
| MiniMax V10-05（recovered_prepared 自动性） | **主体关闭，prepared 失败边界见 V11-K01** | v12 §3.18.3 补 prepared 首失败/孤儿/扫描谓词 |
| MiniMax V10-06（journal+meta+watermark） | **部分关闭** | 缺失 fail-closed 已写；有 journal 时 next 未纳入最大 watermark（V11-P2-04）；v12 §3.18.5 改 max 证据公式 |
| MiniMax V10-07（历史/2559） | **部分关闭** | 主文已改；历史行仍 2559、§5.19 混合；本表与 v12 §5.21 更正 |
| MiniMax V10-08（短句柄/12hex） | **主体关闭，措辞残留** | v11 full URI；V11-P2-02 残句由 v12 清理 |
| MiniMax V10-09（busy 语义） | **未关闭（P3）** | v11 只写可见 busy；v12 §3.18.3 明确中止本次 run，不发送/不写状态 |
| MiniMax V10-10（rechunk<256） | **关闭** | C1 §3.2.3 已回填 |
| MiniMax V10-11（MemoryRefs 键命名） | **关闭（多 manifest 预算待补）** | 去重键统一；v12 §3.18.6 补文本计一份 + 每个唯一 manifest 一份与有界展示 |
| MiniMax V10-12（modelCap 真值表） | **未关闭（P3）** | v11 只有 0/256；v12 §3.2.10 增补 -1/0/1/255/256/639/640/1023/1024 真值表 |
| MiniMax V10-13（事件行 Path） | **关闭** | 事件行已去 Path，存 RecordURI/HitManifestURI；v12 保留 |
| V9/更早回归 | **原闭环项保持，受 V11-K01/K02 约束** | v12 修订 A1/C1/C2/C5/C6/M1 与历史记录，不重开原公式；完整回归以最新 §5.26/§5.27 复审为准 |

### 5.20 第十一轮：SPEC v11 设计复审（Kimi REJECT / MiniMax REJECT）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v11-kimi.md`。P1：V11-K01 无 journal fresh 判据与 base-only/通用 artifacts/prepared 首失败冲突导致永久 fail-closed 死锁；V11-K02 完整 InstructionRefs/HitManifest refs 全量渲染与固定 section 字节预算矛盾，`condensePrior` 无法合法删 refs。P2/P3：TextHash/RecordURI 未冻结、chunk<=8*outCap 保真门禁缺失、有 journal next 未纳入 watermark、A1 元数据落盘未定义、7 处路径/12hex 残句、§5.19 过度宣称、modelCap 真值表/condense 细节/busy 语义等。
- **MiniMax-M4：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v11-minimax.md`。同样确认 V11-K01 死锁；另列 6 条 P2（ExactText/TextHash、路径残句、保真门禁恒真+110:1、next/watermark、A1 meta、§5.19 诚实性）与 9 条 P3（busy、恢复扫描谓词、condense prompt 预算、strict 回退、无注入 ordinal、多 manifest 预算、modelCap 真值表、maxLatestInstructionChars 入表、request-keys 未定义）。
- 结论：v11 不通过；v12 按上表与 §5.21 逐条修订，等待独立复审。

### 5.21 v12 对 v11 复审意见的实际处置状态（历史核对，按 v12 真实内容标注）

| 审核项 | v12 实际状态 | 依据与残留 |
|---|---|---|
| V11-K01（fresh 死锁/孤儿/prepared 首失败） | **主体闭合，但引入 V12-K01/K03** | genesis/注入痕迹判据/缓存后写/prepared 失败重读清理已写；但 tail-loss 自动继续制造未文档化 InjectionSeq 空洞，且 genesis/artifact 目录 fsync/双 rename 不足；v13 §3.1.4/3.1.7/3.18.3/3.18.5 修订 |
| V11-K02（无界 refs） | **未完全闭合（V12-K02）** | 根 manifest + 有界 active 渲染方向正确；但 M1 未扣 wrapper、C5 漏 M 且小 outCap 下 marker 不可满足；v13 §3.18.6/C5 动态算法修订 |
| V11-P2-01 ExactText/TextHash/SentBodySHA | **主体闭合，sentBody 无上限** | ExactText 冻结、SentBodySHA 已写；`renderMemoryBody` 无字节/hit 上限，v13 §3.18.2 补 5 hits/600 chars/总字节与 ErrMemoryReminderTooLarge |
| V11-P2-02 路径/12hex 残句 | **主体闭合，少量历史/问题措辞** | 7 处现行正文已清理；§5 历史与 §4 个别“重写 state”措辞由 v13 清理/标历史 |
| V11-P2-03 保真门禁 | **部分闭合** | `chunk<=8*outCap` 已加，但只见单次比例且正文过度宣称累计保真；v13 C1/§6 如实声明累计有损并保留单块门禁 |
| V11-P2-04 next/watermark | **未闭合（并入 V12-K01）** | max 公式避免重用但未解决 tail-loss/cache 领先与连续性/rebaseline 收集；v13 §3.18.5 改为 fail-closed + 显式 rebaseline/RecoveredRefs/accept-loss |
| V11-P2-05 A1 meta | **部分闭合（V12-K03）** | meta sidecar 字段已有；目录 fsync、双 rename 半状态、同 SHA 不同 Kind/Mime 冲突未闭；v13 A1 §3.1.2/3.1.4 补全 |
| V11-P2-06 §5.19 诚实性 | **部分闭合** | §5.19 已逐项；§5.21 一律“文档已修”不实；本表与 §5.22/§5.23 更正 |
| V11-P3 其余（busy、扫描谓词、condense 预算、strict 回退、无注入 ordinal、多 manifest 预算、modelCap 真值表、maxLatestInstructionChars、request-keys） | **部分闭合** | 多数有正文；condense 字节/token 判据与 prompt 预算、多 manifest 文本口径、UTF-8 char/byte、md 双写仍残留；v13 C1/C5/C2/C3/M1/§4 修订 |
| MiniMax V10 系列 | **按 v12 实际状态** | V10-K01/K03/K04 主体保持；V10-04 仅单块闭合；V10-06 转 V12-K01；V10-12 真值表已入但 cap=1024 条件需限定；其余见 §5.19 |
| V9/更早回归 | **原闭环项未回退** | v13 修订 A1/C1/C2/C3/C5/M1/§4/§5/§6，重跑复审为准 |

### 5.22 第十二轮：SPEC v12 设计复审（Kimi REJECT / MiniMax REJECT）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v12-kimi.md`。3 组 P1：① V12-K01 tail-loss/cache 领先时普通 next 写入未文档化 InjectionSeq 空洞，rebaseline 未定义缺口 resolved/watermark 语义且路径失效；② V12-K02 M1 未先扣 wrapper、C5 actualInstr 漏根 manifest M；③ V12-K03 genesis fsync 目录错误、artifact 目录 fsync 仅“尽力”、artifact/meta 双 rename 无半状态恢复。P2：C3 manifest 字段清单/InstructionRef Index、full refs 双写无界、同 SHA 不同 Kind/Mime 冲突、prepared 重读匹配、condense 输出记账等。
- **MiniMax-M4：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v12-minimax.md`。确认 V12-K01；V12-K02 独立重算 cap=256 时 instrBudgetBytes=256、根 manifest 行 101、verbatim 包络 19B < 95/162B marker → 第二次压缩永久 ErrSummaryIncomplete，与 cap 256..1023 compact 可行矛盾；另有 7 P2（C3 字段、condense 字节/token+prompt、累计保真、sentBody 无上限、genesis 写失败 vs A1 矩阵、空 stateBase/仅 sidecar、§4 缺 genesis/恢复命令）与 12 P3。
- 结论：v12 不通过；v13 按 §5.23 逐条修订，等待独立复审。

### 5.23 v13 对 v12 复审意见的实际处置状态（历史，按 v13 真实内容标注）

| 审核项 | v13 实际状态 | 依据与残留 |
|---|---|---|
| V12-K01（tail-loss/rebaseline） | **未闭环（V13-K01）** | 撤销自动继续、加入显式 rebaseline/RecoveredRefs/AcceptedLoss；但 `:434` 把 `lastRebaselinePrevMaxSeq` 放入证据侧，rebaseline 行的 `InjectionSeq=0` 不提升 journalMax，导致恢复后立即重启仍 fail-closed；非初始 request-state 幸存也可能错误 next=1 |
| V12-K02（预算总账/小 outCap） | **文档主体闭环** | M1 先扣 W+M、C5 动态 cap/prefix/omitted、cap=256..1365 独立重算有界；真实 compact wrapper 仍为实现门禁；残留 P3（marker 常量、C2/C5 digestCap 口径） |
| V12-K03（durable fsync/双 rename） | **主体闭环，残留 V13-K02** | 目录 fsync、genesis stateBase/父目录、no-replace、content/meta 双写与半状态 Repair 已写；但步骤①在 meta 前调用完整 Verify，与图片缺 meta 必失败矛盾，新 image Put 无成功路径；同 SHA 不同 Kind/Mime 仍为永久冲突 P2 |
| V12-P2 sentBody 上限 | **未闭环（V13-K03）** | 5 hits/600 chars/maxBytes/SHA 字段已写；`renderMemoryBody` 与 sentBody 双 Wrap，边界必超 maxBytes，registry 可能第三次包装；ExactText 无上界/Err 语义未定义 |
| V12-P2 C3 字段/manifest/full refs | **主体闭环（P2 残留）** | 字段、Count、omitempty、legacy 和有界投影已写；嵌套 JSON tag、Digest/Summary 映射、CreatedAt canonical 仍待实现冻结 |
| V12-P2 condense/累计保真/genesis/空 stateBase/§4 | **主体闭环** | condense 字节/token+prompt 预算、累计有损声明、genesis 失败降级、空/仅 sidecar、§4 接线均已有；细节见 §5.24 |
| V12-P3 其余 | **部分闭环** | maxSummaryCalls=256/additional/LeaseID/多 manifest/UTF-8/requireInstructions 等已补；多 gap、RecoveredRefs schema、applied 判定、O_EXCL 原子性、request-state 证据、文档卫生残留 |
| V9/更早回归 | **原闭环项未回退** | 以 v14 复审为准 |

### 5.24 第十三轮：SPEC v13 设计复审（Kimi REJECT / MiniMax REJECT）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v13-kimi.md`。3 组 P1：① V13-K01 rebaseline 的 `InjectionSeq=0` 不提高 journalMax，恢复后普通重启仍命中 fail-closed，首个 prepared 不可达；非初始 request-state 失 journal 可错误从 1 重用；② V13-K02 A1 Put 在 meta 写入前调用完整 Verify，与图片缺 meta 必失败矛盾，新 image Put 无成功路径；③ V13-K03 `renderMemoryBody`/sentBody 双重包装，边界输入超 maxBytes，registry 再包装。P2：RecoveredRefs 安装判据/applied、artifacts 无 seq+缓存丢失、accept-loss 作用域、JSON tags、CreatedAt canonical 等。
- **MiniMax-M4：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v13-minimax.md`。确认 V13-K01；另列 7 P2（cache 丢失 Seq 重用、未安装 rebaseline 判据、双包装、同 SHA 不同 Kind/Mime 永久冲突、O_EXCL 非原子+genesis 损坏、cap=256/324 指令不可见、ErrMemoryReminderTooLarge/maxBytes<680/ExactText 无上界）与 10 P3。
- 结论：v13 不通过；v14 按 §5.25 修订，等待独立复审。

### 5.25 本稿 v14 对 v13 复审意见的处置表（历史；v14 随后被 §5.26 判定 REJECT）

> v14 实际审核发现 V14-K01..K05（见 §5.26）；v15 审核为 Kimi PASS / MiniMax REJECT（见 §5.28），本表“文档已修”只表示 v15 当稿动作，不代表最终通过；最终状态以 §5.29 为准。

| 审核项 | v14 处置（§） | 状态 |
|---|---|---|
| V13-K01（rebaseline 后重启死锁/request-state） | M1 §3.18.5：`sequenceCoveredMax=max(journalMax,lastRebaselinePrevMax)`；fail-closed 仅当 `evidenceHighWater=max(watermark,cacheNext-1,requestHighWater) > sequenceCoveredMax` 或未文档化空洞/坏链；`lastRebaselinePrevMax` 不再放证据侧；rebaseline 后立即重启（未写新 prepared）必须成功 next=PrevMax+1；非初始 request-state/seq cache 在 journal 缺失时 fail-closed 走 rebaseline；补 requestHighWater/连续 rebaseline/立即重启测试 | 文档已修，待复审 |
| V13-K02（图片 Put 必败） | A1 §3.1.2：步骤①改 `verifyContent`（只校验内容 SHA/Bytes/普通文件/路径，不要求 meta）；meta rename+目录 fsync 后才完整 `Verify(content+meta+Kind/Mime)` 并返回；空 store 首次 image Put、逐 rename/fsync 故障与半状态修复测试 | 文档已修，待复审 |
| V13-K03（sentBody 双包装） | M1 §3.18.2：`renderMemoryBody` 返回未包装 raw；`rawBudget=maxBytes-wrapperOverhead`；唯一 `sentBody=WrapSystemReminder(rawBody)`；`ReminderPayloadProvider`/InjectionRecorder 拥有最终包装，registry 不再包装；ExactText 包装后≤256；ErrMemoryReminderTooLarge 唯一语义（跳过注入、不写 journal/seq、每 run warning、继续 base）；补边界/UTF-8/0-5 hits/maxBytes<680 测试 | 文档已修，待复审 |
| V13-P2 cache 丢失 Seq 重用/Recovered schema | M1 §3.18.5：`RecoveryManifest` artifact 保存全量 RecoveredRefs（RecordID/TextHash/ArtifactSHA/Bytes/HitManifests），行仅存 URI/Count；`PrevMaxSeq` 纳入 `journalMax+RecoveredRefsCount` 与 requestHighWater；cache 缺失且 recovered refs 必须 `--accept-loss`；排除已被 journal 引用 RecordID；Gaps 有序区间数组；UnrecoveredRanges/CoveredThroughWatermark 定义 | 文档已修，待复审 |
| V13-P2 安装判据 | M1 §3.18.5：(四)新增 `rebaseline_applied{EventSeq,PrevEventSeq,RebaselineEventSeq,MemoryManifest,Watermark}`；未安装=无匹配 applied；下代 MemoryLedgerManifest 纳入全部未安装 RecoveredRefs，manifest durable 后写 applied；crash 重放去重；事件 schema/校验/测试补齐 | 文档已修，待复审 |
| V13-P2 cap 低指令可见性 | C1 §3.2.4 + C5 §3.6.4：marker 不 fits 时按 `verbatimCap>=16` 渲染 UTF-8 安全前缀+`...` 并记录 `InstructionPrefixTruncated`；否则 0；最新始终在 manifest；§6 披露低 outCap 仅前缀/manifest | 文档已修，待复审 |
| V13-P3 marker/digestCap/文档卫生 | C5/C2 用实际常量（当前 94 bytes，测试断言）；C2/C5 digestCap 统一 `min(MaxInstructionDigestChars, floor(...))`；§5.17/§5.19/§4 版本引用、§5.23–§5.25、缩进更新 | 文档已修，待复审 |
| 其余 P2/P3（meta 冲突、O_EXCL/genesis 损坏、Creation/CreatedAt canonical、C3 JSON tags、maxSummaryCalls 说明、被引用半状态 CLI 等） | A1 仅用 `link`/rename-no-replace 发布 genesis（删 O_EXCL 等价说法），新增 `--migrate --repair-genesis`；C3 补嵌套字段 tag/映射；§6/§5.25 如实记录残留 P2/P3，不宣称全部关闭 | 部分闭环（P2/P3 残留如实记录） |
| V9/更早回归 | 原 V8/V7/V6/V5/V4/V3 闭环项保持；M2 真实 provider 仍为验收门禁 | 保持 |

### 5.26 第十四轮：SPEC v14 设计复审（Kimi REJECT / MiniMax REJECT）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v14-kimi.md`。5 组 P1：V14-K01 `journalMax+RecoveredRefsCount` 不是历史 Seq 上界、按 RecordID 排除漏新 HitManifest；V14-K02 `rebaseline_applied` 早于 session 安装有崩溃跳过窗口；V14-K03 空 journal 把未知 injection/hit artifact 当孤儿 GC；V14-K04 accept-loss 不能处理旧权威 manifest 内损坏 ref；V14-K05 同 SHA 跨 Kind/Mime 的永久冲突升级为 P1。另确认 V13-K02/K03 直接反例已修，V13-K01 直接谓词已修但恢复不持久。
- **MiniMax-M4：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v14-minimax.md`。确认 V13-K02/K03 闭环；V14-K01 把 RequestOrdinal 空间的 `requestHighWater` 放进 InjectionSeq 谓词/next/PrevMax，导致正常 base-only→注入→重启每次 fail-closed/幻影 gap；另有 6 P2（按 RecordID 排除、ExactText 256 包装只剩 14B、小窗口 0–1 hit、Verbatim 类型未冻结、Kind/Mime、accept-loss 过粗）与 12 P3。
- 结论：v14 不通过；v15 按 §5.27 修订，等待独立复审。

### 5.27 本稿 v15 对 v14 复审意见的处置表（历史）

| 审核项 | v15 处置（§） | 状态 |
|---|---|---|
| V14-K01（Seq 高水位/恢复证据） | M1 §3.18.4/3.18.5：`injection-seq.json` 为权威序号分配高水位（prepared durable 后、attempted 前原子 fsync 更新）；`request-state` 同步 `LastPreparedInjectionSeq`；`preparedHighWater=max(allocatorNext-1, requestStateLastPreparedInjectionSeq, cacheNext-1)`，删除 `requestHighWater`/`RecoveredRefsCount` 推导；allocator/LastPrepared 均失且有未引用 injection/hit artifact → 拒绝 rebaseline、提示新 session；逐 artifact 排除（RecordID 对 Record，HitManifest 按自身 SHA，不再按 RecordID 排除 manifest）；补同 RecordID 多 Seq/多 hits、cache 丢失、base-only→注入→重启测试 | 文档已修，待复审 |
| V14-K02（applied 提交顺序） | M1 §3.18.5：manifest A1 durable → session/checkpoint 原子安装（含新 watermark）→ 再追加 `rebaseline_applied`；未安装判定保持无匹配 applied；逐点 crash 测试 | 文档已修，待复审 |
| V14-K03（空 journal artifact） | M1 §3.18.5：有 genesis 且 journal 缺失/空时任何 injection/hit/recovery artifact 都是非初始证据 → fail-closed，不得 warning/GC/next=1；只有无这些 artifact 且 allocator/request-state 初始才 fresh；补 attempted 后/compaction 前丢 journal/cache/request-state 组合测试 | 文档已修，待复审 |
| V14-K04（accept-loss/旧权威损坏） | M1 §3.18.5：旧权威 manifest/checkpoint 引用的损坏/缺 meta artifact 时 `--rebaseline --accept-loss` 必须拒绝、提示新 session/备份；只允许未引用 recovery artifact 进 `LostArtifacts`；`UnprovenRanges` 仅覆盖真实未证明区间；补损坏发生 watermark 内/外/manifest 自身测试 | 文档已修，待复审 |
| V14-K05（同 SHA 不同 Kind/Mime） | A1 §3.1.2：content 与 use metadata 分离，多不可变 `artifacts/<sha>.meta/<useKey>.json`（useKey=sha256(Kind+"\0"+Mime)）；同 bytes 多 Kind/Mime 合法并存不冲突；已有 content 跳过重写；`Verify(ref)`/`Resolve(uri,hint)` 按 Kind/Mime 选择；fork/import/GC 复制/清理 meta 目录；补跨 Kind/Mime/并发/首次 image 测试 | 文档已修，待复审 |
| V14-P2/P3（ExactText、0–1 hit、Verbatim、request ordinal、marker/digestCap、文档卫生） | M1 §3.18.2：`ExactText` raw≤256（包装后≤498，wrapper 开销约 242B）；§6 披露 0–1 hit/wrapper；C3 `Verbatim []string`、`MemoryRefCount==Count`；M1 request ordinal 由 `LastPreparedInjectionSeq`/allocator 提供 seq 证据；marker 94/digestCap 统一；测试与历史版本更新 | 文档已修，待复审 |
| V13/更早回归 | 原闭环项保持；V13-K02/K03 直接反例已修；M2 真实 provider 仍为验收门禁 | 保持 |

### 5.28 第十五轮：SPEC v15 设计复审（Kimi PASS / MiniMax REJECT）

- **Kimi K3.1 Pro：PASS**；报告 `/tmp/pigo-spec-reports/design-review-v15-kimi.md`。确认 V14-K01..K05 核心设计闭环、MiniMax requestHighWater 跨空间已消除；无 P0/P1。剩余 P2/P3 门禁：recovery event JSON schema、RequestOrdinal 独立恢复、裸 URI 多 non-image 读取、区间裁切、Generation/AcceptedLoss、文档卫生等。
- **MiniMax-M4：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v15-minimax.md`。V15-K01：正常启动谓词是穷举式“仅当…”，未纳入 allocator/LastPrepared 缺失 + 未引用 artifact，journal 非空 tail-loss 会正常启动、Seq 重用/漏收；V15-K02：allocator 只在首次 prepared 后创建，首次注入 Put→prepared 崩溃会 fail-closed 且 rebaseline 被拒。另有 8 P2（cacheNext 未定义、allocator 写失败、拒绝条件矛盾、case③ 删除范围、rebaseline 不提升 allocator、RequestOrdinal、Mime 可空、§4.3 accept-loss 措辞）与 14 P3。
- 结论：v15 未达双方 PASS；v16 按 §5.29 修订，等待重新复审。

### 5.29 本稿 v16 对 v15 复审意见的处置表（历史；v16 随后被 §5.30 判定 REJECT）

> v16 实际审核发现 V16-K01（Kimi/MiniMax）与 V16-K02（MiniMax），本表“文档已修”不代表闭环；最终状态以 §5.31 为准。

| 审核项 | v16 处置（§） | 状态 |
|---|---|---|
| V15-K01（正常启动未引用 artifact） | M1 §3.18.5：正常启动 fail-closed 条件新增一条：**任何未被 journal prepared/terminal 行引用、且未被未安装/已安装 rebaseline RecoveryManifest 引用的 injection/hit/recovery artifact → fail-closed**；journal 非空/空、allocator 缺失/有效都适用；allocator 缺失/损坏 + 未引用 artifact → rebaseline 拒绝并提示新 session；allocator 有效（含 Next=1）→ rebaseline 可恢复；补 journal 非空 tail-loss + allocator/request-state 丢失 + artifacts 幸存测试 | 文档已修，待复审 |
| V15-K02（首次注入 allocator 初态死锁） | A1 §3.1.7 + M1 §3.18.5：genesis 同次 no-replace 创建 `injection-seq.json {Version:1,NextInjectionSeq:1}` 并 fsync；首次 Put→prepared 崩溃留下 allocator Next=1 + 未引用 artifact → 正常启动 fail-closed，但 `--rebaseline` 必须成功（PrevMax=0、next=1，可保守回收/纳入 RecoveredRefs）；补首次 Put 后/prepared 前崩溃与 case③ 删除失败测试 | 文档已修，待复审 |
| V15-P2-01（cacheNext 未定义） | M1 §3.18.5 删除 cacheNext 与“cache 领先”残句；`preparedHighWater=max(allocatorNext-1, requestStateLastPreparedInjectionSeq)`；测试格改 `allocatorNext=9/11`；allocator 写失败路径明确中止 run/不发送/不分配新 key/seq，恢复 `max(allocatorNext, journalMax+1, 内存已分配 max+1)` | 文档已修，待复审 |
| V15-P2-03（拒绝条件矛盾） | M1 §3.18.5：拒绝判定固定为“allocator 缺失/无效且 LastPrepared=0且存在未引用 artifact”，与 watermark/journal 无关；无未引用 artifact 才可用 watermark/journal/request-state 高水位继续；测试格补 fixture | 文档已修，待复审 |
| V15-P2-04（case③ 删除范围） | M1 §3.18.3：仅删除本次尝试**实际新建（Created=true）**且未被 journal/checkpoint/sidecar/RecoveryManifest 传递引用的 artifact；预存/复用 artifact 不删；补同 SHA 复用与递归引用测试 | 文档已修，待复审 |
| V15-P2-05/06/07/08（rebaseline 提升 allocator、RequestOrdinal、Mime、§4.3） | M1 §3.18.5：rebaseline durable 后 allocator 提升到 `PrevMaxSeq+1`+fsync；RequestOrdinal 重建 `max(journal max RequestOrdinal+1, request-state, allocatorNext, PrevMax+1)`；A1 空 Mime 规范化为 `application/octet-stream` 参与 useKey；§4.3 accept-loss 措辞按 §3.18.5 修正 | 文档已修，待复审 |
| V15-P3 其余（ExactText/0–1 hit/Verbatim/Count/前缀/marker/digestCap/文档卫生/中间坏行等） | M1 §3.18.2 exact raw≤256+§6 披露 0–1 hit；C3 Verbatim/MemoryRefCount/PrefixTruncated；C5 94B marker、digestCap；§6 中间链坏行/旧权威损坏/allocator 缺失声明；§5.17/§5.29 历史版本更新 | 部分闭环（P3 残留如实记录） |
| V14/更早回归 | 原 V14-K02/K04/K05、V14-P2 等闭环保持；M2 真实 provider 仍为验收门禁 | 保持 |


### 5.30 第十六轮：SPEC v16 设计复审（Kimi REJECT / MiniMax REJECT）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v16-kimi.md`。确认 V15-K01/K02 直接反例闭合；新 P1 V16-K01：恢复事务空 `RecoveryManifest` 在 rebaseline 行前 durable 后留下未引用 recovery artifact，正常启动 ④ 必然 fail-closed，而 rebaseline 又拒绝，形成死锁。P2/P3 含 recovery/OmittedRange schema、裸 URI 多 meta、坏 meta 修复、条件④执行顺序等。
- **MiniMax-M4：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v16-minimax.md`。V16-K01：条件④把“recovery artifact”纳入但无 `kind=recovery-manifest`/收敛规则，orphan RecoveryManifest 永不可恢复；V16-K02：所有 recovery 命令无 lease 前置，可与活跃 run 并发破坏 EventSeq/Prev 链。另有 10 P2（④ 引用集合窄于 case③、ErrMemoryReminderTooLarge 与 Put 顺序、event schema 字段不一致、allocator 缺失/request-state 写失败/legacy cache 等）与 13 P3。
- 结论：v16 不通过；v17 按 §5.31 修订，等待重新复审。

### 5.31 本稿 v17 对 v16 复审意见的处置表（历史；v17 随后被 §5.32 判定 REJECT）

> v17 实际审核发现 V17-K01（bootstrap 顺序/declared-lost 收敛）与 V17-K02（retention 引用误作 Seq 证明），本表“文档已修”不代表闭环；最终状态以 §5.33 为准。

| 审核项 | v17 处置（§） | 状态 |
|---|---|---|
| V16-K01（RecoveryManifest 孤儿死锁） | M1 §3.18.5/A1 §3.1.3：条件④只检查未引用 **injection/hit artifact**（含旧 MemoryManifest/checkpoint/sidecar/RecoveryManifest 传递引用）；`RecoveryManifest` 自身不是 ④ 触发项；rebaseline 行前崩溃的未引用 RecoveryManifest 正常启动忽略并 GC；空 Refs/LostArtifacts 不写 manifest；重跑 rebaseline 可重算/幂等复用；补逐点 crash/空 manifest/内容不同测试（历史；v21 已改为 Refs/Uses/Lost 三者皆空，Uses-only 必须写 manifest） | 历史 |
| V16-K02（恢复命令无 lease） | M1 §3.18.5 + §4.3：`injection-recover --migrate/--repair-genesis/--rebaseline` 全部先取得 session lease；拿不到即 busy 且不写任何字节；补并发恢复测试 | 文档已修，待复审 |
| MiniMax P2（④引用集合/执行顺序/Err 顺序/event schema/allocator/request-state/legacy） | M1 §3.18.2/3.18.4/3.18.5：ErrMemoryReminderTooLarge 在 Put 之前判定；event schema 统一 `RecoveryManifest/UnprovenRanges/LostArtifacts`；条件④引用集合纳入旧权威/checkpoint/sidecar/传递引用；allocator 缺失且无未引用 artifact 走 `--migrate` 重建、不猜 0；request-state 写失败中止 run；legacy cache-only 仅无注入痕迹且 allocator/request 初始走 migrate；补对应测试 | 文档已修，待复审 |
| RequestOrdinal barrier | M1 §3.18.4/3.18.5：`RequestKey.RequestID=sha256(sessionID|durableTurnIndex|requestOrdinal|runNonce)`，每次 run/lease 随机 runNonce，同 run 重试稳定，跨 run/丢失 request-state 不碰撞；重建仅用 `max(journal RequestOrdinal+1, requestStateNext)`；不把 allocator/PrevMax 当 ordinal 证据 | 文档已修，待复审 |
| V16-P2/P3（UnprovenRanges 裁切、event schema、LostArtifacts、Mime/裸 URI、OmittedRange、文档卫生等） | M1 §3.18.5 定义 `LostArtifact{URI,SHA256,Bytes,Kind,Mime,Reason}`、`RecoveryManifest` schema、`UnprovenRanges=Gaps∩(watermark,PrevMax]`、event/applied 字段统一；A1 Mime 规范化；§6/§5.29–§5.31 更新；P3 残留如实记录（OmittedRange tags、裸 URI 多 meta golden、中间链、Generation 等） | 部分闭环（P2/P3 残留如实记录） |
| V15/V14 及更早回归 | V14-K02/K04/K05、V13-K02/K03、C5/M1 预算、multi-meta、V15-K01/K02 直接反例保持闭环；M2 真实 provider 仍为验收门禁 | 保持 |


### 5.32 第十七轮：SPEC v17 设计复审（Kimi REJECT / MiniMax REJECT）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v17-kimi.md`。V17-K01：genesis 缺失/空 stateBase 时 migrate 被“先 lease”与“genesis 先于 lease.json”双向禁止；V17-K02：retention 引用（旧 MemoryManifest/sidecar/孤儿 manifest）被误作 Seq 覆盖证明，migrate/rebaseline 可在无 Seq 证据时从 1 猜号。另有 event/LostArtifacts schema、migrate next 公式、legacy cache、range golden 等 P2/P3。
- **MiniMax-M4：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v17-minimax.md`。V17-K01：恢复事务对自身 `LostArtifacts` 声明或无法分类的 injection/hit artifact 无收敛规则，`--rebaseline --accept-loss` 成功后正常启动仍可能永久 fail-closed；另有 next/migrate/进程内分配三处公式不一致、recovery event 嵌套/平铺两套、恢复命令持租/重读尾部不足等 P2/P3。
- 结论：v17 不通过；v18 按 §5.33 修订，等待重新复审。

### 5.33 本稿 v18 对 v17 复审意见的处置表（历史；已被 §5.34 REJECT）

| 审核项 | v18 处置（§） | 状态 |
|---|---|---|
| V17-K01（bootstrap lease/genesis 顺序） | A1 §3.1.7 + M1 §3.18.5：新增 `sessionStoreDir/state/.locks/<sessionID>.bootstrap.lock`（位于 stateBase/genesis 外，O_EXCL/TTL）；`--migrate`/`--repair-genesis` 先取 bootstrap lock，再创建 stateBase/genesis/allocator → session lease；`--rebaseline` 用 session lease；全部全程续租，append 前持锁重读；竞争失败 busy 且字节不变；补空/仅 sidecar/genesis 缺失/损坏/并发测试 | 文档已修，待复审 |
| V17-K01（declared-lost/无法分类收敛） | M1 §3.18.5 + A1 §3.1.2/3.1.9：`LostArtifacts` 入 `retentionRefs`，行 durable 后不再触发④/⑤；`RepairArtifacts`/GC 可删除并 warning；扫描枚举统一（meta Kind + content JSON 形态，meta-only/unknown 纳入）；每个未引用 injection/hit artifact 必须恰好进 `Refs` 或 `LostArtifacts`（Reason 枚举）；无法分类 → rebaseline 拒绝不写行；空 Refs+LostArtifacts 才不写 manifest；补声明丢失重启/无法分类/dangling HitManifest 测试（历史；v21 已改为 Refs/Uses/Lost 三者皆空） | 历史 |
| V17-K02（retention vs seqProven） | M1 §3.18.5：拆分 `retentionRefs`（防误删，可含孤儿 MemoryManifest/sidecar）与 `seqProven`（仅 journal、已安装 checkpoint+Verified manifest+watermark、durable rebaseline、allocator/LastPrepared）；⑤ 未覆盖 artifact 且无 allocator/LastPrepared 拒绝；migrate/rebaseline 只接受 seqProven 高水位；补步骤① manifest durable + session 未安装 + 高水位丢失负例与 installed checkpoint 正例 | 文档已修，待复审 |
| P2 next/migrate 公式 | M1 §3.18.5：统一 `nextSeq=max(journalMax,installedWatermark,allocatorHigh,LastPrepared,lastRebaselinePrevMax)+1`；migrate `Next=nextSeq`；运行时 `max(nextSeq,allocatorNext,内存max+1)`；补 `Next>PrevMaxSeq` 测试 | 文档已修，待复审 |
| P2 event schema/lease/schema | M1 §3.18.5：唯一嵌套 schema（事件行可选 `Rebaseline`/`Applied`，不再平铺）；`Rebaseline` 字段、`Applied` 字段、`LostArtifact`/`RecoveryManifest` schema、`AcceptedLoss bool`、`Gaps` 有序区间；恢复命令全程持租/续租、append 前重读、失租不写；补 golden/round-trip/并发/TTL 测试 | 文档已修，待复审 |
| P2/P3 其余（SourceArtifacts、legacy cache、range golden、Generation、裸 URI 多 meta、坏 meta、OmittedRange、文档卫生） | SourceArtifacts 从 RecoveryManifest 删除；legacy 迁移仅初始/无注入痕迹走 migrate；§6/§5.29–§5.33 更新；P3 残留如实记录（OmittedRange tags、Generation、裸 URI 多 meta、中间链、stale `.forking`、扫描复杂度等） | 部分闭环（P3 残留如实记录） |
| V16/V15/V14 及更早回归 | V16-K01/K02 直接反例、V14-K02/K04/K05、V15-K01/K02、V13-K02/K03、C5/M1 预算、multi-meta、ExactText 等保持；M2 真实 provider 仍为验收门禁 | 保持 |


### 5.34 第十八轮：SPEC v18 设计复审（Kimi REJECT；MiniMax 未产出报告）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v18-kimi.md`。V18-K01：bootstrap/migrate 锁与写入顺序不闭合，活跃 session lease 下可能先改 genesis/allocator 再 busy；V18-K02：旧 installedWatermark>0 被当成全局 seqEvidence，可放行 watermark 之后的 unproven artifact 且 PrevMax 停在旧 watermark，无 accept-loss 重用已发送 Seq。另列 bootstrap 测试、event/RecoveryManifest schema、P2/P3。
- **MiniMax-M4**：v18 审核任务未产出报告（无 PASS/REJECT）；v19 重新复审。
- 结论：v18 不通过；v19 按 §5.35 修订，等待双方复审。

### 5.35 本稿 v19 对 v18 复审意见的处置表（历史；已被 §5.36 REJECT）

| 审核项 | v19 处置（§） | 状态 |
|---|---|---|
| V18-K01（bootstrap/migrate 锁序） | M1 §3.18.5：已有 genesis 的 migrate/repair 先取 session lease，活跃即 busy 且不改字节；只有校验通过才写 allocator。genesis 缺失/空 stateBase：bootstrap lock → 非破坏性检查 lease.json → 创建 stateBase/genesis（**不发布 allocator**）→ 获取 session lease → 重读/校验 → 写 allocator；`--rebaseline` 仅 session lease，genesis 缺失要求先 migrate；全程续租、append 前重读、失租不写；补活跃/陈旧 lease、拒绝后字节不变、空/仅 sidecar 测试 | 文档已修，待复审 |
| V18-K02（installedWatermark 全局放行） | M1 §3.18.5：删除全局 `seqEvidence`；按逐 artifact `unprovenArtifacts` 准入：仅首 Put 例外或 `allocatorHigh>journalMax || LastPrepared>journalMax` 可恢复；旧 installedWatermark 只覆盖其已安装 manifest 内 artifact；`PrevMaxSeq`/`nextSeq` 纳入 installedWatermark/allocator/LastPrepared/prev barrier；normal ⑤ 任何 unproven artifact fail-closed；migrate 同准入且失败不发布 allocator；补 W=5+Seq6 负例/installed manifest 正例/首 Put 例外/拒绝后重跑测试 | 文档已修，待复审 |
| P2/P3（LostArtifacts 双写一致性、Reason 枚举、orphan 测试、case②、schema golden、lease、range、文档卫生） | M1 §3.18.5：LostArtifacts 与 RecoveryManifest 深相等且与 Refs 不相交、Reason 去掉 unclassifiable（无法分类拒绝）、orphan manifest 测试拆分、case② 删除、唯一嵌套 event schema/Version+golden、CoveredThroughWatermark 定义、bootstrap/lease 续租重读；§5.33/§5.35 与 §4.1 版本更新；其余 P3 如实记录 | 部分闭环（P3 残留如实记录） |
| V17/V16/V14 及更早回归 | V17-K02 seqProven 定义、V17-K01 declared-lost 收敛、V16-K01/K02、V14-K02/K04/K05、V15-K01/K02、V13-K02/K03、C5/M1、multi-meta、ExactText 等保持；M2 真实 provider 仍为验收门禁 | 保持 |


### 5.36 第十九轮：SPEC v19 设计复审（Kimi REJECT；MiniMax 未产出报告）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v19-kimi.md`。
  - **V18-K01/K02 直接反例**：Kimi 确认已在 M1 正文实质修复（已有 genesis 先 lease、缺 genesis bootstrap→lease→allocator；逐 artifact unproven 准入 + W=5/Seq6 负例）。
  - **V19-K01（P1）**：durable `LostArtifacts` 被当成永久物理删除授权；删除失败后同 bytes 再 Put 修复并经 prepared/install 成为新 durable ref，下一轮 Repair/GC 仍按旧 Lost 删除 content+整个 meta 目录，破坏新 journal/checkpoint 与其它 `(Kind,Mime)` 多用途。
  - 其余 P2/P3：event Version/tags/golden、legacy cache-only、range golden、OmittedRange schema、Generation/坏 meta、裸 URI 多 meta golden、stale `.forking`、扫描上界、condense 有界摘录、Summary/Digest reader、Hit 截断/HitOmittedCount、§5.35 诚实性等。
- **MiniMax-M4**：v19 审核任务未产出报告（无 PASS/REJECT）；v20 重新复审。
- 结论：v19 不通过；v20 按 §5.37 修订，等待双方复审。

### 5.37 本稿 v20 对 v19 复审意见的处置表（历史；已被 §5.38 REJECT）

| 审核项 | v20 处置（§） | 状态 |
|---|---|---|
| V19-K01（LostArtifacts 永久删除授权/multi-meta/复活） | A1 §3.1.2/§3.1.9、M1 §3.18.5：`LostArtifacts` 改为 **quarantine-only**，只作 ④/⑤豁免与可见 warning，**Repair/GC 永不自动删除 content 或任何 meta**；后续同 bytes Put/Verify/prepared/install 合法，后续 RecoveryManifest.Refs 相交以当前有效引用为准；第二 `(Kind,Mime)` use 不受影响；只有 `Store.Delete` 清理；补 Lost→删除失败→Put 复活→prepared/install→Repair/GC 保留、第二 use 保留、二次清理测试 | 文档已修，待复审 |
| V18-K01/K02 回归 | 保持 v19 的 bootstrap 全序与逐 artifact 准入；修正 `bootstrap 仅 genesis 缺失时` 残句（`--rebaseline` 缺 genesis 明确拒绝）、`:82` 初始化交叉引用、manifest 级 Seq≤watermark 不变量、`:445` bootstrap 顺序与 legacy cache-only 规则；补 stale lease/扫描超 TTL 失租字节快照、active/竞争测试 | 直接反例保持；P2 已修 |
| 事件/Manifest/Range schema 与 golden | M1 §3.18.2/§3.18.5：row Version=1、tags/unknown-field 拒绝、Rebaseline/Applied 互斥、LostArtifacts 深相等且 Refs 互斥、Count/RecoveredRefsCount 不变量、Gaps/UnprovenRanges 合并排序/裁切 golden、RecoveryManifest Version/tags、OmittedRange 统一 canonical schema、Range golden | 已修待复审 |
| legacy cache-only/Generation/坏 meta/裸 URI/stale `.forking`/扫描上界 | A1/M1/§4.3：legacy `{Version:1,Next=N}` 校验与迁移顺序、刷新拒绝不改字节；Generation 初值 1、不可覆盖；坏 meta 仅未引用可修复；裸 URI 多 non-image/image golden；stale `.forking` TTL+pid；扫描 O(A+M+J+Refs)/上限 200000/4GiB/120s 与续租；补测试 | 已修待复审 |
| Summary/Digest reader、Hit 截断/HitOmittedCount、condense 摘录、文档诚实性 | C3 §3.4/C1/C2/M1：legacy Summary 归一/冲突拒绝、新写只 Digest；Hit 600B 显式 `…[truncated]`、HitOmittedCount 入 prepared/SentBody；condense head/tail 2048+固定 marker；§5.35/§5.36 诚实记录，未闭环 P3 保留 | 已修；P3 残留如实记录 |
| V17/V16/V15/V14 及更早回归 | seqProven/declared-lost 启动收敛、bootstrap/allocator、V14-K02/K04/K05、V15-K01/K02、multi-meta、C5/M1 预算、ExactText、M2 验收门禁保持 | 保持 |


### 5.38 第二十轮：SPEC v20 设计复审（Kimi REJECT；MiniMax 未产出报告）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v20-kimi.md`。
  - V19-K01 的 artifact 级 Lost 复活/multi-meta/二次 Repair 直接反例已闭环；V18 锁序保持。
  - **V20-K01（P1）**：`GCState` 以“无 JSONL”单独删除活跃首 turn/未发布 Import/Fork state；`.forking` TTL+pid 不能作为跨进程互斥，活复制超 TTL 可被误删；Import 无 marker。
  - **V20-K02（P1）**：旧 manifest 成员资格不能证明同内容后续复用的 Seq；M0 已含 X/H 后 Seq6 复用 X/H、journal6/allocator/request 丢失时 unprovenArtifacts 为空，migrate 可从旧 W=5 发布 Next=6。
  - **V20-K03（P1）**：新 writer 只写 Digest，而现有 SDK/hostwire 仅识别 Summary；直接 wire round-trip 会静默清空累计指令。
  - 其余 P2/P3：RecoveryManifest.Count schema、外层 row/tags/XOR 范围、扫描真实字节/ctx、quarantine 成本披露、坏 genesis/坏 Use 终态、stale bootstrap lock、HitOmittedCount 口径、文档卫生。
- **MiniMax-M4**：v20 审核任务未产出报告（无 PASS/REJECT）；v21 重新复审。
- 结论：v20 不通过；v21 按 §5.39 修订，等待双方复审。

### 5.39 本稿 v21 对 v20 复审意见的处置表（历史；已被 §5.40 REJECT）

| 审核项 | v21 处置（§） | 状态 |
|---|---|---|
| V20-K01（GCState/Import/Fork 竞态） | A1 §3.1.6/3.1.9：跨进程 OS 文件锁 `state/.locks/<id>.lifecycle.lock`（flock/LockFileEx，崩溃自动释放）；普通 session 从 genesis/任何 state 写入及 JSONL 发布前持**共享锁**到 lease/run 结束；GC 取得**排他锁**后重查；**无 JSONL 不等于可删**，含任何 durable state 的合法首 turn/crash state 只报告/保留；仅空目录或死 `.copying` 死事务原子 quarantine；Fork/Import 使用同一 `.copying` 事务与排他锁、Verify、原子 JSONL 发布；TTL/pid 不参与安全判定；源活跃 busy；补跨进程/首 turn/超 TTL/死事务/竞争测试 | 文档已修，待复审 |
| V20-K02（incarnation Seq 证明） | A1/M1 §3.18.2/§3.18.5：每次 prepared 前强制 Put **InjectionUse**（含 Seq/RequestID/RunNonce/RecordID/HitManifestURI）并 Verify/fsync；`Use` 是 Seq 证据，旧 manifest 成员资格只作内容/retention；`seqProven/nextSeq/PrevMax/evidenceHighWater` 纳入 `useMax/Use`；`unprovenUses`；历史注入且 allocator/LastPrepared 缺失必须 `useMax>journalMax`，否则拒绝；RecoveryManifest 增 `Uses/UseCount`；补 M0 同 X/H→Seq6 复用→tail-loss（Use 幸存/丢失/旧 allocator 快照）强制负例 | 文档已修，待复审 |
| V20-K03（Digest/Summary/SDK 兼容） | C3 §3.4：保留公共 `Summary`，新写迁移期双写 `summary==digest`；统一 `DigestValue()/SetDigest()`；所有 Render/IsEmpty/Note/compaction/rebuild/hostclone/hostwire/hostconvert 改用访问器；hostwire `toWire`/`fromWire` 适配；Manifest/Refs 不穿 wire，host durable ledger 重新水合，缺失 fail-closed；补直接构造→wire→render/compact 与旧 reader/冲突测试 | 文档已修，待复审 |
| P2/P3（schema/count/scan/quarantine/终态/文档） | M1：RecoveryManifest 正文 `Count`、外层 row tags/七类事件 golden、Recovery 事件 XOR 仅限 recovery、普通事件二者皆无、扫描按实际字节/chunk ctx/Refs 上限、Use case③ 清理边界、HitOmittedCount 审计口径；§6 增 quarantine 成本/坏 Use/多文件回退/Digest 兼容说明；§5.27/§5.33/§5.37 标历史；其余 P3 如实记录 | 部分闭环（P3 残留如实记录） |
| V19/V18/V17/V14 及更早回归 | Lost quarantine-only、bootstrap 全序、逐 artifact 准入、seqProven/retention、multi-meta、Use 无丢失、V14-K02/K04/K05、V15-K01/K02、C5/M1 预算、ExactText、M2 验收门禁保持 | 保持 |


### 5.40 第二十一轮：SPEC v21 设计复审（Kimi REJECT；MiniMax 未产出报告）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v21-kimi.md`。
  - V20-K01 的 lifecycle/GC 核心机制与 V20-K02 的 Use 概念、V20-K03 的 Digest 字符串兼容已加入，但仍有六组 P1：
  - **V21-K01**：lifecycle 锁只写“创建/追加发布”，未覆盖 Store 现有全部 JSONL 整文件 mutation（SetTitle/Save/SaveEntries/Append/AppendBranch/compaction install/迁移），idle SetTitle 可与 Delete 竞态复活悬空 JSONL。
  - **V21-K02**：Uses-only 恢复必须写 `RecoveryManifest.Uses`，却被“空 Refs+Lost 不写 manifest”禁止；主 fixture 无法序列化。
  - **V21-K03**：强制 Use 写序后，Use1 durable→prepared 前崩溃不能再走 PrevMax=0/next=1 首 Put 例外，旧断言矛盾。
  - **V21-K04**：旧有效 allocator/request 快照与 Use6 同时丢失时本地仍发布 Next=6；§6 承认无法证明却无可执行门禁。
  - **V21-K05**：A1 通用 Repair/GC 可删除未引用 Use 半状态，与“Use 永不删除”冲突；case③ 缺 UseURI/UseSHA 匹配与完整引用图。
  - **V21-K06**：旧二进制写回会剥离新 Manifest/Refs（schema v4 门禁缺失）；hostwire 投影后再次 compact 会丢 durable refs（缺 projection 标记/水合边界）；DigestValue 直接吞冲突。
  - 其余 P2/P3：锁序统一、event XOR 范围/七类 row tags、MaxArtifactBytes、bootstrap stale lock、`.forking` 测试措辞、HitOmittedCount 断言、文档诚实性。
- **MiniMax-M4**：v21 审核任务未产出报告（无 PASS/REJECT）；v22 重新复审。
- 结论：v21 不通过；v22 按 §5.41 修订，等待双方复审。

### 5.41 本稿 v22 对 v21 复审意见的处置表（历史；已被 §5.42 REJECT）

| 审核项 | v22 处置（§） | 状态 |
|---|---|---|
| V21-K01（全 JSONL writer 竞态） | A1 §3.1.6/3.1.9：Store 唯一 `withSessionMutation(id, fn)` 从初始 Load/check 到最终 atomicWrite rename+fsync 持 lifecycle 共享锁；覆盖 Save/SaveEntries/Append/AppendBranch/SetTitle/SetTitleSeed/compaction install/迁移/创建；禁止裸写；Delete/GC/Fork/Import 排他；补两 Store/两进程逐 writer 竞争测试（含 SetTitle 已 Load 后 Delete） | 文档已修，待复审 |
| V21-K02（Uses-only manifest） | M1 §3.18.5：唯一空 manifest 谓词改为 `len(Refs)==0 && len(Uses)==0 && len(LostArtifacts)==0`；Uses-only 必须写（Count=0/UseCount=1/RecoveredRefsCount=0）；orphan/Applied/GC 同步；补 Refs=0/Lost=0/Uses=1/多 Uses/行前 crash/行后重启/二次 rebaseline 测试 | 文档已修，待复审 |
| V21-K03（Use crash 分格） | M1 §3.18.5：首次崩溃分三格：Record/Hit 后 Use 前（无 Use）→PrevMax=0/next=1；Use1 后 prepared 前→Use 消耗 Seq，需 accept-loss，PrevMax=1/Gaps=1..1/Unproven=1..1/Uses=[Use1]/next=2；prepared1 后 allocator 前→journal1/Use1 无空洞。fresh 排除未引用 Use；首 Put 例外要求 useMax=0 | 文档已修，待复审 |
| V21-K04（整组回退不可检测） | M1 §3.18.5/§6：明确可检测边界（Use6/journal6/allocator/LastPrepared 任一幸存）；整组回退到一致旧快照在本地不可区分，显式声明威胁模型外/灾难恢复，可能重号，不声称阻止；删除不可能触发的检测断言，保留旧快照+Use6 幸存负例；测试不再写虚假拒绝 | 文档已修，待复审 |
| V21-K05（Use 清理冲突） | A1 §3.1.9/M1 §3.18.2/3.18.3：通用 Repair/GC 永不删除 Use content/meta；仅 case③ 自有本次 Created=true、prepared 确定未 durable、全量引用图（含其它 Uses）无引用可删；prepared 重读匹配 UseURI/UseSHA；Use 不可变（除该例外）；补 direct Repair/GC 保留与旧 Use 引用同 SHA Record 测试 | 文档已修，待复审 |
| V21-K06（v4 门禁/wire 投影/Digest） | C9/C3：含新 durable refs 的 session 写 SessionHeader.Version=4；旧 reader >3 fail-closed 且旧字节不变；v1/v2/v3 迁移；v4 禁止降级；hostwire `Projection=true` 非持久化，compact/rebuild/install/save/canonical 拒绝 `ErrWireProjectionNotDurable`，必须 `HydrateFromDurable` 校验 Manifest/MemoryManifest/Refs 或 fail-closed；`ValidateDigest`/`DigestValue() (string,error)` 边界冲突 typed error；补 non-empty manifest wire 测试 | 文档已修，待复审 |
| P2/P3（锁序/bootstrap/scan/event/文档） | 统一 lifecycle→bootstrap→lease；bootstrap 改 OS 锁+OwnerToken 无 TTL 抢占；MaxArtifactBytes=64MiB；扫描实际字节/chunk ctx/Refs；event 仅 recovery XOR、七类 golden；stale `.forking` 以真实 OS 锁为准；Import 可恢复失败 vs crash `.copying`；HitOmittedCount 审计/sentBody 分断言；§5.39 标历史；其余 P3 如实记录 | 部分闭环（P3 残留如实记录） |
| V19/V18/V17/V14 及更早回归 | Lost quarantine-only、bootstrap 全序、逐 artifact 准入、seqProven/retention、multi-meta、V14-K02/K04/K05、V15-K01/K02、C5/M1 预算、ExactText、Use 证据、M2 验收门禁保持 | 保持 |


### 5.42 第二十二轮：SPEC v22 设计复审（Kimi REJECT；MiniMax 未产出报告）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v22-kimi.md`。
  - V21-K02/K03/K04 主反例、V21-K05 主路径已闭环；但仍有四组 P1：
  - **V22-K01**：lifecycle 共享锁不互斥 JSONL writer，两 Store/两进程可并发 read-modify-write 丢更新。
  - **V22-K02**：Fork/Import 持排他锁却被要求再经取共享锁的唯一 guard，形成自死锁或违反禁止裸写。
  - **V22-K03**：v4 header 门禁对 HEAD 旧二进制无效：`loadHeader` 不检查高版本，旧 SetTitle/Save/SaveEntries 可将合法 v4 重写为 v3。
  - **V22-K04**：`Projection json:"-"` 经再一次 agentcore JSON round-trip 丢失，随后缺 Manifest 的投影被当 legacy；Hydration 缺稳定身份和逐字段匹配；Digest 的 Render/Note/IsEmpty/toWire error 传播未冻结。
  - P2/P3：M1 锁序残句、外层 row JSON tags、Use 全量 tags、MaxManifestBytes/恶意 Count、Import 失败 marker 措辞、Digest API 错误传播、旧测试。
- **MiniMax-M4**：v22 审核任务未产出报告（无 PASS/REJECT）；v23 重新复审。
- 结论：v22 不通过；v23 按 §5.43 修订，等待双方复审。

### 5.43 本稿 v23 对 v22 复审意见的处置表（历史；已被 §5.44 REJECT）

| 审核项 | v23 处置（§） | 状态 |
|---|---|---|
| V22-K01（writer×writer） | A1 §3.1.6/3.1.9：新增每 session 跨进程排他 `mutation.lock`；所有 JSONL mutation 从首次 Load/check 到最终 rename+fsync 持 mutation 排他，writer 之间串行化或 busy；补两 Store/两进程 Append×Append/Append×SetTitle/AppendBranch×SetTitle/Append×compaction/Save×SaveEntries 测试 | 文档已修，待复审 |
| V22-K02（Fork/Import 锁重入） | A1 §3.1.6/3.1.9：冻结两级 API——公共 `withSessionMutation` = lifecycle 共享+mutation 排他；`withExclusiveSession` = lifecycle 排他+mutation 排他；内部 `sessionMutationLocked(mutationCtx, fn)` 供 Fork/Import/ImportWithSource 发布，Locked 不再加锁；ImportWithSource 使用内部 `saveEntriesLocked`；全程锁序 lifecycle→bootstrap→lease→mutation；补真实 Import/Fork 成功/crash/超时/两进程测试 | 文档已修，待复审 |
| V22-K03（旧二进制覆写 v4） | C9 §3.10：v4 session 写到独立 `sessionStoreDir/context-v4/<id>.jsonl` 根；旧 HEAD Store 只扫描 legacy 根不递归，无法寻址/覆写 v4；新 Store 优先 v4；v3→v4 迁移写 v4 后将 legacy rename `.v3.migrated`；两者并存 v4 权威+warning；验收用未修改 HEAD 二进制实跑 SetTitle/Save/SaveEntries，v4 字节不变、旧 List 不显示 v4 | 文档已修，待复审 |
| V22-K04（Projection/JSON/Hydrate/Digest） | C3 §3.4：hostwire 返回 `ProjectedHistory` 包装；包装及消息 `MarshalJSON` 遇到 Projection 返回 `ErrWireProjectionNotDurable`（不得 `json:"-"` 静默丢）；展示 DTO 不可 compact/rebuild/install/save；`HydrateFromDurable` 强制 sessionID+checkpoint Identity+entry 身份/顺序/字段逐项匹配，再替换 durable refs；错身份/缺页/不一致 fail-closed；内部 Render/Note/IsEmpty 改 Checked 返回 error，toWire/fromWire/compact/install 传播 typed error，公共线协议字段不变；补 wire→JSON→compact 负例与非空 Manifest/ToolResult 水合测试 | 文档已修，待复审 |
| P2/P3（锁序/row tags/Use/limits/文档） | M1 锁序统一 lifecycle→bootstrap→lease→mutation；外层 event row 完整 JSON tags/七类 golden；Use 全量 tags/校验；MaxManifestBytes=16MiB、MaxArtifactBytes=64MiB、恶意 Count 不预分配；Import 可恢复失败 vs crash `.copying` 措辞；Digest 错误传播说明；§5.41 标历史；其余 P3 如实记录 | 部分闭环（P3 残留如实记录） |
| V19/V18/V17/V14 及更早回归 | Lost quarantine-only、bootstrap 全序、逐 artifact 准入、seqProven/retention、multi-meta、Use 证据、V21-K02..K05、V14-K02/K04/K05、V15-K01/K02、C5/M1 预算、ExactText、M2 验收门禁保持 | 保持 |


### 5.44 第二十三轮：SPEC v23 设计复审（Kimi REJECT；MiniMax 未产出报告）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v23-kimi.md`。
  - V22-K02 的 Fork/Import 重入、V22-K03 的旧 HEAD 同路径覆写、V21-K02..K05 等主要反例已闭环；仍有三维 P1：
  - **V23-K01**：排他 mutation 锁只串行化，无 stale-base/CAS；Save×SaveEntries 形成陈旧整文件快照，A 释放锁后 B 仍可覆盖。
  - **V23-K02**：v4+legacy 双根稳态下 Delete 仍是单 JSONL 协议，删除 v4 后 fallback legacy 可复活悬空 refs；`.v3.migrated`/tombstone 未定义。
  - **V23-K03**：`HydrateFromDurable` 无可验证 durable entries/snapshot 数据源，漏恢复 `InjectionWatermark/MemoryRefCount/Coverage/replay` 等字段；live event 与历史投影未分离。
  - P2/P3：复合两 ID guard、TLL、旧 header 版本拒绝误述、Digest/旧测试改造等。
- **MiniMax-M4**：v23 审核任务未产出报告（无 PASS/REJECT）；v24 重新复审。
- 结论：v23 不通过；v24 按 §5.45 修订，等待双方复审。

### 5.45 本稿 v24 对 v23 复审意见的处置表（历史；已被 §5.46 REJECT）

| 审核项 | v24 处置（§） | 状态 |
|---|---|---|
| V23-K01（stale-base/CAS） | C9 §3.10：v4 `SessionHeader.Revision`；输入 Revision=ExpectedRevision（0=absent 新建）；mutation 锁内重读比对，匹配才写 R+1，否则 `ErrSessionMutationConflict`/`ErrSessionRevisionRequired`；Save/SaveEntries 用 header.Revision 作 base，Replace/Append/SetTitle 基于最新合并；补 B 在 A 释放锁后写陈旧快照的 Save×SaveEntries/Save×Save/SaveEntries×SaveEntries 强制冲突测试 | 文档已修，待复审 |
| V23-K02（双根 Delete/tombstone） | A1 §3.1.9/C9：Delete 取 withExclusiveSession，先持久化 `.tombstones/<id>.json`，再删除/移走 v4/legacy/`.v3.migrated`/备份，最后清 stateBase；tombstone 由所有 Load/LoadPath/Exists/List/ListResumable/Preview/Export/Fork/Import/GC 先检查，禁止 fallback 复活；仅显式 `CreateReuse` 清 tombstone；GC 双根+tombstone；补各 crash 点/旧 HEAD 重建 legacy/显式复用测试 | 文档已修，待复审 |
| V23-K03（Hydration 数据源/全字段） | C3 §3.4：`ProjectedHistory` 携带 sessionID/snapshotID/revision/leaf/page/entryIDs/hashes；新增 `DurableSnapshot`/`SessionStore.SnapshotForHydration`（lifecycle 共享+mutation 排他稳定快照，完整 Entries/CheckpointIdentities/hash）；`HydrateFromDurable(projection, durable, artifactStore)` 先校验身份/分页/字段比对，再返回完整 durable 深拷贝，保留 Manifest/Refs/MemoryManifest/InjectionWatermark/MemoryRefCount/Coverage/DigestOmitted/完整 thinking replay/ToolResult Details 等；缺失 fail-closed；live event 用独立 `LiveTurnProjection`；补非零字段/多 checkpoint/分页/错身份测试 | 文档已修，待复审 |
| P2/P3（复合锁/文档/旧测试） | A1：`withExclusiveSessions(ids)` 按路径排序取得 lifecycle+mutation、逆序释放；TLL→TTL；移除“HEAD 旧二进制会拒绝版本”误述，v4 安全仅依赖独立根+tombstone；旧 hostwire/live 测试改造列入测试；其余 P3 如实记录 | 部分闭环（P3 残留如实记录） |
| V22-K01..K04、V21-K01..K06、V19/V18/V20 回归 | 原直接反例保持；V22-K02/K03、V21-K02..K05 已闭环；V22-K01 由 Revision/CAS 补强、V22-K04 由 DurableSnapshot 补强 | 保持/待复审 |


### 5.46 第二十四轮：SPEC v24 设计复审（Kimi REJECT；MiniMax 未产出报告）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v24-kimi.md`。
  - V23-K03 的 DurableSnapshot/全字段深拷贝/live-history 分离直接反例已闭环；V22-K02/K03、V21-K02..K05 等保持。
  - **V24-K01（P1）**：CreateReuse 重置 Revision=1，删除前旧快照 Revision=1 可在新 incarnation 通过 CAS，覆盖新会话并复活已删 refs（ABA）。
  - **V24-K02（P1）**：`AppendCompactedContext` 未校验 ExpectedRevision/ExpectedLeaf；并发 Append 后旧压缩仍可安装，把新 entry 留在旁支退出活跃路径。
  - **V24-K03（P1）**：CreateReuse 先清 tombstone 后建 v4 的窗口可被旧 HEAD 写入 legacy，crash 后 fallback 暴露。
  - P2/P3：legacy 与 Revision 规则、公共 wire 无身份只能 display-only、旧 reader 版本拒绝误述、live 调用点、DurableSnapshot 形状、CreateReuse 备份枚举与文档卫生。
- **MiniMax-M4**：v24 审核任务未产出报告（无 PASS/REJECT）；v25 重新复审。
- 结论：v24 不通过；v25 按 §5.47 修订，等待双方复审。

### 5.47 本稿 v25 对 v24 复审意见的处置表（历史；已被 §5.48 REJECT）

| 审核项 | v25 处置（§） | 状态 |
|---|---|---|
| V24-K01（CreateReuse ABA） | C9 §3.10/A1 §3.1.9：v4 header 增 `Incarnation`（每次新建/复用随机 128-bit，永不复用）；CAS token 固定 `{SessionID,Incarnation,Revision}`；CreateReuse 生成新 Incarnation；旧快照即使 R 相同/延迟达到同 R 仍 `ErrSessionMutationConflict`；Hydration identity 也纳入 Incarnation；补旧 R=1/R=N ABA、旧 projection 拒绝测试 | 文档已修，待复审 |
| V24-K02（compaction base CAS） | C9 §3.10：`AppendCompactedContext`/compaction install 必须传与压缩输入同次读取的 `ExpectedIncarnation,ExpectedRevision,ExpectedLeaf`，mutation 锁内校验当前 Incarnation/Revision/最新 active leaf 全相等才安装，否则 `ErrSessionMutationConflict`、不建分支、调用方重新审计压缩；补 Append/AppendBranch/SetTitle 先行释放锁后旧 compaction 安装冲突、X 仍在 active path 测试 | 文档已修，待复审 |
| V24-K03（CreateReuse 崩溃原子性） | A1 §3.1.9：tombstone 状态机 `deleted|reusing` 含 NewIncarnation/OwnerToken；CreateReuse 在 tombstone 仍隐藏全部表示时先 no-replace 发布 v4→fsync→清理 legacy/备份→最后清 tombstone；各 crash 点可重入校验同 NewIncarnation 完成；旧 HEAD 写 legacy 始终隐藏/被清理；显式 CreateReuse 是唯一 locked 例外；补每 crash 点×旧 HEAD 写 legacy 测试 | 文档已修，待复审 |
| P2/P3（legacy/wire/hydration/文档） | C9：新 Store 对 legacy v3 只读，任一 mutation 先迁移 v4 并 CAS；C3：公共 wire 缺身份路径永远 display-only、仅同 host 进程 DurableSnapshot 可 Hydrate，不填零身份；旧 reader 文案改“不寻址 context-v4、v4 字节不变”，删除版本拒绝误述；live 用 LiveTurnProjection；DurableSnapshot 明确全树/ActivePath/分页/空历史/SnapshotHash/Incarnation；CreateReuse 加入 writer 名单与备份/temp 统一枚举；修 mardown→删除 marker；其余 P3 如实记录 | 部分闭环（P3 残留如实记录） |
| V23-K01..K03 与更早回归 | 普通 Save CAS、双根 Delete/tombstone、DurableSnapshot/全字段 Hydration 保持；V19/V18/V14/V15/C5/M1/Use 主路径保持 | 保持/待复审 |


### 5.48 第二十五轮：SPEC v25 设计复审（Kimi REJECT；MiniMax 未产出报告）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v25-kimi.md`。
  - V24-K01..K03 原始反例（Save CAS/Incarnation、compaction base、CreateReuse tombstone 顺序）均已实质修复；V23-K03 等保持。
  - **V25-K01（P1）**：Incarnation 保护未覆盖 `Append`/`AppendBranch`；旧代调用方在 Delete→CreateReuse 后可按“最新 Revision”合并旧消息/refs 进入新代，不触发 CAS 并复活已删除 refs。
  - P2/P3：ActiveLeaf 权威来源未定义（TipLeaf vs Header），legacy 迁移需两阶段且不可伪造 base，tombstone 严格 schema/清后 crash 语义，普通 run 共享锁与 withSessionMutation 重入/释放，重复 ID guard，CAS 溢出/rand 失败等。
- **MiniMax-M4**：v25 审核任务未产出报告（无 PASS/REJECT）；v26 重新复审。
- 结论：v25 不通过；v26 按 §5.49 修订，等待双方复审。

### 5.49 本稿 v26 对 v25 复审意见的处置表（历史；已被 §5.50 REJECT）

| 审核项 | v26 处置（§） | 状态 |
|---|---|---|
| V25-K01（Append/AppendBranch incarnation ABA） | C9 §3.10：**所有** mutating API（Append/AppendBranch/SetTitle/SetTitleSeed/AppendCompactedContext）必须传 `Expected{SessionID,Incarnation,Revision}`（来自 SessionHandle/Load）；锁内全等校验，否则 `ErrSessionMutationConflict` 不写；AppendBranch 即使 parent="" 也校验 Incarnation，非空 parent 必须在当前树；SetTitle/SetTitleSeed 也校验代次；旧便捷 Append(id,...) 拒绝或只收 handle；成功路径新增 refs ArtifactStore Verify；补旧代含 refs 消息 Delete→CreateReuse→旧 Append/AppendBranch/SetTitle 全部冲突、新代 R=1/R=N、两进程测试 | 文档已修，待复审 |
| P2-1 ActiveLeaf 权威 | C9 §3.10/C3：明确 `ActiveLeaf=TipLeaf(entries)`（最后写入非空 entry，空树 `""`），Append/AppendBranch/compaction 后新 tip，SetTitle 不改树；SnapshotHash 覆盖 Header+完整有序 entries；DurableSnapshot/compaction/Hydration 全部使用同一算法；补空树/追加/分支/压缩/SetTitle golden | 文档已修，待复审 |
| P2-2 legacy 两阶段迁移 | C9 §3.10：新 Store 对 legacy v3 只读，Save/SaveEntries 对 legacy 返回 `ErrSessionMigrationRequired`；显式 `MigrateLegacy` 锁内读取/校验 hash→expected-absent v4（新 Incarnation/R=1/LegacyContentHash）→legacy rename→返回 handle；旧 HEAD 窗口变更检测冲突；MigrateAndAppend 同锁最新合并；禁止伪造 base | 文档已修，待复审 |
| P2-3 tombstone schema/末段 crash | A1 §3.1.9：统一严格 schema（Version/SessionID/State deleted|reusing/OldIncarnation/NewIncarnation/OwnerToken/StartedAt/CompletedAt?），损坏/ID/State/缺 NewIncarnation fail-closed；deleted→reusing 原子 fsync；已有 v4 不对 Incarnation 隔离报错；清 tombstone 后目录 fsync；清后响应前 crash 重试返回 `ErrSessionAlreadyExists`，无 fallback；备份/temp 精确枚举 | 文档已修，待复审 |
| P2-4 共享锁重入/释放 | A1 §3.1.9：run 持有 `LifecycleToken` 复用；`withSessionMutation` 接受 held token 只取 mutation、独立 fd/refcount，不误释放 run 共享锁；idle writer 自行 acquire；`withExclusiveSessions` 重复/相同 ID 去重或拒绝；测试 Delete 等待时 run 内 Save/Append 无死锁、Windows | 文档已修，待复审 |
| P3/实现门禁 | CAS 精确三元表达式、uint64 溢出/crypto/rand 失败；Projection 未导出 provenance/展示 DTO；真实 live/hostclone/rebuild 调用点改造；event/limits/Use 等保持 | 部分闭环（P3 残留如实记录） |
| V24-K01..K03 与更早回归 | 默认 Save CAS/Incarnation、compaction base、CreateReuse tombstone 顺序、V23-K01..K03、V19/V18/V14/V15/C5/M1/Use 主路径保持 | 保持/待复审 |


### 5.50 第二十六轮：SPEC v26 设计复审（Kimi REJECT；MiniMax 未产出报告）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v26-kimi.md`。
  - V25-K01（旧代 Append/AppendBranch ABA）直接反例已实质闭环；V24/V23/V22/V21/V20/V19/V18 主要回归保持。
  - **V26-K01（P1）**：`MigrateLegacy` 的 hash→rename 不是对旧 HEAD 原子；旧 HEAD 可在最终 hash 与 rename 间写入，迁移随后把新内容改名备份、以旧 v4 成功返回；或 v4 已发布后冲突无法按 expected-absent 重试。无持久 migrating 状态/可恢复续作。
  - P2/P3：DurableSnapshot 按 ID 排序 vs TipLeaf 写序冲突；严格 CAS 与“最新合并”文字/测试矛盾；tombstone 双 schema 未统一；AppendBranch 空 parent/保树语义；重复 ID guard、CAS 溢出/rand 失败须入正文。
- **MiniMax-M4**：v26 审核任务未产出报告（无 PASS/REJECT）；v27 重新复审。
- 结论：v26 不通过；v27 按 §5.51 修订，等待双方复审。

### 5.51 本稿 v27 对 v26 复审意见的处置表（历史；已被 §5.52 REJECT）

| 审核项 | v27 处置（§） | 状态 |
|---|---|---|
| V26-K01（MigrateLegacy 旧 HEAD 窗口） | C9 §3.10/A1：明确迁移要求旧 HEAD 进程全部停止（显式命令警告；迁移完成后并发旧写不在保证范围）；实现持久 `migrating` tombstone（MigrationID/NewIncarnation/OldContentHash/LegacyBackupName），tentative v4 在 tombstone 隐藏下发布（Header 携带 MigrationID/LegacyContentHash）；legacy rename 后重读备份重算 hash，H1!=H0 或 legacy 根新内容→abort：quarantine tentative v4、恢复最新 legacy、清 tombstone、返回 `ErrLegacyMigrationConflict`；crash 后按 MigrationID/NewIncarnation 续作或隔离；清 tombstone 后重试返回 `ErrSessionAlreadyMigrated`；补每个旧 HEAD 写入/ crash 点交错测试 | 文档已修，待复审 |
| P2-1 ActiveLeaf/双顺序 | C9/C3：DurableSnapshot 保存 `EntriesInWriteOrder` 与 `CanonicalEntriesByID`；ActiveLeaf=TipLeaf(写序)，排序前计算；SnapshotHash/分页/EntryHashes 用 CanonicalEntriesByID；ActivePath 从 ActiveLeaf+ParentID 图派生；禁止在 ID 排序上重算；补非字典序/分支/压缩/多页 golden | 文档已修，待复审 |
| P2-2 严格 CAS 与最新合并 | C9/C3：所有 mutating API（Append/AppendBranch/SetTitle/SetTitleSeed/AppendCompactedContext/Save/SaveEntries）严格 Expected{ID,Incarnation,Revision} CAS；冲突必须重新 Load；删除“自动最新合并”语义/测试；成功返回新 handle；补陈旧 Append/SetTitle conflict | 文档已修，待复审 |
| P2-3 tombstone 单 schema | A1 §3.1.9：唯一严格 schema 含 `deleted|reusing|migrating`、Old/NewIncarnation、MigrationID、OldContentHash、LegacyBackupName、OwnerToken/StartedAt/CompletedAt；首步 Delete 使用同 schema；state 必填分支/未知字段/ID mismatch fail-closed；legacy OldIncarnation="" 合法；migrating abort 清 tombstone/恢复 legacy；清后 crash 重试 AlreadyExists；补 golden | 文档已修，待复审 |
| P2-4 Append/AppendBranch 树语义 | C9 §3.10：Append=保留完整树的 AppendBranch(ActiveLeaf)；空 parent 仅空树或显式 NewRoot，非空树忽略；parent 必须存在/当前 incarnation/无环；Entry ID 全树唯一/crypto rand 失败 typed error；v4 reader 拒绝重复 ID/未知 Parent/环；补 compacted/branch tree golden | 文档已修，待复审 |
| P3/实现门禁 | Revision MaxUint64 `ErrSessionRevisionOverflow` 不 wrap；crypto/rand 失败 typed error；重复 ID guard 直接拒绝；ArtifactStore Verify 全闭包；真实 CLI/agenthost/headless/subagent/webhook/hostclone/rebuild 迁移 handle/locked API；event/limits/Use 保持 | 部分闭环（P3 残留如实记录） |
| V25/V24/V23 及更早回归 | V25-K01 Append/AppendBranch 三元 CAS、V24-K01..K03、V23-K01..K03、V22-K02/K04、V21-K01..K06、V20/V19/V18 直接反例保持 | 保持/待复审 |


### 5.52 第二十七轮：SPEC v27 设计复审（Kimi REJECT；MiniMax 未产出报告）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v27-kimi.md`。
  - ActiveLeaf 双顺序、严格 CAS、Append 保树、空 parent、重复 ID、Revision 溢出及 V25–V18 主要回归已闭环。
  - **V27-K01（P1）**：最后 legacy root 检查→清 tombstone 仍有旧 HEAD 写入窗口，可成功返回但 v4 缺最新消息；C9 并存两套迁移协议。
  - **V27-K02（P1）**：abort 的 quarantine/恢复/清 marker 各 crash 点无续作；migrating 恢复入口与 CreateReuse 唯一例外冲突；双 root abort 选择不明确。
  - **V27-K03（P1）**：GC 可清理 migrating 的 v4/备份/state，破坏唯一恢复源；migrating backup 未纳入精确枚举。
  - P2/P3：legacy 写 API 矛盾、备份生命周期/重命名、tombstone 字段约束、SnapshotHash 写序、空 Append、实现门禁。
- **MiniMax-M4**：v27 审核任务未产出报告（无 PASS/REJECT）；v28 重新复审。
- 结论：v27 不通过；v28 按 §5.53 修订，等待双方复审。

### 5.53 本稿 v28 对 v27 复审意见的处置表（历史；已被 §5.54 REJECT）

| 审核项 | v28 处置（§） | 状态 |
|---|---|---|
| V27-K01（迁移旧 HEAD 窗口/双协议） | C9/A1：明确 `MigrateLegacy` 硬前置“所有旧 HEAD 进程停止”，迁移期间/完成后旧写不在支持威胁模型，**删除可检测/不丢保证及旧写检测成功测试**；readback 仅纵深防御；所有 v3→v4 统一走 migrating 事务，删除直复制旧协议；成功备份 rename `.v3.migrated` | 文档已修，待复审 |
| V27-K02（abort 续作/恢复入口） | C9/A1：migrating `Phase∈{prepared,v4_published,legacy_renamed,aborting,conflict}`；每阶段文件/hash 真值表；`ResumeLegacyMigration` 与 `AbortLegacyMigration` 为显式 locked 例外（非仅 CreateReuse）；abort 各步（quarantine v4→恢复 root/保留双源→清 marker）幂等可重入；分叉保留两源不改 mtime 覆盖；清 marker 仅对提交 v4 才 AlreadyMigrated；补每步 crash 测试 | 文档已修，待复审 |
| V27-K03（GC migrating） | A1 §3.1.9：GC 遇 `migrating` 一律 skip+报告“需迁移恢复”，不得删除/quarantine/改名 v4、legacy root、`.v3.migrating.*`、`.v3.migrated` 或 stateBase；Delete/CreateReuse 精确枚举含 migrating 备份；补 migrating×GC 两进程逐字节不变测试 | 文档已修，待复审 |
| P2/P3（legacy/备份/tombstone/SnapshotHash/空 Append） | C9/A1：legacy 写 API 统一“拒绝并提示显式 MigrateLegacy”；备份生命周期 `.v3.migrating.<ID>`→`.v3.migrated`；tombstone 单 schema+state/phase 真值表+安全 basename；SnapshotHash 覆盖 SessionID+Incarnation+Revision+ActiveLeaf+canonical+writeOrderDigest；空 Append/AppendBranch/NewRoot no-op 不改 Revision/leaf；更新测试 | 文档已修，待复审 |
| V26/V25/V24/V23 及更早回归 | ActiveLeaf 双顺序、严格 CAS、Append 保树、Incarnation/compaction base、CreateReuse tombstone、双根 Delete、DurableSnapshot、Use/Uses-only、V19/V18 等直接反例保持 | 保持/待复审 |


### 5.54 第二十八轮：SPEC v28 设计复审（Kimi REJECT；MiniMax 未产出报告）

- **Kimi K3.1 Pro：REJECT**；报告 `/tmp/pigo-spec-reports/design-review-v28-kimi.md`。
  - V27-K01 威胁模型缩减/单迁移主协议、V27-K03 GC migrating、严格 CAS、ActiveLeaf 双顺序、SnapshotHash/空 Append 等已改进；V25–V18 主要回归保持。
  - **V28-K01（P1）**：成功路径 backup→`.v3.migrated` 已落盘而 tombstone 未清时崩溃/清 marker 失败；Resume 无该组合分支，Abort 将 `.v3.migrated` 判为“无合法 legacy 源”，Load 被 tombstone 隐藏，形成永久恢复死锁。
  - P2/P3：legacy 首写自动升级残留矛盾、`.v3.conflict.<MigrationID>` 未入枚举、GC 泛化清理句、tombstone 完整 state/phase 必填表、SnapshotHash 精确编码、owner token/rename no-replace。
- **MiniMax-M4**：v28 审核任务未产出报告（无 PASS/REJECT）；v29 重新复审。
- 结论：v28 不通过；v29 按 §5.55 修订，等待双方复审。

### 5.55 本稿 v29 对 v28 复审意见的处置表（待复审）

| 审核项 | v29 处置（§） | 状态 |
|---|---|---|
| V28-K01（`.v3.migrated` 提交间隙死锁） | C9 §3.10：新增 `Phase=committed`；冻结 Phase×v4/root/backup/migrated 唯一恢复真值表：legacy_renamed/committed + migrated=H0 + root/backup absent + matching v4 → 推进/清 marker；prepared 已有匹配 v4、v4_published root absent+backup H0 等 crash 组合均定义；Abort 支持把 migrated/backup no-replace 恢复为 root，root 已存在则保留双源并冲突后缀；AlreadyMigrated 要求 committed v4 + `.v3.migrated` hash=H0；补该精确盘态 golden/fault injection | 文档已修，待复审 |
| P2-1 legacy 写 API 统一 | C9：普通 legacy 写入（含新字段）一律拒绝并提示显式 MigrateLegacy；删除自动首写升级文案/测试；迁移后用返回 handle CAS 重试 | 文档已修，待复审 |
| P2-2 `.v3.conflict` 生命周期 | A1/C9：Delete/CreateReuse/GC 精确枚举 v4、legacy、`.v3.migrated`、`.v3.migrating.<ID>`、`.v3.conflict.<ID>`、temp；冲突后缀安全 basename/no-replace；GC migrating skip；显式 Delete 可清理 conflict 备份 | 文档已修，待复审 |
| P2-3 GC 泛化句 | A1：仅 deleted/reusing 可按事务清理；migrating（含 committed/aborting/conflict）绝不适用，GC skip 并报告；补逐字节快照测试 | 文档已修，待复审 |
| P2-4 tombstone 真值表 | A1：完整 State×Phase required/forbidden/optional 规则（deleted/reusing/migrating 各字段空/非空、Phase 仅 migrating、Conflict 范围、CompletedAt、32/64-hex、IDs）；unknown/missing/forbidden 非空 fail-closed | 文档已修，待复审 |
| P3/实现门禁 | SnapshotHash 精确 canonical 编码/Header 白名单/writeOrderDigest golden；OwnerToken 诊断/跨进程可选校验；固定名 rename no-replace+hash；真实调用点/锁/Verify/Use/event/limits 保持 | 部分闭环（P3 残留如实记录） |
| V27/V26/V25/V24/V23 及更早回归 | V27-K01 硬前置/单协议、V27-K02 abort 入口、V27-K03 GC skip、V26 严格 CAS/ActiveLeaf、V25-K01、V24-K01..K03、V23/V22/V21/V20/V19/V18 直接反例保持 | 保持/待复审 |


## 6. 已知限制与后续项（非阻塞）

- 文本摘要器不解析视觉语义；本期通过 A1 原图不可变 artifact + `view_image`/`read` 保证可恢复（A1 在 session state dir，与 memory.enabled/--no-tools 解耦）；视觉描述为后续增强。`--no-tools` 时模型没有 read/view_image 工具，artifact 只能由用户直接查看。
- 极低 `modelMaxOutputTokens`（`modelCap=256..1023`）只能走 compact，且 `chunkBudgetTokens` 被保真门禁截到 `8*outCap` 后可能需要大量分块；若 48 块/256 调用/10 分钟上限内无法覆盖完整前缀，返回永久错误并给可见 warning；单块 ≤8:1 不保证累计保真度，低 `max_output` 模型仍可能高倍有损（原文在 session/artifact）。
- 实时记忆提醒的 `WrapSystemReminder` 固定开销约 242 bytes（以真实 wrapper 测试）；`maxBytes` 较小时可能只容纳 ExactText 而 0 条 hit（E≈4096/5000），或至多 1 条 hit（E≈8192）；`HitOmittedCount` 在空间允许时附 `[+K hits omitted]` 否则由 §6 如实披露，HitManifest 完整可读。
- `--rebaseline --accept-loss` 不能修复已被旧权威 `MemoryManifest`/checkpoint 引用的损坏/缺 meta artifact；该情况命令必须拒绝并提示新 session/从备份恢复。中间 journal 行/EventSeq 链损坏也不自动重建；只能新 session 或人工修复。allocator/LastPreparedInjectionSeq 均丢失且有未引用 injection/hit artifacts 时同样拒绝并提示新 session，不猜 Seq 上界。
- 极低 `outCap` 的指令可见性：cap=256..975 等低输出窗口下，`<user-instructions>` 可能只含根 manifest 行 + 最新指令的 UTF-8 前缀（`InstructionPrefixTruncated`）或空 digest（`InstructionDigestOmitted`）；完整原文始终在根 manifest/不可变 artifact，可通过 URI 读取，但摘要文本中不保证出现全部指令内容（§6 明示）。
- 小窗口：`EffectiveInputTokens < 4096` 自动压缩禁用、手动 `/compact` 返回永久 `ErrNoRoomForConversation` 并给出 warning/README 说明；`4096..` 由模板双侧门禁选择：E=4096 走 compact（outCap≈1365），E>=8192 通常 standard（E=8192≈2560–2730、16384≈5461、32768≈10922，以真实输出实测为准；不满足则按门禁回退 compact），仍受 48 块/Fit 门禁限制；极小窗口+巨大历史可能单次无法压缩到窗口内，返回永久错误并提示换模型/裁剪。
- A1/state 依赖 session state 目录可写；若整个 state 目录不可写（会话本身也无法可靠持久化），运行期降级为无记忆注入/内存 latch/可见 warning，不写 journal/lease/seq，不能谎称可恢复；并发 lease 保护在降级模式不可用；README 明示。
- 跨机器纯 JSONL Import 不携带 artifact：含 refs 的会话导入会显式原子拒绝；同机可提供源 state root，或使用后续自包含导出格式。Fork/同机 Import 会复制整个 stateBase（含 suppressed-images/reasoning-replay/journal/manifests/genesis）并保留 `artifact:<64hex>` URI/Generation/Seq；路径仅运行期解析。
- 当前 session append 仍为整文件重写 O(n)；本期以 64 MiB 上限、A1/state 目录外置大负载控制风险，不改存储格式。
- 真实 provider 的 `include/store/encrypted_content`、store×include×换 key/org/model、clean EOF 与无签名 thinking 行为必须由 M2 实测确认；若某网关拒绝，能力表关闭该能力并走 fallback，协议验收未完成不得以离线测试冒充。
- `OverheadTokens` 为估算值；调用方未提供时按 0 处理，C16 已列为 P2 实施项。
- `memoryBudgetChars` 可低于 680（例如 E=5000/standard 可行解 ~604）；若连 `WrapSystemReminder(ExactText)` 也放不下，`ErrMemoryReminderTooLarge` 按 M1 语义跳过本次注入、不写 journal/seq、每 run 可见 warning 并继续 base（不是静默丢失）。
- 图片错误归因：多图且 provider 错误未点名具体附件时，只能做 request-local 试验，不自动持久抑制；用户需通过 `/images off [index|hash]` 持久禁用。`/images off` 不依赖 artifact 写入。
- Dream LLM 调用是 at-least-once：plan WAL 落盘前崩溃可能重调 LLM（此前无 memory 副作用）；plan_ready 后绝不重调、Apply 幂等、done DreamOp 保留用于状态损坏恢复。极端损坏 entry 走可读 quarantine 而非无限重试。
- `injections.jsonl` 是永不删除的追加索引（InjectionSeq 在 prepared 分配、EventSeq 每物理行递增；attempted/completed/failed/voided 复用 InjectionSeq 并新增 EventSeq；RecordID=ArtifactSHA 内容寻址，MemoryHits 独立 HitManifest；仅 §3.18.3 未引用孤儿 artifact 可清理），正文在不可变 artifact；长期运行可由后续归档/压缩索引优化，但不删除被引用 artifact。
- `LostArtifacts` quarantine-only 会永久占用磁盘：Repair/GC 不自动删除，仅显式 `Store.Delete`/`session delete` 可清理；提供可见 quarantine 列表/计数，不把存储增长伪装成“无残留”。
- 坏 genesis 且 journal 非空、被 prepared 引用且未安装的坏 artifact、损坏/缺失且无法证明 Seq 的 InjectionUse：自动恢复拒绝，只能新 session 或人工从备份修复（不猜 Seq、不把损坏 Use 当 LostArtifact）。
- Use+journal+allocator+request-state 同时被回退到一致旧快照且旧 Use 也丢失时，本地无法区分“从未发生该 Seq”；本协议不声称阻止这种整组回退下的 Seq 重用（显式威胁模型外/灾难恢复），必须从备份恢复或外部新 ledger epoch；任何较新见证（Use/journal/allocator/LastPrepared）幸存均可检测并拒绝无声明重用。
- `Digest/Summary` 迁移期双写；legacy v1/v2/v3 旧二进制仍可读写 legacy 根（旧 reader 保留 summary、可丢 digest）；v4 新会话位于独立 `context-v4` 根，旧二进制无法寻址/覆写，若旧二进制在同 ID legacy 根创建/修改文件，新 reader 以 v4 权威并警告。跨 hostwire 只返回 `ProjectedHistory` 展示投影（JSON Marshal 失败），Manifest/Refs 必须 HydrateFromDurable 身份校验后再安装；缺失 fail-closed。
- C9 持久化失败会中止当前 run turn 并标记 unsaved，不自动截断；通用恢复是 `/unsaved discard` 回到 last-persisted 或新开会话；`/unsaved retry` 仅在当前上下文重新编码后 ≤ cap 时成功。
