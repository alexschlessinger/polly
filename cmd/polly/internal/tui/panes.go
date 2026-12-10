package tui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"image"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/panes"
	"github.com/alexschlessinger/pollytool/internal/scratch"
	"github.com/gdamore/tcell/v3"
	ui "github.com/metaspartan/gotui/v5"
)

// Panes. Inside Rex, tmux, or Zellij, the inspected view opens in a host pane
// instead of the frame polly paints beside the conversation: polly asks the
// host for a window floating over its tab (see repl_pane_float.go) running
// `polly pane`, which relays that terminal back here (see internal/panes),
// and the event loop paints it as a second screen. The pane has no state of
// its own. It is one more place the view's surface can be (see
// repl_inspector_frame.go), so it shows what this process knows, live, and
// its keys and clicks reach the same handlers the frame's do.
//
// One pane exists at a time and it follows the visible workspace: it is open
// exactly while that workspace's view is. The event loop owns every field
// below except the token the listener checks.

type panelState int

const (
	panelOpening panelState = iota
	panelHosted
	panelOwn
)

func (s panelState) String() string {
	switch s {
	case panelOpening:
		return "opening"
	case panelHosted:
		return "hosted"
	case panelOwn:
		return "own"
	default:
		return "unknown"
	}
}

type paneHost struct {
	// opener is set by an interactive Run inside Rex, tmux, or Zellij; without
	// one, panels and tabs stay on polly's own screen.
	opener panes.Opener
	// Per-capability degradation flags: a failure in one area (such as /wall
	// or opening a tab) leaves the host's other capabilities intact.
	tabless   bool
	wallless  bool
	dockless  bool
	floatless bool
	listless  bool

	listener net.Listener
	socket   string
	// block is the terminal polly itself runs in, and store the session
	// database it reads: what another polly is told, and asked about.
	block, store string
	// panels holds the open companion panels (Todo, View, Context) keyed by
	// floatKind; wall holds the panes of the agent wall, each with a view of
	// its own (see wall.go). focused is the own-screen panel that currently owns
	// keyboard focus, distinct from blocking modals in r.model.modal.
	panels  map[floatKind]*satellitePane
	wall    *paneWall
	focused *satellitePane
	events  chan paneEvent
	// trace records the last 32 companion-panel lifecycle transitions for
	// diagnosing host/proxy desyncs.
	trace    [32]string
	tracePos int
	// titled is what polly last named its tab, and titling is set while the
	// host is being asked to.
	titled  string
	titling bool
	// asked is the question the host is showing for polly, askRetryAt defers
	// repeated IPC probes when the host's ask action is not installed, and
	// behindTold is set once the user has read why the host leaves new tabs
	// behind.
	asked         *hostAsk
	askRetryAt    time.Time
	askLaterUntil time.Time
	behindTold    bool
	// arranging is set while the host is moving floating windows, reflow when
	// polly's own pane changed size, and footerRows tracks the live composer +
	// status height so external floating windows stay above multi-line prompts
	// and docked forms.
	arranging, reflow bool
	footerRows        int
	// keysFor is the panel whose window, opened again by Alt-P, takes the
	// keys when its terminal connects, if that is before keysUntil.
	keysFor   floatKind
	keysUntil time.Time
	// arrangeFails counts the moves the host has failed in a row, and
	// arrangeAfter is when it may be asked again (see syncFloatLayout).
	arrangeFails int
	arrangeAfter time.Time
	// docks are the panels the user keeps docked (see repl_pane_dock.go);
	// locating is set while the host is asked where the windows are, and
	// relocate when it has to be asked again.
	docks              map[floatKind]bool
	locating, relocate bool
	// own is where the last frame put the windows of polly's own screen (see
	// repl_pane_own.go).
	own ownLayout
	// waking is the timer that brings a waiting question to the host when it
	// is due, and wakingAt is when that timer is scheduled to fire.
	waking   *time.Timer
	wakingAt time.Time

	// awaited holds the tokens of the relayed panes whose proxies have yet to
	// connect, and execs the commands other panes are waiting to become, by
	// token. The listener's goroutines read both.
	mu            sync.Mutex
	awaited       map[string]bool
	execs         map[string]pendingExec
	opCtx         context.Context
	opCancel      context.CancelFunc
	closing       bool
	pendingBlocks map[string]bool
	inFlight      sync.WaitGroup
}

