package main

import (
	"fmt"
	"image"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/editor"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	rw "github.com/mattn/go-runewidth"
	ui "github.com/metaspartan/gotui/v5"
	"github.com/metaspartan/gotui/v5/widgets"
)

type replModalItem struct {
	label           string
	value           string
	identity        string // Stable session identity when its display changes.
	searchText      string // full text, independent of truncated display columns
	display         string
	selectedDisplay string
	// parent is the value of the item this one nests under; such an item
	// is listed only while its parent is expanded or a filter matches it.
	parent string
	// children counts the items nesting under this one.
	children   int
	nestDetail string
	groupOnly  bool // synthetic history groups toggle instead of opening a session
}

// replModal hosts lists, text input, and the provider/model/key draft form.
// It is intentionally display-only state: none of its text enters the composer,
// transcript, input history, or durable session metadata.
type replModal struct {
	titleNotice     string
	titleNoticeRole string
	title           string
	modelForm       *modelForm
	sandboxTry      *sandboxTryDialog
	ask             *askDialog
	login           *loginDialog
	items           []replModalItem
	selected        int
	top             int
	visible         int
	listBounds      image.Rectangle
	bounds          image.Rectangle
	width           int
	maxRows         int
	showCount       bool
	hideHelp        bool
	input           editor.Line
	inputMode       bool
	masked          bool
	helper          string
	// body is styled rows shown above the list (an approval's call block);
	// bodyRows is how many rows it took in the last text, list rows follow.
	body     []string
	bodyRows int
	// Non-nil details make a read-only popover above the status row. Plain
	// text is wrapped into display items at the current terminal width.
	details           []string
	detailsCacheValid bool
	detailsCacheWidth int
	detailsCacheEpoch uint64
	detailsCacheLines []string
	context           *contextPopover
	todo              *todoPanel
	sessions          *sessionsPicker
	helpLines         []string // searchable reference, centered above the composer
	helpCacheValid    bool
	helpCacheWidth    int
	helpCacheEpoch    uint64
	helpCacheNeedle   string
	helpCacheLines    []string
	// noReturnFocus suppresses returning host focus to polly on Enter submit
	// (for example, when picking a session that focuses another tab).
	// keepHostOnClose keeps the surrounding host window open across Enter/Esc
	// so in-place sub-dialogs (F2 title edit) swap back without flicker.
	noReturnFocus   bool
	keepHostOnClose bool
	// expanded holds the values of parent items whose children are listed.
	// Sharing the map across openings keeps the choice for the process.
	expanded    map[string]bool
	refresh     func()
	canSubmit   func(string) bool // false keeps the modal open
	onSubmit    func(string)
	onEditTitle func(string)
	onCancel    func()
	onDraft     func(string)
	// onSelect runs when a key moves the list selection to another value: the
	// theme picker previews with it.
	onSelect func(string)
}

// selectedValue is the value of the highlighted list row, "" for none.
func (m *replModal) selectedValue() string {
	if m == nil || m.inputMode {
		return ""
	}
	items := m.filteredItems()
	if len(items) == 0 {
		return ""
	}
	return items[min(max(m.selected, 0), len(items)-1)].value
}

func (m *replModal) wipe() {
	if m.context != nil {
		m.context.cancel()
	}
	if m.modelForm != nil {
		m.modelForm.wipe()
	}
	if m.sandboxTry != nil {
		m.sandboxTry.stop()
	}
	if m.ask != nil {
		m.ask.stop()
	}
	if m.login != nil {
		m.login.stop()
	}
	m.input.Zero()
}

