`agentbus tasks --active` を追加しました。終端以外のタスクだけを照会でき、引数なしの `agentbus tasks` は従来どおり終端履歴を含む全件を返します。MCP サーバは起動時に `taskId` で担当タスク1件を照会します。[設計書の第13章](/private/tmp/claude-501/s/605318783391/scratchpad/s4/wt-tasks/docs/design.md:439)にも反映しました。

追加した回帰テスト2件は成功しました。終端タスクが12,000件あり、全件応答が 1 MiB を超える状態でも、`--active` と `taskId` 指定の結果は上限内に収まりました。`go vet ./...` と `go build ./...` も成功しました。

`GOCACHE=$TMPDIR/gocache go test ./...` は、サンドボックスが Unix ソケットの `bind` を拒否したため、ソケットを使うテストで失敗しました。変更は未コミットで作業ツリーに残し、検証結果と変更した8ファイルの絶対パスを `complete` で委譲元に報告しました。