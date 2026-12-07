// Package peercred は Unix domain socket の接続元の UID と PID を取得する。
package peercred

import (
	"net"
)

// Cred は接続元の資格情報。取得できなかった項目は -1。
type Cred struct {
	UID int
	PID int
}

// Get は接続元の資格情報を返す。
func Get(c *net.UnixConn) (Cred, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return Cred{UID: -1, PID: -1}, err
	}
	var cred Cred
	var gerr error
	if err := raw.Control(func(fd uintptr) { cred, gerr = get(int(fd)) }); err != nil {
		return Cred{UID: -1, PID: -1}, err
	}
	return cred, gerr
}
