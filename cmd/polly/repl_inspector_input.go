package main

import (
	"fmt"
	"image"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/sessions"
	ui "github.com/metaspartan/gotui/v5"
)

func (r *managedREPL) inspectorAction(action string) {
	if r.agentsInspectorAction(action) {
		return
	}
	if strings.HasPrefix(action, "swarm_") {
		section := strings.TrimPrefix(action, "swarm_")
		if section == "agents" {
			r.openAgentsInspector()
			return
		}
		target := tabViewTarget(r.visibleTab())
		target.kind = swarmViewKind
		target.item = section
		r.inspect(target)
		return
	}
	w := r.workspace()
	i := &w.inspector
	s := w.viewState(i.target)
	switch action {
	case "follow":
		s.follow = true
	case "root", "close":
		r.closeInspector()
	case "back":
		r.inspectorHistory(-1)
	case "forward":
		r.inspectorHistory(1)
	case "maximize":
		i.maximized = !i.maximized
	case "wider":
		r.resizeInspector(1)
	case "narrower":
		r.resizeInspector(-1)
	case "find":
		i.searching = true
		i.searchInput.SetText(s.search)
	case "parent":
		i.searching = false
		if i.target.kind == agentsViewKind {
			r.closeInspector()
			return
		}
		if i.target.kind != conversationViewKind {
			t := i.target
			if r.targetsVisibleTab(t) {
				r.closeInspector()
			} else {
				t.kind = conversationViewKind
				t.item = ""
				r.inspect(t)
			}
		} else {
			if r.targetsVisibleTab(i.target) {
				r.closeInspector()
				return
			}
			if i.position > 0 && i.history[i.position-1].kind == agentsViewKind && r.scoped == nil {
				selectedID := i.target.session.ID
				if selectedID == "" && i.target.session.Name != "" {
					selectedID = "name:" + i.target.session.Name
				}
				r.returnToAgents(selectedID)
				return
			}
			if v := i.current; v != nil && v.loading && v.info == nil {
				// The parent is unknown until the first read lands; that is
				// not the root, so do not close.
				return
			}
			if i.current != nil && i.current.info != nil && i.current.info.ParentID != "" && i.current.info.ParentID != r.visibleTab().viewID() {
				t := viewTarget{session: sessions.ViewTarget{ID: i.current.info.ParentID, Name: i.current.info.Metadata.Parent}}
				r.inspect(t)
			} else if r.scoped == nil {
				selectedID := i.target.session.ID
				if selectedID == "" && i.target.session.Name != "" {
					selectedID = "name:" + i.target.session.Name
				}
				r.returnToAgents(selectedID)
			} else {
				r.closeInspector()
			}
		}
	case "stop":
		target, scope := i.target, r.viewScope()
		r.workspaceActions = append(r.workspaceActions, func() { scope(func() { r.stopInspectedAgent(target) }) })
	case "resume":
		target, scope := i.target, r.viewScope()
		r.workspaceActions = append(r.workspaceActions, func() { scope(func() { r.resumeInspectedAgent(target) }) })
	case "review":
		r.reviewAgentApproval(i.target)

	}
}

func (r *managedREPL) inspectorScroll(delta int) {
	w := r.workspace()
	i := &w.inspector
	if i.current == nil || i.current.model == nil {
		return
	}
	s := w.viewState(i.target)
	height := max(1, r.surface.bodyHeight())
	rows := len(i.current.model.visual.rows)
	if s.follow {
		s.top = max(0, rows-height)
		s.lastRows = rows
	}
	s.top = max(0, min(max(0, rows-height), s.top+delta))
	s.follow = s.top >= max(0, rows-height)
}

func (r *managedREPL) inspectorFind() {
	w := r.workspace()
	i := &w.inspector
	s := w.viewState(i.target)
	s.search = i.searchInput.Text()
	i.searching = false
	if s.search == "" || i.current == nil || i.current.model == nil {
		return
	}
	rows := i.current.model.visual.rows
	needle := strings.ToLower(s.search)
	for n := 1; n <= len(rows); n++ {
		idx := (s.top + n) % len(rows)
		var b strings.Builder
		for _, cell := range rows[idx] {
			b.WriteRune(cell.Rune)
		}
		if strings.Contains(strings.ToLower(b.String()), needle) {
			s.top = idx
			s.follow = false
			s.lastRows = len(rows)
			return
		}
	}
}

