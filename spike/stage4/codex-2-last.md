実行可能な [scripts/e2e-codex.sh](/private/tmp/claude-501/s/605318783391/scratchpad/s4/wt-e2e/scripts/e2e-codex.sh) を追加しました。`AGENTBUS_E2E_TMPDIR` で一時ディレクトリの親を、`AGENTBUS_BIN` と `CODEX_BIN` で各実行ファイルを指定できます。

対象タスクが `completed` になり、ログに進捗報告、回答と方針修正を含む完了報告、`docs/design.md` の成果物 URL が記録された場合に合格します。不合格時は非ゼロで終了し、中断時も含めてバックグラウンドプロセスを停止する処理を追加しました。

`zsh -n scripts/e2e-codex.sh` は `nice` の権限警告を伴いましたが、終了コードは 0 でした。`GOCACHE=$TMPDIR/gocache go test ./...` は、サンドボックスが Unix ソケットの `bind` を拒否したため失敗しました。指示どおり通し確認自体は実行していません。

変更はこの1ファイルだけで、未コミットです。検証結果は `complete` で Opus に報告しました。