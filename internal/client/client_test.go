package client

import (
	"bufio"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/izawa/agentbus/internal/protocol"
)

// 応答が返らずに期限が切れたら接続を閉じ、以後の要求も失敗させる。
func TestTimeoutClosesConnection(t *testing.T) {
	dir, err := os.MkdirTemp("", "abc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		r.ReadBytes('\n') // hello にだけ応答し、以後は黙る
		c.Write([]byte(`{"ok":true}` + "\n"))
		time.Sleep(2 * time.Second)
	}()

	old := ioTimeout
	ioTimeout = 100 * time.Millisecond
	defer func() { ioTimeout = old }()
	c, err := Dial(sock, "x", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Do(protocol.Request{Op: protocol.OpTasks}); err == nil {
		t.Fatal("expected timeout")
	}
	if _, err := c.Do(protocol.Request{Op: protocol.OpTasks}); err == nil {
		t.Fatal("connection must be closed after a timeout")
	}
}
