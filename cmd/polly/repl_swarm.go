package main

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/swarm"
)

// Swarm executions, rather than UI tabs or the result of the spawn tool,
// supply liveness. A background tool may finish while its member is running.
// Caller holds m.mu (or owns an unpublished display model).
func (m *replModel) hydrateSwarmAgents(s *swarm.State) {
	byCall := make(map[string][]string)
	for _, execution := range s.Executions {
		if execution.Request.CallID != "" {
			byCall[execution.Request.CallID] = append(byCall[execution.Request.CallID], execution.Member)
		}
	}
	counts := map[string]int{}
	for _, record := range m.toolDisclosures.all() {
		for _, row := range record.rows {
			if row.agent != nil {
				counts[row.callID]++
			}
		}
	}
	for _, record := range m.toolDisclosures.all() {
		for i := range record.rows {
			row := &record.rows[i]
			if row.agent != nil && row.agent.viewID == "" && counts[row.callID] == 1 && len(byCall[row.callID]) == 1 {
				row.agent.viewID = byCall[row.callID][0]
			}
		}
	}
	m.projectSwarmAgents(s)
	byMember, byWorkflow := swarm.DecisionCounts(s, m.swarmParent)
	for _, record := range m.toolDisclosures.all() {
		changed := false
		for i := range record.rows {
			row := &record.rows[i]
			a := row.agent
			if a == nil {
				continue
			}
			id := a.viewID
			member := s.Members[id]
			if member == nil {
				continue
			}
			now := swarm.MemberState(s, member)
			live, liveWarn := agentRowStatus(s, member, m.swarmActivities[id], time.Now())
			approval := m.memberNeedsApproval(member.ID)
			label := a.label
			if row.isProjectedAgent() {
				label = style.SanitizeImageText(swarmMemberLabel(s, member))
			}
			in, out := 0, 0
			if execution := s.Executions[member.Execution]; execution != nil {
				if execution.Usage.InputTokens != nil {
					in = *execution.Usage.InputTokens
				}
				if execution.Usage.OutputTokens != nil {
					out = *execution.Usage.OutputTokens
				}
			}
			decisions, workflowDecisions := byMember[member.ID], byWorkflow[a.workflowID]
			if a.label != label || a.session != member.Name || a.state != now || a.live != live || a.liveWarn != liveWarn || a.approval != approval || !a.attached || a.inputTokens != in || a.outputTokens != out || a.decisions != decisions || a.workflowDecisions != workflowDecisions {
				// The cue fires on the machine facts: work went from busy to
				// settled with something for the parent to look at.
				task := s.Tasks[member.Task]
				settled := task != nil && (task.Status == "done" || (now.Delivering || task.Status == "awaiting_review") && !now.Deferred)
				if a.state.Busy && !now.Busy && settled {
					m.noteAgentCompletion(record.id)
				}
				a.label, a.viewID, a.session = label, id, member.Name
				a.state, a.approval, a.local, a.attached = now, approval, "", true
				a.live, a.liveWarn = live, liveWarn
				a.inputTokens, a.outputTokens = in, out
				a.decisions, a.workflowDecisions = decisions, workflowDecisions
				changed = true
			}
		}
		if changed {
			m.refreshAgentRecord(record)
		}
	}
}

func (m *replModel) memberNeedsApproval(id string) bool {
	if m.approval != nil && m.approval.requester == id {
		return true
	}
	for _, a := range m.approvalQueue {
		if a.requester == id {
			return true
		}
	}
	return false
}

// Never read SQLite on the paint path. Poll at most twice a second while a
// frame is otherwise needed, and fence delayed results by tab and runtime ID.
func (r *managedREPL) refreshSwarmActivities() {
	if r.work == nil {
		return
	}
	r.refreshRemoteAgents()
	for _, tab := range r.tabs {
		if tab.state == nil || tab.swarmLoading || time.Now().Before(tab.swarmRefreshAt) {
			continue
		}
		state, runtime, id := tab.state, tab.state.swarm, tab.viewID()
		viewStore, canView := state.sessionStore.(sessions.CoordinationViewStore)
		if runtime == nil && (!canView || r.rootTab(tab) != tab || id == "") {
			continue
		}
		tab.swarmLoading = true
		tab.swarmRefreshAt = time.Now().Add(500 * time.Millisecond)
		if !r.background(func() {
			var s *swarm.State
			var activities map[string]swarm.LiveActivity
			var err error
			if runtime != nil {
				s, err = runtime.State(r.work.ctx)
				activities = runtime.LiveActivities()
			} else {
				s, err = tab.swarmView.ReadView(r.work.ctx, viewStore, id)
			}
			r.postUI(r.work.ctx, func() {
				tab.swarmLoading = false
				if err != nil || !slices.Contains(r.tabs, tab) || tab.viewID() != id || tab.state != state || tab.state.swarm != runtime {
					return
				}
				tab.swarmSnapshot = s
				tab.swarmActivities = activities
				tab.swarmActive = false
				for _, member := range s.Members {
					tab.swarmActive = tab.swarmActive || swarm.MemberState(s, member).Busy
				}
				tab.model.mu.Lock()
				tab.model.swarmParent = tab.viewID()
				tab.model.swarmActivities = activities
				tab.model.hydrateSwarmAgents(s)
				if runtime != nil {
					r.announceSwarmCompletions(tab, s)
				}
				tab.model.mu.Unlock()
			})
		}) {
			tab.swarmLoading = false
		}
	}
}

