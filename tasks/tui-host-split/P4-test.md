# P4 测试方案：读侧收窄

> 权威来源：`tasks/spec-tui-host-split.md` §8 P4、§9 的 G10/G15/G16/G17/G18/G19/G20。
> 配套开发方案：[P4-dev.md](P4-dev.md)。

## 1. 测试目标

1. 互斥矩阵与 slash 四态（G10 的 host 半：`TestG10_Matrix`、`TestG10_Slash`）。
2. 配置生效代际与 imagecap（G16：ConfigApply / ComposePrompt / SessionView / FetchModels）。
3. 投影摘要原子性（G17：`TestG17_Projection`）。
4. picker 走 Host（G18 的 P4 部分：`TestG18_Picker`，tui）。
5. 技能/信任投影等价（G19 的 host 半：`TestG19_Host`、`TestG19_SkillDetail`）。
6. 报告正文 golden（G20：`TestG20_ReportGolden`，5 份 golden）。
7. 自动 reload 覆盖 pending（G15 的 P4 段：`TestG15_P4_OverridePending`）。
8. `TestNoSessionFieldAccess`/`TestNoLiveFieldAccess` 复核仍零命中。

## 2. 测试清单

| G | 测试函数名（强制） | 位置 | 断言要点 |
|---|---|---|---|
| G10 | `TestG10_Matrix`（强制全名） | `internal/agenthost` | 逐**方法** × 全部派生状态：idle / prompt / auto-compact / compact-attempt / attempts-between / **maintenance 按 6 个 kind 分列**（reload/auto-reload/rebuild/mcp/fetch/new-resume，不压成一列——`Cancel` 与 `Rebuild` 的取消语义按 kind 分叉）；两条不变式：`maint.kind == maintCompactAttempt ⇒ gate.Active`、`attempts-between ⇒ Cancel() == false`；`Running`/`InputQueueable`/`CompactOwnsKeyboard` 真值：**5 态 + maintenance 6 kind 共 11 格**逐格断言（`Running` 只在 `{prompt, auto-compact}` 为 true；`InputQueueable` 在 `{idle, prompt, auto-compact, compact-attempt, attempts-between, auto-reload}` 为 true；`CompactOwnsKeyboard` 只在 `{compact-attempt, attempts-between}` 为 true；`Busy` 只在 `{prompt, auto-compact, compact-attempt, maintenance}` 为 true；idle 与 attempts-between 的 `Busy` 为 false）；`Cancel` 按 kind 分叉（rebuild 返回 true 且 `maint.cancel` 被调用；reload/auto-reload/mcp/fetch/new-resume 返回 false）；运行中经 `Invoke` 的 `/model` `/think` 断言 `desired`（`Snapshot.Pending`）已更新、`applied` 与当前 run 的 `CompletionRequest` 仍是旧代际、**下一次 run** 才切换；idle 下 `/mcp x on` 断言 `Snapshot.Tools` 含新工具，再 `Submit` 一轮断言该轮 `CompletionRequest` 带上它；`/models fetch` 在 prompt 中返回 `ErrBusy`、`desired`/`applied` 均未变、无新请求；`/models fetch` 只在 idle 下成功并写 `desired.Fetched`（允许直接读 `h.desired`）；`/compact` 尝试中拒绝且不新增请求、两次之间恰好一次 retry；`/skill` **host 不拦截**：`Invoke("/skill <known>")` 返回 `Prompt != ""` |
| G10 | `TestG10_Slash`（强制全名） | `internal/agenthost` | 逐 slash 命令 × 四态（§4.3 两表每一行）|
| G15-P4 | `TestG15_P4_OverridePending`（强制名） | `internal/agenthost` | reload 覆盖 pending：pending model=A、磁盘 model=B → 最终请求为 B，失败分支保持 A（要 `SetModel`）|
| G16 | `TestG16_ConfigApply`（强制名） | `internal/agenthost` | `SetModel`/`SetThinking`/`FetchModels` 的 desired→applied 时序；代际口径：run 期间改动只更新 `desired` 与 `Snapshot.Pending`，当前 run 保持旧 `applied`；断言"`Done` 之后 `Snapshot.Model` 仍是旧值；**下一次 `Submit` 之后**变成新值"；**imagecap 黑盒行为断言（正反两条都要）**：`view_image` 在 false 时返回含拒绝原因的单文本、true 时返回 `ImageContent`；`read` 用临时小 PNG，false 时无 `ImageContent`、true 时有；三格都在"下一次 `Submit` 起的 run 内"执行工具；分别在 ①模型切换后对旧工具、②reload 替换后对新工具、③`/new`/`/resume` 后对新工具各做一次 false→true 往返；按 `Content` 判别，**不能**按 error/`IsError`；复用已 Attach 的同一工具指针，reload 会换整套工具 |
| G16 | `TestG16_ComposePrompt`（强制名） | `internal/agenthost` | `ComposedPrompt{Used, Missing}` |
| G16 | `TestG16_SessionView`（强制名） | `internal/agenthost` | 与 3a 的 DTO 同真值 |
| G16 | `TestG16_FetchModels`（强制名） | `internal/agenthost` | 写 `desired.Fetched []ModelChoice` |
| G17 | `TestG17_Projection`（强制名） | `internal/agenthost` | 每次 `items, v := SubAgentsSnapshot()` 后立即断言 `v == digest(items)`（digest 按固定顺序覆盖 ID/Desc/Activity/Tokens/全部 Blocks/StartedAt）；并发读写循环检测撕裂 |
| G18 | `TestG18_Picker`（强制名） | `internal/cli/tui` | fake Host 断言选中后恰好一次 `SetModel(ctx,id)`，并渲染其 `SetResult.Text`/`Snapshot`；`ListModels` 的 `Provider/Label` 补齐与 `SetModel` 的 fetched-id 判定并入本测试 |
| G19 | `TestG19_Host`（强制名） | `internal/agenthost` | `SkillRef.Hint == (*runtime.Skill).ParamHint()`；`TrustInfo` 三值 + 两夹具（`PIGO_HOME`=临时目录）：①预置坏 JSON → `NewManager` 失败 → `trust==nil` → `Enabled=false,Found=false,Undecided`；②无 `trust.json` → 空 store → `Enabled=true,Found=false,Undecided`；**不要**把 `Enabled` 写成 `!Found` |
| G19 | `TestG19_SkillDetail`（强制名） | `internal/agenthost` | `SkillDetail` 返回正文与参数（`SkillInfo` 与 `SkillRef`/runtime 等价）|
| G20 | `TestG20_ReportGolden`（强制名） | `internal/agenthost` | 四个报告**五份** golden（`internal/agenthost/testdata/g20/{status,session,memory,perf,perf-reset}.golden`）；归一化 `time.Now`、耗时、`over …/snapshot …` 行；**禁止在测试里调 `cli/status`/`renderSession`/`cli/memstatus.RunMemory`/`cli/perfcmd`**（恒真式）；`-update` 是该测试文件自己的 `flag.Bool` |
| 门禁 | `TestNoSessionFieldAccess` / `TestNoLiveFieldAccess`（强制名）| `internal/cli/tui` | 3a0 已建立；本阶段**复核**零命中（不新增实现）|

