// Package broker はメッセージを中継するブローカー本体。
//
// 状態（メールボックス、ログ）を読み書きする処理は、すべて1つの goroutine（中核ループ）で
// 順に実行する。接続ごとの goroutine はフレームの読み書きだけを担う。設計書の7.2節を参照。
package broker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/izawa/agentbus/internal/peercred"
	"github.com/izawa/agentbus/internal/protocol"
)

const (
	defaultMailboxLimit = 1000
	defaultRecvMax      = 100
	maxRecvMax          = 1000
	maxWait             = 5 * time.Minute
	// maxDescription は hello の description の上限。list の応答が上限に収まりやすくするため。
	maxDescription = 1024
	// recvOverhead は recv 応答のうちメッセージ以外の部分に見込むバイト数。
	recvOverhead = 256
)

// Config はブローカーの設定。
type Config struct {
	LogDir       string
	MailboxLimit int              // 0 なら 1000
	Now          func() time.Time // nil なら time.Now
	UID          int              // 接続を許す UID。負なら os.Getuid()
}

// Broker はメッセージの中継とログ記録を行う。
type Broker struct {
	cfg   Config
	log   *logWriter
	boxes map[string]*mailbox
	tasks map[string]*task

	ops      chan func()
	quit     chan struct{}
	loopDone chan struct{}

	mu      sync.Mutex
	closing bool
	conns   map[net.Conn]struct{}
	wg      sync.WaitGroup
}

type mailbox struct {
	q           []entry
	receiving   bool
	description string
	waiter      *waiter
}

// entry はメールボックスの要素。taskID は配送先にとってのタスクで、終端時の未読破棄に使う。
type entry struct {
	line   []byte // ログと同じ形の JSON
	taskID string
}

// delivery は1件の送信で受け付けた宛先1つ。
type delivery struct {
	name   string
	mb     *mailbox
	taskID string
}

type waiter struct {
	max int
	ch  chan recvResult // 容量1。中核ループが1回だけ送る
}

type recvResult struct {
	msgs      []json.RawMessage
	remaining int
}

// New はブローカーを作り、中核ループを開始する。
func New(cfg Config) (*Broker, error) {
	if cfg.MailboxLimit <= 0 {
		cfg.MailboxLimit = defaultMailboxLimit
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.UID < 0 {
		cfg.UID = os.Getuid()
	}
	lw, err := newLogWriter(cfg.LogDir)
	if err != nil {
		return nil, err
	}
	b := &Broker{
		cfg:      cfg,
		log:      lw,
		boxes:    map[string]*mailbox{},
		tasks:    map[string]*task{},
		ops:      make(chan func()),
		quit:     make(chan struct{}),
		loopDone: make(chan struct{}),
		conns:    map[net.Conn]struct{}{},
	}
	go b.loop()
	return b, nil
}

func (b *Broker) loop() {
	defer close(b.loopDone)
	for {
		select {
		case f := <-b.ops:
			f()
		case <-b.quit:
			return
		}
	}
}

// do は f を中核ループで実行し、終わるまで待つ。ブローカーが停止済みなら false を返す。
func (b *Broker) do(f func()) bool {
	done := make(chan struct{})
	select {
	case b.ops <- func() { f(); close(done) }:
		<-done
		return true
	case <-b.quit:
		return false
	}
}

// Serve は ln で接続を受け付ける。ln が閉じられると戻る。
func (b *Broker) Serve(ln net.Listener) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		uc, ok := c.(*net.UnixConn)
		if !ok {
			c.Close()
			continue
		}
		b.mu.Lock()
		if b.closing {
			b.mu.Unlock()
			c.Close()
			return nil
		}
		b.conns[c] = struct{}{}
		b.wg.Add(1)
		b.mu.Unlock()
		go func() {
			defer b.wg.Done()
			defer func() { b.mu.Lock(); delete(b.conns, c); b.mu.Unlock() }()
			b.handle(uc)
		}()
	}
}

// Close は全接続を閉じ、切断処理が終わるのを待ってから、中核ループとログを止める。
// 中核ループを先に止めると、切断の記録（bye）が残らないため、この順序にする。
func (b *Broker) Close() error {
	b.mu.Lock()
	if b.closing {
		b.mu.Unlock()
		return nil
	}
	b.closing = true
	for c := range b.conns {
		c.Close()
	}
	b.mu.Unlock()
	b.wg.Wait()
	// 未回答の質問のタイマーを止める。停止後に発火しても b.do は何もしないが、参照を早く手放すため。
	b.do(func() {
		for _, t := range b.tasks {
			b.stopQuestion(t)
		}
	})
	close(b.quit)
	<-b.loopDone
	return b.log.close()
}