const closePanesTimeout = 2 * time.Second

type pendingExec struct {
	exec  panes.Exec
	timer *time.Timer
}

// windows returns the host's floating/docked window capability, if any.
func (h *paneHost) windows() (panes.WindowHost, bool) {
	if h.opener == nil {
		return nil, false
	}
	w, ok := h.opener.(panes.WindowHost)
	return w, ok
}

// wallOpener returns the host's agent-wall capability when available.
func (h *paneHost) wallOpener() (panes.WallHost, bool) {
	if h.opener == nil || h.wallless {
		return nil, false
	}
	w, ok := h.opener.(panes.WallHost)
	return w, ok
}

// prompts returns the host's command-palette prompt capability when available.
func (h *paneHost) prompts() (panes.PromptHost, bool) {
	if h.opener == nil || h.listless {
		return nil, false
	}
	p, ok := h.opener.(panes.PromptHost)
	return p, ok
}

func (h *paneHost) setPanel(kind floatKind, p *satellitePane) {
	if h.panels == nil {
		h.panels = make(map[floatKind]*satellitePane)
	}
	h.panels[kind] = p
}

func (h *paneHost) deletePanel(kind floatKind) {
	delete(h.panels, kind)
}

func (h *paneHost) noteTrace(kind floatKind, event string) {
	label := fmt.Sprintf("kind=%d", kind)
	if spec, ok := panelSpecs[kind]; ok {
		label = spec.name
	}
	h.trace[h.tracePos%len(h.trace)] = label + ": " + event
	h.tracePos++
}

func (h *paneHost) traceLines() []string {
	n := min(h.tracePos, len(h.trace))
	out := make([]string, 0, n)
	start := 0
	if h.tracePos > len(h.trace) {
		start = h.tracePos % len(h.trace)
	}
	for i := range n {
		out = append(out, h.trace[(start+i)%len(h.trace)])
	}
	return out
}

func (h *paneHost) modalPanels() []*satellitePane {
	var out []*satellitePane
	for _, kind := range panelOrder {
		if kind == floatView {
			continue
		}
		if p := h.panelOf(kind); p != nil {
			out = append(out, p)
		}
	}
	return out
}

func (h *paneHost) modalPanelCount() int {
	n := 0
	for _, kind := range panelOrder {
		if kind != floatView && h.panelOf(kind) != nil {
			n++
		}
	}
	return n
}

// satellitePane is an open pane: screen is nil until its proxy connects.
type satellitePane struct {
	token        string
	blockID      string
	done         chan struct{}
	connectTimer *time.Timer
	native       tcell.Screen
	screen       tcell.Screen
	painter      framePainter
	// pointer, hover and marked are the pane's own: the main screen's pointer
	// is never over it.
	pointer      image.Point
	pointerKnown bool
	hover        hoverTarget
	marked       []image.Point

	// A pane of the wall shows a view of its own rather than the visible
	// workspace's: view is its navigation, surface where it paints, drag its
	// scrollbar's, and member the agent it was opened for.
	view    *sessionWorkspace
	surface viewSurface
	drag    scrollDragState
	member  string
	// panel is set on Todo and Context companion panels.
	kind  floatKind
	state panelState
	panel *floatPanel
	// A panel's window asks for the room in want. Floating, polly last put
	// it at spot over its own pane. It is loose once the user has moved it,
	// and docked while it is a pane of the tab: theirs to place either way.
	want          floatWant
	spot          [4]float64
	loose, docked bool
	// rect, closeAt, pinAt are used when state == panelOwn (drawn on polly's
	// own screen): rect is where the last frame put it, closeAt the mark that
	// closes it, and pinAt the word that docks it or floats it.
	rect, closeAt, pinAt image.Rectangle
}

func newSatellitePane(token string) *satellitePane {
	return &satellitePane{token: token, done: make(chan struct{})}
}

func (p *satellitePane) isOwn() bool {
	return p != nil && p.state == panelOwn
}

// paneLayer paints the view's surface and its scrollbar thumb, which the
// frame's chrome layer paints when the view is framed.
type paneLayer struct {
	ui.Drawable
	surface *viewSurface
}

func (l *paneLayer) Draw(buf *ui.Buffer) {
	l.Drawable.Draw(buf)
	l.surface.scrollbar.draw(buf)
}

