package main

import (
	"context"
	"errors"
	"image"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/panes"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	ui "github.com/metaspartan/gotui/v5"
)

// Floating windows. Where a pane host can float a window over polly's tab,
// the panels that would open over polly's own screen open in one instead:
// the checklist, the context popover, and the inspected view (see
// repl_panes.go). A window stays up beside the conversation without taking
// the keys, shows what this process knows as it changes, and is the host's
// to move, minimize or close.
//
// A panel here is the dialog polly would have opened, painted on the
// window's screen instead: the same rows, kept by the same code, for the
// session on screen. Whatever opens a panel toggles its window; a host that
// cannot float one hands the panel back to polly's screen for the rest of
// the run.

// floatKind names a panel or dialog window hosted across multiplexers.
type floatKind int

const (
	floatChecklist floatKind = iota
	floatContext
	// floatView is the inspected view, whose external window is paneHost.pane.
	floatView
	// floatSessions is the sessions list: centered transient dialog when
	// floating, or a persistent dockable sidebar when docked (Alt-P).
	floatSessions
	// Transient interactive dialog panels (never docked, never persisted in
	// POLLYTOOL_PANES, never part of the right-hand side-panel column):
	floatSetup
	floatAsk
	floatTheme
	floatHelp
	floatLogin
	floatApproval
)

// panelOrder is the canonical top-to-bottom column order for dockable panels
// across every host (Polly's own screen, Rex, tmux, and Zellij). Floating
// floatSessions is centered and excluded from the right-hand floating column;
// once docked it participates in canonical column order and Tab cycling.
var panelOrder = []floatKind{floatChecklist, floatView, floatContext, floatSessions}

// panelSpec describes one side panel's persistent name, host title, and
// baseline layout dimensions.
type panelSpec struct {
	kind  floatKind
	name  string
	label string
	want  floatWant
}

// floatInset is how far a window sits from the tab's edges, as a share of
// the tab, floatGap the space between two windows, and floatFooterRows the
// rows left clear under the windows: the composer and the status row.
const (
	floatInset      = 0.03
	floatGap        = 0.012
	floatFooterRows = 5
)

// arrangeTries is how many moves in a row a host may fail before polly stops
// placing the windows it would not move, and arrangeRetryEvery the time
// between two of those tries.
const arrangeTries = 3

var arrangeRetryEvery = 2 * time.Second

// floatPanel is a window's content: modal holds the dialog's rows and scroll
// position, built for owner's session, and page paints them. dialog marks an
// interactive dialog surface driven by handleModalEventFor rather than the
// passive side-panel dispatcher.
type floatPanel struct {
	kind   floatKind
	modal  *replModal
	owner  *replModel
	page   *modalParagraph
	dialog bool
}

// floatWant is the room a window asks for: columns and rows of text, within
// least and most shares of the tab's width and height. One that fills takes
// the height the others leave, one at the bottom sits above the footer rather
// than under the tab's top, and one with center floats centered over polly's
// pane without touching the right-hand side-panel column.
type floatWant struct {
	columns, rows int
	least, most   [2]float64
	fill, bottom  bool
	center        bool
}

