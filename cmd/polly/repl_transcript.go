package main

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/markdown"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/typewriter"
	ui "github.com/metaspartan/gotui/v5"
)

// The transcript: entry owners, the assistant stream, row layout, and scrolling.

// setTranscriptText replaces entry index's text. Every in-place transcript
// write goes through here or setTranscriptEntry, so the visual cache is
// always marked stale by the write itself rather than by each caller.
func (m *replModel) setTranscriptText(index int, text string) {
	m.transcript[index].text = text
	m.visual.invalidate()
}

// setTranscriptEntry replaces entry index's text and image list together.
func (m *replModel) setTranscriptEntry(index int, text string, images []style.Image) {
	m.setTranscriptText(index, text)
	m.setTranscriptImages(index, images)
}

// setTranscriptImages replaces entry index's image list.
func (m *replModel) setTranscriptImages(index int, images []style.Image) {
	if len(images) == 0 {
		m.transcript[index].images = nil
	} else {
		m.transcript[index].images = append([]style.Image(nil), images...)
	}
	m.visual.invalidate()
}

func (m *replModel) deleteTranscriptEntry(index int) {
	m.turnTrailers.deleteLine(index)
	if record, ok := m.reasoningRecords.deleteLine(index); ok {
		if i := slices.Index(m.reasoningOrder, record.id); i >= 0 {
			m.reasoningOrder = slices.Delete(m.reasoningOrder, i, i+1)
		}
		if m.turnReasoningID == record.id {
			m.resetCurrentThinking()
		}
	}
	if record, ok := m.toolDisclosures.deleteLine(index); ok && m.turnToolDisclosureID == record.id {
		m.turnToolDisclosureID = 0
	}
	m.transcript = slices.Delete(m.transcript, index, index+1)
	if len(m.affordances.queued) > 0 {
		queued := make(map[int]queuedAffordance, len(m.affordances.queued))
		for i, q := range m.affordances.queued {
			if i < index {
				queued[i] = q
			} else if i > index {
				queued[i-1] = q
			}
		}
		m.affordances.queued = queued
	}
	for i := range m.queue {
		if !m.queue[i].transcriptShown {
			continue
		}
		switch {
		case m.queue[i].transcriptIndex == index:
			m.queue[i].transcriptShown = false
		case m.queue[i].transcriptIndex > index:
			m.queue[i].transcriptIndex--
		}
	}
	m.visual.invalidate()
}

// appendLine appends a pre-rendered transcript entry (may contain inline
// style markup). A non-assistant boundary first settles any active assistant
// block so pending fence text and provider terminal newlines cannot leak across
// notices, warnings, tools, or user turns.
func (m *replModel) appendLine(s string) {
	if m.currentAssistant >= 0 && m.currentAssistant < len(m.transcript) {
		m.finishAssistantBlock("")
	}
	m.appendTranscriptEntry(s)
	m.currentAssistant = -1
}

// appendTranscriptEntry grows the transcript and returns the new entry's
// index; every transcript append goes through here.
func (m *replModel) appendTranscriptEntry(text string) int {
	m.transcript = append(m.transcript, transcriptEntry{text: text, activityTurn: m.activityTurn})
	m.visual.invalidate()
	return len(m.transcript) - 1
}

func (m *replModel) typewriterVisible() bool {
	return m.affordancesVisible() && m.busy && !m.canceling && m.followBottom
}

func (m *replModel) resetAssistantStream() {
	m.streamRaw.Reset()
	m.streamShown = 0
	m.streamTypewriter = typewriter.Assistant{}
	m.streamCodeCache = nil
}

// appendAssistant accumulates streamed model output into the current
// assistant entry. Provider chunk frequency never determines paint frequency;
// the event loop renders the accumulated prefix once per visible frame.
func (m *replModel) appendAssistant(text string) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	if text == "" {
		return
	}
	if m.currentAssistant < 0 || m.currentAssistant >= len(m.transcript) {
		// Start a fresh assistant entry (currentAssistant is reset to -1 by any
		// intervening non-assistant line), so the builder starts empty too.
		m.resetAssistantStream()
		m.currentAssistant = m.appendTranscriptEntry("")
		m.transcript[m.currentAssistant].assistant = true
	}
	m.streamRaw.WriteString(text)
	m.streamTypewriter.Received(time.Now(), m.typewriterVisible())
}

