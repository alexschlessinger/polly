package main

import (
	"image"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termimg"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/swarm"
	"github.com/gdamore/tcell/v3"
	rw "github.com/mattn/go-runewidth"
	ui "github.com/metaspartan/gotui/v5"
)

type inspectorHeaderLayout struct {
	text    string
	buttons []inspectorButton
	rows    int
}

// The header owns both its visible spans and their click targets. Its measured
// height is also the transcript's origin, including after search.
type inspectorHeaderBuilder struct {
	width, col int
	origin     image.Point
	lines      []string
	buttons    []inspectorButton
}

func (b *inspectorHeaderBuilder) newline() {
	b.lines = append(b.lines, "")
	b.col = 0
}

func (b *inspectorHeaderBuilder) write(text, color, modifier, action string) {
	if b.col >= b.width {
		return
	}
	if len(b.lines) == 0 {
		b.newline()
	}
	text = rw.Truncate(text, max(0, b.width-b.col), "…")
	cols := rw.StringWidth(text)
	if cols == 0 {
		return
	}
	row := len(b.lines) - 1
	b.lines[row] += style.Styled(text, color, modifier)
	if action != "" {
		at := b.origin.Add(image.Pt(b.col, row))
		rect := image.Rect(at.X, at.Y, at.X+cols, at.Y+1)
		// Adjacent spans with one action are one control, so a title and its
		// back chevron share a hitbox.
		if n := len(b.buttons); n > 0 && b.buttons[n-1].action == action && b.buttons[n-1].rect.Min.Y == at.Y && b.buttons[n-1].rect.Max.X == at.X {
			b.buttons[n-1].rect.Max.X = rect.Max.X
		} else {
			b.buttons = append(b.buttons, inspectorButton{rect, action})
		}
	}
	b.col += cols
}

func (b *inspectorHeaderBuilder) item(text, color, modifier, action string) {
	if b.col > 0 {
		if b.col+1+rw.StringWidth(text) > b.width {
			b.newline()
		} else {
			b.write(" ", "", "", "")
		}
	}
	b.write(text, color, modifier, action)
}

// link adds a clickable word: accent when enabled, muted and inert when not,
// and the attention color when it is the action the row exists for.
func (b *inspectorHeaderBuilder) link(label, action string, enabled, selected bool) {
	color, modifier := "accent", ""
	if !enabled {
		color, action = "muted", ""
	} else if selected {
		color, modifier = "active", "bold"
	}
	b.item(label, color, modifier, action)
}

func (b *inspectorHeaderBuilder) inlineLink(label, action string, enabled, selected bool) {
	color, modifier := "accent", ""
	if !enabled {
		color, action = "muted", ""
	} else if selected {
		color, modifier = "active", "bold"
	}
	b.write(label, color, modifier, action)
}

func (b *inspectorHeaderBuilder) rule() {
	if b.width <= 0 {
		return
	}
	b.newline()
	b.write(strings.Repeat("─", b.width), "muted", "", "")
}

type inspectorHeaderAction struct {
	label, action     string
	enabled, selected bool
}

// title renders a single-line title with optional right-aligned muted status.
func (b *inspectorHeaderBuilder) title(name, right string) {
	b.newline()
	rightW := rw.StringWidth(right)
	if rightW > 0 && b.width-rightW-2 >= 4 {
		room := b.width - rightW - 2
		b.write(rw.Truncate(name, room, "…"), "accent", "bold", "parent")
		b.write(strings.Repeat(" ", max(2, b.width-rightW-b.col)), "", "", "")
		b.write(right, "muted", "", "")
		return
	}
	b.write(rw.Truncate(name, max(1, b.width), "…"), "accent", "bold", "parent")
}

