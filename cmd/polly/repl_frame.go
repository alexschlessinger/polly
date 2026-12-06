package main

import (
	"image"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termfx"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termimg"
	ui "github.com/metaspartan/gotui/v5"
)

// Frame layout and rendering: the vertical split, widgets, and cursor placement.

// transcriptParagraph is a small, REPL-specific paragraph renderer. gotui's
// stock Paragraph clips from the top after wrapping, which hides the newest
// rows of a long assistant message exactly when follow-bottom matters most.
// This renderer wraps before clipping and can pin overflow to the bottom.
type transcriptParagraph struct {
	ui.Block
	Text      string
	TextStyle ui.Style
	PinBottom bool
	TopRow    int
	TotalRows int // when > 0, Rows is already sliced to the visible viewport
	Rows      [][]ui.Cell
	UseRows   bool
	// OverlayBottom, when non-empty, replaces the pane's bottom rows with the
	// scrolled-up activity ticker. Covered transcript rows remain reachable by
	// scrolling; the ticker never reflows them.
	OverlayBottom [][]ui.Cell
}

func newTranscriptParagraph() *transcriptParagraph {
	return &transcriptParagraph{
		Block:     *ui.NewBlock(),
		TextStyle: ui.Theme.Paragraph.Text,
		PinBottom: true,
	}
}

func (p *transcriptParagraph) Draw(buf *ui.Buffer) {
	p.Block.Draw(buf)
	if p.Inner.Dx() <= 0 || p.Inner.Dy() <= 0 {
		return
	}
	rows := p.Rows
	if !p.UseRows {
		rows = style.VisualRows(p.Text, p.TextStyle, p.Inner.Dx())
	}
	p.drawRows(buf, rows)
}

func (p *transcriptParagraph) drawRows(buf *ui.Buffer, rows [][]ui.Cell) {
	height := p.Inner.Dy()
	if height <= 0 || len(rows) == 0 {
		return
	}

	start := 0
	if p.TotalRows == 0 {
		if p.PinBottom && len(rows) > height {
			start = len(rows) - height
		} else if !p.PinBottom {
			start = p.TopRow
			if start < 0 {
				start = 0
			}
			if start > len(rows)-1 {
				start = len(rows) - 1
			}
		}
	}
	rows = rows[start:]
	if len(rows) > height {
		rows = rows[:height]
	}

	topPadding := 0
	if p.PinBottom && len(rows) < height {
		topPadding = height - len(rows)
	}
	for i, row := range rows {
		y := i + topPadding
		if y >= height {
			break
		}
		style.DrawCellRow(buf, p.Inner.Min.X, p.Inner.Min.Y+y, p.Inner.Dx(), row)
	}

	overlay := p.OverlayBottom
	if len(overlay) > height {
		overlay = overlay[len(overlay)-height:]
	}
	for i, row := range overlay {
		y := height - len(overlay) + i
		for x := 0; x < p.Inner.Dx(); x++ {
			buf.SetCell(ui.Cell{Rune: ' ', Style: ui.StyleClear}, image.Pt(x, y).Add(p.Inner.Min))
		}
		style.DrawCellRow(buf, p.Inner.Min.X, p.Inner.Min.Y+y, p.Inner.Dx(), row)
	}
}

// transcriptHeight returns the current usable line count of the transcript
// pane based on the live terminal dimensions. Used by scroll handlers so
// scroll deltas match what the user actually sees.
func (r *managedREPL) transcriptHeight() int {
	return max(1, r.frameLayoutFor(ui.TerminalDimensions()).transcriptHeight)
}

// frameLayout is the geometry of one frame: how the terminal height splits
// between the transcript, divider, composer, and status bar, and how the
// transcript splits sideways between the conversation and inspector chrome.
// Rendering and scroll handlers derive it the same way.
type frameLayout struct {
	width, height    int
	transcriptHeight int
	dividerRows      int
	inputRows        int
	statusRows       int
	chrome           chromeGeometry
}