// renderPendingMarkdown runs only for a visible paint, never on a provider
// callback or when a hidden child settles. Caller holds m.mu.
func (m *replModel) renderPendingMarkdown() {
	m.renderPendingMarkdownAt(time.Now())
}

func (m *replModel) renderPendingMarkdownAt(now time.Time) {
	if m.markdownPending {
		for i := range m.transcript {
			entry := &m.transcript[i]
			if entry.markdown == "" {
				continue
			}
			if entry.codeCache == nil {
				entry.codeCache = &markdown.CodeCache{}
			}
			rendered, images, _, sized := markdown.RenderWithWidth(entry.markdown, m.imageBaseDir, false, entry.codeCache, m.markdownWidth)
			// Only a rendering that depends on width keeps its source (and
			// highlighting) for re-rendering when the pane resizes.
			entry.markdownSource = ""
			if sized {
				entry.markdownSource = entry.markdown
			} else {
				entry.codeCache = nil
			}
			entry.markdown, entry.markdownWidth = "", m.markdownWidth
			m.setTranscriptEntry(i, rendered, images)
		}
		m.markdownPending = false
	}
	m.renderAssistantStream(now)
}

// renderAssistantStream renders the visible (holdback-trimmed) prefix of the
// streaming message through goldmark into its entry. An unchanged visible
// prefix skips the re-render, so a chunk that only extends a held-back token
// costs nothing.
func (m *replModel) renderAssistantStream(now time.Time) {
	if m.currentAssistant < 0 || m.currentAssistant >= len(m.transcript) {
		return
	}
	raw := m.streamRaw.String()
	visible := raw[:markdown.SafeVisibleLen(raw)]
	if len(visible) != m.streamShown || m.transcript[m.currentAssistant].text == "" || m.transcript[m.currentAssistant].markdownWidth != m.markdownWidth {
		m.streamShown = len(visible)
		if m.streamCodeCache == nil {
			m.streamCodeCache = &markdown.CodeCache{Background: true}
		}
		rendered, images, _, _ := markdown.RenderWithWidth(visible, m.imageBaseDir, true, m.streamCodeCache, m.markdownWidth)
		m.transcript[m.currentAssistant].markdownWidth = m.markdownWidth
		m.setTranscriptEntry(m.currentAssistant, rendered, images)
	}
	entry := &m.transcript[m.currentAssistant]
	// Captions and reserved thumbnail rows arrive as a unit, never as a
	// growing partial image slot beneath the typing caret.
	if m.streamTypewriter.Update(entry.text, now, m.typewriterVisible() && len(entry.images) == 0) {
		m.visual.invalidate()
	}
}

// landCodeHighlight installs a background highlighting pass the event loop
// started for cache (see highlightStreamCode). The stream may have settled
// or restarted since, in which case the pass lands in a cache no stream
// renders from, or not at all. Caller holds m.mu.
func (m *replModel) landCodeHighlight(cache *markdown.CodeCache, pass *markdown.Highlight) {
	if cache.Install(pass) && cache == m.streamCodeCache {
		// The visible prefix may not have changed: render it again anyway.
		m.streamShown = -1
	}
}

// finishAssistantBlock closes the semantic assistant block that is currently
// streaming. Provider-owned terminal newlines are removed here so layout—not
// arbitrary chunk boundaries—owns the space between turns. Internal markdown
// whitespace is preserved. label, when non-empty, records that the visible
// partial block was not committed to session history.
func (m *replModel) finishAssistantBlock(label string) bool {
	if m.currentAssistant < 0 || m.currentAssistant >= len(m.transcript) {
		return false
	}
	idx := m.currentAssistant
	content := strings.TrimRight(m.streamRaw.String(), "\r\n")
	if strings.TrimSpace(content) == "" {
		content = ""
		m.deleteTranscriptEntry(idx)
	} else {
		m.transcript[idx].markdown = content
		m.transcript[idx].codeCache = m.streamCodeCache
		m.markdownPending = true
		m.visual.invalidate()
	}
	m.currentAssistant = -1
	m.resetAssistantStream()
	if label != "" && content != "" {
		m.appendLine("  " + style.Styled(label, "muted", ""))
		m.outcomeLabeled = true
	}
	return content != ""
}

// labelTurnOutcome appends the turn's outcome label ("canceled/failed · …")
// unless the closing assistant block already carried it. Exactly one outcome
// label lands per settled turn with visible output.
func (m *replModel) labelTurnOutcome(label string) {
	if m.outcomeLabeled || !m.turnHasOutput {
		return
	}
	m.appendLine("  " + style.Styled(label, "muted", ""))
	m.outcomeLabeled = true
}

