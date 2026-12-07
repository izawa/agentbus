package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/izawa/agentbus/internal/client"
	"github.com/izawa/agentbus/internal/protocol"
)

const (
	// pollWait は ask が1回の recv で待つ時間。取り消し通知に応じられるよう、待機を短く刻む。
	pollWait = 250 * time.Millisecond
	// askGrace は、ブローカーの期限切れ通知を待つ余裕。ブローカーが通知を出せない場合
	// （ログの書き込み失敗、task.close）でも、ask を必ず戻すための上限に使う。
	askGrace = 5 * time.Second
	// defaultTimeoutSec は ask の timeout_sec を省いたときの期限。
	defaultTimeoutSec = protocol.MaxTimeoutSec
	// inboxMax と inboxBytes は inbox が1回に返す件数とバイト数の目安。先頭の1件は必ず返す。
	inboxMax   = 20
	inboxBytes = 16 << 10
)

// instructions は initialize の応答で Codex に渡す使い方の説明。
const instructions = "agentbus connects you to the agent that delegated this task. " +
	"Call inbox at each milestone of your work to receive policy changes and cancel requests. " +
	"Use ask when you need a decision, report for progress, and finish with complete, fail, or cancel_ack."

// Config は MCP サーバの設定。設計書の10.1節のとおり、起動引数で受け取る。
type Config struct {
	Socket string
	Name   string
	TaskID string
}

// agent はブローカーとの受信用接続1本と、取り出し済みの未読（ローカルキュー）を持つ。
// server の実行枠の中からだけ呼ぶため、排他制御は持たない。
type agent struct {
	cfg   Config
	c     *client.Client
	queue []json.RawMessage
	taken []json.RawMessage // 実行中のツールがローカルキューから取り出したメッセージ。settle で片付ける
}

// connect はブローカーに受信用接続を張り、担当タスクを確かめる。
// タスクが submitted のときだけ、着手の表明として working を送る。MCP サーバを起動し直した場合
// （質問の待機中に Codex が落ちたなど）に、input-required から working への遷移が拒否されないようにするため。
func connect(cfg Config) (*agent, error) {
	for _, v := range []string{cfg.Name, cfg.TaskID} {
		if err := protocol.ValidateName(v); err != nil {
			return nil, err
		}
	}
	c, err := client.Dial(cfg.Socket, cfg.Name, true, "assignee of task "+cfg.TaskID)
	if err != nil {
		return nil, fmt.Errorf("connect to broker: %w", err)
	}
	a := &agent{cfg: cfg, c: c}
	if err := a.start(); err != nil {
		c.Close()
		return nil, err
	}
	return a, nil
}

func (a *agent) start() error {
	resp, err := a.c.Do(protocol.Request{Op: protocol.OpTasks, TaskID: a.cfg.TaskID})
	if err != nil {
		return err
	}
	for _, t := range resp.Tasks {
		if t.TaskID != a.cfg.TaskID {
			continue
		}
		switch {
		case t.Assignee != a.cfg.Name:
			return fmt.Errorf("task %s is assigned to %s, not %s", t.TaskID, t.Assignee, a.cfg.Name)
		case protocol.IsTerminal(t.State):
			return fmt.Errorf("task %s is already %s", t.TaskID, t.State)
		case t.State == protocol.StateSubmitted:
			_, err := a.send(protocol.StateWorking, nil, 0, nil)
			return err
		}
		return nil
	}
	return fmt.Errorf("unknown task %s", a.cfg.TaskID)
}

func (a *agent) close() { a.c.Close() }

// settle はツール1件の実行を締めくくる。canceled なら、応答しないツールが取り出したメッセージを
// ローカルキューの先頭に元の順で戻す。応答するなら、取り出したメッセージは Codex に渡ったものとして捨てる。
func (a *agent) settle(canceled bool) {
	if canceled {
		a.queue = append(a.taken, a.queue...)
	}
	a.taken = nil
}

// ---- ツール ----

var toolDefs = []map[string]any{
	tool("ask", "Ask the delegating agent a question and wait for the answer. "+
		"Returns status answered, timeout, canceled (a cancel request arrived; stop and call cancel_ack), or unknown. "+
		"Messages other than the answer are kept for inbox.",
		props{"question": str("The question."), "timeout_sec": integer("Seconds to wait, 1-300. Default 300.")}, "question"),
	tool("report", "Send a progress report. Does not wait.", props{"text": str("The report.")}, "text"),
	tool("inbox", "Receive messages addressed to you: policy changes, cancel requests, late answers.", props{}),
	tool("complete", "Finish the task successfully.",
		props{"summary": str("What you did."), "files": strArray("Absolute paths of result files, if any.")}, "summary"),
	tool("fail", "Give up the task.", props{"reason": str("Why you gave up.")}, "reason"),
	tool("cancel_ack", "Confirm that you stopped working after a cancel request.", props{}),
}

