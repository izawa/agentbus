// agentbus はホストローカルのエージェント間通信を中継する。設計書は docs/design.md。
//
//	agentbus daemon [--socket PATH] [--log-dir DIR]
//	agentbus send   --as NAME --to NAME[,NAME...] [TEXT...]       名前を指定して送る
//	agentbus send   --as NAME --task ID [TEXT...]                  タスクの相手側に送る
//	agentbus send   --as NAME --to @context --context ID [TEXT...] 委譲全体に一斉に送る
//	agentbus reply  --as NAME --task ID --to-message ID [TEXT...]
//	agentbus watch  --as NAME [--description TEXT]
//	agentbus task start  --as NAME --assignee NAME [--task ID] [--context ID] [TEXT...]
//	agentbus task cancel --as NAME --task ID [TEXT...]
//	agentbus task close  --as NAME --task ID --state failed|canceled [TEXT...]
//	agentbus tasks [--active]
//	agentbus list
//	agentbus mcp --name NAME --task ID [--socket PATH]   stdio の MCP サーバ（担当者用）
//	agentbus version
//
// send、reply、task start は、TEXT がなければ標準入力を読む。
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/izawa/agentbus/internal/broker"
	"github.com/izawa/agentbus/internal/client"
	"github.com/izawa/agentbus/internal/mcp"
	"github.com/izawa/agentbus/internal/protocol"
	"github.com/izawa/agentbus/internal/version"
)

const watchWaitMs = 30_000

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "daemon":
		err = runDaemon(os.Args[2:])
	case "send":
		err = runSend(os.Args[2:])
	case "watch":
		err = runWatch(os.Args[2:])
	case "reply":
		err = runReply(os.Args[2:])
	case "task":
		err = runTask(os.Args[2:])
	case "tasks":
		err = runQuery("tasks", protocol.OpTasks, os.Args[2:])
	case "list":
		err = runQuery("list", protocol.OpList, os.Args[2:])
	case "mcp":
		err = runMCP(os.Args[2:])
	case "version":
		err = runVersion(os.Args[2:], os.Stdout)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "agentbus:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: agentbus daemon|send|reply|watch|task start|task cancel|task close|tasks|list|mcp|version [flags]")
	os.Exit(2)
}

func runVersion(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("version", flag.ExitOnError)
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	_, err := fmt.Fprintln(out, version.Current)
	return err
}

func baseDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "agentbus:", err)
		os.Exit(1)
	}
	return filepath.Join(home, ".agentbus")
}

func socketFlag(fs *flag.FlagSet) *string {
	return fs.String("socket", filepath.Join(baseDir(), "bus.sock"), "ブローカーのソケットのパス")
}

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	socket := socketFlag(fs)
	logDir := fs.String("log-dir", filepath.Join(baseDir(), "logs"), "ログを書くディレクトリ")
	fs.Parse(args)

	b, err := broker.New(broker.Config{LogDir: *logDir, UID: -1})
	if err != nil {
		return err
	}
	ln, cleanup, err := broker.Listen(*socket)
	if err != nil {
		b.Close()
		return err
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		ln.Close() // Serve を戻す
	}()
	fmt.Fprintf(os.Stderr, "agentbus: listening on %s, logging to %s\n", *socket, *logDir)
	err = b.Serve(ln)
	// ブローカー（ログ）を止めてからロックを外す。逆にすると、次のブローカーと同じログに同時に書き得る。
	b.Close()
	cleanup()
	return err
}

func runSend(args []string) error {
	fs := flag.NewFlagSet("send", flag.ExitOnError)
	socket := socketFlag(fs)
	as := fs.String("as", "", "送信者名（必須）")
	to := fs.String("to", "", "宛先名。複数はカンマ区切り。@context で委譲全体に送る")
	taskID := fs.String("task", "", "タスク ID。指定すると宛先はタスクの相手側になる")
	contextID := fs.String("context", "", "contextId。--to @context のときは必須")
	fs.Parse(args)
	if *as == "" || (*to == "") == (*taskID == "") {
		return errors.New("--as and exactly one of --to and --task are required")
	}
	parts, err := textParts(fs, true)
	if err != nil {
		return err
	}
	req := protocol.Request{Op: protocol.OpSend, TaskID: *taskID, ContextID: *contextID, Parts: parts}
	if *to != "" {
		req.To = strings.Split(*to, ",")
	}
	return request(*socket, *as, req)
}

func runReply(args []string) error {
	fs := flag.NewFlagSet("reply", flag.ExitOnError)
	socket := socketFlag(fs)
	as := fs.String("as", "", "送信者名（必須）")
	taskID := fs.String("task", "", "タスク ID（必須）")
	replyTo := fs.String("to-message", "", "回答する質問の messageId（必須）")
	fs.Parse(args)
	if *as == "" || *taskID == "" || *replyTo == "" {
		return errors.New("--as, --task and --to-message are required")
	}
	parts, err := textParts(fs, true)
	if err != nil {
		return err
	}
	return request(*socket, *as, protocol.Request{Op: protocol.OpSend, TaskID: *taskID, ReplyTo: *replyTo, Parts: parts})
}

