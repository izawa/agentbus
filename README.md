# agentbus

[![test](https://github.com/izawa/agentbus/actions/workflows/test.yml/badge.svg)](https://github.com/izawa/agentbus/actions/workflows/test.yml)

English | [日本語](README.ja.md)

agentbus is a broker and a Claude Code plugin that lets Claude Code stay in conversation with Codex while Codex works on a delegated task.

## How is this different from a one-shot Codex delegation?

The usual way to hand work to Codex, and the way most Codex skills work, is `codex exec`: Claude Code passes a prompt and waits for the final answer. Codex cannot ask anything along the way, so it fills gaps in the spec with guesses, and if the premise of the task changes midway, there is no way to tell the running Codex. You find out a guess was wrong only when the result comes back.

With agentbus, Claude Code and a working Codex can exchange messages during the task:

- **Questions and answers.** Codex asks when it needs a decision and waits for the answer before continuing.
- **Course corrections.** Claude Code can send additional instructions to one Codex or to every Codex in the same delegation at once.
- **Cancellation.** Claude Code can ask Codex to stop, and Codex stops and acknowledges.
- **Parallel work.** Claude Code can run two or more Codex instances on separate tasks and track each one's state (working, waiting for an answer, completed, and so on).

For research, reviews, or small one-off implementations where you only need the result once, a one-shot delegation is enough. Use agentbus for delegations that may need decisions or course corrections along the way, and for parallel delegation to several Codex instances.

## Quick start in Claude Code

Requirements:

- macOS or Linux
- Go 1.27.3 or later
- [Codex CLI](https://github.com/openai/codex), signed in
- Claude Code with the Monitor tool (the skill keeps `agentbus watch` running in it). Any Claude model works (Opus, Sonnet, Fable, and so on).
- bash and python3 (used by the skill's launcher script)

1. Install the agentbus binary:

   ```sh
   go install github.com/izawa/agentbus/cmd/agentbus@latest
   ```

   Check the installed version with `agentbus version`. If the command is not found, Go's install directory (`go env GOBIN`, or `$(go env GOPATH)/bin` if that is empty) is not on your `PATH`. The skill also looks in that directory, so it still works. If it prints an older version or a usage message (v0.1.3 and earlier have no `version` command), another `agentbus` comes first on your `PATH`, and the skill would use it too. Fix the order of `PATH`, or set `AGENTBUS_BIN` to the new binary.

   ```sh
   agentbus version
   ```

2. In Claude Code, add this repository as a marketplace and install the plugin:

   ```text
   /plugin marketplace add izawa/agentbus
   /plugin install agentbus@agentbus
   ```

3. Ask Claude Code to delegate. The plugin's `agentbus` skill loads when you ask for a delegation that may need questions or course corrections along the way, or for parallel delegation to several Codex instances. You can also invoke it by name:

   ```text
   /agentbus:agentbus Have two Codex instances split up checking whether the CLI descriptions in the README and the design document match the implementation. Let them ask if anything is unclear.
   ```

The skill starts a broker for each delegation, launches Codex, answers its questions, checks the results, and cleans up afterwards. See [skills/agentbus/SKILL.md](skills/agentbus/SKILL.md) for the procedure (in Japanese; Claude Code reads it, not you). The skill looks for `agentbus` and `codex` in the environment variables `AGENTBUS_BIN` and `CODEX_BIN`, then on `PATH`, then in the default install locations (Go's install directory for agentbus, `~/.local/bin` for codex).

## Updating

The plugin and the binary are updated separately. Check the [release notes](https://github.com/izawa/agentbus/releases) to see which of them need updating.

1. Update the plugin from `/plugin` in Claude Code, or run these commands in a terminal. Claude Code loads the new skill the next time it starts. In a session that is already open, run `/reload-plugins` or restart Claude Code. `/reload-plugins` only reloads the version already installed, so run it after the update, not instead of it.

   ```sh
   claude plugin marketplace update agentbus
   claude plugin update agentbus@agentbus
   ```

2. If the binary has changed since you last installed it, reinstall it and check its version:

   ```sh
   go install github.com/izawa/agentbus/cmd/agentbus@latest
   agentbus version
   ```

   If the command is not found, or it prints an older version or a usage message, see step 1 of [Quick start in Claude Code](#quick-start-in-claude-code). If you set `AGENTBUS_BIN`, the skill uses that binary; check it with `"$AGENTBUS_BIN" version`.

To be notified of new releases, choose **Watch** → **Custom** → **Releases** on this repository's GitHub page.

## How it works

agentbus is a broker that relays messages between agents running on the same host. Messages travel over a Unix domain socket as newline-delimited JSON. The [design document](docs/design.md) (in Japanese) describes the protocol and the task state machine, which follows the task states of A2A.

- **Codex side.** `agentbus mcp` is a stdio MCP server that Codex loads. It exposes six tools: `ask` (send a question and wait for the answer), `report` (progress), `inbox` (receive course corrections and cancel requests), `complete`, `fail`, and `cancel_ack`.
- **Claude Code side.** Claude Code keeps `agentbus watch` running in its Monitor tool, so every message from Codex arrives as a notification, and uses short-lived CLI commands (`reply`, `send`, `task start`, `task cancel`, `task close`, `tasks`, `list`) to answer and steer.
- **Broker.** `agentbus daemon` tracks each task's state (`submitted`, `working`, `input-required`, `completed`, `failed`, `canceled`), routes messages within a task automatically, broadcasts to every open task of a delegation with `--to @context`, and times out unanswered questions.

The following sections show how to drive the CLI by hand, without the skill.

## Build and start the broker

Run the following at the root of the repository:

```sh
go build -o agentbus ./cmd/agentbus
./agentbus daemon
```

The broker listens on `~/.agentbus/bus.sock` by default. Keep this terminal open, and run the remaining commands from the root of the repository as well.

## Receiving messages and registering a task in Claude Code

Start the following command in Claude Code's Monitor tool (or in a second terminal if you are trying it by hand). From then on, `watch` prints each question or progress report from Codex to standard output as one line of JSON.

```sh
./agentbus watch --as claude
```

Register the assignee and the request with Claude Code's Bash tool (or in a third terminal). This example uses `cli-review-1` as the task ID and `cli-review` as the context ID, which groups related tasks.

```sh
./agentbus task start --as claude --assignee codex-1 --task cli-review-1 --context cli-review \
  'Compare the CLI arguments with the design document and report any differences.'
```

If you omit `--task` and `--context`, the CLI issues IDs and returns them as `taskId` and `contextId` in the response. To add another assignee to the same delegation, use a different assignee name and a new task ID, and pass the same value to `--context`.

Commands that send or query (`send`, `reply`, `task`, `tasks`, `list`) print the response as one line of JSON on standard output. When the broker rejects a request, the JSON contains `"ok":false` and an error message, and the command exits with status 1. When the CLI itself detects a usage error, or cannot connect to the broker (including when the broker rejects the connection's `hello`), it prints nothing on standard output, writes the error to standard error, and exits with a non-zero status. If you give `send`, `reply`, or `task start` their required flags but omit the message body, they read standard input until EOF (up to 768 KiB) and use it as the body, minus one trailing newline. This lets you pipe in a long body, but from a terminal the command waits for input.

## Launching Codex with the MCP server

After registering the task, Claude Code runs the following command in the background. Codex receives the request in its startup prompt. Pass the assignee name and task ID used at registration to `agentbus mcp`.

```sh
codex exec \
  -c "mcp_servers.agentbus.command=\"$PWD/agentbus\"" \
  -c 'mcp_servers.agentbus.args=["mcp","--name","codex-1","--task","cli-review-1"]' \
  -c 'mcp_servers.agentbus.default_tools_approval_mode="approve"' \
  -c 'mcp_servers.agentbus.tool_timeout_sec=330' \
  'Compare the CLI arguments with the design document and report any differences.
   Check the agentbus inbox at each milestone, and send progress with report.
   Use ask when you need a decision. Call complete when done, or fail if you cannot continue.
   If you receive a cancel request, stop working and call cancel_ack.'
```

`default_tools_approval_mode` lets Codex call this MCP server's tools without per-call approval. Set `tool_timeout_sec` to 330 seconds, longer than the 300-second limit on waiting for an answer to `ask`.

## Instructions, replies, and status from Claude Code

Send an instruction to one assignee with `--task`. Send a shared instruction with `--to @context` to the assignees of every open task in the given context. An assignee whose mailbox is full does not receive it and is marked `full` in the response's `results`. If more than 64 assignees match, the whole request is rejected with `too many recipients (max 64)`.

```sh
./agentbus send --as claude --task cli-review-1 'Also check the required arguments of reply.'
./agentbus send --as claude --to @context --context cli-review 'Include the names of the files you checked in your reports.'
```

To answer a question, pass the question's `taskId` shown by `watch` to `--task`, and the `messageId` on the same line to `--to-message`.

```sh
./agentbus reply --as claude --task cli-review-1 --to-message '<messageId of the question>' 'Only cover the required arguments.'
```

`tasks` shows the state of each task, and `list` shows the participants and whether each has a receiving connection (the one `watch` or `agentbus mcp` holds). `tasks --active` shows only tasks that have not reached a terminal state.

```sh
./agentbus tasks
./agentbus tasks --active
./agentbus list
```

To cancel work in progress, ask the assignee to cancel. The cancellation is final when the assignee stops working and calls `cancel_ack`.

```sh
./agentbus task cancel --as claude --task cli-review-1 'The scope changed. Please stop working.'
```

If `codex exec` exits while its task is still open, Claude Code closes the task with `task close`. Use `--state failed` for an abnormal exit, and `--state canceled` to finalize a cancellation.

```sh
./agentbus task close --as claude --task cli-review-1 --state failed 'Codex exited abnormally before reporting completion.'
```

## End-to-end check

`scripts/e2e-codex.sh` (requires zsh) checks that `codex exec` completes one task through MCP, and exits non-zero on failure. You can set the locations of the `agentbus` and `codex` binaries with the environment variables `AGENTBUS_BIN` and `CODEX_BIN`.

```sh
./scripts/e2e-codex.sh
```

## Logs

The broker logs messages and task operations to `~/.agentbus/logs/YYYY-MM-DD.jsonl`, one file per local date. You can change the directory with `--log-dir` when starting the broker.

## License

[MIT](LICENSE)
