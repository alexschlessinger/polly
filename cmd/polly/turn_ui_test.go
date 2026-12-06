package main

import (
	"bytes"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/lineui"
	"strings"
	"testing"
)

func TestAppendWarningGoesToStderrNotStdout(t *testing.T) {
	var out, errBuf bytes.Buffer
	ui := &lineui.LineTurnUI{Interactive: true, Config: &appconfig.Config{}, Writer: &out, ErrWriter: &errBuf}
	ui.AppendWarning("response truncated")
	if strings.Contains(out.String(), "truncated") {
		t.Fatalf("warning must not pollute stdout, got: %q", out.String())
	}
	if !strings.Contains(errBuf.String(), "truncated") {
		t.Fatalf("warning should go to stderr, got: %q", errBuf.String())
	}
}
