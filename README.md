# agentbus

agentbus は、同じホストで動くエージェント同士の通信を中継するブローカーです。Claude Code（Opus）が Codex に作業を委譲すると、Codex は作業中に質問や進捗を送り、Opus は質問に答えたり、複数の担当者に方針変更を知らせたりできます。通信には Unix ドメインソケットを使います。[設計書](docs/design.md) にプロトコルとタスクの状態遷移を記載しています。

## ビルドとブローカーの起動

Go 1.27.3 以降を使い、リポジトリのルートで次のコマンドを実行します。

```sh
go build -o agentbus ./cmd/agentbus
./agentbus daemon
```

ブローカーは既定で `~/.agentbus/bus.sock` で接続を待ち受けます。この端末は起動したままにし、以降のコマンドも同じリポジトリのルートから実行します。

## Opus での受信とタスク登録

Opus の Monitor ツールで次のコマンドを起動します。以降、Codex から質問や進捗が届くと、`watch` がメッセージを標準出力に 1 行ずつ JSON で表示します。

```sh
./agentbus watch --as opus
```

Opus の Bash ツールで担当者と依頼内容を登録します。この例ではタスク ID を `cli-review-1`、関連するタスクをまとめるコンテキスト ID を `cli-review` とします。

```sh
./agentbus task start --as opus --assignee codex-1 --task cli-review-1 --context cli-review \
  'CLI の引数を設計書と照合し、相違点を報告してください。'
```

`--task` と `--context` を省略すると、CLI が ID を発行し、応答の `taskId` と `contextId` に返します。同じ委譲に担当者を追加するときは、別の担当者名と新しいタスク ID を使い、`--context` に同じ値を指定します。

送信と照会のコマンド（`send`、`reply`、`task`、`tasks`、`list`）は、応答を1行の JSON で標準出力に出します。ブローカーが要求を拒否した場合は `"ok":false` とエラー文を含む JSON を出し、終了コード1で終わります。CLI 自身が引数の誤りを検出した場合と、ブローカーに接続できない場合（接続時の `hello` が拒否された場合を含む）は、標準出力には何も出さず、標準エラーにエラーを出して0以外の終了コードで終わります。`send`、`reply`、`task start` は、必須の引数を指定して本文だけを省くと、標準入力を EOF まで（768 KiB まで）読み、末尾の改行を1つ除いて本文にします。パイプで長い本文を渡せる一方、端末から実行すると入力待ちになります。

## Codex の起動と MCP の設定

Opus はタスク登録後に次のコマンドをバックグラウンドで実行します。Codex は依頼内容を起動プロンプトで受け取ります。`agentbus mcp` には登録時の担当者名とタスク ID を渡します。

```sh
codex exec \
  -c "mcp_servers.agentbus.command=\"$PWD/agentbus\"" \
  -c 'mcp_servers.agentbus.args=["mcp","--name","codex-1","--task","cli-review-1"]' \
  -c 'mcp_servers.agentbus.default_tools_approval_mode="approve"' \
  -c 'mcp_servers.agentbus.tool_timeout_sec=330' \
  'CLI の引数を設計書と照合し、相違点を報告してください。
   agentbus の inbox を作業の区切りごとに確認し、進捗は report で送ってください。
   判断に迷ったら ask で質問してください。完了時は complete、続行できない場合は fail を呼んでください。
   取り消し要求を受けたら作業を止め、cancel_ack を呼んでください。'
```

`default_tools_approval_mode` は、Codex がこの MCP サーバのツールを個別の承認なしで呼び出すための設定です。`tool_timeout_sec` は、`ask` の回答待ちの上限（300 秒）より長い 330 秒に設定します。

## Opus からの指示、返信、状態確認

個別の指示は `--task` で担当者に送ります。共通の指示は `--to @context` で、指定したコンテキスト内の未終了タスクの担当者全員に送ります。メールボックスが満杯の担当者には届かず、その担当者は応答の `results` に `full` と示されます。ただし、該当する担当者が64人を超えると、要求全体が `too many recipients` で拒否されます。

```sh
./agentbus send --as opus --task cli-review-1 'reply の必須引数も確認してください。'
./agentbus send --as opus --to @context --context cli-review '報告には確認したファイル名を含めてください。'
```

質問に答えるときは、`watch` に表示された質問の `taskId` を `--task` に、同じ行の `messageId` を `--to-message` に指定します。

```sh
./agentbus reply --as opus --task cli-review-1 --to-message '<質問の messageId>' '必須引数だけを対象にしてください。'
```

タスクごとの状態は `tasks` で、参加者とその接続状況は `list` で確認できます。`tasks --active` は、終端以外のタスクだけを表示します。

```sh
./agentbus tasks
./agentbus tasks --active
./agentbus list
```

進行中の作業を取り消すときは、担当者に取り消しを要求します。担当者が作業を止めて `cancel_ack` を呼ぶと、取り消しが確定します。

```sh
./agentbus task cancel --as opus --task cli-review-1 '確認対象が変わったため、作業を止めてください。'
```

`codex exec` が終了してもタスクが未終了のままなら、Opus が `task close` で終了を確定します。異常終了なら `--state failed`、取り消しを確定する場合は `--state canceled` を指定します。

```sh
./agentbus task close --as opus --task cli-review-1 --state failed 'Codex が完了を通知する前に異常終了しました。'
```

## 通し確認

`scripts/e2e-codex.sh` は、`codex exec` が MCP 経由で1件のタスクを完了するまでを確かめ、不合格なら非ゼロで終了します。`agentbus` と `codex` の実行ファイルの場所は、環境変数 `AGENTBUS_BIN` と `CODEX_BIN` で指定できます。

```sh
CODEX_BIN=~/.local/bin/codex ./scripts/e2e-codex.sh
```

## ログの場所

ブローカーはメッセージとタスクの操作を、ローカルの日付ごとに `~/.agentbus/logs/YYYY-MM-DD.jsonl` に記録します。保存先はブローカーの起動時に `--log-dir` で指定できます。