// mainWidth is the wrap width of the conversation transcript: its pane when
// one is shown, otherwise the full terminal.
func (l frameLayout) mainWidth() int {
	if l.chrome.main.Empty() {
		return l.width
	}
	return l.chrome.main.Dx()
}

// footerRowCounts measures the bottom chrome rows (composer or docked form,
// divider rule, status row) for a w×h terminal without side effects. Caller
// holds m.mu.
func (r *managedREPL) footerRowCounts(w, h int) (inputRows, dividerRows, statusRows int) {
	m := r.model
	inputRows = m.inputRows()
	if !m.quiet {
		statusRows = 1
	}
	// The model form or ask dialog docks in the composer's place.
	if rows := m.dockedFormRows(w, h, statusRows); rows > 0 {
		inputRows = rows
	}
	if room := h - statusRows; room > 1 {
		inputRows = min(inputRows, room-1)
	} else {
		inputRows = 1
	}
	// The rule above the composer separates history from the input in every
	// session; in agent tabs it also carries the link back to the caller.
	dividerRows = dividerRowCount(h, inputRows, statusRows, m.quiet)
	return inputRows, dividerRows, statusRows
}

// frameLayoutFor splits a w×h terminal. The composer is the only region whose
// height follows its content, so it is measured first and then capped to what
// the fixed chrome leaves; the divider and logo drop out when short, and the
// transcript takes whatever remains. Caller must hold m.mu.
func (r *managedREPL) frameLayoutFor(w, h int) frameLayout {
	inputRows, dividerRows, statusRows := r.footerRowCounts(w, h)
	l := frameLayout{
		width:       w,
		height:      h,
		inputRows:   inputRows,
		dividerRows: dividerRows,
		statusRows:  statusRows,
	}
	content := h - l.inputRows - l.statusRows - l.dividerRows
	l.transcriptHeight = max(0, content)
	r.panes.footerRows = max(floatFooterRows, l.inputRows+l.statusRows+l.dividerRows)
	r.layoutOwnWindows(w, l.transcriptHeight)
	l.chrome = r.chromeGeometryFor(w, 0, l.transcriptHeight, l.dividerRows > 0)
	return l
}

// composerRow maps a row inside the composer to its screen row.
func (l frameLayout) composerRow(row int) int {
	return l.transcriptHeight + l.dividerRows + row
}

// transcriptViewport resolves which transcript display rows land on screen
// this frame. A pinned pane shows the last rows; an overlay ticker hides the
// bottom overlayRows. A pane with no room yields an empty window.
func (l frameLayout) transcriptViewport(totalRows, topRow int, pinBottom bool, overlayRows int) transcriptViewport {
	v := transcriptViewport{width: l.width}
	if l.transcriptHeight <= 0 || l.width <= 0 {
		return v
	}
	v.start = topRow
	if pinBottom {
		v.start = max(0, totalRows-l.transcriptHeight)
		if totalRows < l.transcriptHeight {
			v.topPadding = l.transcriptHeight - totalRows
		}
	}
	v.end = v.start + l.transcriptHeight - min(overlayRows, l.transcriptHeight)
	return v
}

// dividerRowCount reserves the rule above the composer, dropped entirely in
// quiet mode or when the terminal is too short to spare it.
func dividerRowCount(h, inputRows, statusRows int, quiet bool) int {
	if quiet || h-inputRows-statusRows < 2 {
		return 0
	}
	return 1
}

func (r *managedREPL) setupWidgets() {
	r.surface = newViewSurface()
	// gotui paragraphs default their TextStyle to ColorWhite, which forces
	// unstyled text (primary input, LLM responses) to white and ignores the
	// terminal theme. ColorClear (= tcell.ColorDefault) inherits the terminal's
	// default foreground instead, so text follows the theme like our accents do.
	r.transcriptW = newTranscriptParagraph()
	noBorder(&r.transcriptW.Block)
	r.transcriptW.TextStyle = ui.NewStyle(ui.ColorClear)

	r.dividerW = style.NewLiteralParagraph()
	noBorder(&r.dividerW.Block)
	r.dividerW.WrapText = false
	r.dividerW.TextStyle = ui.NewStyle(ui.ColorClear)

	r.inputW = style.NewLiteralParagraph()
	noBorder(&r.inputW.Block)
	r.inputW.WrapText = false
	r.inputW.TextStyle = ui.NewStyle(ui.ColorClear)

	r.statusW = style.NewLiteralParagraph()
	noBorder(&r.statusW.Block)
	r.statusW.WrapText = false
	r.modalW = newModalParagraph()
	// The model form docks under the rule without a border of its own.
	r.dockW = newModalParagraph()
	noBorder(&r.dockW.Block)
	r.refreshWidgetRoles()
}