// paneEvent is one event from a pane's terminal; lost reports that the
// terminal is gone.
type paneEvent struct {
	pane *satellitePane
	ev   ui.Event
	lost bool
}

// startPanes arms pane support for an interactive run inside a host: tmux or
// Zellij, whose pane polly's terminal is even when they run inside Rex
// themselves, or else Rex. The environment names every host around polly,
// one inside another, and only the innermost has polly's terminal: tmux says
// which terminal its pane is, so a tmux whose pane is not polly's own is
// around another host, and is passed over.
//
// Subprocess probes for tmux and Zellij run off the startup path so the first
// frame renders immediately; once a host answers, it is installed on the event
// loop.
func (r *managedREPL) startPanes() {
	h := &r.panes
	// Which panels the user keeps docked holds on polly's own screen too.
	h.docks = loadDockedPanels()
	if !panes.ProxySupported || r.headless != nil {
		return
	}
	tmuxPane, tmuxServer := os.Getenv("TMUX_PANE"), os.Getenv("TMUX")
	zellijPane, zellijSession := os.Getenv("ZELLIJ_PANE_ID"), os.Getenv("ZELLIJ_SESSION_NAME")
	rexAnchor := os.Getenv("REX_BLOCK")
	needsProbe := (tmuxPane != "" && tmuxServer != "") || (zellijPane != "" && zellijSession != "")
	if !needsProbe {
		if rexAnchor == "" {
			return
		}
		r.installPaneHost(panes.NewRex(rexAnchor), rexAnchor, false)
		return
	}
	r.background(func() {
		ctx, cancel := context.WithTimeout(r.work.ctx, panes.HelloTimeout)
		defer cancel()
		opener, block, floatless := panes.Probe(ctx, tmuxPane, tmuxServer, zellijPane, zellijSession, rexAnchor)
		if opener == nil {
			return
		}
		r.postUI(r.work.ctx, func() {
			if r.quitting || r.panes.opener != nil {
				return
			}
			r.installPaneHost(opener, block, floatless)
		})
	})
}

func (r *managedREPL) installPaneHost(opener panes.Opener, block string, floatless bool) {
	h := &r.panes
	h.opener, h.block = opener, block
	h.floatless = floatless
	h.store, _ = engine.DefaultStorePath()
	// Listening from the start lets another polly find the sessions open
	// here (see pane_peers.go). Panes are still tried without it.
	_ = r.listenPanes()
}

// closeWorkspaceSurfaces closes companion panels, the view pane, the agent
// wall, and any host prompt owned by the workspace being closed.
func (r *managedREPL) closeWorkspaceSurfaces(root *replTab, closed []*replTab, hadScreen bool) {
	closedTabs := make(map[*replTab]bool, len(closed))
	closedModels := make(map[*replModel]bool, len(closed))
	for _, tab := range closed {
		if tab == nil {
			continue
		}
		closedTabs[tab] = true
		if tab.model != nil {
			closedModels[tab.model] = true
		}
	}
	for _, p := range r.panes.modalPanels() {
		if p.panel != nil && closedModels[p.panel.owner] {
			r.closePanel(p.kind)
		}
	}
	if hadScreen && r.panes.panelOf(floatView) != nil {
		r.closePanel(floatView)
		r.syncViewSurface()
	}
	if r.panes.wall != nil && (r.panes.wall.owner == root || closedTabs[r.panes.wall.owner]) {
		r.closeWall()
	}
	if ask := r.panes.asked; ask != nil {
		shouldCancel := closedTabs[ask.owner]
		if !shouldCancel {
			switch v := ask.about.(type) {
			case approvalAsk:
				shouldCancel = closedModels[v.model]
			case questionAsk:
				shouldCancel = closedModels[v.model]
			}
		}
		if shouldCancel {
			ask.cancel()
			r.panes.asked = nil
		}
	}
}

func (r *managedREPL) beginPaneOp() (context.Context, context.CancelFunc, bool) {
	h := &r.panes
	h.mu.Lock()
	if h.closing {
		h.mu.Unlock()
		return nil, nil, false
	}
	if h.opCtx == nil {
		h.opCtx, h.opCancel = context.WithCancel(context.Background())
	}
	h.inFlight.Add(1)
	parent := h.opCtx
	h.mu.Unlock()

	ctx, cancel := context.WithTimeout(parent, panes.OpenTimeout)
	var stopWork func() bool
	if r.work != nil {
		stopWork = context.AfterFunc(r.work.ctx, cancel)
	}
	cleanup := func() {
		if stopWork != nil {
			stopWork()
		}
		cancel()
	}
	return ctx, cleanup, true
}