func (m *replModal) filteredItems() []replModalItem {
	if m == nil || m.inputMode {
		return m.items
	}
	if m.helpLines != nil {
		return m.items
	}
	needle := strings.ToLower(strings.TrimSpace(m.input.Text()))
	if needle == "" {
		if !m.nested() {
			return m.items
		}
		out := make([]replModalItem, 0, len(m.items))
		parents := make(map[string]string, len(m.items))
		for _, item := range m.items {
			parents[item.value] = item.parent
		}
		var seen map[string]bool
		for _, item := range m.items {
			if item.parent == "" {
				out = append(out, item)
				continue
			}
			visible := true
			if seen == nil {
				seen = make(map[string]bool)
			} else {
				clear(seen)
			}
			for parent := item.parent; parent != ""; parent = parents[parent] {
				if seen[parent] || !m.expanded[parent] {
					visible = false
					break
				}
				seen[parent] = true
			}
			if visible {
				out = append(out, item)
			}
		}
		return out
	}
	// A filter reaches collapsed children too: it is how a name from a
	// spawn reply is found without knowing which parent to expand.
	out := make([]replModalItem, 0, len(m.items))
	for _, item := range m.items {
		if strings.Contains(strings.ToLower(item.label), needle) || strings.Contains(strings.ToLower(item.value), needle) || strings.Contains(strings.ToLower(item.searchText), needle) {
			out = append(out, item)
		}
	}
	return out
}

// nested reports whether any item nests under another.
func (m *replModal) nested() bool {
	for _, item := range m.items {
		if item.parent != "" {
			return true
		}
	}
	return false
}

// toggle expands or collapses the parent of the selected row. Right expands
// a parent; Left collapses a parent or, on a child, its parent, which then
// takes the selection. It reports whether the list changed.
func (m *replModal) toggle(expand bool) bool {
	items := m.filteredItems()
	if len(items) == 0 {
		return false
	}
	m.selected = max(0, min(m.selected, len(items)-1))
	item := items[m.selected]
	target := item.value
	if item.parent != "" && (!expand && !m.expanded[item.value] || item.children == 0) {
		if expand {
			return false
		}
		target = item.parent
	} else if item.children == 0 {
		return false
	}
	if m.expanded[target] == expand {
		return false
	}
	if m.expanded == nil {
		m.expanded = make(map[string]bool)
	}
	m.expanded[target] = expand
	for i, item := range m.filteredItems() {
		if item.value == target {
			m.selected = i
			break
		}
	}
	return true
}

// nestMarker names an item's collapsed or expanded children.
func (m *replModal) nestMarker(item replModalItem) string {
	if item.children == 0 {
		return ""
	}
	glyph := "▸"
	if m.expanded[item.value] {
		glyph = "▾"
	}
	noun := "agent"
	if strings.HasPrefix(item.value, "history:") {
		noun = "workflow"
	}
	if item.children != 1 {
		noun += "s"
	}
	marker := fmt.Sprintf("%s %d %s", glyph, item.children, noun)
	if item.nestDetail != "" {
		marker += " · " + item.nestDetail
	}
	return marker
}

// Keep the viewport current even when several wheel events arrive before a
// paint, so moving onto the scrollbar continues from the selected row.
func (m *replModal) settleListScroll(total, visible int) {
	if visible <= 0 {
		return
	}
	m.top = max(0, min(m.top, total-visible))
	if m.selected < m.top {
		m.top = max(0, m.selected)
	}
	if m.selected >= m.top+visible {
		m.top = max(0, m.selected-visible+1)
	}
}