// refreshWidgetRoles re-resolves the widget default styles that name theme
// roles; render calls it every frame, like modalParagraph.refreshRoles.
func (r *managedREPL) refreshWidgetRoles() {
	r.statusW.TextStyle = ui.NewStyle(chromeColor("muted"))
	r.modalW.refreshRoles()
}

// layout seats every widget for this frame from the layout's rectangles. The
// input row count varies with multi-line prompts and the inspector header
// with its content, so the group is rebuilt each render rather than sized
// once at setup. Pane bounds are absolute; transcript rows and disclosure x
// coordinates stay local to content.
func (r *managedREPL) layout(l frameLayout) {
	g := l.chrome
	group := r.rootGroup
	if group == nil {
		group = &frameGroup{Block: *ui.NewBlock()}
		noBorder(&group.Block)
		r.rootGroup = group
	} else {
		clear(group.items)
		group.items = group.items[:0]
	}
	group.SetRect(0, 0, l.width, l.height)
	add := func(w ui.Drawable, rect image.Rectangle) {
		if !rect.Empty() {
			setWidgetRect(w, rect)
			group.items = append(group.items, w)
		}
	}
	add(r.transcriptW, g.main)
	// The frame decides where the inspected view goes; the view only knows
	// its surface. A detached view's surface is placed by its own screen.
	if !r.viewDetached {
		r.surface.place(g.inner, g.edge)
	}
	if r.framed() && !g.floating {
		header, body, _ := r.surface.split()
		add(r.surface.header, header)
		add(r.surface.body, body)
	}
	if l.dividerRows > 0 {
		y := l.transcriptHeight
		add(r.dividerW, image.Rect(0, y, l.width, y+1))
	}
	add(r.inputW, image.Rect(0, l.composerRow(0), l.width, l.composerRow(l.inputRows)))
	if l.statusRows > 0 {
		add(r.statusW, image.Rect(0, l.height-1, l.width, l.height))
	}
	r.rootFlex = group
	r.chrome = g
}

// noBorder disables the visible border AND cancels the unconditional 1-cell
// Inner inset that Block.SetRect adds. Without negative padding, a 1-row
// borderless Paragraph collapses to zero inner rows and refuses to paint.
func noBorder(b *ui.Block) {
	b.Border = false
	b.PaddingLeft = -1
	b.PaddingRight = -1
	b.PaddingTop = -1
	b.PaddingBottom = -1
}

// highlightStreamCode starts the highlighting pass m's streaming code is
// waiting for, if one is and none is already out. The pass lexes off the
// loop and lands on it, and the loop paints after it lands. Caller holds
// m.mu.
func (r *managedREPL) highlightStreamCode(m *replModel) {
	cache := m.streamCodeCache
	pass := cache.NextHighlight()
	if pass == nil {
		return
	}
	r.background(func() {
		pass.Run()
		r.postUI(r.work.ctx, func() {
			m.mu.Lock()
			m.landCodeHighlight(cache, pass)
			m.mu.Unlock()
		})
	})
}

// codeHighlightPending reports whether the visible stream's code is still
// waiting for a highlighting pass.
func (r *managedREPL) codeHighlightPending() bool {
	r.model.mu.Lock()
	defer r.model.mu.Unlock()
	return r.model.streamCodeCache.HighlightPending()
}

