package main

import (
	"maps"
	"reflect"
	"slices"

	"github.com/alexschlessinger/pollytool/sessions"
)

const (
	childViewCacheBytes       = 64 << 20
	childViewCacheEntries     = 16
	childViewProbationBytes   = 8 << 20
	childViewProbationEntries = 4
)

// A cached child is a disposable display projection, not an open tab. Its
// model is built by childDisplayCopy and owns no runtime, lease, callbacks,
// drafts, or pending input; a prompt restored from saved history is display
// and stays. Taking an entry transfers it to the open view; open views are
// never cache eviction candidates.
type cachedChildView struct {
	key      string
	view     *viewInstance
	info     *sessions.SessionView
	model    *replModel
	used     uint64 // last user visit; zero is an unviewed completion
	admitted uint64
	bytes    int64
}

type childViewCache struct {
	entries    map[string]*cachedChildView
	clock      uint64
	bytes      int64
	maxBytes   int64
	maxEntries int
}

func (v *cachedChildView) cacheKey() string {
	if v.key != "" {
		return v.key
	}
	return v.info.ID
}

func (c *childViewCache) visit() uint64 { c.clock++; return c.clock }

func (c *childViewCache) take(id string) *cachedChildView {
	v := c.entries[id]
	if v != nil {
		delete(c.entries, id)
		c.bytes -= v.bytes
	}
	return v
}

func (c *childViewCache) put(v *cachedChildView) {
	if v == nil || v.info == nil || v.info.ID == "" {
		return
	}
	if c.maxBytes == 0 {
		c.maxBytes = childViewCacheBytes
	}
	if c.maxEntries == 0 {
		c.maxEntries = childViewCacheEntries
	}
	// A late background completion must not replace a more recently visited
	// projection or change its recency.
	if old := c.entries[v.cacheKey()]; old != nil && old.used > v.used {
		return
	}
	if v.bytes > c.maxBytes || v.used == 0 && v.bytes > childViewProbationBytes {
		return
	}
	c.take(v.cacheKey())
	if c.entries == nil {
		c.entries = make(map[string]*cachedChildView)
	}
	c.entries[v.cacheKey()] = v
	c.clock++
	v.admitted = c.clock
	c.bytes += v.bytes
	for {
		var victim *cachedChildView
		var probationBytes int64
		probationCount := 0
		for _, entry := range c.entries {
			if entry.used == 0 {
				probationBytes += entry.bytes
				probationCount++
			}
			if victim == nil || entry.used < victim.used || entry.used == victim.used && entry.admitted < victim.admitted {
				victim = entry
			}
		}
		if victim == nil || c.bytes <= c.maxBytes && len(c.entries) <= c.maxEntries && probationBytes <= childViewProbationBytes && probationCount <= childViewProbationEntries {
			return
		}
		c.take(victim.cacheKey())
	}
}