// The room each window asks for. The checklist adds a row per task.
var (
	checklistWant    = floatWant{columns: 60, rows: 4, least: [2]float64{0.2, 0.1}, most: [2]float64{0.6, 0.7}}
	viewWant         = floatWant{columns: 100, least: [2]float64{0.4, 0.4}, most: [2]float64{0.6, 1}, fill: true}
	contextWant      = floatWant{columns: 54, rows: 34, least: [2]float64{0.2, 0.1}, most: [2]float64{0.6, 0.8}, bottom: true}
	sessionsDockWant = floatWant{columns: 52, rows: 22, least: [2]float64{0.2, 0.25}, most: [2]float64{0.5, 0.85}}

	setupWant    = floatWant{columns: 92, rows: 14, least: [2]float64{0.55, 0.25}, most: [2]float64{0.92, 0.70}, center: true}
	sessionsWant = floatWant{columns: 96, rows: 22, least: [2]float64{0.55, 0.35}, most: [2]float64{0.92, 0.80}, center: true}
	askWant      = floatWant{columns: 76, rows: 18, least: [2]float64{0.45, 0.25}, most: [2]float64{0.85, 0.75}, center: true}
	themeWant    = floatWant{columns: 64, rows: 18, least: [2]float64{0.35, 0.30}, most: [2]float64{0.70, 0.75}, center: true}
	helpWant     = floatWant{columns: 92, rows: 26, least: [2]float64{0.55, 0.40}, most: [2]float64{0.92, 0.85}, center: true}
	loginWant    = floatWant{columns: 90, rows: 16, least: [2]float64{0.55, 0.30}, most: [2]float64{0.92, 0.70}, center: true}
	approvalWant = floatWant{columns: 90, rows: 16, least: [2]float64{0.50, 0.25}, most: [2]float64{0.92, 0.80}, center: true}

	panelSpecs = map[floatKind]panelSpec{
		floatChecklist: {kind: floatChecklist, name: "todo", label: "polly todo", want: checklistWant},
		floatView:      {kind: floatView, name: "agents", label: "polly view", want: viewWant},
		floatContext:   {kind: floatContext, name: "context", label: "polly context", want: contextWant},
		floatSessions:  {kind: floatSessions, name: "sessions", label: "polly sessions", want: sessionsDockWant},
	}
)

func dynamicSessionsWant(count int) floatWant {
	w := sessionsWant
	w.rows = min(28, max(10, count+4))
	return w
}

func dynamicAskWant(q panes.Question) floatWant {
	w := askWant
	if q.Text {
		w.columns = 72
		w.rows = 6
		w.least = [2]float64{0.45, 0.16}
		w.most = [2]float64{0.80, 0.35}
		return w
	}
	w.rows = min(22, max(8, len(q.Choices)+4))
	return w
}

func dynamicApprovalWant(bodyRows, itemCount int) floatWant {
	w := approvalWant
	w.rows = min(26, max(10, bodyRows+itemCount+5))
	return w
}

func dialogLabelFor(kind floatKind, m *replModal) string {
	switch kind {
	case floatSetup:
		return "polly setup"
	case floatSessions:
		return "polly sessions"
	case floatTheme:
		return "polly theme"
	case floatLogin:
		return "polly login"
	case floatApproval:
		return "polly approval"
	case floatHelp:
		if m != nil && m.title != "" {
			return "polly " + strings.ToLower(m.title)
		}
		return "polly help"
	case floatAsk:
		if m != nil && m.title != "" {
			return "polly " + strings.ToLower(m.title)
		}
		return "polly ask"
	default:
		if spec, ok := panelSpecs[kind]; ok {
			return spec.label
		}
		return "polly"
	}
}

// centeredSpot places a centered floating dialog over polly's pane, clearing
// footerRows at the bottom and staying within floatInset margins.
func centeredSpot(width, height, footerRows int, want floatWant) [4]float64 {
	cells := [2]float64{float64(max(1, width)), float64(max(1, height))}
	footer := float64(max(floatFooterRows, footerRows))
	room := max(0.2, 1-floatInset-footer/cells[1])
	w := min(want.most[0], max(want.least[0], float64(want.columns)/cells[0]))
	w = min(1-2*floatInset, w)
	h := min(want.most[1], room, max(want.least[1], float64(want.rows)/cells[1]))
	x := max(floatInset, (1-w)/2)
	y := max(floatInset, floatInset+(room-h)/2)
	return [4]float64{x, y, w, h}
}

// floatLayout places windows in one column at the tab's right, leaving at
// least floatFooterRows clear at the bottom.
func floatLayout(width, height int, wants []floatWant) [][4]float64 {
	return floatLayoutWithFooter(width, height, floatFooterRows, wants)
}

