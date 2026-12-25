#!/usr/bin/env bash
# .github/scripts 下辅助脚本的自测。不联网、不依赖 GitHub Actions 环境。
#
# 用法: .github/scripts/selftest.sh
#
# 这些脚本决定"冒烟失败会不会真的开出一条 issue"，所以在本地把它们当成普通
# 程序测：duration 守卫的边界、报告正文的渲染、以及用假 gh 覆盖 issue 的上报
# 分支（新建 / 追加 / 标签缺失回退）。
set -uo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

pass=0
fail=0

ok() {
	pass=$((pass + 1))
	printf '  ok   %s\n' "$1"
}

no() {
	fail=$((fail + 1))
	printf '  FAIL %s\n' "$1"
	[ -n "${2:-}" ] && printf '       %s\n' "$2"
}

# expect_rc <want> <name> -- <command...>
expect_rc() {
	local want=$1 name=$2
	shift 3
	local out rc
	out=$("$@" 2>&1)
	rc=$?
	if [ "$rc" = "$want" ]; then
		ok "$name"
	else
		no "$name" "rc=$rc want=$want; $out"
	fi
}

echo "== soak-duration.sh =="
expect_rc 0 "10m 恰好等于 10m 下限" -- "$here/soak-duration.sh" 10m
expect_rc 0 "600s 等于下限" -- "$here/soak-duration.sh" 600s
expect_rc 0 "15m 满足下限" -- "$here/soak-duration.sh" 15m
expect_rc 0 "2h 满足下限" -- "$here/soak-duration.sh" 2h
expect_rc 1 "9m59s 低于下限" -- "$here/soak-duration.sh" 9m59s
expect_rc 1 "30s 低于下限" -- "$here/soak-duration.sh" 30s
expect_rc 1 "空值被拒" -- "$here/soak-duration.sh" ""
expect_rc 1 "裸数字被拒（避免把 600 当纳秒静默放过）" -- "$here/soak-duration.sh" 600
expect_rc 1 "ms 单位被拒" -- "$here/soak-duration.sh" 600000ms
expect_rc 1 "垃圾输入被拒" -- "$here/soak-duration.sh" ten-minutes
expect_rc 0 "5h 在 10m..6h 内" -- "$here/soak-duration.sh" 5h 10m 6h
expect_rc 1 "超过上限被拒（24h 跑不完）" -- "$here/soak-duration.sh" 24h 10m 6h
expect_rc 1 "下限仍然优先于上限" -- "$here/soak-duration.sh" 5m 10m 6h
expect_rc 0 "不给上限时不限制" -- "$here/soak-duration.sh" 9h 10m
expect_rc 0 "定时下限：2h 恰好达标" -- "$here/soak-duration.sh" 2h 2h 5h
expect_rc 1 "定时下限：10m 不足以算长稳" -- "$here/soak-duration.sh" 10m 2h 5h
expect_rc 1 "定时下限：1h59m59s 差一秒也拒绝" -- "$here/soak-duration.sh" 1h59m59s 2h 5h

# 换算结果本身要正确，否则"低于下限"的判断毫无意义。
if [ "$("$here/soak-duration.sh" 2h30m | tail -n1)" = "9000" ]; then
	ok "2h30m = 9000s"
else
	no "2h30m = 9000s" "got $("$here/soak-duration.sh" 2h30m | tail -n1)"
fi
if [ "$("$here/soak-duration.sh" 600s | tail -n1)" = "600" ]; then
	ok "600s = 600"
else
	no "600s = 600" "got $("$here/soak-duration.sh" 600s | tail -n1)"
fi
if [ "$("$here/soak-duration.sh" 2.5h | tail -n1)" = "9000" ]; then
	ok "2.5h = 9000s"
else
	no "2.5h = 9000s" "got $("$here/soak-duration.sh" 2.5h | tail -n1)"
fi

echo "== soak.yml 定时契约 =="
# 这两行是「每天至少跑满 2 小时」的唯一实现：一行决定实际跑的时长，一行让改小
# 当场失败。它们一起构成需求，改动必须是一次有意识的修改。
soak_yml="$here/../workflows/soak.yml"
if grep -Fq "SOAK_DURATION: \${{ github.event_name == 'schedule' && '2h' || inputs.duration || '10m' }}" "$soak_yml"; then
	ok "定时时长固定为 2h"
else
	no "定时时长固定为 2h" "soak.yml 里没有 schedule && '2h' 的时长表达式"
