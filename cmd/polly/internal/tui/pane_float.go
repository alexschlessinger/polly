package tui

import (
	"context"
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

// floatKind names a persistent companion panel hosted across multiplexers.
type floatKind int

const (
	floatChecklist floatKind = iota
	floatContext
	// floatView is the inspected view.
	floatView
)

// panelOrder is the canonical top-to-bottom column order for companion panels
// across every host (Polly's own screen, Rex, tmux, and Zellij).
var panelOrder = []floatKind{floatChecklist, floatView, floatContext}

// panelSpec describes one companion panel's persistent name, host title, and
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

// floatPanel is a panel's content: modal holds the dialog's rows and scroll
// position, built for owner's session, and page paints them.
type floatPanel struct {
	kind  floatKind
	modal *replModal
	owner *replModel
	page  *modalParagraph
}

// floatWant is the room a window asks for: columns and rows of text, within
// least and most shares of the tab's width and height. One that fills takes
// the height the others leave, and one at the bottom sits above the footer
// rather than under the tab's top.
type floatWant struct {
	columns, rows int
	least, most   [2]float64
	fill, bottom  bool
}

// The room each window asks for. The checklist adds a row per task.
var (
	checklistWant = floatWant{columns: 60, rows: 4, least: [2]float64{0.2, 0.1}, most: [2]float64{0.6, 0.7}}
	viewWant      = floatWant{columns: 100, least: [2]float64{0.4, 0.4}, most: [2]float64{0.6, 1}, fill: true}
	contextWant   = floatWant{columns: 54, rows: 34, least: [2]float64{0.2, 0.1}, most: [2]float64{0.6, 0.8}, bottom: true}

	panelSpecs = map[floatKind]panelSpec{
		floatChecklist: {kind: floatChecklist, name: "todo", label: "polly todo", want: checklistWant},
		floatView:      {kind: floatView, name: "agents", label: "polly view", want: viewWant},
		floatContext:   {kind: floatContext, name: "context", label: "polly context", want: contextWant},
	}
)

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
	return h.panels[kind]
}

// floatWindows is the right-hand column windows polly places, in canonical
// order from the top down: the checklist, the inspected view, the context
// popover. Windows the user has moved or docked are left out.
func (h *paneHost) floatWindows() []*satellitePane {
	var windows []*satellitePane
	for _, kind := range panelOrder {
		if p := h.panelOf(kind); p != nil && !p.loose && !p.docked && !p.isOwn() {
			windows = append(windows, p)
		}
	}
	return windows
}

// floatSpots is where each managed floating window belongs now, clearing
// footerRows at the bottom of polly's pane.
func (h *paneHost) floatSpots(footerRows int) ([]*satellitePane, [][4]float64) {
	windows := h.floatWindows()
	wants := make([]floatWant, len(windows))
	for n, p := range windows {
		wants[n] = p.want
	}
	width, height := ui.TerminalDimensions()
	spots := floatLayoutWithFooter(width, height, footerRows, wants)
	return windows, spots
}

