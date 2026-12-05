package main

import (
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/markdown"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	ui "github.com/metaspartan/gotui/v5"
)

// Lazy viewport materialization: keeps transcript rendering O(viewport) across
// width toggles, theme previews, Ctrl-O depth flips, and long histories by
// maintaining a lightweight block skeleton and materializing only blocks near
// the visible window.

const (
	// maxMaterializedBlocks caps how many transcript blocks retain their
	// wrapped [][]ui.Cell rows during viewport painting so live UI heap stays
	// O(1) across tens of thousands of visual rows.
	maxMaterializedBlocks = 256
	// keepMaterializedMargin is the number of blocks retained on each side of
	// the visible viewport whenever distant block eviction runs.
	keepMaterializedMargin = 64
)

// paintTranscriptViewport updates the transcript block skeleton, materializes
// only blocks intersecting the settled viewport (plus a scroll buffer), and
// returns the visible rows along with total row count and scroll state.
func (m *replModel) paintTranscriptViewport(width, viewportHeight int, now time.Time) (visibleRows [][]ui.Cell, totalRows int, topRow int, pinBottom bool) {
	if width < 1 {
		width = 1
	}
	if viewportHeight < 1 {
		viewportHeight = 1
	}
	m.syncVisualState(width, now)
	c := &m.visual
	if len(c.blocks) == 0 {
		topRow, pinBottom = m.settleScroll(0, viewportHeight)
		c.viewportRows = c.viewportRows[:0]
		return c.viewportRows, 0, topRow, pinBottom
	}

	buffer := max(24, viewportHeight)
	maxPasses := len(c.blocks) + 2
	for pass := 0; pass < maxPasses; pass++ {
		topRow, pinBottom = m.settleScroll(c.totalRows, viewportHeight)
		visStart, visEnd := viewportRowBounds(c.totalRows, viewportHeight, topRow, pinBottom)
		matStart := max(0, visStart-buffer)
		matEnd := min(c.totalRows, visEnd+buffer)
		startIdx, endIdx := c.blockRangeForRows(matStart, matEnd)
		if !m.materializeBlockRange(startIdx, endIdx, width, now, !pinBottom) {
			break
		}
	}

	// Keep the running turn's currentActivity block fresh even while scrolled
	// up so affordance handoff tracking stays exact off-screen.
	if m.busy && c.hasCurrentActivity && c.currentActivityIdx >= 0 && c.currentActivityIdx < len(c.blocks) {
		ci := c.currentActivityIdx
		if !c.blocks[ci].isFresh(width, c.epoch, m.depth, m.nativeImages, m.imageCellWidth, m.imageCellHeight, c.layoutGen) {
			m.materializeBlockRange(ci, ci+1, width, now, !m.followBottom)
		}
	}

	topRow, pinBottom = m.settleScroll(c.totalRows, viewportHeight)
	visStart, visEnd := viewportRowBounds(c.totalRows, viewportHeight, topRow, pinBottom)
	c.viewportRows = c.viewportRows[:0]
	startIdx, endIdx := c.blockRangeForRows(visStart, visEnd)
	for i := startIdx; i < endIdx; i++ {
		b := &c.blocks[i]
		from := max(0, visStart-b.startRow)
		to := min(len(b.rows), visEnd-b.startRow)
		if from < to {
			c.viewportRows = append(c.viewportRows, b.rows[from:to]...)
		}
	}
	if !c.rowsValid && c.rows != nil {
		c.rows = nil
	}
	if c.materializedCount > maxMaterializedBlocks {
		c.evictDistantBlocks(startIdx, endIdx)
	}
	return c.viewportRows, c.totalRows, topRow, pinBottom
}

// evictDistantBlocks drops wrapped cell rows and derived caches for blocks far
// outside [visStartIdx, visEndIdx), keeping their structural identity,
// startRow, and rowCount so scroll geometry stays exact and UI heap stays O(1).
func (c *transcriptVisualCache) evictDistantBlocks(visStartIdx, visEndIdx int) {
	n := len(c.blocks)
	if n == 0 {
		c.materializedCount = 0
		c.matLo, c.matHi = 0, 0
		return
	}
	keepLo := max(0, visStartIdx-keepMaterializedMargin)
	keepHi := min(n, visEndIdx+keepMaterializedMargin)

	evict := func(i int) {
		if (c.hasCurrentActivity && i == c.currentActivityIdx) ||
			(c.streamBlockValid && i == c.streamBlockIdx) {
			return
		}
		b := &c.blocks[i]
		if len(b.rows) == 0 {
			return
		}
		b.rows = nil
		b.lineStarts = nil
		b.cells = nil
		b.images = nil
		b.imageSpans = nil
		b.activityFields = nil
		b.activityLabels = nil
		b.agentLinks = nil
		b.toolOutputLinks = nil
		b.clearStreamWrapCache()
		if b.isActivity() {
			b.text = ""
			delete(c.activityCache[0], b.key)
			delete(c.activityCache[1], b.key)
			delete(c.chunksCache, b.key)
		}
		b.dirty = true
		c.materializedCount--
	}

	lo := max(0, c.matLo)
	hi := min(n, c.matHi)
	for i := lo; i < min(keepLo, hi); i++ {
		evict(i)
	}
	for i := max(keepHi, lo); i < hi; i++ {
		evict(i)
	}
	if c.materializedCount < 0 {
		c.materializedCount = 0
	}
	c.matLo, c.matHi = keepLo, keepHi
	if c.hasCurrentActivity && c.currentActivityIdx >= 0 && c.currentActivityIdx < n && len(c.blocks[c.currentActivityIdx].rows) > 0 {
		c.matLo = min(c.matLo, c.currentActivityIdx)
		c.matHi = max(c.matHi, c.currentActivityIdx+1)
	}
	if c.streamBlockValid && c.streamBlockIdx >= 0 && c.streamBlockIdx < n && len(c.blocks[c.streamBlockIdx].rows) > 0 {
		c.matLo = min(c.matLo, c.streamBlockIdx)
		c.matHi = max(c.matHi, c.streamBlockIdx+1)
	}

	// Cap orphaned activity/chunk cache keys left behind by earlier depth or
	// scroll positions so subcaches stay bounded too.
	if len(c.activityCache[0])+len(c.activityCache[1]) > maxMaterializedBlocks*3 || len(c.chunksCache) > maxMaterializedBlocks*2 {
		live := make(map[string]struct{}, max(0, keepHi-keepLo)+2)
		for i := keepLo; i < keepHi; i++ {
			if c.blocks[i].isActivity() {
				live[c.blocks[i].key] = struct{}{}
			}
		}
		if c.hasCurrentActivity && c.currentActivityIdx >= 0 && c.currentActivityIdx < n {
			live[c.blocks[c.currentActivityIdx].key] = struct{}{}
		}
		for d := range c.activityCache {
			for k := range c.activityCache[d] {
				if _, ok := live[k]; !ok {
					delete(c.activityCache[d], k)
				}
			}
		}
		for k := range c.chunksCache {
			if _, ok := live[k]; !ok {
				delete(c.chunksCache, k)
			}
		}
	}
}