func (m *replModal) text(maxRows, modalWidth int) string {
	if m.ask != nil {
		return m.ask.text(maxRows, modalWidth)
	}
	if m.helpLines != nil {
		m.refreshHelpItems(modalWidth)
	}
	if m.modelForm != nil {
		return m.modelForm.text(maxRows, modalWidth)
	}
	if m.sandboxTry != nil {
		return m.sandboxTry.text(maxRows, modalWidth)
	}
	if m.login != nil {
		return m.login.text(maxRows, modalWidth)
	}
	if m.todo != nil {
		m.todo.refreshItems(m, modalWidth)
	} else if m.context != nil {
		m.context.refreshItems(m, modalWidth)
	} else if m.details != nil {
		epoch := style.Epoch()
		if !m.detailsCacheValid || m.detailsCacheWidth != modalWidth || m.detailsCacheEpoch != epoch || !slices.Equal(m.detailsCacheLines, m.details) {
			m.items = nil
			for _, line := range m.details {
				for _, row := range style.VisualRows(style.Escape(line), ui.StyleClear, max(1, modalWidth-2)) {
					m.items = append(m.items, replModalItem{label: ui.CellsToString(row)})
				}
			}
			m.detailsCacheValid = true
			m.detailsCacheWidth = modalWidth
			m.detailsCacheEpoch = epoch
			m.detailsCacheLines = append([]string(nil), m.details...)
		}
	}
	if m.inputMode {
		value := m.input.Text()
		if m.masked {
			value = strings.Repeat("•", len([]rune(value)))
		}
		if value == "" {
			return userGutter() + style.Styled("type a value", "muted", "") + "\n\n" + centeredModalHelper(m.helper, modalWidth)
		}
		return userGutter() + style.Escape(value) + "\n\n" + centeredModalHelper(m.helper, modalWidth)
	}
	items := m.filteredItems()
	if len(items) == 0 {
		m.top, m.selected, m.visible = 0, 0, 0
		if m.hideHelp {
			return style.Styled("No matches", "muted", "")
		}
		return style.Styled("No matches", "muted", "") + "\n\n" + centeredModalHelper("type to filter · Esc back", modalWidth)
	}
	m.selected = max(0, min(m.selected, len(items)-1))
	start := 0
	visibleRows := maxRows
	if m.maxRows > 0 {
		visibleRows = min(visibleRows, m.maxRows)
	}
	usagePage := m.context != nil && m.context.usageOpen
	if usagePage {
		visibleRows = min(visibleRows, m.context.overviewRows)
	}
	// The list is a window over the items: it scrolls only as far as the
	// selection needs, so paging and the scrollbar keep a stable origin.
	m.settleListScroll(len(items), visibleRows)
	start = m.top
	end := min(len(items), start+visibleRows)
	m.visible = end - start
	lines := make([]string, 0, end-start+2)
	for i := start; i < end; i++ {
		prefix := "  "
		line := style.Escape(items[i].label)
		if items[i].display != "" {
			line = items[i].display
		}
		if m.details != nil || m.helpLines != nil {
			prefix = ""
			if m.details != nil && items[i].value != "" && i == m.selected {
				line = style.Styled(items[i].label, "accent", "bold")
			}
		} else if i == m.selected {
			prefix = style.Styled("›", "accent", "bold") + " "
			if items[i].selectedDisplay != "" {
				line = items[i].selectedDisplay
			} else {
				line = style.Styled(items[i].label, "accent", "bold")
			}
		}
		if marker := m.nestMarker(items[i]); marker != "" {
			line += "  " + style.Styled(marker, "muted", "")
		}
		lines = append(lines, prefix+line)
	}
	if usagePage {
		// Keep the overview's height even for a short list; long lists scroll
		// within that same viewport instead of growing the popup.
		for len(lines) < visibleRows {
			lines = append(lines, "")
		}
	}
	if m.details != nil {
		return strings.Join(lines, "\n")
	}
	filter := m.input.Text()
	footer := ""
	if m.showCount {
		count := ""
		if filter != "" {
			count = fmt.Sprintf("%d matches", len(items))
			if len(items) == 1 {
				count = "1 match"
			}
			filter = rw.Truncate("/"+filter, 10, "…")
		} else {
			if m.onEditTitle != nil {
				count = fmt.Sprintf("%d–%d/%d", start+1, end, len(items))
				filter = "filter"
			} else {
				count = fmt.Sprintf("%d–%d of %d", start+1, end, len(items))
				filter = "type filter"
			}
		}
		footer = count + " · " + filter + " · ↑↓ · Enter open"
		if m.onEditTitle != nil {
			footer += " · F2 edit title"
		}
		if m.nested() {
			footer += " · → agents"
		}
		footer += " · Esc"
	} else {
		if filter == "" {
			filter = "type to filter"
		}
		footer = filter + " · ↑/↓ select · Enter choose · Esc close"
	}

	if m.helpLines != nil {
		footer = "type to filter · ↑↓ / PgUp/PgDn scroll · Esc close"
		if query := m.input.Text(); query != "" {
			footer = "/" + query + " · ↑↓ scroll · Esc close"
		}
	}
	if !m.hideHelp {
		lines = append(lines, "", centeredModalHelper(footer, modalWidth))
	} else if m.input.Text() != "" {
		lines = append(lines, style.Styled(style.Escape("/"+m.input.Text()), "muted", ""))
	}
	m.bodyRows = 0
	if len(m.body) > 0 {
		m.bodyRows = len(m.body) + 1
		lines = append(append(append([]string(nil), m.body...), ""), lines...)
	}
	return strings.Join(lines, "\n")
}

