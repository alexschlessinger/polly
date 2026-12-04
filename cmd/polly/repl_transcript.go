package main

import (
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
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
	m.visual.invalidateEntries()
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
	m.visual.invalidateEntries()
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
	m.visual.invalidateEntries()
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
		entry := &m.transcript[m.currentAssistant]
		entry.markdownWidth = m.markdownWidth
		entry.text = rendered
		if len(images) == 0 {
			entry.images = nil
		} else {
			entry.images = append([]style.Image(nil), images...)
		}
		m.visual.invalidateStream(m.currentAssistant)
	}
	entry := &m.transcript[m.currentAssistant]
	// Captions and reserved thumbnail rows arrive as a unit, never as a
	// growing partial image slot beneath the typing caret.
	if m.streamTypewriter.Update(entry.text, now, m.typewriterVisible() && len(entry.images) == 0) {
		m.visual.invalidateStream(m.currentAssistant)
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
		m.visual.invalidateEntries()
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

var cachedUserGutter = style.Styled(string(style.UserGutterGlyph)+" ", "accent", "bold")

func userGutter() string {
	return cachedUserGutter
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

type promptTrailerCache struct {
	text        string
	width       int
	promptLines int
	field       turnfmt.DockField
	rendered    string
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
	if c := entry.trailerCache; c != nil && c.width == width && c.promptLines == entry.promptLines && c.text == text && c.field == field {
		return c.rendered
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
	applied := field
	if used+2+style.TextWidth(field.Raw) > width {
		// The transcript says how an unfinished turn ended on a row of its
		// own; here the word goes before the time does.
		if field.Elapsed == "" || field.Elapsed == field.Raw || used+2+style.TextWidth(field.Elapsed) > width {
			entry.trailerCache = &promptTrailerCache{text: text, width: width, promptLines: entry.promptLines, field: field, rendered: text}
			return text
		}
		applied = turnfmt.DockField{Raw: field.Elapsed, Rendered: style.Styled(field.Elapsed, "muted", "")}
	}
	lines[last] += strings.Repeat(" ", width-used-style.TextWidth(applied.Raw)) + applied.Rendered
	rendered := strings.Join(lines, "\n")
	entry.trailerCache = &promptTrailerCache{text: text, width: width, promptLines: entry.promptLines, field: field, rendered: rendered}
	return rendered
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
		m.visual.invalidateStream(m.currentAssistant)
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
	m.visual.resetSubcaches()
	m.visual.invalidate()
}

// cachedActivityBlock keeps the pointer-free layout of a settled activity
// block so subsequent paints skip re-laying out unchanged history without
// retaining pointers to live reasoningRecord or toolDisclosureRecord values.
type cachedActivityBlock struct {
	key               string
	text              string
	images            []style.Image
	baseImages        []style.Image
	reasoningIDs      []int64
	toolDisclosureIDs []int64
	activityTurn      uint64
	marks             []chunkMark
	activityFields    []turnfmt.DockPlacement
	activityLabels    []turnfmt.DockPlacement
	activityTargets   []toolOutputTarget
	activityLines     int
	agentSections     []agentSection
	hasFoldOverride   bool

	// Cached spaced text for spaceActivityBlocks so unchanged activity
	// blocks skip re-concatenating leading/trailing newlines on every rebuild.
	spacedBefore bool
	spacedAfter  bool
	spacedText   string

	// Cached wrapped cells and screen-relative placements for the current
	// transcriptVisualCache geometry/epoch. Cleared whenever activityCache is
	// dropped on resize, theme change, or dirtyAll/dirtyLayout.
	wrappedText       string
	wrappedFollowed   bool
	wrappedShift      int
	wrappedRows       [][]ui.Cell
	wrappedLineStarts []int
	wrappedImageSpans []transcriptImageSpan
	wrappedFields     []turnfmt.DockPlacement
	wrappedLabels     []turnfmt.DockPlacement
	wrappedAgentLinks []agentLink
	wrappedToolLinks  []toolOutputLink
}

func (c cachedActivityBlock) toDisplayBlock() transcriptDisplayBlock {
	return transcriptDisplayBlock{
		key:               c.key,
		text:              c.text,
		images:            c.images,
		reasoningIDs:      c.reasoningIDs,
		toolDisclosureIDs: c.toolDisclosureIDs,
		activityTurn:      c.activityTurn,
		marks:             c.marks,
		activityFields:    c.activityFields,
		activityLabels:    c.activityLabels,
		activityTargets:   c.activityTargets,
		activityLines:     c.activityLines,
		agentSections:     c.agentSections,
	}
}

type cachedChunkPart struct {
	thoughtID int64
	segment   int
	toolsID   int64
	row       int
	ordinal   int
	step      int
	launch    bool
}

type cachedActivityChunk struct {
	key     string
	group   chunkGroup
	kind    turnfmt.ActivityKind
	parts   []cachedChunkPart
	calls   int
	latest  string
	label   string
	verb    string
	command *turnfmt.BashSummary
	lead    string
	summary bool
	mark    string
	cue     string
	live    bool
	failed  bool
}

type cachedChunksEntry struct {
	chunks            []cachedActivityChunk
	reasoningIDs      []int64
	toolDisclosureIDs []int64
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

	// streamOnly is set when every invalidation since the last valid build
	// touched only the live currentAssistant entry (typewriter tick, streaming
	// Markdown prefix, or caret pulse). When fits && streamOnly, transcriptRowsAt
	// re-wraps only that single block in O(1) without touching historical blocks.
	streamOnly        bool
	streamBlockValid  bool
	streamBlockIdx    int
	streamBlockEntry  int
	streamBlockOffset int

	recordOnly        bool
	lastTranscriptLen int

	// dirtyAll marks a full invalidation (structural change, theme switch,
	// or direct m.visual.invalidate() from tests). dirtyLayout marks a bulk
	// fold/depth toggle (Ctrl-O) where chunks stay valid while layout rebuilds.
	dirtyAll       bool
	dirtyLayout    bool
	dirtyReasoning map[int64]bool
	dirtyTools     map[int64]bool
	// dirtyFolds are the chunk folds set by hand since the last build. A fold
	// is keyed by its chunk, not by its line, and two lines can hold a chunk
	// of one key, so a cached line is checked against these as well.
	dirtyFolds    map[string]bool
	activityCache [2]map[string]cachedActivityBlock
	chunksCache   map[string]cachedChunksEntry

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

func (c *transcriptVisualCache) invalidate() {
	c.valid = false
	c.dirtyAll = true
	c.dirtyLayout = false
	c.streamOnly = false
	c.recordOnly = false
	c.revision++
}

// invalidateEntries marks an entry appended or rewritten in place. Every
// block is compared again, but a settled activity line is laid out from its
// records and answers for them by ID, so a cached one that still matches its
// line is still right. Deleting an entry or resetting the display moves
// indices and reuses IDs, and takes the full invalidate.
func (c *transcriptVisualCache) invalidateEntries() {
	c.streamOnly = false
	c.recordOnly = false
	c.valid = false
	c.revision++
}

func (c *transcriptVisualCache) invalidateLayout() {
	if c.valid {
		c.dirtyAll = false
		c.dirtyLayout = true
		c.streamOnly = false
	} else {
		c.streamOnly = false
		if !c.dirtyAll {
			c.dirtyLayout = true
		}
	}
	c.recordOnly = false
	c.valid = false
	c.revision++
}

// invalidateDepthToggle marks a bulk Ctrl-O depth flip. Settled activity blocks
// stay warm in activityCache[depth] across toggles; any cached block that
// carried a hand-fold override before chunkFolds was cleared is evicted from
// both depth caches.
func (c *transcriptVisualCache) invalidateDepthToggle(clearedFolds map[string]bool) {
	if len(clearedFolds) > 0 {
		for d := range c.activityCache {
			for k, cached := range c.activityCache[d] {
				if cached.hasFoldOverride || marksContainAny(cached.marks, clearedFolds) {
					delete(c.activityCache[d], k)
				}
			}
		}
	}
	c.streamOnly = false
	c.recordOnly = false
	c.valid = false
	c.revision++
}

func marksContainAny(marks []chunkMark, keys map[string]bool) bool {
	for i := range marks {
		if keys[marks[i].key] {
			return true
		}
	}
	return false
}

// invalidateStream marks a change to the streaming assistant entry alone. With
// no stream block to patch (the entry is still empty, or there is none) the
// rows are rebuilt, but no settled activity line reads the stream, so the
// activity and chunk caches stay.
func (c *transcriptVisualCache) invalidateStream(entryIdx int) {
	if c.valid {
		c.streamOnly = entryIdx >= 0 && c.streamBlockValid && c.streamBlockEntry == entryIdx && c.streamBlockIdx >= 0 && c.streamBlockIdx < len(c.blocks)
	} else if c.streamOnly && (!c.streamBlockValid || c.streamBlockEntry != entryIdx) {
		c.streamOnly = false
	}
	c.recordOnly = false
	c.valid = false
	c.revision++
}

func (c *transcriptVisualCache) invalidateRecords(reasoningIDs, toolIDs []int64) {
	hasID := false
	for _, id := range reasoningIDs {
		if id != 0 {
			hasID = true
			break
		}
	}
	if !hasID {
		for _, id := range toolIDs {
			if id != 0 {
				hasID = true
				break
			}
		}
	}
	if !hasID {
		c.invalidateLayout()
		return
	}
	if c.valid {
		c.dirtyAll = false
		c.dirtyLayout = false
		c.streamOnly = false
		c.recordOnly = true
	} else if c.streamOnly {
		c.streamOnly = false
		c.recordOnly = false
	}
	if !c.dirtyAll {
		for _, id := range reasoningIDs {
			if id == 0 {
				continue
			}
			if c.dirtyReasoning == nil {
				c.dirtyReasoning = map[int64]bool{}
			}
			c.dirtyReasoning[id] = true
		}
		for _, id := range toolIDs {
			if id == 0 {
				continue
			}
			if c.dirtyTools == nil {
				c.dirtyTools = map[int64]bool{}
			}
			c.dirtyTools[id] = true
		}
	}
	c.valid = false
	c.revision++
}

// invalidateFold marks the fold of the chunk named key changed, on the line
// that carries the records given and on any other line with a chunk of that
// key.
func (c *transcriptVisualCache) invalidateFold(key string, reasoningIDs, toolIDs []int64) {
	c.invalidateRecords(reasoningIDs, toolIDs)
	c.recordOnly = false
	if c.dirtyFolds == nil {
		c.dirtyFolds = map[string]bool{}
	}
	c.dirtyFolds[key] = true
}

func (c *transcriptVisualCache) hasDirtyFold(marks []chunkMark) bool {
	if len(c.dirtyFolds) == 0 {
		return false
	}
	for i := range marks {
		if c.dirtyFolds[marks[i].key] {
			return true
		}
	}
	return false
}

func (c *transcriptVisualCache) hasDirtyRecord(reasoningIDs, toolIDs []int64) bool {
	for _, id := range reasoningIDs {
		if c.dirtyReasoning[id] {
			return true
		}
	}
	for _, id := range toolIDs {
		if c.dirtyTools[id] {
			return true
		}
	}
	return false
}

func (c *transcriptVisualCache) resetSubcaches() {
	c.activityCache = [2]map[string]cachedActivityBlock{}
	c.chunksCache = nil
	c.dirtyReasoning = nil
	c.dirtyTools = nil
	c.dirtyFolds = nil
	c.streamBlockValid = false
}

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

// visibleBlockRange returns the half-open [start, end) range of blocks that
// intersect v. Falls back to the full slice if synthetic test blocks omitted
// startRow.
func (c *transcriptVisualCache) visibleBlockRange(v transcriptViewport) (start, end int) {
	n := len(c.blocks)
	if n == 0 || v.end <= v.start {
		return 0, 0
	}
	if n > 1 && c.blocks[n-1].startRow == 0 && len(c.blocks[0].rows) > 0 {
		return 0, n
	}
	start = sort.Search(n, func(i int) bool {
		return c.blocks[i].startRow+len(c.blocks[i].rows) > v.start
	})
	if start >= n {
		return n, n
	}
	end = start + sort.Search(n-start, func(i int) bool {
		return c.blocks[start+i].startRow >= v.end
	})
	return start, end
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
		c.invalidateEntries()
		for d := range c.activityCache {
			for k, cached := range c.activityCache[d] {
				if cached.activityTurn == hold.turn {
					delete(c.activityCache[d], k)
				}
			}
		}
	}
	if !m.busy || hold.turn != m.activityTurn {
		*hold = collapsedActivityHold{}
	}
	if c.valid && fits {
		return c.rows
	}

	// O(1) streaming fast path: when only the live streaming assistant entry
	// changed (typewriter tick, stream markdown prefix, or caret blink) and
	// geometry/epoch still fit, re-wrap just that block and patch c.rows.
	if fits && c.streamOnly && !c.dirtyAll && !c.dirtyLayout && c.streamBlockValid &&
		m.currentAssistant >= 0 && m.currentAssistant == c.streamBlockEntry &&
		c.streamBlockIdx >= 0 && c.streamBlockIdx < len(c.blocks) {
		if rows, ok := m.patchStreamingBlock(width); ok {
			return rows
		}
	}

	// O(1) tail-activity fast path: when only records on the final activity
	// block changed (tool start/end, reasoning chunk, spinner tick), rebuild
	// only that single block instead of scanning all historical blocks.
	if fits && c.recordOnly && !c.dirtyAll && !c.dirtyLayout && len(c.dirtyFolds) == 0 &&
		len(c.blocks) > 0 && c.lastTranscriptLen == len(m.transcript) {
		if rows, ok := m.patchTailActivityBlock(width, now); ok {
			return rows
		}
	}

	hold.pending = false
	useActivityCache := fits && !c.dirtyAll && !c.dirtyLayout
	useChunksCache := !c.dirtyAll
	if c.dirtyAll {
		c.activityCache = [2]map[string]cachedActivityBlock{}
		c.chunksCache = nil
	} else if !fits || c.dirtyLayout {
		c.activityCache = [2]map[string]cachedActivityBlock{}
	}
	sourcesPtr, sources := m.transcriptDisplayEntriesPooled(width, now, true, useActivityCache, useChunksCache)
	defer returnDisplayBlocks(sourcesPtr, sources)
	spaceActivityBlocksWithCache(sources, c.activityCache[m.depth])
	oldBlocks := c.blocks
	canPatch := fits && len(oldBlocks) == len(sources)
	if len(oldBlocks) != len(sources) {
		c.blocks = make([]transcriptVisualBlock, len(sources))
	}

	streamKey := ""
	if m.currentAssistant >= 0 && m.currentAssistant < len(m.transcript) {
		streamKey = m.entryBlockKey(m.currentAssistant)
	}
	c.streamBlockValid = false

	depthCache := c.activityCache[m.depth]
	offset := 0
	newOffset := 0
	firstChanged := len(sources)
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
		imagesCopy := old.images
		reasoningCopy := old.reasoningIDs
		toolsCopy := old.toolDisclosureIDs
		marks := old.chunks
		fields := old.activityFields
		labels := old.activityLabels
		aLinks := old.agentLinks
		tLinks := old.toolOutputLinks
		reusedWrapped := false
		if changed && fits && source.cells == nil && source.isActivity() {
			if cached, ok := depthCache[source.key]; ok &&
				cached.wrappedRows != nil &&
				cached.wrappedText == source.text &&
				cached.wrappedFollowed == followed &&
				cached.wrappedShift == source.activityShift &&
				style.ImagesEqual(cached.images, source.images) {
				rows = cached.wrappedRows
				lineStarts = cached.wrappedLineStarts
				imageSpans = cached.wrappedImageSpans
				imagesCopy = cached.images
				reasoningCopy = cached.reasoningIDs
				toolsCopy = cached.toolDisclosureIDs
				marks = cached.marks
				fields = cached.wrappedFields
				labels = cached.wrappedLabels
				aLinks = cached.wrappedAgentLinks
				tLinks = cached.wrappedToolLinks
				reusedWrapped = true
			}
		}
		if changed && !reusedWrapped {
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
		if i >= len(oldBlocks) || changed || len(rows) != len(old.rows) {
			if i < firstChanged {
				firstChanged = i
			}
		}
		if canPatch && len(rows) != len(old.rows) {
			canPatch = false
		}
		if canPatch && changed {
			copy(c.rows[offset:offset+len(rows)], rows)
		}
		if !reusedWrapped && (changed || old.activityShift != source.activityShift || i >= len(oldBlocks)) {
			if changed {
				imagesCopy = append([]style.Image(nil), source.images...)
				reasoningCopy = append([]int64(nil), source.reasoningIDs...)
				toolsCopy = append([]int64(nil), source.toolDisclosureIDs...)
			}
			marks = source.marks
			if marks == nil {
				marks = chunkMarks(source.chunks)
			}
			fields = activityDisplayRows(lineStarts, source.activityShift, source.activityFields)
			labels = activityDisplayRows(lineStarts, source.activityShift, source.activityLabels)
			aLinks = layoutAgentLinks(lineStarts, source.activityShift, source.agentSections)
			tLinks = layoutToolOutputLinks(lineStarts, source.activityShift, source.activityShift+source.activityLines, source.activityTargets, width)
			if source.cells == nil && source.isActivity() {
				if cached, ok := depthCache[source.key]; ok {
					cached.wrappedText = source.text
					cached.wrappedFollowed = followed
					cached.wrappedShift = source.activityShift
					cached.wrappedRows = rows
					cached.wrappedLineStarts = lineStarts
					cached.wrappedImageSpans = imageSpans
					cached.wrappedFields = fields
					cached.wrappedLabels = labels
					cached.wrappedAgentLinks = aLinks
					cached.wrappedToolLinks = tLinks
					depthCache[source.key] = cached
				}
			}
		}
		c.blocks[i] = transcriptVisualBlock{
			key:               source.key,
			text:              source.text,
			cells:             source.cells,
			followed:          followed,
			startRow:          newOffset,
			rows:              rows,
			lineStarts:        lineStarts,
			images:            imagesCopy,
			imageSpans:        imageSpans,
			reasoningIDs:      reasoningCopy,
			toolDisclosureIDs: toolsCopy,
			turnTrailerID:     source.turnTrailerID,
			chunks:            marks,
			currentActivity:   source.currentActivity,
			activityShift:     source.activityShift,
			activityFields:    fields,
			activityLabels:    labels,
			agentLinks:        aLinks,
			toolOutputLinks:   tLinks,
		}
		if streamKey != "" && source.key == streamKey {
			c.streamBlockValid = true
			c.streamBlockIdx = i
			c.streamBlockEntry = m.currentAssistant
			c.streamBlockOffset = newOffset
		}
		offset += len(old.rows)
		newOffset += len(rows)
	}

	if !canPatch {
		if fits && firstChanged > 0 && firstChanged <= len(oldBlocks) && c.blocks[firstChanged-1].startRow+len(c.blocks[firstChanged-1].rows) <= len(c.rows) {
			prefixRows := c.blocks[firstChanged-1].startRow + len(c.blocks[firstChanged-1].rows)
			rows := c.rows[:prefixRows]
			for _, block := range c.blocks[firstChanged:] {
				rows = append(rows, block.rows...)
			}
			c.rows = rows
		} else {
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
	}
	c.width = width
	c.nativeImages = m.nativeImages
	c.cellWidth = m.imageCellWidth
	c.cellHeight = m.imageCellHeight
	c.epoch = style.Epoch()
	c.lastTranscriptLen = len(m.transcript)
	c.dirtyAll = false
	c.dirtyLayout = false
	c.streamOnly = false
	c.recordOnly = false
	clear(c.dirtyReasoning)
	clear(c.dirtyTools)
	clear(c.dirtyFolds)
	c.valid = true
	return c.rows
}

// patchStreamingBlock updates only the live streaming assistant block in place
// when no other transcript entry or activity block changed.
func (m *replModel) patchStreamingBlock(width int) ([][]ui.Cell, bool) {
	c := &m.visual
	bi := c.streamBlockIdx
	old := c.blocks[bi]
	source, ok := m.streamingAssistantBlock(m.currentAssistant)
	if !ok || source.key != old.key {
		return nil, false
	}
	// If an activity block sits immediately above the stream and our first line
	// flipped between blank and non-blank, fall back to a full pass so
	// spaceActivityBlocks adjusts the boundary row.
	if bi > 0 && c.blocks[bi-1].isActivity() {
		oldFirst, _, _ := strings.Cut(old.text, "\n")
		newFirst, _, _ := strings.Cut(source.text, "\n")
		if style.HasVisibleNonSpace(oldFirst) != style.HasVisibleNonSpace(newFirst) {
			return nil, false
		}
	}
	if bi+1 < len(c.blocks) && c.blocks[bi+1].isActivity() {
		if activityNeedsLeadingSpace(old.text) != activityNeedsLeadingSpace(source.text) {
			return nil, false
		}
	}
	followed := bi < len(c.blocks)-1
	changed := old.text != source.text || old.followed != followed ||
		!slices.Equal(old.cells, source.cells) ||
		!style.ImagesEqual(old.images, source.images)
	if changed {
		nativeSlots := m.nativeImages && width >= style.MinimumThumbnailCols
		cells := source.cells
		if cells == nil {
			cells = style.ParseCells(source.text, ui.StyleClear)
		}
		rows, lineStarts := style.WrapCellRows(cells, width)
		rows, imageSpans := transcriptRowImages(
			rows, lineStarts, followed && (len(cells) == 0 || cells[len(cells)-1].Rune == '\n'), width, source.images, nativeSlots,
			m.imageCellWidth, m.imageCellHeight,
		)
		oldLen := len(old.rows)
		c.blocks[bi] = transcriptVisualBlock{
			key:        source.key,
			text:       source.text,
			cells:      source.cells,
			followed:   followed,
			startRow:   c.streamBlockOffset,
			rows:       rows,
			lineStarts: lineStarts,
			images:     append([]style.Image(nil), source.images...),
			imageSpans: imageSpans,
		}
		offset := c.streamBlockOffset
		switch {
		case len(rows) == oldLen && offset+len(rows) <= len(c.rows):
			copy(c.rows[offset:offset+len(rows)], rows)
		case bi == len(c.blocks)-1 && offset <= len(c.rows):
			c.rows = append(c.rows[:offset], rows...)
		default:
			total := 0
			for _, block := range c.blocks {
				total += len(block.rows)
			}
			next := make([][]ui.Cell, 0, total)
			for _, block := range c.blocks {
				next = append(next, block.rows...)
			}
			c.rows = next
		}
	}
	c.streamOnly = false
	c.recordOnly = false
	c.valid = true
	return c.rows, true
}

func (m *replModel) patchTailActivityBlock(width int, now time.Time) ([][]ui.Cell, bool) {
	c := &m.visual
	lastIdx := len(c.blocks) - 1
	old := c.blocks[lastIdx]
	if !old.isActivity() || old.followed {
		return nil, false
	}
	for id := range c.dirtyReasoning {
		if !slices.Contains(old.reasoningIDs, id) {
			return nil, false
		}
	}
	for id := range c.dirtyTools {
		if !slices.Contains(old.toolDisclosureIDs, id) {
			return nil, false
		}
	}
	source := transcriptDisplayBlock{
		key:               old.key,
		reasoningIDs:      append([]int64(nil), old.reasoningIDs...),
		toolDisclosureIDs: append([]int64(nil), old.toolDisclosureIDs...),
	}
	for i := range m.transcript {
		rid := m.reasoningRecords.idAt(i)
		tid := m.toolDisclosures.idAt(i)
		if (rid != 0 && slices.Contains(old.reasoningIDs, rid)) || (tid != 0 && slices.Contains(old.toolDisclosureIDs, tid)) {
			source.activityTurn = m.transcript[i].activityTurn
			if len(m.transcript[i].images) > 0 {
				source.images = append(source.images, m.transcript[i].images...)
			}
		}
	}
	isCurrent := m.isCurrentActivityBlock(&source)
	m.layoutInlineActivityBlockWithChunks(&source, width, now, isCurrent, nil)
	if lastIdx > 0 && c.blocks[lastIdx-1].isActivity() {
		oldFirst, _, _ := strings.Cut(old.text, "\n")
		newFirst, _, _ := strings.Cut(source.text, "\n")
		if style.HasVisibleNonSpace(oldFirst) != style.HasVisibleNonSpace(newFirst) {
			return nil, false
		}
	}
	if lastIdx > 0 && source.text != "" && activityNeedsLeadingSpace(c.blocks[lastIdx-1].text) {
		source.text = "\n" + source.text
		source.activityShift++
	}
	rows := old.rows
	lineStarts := old.lineStarts
	imageSpans := old.imageSpans
	changed := old.text != source.text || !style.ImagesEqual(old.images, source.images)
	if changed {
		nativeSlots := m.nativeImages && width >= style.MinimumThumbnailCols
		cells := style.ParseCells(source.text, ui.StyleClear)
		rows, lineStarts = style.WrapCellRows(cells, width)
		rows, imageSpans = transcriptRowImages(
			rows, lineStarts, false, width, source.images, nativeSlots,
			m.imageCellWidth, m.imageCellHeight,
		)
	}
	marks := chunkMarks(source.chunks)
	c.blocks[lastIdx] = transcriptVisualBlock{
		key:               source.key,
		text:              source.text,
		followed:          false,
		startRow:          old.startRow,
		rows:              rows,
		lineStarts:        lineStarts,
		images:            append([]style.Image(nil), source.images...),
		imageSpans:        imageSpans,
		reasoningIDs:      source.reasoningIDs,
		toolDisclosureIDs: source.toolDisclosureIDs,
		chunks:            marks,
		currentActivity:   source.currentActivity,
		activityShift:     source.activityShift,
		activityFields:    activityDisplayRows(lineStarts, source.activityShift, source.activityFields),
		activityLabels:    activityDisplayRows(lineStarts, source.activityShift, source.activityLabels),
		agentLinks:        layoutAgentLinks(lineStarts, source.activityShift, source.agentSections),
		toolOutputLinks:   layoutToolOutputLinks(lineStarts, source.activityShift, source.activityShift+source.activityLines, source.activityTargets, width),
	}
	if old.startRow <= len(c.rows) {
		c.rows = append(c.rows[:old.startRow], rows...)
	} else {
		return nil, false
	}
	delete(c.activityCache[0], old.key)
	delete(c.activityCache[1], old.key)
	c.recordOnly = false
	clear(c.dirtyReasoning)
	clear(c.dirtyTools)
	c.valid = true
	return c.rows, true
}

func (m *replModel) streamingAssistantBlock(i int) (transcriptDisplayBlock, bool) {
	if i < 0 || i >= len(m.transcript) {
		return transcriptDisplayBlock{}, false
	}
	entry := strings.TrimRight(m.transcript[i].text, "\r\n")
	if entry == "" {
		return transcriptDisplayBlock{}, false
	}
	var cells []ui.Cell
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
	return transcriptDisplayBlock{
		key:          m.entryBlockKey(i),
		text:         entry,
		cells:        cells,
		images:       images,
		activityTurn: m.transcript[i].activityTurn,
	}, true
}

// entryBlockKey names entry i's visual block: by its host message identity or
// position, or by the activity record or turn trailer it carries.
func (m *replModel) entryBlockKey(i int) string {
	if turnTrailerID := m.turnTrailers.idAt(i); turnTrailerID != 0 {
		return "turn-trailer:" + strconv.FormatInt(turnTrailerID, 10)
	}
	if reasoningID := m.reasoningRecords.idAt(i); reasoningID != 0 {
		if section := m.reasoningRecords.get(reasoningID).sectionKey; section != "" {
			return "section:" + section
		}
		return "reasoning:" + strconv.FormatInt(reasoningID, 10)
	}
	if toolDisclosureID := m.toolDisclosures.idAt(i); toolDisclosureID != 0 {
		if section := toolSectionKey(m.toolDisclosures.get(toolDisclosureID)); section != "" {
			return "section:" + section
		}
		return "tools:" + strconv.FormatInt(toolDisclosureID, 10)
	}
	if id := m.transcript[i].displayID; id != "" {
		return "message:" + id
	}
	return "transcript:" + strconv.Itoa(i)
}

func (m *replModel) transcriptDisplayEntries(width int) []transcriptDisplayBlock {
	return m.transcriptDisplayEntriesAt(width, time.Time{})
}

func (m *replModel) transcriptDisplayEntriesAt(width int, now time.Time) []transcriptDisplayBlock {
	return m.transcriptDisplayEntriesAtWithCache(width, now, false, false, false)
}

var displayBlockPool sync.Pool

func borrowDisplayBlocks(minCap int) (*[]transcriptDisplayBlock, []transcriptDisplayBlock) {
	if p, ok := displayBlockPool.Get().(*[]transcriptDisplayBlock); ok {
		s := *p
		if cap(s) >= minCap {
			return p, s[:0]
		}
	}
	s := make([]transcriptDisplayBlock, 0, minCap)
	return &s, s
}

func returnDisplayBlocks(p *[]transcriptDisplayBlock, s []transcriptDisplayBlock) {
	if p == nil {
		return
	}
	clear(s)
	*p = s[:0]
	displayBlockPool.Put(p)
}

func (m *replModel) transcriptDisplayEntriesAtWithCache(width int, now time.Time, populateCache, useActivityCache, useChunksCache bool) []transcriptDisplayBlock {
	p, laidOut := m.transcriptDisplayEntriesPooled(width, now, populateCache, useActivityCache, useChunksCache)
	if p != nil {
		out := append([]transcriptDisplayBlock(nil), laidOut...)
		returnDisplayBlocks(p, laidOut)
		return out
	}
	return laidOut
}

func (m *replModel) transcriptDisplayEntriesPooled(width int, now time.Time, populateCache, useActivityCache, useChunksCache bool) (*[]transcriptDisplayBlock, []transcriptDisplayBlock) {
	blocksPtr, blocks := borrowDisplayBlocks(len(m.transcript) + 2)
	if masthead, ok := m.mastheadBlock(width); ok {
		blocks = append(blocks, masthead)
	}
	for i := range m.transcript {
		entry := m.transcript[i].text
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
			block, ok := m.streamingAssistantBlock(i)
			if !ok {
				continue
			}
			blocks = append(blocks, block)
			continue
		}
		block := transcriptDisplayBlock{
			key:           m.entryBlockKey(i),
			text:          entry,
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
	laidOutPtr, laidOut := m.layoutInlineActivityBlocksPooled(blocks, width, now, populateCache, useActivityCache, useChunksCache)
	returnDisplayBlocks(blocksPtr, blocks)
	return laidOutPtr, laidOut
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