// floatLayoutWithFooter places windows in one column at the tab's right,
// clearing footerRows rows at the bottom (composer, docked form, divider, and
// status bar) so none covers another or the active input area.
func floatLayoutWithFooter(width, height, footerRows int, wants []floatWant) [][4]float64 {
	cells := [2]float64{float64(max(1, width)), float64(max(1, height))}
	footer := float64(max(floatFooterRows, footerRows))
	room := max(0.2, 1-floatInset-footer/cells[1]) - floatGap*float64(max(0, len(wants)-1))
	heights := make([]float64, len(wants))
	asked, filling := 0.0, false
	for n, want := range wants {
		if want.fill {
			filling = true
			continue
		}
		heights[n] = min(want.most[1], room, max(want.least[1], float64(want.rows)/cells[1]))
		asked += heights[n]
	}
	left := room
	if filling {
		left = room / 2
	}
	if asked > left {
		squeezeHeights(heights, left, filling)
	}
	spots := make([][4]float64, len(wants))
	top, bottom := floatInset, floatInset+room+floatGap*float64(max(0, len(wants)-1))
	// One width for the column, the widest any of them asks for, so that
	// their left edges line up.
	wide := 0.0
	for _, want := range wants {
		wide = max(wide, min(want.most[0], max(want.least[0], float64(want.columns)/cells[0])))
	}
	place := func(n int, y float64) {
		spots[n] = [4]float64{1 - wide - floatInset, y, wide, heights[n]}
	}
	for n, want := range wants {
		if !want.fill && !want.bottom {
			place(n, top)
			top += heights[n] + floatGap
		}
	}
	for n := len(wants) - 1; n >= 0; n-- {
		if !wants[n].fill && wants[n].bottom {
			bottom -= heights[n]
			place(n, bottom)
			bottom -= floatGap
		}
	}
	for n, want := range wants {
		if want.fill {
			heights[n] = bottom - top
			place(n, top)
		}
	}
	return spots
}

// squeezeHeights fits heights that ask for more than left between them:
// shortest first, each keeps what it asked for while the ones after it can
// still be given as much. With filling, one of them asked for nothing and is
// no part of the sharing: it fills what the others leave.
func squeezeHeights(heights []float64, left float64, filling bool) {
	order := slices.Sorted(slices.Values(heights))
	limit, sharing := left, len(order)
	for _, h := range order {
		if h == 0 && filling && sharing == len(order) {
			sharing--
			continue
		}
		if h*float64(sharing) > limit {
			break
		}
		limit, sharing = limit-h, sharing-1
	}
	for n := range heights {
		if sharing > 0 {
			heights[n] = min(heights[n], limit/float64(sharing))
		}
	}
}

// panelOf returns the open satellitePane for kind, whether view or modal panel.
func (h *paneHost) panelOf(kind floatKind) *satellitePane {
	if kind == floatView {
		return h.pane
	}
	return h.floatOf(kind)
}

// floatWindows is the right-hand column windows polly places, in canonical
// order from the top down: the checklist, the inspected view, the context
// popover. Centered dialogs and windows the user has moved or docked are left
// out so they never squeeze the side-panel stack.
func (h *paneHost) floatWindows() []*satellitePane {
	var windows []*satellitePane
	for _, kind := range panelOrder {
		if p := h.panelOf(kind); p != nil && !p.loose && !p.docked && !p.own && !p.popup && !p.want.center {
			windows = append(windows, p)
		}
	}
	return windows
}

// centeredFloatWindows returns open centered floating dialogs that polly still
// positions on resize.
func (h *paneHost) centeredFloatWindows() []*satellitePane {
	var windows []*satellitePane
	for _, p := range h.floats {
		if p.want.center && !p.loose && !p.docked && !p.own && !p.popup {
			windows = append(windows, p)
		}
	}
	return windows
}

// floatSpots is where each managed floating window belongs now, clearing
// footerRows at the bottom of polly's pane. Right-column side panels and
// centered dialog panels are laid out independently.
func (h *paneHost) floatSpots(footerRows int) ([]*satellitePane, [][4]float64) {
	windows := h.floatWindows()
	wants := make([]floatWant, len(windows))
	for n, p := range windows {
		wants[n] = p.want
	}
	width, height := ui.TerminalDimensions()
	spots := floatLayoutWithFooter(width, height, footerRows, wants)
	for _, p := range h.centeredFloatWindows() {
		windows = append(windows, p)
		spots = append(spots, centeredSpot(width, height, footerRows, p.want))
	}
	return windows, spots
}

// spotFor is where p, just added to the windows, opens.
func (h *paneHost) spotFor(p *satellitePane, footerRows int) [4]float64 {
	if p.want.center {
		width, height := ui.TerminalDimensions()
		p.spot = centeredSpot(width, height, footerRows, p.want)
		return p.spot
	}
	windows, spots := h.floatSpots(footerRows)
	if n := slices.Index(windows, p); n >= 0 {
		p.spot = spots[n]
	}
	return p.spot
}

