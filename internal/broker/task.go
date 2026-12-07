package broker

import (
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"time"

	"github.com/izawa/agentbus/internal/protocol"
)

// askTimeoutRetry は期限切れ通知をログに書けなかったときに再試行するまでの間隔。
const askTimeoutRetry = time.Second

// task はタスク状態表の1行。中核ループだけが読み書きする。設計書の6.3節と6.4節を参照。
type task struct {
	id        string
	contextID string
	requester string
	assignee  string
	state     string
	question  string          // 未回答の質問の messageId。input-required のときだけ空でない
	canceling bool            // 取り消しを要求済みか。担当者の canceled はこれが真のときだけ受け付ける
	timer     *time.Timer     // question の期限
	expired   map[string]bool // 期限切れになった質問の messageId。遅れた回答の照合に使う
}

// assigneeNext は担当者が送れる遷移を、現在の状態ごとに定める。
// 依頼者の回答による遷移と、期限切れによる遷移はブローカーが決めるので、ここには含めない。
var assigneeNext = map[string][]string{
	protocol.StateSubmitted: {protocol.StateWorking, protocol.StateCompleted, protocol.StateFailed, protocol.StateCanceled},
	protocol.StateWorking: {protocol.StateWorking, protocol.StateInputRequired,
		protocol.StateCompleted, protocol.StateFailed, protocol.StateCanceled},
	protocol.StateInputRequired: {protocol.StateCompleted, protocol.StateFailed, protocol.StateCanceled},
}

func canMove(from, to string) bool {
	for _, s := range assigneeNext[from] {
		if s == to {
			return true
		}
	}
	return false
}

func (t *task) info() protocol.TaskInfo {
	return protocol.TaskInfo{
		TaskID: t.id, ContextID: t.contextID, Requester: t.requester,
		Assignee: t.assignee, State: t.state, Question: t.question,
	}
}

// ---- 要求の処理 ----

func (b *Broker) taskStart(s *session, req *protocol.Request) protocol.Response {
	for _, v := range []string{req.TaskID, req.ContextID, req.Assignee} {
		if err := protocol.ValidateName(v); err != nil {
			return protocol.Response{Error: "taskId, contextId, assignee: " + err.Error()}
		}
	}
	if req.Assignee == s.name {
		return protocol.Response{Error: "assignee must differ from the requester"}
	}
	if err := protocol.ValidateParts(req.Parts); err != nil {
		return protocol.Response{Error: err.Error()}
	}
	return b.run(func() protocol.Response {
		if b.tasks[req.TaskID] != nil {
			return protocol.Response{Error: fmt.Sprintf("task %s already exists", req.TaskID)}
		}
		for _, t := range b.tasks {
			if t.assignee == req.Assignee && !protocol.IsTerminal(t.state) {
				return protocol.Response{Error: fmt.Sprintf("%s already has an active task %s", req.Assignee, t.id)}
			}
		}
		// 依頼内容は記録するが、担当者のメールボックスには入れない。起動プロンプトで渡すため（6.4節）。
		if err := b.event("task.start", map[string]any{
			"taskId": req.TaskID, "contextId": req.ContextID, "from": s.name, "pid": s.cred.PID,
			"assignee": req.Assignee, "state": protocol.StateSubmitted, "parts": req.Parts,
		}); err != nil {
			return protocol.Response{Error: "log write failed: " + err.Error()}
		}
		// 両者のメールボックスを作る。担当者の起動前や、依頼者の watch の開始前でも配送できるようにするため。
		b.box(req.Assignee)
		b.box(s.name)
		b.tasks[req.TaskID] = &task{
			id: req.TaskID, contextID: req.ContextID, requester: s.name, assignee: req.Assignee,
			state: protocol.StateSubmitted, expired: map[string]bool{},
		}
		return protocol.Response{OK: true, TaskID: req.TaskID, ContextID: req.ContextID}
	})
}