func (h *paneHost) notePendingBlock(ids ...string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closing {
		return false
	}
	if h.pendingBlocks == nil {
		h.pendingBlocks = map[string]bool{}
	}
	for _, id := range ids {
		if id != "" {
			h.pendingBlocks[id] = true
		}
	}
	return true
}

func (h *paneHost) unnotePendingBlock(ids ...string) {
	h.mu.Lock()
	for _, id := range ids {
		delete(h.pendingBlocks, id)
	}
	h.mu.Unlock()
}

// closePanes ends the panels, wall, and listener as the run ends.
func (r *managedREPL) closePanes() {
	h := &r.panes
	h.mu.Lock()
	if h.opCtx == nil {
		h.opCtx, h.opCancel = context.WithCancel(context.Background())
	}
	h.closing = true
	opCancel := h.opCancel
	for _, entry := range h.execs {
		if entry.timer != nil {
			entry.timer.Stop()
		}
	}
	h.execs = nil
	h.mu.Unlock()
	opCancel()

	var ids []string
	for _, kind := range panelOrder {
		if p := h.panelOf(kind); p != nil && p.blockID != "" {
			ids = append(ids, p.blockID)
			p.blockID = ""
		}
	}
	if h.wall != nil {
		for _, p := range h.wall.panes {
			if p.blockID != "" {
				ids = append(ids, p.blockID)
				p.blockID = ""
			}
		}
	}

	r.closePanels()
	r.closeWall()
	if h.asked != nil {
		h.asked.cancel()
		h.asked = nil
	}
	if timer := h.waking; timer != nil {
		timer.Stop()
		h.waking = nil
		h.wakingAt = time.Time{}
	}
	if h.listener != nil {
		_ = h.listener.Close()
		h.listener = nil
	}

	opener := h.opener
	if opener != nil {
		ctx, cancel := context.WithTimeout(context.Background(), closePanesTimeout)
		var closeWG sync.WaitGroup
		for _, id := range ids {
			closeWG.Add(1)
			go func(id string) {
				defer closeWG.Done()
				_ = opener.Close(ctx, id)
			}(id)
		}
		done := make(chan struct{})
		go func() {
			h.inFlight.Wait()
			h.mu.Lock()
			var pending []string
			for id := range h.pendingBlocks {
				pending = append(pending, id)
			}
			h.pendingBlocks = nil
			h.mu.Unlock()
			for _, id := range pending {
				closeWG.Add(1)
				go func(id string) {
					defer closeWG.Done()
					_ = opener.Close(ctx, id)
				}(id)
			}
			closeWG.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
		}
		cancel()
		r.untitlePane()
		if closer, ok := opener.(interface{ CloseHost() error }); ok {
			_ = closer.CloseHost()
		}
		h.opener = nil
	} else {
		r.untitlePane()
	}
}

// await admits the proxy of the pane token names, once.
func (h *paneHost) await(token string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.awaited == nil {
		h.awaited = map[string]bool{}
	}
	h.awaited[token] = true
}

func (h *paneHost) forget(token string) {
	h.mu.Lock()
	delete(h.awaited, token)
	h.mu.Unlock()
}

// byToken finds the open pane token names.
func (h *paneHost) byToken(token string) *satellitePane {
	for _, kind := range panelOrder {
		if p := h.panelOf(kind); p != nil && p.token == token {
			return p
		}
	}
	if h.wall != nil {
		for _, p := range h.wall.panes {
			if p.token == token {
				return p
			}
		}
	}
	return nil
}

// has reports whether p is still open.
func (h *paneHost) has(p *satellitePane) bool {
	return p != nil && h.byToken(p.token) == p
}

func (h *paneHost) setExec(token string, x panes.Exec) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.execs == nil {
		h.execs = map[string]pendingExec{}
	}
	if old, ok := h.execs[token]; ok && old.timer != nil {
		old.timer.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(panes.ExecTimeout, func() {
		h.mu.Lock()
		if cur, ok := h.execs[token]; ok && cur.timer == timer {
			delete(h.execs, token)
		}
		h.mu.Unlock()
	})
	h.execs[token] = pendingExec{exec: x, timer: timer}
}