// syncFloatLayout keeps the windows clear of each other and the composer as
// they come, go, or change height: every render starts here, and a window
// that is not where the layout puts it is moved there. The host moves only a
// window that is still where polly last put it; one the user has moved or
// docked stays theirs.
func (r *managedREPL) syncFloatLayout() {
	h := &r.panes
	opener, ok := h.windows()
	if !ok || h.arranging || r.work == nil || time.Now().Before(h.arrangeAfter) {
		return
	}
	width, height := ui.TerminalDimensions()
	r.model.mu.Lock()
	if todo := h.floatOf(floatChecklist); todo != nil && !todo.own {
		todo.want = r.checklistWantLocked()
	}
	inputRows, dividerRows, statusRows := r.footerRowCounts(width, height)
	r.model.mu.Unlock()
	h.footerRows = max(floatFooterRows, inputRows+dividerRows+statusRows)
	windows, spots := h.floatSpots(h.footerRows)
	var moved []*satellitePane
	var moves []panes.Move
	for n, p := range windows {
		// A window whose host has yet to answer opens where it belongs.
		if p.blockID == "" || !h.reflow && panes.NearSpot(p.spot, spots[n]) {
			continue
		}
		moved, moves = append(moved, p), append(moves, panes.Move{ID: p.blockID, To: spots[n]})
	}
	h.reflow = false
	if len(moves) == 0 {
		return
	}
	h.arranging = true
	if !r.background(func() {
		ctx, cancel := context.WithTimeout(r.work.ctx, panes.OpenTimeout)
		defer cancel()
		done, err := opener.Arrange(ctx, moves)
		r.postUI(r.work.ctx, func() {
			h.arranging = false
			if err != nil {
				// A host that could not move them this once is asked again on
				// a later frame, and the windows stay polly's to place. The
				// task that brings this answer paints a frame, which would ask
				// at once: a host that keeps failing is given time between
				// tries, and after arrangeTries of them the windows are left
				// where they are, as ones the user moved.
				if h.arrangeFails++; h.arrangeFails < arrangeTries {
					h.arrangeAfter = time.Now().Add(arrangeRetryEvery)
					return
				}
				h.arrangeFails = 0
				for _, p := range moved {
					p.loose = true
				}
				return
			}
			h.arrangeFails = 0
			left := false
			for n, p := range moved {
				if n >= len(done) || !done[n] {
					p.loose, left = true, true
				} else {
					p.spot = moves[n].To
				}
			}
			if left {
				// The user has one: docked, perhaps, which is worth knowing.
				r.locateWindows()
			}
		})
	}) {
		h.arranging = false
	}
}

// floatOf finds the open window showing kind.
func (h *paneHost) floatOf(kind floatKind) *satellitePane {
	for _, p := range h.floats {
		if p.panel.kind == kind {
			return p
		}
	}
	return nil
}

// closeFloat closes the window showing kind and reports whether there was
// one: whatever opens a panel closes the one that is up. Caller holds the
// visible model's lock.
func (r *managedREPL) closeFloat(kind floatKind) bool {
	p := r.panes.floatOf(kind)
	if p != nil {
		r.endFloat(p, true)
	}
	return p != nil
}

// endFloat lets go of a window, and of its dialog unless polly's own screen
// is taking that over.
func (r *managedREPL) endFloat(p *satellitePane, wipe bool) {
	h := &r.panes
	if h.focused == p {
		r.yieldPanelKeys()
	}
	i := slices.Index(h.floats, p)
	if i < 0 {
		return
	}
	h.floats = slices.Delete(h.floats, i, i+1)
	if wipe {
		p.panel.modal.wipe()
	}
	r.endPane(p)
}

func (r *managedREPL) closeFloats() {
	for len(r.panes.floats) > 0 {
		r.endFloat(r.panes.floats[0], true)
	}
}

