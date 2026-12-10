//go:build unix

package host

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

func TestSplitSignalErrorHandlesSIGHUP(t *testing.T) {
	code, rem, ok := SplitSignalError(&ShutdownSignal{Signal: syscall.SIGHUP})
	if !ok || code != 129 || rem != nil {
		t.Fatalf("SplitSignalError(SIGHUP) = (%d, %v, %v), want (129, nil, true)", code, rem, ok)
	}
}

func TestSetupSignalHandlingCatchesSIGHUPUnlessIgnored(t *testing.T) {
	const modeEnv = "POLLY_TEST_SIGHUP_MODE"
	switch os.Getenv(modeEnv) {
	case "catch":
		ctx, stop := SetupSignalHandling(context.Background())
		defer stop()
		p, err := os.FindProcess(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("SIGHUP did not cancel context")
		}
		code, rem, ok := SplitSignalError(context.Cause(ctx))
		if !ok || code != 129 || rem != nil {
			t.Fatalf("SplitSignalError = (%d, %v, %v), want (129, nil, true)", code, rem, ok)
		}
		return
	case "ignore":
		signal.Ignore(syscall.SIGHUP)
		ctx, stop := SetupSignalHandling(context.Background())
		defer stop()
		p, err := os.FindProcess(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Signal(syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("ignored SIGHUP canceled context: %v", context.Cause(ctx))
		case <-time.After(50 * time.Millisecond):
		}
		return
	}

	for _, mode := range []string{"catch", "ignore"} {
		t.Run(mode, func(t *testing.T) {
			var cmd *exec.Cmd
			if mode == "catch" {
				if signal.Ignored(syscall.SIGHUP) {
					py, err := exec.LookPath("python3")
					if err != nil {
						t.Skip("SIGHUP is ignored by parent process and python3 is unavailable to reset it")
					}
					cmd = exec.Command(py, "-c", "import os, signal, sys; signal.signal(signal.SIGHUP, signal.SIG_DFL); os.execv(sys.argv[1], sys.argv[1:])",
						os.Args[0], "-test.run=^TestSetupSignalHandlingCatchesSIGHUPUnlessIgnored$")
				} else {
					cmd = exec.Command(os.Args[0], "-test.run=^TestSetupSignalHandlingCatchesSIGHUPUnlessIgnored$")
				}
			} else {
				cmd = exec.Command("/bin/sh", "-c", `trap '' HUP; exec "$@"`, "sh", os.Args[0], "-test.run=^TestSetupSignalHandlingCatchesSIGHUPUnlessIgnored$")
			}
			cmd.Env = append(os.Environ(), modeEnv+"="+mode)
			if out, err := cmd.CombinedOutput(); err != nil {
				var ee *exec.ExitError
				if errors.As(err, &ee) {
					t.Fatalf("helper failed (exit %d):\n%s", ee.ExitCode(), out)
				}
				t.Fatalf("helper failed: %v\n%s", err, out)
			}
		})
	}
}
