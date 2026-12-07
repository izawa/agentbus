package broker

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/izawa/agentbus/internal/client"
	"github.com/izawa/agentbus/internal/protocol"
)

type env struct {
	socket string
	logDir string
	b      *Broker
}

// start はテスト用のブローカーを起動する。macOS のソケットパス長の上限（104バイト）を避けるため、
// t.TempDir ではなく短い一時ディレクトリを使う。
func start(t *testing.T, cfg Config) env {
	t.Helper()
	dir, err := os.MkdirTemp("", "ab")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	e := env{socket: filepath.Join(dir, "bus.sock"), logDir: filepath.Join(dir, "logs")}
	cfg.LogDir = e.logDir
	cfg.UID = -1
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.b = b
	ln, cleanup, err := Listen(e.socket)
	if err != nil {
		t.Fatal(err)
	}
	go b.Serve(ln)
	t.Cleanup(func() { b.Close(); cleanup() })
	return e
}

func dial(t *testing.T, e env, name string, receive bool) *client.Client {
	t.Helper()
	c, err := client.Dial(e.socket, name, receive, "")
	if err != nil {
		t.Fatalf("dial %s: %v", name, err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func send(t *testing.T, c *client.Client, to []string, text string) protocol.Response {
	t.Helper()
	resp, err := c.Do(protocol.Request{Op: protocol.OpSend, To: to, Parts: []protocol.Part{{Text: text}}})
	if err != nil {
		t.Fatalf("send: %v (%+v)", err, resp)
	}
	return resp
}

func recv(t *testing.T, c *client.Client, waitMs int) []protocol.Message {
	t.Helper()
	resp, err := c.Do(protocol.Request{Op: protocol.OpRecv, WaitMs: waitMs})
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	msgs := make([]protocol.Message, len(resp.Messages))
	for i, raw := range resp.Messages {
		if err := json.Unmarshal(raw, &msgs[i]); err != nil {
			t.Fatal(err)
		}
	}
	return msgs
}

func readLog(t *testing.T, dir string) []map[string]any {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	var lines []map[string]any
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(fh)
		sc.Buffer(nil, 2<<20)
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("bad log line %q: %v", sc.Text(), err)
			}
			lines = append(lines, m)
		}
		if err := sc.Err(); err != nil {
			t.Fatal(err)
		}
		fh.Close()
	}
	return lines
}

func TestSendRecvOneToOne(t *testing.T) {
	e := start(t, Config{})
	bob := dial(t, e, "bob", true)
	alice := dial(t, e, "alice", false)

	resp := send(t, alice, []string{"bob"}, "hello <bob> & co")
	if resp.Results["bob"] != protocol.ResultQueued || resp.MessageID == "" || resp.TS == "" {
		t.Fatalf("unexpected send response: %+v", resp)
	}

	msgs := recv(t, bob, 0)
	if len(msgs) != 1 {
		t.Fatalf("got %d messages", len(msgs))
	}
	m := msgs[0]
	if m.From != "alice" || m.Parts[0].Text != "hello <bob> & co" || m.MessageID != resp.MessageID {
		t.Fatalf("unexpected message: %+v", m)
	}

	var found bool
	for _, l := range readLog(t, e.logDir) {
		if l["messageId"] == resp.MessageID {
			found = true
			if _, err := time.Parse("2006-01-02T15:04:05.000Z07:00", l["ts"].(string)); err != nil {
				t.Errorf("bad ts: %v", err)
			}
		}
	}
	if !found {
		t.Fatal("message not found in log")
	}
}