// floatModal shows modal in a window with the room want asks for: one of the
// host's, floating or docked where the user keeps that panel docked, and
// with no host to give one a window of polly's own screen (see
// repl_pane_own.go), which takes the keys as it opens. Caller holds the
// visible model's lock.
func (r *managedREPL) floatModal(kind floatKind, modal *replModal, label string, want floatWant) {
	h := &r.panes
	token, err := newPaneToken()
	p := newSatellitePane(token)
	page := newModalParagraph()
	noBorder(&page.Block)
	p.panel, p.want = &floatPanel{kind: kind, modal: modal, owner: r.model, page: page}, want
	h.floats = append(h.floats, p)
	if err != nil || !h.hosts(kind) || !r.hostFloat(p, label) {
		r.makeOwnWindow(p)
		r.giveKeys(p)
	}
}

// swapDialogModal replaces the modal inside an already-open dialog window
// in-place (for example, F2 title edit inside Sessions) without creating a
// second host window or sending a redundant Focus IPC call. Caller holds the
// visible model's lock.
func (r *managedREPL) swapDialogModal(p *satellitePane, modal *replModal) {
	if p == nil || p.panel == nil {
		return
	}
	if p.panel.modal != modal {
		p.panel.modal.wipe()
		p.panel.modal = modal
		p.panel.owner = r.model
	}
	if modal.sessions != nil {
		modal.sessions.external = !p.popup && !p.own
	}
}

// openDialogPanel opens modal in a focused host window (floating or docked
// for floatSessions when docked) or a PopupHost overlay (tmux 3.2–3.7). If a
// host window for kind is already open, it swaps the modal in-place and focuses
// it without creating a second window. Returns false when no host capability
// can present the dialog so the caller falls back to r.openModal(modal).
// Caller holds the visible model's lock.
func (r *managedREPL) openDialogPanel(kind floatKind, modal *replModal, label string, want floatWant) bool {
	h := &r.panes
	if p := h.floatOf(kind); p != nil && !p.own {
		r.swapDialogModal(p, modal)
		if !p.docked {
			p.want = want
		}
		if !p.popup && p.blockID != "" {
			r.focusHostPane(p.blockID)
		}
		return true
	}
	dock := kind == floatSessions && h.docks[kind]
	_, hasWin := h.windows()
	useDock := dock && hasWin && !h.dockless
	useFloat := !dock && hasWin && !h.floatless
	usePopup := false
	if !useDock && !useFloat && !dock {
		if _, ok := h.popups(); ok {
			usePopup = true
		}
	}
	if !useDock && !useFloat && !usePopup {
		return false
	}
	token, err := newPaneToken()
	if err != nil {
		return false
	}
	p := newSatellitePane(token)
	page := newModalParagraph()
	noBorder(&page.Block)
	if useDock {
		want = panelSpecs[kind].want
	}
	p.panel = &floatPanel{kind: kind, modal: modal, owner: r.model, page: page, dialog: true}
	p.want = want
	p.focus = true
	if modal.sessions != nil {
		modal.sessions.external = !usePopup
	}
	h.floats = append(h.floats, p)
	ok := false
	if usePopup {
		ok = r.hostPopup(p, label)
	} else {
		ok = r.hostFloat(p, label)
	}
	if !ok {
		if i := slices.Index(h.floats, p); i >= 0 {
			h.floats = slices.Delete(h.floats, i, i+1)
		}
		return false
	}
	return true
}

// hostPopup asks a PopupHost (such as tmux 3.2–3.7 display-popup) to present p
// in a transient centered overlay. False means the popup could not be started.
func (r *managedREPL) hostPopup(p *satellitePane, label string) bool {
	h := &r.panes
	popups, ok := h.popups()
	if !ok || r.work == nil {
		return false
	}
	argv, err := r.paneProxyArgv(p.token)
	if err != nil {
		return false
	}
	spot := h.spotFor(p, max(floatFooterRows, h.footerRows))
	ctx, cancel := context.WithCancel(r.work.ctx)
	p.popup, p.popupCancel = true, cancel
	h.await(p.token)
	if !r.background(func() {
		defer cancel()
		err := popups.Popup(ctx, argv, label, spot)
		r.postUI(r.work.ctx, func() {
			if !r.panes.has(p) || p.native != nil {
				return
			}
			if err == nil {
				err = errors.New("popup closed before connecting")
			}
			r.failFloat(p, err)
		})
	}) {
		cancel()
		p.popup, p.popupCancel = false, nil
		h.forget(p.token)
		return false
	}
	r.watchPaneConnect(p)
	return true
}