func viewportRowBounds(totalRows, viewportHeight, topRow int, pinBottom bool) (start, end int) {
	if totalRows <= 0 || viewportHeight <= 0 {
		return 0, 0
	}
	if pinBottom {
		if totalRows > viewportHeight {
			return totalRows - viewportHeight, totalRows
		}
		return 0, totalRows
	}
	start = max(0, min(topRow, totalRows))
	end = min(totalRows, start+viewportHeight)
	return start, end
}

// syncVisualState brings c.blocks' structure and per-block dirty flags up to
// date for width and the current style epoch/depth without eagerly rendering
// off-screen blocks.
func (m *replModel) syncVisualState(width int, now time.Time) {
	if width < 1 {
		width = 1
	}
	m.markdownWidth = width
	if m.currentAssistant >= 0 && m.currentAssistant < len(m.transcript) && m.transcript[m.currentAssistant].markdownWidth != width {
		m.renderAssistantStream(now)
	}
	if m.nativeImages && m.refreshTranscriptImageSourcesAt(width, now) {
		m.visual.invalidate()
	}

	c := &m.visual
	epoch := style.Epoch()
	geometryFits := c.geometryFits(width, m.nativeImages, m.imageCellWidth, m.imageCellHeight)

	hold := &m.activityHold
	if hold.pending && (!m.busy || hold.turn != m.activityTurn || !now.Before(hold.until)) {
		for i := len(c.blocks) - 1; i >= 0; i-- {
			b := &c.blocks[i]
			if b.activityTurn == hold.turn && b.isActivity() {
				b.dirty = true
				c.rowsValid = false
				c.valid = false
			} else if b.activityTurn > 0 && b.activityTurn < hold.turn {
				break
			}
		}
		for d := range c.activityCache {
			for k, cached := range c.activityCache[d] {
				if cached.activityTurn == hold.turn {
					delete(c.activityCache[d], k)
				}
			}
		}
		hold.pending = false
	}
	if !m.busy || hold.turn != m.activityTurn {
		*hold = collapsedActivityHold{}
	}

	if c.dirtyAll {
		c.activityCache = [2]map[string]cachedActivityBlock{}
		c.chunksCache = nil
		c.structureValid = false
		c.rowsValid = false
		c.valid = false
	} else {
		if !geometryFits || c.dirtyLayout {
			c.activityCache = [2]map[string]cachedActivityBlock{}
			if c.dirtyLayout {
				c.layoutGen++
			}
			c.rowsValid = false
			c.valid = false
		}
		if c.epoch != epoch || c.lastDepth != m.depth {
			c.rowsValid = false
			c.valid = false
		}
	}

	needFullSkeleton := !c.structureValid || c.lastQuiet != m.quiet
	if !needFullSkeleton {
		hasMasthead := len(c.blocks) > 0 && c.blocks[0].firstEntry == -1
		wantMasthead := m.masthead.enabled && !m.quiet && width >= 1
		if hasMasthead != wantMasthead {
			needFullSkeleton = true
		}
	}

	if needFullSkeleton {
		m.rebuildVisualSkeleton(width)
	} else if c.hasDirtyEntries || c.lastTranscriptLen != len(m.transcript) {
		from := c.dirtyFromEntry
		if !c.hasDirtyEntries {
			from = min(c.lastTranscriptLen, len(m.transcript))
		}
		m.patchVisualSkeletonFrom(from, width)
	}

	if c.streamDirty || c.streamOnly {
		if c.streamBlockValid && c.streamBlockIdx >= 0 && c.streamBlockIdx < len(c.blocks) && c.streamBlockEntry == m.currentAssistant {
			c.blocks[c.streamBlockIdx].dirty = true
			c.rowsValid = false
			c.valid = false
		} else if m.currentAssistant >= 0 && m.currentAssistant < len(m.transcript) {
			m.patchVisualSkeletonFrom(m.currentAssistant, width)
		}
		c.streamDirty = false
		c.streamOnly = false
	}

	if len(c.dirtyReasoning) > 0 {
		for id := range c.dirtyReasoning {
			r := m.reasoningRecords.get(id)
			if r == nil {
				continue
			}
			bi := c.blockIndexForEntry(r.transcriptIndex)
			if bi < len(c.blocks) && c.blocks[bi].isActivity() && slices.Contains(c.blocks[bi].reasoningIDs, id) {
				b := &c.blocks[bi]
				b.dirty = true
				delete(c.activityCache[0], b.key)
				delete(c.activityCache[1], b.key)
				delete(c.chunksCache, b.key)
				c.rowsValid = false
				c.valid = false
			}
		}
		clear(c.dirtyReasoning)
	}
	if len(c.dirtyTools) > 0 {
		for id := range c.dirtyTools {
			r := m.toolDisclosures.get(id)
			if r == nil {
				continue
			}
			bi := c.blockIndexForEntry(r.transcriptIndex)
			if bi < len(c.blocks) && c.blocks[bi].isActivity() && slices.Contains(c.blocks[bi].toolDisclosureIDs, id) {
				b := &c.blocks[bi]
				b.dirty = true
				delete(c.activityCache[0], b.key)
				delete(c.activityCache[1], b.key)
				delete(c.chunksCache, b.key)
				c.rowsValid = false
				c.valid = false
			}
		}
		clear(c.dirtyTools)
	}
	if len(c.dirtyFolds) > 0 {
		for i := range c.blocks {
			b := &c.blocks[i]
			if b.isActivity() && c.hasDirtyFold(b.chunks) {
				b.dirty = true
				delete(c.activityCache[0], b.key)
				delete(c.activityCache[1], b.key)
				c.rowsValid = false
				c.valid = false
			}
		}
		for d := range c.activityCache {
			for k, cached := range c.activityCache[d] {
				if c.hasDirtyFold(cached.marks) {
					delete(c.activityCache[d], k)
				}
			}
		}
		clear(c.dirtyFolds)
	}

	// Track currentActivity transitions on turn start/finish without scanning.
	if c.hasCurrentActivity && c.currentActivityIdx >= 0 && c.currentActivityIdx < len(c.blocks) {
		b := &c.blocks[c.currentActivityIdx]
		if m.isCurrentActivityIDs(b.reasoningIDs, b.toolDisclosureIDs) != b.currentActivity {
			b.dirty = true
			c.rowsValid = false
			c.valid = false
			if !m.busy {
				c.hasCurrentActivity = false
				c.currentActivityIdx = -1
			}
		}
	}
	if m.busy {
		if idx, ok := m.latestTurnActivityEntry(); ok {
			bi := c.blockIndexForEntry(idx)
			if bi < len(c.blocks) && c.blocks[bi].isActivity() {
				b := &c.blocks[bi]
				if c.hasCurrentActivity && c.currentActivityIdx != bi && c.currentActivityIdx >= 0 && c.currentActivityIdx < len(c.blocks) {
					c.blocks[c.currentActivityIdx].dirty = true
				}
				c.hasCurrentActivity = true
				c.currentActivityIdx = bi
				if !b.currentActivity {
					b.dirty = true
					c.rowsValid = false
					c.valid = false
				}
			}
		}
	}

	c.width = width
	c.nativeImages = m.nativeImages
	c.cellWidth = m.imageCellWidth
	c.cellHeight = m.imageCellHeight
	c.epoch = epoch
	c.lastTranscriptLen = len(m.transcript)
	c.lastQuiet = m.quiet
	c.lastDepth = m.depth
	c.dirtyAll = false
	c.dirtyLayout = false
	c.hasDirtyEntries = false
	c.dirtyFromEntry = 0
	c.recordOnly = false
	c.structureValid = true
}