func userGutter() string {
	return style.Styled(string(style.UserGutterGlyph)+" ", "accent", "bold")
}

func formattedUserPrompt(p string) string {
	lines := strings.Split(p, "\n")
	for i, line := range lines {
		lines[i] = userGutter() + style.Escape(line)
	}
	return strings.Join(lines, "\n")
}

func (m *replModel) appendUserPrompt(p string) {
	m.assignment = p
	m.appendLine(formattedUserPrompt(p))
	m.notePrompt(len(m.transcript)-1, p)
	m.userPromptSeen = true
}

// notePrompt records that entry index echoes prompt p for the turn about to
// start, so the turn can find its own row again when it settles.
func (m *replModel) notePrompt(index int, p string) {
	m.transcript[index].promptLines = strings.Count(p, "\n") + 1
	m.pendingPrompt = index + 1
}

// markTurnPrompt gives the turn that has just started its echoed prompt, if
// one was echoed for it.
func (m *replModel) markTurnPrompt() {
	if i := m.pendingPrompt - 1; i >= 0 && i < len(m.transcript) {
		m.transcript[i].promptTurn = m.activityTurn
	}
	m.pendingPrompt = 0
}

// promptWithTrailer puts a settled turn's time at the right edge of the
// prompt's last text row, two columns clear of the words. A row with no room
// for it is left as the reader wrote it: the time is dropped before a prompt
// is clipped or wrapped anew, so settling a turn never moves a row.
func (m *replModel) promptWithTrailer(entry *transcriptEntry, text string, width int) string {
	field := m.promptTrailerField(*entry.trailer)
	if field.Raw == "" || entry.promptLines < 1 || width < 1 {
		return text
	}
	lines := strings.Split(text, "\n")
	last := entry.promptLines - 1
	if last >= len(lines) {
		return text
	}
	rows, _ := style.WrapCellRows(style.ParseCells(lines[last], ui.StyleClear), width)
	used := 0
	if n := len(rows); n > 0 {
		used = style.CellsWidth(rows[n-1])
	}
	if used+2+style.TextWidth(field.Raw) > width {
		// The transcript says how an unfinished turn ended on a row of its
		// own; here the word goes before the time does.
		if field.Elapsed == "" || field.Elapsed == field.Raw || used+2+style.TextWidth(field.Elapsed) > width {
			return text
		}
		field = turnfmt.DockField{Raw: field.Elapsed, Rendered: style.Styled(field.Elapsed, "muted", "")}
	}
	lines[last] += strings.Repeat(" ", width-used-style.TextWidth(field.Raw)) + field.Rendered
	return strings.Join(lines, "\n")
}

// userPromptBlankRow reports whether the echoed user prompt at entry index
// takes a blank row beneath it. Inline activity is the space between a prompt
// and what follows it — a thought, tool, agent, or image disclosure already
// separates the two — so only a prompt that nothing of the sort follows needs
// one. Without it a reply lands directly under the prompt's last row and the
// two read as one block. Caller must hold m.mu.
func (m *replModel) userPromptBlankRow(index int) bool {
	if index < 0 || index >= len(m.transcript) || !strings.HasPrefix(m.transcript[index].text, userGutter()) {
		return false
	}
	if m.quiet {
		// Quiet mode projects no activity rows, so nothing else separates a
		// prompt from the reply.
		return true
	}
	next := index + 1
	return next >= len(m.transcript) ||
		(m.reasoningRecords.idAt(next) == 0 && m.toolDisclosures.idAt(next) == 0)
}

// appendTurnSeparator inserts the single renderer-owned blank row between
// settled transcript activity and the next user turn. No completion path adds
// spacing, which keeps an answer stationary when its status changes to done.
func (m *replModel) appendTurnSeparator() {
	if len(m.transcript) == 0 || !m.transcriptEntryHasContent(len(m.transcript)-1) {
		return
	}
	m.appendLine("")
}

func (m *replModel) transcriptEntryHasContent(i int) bool {
	entry := m.transcript[i]
	return entry.text != "" || entry.markdown != "" || (i == m.currentAssistant && strings.TrimSpace(m.streamRaw.String()) != "")
}

