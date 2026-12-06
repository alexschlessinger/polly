package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
)

// beforeExit is invoked synchronously by CleanupAndExit before os.Exit. Signal
// handling itself only cancels the run context, so ordinary shutdown unwinds
// through defers; this hook remains a final guard for explicit process exits.
var (
	beforeExitMu sync.Mutex
	beforeExit   func()
)

func SetBeforeExit(fn func()) {
	beforeExitMu.Lock()
	beforeExit = fn
	beforeExitMu.Unlock()
}

// CleanupAndExit performs cleanup and exits with the given code.
func CleanupAndExit(code int) {
	beforeExitMu.Lock()
	fn := beforeExit
	beforeExitMu.Unlock()
	if fn != nil {
		fn()
	}
	os.Exit(code)
}

// ReadFromStdin reads all of stdin as one prompt: CRLF line endings are
// normalized and the trailing newline dropped. The whole input is read rather
// than scanned line by line, so a single long line — minified JSON, a source
// map, a document without breaks — is not rejected at bufio.Scanner's default
// 64 KiB line limit.
func ReadFromStdin() (string, error) {
	return readAllInput(os.Stdin)
}

func readAllInput(r io.Reader) (string, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return "", fmt.Errorf("error reading stdin: %w", err)
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	return strings.TrimSuffix(text, "\n"), nil
}

// HasStdinData checks if stdin has data available.
func HasStdinData() bool {
	stat, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return (stat.Mode() & os.ModeCharDevice) == 0
}

// ShutdownSignal is carried as the cancellation cause so main can distinguish
// an expected process signal from an ordinary context cancellation after all
// command defers have unwound.
type ShutdownSignal struct {
	Signal os.Signal
}

func (e *ShutdownSignal) Error() string {
	return e.Signal.String()
}

func (e *ShutdownSignal) IsShutdownSignal() bool { return true }

// SplitSignalError finds the process signal while retaining independent
// cleanup failures joined during deferred unwinding. The expected signal branch
// stays silent, but losing the session/store/tool cleanup error would hide
// durable-state failures at exactly the point they matter most.
func SplitSignalError(err error) (int, error, bool) {
	var shutdown *ShutdownSignal
	if !errors.As(err, &shutdown) {
		return 0, nil, false
	}
	code := 1
	switch shutdown.Signal {
	case syscall.SIGHUP:
		code = 129
	case os.Interrupt:
		code = 130
	case syscall.SIGTERM:
		code = 143
	}
	return code, stripShutdownSignal(err), true
}

// stripShutdownSignal drops every branch of a joined error tree that carries
// the shutdown signal, keeping the independent failures joined beside it.
func stripShutdownSignal(err error) error {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var remaining []error
		for _, child := range joined.Unwrap() {
			if child = stripShutdownSignal(child); child != nil {
				remaining = append(remaining, child)
			}
		}
		return errors.Join(remaining...)
	}
	var shutdown *ShutdownSignal
	if errors.As(err, &shutdown) {
		return nil
	}
	return err
}

// SetupSignalHandling sets up signal handling for graceful shutdown. The
// returned stop function unregisters the process handlers and cancels the
// context when the caller finishes normally.
func SetupSignalHandling(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case received := <-signals:
			cancel(&ShutdownSignal{Signal: received})
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		signal.Stop(signals)
		cancel(context.Canceled)
	}
}

// Nudge wakes a one-slot signal channel without blocking; a wakeup already
// pending stands for this one too.
func Nudge(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
