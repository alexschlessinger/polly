package host

import (
	"strings"
	"testing"
)

func TestReadAllInputAcceptsLongLinesAndNormalizesEndings(t *testing.T) {
	long := strings.Repeat("x", 200*1024)
	got, err := ReadAllInput(strings.NewReader("first\r\n" + long + "\r\nlast\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got != "first\n"+long+"\nlast" {
		t.Fatalf("ReadAllInput mangled the input (len %d)", len(got))
	}
	if got, _ := ReadAllInput(strings.NewReader("")); got != "" {
		t.Fatalf("empty input = %q", got)
	}
}
