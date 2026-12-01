package main

import (
	"context"
	"fmt"
	"maps"
	"time"
	"unicode"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/editor"
	"github.com/alexschlessinger/pollytool/sessions"
	ui "github.com/metaspartan/gotui/v5"
)

type viewKind uint8

const (
	conversationViewKind viewKind = iota
	swarmViewKind
	agentsViewKind
)

// View renders content. It deliberately has no execution, lease, or input API.
// The main transcript and the inspector use the same conversationView.
type View interface {
	Project(context.Context, viewSource, viewState) (*replModel, error)
	Rows(*replModel, int) [][]ui.Cell
}

type viewRenderer struct{}

func (viewRenderer) Rows(m *replModel, width int) [][]ui.Cell { return m.transcriptRows(width) }

type conversationView struct{ viewRenderer }

// Rows paints a conversation on the event loop. Background projections may warm
// transcriptRows, but must leave theme-dependent reasoning previews for paint.
func (v conversationView) Rows(m *replModel, width int) [][]ui.Cell {
	m.refreshReasoningRecords(width)
	return m.transcriptRows(width)
}

func viewFor(kind viewKind) View { return conversationView{} }

type viewTarget struct {
	session sessions.ViewTarget
	kind    viewKind
	item    string
}

func (t viewTarget) key() string {
	id := t.session.ID
	if id == "" {
		id = "name:" + t.session.Name + "/" + t.session.Parent + "/" + t.session.SpawnCallID
	}
	item := t.item
	return fmt.Sprintf("%s/%d/%s", id, t.kind, item)
}

type viewState struct {
	agents *agentsInspectorState
	// depth is the view's bulk state, what Ctrl-O last set; chunks holds the
	// chunks folded or opened by hand since, which win over it, and
	// sections the outputs and thoughts opened by a click. Never persisted.
	depth    disclosureDepth
	chunks   map[string]bool
	top      int
	follow   bool
	search   string
	lastRows int // -1 until a newly selected inspector item has rendered
	// lastWidth and lastTotal are the width and row count of the last paint,
	// so a re-wrap can carry the seen/unseen state across instead of reading
	// the changed row count as new output.
	lastWidth, lastTotal int
	anchor               viewAnchor
	sections             map[string]viewSection
	// A proposal can prepend a sibling or separate a previously adjacent
	// batch with prose. Keep the runtime calls' host identities as fallback
	// evidence for a fold whose heading key changes when the proposal lands.
	runtimeFolds map[string]bool
	revision     uint64
}

// resetScroll starts a newly shown view at its bottom, following new output.
func (s *viewState) resetScroll() {
	s.top, s.follow, s.lastRows = 0, true, -1
	s.anchor = viewAnchor{}
}

type viewGeometry struct {
	width, cellWidth, cellHeight int
	nativeImages                 bool
}

type viewSource struct {
	model    *replModel // isolated display snapshot; never the execution model
	info     *sessions.SessionView
	revision string
}

func (conversationView) Project(_ context.Context, source viewSource, state viewState) (*replModel, error) {
	if source.model == nil {
		return nil, fmt.Errorf("conversation unavailable")
	}
	m := source.model
	applyViewSections(m, state)
	m.renderPendingMarkdown()
	return m, nil
}

// sessionWorkspace owns navigation, not child execution; its navigation
// metadata is never evicted.
type sessionWorkspace struct {
	inspector inspectorState
	states    map[string]*viewState
	// resolved maps a name-keyed session target to the identity the store
	// answered with, so a later open through the same link starts from the
	// identity and finds its cached view instead of reading cold.
	resolved map[string]sessions.ViewTarget
}

type inspectorState struct {
	open, maximized bool
	// focused routes the navigation keys to the inspector instead of the
	// composer. Tab sets it; Esc, typing, closing, or
	// leaving the workspace clears it.
	keyboardAction        string
	keyboardTarget        string
	keyboardPaintedTarget string
	focused               bool
	target                viewTarget
	history               []viewTarget
	position              int
	current               *viewInstance
	generation            uint64
	// refreshAt is when the view was last read from storage.
	refreshAt   time.Time
	searching   bool
	searchInput editor.Line
}