func (m *replModel) latestTurnActivityEntry() (int, bool) {
	var tool *toolDisclosureRecord
	var thought *reasoningRecord
	if n := len(m.turnToolDisclosureIDs); n > 0 {
		tool = m.toolDisclosures.get(m.turnToolDisclosureIDs[n-1])
	}
	if n := len(m.turnReasoningIDs); n > 0 {
		thought = m.reasoningRecords.get(m.turnReasoningIDs[n-1])
	}
	if tool != nil && (thought == nil || tool.transcriptIndex >= thought.transcriptIndex) {
		return tool.transcriptIndex, true
	}
	if thought != nil {
		return thought.transcriptIndex, true
	}
	return 0, false
}

// rebuildVisualSkeleton builds the complete structural block list without
// laying out, parsing, or wrapping any block.
func (m *replModel) rebuildVisualSkeleton(width int) {
	c := &m.visual
	oldBlocks := c.blocks
	oldByKey := make(map[string]int, len(oldBlocks))
	for i := range oldBlocks {
		oldByKey[oldBlocks[i].key] = oldBlocks[i].rowHeight()
	}

	next := make([]transcriptVisualBlock, 0, len(m.transcript)+1)
	next = m.appendSkeletonRange(next, 0, m.masthead.enabled && !m.quiet && width >= 1, oldByKey)
	offset := 0
	c.streamBlockValid = false
	c.hasCurrentActivity = false
	c.currentActivityIdx = -1
	for i := range next {
		next[i].followed = i < len(next)-1
		next[i].startRow = offset
		offset += next[i].rowHeight()
		if next[i].firstEntry >= 0 && next[i].firstEntry == m.currentAssistant && !next[i].isActivity() {
			c.streamBlockValid = true
			c.streamBlockIdx = i
			c.streamBlockEntry = m.currentAssistant
			c.streamBlockOffset = next[i].startRow
		}
		if next[i].isActivity() && m.isCurrentActivityIDs(next[i].reasoningIDs, next[i].toolDisclosureIDs) {
			c.hasCurrentActivity = true
			c.currentActivityIdx = i
		}
	}
	c.blocks = next
	c.totalRows = offset
	c.materializedCount = 0
	c.matLo, c.matHi = 0, 0
	c.rowsValid = false
	c.valid = false
}

