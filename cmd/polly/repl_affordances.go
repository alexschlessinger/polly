package main

import (
	"fmt"
	"image"
	"math"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/gdamore/tcell/v3"
	ui "github.com/metaspartan/gotui/v5"
)

// Screen-local feedback. None of this state belongs to stored messages or
// provider replay. Cue maps contain only recent events, not transcript history.
type queuedAffordance struct {
	started, fading time.Time
	prefix, text    string
}

type affordanceState struct {
	enabled bool
	sweepAt time.Time
	agents  map[int64]time.Time
	queued  map[int]queuedAffordance
	inputAt time.Time
	// A semantic identity, not the changing label, starts the handoff.
	activityFocus string
	activityTurn  uint64
	activityAt    time.Time
	// depthAt is when Ctrl-O last set a depth and depthWord that depth's
	// name; the status bar shows it brightly until depthNoticeDuration has
	// passed.
	depthAt   time.Time
	depthWord string
}

const queueFadeDuration = 400 * time.Millisecond
const activityHandoffDuration = 200 * time.Millisecond

// depthNoticeDuration is how long the status bar names a depth after a
// Ctrl-O press.
const depthNoticeDuration = 1500 * time.Millisecond

// noteDepth records a Ctrl-O press that set depth, in this conversation
// or in the focused inspector, for the status bar. Shown whether or not
// animated cues are on: it is text in the bar, not a highlight.
func (m *replModel) noteDepth(depth disclosureDepth) {
	m.affordances.depthAt, m.affordances.depthWord = time.Now(), depth.label()
}

// depthNotice is the status bar's word for the depth a recent Ctrl-O press
// set, or nothing once the press is old.
func (m *replModel) depthNotice(now time.Time) string {
	if !m.affordances.depthAt.IsZero() && now.Sub(m.affordances.depthAt) < depthNoticeDuration {
		return m.affordances.depthWord
	}
	return ""
}

func (m *replModel) affordancesVisible() bool {
	return m.affordances.enabled && !m.quiet && !m.hidden && m.modal == nil && (!m.focusKnown || m.focused)
}

func (m *replModel) noteAgentCompletion(id int64) {
	if !m.affordancesVisible() {
		return
	}
	if m.affordances.agents == nil {
		m.affordances.agents = make(map[int64]time.Time)
	}
	m.affordances.agents[id] = time.Now()
}

func (m *replModel) noteQueuedInput(index int, prefix string) {
	if !m.affordancesVisible() {
		return
	}
	if m.affordances.queued == nil {
		m.affordances.queued = make(map[int]queuedAffordance)
	}
	m.affordances.queued[index] = queuedAffordance{started: time.Now(), prefix: prefix}
}

func (m *replModel) fadeQueuedInput(index int, prefix string) {
	if !m.affordancesVisible() {
		delete(m.affordances.queued, index)
		return
	}
	if m.affordances.queued == nil {
		m.affordances.queued = make(map[int]queuedAffordance)
	}
	m.affordances.queued[index] = queuedAffordance{fading: time.Now(), prefix: prefix, text: m.transcript[index].text}
}

// A tab/focus change must not replay old highlights or resurrect queue labels.
func (m *replModel) resetAffordances() {
	m.streamTypewriter.SnapNext()
	for index, q := range m.affordances.queued {
		if !q.fading.IsZero() {
			m.endQueueFade(index)
		}
	}
	m.affordances = affordanceState{enabled: m.affordances.enabled, inputAt: time.Now()}
}

// transcriptBlockKey is the visual-block key of a plain transcript entry.
func transcriptBlockKey(index int) string {
	return fmt.Sprintf("transcript:%d", index)
}

func (m *replModel) endQueueFade(index int) {
	width := m.visual.width
	if width < 1 {
		width = 80
	}
	key := transcriptBlockKey(index)
	m.mutateAnchored(width, func(block *transcriptVisualBlock) bool { return block.key == key }, func(bool) {
		delete(m.affordances.queued, index)
		m.visual.invalidateEntriesFrom(index)
	})
}