// discardDialog ends a dialog that has nowhere left to show, as Escape would:
// its draft is kept and its cancel hook hears of it, so whoever waits on the
// dialog is answered. A dialog that stands in for another inside its window
// (keepHostOnClose) only cancels by bringing that one back, which has no
// window to come back to. Caller holds the lock of the model the dialog was
// opened on.
func discardDialog(m *replModal) {
	cancel := m.onCancel
	if m.onDraft != nil {
		m.onDraft(m.input.Text())
	}
	m.wipe()
	if cancel != nil && !m.keepHostOnClose {
		cancel()
	}
}

// hostFloat asks the host outside polly's screen for p's window. False means
// it has none to give.
func (r *managedREPL) hostFloat(p *satellitePane, label string) bool {
	h := &r.panes
	argv, err := r.paneProxyArgv(p.token)
	if err != nil {
		return false
	}
	h.await(p.token)
	if !r.hostWindow(p, argv, label, func(id string, err error) {
		if err != nil {
			r.failFloat(p, err)
			return
		}
		if p.own {
			// The proxy never connected, and polly drew the window itself.
			r.closePaneBlock(id)
			return
		}
		p.blockID = id
		if !r.panes.has(p) && p.native == nil {
			// Closed before its proxy connected: nothing else ends it.
			r.closePaneBlock(id)
			return
		}
		r.watchPaneConnect(p)
	}) {
		h.forget(p.token)
		return false
	}
	return true
}

// failFloat gives up on the host's windows for this run and falls back to
// polly's own screen: dialog panels fall back to r.openModal (or popup/own
// sidebar where applicable) without wiping their modal; passive side panels
// become ownWindow boxes. A window already closed is not the run's failure.
// No lock is held.
func (r *managedREPL) failFloat(p *satellitePane, err error) {
	if !r.panes.has(p) || p.own {
		return
	}
	if p.connectTimer != nil {
		p.connectTimer.Stop()
		p.connectTimer = nil
	}
	if p.panel != nil && p.panel.dialog {
		what := "floating window"
		switch {
		case p.popup:
			r.panes.popupless, what = true, "popup"
		case p.docked:
			r.panes.dockless, what = true, "pane"
		default:
			r.panes.floatless = true
		}
		name := r.panes.opener.Words().Name
		kind, m, want := p.panel.kind, p.panel.modal, p.want
		owner := p.panel.owner
		wasPopup, wasDocked := p.popup, p.docked
		r.endFloat(p, false)
		if owner != nil && owner != r.model {
			// Its session has left the screen: the dialog ends there rather
			// than open over another session.
			owner.mu.Lock()
			discardDialog(m)
			owner.mu.Unlock()
			return
		}
		r.model.mu.Lock()
		defer r.model.mu.Unlock()
		if !wasPopup && !wasDocked {
			if _, ok := r.panes.popups(); ok && r.openDialogPanel(kind, m, dialogLabelFor(kind, m), want) {
				return
			}
		}
		r.model.appendNoticeLine(name + " " + what + " unavailable, showing it here · " + err.Error())
		if kind == floatSessions && wasDocked && r.openOwnSessionsSidebar(m) {
			return
		}
		if r.model.modal == nil {
			r.openModal(m)
		} else {
			discardDialog(m)
		}
		return
	}
	wasDocked := p.docked
	what := "floating window"
	if wasDocked {
		r.panes.dockless, what = true, "pane"
	} else {
		r.panes.floatless = true
	}
	name := r.panes.opener.Words().Name
	r.panes.forget(p.token)
	if p.blockID != "" {
		r.closePaneBlock(p.blockID)
		p.blockID = ""
	}
	if wasDocked && r.panes.hosts(p.panel.kind) {
		if token, tokErr := newPaneToken(); tokErr == nil {
			p.token = token
			p.docked = false
			if r.hostFloat(p, panelSpecs[p.panel.kind].label) {
				return
			}
		}
	}
	r.model.mu.Lock()
	defer r.model.mu.Unlock()
	r.model.appendNoticeLine(name + " " + what + " unavailable, showing it here · " + err.Error())
	r.makeOwnWindow(p)
}

