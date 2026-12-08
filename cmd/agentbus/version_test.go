package main

import (
	"strings"
	"testing"

	"github.com/izawa/agentbus/internal/version"
)

func TestRunVersion(t *testing.T) {
	var out strings.Builder
	if err := runVersion(nil, &out); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), version.Current+"\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestRunVersionArguments(t *testing.T) {
	// ほかのサブコマンドと同じく、単独の -- はフラグの終端として受理し、位置引数は拒否する。
	var out strings.Builder
	if err := runVersion([]string{"--"}, &out); err != nil {
		t.Errorf("runVersion with -- failed: %v", err)
	}
	for _, args := range [][]string{{"extra"}, {"--", "extra"}} {
		var out strings.Builder
		if err := runVersion(args, &out); err == nil {
			t.Errorf("runVersion with %q succeeded", args)
		}
		if out.Len() != 0 {
			t.Errorf("runVersion with %q wrote %q", args, out.String())
		}
	}
}