func (m *replModel) expireAffordances(now time.Time) bool {
	reflow := false
	if !m.affordances.depthAt.IsZero() && now.Sub(m.affordances.depthAt) >= depthNoticeDuration {
		m.affordances.depthAt = time.Time{}
		reflow = true // the status bar settles the notice
	}
	for id, at := range m.affordances.agents {
		if now.Sub(at) >= 1300*time.Millisecond {
			delete(m.affordances.agents, id)
		}
	}
	for index, q := range m.affordances.queued {
		if !q.fading.IsZero() {
			if now.Sub(q.fading) >= queueFadeDuration {
				m.endQueueFade(index)
				reflow = true
			}
		} else if now.Sub(q.started) >= 1500*time.Millisecond {
			delete(m.affordances.queued, index)
		}
	}
	return reflow
}

func (m *replModel) idleAffordanceCursor(now time.Time) bool {
	return m.affordancesVisible() && !m.busy && m.approval == nil && !m.hist.Searching() &&
		!m.pasting && !m.clipboardCapture && m.ed.Text() == "" && now.Sub(m.affordances.inputAt) >= 700*time.Millisecond
}

type affordanceSpan struct {
	x, y, cols int
	at         time.Time
	duration   time.Duration
	color      ui.Color
	fade       bool
	cursor     bool
	sweep      bool
	handoff    bool
}

type affordanceCell struct {
	point image.Point
	base  ui.Cell
	span  affordanceSpan
}

// Draw decorates the real widget buffer after layout. Idle ticks reuse only
// these cells, leaving the transcript cache, image placements, and geometry alone.
type affordanceLayer struct {
	ui.Drawable
	spans      []affordanceSpan
	cells      []affordanceCell
	now        time.Time
	idleCursor bool
	painted    map[image.Point]ui.Cell
	// underlined reports cells the hover mark occupies, so a tick that
	// repaints one of them keeps the underline.
	underlined func(image.Point) bool
}

func (a *affordanceLayer) Draw(buf *ui.Buffer) {
	a.Drawable.Draw(buf)
	a.cells = a.cells[:0]
	if len(a.spans) == 0 {
		clear(a.painted)
		return
	}
	if a.painted == nil {
		a.painted = make(map[image.Point]ui.Cell)
	} else {
		clear(a.painted)
	}
	originals := make(map[image.Point]ui.Cell)
	for _, span := range a.spans {
		for x := span.x; x < span.x+span.cols; x++ {
			pt := image.Pt(x, span.y)
			if !pt.In(buf.Rectangle) {
				continue
			}
			base := buf.GetCell(pt)
			original, seen := originals[pt]
			if !seen {
				original = base
				originals[pt] = base
			}
			if span.cursor {
				if base.Rune != 0 && base.Rune != ' ' {
					continue
				}
				base.Rune = ' '
			}
			cell := affordanceCell{point: pt, base: base, span: span}
			next := cell.frame(a.now)
			cell.base = original
			a.painted[pt] = next
			buf.SetCell(next, pt)
			a.cells = append(a.cells, cell)
		}
	}
}

func smoothAffordance(v float64) float64 {
	v = math.Max(0, math.Min(1, v))
	return v * v * (3 - 2*v)
}

func affordanceStrength(now time.Time, span affordanceSpan) float64 {
	if span.at.IsZero() || span.duration <= 0 {
		return 0
	}
	phase := float64(now.Sub(span.at)) / float64(span.duration)
	if phase <= 0 || phase >= 1 {
		return 0
	}
	if phase < .2 {
		return smoothAffordance(phase / .2)
	}
	return 1 - smoothAffordance((phase-.2)/.8)
}

