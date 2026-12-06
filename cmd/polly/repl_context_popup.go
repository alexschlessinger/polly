package main

import (
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"image"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/termimg"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/sessions"
	rw "github.com/mattn/go-runewidth"
	ui "github.com/metaspartan/gotui/v5"
)

const contextRefreshInterval = time.Second
const contextAnimationDuration = 450 * time.Millisecond
const contextChartRows = 3

type contextSnapshotResult struct {
	snapshot contextSnapshot
	err      error
}

// contextPopover belongs to one open inspector. Only the event loop changes it;
// background reads return immutable snapshots, never mutate the conversation,
// and are canceled when the popover closes.
type contextPopover struct {
	snapshot contextSnapshot
	err      error
	cancel   context.CancelFunc
	ctx      context.Context
	pending  chan contextSnapshotResult
	nextRead time.Time

	budget       *turnfmt.BudgetDetails
	compactModel string
	lastTurn     string
	used         int
	estimated    bool
	from         float64
	animatedAt   time.Time
	chartAt      time.Time
	now          time.Time
	native       bool
	chartRow     int
	chartCols    int
	chartKey     string
	chart        image.Image

	usageOpen                   bool
	overviewRows, overviewWidth int
	contextTop, contextSelected int
	contextIdentity             string
}

// openContextPopover shows the context popover in a window (see
// repl_pane_float.go), which opening it again closes. Caller holds the
// visible model's lock.
func (r *managedREPL) openContextPopover() {
	if r.closeFloat(floatContext) {
		return
	}
	m := r.newContextModal()
	// Above the status row it is opened from, at the tab's right.
	r.floatModal(floatContext, m, panelSpecs[floatContext].label, contextWant)
}

func (r *managedREPL) newContextModal() *replModal {
	m := &replModal{title: "Context", width: 50, details: []string{"no active session"}}
	if r.state != nil && r.state.session != nil {
		now := time.Now()
		ctx, cancel := context.WithCancel(r.state.session.Context())
		d := &contextPopover{ctx: ctx, cancel: cancel, now: now, animatedAt: now, chartAt: now, nextRead: now.Add(contextRefreshInterval)}
		m.context = d
		// The initial read retains the inspector's immediate snapshot. Subsequent
		// reads run off-thread and are throttled independently of animation.
		history, err := sessions.HistorySnapshot(ctx, r.state.session)
		if err == nil {
			d.snapshot, err = collectContextSnapshot(ctx, r.config, r.state, history)
		}
		d.err = err
		d.lastTurn = r.model.lastTurnSummary()
		d.updateStatus(&r.model.status, r.state, now)
		d.updateDetails(m)
	}
	return m
}

func (d *contextPopover) wantsTick(now time.Time) bool {
	return len(d.pending) > 0 || !d.usageOpen && (now.Sub(d.animatedAt) < contextAnimationDuration || now.Sub(d.chartAt) < contextAnimationDuration) || d.pending == nil && !now.Before(d.nextRead)
}

// refreshContext brings a context popover up to now, wherever it is shown:
// native says whether its chart can be drawn as an image there.
func (r *managedREPL) refreshContext(m *replModal, now time.Time, native bool) {
	d := m.context
	d.now, d.native = now, native
	d.lastTurn = r.model.lastTurnSummary()
	d.updateStatus(&r.model.status, r.state, now)
	if d.pending != nil {
		select {
		case result := <-d.pending:
			d.pending = nil
			d.nextRead = now.Add(contextRefreshInterval)
			d.err = result.err
			if result.err == nil {
				if !slices.Equal(d.snapshot.trend, result.snapshot.trend) {
					d.chartAt = now
				}
				d.snapshot = result.snapshot
			}
		default:
		}
	}
	if d.pending == nil && !now.Before(d.nextRead) {
		s := r.state
		if s != nil && s.session != nil && r.work != nil {
			// Copy only the read-only inputs used by collectContextSnapshot, not the
			// conversation's mutexes, atomics, or mutable settings container.
			view := &conversationState{
				session: s.session, settings: s.settings.Clone(), agent: s.agent, swarm: s.swarm,
				toolRegistry: s.toolRegistry, skillCatalog: s.skillCatalog,
				displayContract: s.displayContract, sandboxProfile: s.sandboxProfile,
			}
			config := &appconfig.Config{}
			if r.config != nil {
				config.SchemaPath = r.config.SchemaPath
			}
			result := make(chan contextSnapshotResult, 1)
			ctx := d.ctx
			if r.background(func() {
				history, err := sessions.HistorySnapshot(ctx, view.session)
				var snapshot contextSnapshot
				if err == nil {
					snapshot, err = collectContextSnapshot(ctx, config, view, history)
				}
				result <- contextSnapshotResult{snapshot: snapshot, err: err}
			}) {
				d.pending = result
			}
		}
	}
	if !d.usageOpen {
		d.updateDetails(m)
	}
	// Usage details follow the width-aware rows installed by refreshItems.
}