fi
if grep -Fq "SOAK_MIN_DURATION: \${{ github.event_name == 'schedule' && '2h' || '10m' }}" "$soak_yml"; then
	ok "定时下限是 2h，改小会当场失败"
else
	no "定时下限是 2h，改小会当场失败" "soak.yml 里没有 schedule 的 2h 下限"
fi

# 进程内长稳这一步的契约：-v 让覆盖计数进日志；五个包、六个计数标记缺一个就判
# 失败（-run 匹配不到测试时 go test 也会退出 0、PIGO_SOAK 不传则整步 t.Skip）；
# 包列表与复现命令必须同时覆盖 ACP、hostremote 与 hostserver；失败 issue 的复现命令只跟
# 真正失败的层走（longstay 失败时这一层会被 skipped，不能把它当成失败，否则 nightly
# 最有价值的信号会失去自己的复现命令）。
if grep -Fq -- "-v -run '^TestSoak_'" "$soak_yml"; then
	ok "进程内长稳带 -v（覆盖计数会进日志）"
else
	no "进程内长稳带 -v（覆盖计数会进日志）" "soak.yml 的 go test 没有 -v"
fi
if grep -Fq "for marker in 'agenthost soak: rounds=' 'acp soak: rounds=' 'tui soak: cycles=' 'hostremote soak: rounds=' 'hostserver soak: rounds=' 'tui remote soak: cycles='; do" "$soak_yml"; then
	ok "进程内长稳没跑就算失败（五个包、六个计数行都要在日志里）"
else
	no "进程内长稳没跑就算失败（五个包、六个计数行都要在日志里）" "soak.yml 里没有覆盖计数守卫（应匹配六个 marker）"
fi
# 包列表与复现命令都必须带上新加入的两个 host 包，否则定时/手动触发时的
# 进程内长稳会悄悄少跑两包，而复现命令只跑旧的两包，复现出来的就不是同一轮。
if grep -Fq -- "./internal/agenthost/ ./internal/acp/ ./internal/cli/tui/ ./internal/hostremote/ ./internal/hostserver/ 2>&1 | tee inproc-soak.log" "$soak_yml"; then
	ok "进程内长稳的包列表包含 ACP、hostremote 与 hostserver"
else
	no "进程内长稳的包列表包含 ACP、hostremote 与 hostserver" "soak.yml 的 go test 没有同时列出五个包"
fi
if grep -Fq "go test -race -run '^TestSoak_' -count=1 ./internal/agenthost/ ./internal/acp/ ./internal/cli/tui/ ./internal/hostremote/ ./internal/hostserver/" "$soak_yml"; then
	ok "进程内长稳的复现命令与包列表一致（五个包）"
else
	no "进程内长稳的复现命令与包列表一致（五个包）" "soak.yml 的复现命令没有同时列出五个包"
fi
if grep -Fq 'if [ "${OUTCOME_LONGSTAY:-skipped}" != "failure" ] && [ "$OUTCOME_INPROC" = "failure" ]; then' "$soak_yml"; then
	ok "只有真正失败的层才换复现命令（longstay 的失败保住自己的复现命令）"
else
	no "只有真正失败的层才换复现命令（longstay 的失败保住自己的复现命令）" "soak.yml 里仍把 skipped 当失败"
fi
if grep -Fq 'jq -r '"'"'.seed // empty'"'"' e2e-results/soak/summary.json' "$soak_yml"; then
	ok "复现命令带上 summary.json 里的 seed（longstay 默认按时间取种子）"
else
	no "复现命令带上 summary.json 里的 seed（longstay 默认按时间取种子）" "soak.yml 里没有注入 -seed"
fi

echo "== soak-summary.sh =="
cat >"$tmp/summary.json" <<'JSON'
{
  "pass": false,
  "duration": "2h0m0s",
  "scenario": "normal",
  "seed": 42,
  "prompts": 900,
  "completed": 880,
  "protocolErrors": 0,
  "transportErrors": 0,
  "hostErrors": 2,
  "missingEvents": 1,
  "providerErrors": 7
}
JSON
out=$("$here/soak-summary.sh" "$tmp/summary.json" 2>&1)
if printf '%s' "$out" | grep -q '| `hostErrors` | 2 |'; then
	ok "渲染出 hostErrors 行"
else
	no "渲染出 hostErrors 行" "$out"
fi
if printf '%s' "$out" | grep -q '| 指标 | 值 |'; then
	ok "输出 Markdown 表头"
else
	no "输出 Markdown 表头" "$out"
