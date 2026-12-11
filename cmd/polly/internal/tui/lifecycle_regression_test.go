package tui

import (
	"context"
	"errors"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/backend"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/panes"
	"github.com/alexschlessinger/pollytool/control"
	"github.com/alexschlessinger/pollytool/sessions"
)

type closeOrderSession struct {
	sessions.Session
	onClose func()
}

func (s *closeOrderSession) Close() error {
	if s.onClose != nil {
		s.onClose()
	}
	return s.Session.Close()
}

func TestCloseTabsWaitsForInFlightTurn(t *testing.T) {
	store := testOpenMemoryStore(t, nil)
	sess := testAcquireSession(t, store, "shutdown-wait")

	var turnFinished atomic.Bool
	var closedWhileRunning atomic.Bool
	hooked := &closeOrderSession{
		Session: sess,
		onClose: func() {
			if !turnFinished.Load() {
				closedWhileRunning.Store(true)
			}
		},
	}

	cfg := &appconfig.Config{Launch: appconfig.Settings{Model: "openai/gpt-4o"}}
	r := newManagedREPL(cfg, "shutdown-wait", 0, 0)
	state := &engine.ConversationState{SessionStore: store, Session: hooked, Settings: cfg.Launch}
	tab := &replTab{name: "shutdown-wait", state: state, model: r.model, workspaceRoot: true}
	r.tabs = []*replTab{tab}
	r.state = state

	started := make(chan struct{})
	r.startManagedTurn(context.Background(), tab, managedTurnInput{displayText: "hello"}, func(ctx context.Context, _ string, _ turnui.TurnUI) error {
		close(started)
		<-ctx.Done()
		// Simulate post-cancel persistence/unwinding work.
		time.Sleep(40 * time.Millisecond)
		turnFinished.Store(true)
		return context.Cause(ctx)
	})
	<-started

	if err := r.closeTabs(); err != nil {
		t.Fatalf("closeTabs() error = %v", err)
	}
	if !turnFinished.Load() {
		t.Fatal("closeTabs() returned before in-flight turn finished unwinding")
	}
	if closedWhileRunning.Load() {
		t.Fatal("session.Close() ran while turn goroutine was still unwinding")
	}
}

