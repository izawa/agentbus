// Package mcp は、Codex などのエージェントがブローカーと通信するための stdio の MCP サーバ。
//
// 標準入出力で JSON-RPC 2.0 を1行1メッセージでやり取りする。標準出力には JSON-RPC 以外を書かない。
// 設計書 docs/design.md の10.1節を参照。
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"sync"
	"time"

	"github.com/izawa/agentbus/internal/version"
)

// busyWait は、実行中のツール呼び出しが終わるのを待つ時間。過ぎたら busy を返す。
// 短いツール同士が重なっただけなら busy にしないため、少しだけ待つ。
const busyWait = 2 * time.Second

// maxLine は標準入力から読む1行の上限。ブローカーのクライアント側フレーム上限より大きくとる。
const maxLine = 4 << 20

type rpcRequest struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// toolResult は tools/call の結果。本文は JSON の文字列1つにする。
type toolResult struct {
	Content []textContent `json:"content"`
	IsError bool          `json:"isError"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// server は JSON-RPC の読み書きと、ツール呼び出しの実行枠を管理する。
// ブローカーへの接続は要求を同時に1件しか扱えないため、ツールは同時に1件だけ実行する。
type server struct {
	agent *agent

	outMu sync.Mutex
	out   io.Writer

	slot chan struct{} // 容量1。ツールの実行枠

	mu       sync.Mutex
	inflight map[string]context.CancelFunc // 要求 ID（生の JSON）ごとの取り消し
	wg       sync.WaitGroup
}

// Run は MCP サーバを動かす。ブローカーへ接続してから in を読み、in が閉じたら戻る。
func Run(in io.Reader, out io.Writer, cfg Config) error {
	a, err := connect(cfg)
	if err != nil {
		return err
	}
	s := &server{agent: a, out: out, slot: make(chan struct{}, 1), inflight: map[string]context.CancelFunc{}}
	err = s.readLoop(in)
	// 実行中のツールを取り消し、ブローカーへの接続を先に閉じる。ブローカーの応答待ちで止まっている
	// ツールも、これで戻る。
	s.cancelAll()
	a.close()
	s.wg.Wait()
	return err
}

func (s *server) readLoop(in io.Reader) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64<<10), maxLine)
	for sc.Scan() {
		var req rpcRequest
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			s.write(rpcResponse{ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error"}})
			continue
		}
		s.handle(req)
	}
	return sc.Err()
}

// supportedVersions は応じられる MCP の版。先頭を、相手の版に応じられないときの既定にする。
// どれもバッチ要求を持たない版なので、1行に1つの要求だけを扱えば足りる。
var supportedVersions = []string{"2025-06-18"}

func negotiate(requested string) string {
	for _, v := range supportedVersions {
		if v == requested {
			return v
		}
	}
	return supportedVersions[0]
}

// isRequestMethod は応答を返す要求のメソッドかを返す。これらを ID なしで受けた場合は実行しない。
func isRequestMethod(m string) bool {
	return m == "initialize" || m == "tools/list" || m == "tools/call" || m == "ping"
}

func (s *server) handle(req rpcRequest) {
	if isRequestMethod(req.Method) && (len(req.ID) == 0 || string(req.ID) == "null") {
		log.Printf("agentbus mcp: ignored %s without id", req.Method)
		return
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		s.reply(req.ID, map[string]any{
			"protocolVersion": negotiate(p.ProtocolVersion),
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "agentbus", "version": version.Current},
			"instructions":    instructions,
		})
	case "tools/list":
		s.reply(req.ID, map[string]any{"tools": toolDefs})
	case "tools/call":
		s.startCall(req)
	case "ping":
		s.reply(req.ID, map[string]any{})
	case "notifications/cancelled":
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		json.Unmarshal(req.Params, &p)
		s.mu.Lock()
		if cancel := s.inflight[idKey(p.RequestID)]; cancel != nil {
			cancel()
		}
		s.mu.Unlock()
	default:
		// 通知（ID なし）には応答しない。notifications/initialized もここに来る。
		if len(req.ID) > 0 {
			s.write(rpcResponse{ID: req.ID, Error: &rpcError{Code: -32601, Message: "method not found"}})
		}
	}
}

// idKey は要求 ID を照合用の文字列にする。"a" と "\u0061" のように、表記が違うだけの ID を同じものとして扱う。
// 数値の 1 と文字列の "1" は区別する。
func idKey(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(b)
}

// startCall はツール呼び出しを別の goroutine で実行する。実行中も取り消し通知と ping を読めるようにするため。
// 取り消し通知が実行の開始より先に届いても照合できるよう、取り消しの登録は読み取りループで行う。
func (s *server) startCall(req rpcRequest) {
	ctx, cancel := context.WithCancel(context.Background())
	key := idKey(req.ID)
	s.mu.Lock()
	s.inflight[key] = cancel
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		res, held := s.call(ctx, req.Params)
		// 取り消されたかどうかの判定と応答の書き込みを、取り消し通知の処理と同じロックの下で行う。
		// 応答を書いた後に取り消しが成立したり、取り消したのに応答したりすることがないようにするため。
		s.mu.Lock()
		delete(s.inflight, key)
		if ctx.Err() != nil {
			// 取り消された要求には応答しない（MCP の取り消しの規則）。応答しない以上、この呼び出しが
			// 取り出したメッセージは Codex に届かないので、ローカルキューに戻して次の inbox で返す。
			if held {
				s.agent.settle(true)
			}
		} else {
			if held {
				s.agent.settle(false)
			}
			s.reply(req.ID, res)
		}
		s.mu.Unlock()
		if held {
			<-s.slot
		}
	}()
}

// call は実行枠を取ってからツールを実行する。held は枠を取ったかで、枠は呼び出し側が解放する。
// 取り消し通知の時点で解放すると、ブローカーへの未完了の要求に次のツールの要求が重なるため。
func (s *server) call(ctx context.Context, params json.RawMessage) (res toolResult, held bool) {
	t := time.NewTimer(busyWait)
	defer t.Stop()
	select {
	case s.slot <- struct{}{}:
	case <-t.C:
		return errorResult("busy: another agentbus tool call is still running; retry after it returns"), false
	case <-ctx.Done():
		return toolResult{}, false
	}
	// 枠を待つ間に取り消されていれば、実行しない（complete などの状態の変更を送らない）。
	if ctx.Err() != nil {
		return toolResult{}, true
	}

	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return errorResult("bad params: " + err.Error()), true
	}
	v, err := s.agent.callTool(ctx, p.Name, p.Arguments)
	if err != nil {
		return errorResult(err.Error()), true
	}
	b, err := json.Marshal(v)
	if err != nil {
		return errorResult(err.Error()), true
	}
	return toolResult{Content: []textContent{{Type: "text", Text: string(b)}}}, true
}

func errorResult(msg string) toolResult {
	return toolResult{Content: []textContent{{Type: "text", Text: msg}}, IsError: true}
}

func (s *server) cancelAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, cancel := range s.inflight {
		cancel()
	}
}

func (s *server) reply(id json.RawMessage, result any) {
	s.write(rpcResponse{ID: id, Result: result})
}

func (s *server) write(r rpcResponse) {
	r.JSONRPC = "2.0"
	b, err := json.Marshal(r)
	if err != nil {
		log.Printf("agentbus mcp: marshal response: %v", err)
		return
	}
	s.outMu.Lock()
	defer s.outMu.Unlock()
	if _, err := s.out.Write(append(b, '\n')); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		log.Printf("agentbus mcp: write response: %v", err)
	}
}