// Main model is locked by the event dispatcher. Inspector projections are
// loop-owned; events cannot redirect root input merely by changing a view.
//
// These are the main screen's events. A framed view takes the ones that are
// its own (see handleFramedEvent); a view shown elsewhere gets its events from
// that screen, and here only the conversation's own links remain.
func (r *managedREPL) handleInspectorEvent(e ui.Event) bool {
	if e.ID == "<C-c>" || e.ID == "<C-z>" || r.model.pasting || e.ID == pasteStartID || e.ID == pasteEndID {
		return false
	}
	if r.framed() && r.handleFramedEvent(e) {
		return true
	}
	if e.Type == ui.MouseEvent && e.ID == "<MouseLeft>" {
		mouse, ok := e.Payload.(ui.Mouse)
		if !ok {
			return false
		}
		point := image.Pt(mouse.X, mouse.Y)
		// Links beside the inspector retarget it, and tool rows toggle
		// their inline output. Other outside clicks reach the surrounding
		// UI without dismissing the pane.
		if r.inspectViewAt(r.model, tabViewTarget(r.visibleTab()), point) {
			return true
		}
		if r.toggleToolOutputAt(r.model, point, nil) {
			return true
		}
	}
	return false
}

// viewSearchKey feeds a key to the view's open search prompt.
func (r *managedREPL) viewSearchKey(e ui.Event) bool {
	i := &r.workspace().inspector
	if !i.searching || e.Type != ui.KeyboardEvent {
		return false
	}
	switch e.ID {
	case "<Escape>":
		i.searching = false
	case "<Enter>":
		r.inspectorFind()
	case "<Backspace>":
		text := i.searchInput.Text()
		if text != "" {
			_, size := utf8.DecodeLastRuneInString(text)
			i.searchInput.SetText(text[:len(text)-size])
		}
	default:
		if !strings.HasPrefix(e.ID, "<") {
			i.searchInput.SetText(i.searchInput.Text() + e.ID)
		}
	}
	return true
}

// viewContentMouse applies a wheel turn or a click inside the view's surface.
func (r *managedREPL) viewContentMouse(e ui.Event, point image.Point) bool {
	if !point.In(r.surface.inner) {
		return false
	}
	switch e.ID {
	case "<MouseWheelUp>":
		r.inspectorScroll(-3)
		return true
	case "<MouseWheelDown>":
		r.inspectorScroll(3)
		return true
	case "<MouseLeft>":
		r.workspace().inspector.keyboardAction = ""
		r.activateInspectorPoint(point)
		return true
	}
	return false
}

// mutateInspectedView runs toggle against the inspected conversation with the
// view's scroll position seeded into the model, then carries the position and
// the expansion state back: both live in the view, which every later
// projection is re-applied from. Re-laying the blocks out moves rows without
// any new output, so the new-output baseline is re-seeded on the next paint.
// Reports whether toggle changed anything. Caller must hold r.model.mu.
func (r *managedREPL) mutateInspectedView(toggle func(*replModel) bool) bool {
	w := r.workspace()
	i := &w.inspector
	if i.current == nil || i.current.model == nil {
		return false
	}
	m := i.current.model
	s := w.viewState(i.target)
	m.followBottom, m.scrollAnchor = s.follow, s.top
	if !toggle(m) {
		return false
	}
	s.top, s.lastRows = m.scrollAnchor, -1
	rememberViewSections(m, s)
	return true
}

// inspectorFocused reports whether the navigation keys address the inspector.
// Focus is the frame's: a view on a screen of its own has that screen's keys.
func (r *managedREPL) inspectorFocused() bool {
	return r.framed() && r.workspace().inspector.focused
}

// Plain navigation keys address the focused inspector; otherwise they stay
// with the composer, whose history recall and paging they drive. Control-key
// editor shortcuts and text input always address the composer.
func (r *managedREPL) handleFocusedNavigation(e ui.Event) bool {
	if !r.inspectorFocused() || r.model.hist.Searching() {
		return false
	}
	return r.navigateView(e)
}

