# P3 测试方案：搬迁

> 权威来源：`tasks/spec-tui-host-split.md` §8 P3、§9 的 G 矩阵与 G01–G15、G23 明细。
> 配套开发方案：[P3-dev.md](P3-dev.md)。

## 1. 测试目标

1. host 侧行为等价搬迁：事件流（G01）、JSONL（G03）、usage/telemetry（G04）、队列与门禁（G05）、
   关停（G07）、保存失败（G08）、持久化原子性（G09）、深拷贝（G11）、跨会话后台（G13）、
   resume 上下文起点（G14 host）、自动 reload 的 P3 段（G15）、接线（G23）、resume 切换 UI（G14 UI）。
2. 渲染不回归（G02，tui）。
3. `waitAsk` 重新武装（G06 P3 段 → `TestAskRearm`）。
4. UI 不再读 `m.session`（AST 门禁 `TestNoSessionFieldAccess`）与 `live`（`TestNoLiveFieldAccess`）。
5. P3 可见命令仍是全量（`TestVisibleCommands_P3Identity`）。
6. G20 的 5 份 golden 在本阶段从旧实现抓取并提交（断言在 P4）。

## 2. 测试清单（按 G 项）

| G | 测试函数名（强制） | 位置 | 断言要点 |
|---|---|---|---|
| G01 | `TestG01_*`（`-run '^TestG01_'` 匹配）| `internal/agenthost` | 完整序列 + payload；**逐帧**比 `TextDelta` 边界；`ThinkingDelta` 累计；`ToolStart.RawArgs`（截断后）；`ToolEnd`；`SubAgentProgress.Blocks`；`Done.SaveWarning`；**`ResponseMeta` 跨 run 不复用**（前置：夹具必须装配 compaction policy command 使 `PolicyCommand != ""`，否则两个都是 nil、"不同"必假）——连续两 run 的 `cfg.ResponseMeta` 指针不同（`runtime.RunConfig` 只有 `ResponseMeta`；`Meta` 是 `provider.StreamConfig` 的字段，别写错），且第一个被 Reset 后第二个仍干净 |
| G02 | `TestG02_*` | `internal/cli/tui` | 固定 width/theme/color；**三帧**：`OpPrompt`、`OpAutoCompact`、`OpAttemptsBetween`（断言 spinner 停、显示 `compactingStatusLine`、输入可打）；tool card、compaction card、rebuild card 正文、reload 逐行摘要、thinking、sub-agent blocks、`/help` 的 `(source: ...)` 行、`/resume` 列表一行（时间 · 项目 · 模型 · 首条 prompt）。**`Operation` 三帧**：fake Host 的 `Snapshot()` 依次返回 `OpPrompt`/`OpAutoCompact`/`OpAttemptsBetween`，第一帧写死 `Busy=true` 等（按 spec G02 原文逐条）|
| G03 | `TestG03_*` | `internal/agenthost` | 解析每行 JSONL；**先生成旧→新 id 映射，再同时重写 id 与 parentId**，比较边集合；entry 顺序、role/content/stopReason/usage、`CoveredMessages`；第二次 compact 挂载点（`session/resume.go:117-140`）|
| G04 | `TestG04_*` | `internal/agenthost` | `UsageInfo`（`Known`/`Measured` 真值表）+ `LastCompaction` + `TelemetryEvent` + **fold 累计**：同一会话两个 run 累加；`/new` `/resume` 后新 holder 归零重新累加 |
| G05 | `TestG05_*` | `internal/agenthost` | 移植 `promptqueue_test.go:104-126,199-253`；auto/manual compact 全分支；门禁期间入队；成功接续；`Done` 后 pop + `QueueUpdate`。**交错时序按线性化顺序断言两种合法序列**：现有夹具（`queueScriptProvider` + gated tool）只能稳定覆盖 "Submit 先"，证明不了 release 先——用 `Spec.QueueBarrier` 在"Submit 已入队 / pop 尚未发生"两个相位插同步点，分别固定：① Submit 先 → `[A]`→`[]`；② release 先（`BeforeEnqueue` 阻塞到 pop 完成）→ 队列保持 `[]`、`Submit` 走 idle 分支返回 `SubmitStarted`、恰好一次 `RunStarted`、**`Rev` 不变**（不经过入队/出队）。另含：**barrier 不得在锁内调用**（会死锁）；**报告结束接续**——idle 期一个报告在飞时 `Submit` → `SubmitQueued`，报告返回后队首被 pop 并发 `RunStarted`（`maybeResumeLocked`）；**`Cancel` 保留队列**（§11.4）——prompt 期 `Cancel` 后队列长度与 `Rev` 不变，随后 `Submit` 能接续（`Done` 后 pop + `RunStarted`）|
| G06-P3 | `TestAskRearm`（强制名，**不以 `TestAskPanel` 开头**）| `internal/cli/tui` | `NewModel(ui, h, history, askCh)` + `Init` 后 `waitAsk` 每条 ask 处理后重新武装；连续两条 ask 都能收到（依赖 P3 的长期 `askCh`）|
| G07 | `TestG07_*` | `internal/agenthost` | 七组：① 满通道 + 多生产者 + "已 `Add` 但卡在 `select` 前"的 sender（test-only barrier）（确认 `drop` 关闭后它退出、`close(events)` 不 panic）；② 并发/重复 `Close` 同一 error；③ gated reload 三态——释放前 `Close` 不完成、短 ctx 返回 `ErrCloseTimeout` 而 finalizer 仍在等、调用方 ctx 到期后释放 reload、finalizer 最终完成 `closeDone`；④ `reporting` 归零——用 `ReportBarrier("start")` 卡住一个 `/status` 报告，`Close` 之前（`reporting>0`、报告在飞）断言 idle 列的写方法返回 `ErrBusy`（两类除外：`Submit` → `SubmitQueued`；只读 `Invoke` 照常），再启动 `Close` 断言期间同一批写方法改为 `ErrClosed`；⑤ `phaseAutoCompact` 相位——自动压缩进行中 `Close`，断言同一个 `run.cancel` 被调用（provider/compact ctx 为 `Canceled`）、finalizer 完成、无第二个 run；⑥ `Close` 之后 `ResumeHint() == ResumeHintBeforeClose()`（夹具 `newStoreFixture(t)` 每例 `t.TempDir()` + `t.Setenv("PIGO_HOME", …)`，禁包级共享与 `t.Parallel`；Close 后改写/移走会话文件再读，仍等于冻结值、不 panic）；⑦ 关停后快照冻结——用 `ShellFinishBarrier` 把 `/sh` 收尾卡在 `close(done)` 之前，`Close` 返回后断言 `Snapshot`/`Commands` 与 `Close` 前深等、`Operation` 不回退、不 panic；再补 grace 到期组：`ShellFinishBarrier` 拖过 `ShellGrace`、`JobShutdownBarrier("before")` 配一个**忽略 ctx**的 gated job（`inspectionProvider` 会被 cancel 退出，不能用）卡住 `ShutdownAndWait` 直到 `JobGrace` 到期——断言 `Close` 返回 `errors.Is(ErrCloseTimeout)`、不 panic/不挂死，随后释放夹具；`JobGrace`/`ShellGrace` 经 `Spec.Graces{Job, Shell}` 注入，不真实等待 |
| G08 | `TestG08_*` | `internal/agenthost` | 注入 persist 失败：`/new`/`/resume` 切换 + `PreviousSaveErr`；装配失败不切换；双失败只报装配失败；**run-end 失败 → `Done.SaveWarning` 非 nil 且 `Err` 为 nil**；UI 的 `Session save failed:` 文案在 G02（G08 不跑 UI）；**`ResumeHint`**（**用真实 `*session.Store` + 临时 `PIGO_HOME`**，fake 只用于失败注入例）：当前会话 persist 成功后非空、`persist` 失败分支不变；`/new` `/resume` 保存旧会话时**不**冻结旧 id；**无变化**（`curLeaf`/`persisted` 都没动）**不**冻结；**压缩分支** `persisted` 变小仍冻结 |
| G09 | `TestG09_*` | `internal/agenthost` | **前置**：host 必须内联三步，不能调 `cli.PersistCompactedContext`。三条路径**不是并列可叠加**：① 普通 tail 走 `AppendBranch`；② 可附加 checkpoint 走 `AppendCompactedContext`；③ 只有 `AppendCompactedContext` 返回 `(appended=false, err=nil)` 才 fallback 到 `Save` + `LoadEntries` 重算游标。按前置条件分别构造三组：尾追加失败 / 可附加 checkpoint 失败 / 无 checkpoint 触发 fallback |
| G11 | `TestG11_*` | `internal/agenthost` | 变异快照/事件不影响 host；`ToolEnd.Details` 的内置 map/slice 递归复制（排除 `DetailsShared`）|
| G13 | `TestG13_*` | `internal/agenthost` | **锁现状**（`/new` `/resume` 后旧 job 完成报告可被新会话消费；已登记缺陷，issue 修复时同步反转断言）。夹具：`gatedChild`（复用 `internal/cli/tui/subagent_jobs_test.go:48-80` 的 gated job 写法）——先 `Start` 等 `SubAgentsSnapshot()` 出现该 live 行，再 `/new`/`/resume`，释放 gate，**并在新会话里显式 `Submit` 一次**让 follow-up 被消费。断言：新会话那一轮拿到旧 job 的完成报告（现状）、live 行切换期间不丢、最终退休（`len(items)` 归零）。**必须有 gate** |
| G14-host | `TestG14_ReplayStart`（强制名）| `internal/agenthost` | replay 用完整 `History`；下一次请求只含 `MessagesSinceLastCompaction`；JSONL 只追加、父节点是原 active tip |
| G14-UI | `TestG14_SwapSession`（强制名）| `internal/cli/tui` | **启动 resume**（`Spec.ResumeID` 非空）后首屏 transcript 已 replay、输入历史已播种；`/new` 后 transcript 清空、输入历史清空；`/resume` 后 transcript 按 `View.History` 重放（含 tool card）、输入历史被播种；`PreviousSaveErr != nil` 时显示 `Session save failed:` 且会话已切换 |
| G15-P3 | `TestG15_P3_AutoReload`（强制名）| `internal/agenthost` | 成功 → 新装配 + 继续 pending；失败 → notice + 旧配置 + 仍继续 pending；`maintAutoReload` 期间 `Cancel` 返回 false 且 pending 不变、无 `RunStarted`；期间再次 `Submit` 合并（不排第二条）。**不依赖 P4**（不测覆盖 pending）|
| G23 | `TestG23_Wiring`（强制名）| `internal/agenthost` | ① `SessionStart` 分发 + 一次性 reminders 进首轮；② `UserPromptSubmit` 阻断 → `Notice` + `Done{Err}` 且不写会话；③ `InstallSeams` 每 run 只装一次（一次工具调用只派发一次 hook）；④ `/new` 后 `TodoReminders` 重建；⑤ `SessionEnd`/`PreCompact`/插件观察链（每个 `AgentEvent` 先观察再翻译，手动 compact 也调）（`AttachImageCapability` 由 G16 覆盖，不在本条）|
| 删除项 | `TestWaitForEvent`（已删） | `internal/cli/tui/bridge_test.go` | 翻译覆盖搬到 `internal/agenthost`（测 `agenthost.Event`）；UI 侧另测 `waitHostEvent` |
| 基线 | `TestVisibleCommands_P3Identity`（强制名）| `internal/cli/tui` | `visibleCommands(h.Commands())` 返回全量且顺序不变 |
| 门禁 | `TestNoSessionFieldAccess`（强制名）| `internal/cli/tui` | `go/types` 扫 `internal/cli/tui/*.go`（排除 `_test.go`）；**只拒绝字段选择**：`info.Selections[sel] != nil && info.Selections[sel].Kind() == types.FieldVal && sel.Sel.Name == "session"`；**不能**用 `sel.Sel.Name == "session"` 的朴素判据（会误伤包级限定符）。断言扫描文件数 > 0；P3 后应零命中 |
| 门禁 | `TestNoLiveFieldAccess`（强制名）| `internal/cli/tui` | 同款 AST 门禁，字段名 `live`；3a0 建立（P4 复核）|