func (r *managedREPL) render() {
	var renderStart time.Time
	if r.bench != nil && r.bench.measuring() && !r.bench.isPaused() && !r.quitting {
		renderStart = time.Now()
	}
	r.cancelWheelPaint()
	w, h := ui.TerminalDimensions()
	if w < 1 || h < 2 {
		return
	}
	// Run installs tracking before constructing image managers. Also accept
	// screens supplied directly by tests or another embedding of the REPL.
	ui.DefaultBackend.Screen = r.painter.track(ui.DefaultBackend.Screen)
	r.relayTabSignals()
	r.refreshSwarmActivities()
	r.syncViewPane()
	r.syncPanels()
	r.syncFloatLayout()
	r.syncHostAsks()
	r.syncWall()
	r.refreshInspector(w)
	r.refreshWall()
	imageCellWidth, imageCellHeight := 0, 0
	if r.images != nil {
		imageCellWidth, imageCellHeight = r.images.CellDimensions()
	}

	r.model.mu.Lock()
	r.model.status.agents, r.model.status.agentsStyled = r.agentsStatus()
	now := time.Now()
	r.model.expireAffordances(now)
	if r.bench != nil {
		r.model.streamTypewriter.SnapNext()
	}
	r.model.renderPendingMarkdownAt(now)
	transcriptEntries := len(r.model.transcript)
	r.highlightStreamCode(r.model)
	if r.model.imageCellWidth != imageCellWidth || r.model.imageCellHeight != imageCellHeight {
		r.model.imageCellWidth = imageCellWidth
		r.model.imageCellHeight = imageCellHeight
		r.model.visual.invalidate()
	}
	r.refreshOwnPanels(now)
	l := r.frameLayoutFor(w, h)
	mainWidth := l.mainWidth()
	r.model.refreshActiveTools()
	r.model.refreshStreamCursor()
	r.model.refreshDirtyReasoningRecords(mainWidth)
	// The pointer hovers what the last paint showed; its hint rides the
	// status row of this one.
	r.hover = r.hoverTargetAt(r.mousePosition)
	r.model.hoverHint = r.hover.hint
	input, curRow, curCol, editable := r.model.renderInputForTerminal(l.inputRows, w)
	if r.bench != nil && r.model.ed.Empty() && !r.model.hist.Searching() && r.model.approval == nil && r.model.cancelKey == "" {
		input, curRow, curCol, editable = r.bench.hudRow(w), 0, 0, false
	}
	var transcriptRows, overlay [][]ui.Cell
	var totalTranscriptRows, topRow int
	var pinTranscriptBottom bool
	var viewport transcriptViewport
	layoutTranscript := func() {
		transcriptRows, totalTranscriptRows, topRow, pinTranscriptBottom = r.model.paintTranscriptViewport(mainWidth, l.transcriptHeight, now)
		overlay = nil
		if ticker := r.model.activityTicker(totalTranscriptRows, topRow, l.transcriptHeight); ticker != "" {
			overlay = append(overlay, style.ParseCells(ticker, ui.NewStyle(ui.ColorClear)))
		}
		paneLayout := l
		paneLayout.width = mainWidth
		viewport = paneLayout.transcriptViewport(totalTranscriptRows, topRow, pinTranscriptBottom, len(overlay))
	}
	layoutTranscript()
	if !l.chrome.main.Empty() && r.ensureInlineToolOutputs(r.model, nil, viewport) {
		// Loading adds a row. Reflow once, but leave newly exposed artifacts
		// for the next paint rather than cascading reads through the history.
		layoutTranscript()
	}
	r.refreshStatusSpeed()
	status := r.model.statusRow(w)
	inspectorFocus := r.inspectorFocused() || r.frameSearching()
	divider := r.model.dividerRow(l, inspectorFocus)
	// A window that has the keys is drawn with the windows, not as a dialog.
	modalOpen, keysAway := r.dialogOpen(), r.dialogOpen() || r.focusedOwnWindow() != nil
	docked := modalOpen && (r.model.modal.modelForm != nil || r.model.modal.ask != nil)
	modalText, modalTitle := "", ""
	modalWidth, modalHeight := 0, 0
	if docked {
		modalWidth = w
		// A question docks in the composer's place like the setup form, so it
		// rises from the status bar instead of floating over the transcript.
		if r.model.modal.modelForm != nil {
			modalText = r.model.modal.modelForm.text(dockedFormMaxRows(h, l.statusRows), w)
		} else {
			modalText = r.model.modal.ask.text(dockedFormMaxRows(h, l.statusRows), w)
		}
		modalHeight = min(l.inputRows, strings.Count(modalText, "\n")+1)
	} else if modalOpen {
		if r.model.modal.refresh != nil {
			r.model.modal.refresh()
		}
		modalWidth = modalWidthForTerminal(w, r.model.modal.width)
		maxRows := max(1, h-8)
		if r.sessionsPicker != nil && r.sessionsPicker.modal == r.model.modal {
			// Reserve borders, a possible filter row, and two rows of air per side.
			maxRows = max(1, l.transcriptHeight-7)
		}
		if r.model.modal.helpLines != nil {
			// Leave breathing room inside the transcript, above the composer.
			maxRows = max(1, min(24, l.transcriptHeight*2/3)-5)
		}
		modalText = r.model.modal.text(maxRows, modalWidth)
		modalTitle = r.model.modal.title
		modalHeight = min(h, max(3, strings.Count(modalText, "\n")+3))
	}
	var title, progress string
	var programStatus termfx.ProgramStatusSnapshot
	if r.fx != nil {
		title = r.model.frameTitle()
		progress = r.model.frameProgress()
		programStatus = r.model.frameProgramStatus()
	}
	tabLabel, tabName := r.model.status.displayLabel(), r.model.status.contextName
	notices := r.model.takeNotices()
	focusKnown, focused := r.model.focusKnown, r.model.focused
	imagePlacements := r.model.visibleImagePlacements(viewport)
	r.model.imagePlacements = imagePlacements
	r.model.placeDisclosures(viewport)
	r.model.placeReferenceFiles(viewport)
	r.model.agentLinkPlacements = r.model.visibleAgentLinksInto(r.model.agentLinkPlacements[:0], viewport)
	r.model.toolOutputLinks = r.model.visibleToolOutputLinksInto(r.model.toolOutputLinks[:0], viewport, 0)
	var affordanceSpans []affordanceSpan
	idleCursor := r.affordanceW != nil && editable && !r.frameSearching() && !r.inspectorFocused() && r.model.idleAffordanceCursor(now)
	if r.affordanceW != nil {
		affordanceSpans = r.model.affordanceSpansInto(r.affordanceW.spans[:0], now, viewport, image.Pt(min(curCol, w-1), l.composerRow(curRow)), idleCursor)
	}
	referencePopup := r.model.referencePopupWidget(w, curCol, l.composerRow(curRow))
	windows, windowRects, windowImages := r.frameOwnWindows(imageCellWidth, imageCellHeight)
	r.model.mu.Unlock()
	if r.framed() {
		if l.chrome.main.Empty() {
			imagePlacements = nil
			visible := affordanceSpans[:0]
			for _, span := range affordanceSpans {
				if span.y >= l.transcriptHeight {
					visible = append(visible, span)
				}
			}
			affordanceSpans = visible
		}
		if l.chrome.floating {
			// The frame covers the conversation's cells, thumbnails and marks.
			imagePlacements = occludePlacements(imagePlacements, []image.Rectangle{l.chrome.frame})
			affordanceSpans = slices.DeleteFunc(affordanceSpans, func(span affordanceSpan) bool {
				return image.Rect(span.x, span.y, span.x+max(1, span.cols), span.y+1).Overlaps(l.chrome.frame)
			})
		}
		imagePlacements = append(imagePlacements, r.renderInspector(l.chrome.inner, r.viewGeometryFor(l.chrome, l.width))...)
		// While the inspector owns the keys, the composer shows no cursor.
		if r.frameSearching() || r.inspectorFocused() {
			editable = false
			idleCursor = false
		}
	} else {
		r.inspectorDragging = false
		// A detached view's surface belongs to whatever paints it.
		if !r.viewDetached {
			r.surface.buttons = nil
		}
	}
	notices = append(notices, r.takeHiddenNotices(focusKnown, focused)...)
	// Hitboxes are fresh now; the underline follows this frame's layout.
	r.model.mu.Lock()
	r.hover = r.hoverTargetAt(r.mousePosition)
	r.model.mu.Unlock()

	imagesChanged := false
	if len(windowRects) > 0 {
		// A window covers the thumbnails under it and places its own.
		imagePlacements = append(occludePlacements(imagePlacements, windowRects), windowImages...)
	}
	var modalRect image.Rectangle
	if modalOpen {
		x := (w - modalWidth) / 2
		y := (h - modalHeight) / 2
		if r.model.modal.helpLines != nil || (r.sessionsPicker != nil && r.sessionsPicker.modal == r.model.modal) {
			y = max(0, (l.transcriptHeight-modalHeight)/2)
		}
		if r.model.modal.details != nil {
			x = w - modalWidth
			y = max(0, h-1-modalHeight)
		}
		if docked {
			x, y = 0, l.composerRow(0)
		}
		modalRect = image.Rect(x, y, x+modalWidth, y+modalHeight)
		// Terminal images paint over the text layer, so only the thumbnails
		// the dialog covers give way; the rest stay on screen behind it.
		// The model keeps the unfiltered slice for hit-testing, so filter a copy.
		imagePlacements = slices.DeleteFunc(slices.Clone(imagePlacements), func(p termimg.Placement) bool {
			return p.Bounds().Overlaps(modalRect)
		})
	}
	if referencePopup != nil {
		// The popup is text-layer chrome sized to its rows: images give way
		// to its box and keep drawing in the cells beside it.
		imagePlacements = occludePlacements(imagePlacements, []image.Rectangle{referencePopup.Rectangle})
	}
	if r.images != nil {
		imagesChanged = r.images.Prepare(imagePlacements)
	}

	r.transcriptW.Rows = transcriptRows
	r.transcriptW.UseRows = true
	r.transcriptW.PinBottom = pinTranscriptBottom
	r.transcriptW.TopRow = topRow
	r.transcriptW.TotalRows = totalTranscriptRows
	r.transcriptW.OverlayBottom = overlay
	r.inputW.Text = input
	r.statusW.Text = status
	if docked {
		r.dockW.Text = modalText
		r.dockW.SetRect(modalRect.Min.X, modalRect.Min.Y, modalRect.Max.X, modalRect.Max.Y)
		r.model.modal.bounds = modalRect
		r.model.modal.listBounds = image.Rectangle{}
		r.modalScrollbar = scrollbar{}
	} else if modalOpen {
		x := modalRect.Min.X
		r.modalW.Text = modalText
		r.modalW.Title = modalTitle
		r.modalW.titleNotice = r.model.modal.titleNotice
		r.modalW.titleNoticeRole = r.model.modal.titleNoticeRole
		r.modalW.SetRect(modalRect.Min.X, modalRect.Min.Y, modalRect.Max.X, modalRect.Max.Y)
		// The dialog's scrollbar rides its own right border, like the
		// inspector's rides the frame edge.
		m := r.model.modal
		m.bounds = r.modalW.Rectangle
		listTop := r.modalW.Inner.Min.Y + m.bodyRows
		m.listBounds = image.Rect(r.modalW.Inner.Min.X, listTop, r.modalW.Inner.Max.X, min(r.modalW.Inner.Max.Y, listTop+m.visible))
		track := image.Rect(x+modalWidth-1, m.listBounds.Min.Y, x+modalWidth, m.listBounds.Max.Y)
		if m.inputMode {
			track = image.Rectangle{}
		}
		r.modalScrollbar = newScrollbar(track, len(m.filteredItems()), m.visible, m.top)
		r.modalScrollbar.hover = r.mousePositionKnown && r.mousePosition.In(track)
		r.modalScrollbar.dragging = r.scrollDrag.pane == "modal"
		r.modalW.scrollbar = r.modalScrollbar
	}
	r.dividerW.Text = divider

	r.layout(l)
	if !r.viewDetached {
		r.setInspectorScrollbar(r.mousePosition, r.mousePositionKnown)
	}
	syncThemeSurface()
	r.refreshWidgetRoles()
	cursorChanged := r.placeCursor(editable && !keysAway && !idleCursor, curCol, l.composerRow(curRow), w)
	var drawable ui.Drawable = r.rootFlex
	if modalOpen {
		if r.affordanceW != nil {
			r.affordanceW.cells = nil
			r.affordanceW.idleCursor = false
		}
	} else if r.affordanceW != nil {
		r.affordanceW.Drawable = r.rootFlex
		r.affordanceW.spans = affordanceSpans
		r.affordanceW.now = now
		r.affordanceW.idleCursor = idleCursor
		r.affordanceW.underlined = r.hovered
		drawable = r.affordanceW
	}
	drawable = r.refreshChrome(drawable, l)
	// The conversation, then the windows over it, then whatever owns the input.
	layers := append([]ui.Drawable{drawable}, windows...)
	if docked {
		layers = append(layers, r.dockW)
	} else if modalOpen {
		layers = append(layers, r.modalW)
	} else if referencePopup != nil {
		layers = append(layers, referencePopup)
	}
	painted := r.painter.draw(ui.DefaultBackend.Screen, layers...)
	hoverChanged := r.paintHover(ui.DefaultBackend.Screen)
	// Present the widget styles and underline together. Flushing the plain
	// frame first briefly erases the mark on every inspector refresh.
	if painted || cursorChanged || hoverChanged || imagesChanged {
		ui.DefaultBackend.Screen.Show()
	}
	if r.images != nil {
		r.images.Commit(imagesChanged)
	}

	// Window-level effects go out after the frame, on this same goroutine, so
	// their escapes serialize with tcell's own writes.
	if r.fx != nil {
		r.fx.SetTitle(title)
		r.fx.SetProgress(progress)
		r.fx.SetProgramStatus(programStatus)
		for _, body := range notices {
			r.fx.Notify("polly", body)
		}
	}
	r.titlePane(tabLabel, tabName)
	r.renderPanes()
	// A parked /screenshot captures this frame — the first one painted after the
	// command, which the composer has already left and its notice has not.
	r.finishPendingScreenshot()
	if r.bench != nil && !renderStart.IsZero() {
		if r.bench.recordRenderedFrame(renderStart, time.Since(renderStart), transcriptEntries, totalTranscriptRows, w, h) {
			r.bench.stop()
			r.requestQuit()
		}
	}
}

