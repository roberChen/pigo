# P1 测试方案：契约骨架

> 权威来源：`tasks/spec-tui-host-split.md` §8 P1 的验收注释（"sealed 断言 + clone + turnConfig 发布 +
> sequencer 值拷贝 + 错误码"）与 §6 的深拷贝规则、§4.7、§4.9。
> 配套开发方案：[P1-dev.md](P1-dev.md)。
> **说明**：P1 除"包可编译可测"外，spec 未给测试函数名；下表 `TestP1_*` 为**建议名**，不强求。
> G 项（G01–G23）一律留到 P3 及以后落地。

## 1. 测试目标

P1 没有运行时行为，测试证明"契约类型齐全、语义自洽、可静态验证"：

1. `Event` 帧 sealed、数量正确（12 + 3）；`Host` 可实现、方法集齐全；`AttachTool` 骨架语义正确。
2. `Spec` 字段齐全（18 + 3 + 6），6 个 test-only 字段均为函数型且零值 `nil`。
3. 深拷贝辅助函数行为正确（§6）。
4. `turnConfig` 结构字段与 `applied` 的 atomic 发布语义正确；`NewResponseMeta` 两次构造指针独立。
5. `publishLocked` 的 sequencer 值拷贝与 `Rev` 单调、`compactQueueUpdates` 折叠规则、run-scoped 帧 panic。
6. 哨兵错误可被 `errors.Is` 识别，且 `agenthost.ErrDetached` 与 `agentcore.ErrDetached` 是同一个值。
7. `agentcore` 工具交互类型齐全（含 `ToolSession` 5 方法、holder 的 `Claimed` 语义）。
8. 零接线：生产代码无 `internal/agenthost` 引用；`Host` 除 `AttachTool` 外的方法桩按约定 panic。

## 2. 测试清单

| 测试名（建议） | 位置 | 断言点 |
|---|---|---|
| `TestP1_EventSealed` | `internal/agenthost/event_test.go` | 15 个帧（12 run + 3 session）都满足 `Event`；编译期逐帧 `var _ Event = X{}`；`Event` 的方法未导出（`reflect.TypeOf((*Event)(nil)).Elem().Method(0).PkgPath != ""`）；非 `Event` 类型无法实现（通过未导出方法）|
| `TestP1_HostImplemented` | `internal/agenthost/host_test.go` | `var _ Host = (*agentHost)(nil)`；`New(Spec{}, nil)` 返回非 nil `Host` 与 `nil` error；`AttachTool("x")` 返回 `ErrNoSuchCall`；`Events()` 返回非 nil channel；除 `AttachTool`/`Events` 外的方法桩 panic（逐个用小断言捕获 panic）|
| `TestP1_SpecFields` | `internal/agenthost/spec_test.go` | `Spec` 共 27 字段 = 18 必填 + 3 可选（`SessionStore`/`Graces`/`ContextWindow`）+ 6 test-only；6 个 test-only 字段的 `reflect.Type.Kind() == reflect.Func`；`QueueBarrierPhase` 有 `BarrierBeforeEnqueue`、`BarrierBeforeDrainSnapshot` 2 个常量；`Graces{Job, Shell}` 为两个 `time.Duration` |
| `TestP1_CloneContentList` | `internal/agenthost/clone_test.go` | `ContentList` 逐元素复制；`ToolCallContent.Arguments`（`json.RawMessage`）被 clone，改副本不影响原值 |
| `TestP1_CloneMessageList` | `internal/agenthost/clone_test.go` | 每种具体消息类型（`UserMessage`/`AssistantMessage`/`ToolResultMessage`/`CompactionMessage`）clone 深拷贝，嵌套 `ContentList` 也被复制 |
| `TestP1_CloneDetails` | `internal/agenthost/clone_test.go` | `map[string]any`/`[]any`/`[]agenttool.TodoItem` 递归复制（改副本不影响原值）；无法识别的第三方类型保持原样并返回 `shared=true`（`DetailsShared` 语义）|
| `TestP1_TurnConfigPublish` | `internal/agenthost/config_test.go` | `turnConfig` 含 §4.7 的 10 个字段；`binding` 含 §4.7 的 14 个字段；`desired` 与 `applied` 均为 `atomic.Pointer[turnConfig]`，`Store(tc)` 后 `Load()` 读回同一指针；两次用 `agentcore.NewResponseMeta()` 构造的 `turnConfig` 其 `ResponseMeta` 指针不同；`turnConfig` 本身不携带 `ResponseMeta`（它位于 `Plan.ResponseMeta`，由 `buildConfig` 在 P3 每 run 新建）|
| `TestP1_SequencerValueCopy` | `internal/agenthost/sequencer_test.go` | 连续 `publishLocked(Notice{Text:"a"})`、`publishLocked(QueueUpdate{Items:...})`、`publishLocked(ReloadNotice{Text:"r"})` 后 `txq` 为 3 条且 `Rev == 1,2,3`；**传入的 struct 值副本 `Rev` 仍为 0**（值类型断言副本语义）；`publishLocked(RunStarted{})` 触发 panic；`compactQueueUpdates` 把相邻 `QueueUpdate` 折叠为一条（保留最新 `Rev`/`Items`），非 `QueueUpdate` 原位保留 |
| `TestP1_Errors` | `internal/agenthost/errors_test.go` | `errors.Is` 识别 `ErrBusy`/`ErrClosed`/`ErrCloseTimeout`/`ErrNotACommand`/`ErrUnsupported`/`ErrAttached`/`ErrNoSuchCall`；`agenthost.ErrDetached == agentcore.ErrDetached`（同一变量，不是同名新值）|
| `TestP1_ToolSessionTypes` | `internal/agentcore/toolsession_test.go` | `agentcore.ErrDetached` 定义在 `agentcore`；编译期断言 `ToolView`/`ToolInput`/`ToolSession`（5 方法）/`ToolCallAttachment`（3 方法）；`ToolSessionHolder`：`NewToolSessionHolder(fake)` 后 `Claimed()==false`；`ToolSessionFromContext(WithToolSession(ctx, h))` 返回 inner 且 `Claimed()==true`；无 session 的 ctx 返回 `(nil,false)` |
| `TestP1_InteractTypes` | `internal/agenthost/interact_test.go` | `ToolViewFrame{Seq, View}` 与 `ToolAttachment{Views, Send, Detach}` 可构造；`Send` 参数类型是 `agentcore.ToolInput`（编译期断言）|
| `TestP1_StoreInterface` | `internal/agenthost/store_test.go` | `var _ SessionStore = (*session.Store)(nil)`；接口方法数/签名与 spec 7 方法一致（`reflect` 检查方法数 = 7，含 `LoadPath`、`LoadEntries`，不含 `Load`/`SaveEntries`）|
| `TestP1_ReloaderAdapter` | `internal/agenthost/reloader_test.go` | `NewRunReloader(nil)`：`Changed()==false`，`Reload()` 返回非 nil error 且 `ReloadOutcome{}` 零值不 panic |
| `TestP1_TranslateComment` | `internal/agenthost/translate_test.go`（可选）| 不做行为断言；可断言包内不存在导出 `Translate` 函数（`reflect`/`go/types`）；翻译表落 P3 的 G01 |