// patchVisualSkeletonFrom keeps c.blocks[:keepBlocks] untouched and rebuilds
// only the structural skeleton for entries at the tail from fromEntry onward.
func (m *replModel) patchVisualSkeletonFrom(fromEntry, width int) {
	c := &m.visual
	if len(c.blocks) == 0 || fromEntry <= 0 {
		m.rebuildVisualSkeleton(width)
		return
	}
	cutEntry := max(0, fromEntry-1)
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
		m.rebuildVisualSkeleton(width)
		return
	}
	prev := &c.blocks[keepBlocks-1]
	if !prev.followed {
		m.rebuildVisualSkeleton(width)
		return
	}
	prefixEntry := 0
	if prev.firstEntry >= 0 {
		prefixEntry = prev.lastEntry
	}

	var oldTailHeights map[string]int
	if keepBlocks < len(c.blocks) {
		oldTailHeights = make(map[string]int, len(c.blocks)-keepBlocks)
		for i := keepBlocks; i < len(c.blocks); i++ {
			oldTailHeights[c.blocks[i].key] = c.blocks[i].rowHeight()
			if len(c.blocks[i].rows) > 0 {
				c.materializedCount = max(0, c.materializedCount-1)
			}
		}
		if c.matHi > keepBlocks {
			c.matHi = keepBlocks
		}
		if c.materializedCount == 0 {
			c.matLo, c.matHi = 0, 0
		}
	}
	var tailBuf [8]transcriptVisualBlock
	tail := m.appendSkeletonRange(tailBuf[:0], prefixEntry, false, oldTailHeights)
	if len(tail) == 0 {
		m.rebuildVisualSkeleton(width)
		return
	}

	if c.streamBlockValid && (c.streamBlockIdx >= keepBlocks || m.currentAssistant < 0 || m.currentAssistant >= prefixEntry) {
		c.streamBlockValid = false
	}
	if c.hasCurrentActivity && c.currentActivityIdx >= keepBlocks {
		c.hasCurrentActivity = false
		c.currentActivityIdx = -1
	}

	prefixRows := prev.startRow + prev.rowHeight()
	newLen := keepBlocks + len(tail)
	if cap(c.blocks) < newLen {
		grown := make([]transcriptVisualBlock, newLen, max(newLen, cap(c.blocks)*2))
		copy(grown, c.blocks[:keepBlocks])
		c.blocks = grown
	} else {
		if newLen < len(c.blocks) {
			clear(c.blocks[newLen:])
		}
		c.blocks = c.blocks[:newLen]
	}
	offset := prefixRows
	for j := range tail {
		i := keepBlocks + j
		tail[j].followed = j < len(tail)-1
		tail[j].startRow = offset
		offset += tail[j].rowHeight()
		c.blocks[i] = tail[j]
		if tail[j].firstEntry >= 0 && tail[j].firstEntry == m.currentAssistant && !tail[j].isActivity() {
			c.streamBlockValid = true
			c.streamBlockIdx = i
			c.streamBlockEntry = m.currentAssistant
			c.streamBlockOffset = tail[j].startRow
		}
		if tail[j].isActivity() && m.isCurrentActivityIDs(tail[j].reasoningIDs, tail[j].toolDisclosureIDs) {
			c.hasCurrentActivity = true
			c.currentActivityIdx = i
		}
	}
	c.totalRows = offset
	c.rowsValid = false
	c.valid = false
}

func (m *replModel) appendSkeletonRange(dst []transcriptVisualBlock, startEntry int, includeMasthead bool, oldHeights map[string]int) []transcriptVisualBlock {
	if includeMasthead {
		est := oldHeights["masthead"]
		if est <= 0 {
			est = 8
		}
		dst = append(dst, transcriptVisualBlock{
			key:        "masthead",
			firstEntry: -1,
			lastEntry:  -1,
			rowCount:   est,
			dirty:      true,
		})
	}
	for i := startEntry; i < len(m.transcript); i++ {
		reasoningID := m.reasoningRecords.idAt(i)
		toolDisclosureID := m.toolDisclosures.idAt(i)
		turnTrailerID := m.turnTrailers.idAt(i)
		if m.quiet && (reasoningID != 0 || toolDisclosureID != 0) {
			continue
		}
		if i == m.currentAssistant {
			if strings.TrimRight(m.transcript[i].text, "\r\n") == "" {
				continue
			}
			key := m.entryBlockKey(i)
			est := oldHeights[key]
			if est <= 0 {
				est = max(1, strings.Count(m.transcript[i].text, "\n")+1)
			}
			dst = append(dst, transcriptVisualBlock{
				key:          key,
				firstEntry:   i,
				lastEntry:    i + 1,
				baseImages:   m.transcript[i].images,
				activityTurn: m.transcript[i].activityTurn,
				rowCount:     est,
				dirty:        true,
			})
			continue
		}
		isAct := reasoningID != 0 || toolDisclosureID != 0
		if isAct && len(dst) > 0 {
			prev := &dst[len(dst)-1]
			if prev.turnTrailerID == 0 && prev.isActivity() && prev.activityTurn == m.transcript[i].activityTurn {
				if reasoningID != 0 {
					prev.reasoningIDs = append(prev.reasoningIDs, reasoningID)
				}
				if toolDisclosureID != 0 {
					prev.toolDisclosureIDs = append(prev.toolDisclosureIDs, toolDisclosureID)
				}
				if len(m.transcript[i].images) > 0 {
					prev.baseImages = append(prev.baseImages, m.transcript[i].images...)
				}
				prev.lastEntry = i + 1
				if !strings.HasPrefix(prev.key, "section:") {
					prev.key = formatActivityKey(prev.reasoningIDs, prev.toolDisclosureIDs)
				}
				if est := oldHeights[prev.key]; est > 0 {
					prev.rowCount = est
				}
				continue
			}
		}
		key := m.entryBlockKey(i)
		var rIDs, tIDs []int64
		if reasoningID != 0 {
			rIDs = []int64{reasoningID}
		}
		if toolDisclosureID != 0 {
			tIDs = []int64{toolDisclosureID}
		}
		if isAct && !strings.HasPrefix(key, "section:") {
			key = formatActivityKey(rIDs, tIDs)
		}
		est := oldHeights[key]
		if est <= 0 {
			if isAct {
				est = 1
			} else {
				est = max(1, strings.Count(m.transcript[i].text, "\n")+1)
			}
		}
		var baseImgs []style.Image
		if len(m.transcript[i].images) > 0 {
			baseImgs = append([]style.Image(nil), m.transcript[i].images...)
		}
		dst = append(dst, transcriptVisualBlock{
			key:               key,
			firstEntry:        i,
			lastEntry:         i + 1,
			baseImages:        baseImgs,
			reasoningIDs:      rIDs,
			toolDisclosureIDs: tIDs,
			turnTrailerID:     turnTrailerID,
			activityTurn:      m.transcript[i].activityTurn,
			rowCount:          est,
			dirty:             true,
		})
	}
	return dst
}

