package broker

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/izawa/agentbus/internal/client"
	"github.com/izawa/agentbus/internal/protocol"
)

func mustDo(t *testing.T, c *client.Client, req protocol.Request) protocol.Response {
	t.Helper()
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s: %v (%+v)", req.Op, err, resp)
	}
	return resp
}

func text(s string) []protocol.Part { return []protocol.Part{{Text: s}} }

func startTask(t *testing.T, c *client.Client, id, ctx, assignee string) {
	t.Helper()
	mustDo(t, c, protocol.Request{Op: protocol.OpTaskStart, TaskID: id, ContextID: ctx, Assignee: assignee, Parts: text("do " + id)})
}

func taskSendReq(id, state, body string) protocol.Request {
	return protocol.Request{Op: protocol.OpSend, TaskID: id, State: state, Parts: text(body)}
}

func taskState(t *testing.T, c *client.Client, id string) protocol.TaskInfo {
	t.Helper()
	for _, ti := range mustDo(t, c, protocol.Request{Op: protocol.OpTasks}).Tasks {
		if ti.TaskID == id {
			return ti
		}
	}
	t.Fatalf("task %s not listed", id)
	return protocol.TaskInfo{}
}

// expectRejected は要求が拒否され、状態表、相手のメールボックス、ログのどれも変わらないことを確かめる。
func expectRejected(t *testing.T, e env, c *client.Client, req protocol.Request, want string) {
	t.Helper()
	before := snapshot(e)
	logBefore := len(readLog(t, e.logDir))
	resp, err := c.Do(req)
	if err == nil {
		t.Fatalf("expected error containing %q, got %+v", want, resp)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not contain %q", err, want)
	}
	if after := snapshot(e); after != before {
		t.Fatalf("state changed by rejected request:\nbefore %s\nafter  %s", before, after)
	}
	if n := len(readLog(t, e.logDir)); n != logBefore {
		t.Fatalf("log grew by rejected request: %d -> %d", logBefore, n)
	}
}

// snapshot は状態表とメールボックスの件数を文字列にする。
func snapshot(e env) string {
	var sb strings.Builder
	e.b.do(func() {
		fmt.Fprintf(&sb, "%+v %+v", e.b.taskInfos("", false), e.b.participants())
	})
	return sb.String()
}

func TestTaskFilters(t *testing.T) {
	b := &Broker{tasks: map[string]*task{}}
	for _, state := range []string{
		protocol.StateSubmitted, protocol.StateWorking, protocol.StateInputRequired,
		protocol.StateCompleted, protocol.StateFailed, protocol.StateCanceled,
	} {
		b.tasks[state] = &task{id: state, state: state}
	}
	for _, tc := range []struct {
		id     string
		active bool
		want   []string
	}{
		{"", false, []string{"canceled", "completed", "failed", "input-required", "submitted", "working"}},
		{"", true, []string{"input-required", "submitted", "working"}},
		{"failed", false, []string{"failed"}},
		{"failed", true, nil},
		{"working", true, []string{"working"}},
		{"unknown", false, nil},
	} {
		var got []string
		for _, info := range b.taskInfos(tc.id, tc.active) {
			got = append(got, info.TaskID)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("taskId=%q activeOnly=%t: got %v, want %v", tc.id, tc.active, got, tc.want)
		}
	}
}

