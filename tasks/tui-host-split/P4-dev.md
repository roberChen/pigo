# P4 开发方案：读侧收窄

> 权威契约：`tasks/spec-tui-host-split.md` §4.3（读侧矩阵）、§4.7（代际口径）、§8 P4、§9 的
> G10/G15/G16/G17/G18/G19/G20。
> 配套测试方案：[P4-test.md](P4-test.md)。
> 前置：P3 已合并。提交：独立 commit。

## 1. 目标 / 非目标

**目标**

1. **技能换型**（本阶段才做）：`availableSkills()` 的 `[]*runtime.Skill` → `[]SkillRef` + `h.ListSkills()`；
   同批完成 spec §8 P4 表格列出的**五类点**（FindSkill → `SkillDetail`、`SkillListing` 搬进 host、
   `IsVirtual` → `Builtin`、删元素级 `s == nil` 判空、`Frontmatter.*` → `Name`/`Description`）。
2. host 内实现 2 个方法：`SkillDetail`、`SetThinking`；导出 `agenthost.SkillListing([]SkillRef)` 与私有
   `skillListingRuntime([]*runtime.Skill)`；trust 用 `trust.NewManager(trust.DefaultPath())`（失败 → `mgr = nil`，
   `Spec` 不设 trust 字段）。
3. 四个报告的调用点改走 Host：`cli/status.RunStatus`、`cli/memstatus.RunMemory`、`cli/perfcmd` 从 TUI 消失
   → `h.StatusReport()` / `h.MemoryReport()` / `h.PerfReport(agenthost.ResetArg(line))`（`agenthost.ResetArg` 已在 3a 上移，单一实现；P4 只复核调用点）。
4. `TestNoSessionFieldAccess` / `TestNoLiveFieldAccess` 复核仍零命中（**复核，不新增**）。
5. 追加 G10/G15_P4/G16/G17/G18_Picker/G19(Host/SkillDetail)/G20 的测试与验收。
6. 复核 3a 已在 `applyReload` 里补 `run.AttachImageCapability`（P3 已做），本阶段用 G16 的正反黑盒断言守住
   （①模型切换后旧工具 ②reload 替换后新工具 ③`/new` `/resume` 后新工具）。

**非目标**

- 命令面过滤/`visibleCommands` 最终版/`SkillParam.Syntax()` 行为断言/G19_Render/G12/`TestG10_SkillBlocked`
  → P5。
- `SkillListing`/`ParamHint` 的**实现搬迁**已在 P4 做；P5 只复核调用点。
- 共享注册表 `/models fetch` 闭包**不改**（`cli/prompts/registry.go:381-397`；TUI 侧靠分派表命中
  `h.FetchModels`，闭包走不到）。
- 不改 `Host` 接口（P1 已定型）。

## 2. 改动清单

### 2-1 host 侧（`internal/agenthost`）

| 改动 | 说明 |
|---|---|
| `SkillDetail(name)` | 新实现：返回 `(SkillInfo, bool)`；`SkillRef` 不含正文，正文只能经它取。`SkillRef.Hint == (*runtime.Skill).ParamHint()` |
| `SetThinking` | 新实现：desired → `Snapshot.Pending`；代际口径见 §4.7（当前 run 保持旧 `applied`）|
| `SkillListing([]SkillRef) string` | 从 `cli/prompts` 迁入（`skillListing.go`）；与私有的 `skillListingRuntime([]*runtime.Skill) string` 共存（`RegisterSkillCommands` 内部用后者）|
| trust 构造 | `agentHost` 内 `trust.NewManager(trust.DefaultPath())`；**失败（坏 JSON）→ `mgr = nil`**；缺文件 → 空 manager（`manager.go:128-131` 的 `os.IsNotExist → return m, nil`）。**`Spec` 不设 trust 字段** |
| `applyReload` imagecap | **3a 已完成**（spec G16 行"3a 必须在 `applyReload` 里补"）；P4 只复核并用 G16 断言 |
| 报告方法 | 3a 已实现（`StatusReport`/`SessionReport`/`MemoryReport`/`PerfReport`）；P4 不做实现 |

### 2-2 TUI 读侧换型（`internal/cli/tui`）

**技能的 `[]*runtime.Skill` → `[]SkillRef`（穷尽表，spec §8 P4）**

