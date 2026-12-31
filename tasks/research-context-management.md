# 研究：主流 coding agent 的上下文用量管控与 pigo 优化方案

> 状态：已落地第一批改动（固定开销、提示词措辞、工具输出、请求视图折叠），MCP 延迟加载等列为后续。
> 方法：三个子 Agent 并行调研（kimi-coding `k3.1-pro` 负责外部 agent 源码横向对比；`MiniMax-M4` 负责 pigo 固定提示词/提示词措辞；`zai/glm-5.4` 负责 pigo 工具输出/历史长度），本文件综合三份报告与本地源码复核结论。
> 外部源码副本：Crush `/root/src/crush-upstream`；Codex/pi/opencode/Gemini CLI/Goose/Aider 临时克隆到 `/tmp/*-research`（验证时存在）。

---

## 0. 结论速览

pigo 每次请求的固定开销（系统提示词 + 工具声明）实测约 **43.5 KB ≈ 10.9k tokens**（24 个内置工具、19 个技能、无 MCP）：系统提示 11.8 KB（2.95k tok，其中技能块 9.6 KB / 2.4k tok），工具声明 31.7 KB（7.9k tok，含 `WithCallDescription` 注入的 6.75 KB / 1.7k tok）。这是**每一轮都要重发**的成本；MCP 服务器的每个工具把完整 description + JSON Schema 原样加入，成本随工具数线性膨胀。

主流 agent 的共同做法是四层：
1. **固定开销渐进披露**：工具/技能只常驻轻量索引，完整内容按需加载；对 MCP 工具做延迟加载或检索（Claude Code Tool Search、Codex `tool_output_token_limit`/压缩、Crush/pi 技能只放 name+description+location）。
2. **提示词约束模型自身行为**：先搜索再读、分段读、不重复读、输出不贴回回复、回复简短、并行批量调用。
3. **工具输出硬上限 + 可恢复**：头尾截断并给尺寸/位置，超过阈值的全文落盘/临时文件，只留指针；旧结果按保护窗口与年龄折叠/遮蔽（Gemini CLI ToolOutputMasking、opencode/Gemini 压缩前瞻、pi `context_edit` omission）。
4. **历史长度**：压缩触发（reserve/keep 可配）是最后手段，之前先用更便宜的无损/可恢复手段回收空间；压缩摘要自己也要分层裁剪，避免摘要请求再被截断。

本次落地（见 §4）：紧凑技能索引 + `[skills] index`；base 指令重写为 Context discipline（删除与工具描述重复的长指南）；`read` 50 KiB 双上限与准确页脚、`grep`/`find`/`ls` 200 条 + grep 单行 500 字节、`webfetch` 40 KiB；**请求视图旧工具结果折叠（microcompact）**，压缩触发与遥测按折叠视图的确定性估算计算；多提醒合并为一条 `<system-reminder>`。

后续高杠杆项：**MCP/低频内置工具延迟加载（`tool_search`）**、**单个工具结果超限落盘 artifact + 指针**、**子 Agent 报告 inline 收紧**、**摘要转录按年龄分层/重复读去重**、**读/写缓存 token 的解析与指标**。

---

## 1. 外部主流 coding agent 的机制