type props map[string]any

func tool(name, desc string, p props, required ...string) map[string]any {
	schema := map[string]any{"type": "object", "properties": p}
	if len(required) > 0 {
		schema["required"] = required
	}
	return map[string]any{"name": name, "description": desc, "inputSchema": schema}
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}
func strArray(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}

// args はツールの引数。ツールごとに使う項目が異なる。
type args struct {
	Question   string   `json:"question"`
	TimeoutSec *float64 `json:"timeout_sec"`
	Text       string   `json:"text"`
	Summary    string   `json:"summary"`
	Files      []string `json:"files"`
	Reason     string   `json:"reason"`
}

func (a *agent) callTool(ctx context.Context, name string, raw json.RawMessage) (any, error) {
	var p args
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, fmt.Errorf("bad arguments: %w", err)
		}
	}
	switch name {
	case "ask":
		return a.ask(ctx, p)
	case "report":
		if strings.TrimSpace(p.Text) == "" {
			return nil, errors.New("text is required")
		}
		return a.sendTool(protocol.StateWorking, textParts(p.Text), 0, nil)
	case "inbox":
		return a.inbox()
	case "complete":
		if strings.TrimSpace(p.Summary) == "" {
			return nil, errors.New("summary is required")
		}
		arts, err := artifacts(p.Files)
		if err != nil {
			return nil, err
		}
		return a.sendTool(protocol.StateCompleted, textParts(p.Summary), 0, arts)
	case "fail":
		if strings.TrimSpace(p.Reason) == "" {
			return nil, errors.New("reason is required")
		}
		return a.sendTool(protocol.StateFailed, textParts(p.Reason), 0, nil)
	case "cancel_ack":
		return a.sendTool(protocol.StateCanceled, nil, 0, nil)
	default:
		return nil, fmt.Errorf("unknown tool %q", name)
	}
}

// sendResult は待たないツールの結果。Unread はブローカーとローカルキューの未読の合計で、数えられなければ null。
type sendResult struct {
	OK        bool   `json:"ok"`
	MessageID string `json:"messageId"`
	Unread    *int   `json:"unread"`
}

func (a *agent) sendTool(state string, parts []protocol.Part, timeoutSec int, arts []protocol.Artifact) (any, error) {
	resp, err := a.send(state, parts, timeoutSec, arts)
	if err != nil {
		return nil, err
	}
	return sendResult{OK: true, MessageID: resp.MessageID, Unread: a.unread()}, nil
}

// send は担当タスクのメッセージを送る。宛先はブローカーが依頼者に決める。
func (a *agent) send(state string, parts []protocol.Part, timeoutSec int, arts []protocol.Artifact) (protocol.Response, error) {
	resp, err := a.c.Do(protocol.Request{
		Op: protocol.OpSend, TaskID: a.cfg.TaskID, State: state,
		Parts: parts, TimeoutSec: timeoutSec, Artifacts: arts,
	})
	if err != nil && strings.Contains(err.Error(), "transition "+protocol.StateInputRequired+" -> ") {
		// 前の ask が回答なしで戻った（取り消し要求、MCP の取り消し、ローカルの上限）あとに起きる。
		return resp, fmt.Errorf("%w (a previous question is still unanswered; call inbox to receive the answer or the timeout notice)", err)
	}
	return resp, err
}

// askResult は ask の結果。
type askResult struct {
	Status   string          `json:"status"` // answered, timeout, canceled, unknown
	Question string          `json:"questionId"`
	Message  json.RawMessage `json:"message,omitempty"`
	Unread   *int            `json:"unread"`
}