fi
# 字段顺序固定，便于人眼对比不同日期的报告。
if [ "$(printf '%s' "$out" | grep -o '`pass`\|`duration`\|`prompts`' | tr '\n' ' ')" = '`pass` `duration` `prompts` ' ]; then
	ok "字段顺序稳定"
else
	no "字段顺序稳定" "$(printf '%s' "$out" | head -5)"
fi
if [ "$("$here/soak-summary.sh" "$tmp/nope.json")" != "" ]; then
	ok "缺文件时给出说明而非报错"
else
	no "缺文件时给出说明而非报错"
fi
expect_rc 0 "缺文件时退出码为 0" -- "$here/soak-summary.sh" "$tmp/nope.json"

echo "== soak-report.sh =="
echo "line one of log" >"$tmp/soak.log"
echo "panic: boom" >>"$tmp/soak.log"
"$here/soak-report.sh" \
	--summary "$tmp/summary.json" \
	--run-url "https://example.invalid/run/1" \
	--commit abcdef1234567890 \
	--ref master \
	--duration 2h \
	--failed "Setup Go,Longstay soak" \
	--log "$tmp/soak.log" \
	--repro "go tool longstay -duration 2h" >"$tmp/report.md" 2>"$tmp/report.err"
rc=$?
if [ "$rc" = 0 ]; then ok "渲染报告成功"; else no "渲染报告成功" "$(cat "$tmp/report.err")"; fi
for needle in 'https://example.invalid/run/1' '`Setup Go,Longstay soak`' '`2h`' '`abcdef123456`' 'panic: boom' 'go tool longstay -duration 2h' '| `hostErrors` | 2 |'; do
	if grep -qF "$needle" "$tmp/report.md"; then
		ok "报告包含 $needle"
	else
		no "报告包含 $needle" "$(head -20 "$tmp/report.md")"
	fi
done
# 未知参数必须报错退出，否则拼错选项会静默生成一份缺字段的报告。
expect_rc 2 "未知参数被拒" -- "$here/soak-report.sh" --nope x

# ---- 详细报告：元数据、判据速览、步骤结果、运行配置、失败要点、多日志、截断 ----
echo "== soak-report.sh 详细信息 =="
printf '记录工具链\tsuccess\t1s\n构建\tsuccess\t3s\n测试\tfailure\t12s\n长稳\tskipped\t—\n' >"$tmp/steps.tsv"
cat >"$tmp/config.json" <<'JSON'
{
  "Duration": 7200000000000,
  "Seed": 12345,
  "Scenario": "normal",
  "InitialClients": 6,
  "MaxClients": 16,
  "MinClientLifetime": 2000000000,
  "MaxClientLifetime": 6000000000,
  "LLMLatency": 25000000,
  "LLMErrorRate": 0.03,
  "ModelSwitchEvery": 2,
  "RequireTaskCoverage": false,
  "Tools": "read,write,bash"
}
JSON
printf '{"kind":"tool_result_mismatch","error":"a"}\n{"kind":"tool_result_mismatch","error":"b"}\n{"kind":"reply_mismatch","error":"c"}\n' >"$tmp/protocol.log"
printf '=== RUN   TestSomething\n    soak_test.go:33: Cancel() = true after the run ended\n--- FAIL: TestSomething (1.5s)\nFAIL\npanic: boom\n' >"$tmp/fail.log"
printf 'WARNING: DATA RACE\nRead at 0x00 by goroutine 7\n' >"$tmp/inproc.log"
"$here/soak-report.sh" \
	--summary "$tmp/summary.json" \
	--run-url "https://example.invalid/run/7" \
	--run-id 7 \
	--commit abcdef1234567890 \
	--ref master \
	--duration 2h \
	--event schedule \
	--attempt 2 \
	--runner "Linux/X64" \
	--go-version go1.27.0 \
	--race true \
	--seed 12345 \
	--artifact-name soak-9 \
	--artifact-url "https://example.invalid/run/7#artifacts" \
	--failed "测试(failure)" \
	--steps "$tmp/steps.tsv" \
	--config "$tmp/config.json" \
	--protocol "$tmp/protocol.log" \
	--log "测试=$tmp/fail.log" \
	--log "进程内长稳=$tmp/inproc.log" \
	--log "测试重复=$tmp/fail.log" \
	--repro "go test ./..." >"$tmp/detail.md" 2>"$tmp/detail.err"
rc=$?
if [ "$rc" = 0 ]; then ok "详细报告渲染成功"; else no "详细报告渲染成功" "$(cat "$tmp/detail.err")"; fi