| Agent | 固定提示/工具声明 | 提示词约束 | 工具输出进入 transcript | 历史长度/压缩 |
|---|---|---|---|---|
| **Crush** (`/root/src/crush-upstream`) | 模板化 system prompt（`internal/agent/prompt/prompt.go`）；技能以 `<available_skills>` name/description/location 渐进披露；MCP 工具全量；`agentic_fetch` 用子 agent 抓网页，避免主上下文吃下整页 | `coder.md.tpl` 的 `<critical_rules>`：BE CONCISE（默认 <4 行）、LIMIT FILE READS（用 offset/limit 只读需要段）、LOAD MATCHING SKILLS、READ BEFORE EDIT；`<communication_style>` 明确禁 preamble/postamble | bash `MaxOutputLength = 30000`，头尾各半 + `[N lines truncated]` 标记（`internal/agent/tools/bash.go:427`）；`view` 默认 200 行、总大小 200 KB（`view.go:76-77`），按行号读取 | 按剩余预算触发摘要：窗口 > 200k 留 20k buffer，否则留 20% 窗口（`agent.go:1050-1058`）；`Summarize` 生成一条 `IsSummaryMessage` 摘要并更新 session 的 `SummaryMessageID`（`agent.go:1336-1465`） |
| **pi** (`/tmp/pi-research`) | `formatSkillsForPrompt` 输出 XML（name/description/location）；系统提示组装见 `packages/coding-agent/src/core/system-prompt.ts` | 默认工具描述 + 扩展可给每个工具一行 snippet（`extensions/types.ts:630`）；压缩/分支摘要 prompt 明确“不要复述 README、只保留不可恢复事实” | `truncateHead`/`truncateTail`：默认 2000 行 / 50 KB 谁先到算谁，grep 单行 500 字节（`tools/truncate.ts`）；read 页脚给 `offset=next`；bash 截断时把全文写入临时文件并在结果里返回 `full_output_path`（`tools/bash.ts:304,457`、`output-accumulator.ts`） | `reserveTokens 16384`、`keepRecentTokens 20000`（docs/compaction.md）；切点按 user-message span、不拆 tool call/result；超长 span 拆前后两段摘要再合并；`context_edit` omission 可把失败重试从模型投影中持久隐藏但保留原文（`agent-session.ts:1360`、`session-manager.ts:176`） |
| **opencode** (`/tmp/opencode-research`) | system prompt 动态拼装；技能/MCP 插件化 | 摘要规则要求 terse single-line bullets、保留精确路径/命令/错误串、不回放已解决用户请求（`session/compaction.ts`） | v1 `tool/truncate.ts`：`MAX_LINES=2000`、`MAX_BYTES=50KiB`，超限全文写 truncation 目录保留 7 天并返回 preview + 路径 + 恢复提示（有 task 权限时明确建议委派子代理读全文）；`recent-text.ts` 的 `TOOL_OUTPUT_MAX_CHARS=1250` 只控预览 | 预留 `max(16k, 15% 窗口)`；后台前瞻摘要（`PRECOMPUTE_LEAD=60000`、缓存余量 30s、最多 2 次失败）；溢出后按 `SHRINK_STEPS=[0.85,0.7,0.5,0.35]` 逐步缩小重试；摘要转录分 5 级（整段 → 裁输出 → 去输出裁输入 → 只留用户文本 → 省略），裁剪保留首尾各 2000 字符（`compaction.ts:140-155,1170`） |
| **Codex CLI** (`/tmp/codex-research`) | AGENTS.md 总预算 `DEFAULT_PROJECT_DOC_MAX_BYTES=32KiB`（root→cwd 按剩余预算加载，超限截断 + warning，`config/src/config_toml.rs`、`core/src/agents_md.rs`）；MCP 工具在启用 search 时标为 `ToolExposure::Deferred`（`core/src/mcp_tool_exposure.rs`）；`tool_search` 用 BM25 搜索 deferred metadata（`tools/handlers/tool_search_spec.rs`） | 工具/系统提示 + 压缩提示；`CONTEXT_WINDOW` 提示以 developer message 形式出现 | `unified_exec`：`DEFAULT_MAX_OUTPUT_TOKENS=10_000`（model-specific truncation policy 再裁）；`utils/output-truncation` 统一 `TruncationPolicy::Bytes/Tokens`，保留中间截断或 token 预算截断，进入 history 时留 1.2× 序列化余量，提示 `Warning: truncated output (original token count) Total output lines:`；MCP 结果有 `truncate_mcp_tool_result`；配置 `tool_output_token_limit`；live history 与 durable rollout 分离 | `auto_compact_token_limit`（模型级）、`model_context_window`/`effective_context_window_percent`（`protocol/src/openai_models.rs:410,627`）；`compact.rs` 生命周期含 Pre/PostCompact hook、replacement history；`compact_token_budget.rs` 支持不调用模型的 token-budget 窗口重置；`compact_remote_v2.rs` 对保留消息按 token 预算从最新向最旧截断；输出被上下文挤掉时替换为 `Output exceeded the available model context and was truncated` |
| **Gemini CLI** (`/tmp/gemini-research`) | system prompt 与上下文文件（GEMINI.md）；工具输出独立蒸馏/遮蔽服务 | read 工具描述要求（`gemini-3.ts:95`）：MUST 用 start_line/end_line 精确读，“触发上限即视为 token 低效，始终只取下一步所需最小内容” | **ToolOutputDistillation**：超阈值先落盘全文，再按比例截断并附 `Full output saved to: <path>`，超大时可选二次 LLM 生成 10 行内事实摘要（`context/toolOutputDistillationService.ts`）；**ToolOutputMasking**：保护最新 50k token 工具输出 + 可选跳过最新 turn，向后扫描可剪的旧输出，累计超过 30k token 才批量遮蔽，落盘 + 头尾各 250 字符预览 + 文件路径（`toolOutputMaskingService.ts`，`DEFAULT_TOOL_PROTECTION_THRESHOLD=50000`、`DEFAULT_MIN_PRUNABLE_TOKENS_THRESHOLD=30000`）；**collapseOlderFunctionResponses**：保护最近 3 个工具响应 turn，旧响应压到 2048 字节；历史 256KB 触发、至少回收 128KB（`chatCompressionService.ts`） | 压缩阈值 `DEFAULT_COMPRESSION_TOKEN_THRESHOLD=0.5`；摘要后追加一次“probe 校验”让模型检查是否遗漏关键细节（`chatCompressionService.ts`）；单次压缩保留最近 turn；失败后降级为纯截断而非反复调用模型 |
| **Goose** (`/tmp/goose-research`) | 工具对（call+result）投影 | — | 工具对可摘要（`GOOSE_TOOL_PAIR_SUMMARIZATION`）；过长 context error 最多自动压缩 2 次（`MAX_CONTEXT_ERROR_COMPACTIONS=2`） | `DEFAULT_COMPACTION_THRESHOLD=0.8`（`oi-kit-context-management`），`context_mgmt/mod.rs` 按工具调用 cutoff 折叠 |
| **Claude Code / Claude API（公开行为）** | skills 只放 name+description 渐进披露（listing 截 1,536 字符；`disable-model-invocation`/`name-only`/`off` 可选）；MCP 工具默认 deferred：启动只加载 tool names + server instructions，`ENABLE_TOOL_SEARCH=auto` 在可延迟定义 ≥10% 窗口时激活、默认每次加载 5 个、`alwaysLoad` 豁免；描述上限 4,096（预加载）/16,384（tool search 加载）；auto memory 启动只读 MEMORY.md 前 200 行或 25KB | system prompt 简洁输出、必要时用 sub-agent 做探索 | 工具结果超限截断到文件/错误信息；API context editing（`clear_tool_uses`：默认 100k input 触发、保留最近 3 个 tool uses、`clear_at_least` 5000、`exclude_tools`） | 压缩 + context editing 两层；skill 正文在 compaction 后重挂最近调用过的最多 5 个，每个 5,000 tokens、总 25,000 tokens；sub-agent 隔离上下文；prompt caching 下前缀稳定（tools → system → messages），清理旧内容会失效缓存前缀，必须一次清够 |
| **Aider**（公开行为） | 只注入 repo map（`get_repo_map_tokens()` 默认 `max_input_tokens/8` 并夹在 1024–4096）与少量相关文件，不预载全部技能/MCP | “问问题就回答、改代码就改”式简洁约束 | 文件读取有行范围，输出按预算裁剪 | `max_chat_history_tokens = clamp(max_input_tokens/16, 1024, 8192)`；`ChatSummary` 尾部目标约 history budget 一半，旧头部受 `max_input_tokens-512` 限制，递归摘要（深度>3 整段摘要）；后台 summarization 完成后仅当消息未变才替换 |

