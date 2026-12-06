package tui

import (
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/backend"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/swarm"
	rw "github.com/mattn/go-runewidth"
)

type agentsInspectorEntry struct {
	target                     sessions.ViewTarget
	label, status              string
	glyph, glyphColor          string
	attention, active, history bool
	// warn colors a live status's trailing clock (see agentPanelStatus).
	warn bool
}

type agentsInspectorState struct {
	order    []string
	entries  map[string]agentsInspectorEntry
	selected string
}

func (r *managedREPL) openAgentsInspector() {
	target := tabViewTarget(r.rootTab(r.visibleTab()))
	target.kind = agentsViewKind
	w := r.workspace()
	// Revisit the list without resetting its scroll or selection state.
	saved := *w.viewState(target)
	r.inspect(target)
	*w.viewState(target) = saved
	w.viewState(target).follow = false
	w.inspector.searching = false
}

func (r *managedREPL) returnToAgents(selectedID string) {
	target := tabViewTarget(r.rootTab(r.visibleTab()))
	target.kind = agentsViewKind
	w := r.workspace()
	saved := *w.viewState(target)
	r.inspect(target)
	*w.viewState(target) = saved
	state := w.viewState(target)
	state.follow = false
	w.inspector.searching = false
	if selectedID != "" {
		if state.agents == nil {
			state.agents = &agentsInspectorState{}
		}
		state.agents.selected = selectedID
	}
}

// Read only cached coordination and tab display state. The existing swarm
// poller refreshes it without acquiring leases or starting child runtimes.
func (r *managedREPL) agentsInspectorEntries() map[string]agentsInspectorEntry {
	root := r.rootTab(r.visibleTab())
	entries := map[string]agentsInspectorEntry{}
	root.model.mu.Lock()
	approvals := map[string]bool{}
	if a := root.model.approval; a != nil {
		approvals[a.requester] = true
	}
	for _, a := range root.model.approvalQueue {
		approvals[a.requester] = true
	}
	type transcriptAgent struct {
		id    string
		entry agentsInspectorEntry
	}
	var transcriptAgents []transcriptAgent
	for _, record := range root.model.toolDisclosures.all() {
		for _, row := range record.rows {
			if row.agent == nil || row.agent.session == "" {
				continue
			}
			a := row.agent
			id := a.viewID
			if id == "" {
				id = "name:" + a.session
			}
			glyph, glyphColor := agentPanelGlyph(a.state, a.approval)
			status := agentShortPresentationStatus(a.state, a.approval)
			attention := a.state.Attention || a.approval
			active := a.state.Busy
			transcriptAgents = append(transcriptAgents, transcriptAgent{
				id: id,
				entry: agentsInspectorEntry{
					target:     sessions.ViewTarget{ID: a.viewID, Name: a.session, Parent: root.name, SpawnCallID: row.callID},
					label:      a.label,
					status:     status,
					glyph:      glyph,
					glyphColor: glyphColor,
					attention:  attention,
					active:     active,
					history:    !attention && !active && !a.state.Delivering,
				},
			})
		}
	}
	root.model.mu.Unlock()
	now := time.Now()
	if snapshot := root.swarmSnapshot; snapshot != nil {
		for id, member := range snapshot.Members {
			p := swarm.MemberState(snapshot, member)
			attention := p.Attention || approvals[id]
			status, warn := agentPanelStatus(snapshot, member, p, root.swarmActivities[id], approvals[id], now)
			glyph, glyphColor := agentPanelGlyph(p, approvals[id])
			entries[id] = agentsInspectorEntry{
				target:     sessions.ViewTarget{ID: id, Name: member.Name},
				label:      engine.SwarmMemberLabel(snapshot, member),
				status:     status,
				glyph:      glyph,
				glyphColor: glyphColor,
				warn:       warn,
				attention:  attention,
				active:     p.Busy,
				history:    !attention && !p.Busy && !p.Delivering,
			}
		}
	}
	// A backend's children, as their rows say.
	for id, entry := range remoteAgentEntries(root) {
		if _, ok := entries[id]; !ok {
			entries[id] = entry
		}
	}
	// Legacy child tabs can exist without a swarm member record.
	for _, tab := range r.tabs {
		if tab == root || r.rootTab(tab) != root {
			continue
		}
		id := tab.viewID()
		if id == "" {
			id = "name:" + tab.name
		}
		if snapshot := root.swarmSnapshot; snapshot != nil && snapshot.Members[id] != nil {
			continue // Swarm state owns this member's status.
		}
		tab.model.mu.Lock()
		rawStatus := modelTabActivity(tab.model)
		label := tab.model.status.displayLabel()
		outcome := tab.model.lastOutcome
		tab.model.mu.Unlock()
		if label == "" {
			label = tab.name
		}
		attention := rawStatus == "approval needed"
		active := tabActivityBusy(rawStatus)
		glyph, glyphColor, status := legacyAgentPresentation(rawStatus, outcome, attention, active)
		entries[id] = agentsInspectorEntry{
			target:     tabViewTarget(tab).session,
			label:      label,
			status:     status,
			glyph:      glyph,
			glyphColor: glyphColor,
			attention:  attention,
			active:     active,
			history:    !attention && !active,
		}
	}
	// Saved/legacy agents linked in the root transcript when no swarm snapshot
	// owns them.
	for _, item := range transcriptAgents {
		if _, ok := entries[item.id]; ok {
			continue
		}
		if item.entry.target.Name != "" {
			if _, ok := entries["name:"+item.entry.target.Name]; ok {
				continue
			}
		}
		entries[item.id] = item.entry
	}
	return entries
}

