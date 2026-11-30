package panes

import (
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/gdamore/tcell/v3/tty"
)

// TTY is a tcell terminal backed by a pane proxy's connection: input and
// size arrive in frames, output is buffered and written off the event loop so
// a stalled satellite pane cannot block main-screen rendering.
type TTY struct {
	conn net.Conn
	in   *io.PipeReader
	inW  *io.PipeWriter

	mu     sync.Mutex
	size   tty.WindowSize
	resize chan<- bool

	outMu      sync.Mutex
	outBuf     []byte
	outWriting bool
	outClosed  bool
	outErr     error
	outReady   chan struct{}
	outDone    chan struct{}
	closeOnce  sync.Once
}

// NewTTY wraps an accepted proxy connection and its initial terminal size as
// a tcell tty.Tty.
func NewTTY(conn net.Conn, size Size) *TTY {
	in, inW := io.Pipe()
	t := &TTY{
		conn:     conn,
		in:       in,
		inW:      inW,
		outReady: make(chan struct{}, 1),
		outDone:  make(chan struct{}),
	}
	t.setSize(size)
	go t.demux()
	go t.writeLoop()
	return t
}

func (t *TTY) writeLoop() {
	defer close(t.outDone)
	t.outMu.Lock()
	for {
		for len(t.outBuf) == 0 && !t.outClosed {
			t.outMu.Unlock()
			<-t.outReady
			t.outMu.Lock()
		}
		if len(t.outBuf) == 0 && t.outClosed {
			t.outMu.Unlock()
			return
		}
		chunk := t.outBuf
		t.outBuf = nil
		t.outWriting = true
		t.outMu.Unlock()

		_ = t.conn.SetWriteDeadline(time.Now().Add(WriteTimeout))
		_, err := t.conn.Write(chunk)

		t.outMu.Lock()
		t.outWriting = false
		if err != nil {
			t.outClosed = true
			if t.outErr == nil {
				t.outErr = err
			}
			t.outBuf = nil
			t.outMu.Unlock()
			// Ending the connection ends demux, and Read reports the pane lost.
			_ = t.conn.Close()
			return
		}
	}
}

// demux feeds input frames to Read and applies resizes until the connection
// ends, which Read then reports to tcell.
func (t *TTY) demux() {
	for {
		kind, payload, err := ReadFrame(t.conn)
		if err != nil {
			_ = t.inW.CloseWithError(err)
			return
		}
		switch kind {
		case FrameInput:
			if _, err := t.inW.Write(payload); err != nil {
				return
			}
		case FrameResize:
			if size, ok := DecodeSize(payload); ok {
				t.setSize(size)
			}
		}
	}
}

func (t *TTY) setSize(size Size) {
	if size.Cols == 0 || size.Rows == 0 {
		size.Cols, size.Rows = 80, 24
	}
	t.mu.Lock()
	t.size = tty.WindowSize{Width: int(size.Cols), Height: int(size.Rows), PixelWidth: int(size.PixelW), PixelHeight: int(size.PixelH)}
	resize := t.resize
	t.mu.Unlock()
	if resize != nil {
		select {
		case resize <- true:
		default:
		}
	}
}

func (t *TTY) Start() error { return nil }
func (t *TTY) Stop() error  { return nil }
func (t *TTY) Drain() error { return nil }

func (t *TTY) NotifyResize(ch chan<- bool) {
	t.mu.Lock()
	t.resize = ch
	t.mu.Unlock()
}

func (t *TTY) WindowSize() (tty.WindowSize, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.size, nil
}

func (t *TTY) Read(p []byte) (int, error) { return t.in.Read(p) }

func (t *TTY) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	t.outMu.Lock()
	if t.outClosed {
		err := t.outErr
		t.outMu.Unlock()
		if err == nil {
			err = net.ErrClosed
		}
		return 0, err
	}
	if len(t.outBuf)+len(p) > WriteBufferMax {
		err := errors.New("pane output buffer full")
		t.outClosed = true
		t.outErr = err
		t.outBuf = nil
		t.outMu.Unlock()
		// Dropping the connection wakes demux so tcell reports the pane lost
		// without ever blocking the event loop on socket I/O.
		_ = t.conn.Close()
		nudgeChan(t.outReady)
		return 0, err
	}
	t.outBuf = append(t.outBuf, p...)
	t.outMu.Unlock()
	nudgeChan(t.outReady)
	return len(p), nil
}

func (t *TTY) Close() error {
	var closeErr error
	t.closeOnce.Do(func() {
		t.outMu.Lock()
		hasPending := (len(t.outBuf) > 0 || t.outWriting) && t.outErr == nil
		t.outClosed = true
		t.outMu.Unlock()
		nudgeChan(t.outReady)
		if hasPending {
			timer := time.NewTimer(CloseFlushTimeout)
			select {
			case <-t.outDone:
			case <-timer.C:
			}
			timer.Stop()
		}
		_ = t.in.Close()
		closeErr = t.conn.Close()
	})
	return closeErr
}

func nudgeChan(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
