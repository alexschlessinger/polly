package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sessiontree"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/swarm"
	rw "github.com/mattn/go-runewidth"
	ui "github.com/metaspartan/gotui/v5"
)

// sessionsPickerRelist is how often the open picker re-reads the store, for
// ages, message counts, agents spawned since it opened, and sessions that
// finished elsewhere. Everything the tabs here know refreshes every paint.
const sessionsPickerRelist = 2 * time.Second

// sessionsPicker is the Sessions modal's model while it is open. The rows
// keep the order chosen when it opened, so nothing moves under the cursor;
// what each row says is refreshed in place.
type sessionsPicker struct {
	current    string // Stable ID of the workspace that opened the picker.
	modal      *replModal
	rows       []sessionsPickerRow
	infos      map[string]sessions.SessionSummary // keyed by stable ID
	listedAt   time.Time
	listing    bool
	flashID    string
	flashUntil time.Time
	width      int
	external   bool
}

func (p *sessionsPicker) needsTick(now time.Time) bool {
	if p == nil {
		return false
	}
	if !p.flashUntil.IsZero() && now.Before(p.flashUntil) {
		return true
	}
	return !p.listing && now.Sub(p.listedAt) >= sessionsPickerRelist
}

type sessionsPickerRow struct {
	id    string
	depth int
}

func (p *sessionsPicker) named(name string) (sessions.SessionSummary, bool) {
	for _, info := range p.infos {
		if info.Metadata.Name == name {
			return info, true
		}
	}
	return sessions.SessionSummary{}, false
}

func (r *managedREPL) summaryTab(info sessions.SessionSummary) int {
	for i, tab := range r.tabs {
		if info.ID != "" && tab.viewID() == info.ID || info.ID == "" && tab.name == info.Metadata.Name {
			return i
		}
	}
	return -1
}

func (r *managedREPL) sessionLocked(info sessions.SessionSummary) bool {
	if !info.InUse {
		return false
	}
	if index := r.summaryTab(info); index >= 0 {
		tab := r.tabs[index]
		return tab.state == nil || tab.state.session == nil || tab.state.session.Context().Err() != nil
	}
	return true
}

// openSessionsPicker lets the user pick a session: from the pane host's own
// list where there is one (see repl_pane_pick.go), unless Sessions is already
// open as a panel or kept docked by the user, and from the Sessions panel or
// modal otherwise. Caller holds the visible model's lock.
func (r *managedREPL) openSessionsPicker() {
	if r.panes.floatOf(floatSessions) != nil || r.panes.docks[floatSessions] {
		r.openSessionsPickerSelected("")
		return
	}
	if !r.pickSessionInHost() {
		r.openSessionsPickerSelected("")
	}
}

// listSessions reads every session this polly can reach: the open workspaces
// first, in tab order, then saved root sessions, newest first. It reports
// false, having said why, when there is nothing to pick from. Caller holds
// the visible model's lock.
func (r *managedREPL) listSessions() (*sessionsPicker, bool) {
	if r.state == nil || r.state.sessionStore == nil {
		r.model.appendNoticeLine("Session picker unavailable")
		return nil, false
	}
	summaries, err := r.state.sessionStore.ListSummaries(r.work.ctx)
	if err != nil {
		r.model.appendNoticeLine("Session picker unavailable · " + err.Error())
		return nil, false
	}
	p := &sessionsPicker{current: r.visibleTab().viewID(), infos: make(map[string]sessions.SessionSummary), listedAt: time.Now()}
	infos := make([]sessions.SessionSummary, 0, len(summaries))
	for _, summary := range summaries {
		if summary.Metadata != nil {
			infos = append(infos, summary)
			p.infos[summary.ID] = summary
		}
	}
	// Agents nest under the session that spawned them, collapsed until the
	// parent is expanded with Right, so a fan-out never buries the list.
	metas := make([]*sessions.Metadata, len(infos))
	for i, summary := range infos {
		meta := *summary.Metadata
		if parent, ok := p.infos[summary.ParentID]; !ok || parent.Metadata.Name != meta.Parent {
			meta.Parent = ""
		}
		metas[i] = &meta
	}
	workspaces := r.workspaceTabs()
	workspaceIndex := func(node sessiontree.Node) (int, bool) {
		for n, workspace := range workspaces {
			if workspace.viewID() == infos[node.Index].ID {
				return n, true
			}
		}
		return 0, false
	}
	priority := func(node sessiontree.Node) int {
		info := infos[node.Index]
		p, approval, owned := r.swarmListing(info.ID, info.Metadata.SwarmID)
		active := p.Busy
		if !owned {
			if tab := r.summaryTab(info); tab >= 0 {
				status := r.peekTabActivity(r.tabs[tab])
				approval = status == "approval needed"
				active = tabActivityBusy(status)
			}
		}
		if approval || owned && p.Attention {
			return 0
		}
		if active {
			return 1
		}
		return 2
	}
	for _, node := range sessiontree.OrderGroups(sessiontree.Build(metas), workspaceIndex, priority) {
		p.rows = append(p.rows, sessionsPickerRow{id: infos[node.Index].ID, depth: node.Depth})
	}
	if len(p.rows) == 0 {
		r.model.appendNoticeLine("No saved sessions")
		return nil, false
	}
	return p, true
}