func (b *Broker) taskCancel(s *session, req *protocol.Request) protocol.Response {
	if len(req.Parts) > 0 {
		if err := protocol.ValidateParts(req.Parts); err != nil {
			return protocol.Response{Error: err.Error()}
		}
	}
	return b.run(func() protocol.Response {
		t, err := b.requesterTask(s, req)
		if err != nil {
			return protocol.Response{Error: err.Error()}
		}
		mb := b.boxes[t.assignee]
		if b.full(mb) {
			return protocol.Response{Error: "mailbox is full", Results: map[string]string{t.assignee: protocol.ResultFull}}
		}
		msg := protocol.Message{
			From: s.name, PID: s.cred.PID, ContextID: t.contextID, TaskID: t.id,
			Control: protocol.ControlCancel, Parts: req.Parts,
		}
		if err := b.commit(&msg, []delivery{{name: t.assignee, mb: mb, taskID: t.id}}); err != nil {
			return protocol.Response{Error: err.Error()}
		}
		t.canceling = true
		return protocol.Response{OK: true, MessageID: msg.MessageID, TS: msg.TS,
			Results: map[string]string{t.assignee: protocol.ResultQueued}}
	})
}

func (b *Broker) taskClose(s *session, req *protocol.Request) protocol.Response {
	if req.State != protocol.StateFailed && req.State != protocol.StateCanceled {
		return protocol.Response{Error: "state must be failed or canceled"}
	}
	if len(req.Parts) > 0 {
		if err := protocol.ValidateParts(req.Parts); err != nil {
			return protocol.Response{Error: err.Error()}
		}
	}
	return b.run(func() protocol.Response {
		t, err := b.requesterTask(s, req)
		if err != nil {
			return protocol.Response{Error: err.Error()}
		}
		if err := b.event("task.close", map[string]any{
			"taskId": t.id, "contextId": t.contextID, "from": s.name, "pid": s.cred.PID,
			"state": req.State, "parts": req.Parts,
		}); err != nil {
			return protocol.Response{Error: "log write failed: " + err.Error()}
		}
		t.state = req.State
		b.finish(t)
		return protocol.Response{OK: true, TaskID: t.id, ContextID: t.contextID}
	})
}

// requesterTask は依頼者だけが行える操作の対象タスクを返す。中核ループで実行する。
func (b *Broker) requesterTask(s *session, req *protocol.Request) (*task, error) {
	t := b.tasks[req.TaskID]
	switch {
	case t == nil:
		return nil, fmt.Errorf("unknown task %q", req.TaskID)
	case req.ContextID != "" && req.ContextID != t.contextID:
		return nil, errors.New("contextId does not match the task")
	case t.requester != s.name:
		return nil, fmt.Errorf("only the requester %s can do this", t.requester)
	case protocol.IsTerminal(t.state):
		return nil, fmt.Errorf("task %s is already %s", t.id, t.state)
	}
	return t, nil
}

// taskSend はタスクに属するメッセージを中核ループで処理する。宛先はタスクの相手側になる。
// 状態の遷移は、配送先に空きがあり、ログに書けた場合だけ成立させる（7.1節）。
func (b *Broker) taskSend(s *session, req *protocol.Request) protocol.Response {
	t := b.tasks[req.TaskID]
	switch {
	case t == nil:
		return protocol.Response{Error: fmt.Sprintf("unknown task %q", req.TaskID)}
	case req.ContextID != "" && req.ContextID != t.contextID:
		return protocol.Response{Error: "contextId does not match the task"}
	case protocol.IsTerminal(t.state):
		return protocol.Response{Error: fmt.Sprintf("task %s is already %s", t.id, t.state)}
	}

	var to, next string
	switch s.name {
	case t.requester:
		if req.State != "" || req.TimeoutSec != 0 || len(req.Artifacts) > 0 {
			return protocol.Response{Error: "the requester cannot set state, timeoutSec or artifacts"}
		}
		to = t.assignee
		switch {
		case req.ReplyTo == "":
		case req.ReplyTo == t.question:
			next = protocol.StateWorking
		case t.expired[req.ReplyTo]:
			// 期限切れ後の遅れた回答は、状態を変えずに届ける。
		default:
			return protocol.Response{Error: "replyTo does not match an open or expired question of the task"}
		}
	case t.assignee:
		if req.ReplyTo != "" {
			return protocol.Response{Error: "the assignee cannot set replyTo"}
		}
		if err := checkAssigneeState(t, req); err != nil {
			return protocol.Response{Error: err.Error()}
		}
		to, next = t.requester, req.State
	default:
		return protocol.Response{Error: fmt.Sprintf("%s is not a party of task %s", s.name, t.id)}
	}

	mb := b.boxes[to]
	if b.full(mb) {
		return protocol.Response{Error: "mailbox is full", Results: map[string]string{to: protocol.ResultFull}}
	}
	msg := protocol.Message{
		From: s.name, PID: s.cred.PID, ContextID: t.contextID, TaskID: t.id,
		ReplyTo: req.ReplyTo, TimeoutSec: req.TimeoutSec, State: next,
		Parts: req.Parts, Artifacts: req.Artifacts,
	}
	if err := b.commit(&msg, []delivery{{name: to, mb: mb, taskID: t.id}}); err != nil {
		return protocol.Response{Error: err.Error()}
	}
	if next != "" {
		b.move(t, next, msg.MessageID, time.Duration(req.TimeoutSec)*time.Second)
	}
	return protocol.Response{OK: true, MessageID: msg.MessageID, TS: msg.TS,
		Results: map[string]string{to: protocol.ResultQueued}}
}

