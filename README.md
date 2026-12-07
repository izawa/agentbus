# agentbus

English | [日本語](README.ja.md)

agentbus is a broker and a Claude Code plugin that lets Claude Code (Opus) stay in conversation with Codex while Codex works on a delegated task.

## How is this different from a one-shot Codex delegation?

The usual way to hand work to Codex, and the way most Codex skills work, is `codex exec`: Claude Code passes a prompt and waits for the final answer. Codex cannot ask anything along the way, so it fills gaps in the spec with guesses, and if the premise of the task changes midway, there is no way to tell the running Codex. You find out a guess was wrong only when the result comes back.

With agentbus, Claude Code and a working Codex can exchange messages during the task:

- **Questions and answers.** Codex asks when it needs a decision and waits for the answer before continuing.
- **Course corrections.** Claude Code can send additional instructions to one Codex or to every Codex in the same delegation at once.
- **Cancellation.** Claude Code can ask Codex to stop, and Codex acknowledges.
- **Parallel work.** Claude Code can run two or more Codex instances on separate tasks and track each one's state (working, waiting for an answer, completed, and so on).

For research, reviews, or small implementations where receiving the result once is enough, a one-shot delegation is still the simpler choice. Use agentbus for delegations that may need decisions or course corrections along the way, and for parallel delegation to several Codex instances.

## Quick start in Claude Code

Requirements:

- macOS or Linux
- Go 1.27.3 or later
- [Codex CLI](https://github.com/openai/codex), signed in
- Claude Code with the Monitor tool (the skill keeps `agentbus watch` running in it)
- bash and python3 (used by the skill's launcher script)

1. Install the agentbus binary:

   ```sh
   go install github.com/izawa/agentbus/cmd/agentbus@latest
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

## How it works

agentbus relays messages between agents running on the same host over a Unix domain socket, as newline-delimited JSON. The [design document](docs/design.md) (in Japanese) describes the protocol and the task state machine, which follows the task states of A2A.

- **Codex side.** `agentbus mcp` is a stdio MCP server that Codex loads. It exposes six tools: `ask` (send a question and wait for the answer), `report` (progress), `inbox` (receive course corrections and cancel requests), `complete`, `fail`, and `cancel_ack`.
- **Opus side.** Opus keeps `agentbus watch` running in its Monitor tool, so every message from Codex arrives as a notification, and uses short-lived CLI commands (`reply`, `send`, `task start`, `task cancel`, `task close`, `tasks`, `list`) to answer and steer.
- **Broker.** `agentbus daemon` tracks each task's state (`submitted`, `working`, `input-required`, `completed`, `failed`, `canceled`), routes messages within a task automatically, broadcasts to every open task of a delegation with `--to @context`, and times out unanswered questions.

## Manual usage

Build the binary and start the broker in one terminal:

```sh
go build -o agentbus ./cmd/agentbus
./agentbus daemon
```

The broker listens on `~/.agentbus/bus.sock` by default and logs every message and task operation to `~/.agentbus/logs/YYYY-MM-DD.jsonl` (change it with `--log-dir`).

In a second terminal (Opus runs it in its Monitor tool), receive messages. `watch` keeps running and prints each message as one line of JSON:

```sh
./agentbus watch --as opus
```

In a third terminal (Opus uses its Bash tool), register a task:

```sh
./agentbus task start --as opus --assignee codex-1 --task review-1 --context review \
  'Compare the CLI flags with the design document and report any differences.'
```

Launch Codex with the agentbus MCP server, passing the assignee name and task ID used above:

```sh
codex exec \
  -c "mcp_servers.agentbus.command=\"$PWD/agentbus\"" \
  -c 'mcp_servers.agentbus.args=["mcp","--name","codex-1","--task","review-1"]' \
  -c 'mcp_servers.agentbus.default_tools_approval_mode="approve"' \
  -c 'mcp_servers.agentbus.tool_timeout_sec=330' \
  'Compare the CLI flags with the design document and report any differences.
   Check the agentbus inbox at each milestone, ask when you need a decision,
   and finish with complete or fail. If you receive a cancel request, stop and call cancel_ack.'
```

`default_tools_approval_mode` lets Codex call the agentbus tools without per-call approval. `tool_timeout_sec` must exceed the 300-second limit on waiting for an answer to `ask`.

Answer a question with the `taskId` and `messageId` shown by `watch`, send a course correction to one task or to every open task of the delegation, and check the state:

```sh
./agentbus reply --as opus --task review-1 --to-message '<messageId>' 'Only check the required flags.'
./agentbus send --as opus --task review-1 'Also check the reply command.'
./agentbus send --as opus --to @context --context review 'Include file names in your reports.'
./agentbus tasks --active
./agentbus list
```

Commands that send or query print the broker's response as one line of JSON. When the broker rejects a request, the JSON contains `"ok":false` and the command exits with status 1. `send`, `reply`, and `task start` read the message body from standard input when it is omitted.

`scripts/e2e-codex.sh` (requires zsh) runs one task end to end through `codex exec` and exits non-zero on failure.

## License

[MIT](LICENSE)