// agentTitle renders the strictly 1-line single-agent header:
// "‹ Name · Action      status"
// It never wraps onto a second content row; on narrow panes the name truncates
// first, then the right-aligned status yields so actions stay reachable.
func (b *inspectorHeaderBuilder) agentTitle(name string, actions []inspectorHeaderAction, status, statusColor string, warn bool) {
	b.newline()
	if b.width <= 0 {
		return
	}
	const backPrefix = "‹ "
	const backWidth = 2

	actionsWidth := 0
	for _, a := range actions {
		actionsWidth += 3 + rw.StringWidth(a.label) // " · " + label
	}
	statusWidth := rw.StringWidth(status)
	showStatus := statusWidth > 0 && b.width-actionsWidth-statusWidth-2 >= backWidth+2
	reserved := actionsWidth
	if showStatus {
		reserved += statusWidth + 2
	}
	if b.width-reserved >= backWidth+1 {
		nameRoom := b.width - reserved - backWidth
		b.write(backPrefix, "accent", "bold", "parent")
		b.write(rw.Truncate(name, nameRoom, "…"), "accent", "bold", "parent")
		for _, a := range actions {
			b.write(" · ", "muted", "", "")
			b.inlineLink(a.label, a.action, a.enabled, a.selected)
		}
		if showStatus {
			pad := max(2, b.width-statusWidth-b.col)
			b.write(strings.Repeat(" ", pad), "", "", "")
			text, clock := splitWarnedTail(status, warn)
			b.write(text, statusColor, "", "")
			b.write(clock, "active", "", "")
		}
		return
	}
	// Very narrow pane: keep the back target on row 0 and fit actions inline.
	if b.width >= backWidth+1 {
		b.write(backPrefix+"…", "accent", "bold", "parent")
	} else {
		b.write("‹", "accent", "bold", "parent")
	}
	for _, a := range actions {
		need := 3 + rw.StringWidth(a.label)
		if b.col+need > b.width {
			break
		}
		b.write(" · ", "muted", "", "")
		b.inlineLink(a.label, a.action, a.enabled, a.selected)
	}
}

func (b *inspectorHeaderBuilder) agentsHeader(entries map[string]agentsInspectorEntry) {
	b.newline()
	if b.width <= 0 {
		return
	}
	b.write("Agents", "code", "bold", "")
	parts := agentsHeaderSummary(entries)
	if len(parts) == 0 {
		return
	}
	summaryWidth := 0
	for n, part := range parts {
		if n > 0 {
			summaryWidth += 3 // " · "
		}
		summaryWidth += rw.StringWidth(part.text)
	}
	if b.col+2+summaryWidth > b.width {
		return
	}
	b.write(strings.Repeat(" ", b.width-summaryWidth-b.col), "", "", "")
	for n, part := range parts {
		if n > 0 {
			b.write(" · ", "muted", "", "")
		}
		b.write(part.text, part.color, "", "")
	}
}

func (b *inspectorHeaderBuilder) layout(height int) inspectorHeaderLayout {
	rows := min(max(0, height), len(b.lines))
	bounds := image.Rectangle{Min: b.origin, Max: b.origin.Add(image.Pt(b.width, rows))}
	buttons := make([]inspectorButton, 0, len(b.buttons))
	for _, button := range b.buttons {
		if !button.rect.Empty() && button.rect.In(bounds) {
			buttons = append(buttons, button)
		}
	}
	return inspectorHeaderLayout{strings.Join(b.lines[:rows], "\n"), buttons, rows}
}