// takeExec spends the command waiting under token: one pane becomes it.
func (h *paneHost) takeExec(token string) (panes.Exec, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry, ok := h.execs[token]
	if ok {
		if entry.timer != nil {
			entry.timer.Stop()
		}
		delete(h.execs, token)
	}
	return entry.exec, ok
}

// claim reports whether token names a pane awaiting its proxy, and spends
// it: one connection per pane.
func (h *paneHost) claim(token string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for awaited := range h.awaited {
		if subtle.ConstantTimeCompare([]byte(awaited), []byte(token)) == 1 {
			delete(h.awaited, awaited)
			return true
		}
	}
	return false
}

// listen opens the socket pane proxies connect to. It sits in the scratch
// root, which only this user can enter and no sandboxed command can reach.
func (r *managedREPL) listenPanes() error {
	h := &r.panes
	if h.listener != nil {
		return nil
	}
	root, err := scratch.EnsureRoot()
	if err != nil {
		return err
	}
	socket := filepath.Join(root, fmt.Sprintf("pane-%d.sock", os.Getpid()))
	// A polly that was killed leaves its socket behind, perhaps under this
	// pid. Remove our own stale path immediately; sweep other stale sockets
	// off the event loop so dialing dead peers never delays startup.
	_ = os.Remove(socket)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	// The root already keeps other users out; the socket need not rely on it.
	_ = os.Chmod(socket, 0600)
	h.listener, h.socket = listener, socket
	if r.work != nil {
		r.background(func() {
			panes.SweepStaleSockets(r.work.ctx, root, socket)
		})
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go r.greetPane(conn)
		}
	}()
	return nil
}

func paneScreenOptions(term string) []tcell.TerminfoScreenOption {
	opts := []tcell.TerminfoScreenOption{tcell.OptSanitizeContent(true)}
	if term != "" {
		opts = append(opts, tcell.OptTerm(term))
	}
	return opts
}

// greetPane turns a proxy's connection into a screen off the event loop,
// since starting one waits on the terminal's answers, and hands it over.
func (r *managedREPL) greetPane(conn net.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(panes.HelloTimeout))
	kind, payload, err := panes.ReadFrame(conn)
	_ = conn.SetReadDeadline(time.Time{})
	if err == nil && kind == panes.FrameWho {
		r.answerWho(conn, payload)
		return
	}
	if err == nil && kind == panes.FrameActivate {
		r.handleActivatePeer(conn, payload)
		return
	}
	size, ok := panes.DecodeSize(payload)
	if err != nil || kind != panes.FrameHello || !ok {
		_ = conn.Close()
		return
	}
	token, term, _ := strings.Cut(string(payload[panes.SizeBytes:]), "\x00")
	_ = conn.SetWriteDeadline(time.Now().Add(panes.WriteTimeout))
	if x, ok := r.panes.takeExec(token); ok {
		if data, err := json.Marshal(x); err == nil {
			_, _ = conn.Write(append([]byte{panes.ModeExec}, data...))
		}
		_ = conn.Close()
		return
	}
	if !r.panes.claim(token) {
		_ = conn.Close()
		return
	}
	if _, err := conn.Write([]byte{panes.ModeRelay}); err != nil {
		_ = conn.Close()
		return
	}
	ptty := panes.NewTTY(conn, size)
	screen, err := tcell.NewTerminfoScreenFromTty(ptty, paneScreenOptions(term)...)
	if err == nil {
		if err = screen.Init(); err != nil {
			screen = nil
		}
	}
	if err != nil {
		_ = ptty.Close()
	}
	if !r.postUI(r.work.ctx, func() { r.attachPane(token, screen, err) }) && screen != nil {
		screen.Fini()
	}
}

