---
name: agentbus
description: agentbus を使って Codex（codex exec）に作業を委譲し、作業中の質問に答えたり、方針修正を送ったり、複数の Codex に共通の指示を一斉に送ったりする。途中で判断を仰がれそうな委譲、作業中に方針を変える可能性がある委譲、Codex 2体以上への同時の委譲（Claude Code 1 対 Codex N）、または利用者が agentbus を名指ししたときに使う。結果を一度受け取れば済む調査、レビュー、単発の実装には使わず、codex exec を直接使う。Use for interactive or parallel delegation to Codex via agentbus.
---

# agentbus による Codex への委譲

agentbus は、Claude Code と Codex のあいだで質問、回答、進捗報告、方針修正を中継するブローカーです。Codex は MCP ツール（`ask`、`report`、`inbox`、`complete`、`fail`、`cancel_ack`）で、Claude Code は CLI でブローカーとやり取りします。設計の詳細は [docs/design.md](https://github.com/izawa/agentbus/blob/main/docs/design.md) にあります。

## 前提

- agentbus の実行ファイル（`go install github.com/izawa/agentbus/cmd/agentbus@latest` で入ります）、認証済みの Codex CLI、bash、python3 が要ります。
- このスキルのディレクトリ（`${CLAUDE_SKILL_DIR}`。スキルを読み込んだときに示される Base directory と同じ場所です）に、起動スクリプト `run-codex.sh` と、Codex 全員に渡す共通の指示 `prompt.md` があります。

最初に、次のコマンドで実行ファイルと依存コマンドがそろっていることを確かめます。

```bash
"${CLAUDE_SKILL_DIR}/run-codex.sh" --check
```

成功すると、agentbus と codex の絶対パスが1行ずつ出力されます。起動スクリプトは、環境変数 `AGENTBUS_BIN` と `CODEX_BIN`、PATH、既定のインストール先（agentbus は Go のインストール先、codex は `~/.local/bin`）の順に探します。見つからない場合は、何が足りないかを表示して終了コード2で終わるので、利用者に導入を頼みます。出力された agentbus の絶対パスを、以下の `AB` に使います。

## コマンドの書き方

Bash ツールのシェル変数は、呼び出しをまたいで残りません。以下の例は、各呼び出しの先頭で次の2つを設定し直す前提で書いています。`AB` には前提の確認で出力された agentbus の絶対パスを、`RUN` には手順1で表示された絶対パスを、そのまま書きます。`AB` のパスは空白を含むことがあるので、二重引用符で囲みます。

```bash
AB="/path/to/agentbus"; RUN=/tmp/agentbus.XXXXXX
```

例の中の `<taskId>` のような山括弧は、実際の値に置き換えます。

## 手順

### 1. ブローカーを起動する

委譲1回につき、専用のディレクトリとブローカーを1つ用意します。ソケットとログが委譲ごとに分かれるので、ほかの委譲と名前やログが混ざりません。macOS ではソケットのパスが104バイト未満でなければならないので、`$TMPDIR` ではなく短い `/tmp` の下に作ります。

```bash
RUN=$(mktemp -d /tmp/agentbus.XXXXXX) && chmod 700 "$RUN" && echo "$RUN"
```

何も表示されずに失敗した場合は、先へ進みません。ブローカーは Bash ツールの `run_in_background: true` で起動し、ターンをまたいで動かし続けます。`timeout` には 7200000（2時間。既定の設定での上限）を指定します。対話型のセッションではバックグラウンドのコマンドに期限はありませんが、`claude -p` などの無人のセッションでは期限があり、指定しないと10分から30分で止められるためです。無人のセッションで使うときは、委譲全体が2時間以内に終わる大きさに作業を分けます。

```bash
AB="/path/to/agentbus"; RUN=/tmp/agentbus.XXXXXX; exec "$AB" daemon --socket "$RUN/bus.sock" --log-dir "$RUN/logs"
```

ブローカーは1秒もかからずに起動します。続けて `"$AB" list --socket "$RUN/bus.sock"` を実行し、JSON が返ることを確かめます。失敗した場合は、ブローカーのバックグラウンドタスクの出力を読み、終了していれば原因を直して起動し直します。`$RUN` の絶対パスと、ブローカーのバックグラウンドタスクの ID を控えておきます。ブローカーを再起動すると、未読とタスク状態は失われます。

### 2. Monitor で受信口を常駐させる

Codex を起動する前に、Monitor ツールで次のコマンドを起動します。`timeout_ms` は上限の 1800000（30分）にします。`claude -p` で1つのプロンプトを渡して動かしている場合は、上限が10分に切り詰められます。委譲がこれより長くかかるときは、下の手順で張り直します。

```bash
set -o pipefail; AB="/path/to/agentbus"; RUN=/tmp/agentbus.XXXXXX; "$AB" watch --socket "$RUN/bus.sock" --as claude 2>>"$RUN/watch.err" | tee -a "$RUN/watch.jsonl"
```

起動したら `"$AB" list --socket "$RUN/bus.sock"` を実行し、`claude` の `connected` が `true` であることを確かめます。

Codex からのメッセージは1行の JSON として通知されます。長い本文は通知の中で切り詰められるので、全文は `$RUN/watch.jsonl` で読みます。`messageId` を指定して本文だけを取り出すには、次のコマンドを使います。`jq` が入っていない場合は、`$RUN/watch.jsonl` を直接読みます。

```bash
RUN=/tmp/agentbus.XXXXXX; jq -r --arg id "<messageId>" 'select(.messageId == $id) | .parts[]? | .text // empty' "$RUN/watch.jsonl"
```

本文のない `working` は、担当者の MCP サーバが着手したときに自動で送る知らせです。これと、判断を求めていない進捗の報告には、返事を送る必要はありません。

Monitor が止まったら、次のように対処します。

- 期限で止まった場合は、手順8の終了条件を満たしていなければ、すぐに同じコマンドで張り直します。張り直すまでのあいだに届いた質問は通知されず、質問の期限（最長300秒）を過ぎると、担当者は回答を待つのをやめ、遅れた回答が届いていなければ自分の判断で進むか作業を打ち切るためです。止まっていた間に届いたメッセージはブローカーの受信箱に残っており、張り直すと通知されます。
- 期限より前に終了コード0以外で止まった場合は、`$RUN/watch.err` を読みます。ブローカーが止まっていれば、Codex をまだ起動していない段階なら手順1からやり直します。Codex を起動した後なら、手順5の「期限で止められた場合」と同じく、残りのプロセスを止めて利用者に報告します。

### 3. タスクを登録する

担当者ごとに `task start` を実行します。最初の応答の `contextId` を、2件目以降の `--context` に渡します。担当者名は `codex-1`、`codex-2` のように分けます。本文の引数を省くと標準入力を読むので、必ず渡します。

```bash
AB="/path/to/agentbus"; RUN=/tmp/agentbus.XXXXXX
"$AB" task start --socket "$RUN/bus.sock" --as claude --assignee codex-1 "（依頼の要約）"
"$AB" task start --socket "$RUN/bus.sock" --as claude --assignee codex-2 --context <contextId> "（依頼の要約）"
```

応答の `taskId` と担当者名の組を控えます。登録時の本文はログに残るだけで、Codex には届きません。実際の依頼は、手順5の依頼文に書きます。

### 4. 作業場所を決める

- 調査やレビューなど、ファイルを変更しない作業では、対象のチェックアウトを全員で共有し、sandbox は既定の `read-only` のままにします。
- ファイルを変更させる作業では、担当者ごとに git worktree を作り（`git worktree add -b <branch> "$RUN/wt-codex-1" <base>`）、sandbox を `workspace-write` にします。新しい worktree には、元のチェックアウトの未コミットの変更は入りません。その変更を前提にする依頼なら、先にコミットするか、作業場所を明記します。ビルドの設定がリポジトリのフォルダ名に依存する場合（`..` をフォルダ名で参照するパッケージなど）は、worktree を `$RUN/wt-codex-1/<リポジトリ名>` に作り、以降の手順の `$RUN/wt-codex-1` をこのパスに読み替えます。

### 5. 依頼文を書いて Codex を起動する

担当者ごとに、依頼文を `$RUN/task-codex-1.md` などに書きます。`prompt.md` の共通の指示は起動スクリプトが先頭に付けるので、依頼文には次のことだけを書きます。

- 目的と完了条件
- 対象のファイルと、変更してよい範囲
- 検証の方法。Codex のサンドボックスでは Unix ドメインソケットの bind が拒否されるので、ソケットを使うテストは委譲元が実行すると書きます。作業場所の外（ホームの下のキャッシュなど）に書き込むビルドやテスト（SwiftPM など）も同じです。
- 文体の指定がある場合は、文書とコードコメントを分けて書きます。

Codex は Bash ツールの `run_in_background: true` で、担当者ごとに起動します。手順1と同じ理由で、`timeout` には 7200000 を指定します。ブローカーか Codex が期限で止められた場合は、その場で起動し直して続けようとしません。ブローカーを起動し直すとタスクの状態が失われ、同じ担当者名を再利用すると古い MCP サーバと競合するためです。残っている Codex とブローカーを止め、`$RUN` と worktree を残したまま、中断の理由とどこまで進んだかを、手順9に沿って利用者に報告します。起動スクリプトは、依頼文が読めないか空の場合、Codex を起動せずに終了コード2で終わります。Codex が終了すると、バックグラウンドタスクの完了通知が届きます。

ファイルを変更しない作業（sandbox は `read-only`）の例です。

```bash
RUN=/tmp/agentbus.XXXXXX; "${CLAUDE_SKILL_DIR}/run-codex.sh" --socket "$RUN/bus.sock" --name codex-1 \
  --task <taskId> --cwd "<対象のチェックアウト>" --prompt "$RUN/task-codex-1.md" --out-dir "$RUN/out"
```

worktree でファイルを変更させる作業の例です。

```bash
RUN=/tmp/agentbus.XXXXXX; "${CLAUDE_SKILL_DIR}/run-codex.sh" --socket "$RUN/bus.sock" --name codex-1 \
  --task <taskId> --cwd "$RUN/wt-codex-1" --prompt "$RUN/task-codex-1.md" --out-dir "$RUN/out" \
  --sandbox workspace-write
```

### 6. 通知に対応する

依頼者としての操作には、すべて `--socket "$RUN/bus.sock" --as claude` を付けます。`send` と `reply` も、本文の引数を省くと標準入力を読むので、必ず渡します。

- **着手**（本文のない `"state":"working"`）: Codex の MCP サーバがブローカーに接続したときに、自動で送られます。担当者が作業を始めた合図として扱い、返信は要りません。着手の直後に送った方針修正は、Codex が次に `inbox` を呼んだときに届きます。取り消しは、次の `inbox` か `ask` で届きます。

- **質問**（`"state":"input-required"`）: 同じ行の `taskId` と `messageId` を使い、`reply` で答えます。`send` では質問の待機が解除されません。Codex は最長300秒しか待たないので、質問には先に答えます。期限を過ぎてから答えた場合、回答は通常のメッセージとして届き、Codex は次の `inbox` で読みます。

  ```bash
  "$AB" reply --socket "$RUN/bus.sock" --as claude --task <taskId> --to-message <messageId> "（回答）"
  ```

- **進捗報告**（本文のある `"state":"working"`）: 判断が要る内容のときだけ対応します。
- **方針修正**: 1人宛てと全員宛ては、次のように送ります。`@context` の応答の `results` に `full` があれば、その担当者には届いていません。`@context` は、同じコンテキストの未終了の担当者が64人を超えると、全員分を拒否します。

  ```bash
  "$AB" send --socket "$RUN/bus.sock" --as claude --task <taskId> "（1人への方針修正）"
  "$AB" send --socket "$RUN/bus.sock" --as claude --to @context --context <contextId> "（全員への方針修正）"
  ```

- **完了**（`completed`、`failed`、`canceled`）: 手順7で結果を確かめます。
- **取り消し**: `task cancel --task <taskId>` で要求すると、担当者は作業を止めて `canceled` を送ります。

### 7. 結果を確かめて取り込む

- タスクの終端と、Codex のプロセスの終了を、それぞれ確かめます。プロセスが終了したのにタスクが終端でない場合は、`$RUN/out/codex-N.err` と最終回答（`$RUN/out/codex-N-last.md`）を読みます。そのうえで `task close --task <taskId> --state failed "（理由）"` で閉じます。取り消し後に止まった場合は `--state canceled` を使います。`task close` が受け付ける状態はこの2つだけです。終端報告が届かなかっただけで作業は終わっていた場合（受信箱が満杯で拒否されたなど）も `failed` で閉じ、成果物は最終回答と差分をもとに確かめて採否を決めます。
- 完了報告の要約を鵜呑みにせず、差分（未追跡のファイルを含む）を読みます。ソケットを使うテストなど、Codex が実行できなかった検証は自分で実行します。
- Codex はコミットしないので、worktree のブランチを merge しても変更は移りません。worktree の変更は、未追跡のファイルと削除を含む差分（パッチ）にして、レビューしてから元のチェックアウトに当てます。まず、パッチを作ります。

  ```bash
  RUN=/tmp/agentbus.XXXXXX; git -C "$RUN/wt-codex-1" add -A && git -C "$RUN/wt-codex-1" diff --cached --binary HEAD >"$RUN/codex-1.patch"
  ```

  パッチを読んでレビューし、取り込むと決めてから、別の呼び出しで元のチェックアウトに当てます。`--3way` は `--index` を含むので、対象のファイルに未ステージの変更があると失敗し、成功すると取り込んだ変更はステージされた状態になります。新規ファイルについては `Falling back to direct application...` と表示されます。元になる版がないための通常の表示で、それ自体はエラーではありません。取り込めたかどうかは、`git apply` の終了コードが0であることと、次の確認で判断します。

  ```bash
  RUN=/tmp/agentbus.XXXXXX; git -C "<元のチェックアウト>" apply --3way "$RUN/codex-1.patch"
  ```

  当てた後、元のチェックアウトで `git status` と `git diff --cached` を読み、追加と削除を含めて意図どおりであることを確かめます。

### 8. 後始末

次の3つがすべて成り立つことを確かめます。

- 全担当者の Codex のプロセスが終了している。
- `"$AB" tasks --socket "$RUN/bus.sock" --active` の応答に `tasks` がない（未終了のタスクがない）。
- 登録した全タスクについて、担当者が送った終端の状態（`completed`、`failed`、`canceled`）の報告を読んでいる。自分が `task close` で閉じたタスクは除きます。

報告は通常 `$RUN/watch.jsonl` にあります。ない場合は、Monitor が止まっている間に届いた報告が受信箱に残っている可能性があるので、Monitor を張り直します。それでもない場合は（watch が受け取った直後に止まったなど）、ブローカーのログから読みます。ログには全メッセージが記録されています。

```bash
RUN=/tmp/agentbus.XXXXXX; grep -h '"taskId":"<taskId>"' "$RUN"/logs/*.jsonl | grep -E '"state":"(completed|failed|canceled)"'
```

確かめたら、Monitor、ブローカーの順に TaskStop で止めます。worktree は、取り込んだ後に `git worktree remove --force "$RUN/wt-codex-1"` と `git branch -D <branch>` で片付けます。取り込めなかった変更があるときや、失敗を調べるときは、`$RUN`（ログ、`watch.jsonl`、`watch.err`、`out/`）を残し、その場所を利用者に伝えます。次の条件がすべて成り立つときは、`rm -rf "$RUN"` で消します。

- 失敗したタスクがなく、取り込むと決めた変更をすべて取り込んである。
- 各担当者の最終回答（`$RUN/out/codex-N-last.md`）とブローカーのログ（`$RUN/logs/*.jsonl`）を読み、手順9の報告に書く担当者ごとの結果と、やり取りの件数と要点を控えてある。
- `RUN` の値が、手順1で表示されたこの委譲のパスと一致している。
- `git -C "<元のチェックアウト>" worktree list` に、`$RUN` の下の worktree が残っていない。macOS では `/tmp` が `/private/tmp` と表示されるので、`cd "$RUN" && pwd -P` で得た実パスと照合します。
- ログを残すよう利用者に頼まれていない。

### 9. 利用者に報告する

最終報告には、作業の結果に加えて次の3点を書きます。手順5の期限切れなどで途中で打ち切った場合も同じです。

- agentbus で何人に委譲したかを明記し、担当者ごとの作業内容と終了状態（`completed`、`failed`、`canceled`）を書きます。終端の報告を確かめられなかった担当者は、最後に確かめた作業と、終了状態が未確認であることを書きます。
- 届いた質問、送った方針修正、取り消しの要求について、それぞれの件数と要点を書きます。方針修正は、全員宛ても含めて送信1回を1件と数え、1人宛てか全員宛てかを添えます。回答できなかった質問や、届かなかった宛先があれば、それも書きます。作業の結果に反映されたかは、完了報告や差分で確かめられた場合だけ書きます。どれもなかった場合は、なかったと書きます。記録を確かめられなかった場合は、件数が未確認であることを書きます。
- `$RUN` を残した場合は、その絶対パスと残した理由を書きます。消した場合は、ログを消したことを書きます。
