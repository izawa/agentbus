#!/bin/zsh
# 段階3の通し確認として、Codex が MCP を使って1件のタスクを完了するまでを検証する。
# AGENTBUS_BIN の既定値はリポジトリ直下の agentbus、CODEX_BIN の既定値は PATH 上の codex とする。
# AGENTBUS_E2E_TMPDIR には作業ディレクトリの親を指定できる。既定では TMPDIR（未設定なら /tmp）を使う。
set -eu
setopt pipefail
unsetopt monitor
umask 077

fail() {
  print -ru2 -- "$1"
  exit 1
}

repo=${0:A:h:h}
agentbus=${AGENTBUS_BIN:-$repo/agentbus}
codex=${CODEX_BIN:-codex}
agentbus=$(whence -p -- "$agentbus") || fail 'agentbus の実行ファイルが見つかりません。'
codex=$(whence -p -- "$codex") || fail 'codex の実行ファイルが見つかりません。'
agentbus=${agentbus:a}
tmp_parent=${AGENTBUS_E2E_TMPDIR:-${TMPDIR:-/tmp}}
work=$(mktemp -d "${tmp_parent:a}/agentbus.XXXXXX")
socket=$work/bus.sock
print -r -- "実行記録は $work に保存します。"

daemon_pid=''
watch_pid=''
codex_pid=''
cleanup() {
  trap '' INT TERM HUP
  local -a targets
  local pid
  targets=()
  for pid in "$watch_pid" "$daemon_pid"; do
    [[ -z $pid ]] || targets+=("$pid")
  done
  # Codex の起動直後は PID を、セッション作成後は MCP サーバを含むプロセスグループも停止する。
  [[ -z $codex_pid ]] || targets+=("$codex_pid" "-$codex_pid")
  for pid in "${targets[@]}"; do
    kill -TERM "$pid" 2>/dev/null || true
  done
  for pid in "${targets[@]}"; do
    for attempt in {1..10}; do
      kill -0 "$pid" 2>/dev/null || break
      sleep 0.1
    done
    if kill -0 "$pid" 2>/dev/null; then
      kill -KILL "$pid" 2>/dev/null || true
    fi
  done
  wait 2>/dev/null || true
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

"$agentbus" daemon --socket "$socket" --log-dir "$work/logs" 2>"$work/daemon.err" &
daemon_pid=$!
for attempt in {1..100}; do
  [[ -S $socket ]] && break
  kill -0 "$daemon_pid" 2>/dev/null || fail 'daemon を起動できませんでした。daemon.err を確認してください。'
  sleep 0.1
done
[[ -S $socket ]] || fail 'daemon の起動が時間切れになりました。'
"$agentbus" watch --socket "$socket" --as claude >"$work/claude.out" 2>"$work/watch.err" &
watch_pid=$!
task_id=$("$agentbus" task start --socket "$socket" --as claude --assignee codex-1 'agentbus の動作確認' |
  python3 -c 'import json, sys; print(json.load(sys.stdin)["taskId"])')

artifact=$repo/docs/design.md
prompt="agentbus の MCP ツールだけを使い、次の順に動作を確認してください。
1. report で「確認を始めます」と送ってください。
2. ask で「モックとローカル DB のどちらを使いますか？」と質問してください。timeout_sec は 240 にしてください。
3. 回答を受け取ったら inbox を1回呼んでください。
4. complete の summary には、ask で受け取った回答と inbox で受け取った方針修正の本文をそのまま書いてください。files には「$artifact」の絶対パスを1件指定してください。
最後に ask と inbox の結果を短く報告して終了してください。"

# パスに引用符や空白が含まれても、Codex がコマンド名と各引数を復元できるようにする。
mcp_command=$(python3 -c 'import json, sys; print(json.dumps(sys.argv[1], ensure_ascii=False))' "$agentbus")
mcp_args=$(python3 -c 'import json, sys; print(json.dumps(sys.argv[1:], ensure_ascii=False))' \
  mcp --name codex-1 --task "$task_id" --socket "$socket")
python3 -c 'import os, sys; os.setsid(); os.execv(sys.argv[1], sys.argv[1:])' \
  "$codex" exec -s read-only --ephemeral --color never -C "$repo" \
  -c "mcp_servers.agentbus.command=$mcp_command" \
  -c "mcp_servers.agentbus.args=$mcp_args" \
  -c 'mcp_servers.agentbus.default_tools_approval_mode="approve"' \
  -c 'mcp_servers.agentbus.tool_timeout_sec=330' \
  -o "$work/codex-last.md" "$prompt" </dev/null >"$work/codex.out" 2>"$work/codex.err" &
codex_pid=$!

question=''
deadline=$((SECONDS + 240))
while (( SECONDS < deadline )); do
  question=$(python3 - "$work/claude.out" "$task_id" <<'PY'
import json
import sys

with open(sys.argv[1], "rb") as stream:
    for line in stream:
        if line.endswith(b"\n"):
            message = json.loads(line)
            if message.get("taskId") == sys.argv[2] and message.get("state") == "input-required":
                print(message["messageId"])
                break
PY
  )
  [[ -z $question ]] || break
  kill -0 "$codex_pid" 2>/dev/null || fail '質問が届く前に Codex が終了しました。codex.err を確認してください。'
  kill -0 "$watch_pid" 2>/dev/null || fail '質問が届く前に watch が終了しました。watch.err を確認してください。'
  sleep 0.5
done
[[ -n $question ]] || fail '240秒以内に質問が届きませんでした。'
policy='方針修正：テスト名には test_ を付けてください。'
answer='モックを使ってください。'
"$agentbus" send --socket "$socket" --as claude --task "$task_id" "$policy"
"$agentbus" reply --socket "$socket" --as claude --task "$task_id" --to-message "$question" "$answer"

deadline=$((SECONDS + 300))
while kill -0 "$codex_pid" 2>/dev/null; do
  (( SECONDS < deadline )) || fail '回答後300秒以内に Codex が終了しませんでした。'
  sleep 1
done
wait "$codex_pid" || fail 'Codex が異常終了しました。codex.err を確認してください。'
"$agentbus" tasks --socket "$socket" >"$work/tasks.json"
python3 - "$work" "$task_id" "$artifact" "$answer" "$policy" <<'PY'
import json
import sys
from pathlib import Path
from urllib.parse import unquote, urlsplit

work = Path(sys.argv[1])
task_id, artifact, answer, policy = sys.argv[2:]
tasks = json.loads((work / "tasks.json").read_text())["tasks"]
if not any(task["taskId"] == task_id and task["state"] == "completed" for task in tasks):
    sys.exit(f"タスク {task_id} が completed になりませんでした。")

reported = False
completed = None
for path in sorted((work / "logs").glob("*.jsonl")):
    with path.open(encoding="utf-8") as stream:
        for line in stream:
            msg = json.loads(line)
            if msg.get("taskId") != task_id or msg.get("from") != "codex-1":
                continue
            if msg.get("state") == "working" and any(
                "確認を始めます" in part.get("text", "") for part in msg.get("parts", [])
            ):
                reported = True
            if msg.get("state") == "completed":
                completed = msg
if not reported or completed is None:
    sys.exit("進捗報告または完了報告がログにありません。")
summary = "\n".join(part.get("text", "") for part in completed["parts"])
if answer not in summary or policy not in summary:
    sys.exit("完了報告に回答と方針修正の両方が含まれていません。")
for item in completed.get("artifacts", []):
    for part in item["parts"]:
        url = urlsplit(part.get("url", ""))
        if (url.scheme == "file" and not (url.netloc or url.query or url.fragment)
                and unquote(url.path) == artifact):
            sys.exit(0)
sys.exit(f"完了報告のログに {artifact} のファイル URL がありません。")
PY
print -r -- "合格しました。タスク $task_id の完了、進捗報告、回答、方針修正、成果物の URL を確認しました。"
