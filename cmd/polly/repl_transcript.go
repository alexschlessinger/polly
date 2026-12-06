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
	m.visual.invalidateEntriesFrom(index)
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
		m.setTranscriptImageTracked(index, false)
	} else {
		m.transcript[index].images = append([]style.Image(nil), images...)
		m.setTranscriptImageTracked(index, true)
	}
	m.visual.invalidateEntriesFrom(index)
}

func (m *replModel) deleteTranscriptEntry(index int) {
	m.turnTrailers.deleteLine(index)
	if record, ok := m.reasoningRecords.deleteLine(index); ok {
		if i := slices.Index(m.reasoningOrder, record.id); i >= 0 {
			m.reasoningOrder = slices.Delete(m.reasoningOrder, i, i+1)
		}
		delete(m.dirtyReasoningIDs, record.id)
		if m.turnReasoningID == record.id {
			m.resetCurrentThinking()
		}
	}
	if record, ok := m.toolDisclosures.deleteLine(index); ok {
		delete(m.imageToolDisclosureIDs, record.id)
		if m.turnToolDisclosureID == record.id {
			m.turnToolDisclosureID = 0
		}
	}
	m.transcript = slices.Delete(m.transcript, index, index+1)
	if len(m.imageTranscriptEntries) > 0 {
		shifted := make(map[int]struct{}, len(m.imageTranscriptEntries))
		for i := range m.imageTranscriptEntries {
			if i < index {
				shifted[i] = struct{}{}
			} else if i > index {
				shifted[i-1] = struct{}{}
			}
		}
		m.imageTranscriptEntries = shifted
	}
	if m.markdownPending && index < m.markdownPendingFrom {
		m.markdownPendingFrom--
	}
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
	idx := len(m.transcript) - 1
	m.visual.invalidateEntriesFrom(idx)
	return idx
}

func (m *replModel) typewriterVisible() bool {
	return m.affordancesVisible() && m.busy && !m.canceling && m.followBottom
}

