#!/bin/zsh
# 使い方: run-codex.sh N WORKTREE  — codex-N を、WORKTREE で task-N.id のタスクの担当者として起動する。
S4=/private/tmp/claude-501/s/605318783391/scratchpad/s4
N=$1; WT=$S4/wt-$2; T=$(cat $S4/task-$N.id)
start=$(date +%s)
~/.local/bin/codex exec -s workspace-write --ephemeral --color never -C $WT \
  -c "mcp_servers.agentbus.command=\"$S4/agentbus\"" \
  -c "mcp_servers.agentbus.args=[\"mcp\",\"--name\",\"codex-$N\",\"--task\",\"$T\",\"--socket\",\"$S4/bus.sock\"]" \
  -c 'mcp_servers.agentbus.default_tools_approval_mode="approve"' \
  -c 'mcp_servers.agentbus.tool_timeout_sec=330' \
  -o $S4/codex-$N-last.md - < $S4/prompt-$N.md > $S4/codex-$N.out 2> $S4/codex-$N.err
code=$?
echo "codex-$N exited with $code after $(( $(date +%s) - start ))s"
