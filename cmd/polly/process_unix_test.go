//go:build unix

package main

import (
	"syscall"
	"testing"
)

func TestSplitSignalErrorHandlesSIGHUP(t *testing.T) {
	code, rem, ok := splitSignalError(&shutdownSignal{signal: syscall.SIGHUP})
	if !ok || code != 129 || rem != nil {
		t.Fatalf("splitSignalError(SIGHUP) = (%d, %v, %v), want (129, nil, true)", code, rem, ok)
	}
}