// viewHasKeys reports whether navigation keys reach the inspected view: a
// focused frame, or a screen of its own.
func (r *managedREPL) viewHasKeys() bool {
	return r.inspectorFocused() || r.viewDetached && r.workspace().inspector.open
}

// navigateView applies a navigation key to the inspected view.
func (r *managedREPL) navigateView(e ui.Event) bool {
	if e.Type != ui.KeyboardEvent {
		return false
	}
	i := &r.workspace().inspector
	if r.navigateInspectorActions(e.ID) {
		return true
	}
	if e.ID == "<Backspace>" {
		r.inspectorAction("parent")
		return true
	}
	if i.target.kind == swarmViewKind && r.navigateSwarmInspector(e.ID) {
		return true
	}
	if i.target.kind == conversationViewKind && e.ID == "<Left>" {
		r.inspectorAction("parent")
		return true
	}
	if i.target.kind == agentsViewKind && r.navigateAgentsInspector(e.ID) {
		return true
	}
	height := r.surface.bodyHeight()
	delta := 0
	switch e.ID {
	case "<Left>", "<Right>":
		return true
	case "<Enter>":
		// Read-only panes must not submit or deny a composer draft.
		return true
	case "<Up>":
		delta = -1
	case "<Down>":
		delta = 1
	case "<PageUp>":
		delta = -max(1, height/2)
	case "<PageDown>":
		delta = max(1, height/2)
	case "<Home>":
		s := r.workspace().viewState(i.target)
		s.top, s.follow = 0, false
		if i.current != nil && i.current.model != nil {
			s.lastRows = len(i.current.model.visual.rows)
		}
		return true
	case "<End>":
		r.inspectorAction("follow")
		return true
	default:
		return false
	}
	r.inspectorScroll(delta)
	return true
}

func (r *managedREPL) inspectViewAt(m *replModel, parent viewTarget, point image.Point) bool {
	for _, link := range m.agentLinkPlacements {
		if point.Y == link.Y && point.X >= link.X && point.X < link.X+link.Cols {
			if link.workflow != "" {
				m.toggleSettledAgents(link.recordID, link.workflow)
				return true
			}
			return r.inspectAgent(m, parent, link)
		}
	}
	return false
}

// activateInspectorPoint is shared by mouse and keyboard action activation.
func (r *managedREPL) activateInspectorPoint(point image.Point) {
	i := &r.workspace().inspector
	for _, b := range r.surface.buttons {
		if point.In(b.rect) {
			r.inspectorAction(b.action)
			return
		}
	}
	if point.Y < r.surface.inner.Min.Y+r.surface.headerRows {
		return
	}
	if i.current != nil && i.current.model != nil {
		m := i.current.model
		if r.inspectViewAt(m, i.target, point) {
			return
		}
		x := point.X - r.surface.inner.Min.X
		if r.mutateInspectedView(func(m *replModel) bool { return m.toggleDisclosureAt(x, point.Y, r.surface.inner.Dx()) }) {
			return
		}
		if r.toggleToolOutputAt(m, point, &i.target) {
			return
		}
		// Images carry absolute geometry; the existing viewer resolves them.
		for _, p := range m.imagePlacements {
			if point.In(image.Rect(p.X, p.Y, p.X+p.Cols, p.Y+p.Rows)) && p.Path != "" {
				path := p.Path
				r.workspaceActions = append(r.workspaceActions, func() { _ = r.openImage(path) })
				return
			}
		}
	}
}

var swarmInspectorSections = []string{"members", "tasks", "messages", "publications", "workflows", "integrations", "previews", "raw"}

// Inspector actions use the same visible hitboxes and activation path as the
// mouse. Identity, rather than an index or screen coordinate, survives repaint.
// Paging exposes further actions without trapping focus inside the inspector.
type inspectorKeyboardAction struct {
	key  string
	rect image.Rectangle
	// mark is what the selection underlines: the whole target, which for a
	// wrapped detail row runs past the one row rect addresses.
	mark image.Rectangle
}