// ---- 接続ごとの処理 ----

type session struct {
	name    string
	receive bool
	cred    peercred.Cred
}

type readResult struct {
	req protocol.Request
	err error
}

func (b *Broker) handle(c *net.UnixConn) {
	defer c.Close()
	cred, err := peercred.Get(c)
	if err != nil || cred.UID != b.cfg.UID {
		protocol.WriteFrame(c, protocol.Response{Error: "permission denied"}, protocol.MaxBrokerFrame)
		return
	}
	s := &session{cred: cred}
	defer b.release(s)

	// 読み取りを別 goroutine にし、recv の待機中でも切断を検知できるようにする。
	reqs := make(chan readResult)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		r := protocol.NewReader(c, protocol.MaxClientFrame, true)
		for {
			var rr readResult
			rr.err = r.Next(&rr.req)
			select {
			case reqs <- rr:
			case <-stop:
				return
			}
			if rr.err != nil && !isJSONError(rr.err) {
				return
			}
		}
	}()

	for rr := range reqs {
		if rr.err != nil {
			// JSON の誤りは1行だけの問題なので、エラーを返して続ける。
			// それ以外（切断、上限超過、読み取り失敗）は接続を閉じる。
			if !errors.Is(rr.err, io.EOF) {
				resp := protocol.Response{Error: truncate("bad frame: "+rr.err.Error(), 1024)}
				if err := protocol.WriteFrame(c, resp, protocol.MaxBrokerFrame); err != nil {
					return
				}
			}
			if !isJSONError(rr.err) {
				return
			}
			continue
		}
		resp, ok := b.dispatch(s, &rr.req, reqs)
		if !ok {
			return
		}
		err := protocol.WriteFrame(c, resp, protocol.MaxBrokerFrame)
		if errors.Is(err, protocol.ErrFrameTooLarge) {
			// 一覧が大きすぎる場合など。応答を書けなかっただけなので、接続は続ける。
			err = protocol.WriteFrame(c, protocol.Response{Error: "response too large"}, protocol.MaxBrokerFrame)
		}
		if err != nil {
			return
		}
	}
}

// dispatch は要求1件を処理する。接続を閉じるべきときは ok=false を返す。
func (b *Broker) dispatch(s *session, req *protocol.Request, reqs <-chan readResult) (resp protocol.Response, ok bool) {
	if req.Op != protocol.OpHello && s.name == "" {
		return protocol.Response{Error: "hello is required first"}, true
	}
	switch req.Op {
	case protocol.OpHello:
		return b.hello(s, req), true
	case protocol.OpSend:
		return b.sendReq(s, req), true
	case protocol.OpRecv:
		return b.recv(s, req, reqs)
	case protocol.OpTaskStart:
		return b.taskStart(s, req), true
	case protocol.OpTaskCancel:
		return b.taskCancel(s, req), true
	case protocol.OpTaskClose:
		return b.taskClose(s, req), true
	case protocol.OpTasks:
		return b.listTasks(req), true
	case protocol.OpList:
		return b.listParticipants(), true
	default:
		return protocol.Response{Error: fmt.Sprintf("unknown op %q", req.Op)}, true
	}
}

func (b *Broker) hello(s *session, req *protocol.Request) protocol.Response {
	if s.name != "" {
		return protocol.Response{Error: "hello was already sent"}
	}
	if req.V != protocol.Version {
		return protocol.Response{Error: fmt.Sprintf("unsupported version %d", req.V)}
	}
	if len(req.Description) > maxDescription {
		return protocol.Response{Error: fmt.Sprintf("description exceeds %d bytes", maxDescription)}
	}
	if err := protocol.ValidateName(req.Name); err != nil {
		return protocol.Response{Error: err.Error()}
	}
	var errMsg string
	if !b.do(func() {
		if req.Receive {
			mb := b.boxes[req.Name]
			if mb != nil && mb.receiving {
				errMsg = fmt.Sprintf("%q already has a receiving connection", req.Name)
				return
			}
			// 記録できてからメールボックスを作る。失敗した hello が宛先として残らないようにするため。
			if err := b.event("hello", map[string]any{
				"name": req.Name, "description": req.Description,
				"uid": s.cred.UID, "pid": s.cred.PID,
			}); err != nil {
				errMsg = "log write failed: " + err.Error()
				return
			}
			mb = b.box(req.Name)
			mb.receiving = true
			mb.description = req.Description
		}
	}) {
		return protocol.Response{Error: "broker is shutting down"}
	}
	if errMsg != "" {
		return protocol.Response{Error: errMsg}
	}
	s.name, s.receive = req.Name, req.Receive
	return protocol.Response{OK: true}
}