// ask は質問を送り、回答、期限切れ通知、取り消し要求のどれかが届くまで待つ。
// それ以外のメッセージはローカルキューに残し、次の inbox で返す。ブローカーの recv は
// 取り出したメッセージを消すため、ここで保持しないと ask の待機中に届いた指示が失われる。
func (a *agent) ask(ctx context.Context, p args) (any, error) {
	if strings.TrimSpace(p.Question) == "" {
		return nil, errors.New("question is required")
	}
	timeout := defaultTimeoutSec
	if p.TimeoutSec != nil {
		timeout = int(*p.TimeoutSec)
		if float64(timeout) != *p.TimeoutSec || timeout < 1 || timeout > protocol.MaxTimeoutSec {
			return nil, fmt.Errorf("timeout_sec must be an integer 1-%d", protocol.MaxTimeoutSec)
		}
	}
	resp, err := a.send(protocol.StateInputRequired, textParts(p.Question), timeout, nil)
	if err != nil {
		return nil, err
	}
	qid := resp.MessageID
	deadline := time.Now().Add(time.Duration(timeout)*time.Second + askGrace)
	for {
		if raw, status := a.takeAskResult(qid); raw != nil {
			return askResult{Status: status, Question: qid, Message: raw, Unread: a.unread()}, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if time.Now().After(deadline) {
			return askResult{Status: "unknown", Question: qid, Unread: a.unread()}, nil
		}
		if err := a.pull(100, pollWait); err != nil {
			return nil, err
		}
	}
}

// takeAskResult は、ローカルキューから qid への回答、期限切れ通知、自分のタスクへの取り消し要求の
// うち最初の1件を取り除いて返す。
func (a *agent) takeAskResult(qid string) (json.RawMessage, string) {
	for i, raw := range a.queue {
		var m protocol.Message
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		var status string
		switch {
		case m.TaskID == a.cfg.TaskID && m.Control == protocol.ControlCancel:
			status = "canceled"
		case m.ReplyTo == qid && m.Control == protocol.ControlAskTimeout:
			status = "timeout"
		case m.ReplyTo == qid:
			status = "answered"
		default:
			continue
		}
		a.queue = append(a.queue[:i], a.queue[i+1:]...)
		a.taken = append(a.taken, raw)
		return raw, status
	}
	return nil, ""
}

// pull はブローカーから最大 max 件を取り出し、ローカルキューの末尾に足す。
func (a *agent) pull(max int, wait time.Duration) error {
	resp, err := a.c.Do(protocol.Request{Op: protocol.OpRecv, Max: max, WaitMs: int(wait / time.Millisecond)})
	if err != nil {
		return err
	}
	a.queue = append(a.queue, resp.Messages...)
	return nil
}

type inboxResult struct {
	Messages []json.RawMessage `json:"messages"`
	Unread   *int              `json:"unread"`
}

// inbox はローカルキューの先頭から、件数とバイト数の目安を超えない範囲で返す。先頭の1件は必ず返す。
func (a *agent) inbox() (any, error) {
	if len(a.queue) < inboxMax {
		// ブローカーとの接続が切れていても、ローカルキューに残った分は返す。
		if err := a.pull(inboxMax-len(a.queue), 0); err != nil && len(a.queue) == 0 {
			return nil, err
		}
	}
	n, size := 0, 0
	for n < len(a.queue) && n < inboxMax {
		size += len(a.queue[n])
		if n > 0 && size > inboxBytes {
			break
		}
		n++
	}
	msgs := append([]json.RawMessage{}, a.queue[:n]...)
	a.queue = a.queue[n:]
	a.taken = append(a.taken, msgs...)
	return inboxResult{Messages: msgs, Unread: a.unread()}, nil
}

// unread はローカルキューとブローカーのメールボックスの未読の合計を返す。数えられなければ nil。
func (a *agent) unread() *int {
	resp, err := a.c.Do(protocol.Request{Op: protocol.OpList})
	if err != nil {
		return nil
	}
	for _, p := range resp.Participants {
		if p.Name == a.cfg.Name {
			n := p.Queued + len(a.queue)
			return &n
		}
	}
	return nil
}

func textParts(s string) []protocol.Part { return []protocol.Part{{Text: s}} }

// artifacts はファイルの絶対パスを、1ファイル1件の成果物に変える。ファイル本体は送らない（6.2節）。
func artifacts(files []string) ([]protocol.Artifact, error) {
	arts := make([]protocol.Artifact, 0, len(files))
	for i, f := range files {
		if !filepath.IsAbs(f) || strings.ContainsRune(f, 0) {
			return nil, fmt.Errorf("files[%d]: must be an absolute path", i)
		}
		u := (&url.URL{Scheme: "file", Path: f}).String()
		arts = append(arts, protocol.Artifact{Name: filepath.Base(f), Parts: []protocol.Part{{URL: u}}})
	}
	return arts, nil
}
