# P2 测试方案：Prompter 接线

> 权威来源：`tasks/spec-tui-host-split.md` §8 P2 与 §9 的 **G06（P2 段）**。
> 配套开发方案：[P2-dev.md](P2-dev.md)。

## 1. 测试目标

1. `question` 工具 → `channelPrompter` → 现有 pump 路径的端到端往返可用（不依赖 P3）。
2. 原有 15 条 `TestAskPanel*` 与 `TestAskViaChannelRoundTrip` 一条不少、全部通过（G06 的 P2 段）。
3. `Options`/`Run`/`NewModel` 未变 → 整仓与测试包仍可构建。

## 2. 测试清单

| 测试名 | 强制? | 位置 | 断言点 |
|---|---|---|---|
| `TestAskPanel*`（**恰好 15 条**） | 强制（既有，**不能改名/删减**） | `internal/cli/tui/ask_test.go` | 面板交互各态；`-list '^TestAskPanel'` 输出行数去掉末尾 `ok` 为 15（`grep -c '^TestAskPanel'` 恒等 15） |
| `TestAskViaChannelRoundTrip` | 强制（既有） | `internal/cli/tui/ask_test.go` | `askViaChannel` 往返（或切到 `channelPrompter` 后等价） |
| `TestAskViaPrompterTool` | **强制名**（新增） | `internal/cli/tui/ask_test.go` | `question` 工具发起提问 → `Prompter.Ask` → fake Prompter 收到 `agentcore.AskRequest`，回 `agentcore.AskResponse`；走**现有** pump 路径（`startRun`/`pump`），不构造 `agenthost.Host`；断言答案回传给工具且 run 正常继续 |
| （回归）`TestAskRearm` | P3 才做 | — | **本阶段不写**（它依赖 P3 的 `NewModel(ui, h, history, askCh)` 与 `Init`） |

> **G06 没有 `TestG06_*` 单测**：它的产物就是这 15 条 + `TestAskViaChannelRoundTrip` + `TestAskViaPrompterTool`。
> 不要为了"凑 G06"改名或新增 `TestG06_*`。

## 3. G 矩阵映射

| G 项 | 阶段 | 本阶段产物 |
|---|---|---|
| G06 | P2 + P3 | **P2 段**：`TestAskPanel*` 15 条、`TestAskViaChannelRoundTrip`、`TestAskViaPrompterTool`（`question` → fake Prompter） |

其余 G 项属 P3–P7。

## 4. 夹具 / 测试钩子

- `TestAskViaPrompterTool` 用一个 fake `agenthost.Prompter`（`Ask(ctx, req) (resp, err)`）：
  - 记录收到的 `agentcore.AskRequest`；
  - 立即（或经一个可控通道）回 `agentcore.AskResponse{Answers: ...}`；
  - 断言 `question` 工具的 `Execute` 返回文本里包含该答案。
- 走现有 pump 路径的方式：按 `bridge_test.go` 的写法直接调 `pump(agentcore.WithAskUser(ctx, fake.Ask), ch, ...)`
  （与 `bridge.startRun` 里 `p.Ask` 的接线同形；`startRun` 内部自建 `channelPrompter`、签名不变，测试不依赖它的私有类型），
  不构造 `agenthost.Host`。
- 不需要 `PIGO_HOME`；不访问网络。

## 5. 存在性守卫（spec 原文）

```bash
go test ./internal/cli/tui/ -list '^TestAskViaPrompterTool$' | grep -qx '^TestAskViaPrompterTool$' \
  || { echo "missing TestAskViaPrompterTool"; exit 1; }
test "$(go test ./internal/cli/tui/ -list '^TestAskPanel' | grep -c '^TestAskPanel')" -eq 15 \
  || { echo "G06 ask panel tests changed"; exit 1; }
go test ./internal/cli/tui/ -list '^TestAskViaChannelRoundTrip$' | grep -qx '^TestAskViaChannelRoundTrip$' \
  || { echo "missing TestAskViaChannelRoundTrip"; exit 1; }
```

## 6. 验收命令（spec §8 P2）

```bash
go build ./... && go vet ./...          # Options/Run 未变，整仓与测试包都应可构建
go test ./internal/cli/tui/ -run '^TestAsk'
go test ./internal/cli/tui/ -list '^TestAskViaPrompterTool$' | grep -qx '^TestAskViaPrompterTool$' \
  || { echo "missing TestAskViaPrompterTool"; exit 1; }
# G06 没有 TestG06_ 单测：它的产物就是 15 条 TestAskPanel* + TestAskViaChannelRoundTrip
test "$(go test ./internal/cli/tui/ -list '^TestAskPanel' | grep -c '^TestAskPanel')" -eq 15 \
  || { echo "G06 ask panel tests changed"; exit 1; }
go test ./internal/cli/tui/ -list '^TestAskViaChannelRoundTrip$' | grep -qx '^TestAskViaChannelRoundTrip$' \
  || { echo "missing TestAskViaChannelRoundTrip"; exit 1; }
```

## 7. 回归保护

- `go test -race ./...` 全绿。
- 31 个调用 `NewModel` 的测试文件、35 个用 `Options{...}` 的文件**不需修改**（若它们要改，说明 P2 越界改了签名）。
- `TestAskPanel*` 数量恒等 15；`TestAskViaChannelRoundTrip` 存在。

## 8. 本阶段不测什么

- `waitAsk` 的重新武装（`TestAskRearm`）→ P3。
- `Close` 时的在飞 ask 取消（`context.Canceled`）→ P3（G07）。
- `askCh` 容量 4 / 永不关闭的语义 → P3（G06 P3 段）。
- fake `Host` 的 `Prompter` 交互 → P3/P4。

## 9. 假绿 / 假红陷阱

- **假绿**：用 `-run '^TestAsk'` 通过就以为 G06 全过——`-run` 会匹配新增名字；必须另外跑上面的 `-list`
  守卫与计数。
- **假红**：用 `wc -l` 数 `-list` 输出——会多出末尾 `ok` 一行（16 行）；**必须用 `grep -c '^TestAskPanel'`**
  恒等 15。
- **假绿**：`TestAskViaPrompterTool` 直接调 `channelPrompter.Ask` 而不经过 pump → 没证明"现有 pump 路径"
  可用。必须从 `question` 工具/`startRun` 入口走。
- **假红**：fake Prompter 的 reply channel 不缓冲（容量 0）→ 取消路径下可能卡；按契约 `reply` 容量 1。
