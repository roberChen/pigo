# TUI → `agenthost` 拆分：分阶段开发方案与测试方案

本目录是 `tasks/spec-tui-host-split.md`（定稿）的**施工手册**。spec 是协议的唯一权威
（类型、字段、方法表、不变量、验收）；这里的每份文档只回答"这一步怎么干、怎么证明干对了"。
两者冲突时以 spec 为准，并应回改本文档。

## 阶段一览

| 阶段 | 名称 | 开发方案 | 测试方案 | 前置 | 提交 |
|---|---|---|---|---|---|
| P1 | 契约骨架（纯新增，零接线） | [P1-dev.md](P1-dev.md) | [P1-test.md](P1-test.md) | — | 独立 commit |
| P2 | Prompter 接线（只接 prompter） | [P2-dev.md](P2-dev.md) | [P2-test.md](P2-test.md) | P1 | 独立 commit |
| P3 | 搬迁（单次提交，内部 8 步） | [P3-dev.md](P3-dev.md) | [P3-test.md](P3-test.md) | P1、P2 | **一次** commit |
| P4 | 读侧收窄 | [P4-dev.md](P4-dev.md) | [P4-test.md](P4-test.md) | P3 | 独立 commit |
| P5 | 命令下沉 | [P5-dev.md](P5-dev.md) | [P5-test.md](P5-test.md) | P4 | 独立 commit |
| P6 | 清理与守卫 | [P6-dev.md](P6-dev.md) | [P6-test.md](P6-test.md) | P5 | 独立 commit |
| P7 | 工具交互面（in-process 工具内交互） | [P7-dev.md](P7-dev.md) | [P7-test.md](P7-test.md) | P3（可与 P4–P6 并行） | 独立 commit |

依赖图：

```
P1 ──► P2 ──► P3 ──► P4 ──► P5 ──► P6
                 └──► P7（只依赖 P3 的契约与 host 骨架）
```

### 各阶段一句话

- **P1**：只落类型/接口/哨兵/DTO/Prompter 契约与 `internal/agentcore/toolsession.go`，零接线。
- **P2**：把 `askViaChannel` 换成 `Prompter` 接口（`channelPrompter` 在 `bridge.startRun` 内创建，`session.go` 不改），不动 `Options`/`NewModel` 签名。
- **P3**：`runSession` 的状态、装配、执行、持久化、队列、关停、并发整体搬进 `internal/agenthost`；
  TUI 退化为纯 UI。**一个提交完成**（8 个内部步，中途不保证可编译）。
- **P4**：把 §4.3 读侧矩阵的剩余读点收窄到 `Snapshot`/`Host`；删除 `Model.live` 字段并让技能换型到 `[]SkillRef`；`m.session`/`live` 归零，`cli/status`/`memstatus`/`perfcmd` 从 TUI 消失（`runtime` 剩 7 行，P5 归零）。
- **P5**：`Commands()` 做唯一投影（剔除 REPL-only、追加 `rebuild`/`memory`）；`SkillParam` 换 SDK 自有类型；
  TUI 不再 import `runtime`。
- **P6**：把 `cli/tui` 的生产 imports 收口到 10 allow + 14 deny（不删 `cli/prompts` 包、不约束 `agenthost`）；
  补齐 `go list` / `grep` 守卫；`TestLayers`。
- **P7**：工具内交互面（`AttachTool`/`WaitAttached`/`ToolSession`/`ToolAttachment`）从骨架变真实实现。

## 阅读方式

> **怎么执行、怎么测试、怎么派发子 agent**：见 [WORKFLOW.md](WORKFLOW.md)（完整流水线、角色权限、
> 派发模板、并发/worktree 规则、失败与回滚、终验）。

每个阶段按如下顺序使用：

1. 先读 spec 中该阶段对应的章节（每份 dev 文档开头列了章节号）。
2. 读 `Pn-dev.md` 的"目标/改动清单/步骤"，按步骤施工；施工中随时对照"关键约束"与 spec。
3. 读 `Pn-test.md`，按"测试清单"写测试，并跑"验收命令"。
4. `Pn-dev.md` 的"完成标志"全部满足后提交。
5. 按 [WORKFLOW.md](WORKFLOW.md) 的 7 步流水线（Dev → Verifier → Reviewer → 修复 → 提交）收口，
   子 agent 的"已通过"必须由 Orchestrator/Verifier 重跑确认。

## 全局硬门槛（每个阶段结束时都要满足）

```bash
go build ./... && go vet ./... && go test -race ./...
```

- 每个阶段以**独立提交**落地（P3 是一个提交，P2 的若干本地 commit 在 P2 内部允许，但 P3 必须 squash 成一次）。
- 每阶段结束整仓必须可构建、`go vet` 零报错、`go test -race ./...` 全绿。
- 回滚按阶段逆序；P1/P2 的回滚窗口最干净（纯增量），P3 之后只能整段回滚到 P3 之前。
- 新增测试统一放在**被搬进 `agenthost` 的包内**（`package agenthost`，非 `_test` 后缀，见 `AGENTS.md`）。
- 每个新增 Go 文件/file 包按 `AGENTS.md` 约定写文件头注释（英文）。

## 共同约定

- **G 矩阵编号**（G01–G23）沿用 spec §9 的编号；每个测试函数名前缀 `TestG<n>_` 由 spec 规定。
  逐 ID 守卫用前缀 `^TestG<id>_`（G01–G23，G06/G12 例外形式）；具名测试（`TestG10_Matrix`、`TestG15_P3_AutoReload`、
  `TestG16_ConfigApply`、`TestG17_Projection`、`TestG20_ReportGolden`、`TestG23_Wiring` 等）用完整名 `^Name$`。
- 测试名以 spec 为准的（G 项、`TestAskPanel*` 15 条、`TestAskViaChannelRoundTrip`、`TestAskViaPrompterTool`、
  `TestAskRearm`、`TestVisibleCommands_P3Identity`（P3 建 / P5 删）、`TestVisibleCommands`、
  `TestNoSessionFieldAccess`、`TestNoLiveFieldAccess`、`TestLayers`、`TestUnsupported`、`TestP7_NoToolNames`）
  在文档中标注为**强制名**；其余为实现建议名。
- "只读 / 不写"的约束见 spec §4.2；"不跨 I/O 持锁"、"`stateMu` 内不 `buildConfig`"等见 §4.7。
