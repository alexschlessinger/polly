package termfx

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestSupportsProgressOSC(t *testing.T) {
	env := func(vals map[string]string) func(string) string {
		return func(k string) string { return vals[k] }
	}
	if SupportsProgressOSC(env(map[string]string{"TERM_PROGRAM": "iTerm.app"})) {
		t.Fatal("iTerm2 must not receive OSC 9;4 — it parses OSC 9 as a notification")
	}
	if !SupportsProgressOSC(env(map[string]string{"TERM_PROGRAM": "ghostty"})) {
		t.Fatal("ghostty supports OSC 9;4 progress")
	}
	if !SupportsProgressOSC(env(map[string]string{"WT_SESSION": "some-guid"})) {
		t.Fatal("Windows Terminal supports OSC 9;4 progress")
	}
	if SupportsProgressOSC(env(nil)) {
		t.Fatal("unknown terminal should get no progress writes")
	}
}

func TestSanitizeNoticeStripsControlRunes(t *testing.T) {
	got := SanitizeNotice("done\x1b]9;evil\x07 in 30s\n")
	if strings.ContainsAny(got, "\x1b\x07\n") {
		t.Fatalf("control runes survived: %q", got)
	}
	if !strings.Contains(got, "evil") || !strings.Contains(got, "in 30s") {
		t.Fatalf("printable text should survive: %q", got)
	}
}

func TestSanitizeNoticeStripsC1ControlRunes(t *testing.T) {
	input := "done\u0080mid\u009b31m\u009d9;spoof\u009c\u009f\x7f café — ✓"
	got := SanitizeNotice(input)
	for _, r := range got {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			t.Fatalf("control rune U+%04X survived in %q", r, got)
		}
	}
	for _, want := range []string{"done", "mid", "café", "—", "✓"} {
		if !strings.Contains(got, want) {
			t.Fatalf("printable text %q missing from %q", want, got)
		}
	}
}

func TestSupportsProgramStatusOSC(t *testing.T) {
	env := func(vals map[string]string) func(string) string {
		return func(k string) string { return vals[k] }
	}
	if !SupportsProgramStatusOSC(env(map[string]string{"REX_SESSION": "session:1"})) {
		t.Fatal("REX_SESSION should enable OSC 7501")
	}
	if !SupportsProgramStatusOSC(env(map[string]string{"REX_BLOCK": "block:1"})) {
		t.Fatal("REX_BLOCK should enable OSC 7501")
	}
	if SupportsProgramStatusOSC(env(map[string]string{"TERM_PROGRAM": "ghostty"})) {
		t.Fatal("non-Rex terminals should not emit OSC 7501 by default")
	}
}

func TestFormatProgramStatusOSC(t *testing.T) {
	seq := FormatProgramStatusOSC(ProgramStatusRecord{
		State: "blocked",
		Kind:  "permission",
		App:   "polly",
		Msg:   "Approve bash\n\x1b]7501;evil\x07",
	})
	if !strings.HasPrefix(seq, "\x1b]7501;") || !strings.HasSuffix(seq, "\x1b\\") {
		t.Fatalf("malformed OSC 7501 wrapper: %q", seq)
	}
	body := strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b]7501;"), "\x1b\\")
	if !strings.Contains(body, "state=blocked:kind=permission:app=polly:msg=") {
		t.Fatalf("unexpected OSC 7501 body: %q", body)
	}
	_, b64, ok := strings.Cut(body, "msg=")
	if !ok {
		t.Fatalf("missing msg in %q", body)
	}
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("decode msg base64: %v", err)
	}
	if strings.ContainsAny(string(decoded), "\x1b\x07\n\r") {
		t.Fatalf("decoded msg retained control characters: %q", string(decoded))
	}

	// Non-blocked states must omit kind.
	working := FormatProgramStatusOSC(ProgramStatusRecord{State: "working", Kind: "permission", App: "polly"})
	if strings.Contains(working, "kind=") {
		t.Fatalf("working record must not emit kind: %q", working)
	}
}
