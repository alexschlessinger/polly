package tui

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/headlessscreen"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/panes"
	"github.com/alexschlessinger/pollytool/swarm"
	ui "github.com/metaspartan/gotui/v5"
)

type closeOrderHost struct {
	*fakePanes
	mu           sync.Mutex
	events       []string
	floatStarted chan struct{}
	floatRelease chan struct{}
	tileStarted  chan struct{}
	tileRelease  chan struct{}
}

func (h *closeOrderHost) Close(ctx context.Context, id string) error {
	h.mu.Lock()
	h.events = append(h.events, "close:"+id)
	h.mu.Unlock()
	return h.fakePanes.Close(ctx, id)
}

func (h *closeOrderHost) CloseHost() error {
	h.mu.Lock()
	h.events = append(h.events, "close-host")
	h.mu.Unlock()
	return nil
}

func (h *closeOrderHost) Float(ctx context.Context, argv []string, label string, spot [4]float64) (string, error) {
	if h.floatStarted != nil {
		close(h.floatStarted)
		<-h.floatRelease
	}
	return h.fakePanes.Float(ctx, argv, label, spot)
}

func (h *closeOrderHost) Tile(ctx context.Context, label string, argvs [][]string) ([]string, error) {
	if h.tileStarted != nil {
		close(h.tileStarted)
		<-h.tileRelease
	}
	return h.fakePanes.Tile(ctx, label, argvs)
}

func TestClosingWorkspaceClosesOwnedSurfaces(t *testing.T) {
	withDisplayTTY(t)
	screen, err := headlessscreen.New(140, 40)
	if err != nil {
		t.Fatal(err)
	}
	prevScreen := ui.DefaultBackend.Screen
	ui.DefaultBackend.Screen = screen
	t.Cleanup(func() {
		ui.DefaultBackend.Screen = prevScreen
		screen.Fini()
	})

	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "first", "second")
	r.setupWidgets()
	host := &closeOrderHost{fakePanes: hostPanes(t, r)}
	r.panes.opener = host
	r.panes.block = "polly-block"

	// Give the second workspace running agents for /wall and a checklist for Todo.
	second := r.tabs[1]
	if second.state != nil && second.state.Swarm != nil {
		_ = second.state.Swarm.Close()
		second.state.Swarm = nil
	}
	second.swarmRefreshAt = time.Now().Add(time.Hour)
	second.swarmSnapshot = &swarm.State{
		Members: map[string]*swarm.Member{
			"m1": {ID: "m1", Name: "Worker", Label: "Worker", Execution: "m1", Task: "m1"},
		},
		Executions: map[string]*swarm.Execution{
			"m1": {ID: "m1", Member: "m1", Status: "running"},
		},
		Tasks: map[string]*swarm.Task{
			"m1": {ID: "m1", Owner: "m1", Status: "running", Execution: "m1"},
		},
	}
	plan, todos := progressFixture()
	r.model.setPlanProgress(plan, todos)

	// Open Todo, Context, View, Wall, and a pending host Ask on the second workspace.
	r.model.mu.Lock()
	r.OpenTodoPanel()
	r.OpenContextPopover()
	r.model.mu.Unlock()
	todo, _ := floatScreen(t, r, floatChecklist, 44, 10)
	ctxPane, _ := floatScreen(t, r, floatContext, 50, 30)
	view, _ := openTestPane(t, r, host.fakePanes)
	openTestWall(t, r, host.fakePanes)
	wallID := r.panes.wall.panes[0].blockID

	askCanceled := make(chan struct{})
	host.setAnswer(func(ctx context.Context, _ panes.Question) (panes.Answer, error) {
		<-ctx.Done()
		close(askCanceled)
		return panes.Answer{}, ctx.Err()
	})
	r.model.mu.Lock()
	if !r.PickCommandInHost() {
		r.model.mu.Unlock()
		t.Fatal("PickCommandInHost did not open host ask")
	}
	r.model.mu.Unlock()
	if r.panes.asked == nil || r.panes.asked.owner != second {
		t.Fatalf("asked owner = %v, want second tab", r.panes.asked)
	}

	todoID, ctxID, viewID := todo.blockID, ctxPane.blockID, view.blockID

	// Closing the second workspace closes every surface it owned.
	r.runTabCommand("/close")
	if r.panes.floatOf(floatChecklist) != nil || r.panes.floatOf(floatContext) != nil || r.panes.panelOf(floatView) != nil {
		t.Fatalf("companion panels survived /close: todo=%v ctx=%v view=%v",
			r.panes.floatOf(floatChecklist) != nil, r.panes.floatOf(floatContext) != nil, r.panes.panelOf(floatView) != nil)
	}
	if r.panes.wall != nil {
		t.Fatal("wall survived /close")
	}
	if r.panes.asked != nil {
		t.Fatal("host ask survived /close")
	}
	select {
	case <-askCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("host ask context was not canceled on /close")
	}
	for _, id := range []string{todoID, ctxID, viewID, wallID} {
		host.waitClosed(t, id)
	}
}

