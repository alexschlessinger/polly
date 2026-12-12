package tui

import (
	"encoding/json"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/control"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/subagent"
	"github.com/alexschlessinger/pollytool/swarm"
	rw "github.com/mattn/go-runewidth"
	ui "github.com/metaspartan/gotui/v5"
)

// agentActivity belongs to the spawn request's disclosure, not its tool
// execution. A background tool result can settle long before this run does.
type agentActivity struct {
	viewID                   string
	label                    string
	session                  string
	background               bool
	attached                 bool
	workflowID, workflowName string
	// launch is the call that started this projected member's workflow. A
	// member is listed with that call when its row is in the same record.
	launch string
	// state is what the row says about its agent: the swarm's presentation
	// once attached to a member, else built from the launch call's outcome.
	// Rows decide on its typed fields, never on its label.
	state swarm.AgentPresentation
	// local is the launch-call word behind state for rows without a member
	// ("starting", "done", "denied", ...). It empties once a presentation
	// from the swarm or from saved metadata owns the row.
	local string
	// live is agentRowStatus while the agent runs here; liveWarn colors its
	// clock.
	live     string
	liveWarn bool
	// approval overlays the swarm facts: this model holds a request from the
	// agent that a person must answer.
	approval bool
	// decisions the parent owes this member's work; workflowDecisions the
	// ones its workflow owns as a whole (its acknowledgment). Headings sum them.
	decisions, workflowDecisions int

	// Reported usage for the original delegated run, retained after completion.
	inputTokens, outputTokens int
	// origin binds saved display rows to a live inspector across renames.
	origin *agentActivity
}

// agentLink is relative to its rendered block until projected into a viewport.
// A link with a workflow is the heading's settled-member count; a click on it
// shows or hides those members instead of opening one.
type agentLink struct {
	recordID int64
	rowIndex int
	workflow string
	X, Y     int
	Cols     int
}

func (row *toolDisclosureRow) setCall(call messages.ChatMessageToolCall) {
	if call.DisplayID != "" {
		row.displayID = call.DisplayID
	}
	row.toolName = call.Name
	if command, ok := turnui.BashCommandOf(call); ok {
		row.bash = turnfmt.NewBashSummary(command)
		row.testCommand = isTestCommand(command)
	}
	if call.Name == "view_image" && call.Arguments != "" {
		var args struct{ Source string }
		if json.Unmarshal([]byte(call.Arguments), &args) == nil {
			row.imageSource = args.Source
		}
	}
	if call.Arguments != "" {
		row.arguments = call.Arguments
		row.file = fileSummaryOf(call)
	}
	row.recall = recallSummaryOf(call)
	if call.Name != subagent.ToolName || row.agent != nil {
		return
	}
	label, background := engine.SpawnCallLabel(call)
	row.agent = &agentActivity{label: label, background: background}
	row.agent.setLocal("starting", true)
}

func (a *agentActivity) display() string {
	if a.approval {
		return "approval needed"
	}
	if a.live != "" {
		return a.live
	}
	return a.state.Display
}

func (a *agentActivity) busy() bool { return a.state.Busy }

func (a *agentActivity) setLocal(word string, busy bool) {
	a.local, a.state = word, localAgentState(word, busy)
}

// localAgentState maps a launch call's own vocabulary (starting, done,
// failed, denied, canceled, unknown, paused …) onto presentation facts so
// glyphs and counters have one input. Display keeps the word.
func localAgentState(word string, busy bool) swarm.AgentPresentation {
	p := swarm.AgentPresentation{Display: word}
	switch {
	case busy:
		p.Lifecycle, p.Busy = swarm.LifecycleActive, true
	case word == "done":
		p.Lifecycle, p.TaskStatus, p.Detail = swarm.LifecycleIdle, "done", "done"
	case word == "failed", word == "denied":
		p.Lifecycle, p.Outcome, p.Detail = swarm.LifecyclePaused, "failed", word
	case word == "canceled":
		p.Lifecycle, p.Detail = swarm.LifecyclePaused, "canceled"
	case strings.HasPrefix(word, "paused"):
		p.Lifecycle, p.Outcome, p.Detail = swarm.LifecyclePaused, "paused", strings.TrimPrefix(word, "paused · ")
	default:
		p.Lifecycle = swarm.LifecycleIdle
	}
	return p
}