// materializeBlockRange materializes every stale block in [startIdx, endIdx),
// updates trailing startRow offsets once, and compensates m.scrollAnchor when
// adjustAnchor is true so visible text never jumps on resize or scroll-up.
// Reports whether any block was materialized.
func (m *replModel) materializeBlockRange(startIdx, endIdx, width int, now time.Time, adjustAnchor bool) bool {
	c := &m.visual
	if startIdx < 0 {
		startIdx = 0
	}
	if endIdx > len(c.blocks) {
		endIdx = len(c.blocks)
	}
	if startIdx >= endIdx {
		return false
	}

	epoch := c.epoch
	depth := m.depth
	native := m.nativeImages
	cellW, cellH := m.imageCellWidth, m.imageCellHeight
	layoutGen := c.layoutGen

	anyStale := false
	for i := startIdx; i < endIdx; i++ {
		if !c.blocks[i].isFresh(width, epoch, depth, native, cellW, cellH, layoutGen) {
			anyStale = true
			break
		}
	}
	if !anyStale {
		return false
	}

	origAnchor := m.scrollAnchor
	anchorShift := 0
	cumDelta := 0
	for i := startIdx; i < endIdx; i++ {
		origStart := c.blocks[i].startRow
		oldH := c.blocks[i].rowHeight()
		wasRendered := c.blocks[i].renderedWidth > 0
		c.blocks[i].startRow = origStart + cumDelta
		if c.blocks[i].isFresh(width, epoch, depth, native, cellW, cellH, layoutGen) {
			continue
		}
		m.materializeBlock(i, width, now)
		newH := c.blocks[i].rowHeight()
		delta := newH - oldH
		cumDelta += delta
		if adjustAnchor && delta != 0 {
			if wasRendered || origStart+oldH <= origAnchor {
				anchorShift += anchorShiftForResizedEntry(origAnchor, origStart, oldH, newH)
			}
		}
	}
	if cumDelta != 0 {
		for j := endIdx; j < len(c.blocks); j++ {
			c.blocks[j].startRow += cumDelta
		}
		c.totalRows += cumDelta
		if c.streamBlockValid && c.streamBlockIdx >= startIdx && c.streamBlockIdx < len(c.blocks) {
			c.streamBlockOffset = c.blocks[c.streamBlockIdx].startRow
		}
	}
	if adjustAnchor && anchorShift != 0 {
		m.scrollAnchor = max(0, origAnchor+anchorShift)
	}
	c.rowsValid = false
	return true
}

