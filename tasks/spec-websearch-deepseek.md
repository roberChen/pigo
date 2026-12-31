# DeepSeek Search API 接入 `websearch` 设计

- 基线：`157fd34`（`master`）
- 范围：给 `internal/agenttool` 的 `websearch` 增加 DeepSeek Search API 文本搜索后端
- 参考：DeepSeek 官方文档 `https://api-docs.deepseek.com/guides/search` 与 `https://api-docs.deepseek.com/api/search/`

## 1. 目标

当环境中配置了 `DEEPSEEK_API_KEY` 时，`websearch` 可以直接使用 DeepSeek 的官方 Search API 进行联网文本搜索，而不需要额外安装或部署搜索服务。复用现有工具的参数（`query`、`count`、`allowed_domains`、`blocked_domains`）和输出格式（标题 / URL / 摘要），不改变 `websearch` 的工具名和调用契约。

## 2. DeepSeek Search API 契约

- Endpoint：`POST https://api.deepseek.com/v1/tools/search`
- 认证：`Authorization: Bearer <DEEPSEEK_API_KEY>`；`Content-Type: application/json`
- 请求字段（文本搜索）：
  - `query`：必填，1..10000 Unicode 字符，不能全空白
  - `count`：可选，1..50，默认 10
  - `need_content`：可选 bool，默认 false；本实现省略（不请求整页正文）
  - `ori_question`、`localization`：本实现不使用
  - `type`：本实现固定走文本搜索（省略时默认 `text`）
- 成功响应（HTTP 200）：`{"type":"text","results":[...]}`；每条结果必有 `title`、`url`、`snippet`、`summary`（`snippet`/`summary` 可能为空字符串），另有 `content`、`site_name`、`site_icon`、`date`、`authority`、`rerank_score` 等字段（其中 `site_name`/`site_icon`/`date` 可为 `null`）；空结果返回 `results: []`
- 错误响应：非 2xx 遵循 OpenAI-compatible `{"error":{"message":"...","type":"...","param":null,"code":"..."}}`；408/429/5xx 可重试，402 余额不足，其余 4xx 不应盲目重试（§5 说明：这些是 API 语义说明，pigo 工具层不实现自动重试/故障转移）
- 计费：仅 HTTP 200 且 `results` 非空的请求按成功请求计费（文档为 $0.75 / 1000 successful requests）；使用 `DEEPSEEK_API_KEY` 会切换到该付费后端，README 需说明

## 3. 后端选择

`selectSearchBackend` 按以下优先顺序选择第一个有凭证的后端：

1. `TAVILY_API_KEY` → `tavily`（保留既有首选）
2. `BRAVE_API_KEY` → `brave`（保留既有第二优先级）
3. `DEEPSEEK_API_KEY` → `deepseek`（新增；凭证 trim 后非空即启用）
4. 无匹配 → `duckduckgo`（无 key 最后兜底）

理由：Tavily/Brave 是专门的搜索凭证，保留其既有优先级；DeepSeek 是模型 API 凭证，在有专门搜索 key 时不抢占，但只有 DeepSeek key 时替代无 key HTML 兜底，提供更稳定的官方搜索接口。`DEEPSEEK_API_KEY` 与 DeepSeek 模型 provider 使用同一个 key；README 要明确说明这会让 websearch 走 DeepSeek 付费 Search API，401/402 等错误不回退 DuckDuckGo。

限制（F1/F2 审查确认）：本后端仅由 `DEEPSEEK_API_KEY` 环境变量触发；通过 `--api-key`、config `api_key` 或 credential 引用配置的 DeepSeek provider 凭证不会启用 websearch 的 DeepSeek 后端（当前 `WebSearchTool` 只读取 `getenv`）。README 需写明该限制。

## 4. 请求与结果映射

新增 `deepSeekBackend`（实现 `searchBackend` 接口）：

- `name()` 返回 `"deepseek"`
- `search(ctx, client, query, count)`：
  - 向 `https://api.deepseek.com/v1/tools/search` 发送 `POST`，JSON body 为 `{"query": query, "count": count}`；不设置 `need_content`，避免把整页正文拉入上下文
  - `count` 沿用工具现有归一化：default 5，max 10；有域名过滤时 over-fetch 为 `min(10, count*3)`，仍在 DeepSeek 的 1..50 范围内
  - 请求带 `Authorization: Bearer <key>` 与 `Content-Type: application/json`
  - 使用现有 `searchBodyLimit`（4 MiB）限制响应体，并检查非 2xx 状态，错误格式与 Tavily/Brave 一致：`HTTP <code>: <trimmed body>`
  - 解码响应，逐条映射：
    - `Title` ← `title`
    - `URL` ← `url`
    - `Snippet` ← 优先 `summary`（官方说明供模型阅读，600–800 字）；若 `summary` 为空则回退 `snippet`（供 UI 显示的短摘要）；仍为空则保留空字符串
  - 不把 `content` 或其他元数据写入现有 `searchResult`，保持输出与所有后端一致；`allowed_domains` / `blocked_domains` 继续由 `WebSearchTool.Execute` 统一后置过滤