**不在本阶段**：`TestG10_SkillBlocked`、`TestG19_Render`、`TestG18_Projection`、G12（P5）；G21/G22（P7）。

## 3. G 矩阵映射

| G | 阶段 | 本阶段负责 |
|---|---|---|
| G10 | P4/agenthost + P5/tui | `TestG10_Matrix`、`TestG10_Slash`（host）；`TestG10_SkillBlocked` 属 P5 |
| G15 | P3+P4/agenthost | `TestG15_P4_OverridePending` |
| G16 | P4/agenthost | 全部 4 个测试 |
| G17 | P4/agenthost | 全部 |
| G18 | P4+P5/tui | `TestG18_Picker`（P4）；`TestG18_Projection` 属 P5 |
| G19 | P4+P5/agenthost+tui | `TestG19_Host`、`TestG19_SkillDetail`（P4）；`TestG19_Render` 属 P5 |
| G20 | P4/agenthost | `TestG20_ReportGolden`（golden 在 P3 抓取）|

## 4. 夹具 / 测试钩子

- **G10**：用可控的 fake provider 让 host 进入各派生状态；维护态按 6 kind 分别构造（需要 `Reloader` 假实现、
  假 MCP manager、假 `FetchModels` 等）。读 `h.desired` 只允许在 `Fetched` 这一格（无 `Snapshot.Pending` 投影）。
- **G16 imagecap**：真实 `read`/`view_image` 工具 + 临时小 PNG（`read` 工具路径）；在 run 内执行。
- **G17**：并发读写循环（goroutine + `-race`）。
- **G19**：`PIGO_HOME` = 临时目录，分别预置坏 JSON / 无 `trust.json`。
- **G18_Picker**：fake `Host`（不启真 host）；断言渲染文本包含 `SetResult.Text` 与 `Snapshot` 关键字段。
- **G20**：不调四个报告包；只读 golden 文件并比对归一化后的输出。