func (r *managedREPL) attachPane(token string, screen tcell.Screen, err error) {
	p := r.panes.byToken(token)
	if p == nil {
		if screen != nil {
			screen.Fini()
		}
		return
	}
	if p.connectTimer != nil {
		p.connectTimer.Stop()
		p.connectTimer = nil
	}
	if err != nil {
		if p.view != nil {
			r.dropWallPane(p)
		} else {
			r.failPanel(p, err)
		}
		return
	}
	// Motion reports carry hover and scrollbar drags, as on the main screen;
	// bracketed paste keeps pasted keys, URLs, and titles from submitting.
	screen.EnableMouse(tcell.MouseButtonEvents | tcell.MouseMotionEvents)
	screen.EnablePaste()
	p.native = screen
	p.screen = themedScreen{p.painter.track(screen)}
	if p.view == nil {
		p.state = panelHosted
		r.panes.noteTrace(p.kind, "attached")
	}
	if p == r.panes.panelOf(floatView) {
		r.syncViewSurface()
	}
	if h := &r.panes; p.view == nil && p.kind == h.keysFor && time.Now().Before(h.keysUntil) {
		// Alt-P closed the window that had the keys to open this one.
		h.keysUntil = time.Time{}
		r.focusPanel(p)
	}
	go func() {
		var held tcell.ButtonMask
		for ev := range screen.EventQ() {
			out := paneEvent{pane: p}
			if _, failed := ev.(*tcell.EventError); failed {
				out.lost = true
			} else if converted, ok := convertTcellEvent(ev); ok {
				if mouse, isMouse := ev.(*tcell.EventMouse); isMouse {
					converted = markMouseDrag(&held, mouse, converted)
				}
				out.ev = converted
			} else {
				continue
			}
			select {
			case r.panes.events <- out:
			case <-p.done:
				return
			}
		}
	}()
}

// launch asks the host for a terminal at place that becomes the command x,
// and reports the outcome to done on the event loop: the command is running
// when the error is nil or panes.IsBehind. False means there is no host to
// ask, and done never runs: the caller does without one.
func (r *managedREPL) launch(x panes.Exec, place panes.Place, label string, done func(error)) bool {
	h := &r.panes
	if h.opener == nil || place == panes.PlaceTab && h.tabless {
		return false
	}
	token, err := newPaneToken()
	var argv []string
	if err == nil {
		argv, err = r.paneProxyArgv(token)
	}
	if err != nil {
		return false
	}
	h.setExec(token, x)
	opener := h.opener
	if !r.background(func() {
		ctx, cancel := context.WithTimeout(r.work.ctx, panes.OpenTimeout)
		defer cancel()
		_, err := opener.Open(ctx, argv, place, label)
		if err != nil && !panes.IsBehind(err) {
			h.takeExec(token)
		}
		r.postUI(r.work.ctx, func() { done(err) })
	}) {
		h.takeExec(token)
		return false
	}
	return true
}

// syncViewSurface updates r.viewDetached and r.surface for the hosted view
// panel.
func (r *managedREPL) syncViewSurface() {
	h := &r.panes
	p := h.panelOf(floatView)
	if detached := p != nil && p.screen != nil; detached != r.viewDetached {
		r.viewDetached = detached
		// The frame's placement, hitboxes and focus mean nothing on the other
		// screen, and the other screen's mean nothing in the frame.
		r.surface.place(image.Rectangle{}, image.Rectangle{})
		r.surface.buttons, r.surface.scrollbar, r.scrollDrag = nil, scrollbar{}, scrollDragState{}
		if len(r.tabs) > 0 {
			r.workspace().inspector.focused = false
		}
	}
	if p != nil && p.screen != nil {
		// Placed before the view is projected, so it wraps for this size.
		r.surface.fill(p.screen)
	}
}

// fill places the surface on the whole of a pane's screen, less a column for
// the scrollbar when there is room for one.
func (s *viewSurface) fill(screen tcell.Screen) {
	width, height := screen.Size()
	inner, track := image.Rect(0, 0, width, height), image.Rectangle{}
	if width > 2 {
		inner.Max.X--
		track = image.Rect(width-1, 0, width, height)
	}
	s.place(inner, track)
}

func newPaneToken() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func (r *managedREPL) paneProxyArgv(token string) ([]string, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if err := r.listenPanes(); err != nil {
		return nil, err
	}
	return []string{exe, "pane", r.panes.socket, token}, nil
}

// openViewPanel opens the Agents/Inspector view in a host window.
func (r *managedREPL) openViewPanel() {
	h := &r.panes
	token, err := newPaneToken()
	if err != nil {
		r.failPanel(nil, err)
		return
	}
	p := newSatellitePane(token)
	p.kind = floatView
	p.want = viewWant
	h.setPanel(floatView, p)
	if !r.startHostPanel(p) {
		r.closePanel(floatView)
	}
}

