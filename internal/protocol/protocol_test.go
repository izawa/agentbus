package protocol

import (
	"encoding/json"
	"testing"
	"time"
)

func TestULIDIsSortedByTime(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	a := NewULID(t0)
	b := NewULID(t0.Add(time.Millisecond))
	if len(a) != 26 || len(b) != 26 {
		t.Fatalf("bad length: %q %q", a, b)
	}
	if !(a < b) {
		t.Fatalf("not sorted: %q >= %q", a, b)
	}
}

func TestValidateParts(t *testing.T) {
	ok := [][]Part{
		{{Text: "a"}},
		{{URL: "file:///tmp/x"}, {Data: json.RawMessage(`{"k":1}`)}},
	}
	for _, p := range ok {
		if err := ValidateParts(p); err != nil {
			t.Errorf("%+v: %v", p, err)
		}
	}
	bad := [][]Part{
		nil,
		{{}},
		{{Text: "a", URL: "file:///x"}},
		{{URL: "relative/path"}},
		{{URL: "https://example.com/x"}},
		{{URL: "file:///tmp/%ZZ"}},
		{{URL: "file://host/tmp/x"}},
	}
	for _, p := range bad {
		if err := ValidateParts(p); err == nil {
			t.Errorf("%+v: expected error", p)
		}
	}
}

func TestValidateName(t *testing.T) {
	for _, n := range []string{"opus", "codex-1", "a.b_c"} {
		if err := ValidateName(n); err != nil {
			t.Errorf("%q: %v", n, err)
		}
	}
	for _, n := range []string{"", "a b", "#topic", "@context", string(make([]byte, 65))} {
		if err := ValidateName(n); err == nil {
			t.Errorf("%q: expected error", n)
		}
	}
}

func TestRecipientsJSON(t *testing.T) {
	ok := map[string]Recipients{
		`"@context"`: {ToContext},
		`["a","b"]`:  {"a", "b"},
	}
	for in, want := range ok {
		var r Recipients
		if err := json.Unmarshal([]byte(in), &r); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if len(r) != len(want) || r[0] != want[0] {
			t.Fatalf("%s: got %v", in, r)
		}
		out, _ := json.Marshal(r)
		if string(out) != in {
			t.Fatalf("round trip %s -> %s", in, out)
		}
	}
	for _, in := range []string{`null`, `"bob"`, `["@context"]`, `1`} {
		var req Request
		if err := json.Unmarshal([]byte(`{"op":"send","to":`+in+`}`), &req); err == nil {
			t.Errorf("%s: expected error", in)
		}
	}
	var req Request
	if err := json.Unmarshal([]byte(`{"op":"send"}`), &req); err != nil || req.To != nil {
		t.Fatalf("omitted to: %v %v", err, req.To)
	}
}