func TestTasksWithLargeHistory(t *testing.T) {
	b, err := New(Config{LogDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	b.do(func() {
		for i := 0; i < 12000; i++ {
			id := fmt.Sprintf("history-%d", i)
			b.tasks[id] = &task{id: id, contextID: "C1", requester: "opus", assignee: "codex-1", state: protocol.StateCompleted}
		}
		b.tasks["current"] = &task{id: "current", state: protocol.StateWorking}
	})
	query := func(req protocol.Request) protocol.Response {
		t.Helper()
		req.Op = protocol.OpTasks
		resp, ok := b.dispatch(&session{name: "opus"}, &req, nil)
		if !ok || !resp.OK {
			t.Fatalf("tasks: %s", resp.Error)
		}
		return resp
	}
	if err := protocol.WriteFrame(io.Discard, query(protocol.Request{}), protocol.MaxBrokerFrame); !errors.Is(err, protocol.ErrFrameTooLarge) {
		t.Fatalf("full history: got %v, want ErrFrameTooLarge", err)
	}
	for _, tc := range []struct {
		req  protocol.Request
		want string
	}{
		{protocol.Request{ActiveOnly: true}, "current"},
		{protocol.Request{TaskID: "history-0"}, "history-0"},
	} {
		resp := query(tc.req)
		if len(resp.Tasks) != 1 || resp.Tasks[0].TaskID != tc.want {
			t.Fatalf("tasks: got %d results, want only %s", len(resp.Tasks), tc.want)
		}
		if err := protocol.WriteFrame(io.Discard, resp, protocol.MaxBrokerFrame); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTaskLifecycle(t *testing.T) {
	e := start(t, Config{})
	opusW := dial(t, e, "opus", true)
	opus := dial(t, e, "opus", false)
	codexW := dial(t, e, "codex-1", true)
	codex := dial(t, e, "codex-1", false)

	startTask(t, opus, "T1", "C1", "codex-1")
	if got := recv(t, codexW, 0); len(got) != 0 {
		t.Fatalf("task body must not be queued: %+v", got)
	}
	var started bool
	for _, l := range readLog(t, e.logDir) {
		if l["event"] == "task.start" && l["taskId"] == "T1" && l["assignee"] == "codex-1" && l["parts"] != nil {
			started = true
		}
	}
	if !started {
		t.Fatal("task.start not logged with its parts")
	}

	mustDo(t, codex, taskSendReq("T1", protocol.StateWorking, "started"))
	if m := recv(t, opusW, 0); len(m) != 1 || m[0].State != protocol.StateWorking || m[0].TaskID != "T1" || m[0].ContextID != "C1" {
		t.Fatalf("unexpected: %+v", m)
	}

	q := taskSendReq("T1", protocol.StateInputRequired, "mock or db?")
	q.TimeoutSec = 300
	qr := mustDo(t, codex, q)
	if ti := taskState(t, opus, "T1"); ti.State != protocol.StateInputRequired || ti.Question != qr.MessageID {
		t.Fatalf("unexpected task: %+v", ti)
	}
	qm := recv(t, opusW, 0)
	if len(qm) != 1 || qm[0].TimeoutSec != 300 || qm[0].To[0] != "opus" {
		t.Fatalf("unexpected question: %+v", qm)
	}

	mustDo(t, opus, protocol.Request{Op: protocol.OpSend, TaskID: "T1", ReplyTo: qr.MessageID, Parts: text("mock")})
	am := recv(t, codexW, 0)
	if len(am) != 1 || am[0].State != protocol.StateWorking || am[0].ReplyTo != qr.MessageID || am[0].From != "opus" {
		t.Fatalf("unexpected answer: %+v", am)
	}
	if ti := taskState(t, opus, "T1"); ti.State != protocol.StateWorking || ti.Question != "" {
		t.Fatalf("unexpected task: %+v", ti)
	}

	done := taskSendReq("T1", protocol.StateCompleted, "done")
	done.Artifacts = []protocol.Artifact{{Name: "patch", Parts: []protocol.Part{{URL: "file:///tmp/p.diff"}}}}
	mustDo(t, codex, done)
	if m := recv(t, opusW, 0); len(m) != 1 || m[0].State != protocol.StateCompleted || len(m[0].Artifacts) != 1 {
		t.Fatalf("unexpected: %+v", m)
	}
	expectRejected(t, e, opus, protocol.Request{Op: protocol.OpSend, TaskID: "T1", ReplyTo: qr.MessageID, Parts: text("late")}, "already completed")
	expectRejected(t, e, opus, protocol.Request{Op: protocol.OpTaskClose, TaskID: "T1", State: protocol.StateFailed}, "already completed")
}

func TestTaskRulesReject(t *testing.T) {
	e := start(t, Config{})
	opus := dial(t, e, "opus", false)
	codex := dial(t, e, "codex-1", false)
	other := dial(t, e, "codex-2", false)
	startTask(t, opus, "T1", "C1", "codex-1")

	q := taskSendReq("T1", protocol.StateInputRequired, "q")
	q.TimeoutSec = 10
	expectRejected(t, e, codex, q, "submitted -> input-required")
	expectRejected(t, e, opus, taskSendReq("T1", protocol.StateWorking, "x"), "requester cannot set state")
	expectRejected(t, e, other, taskSendReq("T1", "", "x"), "not a party")
	expectRejected(t, e, other, protocol.Request{Op: protocol.OpTaskCancel, TaskID: "T1"}, "only the requester")
	expectRejected(t, e, codex, protocol.Request{Op: protocol.OpTaskClose, TaskID: "T1", State: protocol.StateFailed}, "only the requester")
	expectRejected(t, e, opus, protocol.Request{Op: protocol.OpTaskStart, TaskID: "T1", ContextID: "C1", Assignee: "codex-2", Parts: text("x")}, "already exists")
	expectRejected(t, e, opus, protocol.Request{Op: protocol.OpTaskStart, TaskID: "T2", ContextID: "C1", Assignee: "codex-1", Parts: text("x")}, "already has an active task")
	expectRejected(t, e, opus, protocol.Request{Op: protocol.OpTaskStart, TaskID: "T2", ContextID: "C1", Assignee: "opus", Parts: text("x")}, "must differ")
	expectRejected(t, e, opus, protocol.Request{Op: protocol.OpSend, TaskID: "T1", ContextID: "C9", Parts: text("x")}, "contextId does not match")
	expectRejected(t, e, opus, protocol.Request{Op: protocol.OpSend, TaskID: "T1", To: []string{"codex-1"}, Parts: text("x")}, "to must be omitted")
	expectRejected(t, e, opus, protocol.Request{Op: protocol.OpSend, To: []string{"codex-1"}, State: protocol.StateWorking, Parts: text("x")}, "require taskId")
	expectRejected(t, e, codex, protocol.Request{Op: protocol.OpSend, TaskID: "T1", State: protocol.StateCanceled}, "only allowed after task.cancel")
	expectRejected(t, e, opus, protocol.Request{Op: protocol.OpTaskClose, TaskID: "T1", ContextID: "C9", State: protocol.StateFailed}, "contextId does not match")
	expectRejected(t, e, opus, protocol.Request{Op: protocol.OpTaskCancel, TaskID: "T1", ContextID: "C9"}, "contextId does not match")
	expectRejected(t, e, codex, protocol.Request{Op: protocol.OpSend, TaskID: "T1", State: protocol.StateFailed}, "parts is empty")

	mustDo(t, codex, taskSendReq("T1", protocol.StateWorking, "go"))
	noTimeout := taskSendReq("T1", protocol.StateInputRequired, "q")
	expectRejected(t, e, codex, noTimeout, "timeoutSec must be")
	expectRejected(t, e, codex, protocol.Request{Op: protocol.OpSend, TaskID: "T1", State: protocol.StateInputRequired, TimeoutSec: 10}, "parts is empty")
	art := taskSendReq("T1", protocol.StateWorking, "x")
	art.Artifacts = []protocol.Artifact{{Parts: text("a")}}
	expectRejected(t, e, codex, art, "artifacts are only for completed")
	expectRejected(t, e, opus, protocol.Request{Op: protocol.OpSend, TaskID: "T1", ReplyTo: "NOPE", Parts: text("x")}, "does not match")

	// 状態を変えないメッセージは双方から送れる。
	mustDo(t, opus, taskSendReq("T1", "", "steer"))
	mustDo(t, codex, taskSendReq("T1", "", "note"))
	if ti := taskState(t, opus, "T1"); ti.State != protocol.StateWorking {
		t.Fatalf("state changed by plain message: %+v", ti)
	}

	// 終端後は同じ担当者に新しいタスクを登録できる。
	mustDo(t, opus, protocol.Request{Op: protocol.OpTaskClose, TaskID: "T1", State: protocol.StateFailed})
	startTask(t, opus, "T2", "C1", "codex-1")
}

func TestStateChangeRejectedWhenMailboxFull(t *testing.T) {
	e := start(t, Config{MailboxLimit: 1})
	opus := dial(t, e, "opus", false)
	codex := dial(t, e, "codex-1", false)
	startTask(t, opus, "T1", "C1", "codex-1")
	send(t, codex, []string{"opus"}, "filler")
	expectRejected(t, e, codex, taskSendReq("T1", protocol.StateWorking, "go"), "full")
	expectRejected(t, e, codex, taskSendReq("T1", protocol.StateCompleted, "done"), "full")
}

func TestAskTimeout(t *testing.T) {
	e := start(t, Config{})
	opus := dial(t, e, "opus", false)
	codexW := dial(t, e, "codex-1", true)
	codex := dial(t, e, "codex-1", false)
	startTask(t, opus, "T1", "C1", "codex-1")
	mustDo(t, codex, taskSendReq("T1", protocol.StateWorking, "go"))
	q := taskSendReq("T1", protocol.StateInputRequired, "q")
	q.TimeoutSec = 1
	qr := mustDo(t, codex, q)

	begin := time.Now()
	m := recv(t, codexW, 5000)
	if len(m) != 1 || m[0].Control != protocol.ControlAskTimeout || m[0].From != protocol.BrokerName ||
		m[0].ReplyTo != qr.MessageID || m[0].State != protocol.StateWorking {
		t.Fatalf("unexpected: %+v", m)
	}
	if d := time.Since(begin); d < 500*time.Millisecond {
		t.Fatalf("timed out too early: %v", d)
	}
	if ti := taskState(t, opus, "T1"); ti.State != protocol.StateWorking || ti.Question != "" {
		t.Fatalf("unexpected task: %+v", ti)
	}

	// 期限切れ後の遅れた回答は、状態を変えずに届く。2度目の質問とは結び付かない。
	q2 := taskSendReq("T1", protocol.StateInputRequired, "q2")
	q2.TimeoutSec = 300
	mustDo(t, codex, q2)
	mustDo(t, opus, protocol.Request{Op: protocol.OpSend, TaskID: "T1", ReplyTo: qr.MessageID, Parts: text("late")})
	m = recv(t, codexW, 0)
	if len(m) != 1 || m[0].State != "" || m[0].ReplyTo != qr.MessageID {
		t.Fatalf("unexpected late answer: %+v", m)
	}
	if ti := taskState(t, opus, "T1"); ti.State != protocol.StateInputRequired {
		t.Fatalf("late answer changed state: %+v", ti)
	}
}

func TestTimeoutAfterAnswerIsIgnored(t *testing.T) {
	e := start(t, Config{MailboxLimit: 1})
	opus := dial(t, e, "opus", false)
	codex := dial(t, e, "codex-1", false)
	startTask(t, opus, "T1", "C1", "codex-1")
	mustDo(t, codex, taskSendReq("T1", protocol.StateWorking, "go"))
	recvAll := func() { e.b.do(func() { e.b.boxes["opus"].q = nil }) }
	recvAll()
	q := taskSendReq("T1", protocol.StateInputRequired, "q")
	q.TimeoutSec = 300
	qr := mustDo(t, codex, q)
	mustDo(t, opus, protocol.Request{Op: protocol.OpSend, TaskID: "T1", ReplyTo: qr.MessageID, Parts: text("a")})

	// 回答の後に期限の処理が走っても、何も起きない。
	before := snapshot(e)
	e.b.do(func() { e.b.askTimeout(e.b.tasks["T1"], qr.MessageID) })
	if after := snapshot(e); after != before {
		t.Fatalf("stale timeout changed state: %s -> %s", before, after)
	}

	// 期限切れの通知は、メールボックスが満杯でも入る（上限1、回答で埋まっている）。
	recvAll()
	q.Parts = text("q2")
	qr2 := mustDo(t, codex, q)
	e.b.do(func() { e.b.askTimeout(e.b.tasks["T1"], qr2.MessageID) })
	var n int
	e.b.do(func() { n = len(e.b.boxes["codex-1"].q) })
	if n != 2 {
		t.Fatalf("ask-timeout must bypass the mailbox limit: queued %d", n)
	}
	if ti := taskState(t, opus, "T1"); ti.State != protocol.StateWorking {
		t.Fatalf("unexpected task: %+v", ti)
	}
}

func TestTerminalDiscardsUnreadOfTask(t *testing.T) {
	e := start(t, Config{})
	opus := dial(t, e, "opus", false)
	startTask(t, opus, "T1", "C1", "codex-1")
	mustDo(t, opus, taskSendReq("T1", "", "steer 1"))
	send(t, opus, []string{"codex-1"}, "not in task")
	mustDo(t, opus, protocol.Request{Op: protocol.OpTaskCancel, TaskID: "T1", Parts: text("stop")})
	mustDo(t, opus, protocol.Request{Op: protocol.OpTaskClose, TaskID: "T1", State: protocol.StateCanceled})

	codexW := dial(t, e, "codex-1", true)
	m := recv(t, codexW, 0)
	if len(m) != 1 || m[0].Parts[0].Text != "not in task" {
		t.Fatalf("unexpected: %+v", m)
	}
	var discarded bool
	for _, l := range readLog(t, e.logDir) {
		if l["event"] == "discard" && l["taskId"] == "T1" && l["count"] == float64(2) {
			discarded = true
		}
	}
	if !discarded {
		t.Fatal("discard not logged")
	}
}

func TestCancelAndAck(t *testing.T) {
	e := start(t, Config{})
	opusW := dial(t, e, "opus", true)
	opus := dial(t, e, "opus", false)
	codexW := dial(t, e, "codex-1", true)
	codex := dial(t, e, "codex-1", false)
	startTask(t, opus, "T1", "C1", "codex-1")
	mustDo(t, opus, protocol.Request{Op: protocol.OpTaskCancel, TaskID: "T1"})
	m := recv(t, codexW, 0)
	if len(m) != 1 || m[0].Control != protocol.ControlCancel || m[0].TaskID != "T1" {
		t.Fatalf("unexpected: %+v", m)
	}
	if ti := taskState(t, opus, "T1"); ti.State != protocol.StateSubmitted {
		t.Fatalf("cancel must not change state: %+v", ti)
	}
	// 本文なしで canceled を送れる。
	mustDo(t, codex, protocol.Request{Op: protocol.OpSend, TaskID: "T1", State: protocol.StateCanceled})
	if m := recv(t, opusW, 0); len(m) != 1 || m[0].State != protocol.StateCanceled {
		t.Fatalf("unexpected: %+v", m)
	}
}

func TestContextBroadcast(t *testing.T) {
	e := start(t, Config{MailboxLimit: 1})
	opus := dial(t, e, "opus", false)
	for _, n := range []string{"1", "2", "3"} {
		startTask(t, opus, "T"+n, "C1", "codex-"+n)
	}
	startTask(t, opus, "TB", "C2", "other")
	startTask(t, opus, "T4", "C1", "codex-4")
	mustDo(t, opus, protocol.Request{Op: protocol.OpTaskClose, TaskID: "T4", State: protocol.StateFailed})
	send(t, opus, []string{"codex-3"}, "filler")

	resp := mustDo(t, opus, protocol.Request{Op: protocol.OpSend, To: protocol.Recipients{protocol.ToContext}, ContextID: "C1", Parts: text("use mocks")})
	want := map[string]string{"codex-1": "queued", "codex-2": "queued", "codex-3": "full"}
	if len(resp.Results) != len(want) {
		t.Fatalf("unexpected results: %+v", resp.Results)
	}
	for k, v := range want {
		if resp.Results[k] != v {
			t.Fatalf("unexpected results: %+v", resp.Results)
		}
	}
	e.b.do(func() {
		for n, id := range map[string]string{"codex-1": "T1", "codex-2": "T2"} {
			if q := e.b.boxes[n].q; len(q) != 1 || q[0].taskID != id {
				t.Errorf("%s: unexpected queue %+v", n, q)
			}
		}
	})
	for _, l := range readLog(t, e.logDir) {
		if l["messageId"] == resp.MessageID {
			if to := l["to"].([]any); len(to) != 2 || l["contextId"] != "C1" || l["taskId"] != nil {
				t.Fatalf("unexpected log line: %+v", l)
			}
		}
	}

	// 終端時の破棄は、一斉送信で入った分にも及ぶ。
	mustDo(t, opus, protocol.Request{Op: protocol.OpTaskClose, TaskID: "T1", State: protocol.StateFailed})
	e.b.do(func() {
		if q := e.b.boxes["codex-1"].q; len(q) != 0 {
			t.Errorf("unread of terminal task left: %+v", q)
		}
	})
	expectRejected(t, e, opus, protocol.Request{Op: protocol.OpSend, To: protocol.Recipients{protocol.ToContext}, ContextID: "C9", Parts: text("x")}, "no active task")
	expectRejected(t, e, opus, protocol.Request{Op: protocol.OpSend, To: protocol.Recipients{protocol.ToContext}, Parts: text("x")}, "contextId is required")
}

func TestListParticipants(t *testing.T) {
	e := start(t, Config{})
	c, err := client.Dial(e.socket, "opus", true, "委譲元")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	opus := dial(t, e, "opus", false)
	startTask(t, opus, "T1", "C1", "codex-1")
	ps := mustDo(t, opus, protocol.Request{Op: protocol.OpList}).Participants
	if len(ps) != 2 || ps[0].Name != "codex-1" || ps[0].Connected ||
		ps[1].Name != "opus" || !ps[1].Connected || ps[1].Description != "委譲元" {
		t.Fatalf("unexpected: %+v", ps)
	}
}

func TestTimeoutAfterCloseIsIgnored(t *testing.T) {
	e := start(t, Config{})
	opus := dial(t, e, "opus", false)
	codex := dial(t, e, "codex-1", false)
	startTask(t, opus, "T1", "C1", "codex-1")
	mustDo(t, codex, taskSendReq("T1", protocol.StateWorking, "go"))
	q := taskSendReq("T1", protocol.StateInputRequired, "q")
	q.TimeoutSec = 300
	qr := mustDo(t, codex, q)
	mustDo(t, opus, protocol.Request{Op: protocol.OpTaskClose, TaskID: "T1", State: protocol.StateFailed})
	before := snapshot(e)
	e.b.do(func() { e.b.askTimeout(e.b.tasks["T1"], qr.MessageID) })
	if after := snapshot(e); after != before {
		t.Fatalf("timeout after close changed state: %s -> %s", before, after)
	}
}

func TestCloseStopsQuestionTimers(t *testing.T) {
	e := start(t, Config{})
	opus := dial(t, e, "opus", false)
	codex := dial(t, e, "codex-1", false)
	startTask(t, opus, "T1", "C1", "codex-1")
	mustDo(t, codex, taskSendReq("T1", protocol.StateWorking, "go"))
	q := taskSendReq("T1", protocol.StateInputRequired, "q")
	q.TimeoutSec = 300
	mustDo(t, codex, q)
	var timer *time.Timer
	e.b.do(func() { timer = e.b.tasks["T1"].timer })
	e.b.Close()
	if timer.Stop() {
		t.Fatal("question timer was still running after Close")
	}
}

func TestDescriptionLimit(t *testing.T) {
	e := start(t, Config{})
	if _, err := client.Dial(e.socket, "opus", true, strings.Repeat("x", maxDescription+1)); err == nil ||
		!strings.Contains(err.Error(), "description exceeds") {
		t.Fatalf("expected description error, got %v", err)
	}
}