## 5. 存在性守卫（spec 原文）

```bash
for name in TestG10_Matrix TestG10_Slash TestG15_P4_OverridePending \
            TestG16_ConfigApply TestG16_ComposePrompt TestG16_SessionView TestG16_FetchModels \
            TestG17_Projection TestG19_Host TestG19_SkillDetail TestG20_ReportGolden \
            TestG14_ReplayStart TestG23_Wiring; do
  go test ./internal/agenthost/ -list "^$name$" | grep -qx "^$name$" || { echo "missing $name"; exit 1; }
done
for name in TestNoSessionFieldAccess TestNoLiveFieldAccess TestG18_Picker; do
  go test ./internal/cli/tui/ -list "^$name$" | grep -q "^$name$" || { echo "missing $name"; exit 1; }
done
```

## 6. 验收命令（spec §8 P4）

```bash
go build ./... && go vet ./... && go test -race ./...     # 每阶段都必须整仓通过
go test -race ./internal/cli/tui/ -run '^TestNoSessionFieldAccess|^TestNoLiveFieldAccess|^TestG18_Picker'
go test -race ./internal/agenthost/ -run '^TestG10_|^TestG15_P4_|^TestG16_|^TestG17_|^TestG19_(Host|SkillDetail)|^TestG20_'
go test -race ./internal/cli/tui/
for name in TestG10_Matrix TestG10_Slash TestG15_P4_OverridePending \
            TestG16_ConfigApply TestG16_ComposePrompt TestG16_SessionView TestG16_FetchModels \
            TestG17_Projection TestG19_Host TestG19_SkillDetail TestG20_ReportGolden \
            TestG14_ReplayStart TestG23_Wiring; do
  go test ./internal/agenthost/ -list "^$name$" | grep -qx "^$name$" || { echo "missing $name"; exit 1; }
done
for name in TestNoSessionFieldAccess TestNoLiveFieldAccess TestG18_Picker; do
  go test ./internal/cli/tui/ -list "^$name$" | grep -q "^$name$" || { echo "missing $name"; exit 1; }
done
```

## 7. 回归保护

- `go test -race ./...` 全绿。
- P3 的 G 项全部仍绿（G01/G02/G03/G04/G05/G07/G08/G09/G11/G13/G14/G15_P3/G23）。
- `TestAskPanel*` 15 条、`TestAskViaChannelRoundTrip`、`TestAskViaPrompterTool`、`TestAskRearm` 仍存在且绿。
- `TestVisibleCommands_P3Identity` 仍绿（P4 还不许改成过滤版）。

## 8. 本阶段不测什么

- 命令投影（`TestVisibleCommands`）、`TestUnsupported`、`TestG10_SkillBlocked`、`TestG18_Projection`、
  `TestG19_Render`、`TestLayers`、G12 → P5/P6。
- 工具交互面（G21/G22）→ P7。

## 9. 假绿 / 假红陷阱

- **假绿（G16 imagecap）**：只测"拒绝"会被"探针永远 false"的坏实现假阳性——正反两条都要。
  按 `Content` 判别，不能按 error/`IsError`（两者都是 nil）。
- **假绿（G16 imagecap）**：在 idle 期直接调工具 → 探针读的 `applied` 不会变；必须在"下一次 `Submit` 起的
  run 内"执行。
- **假红（G16 代际）**：断言"下一 turn 生效"必红（本 spec 不扩 `TurnUpdate`）；口径是"下一次 `Submit` 之后"。
- **假绿（G20）**：测试里调 `cli/status` 等 → 恒真式；或整段逐字节比 → 时间戳导致必红。必须归一化。
- **假绿（G19）**：`Enabled = !Found` → 两夹具里会恰好有一格错，但若只测一格就假绿；两夹具都要写。
- **假绿（G10）**：maintenance 6 kind 压成一列 → `Cancel` 的 kind 分叉测不出来。
- **假红（G18_Picker）**：fake Host 的 `SetModel` 没记录调用次数 → 断言"恰好一次"要计数器。
- **假绿（G10 `/models fetch`）**：只测 idle 成功路径、不测 prompt 中的 `ErrBusy` → 漏掉拒绝对。
- **假绿**：`TestG10_`, `TestG16_` 等用前缀 `-run` 匹配会同时命中新加测试；守卫必须用完整名 `^name$`。
