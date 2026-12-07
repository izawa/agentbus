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
	// MaxTimeoutSec は質問の期限（timeoutSec）の上限。Codex の tool_timeout_sec より先に来るようにするため。
	MaxTimeoutSec = 300
)

// 要求の種類。
const (
	OpHello      = "hello"
	OpSend       = "send"
	OpRecv       = "recv"
	OpTaskStart  = "task.start"
	OpTaskCancel = "task.cancel"
	OpTaskClose  = "task.close"
	OpTasks      = "tasks"
	OpList       = "list"
)

// タスク状態。A2A v1.0 の TaskState に対応する。設計書の6.3節を参照。
const (
	StateSubmitted     = "submitted"
	StateWorking       = "working"
	StateInputRequired = "input-required"
	StateCompleted     = "completed"
	StateFailed        = "failed"
	StateCanceled      = "canceled"
)

// IsTerminal は state が終端状態かを返す。
func IsTerminal(state string) bool {
	return state == StateCompleted || state == StateFailed || state == StateCanceled
}

// ブローカーが付ける制御種別。
const (
	ControlCancel     = "cancel"
	ControlAskTimeout = "ask-timeout"
)

const (
	// ToContext は委譲全体への一斉送信を表す宛先。
	ToContext = "@context"
	// BrokerName はブローカー自身が送るメッセージの送信者名。参加者名の規則では名乗れない。
	BrokerName = "@broker"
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

	// send、task.*
	To         Recipients `json:"to,omitempty"`
	Parts      []Part     `json:"parts,omitempty"`
	TaskID     string     `json:"taskId,omitempty"` // tasks では照会するタスクの指定に使う
	ContextID  string     `json:"contextId,omitempty"`
	State      string     `json:"state,omitempty"`
	ReplyTo    string     `json:"replyTo,omitempty"`
	TimeoutSec int        `json:"timeoutSec,omitempty"`
	Artifacts  []Artifact `json:"artifacts,omitempty"`

	// task.start
	Assignee string `json:"assignee,omitempty"`

	// tasks
	ActiveOnly bool `json:"activeOnly,omitempty"`

	// recv
	Max    int `json:"max,omitempty"`
	WaitMs int `json:"waitMs,omitempty"`
}

// Recipients は送信の宛先。JSON では名前の配列か、文字列 "@context" をとる。
type Recipients []string

// IsContext は宛先が委譲全体への一斉送信かを返す。
func (r Recipients) IsContext() bool {
	return len(r) == 1 && r[0] == ToContext
}

func (r *Recipients) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return errors.New("to must be an array of names or \"@context\"")
	}
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		if s != ToContext {
			return fmt.Errorf("to: string value must be %q", ToContext)
		}
		*r = Recipients{ToContext}
		return nil
	}
	var a []string
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	for _, n := range a {
		if n == ToContext {
			return fmt.Errorf("to: %q must be given as a string, not in an array", ToContext)
		}
	}
	*r = a
	return nil
}

func (r Recipients) MarshalJSON() ([]byte, error) {
	if r.IsContext() {
		return json.Marshal(ToContext)
	}
	return json.Marshal([]string(r))
}

// Artifact は completed のメッセージに付ける成果物。A2A の artifactId は省く（設計書の6.5節）。
type Artifact struct {
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Parts       []Part `json:"parts"`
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
	MessageID  string     `json:"messageId"`
	TS         string     `json:"ts"`
	From       string     `json:"from"`
	PID        int        `json:"pid"`
	To         []string   `json:"to"`
	ContextID  string     `json:"contextId,omitempty"`
	TaskID     string     `json:"taskId,omitempty"`
	ReplyTo    string     `json:"replyTo,omitempty"`
	Control    string     `json:"control,omitempty"`
	TimeoutSec int        `json:"timeoutSec,omitempty"`
	State      string     `json:"state,omitempty"`
	Parts      []Part     `json:"parts,omitempty"`
	Artifacts  []Artifact `json:"artifacts,omitempty"`
}

// TaskInfo は tasks の応答に含めるタスク1件の状態。Question は未回答の質問の messageId。
type TaskInfo struct {
	TaskID    string `json:"taskId"`
	ContextID string `json:"contextId"`
	Requester string `json:"requester"`
	Assignee  string `json:"assignee"`
	State     string `json:"state"`
	Question  string `json:"question,omitempty"`
}

// Participant は list の応答に含める参加者1件。メールボックスを持つ名前を参加者とする。
type Participant struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Connected   bool   `json:"connected"`
	Queued      int    `json:"queued"`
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

	TaskID       string        `json:"taskId,omitempty"`
	ContextID    string        `json:"contextId,omitempty"`
	Tasks        []TaskInfo    `json:"tasks,omitempty"`
	Participants []Participant `json:"participants,omitempty"`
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