func (d *contextPopover) updateStatus(status *sessionStatus, state *conversationState, now time.Time) {
	if d.used != status.contextUsed {
		d.from = d.displayedUsage(now)
		d.used = status.contextUsed
		d.animatedAt = now
	}
	d.estimated = status.contextEstimated
	d.budget = status.contextBudget
	if d.budget == nil {
		d.budget = state.CurrentBudget(&state.settings)
	}
	if d.budget == nil && status.contextLimit > 0 {
		d.budget = &turnfmt.BudgetDetails{Input: status.contextLimit}
	}
	d.compactModel = state.settings.CompactModel
}

func contextProgress(now, started time.Time) float64 {
	x := min(1, max(0, float64(now.Sub(started))/float64(contextAnimationDuration)))
	return 1 - (1-x)*(1-x)*(1-x)
}

func (d *contextPopover) displayedUsage(now time.Time) float64 {
	return d.from + (float64(d.used)-d.from)*contextProgress(now, d.animatedAt)
}

// Keep a plain-text description alongside the visual items. It also gives the
// read-only modal its usual navigation, anchoring and dismissal semantics.
func (d *contextPopover) updateDetails(m *replModal) {
	if d.usageOpen {
		m.details = []string{}
		for _, item := range m.items {
			m.details = append(m.details, strings.TrimSpace(item.label))
		}
		m.titleNotice, m.titleNoticeRole = "", ""
		if d.err != nil || d.snapshot.usage.err != nil {
			m.titleNotice, m.titleNoticeRole = "· unavailable", "active"
		}
		return
	}
	m.details = d.budget.Details(d.compactModel)
	if d.used > 0 {
		size := turnfmt.HumanizeTokens(d.used) + " (provider count)"
		if d.estimated {
			size = "~" + turnfmt.HumanizeTokens(d.used) + " (estimate)"
		}
		m.details = append(m.details, "request: "+size, "")
	}
	if d.lastTurn != "" {
		m.details = append(m.details, "last turn: "+d.lastTurn, "")
	}
	if d.err != nil {
		m.details = append(m.details, "message stats unavailable: "+d.err.Error())
	} else {
		m.details = append(m.details, d.snapshot.details()...)
	}
	m.titleNotice, m.titleNoticeRole = "", ""
	if d.err != nil {
		m.titleNotice, m.titleNoticeRole = "· unavailable", "active"
	}
}

func (d *contextPopover) items(modalWidth int) []replModalItem {
	if d.usageOpen {
		if d.overviewRows == 0 || d.overviewWidth != modalWidth {
			d.overviewRows = len(d.overviewItems(modalWidth))
			d.overviewWidth = modalWidth
		}
		d.chartRow = -1
		return d.usageItems(modalWidth)
	}
	items := d.overviewItems(modalWidth)
	d.overviewRows = len(items)
	d.overviewWidth = modalWidth
	return items
}

