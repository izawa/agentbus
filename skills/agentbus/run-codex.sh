#!/bin/zsh
# Codex 1体を、agentbus のタスクの担当者として起動する。終了まで待ち、Codex の終了コードを返す。
# バックグラウンドで動かすかどうかは呼び出し側が決める。
#
#   run-codex.sh --socket PATH --name NAME --task ID --cwd DIR --prompt FILE --out-dir DIR [--sandbox MODE]
#
# --prompt には担当ごとの依頼文を渡す。共通の指示（このスクリプトと同じ場所の prompt.md）を先頭に連結して、
# codex exec の標準入力に渡す。最終回答は OUT/NAME-last.md、全記録は OUT/NAME.err に残す。
set -eu
setopt pipefail

agentbus=${AGENTBUS_BIN:-$HOME/go/bin/agentbus}
codex=${CODEX_BIN:-$HOME/.local/bin/codex}
here=${0:A:h}
sandbox=read-only
socket='' name='' task='' cwd='' prompt='' out=''

while (( $# > 0 )); do
  case $1 in
    --socket) socket=$2 ;;
    --name) name=$2 ;;
    --task) task=$2 ;;
    --cwd) cwd=$2 ;;
    --prompt) prompt=$2 ;;
    --out-dir) out=$2 ;;
    --sandbox) sandbox=$2 ;;
    *) print -ru2 -- "unknown argument: $1"; exit 2 ;;
  esac
  shift 2
done
for v in socket name task cwd prompt out; do
  [[ -n ${(P)v} ]] || { print -ru2 -- "--${v/out/out-dir} is required"; exit 2 }
done
[[ -x $agentbus ]] || { print -ru2 -- "agentbus not found at $agentbus (run: go install ./cmd/agentbus)"; exit 2 }
[[ -x $codex ]] || { print -ru2 -- "codex not found at $codex"; exit 2 }
(( $+commands[python3] )) || { print -ru2 -- "python3 not found"; exit 2 }
# 共通の指示と依頼文の片方だけで Codex が作業を始めないよう、起動前に両方を読み込んで確かめる。
common=$(<"$here/prompt.md") task_prompt=$(<"$prompt") || exit 2
[[ $common == *[^[:space:]]* ]] || { print -ru2 -- "common instructions are empty: $here/prompt.md"; exit 2 }
[[ $task_prompt == *[^[:space:]]* ]] || { print -ru2 -- "prompt is empty: $prompt"; exit 2 }
input=$common$'\n'$task_prompt
mkdir -p "$out"

# MCP の設定値は TOML として解釈されるので、パスに空白や引用符があっても壊れないよう JSON で符号化する。
# ensure_ascii=False にするのは、非 BMP 文字のサロゲート対（\ud83d など）が TOML では不正になるため。
mcp_command=$(python3 -c 'import json, sys; print(json.dumps(sys.argv[1], ensure_ascii=False))' "$agentbus")
mcp_args=$(python3 -c 'import json, sys; print(json.dumps(sys.argv[1:], ensure_ascii=False))' \
  mcp --name "$name" --task "$task" --socket "${socket:a}")

start=$SECONDS
code=0
print -r -- "$input" | "$codex" exec -s "$sandbox" --ephemeral --color never -C "$cwd" \
  -c "mcp_servers.agentbus.command=$mcp_command" \
  -c "mcp_servers.agentbus.args=$mcp_args" \
  -c 'mcp_servers.agentbus.default_tools_approval_mode="approve"' \
  -c 'mcp_servers.agentbus.tool_timeout_sec=330' \
  -o "$out/$name-last.md" - >"$out/$name.out" 2>"$out/$name.err" || code=$?
print -r -- "$name exited with $code after $(( SECONDS - start ))s"
exit $code