**不在本阶段**：G10（P4/P5）、G12（P5）、G16/G17/G18/G19/G20 的断言（P4/P5）、G21/G22（P7）。

## 3. G 矩阵映射（P3 负责项）

| G | 阶段 | 本阶段负责 |
|---|---|---|
| G01 | P3/agenthost | 全部 |
| G02 | P3/tui | 全部（渲染 golden）|
| G03 | P3/agenthost | 全部 |
| G04 | P3/agenthost | 全部（含接线扩展）|
| G05 | P3/agenthost | 全部 |
| G06 | P2+P3/tui | P2 段已做；本阶段加 `TestAskRearm` |
| G07 | P3/agenthost | 全部 |
| G08 | P3/agenthost | 全部 |
| G09 | P3/agenthost | 全部 |
| G11 | P3/agenthost | 全部 |
| G13 | P3/agenthost | 全部 |
| G14 | P3/agenthost + tui | host 半 `TestG14_ReplayStart` + `TestG14_SwapSession` |
| G15 | P3+P4/agenthost | `TestG15_P3_AutoReload`（P4 做 `TestG15_P4_OverridePending`）|
| G20 | P3 抓 golden / P4 断言 | 本阶段抓取 5 份 golden 并提交（`internal/agenthost/testdata/g20/`），断言在 P4 |
| G23 | P3/agenthost | 全部（`TestG23_Wiring`）|

