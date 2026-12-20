#!/usr/bin/env bash
# 运行一个 CI 步骤命令，把输出同时写到 step-<id>.log，把耗时（秒）写到
# step-<id>.elapsed，并把命令的退出码原样返回。
#
# 用法: step-run.sh <id> <command...>
#
# 失败步骤的日志就是 issue 报告里"失败要点"与日志小节的来源：以前构建、vet、
# 测试这些步骤的输出只留在 Actions 页面里，issue 正文里只有一句步骤名，必须点进
# run 日志才能看到第一条编译错误。step-run 让每个步骤都留下自己的日志与耗时。
set -uo pipefail

if [ $# -lt 2 ]; then
	echo "step-run: 用法 step-run.sh <id> <command...>" >&2
	exit 2
fi

id=$1
shift
log="step-${id}.log"
elapsed_file="step-${id}.elapsed"

start=$(date +%s)
rc=0
"$@" 2>&1 | tee "$log" || rc=$?
elapsed=$(( $(date +%s) - start ))
echo "$elapsed" >"$elapsed_file"
exit "$rc"