func (d *contextPopover) overviewItems(modalWidth int) []replModalItem {
	width := max(1, modalWidth-4)
	var items []replModalItem
	add := func(text string) {
		items = append(items, contextPopoverRows(text, width)...)
	}
	muted := func(text string) string { return style.Styled(text, "muted", "") }
	pair := func(left, right string) string {
		return left + strings.Repeat(" ", max(1, width-style.TextWidth(left)-style.TextWidth(right))) + right
	}
	limit := 0
	if d.budget != nil {
		limit = d.budget.Input
	}
	used, source := turnfmt.HumanizeTokens(d.used), ""
	if d.estimated {
		used, source = "~"+used, "estimate"
	} else if d.used == 0 {
		used, source = "—", "not measured"
	}
	capacity, percent := "unknown budget", ""
	if d.budget != nil && limit <= 0 {
		capacity = "unlimited input"
	} else if limit > 0 {
		capacity = turnfmt.HumanizeTokens(limit) + " input"
		if d.used > 0 {
			percent = fmt.Sprintf("%.0f%%", 100*float64(d.used)/float64(limit))
		}
	}
	add(pair(style.Styled(used, "accent", "bold")+muted(" / "+capacity), style.Styled(percent, contextUsageColor(d.used, limit), "bold")))
	if limit > 0 {
		add(contextGauge(d.displayedUsage(d.now)/float64(limit), width, contextUsageColor(d.used, limit)))
		add(muted(pair("Compact at "+turnfmt.HumanizeTokens(llm.CompactionPoint(limit)), source)))
	} else {
		caption := "Input budget unknown"
		if d.budget != nil {
			caption = "Compacts on provider rejection"
		}
		if source != "" {
			caption += " · " + source
		}
		add(muted(caption))
	}
	add("")
	if d.err != nil {
		d.chartRow = -1
		add(muted("Stats unavailable · " + d.err.Error()))
		add(muted("Retrying; no snapshot data shown"))
		return items
	} else {
		total := 0
		for _, role := range d.snapshot.roles {
			total += role.tokens
		}
		for _, role := range d.snapshot.roles {
			name := map[string]string{"system": "System", "user": "You", "assistant": "Assistant", "tool": "Tools"}[role.role]
			left := fmt.Sprintf("%-9s %3d", name, role.count)
			right := fmt.Sprintf("~%s", turnfmt.HumanizeTokens(role.tokens))
			barWidth := width - 23
			if barWidth >= 4 {
				fraction := float64(role.tokens) / float64(max(1, total))
				bar := contextBar(fraction, barWidth)
				add(muted(left) + "  " + contextBarStyle(bar, "accent") + strings.Repeat(" ", max(1, width-rw.StringWidth(left)-2-barWidth-rw.StringWidth(right))) + muted(right))
			} else {
				add(muted(pair(fmt.Sprintf("%s %d", name, role.count), right)))
			}
		}
	}
	add("")
	peak, compacted := 0, false
	for _, point := range d.snapshot.trend {
		peak = max(peak, point.tokens)
		compacted = compacted || point.compacted
	}
	if n := len(d.snapshot.trend); n > 0 {
		heading := "Last request"
		if n > 1 {
			heading = fmt.Sprintf("Last %d requests", n)
		}
		add(muted(pair(heading, "peak "+turnfmt.HumanizeTokens(peak))))
	} else {
		add(muted("Requests"))
	}
	d.chartRow, d.chartCols = len(items), width
	if len(d.snapshot.trend) == 0 {
		add(muted("No reported requests yet"))
		d.chartRow = -1
	} else {
		rows := contextSparkline(d.snapshot.trend, width, contextChartRows, contextProgress(d.now, d.chartAt))
		for _, row := range rows {
			if d.native {
				add(strings.Repeat(" ", width))
			} else {
				add(style.Styled(row, "accent", "dim"))
			}
		}
		if compacted {
			marker := "↓"
			if d.native {
				marker = "┆"
			}
			add(muted(marker + " compaction"))
		}
	}
	add("")
	for i, row := range d.snapshot.usage.detailsAt(width) {
		switch i {
		case 0, 3: // Heading and combined total.
			add(style.Styled(row, "", "bold"))
		case 2:
			start := len(items)
			usage := d.snapshot.usage.subagents
			add(style.Styled(contextUsageRow("Subagents ›", usage.input.text(), usage.output.text(), width), "accent", ""))
			for n := start; n < len(items); n++ {
				items[n].value = contextUsageAction
				items[n].identity = fmt.Sprintf("%s:%d", contextUsageAction, n-start)
				items[n].display = style.Styled(items[n].label, "accent", "")
			}
		default:
			add(muted(row))
		}
	}
	if d.lastTurn != "" {
		add("")
		add(muted("Last turn ") + style.Styled(d.lastTurn, "", ""))
	}
	add("")
	value := func(text string) string { return style.Styled(text, "", "bold") }
	cacheLabel, cacheValue := muted("Cache hit"), muted("—")
	if d.snapshot.cacheKnown {
		cache := fmt.Sprintf("%.0f%%", 100*d.snapshot.cacheFraction)
		cacheValue = value(cache)
		if barWidth := width - len("Cache hit") - len(cache) - 4; barWidth >= 4 {
			filled := int(math.Round(d.snapshot.cacheFraction * float64(barWidth)))
			cacheLabel += "  " + style.Styled(strings.Repeat("━", filled), "accent", "") + style.Styled(strings.Repeat("─", barWidth-filled), "muted", "dim")
		}
	}
	add(pair(cacheLabel, cacheValue))
	if n := d.snapshot.summaries + d.snapshot.clears; n > 0 {
		add(value(fmt.Sprint(n)) + muted(" "+turnui.PluralWord(n, "compaction", "compactions")))
	}
	if d.budget != nil {
		window, output := "—", "default"
		if d.budget.Window > 0 {
			window = turnfmt.HumanizeTokens(d.budget.Window)
		}
		if d.budget.Response > 0 {
			output = turnfmt.HumanizeTokens(d.budget.Response)
		}
		add(pair(muted("Window ")+value(window), muted("Output ")+value(output)))
		if d.budget.Learned {
			add(muted("Provider-limited input"))
		}
	}
	if d.compactModel != "" {
		add(muted("Summary model ") + value(llm.ModelName(d.compactModel)))
	}
	add(pair(value(fmt.Sprint(d.snapshot.storedMessages))+muted(" "+turnui.PluralWord(d.snapshot.storedMessages, "message", "messages")), value("~"+turnfmt.HumanizeTokens(d.snapshot.storedTokens))+muted(" stored")))
	return items
}