| 点 | 改成 |
|---|---|
| `skillargs.go:56`、`skillmcp.go:570`、`skillmcp.go:702`、`model.go:803` 的 `prompts.FindSkill` | `h.SkillDetail(name)`；四处结果的 `!= nil` 判空 → `!ok`（`skillargs.go:57`、`skillmcp.go:571,703`、`model.go:803`）|
| `availableSkills()`（`skillmcp.go:503`）| 返回类型 `[]SkillRef`（数据源 `h.ListSkills()`）；连带 `skillmcp.go:63,78,186`、`skillargs.go:51 open()` 的形参 |
| `skillmcp.go:265` 的 `s.ParamHint()` | `s.Hint`（`SkillRef` 只有 `Hint`，没有方法）|
| `skillmcp.go:572` 的 `prompts.SkillListing(skills)` | `agenthost.SkillListing(skills)`（实现已搬进 host）|
| `skillmcp.go:259`、`statuspanel.go:219,723` 的 `builtinskills.IsVirtual(s.Path)` | `s.Builtin`（`SkillRef` 没有 `Path`；`Builtin` 装配时由 `IsVirtual` 冻结）|
| **元素级** `s == nil` 判空 5 处（`skillmcp.go:112,198,251`、`statuspanel.go:215,720`）| `SkillRef` 是值类型，**直接删掉**（生产切片不含 nil 元素）|
| `s.Frontmatter.*` 全读点（`skillmcp.go:116,117,163,198,199,255,258,262,590`、`skillargs.go:60,71`、`statuspanel.go:218,227,229`，共 14 处；`skillmcp.go:709` 在 `composeWithSkills` 内由下条整段替换覆盖）| `s.Frontmatter.Name` → `s.Name`、`s.Frontmatter.Description` → `s.Description`；`current()`（`:186`）的调用点 `:159` 同批改 |
| `composeWithSkills`（`skillmcp.go:694-723`）| 改调 `h.ComposePrompt(raw, sels)`；`sels` 逐项转 `[]agenthost.SkillSelection`（`selectedSkill` 与 `SkillSelection` 是不同命名类型）：`for i, s := range m.selectedSkills { sels[i] = agenthost.SkillSelection{Name: s.Name, Args: s.Args} }` |
| `skillargs.go:51 open()` | 形参改 `open(h agenthost.Host, skills []agenthost.SkillRef, sels []selectedSkill)`；**唯一调用点 `skillmcp.go:600`** 同批改（`m.skillArgForm.open(m.availableSkills(), sels)` → 传 `h`）|

**删除 `Model.live` 字段声明**：3a0 已删除所有 `m.live = …` 赋值与读点；P4 删除 `Model` 上的 `live` 字段
（`Model.session` 已在 3a0 删除）。之后 `TestNoLiveFieldAccess`/`TestNoSessionFieldAccess` 零命中。

**报告调用点（3 处）**

| 点 | 改成 |
|---|---|
| `model.go:1684`（memory）| `h.MemoryReport()` |
| `model.go:1705`（status）| `h.StatusReport()` |
| `model.go:1718-1727`（perf）| `h.PerfReport(agenthost.ResetArg(line))` |

这三个包因此从 TUI 消失——P6 的 deny 清单才有依据。

**复核（已在前序阶段完成，不新增实现）**

- 以下读点的替换已在 3a0 完成，本阶段只复核：`statuspanel.go:124-127,156,159,173,424-425,517-541`
  （`Snapshot.Model`/`Model.Budget`/`h.ListModels` 缓存）、`contextmeter.go:237-244,273-276`、
  `modelpicker.go:292,297,303,318,321-323`（`h.ListModels` + `h.SetModel`）、`model.go:1721,1722,1724`
  （`PerfReport`）、`model.go:1980-1981,1846-1849`（`Snapshot.Model.Thinking`/`Snapshot.Model`）。
- `TestNoLiveFieldAccess` 已在 3a0 建立，本阶段复核仍零命中。
- `SessionView` 方法体在 3a；P4 只切调用点。
- `ListModels`/`SetModel`/`FetchModels`/`ComposePrompt` 的 host 实现在 3a/3a0；P4 只补断言。
- `SubAgentsSnapshot()` 由帧时钟轮询；`spinner.go` 的 120ms 保留。
- `ListModels` 的 `Provider/Label` 补齐与 `SetModel` 的 fetched-id 判定 → 并入 `TestG18_Picker`（tui）。

## 3. 实施步骤