// Called during paint with no model locks held. Availability comes from the
// owning runtime, never the display projection, and does not activate a runtime.
func (r *managedREPL) inspectorHeader(width, height, x, y int) inspectorHeaderLayout {
	w := r.workspace()
	i := &w.inspector
	b := inspectorHeaderBuilder{width: max(0, width), origin: image.Pt(x, y)}
	root := r.visibleTab()
	isRoot := r.targetsVisibleTab(i.target)

	if i.searching {
		// Search temporarily replaces the 1-line header above the rule.
		b.newline()
		b.write("Find: ", "accent", "", "")
		hint := "  Enter find · Esc cancel"
		room := width - b.col - 1
		if room-rw.StringWidth(hint) >= 8 {
			room -= rw.StringWidth(hint)
		} else {
			hint = ""
		}
		b.write(rw.TruncatePrefix(i.searchInput.Text(), max(0, room), "…")+"▏", "", "", "")
		b.write(hint, "muted", "", "")
		b.rule()
		return b.layout(height)
	}

	switch {
	case i.target.kind == agentsViewKind:
		var entries map[string]agentsInspectorEntry
		if state := w.viewState(i.target); state.agents != nil && state.agents.entries != nil {
			entries = state.agents.entries
		} else {
			entries = r.agentsInspectorEntries()
		}
		b.agentsHeader(entries)
		b.rule()

	case i.target.kind == swarmViewKind:
		sep := func() {
			if b.col > 0 {
				b.write(" ·", "muted", "", "")
			}
		}
		b.newline()
		if p, ok := r.parentPresentation(root); ok {
			b.item(p.Display, "muted", "", "")
			sep()
		}
		b.link("Agents", "swarm_agents", true, false)
		for _, name := range swarmInspectorSections {
			sep()
			b.link(name, "swarm_"+name, true, i.target.item == name)
		}
		b.rule()

	case i.target.kind == conversationViewKind && !isRoot:
		name := i.target.session.Name
		if i.current != nil && i.current.info != nil && i.current.info.Metadata != nil {
			name = sessions.DisplayLabel(i.current.info.Metadata)
		}
		if name == "" {
			name = "Conversation"
		}
		owner := r.rootTab(root)
		if snapshot := owner.swarmSnapshot; snapshot != nil && snapshot.Members[i.target.session.ID] != nil {
			member := snapshot.Members[i.target.session.ID]
			owner.model.mu.Lock()
			approval := owner.model.memberNeedsApproval(member.ID)
			owner.model.mu.Unlock()
			canControl := r.inspectedSwarm(i.target) != nil
			busy := agentExecutionBusy(snapshot, member)
			var actions []inspectorHeaderAction
			if canControl && busy && member.Control != swarm.MemberControlStopped {
				actions = append(actions, inspectorHeaderAction{"Stop", "stop", true, false})
			}
			if canControl && !busy && member.Control == swarm.MemberControlStopped {
				actions = append(actions, inspectorHeaderAction{"Resume", "resume", true, false})
			}
			if canControl && approval {
				actions = append(actions, inspectorHeaderAction{"Approve", "review", true, true})
			}
			p := swarm.MemberState(snapshot, member)
			status, warn := agentPanelStatus(snapshot, member, p, owner.swarmActivities[member.ID], approval, time.Now())
			statusColor := "muted"
			if approval || p.Attention {
				statusColor = "active"
			}
			b.agentTitle(name, actions, status, statusColor, warn)
		} else {
			busy, canceling, approval := false, false, false
			outcome := turnfmt.OutcomeNone
			if tab := r.inspectionTab(i.target); tab != nil && tab != root {
				m := tab.model
				m.mu.Lock()
				busy, canceling, approval = m.busy, m.canceling, m.approval != nil
				outcome = m.lastOutcome
				m.mu.Unlock()
			} else if i.current != nil && i.current.model != nil {
				outcome = i.current.model.lastOutcome
			}
			var actions []inspectorHeaderAction
			if busy {
				actions = append(actions, inspectorHeaderAction{"Stop", "stop", !canceling, false})
			}
			if approval {
				actions = append(actions, inspectorHeaderAction{"Approve", "review", true, true})
			}
			status := ""
			statusColor := "muted"
			switch {
			case r.heldElsewhere(i.target):
				status = "read-only"
			case approval:
				status, statusColor = "approval", "active"
			case busy:
				status = "running"
			case outcome != turnfmt.OutcomeNone:
				status = turnfmt.OutcomeLabel(outcome)
			case i.current != nil && i.current.info != nil && i.current.info.Metadata != nil && i.current.info.Metadata.SpawnOutcome != "":
				status = agentShortPresentationStatus(spawnOutcomeState(i.current.info.Metadata.SpawnOutcome), false)
			}
			b.agentTitle(name, actions, status, statusColor, false)
		}
		b.rule()

	case i.target.kind == conversationViewKind && isRoot:
		name := i.target.session.Name
		if i.current != nil && i.current.info != nil && i.current.info.Metadata != nil {
			name = sessions.DisplayLabel(i.current.info.Metadata)
		}
		if name == "" {
			name = "Conversation"
		}
		right := ""
		if p, ok := r.parentPresentation(root); ok && tabHasSwarm(root) && parentInformative(p) {
			right = p.Display
		}
		b.title(name, right)
		b.rule()
	}

	return b.layout(height)
}

type inspectorButton struct {
	rect   image.Rectangle
	action string
}

