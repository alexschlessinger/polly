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
	popupless bool
	listless  bool

	listener net.Listener
	socket   string
	// block is the terminal polly itself runs in, and store the session
	// database it reads: what another polly is told, and asked about.
	block, store string
	// pane shows the visible workspace's view; wall holds the panes of the
	// agent wall, each with a view of its own (see repl_wall.go); floats
	// are the windows of the panels that float (see repl_pane_float.go).
	// focused is the own-screen panel that currently owns keyboard focus,
	// distinct from blocking dialogs in r.model.modal.
	pane    *satellitePane
	wall    *paneWall
	floats  []*satellitePane
	focused *satellitePane
	events  chan paneEvent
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
	mu      sync.Mutex
	awaited map[string]bool
	execs   map[string]pendingExec
}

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

// popups returns the host's transient focused overlay capability when available.
func (h *paneHost) popups() (panes.PopupHost, bool) {
	if h.opener == nil || h.popupless {
		return nil, false
	}
	p, ok := h.opener.(panes.PopupHost)
	return p, ok
}

// hostsDialog reports whether the host can open a floating or popup dialog
// window outside polly's own screen.
func (h *paneHost) hostsDialog() bool {
	if _, ok := h.windows(); ok && !h.floatless {
		return true
	}
	_, ok := h.popups()
	return ok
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
	// panel is set on a window a dialog floats in.
	panel *floatPanel
	// A panel's window asks for the room in want. Floating, polly last put
	// it at spot over its own pane. It is loose once the user has moved it,
	// and docked while it is a pane of the tab: theirs to place either way.
	want          floatWant
	spot          [4]float64
	loose, docked bool
	// focus requests keyboard focus immediately on window creation (interactive
	// dialogs); popup and popupCancel track a transient PopupHost overlay.
	focus       bool
	popup       bool
	popupCancel context.CancelFunc
	// own is a window polly draws on its own screen (see repl_pane_own.go):
	// rect is where the last frame put it, closeAt the mark that closes it,
	// and pinAt the word that docks it or floats it.
	own                  bool
	rect, closeAt, pinAt image.Rectangle
}

func newSatellitePane(token string) *satellitePane {
	return &satellitePane{token: token, done: make(chan struct{})}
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
	// here (see askPanes). Panes are still tried without it.
	_ = r.listenPanes()
	// If startup --setup opened an in-TUI setup form while an async tmux or
	// Zellij probe was running and the user has not interacted with it yet,
	// promote it into a floating dialog without losing its in-flight catalog.
	if h.hostsDialog() && r.model != nil {
		r.model.mu.Lock()
		if m := r.model.modal; m != nil && m.modelForm != nil && m.modelForm.startupPending && !m.modelForm.interacted {
			m.modelForm.startupPending = false
			r.model.modal = nil
			if !r.openDialogPanel(floatSetup, m, "polly setup", setupWant) {
				r.model.modal = m
			}
		}
		r.model.mu.Unlock()
	}
}