// openSessionsPickerSelected opens the Sessions panel or modal on what
// listSessions lists, with preferred selected, or the visible session when it
// names none. Caller holds the visible model's lock.
func (r *managedREPL) openSessionsPickerSelected(preferred string) {
	if preferred == "" {
		if pane := r.panes.floatOf(floatSessions); pane != nil && pane.panel != nil && pane.panel.modal.sessions != nil {
			if pane.own {
				r.giveKeys(pane)
			} else if !pane.popup && pane.blockID != "" {
				r.focusHostPane(pane.blockID)
			}
			return
		}
	}
	p, ok := r.listSessions()
	if !ok {
		return
	}
	target := r.visibleTab().name
	if preferred != "" {
		target = preferred
		if info, ok := p.infos[preferred]; ok {
			target = info.Metadata.Name
		}
	}
	var m *replModal
	m = &replModal{
		title:         "Sessions",
		hideHelp:      true,
		sessions:      p,
		noReturnFocus: true,
		canSubmit: func(name string) bool {
			info, ok := p.named(name)
			if ok && r.sessionLocked(info) {
				// Another polly has it. Under a pane host that polly's tab
				// comes to the front; otherwise the row says no.
				refuse := func() {
					p.flashID, p.flashUntil = info.ID, time.Now().Add(350*time.Millisecond)
					r.refreshSessionsPickerItems(p, p.modal, info.ID)
				}
				if !r.jumpToHolder(sessions.ViewTarget{ID: info.ID, Name: info.Metadata.Name}, func(jumped bool) {
					r.model.mu.Lock()
					defer r.model.mu.Unlock()
					if r.sessionsPicker != p || !r.modalActive(p.modal) {
						return
					}
					if jumped {
						if pane := r.hostedDialogPane(p.modal); pane == nil || !pane.docked {
							r.closeDialog(p.modal, false)
						}
					} else {
						refuse()
					}
				}) {
					refuse()
				}
				return false
			}
			return true
		},
		onSubmit: func(name string) {
			info, ok := p.named(name)
			if !ok {
				return
			}
			pane := r.hostedDialogPane(m)
			returnFocus := func() {
				if pane != nil && pane.own {
					r.yieldPanelKeys()
				} else if (pane != nil && !pane.popup) || (pane == nil && p.external) {
					r.focusHostPane(r.panes.block)
				}
			}
			if info.ID == p.current {
				returnFocus()
				return
			}
			if r.sessionLocked(info) {
				r.model.appendErrorLine(name + " is open in another polly")
				return
			}
			inProcess := r.summaryTab(info) >= 0 || r.panes.opener == nil || r.panes.tabless
			r.requestOpenTargetLocked(sessions.ViewTarget{ID: info.ID, Name: info.Metadata.Name})
			if inProcess {
				returnFocus()
			}
		},
		onEditTitle: func(name string) {
			if info, ok := p.named(name); ok {
				r.openSessionTitleInput(info)
			}
		},
	}
	r.sessionsPicker = p
	p.modal = m
	m.refresh = func() { r.refreshSessionsPicker(p, m) }
	m.items = r.sessionsPickerItems(p)
	m.width = sessionsPickerModalWidth
	for i, item := range m.filteredItems() {
		if item.value == target {
			m.selected = i
			break
		}
	}
	if pane := r.panes.floatOf(floatSessions); pane != nil {
		if pane.own {
			r.openOwnSessionsSidebar(m)
			return
		}
		if pane.docked {
			m.width = sessionsDockWant.columns
		}
		r.swapDialogModal(pane, m)
		return
	}
	if r.panes.docks[floatSessions] {
		m.width = sessionsDockWant.columns
		if !r.openDialogPanel(floatSessions, m, panelSpecs[floatSessions].label, sessionsDockWant) {
			if !r.openOwnSessionsSidebar(m) {
				m.width = sessionsPickerModalWidth
				r.openModal(m)
			}
		}
		return
	}
	if !r.openDialogPanel(floatSessions, m, panelSpecs[floatSessions].label, dynamicSessionsWant(len(m.items))) {
		r.openModal(m)
	}
}