// childDisplayCopy explicitly selects display state. In particular, copying
// replModel wholesale would retain approvals, queued input and live children.
// Caller holds src.mu. Rendered cell backing arrays are immutable; clone their
// mutable outer indexes so subsequent paints cannot patch the old model.
func childDisplayCopy(src *replModel) *replModel {
	m := newReplModel()
	m.displayCatalog = src.displayCatalog.clone()
	m.hidden, m.quiet = true, src.quiet
	m.imageBaseDir = src.imageBaseDir
	m.toolBaseDir = src.toolBaseDir
	m.workspaceChanges = src.workspaceChanges
	m.nativeImages, m.imageCellWidth, m.imageCellHeight = src.nativeImages, src.imageCellWidth, src.imageCellHeight
	if len(src.imageToolDisclosureIDs) > 0 {
		m.imageToolDisclosureIDs = make(map[int64]struct{}, len(src.imageToolDisclosureIDs))
		for id := range src.imageToolDisclosureIDs {
			m.imageToolDisclosureIDs[id] = struct{}{}
		}
	}
	m.transcript = slices.Clone(src.transcript)
	m.activityTurn = src.activityTurn
	m.turnSteps = src.turnSteps
	m.userPromptSeen = src.userPromptSeen
	m.assignment, m.showCommentary = src.assignment, src.showCommentary
	for i := range m.transcript {
		m.transcript[i].images = slices.Clone(m.transcript[i].images)
		if len(m.transcript[i].images) > 0 {
			m.setTranscriptImageTracked(i, true)
		}
		m.transcript[i].contextFiles = slices.Clone(m.transcript[i].contextFiles)
		m.transcript[i].codeCache = nil
		m.transcript[i].trailerCache = nil
		if tr := m.transcript[i].trailer; tr != nil {
			cp := cloneViewDock(*tr)
			m.transcript[i].trailer = &cp
		}
	}
	m.markdownPending = src.markdownPending
	m.markdownPendingFrom = src.markdownPendingFrom
	m.visual = src.visual
	m.visual.rows = slices.Clone(src.visual.rows)
	m.visual.viewportRows = nil
	m.visual.blocks = slices.Clone(src.visual.blocks)
	m.visual.dirtyReasoning = nil
	m.visual.dirtyTools = nil
	m.visual.activityCache = [2]map[string]cachedActivityBlock{}
	m.visual.chunksCache = nil
	m.visual.dirtyAll = true
	m.visual.dirtyLayout = false
	m.visual.hasDirtyEntries = false
	m.visual.dirtyFromEntry = 0
	m.visual.streamOnly = false
	m.visual.streamDirty = false
	m.visual.streamBlockValid = false
	m.visual.structureValid = false
	m.visual.materializedCount = 0
	m.visual.matLo, m.visual.matHi = 0, 0
	m.visual.rowsValid = m.visual.valid && len(m.visual.rows) > 0
	if src.masthead.enabled {
		// The snapshot has no masthead; its cached rows were laid out with one.
		m.visual.invalidate()
	}
	m.followBottom, m.scrollAnchor = src.followBottom, src.scrollAnchor
	m.status = src.status
	m.status.spend = nil
	if b := src.status.contextBudget; b != nil {
		cp := *b
		m.status.contextBudget = &cp
	}
	m.status.recentModels = slices.Clone(src.status.recentModels)
	// Durable image token descriptions belong to history, not to a draft.
	// Keep their numbering without retaining unsubmitted local attachments.
	m.attachmentSeq = src.attachmentSeq
	m.ambiguousAttachments = maps.Clone(src.ambiguousAttachments)
	m.artifactOrigins = maps.Clone(src.artifactOrigins)
	for id, attachment := range src.attachments {
		if attachment.Artifact == nil {
			continue
		}
		if m.attachments == nil {
			m.attachments = make(map[int]composerAttachment)
		}
		ref := *attachment.Artifact
		attachment.Artifact = &ref
		m.attachments[id] = attachment
	}
	// The unanswered prompt hydrateHistory restored derives from history,
	// so the projection shows it again; typed edits are not copied.
	if src.restoredDraft != nil {
		restored := cloneManagedTurn(*src.restoredDraft)
		m.restoredDraft, m.restoredPersistence = &restored, src.restoredPersistence
		m.ed.SetText(restored.displayText)
	}
	m.lastIn, m.lastOut, m.lastElapsed, m.lastOutcome = src.lastIn, src.lastOut, src.lastElapsed, src.lastOutcome
	m.lastEstimated, m.lastCost = src.lastEstimated, src.lastCost
	m.turnToolDisclosureIDs = slices.Clone(src.turnToolDisclosureIDs)
	m.toolDisclosures = src.toolDisclosures.clone(cloneToolDisclosure)
	m.depth = src.depth
	m.chunkFolds = maps.Clone(src.chunkFolds)
	m.reasoningRecords = src.reasoningRecords.clone(cloneReasoningRecord)
	m.reasoningOrder = slices.Clone(src.reasoningOrder)
	m.reasoningWidth = src.reasoningWidth
	m.reasoningSweepAll = src.reasoningSweepAll || len(src.dirtyReasoningIDs) > 0
	m.turnReasoningIDs = slices.Clone(src.turnReasoningIDs)
	m.turnDock = cloneViewDock(src.turnDock)
	m.turnTrailers = src.turnTrailers.clone(cloneTurnTrailer)
	return m
}

func cloneReasoningRecord(record *reasoningRecord) *reasoningRecord {
	copy := *record
	copy.tail = slices.Clone(record.tail)
	copy.segments = slices.Clone(record.segments)
	copy.previewLines = slices.Clone(record.previewLines)
	copy.previewCode = nil // parser/highlight caches belong to the painting view
	return &copy
}

func cloneToolDisclosure(record *toolDisclosureRecord) *toolDisclosureRecord {
	copy := *record
	copy.displayRows = slices.Clone(record.displayRows)
	copy.rows = slices.Clone(record.rows)
	for i := range copy.rows {
		row := &copy.rows[i]
		row.inspectionImages = slices.Clone(row.inspectionImages)
		if row.agent != nil {
			a := *row.agent
			a.origin = nil
			row.agent = &a
		}
	}
	return &copy
}