### 横向共性（按证据强度）

1. **大输出先落盘、上下文里只留短指针**：pi（`full_output_path`）、Gemini CLI（masking/distillation 落盘 + 路径 + 头尾预览）、Claude Code（tool result 落文件）、Codex（truncate + token 提示）。pigo 目前只有截断，没有「落盘 + 可回读」。
2. **旧工具结果按保护窗口折叠**：Gemini CLI 的 masking（保护最新 50k + 30k 批量触发、跳过最新 turn）是最成熟的公开算法；pi 的 `context_edit` omission 说明“持久原文 + 请求投影影藏”是可行且可审计的；opencode 用后台摘要 + 5 级转录降级减少摘要二次截断。
3. **提示词直接约束读取与输出行为**：Crush 的 critical rules、Gemini read 工具描述、pigo 现有工具描述都反复强调“少读、分段、别复述”；集中写在 base 比分散在工具描述里更省 token 且权重更高。
4. **固定声明是最大可控项**：技能/MCP 工具声明随数量线性增长；Claude Code 的 Tool Search 和 Anthropic 的 `defer_loading` 是唯一能随规模扩展的机制（代价：揭示时缓存前缀失效，需阈值触发、粘性、批量）。
5. **压缩触发可按模型/网关配置**：Codex `auto_compact_token_limit`、Crush 20k/20% 二分、opencode 15% + 16k、pigo 已有 `[checkpoint] thresholds` / `compact_at` / 策略命令；共同的保留区间约 15k–20k 或窗口的 10–20%。