type viewInstance struct {
	agentsActions []string
	bytes         int64
	target        viewTarget
	view          View
	model         *replModel
	// saved is an immutable checkpoint display. Live revisions clone it and
	// hydrate only the bounded continuation, never all saved history per token.
	saved         *replModel
	savedRevision string
	savedBytes    int64
	live          inspectorLiveStatus
	info          *sessions.SessionView
	revision      string
	geometry      viewGeometry
	loading       bool
	stateRevision uint64
	failures      int
	unavailable   bool
	retryAt       time.Time
}

func (w *sessionWorkspace) viewState(target viewTarget) *viewState {
	if w.states == nil {
		w.states = make(map[string]*viewState)
	}
	s := w.states[target.key()]
	if s == nil {
		// An inspected view opens collapsed like the main conversation; click
		// or Ctrl-O expands its calls.
		s = &viewState{follow: true, depth: depthCollapsed}
		w.states[target.key()] = s
	}
	return s
}

// workspace is the navigation the inspected view belongs to: the visible
// tab's, or a wall pane's own while that pane is being painted or is handling
// its input (see within).
func (r *managedREPL) workspace() *sessionWorkspace {
	if r.scoped != nil {
		return r.scoped.view
	}
	t := r.visibleTab()
	if t.workspace == nil {
		t.workspace = &sessionWorkspace{}
	}
	return t.workspace
}

// Anchor within a logical block using non-whitespace text, so line wrapping
// and indentation can change without moving the reader to unrelated content.
type viewAnchor struct {
	block string
	units int
}

// viewSection is one activity record's or row's choices as a view keeps
// them: a row's output, and for a thought which of its parts show their
// text. Chunk folds are kept beside them, by chunk key.
type viewSection struct {
	outputExpanded bool
	open           []bool
}

func rowTextUnits(row []ui.Cell) int {
	n := 0
	for _, c := range row {
		if c.Rune != 0 && !unicode.IsSpace(c.Rune) {
			n++
		}
	}
	return n
}

func rememberViewPosition(m *replModel, s *viewState) {
	if s.follow {
		return
	}
	row := s.top
	for _, b := range m.visual.blocks {
		if row < len(b.rows) {
			s.anchor = viewAnchor{block: b.key}
			for _, r := range b.rows[:max(0, row)] {
				s.anchor.units += rowTextUnits(r)
			}
			return
		}
		row -= len(b.rows)
	}
}

func restoreViewPosition(m *replModel, s *viewState) {
	if s.follow || s.anchor.block == "" {
		return
	}
	start := 0
	for _, b := range m.visual.blocks {
		if b.key == s.anchor.block {
			units := 0
			for row, r := range b.rows {
				n := rowTextUnits(r)
				if units+n > s.anchor.units || row == len(b.rows)-1 {
					s.top = start + row
					return
				}
				units += n
			}
		}
		start += len(b.rows)
	}
}

func toolSectionKey(r *toolDisclosureRecord) string {
	if len(r.rows) == 0 {
		return ""
	}
	if row := r.rows[0]; row.isProjectedAgent() {
		if row.agent.workflowID != "" {
			return "swarm:workflow:" + row.agent.workflowID
		}
		return "swarm:member:" + row.agent.viewID
	}
	return r.rows[0].sectionKey
}

func rememberViewSections(m *replModel, s *viewState) {
	if s.sections == nil {
		s.sections = make(map[string]viewSection)
	}
	for _, r := range m.toolDisclosures.all() {
		for _, row := range r.rows {
			if row.sectionKey == "" {
				continue
			}
			v := s.sections[row.sectionKey]
			v.outputExpanded = row.outputExpanded
			s.sections[row.sectionKey] = v
		}
	}
	for _, r := range m.reasoningRecords.all() {
		if r.sectionKey == "" {
			continue
		}
		open := make([]bool, len(r.segments))
		for i, segment := range r.segments {
			open[i] = segment.open
		}
		s.sections[r.sectionKey] = viewSection{open: open}
	}
	s.chunks = maps.Clone(m.chunkFolds)
	s.runtimeFolds = m.rememberRuntimeFolds(s.runtimeFolds)
	s.revision++
}