// agentGlyph marks a row by what happened, not by how it is worded.
func agentGlyph(a *agentActivity) (glyph, color string) {
	switch {
	case a.approval:
		return "!", "active"
	case a.state.Busy:
		return " ", "muted"
	case a.state.Outcome == "failed":
		return "✗", "err"
	case a.state.Lifecycle == swarm.LifecycleIdle && a.state.TaskStatus == "done":
		return "✓", "ok"
	}
	return "·", "muted"
}

func (row *toolDisclosureRow) isAgent() bool {
	return row.agent != nil || row.toolName == subagent.ToolName
}

func (row *toolDisclosureRow) isProjectedAgent() bool {
	return row.agent != nil && row.toolName == ""
}

func ordinaryToolRows(rows []toolDisclosureRow) []toolDisclosureRow {
	var ordinary []toolDisclosureRow
	for _, row := range rows {
		if !row.isAgent() {
			ordinary = append(ordinary, row)
		}
	}
	return ordinary
}

func (row *toolDisclosureRow) finishAgentCall(_ messages.ChatMessageToolCall, denied bool, err error) {
	a := row.agent
	if a == nil || a.attached {
		return
	}
	word := turnfmt.ToolActivityOutcome(denied, err)
	if a.background && word == "done" {
		word = "unknown"
	}
	a.setLocal(word, false)
}

func (row *toolDisclosureRow) hydrateAgentResult(msg messages.ChatMessage) {
	if row.agent == nil {
		return
	}
	a := row.agent
	word := "unknown"
	if turnui.ToolWasDenied(msg.Content) {
		word = "denied"
	} else if succeeded, known := msg.ToolSucceeded(); known {
		if !succeeded {
			word = "failed"
		} else if !a.background {
			word = "done"
		}
	}
	a.setLocal(word, false)
}

// agentCounts tallies the agent rows behind a set of tool disclosures; the
// launch row's Agents disclosure reports them, running ones first, for as
// long as any child runs.
func (m *replModel) agentCounts(ids []int64) turnfmt.AgentCounts {
	var counts turnfmt.AgentCounts
	for _, id := range ids {
		record := m.toolDisclosures.get(id)
		if record == nil {
			continue
		}
		for _, row := range record.rows {
			if !row.isAgent() {
				continue
			}
			if row.agent == nil {
				counts.AddOutcome("unknown", false)
				continue
			}
			if row.agent.local != "" {
				counts.AddOutcome(row.agent.local, row.agent.busy())
				continue
			}
			counts.Add(row.agent.state)
		}
	}
	return counts
}

func (m *replModel) hasAgentRows() bool {
	for _, record := range m.toolDisclosures.all() {
		for _, row := range record.rows {
			if row.isAgent() {
				return true
			}
		}
	}
	return false
}

// maxAgentLabelColumn caps how far one long label pushes the status column.
const maxAgentLabelColumn = 40

// agentActivityLine pads the label to labelWidth so the statuses of a block's
// rows share one column, as they do in the agents list.
func agentActivityLine(a *agentActivity, labelWidth int) string {
	status := style.SanitizeImageText(a.display())
	glyph, color := agentGlyph(a)
	label := style.Escape(a.label)
	if a.session != "" {
		label = style.Link(a.label)
	}
	label += strings.Repeat(" ", max(0, labelWidth-rw.StringWidth(a.label))+2)
	line := style.Styled(glyph, color, "") + " " + label + rowStatusMarkup(status, "muted", a.liveWarn && !a.approval)
	// Counts join once the agent settles, so nothing trails a ticking clock.
	if !a.busy() && (a.inputTokens > 0 || a.outputTokens > 0) {
		line += style.Styled(fmt.Sprintf(" · %s in / %s out", turnfmt.HumanizeTokens(a.inputTokens), turnfmt.HumanizeTokens(a.outputTokens)), "muted", "")
	}
	return line
}

// agentLinkStyle is the cell style style.Link renders with. The agent detail
// renderer uses it to find clickable cells. Resolve it on every call: caching
// a ui.Color would stop matching freshly parsed links after a theme change
// (see applyStyleEpoch in repl_theme.go).
func agentLinkStyle() ui.Style {
	return style.ParseCells(style.Link("x"), ui.StyleClear)[0].Style
}

type agentRowRef struct {
	record *toolDisclosureRecord
	index  int
}