---

## 2. pigo 现状审计（基线）

### 2.1 固定请求开销

- `BuildSystemPrompt`（`internal/runtime/prompt.go`）拼 base → 环境块 → AGENTS.md → append → 技能块。
- 实测（19 技能、24 工具、无 MCP）：系统提示 **11,786 B**，工具声明 **31,725 B**（其中 description 10,084 B、schema 19,667 B、`WithCallDescription` 契约净增 6,754 B），合计 **43,511 B ≈ 10,878 tok**（4 B/token 规则）。
- 技能块 9,592 B：description 原文占 67%，XML 标签 19%，location 6.5%；每个技能固定 5 行 XML。
- 工具声明每轮由三条 provider wire 全量发送（`encodeOpenAITools`/`encodeAnthropicTools`/`encodeResponsesTools`），MCP 工具 description 与 schema 原样透传（`internal/mcp/tool.go:104-113`）。
- base 指令 2,108 B，其中 todo/task/question 三段指南与对应工具描述高度重复（同一句“MULTIPLE sync calls … run in parallel”出现三次）。

### 2.2 工具输出进入 transcript

- 统一兜底 `toolResultMaxBytes = 100_000`（≈25k tok，`internal/agenttool/tool_executor.go:33`），头尾各半、`[truncated N bytes]`。
- 各工具内层上限：`read` 2000 行 / 单行 2000 B（无字节总上限，2000 行常达 60–120 KB 再被兜底二次截断，页脚永远写“2000 lines”）、`grep`/`find`/`ls` 1000 条（grep 单行无上限、find 无截断标记）、`webfetch` 100 KiB（非 rune 安全，与兜底双重截断）、`bash` 30 KB、子 Agent 报告 256 KiB 且绕过 executor、`log_read`/`session_log` 可要求 1 MiB（被兜底从 JSON 中间砍断）。
- 旧工具结果**没有任何**老化/折叠/落盘机制；只有完整 compaction 才会回收前缀。

### 2.3 历史长度

- 压缩触发：`min(0.8×有效输入预算, 预算−reserve)`，`reserve=16384`、`keepRecent=20000`（`internal/compaction/tokens.go:56`），`keepRecent` 无配置键。
- `maybeAutoCompact` 每个 assistant 回合后检查；摘要转录对窗口内所有结果统一 2000 字符；thinking 永远回放（`ReplaysThinking()` 恒 true）。
- 提醒每轮注入，但每个 provider 各带一份 ~330 B 的 `<system-reminder>` 前导。
- 每次请求把 `agentCtx.Messages` 原样重发（仅处理图像与 tool-call 配对修复）。

---

## 3. 方案对比与取舍

### 3.1 固定系统提示词（领域 1）