func (c affordanceCell) frame(now time.Time) ui.Cell {
	out := c.base
	if c.span.handoff {
		age := now.Sub(c.span.at)
		if age < 0 || age >= c.span.duration {
			return out
		}
		base, tint := out.Style.Fg, c.span.color
		if base.IsRGB() && tint.IsRGB() {
			strength := .6 * (1 - smoothAffordance(float64(age)/float64(c.span.duration)))
			r, g, b := base.RGB()
			tr, tg, tb := tint.RGB()
			out.Style.Fg = ui.NewColorRGB(r+int32(float64(tr-r)*strength), g+int32(float64(tg-g)*strength), b+int32(float64(tb-b)*strength))
		} else if age < c.span.duration/2 {
			// ANSI slots are user-defined; use a single native tint, not synthetic RGB.
			out.Style.Fg = tint
		}
		return out
	}
	if c.span.sweep {
		// The light sweep from experiments/textfx: a Gaussian glint at 12 columns/s.
		center := math.Mod(now.Sub(c.span.at).Seconds()*12, float64(c.span.cols)+20) - 10
		brightness := math.Exp(-math.Pow((float64(c.point.X-c.span.x)-center)/3, 2))
		out.Style.Fg = sweepColor(brightness)
		return out
	}
	if c.span.cursor {
		out.Style = ui.NewStyle(chromeColor("accent"), ui.ColorClear, ui.ModifierReverse)
		breath := (1 - math.Cos(now.Sub(c.span.at).Seconds()*math.Pi/3)) / 2
		if breath < .35 {
			out.Style.Modifier |= ui.ModifierDim
		}
		return out
	}
	if c.span.fade {
		if now.Sub(c.span.at) < c.span.duration {
			out.Style.Modifier |= ui.ModifierDim
		} else {
			out.Rune = ' '
		}
		return out
	}
	// Native ANSI slots follow the user's theme. Do not interpolate their
	// nominal RGB values: those are not the colors the terminal actually uses.
	if affordanceStrength(now, c.span) > .4 {
		out.Style.Fg = c.span.color
		out.Style.Modifier = (out.Style.Modifier &^ ui.ModifierDim) | ui.ModifierBold
	}
	return out
}

func (a *affordanceLayer) tick(screen tcell.Screen, now time.Time) {
	if a == nil || screen == nil {
		return
	}
	changed := false
	active := a.cells[:0]
	// Recompose overlaps from the original cells so a completion flash can
	// expire without restoring a frozen sweep frame.
	frames := make(map[image.Point]ui.Cell)
	for _, cell := range a.cells {
		composed := cell
		if base, ok := frames[cell.point]; ok {
			composed.base = base
		}
		frames[cell.point] = composed.frame(now)
		if cell.span.sweep || cell.span.cursor || now.Before(cell.span.at.Add(cell.span.duration)) {
			active = append(active, cell)
		}
	}
	for point, next := range frames {
		if next != a.painted[point] {
			screenCell(screen, point, next)
			if a.underlined != nil && a.underlined(point) {
				setScreenUnderline(screen, point, true)
			}
			changed = true
		}
	}
	a.painted = frames
	a.cells = active
	if changed {
		screen.Show()
	}
}

func (r *managedREPL) tickAffordances(now time.Time) {
	if r.affordanceW == nil {
		return
	}
	r.model.mu.Lock()
	repaint := r.model.expireAffordances(now)
	repaint = repaint || (r.model.idleAffordanceCursor(now) && !r.frameSearching() && !r.inspectorFocused()) != r.affordanceW.idleCursor
	r.model.mu.Unlock()
	if repaint {
		r.render()
		return
	}
	r.affordanceW.tick(ui.DefaultBackend.Screen, now)
}

// noteActivityHandoff records the call the running turn's live header
// names, by identity, and returns when it last changed: the moment one call
// handed the header to the next.
func (m *replModel) noteActivityHandoff(focus string, now time.Time) time.Time {
	a := &m.affordances
	if a.activityTurn != m.activityTurn || focus == "" || a.activityFocus == "" {
		a.activityAt = time.Time{}
	} else if focus != a.activityFocus {
		a.activityAt = now
	}
	a.activityTurn, a.activityFocus = m.activityTurn, focus
	return a.activityAt
}