// contextBar uses eighth-cell precision, shared by the capacity and mix bars.
func contextBar(fraction float64, width int) string {
	units := int(math.Round(min(1, max(0, fraction)) * float64(width*8)))
	full, part := units/8, units%8
	bar := strings.Repeat("█", full)
	if part > 0 {
		bar += string([]rune(" ▏▎▍▌▋▊▉")[part])
	}
	return bar + strings.Repeat("·", max(0, width-rw.StringWidth(bar)))
}

func contextBarStyle(bar, role string) string {
	filled := strings.TrimRight(bar, "·")
	return style.Styled(filled, role, "") + style.Styled(bar[len(filled):], "muted", "dim")
}

func contextGauge(fraction float64, width int, role string) string {
	bar := []rune(contextBar(fraction, width))
	marker := min(width-1, max(0, llm.CompactionPoint(width)))
	return contextBarStyle(string(bar[:marker]), role) + style.Styled("│", "muted", "") + contextBarStyle(string(bar[marker+1:]), role)
}

func contextSparkline(points []contextTrendPoint, width, height int, progress float64) []string {
	rows := make([][]rune, height)
	for y := range rows {
		rows[y] = []rune(strings.Repeat(" ", width))
	}
	peak := 1
	for _, point := range points {
		peak = max(peak, point.tokens)
	}
	if len(points) > 0 {
		for x := 0; x < width && float64(x) <= float64(width-1)*progress; x++ {
			if len(points) == 1 {
				// A single reported request is a point, not a flat history.
				if progress > 0 {
					rows[0][width-1] = '•'
				}
				break
			}
			position := float64(x) * float64(len(points)-1) / float64(max(1, width-1))
			i := int(position)
			value := float64(points[i].tokens)
			if i+1 < len(points) {
				value += (float64(points[i+1].tokens) - value) * (position - float64(i))
			}
			level := min(height*8, max(1, int(math.Round(value/float64(peak)*float64(height*8)))))
			for y := height - 1; y >= 0; y-- {
				fill := min(8, max(0, level-(height-1-y)*8))
				rows[y][x] = []rune(" ▁▂▃▄▅▆▇█")[fill]
			}
		}
		for i, point := range points {
			if point.compacted {
				x := i * (width - 1) / max(1, len(points)-1)
				if len(points) == 1 {
					x = width - 1
				}
				if float64(x) <= float64(width-1)*progress {
					rows[0][x] = '↓'
				}
			}
		}
	}
	out := make([]string, height)
	for y := range rows {
		out[y] = string(rows[y])
	}
	return out
}

