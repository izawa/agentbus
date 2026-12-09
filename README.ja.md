# agentbus

[![test](https://github.com/izawa/agentbus/actions/workflows/test.yml/badge.svg)](https://github.com/izawa/agentbus/actions/workflows/test.yml)

[English](README.md) | 日本語

agentbus は、Claude Code から Codex への委譲を、作業の途中でも対話できるようにするブローカーと Claude Code プラグインです。

## 単発の Codex の委譲と何が違うか

`codex exec` で Codex に作業を任せる通常のやり方（Codex 用のスキルの多くがこの形です）では、Claude Code は依頼文を渡し、Codex が終わるまで最終回答を待つだけです。Codex は作業中に質問できないので、仕様のあいまいな点は推測で埋めます。依頼の前提が途中で変わっても、作業中の Codex に伝える手段はありません。推測が外れていたことには、結果を受け取ってから気付くことになります。

agentbus を使うと、作業中の Codex と Claude Code のあいだで、次のやり取りができます。

- **質問と回答**: Codex は判断に迷う点を質問し、回答が届くまで待ってから作業を続けます。
- **方針修正**: Claude Code は、作業中の Codex に指示を追加できます。1体だけに送ることも、同じ委譲の全員に一斉に送ることもできます。
- **取り消し**: Claude Code が取り消しを要求すると、Codex は作業を止めて応答します。
- **複数の Codex の並行作業**: Codex 2体以上に別々の作業を同時に任せ、それぞれの状態（作業中、回答待ち、完了など）を追えます。

結果を一度受け取れば済む調査、レビュー、小さな単発の実装なら、従来の単発の委譲で足ります。agentbus は、途中で判断を仰がれそうな委譲や、作業中に方針を変える可能性がある委譲、複数の Codex への同時の委譲で使います。

## Claude Code で使い始める

必要なものは次のとおりです。

- macOS または Linux
- Go 1.27.3 以降
- 認証済みの [Codex CLI](https://github.com/openai/codex)
- Monitor ツールが使える Claude Code（スキルは `agentbus watch` を Monitor で常駐させます）。モデルは問いません（Opus、Sonnet、Fable など）。
- bash と python3（スキルの起動スクリプトが使います）

1. agentbus の実行ファイルを入れます。

   ```sh
   go install github.com/izawa/agentbus/cmd/agentbus@latest
   ```

   入った版は `agentbus version` で確かめられます。コマンドが見つからない場合は、Go のインストール先（`go env GOBIN`。空なら `$(go env GOPATH)/bin`）が `PATH` に入っていません。スキルはこの場所も探すので、そのままでも動きます。古い版や使い方の説明が表示される場合（v0.1.3 以前には `version` がありません）は、`PATH` で別の `agentbus` が先に見つかっており、スキルもそちらを使います。`PATH` の順序を直すか、環境変数 `AGENTBUS_BIN` に新しい実行ファイルを指定してください。

   ```sh
   agentbus version
   ```

2. Claude Code で、このリポジトリをマーケットプレイスとして追加し、プラグインを入れます。

   ```text
   /plugin marketplace add izawa/agentbus
   /plugin install agentbus@agentbus
   ```

3. Claude Code に委譲を頼みます。途中で質問や方針修正が要りそうな委譲や、複数の Codex への同時の委譲を頼むと、プラグインの `agentbus` スキルが読み込まれます。`/agentbus:agentbus` で名指しすることもできます。

   ```text
   /agentbus:agentbus Codex 2体に、README と設計書の CLI の説明が実装と食い違っていないかを分担して調べさせて。迷う点があれば質問させて。
   ```

スキルは、委譲ごとにブローカーを起動し、Codex を起動して質問に答え、終わったら結果を確かめて後始末をします。手順は [skills/agentbus/SKILL.md](skills/agentbus/SKILL.md) にあります。agentbus と codex は、環境変数 `AGENTBUS_BIN` と `CODEX_BIN`、PATH、既定のインストール先（agentbus は Go のインストール先、codex は `~/.local/bin`）の順に探します。

## 更新する

プラグインと実行ファイルは、別々に更新します。どちらの更新が必要かは、[リリースノート](https://github.com/izawa/agentbus/releases)で確かめてください。

1. プラグインは、Claude Code の `/plugin` から更新するか、ターミナルで次のコマンドを実行します。新しいスキルは、Claude Code の次の起動時に読み込まれます。開いているセッションでは、`/reload-plugins` を実行するか、Claude Code を起動し直します。`/reload-plugins` は手元に入っている版を読み込み直すだけなので、更新の代わりにはならず、更新の後に実行します。

   ```sh
   claude plugin marketplace update agentbus
   claude plugin update agentbus@agentbus
   ```

2. 前回のインストール以降に実行ファイルが変わっている場合は、入れ直してから、入った版を確かめます。

   ```sh
   go install github.com/izawa/agentbus/cmd/agentbus@latest
   agentbus version
   ```

   コマンドが見つからない場合や、古い版や使い方の説明が表示される場合は、「[Claude Code で使い始める](#claude-code-で使い始める)」の手順1を参照してください。環境変数 `AGENTBUS_BIN` を指定している場合、スキルはその実行ファイルを使います。版は `"$AGENTBUS_BIN" version` で確かめられます。

新しいリリースの通知を受け取るには、GitHub のこのリポジトリのページで **Watch** → **Custom** → **Releases** を選びます。

## 仕組み

agentbus は、同じホストで動くエージェント同士の通信を中継するブローカーです。メッセージは、Unix ドメインソケット上で、改行区切りの JSON としてやり取りします。[設計書](docs/design.md) に、プロトコルと、A2A のタスク状態に沿ったタスクの状態遷移を記載しています。

- **Codex 側**: `agentbus mcp` は、Codex が読み込む stdio の MCP サーバです。6つのツールを提供します。`ask`（質問を送り、回答を待つ）、`report`（進捗の報告）、`inbox`（方針修正と取り消し要求の受け取り）、`complete`、`fail`、`cancel_ack` です。
- **Claude Code 側**: Claude Code は `agentbus watch` を Monitor ツールで常駐させるので、Codex からのメッセージは1件ずつ通知として届きます。回答や指示には、短時間で終わる CLI のコマンド（`reply`、`send`、`task start`、`task cancel`、`task close`、`tasks`、`list`）を使います。
- **ブローカー**: `agentbus daemon` は、タスクごとの状態（`submitted`、`working`、`input-required`、`completed`、`failed`、`canceled`）を管理します。タスク内のメッセージは宛先を自動で決めて配送し、`--to @context` では同じ委譲の未終了のタスク全員に一斉に送ります。回答のない質問は、期限が来たら打ち切ります。

以下の節では、スキルを使わずに CLI を手で操作する方法を説明します。

## ビルドとブローカーの起動

リポジトリのルートで次のコマンドを実行します。

```sh
go build -o agentbus ./cmd/agentbus
./agentbus daemon
```

ブローカーは既定で `~/.agentbus/bus.sock` で接続を待ち受けます。この端末は起動したままにし、以降のコマンドも同じリポジトリのルートから実行します。

## Claude Code での受信とタスク登録

Claude Code の Monitor ツールで次のコマンドを起動します（手で試すなら2つ目の端末で起動します）。以降、Codex から質問や進捗が届くと、`watch` がメッセージを標準出力に 1 行ずつ JSON で表示します。

```sh
./agentbus watch --as claude
```

Claude Code の Bash ツールで（手で試すなら3つ目の端末で）担当者と依頼内容を登録します。この例ではタスク ID を `cli-review-1`、関連するタスクをまとめるコンテキスト ID を `cli-review` とします。

```sh
./agentbus task start --as claude --assignee codex-1 --task cli-review-1 --context cli-review \
  'CLI の引数を設計書と照合し、相違点を報告してください。'
```

`--task` と `--context` を省略すると、CLI が ID を発行し、応答の `taskId` と `contextId` に返します。同じ委譲に担当者を追加するときは、別の担当者名と新しいタスク ID を使い、`--context` に同じ値を指定します。

送信と照会のコマンド（`send`、`reply`、`task`、`tasks`、`list`）は、応答を1行の JSON で標準出力に出します。ブローカーが要求を拒否した場合は `"ok":false` とエラー文を含む JSON を出し、終了コード1で終わります。CLI 自身が引数の誤りを検出した場合と、ブローカーに接続できない場合（接続時の `hello` が拒否された場合を含む）は、標準出力には何も出さず、標準エラーにエラーを出して0以外の終了コードで終わります。`send`、`reply`、`task start` は、必須の引数を指定して本文だけを省くと、標準入力を EOF まで（768 KiB まで）読み、末尾の改行を1つ除いて本文にします。パイプで長い本文を渡せる一方、端末から実行すると入力待ちになります。

## Codex の起動と MCP の設定

Claude Code はタスク登録後に次のコマンドをバックグラウンドで実行します。Codex は依頼内容を起動プロンプトで受け取ります。`agentbus mcp` には登録時の担当者名とタスク ID を渡します。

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

## Claude Code からの指示、返信、状態確認

個別の指示は `--task` で担当者に送ります。共通の指示は `--to @context` で、指定したコンテキスト内の未終了タスクの担当者全員に送ります。メールボックスが満杯の担当者には届かず、その担当者は応答の `results` に `full` と示されます。ただし、該当する担当者が64人を超えると、要求全体が `too many recipients (max 64)` で拒否されます。

```sh
./agentbus send --as claude --task cli-review-1 'reply の必須引数も確認してください。'
./agentbus send --as claude --to @context --context cli-review '報告には確認したファイル名を含めてください。'
```

質問に答えるときは、`watch` に表示された質問の `taskId` を `--task` に、同じ行の `messageId` を `--to-message` に指定します。

```sh
./agentbus reply --as claude --task cli-review-1 --to-message '<質問の messageId>' '必須引数だけを対象にしてください。'
```

タスクごとの状態は `tasks` で、参加者と、それぞれに受信用の接続（`watch` や `agentbus mcp` が張る接続）があるかどうかは `list` で確認できます。`tasks --active` は、終端以外のタスクだけを表示します。

```sh
./agentbus tasks
./agentbus tasks --active
./agentbus list
```

進行中の作業を取り消すときは、担当者に取り消しを要求します。担当者が作業を止めて `cancel_ack` を呼ぶと、取り消しが確定します。

```sh
./agentbus task cancel --as claude --task cli-review-1 '確認対象が変わったため、作業を止めてください。'
```

`codex exec` が終了してもタスクが未終了のままなら、Claude Code が `task close` で終了を確定します。異常終了なら `--state failed`、取り消しを確定する場合は `--state canceled` を指定します。

```sh
./agentbus task close --as claude --task cli-review-1 --state failed 'Codex が完了を通知する前に異常終了しました。'
```

## 通し確認

`scripts/e2e-codex.sh`（zsh が必要です）は、`codex exec` が MCP 経由で1件のタスクを完了するまでを確かめ、不合格なら非ゼロで終了します。`agentbus` と `codex` の実行ファイルの場所は、環境変数 `AGENTBUS_BIN` と `CODEX_BIN` で指定できます。

```sh
./scripts/e2e-codex.sh
```

## ログの場所

ブローカーはメッセージとタスクの操作を、ローカルの日付ごとに `~/.agentbus/logs/YYYY-MM-DD.jsonl` に記録します。保存先はブローカーの起動時に `--log-dir` で指定できます。

## ライセンス

[MIT](LICENSE)