// agentRowsDetail lists a chunk's agents with their inspector links, each row
// behind prefix and wrapped at width in the normal cell wrapper. Only the
// accent label is clickable, including each wrapped fragment.
func (m *replModel) agentRowsDetail(rows []agentRowRef, width int, prefix string) (string, []agentLink) {
	if len(rows) == 0 {
		return "", nil
	}
	// Keep interleaved workflow steps together without moving stored rows:
	// active tools and inspector links refer to their original row indices.
	var groups [][]agentRowRef
	workflowGroups := map[string]int{}
	for _, ref := range rows {
		id := ref.record.rows[ref.index].agent.workflowID
		group, exists := workflowGroups[id]
		if id == "" || !exists {
			group = len(groups)
			groups = append(groups, nil)
			if id != "" {
				workflowGroups[id] = group
			}
		}
		groups[group] = append(groups[group], ref)
	}
	// Folded workflow rows count too, so showing them never moves the column.
	labelWidth := 0
	for _, group := range groups {
		for _, ref := range group {
			labelWidth = max(labelWidth, rw.StringWidth(ref.record.rows[ref.index].agent.label))
		}
	}
	labelWidth = min(labelWidth, maxAgentLabelColumn)
	var lines []string
	var links []agentLink
	y := 0
	linkStyle := agentLinkStyle()
	// appendLine renders one line and records its link cells, one link per
	// wrapped fragment, while advancing the running row count.
	appendLine := func(line string, link agentLink, linked bool) {
		line = prefix + line
		lines = append(lines, line)
		for _, cells := range style.VisualRows(line, ui.StyleClear, width) {
			x, start, end := 0, -1, 0
			for _, cell := range cells {
				w := style.CellWidth(cell)
				if linked && cell.Style == linkStyle {
					if start < 0 {
						start = x
					}
					end = x + w
				}
				x += w
			}
			if start >= 0 && start < width && end > start {
				link.X, link.Y, link.Cols = start, y, min(end, width)-start
				links = append(links, link)
			}
			y++
		}
	}
	for _, group := range groups {
		first := group[0]
		workflowID := first.record.rows[first.index].agent.workflowID
		if workflowID != "" {
			// Settled members of a workflow fold into a count on its heading;
			// the count is the click target that lists them again.
			done, canceled := 0, 0
			for _, ref := range group {
				if a := ref.record.rows[ref.index].agent; agentSettled(a) {
					if a.state.TaskStatus == "canceled" {
						canceled++
					} else {
						done++
					}
				}
			}
			need := first.record.rows[first.index].agent.workflowDecisions
			for _, ref := range group {
				need += ref.record.rows[ref.index].agent.decisions
			}
			heading := style.Styled("Workflow · "+style.SanitizeImageText(first.record.rows[first.index].agent.workflowName), "muted", "")
			if need > 0 {
				heading += style.Styled(" · "+needsLabel(need, "decision"), "active", "")
			}
			if done+canceled > 0 {
				marker := "▸"
				if m.settledAgentsShown[workflowID] {
					marker = "▾"
				}
				heading += style.Styled(" · ", "muted", "") + style.Link(marker+" "+settledAgentsLabel(done, canceled))
			}
			appendLine(heading, agentLink{recordID: first.record.id, rowIndex: first.index, workflow: workflowID}, done+canceled > 0)
		}
		for _, ref := range group {
			row := ref.record.rows[ref.index]
			if workflowID != "" && !m.settledAgentsShown[workflowID] && agentSettled(row.agent) {
				continue
			}
			appendLine(agentActivityLine(row.agent, labelWidth), agentLink{recordID: ref.record.id, rowIndex: ref.index}, row.agent.session != "")
		}
	}
	return strings.Join(lines, "\n"), links
}

// agentSettled reports a row with nothing left for anyone to do: idle, no
// approval, no attention, and a task that is done or canceled. Released
// history and workflow groups fold these rows.
func agentSettled(a *agentActivity) bool {
	if a == nil || a.approval || a.state.Busy || a.state.Attention || a.state.Lifecycle != swarm.LifecycleIdle {
		return false
	}
	switch a.state.TaskStatus {
	case "done", "canceled":
		return true
	}
	return false
}

func settledAgentsLabel(done, canceled int) string {
	var parts []string
	if done > 0 {
		parts = append(parts, fmt.Sprintf("%d done", done))
	}
	if canceled > 0 {
		parts = append(parts, fmt.Sprintf("%d canceled", canceled))
	}
	return strings.Join(parts, ", ")
}

// toggleSettledAgents shows or hides a workflow's settled members, keeping the
// block anchored on screen as its height changes.
func (m *replModel) toggleSettledAgents(recordID int64, workflow string) {
	m.mutateAnchored(m.disclosureLayoutWidth(0), matchToolGroup([]int64{recordID}), func(bool) {
		if m.settledAgentsShown == nil {
			m.settledAgentsShown = map[string]bool{}
		}
		m.settledAgentsShown[workflow] = !m.settledAgentsShown[workflow]
		m.visual.invalidateRecords(nil, []int64{recordID})
	})
}

