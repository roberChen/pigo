#!/usr/bin/env bash
# 生成冒烟/长稳失败的报告正文（Markdown），写 stdout。
#
# 用法: soak-report.sh --summary <summary.json> --run-url <url> [选项]
#   --summary       longstay 产物目录里的 summary.json（缺失时正文里注明）
#   --run-url       Actions run 链接
#   --run-id        Actions run id
#   --commit        触发本次运行的 commit sha
#   --ref           分支/tag 名
#   --duration      请求的长稳时长（如 2h）
#   --failed        失败的步骤名，逗号分隔
#   --log           附加到报告的日志文件；可重复。写成 <标签>=<路径> 时带小节标题
#   --protocol      protocol-errors.log；有内容时列出违例种类与前几条原文
#   --repro         复现命令
#   --steps         步骤结果 TSV（name<TAB>outcome<TAB>elapsed）；渲染成表格
#   --config        longstay 的 config.json；渲染本次运行参数
#   --event         触发事件（schedule / workflow_dispatch）
#   --attempt       GitHub run attempt（重跑次数 > 1 时标注）
#   --runner        runner 平台（如 Linux/X64）
#   --go-version    go version 输出
#   --race          race 开关（true / false）
#   --seed          本次运行的 seed（summary.json 缺失时的兜底）
#   --artifact-name artifact 名称
#   --artifact-url  artifact 链接（省略时用 <run-url>#artifacts）
#
# 只做渲染，不调用网络：这样正文可以在本地用 summary.json 直接检查，也让
# soak-failure-issue.sh 保持"决定是否开 issue"的单一职责。
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)

summary=""
run_url=""
run_id=""
commit=""
ref=""
duration=""
failed=""
protocol_file=""
repro=""
steps_file=""
config_file=""
event=""
attempt=""
runner=""
go_version=""
race=""
seed=""
artifact_name=""
artifact_url=""

log_labels=()
log_files=()

while [ $# -gt 0 ]; do
	case $1 in
	--summary) summary=${2:-}; shift 2 ;;
	--run-url) run_url=${2:-}; shift 2 ;;
	--run-id) run_id=${2:-}; shift 2 ;;
	--commit) commit=${2:-}; shift 2 ;;
	--ref) ref=${2:-}; shift 2 ;;
	--duration) duration=${2:-}; shift 2 ;;
	--failed) failed=${2:-}; shift 2 ;;
	--log)
		spec=${2:-}
		if [ -z "$spec" ]; then
			echo "soak-report: --log 需要一个文件路径" >&2
			exit 2
		fi
		if [[ $spec == *=* ]]; then
			log_labels+=("${spec%%=*}")
			log_files+=("${spec#*=}")
		else
			log_labels+=("日志尾部")
			log_files+=("$spec")
		fi
		shift 2
		;;
	--protocol) protocol_file=${2:-}; shift 2 ;;
	--repro) repro=${2:-}; shift 2 ;;
	--steps) steps_file=${2:-}; shift 2 ;;
	--config) config_file=${2:-}; shift 2 ;;
	--event) event=${2:-}; shift 2 ;;
	--attempt) attempt=${2:-}; shift 2 ;;
	--runner) runner=${2:-}; shift 2 ;;
	--go-version) go_version=${2:-}; shift 2 ;;
	--race) race=${2:-}; shift 2 ;;
	--seed) seed=${2:-}; shift 2 ;;
	--artifact-name) artifact_name=${2:-}; shift 2 ;;
	--artifact-url) artifact_url=${2:-}; shift 2 ;;
	*) echo "soak-report: 未知参数 $1" >&2; exit 2 ;;
	esac
done

# 日志最多附这么多行：issue 正文有大小上限（65536 字符），而长稳的日志动辄几十
# 万行。超出的部分留在 Actions artifact 里，报告只给"最像根因的尾巴"。
LOG_LINES=${SOAK_REPORT_LOG_LINES:-100}
# 单个日志小节的小样本上限；协议违例整文件最多 200 条，这里只给前几条。
SAMPLE_LINES=8
# 正文的总字节上限，超过时在行边界截断并在末尾说明，保证 gh issue 创建/评论
# 不会因为 65536 字符的硬上限而失败。
MAX_BODY_BYTES=${SOAK_REPORT_MAX_BYTES:-60000}