## 4. 夹具 / 测试钩子

- **主夹具**：`internal/runtime/faux_provider_test.go` 模式（脚本化 `AssistantMessageEvent` 回合）——
  `agenthost` 内建同款 faux provider，通过 `Provider` 接口注入。优先脚本化回合，不要 mock loop 内部。
- **test-only 字段（`Spec`，§8 P1）**：`QueueBarrier`（G05 两种相位）、`EmitBarrier`、
  `ShellFinishBarrier`、`ReportBarrier`（G07④）、`ReloadBarrier`（G07③）、`JobShutdownBarrier`（G07⑦）。
  生产路径必须忽略它们。
- **G07⑦**：需要"忽略 ctx 的 gated job"（`inspectionProvider` 会被 cancel 退出）。
- **G08**：真实 `*session.Store` + 临时 `PIGO_HOME`；失败注入用 fake `SessionStore`。
- **G13**：复用 `internal/cli/tui/subagent_jobs_test.go:48-80` 的 gated job 写法（`gatedChild`）。
- **G02**：固定 width/theme/color；fake `Host` 的 `Snapshot()` 依次返回三帧。
- **G20**：`internal/agenthost/testdata/g20/{status,session,memory,perf,perf-reset}.golden`，
  从旧路径（`cli/status`、`tui/host.go:61-92 renderSession`、`cli/memstatus.RunMemory`、`cli/perfcmd`）
  抓取并人工审核。