// refreshSessionsPicker brings the open picker up to date before a paint:
// the rows are rebuilt from the tabs here, and every sessionsPickerRelist
// the store is read again off the event loop. The selection stays on the
// row it was on. Runs on the event loop with the visible model's lock held.
func (r *managedREPL) refreshSessionsPicker(p *sessionsPicker, m *replModal) {
	if !p.listing && time.Since(p.listedAt) >= sessionsPickerRelist && r.state != nil && r.state.sessionStore != nil {
		p.listing = true
		store := r.state.sessionStore
		if !r.background(func() {
			summaries, err := store.ListSummaries(r.work.ctx)
			r.postUI(context.Background(), func() {
				r.model.mu.Lock()
				defer r.model.mu.Unlock()
				p.listing = false
				p.listedAt = time.Now()
				if err == nil && r.modalActive(m) {
					selected := pickerSelection(m)
					p.merge(summaries, m.expanded)
					r.refreshSessionsPickerItems(p, m, selected)
				}
			})
		}) {
			p.listing = false
		}
	}
	r.refreshSessionsPickerItems(p, m, pickerSelection(m))
}

func pickerSelection(m *replModal) string {
	items := m.filteredItems()
	if len(items) == 0 {
		return ""
	}
	return items[max(0, min(m.selected, len(items)-1))].identity
}

func (r *managedREPL) refreshSessionsPickerItems(p *sessionsPicker, m *replModal, selected string) {
	m.items = r.sessionsPickerItems(p)
	if p.width <= 0 {
		m.width = sessionsPickerModalWidth
	}
	items := m.filteredItems()
	m.selected = max(0, min(m.selected, len(items)-1))
	for i, item := range items {
		if item.identity == selected {
			m.selected = i
			break
		}
	}
}

// Keep surviving identities in their previous order, but rebuild ancestry
// from ParentID. A newly listed child can precede its parent in the store;
// a renamed or deleted parent must never attach it to a reused handle.
func (p *sessionsPicker) merge(summaries []sessions.SessionSummary, expanded map[string]bool) {
	next := make(map[string]sessions.SessionSummary, len(summaries))
	for _, info := range summaries {
		if info.Metadata == nil {
			continue
		}
		if old, ok := p.infos[info.ID]; ok && old.Metadata.Name != info.Metadata.Name && expanded[old.Metadata.Name] {
			delete(expanded, old.Metadata.Name)
			expanded[info.Metadata.Name] = true
		}
		next[info.ID] = info
	}
	order, seen := []string{}, map[string]bool{}
	for _, row := range p.rows {
		if _, ok := next[row.id]; ok {
			order = append(order, row.id)
			seen[row.id] = true
		}
	}
	for _, info := range summaries {
		if info.Metadata != nil && !seen[info.ID] {
			order = append(order, info.ID)
			seen[info.ID] = true
		}
	}
	children := map[string][]string{}
	roots := []string{}
	for _, id := range order {
		parent := next[id].ParentID
		if _, ok := next[parent]; ok && parent != id {
			children[parent] = append(children[parent], id)
		} else {
			roots = append(roots, id)
		}
	}
	p.infos, p.rows = next, nil
	placed := map[string]bool{}
	var walk func(string, int)
	walk = func(id string, depth int) {
		if placed[id] {
			return
		}
		placed[id] = true
		p.rows = append(p.rows, sessionsPickerRow{id: id, depth: depth})
		for _, child := range children[id] {
			walk(child, depth+1)
		}
	}
	for _, id := range roots {
		walk(id, 0)
	}
	for _, id := range order {
		walk(id, 0)
	}
}

