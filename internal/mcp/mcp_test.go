package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/izawa/agentbus/internal/broker"
	"github.com/izawa/agentbus/internal/client"
	"github.com/izawa/agentbus/internal/protocol"
	"github.com/izawa/agentbus/internal/version"
)

type env struct {
	socket string
	logDir string
	b      *broker.Broker
	opus   *client.Client // 依頼者の送信専用接続
}

// start はブローカーを起動し、opus を依頼者、codex-1 を担当者とするタスク T1 を登録する。
func start(t *testing.T) env {
	t.Helper()
	dir, err := os.MkdirTemp("", "abm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	e := env{socket: filepath.Join(dir, "bus.sock"), logDir: filepath.Join(dir, "logs")}
	b, err := broker.New(broker.Config{LogDir: e.logDir, UID: -1})
	if err != nil {
		t.Fatal(err)
	}
	ln, cleanup, err := broker.Listen(e.socket)
	if err != nil {
		t.Fatal(err)
	}
	go b.Serve(ln)
	t.Cleanup(func() { b.Close(); cleanup() })
	e.b = b
	e.opus = dialC(t, e, "opus", false)
	mustDo(t, e.opus, protocol.Request{Op: protocol.OpTaskStart, TaskID: "T1", ContextID: "C1", Assignee: "codex-1",
		Parts: []protocol.Part{{Text: "work"}}})
	return e
}

func dialC(t *testing.T, e env, name string, receive bool) *client.Client {
	t.Helper()
	c, err := client.Dial(e.socket, name, receive, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func mustDo(t *testing.T, c *client.Client, req protocol.Request) protocol.Response {
	t.Helper()
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s: %v", req.Op, err)
	}
	return resp
}

func taskState(t *testing.T, e env) protocol.TaskInfo {
	t.Helper()
	return mustDo(t, e.opus, protocol.Request{Op: protocol.OpTasks}).Tasks[0]
}

// mcpProc は Run を動かす MCP サーバ1つ。
type mcpProc struct {
	t    *testing.T
	in   *io.PipeWriter
	out  *bufio.Scanner
	done chan error
}

func runMCP(t *testing.T, e env, name, task string) *mcpProc {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &mcpProc{t: t, in: inW, out: bufio.NewScanner(outR), done: make(chan error, 1)}
	go func() {
		err := Run(inR, outW, Config{Socket: e.socket, Name: name, TaskID: task})
		outW.Close()
		inR.Close()
		p.done <- err
	}()
	t.Cleanup(func() { inW.Close() })
	// 読み取りループは接続（と working の送信）の後に始まるので、ping の応答で接続の完了を待つ。
	p.send(map[string]any{"jsonrpc": "2.0", "id": 0, "method": "ping"})
	p.read(0)
	return p
}

func (p *mcpProc) send(v any) {
	p.t.Helper()
	b, _ := json.Marshal(v)
	if _, err := p.in.Write(append(b, '\n')); err != nil {
		p.t.Fatal(err)
	}
}

func (p *mcpProc) callAsync(id int, name string, args map[string]any) {
	p.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
}

type rpcResp struct {
	ID     json.RawMessage `json:"id"`
	Result struct {
		Content []textContent `json:"content"`
		IsError bool          `json:"isError"`
	} `json:"result"`
}

// read は次の応答を読み、ID が want であることを確かめる。
func (p *mcpProc) read(want int) rpcResp {
	p.t.Helper()
	if !p.out.Scan() {
		p.t.Fatalf("no response for id %d: %v", want, p.out.Err())
	}
	var r rpcResp
	if err := json.Unmarshal(p.out.Bytes(), &r); err != nil {
		p.t.Fatal(err)
	}
	if string(r.ID) != fmt.Sprint(want) {
		p.t.Fatalf("got response for id %s, want %d: %s", r.ID, want, p.out.Text())
	}
	return r
}

// call はツールを呼び、結果の JSON を out に展開する。エラーなら本文を返す。
func (p *mcpProc) call(id int, name string, args map[string]any, out any) (errText string) {
	p.t.Helper()
	p.callAsync(id, name, args)
	return p.decode(p.read(id), out)
}

func (p *mcpProc) decode(r rpcResp, out any) string {
	p.t.Helper()
	text := r.Result.Content[0].Text
	if r.Result.IsError {
		return text
	}
	if out != nil {
		if err := json.Unmarshal([]byte(text), out); err != nil {
			p.t.Fatalf("decode %q: %v", text, err)
		}
	}
	return ""
}

type askOut struct {
	Status   string           `json:"status"`
	Question string           `json:"questionId"`
	Message  protocol.Message `json:"message"`
	Unread   *int             `json:"unread"`
}

type inboxOut struct {
	Messages []protocol.Message `json:"messages"`
	Unread   *int               `json:"unread"`
}

// waitQuestion は依頼者の受信用接続で質問を受け取り、その messageId を返す。
func waitQuestion(t *testing.T, w *client.Client) string {
	t.Helper()
	resp := mustDo(t, w, protocol.Request{Op: protocol.OpRecv, Max: 1, WaitMs: 5000})
	if len(resp.Messages) != 1 {
		t.Fatal("question not received")
	}
	var m protocol.Message
	json.Unmarshal(resp.Messages[0], &m)
	if m.State != protocol.StateInputRequired {
		t.Fatalf("not a question: %+v", m)
	}
	return m.MessageID
}

// waitDisconnected は、ブローカーが name の受信用接続の切断を処理し終えるまで待つ。
func waitDisconnected(t *testing.T, e env, name string) {
	t.Helper()
	for i := 0; i < 500; i++ {
		connected := false
		for _, p := range mustDo(t, e.opus, protocol.Request{Op: protocol.OpList}).Participants {
			connected = connected || (p.Name == name && p.Connected)
		}
		if !connected {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s is still connected", name)
}

func TestStartSendsWorkingAndListsTools(t *testing.T) {
	e := start(t)
	p := runMCP(t, e, "codex-1", "T1")
	p.send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18"}})
	p.read(1)
	if want := `"serverInfo":{"name":"agentbus","version":"` + version.Current + `"}`; !strings.Contains(p.out.Text(), want) {
		t.Fatalf("initialize does not report %s: %s", want, p.out.Text())
	}
	p.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	p.send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	p.read(2)
	if !strings.Contains(p.out.Text(), `"cancel_ack"`) {
		t.Fatalf("unexpected tools/list: %s", p.out.Text())
	}
	if ti := taskState(t, e); ti.State != protocol.StateWorking {
		t.Fatalf("unexpected state: %+v", ti)
	}
}

func TestAskAnswerKeepsOtherMessagesForInbox(t *testing.T) {
	e := start(t)
	opusW := dialC(t, e, "opus", true)
	p := runMCP(t, e, "codex-1", "T1")
	mustDo(t, opusW, protocol.Request{Op: protocol.OpRecv, Max: 1}) // working を読み捨てる

	p.callAsync(1, "ask", map[string]any{"question": "mock or db?", "timeout_sec": 60})
	qid := waitQuestion(t, opusW)
	mustDo(t, e.opus, protocol.Request{Op: protocol.OpSend, TaskID: "T1", Parts: []protocol.Part{{Text: "steer"}}})
	time.Sleep(3 * pollWait) // 方針修正が先にローカルキューへ入るようにする
	mustDo(t, e.opus, protocol.Request{Op: protocol.OpSend, TaskID: "T1", ReplyTo: qid, Parts: []protocol.Part{{Text: "mock"}}})

	var a askOut
	if msg := p.decode(p.read(1), &a); msg != "" {
		t.Fatal(msg)
	}
	if a.Status != "answered" || a.Question != qid || a.Message.Parts[0].Text != "mock" || a.Unread == nil || *a.Unread != 1 {
		t.Fatalf("unexpected ask result: %+v", a)
	}
	var in inboxOut
	p.call(2, "inbox", nil, &in)
	if len(in.Messages) != 1 || in.Messages[0].Parts[0].Text != "steer" || *in.Unread != 0 {
		t.Fatalf("unexpected inbox: %+v", in)
	}
	p.call(3, "inbox", nil, &in)
	if len(in.Messages) != 0 {
		t.Fatalf("steer returned twice: %+v", in)
	}
}

func TestAskTimeoutThenLateAnswerInInbox(t *testing.T) {
	e := start(t)
	p := runMCP(t, e, "codex-1", "T1")
	var a askOut
	if msg := p.call(1, "ask", map[string]any{"question": "q", "timeout_sec": 1}, &a); msg != "" {
		t.Fatal(msg)
	}
	if a.Status != "timeout" || a.Message.From != protocol.BrokerName {
		t.Fatalf("unexpected: %+v", a)
	}
	mustDo(t, e.opus, protocol.Request{Op: protocol.OpSend, TaskID: "T1", ReplyTo: a.Question, Parts: []protocol.Part{{Text: "late"}}})
	var in inboxOut
	p.call(2, "inbox", nil, &in)
	if len(in.Messages) != 1 || in.Messages[0].ReplyTo != a.Question {
		t.Fatalf("unexpected inbox: %+v", in)
	}
}

func TestCancelRequestEndsAsk(t *testing.T) {
	e := start(t)
	opusW := dialC(t, e, "opus", true)
	p := runMCP(t, e, "codex-1", "T1")
	mustDo(t, opusW, protocol.Request{Op: protocol.OpRecv, Max: 1}) // working を読み捨てる
	p.callAsync(1, "ask", map[string]any{"question": "q"})
	waitQuestion(t, opusW)
	mustDo(t, e.opus, protocol.Request{Op: protocol.OpTaskCancel, TaskID: "T1"})
	var a askOut
	p.decode(p.read(1), &a)
	if a.Status != "canceled" || a.Message.Control != protocol.ControlCancel {
		t.Fatalf("unexpected: %+v", a)
	}
	if msg := p.call(2, "cancel_ack", nil, nil); msg != "" {
		t.Fatal(msg)
	}
	if ti := taskState(t, e); ti.State != protocol.StateCanceled {
		t.Fatalf("unexpected state: %+v", ti)
	}
}

func TestMCPCancelSuppressesResponseAndKeepsConnection(t *testing.T) {
	e := start(t)
	opusW := dialC(t, e, "opus", true)
	p := runMCP(t, e, "codex-1", "T1")
	mustDo(t, opusW, protocol.Request{Op: protocol.OpRecv, Max: 1}) // working を読み捨てる
	p.callAsync(5, "ask", map[string]any{"question": "q"})
	qid := waitQuestion(t, opusW)
	p.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": 5}})

	// 次のツールは、取り消した ask の後に実行される。応答は id 6 が最初に来る（id 5 には応答しない）。
	msg := p.call(6, "report", map[string]any{"text": "progress"}, nil)
	if !strings.Contains(msg, "call inbox") {
		t.Fatalf("expected a hint about the unanswered question, got %q", msg)
	}
	mustDo(t, e.opus, protocol.Request{Op: protocol.OpSend, TaskID: "T1", ReplyTo: qid, Parts: []protocol.Part{{Text: "a"}}})
	var in inboxOut
	p.call(7, "inbox", nil, &in)
	if len(in.Messages) != 1 || in.Messages[0].ReplyTo != qid {
		t.Fatalf("unexpected inbox: %+v", in)
	}
	if msg := p.call(8, "report", map[string]any{"text": "progress"}, nil); msg != "" {
		t.Fatalf("connection should still work: %s", msg)
	}
}

func TestOverlappingCallIsBusy(t *testing.T) {
	e := start(t)
	opusW := dialC(t, e, "opus", true)
	p := runMCP(t, e, "codex-1", "T1")
	mustDo(t, opusW, protocol.Request{Op: protocol.OpRecv, Max: 1}) // working を読み捨てる
	p.callAsync(1, "ask", map[string]any{"question": "q"})
	waitQuestion(t, opusW) // ask が実行枠を取ったことを確かめてから重ねる
	begin := time.Now()
	msg := p.call(2, "inbox", nil, nil)
	if !strings.HasPrefix(msg, "busy") || time.Since(begin) < busyWait {
		t.Fatalf("expected busy after %v, got %q", busyWait, msg)
	}
}

func TestCompleteWithFiles(t *testing.T) {
	e := start(t)
	opusW := dialC(t, e, "opus", true)
	p := runMCP(t, e, "codex-1", "T1")
	if msg := p.call(1, "complete", map[string]any{"summary": "done", "files": []string{"relative.txt"}}, nil); !strings.Contains(msg, "absolute") {
		t.Fatalf("expected absolute path error, got %q", msg)
	}
	if msg := p.call(2, "complete", map[string]any{"summary": "done", "files": []string{"/tmp/a b#1.diff"}}, nil); msg != "" {
		t.Fatal(msg)
	}
	mustDo(t, opusW, protocol.Request{Op: protocol.OpRecv, Max: 1}) // working
	resp := mustDo(t, opusW, protocol.Request{Op: protocol.OpRecv, Max: 1})
	var m protocol.Message
	json.Unmarshal(resp.Messages[0], &m)
	if m.State != protocol.StateCompleted || m.Artifacts[0].Name != "a b#1.diff" || m.Artifacts[0].Parts[0].URL != "file:///tmp/a%20b%231.diff" {
		t.Fatalf("unexpected: %+v", m)
	}
}

func TestStartFailures(t *testing.T) {
	e := start(t)
	mustDo(t, e.opus, protocol.Request{Op: protocol.OpTaskClose, TaskID: "T1", State: protocol.StateFailed})
	mustDo(t, e.opus, protocol.Request{Op: protocol.OpTaskStart, TaskID: "T2", ContextID: "C1", Assignee: "codex-2",
		Parts: []protocol.Part{{Text: "x"}}})
	cases := map[string]Config{
		"task T1 is already failed": {Socket: e.socket, Name: "codex-1", TaskID: "T1"},
		"unknown task":              {Socket: e.socket, Name: "codex-1", TaskID: "NOPE"},
		"is assigned to":            {Socket: e.socket, Name: "codex-1", TaskID: "T2"},
		"connect to broker":         {Socket: filepath.Join(filepath.Dir(e.socket), "none.sock"), Name: "codex-1", TaskID: "T1"},
	}
	for want, cfg := range cases {
		waitDisconnected(t, e, "codex-1")
		err := Run(strings.NewReader(""), io.Discard, cfg)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestRestartWhileInputRequired(t *testing.T) {
	e := start(t)
	p := runMCP(t, e, "codex-1", "T1")
	p.callAsync(1, "ask", map[string]any{"question": "q"})
	for taskState(t, e).State != protocol.StateInputRequired {
		time.Sleep(10 * time.Millisecond)
	}
	p.in.Close()
	if err := <-p.done; err != nil {
		t.Fatal(err)
	}
	waitDisconnected(t, e, "codex-1")
	p2 := runMCP(t, e, "codex-1", "T1")
	var in inboxOut
	if msg := p2.call(1, "inbox", nil, &in); msg != "" {
		t.Fatal(msg)
	}
	if ti := taskState(t, e); ti.State != protocol.StateInputRequired {
		t.Fatalf("restart must not change state: %+v", ti)
	}
	var bye bool
	files, _ := filepath.Glob(filepath.Join(e.logDir, "*.jsonl"))
	b, _ := os.ReadFile(files[0])
	bye = strings.Contains(string(b), `"event":"bye","name":"codex-1"`)
	if !bye {
		t.Fatal("bye of the first MCP server not logged")
	}
}

func TestSettleRestoresTakenInOrder(t *testing.T) {
	raw := func(s string) json.RawMessage { return json.RawMessage(`"` + s + `"`) }
	a := &agent{queue: []json.RawMessage{raw("m3")}, taken: []json.RawMessage{raw("m1"), raw("m2")}}
	a.settle(true)
	if len(a.queue) != 3 || string(a.queue[0]) != `"m1"` || string(a.queue[2]) != `"m3"` || a.taken != nil {
		t.Fatalf("unexpected: %s / %v", a.queue, a.taken)
	}
	a.taken = []json.RawMessage{raw("x")}
	a.settle(false)
	if len(a.queue) != 3 || a.taken != nil {
		t.Fatalf("answered messages must not return: %s", a.queue)
	}
}

func TestCancelMatchesEscapedIDAndIgnoresCallWithoutID(t *testing.T) {
	e := start(t)
	opusW := dialC(t, e, "opus", true)
	p := runMCP(t, e, "codex-1", "T1")
	mustDo(t, opusW, protocol.Request{Op: protocol.OpRecv, Max: 1}) // working を読み捨てる

	// ID のない tools/call は実行しない。
	p.send(map[string]any{"jsonrpc": "2.0", "method": "tools/call", "params": map[string]any{"name": "fail", "arguments": map[string]any{"reason": "x"}}})

	p.send(map[string]any{"jsonrpc": "2.0", "id": "a", "method": "tools/call", "params": map[string]any{"name": "ask", "arguments": map[string]any{"question": "q"}}})
	waitQuestion(t, opusW)
	if _, err := p.in.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"\u0061"}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	// 取り消しが効いていれば、ask の実行枠が空き、次の呼び出しは busy にならない。
	var in inboxOut
	if msg := p.call(2, "inbox", nil, &in); msg != "" {
		t.Fatalf("ask was not canceled: %s", msg)
	}
	if ti := taskState(t, e); ti.State != protocol.StateInputRequired {
		t.Fatalf("call without id must not run: %+v", ti)
	}
}

func TestInboxReturnsLocalQueueAfterBrokerStops(t *testing.T) {
	e := start(t)
	opusW := dialC(t, e, "opus", true)
	p := runMCP(t, e, "codex-1", "T1")
	mustDo(t, opusW, protocol.Request{Op: protocol.OpRecv, Max: 1}) // working を読み捨てる
	p.callAsync(1, "ask", map[string]any{"question": "q"})
	qid := waitQuestion(t, opusW)
	mustDo(t, e.opus, protocol.Request{Op: protocol.OpSend, TaskID: "T1", Parts: []protocol.Part{{Text: "steer"}}})
	time.Sleep(3 * pollWait)
	mustDo(t, e.opus, protocol.Request{Op: protocol.OpSend, TaskID: "T1", ReplyTo: qid, Parts: []protocol.Part{{Text: "a"}}})
	var a askOut
	p.decode(p.read(1), &a)
	if a.Status != "answered" {
		t.Fatalf("unexpected: %+v", a)
	}
	e.b.Close()
	var in inboxOut
	if msg := p.call(2, "inbox", nil, &in); msg != "" {
		t.Fatal(msg)
	}
	if len(in.Messages) != 1 || in.Messages[0].Parts[0].Text != "steer" || in.Unread != nil {
		t.Fatalf("unexpected inbox: %+v", in)
	}
	if msg := p.call(3, "inbox", nil, nil); msg == "" {
		t.Fatal("inbox with an empty queue and no broker must fail")
	}
}

func TestNegotiate(t *testing.T) {
	for in, want := range map[string]string{"2025-06-18": "2025-06-18", "2025-03-26": "2025-06-18", "": "2025-06-18"} {
		if got := negotiate(in); got != want {
			t.Errorf("%q: got %q", in, got)
		}
	}
}