1. host：`SkillDetail`、`SetThinking`、`SkillListing` 导出 + `skillListingRuntime` 私有、trust 构造；
   复核 3a 的 `applyReload` imagecap。
2. TUI 技能换型：按 2-2 表逐项（先改 `availableSkills()` 签名，再让编译器引出所有读点；**不要推到 P5/P6**）。
3. 报告调用点 3 处改走 Host。
4. 删掉 TUI 里 `cli/status`、`cli/memstatus`、`cli/perfcmd` 的 import（若残余）。
5. 复核 `TestNoSessionFieldAccess`/`TestNoLiveFieldAccess` 零命中；复核 `m.session`/`live` 无回流。
6. 写 P4 测试（G10/G15_P4/G16/G17/G18_Picker/G19/G20）。
7. 跑 P4 验收。

## 4. 关键约束

- **P4 结束后**：`m.session`、`live` 零命中（AST）；`runtime` import 只剩 7 行（`skillargs.go:26,61,66,94,103,111` +
  `skillmcp.go:584`，P5 归零）；`cli/status`/`cli/memstatus`/`cli/perfcmd` 不再被 TUI import。
- **G20 golden 禁止在测试里直接调那四个包**（那样比是恒真式）；golden 的抓取在 P3 已完成，本阶段只加断言。
  归一化 `time.Now`、耗时、`over …/snapshot …` 行；**不整段逐字节比**。
- `-update` 是 `TestG20_ReportGolden` 自己文件里的 `flag.Bool`（仓库原本没有此约定）。
- **`TestG10_Matrix`/`TestG10_Slash` 必须在 `internal/agenthost`**；`TestG10_SkillBlocked` 在 tui（P5）。
- `TestNoSessionFieldAccess`/`TestNoLiveFieldAccess` 在 tui（扫 UI 源码）——**复核，不新增**。
- G10 的维护态按 6 个 kind 分列，不压成一列。
- G16 的断言口径是"`Done` 之后 `Snapshot.Model` 仍是旧值；**下一次 `Submit` 之后**变成新值"；
  **不要**断言"下一 turn 生效"。
- G16 的 imagecap 三格必须在"下一次 `Submit` 起的 run 内"执行工具（探针读 `h.applied`）。
- trust 的 `Enabled` 不要写成 `!Found`。
- `SkillListing` 与 `skillListingRuntime` 两份渲染逻辑相同，等 `RegisterSkillCommands` 不再收 `[]*runtime.Skill` 时再合并。
- `cli/prompts/registry.go:381-397` 的 `/models fetch` 闭包**不改**。

## 5. 验收命令（spec §8 P4）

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

## 6. 完成标志

- [ ] 上述验收命令全绿；`go test -race ./...` 全绿。
- [ ] 技能换型五类点全部完成；`availableSkills()` 返回 `[]SkillRef`。
- [ ] `SkillDetail`/`SetThinking` 已实现；复核 3a 的 `applyReload` imagecap 并由 G16 断言通过。
- [ ] trust 的两种夹具行为（`mgr=nil` / 空 manager）在 `TestG19_Host` 通过。
- [ ] G20 五份 golden 被 `TestG20_ReportGolden` 比对通过。
- [ ] `m.session`/`live` AST 门禁零命中。
- [ ] TUI 不再 import `cli/status`、`cli/memstatus`、`cli/perfcmd`。

## 7. 常见错误

- 把技能换型推到 P5 → P4 结束 `go build ./...` 编不过（`[]*runtime.Skill` 与 `[]SkillRef` 不兼容）。
- 忘了 `skillargs.go:51 open()` 的唯一调用点 `skillmcp.go:600` 同批改 → 编不过。
- 照抄 `s != nil` 判空 → `SkillRef` 是值类型，编不过。
- `SkillListing` 只留一个函数名 → Go 没有重载；必须拆 `skillListingRuntime`（私有）+ `SkillListing`（导出）。
- 在 `TestG20_ReportGolden` 里调 `cli/status` 等 → 恒真式。
- 在 `Spec` 里加 trust 字段 → G19 的两种夹具全废。
- 把 `TestG10_SkillBlocked` 放进 agenthost → 循环守卫零匹配。
- 用"下一 turn 生效"断言 G16 → 本 spec 不扩 `TurnUpdate`，必红。
- 提前把 `visibleCommands` 改成过滤版（那是 P5）→ P3/P4 的基线断言会挂。
