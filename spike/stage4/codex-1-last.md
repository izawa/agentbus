[README.md](/private/tmp/claude-501/s/605318783391/scratchpad/s4/wt-readme/README.md) だけを新規作成しました。ビルドとブローカーの起動から、Opus でのタスク登録、Codex の MCP 経由での起動、指示・返信・取り消し・終了確認までを、同じタスクの例で説明しています。ログの保存先と設計書へのリンクも掲載しました。

ビルドとコマンド例のシェル構文検査は成功しました。`GOCACHE=$TMPDIR/gocache go test ./...` では `internal/protocol` が成功しました。`internal/broker`、`internal/client`、`internal/mcp` のテストは、サンドボックスが Unix ドメインソケットの `bind` を拒否したため失敗しました。

変更内容と検証結果は、agentbus の `complete` で Opus に報告しました。