// Typed launches also retain a concise completion notice. This is display-only,
// never another parent input or a second owner of the member's execution.
func (r *managedREPL) announceSwarmCompletions(tab *replTab, s *swarm.State) {
	for id, previous := range tab.swarmAnnounced {
		member := s.Members[id]
		if member == nil {
			continue
		}
		p := swarm.MemberState(s, member)
		e := s.Executions[member.Execution]
		if p.Busy || e == nil {
			continue
		}
		key := fmt.Sprintf("%s:%d:%s", e.ID, e.Generation, e.Status)
		if previous == key {
			continue
		}
		tab.swarmAnnounced[id] = key
		tab.model.appendNoticeLine(member.Name + " · " + p.Display)
	}
}

// projectSwarmAgents adds display rows without inventing transcript tool calls.
// Real spawn rows retain their existing location; workflow members join their
// launch disclosure, and launches history does not record receive standalone
// disclosures. Members launched before the resumed window get none.
// Stable member/workflow identities prevent a wait, resume, or repaint from
// adding the same row again.
func (m *replModel) projectSwarmAgents(s *swarm.State) {
	calls := map[string]*toolDisclosureRecord{}
	callCounts := map[string]int{}
	members := map[string]bool{}
	workflowMembers := map[string]map[string]bool{}
	groups := map[string]*toolDisclosureRecord{}
	for _, record := range m.toolDisclosures.all() {
		for _, row := range record.rows {
			if row.callID != "" {
				calls[row.callID] = record
				callCounts[row.callID]++
			}
			if a := row.agent; a != nil && a.viewID != "" {
				members[a.viewID] = true
				if a.workflowID != "" {
					if workflowMembers[a.workflowID] == nil {
						workflowMembers[a.workflowID] = map[string]bool{}
					}
					workflowMembers[a.workflowID][a.viewID] = true
					groups[a.workflowID] = record
				}
			}
		}
	}
	byCall := map[string][]string{}
	for _, e := range s.Executions {
		if e.Request.CallID != "" {
			byCall[e.Request.CallID] = append(byCall[e.Request.CallID], e.Member)
		}
	}
	// A member launched before the resumed window has its row there, undrawn;
	// only members with no launch in history at all get a standalone row.
	unshown := map[string]bool{}
	for _, e := range s.Executions {
		if m.unshownCallIDs[e.Request.CallID] {
			unshown[e.Member] = true
		}
	}
	for _, w := range s.Workflows {
		if !m.unshownCallIDs[w.CallID] {
			continue
		}
		for _, step := range w.Steps {
			for _, memberID := range byCall[step.ID] {
				unshown[memberID] = true
			}
		}
	}
	add := func(memberID, workflowID, name, launch string, record *toolDisclosureRecord) *toolDisclosureRecord {
		member := s.Members[memberID]
		if member == nil {
			return record
		}
		if record == nil {
			if unshown[memberID] {
				return nil
			}
			// A background launch must not flush or split a streaming reply.
			record = m.toolDisclosures.add(&toolDisclosureRecord{complete: true}, m.appendTranscriptEntry(""))
		}
		step := m.turnStep
		if n := len(record.rows); n > 0 {
			step = record.rows[n-1].step // projected workflow members belong with their launch
		}
		record.rows = append(record.rows, toolDisclosureRow{settled: true, step: step, agent: &agentActivity{
			viewID: memberID, label: style.SanitizeImageText(swarmMemberLabel(s, member)),
			workflowID: workflowID, workflowName: name, launch: launch,
		}})
		members[memberID] = true
		m.refreshAgentRecord(record)
		return record
	}
	workflowIDs := swarmRecordIDs(s.Workflows)
	sort.SliceStable(workflowIDs, func(i, j int) bool {
		return s.Workflows[workflowIDs[i]].Started.Before(s.Workflows[workflowIDs[j]].Started)
	})
	for _, workflowID := range workflowIDs {
		w := s.Workflows[workflowID]
		name := w.Name
		if name == "" {
			name = "untitled"
		}
		record := groups[workflowID]
		if record == nil && w.CallID != "" && callCounts[w.CallID] == 1 {
			record = calls[w.CallID]
		}
		seen := workflowMembers[workflowID]
		if seen == nil {
			seen = map[string]bool{}
		}
		for _, step := range w.Steps {
			if step.Kind != "agent" {
				continue
			}
			ids := byCall[step.ID]
			sort.Strings(ids)
			for _, memberID := range ids {
				if !seen[memberID] {
					record = add(memberID, workflowID, name, w.CallID, record)
					seen[memberID] = true
				}
			}
		}
		if record != nil {
			for i := range record.rows {
				a := record.rows[i].agent
				if a != nil && a.workflowID == workflowID && a.workflowName != name {
					a.workflowName = name
					m.refreshAgentRecord(record)
				}
			}
		}
	}
	for _, memberID := range swarmRecordIDs(s.Members) {
		if !members[memberID] {
			add(memberID, "", "", "", nil)
		}
	}
}

func (c *replCommandContext) maintainSwarm(label, success string, run func(context.Context) error) error {
	if c.managed != nil {
		return c.managed.startSwarmMaintenance(label, success, run)
	}
	if err := run(c.operationContext()); err != nil {
		return err
	}
	return c.replyLine(success)
}

// Called on the event loop under the originating model's lock. Neither the
// maintenance wait nor its filesystem operations may run under that lock.
func (r *managedREPL) startSwarmMaintenance(label, success string, run func(context.Context) error) error {
	return r.startSessionBackgroundWork(label, func(ctx context.Context) ([]string, error) {
		if err := run(ctx); err != nil {
			return nil, err
		}
		return []string{success}, nil
	})
}