// checkAssigneeState は担当者の送信が遷移規則と項目の制約を満たすかを検査する。
func checkAssigneeState(t *task, req *protocol.Request) error {
	if req.State != "" && !canMove(t.state, req.State) {
		return fmt.Errorf("transition %s -> %s is not allowed", t.state, req.State)
	}
	if req.State == protocol.StateCanceled && !t.canceling {
		return errors.New("canceled is only allowed after task.cancel")
	}
	if req.State == protocol.StateInputRequired {
		if req.TimeoutSec < 1 || req.TimeoutSec > protocol.MaxTimeoutSec {
			return fmt.Errorf("timeoutSec must be 1-%d for input-required", protocol.MaxTimeoutSec)
		}
	} else if req.TimeoutSec != 0 {
		return errors.New("timeoutSec is only for input-required")
	}
	if len(req.Artifacts) > 0 && req.State != protocol.StateCompleted {
		return errors.New("artifacts are only for completed")
	}
	return nil
}

// move はメッセージで成立した遷移を状態表に反映する。中核ループで実行する。
func (b *Broker) move(t *task, next, messageID string, timeout time.Duration) {
	b.stopQuestion(t)
	t.state = next
	switch {
	case next == protocol.StateInputRequired:
		t.question = messageID
		b.armTimer(t, messageID, timeout)
	case protocol.IsTerminal(next):
		b.finish(t)
	}
}

// armTimer は質問の期限を設定する。期限が来たら中核ループで askTimeout を実行する。
// 回答や終端の後に発火した場合は、askTimeout が質問 ID の不一致で無視する。
func (b *Broker) armTimer(t *task, questionID string, d time.Duration) {
	t.timer = time.AfterFunc(d, func() {
		b.do(func() { b.askTimeout(t, questionID) })
	})
}

// askTimeout は質問の期限切れを処理する。中核ループで実行する。
// 通知はメールボックスの上限を超えても入れる。入れないと状態が input-required のまま残るため。
func (b *Broker) askTimeout(t *task, questionID string) {
	if t.question != questionID {
		return
	}
	msg := protocol.Message{
		From: protocol.BrokerName, PID: os.Getpid(), ContextID: t.contextID, TaskID: t.id,
		ReplyTo: questionID, Control: protocol.ControlAskTimeout, State: protocol.StateWorking,
	}
	if err := b.commit(&msg, []delivery{{name: t.assignee, mb: b.boxes[t.assignee], taskID: t.id}}); err != nil {
		// 記録できない配送はしない。状態を保ったまま再試行する。
		log.Printf("agentbus: ask-timeout of task %s: %v; retrying", t.id, err)
		b.armTimer(t, questionID, askTimeoutRetry)
		return
	}
	b.stopQuestion(t)
	t.expired[questionID] = true
	t.state = protocol.StateWorking
}

func (b *Broker) stopQuestion(t *task) {
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.question = ""
}