func (m *replModel) affordanceSpans(now time.Time, v transcriptViewport, cursor image.Point, idle bool) []affordanceSpan {
	return m.affordanceSpansInto(nil, now, v, cursor, idle)
}

func (m *replModel) affordanceSpansInto(spans []affordanceSpan, now time.Time, v transcriptViewport, cursor image.Point, idle bool) []affordanceSpan {
	spans = spans[:0]
	if !m.affordancesVisible() {
		m.noteActivityHandoff("", now)
		return spans
	}
	if m.affordances.sweepAt.IsZero() {
		m.affordances.sweepAt = now
	}
	add := func(x, y, cols int, at time.Time, duration time.Duration, color ui.Color) {
		if !at.IsZero() && now.Before(at.Add(duration)) {
			spans = append(spans, affordanceSpan{x: x, y: y, cols: cols, at: at, duration: duration, color: color})
		}
	}
	var queuedKeys map[string]int
	if len(m.affordances.queued) > 0 {
		for index, q := range m.affordances.queued {
			if q.fading.IsZero() && (q.started.IsZero() || !now.Before(q.started.Add(1500*time.Millisecond))) {
				continue
			}
			if queuedKeys == nil {
				queuedKeys = make(map[string]int, len(m.affordances.queued))
			}
			queuedKeys[transcriptBlockKey(index)] = index
		}
	}
	hasAgentFlashes := len(m.affordances.agents) > 0
	// Work from semantic activity blocks, not arbitrary answer text: a child's
	// completion lights the count on the launch row that owns it.
	startIdx, endIdx := m.visual.visibleBlockRange(v)
	offset := 0
	if startIdx < len(m.visual.blocks) {
		offset = m.visual.blocks[startIdx].startRow
	}
	observedActivity := false
	for i := startIdx; i < endIdx; i++ {
		block := &m.visual.blocks[i]
		blockRows := len(block.rows)
		blockEnd := offset + blockRows
		if blockEnd <= v.start || offset >= v.end {
			offset = blockEnd
			continue
		}
		if blockRows > 0 {
			for _, label := range block.activityLabels {
				if label.Chunk < 1 || label.Chunk > len(block.chunks) {
					continue
				}
				chunk := &block.chunks[label.Chunk-1]
				visible := v.contains(offset + label.Y)
				// The running turn's newest chunk hands its header on from
				// call to call; any other chunk still at work sweeps.
				if block.currentActivity && label.Chunk == len(block.chunks) {
					observedActivity = true
					focus := chunk.latest
					if focus == "" {
						focus = chunk.key
					}
					at := m.noteActivityHandoff(focus, now)
					if visible && !chunk.failed && !at.IsZero() && now.Before(at.Add(activityHandoffDuration)) && os.Getenv("NO_COLOR") == "" {
						spans = append(spans, affordanceSpan{x: label.X, y: v.screenY(offset + label.Y), cols: label.Cols, at: at, duration: activityHandoffDuration, color: chromeColor("accent"), handoff: true})
					}
				} else if chunk.live && visible {
					spans = append(spans, affordanceSpan{x: label.X, y: v.screenY(offset + label.Y), cols: label.Cols, at: m.affordances.sweepAt, sweep: true})
				}
			}
			if hasAgentFlashes && len(block.toolDisclosureIDs) > 0 {
				var at time.Time
				for _, id := range block.toolDisclosureIDs {
					if m.affordances.agents[id].After(at) {
						at = m.affordances.agents[id]
					}
				}
				if !at.IsZero() && now.Before(at.Add(1300*time.Millisecond)) {
					for _, field := range block.activityLabels {
						if field.Kind == turnfmt.ActivityAgents && v.contains(offset+field.Y) && field.Y < blockRows {
							x, cols := agentCountCells(block.rows[field.Y], field)
							add(x, v.screenY(offset+field.Y), cols, at, 1300*time.Millisecond, chromeColor("ok"))
						}
					}
				}
			}
		}
		if queuedKeys != nil {
			if index, ok := queuedKeys[block.key]; ok {
				q := m.affordances.queued[index]
				rows := style.VisualRows(q.prefix+style.Styled("(queued)", "muted", ""), ui.NewStyle(ui.ColorClear), v.width)
				remaining := len("(queued)")
				var stackX [256]int
				for y := len(rows) - 1; y >= 0 && remaining > 0; y-- {
					row := rows[y]
					var xs []int
					if len(row) <= len(stackX) {
						xs = stackX[:len(row)]
					} else {
						xs = make([]int, len(row))
					}
					col := 0
					for j, c := range row {
						xs[j] = col
						col += style.CellWidth(c)
					}
					// The marker's cells are counted from the row end; the user
					// gutter repeats on wrapped rows and is never part of it.
					for j := len(row) - 1; j >= inputPromptWidth && remaining > 0; j-- {
						if row[j].Rune == ' ' {
							continue
						}
						remaining--
						if !v.contains(offset + y) {
							continue
						}
						if q.fading.IsZero() {
							add(xs[j], v.screenY(offset+y), 1, q.started, 1500*time.Millisecond, chromeColor("active"))
						} else {
							spans = append(spans, affordanceSpan{x: xs[j], y: v.screenY(offset + y), cols: 1, at: q.fading, duration: queueFadeDuration, fade: true})
						}
					}
				}
			}
		}
		offset = blockEnd
	}
	if !observedActivity {
		if block := m.visual.currentActivityBlock(); block != nil && len(block.rows) > 0 {
			for _, label := range block.activityLabels {
				if label.Chunk == len(block.chunks) && label.Chunk >= 1 {
					chunk := &block.chunks[label.Chunk-1]
					observedActivity = true
					focus := chunk.latest
					if focus == "" {
						focus = chunk.key
					}
					m.noteActivityHandoff(focus, now)
				}
			}
		}
	}
	if !observedActivity {
		m.noteActivityHandoff("", now)
	}
	if idle {
		spans = append(spans, affordanceSpan{x: cursor.X, y: cursor.Y, cols: 1, at: m.affordances.inputAt, cursor: true})
	}
	return spans
}