- 所有读 `~/.pigo` 的测试 `t.Setenv("PIGO_HOME", t.TempDir())`。

## 5. 存在性守卫（spec 原文）

```bash
for id in 01 03 04 05 07 08 09 11 13 14 15_P3 23; do
  go test ./internal/agenthost/ -list "^TestG${id}_" | grep -q "^TestG${id}_" \
    || { echo "missing G${id}"; exit 1; }
done
go test ./internal/cli/tui/ -list '^TestG14_SwapSession$' | grep -qx '^TestG14_SwapSession$' \
  || { echo "missing TestG14_SwapSession"; exit 1; }
go test ./internal/cli/tui/ -list '^TestG02_' | grep -q '^TestG02_' || { echo "missing G02"; exit 1; }
go test ./internal/cli/tui/ -list '^TestAskRearm$' | grep -qx '^TestAskRearm$' \
  || { echo "missing TestAskRearm"; exit 1; }
go test ./internal/cli/tui/ -list '^TestNoSessionFieldAccess$' | grep -qx '^TestNoSessionFieldAccess$' \
  || { echo "missing TestNoSessionFieldAccess"; exit 1; }
go test ./internal/cli/tui/ -list '^TestVisibleCommands_P3Identity$' | grep -qx '^TestVisibleCommands_P3Identity$' \
  || { echo "missing TestVisibleCommands_P3Identity"; exit 1; }
! grep -rnE 'm\.session\b' internal/cli/tui/*.go || { echo "m.session still referenced"; exit 1; }
for f in status session memory perf perf-reset; do
  test -s internal/agenthost/testdata/g20/$f.golden || { echo "missing g20/$f.golden"; exit 1; }
done
```