> `TestP1_HostImplemented` 对 panic 桩的断言：用 `defer recover()` 的辅助函数逐个调用
> `Snapshot`/`Submit`/`Invoke` 等（`Events` 除外），断言 panic 文案包含 "not implemented before P3"。

## 3. G 矩阵映射

无。G01–G23 全部属于 P2/P3/P4/P5/P7。

## 4. 夹具 / 测试钩子

- P1 只有 `Spec` 的 6 个 test-only 字段的类型，不需要真实夹具；不引入 fake provider。
- `TestP1_ToolSessionTypes` 用一个本地 fake `ToolSession` 实现验证 holder 的 `Claimed` 翻转。
- `TestP1_CloneDetails` 用 `agenttool.TodoItem`（测试导入合法）构造 `[]TodoItem`。
- 不读取真实 `~/.pigo`；不访问网络。

## 5. 存在性守卫

P1 没有强制测试名；只做编译与包测试：

```bash
go test ./internal/agenthost/ ./internal/agentcore/
! grep -rn 'internal/agenthost' --include='*.go' internal/cli cmd || { echo "P1 不应接线"; exit 1; }
```

## 6. 验收命令（spec §8 P1）

```bash
go build ./... && go vet ./...
go test ./internal/agenthost/ ./internal/agentcore/   # sealed 断言 + clone + turnConfig 发布 + sequencer 值拷贝 + 错误码
```

外加"零接线"守卫：

```bash
! grep -rn 'internal/agenthost' --include='*.go' internal/cli cmd || { echo "P1 不应接线"; exit 1; }
```

## 7. 回归保护

- `go test -race ./...` 全绿（P1 不改现有代码，应天然绿）。
- 现有 `internal/agentcore` 测试不回归（只新增 `toolsession.go` 与对应测试）。

## 8. 本阶段不测什么

- `Host` 的任何真实行为（`Submit`/`Events`/`Invoke`/`Close`）→ P3。
- 翻译表行为（`agentcore.AgentEvent` → `Event`）→ P3 的 G01。
- 工具交互面 broker（`AttachTool` 附着/`Send`/`Recv`/conflating）→ P7（G21/G22）。
- 任何 slash 命令 / 读侧换型 → P4/P5。

## 9. 假绿 / 假红陷阱

- **假绿**：只写 `var _ Host = (*agentHost)(nil)` 而不核对方法数/`Spec` 字段数；漏一个字段编译仍过。
  用 `reflect` 数数或把 `Spec` 字面量穷举写全（27 字段）。
- **假绿**：写"sealed"测试时用包内可见性判断——包内测试天然能调未导出方法。用 `reflect` 检查
  `Event` 的方法 `PkgPath` 非空；逐帧编译期 `var _ Event` 断言。
- **假红**：`ResponseMeta` 指针比较在只构造一次时恒假。必须构造两次 `agentcore.NewResponseMeta()`。
- **假红**：`ErrDetached == agentcore.ErrDetached` 比变量身份，不要比 `reflect.DeepEqual`。
- **假绿**：`TestP1_SpecFields` 把 `Graces` 算进 test-only（它是可选字段）；6 个 test-only 全是函数型。
- **假绿**：`TestP1_ToolSessionTypes` 去断言 `ToolAttachment` 在 `agentcore`——它不在；
  同理把 `ToolSession` 当成有 `Attach` 方法（实际 5 方法，无 `Attach`）。
- **假绿**：`TestP1_SequencerValueCopy` 只断言 `txq` 有值、不断言"传入 struct 的 `Rev` 未变"，
  就会漏掉值类型断言副本语义（§4.7 的 `ev = e`）。
- **假红**：`TestP1_HostImplemented` 若把 `Events()` 也算成 panic 桩会误报——`Events()` 返回 channel。
