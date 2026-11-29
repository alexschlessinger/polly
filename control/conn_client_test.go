package control

import (
	"bufio"
	"context"
	"errors"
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