func centeredModalHelper(text string, modalWidth int) string {
	padding := max(0, (modalWidth-2-rw.StringWidth(text))/2)
	return strings.Repeat(" ", padding) + style.Styled(text, "muted", "")
}

// modalParagraph clears its complete rectangle before drawing. This makes a
// ColorClear modal opaque while still honoring the terminal's own background.
type modalParagraph struct {
	*widgets.Paragraph
	scrollbar       scrollbar
	titleNotice     string
	titleNoticeRole string
}

func newModalParagraph() *modalParagraph {
	p := widgets.NewParagraph()
	p.TextStyle = ui.NewStyle(ui.ColorClear)
	p.WrapText = false
	p.BorderRounded = true
	m := &modalParagraph{Paragraph: p}
	m.refreshRoles()
	return m
}

// refreshRoles re-resolves the widget styles that name theme roles. They are
// resolved colors, not role names, so render refreshes them every frame and a
// theme change lands on the next paint.
func (p *modalParagraph) refreshRoles() {
	p.BorderStyle = ui.NewStyle(chromeColor("muted"))
	p.TitleStyle = ui.NewStyle(chromeColor("accent"), ui.ColorClear, ui.ModifierBold)
}

func (p *modalParagraph) Draw(buf *ui.Buffer) {
	for y := p.Min.Y; y < p.Max.Y; y++ {
		for x := p.Min.X; x < p.Max.X; x++ {
			buf.SetCell(ui.Cell{Rune: ' ', Style: ui.StyleClear}, image.Pt(x, y))
		}
	}
	p.Paragraph.Draw(buf)
	if p.titleNotice != "" {
		x := p.Min.X + 2 + rw.StringWidth(p.Title)
		notice := rw.Truncate(" "+p.titleNotice, max(0, p.Max.X-x-1), "…")
		buf.SetString(notice, ui.NewStyle(chromeColor(p.titleNoticeRole)), image.Pt(x, p.Min.Y))
	}
	style.RestoreLiterals(buf, p.Inner)
	p.scrollbar.draw(buf)
}

func (r *managedREPL) closeModal() {
	closed := r.model.modal
	// A review a turn waits on takes the place of the dialog that closed.
	r.model.modal, r.model.pendingModal = r.model.pendingModal, nil
	r.modalScrollbar = scrollbar{}
	if r.scrollDrag.pane == "modal" {
		r.scrollDrag = scrollDragState{}
	}
	if closed != nil {
		closed.wipe()
	}
}

func (r *managedREPL) openModal(modal *replModal) {
	// Native placements under the modal rect are dropped in render, so the
	// transcript's image logo and thumbnails cannot composite over the dialog.
	// A review a turn waits on waits again for the new dialog to close.
	// A non-modal panel that had the keys yields them and stays up behind it.
	r.yieldPanelKeys()
	if modal != nil && modal.sessions != nil {
		modal.sessions.external = false
		modal.sessions.width = 0
	}
	if current := r.model.modal; current != nil && current != modal && current.awaited() {
		r.model.pendingModal = current
	}
	r.model.modal = modal
}

// awaited reports whether a turn waits on the modal's answer. Such a modal is
// parked in pendingModal when another dialog opens over it, and restored when
// that one closes; replacing it would leave the turn waiting on nothing.
func (m *replModal) awaited() bool {
	if m == nil {
		return false
	}
	if m.ask != nil && !m.ask.answered {
		return true
	}
	return m.sandboxTry != nil && m.sandboxTry.review != nil && !m.sandboxTry.answered
}

// removeModalLocked removes modal from m wherever it lives: open on screen or
// in a hosted dialog panel, parked in m.pendingModal, or sitting on a
// background tab. It reports whether modal was found and removed. Caller holds
// m.mu.
func (r *managedREPL) removeModalLocked(m *replModel, modal *replModal, returnFocus bool) bool {
	if modal == nil {
		return false
	}
	if r.modalActive(modal) {
		r.closeDialog(modal, returnFocus)
		return true
	}
	if m == nil {
		return false
	}
	switch {
	case m.pendingModal == modal:
		m.pendingModal = nil
		return true
	case m.modal != modal:
		return false
	case m == r.model:
		r.closeModal()
		return true
	default:
		modal.wipe()
		m.modal, m.pendingModal = m.pendingModal, nil
		return true
	}
}