func cloneTurnTrailer(record *turnTrailerRecord) *turnTrailerRecord {
	copy := *record
	copy.dock = cloneViewDock(record.dock)
	return &copy
}

func cloneViewDock(d turnDockState) turnDockState {
	d.reasoningIDs = slices.Clone(d.reasoningIDs)
	d.toolIDs = slices.Clone(d.toolIDs)
	return d
}

// Estimate retained allocations conservatively, including slice capacity and
// rendered cells rather than just Markdown bytes. Shared allocations may be
// counted twice; the cache prefers early eviction to an understated budget.
// Only the isolated display model is measured, before attaching its store.
func childViewSize(m *replModel) int64 { return retainedViewBytes(reflect.ValueOf(m)) }

func retainedViewBytes(v reflect.Value) int64 {
	return retainedViewBytesPath(v, make(map[viewAllocation]bool))
}

type viewAllocation struct {
	typ     reflect.Type
	pointer uintptr
}

var renderedQuestionCachePtrType = reflect.TypeFor[*renderedQuestionCache]()

func retainedViewBytesPath(v reflect.Value, path map[viewAllocation]bool) int64 {
	if !v.IsValid() {
		return 0
	}
	if v.Type() == renderedQuestionCachePtrType {
		// Volatile mutex-guarded cache on shared inlineToolOutput snapshots;
		// skip reflecting its fields so concurrent renders never race sizing.
		return 0
	}
	// Metadata and standard-library structs can contain cycles (for example
	// local time zones). Count shared values conservatively, but never follow
	// a pointer already on this traversal path.
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice:
		if v.IsNil() {
			return 0
		}
		key := viewAllocation{v.Type(), uintptr(v.UnsafePointer())}
		if path[key] {
			return 0
		}
		path[key] = true
		defer delete(path, key)
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return 0
		}
		return int64(v.Type().Elem().Size()) + retainedViewBytesPath(v.Elem(), path)
	case reflect.Interface:
		if v.IsNil() {
			return 0
		}
		return retainedViewBytesPath(v.Elem(), path)
	case reflect.String:
		return int64(v.Len())
	case reflect.Slice:
		n := int64(v.Cap()) * int64(v.Type().Elem().Size())
		for i := 0; i < v.Len(); i++ {
			n += retainedViewBytesPath(v.Index(i), path)
		}
		return n
	case reflect.Map:
		n := int64(v.Len()) * (int64(v.Type().Key().Size()+v.Type().Elem().Size()) + 32)
		it := v.MapRange()
		for it.Next() {
			n += retainedViewBytesPath(it.Key(), path) + retainedViewBytesPath(it.Value(), path)
		}
		return n
	case reflect.Struct:
		var n int64
		for i := 0; i < v.NumField(); i++ {
			n += retainedViewBytesPath(v.Field(i), path)
		}
		return n
	}
	return 0
}

// The runtime keeps its source text and input state. An inactive root's
// expensive wrapped cells belong to the same bounded cache as inspector views.
// Called under the departing model's lock; measurement happens on a worker.
func (r *managedREPL) retireMainProjection(tab *replTab) {
	if tab == nil || !tab.workspaceRoot || !tab.model.visual.valid || tab.viewID() == "" {
		return
	}
	m := tab.model
	display := newReplModel()
	display.visual = m.visual
	m.visual = transcriptVisualCache{revision: m.visual.revision}
	for n := range m.transcript {
		m.transcript[n].codeCache = nil
	}
	entry := &cachedChildView{key: "main:" + tab.viewID(), info: &sessions.SessionView{ID: tab.viewID()}, model: display, used: tab.viewUsed}
	r.background(func() {
		entry.bytes = childViewSize(display)
		r.postUI(r.work.ctx, func() {
			if r.visibleTab() != tab && r.tabIndexOfModel(tab.model) >= 0 {
				r.childViews.put(entry)
			}
		})
	})
}

// Called under the arriving model's lock. Geometry validation remains in the
// conversation renderer; changed content cannot reuse an old projection.
func (r *managedREPL) restoreMainProjection(tab *replTab) {
	if !tab.workspaceRoot {
		return
	}
	if cached := r.childViews.take("main:" + tab.viewID()); cached != nil && cached.model.visual.revision == tab.model.visual.revision {
		tab.model.visual = cached.model.visual
	}
}