## 6. 验收命令（spec §8 P3）

```bash
go build ./... && go vet ./... && go test -race ./...
# host 侧 golden（G02 是渲染 golden，不在本循环里）
go test -race ./internal/agenthost/ -run '^TestG(01|03|04|05|07|08|09|11|13|14|15_P3|23)_'
go test -race ./internal/cli/tui/ -run '^TestG14_SwapSession$'
go test ./internal/cli/tui/ -list '^TestG14_SwapSession$' | grep -qx '^TestG14_SwapSession$' \
  || { echo "missing TestG14_SwapSession"; exit 1; }
for id in 01 03 04 05 07 08 09 11 13 14 15_P3 23; do
  go test ./internal/agenthost/ -list "^TestG${id}_" | grep -q "^TestG${id}_" \
    || { echo "missing G${id}"; exit 1; }
done
# 渲染 golden：独立命令 + 独立存在性守卫（第 4 步之后 tui 测试包才可编译）
go test -race ./internal/cli/tui/ -run '^TestG02_'
go test ./internal/cli/tui/ -list '^TestG02_' | grep -q '^TestG02_' || { echo "missing G02"; exit 1; }
go test -race ./internal/cli/tui/ -run '^TestAskRearm$'        # G06 的 P3 段
go test ./internal/cli/tui/ -list '^TestAskRearm$' | grep -qx '^TestAskRearm$' \
  || { echo "missing TestAskRearm"; exit 1; }
# P3 可见命令基线（"仍全量"不变式）：可被整条删除而全绿，必须单独守卫
go test -race ./internal/cli/tui/ -run '^TestVisibleCommands_P3Identity$'
go test -race ./internal/cli/tui/ -run '^TestNoSessionFieldAccess$'
go test ./internal/cli/tui/ -list '^TestNoSessionFieldAccess$' | grep -qx '^TestNoSessionFieldAccess$' \
  || { echo "missing TestNoSessionFieldAccess"; exit 1; }
! grep -rnE 'm\.session\b' internal/cli/tui/*.go || { echo "m.session still referenced"; exit 1; }
for f in status session memory perf perf-reset; do
  test -s internal/agenthost/testdata/g20/$f.golden || { echo "missing g20/$f.golden"; exit 1; }
done
go test ./internal/cli/tui/ -list '^TestVisibleCommands_P3Identity$' | grep -qx '^TestVisibleCommands_P3Identity$' \
  || { echo "missing TestVisibleCommands_P3Identity"; exit 1; }
```

加跑（3a0 建立的门禁与编译守卫，P3 验收块未单列但必须存在）：

```bash
go test -race ./internal/cli/tui/ -run '^TestNoLiveFieldAccess$'
go test ./internal/cli/tui/ -list '^TestNoLiveFieldAccess$' | grep -qx '^TestNoLiveFieldAccess$' \
  || { echo "missing TestNoLiveFieldAccess"; exit 1; }
# 测试包编译守卫：只编译、不跑测试（A/B 清单迁移后必须过）
go test -run '^$' ./internal/cli/tui/
# TestWaitForEvent 已按计划删除（翻译覆盖已搬到 agenthost）
! go test ./internal/cli/tui/ -list '^TestWaitForEvent$' | grep -qx '^TestWaitForEvent$' \
  || { echo "TestWaitForEvent should be deleted"; exit 1; }
```