func runTask(args []string) error {
	if len(args) < 1 {
		usage()
	}
	fs := flag.NewFlagSet("task "+args[0], flag.ExitOnError)
	socket := socketFlag(fs)
	as := fs.String("as", "", "依頼者名（必須）")
	taskID := fs.String("task", "", "タスク ID")
	switch args[0] {
	case "start":
		assignee := fs.String("assignee", "", "担当者名（必須）")
		contextID := fs.String("context", "", "contextId。省略すると新しく採番する")
		fs.Parse(args[1:])
		if *as == "" || *assignee == "" {
			return errors.New("--as and --assignee are required")
		}
		// ID は依頼者が決める。codex exec の起動引数に渡せるよう、応答に含めて出力する（6.4節）。
		if *taskID == "" {
			*taskID = protocol.NewULID(time.Now())
		}
		if *contextID == "" {
			*contextID = protocol.NewULID(time.Now())
		}
		parts, err := textParts(fs, true)
		if err != nil {
			return err
		}
		return request(*socket, *as, protocol.Request{
			Op: protocol.OpTaskStart, TaskID: *taskID, ContextID: *contextID, Assignee: *assignee, Parts: parts,
		})
	case "cancel", "close":
		var state *string
		if args[0] == "close" {
			state = fs.String("state", "", "確定する状態（failed か canceled、必須）")
		}
		fs.Parse(args[1:])
		if *as == "" || *taskID == "" {
			return errors.New("--as and --task are required")
		}
		parts, err := textParts(fs, false)
		if err != nil {
			return err
		}
		req := protocol.Request{Op: protocol.OpTaskCancel, TaskID: *taskID, Parts: parts}
		if args[0] == "close" {
			req.Op, req.State = protocol.OpTaskClose, *state
		}
		return request(*socket, *as, req)
	default:
		usage()
		return nil
	}
}

// runMCP は stdio の MCP サーバとして動く。標準出力は JSON-RPC 専用なので、ほかの出力は標準エラーに出す。
func runMCP(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	socket := socketFlag(fs)
	name := fs.String("name", "", "担当者名（必須）")
	taskID := fs.String("task", "", "担当するタスクの ID（必須）")
	fs.Parse(args)
	if *name == "" || *taskID == "" || fs.NArg() > 0 {
		return errors.New("--name and --task are required, and no other arguments are allowed")
	}
	return mcp.Run(os.Stdin, os.Stdout, mcp.Config{Socket: *socket, Name: *name, TaskID: *taskID})
}

// runQuery は tasks と list を処理する。照会だけなので、名前は既定値で構わない。
func runQuery(name, op string, args []string) error {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	socket := socketFlag(fs)
	as := fs.String("as", "agentbus-cli", "接続に使う名前")
	req := protocol.Request{Op: op}
	if op == protocol.OpTasks {
		fs.BoolVar(&req.ActiveOnly, "active", false, "終端以外のタスクだけを表示する")
	}
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	return request(*socket, *as, req)
}

// textParts は位置引数を本文にする。位置引数がなく stdin が true なら、標準入力を読む。
// 本文がない場合は nil を返す。
func textParts(fs *flag.FlagSet, stdin bool) ([]protocol.Part, error) {
	text := strings.Join(fs.Args(), " ")
	if fs.NArg() == 0 {
		if !stdin {
			return nil, nil
		}
		b, err := io.ReadAll(io.LimitReader(os.Stdin, protocol.MaxClientFrame+1))
		if err != nil {
			return nil, err
		}
		if len(b) > protocol.MaxClientFrame {
			return nil, fmt.Errorf("input exceeds %d bytes", protocol.MaxClientFrame)
		}
		text = strings.TrimSuffix(string(b), "\n")
	}
	return []protocol.Part{{Text: text}}, nil
}

// request は送信専用接続で要求を1件送り、応答を1行の JSON で出力する。
func request(socket, as string, req protocol.Request) error {
	c, err := client.Dial(socket, as, false, "")
	if err != nil {
		return err
	}
	defer c.Close()
	resp, err := c.Do(req)
	printJSON(resp)
	return err
}

func runWatch(args []string) error {
	fs := flag.NewFlagSet("watch", flag.ExitOnError)
	socket := socketFlag(fs)
	as := fs.String("as", "", "受信者名（必須）")
	desc := fs.String("description", "", "一行の自己紹介")
	fs.Parse(args)
	if *as == "" {
		return errors.New("--as is required")
	}

	c, err := client.Dial(*socket, *as, true, *desc)
	if err != nil {
		return err
	}
	defer c.Close()
	for {
		// 1件ずつ取り出す。出力に失敗したとき、まだ出力していないメッセージを失わないようにするため。
		resp, err := c.Do(protocol.Request{Op: protocol.OpRecv, Max: 1, WaitMs: watchWaitMs})
		if err != nil {
			return err
		}
		// 出力できなかったら止める。続けると、取り出したメッセージを捨て続けることになる。
		for _, m := range resp.Messages {
			if _, err := os.Stdout.Write(append(m, '\n')); err != nil {
				return err
			}
		}
	}
}

func printJSON(v any) {
	if b, err := protocol.Marshal(v); err == nil {
		os.Stdout.Write(append(b, '\n'))
	}
}