func legacyAgentPresentation(rawStatus string, outcome turnfmt.Outcome, attention, active bool) (glyph, glyphColor, status string) {
	switch {
	case attention:
		return "!", "active", "approval"
	case active:
		return "●", "run", "running"
	case outcome == turnfmt.OutcomeFailed || rawStatus == "failed":
		return "✗", "err", "failed"
	case outcome == turnfmt.OutcomeDone || rawStatus == "done":
		return "✓", "ok", "done"
	case outcome == turnfmt.OutcomeCanceled:
		return "·", "muted", "canceled"
	case rawStatus == "incomplete":
		return "·", "muted", "paused"
	case rawStatus != "":
		return "·", "muted", rawStatus
	default:
		return "·", "muted", "idle"
	}
}

// agentsHeaderCounts summarizes the Agents list for its 1-line header.
func agentsHeaderCounts(entries map[string]agentsInspectorEntry) (approvals, running, failed, done, other int) {
	for _, e := range entries {
		switch {
		case e.status == "approval":
			approvals++
		case e.active:
			running++
		case e.status == "failed" || e.glyph == "✗":
			failed++
		case e.status == "done" || e.glyph == "✓":
			done++
		default:
			other++
		}
	}
	return approvals, running, failed, done, other
}

func (r *managedREPL) refreshAgentsInspector(geometry viewGeometry) {
	width := geometry.width
	w := r.workspace()
	i := &w.inspector
	i.refreshAt = time.Now()
	state := w.viewState(i.target)
	if state.agents == nil {
		state.agents = &agentsInspectorState{}
	}
	list := state.agents
	entries := r.agentsInspectorEntries()
	order := make([]string, 0, len(entries))
	seen := map[string]bool{}
	for _, id := range list.order {
		if _, ok := entries[id]; ok {
			order = append(order, id)
			seen[id] = true
		}
	}
	var added []string
	for id := range entries {
		if !seen[id] {
			added = append(added, id)
		}
	}
	priority := func(id string) int {
		e := entries[id]
		if e.attention {
			return 0
		}
		if e.active {
			return 1
		}
		if !e.history {
			return 2
		}
		return 3
	}
	slices.SortFunc(added, func(a, b string) int {
		if priority(a) != priority(b) {
			return priority(a) - priority(b)
		}
		if n := strings.Compare(entries[a].label, entries[b].label); n != 0 {
			return n
		}
		return strings.Compare(a, b)
	})
	order = append(order, added...)
	list.order, list.entries = order, entries
	if _, exists := entries[list.selected]; !exists {
		list.selected = ""
	}
	var rows, actions []string
	appendEntry := func(id string) {
		e := entries[id]
		rows = append(rows, formatAgentListRow(e, list.selected == id, width))
		actions = append(actions, "agents-open:"+id)
	}
	for _, id := range order {
		if !entries[id].history {
			appendEntry(id)
		}
	}
	for _, id := range order {
		if entries[id].history {
			appendEntry(id)
		}
	}
	if len(rows) == 0 {
		text := "No agents yet"
		root := r.rootTab(r.visibleTab())
		if root.swarmLoading {
			text = "Loading agents…"
		}
		rows = append(rows, "  "+style.Styled(text, "muted", ""))
		actions = append(actions, "")
	}
	body := strings.Join(rows, "\n")
	if i.current != nil && i.current.revision == body && i.current.geometry == geometry && slices.Equal(i.current.agentsActions, actions) {
		return
	}
	model := newReplModel()
	model.appendLine(body)
	model.transcriptRows(width)
	i.current = &viewInstance{target: i.target, model: model, revision: body, geometry: geometry, agentsActions: actions}
	state.follow = false
	state.lastRows = len(rows)
}