// streamCursorGlyph is the caret appended to the streaming assistant block —
// the classic "the model is typing here" marker.
const streamCursorGlyph = "▍"

// streamCursorNow returns the styled caret for the current pulse phase, or ""
// when no assistant text is actively streaming. It breathes on the same
// bold↔dim cycle as the running-tool arrows. Caller must hold m.mu.
func (m *replModel) streamCursorNow() string {
	if !m.busy || m.canceling || m.state != turnfmt.StateStreaming || m.turnStarted.IsZero() {
		return ""
	}
	mod := arrowPulse[int(time.Since(m.turnStarted)/arrowPulsePeriod)%len(arrowPulse)]
	return style.Styled(streamCursorGlyph, "accent", mod)
}

// refreshStreamCursor recomputes the caret frame, invalidating the visual
// cache only when it changes — the caret is display-only chrome and never
// enters the transcript. Caller must hold m.mu.
func (m *replModel) refreshStreamCursor() {
	next := m.streamCursorNow()
	if next != m.streamCursorFrame {
		m.streamCursorFrame = next
		m.visual.invalidate()
	}
}

func (m *replModel) appendNoticeLine(text string) {
	m.appendLine(style.Styled(text, "muted", ""))
}

// appendErrorLine reports a failure inline and follows it, so the user sees
// why the composer kept their input.
func (m *replModel) appendErrorLine(text string) {
	m.appendLine(style.Styled("Error: "+text, "err", ""))
	m.followBottom = true
}

// clearScreen is the user's /clear and Ctrl-L: it wipes the display like
// clearDisplay and also retires the startup masthead, so the pane is empty.
func (m *replModel) clearScreen() {
	m.masthead.enabled = false
	m.clearDisplay()
}

func (m *replModel) clearDisplay() {
	m.transcript = nil
	m.historyContinuation, m.historyContinuationAt = nil, 0
	m.assignment = ""
	m.displayCleared = true
	m.markdownPending = false
	m.currentAssistant = -1
	m.activeTools = nil
	m.activeToolsPhase = -1
	m.resetAffordances()
	m.clearToolDisclosures()
	m.clearReasoningRecords()
	m.turnTrailers.reset()
	m.unshownCallIDs = nil
	m.agentLinkPlacements = nil
	m.toolOutputLinks = nil
	m.referenceFilePlacements = nil
	m.imagePlacements = nil
	m.settledAgentsShown = nil
	clear(m.disclosurePlacements[:]) // stale header hits must not address a newly hydrated registry
	for i := range m.queue {
		m.queue[i].transcriptShown = false
	}
	if !m.busy {
		m.runningTools = 0
		m.clearTurnDock()
	}
	m.resetAssistantStream()
	m.scrollAnchor = 0
	m.followBottom = true
	m.visual.invalidate()
}

// transcriptVisualCache keeps the styled, wrapped transcript for the current
// terminal width and image geometry, so busy spinner ticks redraw only
// visible rows without reparsing a long, unchanged context 20 times per
// second. Every transcript mutation invalidates it; a geometry change
// rebuilds it on the next frame.
type transcriptVisualCache struct {
	revision uint64
	rows     [][]ui.Cell
	blocks   []transcriptVisualBlock
	valid    bool

	// epoch is the style epoch the rows were parsed under. The rows hold
	// resolved ui.Cells, so a theme change makes them stale even though the
	// source text, the geometry, and every block key are unchanged.
	epoch uint64

	// The geometry rows were built for.
	width        int
	nativeImages bool
	cellWidth    int
	cellHeight   int
}

func (c *transcriptVisualCache) invalidate() { c.valid = false; c.revision++ }

// fits reports whether the cache was built for this geometry and this style
// epoch. The epoch belongs in the reuse decision, not only in invalidate():
// the row rebuild below reuses every block whose key, text, cells, and images
// are unchanged, so a cache that is merely marked invalid would put the
// previous theme's colors back on screen. See applyStyleEpoch in
// repl_theme.go.
func (c *transcriptVisualCache) fits(width int, nativeImages bool, cellWidth, cellHeight int) bool {
	return c.epoch == style.Epoch() && c.width == width && c.nativeImages == nativeImages &&
		c.cellWidth == cellWidth && c.cellHeight == cellHeight
}

