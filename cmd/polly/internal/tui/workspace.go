package tui

import (
	"cmp"
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/sessiontree"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/swarm"
)

// workspaceTabs lists the workspace roots in tab order: the navigation list
// that shortcuts, the sessions picker, and closing count through. tabs
// remains the execution registry; observing a child adds a tab but never a
// workspace.
func (r *managedREPL) workspaceTabs() []*replTab {
	var workspaces []*replTab
	for _, tab := range r.tabs {
		if tab.workspaceRoot {
			workspaces = append(workspaces, tab)
		}
	}
	return workspaces
}

func (r *managedREPL) rootTab(tab *replTab) *replTab {
	seen := make(map[*replTab]bool)
	for tab != nil && !seen[tab] {
		if tab.detachedWorkspace {
			return tab
		}
		seen[tab] = true
		parent := tab.parent
		if parent == nil && tab.parentName != "" {
			if n := r.tabIndexOf(tab.parentName); n >= 0 {
				parent = r.tabs[n]
			}
		}
		if parent == nil {
			return tab
		}
		tab = parent
	}
	return nil
}

func (r *managedREPL) workspaceShortcut(id string) (int, bool) {
	workspaces := r.workspaceTabs()
	visible := slices.Index(workspaces, r.visibleTab())
	if n, ok := tabShortcut(id, visible, len(workspaces)); ok {
		return r.tabIndexOfModel(workspaces[n].model), true
	}
	return 0, false
}

// parentPresentation is the root's own swarm lifecycle. It is an in-memory
// read over the event-loop-owned snapshot, safe on the paint path and current
// between polls. Tabs without a runtime (read-only roots) report nothing.
func (r *managedREPL) parentPresentation(tab *replTab) (swarm.AgentPresentation, bool) {
	if tab == nil || tab.state == nil || tab.state.Swarm == nil {
		return swarm.AgentPresentation{}, false
	}
	return tab.state.Swarm.ParentState(tab.swarmSnapshot), true
}

// tabHasSwarm reports whether the root ever delegated work. Every root owns
// a runtime, so a parent outcome only means something once a run exists.
func tabHasSwarm(tab *replTab) bool {
	return tab != nil && tab.swarmSnapshot != nil && len(tab.swarmSnapshot.Runs) > 0
}

// parentInformative says whether a parent line adds anything to a listing.
func parentInformative(p swarm.AgentPresentation) bool {
	return p.Detail != "" || p.Lifecycle != swarm.LifecycleIdle
}

// tabActivityBusy reads the tab vocabulary: anything but idle and the settled
// outcomes means a turn is in progress.
func tabActivityBusy(status string) bool {
	return status != "" && status != "done" && status != "failed" && status != "paused" && status != "incomplete"
}

// peekTabActivity reads what a tab's turn is doing without blocking: the
// visible model is already locked by the caller, and another runtime that is
// busy under its own lock reports a generic activity label.
func (r *managedREPL) peekTabActivity(tab *replTab) string {
	if tab.model == r.model {
		return modelTabActivity(tab.model)
	}
	if tab.model.mu.TryLock() {
		defer tab.model.mu.Unlock()
		return modelTabActivity(tab.model)
	}
	return "working"
}

// workspaceActivity describes a workspace for the sessions picker: its own
// turn state, then how many of its agents are running or waiting on an
// approval. Caller holds the visible model's lock.
func (r *managedREPL) workspaceActivity(tab *replTab) string {
	var parts []string
	if activity := r.peekTabActivity(tab); activity != "" {
		parts = append(parts, activity)
	}
	running, approvals, decisions, _ := r.agentCountsFor(tab)
	if running > 0 {
		parts = append(parts, turnfmt.AgentLabel(running)+" running")
	}
	if approvals > 0 {
		parts = append(parts, fmt.Sprintf("%d need approval", approvals))
	}
	if decisions > 0 {
		parts = append(parts, needsLabel(decisions, "decision"))
	}
	return strings.Join(parts, " · ")
}

// hasLiveAgents reports whether any agent of the workspace runs in this polly.
func (r *managedREPL) hasLiveAgents(tab *replTab) bool {
	if tab.state != nil && tab.state.Swarm != nil && tab.state.Swarm.HasActive() {
		return true
	}
	for _, child := range r.tabs {
		if child != tab && r.rootTab(child) == tab {
			return true
		}
	}
	return false
}