func (d *contextPopover) placement(m *replModal, rect image.Rectangle, cellWidth, cellHeight int) []termimg.Placement {
	if d.usageOpen || !d.native || d.chartRow < 0 || cellWidth <= 0 || cellHeight <= 0 {
		return nil
	}
	x, y := rect.Min.X+2, rect.Min.Y+1+d.chartRow-m.top
	visible := image.Rect(x, y, x+d.chartCols, y+contextChartRows).Intersect(rect.Inset(1)).Intersect(image.Rect(rect.Min.X+1, rect.Min.Y+1, rect.Max.X-1, rect.Min.Y+1+m.visible))
	if visible.Empty() {
		return nil
	}
	width, height := d.chartCols*cellWidth, contextChartRows*cellHeight
	frame := int(math.Round(contextProgress(d.now, d.chartAt) * 10))
	key := fmt.Sprintf("%d:%d:%d:%d:%d", d.chartAt.UnixNano(), width, height, style.Epoch(), frame)
	if key != d.chartKey {
		values, compacted := make([]int, len(d.snapshot.trend)), make([]bool, len(d.snapshot.trend))
		for i, point := range d.snapshot.trend {
			values[i], compacted[i] = point.tokens, point.compacted
		}
		d.chart = renderContextChart(values, compacted, width, height, float64(frame)/10)
		d.chartKey = key
	}
	return []termimg.Placement{{
		Key: "context-history", Pixels: d.chart, PixelVersion: key,
		X: x, Y: y, Cols: d.chartCols, Rows: contextChartRows,
		Clip: termimg.Clip{X: visible.Min.X - x, Y: visible.Min.Y - y, Cols: visible.Dx(), Rows: visible.Dy()},
	}}
}

const (
	contextUsageAction = "context-usage"
	contextBackAction  = "context-back"
)

// Both pages use physical rows for scrolling and hit testing. Wrap diagnostics
// rather than clipping their values on narrow terminals.
func contextPopoverRows(text string, width int) []replModalItem {
	plain := ui.CellsToString(style.ParseCells(text, ui.StyleClear))
	if rw.StringWidth(plain) <= width {
		return []replModalItem{{label: " " + plain, display: " " + text}}
	}
	var items []replModalItem
	for _, row := range style.VisualRows(style.Escape(plain), ui.StyleClear, width) {
		line := ui.CellsToString(row)
		items = append(items, replModalItem{label: " " + line, display: " " + style.Styled(line, "muted", "")})
	}
	return items
}

func contextUsageBar(label string, count contextTokenTotal, total, width, countWidth int) string {
	value := count.text()
	left := fmt.Sprintf("%-7s", label)
	barWidth := width - rw.StringWidth(left) - countWidth - 1
	if barWidth < 1 {
		return style.Styled(label+" "+value, "muted", "")
	}
	fraction := float64(count.tokens) / float64(max(1, total))
	bar := contextBarStyle(contextBar(fraction, barWidth), "accent")
	return style.Styled(left, "muted", "") + bar + strings.Repeat(" ", countWidth-rw.StringWidth(value)+1) + style.Styled(value, "", "")
}