// release は切断時に受信用の登録を外す。
// hello と bye を記録するのは受信用接続だけにする。送信専用接続の発言元は、メッセージの pid で追える。
func (b *Broker) release(s *session) {
	if s.name == "" || !s.receive {
		return
	}
	b.do(func() {
		if mb := b.boxes[s.name]; mb != nil {
			mb.receiving = false
			mb.waiter = nil
		}
		// 切断処理には報告先のクライアントがいないので、記録の失敗は標準エラーに出す。
		if err := b.event("bye", map[string]any{"name": s.name, "pid": s.cred.PID}); err != nil {
			log.Printf("agentbus: failed to log bye of %s: %v", s.name, err)
		}
	})
}

func (b *Broker) sendReq(s *session, req *protocol.Request) protocol.Response {
	// 本文を省けるのは、着手の表明（working）と取り消しの確定（canceled）だけにする。
	if len(req.Parts) > 0 || (req.State != protocol.StateWorking && req.State != protocol.StateCanceled) {
		if err := protocol.ValidateParts(req.Parts); err != nil {
			return protocol.Response{Error: err.Error()}
		}
	}
	if err := validateArtifacts(req.Artifacts); err != nil {
		return protocol.Response{Error: err.Error()}
	}
	switch {
	case req.TaskID != "":
		if len(req.To) > 0 {
			return protocol.Response{Error: "to must be omitted when taskId is given"}
		}
		return b.run(func() protocol.Response { return b.taskSend(s, req) })
	case req.State != "" || req.ReplyTo != "" || req.TimeoutSec != 0 || len(req.Artifacts) > 0:
		return protocol.Response{Error: "state, replyTo, timeoutSec and artifacts require taskId"}
	case req.To.IsContext():
		if req.ContextID == "" {
			return protocol.Response{Error: "contextId is required for @context"}
		}
		return b.run(func() protocol.Response { return b.contextSend(s, req) })
	}
	if req.ContextID != "" {
		return protocol.Response{Error: "contextId requires taskId or to \"@context\""}
	}
	if len(req.To) == 0 {
		return protocol.Response{Error: "to is empty"}
	}
	if len(req.To) > protocol.MaxRecipients {
		return protocol.Response{Error: fmt.Sprintf("too many recipients (max %d)", protocol.MaxRecipients)}
	}
	to := make([]string, 0, len(req.To))
	seen := map[string]bool{}
	for _, n := range req.To {
		if err := protocol.ValidateName(n); err != nil {
			return protocol.Response{Error: err.Error()}
		}
		if !seen[n] {
			seen[n] = true
			to = append(to, n)
		}
	}
	return b.run(func() protocol.Response { return b.send(s, to, req.Parts) })
}

// run は f を中核ループで実行し、その応答を返す。
func (b *Broker) run(f func() protocol.Response) protocol.Response {
	var resp protocol.Response
	if !b.do(func() { resp = f() }) {
		return protocol.Response{Error: "broker is shutting down"}
	}
	return resp
}

// send は名前を指定した、タスクに属さない送信を中核ループで処理する。
func (b *Broker) send(s *session, to []string, parts []protocol.Part) protocol.Response {
	results := make(map[string]string, len(to))
	var ds []delivery
	for _, n := range to {
		mb := b.boxes[n]
		switch {
		case mb == nil:
			results[n] = protocol.ResultUnknown
		case b.full(mb):
			results[n] = protocol.ResultFull
		default:
			results[n] = protocol.ResultQueued
			ds = append(ds, delivery{name: n, mb: mb})
		}
	}
	if len(ds) == 0 {
		return protocol.Response{Error: "no recipient accepted the message", Results: results}
	}
	msg := protocol.Message{From: s.name, PID: s.cred.PID, Parts: parts}
	if err := b.commit(&msg, ds); err != nil {
		return protocol.Response{Error: err.Error()}
	}
	return protocol.Response{OK: true, MessageID: msg.MessageID, TS: msg.TS, Results: results}
}