func (m *replModel) visibleAgentLinks(v transcriptViewport) []agentLink {
	return m.visibleAgentLinksInto(nil, v)
}

func (m *replModel) visibleAgentLinksInto(links []agentLink, v transcriptViewport) []agentLink {
	links = links[:0]
	startIdx, endIdx := m.visual.visibleBlockRange(v)
	offset := 0
	if startIdx < len(m.visual.blocks) {
		offset = m.visual.blocks[startIdx].startRow
	}
	for i := startIdx; i < endIdx; i++ {
		block := &m.visual.blocks[i]
		for _, link := range block.agentLinks {
			row := offset + link.Y
			if v.contains(row) {
				link.Y = v.screenY(row)
				links = append(links, link)
			}
		}
		offset += len(block.rows)
	}
	return links
}

// spawnOutcomeState presents a saved first-run outcome in the lifecycle
// vocabulary, so archived rows read like live ones.
func spawnOutcomeState(outcome sessions.ReportStatus) swarm.AgentPresentation {
	var p swarm.AgentPresentation
	switch outcome {
	case sessions.ReportFinished:
		p.Lifecycle, p.TaskStatus, p.Detail = swarm.LifecycleIdle, "done", "done"
	case sessions.ReportFailed:
		p.Lifecycle, p.Outcome, p.Detail = swarm.LifecyclePaused, "failed", "failed"
	case sessions.ReportCanceled:
		p.Lifecycle, p.Outcome, p.Detail = swarm.LifecyclePaused, "paused", "interrupted"
	case sessions.ReportPaused:
		p.Lifecycle, p.Outcome, p.StopReason, p.Detail = swarm.LifecyclePaused, "paused", string(messages.StopReasonMaxIterations), "iteration limit"
	default:
		p.Lifecycle, p.Display = swarm.LifecycleIdle, "unknown"
		return p
	}
	p.Display = swarm.DisplayLabel(p.Lifecycle, p.Detail, false)
	return p
}

func spawnOutcomeStatus(outcome sessions.ReportStatus) string {
	return spawnOutcomeState(outcome).Display
}

// Saved metadata supplies identity and first-run outcomes without parsing
// model-visible result prose or treating a live lease as proof of activity.
func (m *replModel) hydrateAgentSessions(parent string, summaries []sessions.SessionSummary) {
	byCall := make(map[string][]sessions.SessionSummary)
	for _, summary := range summaries {
		md := summary.Metadata
		if md != nil && md.Parent == parent && md.SpawnCallID != "" {
			byCall[md.SpawnCallID] = append(byCall[md.SpawnCallID], summary)
		}
	}
	counts := make(map[string]int)
	for _, record := range m.toolDisclosures.all() {
		for _, row := range record.rows {
			if row.isAgent() {
				counts[row.callID]++
			}
		}
	}
	for _, record := range m.toolDisclosures.all() {
		for i := range record.rows {
			row := &record.rows[i]
			matches := byCall[row.callID]
			if row.agent == nil || counts[row.callID] != 1 || len(matches) != 1 {
				continue
			}
			md := matches[0].Metadata
			row.agent.viewID = matches[0].ID
			row.agent.session, row.agent.attached = md.Name, true
			row.agent.state, row.agent.local = spawnOutcomeState(md.SpawnOutcome), ""
		}
	}
	m.visual.invalidate()
}

func (m *replModel) refreshAgentRecord(record *toolDisclosureRecord) {
	m.mutateAnchored(m.disclosureLayoutWidth(0), matchToolGroup([]int64{record.id}), func(bool) { m.visual.invalidateRecords(nil, []int64{record.id}) })
}

// openAgentAt is called with the visible model locked. Store validation runs
// off the UI loop and resolves the child again, so renames and deleted/reused
// session names cannot silently open an unrelated or newly created session.
func (r *managedREPL) openAgentAt(x, y int) bool {
	for _, link := range r.model.agentLinkPlacements {
		if link.Y == y && x >= link.X && x < link.X+link.Cols {
			if link.workflow != "" {
				r.model.toggleSettledAgents(link.recordID, link.workflow)
				return true
			}
			return r.inspectAgent(r.model, tabViewTarget(r.visibleTab()), link)
		}
	}
	return false
}