// watchPaneConnect starts a timeout for p's proxy to attach once the host has
// created its terminal; expiry retires the unclaimed token, closes the block,
// and falls back to polly's own screen.
func (r *managedREPL) watchPaneConnect(p *satellitePane) {
	if p == nil || p.screen != nil || p.isOwn() || !r.panes.has(p) || r.work == nil {
		return
	}
	if p.connectTimer != nil {
		p.connectTimer.Stop()
	}
	p.connectTimer = time.AfterFunc(panes.ConnectTimeout, func() {
		r.postUI(r.work.ctx, func() {
			p.connectTimer = nil
			if !r.panes.has(p) || p.screen != nil || p.isOwn() {
				return
			}
			if p.view != nil {
				r.dropWallPane(p)
			} else {
				r.failPanel(p, panes.ErrConnectTimeout)
			}
		})
	})
}

// endPane lets go of a pane that is no longer in the host's books.
func (r *managedREPL) endPane(p *satellitePane) {
	if p.connectTimer != nil {
		p.connectTimer.Stop()
		p.connectTimer = nil
	}
	r.panes.forget(p.token)
	close(p.done)
	if p.native != nil {
		p.native.Fini()
	}
	if p.blockID != "" {
		id := p.blockID
		p.blockID = ""
		r.closePaneBlock(id)
	}
}

func (r *managedREPL) closePaneBlock(id string) {
	h := &r.panes
	opener := h.opener
	if id == "" || opener == nil {
		return
	}
	h.mu.Lock()
	if h.closing {
		h.mu.Unlock()
		return
	}
	h.inFlight.Add(1)
	h.mu.Unlock()
	if !r.background(func() {
		defer h.inFlight.Done()
		ctx, cancel := context.WithTimeout(context.Background(), closePanesTimeout)
		defer cancel()
		// The pane is usually gone already: its proxy exits when refused.
		_ = opener.Close(ctx, id)
	}) {
		h.inFlight.Done()
	}
}

// within runs fn with p's view as the inspected one. The view pane shows the
// visible workspace's, which it already is. A pane of the wall brings its own
// navigation and surface, and everything that reads the inspector reads those
// until fn returns: the view's code is the same wherever a view is shown.
func (r *managedREPL) within(p *satellitePane, fn func()) {
	if p.view == nil {
		fn()
		return
	}
	surface, scoped, detached, drag := r.surface, r.scoped, r.viewDetached, r.scrollDrag
	r.surface, r.scoped, r.viewDetached, r.scrollDrag = p.surface, p, true, p.drag
	defer func() {
		p.surface, p.drag = r.surface, r.scrollDrag
		r.surface, r.scoped, r.viewDetached, r.scrollDrag = surface, scoped, detached, drag
	}()
	fn()
}

// viewScope remembers which view is the inspected one now, for work that
// finishes after the handler has returned: the func it returns runs fn with
// that view inspected again, or not at all once its pane has gone.
func (r *managedREPL) viewScope() func(fn func()) {
	p := r.scoped
	return func(fn func()) {
		if p == nil {
			fn()
		} else if r.panes.has(p) {
			r.within(p, fn)
		}
	}
}

// renderPanes paints each pane's view on its screen, after the main frame and
// from the same state. The surfaces were placed as the frame began.
func (r *managedREPL) renderPanes() {
	if p := r.panes.panelOf(floatView); p != nil {
		r.renderPane(p)
	}
	r.renderFloats()
	if wall := r.panes.wall; wall != nil {
		for _, p := range wall.panes {
			r.within(p, func() { r.renderPane(p) })
		}
	}
}