- `searchResult`、`renderSearchResults`、域名过滤与 `Details.backend` 结构不变；`Details.backend` 对 DeepSeek 为 `"deepseek"`

## 5. 错误与边界

- `query` 空白：沿用现有 `websearch: query is required`，不发起网络请求
- HTTP 非 2xx：返回工具错误结果 `websearch: deepseek backend failed: HTTP <status>: <body>`（与其它后端一致，不重试、不切换后端；§2 的 408/429/5xx “可重试”只是 API 语义说明，不代表工具层会自动重试）
- 非法 JSON / 响应体过大 / 网络错误：由现有 `Execute` 包装为 `deepseek backend failed: ...`
- 响应中 `results` 为空：渲染 `(no results)`，不计为 Go 错误
- 不新增 HTTP 超时；沿用 `WebSearchTool.Execute` 的 `webSearchTimeout`（15s）
- 仅做文本搜索；不实现 DeepSeek 图片搜索（`text_to_image` / `image_to_image`）与 `need_content: true` 整页抓取（如需读全文，模型应继续使用 `webfetch`）

## 6. 测试（hermetic，无真实网络）

使用现有 fake `RoundTripper` 测试接缝：

1. `TestSelectSearchBackend` 新增用例：
   - 仅 `DEEPSEEK_API_KEY` → `deepseek`
   - `TAVILY_API_KEY` + `DEEPSEEK_API_KEY` → `tavily`（优先）
   - `BRAVE_API_KEY` + `DEEPSEEK_API_KEY` → `brave`（优先）
   - `DEEPSEEK_API_KEY` + 空 DuckDuckGo 场景 → `deepseek`
2. `TestWebSearchDeepSeek`：
   - 断言 method `POST`、host `api.deepseek.com`、path `/v1/tools/search`
   - 断言 `Authorization: Bearer <key>` 与 `Content-Type: application/json`
   - 解码请求体，断言 `query` 与 `count`（例如调用 `count: 3`）
   - 返回虚构响应：第一条 `summary` 非空，第二条 `summary` 为空但 `snippet` 非空；断言结果文本包含标题、URL、首条 summary、次条 snippet，且 `Details.backend == "deepseek"`、`via deepseek`
3. DeepSeek 边界：空结果 `(no results)`、`summary`/`snippet` 均空时不 panic 且无摘要行、200 非法 JSON 报 `deepseek backend failed`、非 2xx（如 402/429）同时断言状态码与 `deepseek backend failed`
4. count 归一化测试（当前仓库实际没有 count clamp 测试，本次补上）：默认 `count=0` → 请求 5；`count=11` → 请求 10；带 `allowed_domains` 且 `count=2` → 请求 `min(10, 2*3)=6`
5. 现有 Tavily / Brave / DuckDuckGo / 域名过滤 / 空 query / 其它后端错误测试保持不变

## 7. 文档

- `internal/agenttool/websearch_tool.go` 顶部注释与工具 `Description()` 增加 DeepSeek 后端
- `internal/agenttool/websearch_backends.go` 顶部注释增加 DeepSeek 后端，并按项目约定标注 `US-013` / `FR-13`
- `README.md` 的 `websearch` 工具表条目更新为四后端顺序，并注明 `DEEPSEEK_API_KEY` 会启用 DeepSeek 官方 Search API（按成功请求计费，需要余额；401/402 等错误不回退 DuckDuckGo；仅环境变量触发，`--api-key`/config/credential 不启用）
- `CHANGELOG.md` 的 `[Unreleased] / Added` 增加条目（英文）
- 其它文档若无后端清单则不改；不修改 `go.mod`

## 8. 非目标

- 不实现 DeepSeek 图片搜索（`text_to_image` / `image_to_image`）及图像结果渲染
- 不新增配置开关、UI 命令或强制后端选择参数
- 不改变现有 `websearch` JSON schema、结果格式、域名过滤语义或权限/Safety 分类
- 不实现自动重试或后端故障转移