// commit は msg に ID、時刻、宛先を付け、ログに書いてから各宛先のメールボックスに入れる。中核ループで実行する。
// 記録するメッセージの to は、実際に受け付けた宛先だけにする。ログだけで誰に届いたかが分かる。
// 空きの確認は呼び出し側が行う。失敗した場合は、ログもメールボックスも変えない。
func (b *Broker) commit(msg *protocol.Message, ds []delivery) error {
	now := b.cfg.Now()
	msg.MessageID = protocol.NewULID(now)
	msg.TS = formatTS(now)
	msg.To = make([]string, len(ds))
	for i, d := range ds {
		msg.To[i] = d.name
	}
	line, err := protocol.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	// 再符号化で長くなる場合がある（U+2028 のエスケープなど）。recv 応答に1件で収まらないものは受け付けない。
	if len(line)+recvOverhead > protocol.MaxBrokerFrame {
		return errors.New("message too large after encoding")
	}
	if err := b.log.write(now, line); err != nil {
		return fmt.Errorf("log write failed: %w", err)
	}
	for _, d := range ds {
		d.mb.q = append(d.mb.q, entry{line: line, taskID: d.taskID})
		b.wake(d.mb)
	}
	return nil
}

// box は name のメールボックスを返す。なければ作る。中核ループで実行する。
func (b *Broker) box(name string) *mailbox {
	mb := b.boxes[name]
	if mb == nil {
		mb = &mailbox{}
		b.boxes[name] = mb
	}
	return mb
}

func (b *Broker) full(mb *mailbox) bool {
	return len(mb.q) >= b.cfg.MailboxLimit
}

func (b *Broker) recv(s *session, req *protocol.Request, reqs <-chan readResult) (protocol.Response, bool) {
	if !s.receive {
		return protocol.Response{Error: "recv requires a receiving connection"}, true
	}
	max := req.Max
	if max <= 0 {
		max = defaultRecvMax
	}
	if max > maxRecvMax {
		max = maxRecvMax
	}
	wait := time.Duration(req.WaitMs) * time.Millisecond
	if wait > maxWait {
		wait = maxWait
	}

	var res recvResult
	var w *waiter
	if !b.do(func() {
		mb := b.boxes[s.name]
		if len(mb.q) > 0 || wait <= 0 {
			res = mb.take(max)
			return
		}
		w = &waiter{max: max, ch: make(chan recvResult, 1)}
		mb.waiter = w
	}) {
		return protocol.Response{}, false
	}
	if w == nil {
		return recvResponse(res), true
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case res = <-w.ch:
		return recvResponse(res), true
	case <-timer.C:
	case <-reqs:
		// 待機中に次の要求が来るのはプロトコル違反。切断も含め、接続を閉じる。
		b.cancelWait(s.name, w)
		return protocol.Response{}, false
	}
	b.cancelWait(s.name, w)
	// 取り消す直前に配送されていれば、それを返す。
	select {
	case res = <-w.ch:
	default:
		res = recvResult{}
	}
	return recvResponse(res), true
}

func (b *Broker) cancelWait(name string, w *waiter) {
	b.do(func() {
		if mb := b.boxes[name]; mb != nil && mb.waiter == w {
			mb.waiter = nil
		}
	})
}

func recvResponse(res recvResult) protocol.Response {
	return protocol.Response{OK: true, Messages: res.msgs, Remaining: res.remaining}
}

// wake は待機中の recv があれば、メッセージを渡して起こす。中核ループで実行する。
func (b *Broker) wake(mb *mailbox) {
	if mb.waiter == nil {
		return
	}
	mb.waiter.ch <- mb.take(mb.waiter.max)
	mb.waiter = nil
}

// take は先頭から max 件まで、recv 応答が上限に収まる範囲で取り出す。最低1件は返す。
func (mb *mailbox) take(max int) recvResult {
	size := recvOverhead
	n := 0
	for n < len(mb.q) && n < max {
		size += len(mb.q[n].line) + 1
		if n > 0 && size > protocol.MaxBrokerFrame {
			break
		}
		n++
	}
	msgs := make([]json.RawMessage, n)
	for i := 0; i < n; i++ {
		msgs[i] = mb.q[i].line
		mb.q[i] = entry{} // 取り出した本文を GC で回収できるようにする
	}
	mb.q = mb.q[n:]
	if len(mb.q) == 0 {
		mb.q = nil
	}
	return recvResult{msgs: msgs, remaining: len(mb.q)}
}

// event は接続や配送に関する出来事をログに1行書く。中核ループで実行する。
func (b *Broker) event(kind string, fields map[string]any) error {
	now := b.cfg.Now()
	fields["ts"] = formatTS(now)
	fields["event"] = kind
	line, err := protocol.Marshal(fields)
	if err != nil {
		return err
	}
	return b.log.write(now, line)
}

// truncate は誤りの説明を n バイト以内に切り詰める。要求の内容を引用した説明が応答の上限を超えないようにするため。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "..."
}

func isJSONError(err error) bool {
	var bad *protocol.BadJSONError
	return errors.As(err, &bad)
}

func formatTS(t time.Time) string {
	return t.Format("2006-01-02T15:04:05.000Z07:00")
}