func (r *managedREPL) renderPane(p *satellitePane) {
	if p.screen == nil || !r.viewDetached {
		return
	}
	width, height := p.screen.Size()
	if width <= 0 || height <= 0 {
		return
	}
	// The pane's terminal draws no images of ours yet, so the view is wrapped
	// with captions and its placements only serve clicks.
	r.renderInspector(r.surface.inner, viewGeometry{width: r.surface.inner.Dx()})
	r.setInspectorScrollbar(p.pointer, p.pointerKnown)
	group := &frameGroup{Block: *ui.NewBlock()}
	noBorder(&group.Block)
	group.SetRect(0, 0, width, height)
	header, body, _ := r.surface.split()
	if !header.Empty() {
		setWidgetRect(r.surface.header, header)
		group.items = append(group.items, r.surface.header)
	}
	if !body.Empty() {
		setWidgetRect(r.surface.body, body)
		group.items = append(group.items, r.surface.body)
	}
	if themed, ok := p.screen.(themedScreen); ok {
		themed.syncSurface()
	}
	p.painter.draw(p.screen, &paneLayer{Drawable: group, surface: &r.surface})
	// Hitboxes are fresh now; the underline follows this frame's layout.
	p.hover = hoverTarget{}
	if p.pointerKnown {
		p.hover = r.viewHoverTarget(p.pointer)
	}
	mark := p.hover.rect
	if action, ok := r.selectedInspectorAction(); ok {
		mark = action.mark
	}
	p.marked = underlineRect(p.screen, p.marked, mark)
	p.screen.Show()
}

// handlePaneEvent applies an event from the pane's terminal to the view. The
// pane's screen has the view's keys outright, so there is no focus to take
// or give back, and no composer for a typed rune to go to. It reports whether
// anything may have changed; pointer motion within one target has not.
func (r *managedREPL) handlePaneEvent(e paneEvent) bool {
	p := e.pane
	if !r.panes.has(p) || p.screen == nil {
		return false
	}
	if e.ev.Type == ui.ResizeEvent && p.view == nil {
		// Docking a window, or floating one, is what resizes it most.
		r.locateWindows()
	}
	if !e.lost && (e.ev.Type == ui.KeyboardEvent || (e.ev.Type == ui.MouseEvent && (e.ev.ID == "<MouseLeft>" || e.ev.ID == "<MouseWheelUp>" || e.ev.ID == "<MouseWheelDown>"))) {
		now := time.Now()
		r.model.mu.Lock()
		r.keyAt = now
		r.paneInputAt = now
		r.model.mu.Unlock()
	}
	if p.panel != nil {
		return r.floatInput(p, e)
	}
	if e.lost {
		// The terminal is gone, usually closed in Rex: that closes the view.
		p.blockID = ""
		if p.view != nil {
			r.dropWallPane(p)
		} else {
			r.panes.noteTrace(floatView, "lost")
			r.closePanel(floatView)
			r.closeInspector()
		}
		return true
	}
	changed := false
	r.within(p, func() { changed = r.paneInput(p, e.ev) })
	return changed
}

func (r *managedREPL) paneInput(p *satellitePane, ev ui.Event) bool {
	if !r.viewDetached || !r.workspace().inspector.open {
		return false
	}
	// The view's handlers expect the dispatcher's lock, as on the main screen.
	r.model.mu.Lock()
	defer r.model.mu.Unlock()
	switch ev.Type {
	case ui.ResizeEvent:
		return true
	case ui.KeyboardEvent:
		if r.viewSearchKey(ev) {
			return true
		}
		switch ev.ID {
		case "<Escape>", "<C-c>":
			r.closeInspector()
		case "<C-o>":
			r.toggleViewDisclosures()
		case "<Tab>":
			if p != r.panes.panelOf(floatView) {
				return r.navigateView(ev) // A pane of the wall is no panel's.
			}
			r.tabToNextPanel(floatView, true)
		case "<M-p>":
			if p != r.panes.panelOf(floatView) {
				return r.navigateView(ev)
			}
			r.redockHostPanel(p)
		default:
			return r.navigateView(ev)
		}
		return true
	case ui.MouseEvent:
		mouse, ok := ev.Payload.(ui.Mouse)
		if !ok {
			return false
		}
		point := image.Pt(mouse.X, mouse.Y)
		moved := !p.pointerKnown || point != p.pointer
		overTrack := p.pointerKnown && p.pointer.In(r.surface.scrollbar.track)
		p.pointer, p.pointerKnown = point, true
		if r.handleScrollbar(ev, false) {
			return true
		}
		// Held-button motion is not a click.
		if !mouse.Drag && r.viewContentMouse(ev, point) {
			return true
		}
		// What is left is the pointer moving: repaint when what it is over did.
		return moved && (r.viewHoverTarget(point) != p.hover || overTrack != point.In(r.surface.scrollbar.track))
	}
	return false
}