// renderMarkdownAtWidth materializes retained sources only when the pane
// geometry changes. The normal paint path handles new source and settlement.
func (m *replModel) renderMarkdownAtWidth(width int) {
	if width != m.markdownWidth {
		m.markdownWidth = width
		for i := range m.transcript {
			entry := &m.transcript[i]
			if entry.markdownSource == "" || entry.markdownWidth == width {
				continue
			}
			if entry.codeCache == nil {
				entry.codeCache = &markdown.CodeCache{}
			}
			rendered, images, _, _ := markdown.RenderWithWidth(entry.markdownSource, m.imageBaseDir, false, entry.codeCache, width)
			entry.markdownWidth = width
			m.setTranscriptEntry(i, rendered, images)
		}
	}
	if m.currentAssistant >= 0 && m.currentAssistant < len(m.transcript) && m.transcript[m.currentAssistant].markdownWidth != width {
		m.renderAssistantStream(time.Now())
	}
}

// transcriptRows returns the styled, wrapped transcript for width. Visual
// clipping happens after style parsing and wrapping in transcriptParagraph,
// so wrapped rows remain reachable through scrollback.
func (m *replModel) transcriptRows(width int) [][]ui.Cell {
	return m.transcriptRowsAt(width, time.Now())
}

func (m *replModel) transcriptRowsAt(width int, now time.Time) [][]ui.Cell {
	if width < 1 {
		width = 1
	}
	m.renderMarkdownAtWidth(width)
	if m.nativeImages && m.refreshTranscriptImageSources(width) {
		m.visual.invalidate()
	}
	c := &m.visual
	fits := c.fits(width, m.nativeImages, m.imageCellWidth, m.imageCellHeight)
	hold := &m.activityHold
	if hold.pending && (!m.busy || hold.turn != m.activityTurn || !now.Before(hold.until)) {
		c.invalidate()
	}
	if !m.busy || hold.turn != m.activityTurn {
		*hold = collapsedActivityHold{}
	}
	if c.valid && fits {
		return c.rows
	}

	hold.pending = false
	sources := m.transcriptDisplayEntriesAt(width, now)
	spaceExpandedActivityBlocks(sources)
	oldBlocks := c.blocks
	canPatch := fits && len(oldBlocks) == len(sources)
	if len(oldBlocks) != len(sources) {
		c.blocks = make([]transcriptVisualBlock, len(sources))
	}

	offset := 0
	for i, source := range sources {
		followed := i < len(sources)-1
		var old transcriptVisualBlock
		if i < len(oldBlocks) {
			old = oldBlocks[i]
		}
		rows := old.rows
		lineStarts := old.lineStarts
		imageSpans := old.imageSpans
		changed := !fits || (len(source.activityTargets)+len(source.activityFields) > 0 && len(lineStarts) == 0) ||
			old.key != source.key || old.text != source.text || old.followed != followed ||
			!slices.Equal(old.cells, source.cells) ||
			!slices.Equal(old.reasoningIDs, source.reasoningIDs) ||
			!slices.Equal(old.toolDisclosureIDs, source.toolDisclosureIDs) ||
			old.turnTrailerID != source.turnTrailerID ||
			!style.ImagesEqual(old.images, source.images)
		if changed {
			nativeSlots := m.nativeImages && width >= style.MinimumThumbnailCols
			cells := source.cells
			if cells == nil {
				cells = style.ParseCells(source.text, ui.StyleClear)
			}
			rows, lineStarts = style.WrapCellRows(cells, width)
			rows, imageSpans = transcriptRowImages(
				rows, lineStarts, followed && (len(cells) == 0 || cells[len(cells)-1].Rune == '\n'), width, source.images, nativeSlots,
				m.imageCellWidth, m.imageCellHeight,
			)
		}
		if canPatch && len(rows) != len(old.rows) {
			canPatch = false
		}
		if canPatch && changed {
			copy(c.rows[offset:offset+len(rows)], rows)
		}
		imagesCopy := old.images
		reasoningCopy := old.reasoningIDs
		toolsCopy := old.toolDisclosureIDs
		if changed {
			imagesCopy = append([]style.Image(nil), source.images...)
			reasoningCopy = append([]int64(nil), source.reasoningIDs...)
			toolsCopy = append([]int64(nil), source.toolDisclosureIDs...)
		}
		c.blocks[i] = transcriptVisualBlock{
			key:               source.key,
			text:              source.text,
			cells:             source.cells,
			followed:          followed,
			rows:              rows,
			lineStarts:        lineStarts,
			images:            imagesCopy,
			imageSpans:        imageSpans,
			reasoningIDs:      reasoningCopy,
			toolDisclosureIDs: toolsCopy,
			turnTrailerID:     source.turnTrailerID,
			chunks:            chunkMarks(source.chunks),
			currentActivity:   source.currentActivity,
			activityFields:    activityDisplayRows(lineStarts, source.activityShift, source.activityFields),
			activityLabels:    activityDisplayRows(lineStarts, source.activityShift, source.activityLabels),
			agentLinks:        layoutAgentLinks(lineStarts, source.activityShift, source.agentSections),
			toolOutputLinks:   layoutToolOutputLinks(lineStarts, source.activityShift, source.activityShift+source.activityLines, source.activityTargets, width),
		}
		offset += len(old.rows)
	}

	if !canPatch {
		total := 0
		for _, block := range c.blocks {
			total += len(block.rows)
		}
		rows := make([][]ui.Cell, 0, total)
		for _, block := range c.blocks {
			rows = append(rows, block.rows...)
		}
		c.rows = rows
	}
	c.width = width
	c.nativeImages = m.nativeImages
	c.cellWidth = m.imageCellWidth
	c.cellHeight = m.imageCellHeight
	c.epoch = style.Epoch()
	c.valid = true
	return c.rows
}