func formatAgentListRow(e agentsInspectorEntry, selected bool, width int) string {
	prefix := "  "
	if selected {
		prefix = style.Styled("› ", "accent", "")
	}
	glyph := e.glyph
	if glyph == "" {
		glyph = "·"
	}
	glyphColor := e.glyphColor
	if glyphColor == "" {
		glyphColor = "muted"
	}
	labelColor := "code"
	if e.history {
		labelColor = "muted"
	}
	statusColor := "muted"
	if e.attention {
		statusColor = "active"
	}
	cleanLabel := strings.Join(strings.Fields(e.label), " ")
	avail := max(0, width-4)
	if e.status == "" || avail < 6 {
		label := rw.Truncate(cleanLabel, max(1, avail), "…")
		return prefix + style.Styled(glyph, glyphColor, "") + " " + style.Styled(label, labelColor, "")
	}
	statusCap := min(28, max(1, (avail-2)/2))
	status := rw.Truncate(e.status, statusCap, "…")
	statusW := rw.StringWidth(status)
	nameRoom := max(1, avail-statusW-2)
	label := rw.Truncate(cleanLabel, nameRoom, "…")
	labelW := rw.StringWidth(label)
	gap := max(1, avail-labelW-statusW)
	return prefix +
		style.Styled(glyph, glyphColor, "") + " " +
		style.Styled(label, labelColor, "") +
		strings.Repeat(" ", gap) +
		panelStatusMarkup(status, statusColor, e.warn && status == e.status)
}

func (r *managedREPL) agentsInspectorAction(action string) bool {
	i := &r.workspace().inspector
	if i.target.kind != agentsViewKind {
		return false
	}
	state := r.workspace().viewState(i.target)
	if state.agents == nil {
		return false
	}
	list := state.agents
	if !strings.HasPrefix(action, "agents-open:") {
		return false
	}
	id := strings.TrimPrefix(action, "agents-open:")
	entry, ok := list.entries[id]
	if !ok {
		return true
	}
	list.selected = id
	target := viewTarget{session: entry.target}
	r.inspect(target)
	return true
}

func (r *managedREPL) navigateAgentsInspector(key string) bool {
	switch key {
	case "<Left>":
		r.inspectorAction("parent")
		return true
	case "<Up>", "<Down>", "<Home>", "<End>", "<PageUp>", "<PageDown>", "<Enter>", "<Right>":
	default:
		return false
	}
	w := r.workspace()
	i := &w.inspector
	state := w.viewState(i.target)
	if i.current == nil || state.agents == nil {
		return true
	}
	list := state.agents
	actions := i.current.agentsActions
	if len(actions) == 0 {
		return true
	}
	var starts []int
	for n, action := range actions {
		if action != "" {
			starts = append(starts, n)
		}
	}
	if len(starts) == 0 {
		return true
	}
	selectedAction := "agents-open:" + list.selected
	pos := slices.IndexFunc(starts, func(n int) bool { return actions[n] == selectedAction })
	if pos < 0 {
		pos = 0
		if key == "<Down>" {
			pos = -1
		}
	}
	height := max(1, r.surface.bodyHeight())
	switch key {
	case "<Up>":
		pos--
	case "<Down>":
		pos++
	case "<Home>":
		pos = 0
	case "<End>":
		pos = len(starts) - 1
	case "<PageUp>":
		pos -= max(1, height/2)
	case "<PageDown>":
		pos += max(1, height/2)
	case "<Enter>", "<Right>":
		return r.agentsInspectorAction(actions[starts[max(0, pos)]])
	default:
		return false
	}
	pos = max(0, min(pos, len(starts)-1))
	row := starts[pos]
	list.selected = strings.TrimPrefix(actions[row], "agents-open:")
	state.follow = false
	if row < state.top {
		state.top = row
	}
	if row >= state.top+height {
		state.top = row - height + 1
	}
	return true
}

