// Package protocol はブローカーとクライアントのワイヤ形式を定める。
// 形式は 1 行 1 JSON（NDJSON）。設計書 docs/design.md の5章と6章を参照。
package protocol

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"
)

const (
	// Version は hello で申告するプロトコルの版。
	Version = 1
	// MaxClientFrame はクライアントが送るフレームの上限。
	MaxClientFrame = 768 << 10
	// MaxBrokerFrame はブローカーが送るフレームの上限。
	MaxBrokerFrame = 1 << 20
	// MaxRecipients は1回の送信で指定できる宛先の数の上限。応答が上限に収まるようにするため。
	MaxRecipients = 64
)

// 要求の種類。
const (
	OpHello = "hello"
	OpSend  = "send"
	OpRecv  = "recv"
)

// 宛先別の配送結果。
const (
	ResultQueued  = "queued"
	ResultFull    = "full"
	ResultUnknown = "unknown"
)

// Request はクライアントからブローカーへの要求。op ごとに使う項目が異なる。
type Request struct {
	Op string `json:"op"`

	// hello
	V           int    `json:"v,omitempty"`
	Name        string `json:"name,omitempty"`
	Receive     bool   `json:"receive,omitempty"`
	Description string `json:"description,omitempty"`

	// send
	To    []string `json:"to,omitempty"`
	Parts []Part   `json:"parts,omitempty"`

	// recv
	Max    int `json:"max,omitempty"`
	WaitMs int `json:"waitMs,omitempty"`
}

// Part はメッセージ本文の一部。text、url、data のどれか1つだけを持つ。
type Part struct {
	Text      string          `json:"text,omitempty"`
	URL       string          `json:"url,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
	Filename  string          `json:"filename,omitempty"`
	MediaType string          `json:"mediaType,omitempty"`
}

// Message はブローカーが受け付けた後のメッセージ。ログの1行と同じ形をとる。
// PID は送信した接続の相手プロセスで、同じ名前の送信者が複数いても発言元を追跡できる。
type Message struct {
	MessageID string   `json:"messageId"`
	TS        string   `json:"ts"`
	From      string   `json:"from"`
	PID       int      `json:"pid"`
	To        []string `json:"to"`
	Parts     []Part   `json:"parts"`
}

// Response はブローカーからクライアントへの応答。要求1件につき1件返す。
type Response struct {
	OK        bool              `json:"ok"`
	Error     string            `json:"error,omitempty"`
	MessageID string            `json:"messageId,omitempty"`
	TS        string            `json:"ts,omitempty"`
	Results   map[string]string `json:"results,omitempty"`
	Messages  []json.RawMessage `json:"messages,omitempty"`
	Remaining int               `json:"remaining,omitempty"`
}

var namePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// ValidateName は参加者名が使える文字と長さかを検査する。
func ValidateName(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("invalid name %q: use 1-64 chars of [A-Za-z0-9._-]", name)
	}
	return nil
}

// ValidateParts は parts が空でなく、各 Part が text、url、data のどれか1つだけを持つかを検査する。
func ValidateParts(parts []Part) error {
	if len(parts) == 0 {
		return errors.New("parts is empty")
	}
	for i, p := range parts {
		n := 0
		if p.Text != "" {
			n++
		}
		if p.URL != "" {
			n++
		}
		if len(p.Data) > 0 {
			n++
		}
		if n != 1 {
			return fmt.Errorf("parts[%d]: exactly one of text, url, data is required", i)
		}
		if p.URL != "" {
			u, err := url.Parse(p.URL)
			if err != nil || u.Scheme != "file" || u.Host != "" || !strings.HasPrefix(u.Path, "/") {
				return fmt.Errorf("parts[%d]: url must be an absolute file:/// URL", i)
			}
		}
	}
	return nil
}

// Marshal は v を改行なしの JSON にする。ログとワイヤを読みやすくするため、HTML 用のエスケープはしない。
func Marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// ErrFrameTooLarge はフレームが上限を超えたことを表す。
var ErrFrameTooLarge = errors.New("frame too large")

// BadJSONError はフレームを JSON として解釈できなかったことを表す。
// 行の区切りは保たれているので、受け手は接続を続けられる。
type BadJSONError struct{ Err error }

func (e *BadJSONError) Error() string { return "bad json: " + e.Err.Error() }
func (e *BadJSONError) Unwrap() error { return e.Err }

// Reader は上限付きで1行ずつフレームを読む。
type Reader struct {
	sc     *bufio.Scanner
	strict bool
}

// NewReader は max バイトまでのフレームを読む Reader を返す。
// strict が true なら、未知の項目を含むフレームを誤りとして扱う。
func NewReader(r io.Reader, max int, strict bool) *Reader {
	sc := bufio.NewScanner(r)
	// Scanner の上限は改行を含むバッファ長なので、1 バイト足す。
	sc.Buffer(make([]byte, 0, 64<<10), max+1)
	return &Reader{sc: sc, strict: strict}
}

// Next は次のフレームを読んで v に展開する。接続が閉じたら io.EOF を返す。
func (r *Reader) Next(v any) error {
	if !r.sc.Scan() {
		err := r.sc.Err()
		if errors.Is(err, bufio.ErrTooLong) {
			return ErrFrameTooLarge
		}
		if err == nil {
			return io.EOF
		}
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(r.sc.Bytes()))
	if r.strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(v); err != nil {
		return &BadJSONError{Err: err}
	}
	if _, err := dec.Token(); err != io.EOF {
		return &BadJSONError{Err: errors.New("trailing data after JSON value")}
	}
	return nil
}

// WriteFrame は v を1行の JSON として書く。max を超える場合は書かずに ErrFrameTooLarge を返す。
func WriteFrame(w io.Writer, v any, max int) error {
	b, err := Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > max {
		return ErrFrameTooLarge
	}
	_, err = w.Write(append(b, '\n'))
	return err
}