// floatPanelFor builds kind's dialog for the session on screen. Caller holds
// the visible model's lock.
func (r *managedREPL) floatPanelFor(kind floatKind) *replModal {
	if kind == floatContext {
		return r.newContextModal()
	}
	return r.newTodoModal()
}

// renderFloats paints each window's dialog on its screen, after the main
// frame and from the same state.
func (r *managedREPL) renderFloats() {
	now := time.Now()
	for _, p := range r.panes.floats {
		if p.screen == nil {
			continue
		}
		width, height := p.screen.Size()
		if width <= 0 || height <= 0 {
			continue
		}
		panel := p.panel
		page := panel.page
		r.model.mu.Lock()
		m := panel.modal
		if m.modelForm != nil {
			// Setup renders full-bleed (no extra title row) so form bounds
			// match f.hits coordinates 1:1.
			text := m.modelForm.text(height, width)
			m.bounds = image.Rect(0, 0, width, height)
			m.listBounds = image.Rectangle{}
			page.scrollbar = scrollbar{}
			page.Text = text
			r.model.mu.Unlock()
		} else {
			if m.context != nil {
				// The window's terminal draws no images of ours.
				r.refreshContext(m, now, false)
			}
			if m.sessions != nil {
				m.sessions.width = width + 2
				if p.docked {
					m.titleNotice, m.titleNoticeRole = "filter · F2 rename · Alt-P float · Tab back", "muted"
				} else {
					m.titleNotice, m.titleNoticeRole = "type to filter · F2 rename · Alt-P dock · Esc", "muted"
				}
			}
			if m.refresh != nil {
				m.refresh()
			}
			maxRows := max(1, height-1)
			if m.details == nil && !m.inputMode && m.login == nil {
				if len(m.body) > 0 {
					maxRows -= len(m.body) + 1
				}
				if !m.hideHelp {
					maxRows -= 2
				} else if m.input.Text() != "" {
					maxRows -= 1
				}
				maxRows = max(1, maxRows)
			}
			modalWidth := width + 2
			if m.helpLines != nil && width > 2 {
				modalWidth = width + 1
			}
			// The first row is the title, where the dialog has its border; the
			// rows are as wide as the window, where the dialog loses two columns
			// to that border.
			text := m.text(maxRows, modalWidth)
			title := style.Styled(style.Truncate(m.title, max(1, width-1)), "accent", "bold")
			if strings.HasPrefix(text, " ") {
				// Rows that keep a margin get a title that keeps it too.
				title = " " + title
			}
			if notice := strings.TrimSpace(m.titleNotice); notice != "" {
				title += " " + style.Styled(notice, m.titleNoticeRole, "")
			}
			m.bounds = image.Rect(0, 0, width, height)
			listTop := 1 + m.bodyRows
			m.listBounds = image.Rect(0, listTop, width, min(height, listTop+m.visible))
			if m.details == nil && !m.inputMode && m.login == nil && width > 2 && m.visible > 0 {
				track := image.Rect(width-1, m.listBounds.Min.Y, width, m.listBounds.Max.Y)
				page.scrollbar = newScrollbar(track, len(m.filteredItems()), m.visible, m.top)
			} else {
				page.scrollbar = scrollbar{}
			}
			page.Text = title + "\n" + text
			r.model.mu.Unlock()
		}
		page.refreshRoles()
		page.SetRect(0, 0, width, height)
		if themed, ok := p.screen.(themedScreen); ok {
			themed.syncSurface()
		}
		p.painter.draw(p.screen, page)
		p.screen.Show()
	}
}

// floatsNeedTick reports whether a window animates or reads on a timer.
func (r *managedREPL) floatsNeedTick(now time.Time) bool {
	for _, p := range r.panes.floats {
		if p.screen == nil && !p.own {
			continue
		}
		m := p.panel.modal
		if d := m.context; d != nil && d.wantsTick(now) {
			return true
		}
		if s := m.sessions; s != nil && s.needsTick(now) {
			return true
		}
	}
	return false
}