// entryBlockKey names entry i's visual block: by its host message identity or
// position, or by the activity record or turn trailer it carries.
func (m *replModel) entryBlockKey(i int) string {
	if turnTrailerID := m.turnTrailers.idAt(i); turnTrailerID != 0 {
		return fmt.Sprintf("turn-trailer:%d", turnTrailerID)
	}
	if reasoningID := m.reasoningRecords.idAt(i); reasoningID != 0 {
		if section := m.reasoningRecords.get(reasoningID).sectionKey; section != "" {
			return "section:" + section
		}
		return fmt.Sprintf("reasoning:%d", reasoningID)
	}
	if toolDisclosureID := m.toolDisclosures.idAt(i); toolDisclosureID != 0 {
		if section := toolSectionKey(m.toolDisclosures.get(toolDisclosureID)); section != "" {
			return "section:" + section
		}
		return fmt.Sprintf("tools:%d", toolDisclosureID)
	}
	if id := m.transcript[i].displayID; id != "" {
		return "message:" + id
	}
	return fmt.Sprintf("transcript:%d", i)
}

func (m *replModel) transcriptDisplayEntries(width int) []transcriptDisplayBlock {
	return m.transcriptDisplayEntriesAt(width, time.Time{})
}

func (m *replModel) transcriptDisplayEntriesAt(width int, now time.Time) []transcriptDisplayBlock {
	blocks := make([]transcriptDisplayBlock, 0, len(m.transcript)+2)
	if masthead, ok := m.mastheadBlock(width); ok {
		blocks = append(blocks, masthead)
	}
	for i := range m.transcript {
		entry := m.transcript[i].text
		var cells []ui.Cell
		if q, ok := m.affordances.queued[i]; ok && !q.fading.IsZero() {
			entry = q.text
		}
		reasoningID := m.reasoningRecords.idAt(i)
		toolDisclosureID := m.toolDisclosures.idAt(i)
		turnTrailerID := m.turnTrailers.idAt(i)
		// Reasoning and tool activity render inline where they occur. In quiet
		// mode the records still back the turn summary, but nothing extra is
		// projected into the transcript so script output stays clean.
		if m.quiet && (reasoningID != 0 || toolDisclosureID != 0) {
			continue
		}
		if i == m.currentAssistant {
			entry = strings.TrimRight(entry, "\r\n")
			if entry == "" {
				continue
			}
			images := m.transcript[i].images
			if prefix := m.streamTypewriter.Prefix(); prefix != nil {
				cells = append([]ui.Cell{}, prefix...)
				entry = ui.CellsToString(prefix)
			}
			caret := m.streamCursorFrame
			if len(images) > 0 && strings.HasSuffix(entry, string(style.ImageMarker(len(images)-1))) {
				// Keep the pulsing stream caret out of the final reserved image
				// row. The newline is stable even on the caret's hidden frame, so
				// follow-bottom does not oscillate by one row.
				caret = "\n" + caret
			}
			entry += caret
			if cells != nil {
				cells = append(cells, style.ParseCells(caret, ui.StyleClear)...)
			}
		}
		block := transcriptDisplayBlock{
			key:           m.entryBlockKey(i),
			text:          entry,
			cells:         cells,
			images:        m.transcript[i].images,
			turnTrailerID: turnTrailerID,
			activityTurn:  m.transcript[i].activityTurn,
		}
		if m.transcript[i].trailer != nil {
			block.text = m.promptWithTrailer(&m.transcript[i], block.text, width)
		}
		// An echoed user prompt keeps a blank row beneath it: the block's own
		// trailing newline becomes that row in the joined renderer.
		if m.userPromptBlankRow(i) {
			block.text += "\n"
		}
		if reasoningID != 0 {
			block.reasoningIDs = []int64{reasoningID}
		}
		if toolDisclosureID != 0 {
			block.toolDisclosureIDs = []int64{toolDisclosureID}
		}
		blocks = append(blocks, block)
	}
	return m.layoutInlineActivityBlocks(blocks, width, now)
}