out=$(mktemp)
trap 'rm -f "$out"' EXIT

# 本次运行实际使用的 seed：优先取 summary.json（longstay 未传 -seed 时按时间生成），
# 缺失时退回调用方给的 --seed。
effective_seed=$seed
if [ -z "$effective_seed" ] && [ -n "$summary" ] && [ -f "$summary" ] && command -v jq >/dev/null 2>&1; then
	effective_seed=$(jq -r '.seed // empty' "$summary" 2>/dev/null || true)
fi

h1() {
	if [ -n "$run_url" ]; then
		echo "冒烟在 **${run_url}** 失败。"
	else
		echo "冒烟失败。"
	fi
}
h1 >>"$out"
echo >>"$out"

# ---- 运行元数据 ----
{
	echo "| 项目 | 值 |"
	echo "|---|---|"
	[ -n "$failed" ] && echo "| 失败步骤 | \`$failed\` |"
	[ -n "$duration" ] && echo "| 请求时长 | \`$duration\` |"
	[ -n "$event" ] && echo "| 触发事件 | \`$event\` |"
	[ -n "$attempt" ] && [ "$attempt" != "1" ] && echo "| Run 尝试 | 第 $attempt 次 |"
	[ -n "$ref" ] && echo "| 分支 | \`$ref\` |"
	if [ -n "$commit" ]; then
		echo "| Commit | \`${commit:0:12}\` |"
	fi
	[ -n "$run_id" ] && echo "| Run ID | \`$run_id\` |"
	[ -n "$runner" ] && echo "| Runner | \`$runner\` |"
	[ -n "$go_version" ] && echo "| Go | \`$go_version\` |"
	[ -n "$race" ] && echo "| Race | \`$race\` |"
	[ -n "$effective_seed" ] && echo "| Seed | \`$effective_seed\` |"
	if [ -n "$artifact_name" ]; then
		link=${artifact_url:-${run_url:+$run_url#artifacts}}
		if [ -n "$link" ]; then
			echo "| Artifact | \`$artifact_name\`（保留 14 天，[下载]($link)） |"
		else
			echo "| Artifact | \`$artifact_name\`（保留 14 天） |"
		fi
	fi
	echo
} >>"$out"

# ---- 判据速览：零容忍计数器里哪些非零 ----
# 看 issue 的人第一眼想知道"到底是哪条判据没过"，而不是从 30 行指标里自己找。
if [ -n "$summary" ] && [ -f "$summary" ] && command -v jq >/dev/null 2>&1; then
	verdict=$(jq -r '
		. as $o
		| ["protocolErrors", "transportErrors", "hostErrors", "missingEvents",
		   "queueOverflows", "replayTruncated", "turnsUnverified",
		   "modelSwitchTurnsWrong"]
		| map(select(($o[.] // 0) != 0) | "`\(.)=\($o[.])`")
		| join("、")
	' "$summary" 2>/dev/null || true)
	pass=$(jq -r 'if .pass == false then "false" elif .pass == true then "true" else "" end' "$summary" 2>/dev/null || true)
	if [ -n "$verdict" ] || [ -n "$pass" ]; then
		{
			echo "### 判据速览"
			echo
			if [ "$pass" = "true" ]; then
				echo "- \`summary.json\` 的 \`pass=true\`：longstay 自身通过，失败来自其它步骤（例如进程内长稳）。"
			elif [ "$pass" = "false" ]; then
				echo "- \`summary.json\` 的 \`pass=false\`。"
			fi
			[ -n "$verdict" ] && echo "- 非零的关键计数器：$verdict"
			if [ "$pass" = "false" ] && [ -z "$verdict" ]; then
				echo "- 关键计数器均为 0，问题可能出在步骤结果、覆盖门槛（\`prompts\` / \`completed\` / \`reconnects\` / \`peakClients\` / \`modelSwitchesVerified\` 等）或日志里。"
			fi
			echo
		} >>"$out"
	fi
fi

# ---- 步骤结果 ----
if [ -n "$steps_file" ] && [ -s "$steps_file" ]; then
	{
		echo "### 步骤结果"
		echo
		echo "| 步骤 | 结果 | 耗时 |"
		echo "|---|---|---|"
		while IFS=$'\t' read -r name outcome elapsed; do
			[ -n "$name" ] || continue
			[ -n "$outcome" ] || outcome="skipped"
			[ -n "$elapsed" ] || elapsed="—"
			echo "| $name | \`$outcome\` | $elapsed |"
		done <"$steps_file"
		echo
	} >>"$out"
fi

# ---- 本轮指标 ----
{
	echo "### 本轮指标"
	echo
	"$here/soak-summary.sh" "$summary"
	echo
} >>"$out"

# ---- 运行配置 ----
# config.json 是 longstay 写下的"这一轮到底跑的是什么"：时长、seed、工具集合、并发
# 与注入率。issue 里带上它，看的人不必等 artifact 过期或下载才能判断覆盖面。
if [ -n "$config_file" ] && [ -s "$config_file" ] && command -v jq >/dev/null 2>&1; then
	config_rows=$(jq -r '
		def ns: if type == "number" then
			((. / 1000000000 * 1000 | round) / 1000 | tostring) + "s"
		else tostring end;
		def duration_keys:
			["Duration", "MinClientLifetime", "MaxClientLifetime",
			 "MinPromptDelay", "MaxPromptDelay", "LLMLatency", "LLMJitter"];
		. as $o
		| (["Duration", "Seed", "Scenario", "InitialClients", "MaxClients",
		    "MinClientLifetime", "MaxClientLifetime", "MinPromptDelay", "MaxPromptDelay",
		    "LLMLatency", "LLMJitter", "LLMErrorRate", "AvgToolCalls", "CallsPerStage",
		    "ThinkingBlocks", "ModelSwitchEvery", "RequireTaskCoverage", "WorkspacePool",
		    "Tools"])[]
		| . as $k
		| select($o[$k] != null)
		| if (duration_keys | index($k)) != null then
		    "| `\($k)` | \($o[$k] | ns) |"
		  else
		    "| `\($k)` | \($o[$k] | tostring) |"
		  end
	' "$config_file" 2>/dev/null || true)
	if [ -n "$config_rows" ]; then
		{
			echo "### 运行配置（config.json）"
			echo
			echo "| 参数 | 值 |"
			echo "|---|---|"
			echo "$config_rows"
			echo
		} >>"$out"
	fi
fi

# ---- 失败要点 ----
# 从附加日志里摘出最像根因的行：测试失败与其断言信息、panic、DATA RACE、Actions
# ::error:: 指令、编译/vet 错误。完整上下文仍在下面的日志小节与 artifact 里。
highlights=$(mktemp)
trap 'rm -f "$out" "$highlights"' EXIT
for lf in "${log_files[@]}"; do
	[ -f "$lf" ] || continue
	grep -E '^(--- FAIL|FAIL[[:space:]]|panic:)|WARNING: DATA RACE|::error::|^[[:space:]]+[^[:space:]]+_test\.go:[0-9]+:|^# |^[^[:space:]]*\.go:[0-9]+(:[0-9]+)?:' "$lf" 2>/dev/null || true
done | awk '!seen[$0]++' | head -n 40 >"$highlights" || true
if [ -s "$highlights" ]; then
	{
		echo "### 失败要点"
		echo
		echo "从失败步骤日志中摘出的关键行（去重，最多 40 行；完整上下文见下方各日志小节）："
		echo
		echo '```'
		cat "$highlights"
		echo '```'
		echo
	} >>"$out"
fi

# ---- 协议违例 ----
# 协议违例先给结论（种类计数）再给样本：看 issue 的人第一眼要的是"哪一类坏了"，
# 而不是从几百行 JSON 或文本里自己数。日志里两种写法都出现过：JSON 的
# {"kind":"..."} 与文本的 protocol_error kind=...，两种都识别。
if [ -n "$protocol_file" ] && [ -s "$protocol_file" ]; then
	file_count=$(grep -cE '[^[:space:]]' "$protocol_file" || true)
	summary_count=""
	if [ -n "$summary" ] && [ -f "$summary" ] && command -v jq >/dev/null 2>&1; then
		summary_count=$(jq -r '.protocolErrors // empty' "$summary" 2>/dev/null || true)
	fi
	kinds=$({
		grep -oE '"kind"[[:space:]]*:[[:space:]]*"[^"]+"' "$protocol_file" 2>/dev/null |
			sed -E 's/.*"([^"]+)"$/\1/' || true
		grep -oE '(^|[[:space:]])kind=[^[:space:]]+' "$protocol_file" 2>/dev/null |
			sed -E 's/.*kind=//' || true
	} | sort | uniq -c | sort -rn || true)
	{
		echo "### 协议违例"
		echo
		if [ -n "$summary_count" ] && [ "$summary_count" -gt "$file_count" ]; then
			echo "\`summary.json\` 记录协议违例 \`$summary_count\` 条；\`protocol-errors.log\` 只收前 200 条，导出 \`$file_count\` 条（完整列表在 artifact）："
		else
			echo "共 \`$file_count\` 条（完整列表在 artifact 的 \`protocol-errors.log\`）："
		fi
		echo
		echo '```'
		if [ -n "$kinds" ]; then
			echo "$kinds"
		else
			echo "（无法解析种类，见下方样本）"
		fi
		echo '```'
		echo
		echo "<details><summary>前 ${SAMPLE_LINES} 条原文</summary>"
		echo
		echo '```'
		head -n "$SAMPLE_LINES" "$protocol_file"
		echo '```'
		echo
		echo "</details>"
		echo
	} >>"$out"
fi

# ---- 日志小节 ----
# 每个 --log 一个带标签的小节；相同路径只输出一次（调用方可能同时按"失败层"和
# "兜底"列进来）。缺失或空文件直接跳过，不制造空壳。
seen_files="|"
i=0
while [ "$i" -lt "${#log_files[@]}" ]; do
	lf=${log_files[$i]}
	label=${log_labels[$i]}
	i=$((i + 1))
	if [ -z "$lf" ] || [ ! -s "$lf" ]; then
		continue
	fi
	case $seen_files in
	*"|$lf|"*) continue ;;
	esac
	seen_files="$seen_files$lf|"
	total_lines=$(wc -l <"$lf" | tr -d ' ')
	{
		echo "<details><summary>${label} · 日志尾部（最后 ${LOG_LINES} 行，共 ${total_lines} 行）</summary>"
		echo
		echo '```'
		tail -n "$LOG_LINES" "$lf"
		echo '```'
		echo
		echo "</details>"
		echo
	} >>"$out"
done

# ---- 本地复现 ----
if [ -n "$repro" ]; then
	{
		echo "### 本地复现"
		echo
		echo '```bash'
		echo "$repro"
		echo '```'
		echo
	} >>"$out"
fi

# ---- 处理方式 ----
artifact_hint=""
if [ -n "$artifact_name" ]; then
	artifact_hint="（\`$artifact_name\`）"
fi
{
	echo "### 处理方式"
	echo
	echo "- 产物（\`server.log\`、\`events.jsonl\`、\`summary.json\`、\`config.json\`、\`protocol-errors.log\`、各步骤日志尾部与本报告）在本次 run 的 artifact${artifact_hint} 里，"
	echo "  保留 14 天；先看 \`summary.json\` 里非零的 \`protocolErrors\` / \`transportErrors\` / \`hostErrors\`。"
	echo "- \`providerErrors\` / \`mockFailures\` / \`turnsDegraded\` 是 \`-llm-error-rate\` 注入的**预期**故障，"
	echo "  不要把它们当作回归证据。"
	echo "- 同一天重复失败会在本 issue 下追加评论，而不是新开一条。"
} >>"$out"

# ---- 总长度守卫 ----
# issue 正文硬上限 65536 字符。日志小节各自有界，但如果单行很长叠加起来仍可能越界；
# 在行边界截断并明确说明，而不是让 gh issue create 因为正文过长而失败。
body_bytes=$(wc -c <"$out" | tr -d ' ')
if [ "$body_bytes" -gt "$MAX_BODY_BYTES" ]; then
	LC_ALL=C awk -v lim="$MAX_BODY_BYTES" '
		BEGIN { used = 0 }
		{
			len = length($0) + 1
			if (used + len > lim) {
				print ""
				print "_报告超过 " lim " 字节，后续内容已截断；完整证据见本次 run 的 artifact。_"
				exit
			}
			print
			used += len
		}
	' "$out"
else
	cat "$out"
fi