// remoteAgentRoster is a root tab's children, as their rows last said. It is
// owned by the event loop; a refresh runs in the background and posts.
type remoteAgentRoster struct {
	Since     uint64
	Rows      map[control.ID]control.Row
	Order     []control.ID
	Loading   bool
	RefreshAt time.Time
	// Finals are the children that ended, whose final row was read.
	Finals map[control.ID]bool
}

// remoteRosterEvery is how often a root's children are asked after while
// something of them may be moving, and remoteRosterIdle when nothing is.
const (
	remoteRosterEvery = time.Second
	remoteRosterIdle  = 10 * time.Second
)

func (r *remoteAgentRoster) Running() bool {
	for _, row := range r.Rows {
		if row.Running() {
			return true
		}
	}
	return false
}

// remoteRowStatus is a child row's short status as the agents list shows one.
func remoteRowStatus(row control.Row) string {
	switch row.State {
	case control.StateRunning:
		if row.Phase != "" {
			return row.Phase
		}
		return "running"
	case control.StateCancelled:
		return "canceled"
	case "":
		return "starting"
	}
	return row.State
}

func remoteRowGlyph(row control.Row) (glyph, color string) {
	switch row.State {
	case control.StateRunning:
		return "●", "run"
	case control.StateFailed:
		return "✗", "err"
	case control.StateDone:
		return "✓", "ok"
	default:
		return "·", "muted"
	}
}

// refreshRemoteAgents asks the backend for each backend root tab's children,
// as often as they may be moving.
func (r *managedREPL) refreshRemoteAgents() {
	if r.work == nil {
		return
	}
	for _, tab := range r.tabs {
		if tab.state == nil || tab.state.Remote == nil || r.rootTab(tab) != tab {
			continue
		}
		roster := tab.remoteAgents
		if roster == nil {
			roster = &remoteAgentRoster{Rows: map[control.ID]control.Row{}, Finals: map[control.ID]bool{}}
			tab.remoteAgents = roster
		}
		if roster.Loading || time.Now().Before(roster.RefreshAt) || tab.state.Remote.Pending() {
			continue
		}
		tab.model.mu.Lock()
		busy := tab.model.busy
		tab.model.mu.Unlock()
		if i := r.workspace().inspector; i.open && i.target.kind == agentsViewKind {
			busy = true
		}
		busy = busy || roster.Running()
		every := remoteRosterIdle
		if busy {
			every = remoteRosterEvery
		}
		roster.Loading = true
		roster.RefreshAt = time.Now().Add(every)
		state, since := tab.state, roster.Since
		var finals []control.ID
		for _, childID := range roster.Order {
			if row, ok := roster.Rows[childID]; (!ok || row.Running()) && !roster.Finals[childID] {
				finals = append(finals, childID)
			}
		}
		if !r.background(func() {
			rows, over, err := state.Remote.ChildRows(r.work.ctx, since, finals)
			r.postUI(r.work.ctx, func() {
				roster.Loading = false
				if err != nil || !slices.Contains(r.tabs, tab) || tab.state != state {
					return
				}
				roster.Since = rows.Ver
				if len(rows.IDs) > 0 {
					roster.Order = rows.IDs
				}
				for _, row := range rows.Rows {
					roster.Rows[row.ID] = row
				}
				for _, row := range over {
					roster.Rows[row.ID] = row
					roster.Finals[row.ID] = true
				}
			})
		}) {
			roster.Loading = false
		}
	}
}

// stopRemoteAgent stops a backend child's run alone: its parent reads that
// it was stopped, and goes on.
func (r *managedREPL) stopRemoteAgent(target viewTarget) bool {
	root := r.rootTab(r.visibleTab())
	if root == nil || root.state == nil || root.state.Remote == nil || root.remoteAgents == nil {
		return false
	}
	id := target.session.ID
	if _, ok := root.remoteAgents.Rows[id]; !ok || id == "" {
		return false
	}
	remote, model := root.state.Remote, r.model
	r.background(func() {
		err := remote.StopChild(r.work.ctx, id)
		if err != nil {
			model.mu.Lock()
			model.appendNoticeLine("stop agent: " + err.Error())
			model.mu.Unlock()
		}
	})
	return true
}

func (t *gotuiTurnUI) RemoteAgentActivity(callID, session, live string) {
	t.model.mu.Lock()
	defer t.model.mu.Unlock()
	if !t.activeLocked() {
		return
	}
	m := t.model
	record, row := m.toolDisclosureRowForCall(callID)
	if row == nil || row.agent == nil {
		return
	}
	if session != "" {
		row.agent.session = session
	}
	row.agent.live = live
	m.refreshAgentRecord(record)
}
