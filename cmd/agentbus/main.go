// agentbus はホストローカルのエージェント間通信を中継する。設計書は docs/design.md。
//
//	agentbus daemon [--socket PATH] [--log-dir DIR]
//	agentbus send   --as NAME --to NAME[,NAME...] [TEXT...]   （TEXT がなければ標準入力を読む）
//	agentbus watch  --as NAME [--description TEXT]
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

	"usock_logger/internal/broker"
	"usock_logger/internal/client"
	"usock_logger/internal/protocol"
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
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "agentbus:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: agentbus daemon|send|watch [flags]")
	os.Exit(2)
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
	to := fs.String("to", "", "宛先名。複数はカンマ区切り（必須）")
	fs.Parse(args)
	if *as == "" || *to == "" {
		return errors.New("--as and --to are required")
	}

	text := strings.Join(fs.Args(), " ")
	if fs.NArg() == 0 {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, protocol.MaxClientFrame+1))
		if err != nil {
			return err
		}
		if len(b) > protocol.MaxClientFrame {
			return fmt.Errorf("input exceeds %d bytes", protocol.MaxClientFrame)
		}
		text = strings.TrimSuffix(string(b), "\n")
	}

	c, err := client.Dial(*socket, *as, false, "")
	if err != nil {
		return err
	}
	defer c.Close()
	resp, err := c.Do(protocol.Request{
		Op:    protocol.OpSend,
		To:    strings.Split(*to, ","),
		Parts: []protocol.Part{{Text: text}},
	})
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
