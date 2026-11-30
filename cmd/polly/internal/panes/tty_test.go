package panes

import (
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

type writeNotifyConn struct {
	net.Conn
	once    sync.Once
	entered chan struct{}
}

func (c *writeNotifyConn) Write(p []byte) (int, error) {
	c.once.Do(func() { close(c.entered) })
	return c.Conn.Write(p)
}

func TestTTYCloseFlushesInFlightWrite(t *testing.T) {
	proxy, owner := net.Pipe()
	defer proxy.Close()

	writeEntered := make(chan struct{})
	term := NewTTY(&writeNotifyConn{Conn: owner, entered: writeEntered}, Size{Cols: 80, Rows: 24})

	payload := "\x1b[?1049l\x1b[?25h"
	if n, err := term.Write([]byte(payload)); err != nil || n != len(payload) {
		t.Fatalf("Write = (%d, %v), want (%d, nil)", n, err, len(payload))
	}

	select {
	case <-writeEntered:
	case <-time.After(time.Second):
		t.Fatal("writeLoop did not start conn.Write")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- term.Close() }()

	select {
	case err := <-closeDone:
		t.Fatalf("Close returned before in-flight write was read by peer (err=%v)", err)
	case <-time.After(30 * time.Millisecond):
	}

	got, err := io.ReadAll(proxy)
	if err != nil {
		t.Fatalf("ReadAll(proxy) = %v", err)
	}
	if string(got) != payload {
		t.Fatalf("peer read %q, want complete payload %q", got, payload)
	}

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close() = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close() did not return after in-flight write flushed")
	}
}
