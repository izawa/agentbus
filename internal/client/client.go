// Package client はブローカーに接続して要求を送るクライアント。
package client

import (
	"errors"
	"net"
	"time"

	"github.com/izawa/agentbus/internal/protocol"
)

// ioTimeout は要求1件の読み書きの期限に、recv の待機時間とは別に足す余裕。
// ブローカーが応答を返さなくなっても、クライアントが止まり続けないようにするため。
var ioTimeout = 30 * time.Second

// Client はブローカーへの1本の接続。要求と応答は1対1で、同時に1件だけ扱う。
type Client struct {
	conn net.Conn
	r    *protocol.Reader
}

// Dial はブローカーに接続し、hello を送る。receive が true なら受信用接続になる。
func Dial(socket, name string, receive bool, description string) (*Client, error) {
	conn, err := net.Dial("unix", socket)
	if err != nil {
		return nil, err
	}
	c := &Client{conn: conn, r: protocol.NewReader(conn, protocol.MaxBrokerFrame, false)}
	_, err = c.Do(protocol.Request{
		Op: protocol.OpHello, V: protocol.Version,
		Name: name, Receive: receive, Description: description,
	})
	if err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

// Do は要求を送り、応答を返す。応答が ok でない場合は、応答とともにエラーを返す。
// 読み書きに失敗した場合（期限切れを含む）は接続を閉じる。応答を読み損ねた接続を使い続けると、
// 以後の要求と応答の対応がずれ、成立した操作を失敗として扱うおそれがあるため。
func (c *Client) Do(req protocol.Request) (protocol.Response, error) {
	var resp protocol.Response
	c.conn.SetDeadline(time.Now().Add(time.Duration(req.WaitMs)*time.Millisecond + ioTimeout))
	if err := protocol.WriteFrame(c.conn, req, protocol.MaxClientFrame); err != nil {
		c.conn.Close()
		return resp, err
	}
	if err := c.r.Next(&resp); err != nil {
		c.conn.Close()
		return resp, err
	}
	if !resp.OK {
		return resp, errors.New(resp.Error)
	}
	return resp, nil
}

// Close は接続を閉じる。
func (c *Client) Close() error {
	return c.conn.Close()
}