const sessionsPickerModalWidth = 96

// sessionsPickerItems renders the picker's rows as they stand now: name,
// age, and message count. Only root sessions appear; the current one is highlighted.
// Caller holds the visible model's lock.
func (r *managedREPL) sessionsPickerItems(p *sessionsPicker) []replModalItem {
	lengthWidth := 0
	for _, row := range p.rows {
		summary := p.infos[row.id]
		if summary.ParentID != "" || summary.Metadata.Parent != "" {
			continue
		}
		lengthWidth = max(lengthWidth, rw.StringWidth(formatSessionMessageCount(summary.MessageCount)))
	}
	// Reserve borders, selection marker, trailing padding, column gaps, and age.
	width := p.width
	if width <= 0 {
		terminalWidth, _ := ui.TerminalDimensions()
		width = sessionsPickerModalWidth
		if terminalWidth > 0 {
			width = modalWidthForTerminal(terminalWidth, width)
		}
	}
	nameWidth := max(1, width-5-4-4-lengthWidth)
	items := make([]replModalItem, 0, len(p.rows))
	for _, row := range p.rows {
		summary := p.infos[row.id]
		info := summary.Metadata
		if summary.ParentID != "" || info.Parent != "" {
			continue
		}
		tabIndex := r.summaryTab(summary)
		locked := r.sessionLocked(summary)
		name := sessiontree.Name(info, row.depth)
		if locked {
			name = "× " + name
		}
		name = style.Truncate(name, nameWidth)
		age := formatCompactDuration(time.Since(info.LastUsed))
		length := formatSessionMessageCount(summary.MessageCount)
		nameColumn := name + strings.Repeat(" ", max(0, nameWidth-rw.StringWidth(name)))
		ageColumn := fmt.Sprintf("%4s", age)
		lengthColumn := fmt.Sprintf("%*s", lengthWidth, length)
		label := nameColumn + "  " + ageColumn + "  " + lengthColumn
		color, modifier := "muted", ""
		switch {
		case locked:
			if p.flashID == summary.ID && time.Now().Before(p.flashUntil) {
				color = "active"
			}
		case tabIndex >= 0:
			color, modifier = "code", "bold"
		}
		nameColor := color
		if summary.ID == p.current && !locked {
			nameColor = "accent"
		}
		metadata := "  " + style.Styled(ageColumn, color, "") + "  " + style.Styled(lengthColumn, color, "")
		display := style.Styled(style.Escape(nameColumn), nameColor, modifier) + metadata
		selectedDisplay := style.Styled(style.Escape(nameColumn), nameColor, "bold") + metadata
		item := replModalItem{
			label: label, value: info.Name, identity: summary.ID, display: display, selectedDisplay: selectedDisplay,
			searchText: info.Title + " " + info.Name + " " + info.Description,
		}
		items = append(items, item)
	}
	return items
}

// agentsSummary counts what a workspace's agents here are doing, for the
// row that lists them: "1 running", "2 need approval", "1 needs decision".
func (r *managedREPL) agentsSummary(name string) string {
	tab := r.tabIndexOf(name)
	if tab < 0 {
		return ""
	}
	running, approvals, decisions, _ := r.agentCountsFor(r.tabs[tab])
	var parts []string
	if approvals > 0 {
		parts = append(parts, needsLabel(approvals, "approval"))
	}
	if decisions > 0 {
		parts = append(parts, needsLabel(decisions, "decision"))
	}
	if running > 0 {
		parts = append(parts, fmt.Sprintf("%d running", running))
	}
	return strings.Join(parts, " · ")
}