check() {
	local needle=$1 label=$2
	if grep -qF "$needle" "$tmp/detail.md"; then
		ok "详细报告包含 $label"
	else
		no "详细报告包含 $label" "$(grep -n '###' "$tmp/detail.md" | head -20)"
	fi
}
check '| 触发事件 | `schedule` |' '触发事件行'
check '| Run 尝试 | 第 2 次 |' '重跑次数行（attempt>1）'
check '| Runner | `Linux/X64` |' 'runner 行'
check '| Go | `go1.27.0` |' 'Go 版本行'
check '| Race | `true` |' 'race 行'
check '| Seed | `12345` |' 'seed 行'
check '| Artifact | `soak-9`' 'artifact 名称'
check '[下载](https://example.invalid/run/7#artifacts)' 'artifact 链接'
check '### 判据速览' '判据速览小节'
check '`hostErrors=2`' '判据速览列出非零计数器'
check '### 步骤结果' '步骤结果表'
check '| 测试 | `failure` | 12s |' '失败步骤 outcome 与耗时'
check '| 长稳 | `skipped` | — |' '跳过步骤耗时占位'
check '### 运行配置（config.json）' '运行配置小节'
check '| `Duration` | 7200s |' '运行配置把 Duration 渲染成秒'
check '| `Tools` | read,write,bash |' '运行配置带工具集合'
check '### 失败要点' '失败要点小节'
check 'Cancel() = true after the run ended' '失败要点摘出测试断言行'
check 'WARNING: DATA RACE' '失败要点摘出 DATA RACE'
check 'panic: boom' '失败要点摘出 panic'
check '测试 · 日志尾部' '按标签渲染日志小节'
check '进程内长稳 · 日志尾部' '第二份日志也有自己的小节'
check '共 `3` 条（完整列表在 artifact 的 `protocol-errors.log`）' '协议违例计数'
check 'tool_result_mismatch' '协议违例种类统计'
check 'reply_mismatch' '协议违例第二种'
# 同一路径通过两个标签传入时只渲染一次，避免重复占正文。
if [ "$(grep -c 'panic: boom' "$tmp/detail.md")" -ge 2 ] && [ "$(grep -c '测试重复 · 日志尾部' "$tmp/detail.md")" = "0" ]; then
	ok "重复日志路径只渲染一次（按首个标签）"
else
	no "重复日志路径只渲染一次（按首个标签）" "$(grep -c '测试 · 日志尾部' "$tmp/detail.md") / $(grep -c '测试重复 · 日志尾部' "$tmp/detail.md")"
fi

# 日志行数上限可调；正文超长时在行边界截断并写明，保证不超过 issue 65536 字符硬上限。
SOAK_REPORT_LOG_LINES=2 "$here/soak-report.sh" --summary "" --log "x=$tmp/fail.log" >"$tmp/short.md" 2>&1
if grep -q '最后 2 行，共 ' "$tmp/short.md"; then
	ok "日志尾部行数可配置"
else
	no "日志尾部行数可配置" "$(head -10 "$tmp/short.md")"
fi
SOAK_REPORT_MAX_BYTES=300 "$here/soak-report.sh" --summary "$tmp/summary.json" --log "x=$tmp/fail.log" >"$tmp/trunc.md" 2>&1
if grep -q '报告超过 300 字节，后续内容已截断' "$tmp/trunc.md" && [ "$(wc -c <"$tmp/trunc.md" | tr -d ' ')" -le 600 ]; then
	ok "超长正文在行边界截断并说明"
else
	no "超长正文在行边界截断并说明" "bytes=$(wc -c <"$tmp/trunc.md")"
fi

# summary 缺失（构建/测试阶段就失败）时报告仍然成立，且判据速览不炸。
"$here/soak-report.sh" --failed "构建(failure)" --log "构建=$tmp/fail.log" >"$tmp/nosummary.md" 2>&1
if [ $? -eq 0 ] && grep -q '构建 · 日志尾部' "$tmp/nosummary.md" && ! grep -q '判据速览' "$tmp/nosummary.md"; then
	ok "缺 summary.json 时跳过指标与判据速览"
else
	no "缺 summary.json 时跳过指标与判据速览" "$(head -20 "$tmp/nosummary.md")"
fi