// renderInspector projects the inspected view into inner, the area its
// surface is about to be placed at, wrapped for g. The header is measured
// first; the body takes the rows beneath it.
func (r *managedREPL) renderInspector(inner image.Rectangle, g viewGeometry) []termimg.Placement {
	w := r.workspace()
	i := &w.inspector
	if !i.open {
		r.surface.buttons = nil
		return nil
	}
	i.keyboardPaintedTarget = i.target.key()
	x, y, paneHeight := inner.Min.X, inner.Min.Y, inner.Dy()
	header := r.inspectorHeader(g.width, paneHeight, x, y)
	r.surface.header.Text = header.text
	r.surface.buttons = header.buttons
	r.surface.headerRows = header.rows
	rows := style.VisualRows("Loading…", ui.StyleClear, g.width)
	v := i.current
	agent := r.inspectingAgent()
	if v != nil && v.model != nil {
		// While a refreshed projection is loading, the previous model still
		// has to fit the current pane (especially during divider dragging).
		state := w.viewState(i.target)
		if agent {
			rememberViewPosition(v.model, state)
			// Running calls the owning runtime reported tick here: nothing
			// else paints an inspected display.
			v.model.refreshActiveTools()
		}
		rows = v.model.paintTranscriptRows(g.width)
		if agent {
			restoreViewPosition(v.model, state)
		}
	}
	s := w.viewState(i.target)
	height := max(0, paneHeight-r.surface.headerRows)
	seedBaseline := s.lastRows < 0
	// The bottom overlay holds the new-output notice.
	noticeRows := 0
	settleViewport := func() transcriptViewport {
		// Seed the new-output baseline from a settled paint; a stale model shown
		// while a fresh projection loads must not count as the starting point.
		if s.lastRows < 0 && v != nil && v.model != nil && !v.loading {
			s.lastRows = len(rows)
		}
		// A re-wrap at another width changes the row count without any new
		// output. Carry the baseline across by proportion: a fully seen view
		// stays fully seen, and unseen rows stay unseen.
		if s.lastRows >= 0 && s.lastWidth > 0 && s.lastWidth != g.width && s.lastTotal > 0 && len(rows) != s.lastTotal {
			s.lastRows = min(s.lastRows, s.lastTotal) * len(rows) / s.lastTotal
		}
		if s.follow {
			s.top = max(0, len(rows)-height)
			if v != nil && v.model != nil && !v.loading {
				s.lastRows = len(rows)
			}
		} else {
			s.top = min(s.top, max(0, len(rows)-1))
		}
		s.lastWidth, s.lastTotal = g.width, len(rows)
		pin := s.follow && (i.target.kind == conversationViewKind || len(rows) > height)
		r.surface.body.Rows, r.surface.body.TopRow, r.surface.body.PinBottom = rows, s.top, pin
		r.surface.body.OverlayBottom, noticeRows = nil, 0
		if i.target.kind != agentsViewKind && !s.follow && s.lastRows >= 0 && len(rows) > s.lastRows {
			r.surface.body.OverlayBottom = [][]ui.Cell{style.ParseCells(style.Styled("↓ new output · End to follow", "accent", ""), ui.StyleClear)}
			noticeRows = 1
		}
		layout := frameLayout{width: g.width, transcriptHeight: height}
		viewport := layout.transcriptViewport(len(rows), s.top, pin, noticeRows)
		viewport.logoRows = y + r.surface.headerRows
		return viewport
	}
	viewport := settleViewport()
	if v != nil && v.model != nil && height > 0 && r.ensureInlineToolOutputs(v.model, &i.target, viewport) {
		rows = v.model.paintTranscriptRows(g.width)
		if agent {
			restoreViewPosition(v.model, s)
		}
		if seedBaseline {
			s.lastRows = -1
		}
		// Account for Loading once; never cascade another load pass this paint.
		viewport = settleViewport()
	}
	if noticeRows > 0 {
		row := y + paneHeight - noticeRows
		r.surface.buttons = append(r.surface.buttons, inspectorButton{image.Rect(x, row, x+g.width, row+1), "follow"})
	}
	if v == nil || v.model == nil {
		return nil
	}
	m := v.model
	if i.target.kind == agentsViewKind {
		for row, action := range v.agentsActions {
			if action != "" && viewport.contains(row) {
				y := viewport.screenY(row)
				r.surface.buttons = append(r.surface.buttons, inspectorButton{image.Rect(x, y, x+g.width, y+1), action})
			}
		}
	}
	placements := m.visibleImagePlacements(viewport)
	for n := range placements {
		placements[n].X += x
		placements[n].Key = "inspector:" + i.target.key() + ":" + placements[n].Key
	}
	m.imagePlacements = placements
	m.agentLinkPlacements = m.visibleAgentLinks(viewport)
	for n := range m.agentLinkPlacements {
		m.agentLinkPlacements[n].X += x
	}
	m.placeDisclosures(viewport)
	m.toolOutputLinks = m.visibleToolOutputLinks(viewport, x)
	return placements
}

// viewSurface is where the inspected view is shown: the area its content
// occupies on a screen, and what the last paint seated there. The view's
// header, rows, buttons and scrollbar address the surface and nothing around
// it, so whatever provides the area decides only where it is. Today that is
// the frame polly paints beside the conversation (see repl_chrome.go).
type viewSurface struct {
	// inner holds the header rows and the body beneath them. track is the
	// column beside the body that carries the scrollbar thumb, empty when the
	// surface has no room for one. Both are absolute on the surface's screen,
	// as of the last paint.
	inner, track image.Rectangle

	header *style.LiteralParagraph
	// headerRows is how many of inner's rows the header took.
	headerRows int
	body       *transcriptParagraph
	// buttons are the last paint's click targets, absolute like inner.
	buttons   []inspectorButton
	scrollbar scrollbar
}

