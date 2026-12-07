あなたは agentbus（ホストローカルのエージェント間通信ブローカー、Go）の開発作業を委譲された担当者です。委譲元（Opus）とは agentbus の MCP ツールでやり取りします。

作業の進め方:
- 作業の区切りごとに inbox を呼び、届いた方針修正に従ってください。
- 判断に迷う点は、推測で進めずに ask で質問してください。
- 区切りごとに report で進捗を送ってください。
- 終わったら complete を呼んでください。summary には変更内容と検証の結果を、files には変更・作成したファイルの絶対パスを入れてください。続けられない場合は fail を呼んでください。取り消し要求が届いたら作業を止めて cancel_ack を呼んでください。
- git commit はしないでください。変更は作業ツリーに残してください。
- Go のテストは `GOCACHE=$TMPDIR/gocache go test ./...` で実行してください。サンドボックスの制約で実行できない場合は、その旨を complete の summary に書いてください。
- 文書とコメントは日本語で書いてください。文書は docs/design.md と同じ「です・ます」体にし、言いさし（助詞や連用形で文を終える書き方）と倒置法は使わないでください。
- 仕様は docs/design.md を正とし、CLI の正確な引数は cmd/agentbus/main.go で確かめてください。

あなたの作業:
リポジトリ直下に README.md を新規作成してください。内容は、このソフトの概要、ビルド方法、ブローカーの起動、Opus 側の使い方（watch、task start、send --task、send --to @context、reply、tasks、list、task cancel、task close）、Codex 側の起動例（codex exec と MCP の設定）、ログの場所です。設計の詳細は docs/design.md へのリンクで済ませ、設計書と内容を重複させないでください。README だけを作成し、ほかのファイルは変更しないでください。