func agentsHeaderSummary(entries map[string]agentsInspectorEntry) (parts []struct{ text, color string }) {
	approvals, running, failed, done, other := agentsHeaderCounts(entries)
	if approvals > 0 {
		label := "1 approval"
		if approvals > 1 {
			label = fmt.Sprintf("%d approvals", approvals)
		}
		parts = append(parts, struct{ text, color string }{label, "active"})
	}
	if running > 0 {
		parts = append(parts, struct{ text, color string }{fmt.Sprintf("%d running", running), "muted"})
	}
	if failed > 0 {
		parts = append(parts, struct{ text, color string }{fmt.Sprintf("%d failed", failed), "muted"})
	}
	if done > 0 {
		parts = append(parts, struct{ text, color string }{fmt.Sprintf("%d done", done), "muted"})
	}
	if other > 0 && approvals == 0 && running == 0 && failed == 0 && done == 0 {
		parts = append(parts, struct{ text, color string }{fmt.Sprintf("%d idle", other), "muted"})
	}
	return parts
}

// remoteAgentEntries are the Agents inspector's rows of a backend root's
// children.
func remoteAgentEntries(root *replTab) map[string]agentsInspectorEntry {
	entries := map[string]agentsInspectorEntry{}
	if root == nil || root.remoteAgents == nil {
		return entries
	}
	for id, row := range root.remoteAgents.Rows {
		label := row.Label
		if label == "" {
			label = "agent " + id[:min(8, len(id))]
		}
		active := row.Running()
		glyph, glyphColor := backend.RemoteRowGlyph(row)
		entries[id] = agentsInspectorEntry{
			target:     sessions.ViewTarget{ID: id},
			label:      label,
			status:     backend.RemoteRowStatus(row),
			glyph:      glyph,
			glyphColor: glyphColor,
			active:     active,
			history:    !active,
		}
	}
	return entries
}

func (r *managedREPL) inspectLaunchedAgent(parent viewTarget, callID string) {
	if r.state == nil {
		return
	}
	store := r.state.SessionStore
	owner, generation, scope := r.visibleTab(), r.workspace().inspector.generation, r.viewScope()
	r.background(func() {
		reader, ok := store.(sessions.ViewStore)
		if !ok {
			return
		}
		parentInfo, err := reader.ReadView(r.work.ctx, parent.session, "")
		var info *sessions.SessionView
		if err == nil {
			info, err = reader.ReadView(r.work.ctx, sessions.ViewTarget{Parent: parentInfo.Metadata.Name, SpawnCallID: callID}, "")
			// Name resolution can race a rename/deletion. A successful child
			// lookup must still belong to the exact parent we inspected.
			if err == nil && info.ParentID != parentInfo.ID {
				err = sessions.ErrSessionNotFound
			}
		}
		r.postUI(r.work.ctx, func() {
			scope(func() {
				if r.visibleTab() != owner || r.workspace().inspector.generation != generation {
					return
				}
				r.model.mu.Lock()
				defer r.model.mu.Unlock()
				if err != nil {
					r.model.appendErrorLine("agent: " + err.Error())
					return
				}
				r.inspect(viewTarget{session: sessions.ViewTarget{ID: info.ID, Name: info.Metadata.Name}})
			})
		})
	})
}

// heldElsewhere reports whether the inspected saved session is leased by
// another polly: its view says it is in use, no tab here owns it, and it
// is not a member of this workspace's swarm. Such a view is read-only until
// the lease ends; the periodic re-read keeps the answer fresh.
func (r *managedREPL) heldElsewhere(target viewTarget) bool {
	v := r.workspace().inspector.current
	if v == nil || v.info == nil || !v.info.InUse || target.kind != conversationViewKind {
		return false
	}
	return r.inspectionTab(target) == nil && r.inspectedSwarm(target) == nil
}