func transcriptBlockRowsWithImages(text string, followed bool, width int, images []style.Image, native bool, cellWidth, cellHeight int) ([][]ui.Cell, []transcriptImageSpan) {
	cells := style.ParseCells(text, ui.NewStyle(ui.ColorClear))
	return transcriptCellRowsWithImages(cells, followed, width, images, native, cellWidth, cellHeight)
}

func transcriptCellRowsWithImages(cells []ui.Cell, followed bool, width int, images []style.Image, native bool, cellWidth, cellHeight int) ([][]ui.Cell, []transcriptImageSpan) {
	rows, _ := style.WrapCellRows(cells, width)
	return transcriptRowImages(rows, nil, followed && (len(cells) == 0 || cells[len(cells)-1].Rune == '\n'), width, images, native, cellWidth, cellHeight)
}

func transcriptRowImages(rows [][]ui.Cell, lineStarts []int, trailingBlank bool, width int, images []style.Image, native bool, cellWidth, cellHeight int) ([][]ui.Cell, []transcriptImageSpan) {
	// The separator between blocks terminates a final empty row when the
	// preceding block is empty or already ends in a newline. Do not append a
	// cell to the source buffer just to represent that separator.
	if trailingBlank {
		rows = append(rows, []ui.Cell{})
	}
	return locateTranscriptImages(rows, lineStarts, images, native, width, cellWidth, cellHeight)
}

// scrollByWidth moves the scroll anchor by delta display rows (negative = up)
// at the given layout width. Caller must hold m.mu. Disengages followBottom
// on first upward scroll; re-engages when the user scrolls back to the bottom.
func (m *replModel) scrollByWidth(delta, viewportHeight, width int) {
	total := len(m.transcriptRows(width))
	if total <= viewportHeight {
		m.followBottom = true
		m.scrollAnchor = 0
		return
	}

	if m.followBottom {
		m.scrollAnchor = total - viewportHeight
	}
	m.followBottom = false
	m.scrollAnchor += delta
	if m.scrollAnchor < 0 {
		m.scrollAnchor = 0
	}
	if m.scrollAnchor >= total-viewportHeight {
		m.scrollAnchor = total - viewportHeight
		m.followBottom = true
	}
}

func (m *replModel) scrollToBottom() {
	m.followBottom = true
}

// settleScroll clamps the held anchor to the rows that exist at this width
// and re-engages followBottom once it reaches the end, returning the frame's
// top row and whether the pane pins to the bottom. Caller must hold m.mu.
func (m *replModel) settleScroll(totalRows, viewportHeight int) (topRow int, pinBottom bool) {
	if m.followBottom {
		return m.scrollAnchor, true
	}
	topRow = m.scrollAnchor
	if maxTop := max(0, totalRows-viewportHeight); topRow >= maxTop {
		topRow = maxTop
		m.followBottom = true
	}
	topRow = max(topRow, 0)
	m.scrollAnchor = topRow
	return topRow, m.followBottom
}

// transcriptViewport is the window of display rows the transcript pane shows
// this frame, plus the screen offset every placement projects through. It is
// resolved once per frame by frameLayout.transcriptViewport.
type transcriptViewport struct {
	start, end int // display rows in [start, end) are on screen
	topPadding int // blank rows above a transcript shorter than the pane
	logoRows   int
	width      int
}

func (v transcriptViewport) contains(row int) bool { return row >= v.start && row < v.end }

// screenY maps a display row inside the window to its screen row.
func (v transcriptViewport) screenY(row int) int { return v.logoRows + v.topPadding + row - v.start }
