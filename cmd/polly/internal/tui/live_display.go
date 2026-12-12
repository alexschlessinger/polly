package tui

import (
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/swarm"
)

// prepareLiveDisplay appends a bounded, uncommitted observation to an immutable
// saved display. The caller has already paired the snapshots by session identity
// and checkpoint sequence. This model is never input to an agent or a writer.
func prepareLiveDisplay(saved *replModel, tail []messages.ChatMessage) *replModel {
	m := childDisplayCopy(saved)
	m.artifactStore = saved.artifactStore
	h := historyHydrator{m: m}
	if saved.historyContinuation != nil {
		h = *saved.historyContinuation
		h.m = m
		for len(m.transcript) > saved.historyContinuationAt {
			m.deleteTranscriptEntry(len(m.transcript) - 1)
		}
		tool := func(record *toolDisclosureRecord) *toolDisclosureRecord {
			if record == nil {
				return nil
			}
			return m.toolDisclosures.get(record.id)
		}
		thought := func(record *reasoningRecord) *reasoningRecord {
			if record == nil {
				return nil
			}
			return m.reasoningRecords.get(record.id)
		}
		h.tools = tool(h.tools)
		h.reasoning, h.dockReasoning = thought(h.reasoning), thought(h.dockReasoning)
		h.reasonings = make([]*reasoningRecord, len(saved.historyContinuation.reasonings))
		for i, record := range saved.historyContinuation.reasonings {
			h.reasonings[i] = thought(record)
		}
		h.toolGroups = make([]*toolDisclosureRecord, len(saved.historyContinuation.toolGroups))
		for i, record := range saved.historyContinuation.toolGroups {
			h.toolGroups[i] = tool(record)
		}
	}
	m.restoredDraft, m.restoredPersistence = nil, nil
	m.ed.SetText("")
	m.clearTurnDock()
	m.recordHistoryArtifacts(tail)
	for _, msg := range tail {
		m.rememberArtifactAttachments(msg)
		h.replay(msg)
	}
	h.flushTools()
	// Preserve a reasoning run across the checkpoint, rather than allocating a
	// new positional thought key merely because part of it became durable.
	m.historyContinuation = saved.historyContinuation
	m.projectDisplayCatalog(tail, saved.displayCatalog.clone(), true)
	m.historyContinuation = nil
	pending := make(map[string]bool)
	for _, tool := range m.displayCatalog.tools {
		if !tool.complete {
			pending[tool.key] = true
		}
	}
	for _, record := range m.toolDisclosures.all() {
		changed := false
		for i := range record.rows {
			row := &record.rows[i]
			if pending[row.sectionKey] && !row.settled {
				row.setPresentation(turnui.ToolPresentation{Outcome: turnui.ToolOutcomeRunning})
				record.complete = false
				changed = true
			}
		}
		if changed {
			m.refreshToolDisclosureWithAnchor(record, false)
		}
	}
	return m
}

// inspectingAgent reports whether the inspector shows another session's
// conversation: an agent, whose view keeps its reading position across
// projections and ticks the calls its runtime reports.
func (r *managedREPL) inspectingAgent() bool {
	i := &r.workspace().inspector
	return i.open && i.target.kind == conversationViewKind && !r.targetsVisibleTab(i.target)
}

// inspectedLiveTools returns the calls the owning runtime reports as running
// in the inspected agent's current execution. Its transcript may not have
// recorded them yet.
func (r *managedREPL) inspectedLiveTools() []swarm.LiveToolActivity {
	i := &r.workspace().inspector
	owner := r.rootTab(r.visibleTab())
	snapshot := owner.swarmSnapshot
	if snapshot == nil {
		return nil
	}
	member := snapshot.Members[i.target.session.ID]
	if member == nil {
		return nil
	}
	activity := owner.swarmActivities[member.ID]
	if !currentAgentActivity(snapshot, member, activity) {
		return nil
	}
	return slices.Clone(activity.Tools)
}

// liveToolsKey names a set of running calls for a projection revision.
func liveToolsKey(live []swarm.LiveToolActivity) string {
	if len(live) == 0 {
		return ""
	}
	var b strings.Builder
	for _, tool := range live {
		fmt.Fprintf(&b, "%s/%s;", tool.Call.ID, tool.Call.DisplayID)
	}
	return b.String()
}