echo "== step-run.sh =="
(cd "$tmp" && bash "$here/step-run.sh" demo bash -c 'echo out; echo err >&2; exit 3') >"$tmp/step.out" 2>&1
if [ $? -eq 3 ]; then ok "step-run 原样返回失败退出码"; else no "step-run 原样返回失败退出码" "$(cat "$tmp/step.out")"; fi
if grep -q '^out$' "$tmp/step-demo.log" && grep -q '^err$' "$tmp/step-demo.log"; then
	ok "step-run 同时捕获 stdout 与 stderr"
else
	no "step-run 同时捕获 stdout 与 stderr" "$(cat "$tmp/step-demo.log" 2>/dev/null)"
fi
if [ -f "$tmp/step-demo.elapsed" ] && [[ $(cat "$tmp/step-demo.elapsed") =~ ^[0-9]+$ ]]; then
	ok "step-run 记录耗时（秒）"
else
	no "step-run 记录耗时（秒）" "$(cat "$tmp/step-demo.elapsed" 2>/dev/null)"
fi

echo "== soak.yml 报告契约 =="
# 失败报告必须覆盖：每个可能失败的步骤留日志、步骤结果表、配置与元数据进正文、
# 报告进 artifact、artifact 上传在渲染之前。
for pair in \
	"step-logs:bash .github/scripts/step-run.sh build go build ./..." \
	"vet-step:bash .github/scripts/step-run.sh vet go vet ./..." \
	"test-step:bash .github/scripts/step-run.sh test go test -race ./..." \
	"longstay-elapsed:echo \"\$elapsed\" > step-longstay.elapsed" \
	"inproc-elapsed:echo \"\$(( \$(date +%s) - start ))\" > step-inproc.elapsed" \
	"steps-tsv:>evidence/steps.tsv" \
	"render-step:- name: Render failure report" \
	"report-config:--config evidence/config.json" \
	"report-steps:--steps evidence/steps.tsv" \
	"report-meta:--event \"\${{ github.event_name }}\"" \
	"report-attempt:--attempt \"\${{ github.run_attempt }}\"" \
	"report-runner:--runner \"\${{ runner.os }}/\${{ runner.arch }}\"" \
	"report-go:--go-version \"\$go_version\"" \
	"report-artifact:--artifact-name \"soak-\${{ github.run_number }}\"" \
	"report-in-artifact:cp -f soak-report.md evidence/soak-report.md" \
	"issue-fallback:报告渲染步骤失败，未能生成完整正文"; do
	needle=${pair#*:}
	if grep -Fq -- "$needle" "$soak_yml"; then
		ok "soak.yml 含 ${pair%%:*}"
	else
		no "soak.yml 含 ${pair%%:*}" "缺: $needle"
	fi
done
# 渲染必须在上传 artifact 之前：否则 issue 链到的 artifact 里没有这份报告。
render_line=$(grep -n -- '- name: Render failure report' "$soak_yml" | cut -d: -f1)
upload_line=$(grep -n -- '- name: Upload evidence' "$soak_yml" | cut -d: -f1)
if [ -n "$render_line" ] && [ -n "$upload_line" ] && [ "$render_line" -lt "$upload_line" ]; then
	ok "失败报告在上传 artifact 之前渲染"
else
	no "失败报告在上传 artifact 之前渲染" "render=$render_line upload=$upload_line"
fi
# 失败层挂载自己的日志：构建失败时不能只把 longstay 日志当正文。
if grep -Fq '"OUTCOME_BUILD:构建:step-build.log"' "$soak_yml" && grep -Fq 'add_log "长稳（longstay）" "longstay.log"' "$soak_yml"; then
	ok "失败层按步骤挂载各自的日志"
else
	no "失败层按步骤挂载各自的日志" "soak.yml 缺少按层挂日志"
fi

echo "== soak-failure-issue.sh（假 gh） =="
# 一个最小的 gh 替身：把每次调用的子命令记到 $GH_LOG，并用 $GH_STATE 里的数字
# 模拟"当前 open issue 编号"。
mkdir -p "$tmp/bin"
cat >"$tmp/bin/gh" <<'SH'
#!/usr/bin/env bash
echo "$*" >>"$GH_LOG"
case $1 in
issue)
	case $2 in
	list)
		# 已有一条 open issue 时才返回编号，模拟 jq 精确比对的结果。
		if [ -s "$GH_STATE" ]; then printf '%s\n' "$(head -n1 "$GH_STATE")"; fi
		;;
	create)
		# GH_CREATE_FAIL=label 模拟"标签不存在"：带 --label 的第一次失败，重试成功。
		if [ "${GH_CREATE_FAIL:-}" = "label" ] && printf '%s ' "$@" | grep -q -- '--label'; then
			echo "label not found" >&2
			exit 1
		fi
		printf '7\n' >"$GH_STATE"
		printf '%s\n' "$(printf '%s ' "$@" | sed 's/.*--title //; s/ --body.*//')" >"$GH_TITLE"
		;;
	comment)
		printf '%s\n' "$*" >"$GH_COMMENT"
		;;
	esac
	;;