// materializeBlock lays out, parses, and wraps c.blocks[i] for width and the
// current epoch/depth.
func (m *replModel) materializeBlock(i, width int, now time.Time) {
	c := &m.visual
	b := &c.blocks[i]
	hadRows := len(b.rows) > 0
	defer func() {
		hasRows := len(c.blocks[i].rows) > 0
		if !hadRows && hasRows {
			if c.materializedCount == 0 {
				c.matLo, c.matHi = i, i+1
			} else {
				c.matLo = min(c.matLo, i)
				c.matHi = max(c.matHi, i+1)
			}
			c.materializedCount++
		} else if hadRows && !hasRows {
			c.materializedCount = max(0, c.materializedCount-1)
		}
	}()
	epoch := c.epoch
	depth := m.depth
	nativeSlots := m.nativeImages && width >= style.MinimumThumbnailCols
	followed := i < len(c.blocks)-1
	b.followed = followed

	// 1. Masthead block.
	if b.firstEntry == -1 {
		masthead, ok := m.mastheadBlock(width)
		if !ok {
			b.text = ""
			b.cells = nil
			b.rows = nil
			b.rowCount = 0
			b.lineStarts = nil
			b.images = nil
			b.imageSpans = nil
		} else {
			cells := style.ParseCells(masthead.text, ui.StyleClear)
			rows, lineStarts := style.WrapCellRows(cells, width)
			rows, imageSpans := transcriptRowImages(
				rows, lineStarts, followed && (len(cells) == 0 || cells[len(cells)-1].Rune == '\n'), width, masthead.images, nativeSlots,
				m.imageCellWidth, m.imageCellHeight,
			)
			b.text = masthead.text
			b.cells = nil
			b.rows = rows
			b.rowCount = len(rows)
			b.lineStarts = lineStarts
			b.images = append([]style.Image(nil), masthead.images...)
			b.imageSpans = imageSpans
		}
		b.renderedWidth = width
		b.renderedEpoch = epoch
		b.renderedDepth = depth
		b.renderedNative = m.nativeImages
		b.renderedCellW = m.imageCellWidth
		b.renderedCellH = m.imageCellHeight
		b.renderedLayoutGen = c.layoutGen
		b.dirty = false
		return
	}

	// 2. Non-activity transcript entry.
	if !b.isActivity() {
		entryIdx := b.firstEntry
		oldText := b.text
		var source transcriptDisplayBlock

		if entryIdx == m.currentAssistant {
			var ok bool
			source, ok = m.streamingAssistantBlock(entryIdx)
			if !ok {
				b.text = ""
				b.cells = nil
				b.rows = nil
				b.rowCount = 0
				b.lineStarts = nil
				b.images = nil
				b.imageSpans = nil
				b.clearStreamWrapCache()
				b.renderedWidth = width
				b.renderedEpoch = epoch
				b.renderedDepth = depth
				b.renderedNative = m.nativeImages
				b.renderedCellW = m.imageCellWidth
				b.renderedCellH = m.imageCellHeight
				b.renderedLayoutGen = c.layoutGen
				b.dirty = false
				return
			}
		} else {
			b.clearStreamWrapCache()
			entry := &m.transcript[entryIdx]
			if entry.markdownSource != "" && entry.markdownWidth != width {
				if entry.codeCache == nil {
					entry.codeCache = &markdown.CodeCache{}
				}
				rendered, imgs, _, _ := markdown.RenderWithWidth(entry.markdownSource, m.imageBaseDir, false, entry.codeCache, width)
				entry.markdownWidth = width
				entry.text = rendered
				if len(imgs) == 0 {
					entry.images = nil
					m.setTranscriptImageTracked(entryIdx, false)
				} else {
					entry.images = append([]style.Image(nil), imgs...)
					m.setTranscriptImageTracked(entryIdx, true)
				}
			}
			text := entry.text
			if q, ok := m.affordances.queued[entryIdx]; ok && !q.fading.IsZero() {
				text = q.text
			}
			if entry.trailer != nil {
				text = m.promptWithTrailer(entry, text, width)
			}
			if m.userPromptBlankRow(entryIdx) {
				text += "\n"
			}
			source = transcriptDisplayBlock{
				text:   text,
				images: entry.images,
			}
		}

		text := source.text
		cells := source.cells
		images := source.images
		canReuseRows := b.rows != nil &&
			b.renderedWidth == width && b.renderedEpoch == epoch &&
			b.renderedNative == m.nativeImages && b.renderedCellW == m.imageCellWidth && b.renderedCellH == m.imageCellHeight &&
			b.text == text && b.followed == followed &&
			slices.Equal(b.cells, cells) && style.ImagesEqual(b.images, images)
		if !canReuseRows {
			rows, lineStarts, imageSpans, frozenPrefix, frozenRows, frozenLines :=
				m.wrapDisplayBlock(b, &source, width, epoch, followed, nativeSlots)
			b.rows = rows
			b.rowCount = len(rows)
			b.lineStarts = lineStarts
			b.images = append([]style.Image(nil), images...)
			b.baseImages = b.images
			b.imageSpans = imageSpans
			b.streamFrozenPrefix = frozenPrefix
			b.streamFrozenRows = frozenRows
			b.streamFrozenLines = frozenLines
		}
		b.text = text
		b.cells = cells
		b.renderedWidth = width
		b.renderedEpoch = epoch
		b.renderedDepth = depth
		b.renderedNative = m.nativeImages
		b.renderedCellW = m.imageCellWidth
		b.renderedCellH = m.imageCellHeight
		b.renderedLayoutGen = c.layoutGen
		b.dirty = false

		// If boundary blankness changed next to an activity block, mark that
		// neighbor dirty so its spacing adjusts on this or the next pass.
		if oldText != text {
			if i > 0 && c.blocks[i-1].isActivity() {
				oldFirst, _, _ := strings.Cut(oldText, "\n")
				newFirst, _, _ := strings.Cut(text, "\n")
				if style.HasVisibleNonSpace(oldFirst) != style.HasVisibleNonSpace(newFirst) {
					c.blocks[i-1].dirty = true
				}
			}
			if i+1 < len(c.blocks) && c.blocks[i+1].isActivity() {
				if activityNeedsLeadingSpace(oldText) != activityNeedsLeadingSpace(text) {
					c.blocks[i+1].dirty = true
				}
			}
		}
		return
	}

	// 3. Activity block.
	for _, rid := range b.reasoningIDs {
		if rec := m.reasoningRecords.get(rid); rec != nil {
			m.ensureReasoningRecordPreview(rec, width)
		}
	}

	if c.activityCache[depth] == nil {
		c.activityCache[depth] = make(map[string]cachedActivityBlock, 16)
	}
	if c.chunksCache == nil {
		c.chunksCache = make(map[string]cachedChunksEntry, 16)
	}
	depthCache := c.activityCache[depth]

	baseImages := b.baseImages
	source := transcriptDisplayBlock{
		key:               b.key,
		firstEntry:        b.firstEntry,
		lastEntry:         b.lastEntry,
		images:            append([]style.Image(nil), baseImages...),
		baseImages:        baseImages,
		reasoningIDs:      append([]int64(nil), b.reasoningIDs...),
		toolDisclosureIDs: append([]int64(nil), b.toolDisclosureIDs...),
		activityTurn:      b.activityTurn,
	}
	isCurrent := m.isCurrentActivityBlock(&source)
	fromCache := false
	if !isCurrent {
		if cached, ok := depthCache[source.key]; ok &&
			cached.activityTurn == source.activityTurn &&
			slices.Equal(cached.reasoningIDs, source.reasoningIDs) &&
			slices.Equal(cached.toolDisclosureIDs, source.toolDisclosureIDs) &&
			style.ImagesEqual(cached.baseImages, source.images) {
			firstEntry, lastEntry := source.firstEntry, source.lastEntry
			source = cached.toDisplayBlock()
			source.firstEntry, source.lastEntry = firstEntry, lastEntry
			fromCache = true
		}
	}
	if !fromCache {
		if isCurrent {
			delete(depthCache, source.key)
			delete(c.activityCache[depth.other()], source.key)
		}
		var precomputed []activityChunk
		var reusedChunksEntry *cachedChunksEntry
		if !isCurrent {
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
		var baseCopy []style.Image
		if len(baseImages) > 0 {
			baseCopy = append([]style.Image(nil), baseImages...)
		}
		m.layoutInlineActivityBlockWithChunks(&source, width, now, isCurrent, precomputed)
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
		if !isCurrent && !hasLive {
			marks := chunkMarks(source.chunks)
			source.marks = marks
			depthCache[source.key] = cachedActivityBlock{
				key:               source.key,
				text:              source.text,
				images:            source.images,
				baseImages:        baseCopy,
				reasoningIDs:      append([]int64(nil), source.reasoningIDs...),
				toolDisclosureIDs: append([]int64(nil), source.toolDisclosureIDs...),
				activityTurn:      source.activityTurn,
				marks:             marks,
				activityFields:    source.activityFields,
				activityLabels:    source.activityLabels,
				activityTargets:   source.activityTargets,
				activityLines:     source.activityLines,
				agentSections:     source.agentSections,
				hasFoldOverride:   hasFoldOverride,
			}
			if reusedChunksEntry != nil {
				c.chunksCache[source.key] = *reusedChunksEntry
			} else {
				rawChunks := source.chunks
				if len(rawChunks) > 0 && rawChunks[0].summary {
					rawChunks = rawChunks[1:]
				}
				c.chunksCache[source.key] = cachedChunksEntry{
					chunks:            encodeCachedChunks(rawChunks),
					reasoningIDs:      append([]int64(nil), source.reasoningIDs...),
					toolDisclosureIDs: append([]int64(nil), source.toolDisclosureIDs...),
				}
			}
		}
	}

	// Spacing around the activity block.
	if source.text != "" {
		before, after := "", ""
		if i > 0 {
			prevText := m.blockTextForSpacing(i-1, width, now)
			if activityNeedsLeadingSpace(prevText) {
				before = "\n"
				source.activityShift++
			}
		}
		if i+1 < len(c.blocks) {
			nextText := m.blockTextForSpacing(i+1, width, now)
			next, _, _ := strings.Cut(nextText, "\n")
			if style.HasVisibleNonSpace(next) && !strings.HasSuffix(source.text, "\n") {
				after = "\n"
			}
		}
		if before != "" || after != "" {
			wantBefore, wantAfter := before != "", after != ""
			if cached, ok := depthCache[source.key]; ok && cached.text == source.text {
				if cached.spacedText != "" && cached.spacedBefore == wantBefore && cached.spacedAfter == wantAfter {
					source.text = cached.spacedText
				} else {
					spaced := before + source.text + after
					cached.spacedBefore = wantBefore
					cached.spacedAfter = wantAfter
					cached.spacedText = spaced
					depthCache[source.key] = cached
					source.text = spaced
				}
			} else {
				source.text = before + source.text + after
			}
		}
	}

	var (
		rows       [][]ui.Cell
		lineStarts []int
		imageSpans []transcriptImageSpan
		imagesCopy []style.Image
		marks      []chunkMark
		fields     []turnfmt.DockPlacement
		labels     []turnfmt.DockPlacement
		aLinks     []agentLink
		tLinks     []toolOutputLink
	)
	reusedWrapped := false
	if cached, ok := depthCache[source.key]; ok &&
		cached.wrappedRows != nil &&
		cached.wrappedEpoch == epoch &&
		cached.wrappedText == source.text &&
		cached.wrappedFollowed == followed &&
		cached.wrappedShift == source.activityShift &&
		style.ImagesEqual(cached.images, source.images) {
		rows = cached.wrappedRows
		lineStarts = cached.wrappedLineStarts
		imageSpans = cached.wrappedImageSpans
		imagesCopy = cached.images
		marks = cached.marks
		fields = cached.wrappedFields
		labels = cached.wrappedLabels
		aLinks = cached.wrappedAgentLinks
		tLinks = cached.wrappedToolLinks
		reusedWrapped = true
	}
	if !reusedWrapped {
		cells := style.ParseCells(source.text, ui.StyleClear)
		rows, lineStarts = style.WrapCellRows(cells, width)
		rows, imageSpans = transcriptRowImages(
			rows, lineStarts, followed && (len(cells) == 0 || cells[len(cells)-1].Rune == '\n'), width, source.images, nativeSlots,
			m.imageCellWidth, m.imageCellHeight,
		)
		imagesCopy = append([]style.Image(nil), source.images...)
		marks = source.marks
		if marks == nil {
			marks = chunkMarks(source.chunks)
		}
		fields = activityDisplayRows(lineStarts, source.activityShift, source.activityFields)
		labels = activityDisplayRows(lineStarts, source.activityShift, source.activityLabels)
		aLinks = layoutAgentLinks(lineStarts, source.activityShift, source.agentSections)
		tLinks = layoutToolOutputLinks(lineStarts, source.activityShift, source.activityShift+source.activityLines, source.activityTargets, width)
		if cached, ok := depthCache[source.key]; ok {
			cached.wrappedText = source.text
			cached.wrappedEpoch = epoch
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

	b.text = source.text
	b.cells = nil
	b.rows = rows
	b.rowCount = len(rows)
	b.lineStarts = lineStarts
	b.images = imagesCopy
	b.imageSpans = imageSpans
	b.chunks = marks
	b.currentActivity = source.currentActivity
	b.activityShift = source.activityShift
	b.activityFields = fields
	b.activityLabels = labels
	b.agentLinks = aLinks
	b.toolOutputLinks = tLinks
	b.renderedWidth = width
	b.renderedEpoch = epoch
	b.renderedDepth = depth
	b.renderedNative = m.nativeImages
	b.renderedCellW = m.imageCellWidth
	b.renderedCellH = m.imageCellHeight
	b.renderedLayoutGen = c.layoutGen
	b.dirty = false

	if source.currentActivity {
		c.hasCurrentActivity = true
		c.currentActivityIdx = i
	} else if c.hasCurrentActivity && c.currentActivityIdx == i {
		c.hasCurrentActivity = false
		c.currentActivityIdx = -1
	}
}

// blockTextForSpacing returns the text of c.blocks[i] needed to decide whether
// an adjacent activity block requires a leading or trailing blank line.
func (m *replModel) blockTextForSpacing(i, width int, now time.Time) string {
	c := &m.visual
	b := &c.blocks[i]
	if b.isFresh(width, c.epoch, m.depth, m.nativeImages, m.imageCellWidth, m.imageCellHeight, c.layoutGen) {
		return b.text
	}
	if b.firstEntry == -1 {
		if masthead, ok := m.mastheadBlock(width); ok {
			return masthead.text
		}
		return ""
	}
	if !b.isActivity() {
		entryIdx := b.firstEntry
		if entryIdx == m.currentAssistant {
			if source, ok := m.streamingAssistantBlock(entryIdx); ok {
				return source.text
			}
			return ""
		}
		entry := &m.transcript[entryIdx]
		if entry.markdownSource != "" && entry.markdownWidth != width {
			if entry.codeCache == nil {
				entry.codeCache = &markdown.CodeCache{}
			}
			rendered, imgs, _, _ := markdown.RenderWithWidth(entry.markdownSource, m.imageBaseDir, false, entry.codeCache, width)
			entry.markdownWidth = width
			entry.text = rendered
			if len(imgs) == 0 {
				entry.images = nil
				m.setTranscriptImageTracked(entryIdx, false)
			} else {
				entry.images = append([]style.Image(nil), imgs...)
				m.setTranscriptImageTracked(entryIdx, true)
			}
		}
		text := entry.text
		if q, ok := m.affordances.queued[entryIdx]; ok && !q.fading.IsZero() {
			text = q.text
		}
		if entry.trailer != nil {
			text = m.promptWithTrailer(entry, text, width)
		}
		if m.userPromptBlankRow(entryIdx) {
			text += "\n"
		}
		return text
	}
	// Adjacent activity block (rare: queued prompt echoed above previous turn's
	// last activity). Check activityCache first, else lay it out directly.
	if cached, ok := c.activityCache[m.depth][b.key]; ok &&
		cached.activityTurn == b.activityTurn &&
		slices.Equal(cached.reasoningIDs, b.reasoningIDs) &&
		slices.Equal(cached.toolDisclosureIDs, b.toolDisclosureIDs) &&
		style.ImagesEqual(cached.baseImages, b.baseImages) {
		return cached.text
	}
	source := transcriptDisplayBlock{
		key:               b.key,
		firstEntry:        b.firstEntry,
		lastEntry:         b.lastEntry,
		images:            append([]style.Image(nil), b.baseImages...),
		baseImages:        b.baseImages,
		reasoningIDs:      append([]int64(nil), b.reasoningIDs...),
		toolDisclosureIDs: append([]int64(nil), b.toolDisclosureIDs...),
		activityTurn:      b.activityTurn,
	}
	m.layoutInlineActivityBlockWithChunks(&source, width, now, m.isCurrentActivityBlock(&source), nil)
	return source.text
}

func (b *transcriptVisualBlock) clearStreamWrapCache() {
	b.streamFrozenPrefix = ""
	b.streamFrozenRows = 0
	b.streamFrozenLines = 0
}

// wrapDisplayBlock parses and wraps source into display rows, reusing already
// wrapped rows from old for the streaming Markdown renderer's frozen prefix
// whenever geometry, style epoch, and prefix match.
func (m *replModel) wrapDisplayBlock(old *transcriptVisualBlock, source *transcriptDisplayBlock, width int, epoch uint64, followed, nativeSlots bool) (
	rows [][]ui.Cell,
	lineStarts []int,
	imageSpans []transcriptImageSpan,
	frozenPrefix string,
	frozenRows int,
	frozenLines int,
) {
	if source.cells == nil && len(source.images) == 0 &&
		source.streamFrozenPrefix != "" &&
		strings.HasSuffix(source.streamFrozenPrefix, "\n") &&
		strings.HasPrefix(source.text, source.streamFrozenPrefix) {
		reuseFrozen := old != nil && old.rows != nil && old.streamFrozenPrefix != "" &&
			old.renderedWidth == width && old.renderedEpoch == epoch &&
			old.renderedNative == m.nativeImages && old.renderedCellW == m.imageCellWidth && old.renderedCellH == m.imageCellHeight &&
			len(old.images) == 0 &&
			strings.HasPrefix(source.streamFrozenPrefix, old.streamFrozenPrefix) &&
			old.streamFrozenRows <= len(old.rows) &&
			old.streamFrozenLines > 0 && old.streamFrozenLines <= len(old.lineStarts)

		var fRows [][]ui.Cell
		var fStarts []int
		if reuseFrozen {
			fRows = old.rows[:old.streamFrozenRows]
			fStarts = old.lineStarts[:old.streamFrozenLines]
			if len(source.streamFrozenPrefix) > len(old.streamFrozenPrefix) {
				midCells := style.ParseCells(source.streamFrozenPrefix[len(old.streamFrozenPrefix):], ui.StyleClear)
				midRows, midStarts := style.WrapCellRows(midCells, width)
				baseRow := len(fRows)
				fRows = append(fRows, midRows...)
				for _, s := range midStarts[1:] {
					fStarts = append(fStarts, baseRow+s)
				}
			}
		} else {
			pCells := style.ParseCells(source.streamFrozenPrefix, ui.StyleClear)
			fRows, fStarts = style.WrapCellRows(pCells, width)
		}

		frozenPrefix = source.streamFrozenPrefix
		frozenRows = len(fRows)
		frozenLines = len(fStarts)

		tailCells := style.ParseCells(source.text[len(source.streamFrozenPrefix):], ui.StyleClear)
		tailRows, tailStarts := style.WrapCellRows(tailCells, width)
		rows = append(fRows, tailRows...)
		lineStarts = fStarts
		for _, s := range tailStarts[1:] {
			lineStarts = append(lineStarts, frozenRows+s)
		}
		trailingBlank := followed && (len(tailCells) == 0 || tailCells[len(tailCells)-1].Rune == '\n')
		rows, imageSpans = transcriptRowImages(rows, lineStarts, trailingBlank, width, nil, nativeSlots, m.imageCellWidth, m.imageCellHeight)
		return rows, lineStarts, imageSpans, frozenPrefix, frozenRows, frozenLines
	}

	parseCells := source.cells
	if parseCells == nil {
		parseCells = style.ParseCells(source.text, ui.StyleClear)
	}
	rows, lineStarts = style.WrapCellRows(parseCells, width)
	rows, imageSpans = transcriptRowImages(
		rows, lineStarts, followed && (len(parseCells) == 0 || parseCells[len(parseCells)-1].Rune == '\n'), width, source.images, nativeSlots,
		m.imageCellWidth, m.imageCellHeight,
	)
	return rows, lineStarts, imageSpans, "", 0, 0
}
