# 段階4の評価の記録

2026-12-07 に、Opus 1 対 Codex 3 で agentbus 自身の改善3件を委譲した評価の記録です。評価の結論は、設計書（[docs/design.md](../../docs/design.md)）の12.3節にあります。ここには、その結論の根拠となる入力と出力を残します。

## ファイル

| ファイル | 内容 |
|---|---|
| `prompt-1.md`〜`prompt-3.md` | 各 Codex に渡した指示文です。前半の進め方は3件で共通で、「あなたの作業」以降がタスクごとに異なります。 |
| `run-codex.sh` | Codex の起動に使ったスクリプトです。`codex exec -s workspace-write` を、タスクごとの git worktree で起動します。 |
| `broker-log.jsonl` | ブローカーのログです。タスクの登録、全メッセージ、受信用接続の接続と切断を含みます。 |
| `codex-1-last.md`〜`codex-3-last.md` | 各 Codex の最終回答です。 |

`run-codex.sh` と最終回答に含まれるパスは、評価時の作業ディレクトリ（`/private/tmp/...`）を指しており、現在は存在しません。worktree の変更は、レビューのうえ master に取り込み済みです。

## タスク

| 担当 | タスク | 成果 |
|---|---|---|
| codex-1 | README の作成 | リポジトリ直下の `README.md` |
| codex-2 | 通し確認スクリプトのリポジトリ化 | `scripts/e2e-codex.sh` |
| codex-3 | 終端タスクの扱いの改善 | `tasks` の絞り込み（`--active`、`activeOnly`、`taskId`） |

## 各 Codex のツール呼び出し

Codex の全記録（標準エラーの出力）は、読んだファイルの全文を含み大きいため、ここには残していません。そこから、agentbus のツールを呼んだ順序だけを書き写します。

| 担当 | 呼び出しの順序 |
|---|---|
| codex-1 | inbox → report → inbox → report → inbox → report → report → inbox → complete |
| codex-2 | inbox → report → inbox → report → inbox → report → inbox → report → complete |
| codex-3 | inbox → report → ask → inbox → inbox → report → inbox → report → complete |

## 経過

時刻は、最初のタスクを登録してからの秒数です。`broker-log.jsonl` から集計しました。

| 秒 | 送信者 | 内容 |
|---|---|---|
| 29.9 | codex-1、codex-2、codex-3 | 着手の表明（`working`） |
| 36.5 | opus | `@context` 宛ての方針修正（完了報告に検証の結果を書くこと） |
| 53.9 | codex-3 | 質問（終端タスクへの対処方針） |
| 60.9 | opus | codex-3 への回答 |
| 114.6 | opus | codex-3 へのタスク内の補足（ソケットを使うテストは依頼者が実行すること） |
| 115.6 | codex-1 | 完了 |
| 178.8 | codex-3 | 完了 |
| 181.0 | codex-2 | 完了 |

この間に、3体はほかに進捗報告を計11件送っています。