func (r *managedREPL) stopInspectedAgent(target viewTarget) {
	if r.stopRemoteAgent(target) {
		return
	}
	if runtime := r.inspectedSwarm(target); runtime != nil {
		model := r.model
		r.background(func() {
			err := runtime.StopMember(r.work.ctx, target.session.ID)
			model.mu.Lock()
			defer model.mu.Unlock()
			if err != nil {
				model.appendNoticeLine(err.Error())
			}
		})
		return
	}
	tab := r.inspectionTab(target)
	if tab == nil || tab == r.visibleTab() {
		return
	}
	m := tab.model
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.busy || m.canceling {
		return
	}
	m.canceling = true
	m.finishAssistantBlock("")
	r.cancelTurn(tab)
	r.armCancelDetach(tab)
	m.denyApprovalLocked()
}

func (r *managedREPL) resumeInspectedAgent(target viewTarget) {
	if runtime := r.inspectedSwarm(target); runtime != nil {
		model := r.model
		if err := commands.WritablePlanAction(r.state.SessionContext(), r.state); err != nil {
			model.appendNoticeLine(err.Error())
			return
		}
		r.backgroundPlanWork(r.state, func() {
			if err := runtime.Resume(r.work.ctx, target.session.ID, 0); err != nil {
				model.mu.Lock()
				model.appendNoticeLine(err.Error())
				model.mu.Unlock()
			}
		})
	}
}

func (r *managedREPL) inspectedSwarm(target viewTarget) *swarm.Runtime {
	if r.state == nil || r.state.Swarm == nil {
		return nil
	}
	v := r.workspace().inspector.current
	if v == nil || v.info == nil || v.info.Metadata == nil || v.info.ID != target.session.ID || v.info.Metadata.SwarmID != r.state.Swarm.ID {
		return nil
	}
	return r.state.Swarm
}

func (r *managedREPL) reviewAgentApproval(target viewTarget) {
	owner, scope, pane := r.visibleTab(), r.viewScope(), r.scoped != nil || r.viewDetached
	r.workspaceActions = append(r.workspaceActions, func() {
		if r.visibleTab() == owner {
			hosted := false
			scope(func() { hosted = r.openAgentApproval(target) })
			if pane && !hosted {
				// The choices open on polly's own screen, which is in another tab.
				r.comeForward()
			}
		}
	})
}

func (r *managedREPL) openAgentApproval(target viewTarget) bool {
	scope := r.viewScope()
	tab := r.inspectionTab(target)
	member := r.inspectedSwarm(target) != nil
	if member {
		tab = r.visibleTab()
	}
	if tab == nil {
		r.model.mu.Lock()
		r.model.appendNoticeLine("No approval pending for this agent")
		r.model.mu.Unlock()
		return false
	}
	m := tab.model
	m.mu.Lock()
	request := m.approval
	if member {
		request = m.memberApproval(target.session.ID)
	}
	if request == nil {
		m.mu.Unlock()
		return false
	}
	index := request.index
	call := request.calls[index]
	remaining := len(request.calls) - index
	m.mu.Unlock()
	r.model.mu.Lock()
	defer r.model.mu.Unlock()
	// The call itself sits above the choices, so nothing needs a "view" step.
	const width = 88
	items := []replModalItem{{label: "Deny", value: "n"}, {label: "Allow this call", value: "y"}}
	if remaining > 1 {
		items = append(items, replModalItem{label: "Allow remaining calls in this batch", value: "a"})
	}
	body := approvalCallBlock(call, strings.Split(turnui.ExpandToolCall(call), "\n"), width-4, approvalPromptMaxRows)
	dialog := &replModal{
		title: fmt.Sprintf("Approval · %s · %s", target.session.Name, call.Name), width: width,
		body:  body,
		items: items,
		onSubmit: func(answer string) {
			r.workspaceActions = append(r.workspaceActions, func() {
				m.mu.Lock()
				if m.hasApprovalRequest(request) && request.index == index {
					m.answerApprovalRequest(request, answer[0])
				}
				more := m.hasApprovalRequest(request)
				m.mu.Unlock()
				if more {
					r.model.mu.Lock()
					scope(func() { r.reviewAgentApproval(target) })
					r.model.mu.Unlock()
				}
			})
		},
	}
	if r.openDialogPanel(floatApproval, dialog, dialogLabelFor(floatApproval, dialog), dynamicApprovalWant(len(body), len(items))) {
		return true
	}
	r.openModal(dialog)
	return false
}