// closePanes ends the pane and the listener as the run ends.
func (r *managedREPL) closePanes() {
	r.closePane()
	r.closeWall()
	r.closeFloats()
	if r.panes.asked != nil {
		r.panes.asked.cancel()
		r.panes.asked = nil
	}
	if timer := r.panes.waking; timer != nil {
		timer.Stop()
		r.panes.waking = nil
		r.panes.wakingAt = time.Time{}
	}
	r.untitlePane()
	if closer, ok := r.panes.opener.(interface{ CloseHost() error }); ok {
		_ = closer.CloseHost()
	}
	r.panes.opener = nil
	r.panes.mu.Lock()
	for _, entry := range r.panes.execs {
		if entry.timer != nil {
			entry.timer.Stop()
		}
	}
	r.panes.execs = nil
	r.panes.mu.Unlock()
	if r.panes.listener != nil {
		_ = r.panes.listener.Close()
		r.panes.listener = nil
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
	if h.pane != nil && h.pane.token == token {
		return h.pane
	}
	for _, p := range h.floats {
		if p.token == token {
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
		switch {
		case p.panel != nil:
			r.failFloat(p, err)
		case p.view != nil:
			r.dropWallPane(p)
		default:
			r.failPane(p, err)
		}
		return
	}
	// Motion reports carry hover and scrollbar drags, as on the main screen;
	// bracketed paste keeps pasted keys, URLs, and titles from submitting.
	screen.EnableMouse(tcell.MouseButtonEvents | tcell.MouseMotionEvents)
	screen.EnablePaste()
	p.native = screen
	p.screen = themedScreen{p.painter.track(screen)}
	if p == r.panes.pane {
		r.syncViewPane()
	}
	if h := &r.panes; p.view == nil && h.kindOf(p) == h.keysFor && time.Now().Before(h.keysUntil) {
		// Alt-P closed the window that had the keys to open this one.
		h.keysUntil = time.Time{}
		r.focusHostPane(p.blockID)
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

// syncViewPane keeps the pane in step with the visible workspace's view: open
// while the view is, on a screen of its own. Every render starts here, so a
// view opened, closed or left behind by a tab switch is followed within the
// frame. While a new pane is opening or connecting (including during Alt-P
// dock/float transitions), framed() stays false so polly's own TUI frame does
// not flash on the main screen; if opening or connecting fails with no host
// window left, failPane clears the pane and hands the view back to the frame.
func (r *managedREPL) syncViewPane() {
	h := &r.panes
	want := h.hosts(floatView) && len(r.tabs) > 0 && r.workspace().inspector.open
	if want && h.pane == nil {
		r.openPane()
	} else if !want && h.pane != nil {
		r.closePane()
	}
	if detached := h.pane != nil && h.pane.screen != nil; detached != r.viewDetached {
		r.viewDetached = detached
		// The frame's placement, hitboxes and focus mean nothing on the other
		// screen, and the other screen's mean nothing in the frame.
		r.surface.place(image.Rectangle{}, image.Rectangle{})
		r.surface.buttons, r.surface.scrollbar, r.scrollDrag = nil, scrollbar{}, scrollDragState{}
		if len(r.tabs) > 0 {
			r.workspace().inspector.focused = false
		}
	}
	if p := h.pane; p != nil && p.screen != nil {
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

// openPane asks the host for a terminal running the proxy. The answer and the
// proxy's connection both land later, on the event loop.
func (r *managedREPL) openPane() {
	h := &r.panes
	token, err := newPaneToken()
	var argv []string
	if err == nil {
		argv, err = r.paneProxyArgv(token)
	}
	if err != nil {
		r.failPane(nil, err)
		return
	}
	p := newSatellitePane(token)
	p.want = viewWant
	h.pane = p
	h.await(p.token)
	if !r.hostWindow(p, argv, panelSpecs[floatView].label, func(id string, err error) {
		if err != nil {
			r.failPane(p, err)
			return
		}
		p.blockID = id
		if r.panes.pane != p && p.native == nil {
			// Closed before its proxy connected: nothing else ends it.
			r.closePaneBlock(id)
			return
		}
		r.watchPaneConnect(p)
	}) {
		r.closePane()
	}
}

// failPane gives up on the host's panes of the kind that failed for this run,
// docked ones or floating ones: when a docked pane fails while floating windows
// remain available, it retries as a floating window; otherwise the next frame
// shows the view on polly's own screen, where it stays. p is the pane that
// failed, nil when none got as far as existing; a pane already replaced is not
// the run's failure.
func (r *managedREPL) failPane(p *satellitePane, err error) {
	h := &r.panes
	if p != nil && h.pane != p {
		return
	}
	wasDocked := p != nil && p.docked
	what := "pane"
	switch {
	case p == nil:
		h.dockless, h.floatless = true, true
	case !p.docked:
		h.floatless, what = true, "floating window"
	default:
		h.dockless = true
	}
	name := h.opener.Words().Name
	r.closePane()
	if wasDocked && h.hosts(floatView) && len(r.tabs) > 0 && r.workspace().inspector.open {
		r.openPane()
		return
	}
	r.model.mu.Lock()
	r.model.appendNoticeLine(name + " " + what + " unavailable, showing the view here · " + err.Error())
	r.model.mu.Unlock()
}

// closePane ends the pane. Finishing its screen restores the terminal and
// closes the connection; the proxy then exits and Rex closes its block.
func (r *managedREPL) closePane() {
	p := r.panes.pane
	if p == nil {
		return
	}
	r.panes.pane = nil
	r.endPane(p)
}

// watchPaneConnect starts a timeout for p's proxy to attach once the host has
// created its terminal; expiry retires the unclaimed token, closes the block,
// and falls back to polly's own screen.
func (r *managedREPL) watchPaneConnect(p *satellitePane) {
	if p == nil || p.screen != nil || p.own || !r.panes.has(p) || r.work == nil {
		return
	}
	if p.connectTimer != nil {
		p.connectTimer.Stop()
	}
	p.connectTimer = time.AfterFunc(panes.ConnectTimeout, func() {
		r.postUI(r.work.ctx, func() {
			p.connectTimer = nil
			if !r.panes.has(p) || p.screen != nil || p.own {
				return
			}
			switch {
			case p.panel != nil:
				r.failFloat(p, panes.ErrConnectTimeout)
			case p.view != nil:
				r.dropWallPane(p)
			default:
				r.failPane(p, panes.ErrConnectTimeout)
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
	} else if p.popupCancel != nil {
		p.popupCancel()
	} else if p.blockID != "" {
		r.closePaneBlock(p.blockID)
	}
}

func (r *managedREPL) closePaneBlock(id string) {
	opener := r.panes.opener
	if opener == nil {
		return
	}
	r.background(func() {
		ctx, cancel := context.WithTimeout(r.work.ctx, panes.OpenTimeout)
		defer cancel()
		// The pane is usually gone already: its proxy exits when refused.
		_ = opener.Close(ctx, id)
	})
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
	if p := r.panes.pane; p != nil {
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
	if e.ev.Type == ui.ResizeEvent && p.view == nil && !p.popup && (p.panel == nil || !p.panel.dialog || p.panel.kind == floatSessions) {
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
		if p.view != nil {
			r.dropWallPane(p)
		} else {
			r.closePane()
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
			if p != r.panes.pane {
				return r.navigateView(ev) // A pane of the wall is no panel's.
			}
			r.tabToNextPanel(floatView, true)
		case "<M-p>":
			if p != r.panes.pane {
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