| 方案 | 节省 | 工作量 | 风险 | 决策 |
|---|---:|---|---|---|
| 技能紧凑索引（name + 首句 ≤160B + location）+ `skills.index=full` 回退 | 19 技能 9.6 KB → 约 4 KB（-60%） | S | 低（完整描述仍在 SKILL.md） | **已落地** |
| 技能 name-only + 查询工具 | ~-96% | M | 中（命中率下降） | 作为 `names` 选项提供，不默认 |
| base 指令去重（删 todo/task/question 长指南，只留一行指针） | -1 KB | S | 低（工具描述已含机制） | **已落地** |
| 缩短 `callDescriptionDoc`（246→129 字符） | -2.6 KB（22 工具） | XS | 低-中（UI 标题质量） | 后续 A/B 后决定 |
| 工具描述瘦身（task/bash/question 等） | -5.7 KB | M | 中低 | 后续分批 |
| 工具延迟加载 `tool_search`（MCP + 低频内置组） | 58 个 MCP 工具场景约 -55k tok；无 MCP 约 -2.1k tok | L | 中（每次揭示缓存未命中；模型可能不搜索） | **后续 P0**（设计见 §5） |
| 日期移到提示词末尾 | 跨天减少前缀缓存失效 | XS | 无 | 后续 |

### 3.2 让模型行为省上下文（领域 2）

在 base 指令集中写 **Context discipline**：先 grep/find 再读、按 offset/limit 分段读、不重读已读文件/不重跑已缓存命令、工具输出过滤或限幅（grep/head/-n）、不把文件内容/diff/命令输出贴进回复（只引用 `path:line` 并总结）、回复简短（先结果、无 preamble/narration）、批量独立调用、完成即停、大范围探索交给 `task` 子 Agent。工具机制细节保留在各工具描述，不在 base 重复。已落地。

### 3.3 工具输出（领域 3）

| 机制 | 证据 | 决策 |
|---|---|---|
| `read` 50 KiB 双上限 + 准确页脚（实际停止位置/下一个 offset）+ 长行 rune 安全 | pi 2000 行/50KB；Crush 200 行/200KB；Gemini read 强调最小读取 | **已落地** |
| `grep`/`find`/`ls` 200 条 + grep 单行 500 字节 + find 截断标记 | pi `GREP_MAX_LINE_LENGTH=500`；1000 条对模型不可用 | **已落地** |
| `webfetch` 40 KiB、rune 安全 | Gemini/pi 落盘预览思路 | **已落地** |
| **旧工具结果请求视图折叠（microcompact）** | Gemini ToolOutputMasking（50k 保护 + 30k 触发 + 跳过最新 turn）；Claude Code context editing；pi context_edit | **已落地**（阈值：触发点 75%、目标 50%，保护最近 6 条/错误/受保护工具/小结果/图像/OutcomeIDs，仅在 `TransformContext` 请求拷贝中替换，持久历史不变；压缩触发按折叠视图算） |
| 超限结果落盘 artifact + 指针（复用 `session.ArtifactStore` + `read artifact:`） | pi `full_output_path`；Gemini `Full output saved to`；Codex truncate notice | 后续（需要 `run.AttachResultSpool` 接线与测试；注意 `ArtifactStore.Put` 目前生产零调用） |
| 子 Agent 报告 inline 收紧（256 KiB → 32 KiB + 全文可 `task_output` 读取） | 报告是唯一绕过 executor 的大入口 | 后续 |
| 错误输出尾重（保留尾部 70%）/MCP 文本与错误上限/log 工具上限对齐 executor | Gemini shell preview 保留 Error/Exit Code 全量 | 后续 |
| bash 输出去 ANSI/去进度条/重复行折叠 | Crush 终端渲染前截断 | 后续 |

### 3.4 历史长度（领域 4）

