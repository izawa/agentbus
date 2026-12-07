// 段階0の検証用プログラム。設計書 docs/design.md の12章を参照。
//
//	stage0 server --socket PATH         エコーサーバを起動する
//	stage0 mcp --socket PATH --name N   stdio の MCP サーバとして動く
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"sync"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: stage0 server|mcp [flags]")
		os.Exit(2)
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	socket := fs.String("socket", "", "Unix domain socket のパス")
	name := fs.String("name", "codex-1", "名乗る名前")
	logPath := fs.String("log", "", "ログファイル（省略時は標準エラー）")
	fs.Parse(os.Args[2:])
	if *socket == "" {
		log.Fatal("--socket が必要です")
	}
	if *logPath != "" {
		f, err := os.OpenFile(*logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			log.Fatal(err)
		}
		log.SetOutput(f)
	}
	log.SetFlags(log.Ldate | log.Lmicroseconds)

	switch os.Args[1] {
	case "server":
		runServer(*socket)
	case "mcp":
		runMCP(*socket, *name)
	default:
		log.Fatalf("不明なサブコマンド: %s", os.Args[1])
	}
}

// ---- エコーサーバ ----

// request はエコーサーバへの要求。
// op=echo は text をそのまま返す。op=wait は sec 秒待つが、deadline 秒で打ち切る。
type request struct {
	Op       string `json:"op"`
	From     string `json:"from"`
	Text     string `json:"text,omitempty"`
	Sec      int    `json:"sec,omitempty"`
	Deadline int    `json:"deadline,omitempty"`
}

type response struct {
	OK       bool   `json:"ok"`
	Text     string `json:"text,omitempty"`
	TimedOut bool   `json:"timedOut,omitempty"`
	Waited   string `json:"waited,omitempty"`
	PeerUID  int    `json:"peerUid"`
}

func runServer(path string) {
	os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		log.Fatal(err)
	}
	os.Chmod(path, 0o600)
	log.Printf("listen %s", path)
	for {
		c, err := ln.Accept()
		if err != nil {
			log.Fatal(err)
		}
		go serve(c.(*net.UnixConn))
	}
}

func serve(c *net.UnixConn) {
	defer c.Close()
	uid := peerUID(c)
	log.Printf("accept uid=%d", uid)
	sc := bufio.NewScanner(c)
	enc := json.NewEncoder(c)
	for sc.Scan() {
		var req request
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			log.Printf("bad request: %v", err)
			return
		}
		log.Printf("recv from=%s op=%s text=%q sec=%d deadline=%d", req.From, req.Op, req.Text, req.Sec, req.Deadline)
		res := response{OK: true, PeerUID: uid}
		switch req.Op {
		case "echo":
			res.Text = req.Text
		case "wait":
			start := time.Now()
			d := req.Sec
			if req.Deadline > 0 && req.Deadline < d {
				d = req.Deadline
				res.TimedOut = true
			}
			time.Sleep(time.Duration(d) * time.Second)
			res.Waited = time.Since(start).Round(time.Millisecond).String()
		}
		log.Printf("send to=%s %+v", req.From, res)
		enc.Encode(res)
	}
}

// ---- MCP サーバ（stdio、JSON-RPC 2.0、1行1メッセージ） ----

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   any             `json:"error,omitempty"`
}

var tools = []map[string]any{
	{
		"name":        "ping",
		"description": "ブローカーに text を送り、返ってきた内容を返す。",
		"inputSchema": map[string]any{
			"type":       "object",
			"properties": map[string]any{"text": map[string]any{"type": "string"}},
			"required":   []string{"text"},
		},
	},
	{
		"name":        "wait",
		"description": "ブローカー側で sec 秒待つ。deadline 秒を超える場合はブローカーが期限切れを返す。",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"sec":      map[string]any{"type": "integer"},
				"deadline": map[string]any{"type": "integer"},
			},
			"required": []string{"sec"},
		},
	},
}

func runMCP(socket, name string) {
	log.Printf("mcp start name=%s pid=%d", name, os.Getpid())
	var mu sync.Mutex
	out := json.NewEncoder(os.Stdout)
	write := func(m rpcMsg) {
		mu.Lock()
		defer mu.Unlock()
		m.JSONRPC = "2.0"
		out.Encode(m)
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var m rpcMsg
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			log.Printf("bad rpc: %v", err)
			continue
		}
		log.Printf("rpc method=%s", m.Method)
		switch m.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			json.Unmarshal(m.Params, &p)
			write(rpcMsg{ID: m.ID, Result: map[string]any{
				"protocolVersion": p.ProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "stage0", "version": "0.0.0"},
			}})
		case "tools/list":
			write(rpcMsg{ID: m.ID, Result: map[string]any{"tools": tools}})
		case "tools/call":
			go func(m rpcMsg) { write(rpcMsg{ID: m.ID, Result: callTool(socket, name, m.Params)}) }(m)
		case "ping":
			write(rpcMsg{ID: m.ID, Result: map[string]any{}})
		default:
			if len(m.ID) > 0 {
				write(rpcMsg{ID: m.ID, Error: map[string]any{"code": -32601, "message": "method not found"}})
			}
		}
	}
	log.Printf("mcp stdin closed")
}

func callTool(socket, name string, raw json.RawMessage) map[string]any {
	var p struct {
		Name      string  `json:"name"`
		Arguments request `json:"arguments"`
	}
	json.Unmarshal(raw, &p)
	req := p.Arguments
	req.Op, req.From = p.Name, name
	if req.Op == "ping" {
		req.Op = "echo"
	}
	start := time.Now()
	text, isErr := roundTrip(socket, req)
	log.Printf("tool %s done in %s err=%v: %s", p.Name, time.Since(start).Round(time.Millisecond), isErr, text)
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
		"isError": isErr,
	}
}

func roundTrip(socket string, req request) (string, bool) {
	c, err := net.Dial("unix", socket)
	if err != nil {
		return "connect failed: " + err.Error(), true
	}
	defer c.Close()
	if err := json.NewEncoder(c).Encode(req); err != nil {
		return "write failed: " + err.Error(), true
	}
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		return "read failed: " + err.Error(), true
	}
	return string(line), false
}

// peerUID は段階0では使わない。UID の確認は段階1で実装する。
func peerUID(*net.UnixConn) int { return -1 }