func TestClosingWorkspaceClosesOwnScreenPanels(t *testing.T) {
	withDisplayTTY(t)
	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "first", "second")
	r.setupWidgets()
	plan, todos := progressFixture()
	r.model.setPlanProgress(plan, todos)

	r.model.mu.Lock()
	r.OpenTodoPanel()
	r.OpenContextPopover()
	r.model.mu.Unlock()
	if r.panes.modalPanelCount() != 2 {
		t.Fatalf("own panels = %d, want 2", r.panes.modalPanelCount())
	}

	r.runTabCommand("/close")
	if r.panes.modalPanelCount() != 0 {
		t.Fatalf("own-screen panels survived /close: %d", r.panes.modalPanelCount())
	}
}

func TestClosingLastWorkspaceClosesReplacedSurfaces(t *testing.T) {
	withDisplayTTY(t)
	screen, err := headlessscreen.New(140, 40)
	if err != nil {
		t.Fatal(err)
	}
	prevScreen := ui.DefaultBackend.Screen
	ui.DefaultBackend.Screen = screen
	t.Cleanup(func() {
		ui.DefaultBackend.Screen = prevScreen
		screen.Fini()
	})

	store := testOpenMemoryStore(t, nil)
	r := newTabTestREPL(t, store, "only")
	r.setupWidgets()
	host := &closeOrderHost{fakePanes: hostPanes(t, r)}
	r.panes.opener = host

	plan, todos := progressFixture()
	r.model.setPlanProgress(plan, todos)
	r.model.mu.Lock()
	r.OpenTodoPanel()
	r.model.mu.Unlock()
	todo, _ := floatScreen(t, r, floatChecklist, 44, 10)
	view, _ := openTestPane(t, r, host.fakePanes)
	todoID, viewID := todo.blockID, view.blockID

	r.runTabCommand("/close")
	if r.opening == "" {
		t.Fatal("closing the last workspace did not open a replacement")
	}
	r.finishOpen(<-r.openDone)
	if r.panes.floatOf(floatChecklist) != nil || r.panes.panelOf(floatView) != nil {
		t.Fatal("replaced workspace panels survived finishOpen")
	}
	host.waitClosed(t, todoID)
	host.waitClosed(t, viewID)
}

func TestClosePanesClosesConnectedAndUnconnectedBlocksBeforeCloseHost(t *testing.T) {
	r, fake, _ := paneTestREPL(t)
	host := &closeOrderHost{fakePanes: fake}
	r.panes.opener = host

	plan, todos := progressFixture()
	r.model.setPlanProgress(plan, todos)
	r.model.mu.Lock()
	r.OpenTodoPanel() // connected
	r.OpenContextPopover()
	r.model.mu.Unlock()

	// Todo connects; Context remains unconnected with a blockID.
	todo, _ := floatScreen(t, r, floatChecklist, 44, 10)
	ctxPane := r.panes.floatOf(floatContext)
	pumpUI(t, r, func() bool { return ctxPane.blockID != "" })
	openTestWall(t, r, fake)
	todoID, ctxID, wallID := todo.blockID, ctxPane.blockID, r.panes.wall.panes[0].blockID

	r.closePanes()

	host.mu.Lock()
	events := slices.Clone(host.events)
	host.mu.Unlock()
	hostIdx := slices.Index(events, "close-host")
	if hostIdx < 0 {
		t.Fatalf("CloseHost was not called: %v", events)
	}
	for _, id := range []string{todoID, ctxID, wallID} {
		idx := slices.Index(events, "close:"+id)
		if idx < 0 || idx > hostIdx {
			t.Fatalf("close:%s (idx=%d) did not happen before close-host (idx=%d): %v", id, idx, hostIdx, events)
		}
	}
}