// visitRuntimeFoldChunks visits only lines carrying evidence for a runtime
// fold handoff. A line may hold several disclosures; build its chunks once.
func (m *replModel) visitRuntimeFoldChunks(match func(*toolDisclosureRow) bool, visit func(*activityChunk)) {
	seen := map[int64]bool{}
	for _, record := range m.toolDisclosures.all() {
		if seen[record.id] {
			continue
		}
		for i := range record.rows {
			if !match(&record.rows[i]) {
				continue
			}
			chunks, _, tools := m.lineChunks(record.transcriptIndex)
			for _, id := range tools {
				seen[id] = true
			}
			for i := range chunks {
				visit(&chunks[i])
			}
			break
		}
	}
}

func (m *replModel) rememberRuntimeFolds(previous map[string]bool) map[string]bool {
	if len(m.chunkFolds) == 0 || len(previous) == 0 && len(m.activeTools) == 0 {
		return nil
	}
	// Keep absent calls until the next projection can reconcile them. Use
	// copy-on-write so an in-flight inspector projection owns its snapshot.
	hints := maps.Clone(previous)
	match := func(row *toolDisclosureRow) bool {
		_, tracked := previous[row.displayID]
		return row.displayID != "" && (row.runtimeOnly || tracked)
	}
	m.visitRuntimeFoldChunks(match, func(c *activityChunk) {
		open, manual := m.chunkFolds[c.key]
		for _, p := range c.parts {
			if p.tools == nil || !match(&p.tools.rows[p.row]) {
				continue
			}
			id := p.tools.rows[p.row].displayID
			if manual {
				if hints == nil {
					hints = make(map[string]bool)
				}
				hints[id] = open
			} else {
				delete(hints, id)
			}
		}
	})
	return hints
}

func (m *replModel) projectedChunkFolds(s viewState) map[string]bool {
	folds := maps.Clone(s.chunks)
	if len(folds) == 0 || len(s.runtimeFolds) == 0 {
		return folds
	}
	match := func(row *toolDisclosureRow) bool {
		_, ok := s.runtimeFolds[row.displayID]
		return ok
	}
	m.visitRuntimeFoldChunks(match, func(c *activityChunk) {
		if _, manual := folds[c.key]; manual {
			return // an explicit choice for the resulting chunk wins
		}
		for _, p := range c.parts {
			if p.tools != nil {
				if open, ok := s.runtimeFolds[p.tools.rows[p.row].displayID]; ok {
					folds[c.key] = open
					break
				}
			}
		}
	})
	return folds
}

// applyViewSections gives a projection the view's bulk state and the
// choices made in it: a chunk the view folded or opened by hand takes that
// fold and any other follows the bulk state; an output or a thought the view
// opened is open, and every other one stays closed.
func applyViewSections(m *replModel, s viewState) {
	// The bulk state, the folds and the part choices live outside the
	// records' text, so a record whose text does not change still needs the
	// layout redone when they do.
	folds := m.projectedChunkFolds(s)
	changed := m.depth != s.depth || !maps.Equal(m.chunkFolds, folds)
	m.depth, m.chunkFolds = s.depth, folds
	for _, r := range m.toolDisclosures.all() {
		for i := range r.rows {
			row := &r.rows[i]
			want := false
			if v, ok := s.sections[row.sectionKey]; ok {
				want = v.outputExpanded
			}
			if row.outputExpanded != want {
				row.outputExpanded, changed = want, true
			}
		}
		m.refreshToolDisclosureWithAnchor(r, false)
	}
	for _, r := range m.reasoningRecords.all() {
		v := s.sections[r.sectionKey]
		r.ensureSegments()
		for i := range r.segments {
			want := i < len(v.open) && v.open[i]
			if r.segments[i].open != want {
				// The bounded tail lives in the transcript entry; the dirty
				// sweep renders it at the pane's width before the view
				// paints, so the row never opens with nothing under it.
				r.segments[i].open, r.dirty, changed = want, true, true
			}
		}
	}
	if changed {
		m.visual.invalidate()
	}
}