func (d *contextPopover) usageItems(modalWidth int) []replModalItem {
	var items []replModalItem
	width := max(1, modalWidth-4)
	add := func(text, key string) {
		rows := contextPopoverRows(text, width)
		for i := range rows {
			rows[i].identity = fmt.Sprintf("%s:%d", key, i)
			if key == contextBackAction {
				rows[i].value = contextBackAction
			}
		}
		items = append(items, rows...)
	}
	muted := func(text string) string { return style.Styled(text, "muted", "") }
	add(style.Styled("‹ Context", "accent", ""), contextBackAction)
	add("", "heading-space")
	usage := d.snapshot.usage
	if d.err != nil {
		add(muted("Stats unavailable: "+d.err.Error()), "error")
	} else if usage.err != nil {
		add(muted("Subagent usage unavailable: "+usage.err.Error()), "error")
	} else if len(usage.agents) == 0 {
		add(muted("No subagents yet"), "empty")
	} else {
		// Align the values and compare each agent's share of recorded input and
		// output independently; an output bar is not dwarfed by input volume.
		countWidth := 1
		for _, agent := range usage.agents {
			countWidth = max(countWidth, rw.StringWidth(agent.usage.input.text()), rw.StringWidth(agent.usage.output.text()))
		}
		for i, agent := range usage.agents {
			key := "agent:" + agent.id
			if i > 0 {
				add("", key+":space")
			}
			add(style.Styled(agent.label, "", "bold"), key)
			add(contextUsageBar("↑ in", agent.usage.input, usage.subagents.input.tokens, width, countWidth), key+":input")
			add(contextUsageBar("↓ out", agent.usage.output, usage.subagents.output.tokens, width, countWidth), key+":output")
		}
	}
	return items
}

// Retain the selected row's position when a refreshed snapshot inserts another
// worker above it. Identities are stable even though labels and counts change.
func (d *contextPopover) refreshItems(m *replModal, width int) {
	identity := ""
	if m.selected >= 0 && m.selected < len(m.items) {
		identity = m.items[m.selected].identity
	}
	m.items = d.items(width)
	if d.usageOpen {
		d.updateDetails(m)
	}
	if identity != "" {
		for i, item := range m.items {
			if item.identity == identity {
				m.top = max(0, m.top+i-m.selected)
				m.selected = i
				break
			}
		}
	}
}

func (d *contextPopover) activate(m *replModal, action string) bool {
	switch {
	case action == contextUsageAction && !d.usageOpen:
		d.contextTop, d.contextSelected = m.top, m.selected
		d.contextIdentity = ""
		if m.selected >= 0 && m.selected < len(m.items) {
			d.contextIdentity = m.items[m.selected].identity
		}
		d.usageOpen = true
		m.title, m.top, m.selected = "Subagent usage", 0, 0
	case action == contextBackAction && d.usageOpen:
		d.usageOpen = false
		m.title = "Context"
		m.top, m.selected = d.contextTop, d.contextSelected
	default:
		return false
	}
	// Reuse the live reader rather than closing/reopening a modal (which
	// cancels it). Install rows now so a second key before paint sees this page.
	width, _ := ui.TerminalDimensions()
	m.items = d.items(modalWidthForTerminal(width, m.width))
	if !d.usageOpen {
		// The overview may have gained chart rows or wrapped while hidden.
		// Restore the action at its prior viewport offset, falling back to its
		// first row if a selected wrapped continuation no longer exists.
		selected := -1
		for i, item := range m.items {
			if item.value != contextUsageAction {
				continue
			}
			if selected < 0 {
				selected = i
			}
			if item.identity == d.contextIdentity {
				selected = i
				break
			}
		}
		if selected >= 0 {
			m.selected = selected
			m.top = max(0, selected-(d.contextSelected-d.contextTop))
		}
	}
	d.updateDetails(m)
	return true
}

func (d *contextPopover) handleEvent(m *replModal, e ui.Event) bool {
	if e.Type == ui.MouseEvent {
		mouse, ok := e.Payload.(ui.Mouse)
		if !ok || e.ID != "<MouseLeft>" || !image.Pt(mouse.X, mouse.Y).In(m.listBounds) {
			return false
		}
		index := m.top + mouse.Y - m.listBounds.Min.Y
		if index >= 0 && index < len(m.items) && m.items[index].value != "" {
			m.selected = index
			return d.activate(m, m.items[index].value)
		}
		return false
	}
	switch e.ID {
	case "<Escape>", "<Left>", "<Backspace>":
		return d.activate(m, contextBackAction)
	case "<Enter>", "<Right>":
		return d.activate(m, m.selectedValue()) || d.usageOpen
	case "<Tab>", "<S-Tab>", "<Backtab>":
		// Each page has one action: the breakdown, or its return link.
		for i, item := range m.items {
			if item.value != "" {
				m.selected = i
				m.settleListScroll(len(m.items), m.visible)
				break
			}
		}
		return true
	}
	return false
}
