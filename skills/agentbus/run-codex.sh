#!/usr/bin/env bash
# Codex 1体を、agentbus のタスクの担当者として起動する。終了まで待ち、Codex の終了コードを返す。
# バックグラウンドで動かすかどうかは呼び出し側が決める。
#
#   run-codex.sh --socket PATH --name NAME --task ID --cwd DIR --prompt FILE --out-dir DIR [--sandbox MODE]
#   run-codex.sh --check
#
# --prompt には担当ごとの依頼文を渡す。共通の指示（このスクリプトと同じ場所の prompt.md）を先頭に連結して、
# codex exec の標準入力に渡す。最終回答は OUT/NAME-last.md、全記録は OUT/NAME.err に残す。
# 実行ファイルは、環境変数 AGENTBUS_BIN と CODEX_BIN、PATH、既定のインストール先の順に探す。
# --check は、見つけた agentbus と codex の絶対パスを1行ずつ出力して終わる。
set -eu -o pipefail

die() { printf '%s\n' "$*" >&2; exit 2; }

here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
sandbox=read-only
socket='' name='' task='' cwd='' prompt='' out='' check=''

while (( $# > 0 )); do
  [[ $1 == --check ]] && { check=1; shift; continue; }
  (( $# >= 2 )) || die "missing value for $1"
  case $1 in
    --socket) socket=$2 ;;
    --name) name=$2 ;;
    --task) task=$2 ;;
    --cwd) cwd=$2 ;;
    --prompt) prompt=$2 ;;
    --out-dir) out=$2 ;;
    --sandbox) sandbox=$2 ;;
    *) die "unknown argument: $1" ;;
  esac
  shift 2
done

agentbus=${AGENTBUS_BIN:-$(command -v agentbus || true)}
if [[ -z $agentbus ]] && command -v go >/dev/null; then
  gobin=$(go env GOBIN)
  agentbus=${gobin:-$(go env GOPATH)/bin}/agentbus
fi
codex=${CODEX_BIN:-$(command -v codex || echo "$HOME/.local/bin/codex")}
[[ -f $agentbus && -x $agentbus ]] || die "agentbus not found (go install github.com/izawa/agentbus/cmd/agentbus@latest, or set AGENTBUS_BIN)"
[[ -f $codex && -x $codex ]] || die "codex not found (put it on PATH or set CODEX_BIN)"
command -v python3 >/dev/null || die "python3 not found"
[[ $agentbus == /* ]] || agentbus=$PWD/$agentbus
[[ $codex == /* ]] || codex=$PWD/$codex
if [[ -n $check ]]; then
  printf '%s\n%s\n' "$agentbus" "$codex"
  exit 0
fi
for v in socket name task cwd prompt out; do
  [[ -n ${!v} ]] || die "--${v/out/out-dir} is required"
done

# 共通の指示と依頼文の片方だけで Codex が作業を始めないよう、起動前に両方を読み込んで確かめる。
common=$(<"$here/prompt.md") || exit 2
task_prompt=$(<"$prompt") || exit 2
[[ $common == *[^[:space:]]* ]] || die "common instructions are empty: $here/prompt.md"
[[ $task_prompt == *[^[:space:]]* ]] || die "prompt is empty: $prompt"
mkdir -p "$out"

# MCP サーバはソケットを Codex の作業ディレクトリから開くので、絶対パスにして渡す。
[[ $socket == /* ]] || socket=$PWD/$socket

# MCP の設定値は TOML として解釈されるので、パスに空白や引用符があっても壊れないよう JSON で符号化する。
# ensure_ascii=False にするのは、非 BMP 文字のサロゲート対（\ud83d など）が TOML では不正になるため。
mcp_command=$(python3 -c 'import json, sys; print(json.dumps(sys.argv[1], ensure_ascii=False))' "$agentbus")
mcp_args=$(python3 -c 'import json, sys; print(json.dumps(sys.argv[1:], ensure_ascii=False))' \
  mcp --name "$name" --task "$task" --socket "$socket")

start=$SECONDS
code=0
printf '%s\n%s\n' "$common" "$task_prompt" | "$codex" exec -s "$sandbox" --ephemeral --color never -C "$cwd" \
  -c "mcp_servers.agentbus.command=$mcp_command" \
  -c "mcp_servers.agentbus.args=$mcp_args" \
  -c 'mcp_servers.agentbus.default_tools_approval_mode="approve"' \
  -c 'mcp_servers.agentbus.tool_timeout_sec=330' \
  -o "$out/$name-last.md" - >"$out/$name.out" 2>"$out/$name.err" || code=$?
printf '%s exited with %d after %ds\n' "$name" "$code" "$(( SECONDS - start ))"
exit $code
