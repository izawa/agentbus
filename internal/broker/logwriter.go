package broker

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// logWriter はローカル日付ごとのファイル（YYYY-MM-DD.jsonl）に1行ずつ追記する。
// 中核ループからだけ呼ぶため、プロセス内の排他制御は持たない。
// 別のブローカーと同じディレクトリに書かないよう、ディレクトリのロックを持つ。
type logWriter struct {
	dir    string
	lock   *os.File
	date   string
	f      *os.File
	broken error // 書きかけを切り詰められなかった場合の誤り。以後の書き込みをすべて拒否する
}

func newLogWriter(dir string) (*logWriter, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("log directory %s is used by another broker", dir)
	}
	return &logWriter{dir: dir, lock: lock}, nil
}

// write は t の日付のファイルに line と改行を書く。日付が変わっていればファイルを切り替える。
// 書き込みが途中で失敗した場合は、書きかけの部分を切り詰めて、次の行が壊れないようにする。
func (w *logWriter) write(t time.Time, line []byte) error {
	if w.broken != nil {
		return w.broken
	}
	date := t.Format("2006-01-02")
	if date != w.date {
		if w.f != nil {
			w.f.Close()
			w.f, w.date = nil, ""
		}
		f, err := os.OpenFile(filepath.Join(w.dir, date+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		// 既存のファイルにも 0600 を適用する。本文に機密情報が含まれ得るため。
		if err := f.Chmod(0o600); err != nil {
			f.Close()
			return err
		}
		w.f, w.date = f, date
	}
	fi, err := w.f.Stat()
	if err != nil {
		return err
	}
	if _, err := w.f.Write(append(line, '\n')); err != nil {
		if terr := w.f.Truncate(fi.Size()); terr != nil {
			w.broken = fmt.Errorf("log is corrupted and writing is stopped: %w", terr)
		}
		return err
	}
	return nil
}

func (w *logWriter) close() error {
	var err error
	if w.f != nil {
		err = w.f.Close()
	}
	w.lock.Close()
	return err
}