func (r *managedREPL) inspectorKeyboardActions() []inspectorKeyboardAction {
	i := &r.workspace().inspector
	if !i.open || i.keyboardPaintedTarget != i.target.key() {
		return nil
	}
	var actions []inspectorKeyboardAction
	seen := map[string]bool{}
	addMarked := func(key string, rect, mark image.Rectangle) {
		rect = rect.Intersect(r.surface.inner)
		if seen[key] || rect.Empty() {
			return
		}
		seen[key] = true
		// Earlier targets own overlapping hitboxes, just as in the click path.
		for _, a := range actions {
			if rect.Min.In(a.rect) {
				return
			}
		}
		actions = append(actions, inspectorKeyboardAction{key, rect, mark.Intersect(r.surface.inner)})
	}
	add := func(key string, rect image.Rectangle) { addMarked(key, rect, rect) }
	for _, b := range r.surface.buttons {
		add("button:"+b.action, b.rect)
	}
	if i.current != nil && i.current.model != nil && i.current.target.key() == i.target.key() {
		m := i.current.model
		for _, link := range m.agentLinkPlacements {
			add(fmt.Sprintf("agent:%d:%d:%s", link.recordID, link.rowIndex, link.workflow), image.Rect(link.X, link.Y, link.X+link.Cols, link.Y+1))
		}
		for _, link := range m.toolOutputLinks {
			add(link.keyboardKey(), link.rect())
		}
		for _, kind := range disclosureKinds {
			for _, p := range m.disclosurePlacements[kind] {
				x := r.surface.inner.Min.X
				addMarked(p.keyboardKey(), p.rect(x), p.mark(x))
			}
		}
		for _, p := range m.imagePlacements {
			if p.Path != "" {
				body := r.surface.inner
				body.Min.Y += r.surface.headerRows
				add("image:"+p.Key, image.Rect(p.X, p.Y, p.X+p.Cols, p.Y+p.Rows).Intersect(body))
			}
		}
	}
	slices.SortStableFunc(actions, func(a, b inspectorKeyboardAction) int {
		if a.rect.Min.Y != b.rect.Min.Y {
			return a.rect.Min.Y - b.rect.Min.Y
		}
		return a.rect.Min.X - b.rect.Min.X
	})
	return actions
}

func (r *managedREPL) selectedInspectorAction() (inspectorKeyboardAction, bool) {
	i := &r.workspace().inspector
	if !r.viewHasKeys() || i.searching || i.keyboardTarget != i.target.key() || i.keyboardAction == "" {
		return inspectorKeyboardAction{}, false
	}
	for _, action := range r.inspectorKeyboardActions() {
		if action.key == i.keyboardAction {
			return action, true
		}
	}
	return inspectorKeyboardAction{}, false
}

func (r *managedREPL) navigateInspectorActions(key string) bool {
	i := &r.workspace().inspector
	selecting := i.keyboardAction != "" && i.keyboardTarget == i.target.key()
	cycle := key == "<S-Tab>" || key == "<Backtab>"
	if !cycle && !selecting {
		return false
	}
	switch key {
	case "<S-Tab>", "<Backtab>", "<Left>", "<Right>", "<Enter>":
	default:
		i.keyboardAction = ""
		return false
	}
	actions := r.inspectorKeyboardActions()
	index := -1
	if selecting {
		for n, a := range actions {
			if a.key == i.keyboardAction {
				index = n
				break
			}
		}
	}
	if key == "<Enter>" {
		// A disappearing action must not redirect Enter to a different control.
		if index >= 0 {
			r.activateInspectorPoint(actions[index].rect.Min)
		}
		i.keyboardAction = ""
		return true
	}
	if len(actions) == 0 {
		i.keyboardAction = ""
		return true
	}
	if index < 0 {
		index = 0
	} else if key == "<Left>" {
		index = (index + len(actions) - 1) % len(actions)
	} else {
		index = (index + 1) % len(actions)
	}
	i.keyboardAction, i.keyboardTarget = actions[index].key, i.target.key()
	return true
}

func (r *managedREPL) navigateSwarmInspector(key string) bool {
	if key != "<Left>" && key != "<Right>" {
		return false
	}
	i := &r.workspace().inspector
	index := slices.Index(swarmInspectorSections, i.target.item)
	if index < 0 {
		index = 0
	}
	if key == "<Left>" {
		index = max(0, index-1)
	} else {
		index = min(len(swarmInspectorSections)-1, index+1)
	}
	r.inspectorAction("swarm_" + swarmInspectorSections[index])
	return true
}