// finish はタスクが終端になったときの後始末をする。中核ループで実行する。
// 担当者のメールボックスから、このタスクに属する未読を捨てる。同じ名前を次の委譲で使い回しても、
// 古い指示が届かないようにするため。依頼者のメールボックスは触らない。完了通知などを読ませるため。
func (b *Broker) finish(t *task) {
	b.stopQuestion(t)
	mb := b.boxes[t.assignee]
	kept := mb.q[:0]
	n := 0
	for _, e := range mb.q {
		if e.taskID == t.id {
			n++
			continue
		}
		kept = append(kept, e)
	}
	for i := len(kept); i < len(mb.q); i++ {
		mb.q[i] = entry{}
	}
	mb.q = kept
	if n == 0 {
		return
	}
	// 破棄はすでに確定した遷移の後始末なので、記録の失敗は標準エラーに出すだけにする。
	if err := b.event("discard", map[string]any{"taskId": t.id, "name": t.assignee, "count": n}); err != nil {
		log.Printf("agentbus: failed to log discard of task %s: %v", t.id, err)
	}
}

// contextSend は委譲全体への一斉送信を中核ループで処理する。
// 宛先は contextId に属する終端でないタスクの担当者全員で、満杯の宛先を除いて配送する。
func (b *Broker) contextSend(s *session, req *protocol.Request) protocol.Response {
	var ts []*task
	for _, t := range b.tasks {
		if t.contextID == req.ContextID && !protocol.IsTerminal(t.state) {
			ts = append(ts, t)
		}
	}
	if len(ts) == 0 {
		return protocol.Response{Error: fmt.Sprintf("no active task in context %q", req.ContextID)}
	}
	if len(ts) > protocol.MaxRecipients {
		return protocol.Response{Error: fmt.Sprintf("too many recipients (max %d)", protocol.MaxRecipients)}
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i].assignee < ts[j].assignee })
	results := make(map[string]string, len(ts))
	var ds []delivery
	for _, t := range ts {
		mb := b.boxes[t.assignee]
		if b.full(mb) {
			results[t.assignee] = protocol.ResultFull
			continue
		}
		results[t.assignee] = protocol.ResultQueued
		ds = append(ds, delivery{name: t.assignee, mb: mb, taskID: t.id})
	}
	if len(ds) == 0 {
		return protocol.Response{Error: "no recipient accepted the message", Results: results}
	}
	msg := protocol.Message{From: s.name, PID: s.cred.PID, ContextID: req.ContextID, Parts: req.Parts}
	if err := b.commit(&msg, ds); err != nil {
		return protocol.Response{Error: err.Error()}
	}
	return protocol.Response{OK: true, MessageID: msg.MessageID, TS: msg.TS, Results: results}
}

func (b *Broker) listTasks(req *protocol.Request) protocol.Response {
	return b.run(func() protocol.Response {
		return protocol.Response{OK: true, Tasks: b.taskInfos(req.TaskID, req.ActiveOnly)}
	})
}

func (b *Broker) listParticipants() protocol.Response {
	return b.run(func() protocol.Response { return protocol.Response{OK: true, Participants: b.participants()} })
}

// taskInfos は条件に合うタスクを taskId 順に返す。taskID を指定するとその1件だけを、activeOnly なら終端以外だけを返す。
// 中核ループで実行する。
func (b *Broker) taskInfos(taskID string, activeOnly bool) []protocol.TaskInfo {
	if taskID != "" {
		t := b.tasks[taskID]
		if t == nil || (activeOnly && protocol.IsTerminal(t.state)) {
			return nil
		}
		return []protocol.TaskInfo{t.info()}
	}
	var infos []protocol.TaskInfo
	for _, t := range b.tasks {
		if activeOnly && protocol.IsTerminal(t.state) {
			continue
		}
		infos = append(infos, t.info())
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].TaskID < infos[j].TaskID })
	return infos
}

// participants はメールボックスを持つ名前を名前順に返す。中核ループで実行する。
func (b *Broker) participants() []protocol.Participant {
	ps := make([]protocol.Participant, 0, len(b.boxes))
	for name, mb := range b.boxes {
		ps = append(ps, protocol.Participant{
			Name: name, Description: mb.description, Connected: mb.receiving, Queued: len(mb.q),
		})
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].Name < ps[j].Name })
	return ps
}

func validateArtifacts(as []protocol.Artifact) error {
	for i, a := range as {
		if err := protocol.ValidateParts(a.Parts); err != nil {
			return fmt.Errorf("artifacts[%d]: %w", i, err)
		}
	}
	return nil
}