// floatInput applies an event from a remote window's terminal to its panel.
// It reports whether anything may have changed.
func (r *managedREPL) floatInput(p *satellitePane, e paneEvent) bool {
	if p.panel.dialog {
		if e.lost {
			owner := p.panel.owner
			owner.mu.Lock()
			r.dismissDialog(p.panel.modal, false)
			owner.mu.Unlock()
			return true
		}
		ev := e.ev
		if ev.Type == ui.ResizeEvent {
			return true
		}
		if ev.Type == ui.MouseEvent {
			mouse, ok := ev.Payload.(ui.Mouse)
			if !ok || mouse.Drag {
				return false
			}
			switch ev.ID {
			case "<MouseLeft>", "<MouseWheelUp>", "<MouseWheelDown>":
			default:
				return false
			}
		}
		r.model.mu.Lock()
		defer r.model.mu.Unlock()
		if p.panel.owner != r.model {
			return true
		}
		if p.panel.kind == floatSessions && ev.Type == ui.KeyboardEvent && !p.panel.modal.inputMode {
			if ev.ID == "<M-p>" {
				r.redockHostPanel(p)
				return true
			}
			if p.docked && ev.ID == "<Tab>" {
				r.tabToNextPanel(floatSessions, true)
				return true
			}
		}
		m := p.panel.modal
		r.handleModalEventFor(m, ev, true)
		if m != nil && r.modalActive(m) {
			if f := m.modelForm; f != nil && f.pasting {
				return false
			}
			if l := m.login; l != nil && l.pasting {
				return false
			}
		}
		return true
	}
	if e.lost {
		// The window is gone, usually closed in the host.
		r.endFloat(p, true)
		return true
	}
	ev := e.ev
	if ev.Type == ui.ResizeEvent {
		return true
	}
	r.model.mu.Lock()
	defer r.model.mu.Unlock()
	if p.panel.owner != r.model {
		return true // The next frame builds the panel for the session on screen.
	}
	if ev.Type == ui.KeyboardEvent {
		switch {
		case ev.ID == "<Tab>" && !panelHasUnselectedAction(p.panel.modal):
			// The window's own action is chosen, or it has none: on to the
			// panel after this one, or back to polly's own terminal. Nothing
			// typed here hands the keys back, as it does on polly's screen.
			r.tabToNextPanel(p.panel.kind, true)
			return true
		case ev.ID == "<M-p>":
			r.redockHostPanel(p)
			return true
		}
	}
	return r.handlePanelModalEvent(p, ev)
}

// handlePanelModalEvent applies a keyboard or mouse event to a todo or context
// panel, shared between polly's own screen and remote host windows. Caller
// holds the visible model's lock.
func (r *managedREPL) handlePanelModalEvent(p *satellitePane, ev ui.Event) bool {
	m := p.panel.modal
	if m.todo != nil && r.handleTodoPanelEvent(m, ev) {
		return true
	}
	if m.context != nil {
		wasUsage := m.context.usageOpen
		if m.context.handleEvent(m, ev) {
			if p.own && m.context.usageOpen != wasUsage {
				r.panelScrollbar = scrollbar{}
				if r.scrollDrag.pane == "panel" {
					r.scrollDrag = scrollDragState{}
				}
			}
			return true
		}
	}
	page := max(1, m.visible-1)
	switch ev.ID {
	case "<Escape>", "<C-c>":
		r.endFloat(p, true)
		return true
	case "q":
		if p.own {
			return false
		}
		r.endFloat(p, true)
		return true
	case "<Enter>":
		if m.details != nil {
			r.endFloat(p, true)
			return true
		}
		return false
	case "<Up>":
		m.selected = max(0, m.selected-1)
	case "<Down>":
		m.selected = min(max(0, len(m.items)-1), m.selected+1)
	case "<MouseWheelUp>":
		m.selected = max(0, m.selected-3)
	case "<MouseWheelDown>":
		m.selected = min(max(0, len(m.items)-1), m.selected+3)
	case "<PageUp>":
		m.selected = max(0, m.selected-page)
	case "<PageDown>":
		m.selected = min(max(0, len(m.items)-1), m.selected+page)
	case "<Space>":
		if p.own {
			return false
		}
		m.selected = min(max(0, len(m.items)-1), m.selected+page)
	case "<Home>":
		m.selected = 0
	case "<End>":
		m.selected = max(0, len(m.items)-1)
	default:
		return false
	}
	m.settleListScroll(len(m.items), m.visible)
	return true
}
