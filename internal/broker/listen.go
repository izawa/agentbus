package broker

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// Listen はソケットを作って待ち受ける。
// 同じディレクトリのロックファイルで二重起動を防ぎ、ロックを取れた場合だけ残存ソケットを消す。
// 戻り値の cleanup は、待ち受けを閉じ、ソケットを消し、ロックを外す。
func Listen(path string) (ln net.Listener, cleanup func(), err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	// 他のユーザーが書き込めるディレクトリでは、ソケットを消されたり差し替えられたりする。
	fi, err := os.Stat(dir)
	if err != nil {
		return nil, nil, err
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return nil, nil, fmt.Errorf("%s is writable by other users; use a directory with mode 0700", dir)
	}
	lock, err := os.OpenFile(filepath.Join(dir, "daemon.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, nil, fmt.Errorf("another broker is running in %s", dir)
	}
	// 残っているのが、接続できないソケットのときだけ消す。
	// 誤って指定した通常のファイルや、別のサービスが使用中のソケットは消さない。
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			lock.Close()
			return nil, nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		if socketInUse(path) {
			lock.Close()
			return nil, nil, fmt.Errorf("%s is in use by another process", path)
		}
		os.Remove(path)
	}
	ln, err = net.Listen("unix", path)
	if err != nil {
		lock.Close()
		return nil, nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		lock.Close()
		return nil, nil, err
	}
	// ソケットを消してからロックを外す。逆にすると、次に起動したブローカーのソケットを消し得る。
	var once sync.Once
	cleanup = func() {
		once.Do(func() {
			ln.Close()
			os.Remove(path)
			lock.Close()
		})
	}
	return ln, cleanup, nil
}

// socketInUse は path のソケットに接続できるかを調べる。種類の違うソケットも消さないよう、
// ストリームとデータグラムの両方を試す。
func socketInUse(path string) bool {
	for _, network := range []string{"unix", "unixgram"} {
		if c, err := net.DialTimeout(network, path, time.Second); err == nil {
			c.Close()
			return true
		}
	}
	return false
}