// needsLabel reads "1 needs decision" or "3 need approval".
func needsLabel(n int, noun string) string {
	if n == 1 {
		return "1 needs " + noun
	}
	return fmt.Sprintf("%d need %s", n, noun)
}

// agentCountsFor sorts every agent of a workspace into one of three counts:
// waiting on an approval, running (a member parked on a message included), or
// finished, its latest run ended however it ended. It also totals the
// decisions the workspace's swarm needs from the parent (over the cached
// snapshot, never a truncated page).
type swarmCountsCache struct {
	snap      *swarm.State
	viewID    string
	running   int
	finished  int
	decisions int
}

// setSwarmSnapshot installs an immutable runtime snapshot on tab and
// precomputes its base member counts once so per-frame agentsStatus avoids
// walking every settled member.
func (tab *replTab) setSwarmSnapshot(s *swarm.State) {
	tab.swarmSnapshot = s
	if s == nil {
		tab.swarmCounts = swarmCountsCache{}
		return
	}
	var running, finished int
	for _, member := range s.Members {
		if member == nil {
			continue
		}
		if swarm.MemberState(s, member).Busy {
			running++
		} else {
			finished++
		}
	}
	viewID := tab.viewID()
	tab.swarmCounts = swarmCountsCache{
		snap:      s,
		viewID:    viewID,
		running:   running,
		finished:  finished,
		decisions: swarm.StatusCounts(s, viewID).NeedsDecision,
	}
}

func (r *managedREPL) agentCountsFor(root *replTab) (running, approvals, decisions, finished int) {
	return r.agentCounts(root, true)
}

func (r *managedREPL) agentCounts(root *replTab, needDecisions bool) (running, approvals, decisions, finished int) {
	if root == nil {
		return
	}
	hasChildTabs := false
	for _, child := range r.tabs {
		if child != root && r.rootTab(child) == root {
			hasChildTabs = true
			break
		}
	}
	if !hasChildTabs && root.swarmSnapshot != nil &&
		root.swarmCounts.snap == root.swarmSnapshot && root.swarmCounts.viewID == root.viewID() {
		running = root.swarmCounts.running
		finished = root.swarmCounts.finished
		if needDecisions {
			decisions = root.swarmCounts.decisions
		}
		if root.model != nil {
			m := root.model
			locked := m == r.model
			if !locked {
				locked = m.mu.TryLock()
				if locked {
					defer m.mu.Unlock()
				}
			}
			if locked && (m.approval != nil || len(m.approvalQueue) > 0) {
				var counted map[string]struct{}
				applyApproval := func(a *approvalState) {
					if a == nil || a.requester == "" {
						return
					}
					member := root.swarmSnapshot.Members[a.requester]
					if member == nil {
						return
					}
					if counted == nil {
						counted = make(map[string]struct{}, 1+len(m.approvalQueue))
					}
					if _, dup := counted[a.requester]; dup {
						return
					}
					counted[a.requester] = struct{}{}
					approvals++
					if swarm.MemberState(root.swarmSnapshot, member).Busy {
						running--
					} else {
						finished--
					}
				}
				applyApproval(m.approval)
				for _, a := range m.approvalQueue {
					applyApproval(a)
				}
			}
		}
		return running, approvals, decisions, finished
	}
	var seen map[string]bool
	if root.swarmSnapshot != nil {
		if needDecisions {
			decisions = swarm.StatusCounts(root.swarmSnapshot, root.viewID()).NeedsDecision
		}
		if hasChildTabs && len(root.swarmSnapshot.Members) > 0 {
			seen = make(map[string]bool, len(root.swarmSnapshot.Members))
		}
		for id, member := range root.swarmSnapshot.Members {
			if member == nil {
				continue
			}
			p := swarm.MemberState(root.swarmSnapshot, member)
			approval := r.memberApprovalForTab(root, id)
			if seen != nil {
				seen[id] = true
			}
			switch {
			case approval:
				approvals++
			case p.Busy:
				running++
			default:
				finished++
			}
		}
	}
	if !hasChildTabs {
		return
	}
	for _, child := range r.tabs {
		if child == root || r.rootTab(child) != root || seen[child.viewID()] {
			continue
		}
		switch r.peekTabActivity(child) {
		case "approval needed":
			approvals++
		case "", "done", "failed", "paused", "incomplete":
			finished++
		default:
			running++
		}
	}
	return
}