// attentionTarget identifies the next actionable item: the agent
// waiting on an approval first; else the first decision the swarm needs,
// as its member or as the swarm inspector section that lists it; else the
// lowest-ID member with open work. Both results empty means no target.
func (r *managedREPL) attentionTarget() (member, section string) {
	owner := r.visibleTab()
	if owner.swarmSnapshot != nil {
		if a := owner.model.approval; a != nil {
			if member := owner.swarmSnapshot.Members[a.requester]; member != nil {
				return member.ID, ""
			}
		}
		for _, a := range owner.model.approvalQueue {
			if member := owner.swarmSnapshot.Members[a.requester]; member != nil {
				return member.ID, ""
			}
		}
	}
	for _, tab := range r.tabs {
		if tab != owner && r.rootTab(tab) == owner && r.peekTabActivity(tab) == "approval needed" {
			return tab.name, ""
		}
	}
	if owner.swarmSnapshot != nil {
		if item, ok := swarm.FirstDecision(owner.swarmSnapshot, owner.viewID()); ok {
			switch item.Kind {
			case swarm.KindMail, swarm.KindTask:
				if owner.swarmSnapshot.Members[item.Member] != nil {
					return item.Member, ""
				}
				return "", "tasks"
			case swarm.KindWorkflow:
				return "", "workflows"
			case swarm.KindIntegration:
				return "", "integrations"
			default:
				return "", "members"
			}
		}
		ids := make([]string, 0, len(owner.swarmSnapshot.Members))
		for id := range owner.swarmSnapshot.Members {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			if swarm.MemberState(owner.swarmSnapshot, owner.swarmSnapshot.Members[id]).Attention {
				return id, ""
			}
		}
	}
	return "", ""
}

// The agent badge toggles the list, including while approvals are pending.
func (r *managedREPL) openAttention() {
	if i := &r.workspace().inspector; i.open && i.target.kind == agentsViewKind {
		r.closeInspector()
		return
	}
	r.openAgentsInspector()
}

func (r *managedREPL) inspectAgent(source *replModel, parent viewTarget, link agentLink) bool {
	record := source.toolDisclosures.get(link.recordID)
	if record == nil || link.rowIndex >= len(record.rows) {
		return false
	}
	row := record.rows[link.rowIndex]
	if row.agent == nil || row.agent.session == "" {
		return false
	}
	target := viewTarget{session: sessions.ViewTarget{ID: row.agent.viewID, Name: row.agent.session, Parent: parent.session.Name, SpawnCallID: row.callID}}
	r.inspect(target)
	return true
}

func (r *managedREPL) beginWorkspaceTarget(target sessions.ViewTarget) bool {
	name := target.Name
	if r.state == nil || r.opener == nil {
		return false
	}
	sessionStore := r.state.SessionStore
	store, ok := sessionStore.(sessions.ViewStore)
	if !ok {
		return false
	}
	if !r.canOpenLocked() {
		return true
	}
	r.opening = cmp.Or(name, target.ID, "session")
	ctx, cancel := context.WithCancel(r.runCtx)
	r.openCancel = cancel
	opener := r.opener
	cfg := r.config.BackgroundSnapshot()
	// Snapshot the local runtime IDs before leaving the event loop.
	local := make(map[string]bool)
	for _, tab := range r.tabs {
		local[tab.viewID()] = true
	}
	go func() {
		e, err := sessiontree.ResolveWorkspaceTarget(ctx, store, target)
		res := OpenResult{Name: name, err: err, WorkspaceEntry: e, Store: sessionStore}
		if err == nil {
			res.Name = e.Root.Metadata.Name
			if !local[e.Root.ID] && !e.Root.InUse {
				openCtx := context.WithValue(ctx, engine.ChildViewIdentityKey{}, e.Root.ID)
				_, settings, prepareErr := opener.Prepare(openCtx, res.Name, func(notice string) { res.notices = append(res.notices, notice) })
				res.err = prepareErr
				if res.err == nil {
					res.State, res.err = opener.Open(openCtx, res.Name, settings, false)
				}
			}
		}
		if res.err == nil && !local[e.Root.ID] {
			if res.State != nil {
				res.Name, res.display, res.err = newTabModelContextWithConfig(ctx, cfg, res.State)
				if res.err != nil {
					_ = res.State.Close()
					res.State = nil
				}
			} else {
				res.display = prepareChildDisplay(e.Root, cfg, 80)
			}
		}
		r.openDone <- res
	}()
	return true
}

func (r *managedREPL) addReadOnlyWorkspace(info *sessions.SessionView, store sessions.SessionStore, prepared ...*replModel) *replTab {
	var m *replModel
	if len(prepared) > 0 {
		m = prepared[0]
	}
	if m == nil {
		m = prepareChildDisplay(info, r.config, 80)
	}
	infoCopy := *info
	infoCopy.History = nil
	info = &infoCopy
	m.appendNoticeLine("Read-only · open in another polly · sending requires its session lease")
	tab := &replTab{name: info.Metadata.Name, model: m, childView: info, viewTarget: sessions.ViewTarget{ID: info.ID}, state: r.childViewState(store, info), detachedWorkspace: true}
	tab.workspaceRoot = true
	if len(r.tabs) == 1 && r.tabs[0].state == nil {
		r.tabs[0] = tab
	} else {
		r.tabs = append(r.tabs, tab)
	}
	r.showTab(r.tabIndexOfModel(m))
	return tab
}