func (m *replModel) resetAssistantStream() {
	m.streamRaw.Reset()
	m.streamShown = 0
	m.streamMD.Reset()
	m.streamFrozenRenderedLen = 0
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

func (m *replModel) markMarkdownPending(index int) {
	if index < 0 {
		index = 0
	}
	if !m.markdownPending || index < m.markdownPendingFrom {
		m.markdownPendingFrom = index
	}
	m.markdownPending = true
}

func (m *replModel) renderPendingMarkdownAt(now time.Time) {
	if m.markdownPending {
		start := max(0, m.markdownPendingFrom)
		for i := start; i < len(m.transcript); i++ {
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
		m.markdownPendingFrom = 0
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
		rendered, images, frozenLen := m.streamMD.Render(visible, m.imageBaseDir, m.streamCodeCache, m.markdownWidth)
		m.streamFrozenRenderedLen = frozenLen
		entry := &m.transcript[m.currentAssistant]
		entry.markdownWidth = m.markdownWidth
		entry.text = rendered
		if len(images) == 0 {
			entry.images = nil
			m.setTranscriptImageTracked(m.currentAssistant, false)
		} else {
			entry.images = append([]style.Image(nil), images...)
			m.setTranscriptImageTracked(m.currentAssistant, true)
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
		m.markMarkdownPending(idx)
		m.visual.invalidateEntriesFrom(idx)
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
	m.markdownPendingFrom = 0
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
	m.imageTranscriptEntries = nil
	m.imageToolDisclosureIDs = nil
	m.lastImageRefresh = time.Time{}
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
	wrappedEpoch      uint64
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
		baseImages:        c.baseImages,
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
	revision     uint64
	rows         [][]ui.Cell
	viewportRows [][]ui.Cell
	blocks       []transcriptVisualBlock
	valid        bool

	// streamOnly is set when every invalidation since the last valid build
	// touched only the live currentAssistant entry (typewriter tick, streaming
	// Markdown prefix, or caret pulse). When fits && streamOnly, transcriptRowsAt
	// re-wraps only that single block in O(1) without touching historical blocks.
	streamOnly        bool
	streamDirty       bool
	streamBlockValid  bool
	streamBlockIdx    int
	streamBlockEntry  int
	streamBlockOffset int

	recordOnly         bool
	lastTranscriptLen  int
	lastQuiet          bool
	lastDepth          disclosureDepth
	dirtyFromEntry     int
	hasDirtyEntries    bool
	totalRows          int
	rowsValid          bool
	structureValid     bool
	layoutGen          uint64
	materializedCount  int
	matLo              int
	matHi              int
	hasCurrentActivity bool
	currentActivityIdx int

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
	c.rowsValid = false
	c.structureValid = false
	c.dirtyAll = true
	c.dirtyLayout = false
	c.hasDirtyEntries = false
	c.dirtyFromEntry = 0
	c.streamOnly = false
	c.streamDirty = false
	c.recordOnly = false
	c.revision++
}

// bumpRevision advances the visual cache revision without invalidating laid-out
// transcript blocks, for non-transcript metadata changes (session title,
// workspace file stats) that projections observe via revision.
func (c *transcriptVisualCache) bumpRevision() {
	c.revision++
}

// invalidateTheme marks resolved cells stale after a theme change while
// preserving role-named activity and chunk layout caches.
func (c *transcriptVisualCache) invalidateTheme() {
	c.valid = false
	c.rowsValid = false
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
	c.invalidateEntriesFrom(0)
}

// invalidateEntriesFrom marks transcript entries from index onward as changed,
// allowing the cache to reuse all blocks strictly before index.
func (c *transcriptVisualCache) invalidateEntriesFrom(index int) {
	if index < 0 {
		index = 0
	}
	if !c.hasDirtyEntries || index < c.dirtyFromEntry {
		c.dirtyFromEntry = index
	}
	c.hasDirtyEntries = true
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
		for i := range c.blocks {
			if c.blocks[i].isActivity() && marksContainAny(c.blocks[i].chunks, clearedFolds) {
				c.blocks[i].dirty = true
			}
		}
	}
	c.streamOnly = false
	c.recordOnly = false
	c.rowsValid = false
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
	hasBlock := entryIdx >= 0 && c.streamBlockValid && c.streamBlockEntry == entryIdx && c.streamBlockIdx >= 0 && c.streamBlockIdx < len(c.blocks)
	if c.valid && c.rowsValid {
		c.streamOnly = hasBlock
	} else if c.streamOnly && !hasBlock {
		c.streamOnly = false
	}
	if hasBlock {
		c.streamDirty = true
	} else if entryIdx >= 0 && c.structureValid {
		if !c.hasDirtyEntries || entryIdx < c.dirtyFromEntry {
			c.dirtyFromEntry = entryIdx
		}
		c.hasDirtyEntries = true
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
	c.streamDirty = false
	c.structureValid = false
	c.rowsValid = false
	c.materializedCount = 0
	c.matLo = 0
	c.matHi = 0
	c.hasCurrentActivity = false
	c.currentActivityIdx = -1
}

func (c *transcriptVisualCache) blockIndexForEntry(entryIdx int) int {
	return sort.Search(len(c.blocks), func(i int) bool {
		return c.blocks[i].firstEntry >= 0 && c.blocks[i].lastEntry > entryIdx
	})
}

func (c *transcriptVisualCache) currentActivityBlock() *transcriptVisualBlock {
	if c.hasCurrentActivity && c.currentActivityIdx >= 0 && c.currentActivityIdx < len(c.blocks) {
		if b := &c.blocks[c.currentActivityIdx]; b.currentActivity {
			return b
		}
	}
	return nil
}

func (c *transcriptVisualCache) geometryFits(width int, nativeImages bool, cellWidth, cellHeight int) bool {
	return c.width == width && c.nativeImages == nativeImages &&
		c.cellWidth == cellWidth && c.cellHeight == cellHeight
}

// fits reports whether the cache was built for this geometry and this style
// epoch. The epoch belongs in the reuse decision, not only in invalidate():
// the row rebuild below reuses every block whose key, text, cells, and images
// are unchanged, so a cache that is merely marked invalid would put the
// previous theme's colors back on screen. See applyStyleEpoch in
// repl_theme.go.
func (c *transcriptVisualCache) fits(width int, nativeImages bool, cellWidth, cellHeight int) bool {
	return c.epoch == style.Epoch() && c.geometryFits(width, nativeImages, cellWidth, cellHeight)
}

func (c *transcriptVisualCache) blockRangeForRows(startRow, endRow int) (start, end int) {
	n := len(c.blocks)
	if n == 0 || endRow <= startRow {
		return 0, 0
	}
	if n > 1 && c.blocks[n-1].startRow == 0 && c.blocks[0].rowHeight() > 0 {
		return 0, n
	}
	start = sort.Search(n, func(i int) bool {
		return c.blocks[i].startRow+c.blocks[i].rowHeight() > startRow
	})
	if start >= n {
		return n, n
	}
	end = start + sort.Search(n-start, func(i int) bool {
		return c.blocks[start+i].startRow >= endRow
	})
	return start, end
}

// visibleBlockRange returns the half-open [start, end) range of blocks that
// intersect v. Falls back to the full slice if synthetic test blocks omitted
// startRow.
func (c *transcriptVisualCache) visibleBlockRange(v transcriptViewport) (start, end int) {
	return c.blockRangeForRows(v.start, v.end)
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
	geometryFits := c.geometryFits(width, m.nativeImages, m.imageCellWidth, m.imageCellHeight)
	fits := c.epoch == style.Epoch() && geometryFits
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
	if c.valid && c.rowsValid && fits {
		return c.rows
	}

	// O(1) streaming fast path: when only the live streaming assistant entry
	// changed (typewriter tick, stream markdown prefix, or caret blink) and
	// geometry/epoch still fit, re-wrap just that block and patch c.rows.
	if fits && c.rowsValid && c.streamOnly && !c.dirtyAll && !c.dirtyLayout && !c.hasDirtyEntries && c.streamBlockValid &&
		m.currentAssistant >= 0 && m.currentAssistant == c.streamBlockEntry &&
		c.streamBlockIdx >= 0 && c.streamBlockIdx < len(c.blocks) {
		if rows, ok := m.patchStreamingBlock(width); ok {
			return rows
		}
	}

	// O(1) dirty-activity fast path: when only activity records or folds
	// changed (tool start/end, reasoning chunk, spinner tick, fold click,
	// tool output expand), rebuild only the affected block(s) instead of
	// scanning all historical blocks.
	if fits && c.rowsValid && !c.dirtyAll && !c.dirtyLayout && !c.hasDirtyEntries &&
		(len(c.dirtyReasoning) > 0 || len(c.dirtyTools) > 0 || len(c.dirtyFolds) > 0) &&
		len(c.blocks) > 0 && c.lastTranscriptLen == len(m.transcript) &&
		c.lastQuiet == m.quiet && c.lastDepth == m.depth {
		if rows, ok := m.patchDirtyActivityBlocks(width, now); ok {
			return rows
		}
	}

	// O(1) tail-entry fast path: when entries were appended or mutated near
	// the end of the transcript (appendLine, attachDockToPrompt, settled
	// assistant reply), keep all prefix blocks intact and rebuild only the tail.
	if fits && c.rowsValid && !c.dirtyAll && !c.dirtyLayout && len(c.dirtyFolds) == 0 &&
		c.hasDirtyEntries && c.dirtyFromEntry > 0 &&
		len(c.blocks) > 0 && c.lastQuiet == m.quiet && c.lastDepth == m.depth {
		if rows, ok := m.patchTailEntries(width, now); ok {
			return rows
		}
	}

	hold.pending = false
	useActivityCache := geometryFits && !c.dirtyAll && !c.dirtyLayout
	useChunksCache := !c.dirtyAll
	if c.dirtyAll {
		c.activityCache = [2]map[string]cachedActivityBlock{}
		c.chunksCache = nil
	} else if !geometryFits || c.dirtyLayout {
		c.activityCache = [2]map[string]cachedActivityBlock{}
	}
	sourcesPtr, sources := m.transcriptDisplayEntriesPooled(width, now, true, useActivityCache, useChunksCache)
	defer returnDisplayBlocks(sourcesPtr, sources)
	spaceActivityBlocksWithCache(sources, c.activityCache[m.depth])
	oldBlocks := c.blocks
	canPatch := fits && c.rowsValid && len(oldBlocks) == len(sources)
	if len(oldBlocks) != len(sources) {
		c.blocks = make([]transcriptVisualBlock, len(sources))
	}

	streamKey := ""
	if m.currentAssistant >= 0 && m.currentAssistant < len(m.transcript) {
		streamKey = m.entryBlockKey(m.currentAssistant)
	}
	c.streamBlockValid = false
	c.hasCurrentActivity = false
	c.currentActivityIdx = -1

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
				cached.wrappedEpoch == style.Epoch() &&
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
		streamFrozenPrefix := old.streamFrozenPrefix
		streamFrozenRows := old.streamFrozenRows
		streamFrozenLines := old.streamFrozenLines
		if changed && !reusedWrapped {
			nativeSlots := m.nativeImages && width >= style.MinimumThumbnailCols
			rows, lineStarts, imageSpans, streamFrozenPrefix, streamFrozenRows, streamFrozenLines =
				m.wrapDisplayBlock(&old, &source, width, style.Epoch(), followed, nativeSlots)
		} else if reusedWrapped {
			streamFrozenPrefix = ""
			streamFrozenRows = 0
			streamFrozenLines = 0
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
					cached.wrappedEpoch = style.Epoch()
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
		epoch := style.Epoch()
		c.blocks[i] = transcriptVisualBlock{
			key:                source.key,
			firstEntry:         source.firstEntry,
			lastEntry:          source.lastEntry,
			text:               source.text,
			cells:              source.cells,
			followed:           followed,
			startRow:           newOffset,
			rowCount:           len(rows),
			rows:               rows,
			lineStarts:         lineStarts,
			images:             imagesCopy,
			baseImages:         source.baseImages,
			imageSpans:         imageSpans,
			reasoningIDs:       reasoningCopy,
			toolDisclosureIDs:  toolsCopy,
			turnTrailerID:      source.turnTrailerID,
			activityTurn:       source.activityTurn,
			chunks:             marks,
			currentActivity:    source.currentActivity,
			activityShift:      source.activityShift,
			activityFields:     fields,
			activityLabels:     labels,
			agentLinks:         aLinks,
			toolOutputLinks:    tLinks,
			renderedWidth:      width,
			renderedEpoch:      epoch,
			renderedDepth:      m.depth,
			renderedNative:     m.nativeImages,
			renderedCellW:      m.imageCellWidth,
			renderedCellH:      m.imageCellHeight,
			renderedLayoutGen:  c.layoutGen,
			streamFrozenPrefix: streamFrozenPrefix,
			streamFrozenRows:   streamFrozenRows,
			streamFrozenLines:  streamFrozenLines,
		}
		if source.currentActivity {
			c.hasCurrentActivity = true
			c.currentActivityIdx = i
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
		if fits && c.rowsValid && firstChanged > 0 && firstChanged <= len(oldBlocks) && c.blocks[firstChanged-1].startRow+len(c.blocks[firstChanged-1].rows) <= len(c.rows) {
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
	c.lastQuiet = m.quiet
	c.lastDepth = m.depth
	c.totalRows = newOffset
	c.rowsValid = true
	c.structureValid = true
	c.materializedCount = len(c.blocks)
	c.matLo = 0
	c.matHi = len(c.blocks)
	c.dirtyAll = false
	c.dirtyLayout = false
	c.hasDirtyEntries = false
	c.dirtyFromEntry = 0
	c.streamOnly = false
	c.streamDirty = false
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
		oldLen := len(old.rows)
		epoch := style.Epoch()
		rows, lineStarts, imageSpans, frozenPrefix, frozenRows, frozenLines :=
			m.wrapDisplayBlock(&old, &source, width, epoch, followed, nativeSlots)
		c.blocks[bi] = transcriptVisualBlock{
			key:                source.key,
			firstEntry:         source.firstEntry,
			lastEntry:          source.lastEntry,
			text:               source.text,
			cells:              source.cells,
			followed:           followed,
			startRow:           c.streamBlockOffset,
			rowCount:           len(rows),
			rows:               rows,
			lineStarts:         lineStarts,
			images:             append([]style.Image(nil), source.images...),
			baseImages:         source.baseImages,
			imageSpans:         imageSpans,
			activityTurn:       source.activityTurn,
			renderedWidth:      width,
			renderedEpoch:      epoch,
			renderedDepth:      m.depth,
			renderedNative:     m.nativeImages,
			renderedCellW:      m.imageCellWidth,
			renderedCellH:      m.imageCellHeight,
			renderedLayoutGen:  c.layoutGen,
			streamFrozenPrefix: frozenPrefix,
			streamFrozenRows:   frozenRows,
			streamFrozenLines:  frozenLines,
		}
		delta := len(rows) - oldLen
		if delta != 0 {
			for j := bi + 1; j < len(c.blocks); j++ {
				c.blocks[j].startRow += delta
			}
			c.totalRows += delta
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
	c.streamDirty = false
	c.recordOnly = false
	c.valid = true
	return c.rows, true
}

// patchDirtyActivityBlocks rebuilds only the activity block(s) affected by
// dirtyReasoning, dirtyTools, or dirtyFolds, updating trailing startRows and
// c.rows from the first modified block onward.
func (m *replModel) patchDirtyActivityBlocks(width int, now time.Time) ([][]ui.Cell, bool) {
	c := &m.visual
	var targetBuf [8]int
	targets := targetBuf[:0]
	for id := range c.dirtyReasoning {
		r := m.reasoningRecords.get(id)
		if r == nil {
			return nil, false
		}
		bi := c.blockIndexForEntry(r.transcriptIndex)
		if bi >= len(c.blocks) || !c.blocks[bi].isActivity() || !slices.Contains(c.blocks[bi].reasoningIDs, id) {
			return nil, false
		}
		targets = append(targets, bi)
	}
	for id := range c.dirtyTools {
		r := m.toolDisclosures.get(id)
		if r == nil {
			return nil, false
		}
		bi := c.blockIndexForEntry(r.transcriptIndex)
		if bi >= len(c.blocks) || !c.blocks[bi].isActivity() || !slices.Contains(c.blocks[bi].toolDisclosureIDs, id) {
			return nil, false
		}
		targets = append(targets, bi)
	}
	if len(c.dirtyFolds) > 0 {
		for i := range c.blocks {
			if c.blocks[i].isActivity() && c.hasDirtyFold(c.blocks[i].chunks) {
				targets = append(targets, i)
			}
		}
	}
	if len(targets) == 0 {
		return nil, false
	}
	slices.Sort(targets)
	targets = slices.Compact(targets)
	if c.hasCurrentActivity && c.currentActivityIdx >= 0 && c.currentActivityIdx < len(c.blocks) {
		ci := c.currentActivityIdx
		b := &c.blocks[ci]
		if !slices.Contains(targets, ci) && m.isCurrentActivityIDs(b.reasoningIDs, b.toolDisclosureIDs) != b.currentActivity {
			targets = append(targets, ci)
			slices.Sort(targets)
			targets = slices.Compact(targets)
		}
	}

	depth := m.depth
	otherDepth := depth.other()
	if c.activityCache[depth] == nil {
		c.activityCache[depth] = make(map[string]cachedActivityBlock, 4)
	}
	if c.chunksCache == nil {
		c.chunksCache = make(map[string]cachedChunksEntry, 4)
	}
	depthCache := c.activityCache[depth]
	otherCache := c.activityCache[otherDepth]
	epoch := style.Epoch()
	nativeSlots := m.nativeImages && width >= style.MinimumThumbnailCols

	// First pass: lay out each targeted block; if any neighbor spacing invariant
	// flips, abort before mutating c.blocks so the caller falls back cleanly.
	type patchedBlock struct {
		idx         int
		block       transcriptVisualBlock
		oldLen      int
		changed     bool
		isCurrent   bool
		recordDirty bool
		hasLive     bool
		hasFold     bool
		source      transcriptDisplayBlock
		baseImages  []style.Image
		reusedChunk *cachedChunksEntry
	}
	patched := make([]patchedBlock, len(targets))
	for ti, bi := range targets {
		old := c.blocks[bi]
		baseImages := old.baseImages
		if len(baseImages) > 0 {
			baseImages = append([]style.Image(nil), baseImages...)
		}
		source := transcriptDisplayBlock{
			key:               old.key,
			firstEntry:        old.firstEntry,
			lastEntry:         old.lastEntry,
			images:            append([]style.Image(nil), baseImages...),
			baseImages:        baseImages,
			reasoningIDs:      append([]int64(nil), old.reasoningIDs...),
			toolDisclosureIDs: append([]int64(nil), old.toolDisclosureIDs...),
			activityTurn:      old.activityTurn,
		}
		isCurrent := m.isCurrentActivityBlock(&source)
		recordDirty := c.hasDirtyRecord(source.reasoningIDs, source.toolDisclosureIDs)
		var precomputed []activityChunk
		var reusedChunksEntry *cachedChunksEntry
		if !isCurrent && !recordDirty {
			if ch, ok := c.chunksCache[source.key]; ok &&
				slices.Equal(ch.reasoningIDs, source.reasoningIDs) &&
				slices.Equal(ch.toolDisclosureIDs, source.toolDisclosureIDs) {
				if hydrated, ok := m.hydrateCachedChunks(ch.chunks); ok {
					precomputed = hydrated
					chCopy := ch
					reusedChunksEntry = &chCopy
				}
			}
		}
		m.layoutInlineActivityBlockWithChunks(&source, width, now, isCurrent, precomputed)
		rawText := source.text
		hasLive := false
		hasFoldOverride := false
		for j := range source.chunks {
			if source.chunks[j].live {
				hasLive = true
			}
			if len(m.chunkFolds) > 0 {
				if _, ok := m.chunkFolds[source.chunks[j].key]; ok {
					hasFoldOverride = true
				}
			}
		}
		// Spacing: check predecessor activity neighbor before applying spacing.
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
		before, after := "", ""
		if bi > 0 && source.text != "" && activityNeedsLeadingSpace(c.blocks[bi-1].text) {
			before = "\n"
			source.activityShift++
		}
		if bi+1 < len(c.blocks) && source.text != "" {
			next, _, _ := strings.Cut(c.blocks[bi+1].text, "\n")
			if style.HasVisibleNonSpace(next) && !strings.HasSuffix(source.text, "\n") {
				after = "\n"
			}
		}
		if before != "" || after != "" {
			source.text = before + source.text + after
		}
		followed := bi < len(c.blocks)-1
		rows := old.rows
		lineStarts := old.lineStarts
		imageSpans := old.imageSpans
		changed := old.text != source.text || old.followed != followed || !style.ImagesEqual(old.images, source.images)
		if changed {
			cells := style.ParseCells(source.text, ui.StyleClear)
			rows, lineStarts = style.WrapCellRows(cells, width)
			rows, imageSpans = transcriptRowImages(
				rows, lineStarts, followed && (len(cells) == 0 || cells[len(cells)-1].Rune == '\n'), width, source.images, nativeSlots,
				m.imageCellWidth, m.imageCellHeight,
			)
		}
		marks := chunkMarks(source.chunks)
		source.marks = marks
		fields := activityDisplayRows(lineStarts, source.activityShift, source.activityFields)
		labels := activityDisplayRows(lineStarts, source.activityShift, source.activityLabels)
		aLinks := layoutAgentLinks(lineStarts, source.activityShift, source.agentSections)
		tLinks := layoutToolOutputLinks(lineStarts, source.activityShift, source.activityShift+source.activityLines, source.activityTargets, width)
		nextBlock := transcriptVisualBlock{
			key:               source.key,
			firstEntry:        source.firstEntry,
			lastEntry:         source.lastEntry,
			text:              source.text,
			followed:          followed,
			startRow:          old.startRow,
			rowCount:          len(rows),
			rows:              rows,
			lineStarts:        lineStarts,
			images:            append([]style.Image(nil), source.images...),
			baseImages:        baseImages,
			imageSpans:        imageSpans,
			reasoningIDs:      source.reasoningIDs,
			toolDisclosureIDs: source.toolDisclosureIDs,
			activityTurn:      source.activityTurn,
			chunks:            marks,
			currentActivity:   source.currentActivity,
			activityShift:     source.activityShift,
			activityFields:    fields,
			activityLabels:    labels,
			agentLinks:        aLinks,
			toolOutputLinks:   tLinks,
			renderedWidth:     width,
			renderedEpoch:     epoch,
			renderedDepth:     depth,
			renderedNative:    m.nativeImages,
			renderedCellW:     m.imageCellWidth,
			renderedCellH:     m.imageCellHeight,
		}
		source.text = rawText
		patched[ti] = patchedBlock{
			idx:         bi,
			block:       nextBlock,
			oldLen:      len(old.rows),
			changed:     changed,
			isCurrent:   isCurrent,
			recordDirty: recordDirty,
			hasLive:     hasLive,
			hasFold:     hasFoldOverride,
			source:      source,
			baseImages:  baseImages,
			reusedChunk: reusedChunksEntry,
		}
	}

	// Commit phase: update c.blocks, subcaches, startRows, and c.rows.
	firstIdx := patched[0].idx
	if c.blocks[firstIdx].startRow > len(c.rows) {
		return nil, false
	}
	sameLen := true
	for _, p := range patched {
		if len(p.block.rows) != p.oldLen {
			sameLen = false
		}
		c.blocks[p.idx] = p.block
		if p.block.currentActivity {
			c.hasCurrentActivity = true
			c.currentActivityIdx = p.idx
		} else if c.hasCurrentActivity && c.currentActivityIdx == p.idx {
			c.hasCurrentActivity = false
			c.currentActivityIdx = -1
		}
		if p.recordDirty || p.isCurrent {
			delete(depthCache, p.block.key)
			delete(otherCache, p.block.key)
			if p.recordDirty {
				delete(c.chunksCache, p.block.key)
			}
		} else {
			if len(c.dirtyFolds) > 0 {
				if cached, ok := otherCache[p.block.key]; ok && c.hasDirtyFold(cached.marks) {
					delete(otherCache, p.block.key)
				}
			}
			if !p.hasLive {
				depthCache[p.block.key] = cachedActivityBlock{
					key:               p.block.key,
					text:              p.source.text,
					images:            p.source.images,
					baseImages:        p.baseImages,
					reasoningIDs:      append([]int64(nil), p.source.reasoningIDs...),
					toolDisclosureIDs: append([]int64(nil), p.source.toolDisclosureIDs...),
					activityTurn:      p.source.activityTurn,
					marks:             p.block.chunks,
					activityFields:    p.source.activityFields,
					activityLabels:    p.source.activityLabels,
					activityTargets:   p.source.activityTargets,
					activityLines:     p.source.activityLines,
					agentSections:     p.source.agentSections,
					hasFoldOverride:   p.hasFold,
					spacedBefore:      p.block.activityShift > 0,
					spacedAfter:       strings.HasSuffix(p.block.text, "\n") && !strings.HasSuffix(p.source.text, "\n"),
					spacedText:        p.block.text,
					wrappedText:       p.block.text,
					wrappedEpoch:      epoch,
					wrappedFollowed:   p.block.followed,
					wrappedShift:      p.block.activityShift,
					wrappedRows:       p.block.rows,
					wrappedLineStarts: p.block.lineStarts,
					wrappedImageSpans: p.block.imageSpans,
					wrappedFields:     p.block.activityFields,
					wrappedLabels:     p.block.activityLabels,
					wrappedAgentLinks: p.block.agentLinks,
					wrappedToolLinks:  p.block.toolOutputLinks,
				}
				if p.reusedChunk != nil {
					c.chunksCache[p.block.key] = *p.reusedChunk
				}
			}
		}
	}
	if sameLen {
		for _, p := range patched {
			if p.changed {
				copy(c.rows[p.block.startRow:p.block.startRow+len(p.block.rows)], p.block.rows)
			}
		}
	} else {
		rowOff := c.blocks[firstIdx].startRow
		for j := firstIdx; j < len(c.blocks); j++ {
			c.blocks[j].startRow = rowOff
			rowOff += len(c.blocks[j].rows)
		}
		c.totalRows = rowOff
		if c.streamBlockValid && c.streamBlockIdx >= firstIdx && c.streamBlockIdx < len(c.blocks) {
			c.streamBlockOffset = c.blocks[c.streamBlockIdx].startRow
		}
		prefixRows := c.blocks[firstIdx].startRow
		rows := c.rows[:prefixRows]
		for j := firstIdx; j < len(c.blocks); j++ {
			rows = append(rows, c.blocks[j].rows...)
		}
		c.rows = rows
	}
	c.recordOnly = false
	clear(c.dirtyReasoning)
	clear(c.dirtyTools)
	clear(c.dirtyFolds)
	c.valid = true
	return c.rows, true
}

// patchTailEntries keeps all prefix blocks before dirtyFromEntry untouched and
// rebuilds only the tail of m.transcript, avoiding O(N) scans on appends,
// settled assistant replies, and prompt trailer attachments.
func (m *replModel) patchTailEntries(width int, now time.Time) ([][]ui.Cell, bool) {
	c := &m.visual
	cutEntry := max(0, c.dirtyFromEntry-1)
	for id := range c.dirtyReasoning {
		r := m.reasoningRecords.get(id)
		if r == nil {
			return nil, false
		}
		if r.transcriptIndex < cutEntry {
			cutEntry = r.transcriptIndex
		}
	}
	for id := range c.dirtyTools {
		r := m.toolDisclosures.get(id)
		if r == nil {
			return nil, false
		}
		if r.transcriptIndex < cutEntry {
			cutEntry = r.transcriptIndex
		}
	}
	keepBlocks := c.blockIndexForEntry(cutEntry)
	if keepBlocks >= len(c.blocks) {
		keepBlocks = len(c.blocks) - 1
	}
	if c.hasCurrentActivity && c.currentActivityIdx >= 0 && c.currentActivityIdx < keepBlocks {
		b := &c.blocks[c.currentActivityIdx]
		if m.isCurrentActivityIDs(b.reasoningIDs, b.toolDisclosureIDs) != b.currentActivity {
			keepBlocks = c.currentActivityIdx
		}
	}
	if keepBlocks > 0 && c.blocks[keepBlocks-1].isActivity() {
		keepBlocks--
	}
	if keepBlocks <= 0 {
		return nil, false
	}
	prev := &c.blocks[keepBlocks-1]
	if !prev.followed {
		return nil, false
	}
	prefixEntry := 0
	if prev.firstEntry >= 0 {
		prefixEntry = prev.lastEntry
	}
	prefixRows := prev.startRow + len(prev.rows)
	if prefixRows > len(c.rows) {
		return nil, false
	}

	tailPtr, tailSources := m.transcriptDisplayEntriesRangePooled(prefixEntry, false, width, now, true, true, true, false)
	defer returnDisplayBlocks(tailPtr, tailSources)
	if len(tailSources) == 0 {
		return nil, false
	}
	depthCache := c.activityCache[m.depth]
	spaceActivityBlocksWithPrev(tailSources, prev.text, true, depthCache)

	streamKey := ""
	if m.currentAssistant >= prefixEntry && m.currentAssistant < len(m.transcript) {
		streamKey = m.entryBlockKey(m.currentAssistant)
	}
	if c.streamBlockValid && (c.streamBlockIdx >= keepBlocks || m.currentAssistant < 0 || m.currentAssistant >= prefixEntry) {
		c.streamBlockValid = false
	}
	if c.hasCurrentActivity && c.currentActivityIdx >= keepBlocks {
		c.hasCurrentActivity = false
		c.currentActivityIdx = -1
	}

	oldTail := c.blocks[keepBlocks:]
	newTotalBlocks := keepBlocks + len(tailSources)
	if cap(c.blocks) < newTotalBlocks {
		grown := make([]transcriptVisualBlock, newTotalBlocks, max(newTotalBlocks, cap(c.blocks)*2))
		copy(grown, c.blocks[:keepBlocks])
		c.blocks = grown
	} else {
		if newTotalBlocks < len(c.blocks) {
			clear(c.blocks[newTotalBlocks:])
		}
		c.blocks = c.blocks[:newTotalBlocks]
	}

	epoch := style.Epoch()
	nativeSlots := m.nativeImages && width >= style.MinimumThumbnailCols
	newOffset := prefixRows
	rows := c.rows[:prefixRows]
	for j, source := range tailSources {
		i := keepBlocks + j
		followed := j < len(tailSources)-1
		var old transcriptVisualBlock
		if j < len(oldTail) {
			old = oldTail[j]
		}
		bRows := old.rows
		lineStarts := old.lineStarts
		imageSpans := old.imageSpans
		changed := j >= len(oldTail) ||
			(len(source.activityTargets)+len(source.activityFields) > 0 && len(lineStarts) == 0) ||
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
		if changed && source.cells == nil && source.isActivity() {
			if cached, ok := depthCache[source.key]; ok &&
				cached.wrappedRows != nil &&
				cached.wrappedEpoch == style.Epoch() &&
				cached.wrappedText == source.text &&
				cached.wrappedFollowed == followed &&
				cached.wrappedShift == source.activityShift &&
				style.ImagesEqual(cached.images, source.images) {
				bRows = cached.wrappedRows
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
		streamFrozenPrefix := old.streamFrozenPrefix
		streamFrozenRows := old.streamFrozenRows
		streamFrozenLines := old.streamFrozenLines
		if changed && !reusedWrapped {
			bRows, lineStarts, imageSpans, streamFrozenPrefix, streamFrozenRows, streamFrozenLines =
				m.wrapDisplayBlock(&old, &source, width, epoch, followed, nativeSlots)
		} else if reusedWrapped {
			streamFrozenPrefix = ""
			streamFrozenRows = 0
			streamFrozenLines = 0
		}
		if !reusedWrapped && (changed || old.activityShift != source.activityShift || j >= len(oldTail)) {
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
					cached.wrappedEpoch = style.Epoch()
					cached.wrappedFollowed = followed
					cached.wrappedShift = source.activityShift
					cached.wrappedRows = bRows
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
			key:                source.key,
			firstEntry:         source.firstEntry,
			lastEntry:          source.lastEntry,
			text:               source.text,
			cells:              source.cells,
			followed:           followed,
			startRow:           newOffset,
			rowCount:           len(bRows),
			rows:               bRows,
			lineStarts:         lineStarts,
			images:             imagesCopy,
			baseImages:         source.baseImages,
			imageSpans:         imageSpans,
			reasoningIDs:       reasoningCopy,
			toolDisclosureIDs:  toolsCopy,
			turnTrailerID:      source.turnTrailerID,
			activityTurn:       source.activityTurn,
			chunks:             marks,
			currentActivity:    source.currentActivity,
			activityShift:      source.activityShift,
			activityFields:     fields,
			activityLabels:     labels,
			agentLinks:         aLinks,
			toolOutputLinks:    tLinks,
			renderedWidth:      width,
			renderedEpoch:      epoch,
			renderedDepth:      m.depth,
			renderedNative:     m.nativeImages,
			renderedCellW:      m.imageCellWidth,
			renderedCellH:      m.imageCellHeight,
			renderedLayoutGen:  c.layoutGen,
			streamFrozenPrefix: streamFrozenPrefix,
			streamFrozenRows:   streamFrozenRows,
			streamFrozenLines:  streamFrozenLines,
		}
		if source.currentActivity {
			c.hasCurrentActivity = true
			c.currentActivityIdx = i
		}
		if streamKey != "" && source.key == streamKey {
			c.streamBlockValid = true
			c.streamBlockIdx = i
			c.streamBlockEntry = m.currentAssistant
			c.streamBlockOffset = newOffset
		}
		rows = append(rows, bRows...)
		newOffset += len(bRows)
	}
	c.rows = rows
	c.totalRows = newOffset
	c.materializedCount = len(c.blocks)
	c.matLo = 0
	c.matHi = len(c.blocks)
	c.lastTranscriptLen = len(m.transcript)
	c.hasDirtyEntries = false
	c.dirtyFromEntry = 0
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
	var frozenPrefix string
	images := m.transcript[i].images
	if prefix := m.streamTypewriter.Prefix(); prefix != nil {
		cells = append([]ui.Cell{}, prefix...)
		entry = ui.CellsToString(prefix)
	} else if len(images) == 0 && m.streamFrozenRenderedLen > 0 && m.streamFrozenRenderedLen <= len(entry) && strings.HasSuffix(entry[:m.streamFrozenRenderedLen], "\n") {
		frozenPrefix = entry[:m.streamFrozenRenderedLen]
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
		key:                m.entryBlockKey(i),
		firstEntry:         i,
		lastEntry:          i + 1,
		text:               entry,
		cells:              cells,
		streamFrozenPrefix: frozenPrefix,
		images:             images,
		baseImages:         images,
		activityTurn:       m.transcript[i].activityTurn,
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
	return m.transcriptDisplayEntriesRangePooled(0, true, width, now, populateCache, useActivityCache, useChunksCache, true)
}

func (m *replModel) transcriptDisplayEntriesRangePooled(startEntry int, includeMasthead bool, width int, now time.Time, populateCache, useActivityCache, useChunksCache, pruneCache bool) (*[]transcriptDisplayBlock, []transcriptDisplayBlock) {
	blocksPtr, blocks := borrowDisplayBlocks(max(len(m.transcript)-startEntry, 0) + 2)
	if includeMasthead {
		if masthead, ok := m.mastheadBlock(width); ok {
			blocks = append(blocks, masthead)
		}
	}
	for i := startEntry; i < len(m.transcript); i++ {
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
			firstEntry:    i,
			lastEntry:     i + 1,
			text:          entry,
			images:        m.transcript[i].images,
			baseImages:    m.transcript[i].images,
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
	laidOutPtr, laidOut := m.layoutInlineActivityBlocksPooled(blocks, width, now, populateCache, useActivityCache, useChunksCache, pruneCache)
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
	_, total, _, _ := m.paintTranscriptViewport(width, max(1, viewportHeight), time.Now())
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
