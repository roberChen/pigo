# pigo

[![CI](https://github.com/roberChen/pigo/actions/workflows/ci.yml/badge.svg)](https://github.com/roberChen/pigo/actions/workflows/ci.yml)
[![Soak](https://github.com/roberChen/pigo/actions/workflows/soak.yml/badge.svg)](https://github.com/roberChen/pigo/actions/workflows/soak.yml)
[![Release](https://github.com/roberChen/pigo/actions/workflows/release.yml/badge.svg)](https://github.com/roberChen/pigo/actions/workflows/release.yml)

使用 Go 复刻的 [pi](https://pi.dev) AI Agent —— 一个面向命令行的编码智能体，同时支持**无头（headless）脚本模式**与**交互式 REPL**。

pigo 可以读写文件、执行命令、检索代码、抓取网页，并借助大模型完成从"读懂需求"到"改好代码"的闭环。它兼容 OpenAI / Anthropic 等多种协议网关，支持会话续跑、项目信任、技能（Skills）、插件与包管理。

> 模块路径：`github.com/roberChen/pigo` · Go 1.27+
>
> 本仓库由 **roberChen 独立维护**，后续开发、发布与自更新均使用该仓库；原版 `smallnest/pigo` 不再维护。

> 📖 配套电子书《用 Go 编写 pi Agent》：[write_pi_agent_in_go.pdf](https://github.com/smallnest/ebooks/blob/master/write_pi_agent_in_go.pdf)

![](docs/pigo-tui.png)

---

## 目录

- [特性一览](#特性一览)
- [架构总览](#架构总览)
- [安装与构建](#安装与构建)
- [快速开始](#快速开始)
- [命令行参数](#命令行参数)
- [模型与 Provider](#模型与-provider)
- [内置工具](#内置工具)
- [运行模式](#运行模式)
- [Host 守护进程（`pigo serve` / `pigo attach`）](#host-守护进程pigo-serve--pigo-attach)
- [作为 SDK 嵌入](#作为-sdk-嵌入)
- [系统提示词组装](#系统提示词组装)
- [上下文压缩与检查点](#上下文压缩与检查点)
- [项目信任](#项目信任)
- [pigorc：用 shell 脚本配置](#pigorc用-shell-脚本配置)
- [自定义 sub-agent（Agent 定义）](#自定义-sub-agentagent-定义)
- [MCP（Model Context Protocol）](#mcpmodel-context-protocol)
- [配置热加载](#配置热加载reload)
- [技能 Skills](#技能-skills)
- [提示词模板](#提示词模板)
- [插件](#插件)
- [Hooks](#hooks)
- [包管理](#包管理)
- [自更新](#自更新)
- [发布release](#发布release)
- [持续集成与长稳测试](#持续集成与长稳测试)
- [目录与环境变量](#目录与环境变量)
- [安全说明](#安全说明)

---

## 特性一览

- **两种模式**：无头 `-p` 一次性执行（适合脚本 / CI），或直接进入交互式 REPL。
- **多 Provider**：OpenRouter（默认）、本地 Ollama、NVIDIA NIM、Anthropic、任意 OpenAI 兼容端点。
- **内置工具集**：`read` / `write` / `edit` / `grep` / `find` / `bash`（支持 `run_in_background` 后台执行，配套 `bash_output` / `kill_bash` / `bash_jobs`）/ `todo` / `question`（toolcall 提问）/ `webfetch` / `list_models`（列出可用 provider 与模型）/ `pigo_config`（回显当前生效配置）。
- **会话续跑**：`--list-sessions` / `--resume` / `--continue`，无头与 REPL 均可续跑。
- **stream-json 输出**：逐行 JSON 事件，首个事件携带 `session_id`，便于调用方关联。
- **系统提示词分层组装**：base 指令 + 环境块 + `AGENTS.md`（general→specific）+ `--append-system-prompt`。
- **项目信任**：副作用工具（bash/write/edit）在未信任目录需确认，`--approve` 一次性授权。
- **工具级准入**：`--allowed-tools` / `--disallowed-tools` 划定工具边界（黑名单优先、子 Agent 继承、`--approve` 不可绕过）。
- **技能与插件**：`~/.agents/skills` 的技能（`/skill` 选择、可多选注入下一轮）、编译进二进制的**内置技能**（`pigo://` 只读虚拟路径，不落盘）、`~/.pigo/plugins` 下的外部插件。
- **提示词模板**：`~/.pigo/prompts`、项目 `.pigo/prompts`（受信任时）、config `prompts`、`--prompt-template` 下的可复用 `/name` 模板，支持 `$1`/`$@`/`${1:-default}`/`${@:N}` 等参数语法。
- **上下文自动压缩**：接近上下文窗口上限时自动摘要，亦可 `/compact` 手动触发；检查点额外保存**用户指令区**（滚动摘要 + 本窗口原话），长会话压缩多次也不会把最初的要求漂移掉。
- **包管理**：`pigo install npm:<pkg>` 安装 pi 生态的 extension / skill / prompt / theme。
- **自更新**：无参 `pigo update` 将 pigo 二进制升级到最新 GitHub Release；进入 TUI 时后台检查新版本并在横幅提示。

---

## 架构总览

pigo 的运行时分层架构：请求路径从用户经 CLI、Agent 循环、Provider 层直达 LLM 网关；工具路径从循环经工具执行器与信任闸门抵达本地环境；辅以会话存储与上下文压缩，并标注信任边界与外部网络边界。

![pigo 架构总览](book/images/fig1-1.svg)

> 更多分层图解（事件骨架、统一 Provider、工具批量执行、子 Agent 委派等）见配套电子书。

### Agent 两层循环

运行时的核心是 `internal/runtime/loop.go` 的两层循环：**内层** turn 循环反复「流式回复 → 停止原因分派 → 执行工具 → 回填」，直到某次助手消息不再发起工具调用；**外层**在内层收敛后消费 `GetFollowUpMessages`，有后续消息则重跑内层，否则结束。所有终止路径（自然结束 / error / aborted / 停止钩子 / 无后续消息）都汇于唯一出口 `finish()`。

![pigo Agent 两层循环](book/images/agent-loop-flowchart.svg)

> 交互式版本（含摘要卡片）见 [`docs/agent-loop-flowchart.html`](docs/agent-loop-flowchart.html)。

---

## 安装与构建

需要 Go 1.27 或更高版本。

```bash
# 克隆仓库
git clone https://github.com/roberChen/pigo.git
cd pigo

# 构建二进制（生成 ./pigo）
go build ./cmd/pigo

# 或安装到 $GOPATH/bin
go install ./cmd/pigo

# 也可以不构建，直接运行
go run ./cmd/pigo -p "1+1=?"
```

构建后可查看版本信息（版本号在正式发布时由 goreleaser 注入，源码构建显示 `dev`）：

```bash
pigo --version
# pigo dev (commit none, built unknown)
```

### 一键安装脚本（Linux / macOS）

`install.sh` 会自动检测操作系统 / 架构，从 GitHub Releases 下载最新的预编译二进制并安装到常用的 PATH 目录：

```bash
curl -fsSL https://raw.githubusercontent.com/roberChen/pigo/master/install.sh | sh
```

可用环境变量覆盖默认行为：

| 变量 | 说明 |
|------|------|
| `PIGO_VERSION` | 指定安装版本（形如 `v0.2.0`），默认取最新 release |
| `PIGO_INSTALL_DIR` | 安装目录，默认 `/usr/local/bin`（无写权限时回退到 `~/.local/bin`） |
| `GITHUB_TOKEN` | 可选，用于提高 GitHub API 速率限制 |

```bash
# 指定版本与安装目录
PIGO_VERSION=v0.2.0 PIGO_INSTALL_DIR="$HOME/bin" \
  curl -fsSL https://raw.githubusercontent.com/roberChen/pigo/master/install.sh | sh
```

> Windows 请从 Releases 页面下载 `.zip` 手动解压。

### 下载预编译二进制

[Releases](https://github.com/roberChen/pigo/releases) 页面提供 Linux / macOS / Windows 的 amd64 与 arm64 预编译包（由 goreleaser 构建）。下载对应平台的压缩包解压即可使用。

---

## 快速开始

```bash
# 1. 配置默认 Provider（OpenRouter）的 API Key
export OPENROUTER_API_KEY=sk-or-...

# 2. 无头模式跑一个 prompt，打印最终回答
pigo -p "读取 README 并用三句话总结"

# 3. 进入交互式 REPL（不带 -p 且 stdout 是终端时自动进入）
pigo

# 4. 用本地 Ollama 模型，无需联网
pigo -m ollama/qwen2.5-coder -u http://localhost:11434/v1 -p "解释 main.go 做了什么"
```

---

## 命令行参数

| 长参数 | 短参数 | 默认值 | 说明 |
|--------|--------|--------|------|
| `--print` | `-p` | `""` | 无头打印模式的 prompt（也可用位置参数传入） |
| `--model` | `-m` | `openrouter/free` | 使用的模型 id |
| `--base-url` | `-u` | `""` | 覆盖 Provider 的 base URL（如本地 Ollama） |
| `--api-key` | `-k` | `""` | 指定 Provider 的 API Key（覆盖 env/config，否则读 `<PROVIDER>_API_KEY`） |
| `--protocol` | `-P` | `""` | 强制线路协议：`openai`（= `openai/chat`）\| `openai/resp_api` \| `anthropic`（默认由 model id 推断） |
| `--provider` | | `""` | 按名字选中内置 Provider（如 `deepseek`、`minimax`），使用它的默认 base URL、协议与 API Key 环境变量；清单见[内置 Provider 一览](#内置-provider-一览--provider) |
| `--output-format` | `-o` | `text` | 输出格式：`text` \| `stream-json` |
| `--no-tools` | `-n` | `false` | 禁用内置文件/shell 工具（同时跳过插件发现） |
| `--allowed-tools` | | `nil` | 工具白名单：只把这些工具交给模型；可重复、可逗号分隔、大小写不敏感；为空表示不限制 |
| `--disallowed-tools` | | `nil` | 工具黑名单：从模型的工具集中移除这些工具；同名冲突时**优先于** `--allowed-tools` |
| `--list-sessions` | `-l` | `false` | 列出已存储的会话并退出 |
| `--resume` | `-r` | `""` | 续跑指定 id 的会话 |
| `--continue` | `-c` | `false` | 续跑最近一次的会话 |
| `--approve` | `-a` | `false` | 为本次运行信任工作目录：跳过首次信任提示，副作用工具免逐次确认 |
| `--no-skills` | | `false` | 禁用技能发现（不加载 `~/.agents/skills`：`/skill` 无技能可选，模型也不再自动调用） |
| `--no-prompt-templates` | | `false` | 禁用提示词模板发现（不加载 `~/.pigo/{commands,prompts}`、`.pigo/prompts`、config `prompts`、`--prompt-template`）；内置斜杠命令不受影响 |
| `--prompt-template` | | `nil` | 从文件或目录（非递归）加载提示词模板；可重复（对标 pi `--prompt-template`） |
| `--image` | | `nil` | 把本地图片附加到首轮提问（视觉模型用）；可重复。`-p` 下随提问一起发送，交互模式下预填到输入框让你补问题。启动时校验存在性、大小（≤ 8 MiB）与格式（PNG/JPEG/GIF/WebP，其余格式报错并提示转换） |
| `--system-prompt` | | `""` | 用自定义系统提示词替换默认的 coding-assistant 提示词 |
| `--append-system-prompt` | | `nil` | 向系统提示词末尾追加文本或文件内容；可重复 |
| `--thinking-level` | | `""` | 推理强度：`off` \| `minimal` \| `low` \| `medium` \| `high` \| `xhigh` \| `max`（覆盖 `PIGO_THINKING_LEVEL` 与配置，默认 `medium`） |
| `--no-tui` | | `false` | 用行式 REPL 代替全屏 TUI |
| `--cwd` | `-C` | `""` | 以这个目录为当前目录运行（类似 `git -C`）：工具文件访问、信任、hooks 与项目配置都按它解析 |
| `--version` | `-v` | `false` | 打印版本信息并退出 |

> `--subagent-rpc`、`--dream` / `--dream-dry-run` 为内部参数（进程隔离子 Agent 的 JSON-RPC 服务端、记忆整理），不用于直接调用；`--github-review` / `--github-webhook-*` 见 [GitHub PR Review Webhook](#github-pr-review-webhook)。

**使用例子：**

```bash
# 位置参数等价于 -p
pigo "把 utils.go 里的 getUserName 重命名为 getUsername"

# 指定模型
pigo -m anthropic/claude-3.5-sonnet -p "审查 foo.go 的并发安全性"

# 自定义系统提示词（替换默认）
pigo --system-prompt "你是一个只用中文回答的 Go 专家" -p "什么是 goroutine 泄漏"

# 追加系统提示词：可多次，值为文件路径则读取文件内容，否则作字面文本
pigo --append-system-prompt ./CONVENTIONS.md \
     --append-system-prompt "回答尽量简洁" \
     -p "为这个包补充单元测试"

# 一次性授权工作目录，让 bash/write/edit 免逐次确认
pigo -a -p "运行 go test ./... 并修复失败的用例"
```

---

## 模型与 Provider

模型 id 通过启发式规则映射到具体 Provider（`--protocol` 显式指定时优先级最高）：

1. **`--protocol`** 显式选择 → `openai`（Chat Completions，需配合 `--base-url`）、`openai/resp_api`（Responses API，需配合 `--base-url`）或 `anthropic`（默认公有 Anthropic API）。`openai` 与 `openai/chat` 等价；Responses 变体用于只实现 `POST {base_url}/responses` 的端点。
2. **裸 Provider 名** → 视为该 Provider 的默认模型（取预置目录中该 Provider 的第一个预置 id，如 `zai` → `glm-5.4`、`deepseek` → `deepseek-flash`）。`/model zai`、`pigo --model zai`、config.toml 的 `model = "zai"` 三种写法等价。
3. **预置目录命中** → 使用预置声明的 Provider（REPL 中可用 `/models` 查看、`/model <id>` 切换）。
4. **`ollama/` 前缀** 或 base URL 含 `11434` → 本地 Ollama。
5. **`nvidia/` 前缀** → NVIDIA NIM。
6. **按模型名推断** → 未设 `--provider`/`--protocol`/`--base-url` 时，从模型名的知名前缀推断其第一方内置 Provider（如 `-m claude-opus-4-8` 直连 Anthropic，无需再写 `--provider`）。
7. **其余** → OpenRouter（默认）。例外：裸 id 恰是内置 Provider 名但该 Provider 没有预置模型（如特殊认证网关）时，直接报错说明原因，而不是静默发往 OpenRouter。

> **优先级**：显式 flag（`--provider` > `--protocol`）> 预置目录 > `ollama/`/`nvidia/` 前缀 > 模型名推断 > OpenRouter 默认。显式 `--provider` 始终胜出；给了 `--base-url` 会被视为自定义端点信号，跳过第 6 步推断。

**凭证引用**：config.toml 可以只写凭据的**名字**而非明文——`credential = "deepseek-main"`，真实 key 存放在 `~/.pigo/.credentials.yaml`（权限应为 0600）：

```yaml
deepseek-main: sk-xxx
```

解析优先级：`--api-key` > config `api_key` > config `credential` 引用 > 环境变量。子进程（进程隔离子 Agent）默认继承**已清洗**的环境：凭证形态的变量（`*_API_KEY`/`*_TOKEN`/`*_SECRET` 等）与 `PIGO_*` 内部变量不会传给子进程。

**默认模型**：在 `~/.config/pigo/config.toml` 写 `model = "zai"`（裸 Provider 名，取其默认模型）或具体 id 如 `model = "glm-5.4"`，启动即生效；命令行 `--model` 仍可临时覆盖。对应 Provider 的 API Key 环境变量需提前设好（如智谱 `ZAI_API_KEY`、DeepSeek `DEEPSEEK_API_KEY`）。缺 Key 的报错会指明应设置的环境变量名。

**按模型名推断的前缀对照**（仅推断能唯一确定 Provider 的前缀；`llama-*`、`qwq-*`、`gemma-*`、`mixtral-*` 等被多家网关服务的家族，以及形如 `provider/model` 的 routed id，不推断，回落到 OpenRouter 默认）：

| 模型名前缀 | 推断的 Provider |
|-----------|-----------------|
| `claude-*` / `fable-*` | anthropic |
| `gpt-*` / `o1-*` / `o3-*` / `o4-*` | openai |
| `gemini-*` | google |
| `deepseek-*` | deepseek |
| `glm-*` | zai |
| `kimi-*` / `moonshot-*` | moonshotai |
| `qwen-*` | dashscope |
| `ernie-*` | qianfan |
| `doubao-*` | volcengine |
| `grok-*` | xai |
| `mistral-*` / `codestral-*` / `devstral-*` | mistral |
| `hunyuan-*` | hunyuan |
| `minimax-*` | minimax |
| `mimo-*` | xiaomi |

匹配大小写不敏感。推断命中后走与显式 `--provider` 相同的解析路径，使用该 Provider 的默认 base URL、协议与 `<PROVIDER>_API_KEY` 环境变量。


| Provider | 线路格式 | 默认 base URL | API Key 环境变量 |
|----------|----------|---------------|------------------|
| OpenRouter（默认） | OpenAI Chat Completions | `https://openrouter.ai/api/v1` | `OPENROUTER_API_KEY` |
| Ollama（本地） | OpenAI 兼容 | `http://localhost:11434/v1` | 无需（本地） |
| NVIDIA NIM | OpenAI 兼容 | `https://integrate.api.nvidia.com/v1` | `NVIDIA_API_KEY` / `NVIDIA_NIM_API_KEY` |
| OpenAI 兼容 | OpenAI Chat Completions | 需自行提供 `--base-url` | `OPENAI_API_KEY` |
| Anthropic | Anthropic Messages | `https://api.anthropic.com/v1` | `ANTHROPIC_API_KEY` / `CLAUDE_API_KEY` |

Key 解析顺序：OAuth token → `--api-key` → 环境变量 → 配置文件。其他 Provider（google/deepseek/xai/groq/mistral 等）遵循 `<PROVIDER>_API_KEY` 约定。

**自定义第三方 Provider**：内置目录之外的第三方网关可以定义成"和内置一样"的 Provider，之后 `--provider <name>`、`--model <id>` 推断、`/model` 切换、预设列表都能用。两种写法等价：

```toml
# ~/.config/pigo/config.toml
[[providers]]
name     = "mycorp"                        # 名字：小写字母/数字/.-_
protocol = "openai"                        # openai | openai/resp_api | anthropic
base_url = "https://llm.mycorp.com/v1"
env_var  = "MYCORP_API_KEY"                # 可选，默认 <NAME>_API_KEY
credential = "mycorp-work"                 # 可选，具名凭据（推荐）
# api_key = "sk-..."                       # 可选，明文（不推荐，会留在配置文件里）
auth     = "bearer"                        # 可选，默认 openai=bearer / anthropic=x-api-key
models   = ["mycorp-large", "mycorp-small"] # 第一个是默认模型
```

```bash
# ~/.pigo/pigorc
provider add mycorp --type openai --base-url "https://llm.mycorp.com/v1" \
  --env-var MYCORP_API_KEY --model mycorp-large --model mycorp-small
# provider remove mycorp     # 取消（例如临时屏蔽 config.toml 里的定义）
```

声明后可以这样用：

```bash
export MYCORP_API_KEY=sk-...          # 或写进 ~/.pigo/.credentials.yaml
pigo --provider mycorp --model mycorp-large -p "..."   # 显式指定
pigo --model mycorp-large -p "..."                     # 由 model id 推断到该 Provider
pigo --model mycorp -p "..."                           # 裸名字 → 第一个 models
```

规则与内置一致：`<PROVIDER>_BASE_URL` 可覆盖 base_url；Key 解析顺序为 `--api-key` → 环境变量（含 `env_var`）→ 定义内的 `api_key`/`credential`；名字不能与内置 Provider 重名（要把内置指向别的端点请用 `ZAI_BASE_URL` 这类变量）。定义非法（缺 base_url、未知协议、重名）在启动时告警并被忽略，不影响其他配置。

**自定义模型（含 vision 声明）**：模型与 Provider 是**分开声明**的——`[[providers]]` 描述端点（协议、URL、凭据），`[[models]]` 描述单个 model id 及其能力。这样一个网关可以同时提供 vision 模型和纯文本模型：

```toml
# ~/.config/pigo/config.toml
[[models]]
id              = "mycorp-vl"
provider        = "mycorp"                # 必须已定义（[[providers]] 或内置）
display_name    = "MyCorp Vision"         # 可选，默认用 id
supports_images = true                    # 声明为 vision 模型

[[models]]
id              = "mycorp-text"
provider        = "mycorp"
supports_images = false                   # 在支持图像的大 Provider 里钉住一个纯文本模型

# 网关把上下文预算说大了、或只公布"输入+输出"总量时，按模型钉住真实上限
[[models]]
id             = "mycorp-long"
provider       = "mycorp"
context_window = "1M"                     # 公布的总预算（输入 + 输出）
max_input      = "512K"                   # 实际能收的输入，比总预算小
compact_at     = "70%"                    # 何时压缩：输入预算的比例，或 "300K" 这样的绝对数
```

```bash
# ~/.pigo/pigorc，等价写法
model add mycorp-vl --provider mycorp --supports-images --display-name "MyCorp Vision"
model add mycorp-text --provider mycorp --no-supports-images
model add mycorp-long --provider mycorp --context-window 1M --max-input 512K --compact-at 70%
model remove mycorp-vl                     # 取消
```

`context_window` / `max_input` 解决的是同一件事的两半：不少网关公布的是**输入 + 输出**的总量（DeepSeek 是典型），按它取 80% 去压缩时，实际输入早已越过真正的输入上限，请求被硬拒；`max_input` 把那个更小的输入上限单独钉住，自动压缩从此只看输入预算。都省略时先查 pigo 内置的模型表（按 Provider/模型族），查不到再用保守的 128K。`compact_at` 是**这个模型**的触发点，接受 token 数（`300K`）或输入预算的百分比（`70%`）；它**取代** `[checkpoint] thresholds` 阶梯（全局 `compaction.max_context` 则只是上限，只能让触发更早），且同样被真实输入上限与预留线钳住，再写大也不会超过模型能收的量。百分比无论写在 `compact_at` 还是 `compaction.max_context`，基数都是模型的**输入预算**。三者都可在 `/status`、`/memory` 与 TUI 的上下文抽屉里看到来历（声明值 / 内置表 / 模型族推断 / 保守回退）。

`supports_images` 是**唯一的**图像能力开关，它只存在于模型级：Provider 级没有这个设置，因为一个网关通常同时提供 vision 和纯文本 id，任何"整个端点支持/不支持"的声明都会对其中一半说错。它为 `true` 时把图片交给模型；为 `false` 时不发送图片，而是把"图片存在但未展示"的说明文字返回给模型（避免整轮请求被网关拒绝）。

省略该键时按 Provider 种类取默认值：**自定义端点默认 `false`**（无法探测，且图像块被拒会让整轮失败，所以它的 vision 模型需要显式声明），**内置 Provider 默认 `true`**（预置目录里的模型本来就按多模态处理）。因此也能为**内置 Provider** 声明新增的 vision 模型，无需等 pigo 更新预置目录。指向不存在的 Provider 的 `[[models]]` 会在启动时告警并跳过。

旧的 Provider 级 `supports_images` 不再生效（TOML 会静默忽略未知键，所以 pigo 会主动提示它该搬去哪），启动时看到这条提示就把它移到 `[[models]]` 里。

当前模型到底能不能看图，不必翻配置：`/model` 和 `/status` 会直接打印结论与来源，例如 `image input: supported (built-in default)`、`image input: not supported (custom endpoint default)`（并提示用 `model add ... --supports-images` 声明）、`image input: not supported (declared text-only)`（你自己钉死的）。`/models` 列表里也会给纯文本模型标上 `[text only]`。

除能力声明之外，还有一道与模型无关的**格式闸门**：所有托管多模态端点都只接受 **PNG / JPEG / GIF / WebP** 这四种，别的（BMP、TIFF、ICO、AVIF、HEIC、JPEG XL、SVG……）会让**整个请求**以 400 失败，而图片已经进了 history，之后每一次请求（下一轮对话、`--resume` 恢复的会话）都会以同样方式失败。因此 pigo 在**入站处**就拒绝：`--image`、粘贴、`read` 读图片、`view_image` 用同一套校验（`internal/imageload`），单张上限 8 MiB，报错直接给出可执行的下一步——"转成 PNG 或 JPEG 再试"，而不是把一个注定失败的图片块送上去。

判断格式**以字节为准，扩展名只做兜底**：一个存成 `screenshot.png` 的 JPEG 会按 `image/jpeg` 发送（这正是过去最常见的 `unsupported image` 来源），一个被改名成 `.png` 的 HEIC 会按 HEIC 拒绝并说明原因。请求边界还有一次兜底（`imageload.SanitizeWire`）：旧版本记录下来的、或从 MCP / 工具结果里带进来的不支持图片，会在发给模型前被换成"图片已省略+原因"的文字，**会话里仍保留原图**，所以 `--resume` 一个旧会话不会再被同一张图卡死。

声明只是"相信"：网关可能把一个 model id 挂在纯文本部署上，悄悄把请求转到别的后端，或者干脆用一个看不懂的错误（`400 Bad Request`、非英文提示、pigo 没见过的错误结构）拒掉请求。错误文本**不是一个可靠的信号**（会漏判），而漏判的代价很大：图片留在 history 里，之后每一次请求都会以同样方式失败。所以 pigo 有两个触发条件，任一命中且**本次运行还没修复过**（每次运行最多一次）就修复：

**1. 显式：错误文本点名了图片**（`unsupported image`、`media_type`、`input_image`、`图片格式不支持` 等，见 `internal/runtime/image_error.go`），且本次请求确实带了图片。这覆盖"图片已经在会话里"的所有情况——用户 `--image` 贴的图、恢复的会话、第二次截图，以及被显式声明为 vision 的模型仍拒收某个负载。修复时**移除请求里的全部图片**（无从得知是哪一张被拒），并重试这一轮。

**2. 结构化：错误文本看不懂，但会话形状指向"就是这张图"**——本次请求之前会话里没有任何图片（不剥夺模型已经看过的上下文）、本次请求通过工具调用新增了图片（`view_image`，或 `read` 读图片文件）、模型不是用户显式声明为视觉的。这条不读错误文本，也不推翻用户的显式声明。

命中时：被去掉的图片所在的那次工具调用改写为失败（保留"看过哪个文件"的文字并引用上游错误），用户消息里的图片换成"图片已省略"的说明，然后**不带图片重试这一轮**。修复只作用于这一轮——**不会**给本次运行装一个"禁止图片"的闸门：之后的 `view_image`/`read` 照常把图片交给模型，如果端点仍然拒绝，模型会从 API 返回的错误里自己看到并决定下一步（换模型、让你贴文字、或者放弃）。是否"这个端点根本不能看图"由模型判断，pigo 不在背后替它做决定。

以下情况错误照旧终止：错误没点名图片且会话在此之前就有图片（例如一个纯文本的 `500`）、本来就没有图片的运行、已取消的运行、以及修复之后重试仍然失败。

**使用例子：**

```bash
# 默认 OpenRouter
export OPENROUTER_API_KEY=sk-or-...
pigo -p "写一个快排"

# 任意 OpenAI 兼容端点，强制 openai 协议
pigo -P openai -u https://my-gateway.example.com/v1 -m my-model -k $MY_KEY -p "..."

# 公有 Anthropic API
export ANTHROPIC_API_KEY=sk-ant-...
pigo -P anthropic -m claude-3-5-sonnet-20241022 -p "..."
```

---

## 内置工具

工具集根植于当前工作目录，`--no-tools` 可整体禁用，`--allowed-tools` / `--disallowed-tools` 可做工具级准入（见下方[工具级准入](#工具级准入)）。

| 工具 | 说明 |
|------|------|
| `read` | 按路径读取文本文件，支持行 offset/limit，输出带行号，超大文件截断；图片文件自动转为图片内容（视觉模型直接看，纯文本模型退回尺寸描述） |
| `view_image` | 读取本地图片作为多模态内容返回给模型（视觉模型可看，纯文本模型只得到路径/MIME/字节数描述）；只接受 PNG/JPEG/GIF/WebP 且单张 ≤ 8 MiB，其他格式（HEIC、BMP、TIFF、SVG……）会返回"转成 PNG/JPEG"的错误而不是发送失败 |
| `write` | 创建或覆盖文件，按需创建父目录 |
| `edit` | 精确字符串替换（`old_string` 需唯一，除非 `replace_all`），返回 diff |
| `grep` | 正则检索文件内容，支持 glob 过滤，跳过 `.gitignore` 路径 |
| `find` | 按文件名 glob 查找文件，跳过 `.gitignore` 路径 |
| `bash` | 执行 Bash 语法命令，流式 stdout/stderr；**不依赖系统 bash/sh/coreutils**——命令由内置解释器（`mvdan/sh`）在进程内执行，`echo`/`cat`/`grep`/`sed`/`find`/`ls`/`sort`/`head`/`mkdir`/`rm` 等常用命令由纯 Go 的 `charm.land/turtle` 实现，管道、重定向、循环、函数与 `&&` 均可用，Windows 裸机同样能跑；`git`/`go`/`npm` 这类外部程序仍按 PATH 解析执行（独立进程组，Ctrl-C 连同子进程一起终止）。超时用 `timeout_ms` 指定（默认 2 分钟，上限 10 分钟），**到达即强制中断**（像 Ctrl-C，已执行的部分保留）。可后台运行的调用加 `backgroundable: true`：超时后不中断，而是转入后台任务并在结果里给出 `bash_id` 与后续 `bash_output` / `kill_bash` 调用示例（该命令仍在会话 shell 上运行，shell 忙到它结束或被 kill）。`run_in_background: true` 则从开始就放到后台、立即返回 `bash_id`。`description` 同其它所有工具一样必填，TUI 的工具卡与 sub-agent 概览都用它作标题（见下方工具表说明）。**每条命令都跑在会话 shell 上**（见下方[会话 shell](#会话-shell)）：上一条命令 `export` 的变量、定义的函数/别名、`cd` 到的目录，下一条命令都看得到 |
| `bash_output` | 读取后台 bash 任务的增量输出；`wait_ms` 可短暂等待新输出，`wait_for_exit` 等到任务结束（默认最多 30s） |
| `kill_bash` | 终止后台 bash 任务（连同其子进程） |
| `bash_jobs` | 列出本会话的后台 bash 任务：`bash_id`、运行中/已退出、耗时、退出码、未读输出字节数与命令行；`running_only` 只看仍在运行的。用于找回已滑出上下文的 `bash_id` 后再 `bash_output` / `kill_bash` |
| `todo` | 记录/更新结构化任务清单，每次提交整份列表（pending/in_progress/completed） |
| `question` | 通过 toolcall 向用户提问并等待回答。一次调用可带多个问题（`questions` 数组），每个问题可给若干候选选项、可用 `multi_select` 允许多选，用户也可自由作答。TUI 在输入框上方弹出面板：数字键选选项、空格勾选多选、↑/↓ 移动、Enter 逐题推进，问题再长也可 PgUp/PgDn 滚动；全部答完后先显示汇总（`e` 或题号回改），再按 Enter 才提交（Esc 取消本轮）。REPL 在终端逐题打印，问题全文不截断、选项超过 10 个用 `n`/`p` 分页，最后同样汇总确认（`n` 拒答）。无交互输入的场景（`-p` 无头运行、子 Agent）会返回可执行的错误结果，提示模型按合理假设继续 |
| `webfetch` | 抓取 URL 并转为精简 Markdown 正文；公网 HTTP 自动升级 HTTPS，`localhost` 与回环 IP 的开发服务器允许纯 HTTP |
| `websearch` | 联网搜索并返回标题/URL/摘要，按凭证自动选后端（`TAVILY_API_KEY`→Tavily，`BRAVE_API_KEY`→Brave，`DEEPSEEK_API_KEY`→DeepSeek Search API，否则回落无 key 的 DuckDuckGo），支持 `allowed_domains`/`blocked_domains` 过滤。DeepSeek 后端仅由 `DEEPSEEK_API_KEY` 环境变量触发（`--api-key`/config `api_key`/credential 不启用），使用 DeepSeek 官方 `POST https://api.deepseek.com/v1/tools/search`，按成功请求计费（$0.75/1000）；401/402 或其它错误直接报错，不会回退 DuckDuckGo |
| `memory_search` | 检索持久化记忆（`memory.enabled = false` 或 `--no-tools` 时不注册） |
| `list_models` | 列出 `task` 可用的 provider 名称与模型 ID（含预设目录、自定义 provider 与 `[[models]]` 声明模型），并给出每个模型解析到的上下文窗口及来源（declared / built-in table / identified from model id / conservative fallback）。可用 `{"provider": "deepseek"}` 只看一个 provider；只读，`--no-tools` 时不注册 |
| `pigo_config` | 回显当前运行的生效配置：实际读取的配置文件（config.toml、全局/项目 config.json、pigorc、skills/plugins/memory 目录）、model/provider/endpoint、thinking 与输出格式、启用的工具及准入边界、skills、MCP 服务器（配置项 vs 实际连接）、hooks、自定义 sub-agent、memory/checkpoint/compaction。可用 `{"section": "hooks"}` 只看一节；只读，`--no-tools` 时不注册 |
| `log_read` | 读取本进程/历史运行的结构化 `slog` JSONL 日志（默认只限当前会话及其子会话）：可按级别、组件、会话/job/tool call/subagent、时间过滤；输出固定为单个合法 JSON envelope `{"meta":...,"records":[...]}`，受 `lines`/`max_scan_bytes`/`max_bytes` 预算约束。日志不记录完整 prompt/助手正文，凭据字段会脱敏 |
| `session_log` | 分页读取当前会话或其后代会话的 JSONL transcript（`session_id` 省略时默认当前会话，`job_id` 可解析当前会话后台 job 的子会话；`offset`/`limit` 或 `tail` 分页；`format=text|json`；`include_tools` 可过滤工具结果）。输出为单个合法 JSON envelope，受 `max_entry_bytes`/`max_scan_bytes`/`max_bytes` 预算约束；`/btw` 等无主会话场景无权读取 |
| `task` | 派发通用子 Agent，子 Agent 继承父级工具边界且不能再次派发。必填 `mode`（`"sync"` 阻塞到报告返回，`"async"` 立即返回 job id，用 `task_output` 收取）以及**精确的 `provider` 与 `model` 完整名字**（先用 `list_models` 查询可用配对）；provider 不再猜测，模型名不是 provider 简写，若模型窗口只能回落到保守 128K 默认值则必须显式给 `context_window` 或先声明 limits。可选 `agent` 指定以哪个自定义 agent 为模板，并用 `system_prompt` / `tools` / `thinking_level` / `context_window` / `timeout` / `isolation` 逐次覆盖其余属性。TUI 里 `task` 工具卡会在报告之上完整列出本次调用实际下发的每个参数与 prompt（折叠与展开一致，不截断），报告在折叠/展开时分别按 10/40 行预算渲染 Markdown |

> **查可用模型**：`/models` 会按 provider 分组列出预设目录，并在组标题上标注该 provider 的凭据是否就绪
> （`✓` 已配置 / `·` 未配置，末尾给出 `n/m providers` 汇总）。预设目录列的是 pigo 认识的全部网关，
> 只有带 `✓` 的才能真正发出请求——没有标注时只能靠试错。`/models fetch` 会向当前端点查询它真实的模型列表。

> **工具调用要带 `description`**（一句话说明本次调用要做什么），但"要不要带"不是各工具自己定的，而是框架层统一判定的：schema 由 `agentcore.WithCallDescription` 在注册校验与发给模型的工具声明两处注入，所以内置工具、MCP 服务器工具、插件工具以及以后新增的工具都自动满足，不需要各自实现。
>
> 判定规则分两类。**必填**：参数本身说不清"为什么"的工具——`read`/`write`/`edit`/`bash`/`grep`/`find`/`webfetch`/`websearch`/`view_image`/`task`、所有 MCP 工具、以及任何未列名的新工具（默认严）。MCP 工具的参数会被原样转发给服务器，而服务器是按它自己的 `inputSchema` 校验的，多出来的字段会被当成非法参数——所以 pigo 在**转发前**把 `description` 剔除，服务器永远看不到它（若服务器自己的 schema 里就有 `description` 字段，那属于它的参数，pigo 不碰）。**可选**：参数已经是调用者自己那句话、卡片表头本来就从参数取标题的工具——`todo`、`question`、`schedule_create`、`goal_complete`/`goal_blocked`、`memory_search`，以及只是对已有状态做机械操作的 `bash_output`/`kill_bash`/`bash_jobs`/`task_output`/`schedule_list`/`schedule_delete`/`pigo_config`。这些工具会声明该字段但不要求它，所以模型顺手写了也不会被 `additionalProperties: false` 拒绝——冗余，但不违法。
>
> 它的用途是让 UI 先讲"为什么"，再讲"入参"：主会话的工具卡标题是 `工具名(description)`，正文才是参数；sub-agent 概览里每个 tool 行也以它为主。

> `bash` / `write` / `edit` 属于"副作用工具"，在未信任目录下需确认（见[项目信任](#项目信任)）。
>
> **工具可以给前端提供交互面板，而框架不认识任何具体工具。** 框架只提供一条「每次工具调用一条」的双向通道：工具侧从 `context` 取 `agentcore.ToolSession`（不改 `AgentTool.Execute` 签名），前端侧用 `AttachTool(callID)` 接到这一次调用上。通道里传什么由工具与前端自行约定——视图是 `ToolView{Kind, Text, Data}`，输入是 `ToolInput{Kind, Data}`，host 既不解析也不判断「哪种工具可以交互」；前端按 `Kind` 渲染自己的组件，遇到不认识的 `Kind` 就降级显示 `Text`（所以工具的纯文本降级必须始终可用）。工具的实时进度也不占事件帧：它走这条附件通道，宿主事件面上没有 `ToolUpdate`。

### 会话 shell

一个会话只有**一套** bash 执行环境（`internal/sessionshell`）。pigorc 的求值、bash 工具的每一条命令、hooks、compaction 的策略命令、`/sh`，跑的都是它——所以"在 bash 工具里执行一条配置命令"与"在 pigorc 里写同一条命令"没有区别。

- **状态跨命令保留**：变量（含 `export`）、函数、别名、当前目录。上一条命令 `export FOO=1; cd sub`，下一条命令里 `$FOO` 与 `sub` 都在。
- **不跨命令保留**：`set -e` / `set -u` / `shopt` 等 shell 选项、trap、位置参数。每条命令都是一段完整脚本——某个 hook 打开 `set -e`，不会让下一次 bash 工具调用在第一个非零退出上中止。
- **bash 工具直接操作 root shell**，不派生子 shell：命令就是 shell 本身在执行，所以它 `export`/`cd`/定义的函数就是会话的。前台命令串行，因此没有并发写、也没有合并。
- **被中断的命令保留已执行的部分**（和真 bash 一致）：`export A=1; sleep 100` 按 Ctrl-C 后，`A` 仍在。
- **前台超时默认强制中断**：`timeout_ms`（默认 2 分钟）到达即像 Ctrl-C 一样停掉命令，shell 立即空闲，已执行的部分保留。只有显式标记 `backgroundable: true` 的调用才会在超时后转入后台（可 `bash_output` 接着读、`kill_bash` 终止），此时命令仍在 root shell 上运行，shell 忙到它结束或被 kill 为止。要非阻塞就用 `run_in_background`。
- **后台命令跑在状态副本上**：`run_in_background` 从已提交状态取一份副本、并发执行、**从不写回**，所以它的 `cd` / `export` 不会影响会话。
- **进程内子 session（子 Agent）单独派生 shell，是当前会话 shell 的子 shell**：每次 spawn 都 fork 一个子 shell，种子是会话已提交的状态，所以会话里 `export` 的变量它看得到；它自己的改动不会回写到会话。
- **所有权**：子 shell 归属 fork 它的 shell，`Close()` 递归关闭——会话结束时，会话 shell 连同为子 Agent 派生出的 shell 一起关闭；已关闭的 shell 拒绝执行新命令。
- **进程隔离的子 Agent 是独立 session**：它有自己的 root shell，与父会话的 shell 无任何关联（没有父子关系、不继承会话 shell 状态、父关闭也不会连带）。它能看到的是进程环境（含启动时 pigorc `export` 的结果），不是会话中临时 `export` 的变量。
- 解释器仍是进程内的 `mvdan/sh` + 纯 Go coreutils（`charm.land/turtle`），外部程序（`git`/`go`/`npm`…）按 PATH 以独立进程组执行；会话 shell 不是 OS 沙箱。

会话 shell 同时是**面向 agent 的系统封装**，自带几个 harness 命令：

| 命令 | 说明 |
|------|------|
| `option` / `hook` / `provider` / `model` / `agent` / `mcp` | pigorc 的 DSL。它们不再只在 pigorc 文件里有效：会话创建时 prelude 就装进了 shell，所以在 bash 工具、hook、`/sh` 里执行同一条命令，效果与写在 pigorc 里相同（见下方"实时配置"） |
| `vfs cat <pigo://path>` / `vfs ls [pigo://dir]` / `vfs stat <pigo://path>` | 读取 pigo 自带的只读虚拟树（内置技能 `pigo://skills/<name>/SKILL.md`） |
| `agent list` | 列出本会话当前定义的 sub-agent（来自会话的实时配置） |
| `sandbox status` | 如实报告当前边界：会话 shell 不做路径限制，副作用由目录信任 / `--approve` / `--allowed-tools` 准入控制 |

### 实时配置

DSL 命令写进**会话的实时配置存储**，而不是只在启动时读一次的记录文件，因此：

- **立即生效**：hooks（下一条 hook 分发就用新的集合）、第三方 provider 与 model 声明（注册表即时更新）、memory/checkpoint/compaction 表（下一轮重新解析压缩计划）。
- **下一轮生效**：需要重新装配的部分——工具准入边界（`allowed-tools`）、MCP 连接、skills 覆盖、sub-agent 工具、系统提示词——在下一次装配（`/reload` 或新会话）时生效；`agent list` 之类只读命令看到的是当前配置。

### 工具级准入

`--no-tools` 是全有或全无，`--allowed-tools` / `--disallowed-tools` 提供中间态：

```bash
# 只准读：白名单
pigo --allowed-tools read,grep -p "这个仓库的架构是什么"

# 什么都行，就是别碰 shell：黑名单
pigo --disallowed-tools bash,bash_output,kill_bash,bash_jobs -p "帮我改下 README"

# 大小写不敏感，Claude Code 的写法直接可用
pigo --allowed-tools Read,Grep -p "..."

# 也可重复传参
pigo --allowed-tools read --allowed-tools grep -p "..."
```

语义要点：

- **黑名单优先。** 同一工具同时出现在两侧时被移除（fail-closed）。
- **白名单是硬边界，`--approve` 不能绕过。** 过滤发生在工具注册层，早于副作用确认门，所以边界外的工具从未被宣传给模型、也无法被调用。`--approve` 只免掉逐次确认，不放行边界外工具。
- **子 Agent 继承边界。** `task` 派发的子 Agent 同样受约束，否则"让子 Agent 去跑 bash"就是一条现成的逃逸路径。
- **拼错立即报错。** 未知工具名会打印全部可用名并以退出码 2 终止，绝不静默忽略——静默忽略会让你以为限制住了而其实没有。（注：`--no-tools` 已禁用全部工具，此时工具策略不生效也不校验，pigo 会打印一行提示。）
- **暂不支持参数级匹配。** `Bash(git log:*)`、`Read(src/**)` 这类 Claude Code 语法本期不支持，写成该形式会被当作未知工具名报错。
- 屏蔽 `read` 时系统提示不再注入 `<available_skills>`，因为模型需要 `read` 才能加载技能正文。

也可在 `config.toml` 中声明默认边界。命令行传入时**按 flag 整体替换**对应的文件值（而非合并）：`--allowed-tools` 覆盖 `allowed_tools`、`--disallowed-tools` 覆盖 `disallowed_tools`，彼此独立。因此 CLI `--allowed-tools` 能放宽文件里 `allowed_tools` 收窄的范围；但由于两个列表相互独立且**黑名单始终优先**，文件级 `disallowed_tools` 不会被 CLI `--allowed-tools` 解除——要重新放行被文件拉黑的工具，需在命令行覆盖 `--disallowed-tools`。

```toml
allowed_tools = ["read", "grep"]
disallowed_tools = ["bash"]
```

---

## 运行模式

```bash
# 无头打印模式：只输出最终回答文本
pigo -p "总结这个仓库的架构"

# stream-json：逐行 JSON 事件，首个事件带 session_id
pigo -p "列出所有 Go 文件" --output-format stream-json

# 交互式 REPL：不带 -p 且 stdout 为终端时进入
pigo

# 会话管理
pigo --list-sessions              # 列出会话（含首条提问预览）
pigo --resume 20260720-1530-abcd  # 续跑指定会话（无头/REPL 均可）
pigo --continue                   # 续跑最近一次会话
# 交互式：/resume 列出会话并选取（TUI 弹层 ↑/↓ 选择，Enter 载入；REPL 用 /resume <n> 或 /resume <id>）
# 交互式：/new 就地开一个新空会话（当前会话已保存到磁盘，可随时 /resume 回来）
```

交互式会话（TUI 与 `--no-tui` 的 REPL）退出时会在终端最后打印一行 `to resume this session: pigo --resume <id>`，复制即可回到刚才的对话——这是「本次运行结束」而不是「上下文丢失」：每一轮都已经落盘。它只在真的写过至少一轮时出现（启动后什么都没问就退出不会留下会话文件，也就不会给出一个注定失败的命令），并且跟随 `/resume`、`/fork`、`/clone`、`/new` 切换后的当前会话；命令里的可执行文件名沿用你启动 pigo 的方式（`./pigo`、绝对路径都原样给出，`go run` 的临时构建则回退成 `pigo`）。`-p` 与 `stream-json` 等机器模式不打印，stdout 保持干净。

### Host 守护进程（`pigo serve` / `pigo attach`）

pigo 可以把「执行」与「界面」拆成两个进程：一个常驻的 **host** 持有 provider、工具、会话与磁盘持久化，任意多个 **client** 通过本地传输连上去驱动它——POSIX 上是 `$PIGO_HOME/server.sock` 这个 unix domain socket，Windows 上是 `\\.\pipe\pigo-<hash>` 命名管道。这是 TUI / Web UI / 脚本共用同一条链路的入口，接口定义在 `internal/hostapi`，设计见 `docs/architecture.md` 第六节。

```bash
# 前台启动 host（Ctrl-C 退出）
pigo serve

# 后台启动：脱离终端、输出写入 $PIGO_HOME/server.log，就绪后返回
pigo serve --daemon

# 查看 / 停止
pigo serve status                 # pid、启动时间、活跃会话数、endpoint（socket / 管道名）
pigo serve stop                   # 优雅退出并清理 endpoint/token/state

# 客户端：新会话 / 续跑 / 列出本连接的会话
pigo attach
pigo attach 20260720-1530-abcd
pigo attach --list

# 客户端（整屏 TUI）：同一个 host，远程会话也用完整界面
pigo attach --tui
pigo attach --tui 20260720-1530-abcd
```

`serve` 与 `attach` 拥有独立的参数面（`pigo serve --help` / `pigo attach --help`）：`serve` 额外接受 `--daemon`、`--dir`、`--permission-timeout`、`--ask-timeout`、`--subagent-auto-idle`，并复用普通运行的全部装配参数（`-m` / `--provider` / `--base-url` / `-n` / `--allowed-tools` / `--system-prompt` 等，语义完全一致）；`attach` 接受 `--dir`、`--list`/`-l`、`--tui`、`--cwd`/`-C`、`--model`/`-m`。

`attach` 默认是行式客户端：输入提问回车即跑一轮，回答流式打印；`/sessions` 列出本连接的会话，`/exit` 或 Ctrl-D 断开（会话历史留在磁盘上，随时可以 `attach <id>` 或 `--resume` 回来），Ctrl-C 取消正在跑的那一轮（空闲时断开连接）。`--cwd`/`--model` 只作用于新建的会话。

**远程 TUI（`pigo attach --tui`）** 把这套连接换成一整屏的 TUI（`internal/cli/tui`），会话仍然在 host 上：`internal/hostremote` 把已连接的 `hostclient` 适配成 `agenthost.Host` 交给 `tui.RunWithHost`，于是同一个界面既能驱动本地会话也能驱动远程会话。

```bash
pigo attach --tui                 # 在 host 上新建会话并进入 TUI
pigo attach --tui 20260720-1530-abcd   # 续跑该会话，历史先回放
pigo attach --tui --http          # 同样可走 HTTP + SSE
pigo attach --tui --http --token-file ~/.pigo/http.observer.token   # 只读观察
```

- `--tui` 需要 stdout 是终端（管道会直接拒绝并给出提示，行式客户端才是给管道用的），且不能与 `--list` 同时用：两者一个是「打印列表就退出」，一个是「占着终端直到退出」。行式 `attach` 完全不变，`--http` / `--token-file` / `--dir` / `--cwd` / `--model` 在两种前端下语义相同（`hostcmd.ClientOptions` 是同一个入口）。
- **一问一答都由界面的面板回答**：`ask.request`（`question` 工具）走 TUI 的选择面板，`permission.request`（工具确认）走 `[y]es / [a]lways / [N]o` 面板且**没有答案就是拒绝**——与本地 TUI 是同一对通道（`tui.OperatorChannels`），远程只是把 Prompter/Approver 换成了 host 的反向请求。
- **重建后以 host 为准**：远程事件流会用完回放窗口，`resync.required` 或溢出之后 `hostremote` 重建序列；游标作废时它把一份**权威快照**交给界面（`Host.Rebuilds()`：已提交历史 + 正在跑那一轮的完整尾巴），并在事件流里按序插一个 `RebuildReady` 帧来定位这次重置。TUI 在该帧处一次性把对话区替换成「历史 + 尾巴」——已提交的轮次按 host 的记录重画，未完成轮次的思考、正文、工具卡片各出现一次（不重复、不丢失），后续 live delta 继续往同一段流里追加；适配器同时把这份尾巴记为「已经给过前端什么」，所以之后只发增量。
- **只读观察者**：用 observer token attach 时 host 只授予观察者角色，`pigo attach --tui` 会在对话区顶部写明「read-only」，本地直接拒绝提交（不把注定被 `ERR_FORBIDDEN` 拒绝的提问送去 host，也不会回显一条没人回答的用户消息），Esc 直接退出而不是取消别人正在跑的轮次；退出时只 `session.detach`，不会关闭属主的会话。`--http-observer-history` 打开时观察者同样能看到历史，跟本地 TUI 一样先回放再继续看。

几个契约值得记住：

- **一个 host 一个进程**：endpoint、token、状态文件与单实例锁都由 `--dir`／`$PIGO_HOME` 决定；状态目录是 `0700`，POSIX 上 socket 与 token 是 `0600`，Windows 上管道和 token 文件都只授权当前用户（DACL）。`listen` 前先拿 OS 建议锁（`server.lock`），两个进程同时启动也只会有一个 host；崩溃留下的锁文件不带锁，下一次 `serve` 直接接手。`--dir` 让测试与多实例互不干扰。
- **本地传输按平台选择，协议是 v2（JSON-RPC 2.0 NDJSON）**：两端说的都是同一套控制协议，`internal/hostpath` 只负责把它落到具体传输上。`hello` 协商版本 2 并创建/续租一个**连接租约**（lease）：本地 socket 的租约与连接同生命周期，空闲不会过期，连接断开即释放（HTTP 传输的租约是 TTL 的，见下面的 HTTP + SSE 小节）。请求按 `id` 关联，批量请求按序执行并返回一个数组；未知方法回 `-32601` 且不断开连接；每行有 32 MiB 上限。Windows 的管道名是状态目录的哈希（管道命名空间任何本地用户都能枚举，明文路径会泄露目录布局），因此 Windows 上状态目录里只有 `server.token`、`server.json`、`server.lock` 等文件，没有 socket 文件；崩溃也不会留下可清理的残余，下一次 `serve` 直接重新绑定。客户端连接后还会校验管道 owner 必须是当前用户，其他人抢先占用同名管道也拿不到 token。
- **协议版本不混跑**：v1 客户端 `hello` 到 v2 服务端会收到 `ERR_VERSION_UNSUPPORTED (1012)` 并被断开；v2 客户端遇到仍在运行的 v1 host 会提示「host speaks protocol v1; restart pigo serve or upgrade pigo」，`pigo serve status` / `stop` 对 v1 host 也给出同一提示而不是误报为陈旧或不存在。**升级后需要重启正在运行的 host 守护进程。**
- **会话所有权与可见性**：会话属于创建它的**租约**（本地即连接）；`session.list` 只返回本租约可见的会话——自己拥有或正在观察的、无属主的，以及磁盘上可恢复的持久化摘要，别人拥有的会话既不列出也不能驱动，所以两个 UI 同时 attach 不会互相打断。
- **权限问题由客户端回答**：目录不受信任时，host 通过反向请求 `permission.request` 把工具确认发给会话属主的控制流，`attach` 就地转成 `[y]es / [a]lways / [N]o` 提问（`y` 允许一次，`a` 本会话后续放行，其余一律拒绝）。**没有答案就是拒绝**——客户端断开、超时或输入为空都不会放行副作用工具。`always` 只授权当前会话，不会扩散到其它连接或同目录的其它会话。`--permission-timeout` 控制等待时限：`0` 用协议默认 60s，负数表示等到客户端回答或该轮被取消，正数为显式上限；`--ask-timeout` 控制 `question` 工具的 `ask.request`：`0` 用默认 300s，负数不设超时。`pigo serve --approve` 只对本地 socket 会话生效（经会话的 `Spec.Approve`），**不再**写入共享信任存储，也不影响其它连接或后续 owner。
- **切模型不换会话**：`session.setModel` 在会话内把模型切到另一个模型（或裸 provider 名），工具、memory、MCP、hook 与对话全部保留，只替换每轮使用的 model/provider/stream 与**按新模型重算的压缩计划**（窗口、输入预算、触发点）。turn 运行中切换会被记为 **pending**，下一轮生效；维护操作（compact / rebuild / reload / fetch 等）期间返回 `ERR_BUSY`——那一轮已经按旧模型的预算决定了要不要压缩，中途换模型会让"谁在回答"和"按谁的窗口压缩"对不上。结果里带回的预算和快照是 host 侧算好的权威值，客户端不该自己重算：`[checkpoint]`/`[compaction]`、per-model `compact_at` 和策略命令都在 host 的分层配置里。`hostclient.Client.SetModel` 是这条方法的客户端入口（`pigo attach` 目前仍只有 `/sessions` / `/exit`，尚未接上它）。
- **host 拥有 turn**：客户端断开不会中断正在跑的轮次；`session.prompt` 立即返回 `started` 或 `queued`（运行中的第二次 prompt 会排队，而不是报 busy），输出以带 `epoch` + 递增 `seq` 的事件流送达，`done` 结束一轮。运行中可通过 `session.resume` 以只读观察者身份重连并续传事件，轮次结束后再次 resume 接管为属主；回放窗口有界，慢消费者只摘除该会话的订阅并收到 `resync.required`（连接和同连接其它会话不受影响），`eventsTruncated` 在增量回放被淘汰时置位（完整重建返回 history 时仅作诊断）。`attach` 自动完成观察→接管。
- **断开是一次同步交接，不是和 EOF 赛跑**：`hostclient.Client.Close` 先发 `client.detach` 并等回包（上限 1 秒）再关 socket；服务端在回包前已经释放本连接租约拥有的会话（running 的轮次不取消）、只读观察、未决反向请求与订阅，所以紧接着用另一条连接 `session.resume` 同一个会话不会撞上 `ERR_FORBIDDEN`（旧连接 EOF 还没被读循环处理）。与 v1 不同，v2 里 detach 之后**连接和租约仍然有效**：同一连接可以再次 `session.create`/`session.resume`，重复 detach 是幂等空操作；连接 EOF 也会释放租约并同样不取消运行中的轮次。
- **取消是一轮正常的结局，不是故障**：`session.cancel`（`attach` 里的 Ctrl-C）返回 `{cancelled, running, operation, runId}`，被取消的 run 以 `done.error = ERR_CANCELLED (1015)` 结束，已经流式输出的文字留在结果里、也写进磁盘上的历史，客户端据此渲染中止提示而不是报错。还没产出任何文字就被取消时，同样补一条 `aborted` 的空轮次，否则 resume 会停在一句没人回答的提问上。取消后会话照常可用。
- **工具交互走无序号控制通道**：交互式工具（终端 / 表单等）通过 `tool.attach {sessionId, callId}` 附着到活调用，返回 `attachmentId`；之后的 `tool.view` 只保留最新一帧（`viewSeq` 单调、允许跳跃）并走无序号 control 通知，**不进事件序号 / 回放环**；`tool.input` 按 `inputSeq` 幂等并受每附件上限约束（重复同参返回 `duplicate:true`，同序号不同参回 `ERR_CONFLICT`）；`tool.detach` 对未知附件幂等。`tool.closed` 总是在有序的 `tool.end` **之前**发出（调用结束、detach、close、lease 释放、订阅替换/溢出都会触发）。`tools.attach` 能力只授予 owner token 与本地 socket 控制连接，observer token 拿不到（调用返回 `ERR_FORBIDDEN`，所以观察者永远打不开工具面板）。未授予该能力时，TUI 远程模式只渲染 `Text` 与 `tool.end`。
- **子 agent 完整转录按需拉取**：`session.subagentTranscript` 是 v2 只读方法（可选能力 `agenthost.SubAgentTranscriptHost`，**不改 `Host` 的 36 方法冻结面、不新增 capability 字符串**），只在预览抽屉/全屏查看器打开时调用，不进事件流或回放环。它按块做增量（请求带 `rev`、`instance` 和有界 `known` ≤16 块版本）或按不可变快照 `cursor` 分页（需要多页时一律升级为 pinned 全量快照，客户端收齐末页才提交；每页预算按返回 snapshot 的精确 JSON 字节测量并做整帧 `maxFrameBytes` 检查），支持 `watchId`/`pin`/`pinSeq` 与 `release` 来在查看期间保留服务端快照。授权与 `session.history` 相同——owner，或持显式 `history` 能力的 observer（`--http-observer-history`）；旧 host 对该方法回 `ERR_UNSUPPORTED`，TUI 一次性探测并显示固定降级提示。
- **动态签发 token（`host.issueToken`）**：owner token 或本地 socket 控制连接可以调用 `host.issueToken {role, capabilities, sessionIds?, ttlMs?}` 铸出一个**新 principal + 新 lease** 的 Bearer token（返回 `{token, expiresAt}`）。授予能力 = 请求能力 ∩ 调用者已授予能力，角色不得越权（observer 永远拿不到 owner），`sessionIds` 只能覆盖调用者可访问的会话；`ttlMs` 按 manager 上限（默认 24h）夹住，缺省 10m。注册表只存 token 的 SHA-256 摘要，token 值只出现在成功响应里，**不写日志、不进事件、不出现在 `host.status` / `GET /v2/host` / schema 里**；HTTP 传输先用静态 token 鉴权，未命中再问动态注册表。
- **host 组装真实 run**：`pigo serve` 接受与普通运行相同的 `-m/--provider/--base-url/-n/--allowed-tools/--system-prompt` 等参数，`run.SetupEnvIn` 以会话的 cwd 为根装配工具与系统提示词，因此同一个 host 可以服务不同目录下的会话。hook 也是同一套：host 会话会触发与 REPL / TUI / `-p` 完全相同的 9 个 hook 点（含 `SessionStart`、`UserPromptSubmit`、`SessionEnd`、`PreCompact`），不存在"守护进程里少了几个事件"的情况。

**HTTP + SSE 传输（`--http`，默认关闭）**

除了本地 socket / 命名管道，host 还可以用一条**显式开启**的 HTTP 端点说话：`POST /v2/rpc` 承载与本地完全相同的 JSON-RPC 2.0 消息，`GET /v2/events` 用 SSE 推送同一份事件流（本机的 `pigo attach` 也能直接走它）。**默认不监听任何端口**——不传 `--http` 就只有本地 endpoint。

```bash
# 启用 HTTP + SSE：默认只绑 loopback；端口写 0 由内核挑一个空闲端口
pigo serve --http 127.0.0.1:0        # 启动行: pigo HTTP endpoint: http://127.0.0.1:<port> (owner token file: …; observer token file: …)
pigo serve --http 127.0.0.1:8787
pigo serve status                    # pid …, socket /path/server.sock, http http://127.0.0.1:8787

# 客户端走 HTTP：不带值读 server.json 的 http 块，也可直接给 URL
pigo attach --http
pigo attach --http http://127.0.0.1:8787
pigo attach --http --token-file ~/.pigo/http.observer.token   # 只读 observer
pigo attach --http --list
```

**启用与绑定**：

- `--http <addr>` 是唯一开关。生效地址（端口写 `0` 时是内核分配的真实端口）写进 `server.json` 的 `http:{addr, scheme, tls}` 块；启动行打印 `pigo HTTP endpoint: <scheme>://<addr> (owner token file: …; observer token file: …)`，`pigo serve status` 在 socket 之后多一段 `, http <scheme>://<addr>`。`--daemon` 的父进程只重复地址（`pigo HTTP endpoint: http://<addr>`），含 token 文件路径的那一行在 `server.log` 里。
- **默认只绑 loopback**（`127.0.0.0/8`、`::1`、`localhost`；空 host 的 `:8787` 也按 `127.0.0.1:8787` 处理，不会顺手绑全网卡）。非 loopback 地址必须**同时**给 `--http-allow-remote` 与 TLS（`--http-tls-cert` + `--http-tls-key`），少一个就直接启动失败并说明缺什么——**明文远程永远被拒绝**。`--http-tls-cert`/`--http-tls-key` 必须成对出现，证书加载失败同样终止启动。

**token**：

- owner token 写在状态目录 `http.token`（POSIX `0600`，Windows 仅当前用户 DACL；≥256 bit 随机，每次启动生成），默认角色 `owner`。`--http-token-file <path>` 改用你既有的文件（同样必须只对当前用户可读）；`--http-token-role observer` 把**主 token** 降级成只读 observer（单 token 只读部署）。
- observer token 写在 `http.observer.token`（同样 `0600`，每次启动生成；`--http-observer-token-file` 改用既有文件），角色固定 `observer`。`--http-observer-history` 额外授予它 `session.history`——`session.view` 仍然 owner-only。
- **token 就是 principal**：不同 token 是不同 principal；同一个 token 下不同 lease 仍是不同客户端（每个浏览器 tab / 进程各自 `hello` 拿自己的 lease）。owner 与 observer 请用不同 token。
- 启动日志与 `pigo serve status` **只打印 token 文件路径，从不打印 token 值**（也没有任何打印 token 的 flag）；脚本需要 token 就直接读那个 `0600` 文件。**永远不要把长期 token 放进 URL**（浏览器走 SSE 用短时 ticket，见下）。
- token 文件必须只对当前用户可读（POSIX：普通文件、属主是当前用户、group/other 无任何权限；Windows：owner 是当前用户且 DACL 不授其它用户），否则启动拒绝，错误里只有路径、没有内容。`pigo serve stop` 与干净退出会连同 host 生成的 `http.token`、`http.observer.token` 一起清掉；**`--http-token-file` / `--http-observer-token-file` 指定的既有文件不归 host 管，不会被删——即使它恰好就在状态目录里**（清理只删 host 自己生成的那些文件）。

**lease：HTTP 上是 TTL，不是连接**：

- 本地 socket 的 lease 与连接同生命周期（空闲不过期，断连即释放）。HTTP 没有连接可绑：`hello` **创建或续租**一个 lease（`X-Pigo-Lease` 头优先于 `params.leaseId`；`params.token` 若给了必须等于 Bearer 凭据，否则 `401`），租约是**滑动 TTL**，默认 60s（`--lease-ttl`）。
- 后续 `session.*` 必须带有效 lease（`X-Pigo-Lease`，或 `params.leaseId`）；缺失/过期/属于别的 principal 时回 **JSON-RPC 应用错误 `ERR_LEASE_EXPIRED (1018)`，HTTP 状态仍是 200**——它不是认证失败，`401` 只表示 token 有问题。`host.status` 与 `GET /v2/host` 不需要 lease；`client.detach` 提前释放（lease 本身仍有效，可以再 create / resume）。
- 每个合法 RPC、每次签发 ticket、每次打开 SSE 流，以及**服务端成功写出的 SSE 心跳/事件**都会续租；写阻塞或写失败（每帧 15s 写超时）按**断流**处理——不续租，订阅进入重连宽限（`--reconnect-grace`，默认 30s）。所以半开连接最多占用到 lease TTL + 单帧写超时 + 宽限。
- lease 过期与 `client.detach` 走同一套释放：交出该 lease 名下的会话属主（会话变成无主、**运行中的 turn 不取消**）、移除观察者、清空/失败未决的 permission 与 ask、移除该 lease 的全部订阅；会话本身留着（可被其它 lease `resume` 接管，或在 `--session-idle-ttl`，默认 5m，之后被回收）。

**端点**（`/v1/*` 与任何未知路径一律 `404`，不泄露路由表）：

| 端点 | 认证 | 说明 |
|------|------|------|
| `POST /v2/rpc` | Bearer + `Content-Type: application/json`（`application/json-rpc` 也接受） | 与本地完全相同的 JSON-RPC 2.0：单请求、批量（仅请求，≤64）、或对反向请求的**纯响应**（一律 `204`，重复/迟到/未知同样 `204`）。`session.*` 还需 `X-Pigo-Lease`。所有 JSON-RPC 应用错误都是 **HTTP 200 + error 对象**；真正的 HTTP 层拒绝才用状态码：`401` 缺/错 token、`403` Host/Origin 被拒、`404` 未知路径、`405` 方法不对（带 `Allow`）、`413` 请求体超 32 MiB、`415` Content-Type 不对、`429` 触发限流/并发或 SSE 流上限（带 `Retry-After`，body 是 `ERR_BUSY (1003)`）、`503` 正在关停；非法 JSON body → `400` |
| `GET /v2/events?subscription=<id>` | Bearer **+ `X-Pigo-Lease`**（必须是订阅所属的那个 lease）**或** 短时 `ticket`（两者都有时 Bearer 优先） | SSE 事件流。`subscription` 必填（缺 → `400`）；`afterSeq` 查询参数一律 `400` 拒绝且不建流（回放起点属于 `session.resume`）。重连带 `Last-Event-ID: <epoch>:<seq>`：epoch 相同且 seq 在窗口内 → 从 `seq+1` 续传；否则先发 `stream.ready{eventsTruncated:true}` 再发 `resync.required` 并关闭，客户端应重新 `session.resume`。**只有有序号事件带 `id: <epoch>:<seq>`**；`stream.ready` / `resync.required` / `server.shutdown` 等控制帧与反向请求都没有 `id:`（因此浏览器的 `Last-Event-ID` 永远指向最后一条已交付的有序事件）。不发 `event:` 字段（类型在 `data` 的 JSON 里），流以 `retry: 2000` 开头，每 15s 发一条 `: ping` 保活；响应头带 `text/event-stream`、`Cache-Control: no-cache`、`X-Accel-Buffering: no`。同一订阅只允许一条活跃流：新连接接管，旧流收到 `resync.required` 后关闭 |
| `GET /v2/host` | Bearer，不需要 lease | 与 `host.status` 同样的字段（`{pid, build, startedAt, sessions, socket?, http?, daemon}`）外加 **principal 级** `capabilities`；lease 级的 `history.page` 绝不出现在这里，也没有 token / lease 明细 |
| `GET /v2/schema` | Bearer | 冻结的方法表 / JSON schema（可缓存） |
| `GET /healthz` | 无 | 恒返回 `ok`（纯文本）；不受 Host / Origin / 关停检查影响，也不含任何信息；非 GET → `405` |

**订阅与 ticket**：

- `session.create` / `session.resume`（`subscribe` 默认 true）在响应里给出 `subscriptionId`；订阅从那一刻起就把 `seq > replayTo` 的实时事件排进自己的有界队列，**SSE 打开前不丢**；`replay` 只在 RPC 响应里交付，SSE 不重发。订阅创建后必须在 `--sub-ttl`（默认 30s）内被 SSE 打开，否则移除（之后打开回 `410`）。
- 浏览器 `EventSource` 不能设请求头，所以要先签发 **event ticket**：`host.issueEventTicket {sessionId, subscriptionId, ttlMs?}`——已认证的 `POST /v2/rpc` + 有效 lease，且订阅必须属于该 lease（observer 也能为自己名下的订阅签发）。返回 `{ticket, expiresAt, sessionId, subscriptionId, role}`。
- ticket 是**短时**凭据：默认 10 分钟，`ttlMs` 超过 `--event-ticket-ttl`（默认也是 10m）时按上限夹住。它绑定 `(lease, session, subscription, role)`，**在过期或订阅被移除前可重复使用**；**不能**用于 `/v2/rpc`（`401`），不写日志、不出现在 `host.status` / `GET /v2/host` / `hello` 里。已经建立的 SSE 流**不会因为 ticket 过期而断开**。
- 原生 `EventSource` 只会重连同一个 URL，所以客户端契约是：监听 `onerror`，在 `readyState === CLOSED` 或临近 `expiresAt` 时重新 `host.issueEventTicket` 换新 ticket 并**新建**一个 `EventSource`（同一 `subscription`；若已超出重连宽限则改为重新 `session.resume`）。
- **只持 ticket 的客户端答不了反向请求**：permission 一律 fail-closed 拒绝、ask 直接报错（不悬挂），直到有能带 Bearer 的客户端（CLI / curl）来回答。想让浏览器驱动带副作用工具的会话，就得给浏览器 Bearer 能力，或用 `--http-deny-side-effects` 做只读部署。
- 状态码分得很死：ticket / Bearer 无效或过期 → `401`；凭据有效但 scope 不对（session / subscription / lease / role 不匹配，**包括根本不存在的 subscriptionId**，以免被用来探测别人订阅） → `403`；scope 对得上但订阅已经没了（被移除、首开窗口过期、重连宽限耗尽） → `410`。**Bearer 流必须带 `X-Pigo-Lease` 且等于订阅的 owner lease**——同一个 token 下的另一个 lease 也是不同客户端，会被 `403` 拒绝。被拒绝的 `Last-Event-ID` 续传在发完 `resync.required` 后同样进入重连宽限，客户端不回来就按宽限移除订阅。

**安全模型**（不启用 `--http` 时这些都不存在）：

- **Host 头必须匹配实际监听的地址与端口**（loopback 监听时接受 `localhost`、`127.x.x.x`、`[::1]` 别名；端口必须一致；Host 里没写端口时只有监听在默认端口才接受），否则 `403`——这是防 DNS rebinding 的一道闸。绑通配地址（`0.0.0.0` / `::`，只在 `--http-allow-remote` + TLS 下允许）时没有单一主机名可钉，接受**任意 Host 名但端口必须等于监听端口**。**`Origin: null` 一律 `403`**。同源（`scheme://host:port` 完全一致）放行且**不发任何 CORS 头**；跨源只有精确列在 `--http-cors-origins` 里才放行，此时才回 `Access-Control-Allow-Origin: <origin>` 与 `Vary: Origin`；默认配置下 CORS 响应头从不出现。`OPTIONS` 预检同样先过 Host / Origin 闸，回 `204`；**只有命中允许列表的跨源预检才带 CORS 能力头**（`Access-Control-Allow-Methods` / `-Headers`），同源或未配置允许列表时只有 `204`（不带 Origin 的 OPTIONS 不是预检 → `405`）。
- `--http-allow-remote` 一开就在启动输出里告警：它把端点暴露给其它主机，应当放在 TLS + 隧道或反向代理后面，永远不要明文。
- **`--approve` 只作用于本地 socket 会话**，和 `--http` 同时给会在启动输出里告警：HTTP 会话的 `Spec.Approve` 恒为 false，**从不预授信副作用工具**，而且 owner 变更（接管）时会话级授权（`always` 等）一律清空。
- **`--http-deny-side-effects`** 把 HTTP 会话变成只读：任何非 `read_only` 工具（含 `session` 与 `side_effect`）即使 owner 已批准也直接拒绝，`/sh` 一并封掉；无主的会话同样按这个开关判定（不会因为暂时没有 owner 就放宽）。observer 本来就不能调工具，不受影响。
- **`--http-invoke-allow <cmd,cmd>`** 是 `session.invoke` 的命令首 token 白名单（可重复、可逗号分隔）；**默认空 = 完全不授予 invoke**。`/trust` **永远不能**经 HTTP 调用。**`/sh` 需要两个开关同时满足**：`/sh` 在白名单里 **且** 开了 `--http-allow-shell`（且没有 `--http-deny-side-effects`）——单开 `--http-allow-shell` 不会让 `/sh` 变得可调。
- **`--http-allowed-cwds <dir,dir>`** 是 cwd 白名单：默认空 = 只允许 host 启动目录（显式给别的目录 → `ERR_FORBIDDEN`）。路径按真实路径判定（`EvalSymlinks` 解析符号链接与 `..`）；`session.create`、`session.resume`（无论 `owner` / `observer` / `auto` 哪种 mode）、`session.list` 全都要过这道校验。
- **observer token 不能写、不能控制**（prompt / cancel / close / compact / rebuild / reload / set* / invoke / 回答 ask 与 permission 都是 owner 专属），也**不能靠 `session.resume {mode:"owner"|"auto"}` 升级成 owner**（`ERR_FORBIDDEN`）；`session.view` / `session.report` 与默认情况下的 `session.history` 同样 owner-only。
- **远程 prompt 只接受内联 `content`**（图片 base64，有 MIME / 大小 / 张数上限）；wire 路径上的 `![...](path)` 与 `@image:path` 按**普通文本**处理，**不会去读 host 上的本地文件**；错误信息不回显路径。
- **限流与上限**：请求体/帧 32 MiB，批量 64；每个 lease 并发 SSE ≤4、每个 principal ≤16；每个 principal 并发 `/v2/rpc` ≤64；每个 principal 100 RPC/s（突发 200）——超限回 `429` + `Retry-After`（body 是 `ERR_BUSY (1003)`）。SSE 单帧写超时 15s，保活心跳 15s。长 RPC（compact / rebuild / reload / invoke）**没有**服务端写超时（读头 10s、读体 60s、空闲 120s），但反向代理可能提前切断。

**curl 走一遍**：

```bash
pigo serve --http 127.0.0.1:8787

# 存活探针（无需认证）
curl -s http://127.0.0.1:8787/healthz

# hello：创建/续租一个 lease（token 从 0600 文件读，别写进 URL）
curl -s -X POST http://127.0.0.1:8787/v2/rpc \
  -H "Authorization: Bearer $(cat ~/.pigo/http.token)" \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":"1","method":"hello","params":{"version":2,"client":"curl"}}'

# session.* 必须带 lease；漏带会得到 HTTP 200 + ERR_LEASE_EXPIRED (1018)
curl -s -X POST http://127.0.0.1:8787/v2/rpc \
  -H "Authorization: Bearer $(cat ~/.pigo/http.token)" \
  -H "X-Pigo-Lease: <leaseId>" \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":"2","method":"session.list","params":{}}'

# SSE 事件流（CLI / curl 可以直接用 Bearer；还必须带订阅所属的 lease）
curl -N "http://127.0.0.1:8787/v2/events?subscription=<subscriptionId>" \
  -H "Authorization: Bearer $(cat ~/.pigo/http.token)" \
  -H "X-Pigo-Lease: <leaseId>"

# 浏览器 / EventSource：先签发短时 ticket（需要 lease），再用 ?ticket= 建流
#   host.issueEventTicket {"sessionId":"<sid>","subscriptionId":"<subId>"}  → {"ticket":"…","expiresAt":"…"}
curl -N "http://127.0.0.1:8787/v2/events?subscription=<subscriptionId>&ticket=<ticket>"
```

**部署注意**：

- HTTP/1.1 浏览器对同一 origin 只有 ~6 条连接，而每条 SSE 流都长期占一条：**每个 `(lease, session)` 只开一条流**；多会话请上 HTTP/2、独立端口，或反向代理（并**关闭响应缓冲**、抬高读超时；至少识别 `X-Accel-Buffering: no`）。
- SSE 每帧有 15s 写超时、每 15s 一条 `: ping` 保活；中间代理的空闲超时/缓冲若比这更短，流会被切断（客户端会在 `--reconnect-grace` 内带 `Last-Event-ID` 自动重连）。
- 非 loopback 必须 TLS + `--http-allow-remote`；更推荐 **SSH 隧道 / tailscale**，而不是直接把端口开到网络上。
- 永远不要暴露 `/trust`（HTTP 根本不可达）与 `/sh`（要两个开关同时满足，默认关）。**owner token 等价于 host 的控制权**：`read` / `webfetch` 这类只读工具能读 host 上的文件、能访问网络，只读浏览请用 observer token，或配 `--http-deny-side-effects` 并叠加 OS 账号/沙箱隔离。
- `server.json` 的 `http` 块只含地址与 scheme，不含 token 或 lease；`pigo attach --http`（不带 URL）读的就是它。`http.addr` 是内核实际绑定的地址（通配绑定在 Linux 上通常写成 `[::]:<port>`），`hostclient` 会把它归一到 loopback（`0.0.0.0`→`127.0.0.1`、`::`→`::1`）再拨号。

**`serve` 的 HTTP 相关参数**（名称、默认值与 `pigo serve --help` 一致）：

- `--http <addr>`：启用 HTTP + SSE 传输（默认空 = 只服务本地 socket）；`127.0.0.1:0` 由内核选端口。
- `--http-allow-remote`：允许绑定非 loopback 地址；必须同时给 TLS（默认 false）。
- `--http-tls-cert` / `--http-tls-key`：TLS 证书 / 私钥文件，必须成对。
- `--http-invoke-allow <cmd,cmd>`：`session.invoke` 的命令白名单（可重复、可逗号分隔；默认空 = 不授予 invoke）；`/trust` 永不可达，`/sh` 还需 `--http-allow-shell`。
- `--http-allow-shell`：允许 `/sh`（只在 `/sh` 也在白名单里时有效；默认 false）。
- `--http-allowed-cwds <dir,dir>`：HTTP 会话可用的目录白名单（可重复、可逗号分隔；默认空 = 只允许 host 启动目录）。
- `--http-deny-side-effects`：HTTP 会话只读：`read_only` 之外的工具即使 owner 批准也拒绝（默认 false）。
- `--http-cors-origins <origin,origin>`：允许跨源调用的精确 origin（可重复、可逗号分隔；默认空 = 不允许任何跨源）。
- `--http-token-file <path>`：使用既有的 owner token 文件（必须 owner-only）；默认空 = 生成 `<dir>/http.token`。
- `--http-token-role owner|observer`：主 token 的角色，默认 `owner`（`observer` 用于单 token 只读部署）。
- `--http-observer-token-file <path>`：使用既有的 observer token 文件；默认空 = 生成 `<dir>/http.observer.token`。
- `--http-observer-history`：额外授予 observer `session.history`（`session.view` 仍 owner-only；默认 false）。
- `--lease-ttl`（默认 60s）：HTTP lease 的滑动 TTL。
- `--subagent-auto-idle`（默认 false）：服务端显式 opt-in，只对 Owner 在线的会话启用空闲子 Agent 报告自动运行（`agenthost.Spec.OwnerAttached/OwnerWake`）；未开启或 Owner 不在线时保持 Deferred。
- `--reconnect-grace`（默认 30s）：SSE 断流后保留多久等重连。
- `--session-idle-ttl`（默认 5m）：无主会话保留多久后回收。
- `--session-close-grace`（默认 15s）：一次 `session.close` 等会话收口的上限。
- `--sub-ttl`（默认 30s）：订阅创建后必须被 SSE 打开的首开窗口。
- `--event-ticket-ttl`（默认 10m）：SSE event ticket 的最大寿命。

`attach` 侧只有两个 HTTP 参数：`--http[=URL]`（不带值读 `server.json` 的 `http` 块，`--http http://host:port` 用该地址）与 `--token-file <path>`（Bearer token 文件，默认 `<dir>/http.token`）。客户端内部就是 `POST /v2/rpc` + `GET /v2/events`：`session.create` / `session.resume` 各开一个订阅流（Bearer 流总带 `X-Pigo-Lease`，与 RPC 同一 lease），断流在宽限内带 `Last-Event-ID` 自动重连，后台续租器在 TTL 到期前重新 `hello`，`resync.required` 转成重新 `session.resume`（绝不重发 prompt），`replaced` 通知是本连接自己造成的、直接忽略；行式界面与 socket 完全一致，`--list` 在 HTTP 上同样可用。远程 TUI（`pigo attach --tui`）走的是同一条连接与传输，见上一小节。

`serve` / `attach` 仍不取代 TUI：行式 `attach` 是本地与 HTTP 通用的最小客户端，HTTP + SSE 传输已经落地，Web UI / 浏览器客户端可以直接经它驱动 host；远程 TUI（`pigo attach --tui`）与 P7 的工具交互 wire、`host.issueToken` 均已落地，还剩 `-p --server` 没有。

一对多长稳可靠性验证使用 `go tool longstay`（不属于 `go test`）：真实 host 与 Windows 命名管道/Linux unix socket、mock LLM、客户端随时加入/退出/恢复、事件连续性校验和 JSONL 结果报告；可配置调用强度，覆盖真实 shell/后台任务、文件写入与编辑、图片、回环 webfetch、memory、todo、schedule 生命周期，以及 `task` 同步/异步子 Agent、批量结果回收、自动 follow-up、失败传播和独立 transcript；`-model-switch-every` 还会在 turn 之间反复切换会话模型，并用 mock 实际收到的请求证明新模型真的在作答、压缩计划也跟着换了窗口。用法见 [`e2e/longstay/README.md`](e2e/longstay/README.md)。

### 编辑器内 Agent（`pigo acp`）

`pigo acp` 是一个 **stdio 上的 ACP（Agent Client Protocol）v1 server**：编辑器（Zed、支持 ACP 的 Neovim 插件等）把 pigo 当作子进程拉起，通过 ndjson JSON-RPC 创建会话、流式接收文本/思考/工具调用、在需要时弹出权限与问题表单，并在结束时关闭会话。

```bash
pigo acp                 # 普通模式：default / plan 两个 mode
pigo acp --read-only     # 只提供 plan：side-effect 工具一律拒绝，且无法切回 default
pigo acp -m deepseek/deepseek-chat --provider deepseek   # 其余装配参数与普通运行一致
```

- **实现的方法**：`initialize`、`authenticate`、`session/new`、`session/load`、`session/resume`、`session/list`、`session/set_title`、`session/delete`、`session/close`、`session/prompt`、`session/set_mode`、`session/set_config_option`，加上通知 `session/cancel` / `$/cancel_request` 和出站调用 `session/update` / `session/request_permission` / `elicitation/create`。`initialize` 的 `agentCapabilities`（`loadSession: true`、`sessionCapabilities.{list,resume,close,delete,title}`、`promptCapabilities`、`mcpCapabilities`）与这里的方法集**已一致**；`session/options`、`session/fork`、`session/set_model`、`fs/*`、`terminal/*` 仍返回 `-32601`。
- **一对一会话映射**：每个 ACP 会话就是一个 `agenthost.Host`（会话循环、工具、权限门、hooks、MCP、记忆、子 agent、JSONL 持久化全部复用），磁盘仍是 `~/.pigo/sessions/<sessionId>.jsonl`，`sessionId` 就是 pigo 的会话 id。`session/new` 返回 `modes` 与 `configOptions`（`mode` / `model` / `thinking` 三个 select），`session/set_mode` 与 `session/set_config_option` 可在运行中切换（`thinking` 仅做 7 档枚举校验，是否支持某档由 provider 决定）。
- **权限**：宿主权限门需要人工确认时发 `session/request_permission`，固定三个选项 `allow_once` / `allow_always` / `reject_once`。`allow_always` 只授予**本会话**所有 side-effect 工具的免问权（不写 `trust.json`）；`--approve` 或目录已被信任时不会再弹权限；`plan` / `--read-only` 下 side-effect 工具直接拒绝而不询问。被拒绝或被策略阻止的工具调用以 `failed` 工具卡片出现。
- **问题工具**：`question` 批次转成一次 `elicitation/create`（`mode: "form"`）。只有客户端在 `initialize` 声明了 `clientCapabilities.elicitation.form` 才会转发；未声明时 `question` 得到一个普通工具错误（"this client does not support interactive questions (elicitation.form)"），agent 继续，不会卡住会话。
- **会话级串行与取消**：同一会话的 `session/prompt` 按到达顺序 FIFO 串行，排队由**适配器自己**维护（显式队列 + 读循环到达 ticket）。每次提交都带 `NoQueue`，host 自己的输入队列不参与——TUI 那套排队输入与 `/jobs` 之类的 host 侧排队语义在 ACP 会话里不存在。提交前先等 host 空闲（`!Busy && !Running && !ShellBusy && !Gate.Active && !Reload.InProgress`，最多 5 秒）；host 仍拒绝（`ErrBusy`）时按 `-32900` 失败，真被排进 host 队列就立刻撤回再按 `-32900` 失败（撤不回则 `-32603`），被塞进 reload 载荷按 host 契约违背处理（`-32603`），都不会让 prompt 悄悄排到别处。`session/cancel` 取消当前运行与所有排队 prompt，`$/cancel_request {requestId}` 只取消指定请求；取消正在等待的权限/问题请求时会对相应出站请求回发 best-effort `$/cancel_request`。权限/问题请求没有超时，由取消、`session/close` 与连接断开终结（全部 fail-closed）。
- **stdout 只走协议**：诊断走 `diag.Diagf`（默认静默，`PIGO_DEBUG=1` 写 stderr）。`--help` / `--version` 可用；`-p`、位置参数 prompt、`--resume`、`--continue`、`--list-sessions`、`--no-tui`、`--image`、`--cwd`、`--output-format`（非 `text` 值）、`--github-review`、`--github-webhook-*`、`--subagent-rpc`、`--dream` / `--dream-dry-run` 这些对 stdio server 无意义的参数（以及配置文件里的非 `text` `output_format`）会被拒绝，以退出码 2 结束，不会进入协议。
- **基线边界**：`tasks/spec-acp-osc.md` 工作流 A 的 A1 与 A2 方法均已实现，`initialize` 的能力声明与方法集已对齐；A3 与基线外仍不做——不桥接客户端 `fs/*` / `terminal/*`（工具仍在本地 cwd 内运行），不实现 `session/options`、`session/fork`、`session/set_model`、`additionalDirectories`、`systemPrompt` 与初始 `configOptions`，不投影 sub-agent 子会话，只有 stdio 传输（没有 ACP 的 HTTP/WebSocket），热重载在 ACP 会话中不可用。真实编辑器（Zed 等）的手工验收与真实 provider 联网 e2e 尚未做，验证来自自动化测试（`internal/acp/*_test.go` 的假 host 与真实 `agenthost` 端到端）与 `cmd/pigo/acpcmd_test.go`。
- **会话加载与恢复（`session/load` / `session/resume`）**：`session/load` 对**不活跃**（已落盘）的会话新建 host，在启动事件泵**之前**按会话消息顺序同步回放全部历史（逐条 `session/update`，见下条偏差），回放完再启动事件泵、置 `idle` 并返回 `modes`/`configOptions`（响应没有 `sessionId`）；对**还在内存里**的会话不重建 host，只在它真正空闲时（无排队/在跑 prompt，`!Busy && !Running && !ShellBusy && !Gate.Active && !Reload.InProgress`，且没有后台 sub-agent）回放：回放期间关掉 emit gate——事件泵继续消费 host 事件并把帧按序缓冲（不丢帧；超过 1024 帧时对产生帧的一方背压而不是丢弃），历史写完后按原顺序 flush；若回放期间已有新帧到达（说明 host 并非空闲、历史快照可能已含新消息），则先 flush 再返回 `-32900`，会话回到 `idle`，已写出的历史不回退，客户端可稍后重试。任何忙状态（`loading`/`replaying`/`closing`、非空闲 host、有排队 prompt）一律 `-32900` 且不改变会话状态。`session/resume` 与 `load` 共用参数校验与会话定位，但**不回放**历史；活跃会话上要求传入的 `mcpServers` 与建会话时的规范化快照一致——省略或空数组表示保持，非空且规范化后不一致返回 `-32602`。`load`/`resume` 的 `cwd` 必须与已存 header 的 `cwd` 相等（header 没有 `cwd` 的旧会话接受并采纳请求的 `cwd`）；`$/cancel_request` 取消进行中的 `load`/`resume` 会清理 host/占位并返回 `-32800`，`session/close` 也会中止进行中的回放（该次 `load` 同样得到 `-32800`）。
- **会话列表（`session/list`）**：把持久化 store 的会话与内存中的活跃会话合并（同 id 以活跃会话为准；尚未落盘的活跃会话 `updatedAt` 固定为创建时间 `createdAt`，`cwd` 用会话的 `cwd`），按 `updatedAt` 降序、`sessionId` 降序排序，支持 `cwd` 精确过滤（清理后的路径）和不透明 `cursor` 键游标分页，每页 50 条；`loading`/`replaying`/`closing` 的会话不列出（`idle`/`running` 列出），子会话不列出，`sessions` 永远是数组（可为空 `[]`）；非法 `cursor`/`cwd` 返回 `-32602`。列表只读，不阻塞运行中的会话。
- **会话标题（`session/set_title`）**：先规范化（去首尾空白、折叠内部空白、去控制字符、按 rune 截断到 200），空标题返回 `-32602`；活跃会话改内存标题并立即生效（尚未落盘的会话也能改名，文件不存在时写一个只含 header 的 seed 文件；下一次持久化会把它带进 header），已关闭/仅落盘的会话直接改 store；`updatedAt` 不变，不改生命周期状态，不阻塞运行中的 turn；`loading`/`replaying`/`closing` 返回 `-32900`，未知会话 `-32002` + `data.sessionId`，子会话 id `-32602`。
- **会话删除（`session/delete`）**：活跃会话先按 `session/close` 完成（取消在跑的 prompt、等 host 关闭），**成功后才**删除文件；仅落盘的会话直接删除；未知或已删除的 id **幂等成功**（`{}`）；`-32602` 只针对非法 id 与子会话 id；不级联子会话 transcript。close 失败时文件保留、会话停在 `closing`。
- **客户端 MCP 快照**：`session/new`/`load`/`resume` 收到客户端 `mcpServers` 时会在内存里保留一份规范化快照（transport 归一为 `stdio`/`http`/`sse`、`env`/`headers` 按 key 排序、`args` 保序、server 顺序忽略），只用于后续活跃 `load`/`resume` 的一致性校验；它**不写入**会话 JSONL——客户端 MCP 属于活的 ACP 会话，所以非活跃 `resume`/`load` 无法恢复上一次的客户端 server，只能按该请求重新给出（见下面的 MCP 章节）。
- **历史回放（`session/load`）的两处有意偏差**：回放按会话消息顺序逐条写出 `session/update`（`user_message_chunk` / `agent_thought_chunk` / `agent_message_chunk` / `tool_call` / `tool_call_update`），`messageId` 用稳定序号 `msg-<n>`，同一历史重复 load 得到同样的 id；历史里未闭合的工具卡片在回放结束时补一条 `failed` 更新（`interrupted…`），不会让客户端的卡片一直转。偏差一：`CompactionMessage`（压缩检查点）不回放为客户端 update——pigo 不声明 ACP 的 `session.compaction` 能力，pinned 的 schema 也只在客户端声明该能力时才回放 compaction update。偏差二：harness 注入的 user turn（`Origin` 为 `subagent_report` / `hook_guidance` / `goal_continuation`）**仍然**作为 `user_message_chunk` 回放（pinned 的 `session/load` 要求回放整段对话，省略会让后续 assistant 回复悬空），不额外伪造"用户"标记。

编辑器侧示例（Zed 的 `settings.json`）：

```json
{
  "agent_servers": {
    "pigo": {
      "command": "pigo",
      "args": ["acp"],
      "env": { "DEEPSEEK_API_KEY": "sk-..." }
    }
  }
}
```

### 终端集成（OSC 7501 / OSC 7577）

全屏 TUI 运行时，除了画帧之外还会按**终端状态协议**报告两件事：程序在干什么（**OSC 7501 Program Status**）和终端重启后怎么把这次会话重新拉起来（**OSC 7577 Program Resume**）。两者都是「终端支持就生效、不支持就直接忽略」的附加序列，并且全部由 Bubble Tea 渲染器发出——pigo 自己不写任何原始控制序列。`--no-tui`（行式 REPL）、`-p` / `--output-format` 机器模式与 `pigo acp` 完全不涉及它们，stdout/stderr 保持干净；TUI 状态栏、`/status` 等既有界面也不依赖它们。

**OSC 7501：程序状态。** 每帧只报一个状态，优先级固定（`title` / `message` 在线上是 base64 编码，终端解码后显示；记录 id 为空表示「根程序」）：

| 优先级 | 情况 | state | kind | message |
|---|---|---|---|---|
| 1 | 正在退出（用户主动退出：Ctrl+D、`/quit` 等） | `done` | — | `Session closed` |
| 2 | 权限面板等待确认 | `blocked` | `permission` | `Waiting for permission` |
| 3 | `question` 提问面板等待作答 | `blocked` | `question` | `Waiting for your answer` |
| 4 | 压缩门控等待用户处理（重试或退出，当前没有正在运行的压缩尝试） | `blocked` | — | `Compaction needs attention` |
| 5 | 正在跑：agent run、自动压缩、维护操作（重载/重建/MCP/拉取/`/new`·`/resume` 切换）、`/sh` 命令、后台 sub-agent | `working` | — | `Working` |
| 6 | 其他 | `idle` | — | `Ready` |

- 协议的记录**不会**在程序退出时自动清除，所以 `state=done` 一定在离开 alt-screen 之前发出——留在终端上的最后一条记录说的是「这个程序已经结束」，而不是一个早已不存在的 `working` / `blocked`。
- 状态与消息都是固定常量，**不含**你的 prompt、文件内容、执行的命令、路径或凭据（终端 chrome 上显示的摘要不该成为信息泄漏面）；`error` 状态当前不使用（run 失败后 TUI 仍可用、host 回到 idle）。
- 后台 sub-agent 是否在跑取自 UI 事件维护的面板计数，不逐帧深拷贝 host 的子任务快照，因此状态报告不会拖慢每一帧。
- 远程 TUI（`pigo attach --tui`）同样报告 OSC 7501。

**OSC 7577：恢复命令。** 终端（支持该协议的那些）可以把恢复命令存下来，终端重启后据此重新启动会话。pigo 只在**以下条件全部满足**时报告：

1. 这是**本地** TUI（`pigo` 交互式启动；`pigo attach --tui` 暂不注入恢复命令，只报告 OSC 7501——会话在远端 host 上，本地 cwd 也不是会话的 cwd）；
2. 当前会话**已经落盘**（至少完成过一轮、或已为该会话建立只含标题的 header 文件；后者恢复出来是空对话）；
3. host 有可用的 session id；
4. 当前帧不在退出流程里（见下面的生命周期）。

- **命令形式**：`<pigo 绝对路径> [安全启动参数...] --resume <sessionId>`，并带上启动目录（绝对 cwd）作为恢复目录；cwd 不是绝对路径时省略该字段，由终端自己挑目录。可执行路径优先取当前进程的 `os.Executable()` 绝对路径，取不到时回退为裸名 `pigo`。
- **安全启动参数（白名单重建，不是 `os.Args` 透传）**：只保留**有值**的 `--model`、`--provider`、`--base-url`、`--protocol`、`--thinking-level`、`--system-prompt`，可重复的 `--allowed-tools`、`--disallowed-tools`、`--append-system-prompt`、`--prompt-template`，以及为 true 的 `--no-tools`、`--no-skills`、`--no-prompt-templates`、`--approve`（`--model` 因 pflag 默认值 `openrouter/free` 且配置层可能覆盖，通常总会带上本次启动解析出的模型，恢复时以原会话模型为准；其余文本 flag 仅在有值时才出现）。**永远不会**进入恢复命令的有：`--api-key` / `-k`（凭据绝不进入 OSC 报告）、`--cwd` / `-C`（由恢复目录表达）、`-p` / `--print`、`--image`、`--output-format`、`--resume` / `--continue`（`--resume <id>` 由当前实时会话 id 追加，永远在末尾）、`--list-sessions`、`--no-tui`、`--github-*`、`--subagent-rpc`、`--dream*`、`--version`、`--credential`，以及配置层 `config.toml` 的 `prompts`（恢复时会重新读配置）。
- **`--api-key` 不恢复**：恢复命令不带环境变量，也不带密钥。如果你只通过 `--api-key` / `-k` 提供凭据，恢复出来的进程需要靠环境变量（如 `<PROVIDER>_API_KEY`）、`config.toml`、pigorc 或凭据文件（`--credential`）拿到 key——否则会在认证上失败。这是刻意的取舍：终端保存的恢复记录可能被别的程序读到，绝不能在里面放凭据。
- **参数卫生**：每个参数（flag 名和值）都必须是有效 UTF-8 且不含控制字符（含换行、制表、ESC）。不满足的那**一整对 flag 与值**会被丢弃（绝不会截断成半截值，否则恢复出一个不同参数的会话），`PIGO_DEBUG` 开启时写一行诊断（只记 flag 名、不记值）——这条诊断发生在 TUI 启动之前，走进程默认 `diag` 输出（即 stderr），未设置 `PIGO_DEBUG` 时完全静默。如果可执行路径本身无法被协议表示（既非绝对路径也非裸命令名，或含控制字符），整个恢复报告被禁用——等价于终端不支持。
- **尺寸上限**（x/ansi 行为，pigo 不静默截断）：参数超过 64 个、或报告序列超过 2048 字节时，渲染器会**先发 clear 再发报告**——终端若拒绝超限报告，旧命令已经被清掉，不会恢复成过期的命令。
- **会话切换**：`/new` 之后新会话首次落盘前不报告（旧记录被清除），落盘后换成新的 session id；`/resume`、`/fork` 同理——记录始终跟着当前会话走。

**退出、信号与生命周期**：

| 情形 | OSC 7501 | OSC 7577 |
|---|---|---|
| 用户主动退出（Ctrl+D、`/quit` 等） | 最后一帧 `done` | **清除**（clear）；滚动区仍照旧打印 `to resume this session: pigo --resume <id>` |
| `SIGTERM`（`kill`） | 最后一帧保持最后的值 | **保留**（Bubble Tea 把它转成正常退出，模型未进入退出流程） |
| `SIGHUP` / 终端窗口关闭 / 崩溃 | 无最后一帧 | **保留**最后一次记录，终端重启后可用 |
| `SIGINT` 且 stdin 不是 TTY、panic、`Program.Kill()`、外部 ctx 取消 | 不渲染最后一帧 | 不渲染最后一帧、也可能不冲刷渲染器 → 终端**可能留下过期记录**（终端行为决定）；pigo 不对这些路径额外写控制序列 |

恢复命令恢复的是**上一次已落盘的会话**：当前未完成 turn 里已经流式输出但尚未提交的内容不会出现在恢复后的会话中（持久化在 turn 结束时提交）。

**终端与 token**：支持 OSC 7577 的终端会设置环境变量 `OSC7577_TOKEN`，报告由渲染器用它做签名。这个变量只由终端设置、只由渲染层读取——pigo 的代码**不读取、不记录、不转发**它，也不会把它写进日志、会话或恢复参数。终端不支持这些协议时，序列被忽略，没有副作用。OSC 7511 未找到公开规范，基线不实现。

实现与测试位置：`internal/cli/tui/programstatus.go`（OSC 7501 状态映射）、`internal/cli/tui/programresume.go`（OSC 7577 记录构造与五条件）、`cmd/pigo/resumeargs.go`（白名单与参数卫生）；测试在 `internal/cli/tui/programstatus_test.go`、`programstatus_renderer_test.go`、`b1_programstatus_verify_test.go`（独立验证）、`programresume_test.go`、`programresume_renderer_test.go`、`b2_programresume_verify_test.go`、`b2_programresume_savefail_verify_test.go` 与 `cmd/pigo/resumeargs_test.go`、`b2_resumeargs_verify_test.go`（`b1_*`/`b2_*_verify_test.go` 为独立验证测试）；进程内长稳的 `soak_osc_test.go` 还在真实事件循环里逐帧校验两者。

### GitHub PR Review Webhook

```
export PIGO_GITHUB_WEBHOOK_SECRET="$(openssl rand -hex 32)"
pigo --github-review --github-webhook-repo roberChen/pigo
```

Opt-in 模式：GitHub webhook 收到 PR `ready_for_review` 事件后，自动创建一个**只读 review 会话**（仅 read/grep/find 工具，不能写文件、不能执行命令）并运行 review。部署前置条件：

- 监听地址默认 `127.0.0.1:3081`，端点是**纯 HTTP**，必须放在 TLS 反向代理或隧道（如 ngrok、cloudflared、Caddy）之后才能暴露公网；
- webhook secret 通过**环境变量名间接引用**（`--github-webhook-secret-env`），高熵值（`openssl rand -hex 32`），与 GitHub webhook 配置中的 secret 一致；
- 事件验签（HMAC-SHA256）、按 delivery id 去重防重放；只处理 `pull_request` 的 `ready_for_review` action，其余事件 202 忽略。

REPL 中的内置斜杠命令包括 `/model`、`/models`、`/skill`、`/mcp`、`/jobs`、`/sh`、`/think`、`/reload`、`/help`、`/compact`、`/fork`、`/clone`、`/new`、`/tree`、`/rewind`、`/export`、`/import`、`/resume`、`/copy`、`/session`、`/status`、`/perf`、`/exit` 等。`/new` 就地开始一个空会话（新 session id、清空上下文、重放 SessionStart hook），当前会话会先落盘，事后可用 `/resume` 或 `--resume` 回到它；工具、hooks、MCP 连接、记忆库等会话级设施保持不变，不需要重启 pigo。`/resume` 列出已存储的会话（时间、项目、模型与首条提问预览），TUI 下用 ↑/↓ 选中后 Enter 载入，REPL 下用 `/resume <n>` 序号或 `/resume <id>`（支持唯一前缀）；载入会就地切换当前会话并重放历史，无需重启。重放的是该会话**当前分支**：`/tree` 切分支、`/rewind` 回退后留下的旁支不会被重放，下一轮从当前叶子继续；若会话经历过上下文压缩，重放仍显示压缩前的完整历史并在压缩点标注，而模型上下文从最近的压缩检查点继续（被摘要的前缀不会重复发送），压缩也不会再删除磁盘上的旧对话。恢复会话（启动时 `--resume`／`/resume`，TUI 与 REPL 一致）还会继承该会话记录的**模型/提供商**（会话 header 的 `model`/`provider`）；如果该模型配置在当前环境中已失效（提供商被移除、协议冲突或解析失败），自动回落到当前生效的默认模型/提供商（启动时由参数/配置决定；会话内 `/resume` 则是当前正在使用的模型），而不是让恢复失败；之后的配置 reload 也会保留已恢复的模型，直到该模型再次失效。`--continue`、TUI 本地/远程 host 恢复与 ACP 的 `session/load`/`session/resume` 走同一套规则。恢复会话还会把该会话之前**键入过的提问**重新放回 ↑/↓ 历史输入列表，可以直接召回；列表取自当前分支的完整历史（包含已被压缩摘要掉的轮次），与重放的 transcript 一致，而不是只保留压缩检查点之后的上下文。`/jobs [running]` 一次列出当前所有后台工作（`bash` 后台命令与后台 sub-agent）：id、状态、耗时、命令行/任务描述，并给出读取与终止的调用示例（`bash_output` / `kill_bash` / `task_output`）；带 `running` 时只显示仍在运行的条目。`/sh <command>` 在**会话 shell** 上手工执行一条命令（与 bash 工具、hooks、pigorc 同一个环境），输出合并显示，失败时附带退出码；超过 2 分钟会被停止（像 Ctrl-C 一样，已执行的部分保留）——长任务仍应交给模型的 bash 工具并用 `run_in_background`。其中 `/think [off|minimal|low|medium|high|xhigh|max]` 可在运行时查看或切换推理强度（reasoning effort），空参展示当前级别，切换后自下一轮生效。`/rewind [n]` 是编辑回滚（对标 Claude Code 的 Esc-Esc）：空参列出各轮产生的还原点，`/rewind n` 会把 write/edit 工具改动的文件恢复到该轮之前的内容，并同时把对话回退到那一轮之前（暂不含 bash 改动的文件）。`/rewind tool [n]` 是更细粒度的回滚：空参列出当前对话里的每一次工具调用（名称、输出的首行，失败或已是占位符的会标注），`/rewind tool n` 只把第 n 次调用的输出替换成一段 **abnormal tool call** 占位文本（保留模型当时发来的参数，并说明输出为何不可用），对话从这次调用处分出新分支——发起该调用的 assistant 轮次保留，因此各方要求的“调用必有结果”配对不破，模型会被告知可以重新发起这次调用；它不需要文件快照、也不改动任何文件，被弃用的分支仍留在磁盘上，可用 `/tree` 回去。`/status` 一次性展示运行时模型配置、上下文占用与压缩、项目环境（信任 / 技能 / 插件）、凭据连通性，以及遥测数据（累计与最近一次 run 的轮次、工具耗时、上下文利用率）。

### 性能观测（`/perf`）

"输出怎么越来越慢" 通常不是模型的问题，而是**历史长度**的问题：每来一个流式增量，TUI 都要重排整个 transcript。为了能定位而不是猜，pigo 在热路径上无条件记录各阶段耗时（`internal/perf`，每次记录只是一次 map 查表加几个计数器，被测量的阶段本身都是毫秒级），随时用 `/perf` 查看：

- **阶段表**：`stream.ttft`（发出请求到第一个分片，含请求组装）、`stream.gap`（分片之间的停顿）、`stream.turn`（首个分片到 turn 结束，字节数即吞吐）、`drain.concat` / `drain.on_text`（delta 记账与交给前端的时间）、`tui.update` / `tui.view`（每帧 Update/View，帧预算的直接占用者）、`tui.reflow`（拆成 `tui.render_all` 与 `tui.viewport_set`；两者都应又小又平——每个 delta 只重排正在流式输出的那一段的新文本、只从该块起重新拼接行，窗口本身既不拷贝也不测量），`tui.block_render`（缓存未命中的 Markdown 渲染）、`tui.bridge.send_wait`（run goroutine 被 UI 反压阻塞的时间，直接说明"UI 跟不上流"）、`llm.build_request` / `context.estimate` / `session.append`（每轮一次、随历史线性增长的固定开销）。表里给出 calls / total / mean / p95 / max / bytes，并标出占测量时间最多的 hotspot。
- **怎么读**：`stream.*` 高 = provider 或网络；`tui.bridge.send_wait` 总量大 = UI 是瓶颈，模型早就发完了；只有 `context.estimate` / `session.append` 高而 `stream.*` 正常 = 每轮固定开销。`tui.reflow` 的 mean 本应与 `transcript.bytes` **无关**：若它随历史一起长，说明布局被整篇重算了（宽度变化、滚动条列的出现/消失，或某次让缓存失效的重载），而不是正常的每 delta 路径。命令末尾会附这段说明。
- **报告之外**：`/perf reset` 清零计数器（复现同一条慢提问前先清零，读数才干净）；`PIGO_PERF=1` 让每次 run 结束输出一行汇总（走诊断通道，不污染 `-p` / `stream-json` 的 stdout），`PIGO_PERF_LOG=<path>`（与 `PIGO_PERF` 一起设置时）把每轮完整报告作为一行 JSON 追加，方便在长稳或基准里逐轮 diff 而不必解析人类格式。

### TUI 显示与工具卡

- **回答期间可继续输入与排队**：agent 流式回答或执行工具时，输入框仍可编辑、粘贴和提交。普通消息进入 FIFO 队列，输入框上方显示待发送数量与消息预览；工具批次返回后会通过 steering 尽早注入下一轮，若当前回答直接结束，则在 run 结束前作为 follow-up 立即续跑。即使当前 run 正在等待后台子 Agent（`task` 的 `async` 模式）完成，排队的用户消息也会立刻结束这次等待并作为 follow-up 续跑，不会压在队列里等子 Agent 跑完。恰好赶在 run 收尾时提交的消息由 `runEnd` 兜底启动，不会丢失或另起并发 run。斜杠控制命令仍按各自的忙碌规则执行。
- **可点击的状态栏**：底栏**始终存在**（有子 agent 时也不让位），各块紧贴成一条连续色带（块与块之间没有分隔符、没有空隙，每一列都属于恰好一个块），每一块既是显示也是入口——`✱ 模型`、`✽ 思考等级`、`✧ 技能数`、`⚙ MCP`、`± 改动文件`、`◔ 上下文`、`◈ 子 agent`（仅在有运行中子 agent 时出现）点击后在状态栏正上方展开一个抽屉，再点同一块或按 `Esc` 收起，点另一块直接切换抽屉。抽屉的标题与当前行用**打开它的那一块的颜色**着色（模型抽屉紫、思考抽屉灰蓝、技能青、MCP 钢蓝、文件橄榄、上下文琥珀），标题行给操作提示，行首 `●` 标出当前值，行尾 `↵` 标出可点的行动行；标签与说明分成两列对齐，标题栏与每一行都按显示宽度（CJK 记两列）精确补齐到终端宽度，不会出现参差的右边缘或溢出。抽屉最多 10 行，更长的列表（模型目录有近百个）默认以当前项为中心，**并且可以用键盘和滚轮自己翻**：`↑`/`↓` 逐行、`PgUp`/`PgDn` 翻页、`Home`/`End` 跳到首尾，鼠标滚轮在抽屉或底栏上滚的是抽屉、在别处仍滚转录；手动滚动后窗口就停在用户看的位置（不再被当前项拽回去），标题右侧显示 `(3-12/95)`，关掉抽屉再打开又回到当前项。打开的块在栏上高亮，转录区自动让出这些行，状态栏始终留在最后一行。模型抽屉列出与 `/model` 弹层同一份目录，点一行等价于 `/model <id>`（同一条 `prompts.ApplyModelSwitch` 路径，立即生效并回报结果）；思考等级抽屉列出 `off…max`，点一行等价于 `/think <level>`；MCP 抽屉每行显示 `on · N tools` / `off`（连接失败带错误摘要），点一行立即连接或断开，走的是 `/mcp` 的同一条异步路径，抽屉保持打开方便连续切换；技能抽屉列出已加载技能（描述首行）并标出下一轮要携带的选择，改动文件抽屉列出每个路径与 `+42 −7`（未跟踪显示 `new`，二进制显示 `binary`）。`⎇ 分支` 块同时给 `⇡N` 领先提交数，`±` 块给文件数与所有已计行文件的增删总行数（`git diff --numstat`，二进制/未跟踪不计）。
- **常驻且实时的上下文用量块**：状态栏右侧的琥珀色 `◔` 块永远在，不会再等到第一次 run 结束才出现——尚无测量时显示 `◔ --`，有了数据后显示 `◔ 12,345 (9%)`。点击它展开**上下文详情抽屉**，把底栏放不下的解释补齐：`used` 当前占用与百分比（标题行同步重复一遍，抽屉永远在自己解释自己那块）、`window` 这一轮判断所依据的预算（模型不上报窗口时明确标注 `fallback`）、`remaining` 距离自动压缩还有多少 token（越过阈值时变黄，写成 `over the threshold by N tokens`，而不是继续显示一个还没到 100% 的百分比）、`threshold` 阈值本身及其来历（取 `[checkpoint] thresholds` 阶梯与"输入预算减去预留"两条线中较早的那条，默认是 80% 那档，所以写的是 `the 80% threshold ladder` 而不是让你自己去减）、`measured` 数字的来源拆解（provider 上报的 usage + 之后追加的部分 + 正在流式输出的部分，三者之和恒等于底栏那个数）、`compactions` 本会话已经折叠出的检查点数量与最近一次的 `95,000 → 18,000 tokens (threshold)`；最后一行是可点的 `compact` 动作（`summarize the history into a checkpoint now (click)`），即用户在抽屉里看见"还剩多少才压缩"时可以直接折叠一次，而不必去翻 `/compact` 这个名字——点击只是转调 `/compact`，不会另有一套实现；若当前配置根本没有上下文窗口（loop 也就不会自动压缩），抽屉直接写 `auto-compaction is off` 并隐去阈值，绝不给一个不会发生的压缩编造数字。它在整轮对话中连续更新：按下回车时就把提问计入，回答流式输出时随之增长，每个 turn 结束按 provider 上报的 usage 校正（无 usage 时按字符估算），压缩完成时立即回落到循环上报的压缩后 token 数（`compaction` 事件现在带有 `tokensAfter`），run 结束时再用遥测汇总对齐，`/rebuild`、`/resume`、`/new` 之后从新会话的上下文重新播种。切换模型会沿用已测量的 token 数、更换窗口预算。所有更新都走桥接事件里的副本值，绝不从 tea goroutine 读 pump goroutine 正在写的上下文，因此没有数据竞争。
- **用户输入有标记**：每条人类输入带 `▌ you` 侧栏，换行后每一行都保留侧栏，不会和模型输出混在一起；**超长输入（例如粘贴整个文件）完整展开显示**，不再截断为前若干行、也不再出现 `… N more lines` 提示——人自己刚输入的内容永远整段可见。
- **思考内容**：推理模型的思考流以暗色 `✻ thinking` 块显示在回答上方（增量重排：每次更新只处理新增的那一段，不重排整条思考），默认只显示**最新的 6 行**（`… N earlier lines · click to expand` 标注上面省略了多少行），流式输出时始终停在模型此刻的思路上，不会挤占回答；点击该块的任意一行即可展开整段思考（展开后最多 400 行，超出提示用 `/export` 取全文），再点一次收起。
- **工具卡按工具渲染**：`bash` 头部是命令、输出保留**开头与结尾**（中间省略，失败日志的结尾才是有用信息）；`read`/`write`/`edit` 头部是路径、只列 offset/limit 等额外参数、改动以彩色 diff 区块展示；`grep`/`find` 头部是 pattern；`webfetch`/`websearch` 是 url/query；`todo` 渲染成 `[x]/[~]/[ ]` 清单 + `1/3 completed`；**MCP 工具**只显示 `mcp server/tool`、单行参数摘要与结果预览，不再整段打印 JSON 与全文；未知/插件工具同样精简。
- **`task` 卡完整下发参数**：字面 `task` 工具卡在报告上方增加一个专用 dispatch 参数区，按固定键序（`mode, prompt, description, agent, model, provider, thinking_level, isolation, timeout, context_window, session_id, tools, system_prompt`，其余未知键按字典序）**完整列出本次调用实际存在的参数**：多行 `prompt`/`system_prompt` 逐行保留换行、空行与缩进，标量按卡片内宽换行，非字符串用紧凑 JSON 精确呈现；折叠与展开显示同一份参数，不套用普通参数区的行数/列宽预算。无法解析的参数 JSON 以 `args (unparsed)` 完整展示原始行。报告区仍沿用 Markdown 10/40 行预算（见下条），两者之间以分隔行隔开；命名子 agent（如 `researcher`）工具卡的渲染保持不变，`task_output` 也保持原样。
- **长内容限行**：除用户输入外，主 transcript 里每个区块都有行数预算，超出时以 `… N more lines · Ctrl+O` 标注（展开后仍有上限，可用 `/export` 取全文）。子 Agent（`task`）卡片的展开上限单独收紧到 40 行并提示去子 Agent 的会话里看完整报告——报告本身就是子 Agent 的整段对话，全倒进主会话会淹没你自己的提问。全屏子 agent 查看器（见下）不受这些预算限制。
- **状态栏子 agent 项与可切换的状态抽屉**：有运行中的子 agent 时，**常驻底部状态栏不会消失**，而是在栏上新增一个 `◈ N` 项（显示当前运行中子 agent 数量，0 个时不显示）。点击该项在状态栏**上方**展开子 agent 状态抽屉（再次点击或按 `Esc` 收起；打开其它状态栏抽屉会关闭它，反之亦然）；抽屉未打开时列表不占任何屏幕行，运行中的子 agent 仍在后台更新。抽屉内一行一个运行中的子 agent（按派发顺序稳定排列，最多 6 行，超出以 `… 还有 N 个运行中` 摘要行收尾且该行不可点；窄终端按 token → 耗时 → 活动 → 描述的顺序省略可选项而不拆 CJK/emoji），末尾显示 spinner 帧（后台子 agent 在跑也会推进），行格式形如 `⠋ 1/3 调研认证模块 · Editing internal/auth.go · 00:42 · ↓12,480`；选中或正在预览的行以 `❯` 和高亮标出。子 agent 结束即删掉对应行；最后一个运行中子 agent 移除后抽屉自动关闭、`◈ N` 项消失，状态栏逐字节回到从未出现子 agent 时的样子。全屏 composer（`Ctrl+E`）与阻塞面板期间常驻状态栏及已打开的抽屉照常绘制。进程隔离子 agent（`isolation:"process"`）不建状态行、不进注册表、不可查看；若某个配置面把未显式写明 isolation 的 task 解析成 process，5 秒启动宽限后按「未注册」降级，不会伪造转录。
- **子 agent 预览与全屏查看器**：打开子 agent 状态抽屉后，点击状态行（再点同一行关闭、点另一行切换）或用 `↑`/`↓` 选中后按 `Enter`，在状态抽屉上方打开**预览抽屉**（头部 `子 agent i/total · 描述 · 活动 · 耗时 · ↓tokens · [运行中|加载中…|已结束]`，正文从上往下渲染前若干行，提示行给 `… 还有 N 块 · Enter 全屏 · ↑/↓ 切换 · Esc 关闭`；预览打开时 `↑`/`↓` 在存活子 agent 间切换，`Enter` 或点击预览任意位置进入全屏，`Esc` 关闭预览并返回输入框；输入框有草稿时 `↑`/`↓`/`Enter` 仍归编辑，仅 `Esc` 关闭预览；composer 全屏时预览不抢任何键）。全屏查看器占满整屏，`Esc` 在目标存活时退回预览、目标已结束时直接退出，`Tab`/`Shift+Tab` 在存活子 agent 间循环，`↑`/`↓`/`PgUp`/`PgDn`/`Home`/`End`/滚轮滚动（滚轮 3 行），`End` 恢复尾部跟随、向上滚则暂停跟随，footer 显示键位、跟随状态、行号范围与最终拉取/错误状态；`Ctrl+C`/`Ctrl+D` 保持全局语义，其它可打印键被吞掉而不写入输入框，进入时自动退出 composer 全屏。ask/权限/压缩/选择器/菜单/工具面板等阻塞层出现时查看器挂起（不绘制不取键、底部区域照常），阻塞层结束后自动恢复。**完整内容**：全屏用与主 agent 相同的块样式（用户输入、thinking、正文 Markdown、工具卡、diff、todo、compaction 检查点、图片占位），但解除主 transcript 的所有行数/参数/省略预算——不截断参数、不限制 thinking/报告/todo/diff/view 行数、Markdown 完整渲染；失去内容时如实标注 `[内容未保留：…]`（`omitted`）或「实时预览已截断（落定后显示完整内容）」（`LiveCapped`），不假造内容。已结束子 agent 只在结束当下全屏打开时做最后一次最终拉取并冻结（预览自动关闭）；**退出全屏或关闭预览后不再提供已结束子 agent 的重开入口**。旧 host 不支持 `session.subagentTranscript` 时一次性探测并显示固定降级提示，状态抽屉仍照常显示。后端与内存：每个 live 子 agent 的完整块驻留上限 `min(32 MiB, 128 MiB/n)`，超出的已落定块溢出到会话 spool（每会话 256 MiB 配额、其中 64 MiB 留给 retired 与分页快照；spool 不可用或超限诚实标记 `omitted`）并可完整读回，活跃块实时预览另有 2 MiB 前缀上限（落定后的权威内容替换并清除该标志）；TUI 侧每个被查看目标的正文存储有 8 MiB RAM + 32 MiB 临时文件溢出预算、单块上限 8 MiB，最多保留 4 个 view 加至多 1 个分页 pending（合计磁盘 ≤ 160 MiB，超限按 LRU 淘汰），行缓存每 view ≤ 8192 行/每块 ≤ 2048 行、大块按 16 KiB 源字节分段渲染，全屏只保留视口附近 ≤ `3×viewport+2` 行；临时文件创建为 0600，关闭预览/退出全屏/切换目标/退出时释放并删除。
- **展开即完整入参**：展开一张工具卡时，会把它收到的参数完整列出——每个键都在（包括头部那行已被截断/压平的 `command`、`path`、`prompt` 等），值不再按折叠时的列数截断，多行脚本与文件内容保留换行；MCP 卡也会从一行 JSON 摘要展开成逐键列出。参数超过 400 行时仍以 `… N more argument lines (see /export)` 收尾，避免一次写入巨型文件把整帧拖慢。
- **手动选择与展开**：点击任意历史工具卡或思考块即可展开/收起（按住拖动仍是文本选择）；`Alt+↑` / `Alt+↓` 在工具卡之间移动选择（选中卡片边框高亮），`Ctrl+O` 展开/收起选中卡片（未选中时作用于最新一张）；点击空白处取消选择。
- **`/skill` 弹层多选器 + 参数表单**：TUI 里输入不带参数的 `/skill` 会弹出可筛选的技能多选列表（最多 10 行、窗口内滚动，筛选行右侧显示 `(2/20)`；每行在描述后附带该技能正文声明的参数槽，如 `($1 $2)`）。按键：`↑`/`↓`（或 `Ctrl+P`/`Ctrl+N`）移动、`PgUp`/`PgDn` 整屏跳转、`Home`/`End` 首末行、`Space` 勾选/取消当前行（草稿，不立即生效）、任意可打印字符筛选（按 name/description，不区分大小写）、`Backspace` 删除筛选字符、`Enter` 进入**参数表单**、`Esc` 丢弃草稿（已提交的芯片不变）。表单按每个选中技能正文里的模板占位符生成字段：`$1`/`$2`… 按位置、`$@`/`$ARGUMENTS` 为整串参数、`${1:-default}` 预填默认值；没有占位符的技能得到一个可选的自由文本字段（内容追加到正文末尾）。表单按键：`Tab`/`↑`/`↓` 换字段、`←`/`→`/`Home`/`End` 在字段内移动光标、`Backspace`/`Delete` 编辑、`Enter` 把值落到输入框上方的 `⚡ skills: review(fix main)` 芯片条、`Esc` 退回多选列表（勾选和已输入的值都保留）。再次打开会以当前芯片（含参数）作为草稿。提交消息时，所有选中技能的正文以 `<skill name="…" args="…">` 块拼在提问前面，参数经与 REPL 相同的 `ExpandTemplate` 展开，随后芯片清空——**选择是一次性的**，不会影响下一轮。TUI 里 `/skill <name> [args]` 不再立即执行，而是选中该技能并打开已预填的表单；REPL/无头没有芯片状态，仍直接 `/skill <name> [args]` 单次调用。`/skill` 空参打印技能清单（含参数槽），`/skill clear`（TUI）清空芯片。
- **`/mcp` 弹层切换器**：TUI 里输入不带参数的 `/mcp` 会弹出服务器多选列表，每行显示 `on · N tools` / `off`（连接失败时附带错误摘要），排版与按键同 `/skill`。`Space` **立即**连接/断开该服务器：连接会拉起 stdio 子进程或完成 HTTP 握手，成功后其工具马上注册进执行器、下一轮即可调用；断开则注销并关闭连接，下一次工具列表只包含仍激活的服务器。切换在 tea loop 之外执行（连接可能阻塞），行上显示 `switching…`；`Enter`/`Esc` 关闭弹层。文本形式 `/mcp <server> [on|off]` 在 REPL 与 TUI 中都可用，`/mcp` 空参在 REPL 打印清单。
- **`/model` 弹层选择器**：TUI 里直接输入 `/model`（或 `/models`）会弹出可筛选的模型选择器，而不是打印一长串文本列表——光标默认停在当前模型上（标 `(current)`），可见列表最多 10 行，更长的目录在窗口内滚动，筛选行右侧的 `(12/95)` 显示当前位置。按键：`↑`/`↓`（或 `Ctrl+P`/`Ctrl+N`）逐行移动并在两端循环，`PgUp`/`PgDn` 整屏跳转（到边界即停），`Home`/`End` 跳到首行/末行，鼠标滚轮同样移动高亮；任意可打印字符追加为筛选词（按模型 id、provider、显示名匹配，不区分大小写），`Backspace` 删除筛选字符，`Enter` 切换到高亮模型，`Esc` / `Ctrl+C` 取消。选择走的是 `/model <id>` 完全相同的切换路径（`prompts.ApplyModelSwitch`），状态栏立即更新；`/model <id>`、`/models <provider>`、`/models fetch` 仍保持原有的文本行为。
- **两条有界队列（不会无限堆积）**：TUI 与 host 之间只有两条队列有界，容量都写死在代码里并各有理由。前端持有一条进程级的提问通道 `askCh`，容量 **4** 批（`askChanCap`，`internal/cli/tui/run.go`）——一次批量的 `question` 调用再加上另一个子 Agent 的一批问题都能塞进去，工具 goroutine 不会因为 UI 正忙而阻塞；这条通道不关闭，因为它归前端所有、与进程同寿。host 发往前端的会话帧队列 `txq` 上限 **256** 帧（`txQueueSoftLimit`，`internal/agenthost/host.go`）：超出之后每追加一帧就把相邻的 `QueueUpdate` 折叠成最新的一份（`compactQueueUpdates`），前端只需要最新的队列快照，旧快照是死重。这个 256 是**软上限**：`ReloadNotice` / `Notice` 这类帧既不合并也不丢弃，所以通知风暴仍会让队列变长（实际不会发生）；发布者因此从不阻塞在这条队列上。
- **命令面与 REPL 的区别**：TUI 的 `/help` 与命令补全只列出它真正能执行的命令——`/fork`、`/clone`、`/tree`、`/rewind`、`/export`、`/import`、`/copy`、`/dream`、`/goal`、`/btw` 这些只有行式 REPL 能跑的内置命令不再出现在列表里，在 TUI 中输入它们会得到 `unsupported in the TUI`（插件命令、用户模板等动态命令不受影响，照常列出与执行）；反过来 `/rebuild` 与 `/memory` 是 TUI 独有、共享注册表里没有的命令，由 TUI 自己补进这份列表。没有新增功能，只是「列出的命令都能用」。

### 全屏编辑（`Ctrl+E`，vim 模态）

输入框默认是普通的多行编辑器（`Enter` 发送、`Shift+Enter` 换行）。按 `Ctrl+E` 进入**全屏编辑**：编辑器占满状态栏以上的整个终端，适合写长 prompt、粘贴整篇文档、反复修改段落。全屏编辑**永远是 vim 模态**——这不是开关，也没有 `--vim` 参数；内联输入框则保持原有的普通编辑方式，不会让不熟悉 vim 的人误入 normal 模式。再按 `Ctrl+E` 退出并回到原来的内联布局，草稿与光标位置都不丢。

全屏编辑器底部常驻**快捷键提示条**（随模式变化，窄终端自动缩成一行），所以不需要记命令：

```
-- INSERT --  enter newline · esc normal mode · ctrl+e leave full screen
enter sends in the inline composer · ctrl+v paste image
-- NORMAL --  i a o insert · u undo · :q / ctrl+e leave full screen
h j k l w b e move · 0 ^ $ gg G jump · dd cc yy lines · x X del · p P paste · f t find
```

（这里的 `ctrl+v` 是输入框自身的粘贴图片键；提示条按当前宽度裁剪，放不下的部分以 `…` 结尾。）

- **INSERT（进入全屏时的默认模式）**：输入、粘贴与平时一致；`Enter` **换行**（和 vim 一样），不发送——写长文时按 Enter 起新段落是本能动作，绝不该把半截 prompt 发出去。`Esc` 进入 NORMAL，不会发送也不会退出。全屏时斜杠命令的自动补全弹层不显示（命令本身仍可正常输入并执行），把整屏留给正文。
- **NORMAL**：可打印字符不会插入正文，`Enter` 是命令键（先 `i`/`a`/`o` 回到 INSERT），`↑`/`↓` 是 `k`/`j` 而不是历史。
- **移动**：`h j k l`、`w b e`、`0 ^ $`、`gg G`、`f/t/F/T{char}`，均支持 `{count}` 前缀（`3w`、`2j`、`2G`）。
- **修改**：`x X`、`dd D`、`dw de d$ d0 dj dG dgg df/dt`、`cc C s S`、`r{char}`、`~`、`J`；`y` 系列同理，`p`/`P` 粘贴。
- **回到 INSERT**：`i a I A o O`、`c` 系列、`s`/`S`。
- **撤销**：`u`；一次 INSERT 会话（进入 INSERT 到 `Esc`）整体一步撤销。
- **发送**：全屏里**没有**发送键。按 `Ctrl+E`（或 NORMAL 下 `:q`）回到内联输入框，再按 `Enter` 发送——两次操作换来的是不会误发。草稿与光标位置全程保留。
- **退出全屏**：`Ctrl+E`（任何模式下都可用），NORMAL 下 `:q` 等价。
- **安全性**：NORMAL 下未映射的键被吞掉，不会破坏正文；中文/emoji 按 rune 移动。暂不支持可视模式（`v`）、宏（`q`）、寄存器前缀（`"a`）和 `/` 搜索（`/` 仍归斜杠菜单）。
- 只影响全屏 TUI；REPL（`--no-tui`）和无头模式没有这个概念。

在交互终端输入时，pigo 会用灰色文字提示最近匹配的输入或斜杠命令；
输入 `/model ` 时还会从最近使用的模型和内置模型目录中匹配。按 `Tab`
或右方向键接受当前提示；当有多个匹配时，按上/下方向键可在候选提示之间
循环选择上一个或下一个，继续输入则会实时缩小匹配范围。

---

## 作为 SDK 嵌入

除命令行外，pigo 也提供一个公共、可导入的 SDK 包，方便把编码智能体嵌入到你自己的 Go 程序中（issue [#554](https://github.com/roberChen/pigo/issues/554)）。

pigo 的实现代码全部位于 `internal/` 下，Go 禁止外部模块导入；`agent` 包是官方支持的接口层，所有导出类型都是 Go 基本类型（`string`、`[]string`、`bool`、`func`），因此你的代码不会依赖任何 pigo 内部类型。

```go
import "github.com/roberChen/pigo/agent"

sess, err := agent.New(
    agent.WithModel("claude-opus-4-8"),
    agent.WithAPIKey(os.Getenv("ANTHROPIC_API_KEY")),
)
if err != nil {
    log.Fatal(err)
}
defer sess.Close()

reply, err := sess.Prompt(context.Background(), "用一句话介绍什么是编码智能体")
fmt.Println(reply)
```

- **默认启用工具且自动执行**：会话默认拥有全部内置工具，并且不经确认即执行（等价于 CLI 的 `--approve`）。可用 `WithTools`（白名单）、`WithDisallowedTools`（黑名单，始终优先）或 `WithoutTools`（不启用工具）加以约束。
- **技能与记忆默认关闭**：保持嵌入式会话“隔离”，不读写本机共享状态，可用 `WithSkills` / `WithMemory` 开启。
- **多轮对话**：同一个 `Session` 会跨调用保留历史；`Reset` 可清空历史。`Session` 非并发安全。

完整的可运行示例（01~07：最小调用、流式输出、模型与推理强度、系统提示词、工具策略、多轮对话、自定义 Provider）见 [`examples/sdk/`](examples/sdk/)，API 文档见 `go doc github.com/roberChen/pigo/agent`。

---

## 系统提示词组装

系统提示词按三层顺序拼装（`internal/runtime/prompt.go`）：

1. **base 指令**：默认的 coding-assistant 提示词，可用 `--system-prompt` 整体替换。
2. **环境块**：工作目录、OS/架构、当前日期。
3. **`AGENTS.md` 注入**：从仓库根目录到当前工作目录，**由通用到具体**依次拼接——越靠近工作目录（越具体）的 `AGENTS.md` 排在越后，优先级更高。

`--append-system-prompt` 的内容追加在最后，按参数顺序排列；每个值若为存在的普通文件则读取文件内容，否则作为字面文本，空条目跳过。

### 提示词与固定开销的管控

每次请求都会重发系统提示词和全部工具声明，所以 pigo 把“每次请求都要付的固定开销”压到尽量小：

- **base 指令**只保留跨工具的行为准则（先 grep/find 再按 range 读、不重复读已读内容、不主动贴大段文件内容/diff/命令输出（用户明确要求除外）、回复简短、批量调用、把大范围探索交给 `task` 子 Agent、琐碎任务直接做），并集中写了一段 **Context discipline**，教模型自己节省上下文；工具机制细节留在各自工具描述里，不再在 base 里重复。
- **技能索引**默认是紧凑模式（每个技能一行：`name: 一句话摘要 (SKILL.md 路径)`，优先按首句、否则按词边界截到 ≤160 字节），而不是把完整 description 全部铺开；`[skills] index = "compact" | "names" | "full"` 可切换，`full` 逐字节恢复旧版 `<available_skills>` XML。模型匹配到技能后仍用 `read` 读取完整描述与正文（渐进式披露）。
- **工具结果**有分层的上限：`read` 2000 行 / 50 KiB（页脚给出实际停止位置与下一个 offset）、`grep`/`find`/`ls` 200 条（grep 单行最多 500 字节、长行截断标记）、`webfetch` 40 KiB、`bash` 30 KB，executor 层 100 KB 是最后兜底（各工具内层上限更严）。
- **提醒注入**把同一轮所有 provider（todo / goal / memory / hook）合并进**一条** `<system-reminder>`，共享一次前导，不再每个 provider 各带一份。

### 旧工具结果的请求视图折叠（microcompact）

接近压缩触发线（默认触发点的 75%，目标降到 50%）时，pigo 会先在**每次请求的拷贝里**把陈旧的大工具结果替换成一段占位符（工具名、原大小、tool call id、头部预览与找回方式；不含逐轮变化的年龄，避免破坏前缀缓存），而不是立刻做一次有损的全量摘要压缩：

- 只改写 `TransformContext` 产出的请求视图，持久化历史、会话 JSONL、压缩摘要输入都不变；原始 entry 可能仍在持久化 transcript 中：模型可尝试用 `session_log` 按占位符里的 tool call id 查找（best-effort，受 entry 大小与输出上限影响），否则重跑工具即可。
- 保护最近 6 条工具结果、错误结果、`question`/`task`/`task_output`/`todo` 的结果、读取 `SKILL.md`/`pigo://skills/` 的结果、小结果（< 8 KiB）、含图像/非文本块的结果，以及与子 Agent 交付账本关联的结果。
- 压缩触发估算使用同一份折叠后的视图，因此折叠能真正推迟/减少全量压缩；`[compaction] prune_tool_results = false` 可关闭。

---

## 上下文压缩与检查点

接近上下文窗口上限时，pigo 自动把较早的对话折叠成一个**检查点**（`/compact` 可手动触发，`/rebuild` 可手动按检查点重排上下文）。被折叠的前缀以一条 `compaction` 消息留在上下文里，后续每轮都按这条消息重放，不再重复发送原文。手动 `/compact` 与自动压缩走同一条路径（REPL 与 TUI 共用 `runtime.CompactContext`）：同样把摘要写成会话检查点（此后 `/rebuild` 或 `--resume` 直接复用它，而不是重新摘要一次）、同样把结果作为 `compaction` 事件交给 PreCompact hook（trigger 为 `manual`）、也同样沿用上下文里已有的检查点——多次压缩只滚动更新同一份摘要与用户指令区。TUI 里它在正文区留下与自动压缩完全相同的检查点块，并立即落盘（不必等下一轮结束）；有 run 正在进行时会被拒绝（此时消息列表归 pump goroutine 所有），历史短到没有可折叠的前缀时如实报告 `nothing to compact`。

**压缩是粘性的：失败不会退出这个状态。** 一次压缩没成功，上下文依然超预算，放行对话只会让下一轮再撞一次阈值——所以自动压缩与手动 `/compact` 都会重试，直到有一次成功（历史短到没有可折叠前缀的 `nothing to compact` 也算收束，重试改变不了它）。自动压缩在循环内部重试：每次失败都照常发出带 `ErrorMessage` 的 `CompactionEvent`（可观测性不变），同时带 `retrying: true` 与 1 起算的 `attempt`，然后按 250ms 起步、翻倍、上限 8s 的退避再试；等待绑定 run 的 context，所以中断 run 能立刻结束重试，并补发一条 `retrying: false` 的最终失败事件，前端因此不会卡在"正在压缩"上。手动 `/compact` 由 TUI 自己重试：失败后界面停在压缩态，spinner 位置换成一行 `compaction failed (attempt N): <原因> (context left unchanged · Enter retries · Esc quits)`，按 Enter（或再敲一次 `/compact`）就从头再来一遍——失败的那次没有写入任何东西，重试是从原始历史重新摘要，而不是接着半截结果往下写。自动压缩被 Esc/Ctrl+C 中断后也保留这个粘性状态，不会在下一条提问时绕过压缩直接继续对话。两次尝试之间仍可执行 `/status`、`/session`、`/memory`、`/perf`、`/help` 与 `/exit`／`/quit`；普通提问可以正常输入和提交，但只进入可见 FIFO，绝不触碰超预算上下文，直到压缩成功或明确 `nothing to compact` 后才自动续跑。**逃生口始终在**：`/exit`、`/quit`、`Ctrl+D` 永远可用，`Ctrl+C`／`Esc` 在有尝试在飞时先中止这次尝试（留在压缩态），没有尝试在飞时退出程序——摘要模型彻底不可用时也不会把人锁死。窄终端下那行提示优先保留"怎么退出去"，被截断的是失败原因正文。

检查点由两部分组成，各自解决不同的问题：

- **技术摘要**（`## Goal` … `## Files & Code Map` … `## Critical Context`）：模型对已做工作的叙述，用于让模型知道"做到哪了"。其中 `## Files & Code Map` 记的是**每个文件里有什么**而不是"动过它"：文件存在的目的、关键符号（函数/类型名）、正在改的那一块区域、只读来排除的文件也照记（"查过，不在这里"本身就是结论，否则下一轮还会去找）。harness 自己会在摘要末尾附上 `<read-files>` / `<modified-files>` 的裸路径清单，所以这一节不浪费行数重复路径，只写路径解释不了的东西。
- **用户指令区**（`## User Instructions`）：用户到底要求过什么。它分两半：
  - `### Standing instructions`——**滚动摘要**，由同一次摘要调用顺带产出，并把上一次检查点的这一半作为输入，因此逐轮累积、只增不减；模型漏写这一块时上一版会被原样保留，不会被抹掉。
  - `### Verbatim requests (this window)`——**本次被折叠窗口里用户的原话**，由代码直接提取、从不经过模型，因此"用户最近说了什么"永远逐字准确。

> 为什么要单独存一份：技术摘要是模型写的、有损的，每次重新压缩又会在更薄的输入上重写一遍。压缩几次之后，最初那句"不要动 `deploy/`"就会从摘要里消失。指令区把这条要求钉住。

**上一轮的技术发现怎么进检查点。** 摘要最容易丢的不是"做了什么"，而是"上一轮到底发现了什么"——某个写法为什么行不通、那条断言的真实报错、需要从哪个函数接着改、哪条命令带着哪些 flag 跑通了、某个符号究竟在哪个文件里。这些只存在于对话里、任何文件里都没有，丢了下一次就得重跑一遍同样的 read/grep，花掉同样的 token，还可能得出不同结论。pigo 用四处配合把它按住：

- **位置可寻。** 序列化窗口时，代码在**最后一条用户消息前**插一行 `--- most recent turn below ---`。模型不必猜"最近一轮"是哪段，一切以这行为界；窗口本身就是这一轮时不插入（没有可分隔的东西）。两套模板都在 `<analysis>` 段里说明这行含义，并要求分隔线之后全分辨率、之前按"它解释了最近的什么"压缩。
- **问对问题。** `## Critical Context` 的占位符不再是笼统的"任何数据/引用"，而是点名四类：最近一轮的非显然发现（踩到的坑、不变式、看起来正确却失败的原因、最后一次输出究竟证明了什么）、**带 flag 的原样命令**、**文件内可续写的位置**（路径 + 函数/符号/行区，而非只有文件名）、**环境事实**（语言/工具版本、工作目录、必须存在的服务或 fixture）。
- **命令能重跑。** 摘要里的命令必须是能照抄执行的形态，`go test ./internal/runtime/... -run TestLoop` 而不是"跑了 runtime 的测试"——改述过的命令等于没有。
- **发现不许被压缩掉。** 两套模板的 RULES 都写明：下一读者不该重新发现任何你已知的事，凡是要花一次读/一次 grep/一次命令才确立的事实都属于摘要；**长度不够时压缩行文，永远不压缩发现**，闲话和复述的工具输出才是该砍的行。同时要求"先给地图再讲故事"（`internal/cli/run/run.go 在 SetupEnv 里组建工具集` 胜过一段描述"工具是怎么建起来的"），以及**被排除的路线要和选中的路线一样写清楚**、连同排除方式（哪个 grep 没结果、哪个文件里没有这个符号、哪个调用会 panic）——没写下来的死路一定会再走一遍。更新模板另有两条：`## Files & Code Map` 与 `## Critical Context` 里的既有发现是**最后**才允许丢的，以及"不再是当前任务"不等于"不再相关"。

截断也按这个目标改过：工具结果超出 2000 字符时**保留首尾、丢中间**（panics 在第 1 行，`FAIL … exit status 1` 在最后一行，中间往往是噪声），且切点落在 rune 与行边界上，不会切出乱码或半行。

**只有人打的字才算指令。** 用户角色并不等于用户说的话——后台子 agent 的报告、`Stop` hook 驳回结束时喂回的指导语、`/goal` 自动续跑的提醒，都是 harness 注入的，都被 `agentcore.UserMessage.IsSynthetic` 排除；`/skill` 选中技能时附在提问前面的整份 `SKILL.md` 正文也会被剔除，只留用户自己写的那句。否则指令区会塞满脚手架文本，读起来像用户真的要求过。

**预算是硬的。** 单条原话上限 1000 字符（超出截断并标记 `…[truncated]`），整块 verbatim 上限约 6000 字符（约 1.5k token）。超预算时**最老的条目先退化**为开头 200 字符、再被丢弃——它们早已被滚动摘要吸收，原话的重要性最低；最新一轮要求则始终完整保留。指令区计入上下文占用统计（`compaction` 事件的 `tokensAfter` 与状态栏的用量块都包含它），因为它每一轮都要重发。

**指令区随检查点一起落盘。** `~/.pigo/memory/sessions/<id>/checkpoint.md` 的正文就是"技术摘要 + `## User Instructions` 区"，仍是可读、可 grep、可手改的普通 Markdown（不塞进 frontmatter）；读回时按同一套渲染反向解析。因此 `/resume`、`/rebuild`、`pigo --resume` 恢复出来的上下文同样带着指令区，导出（HTML / `dream` 蒸馏）与 transcript 里的压缩点标记也会显示 `user instructions preserved (…)`。旧的、没有这一区的检查点照常加载，当作纯摘要处理。

**前后数字怎么来的。** 压缩后的 `tokensAfter` 是**重建后那张消息表的实测值**（`compaction.EstimatePostCompactionTokens`：逐条估算求和），而不是沿用保留下来的那条 assistant 消息里的 provider usage。原因是 usage 记录的是"产生这条消息的那次请求"的大小，而被保留的尾部是在切点**之前**产生的，那次请求里还带着刚刚被折叠掉的整段前缀——照搬它就会把压缩前的大小再报一遍，让一次真实的压缩看起来像什么都没做（曾出现 `90,502 → 90,500 tokens`）。逐条估算则是此刻唯一诚实的读数：这些消息就是下一次请求要发出去的全部内容。它也会自我校正——下一轮回来的响应会按"已经带上检查点"的请求重新上报 usage，`EstimateContextTokens` 从此再优先使用那个数字。自动压缩、`/compact`、`/rebuild` 三条路径共用这一个度量。

**阈值落在哪：输入预算，不是公布的总窗口。** 自动压缩比较的是**模型能收多少输入**，而不是它公布的上下文总量。两者经常不是同一个数：不少网关把窗口写成"最大输入 + 最大输出"（DeepSeek 是典型），按总量取 80% 去压缩时，真正的输入早已越过上限，下一轮被硬拒——这不算"压得晚一点"，而是对话直接失败。所以：

- 输入预算 = 模型声明的输入上限（`max_input`）；没声明时，若窗口含义是"输入 + 输出"就按窗口算，否则用 pigo 内置模型表里的输入上限。`/status`、`/memory` 和 TUI 抽屉都会在同时存在两个数时把输入预算单列一行，说明它不是那个总窗口。
- 触发点是**两条线里较早的那条**：`[checkpoint] thresholds` 阶梯（默认 40%/60%/80%，取最后一档并不越过输入预算减预留）与 `[compaction] max_context` 绝对上限；模型级 `compact_at` 覆盖阶梯，但同样被真实输入上限钳住。
- 所有前端显示的都是**同一个解析结果**（共享的 `run.PlanCompaction`），因此 `/status`、`/memory`、TUI 抽屉和循环里真正比较的数字不可能互相矛盾；切换 `/model` 会重新解析，而不是沿用旧模型的窗口。
- 默认档位是 80%，所以 TUI 抽屉写成 `the 80% threshold ladder`；只有预留那条线更早时才会写 `窗口减去 N 的预留`。
- 阶梯之外还能挂一条**用户策略**（`[compaction] trigger` 或 `option compaction.trigger`）：一个 shell 命令，stdin 收到一份 JSON（上下文 token 数、输入预算、触发点、最近一次 usage，以及上游响应的状态码/头/原始负载尾部），stdout 回 `{"compact":true|false,"reason":"..."}`。它用来看懂网关自有口径（非标准 usage 字段、剩余配额头、响应体里的单请求预算）——只有用户知道怎么解释的东西。策略说"没意见"（`{"decide":false}`）、失败或超时，都由固定阈值继续决定：坏策略永远不会让一个已经超预算的上下文放弃压缩，从而把请求送去被拒。

- **摘要请求本身也不会撑爆预算。** 压缩要发出去的正是"即将被摘要的那段历史"，上下文一旦已经越过输入上限（恢复了一个换了小窗口模型的会话、粘贴了超大文件、某个工具结果比窗口还大），原样发出的摘要请求会同样被拒。因此摘要请求按 `输入预算 − 回复预留 − 固定提示词开销` 换算成字符预算，超出时**从最老的消息开始丢弃**并在正文里写明"更早的消息已因预算省略"，最新一轮完整保留（提示词本来就把权重压在这一轮）。
- **摘要输出超限也不会让会话永久卡死。** 第一次总结仍正常流式输出，不因客户端预算检查中途打断（只有 provider 硬上限 `StopReasonLength` 或 provider 异常会结束流）。若第一轮结果超限/为空，会把**全量 transcript 放在前面、第一轮结果放在最后**，用同一模型/provider 做**一次**重写；transcript 过长时只截断最早的非用户输入（保留真实用户输入并保持 tool 配对）。重写仍失败（超限、为空、格式不合法）则按章节优先级确定性地硬截断已有摘要并附带显式 marker/提示后安装；连可用摘要也没有时安装最小确定性检查点。完整原始历史仍在 session JSONL 中，后续可用会话历史工具找回。**不重试、不切换模型/provider**。若总结/重写遇到 provider 异常（网络、鉴权、限流、超时、流错误等），则直接中断当前 run，不硬截断、不安装检查点，并让 host/TUI 保持在等待重试的压缩模式（wire 上用 `retrying: true` 表示该状态，需用户显式 Enter/`/compact` 重试；取消仍是逃生舱）。

**pigo 内置的窗口与输入上限**（`internal/provider/limits.go`，2026-11 按各家官方文档核对；未列出的 id 回落到 Provider 默认值或保守的 128K）：

| Provider | 模型 | 窗口 | 输入上限 | 依据 |
|---|---|---|---|---|
| `deepseek` | `deepseek-flash`、`deepseek-v4-pro` | 1M | **616K** | 1M 总量 − 384K 最大输出 |
| `zai` | `glm-5.4`、`glm-5.3`、`glm-5.3-flash`、`glm-5.2` | 1M | 1M（输出另限 128K） | 官方模型页 |
| `zai` | `glm-5.1`、`glm-4.7` | 200K | 200K | 同上 |
| `kimi-coding` | `k3`、`k3.1-pro`、`kimi-for-coding` | 1,048,576 | 同窗口 | 计划 `/v1/models` 的 `context_length` |
| `kimi-coding` | `k3-256k`、`kimi-for-coding-highspeed` | 262,144 | 同窗口 | 同上 |
| `moonshotai` | `kimi-k3`、`kimi-k3.1-pro` | 1,048,576 | 同窗口 | 官方参数参考 |
| `moonshotai` | `kimi-k2.6`、`kimi-k2.7-code` | 262,144 | 同窗口 | 同上 |

DeepSeek 的 616K 不是猜的：官方只公布"输入 + 输出受上下文长度限制"和 `max_tokens` 最大 384K，所以输入上限取两者之差，保证"要一个满长度回答"的请求也不会越过 1M。GLM 的 1M 规则按 Provider 限定，聚合网关上的旧 GLM 仍按 200K 处理——高估窗口的代价是请求被硬拒，低估只是早一点压缩。

**压缩过程和结果都直接看得见。** 正在跑的压缩（自动或手动）把摘要模型产出的推理与正文作为**累计快照**流式送出（`CompactionProgressEvent`，每次带的是到目前为止的全文而非增量，方便任何前端直接替换渲染）；压缩结束时 `compaction` 事件除了 token 与消息计数，还带着这次写出的**检查点正文**（`Summary`）。三个前端据此把"模型此刻在写什么、最终又拿到了什么"摊开给你看，不必再去翻 `checkpoint.md`：

- TUI：压缩进行中，摘要的推理与正文在正文区**实时流式显示**——与普通回复同一套思考块/正文块渲染，推理在前、正文在后（即使 provider 先发正文也保持这个次序）；它们占独立的流式块，不会扰动正在进行的普通回复。每次新的尝试或任何收束（最终结果、重试失败、手动 `/compact` 完成、`/rebuild` 完成、run 结束）都会清掉这份过程输出：重试不会把失败的半截摘要拼进下一次，最终展示仍是下面那张检查点块。压缩点本身渲染成**无边框的上下文块**（与用户提问、思考块同一种排版），而不是一张工具卡片——检查点不是某次工具调用的输出，它本身就是此刻的对话内容，加框会让它读起来像旁边的日志条目。表头一行 `context compacted  40,000 → 6,000 tokens · summarized 9 · kept 2`，正文缩进在表头之下并**按 Markdown 渲染**（摘要是模型写的固定 Markdown 结构，`## Goal`、列表、命令块都以排版后的样子出现，与助手回复同一套渲染）；仍有行数预算，`Ctrl+O` 或点击展开；`/resume` 重放历史时也显示同一个块，`/rebuild` 成功后同样补一个指向它重排出的检查点，手动 `/compact` 完成后也补一个（压缩前是 `Compacting conversation…` 的固定 spinner 与实时摘要，结束后同一张块给出摘要正文）。压缩失败时同样是无边框块，但正文是失败原因，并注明上下文未改动；自动压缩遇到 provider 异常时以 `retrying: true` 保持等待重试的压缩状态并落一张失败卡；此时不会自动重试，用户按 Enter 或输入 `/compact` 才会显式重试，成功/取消/结构性失败才解除压缩状态。
- REPL：`Compacting conversation…` 之后打印 `compacted: 90000 → 12000 tokens, summarized 14 messages, kept 3`，其下缩进显示检查点正文（默认最多 30 行，超出提示剩余行数与文件位置）；压缩进行中则把摘要的推理（暗色）与正文（普通）按**新增后缀**流式打印——累计快照里已经打印过的前缀不会重复，新一次尝试从头开始；最终报告另起一行。`/compact`、`/rebuild`（无检查点回退时）打印同一份流式输出与格式。失败时打印 `compaction failed: … (context left unchanged)`。
- `stream-json`：压缩进行中会多出 `type: "compaction_progress"` 事件，字段 `attempt`（生产方计数时，1 起算）、`thinking`、`text`（都是累计全文，为空时省略），消费方据此实时渲染摘要而不必等压缩结束；`compaction` 事件多一个 `summary` 字段（检查点正文，为空时省略），CI 或日志管线可以直接归档；plugin `OnEvent` 收到的 `compaction_progress` / `compaction` 负载同样带这些字段（手动 `/compact` 与 `/rebuild` 回退的进度也先过观察者链，插件一样看得到）。**累计快照会按翻倍阈值节流**：单帧体量超过 4KB（或已发出 8 帧）后，只在体量至少翻倍、或输出被 provider 改写变短时才再发一帧；体量按 `thinking + text + 内容块` 合计计重（`text`/`thinking` 同时出现在内容块里，所以纯文本摘要约 2KB 就会进入翻倍阶梯）。否则 2000 个 delta 的 16KB 摘要会把约 32MB 的累计文本灌进 host 回放环与订阅队列。流结束时如果最后一帧仍被节流压着，会**补发一次**承载完整累计全文的末帧（长摘要的累计字节仍是最终体量的约 4 倍量级）；小流（普通长度摘要）逐变化照发，节流只影响发了多少帧，不影响内容、结果与终态。`compaction` 的 `retrying: true` 在本版本表示 provider-held 的等待重试压缩状态（不自动重试，需用户显式重试）；成功/取消/结构性失败/no-op 均为 false。`attempt` 仍为 1 起算（成功压缩与旧信封保持一致）。

---

## 项目信任

副作用工具（`bash` / `write` / `edit`）在**未信任**或**未决定**的目录下需要逐次确认。信任状态按目录三态（Trusted / Untrusted / Undecided）持久化为 JSON。权限门按**工具身份**（而不是工具名）分类：`read`/`view_image`/`grep`/`find`/`webfetch`/`websearch`/`pigo_config`/`bash_jobs`/`question` 等只读工具与 `todo`/`bash_output`/`schedule_*`/`goal_*`/`task`/`task_output` 等会话内编排工具免确认；`bash`/`kill_bash`/`write`/`edit`/`memory_search` 以及所有 MCP/plugin/自定义/未知工具一律需要批准（同名 stub 不豁免）。子 Agent 继承同一道门。

- 首次在某目录启动 REPL 时会提示是否信任。
- TUI 中未信任目录的副作用调用会在输入框上方弹出确认面板：标题给出工具名与一行参数摘要（PreToolUse hook 改写参数后的**最终**参数）以及 cwd，提供 `Allow once`（仅本次）/ `Allow for this session`（本会话后续同类调用不再问，不写 `trust.json`）/ `Deny` 三项。`↑`/`↓`（或 `k`/`j`）移动高亮、`Enter` 确认、`y` 允许一次、`a` 本会话允许、`n`/`Esc`/`Ctrl+C` 拒绝（**不会**退出程序或取消 run）、数字键 `1`-`3` 直选；高亮默认停在 `Deny`，误按 Enter 只会拒绝。面板与 `question` 共用同一个模态槽位。超时、取消、run 结束或 Approver 出错一律按**拒绝**处理（fail-closed）：被拒的调用不会执行、不发 `tool.start`/`tool.end` 帧、不注册附件，模型会收到带解释文案的工具结果并可以继续。
- `--approve` / `-a` 为本次运行一次性授予会话级信任，跳过首次提示并免逐次确认。
- `--approve` **只免掉确认，不放大权限**：`--allowed-tools` / `--disallowed-tools` 划定的边界是硬边界（见[工具级准入](#工具级准入)），边界外的工具不在工具集中，`-a` 也无法调用。
- `--http-deny-side-effects`（`pigo serve`）直接拒绝所有非只读工具（`session` 类如 `todo`/`task` 也拒绝），即使目录已持久化信任或会话已有授权；`read` 等只读工具仍可用。

---

## pigorc：用 shell 脚本配置

除了 `config.toml` 与 `config.json`，pigo 还支持 **pigorc**——一个真正的 Bash 脚本，用最小的 DSL 构建配置（对标 crushrc）。因为它是 Bash，`source` 复用、条件判断、变量、`$(command)` 取密钥都是免费的。脚本在**会话 shell** 上求值（进程内的 `mvdan/sh` + 纯 Go coreutils，**不要求系统安装 bash/sh**；需要 `curl`/`jq`/`git` 等外部程序时仍按 PATH 调用），因此脚本里 `export` 的变量、定义的函数与 `cd` 到的目录，对本会话后续的 bash 工具命令、hooks 与 `/sh` 同样可见。

### 查找与优先级

| 位置 | 何时加载 |
|------|---------|
| `$PIGO_HOME/pigorc`（默认 `~/.pigo/pigorc`） | 总是加载 |
| `./.pigorc` | 仅当当前目录受信任（`--approve` 或信任存储已记录） |

两个文件在会话 shell 的**同一次求值**里按顺序 source，所以项目文件可以覆盖全局文件、调用 `source` 引入公共片段、读取环境变量。

优先级（标量配置项，从低到高）：

```
内置默认 < config.toml < pigorc option < 命令行 flag
```

`thinking-level` 还会和 `config.json` 的分层链叠加：内置默认 < `config.json`(全局) < `config.json`(项目) < `PIGO_THINKING_LEVEL` < `config.toml` < `pigorc option` < 命令行 flag。

pigorc 里 `export` 的变量会写回进程环境，因此等价于在 shell 里 `export`：Provider Key、`<PROVIDER>_BASE_URL`、`PIGO_*` 都会按环境变量层级参与解析（显式的 `option base-url` / `option api-key` 仍然优先）。hook 与 `config.json` 的分层规则一致：**按事件追加合并**，pigorc 的 hook 最后执行。

### DSL

```bash
# 1) option：任意 config.toml 配置项（标量键后写覆盖，列表键追加）
option model glm-5.4               # 预置 id，Provider 由 id 推断
option model zai                   # 或裸 Provider 名 = 该 Provider 的默认模型
option thinking-level high
option allowed-tools read          # 列表键：重复调用即追加
option allowed-tools grep
option reset allowed-tools         # 清空列表（例如 source 了公共片段之后）
option memory.enabled false        # 嵌套表用小圆点
option checkpoint.push-caps.memory 900

# 2) provider：定义第三方 Provider（等价于 config.toml 的 [[providers]]）
provider add mycorp --type openai --base-url "https://llm.mycorp.com/v1" \
  --env-var MYCORP_API_KEY --model mycorp-large
#    重复 provider add 是"细化"而不是"替换"：只写 --model 的调用会保留上面的
#    base_url/env_var，显式给出的 flag 仍然覆盖。因此可以在循环里逐个追加模型。

# 3) agent：定义自定义 sub-agent（等价于 config.toml 的 [[agents]]）
agent add researcher --description "只读调研" --tools read,grep --prompt-file ./researcher.md

# 4) hook：命令式 hook（和 config.json 的 hooks 等价）
hook add PreToolUse --matcher '^bash$' --timeout 5 --command './.pigo/hooks/no-rm.sh'

# 5) hook：函数式 hook —— 函数名就是事件名（`PreToolUse` 或 `pre_tool_use`）
#    它是会话 shell 里的真回调：触发时才解析，所以在运行中重定义函数即改变 hook，
#    函数调用的其它辅助函数也在触发时解析（不再生成任何 wrapper 文件）。
PreToolUse() {
  # stdin 是单行 JSON，退出码决定结果：0 放行，2 阻断（stderr 为原因）
  grep -q 'rm -rf /' <<<"$(cat)" && { echo 'dangerous command' >&2; exit 2; }
  return 0
}
post_tool_use() { gofmt -w . >/dev/null 2>&1 || true; }   # 9 个事件都可用

# 6) export：环境变量（Provider 密钥、PIGO_* 全部可用）
export ANTHROPIC_API_KEY="$(pass show anthropic)"
export PIGO_MAX_SUBAGENTS=4
```

脚本以 `set -eu` 执行：**任何一步失败都会中止加载**（已生效的 option 保留），并打印警告，但不会阻止 pigo 启动。没有 `bash`、超时（默认 15s，可用 `PIGO_PIGORC_TIMEOUT` 调整）、未知 option 键都只产生警告。

因为它是真正的 Bash，`if`/`case`/`while`/`for`、数组、算术、函数、`source`、管道以及**任意外部命令**（`curl`、`jq`、`pass`、`op`、`gh`、一段 Python）加命令替换都能直接用——这正是下面"自动获取模型列表"不需要任何专用配置格式的原因。

### 从 Provider API 自动获取模型列表

有两种，区别是"要不要落盘"：

**① 会话内临时发现：`/models fetch`**（不写任何配置）

```
/models fetch
```

pigo 自己去问当前 Provider 的端点——**两种协议都是 `GET {base}/models`**（`{base}` 与聊天
请求用的完全相同，例如 Anthropic 的 base 已经含 `/v1`，所以实际是 `/v1/models`），协议只
决定认证头（`Authorization: Bearer`，或 `x-api-key` + `anthropic-version`）。端点按**聊天
请求同一套优先级**解析：`--base-url`/配置文件 > Provider 专属 base-url 环境变量 >
`<PROVIDER>_BASE_URL` > 注册表默认值——所以用 `OPENAI_BASE_URL` 把内置 Provider 指到公司网关
时，抓目录也去那个网关，不会把网关的 Key 发去公网厂商域名。Key 走这次运行本来就在用的解析
链（声明了 `--env-var` 就用它，本地无鉴权端点则不带 Key）。结果会报出总数与前几个 id（最多
8 个），并**排在 `/models` 弹层最前面、标注 `(fetched)`**；之后 `/model <id>` 切换到其中任一
id 会留在**这个**网关（而不是被启发式规则路由去 OpenRouter）。请求上限 10s。

失败会报出原因并**保留上一次成功抓到的目录**（能刷新的旧目录好过没有），静态预置列表照旧
可用。除了未知 Provider / 非 200 / 响应结构不符，**"200 但一个模型都没解析出来"也算失败**：
非标准目录接口（`{"result":...}`、`{"models":[...]}`、分页包一层）会被解码成空列表，若当作
成功就会报告"fetched 0 models"并清掉可用目录。

**`/models fetch` 只认标准目录接口**——它没有扩展点，也不执行配置里的脚本。目录不在
`{base}/models`、或响应不是 `{"data":[{"id":...}]}` 的网关，用下面的 pigorc 写法注册；会话
中途想刷新就 `/reload`（会重跑 pigorc，新增的 id 生效、删掉的 id 随之失效），不必重启。

它是**会话状态**：`/models fetch` 不写任何配置文件，重启即失效。想让抓到的 id 真正进入
配置，用下面的 pigorc 写法。

**② 落盘：在 pigorc 里抓取并注册**

OpenAI 兼容的 `/v1/models`（以及任何能用 `jq` 解析的接口）都可以在 pigorc 里直接抓取并注册：

```bash
provider add mycorp --type openai --base-url "$MYCORP_BASE_URL" --env-var MYCORP_API_KEY

cache="${PIGO_HOME:-$HOME/.pigo}/mycorp-models.txt"
mkdir -p "$(dirname "$cache")"
# `jq -e`（或开头的 `set -o pipefail`）才让抓取失败真正中止脚本：管道的退出码
# 是最后一个命令的，jq 读空输入也会成功退出，裸 `curl -f ... | jq -r` 会掩盖失败
if ids=$(curl -fsS --max-time 5 \
           -H "Authorization: Bearer $MYCORP_API_KEY" \
           "$MYCORP_BASE_URL/models" | jq -er '.data[].id'); then
  # 先写临时文件：直接 `> "$cache"` 会在 curl 失败之前就把好用的旧列表清空
  printf '%s\n' "$ids" > "$cache.tmp" && mv "$cache.tmp" "$cache"
elif [ -s "$cache" ]; then
  ids=$(cat "$cache")                        # 回退到上次抓到的目录
else
  ids="${MYCORP_FALLBACK_IDS:-mycorp-large}" # 冷启动兜底：保证还能启动
fi

for m in $ids; do
  case "$m" in
    *-vl) model add "$m" --provider mycorp --supports-images ;;  # 多模态 id
    *)    provider add mycorp --model "$m" ;;                    # 普通 id
  esac
done

option model mycorp               # 裸 Provider 名 = 它第一个注册的 id
# 或 option model mycorp-large     # 指定循环里的某个 id
```

要点：

- **必须让 `model` 落到该 Provider 的某个真实模型上**：裸 Provider 名（`option model mycorp`，取该 Provider 第一个模型）或循环里抓到的某个 id。`provider/id` 这类写法不是引用——含斜杠的 id 会原样发给端点（默认 OpenRouter），而 `option provider mycorp` 只换端点、不会帮你选模型（默认模型仍生效）。
- **目录接口不是标准形状时，只有这条路可行**：`/models fetch` 固定探测 `{base}/models` 且只认 `{"data":[{"id":...}]}`，非标准路径/形状一律注册不上；上面的脚本想打哪个 URL、用哪个 `jq` 表达式都行。一次性的标准目录查询用 `/models fetch`，要落盘或非标准的用脚本。
- Anthropic 协议的认证头不同（`x-api-key` + `anthropic-version`），但**目录路径同样是 `{base}/models`**（`{base}` 已含 `/v1`）——自己写 `curl` 时按端点实际形状填，不要机械照抄 `{base}/v1/models`（会变成 `/v1/v1/models`）。
- `provider add` 对同名 Provider 是**细化合并**，所以循环里只写 `--model` 的调用不会抹掉前面声明的 `--base-url`/`--env-var`；第一个注册的 id 就是该 Provider 的默认模型。
- 网络请求可能超过默认 15s 预算：在 pigorc 里 `export PIGO_PIGORC_TIMEOUT=45s`（任意 Go duration）。
- **要防的失败形态是"Provider 注册上了，但一个模型都没有"**。脚本以 `set -eu` 运行，某条**语句**失败会中止加载并保留已生效的部分（`provider add`、`option`、`export`）；但管道只反映最后一个命令的退出码，而 `jq -r` 读到空输入照样成功退出。所以"显而易见"的写法在目录不可达时其实**成功**了：Provider 有名字没模型，`option model mycorp` 解析不了，启动最后死在 `"mycorp" names a provider, not a model id; pass a model id (see /models) or select it with --provider mycorp` 上——这个报错完全没提抓取。让管道带上失败（`jq -er`，或在文件开头 `set -o pipefail`），并给脚本留退路（上面的缓存/兜底）：这样进程仍能启动，后续报错指向真正的问题（端点不可达）而不是配置。
- 排查用 `PIGO_DEBUG=1 pigo ...`：脚本自己的 stderr 和 `pigorc: exit status N` 都属于诊断信息，默认静默；TUI 里它们会以排队行的形式出现，`/status` 显示实际加载到的内容。
- 想避免每次启动都发网络请求就缓存（抓取成功才覆盖，失败回退旧列表，见上面的示例）——不要写成 `curl ... | jq -r ... > "$cache"`：重定向先执行，抓取失败会把缓存清空，`|| rm -f "$cache"` 又因为 jq 成功而不触发。

### 逐个配置项的 pigorc 写法

**模型与连接**

| 配置项 | config.toml | pigorc |
|--------|-------------|--------|
| 模型 | `model` | `option model glm-5.4`（或裸名 `option model zai`） |
| Provider | `provider` | `option provider zai` |
| 端点 | `base_url` | `option base-url "https://api.z.ai/api"` |
| 协议 | `protocol` | `option protocol anthropic` |
| API Key | `api_key` | `option api-key "$KEY"`（或用 `export ZAI_API_KEY=...`） |
| 具名凭据 | `credential` | `option credential work` |
| 推理强度 | `thinking_level` | `option thinking-level high` |
| 输出格式 | `output_format` | `option output-format stream-json` |
| 系统提示词 | `system_prompt` | `option system-prompt "be terse"` |
| 禁用工具 | `no_tools` | `option no-tools true` |
| 禁用技能 | `no_skills` | `option no-skills true` |
| 信任目录 | `approve` | `option approve true` |
| 工具白名单 | `allowed_tools` | `option allowed-tools read`（可重复） |
| 工具黑名单 | `disallowed_tools` | `option disallowed-tools bash`（可重复） |
| 模板来源 | `prompts` | `option prompts ~/.pigo/prompts`（可重复） |

**持久记忆 / 无限上下文 / 压缩 / dream**

| 配置项 | config.toml | pigorc |
|--------|-------------|--------|
| 记忆开关 | `[memory] enabled` | `option memory.enabled false` |
| 检索前重建索引 | `[memory] reconcile_on_search` | `option memory.reconcile-on-search false` |
| 相关度下限 | `[memory] search_score_floor` | `option memory.search-score-floor 0.25` |
| Claude Code 记忆 | `[memory] cc_index` | `option memory.cc-index true` |
| 压缩触发水位 | `[checkpoint] thresholds` | `option checkpoint.thresholds 40%`（可重复） |
| 预留 token | `[checkpoint] reserved` | `option checkpoint.reserved 8192` 或 `option checkpoint.reserved 10%` |
| 注入片段预算 | `[checkpoint.push_caps]` | `option checkpoint.push-caps.memory 800`、`option checkpoint.push-caps.recall 1200` |
| 压缩阈值 | `[compaction] max_context` | `option compaction.max-context 300K`（或 `50%`，百分比按输入预算计） |
| 旧工具结果请求视图折叠 | `[compaction] prune_tool_results` | `option compaction.prune-tool-results false` |
| dream 开关 | `[dream] enabled` | `option dream.enabled false` |
| dream 间隔 | `[dream] interval_days` | `option dream.interval-days 7` |
| dream 会话数 | `[dream] recent_sessions` | `option dream.recent-sessions 20` |
| 允许覆盖的内置技能 | `[skills] override_builtin` | `option skills.override-builtin pigorc`（可重复） |
| 技能提示词索引形态 | `[skills] index` | `option skills.index compact`（`compact`/`names`/`full`） |

**Hook（9 个事件）**

`PreToolUse`、`PostToolUse`、`UserPromptSubmit`、`Stop`、`SubagentStop`、`SessionStart`、`SessionEnd`、`PreCompact`、`Notification` 各有两种写法：

```bash
hook add PostToolUse --matcher 'write|edit' --timeout 30 --command './.pigo/hooks/gofmt.sh'
UserPromptSubmit() { echo '{"additionalContext":"branch: '"$(git branch --show-current)"'"}'; }
```

**只能通过环境变量配置的项**（pigorc 里 `export`）

| 变量 | 用途 |
|------|------|
| `<PROVIDER>_API_KEY` | 各 Provider 密钥（如 `ANTHROPIC_API_KEY`；pigo 也接受通用形式） |
| `<PROVIDER>_BASE_URL` | 覆盖某 Provider 的端点（如 `DEEPSEEK_BASE_URL`） |
| `PIGO_HOME` | 覆盖 `~/.pigo`（会话/插件/信任/凭据）；**不影响本次 pigorc 自身的查找** |
| `PIGO_SKILLS_DIR` | 技能目录（默认 `~/.agents/skills`） |
| `PIGO_MAX_SUBAGENTS` | 子 Agent 并发上限 |
| `PIGO_STREAM_IDLE_TIMEOUT` | 流式空闲超时 |
| `PIGO_PIGORC_TIMEOUT` | pigorc 求值总超时（默认 15s）；脚本里要访问网络时调大，如 `45s` |
| `PIGO_DEBUG` | 打开诊断输出（默认静默）。TUI 下诊断信息渲染进对话区而不是写 stderr，避免破坏全屏画面 |
| `PIGO_LOG_LEVEL` | 结构化 `slog` JSONL 日志级别（`debug`/`info`/`warn`/`error`，默认 `info`）。日志写入 `$PIGO_HOME/logs/p-<pid>-<start>-r<seq>/part-*.jsonl`（默认 `~/.pigo/logs`，目录 0700/文件 0600）；`--subagent-rpc` 不默认写全局日志，由请求参数显式配置。用 `log_read` 查看 |
| `PIGO_PERF` | 每次 run 结束时输出一行阶段耗时汇总（走 `diag`，因此需要 `PIGO_DEBUG=1` 才可见；TUI 里随诊断进对话区） |
| `PIGO_PERF_LOG` | 每次 run 结束时把完整报告以一行 JSON 追加到该文件（与 `PIGO_PERF` 同时设置生效），便于长稳/基准逐轮 diff |
| `PIGO_EVENT_LOG` | 事件日志路径 |
| `XDG_CONFIG_HOME` | 改变 `config.toml` 的查找根 |

**仅命令行、pigorc 不适用**：`-p/--print`、`--cwd`、`--no-tui`、`--version`、`--list-sessions`、`--resume`/`--continue`、`--subagent-rpc`、`--dream*`、`--github-review*`、`--append-system-prompt`、`--prompt-template`、`--no-prompt-templates`、`--image`——它们描述的是"这一次怎么跑"，不是持久配置。其余 flag 都有上面的配置等价物。

### 示例

```bash
#!/usr/bin/env bash
# ~/.pigo/pigorc
source "$HOME/.pigo/secrets.sh"          # export ANTHROPIC_API_KEY=...

option provider anthropic
option model claude-opus-4-8
option thinking-level high
option allowed-tools bash                 # 只放开这几个工具
option allowed-tools read
option allowed-tools edit
option prompts "$HOME/.pigo/prompts"
option checkpoint.thresholds 50%
option checkpoint.thresholds 80%

PostToolUse() {
  [[ "$PIGO_VERSION" == devel ]] && return 0
  gofmt -l . >/dev/null 2>&1 || true
}
```

### 内置 pigorc skill（自动更新的配置参考）

pigo 内置一个 `pigorc` 技能（不落盘，位于只读虚拟路径 `pigo://skills/pigorc/`，可用 `/skill pigorc` 调用或让模型自行查阅）：

- `SKILL.md`：手写的配置指南与常用配方（模型/第三方 provider/自定义 agent/hook/记忆/信任/排错）；
- `reference.md`：**机器生成的完整参考**，每次启动由当前二进制重新渲染并发布到虚拟路径，内容直接来自代码注册表——`option` 全量键表、`[[providers]]`/`agent` 字段、9 个 hook 事件、环境变量、以及本二进制注册的**全部 CLI flag**。

因此只要新增了可配置项（新的 config.toml 字段、provider/agent 字段、hook 事件、`PIGO_*` 变量或 flag），参考文档下一个版本自动包含它；同时有覆盖测试强制要求：`config.toml` 的每个字段、`ProviderConfig`/`AgentConfig` 的每个字段、`hooks.AllEvents` 的每个事件、代码中读取的每个 `PIGO_*` 变量、以及每个 CLI flag 都必须在 `reference.md` 中出现，否则测试失败。

> 内置技能是只读的：`read` 能读，`write`/`edit` 会明确报错拒绝。要定制同名技能，把你自己的一份 `pigorc/SKILL.md` 放进 `~/.agents/skills`，它会**遮蔽**内置版本（磁盘优先）。

### 安全须知

pigorc 是**可信代码**：它被完整执行，拥有你本人的权限，在 UI 出现之前运行。项目级 `.pigorc` 与项目级 hook 一样**只在目录受信任时加载**（fail-closed），但全局文件始终执行——不要把它指向不受你控制的路径。

## 自定义 sub-agent（Agent 定义）

主 agent 可以把子任务派发给 `task`（通用子 agent），也可以派发给**你自己定义的 agent**。一个 agent 定义就是一份完整的 agent 配置：名字即工具名，`system_prompt` 是它的系统提示词，`tools` 限定可用工具，还可以指定模型、推理强度、隔离方式和超时。

自定义 agent **只在 pigorc 里定义**（shell 配置是它的唯一来源，`config.toml` 没有 agent 表）：

```bash
# ~/.pigo/pigorc（项目级 ./.pigorc 可覆盖/追加，需信任目录）
agent add researcher \
  --description "只读代码库调研：返回带 file:line 引用的结论" \
  --prompt-file ~/.pigo/prompts/researcher.md \
  --tools read,grep,find,ls \
  --model claude-haiku-4 \
  --thinking off \
  --timeout 300
# --provider 指定模型由哪个网关提供（id 本身推断不出、或一个 id 被多个网关提供时用）
# --system-prompt "..." 可直接内联提示词；--isolation process 走子进程；
# --context-window 512K 覆盖它压缩时对着的窗口（网关真实预算与模型表不符时用）；
# --inherit-hooks 额外运行全局/项目层 hook

agent hook researcher PreToolUse --matcher '^bash$' --command './.pigo/hooks/no-bash.sh'
agent remove researcher      # 取消（例如在项目文件里屏蔽全局定义）
agent list                   # 看已定义了什么：tools / model 及它实际走哪个 provider
```

`agent list` 会把解析出的网关一并显示（`model=k3.1-pro (kimi-coding)`）；定义时 pigo 也会用一行诊断
说明 `model → provider` 的解析结果与来源（`explicit` 表示写了 `--provider`，`inferred` 表示靠 id 推断），
所以"这个 agent 到底会打到哪个端点"不必等到第一次派发才知道。

重复 `agent add` 同一个名字是**细化**而不是整体替换：和 `provider add` / `model add` 一样，只有本次写出的 flag 会改变，没写的字段（提示词、模型、工具白名单、窗口、超时）保留原值，该 agent 的 hook 与 `--inherit-hooks` 也一并保留。因此可以分多条语句渐进配置，也可以在会话里用 bash 工具补一句 `agent add researcher --thinking low` 而不会抹掉前面定义的一切。

定义完成后，主 agent 会像调用 `task` 一样按名字调用它（`researcher` 出现在工具列表里，`description` 决定它何时被选中）；`mode` 必须声明 `sync` 或 `async`（见下）。

### Hooks：默认独立，可继承

- 默认**只运行该 agent 用 `agent hook` 声明的 hook**，与主 agent 的 hook 相互独立。
- `--inherit-hooks` 时，额外运行全局/项目层解析出的 hook（`$PIGO_HOME/config.json`、被信任项目的 `./.pigo/config.json`、以及 pigorc 的 hook），本 agent 自己的 hook 先执行。
- 子 agent 的结束事件走 `SubagentStop`（不是 `Stop`），工具执行前后仍是 `PreToolUse` / `PostToolUse`。

### 同步与后台 sub-agent（`mode`）

每次派发都必须声明 `mode`——`"sync"` 在本 turn 内等子 agent 跑完并拿到报告，`"async"` 让它在后台跑、立即返回 job id。必填是刻意的：同步派发能拿到结果但会占住父 turn，异步派发能并行却必须显式收取；让模型自己选，比藏一个默认值更不容易走偏。

```jsonc
// 自定义命名 agent（如 researcher）在定义里固定 provider/model，调用时只需 prompt + mode。
{"prompt": "把整个仓库的 API 用法整理成文档", "mode": "sync"}   // 本 turn 内拿到报告

// 通用 task 每次派发都必须显式给精确的 provider 与 model 完整名字（先调用 list_models 查询）；
// 从已定义的 agent 出发时，其余属性仍继承模板，但模型/provider 以本次调用为准。
{
  "prompt": "把 internal/runtime 的调用链读一遍并给出结论", "mode": "async",
  "provider": "deepseek",           // 必填：精确 provider 名，不再推断
  "model": "deepseek-v4-pro",       // 必填：完整模型 ID，不能用 provider 简写
  "agent": "researcher",            // 可选：以 pigorc 里的 researcher 定义为模板
  "tools": ["read", "grep", "find"],
  "thinking_level": "low",
  "context_window": 64000,          // 模型窗口未知/与网关实际预算不符时显式覆盖
  "timeout": 120,                   // 秒
  "isolation": "goroutine",         // 或 "process"
  "system_prompt": "只做只读调研，不要改任何文件。"
}
```

**子 agent 的模型解析**：`task` 不再猜测 provider，也不接受只给 `provider` 或只给 `model`——两者必须同时写完整，否则在派发前直接报错并提示调用 `list_models`。`list_models` 会列出当前进程可见的全部 provider（含自定义 provider）与模型（含预设目录和 `[[models]]` 声明），并显示每个模型解析到的上下文窗口与来源；若配对只能落到 `conservative fallback`（128K 默认值），派发会被拒绝，直到你声明模型 limits、选择有已知窗口的模型，或显式传 `context_window`。因此一个未知 model 不会悄悄以 128K 窗口运行。自定义命名 agent 工具本身仍按定义中的 provider/model 构建。

未写出的字段沿用模板值；但 `provider`/`model` 对通用 `task` 始终必填。名字写错（`agent: "nope"`、未知 provider/model）、`thinking_level`/`isolation` 取值非法会在派发前直接报错，不会花一次 provider 请求。续跑（带 `session_id`）时如果不重复写 `agent`，会从子会话头里读回它当初的 agent 名，保证续跑不会因为名字对不上被拒。

- **`sync`**：父 turn 等子 agent 跑完再继续；同一消息里的多个 `sync` 调用会被工具执行器并发跑、一起等待（仍受 `PIGO_MAX_SUBAGENTS` 排队约束）。
- **`async`**：工具调用马上拿到 job 句柄（`job-1`…），父 agent 继续做自己的事；同一消息里的多个 job 会并发启动。
- **完成回灌**：job 结束后，报告作为一条 **follow-up 用户消息**注入（含 job id、agent、耗时、报告正文与子会话 id）。当前 run 只等待自己启动的后台 job，到 turn 边界最多等“下一个完成”；等待期间用户新排队的输入会立即打断等待并优先续跑，不会被压在队列里等子 Agent 跑完；Esc/Ctrl+C 只中断当前回答，**不会取消异步子 agent**，其报告可在后续 run 投递。旧 run 仍在执行的后台任务也不会阻塞新回答收尾；会话退出时注册表统一清理所有后台任务。
- **显式收取**：工具 `task_output`
  - `{"job_id":"job-1"}` → 已完成返回报告，仍在跑返回状态（activity/耗时）；
  - `{"job_id":"job-1","wait":true}` → 等到完成再返回（父 agent 想“等这个结果”时用）；
  - `{"job_ids":["job-1","job-2"],"wait":true}` → **批次屏障**：等这批 job 全部结束，一次返回全部报告；其中某个 job 失败只作为结果里的一项（`error:`），不会让整个调用变成工具错误；
  - `{"wait_all":true}` → 等调用时刻所有在跑的 job 全部结束并一次返回（扇出后不想记 id 时用）；
  - 省略选择器 → 列出所有 job（id、agent、状态、耗时、任务摘要）。`job_id` 与 `job_ids` / `wait_all` 互斥，混用会返回可执行的错误。
  - **读到即视为已投递**：从 `task_output` 读到已结束 job 的报告后，它不会再作为 follow-up 消息重复注入（仍在跑的 job 只是查看状态，之后照常回灌）。
- **派发可靠性与可见性**：`task` / `task_output` 永不进入工具重试循环；派发开始就会在 `/jobs` 与状态栏显示为运行中（同步/process 也一样），结束后清理。子 Agent 无论正常结束、取消、超时还是失败都会返回结构化结果；失败时工具结果与错误信息包含状态、错误类别/原因、子会话 id、日志目录、部分报告与 `outcome_id`，便于主 Agent 定位。`log_read` 可查看本次派发与运行的日志，`session_log` 可查看子会话的完整 transcript。
- **空闲投递**：本地 TUI 的 AutoIdle 策略会在会话空闲且后台子 Agent 结束时自动启动新一轮合成报告；远程 TUI 仅在所有者在场且服务端显式开启时自动运行；ACP/未开启自动投递的场景保留报告，待下一次 prompt 注入（协议限制）。owner 不在场时不自动运行。
- **生命周期**：job 绑定**会话级任务注册表**，不属于启动它的那一次回答。前台 run 正常结束或被 Esc/Ctrl+C 中断都不会取消后台 job；会话真正退出时才统一取消并清理。当前 run 不会等待旧 run 启动的无关后台任务，但完成报告仍可在后续 run 投递，或随时用 `task_output` 查询。
- **持久化与续跑**：后台子 agent 与同步子 agent 一致——独立会话文件（`parentSession`/`subAgent`），报告里带 `[sub-agent session: <id>]`，之后用 `session_id` 续跑。
- **TUI 实时详情**：运行中的子 agent 以状态栏上的 `◈ N` 项呈现（常驻状态栏不被替换，见 [TUI 显示与工具卡](#tui-显示与工具卡)）；点击该项展开状态抽屉，每行给出派发序号、描述、当前活动（如 `Editing internal/parse.go`、`Running bash go test ./...`、`Thinking checking the call sites`）、耗时与子会话当前上下文总 token（provider usage + 后续消息的字符估算，不是累计输出 token），后台子 agent 在前台回答结束或中断后仍持续刷新，完成后自动移除。在抽屉内点击状态行或用 `↑`/`↓` 选中后按 `Enter` 打开**预览抽屉**：正文是最近 `previewContentRows` 个消息块的元数据概览（`user` / `text` / `thinking` / `tool <具体工具名>` + 有界 description + 实际 token 数），不读取或显示完整 transcript 正文，窗口不够时优先显示尾部并在提示里给出更早块数。再按 Enter 或点击预览进入**全屏查看器**，预览阶段仍可后台拉取/维护 transcript 状态（header/pin/Release 与无缝切换），但完整正文只在全屏里按需显示并可滚动阅读子 agent 的完整对话（用户提示词、思考、正文 Markdown、每个工具调用的参数与结果/diff/todo/压缩检查点），按与主 transcript 相同的样式渲染（思考块使用相同的 `✻ thinking` header、两格缩进和控制字符/尾部换行处理）但没有行数/参数截断预算；全屏里 `Tab`/`Shift+Tab` 在存活子 agent 间切换，`Esc` 退出。若转录片段超过协议帧上限（`ErrTranscriptTooLarge`），预览仍显示元数据概览；进入全屏时最多进行**一次**有界（4 MiB 页预算）的手工全量重试，已有已提交内容继续保留，仍失败则用同一份元数据概览作为兜底并在 footer 明确标注；正常分页仍逐字节完整，不会用 `Omitted` 伪造页预算不足。已结束子 agent 只在结束当下全屏打开时拉取最终快照并冻结，退出后不再提供重开入口。完整正文、推理和工具输出原本只存在于子会话里，现在按需拉取而不塞进主会话。
- **不支持的组合**：process 隔离模式只接受 `mode: "sync"`（子进程协议只回传最终文本，没有可续跑的会话，也没有 job 通道），传 `async` 会返回解释性错误；`/btw` 这类一次性旁路会话不接后台报告。process 隔离的子进程不建状态行、不进注册表、不可预览或查看，只显示普通任务状态（没有上述实时 token、状态抽屉与转录查看）。

> 后台报告会触发新一轮模型调用（和定时提醒一样），所以适合“长任务 + 我能先做别的”的场景，而不是用来逃逸父 turn 的上下文。

### 会话：与主 agent 一致的持久化，但不能单独恢复

- 每次子 agent 运行都会像主 agent 一样写入 `$PIGO_HOME/sessions`：独立会话文件，`parentSession` 指向派发它的对话，`subAgent` 记录 agent 名，支持 `/session`、`pigo session export` 等全部会话能力。
- 子 agent 会话**不出现在 `/resume`、`--list-sessions`、`--continue` 里**，也不能用 `--resume <id>` 直接恢复（会显式报错）：它是父对话的一部分，由父 agent 继续。
- 派发结果里会附带 `[sub-agent session: <id>]`；主 agent（或你）再次调用同一个工具并传入 `session_id` 即可**继续同一个子 agent 会话**，历史完整保留。

子 agent 的报告在 TUI 的 `task` 卡片里**按 Markdown 渲染**（标题、列表、代码块、表格都以排版后的样子出现，和助手回复同一套渲染），因为它本来就是子 agent 最后的助手消息；`bash`/`read` 等工具的输出不会走这条路，命令日志里的 `##` 是注释不是标题，diff 也不能被重排。失败的一次派发不渲染 Markdown：正文是失败原因，要的是醒目而不是排版。

### 子 agent 不提问，改用「父问 + 续跑」

子 agent 没有 `question` 工具（进程隔离模式同样排除），因此不会打断你所在的交互。当它确实需要你决策时，会在报告里明确写出；主 agent 用 `question` 问你，拿到答案后带上 `session_id` 继续同一个子 agent 会话——这是官方推荐的兜底流程。

### 其他

- 子 agent 的工具集 = 内置工具 − `task` − `question`，再用 `--tools` 白名单收窄；父的 `--allowed-tools` / `--disallowed-tools` 边界会被继承（黑名单优先）。
- 子 agent 也会按上下文窗口自动压缩（与主 agent 一致），并设置自己的推理强度、超时与 hook。
- 定义冲突（与内置工具/其它 agent 重名、未知 isolation、未知 thinking、未知工具名）会在启动运行时告警并跳过该定义，不影响其它配置。
- process 隔离模式下子进程只返回最终文本：会话持久化与续跑仅支持 goroutine 模式（默认）。

## MCP（Model Context Protocol）

pigo 可以作为 MCP **客户端**连接外部 MCP 服务器，把它们的工具直接暴露给模型（工具名 `mcp__<server>__<tool>`，参数 schema 由服务器提供）。MCP 工具与内置工具一样要求调用方写 `description`（用于工具卡与子 agent 概览），但该字段只属于 pigo：转发给服务器前会被剔除，不会污染服务器的参数。支持三种传输：

| 传输 | 配置 |
|------|------|
| stdio | `command` + `args` + `env`（子进程，行分隔 JSON-RPC） |
| Streamable HTTP（默认） | `url` + `headers`（POST JSON-RPC，响应可为 JSON 或 SSE；自动回传 `Mcp-Session-Id`） |
| 旧版 HTTP+SSE | `url` + `transport = "sse"`（GET 事件流 + 服务端宣告的 POST 端点） |

```toml
# ~/.config/pigo/config.toml
[[mcp]]
name    = "github"
url     = "https://api.githubcopilot.com/mcp/"
timeout_seconds = 60
[mcp.headers]
Authorization = "Bearer ..."

[[mcp]]
name    = "hosted"            # 需要授权的服务：首次 401 时走 OAuth（浏览器批准，令牌缓存在 ~/.pigo/mcp-oauth/）
url     = "https://mcp.example.com/mcp"
oauth   = true

[[mcp]]
name    = "legacy"            # 旧版 HTTP+SSE 服务
url     = "https://legacy.example.com/mcp"
transport = "sse"

[[mcp]]
name    = "files"
command = "npx"
args    = ["-y", "@modelcontextprotocol/server-filesystem", "/tmp"]
[mcp.env]
LOG_LEVEL = "warn"
```

```bash
# 等价的 pigorc 写法（可放在 ~/.pigo/pigorc 或项目 ./.pigorc，后者需信任目录）
mcp add github --url "https://api.githubcopilot.com/mcp/" --header Authorization "Bearer $GH_PAT"
mcp add files --command npx --arg -y --arg @modelcontextprotocol/server-filesystem --arg /tmp
mcp add hosted --url https://mcp.example.com/mcp --oauth
mcp add legacy --url https://legacy.example.com/mcp --transport sse
mcp remove github
```

行为要点：

- 启动时连接（`--no-tools` 时跳过），每个服务器做 `initialize` 握手并按其能力注册工具，单个服务器失败只告警并跳过，不影响启动；
- **tools**：`tools/list`（跟随分页）+ `tools/call`，`text`/`image`/`resource` 内容分别映射为文本/图片/文本化资源，`isError` 转为工具错误；
- **resources**：服务器声明 resources 能力时额外提供 `mcp__<server>__list_resources` / `read_resource`（文本、图片与二进制资源都有对应呈现）；
- **prompts**：声明 prompts 能力时提供 `mcp__<server>__list_prompts` / `get_prompt`（参数为字符串 map，返回渲染后的文本）；
- **服务端主动消息**：应答 `ping`、`roots/list`（返回当前工作目录作为 root），明确拒绝 `sampling/createMessage` / `elicitation/create`（pigo 不会为服务端再跑一次模型调用）；
- **热更新**：服务器发 `notifications/tools|resources|prompts/list_changed` 后，下一轮自动重新列举并替换工具集（无需重启），新工具同时注册进执行器；
- **运行时开关**：TUI 里不带参数的 `/mcp` 打开服务器切换弹层，`Space` 立即连接/断开该服务器；REPL 用 `/mcp <server> [on|off]`。启动时标记 `disabled` 的服务器也可随时打开，连接成功后工具立刻可用，断开后立刻从工具集消失，无需重启；
- **OAuth**：`oauth = true` 时对 401 端点执行 MCP 授权流程——protected-resource 元数据发现、授权服务器元数据、动态客户端注册、授权码 + PKCE（本地回环回调，自动打开浏览器并打印 URL）、令牌缓存与刷新（`$PIGO_HOME/mcp-oauth/<server>.json`，0600）；
- 每请求超时默认 60s（`timeout_seconds` 可调）；工具与其他内置工具同权（`--allowed-tools` / `--disallowed-tools`、sub-agent 继承）。
- 用内置工具 `pigo_config` 可随时查看每个服务器的配置项、传输方式、实际连接状态与工具数量（见[内置工具](#内置工具)）。
- **编辑器也可以在 `session/new` 里自带 MCP 服务器**（`pigo acp`）：ACP 客户端可在 `session/new` 的 `mcpServers` 里传 stdio（`name` + `command` + `args`/`env`）或远程（`name` + `type: "http"|"sse"` + `url` + `headers`）服务器，它们只属于**那一个 ACP 会话**（经 `run.WithMCPServers` 与全局 `[[mcp]]` 按 name 覆盖/追加，不写回配置文件）。`name` 必须非空且唯一，stdio 与远程二选一，`env`/`headers` 每项的 `name` 必须非空（`value` 可为空串，原样透传）——不合法一律 `-32602`（连接失败不算参数错，只在会话的 MCP 状态里可见并记 `diag`，不打印 `env`/`headers` 的值）。`--no-tools` 下客户端传来的 `mcpServers` 被忽略并记 `diag`。ACP 会话里这些服务器与全局服务器同权：同样要求工具调用带 `description`、同样先过权限门（`session/request_permission`），`allow_always` 只授予本会话、不写 `trust.json`。客户端 `mcpServers` **不持久化**在会话 JSONL 里，所以非活跃的 `session/resume`（或 `session/load`）不会恢复上一次的客户端 server——只能由那次请求的 `mcpServers` 重新给出（不再给出则只使用全局配置里的服务器）；对仍在内存里的活跃会话，`session/resume`（或 `session/load`）传空的或省略 `mcpServers` 表示保持现状，传非空且规范化后与建会话时不一致则返回 `-32602`。

> 配置参考里的 `[[mcp]]` 字段与 pigorc `mcp` 语法会随内置 `pigorc` 技能的 `reference.md` 自动更新。

## 配置热加载（`/reload`）

交互模式下改配置不需要重启：

- **自动生效**：每轮开始前对比 `~/.config/pigo/config.toml`、`$PIGO_HOME/pigorc`、`./.pigorc`（仅受信任目录）、`$PIGO_HOME/config.json`、`./.pigo/config.json` 的修改时间与大小，有变化就先应用再跑这一轮，并打印一行提示。
- **手动生效**：随时输入 `/reload` 立即重新读取；REPL 与 TUI 行为一致。无头 `-p` 运行没有热加载。
- **重新读取**：pigorc（含它导出的环境变量）、config.toml、第三方 provider（改了定义就替换，删了就注销）、自定义 sub-agent、MCP 服务器（重新连接，旧连接关闭）、hooks（重新解析，含刚被信任的项目层）、skills、系统提示词、工具集与准入边界、model / provider / 推理强度。
- **原样保留**：会话本身（历史消息、会话 id）、后台 bash 任务、todo 清单、定时提醒、后台 sub-agent、持久化记忆库（不重开）、插件进程（不重启）。
- **失败即回退**：新配置无法装配时（例如准入边界里写了不存在的工具名、provider 解析失败）保持旧配置继续运行，并打印失败原因。

```bash
pigo                     # 交互模式
# ... 另开一个终端编辑 ~/.pigo/pigorc，例如加 mcp add、改 hook、加 agent
/reload                  # 立即生效；也可以直接继续提问，下一轮会自动应用
```

> 想确认当前实际生效的配置，问 agent 用 `pigo_config` 工具，或看 `/status`。

## 提示词模板

提示词模板是可复用的 Markdown 片段，在 REPL 中输入 `/name` 即可展开为完整 prompt（对标 [pi prompt templates](https://pi.dev/docs/latest/prompt-templates)）。模板可带 YAML frontmatter，支持位置参数、默认值与切片。

### 发现来源与优先级

pigo 从以下来源非递归加载 `*.md` 模板（文件名去掉 `.md` 即命令名）：

| 来源 | 路径 / 配置 | 优先级 tier |
|------|-------------|-------------|
| 项目级（受信任时） | `.pigo/prompts/*.md`（仅当项目受信任） | project |
| 全局 | `~/.pigo/prompts/*.md` 与 legacy `~/.pigo/commands/*.md` | global |
| 包安装 | `pigo install` 安装到 `~/.pigo/prompts` | global（并入全局） |
| 配置 | `~/.config/pigo/config.toml` 的 `prompts = ["./my-prompts", "/abs/x.md"]` | settings |
| CLI | `--prompt-template <path>`（可重复，文件或目录） | cli |

同名模板按 tier 解析：**project > global > settings > cli**，败者丢弃并在启动时报告；built-in 斜杠命令始终胜出。`--no-prompt-templates` 关闭全部模板发现（内置命令与技能不受影响，与 `--no-skills` 互相独立）。

### 模板格式

````markdown
---
description: Review PRs from URLs with structured issue and code analysis
argument-hint: "<PR-URL>"
---
Review the PR at $1. Focus on:
- Bugs and logic errors
- Security issues
- Error handling gaps
````

- `description`：可选；缺省时回退为正文首个非空行。
- `argument-hint`：可选；在 Tab 补全与 `/help` 中以 `name <hint> - description` 形式展示。用 `<angle>` 表示必选参数、`[square]` 表示可选。
- 正文是 prompt 模板，支持下面的参数语法。

### 参数语法

| 语法 | 含义 |
|------|------|
| `$1`、`$2`、… `$N` | 第 N 个位置参数（1-indexed；越界为空） |
| `$@` / `$ARGUMENTS` | 全部参数以单空格连接 |
| `${1:-default}` | arg1 存在且非空则用 arg1，否则用 `default` |
| `${@:-default}` / `${ARGUMENTS:-default}` | 全部参数非空则用之，否则 `default` |
| `${@:N}` | 从第 N 个起的所有参数 |
| `${@:N:L}` | 从第 N 个起的 L 个参数 |

调用示例：

```
/review https://github.com/owner/repo/pull/123
/component Button "onClick handler" "disabled support"
/summarize            # 模板用 ${1:-7} 时回退为 7 条要点
```

> 分词遵循 shell 引号规则：`Button "click handler"` 被切分为 `["Button", "click handler"]`。未闭合引号会回退为把原始串整体作为 `$ARGUMENTS`，保证可用。

## 技能 Skills

技能是带 YAML frontmatter（`name`、`description`，可选 `allowed-tools`、`model`、`disable-model-invocation`）的 Markdown 文件，位于 `~/.agents/skills`（可用 `PIGO_SKILLS_DIR` 覆盖）：

- 支持扁平的 `*.md` 与嵌套的 `<name>/SKILL.md`。
- 通过统一的 `/skill <name> [args]` 命令调用（展开正文为 prompt，支持 `$1`/`$@`/`$ARGUMENTS`、`${1:-default}`、`${@:N}` 等模板语法），也可作为子 Agent 工具运行。技能不再每个都注册成独立斜杠命令——名称和描述由 `/skill` 的清单/弹层统一呈现，避免几十个技能塞满命令列表。
- TUI 的 `/skill` 弹层可多选：勾选后进入参数表单（按正文占位符生成字段并预填默认值），确认后显示为输入框上方的 `⚡ skills: name(args)` 芯片，并在**下一条**消息中一起注入（一次性）。`/skill clear` 清空芯片。
- `--no-skills` 禁用技能发现（`/skill` 无技能可选、模型也不会自动调用）；格式错误的技能会被非致命地跳过。

### 内置技能与 `pigo://`

pigo 把一批技能（`prd`、`review-it`、`ship-it`、`refactor`、`pigorc` 等）**编译进二进制**，不再在首次启动时拷贝到 `~/.agents/skills`。它们通过只读虚拟路径访问：

```
pigo://skills/<name>/SKILL.md
```

- `read` 直接解析 `pigo://` 地址（含 `assets/`、`scripts/`、`examples/` 等子文件），带行号与分页，与读磁盘文件一致；系统提示的 `<available_skills>` 里内置技能的 location 就是该地址。
- **严格只读**：`write`/`edit` 对 `pigo://` 地址会明确报错 `built-in skills are read-only`，目录遍历也无法越出虚拟根。
- **同名遮蔽需显式授权**：内置技能优先。旧版本 pigo 会把内置技能**拷贝**到 `~/.agents/skills`，这些过期副本若仍然自动覆盖新版内置技能，升级就永远送不到修复。因此磁盘上的同名技能默认**被忽略**（内置版本生效）；确实要用自己的副本，请在配置里列出名字：

```toml
# ~/.config/pigo/config.toml
[skills]
override_builtin = ["pigorc"]
```

  pigorc 里等价写法：`option skills.override-builtin pigorc`（可重复）。被忽略的副本不会被静默吞掉：`pigo_config` 的 skills 段会列出它们、路径和这条开关，`PIGO_DEBUG=1` 还会输出一行诊断。因此 `~/.agents/skills` 只存放你自己的技能。
- 凡列出技能的地方都标出内置：状态栏的 `✧` 块点开的详情里每个内置技能都带 `built-in`（标题给出 `N built-in, M from disk` 计数），`/status` 的 skills 行给出 `(N built-in, M disk)` 计数，`/skill` 弹层给内置技能加 `[built-in]`——它们只读，改不了；`pigo_config` 的 skills 段则连被忽略的副本一起列出。

### 模型自动调用（渐进式披露）

除了手动的 `/skill` 调用，技能还可被模型**自动调用**。pigo 采用渐进式披露：默认只把每个技能压成 `<available_skills>` 里的一行——`name: 一句话摘要 (location)`（摘要按首句截到约 160 字节，可用 `[skills] index` 调成 `names` 或旧的 `full` XML）——模型在任务匹配某技能的描述时，用 `read` 工具按需加载 `SKILL.md` 完整描述与正文，而非把所有技能正文常驻上下文。内置技能的 location 是 `pigo://skills/<name>/SKILL.md`，其余是磁盘绝对路径。

- **仅当 `read` 工具可用时**自动调用才生效（`--no-tools` 或屏蔽 `read` 时不注入 `<available_skills>`），因为模型需要 `read` 才能加载技能正文。
- 在 frontmatter 中设置 `disable-model-invocation: true` 可将某技能排除出 `<available_skills>`（模型不会自动调用它），但仍可显式调用：REPL 用 `/skill <name>`，TUI 从 `/skill` 弹层选中它并填参数。

---

## 插件

外部插件从 `$PIGO_HOME/plugins`（默认 `~/.pigo/plugins`）发现：

- 容错发现——启动失败的插件会被记录并跳过。
- 插件可提供额外工具，并订阅 Agent 生命周期事件。
- `--no-tools` 会整体跳过插件发现。

---

## Hooks

Hooks 让你在 Agent 生命周期的关键节点运行**自定义 shell 命令**，无需写 Go 或编译插件即可拦截、注入或观察 Agent 行为（对标 Claude Code 的 hooks）。命令以你**当前用户身份**执行，默认由 pigo 内置的 Bash 解释器运行（不要求系统安装 bash/sh；`git`、`curl` 等外部程序仍按 PATH 调用），通过 stdin 收到一份 JSON、通过退出码与 stdout JSON 影响 Agent。

### Hook 点一览（9 个）

| 事件 | 触发时机 | 能否阻断 | 关键输入字段 |
|------|---------|:-------:|-------------|
| `PreToolUse` | 工具执行前 | ✅ | `tool_name`, `tool_input` |
| `PostToolUse` | 工具执行后 | 反馈 | `tool_name`, `tool_input`, `tool_response` |
| `UserPromptSubmit` | 用户提交 prompt 后、进入模型前 | ✅ | `prompt` |
| `Stop` | 主 Agent 一轮自然结束时 | ✅（要求继续） | `stop_reason` |
| `SubagentStop` | 子 Agent 结束时 | ✅（要求继续） | `stop_reason` |
| `SessionStart` | 会话开始 / 恢复 | 注入 | `source`（`startup`/`resume`） |
| `SessionEnd` | 会话结束 | 观察 | `stop_reason` |
| `PreCompact` | 上下文压缩前 | 观察 | `trigger`（`manual`/`auto`） |
| `Notification` | Agent 发出通知时 | 观察 | `message` |

### 输入 JSON（写入 hook 的 stdin）

pigo 向 hook 命令的 stdin 写入**单行 JSON**。只包含可观察、非敏感字段，**绝不包含 API Key 或任何凭证**。按事件类型只携带相关字段：

```json
{
  "event_type": "PreToolUse",
  "session_id": "0f9d…",
  "project_dir": "/path/to/repo",
  "tool_name": "bash",
  "tool_input": { "command": "rm -rf /" }
}
```

| 字段 | 说明 |
|------|------|
| `event_type` | 事件名（见上表） |
| `session_id` | 会话 id（子 Agent 无会话时省略） |
| `project_dir` | 当前工作目录 |
| `tool_name` / `tool_input` | 工具名与入参（Pre/PostToolUse） |
| `tool_response` | 工具返回（PostToolUse） |
| `prompt` | 用户输入（UserPromptSubmit） |
| `stop_reason` | 结束原因（Stop/SessionEnd） |
| `source` | `startup` 或 `resume`（SessionStart） |
| `trigger` | `manual` 或 `auto`（PreCompact） |
| `message` | 通知内容（Notification） |

### 输出协议（退出码 + stdout JSON）

hook 通过**退出码**给出决定：

- **`0`**：放行。若 stdout 是合法 JSON，则按下表解析；非 JSON 视为无操作。
- **`2`**：阻断。stderr 作为阻断原因（等价于 stdout 输出 `{"decision":"block"}`）。
- **其它非 0**：执行失败，记录警告并对阻断型 hook **fail-open**（不阻断 Agent）。

退出码 0 时，可选地在 stdout 打印 JSON 精细控制：

| 字段 | 类型 | 作用 |
|------|------|------|
| `decision` | string | `"block"` 阻断；`"approve"` 或空放行 |
| `reason` | string | 阻断原因 / 反馈文本 |
| `additionalContext` | string | 注入给模型的额外上下文（UserPromptSubmit / SessionStart） |
| `continue` | bool | `false` 等价于阻断 |
| `updatedInput` | object | 仅 PreToolUse：改写工具入参后再执行 |

多个 hook 命中同一事件时：任一阻断即阻断；`additionalContext` 按顺序累加；`updatedInput` 以最后一个为准。每个 hook 默认 60s 超时（`timeout` 字段可覆盖），超时按失败处理。

### Matcher 规则

`matcher` 仅对带工具名的事件（Pre/PostToolUse）生效，语义对标 Claude Code：

- 空或 `"*"`：匹配所有工具。
- 精确工具名（如 `bash`）：只匹配该工具。
- `"|"` 分隔列表（如 `bash|write|edit`）：匹配其中任一。
- 其它：作为 **Go 正则**对工具名求值（如 `"Notebook.*"`）。

不带工具名的事件（UserPromptSubmit、Stop、SessionStart 等）忽略 matcher，全部 hook 触发。

### 分层配置

hook 配置写在 `config.json` 的 `hooks` 字段，按 `event → [{matcher, hooks}]` 组织。多层配置**按事件追加合并**（默认 < 全局 < 项目 < 环境），优先级低的先执行：

- **全局**：`$PIGO_HOME/config.json`（默认 `~/.pigo/config.json`），对所有项目生效。
- **项目**：`./.pigo/config.json`，**仅当项目被信任时加载**（见下方安全须知）。

```jsonc
// ~/.pigo/config.json —— 全局：所有会话都注入 git 分支
{
  "hooks": {
    "UserPromptSubmit": [
      { "hooks": [{ "type": "command", "command": "~/.pigo/hooks/inject-branch.sh" }] }
    ]
  }
}
```

```jsonc
// ./.pigo/config.json —— 项目级：仅本仓库拦截危险命令、写文件后跑格式化
{
  "hooks": {
    "PreToolUse": [
      { "matcher": "bash", "hooks": [{ "type": "command", "command": "./.pigo/hooks/block-rm-rf.sh" }] }
    ],
    "PostToolUse": [
      { "matcher": "write|edit", "hooks": [{ "type": "command", "command": "./.pigo/hooks/gofmt.sh", "timeout": 30 }] }
    ]
  }
}
```

单个 hook 条目字段：`type`（当前为 `"command"`，可省略）、`command`（要执行的 shell 命令）、`timeout`（秒，默认 60，非正数忽略）。

### 可运行示例

以下脚本记得 `chmod +x`。

**1. PreToolUse — 拦截 `rm -rf`**（退出码 2 阻断，stderr 作为原因）：

```bash
#!/usr/bin/env bash
# ~/.pigo/hooks/block-rm-rf.sh
payload=$(cat)
cmd=$(printf '%s' "$payload" | jq -r '.tool_input.command // ""')
if printf '%s' "$cmd" | grep -Eq 'rm[[:space:]]+(-[a-zA-Z]*r[a-zA-Z]*[[:space:]]+)*-?[a-zA-Z]*f'; then
  echo "blocked: 'rm -rf' is not allowed by project policy" >&2
  exit 2
fi
exit 0
```

**2. UserPromptSubmit — 注入当前 git 分支**（退出码 0 + stdout JSON 的 `additionalContext`）：

```bash
#!/usr/bin/env bash
# ~/.pigo/hooks/inject-branch.sh
branch=$(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo "no-git")
printf '{"additionalContext": "Current git branch: %s"}\n' "$branch"
exit 0
```

**3. PostToolUse — 写文件后跑格式化**（观察型，读 `tool_input` 里的路径）：

```bash
#!/usr/bin/env bash
# ~/.pigo/hooks/gofmt.sh
payload=$(cat)
path=$(printf '%s' "$payload" | jq -r '.tool_input.path // .tool_input.file_path // ""')
case "$path" in
  *.go) [ -f "$path" ] && gofmt -w "$path" ;;
esac
exit 0
```

### 安全须知

- **以当前用户身份执行**：hook 就是普通 shell 命令，拥有你本人的全部权限。只配置你信任的命令，谨慎对待第三方脚本。
- **payload 不含凭证**：写入 hook stdin 的 JSON 只有可观察的非敏感字段，**绝不包含 API Key 或任何凭证**。
- **项目级 hook 仅受信任项目启用**：`./.pigo/config.json` 里的 hook 只有当项目被信任（`--approve` 或信任存储记录）时才加载；不受信任的目录一律忽略项目级 hook，避免克隆仓库即执行任意命令（fail-closed）。

---

## 包管理

安装 pi 生态的包（extension / skill / prompt / theme）。`install` 需要 PATH 上有 `npm`。

```bash
# 安装（仅支持 npm: 源，支持 scoped 包与指定版本）
pigo install npm:pi-mcp-adapter
pigo install npm:@scope/name@1.2.3

# 列出已安装的包
pigo list

# 更新指定包到 npm 最新版本（可多个）
pigo update pi-mcp-adapter

# 卸载
pigo uninstall pi-mcp-adapter
```

> 注意：不带包名的 `pigo update`（以及 `pigo update --check` 等仅带标志的调用）**不再更新全部已装包**，而是自更新 pigo 二进制本身（见下文「自更新」）。更新全部包请逐个执行 `pigo update <包名>`。

包类型（`extension` / `skill` / `prompt` / `theme`）会分别分发到对应目录，安装记录写入 lockfile。

---

## 自更新

`pigo` 可以把自身二进制升级到 GitHub Release 上的最新版本。无参数的 `pigo update`（或仅带标志的调用，如 `pigo update --check`）会走自更新路径；带包名时才是包更新。

```bash
# 检查并自更新 pigo 二进制到最新 Release
pigo update
```

- 与包更新的路由区分完全由参数决定：任一不以 `-` 开头的参数视为包名 → 包更新；否则（无参数或仅标志）→ 自更新。
- 进入交互式 TUI 时，pigo 会在后台异步检查最新 Release（24h 缓存于 `$PIGO_HOME/update-check.json`），有新版本时在启动横幅提示 `Run pigo update to upgrade`；`dev` 构建不检查。
- 自更新会下载对应平台的最新二进制并原地替换当前可执行文件；若目标路径需要更高权限，会提示改用 `sudo` 重试。

---

## 发布（Release）

使用 [goreleaser](https://goreleaser.com) 构建跨平台二进制并发布到 GitHub Release。

```bash
# 校验配置
goreleaser check

# 本地试跑（快照，不发布）
goreleaser release --snapshot --clean

# 正式发布：打 tag 并推送，GitHub Actions 自动触发
git tag -a v0.2.0 -m "v0.2.0"
git push origin v0.2.0
```

推送 `v*` tag 会触发 `.github/workflows/release.yml`，由 goreleaser 构建 Linux/macOS/Windows × amd64/arm64 的归档包、生成 checksums 并创建 Release。版本号 / commit / 构建时间通过 `-ldflags` 注入 `main` 包，可用 `pigo --version` 查看。

---

## 目录与环境变量

| 变量 / 路径 | 用途 |
|-------------|------|
| `PIGO_HOME` | 覆盖 `~/.pigo` 基础目录（影响 plugins、commands、prompts，以及 host 状态目录：`pigo serve` / `pigo attach` 的 socket、token、状态文件） |
| `PIGO_SKILLS_DIR` | 覆盖技能目录（默认 `~/.agents/skills`） |
| `PIGO_PERF` / `PIGO_PERF_LOG` | 性能观测：每次 run 结束时打印一行汇总 / 追加一行 JSON 报告（见[性能观测](#性能观测perf)） |
| `~/.pigo/sessions` | 会话存储（JSONL） |
| `~/.pigo/server.sock` / `.token` / `.json` | `pigo serve` 的 endpoint（POSIX 上是 unix socket 文件）、bearer token（POSIX 0600，Windows 仅当前用户 DACL）与状态文件；Windows 上 endpoint 是命名管道，不落盘。状态文件在启用 `--http` 时还带 `http:{addr, scheme, tls}` 块（内核实际绑定的地址与 scheme，不含 token 或 lease） |
| `~/.pigo/http.token` / `http.observer.token` | `pigo serve --http` 的 HTTP owner / observer bearer token（POSIX 0600，Windows 仅当前用户 DACL）；启用 `--http` 时启动生成，干净退出 / `pigo serve stop` 时随其它文件一起删除（`--http-token-file` / `--http-observer-token-file` 指定的外部文件不归 host 管，不会被删）。启动日志与 `serve status` 只打印路径，从不打印值 |
| `~/.pigo/server.lock` | `pigo serve` 的单实例建议锁（进程存活期间持有；残留文件不带锁，不阻塞下一次启动） |
| `~/.pigo/server.log` | `pigo serve --daemon` 的 stdout/stderr |
| `~/.pigo/plugins` | 外部插件 |
| `~/.pigo/prompts` | 提示词模板（pi 对齐；`pigo install` 的安装目标） |
| `~/.pigo/commands` | 用户自定义命令模板（legacy，仍加载） |
| `.pigo/prompts` | 项目级提示词模板（仅当项目受信任时加载） |
| `~/.config/pigo/config.toml` 的 `prompts` | 配置追加的模板来源（settings tier） |
| `--prompt-template <path>` | CLI 追加的模板来源（cli tier，可重复） |
| `<PROVIDER>_API_KEY` | 各 Provider 的 API Key（见[模型与 Provider](#模型与-provider)） |
| `OSC7577_TOKEN` | 支持 OSC 7577（Program Resume）的终端为本进程设置的签名 token；只由终端设置、由渲染层读取并用于签名，pigo 代码不读取、不记录、不转发（见[终端集成](#终端集成osc-7501--osc-7577)） |

### 内置 Provider 一览（`--provider`）

`--provider <name>` 直接选中某个内置 Provider，使用其默认 base URL、协议与 API Key 环境变量（可用 `--base-url` 或 `<PROVIDER>_BASE_URL` 覆盖，`--api-key` 或对应环境变量提供 Key）。下表与注册表 `internal/provider/registry.go` 保持一致，`pigo --help` 也会列出同样的清单。

| provider | 环境变量（按优先级） | 默认 base_url | 协议 |
|----------|----------------------|---------------|------|
| `anthropic` | `ANTHROPIC_OAUTH_TOKEN` / `ANTHROPIC_API_KEY` / `CLAUDE_API_KEY` | `https://api.anthropic.com/v1` | anthropic |
| `openai` | `OPENAI_API_KEY` | `https://api.openai.com/v1` | openai |
| `ant-ling` | `ANT_LING_API_KEY` | `https://api.ant-ling.com/v1` | openai |
| `deepseek` | `DEEPSEEK_API_KEY` | `https://api.deepseek.com` | openai |
| `nvidia` | `NVIDIA_API_KEY` / `NVIDIA_NIM_API_KEY` | `https://integrate.api.nvidia.com/v1` | openai |
| `google` | `GEMINI_API_KEY` / `GOOGLE_API_KEY` | `https://generativelanguage.googleapis.com/v1beta` | openai |
| `groq` | `GROQ_API_KEY` | `https://api.groq.com/openai/v1` | openai |
| `cerebras` | `CEREBRAS_API_KEY` | `https://api.cerebras.ai/v1` | openai |
| `xai` | `XAI_API_KEY` | `https://api.x.ai/v1` | openai |
| `openrouter` | `OPENROUTER_API_KEY` | `https://openrouter.ai/api/v1` | openai |
| `vercel-ai-gateway` | `AI_GATEWAY_API_KEY` | `https://ai-gateway.vercel.sh` | openai |
| `zai` | `ZAI_API_KEY` | `https://api.z.ai/api/coding/paas/v4` | openai |
| `zai-coding-cn` | `ZAI_CODING_CN_API_KEY` | `https://open.bigmodel.cn/api/coding/paas/v4` | openai |
| `mistral` | `MISTRAL_API_KEY` | `https://api.mistral.ai` | openai |
| `minimax` | `MINIMAX_API_KEY` | `https://api.minimax.io/anthropic/v1` | anthropic |
| `minimax-cn` | `MINIMAX_CN_API_KEY` | `https://api.minimaxi.com/anthropic/v1` | anthropic |
| `moonshotai` | `MOONSHOT_API_KEY` | `https://api.moonshot.ai/v1` | openai |
| `moonshotai-cn` | `MOONSHOT_API_KEY` | `https://api.moonshot.cn/v1` | openai |
| `huggingface` | `HF_TOKEN` | `https://router.huggingface.co/v1` | openai |
| `fireworks` | `FIREWORKS_API_KEY` | `https://api.fireworks.ai/inference` | openai |
| `together` | `TOGETHER_API_KEY` | `https://api.together.ai/v1` | openai |
| `novita` | `NOVITA_API_KEY` | `https://api.novita.ai/openai/v1` | openai |
| `opencode` | `OPENCODE_API_KEY` | `https://opencode.ai/zen/v1` | openai |
| `opencode-go` | `OPENCODE_API_KEY` | `https://opencode.ai/zen/go/v1` | openai |
| `kimi-coding` | `KIMI_API_KEY` | `https://api.kimi.com/coding/v1` | openai |
| `xiaomi` | `XIAOMI_API_KEY` | `https://api.xiaomimimo.com/v1` | openai |
| `xiaomi-token-plan-cn` | `XIAOMI_TOKEN_PLAN_CN_API_KEY` | `https://token-plan-cn.xiaomimimo.com/v1` | openai |
| `xiaomi-token-plan-ams` | `XIAOMI_TOKEN_PLAN_AMS_API_KEY` | `https://token-plan-ams.xiaomimimo.com/v1` | openai |
| `xiaomi-token-plan-sgp` | `XIAOMI_TOKEN_PLAN_SGP_API_KEY` | `https://token-plan-sgp.xiaomimimo.com/v1` | openai |
| `qianfan` | `QIANFAN_API_KEY` | `https://qianfan.baidubce.com/v2` | openai |
| `volcengine` | `ARK_API_KEY` / `VOLCENGINE_API_KEY` | `https://ark.cn-beijing.volces.com/api/v3` | openai |
| `dashscope` | `DASHSCOPE_API_KEY` | `https://dashscope.aliyuncs.com/compatible-mode/v1` | openai |
| `hunyuan` | `HUNYUAN_API_KEY` | `https://api.hunyuan.cloud.tencent.com/v1` | openai |
| `azure-openai-responses` | `AZURE_OPENAI_API_KEY`（+ `AZURE_OPENAI_BASE_URL` / `AZURE_OPENAI_RESOURCE_NAME`） | 由环境变量拼接 | openai（Azure） |
| `amazon-bedrock` | `AWS_BEARER_TOKEN_BEDROCK`（或 `AWS_PROFILE` / `AWS_ACCESS_KEY_ID`+`AWS_SECRET_ACCESS_KEY`；`AWS_REGION` 默认 `us-east-1`） | `https://bedrock-runtime.{AWS_REGION}.amazonaws.com` | anthropic |
| `google-vertex` | `GOOGLE_CLOUD_API_KEY`（或 ADC）+ `GOOGLE_CLOUD_PROJECT` + `GOOGLE_CLOUD_LOCATION` | `https://{location}-aiplatform.googleapis.com` | openai |
| `cloudflare-workers-ai` | `CLOUDFLARE_API_KEY` + `CLOUDFLARE_ACCOUNT_ID` | `https://api.cloudflare.com/client/v4/accounts/{account_id}/ai/v1` | openai |
| `cloudflare-ai-gateway` | `CLOUDFLARE_API_KEY` + `CLOUDFLARE_ACCOUNT_ID` + `CLOUDFLARE_GATEWAY_ID` | `https://gateway.ai.cloudflare.com/v1/{account_id}/{gateway_id}/anthropic` | anthropic |

> base_url 覆盖优先级：`--base-url` > provider 专有 `*_BASE_URL` 环境变量 > 泛化 `<PROVIDER>_BASE_URL`（provider 名大写、`-` 转 `_`）> 注册表默认值。任意 Provider 也支持泛化的 `<PROVIDER>_API_KEY` 约定作为 Key 回退。

> 火山方舟（`volcengine`）部分模型需以「推理接入点 ID（endpoint id）」而非模型名调用，此时用 `-m <endpoint-id>` 指定即可；本仓库预置的 `doubao-seed-1-6` 走模型名方式。

> OpenCode（`opencode` / `opencode-go`）：聊天路由在 `/v1` 下，且每个推理请求必须带 `x-opencode-session` 头 —— 两条都是网关的线路要求，已内置在注册表里，所以只导出 `OPENCODE_API_KEY` 就能用（`opencode-go` 是订阅方案，`opencode` 是 Zen；两者共用同一个 Key）。注意它的模型 id 与第一方家族同名（`glm-*`、`kimi-*`、`deepseek-*`、`qwen-*`、`minimax-*`、`mimo-*`、`claude-*`、`gpt-*`、`grok-*`、`gemini-*`），裸 `-m` 会解析到第一方 Provider，所以要显式指定网关：`pigo --provider opencode-go -m glm-5.4 -p "..."`。`--protocol openai --base-url ...` 这类自定义端点写法不走注册表，不带这个头。

---

## 持续集成与长稳测试

两个工作流，长稳的实现只写一份：`soak.yml` 用 `workflow_call` 被 `ci.yml` 调用，所以「每次提交跑的长稳」和「定时跑的长稳」是同一段代码，不会漂移。

| 工作流 | 触发 | 内容 | 耗时 |
|---|---|---|---|
| `.github/workflows/ci.yml` | 每次 commit（所有分支）、所有 PR | 辅助脚本自测 → `gofmt` 检查 → `go build` → `go vet` → `go test -race` → **10 分钟长稳**（`-race` 版 pigo）→ 进程内长稳（5 包：`agenthost` / `acp` / 本地 TUI / `hostremote` / `hostserver`）→ ubuntu/windows 各一轮短时 longstay 冒烟 | 约 15 分钟 |
| `.github/workflows/soak.yml` | 每天北京时间 09:30（UTC 01:30），也可手动触发或由 `ci.yml` 调用 | 同样是先构建、vet、全量测试，再跑长稳；**定时那一轮跑满 2 小时**，手动可指定 10m～5h | 2 小时（定时） |

长稳分两层：`longstay` 在真实 `pigo serve` 守护进程、socket/命名管道和多客户端抖动上跑满请求时长；进程内长稳（`PIGO_SOAK=1 go test -race -run '^TestSoak_' ./internal/agenthost/ ./internal/acp/ ./internal/cli/tui/ ./internal/hostremote/ ./internal/hostserver/`）在同一个 `-race` 进程里并行驱动五个包，覆盖 longstay 触达不到的路径：`agenthost` 状态机与生命周期、`internal/acp` 的 ACP stdio server（真实 host + JSON-RPC + 权限/提问/加载恢复/列表分页/取消与错误恢复）、本地 Bubble Tea 事件循环（帧桥、ask 面板、工具视图键盘交接、斜杠命令、维护操作与 Close，以及每帧 OSC 7501 状态与 OSC 7577 恢复记录的生命周期）、`internal/hostremote` 适配器（真实 `hostmanager` + `hosthttp` + `hostclient` 之上）、`internal/hostserver` 的 socket 与 HTTP/SSE 传输，以及 `internal/cli/tui` 里走完整远程栈的远程 TUI（`pigo attach --tui` 路径）。上限 2 分钟，避免把 CI 的 soak job 明显拉长。进程内长稳固定种子（`PIGO_SOAK_SEED`，默认 1）：`agenthost`、`internal/acp`、`hostremote`、`hostserver` 按种子确定场景顺序，本地与远程 TUI 按种子确定变体与动作选择（其每轮动作数依赖实际帧流，故不是逐字节可重放），失败后以同一颗种子加长时长重跑即可复现问题路径；longstay 只有在显式传 `-seed` 时才确定（CI 的 `seed` 输入会传下去），不传就按时间取种子——那一轮真正用的种子记在 `summary.json` 的 `seed` 字段里，失败 issue 的复现命令会带上 `-seed <该值>`，所以 nightly 的失败一样能原样重跑。

### 为什么每次提交都要跑长稳

20 秒的冒烟只能证明链路没断。并发、重连、接管、压缩这类问题往往要跑上几分钟才现形，只靠每天定时那一轮，引入问题的提交早就混进 master 了。所以 CI 里的长稳是 10 分钟，和其它检查并行；它排在 `test` 之后，单测不过就不会白占这十分钟。

定时那一轮照样保留，而且跑满 2 小时：代码没变的日子也能暴露偶发问题（runner 抖动、外部依赖变化、测试自身的 flaky），而十分钟只够走完常见路径——长会话压缩、反复重连接管、慢泄漏都要更长时间才显形。定时下限写在工作流里，改小了会当场失败而不是悄悄退化成冒烟。它占用的是独立的并发队列，不会把当天 push 上来的 CI 长稳堵在 pending 里。

### 长稳的执行顺序

1. **时长前置校验**：`-duration` 必须在 10m..5h 之间（单个 job 跑不完更长的），越界直接失败并上报；定时触发时下限提高到 **2h**，把 2 小时变成硬性要求而不是默认值。下限写死在脚本里，手动触发时改成 30s 一样会被拦下来。
2. **冒烟**：`go build ./...`、`go vet ./...`、`go test -race ./...`。这一层不过就不进长稳，不为一次编译错误白占十分钟 runner。
3. **构建受测二进制**：默认 `go build -race -o pigo-soak ./cmd/pigo`，让数据竞争从「偶发线上问题」变成当场失败；长稳进程另设 `GORACE=halt_on_error=1`，一旦检测到竞争立即退出并留下完整竞争栈。
4. **跑 longstay**：`./longstay -duration … -pigo ./pigo-soak`。外层 `timeout --signal=INT` 只是安全网：harness 自己按 `-duration` 停止并做优雅关闭，只有卡死时才在 120s 后强杀。
5. **提前退出判定**：longstay 把 SIGINT 视为正常停止（交互使用时这是对的），因此工作流按**墙钟时长**兜底——跑不满请求时长就判失败，即使 `summary.json` 写着 `pass: true`。
6. **跑进程内长稳**：`PIGO_SOAK=1 PIGO_SOAK_DURATION=… go test -race -v -run '^TestSoak_' ./internal/agenthost/ ./internal/acp/ ./internal/cli/tui/ ./internal/hostremote/ ./internal/hostserver/`，五个包并行，最长 2 分钟；`-v` 让每个包末尾那行计数（`agenthost soak: rounds=…` / `acp soak: rounds=…` / `tui soak: cycles=…` / `hostremote soak: rounds=…` / `hostserver soak: rounds=…` / `tui remote soak: cycles=…`）进日志，日志里六行都在才算这一步真跑过（`-run` 匹配不到测试时 `go test` 也会退出 0）；真正的时长轴由 longstay 负责。`TestSoak_HostLifecycle` 循环覆盖提交/排队/取消、compact/rebuild/reload、会话切换、配置代际与报告窗口、`/sh`、MCP/技能、交互工具附着与 detach、question 工具、自动压缩、保存失败警告、子 Agent 关停与多种 Close 路径；`TestSoak_ACPServer`（`internal/acp`）在真实 host 与 JSON-RPC 管道上循环覆盖流式文本/思考、权限与提问、模式/配置、只读、FIFO 取消、加载恢复、列表分页与协议错误恢复；`TestSoak_TUIEventLoop` 用真实 host + 环回网关 + tea 命令泵随机发送 prompt、斜杠命令、ask 回答/取消、工具视图按键、中断与 resize，并覆盖模型/技能/MCP/resume 选择器、工具视图键盘交接、reload 与芯片裁剪、粘性压缩重试、保存失败警告、状态栏抽屉点击与全量斜杠投影，同时持续校验 Snapshot 不变量与帧高度，并每帧断言 OSC 7501 状态与 OSC 7577 恢复记录（含「持久化 → `/new` → 新会话再次落盘」的切换与退出时 `done`/清除）；帧高度不只看 `View()` 的总行数（`clipFrameToHeight` 会把超高的装配从顶部裁掉，只看它等于什么都没校验），而是把各部件各自渲染的行数重新加起来，只要 `relayout` 给正文区留了行，装配就必须自己就放得下，不许靠裁剪；`TestSoak_RemoteHost`（`internal/hostremote`）在真实 `hostmanager` + `hosthttp` + `hostclient` 之上循环驱动远程适配器的附加/重建/租约与反向请求路径；`TestSoak_HostStack`（`internal/hostserver`）循环跑真实 host 的 socket 与 HTTP+SSE 传输（握手、租约、订阅、反向请求、关闭）；`TestSoak_TUIRemote`（`internal/cli/tui`）走完整远程 TUI 栈：一个真实 host 同时开 socket 与 HTTP+SSE，每轮新建连接与会话，经 `hostremote` 适配器驱动 TUI 的 read / question（ask 面板）/ write（权限面板允许或拒绝）/ 流式进行中中断四类流程，并插入随机 resize（校验帧高）、`/new` 与会话切换，每轮校验快照与附着不变量、有界关闭与事件通道关闭。

`race` 输入在可复用工作流里是字符串（`"true"`／`"false"`）而不是 boolean：GitHub 表达式在类型不同时按数字比较，`inputs.race == false` 在 `inputs` 整个为 null（定时触发）时也为真，会让定时任务悄悄关掉 `-race`。

### 失败自动开 issue

**定时与手动触发**的 run 失败时（含长稳本身失败）自动新建 issue；同一天（按北京时间）重复失败只在原 issue 下追加评论，避免刷屏。CI 调用时不报 issue：失败已经挂在对应的 commit／PR 上，再开一条只是把同一个信号说两遍；fork PR 的 token 还是只读的，写 issue 会让那一步变红。

issue 正文在失败现场一次性带齐能直接定位问题的信息，不需要先点进 run 日志或下载 artifact：

- **运行元数据**：失败步骤与 outcome、请求时长、触发事件（`schedule` / `workflow_dispatch`）、重跑次数（`run_attempt > 1` 时标出第几次）、分支、commit、Run ID、runner 平台、Go 版本、是否 `-race`、本次 `seed`、artifact 名称与下载链接（artifact 保留 14 天）
- **判据速览**：`summary.json` 里非零的零容忍／关键计数器（`protocolErrors`、`transportErrors`、`hostErrors`、`missingEvents`、`queueOverflows`、`replayTruncated`、`turnsUnverified`、`modelSwitchTurnsWrong`）；若 `pass=true` 或计数器全零，明确指出失败来自其它步骤或覆盖门槛
- **步骤结果表**：每个步骤的 `outcome` 与实际耗时（秒）；跳过的步骤用 `—` 占位
- **本轮指标**：完整的 `summary.json` 指标表（`protocolErrors`、`transportErrors`、`hostErrors`、`missingEvents` 等）
- **运行配置**：`config.json` 的关键参数（Duration、Seed、Scenario、并发、注入率、工具集合、`ModelSwitchEvery` 等），时长字段换算成秒
- **失败要点**：从失败步骤日志里去重摘出的关键行（`--- FAIL`、断言所在的 `_test.go` 行、`panic:`、`WARNING: DATA RACE`、Actions `::error::`、编译／vet 错误），最多 40 行
- **协议违例**：种类计数（兼容 JSON 的 `{"kind":...}` 与文本的 `protocol_error kind=...` 两种写法）、`summary.json` 计数与导出的前 8 条原文；导出文件截到 200 条时明确说明
- **分标签日志小节**：每个真正失败的步骤各带自己的日志尾部（构建／vet／测试／构建 pigo／构建 longstay／长稳／进程内长稳）；longstay 失败时附带 `longstay.log`、host `server.log` 与最近事件尾部；同一路径只渲染一次
- **本地复现命令**（含 `-race` 构建步骤；longstay 一层还会带上 `summary.json` 记下的 `-seed`；只有进程内长稳失败时换成进程内复现命令）
- 正文超过 GitHub issue 65536 字符上限时在行边界截断并注明，同时把完整正文 `soak-report.md` 一并放进 artifact

每个可能失败的步骤都通过 `.github/scripts/step-run.sh` 留下 `step-<id>.log` 与 `step-<id>.elapsed`；`Collect step results` 把它们汇总为 `evidence/steps.tsv`。`Render failure report` 在 `Upload evidence` **之前**运行，所以 issue 链接指向的 artifact 里已经包含同一份 `soak-report.md` 与各步骤日志。

上报逻辑在 `.github/scripts/soak-failure-issue.sh`，渲染在 `soak-report.sh`，步骤日志包装在 `step-run.sh`，三者都由 `.github/scripts/selftest.sh` 覆盖（含新参数、重复日志去重、截断守卫与 `soak.yml` 契约断言），并由 CI 的 `Helper scripts` job 在每次提交上跑一遍——上报路径本身也在 CI 里被测试。

> artifact 只收脱敏文件（`summary.json`、`config.json`、各步骤日志、`steps.tsv`、`soak-report.md` 与 `events.jsonl`／`server.log` 的尾部）。`home/` 目录含 `server.token` 与 session 提示词，公开仓库的 artifact 谁都能下载，因此不上传，见 [e2e/longstay/README.md](e2e/longstay/README.md) 的安全提示。

本地等价命令：

```bash
# 辅助脚本自测
bash .github/scripts/selftest.sh

# 与 CI 冒烟等价（分钟级）
go tool longstay -duration 20s -seed 42 -initial-clients 2 -max-clients 4 \
  -avg-tool-calls 6 -calls-per-stage 2 -output e2e-results/ci-smoke

# 与 CI 的 10 分钟长稳等价（复现 nightly 失败时把 -seed 换成 summary.json 里的 seed）
go build -race -o pigo-soak ./cmd/pigo
GORACE=halt_on_error=1 go tool longstay -duration 10m -pigo ./pigo-soak -output e2e-results/soak

# 进程内长稳（5 包；本地冒烟 30s；CI 取请求时长与 2 分钟的较小值）
PIGO_SOAK=1 PIGO_SOAK_DURATION=30s PIGO_SOAK_SEED=1 \
  go test -race -run '^TestSoak_' -count=1 ./internal/agenthost/ ./internal/acp/ ./internal/cli/tui/ ./internal/hostremote/ ./internal/hostserver/

# 单跑 ACP 长稳（例如只改了 internal/acp 时）
PIGO_SOAK=1 PIGO_SOAK_DURATION=30s PIGO_SOAK_SEED=1 \
  go test -race -v -run '^TestSoak_ACPServer$' ./internal/acp/

# 单跑远程 TUI 长稳（例如只改了 hostremote / hostserver / 远程 TUI 时）
PIGO_SOAK=1 PIGO_SOAK_DURATION=30s PIGO_SOAK_SEED=1 \
  go test -race -v -run '^TestSoak_TUIRemote$' ./internal/cli/tui/
```

---

## 安全说明

- pigo 会向解析出的 Provider 端点发起外部网络请求。
- `bash` / `write` / `edit` 会在本地产生副作用，仅由项目信任机制把关；`--approve` 会跳过逐次确认，请在受信任的目录中使用，权衡便利与安全。
- 处理来自文件、命令输出、网页等外部来源的内容时应视为不可信数据。
- 需要操作系统级隔离时，参见 [docs/sandboxing.md](docs/sandboxing.md)：Docker 整进程、micro-VM、进程级策略沙箱三种模式与 trust/tool-policy 的组合矩阵。

---

## 许可证

参见仓库根目录的 [LICENSE](LICENSE)。