esac
exit 0
SH
chmod +x "$tmp/bin/gh"

run_issue() { # <state-empty|7> [extra env assignments...]
	: >"$tmp/gh.log"
	rm -f "$tmp/gh.title" "$tmp/gh.comment"
	: >"$tmp/gh.state"
	if [ "$1" = "7" ]; then printf '7\n' >"$tmp/gh.state"; fi
	shift
	# GITHUB_OUTPUT 每轮清空：真实 Actions 里每次 run 都是新文件，不清空会把上一轮
	# 的 created=true 带进来，让断言假通过。
	: >"$tmp/out"
	GH_LOG="$tmp/gh.log" GH_STATE="$tmp/gh.state" GH_TITLE="$tmp/gh.title" \
		GH_COMMENT="$tmp/gh.comment" PATH="$tmp/bin:$PATH" GITHUB_REPOSITORY="acme/pigo" \
		GITHUB_OUTPUT="$tmp/out" TZ=Asia/Shanghai "$@" "$here/soak-failure-issue.sh" "$tmp/report.md" 2>&1
}

out=$(run_issue empty env)
if grep -q 'issue create' "$tmp/gh.log"; then
	ok "没有当日 issue 时新建"
else
	no "没有当日 issue 时新建" "$(cat "$tmp/gh.log")"
fi
if grep -q "^issue=7$" "$tmp/out" && grep -q '^created=true$' "$tmp/out"; then
	ok "新建后写出 issue/created 输出"
else
	no "新建后写出 issue/created 输出" "$(cat "$tmp/out")"
fi
today=$(TZ=Asia/Shanghai date +%Y-%m-%d)
if grep -q "soak: 冒烟失败 $today（北京）" "$tmp/gh.title"; then
	ok "标题用北京时间日期"
else
	no "标题用北京时间日期" "$(cat "$tmp/gh.title")"
fi

out=$(run_issue 7 env)
if [ -s "$tmp/gh.comment" ] && grep -q 'issue comment 7' "$tmp/gh.comment"; then
	ok "当日已有 issue 时追加评论"
else
	no "当日已有 issue 时追加评论" "$(cat "$tmp/gh.comment" 2>/dev/null)"
fi
if grep -q '^created=false$' "$tmp/out"; then
	ok "追加评论时 created=false"
else
	no "追加评论时 created=false" "$(cat "$tmp/out")"
fi
if grep -q 'issue create' "$tmp/gh.log"; then
	no "追加评论时不应再新建"
else
	ok "追加评论时不再新建"
fi

out=$(run_issue empty env GH_CREATE_FAIL=label)
if [ "$(grep -c 'issue create' "$tmp/gh.log")" = "2" ] && grep -q "issue create --repo acme/pigo --title" "$tmp/gh.log"; then
	ok "标签缺失时无标签重试"
else
	no "标签缺失时无标签重试" "$(cat "$tmp/gh.log")"
fi

# 缺 GITHUB_REPOSITORY 必须炸，而不是对着空仓库瞎调 gh。
# 必须用 env -u 显式清掉：GitHub Actions 总会注入 GITHUB_REPOSITORY，不清理的话
# 这条断言在 CI 上会因为「变量其实存在」而失败，本地却通过——自测本身必须密闭。
out=$(env -u GITHUB_REPOSITORY GH_LOG="$tmp/gh.log" PATH="$tmp/bin:$PATH" \
	"$here/soak-failure-issue.sh" "$tmp/report.md" 2>&1)
if [ $? -ne 0 ]; then
	ok "缺 GITHUB_REPOSITORY 时非零退出"
else
	no "缺 GITHUB_REPOSITORY 时非零退出" "$out"
fi

# 报告文件不存在是调用方 bug，要用参数错误退出码（2）区分于运行失败。
expect_rc 2 "报告文件缺失时 rc=2" -- env GITHUB_REPOSITORY=acme/pigo PATH="$tmp/bin:$PATH" \
	"$here/soak-failure-issue.sh" "$tmp/missing.md"

echo
echo "通过 $pass，失败 $fail"
[ "$fail" -eq 0 ]