**手工冒烟 7 条**见 [P3-dev.md](P3-dev.md) §12。

## 7. 回归保护

- `go test -race ./...` 全绿（仓库现有全套）。
- `TestAskPanel*` 15 条、`TestAskViaChannelRoundTrip`、`TestAskViaPrompterTool` 仍全绿（不再变）。
- `TestVisibleCommands_P3Identity`：P3 的可见命令仍全量（`/help` 列表与顺序不变）。
- G20 golden 一旦提交，P4 之前谁都不许再改（除人工评审后的修正）。

## 8. 本阶段不测什么

- 配置生效代际（G16）、投影摘要（G17）、互斥矩阵（G10）、picker（G18）、报告正文（G20）→ P4。
- 命令面收窄/恒等版替换、`SkillParam` 渲染（G19）、REPL 回归（G12）→ P5。
- 工具交互面（G21/G22）→ P7。

## 9. 假绿 / 假红陷阱

- **假绿（G01 `ResponseMeta`）**：夹具没装配 compaction policy command → `PolicyCommand == ""`，
  两个 `ResponseMeta` 都是 nil，"不同"必假。必须让 `PolicyCommand != ""`。
- **假绿（G05 交错时序）**：只用现有夹具（`queueScriptProvider` + gated tool）只能覆盖"Submit 先"；
  "release 先"必须靠 `QueueBarrier` 的 `BeforeEnqueue` 相位。两种合法序列都要固定。
- **假绿（G09）**：host 调了 `cli.PersistCompactedContext` → 失败注入失效（具体类型传不进窄接口），
  三条路径测试会"全过"却没测到 host 自己的实现。
- **假红（G09 三路径）**：三条路径不是并列可叠加分支，按前置条件分别构造三组，不要叠加。
- **假红（G19 的 `Enabled`）**：不要把 `Enabled` 写成 `!Found`（P4，提前提醒）。
- **假绿（`TestVisibleCommands_P3Identity`）**：可被整条删除而全绿——必须单独的 `-list` 守卫。
- **假绿（G07 ④）**：`ReportBarrier` 卡住 `/status` 后，必须真的断言"报告在飞时 idle 列写方法返回
  `ErrBusy`"，不能只测 `Close` 返回。
- **假绿（G13）**：不显式在新会话 `Submit` 一次 → 完成报告只经 `GetFollowUpMessages` 拉取，不会被消费，
  断言"新会话拿到旧 job 报告"就成假绿。
- **假绿（G05）**：只断言队列最终为空、不断言 `Rev` 不变与 `Cancel` 后队列保留 → 丢更新/丢项的回归
  测不出来；报告在飞时的 `SubmitQueued` 接续也必须单独一格。
- **假绿（G23）**：只跑 grep 守卫（符号存在）不做行为断言 → 接线丢了编译仍过；`TestG23_Wiring` 必须真的触发
  `SessionStart`/`UserPromptSubmit` 阻断/`InstallSeams` 派发计数/Todo rebuild/观察链。
- **假绿（`TestG02_`）**：`-run '^TestG02_'` 在 tui 测试包能编译之前会零匹配；必须独立守卫。
- **假红（G08 `ResumeHint`）**：fake store 只用于失败注入例；`ResumeHint` 必须用真实 `*session.Store` +
  临时 `PIGO_HOME`。
- **假绿**：`-run '^TestG(01|...)_'` 匹配的是前缀；`TestG15_P3_AutoReload` 与 `TestG15_P4_OverridePending`
  都在 `TestG15_` 下，别让 P4 的测试在 P3 就存在（反之亦然）。
- **窗口大小**：G07 的通道/窗口用 spec 给的值（32768），不要凭感觉改。