func (r *managedREPL) memberApprovalForTab(root *replTab, id string) bool {
	if root == nil || root.model == nil {
		return false
	}
	m := root.model
	if m != r.model {
		if !m.mu.TryLock() {
			return false
		}
		defer m.mu.Unlock()
	}
	return m.memberApproval(id) != nil
}

// swarmListing projects the cached parent-owned runtime and its approval
// queue by stable member ID. Caller holds the visible model's lock.
func (r *managedREPL) swarmListing(id, swarmID string) (p swarm.AgentPresentation, approval, owned bool) {
	if id == "" || swarmID == "" {
		return
	}
	for _, root := range r.tabs {
		if root.viewID() != swarmID || root.swarmSnapshot == nil {
			continue
		}
		member := root.swarmSnapshot.Members[id]
		if member == nil {
			return
		}
		p = swarm.MemberState(root.swarmSnapshot, member)
		approvals := func() bool {
			m := root.model
			if m != r.model {
				if !m.mu.TryLock() {
					return false
				}
				defer m.mu.Unlock()
			}
			return m.memberApproval(id) != nil
		}
		return p, approvals(), true
	}
	return
}

// agentsStatus is the status row's word on the visible workspace's agents,
// shown whenever it has any: "Agents · 1 needs approval · 2 running · 3
// finished", zero counts omitted, and its colored form. Coordination
// decisions stay in the swarm views; a paused parent, the swarm's own
// unfinished business, follows the counts. Empty when there is neither.
// Runs on the event loop with the visible model lock held.
func (r *managedREPL) agentsStatus() (text, styled string) {
	visible := r.visibleTab()
	running, approvals, _, finished := r.agentCounts(visible, false)
	pausedDisplay := ""
	if root := r.rootTab(visible); root != nil {
		if p, ok := r.parentPresentation(root); ok && tabHasSwarm(root) && p.Lifecycle == swarm.LifecyclePaused {
			pausedDisplay = p.Display
		}
	}
	if approvals+running+finished == 0 && pausedDisplay == "" {
		return "", ""
	}
	epoch := style.Epoch()
	c := &r.agentsStatusCache
	if c.valid &&
		c.epoch == epoch &&
		c.running == running &&
		c.approvals == approvals &&
		c.finished == finished &&
		c.pausedDisplay == pausedDisplay {
		return c.text, c.styled
	}
	var rawBuf, renderedBuf [5]string
	raw, rendered := rawBuf[:0], renderedBuf[:0]
	add := func(part, color string) {
		raw = append(raw, part)
		rendered = append(rendered, style.Styled(part, color, ""))
	}
	if approvals+running+finished > 0 {
		add("Agents", "muted")
	}
	if approvals > 0 {
		add(needsLabel(approvals, "approval"), "active")
	}
	if running > 0 {
		add(fmt.Sprintf("%d running", running), "run")
	}
	if finished > 0 {
		add(fmt.Sprintf("%d finished", finished), "muted")
	}
	if pausedDisplay != "" {
		add("swarm "+pausedDisplay, "active")
	}
	const sep = " · "
	text = strings.Join(raw, sep)
	styled = strings.Join(rendered, style.Styled(sep, "muted", ""))
	c.valid = true
	c.epoch = epoch
	c.running = running
	c.approvals = approvals
	c.finished = finished
	c.pausedDisplay = pausedDisplay
	c.text = text
	c.styled = styled
	return text, styled
}