// adoptLiveTools shows the calls the owning runtime reports as running in the
// current turn's activity line. A recorded row that is still open takes the
// runtime's start time for its clock; a call the transcript has not recorded
// yet gets a running row of its own. The rows join m.activeTools so that
// refreshActiveTools ticks them at paint. m is an isolated display model.
func (m *replModel) adoptLiveTools(live []swarm.LiveToolActivity) {
	if len(live) == 0 {
		return
	}
	last := m.currentTurnToolRecord()
	known := make(map[string]bool, len(m.displayCatalog.tools))
	for _, tool := range m.displayCatalog.tools {
		if tool.call.DisplayID != "" {
			known[tool.call.DisplayID] = true
		}
	}
	// The runtime snapshot supplies one batch, in call order. If the
	// transcript already has an open member of that batch, keep its step.
	// Otherwise we only know that this is newer than the responses we saw.
	var record *toolDisclosureRecord
	step := m.turnSteps
	if last != nil {
		for _, row := range last.rows {
			step = max(step, row.step+1)
		}
	}
	matches := make([]int, len(live))
	for i, tool := range live {
		matches[i] = liveToolRow(last, tool.Call)
		if at := matches[i]; at >= 0 && !last.rows[at].settled {
			record, step = last, last.rows[at].step
		}
	}
	adopted := false
	ordinal := len(m.displayCatalog.tools)
	for i, tool := range live {
		call := tool.Call
		index := matches[i]
		if index >= 0 && last.rows[index].settled || index < 0 && known[call.DisplayID] {
			// The transcript owns this call: its row sits in an earlier record
			// or has settled while the metadata lags.
			continue
		}
		if index < 0 {
			if record == nil {
				// A new record lands at the current transcript position, not
				// above intervening prose or notices. Adjacent records still
				// fold into one line, but not one batch.
				m.resetToolDisclosure()
				m.activeTools = nil
				record = m.ensureToolDisclosure()
			}
			ordinal++
			row := toolDisclosureRow{
				callID: call.ID, label: style.StripImageMarkers(turnui.ToolLabel(call)),
				step: step, batchStart: len(record.rows) == 0, runtimeOnly: true,
			}
			row.setCall(call)
			row.resolveArtifactOrigin(m.artifactOrigins)
			row.sectionKey = displayToolKey(call, ordinal)
			record.rows = append(record.rows, row)
			index = len(record.rows) - 1
		}
		row := &record.rows[index]
		row.setLine(runningInlineTool(max(0, time.Since(tool.Started))))
		ticking := false
		for i := range m.activeTools {
			if m.activeTools[i].row == index {
				m.activeTools[i].started, ticking = tool.Started, true
			}
		}
		if !ticking {
			m.activeTools = append(m.activeTools, activeTool{id: call.ID, row: index, label: row.label, started: tool.Started})
		}
		adopted = true
	}
	if !adopted {
		return
	}
	record.complete = false
	m.activeToolsPhase = -1
	m.turnToolDisclosureID = record.id
	m.refreshToolDisclosure(record)
}

// liveToolRow matches by host identity. Without one, only an open row that
// also lacks one and carries the same provider ID can be this call.
func liveToolRow(record *toolDisclosureRecord, call messages.ChatMessageToolCall) int {
	if record != nil {
		for i := range record.rows {
			row := &record.rows[i]
			if row.isProjectedAgent() {
				continue
			}
			if call.DisplayID != "" && row.displayID == call.DisplayID || call.DisplayID == "" && row.displayID == "" && row.callID == call.ID && !row.settled {
				return i
			}
		}
	}
	return -1
}

// currentTurnToolRecord is the newest tool record, when it belongs to the
// turn in progress: no later prompt follows it.
func (m *replModel) currentTurnToolRecord() *toolDisclosureRecord {
	var last *toolDisclosureRecord
	for _, record := range m.toolDisclosures.all() {
		if last == nil || record.transcriptIndex > last.transcriptIndex {
			last = record
		}
	}
	if last == nil || last.transcriptIndex < 0 || last.transcriptIndex >= len(m.transcript) || m.transcript[last.transcriptIndex].activityTurn != m.activityTurn {
		return nil
	}
	for _, entry := range m.transcript[last.transcriptIndex+1:] {
		if strings.HasPrefix(entry.text, userGutter()) {
			return nil
		}
	}
	return last
}
