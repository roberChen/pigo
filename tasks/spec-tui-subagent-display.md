# TUI 子 Agent 状态栏、预览抽屉与全屏实时查看（v14）

> 本文是设计规格（SPEC），不包含实现。落地时按本文的契约与文件清单实施。
>
> v2 根据 Round 1 独立对抗性评审（`/tmp/pigo-spec-reports/TSD-review.md`：4 BLOCKER / 10 MAJOR / 5 MINOR / 4 OBSERVATION）修订：wire 协议改为「有界 Known + 不可变 pinned 快照 + 不透明 cursor + 块内字段分片」；`agenthost.Host` 保持 36 方法冻结，新增可选能力接口；转换器改放 `hostwire`；中央权限表补登记。
>
> v3 根据 Round 2 双模型复审（`TSD-review2-kimi.md`、`TSD-review2-minimax.md`）逐条修复：整 snapshot 序列化预算 + rune 二分；`bottomChromeLayout(inputRows)` 无环；`pending.expectedCur` + 请求身份校验；`Interrupted` 唯一设置点；`ToolExecutionUpdateEvent`/孤立 `tool_result`；pin 按 WatchID 归属；retired 读路径；`provisionalUntil`；内存预算 + spool 溢出。
>
> **v4 根据 Round 3 双模型复审（`/tmp/pigo-spec-reports/TSD-review3-kimi.md`：1 BLOCKER / 7 MAJOR / 4 MINOR；`TSD-review3-minimax.md`：5 MAJOR / 11 MINOR）修订**：
> - **R3-B1（页预算精确到返回结果）**：装页候选含确切 `NextCursor`（游标只引用快照 id `s-<n>`，**由构造 ≤ 512 字节**）、`Resync`/`Pinned`/`HasMore`、非 nil Blocks 与完整元信息；用**精确 JSON 字节记账**（转义长度前缀和，测试与 `json.Marshal` 差分等价）避免 O(page²)，末页一次 marshal 断言 `≤ pageBytes`；信封预留契约明确限定为「请求 id ≤ 64 字节的客户端」（`hostclient` 为 `c-<n>`），manager 用 64 字节占位 id 构造真实 `hostapi.Response` 做整帧硬检查。
> - **R3-M1（pin 先校验目标）**：先查 live/retired，目标不存在则**不创建/不刷新/不移动任何 pin**；目标存在后才获取/续期/原子移动 pin（移动即删除该 watchID 名下旧快照）；startup/无效 id 不消耗 8 个槽。
> - **R3-M2 / MiniMax N-1（spool 归属实例）**：`Release` 只释放该 watchID 的 pin 与其拥有的分页快照，**绝不删除/截断/写入 spool**；spool 只随 retired 过期、同 id 复用、`Shutdown` 删除；`Release && !Pin` 短路不读正文（n-10）。
> - **R3-M3 / MiniMax n-3（final `Unchanged+Done` 完成冻结）**：final/finalPending 收到合法 `Unchanged` 且 `Done` 时立即完成最终拉取（`frozen=true, finalPending=false`），不重试到超时。
> - **R3-M4 / MiniMax N-2（快照保护唯一来源是 pin）**：删去「最近刷新过即保护」旁路；只有持有针对该目标的有效 pin 的快照续期且不被容量淘汰；每 watchID 至多 1 个 pinned 快照；未受保护 ≤ 8，表总数硬上界 16。**watchID 为检查器会话级稳定标识**（跨目标/模式不变），切换目标原子移动 pin，Tab 循环与预览↔全屏不再消耗 pin 或使游标失效。
> - **R3-M5（远程取消的诚实契约）**：本地直连 `ctx` 真正中止读；远程传输仍以 `context.Background()` 执行会话工作（既有策略），取消只停止本地等待并丢弃迟到响应；服务端工作量由「每页只读相交块 + 快照不驻留正文 + `Release` 短路 + 单在途」独立界定，不再声称远程取消会中止服务端读。
> - **R3-M6 / MiniMax n-7/n-8（TUI 与 runtime 的硬内存界）**：新增 `viewStore`（每视图 RAM 8 MiB 预算 + 32 MiB 本地临时文件溢出，单块 >8 MiB 或超配额诚实 `omitted`）；每 view 行缓存合计 ≤ 8192 行；runtime 每子 agent 上限 `min(32 MiB, 128 MiB / n)`，活跃块 ≥ 2 MiB 实时预览前缀置 `LiveCapped`、落定时权威替换并溢出；spool 磁盘配额 256 MiB/会话；分页快照只存元数据 + `spoolRef` 不持有正文（续页按需读 spool）。
> - **R3-M7（有界任意滚动可执行）**：统一 `blockRowSource`（`TotalRows` + `Rows(start,end)`）三类实现（小块缓存 / 大块 16 KiB 分段索引 / Markdown 围栏安全分段与 `toolCard` 分节行源）；`viewRowIndex` 前缀和定位全局行；`lineWindow` 只保留 ≤ `3×viewport+2` 行；明确首次建索引 O(块) 一次、之后滚动 O(相交段)，内存/分配测试可度。
> - **MiniMax N-3（sweep 不冻结晚注册子 agent）**：`retireSweep` 且从未 `liveSeen` 的 id 只移行、不 tombstone、不触发检查器结束流程（给回 `startupGrace` 窗口，重新收养后恢复轮询）。
> - **MiniMax N-4（`markdownBody` 范围）**：新增规则**仅** `if c.state == cardInterrupted { return false }`；保留 `applyToolEnd` 在设 state 前调用 `markdownBody()` 的既有契约，主 transcript 的 task 报告不变。
> - **MiniMax N-5（composer 全屏 + 阻塞层）**：`reconcileComposerFullscreen()` 在阻塞层激活时先退出 composer 全屏（保留草稿）并 relayout，阻塞层可见且拥有按键；进入检查器全屏同样退出 composer 全屏。
> - 其余 minors：n-4（pending 期间 `Unchanged` 第一句丢弃）、n-5（修正 §12.1 两条几何断言）、n-6（hostapi 声明 `MaxMetaRunes` 与全部常量）、n-9（删除不可实现的「严格前进」校验，改为构造保证 + 客户端不前进游标判定）、n-11（`previewHidden` 去环、`startupGrace` 等声明为常量）、R3-m1（响应目标身份 `snap.ID == req.targetID` 与续页元信息身份校验）、R3-m2（唯一 `bumpResync`，阈值统一 `>=3`，终态粘性）、R3-m3（final 超时 `min(10s, max(0, Until(finalAt)))`，无 1s 下限）、R3-m4（活跃块硬上限 + 落定替换）。
>
> **v5 根据 Round 4 双模型复审（`/tmp/pigo-spec-reports/TSD-review4-kimi.md`：2 MAJOR / 9 MINOR / 7 OBS；`TSD-review4-minimax.md`：3 MAJOR / 7 MINOR / 4 OBS）修订**：
> - **N-1 / N4-2（按需 rehydrate）**：非游标请求不再一次性读回全部已溢出正文。步骤 3 只拷贝元数据 + `spoolRef` + 逃逸长度（无 I/O）；delta 只读变更块（若原始后缀长度已超页预算则不读直接升级全量）；全量同步先流式冻结/复用 spool 引用（逐块、每次一个记录），再按页只读相交块；非游标工作受每注册表并发槽（`transcriptSlots=2`，带 ctx）限制。修正三处「每页只读相交块」的措辞；新增峰值分配与 per-poll spool 读计数测试。
> - **N-2（spool 配额 = 当前占用 + 优先级）**：`spoolBytes` 改为当前占用字节，文件删除即扣减；配额分优先级：retired 冻结 > 分页快照冻结 > live 子 agent 溢出（后两者中 live 溢出只能用 `quota - reserve`，`SpoolReserve=64 MiB`）；新增回收与优先级测试。
> - **N-3 / N4-1 / N4-8（精确字节记账与 Go JSON 一致）**：完整镜像 `encoding/json`（`escapeHTML=true`）的转义规则：`"`、`\`、`\n`/`\r`/`\t`、其余 C0 控制字符 `\u00XX`、`<`/`>`/`&` → `\u003c/\u003e/\u0026`、U+2028/U+2029、非法 UTF-8 字节 → `\ufffd`；`StartedAt` 令牌按实际 `time.Time` 一次 marshal 计长；每个单位的增量含尾块标志与游标长度差；用**稀疏转义列表**（只记录会扩张的字节及其增量，O(#escaped) 内存，O(log n) 查询）取代 O(len) 前缀表；差分测试扩展 `<>&`、U+2028、孤立非法字节、纳秒时间。
> - **N-4（零单位/元信息空页）**：空页装不下第一个单位或（无单位时）元信息模板本身 → `ErrTranscriptTooLarge`（无条件），测试 0 块与元信息超页。
> - **N-5 / N4-4（Known 与本地 omitted）**：`viewBlockMeta` 增加四字段长度与 `bodyValid`；定义 `view.knownVersions()`：仅报告本地正文有效（非本地 omitted）的最后 ≤16 块；本地 omitted 块不进 Known，服务端因此发完整替换（`Start=0, Present=true`）；若仍收到 `Start>0` 则走 `bumpResync` 协议违例；新增 9 MiB 块占位稳定测试。
> - **N-6 / N4-5（TUI 磁盘/内存总量）**：全局至多一个 `pending` store → 合并后的诚实上界为 RAM ≤ 40 MiB（4×8 + 8）、磁盘 ≤ 160 MiB（4×32 + 32）；`viewsMaxDisk = 5 * viewSpoolQuota`，在提交/LRU 时强制淘汰最旧 view 直至合计 ≤ 上限；修正全部 128/64 MiB 陈述（§8.3/§13.1/§14/§15.3 已同步）。
> - **N-7（discardPending）**：统一 `discardPending(view)`（关闭并删除 pending store 临时文件），在目标切换、最终抢占、close、reset、`bumpResync` 全部路径调用；测试切换中途丢弃后临时目录为空。
> - **N-8（模式切换不丢弃 pending）**：目标切换才 `targetGen++`/取消/丢弃 pending；预览↔全屏的同一目标模式切换仅重算布局，保留 `current` 与 `pending`（测试 in-flight 页不取消、pages 继续增长）。
> - **N-9（全屏 composer 与预览键序）**：优先级第 9 行增加「且 `!m.input.Fullscreen()`」，全屏 composer 下 `Enter`/`↑/↓`/`Esc` 归编辑器。
> - **N-10（未受 pin 保护的慢速分页）**：容量保护仍只由 live pin 授予，但续页允许刷新快照自身 `expiresAt`（仍可被 8 槽容量淘汰）；`ErrTranscriptCursorExpired` 触发的重同步不计入 `resyncs` 终态阈值（`bumpResync(..., count=false)`），防止慢链路或淘汰循环变成假 `transcript desync`。
> - **N-11（快照 key 命名）**：快照表 key 更名为 `snapKey`（`s-<n>`）；响应 `ID` 恒为 target id，`s-<n>` 绝不出现在响应里。
> - **N4-3（viewStore 回收）**：临时文件记录可回收——替换/再次溢出的旧记录计入 `deadBytes`；`liveBytes + newSize > quota` 且有死字节时先**压缩**（仅重写存活记录到新临时文件并原子替换），再尝试写入；仅当存活正文本身 > 配额时才本地 `omitted`（诚实占位，排除 Known）；新增往返滚动无 omitted、压缩后 `DiskBytes()==存活字节` 的 churn 测试。
> - **N4-6**：manager 对 `p.Cursor != ""` 的续页跳过 `len(raw) > page` 后置比较（快照创建时的 pageBytes 权威）。
> - **N4-7**：§6.1 的 `LiveCapped` 不变量改为「只有权威落定事件清除；被 `markDone()` 中断且曾 capped 的块保留 true」。
> - **N4-9**：删除 §8.3 过时的 `mergeBlocks` 声明（唯一签名在 §8.2）；`applyTranscriptResponse` 显式接收 `applyCtx`（含 `finalPending`/`mode`/`spoolDir`/预算/`now`）。
> - **N4-10 / OBS-2 / OBS-4 / OBS-7 等**：`fit` 在 `r.mu` 外执行（`r.mu` 下仅收集）；首次打开大块 Markdown 的行数索引异步/增量构建（`subagentIndexMsg`，footer `… / …`）；spool 冻结按 `(instance, seq, rev)` 去重保证 `guardLease` 重试幂等；同 id 复用保留指向该 id 的 pin；`releasedWatch` 短窗忽略迟到的 `Pin=true`；`everLive` 只增不减；观察重新收养时清除启动期 `terminalErr`；`reconcileComposerFullscreen` 只在 `Update`/`handleKey` 改状态，`renderContent` 只按 `blockingOverlayActive()` 选分支。
>
> **v6 根据 Round 5 双模型复审（`/tmp/pigo-spec-reports/TSD-review5-kimi.md`：1 MAJOR / 8 MINOR / 6 OBS；`TSD-review5-minimax.md`：2 MAJOR / 7 MINOR / 4 OBS）修订**：
> - **R5-1 / N5-1（viewStore 回收）**：压缩触发改为死字节驱动：`liveBytes+newSize > spoolQuota` ∨ `deadBytes > max(spoolQuota/4, 64 KiB)` ∨ `live+dead+newSize > spoolQuota` → `compact()`；`DiskBytes()` 改为**物理文件大小** `liveBytes+deadBytes`，配额与 `viewsMaxDisk` 按物理大小计；`compact()` 先关 handle 再原子 rename 并重开（Windows 兼容）；重溢出内容未变时复用旧记录；churn 测试改为每步物理大小 ≤ 配额、默认 8 MiB/32 MiB 下 `compactions > 0` 可达（另加 12 MiB 场景）。
> - **N5-2 / R5-7（runtime spool 记账与压缩）**：统一 `spoolBytes` = 文件内全部记录（存活 + 未压缩死记录）字节和；新增**文件级压缩回收**规则（`deadBytes > liveBytes` 或 `> quota/8` 时重写存活记录、关 handle → rename → 重开、`r.mu` 外执行、重算 `spoolRef.off`）；`spoolRef` 唯一声明 `{off,size,key,textLen,argsLen,resultLen,diffLen,refs}`，`spoolKey.rev` = 块级 `full.Rev`；删除悬空的「见 §6.4」引用；`SpoolReserve` 为 retired 与快照冻结共享（R5-12 诚实声明）；单页全量同步**不冻结、不写 spool**（R5-13）；补「观看实时子 agent 的磁盘代价」说明。
> - **协议/契约修正**：§7.6 cursor-expired 行改为 `bumpResync(..., count=false)` 不计入 `>=3` 阈值（N5-3）；`Release` 迟到抑制改为**请求序号 `PinSeq` 顺序判定**（新 `PinSeq` 正常获 pin、`Release&&Pin` 自携不重 pin、`PinSeq==0` 回退按 `(watchID,targetID)` 5s，N5-4 / R5-8）；`jsonEscapeRune(r rune)` 改为字节感知 `jsonEscapeAt(s,i)` 并做字符串级差分（N5-6 / R5-6）；`sizeMin` 改称预算上界 `sizeMax`（R5-14）；§11.3 `markDone()` 改为「保留 `LiveCapped`」（R5-3）；§6.3 第 8 步与 §12.1 统一「续页刷新快照 TTL」（R5-2）；§8.2/§13.1 远程工作量措辞与 §7.4 对齐（R5-4）。
> - **TUI 契约**：`everLive` 移到 `Model` 上（服务行生命周期、`closeInspector` 不清）并由**所有 id-bearing 事件**写入（R5-9 / N5-5）；`subagentIndexMsg` 改为在 `Update` 拷贝正文副本、命令只返回计数并有五元组过期丢弃规则、`-race` 测试（R5-5 / N5-7）；删除 §8.3 旧的「可保留该 view 的 store」许可，`closeInspector` 一律关闭并删除 store（N5-8）；TUI RAM 陈述区分静息 40 MiB 与瞬态 48 MiB（R5-15）；`viewsMaxDisk` 和为含 pending、作为防御性断言并有注入测试（R5-11）；O4-2/R5-10 安全前提写入 §8.4/§13.1；§15.2 过时游标行更正（O4-3/N5-9）。
>
> **v7 根据 Round 6 双模型复审（`/tmp/pigo-spec-reports/TSD-review6-kimi.md`：0 BLOCKER / 0 MAJOR / 8 MINOR / 4 OBS；`TSD-review6-minimax.md`：0 BLOCKER / 0 MAJOR / 6 MINOR / 9 OBS）修订**：无 BLOCKER/MAJOR；逐条修复本地一致性与接线缺口：§7.4 第 5 步转发 `PinSeq`（K6-2/N6-1）；§6.3 第 1 步快照 TTL 不再被 pin 门控（K6-1）；§6.2/§11.1 单页全量同步先判单页、不冻结（K6-3/N6-2）；runtime 压缩触发统一为 `deadBytes > liveBytes` 或 `> quota/8`，补读/压缩互斥与追加阻塞（K6-5/K6-6/N6-O9），写失败前先压缩重试（K6-11）；`spoolIndex` 改 `map[spoolKey]*spoolRef`（K6-7）；`viewStore` 复用按 `spilledRev` 指纹并拆分静态/内容变化 churn 测试（K6-4/N6-4）；异步索引改为不可变字符串头别名并按 `indexBatchBytes=2 MiB` 限批，声明 `view.indexing`（K6-8/K6-10/N6-6/N6-O6）；`jsonEscapeAt` 去掉 `err`（K6-9/N6-O2）；`releasedAt` 按时间清理 + 16 项硬上限（N6-5）；`releaseSubAgentPin(watchID, pinSeq)` 与 Release 序号统一为 `++pinSeq`，删 `reqSeq`，§11.1/§11.4 示例补 `pinSeq`，§15.2/§15.4 过时行更正（K6-12/N6-O1/N6-O5）；`fit` 统一命名（N6-O7）；`spoolFieldLen` 名称退役、步骤 3 字符串别名说明（N6-O3/N6-O4）；本地/远程超长 WatchID 差异备注（N6-O8）。
>
> **v8 根据 Round 7 双模型复审（`/tmp/pigo-spec-reports/TSD-review7-kimi.md`：0 BLOCKER / 0 MAJOR / 4 MINOR / 4 OBS；`TSD-review7-minimax.md`：0 BLOCKER / 1 MAJOR / 2 MINOR / 4 OBS）修订**：
> - **N7-1（MAJOR，`pinSeq` 归零导致 closeInspector 后重开被抑制）**：不变量「`pinSeq` 只在 `watchID` 换新时归零」写入 §8.2/§8.4/§8.3（`closeInspector`/退出全屏/关闭预览发 Release 后保留 `watchID` 与 `pinSeq`；仅 `resetSubagentInspector` 清零并换新 `watchID`）；§6.3 第 0/1 步抑制分支自身增加年龄检查 `now.Sub(releasedMark.at) < releasedWatchGrace`，清理触发加入每个请求入口；§12.1 加「`closeInspector` → 1s 后对另一目标重开 → `Pinned=true`」用例。
> - **N7-2**：`releaseSubAgentPin(targetID, watchID, pinSeq)`，wire `id` 取 `inspector.targetID`（为空不发）；hostmanager 矩阵加 `release:true` 携带 id 用例。
> - **N7-3**：§6.2 写明不变量——`spoolRef.off/size/refs` 只在 `r.mu` 下读写；任何读正文路径（含 §6.3 第 3 步拷贝的 `metaBlocks`、`fit()` 的 `spilled`）I/O 前必须重新取 `r.mu` 快照，不在锁外解引用；§12.1 加并发压缩+增量/全量同步 `-race` 用例。
> - **K7-4**：压缩「存活记录」定义补齐——`refs > 0` 或 digest/retired 仍有 `(seq,rev)==key` 的块，或仍在进行的冻结写入（写记录即 `refs++` 至快照入表/放弃）；加交错测试。
> - **K7-1 / N7-5 / K7-2**：索引批实际上界 `indexBatchCap = max(indexBatchBytes, 单块正文) ≤ 8 MiB`；瞬态常驻改为「静息 40 + 渲染块 8 + 索引批别名保留 8 = ≤ 56 MiB」并同步 §2.1/§8.3/§12.1/§13.1/§14；§10/§13.1 的「正文副本」改为不可变字符串头别名。
> - **K7-3 / N7-4**：索引过期判定改为按块 `(seq, blockRev, width)`（不再用 view 级 rev），丢弃时清 `indexing[seq]` 并由下一次渲染重新派发；`bumpResync`/`commit`/关闭/reset 清空 `indexing`。
> - **N7-6 / N7-7 / K7-5..8**：Release 调用点统一指向 §8.2（预览/全屏/retire 自动关闭/重置）；§11.2/§11.3 补 `pinSeq`；§6.4 字段列表与 §10 清单补每实例 `spoolGen`/`compacting`/`liveBytes`/`deadBytes`；§6.2 观看代价措辞改为「多页全量同步」；§15.4 交叉引用改指 §15.6；`≤ 2 × 存活字节` 加「至多一条待触发记录」余量说明。
>
> **v9 根据 Round 8 双模型复审（`/tmp/pigo-spec-reports/TSD-review8-kimi.md`：0 BLOCKER / 0 MAJOR / 3 MINOR / 5 OBS；`TSD-review8-minimax.md`：**PASS**，0 BLOCKER / 0 MAJOR / 2 MINOR / 6 OBS）修订**：
> - **K8-0 / N8-1**：§12.1 的子索引批断言改为 `indexBatchCap = max(indexBatchBytes, 单块正文)`，与 §8.2/§8.8 统一。
> - **K8-1**：冻结记录存活谓词补齐复用路径——**新写或复用**已有 `spoolRef` 都立即 `refs++` 并持有到快照入表/放弃（否则并发压缩会丢被复用的旧记录）。
> - **K8-2 / N8-O1**：`SubAgentReleasedWatchGrace` 注释改为「Release 抑制的年龄上界（PinSeq!=0 与 PinSeq==0 回退都用）」。
> - **K8-4 / N8-O4**：`ErrClosed`/host close 统一走 `resetSubagentInspector()`；`swapToSession` 只发一次 Release（`reset` 不再另发）；`releaseSubAgentPin(sessionGen, targetID, watchID, pinSeq)` 捕获会话引用（N8-2：异步命令不发给新会话）；预览 Esc 到存活目标不释放 pin（仅退出至无预览/关闭预览/retire/重置才释放）。
> - **Kimi OBS-3**：`pinSeqSeen[watchID]` 使乱序到达的 `Release(N)` 不能覆盖更晚的 `Pin(N+1)`；**Kimi OBS-4** `storeProbe.indexAliasBytes` 探针；**Kimi OBS-5** §6.2 `≤2×live` 余量措辞；**N8-O5** §11.1 fetch 补 `pinSeq`、§8.4/§8.8 释放 pin 指向 Release 调用点（Esc 到存活预览不释放）；**N8-O6** `spoolRef.refs` 注释；**Kimi OBS-1** §15.7 笔误。
>
> **v10 根据 Round 9 双模型复审（`/tmp/pigo-spec-reports/TSD-review9-kimi.md`：0 BLOCKER / 0 MAJOR / 3 MINOR / 5 OBS；`TSD-review9-minimax.md`：0 BLOCKER / 0 MAJOR / 2 MINOR / 4 OBS）修订**：
> - **K9-1 / N9-2**：Release 归属写死——`closeInspector` 发一次；`resetSubagentInspector` **永不发**（`swapToSession` 在调用前发一次；host close/`ErrClosed` 不发）；§8.3/§8.4/§12.1 同步。
> - **K9-2 / N9-1**：可选能力接口改为 `SubAgentTranscript(ctx, sessionID, id, q)` 显式带会话 id；`manager` 传 `p.SessionID`；`hostremote` 用显式 sid（空则回退 `sessionIDValue()`）；TUI 在调 `NewSession`/`Resume` **之前**捕获 `oldSID` 并传入 `swapToSession(oldSID, res)`；`releaseSubAgentPin(sid, targetID, watchID, pinSeq)`。
> - **K9-3 / N9-3**：`pinSeqSeen map[string]pinSeen{seq, at}`；prune/上限只淘汰非 pinned 且过龄的条目、永不淘汰持 pin 或本次请求的 watchID；Release 乱序判定移到段首；补 §12.1 测试。
> - **K9-4 / N9-4**：RAM 断言改用已声明探针 `sum(store.probe.indexAliasBytes)`。**K9-5** 历史 §15 行补取代指针；**K9-6** §15.8 行标签修正并补 MiniMax N8-O3；**K9-7 / N9-6** `spoolRef.refs` 描述统一含进行中冻结；**K9-8** 冻结/压缩交错测试补复用路径；**N9-5** 单页未入表分支 `refs--`。
>
> **v11 根据 Round 10 双模型复审（`/tmp/pigo-spec-reports/TSD-review10-kimi.md`：0 BLOCKER / 2 MAJOR / 4 MINOR / 2 OBS；`/tmp/pigo-spec-reports/TSD-review10-minimax.md`：0 BLOCKER / 0 MAJOR / 2 MINOR / 7 OBS）修订**：
> - **K10-1 / N10-1（MAJOR/MINOR）**：`pinSeqSeen` 总序规则扩展到**非 Release 请求**——`q.PinSeq != 0 && q.PinSeq < pinSeqSeen[watchID].seq` 的过期 Pin/续页**不获取/不续期/不移动 pin、不删除任何快照、不推进 seq**，以 `Pinned=false` 继续正常读取；相等序号为幂等重试（同目标仅刷新 `expiresAt`）；`PinSeq==0` 旧客户端单独回退（§6.3 第 0/1/2 步、§6.4、§12.1）。
> - **K10-2（MAJOR）**：持久 spool 增加跨进程归属与孤儿回收——每个 `jobs-*` 目录持 `owner.lock`（POSIX flock / Windows LockFileEx，进程死亡即释放）+ 诊断用 owner 记录；首次创建 spool 时扫描并只回收「有 `owner.lock`、`ModTime` 早于 10 分钟、且能取得独占锁」的目录（先 `Rename` 到 `jobs-X.reap-<rand>` 再 `RemoveAll`）；不可加锁/权限失败保守跳过并发 `diag.Diagf`；`$PIGO_HOME/subagent-spool` 根归 runtime 所有、永不删除；§6.1 `SubAgentSpoolReapGrace`、§6.2、§6.4 `Shutdown`、§10（新增 `spool_lock_posix.go`/`spool_lock_windows.go`）、§12.1、§13.1。**（锁已由 v12 K11-1 移到目录之外的兄弟文件 `jobs-<id>.lock`；`owner.lock` 一词仅存于历史记录。）**
> - **K10-3 / N10-2（MINOR）**：Release `tea.Cmd` 的投递契约——`swapToSession(oldSID, res) (Model, tea.Cmd)`、`closeInspector(reason) tea.Cmd`、`onSubagentRetired(id, reason) tea.Cmd`、`applyToolEnd(...) tea.Cmd`、`retireUnregisteredRows() tea.Cmd`、`refreshLiveChildren() (bool, tea.Cmd)`；调用方以 `tea.Batch`（nil 安全）交给 bubbletea；只构造不返回 = 零发送（§8.2、§8.4、§8.7、§10、§11.3、§11.5、§12.1）。
> - **K10-4（MINOR）**：Release 的 `ctx` 为 `releaseTimeout = 5 * time.Second`（覆盖整个命令，含 hostremote lease 重试，不另给第二次尝试），闭包内 `defer cancel()`（§8.2、§10、§12.1、§13.1）。
> - **K10-5（MINOR）**：JSON 转义表改写为明确字节形式（`\n`/`\r`/`\t` 为反斜杠+字母两字节，额外 +1；`\u00XX` 6 字节额外 +5），补控制字符边界测试（§6.3 第 7 步、§12.1）。
> - **K10-6（MINOR）**：§12.1 顶部新增通用 hermetic 测试规则（先 `t.Setenv("PIGO_HOME", t.TempDir())` 再构造；TUI 统一 harness；哨兵测试）。
> - **K10-OBS-1 / N10-OBS-1..7**：§11.1 图改显式 `req.sessionID`；§6.4/§8.2 Release 发送点枚举与 `closeInspector` 描述统一；header v9 标签改为 Kimi OBS-3 / Kimi OBS-4；每实例 spool 字段归 `spools map[uint64]*transcriptSpool`；`quota` 瞬时峰值/静息上界措辞；§6.3 逃逸长度按块 rev 缓存（`Unchanged` 不重扫）。
>
> **v12 根据 Round 11 独立复审（`/tmp/pigo-spec-reports/TSD-review11-kimi.md`：0 BLOCKER / 1 MAJOR / 2 MINOR / 3 OBS；MiniMax Round 11 两次派发均未产出报告，Round 12 重跑）修订**：
> - **K11-1（MAJOR）**：孤儿回收的锁移到**被重命名目录之外**——每个注册表在 spool 根下先创建并锁定**兄弟文件** `jobs-<id>.lock`（0600；POSIX flock / Windows LockFileEx），再创建 `jobs-<id>/` 目录；锁句柄挂在注册表级 `spoolDirLock`，不在 `transcriptSpool` 内（K11-OBS-1）。reaper 扫描 `root/jobs-*` 时以兄弟锁文件为唯一互斥物：持锁期间完成 `Rename(jobs-X → jobs-X.reap-<rand>)` 与 `RemoveAll`，**绝不**在锁句柄打开时重命名或删除锁文件（Windows `os.OpenFile` 无 `FILE_SHARE_DELETE`，因此重命名的目录内不含任何被本进程打开的句柄）；只有 `.reap-*` 空壳由同一锁回收；孤儿锁文件在对应目录消失且 age > 10m、可加锁后单独删除。
> - **K11-2（MINOR）**：reaper 的互斥**覆盖到删除完成**（`Rename` → `RemoveAll` 全程持锁；第二个 reaper 在锁竞争处跳过；不扫描由本进程持有的锁）；重命名后存活但未删完的 `.reap-*` 目录由同一锁文件的后续 reaper 回收；删除失败保持持锁语义、下次重试。
> - **K11-3（MINOR）**：§6.3 第 0 步给出**统一判定表**（`PinSeq==0` 旧客户端；`< seen` 过期只读；`== seen` 复制/重试——任何目标都不移动不删快照，仅同目标刷新 `expiresAt`；`> seen` 才可获取/移动），对**所有 `WatchID != ""` 的请求**（含 `Pin=false` 的普通读取与游标续页）无条件生效；第 1、2 步都先查此表；响应 `Pinned` 一律等于「该 watchID 当前是否持有针对本请求目标的未过期 pin」。
> - **K11-OBS-2**：§10 文件树中的字面 `\n` 拆为两行。**K11-OBS-3**：§13.1 改「age > 10m」与每崩溃进程至多一个未回收目录；§8.2 规则 7 的 `m == nil && rel == nil` 改为 `rel == nil && rcmd == nil`。
>
> **v13 根据 Round 12 独立复审（`/tmp/pigo-spec-reports/TSD-review12-kimi.md`：0 BLOCKER / 1 MAJOR；MiniMax 连续三轮未产出报告）修订**：
> - **K12-1（MAJOR）**：锁文件删除**以 spool 目录确实已删除为前提**——`Shutdown` 顺序改为「关 spool 文件句柄 → `RemoveAll(spoolDir)` → 仅当目录确实不存在才解锁关锁句柄并 `os.Remove(jobs-<id>.lock)`」；`RemoveAll` 失败时**保留锁文件**（解锁关句柄后不删），`diag.Diagf` 一次，残留目录由下一创建 spool 的进程按 reaper ①–④正常回收；`os.Remove(lock)` 自身失败仅在目录已删后发生，走⑤孤儿锁文件规则。§6.2、§6.4、§12.1、§13.1、§14 同步。
>
> **v14 落地修订（常驻状态栏 + 可切换子 agent 状态抽屉）**：按产品要求，底部状态栏**不再被替换**——它始终是 shell 的最后一行（`barRows()`=1），有运行中子 agent 时在栏上新增可点击的 `◈ N` 项（N=运行中数量，0 时隐藏）。点击该项在状态栏**上方**展开（或收起）子 agent 状态抽屉；抽屉默认关闭、关闭时不占任何屏幕行（列表仍在后台更新），最后一个个子 agent 结束即自动关闭、`◈ N` 消失，状态栏逐字节恢复。经典状态栏抽屉与子 agent 状态抽屉互斥（打开其一关闭另一）。鼠标滚轮在子 agent 抽屉或状态栏上移动的是抽屉选择（窗口跟随），在转录正文上仍滚转录。全屏 composer 与阻塞层期间常驻状态栏及已打开抽屉照常绘制。compacting 粘性态下 Esc 仍按最内层优先：预览 → 子 agent 抽屉 → `compactingInterrupt`。本节以下条文（§1、§2.1、§3 D-1、§4、§8.1、§8.4、§8.5、§8.6、§8.7、§8.8、§8.9、§9、§10、§11.3、§12.1、§13.1、§14、§15 O-2）已同步为常驻状态栏契约。
>
> 逐条处置见 §15（15.1 Round 1，15.2 Round 2，15.3 Round 3，15.4 Round 4，15.5 Round 5，15.6 Round 6，15.7 Round 7，15.8 Round 8，15.9 Round 9，15.10 Round 10，15.11 Round 11，15.12 Round 12）。

## 1. 背景

pigo 的 TUI 目前对运行中的子 agent（`task` 工具的同步/异步子任务）只有两处可见性：

1. **底部状态栏**（`internal/cli/tui/statusbar.go`，固定 1 行）展示 model、thinking、skills、MCP、cwd、git、context% 与 task 文本，和子 agent 无关。
2. **子 agent 面板**（`internal/cli/tui/subagentpanel.go`）浮在 spinner 上方，一行一个子 agent；展开后每块只显示 `Detail` 一行的元数据摘要（而且 text/thinking 块的 `Detail` 现在为空），看不到回答正文、推理正文、工具参数与工具输出。完整转录只留在子进程/子 goroutine 的 `AgentContext` 与会话文件里。

同时，`task` 工具卡存在一个实际缺陷：`toolcard.go` 的 `render()` 对 `markdownBody()` 为真的卡（`task`、`compaction`）走单独分支，**完全跳过 `bodyLines()` / `argumentLines()`**，只渲染 header + 子 agent 报告 Markdown。结果是模型通过 `task` 下发的参数（`mode`、`agent`、`model`、`provider`、`thinking_level`、`isolation`、`timeout`、`context_window`、`session_id`、`tools`、`system_prompt`）与最关键的 `prompt` 在默认与展开状态下都看不到。

本规格解决三件事：

1. **task 工具卡完整展示下发参数与 prompt**（修复上述分支缺陷）。
2. **常驻底部状态栏 + 可切换子 agent 状态抽屉**：底部状态栏始终保留；有运行中子 agent 时新增 `◈ N` 项，点击后在状态栏上方展开子 agent 列表（一行一个、多行显示），再次点击或按 `Esc` 收起。抽屉未打开时不占屏幕行；只显示运行中的子 agent，结束即移除。
3. **先预览、再全屏实时查看子 agent 的完整转录**：鼠标点击状态行进入预览（只显示前面的部分），Enter 进入全屏，Esc 退出；全屏实时更新并完整显示子 agent 的全部内容（user/assistant 文本、thinking、工具参数、工具结果/错误/diff、压缩摘要），渲染风格与主 agent 的 transcript / 工具卡一致，不截断；支持多个子 agent 之间切换。

---

## 2. 目标与非目标

### 2.1 目标

- `task` 工具卡的 dispatch 参数区完整展示所有已下发参数值与完整 `prompt`（含多行），默认与展开状态都可见；`task` 报告仍是卡片的响应区。
- 有 ≥1 个运行中子 agent 时，常驻底部状态栏保留并新增可点击的 `◈ N` 项（N 为运行中数量，0 时隐藏）；点击该项在状态栏上方展开/收起子 agent 状态抽屉：一行一个子 agent，稳定顺序，支持多行；抽屉未打开时不占屏幕行；结束的运行中子 agent 立即移除；无运行中子 agent 时抽屉自动关闭、`◈ N` 消失，状态栏在相同模型状态下与改动前逐字节一致。
- 子 agent 状态抽屉每行显示描述、当前活动/最新工具主题、已运行时间、子 agent 上下文 token 数；支持点击与键盘选择。
- 鼠标点击状态行打开该子 agent 的**预览抽屉**：显示头部元信息与转录最前面的若干行（固定上限，不滚动）；点击同一行/其他行可关闭/切换。
- 预览中按 **Enter**（composer 为空时）或点击预览区域进入**全屏查看器**；全屏以整屏遮罩方式展示完整转录，滚动查看，Esc 退出。
- 全屏内容实时更新：子 agent 生成文本/思考、工具参数流式到达、工具结果落地时，已打开的全屏在下一帧（~120ms）看到增量；最终结束前可拿到完整最终快照（查看目标被 pin，直到退出/最终拉取完成）。
- 全屏覆盖子 agent 的**全部转录内容**：user 提示词（含续跑继承的历史）、assistant 文本（Markdown）、thinking 全文、工具调用完整参数与完整结果/错误/diff、压缩检查点摘要；任务卡内嵌的报告也不截断（全屏视角下）。子 agent 的 system prompt 不属于会话转录（主 transcript 同样不显示系统提示）；覆盖它的 `system_prompt` 下发参数在 task 工具卡的 dispatch 区完整显示。
- 多个子 agent：预览中用 ↑/↓ 或点击别的状态行切换；全屏中用 Tab/Shift+Tab 在存活的子 agent 间切换。
- 本地 host 与远程 host（`pigo serve` / hostremote）行为一致；不改变 REPL 与 headless 的既有输出。
- 内存/磁盘上界可陈述且可测试：runtime 每子 agent 驻留 ≤ `min(32 MiB, 128 MiB/n)`、活跃块实时预览 ≤ 2 MiB/块（`LiveCapped`）、spool 文件当前占用 256 MiB/会话（64 MiB 保留、压缩回收）且可完整读回；TUI 每视图 RAM 8 MiB + 临时文件 32 MiB、合计静息 RAM ≤ 40 MiB（瞬态 + 一个正在渲染块 + 索引批别名 ≤ 56 MiB）/ 磁盘 ≤ 160 MiB（物理文件大小，`viewsMaxDisk` 强制）、行缓存 ≤ 8192 行、全屏窗口 ≤ `3×viewport+2` 行；分页快照表 ≤ 16 项且不持有正文字符串。

### 2.2 非目标

- 不把子 agent 的逐 token 内容加进全局有序事件流（那样会向所有订阅者、回放环与 headless 放大流量）。完整内容只按需拉取。
- 不新增子 agent 的控制能力（暂停、取消、重跑）；仍使用既有 `/jobs`、`task_output` 等。
- 不改变 `task` 报告在工具卡中的行数预算（折叠 10 行 / 展开 40 行）；完整内容通过全屏实时查看获取。
- **范围限定为字面 `task` 工具**：用户配置的固定子 agent 以各自名字注册为普通工具（`internal/cli/run/agents.go`），其工具卡保持既有行为，不套用 §5 的 dispatch 区；不在本轮把它们纳入状态抽屉/检查器。加回归测试固定该范围。
- **已结束子 agent 的转录只在「当前仍打开的全屏」中可继续查看**：退出全屏或关闭预览后，不再提供已结束子 agent 的重开入口（retained 快照只服务正在进行的最终拉取）。见 §13.1（m-3）。
- **不提供跨会话/跨重启的转录重放**；retired 只服务最终拉取。spool 文件属于子 agent 实例，随 retired 过期/同 id 复用/`Shutdown` 删除；**查看者的 `Release` 绝不删除 spool**。
- 不改变 REPL / headless / ACP 的展示；不向 ACP 暴露子 agent 转录。
- 不内嵌图片 base64：图片块只显示占位描述（MIME + 解码后字节数），与主 TUI 不内嵌图片的现状一致。
- 进程隔离（`isolation: "process"`）的子 agent：对显式下发 `isolation: "process"` 的 `task` 调用，`applyToolStart` 不再创建状态行（m-2）；不进入 live registry，也不出现在查看器。若某配置面使字面 `task` 默认解析为 process 而参数未写明，则按 §8.3 的启动宽限期降级，不伪造转录。
- 不在全屏查看器里提供鼠标文本选择/复制（只做滚动与切换）；既有 Ctrl+C 等全局按键语义不受影响。
- 不新增 `hostapi` 能力字符串（`capabilities.go` 冻结、golden 测试）；旧远端探测改为一次性调用 + 按 session 代次缓存 `unsupported`（m-4）。
- 不修改 `agenthost.Host` 的 36 方法接口；新增能力走可选接口 `agenthost.SubAgentTranscriptHost`。因此既有所有 Host fake 无需改动。
- 「完整内容」的定义是**执行器之后的投影**：工具输出已由 `agenttool` 的 `clipToolResultContent`（默认 100,000 字节）按既有规则裁剪并带 `[truncated N bytes]` 标记；查看器不再叠加任何截断。见 §13.1（M-4）。运行中的实时预览（`ToolExecutionUpdateEvent` 的裁剪前部分结果）可能暂时大于最终投影，落定时以最终投影为准；活跃块实时预览另有 2 MiB 前缀上限并置 `LiveCapped`，落定后由权威完整内容替换并清除该标志。

---

## 3. 设计决策摘要

| 编号 | 决策 | 选择 | 理由 |
|---|---|---|---|
| D-1 | 状态栏替换还是叠加 | **叠加（常驻 + 可切换抽屉）**：底部状态栏始终是最后一行；有 ≥1 个运行中子 agent 时栏上新增 `◈ N` 项，点击在状态栏上方展开/收起子 agent 状态抽屉；抽屉关闭时不占行、列表后台更新；为 0 时自动关闭并回到原状态栏 | 产品要求底部状态栏不再被覆盖；原字段全程可见且更新；抽屉关闭时 classic 渲染逐字节不变（O-2） |
| D-2 | 子 agent 状态抽屉行数与顺序 | 一行一个子 agent，稳定派发顺序；默认最多 6 行 + 1 行溢出摘要；由共享无环底部分配器（输入行数显式传入，`previewRows()/totalRows()` 含 header+hint）按可用高度收缩 | 多子 agent 可读；不让 20 个子 agent 吃掉整屏；绘制、relayout、命中、测试镜像用同一几何，reserved == painted（M-10） |
| D-3 | 完整转录如何过 wire | **按需拉取（pull）**：只读 RPC `session.subagentTranscript`，复用 frame clock（120ms）轮询；不进事件流 | 全量内容体积大，只对正在看的人传输；不污染 replay 环、headless、观察者 |
| D-4 | 全量内容存哪 | `subAgentDigest` 内与 metadata 块同源维护完整块（同 Seq），不读 `childCtx.Messages` | 子 loop 拥有 messages，并发读取有竞态；digest 已在事件路径上，天然一致且覆盖 prior 历史 |
| D-5 | 增量协议 | 每 digest 全局单调 `rev` + **`Instance`（同 id 复用换新）** + 每块 `rev`；changed = `block.Rev > query.Rev`；**有界 Known（≤16）** + 每字段 append 基准只发后缀；分页用**不可变 pinned 快照 + 由构造有界的不透明 cursor（只含快照 id `s-<n>` 与偏移） + 块内字段字节偏移分片**；页预算按**最终返回 snapshot 的精确 JSON 字节**测量（含确切 `NextCursor`/`Resync`/`Pinned`/`HasMore`/元信息/非 nil Blocks），精确字节记账 + rune 二分，末页一次 marshal 断言 | 不截断任何块（单块可跨多页）；请求/响应大小有界且与 wire 逐字节一致；不 O(page²)；`Unchanged` 只在完整快照已安装后生效且要求 Rev+Instance 匹配（M-1/B-4/R3-B1） |
| D-6 | 全屏渲染 | 复用 transcript / toolCard 样式与渲染器，新增 `unbounded` 模式：无 6/40/400 行预算、无参数截断、无 todo/diff/view 省略；流式文本/思考用增量 wrap，Done 后 Markdown 一次；大块走 `blockRowSource` 分段/分节行源 | 「与主 agent 显示方式一样」+「完整显示所有内容」；避免 O(n²) 重渲染与无界行数组（M-5/M-6/R3-M7） |
| D-7 | 结束后的最终快照 | `SubAgentJobs` 保留最近结束子 agent 的最终快照（有界 4 项/60s/16 MiB；正文在 spool，内存只留元数据）；**pin 按 `WatchID` 归属（60s，最多 8 个活跃查看者；满则拒绝 newcomer 且不驱逐既有；目标校验通过后才获取）**；每个 watchID 至多 1 个 pinned 快照且受保护项不淘汰；未受保护快照 ≤ 8；**watchID 为检查器会话级稳定标识**；retired 的读取与 live 同规则（`Unchanged`/delta/全量分页）；全屏目标结束触发最终拉取（含其分页）完成后才冻结（含 `Unchanged+Done`） | 保证最终完整内容，不被容量淘汰；retained 不在状态抽屉显示（M-3/R3-M1/R3-M3/R3-M4） |
| D-8 | task 卡片参数 | 新增专用 dispatch 区，折叠/展开均**完整显示**所有参数与 prompt，无行数/列宽截断；修复 markdownBody 分支跳过参数的问题 | 满足「所有下发参数与 prompt 完整显示」（O-1/O-4） |
| D-9 | 协议兼容 | `session.subagentTranscript` 为 v2 增量只读方法；旧远端不支持时一次性探测并缓存 `unsupported`，显示固定降级提示，常驻状态栏与状态抽屉仍可用；不新增 capability 字符串 | 不破坏既有方法/证据/能力表；旧 host 不被强行升级（m-4） |
| D-10 | 权限 | 与 `session.history` 同权限：`methodPolicies` 登记 `needHistory`（owner 或持 `history` 能力的 observer）；op 内 `sessionForRead` 校验会话可见性，不再重复能力检查 | 全量转录等同会话历史敏感度；单一授权来源（B-1） |
| D-11 | 空闲时的键盘行为 | 不抢占空闲状态的 ↑/↓ 历史召回；运行中（或已有选择）↑/↓ 选状态行、Enter 预览；空闲后台子 agent 用鼠标点击进入预览 | 保持既有 UX；预览打开后 ↑/↓/Enter/Esc 在 composer 为空时归预览（M-9） |
| D-12 | 进程隔离子 agent | 显式 `isolation:"process"` 的 task 不建状态行；其余沿用「不在 registry 就不显示」+ 启动宽限降级 | 不改变既有展示语义，也不假装可查看（m-2） |
| D-13 | Host 能力扩展 | 不改 `agenthost.Host`（36 方法冻结）；新增可选接口 `agenthost.SubAgentTranscriptHost`，由 `*agentHost` 与 `*hostremote.Host` 实现；TUI 与 hostmanager 用类型断言，缺失时降级 `ErrTranscriptUnsupported` | 与既有 `readOnlyHost`/`historyRebuildHost` 模式一致；所有既有 fake 编译不受影响（B-3） |
| D-14 | 转换层位置 | agentcore↔wire 转换器放 `internal/hostwire/subagent_transcript.go`（guard 已允许 hostapi+agentcore）；`hostconvert` 不动 | `hostconvert` 的 §3.5 叶子白名单不允许 agentcore（B-2） |
| D-15 | 错误分类 | `agentcore` 定义 sentinel（`ErrNoSuchSubAgent`、`ErrTranscriptCursorExpired`、`ErrTranscriptTooLarge`）；`agenthost` 同值别名 + `ErrTranscriptUnsupported`/`ErrTranscriptForbidden`；`hostremote` 用专用 `mapTranscriptError`（含本地 preflight `hostapi.ErrPayloadTooLarge`）；TUI 按矩阵处理（终止/重试/重同步/关闭），唯一 `bumpResync` 阈值 `>=3` | 旧 host、权限、游标过期、载荷过大（wire 与本地 preflight）、无效参数都是终态或重同步信号，不能永远重试（m-4/B-4/R3-m2） |
| D-16 | 渲染/内存策略 | 块级渲染缓存以 `(rev, 长度, more, done, omitted, liveCapped, width)` 为键，≤2048 行/块且每 view 合计 ≤8192 行；大块用 16 KiB 分段/分节 `blockRowSource`；流式文本/思考增量 wrap，Done 后 Markdown 一次；工具参数流式期间 plain、`markdownBody` 卡只在 `ResultDone` 后构建一次；全屏 `lineWindow` 只留 `≤3×viewport+2` 行、按需布局；view 的块正文用 `viewStore`（8 MiB RAM + 32 MiB 临时文件溢出的硬预算）；view 缓存 LRU 4；预览只渲染前 N 行；退出/切换/reset/关闭释放行缓存与临时文件 | 避免 O(n²) Markdown；TUI 行与正文内存有硬上界且描述诚实（M-5/M-6/R3-M6/R3-M7） |
| D-17 | runtime 内存与溢出 | 每 live 子 agent 上限 `childCap = min(32 MiB, 128 MiB / n)`；超出的**已落定**块整块写入会话 spool（可完整读回）并释放内存；活跃块实时预览单块 ≤ 2 MiB 并置 `LiveCapped`（落定事件权威替换并清除）；spool 磁盘配额 256 MiB/会话（超限/不可用诚实 `Omitted`）；spool 写入在 digest 锁外完成；**spool 归属实例，`Release` 不删**；分页快照只存元数据 + `spoolRef` | 长时/并发子 agent 驻留与磁盘均硬有界，内容不截断（M-5/R3-M2/R3-M6/n-7/n-8） |
| D-18 | 检查器标识与身份 | `watchID` 会话级稳定；pin 只在目标存在后获取/原子移动；响应先验 `current`、再验 reqID/三代次/targetID 与 `snap.ID`，续页验游标与元信息身份；`Unchanged`/协议违例统一走 `bumpResync` | 杜绝槽耗尽、游标失效、错目标安装与终态被覆盖（M-2/R3-M1/R3-m1/R3-m2） |
| D-19 | 取消范围 | 本地 host：`ctx` 中止读与 spool 读取；远程 host：取消只停止本地等待并丢弃迟到响应（传输层不传播取消，既有策略），服务端工作量由页相交读取/快照不驻留正文/`Release` 短路/单在途独立界定 | 不声称不存在的远程中止能力（R3-M5） |
| D-20 | composer 全屏与阻塞层 | 阻塞层激活时 `reconcileComposerFullscreen()` 退出 composer 全屏（保留草稿）并 relayout；进入检查器全屏同样退出 | 阻塞层永远可见且拥有按键（MiniMax N-5） |

---

## 4. 总体数据流

```
                       (1) task 工具卡参数
   ToolStart input ──► toolCard.taskDispatchLines ──► 完整参数 + prompt（折叠/展开均显示）
                                                       │
                                                       └─► 子 agent 报告（既有 Markdown 10/40 预算）

                       (2) 状态抽屉（只含运行中；点击常驻状态栏的 ◈ N 项展开）
   runtime subAgentDigest ──► SubAgentProgressEvent ──► TUI subagentPanel（metadata 行）
        │                         + SubAgentsSnapshot ──► 状态抽屉（位于常驻状态栏上方，默认关闭）
        │
        │  (3) 按需完整转录（打开预览/全屏时；Pin=true, WatchID 会话级稳定）
        ▼
   SubAgentJobs.Transcript(ctx,id,q) ◄── agenthost.SubAgentTranscriptHost（可选接口）
        │                                        ▲
        │ 本地直连（ctx 可中止读）                │ hostremote（RPC：有界 Known/cursor/page）
        ▼                                        │
   digest/spool ◄─ 不可变 pinned 快照（仅元数据+spoolRef）── page ──► hostmanager op ──► session.subagentTranscript
        │                                        │
        └─ 增量合并 blocks（append/replace） ──► TUI subagentInspector + viewStore（RAM 8MiB + 临时文件）
                                                 ├► 预览抽屉（前 previewContentRows 行）
                                                 └► 全屏查看器（blockRowSource + lineWindow）
```

关键点：

- **子 agent 状态抽屉和查看器分离**。状态抽屉继续用既有的轻量 metadata 进度（`SubAgentProgressEvent` / `SubAgentsSnapshot`），每帧本来就刷新；完整内容只在预览或全屏打开时，由 `subagentInspector` 通过只读查询按需拉取。
- **全量块为每个 live 子 agent 维护**（不因无人查看而省略），以保证打开查看器时立刻有完整历史；驻留受 `min(32 MiB, 128 MiB/n)` 约束，超出的已落定块溢出到会话 spool 并可完整读回；活跃块实时预览受 2 MiB 前缀上限（`LiveCapped`）约束，落定替换（§6.2、§13.1）。
- **分页永远来自同一个不可变快照**；delta 响应恒为单页且字段永不截断；任何需要多页的响应都升级为 pinned 全量快照（`Resync=true`），快照只保存元数据与 spool 引用，页预算按最终返回 snapshot 的精确 JSON 字节测量（含确切 `NextCursor`）；客户端用 `pending` 累积、只接受匹配游标与身份的续页，收齐末页才提交（§8.3）。
- **一次性提交与诚实降级**：`Done+HasMore` 不提前冻结；最终拉取失败/超时标注「可能不完整」；spool 不可用/超配额标注 `Omitted`；活跃实时预览截断标注 `LiveCapped`；TUI 本地存储超限标注本地 `omitted`；pin 满标注「未固定最终内容」。
- **watchID 会话级稳定、pin 目标校验后原子移动、`Release` 只清查看者自己的 pin/快照**：切换目标不消耗 pin 槽，不使游标失效，不破坏任何实例的 spool（§6.3/§6.4）。

---

## 5. task 工具卡：完整展示下发参数与 prompt

### 5.1 现状缺陷

`internal/cli/tui/toolcard.go`：

```go
rendered := c.headerLines(theme, inner)
if c.markdownBody() {
    rendered = append(rendered, c.markdownBodyRows(theme, inner)...)
} else {
    for _, ln := range c.bodyLines(inner) { ... }
}
```

`markdownBody()` 对 `toolFamily() == "task"` 返回 true，因此 `bodyLines()` 里的 `argumentLines()` 从未执行。折叠/展开时参数和 prompt 都不显示；而 `headerOnlyArgs()` 又把 `description/prompt` 列为 header 已展示，进一步掩盖了问题。

### 5.2 展示规则

为字面 `task` 增加一个专用的 dispatch 参数区，**不经过 `cardInputLines` / `cardArgValueLimit` / `cardExpandedLines` 预算**：

- 作用域：`c.toolFamily() == "task"`。配置的命名子 agent 工具（如 `researcher`）**不**进入该分支，保持既有卡片渲染；加回归测试（O-4）。
- 插入位置：header 之后、报告 Markdown 之前；折叠与展开状态都渲染，内容相同。
- 仅展示调用 JSON 中**实际存在**的键（不补默认值）；键的固定顺序：

```
mode, prompt, description,
agent, model, provider, thinking_level, isolation, timeout,
context_window, session_id, tools, system_prompt,
<其它未知键按字典序>
```

- 每个键一行 `  key: value`：
  - 单行标量：值按卡片内宽 `WrapToWidth` 换行，不截断。
  - 多行字符串（`prompt`、`system_prompt` 或任何含换行符的字符串）：`  key:` 后逐行缩进 4 空格渲染，保留原缩进与空行；只去掉末尾多余换行；每行按 `inner-4` 换行。**不省略、不折叠**。
  - 非字符串（`tools`、`timeout`、`context_window` 等）：`json.Marshal` 紧凑输出，JSON 精确呈现。
  - 缺少可选键：直接不渲染该行。
  - `description` 即使已出现在 header 摘要里也在 dispatch 区完整显示（不套 `headerOnlyArgs`）。
- 报告区：dispatch 区与报告之间插入一个空分隔行（dim）；随后沿用 `markdownBodyRows`（折叠 10 行 / 展开 40 行）不变。
- 参数 JSON 无法解析（`rawArgs != ""`）：完整展示 `args (unparsed)` 与全部原始行，不做 6/400 行截断；标题沿用既有 `lineDim`，正文行沿用既有 `lineBad`（n-13）。
- 回放路径（`session.go` 重放 `newToolCard`）同样走该逻辑，因此恢复会话后 task 卡也完整显示。
- `task_output` 保持既有行为（Header 已显示 `job_id`，正文显示 `wait` 等）；不改其它工具的预算与显示。
- 全屏查看器中的嵌套 `task` 子卡（子 agent 自己派发 task）同样走 `isTaskDispatch` 展示完整参数，并且报告走 `unbounded`（无 40 行上限，§8.8/M-6）。

渲染示例（折叠或展开都一样展示 dispatch 区；此处仅示意）：

```text
▸ … task(调研认证模块)
  mode: sync
  prompt:
    调研 internal/auth 的登录流程，列出风险点，不要修改代码。
    重点关注 token 过期与并发刷新。
  description: 调研认证模块
  agent: explore
  tools: ["read","grep","find"]
  system_prompt:
    你是只读代码审查员。
  ───────────────────────────────────────
  <子 agent 报告 Markdown，沿用 10/40 行预算>
```

### 5.3 实现点

```go
// toolcard.go
func (c toolCard) isTaskDispatch() bool { return c.toolFamily() == "task" }

// render(): header 之后先追加 dispatch（task 专用）
if c.isTaskDispatch() {
    for _, ln := range c.taskDispatchLines(inner) {
        rendered = append(rendered, cardLineStyle(theme, ln.kind).Render(ln.text))
    }
    rendered = append(rendered, "") // 与报告分隔
}
if c.markdownBody() { ... } else { ... }

// taskDispatchLines 返回已经按 inner 宽度包好的完整行（无预算）。
func (c toolCard) taskDispatchLines(inner int) []cardLine
```

- `taskDispatchLines` 构造时按固定 key 顺序取 `c.input`；多行值逐行按 `inner-4` 换行并加 4 空格缩进（保留 `\n` 与空行）；单行字符串 `WrapToWidth`；非字符串 `json.Marshal`；未知键字典序追加。
- **`markdownBody()` 的唯一改动是顶部新增 `if c.state == cardInterrupted { return false }`**（全屏查看器对中断工具卡显示 plain 全文所需；`cardWarn` 现有判空与 `task`/`compaction` 返回 `context`/`true` 的规则**全部保留**，因为 `applyToolEnd` 在设置新 state 之前调用它，此时卡为 `cardRunning`）。`headerOnlyArgs()` 不变（保留给其它路径；task 不再走 `argumentLines`）。
- 单卡极长 prompt 会让卡片很高：这是需求要求的完整展示；主 transcript 自身可滚动，卡片仍经 `rev` 缓存避免重复渲染；全屏查看器对超大卡走 `cardRowSource` 分节行源（§8.8）。
- `task` 卡的 dispatch 区在 `unbounded` 模式下不变（已是完整展示）；区别仅在报告区预算被解除。

---

## 6. 子 agent 全量转录的数据模型

### 6.1 `agentcore` 类型（新增 `internal/agentcore/subagent_transcript.go`）

`agentcore` 是 runtime / agenthost / hostwire / TUI 共享的叶节点类型；全量块结构、查询 DTO、快照与 sentinel 放这里。该文件**只依赖标准库与同包类型**（`agentcore` 是叶子包）。

```go
package agentcore

import (
    "errors"
    "time"
)

// 页预算、上限与内存预算（agentcore 声明单一来源；hostapi 以同值常量再导出，
// hostwire 测试断言相等）。
const (
    // SubAgentTranscriptPageBytes 是一次 transcript 查询的默认页预算（1 MiB）。
    // 语义：本页返回的 SubAgentTranscriptSnapshot 序列化后的 JSON 大小（与 wire 结果
    // 逐字节相同，含 NextCursor/Resync/Pinned/HasMore 与完整元信息）不得超过该值。
    SubAgentTranscriptPageBytes = 1 << 20
    // MinSubAgentTranscriptPageBytes 是调用方给定 pageBytes 的下限（64 KiB）。
    MinSubAgentTranscriptPageBytes = 64 << 10
    // SubAgentTranscriptKnownMax 是调用方可携带的已知块版本上限（尾部最近至多 16 块）。
    SubAgentTranscriptKnownMax = 16
    // SubAgentTranscriptFrameReserve 是 JSON-RPC 响应信封预留字节：
    //   {"jsonrpc":"2.0","id":<≤64B>,"result":<page><...>}\n
    // 约定：本保证仅覆盖「请求 id ≤ 64 字节」的客户端（hostclient 生成的
    // "c-<uint64>" ≤ 24 字节）；协议本身不对任意客户端的 id 长度设上限
    // （hostapi.ParseClientMessage 接受任意合法 JSON string/number id，服务端原样回显），
    // 因此超过 64 字节的自定义客户端 id 不在本预留保证内（由客户端自行负责）。
    // manager 以 frameLimit - Reserve 作为 pageBytes 上限，并用 64 字节占位 id 构造真实
    // hostapi.Response 做整帧硬检查（§7.4 第 8 步）。
    SubAgentTranscriptFrameReserve = 512
    // 字段/标识长度上界（超出由 hostmanager 拒绝为 INVALID_PARAMS，保证信封有界）。
    SubAgentTranscriptMaxIDBytes      = 256
    SubAgentTranscriptMaxWatchIDBytes = 64
    SubAgentTranscriptMaxCursorBytes  = 512
    // SubAgentTranscriptMaxMetaRunes 是 Description/Activity 进入转录响应的最大 rune 数
    // （digest 内单行化并截断；保证 envelope 有界，Metadata 事件不变）。
    SubAgentTranscriptMaxMetaRunes = 512
    // 活跃块（流式 assistant 文本/思考、运行中工具）的实时预览正文单块上限（2 MiB）：
    // 超过时只保留前缀并置 LiveCapped=true；落定事件（MessageEnd / ToolExecutionEnd）
    // 携带权威完整内容，届时替换正文并清除 LiveCapped、按已落定块规则溢出 spool。
    SubAgentTranscriptActiveBlockCap = 2 << 20
    // SubAgentTranscriptSpoolQuota 是每个 SubAgentJobs 注册表（会话）的 spool 磁盘配额
    // （256 MiB，全部实例文件合计的**当前文件占用**字节：存活记录 + 尚未压缩回收的死记录；
    // 记录移除/文件级压缩时扣减）。超配额的新写入失败，该块诚实置 Omitted。
    // 配额优先级：retired 冻结/快照冻结 > live 溢出（见 §6.2）。
    SubAgentTranscriptSpoolQuota = 256 << 20
    // SubAgentTranscriptSpoolReserve 是为 retired 冻结与分页快照冻结保留的配额（64 MiB）：
    // live 子 agent 溢出最多使用 SubAgentTranscriptSpoolQuota - SubAgentTranscriptSpoolReserve。
    SubAgentTranscriptSpoolReserve = 64 << 20
    // SubAgentTranscriptSlots 是每个注册表同时执行的 Transcript 请求上限（非游标请求；
    // 远程取消不传播时限制被放弃请求的累积）；取槽受 ctx 控制，取不到返回 ctx.Err()。
    SubAgentTranscriptSlots = 2
    // 内存预算：每个 live 子 agent 的驻留完整块正文字节上界，以及所有 live 子 agent 的
    // 合计驻留上界；实际每子 agent 上限 childCap = min(ChildBudget, AggregateBudget/n)，
    // n = 当前已注册 live 子 agent 数（含自己），见 §6.2。
    SubAgentTranscriptChildBudget     = 32 << 20
    SubAgentTranscriptAggregateBudget = 128 << 20
    // SubAgentPinTTL 是查看目标 pin 的有效期；每次携带 Pin+WatchID 且目标校验通过的查询刷新。
    SubAgentPinTTL = 60 * time.Second
    // SubAgentPinMax 是并发（按 WatchID 计）pin 的上限；满时**不驱逐**既有 pin，新查看者
    // 以 Pinned=false 未固定运行（诚实降级，见 §6.4）。
    SubAgentPinMax = 8
    // SubAgentReleasedWatchGrace 是 Release 抑制的年龄上界：PinSeq!=0 的迟到 Pin=true 在
    // PinSeq <= releasedAt.seq 且年龄 < 该窗口时被抑制（抑制分支自身做年龄检查，N7-1）；
    // PinSeq==0 的旧客户端回退另按同目标窗口抑制（R5-8/N5-4/N6-5）。
    SubAgentReleasedWatchGrace = 5 * time.Second
    // SubAgentSpoolReapGrace 是孤儿 spool 目录回收的最小年龄：只有兄弟锁文件
    // jobs-<id>.lock 的 ModTime 早于 now-SubAgentSpoolReapGrace（即 age > 10m）、
    // 且能取得其独占 OS 锁（POSIX flock / Windows LockFileEx）的 jobs-* 目录
    // 才视为可证明已死亡并回收（K10-2 / K11-1）。回收全程持锁（含 Rename 与
    // RemoveAll，K11-2）。防止把正在启动、尚未加锁的新注册表目录误删。
    SubAgentSpoolReapGrace = 10 * time.Minute
    // SubAgentRetiredCap / SubAgentRetiredTTL / SubAgentRetiredBytes 约束 retired 缓存。
    SubAgentRetiredCap   = 4
    SubAgentRetiredTTL   = 60 * time.Second
    SubAgentRetiredBytes = 16 << 20
    // SubAgentSnapshotCap 是**未受 pin 保护**分页快照的硬上限；受 pin 保护的分页快照
    // 每个 WatchID 至多 1 个，因此分页快照表总量 ≤ SubAgentPinMax + SubAgentSnapshotCap。
    SubAgentSnapshotCap = 8
    SubAgentSnapshotTTL = 60 * time.Second
    // SubAgentCursorVersion 是游标编码版本；不匹配的游标视为过期。
    SubAgentCursorVersion = 1
)

// 转录查询/快照的 sentinel（agentcore 是共享叶子；agenthost 以同值别名再导出，
// hostremote/TUI 用 errors.Is 判断，绝不新建同名不同值）。
var (
    ErrNoSuchSubAgent          = errors.New("agentcore: no such sub-agent")
    ErrTranscriptCursorExpired = errors.New("agentcore: transcript cursor expired")
    ErrTranscriptTooLarge      = errors.New("agentcore: transcript fragment exceeds frame limit")
)

// SubAgentBlockVersion 是调用方已知的块版本，仅用于同一块的前缀追加优化。
// 有界：客户端最多发送最后 SubAgentTranscriptKnownMax 块，服务端忽略超出/重复/越界项。
type SubAgentBlockVersion struct {
    Seq       int    `json:"seq"`
    Rev       uint64 `json:"rev"`
    TextLen   int    `json:"textLen,omitempty"`
    ArgsLen   int    `json:"argsLen,omitempty"`
    ResultLen int    `json:"resultLen,omitempty"`
    DiffLen   int    `json:"diffLen,omitempty"`
}

// SubAgentTranscriptQuery 是一次转录查询（不直接上 wire；hostwire 组装 wire 参数）。
type SubAgentTranscriptQuery struct {
    Rev       uint64                 // 调用方已提交的顶层修订号；0 表示从头完整同步
    Instance  uint64                 // 调用方视图所属的 digest 实例号；0 表示未知/首次
    Known     []SubAgentBlockVersion // 已知块版本（有界）；仅用于 append 后缀优化
    Cursor    string                 // 分页游标；非空时只读同一 pinned 快照的下一页（忽略 Rev/Known/Instance/PageBytes）
    PageBytes int                    // 0 使用 SubAgentTranscriptPageBytes；语义见常量注释
    WatchID   string                 // 查看者标识（TUI 检查器会话级、跨目标切换稳定）；Pin/Release 按它归属
    Pin       bool                   // true：为 (WatchID,target) 获取/续期/移动 pin（目标必须存在）
    Release   bool                   // true：释放该 WatchID 的全部 pin 与其拥有的分页快照（绝不动 spool/其它查看者）
    PinSeq    uint64                 // 客户端对该 WatchID 单调递增的请求序号（每次发请求 +1；Release 携带自身序号）；用于顺序判定迟到 Pin（R5-8/N5-4）
}

// SubAgentTranscriptBlock 是一个完整内容块。Rev 是块级修订号（= 最近一次使该块变化的
// digest 顶层 rev）。四个内容字段各有分片元数据：值 + 绝对字节偏移 Start + 是否出现 Present
// + 是否还有后续分片 More。非分页 delta 响应中 Start 恒为 0、fieldMore 恒为 false。
// JSON tag 与 hostapi.WireSubAgentTranscriptBlock 逐字段一致（hostwire 测试断言两结构对同一
// 值的 json.Marshal 字节完全相同）。
type SubAgentTranscriptBlock struct {
    Seq        int    `json:"seq"`
    Rev        uint64 `json:"rev"`
    Kind       string `json:"kind"`
    ToolCallID string `json:"toolCallId,omitempty"`
    ToolName   string `json:"toolName,omitempty"`

    Text        string `json:"text,omitempty"`
    TextStart   int    `json:"textStart,omitempty"`
    TextPresent bool   `json:"textPresent,omitempty"`
    TextMore    bool   `json:"textMore,omitempty"`

    Args        string `json:"args,omitempty"`
    ArgsStart   int    `json:"argsStart,omitempty"`
    ArgsPresent bool   `json:"argsPresent,omitempty"`
    ArgsMore    bool   `json:"argsMore,omitempty"`

    Result        string `json:"result,omitempty"`
    ResultStart   int    `json:"resultStart,omitempty"`
    ResultPresent bool   `json:"resultPresent,omitempty"`
    ResultMore    bool   `json:"resultMore,omitempty"`

    Diff        string `json:"diff,omitempty"`
    DiffStart   int    `json:"diffStart,omitempty"`
    DiffPresent bool   `json:"diffPresent,omitempty"`
    DiffMore    bool   `json:"diffMore,omitempty"`

    ImageMime   string `json:"imageMime,omitempty"`
    ImageBytes  int    `json:"imageBytes,omitempty"`
    Failed      bool   `json:"failed,omitempty"`
    Done        bool   `json:"done,omitempty"`
    ResultDone  bool   `json:"resultDone,omitempty"`
    Interrupted bool   `json:"interrupted,omitempty"`
    Tokens      int    `json:"tokens,omitempty"`
    More        bool   `json:"more,omitempty"`
    // Omitted 仅表示「该块正文因 spool 写入失败/超配额而被诚实丢弃」（绝不由正常截断产生）；
    // OmittedReason 是展示给操作者的原因（短字符串，≤160 rune）。
    Omitted       bool   `json:"omitted,omitempty"`
    OmittedReason string `json:"omittedReason,omitempty"`
    // LiveCapped 表示「该块在最近一次权威落定事件之前，实时预览正文因活跃块预算只保留了
    // 前缀」。只有权威落定事件（MessageEnd / ToolExecutionEnd）会替换为完整内容并清除它；
    // 被 markDone() 中断且曾 capped 的块保留 LiveCapped=true（已结束但没有权威完整内容）。
    LiveCapped bool `json:"liveCapped,omitempty"`
}

// SubAgentTranscriptSnapshot 是一次查询的结果。JSON tag 与 hostapi.WireSubAgentTranscriptResult
// 逐字段一致（hostwire 测试断言两者对同一值的 json.Marshal 字节完全相同）——因此 runtime
// 的页预算按 snapshot 序列化测量即等于 wire 结果大小。
type SubAgentTranscriptSnapshot struct {
    ID          string                    `json:"id"`
    Instance    uint64                    `json:"instance,omitempty"`
    Description string                    `json:"description,omitempty"`
    Activity    string                    `json:"activity,omitempty"`
    Tokens      int                       `json:"tokens"`
    StartedAt   time.Time                 `json:"startedAt"`
    Rev         uint64                    `json:"rev"`
    Done        bool                      `json:"done,omitempty"`
    Unchanged   bool                      `json:"unchanged,omitempty"`
    Resync      bool                      `json:"resync,omitempty"`
    Blocks      []SubAgentTranscriptBlock `json:"blocks"` // 始终是数组，绝不 null
    HasMore     bool                      `json:"hasMore,omitempty"`
    NextCursor  string                    `json:"nextCursor,omitempty"`
    Pinned      bool                      `json:"pinned,omitempty"` // 本次查询是否成功为 WatchID 固定了目标
}
```

约定：

- `Text`/`Args`/`Result`/`Diff` 的完整值就是该块当前完整内容（除 `Omitted=true` 的诚实失败标记）；分片只发生在分页响应里（见 §6.5）；查看器永不截断它们。活跃块在落定前可能 `LiveCapped=true`（只保留前缀，落定后由权威事件替换并清除）；被 `markDone()` 中断且曾 `LiveCapped` 的块保留该标志（不变量见字段注释与 §6.2 `markDone`）。
- 图片块（`SubAgentBlockImage`）不携带 base64；`ImageMime` 与 `ImageBytes` 描述大小。`DecodedBase64Len(data)` 的精确规则：去空白后的长度 `n`；若 `n%4 == 0` 且末尾 `=` 的个数 `pad ≤ 2` 且主体只含标准 base64 字符，则返回 `n/4*3 - pad`；否则回退 `n*3/4`（仅估算，绝不保留解码后的字节，见 §6.6）。
- `Result` 的内容 = `ProjectToolResultText(content)`：按 `ContentList` 顺序遍历，`TextContent` 原样拼接，`ImageContent` 原地插入一行占位 `[image <mime> · <bytes> bytes]`（m-4/M-4）。`Diff` 由 `DetailsDiff(details)` 提取（§6.6）。**完整性定义是执行器之后的投影**：`ToolExecutionEnd` 的 `Result.Content` 已由 `clipToolResultContent`（默认 100,000 字节）裁剪；`ToolExecutionUpdateEvent` 的实时部分结果是**裁剪前**的（可能暂时比最终结果大，落定时以最终投影为准）；活跃块实时预览还受 `LiveCapped` 上限约束（落定后清除）。
- `Interrupted` **只在 `markDone()`** 对 `Kind == tool_call && !ResultDone` 的块置 true；`MessageEnd` 绝不设置它（M-6 修复：正常工具执行期间 `Done=true && !ResultDone && !Interrupted` 仍是运行中）。wire DTO 带 `interrupted`（m-5）。
- `Resync`/`Unchanged`/`HasMore`/`NextCursor` 语义见 §6.5。
- `Rev` 是单调递增的每 digest 顶层修订号；块级 `Rev` 只在块内容/标志变化时更新为该 digest 顶层 rev。**任何可见字段变化**（Description、Activity、Tokens、Done、Omitted、LiveCapped，以及任一块内容/标志）都使顶层 `rev` 递增；写入相同值不递增。`Done` 与最终块状态在 digest 锁内一次性提交（m-5）。
- `Instance` 是 `SubAgentJobs` 为每次 `watchChild` 分配的全局单调实例号（含同 id 复用）：客户端携带 `q.Instance`；不匹配时必须完整重同步，绝不误回 `Unchanged`（n-12）。
- `Known` 上限：`len(Known) > SubAgentTranscriptKnownMax` 时服务端只看最后 16 条并丢弃多余；绝不因为 `Known` 超界而报错。
- `Description`/`Activity` 在进入 transcript 元信息时单行化并截断到 `SubAgentTranscriptMaxMetaRunes`（512 rune）；`ID`/`WatchID`/`Cursor` 的长度上界由 hostmanager 校验（256/64/512 字节）。**游标长度由构造有界**：游标只含快照 id `s-<uint64>`（≤32 字节，绝不含原始 targetID）、块下标与四个字段偏移及 5 位 more 位图；最大合法游标 JSON ≤ 128 字节，`base64.RawURLEncoding` 后 ≤ 172 字节（编码器测试断言最大编码长度 ≤ 512），见 §6.4。
- 响应信封上界（`SubAgentTranscriptFrameReserve=512`）的适用范围：请求 id ≤ 64 字节的客户端（`hostclient` 的 `"c-<uint64>"` ≤ 24 字节）；协议对任意客户端 id 无长度限制，超过 64 字节的 id 不在该保证内。manager 用 64 字节占位 id 构造真实 `hostapi.Response` 做整帧硬检查（§7.4）。

### 6.2 `subAgentDigest` 的全量追踪（`internal/runtime/subagent_digest.go`）

现有 digest 维护 metadata 块（`[]agentcore.SubAgentBlock`）、token 计数与流式区域；新增与 metadata **一一对应** 的全量块、元信息、实例号与顶层修订号：

```go
type digestBlock struct {
    meta  agentcore.SubAgentBlock            // 既有 metadata 视图（Detail/Result 仍按 SubAgentDetailMaxRunes 截断）
    full  agentcore.SubAgentTranscriptBlock  // 完整内容（落定后权威；活跃期可能 LiveCapped 前缀）
    // 前缀追加基准：自 baseRev 起该字段只做前缀扩展时，记录基准修订与基准长度；
    // 若发生非前缀改写（改写/缩短/清空/实时截断），重置为新的 rev/len。
    textBaseRev, textBaseLen     uint64 // (Len 为 int，见下)
    argsBaseRev, argsBaseLen     uint64
    resultBaseRev, resultBaseLen uint64
    diffBaseRev, diffBaseLen     uint64
    spilled *spoolRef // 非 nil：四个内容字段正文在 spool 文件中（base* 仍留在内存）
}

type spoolKey struct {
    instance uint64
    seq      int
    rev      uint64 // 块级修订号 = block.full.Rev（绝不是 digest 顶层 rev；只有块内容变化才产生新 key）
}

// spoolRef 是 spool 中一条块记录（唯一声明；R5-7/N5-9 修复）。四个 *Len 是**逃逸后长度**
// （供 §6.3 第 7 步不读正文即精确记账）；refs 是引用该记录的分页快照数与进行中的冻结（写记录或复用时即 refs++，快照入表/放弃时调整；实例自身在用另计）。
type spoolRef struct {
    off       int64    // 该块记录在 spool 文件中的字节偏移
    size      int      // 记录总字节数（写入时序列化长度）
    key       spoolKey // 去重键 (instance, seq, block.rev)
    textLen   int      // 四字段 JSON 转义后字节数
    argsLen   int
    resultLen int
    diffLen   int
    refs      int // 引用该记录的分页快照数与进行中的冻结（K7-4/K8-1：写记录或复用时即 refs++，快照入表/放弃时调整）；refs==0 且非实例自身仍在用才可回收
}

type subAgentDigest struct {
    mu sync.Mutex
    // ...现有字段（blocks/seq/usage/trailing/pending/active/activeBase/activeLen/toolResults/landed）...
    fblocks  []digestBlock // 与 blocks 下标一一对应
    rev      uint64        // 每 digest 单调修订号
    instance uint64        // 注册表分配的实例号（setInstance）
    bytes    int           // 当前驻留内存的完整块正文字节数（Text+Args+Result+Diff，含活跃块）

    // 元信息（在 digest 锁内单一来源，结束/活动更新原子提交）
    desc      string
    startedAt time.Time
    activity  string
    done      bool

    spool *transcriptSpool // 可空：本子 agent 实例的溢出文件（由 SubAgentJobs 在首次需要时创建）
}
```

> 注：`*BaseLen` 实际类型为 `int`（与长度字段一致）；上表为排版简写，实现以 `int` 为准。

映射规则（在现有 `observe` 路径同点更新，保证 metadata 与完整块 Seq 一致；所有写入都在 `d.mu` 内，写入前比较旧值，**相同值不递增 rev**）：

| 子事件 | metadata 现有行为 | 全量块新增行为（字段级单调合并，m-5） |
|---|---|---|
| `newSubAgentDigest(prior, prompt)` / `appendMessage` | 追加 user/text/thinking/tool_call/image/compaction 块 | 同步写入 `full`：user 全文（`Text`）、assistant text/thinking 全文、tool_call 原始 `Args`（`string(c.Arguments)`）、image MIME/字节、compaction 的 `Summary`（`Text`）。续跑 `prior` 同样进入全量块 |
| `MessageStart/Update`（assistant partial） | 按 content index upsert 块 | 同步 upsert 完整 `Text`/`Args`；**已 `ResultDone` 的块不再接受 partial 对 `Result/Diff/Failed/Done/ResultDone` 的改写**（只更新未落定的 Text/Args 前缀）；前缀扩展时保留对应 `*BaseRev/*BaseLen`，非前缀改写时重置为新 rev 与新长度；`full.Done` 保持既有值；**绝不设置 `Interrupted`** |
| `MessageEnd`（assistant） | 标记块 `Done=true` | 用**权威完整内容**替换 `full.Text`（清除 `LiveCapped`、重置 base 为新 rev/len），`full.Done=true`（tool_call 的 `ResultDone` 仍为 false），`rev++`（变化时）；**不设置 `Interrupted`**（正常 loop 在 assistant End 之后才执行工具，见 M-6 修复）；`endAssistant` 幂等（重复 End 不递增 rev） |
| `ToolExecutionUpdateEvent`（M-6/N-4 新增） | （既有：忽略） | 按 `ToolCallID` 找 call 块；仅当块存在且 `!ResultDone` 时：`Result = ProjectToolResultText(e.PartialResult.Content)`、`Diff = DetailsDiff(e.PartialResult.Details)`（无则清空）、`Failed=false`；**不改** `Done`/`ResultDone`/`Interrupted`；结果前缀扩展时保留/更新 `resultBaseRev/resultBaseLen` 与 `diffBase*`；内容变化时 `rev++`。partial 为裁剪前数据（O-6）；未知 call id 忽略（工具更新必在其 call 块之后）。`ResultDone` 之后的迟到 Update 一律忽略 |
| `ToolExecutionEndEvent` | 结果合并到 call 块，填 `Detail`/`Result`/`Failed` | **权威落定**：`Result = ProjectToolResultText(e.Result.Content)`（空成功结果合法）、`Diff = DetailsDiff(e.Result.Details)`、`Failed=e.IsError`、`Done=true`、`ResultDone=true`、`Interrupted=false`、`LiveCapped=false`；保留 call 的完整 Args；**必须把 `e.Result.Details` 传入 `ToolResultMessage`（当前 digest 漏传，M-4 修复）**。重复 ToolExecutionEnd：仅当结果字段/标志实际变化时更新并 `rev++`；从不重新建块；`ResultDone` 后忽略 partial Update |
| 孤立 `ToolResultMessage`（call 不在链中，来自 `appendMessage` 或 replay） | 追加 `tool_result` 块 | 同一 `appendBlock` 入口追加 `full`：`Kind=tool_result`、`ToolCallID`/`ToolName`、`Result=ProjectToolResultText`、`Diff=DetailsDiff`、`Failed=IsError`、`Done=true`、`ResultDone=true`、`Tokens=cost`；重复同 id 已存在时只更新变化字段（与 call 块规则一致）。**不能只有 metadata 而 full 为空**（Kimi N-6） |
| `CompactionEvent`（`e.ErrorMessage == "" && e.TokensAfter > 0`） | 追加 compaction 元数据块 | 追加 `full`：`Text=e.Summary`（可空），`Done=true`。**与 metadata 共用同一 `compactionAccepted(e)` 判定**（m-1：成功=无错误且 TokensAfter>0，不要求 Summary 非空） |
| `setChildActivity` | 更新 liveChild.Activity | `digest.noteActivity(activity)`：单行化+截断 512 rune，变化时更新 `activity` 并 `rev++`（不改块内容）；`setChildActivity` 也走 digest 的元信息，保证 LiveSnapshot 与 Transcript 同源 |
| `watchChild(id, desc, started, digest)` | 记录 desc/started/activity="Starting" | 调 `digest.setInstance(inst)`、`digest.setIdentity(desc, started)`（desc 单行化+截断 512 rune）与 `digest.noteActivity("Starting")`（在 digest 锁内），使首帧 Transcript 的元信息与 LiveSnapshot 一致 |
| `markDone()`（`unwatchChild` 时） | 无 | 在 digest 锁内 `done=true`，对 `!ResultDone` 的 tool_call 块设 `Interrupted=true`（若有变化），`rev++`；`LiveCapped` **不在此处清除**（只由权威落定事件 `MessageEnd`/`ToolExecutionEnd` 清除；被中断且曾 capped 的块保留 `LiveCapped=true`，UI 如实提示可能不完整）；随后把未溢出的正文冻结进 spool（见下），之后 digest 不再被修改（retired 冻结）。**这是唯一设置 `Interrupted` 的地方** |

- **metadata 与全量块 Seq 严格一一对应**：`appendBlock` 同时追加 `d.blocks` 与 `d.fblocks`（同一 Seq）；streaming upsert 同时更新下标；compaction 走同一 `appendBlock` 入口与同一判定（m-1）。测试表驱动断言两条链的 Seq/Kind 流完全一致。
- 全量块不改变 metadata 快照的字节上限：`SubAgentProgressEvent.Blocks` 仍只有 160 rune 的单行摘要。

**内存预算、活跃块上限与 spool 溢出（M-5 / R3-M6 / n-7 / n-8 修复后的可执行规则）**

- **每子 agent 上限**：`childCap = min(SubAgentTranscriptChildBudget, SubAgentTranscriptAggregateBudget / max(1, n))`，`n` = 注册表当前 live 子 agent 数（含自己），由注册表的原子计数（`SubAgentJobs.liveCount atomic.Int32`）提供，digest 读取它**不获取 `r.mu`**（保持锁序 `r.mu → d.mu`，见锁序）。注册/注销变更 `n` 后，注册表在 `r.mu` 下只**收集** `(digest, childCap)` 列表，**释放 `r.mu` 后**再逐个调 `digest.fit(childCap)`（N4-10：注册表互斥不覆盖 spool 磁盘 I/O；`fit` 内部两阶段写盘见下）。于是所有 live digest 的驻留正文合计 `≤ n × AggregateBudget/n = AggregateBudget`（128 MiB）（并发调整期间可能短暂略超，下一次 fit 收紧）。
- **计数**：`digest.bytes` = 所有未溢出块的 `len(Text)+len(Args)+len(Result)+len(Diff)` 之和（含活跃块）。
- **每次写入后的归一化 `fit()`（确定性、必然终止）**：
  1. 若 `bytes <= childCap`：结束。
  2. 按 Seq 升序选择**已落定**（`Done && (Kind != tool_call || ResultDone)`）且 `!spilled` 的块写入该子 agent 实例的 spool 文件（见下）；成功后释放内存中的四个正文字符串、置 `spilled` 引用并扣减 `bytes`。重复直到 `bytes <= childCap` 或没有可溢出的已落定块。
  3. 若仍 `bytes > childCap`（只剩活跃块或 spool 写入失败）：按 Seq 从高到低处理活跃块（`!settled`），对每块只保留不超过 `min(SubAgentTranscriptActiveBlockCap, remaining)` 字节的前缀（按 rune 边界），设置 `full.LiveCapped=true`、重置该块 `*BaseRev/*BaseLen=0`，扣减 `bytes`，置 `rev++`（可见变化）；被截到 0 的活跃块正文为空且 `LiveCapped=true`。当 `bytes <= childCap` 时停止；全部截空后 `bytes=0 ≤ childCap`，**必然终止**。
  4. 落定事件（`MessageEnd` / `ToolExecutionEnd`）到达时：先以权威完整内容替换该块并清除 `LiveCapped`，再执行 `fit()`；此时该块已落定，若超限会被整块溢出到 spool（保留完整内容）或（spool 失败时）置 `Omitted`。
- **spool 记录与配额**：
  - 实例文件：注册表首次需要 spool 时用 `os.MkdirTemp("$PIGO_HOME/subagent-spool", "jobs-")`（0700）创建本注册表的目录（不依赖 session id，避免 `watchChild` 无 session 参数的问题，O-3），文件名为 `<instance>.jsonl`；`PIGO_HOME` 不可用/目录创建失败时不落盘。
  - 记录格式：每个块一条 JSONL 行 `{seq, rev, text, args, result, diff}`（单行，JSON 转义换行），`spoolRef`（`{off, size, key, textLen, argsLen, resultLen, diffLen, refs}`，见 §6.2 声明）指向该行；`key = (instance, seq, block.full.Rev)` 去重键（R5-7：`rev` 必须是**块级** `full.Rev`，不是 digest 顶层 rev）；四个 `*Len` 是**逃逸后长度**，供 §6.3 第 7 步不读正文即精确记账。写入为追加；同一块内容变化后再次写入产生新记录，旧记录留在文件里计入**当前占用**直到压缩回收。
  - **配额（N-2 / N5-2 修复）= 文件当前占用**：每个注册表维护 `spoolBytes` = 本注册表全部 spool 文件中**当前全部记录（存活记录 + 尚未被压缩回收的死记录）**的字节数（不是累计写入量）。记录从文件移除/压缩重写时才按记录大小**扣减** `spoolBytes`。因此 `spoolBytes` 总是 ≥ 文件实际字节，配额直接约束物理磁盘；回收由下面的压缩规则保证：**压缩重写期间**（旧 `<instance>.jsonl` 与新 `.tmp` 并存）瞬时峰值 ≤ `2 × quota`；**静息**（无压缩进行中）物理磁盘 ≤ `quota`（+ 至多一条正在写入的记录）（N10-OBS-5）。
  - **文件级压缩回收（N5-2 / R5-7 新增；§6.3 第 6 步引用的就是本条）**：每个实例文件 `<instance>.jsonl` 维护 `deadBytes`（被取代/未引用但仍在文件中的记录字节和）。当某实例满足 `deadBytes > liveBytes` 或 `deadBytes > SubAgentTranscriptSpoolQuota/8`（32 MiB，即文件明显膨胀）时，**压缩该实例文件**：只把**存活**记录重写到同目录 `<instance>.jsonl.tmp`。**存活定义（K7-4 修复）**：记录为存活 iff `refs > 0`，**或**该实例的 digest/retired 中仍存在 `(seq, rev) == key` 的块（无论正文在 RAM 还是已 `spilled`），**或**该记录由一次仍在进行中的快照冻结引用（**新写或复用已有记录时都立即 `refs++`** 并持有到快照入表/放弃；放弃时 `refs--` 并标记死记录；K8-1：仅保护新写记录会让复用路径在并发压缩时丢记录），**关闭旧 handle → 原子 `os.Rename` 替换 → 重新打开**（Windows 兼容），重算所有 `spoolRef.off`（按 `spoolIndex` 更新），`deadBytes=0`，`spoolBytes` 按差扣减。**执行归属与锁序（K6-6 / N6-O9 修复）**：在 `r.mu` 下收集待压缩实例，实际重写/rename 在 `r.mu` 外完成后重新加锁校验并更新 `spoolRef.off`/`spoolBytes`。**压缩期间该实例的新追加必须被阻塞**（每实例 `compacting` 标志，追加在 `r.mu` 外等待重写/rename 完成后写入新文件，或暂存后重放到新文件）——**绝不**把追加写进旧文件后被 rename 丢弃。**不变量（N7-3）：`spoolRef.off`/`size`/`refs` 只在 `r.mu` 下读写**；任何要读正文的路径（含 §6.3 第 3 步在 `d.mu` 下拷贝出的 `metaBlocks` 中的 `*spoolRef`、以及 `fit()` 持有的 `digestBlock.spilled`）在真正 I/O 之前**必须重新获取 `r.mu` 快照 `{off,size,key}` 与 `gen := spoolGen`**，绝不在锁外解引用 `spoolRef` 的可变字段（`snapshotBlock.ref` 仅作键与引用计数载体）。**读与压缩互斥/校验**：每实例维护 `spoolGen`（压缩发布新 `off` 时递增）；读路径按上述不变量取快照后，用独立 fd **`os.Open`** 该文件读取（不共享长寿命 handle，避免关闭竞态），解析记录后校验 `(seq, rev) == key`；若校验不符、读失败或 `spoolGen != gen`，重新取 `spoolRef` 重读一次，仍失败则按读失败标 `Omitted`。压缩失败只保留现状（下次重试），不影响读路径。并发测试：强制压缩进行中追加新记录 → 压缩结束后该记录仍可完整读回。测试：持续流式写入一个大结果触发 N 次全量同步 → 文件大小 ≤ 2 × 存活字节（+ 至多一条待触发压缩前的记录，同 §12.1 K7-8）、`spoolBytes` 回到存活字节、所有块仍可完整读回。
  - **配额优先级（N-2 / R5-12 修复）**：三档共用 256 MiB 总配额，保留 `SubAgentTranscriptSpoolReserve = 64 MiB`（新增常量）给高优先级：
    1. **retired 冻结**（`unwatchChild` 把未溢出正文写入 spool）：可用总配额 `quota - used`（可用保留额）；
    2. **分页快照冻结**（`Transcript` 多页）：同 1（**与 retired 冻结共用保留额，先到先得**：R5-12 诚实声明——若多个查看者的快照冻结先用尽了保留额，随后到来的 retired 冻结会诚实 `Omitted`；本规格只保证 **live 溢出不能饿死 retired/快照冻结**，不保证快照冻结不能耗尽 retired 的余量）；
    3. **live 子 agent 溢出**（`fit()`）：仅可用 `quota - SpoolReserve - used`（live 总占用 ≤ 192 MiB）。
    当 live 溢出遇到剩余不足时，**不驱逐**任何记录，直接降级该块（释放正文并按已落定块规则置 `Omitted` 或对活跃块截前缀 `LiveCapped`）；若 `used` 因已落定块溢出失败而回收后仍超 `childCap`，第 3 步截活跃块。因此一个失控的 live 子 agent 最多占 192 MiB，不会让另一个子 agent 的退役/最终拉取冻结失败（测试：child A 耗尽 live 配额 → child B 退役冻结仍成功）。**观看实时子 agent 的磁盘代价**：**多页**全量同步会把首个查看时仍驻留 RAM 的块冻结进会话 spool（单页全量同步不冻结，见上条读取规则与 §6.3 第 6 步），因此查看一个 20 MiB 的 live 子 agent 会占用约一个转录大小的 spool 配额直到该实例退役。
  - **去重与重试幂等（OBS-4 修复）**：同一 `(instance, seq, block.full.Rev)` 的冻结/溢出记录只写一次而复用已有 `spoolRef`（注册表 `spoolIndex map[spoolKey]*spoolRef`（**指针映射**，`r.mu` 外构造、`r.mu` 内查/发布；`digestBlock.spilled` 与快照引用同一指针，`refs` 增减与压缩后 `off` 更新对所有持有者可见；K6-7）），因此 `guardLease` 重试或并发重复冻结不会产生重复副本、不重复扣配额。记录被压缩移除时同步删 `spoolIndex` 项；保留记录的 `off` 通过共享 `*spoolRef` 更新（对所有持有者可见）。
  - **失败语义**：写入因配额不足而失败前，先对所有 `deadBytes > 0` 的实例各压缩一次（回收死记录）并重试写入一次（K6-11）；仍达到配额或 IO 失败时，该块释放正文并置 `Omitted=true`、`OmittedReason="transcript spool quota exceeded"` / `"transcript spool unavailable"`，`rev++`（UI 显示占位——绝不静默截断、绝不无限增长）。磁盘上界：`spoolBytes` 计入文件内全部记录（存活 + 尚未压缩的死记录），每次写入前校验 `spoolBytes + newSize ≤ 可用配额`，故物理磁盘 ≤ `SubAgentTranscriptSpoolQuota`（256 MiB/会话）+ 至多一条正在写入的记录；文件级压缩（上条）在 `deadBytes > liveBytes` 或 `deadBytes > SubAgentTranscriptSpoolQuota/8` 时回收，保证长期运行不因死记录累积超出该界（诚实声明，非「无界」）。
  - 写入锁：正文拷贝在 `d.mu` 内取得，实际文件追加在 `d.mu` 外完成（两阶段：暂存记录 → 释放锁写盘 → 重新加锁校验该块 `rev` 未变则发布 `spilled` 引用并释放正文；若已变化则放弃本次溢出并重试 `fit()`），避免大块写盘阻塞子 agent 事件路径（O-2）。
- **spool 文件生命周期（R3-M2 / MiniMax N-1 修复）**：spool 属于**实例**，不属于任何查看者/watchID。只在以下时机删除：该实例的 retired 过期且无 pin 保护、同 id 复用替换旧实例、注册表 `Shutdown`。**`Release=true` 绝不删除、截断或写入 spool 文件**（只释放该 watchID 的 pin 与其拥有的分页快照）。
- **跨进程归属与孤儿回收（K10-2 / K11-1 / K11-2）**：spool 根 `$PIGO_HOME/subagent-spool`（0700）由 runtime 拥有：按需创建，**永不删除根目录本身**，只删除 `jobs-*` 目录/`jobs-*.lock` 文件。**锁在目录之外（K11-1）**：每个注册表先在根下创建并独占锁定**兄弟文件** `jobs-<id>.lock`（0600，`O_CREATE|O_RDWR` 取得**独占非阻塞 OS 锁**：POSIX `flock(LOCK_EX|LOCK_NB)` / Windows `LockFileEx(LOCKFILE_EXCLUSIVE_LOCK|LOCKFILE_FAIL_IMMEDIATELY)`；实现单独放 `internal/runtime/spool_lock_posix.go` / `spool_lock_windows.go`，`//go:build` 分平台），**然后才** `os.Mkdir(root/jobs-<id>, 0700)`——所以目录**内部不含任何被锁进程打开的文件**，Windows 的 `os.OpenFile` 虽不带 `FILE_SHARE_DELETE`，对本进程拥有的锁句柄之外的文件/目录重命名与删除均不受影响。锁句柄挂在**注册表级** `spoolDirLock`（`SubAgentJobs` 字段；K11-OBS-1），持有到 `Shutdown`/回收；同时把诊断用 owner 记录 `{pid, startedAt}` 一次性写入锁文件（**仅诊断，绝不用于存活判定**——PID 复用不可信；存活唯一证据是 OS 锁仍被持有，进程崩溃/kill 时内核自动释放；写完后不再改写文件，因此其 `ModTime` 保持为创建时刻，可作年龄判定；年龄判定用锁文件 `ModTime`：`now.Sub(modTime) > SubAgentSpoolReapGrace(10m)`）。**回收规则**：每个进程首次创建 spool 时（`NewSubAgentJobs` 之后首个需要 spool 的位置）调用 `reapOrphanSpoolDirs(root, now)`：列出 `root/jobs-*`（跳过本进程自己持有的锁文件名；只处理目录 `jobs-X` 与 `jobs-X.reap-<rand>`，以及其对应的锁文件 `jobs-X.lock`）：设 `base` = 目录名去掉可选 `.reap-<rand>` 后缀（即 `jobs-X`），锁路径 = `root/<base>.lock`；① 锁文件不存在 → **跳过**（无法证明死亡；可能是外部干扰产生的目录；`diag.Diagf`）；② 打开锁文件（不创建）尝试取得独占非阻塞锁；因竞争失败（`EWOULDBLOCK`/`EAGAIN`/`ERROR_LOCK_VIOLATION`/`ERROR_IO_PENDING`）→ 仍有活所有者，跳过；③ 其它锁错误（`ENOLCK`/`EOPNOTSUPP`/权限失败、Windows 打开失败、目录只读）→ **保守跳过**并 `diag.Diagf`（绝不删除无法证明死亡的目录）；④ **取得锁** → 证明所有者已死；**全程持锁**（覆盖重命名与删除，K11-2）检查年龄：锁文件 `ModTime` 年龄 ≤ `SubAgentSpoolReapGrace` → 跳过（可能是正在启动的新注册表或刚建目录）；否则：若为 `jobs-X` 目录先 `os.Rename("jobs-X", "jobs-X.reap-<rand>")`（同目录原子改名；失败则**保持持锁语义**放弃本轮并 `diag.Diagf`，下一轮重试——不把失败当作存活证据），对 `jobs-X.reap-<rand>` 执行 `os.RemoveAll`；删除失败同样留待下一轮（此时锁句柄仍只在进程内，崩溃后由下一 reaper 按同一规则回收该 `.reap-*` 目录）；成功后解锁/关句柄（**锁文件不在被重命名的目录内，且只在解锁关句柄之后才 `os.Remove(lock)`**；删除锁文件失败仅 `diag.Diagf`）；⑤ **孤儿锁文件**：对 `root/jobs-*.lock`，若其 `base` 目录（`jobs-X` 与任何 `jobs-X.reap-*`）都已不存在、`ModTime` 年龄 > grace、且能取得独占锁 → 解锁关句柄后 `os.Remove`（失败留待下次）。**排除范围**：两个 reaper 同时扫同一死目录 → 只有一个在④取得锁，另一个在②跳过；赢家持锁直到 `RemoveAll` 结束，故不存在第二个 reaper 在删除期间再次重命名/删除（K11-2）；**绝不**在锁句柄打开时重命名或删除锁文件自身（Windows 兼容，K11-1）。**关闭超时**（`Shutdown` 返回 `ErrCloseTimeout` 或进程带锁退出 → 内核释放锁）：目录由下一个创建 spool 的进程回收；`Shutdown` 正常路径按「关 spool 文件句柄 → `RemoveAll(spoolDir)` → **仅当目录确实已不存在**才解锁关锁句柄并 `os.Remove(lock)`」顺序清理（K12-1）：`RemoveAll` 失败时**保留 `jobs-<id>.lock`**（解锁关句柄后不删锁文件）、`diag.Diagf` 一次，残留目录由下一创建 spool 的进程按①–④的同一锁协议（持锁 rename→RemoveAll，年龄 > grace）回收；`os.Remove(lock)` 自身失败只在目录已删后发生，由⑤孤儿锁文件规则回收，仅 `diag.Diagf`。**保留上界**：每个活注册表 ≤ `SubAgentTranscriptSpoolQuota`（256 MiB）；孤儿目录在下一次 registry 创建 spool 时确定性回收（可加锁 FS），故静息总占用 ≤（活注册表数 × 256 MiB）+（每个崩溃/关闭超时进程至多一个未回收目录，直至下一创建 spool 的进程回收）；不可加锁的 FS（部分 NFS/FUSE）上回收降级为「不回收」并已声明。测试见 §12.1。
- **读取（N-1 / N4-2 修复：按需 rehydrate，绝不整转录读回）**：`Transcript` 在 digest 锁外按用途读取（先按 §6.2 N7-3 不变量在 `r.mu` 下取 `{off,size,key}`+`spoolGen` 快照再读 spool；读失败视作 `Omitted=true` 并在响应中标注）；读取循环在每个块之间检查 `ctx.Err()`。规则：
  - **Unchanged**：零次记录读取（只用元数据）。
  - **delta**：只读 `block.full.Rev > q.Rev` 的变更块，逐个读、合并进响应、随即释放；未变块不读。
  - **游标续页**：只读与当前页相交的块（每页内存 ≤ 一页载荷 + 一个块记录），构造完释放。
  - **全量同步（`Rev=0`/实例不匹配/`q.Rev>rev`/delta 超预算升级）**：先按元数据长度估算是否**单页可装下**（`sizeMax <= pageBytes`）；**单页可装下时不冻结、不写 spool**，直接从 RAM/已有 `spoolRef` 按页装页返回（不建快照表；R5-13 / K6-3 / N6-2）。多页时才**流式冻结/复用** spool 引用（逐块：已有 `spoolRef` 复用；否则一次只取一块正文、写一条不可变记录、释放该块正文），把冻结快照入表并逐页只读相交块。**峰值驻留 = 一页载荷 + 一个块记录（+ 至多一个正在溢出的 RAM 块）**，从不把整个转录同时读入内存。
  - 因此「每页内存 ≤ 一页载荷 + 一个块记录」对游标续页与全量单页成立；全量同步的额外代价是**流式扫描/冻结一次**（每块读一次 + 写一次，O(总大小) I/O，O(page + 1 record) 常驻），delta 代价 O(变更块读取)；Unchanged 为 O(1)。该精确表述取代任何「所有请求只读相交块」的过度声明（§7.4/§8.2/§13.1 同步更正）。
- **锁序（O-4）**：`SubAgentJobs.mu → digest.mu` 是唯一允许的「注册表 → digest」嵌套顺序（`watchChild`/`unwatchChild`/`setChildActivity` 持 `r.mu` 后进 `d.mu`；`watchChild` 在 `r.mu` 下调用 `digest.setOwner(r)` 绑定注册表，`fit` 在 `d.mu` 下读取 `owner`）；`Transcript` 在持有 `d.mu` 时绝不获取 `r.mu`（需要注册分页快照/读 pin 时先释放 digest 锁）。**`fit()` 每个 digest 自串行**：digest 的 `fitMu` 先于 `d.mu` 获取（顺序 `fitMu → d.mu`，绝不在持有 `d.mu` 时等 `fitMu`），因为子 agent 事件路径的 `fitLiveDigest` 与注册/注销触发的 `fitAllLive` 会在不同 goroutine 上对同一 digest 并发调 `fit()`；`fit()` 读取 `owner`/`instance` 时短暂持有 `d.mu`，再释放 `d.mu` 后取 `owner.mu` 读 `activeBlockCap`。**`r.mu` 快照在释放 `d.mu` 之后、I/O 之前取得**（两阶段写盘的锁外段）；**任何路径都不得在持有 `d.mu` 时取 `r.mu`（含 `fit()` 的写盘阶段）**——`fit()` 的正文拷贝在 `d.mu` 内，取得快照/写盘/发布 `spilled` 都在释放 `d.mu` 后的 `r.mu` 段完成（N8-O3）。每实例 `spoolGen`/`compacting`/`liveBytes`/`deadBytes` 由该实例的 `transcriptSpool` 承载、同样只在 `r.mu` 下访问（`transcriptSpool` 经 `SubAgentJobs.spools map[uint64]*transcriptSpool`（key = 实例 id，`r.mu` 下）查找；`spoolIndex map[spoolKey]*spoolRef` 是记录级去重映射，不是实例 spool 的查找表；N10-OBS-4）。（N8-O3）
- 取消/失败路径：已产生的块保留（完整查看器看到错误前的输出，与主 transcript 一致）；错误结果经 ToolExecutionEndEvent 落在块上。

### 6.3 修订号、增量与分片规则

`SubAgentJobs.Transcript(ctx context.Context, id string, q agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error)`（`ctx` 用于本地取消与 spool 读取中止，n-10；远程取消范围见 §7.4/§8.2）：

0. **取消、Release 短路与并发槽**：
   - 先检查 `ctx.Err()`（返回包装的 `ctx.Err()`）。`r == nil` → `ErrNoSuchSubAgent`。
   - `q.WatchID` 非空且长度 > `SubAgentTranscriptMaxWatchIDBytes` → 视作空（不固定，不报错）。本地直调者因此静默降级为未固定；远程经 hostmanager 时会先被校验为 `INVALID_PARAMS`（终态）——TUI 生成的 watchID 远小于 64B，这不是正常路径（N6-O8）。
   - 若 `q.Release`：**先做乱序判定（N8-O3 / K9-3 / N9-3）**——`r.mu` 下每 watchID 维护 `pinSeqSeen[watchID] = pinSeen{seq, at}`（已应用的最大 `PinSeq` 与其时间）。若 `q.PinSeq != 0 && q.PinSeq < pinSeqSeen[watchID].seq`，说明该 Release 被同一 watchID 更晚的 `Pin(N+1)` 超过（fire-and-forget 通道乱序）→ **忽略**（不释放 pin、不写 `releasedAt`）；否则释放该 `q.WatchID` 的 pin 与其拥有的全部分页快照；**绝不动任何实例 spool 文件**；并记录 `releasedAt[watchID] = releasedMark{seq: q.PinSeq, at: now, targetID: id}`，同时 `pinSeqSeen[watchID] = pinSeen{seq: max(old.seq, q.PinSeq), at: now}`。**顺序判定优先（R5-8 / N5-4 修复）**：`q.PinSeq` 是客户端对该 watchID 单调递增的请求序号（每次发请求 +1，Release 携带其自身序号）；步骤 1 对 `q.Pin=true` 的请求在 `q.PinSeq != 0 && q.PinSeq <= releasedAt[watchID].seq && now.Sub(releasedAt[watchID].at) < releasedWatchGrace` 时**不获取 pin、只以 `Pinned=false` 执行**（迟到请求；**抑制分支自身也做年龄检查**，N7-1：即使 prune 尚未运行，过期条目也绝不再抑制）；`q.PinSeq > releasedAt[watchID].seq` 的**新请求**（例如关闭后 1s 重开预览）**正常获取 pin**，不受 5s 窗口影响。仅对 `q.PinSeq == 0` 的旧客户端回退为「`now - releasedAt.at < releasedWatchGrace(5s)` **且** `id == releasedAt.targetID` 才抑制」（不同目标不抑制，修复 N5-4）。**非 Release 请求的统一判定表（K10-1 / N10-1 / K11-3）**——对**所有 `q.WatchID != ""` 的请求**（`Pin=true`、`Pin=false` 的普通读取、游标续页一律适用；**不依赖 `q.Pin`**），在任何 pin/快照变更之前先按 `pinSeqSeen[watchID].seq`（记为 `seen`）判定它属于哪一类。每次请求判定后返回一个**变更许可**（`mayMovePin` / `mayDeleteSnapshots` / `mayAcquirePin`），第 1 步（按 id 查 live/retired）与第 2 步（游标快照）都调用同一判定表并遵守其许可：

| 类别 | 条件 | pin 变更许可 | 快照删除许可 | `pinSeqSeen` 更新 | 响应 `Pinned` |
|---|---|---|---|---|---|
| 旧客户端 | `q.PinSeq == 0` | 走第 1 步 `releasedAt` 同目标回退；未被抑制则允许获取/刷新/移动 | 移动时可删旧快照 | `seq` 不变，`at = now` | 该 watchID 当前是否持有针对本请求目标的未过期 pin |
| 过期（stale） | `q.PinSeq != 0 && q.PinSeq < seen` | **无**（不获取、不续期、不移动） | **禁止**（不删任何快照） | 不回退，`at` 不变 | 同上（如实反映当前状态，通常 `false`） |
| 重复/幂等 | `q.PinSeq != 0 && q.PinSeq == seen` | 仅当**现有** pin 的 `targetID` 与本请求目标相同 → 仅刷新 `expiresAt`；否则**无**（不创建、不移动） | **禁止**（完全不删除） | `seq` 不变，`at = now` | 同上 |
| 新请求 | `q.PinSeq != 0 && q.PinSeq > seen` | 通过 `releasedAt` 迟到抑制后允许获取/刷新/移动 | 移动时可删旧快照 | `seq = q.PinSeq`，`at = now` | 同上 |

补充：`Pinned` 字段的定义统一为「该 watchID **当前**是否持有针对本请求目标的未过期 pin」（对过期/重复请求不做任何变更，故跨目标重复请求自然得到 `Pinned=false`；不得为响应而移动 pin）。只有真正被许可的变更（新请求或旧客户端，或重复类别的同目标 `expiresAt` 刷新）才更新 `pinSeqSeen`；被拒绝/无变更的请求绝不推进 `seq`。`q.PinSeq == 0` 仅走旧客户端行（第 1 步 `releasedAt` 同目标回退），不适用表内其它行。**`pinSeqSeen` 的清理与上限（N9-3 / K9-3）**：`pinSeqSeen` 与 `releasedAt` 使用同一 watchID 集合；prune 只移除「`pins[watchID]` 不存在 **且** 年龄超过 `releasedWatchGrace`」的条目；硬上限 `2 * SubAgentPinMax = 16` 时只淘汰最旧的**非 pinned** 条目（**永不淘汰当前持有 pin 的 watchID 或本次请求的 watchID**），因此长会话中活跃 watchID 的乱序保护不会因 16 项上限或 5s 年龄而丢失。`releasedAt` **有界**（N6-5）：在每个请求进入时（`Release`/`Pin`/续页，含 `Transcript` 入口）与 prune 时，条目在年龄超过 `releasedWatchGrace`（= `SubAgentReleasedWatchGrace` 5s）后按时间惰性清理（**无论是否被更高序号超越**；超过 5s 才到的更早 `PinSeq` 的 `Pin=true` 会重新获取 pin——pin 是保护提示、TUI 每轮都续，安全且自愈），且映射硬上限 `2 * SubAgentPinMax = 16` 项，插入超限时按 `at` 淘汰最旧项；每次 Release/prune 清理。测试插入 > 16 个 watchID 后断言映射 ≤ 16。若 `q.Release && !q.Pin`：**短路返回**空快照 `SubAgentTranscriptSnapshot{ID: id, Blocks: []SubAgentTranscriptBlock{}}`（`Pinned=false`），不查目标、不读正文、不建快照（n-10 修复）。若 `q.Release && q.Pin`：释放后继续正常路径，但**本次请求自身的 `PinSeq == releasedAt.seq`，因此不会被自己重新 pin**（`Pinned=false`）；需要重新固定须由后续更大 `PinSeq` 的请求发起。
   - **并发槽（N-1 / R3-M5 修复）**：非游标查询（delta/全量同步）在进入步骤 3 前获取 `SubAgentJobs.transcriptSlots`（缓冲 channel，容量 `SubAgentTranscriptSlots=2`）：`select { case slots <- struct{}{}: defer func(){<-slots}(); case <-ctx.Done(): return ctx.Err() }`。游标续页不占槽（每页只读相交块）。因此即使远程取消不传播，同一注册表最多 2 个被放弃的 delta/全量同步在跑；超过的请求在取槽处响应当地 ctx 取消。
1. **目标校验先于 pin 获取（R3-M1 修复）**：
   - 先按 `live → retired` 查找目标；都没有 → 返回 `ErrNoSuchSubAgent`，**不创建、不刷新、不移动任何 pin**（startup 未注册/无效 id 不消耗 pin 槽）。
   - 目标存在后（live 或 retired）：若 `q.WatchID` 非空，**无条件先做总序判定表（§6.3 第 0 步，K10-1 / N10-1 / K11-3；不依赖 `q.Pin`）**：过期或重复/跨目标 → 按表禁止获取/续期/移动 pin 与删除快照（重复且现有 pin 目标相同 → 仅刷新 `expiresAt`；`Pinned` 按当前真实状态计算，不改状态）；只有「新请求」或「旧客户端未被抑制」才继续执行后面的获取/续期/移动逻辑；若 `q.Pin` 且 `q.WatchID` 非空，再做**迟到抑制检查**（§6.3 第 0 步）：`q.PinSeq != 0 && q.PinSeq <= releasedAt[watchID].seq && now.Sub(releasedAt[watchID].at) < releasedWatchGrace` → 不获取/不续期/不移动任何 pin，本次以 `Pinned=false` 继续；`q.PinSeq == 0` 且 `now - releasedAt.at < releasedWatchGrace` 且 `targetID` 相同 → 同上。未被抑制则执行 pin 获取/续期/移动：
     - 该 watchID 已有 pin：若 `targetID` 不同 → **原子移动**：`targetID=new`、`expiresAt=now+TTL`，并删除该 watchID 名下的旧分页快照（释放旧目标）；若相同 → 仅刷新 `expiresAt`。
     - 无 pin 且未过期 pin 数 `< SubAgentPinMax` → 新建。
     - 已达上限 → **不驱逐**任何既有 pin，本次以 `Pinned=false` 继续（拒绝 newcomer，M-3）。
   - 游标路径（`q.Cursor != ""`）不按 `id` 找 live/retired，而是按快照查找（快照记录的 `targetID` 必须等于 `id`）；该快照的 `watchID` 持有针对该 `targetID` 的有效 pin 时刷新该 pin 的 `expiresAt`；**快照 TTL 一律在每次成功续页时刷新**（无论是否受 pin 保护，见第 2 步；R3-M4 / R5-2 / K6-1）。
2. **游标路径（`q.Cursor != ""`）**：解码并校验游标（§6.4）：版本、快照表 key `s` 存在且未过期、`snap.targetID == id`、`q.WatchID == snap.watchID`（跨目标/跨查看者/畸形游标一律视为过期`ErrTranscriptCursorExpired`，且**绝不**在 id 查不到时误报为 `ErrNoSuchSubAgent`——先查快照）；块下标与字段偏移在合法范围、字段偏移落在 UTF-8 rune 边界、`m` 只含已定义位。此路径只读该不可变快照，**忽略 `q.Rev`/`q.Known`/`q.Instance`/`q.PageBytes`**（页预算固定为快照创建时的 `pageBytes`，n-9），不重新计算 `Unchanged`。用快照的 `pageBytes` 从游标位置继续装页（同一算法，见第 6、7 步）；续页 `Resync=false`、`Unchanged=false`，携带快照元信息与 **target id（`ID` 恒为请求的 target id；快照表 key `snapKey = "s-<n>"` 只出现在游标与表内，绝不出现在响应 `ID`）**；`Pinned` 反映该 watchID 当前是否持有针对该目标的 pin。**总序判定（K11-3）**：若 `q.WatchID != ""`，**无条件**按第 0 步判定表处理（不依赖 `q.Pin`）：过期或重复/跨目标 → 不获取/不续期/不移动 pin、不删除任何快照（重复且现有 pin 目标相同 → 仅刷新 `expiresAt`；`Pinned` 如实反映当前针对 `snap.targetID` 的 pin）；续页与快照 TTL 刷新照常。若 `q.Pin` 且 `q.WatchID == snap.watchID` 且判定表许可获取/续期：按第 1 步同一规则（含总序与幂等判定，K10-1 / K11-3）获取/续期/（不）新建针对 `snap.targetID` 的 pin（目标已由内存中的快照确认，无需重新查 live/retired；槽满则 `Pinned=false`）。**快照 TTL（N-10 修复）**：每次成功的续页都刷新 `snap.expiresAt = now + SubAgentSnapshotTTL`（无论是否受 pin 保护；这样未受 pin 保护的慢速分页不会在 60s 后循环过期）；**容量保护仍只由 live pin 授予**——受保护 iff `pins[snap.watchID]` 存在、未过期且 `targetID == snap.targetID`，未受保护快照仍受 `SubAgentSnapshotCap`(8) 容量淘汰（淘汰只发生在表插入时，与 TTL 续期无关）。续页响应若快照已被淘汰 → `ErrTranscriptCursorExpired`。
3. **无游标路径**：取得一份**仅元数据**的一致性状态：`{instance, rev, done, desc, activity, tokens, startedAt, metaBlocks}`，其中每个 `metaBlock` 含该块 `full` 的标志/元数据/四个字段长度/`spoolRef`（逃逸后长度见 `spoolRef` 的四个 `*Len` 字段，§6.2 唯一声明；未溢出时由 RAM 正文算出；**逃逸长度按块缓存**：digest 为每块保存 `escLen{rev uint64; textLen, argsLen, resultLen, diffLen int}`，仅当该块 `full.Rev` 或内容变化时重算，因此 `Unchanged` 与未变块的 delta/装页估算不重扫驻留正文，N10-OBS-7）与**驻留 RAM 时的四个正文字符串**（`spilled` 块的正文为 nil；字符串为**不可变值头别名**，不复制底层字节，N6-O3）。**拷贝元信息与 `metaBlocks`（块为值拷贝，字符串头别名不复制数据；spilled 块不复制正文，只带 `spoolRef` 与长度）**，锁外按 §6.2「读取」规则**按需** rehydrate（读取前须按 §6.2 N7-3 不变量重新获取 `r.mu` 快照 `{off,size,key}`+`spoolGen`，不在锁外解引用 `spoolRef` 可变字段）；调用方无法回写 digest。`q.Rev==rev && instance 匹配` 的 `Unchanged` 零正文读取。
   - **live 分支**：在 digest 锁内拷贝上述元数据；锁外按需读取。
   - **retired 分支（Kimi N-6 / MiniMax N-6 新增，M-3 的最终拉取正走这里）**：`retiredChild` 保存 `{id, instance, rev, metaBlocks []digestBlock（元数据/base/spoolRef/长度）, desc, activity, tokens, startedAt, retiredAt, expiresAt, bytes（逻辑正文大小，用于容量估算）, spoolFile}`；`done` 恒为 true；retired 的正文在退役时冻结到实例 spool（失败则块标 `Omitted`，见 §6.2），内存只留元数据与引用（四个正文字符串清空）。**规则与 live 完全相同**：`q.Rev == retired.rev && q.Instance == retired.instance` → `Unchanged=true`（`Blocks=[]` 非 nil）；`q.Instance != retired.instance` 或 `q.Rev > retired.rev` → 全量同步（Resync，可从 retired 生成 pinned 多页快照）；`0 < q.Rev < retired.rev` → delta（变更块 = `full.Rev > q.Rev`，Known append 规则使用块内 base 元数据）；`q.Rev == 0` → 全量同步。retired 不可变，所以答案确定且可重复；测试覆盖「retire 一个 >1 MiB 转录后用 Pin+游标翻完」。
4. **`Unchanged` 快路径**：仅当 `q.Cursor == "" && q.Rev != 0 && q.Instance == instance && q.Rev == rev` 时返回 `Unchanged=true`、`Resync=false`、`Blocks=[]`（非 nil）、`HasMore=false`，并带当前元信息（`ID` 必须等于请求 `id`）与 `Pinned`。**实例不匹配永不 `Unchanged`**（n-12：同 id 复用安全）。`q.Rev > rev` 或实例不匹配 → 走全量同步（`Resync=true`）。
5. **delta 响应（`q.Cursor == "" && q.Rev != 0 && q.Instance == instance && q.Rev < rev`）**：
   - 变更块集合 = `block.full.Rev > q.Rev`，按 Seq 升序。
   - 对每个变更块，按 `Known`（按 `Seq` 匹配，取最后一条有效项）决定各字段的发送形式：
     - 每个变更块的四个内容字段（Text/Args/Result/Diff）**总是 `Present=true`**（响应是显式的：客户端绝不靠「字段缺失」猜语义），仅在续页中已完整发送过的字段为 `Present=false`（见 §6.5）：
       - **append 后缀**（delta 中唯一允许非零 Start 的情况）：若 `known.Rev >= fieldBaseRev && known.FLen >= fieldBaseLen && known.FLen <= len(value)` 且 `known.FLen` 落在 UTF-8 rune 边界，则 `Start = known.FLen`、`value = value[FLen:]`（后缀可为空）、`Present = true`、对应 fieldMore=false。
       - **完整替换**：其余情况 `Start = 0`、`value = 完整值`（可为空，表示清空）、`Present = true`。
       - `Args`/`Diff` 同样适用 append 规则（各用自己的 base；通常增量小）。
     - 未知块（`Known` 无匹配）：四字段均为完整替换（`Start=0, Present=true`），`More=false`。
     - 若块 rev 变化但内容字段未变（如仅 `ResultDone` 翻转），四字段仍以完整替换发送（`Start=0, Present=true`，值为当前完整内容）。
   - **delta 响应恒为单页且字段永不截断**：`Resync=false`、`HasMore=false`、`NextCursor=""`、四字段 `fieldMore=false`（删除 v2 中「delta 可带 fieldMore」的条款，n-4）、`Pinned` 为当前 pin 状态。**先不读正文预算**：用元数据长度与 `spoolRef` 的四个 `*Len`（逃逸后长度）精确计算每个变更块将发送的后缀/全量长度（append 后缀长度 = `L - known.FLen`，其中 `L` 是**逃逸后**总长度而 `known.FLen` 是**原始**字节偏移，故 `L - known.FLen` ≥ 后缀真实逃逸长度，是**预算上界** `sizeMax`，R5-14；若按稀疏转义列表能低成本精算则用精算值），按第 7 步记账得到候选大小上界 `sizeMax`（元信息模板 + `Blocks` 非 nil + 各块固定开销 + 各字段转义长度，含 `Start`/`Present` 标志）；若 `sizeMax > pageBytes` → **不读任何正文即整体升级为 pinned 全量同步**（见第 6、7 步），返回 `Resync=true` + 第一页 + cursor。否则**只读变更块**（逐个：`spoolRef`→读记录→按规则取后缀/全量），构造精确候选；若实际序列化 > 页预算（理论上不会，仅防记账偏差）→ 同样升级全量同步；否则单页返回。绝不半个字段，绝不截断。
6. **全量同步响应（`q.Rev == 0`、实例不匹配、`q.Rev > rev`、或 delta 超预算升级）**：
   - 分配快照表 key `snapKey = "s-<registry 单调计数器>"`（`s-` + 最多 20 位十进制，≤32 字节；只作为 `snapshots` 表 key 与游标内 `s`，**绝不写入响应 `ID`**；单页响应也可分配但不入表）。所有块按完整字段发送（`Start=0`；不因 Known 做 append）。
   - **流式冻结（N-1 修复；R5-13 修复）**：先以元数据长度估算本页是否单页装得下全部块（`sizeMax <= pageBytes`，无快照表可建）：**若单页可装下，不冻结、不写 spool**，直接从 RAM/已有 `spoolRef` 按第 7 步装页后返回（不建快照表，正文不跨调用存活；R5-13 消除小转录每次全量同步的纯 I/O churn）。否则（多页需入表）对元数据列表逐块流式冻结（每块一次：`spoolRef` 已存在则复用；否则若正文驻留 RAM 则拷贝出该块、锁外追加一条不可变记录（按 `spoolKey=(instance, seq, block.full.Rev)` 去重，已有则复用）、再把 `spoolRef` 写回该 `snapshotBlock` 并释放临时正文；**无论新写还是复用，都立即对该 `spoolRef` 执行 `refs++` 并持有到快照入表/放弃**，K8-1）若 spool 写入失败/超配额 → 该块在快照中置 `Omitted=true` + 原因，`rev` 不变）。**任一步骤常驻内存 ≤ 一个块记录**；产出只含元数据 + `spoolRef` + 逃逸长度的 `[]snapshotBlock`（不持有正文字符串）。若 digest 仍驻留同一内容且已落定，digest 可采纳该 `spoolRef` 并释放内存（减少重复）。
   - **首页装页**：对冻结快照按第 7 步从第 0 块起装页（只读本页相交块）。若单页装下全部块（`HasMore=false, NextCursor=""`）→ 返回，**不入 `snapshots` 表（视作「放弃」：对本次冻结已取得的每个 `spoolRef` 执行 `refs--`，否则被取代后永远 `refs>0`、`deadBytes`/`spoolBytes` 无法压缩回收，N9-5；冻结记录本身仍归属实例，随实例生命周期回收）**。否则入表：
     - 若本次 `Pinned=true`：快照归 `watchID` 所有；**每个 watchID 至多保留 1 个 pinned 快照**——存入前释放该 watchID 名下的旧快照（释放时扣减其**独占**记录占用；`spoolIndex` 去重使仍被其它快照/实例引用的记录保留，引用计数归零才删除与扣减），保证受保护快照数 ≤ `SubAgentPinMax`。
     - 若 `Pinned=false`：快照不受 pin 保护；存入前若未受保护快照数已达 `SubAgentSnapshotCap`（8），按创建时间淘汰最旧的未受保护快照。表总量因此 ≤ `SubAgentPinMax + SubAgentSnapshotCap = 16`（R3-M4 修复）。
   - **快照引用的记录回收**：每条 spool 记录维护 `refs`（引用它的分页快照数与进行中的冻结；归属 live/retired 实例的记录另有实例引用）。快照被删除/淘汰或冻结被放弃（含单页未入表，N9-5）时 `refs--`；`refs==0` 且非实例自身仍在用的记录标记为死记录（计入该实例 `deadBytes`），在下一次文件级压缩（§6.2「文件级压缩回收」）中从文件移除并扣减 `spoolBytes`。
   - 续页（`q.Cursor != ""`）：见第 2 步与第 7 步；`Resync=false`、`Unchanged=false`，携带与首页相同的 `ID/Instance/Description/Activity/Tokens/StartedAt/Rev/Done`；`Blocks` 只含本页实际发送的块/分片：块内已在本快照更早页完整发送过的字段 `Present=false, Start=0`，正在跨页的字段携带 `Start>0` 与 fieldMore；本页完整发完的块 `More=false`，跨页块 `More=true`。对页内每个块，按游标的四字段偏移 `off` 与 spool 记录中该字段长度 `L` 逐字段决定：`off < L` → `Present=true, Start=off`，值取 `field[off:cut]`（本页未发完则该字段 `More=true`）；`off == L` → `Present=false, Start=0, More=false`（该字段已在此前页发完或为空，客户端保留已有值/空值）。最后一页 `HasMore=false, NextCursor=""`，且该页所有块 `More=false`、所有字段 `fieldMore=false`（否则是 bug，见测试）。页面只读取与当前页相交的块记录（每页内存 ≤ 一页载荷 + 一个块记录），构造完页面后释放临时正文。
7. **页预算与精确装页（B-4 / R3-B1 修复核心）**：
   - 预算语义：**本页最终返回的 `SubAgentTranscriptSnapshot` 经 `json.Marshal` 后的字节数 ≤ `pageBytes`**。候选必须与最终 wire 结果**逐字段相同**：`ID/Instance/Description/Activity/Tokens/StartedAt/Rev/Done/Unchanged=false/Resync/HasMore/Pinned/Blocks`（非 nil），并**包含该页实际将附带的 `NextCursor`（或末页的空串）与该页的 `Resync`/`HasMore`/`Pinned` 取值**。`agentcore.SubAgentTranscriptSnapshot` 与 `hostapi.WireSubAgentTranscriptResult` 的字段顺序与 JSON tag 逐字段一致（hostwire 测试断言两者对同一值的序列化字节相同），因此 runtime 测量与 wire 结果**逐字节一致**。
   - 默认 `pageBytes = SubAgentTranscriptPageBytes`（1 MiB）；`q.PageBytes <= 0` 用默认；hostmanager 把 `pageBytes` clamp 到 `[min(MinSubAgentTranscriptPageBytes, cap), cap]`，其中 `cap = min(Limits.MaxHistoryPageBytes, Limits.MaxFrameBytes - SubAgentTranscriptFrameReserve)`；`MaxFrameBytes - Reserve <= 0` 时 manager 在调用前直接返回 `ErrTranscriptTooLarge`（`ERR_PAYLOAD_TOO_LARGE`，terminal）。
   - **精确且非 O(page²) 的装页算法**：
     1. 把快照内容展开为有序「内容单位」序列：按 Seq 升序，每块的字段顺序固定 `Text → Args → Result → Diff`；每个单位是一个字段（或该字段的一段 rune 前缀）。空字段若在本页需要显式发送（`Present=true`）也视为一个单位（值 `""`）。
     2. **精确字节记账（与 Go `encoding/json`（`escapeHTML=true`）逐字节一致；N-3 / N4-1 / N4-8 修复）**：一个 `SubAgentTranscriptSnapshot` 的 JSON 字节数精确分解为：固定元信息模板（`ID/Instance/Description/Activity/Tokens/StartedAt/Rev/Done/Unchanged/Resync/HasMore/NextCursor/Pinned/Blocks` 的键名、标点与各自 `omitempty` 是否出现；`StartedAt` 令牌按该实际 `time.Time` 一次 `json.Marshal` 得到并缓存其字节长）+ 每块固定开销（`seq/rev/kind/toolCallId/toolName` 与全部非省略标志字段的固定键/标点，按该块标志值一次算定）+ 每字段固定开销（字段键名、`start/present/more` 子字段按 `omitempty` 是否出现）+ 每个字符串值的 **JSON 转义后字节数**。**转义规则完整镜像 `encoding/json`（escapeHTML=true）**：`"`→`\"`（2 字节）、`\`→`\\`（2 字节）、`\n`(0x0A)→ 反斜杠 + 字母 `n` 共 2 字节（即 JSON 文本 `\\n`，相对原值额外 +1 字节）、`\r`(0x0D)→ 反斜杠 + `r` 共 2 字节（额外 +1 字节）、`\t`(0x09)→ 反斜杠 + `t` 共 2 字节（额外 +1 字节）、其余 C0 控制字符（0x00–0x1F）→ 6 字节 `\u00XX`（小写十六进制，额外 +5 字节）、`<`→`\u003c`、`>`→`\u003e`、`&`→`\u0026`（各 6 字节，额外 +5）、U+2028→`\u2028`、U+2029→`\u2029`（各 6 字节）；**非法 UTF-8 字节**逐个 → `\ufffd`（6 字节）；其余合法 UTF-8 rune 按原字节数。实现为一个**字节感知**的 `jsonEscapeAt(s string, i int) (outBytes, consumed int)`（无 error 结果：`utf8.DecodeRuneInString` 不失败）（R5-6 / N5-6 修复：`r, sz := utf8.DecodeRuneInString(s[i:])`；`r == utf8.RuneError && sz == 1` ⇒ 输出 6、推进 1；否则按 rune 规则；`consumed=sz`），并对其与 `encoding/json` 做**字符串级**表驱动差分（`len(json.Marshal(s)) == 记账长度`，覆盖 `<`、`>`、`&`、U+2028、U+2029、孤立非法字节与合法 U+FFFD `EF BF BD` 两种情形——它们同解码为 `RuneError` 但字节数不同，只有字节感知函数能区分），保证两侧永远一致。**稀疏转义列表（N4-8）**：对字段内容只扫描一次，记录会**扩张**的字节偏移与额外字节数（例如 `<` 额外 5、`\n` 额外 1、控制字符额外 5、非法字节额外 5），存入 `[]escSpan{at, extra}`（O(#escaped) 内存）；`jsonStringLen(prefixByteOff)` = `prefixByteOff + Σ_{at < off} extra`，用二分在 O(log #escaped) 查得（`off` 必须落在 rune 边界；非法字节按单字节 span 处理）。`NextCursor` 用其**确切值**计算（游标编码不依赖页内容，计算结束位置即可得到确切游标字符串并 `jsonStringLen`）。`Blocks` 数组的逗号/方括号、`NextCursor`/`HasMore`/`Resync`/`Pinned` 的 `omitempty` 变化、**以及本页最后一块的 `More`/`fieldMore` 位与 `HasMore` 的联动变化**均由构造候选的字段集合直接计入。**该记账被测试断言与 `json.Marshal` 逐字节相等**（差分测试：测得的记账长度 == `len(json.Marshal(candidate))`，表驱动覆盖普通 ASCII、CJK、emoji、引号/反斜杠/换行/制表符/其它 C0 控制字符、`<`/`>`/`&`、U+2028/U+2029、孤立非法字节、纳秒精度 `time.Time`、多块/空块/全标志值）。
     3. 装页：维护当前页结束位置 `(blockIdx, textOff, argsOff, resultOff, diffOff, moreMask)` 与精确累计字节 `size`；从单位序列依次加入，每加入一个单位用第 2 步的 O(1) 记账更新 `size` 与尾块标志增量（整段前缀一次算定；超过 `pageBytes` 时在**该单位内按 UTF-8 rune 边界二分**找最长可装前缀，用 `jsonStringLen` 稀疏表 O(log n) 得出，至少 1 rune；若 0 rune 都装不下：本页已有内容 → 结束本页并让游标指向该单位起点；本页为空 → **`ErrTranscriptTooLarge`**）。
     3b. **零单位/元信息空页（N-4 修复）**：若候选没有任何可发送单位（0 块或全部字段空且无需显式发送），或首页第一个单位连 1 rune 都装不下，且**元信息模板自身（含 `ID/Desc/Activity/StartedAt/Rev/…` 与 `Blocks:[]`）已经 > pageBytes**（或加上第一个单位的 1 rune 仍 > pageBytes）→ 无条件返回 `ErrTranscriptTooLarge`（不 panic、不违反第 4 步后置断言）。测试覆盖：0 块转录在小 pageBytes 下返回单页空 `Blocks:[]`；元信息本身超页返回 `ErrTranscriptTooLarge`。
     4. **一次性最终校验**：页末尾构造最终 `candidate`（`NextCursor` 取该页确切下一个位置或 `""`；`HasMore`、`Resync`、`Pinned` 按本页实际值；`Blocks` 非 nil），`json.Marshal` 一次并**断言** `len(raw) <= pageBytes`（算法后置条件；失败即 bug，测试捕获）。由于第 2 步记账与 marshal 等价，正常路径一次通过；此 marshal 就是最终返回载荷（直接复用 `raw`，不再序列化第二遍）。
     5. 游标前进性：服务端发出的 `NextCursor` 所指位置必须严格晚于本页起点（至少 1 rune 或进入下一单位）；若空页 1 rune 都装不下则是 `ErrTranscriptTooLarge`（不发出不前进的游标）。
     6. 复杂度：每页 O(单位数 + 字段字节数)（记账为线性扫描，二分 O(log n)，实际 `json.Marshal` 仅 1 次）；整转录分页 O(总字节数)，**不再有 O(page²)**（n-2 修复）。
   - **单块大于页预算时跨页**：首个分片填满本页（若本页为空则尽量装；若已有前块则本页结束，该块从下一页开始），`More=true`、字段 `fieldMore=true`；后续页同法继续，直到该块发完。
   - **游标长度上界（n-1 修复）**：`NextCursor` 只含 `v/s/b/t/a/r/d/m`（§6.4），最大合法编码 ≤ 512 字节（实测最大 JSON ≤ 128B，RawURLEncoding ≤ 172B）；装页时用确切游标字节测量，不会因游标超预算。encoder 单测断言最大值。
   - **信封上界（R3-B1 的诚实契约）**：manager 设 `pageBytes ≤ frameLimit - SubAgentTranscriptFrameReserve(512)`；该预留覆盖请求 id ≤ 64 字节的客户端（`hostclient` 的 `c-<n>` ≤ 24B）的 JSON-RPC 包装 + 换行（`{"jsonrpc":"2.0","id":<≤64B>,"result":…}\n`，实测固定开销 < 110 字节，余量 > 400 字节）。协议不限制任意客户端的 id 长度；**本保证明确限定于 ≤64 字节 id 的客户端**（超长自定义 id 的客户端不在保证内，需自行减小 pageBytes 或改造传输）。manager 仍保留整帧硬检查作为防御（第 8 步，用 64 字节占位 id 构造真实 `hostapi.Response`）；正常路径（hostclient）由构造保证不触发。测试必须包含「加入游标字节后恰好超限」的边界页，以及以 `hostclient` 最大 id 与 64 字节占位 id 构造的真实 `hostapi.Response` 帧 ≤ `MaxFrameBytes`。
   - 页内按 Seq 升序；块内字段顺序固定 `Text → Args → Result → Diff`。
8. **快照纯度**：返回的 slice 为新分配；块为值类型；字符串不可变。调用方无法改到 digest 或 pinned 快照内部状态。pinned 快照内部只存 `[]snapshotBlock`（元数据/base/`spoolRef`/`Omitted` 标志），**不持有正文字符串**；续页从实例 spool 读取不可变记录；快照本身永不修改，仅其 `expiresAt` 在**每次成功续页时刷新**（无论是否受 pin 保护；R5-2 统一措辞）。测试断言快照结构不保留正文（内存探针/字节计数）。

### 6.4 页面快照表（snapshots）、结束保留（retired）与按 WatchID 归属的 pin

**`SubAgentJobs` 新增字段**（均在 `r.mu` 下；`now func() time.Time` 为测试 seam，默认 `time.Now`；`instanceSeq`、`snapSeq` 单调计数器；`spoolDir string`、`spoolBytes int`（**文件内全部记录字节数**：存活 + 未压缩死记录；移除/压缩即扣减）、`spoolIndex map[spoolKey]*spoolRef`（`(instance, seq, block.full.Rev)`→共享的 `*spoolRef`；`digestBlock.spilled` 与各 `snapshotBlock.ref` 持有同一指针，`refs`/`off` 变更对所有持有者可见；K6-7）、`spoolDirLock *spoolDirLock`（注册表级：spool 目录与**兄弟锁文件** `jobs-<id>.lock` 的句柄、锁文件路径、owner 诊断记录；**不在** `transcriptSpool` 内，K11-1 / K11-OBS-1）、`spools map[uint64]*transcriptSpool`（key = 实例 id；`transcriptSpool` 承载每实例的 `spoolGen uint64`（压缩发布新 `off` 时递增）、`compacting bool`（压缩期间阻塞该实例新追加）、`liveBytes int`（触发 `deadBytes > liveBytes` 用，K7-5）、`deadBytes int` 及 `<instance>.jsonl` 文件句柄，均在 `r.mu` 下访问——**每实例 spool 状态的唯一归属地**；N10-OBS-4）、`transcriptSlots chan struct{}`（容量 `SubAgentTranscriptSlots`）、`releasedAt map[string]releasedMark`（`{seq uint64; at time.Time; targetID string}`，Release 后迟到抑制，OBS-3 / R5-8 / N5-4；年龄 > 5s 清理且硬上限 16 项，N6-5）、`pinSeqSeen map[string]pinSeen`（每 watchID 已应用的最大 PinSeq 与时间，抵御 fire-and-forget Release(N) 超过 Pin(N+1) 的乱序，N8-O3/N9-3；**同时作为所有非 Release 请求的总序闸门**——`PinSeq` 低于已见值的过期 Pin/续页不做任何 pin/快照变更，K10-1 / N10-1；prune/cap 永不淘汰持有 pin 的 watchID）由 `setSpoolDir`/spool 调用与 `watchChild` 维护）：

```go
type pinRecord struct {
    watchID   string
    targetID  string
    expiresAt time.Time
}

// releasedMark 记录一次 Release 的序号与时间，用于抑制更早 PinSeq 的迟到 Pin=true。
type releasedMark struct {
    seq      uint64 // 该 Release 请求的 PinSeq（客户端单调递增）
    at       time.Time
    targetID string // Release 时的目标（仅 PinSeq==0 的旧客户端回退判定用）
}

// pinSeen 记录某 watchID 已应用的最大 PinSeq 及其时间（N8-O3；清理需时间戳，N9-3）。
type pinSeen struct {
    seq uint64
    at  time.Time
}

// snapshotBlock 是快照内块的不可变元数据（不含正文字符串；四个字段的完整正文由该块
// 在实例 spool 中的同一条记录承载）。
type snapshotBlock struct {
    meta  agentcore.SubAgentBlock
    ref   *spoolRef // 指向实例 spool 中该块的记录 {seq, rev, text, args, result, diff}；nil 表示正文全空
    flags agentcore.SubAgentTranscriptBlock // 只取 Kind/ToolCallID/ToolName/Image*/Failed/Done/
                                            // ResultDone/Interrupted/Tokens/Omitted/OmittedReason/LiveCapped；
                                            // 四个正文字段为空，Present=false
                                            // （四个字段长度在 ref.textLen/argsLen/resultLen/diffLen，R5-7）
}

type pinnedSnapshot struct {
    snapKey   string // "s-<n>"，≤32 字节；snapshots 表的 key，也只出现在游标内，绝不写入响应 ID
    watchID   string
    targetID  string
    instance  uint64
    rev       uint64
    done      bool
    desc      string
    activity  string
    tokens    int
    startedAt time.Time
    blocks    []snapshotBlock
    bytes     int // 逻辑正文大小估算（用于统计/无 pin 上限参考；不驻留内存）
    pageBytes int
    createdAt time.Time
    expiresAt time.Time
}

type retiredChild struct {
    id        string
    instance  uint64
    rev       uint64
    blocks    []digestBlock // 元数据/base/spoolRef；退役时正文冻结入 spool
    desc      string
    activity  string
    tokens    int
    startedAt time.Time
    bytes     int // 逻辑正文大小（容量估算）
    spoolFile string // 该实例的 spool 文件路径（非空则退役过期/清理时删除）
    retiredAt time.Time
    expiresAt time.Time
}
```

- **pin（按 WatchID 归属，永不驱逐既有 pin；仅在目标校验通过后获取）**：`pins map[string]pinRecord`（key = watchID）。`Transcript` 先做目标校验（§6.3 第 1 步），只有目标存在（live/retired）才：若 `watchID` 已有 pin → 同目标刷新 `expiresAt`；不同目标 → **原子移动**（更新 `targetID` 与 `expiresAt`，并删除该 watchID 名下的旧分页快照，旧目标的保护随之转移）；否则若未过期 pin 数 `< SubAgentPinMax` → 新建；否则**不驱逐**，本次 `Pinned=false`。`Release=true` 只删除该 watchID 的 pin 与它拥有的分页快照；**绝不动实例 spool**。惰性 prune 只删除**已过期**的 pin。**总序判定先于一切 pin/快照变更**：`q.PinSeq != 0 && q.PinSeq < pinSeqSeen[watchID].seq` 的请求不得获取/续期/移动 pin 或删除快照，也不得回退 `pinSeqSeen`（K10-1 / N10-1；§6.3 第 0 步）。
- **snapshots（分页快照）**：`map[snapKey]*pinnedSnapshot` + `snapOrder`（key 即 `snapKey` = `"s-<n>"`；响应 `ID` 永远是 target id，`snapKey` 绝不出现在响应里，N-11）。**保护规则（R3-M4 修复，唯一来源是 live pin）**：快照受**容量保护** iff `snap.watchID != ""` 且 `pins[snap.watchID]` 存在、未过期且 `targetID == snap.targetID`；**不存在任何「最近刷新过就保护」的旁路**。每个 watchID 至多 1 个 pinned 快照（新全量同步/移动 pin 时释放旧快照）。未受保护快照在任何插入导致其数量 > `SubAgentSnapshotCap`(8) 时按创建时间淘汰最旧的未受保护项。因此表项数硬上界为 `SubAgentPinMax + SubAgentSnapshotCap = 16`；受保护项绝不因容量淘汰（M-3 修复）。**TTL（N-10 修复）**：每次成功的续页（无论是否受 pin 保护）都刷新 `snap.expiresAt = now + SubAgentSnapshotTTL`（未受保护快照仍可被 8 槽容量淘汰）；未续页的快照在 TTL 后过期。游标失效（快照过期/被释放/目标不符/实例不符/快照被淘汰）→ `ErrTranscriptCursorExpired`（wire NOT_FOUND + reason `transcript_cursor_expired`）；客户端对该错误调用 `bumpResync(..., count=false)`（不计入终态阈值），丢弃 pending 并从 `Rev=0` 重新同步（§8.3）。
- **retired**：`unwatchChild(id)`（在 `SubAgentEndEvent` 发出之前执行；`defer` 为 LIFO，已核实 `internal/runtime/subagent.go` 中 `unwatchChild` 晚于 End defer 注册）把 `liveChild` 的 digest 状态 `markDone()` 后转为 `retiredChild`（`Done=true`、保留 `instance`/`rev`/blocks/base/spoolFile），移入 `retired` 表；`live` 项删除。退役时把剩余未溢出的正文冻结到该实例 spool（失败则标 `Omitted`，见 §6.2），使 retired 内存只留元数据。**退役时一并保留其 spool 文件**直到 retired 过期/同 id 复用/Shutdown——`Release` 绝不删除。冻结后 `retiredChild.blocks` 中 `digestBlock.full` 的四个正文字符串被清空、`spilled` 指向 spool 记录（写盘失败则该块标 `Omitted` 并清空正文），因此 retired 表内存只含元数据与引用。
  - 容量：最多 `SubAgentRetiredCap=4` 项（未被任何 pin 指向的），`TTL=60s`，合计内容预算 `16 MiB`（按 `bytes` 逻辑正文大小估算；超出淘汰最旧未保护项）。**被任一 pin 指向 targetID 的 retired 项不淘汰**，直到相关 pin 全部过期/释放。单项超预算时若未保护仍单独保留到 TTL/被覆盖。
  - 惰性清理：每次 `watchChild` / `unwatchChild` / `Transcript` / `Shutdown` 时 prune 过期/超限项；`watchChild` 复用同 id 时分配新 `instance`，删除旧 retired、该 id 的旧分页快照（旧游标返回 `ErrTranscriptCursorExpired`）、以及旧实例的 spool 文件；**保留指向该 id 的 pins**（OBS-7：watchID 是会话级，pin 会随下一次查询刷新；临时视图不会闪现「未固定」）；旧客户端携带旧 `instance`/cursor 会得到 `Resync` 或 `ErrTranscriptCursorExpired`（n-12）。
  - 当某 retired 项因过期/容量/同 id 复用被清理时：删除其 spool 文件，并同时删除所有仍指向该 `targetID` 的**未受保护**分页快照（受保护快照因 pin 保护 retired 而不存在此情形）；这些游标此后返回 `ErrTranscriptCursorExpired`。
  - `Shutdown` 清空 `retired`、`pins`、`snapshots`，关闭全部 spool 文件句柄，删除本注册表的整个 spool 目录（`spoolDir`），然后释放兄弟锁文件 `jobs-<id>.lock` 的锁并关闭句柄；**仅当 `spoolDir` 确实已不存在才 `os.Remove` 该锁文件**（K12-1）；`RemoveAll` 失败时**不删锁文件**并 `diag.Diagf` 一次（锁已释放，下一创建 spool 的进程按 reaper ①–④回收残留目录）；`os.Remove(lock)` 自身失败仅 `diag.Diagf`（目录已删，走⑤孤儿锁文件规则）；`Shutdown` 超时（`ErrCloseTimeout`）不阻塞退出（K10-2 / K11-1）。
  - retired 只在 `live` 无该 id 时被 `Transcript` 命中；不在状态抽屉/`LiveSnapshot` 中显示。
- **游标（不透明、由构造有界，n-1 修复）**：`base64.RawURLEncoding` 编码的紧凑 JSON：
  `{v:1, s:<snapKey>, b:<blockIdx>, t:<textOff>, a:<argsOff>, r:<resultOff>, d:<diffOff>, m:<moreMask>}`。
  - 不含原始 targetID/instance/watchID；`s` 是快照表 key `snapKey`（`s-<uint64>` ≤32 字节），由 `snapshots[s]` 查得 `targetID`、`instance`、`watchID`、`pageBytes`、`blocks`。**响应快照的 `ID` 字段始终等于 target id**（不是 `s`）。
  - `m` 位图：bit0=`TextMore`、bit1=`ArgsMore`、bit2=`ResultMore`、bit3=`DiffMore`、bit4=块 `More`；其余位必须为 0。
  - 编码器测试断言最大合法取值（`b/t/a/r/d` = `math.MaxInt32`、`m=31`、`s=s-18446744073709551615`）的 base64 长度 ≤ `SubAgentTranscriptMaxCursorBytes(512)`（实际约 160 字节）。
  - 校验：`v == SubAgentCursorVersion`；`snapshots[s]` 存在且未过期（续页刷新 TTL，见上）；`snap.targetID == 请求 id`；`q.WatchID == snap.watchID`；`b` 在 `[0,len(blocks)]`；各偏移 `∈ [0, len(field)]` 且落在 UTF-8 rune 边界；`m` 只含已定义位；`b==len(blocks)` 时各偏移为 0 且 `m=0`。任一失败 → `ErrTranscriptCursorExpired`，绝不返回另一目标的数据（Kimi N-5）。
  - **不校验「严格前进」（n-9 修复）**：游标指向不可变快照的任意合法位置，重试同一游标（网络重发）是幂等的，故服务端不做历史位置比较；「无进展循环」由上界构造保证——服务端发出的每个 `NextCursor` 都严格晚于本页起点（§6.3 第 7 步），且客户端拒绝 `HasMore=true` 时 `NextCursor` 为空或与当前 `pending.expectedCur` 相同的响应（协议违例 → 重同步，§8.3）。
- **结束状态与 pin 的关系**：**watchID 是检查器会话级标识**（首次进入预览/全屏时生成一次；`resetSubagentInspector`/`swapToSession` 才换新），跨目标切换、Tab/↑↓、预览↔全屏保持不变。全屏目标结束触发最终拉取时携带 `Pin=true, WatchID=<检查器 watchID>`；该 pin 保证 retired 项在最终拉取与随后的查看期间不被淘汰（除非 pin 满导致未固定，此时客户端在 header 标注「未能固定最终内容」）。客户端在全屏打开期间每次轮询/翻页都携带 `Pin=true, WatchID`；**关闭/退出检查器或会话切换时**（Esc 到存活目标的预览不释放；退出全屏至无预览、关闭预览、retire 自动关闭经 `closeInspector` 释放一次；`swapToSession` 在重置前释放一次；`resetSubagentInspector`/host close/`ErrClosed` 不释放，见 §8.2 Release 调用点）发送一次 `Release=true, WatchID, PinSeq`（**调用点与 seq 规则唯一定义见 §8.2「Release 调用点」**，N7-6；fire-and-forget，只释放该 watchID 的 pin 与快照，不删 spool；失败也不重试，TTL 60s 自然回收）。

### 6.5 合并语义（客户端 `subagentTranscriptView`，详见 §8.3）

- 客户端维护 `pending`（原 `staging`）：当响应 `HasMore=true` 且 `Resync=true`（首页）时创建 `pending{fromFinal, targetID, instance, rev, meta, done, blocks, expectedCur: snap.NextCursor, pages}`；后续 `HasMore=true` 的页必须由 `transcriptPage` 请求以**相同的 expectedCursor** 发出并被服务端接受；**只有 `HasMore=false` 的最后一页才提交**：替换 view 的 `blocks/instance/rev/meta/done`，并 `pending=nil`。delta（`Resync=false`）恒为单页且无 `More`，直接作为一次单页提交应用到已有 view（不经过 pending）。
- 页/响应身份匹配（M-1 / Kimi N-1 / R3-m1）：
  - **目标身份**：任何响应都必须满足 `snap.ID == req.targetID`；否则视为协议违例（不安装、不改状态，按 `bumpResync` 重同步；连续 3 次终止，§8.3）。
  - `pending != nil` 时：
    - 普通 `transcriptPoll` 不被调度，若因竞态到达一律丢弃（不提交，不触碰 pending）；
    - `transcriptFinal` 只有在 `finalPending=true` 且实现已按 §8.4 丢弃旧 pending 后才被调度；它自己若返回多页，则建立 `pending{fromFinal:true}` 并由 `transcriptPage` 续页；
    - `transcriptPage` 响应必须匹配 `pending.expectedCur`；不匹配（迟到旧页/游标不同）丢弃；
    - 续页还必须匹配 pending 的身份：`snap.ID == pending.targetID`、`snap.Instance == pending.instance`、`snap.Rev == pending.rev`、`snap.Done == pending.done`、`Description/Activity/Tokens/StartedAt` 与 `pending.meta` 相同；不匹配 → 协议违例 → `bumpResync(view, reason, true)`；
    - `Unchanged=true` 绝不会伴随 `HasMore=true`；**若在 `pending != nil` 时收到 → 先于一切合并逻辑直接丢弃返回 `mergeOK`**，保持 pending 与等待游标不变（n-4 修复，与 §8.3 第 1 步一致）。
  - 续页 `HasMore=true` 时 `snap.NextCursor` 必须非空且**严格晚于** `pending.expectedCur` 所指位置（`snap.NextCursor != pending.expectedCur`；服务端按 §6.3 第 7 步保证；客户端只做等价字符串比较即可捕获不前进的违例，因为同一位置编码相同）→ 违反视为协议违例 → `bumpResync(view, reason, true)`。
- 字段合并（提交时对每个 block 按 Seq）：
  - 位置由 `Start` 决定：`Start==0` 且 `Present=true` → 替换为该字段值（用 `More/fieldMore` 记录是否还有后续）；`Start==0` 且 `Present=false` → 保留旧值（未知块无旧值 → 空）；`Start == len(existing)` → 追加（并校验 `known` 语义由服务端保证）；`Start` 其他值（中间插入/乱序/非 rune 边界）→ **合并失败**。
  - 未知 Seq 且 `Start>0` → 合并失败。
  - **合并函数返回枚举 `mergeOutcome`**：`mergeOK` / `mergeResync` / `mergeTerminal`，且**所有重同步计数/清理只经唯一入口 `bumpResync(view, reason, count bool)`**（R3-m2 修复）：清空 view（`discardPending(view)`；`view.store.Close()` 删除临时文件；`store=nil`、`bySeq=nil`、`order=nil`、`rows=rowIndex{}`、`chunks=nil`、`cache=nil`、`indexing=nil`、`instance=0, rev=0, ready=false`、`pending=nil`；若当前目标则 `window.clear()`）；若 `count` 则 `view.resyncs++`，`if count && view.resyncs >= 3 { return mergeTerminal }`；否则 `return mergeResync`。任何**协议违例**（目标/实例/元信息不符、不前进游标、非法 Start、未知块 Start>0、非 UTF-8、末页残留 `More/fieldMore`）都**调用一次 `bumpResync(view, reason, true)` 并立即返回该结果**，不再执行后续元信息/rev/ready 更新；`ErrTranscriptCursorExpired`（快照过期/被淘汰/游标畸形）调用 `bumpResync(view, "cursor expired", false)`（**不计入终态阈值**，N-10：未受 pin 保护的慢速分页或容量淘汰不会变成假 `transcript desync`）。成功提交/成功 delta/successful page 时 `view.resyncs = 0`。调用方收到 `mergeTerminal` 时立即 `settleTerminal("transcript desync")` 并置粘性终态（`terminalErr` 直到显式目标/会话重置），此后不再发起请求（Kimi N-3 / R3-m2 修复；阈值统一为 `>= 3`）。
  - `fieldMore`/`block.More`：续页中间态标记；只有当完整的最后一页仍残留任何 `More/fieldMore=true`（协议违例）时，客户端视为合并失败 → 重同步（n-4 防御）。
  - 标志/元信息：`Failed`、`Done`、`ResultDone`、`Interrupted`、`ImageMime`、`ImageBytes`、`Tokens`、`Omitted`、`OmittedReason`、`LiveCapped` 直接采纳服务端权威块值；`Rev`/`Instance`/`Done`/元信息只在**完整提交时**应用（M-1）。
- 切 UTF-8 边界：服务端切片保证 rune 边界；客户端在 `Start==0` 替换或 append 时直接字节拼接（字段是合法 UTF-8）。

### 6.6 新增 `internal/agentcore/details.go`（M-4 的稳健提取）

```go
// ProjectToolResultText 按 ContentList 顺序投影为纯文本：TextContent 原样，ImageContent
// 原地插入占位行 "[image <mime> · <decoded bytes> bytes]"，其余块跳过；不改动上游裁剪。
func ProjectToolResultText(list ContentList) string
// DecodedBase64Len 返回 ImageContent.Data 解码后的字节数：去空白后若 n%4==0 且尾部 '='
// 不超过 2 个且主体是标准 base64 字符，返回 n/4*3 - pad；否则回退 n*3/4。不保留解码字节。
func DecodedBase64Len(data string) int
// DetailsDiff 从任意 Details 形状提取统一 diff：支持 map[string]any、map[string]string、
// json.RawMessage、[]byte、经 JSON 往返的带 tag 结构体；找不到/非字符串返回 ("", false)。
func DetailsDiff(details any) (string, bool)
// JobIDFromDetails 从任意 Details 形状提取 jobId（异步 task 启动结果）：同上各形状，
// 仅接受非空字符串；找不到返回 ""。绝不 panic。
func JobIDFromDetails(details any) string
```

`DetailsDiff`/`JobIDFromDetails` 的实现顺序：nil → 空；`map[string]any`；`map[string]string`；`json.RawMessage`/`[]byte` 先 `json.Unmarshal` 到 `map[string]any`；其它类型（含回放后 struct）先 `json.Marshal` 再 `json.Unmarshal` 到 `map[string]any`；失败或非法 JSON 返回空，绝不 panic。

`Result.Details` 的传递：`agentcore.ToolExecutionEndEvent.Result.Details` 已在事件中；digest 的 `observe` 构造 `ToolResultMessage` 时**必须复制 `Details: e.Result.Details`**（当前代码漏传，M-4 缺陷）；`appendMessage` 路径把 `msg.Details` 传给 `toolResult`。

---
## 7. Host 与 wire 协议

### 7.1 `agenthost`：可选能力接口（B-3）

**不修改** `internal/agenthost/host.go` 的 `Host` 接口（保持 36 方法冻结；`internal/agenthost/host_test.go` 不变）。可选能力接口的模式与 `internal/agenthost/a0_review_test.go` 中 `WithdrawQueued` 的可选 seam、TUI 的 `readOnlyHost`/`historyRebuildHost` 一致。

新增 `internal/agenthost/subagent_transcript.go`：

```go
package agenthost

import (
    "context"
    "github.com/roberChen/pigo/internal/agentcore"
)

// SubAgentTranscriptHost 是可选能力接口（不嵌入 Host，所有既有 Host fake 无需改动）：
// 支持按需查询子 agent 完整转录的 host 实现它。sessionID 显式指定目标会话（远程
// 实现据此寻址，绝不读取当下活动会话；本地实现忽略它——jobs 注册表跨 /new、/resume
// 存活，会话切换后旧会话的 pin/spool 仍由同一注册表持有）。为何必须显式传 sid：
// hostremote.Host 在 NewSession/Resume 时已就地改写内部 sessionID，而 TUI 的 Release
// 命令在新会话开始后才执行——只有显式 sid 能命中旧会话（K9-2 / N9-1）。
type SubAgentTranscriptHost interface {
    SubAgentTranscript(ctx context.Context, sessionID, id string, q agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error)
}

var _ SubAgentTranscriptHost = (*agentHost)(nil)
```

`*agentHost.SubAgentTranscript` 实现（同文件）：

1. `stateMu.Lock`，检查 `closing` → `ErrClosed`；取 `jobs := h.jobs`；`stateMu.Unlock`（不在锁内复制全量文本）。
2. `jobs == nil` → `ErrNoSuchSubAgent`。
3. 调 `jobs.Transcript(ctx, id, q)`（**忽略 `sessionID`**：本地 host 的 jobs 注册表在 `/new`/`/resume` 前后是同一份，g13 契约——旧会话已在运行的子 agent 的 pin/spool/快照仍由它持有；`sessionID` 只供远程实现寻址旧会话，K9-2 / N9-1）；若 err 为 `agentcore.ErrNoSuchSubAgent` 等原样返回（同一 sentinel 值由 `errors.go` 别名再导出）；`ctx.Err()` 原样回传（本地 host 的取消会真正中断读与 spool 读取；远程见 §7.4/§7.5 的取消范围说明）。
4. 返回快照。

`internal/agenthost/errors.go` 新增（**同值别名**，参考 `ErrDetached`，不得新建不同值）：

```go
var (
    ErrNoSuchSubAgent          = agentcore.ErrNoSuchSubAgent
    ErrTranscriptCursorExpired = agentcore.ErrTranscriptCursorExpired
    ErrTranscriptTooLarge      = agentcore.ErrTranscriptTooLarge
    ErrTranscriptUnsupported   = errors.New("agenthost: sub-agent transcript unsupported")
    ErrTranscriptForbidden     = errors.New("agenthost: sub-agent transcript forbidden")
)
```

### 7.2 Wire 方法 `session.subagentTranscript`

`internal/hostapi` 新增 `subagent.go`（常量放 `wire.go`，`MethodTable` 放 `schema.go`）：

- 方法常量：`MethodSessionSubagentTranscript = "session.subagentTranscript"`（`wire.go`）。
- `MethodTable` 登记：`{Method: MethodSessionSubagentTranscript, Params: "WireSubAgentTranscriptParams", Result: "WireSubAgentTranscriptResult", Permission: "owner or history"}`。
- `HostMethodWireMap` **不新增**条目（`Host` 接口没有对应方法；`mapping_test.go` 只做「Host 方法 → 必须映射或 local-only」方向检查，已核实）。
- `dto_guard_test.go` 的 `wireDTORegistry()` 增加 4 个 DTO。
- `schema_test.go` 的 `goldenExamples()` 增加 4 个示例并运行 `-update` 生成 4 个 golden 文件。
- 常量（`hostapi/subagent.go`；`hostapi` 是 stdlib-only 包，不能 import `agentcore`，因此**自身声明同值常量**，hostwire 测试断言与 `agentcore` 相等）：
  - `SubAgentTranscriptPageBytes = 1 << 20`、`MinSubAgentTranscriptPageBytes = 64 << 10`、`SubAgentTranscriptKnownMax = 16`
  - `SubAgentTranscriptFrameReserve = 512`（JSON-RPC 响应信封预留；语义见 §6.1：仅对请求 id ≤ 64 字节的客户端保证）
  - `SubAgentTranscriptMaxIDBytes = 256`、`SubAgentTranscriptMaxWatchIDBytes = 64`、`SubAgentTranscriptMaxCursorBytes = 512`
  - `SubAgentTranscriptMaxMetaRunes = 512`（n-6 修复：hostapi 也声明，§7.3 才能断言相等）
  - `SubAgentTranscriptActiveBlockCap = 2 << 20`、`SubAgentTranscriptSpoolQuota = 256 << 20`、`SubAgentTranscriptSpoolReserve = 64 << 20`、`SubAgentTranscriptSlots = 2`
  - `SubAgentTranscriptChildBudget = 32 << 20`、`SubAgentTranscriptAggregateBudget = 128 << 20`
  - `SubAgentTranscriptPinTTLSeconds = 60`、`SubAgentTranscriptPinMax = 8`、`SubAgentTranscriptRetiredCap = 4`、`SubAgentTranscriptRetiredTTLSeconds = 60`、`SubAgentTranscriptRetiredBytes = 16 << 20`、`SubAgentTranscriptSnapshotCap = 8`、`SubAgentTranscriptSnapshotTTLSeconds = 60`、`SubAgentCursorVersion = 1`
  - reason 常量：`SubAgentReasonNotFound = "subagent_not_found"`、`SubAgentReasonCursorExpired = "transcript_cursor_expired"`、`SubAgentReasonPayloadTooLarge = "payload_too_large"`
- 无新能力字符串（`capabilities.go` 不动；`AllCapabilityNames`/schema 测试不变）。（`time.Duration` 常量以秒整数再导出，避免两包时间常量直接比较类型问题；hostwire 测试按秒比较。）

DTO（所有字段导出、带 JSON tag、只含标量/slice/time.Time，通过 DTO guard；**与 agentcore 快照/块逐字段同 tag**，hostwire 测试断言序列化字节相同）：

```go
type WireSubAgentBlockVersion struct {
    Seq       int    `json:"seq"`
    Rev       uint64 `json:"rev"`
    TextLen   int    `json:"textLen,omitempty"`
    ArgsLen   int    `json:"argsLen,omitempty"`
    ResultLen int    `json:"resultLen,omitempty"`
    DiffLen   int    `json:"diffLen,omitempty"`
}

type WireSubAgentTranscriptParams struct {
    SessionID string                     `json:"sessionId"`
    ID        string                     `json:"id"`
    Rev       uint64                     `json:"rev,omitempty"`
    Instance  uint64                     `json:"instance,omitempty"`
    Known     []WireSubAgentBlockVersion `json:"known,omitempty"`
    Cursor    string                     `json:"cursor,omitempty"`
    PageBytes int                        `json:"pageBytes,omitempty"`
    WatchID   string                     `json:"watchId,omitempty"`
    Pin       bool                       `json:"pin,omitempty"`
    Release   bool                       `json:"release,omitempty"`
    PinSeq    uint64                     `json:"pinSeq,omitempty"`
}

type WireSubAgentTranscriptBlock struct {
    Seq        int    `json:"seq"`
    Rev        uint64 `json:"rev"`
    Kind       string `json:"kind"`
    ToolCallID string `json:"toolCallId,omitempty"`
    ToolName   string `json:"toolName,omitempty"`

    Text        string `json:"text,omitempty"`
    TextStart   int    `json:"textStart,omitempty"`
    TextPresent bool   `json:"textPresent,omitempty"`
    TextMore    bool   `json:"textMore,omitempty"`

    Args        string `json:"args,omitempty"`
    ArgsStart   int    `json:"argsStart,omitempty"`
    ArgsPresent bool   `json:"argsPresent,omitempty"`
    ArgsMore    bool   `json:"argsMore,omitempty"`

    Result        string `json:"result,omitempty"`
    ResultStart   int    `json:"resultStart,omitempty"`
    ResultPresent bool   `json:"resultPresent,omitempty"`
    ResultMore    bool   `json:"resultMore,omitempty"`

    Diff        string `json:"diff,omitempty"`
    DiffStart   int    `json:"diffStart,omitempty"`
    DiffPresent bool   `json:"diffPresent,omitempty"`
    DiffMore    bool   `json:"diffMore,omitempty"`

    ImageMime     string `json:"imageMime,omitempty"`
    ImageBytes    int    `json:"imageBytes,omitempty"`
    Failed        bool   `json:"failed,omitempty"`
    Done          bool   `json:"done,omitempty"`
    ResultDone    bool   `json:"resultDone,omitempty"`
    Interrupted   bool   `json:"interrupted,omitempty"`
    Tokens        int    `json:"tokens,omitempty"`
    More          bool   `json:"more,omitempty"`
    Omitted       bool   `json:"omitted,omitempty"`
    OmittedReason string `json:"omittedReason,omitempty"`
    LiveCapped    bool   `json:"liveCapped,omitempty"`
}

type WireSubAgentTranscriptResult struct {
    ID          string                        `json:"id"`
    Instance    uint64                        `json:"instance,omitempty"`
    Description string                        `json:"description,omitempty"`
    Activity    string                        `json:"activity,omitempty"`
    Tokens      int                           `json:"tokens"`
    StartedAt   time.Time                     `json:"startedAt"`
    Rev         uint64                        `json:"rev"`
    Done        bool                          `json:"done,omitempty"`
    Unchanged   bool                          `json:"unchanged,omitempty"`
    Resync      bool                          `json:"resync,omitempty"`
    Blocks      []WireSubAgentTranscriptBlock `json:"blocks"` // 始终是数组，绝不 null
    HasMore     bool                          `json:"hasMore,omitempty"`
    NextCursor  string                        `json:"nextCursor,omitempty"`
    Pinned      bool                          `json:"pinned,omitempty"`
}
```

Golden 文件：`internal/hostapi/testdata/golden/WireSubAgentTranscriptParams.json`、`WireSubAgentTranscriptResult.json`、`WireSubAgentTranscriptBlock.json`、`WireSubAgentBlockVersion.json`（`go test ./internal/hostapi -run TestGoldenFilesOnDisk -update` 生成）。

### 7.3 hostwire 转换器（B-2）

新增 `internal/hostwire/subagent_transcript.go`（`hostwire` 允许 import hostapi+agentcore+stdlib；`hostconvert` 不动，guard 不变）：

```go
func ToWireSubAgentTranscript(s agentcore.SubAgentTranscriptSnapshot) hostapi.WireSubAgentTranscriptResult
func FromWireSubAgentTranscript(r hostapi.WireSubAgentTranscriptResult) agentcore.SubAgentTranscriptSnapshot
func ToWireSubAgentTranscriptBlock(b agentcore.SubAgentTranscriptBlock) hostapi.WireSubAgentTranscriptBlock
func FromWireSubAgentTranscriptBlock(b hostapi.WireSubAgentTranscriptBlock) agentcore.SubAgentTranscriptBlock
func ToWireSubAgentTranscriptParams(sessionID, targetID string, q agentcore.SubAgentTranscriptQuery) hostapi.WireSubAgentTranscriptParams
func FromWireSubAgentTranscriptParams(p hostapi.WireSubAgentTranscriptParams) agentcore.SubAgentTranscriptQuery // 不含 SessionID/ID
func ToWireSubAgentBlockVersions(known []agentcore.SubAgentBlockVersion) []hostapi.WireSubAgentBlockVersion
func FromWireSubAgentBlockVersions(known []hostapi.WireSubAgentBlockVersion) []agentcore.SubAgentBlockVersion
```

实现要求：

- 双向逐字段一致：块全部字段（含 `Omitted`/`OmittedReason`/`LiveCapped`）；快照全部字段（含 `Instance`/`Pinned`）；参数的 `Rev/Instance/Known/Cursor/PageBytes/WatchID/Pin/Release/PinSeq`。
- `Blocks` 恒非 nil（`make(..., 0, len)`），保证 JSON 输出 `[]` 而非 `null`；`FromWire` 保持 nil/空语义一致。
- 常量一致性测试（hostwire 测试）：hostapi 声明的每个 `SubAgentTranscript*`/`SubAgentCursorVersion` 常量与 agentcore 对应值相等（§7.2 列表全部断言，含 `MaxMetaRunes`、`ActiveBlockCap`、`SpoolQuota`、内存/retired/snapshot/pin 常量；时间常量按 `time.Duration(seconds) * time.Second` 比较）。
- **JSON 字节等价测试**（B-4 预算正确性基础，两处）：
  1. `agentcore.SubAgentTranscriptBlock` 与 `ToWireSubAgentTranscriptBlock` 结果对填充了所有字段（含 `LiveCapped`/`Omitted`）的值 `json.Marshal` 字节完全相同；
  2. `agentcore.SubAgentTranscriptSnapshot` 与 `ToWireSubAgentTranscript` 结果对填充了所有字段（含多块、`HasMore`、`NextCursor`、`Resync`、`Pinned`）的值 `json.Marshal` 字节完全相同。
  由此 runtime 对 snapshot 的序列化测量**逐字节等于** wire 结果大小（修正 v2 只测块 + 固定 reserve 的 B-4 漏洞）。
  （v2 中「断言 `SubAgentTranscriptQuery` JSON 大小与 wire 参数一致」的条款删除：query 不上 wire，n-5。）
- 错误/健壮性：malformed `Known`（负长度、超出值长度）由 runtime 忽略或回退为完整字段；转换器本身不校验业务规则，只做忠实拷贝。

### 7.4 hostmanager

- **权限表**（B-1，`internal/hostmanager/principal.go`）：`methodPolicies` 增加 `hostapi.MethodSessionSubagentTranscript: {need: needHistory}`。`needHistory.allow` 已是 `owner || CapHistory`。
- **dispatch**（`dispatch.go`）：`case hostapi.MethodSessionSubagentTranscript: return m.opSessionSubagentTranscript(ctx, lease, params)`（**带 `ctx`**，与 `opSessionCreate`/`opSessionPrompt` 等需要取消的 op 一致；修正 v2 签名缺 `ctx` 的编译错误，n-1）。
- **取消语义（R3-M5 的诚实契约）**：`op` 把 `ctx` 传给 `th.SubAgentTranscript(ctx, ...)`，本地同一进程的 host（直接调用/manager 测试）取消会真正中止 runtime 读与 spool 读取。**远程传输不传播请求取消**：`hostserver/conn.go` 与 `hosthttp/rpc.go` 按既有策略以 `context.Background()` 调用 `Manager.Call`（连接断开不取消会话工作）。因此远程客户端取消/超时只停止本地等待并丢弃迟到响应；服务端可能完成一个已被放弃的 `transcript` 页请求。服务端工作量被独立界定（N-1 / N4-2 的精确表述）：`Unchanged` 零记录读取；**游标续页**只读与当前页相交的块记录（≤ 一页载荷 + 一个块记录）；**delta** 只读变更块；**全量同步**流式扫描/冻结一次（每块读一次、写一次，常驻 ≤ 一页载荷 + 一个块记录），并受每注册表并发槽 `SubAgentTranscriptSlots=2` 限制（被放弃的请求最多 2 个在跑，后续请求在取槽处以本地 ctx 取消结束）；多页快照只存元数据 + `spoolRef`（不驻留正文）；`Release` 短路不读正文；TUI 同时至多一个在途请求。测试：远程取消断言本地立即返回且迟到响应被丢弃；服务端测试断言被放弃的请求完成后无状态损坏（pin/快照/pending 身份不被旧响应覆盖）、峰值分配 ≤ 页上界 + 一个块记录、且未变化轮询不读 spool；不再声称远程取消会中止服务端读。
- **op**（`ops.go` 或新文件 `subagent_transcript.go`）：

```go
func (m *Manager) opSessionSubagentTranscript(ctx context.Context, lease *Lease, params json.RawMessage) (any, error)
```

  1. `decodeParams` 到 `hostapi.WireSubAgentTranscriptParams`；逐项校验（失败一律 `INVALID_PARAMS`，绝不执行副作用）：
     - `SessionID == ""` → `"sessionId is required"`；`checkSessionID`；
     - `ID == ""` → `"id is required"`；`len(ID) > hostapi.SubAgentTranscriptMaxIDBytes` → `"id is too long"`；
     - `len(WatchID) > hostapi.SubAgentTranscriptMaxWatchIDBytes` → `"watchId is too long"`（`WatchID` 可空：本地直接调用或空查看者）；
     - `len(Cursor) > hostapi.SubAgentTranscriptMaxCursorBytes` → `"cursor is too long"`；
     - `PageBytes < 0` → `"pageBytes must be non-negative"`；
     - `len(Known) > hostapi.SubAgentTranscriptKnownMax` → 只保留最后 `SubAgentTranscriptKnownMax` 条并忽略其余（不因客户端多带而失败；长度越界项由 runtime 回退完整字段）。
  2. `s, err := m.sessionForRead(lease, p.SessionID)`（可见性；关闭会话/未知会话沿用现码）。**不再重复能力检查**（gate 已完成；B-1）。
  3. 能力断言：`th, ok := s.host.(agenthost.SubAgentTranscriptHost)`；`!ok` → `hostError(agenthost.ErrTranscriptUnsupported)`（返回 `ERR_UNSUPPORTED`）。
  4. 预算上限：`maxPage := m.cfg.Limits.MaxHistoryPageBytes`；`frameLimit := m.cfg.Limits.MaxFrameBytes`；`cap := frameLimit - hostapi.SubAgentTranscriptFrameReserve`；若 `cap <= 0` → 任何响应都不可能装入帧 → 直接返回 `ERR_PAYLOAD_TOO_LARGE`（reason `payload_too_large`，terminal）；`cap = min(cap, maxPage)`；请求 `PageBytes == 0` → `page := min(hostapi.SubAgentTranscriptPageBytes, cap)`；否则 `page := clamp(p.PageBytes, min(hostapi.MinSubAgentTranscriptPageBytes, cap), cap)`。
  5. 构造 `agentcore.SubAgentTranscriptQuery{Rev: p.Rev, Instance: p.Instance, Known: ..., Cursor: p.Cursor, PageBytes: page, WatchID: p.WatchID, Pin: p.Pin, Release: p.Release, PinSeq: p.PinSeq}`（**必须转发 `PinSeq`**，否则远程路径的序号抑制失效，退化为 5s 回退窗口；K6-2 / N6-1；也可直接经 `hostwire.FromWireSubAgentTranscriptParams` 转换）；调 `th.SubAgentTranscript(ctx, p.SessionID, p.ID, q)`——**显式传已由 `sessionForRead` 校验的 `p.SessionID`**（远程 Release 命中旧会话的必要条件，K9-2 / N9-1；本地实现忽略该参数）。
  6. 错误映射（`errors.go` 扩展或本 op 专用 `transcriptError(err)`）：
     - `errors.Is(err, context.Canceled)`/`context.DeadlineExceeded`（且非 sentinel）→ `hostapi.NewError(ErrCodeCancelled, ...)` 或交由现有超时映射（保留为应用错误，不当作 internal）；
     - `ErrNoSuchSubAgent` → `hostapi.NewErrorData(ErrCodeNotFound, "sub-agent not found", map[string]string{"reason": SubAgentReasonNotFound})`
     - `ErrTranscriptCursorExpired` → `hostapi.NewErrorData(ErrCodeNotFound, "transcript cursor expired", map[string]string{"reason": SubAgentReasonCursorExpired})`
     - `ErrTranscriptTooLarge` → `hostapi.NewErrorData(ErrCodePayloadTooLarge, "sub-agent transcript fragment exceeds frame limit", map[string]string{"reason": SubAgentReasonPayloadTooLarge})`
     - `ErrTranscriptUnsupported` → `hostapi.NewError(ErrCodeUnsupported, "sub-agent transcript is not supported by this host")`
     - `ErrTranscriptForbidden` → `hostapi.NewError(ErrCodeForbidden, "sub-agent transcript is forbidden")`
     - `ErrClosed` → 现有 `ERR_CLOSED`；其它走 `hostError`（internal → 通用文案，`diag.Diagf` 记录细节）。
  7. 转 wire：`res := hostwire.ToWireSubAgentTranscript(snap)`；**算法后置条件（N4-6 修复）**：`raw := json.Marshal(res)`；**仅当 `p.Cursor == ""`** 时比较 `len(raw) > page`（续页的页预算固定为快照创建时的值，调用方本次传入的 `PageBytes` 被忽略；contract 见 §6.3 第 2 步/n-9）；超限 → 返回 `ErrTranscriptTooLarge`（绝不截断）。正常路径由 §6.3 第 7 步构造保证。
  8. **整帧硬检查（防御，R3-B1）**：用**真实信封**构造 `resp := hostapi.SuccessResponse(id64, raw)`，其中 `id64` 是 64 字节占位 JSON 字符串（`json.Marshal(strings.Repeat("a", 64))`，66 字节）；`line, _ := json.Marshal(resp)`；若 `len(line)+1 > frameLimit` → 返回 `ERR_PAYLOAD_TOO_LARGE`（reason `payload_too_large`）；**绝不截断**。正常路径（请求 id ≤ 64 字节，`hostclient` 的 `c-<n>` ≤ 24 字节）由 `page ≤ frameLimit - 512` 保证 `len(line)+1 ≤ page + ~90 + 1 < frameLimit`；只有超长自定义请求 id 的客户端可能触发此防御（见 §6.1 的信封契约）。
  9. 返回 `res`。

- 方法表测试（`methodtable_test.go`）自然覆盖：`{}` → 缺 `sessionId` → `INVALID_PARAMS`。新增 `internal/hostmanager/subagent_transcript_test.go` 通过 **`Manager.Call`**（不是直接调 op）覆盖：owner 成功（fake host 实现可选接口）、observer+`CapHistory` 成功、普通 observer → `ERR_FORBIDDEN`、关闭/未知会话、cursor 过期 → NOT_FOUND+reason、not found → NOT_FOUND+reason、too large → 1016、不支持（fake host 不实现可选接口）→ ERR_UNSUPPORTED、`PageBytes` 负数 → INVALID_PARAMS、`ID`/`WatchID`/`Cursor` 超长 → INVALID_PARAMS、`Known` 超界被截断、大块分页端到端（小 `MaxFrameBytes` 经 `Manager.Limits` 配置）成功、**整帧大小断言**（每个响应帧 `json.Marshal(hostapi.SuccessResponse(id, raw))` ≤ `MaxFrameBytes`，含 `id` 为 24 字节与 64 字节两种；带最大长度游标的边界页）、`json.Marshal` 帧硬检查触发 1016（用超长 id 或 fake 返回超过 `page` 的 snapshot）、`Release=true` 短路不读正文、取消 ctx。Fake 在测试里额外定义一个实现 `agenthost.SubAgentTranscriptHost` 的嵌入/包装 host（不改 `fakeHost` 本身）。
- **注意**：`Limits` 结构体冻结（golden 测试），不新增字段；`SubAgentTranscriptFrameReserve` 是包级常量。

### 7.5 hostclient 与 hostremote

- `internal/hostclient/methods.go`：

```go
func (c *Client) SubAgentTranscript(ctx context.Context, params hostapi.WireSubAgentTranscriptParams) (hostapi.WireSubAgentTranscriptResult, error) {
    var out hostapi.WireSubAgentTranscriptResult
    err := c.CallInto(ctx, hostapi.MethodSessionSubagentTranscript, params, &out)
    return out, err
}
```

  `methods_table_test.go` 增加一个 `methodCase`（校验方法名、参数原样、结果解码）。客户端 id 固定为 `"c-<uint64>"`（≤ 24 字节；§6.1 信封契约内的唯一客户端）。
- `internal/hostremote/host.go` 实现可选接口（`var _ agenthost.SubAgentTranscriptHost = (*Host)(nil)`）：

```go
func (h *Host) SubAgentTranscript(ctx context.Context, sessionID, id string, q agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
    if sessionID == "" {
        sessionID = h.sessionIDValue() // 兼容未显式传 sid 的调用方；TUI 始终传捕获的 sid
    }
    // 显式 sid 使 Release/查询命中捕获时的会话：hostremote 在 NewSession/Resume 时已就地
    // 改写内部 sessionID，执行期再读 h.sessionIDValue() 会落到新会话（K9-2 / N9-1）。
    params := hostwire.ToWireSubAgentTranscriptParams(sessionID, id, q)
    res, err := guardLease(h, false, callerCtx(ctx), func(c context.Context) (hostapi.WireSubAgentTranscriptResult, error) {
        return h.client.SubAgentTranscript(c, params)
    })
    if err != nil {
        return agentcore.SubAgentTranscriptSnapshot{}, mapTranscriptError(err)
    }
    return hostwire.FromWireSubAgentTranscript(res), nil
}
```

  说明（O-3）：`guardLease` 在 lease 恢复后会重试整个闭包；闭包使用**捕获的 `params`（含 `sid`）**——重试刻意沿用同一会话 id，切换会话期间不会把读取重定向到新会话（TUI 的 `sessionGen` 同时会丢弃旧响应）。**显式 sid 的可达性（K9-2 / N9-1）**：`switchTo` 在切换前对旧会话 `DetachSession`（该会话变为 ownerless），`manager.sessionForRead` 的可见性规则对 ownerless 会话返回 true，因此旧会话的 Release 仍可被 `sessionForRead` 解析并由 `sessionForRead → s.host.(SubAgentTranscriptHost)` 真正送达旧 runtime（释放旧 watchID 的 pin 与快照）；若旧会话已 `close` 或会话 id 已与 lease 作用域不符，`manager` 返回 NOT_FOUND/FORBIDDEN，`hostremote` 映射为 `ErrNoSuchSubAgent`/`ErrTranscriptForbidden`，fire-and-forget 的 Release 闭包直接丢弃该错误（pin 随 `SubAgentPinTTL=60s` 回收，无泄漏）。本地 host 的 `SubAgentTranscript` 忽略 `sessionID`（同一 jobs 注册表跨会话存活，g13）。测试（§12.1）：远程 `/new` 后断言旧 session（而非新 session）收到 `release:true`；新会话的 `releasedAt` 不出现该 watchID。
- **取消范围（R3-M5）**：`ctx` 经 `callerCtx` 传入 client；`hostclient.CallInto` 在 ctx 取消/超时时停止等待并放弃该 id（迟到响应忽略）。**不传播到服务端**（传输策略，见 §7.4）；`Release` 是 fire-and-forget 的短请求（§6.3 短路）。`mapTranscriptError` 对 `context.Canceled`/`DeadlineExceeded` 原样返回，由 TUI 按 reqID 丢弃/重试。
- `mapTranscriptError`（`internal/hostremote/subagent_transcript.go`）：先处理**本地 preflight 错误**，再 `errors.As` 取 `*hostapi.WireError`：
  - `errors.Is(err, hostapi.ErrPayloadTooLarge)`（`hostclient.checkFrameSize` 的本地拒绝，**不是** `*WireError`；修正 v2 B-4 遗留）→ `ErrTranscriptTooLarge`（wrap 保留原错误）；
  - `errors.Is(err, context.Canceled)`/`context.DeadlineExceeded` → 原样返回（TUI 按取消/超时处理）；
  - `*hostapi.WireError` 按 `Code` + `Data` 的 `reason` 判定：
    - `CodeMethodNotFound`（-32601）、`ErrCodeUnsupported`（1010）、`ErrCodeUnavailable`（1005）→ `ErrTranscriptUnsupported`（wrap 保留原错误）
    - `ErrCodePayloadTooLarge`（1016）→ `ErrTranscriptTooLarge`
    - `ErrCodeForbidden`（1004）、`ErrCodeUnauthorized`（1001）→ `ErrTranscriptForbidden`
    - `ErrCodeClosed`（1007）、`ErrCodeDetached`（1011）、`ErrCodeLeaseExpired`（1018）→ `agenthost.ErrClosed`
    - `ErrCodeNotFound`（1002）：解析 `Data.reason`：`transcript_cursor_expired` → `ErrTranscriptCursorExpired`；`subagent_not_found` 或无 reason → `ErrNoSuchSubAgent`（**绝不**变成 `ErrNoSuchCall`）
    - `ErrCodeInvalidParams`（-32602）：保留原始错误（TUI 视为终止配置错误：见 §8.3 的 `terminalErr`）
    - `ErrCodeBusy`（1003）、`ErrCodeConflict`（1006）、`ErrCodeInternalTimeout`（1017）、`ErrCodeDeadline`（1008）、`ErrCodeCancelled`（1015）→ 保留原始错误（TUI 视为可重试/取消）
    - 默认：保留原始错误（TUI 视为可重试并展示消息）
  - 全部用 `wrapSentinel` 风格保留 `errors.As(*hostapi.WireError)` 与原消息。
- `hostremote` 已有 `hostwire` 与 `agentcore` import，无新增依赖。

### 7.6 错误矩阵（m-4 的可执行定义）

| 错误（sentinel / 形状） | 本地来源 | 远程来源 | TUI 行为 |
|---|---|---|---|
| `ErrNoSuchSubAgent` | jobs 查不到（live 与 retired 都无；**不产生 pin**） | NOT_FOUND+`subagent_not_found` | 若目标行仍在状态抽屉且未超过启动宽限（5s）→ 保留「启动中」占位并按普通退避重试；否则按结束流程（预览关闭 / 全屏冻结并标注不完整；§8.4） |
| `ErrTranscriptCursorExpired` | 游标非法/目标或实例不符/watchID 不符/快照过期或被淘汰/未受 pin 保护的快照到期 | NOT_FOUND+`transcript_cursor_expired` | `bumpResync(view, "cursor expired", count=false)`：丢弃 `pending` 与当前游标，清空 view，立即从完整同步（`Rev=0`）重启，**不计入** `>=3` 终态阈值（不计入错误退避；N-10；§8.3） |
| `ErrTranscriptUnsupported` | 无（本地 host 总支持） | -32601 / 1010 / 1005 | 终止：固定提示「远端不支持子 agent 转录查询」，停止轮询；标记 `unsupported`（按 sessionGen 缓存，切换后重置） |
| `ErrTranscriptForbidden` | — | 1004 / 1001 | 终止：权限提示（observer 无 history 能力等），停止轮询；可关闭检查器 |
| `ErrTranscriptTooLarge` | runtime 空页装不下 1 rune / manager 后置条件或整帧检查（病理极小帧/超长 id） | 1016（wire）或本地 preflight `errors.Is(hostapi.ErrPayloadTooLarge)` | 终止：显示「转录片段超过协议帧上限」提示，保留已有内容，停止轮询（不重试） |
| 无效参数（`INVALID_PARAMS`/本地校验） | manager 直接拒绝 | -32602 | 终止：视为实现/配置错误，显示消息并停止轮询 |
| 可重试（Busy/Conflict/InternalTimeout/Deadline/网络/未知） | 任何 | 保留原错误 | 保留现有内容，显示「获取失败：<msg>（重试中）」，退避 0.5s→1s→2s 封顶；继续轮询 |
| 取消（`context.Canceled`；请求超时 `DeadlineExceeded`） | 本地 host 中止读；远程仅停止本地等待（服务端可能完成一个页请求，见 §7.4） | 同 | `Canceled` 按 reqID 丢弃；`DeadlineExceeded` 视为可重试（final 期间受 `finalAt` 约束） |
| `ErrClosed` | host 关闭 | 1007/1011/1018 | 关闭检查器并清缓存（会话已结束），不重试 |
| pin 未固定（非错误） | 并发查看者超过 `SubAgentPinMax`，或目标不存在 | 同 | 响应 `Pinned=false`：继续显示并轮询；header/提示行标注「未固定最终内容」；不把它当错误 |
| `LiveCapped`（非错误，块标志） | 活跃块实时预览被 2 MiB 上限截断 | 同 | 块显示 dim 提示「实时预览已截断（落定后显示完整内容）」；落定响应清除标志后重渲染 |

- **一次性旧 host 探测**：TUI 首次对某目标请求得到 `ErrTranscriptUnsupported` 后，记录 `inspector.unsupported = true`（随 `sessionGen` 重置），后续不再发起请求，直接显示提示。不做额外探测 RPC。
- **取消/超时与归并（R3-m3 修复）**：`transcriptFinal` 及其 `transcriptPage` 的每次请求 context 超时取 `min(10s, max(0, time.Until(finalAt)))`；**不设 1s 下限**（`finalAt` 前 100ms 就只给 100ms；`time.Until(finalAt) <= 0` 时 `inspectorCheckTick` 在发起请求前直接冻结为不完整，不会发出 0 超时请求）。`inspectorCheckTick` 发现 `now >= finalAt` 且仍有 final 请求/待续页时立即 `current.cancel()` 并冻结为「已结束（最终内容可能不完整：超时）」（§8.2/§8.4）。测试覆盖 `finalAt` 前 100ms 的亚秒边界。

---
## 8. TUI：常驻状态栏、子 agent 状态抽屉、预览抽屉与全屏查看器

### 8.1 常驻状态栏与可切换子 agent 状态抽屉（O-2 / M-10）

**显示规则**

- 底部状态栏**始终存在**，永远是 shell 的最后一行（`barRows() == 1`）。`statusBar` 新增 `subagents int` 字段与 `sectionSubagent` 块：`SetSubagents(n)` 更新数量，`segments()` 在 `n > 0` 时输出 `◈ N`（当前选中/打开的块用 active 调色板高亮），`n == 0` 时完全不输出，因此无子 agent 时栏的渲染与改动前**逐字节一致**。绘制与命中统一经由 `m.renderedStatusBar()`（覆盖 `subagents` 数量）与 `m.activeStatusSection()`（子 agent 抽屉打开且无 classic 抽屉时高亮 `sectionSubagent`，否则高亮 `section`）。
- `m.subagents.active() == 0`：`◈ N` 不出现；`statusPanel` 抽屉（打开/关闭/窗口/命中/滚动）、`relayout` 公式（等价性见下）与 `renderContent` 的组装顺序都保持逐字节不变；子 agent 抽屉不可能打开（`panelOpen` 被 `detachRow` 在最后一行移除时清零）。
- `m.subagents.active() > 0`：
  - 栏上出现 `◈ N` 块；点击该块调用 `toggleSubagentPanel()`：关闭时调用 `openSubagentPanel()`（关闭 classic `statusPanel` 抽屉并置 `panelOpen=true`），打开时调用 `closeSubagentPanel()`（清 `panelOpen`、清选择、若有预览则 `closeInspector(retireObserved)` 并返回其 Release cmd）。`◈ N` 不依赖 `statusPanel` 是否打开；打开 classic 抽屉会关闭子 agent 抽屉，反之亦然，二者互斥。
  - 子 agent 抽屉默认**关闭**；关闭时不预留、不绘制任何行，但 `subagentPanel` 仍持续接收 `subAgentProgressMsg`/`refreshLiveChildren` 更新，重新打开即可看到当前状态。
  - 抽屉打开时，在状态栏**上方**绘制子 agent 状态行：一行一个运行中子 agent（`m.subagents.order` 派发顺序），结束（retire）立即移除，其余行保持相对顺序；最后一个子 agent 移除时 `detachRow` 自动清零 `panelOpen`，状态栏恢复逐字节原样。
  - 状态栏字段（model/thinking/context/git/task 等）仍在原 setter/事件路径上更新并继续绘制；子 agent 计数在 `refreshStatusCounts`/`relayout` 及 `renderedStatusBar` 同步。
  - 该规则同样适用于 `m.input.Fullscreen()`（全屏 composer）：编辑器上方不变，常驻状态栏与已打开的抽屉仍显示在上方。
  - `/new`、`/resume` 等会话切换后按 §8.2/§8.4 的 `swapToSession` 立即刷新并重建状态栏项与已打开的抽屉。

**共享底部分配器（M-10 核心，修正环依赖与行数计量）**

新增 `internal/cli/tui/bottomchrome.go`：

```go
// bottomChromeLayout 是一次性算出的底部几何，绘制、relayout、命中测试与测试镜像
// (frameassembly_test.go) 全部使用同一个返回值，绝不各自重算。
type bottomChromeLayout struct {
    statusMode         bool     // true = 子 agent 状态抽屉打开（绘制在常驻状态栏上方）；false = 未打开
    visible            []string // 状态抽屉可见的 id（窗口平移后，长度 <= maxSubagentStatusRows）
    overflow           int      // 状态抽屉溢出隐藏的运行中数量（>0 时渲染 1 行溢出摘要）
    overflowRow        int      // 溢出摘要行数：0 或 1
    previewContentRows int      // 预览正文行数（0 表示未显示）
    previewShown       bool     // 预览是否实际渲染
    statusRows         int      // 子 agent 状态抽屉行数（len(visible)+overflowRow）；抽屉关闭时为 0
    drawerRows         int      // classic 模式下打开的 statusPanel 抽屉行数（含 header）
    statusDrawer       bool     // classic 模式下状态栏抽屉是否打开
    previewHidden      bool     // 预览状态被保留但因高度不足隐藏
}

// barRows 恒为 1：常驻状态栏始终是 shell 的最后一行。
func (l bottomChromeLayout) barRows() int { return 1 }

// bottomChrome 是纯函数：inputRows 由调用方显式传入——内联 composer 传 m.input.Height()，
// 全屏 composer 传 0（与 statusPanelCapacity 的既有约定一致：全屏 composer 从剩余行里
// 自适应，不从底部预算里扣行），因此没有 bottomChrome → fullscreenRows → input.Height
// 的环（MiniMax N-2）。
func (m Model) bottomChrome(inputRows int) bottomChromeLayout
func (l bottomChromeLayout) previewRows() int // previewShown ? 1(header)+previewContentRows+1(hint) : 0
func (l bottomChromeLayout) totalRows() int   // barRows() + statusRows + previewRows() + drawerRows
func (m Model) bottomChromeLayout() bottomChromeLayout // inputRows = 0 if input.Fullscreen() else input.Height()
func (m Model) bottomChromeHeight() int                // layout.totalRows()
```

> **总行数与内容行数分离**（Kimi M-10）：`previewRows()` 含 header 与 hint 两行；分配、渲染、命中、`fullscreenRows` 与 fit 比较**一律用 `previewRows()`/`totalRows()`**，`previewContentRows` 只表示正文槽位。

分配算法（`inputRows` 已由参数给出；确定性降级，先满足底部最必要项，再压内容）：

1. **抽屉关闭**（`active == 0` 或 `!m.subagents.panelOpen` 或 `statusPanel.open()`）：不使用子 agent 状态行——`statusRows=0, previewShown=false, previewContentRows=0`；`drawerRows = statusPanelHeight()`（既有 `statusPanelCapacity` 公式保持不变，内部全屏 composer 仍按 0 行输入计算）；`statusDrawer = m.statusPanel.open()`；`totalRows() == 1 + statusPanelHeight()`，与旧 `relayout` 的 `1 + m.statusPanelHeight()` 完全相等。
2. **子 agent 抽屉打开**（`active > 0 && m.subagents.panelOpen && !m.statusPanel.open()`）：`otherFixed` = 输入框行数（= 参数 `inputRows`）+ 菜单 + 各 picker + ask + permission + queue + chips + spinner/compacting 行。`avail = m.height - otherFixed - barRows()`（常驻状态栏占 1 行）。
   - `desiredVisible = min(active, maxSubagentStatusRows, max(1, m.height/3))`；`overflowRow = 1` iff `desiredVisible < active`。
   - 预览期望行只由状态输入 `m.inspector.mode == inspectorPreview` 决定（n-11 修复：**不读 `previewHidden`**，它是本函数的输出）：期望 `wantContent = min(8, max(1, m.height/4))`；预览总行 `wantPreview = 2 + wantContent`；关闭时 `wantPreview=0`。
   - 让 `chrome = desiredVisible + overflowRow + wantPreview`（若预览关闭则 `wantPreview=0`）。**当 `chrome > avail` 时按顺序降级直到装下或全为 0**：
     1. 压缩预览正文（`wantContent--`，直到 0；`wantContent==0` 时预览仍可显示 header+hint，或按第 4 步隐藏）；
     2. 压缩状态抽屉可见行（`desiredVisible--`，直到 1；`overflowRow` 相应保持 1 若 `desiredVisible < active`）；
     3. 去掉溢出摘要行（`overflowRow=0`）；
     4. 隐藏预览（`previewShown=false, previewHidden=true, wantPreview=0`；`mode` 保留）；
     5. 状态抽屉可见行降到 0（`statusRows=0, overflowRow=0`）。
   - 不变式：`otherFixed + totalRows() <= m.height` 对所有 `avail >= 0` 成立（当 `avail <= 0` 时子 agent 模式产出 `statusRows=0, previewShown=false`，不写其它组件，由既有 `clipFrameToHeight` 兜底；与既有 `TestFrameHeightClipsOverloadedChrome` 语义一致）。注意 `TestFrameHeightClipsOverloadedChrome` 故意在内联 composer 下让 **otherFixed 本身**超过 height（例如很高的队列/overlay），因此「装配行数 == height」只在 `otherFixed + totalRows() <= height` 时成立（n-5 修复）。
   - 若 `visible` 不包含当前选中/预览目标，窗口平移使其可见（默认从第一个开始，平移后序号仍显示全局 `i/total`）。
   - `maxSubagentStatusRows = 6`；预览 hint 行固定 1 行（`… 还有 N 块 · Enter 全屏 · ↑/↓ 切换 · Esc 关闭`）；`startupGrace = 5 * time.Second` 与 `transcriptRequestTimeout = 10 * time.Second` 在 `subagentinspect.go` 顶部声明为包级常量（n-11）。

**使用点（修正 `relayout` 双计，MiniMax N-1）**：

- 等价性证明：旧 `relayout` 的 `rows = height - 1 - input.Height() - menu - … - statusPanelHeight()`；新公式 `rows = height - input.Height() - menu - … - layout.totalRows()`，classic 下 `layout.totalRows() == barRows() + statusPanelHeight() == 1 + statusPanelHeight()`，两者**逐项相等**（没有前导 `-1`）。子 agent 抽屉打开时 `layout.totalRows()` 已含常驻状态栏 + 状态抽屉/预览，不再有旧的 `m.subagents.lineCount` 扣减（旧内联面板移除）。
- `relayout()` 顺序（无环）：
  1. `m.input.SetWidth(m.width)`；
  2. `layout := m.bottomChromeLayout()`（全屏 composer 时 `inputRows=0`）；
  3. 若 `m.input.Fullscreen()`：`m.input.SetFullHeight(max(m.height - layout.totalRows(), fullscreenMinRows))`（classic 下等于旧的 `height - 1 - statusPanelHeight()`）；
  4. `rows := m.height - m.input.Height() - menu - pickers - chips - layout.totalRows() - ask.rows(...) - permission.rows(...) - promptQueueRows(...)`；`if m.running || m.compacting.active { rows-- }`；`if rows < 0 { rows = 0 }`；`m.transcript.setSize(m.width, rows)`。
- **极小终端的全屏 composer（显式分类，Kimi M-10）**：`input.setFullRows` 的既有 `fullscreenMinRows=4` 保持不变。当 `m.height - layout.totalRows() < fullscreenMinRows`（例如 height 1..3，或 height 4 且有底部 chrome）时，composer 自身强制 4 行，装配后的 shell 高于终端，由既有 `clipFrameToHeight` 从顶部裁剪（与今天 Ctrl+E + 抽屉在极小终端的行为完全一致）。本规格**不**声称此类极端情形 `frameOverflow==0`：测试对 inline composer 要求溢出=0；对 fullscreen composer 在 `height >= totalRows + fullscreenMinRows` 时要求溢出=0，在更小高度断言「无 panic、底部最末行仍归属状态栏、点击命中与裁剪后的屏幕行一致」。
- `renderContent()`：常驻状态栏始终绘制为最后一行（`renderedStatusBar().Render(width, activeStatusSection())`）；子 agent 抽屉打开时，在它与 composer 之间按 `layout` 组装 `renderBottomAboveBar`：`renderSubagentPreview`（若 `previewShown`）在上、`renderSubagentStatus` 在下，或 classic 的 `statusPanelView`（二者互斥）。抽屉关闭时该区域为空，classic 路径的代码顺序与文本逐字节不变。**挂起规则见 §8.9：底部区域始终按 `layout` 绘制（reserved == painted）**，即使上层有阻塞 Overlay。
- `fullscreenRows()` 改为 `fullscreenRows(layout bottomChromeLayout) int`：`if m.height <= 0 { return 0 }`；`return max(m.height - layout.totalRows(), fullscreenMinRows)`。调用点统一先算 `layout`。
- 命中测试：`renderedStatusBar().sectionAt`、`subagentStatusRowAt`、`subagentPreviewAt`、`onStatusBar`/`onBottomStatusArea`、`pointerOverStatusPanel`、`pointerOverSubagentDrawer` 全部调用 `bottomChromeLayout()` 取几何（不是各自推算）。
- 测试镜像 `frameassembly_test.go` 的 `frameAssemblyRows` **不再复制公式**：从 `layout` 加各组件的实际渲染行数独立计数（transcript 视口 + spinner + overlay + queue + chips + composer + 预览行 + 子 agent 状态行 + 常驻状态栏 + classic 抽屉），并断言 `layout.totalRows() == 预览实际行数 + 底部实际行数`、`装配行数 == height`（或显式归入上述 fullscreen-composer 极小终端类 / otherFixed 超限类）、末行归属正确。

**行格式**（宽度自适应，使用 `ui.Width`/`TruncateToWidth`，不拆 CJK/emoji）：

```
⠋ 1/3 调研认证模块 · Editing internal/auth.go · 00:42 · ↓12,480
⠙ 2/3 修复重试测试 · Running bash go test ./internal/runtime/... · 01:07 · ↓31,200
```

- 前缀：当前选中/预览目标行用 `❯`/高亮底色；其余行使用 spinner 帧（复用 frame clock 当前帧；`m.spinner` 不可用时用静态 `⏺`）。序号 `i/total`（全局）。溢出摘要行 `… 还有 N 个运行中`（不可点击，样式 dim）。
- **空闲时的 spinner 帧（O-5）**：`spinnerTickMsg` 中 `m.spinner.advance()` 的条件改为 `m.running || m.subagents.active() > 0`（即后台子 agent 无前景运行时也推进帧），避免状态抽屉所有行停在同一个静止字形；frame clock 的停机条件不变（`!running && active==0 && !inspectorNeedsClock()`）。
- 描述：`Description`；为空时回退到 `program/agent` 或 id（`job-1` / tool call id）。活动：`Activity`；若 metadata 最后有 `latestDetail()` 则拼成 `Editing internal/auth.go`（沿用 `subagentRow.latestDetail` 规则）；`sanitizeRowText` 单行化。耗时：`StartedAt` 与 `now` 实时计算（`mm:ss`，≥1h `h:mm:ss`）。token：`Tokens` 显示 `↓12,480`（未知省略）。
- 选中/预览行高亮；鼠标悬停无关。

**数据来源**：继续使用 `subagentProgressMsg`（来自 `SubAgentProgressEvent`）与 frame clock 上的 `refreshLiveChildren()`（`SubAgentsSnapshot`）更新 `subagentPanel` 的 metadata 行；所有移除路径（`subagentDoneMsg`、`refreshLiveChildren` retire、`applyToolEnd` 的非迁移路径、`retireUnregisteredRows`）统一走 `onSubagentRetired(id, reason)`（§8.4）。

**进程隔离（m-2）**：`applyToolStart` 对 `name == "task"` 且 `input["isolation"]`（字符串，去空白 EqualFold）== `"process"` 的调用**不创建状态行**；也不通知检查器。若后续 remote/配置面使得未写明 isolation 的 task 实际走 process（无 registry 条目无事件），由「启动宽限 5s 后降级」处理（§8.3 错误矩阵）。

### 8.2 检查器状态机与请求生命周期（M-2）

新增 `internal/cli/tui/subagentinspect.go`（包级常量：`startupGrace = 5 * time.Second`、`transcriptRequestTimeout = 10 * time.Second`、`transcriptFinalTimeout = 10 * time.Second`、`releaseTimeout = 5 * time.Second`（Release 命令的整段 ctx 超时，K10-4）、`maxCachedBlockRows = 2048`、`rowCacheBudgetRows = 8192`、`renderChunkBytes = 16 << 10`、`maxRowIndexEntries = 4096`、`viewMemoryBudget = 8 << 20`、`viewSpoolQuota = 32 << 20`、`viewMaxBlockBytes = 8 << 20`、`viewsMaxDisk = 5 * viewSpoolQuota`（=160 MiB：4 个已提交 + 至多 1 个全局 pending 各 32 MiB；N-6/N4-5）、`indexBatchBlocks = 8`、`indexBatchBytes = 2 << 20`（异步索引每批正文合计上限；单块正文 > 2 MiB 时该块单独成批，故实际上界 `indexBatchCap = max(indexBatchBytes, 单块正文 ≤ viewMaxBlockBytes)`，K6-8/N6-6/K7-1））：

```go
type subagentInspectorMode int

const (
    inspectorNone subagentInspectorMode = iota
    inspectorPreview
    inspectorFullscreen
)

type transcriptRequestKind int

const (
    transcriptPoll transcriptRequestKind = iota
    transcriptPage
    transcriptFinal
)

// transcriptRequest 是一次在途请求的完整身份。旧请求的迟到响应只能释放它自己，
// 绝不能清除新请求的 current，也不能覆盖更新后的元信息。
type transcriptRequest struct {
    id         uint64 // 全局自增 reqID
    sessionID  string // 请求所属会话 ID（发起时由 m.currentSessionID() 捕获；传给 h.SubAgentTranscript 的显式 sid；K9-2 / N9-1）
    sessionGen uint64 // 会话代次（swapToSession 递增）
    targetGen  uint64 // 目标代次（打开/切换目标/迁移递增）
    targetID   string
    kind       transcriptRequestKind
    cursor     string // 仅 kind==transcriptPage：本请求携带的游标（必须等于 pending.expectedCur）
    cancel     context.CancelFunc
}

type subagentInspector struct {
    mode       subagentInspectorMode
    targetID   string
    targetGen  uint64
    sessionGen uint64
    watchID    string // 本次检查器会话的查看者标识（首次进入预览/全屏生成一次；只有 reset/swapToSession 换新）

    current *transcriptRequest // 同一时刻至多一个在途请求

    nextTry      time.Time // 普通轮询/页重试退避
    finalAt      time.Time // 最终拉取截止（5s）
    finalPending bool      // 目标已结束，等待最终拉取（含其续页）完成/超时
    frozen       bool      // 全屏目标已结束且最终拉取完成/失败：停止轮询
    ended        bool      // 目标已从状态抽屉移除（retired）
    terminalErr  string    // 终止错误提示（unsupported/forbidden/too large/invalid params/desync）；粘性
    unsupported  bool      // 旧 host 一次性探测结果（sessionGen 重置）
    pinSeq       uint64    // 本 watchID 的单调请求序号（每次发请求 +1；Release 携带自身序号；R5-8/N5-4）
    starting     time.Time // 首次请求 not-found 的启动宽限起点（零值=未开始；必须按 §8.3 清除）

    views     map[string]*subagentTranscriptView // 被查看过的目标；LRU 4
    viewOrder []string
    window    lineWindow // 全屏当前目标的视口窗口（见 §8.8）；关闭/切换时释放
    follow    bool       // 全屏自动跟随尾部（默认 true）
    errMsg    string     // 可重试错误展示
    retry     int        // 退避档位 0/1/2
    pinned    bool       // 最近响应是否成功 pin（false 时 header 标注「未固定最终内容」）
    renders   int        // 测试探针：块渲染次数（negative control 用）
    memoryBudget int     // 测试 seam：viewStore 的 RAM 预算（0 = 默认 8 MiB）
    spoolQuota   int     // 测试 seam：viewStore 的磁盘配额（0 = 默认 32 MiB）
    spoolDir     string  // 测试 seam：viewStore 临时目录（"" = os.TempDir()）
}

type subagentTranscriptView struct {
    id         string
    instance   uint64 // 视图所属 digest 实例号（0=从未完整同步）
    rev        uint64
    meta       transcriptMeta // desc/activity/tokens/startedAt/done
    store      *viewStore     // 提交的块正文存储（RAM 预算 + 本地临时文件溢出，见 §8.3/§8.8）
    bySeq      map[int]int    // seq → 逻辑下标（元数据索引，O(#blocks)）
    order      []int          // 按 seq 升序（块顺序稳定）
    pending    *viewPending   // 多页全量同步的累积器（仅 Resync 多页时存在）
    ready      bool           // 是否已至少完成一次完整提交
    rows       rowIndex       // 全局行坐标：每块行数（含间距）+ 稀疏前缀和；见 §8.8
    chunks     map[int]*chunkIndex // 大块稀疏分段行数（仅 tooBig 块）；见 §8.8
    indexing   map[int]bool        // 异步行索引在途的块（K6-10 / N6-O6；完成或丢弃后清除；resync/commit/关闭清空；K7-3/N7-4）
    cache      map[int]cachedBlockRender
    resyncs    int // 连续重同步次数（>=3 → terminalErr desync）
}

// blockSet 是一批块的存储接口：合并算法只通过它读写块，因此单测可用内存 map 适配器，
// 运行期用带内存预算与临时文件溢出的 viewStore（R3-M6）。
type blockSet interface {
    Get(seq int) (agentcore.SubAgentTranscriptBlock, bool)
    Set(b agentcore.SubAgentTranscriptBlock)
    SeqOrder() []int
}

// storedBlock 是 viewStore 中一个块的元数据 + 正文位置（RAM 或临时文件偏移）。
type storedBlock struct {
    meta    viewBlockMeta
    body    *agentcore.SubAgentTranscriptBlock // 驻留 RAM 时存正文（只取四个正文字段）；溢出到文件后为 nil
    off     int64                              // 临时文件记录偏移（body==nil 且 bodyValid 时有效）
    size    int                                // 当前存活记录字节数（liveBytes 成分；DiskBytes = liveBytes+deadBytes）
    lastUse uint64                             // LRU 访问序号
    spilledRev uint64                          // 当前临时文件记录对应的块 rev（内容未变判断用，K6-4/N6-4）
}

// viewStore 是一个视图（已提交或 pending）的块存储：驻留正文受 memBudget 约束（默认
// viewMemoryBudget=8 MiB），超出时把最久未用的块正文整块追加到临时文件并释放内存，
// 读取时按需读回（最久未用者再次溢出）。**记录可回收（N4-3 / R5-1 / N5-1 修复）**：
// 临时文件只追加，被替换/再次溢出的旧记录计入 deadBytes；物理文件大小 = liveBytes +
// deadBytes（DiskBytes() 返回物理文件大小，配额与 viewsMaxDisk 都按它计）。**压缩触发
// 由死字节驱动**：写新记录前若 liveBytes + newSize > spoolQuota，或 deadBytes >
// max(spoolQuota/4, 64 KiB)，或 liveBytes + deadBytes + newSize > spoolQuota，则先
// compact()（只把仍存活的记录重写到新临时文件、在 rename 之前关闭当前 handle、原子
// 替换并重新打开、重置所有 off/deadBytes），压缩后仍 liveBytes + newSize > spoolQuota
// 才本地省略。**重溢出内容未变时复用旧记录**：storedBlock 记录 `spilledRev`（写下该记录时的块 `rev`）；若当前 `meta.rev == spilledRev`（块 `rev` 单调，相等即内容未变）且四字段长度一致，保留原 off/size 不再追加（不产生死字节）；内容变化（`rev` 不同）才追加新记录并产生死字节。单块正文 > viewMaxBlockBytes 或存活正文本身 > spoolQuota
// 时该块在本地副本置 omitted=true, bodyValid=false + 原因（诚实占位，永不进 Known）。
// 所有方法由 TUI 单 goroutine 调用，无需加锁（tea.Cmd 绝不访问 viewStore，见 §8.8）。
// 临时文件 0600，创建于 dir（默认 os.TempDir()，测试注入 t.TempDir()）；Close 关闭并
// 删除文件。
type viewStore struct {
    dir        string
    memBudget  int
    spoolQuota int
    entries    map[int]*storedBlock
    order      []int // 按 seq 升序
    memBytes   int
    file       *os.File
    path       string // 当前临时文件路径（compact 用 rename 替换）
    liveBytes  int    // 存活记录字节数（各 storedBlock.size 之和）
    deadBytes  int    // 文件内已失效记录字节数（待压缩回收）
    useSeq     uint64
    probe      *storeProbe // 可选测试探针（生产为 nil）
}

// storeProbe 是 viewStore 的可选测试探针。
type storeProbe struct {
    sets, gets, spills, compactions int
    peakMem, peakDisk               int
    spillBytes                      int
    indexAliasBytes                 int // 异步索引命令在途时被别名 pin 住的正文（测试探针，N8-O4）
}

func newViewStore(dir string, memBudget, spoolQuota int) *viewStore
func (s *viewStore) Get(seq int) (agentcore.SubAgentTranscriptBlock, bool) // 读回：RAM 直接返回；溢出则读文件记录并置入 RAM（超预算时先溢出最久未用的另一块）
func (s *viewStore) Set(b agentcore.SubAgentTranscriptBlock)              // 写入/替换正文；超预算立即 spillUntil(memBudget)
func (s *viewStore) SeqOrder() []int
func (s *viewStore) Meta(seq int) (viewBlockMeta, bool)                   // 只读元数据，不读正文
func (s *viewStore) Len() int
func (s *viewStore) MemBytes() int  // 当前驻留正文字节（≤ memBudget，除非正在读取/渲染单块）
func (s *viewStore) DiskBytes() int // **物理文件大小** = liveBytes + deadBytes（配额与 viewsMaxDisk 按它计；Close 后 0）
func (s *viewStore) LiveBytes() int // 存活记录字节数
func (s *viewStore) DeadBytes() int // 文件内失效记录字节数
func (s *viewStore) SpillUntil(budget int) // 按 lastUse 最旧优先整块溢出，直到 memBytes <= budget 或无可溢出块
func (s *viewStore) compact() error // 把仍存活的记录重写到新临时文件：关闭当前 handle → 原子 rename 替换 → 重新打开；重置所有 off/deadBytes
func (s *viewStore) Iterate(fn func(meta viewBlockMeta)) // 不需要正文的遍历（行数索引/渲染窗口定位用）
func (s *viewStore) Close() // 关闭并删除临时文件；entries 清空

// mergeBlocks 以 blockSet 为目标执行 §6.5 的字段合并；失败时尽量不改已有块（先校验再写）。
// 唯一签名（N4-9：删除 §8.3 中过时的另一份声明）。
func mergeBlocks(dst blockSet, blocks []agentcore.SubAgentTranscriptBlock) (touched []int, out mergeOutcome)

// knownVersions 构造轮询的 Known（N-5/N4-4 修复）：按 order 取最后 ≤ SubAgentTranscriptKnownMax(16)
// 个 **bodyValid==true**（非本地 omitted、正文已写/有效）的块，用 viewBlockMeta 的逐字段长度
// （textLen/argsLen/resultLen/diffLen）填 SubAgentBlockVersion；本地 omitted 的块不进 Known，
// 服务端因此以完整替换（Start=0, Present=true）重发其正文。若某块本地副本已 omitted 却仍收到
// Start>0（不应发生），mergeBlocks 对本地 bodyValid==false 的块视为替换而非失败（N-5）。
func (v *subagentTranscriptView) knownVersions() []agentcore.SubAgentBlockVersion

// viewPending 全局至多一个（N-6/N4-5：同一时刻只有当前目标可分页）；spool 独立计入 viewsMaxDisk。
// discardPending(view) 是唯一丢弃入口：若 view.pending != nil，关闭并删除其 store（Close），置 nil。
func discardPending(view *subagentTranscriptView)

// lineWindow 是全屏查看器的有界行窗口（§8.8）：只保留视口附近的行。
type lineWindow struct {
    offset int      // 顶部全局行号
    rows   []string // 当前缓存的行 [offset-margin, offset+viewport+margin)，不含 margin 外
    margin int      // 前后余量行数（= viewport）
    total  int      // 全局总行数（异步索引未完成时为已计数的下界，footer 显示 … / …）
    valid  bool
}
func (w *lineWindow) clear()

// rowIndex 是 view 级全局行坐标：每块的行数（含块后间距）+ 每 blockPrefixStride(64)
// 块的前缀和，用来把全局行号映射到 (blockIdx, localRow)。
type rowIndex struct {
    blockRows []int // 与 view.order 对齐
    prefix    []int // 每 64 块一个前缀和检查点
}

// chunkIndex 是大块的稀疏分段行数：段 ≤ renderChunkBytes 源字节，切在 wrap 行边界；
// 段数超 maxRowIndexEntries 时按 k 段一个检查点稀疏化（k 自动加倍）。
type chunkIndex struct {
    chunkRows []int // 每段行数（稀疏时仅保留检查点段的累计值）
    prefix    []int
    stride    int
    chunks    int
}

type viewBlockMeta struct {
    seq        int
    rev        uint64
    flags      agentcore.SubAgentTranscriptBlock // 只取标志/元数据；四个正文字段为空且 Present=false
    byteLen    int                               // 正文总字节（Text+Args+Result+Diff）
    textLen    int                               // 四字段字节长度（N-5/N4-4：knownVersions 需要逐字段长度，不读正文）
    argsLen    int
    resultLen  int
    diffLen    int
    bodyValid  bool                              // 本地正文是否有效（false = 本地 omitted 或尚未写入）
    omitted    bool                              // 本地存储超限时的诚实占位
    omittedReason string
}

type viewPending struct {
    fromFinal   bool   // 本 pending 由 transcriptFinal 发起（完成时按最终快照冻结）
    targetID    string // = 请求目标；续页 snapshot ID 必须匹配
    instance    uint64
    rev         uint64
    meta        transcriptMeta // desc/activity/tokens/startedAt/done
    done        bool
    store       *viewStore     // 本 pending 累积的块正文（与 committed view 同一内存/磁盘预算；提交时整体采纳，不复制）
    expectedCur string         // 下一页必须回传的游标（只接受匹配它的 transcriptPage 响应）
    pages       int
}

type cachedBlockRender struct {
    rev, width int
    done       bool
    more       bool
    omitted    bool
    liveCapped bool
    rows       []string // 仅当 len(rows) <= maxCachedBlockRows 且随行列总量预算允许时缓存整块；否则为空
    tooBig     bool     // 使用 index 的行索引（稀疏检查点，见 §8.8）
}
```

**请求与响应类型**（`msgs.go`）：

```go
type subagentTranscriptMsg struct {
    req      transcriptRequest // 发出时的身份快照（含 reqID）
    snap     agentcore.SubAgentTranscriptSnapshot
    err      error
}

// 当前会话 ID（Update goroutine 同步调用 m.snapshot().Session.ID；nil host → ""）。请求构造与
// closeInspector/retire 自动关闭等 Release 调用点都用它；会话切换用切换前捕获的 oldSID。
func (m Model) currentSessionID() string
func (m Model) fetchSubAgentTranscript(req transcriptRequest, q agentcore.SubAgentTranscriptQuery) tea.Cmd
// 释放 pin：fire-and-forget，无回复消息（失败不重试，TTL 自然回收）；只发 Release=true, Pin=false，
// PinSeq 由调用方传入（= ++inspector.pinSeq）；wire 的 id 填 targetID（N7-2：为空则不发）；
// 显式 sid 命中捕获时的会话（K9-2 / N9-1）；闭包只捕获值（sid/host/参数），不读 Model 状态。
// ctx 在闭包内以 context.WithTimeout(context.Background(), releaseTimeout=5s) 创建并 defer cancel，
// 覆盖整个命令（含 hostremote lease 重试的两次尝试，lease 重试复用同一 sid 与同一 ctx，不另给
// 第二次超时）；超时/取消/错误一律丢弃，迟到的响应不会产生消息（K10-4）。
func (m Model) releaseSubAgentPin(sid, targetID, watchID string, pinSeq uint64) tea.Cmd
// 只释放该 watchID 的 pin 与快照；targetID 仅作 wire id；sid 为空或 host 不支持转录能力则返回 nil；
// 调用 tl.SubAgentTranscript(ctx, sid, targetID, {Release:true, Pin:false, WatchID, PinSeq})，
// 错误一律丢弃（fire-and-forget；旧会话已关闭 → NOT_FOUND 被丢弃，pin 随 TTL 回收）。
// 唯一发送点（OBS-6 / N10-OBS-2）：closeInspector（覆盖 §8.4 预览关闭/自动关闭、§8.7 预览 Esc 的描述）
// 与 swapToSession（见规则 7）；§8.4/§8.7/§11.3 中出现的 releaseSubAgentPin(...) 是这两处调用的
// 文字描述，不是另一个独立调用点（否则同一流程会发两次，违反「每个流程 ≤ 1 次」）。
```

**Release cmd 的投递契约（K10-3 / N10-2）**：`tea.Cmd` 只有被 `Update`/`handleKey` 的返回值交给 bubbletea 才会执行；**只调用构造函数并丢弃返回值等于零次发送**。因此签名写死为返回 `tea.Cmd`：`swapToSession(oldSID string, res agenthost.SessionResult) (Model, tea.Cmd)`、`closeInspector(reason) tea.Cmd`、`onSubagentRetired(id string, reason retireReason) tea.Cmd`、`applyToolEnd(id string, ok bool, result string, details any) tea.Cmd`、`retireUnregisteredRows() tea.Cmd`、`refreshLiveChildren() (bool, tea.Cmd)`。所有调用方（`newSession`、`resumeSession`、`Update` 的 `toolEndMsg`/`subagentDoneMsg`/`runEndMsg`/`spinnerTickMsg`、`resync.go` 的 apply 序列）必须把返回的非 nil cmd 以 `tea.Batch(existingCmd, releaseCmd)` 并入返回值；`tea.Batch` 忽略 nil 项且只在全部为 nil 时返回 nil（已核实 `charm.land/bubbletea/v2` 的 `compactCmds`），因此 `newSession`/`resumeSession` 返回 `tea.Batch(swapCmd, m.input.Focus())`。`closeInspector` 返回 nil（未打开或无需释放）时不影响调用方的其它 cmd。**负面控制测试**：只调用 `swapToSession` 而不执行其返回 cmd → 断言零次 Release RPC（防空转假绿）。

- `fetch(req transcriptRequest, q)`：**先取 `sid = m.currentSessionID()` 并写入 `req.sessionID`**（请求身份快照的一部分；构造 `transcriptRequest` 时就应已填好），闭包只捕获 `(host 接口值, sid, req, q, timeout)` 的**值快照**——host 满足 `agenthost.SubAgentTranscriptHost` 时调用 `tl.SubAgentTranscript(ctx, sid, req.targetID, q)`；不满足（旧 host/fake）则返回 `ErrTranscriptUnsupported`（不发起 RPC）。闭包不读 `Model` 状态，因此 `tea.Cmd` 在新会话开始后才执行也仍以捕获的 `sid` 寻址原会话（K9-2 / N9-1）。
- `fetch` 用 `ctx, cancel := context.WithTimeout(context.Background(), timeout)`：普通请求 `timeout = transcriptRequestTimeout(10s)`；`transcriptFinal` 与其 `transcriptPage` 取 `min(transcriptFinalTimeout(10s), max(0, time.Until(finalAt)))`，**不设 1s 下限**（R3-m3：`finalAt` 前 100ms 只会得到 100ms；`time.Until(finalAt) <= 0` 时调度器在发起前直接冻结，见规则 5 第 1 步）。`req.cancel` 即该 cancel。
- **取消范围（R3-M5 的诚实声明；R5-4 措辞修复）**：本地 host 直连时 `req.cancel()` 会真正中止 `runtime.SubAgentJobs.Transcript` 的读与 spool 读取；**远程（hostremote/RPC）时取消只停止本地等待并让迟到响应按 reqID 丢弃，不传播到服务端**（传输层以 `context.Background()` 执行会话工作，§7.4）。服务端工作量被独立界定（与 §7.4 一致）：`Unchanged` 零读取；游标续页只读与当前页相交的块记录；delta 只读变更块（预算不足则不读直接升级）；全量同步流式冻结一次（O(总大小) I/O，常驻 ≤ 一页载荷 + 一个块记录）；非游标请求受每注册表并发槽 `SubAgentTranscriptSlots=2` 限制，被放弃的远程请求最多占用一个槽直到其冻结结束（冻结循环每块检查 `ctx.Err()`）；TUI 同时至多一个在途请求。测试分别断言本地取消中止读并迅速释放槽、远程取消立即返回且迟到响应被丢弃（不声称远程中止服务端读）。
- `WatchID`（R3 N-2 修复）：**检查器会话级、跨目标切换与预览↔全屏稳定**。`watchID` 在首次进入预览/全屏时为运行期生成一次 `fmt.Sprintf("tui-%d-%d", os.Getpid(), atomicSeq)`；只有 `resetSubagentInspector()`（`swapToSession`/host close）才换新。切换目标（Tab、↑/↓、点击、jobId 迁移）**复用同一 watchID**，pin 按 §6.3 第 1 步原子移动到新目标，旧目标分页快照被删除；因此 Tab 循环 9 个目标不会消耗 9 个 pin 槽，预览↔全屏切换不会使在途游标失效。所有 poll/page/final 携带 `Pin=true, WatchID, PinSeq`；`PinSeq` 是本 watchID 的单调请求序号（每次发出请求 `pinSeq++` 并填入；`resetSubagentInspector` 清零；R5-8/N5-4）。**Release 调用点（唯一定义，§6.4/§8.4/§8.7 均指向此处；N7-6 / K9-1 / N9-2 修复）**：**唯一发送者是以下两类调用点**——① `closeInspector(reason)`（返回 Release cmd；覆盖 §8.4 预览关闭/自动关闭与 §8.7 预览 Esc；`sid = m.currentSessionID()`）；② `swapToSession` 在清状态**之前**构造一次并**返回**（`sid = oldSID`，由 `newSession`/`resumeSession` 在调用 `m.h.NewSession`/`Resume` **之前**从 `m.snapshot().Session.ID` 捕获并传入；K9-2 / N9-1；K10-3 / N10-2）。§8.4/§8.7/§11.3 正文里出现的 `releaseSubAgentPin(...)` 是这两处**调用的描述**，不是第三个调用点（N10-OBS-2）。`resetSubagentInspector()` **自身永不发 Release**；host close/`ErrClosed` 路径**不发 Release**（host 已关闭，请求无处送达；pin/快照随会话销毁与 `SubAgentPinTTL` 回收）——§8.3/§8.4/§12.1 的同句必须与此一致。**每个流程至多一次 Release**：`swapToSession` 发一次且随后调用的 `resetSubagentInspector` 不再另发；预览 Esc 到存活目标回全屏不释放（§8.8）；关闭检查器只发一次。**会话亲和（K9-2 / N9-1 的诚实可执行契约）**：`releaseSubAgentPin(sid, …)` 的 `sid` 是**显式参数**（不是从 host 现读）——`hostremote.Host` 在 `NewSession`/`Resume` 时已就地改写内部 `sessionID`，运行期再读会落到新会话；`SubAgentTranscriptHost.SubAgentTranscript(ctx, sessionID, id, q)` 因此**显式携带 sessionID**（§7.1/§7.5），远程实现据此寻址旧会话（旧会话 detach 后仍可被 `sessionForRead` 解析），本地实现忽略它（同一 jobs 注册表跨会话存活）。`tea.Cmd` 闭包只捕获 `(host 接口值, sid, targetID, watchID, pinSeq)` 的**值快照**，不读 `Model` 状态；`sid == ""` 或 host 不支持转录能力时返回空命令；旧会话已关闭/不可达时服务端 NOT_FOUND/FORBIDDEN 被丢弃（fire-and-forget，pin 随 TTL 回收，无泄漏）。Release 请求的 wire `id` 取 `targetID`（`targetID == ""` 时不发；N7-2 修复）。**不变量（N7-1）：`pinSeq` 只在 `watchID` 换新时归零**——同一 `watchID` 内序号单调不减；`closeInspector`/退出全屏/关闭预览发 Release 之后**保留 `watchID` 与 `pinSeq`**（不重置），只有 `resetSubagentInspector`/`swapToSession` 同时换新 `watchID` 并清零 `pinSeq`。因此「观看 A 到结束 → Esc → 点开 B」时新会话首请求 `PinSeq = N+1 > releasedAt[W].seq`，正常获得 pin。`Release=true, Pin=false, PinSeq=seq`；只清 pin 与快照，**绝不动 spool**（§6.2/§6.4）。

**并发与优先级规则**

1. 同一时刻至多一个 `m.inspector.current` 请求（poll/page/final 任一）。
2. **目标切换**（点击另一行、预览 ↑/↓、全屏 Tab/Shift+Tab、jobId 迁移，或打开预览/进入全屏时目标与当前 `targetID` 不同）：立即 `targetGen++`；若 `current != nil` 则 `current.cancel()` 并清 `current`；**`discardPending(oldView)`**（关闭并删除旧目标 pending 的临时文件；新目标从已提交视图或 Rev=0 开始）；重试/错误/starting 清空；立即发起新请求（`reqID++`，记录 `targetGen/sessionGen`）。新目标的 pin 由下一次请求的 `Pin=true, WatchID` 更新（pin 按 WatchID 只有一个目标，旧目标的保护随之转移并删除其旧分页快照）。**watchID 不变**。
   - **模式切换不算目标切换（N-8 修复）**：同一 `targetID` 上预览↔全屏（`Enter`、点击预览、`Esc` 回预览）**不**递增 `targetGen`、不取消 `current`、不丢弃 `pending`；只重算布局与 `lineWindow`（全屏保留当前 `offset`/`follow`）。测试：多页 pending 在途时进入/退出全屏，`pending.pages` 继续增长、无请求被取消。
3. **最终拉取抢占（修正 N-1/N-2）**：`onSubagentRetired(targetID, retireObserved|retireLaunchFail)` 且模式为全屏时：
   - 若 `pending != nil && pending.fromFinal`：正在做最终分页 → **不打断**；只置 `finalPending=true, ended=true, finalAt` 保持原值或 `now+5s`。
   - 若 `pending != nil && !pending.fromFinal`（正在做普通全量分页）：**`discardPending(view)`**（关闭并删除 pending store，不提交半截快照，保留旧 committed view），置 `finalPending=true, ended=true, finalAt=now+5s`；若 `current` 是 page → 取消；清 `current`；立即发起 `transcriptFinal`（`Rev/Instance/Known` 取 committed view；未 ready 则 Rev=0、Instance=0）。
   - 若 `current` 是普通 poll → 取消并立即发起 `transcriptFinal`；若已是 final → 不重复。
   - `transcriptFinal` 自己可能返回多页：首页 `HasMore=true` 时建立 `pending{fromFinal:true}`，`transcriptPage` 续页直到最后一页才冻结（`Done+HasMore` 绝不提前冻结，Kimi N-2）。
   - 最终拉取失败：可重试错误在 `finalAt` 内重试（0.5s 退避）；`finalAt` 到达仍未完成 → 取消在途、丢弃 pending、`frozen=true, finalPending=false`，header/footer 标「已结束（最终内容可能不完整：超时）」。终止错误同理立即冻结并标注错误原因。
   - **`retireSweep` 且目标从未 `liveSeen`**：不进入本规则（不触发最终拉取、不冻结），见 §8.4。
4. **分页续页（修正 N-1）**：当 `pending != nil` 时，**调度只允许两种请求**：`transcriptPage`（游标 = `pending.expectedCur`，`PageBytes=0`——页预算固定于快照创建时，`Pin=true, WatchID`）或（若 `finalPending` 且 pending 为由 final 产生且已失败重试）等待重试同一页游标。**绝不**在 `pending != nil` 时调度无游标的 poll/final。页请求失败：保留 `pending` 与游标，`nextTry = now + backoff[retry]`，之后重试同一游标；`ErrTranscriptCursorExpired` 在 pending 中即按游标过期处理（`bumpResync`）。
5. **普通轮询**：`inspectorCheckTick()`（每个 `spinnerTickMsg` 调用）按以下**严格顺序**决策（至多发起一个请求）：
   1. 清理：`starting` 非零且 `now >= starting.Add(startupGrace)` → 终止错误态（`starting=0`，`terminalErr="子 agent 尚未注册或已不可用"`）；`finalPending && now >= finalAt` → 冻结不完整（见规则 3）。
   2. 若 `mode == none` 或 `terminalErr != ""` 或 `frozen`（且 `!finalPending`）→ 不请求。
   3. 若 `current != nil` → 不请求。
   4. 若 `now < nextTry` → 不请求。
   5. 若 `pending != nil` → 发起 `transcriptPage`（游标 = `pending.expectedCur`，`kind=transcriptPage`，`req.cursor=pending.expectedCur`）。
   6. 否则若 `finalPending`：若 `now >= finalAt` 已在第 1 步冻结；否则发起 `transcriptFinal`（`timeout = min(10s, max(0, time.Until(finalAt)))`）。
   7. 否则 → 发起 `transcriptPoll`（`Rev=view.rev（仅 ready 且 instance 匹配时非 0）、Instance=view.instance、Known=view.knownVersions()（N-5：仅 bodyValid 的最后 ≤16 块，逐字段长度取自 viewBlockMeta，绝不读正文）、Pin=true、WatchID`）。
   无新变化时 `Unchanged=true`，不重渲染。
6. **帧时钟存活条件（M-2）**：`ensureFrameClock()` 条件 = `m.spinner.running || m.subagents.active() > 0 || m.inspectorNeedsClock()`；`inspectorNeedsClock()` 为 true 当且仅当：
   - 检查器打开（`mode != none`）且 `terminalErr == ""` 且 `!inspectorFrameComplete()`（`inspectorFrameComplete` = `frozen && !finalPending`）；或
   - `current != nil`；或
   - `finalPending`；或
   - `pending != nil`；或
   - `!starting.IsZero() && now.Before(starting.Add(startupGrace))`。
   `spinnerTickMsg` 处理顺序：先 `refreshLiveChildren()`，再 `inspectorCheckTick()`，然后决定是否继续 tick（停止条件 = 不 running 且无 active 且 `!inspectorNeedsClock()`）。**`starting` 的清除点**（修正 n-8）：首次成功响应（含 Unchanged/delta/末页）、宽限到期、任何终止错误、目标切换、`resetSubagentInspector`、`closeInspector`。已冻结且无 active 子 agent 时时钟自然停止，无定时器泄漏。
7. **会话切换 `swapToSession`**（M-8；K9-1/K9-2/N9-1 修复）：**调用方在调 host 前先捕获旧会话 id**——`newSession`/`resumeSession` 在 `m.h.NewSession`/`m.h.Resume` **之前**执行 `oldSID := m.currentSessionID()`，把 `oldSID` 传入 `m.swapToSession(oldSID, res)`（新签名 `func (m Model) swapToSession(oldSID string, res agenthost.SessionResult) (Model, tea.Cmd)`；`internal/cli/tui/new.go`、`resume.go` 同步修改）。`swapToSession` 在**清状态之前**构造唯一一次 Release：`rel := releaseSubAgentPin(oldSID, inspector.targetID, oldWatchID, ++inspector.pinSeq)`（`oldWatchID = m.inspector.watchID`，若为空或 `targetID==""` 则 `rel == nil`；显式 `oldSID` 使远程 Release 命中旧会话，见 §8.2），并在返回 `return m, rel`。**调用方必须把该 cmd 交给 bubbletea**：`newSession`/`resumeSession` 在 `m, rel := m.swapToSession(oldSID, res)` 之后 `return m, tea.Batch(rel, m.input.Focus())`（`tea.Batch` 自动跳过 nil；`rel == nil && rcmd == nil` 时等价于只返回 `m.input.Focus()`，K10-3 / N10-2 / K11-OBS-3）。随后递增 `sessionGen`；取消 `current`；调用 `resetSubagentInspector()`（**自身不发 Release**）。**本流程只发这一次 Release**（OBS-6）。重置 `m.subagents = subagentPanel{}`、`m.liveSeen = nil`、`m.everLive = nil`、检查器全部状态（含 views/store 文件/索引/window/unsupported/starting/finalPending/pending/pinned，新 watchID 在下次进入检查器时生成）；随后**立即 `_, rcmd := m.refreshLiveChildren()`**（本地 host 的 `h.jobs` 跨 `/new`/`/resume` 存活，g13 契约）重新收养仍存活的 rows，并把 `rcmd` 与 `rel`/焦点一起 `tea.Batch`（通常 `rcmd == nil`）；`ensureFrameClock` 在 Update defer 重新武装。远程 host 每次 create/resume 都是独立 session/独立 jobs（`factory.NewSession`），新会话自然为空。`/reload` 不重建会话：保留 rows 与检查器，目标仍在则继续轮询。
8. **关闭/重置**（K9-1 / N9-2 修复——两者职责分开）：
   - **`closeInspector(reason) tea.Cmd`**（Esc 退出全屏且目标已结束、预览关闭、目标 retire 自动关闭；**返回** Release cmd，调用方必须交给 bubbletea，K10-3 / N10-2）：取消 `current`；对当前 view 调 **`discardPending(view)`**（关闭并删除 pending store）；**构造一次 Release 并作为返回值**：`rel := releaseSubAgentPin(m.currentSessionID(), targetID, watchID, ++inspector.pinSeq)`（**发 Release 后保留 `watchID` 与 `pinSeq`**，N7-1；未打开或 `targetID==""` 时 `rel == nil`）；释放 `window` 与所有行索引/块渲染缓存、**释放当前 view 的 `viewStore`（关闭并删除其临时文件）与 `indexing`/行索引/缓存；不论是否仍有其它 active 行——R5/N5-8 修复，删除 §8.3 旧的「可保留 store」许可；若仍有 active 行只保留元数据索引，重开按 `ready=false` 重新同步**；清错误/starting/retry、`frozen=false, finalPending=false, ended=false`、清选择；**不清 `m.everLive`**（行生命周期用，非检查器状态；只有 `swapToSession` 清）。
   - **`resetSubagentInspector()`**（`swapToSession`、host close/`ErrClosed`）：**自身永不发 Release**（唯一释放由 `swapToSession` 在调用前发一次；host close/`ErrClosed` 时 host 已关闭，不发）；取消 `current`、清空 `views`（关闭全部 store）、换新 `watchID` 并把 `pinSeq` 归零（下次进入时生成；**不变量：`pinSeq` 只随 `watchID` 换新归零**，N7-1）、清全部检查器状态（见 §8.4 重置入口）；**不清 `m.everLive`**。

**响应处理（nil 安全，修正 M-2/n-7，R3-m1）**：`Update` 收到 `subagentTranscriptMsg` 时按顺序：

```go
cur := m.inspector.current
if cur == nil ||
   msg.req.id != cur.id ||
   msg.req.sessionGen != m.inspector.sessionGen ||
   msg.req.targetGen != m.inspector.targetGen ||
   msg.req.targetID != m.inspector.targetID {
    return m, nil // 迟到/已取消/旧代次：丢弃，不触碰任何状态，不清 current
}
m.inspector.current = nil
```

- 先判定请求身份（含 `kind` 与 `cursor`：`transcriptPage` 必须等于 `pending.expectedCur`，否则丢弃）；`msg.err == nil` 时还要检查响应目标身份 `msg.snap.ID == msg.req.targetID`（R3-m1：任何不匹配的响应不安装、不改状态，按 `applyTranscriptResponse` 返回 `mergeResync` 走 `bumpResync`；协议违例连续 3 次 → 终止）。
- `msg.err == nil` → 按 §8.3 的 `applyTranscriptResponse(m, view, req, snap)` 应用（N4-9：显式传入 `m`，函数内只读 `m.inspector.finalPending/mode/spoolDir/memoryBudget/spoolQuota/now`，不隐式读全局；返回 `mergeOutcome` 与是否需 relayout/立即续页）；`msg.err != nil` → 按 §7.6 错误矩阵与 §8.3 处理；
- 应用后 `m.relayout()`；若预览/全屏打开则继续。

### 8.3 增量拉取、分页合并与错误处理

**查询构造**

- 首次（`view.instance == 0` 或 `!view.ready`）：`q.Rev = 0, q.Instance = 0, q.Known = nil, q.Cursor = "", q.Pin = true, q.WatchID = inspector.watchID, q.PinSeq = ++inspector.pinSeq, q.PageBytes = 0`。
- 普通轮询（`view.ready && view.instance != 0`）：`q.Rev = view.rev`；`q.Instance = view.instance`；`q.Known = view.knownVersions()`（最后至多 `agentcore.SubAgentTranscriptKnownMax` 块）；`q.Pin = true`；`q.WatchID`；`q.PinSeq = ++inspector.pinSeq`；`q.PageBytes = 0`（由 manager 默认/clamp；快照创建后其页预算固定于快照）。
- 续页：`q.Cursor = pending.expectedCur`；`q.Pin = true`；`q.WatchID`；`q.PinSeq = ++inspector.pinSeq`；其余忽略（`PageBytes` 由快照固定，服务端忽略，n-9）。
- 最终拉取：同普通轮询构造（含 `PinSeq = ++inspector.pinSeq`），`kind=transcriptFinal`；若 `view` 未 ready/instance 不匹配则 `Rev=0, Instance=0`。
- 释放：`Release=true, Pin=false, WatchID, PinSeq=++inspector.pinSeq`，wire 的 `sessionId` 取 `m.currentSessionID()`（`swapToSession` 取切换前捕获的 `oldSID`，K9-2 / N9-1）、wire `id` = `inspector.targetID`（`targetID == ""` 或不满足 `agenthost.SubAgentTranscriptHost` 时不发；N7-2）；服务端短路，§6.3 第 0 步；记录 `releasedAt[watchID].seq`，抑制序号 ≤ 它的迟到 `Pin=true`（年龄 < 5s 时）。

**合并算法**（纯函数，便于单测；`mergeBlocks` 的声明在 §8.2，本节给出合并规则与列表处理——N5-9）：

```go
type mergeOutcome int
const (
    mergeOK mergeOutcome = iota
    mergeResync   // 可重同步：视图已清空，下次必须 Rev=0
    mergeTerminal // 连续 >=3 次：终止错误 transcript desync
)

// mergeBlocks 的唯一声明见 §8.2（以 blockSet 为目标）；此处不再重复声明（N4-9）。
```

- 字段合并规则（§6.5）：`Start==0 && Present` → 替换；`Start==0 && !Present` → 保留旧值；`Start==len(existing)` → 追加；其它 `Start`（中间/乱序/越界/非 rune 边界）或未知 Seq 且 `Start>0` → `mergeResync`（**立即返回，不继续合并后续块**）。服务端保证切在 rune 边界；客户端防御性校验 `Start` 是合法 UTF-8 边界（`utf8.ValidString(existing)` 隐含，追加结果须 `utf8.ValidString`，否则 `mergeResync`）。
- 标志字段：每次出现块都采纳服务端权威值（`Failed/Done/ResultDone/Interrupted/ImageMime/ImageBytes/Tokens/Omitted/OmittedReason/LiveCapped/Rev`）。
- **唯一重同步入口 `bumpResync(view, reason, count bool)`（R3-m2 + N-10 修复，定义见 §6.5）**：清空 view、经 `discardPending(view)` 关闭 pending store、`view.store.Close()` 删除临时文件、重置 `rows/chunks/cache/indexing/instance/rev/ready`、清 `window`；若 `count` 则 `view.resyncs++` 且 `>=3` 返回 `mergeTerminal`，否则返回 `mergeResync` 并令 `nextTry = now`（立即全量同步，不计退避）。**协议违例**（目标/实例/元信息不符、不前进游标、非法 Start、未知块 Start>0、非 UTF-8、末页残留 `More/fieldMore`）调用 `bumpResync(view, reason, true)`；**`ErrTranscriptCursorExpired`** 调用 `bumpResync(view, "cursor expired", false)`（不计入终态阈值，N-10）。任何失败分支只调用一次并立即 `return`，不再做第二次计数或后续元信息更新。收到 `mergeTerminal` 的调用方立即 `settleTerminal("transcript desync")`（`terminalErr` 粘性，直到显式目标/会话重置）。

**`applyTranscriptResponse(m *Model, view *subagentTranscriptView, req transcriptRequest, snap agentcore.SubAgentTranscriptSnapshot) mergeOutcome`**（N4-9：`m` 显式传入，函数只读 `m.inspector.finalPending/mode/spoolDir/memoryBudget/spoolQuota/now`）

按 `req.kind` 与 `view.pending` 分派；不匹配一律丢弃并返回 `mergeOK`，不改任何状态：

0. **目标身份**：`snap.ID != req.targetID` → `return bumpResync(view, "response target mismatch", true)`（R3-m1）。
1. **`pending != nil`**：
   - **`snap.Unchanged == true` → 直接丢弃并返回 `mergeOK`**（保留 pending 与等待游标；n-4 修复，第一句，先于一切其它逻辑；`Unchanged` 绝不伴随 `HasMore`）。
   - 仅 `req.kind == transcriptPage && req.cursor == pending.expectedCur` 可进入；否则丢弃返回 `mergeOK`。
   - 续页身份校验（§6.5）：`snap.ID == pending.targetID && snap.Instance == pending.instance && snap.Rev == pending.rev && snap.Done == pending.done && sameMeta(snap, pending.meta)`；不符 → `return bumpResync(view, "continuation identity mismatch", true)`。
   - 把 `snap.Blocks` 合并进 `pending.store`（`mergeBlocks`）；失败 → `return bumpResync(view, "merge failed", true)`。
   - `snap.HasMore == true`：`snap.NextCursor` 必须非空且 `!= pending.expectedCur`（不前进违例）→ 否则 `return bumpResync(view, "bad next cursor", true)`；`pending.expectedCur = snap.NextCursor`；`pending.pages++`；不提交；由调度器继续发同游标 page 请求（立即，不受退避）；返回 `mergeOK`。
   - `snap.HasMore == false`（最后一页）：校验 `snap.NextCursor == ""` 且**所有块** `More==false` 且所有字段 `*More==false`（协议违例 → `return bumpResync(view, "incomplete final page", true)`）；然后**提交**：`view.commit(pending)`（关闭并删除旧 `view.store`，**采纳 `pending.store`**（不复制正文，内存/磁盘预算继续成立；计入 `viewsMaxDisk`，超限按 LRU 淘汰最旧 view）、设置 `instance/rev/meta/done/ready=true`、`resyncs=0`、清理 `rows/chunks/cache/indexing/window`、`pending=nil`）；`fromFinal := pending.fromFinal`；若 `fromFinal || (m.inspector.finalPending && pending.done)` → 完成最终拉取（§8.4）：`frozen=true, finalPending=false, ended=true, starting=0`。返回 `mergeOK`。
2. **`pending == nil`**：
   - **`snap.Unchanged == true`**（`req.kind != transcriptPage`）：要求 `view.ready && view.instance == snap.Instance && snap.Rev == view.rev`，否则 `return bumpResync(view, "unexpected unchanged", true)`；更新元信息（desc/activity/tokens/done/pinned；变化才重绘 header，不触碰 store）；`starting=0`；**若 `req.kind == transcriptFinal || m.inspector.finalPending`**（R3-M3 / MiniMax n-3 修复）：要求 `snap.Instance == view.instance && snap.Rev == view.rev && snap.Done` → 立即完成最终拉取：`frozen=true, finalPending=false, ended=true`；若 `snap.Done == false`（理论不应发生）→ 不冻结，保持 `finalPending=true` 按规则 3 继续（`nextTry` 回退重试）。返回 `mergeOK`。
   - `snap.HasMore == true`：必有 `snap.Resync == true` 且 `snap.NextCursor != ""`（否则协议违例 → `bumpResync(view, "bad page", true)`）。**严禁在此提交半截快照**（修正 Kimi N-1）：先 `discardPending(view)`（N-7），再创建 `pending{fromFinal: req.kind == transcriptFinal, targetID: snap.ID, instance: snap.Instance, rev: snap.Rev, meta: fromSnap(snap), done: snap.Done, expectedCur: snap.NextCursor, store: newViewStore(m.inspector.spoolDir, memBudget, spoolQuota)}`，把 `snap.Blocks` 合并进 `pending.store`（失败 → `discardPending(view)` 并 `bumpResync(view, "merge failed", true)`）；不修改 `view`（UI 继续显示旧内容/「加载中…」）；返回 `mergeOK`（调度器立即发页）。**`snap.Done=true && HasMore=true` 时不冻结、不清 finalPending**（Kimi N-2）。全局至多一个 pending（新 pending 先丢弃旧 pending），且 pending store 的磁盘计入 `viewsMaxDisk`（N-6/N4-5）。
   - `snap.HasMore == false`：
     - `snap.Resync == true`（或 `view.instance != snap.Instance` 或 `!view.ready`）：从空重建——新建 `viewStore`，`mergeBlocks` 写入（失败 → 关闭新 store 并 `bumpResync`）；成功则校验无任何 `More/fieldMore`（有则 `bumpResync`），`view.commitSingle(snap, newStore)`（关闭旧 store，采纳新 store，`pending=nil`，`ready=true`，`resyncs=0`）。
     - `snap.Resync == false`（单页 delta）：`mergeBlocks` 直接作用于现有 `view.store`（逐块 `Get`→合并→`Set`，超预算自动溢出；**对 `bodyValid==false` 的本地 omitted 块，任何 `Start>0` 或 `Present=false` 都按完整替换（`Start==0` 的期望值）处理而非失败**，N-5）；失败 → `return bumpResync(view, "delta merge failed", true)`；成功则更新 `view.meta`（含 `done`）与 `view.rev = snap.Rev`；`view.ready=true`、`view.resyncs=0`。
     - 最后：若 `snap.Done == true`：
       - 若 `req.kind == transcriptFinal` 或 `m.inspector.finalPending` → 完成最终拉取并冻结（§8.4）；
       - 否则若 `mode == inspectorFullscreen` 且 `!frozen` → 目标已在服务端结束（`Done` 只能由 `markDone` 产生，与 `SubAgentEndEvent` 是同一终态的两个信号）：`ended=true, finalPending=false, frozen=true`，header 显示「已结束」；**不重发 final**（防 O-4 两信号打架）；`onSubagentRetired` 之后到达时幂等返回。
3. **成功响应**：`starting=0`、`retry=0`、`errMsg=""`（任何成功响应，含 Unchanged）。
4. **渲染缓存与跟随**：被合并的块按新 `(rev,len(...,more,done,omitted,liveCapped))` 失效；未变块保留。全屏且 `follow` → 滚到底；`window` 重建（见 §8.8 有界策略）。

**错误处理（与 §7.6 对齐）**

- `ErrNoSuchSubAgent`：
  - 目标 id 仍在 `m.subagents.order` 且处于启动宽限内（`starting` 为零则置 `now`；`now < starting.Add(startupGrace)`）：保留「启动中…」占位，按普通退避重试。宽限到期由 `inspectorCheckTick` 置终止错误并清 `starting`。
  - 目标不在状态行（已退役且已从 retired 淘汰）：预览 → `closePreview`；全屏 → 冻结：`frozen=true, finalPending=false, ended=true`，保留最后一次成功快照，header/footer 标「已结束（最终内容可能不完整：子 agent 已不可用）」。
- `ErrTranscriptCursorExpired`：`discardPending(view)`；`return bumpResync(view, "cursor expired", false)`（N-10：不计入终态阈值；立即全量同步，不计退避）；清 `starting`。
- `ErrTranscriptUnsupported`：`settleTerminal("远端不支持子 agent 转录查询")`，`unsupported=true`（sessionGen 内不再请求）；保留常驻状态栏与状态抽屉；清 `starting`。
- `ErrTranscriptForbidden`：`settleTerminal("无权限查看该子 agent 转录（需要会话历史读取权限）")`；清 `starting`。
- `ErrTranscriptTooLarge`：`settleTerminal("转录片段超过协议帧上限")`，保留已到达内容；清 `starting`。
- `INVALID_PARAMS`（`WireError CodeInvalidParams`）：`settleTerminal("转录请求无效："+消息)`；不重试。
- `ErrClosed`：走 `resetSubagentInspector()`（**不发 Release**——host 已关闭，请求无处送达；释放并换新 `watchID`/`pinSeq`、清视图/缓存/选择；若仍有 active 行常驻状态栏与状态抽屉继续；K8-4 / K9-1 与 §8.2 规则 8 一致）。
- 其它（可重试）：保留现有内容；`errMsg = "获取失败：" + err + "（重试中）"`；退避 `0.5s → 1s → 2s` 封顶；`nextTry = now + backoff[retry]`；`retry++`；若 `finalPending` 且 `now >= finalAt` → 冻结不完整（§8.4）。`context.Canceled` 的响应已按 reqID 丢弃；`DeadlineExceeded` 视为可重试（final 期间仍受 `finalAt` 约束）。
- `settleTerminal(msg)`：`terminalErr=msg`（粘性）、`starting=0`、`retry=0`、取消在途（若有）；若 `finalPending` → 同时 `frozen=true, finalPending=false, ended=true` 并标注不完整；否则停在当前内容并显示错误。

**内存与渲染上界（M-5 / R3-M6 / MiniMax n-7 的诚实声明与实现）**

- **runtime 侧**（§6.2）：每 live 子 agent 驻留正文 ≤ `childCap = min(32 MiB, 128 MiB / n)`，所有 live 合计 ≤ 128 MiB；活跃块实时预览单块 ≤ `ActiveBlockCap`(2 MiB) 并置 `LiveCapped`（落定替换为权威完整内容）；超出的已落定块整块溢出到会话 spool 文件（可完整读回）；spool **文件当前占用**配额 ≤ 256 MiB/会话（计入存活+未压缩死记录，删除/压缩扣减，保留 64 MiB 给 retired/快照冻结；超限 `Omitted`）；retired 正文全部在 spool，内存只留元数据；分页快照不持有正文字符串（只存 `snapshotBlock` 元数据 + `spoolRef`）；分页快照表 ≤ 16 项。**读取按需**：Unchanged 零读取、delta 只读变更块、续页只读相交块、全量同步流式冻结（常驻 ≤ 一页载荷 + 一个块记录），非游标请求受并发槽 2 限制。
- **TUI 侧**：
  - `views` 仅缓存被查看过的目标，LRU 上限 4；被淘汰的 view 关闭并删除 `viewStore` 临时文件、释放 `index`/`cache`/`window`。
  - **提交的块正文有硬内存/磁盘预算（R3-M6 / N-6 / N4-3 / N4-5 / R5-1 / N5-1 修复）**：每个 `viewStore` 默认 RAM 预算 `viewMemoryBudget = 8 MiB`（构造 seam 可设小值）、磁盘临时文件配额 `viewSpoolQuota = 32 MiB`；view LRU 上限 4，**全局至多 1 个 `pending` store**（同一时刻只有当前目标可分页）。因此诚实合并上界：**静息 RAM ≤ 4×8 + 8 = 40 MiB**（至多一个正在读回/渲染的块 ≤ 8 MiB，再加异步索引批别名保留 ≤ `indexBatchCap ≤ 8 MiB`，瞬态 ≤ 40 + 8 + 8 = **56 MiB**；K7-1），**磁盘（物理文件大小，`DiskBytes() == liveBytes + deadBytes`，含 pending）≤ 4×32 + 32 = 160 MiB**（`viewsMaxDisk = 5 * viewSpoolQuota`，在提交与 LRU 淘汰时强制：若 `sum(store.DiskBytes()) > viewsMaxDisk`（**和含 pending store**），按最旧使用淘汰整个 view，直到满足；因每 store 物理大小受限，该校验是防御性断言，测试用注入超配 store 覆盖该分支）。`viewStore` 写入时：若驻留正文 `> viewMemoryBudget`，把**不在当前视口附近**的块（最旧/离视口最远优先）追加写入本地临时文件 `os.CreateTemp(spoolDir, "pigo-tui-view-*.jsonl")`（0600；`spoolDir` 默认 `os.TempDir()`，测试注入 `t.TempDir()`），内存只保留元数据；读取某块时 `Get(seq)` 按需读回该块（最久未用字节再次溢出；被替换/重溢出的旧记录计入 `deadBytes`）。**重溢出内容未变时复用旧记录**：若该块当前 `rev == storedBlock.spilledRev` 且字段长度一致（`rev` 单调，相等即内容未变），保留原 `off`/`size` 不再追加（不产生死字节）；内容变化（`rev` 不同）追加新记录并产生死字节。**记录回收（N4-3 / R5-1 / N5-1）**：写新记录前若 `liveBytes + newSize > spoolQuota`，或 `deadBytes > max(spoolQuota/4, 64 KiB)`，或 `liveBytes + deadBytes + newSize > spoolQuota` → 先 `compact()`：只把仍存活记录重写到同目录的新临时文件，**先关闭当前 `*os.File` handle，再原子 `os.Rename` 替换并重新打开**（Windows 上 rename 覆盖打开文件会失败，§14 要求 `GOOS=windows go vet`），`deadBytes=0`、`DiskBytes()==liveBytes`；压缩后仍 `liveBytes + newSize > spoolQuota` 才本地 `omitted=true, bodyValid=false, omittedReason="查看器内存/磁盘预算超限"`（只影响 TUI 本地副本，不改变服务端标志；`knownVersions()` 不报告该块，服务端随后以完整替换补发）。单块正文 `> viewMaxBlockBytes = 8 MiB` 同样本地 `omitted`。因此正常来回滚动 20 MiB 转录（配额 32 MiB；存活约 12–20 MiB）**物理文件 ≤ 配额**、永不产生 `omitted`：**内容不变**的纯滚动复用记录（死字节为 0，`compactions == 0`），**内容变化**（`rev` 变化）的滚动才产生死字节并在死字节触发条件下压缩（churn 测试分静态/变更两种，K6-4/N6-4）。内存上界 = `viewMemoryBudget` + 正在渲染的一个块（读取后立即按 LRU 溢出）+ 行窗口；磁盘上界 = `viewsMaxDisk`（物理大小）。
  - **释放点（所有丢弃路径都经 `discardPending(view)`，N-7）**：视图 LRU 淘汰、`viewsMaxDisk` 超限淘汰、`onSubagentRetired` 且非当前目标、`bumpResync`、目标切换、最终拉取抢占、`closeInspector`（**释放当前 view 的 store（关闭并删除临时文件）与全部索引/缓存/`indexing`/window**；若仍有 active 行仅保留其它 view 的元数据索引，不保留其 store）、`resetSubagentInspector`/`swapToSession`（全部 view 的 store 文件删除，含 pending）。**所有模式（含仍有其它 active 行时）关闭/切换/reset 后临时目录为空**（R5/N5-8 修复：删除旧「可保留该 view 的 store 以便重开缓存」的许可；重开按 `ready=false` 重新同步）。测试断言任一丢弃/切换/关闭路径后临时目录无遗留文件。
  - **行缓存总量预算**：`cachedBlockRender.rows` 每块 ≤ `maxCachedBlockRows(2048)`，且每个 view 的整块行缓存合计 ≤ `rowCacheBudgetRows(8192)` 行；超预算时按「离当前视口最远」淘汰整块行（保留其行索引/计数），因此中等块再多也不会累计成无界行数组（n-7 修复）。
  - **大块行索引**：超过 2048 行的块不缓存整块行数组（`tooBig=true`），改用稀疏行索引 + 分块按需渲染（§8.8）；索引本身 ≤ `maxRowIndexEntries(4096)` 个检查点，按块缓存。
  - 预览只渲染前 `previewContentRows` 行：渲染器逐块调用、累计行数达到上限即停止，不渲染尾部块。
  - 全屏 `window` 是**有界行窗口**（§8.8）：只保留视口附近 `≤ 3×viewport + 2` 行；滚动时按块索引与分块渲染重算。
  - 流式文本/思考块：未 `Done` 且行数 ≤ 2048 时用 `streamRender` 增量 wrap（O(delta)）；行数超过 2048 时改用分块行索引（同上，`tooBig=true`）；`Done` 后仅当 `(rev, width, done)` 变化时用 `markdownRows`/分块渲染一次（文本）或纯 wrap（thinking）；禁止每个增量重跑 Markdown（M-5）。
  - 工具块：`ResultDone` 之前参数/结果以 plain wrap 流式渲染（复用增量游标）；**`markdownBody` 类卡（task/compaction）只在 `ResultDone==true` 后构建**（O-2：运行中的 task 卡 markdown 体为空），落定后构建 `toolCard` 并缓存（大卡走 §8.8 的分节行源），仅当块 `rev`/宽度变化重建。
  - 触发重渲染的缓存键：`(block.rev, len(Text), len(Args), len(Result), len(Diff), block.More, fieldMore, block.Done, block.ResultDone, block.Omitted, block.LiveCapped, width, childDone)`；未变块绝不重渲染（`renders` 探针测试）。
  - 预览与全屏共用同一 `renderTranscriptBlock` / `blockRowSource` 函数，预览通过 `maxRows` 截断调用（达到上限停止），保证样式一致。

### 8.4 结束与冻结：最终快照（M-3 / M-7）

**统一移除入口 `onSubagentRetired(id string, reason retireReason) tea.Cmd`**（由 `subagentDoneMsg`、`refreshLiveChildren` retire、`applyToolEnd` 的非迁移路径、`retireUnregisteredRows` 调用；同 id 幂等；`reason ∈ {retireObserved, retireLaunchFail, retireSweep}`；**返回**关闭预览时构造的 Release cmd，无关闭则为 nil，调用方须以 `tea.Batch` 交回 bubbletea，K10-3 / N10-2）：

- 行记录 `provisionalUntil time.Time`（`subagents.add` 置 `now+startupGrace`；jobId 迁移同样置 `now+startupGrace`）：在期限内不 tombstone、不触发检查器结束；`retireUnregisteredRows` 只对 `provisionalUntil <= now` 的行执行 retire（**修复 MiniMax N-8：run 结束不再无视宽限**）；宽限过了下一次 frame tick 再回收（`active>0` 保证时钟在跑）。
- **`retireSweep` 且该 id 从未在 `everLive` 出现（MiniMax N-3 修复）**：**只从 `m.subagents` 移除行，不 tombstone、不通知检查器结束流程（不关预览、不冻结、不发起/不触发最终拉取）**。若检查器当前目标正是该 id（预览或全屏）：保持 `mode/targetID`，清空 `errMsg/retry`，把 `starting = now`（重给一个 `startupGrace` 窗口）；若子 agent 随后注册（`observe` 重新收养行），继续正常轮询/增量拉取且不显示「已结束」；若窗口内仍不注册，由 `inspectorCheckTick` 的宽限到期退出（`terminalErr="子 agent 尚未注册或已不可用"`）。测试：「run 结束 → 宽限过期被 sweep → 3s 后子 agent 注册 → 检查器恢复轮询且不显示已结束」。
- 其它 reason（`retireObserved`/`retireLaunchFail`，或 `retireSweep` 但该 id 曾在 `liveSeen` 出现）：先更新 `m.subagents`（去掉行、移入 `retired` tombstone——仅当 `reason == retireObserved` 或 `retireLaunchFail`；`retireSweep` 若曾在 `liveSeen` 出现也 tombstone）。
- 通知检查器：若 `id != inspector.targetID` 或检查器未打开 → 清理 `views[id]`（LRU，关闭 store），无其它动作。
- 若 `mode == inspectorPreview`：关闭预览（等价于调用 `closeInspector(retireObserved)` 并把它返回的 Release cmd 作为本函数返回值；`mode=none`、清选择、`releaseSubAgentPin(m.currentSessionID(), targetID, watchID, ++inspector.pinSeq)`，见 §8.2 Release 调用点）、清 `view` 缓存；若这是最后一个子 agent，`detachRow` 同时清零 `panelOpen` 关闭状态抽屉，常驻状态栏的 `◈ N` 项消失并逐字节恢复。
- 若 `mode == inspectorFullscreen`：
  - 若已 `frozen` → 幂等 no-op（保留终态画面）。
  - 否则 `ended=true`、`finalPending=true`、`finalAt=now+5s`；按 §8.2 规则 3 抢占/续接最终拉取（若 `pending.fromFinal` 则不打断；否则丢弃非 final 的 pending、取消 poll/page、立即 `transcriptFinal`）。
  - 最终响应（单页或分页完成）合并后：`frozen=true, finalPending=false`，停止轮询；header 标「已结束」。`snap.Done==true` 是完成条件；若最终响应 `Done=false`（理论不应发生）→ 仍冻结并把响应内容作为最终快照。**若最终响应是 `Unchanged=true, Done=true`（R3-M3）：也必须完成冻结（`frozen=true, finalPending=false`），绝不重试到超时。**
  - 最终拉取失败/超时：可重试错误在 `finalAt` 内重试；`finalAt` 到（由 tick 主动检查）或终止错误 → `frozen=true, finalPending=false`，保留已提交内容（丢弃未完成 pending），header/footer 标「已结束（最终内容可能不完整：<原因>）」；停止轮询。
  - **Pin 保证（M-3 修复）**：pin 按 `WatchID` 归属、`SubAgentPinMax` 满时拒绝 newcomer 而**不驱逐**既有 pin；被任一 pin 指向的 retired 与分页快照不被容量/字节/TTL 清理；续页与用户查看持续刷新 `expiresAt`（60s）。仅当 pin 满导致本次 `Pinned=false` 时 header 标注「未固定最终内容」。会话切换/关闭检查器显式 `Release`（不删 spool）。
  - 冻结后：可继续滚动/切换；`Tab`/`Shift+Tab` 切到其它存活目标（复用同一 watchID，pin 原子移动到新目标；清 `frozen/ended/finalPending`、清旧目标分页快照并加载；旧目标 view 保留到 LRU 淘汰但不轮询）；`Esc` 退出全屏（`mode=none`、按 §8.2「Release 调用点」`releaseSubAgentPin(m.currentSessionID(), targetID, watchID, ++inspector.pinSeq)`、释放 `window`/索引/缓存；不回到已结束目标的预览）；`Ctrl+C/Ctrl+D` 全局语义照旧。**冻结后 pin 自然过期是安全的（O4-2 / R5-10）**：冻结后客户端停止轮询，`SubAgentPinTTL=60s` 后 pin 过期、retired 项及其 spool 文件随之被回收；这之所以安全，是因为全部块正文此刻已提交在客户端 `viewStore` 中（与 spool 无关）。未来若新增「从冻结视图重新拉取」的功能，必须首先以 `Pin=true` 重新固定该目标（届时 retired 可能已不存在，会得到 `ErrNoSuchSubAgent`）。
- 已结束目标重开：不支持（退出全屏/关闭预览后无入口）；retired 只服务进行中的最终拉取（m-3，文档明示）。

**异步 jobId 迁移（M-7 / 修复 MiniMax N-8）**

- `applyToolEnd(id string, ok bool, result string, details any) tea.Cmd`（返回迁移后立即 `onSubagentRetired` 或 retire 路径产生的 Release cmd；其它路径返回 nil；调用方 `toolEndMsg` 与 `resync.go` 以 `tea.Batch` 并回）：
  - 解码 `jobId`：`agentcore.JobIDFromDetails(details)`（§6.6）。
  - 若 `card.name == "task"` 且存在非空 `jobId` 且 `jobId != id`：
    - 这是异步启动调用的返回（子 agent 仍在运行）。**不调用** `onSubagentRetired(id, ...)`。
    - 在 `m.subagents` 内原子迁移行 `id → jobId`（保留顺序位置、desc、start、tokens、activity、blocks、`provisionalUntil = now+startupGrace`——因为 job 尚未 `watchChild` 注册）；若 `jobId` 行已存在则合并并删除 `id` 行；对 `id` 做 tombstone（`markRetired(id)`）但不触发检查器关闭。
    - 若检查器目标 == `id`：`targetID = jobId`、`targetGen++`、取消 `current`、丢弃 `pending`、重置 `view.instance=0`（新 job 注册后是新实例）、`ended=false`、`finalPending=false`、`frozen=false`、`starting=0`、立即拉取（`Pin=true, WatchID`，watchID 不变）；若 `views[jobId]` 已存在则先展示缓存再增量。
    - 若选择/预览指向 `id`：选择索引不变（行 id 变为 `jobId`），预览/全屏目标跟随迁移。
    - 若 `jobId` 已被 tombstone 且该行已在 `retired`（job 在迁移前已结束并 retire）：迁移后立即 `onSubagentRetired(jobId, retireObserved)`（进入全屏最终拉取或关闭预览）。
    - 重复 ToolEnd（同 `id` 再次到达）：`id` 已 tombstone/不存在 → 幂等 no-op。
  - 否则（无 `jobId`、同步子 agent、启动失败）：走既有路径；`m.subagents.remove(id)` 后调用 `onSubagentRetired(id, retireLaunchFail)`。
- `retireUnregisteredRows() tea.Cmd`（把每个被扫行 `onSubagentRetired(id, retireSweep)` 返回的 cmd 以 `tea.Batch` 合并返回）：跳过 `provisionalUntil > now` 的行（包括刚迁移的 jobId 行与尚未注册的同步行）；到期仍不在 `liveSeen` → `onSubagentRetired(id, retireSweep)`。**`everLive map[string]bool` 只增不减，声明在 `Model` 上（紧邻既有 `m.liveSeen`，不在 `subagentInspector` 内；R5-9 / N5-5 修复）**，且**由每一个携带 id 的事件写入**而非仅 tick 快照：`subagentProgressMsg`、`subagentDoneMsg`、`refreshLiveChildren` 的 `observe`、jobId 迁移、`subagentTranscriptMsg` 成功响应；`retireSweep` 的「从未 live」判定用 `everLive[id]`；`everLive` 只在 id 被 tombstone 并完成 retire 后清除，`swapToSession` 时整体清空（`closeInspector`/`resetSubagentInspector` **不**清 `everLive`，因为它服务行生命周期）；`liveSeen` 仍按 tick 刷新供行状态使用。因此「在一个 tick 内注册并结束」的快子 agent 只要产生过任一 id-bearing 事件即记入 `everLive`（测试：驱动 `subagentProgressMsg{id:X}` 后直接 `retireSweep` 即走正常结束路径，无需等待 tick 快照）。
- **晚注册恢复（OBS-4）**：`observe`（`refreshLiveChildren`）重新收养某 id 时，若检查器当前目标正是该 id 且 `terminalErr` 是启动宽限到期文案（`"子 agent 尚未注册或已不可用"`），清除 `terminalErr` 与 `starting`，恢复正常轮询（窗口重开）。

**检查器重置入口**：`resetSubagentInspector()`：关闭模式、取消/清 `current`、清 pending/views（释放全部 store/索引/缓存/window）/错误/unsupported/starting/retry/pinned、清选择、**永不发 Release**（OBS-6 / K9-1 / N9-2：唯一发送点为 `closeInspector` 与 `swapToSession`；`swapToSession` 在调用它之前构造并**返回**一次，host close/`ErrClosed` 不发）、watchID 与 `pinSeq` 置空（下次进入生成）；`swapToSession` 与 host close 调用它。`closeInspector(reason)` 释放当前目标 view 的 store（关闭并删除临时文件）与 `window`/行索引/块渲染缓存、取消请求、`releaseSubAgentPin(m.currentSessionID(), targetID, watchID, ++inspector.pinSeq)`（保留 `watchID` 与 `pinSeq`，N7-1）、清 pending/starting/finalPending/frozen；若仍有其它 active 行仅保留其 view 元数据索引（不保留 store），关闭后临时目录为空（R5/N5-8）。

### 8.5 布局与命中测试

- 几何全部来自 `bottomChromeLayout()`（§8.1）；`relayout`、`renderContent`、`fullscreenRows(layout)`、`pointerOverStatusPanel`、`onStatusBar`/`onBottomStatusArea`、`subagentStatusRowAt`、`subagentPreviewAt`、测试镜像都调用它。
- **常驻状态栏命中**：最底部 1 行（`barRows()`）；`renderedStatusBar().sectionAt(x, width, activeStatusSection())` 返回 `sectionSubagent` 时点击调用 `toggleSubagentPanel()`，返回其它可点块时切换 classic `statusPanel` 抽屉（并关闭子 agent 抽屉）。
- **状态抽屉命中**：状态抽屉打开时占状态栏上方的 `statusRows` 行（`layout.statusMode==true`）；`visible` 行中第 `i` 行点击 → 该 id（溢出摘要行不可点）；抽屉关闭时 `subagentStatusRowAt` 返回 false。
- **预览命中**：预览占状态抽屉上方 `layout.previewRows()` 行（header + content + hint）当 `previewShown`；点击预览任意行（header/内容/提示）→ 进入全屏（M-9：点击 preview 区域总是进入全屏）。
- **全屏命中**：遮罩期间整屏只有滚轮事件交给查看器正文滚动；点击不开始文本选择（`m.sel = selection{}`；禁用选择拖拽）；`onScrollbar` 返回 false。
- **原状态栏抽屉**：classic 路径不变；它与子 agent 状态抽屉互斥——点击另一块会关闭对方，反之亦然；常驻状态栏始终可点。
- **全屏 composer（Ctrl+E）**：`fullscreenRows(layout) = max(height - layout.totalRows(), fullscreenMinRows)`；常驻状态栏与已打开的子 agent 状态抽屉/预览在编辑器下方照常渲染与命中；抽屉关闭时点击 `◈ N` 仍可展开（点击归鼠标）；预览打开时仍按 §8.9 的按键优先级（全屏 composer 拥有按键，预览仅鼠标可点；`Enter` 归编辑器）。极小终端按 §8.1 的显式分类处理。
- **阻塞层与全屏 composer（MiniMax N-5 修复）**：当 `m.blockingOverlayActive()` 为 true 而 `m.input.Fullscreen()` 为 true（ask/permission/compacting/picker/menu/toolView 在 composer 全屏期间激活），**先退出 composer 全屏**（`m.input.SetFullscreen(false, 0)`，保留草稿；与进入检查器全屏时同一处理）再 `relayout()`，然后按普通布局绘制阻塞层与底部区域。此规则集中在 `m.reconcileComposerFullscreen()`，**只在 `Update` 处理任何可能激活阻塞层的消息后与 `handleKey` 入口调用**（两者返回值接收者，状态改动可持久化；`renderContent` 是值接收者，**不得**在其中改状态，只按 `m.blockingOverlayActive()` 选择渲染分支，OBS-6/N4-O4-1）；保证阻塞层永远可见且拥有按键、reserved==painted；进入检查器全屏保持同样的退出。
- 预览隐藏态（`previewHidden`）：渲染不画预览，键盘/点击不作用于预览（但 `mode` 保留；高度恢复后重新显示）。`Esc` 仍关闭预览（若焦点不在阻塞层）。

### 8.6 子 agent 状态抽屉渲染细节

新增 `internal/cli/tui/subagentstatus.go`：

```go
func (m Model) renderSubagentStatus(width int, layout bottomChromeLayout, now time.Time) string
func (m Model) subagentStatusRowAt(screenY int) (id string, ok bool)
func (m Model) subagentVisibleIDs() (ids []string, start int) // 窗口平移后的 id 与起始下标
```

- 行内容见 §8.1；所有文本 `sanitizeRowText`，宽度 `ui.TruncateToWidth`（优先保留序号/描述，其次活动，再耗时/token；窄宽度可省略部分段，但不拆分 CJK/emoji）；选中/预览用 `m.theme` 高亮。
- 时间与 spinner 用 `now` 与 `m.spinner` 当前帧，不建 ticker；后台 active 时 spinner 帧随 frame clock 推进（§8.1 O-5）。
- 视觉上与原状态栏明显区分（状态行用 `theme.System`/`theme.Accent`，不占满色块），但复用同宽高约束；它们绘制在常驻状态栏**上方**，状态栏本身始终是最后一行。
- 溢出摘要 `… 还有 N 个运行中`；`N = active - len(visible)`。
- 失败/结束无额外行（结束即移除）。

### 8.7 预览抽屉

（`subagentinspect.go` 内实现，绘制函数 `renderSubagentPreview`）

- 位置：紧贴子 agent 状态抽屉上方（与 classic 抽屉共用状态栏上方槽位）；`statusPanel` 与子 agent 状态抽屉/预览互斥（打开预览会关闭 classic 抽屉并确保子 agent 抽屉打开）。
- 结构（宽度 = 终端宽度；扁平风格）：

```
 子 agent 1/3 · 调研认证模块 · Editing internal/auth.go · 00:42 · ↓12,480
 ❯ 请调研 internal/auth 的登录流程，列出风险点，不要修改代码。
 ▸ thinking
 我先查看中间件与 token 校验路径…
 ✓ read(internal/auth/middleware.go)
 … 还有 37 块 · Enter 全屏 · ↑/↓ 切换 · Esc 关闭
```

- 高度：`layout.previewRows()` = `1(header) + layout.previewContentRows + 1(hint)`，由 `bottomChrome` 按 `min(8, max(1, height/4))` 与降级顺序决定（§8.1）；`previewShown=false` 时不画。
- 内容：用与全屏相同的 `blockRowSource`（§8.8）从 transcript 顶部开始逐块拼行，达到 `layout.previewContentRows` 即停止（不渲染尾部）；若还有内容，提示行含 `… 还有 N 块（或行数） · Enter 全屏`。
- 头部：`子 agent i/total · desc · activity/detail · elapsed · tokens · [运行中|已结束|加载中…|未固定最终内容]`；错误显示在头部/提示行。
- 实时：预览打开期间同样轮询（§8.3）；头部元信息与顶部内容随增量更新；顶部块通常（prompt）不变，变则重渲染。
- 交互：
  - 鼠标：点击同一状态行 → 关闭预览；点击另一状态行 → 切换目标（`targetGen++`、取消旧请求、丢弃旧 pending、优先用缓存增量）；点击预览区域 → 进入全屏。
  - 键盘（仅在 composer 为空且无更高优先级覆盖层时；§8.9）：`↑`/`↓` 在存活子 agent 间切换目标；`Enter` → 全屏；`Esc` → 关闭预览并清选择、`releaseSubAgentPin(m.currentSessionID(), targetID, watchID, ++inspector.pinSeq)`（见 §8.2 Release 调用点），焦点回 composer；其它键照常编辑 composer（不陷阱）。composer 非空时预览不消费 Enter/↑/↓（保护草稿，M-9）；鼠标点击预览仍可进全屏。
  - 目标结束（retire）→ 预览自动关闭（§8.4）。
- 错误：按 §7.6/§8.3。

### 8.8 全屏实时查看器

- 进入：预览中 `Enter`（composer 为空）或点击预览区域。遮罩整屏（不渲染 transcript、spinner、composer、状态抽屉、常驻状态栏；进入时清除鼠标选择、退出卡片选择 `selectedCardID=""`、禁用选择拖拽）；进入时若 `m.input.Fullscreen()` 先 `SetFullscreen(false, 0)`（§8.9）；若此时存在阻塞层（§8.9），查看器**挂起**：不绘制、不取键、状态保留，阻塞层结束后自动恢复全屏（阻塞层激活时同样先退出 composer 全屏）。
- 布局（`height` 行；统一由 `fullscreenInspectorLayout(height)` 给出，保证任何高度都有定义）：
  - `height >= 4`：第 1 行 header；第 2..height-1 body（`lineWindow`）；最后 1 行 footer。
  - `height == 3`：header + 1 body + footer。
  - `height == 2`：header + 1 body（footer 省略）。
  - `height == 1`：header only。
  - `height <= 0`：空。
  - header：`子 agent i/total · <desc> · <活动> · 00:42 · ↓12,480 · [运行中|已结束]`（右侧或尾部可带 `Tab 切换`；未固定时加 `未固定最终内容`）。
  - footer：`Esc 退出 · Tab/Shift+Tab 切换 · ↑/↓ PgUp/PgDn 滚动 · End 跟随` + `跟随中`/`已暂停 · End 恢复` + 行号范围 `x–y / total`；错误/最终拉取状态在此显示（如「最终拉取中…」「已结束（最终内容可能不完整：…）」）。
- 渲染（与主 agent 一致，**无预算**；`renderTranscriptBlock(theme, width, childDone, blk, cache)`）：每个块先映射为一个 `blockRowSource`（行源），由行源给出 `TotalRows()` 与 `Rows(start, end)`（见下「有界行源与任意滚动」）；内容规则：
  - `user` 块：`renderUserTurn` 完整（`renderUserTurn` 的换行/样式用分块行源实现）。
  - `text` 块：未 `Done` → 增量 plain wrap（`theme.Assistant`）；`Done` → Markdown 一次（或大块分块 Markdown，见下）。
  - `thinking` 块：头 `✻ thinking`（`theme.System`/dim，与主 transcript `thinkingRows` 一致风格），全文逐行 wrap，无 6/400 上限（用其样式，不用其预算）。
  - `tool_call` 块（含合并结果）：构造 `toolCard{id, name: ToolName, input/rawArgs 来自 Args, response/body 来自 Result, diff: Diff, state, expanded: true, unbounded: true}`：
    - 参数解析：`agenthost.DecodeToolArgs(blk.Args)`（出错保留 `rawArgs`）；结果解析：`parseToolResult`/`body`（`task`/`compaction` Markdown 用 `completeText` 语义）。
    - 状态（M-6 修复；唯一 `Interrupted` 来源是 `markDone`）：`ResultDone && Failed → cardWarn`；`ResultDone && !Failed → cardSuccess`；`!ResultDone && blk.Interrupted → cardInterrupted`；`!ResultDone && !blk.Interrupted → cardRunning`（无论 `Done` 是 true 还是 false）。
    - **构建时机（O-2）**：`markdownBody()` 类卡（`task`/`compaction`）只在 `ResultDone==true` 之后构建 `toolCard`；`ResultDone` 之前以 plain 流式展示 Args/Result 增长（不构造空 Markdown 卡）。`Interrupted` 后构建 `toolCard{state: cardInterrupted}` 显示 plain 全文（`markdownBody()` 对 `cardInterrupted` 返回 false）。**`LiveCapped` 期间**块显示 dim 提示「实时预览已截断（落定后显示完整内容）」，落定（标志清除）后按完整内容重渲染。
    - 参数区完整展开（`unbounded`，无 `+N more args`）；结果（普通输出全文；Markdown 报告全文无 40 行上限）；Diff 完整无截断；todo 完整无 `… N more items`；view 完整无省略；`headerOnlyArgs` 不隐藏参数（task dispatch 区见 §5）。
  - `tool_result` 孤立块：独立结果块（warn 若失败），完整内容（`Result`/`Diff`/`Failed`/`Done`/`ResultDone` 均来自 §6.2 的孤立分支）。
  - `compaction` 块：`toolCard{name: compactionCardName, context: true, state: cardSuccess, body: blk.Text, unbounded: true}`，完整 Markdown。
  - `image` 块：dim 占位 `[image <mime> · <bytes> bytes]`。
  - `Omitted == true` 的块：dim 占位 `[内容未保留：<OmittedReason>]`（不隐藏块本身；其余标志/元信息仍显示）。
  - 未知 `Kind`：dim 头部 `[kind]` + 完整可用字段（永不丢块）。
  - 块之间空一行或既有样式间距；相邻块无额外消息头。

**有界行源与任意滚动（R3-M7 修复的可执行契约）**

定义统一接口（`internal/cli/tui/rowsource.go`）：

```go
// blockRowSource 是一个块的行源：能报告总行数，并能只渲染 [start,end) 窗口内的行。
// 实现必须保证：TotalRows 与 Rows 对同一 (rev, width, done, ...) 键一致；保持内存有界。
type blockRowSource interface {
    TotalRows() int
    Rows(theme Theme, width, start, end int) []string
    RowText(theme Theme, width, row int) string // = Rows(row,row+1)[0]
}
```

实现分三类，全部有界：

1. **小块缓存行源**（`len(rows) <= maxCachedBlockRows(2048)` 且随行预算允许）：首次渲染得到完整 `rows`；缓存受每块 2048 与每 view `rowCacheBudgetRows=8192` 限制（超出按离视口最远淘汰整块，之后降级为第 2 类）。
2. **大块分块行源**（`tooBig`；纯文本/thinking/工具输出/用户文本/参数/Diff）：
   - **分段必须切在 wrap 行边界**：用与 `WrapToWidth` 相同的贪心规则从头扫描源文本，维护「当前行已被占用的列宽」；每当一个显示行因 `\n` 或宽度溢出而闭合，就形成一个行边界；当自段起点处理过的字节数达到或超过 `renderChunkBytes(16 KiB)` 且刚闭合一个行边界时，在此处结束本段并开始下一段（单行至多 `width` 列宽，故每段源字节数 ≤ 16 KiB + 一个行的字节数）。因此每段都从列 0、一个全新显示行开始，**各段独立 `style(WrapToWidth(chunk,width))` 得到的行顺次拼接后与整段文本一次性 wrap 逐行完全相同**（单测断言 `Rows(0,total)` 与全量 `WrapToWidth` 一致）。每段只保存 `{byteStart, byteEnd}` 与行数（首次访问时扫描得到，丢弃行文本）。
   - 行偏移到段：段行数前缀和数组（每段 2 个 int；500 MiB 文本约 32k 段 ≈ 512 KB 元数据/块，超过 `maxRowIndexEntries(4096)` 时按稀疏检查点化：只保留每 k 段的前缀和，k 自动加倍使条目 ≤4096，定位时局部重扫至多 k 段至精确段；条目上限使索引内存 ≤ ~64 KiB/块）。
   - `Rows(start,end)`：二分定位起始段，只扫描/渲染与 `[start,end)` 相交的段（每段 ≤ ~16 KiB 源；瞬态行文本受 16 KiB 源与终端宽度约束，约 1–2 MB 上限），对段内需要的行切片返回；不保留段行（除第 1 类缓存）。
   - 流式（未 Done）时若行数增长到 >2048，切换到本类：构建段索引（O(block) 一次）；此后每次增量只重扫**最后一个未闭合段**（≈ 最后 16 KiB）更新其行数/必要时开新段，不重扫整块。
3. **Markdown / 工具卡行源**：
   - Markdown（`text` Done、compaction 报告、task 报告）：源 ≤ 16 KiB 时直接 `markdownRows` 并作为第 1 类（与整块渲染一致）；源 > 16 KiB 时按**顶层安全边界**分段：扫描源，在「空行且不在围栏代码块内（```` ``` ````/`~~~` 配对）」处切分，并把相邻小段合并到 ≤ `renderChunkBytes(16 KiB)`；每段独立 `markdownRows` 并只保留其行数。**大 Markdown 的规范渲染定义为其各段 `markdownRows` 输出的顺次拼接**（样式边界可能略异于单次巨型渲染，规格如实采纳分段结果；测试以同一分段规范校验 `Rows(0,total)` == 各段输出拼接）。若某个单段 > 16 KiB（例如超长围栏块或单个大表格），该段改用第 2 类纯文本分段渲染并在该段首行加 dim 提示 `（大块 Markdown 以纯文本分段显示）`。`Rows(start,end)` 仅渲染与窗口相交的段（每段 ≤16 KiB 源）。
   - 工具卡（`toolCard`）：`toolCard` 增加分节视图 `cardSections(theme, inner)` 返回有序节列表，每节 `{name, kind, rows blockRowSource}`（header、dispatch/args、body（plain 或 Markdown）、diff、todo、view、footer），每节构造一个上述 1/2/3 类行源；`cardRowSource` 保存各节行数前缀和，`Rows(start,end)` 只渲染与窗口相交的节，小节走第 1 类、大节走第 2/3 类。`unbounded` 卡的所有节都按无省略构造（`previewBudget/expandedBudget` 返回 0 等，同前）。`toolCard.render` 对小卡仍可一次性拼接（≤2048 行），大卡直接走 `cardRowSource`。
   - 卡片头部/参数（task dispatch 的 prompt 等）同样按节走分块行源，因此超长 prompt 不会整块展开为行数组。
4. **全局行坐标**：
   - `rowIndex`（概念名 `viewRowIndex`）：对 `view.order` 中每个块保存其 `blockRowSource.TotalRows()`（变化时更新）与块间间距行数；用每 64 块一个前缀点（`rowIndex.prefix`）把全局行号映射到 `(blockIdx, localRow)`，定位时最多重扫 63 个块行数（O(64)）。全屏 `window.total` 即前缀和末项。
   - `lineWindow` 保存 `offset`（顶部全局行）、`follow`、`rows []string`（仅 `[offset-margin, offset+viewport+margin]`，`margin=viewport`，≥ `offset` clamp 到 `[0, max(0,totalRows-1)]`）。滚到任意位置（Home/End/PgUp/PgDn/滚轮/点击）只更新 `offset`，再调用 `renderGlobalRange(start,end)`：遍历与范围相交的块（由 `viewRowIndex` 定位），每个块调 `blockRowSource.Rows(localStart,localEnd)`，拼成 ≤ `3×viewport+2` 行存入 `window.rows`。
   - 渲染代价：每次滚动/更新仅触及视口范围相交的块与段（每段 ≤16 KiB 源）；**随机跳转（End/Home）不重排前置块**，只依赖已建的行数索引（索引首次访问时对每块建一次 O(block) 计数，之后复用；文本变更/宽度变化使相关索引失效）。缓存键含 `(rev,len(...),flags,width,childDone)`，未变块及其索引/行数复用。
   - **首次打开大块 Markdown 不阻塞 TUI（OBS-2；R5-5 / N5-7 修复）**：首次为超过 `renderChunkBytes` 的 Markdown/工具卡建分段行索引时，先只对已驻留/前若干块计数，其余块的 `TotalRows()` 标记 `unknown`；footer 显示 `… / …`，同步阶段只做 O(前若干块)；剩余块的行数索引通过一条异步命令分批（每次至多 `indexBatchBlocks=8` 块、4 ms 预算**且正文合计 ≤ `indexBatchBytes=2 MiB`**）构建并回填，回填后 `relayout`/重绘；未完成前 `End` 跳到已计数末尾并在索引完成后重算；`TotalRows` 已知时行为与同步构建逐行一致。**并发契约（R5-5 / N5-7）**：`tea.Cmd` 在独立 goroutine 运行而 `viewStore` 无锁且只由 Update goroutine 访问——因此在 `Update` 中**先用 `store.Get(seq)` 取出这批块的块值**（**不可变字符串头别名，不复制底层字节**——`viewStore` 从不原地改字符串字节，`Set` 只替换头，故在命令 goroutine 读取与 `Update` 并发 `Set`/`compact`/`Close` 无数据竞争；K6-8 / N6-6），并标记这些块 `indexing`（`view.indexing map[int]bool`），把**纯值副本** `indexReq{targetID,targetGen,sessionGen,seqs[],blockRevs[],bodies[],width,chunkIdx}` 传入闭包（每块携带其 `viewBlockMeta.rev`，K7-3），并置 `view.indexing[seq] = true`。**批大小同时受块数与字节双重约束**：每批至多 `indexBatchBlocks=8` 块**且**正文合计 ≤ `indexBatchBytes = 2 MiB`（单块 > 2 MiB 时该块单独成批，`Get` 仍只取一块；故实际上界 `indexBatchCap = max(indexBatchBytes, 单块正文) ≤ viewMaxBlockBytes = 8 MiB`，K7-1）。因此单次 `Update` 的 `Get` 工作（含临时文件读回）≤ `max(indexBatchBytes, 单块正文 ≤ viewMaxBlockBytes)`；瞬态常驻诚实上界为「静息 40 MiB + 一个正在渲染块 ≤ 8 MiB + 索引批别名保留 ≤ 8 MiB（命令在途期间别名 pin 住的块字节，虽不新增分配但阻止 GC）≤ 56 MiB」（K7-1 / N7-5）；闭包只对副本做行数计算并返回 `subagentIndexMsg{targetID,targetGen,sessionGen,seqs,blockRevs[],width,chunkIdx,counts[]}`（只含计数，不含正文）；**命令绝不触碰 `viewStore` 或 `Model`**。**按块判定过期（K7-3）**：`Update` 收到 `subagentIndexMsg` 时逐块检查——若 `targetGen/sessionGen/targetID/width` 任一已变化、该块已不再 `indexing`，或该块当前 `viewBlockMeta.rev != blockRevs[i]`（只看该块自己的 rev，**不看 view 级 `rev`**，避免其它块的增量导致索引被丢弃）→ **丢弃该块**并清除 `view.indexing[seq]`（若该块仍在视图中），由下一次渲染重新派发；其余块正常回填计数并 `relayout`。测试：注入小 `renderChunkBytes` + 计数探针，在 `-race` 下断言单次 `Update` 内最多计数 `indexBatchBlocks` 块、footer 先显示 `… / …` 后收敛为正确总数；命令运行期间并发 `Set`/`compact`/`Close` 无数据竞争；过期 `subagentIndexMsg` 被丢弃。
   - 内存上界（诚实声明）：每块行源保留 ≤ 4096 索引条目 + 段/节元数据（均很小，O(源大小/16KiB) 或稀疏检查点）；每 view 整块行缓存 ≤ `rowCacheBudgetRows`；`window.rows` ≤ `3×viewport+2`；正在渲染的段瞬态 ≤ 16 KiB 源的行（受终端宽度限制）；块正文由 `viewStore` 的 8 MiB RAM + 32 MiB 临时文件配额约束；异步索引命令在途时其不可变字符串头别名至多 pin 住 `indexBatchCap ≤ 8 MiB`（见上）。**性能声明**：首次访问某大块建索引是 O(块大小) 一次（线性计数，不保留行）；之后任意滚动/跳转是 O(视口相交段)（非 O(块大小)）；渲染/分配测试用注入小 `renderChunkBytes`/`rowCacheBudgetRows` 与 `testing.AllocsPerRun`/计时断言。
- `toolCard.unbounded`（M-6）：
  - 字段 `unbounded bool`；`state cardInterrupted`。
  - `previewBudget()` / `expandedBudget()`：`unbounded` 时返回 `0`（`clampStrings` 对 `limit<=0` 已是无限）；`markdownBodyRows`/`contextMarkdownRows` 同理不再 clamp 且不输出 hiddenHint；`expandedArgLines` 在 `unbounded` 下不 clamp、不截值；`rawArgLines` 全量不截断、**不输出任何 `… N more` 提示**（n-13）；`viewLines`/`todoLines`/`diffLines` 在 `unbounded` 下不限行、不输出省略提示；`headerOnlyArgs` 不用于 unbounded 卡（全部参数显式展示，除 task 走 dispatch 区）。
  - `statusIcon`/`styledIcon` 增加 `cardInterrupted`（`⊘`，`theme.Warn`）；**`markdownBody()` 只在顶部增加 `if c.state == cardInterrupted { return false }`**（N-4 修复：保留既有 `cardWarn` 判空与 `toolFamily() == "task" || compaction` 规则不变；`applyToolEnd` 在设置新 state **之前**调用 `markdownBody()`，此时 task 卡为 `cardRunning`，必须仍返回 true 以保留 `completeText` 的原始 Markdown 正文；`cardInterrupted` 只在全屏查看器由块标志构造，绝不走 `applyToolEnd`）。回归测试断言 settled task 卡 `body == result` 且主 transcript 渲染不变。
  - 未解析参数：`args (unparsed)` 标题沿用既有 `lineDim`，正文行沿用既有 `lineBad`（§5.2 / n-13）。
- 增量渲染与滚动跟随：
  - 打开/切换目标默认 `follow=true`（尾部跟随）；`offset = max(0, totalRows - viewport)`；新内容到达且 follow → 滚到底。
  - `↑`/`↓`/`PgUp`/`PgDn`/`Home`/滚轮向上 → `follow=false`；`End` 或滚到底 → `follow=true`。切目标重置 `follow=true` 并滚到底。内容缩短/结束时 `offset` clamp 到 `[0, max(0,totalRows-viewport)]`。
- 切换多个子 agent：
  - `Tab`/`Shift+Tab`：按 `m.subagents.order` 的存活 id 循环（从当前目标位置起）；新目标保持全屏、加载缓存或完整拉取（取消旧请求、`targetGen++`、丢弃 pending、释放旧 `window` 与旧目标行缓存/索引；**watchID 不变，pin 原子移动**）；当前目标已冻结时 Tab 仍可切到其它存活目标；无存活目标时 no-op（若当前为冻结目标则留在原地）。
  - 预览用 ↑/↓ 切换（§8.7）；全屏用 Tab/Shift+Tab（避免与滚动冲突）。
- 键盘/鼠标范围：
  - 全屏期间拦截所有可打印按键（不向 composer 写入）；只处理导航/切换/Esc、滚动键、滚轮与全局 Ctrl+C/Ctrl+D（保持既有语义）。
  - 鼠标：滚轮滚动 3 行（复用 `wheelRows` 或既有常量）；点击不产生选择/不切换卡片。
  - Esc（非阻塞层）：当前目标存活 → 回预览（`mode=preview`，`targetID` 保持不变、释放 `window` 但保留 view）；目标已结束/冻结 → 退出全屏（`mode=none`、按 §8.2「Release 调用点」发 Release、清 `window`/索引/行缓存，不回到已结束目标的预览）。退出后若有存活子 agent，常驻状态栏的 `◈ N` 项与状态抽屉继续显示；无则抽屉关闭、状态栏恢复逐字节原样。

### 8.9 按键与渲染优先级矩阵（M-9，修正挂起行数一致性与 composer 全屏阻塞层）

**键盘优先级（从高到低）**——`handleKey` 的既有顺序即前五项，保持不变并仅在其后插入检查器/预览项：

| 优先级 | 模式 | 键归属 | 渲染 |
|---|---|---|---|
| 1 | ask 提问面板（`m.ask != nil`） | ask 处理器 | ask 面板；底部按 `layout` 照常绘制（抽屉/预览/常驻状态栏）；全屏查看器**挂起**（不绘制）；composer 全屏已退出（`reconcileComposerFullscreen`） |
| 2 | permission 请求（`m.permission != nil`） | permission 处理器 | permission 面板；底部照常绘制；全屏查看器挂起；composer 全屏已退出 |
| 3 | compacting 粘性态 | `handleCompactingKey` | compacting 状态行；底部照常绘制；全屏查看器挂起；composer 全屏已退出 |
| 4 | modelPicker / skillArgForm / skillPicker / mcpPicker / session picker（active） | 各 picker | picker 面板；底部照常绘制；全屏查看器挂起；composer 全屏已退出 |
| 5 | 活动 toolView 键盘（`handleToolViewKey`） | 工具面板 | 工具面板；底部照常绘制；全屏查看器挂起；composer 全屏已退出 |
| 6 | slash 菜单（`m.menu.active`） | 菜单 | 菜单；底部照常绘制；全屏查看器挂起；composer 全屏已退出 |
| 7 | **全屏检查器**（`mode==fullscreen` 且无阻塞层） | 查看器（§8.8）；Esc/Tab/Shift+Tab/滚动键/Home/End/滚轮、Ctrl+C/Ctrl+D；其它可打印键吞掉 | 整屏遮罩（仅查看器）；`renderContent` 直接返回查看器画面；底部区域不渲染（整屏被查看器占据，含常驻状态栏）；进入时已退出 composer 全屏 |
| 8 | 状态栏抽屉（`statusPanel.open()`）与子 agent 抽屉打开时的行选择 | 抽屉（既有）；子 agent 抽屉 ↑/↓ 选行、Enter 打开预览、Esc 清选择 | 常驻状态栏 + 上方抽屉/预览 |
| 9 | **预览**（`mode==preview` 且无阻塞层且 **`!m.input.Fullscreen()`**） | 仅当 `m.input.Value() == ""`：↑/↓/Enter/Esc；composer 非空时预览不消费 Enter/↑/↓；**Esc 在 composer 非空时也关闭预览**；N-9：全屏 composer 时预览不消费任何键，`Enter`/`↑/↓`/`Esc` 归编辑器（第 12 行） | 预览抽屉 + 子 agent 状态抽屉 + 常驻状态栏（状态栏在下，状态抽屉居中，预览在其上） |
| 10 | 子 agent 选择（`panelOwnsArrows && panelOpen && active>0 && input.Value()==""`，仅非预览态） | ↑/↓ 选行、Enter 打开预览、Esc 清选择（既有行为迁移）；再按 Esc（无选择时）关闭状态抽屉 | 子 agent 状态行高亮 |
| 11 | 全局键（Esc 两阶段、Ctrl+C 选择复制/中断、Ctrl+D、Ctrl+O、Alt+↑/↓ 卡片选择、Ctrl+E 全屏 composer） | 既有 | 既有 |
| 12 | composer 编辑器 | 编辑器 | composer |

说明：

- 全屏检查器存在时，全局键（Ctrl+C/Ctrl+D/Ctrl+O/Ctrl+E/Alt+方向）仍须可达：矩阵第 7 行规定查看器把 **Ctrl+C/Ctrl+D** 交回全局语义（不吞掉），Ctrl+O/Ctrl+E/Alt+方向在全屏下忽略；Esc 归查看器。
- **挂起（suspend）规则（reserved == painted，修复 MiniMax N-3）**：`layout` 只依赖模型状态、不依赖挂起。当优先级 1–6 任一模式激活且检查器为全屏：
  - 键盘：归阻塞层；查看器不取键。
  - 渲染：`renderContent` 走**普通布局**（与检查器未打开时相同：transcript（按 `relayout` 预留的视口）+ spinner + overlay/picker/menu + queue + chips + composer + **底部区域按 `layout` 照常绘制**：抽屉/预览/常驻状态栏），**不画全屏遮罩**；被预留的每一行都被实际绘制，`len(rows)==height` 不变量与既有帧高度测试保持成立。
  - 阻塞层结束后，若 `mode == fullscreen` 且目标仍有效，自动恢复全屏遮罩绘制与按键。
  - 预览在阻塞层期间同样照常绘制、保留占位，但不取键；阻塞层结束后恢复按键。
- **全屏 composer 与阻塞层（MiniMax N-5 修复）**：`m.reconcileComposerFullscreen()` 在 `blockingOverlayActive()` 为真且 `m.input.Fullscreen()` 为真时调用 `m.input.SetFullscreen(false, 0)`（保留草稿）并 `relayout()`。触发点：`Update` 在分派消息后统一调用（覆盖后台子 agent 触发 ask/permission、compacting、picker、菜单激活等所有路径）以及 `handleKey` 入口（幂等防御）。**`renderContent` 是值接收者，不调用它改状态**（OBS-6），只按 `m.blockingOverlayActive()` 选择分支。因此阻塞层永远不会在 composer 全屏下不可见；进入检查器全屏（规则 §8.8）同样先退出 composer 全屏。测试：「Ctrl+E composer 全屏 → 后台 permission/ask 到达 → overlay 可见、composer 回内联、末行归属/装配行数正确、按键归 overlay；结束后全屏查看器（若原为挂起）恢复」。**不自动恢复 composer 全屏**（与 Esc 一致）。
- `Ctrl+C` 有鼠标选择时仍是复制（既有），全屏检查器进入时已清空选择，因此全屏下 Ctrl+C 直接中断/退出；点击不产生新选择。
- 定义 `m.blockingOverlayActive()` 与 `m.inspectorFullscreenVisible()`（= `mode==fullscreen && !blockingOverlayActive()`）；`renderContent` 与 `handleKey` 都只看这两个谓词，避免两处判断漂移。

**渲染优先级（`renderContent` 组装顺序）**：

1. `m.inspectorFullscreenVisible()`：直接返回 `renderFullscreenInspector(width, height)`（进入时已退出 composer 全屏）。
2. 否则（无阻塞层且 `m.input.Fullscreen()`，或任何阻塞层激活）：普通布局——transcript → spinner/compacting → ask → permission → pickers → menu → queue → chips → composer → 状态栏上方区域（`renderBottomAboveBar`：子 agent 抽屉打开时为预览+状态抽屉，否则为 classic 抽屉或空）→ 常驻状态栏。注意：检查器全屏被挂起时也走此分支（挂起时阻塞层已由 `reconcileComposerFullscreen` 退出 composer 全屏）。
3. 子 agent 抽屉打开时不再绘制旧的内联 `m.subagents.view(...)` 面板（从 `renderContent` 与 `relayout` 移除）；抽屉关闭时不保留其行。

---
## 9. 交互总表

| 场景 | 输入 | 行为 |
|---|---|---|
| 常驻状态栏 | 鼠标左键点击 `◈ N` 项 | 展开（或收起）子 agent 状态抽屉；点击其它可点块打开/切换 classic 抽屉并关闭子 agent 抽屉 |
| 子 agent 状态抽屉（无预览） | 鼠标左键点击状态行 | 打开该子 agent 预览；若已是当前预览目标则关闭预览 |
| 子 agent 状态抽屉 | 滚轮（在抽屉或状态栏上） | 上下移动抽屉选择（窗口跟随；预览打开时跟随目标）；在转录正文上仍滚转录 |
| 状态抽屉（已打开且 composer 空） | ↑ / ↓ | 上下移动状态行选择（窗口跟随；先按 ↓ 选第一行，先按 ↑ 选最后一行，沿用旧行为） |
| 状态抽屉（同上） | Enter | 打开选中行的预览（预览模式下改为此键在 composer 空时被预览消费，见下） |
| 状态抽屉（同上） | Esc | 先清除选择、焦点回 composer；无选择时关闭状态抽屉 |
| 预览打开（composer 空） | ↑ / ↓ | 在存活子 agent 间切换预览目标 |
| 预览打开（composer 空） | Enter / 点击预览区域 | 进入全屏 |
| 预览打开（composer 非空） | 普通字符/编辑键/↑/↓/Enter | 照常编辑/提交 composer（预览不消费，M-9） |
| 预览打开（任意 composer 状态） | Esc | 关闭预览并清选择 |
| 全屏 | Esc | 目标存活→回预览；目标已结束→退出全屏 |
| 全屏 | Tab / Shift+Tab | 切到下一个/上一个存活子 agent（watchID 不变，pin 原子移动） |
| 全屏 | ↑ / ↓ / PgUp / PgDn / Home / End / 滚轮 | 滚动正文；End 恢复尾部跟随；向上滚暂停跟随 |
| 全屏 | Ctrl+C / Ctrl+D | 保持全局行为（运行中中断、空闲退出） |
| 全屏 | 其它可打印键 | 吞掉，不写 composer |
| 阻塞层（ask/permission/compacting/picker/menu/toolView）出现 | 任意 | 阻塞层绘制并拥有按键；composer 全屏先退出（保留草稿）；底部区域照常绘制；全屏查看器挂起，结束自动恢复 |
| 无子 agent | 任何原按键 | 完全不变；常驻状态栏不含 `◈ N` 项，抽屉无法打开 |

注意：空闲且只有后台子 agent 时，↑/↓ 仍归 prompt 历史（D-11）；点击状态行即可进预览，进入预览且 composer 为空后 ↑/↓ 负责切换，Esc 退出后焦点回 composer。

---

## 10. 文件结构清单（O-3 完整清单）

```
internal/agentcore/
├── subagent_transcript.go        [NEW]   BlockVersion / Query / TranscriptBlock(含分片/Interrupted/Omitted/LiveCapped) /
│                                          Snapshot / 常量(页/长度/活跃块/spool 配额/内存/游标/pin/retired/snapshot) / sentinel
├── subagent_transcript_test.go   [NEW]   常量/JSON tag 与 wire 一致性锚点（跨包断言在 hostwire）
├── details.go                    [NEW]   DetailsDiff / ProjectToolResultText / DecodedBase64Len / JobIDFromDetails
├── details_test.go               [NEW]   map/string/RawMessage/[]byte/typed struct/nil/malformed；混合 text+image 顺序；
│                                          base64 长度（合法/padding/非法）；JobIDFromDetails
└── event.go                      [MODIFY] （如需）注释说明 SubAgentTranscriptBlock 与 SubAgentBlock 的对应；不改既有字段

internal/runtime/
├── subagent_digest.go            [MODIFY] digestBlock/fblocks/rev/instance/bytes/元信息(desc/startedAt/activity/done)、
│                                           字段级单调合并、ToolExecutionUpdateEvent 部分结果、权威落定替换、
│                                           活跃块 LiveCapped 上限、唯一 Interrupted 设置点(markDone)、孤立 tool_result 全量块、
│                                           compactionAccepted 共享判定、setIdentity/noteActivity/transcriptState()、
│                                           fit(childCap) 确定性归一化
├── spool_lock_posix.go / spool_lock_windows.go [NEW]  兄弟锁文件 jobs-<id>.lock 的独占非阻塞 OS 锁（flock(2) / LockFileEx，`//go:build` 分平台，与 internal/hostpath/lock_*.go 同语义；进程死亡内核释放；锁文件不在被重命名的目录内；K10-2 / K11-1）
├── subagent_spool.go             [NEW]   transcriptSpool：实例 JSONL 溢出文件（MkdirTemp jobs-*、<instance>.jsonl、0700）、注册表先建并锁兄弟锁文件再建目录、owner 诊断记录、reapOrphanSpoolDirs（持锁 rename→RemoveAll、孤儿锁清理；K10-2 / K11-1 / K11-2）、
│                                           追加/按 spoolRef 读取/文件当前占用配额 256 MiB（Reserve 64 MiB）与优先级/压缩回收扣减/
│                                           spoolIndex 去重（instance,seq,block.rev）/文件级压缩重写（`deadBytes > liveBytes` 或 `deadBytes > quota/8`）/每实例 `spoolGen`/`compacting`/`liveBytes`/`deadBytes`（K7-5/N7-8）/删除；
│                                           两阶段（锁外写盘）辅助
├── subagent_transcript.go        [NEW]   Transcript(ctx,id,q)：Release 短路、目标校验先于 pin、pin 移动、
│                                           live 与 retired 分支的 Unchanged(含 instance)/delta/全量、游标校验、
│                                           只含元数据+spoolRef 的不可变分页快照、精确字节记账装页、rune 二分、ErrTranscriptTooLarge
├── subagent_jobs.go              [MODIFY] Transcript(ctx,id,q)（pinSeqSeen 总序闸门同时约束非 Release 请求，K10-1/N10-1）、pins(按 watchID，满则拒绝 newcomer，目标校验后获取；同 id 复用保留)、spools map[uint64]*transcriptSpool（每实例 spool 状态唯一归属）、
│                                           retired(元数据+spoolFile/bytes)、snapshots(snapKey 表；只有 live pin 容量保护，per-watchID 单快照，
│                                           表 ≤16；续页刷新自身 TTL)、transcriptSlots 并发槽、releasedAt(PinSeq 迟到抑制)、
│                                           instanceSeq/snapSeq/now seam/spoolDir/spoolBytes(当前占用)/spoolIndex、
│                                           fit(childCap) 在 r.mu 外执行、watchChild/unwatchChild/Shutdown 清理
├── subagent.go                   [MODIFY] watchChild 传 desc/started/instance 进 digest；unwatchChild 触发 markDone+冻结 spool；
│                                           setChildActivity 走 digest
└── *_test.go                     [NEW/MODIFY] 见 §12

internal/agenthost/
├── subagent_transcript.go        [NEW]   可选接口 SubAgentTranscriptHost + *agentHost 实现 + 编译期断言
├── subagent_transcript_test.go   [NEW]   正常/未找到/关闭/ctx 取消/并发（不持 stateMu 复制文本）
├── errors.go                     [MODIFY] agentcore sentinel 同值别名 + ErrTranscriptUnsupported/ErrTranscriptForbidden
└── host_test.go                  [不变]  36 方法冻结；a0_review_test.go 可选 seam 模式为模板

internal/hostapi/
├── subagent.go                   [NEW]   WireSubAgentTranscriptParams / Block / Result / BlockVersion + 全部常量（含 MaxMetaRunes/
│                                          ActiveBlockCap/SpoolQuota/内存/pin/retired/snapshot/cursor） + reason
├── wire.go                       [MODIFY] MethodSessionSubagentTranscript 常量
├── schema.go                     [MODIFY] MethodTable 登记（Permission: "owner or history"）；HostMethodWireMap 不改
├── dto_guard_test.go             [MODIFY] wireDTORegistry() 新增 4 个 DTO
├── schema_test.go                [MODIFY] goldenExamples() 新增 4 个示例
├── testdata/golden/WireSubAgent*.json [NEW] 4 个 golden（-update 生成）
└── *_test.go                     [MODIFY] schema/映射/DTO guard/golden/method round-trip 自动覆盖

internal/hostwire/
├── subagent_transcript.go        [NEW]   ToWire/FromWire 快照、块、Known、参数组装
└── subagent_transcript_test.go   [NEW]   逐字段往返、空 Blocks 非 nil、Known/Params 往返、
                                             块与快照两级 JSON 字节等价、全部常量相等、无 panic

internal/hostmanager/
├── principal.go                  [MODIFY] methodPolicies[MethodSessionSubagentTranscript] = {need: needHistory}
├── dispatch.go                   [MODIFY] case 路由（带 ctx）
├── ops.go 或新 subagent_transcript.go [MODIFY/NEW] opSessionSubagentTranscript(ctx, lease, params)（参数/长度校验、sessionForRead、
│                                          capability 断言、预算 clamp、错误映射、wire 转换、后置条件、真实 Response+64B id 整帧硬检查）
├── errors.go                     [MODIFY] 映射 sentinel（带 reason）+ ctx 取消
├── subagent_transcript_test.go   [NEW]   经 Manager.Call 的完整矩阵（含真实帧大小、64B id、最大游标边界、Release 短路、fake 超 page）
└── methodtable_test.go           [MODIFY/自动] {} → INVALID_PARAMS 覆盖

internal/hostclient/
├── methods.go                    [MODIFY] SubAgentTranscript(ctx, params) 包装
└── methods_table_test.go         [MODIFY] 新方法 case

internal/hostremote/
├── host.go                       [MODIFY] Host.SubAgentTranscript + 编译期断言
├── subagent_transcript.go        [NEW]   mapTranscriptError（本地 preflight ErrPayloadTooLarge + WireError code/reason）与参数组装
└── *_test.go                     [NEW/MODIFY] 成功/逐错误映射/取消只停本地等待/迟到响应丢弃/错误码表/sessionId 捕获与 lease 重试复用/

internal/cli/tui/
├── toolcard.go                   [MODIFY] isTaskDispatch + taskDispatchLines + render 分支修复 + unbounded + cardInterrupted +
│                                          cardSections（分节行源，§8.8）；markdownBody 仅加 cardInterrupted 规则
├── toolcard_task_test.go         [NEW]    task dispatch 完整参数/多行/未知键/非字符串/rawArgs/回放/预算回归/命名 agent 不套用
├── toolcard_unbounded_test.go    [NEW]    包络 diff/todo/view/rawArgs/Markdown/context 无省略 + cardInterrupted 无假绿 + unparsed 样式 +
│                                          settled task 卡 body==result 回归（N-4）
├── rowsource.go                  [NEW]    blockRowSource / 小块缓存 / 16 KiB 分段 / 围栏安全 Markdown 分段 / cardRowSource /
│                                          rowIndex/chunkIndex（稀疏前缀）/ blockRowSource 三类实现 / lineWindow
├── rowsource_test.go             [NEW]    分段/分节一致性（任意区间拼接 == 全量渲染）、End/Home/随机偏移、索引内存/分配探针、
│                                          宽度变化与流式增长下的行数更新、>2048 行块不保留整块行
├── viewstore.go                  [NEW]    viewStore：RAM 预算 + 临时文件溢出 + 单块上限 + 磁盘配额 + 诚实 omitted + Close 清理
├── viewstore_test.go             [NEW]    小预算下 Set/Get/SpillUntil 往返字节相等、内存峰值 ≤ budget、物理磁盘 ≤ quota、
│                                          单块 > 上限 omitted、Close 删文件、mergeBlocks 内存适配器差分
├── subagentpanel.go              [MODIFY] 保留 metadata 行/顺序/选择/provisionalUntil；移除内联展开与 view/expandedLines/statusRowAt（迁移）
├── subagentstatus.go             [NEW]    子 agent 状态抽屉渲染、窗口平移、溢出、点击命中
├── subagentinspect.go            [NEW]    检查器状态机、请求身份/取消范围、bumpResync/pending 合并与重同步、预览抽屉、全屏有界窗口、
│                                          渲染缓存、watchID 稳定/pin 原子移动/Release
├── bottomchrome.go               [NEW]    共享底部几何分配器（输入行数显式参数、无环、totalRows/previewRows 分离）
├── subagent_jobs.go              [MODIFY] refreshLiveChildren() (bool, tea.Cmd) / retireUnregisteredRows() tea.Cmd 通知 onSubagentRetired(reason) 并把返回的 Release cmd 上抛（K10-3 / N10-2）；provisionalUntil；
│                                          retireSweep 从未 live 只移行
├── msgs.go                       [MODIFY] subagentTranscriptMsg + subagentIndexMsg（大块行数索引异步分批回填；命令只接收块值（不可变字符串头别名）与纯值 indexReq、只返回计数）
├── model.go                      [MODIFY] 常驻状态栏同步/子 agent 抽屉开关恢复、relayout 无环公式/renderContent/fullscreenRows(layout)/命中、键盘/鼠标路由、toolEndMsg/subagentDoneMsg/runEndMsg/spinnerTickMsg 调用点把 applyToolEnd/onSubagentRetired/refreshLiveChildren/retireUnregisteredRows 返回的 cmd 并入 tea.Batch（K10-3 / N10-2）、
│                                          挂起（底部照常绘制）、reconcileComposerFullscreen、spinner 帧推进条件、frame clock 条件、
│                                          异步 jobId 迁移、blockingOverlayActive/inspectorFullscreenVisible
├── resync.go                     [MODIFY] 调用 applyToolEnd/refreshLiveChildren/retireUnregisteredRows 时收集返回的 tea.Cmd 并入 cmds（K10-3 / N10-2）
├── resume.go                     [MODIFY] swapToSession(oldSID, res) (Model, tea.Cmd)（newSession/resumeSession 在 host 调用前捕获 oldSID）重置检查器 + sessionGen++ + 构造并返回 release pin cmd（显式旧 sid，releaseTimeout 5s）+ 立即 refreshLiveChildren；resumeSession 返回 tea.Batch(rel, focus)（K10-3 / N10-2）
├── new.go                        [MODIFY] newSession 在 m.h.NewSession 之前捕获 oldSID 并传入 swapToSession(oldSID, res)；返回 tea.Batch(rel, m.input.Focus())（K9-2 / N9-1 / K10-3）
├── frameassembly_test.go         [MODIFY] 镜像改用 bottomChromeLayout 并独立计数各组件实际行数、断言 reserved==painted 与末行归属
├── frameheight_test.go           [MODIFY] 新增子 agent 高度 0..15/1/7+ 子 agent/预览开合/队列/composer 内联与全屏的溢出与命中测试
│                                          （含极小终端 fullscreen composer 的显式分类断言）
├── subagentinspect_test.go       [NEW]    预览/全屏/滚动/切换/冻结/最终拉取/pending 身份与末页校验/Done+HasMore/Unchanged+Done/
│                                          错误矩阵/重同步/请求竞态/会话切换/死信/pending 期间 Unchanged 丢弃/pin 满不驱逐/
│                                          Release 不删 spool/响应目标错配/终态粘性/挂起与 composer 全屏阻塞层/安全滚动与内存探针
├── subagentstatus_test.go        [NEW]    行渲染/截断/窗口/溢出/选择/点击/小高度降级/逐字节恢复
└── subagent_jobs_test.go / model_test.go / remote_equivalence_test.go [MODIFY] 迁移/等价/回归

# Host fake：无需改动（可选接口方案；不新增 Host 方法）。仅在需要测检查器的测试里提供可选接口的测试 host。
# g13 / resume / reload / statuspanel / frameheight 既有测试保持通过（classic 路径逐字节不变）。

docs / 契约:
README.md                           [MODIFY] TUI 章节：常驻状态栏与子 agent 状态抽屉规则、查看器键位/鼠标、task 卡完整参数、已结束不可重开/进程隔离限制、
                                             内存/spool 上界说明
tasks/spec-host-standard-interface.md [MODIFY] 方法表增补只读方法 session.subagentTranscript 与 4 个 DTO；注明不新增 capability、
                                               不改变 Host 接口（可选能力）；不改既有条目
CHANGELOG.md                        [MODIFY] [Unreleased] 新增条目（英文）
docs/architecture.md                [MODIFY] 数据流补充常驻状态栏与子 agent 状态抽屉/按需转录查询/实例 spool/viewStore
docs/harness-capability-matrix.md   [MODIFY] **必改**：按文档要求更新子 agent 可观测性相关行（不再「如涉及」）
tasks/spec-tui-subagent-display.md  [本文件]
```

注意 guard 清单：
- `hostmanager/guard_test.go`：`TestAgenthostDoesNotImportTheWireContract`（agenthost 不 import hostapi/hostwire/hostconvert/hostmanager）仍成立（可选接口只用 agentcore+context）；`TestConvertersStayLeaf` 不变（hostconvert 未改）；`TestManagerDoesNotReachIntoATransport` 不变。
- `hostwire/deps_test.go` 不变（新文件只用 hostapi/agentcore/stdlib）。
- `hostclient/guard_test.go` 不变（新增方法只用 hostapi）。
- `cli/tui/layers_test.go` `allowedInternal` 不变（TUI 只新增 agentcore/agenthost 使用；`viewStore` 用标准库 os/encoding/json）。
- `agenthost/host_test.go` 36 方法不变；`agenthost/a0_review_test.go` 与 TUI `readonly.go`/`resync.go` 的可选 seam 是模板，不改；
  `hostapi/mapping_test.go` Host 方法映射不变（无新增 Host 方法）。
- `hostapi/dto_guard_test.go` 的 stdlib-only 规则：`subagent.go` 只声明常量/DTO，不 import agentcore。

---

## 11. 关键流程时序

### 11.1 打开预览并首次拉取

```
用户点击状态行 (id=call-1) / 运行中 Enter
  └─ TUI: watchID 稳定（首次进入生成）；inspector.mode=preview, targetID=call-1, targetGen++, cancel 旧请求、丢旧 pending
       ├─ 立即 fetch(rev=0, instance=0, known=[], cursor="", pin=true, watchId, pinSeq=++inspector.pinSeq, pageBytes=0)  [kind=poll]
       └─ frame clock 保持运行（inspectorNeedsClock()=true）
hostremote: sid := req.sessionID; if sid == "" { sid = sessionIDValue() }（K10-OBS-1）; → session.subagentTranscript {sessionId:sid,id:"call-1",rev:0,pin:true,watchId,pinSeq:1}
hostmanager: needHistory gate → sessionForRead → 断言 SubAgentTranscriptHost → pageBytes clamp → jobs.Transcript(ctx,id,q)
runtime: 先查 live[call-1]（存在才获取/续期/移动 pin）→ q.Rev==0 → 生成元数据快照
         → 先估单页：装得下则**不冻结、不写 spool**，直接精确字节记账装页（Resync=true, HasMore=false）
         → 多页：流式冻结/复用 spool 引用（逐块）；精密记账装页：首页（Resync=true）；装不下全部块则存 snapshots(s-1)，HasMore=true+NextCursor
TUI: subagentTranscriptMsg(req 匹配；snap.ID==targetID) → HasMore → pending{expectedCur, store} → 立即发 transcriptPage（同游标）
     最后一页 → 校验无 More/NextCursor 空/身份一致 → 一次提交 view（采纳 pending.store）；预览抽屉画 header + 前 previewContentRows 行
     下一次 tick 以 rev + instance + Known(最后≤16块) 增量拉取
```

### 11.2 流式增量

```
子 loop MessageUpdateEvent(text 增长)
  → digest.streamAssistant: full.Text 前缀扩展（textBaseRev/textBaseLen 保持），block.rev=++d.rev
  → 若驻留超过 childCap：仅截活跃块前缀（ActiveBlockCap=2MiB）并置 LiveCapped（落定后替换）
子 loop ToolExecutionUpdateEvent(partial result 增长)
  → digest.updateTool: full.Result/Diff 更新（ResultDone=false 期间），rev++（裁剪前数据，可能暂时较大）
frame clock tick (120ms)
  → TUI fetch(rev=oldR, instance, known=[...最后≤16块], pin=true, watchId, pinSeq=++inspector.pinSeq)
runtime: q.Cursor=="" && q.Instance==instance && q.Rev<rev → delta 变更块 = block.rev > oldR
         block3: known.Rev=R >= textBaseRev 且 textBaseLen<=L<=len(Text) 且 rune 边界
           → {seq:3, rev:R+1, text:Text[L:], textStart:L, textPresent:true, 其它字段完整}
         精确字节记账：≤ pageBytes → 单页 delta（HasMore=false, fieldMore=false）
         若超预算 → 升级 pinned 全量快照：Resync=true + 第一页 + cursor（pending 消费至末页）
TUI apply: 合并 Text（Start==L → append）进 viewStore；仅重渲染块 3（streamRender 增量或分块行源）；follow → 滚到底
```

### 11.3 子 agent 结束（全屏打开且被 pin）

```
子 loop DrainStream 结束 → 最后一次 digest 更新 → final emitProgress
  → runChild 返回：defer unwatchChild（先于 End defer 执行）
       → digest.markDone(): done=true; Interrupted=true for tool_call&&!ResultDone; 保留 LiveCapped; rev++
       → 剩余未溢出正文冻结入实例 spool（失败则块 Omitted）
       → SubAgentJobs: live→retired（保留 instance/rev/元数据/spoolFile；按 watchID 的 pin 保护不淘汰）；SubAgentEndEvent 随后发出
TUI: subagentDoneMsg / snapshot retire → onSubagentRetired(id, retireObserved)
       ├─ 从状态抽屉移除行（最后一个时抽屉自动关闭、`◈ N` 消失）
       ├─ preview: 关闭抽屉、closeInspector(retireObserved) 构造 Release cmd 并作为 onSubagentRetired 返回值交回 bubbletea（releaseSubAgentPin(m.currentSessionID(), targetID, watchID, ++inspector.pinSeq)）
       └─ fullscreen: 结束态 → 若已有 final pending 不打断；否则丢非 final pending，取消 poll/page，
                       立即 transcriptFinal(Pin=true, WatchID, PinSeq=++inspector.pinSeq, 当前 rev/instance/known)
runtime: Transcript 命中 retired：目标存在后才获取/续期 pin；q.Instance==retired.instance 且 q.Rev==retired.rev → Unchanged；
         q.Rev<retired.rev → delta（变更块+Known append）；q.Rev==0 → 全量（可多页，元数据+spoolRef）
         Done=true；若多页 → 首页 HasMore=true 建 pending{fromFinal:true}，不冻结
TUI: 末页提交 → frozen=true, finalPending=false；header「已结束」；停止轮询，但 frame clock
     若还有 active 子 agent 继续转；已冻结且无 active → 自然停止（无定时器）
     （若最终响应为 Unchanged+Done：同样立即 frozen=true, finalPending=false，不重试到超时）
用户继续滚动阅读（lineWindow 有界按需渲染；viewStore 受 RAM/磁盘预算）；Tab 切到存活目标（watchID 不变，pin 原子移动）；
Esc 退出全屏并 closeInspector(...) 返回 Release cmd：releaseSubAgentPin(m.currentSessionID(), targetID, watchID, ++inspector.pinSeq)（只清 pin 与快照，不删 spool）
```

### 11.4 异步启动调用 → jobId 迁移（M-7 / N-8）

```
ToolStart(call-1, task) → subagents.add("call-1", desc, provisionalUntil=now+5s) ; 预览可能已打开 target=call-1
子 agent startBackground 返回 job-1 → ToolEnd(call-1, details={jobId:"job-1"})
TUI applyToolEnd("call-1", ...):
  agentcore.JobIDFromDetails → "job-1" != "call-1" → 迁移行 call-1 → job-1（保序/保 desc/start；
      provisionalUntil = now+5s，因 job 尚未 watchChild）；tombstone call-1；不调用 onSubagentRetired("call-1")
  若 inspector.targetID=="call-1" → targetID="job-1", targetGen++, 取消旧请求, 丢 pending, view.instance=0,
      ended=false, finalPending=false, 立即拉取（Pin=true, 同一 WatchID, PinSeq=++inspector.pinSeq）
runEndMsg → retireUnregisteredRows：job-1 的 provisionalUntil > now → 跳过（不被扫掉，修复 N-8）
子 job goroutine 稍后 watchChild("job-1") → liveSeen 加入 job-1 → 首个 progress 覆盖 provisional
job-1 真正结束（SubAgentEndEvent）→ onSubagentRetired("job-1", retireObserved) → 若全屏则最终拉取/冻结
（若宽限过期后子 agent 才注册：retireSweep 从未 live 只移行，不冻结；重新收养后恢复轮询，MiniMax N-3）
```

### 11.5 会话切换（/new、/resume，本地保留后台 jobs）

```
swapToSession:
oldSID := currentSessionID()（newSession/resumeSession 在调 m.h.NewSession/Resume 之前捕获）
swapToSession(oldSID, res) (Model, tea.Cmd):
  rel := releaseSubAgentPin(oldSID, targetID, old watchID, ++inspector.pinSeq)（仅此一次；显式旧 sid 命中旧会话，K9-2/N9-1；releaseTimeout 5s，K10-4）; sessionGen++; cancel current; resetSubagentInspector()（自身不发 Release；清 views/store 文件、pending、window、索引；watchID 置空下次生成）
  subagents = {}; liveSeen = nil
  … replay history …
  _, rcmd := refreshLiveChildren()  ← 立即 (本地 h.jobs 跨会话存活，g13) 重新收养仍存活的 rows（并给它们 provisionalUntil=now+5s）
  return m, tea.Batch(rel, rcmd)    ← 调用方 newSession/resumeSession 再并入 m.input.Focus()（K10-3 / N10-2）
  若仍有存活 rows → 常驻状态栏立即出现 `◈ N` 项（抽屉默认关闭）；ensureFrameClock 在 Update defer 重新武装
  若曾打开预览/全屏 → 已重置为 none；用户可重新点击新列表
远程 host：新 session 由 factory.NewSession 组装（独立 jobs）→ 新会话列表为空
（旧 watchID 的 Release 只清 pin/快照；本地仍存活子 agent 的实例 spool 不受影响）
```

---

## 12. 测试计划

### 12.1 单元 / 集成测试

**通用 hermetic 测试规则（K10-6 / N10-OBS-6，适用于本节所有用例）**：
- 凡构造触达 spool（`$PIGO_HOME/subagent-spool`）、session store、trust 的 runtime 测试，**在构造被测对象之前**执行 `t.Setenv("PIGO_HOME", t.TempDir())`（或使用注入的 `spoolRoot` seam 指向 `t.TempDir()`）；不得触碰开发者真实 `~/.pigo`。
- 并行用例（`t.Parallel()`）各自独立 `t.TempDir()`；共享同一 spool 根仅允许出现在「并发 reaper/跨进程归属」这一被测主题内。
- TUI 用例使用统一 harness（`newTestHarness` / `newTestHarnessWithFakeHost`、`screenRows` / `screenTextOf`），`viewStore` 临时目录注入 `t.TempDir()`。
- 全部同包（`package runtime` / `package tui` 等），无真实网络、无真实 provider；子 agent 用 faux provider 或直接构造 digest/jobs。
- **哨兵测试**：把外层 `PIGO_HOME` 指向含一个形似活 spool 目录的哨兵树，跑完本节新增的 runtime spool 测试后断言哨兵树逐字节未变，且所有创建物都在各自 `t.TempDir()` 下。

**task 工具卡（`toolcard`）**
- 折叠与展开的 `task` 卡都包含所有下发键（固定顺序 + 未知键字典序）与完整值；`description` 即使出现在 header 也在 dispatch 区完整出现。
- 多行 prompt/system_prompt（空行、缩进、长行、CJK）完整出现并正确缩进换行；非字符串值（tools 数组、数字、bool）按紧凑 JSON 精确显示；缺失可选键不出现；无 `… N more args`。
- 修复回归：`task` 卡走 Markdown 报告分支时仍渲染 dispatch 区；报告预算仍是 10/40 行；`headerOnlyArgs` 未破坏其它工具；**settled task 卡仍 `body == result`（`markdownBody()` 对 `cardRunning`/`cardSuccess` 为 true，只在 `cardInterrupted` 为 false，N-4 回归）**。
- 日志回放（`newToolCard` 从持久化参数重建）同样完整显示。
- 命名子 agent 工具（如 `researcher`）不套用 dispatch 区（O-4 回归）。
- rawArgs 未解析：`args (unparsed)` 标题 `lineDim`、正文 `lineBad`、unbounded 下无 `… more` 提示（n-13）。
- 其它工具、`task_output`、compaction 卡的既有渲染快照不变（按现有测试断言）。

**agentcore details / transcript 类型**
- `ProjectToolResultText` 混合 `[text A, image, text B]` 按顺序输出且图片占位含 MIME/解码字节；`DecodedBase64Len` 合法/padding/非法输入回退；`DetailsDiff` 覆盖各类形状（含 typed struct 往返、nil、缺 key、非字符串）；`JobIDFromDetails` 同覆盖，绝不 panic。
- `SubAgentTranscriptSnapshot` 与 `Snapshot.Blocks` 的 JSON tag 与 wire 一致（hostwire 测）。

**runtime 全量 digest（m-1/m-5/M-4/M-6/N-4/N-6）**
- 初始链：prior（user/assistant/tool call/result/compaction/image）+ prompt → 全量块内容、Seq 与 metadata **逐块一一对应**（表驱动断言 Seq/Kind 流）。
- 流式文本/思考：前缀增长（append 语义）、非前缀改写（base 重置）、空块、多 content block 索引；`rev` 单调；同值写入不递增 rev。
- **`Interrupted` 不早置（M-6 回归）**：`MessageEnd` 后 tool_call 块为 `Done=true, ResultDone=false, Interrupted=false`；执行期间 `ToolExecutionUpdateEvent` 不置 `Interrupted`；只有 `markDone()` 对未结果 call 置 `Interrupted=true` 并 `rev++`；已 `ResultDone` 的块不受影响；重复 markDone 幂等。
- **`ToolExecutionUpdateEvent`（N-4）**：update→update→End（Result/Diff 更新、ResultDone 保持 false、rev 增长）；End→迟到 update（忽略）；update 到未知 call（忽略）；update 后空成功 End（Result 清空、ResultDone=true、Failed=false）。
- ToolEnd→迟到 partial：`Result/ResultDone/Failed/Diff/Done` 不被 partial 回退；`ResultDone` 后忽略 partial Result；重复 ToolExecutionEnd 幂等/仅在变化时 rev++；空成功结果合法；`DetailsDiff` 从 `e.Result.Details` 提取（含 map/typed/回放形状）且 `ToolResultMessage.Details` 已传递。
- **孤立 `tool_result` 全量块（N-6）**：无匹配 call 时 `Kind=tool_result`、`Result`/`Diff`/`Failed`/`Done`/`ResultDone` 完整填充；重复同 id 仅更新变化；渲染断言正文与 diff（不只是 Seq/Kind）。
- 活动/token/描述/实例变化使顶层 rev/元信息正确；CompactionEvent：`compactionAccepted` 共享判定（含空成功 summary）。
- 图片块不携带 base64，MIME/字节正确；描述/活动单行化并截断 512 rune。
- **按需 rehydrate 与并发槽（N-1 / N4-2）**：
  - 已溢出 100 MiB 转录：`Unchanged` 轮询 spool 读计数 == 0；delta 只读变更块（读计数 == 变更块数，未变块为 0）；
  - 一次 `Rev=0` 首页请求的峰值分配探针 ≤ 页预算 + 一个块记录（`testing.AllocsPerRun`/运行时内存读取计数 seam），且不把整转录读入内存；
  - 多页全量同步的流式冻结：每块至多读一次写一次，常驻 ≤ 页 + 一个记录；冻结记录按 `(instance,seq,rev)` 去重（同一请求重放/重试不重复写、不重复扣配额）；
  - 并发槽：第 3 个并发非游标请求在取槽处阻塞，取消其 ctx 后立即返回 `ctx.Err()`（不读 spool）；游标续页不占槽；
  - 吞吐/退化 negative control：`Rev=0` 后成功的请求不计入 `resyncs`。
- **spool 配额回收与优先级（N-2 / N5-2 / R5-7 / R5-12）**：
  - `spoolBytes` == 文件内全部记录（存活 + 未压缩死记录）字节和：退休过期删除后 `spoolBytes` 回落、新溢出成功（累计写入用尽但回收配额可再用）；
  - child A 持续溢出耗尽 live 可用配额（`quota - Reserve`）→ child B 的退役冻结仍成功（使用 Reserve），A 的已落定块 `Omitted`；
  - 快照淘汰/释放后引用计数归零的记录标记为死记录并在文件级压缩后删除并扣减；压缩重写后文件大小 == 存活字节、`spoolBytes` 回到存活字节；
  - **死字节触发压缩**：持续流式写入大结果触发多次全量同步（同一块 rev 不断变化产生新记录）→ 文件大小 ≤ 2 × 存活字节（+ 至多一条待触发压缩前的记录；或实现为追加后立即评估触发则无此余量，K7-8）、`spoolBytes` 回到存活字节、所有块仍可完整读回；单次写入无替换 negative control `deadBytes == 0`；
  - **单页全量同步不冻结**：小转录首次 `Rev=0` 单页返回后 spool 写入计数为 0（R5-13）；
  - **冻结与压缩交错（K7-4 / K8-1）**：强制压缩与另一次多页全量同步的冻结交错——**两条路径都测**：(a) 记录已写、快照尚未入表（新写路径）；(b) 记录已存在（`spoolIndex` 命中、`refs == 0`）被冻结复用、快照尚未入表（复用路径，K8-1 新谓词与旧版差异所在）→ 快照仍可完整读回、无 `Omitted`（冻结期间 `refs++` 保护，新写与复用都计数）；
  - **压缩与追加/读并发（K6-6 / N6-O9 / N7-3）**：强制压缩进行中追加新记录 → 压缩结束后该记录仍可完整读回；压缩同时游标续页/增量/全量同步读同一实例 → `-race` 无竞态、无错读/关闭竞态、无假 `Omitted`（按 `spoolGen`/`key` 校验重取；所有 `spoolRef` 可变字段访问均在 `r.mu` 下）；
  - **`releasedAt` 有界（N6-5）**：插入 > 16 个 watchID 的 Release 后映射 ≤ 16；超过 5s 后条目被清理；超过 5s 才到的迟到 `Pin=true` 可重新获取 pin。
  - **`pinSeqSeen` 乱序保护（K9-3 / N9-3）**：`Pin(W, PinSeq=N+1)` 后到达的 `Release(W, PinSeq=N)` → 被忽略（pin 仍持有、`releasedAt[W]` 未写）；其后 `Release(W, PinSeq=N+2)` 正常释放。**过期非 Release 请求（K10-1 / N10-1 / K11-3，按 §6.3 第 0 步判定表逐行覆盖）**：A 上 `Pin(W, A, PinSeq=1)` 挂起 → B 上 `Pin(W, B, PinSeq=2)` 先应用（pin→B，B 多页快照 `s-1` 建立）→ 释放 A 的旧请求重放：断言 `pins[W].targetID == "B"`、`s-1` 仍存在、旧请求响应 `Pinned=false`、B 下一次游标续页仍成功（不返回 `ErrTranscriptCursorExpired`）；再测 B 已 retired 且 retired 表受压情况下 A 的旧请求不能淘汰/释放 B（最终分页完整取回）；**相等 PinSeq 跨目标（K11-3）**：`Pin(W, A, PinSeq=1)` 应用（A 多页快照已建）后，同 `PinSeq=1` 但目标 B 的请求到达 → 判定表「重复/幂等」行：**不移动 pin（仍 A）、不删除 A 快照、不创建 B pin、响应 `Pinned=false`**（B 无 pin），`pinSeqSeen[W].seq` 保持 1；**相等 PinSeq 同目标重试**：`Pin(W, B, PinSeq=2)` 重复到达 → 仅刷新 `expiresAt`，不移动、不新增/删除快照，`pinSeqSeen[W].seq` 保持 2；**`Pin=false` 的普通读取与游标续页同样受闸门约束**（K11-3）：构造 `WatchID=W, PinSeq=1 < seen` 且 `Pin=false` 的 delta/全量/游标请求 → 不触碰 pin 与快照、不推进 seq、正常返回数据；**`PinSeq==0` 旧客户端**仍只走 `releasedAt` 同目标回退，不受总序闸门影响；**并发**：两个 goroutine 同时发 `Pin(W,A,1)` 与 `Pin(W,B,2)`（HTTP/socket 路径各一）→ 最终 pin 必须属于 B 或（若 A 先应用）B 后应用覆盖之，绝不出现「B 已应用后 A 又覆盖」的最终态。**清理不淘汰活跃 watchID**：对持有 pin 的 watchID 插入大量其它 watchID 的 Release 并推进时间 > 5s 后，`len(pinSeqSeen) <= 2*SubAgentPinMax(16)` 且持有 pin 的 `W` 条目仍在（乱序保护不丢失）；非 pinned 且年龄 > 5s 的条目被 prune。`releasedAt` 与 `pinSeqSeen` 共用 watchID 集合、同为 ≤ 16。
- **内存溢出与活跃块上限（M-5 / R3-m4 / n-8）**：设小 `ChildBudget`/`AggregateBudget`（测试 seam 可注入）：
  - 超过 `childCap = min(ChildBudget, AggregateBudget/n)` 的已落定块写入 spool 后内存 `bytes` 回落、正文可完整读回；
  - `n` 个 live 子 agent 同时增长时各自上限随 `n` 收紧（注册/注销触发 `fit`），合计驻留 ≤ `AggregateBudget`；
  - 只有一个超大活跃块（运行中工具持续发 `ToolExecutionUpdateEvent` 且 `MaxResultBytes=-1` 场景模拟）超过 `ActiveBlockCap` → 实时正文只留前缀并置 `LiveCapped=true`、`rev++`；落定 `ToolExecutionEnd` 携带完整结果 → 替换原文、清 `LiveCapped`、整块溢出 spool 或 `Omitted`；
  - spool 不可用（目录不可写）→ `Omitted=true` + 原因，`rev++`；spool 配额（注入小配额）达到 → 新块 `Omitted` 且不再增长；retired 过期/`Shutdown`/同 id 复用删除 spool 文件；**`Release` 后 spool 文件仍存在且可读**；长时单子 agent 持续大输出时驻留内存有界（虚拟/测试用较小预算验证）。
  - **孤儿 spool 回收（K10-2 / K11-1 / K11-2）**：在 `t.TempDir()` 下构造 spool 根：注册表 A 溢出后**不调用 `Shutdown`** 直接丢弃（模拟崩溃：用 `releaseSpoolLockForTest` 释放锁句柄但保留 `jobs-A.lock` 与 `jobs-A/`，并回拨 `os.Chtimes` 使锁文件 `ModTime` 早于 10m），启动注册表 B → 断言 A 的目录被回收（先 rename 为 `jobs-A.reap-*` 再删，最终不存在，锁文件在解锁关句柄后被删）、B 自己的目录与锁文件保留且可写；**活目录不误删**：注册表 B 存活（持 `jobs-B.lock` 锁）时，新注册表 C 的 reaper 扫描不得删除 B；两个 reaper 并发扫描同一死目录 → 只有一个在锁竞争处胜出并在**持锁期间**完成 rename + `RemoveAll`，另一个跳过且无错误 panic/无二次 rename（用注入 gate 在 rename 后、RemoveAll 前暂停 R1 再启动 R2 验证排除覆盖到删除完成，K11-2）；`.reap-*` 遗留目录（模拟 reaper 在 rename 后崩溃、锁已释放）→ 同一 `jobs-A.lock` 的后续 reaper 在持锁下直接 `RemoveAll`；孤儿锁文件（目录已不存在）→ 年龄 > grace 且可加锁时被删除；锁文件 `ModTime` 年龄 ≤ `SubAgentSpoolReapGrace(10m)` → 跳过；**目录存在但锁文件缺失** → 跳过 + `diag.Diagf`；目录不可写/锁调用返回 `ENOLCK`/`EOPNOTSUPP`（可注入 fake locker）→ 保守跳过并 `diag.Diagf` 一次，目录保留；锁文件在锁句柄打开期间**从不被 rename/删除**（Windows 兼容断言：测试 fake locker 记录 open 期间对锁路径的 rename/remove 必须为 0；K11-1）；`Shutdown` 成功路径（`RemoveAll` 成功）后目录已删且锁文件才被删除、锁已释放；**Shutdown 删除失败可回收（K12-1）**：向 `Shutdown` 注入一次性 `RemoveAll` 失败 → 断言目录与 `jobs-<id>.lock` 均保留、OS 锁已释放、`diag.Diagf` 一次；回拨锁文件 `ModTime` 使 age > grace 后启动新注册表 → 残留目录按①–④被回收、锁文件随后删除；连续 N=3 次失败 Shutdown 后启动一个新注册表 → 全部回收无累积；**多次崩溃不累积**：循环 N=5 次「创建→溢出→丢弃」，之后启动一个新注册表 → 仅剩它自己的一个 `jobs-*` 目录 + 一个锁文件，`sum(dirSize) <= quota`；**根目录不删**：回收后 `$PIGO_HOME/subagent-spool` 仍在（0700）。
- `fit()` 终止性：只剩活跃块时被截到 `childCap` 内；全部截空后 `bytes=0`；重复调用幂等。

**SubAgentJobs.Transcript / 生命周期 / pin / retired / snapshots**
- 无 cursor：`Unchanged` 快路径（`Rev` 与 `Instance` 都相等）、`q.Rev > rev` → Resync、`Instance` 不匹配 → Resync（n-12）、`q.Rev < rev` → 仅变更块。
- **retired 分支（Kimi N-6 / MiniMax N-6）**：retire 一个 >1 MiB 转录，用 `Pin=true` + `Unchanged`/delta/全量+游标翻完，结果与 live 时一致；`Done=true`；过期后 `ErrNoSuchSubAgent`。
- append 规则：已知 rev/长度合法 → 仅后缀；长度非法/越界/非 rune 边界/rev<base → 完整；Known 超过 16 → 只用最后 16；重复/未知 Seq 忽略；块 rev 变但内容未变 → 完整字段替换、标志更新；**delta 恒单页且无 fieldMore**。
- 全量同步：`Rev=0` 多页；续页 cursor 只读不可变快照；多页期间 live 变更不影响已建快照；游标过期/未知/被淘汰 → `ErrTranscriptCursorExpired`；**游标跨目标/跨 watchID/版本错/偏移越界或非 rune 边界/`m` 保留位 → `ErrTranscriptCursorExpired`，绝不返回另一目标数据（Kimi N-5）**；游标编码最大长度 ≤ 512（n-1）；重试同一游标幂等（n-9：不要求严格前进）；**响应 `ID` 恒为 target id（`snapKey` 绝不出现在响应，N-11）**；续页刷新自身 TTL（N-10：未受 pin 保护的慢速分页（每页间隔 < 60s）不因 TTL 过期循环，且同一时限内仍受 8 槽容量淘汰）；续页快照被淘汰 → `ErrTranscriptCursorExpired`。
- **整结果字节预算与精确装页（B-4 / R3-B1）**：
  - 小 `PageBytes` 下大块（含 CJK/引号/换行转义/控制字符 `\u00XX`）跨多页完整取回且拼接等于原文；
  - **每页 `len(json.Marshal(snapshot)) <= pageBytes`**，且用**精确字节记账**差分断言记账长度 == `json.Marshal` 长度（随机化块/字段/标志/元信息，含非 ASCII 与控制字符、`<`/`>`/`&`、U+2028/U+2029、孤立非法 UTF-8 字节、合法 U+FFFD、纳秒精度 `time.Time`；`jsonEscapeAt(s, i)` 字符串级表驱动差分）；**控制字符边界（K10-5）**：`\n`/`\r`/`\t` 单独重复 N 次时原始记账为 N、编码后 2N（额外 +N），构造「按原始字节恰好填满 `pageBytes` 但真实编码超 N 字节」的候选必须被装页拒绝（不得触发终态 `ErrTranscriptTooLarge`）；`jsonEscapeAt` 对 `"`/`\`/`\n`/`\r`/`\t` 返回 outBytes=2, consumed=1；其它 C0 控制字符与 `<`/`>`/`&`/U+2028/U+2029 返回 6；断言 `len(json.Marshal(candidate)) == accounted <= pageBytes`（含混合 CJK/转义/非法字节）；
  - **稀疏转义列表**（N4-8）：`jsonStringLen` 对任意 rune 前缀与 `json.Marshal` 前缀结果一致；表大小 O(#escaped)（1 MiB 纯 ASCII 字段表为空；含 N 个需转义字符时表长 == N）；
  - **零单位/元信息页（N-4）**：0 块转录在小 pageBytes 下返回单页 `Blocks:[]` 且 `HasMore=false`；固定元信息自身 > pageBytes → `ErrTranscriptTooLarge`；首页第一个单位连 1 rune 都装不下 → `ErrTranscriptTooLarge`（不 panic、不触发后置断言）；
  - **边界页**：构造内容使「无游标的候选恰好装下、加入真实 NextCursor 后超出」的边界 → 实测装页必须把该单位退回下一页；断言返回页含真实 `NextCursor` 后仍 ≤ 预算；
  - **非 O(page²)**：2000 个小块在 64 KiB 页预算下每页都 ≤ 预算且完整取回，且每页 `json.Marshal` 调用次数为 O(1)（代数计数 seam 或 benchmark/alloc 断言，不随页内块数线性增长）；注入小 `renderChunkBytes` 不影响 runtime；
  - 单块大于预算不丢字节；空页连 1 rune 都装不下 → `ErrTranscriptTooLarge`；续页不重发已发字段；页边界 rune 边界；续页沿用快照创建时的 pageBytes（调用方传不同 PageBytes 被忽略，n-9）；末页 `NextCursor==""`。
  - **快照不持有正文**：多页全量同步后，`snapshots` 表的 `pinnedSnapshot` 内存中无正文字符串（探针/反射检查 `blocks` 仅元数据与 `spoolRef`）；续页从 spool 读回完整内容；快照表总量 ≤ `SubAgentPinMax + SubAgentSnapshotCap = 16`。
- delta 超预算 → 升级 pinned 全量 Resync（多页）；delta 正常恒单页 `HasMore=false`。
- **pin（M-3 / R3-M1 / R3-M4）**：
  - **目标校验先于 pin**：对 8 个不存在的 id（或 startup 未注册 id）发 `Pin=true`（各自 watchID）→ 均 `ErrNoSuchSubAgent` 且 `len(pins)==0`；随后第 9 个合法查看者 `Pinned=true`；startup 注册后同一 watchID 再查成功获取 pin。
  - 按 WatchID 归属；`Pin=true` 刷新；9 个独立 WatchID 依次 pin 合法目标 → 第 9 个 `Pinned=false`，前 8 个的 pin 与 retired **均不被驱逐**；
  - **watchID 移动**：同一 watchID 先 pin A（多页快照 s-1），再 pin B → pin 移到 B、s-1 被删除（旧游标 `ErrTranscriptCursorExpired`）、A 的 retired 不再受该 watchID 保护；同一 watchID 仅 1 个 pinned 快照；
  - **未受保护快照硬上限**：12 个无 pin（或 `Pinned=false`）watchID 各自开始多页同步并持续续页 → 未受保护快照数 ≤ 8（总有 ≤8 个不被容量淘汰），表总量 ≤ 16；淘汰旧快照的游标返回 `ErrTranscriptCursorExpired`；未受保护快照的 TTL 由续页刷新（不因 TTL 循环过期），但不受容量保护（仍按创建时间 8 槽淘汰，R5-2）；
  - **`Release` 与迟到 `Pin=true` 的顺序判定（R5-8 / N5-4）**：`Release(PinSeq=n)` 后到达的 `Pin=true, PinSeq <= n` 迟到请求 → `Pinned=false`（且不占槽、不保护 retired）；`Release` 后 1s 内新请求 `Pin=true, PinSeq > n`（重开预览或切换目标）→ **正常获取 pin**（`Pinned=true`）；`Release=true, Pin=true` 自携请求（`PinSeq == n`）→ 自身不被重新 pin（`Pinned=false`）；`PinSeq==0` 旧客户端回退：5s 内同目标抑制、不同目标不抑制；**`closeInspector` → 1s 后对另一目标重新打开预览：`pinSeq` 不回退（首请求 `PinSeq = N+1`）→ `Pinned=true`（N7-1）**；`Release` 超过 5s 后到达的更早 `PinSeq` 的 `Pin=true` 重新获得 pin（年龄检查，N7-1）；
  - 受 pin 保护的快照不被容量淘汰；`Release=true` 释放该 watchID 的 pin 与快照，**spool 文件与其它查看者的 pin/快照保持不变**（断言文件存在、另一查看者可翻完且无 `Omitted`）；unpin/过期后按容量淘汰最旧；超字节预算与 TTL 不淘汰受保护 retired；`Shutdown` 清空并删 spool 目录。
  - **`Release && !Pin` 短路**：不读 spool、不建快照、返回空 Blocks 且 `Pinned=false`（正文读取探针为零）。
- `unwatchChild` 转 retired（`markDone`）且 live 移除；同 tick 多次结束 3–5 个 + 目标最终拉取被阻塞时目标端到端可翻完；activity/description/token 来源与 `LiveSnapshot` 一致；`nil` jobs 安全；`ctx` 取消在 spool 读取间立即返回（阻塞读 seam）。
- **同 id 复用**：新 `instance`；旧客户端 `Rev`/`Instance` 不匹配得到 Resync 或 `ErrTranscriptCursorExpired`；旧 retired/spool/快照删除。
- **锁序/并发**：`watchChild`/`unwatchChild`/`setChildActivity` 与 `Transcript` 并发运行（`-race`、多 goroutine 循环）无死锁/竞态；子 agent 事件路径的 `fitLiveDigest` 与注册/注销触发的 `fitAllLive` 并发调 `fit()` 也由每 digest 的 `fitMu` 串行（`TestTranscriptConcurrentFitRegistrationAndEvents`）；spool 写盘不在 `d.mu` 内（探针：写期间另一个 `snapshot()` 不被阻塞）。

**agenthost**
- `var _ SubAgentTranscriptHost = (*agentHost)(nil)`；正常返回/`ErrNoSuchSubAgent`/`ErrClosed`/ctx 取消；**忽略传入的 `sessionID`**（`/new` 后带旧 sid 仍命中存活的同一 jobs 注册表，g13，K9-2 / N9-1）；不在 `stateMu` 内复制全量文本（并发测试或对照评审+测试）；`Host` 36 方法守护不变。

**hostapi / hostwire / hostmanager / hostclient / hostremote**
- hostapi：4 新 DTO 加 registry/golden/method round-trip/字段规则；`MethodTable` 含新方法且 Permission `"owner or history"`；`HostMethodWireMap` 不变；`AllCapabilityNames` 不变；无新能力字符串；`subagent.go` 仍 stdlib-only；含 `LiveCapped` 字段 golden。
- hostwire：字段逐项往返（所有 block 字段含 Omitted/LiveCapped、快照含 Instance/Pinned、Known/Params）；空 Blocks → `[]`；**块级与快照级 JSON 字节等价**；**全部常量相等**（含 `MaxMetaRunes`、`ActiveBlockCap`、`SpoolQuota`、内存/pin/retired/snapshot/cursor；时间按秒比较）；无 panic。
- hostmanager（**经 `Manager.Call`**）：owner 成功；observer+`CapHistory` 成功；普通 observer `ERR_FORBIDDEN`；关闭 host `ERR_CLOSED`；未知/不可见 session；`{}` → INVALID_PARAMS；缺 `id`；负 `pageBytes`；`ID`/`WatchID`/`Cursor` 超长 → INVALID_PARAMS；Known 超界截断；not found→NOT_FOUND+reason；cursor expired→NOT_FOUND+reason；too large→1016；不支持（fake 不实现接口）→ERR_UNSUPPORTED；小 `MaxFrameBytes` 下大块分页端到端成功**且逐帧 `json.Marshal(SuccessResponse(id, raw))` ≤ `MaxFrameBytes`**（**id 为 24 字节与 64 字节两种；含最大长度游标的边界页**）；后置条件违例 / 帧硬检查触发 1016（用超长 id 或 fake 返回超过 page 的 snapshot）；`Release=true` 短路；ctx 取消；并发轮询不阻塞 run；**`pinSeq` 转发**（带 `pinSeq:7` 的请求到达 host 的 `SubAgentTranscriptQuery.PinSeq==7`，K6-2/N6-1）；**`release:true` 请求携带当前 target 作为 `id` 并到达 runtime**（N7-2）；`{}` 的 methodtable 测试通过。
- hostclient：`SubAgentTranscript` 表驱动 case；本地 `checkFrameSize` 返回 `errors.Is(..., hostapi.ErrPayloadTooLarge)`；生成的请求 id ≤ 24 字节（信封契约）。
- hostremote：成功路径；**本地 preflight `ErrPayloadTooLarge` → `ErrTranscriptTooLarge`（非 WireError）**；逐错误码映射表（含 INVALID_PARAMS / 取消）；`method not found`/旧 host → `ErrTranscriptUnsupported`；NOT_FOUND 带/不带 reason 绝不变 `ErrNoSuchCall`；sessionId 在调用开始捕获且 lease 重试复用同一 sid；**显式 `sessionID` 优先于 `sessionIDValue()`，切换会话后带旧 sid 的 Release 仍发往旧会话；省略 sid 回退到当前会话（K9-2 / N9-1）**；**取消只停止本地等待**（阻塞的服务端 fake 仍完成；客户端立即返回 `context.Canceled`；迟到响应被忽略且不破坏状态）；结果转换形状与本地一致。

**TUI 常驻状态栏与子 agent 状态抽屉（M-10/O-2）**
- 无子 agent：状态栏渲染与改动前逐字节一致（golden/现有断言）；状态栏抽屉全部既有测试通过；**classic `relayout` 视口行数与改动前逐项相等**（独立比对新旧公式的 matrix）。
- 子 agent 出现：常驻状态栏保留并出现 `◈ N` 项；点击后抽屉在状态栏上方展开、再次点击收起；抽屉关闭时不占行、列表仍后台更新；全部结束：抽屉自动关闭、`◈ N` 消失，状态栏与「从未进入子 agent 模式」的同一状态模型逐字节一致。
- 行内容：序号 `i/total`、描述回退、latestDetail 拼接、耗时、token、CJK/emoji 宽度截断；一行一个、顺序稳定、结束即删；空闲后台 active 时 spinner 帧随 tick 推进（O-5）。
- 数量/窗口：>6 溢出摘要；选中/预览目标在窗口外时平移；`bottomChromeLayout` 高度进入 relayout；transcript 视口正确收缩/恢复。
- 点击：常驻状态栏 `◈ N` → 展开/收起子 agent 抽屉；抽屉内行→打开/切换/关闭预览（含窗口平移后命中）；溢出行不可点；打开 subagent 抽屉会关闭 classic 抽屉，反之亦然（互斥）。
- 键盘：抽屉打开时 ↑/↓/Enter/Esc（Esc 先清选择，无选择再关抽屉）；空闲后台子 agent 不抢占 ↑/↓ 历史；进程隔离 `isolation:"process"` 的 task 不建行；compacting 粘性态 Esc 按预览 → 抽屉 → 中断的最内层优先。
- **几何与高度矩阵（M-10 / n-5 修正）**：`bottomChromeLayout` 的 `previewRows()=2+previewContentRows` 与 `totalRows()` 一致；`avail` 降级顺序逐级断言；height 0..15 × 子 agent 数 {0,1,7} × 预览 {关,开} × 队列 {无,有} × composer {内联,全屏} × 宽度 {窄,CJK}：
  - 内联 composer：**独立计数各组件实际行数**，装配行数 ≤ height，`reserved(bottomChromeLayout) == painted(预览+底部实际行数)`；当 `otherFixed + totalRows() <= height` 时装配行数 == height 且末行归属常驻状态栏（`otherFixed > height` 的过载矩阵项只断言 ≤ height 与无 panic，如既有 `TestFrameHeightClipsOverloadedChrome`）；点击命中与绘制几何一致（含平移）。
  - 全屏 composer：`height >= totalRows + fullscreenMinRows` 时溢出=0；更小高度断言无 panic、末行归属、命中与裁剪后屏幕行一致（显式分类，不断言溢出=0）。
  - **无环与幂等（n-5 修正）**：同一 `inputRows` 下重复调用 `relayout()` 后 `bottomChromeLayout()` 输出相同；全屏 composer 时草稿变化不影响 `bottomChromeLayout()`（`inputRows=0`），内联 composer 下布局只随 `input.Height()` 变化；断言 `relayout` 在 `SetFullHeight` 之前算出的 `layout` 与重新调用 `bottomChromeLayout()` 相等（顺序无关，不把不同草稿比较当幂等）。
  - **阻塞层 + composer 全屏（MiniMax N-5）**：Ctrl+E 全屏 composer 时注入 ask / permission / compacting / picker / menu / toolView → composer 退出全屏（草稿保留）、阻塞层可见且拥有按键、装配行数/末行归属正确、底部区域照常绘制；阻塞层结束后不自动恢复 composer 全屏。

**TUI 渲染器（R3-M7 / R3-M6）**
- `rowsource`：对每类 `blockRowSource`（小块、16 KiB 分段纯文本/thinking、围栏安全 Markdown 分段、`toolCard` 分节）断言 `Rows(0,total)`（分段拼接）与全量渲染逐行一致；任意区间 `Rows(s,e)` 等于全量切片；`TotalRows()` 在流式增长、宽度变化、Done 切换 Markdown 后正确；超大块（注入小 `renderChunkBytes` 模拟数 MiB）`tooBig=true` 不保留整块行数组；`maxRowIndexEntries` 稀疏检查点仍有正确行数；End/Home/随机偏移的 `Rows` 只渲染相交段（用段渲染计数探针断言 segment 访问数 ≤ 3）；分配/时间断言（`testing.AllocsPerRun` 或小块阈值）。
- `viewStore`：小 `memBudget`/`spoolQuota` 下多次 `Set`/`SpillUntil` 后 `MemBytes() <= budget`、`DiskBytes() <= quota`（`DiskBytes()` 为物理文件大小 `liveBytes+deadBytes`），所有块 `Get` 往返字节相等；单块 > `viewMaxBlockBytes` → `omitted` + 原因（不改服务端标志）；重溢出内容未变复用旧记录不产生死字节；`compact()` 先关 handle 再 rename 并重开（所有 `Get` 仍正确）；`Close` 删除临时文件；`mergeBlocks` 用内存 map 适配器与 `viewStore` 适配器结果一致。
- 行缓存总量：多块各 ~1000 行（≤2048 阈值）的总缓存 ≤ `rowCacheBudgetRows(8192)`，超预算按离视口最远淘汰，之后仍能按需正确重渲染。
- **异步索引命令并发（R5-5 / N5-7）**：`subagentIndexMsg` 在 `-race` 下与并发 `Set`/`compact`/`Close` 无数据竞争（命令只持有不可变字符串头别名、只返回计数；批正文合计 ≤ `indexBatchCap = max(indexBatchBytes, 单块正文)`）；`targetGen/sessionGen/targetID/width` 任一过期、块不再 `indexing`，或该块 `blockRev` 变化 → 该块丢弃并清 `indexing[seq]` 后由下一次渲染重新派发（**其它块 rev 变化不丢弃本块**，K7-3）；`bumpResync`/`commit`/关闭后 `indexing` 清空；单次 `Update` 最多派发 `indexBatchBlocks` 块且正文合计 ≤ `max(indexBatchBytes, 单块正文)`（超限则该批截止；单块 > 2 MiB 单独成批）、footer `… / …` 收敛。
- **TUI 提交字节预算（R3-M6 / N4-3 / N-6 / N4-5）**：用注入小 `viewMemoryBudget`（如 64 KiB）与 `viewSpoolQuota`（如 256 KiB）把 500 块 × 4 KiB 的转录完整翻页提交 → `store.MemBytes() <= 64 KiB`、`DiskBytes() <= 256 KiB`、全部块可按需读回；关闭（所有模式，含仍有其它 active 行时）/切换/reset 后临时文件被删除（目录为空）；LRU 淘汰同样删文件；
  - **记录回收 churn（N4-3 / R5-1 / N5-1 / K6-4 / N6-4）**：把 20 MiB 转录（配额 32 MiB，默认 8 MiB RAM）来回滚动 3 个往返 → 无任何本地 `omitted`、`Get` 全部字节相等、**每一步 `DiskBytes()`（物理文件大小）≤ 配额**；**静态滚动（内容不变）negative control**：`DeadBytes()==0`、`compactions == 0`、无 `omitted`；**内容变化滚动（每往返块 `rev` 变化）**：`storeProbe.compactions > 0`（默认 8 MiB RAM / 32 MiB 配额下可达）、压缩后 `DeadBytes()==0` 且 `DiskBytes()==liveBytes`；另测 12 MiB 内容变化转录（8 MiB 驻留 + 4 MiB 溢出 < 配额）往返也触发压缩；单块 > 8 MiB 或存活正文 > 配额才 `omitted`；
  - **合计上界（N-6/N4-5 / R5-11 / R5-15）**：5 个 view（4 committed + 1 pending）各满配额时 `sum(DiskBytes()) <= viewsMaxDisk(160 MiB，测试用小常量等比)` 且注入超配 store 时超限分支淘汰最旧 view 并删其文件（防御性断言）；`pending` 结束提交后旧 pending 已关闭（`discardPending`）；`sum(store.MemBytes()) + sum(store.probe.indexAliasBytes) <= 40 MiB + viewMaxBlockBytes + indexBatchCap`（静息 40 MiB + 至多一个正在渲染块 8 MiB + 索引批别名保留 ≤ `indexBatchCap`——别名只由当前目标的在途索引命令持有，命令返回 `subagentIndexMsg` 并消费后清零该探针，K9-4 / N9-4；**每批正文合计 ≤ `max(indexBatchBytes, 单块正文)`，单块 > 2 MiB 时该块单独成批，K7-1**）；
  - **丢弃路径（N-7）**：多页 pending 在途时做目标切换、最终抢占、closeInspector、resetSubagentInspector、bumpResync → 每一条路径后临时目录无该 pending 的残留文件（`discardPending` 覆盖）。

**TUI 检查器（M-1/M-2/M-3/M-5/M-6/M-7/M-8/M-9 + Round 2/3 N）**
- 打开预览立即拉取；`HasMore` 自动续页且 pending 多页期间 view.rev 不变；最后一页一次提交（negative control：多页无并发编辑每页恰取一次、无 `Unchanged` 截断续页）。
- **pending 身份与末页校验（Kimi N-1/N-2/N-4 修复）**：页请求失败后不会改发无游标 poll；`transcriptFinal` 抢占时丢弃非 final pending；`transcriptPage` 响应游标不匹配被丢弃；**pending 期间收到 `Unchanged=true` → 第一句直接丢弃，pending 与等待游标不变**（n-4）；首末页 `HasMore=false` 后一次提交；`Done=true && HasMore=true` 不冻结、不完成最终拉取（直到末页）；末页仍残留 `More/fieldMore` 或 `NextCursor != ""` → 触发重同步；续页身份（ID/Instance/Rev/Done/meta）不符 → 重同步；不前进 `NextCursor` → 重同步；协议违例不提交半截视图；**响应 `snap.ID != req.targetID` → 重同步、绝不安装到他目标（R3-m1）**；
  - **模式切换保 pending（N-8）**：多页 pending 在途时预览→全屏、全屏→预览（同一 target）→ `current` 未取消、`pending.pages` 继续增长、无重新 `Rev=0`；
  - **knownVersions 与本地 omitted（N-5/N4-4）**：`q.Known` 只含 `bodyValid` 的最后 ≤16 块、四字段长度来自 `viewBlockMeta`（不读正文，探针读计数为 0）；本地 omitted 块（注入小 `viewMaxBlockBytes` 让 9 MiB 块被本地丢弃）不进 `Known`、5 次轮询占位稳定、无 `bumpResync`、无 `terminalErr`；随后服务端完整替换补发恢复正文。
- **合并与重同步（Kimi N-3 / R3-m2）**：delta 合并成功后更新 rev/meta；非法 `Start`/未知块 `Start>0`/非 UTF-8 → `bumpResync(view, reason, true)` 立即返回、view 清空且 `ready=false, rev=0, instance=0`、`pending=nil`、store 临时文件删除，**断言下一次查询恰为 `Rev=0, Instance=0, Known=nil, Cursor=""`**；连续 3 次 → `terminalErr="transcript desync"` 且**粘性**（此后任何响应/错误不再清零或调度请求）；成功后 resyncs 清零；计数只增一次（同一失败分支不会二次 `bumpResync`）。
- 流式渲染性能与正确性：多 KB Markdown 流式 100+ 次更新 → 未 Done 前不调用 Markdown（`renders`/探针），Done 后 Markdown 一次；未变块不重渲染（negative control）；thinking 全文、user 全文、tool 参数流式→落定卡、结果/diff 全文无省略；`cardInterrupted` 无假绿；todo/diff/view/rawArgs 无省略事项；`markdownBody` 卡在 ResultDone 前不构建（O-2）；`LiveCapped` 提示与落定后清除/重渲染。
- 滚动/跟随与有界窗口：默认跟随；向上暂停；End 恢复；PgUp/PgDn/Home/滚轮；切目标重置；高度变化 clamp；**从大块中部/末尾往返滚动**能取到任意行（与全量渲染切片逐行一致）且 `window.rows` ≤ `3×viewport+2`；退出/切换/reset 后 `window` 与当前目标行缓存/索引释放（探针计数为 0/变小）。
- 多目标：Tab/Shift+Tab 循环存活目标；无存活 no-op；预览 ↑/↓；**同一 watchID 跨目标切换：Tab 循环 9 个目标后第 9 个仍 `Pinned=true`（R3 N-2）**；预览→全屏切换（多页 pending 在途）不使游标失效；目标切换取消旧请求并立即新请求；旧迟到响应不覆盖新状态、不清新 inFlight（阻塞 A、切 B、释放 A 迟到）。
- **请求竞态（Kimi M-2）**：close/reset/换会话后 `current==nil` 时收到迟到响应 → 不 panic、不触碰状态；无替代请求的迟到消息覆盖测试；旧 reqID 不清新 `current`。
- 最终拉取：普通 poll 在途时目标结束 → 取消并立即 final；final 与 poll 双向竞态；hung final 到 `finalAt` → tick 主动取消并冻结+不完整提示（fake clock）；**final 请求 context 为 `min(10s, max(0, time.Until(finalAt)))`；`finalAt` 前 100ms 发起的 final 超时为 100ms（不是 1s）；`time.Until(finalAt) <= 0` 不发请求直接冻结（R3-m3）**；最终拉取期间 pin 保持（3–5 个同时结束 + 目标被阻塞仍拿到完整最终内容；9 个 WatchID 竞争时目标仍受保护）；**最终响应为 `Unchanged=true, Done=true`（已提交同一 rev）→ 立即冻结、无重试、无「可能不完整」提示（R3-M3）**；`Unchanged=true, Done=false`（final）→ 保持 finalPending 重试而非冻结；`Pinned=false` 时 header 标注；`Release` 释放且不删 spool；无定时器泄漏（冻结后 `inspectorNeedsClock()` false；`starting` 各清除点覆盖）。
- 错误矩阵：not found 启动宽限内重试/到期终止并清 starting；not found 绝不触发 pin 获取（服务端测试配合）；**cursor expired 重同步且不计入 `>=3` 终态阈值（N-10：连续 5 次 cursor expired 仍可恢复，不变成终端 `transcript desync`）**；协议违例 >=3 次终止；unsupported 一次性终止+sessionGen 重置；forbidden/too large/invalid params 终止；可重试退避 0.5/1/2 且成功后清零；**`closeInspector` 发一次 Release；`resetSubagentInspector` 永不发 Release（`ErrClosed`/host close 路径不发）；`swapToSession` 恰发一次（Counting 断言每个流程 ≤ 1 次 Release 命令，K9-1 / N9-2）**；**cmd 投递（K10-3 / N10-2）**：对 `/new`、`/resume`、预览 Esc、全屏 Esc、retire 自动关闭逐条**执行返回的 `tea.Cmd`/`tea.Batch`** 并断言恰有 1 次 `Release=true` RPC（携带旧 `sessionId`、旧 target/watchID/pinSeq），同时 focus/既有命令仍执行；**负面控制**：只调用 `swapToSession` 而不执行返回 cmd → 0 次 Release；`tea.Batch(nil, focus)` 等价于 `focus`；**Release 超时（K10-4）**：fake host 阻塞 `SubAgentTranscript`（Release 路径），`releaseSubAgentPin` 命令必须在 `releaseTimeout(5s)` 内返回、ctx 取消被观察、无消息产生、不阻塞后续切换；hostremote lease 重试两次都被阻塞时同样在 5s 内返回且两次用同一 sid（用注入 fake clock/client seam）；重复 `/new` N 次后无遗留 goroutine（`runtime.NumGoroutine` 或客户端 in-flight 表为空）；本地 preflight PTL 终止；context cancel 丢弃；**远程取消只停本地等待**（fake host 阻塞读，TUI 取消后立即收到 Canceled 且旧响应迟到被丢弃，fake 读仍完成）；**晚注册恢复（OBS-4）**：宽限到期 `terminalErr` 后子 agent 注册并被 `observe` 重新收养 → `terminalErr` 清除并恢复轮询。
- 挂起/优先级（M-9 修复）：预览/全屏期间触发 ask、permission、compacting、modelPicker/skillPicker/mcpPicker、menu、toolView → 阻塞层与**底部区域**（按 layout）都可见且拥有按键，查看器不绘制；**装配行数 == height / reserved==painted**；结束后全屏自动恢复；预览在 composer 非空时不消费 Enter/↑/↓（草稿保护），Esc 仍关预览；**Ctrl+E 全屏 composer 且草稿为空、预览打开 → `Enter`/`↑/↓`/`Esc` 归编辑器（N-9）**；全屏 Ctrl+C（无选择）中断/退出；全屏期间点击不产生选择、不切卡；Ctrl+E 全屏 composer 下常驻状态栏/状态抽屉/预览布局与命中正确（进入检查器全屏先退出 composer 全屏）；**composer 全屏 + 阻塞层 → 退出 composer 全屏、overlay 可见可操作（MiniMax N-5），且状态改动只发生在 `Update`/`handleKey`（OBS-6：renderContent 值接收者不持久化）**。
- 异步 jobId 迁移（M-7 + Kimi/MiniMax N-8）：各顺序（ToolStart→preview→ToolEnd(jobId)→**runEnd sweep**→watchChild→progress；progress 先于 ToolEnd；job 在迁移前已结束；启动失败；重复/迟到 ToolEnd）→ 一行连续、**runEnd 不误 tombstone、后续 progress 仍被收养**、无 premature freeze、目标跟随迁移、最终结束时正确冻结；`retireSweep` 对从未 live 的 id 不 tombstone；**「run 结束 → 宽限过期被 sweep → 3s 后子 agent 注册」→ 检查器恢复轮询、不显示已结束、不进入冻结（MiniMax N-3）**；**快子 agent 在一个 tick 内注册并结束（`everLive` 已记）→ sweep 走正常结束路径而非 never-live 分支（OBS-1 / N5-5：测试直接驱动 `subagentProgressMsg{id:X}` 写入 `everLive` 后调 `retireSweep`，无需等待 tick 快照；`closeInspector` 不清 `everLive`）**。
- 会话切换（M-8）：A 中启动后台 job，`/new`/`/resume` 到 B 且 A 的转录请求阻塞，释放旧响应 → 被丢弃；旧 watchID Release 被调用（且不删 A 仍存活 job 的 spool）；**远程 `/new`：断言 Release 的 `sessionId` 为旧会话 A（切换前捕获的 `oldSID`），新会话 B 未收到该 watchID 的请求、`releasedAt` 无此条目（K9-2 / N9-1；fake host 按 sessionId 记录收到的 `release:true`）；执行 `newSession`/`resumeSession` 返回的 cmd 才计为发送（K10-3）**；本地仍存活 job 立即重新收养并显示；远程新会话无旧 job；不跨会话泄露；`viewStore` 临时文件全部删除。
- 远程等价：remote harness 跑同一组预览/全屏/结束/分页/错误场景，与本地结果一致；小 `MaxFrameBytes` 端到端（含整帧 ≤ 上限断言、最大游标边界页）。

### 12.2 手工验收（可选）

- 在 TUI 中并发派发 3 个 `task`（sync+async），确认常驻状态栏出现 `◈ 3`，点击展开后在状态栏上方看到 3 行、活动/耗时/token 实时变化；逐个结束回收行；全部结束抽屉自动关闭、`◈ 3` 消失，状态栏逐字节恢复。
- 打开预览（点击/Enter），确认只显示前几行；Enter 全屏，观察流式文本/工具参数/结果实时增长；滚动/End 跟随；Tab 切换；结束冻结；Esc 退出。
- 展开一个 `task` 工具卡，确认所有参数与完整 prompt 可见（Ctrl+O 不改变参数区，仅报告预算变化）。
- 在预览/全屏中触发 ask/permission，确认模态可见且可操作（含 Ctrl+E composer 全屏时）、底部区域仍在、关闭后全屏恢复。
- 长时间大输出子 agent 观察内存驻留稳定（spool 生效），关闭查看器后行缓存与临时文件释放。

---

## 13. 边界、兼容性与风险

### 13.1 边界与兼容性

- **协议版本**：新增方法不改变既有事件/方法/字段；`MinVersion` 保持 2；不新增能力字符串；`Limits` 冻结不新增字段。旧 host 不识别 `session.subagentTranscript` 时，hostremote 得到 -32601 → `ErrTranscriptUnsupported`；TUI 一次性探测并显示「远端不支持子 agent 转录查询」，常驻状态栏与状态抽屉仍由既有事件驱动正常工作（m-4）。
- **信封契约（R3-B1）**：`SubAgentTranscriptFrameReserve=512` 的整帧保证覆盖请求 id ≤ 64 字节的客户端（`hostclient` 生成 `c-<uint64>` ≤ 24 字节）。协议对任意客户端 id 无长度上限，超长 id 不在该保证内；manager 用 64 字节占位 id 对真实 `hostapi.Response` 做整帧硬检查并返回 `ERR_PAYLOAD_TOO_LARGE`（不截断）。
- **`agenthost.Host` 冻结**：36 方法不变；新增可选接口 `SubAgentTranscriptHost`；所有既有 Host fake 编译不变（B-3）。
- **进程隔离子 agent**（m-2）：显式 `isolation:"process"` 的 task 不建状态行、不进 registry、不可查看；由某配置面默认解析为 process 而未在参数写明时，按启动宽限 5s 后降级，不伪造转录（文档说明）。
- **嵌套子 agent**：通用 `task` 的子工具集不含 `task`（既有护栏）；固定自定义 agent 若挂了 subagent 工具且注册 jobs，其块也会出现在父全屏转录中（作为普通工具卡），常驻状态栏/状态抽屉只列顶层 live 子 agent。
- **图片**：只显示 MIME/字节占位，不内嵌 base64。
- **超长单块（B-4 / R3-B1 修复后）**：本地无帧上限，整块分页完整返回；远程在 `MaxFrameBytes - SubAgentTranscriptFrameReserve > 固定信封` 且客户端 id ≤ 64B 的任何配置下都通过「最终返回 snapshot 序列化 ≤ pageBytes」分页完整传输（含 2000 小块、CJK、转义、含确切游标）；只有病理极小帧（连固定元信息 + 1 rune 都装不下）返回 `ERR_PAYLOAD_TOO_LARGE`，UI 明确报错、不截断、不静默丢内容、不无限重试。`pageBytes` 受 `Limits.MaxHistoryPageBytes` 约束（默认 4 MiB < 32 MiB 帧）。
- **「完整」的定义（M-4）**：执行器后的投影。工具输出已由 `agenttool.clipToolResultContent`（默认 100,000 字节）裁剪并带 `[truncated N bytes]` 标记；查看器不叠加任何截断并原样展示该标记。结果内容按 `ContentList` 顺序投影（text/image 原地占位）。`Details` 通过 `DetailsDiff` 稳健提取。运行中实时预览（`ToolExecutionUpdateEvent`）是裁剪前部分结果，可能暂时大于最终投影（O-6）；活跃块实时预览另受 2 MiB 前缀上限（`LiveCapped`），落定后清除并由权威完整内容替换。
- **内存/磁盘（M-5 / R3-M6 / n-7 / n-8 修复后的诚实声明）**：
  - runtime：每 live 子 agent 驻留正文 ≤ `childCap = min(32 MiB, 128 MiB / n)`（`n` = live 子 agent 数），所有 live 合计 ≤ 128 MiB；超过的已落定块整块溢出到会话 spool（读写完整内容，非截断）；活跃块实时预览单块 ≤ 2 MiB 且置 `LiveCapped`，落定替换为权威内容后按已落定规则溢出/Omitted；spool **文件当前占用**配额 ≤ 256 MiB/会话（`spoolBytes` 计入文件内全部记录=存活+未压缩死记录；写盘时校验，删除/压缩时扣减；文件级压缩在 `deadBytes > liveBytes` 或 `deadBytes > quota/8` 时回收，R5-7/N5-2；保留 64 MiB 给 retired/快照冻结，live 溢出最多 192 MiB；达到/不可用时 `Omitted` + 原因）；**单页载荷的诚实说明**：一个块字段跨 P 页时，每页都重读该块整条记录并重扫其 `[]escSpan`（O(P × record) I/O/CPU；常驻仍 ≤ 一页 + 一个记录，非正确性缺陷）；retired ≤4/60s/16 MiB 逻辑预算（受 pin 保护者豁免），retired 正文全部在 spool、内存仅元数据；分页快照不持有正文、每 watchID ≤ 1 个受保护快照、未受保护 ≤ 8（第 9 个及以后未受 pin 保护的大转录分页查看者可能反复容量淘汰并 `count=false` 重同步——有界且如实声明）、表总量 ≤ 16；pins 按 WatchID ≤ 8（满则拒绝 newcomer，不驱逐；目标不存在不获取；同 id 复用保留指向该 id 的 pin；`releasedAt` 按 `PinSeq` 抑制迟到 pin，R5-8）；spool 归属实例，`Release` 不删除；**跨进程上界（K10-2 / K11-1 / K11-2）**：每个注册表持兄弟锁文件 `jobs-<id>.lock` 的 OS 锁（进程死亡内核释放），目录 `jobs-<id>/` 内无锁句柄；每个创建 spool 的进程先回收「可独占加锁且锁文件 age > 10m」的孤儿目录（**全程持锁**：rename 后 `RemoveAll`；不可加锁/权限失败保守跳过并 `diag.Diagf`），因此可加锁 FS 上静息总占用 ≤（活注册表数 × 256 MiB）+（每个崩溃/关闭超时/关闭删除失败进程至多一个未回收目录——关闭删除失败路径保留锁文件故仍可被回收，直至下一创建 spool 的进程回收）；`$PIGO_HOME/subagent-spool` 根由 runtime 拥有、永不删除；不可加锁 FS 上不保证回收（诚实声明）。**读取工作量**：Unchanged O(1)；游标续页只读相交块（每页内存 ≤ 一页载荷 + 一个块记录）；delta 只读变更块（预算不足则不读直接升级）；全量同步：单页可装下时**不冻结、不写 spool**（R5-13），多页时流式冻结一次（常驻 ≤ 一页载荷 + 一个块记录），非游标请求受每注册表并发槽 `SubAgentTranscriptSlots=2` 限制。
  - TUI：views LRU 4 + 全局至多 1 个 pending store；每 store `viewStore` RAM 预算 8 MiB + 临时文件配额 32 MiB（`DiskBytes()` = **物理文件大小** `liveBytes + deadBytes`；死字节驱动压缩：`liveBytes+newSize > quota` ∨ `deadBytes > max(quota/4, 64 KiB)` ∨ `live+dead+newSize > quota` → `compact()`（关闭 handle → rename → 重开，R5-1/N5-1）；重溢出内容未变时复用旧记录；压缩后仍装不下或存活正文 > 配额或单块 > 8 MiB → 本地 `omitted` 占位且不进 `Known`）；**合计静息 RAM ≤ 40 MiB（4×8+8；瞬态 = 40 + 一个正在渲染块 8 + 索引批别名保留 ≤ 8 = ≤ 56 MiB，K7-1）、磁盘 ≤ 160 MiB（物理大小，4×32+32 含 pending，`viewsMaxDisk` 强制）**；块行缓存 ≤ 2048 行/块且每 view 合计 ≤ 8192 行；大块使用 16 KiB 分段/分节行源 + ≤4096 稀疏检查点索引（首次访问 O(块) 一次，大块行数索引异步分批构建，命令只接收不可变字符串头别名（不复制正文）、只返回计数、`-race` 干净，任意滚动 O(相交段)）；全屏 `lineWindow` ≤ `3×viewport+2` 行；退出/切换/reset/关闭（所有丢弃路径经 `discardPending`，含仍有其它 active 行时的 `closeInspector`）释放行缓存、索引、窗口并删除临时文件（目录为空；LRU/超限淘汰同样删除）；**Release cmd 一律以 `tea.Batch` 交回 bubbletea（不执行返回 cmd = 零发送，K10-3），每次 Release 的 ctx 以 `releaseTimeout=5s` 为界（覆盖 lease 重试，K10-4）**。
- **已结束重开（m-3）**：不支持；退出全屏/关闭预览后无入口；retired/pin 只服务进行中的最终拉取与查看。README 明示。冻结后 pin 60s 自然过期、retired 与 spool 随之回收是安全的，因为全部内容已提交在客户端 `viewStore`（O4-2 / R5-10）；未来「从冻结视图重新拉取」须先重新 `Pin=true`。
- **会话切换/关闭（M-8）**：本地 host 的 jobs 跨 `/new`/`/resume` 存活（g13）→ `swapToSession` 立即重置检查器、释放旧 pin（不删 spool）并 `refreshLiveChildren()` 重新收养；远程 host 每 session 独立 jobs；RPC 按当前 sessionId 授权并查该 session 的 host registry，无跨会话泄露。
- **远程取消（R3-M5 / R5-4）**：传输层不传播请求取消（既有设计），远程 `req.cancel()` 只停止本地等待并丢弃迟到响应；服务端工作量逐用途界定（§7.4）：Unchanged 零读取、续页只读相交块、delta 只读变更块、全量同步流式冻结一次（单页不冻结）、非游标受并发槽 2 限制、快照不驻留正文、`Release` 短路；本地直连 host 的取消会真正中止读与 spool 读取并释放槽。
- **ACP / REPL / headless**：不变。ACP 不调用新能力；REPL/headless 的 `SubAgentProgressEvent` 输出保持只含 metadata（`SubAgentBlock` 160 rune 上限不变）。
- **极小终端**：inline composer 下溢出=0（`otherFixed + totalRows <= height` 可满足时；overloaded 矩阵项只保证 ≤ height 与无 panic）；fullscreen composer 的既有 `fullscreenMinRows=4` 下限在小高度由 `clipFrameToHeight` 处理（显式分类，见 §8.1）；阻塞层激活时强制退出 composer 全屏（§8.9）。

### 13.2 风险与缓解

| 风险 | 影响 | 缓解 |
|---|---|---|
| 全量块增加子 agent 内存/磁盘 | 多并发 + 大工具输出 | `childCap = min(32 MiB, 128 MiB/n)` 驻留预算 + 已落定块 spool 溢出（可完整读回）；活跃块 2 MiB 前缀上限（`LiveCapped`）且落定替换；spool 配额 256 MiB/会话；分页快照只存元数据+spoolRef 且表 ≤16；spool 归属实例，`Release` 不删 |
| TUI 提交正文/行内存无界 | 完整翻页大转录吃内存 | `viewStore` 8 MiB RAM + 32 MiB 临时文件溢出（单块 >8 MiB `omitted`）；每 view 行缓存 ≤8192 行；大块 16 KiB 分段/分节行源 + 稀疏索引；`lineWindow` ≤ `3×viewport+2`；LRU 淘汰/关闭删除临时文件 |
| 任意滚动大块卡顿/无法定位 | End/Home/随机偏移慢或内存爆 | 统一 `blockRowSource` 契约 + `viewRowIndex` 前缀和；首次索引 O(块) 一次，之后滚动 O(相交段)；分块渲染计数与分配探针测试 |
| 轮询开销（尤其远程） | 打开查看时 8 次/秒请求 | Unchanged 快路径；只发变更块；文本/参数/结果 append 后缀；Known 有界（≤16）；in-flight 合并；复用 120ms frame clock；错误退避 |
| 分片/分页正确性 | 大块或长会话截断/卡死 | 精确字节记账装页（含确切游标，测试与 marshal 差分等价）+ rune 二分 + 末页后置断言；不可变 pinned 快照只存元数据+spoolRef；游标由构造 ≤512B 且绑定快照 id；续页身份/游标校验；`bumpResync` 唯一入口；测试覆盖大块/CJK/2000 小块/边界页/并发变更/过期/跨目标 |
| 结束瞬间丢失最终内容 | 全屏停在倒数第二帧 | retired 保留 instance/rev/元数据/spool 且明确读语义；目标校验后才获取 pin；按 watchID 的 pin 满则拒绝 newcomer 不驱逐；每 watchID 单快照且受保护不淘汰；final 抢占不打断 final 分页；`Done+HasMore` 不提前冻结；`Unchanged+Done` 立即完成；失败/超时明确标注不完整 |
| 子 agent 状态抽屉挤占 transcript / 小终端溢出 | 布局错位/控件被裁剪 | 共享无环 `bottomChromeLayout`（输入行数显式传入）+ `previewRows()/totalRows()` 分离 + 确定性降级；height 0..15 矩阵测试与独立行数计数/命中一致；极小 fullscreen composer 显式分类 |
| 全屏/预览与阻塞层抢输入或行数不一致 | 看不见模态/误答/短帧 | 显式优先级与挂起矩阵；底部区域始终按 layout 绘制（reserved==painted）；`reconcileComposerFullscreen()` 在阻塞层激活时退出 composer 全屏（保留草稿）；阻塞层永远可见且拥有按键；结束后恢复 |
| 异步 jobId 迁移竞态 | 页面提前冻结/丢行 | 定义全顺序迁移规则（含 job 先结束/重复 ToolEnd/失败）；迁移行带 `provisionalUntil`，run-end sweep 不误 tombstone 未见 live 的行；`retireSweep` 从未 live 只移行不冻结；幂等 tombstone |
| 协议守护测试遗漏 | CI 失败 | 同步 `MethodTable`/DTO registry/golden/round-trip/映射守护（`HostMethodWireMap` 无需改）；全部常量一致性断言 |

---

## 14. 实施顺序与验收

建议按以下顺序落地，每阶段后运行 `go build ./... && go vet ./... && go test -race ./...`：

1. **task 工具卡**：`toolcard.go` dispatch 区与 render 修复 + `cardInterrupted`（仅 `markdownBody` 顶部规则）+ 测试（最小、独立价值高）。
2. **agentcore + runtime 全量转录**：`subagent_transcript.go`、`details.go`、`subagent_spool.go`、digest（字段合并/Update 部分结果/`markDone`/孤立结果/元信息/活跃块 `LiveCapped`/`fit`）、`SubAgentJobs.Transcript(ctx,..)`（Release 短路、目标校验先于 pin、pin 移动、精确字节记账装页、游标校验、retired live 等价、快照只存元数据+spoolRef、instance）+ 测试。
3. **host 链路**：`agenthost` 可选接口 + errors；`hostapi` DTO/常量/表/golden；`hostwire` 转换；`hostmanager` 权限表+dispatch(ctx)+op+映射+后置条件+真实 Response 整帧检查+测试；`hostclient` 包装+表测；`hostremote` 实现 + `mapTranscriptError` 测试。
4. **TUI 常驻状态栏与子 agent 状态抽屉**：`bottomchrome.go`、`subagentstatus.go`、`subagentpanel.go` 清理、`model.go` 无环布局/命中/键盘/spinner 帧、`reconcileComposerFullscreen`、`resume.go` 刷新、`frameassembly_test.go` 独立计数；状态栏逐字节等价/抽屉开合与恢复测试、高度矩阵测试（0..15）。
5. **TUI 预览与全屏检查器**：`viewstore.go`、`rowsource.go`、`subagentinspect.go`、`msgs.go`、请求状态机/取消范围/最终抢占与 pending 身份、`bumpResync`、toolCard `unbounded`+`cardInterrupted`+`cardSections`、挂起/优先级矩阵、`lineWindow` 有界行、jobId 迁移与 provisional、测试。
6. **文档与收尾**：README、`tasks/spec-host-standard-interface.md`、CHANGELOG、docs/architecture、`docs/harness-capability-matrix.md`；全量 `go test -race ./...`、`gofmt`、`go vet`、`GOOS=windows go vet ./...`、soak/selftest。

### 验收检查表

- [ ] `task` 工具卡折叠/展开都完整显示所有下发参数与完整 prompt（含多行、未知参数、`tools`/`system_prompt`），且报告仍按 10/40 行渲染；命名子 agent 工具不套用且行为不变；settled task 卡 `body == result`。
- [ ] 有运行中子 agent 时，常驻状态栏保留并新增 `◈ N` 项；点击后在状态栏上方展开/收起多行子 agent 状态抽屉（一行一个），活动/耗时/token 实时更新；抽屉关闭时不占行且 classic 视口行数不变；无子 agent 时状态栏逐字节一致；状态栏抽屉测试不变；后台 active 时 spinner 帧推进。
- [ ] 状态抽屉只显示运行中子 agent，结束即移除、最后一个结束时自动关闭；多个时顺序稳定、有溢出/窗口处理；显式 process 隔离的 task 不建行；reserved==painted（底部区域在阻塞层挂起期间照常绘制）；composer 全屏遇阻塞层自动退出全屏并保留草稿。
- [ ] 鼠标点击 `◈ N` 展开/收起状态抽屉，点击抽屉内状态行进入预览（只显示前 N 行）；composer 为空时 Enter 或点击预览进入全屏；Esc 退出；↑/↓ 或点击状态行切换（composer 空时）；全屏 Tab/Shift+Tab 切换；Tab 循环 9 个目标不耗尽 pin 槽；预览↔全屏切换不使在途游标失效。
- [ ] 全屏实时且完整展示所有块内容（user/text/thinking/tool 参数/结果/错误/diff/compaction/图片占位/未知 kind/spool Omitted/LiveCapped 占位；被中断且曾 capped 的块如实提示），无截断/无省略/无假绿（`Interrupted` 只由 markDone 产生），渲染与主 agent 一致；流式增量不重发未变块、不重复 Markdown；大块可滚动到任意位置（`Rows(0,total)` 与全量一致），`lineWindow` ≤ `3×viewport+2`，首次索引 O(块) 一次（大块异步分批、footer `… / …`）、随机跳转 O(相交段)。
- [ ] 大块/长会话经远程分片分页完整传输（含 CJK/转义、2000 小块、含确切 `NextCursor` 的边界页），每个响应整帧 ≤ `MaxFrameBytes`（id 24B 与 64B），游标由构造 ≤512B 并经过快照/目标/watchID/偏移校验，过期可自动重同步，极小帧明确终止不无限重试。
- [ ] 子 agent 结束：预览关闭、全屏最终拉取（含多页 `Done+HasMore` 与 `Unchanged+Done`）完成后冻结完整内容并停止轮询（目标校验后才获取 pin；pin 满不驱逐既有；失败/超时明确标注）；状态抽屉移除行；最后一个结束时抽屉自动关闭、状态栏逐字节恢复；宽限过期被 sweep 的晚注册子 agent 不冻结并在注册后恢复轮询。
- [ ] 内存/磁盘硬上界：runtime 驻留 `min(32 MiB, 128 MiB/n)`、活跃块 2 MiB `LiveCapped`、spool 文件当前占用 256 MiB/会话（含 64 MiB 保留、死字节压缩回收、单页不冻结）可完整读回、`Release` 不删 spool、快照表 ≤16 且不持有正文、按需 rehydrate（未变化零读取、delta 只读变更块、全量流式冻结）；TUI `viewStore` 8 MiB RAM + 32 MiB 临时文件（物理大小 `DiskBytes`、死字节驱动压缩、关 handle 后 rename）、行缓存 ≤8192 行、合计静息 RAM ≤40 MiB（瞬态 ≤56 MiB）/ 磁盘 ≤160 MiB（物理大小含 pending，`viewsMaxDisk` 防御性强制），所有丢弃路径（含仍有 active 行的 `closeInspector`）经 `discardPending`/Close 删除临时文件使目录为空。
- [ ] 异步启动调用正确迁移 callID→jobID，run-end sweep 不误清除尚未注册的运行中 job，无提前冻结/丢行；重复/迟到 ToolEnd 幂等。
- [ ] 过期或重复/跨目标的 Pin 与续页不移动 pin、不删快照（`pinSeqSeen` 统一判定表，含 `Pin=false` 请求）；持久 spool 有跨进程兄弟锁文件 `jobs-<id>.lock` 与全程持锁的孤儿回收（活目录不误删、多次崩溃不累积、根目录保留、锁文件打开期间不重命名/删除、`Shutdown` 删除失败保留锁文件可回收）；Release cmd 经 `tea.Batch` 真正执行且以 `releaseTimeout=5s` 为界；控制字符 JSON 记账与 `json.Marshal` 逐字节一致。
- [ ] 本地与远程行为一致；旧远端/权限不足/网络错误/closed/invalid params/未找到/载荷过大（含本地 preflight）有明确分类与终止或重试，不崩溃、不丢已有内容、不无限重试；远程取消只停本地等待（文档如实说明）；`Host` 36 方法冻结与所有 import guard 通过。
- [ ] 阻塞层（ask/permission/compacting/picker/menu/toolView）出现时可见且拥有按键，查看器挂起并在结束后恢复；全屏不污染 composer、不产生选择；Ctrl+C 中断/退出语义不变。
- [ ] 既有状态栏抽屉、全屏 composer、鼠标选择、其它工具卡与 headless/REPL/ACP 行为无回归；`/new`、`/resume`、`/reload` 后本地存活 job 与常驻状态栏 `◈ N`/状态抽屉正确，旧 watchID 已释放。

---

## 15. 评审发现处置表

### 15.1 Round 1（`TSD-review.md`）

| 编号 | 严重度 | 处置 | 落地位置 |
|---|---|---|---|
| B-1 | BLOCKER | `methodPolicies` 新增 `MethodSessionSubagentTranscript: {need: needHistory}`；op 只做 `sessionForRead` 可见性；方法表与权限测试经 `Manager.Call` 覆盖 | §7.4、§10、§12.1 |
| B-2 | BLOCKER | 转换器放 `internal/hostwire/subagent_transcript.go`；`hostconvert` 与叶子 guard 不变 | §7.3、§10 |
| B-3 | BLOCKER | 不扩 `agenthost.Host`（36 冻结）；新增可选接口 `SubAgentTranscriptHost`；既有 fake 无需改 | §7.1、§7.5、§10、§13.1 |
| B-4 | BLOCKER | v4：页预算按**最终返回 snapshot**（含确切 `NextCursor`/`Resync`/`Pinned`/`HasMore`/元信息/非 nil Blocks）的精确 JSON 字节测量（精确记账 + 差分测试）；游标由构造 ≤512B；信封契约限定 id ≤64B 客户端并由真实 `hostapi.Response` 整帧检查；本地 preflight `ErrPayloadTooLarge` → 终止 `ErrTranscriptTooLarge` | §6.1、§6.3 第 7 步、§6.4、§7.3、§7.4、§7.5、§13.1 |
| M-1 | MAJOR | 无 cursor 的 `Unchanged` 仅当 Rev+Instance 匹配；pending 收齐末页才提交；续页只读同一不可变快照；`pending` 存在时只发匹配游标页；`Unchanged` 绝不伴 `HasMore`，pending 期间第一句丢弃；游标过期 → 全量重同步 | §6.3、§6.5、§8.3 |
| M-2 | MAJOR | 请求身份 `{reqID, sessionGen, targetGen, targetID, kind, cursor, cancel}`；**迟到响应先判 `current == nil`**；单在途；切换/最终抢占取消旧并立即新；frame clock 存活条件纳入 inspector 且 `starting` 有明确清除点；`SwapToSession` 立即刷新；响应目标 `snap.ID == req.targetID` | §8.2、§11.5、§12.1 |
| M-3 | MAJOR | pin 按 WatchID 归属、目标校验后获取、满则拒绝 newcomer 不驱逐；受 pin 保护的 retired/快照不淘汰且续期；每 watchID 单快照；retired 与 live 同规则；最终拉取带 Pin/WatchID 且不被打断；`Unchanged+Done` 也完成冻结；失败/超时诚实标注 | §6.3、§6.4、§8.4、§12.1 |
| M-4 | MAJOR | 完整性=执行器后投影并显示上游截断标记；`ProjectToolResultText` 按 ContentList 顺序；`DetailsDiff` 稳健提取；`ToolResultMessage.Details` 传递修复 | §6.1、§6.2、§6.6、§13.1 |
| M-5 | MAJOR | v4：runtime `childCap=min(32MiB,128MiB/n)` + 已落定块 spool 溢出（可完整读回，失败/配额诚实 `Omitted`）；活跃块 2 MiB `LiveCapped` 上限且落定替换；TUI `viewStore` 8 MiB RAM + 32 MiB 临时文件硬预算、行缓存 ≤8192 行、`blockRowSource` 分段/分节、`lineWindow` ≤ `3×viewport+2`、释放点与临时文件清理；流式增量 wrap，Done 后 Markdown 一次 | §6.1、§6.2、§8.3、§8.8、§13.1、§12.1 |
| M-6 | MAJOR | `unbounded` 覆盖全部预算分支；新增 `cardInterrupted`；**`Interrupted` 只在 `markDone()` 设置**，`MessageEnd` 不再设置；`markdownBody` 卡只在 ResultDone 后构建；正常执行中的工具保持 `cardRunning` | §6.1、§6.2、§8.8、§12.1 |
| M-7 | MAJOR | `applyToolEnd` 解码 `jobId` 原子迁移行/选择/预览/全屏/请求代次；迁移行置 `provisionalUntil` 防 run-end 误扫；tombstone 不触发子结束；各顺序有规则 | §8.4、§11.4、§12.1 |
| M-8 | MAJOR | 本地 jobs 跨会话存活 → `swapToSession` 重置检查器、释放旧 watchID pin（不删 spool）、立即 `refreshLiveChildren()`；远程每 session 独立 jobs；RPC 按 sessionId 授权；请求捕获 sessionGen 与 sid（lease 重试复用 sid） | §8.2、§11.5、§7.5、§13.1 |
| M-9 | MAJOR | 显式按键/渲染优先级矩阵；阻塞层可见且拥有按键；**底部区域始终按 layout 绘制（reserved==painted）**，全屏查看器挂起并在结束后恢复；预览仅在 composer 空时消费 Enter/↑/↓；全屏清选择/禁拖拽/保留 Ctrl+C/D；composer 全屏遇阻塞层自动退出（保留草稿） | §8.9、§8.7、§8.8、§12.1 |
| M-10 | MAJOR | 单一 `bottomChromeLayout(inputRows)` 无环分配器（全屏 composer 传 inputRows=0）；`previewContentRows` 与 `previewRows()/totalRows()` 分离；classic 公式等价证明（去掉重复 `-1`）；确定性降级顺序；极小 fullscreen composer 显式分类；镜像测试独立计数各行并断言 reserved==painted/末行归属 | §8.1、§8.5、§12.1 |
| m-1 | MINOR | `compactionAccepted`（无错误且 TokensAfter>0）共享判定；表驱动 Seq/Kind 流一致测试 | §6.2、§12.1 |
| m-2 | MINOR | `isolation:"process"` 的 task 不建状态行；默认 process 走启动宽限降级 | §8.1、§13.1 |
| m-3 | MINOR | 仅当前打开的全屏可继续查看已结束目标；退出后无重开入口；README 明示 | §2.2、§8.4、§13.1 |
| m-4 | MINOR | sentinel + `mapTranscriptError` + TUI 错误矩阵；旧 host 一次性探测缓存 `unsupported`；无新 capability | §3(D-15)、§7.5、§7.6、§8.3 |
| m-5 | MINOR | 字段级单调合并；重复 End 幂等；空成功合法；可见字段计入 rev；Done 原子提交 | §6.1、§6.2 |
| O-1 | OBS | 保留根因诊断与窄插入点；回归测试防跳过 | §5、§12.1 |
| O-2 | OBS | v14 改为常驻状态栏 + 可切换子 agent 状态抽屉（产品要求状态栏不再被覆盖）；classic 逐字节不变；状态栏等价/抽屉开关与恢复回归测试 | §3(D-1)、§8.1、§12.1 |
| O-3 | OBS | 完整文件/guard/测试/文档清单；`a0_review_test.go` 可选 seam 列为模板；`docs/harness-capability-matrix.md` 升为必改 | §10、§12.1 |
| O-4 | OBS | 范围限定字面 `task`；命名子 agent 不套用并加回归测试 | §2.2、§5.2、§12.1 |

### 15.2 Round 2（`TSD-review2-kimi.md`、`TSD-review2-minimax.md`）

| 编号（来源） | 严重度 | 处置 | 落地位置 |
|---|---|---|---|
| Kimi B-4（整帧预算/本地 preflight PTL） | BLOCKER | 见 Round 1 B-4 与 §15.3 R3-B1（v4 进一步精确到含确切游标与真实信封） | §6.3 第 7 步、§7.4、§7.5、§12.1 |
| Kimi M-2 / MiniMax n-7（nil `current`） | MAJOR | 响应处理先判 `current == nil`，再比 reqID/三代次/目标；close/reset/换会话无替代请求的迟到响应测试 | §8.2、§12.1 |
| Kimi M-3 / MiniMax n-11（pin 驱逐） | MAJOR | pin 按 WatchID 归属；目标校验后获取；满则拒绝 newcomer（`Pinned=false`）绝不驱逐；受 pin 保护快照不淘汰；9 查看者竞争测试 | §6.1、§6.3 第 1 步、§6.4、§12.1 |
| Kimi M-5 / MiniMax M-5（内存上界） | MAJOR | 见 §15.3 R3-M6/R3-M4 与 §15.1 M-5（v4 为硬预算：`viewStore`、`childCap`、`LiveCapped`、spool 配额、快照不驻留正文、分段行源） | §6.1、§6.2、§8.3、§8.8、§13.1、§12.1 |
| Kimi M-6 / MiniMax N-4（Interrupted 早置） | MAJOR | 删除 `MessageEnd` 置 Interrupted 的规则；唯一设置点 `markDone()`；`cardRunning` 判定改看 `!ResultDone && !Interrupted`；测试覆盖执行期不显示 ⊘ | §6.1、§6.2、§8.8、§12.1 |
| Kimi M-10（预览两行/极小全屏） | MAJOR | `previewContentRows` 与 `previewRows()/totalRows()` 分离，分配/渲染/命中/比较全用总行；fullscreen composer 极小高度显式分类；镜像独立计数 | §8.1、§8.5、§12.1 |
| Kimi N-1 / MiniMax N-5 / M-1（非游标响应错并入 pending） | MAJOR | `pending.expectedCur` 与 `req.kind/cursor` 身份校验；pending 期间只发匹配游标页；抢占不打断 final 自身分页；final 抢占先丢弃非 final pending；页失败保留 pending 重试同游标；`Unchanged` 在 pending 中第一句丢弃（n-4）；negative controls | §8.2 规则 3/4/5、§8.3、§6.5、§12.1 |
| Kimi N-2（`Done+HasMore` 提前冻结） | MAJOR | 只有末页提交后才完成最终拉取/冻结；`pending.fromFinal` 传递完成条件；首页 `Done=true,HasMore=true` 测试 | §8.3 步骤 1、§8.4、§12.1 |
| Kimi N-3（desync 被覆盖） | MAJOR | `mergeOutcome` 枚举 + 唯一 `bumpResync`，失败立即返回，绝不再更新 meta/rev/ready；阈值统一 `>=3`；终态粘性；断言下次查询为 `Rev=0,Instance=0,Known=nil,Cursor=""` | §6.5、§8.3 |
| Kimi N-4 / MiniMax O-2（部分结果/空 Markdown 卡） | MAJOR | 新增 `ToolExecutionUpdateEvent` 的 digest 投影规则；`markdownBody` 卡只在 `ResultDone` 后构建 | §6.2、§8.8、§12.1 |
| Kimi N-5（游标不绑定目标） | MAJOR | 游标含 `s/b/四偏移/m` 并由 `snapshots[s]` 查得 target/instance/watchID；校验目标/实例/watchID/范围/rune 边界/保留位；不匹配返回 `ErrTranscriptCursorExpired`（v4 删去不可实现的「严格前进」，改为构造保证 + 客户端不前进游标判定；`inst` 不在游标编码中，O4-3 / N5-9：以 §6.4 为准） | §6.3 第 2 步、§6.4、§12.1 |
| Kimi N-6（retired 读路径未定义） | MINOR→已修 | retired 与 live 共用同一 `Unchanged/delta/全量/分页` 规则；`instance` 参与匹配；测试 retire 后翻完 >1 MiB | §6.3 第 3 步、§6.4、§12.1 |
| Kimi N-7 / MiniMax n-2,n-3,n-5（常量/超时/base64） | MINOR | `SubAgentSnapshotCap` 统一为 8（未受保护）；全部常量在 agentcore+hostapi 单一来源并由 hostwire 断言相等（含 MaxMetaRunes、ActiveBlockCap、SpoolQuota、内存/pin/retired/snapshot/cursor）；final 超时与 `finalAt` 主动取消；`DecodedBase64Len` 校验 padding/字符；删除 query JSON 等价断言 | §6.1、§6.6、§7.2、§7.3、§8.2 规则 5、§8.4、§12.1 |
| MiniMax N-1（relayout 双计 `-1`） | MAJOR | 新公式去掉前导 `-1`；classic `totalRows()==1+statusPanelHeight()` 逐项等价；classic 视口行数不变测试 | §8.1、§12.1 |
| MiniMax N-2（分配器环依赖） | MAJOR | `bottomChrome(inputRows)` 显式参数（全屏 composer 传 0）；`fullscreenRows(layout)`；同 `inputRows` 幂等测试与顺序无关断言（n-5） | §8.1、§8.5、§12.1 |
| MiniMax N-3（挂起时预留不绘制） | MAJOR | 挂起期间底部区域照常按 layout 绘制（reserved==painted）；镜像断言装配行数 == height；阻塞层结束后恢复遮罩 | §8.9、§8.1、§12.1 |
| MiniMax N-7 / n-6（页预算非 wire-exact/长 Description） | MAJOR | 整 snapshot 序列化预算；`Description/Activity` 截断 512 rune、`ID`/`WatchID`/`Cursor` 长度校验；2000 小块 + 64 KiB 帧测试；v4 修正候选含确切游标等（§15.3 R3-B1） | §6.1、§6.3、§7.4、§12.1 |
| MiniMax N-8（jobId 迁移被 run-end 扫掉） | MAJOR | 行记录 `provisionalUntil`；迁移行/未注册行在宽限内被 `retireUnregisteredRows` 跳过；`retireSweep` 对从未 live 的 id 不 tombstone（v4 且不触发检查器结束，§15.3 MiniMax N-3）；顺序与 negative control 测试 | §8.4、§11.4、§12.1 |
| MiniMax n-1（op 缺 ctx） | MINOR | dispatch 与 op 均带 `ctx`；取消映射与测试（取消范围见 §15.3 R3-M5） | §7.4、§12.1 |
| MiniMax n-4（delta fieldMore 静默截断） | MINOR | 删除 delta 可带 fieldMore 的条款；delta 超预算整体升级全量；末页仍有 `More/fieldMore` → resync | §6.3 第 5 步、§6.5、§8.3、§12.1 |
| MiniMax n-8（`starting` 不清） | MINOR | `starting` 在首次成功/宽限到期/终止错误/目标切换/reset/close 时清零；clock 条件用 `starting` 明确窗口 | §8.2 规则 5/6/8、§8.3 |
| MiniMax n-9（续页 pageBytes 变化） | MINOR | 快照创建时固定 `pageBytes`；续页忽略 `PageBytes` | §6.3 第 2 步、§6.4、§8.3 |
| MiniMax n-10（本地不可取消） | MINOR | `SubAgentJobs.Transcript(ctx, ...)` 与 `SubAgentTranscriptHost` 均带 ctx；读/spool 间检查取消（远程范围见 §15.3 R3-M5） | §6.3、§7.1、§8.2 |
| MiniMax n-11（pin 回到旧目标） | MINOR | 同 Kimi M-3：按 watchID 单 pin，满则拒绝 newcomer；切换目标原子移动（删旧快照）；不复用被驱逐 | §6.4、§8.2 规则 2 |
| MiniMax n-12（同 id 复用假 Unchanged） | MINOR | `Instance` 字段贯穿；不匹配即 Resync；同 id 复用测试 | §6.1、§6.3 第 3/4 步、§6.4、§12.1 |
| MiniMax n-13（unparsed 样式/提示） | MINOR | 标题 `lineDim`、正文 `lineBad`、unbounded 无 `… more` | §5.2、§8.8、§12.1 |
| MiniMax O-3（lease 重试复用 sid） | OBS | 明确闭包使用捕获的 params/sid；不因重试重定向会话 | §7.5、§12.1 |
| MiniMax O-4（Done 双信号） | OBS | 普通响应 `Done=true` 与 `onSubagentRetired` 幂等；final `Unchanged+Done` 也完成冻结（§15.3 R3-M3） | §8.3 步骤 2、§8.4 |

### 15.3 Round 3（`TSD-review3-kimi.md`、`TSD-review3-minimax.md`）

| 编号（来源） | 严重度 | 处置 | 落地位置 |
|---|---|---|---|
| Kimi R3-B1 / MiniMax n-1（页预算未含游标；信封 id 上界未强制；游标长度非构造有界） | BLOCKER | 装页候选 = 最终返回 snapshot（含确切 `NextCursor`、`Resync`、`Pinned`、`HasMore`、非 nil Blocks、完整元信息）；精确 JSON 字节记账（转义长度前缀和，差分测试与 `json.Marshal` 等价）+ rune 二分 + 一次 marshal 后置断言，O(page²) 消除；游标只含快照 id `s-<n>`（≤32B）+ 偏移 + more 位图，编码最大 ≤172B（测试断言 ≤512）；信封契约明确限定 id ≤64B 客户端，manager 用 64B 占位 id 构造真实 `Response` 整帧硬检查；边界页测试（加游标后恰好超限必须退回） | §6.1（常量/约定）、§6.3 第 2/6/7 步、§6.4（游标）、§7.2、§7.4 第 7/8 步、§12.1、§13.1 |
| Kimi R3-M1（pin 先于目标校验 → 占用 8 槽） | MAJOR | 先查 live→retired；不存在直接 `ErrNoSuchSubAgent`，不建/不刷新/不移动任何 pin；存在后才获取/续期/原子移动（移动删旧快照）；游标路径可直接对快照目标获取（槽满 `Pinned=false`）；测试 not-found×8 后第 9 个合法 viewer 成功 | §6.3 第 1/2 步、§6.4、§12.1 |
| Kimi R3-M2 / MiniMax N-1（`Release` 删除共享 spool） | MAJOR | spool 归属实例；`Release` 只释放该 watchID 的 pin 与其拥有的分页快照，绝不删除/截断/写入 spool；spool 只随 retired 过期、同 id 复用、`Shutdown` 删除；`Release && !Pin` 短路不读正文（n-10）；测试两查看者 Release 后另一人翻完无 Omitted | §6.2（spool 生命周期）、§6.3 第 0 步、§6.4、§12.1、§13.1 |
| Kimi R3-M3 / MiniMax n-3（final `Unchanged+Done` 不完成最终拉取） | MAJOR | 在 `Unchanged` 分支（`pending==nil`）校验后：若 `req.kind==transcriptFinal || finalPending` 且 `snap.Done` → 立即 `frozen=true, finalPending=false, ended=true`；`Done=false` 则保持 finalPending 重试；测试「已提交 R → retire → Unchanged+Done → 冻结且无不完整提示」 | §8.3 第 2 步 `Unchanged`、§8.2 规则 3/5、§8.4、§11.3、§12.1 |
| Kimi R3-M4 / MiniMax N-2（未受保护续页刷新绕过快照上限；watchID 生命周期矛盾；**v5 进一步允许续页刷新自身 TTL，但容量保护仍只由 live pin 授予**） | MAJOR | 保护唯一来源 = live pin（`pins[watchID].targetID == snap.targetID`）；删去「最近刷新过即保护」旁路；未受保护快照 ≤ `SubAgentSnapshotCap=8`（仅容量淘汰，TTL 由 v5 N-10 允许续页刷新）；每 watchID 仅 1 个 pinned 快照（新全量/移动 pin 替换旧）；表硬上界 16；`watchID` 为检查器会话级稳定（仅 reset/swapToSession 换新），删除「新目标新 watchID」条款；pin 移动原子化；测试 Tab 9 目标全 `Pinned=true`、>8 未受保护并发分页表 ≤16、预览↔全屏游标不失效 | §6.1（PinMax/SnapshotCap 注释）、§6.3 第 1/2/6 步、§6.4（pin/snapshots/游标/结束与 pin）、§8.2（WatchID/规则 2）、§8.4、§12.1 |
| Kimi R3-M5（远程取消不到达服务端） | MAJOR | 如实界定：本地直连 `ctx` 真正中止读与 spool 读取；远程传输按既有策略以 `context.Background()` 执行会话工作，取消只停本地等待并丢弃迟到响应；服务端工作量由每页只读相交块、快照不驻留正文、`Release` 短路、单在途独立界定；测试分别覆盖本地中止与远程立即返回+迟到丢弃+服务端完成无损坏；删除「远程可中止」表述 | §6.3 开头、§7.1 第 3 步、§7.4 取消语义、§7.5、§7.6 取消行、§8.2 取消范围、§12.1、§13.1 |
| Kimi R3-M6 / MiniMax n-7（TUI 提交正文无界；快照表/行缓存总量/磁盘无上界；**v5 修正合计上界为 RAM ≤40 MiB / 磁盘 ≤160 MiB 并加 `viewsMaxDisk` 强制与记录回收**） | MAJOR | TUI `viewStore`：每视图 RAM 8 MiB 预算 + 32 MiB 临时文件溢出（单块 >8 MiB 或超配额 → 本地 `omitted` + 原因），按需读回; views 合计磁盘（v5 修正为 ≤160 MiB 并强制 `viewsMaxDisk`）；pending.store 提交时采纳不复制；每 view 行缓存合计 ≤8192 行（远距优先淘汰）；全屏/关闭/LRU/reset 释放并删临时文件；runtime 分页快照只存 `snapshotBlock` 元数据+`spoolRef` 不持有正文（续页从 spool 按需读）；测试小预算翻页后 MemBytes/DiskBytes ≤ 预算、全部块可读回、关闭后目录为空 | §6.3 第 6/8 步、§6.4（`pinnedSnapshot`/`snapshotBlock`）、§8.2（struct/viewStore）、§8.3（内存与渲染上界）、§8.8、§12.1、§13.1 |
| Kimi R3-M7（有界任意滚动无可执行设计，与整卡渲染器冲突） | MAJOR | 统一 `blockRowSource` 接口（`TotalRows`/`Rows(start,end)`）；三类实现：小块缓存行源、16 KiB 换行分段大块行源（段行数前缀和 ≤4096 稀疏检查点）、围栏安全 Markdown 分段 + `toolCard.cardSections` 分节行源（大节降级分段 + 提示）；`viewRowIndex` 定位全局行；`lineWindow` ≤ `3×viewport+2`；声明首次建索引 O(块) 一次、之后任意滚动/跳转 O(相交段)；测试分段拼接==全量、随机偏移正确、段访问计数 ≤3、分配/索引条目上界、宽度/流式变化更新 | §8.8（行源契约/三类实现/全局行坐标/滚动）、§8.2（struct/常量）、§8.3、§12.1、§13.2 |
| Kimi R3-m1（响应目标/续页元信息身份不校验） | MINOR | `applyTranscriptResponse` 第 0 步 `snap.ID != req.targetID` → `bumpResync(view, reason, true)`；续页校验 `ID/Instance/Rev/Done/Description/Activity/Tokens/StartedAt` 与 pending 相同；pending 创建用 `snap.ID` 作 `targetID`；测试错 ID 首页/delta/续页 | §6.5、§8.2 响应处理、§8.3 第 0/1 步、§12.1 |
| Kimi R3-m2（重同步计数/终态可被覆盖，阈值不一致） | MINOR | 唯一 `bumpResync(view, reason)` 返回恰好一个 outcome；所有失败分支只调用一次并立即返回；阈值统一 `>=3`；`mergeTerminal` → 粘性 `terminalErr` 直到显式目标/会话重置；测试连续失败计数只增一次、终态后不再调度 | §6.5、§8.3（bumpResync/错误处理）、§11.3、§12.1 |
| Kimi R3-m3（final 超时 `min` 与 `≥1s` 矛盾） | MINOR | 超时 = `min(10s, max(0, time.Until(finalAt)))`，无 1s 下限；`Until(finalAt) <= 0` 在发起前先冻结；测试 `finalAt` 前 100ms 超时为 100ms、非正直接冻结 | §8.2 规则 5/6、§7.6、§12.1 |
| Kimi R3-m4 / MiniMax n-8（活跃块有界性只是断言） | MINOR | 新增 `SubAgentTranscriptActiveBlockCap=2 MiB` + `LiveCapped` 标志；活跃块实时正文超限只保留前缀并 `rev++`；`fit()` 在已落定块溢出仍超 `childCap` 时按 Seq 降序截活跃块至 `min(2MiB, remaining)`，截空必终止；落定事件（`MessageEnd`/`ToolExecutionEnd`）权威替换全文并清 `LiveCapped`，随后按已落定规则溢出/Omitted；每子 agent `childCap=min(32MiB,128MiB/n)` 随注册数收紧；测试超大活跃块（模拟 `MaxResultBytes=-1`）与落定替换 | §6.1（常量/字段/约定）、§6.2（映射表/内存预算）、§8.4/§8.8（LiveCapped 渲染）、§12.1、§13.1 |
| MiniMax N-1（同 Kimi R3-M2） | MAJOR | 已在上表 R3-M2 处置 | 同上 |
| MiniMax N-2（同 Kimi R3-M4） | MAJOR | 已在上表 R3-M4 处置 | 同上 |
| MiniMax N-3（宽限后 sweep 冻结晚注册子 agent） | MAJOR | `retireSweep` 且从未 `liveSeen` 的 id：只移除行、不 tombstone、不触发检查器结束流程（不关预览/不冻结/不发起 final）；若检查器目标为该 id，重置 `errMsg/retry` 并重给 `starting=now` 宽限窗口，重新收养后恢复轮询；窗口内仍不注册由宽限到期终止；测试 run 结束→sweep→3s 后注册→恢复轮询且不显示已结束 | §8.1（数据来源）、§8.4（retireSweep 分支）、§8.2 规则 3/5、§11.4、§12.1 |
| MiniMax N-4（`markdownBody()` 状态规则破坏 task 报告） | MAJOR | 规定改为仅在 `markdownBody()` 顶部新增 `if c.state == cardInterrupted { return false }`，保留 `cardWarn` 判空与 `task`/`compaction` 规则；明确 `applyToolEnd` 在设 state 前调用 `markdownBody()` 的既有契约（此时 `cardRunning` 仍走 Markdown）；删除「cardSuccess 才走 Markdown」表述；测试 settled task 卡 `body == result` | §5.3、§8.8（toolCard 段）、§12.1 |
| MiniMax N-5（composer 全屏 + 阻塞层不可见却拥有按键） | MAJOR | 新增 `reconcileComposerFullscreen()`：`blockingOverlayActive() && input.Fullscreen()` 时 `SetFullscreen(false, 0)`（保留草稿）并 `relayout()`；在 `Update` 后与 `handleKey`/`renderContent` 入口幂等调用；进入检查器全屏同样退出 composer 全屏；阻塞层结束不自动恢复 composer 全屏；测试 Ctrl+E + permission/ask 可见可操作且几何正确 | §8.5、§8.8（进入）、§8.9（矩阵行 1–6 与说明）、§12.1、§13.1 |
| MiniMax n-2（装页 O(page²)） | MINOR | 精确字节记账 + 前缀和二分 + 每页一次 `json.Marshal`；复杂度声明；2000 小块测试断言 marshal 调用 O(1) 与分配界 | §6.3 第 7 步、§12.1 |
| MiniMax n-4（§8.3 第 1 步缺 pending 期间 `Unchanged` 丢弃） | MINOR | 第 1 步第一句 `snap.Unchanged == true → 丢弃返回 mergeOK`；测试 pending 期间收到 Unchanged 后 pending/游标不变 | §6.5、§8.3 第 1 步、§12.1 |
| MiniMax n-5（§12.1 两条几何断言不可能通过） | MINOR | 内联 composer 断言改为 `otherFixed + totalRows() <= height` 时装配 == height（overloaded 项只断言 ≤ height 与无 panic）；无环/幂等改为「同 inputRows 幂等、全屏 composer 草稿无关、relayout 布局与 `bottomChromeLayout()` 顺序无关」 | §8.1、§12.1 |
| MiniMax n-6（`hostapi` 未声明 `MaxMetaRunes` 及新增常量） | MINOR | §7.2 常量列表补齐 `MaxMetaRunes`、`ActiveBlockCap`、`SpoolQuota`、内存/pin/retired/snapshot/cursor（秒计）与全部 reason；§7.3 断言全部相等 | §7.2、§7.3、§12.1 |
| MiniMax n-9（「严格前进」游标校验不可实现） | MINOR | 删除服务端位置历史比较；游标指向不可变快照任意合法位置（重试幂等）；构造保证每个发出的 `NextCursor` 严格晚于页起点；客户端以 `NextCursor == expectedCur` 判定不前进违例 → `bumpResync(view, reason, true)`；测试重试同一游标幂等、不前进游标被拒 | §6.3 第 7 步、§6.4（游标）、§6.5、§8.3、§12.1 |
| MiniMax n-10（`Release` 仍执行整查询） | MINOR | `Release && !Pin` 在第 0 步短路返回空快照（不查目标、不读 spool、不建快照）；`Release && Pin` 释放后走正常路径；测试读取探针为零 | §6.3 第 0 步、§8.2（releaseSubAgentPin）、§12.1 |
| MiniMax n-11（`previewHidden` 循环依赖；`startupGrace` 未声明） | MINOR | 分配器预览期望只读 `m.inspector.mode == inspectorPreview`（不读输出 `previewHidden`）；`startupGrace=5s`、`transcriptRequestTimeout=10s`、`transcriptFinalTimeout=10s` 与行预算常量在 §8.2 顶声明为包级常量；§8.3 统一引用 | §8.1、§8.2（常量）、§8.3 |
| MiniMax O-1（快照表上界陈述错误） | OBS | 已修正为表硬上界 `SubAgentPinMax + SubAgentSnapshotCap = 16`（每 watchID 单 pinned 快照，未受保护 ≤8） | §6.1、§6.3 第 6 步、§6.4 |
| MiniMax O-2（spool 写盘在 `d.mu` 内阻塞） | OBS | 两阶段：正文拷贝在锁内，追加在锁外，重新加锁校验 rev 后发布 `spilled` 引用并释放内存 | §6.2（spool 记录与配额）、§12.1 |
| MiniMax O-3（spool 路径 `<session>`/命名矛盾） | OBS | 注册表目录 `MkdirTemp("$PIGO_HOME/subagent-spool","jobs-")`（0700）+ 文件 `<instance>.jsonl`；不依赖 session id | §6.2 |
| MiniMax O-4（锁序未声明） | OBS | 明确唯一嵌套 `r.mu → d.mu`；`Transcript` 持 `d.mu` 时不取 `r.mu`；并发测试 | §6.2（锁序）、§12.1 |
| MiniMax O-5（空闲后台子 agent spinner 帧不推进） | OBS | `spinnerTickMsg` 中 `advance()` 条件改为 `m.running || m.subagents.active() > 0` | §8.1、§8.6、§12.1 |
| MiniMax O-6（实时 partial 未裁剪，与「执行器后投影」措辞矛盾） | OBS | 明确 live partial 为裁剪前数据（可能暂时较大），落定以最终投影为准；活跃块另有 2 MiB `LiveCapped` 前缀上限，落定清除 | §2.2、§6.1、§6.2、§8.8、§13.1 |

---

### 15.4 Round 4（`TSD-review4-kimi.md`、`TSD-review4-minimax.md`）

Round 4 两个报告均判 FAIL，但结论为「协议/租约/快照/终结/几何/渲染器均已成立，剩余为局部记账与精度问题」；无新 BLOCKER。

| 编号（来源） | 严重度 | 处置 | 落地位置 |
|---|---|---|---|
| Kimi N-1 / MiniMax N4-2（非游标请求整转录 rehydrate，与「每页只读相交块」矛盾） | MAJOR | 步骤 3 只拷贝元数据 + `spoolRef` + 逃逸长度（零 I/O）；delta 先用长度精确预算，超页不读即升级全量，否则只读变更块；全量同步**先流式冻结/复用 spool 引用**（逐块，常驻 ≤ 一页载荷 + 一个块记录）再装页；`Unchanged` 零读取；非游标请求受每注册表并发槽 `SubAgentTranscriptSlots=2`（带 ctx）限制；修正 §6.2/§7.4/§13.1 的工作量与内存措辞；新增峰值分配与 per-poll spool 读计数测试 | §6.1（Slots 常量）、§6.2（读取/并发槽）、§6.3 第 0/3/5/6 步、§7.4、§11.1、§12.1、§13.1 |
| Kimi N-2（`spoolBytes` 累计计数、配额无优先级） | MAJOR | `spoolBytes` 改为**当前占用**，记录删除（retired 过期、同 id 复用、快照淘汰、Shutdown、压缩）即扣减；配额三档优先：retired 冻结 = 快照冻结 > live 溢出（live 可用 `quota - SpoolReserve(64 MiB)`，即 192 MiB 上限，不驱逐既有记录，先降级自身）；`spoolIndex` 按 `(instance,seq,rev)` 去重 + 引用计数，释放时 `refs==0` 才删与扣减；新增回收/优先级/去重测试 | §6.1（SpoolReserve）、§6.2（记录/配额/优先级/去重/失败）、§6.3 第 6 步（记录回收）、§12.1、§13.1 |
| Kimi N-3 / MiniMax N4-1 / N4-8（记账转义集不完整；O(len) 前缀表） | MINOR→已修 | 完整镜像 `encoding/json`（escapeHTML=true）：`"`、`\`、`\n`/`\r`/`\t`、其余 C0、`<`/`>`/`&`、U+2028/U+2029、非法 UTF-8 字节 → `\ufffd`；`jsonEscapeRune` 表驱动差分；`StartedAt` 令牌按实际值一次 marshal 计长；密度增量含尾块 `More`/`fieldMore` 与 `HasMore` 联动；稀疏转义列表 `[]escSpan`（O(#escaped) 内存）取代前缀表；差分测试扩展 `<>&`、U+2028、孤立非法字节、纳秒时间 | §6.3 第 7 步第 2/3 项、§12.1 |
| Kimi N-4（零单位/元信息空页无规则） | MINOR | 新增第 3b 步：0 块且元信息可装 → 单页空 `Blocks:[]`；元信息自身或首单位 1 rune 装不下 → 无条件 `ErrTranscriptTooLarge`（不 panic、不触发后置断言）；两个单测 | §6.3 第 7 步 3b、§12.1 |
| Kimi N-5 / MiniMax N4-4（`knownVersions()` 未定义；本地 omitted 块破坏 append） | MINOR | `viewBlockMeta` 增 `textLen/argsLen/resultLen/diffLen` 与 `bodyValid`；定义 `knownVersions()`：只报告 `bodyValid` 的最后 ≤16 块、不读正文；本地 omitted 块不进 `Known`，服务端因此发完整替换；`mergeBlocks` 对本地 `bodyValid==false` 块把任何 `Start>0`/`Present=false` 当替换而非失败；9 MiB 块占位 5 次轮询稳定测试 | §8.2（viewBlockMeta/knownVersions）、§8.3（delta merge）、§12.1 |
| Kimi N-6 / MiniMax N4-5（TUI 磁盘上界 128 vs 160；`viewsMaxDisk` 未强制） | MINOR | 全局至多 1 个 pending store；诚实上界 RAM ≤ 40 MiB、磁盘 ≤ 160 MiB；`viewsMaxDisk = 5 * viewSpoolQuota` 在提交与 LRU 时强制淘汰最旧 view 直至满足；修正 §8.3/§13.1/§14 全部数字 | §8.2（常量）、§8.3（内存与释放点）、§13.1、§14 |
| Kimi N-7（pending 丢弃路径缺关闭/删文件） | MINOR | 统一 `discardPending(view)`（关闭并删除 pending store），目标切换、最终抢占、close、reset、`bumpResync` 全部经它；测试各路径后临时目录无残留 | §8.2（规则 2/3/8、辅助）、§8.3（bumpResync/释放点）、§12.1 |
| Kimi N-8（模式切换被当目标切换而丢 pending） | MINOR | 仅 `targetID` 变化才 `targetGen++`/取消/丢弃 pending；预览↔全屏同目标只重算布局，保留 `current` 与 `pending`；测试在途页不取消、`pages` 继续增长 | §8.2 规则 2、§12.1 |
| Kimi N-9（全屏 composer 下预览抢键） | MINOR | 优先级第 9 行增加「且 `!m.input.Fullscreen()`」；全屏 composer 时 `Enter`/`↑/↓`/`Esc` 归编辑器；键测试 | §8.9 矩阵第 9 行、§12.1 |
| Kimi N-10（未受 pin 保护的慢速分页循环过期/假 desync） | MINOR | 容量保护仍只由 live pin 授予；续页刷新快照自身 `expiresAt`（仍受 8 槽容量淘汰）；`ErrTranscriptCursorExpired` 走 `bumpResync(..., count=false)` 不计入终态阈值；测试连续 5 次 cursor expired 仍可恢复 | §6.3 第 2 步、§6.4 snapshots、§6.5 bumpResync、§8.3 错误处理、§12.1 |
| Kimi N-11（`s-<n>` 与响应 `ID` 混淆） | MINOR | 快照表 key 更名 `snapKey`；响应 `ID` 恒为 target id、`snapKey` 绝不出现在响应；续页与校验措辞统一 | §6.3 第 2/6 步、§6.4、§12.1 |
| MiniMax N4-3（viewStore 追加无回收 → 普通滚动耗尽配额） | MAJOR | 记录可回收：旧记录计入 `deadBytes`；v6 起压缩触发改为**死字节驱动**（`live+new>quota` ∨ `dead>max(quota/4,64KiB)` ∨ `live+dead+new>quota`），`DiskBytes()` 为物理大小，`compact()` 关 handle→rename→重开，内容未变复用旧记录（见 §15.5 R5-1/N5-1 与 §15.6 K6-4）；churn 测试分静态/内容变化两种 | §8.2（viewStore/方法）、§8.3（内存与释放点）、§12.1、§13.1 |
| MiniMax N4-6（manager 续页后置条件与「续页忽略 PageBytes」矛盾） | MINOR | `p.Cursor != ""` 时跳过 `len(raw) > page` 后置比较（快照创建时的 pageBytes 权威） | §7.4 第 7 步、§12.1 |
| MiniMax N4-7（§6.1 `LiveCapped` 不变量与 `markDone` 矛盾） | MINOR | §6.1 字段注释与约定改为「只有权威落定事件清除；被 `markDone()` 中断且曾 capped 的块保留 true」 | §6.1 |
| MiniMax N4-9（`mergeBlocks` 双重声明；`applyTranscriptResponse` 非纯函数） | MINOR | 删除 §8.3 过时声明（唯一签名在 §8.2）；`applyTranscriptResponse(m, view, req, snap)` 显式传入 `m`（只读 inspector 字段） | §8.2、§8.3 |
| MiniMax N4-10（`fit` 持 `r.mu` 做磁盘 I/O） | MINOR | 注册表在 `r.mu` 下只收集 `(digest, childCap)`，释放锁后逐个 `fit`；并发测试断言 trim 期间 `r.mu` 不被持有（另一 goroutine 的 `LiveSnapshot` 不被阻塞） | §6.2、§12.1 |
| OBS-1（`liveSeen` 每 tick 重置 → 快子 agent 被判从未 live） | OBS | 新增只增不减的 `everLive`（v6：声明在 Model 上，由所有 id-bearing 事件写入；见 §15.5 R5-9/N5-5）；never-live 判定用 `everLive`；快子 agent 单 tick 测试 | §8.4、§12.1 |
| OBS-2（首次打开大块 Markdown 同步建索引阻塞 TUI） | OBS | 首帧只计前行，`unknown` 块 footer 显示 `… / …`；异步 `subagentIndexMsg` 分批（≤8 块/4 ms）回填，命令只接收正文副本（v6，R5-5/N5-7）；测试计数探针与 footer 收敛 | §8.2（msgs）、§8.8、§10、§12.1 |
| OBS-3（`Release` 与迟到 `Pin=true` 的竞态） | OBS | v6：`releasedAt[watchID]` 存 `{seq: PinSeq, at, targetID}`，按请求序号抑制迟到的更早 `Pin=true`（新 `PinSeq` 正常获取；见 §15.5 R5-8/N5-4） | §6.3 第 0/1 步、§6.4 字段、§12.1 |
| OBS-4（`guardLease` 重试重复冻结 spool） | OBS | 冻结记录按 `(instance,seq,rev)` 去重（`spoolIndex`），重试复用既有记录、不重复写/不重复扣配额 | §6.2（去重/重试幂等）、§6.3 第 6 步、§12.1 |
| OBS-5（`mergeBlocks`/`releaseSubAgentPin` 签名漂移；常量放置歧义） | OBS | `mergeBlocks` 唯一签名在 §8.2；`releaseSubAgentPin` 签名 v7 为 `(watchID string, pinSeq uint64)`（`targetID` 仅在文档说明）；常量放置明确：`Method*` 常量必须在 `wire.go`（`mapping_test.go` 解析该文件），其余 `SubAgent*` 常量在 `subagent.go` | §7.2、§8.2、§8.3 |
| OBS-6（`reconcileComposerFullscreen` 在值接收者 `renderContent` 中改状态无效） | OBS | 仅在 `Update`/`handleKey` 调用改状态；`renderContent` 只按 `blockingOverlayActive()` 选分支，不改状态 | §8.5、§8.9、§12.1 |
| OBS-7（同 id 复用删除 pins 致瞬间未固定） | OBS | `watchChild` 复用同 id 时**保留**指向该 id 的 pins（仍删旧 retired/旧快照/旧 spool） | §6.4 retired 清理、§12.1 |
| MiniMax O4-2（冻结后 pin 过期回收的安全前提） | OBS | v6 落地正文：§8.4「冻结后」与 §13.1「已结束重开」均已写入安全前提（全部块已提交在 `viewStore`；未来重拉须先 `Pin=true`） | §8.4 冻结后、§13.1 |
| MiniMax O4-3（§15.2 过时游标描述） | OBS | §15.2 的 Kimi N-5 行已更正为不含 `inst`（`s/b/四偏移/m`），并与 §6.4 一致 | §15.2、§6.4 |
| MiniMax O4-4（启动宽限 ~10s 后晚注册仍永久终止） | OBS | `observe` 重新收养时若 `terminalErr` 为启动宽限文案则清除并恢复轮询（同时 `everLive` 记录） | §8.4、§12.1 |


### 15.5 Round 5（`TSD-review5-kimi.md`、`TSD-review5-minimax.md`）

| 编号（来源） | 严重度 | 处置 | 落地位置 |
|---|---|---|---|
| Kimi R5-1 / MiniMax N5-1（`viewStore` 压缩触发按存活集而非死字节；`DiskBytes` 隐藏死字节；churn 测试不可达） | MAJOR | 压缩触发死字节驱动（`live+new > quota` ∨ `dead > max(quota/4, 64 KiB)` ∨ `live+dead+new > quota`）；`DiskBytes()` 改为物理文件大小并用于配额与 `viewsMaxDisk`；`compact()` 关 handle→rename→重开（Windows）；重溢出内容未变复用旧记录；churn 断言改为物理大小 ≤ 配额且默认预算下 `compactions>0` 可达，加 12 MiB 场景与单次无替换 negative control | §8.2（viewStore/方法）、§8.3（预算与释放点）、§12.1、§13.1、§14 |
| MiniMax N5-2 / Kimi R5-7（`spoolBytes` 两种定义；压缩规则悬空引用；`spoolRef` 双重声明；`spoolKey.rev` 未定级） | MAJOR/MINOR | 统一 `spoolBytes` = 文件内全部记录（存活+未压缩死记录）字节和；新增文件级压缩回收规则（触发、归属、锁序、关 handle→rename→重开、重算 `off`）；`spoolRef` 唯一声明 `{off,size,key,textLen,argsLen,resultLen,diffLen,refs}`，`spoolKey.rev` = 块级 `full.Rev`；删除悬空引用；`snapshotBlock` 字段长度移注到 `ref` | §6.2（记录格式/配额/压缩/去重/失败）、§6.3 第 6 步、§6.4、§10、§12.1 |
| MiniMax N5-3（§7.6 cursor-expired 仍走 `>=3` 阈值） | MINOR | §7.6 单元格改为 `bumpResync(view,"cursor expired",count=false)`，不计入 `>=3` 终态阈值 | §7.6 |
| Kimi R5-8 / MiniMax N5-4（`releasedAt` 按 watchID+时间窗，`Release` 毒化重开与自携 `Release&&Pin`；`PinSeq` 异步重开仍受限） | MINOR | 查询新增 `PinSeq`（单调请求序号）；`releasedAt[watchID]` 存 `{seq,at,targetID}`；步骤 1 按序号抑制 `PinSeq <= released.seq`（迟到），`PinSeq >` 正常获取；`Release&&Pin` 自携不重 pin；`PinSeq==0` 回退按 `(watchID,targetID)` 5s；客户端 `pinSeq++` 贯穿查询构造；新增顺序判定测试 | §6.1（Query）、§6.3 第 0/1 步、§6.4（releasedMark）、§7.2（WireParams）、§8.2（inspector/pinSeq、WatchID）、§8.3（查询构造）、§12.1 |
| Kimi R5-9 / MiniMax N5-5（`everLive` 归属错误且只来自 tick 快照） | MINOR | `everLive` 移到 `Model`（紧邻 `liveSeen`，不在 `subagentInspector`），由所有 id-bearing 事件写入（progress/done/observe/jobId 迁移/transcript 成功），`closeInspector`/`reset` 不清、仅 `swapToSession` 清；单 tick 测试改为驱动 `subagentProgressMsg` | §8.2（struct、规则 7/8）、§8.4、§12.1 |
| Kimi R5-2（§6.3 第 8 步与 §12.1 对未受保护快照 TTL 矛盾） | MINOR | §6.3 第 8 步改为「每次成功续页刷新 `expiresAt`（无论是否受 pin 保护）」；§12.1 改称未受保护快照 TTL 由续页刷新、但不受容量保护 | §6.3 第 8 步、§12.1 |
| Kimi R5-3（§11.3 仍称 `markDone()` 清 `LiveCapped`） | MINOR | §11.3 改为「保留 `LiveCapped`」，与 §6.1/§6.2/§8.8 一致 | §11.3 |
| Kimi R5-4（§8.2/§13.1 旧服务端工作模型与并发槽矛盾） | MINOR | 两处改用 §7.4 精确表述（按用途读取、全量流式冻结、并发槽 2、被放弃请求占槽到冻结结束） | §8.2（取消范围）、§13.1 |
| Kimi R5-5 / MiniMax N5-7（异步索引命令触碰无锁 `viewStore`；`subagentIndexMsg` 无过期规则） | MINOR | `Update` 先拷贝正文副本传入纯值 `indexReq`，命令只返回计数、绝不触碰 `viewStore`/`Model`；`subagentIndexMsg` 加五元组+`indexing` 丢弃规则；`-race` 测试（**已由 §15.7 R5-5/N5-7 改为不可变字符串头别名、不复制正文，并被 §15.8 K8-0/N8-1 的 `indexBatchCap` 取代**） | §8.8、§10（msgs.go）、§12.1 |
| Kimi R5-6 / MiniMax N5-6（`jsonEscapeRune` 无法区分孤立非法字节与合法 U+FFFD） | MINOR | 改为字节感知 `jsonEscapeAt(s,i)(outBytes,consumed)`，字符串级差分并覆盖 U+FFFD `EF BF BD` 与孤立非法字节 | §6.3 第 7 步第 2 项、§12.1 |
| MiniMax N5-8（§8.3 允许关闭后保留 store，与规则 8/测试矛盾） | MINOR | 删除该许可；`closeInspector` 一律关闭并删除当前 view store（仍有 active 行只留元数据索引），关闭后临时目录为空 | §8.2 规则 8（重置入口）、§8.3（释放点）、§12.1、§13.1 |
| Kimi R5-10 / MiniMax O4-2（冻结后 pin 过期的安全前提仅在处置表） | OBS | 写入 §8.4「冻结后」与 §13.1「已结束重开」正文 | §8.4、§13.1 |
| Kimi R5-11（`viewsMaxDisk` 强制分支不可达/测试空洞） | OBS | 明确和为物理大小含 pending、由每 store 配额构造保证，作为防御性断言并用注入超配 store 测试覆盖分支 | §8.3、§12.1 |
| Kimi R5-12（`SpoolReserve` 被 retired 与快照冻结等优先级共享） | OBS | 诚实声明两档共用保留额先到先得，只保证 live 溢出不饿死 retired/快照冻结 | §6.2（优先级） |
| Kimi R5-13（单页全量同步仍冻结并丢弃记录） | OBS | 单页可装下时**不冻结、不写 spool**，直接从 RAM/已有 ref 装页；多页才流式冻结 | §6.2（读取）、§6.3 第 6 步、§12.1、§13.1 |
| Kimi R5-14（容量淘汰驱动的重同步活锁；`sizeMin` 实为上界） | OBS | `sizeMin` 改称预算上界 `sizeMax` 并说明原始/逃逸长度关系；9+ 未受保护查看者的降级如实归入「未受保护 ≤8」 | §6.3 第 5 步、§6.4（snapshots） |
| Kimi R5-15（TUI 合计 RAM 40 MiB 仅静息成立） | OBS | 全部陈述改为「静息 ≤40 MiB + 至多一个正在渲染块，瞬态 ≤48 MiB」并加断言（**已被 §15.7 K7-1/N7-5 取代：瞬态 ≤ 40 + 8 + `indexBatchCap` ≤ 56 MiB**） | §2.1、§8.3、§12.1、§13.1、§14 |
| MiniMax N5-9（声明漂移：`GetBlock`/`Put`/`Spill`/`合并算法` 位置） | OBS | 统一为 `Get(seq)`/`Set`/`SpillUntil`；`合并算法` 处说明「声明见 §8.2、实现见 §8.3」；§15.2 游标行更正（O4-3） | §8.2、§8.3、§12.1、§15.2 |
| MiniMax N5-10（查看实时大子 agent 的 spool 磁盘代价） | OBS | 在 §6.2 写入「观看一个 20 MiB live 子 agent 占用约一个转录大小 spool 直到退役」 | §6.2（优先级后） |
| MiniMax N5-11（跨页字段每页重读整条记录） | OBS | 在 §13.1 如实注明多页字段每页重读整条记录（O(P×record) I/O，非正确性缺陷） | §13.1 |
| MiniMax N5-12（`viewsMaxDisk` 是否含 pending） | OBS | 明确「和含 pending store」 | §8.3、§13.1 |


### 15.6 Round 6（`TSD-review6-kimi.md`、`TSD-review6-minimax.md`）

| 编号（来源） | 严重度 | 处置 | 落地位置 |
|---|---|---|---|
| K6-2 / N6-1（§7.4 构造 query 丢 `PinSeq` → 远程序号抑制失效） | MINOR | §7.4 第 5 步加 `PinSeq: p.PinSeq`；hostmanager 矩阵加「`pinSeq` 转发到 host」用例 | §7.4 第 5 步、§12.1 |
| K6-1（§6.3 第 1 步仍把快照 TTL 续期门控在 pin 上） | MINOR | 第 1 步改为只续 pin 的 `expiresAt`；快照 TTL 一律每次续页刷新（指第 2 步） | §6.3 第 1 步 |
| K6-3 / N6-2（§6.2/§11.1 先冻结再判单页） | MINOR | 先按元数据估算单页可装下 → 不冻结不写 spool；多页才流式冻结；§11.1 流程同步 | §6.2 读取、§11.1 |
| K6-4 / N6-4（未变复旧记录使 `compactions>0` 不可达；无指纹字段） | MINOR | `storedBlock.spilledRev` 为内容未变指纹（`meta.rev == spilledRev` + 长度一致）；churn 测试分静态（`compactions==0, DeadBytes()==0`）与内容变化（`compactions>0, DiskBytes()==liveBytes`）两类，12 MiB 用例改为内容变化 | §8.2（storedBlock/注释）、§8.3、§12.1 |
| K6-5 / N6-3（runtime 压缩触发 `OR` vs `max`） | MINOR | 统一为 `deadBytes > liveBytes` **或** `deadBytes > SubAgentTranscriptSpoolQuota/8`；§10/§13.1 同步；保留 `≤ 2×live` 断言 | §6.2、§10、§13.1、§12.1 |
| K6-6 / N6-O9（压缩重写/关闭 handle 与锁外读竞态；追加被 rename 丢） | MINOR/OBS | 每实例 `spoolGen`；读路径拷贝 `spoolRef+gen` 后独立 `os.Open` 读并校验 `(seq,rev)==key`，不符/gen 变/失败重取重读一次否则 `Omitted`；压缩期间追加阻塞（`compacting` 标志）或暂存重放到新文件，绝不写旧文件；并发追加测试 | §6.2（压缩回收）、§12.1 |
| K6-7（`spoolIndex` 值映射与 `*spoolRef` 持有者脱节） | MINOR | 改为 `map[spoolKey]*spoolRef`，`spilled`/`snapshotBlock.ref` 共享同一指针 | §6.2（去重）、§6.4（字段） |
| K6-8 / N6-6（异步索引拷贝最多 64 MiB 正文、破坏 48 MiB 上界与 Update 响应） | MINOR | 明确为不可变字符串头别名（不复制数据）；批受块数与 `indexBatchBytes=2 MiB` 双重约束（单块超 2 MiB 单独成批）；§13.1 说明别名不增常驻；测试断言每批字节 ≤ 2 MiB（**「每批 ≤ 2 MiB」断言已被 §15.8 K8-0/N8-1 取代为 `indexBatchCap = max(indexBatchBytes, 单块正文)`**） | §8.2（常量）、§8.8、§12.1、§13.1 |
| K6-9 / N6-O2（`jsonEscapeAt` 签名含无定义 `err`） | OBS | 改为 `jsonEscapeAt(s string, i int) (outBytes, consumed int)` | §6.3 第 7 步第 2 项 |
| K6-10 / N6-O6（`indexing` 无字段声明） | OBS | `subagentTranscriptView` 增加 `indexing map[int]bool`（完成清除、过期消息据此丢弃） | §8.2（struct）、§8.8 |
| K6-11（配额拒绝时未先压缩有死字节的实例） | OBS | 写因配额失败前先对各 `deadBytes>0` 实例压缩一次并重试一次，仍失败才 `Omitted` | §6.2（失败语义） |
| K6-12 / N6-O1（`reqSeq` 未用；`releaseSubAgentPin` PinSeq 两种写法；§11 示例缺 pinSeq；§15.4 过时行） | OBS | 删 `reqSeq`；`releaseSubAgentPin(watchID string, pinSeq uint64)`；Release 序号统一 `++inspector.pinSeq`（先发 Release 再重置）；§11.1/§11.4 示例补 `pinSeq`；§15.4 N4-3 行改为 v6 触发并指向 §15.5（**签名与 Release 归属已被 §15.7 N7-2、§15.8 N8-2 与 §15.9 K9-1/K9-2 取代：`releaseSubAgentPin(sid, targetID, watchID, pinSeq)`，`resetSubagentInspector` 不发 Release**） | §8.2（struct/方法/规则 8）、§8.3（WatchID）、§11.1、§11.4、§15.4 |
| N6-5（`releasedAt` 只清理被超越项 → 不可达有界） | MINOR | 年龄 > 5s 即按时间清理（不论是否被超越）；硬上限 16 项按 `at` 淘汰最旧；超过 5s 的迟到 Pin 可重获 pin（安全自愈）；测试 >16 watchID 断言 ≤16 | §6.3 第 0 步、§12.1 |
| N6-O3（步骤 3 的 RAM 正文字符串是别名还是拷贝未明） | OBS | 明确字符串是不可变值头别名、不复制底层字节 | §6.3 第 3 步 |
| N6-O4（`spoolFieldLen` 名称残留） | OBS | 退役该名，统一引用 `spoolRef` 的四个 `*Len` | §6.3 第 3/5 步 |
| N6-O5（§15.2 行误引 R5-10） | OBS | 改为 O4-3 / N5-9 | §15.2 |
| N6-O7（`trimToCap` 与 `fit()` 两个名字） | OBS | 统一为 `fit()`（签名 `digest.fit(childCap)`），注册表锁外调用 | §6.2、§10、§12.1、§15.2 |
| N6-O8（超长 WatchID 本地/远程行为不同） | OBS | 在 §6.3 第 0 步备注：本地静默降级未固定，远程 hostmanager 先返回 `INVALID_PARAMS`；TUI watchID 远小于 64B | §6.3 第 0 步 |


### 15.7 Round 7（`TSD-review7-kimi.md`、`TSD-review7-minimax.md`）

| 编号（来源） | 严重度 | 处置 | 落地位置 |
|---|---|---|---|
| N7-1（`closeInspector` 重置 `pinSeq` 但保留 `watchID` → 重开首请求 `PinSeq=1 <= releasedAt.seq`，pin 被抑制 5s / N 次请求，R5-8 回归） | MAJOR | 不变量：`pinSeq` 只在 `watchID` 换新时归零；`closeInspector`/退出全屏/关闭预览发 Release 后保留 `watchID` 与 `pinSeq`（仅 `resetSubagentInspector`/`swapToSession` 清零并换新）；§6.3 第 0/1 步抑制分支自身增加 `now.Sub(releasedAt[watchID].at) < releasedWatchGrace` 年龄检查，并清理触发放进每个请求入口；§12.1 加「`closeInspector` → 1s 后对另一目标重开 → `Pinned=true`」及「>5s 迟到 Pin 重新获得 pin」用例 | §8.2（Release 调用点/规则 7/8）、§8.3（WatchID/释放构造）、§8.4、§6.3 第 0/1 步、§8.7、§11.3、§11.5、§12.1 |
| N7-2（Release 无 target id，远程 `INVALID_PARAMS` 失败） | MINOR | `releaseSubAgentPin(sessionGen, targetID, watchID, pinSeq)`（v9 加会话亲和）；wire `id` 取 `inspector.targetID`，`targetID==""` 不发；hostmanager 矩阵加 `release:true` 携带 id 到 runtime 用例 | §8.2（方法/Release 调用点）、§8.3（释放构造）、§12.1 |
| N7-3（共享 `*spoolRef` 可变字段只在读路径提锁，§6.3 第 3 步/fit 可在锁外解引用 → `-race`/陈旧 offset） | MINOR | 不变量：`spoolRef.off/size/refs` 只在 `r.mu` 下读写；任何读正文路径 I/O 前重新取 `r.mu` 快照 `{off,size,key}`+`spoolGen`，不在锁外解引用；并发压缩+增量/全量同步 `-race`/无假 `Omitted` 测试 | §6.2（不变量/读取）、§6.3 第 3 步、§12.1 |
| K7-1 / N7-5（索引批单块例外达 8 MiB 与 `≤2 MiB` 断言矛盾；瞬态实为 ≤56 MiB） | MINOR/OBS | 定义 `indexBatchCap = max(indexBatchBytes, 单块正文) ≤ viewMaxBlockBytes`；测试断言改为 `≤ max(indexBatchBytes, 单块正文)`；瞬态 RAM 统一改为「40 + 渲染块 8 + 索引批别名 8 = ≤56 MiB」，`Get` 工作上界同步 | §8.2（常量）、§8.8、§8.3、§2.1、§12.1、§13.1、§14 |
| K7-2（§13.1/§10 仍写「正文副本」） | MINOR | 改为不可变字符串头别名/块值 | §13.1、§10（msgs.go） |
| K7-3 / N7-4（`indexing` 无重置/重派发；过期键用 view 级 `rev` 会误丢） | MINOR/OBS | `indexReq`/`subagentIndexMsg` 携带每块 `blockRev`，逐块判定过期（仅该块 rev/`indexing` 或目标五元组变化才丢）；丢弃即清 `indexing[seq]` 并由下一次渲染重新派发；`bumpResync`/`commit`/close/reset 清空 `indexing` | §8.2（struct 字段/规则 8/释放点）、§6.5、§8.3、§8.8、§12.1 |
| K7-4（压缩存活谓词未覆盖进行中冻结的记录） | MINOR | 存活 = `refs>0` ∨ digest/retired 仍有 `(seq,rev)==key` 的块 ∨ 进行中冻结写入（写记录即 `refs++` 至入表/放弃）；交错测试 | §6.2（压缩回收）、§12.1 |
| K7-5 / N7-8（`spoolGen`/`compacting`/`liveBytes`/`deadBytes` 无字段清单） | OBS | 补入 §6.4 `SubAgentJobs` 新增字段列表与 §10 `subagent_spool.go` 清单 | §6.4、§10 |
| K7-6（§6.2 观看代价仍写全量同步冻结） | OBS | 改为「多页全量同步冻结（单页不冻结）」 | §6.2 |
| K7-7（§15.4 交叉引用 K6-4 指向 §15.5） | OBS | 改为 §15.6 K6-4 | §15.4 |
| K7-8（`≤2×live` 断言缺一条记录余量说明） | OBS | 加「+ 至多一条待触发压缩前的记录」，或追加后立即评估触发 | §12.1 |
| N7-6（Release 调用点三处说法不一） | OBS | 在 §8.2「Release 调用点」唯一定义（全屏/预览/retire 自动关闭/重置）；§6.4/§8.4/§8.7/§11.3 指向它 | §6.4、§8.2、§8.4、§8.7、§11.3 |
| N7-7（§11.2/§11.3 草图缺 `pinSeq`） | OBS | 补 `pinSeq=++inspector.pinSeq` 与 Release 调用 | §11.2、§11.3 |


### 15.8 Round 8（`TSD-review8-kimi.md`、`TSD-review8-minimax.md`）

| 编号（来源） | 严重度 | 处置 | 落地位置 |
|---|---|---|---|
| K8-0 / N8-1（§12.1 子索引批仍断言 `批 ≤ indexBatchBytes`） | MINOR | 改为 `indexBatchCap = max(indexBatchBytes, 单块正文)`，与 §8.2/§8.8 一致 | §12.1 |
| K8-1（冻结复用已有记录未 `refs++` 保护 → 并发压缩丢记录） | MINOR | 存活谓词补齐：新写或复用都立即 `refs++`，持有到快照入表/放弃；放弃时 `refs--` | §6.2（压缩回收）、§6.3 第 6 步 |
| K8-2 / N8-O1（`SubAgentReleasedWatchGrace` 注释只提 PinSeq==0） | MINOR/OBS | 注释改为 Release 抑制的年龄上界（PinSeq!=0 与旧客户端回退共用） | §6.1（常量） |
| K8-4 / N8-O4（host close/ErrClosed 路径两说；swapToSession 发两次 Release） | MINOR/OBS | `ErrClosed`/host close 统一 `resetSubagentInspector()`；`swapToSession` 只发一次 Release（`reset` 不另发）；预览 Esc 到存活目标不释放 | §8.2 规则 7/8、§8.3 错误表、§8.4、§8.7、§6.4、§11.5 |
| N8-2（Release 异步 Cmd 可能发到新会话） | MINOR | `releaseSubAgentPin(sessionGen, targetID, watchID, pinSeq)` 闭包捕获当前 host/session 引用，`sessionGen` 不匹配不发；会话已关闭则丢弃 | §8.2（方法/Release 调用点）、§8.3 |
| MiniMax N8-O3（N7-3 不变量应规定 `r.mu` 取得时机；每实例 spool 状态归属两说） | OBS | §6.2 锁序补充「`r.mu` 快照在释放 `d.mu` 之后、I/O 之前取得；任何路径不得在持有 `d.mu` 时取 `r.mu`（含 `fit()` 写盘）」；每实例 `spoolGen/compacting/liveBytes/deadBytes` 归属该实例的 `transcriptSpool`（§6.4/§10） | §6.2（锁序）、§6.4（字段） |
| Kimi OBS-3（fire-and-forget Release 乱序超过更新 Pin） | OBS | 新增 `pinSeqSeen[watchID]`；`q.PinSeq < pinSeqSeen` 的 Release 忽略（不释放/不写 `releasedAt`） | §6.4（字段）、§6.3 第 0 步 |
| Kimi OBS-4（`retainedIndexAliasBytes` 无探针） | OBS | `storeProbe.indexAliasBytes` 测试探针 | §8.2、§12.1 |
| N8-O5（§11.1 fetch 缺 pinSeq；§8.8 释放 pin 无指针；§6.4 措辞松） | OBS | §11.1 补 `pinSeq`；§8.8 指向 Release 调用点；§6.4 明确仅退出至无预览/关闭/retire/重置才释放（Esc 回存活预览不释放） | §11.1、§8.8、§6.4 |
| N8-O6（`spoolRef.refs` 注释过时） | OBS | 注释改为含进行中冻结（写/复用即 refs++） | §6.2（spoolRef） |
| OBS-1（§15.x 历史行与笔误） | OBS | 历史处置行保留其当时规则并指向后续轮次；§15.7 `releasedMark.at` 笔误修正 | §15.5/§15.6/§15.7 |

### 15.9 Round 9（`TSD-review9-kimi.md`、`TSD-review9-minimax.md`）

| 编号（来源） | 严重度 | 处置 | 落地位置 |
|---|---|---|---|
| K9-1 / N9-2（`resetSubagentInspector` 是否发 Release 四处矛盾；`ErrClosed` 不发或 `swapToSession` 发两次） | MINOR | 职责分开写死：`closeInspector` 发一次；`resetSubagentInspector` **永不发**（`swapToSession` 在调用前发一次，host close/`ErrClosed` 不发）；§8.3/§8.4/§12.1 同步；§12.1 每流程 ≤ 1 次 Release 断言 | §8.2 规则 7/8、§8.3、§8.4、§12.1 |
| K9-2 / N9-1（`releaseSubAgentPin(sessionGen,…)` 在真实接缝上无法寻址旧会话） | MINOR | `SubAgentTranscriptHost.SubAgentTranscript(ctx, sessionID, id, q)` 显式带 sessionID；manager 传 `p.SessionID`；hostremote 用显式 sid（空则回退 `sessionIDValue()`）；TUI `newSession`/`resumeSession` 在 host 调用前捕获 `oldSID` 传入 `swapToSession(oldSID, res)`；`releaseSubAgentPin(sid,…)` 显式 sid；`transcriptRequest.sessionID`；§12.1 远程 `/new` 旧会话 Release 断言 | §7.1、§7.4、§7.5、§8.2、§8.3、§8.4、§8.7、§10、§11.3、§11.5、§12.1 |
| K9-3 / N9-3（`pinSeqSeen` 无时间戳、清理规则不可执行且可能淘汰活跃 watchID；无测试） | MINOR/OBS | `pinSeqSeen map[string]pinSeen{seq, at}`；prune 只移除非 pinned 且年龄 > 5s；16 项硬上限只淘汰最旧非 pinned、永不淘汰持 pin/本次请求 watchID；Release 乱序判定移到段首；§12.1 乱序与 bounded 断言 | §6.3 第 0 步、§6.4、§12.1 |
| K9-4 / N9-4（RAM 断言用未声明 `retainedIndexAliasBytes`） | OBS | 断言改用已声明探针 `sum(store.probe.indexAliasBytes)`，注明由在途索引命令持有、消费后清零 | §12.1 |
| K9-5（§15.8 OBS-1 称历史行已指向后续轮次但未加） | OBS | 为 §15.5 R5-5/N5-7、R5-15 与 §15.6 K6-8、K6-12 追加「（已被 §15.7/§15.8 取代）」指针 | §15.5、§15.6 |
| K9-6（§15.8 两个 N8-O4 行、缺 MiniMax N8-O3 行） | OBS | Kimi OBS-3/OBS-4 行改回其正确来源标签；补 MiniMax N8-O3 行 | §15.8 |
| K9-7（`spoolRef` struct 头注释仍只写「快照数」） | OBS | 头注释改为「分页快照数与进行中的冻结」 | §6.2（spoolRef） |
| K9-8（冻结/压缩交错测试未覆盖复用路径） | OBS | 测试拆成 (a) 新写路径 (b) 复用路径（`spoolIndex` 命中、`refs==0`）两条 | §12.1 |
| N9-5（单页未入表分支未说明谁丢弃 `refs++`） | OBS | 该分支明确对每个已取得 `spoolRef` 执行 `refs--`（视作放弃） | §6.3 第 6 步 |
| N9-6（两处 `refs` 描述仍只写「快照数」） | OBS | §6.2 struct 头与 §6.3 第 6 步回收段补齐「与进行中的冻结」 | §6.2、§6.3 |

### 15.10 Round 10（`TSD-review10-kimi.md`、`TSD-review10-minimax.md`）

| 编号（来源） | 严重度 | 处置 | 落地位置 |
|---|---|---|---|
| K10-1 / N10-1（`pinSeqSeen` 只约束 Release；过期 `Pin=true` 低序号可把 pin 移回旧目标并删除新目标快照） | MAJOR/MINOR | 总序规则扩展到所有非 Release 请求：`q.PinSeq != 0 && q.PinSeq < pinSeqSeen[watchID].seq` → 不获取/不续期/不移动 pin、不删任何快照、不回退 `pinSeqSeen`，以 `Pinned=false` 继续读取；相等序号为幂等重试（同目标仅刷新 `expiresAt`）；`PinSeq==0` 旧客户端单独回退；§6.3 第 1/2 步先过总序闸门 | §6.3（第 0/1/2 步）、§6.4、§12.1 |
| K10-2（持久 spool 目录无跨进程归属与孤儿回收，崩溃/关闭超时会永久遗留 `jobs-*`） | MAJOR | 每目录 `owner.lock` 独占非阻塞 OS 锁（flock / LockFileEx，进程死亡释放）+ 诊断用 owner 记录；`reapOrphanSpoolDirs`：只回收「可取得独占锁且 `ModTime` 早于 10m」的目录（先 rename 为 `jobs-X.reap-<rand>` 再 `RemoveAll`）；活锁/年轻/缺锁文件跳过，不可加锁或权限失败保守跳过并 `diag.Diagf`；`$PIGO_HOME/subagent-spool` 根永不删除；`Shutdown` 释放锁再删目录（超时不阻塞）；新增 `SubAgentSpoolReapGrace=10m`、`spool_lock_posix.go`/`spool_lock_windows.go` **（已被 §15.11 K11-1/K11-2 取代：锁移到目录外兄弟文件 `jobs-<id>.lock`，持锁覆盖 rename→RemoveAll）** | §6.1、§6.2、§6.4（Shutdown）、§10、§12.1、§13.1、§14 |
| K10-3 / N10-2（`swapToSession` 内构造的 Release `tea.Cmd` 未返回/未执行，真实 `/new`、`/resume` 与 retire 路径零发送） | MINOR | 投递契约写死：`swapToSession(oldSID, res) (Model, tea.Cmd)`、`closeInspector(reason) tea.Cmd`、`onSubagentRetired(...) tea.Cmd`、`applyToolEnd(...) tea.Cmd`、`retireUnregisteredRows() tea.Cmd`、`refreshLiveChildren() (bool, tea.Cmd)`；调用方 `tea.Batch` 并入返回值（nil 安全）；§10 增 `resync.go` 行；负面控制测试只构造不执行 = 0 发送 | §8.2（类型/规则 7/8）、§8.4、§8.7、§10、§11.3、§11.5、§12.1 |
| K10-4（fire-and-forget Release 无 ctx/超时，hostremote lease 重试可能无限等待） | MINOR | `releaseTimeout = 5 * time.Second` 包级常量；`releaseSubAgentPin` 闭包内 `context.WithTimeout(..., releaseTimeout)` + `defer cancel()`，覆盖整个命令（含 lease 重试两次尝试，复用同一 sid 与 ctx）；超时/错误一律丢弃 | §8.2（常量/方法）、§10、§12.1、§13.1 |
| K10-5（JSON 转义表把 `\n`/`\r`/`\t` 写成 1 字节，与 `+1` 与 `json.Marshal` 自相矛盾） | MINOR | 规则改为明确字节：`\n`/`\r`/`\t` 编码后为反斜杠+字母 2 字节（额外 +1），`\u00XX`/`<`/`>`/`&`/U+2028/U+2029 为 6 字节（额外 +5）；补控制字符边界测试（原始记账填满但真实编码超 N 字节的候选被拒） | §6.3 第 7 步、§12.1 |
| K10-6 / N10-OBS-6（§12.1 未要求 spool 测试用隔离 `PIGO_HOME`） | MINOR/OBS | §12.1 顶部新增通用 hermetic 规则：构造前 `t.Setenv("PIGO_HOME", t.TempDir())` 或注入 `spoolRoot`；并行用例独立 temp；TUI 统一 harness；哨兵树测试断言不触碰真实 `~/.pigo` | §12.1 |
| K10-OBS-1（§11.1 图仍写 `sid=sessionIDValue()`） | OBS | 改为 `sid := req.sessionID; if sid == "" { sid = sessionIDValue() }` | §11.1 |
| N10-OBS-1（§6.4 小结仍说「会话重置才释放」） | OBS | 改为 `closeInspector` 一次、`swapToSession` 重置前一次、`resetSubagentInspector`/host close/`ErrClosed` 不释放 | §6.4 |
| N10-OBS-2（Release 发送点三处措辞不同；§8.4/§8.7/§11.3 行内调用易被实现成第二个调用点） | OBS | 明确 §8.4/§8.7/§11.3 的 `releaseSubAgentPin(...)` 是 `closeInspector`/`swapToSession` 调用的描述，不是独立调用点 | §8.2、§8.4、§8.7、§11.3 |
| N10-OBS-3（header v9 条目仍用 MiniMax 的 N8-O3/OBS-4 标签） | OBS | 改为 **Kimi OBS-3** / **Kimi OBS-4** 并保留其原文 | 头部 changelog |
| N10-OBS-4（§6.4 字段列表把每实例 spool 状态仍列在 jobs 上；`spoolIndex` 不是实例查找表） | OBS | 改为 `spools map[uint64]*transcriptSpool` 唯一归属；`spoolIndex` 仅记录级去重 | §6.2、§6.4、§10 |
| N10-OBS-5（`quota` 的 2×、「≤ quota」、「≤2×存活字节」三种定量未区分瞬时/静息） | OBS | 明确：压缩重写期间瞬时峰值 ≤ 2×quota；静息物理磁盘 ≤ quota（+ 至多一条正在写入的记录） | §6.2 |
| N10-OBS-7（`metaBlock` 逃逸长度每次从 RAM 重算，`Unchanged` 也 O(驻留)） | OBS | digest 按块缓存 `escLen{rev; 四 len}`，仅块 rev/内容变化时重算；`Unchanged` 与未变块不重扫 | §6.3 第 3 步 |

### 15.11 Round 11（`TSD-review11-kimi.md`；MiniMax Round 11 派发两次未产出，Round 12 重跑）

| 编号（来源） | 严重度 | 处置 | 落地位置 |
|---|---|---|---|
| K11-1（Windows 上 reaper 持 `os.OpenFile` 锁句柄时无法重命名 `jobs-*` 目录，Go 无 `FILE_SHARE_DELETE`） | MAJOR | 锁移到被重命名目录之外：注册表先建并锁兄弟文件 `jobs-<id>.lock`，再建 `jobs-<id>/`；锁句柄在注册表级 `spoolDirLock`；reaper 持外部锁完成 `Rename(jobs-X → jobs-X.reap-<rand>)` 与 `RemoveAll`；**锁句柄打开期间绝不重命名/删除锁文件**；`.reap-*` 遗留由同一锁回收；孤儿锁文件单独清理；不可加锁/缺失锁/年轻目录保守跳过 + `diag.Diagf` | §6.1（注释）、§6.2、§6.4（字段/Shutdown）、§10、§12.1、§13.1、§14 |
| K11-2（reaper 在 rename 后先解锁再 `RemoveAll`，排除不覆盖删除；第二个 reaper 可再次重命名 `.reap-*`） | MINOR | 互斥覆盖到删除完成：持锁 → 校验年龄 → Rename → RemoveAll → 才解锁关句柄；锁竞争失败者直接跳过；`.reap-*` 仅由同一锁文件回收；删除失败保持持锁语义、下轮重试；注入 gate 测试排除覆盖删除全程 | §6.2、§12.1 |
| K11-3（相等 PinSeq 跨目标落入原子移动；游标闸门只在 `q.Pin` 时生效，与第 0 步矛盾） | MINOR | §6.3 第 0 步统一判定表（旧客户端 / stale / 重复-幂等 / 新请求）给出 `mayMovePin`/`mayDeleteSnapshots`/`mayAcquirePin` 与 `pinSeqSeen`/`Pinned` 规则；**对所有 `WatchID != ""` 的请求无条件生效（不依赖 `q.Pin`）**；第 1、2 步先查表；相等序号跨目标不移动不删快照、响应 `Pinned=false`；补逐行测试 | §6.3（第 0/1/2 步）、§12.1 |
| K11-OBS-1（锁句柄列在 per-instance `transcriptSpool` 内，与注册表级目录锁矛盾） | OBS | 新增注册表级 `spoolDirLock`（句柄/路径/owner 记录）；`transcriptSpool` 只保留 `<instance>.jsonl` 状态 | §6.2、§6.4、§10 |
| K11-OBS-2（§10 文件树含字面 `\n`） | OBS | 拆为两行实际树条目 | §10 |
| K11-OBS-3（§13.1 `ModTime > 10m` 与「至多最近一个崩溃进程」措辞；§8.2 规则 7 的 `m == nil && rel == nil`） | OBS | 改为「age > 10m」「每个崩溃/关闭超时进程至多一个未回收目录」；改为 `rel == nil && rcmd == nil` | §13.1、§8.2 规则 7 |

### 15.12 Round 12（`TSD-review12-kimi.md`；MiniMax Round 12 未产出报告）

| 编号（来源） | 严重度 | 处置 | 落地位置 |
|---|---|---|---|
| K12-1（`Shutdown` 在 `RemoveAll(spoolDir)` 失败时仍解锁并删除 `jobs-<id>.lock`，残留目录因缺锁文件被所有后续 reaper 永久跳过，破坏保留上界） | MAJOR | 锁文件删除以目录确实已删除为前提：`Shutdown` 在 `RemoveAll` 失败时保留锁文件（解锁关句柄后不删）、`diag.Diagf` 一次，残留目录由下一创建 spool 的进程按 reaper ①–④（年龄 > grace、持锁 rename→RemoveAll）回收；仅在目录已删后才 `os.Remove(lock)`（该步失败走⑤孤儿锁文件规则）；补失败注入 + 跨注册表回收 + 连续失败不累积测试 | §6.2、§6.4、§12.1、§13.1、§14 |