func modalWidthForTerminal(terminalWidth, preferred int) int {
	if preferred <= 0 {
		preferred = 64
	}
	width := min(preferred, terminalWidth)
	if terminalWidth > 4 {
		width = min(preferred, terminalWidth-4)
	}
	if terminalWidth >= 24 {
		width = max(24, width)
	}
	return width
}

// placeCursor positions (or hides) the hardware terminal cursor on the input
// row. The completed render flushes with Show(), which also emits the cursor
// state set here, so this must run before presenting the frame.
func (r *managedREPL) placeCursor(editable bool, cursorCol, rowY, width int) bool {
	screen := ui.DefaultBackend.Screen
	if screen == nil {
		return false
	}
	if !editable {
		if !r.painter.invalid && r.lastCursor.known && !r.lastCursor.visible {
			return false
		}
		r.lastCursor.known = true
		r.lastCursor.visible = false
		screen.HideCursor()
		return true
	}
	x := cursorCol
	if x > width-1 {
		x = width - 1
	}
	_, height := screen.Size()
	if rowY < 0 {
		rowY = 0
	}
	if height > 0 && rowY > height-1 {
		rowY = height - 1
	}
	if !r.painter.invalid && r.lastCursor.known && r.lastCursor.visible && r.lastCursor.x == x && r.lastCursor.y == rowY {
		return false
	}
	r.lastCursor.known = true
	r.lastCursor.visible = true
	r.lastCursor.x = x
	r.lastCursor.y = rowY
	screen.ShowCursor(x, rowY)
	return true
}