// renderDialogButtons renders a horizontal row of [ label ] buttons with the
// focused button highlighted, returning the styled row and per-button X spans.
func renderDialogButtons(labels []string, focus int) (string, [][2]int) {
	var b strings.Builder
	spans := make([][2]int, 0, len(labels))
	x := 0
	for i, label := range labels {
		marker, role, mod := "  ", "", ""
		if i == focus {
			marker, role, mod = "› ", "accent", "bold"
		}
		button := "[ " + label + " ]"
		b.WriteString(style.Styled(marker, "accent", "bold") + style.Styled(button, role, mod))
		x += 2
		w := rw.StringWidth(button)
		spans = append(spans, [2]int{x, x + w})
		x += w
	}
	return b.String(), spans
}

// hitDialogButton returns the button index containing column x, if any.
func hitDialogButton(spans [][2]int, x int) (int, bool) {
	for i, span := range spans {
		if x >= span[0] && x < span[1] {
			return i, true
		}
	}
	return -1, false
}

func formatSessionMessageCount(count int) string {
	unit := "msgs"
	if count == 1 {
		unit = "msg"
	}
	return turnfmt.HumanizeTokens(count) + " " + unit
}

func formatCompactDuration(d time.Duration) string {
	if d < time.Minute {
		return "now"
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// hostedDialogPane returns the open dialog satellitePane currently presenting
// m, if any.
func (r *managedREPL) hostedDialogPane(m *replModal) *satellitePane {
	if m == nil {
		return nil
	}
	for _, p := range r.panes.floats {
		if p.panel != nil && p.panel.dialog && p.panel.modal == m {
			return p
		}
	}
	return nil
}

// modalActive reports whether m is currently open either as the visible in-TUI
// modal or inside an open dialog panel.
func (r *managedREPL) modalActive(m *replModal) bool {
	return m != nil && (r.model != nil && r.model.modal == m || r.hostedDialogPane(m) != nil)
}

// modalActiveForModel reports whether m is active on owner (as its in-TUI
// modal) or inside an open dialog panel.
func (r *managedREPL) modalActiveForModel(owner *replModel, m *replModal) bool {
	if m == nil {
		return false
	}
	if owner != nil && owner.modal == m {
		return true
	}
	return r.hostedDialogPane(m) != nil
}

// hasActiveHostedDialog reports whether any transient external floating/popup
// dialog is currently open.
func (r *managedREPL) hasActiveHostedDialog() bool {
	for _, p := range r.panes.floats {
		if p.panel != nil && p.panel.dialog && !p.own && !p.docked {
			return true
		}
	}
	return false
}

// closeDialog closes m whether it is hosted in a dialog panel or open as
// r.model.modal. When returnFocus is true and m was hosted in an external
// non-popup window, keyboard focus returns to polly's own pane. Caller holds
// the relevant model lock.
func (r *managedREPL) closeDialog(m *replModal, returnFocus bool) {
	if m == nil {
		return
	}
	if p := r.hostedDialogPane(m); p != nil {
		shouldFocus := returnFocus && !p.popup && !p.own
		r.endFloat(p, true)
		if shouldFocus {
			r.focusHostPane(r.panes.block)
		}
		return
	}
	if r.model != nil && r.model.modal == m {
		r.closeModal()
	}
}

// dismissDialog is Escape / window close for m: preserves any typed draft,
// closes m, and invokes its cancel hook.
func (r *managedREPL) dismissDialog(m *replModal, returnFocus bool) {
	if m == nil {
		return
	}
	cancel := m.onCancel
	if m.onDraft != nil {
		m.onDraft(m.input.Text())
	}
	if m.keepHostOnClose {
		if p := r.hostedDialogPane(m); p != nil {
			if !returnFocus {
				// The host window itself disappeared: close without reopening.
				r.endFloat(p, true)
				return
			}
			if cancel != nil {
				cancel()
			}
			if r.hostedDialogPane(m) != nil {
				r.closeDialog(m, returnFocus)
			}
			return
		}
	}
	r.closeDialog(m, returnFocus)
	if cancel != nil {
		cancel()
	}
}

// dismissModal is Escape: the dialog keeps its typed draft, closes, and runs
// its cancel hook. A click outside the painted dialog dismisses it the same
// way.
func (r *managedREPL) dismissModal() {
	r.dismissDialog(r.model.modal, false)
}

func (r *managedREPL) handleModalEvent(e ui.Event) bool {
	return r.handleModalEventFor(r.model.modal, e, false)
}

func (r *managedREPL) handleModalEventFor(m *replModal, e ui.Event, hosted bool) bool {
	if m == nil || m.onSelect == nil {
		return r.handleModalKeyFor(m, e, hosted)
	}
	before := m.selectedValue()
	handled := r.handleModalKeyFor(m, e, hosted)
	// Still open and on another row: Enter and Escape closed it instead.
	if r.modalActive(m) {
		if after := m.selectedValue(); after != "" && after != before {
			m.onSelect(after)
		}
	}
	return handled
}

func (r *managedREPL) handleModalKeyFor(m *replModal, e ui.Event, hosted bool) bool {
	if m == nil {
		return false
	}
	if e.ID == "<C-z>" {
		r.requestSuspend()
		return true
	}
	if e.ID == "<C-c>" {
		// Ctrl-C dismisses like Escape: the cancel hook runs, so a picker
		// that previews on the whole screen puts the previous look back.
		r.dismissDialog(m, hosted)
		return true
	}
	if m.modelForm != nil {
		return r.handleModelFormEventFor(m.modelForm, e, hosted)
	}
	if m.ask != nil {
		return r.handleAskEvent(m.ask, e)
	}
	if m.sandboxTry != nil {
		return r.handleSandboxTryEvent(m.sandboxTry, e)
	}
	if m.login != nil {
		return r.handleLoginEventFor(m.login, e, hosted)
	}
	if m.helpLines != nil && m.scrollHelp(e.ID) {
		return true
	}
	if e.Type == ui.MouseEvent {
		mouse, ok := e.Payload.(ui.Mouse)
		if !ok {
			return true
		}
		point := image.Pt(mouse.X, mouse.Y)
		if !hosted && e.ID == "<MouseLeft>" && !m.bounds.Empty() && !point.In(m.bounds) {
			// A click outside the painted dialog dismisses it and does nothing
			// else.
			r.dismissDialog(m, false)
			return true
		}
		if m.inputMode {
			return true
		}
		switch e.ID {
		case "<MouseWheelUp>":
			m.selected = max(0, m.selected-3)
			m.settleListScroll(len(m.filteredItems()), m.visible)
		case "<MouseWheelDown>":
			m.selected = max(0, min(len(m.filteredItems())-1, m.selected+3))
			m.settleListScroll(len(m.filteredItems()), m.visible)
		case "<MouseLeft>":
			if m.details != nil || m.helpLines != nil || !point.In(m.listBounds) {
				return true
			}
			index := m.top + mouse.Y - m.listBounds.Min.Y
			if index >= 0 && index < len(m.filteredItems()) {
				m.selected = index
				return r.handleModalEventFor(m, ui.Event{Type: ui.KeyboardEvent, ID: "<Enter>"}, hosted)
			}
		}
		return true
	}
	if m.details != nil {
		// Details own input without editing the underlying draft or filtering
		// the displayed values. Only navigation and dismissal are meaningful.
		switch e.ID {
		case "<Enter>":
			r.closeDialog(m, hosted)
			return true
		case "<Escape>", "<Up>", "<Down>", "<PageUp>", "<PageDown>", "<Home>", "<End>", "<C-r>":
		default:
			return true
		}
	}
	// Input dialogs use the same editing motions as the composer. Keep list
	// navigation in the modal switch below.
	if m.inputMode && handleModalInputKey(&m.input, e.ID) {
		return true
	}
	switch e.ID {
	case "<M-p>":
		if !hosted && m.sessions != nil && r.panes.docks != nil {
			width, height := ui.TerminalDimensions()
			if width >= splitThreshold && height >= 2*ownWindowMinRows {
				r.toggleDock(floatSessions)
				r.model.modal, r.model.pendingModal = r.model.pendingModal, nil
				r.modalScrollbar = scrollbar{}
				if r.scrollDrag.pane == "modal" {
					r.scrollDrag = scrollDragState{}
				}
				r.reopenSessionsAfterDockToggle(m)
				return true
			}
		}
	case "<PageUp>", "<PageDown>", "<Home>", "<End>":
		if !m.inputMode {
			switch e.ID {
			case "<PageUp>":
				m.selected -= max(1, m.visible-1)
			case "<PageDown>":
				m.selected += max(1, m.visible-1)
			case "<Home>":
				m.selected = 0
			case "<End>":
				m.selected = len(m.filteredItems()) - 1
			}
			m.selected = max(0, min(m.selected, len(m.filteredItems())-1))
		}
	case "<Escape>":
		if p := r.hostedDialogPane(m); p != nil && p.docked && m.sessions != nil && m.input.Text() != "" {
			m.input.Clear()
			m.selected = 0
			return true
		}
		r.dismissDialog(m, hosted)
	case "<Up>":
		if !m.inputMode {
			m.selected = max(0, m.selected-1)
		}
	case "<Down>":
		if !m.inputMode {
			m.selected = max(0, min(len(m.filteredItems())-1, m.selected+1))
		}
	case "<Enter>":
		value := m.input.Text()
		if !m.inputMode {
			items := m.filteredItems()
			if len(items) == 0 {
				return true
			}
			m.selected = max(0, min(m.selected, len(items)-1))
			value = items[m.selected].value
			if items[m.selected].groupOnly {
				m.toggle(!m.expanded[value])
				return true
			}
		}
		if m.canSubmit != nil && !m.canSubmit(value) {
			return true
		}
		submit := m.onSubmit
		p := r.hostedDialogPane(m)
		if p != nil && p.docked && m.sessions != nil {
			// A docked Sessions sidebar stays open when switching sessions.
			m.input.Clear()
			if submit != nil {
				submit(value)
			}
			return true
		}
		if p != nil && m.keepHostOnClose {
			if submit != nil {
				submit(value)
			}
			if r.hostedDialogPane(m) != nil {
				r.closeDialog(m, hosted && !m.noReturnFocus)
			}
			return true
		}
		shouldFocus := hosted && !m.noReturnFocus && p != nil && !p.popup && !p.own
		r.closeDialog(m, false)
		if submit != nil {
			submit(value)
		}
		if shouldFocus && !r.hasActiveHostedDialog() && r.panes.asked == nil {
			r.focusHostPane(r.panes.block)
		}
	case "<Right>", "<Left>":
		if !m.inputMode {
			m.toggle(e.ID == "<Right>")
		}
	case "<F2>":
		if m.inputMode || m.onEditTitle == nil {
			break
		}
		items := m.filteredItems()
		if len(items) == 0 {
			return true
		}
		m.selected = max(0, min(m.selected, len(items)-1))
		editTitle := m.onEditTitle
		value := items[m.selected].value
		if !hosted {
			r.closeModal()
		}
		editTitle(value)
	case "<C-j>":
		if m.inputMode && m.onDraft != nil {
			m.input.Insert('\n')
		}
	case "<Backspace>", "<C-h>":
		m.input.Backspace()
		m.selected = 0
	default:
		if ch, ok := printableRune(e); ok {
			m.input.Insert(ch)
			m.selected = 0
		}
	}
	return true
}

func handleModalInputKey(input *editor.Line, key string) bool {
	switch key {
	case "<Left>":
		input.Left()
	case "<Right>":
		input.Right()
	case "<Home>", "<C-a>":
		input.Home()
	case "<End>", "<C-e>":
		input.End()
	case "<Up>":
		input.Up()
	case "<Down>":
		input.Down()
	case "<C-u>":
		input.KillToStart()
	case "<C-k>":
		input.KillToEnd()
	case "<C-w>":
		input.DeleteWordBackward()
	case "<M-d>":
		input.DeleteWordForward()
	case "<M-b>":
		input.WordLeft()
	case "<M-f>":
		input.WordRight()
	case "<Delete>":
		input.DeleteForward()
	default:
		return false
	}
	return true
}