func TestCloseTabsBoundsHungTurn(t *testing.T) {
	cfg := &appconfig.Config{Launch: appconfig.Settings{Model: "openai/gpt-4o"}}
	r := newManagedREPL(cfg, "hung-turn", 0, 0)
	r.turnShutdownTimeout = 50 * time.Millisecond
	tab := r.tabs[0]

	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	r.startManagedTurn(context.Background(), tab, managedTurnInput{displayText: "stuck"}, func(_ context.Context, _ string, _ turnui.TurnUI) error {
		close(started)
		<-release
		return nil
	})
	<-started

	start := time.Now()
	if err := r.closeTabs(); err != nil {
		t.Fatalf("closeTabs() error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("closeTabs() hung for %v on uncancellable turn", elapsed)
	}
}

func TestClipboardCaptureDoesNotWedgeWhenUITasksFull(t *testing.T) {
	cfg := &appconfig.Config{Launch: appconfig.Settings{Model: "openai/gpt-4o"}}
	r := newManagedREPL(cfg, "clip", 0, 0)
	t.Cleanup(func() { _ = r.work.close() })

	// Fill r.uiTasks to capacity so a non-blocking drop would lose the completion.
	for range cap(r.uiTasks) {
		r.uiTasks <- func() {}
	}
	r.captureClipboard = func(_ context.Context, _ string) (string, error) {
		return "", errors.New("no image")
	}

	r.model.mu.Lock()
	r.captureClipboardToComposer()
	if !r.model.clipboardCapture {
		r.model.mu.Unlock()
		t.Fatal("clipboardCapture should be true while capture is in flight")
	}
	r.model.mu.Unlock()

	// Drain pre-filled tasks and then the capture completion task.
	deadline := time.After(2 * time.Second)
	for {
		r.model.mu.Lock()
		busy := r.model.clipboardCapture
		r.model.mu.Unlock()
		if !busy {
			break
		}
		select {
		case task := <-r.uiTasks:
			task()
		case <-deadline:
			t.Fatal("clipboardCapture wedged true when uiTasks buffer was initially full")
		}
	}
}

func TestHiddenTabSandboxWarningsDrainedWithoutSwitch(t *testing.T) {
	cfg := &appconfig.Config{Launch: appconfig.Settings{Model: "openai/gpt-4o"}}
	r := newManagedREPL(cfg, "visible", 0, 0)
	visibleState := &engine.ConversationState{SandboxWarnings: engine.NewBroadWritablePathWarner()}
	hiddenModel := newReplModel()
	hiddenState := &engine.ConversationState{SandboxWarnings: engine.NewBroadWritablePathWarner()}

	r.state = visibleState
	r.tabs = []*replTab{
		{name: "visible", state: visibleState, model: r.model, workspaceRoot: true},
		{name: "hidden", state: hiddenState, model: hiddenModel, workspaceRoot: true},
	}

	hiddenState.SandboxWarnings.Note("hidden tab writable path warning")
	if visibleAppended := r.drainAllTabSandboxWarnings(); visibleAppended {
		t.Fatal("visibleAppended = true, want false when only hidden tab had warnings")
	}

	hiddenModel.mu.Lock()
	var transcript strings.Builder
	for _, entry := range hiddenModel.transcript {
		transcript.WriteString(entry.text)
		transcript.WriteByte('\n')
	}
	hiddenModel.mu.Unlock()
	if !strings.Contains(transcript.String(), "hidden tab writable path warning") {
		t.Fatalf("hidden tab transcript missing drained warning: %q", transcript.String())
	}
}

func TestPaneTtyWriteDoesNotBlockOnStalledPeer(t *testing.T) {
	prevMax := panes.WriteBufferMax
	panes.WriteBufferMax = 64
	t.Cleanup(func() { panes.WriteBufferMax = prevMax })

	proxy, owner := net.Pipe()
	defer proxy.Close()
	term := panes.NewTTY(owner, panes.Size{Cols: 80, Rows: 24})
	defer term.Close()

	// Nothing is reading from proxy; Write must return immediately rather than
	// blocking on net.Pipe for panes.WriteTimeout (2s).
	start := time.Now()
	n, err := term.Write([]byte("hello pane"))
	if err != nil || n != len("hello pane") {
		t.Fatalf("first Write = (%d, %v), want (%d, nil)", n, err, len("hello pane"))
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("Write blocked for %v on stalled peer", elapsed)
	}

	// Overflowing the buffer must fail fast and close the stalled connection so
	// Read reports the pane lost.
	if _, err := term.Write(make([]byte, panes.WriteBufferMax+1)); err == nil {
		t.Fatal("overflow Write succeeded, want buffer-full error")
	}
	readDone := make(chan error, 1)
	go func() {
		buf := make([]byte, 16)
		_, err := term.Read(buf)
		readDone <- err
	}()
	select {
	case err := <-readDone:
		if err == nil {
			t.Fatal("Read after stalled pane drop succeeded, want error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Read did not unblock after stalled pane was dropped")
	}
}

func TestRemoteWorkerSlowDialDoesNotBlockStoreClientOrClose(t *testing.T) {
	serverSide, clientSide := net.Pipe()
	defer serverSide.Close()
	activeClient := control.NewClient(clientSide)
	defer activeClient.Close()

	dialEntered := make(chan struct{})
	releaseDial := make(chan struct{})
	defer close(releaseDial)

	b := &backend.RemoteBackend{
		Config:  &appconfig.Config{Launch: appconfig.Settings{Model: "anthropic/claude-sonnet-4"}},
		Workers: map[string]*backend.RemoteWorker{},
		ReachFn: func(ctx context.Context, _ control.Bootstrap) (*control.Reached, error) {
			close(dialEntered)
			select {
			case <-releaseDial:
			case <-ctx.Done():
			}
			return nil, context.Canceled
		},
	}

	slowWorker := &backend.RemoteWorker{Backend: b}
	readyWorker := &backend.RemoteWorker{Backend: b}
	readyWorker.Client.Store(activeClient)
	b.Workers["slow"] = slowWorker
	b.Workers["ready"] = readyWorker

	dialDone := make(chan error, 1)
	go func() {
		_, err := slowWorker.Conn(context.Background())
		dialDone <- err
	}()
	<-dialEntered

	// storeClient must return readyWorker's client immediately while slowWorker is dialing.
	gotDone := make(chan *control.Client, 1)
	go func() {
		c, err := b.StoreClient(context.Background())
		if err != nil {
			return
		}
		gotDone <- c
	}()
	select {
	case c := <-gotDone:
		if c != activeClient {
			t.Fatalf("storeClient returned %p, want activeClient %p", c, activeClient)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("storeClient blocked behind slowWorker.conn dial")
	}

	// Close must also complete immediately without waiting for slowWorker's dial.
	closeDone := make(chan error, 1)
	go func() { closeDone <- b.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close() = %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Close() blocked behind slowWorker.conn dial")
	}
}

type writeNotifyConn struct {
	net.Conn
	once    sync.Once
	entered chan struct{}
}

func (c *writeNotifyConn) Write(p []byte) (int, error) {
	c.once.Do(func() { close(c.entered) })
	return c.Conn.Write(p)
}

func TestPaneTtyCloseFlushesInFlightWrite(t *testing.T) {
	proxy, owner := net.Pipe()
	defer proxy.Close()

	writeEntered := make(chan struct{})
	term := panes.NewTTY(&writeNotifyConn{Conn: owner, entered: writeEntered}, panes.Size{Cols: 80, Rows: 24})

	payload := "\x1b[?1049l\x1b[?25h"
	if n, err := term.Write([]byte(payload)); err != nil || n != len(payload) {
		t.Fatalf("Write = (%d, %v), want (%d, nil)", n, err, len(payload))
	}

	// Wait until writeLoop has popped outBuf and entered conn.Write on the
	// unbuffered net.Pipe; outBuf is now empty while the write is still in flight.
	select {
	case <-writeEntered:
	case <-time.After(time.Second):
		t.Fatal("writeLoop did not start conn.Write")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- term.Close() }()

	// Close must wait for the in-flight write rather than closing conn immediately.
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

func TestRemoteWorkerPublishCloseRaceNeverLeaksClient(t *testing.T) {
	for i := range 150 {
		var mu sync.Mutex
		var created []*control.Client
		var peers []net.Conn
		newClient := func() *control.Client {
			serverSide, clientSide := net.Pipe()
			c := control.NewClient(clientSide)
			mu.Lock()
			created = append(created, c)
			peers = append(peers, serverSide)
			mu.Unlock()
			return c
		}

		b := &backend.RemoteBackend{
			Config:  &appconfig.Config{Launch: appconfig.Settings{Model: "anthropic/claude-sonnet-4"}},
			Workers: map[string]*backend.RemoteWorker{},
			ReachFn: func(context.Context, control.Bootstrap) (*control.Reached, error) {
				return &control.Reached{Client: newClient()}, nil
			},
			RejoinFn: func(context.Context, control.Bootstrap) (*control.Client, error) {
				return newClient(), nil
			},
		}
		w := &backend.RemoteWorker{Backend: b}
		if i%3 == 1 {
			// Exercise the conn() rejoin branch as well as reach().
			w.EverConnected.Store(true)
		}
		b.Workers["k"] = w

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			if i%3 == 2 {
				_, _ = w.Reconnect(context.Background())
			} else {
				_, _ = w.Conn(context.Background())
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = b.Close()
		}()
		close(start)
		wg.Wait()

		if leaked := w.Client.Load(); leaked != nil {
			t.Fatalf("iter %d: worker retained non-nil client after Close()", i)
		}
		mu.Lock()
		clients := append([]*control.Client(nil), created...)
		peerConns := append([]net.Conn(nil), peers...)
		mu.Unlock()
		for j, c := range clients {
			select {
			case <-c.Done():
			case <-time.After(time.Second):
				for _, p := range peerConns {
					_ = p.Close()
				}
				t.Fatalf("iter %d client %d: leaked open client after concurrent publish/close", i, j)
			}
		}
		for _, p := range peerConns {
			_ = p.Close()
		}
	}
}