| 机制 | 决策 |
|---|---|
| microcompact 请求视图折叠（先于全量压缩，低成本可恢复） | **已落地**（见上） |
| 提醒合并为一条 `<system-reminder>` 共享前导 | **已落地** |
| 摘要转录按年龄分层（最新回合 2000 字符、旧回合 600–800 字符）+ 同文件重复读去重 | 后续（减少 `first_round_trimmed` 丢最旧消息） |
| `[checkpoint] keep_recent` 配置键（默认仍 20000，1M 窗口可调高） | 后续 |
| thinking 回放上限（opt-in，按 provider 门控；默认保持总是回放以不破坏 Anthropic 签名链路） | 后续（需先加 cache/thinking 占比遥测） |
| `cache_control` 断点与 `Usage.CacheReadTokens/CacheWriteTokens` 解析 | 后续（成本优化最大项，独立设计） |
| 压缩摘要继续用现有检查点 + 用户指令区 + 粘性重试（已完备） | 保持 |

---

## 4. 本次落地清单（文件与测试）

- `internal/runtime/skills.go`：`SkillIndexMode`（compact/names/full）、`SkillIndexOptions`、`SummarizeSkillDescription`、`FormatSkillsIndex`；`FormatSkillsForPrompt` 保留为 full 渲染器。
- `internal/runtime/prompt.go`：`DefaultBaseInstruction` 重写为 Context discipline + 精简指针；删除 `todoGuide`/`taskGuide`/`questionGuide`；`PromptConfig.SkillIndex`，默认用紧凑索引。
- `internal/cli/config/config.go` / `options.go` / `pigorc.go`、`cmd/pigo/config_layers.go`：新增 `[skills] index`（`skills.index` option）并发布到 run 装配。
- `internal/cli/run/run.go`：`BuildSystemPrompt` 传入 `SkillIndex`。
- `internal/compaction/tokens.go`：`CompactionSettings.PruneToolResults`（默认 true）；`DefaultCompactionSettings` 开启。
- `internal/cli/config/memory.go` / `options.go`、`internal/cli/run/compaction_plan.go`：新增 `[compaction] prune_tool_results`（`compaction.prune-tool-results` option），默认 true，false 可关。
- `internal/runtime/microcompact.go`（新）：`pruneToolResults`（纯函数，请求视图；保护策略见 §3.3）、`wrapToolResultPrune`（`TransformContext` 组合）、占位符渲染。
- `internal/runtime/loop.go`：`runLoop` 在 reminders 之前把折叠包装进 `TransformContext`；`maybeAutoCompact` 用折叠后的估算触发压缩（避免“折叠了却仍按未折叠大小压缩”）。
- `internal/runtime/reminder.go`：所有 provider 合并为一条 `<system-reminder>`，共享一次前导。
- `internal/agenttool/read_tool.go`：`readToolMaxBytes=50KiB`、`readTruncation` + 准确页脚（`output truncated at N lines/bytes; continue with offset M`）、`truncateUTF8Bytes` 长行 rune 安全。
- `internal/agenttool/search_tool.go`：`searchMaxResults=200`、`grepMaxLineLen=500`、find 截断标记与 `Details.truncated`。
- `internal/agenttool/webfetch_tool.go`：`webFetchMaxMarkdown=40KiB`、rune 安全截断。
- `internal/agenttool/tool_executor.go`：统一兜底 `toolResultMaxBytes` 经评审后**保持 100 KB**——`log_read`/`session_log` 默认 64 KiB 的 JSON envelope 与 TUI inspector 真实 runtime 夹具都依赖 >50 KiB；各工具内层 cap（`read` 50 KiB、`bash` 30 KB、`webfetch` 40 KiB、`grep`/`find`/`ls` 200 条）更严，已经承担主要约束。
- 测试：`internal/runtime/{microcompact_test.go,skills_index_test.go,reminder_test.go,prompt_test.go}`、`internal/agenttool/read_tool_test.go`。
- 文档：`README.md`（系统提示词组装/技能/压缩/配置表）、`config.toml.example`、`docs/harness-capability-matrix.md`。

预期效果：19 技能无 MCP 场景固定开销从约 10.9k tok 降到约 9.1k tok（技能块 -1.3k、base -0.25k）；MCP 场景仍需 §5 的延迟加载才能线性收益；长工具会话（10 个 10KB 结果、30k 窗口）可完全避免一次全量压缩，改由折叠回收约 10k tok；单个 read/grep/webfetch 的最大输出从约 25k/25k/25k tok 降到 12.5k/约 1.5k/10k tok，多提醒场景每轮省下重复前导。