func TestOneToThree(t *testing.T) {
	e := start(t, Config{})
	opus := dial(t, e, "opus", false)
	workers := []string{"codex-1", "codex-2", "codex-3"}
	conns := map[string]*client.Client{}
	for _, w := range workers {
		conns[w] = dial(t, e, w, true)
	}
	resp := send(t, opus, workers, "方針変更")
	for _, w := range workers {
		if resp.Results[w] != protocol.ResultQueued {
			t.Fatalf("%s: %s", w, resp.Results[w])
		}
		if msgs := recv(t, conns[w], 0); len(msgs) != 1 || msgs[0].Parts[0].Text != "方針変更" {
			t.Fatalf("%s got %+v", w, msgs)
		}
	}
	// ログには送信1件につき1行だけ書く。
	n := 0
	for _, l := range readLog(t, e.logDir) {
		if l["messageId"] == resp.MessageID {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("message logged %d times", n)
	}
}

func TestRecvWaitIsWokenBySend(t *testing.T) {
	e := start(t, Config{})
	bob := dial(t, e, "bob", true)
	alice := dial(t, e, "alice", false)

	got := make(chan []protocol.Message, 1)
	go func() { got <- recv(t, bob, 5000) }()
	// 待機が登録されてから送る。登録前に送ると、待機を経ずに受け取ってしまい、起床処理を試験できない。
	deadline := time.Now().Add(2 * time.Second)
	for {
		var waiting bool
		e.b.do(func() { mb := e.b.boxes["bob"]; waiting = mb != nil && mb.waiter != nil })
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("recv did not start waiting")
		}
		time.Sleep(time.Millisecond)
	}
	send(t, alice, []string{"bob"}, "wake up")
	select {
	case msgs := <-got:
		if len(msgs) != 1 {
			t.Fatalf("got %d messages", len(msgs))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("recv was not woken")
	}
}

func TestRecvWaitTimesOut(t *testing.T) {
	e := start(t, Config{})
	bob := dial(t, e, "bob", true)
	t0 := time.Now()
	if msgs := recv(t, bob, 100); len(msgs) != 0 {
		t.Fatalf("got %d messages", len(msgs))
	}
	if d := time.Since(t0); d < 100*time.Millisecond {
		t.Fatalf("returned too early: %v", d)
	}
}

func TestUnknownAndFull(t *testing.T) {
	e := start(t, Config{MailboxLimit: 1})
	dial(t, e, "bob", true)
	alice := dial(t, e, "alice", false)

	send(t, alice, []string{"bob"}, "1")
	resp, err := alice.Do(protocol.Request{Op: protocol.OpSend, To: []string{"bob", "nobody"}, Parts: []protocol.Part{{Text: "2"}}})
	if err == nil {
		t.Fatal("expected error when no recipient accepts")
	}
	if resp.Results["bob"] != protocol.ResultFull || resp.Results["nobody"] != protocol.ResultUnknown {
		t.Fatalf("unexpected results: %+v", resp.Results)
	}
}

func TestLoggedToHasOnlyAcceptedRecipients(t *testing.T) {
	e := start(t, Config{})
	bob := dial(t, e, "bob", true)
	alice := dial(t, e, "alice", false)
	resp := send(t, alice, []string{"bob", "nobody"}, "x")
	if resp.Results["bob"] != protocol.ResultQueued || resp.Results["nobody"] != protocol.ResultUnknown {
		t.Fatalf("unexpected results: %+v", resp.Results)
	}
	for _, l := range readLog(t, e.logDir) {
		if l["messageId"] == resp.MessageID {
			to := l["to"].([]any)
			if len(to) != 1 || to[0] != "bob" {
				t.Fatalf("logged to = %v, want [bob]", to)
			}
		}
	}
	if msgs := recv(t, bob, 0); len(msgs[0].To) != 1 {
		t.Fatalf("delivered to = %v", msgs[0].To)
	}
}

func TestOneReceiverPerName(t *testing.T) {
	e := start(t, Config{})
	first := dial(t, e, "bob", true)
	if _, err := client.Dial(e.socket, "bob", true, ""); err == nil {
		t.Fatal("second receiver must be rejected")
	}
	// 送信専用なら同じ名前で何本でも開ける。
	dial(t, e, "bob", false)
	dial(t, e, "bob", false)

	first.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		c, err := client.Dial(e.socket, "bob", true, "")
		if err == nil {
			c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("receiver was not released: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDisconnectDuringWaitReleasesReceiver(t *testing.T) {
	e := start(t, Config{})
	conn, err := net.Dial("unix", e.socket)
	if err != nil {
		t.Fatal(err)
	}
	conn.Write([]byte(`{"op":"hello","v":1,"name":"bob","receive":true}` + "\n"))
	r := bufio.NewReader(conn)
	r.ReadString('\n')
	conn.Write([]byte(`{"op":"recv","waitMs":60000}` + "\n"))
	time.Sleep(50 * time.Millisecond)
	conn.Close()

	deadline := time.Now().Add(2 * time.Second)
	for {
		c, err := client.Dial(e.socket, "bob", true, "")
		if err == nil {
			c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("receiver was not released while waiting: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHelloRequired(t *testing.T) {
	e := start(t, Config{})
	conn, err := net.Dial("unix", e.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.Write([]byte(`{"op":"send","to":["bob"],"parts":[{"text":"x"}]}` + "\n"))
	line, _ := bufio.NewReader(conn).ReadString('\n')
	if !strings.Contains(line, "hello is required") {
		t.Fatalf("unexpected response: %s", line)
	}
}

func TestBadJSONKeepsConnection(t *testing.T) {
	e := start(t, Config{})
	conn, err := net.Dial("unix", e.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	r := bufio.NewReader(conn)
	conn.Write([]byte("{not json\n"))
	if line, _ := r.ReadString('\n'); !strings.Contains(line, "bad frame") {
		t.Fatalf("unexpected response: %s", line)
	}
	conn.Write([]byte(`{"op":"hello","v":1,"name":"alice"}` + "\n"))
	if line, _ := r.ReadString('\n'); !strings.Contains(line, `"ok":true`) {
		t.Fatalf("connection should survive bad JSON: %s", line)
	}
}

func TestFrameTooLargeClosesConnection(t *testing.T) {
	e := start(t, Config{})
	conn, err := net.Dial("unix", e.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	big := `{"op":"hello","v":1,"name":"` + strings.Repeat("a", protocol.MaxClientFrame) + `"}` + "\n"
	go conn.Write([]byte(big))
	r := bufio.NewReader(conn)
	line, _ := r.ReadString('\n')
	if !strings.Contains(line, "frame too large") {
		t.Fatalf("unexpected response: %.200s", line)
	}
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := r.ReadString('\n'); err == nil {
		t.Fatal("connection should be closed")
	}
}

func TestRecvSplitsByFrameSize(t *testing.T) {
	e := start(t, Config{})
	bob := dial(t, e, "bob", true)
	alice := dial(t, e, "alice", false)
	// 600 KiB のメッセージ2件は、1回の recv 応答（1 MiB）に収まらない。
	text := strings.Repeat("x", 600<<10)
	send(t, alice, []string{"bob"}, text)
	send(t, alice, []string{"bob"}, text)

	resp, err := bob.Do(protocol.Request{Op: protocol.OpRecv})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Messages) != 1 || resp.Remaining != 1 {
		t.Fatalf("got %d messages, remaining %d", len(resp.Messages), resp.Remaining)
	}
	if msgs := recv(t, bob, 0); len(msgs) != 1 {
		t.Fatalf("second recv got %d messages", len(msgs))
	}
}

func TestLogRotatesByLocalDate(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 7, 23, 59, 59, 0, time.Local)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	e := start(t, Config{Now: clock})
	dial(t, e, "bob", true)
	alice := dial(t, e, "alice", false)

	send(t, alice, []string{"bob"}, "day1")
	mu.Lock()
	now = now.Add(2 * time.Second)
	mu.Unlock()
	send(t, alice, []string{"bob"}, "day2")

	for _, name := range []string{"2026-12-07.jsonl", "2026-12-08.jsonl"} {
		b, err := os.ReadFile(filepath.Join(e.logDir, name))
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"2026-12-07.jsonl": "day1", "2026-12-08.jsonl": "day2"}[name]
		if !strings.Contains(string(b), want) {
			t.Fatalf("%s does not contain %s", name, want)
		}
	}
}

func TestSecondDaemonIsRejected(t *testing.T) {
	e := start(t, Config{})
	if _, _, err := Listen(e.socket); err == nil {
		t.Fatal("second Listen must fail")
	}
	// 稼働中のソケットは消されていない。
	dial(t, e, "alice", false)
}

func TestListenRefusesNonSocketFile(t *testing.T) {
	dir, err := os.MkdirTemp("", "ab")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "important.txt")
	os.WriteFile(path, []byte("keep me"), 0o600)
	if _, _, err := Listen(path); err == nil {
		t.Fatal("Listen must refuse a regular file")
	}
	if b, _ := os.ReadFile(path); string(b) != "keep me" {
		t.Fatal("regular file was removed")
	}
}

func TestUnknownFieldIsRejected(t *testing.T) {
	e := start(t, Config{})
	dial(t, e, "bob", true)
	conn, err := net.Dial("unix", e.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	r := bufio.NewReader(conn)
	conn.Write([]byte(`{"op":"hello","v":1,"name":"alice"}` + "\n"))
	r.ReadString('\n')
	conn.Write([]byte(`{"op":"send","to":["bob"],"parts":[{"text":"x","raw":"eA=="}]}` + "\n"))
	if line, _ := r.ReadString('\n'); !strings.Contains(line, "unknown field") {
		t.Fatalf("unexpected response: %s", line)
	}
	// 誤りは1行だけで、接続は続く。
	conn.Write([]byte(`{"op":"send","to":["bob"],"parts":[{"text":"x"}]}` + "\n"))
	if line, _ := r.ReadString('\n'); !strings.Contains(line, `"ok":true`) {
		t.Fatalf("unexpected response: %s", line)
	}
}

func TestTooManyRecipients(t *testing.T) {
	e := start(t, Config{})
	alice := dial(t, e, "alice", false)
	to := make([]string, protocol.MaxRecipients+1)
	for i := range to {
		to[i] = fmt.Sprintf("n%d", i)
	}
	resp, err := alice.Do(protocol.Request{Op: protocol.OpSend, To: to, Parts: []protocol.Part{{Text: "x"}}})
	if err == nil || !strings.Contains(resp.Error, "too many recipients") {
		t.Fatalf("expected too-many-recipients error, got %v", err)
	}
}

func TestMessageTooLargeAfterEncoding(t *testing.T) {
	e := start(t, Config{})
	dial(t, e, "bob", true)
	conn, err := net.Dial("unix", e.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	r := bufio.NewReader(conn)
	conn.Write([]byte(`{"op":"hello","v":1,"name":"alice"}` + "\n"))
	r.ReadString('\n')
	// 生の U+2028（3バイト）は JSON として正しい。ブローカーは \u2028（6バイト）として書き出すため、
	// 600,000 バイトの本文は再符号化後に 1 MiB を超える。
	text := strings.Repeat("\u2028", 200_000)
	go conn.Write([]byte(`{"op":"send","to":["bob"],"parts":[{"text":"` + text + `"}]}` + "\n"))
	if line, _ := r.ReadString('\n'); !strings.Contains(line, "too large after encoding") {
		t.Fatalf("unexpected response: %.200s", line)
	}
}

func TestConcurrentSendsRespectMailboxLimit(t *testing.T) {
	e := start(t, Config{MailboxLimit: 1})
	bob := dial(t, e, "bob", true)
	const n = 10
	var wg sync.WaitGroup
	var mu sync.Mutex
	queued := 0
	for i := 0; i < n; i++ {
		c := dial(t, e, "alice", false)
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, _ := c.Do(protocol.Request{Op: protocol.OpSend, To: []string{"bob"}, Parts: []protocol.Part{{Text: "x"}}})
			if resp.Results["bob"] == protocol.ResultQueued {
				mu.Lock()
				queued++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if queued != 1 {
		t.Fatalf("queued %d times, want 1", queued)
	}
	if got := len(recv(t, bob, 0)); got != 1 {
		t.Fatalf("bob received %d messages, want 1", got)
	}
	msgs := 0
	for _, l := range readLog(t, e.logDir) {
		if _, ok := l["messageId"]; ok && l["event"] == nil {
			msgs++
		}
	}
	if msgs != 1 {
		t.Fatalf("logged %d messages, want 1", msgs)
	}
}

func TestMessageCarriesSenderPID(t *testing.T) {
	e := start(t, Config{})
	bob := dial(t, e, "bob", true)
	alice := dial(t, e, "alice", false)
	send(t, alice, []string{"bob"}, "x")
	msgs := recv(t, bob, 0)
	if msgs[0].PID != os.Getpid() {
		t.Fatalf("pid = %d, want %d", msgs[0].PID, os.Getpid())
	}
	// 送信専用接続の hello はログに書かない。
	for _, l := range readLog(t, e.logDir) {
		if l["event"] == "hello" && l["name"] == "alice" {
			t.Fatal("hello of a send-only connection must not be logged")
		}
	}
}

func TestCloseLogsBye(t *testing.T) {
	dir, err := os.MkdirTemp("", "ab")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	logDir := filepath.Join(dir, "logs")
	b, err := New(Config{LogDir: logDir, UID: -1})
	if err != nil {
		t.Fatal(err)
	}
	ln, cleanup, err := Listen(filepath.Join(dir, "bus.sock"))
	if err != nil {
		t.Fatal(err)
	}
	go b.Serve(ln)
	c, err := client.Dial(filepath.Join(dir, "bus.sock"), "bob", true, "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	b.Close()
	cleanup()
	for _, l := range readLog(t, logDir) {
		if l["event"] == "bye" && l["name"] == "bob" {
			return
		}
	}
	t.Fatal("bye was not logged on Close")
}

func TestListenRefusesSocketInUse(t *testing.T) {
	dir, err := os.MkdirTemp("", "ab")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	// 別のサービスが使用中のソケットを用意する。ロックファイルは使わない。
	path := filepath.Join(dir, "other.sock")
	other, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, _, err := Listen(path); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("expected in-use error, got %v", err)
	}
	if c, err := net.Dial("unix", path); err != nil {
		t.Fatal("the other service's socket was removed")
	} else {
		c.Close()
	}
}

func TestListenRefusesWritableDirectory(t *testing.T) {
	dir, err := os.MkdirTemp("", "ab")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	os.Chmod(dir, 0o777)
	if _, _, err := Listen(filepath.Join(dir, "bus.sock")); err == nil {
		t.Fatal("Listen must refuse a directory writable by others")
	}
}

func TestSecondBrokerOnSameLogDirIsRejected(t *testing.T) {
	e := start(t, Config{})
	if _, err := New(Config{LogDir: e.logDir, UID: -1}); err == nil {
		t.Fatal("second broker must not share the log directory")
	}
}

func TestTrailingDataIsRejected(t *testing.T) {
	e := start(t, Config{})
	conn, err := net.Dial("unix", e.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	r := bufio.NewReader(conn)
	conn.Write([]byte(`{"op":"hello","v":1,"name":"alice"}}` + "\n"))
	if line, _ := r.ReadString('\n'); !strings.Contains(line, "trailing data") {
		t.Fatalf("unexpected response: %s", line)
	}
}

func TestListenRefusesDatagramSocketInUse(t *testing.T) {
	dir, err := os.MkdirTemp("", "ab")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "dgram.sock")
	other, err := net.ListenPacket("unixgram", path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, _, err := Listen(path); err == nil {
		t.Fatal("Listen must refuse a datagram socket in use")
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatal("the datagram socket was removed")
	}
}