// Select just the completed number, or the total when no agents remain running.
func agentCountCells(row []ui.Cell, field turnfmt.DockPlacement) (int, int) {
	var text strings.Builder
	x := 0
	for _, cell := range row {
		if x >= field.X && x < field.X+field.Cols {
			text.WriteRune(cell.Rune)
		}
		x += style.CellWidth(cell)
		if x >= field.X+field.Cols {
			break
		}
	}
	str := text.String()
	s := []rune(str)
	start := 0
	if i := strings.Index(str, " completed"); i >= 0 {
		start = utf8.RuneCountInString(str[:i])
		for start > 0 && s[start-1] >= '0' && s[start-1] <= '9' {
			start--
		}
	} else {
		// Every hitbox carries its triangle before the label.
		for start < len(s) && (s[start] < '0' || s[start] > '9') {
			start++
		}
	}
	end := start
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	return field.X + start, end - start
}

// sweepColor is the light sweep's color at brightness 0..1: a blend from the
// accent role to the foreground role, so the glint peaks at the text color and
// stays visible on a themed background. A role that is not a fixed RGB color —
// a palette slot or inherit, as in the built-in theme — has no RGB to blend,
// and keeps the sweep's original blue-to-white endpoint.
func sweepColor(brightness float64) ui.Color {
	base, peak := [3]int32{92, 117, 171}, [3]int32{237, 248, 255}
	if accent := chromeColor("accent"); accent.IsRGB() {
		base[0], base[1], base[2] = accent.RGB()
	}
	if fg, _ := style.Surface(); fg.IsRGB() {
		peak[0], peak[1], peak[2] = fg.RGB()
	}
	var c [3]int32
	for i := range c {
		c[i] = base[i] + int32(float64(peak[i]-base[i])*brightness)
	}
	return ui.NewColorRGB(c[0], c[1], c[2])
}