// finishWorkspaceOpen lands a resolved workspace: the root becomes a tab
// (live on res.state, or read-only when another polly holds it), an orphaned
// root is announced, and a selected descendant opens in the inspector. It
// serves the first session of a run and every later open alike.
func (r *managedREPL) finishWorkspaceOpen(res OpenResult) error {
	e := res.WorkspaceEntry
	var root *replTab
	for _, t := range r.tabs {
		if t.viewID() == e.Root.ID {
			root = t
			break
		}
	}
	if root != nil {
		if res.State != nil {
			_ = res.State.Close()
		}
		r.showTab(r.tabIndexOfModel(root.model))
	} else if res.State != nil {
		var err error
		if res.display != nil {
			err = r.addPreparedTab(res.State, res.Name, res.display, e.Orphan)
		} else {
			err = r.addWorkspaceTab(res.State, e.Orphan)
		}
		if err != nil {
			_ = res.State.Close()
			return err
		}
		root = r.visibleTab()
	} else {
		root = r.addReadOnlyWorkspace(e.Root, res.Store, res.display)
	}
	if e.Orphan {
		root.model.mu.Lock()
		root.model.appendNoticeLine("Parent unavailable")
		root.model.mu.Unlock()
	}
	if e.Selected.ID != e.Root.ID {
		r.inspect(viewTarget{session: sessions.ViewTarget{ID: e.Selected.ID, Name: e.Selected.Metadata.Name}})
	}
	return nil
}

// Signals from hidden tabs. A tab off screen still settles turns and asks
// for tool approvals; the visible transcript gets one notice line per
// event, named after the tab, and the sessions picker (Ctrl-G) shows what
// each hidden tab is up to. Signals are keyed on the tab's screen model, so a tab that is not a
// session of its own (a subagent's, say) signals the same way.

type tabSignalKind int

const (
	signalTurnDone tabSignalKind = iota
	signalTurnFailed
	signalTurnIncomplete
	signalTurnPaused
	signalApprovalNeeded
)

// tabSignal is one event on a hidden tab, awaiting relay into the visible
// transcript. detail is the elapsed time, the error, or the tool label.
type tabSignal struct {
	kind   tabSignalKind
	detail string
}

// signalHiddenLocked records an event for relay when the tab is hidden; a
// visible tab shows the event itself. Caller must hold m.mu.
func (m *replModel) signalHiddenLocked(kind tabSignalKind, detail string) {
	if !m.hidden {
		return
	}
	m.notificationMu.Lock()
	defer m.notificationMu.Unlock()
	m.signals = append(m.signals, tabSignal{kind: kind, detail: detail})
}

// formatTabSignal is the notice line for a signal from tab.
func formatTabSignal(tab *replTab, s tabSignal) string {
	name := tab.signalName()
	switch s.kind {
	case signalTurnDone:
		return name + " done · " + s.detail
	case signalTurnFailed:
		return name + " failed · " + s.detail
	case signalTurnPaused:
		return name + " " + turnfmt.RetryPausedLabel + " · " + s.detail
	case signalTurnIncomplete:
		return name + " incomplete · " + s.detail
	case signalApprovalNeeded:
		return name + " needs approval · " + s.detail + " · Ctrl-G"
	}
	return name + ": " + s.detail
}

// relayTabSignals moves hidden tabs' signals into the visible transcript as
// notice lines. News of a settled turn waits while the visible tab's own
// turn runs, so it never lands inside streaming output; a request for
// approval cannot wait, since the turn behind it is stalled until someone
// answers. Runs on the event loop with no model lock held.
func (r *managedREPL) relayTabSignals() {
	r.model.mu.Lock()
	busy := r.model.busy
	r.model.mu.Unlock()
	var lines []string
	var failures []bool
	for _, tab := range r.tabs {
		m := tab.model
		if m == r.model {
			continue
		}
		m.notificationMu.Lock()
		var kept []tabSignal
		for _, s := range m.signals {
			if busy && s.kind != signalApprovalNeeded {
				kept = append(kept, s)
				continue
			}
			lines = append(lines, formatTabSignal(tab, s))
			failures = append(failures, s.kind == signalTurnFailed)
		}
		m.signals = kept
		m.notificationMu.Unlock()
	}
	if len(lines) == 0 {
		return
	}
	r.model.mu.Lock()
	defer r.model.mu.Unlock()
	for i, line := range lines {
		if failures[i] {
			r.model.appendLine(style.Styled(line, "err", ""))
		} else {
			r.model.appendNoticeLine(line)
		}
	}
}