func TestClosePanesClosesInFlightOpenBeforeCloseHost(t *testing.T) {
	r, fake, _ := paneTestREPL(t)
	host := &closeOrderHost{
		fakePanes:    fake,
		floatStarted: make(chan struct{}),
		floatRelease: make(chan struct{}),
	}
	r.panes.opener = host

	plan, todos := progressFixture()
	r.model.setPlanProgress(plan, todos)
	r.model.mu.Lock()
	r.OpenTodoPanel()
	r.model.mu.Unlock()
	<-host.floatStarted

	done := make(chan struct{})
	go func() {
		r.closePanes()
		close(done)
	}()
	// Release the in-flight Float RPC after closePanes has begun.
	time.Sleep(15 * time.Millisecond)
	close(host.floatRelease)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("closePanes did not finish")
	}

	host.mu.Lock()
	events := slices.Clone(host.events)
	host.mu.Unlock()
	hostIdx := slices.Index(events, "close-host")
	closeIdx := slices.Index(events, "close:pane-1")
	if hostIdx < 0 || closeIdx < 0 || closeIdx > hostIdx {
		t.Fatalf("in-flight pane-1 was not closed before close-host: %v", events)
	}
}

func TestHostLostPaneDoesNotSendCloseRPC(t *testing.T) {
	r, fake, _ := paneTestREPL(t)
	openTestWall(t, r, fake)
	wallPane := r.panes.wall.panes[0]
	wallID := wallPane.blockID
	if !r.handlePaneEvent(paneEvent{pane: wallPane, lost: true}) {
		t.Fatal("lost wall pane did not report change")
	}
	r.work.wg.Wait()
	fake.mu.Lock()
	closedWall := slices.Contains(fake.closed, wallID)
	fake.mu.Unlock()
	if closedWall {
		t.Fatalf("lost wall pane sent redundant Close RPC for %s", wallID)
	}

	plan, todos := progressFixture()
	r.model.setPlanProgress(plan, todos)
	r.model.mu.Lock()
	r.OpenTodoPanel()
	r.model.mu.Unlock()
	todo, _ := floatScreen(t, r, floatChecklist, 44, 10)
	todoID := todo.blockID
	if !r.handlePaneEvent(paneEvent{pane: todo, lost: true}) {
		t.Fatal("lost float pane did not report change")
	}
	r.work.wg.Wait()
	fake.mu.Lock()
	closedTodo := slices.Contains(fake.closed, todoID)
	fake.mu.Unlock()
	if closedTodo {
		t.Fatalf("lost float pane sent redundant Close RPC for %s", todoID)
	}
}

func TestClosePanesExitsLoopWhenEventsClose(t *testing.T) {
	prev := ui.DefaultBackend.Screen
	defer func() { ui.DefaultBackend.Screen = prev }()

	r := newManagedREPL(&appconfig.Config{}, "ctx", 0, 0)
	host := &closeOrderHost{fakePanes: hostPanes(t, r)}
	r.panes.opener = host

	p := newSatellitePane("tok-events-close")
	p.kind = floatChecklist
	p.blockID = "pane-events-close"
	p.panel = &floatPanel{kind: floatChecklist, modal: &replModal{}, owner: r.model, page: newModalParagraph()}
	r.panes.setPanel(floatChecklist, p)

	r.headless = &HeadlessRun{
		Width:  80,
		height: 24,
		keys:   make(chan ui.Event),
		steps:  []headlessStep{{line: 1, kind: "sleep", duration: 10 * time.Second}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- r.Run(ctx, nil)
	}()
	// Wait until Run has entered the event loop, then close events.
	time.Sleep(20 * time.Millisecond)
	close(r.headless.keys)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned error on events close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit when events channel closed")
	}
	host.mu.Lock()
	events := slices.Clone(host.events)
	host.mu.Unlock()
	if !slices.Contains(events, "close:pane-events-close") || !slices.Contains(events, "close-host") {
		t.Fatalf("closing events did not tear down host panes: %v", events)
	}
}