---

## 5. 后续高杠杆方案（P0/P1）

### 5.1 延迟工具加载（`tool_search` + 工具目录）

- 现状：所有工具声明（尤其 MCP）每轮全量发送。
- 设计：`internal/agenttool/catalog.go` 维护“全部工具宇宙 + 已揭示集合”；`Advertised()` 产出核心工具与已揭示工具，`ToolFilter` 只作用于 `LlmContext.Tools`（`agentCtx.Tools`/注册表/执行器保持全量，模型提前直呼也能按真实 schema 校验）。`tool_search` 始终可用；系统提示追加 deferred 块列出服务器/组摘要。
- 触发：可延迟声明 ≥ `min(10% 窗口, 16k tok)`（下限 4k）时自动启用；揭示粘性、一次 top-K（默认 8）、每会话揭示预算（默认 8 次）；`tools.defer = off|auto|always` 与 `PIGO_TOOL_DEFER=off` 逃生。
- 默认延迟组：background（bash_output/kill_bash/bash_jobs）、async（task_output）、schedule（3 个）、diagnostics（log_read/session_log）；`list_models`/`pigo_config`/`memory_search` 不延迟。
- 缓存代价：tools 在缓存前缀最前，揭示一次会整段失效；阈值 + 粘性 + 批量 + 揭示预算 + JIT 提示（首次 async/后台结果里附一行提示）把次数压到最少。Anthropic 原生 `defer_loading` 可作 Phase 3。

### 5.2 超限结果落盘 + 指针（artifact spool）

- 复用 `session.ArtifactStore`（`Put/Read/ResolveFor`）与 `read artifact:`；新增 `run.AttachResultSpool` 绑定 resolver。
- executor 结果整形：在预算内原样返回（保持内容块顺序）；超限且 ≥4 KiB 时写 artifact，inline = 头部 + `artifact:<sha>` 指针 + `read {path:"artifact:..."}` 指令；`Details.spilled` 记录指针；spool 失败回退现有截断。
- 子 Agent 报告 inline 收紧到 32 KiB + 指向 outcome store / `task_output`。

### 5.3 摘要与历史

- 摘要转录按年龄分层 + 同内容读结果去重，减少 `first_round_trimmed`。
- `[checkpoint] keep_recent` 配置键。
- 解析 `cache_read_input_tokens`/`cached_tokens` 到 `Usage`，telemetry 记录缓存命中率；前缀哈希探针定位缓存失效。
- `cache_control` 断点（system/tools 末尾与最新检查点）。

---

## 6. 参考来源

- Crush 源码：`/root/src/crush-upstream/internal/agent/{agent.go,prompt/prompt.go,templates/coder.md.tpl,tools/bash.go,tools/view.go}`。
- pi 源码：`/tmp/pi-research/packages/coding-agent/src/core/{tools/truncate.ts,tools/read.ts,tools/bash.ts,tools/output-accumulator.ts,skills.ts,compaction/compaction.ts,agent-session.ts}`、`docs/compaction.md`。
- opencode 源码：`/tmp/opencode-research/packages/core/src/session/compaction.ts`、`recent-text.ts`。
- Codex 源码：`/tmp/codex-research/codex-rs/{core/src/compact.rs,core/src/compact_remote_v2.rs,core/src/compact_token_budget.rs,utils/output-truncation/src/lib.rs,protocol/src/openai_models.rs,core/src/config/mod.rs}`。
- Gemini CLI 源码：`/tmp/gemini-research/packages/core/src/context/{toolOutputMaskingService.ts,toolOutputDistillationService.ts,chatCompressionService.ts}`。
- Goose：`/tmp/goose-research/crates/{goose/src/context_mgmt/mod.rs,oi-kit-context-management/src/lib.rs}`。
- Anthropic, *Effective context engineering for AI agents*；*Tool Search Tool / advanced tool use*；*Prompt caching*；Claude Code MCP 文档（Tool Search / 4,096 字符描述截断）。


---

## 7. 补充：kimi k3.1-pro 终版报告的版本级核验

