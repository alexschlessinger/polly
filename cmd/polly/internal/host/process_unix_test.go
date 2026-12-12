//go:build unix

package host

import (
	"syscall"
	"testing"
)

func TestSplitSignalErrorHandlesSIGHUP(t *testing.T) {
	code, rem, ok := SplitSignalError(&ShutdownSignal{Signal: syscall.SIGHUP})
	if !ok || code != 129 || rem != nil {
		t.Fatalf("SplitSignalError(SIGHUP) = (%d, %v, %v), want (129, nil, true)", code, rem, ok)
	}
}