func newViewSurface() viewSurface {
	s := viewSurface{body: newTranscriptParagraph(), header: style.NewLiteralParagraph()}
	noBorder(&s.body.Block)
	s.body.UseRows = true
	noBorder(&s.header.Block)
	s.header.WrapText = false
	return s
}

// place seats the surface for a frame.
func (s *viewSurface) place(inner, track image.Rectangle) {
	s.inner, s.track = inner, track
}

// split divides the surface into the header, the body beneath it, and the
// scrollbar track beside the body.
func (s *viewSurface) split() (header, body, track image.Rectangle) {
	if s.inner.Empty() {
		return
	}
	rows := max(0, min(s.headerRows, s.inner.Dy()))
	header = image.Rect(s.inner.Min.X, s.inner.Min.Y, s.inner.Max.X, s.inner.Min.Y+rows)
	body = image.Rect(s.inner.Min.X, header.Max.Y, s.inner.Max.X, s.inner.Max.Y)
	if !s.track.Empty() {
		track = image.Rect(s.track.Min.X, body.Min.Y, s.track.Max.X, body.Max.Y)
	}
	return header, body, track
}

// bodyHeight is the rows left for the view under its header; it can be
// negative before the first paint.
func (s *viewSurface) bodyHeight() int {
	return s.inner.Dy() - s.headerRows
}

// chromeColor resolves a semantic color role from the parser's map, so the
// chrome uses the same terminal palette slots as the transcript.
func chromeColor(name string) ui.Color {
	color, _ := style.Color(name)
	return color
}

func screenCell(screen tcell.Screen, pt image.Point, cell ui.Cell) {
	s := cell.Style
	style := tcell.StyleDefault.Foreground(s.Fg).Background(s.Bg).
		Bold(s.Modifier&ui.ModifierBold != 0).Dim(s.Modifier&ui.ModifierDim != 0).
		Reverse(s.Modifier&ui.ModifierReverse != 0).Italic(s.Modifier&ui.ModifierItalic != 0).
		StrikeThrough(s.Modifier&tcell.AttrStrikeThrough != 0).Blink(s.Modifier&ui.ModifierBlink != 0)
	screen.SetContent(pt.X, pt.Y, cell.Rune, nil, style)
}

type edgeCell struct {
	point image.Point
	base  ui.Cell
}

// inspectorBorder caches the inspector's static perimeter independently of
// transcript size. Only a geometry change rebuilds the cells.
type inspectorBorder struct {
	rect  image.Rectangle
	cells []edgeCell
	// masks are screen cells another element owns, which the border skips.
	masks []image.Rectangle
}

func (b *inspectorBorder) geometry(rect image.Rectangle) {
	if rect == b.rect {
		return
	}
	b.rect, b.cells = rect, b.cells[:0]
	if rect.Dx() < 2 || rect.Dy() < 2 {
		return
	}
	add := func(x, y int, ch rune) {
		b.cells = append(b.cells, edgeCell{point: image.Pt(x, y), base: ui.Cell{Rune: ch, Style: ui.NewStyle(chromeColor("muted"))}})
	}
	for x := rect.Min.X; x < rect.Max.X; x++ {
		ch := '─'
		if x == rect.Min.X {
			ch = '╭'
		}
		if x == rect.Max.X-1 {
			ch = '╮'
		}
		add(x, rect.Min.Y, ch)
	}
	for y := rect.Min.Y + 1; y < rect.Max.Y; y++ {
		ch := '│'
		if y == rect.Max.Y-1 {
			ch = '╯'
		}
		add(rect.Max.X-1, y, ch)
	}
	for x := rect.Max.X - 2; x >= rect.Min.X; x-- {
		ch := '─'
		if x == rect.Min.X {
			ch = '╰'
		}
		add(x, rect.Max.Y-1, ch)
	}
	for y := rect.Max.Y - 2; y > rect.Min.Y; y-- {
		add(rect.Min.X, y, '│')
	}
}

func (b *inspectorBorder) masked(pt image.Point) bool {
	for _, rect := range b.masks {
		if pt.In(rect) {
			return true
		}
	}
	return false
}

func (b *inspectorBorder) draw(buf *ui.Buffer) {
	for _, cell := range b.cells {
		if !b.masked(cell.point) {
			buf.SetCell(cell.base, cell.point)
		}
	}
}
