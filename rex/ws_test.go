package rex

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

func pipeWS(t *testing.T) (*wsConn, net.Conn) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	return &wsConn{conn: client, br: bufio.NewReader(client), dataWrite: newCtxMutex(), frameWrite: newCtxMutex()}, server
}

// A message queued behind one stuck on a peer that is not reading waits only
// as long as its own context, and gives up with nothing written: the
// connection is still whole for the message ahead of it.
func TestWSWriteWaitsItsTurnOnlyAsLongAsItsContext(t *testing.T) {
	w, server := pipeWS(t)
	first := make(chan error, 1)
	go func() { first <- w.WriteText([]byte("stuck until read")) }()
	for deadline := time.Now().Add(5 * time.Second); len(w.dataWrite) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first write never took its turn")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := w.WriteTextContext(ctx, []byte("queued"))
	if !errors.Is(err, errNothingWritten) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued write = %v, want its deadline with nothing written", err)
	}

	go func() { _, _ = io.Copy(io.Discard, server) }()
	select {
	case err := <-first:
		if err != nil {
			t.Fatalf("the write ahead = %v, want it whole once read", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the write ahead did not finish once read")
	}
	if err := w.WriteText([]byte("after")); err != nil {
		t.Fatalf("write after a queued one gave up = %v", err)
	}
}

// A frame stuck on a peer that is not reading ends with its context, or with
// the connection's write timeout when its context never ends. Either cuts the
// frame, which is not the untouched connection errNothingWritten promises.
func TestWSStalledWriteEndsWithItsContextOrTheWriteTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		ctx     func() (context.Context, context.CancelFunc)
	}{
		{"context", 0, func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 50*time.Millisecond)
		}},
		{"write timeout", 50 * time.Millisecond, func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := pipeWS(t)
			w.writeTimeout = tc.timeout
			ctx, cancel := tc.ctx()
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- w.WriteTextContext(ctx, []byte("never read")) }()
			select {
			case err := <-done:
				if !errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, errNothingWritten) {
					t.Fatalf("stalled write = %v, want a cut frame's deadline error", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the stalled write never ended")
			}
		})
	}
}

// A context that ends as its frame goes out whole leaves no deadline behind
// to fail the next frame.
func TestWSWriteLeavesNoDeadlineBehind(t *testing.T) {
	w, server := pipeWS(t)
	go func() { _, _ = io.Copy(io.Discard, server) }()
	for range 200 {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- w.WriteTextContext(ctx, []byte("racing its own cancel")) }()
		cancel()
		if err := <-done; err != nil && !errors.Is(err, errNothingWritten) {
			t.Fatalf("a read frame was cut = %v", err)
		}
	}
	time.Sleep(2 * wsAbortGrace)
	if err := w.WriteText([]byte("after")); err != nil {
		t.Fatalf("write after canceled ones = %v, want no stale deadline", err)
	}
}
