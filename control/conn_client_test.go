package control

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

func TestConnCancelPrunesPendingAndBoundsCancelWait(t *testing.T) {
	prevTimeout := cancelTimeout
	cancelTimeout = 40 * time.Millisecond
	t.Cleanup(func() { cancelTimeout = prevTimeout })

	serverSide, clientSide := net.Pipe()
	defer serverSide.Close()
	conn := NewConn(clientSide, nil)
	defer conn.Close()

	// Drain client writes on the peer side without replying to either the
	// original request or the follow-up cancel request.
	seenLines := make(chan string, 4)
	go func() {
		scanner := bufio.NewScanner(serverSide)
		for scanner.Scan() {
			seenLines <- scanner.Text()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := conn.CallRaw(ctx, "slow_method", []byte(`{}`))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CallRaw err = %v, want DeadlineExceeded", err)
	}

	// Wait for the cancel request to be written and its timeout to prune it.
	select {
	case <-seenLines:
	case <-time.After(time.Second):
		t.Fatal("never observed initial request")
	}
	select {
	case <-seenLines:
	case <-time.After(time.Second):
		t.Fatal("never observed cancel request")
	}

	deadline := time.Now().Add(time.Second)
	for {
		conn.mu.Lock()
		n := len(conn.pending)
		conn.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("conn.pending leaked %d entries after cancel timeout", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSubscriptionOverflowReturnsBehindError(t *testing.T) {
	prevMax := maxSubscriptionQueue
	maxSubscriptionQueue = 4
	t.Cleanup(func() { maxSubscriptionQueue = prevMax })

	serverSide, clientSide := net.Pipe()
	defer serverSide.Close()
	client := NewClient(clientSide)
	defer client.Close()

	sub := client.Subscribe(nil)
	defer sub.Close()

	// Send more notifications than maxSubscriptionQueue without draining sub.
	line := `{"jsonrpc":"2.0","method":"delta","params":{"agent":"a1","kind":"answer","at":0,"text":"x"}}` + "\n"
	for range maxSubscriptionQueue + 1 {
		if _, err := serverSide.Write([]byte(line)); err != nil {
			t.Fatalf("write notification: %v", err)
		}
	}

	// Wait until the reader goroutine has dispatched the overflowing event.
	deadline := time.Now().Add(time.Second)
	for sub.Err() == nil {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for subscription overflow")
		}
		time.Sleep(5 * time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := sub.Next(ctx)
	if !errors.Is(err, ErrSubscriptionBehind) {
		t.Fatalf("sub.Next err = %v, want ErrSubscriptionBehind", err)
	}
	if !errors.Is(sub.Err(), ErrSubscriptionBehind) {
		t.Fatalf("sub.Err() = %v, want ErrSubscriptionBehind", sub.Err())
	}

	client.mu.Lock()
	_, stillRegistered := client.subs[sub]
	client.mu.Unlock()
	if stillRegistered {
		t.Fatal("overflowed subscription remained registered on client")
	}
}

type pipeRWC struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func (p *pipeRWC) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *pipeRWC) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *pipeRWC) Close() error {
	_ = p.r.Close()
	return p.w.Close()
}

func TestConnCancelWriteTimeoutOnBlockedPeer(t *testing.T) {
	cases := []struct {
		name  string
		setup func() (peerR io.ReadCloser, peerW io.Closer, client io.ReadWriteCloser)
	}{
		{
			name: "net_pipe_write_deadline",
			setup: func() (io.ReadCloser, io.Closer, io.ReadWriteCloser) {
				s, c := net.Pipe()
				return s, s, c
			},
		},
		{
			name: "plain_rwc_fallback_timer",
			setup: func() (io.ReadCloser, io.Closer, io.ReadWriteCloser) {
				c2sR, c2sW := io.Pipe()
				s2cR, s2cW := io.Pipe()
				return c2sR, s2cW, &pipeRWC{r: s2cR, w: c2sW}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prevTimeout := cancelTimeout
			cancelTimeout = 50 * time.Millisecond
			t.Cleanup(func() { cancelTimeout = prevTimeout })

			peerR, peerW, clientRWC := tc.setup()
			defer peerR.Close()
			defer peerW.Close()

			conn := NewConn(clientRWC, nil)
			defer conn.Close()

			// Read exactly the first request line and then stop reading without
			// closing the peer so the follow-up cancel write blocks.
			firstRead := make(chan error, 1)
			go func() {
				br := bufio.NewReader(peerR)
				_, err := br.ReadBytes('\n')
				firstRead <- err
			}()

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			_, err := conn.CallRaw(ctx, "slow_method", []byte(`{}`))
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("CallRaw err = %v, want DeadlineExceeded", err)
			}
			if err := <-firstRead; err != nil {
				t.Fatalf("peer reading initial request: %v", err)
			}

			// The blocked cancel write must time out and fail/close the connection
			// instead of hanging indefinitely holding wmu and pending.
			select {
			case <-conn.Done():
			case <-time.After(time.Second):
				t.Fatal("cancel write hung instead of timing out and failing the connection")
			}
			if conn.Err() == nil {
				t.Fatal("conn.Err() = nil after cancel write timeout")
			}

			deadline := time.Now().Add(time.Second)
			for !conn.wmu.TryLock() {
				if time.Now().After(deadline) {
					t.Fatal("conn.wmu remained locked after cancel write timeout")
				}
				time.Sleep(5 * time.Millisecond)
			}
			conn.wmu.Unlock()

			conn.mu.Lock()
			pendingCount := len(conn.pending)
			conn.mu.Unlock()
			if pendingCount != 0 {
				t.Fatalf("conn.pending leaked %d entries after cancel write timeout", pendingCount)
			}
		})
	}
}

func TestConnCancelClearsWriteDeadlineAfterSuccess(t *testing.T) {
	prevTimeout := cancelTimeout
	cancelTimeout = 40 * time.Millisecond
	t.Cleanup(func() { cancelTimeout = prevTimeout })

	serverSide, clientSide := net.Pipe()
	defer serverSide.Close()
	conn := NewConn(clientSide, nil)
	defer conn.Close()

	seenCancel := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(serverSide)
		for scanner.Scan() {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(scanner.Bytes(), &req) != nil {
				continue
			}
			switch req.Method {
			case "cancel":
				close(seenCancel)
			case "ping":
				_, _ = fmt.Fprintf(serverSide, `{"jsonrpc":"2.0","id":%s,"result":{"ok":true}}`+"\n", req.ID)
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := conn.CallRaw(ctx, "slow_method", []byte(`{}`))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CallRaw err = %v, want DeadlineExceeded", err)
	}

	select {
	case <-seenCancel:
	case <-time.After(time.Second):
		t.Fatal("never observed cancel request")
	}

	// Wait past the original cancelTimeout deadline; a stale write deadline on
	// clientSide would cause the next write to fail immediately with i/o timeout.
	time.Sleep(cancelTimeout + 30*time.Millisecond)

	pingCtx, pingCancel := context.WithTimeout(context.Background(), time.Second)
	defer pingCancel()
	raw, err := conn.CallRaw(pingCtx, "ping", []byte(`{}`))
	if err != nil {
		t.Fatalf("subsequent CallRaw after cancel failed (stale write deadline?): %v", err)
	}
	if string(raw) != `{"ok":true}` {
		t.Fatalf("ping result = %s, want {\"ok\":true}", raw)
	}
}

func TestConnFailSetsErrBeforeWakingPendingCalls(t *testing.T) {
	for range 50 {
		clientSide, serverSide := net.Pipe()
		conn := NewConn(clientSide, nil)
		gotReq := make(chan struct{})
		go func() {
			scanner := bufio.NewScanner(serverSide)
			if scanner.Scan() {
				close(gotReq)
			}
			_ = serverSide.Close()
		}()

		errCh := make(chan error, 1)
		go func() {
			_, err := conn.CallRaw(context.Background(), "prompt", []byte(`{}`))
			if err == nil {
				errCh <- errors.New("expected error from closed connection")
				return
			}
			if conn.Err() == nil {
				errCh <- errors.New("conn.Err() was nil after CallRaw woke on connection close")
				return
			}
			errCh <- nil
		}()

		<-gotReq
		if err := <-errCh; err != nil {
			_ = conn.Close()
			t.Fatal(err)
		}
		_ = conn.Close()
	}
}

// A request that fails because the connection ended finds it ended: Err
// tells that failure from a refusal, and the request is told why.
func TestConnHasEndedBeforeItsOpenRequestsFail(t *testing.T) {
	const requests = 256
	why := errors.New("the line was cut")

	fromPeer, peer := io.Pipe()
	toPeer, written := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, toPeer) }()
	conn := NewConn(&pipeRWC{r: fromPeer, w: written}, nil)
	defer conn.Close()
	defer toPeer.Close()

	type failure struct{ err, connErr error }
	failed := make(chan failure, requests)
	for range requests {
		go func() {
			_, err := conn.CallRaw(context.Background(), "wait", nil)
			failed <- failure{err: err, connErr: conn.Err()}
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn.mu.Lock()
		open := len(conn.pending)
		conn.mu.Unlock()
		if open == requests {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d requests are open", open, requests)
		}
		time.Sleep(time.Millisecond)
	}

	_ = peer.CloseWithError(why)
	for range requests {
		select {
		case got := <-failed:
			if !errors.Is(got.err, why) || !errors.Is(got.connErr, why) {
				t.Fatalf("a request failed with %v on a connection whose Err was %v, want %v of both", got.err, got.connErr, why)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a request is still open on a connection that ended")
		}
	}
}