报告（6m12s，源码 commit 记录见下）补充了本文件原先未展开的细节，归档如下：

- **Codex**：`DEFAULT_PROJECT_DOC_MAX_BYTES=32KiB` 为 AGENTS.md 总预算；`tool_search` 通过 BM25 检索 deferred 工具 metadata 并在下一轮揭示；`DEFAULT_MAX_OUTPUT_TOKENS=10_000`（unified exec）+ 1.2× 序列化余量；上下文上限 `resolved_context_window * effective_context_window_percent / 100`，另有 `DEFAULT_ASYNC_COMPACTION_THRESHOLD_PERCENT=65` 的异步压缩阈值（不可与同步触发混用）；本地压缩请求超窗时逐个删除最旧 history item 重试。
- **opencode v1 vs dev**：v1 的 prune 是**显式开启**的 `PRUNE_MINIMUM=20_000` / `PRUNE_PROTECT=40_000`（只豁免 `skill`，保护最近 user turn，批量改 `[Old tool result content cleared]`，不每轮改写）；dev 才是 `RESERVE_SHARE=0.15`、`PRECOMPUTE_LEAD=60_000`、5 级摘要转录降级。本文 §1 的 opencode 行需按版本区分阅读（pigo 的 microcompact 设计参考了 Gemini CLI 的保护窗口 + opencode v1 的 40k/20k 批量思路，但采用 75%/50% 触发比示例更保守且默认开启，见 §3.3）。
- **Claude Code 公开文档**：tool search 在可延迟定义 ≥10% 窗口时激活（默认每次加载 5 个）；MCP 描述 4,096/16,384 字符上限；skill listing 截 1,536 字符；skill 正文 compaction 生命周期 5,000/25,000 tokens；context editing `clear_tool_uses` 默认 100k 触发、保留最近 3 个 tool uses；明确警告“清理旧内容会让缓存前缀失效，必须一次清够”。
- **Aider**：`max_chat_history_tokens = clamp(max_input_tokens/16, 1024, 8192)`，repo map 预算 1024–4096；`ChatSummary` 尾部约 history budget 一半，超限递归摘要（深度 >3 整段摘要），后台摘要完成后仅在消息未变时替换。
- **Goose**：`DEFAULT_AUTO_COMPACT_TOKEN_LIMIT=225_000`（按 `min(fraction, 225k/context_limit)` 取阈值）；`GOOSE_TOOL_PAIR_SUMMARIZATION` 默认关闭、批大小 10、保护最后 N 个 tool call。
- **Roo Code**：`condense` 采用 fresh-start model（有效 API history 只保留最新 user-role summary 及其后消息，原消息用 `condenseParent` 关联，rewind 清理孤立关系恢复原消息），不是简单的最近 N 条 sliding window。
- **报告对 pigo 的补充建议（未全部落地，列入 §5）**：AGENTS.md 32KiB 预算 + 超限 warning；skills listing 总量预算与 compaction 后已加载 skill 的 5k/25k 生命周期；MCP schema 成本先在 `/context` 或 `/mcp` 展示再按 5%–10% 阈值 deferred；executor 兜底收紧到 50 KiB（评审后未采用：会破坏 log_read/session_log 默认 64 KiB JSON envelope 与 TUI inspector 夹具，保留 100 KB 兜底，见 §4）；子代理 final report 软上限 8–16 KiB + artifact 展开；后台预计算摘要（到阈值再安装）。

### 来源 commit

- Codex `cfbdbdcc4a6308425c91e70d30fca332f1bdd530`
- Crush `b4e2501361a1e1b01a8e18022369acb68cdc5a95`
- pi `b1286258801cdb75e6e37b75948c72bc393a8514`
- opencode v1 `c618499abc63a8f3006ab640c698e45b1e77ccf8`；dev `c1a65afcf8b230b8013fe7dc45f2bc211830d8de`
- Gemini CLI `4b0312ccb8e66991d2d927894b1baf2eaf4c3268`
- Goose `250d77def390b48065d22aa8841e1404361b69d8`
- Aider `5dc9490bb35f9729ef2c95d00a19ccd30c26339c`