// spotFor is where p, just added to the windows, opens.
func (h *paneHost) spotFor(p *satellitePane, footerRows int) [4]float64 {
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
	if todo := h.floatOf(floatChecklist); todo != nil && !todo.isOwn() {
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

// floatOf finds the open companion modal panel (Todo or Context) showing kind.
func (h *paneHost) floatOf(kind floatKind) *satellitePane {
	if kind == floatView {
		return nil
	}
	return h.panels[kind]
}

// closePanel closes the companion panel for kind and reports whether one was open.
// Caller holds the visible model's lock.
func (r *managedREPL) closePanel(kind floatKind) bool {
	p := r.panes.panelOf(kind)
	if p == nil {
		return false
	}
	r.endPanel(p, true)
	return true
}

// endPanel lets go of a companion panel, and of its modal unless polly's own
// screen is taking that over.
func (r *managedREPL) endPanel(p *satellitePane, wipe bool) {
	if p == nil {
		return
	}
	h := &r.panes
	if h.focused == p {
		r.yieldPanelKeys()
	}
	if h.panelOf(p.kind) == p {
		h.deletePanel(p.kind)
		h.noteTrace(p.kind, "close")
	}
	if wipe && p.panel != nil && p.panel.modal != nil {
		p.panel.modal.wipe()
	}
	r.endPane(p)
}

func (r *managedREPL) closePanels() {
	for _, kind := range panelOrder {
		r.closePanel(kind)
	}
}

// openModalPanel shows modal in a window with the room want asks for: one of the
// host's, floating or docked where the user keeps that panel docked, and
// with no host to give one a window of polly's own screen (see
// pane_own.go), which takes the keys as it opens. Caller holds the
// visible model's lock.
func (r *managedREPL) openModalPanel(kind floatKind, modal *replModal, want floatWant) {
	h := &r.panes
	token, err := newPaneToken()
	p := newSatellitePane(token)
	page := newModalParagraph()
	noBorder(&page.Block)
	p.kind = kind
	p.panel, p.want = &floatPanel{kind: kind, modal: modal, owner: r.model, page: page}, want
	h.setPanel(kind, p)
	if err != nil || !h.hosts(kind) || !r.startHostPanel(p) {
		r.makeOwnWindow(p)
		r.giveKeys(p)
	}
}

// startHostPanel asks the host outside polly's screen for p's window. False
// means it has none to give.
func (r *managedREPL) startHostPanel(p *satellitePane) bool {
	h := &r.panes
	if p.token == "" {
		tok, err := newPaneToken()
		if err != nil {
			return false
		}
		p.token = tok
	}
	p.state = panelOpening
	p.blockID = ""
	argv, err := r.paneProxyArgv(p.token)
	if err != nil {
		return false
	}
	token := p.token
	h.await(token)
	h.noteTrace(p.kind, "opening")
	if !r.hostWindow(p, argv, panelSpecs[p.kind].label, func(id string, err error) {
		if err != nil {
			if h.panelOf(p.kind) == p && p.token == token {
				r.failPanel(p, err)
			}
			return
		}
		if h.panelOf(p.kind) != p || p.token != token || p.isOwn() {
			// Closed, replaced, or fell back to own screen before host answered.
			r.closePaneBlock(id)
			return
		}
		p.blockID = id
		h.noteTrace(p.kind, "host_ok "+id)
		r.watchPaneConnect(p)
	}) {
		h.forget(token)
		return false
	}
	return true
}

// failPanel gives up on the host's windows of the kind that failed for this run
// (docked or floating): when a docked pane fails while floating windows remain
// available, it retries as a floating window; otherwise it falls back to
// polly's own screen. No lock is held.
func (r *managedREPL) failPanel(p *satellitePane, err error) {
	h := &r.panes
	if p != nil && (h.panelOf(p.kind) != p || p.isOwn()) {
		return
	}
	kind := floatView
	wasDocked := false
	if p != nil {
		kind = p.kind
		wasDocked = p.docked
		if p.connectTimer != nil {
			p.connectTimer.Stop()
			p.connectTimer = nil
		}
		h.forget(p.token)
		if p.blockID != "" {
			r.closePaneBlock(p.blockID)
			p.blockID = ""
		}
	}
	what := "floating window"
	switch {
	case p == nil:
		h.dockless, h.floatless, what = true, true, "pane"
	case wasDocked:
		h.dockless, what = true, "pane"
	default:
		h.floatless = true
	}
	h.noteTrace(kind, "host_fail "+what)
	name := h.opener.Words().Name
	if p != nil && wasDocked && h.hosts(kind) {
		if kind == floatView && (len(r.tabs) == 0 || !r.workspace().inspector.open) {
			r.closePanel(floatView)
			return
		}
		if tok, tokErr := newPaneToken(); tokErr == nil {
			p.token = tok
			p.docked = false
			if r.startHostPanel(p) {
				return
			}
		}
	}
	if kind == floatView || p == nil {
		r.closePanel(floatView)
		r.model.mu.Lock()
		r.model.appendNoticeLine(name + " " + what + " unavailable, showing the view here · " + err.Error())
		r.model.mu.Unlock()
		return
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
	for _, p := range r.panes.modalPanels() {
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
		if m.context != nil {
			// The window's terminal draws no images of ours.
			r.refreshContext(m, now, false)
		}
		if m.refresh != nil {
			m.refresh()
		}
		maxRows := max(1, height-1)
		if m.details == nil && !m.inputMode {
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
		if m.details == nil && !m.inputMode && width > 2 && m.visible > 0 {
			track := image.Rect(width-1, m.listBounds.Min.Y, width, m.listBounds.Max.Y)
			page.scrollbar = newScrollbar(track, len(m.filteredItems()), m.visible, m.top)
		} else {
			page.scrollbar = scrollbar{}
		}
		page.Text = title + "\n" + text
		r.model.mu.Unlock()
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
	for _, p := range r.panes.modalPanels() {
		if p.screen == nil && !p.isOwn() {
			continue
		}
		m := p.panel.modal
		if d := m.context; d != nil && d.wantsTick(now) {
			return true
		}
	}
	return false
}

// floatInput applies an event from a remote window's terminal to its panel.
// It reports whether anything may have changed.
func (r *managedREPL) floatInput(p *satellitePane, e paneEvent) bool {
	if e.lost {
		// The window is gone, usually closed in the host.
		p.blockID = ""
		r.panes.noteTrace(p.kind, "lost")
		r.closePanel(p.kind)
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
			if p.isOwn() && m.context.usageOpen != wasUsage {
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
		r.closePanel(p.kind)
		return true
	case "q":
		if p.isOwn() {
			return false
		}
		r.closePanel(p.kind)
		return true
	case "<Enter>":
		if m.details != nil {
			r.closePanel(p.kind)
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
		if p.isOwn() {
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
