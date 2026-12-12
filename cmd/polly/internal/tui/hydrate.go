package tui

import (
	"encoding/json"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

// History hydration: replaying a stored conversation into the transcript on resume.

const resumedTurnLimit = 5

// hydrateHistory replays a stored conversation into the transcript so a
// resumed context is honest about what the model already remembers: the last
// resumedTurnLimit user turns, each with its assistant prose, reasoning, tool
// exchanges folded into compact activity rows, and trailer, then the composer
// restore for an unanswered final prompt.
func (m *replModel) hydrateHistory(history []messages.ChatMessage, contextName string) {
	defer m.hydrateDisplayCatalog(history)
	// Replayed records open nothing: every chunk follows the view's bulk
	// state, and every thought and output waits for a click.
	m.hydrating = true
	defer func() { m.hydrating = false }()
	m.historyContinuation, m.historyContinuationAt = nil, 0
	m.clearTurnDock()
	for _, msg := range history {
		m.rememberArtifactAttachments(msg)
	}
	m.recordHistoryArtifacts(history)
	start, totalTurns, _ := resumedHistoryWindow(history)
	m.unshownCallIDs = unshownCallIDs(history[:start])
	if totalTurns == 0 {
		return
	}
	// A truncated history window starts with a follow-up, not the launch prompt.
	if start > 0 {
		for _, msg := range history[:start] {
			if msg.Role == messages.MessageRoleUser && !agentSyntheticMessage(msg) {
				m.userPromptSeen = true
				if text, _, contextOnly, notice := HistoryUserSummary(msg); !contextOnly && !notice {
					m.assignment = text
				}
			}
		}
	}
	h := historyHydrator{m: m}
	for _, msg := range history[start:] {
		h.replay(msg)
	}
	h.flushTools()
	continuation := h
	// Keep display context, not another copy of the last user message or a
	// reference back to this whole model. Record pointers are rebound on
	// copy; the flush above left none waiting to be written.
	continuation.m = nil
	continuation.lastUser = messages.ChatMessage{}
	continuation.lastUserContent = ""
	continuation.pendingByIdentity = nil
	continuation.firstUnsettled = 0
	continuation.unsettledGroupsByDisplay = nil
	m.historyContinuation, m.historyContinuationAt = &continuation, len(m.transcript)
	h.finish()
	m.followBottom = true
}

// resumedHistoryWindow counts the real user turns in history and returns the
// index of the first message to replay so that at most resumedTurnLimit of
// them show.
func resumedHistoryWindow(history []messages.ChatMessage) (start, totalTurns, showTurns int) {
	for _, msg := range history {
		if msg.Role == messages.MessageRoleUser && !agentSyntheticMessage(msg) {
			totalTurns++
		}
	}
	showTurns = min(totalTurns, resumedTurnLimit)
	skip := totalTurns - showTurns
	seen := 0
	for i, msg := range history {
		if msg.Role != messages.MessageRoleUser || agentSyntheticMessage(msg) {
			continue
		}
		if seen == skip {
			return i, totalTurns, showTurns
		}
		seen++
	}
	return 0, totalTurns, showTurns
}

// unshownCallIDs collects the tool calls, /spawn launches included, that
// history keeps before the resumed window. Their rows exist but are not drawn,
// so the members they launched get no standalone row at the end.
func unshownCallIDs(history []messages.ChatMessage) map[string]bool {
	ids := map[string]bool{}
	add := func(id string) {
		if id != "" {
			ids[id] = true
		}
	}
	for _, msg := range history {
		for _, call := range msg.ToolCalls {
			add(call.ID)
		}
		add(msg.ToolCallID)
		for _, call := range engine.DecodeDisplayToolCalls(msg.Metadata[messages.MetadataKeyDisplayToolCalls]) {
			add(call.ID)
		}
		if launch, ok := decodeAgentLaunch(msg); ok {
			add(launch.CallID)
		}
	}
	return ids
}

type hydratedToolKey struct {
	displayID  string
	providerID string
}

func makeHydratedToolKey(providerID, displayID string) hydratedToolKey {
	if displayID != "" {
		return hydratedToolKey{displayID: displayID}
	}
	return hydratedToolKey{providerID: providerID}
}

type hydratedGroupRowRef struct {
	group *toolDisclosureRecord
	index int
}

const pendingIndexThreshold = 8

// historyHydrator replays stored messages one at a time, carrying the state
// the role cases share: tool rows waiting for their disclosure, the open
// reasoning record, the turn's token totals, and what the last message was so
// the final user prompt can be settled or restored.
type historyHydrator struct {
	m *replModel

	toolRows   []toolDisclosureRow     // rows not yet folded into the turn's disclosure
	tools      *toolDisclosureRecord   // the turn's disclosure, once one exists
	toolGroups []*toolDisclosureRecord // prose-separated activity in this turn
	// Transient O(1) lookup indices for unsettled rows in toolRows and toolGroups.
	pendingByIdentity        map[hydratedToolKey][]int
	firstUnsettled           int
	unsettledGroupsByDisplay map[string][]hydratedGroupRowRef
	// stale are the disclosures whose rows have changed since their
	// transcript entry was written. flushTools writes them, so a run of
	// steps is written once however long it is.
	stale     []*toolDisclosureRecord
	reasoning *reasoningRecord
	// dockReasoning is the turn's latest record, kept for the dock after
	// prose closes the open one.
	dockReasoning *reasoningRecord
	// reasonings is every reasoning record of the turn, for the step times
	// the turn audit supplies at its end.
	reasonings []*reasoningRecord
	// step numbers the assistant message being replayed within its turn;
	// stepIDs holds each step's display ID, which the turn audit's attempts
	// name, so a replayed step can learn when it began.
	step        int
	stepIDs     []string
	turnInput   int
	turnOutput  int
	cache       turnfmt.CacheUsage
	stopReason  messages.StopReason
	retryPaused bool
	// summaryModel is the model the last usage record names, which a
	// summary marker that follows it was made on; "" for the session's.
	summaryModel string

	lastRole            string
	lastUser            messages.ChatMessage // the newest user message, for the composer restore
	lastUserContent     string
	lastUserRestorable  bool
	lastUserContextOnly bool
}

func (h *historyHydrator) replay(msg messages.ChatMessage) {
	switch msg.Role {
	case messages.MessageRoleUser:
		h.user(msg)
	case messages.MessageRoleAssistant:
		h.assistant(msg)
	case messages.MessageRoleTool:
		h.tool(msg)
	case messages.MessageRoleInternal:
		h.internal(msg)
	}
}

func (h *historyHydrator) user(msg messages.ChatMessage) {
	if agentSyntheticMessage(msg) {
		return
	}
	m := h.m
	if h.lastRole != "" && h.lastRole != messages.MessageRoleUser {
		h.finishTurn()
	} else {
		h.flushTools()
		m.clearTurnDock()
	}
	m.activityTurn++
	h.tools = nil
	h.toolGroups = nil
	h.pendingByIdentity = nil
	h.firstUnsettled = 0
	h.unsettledGroupsByDisplay = nil
	h.reasoning, h.dockReasoning, h.reasonings = nil, nil, nil
	h.step, h.stepIDs = 0, nil
	m.turnStep, m.turnSteps, m.turnStepKnown = 0, 0, false
	h.turnInput, h.turnOutput = 0, 0
	h.cache = turnfmt.CacheUsage{}
	h.stopReason = ""
	h.retryPaused = false
	m.appendTurnSeparator()
	content, restorable, contextOnly, notice := HistoryUserSummary(msg)
	if notice {
		m.appendNoticePrompt(content)
	} else {
		assignment := m.assignment
		m.appendUserPrompt(content)
		m.markTurnPrompt()
		if contextOnly {
			m.assignment = assignment
		}
	}
	m.decorateUserMessage(len(m.transcript)-1, msg)
	// Only the final prompt can be restored, so finish builds the turn once
	// from whichever user message ends up last.
	h.lastUser, h.lastUserContent, h.lastUserRestorable = msg, content, restorable
	h.lastUserContextOnly = contextOnly
	h.lastRole = msg.Role
}

// Read-only inspection exposes actual interim updates. The ordinary chat and
// resumed composer continue to show only the answer projection.
func (m *replModel) assistantDisplayText(msg messages.ChatMessage) string {
	if m.showCommentary {
		return msg.ModelText()
	}
	return msg.GetContent()
}

func (h *historyHydrator) assistant(msg messages.ChatMessage) {
	m := h.m
	h.foldTools()
	// Each response is a step of its turn; its thought and calls carry the
	// number, and the audit at the turn's end says when it began.
	h.step = len(h.stepIDs)
	h.stepIDs = append(h.stepIDs, msg.DisplayID())
	m.turnStep, m.turnSteps, m.turnStepKnown = h.step, len(h.stepIDs), false
	h.appendReasoning(msg.Reasoning, msg.ThinkingDuration())
	h.recordUsage(msg)
	h.stopReason = msg.StopReason
	if content := m.assistantDisplayText(msg); content != "" {
		// Prose ends the run of steps before it: their disclosure is written.
		h.flushTools()
		m.appendAssistant(content)
		if m.currentAssistant >= 0 {
			m.transcript[m.currentAssistant].displayID = msg.DisplayID()
		}
		m.finishAssistantBlock("")
		h.tools = nil
		// Prose closes the reasoning run, as it does live, so a later segment
		// opens its own record and the inspector's thought keys line up.
		h.reasoning = nil
	}
	for _, call := range msg.ToolCalls {
		// The stored call keeps its arguments, so the row reads like it did
		// live: the tool name plus its argument summary.
		row := toolDisclosureRow{callID: call.ID, label: turnui.ToolLabel(call), step: h.step}
		row.setCall(call)
		row.resolveArtifactOrigin(m.artifactOrigins)
		if row.agent != nil {
			row.agent.setLocal("unknown", false)
		}
		h.toolRows = append(h.toolRows, row)
	}
	// foldTools above left no index behind, so one over a long run of calls
	// is built here, whole.
	if len(h.toolRows) > pendingIndexThreshold {
		h.pendingByIdentity = make(map[hydratedToolKey][]int, len(h.toolRows))
		for i := range h.toolRows {
			if !h.toolRows[i].settled {
				key := makeHydratedToolKey(h.toolRows[i].callID, h.toolRows[i].displayID)
				h.pendingByIdentity[key] = append(h.pendingByIdentity[key], i)
			}
		}
	}
	h.lastRole = msg.Role
}

// tool settles by host identity when available. Legacy messages retain their
// provider-ID/oldest-waiting fallback, but never borrow a different host identity.
func (h *historyHydrator) tool(msg messages.ChatMessage) {
	var row *toolDisclosureRow
	identity := makeHydratedToolKey(msg.ToolCallID, msg.DisplayID())
	if h.pendingByIdentity != nil {
		if queue := h.pendingByIdentity[identity]; len(queue) > 0 {
			for len(queue) > 0 {
				idx := queue[0]
				queue = queue[1:]
				if idx >= 0 && idx < len(h.toolRows) && !h.toolRows[idx].settled {
					row = &h.toolRows[idx]
					break
				}
			}
			if len(queue) == 0 {
				delete(h.pendingByIdentity, identity)
			} else {
				h.pendingByIdentity[identity] = queue
			}
		}
		if row == nil && msg.DisplayID() == "" {
			for h.firstUnsettled < len(h.toolRows) && h.toolRows[h.firstUnsettled].settled {
				h.firstUnsettled++
			}
			if h.firstUnsettled < len(h.toolRows) {
				row = &h.toolRows[h.firstUnsettled]
				h.firstUnsettled++
			}
		}
	} else {
		for i := range h.toolRows {
			candidate := &h.toolRows[i]
			if candidate.settled {
				continue
			}
			if makeHydratedToolKey(candidate.callID, candidate.displayID) == identity {
				row = candidate
				break
			}
			if row == nil && msg.DisplayID() == "" {
				row = candidate
			}
		}
	}
	var group *toolDisclosureRecord
	if row == nil && msg.DisplayID() != "" && len(h.toolGroups) > 0 {
		if h.unsettledGroupsByDisplay == nil {
			h.rebuildUnsettledGroupsIndex()
		}
		if queue := h.unsettledGroupsByDisplay[msg.DisplayID()]; len(queue) > 0 {
			for len(queue) > 0 {
				ref := queue[0]
				queue = queue[1:]
				if ref.group != nil && ref.index >= 0 && ref.index < len(ref.group.rows) && !ref.group.rows[ref.index].settled {
					row, group = &ref.group.rows[ref.index], ref.group
					break
				}
			}
			if len(queue) == 0 {
				delete(h.unsettledGroupsByDisplay, msg.DisplayID())
			} else {
				h.unsettledGroupsByDisplay[msg.DisplayID()] = queue
			}
		}
	}
	if row == nil {
		h.toolRows = append(h.toolRows, toolDisclosureRow{callID: msg.ToolCallID, label: turnui.ToolDisplayName(msg.ToolName), step: h.step})
		row = &h.toolRows[len(h.toolRows)-1]
		row.setCall(messages.ChatMessageToolCall{ID: msg.ToolCallID, DisplayID: msg.DisplayID(), Name: msg.ToolName})
		// Without the original arguments, success only proves launch success.
		if row.agent != nil {
			row.agent.background = true
		}
	}
	if ref, ok := readArtifactRefFromResult(msg); ok {
		if origin, ok := artifactOriginFromRef(ref); ok {
			h.m.recordArtifactOrigin(ref.ID, origin)
		}
	}
	row.resolveArtifactOrigin(h.m.artifactOrigins)
	row.hydrateAgentResult(msg)
	row.setPresentation(turnui.NewToolPresentation(turnui.ToolPresentationInput{Call: messages.ChatMessageToolCall{ID: msg.ToolCallID, DisplayID: msg.DisplayID(), Name: msg.ToolName}, Result: msg, Complete: true}))
	row.inspectionImages = turnui.InspectionTranscriptImages(msg, h.m.artifactStore)
	if group != nil && len(row.inspectionImages) > 0 {
		h.m.trackToolDisclosureImages(group.id)
	}
	row.settled = true
	call := messages.ChatMessageToolCall{Name: row.toolName}
	if file := row.file; file != nil {
		args, _ := json.Marshal(map[string]string{"path": file.path})
		call.Arguments = string(args)
	}
	row.output = newInlineToolOutput(call, msg)
	if group != nil {
		h.deferRefresh(group)
	}
	h.lastRole = msg.Role
}

// recordUsage counts a model response's usage toward the turn: its peak
// input, total output and cache use.
func (h *historyHydrator) recordUsage(msg messages.ChatMessage) {
	// A compaction summary is not one of the conversation's requests: its
	// input is no measure of the turn's context.
	if !msg.IsUsageRecord() {
		h.turnInput = max(h.turnInput, msg.GetInputTokens())
	}
	h.turnOutput += msg.GetOutputTokens()
	h.cache.Add(msg)
}

// internal applies a durable turn marker: the safe display metadata for the
// turn's reasoning and tool order, and the status that settles the turn.
func (h *historyHydrator) internal(msg messages.ChatMessage) {
	if msg.IsUsageRecord() {
		h.recordUsage(msg)
		h.summaryModel = msg.UsageModel()
		return
	}
	if launch, ok := decodeAgentLaunch(msg); ok {
		h.agentLaunch(launch)
		return
	}
	if c, ok := msg.Compaction(); ok {
		// The notice ends this activity run, not the turn. Keep its records
		// for the audit and late results, but place new activity below it.
		h.flushTools()
		h.tools, h.reasoning = nil, nil
		h.m.appendLine("  " + style.Styled(llm.CompactionNote(c, h.summaryModel), "muted", ""))
		return
	}
	if msg.StopReason != "" {
		h.stopReason = msg.StopReason
	}
	m := h.m
	h.flushTools()
	if audit, ok := decodeTurnAudit(msg.Metadata[messages.MetadataKeyTurnAudit]); ok {
		h.applyStepStarts(stepStartsFromAudit(audit, h.stepIDs))
	}
	displayToolCalls := engine.DecodeDisplayToolCalls(msg.Metadata[messages.MetadataKeyDisplayToolCalls])
	if displayReasoning, _ := msg.Metadata[messages.MetadataKeyDisplayReasoning].(string); displayReasoning != "" {
		// The stripped reasoning-only terminal proposal is a separate response,
		// not a continuation of the preceding successful batch's thought.
		h.step = len(h.stepIDs)
		h.stepIDs = append(h.stepIDs, msg.DisplayID())
		m.turnStep, m.turnSteps, m.turnStepKnown = h.step, len(h.stepIDs), false
		h.appendReasoning(displayReasoning, msg.ThinkingDuration())
	}
	h.applyToolOrder(displayToolCalls)
	status, _ := msg.Metadata[messages.MetadataKeyTurnStatus].(string)
	switch {
	case status == messages.TurnStatusToolDenied:
		if len(displayToolCalls) == 0 {
			// Compatibility with sessions written before safe tool display
			// metadata existed.
			m.appendLine("  " + style.Styled("✗", "err", "bold") + " " + style.Styled("tool request denied", "muted", ""))
		}
		// A durable internal completion marker settles the preceding user
		// turn without becoming model-visible assistant content.
		h.lastRole = messages.MessageRoleAssistant
	case status == messages.TurnStatusInterrupted:
		// Everything before the marker is durable completed work; the
		// turn ended early without a final response. Settle it so the
		// preceding user message isn't restored as an unsent draft.
		h.retryPaused, _ = msg.Metadata[turnfmt.RetryPauseMetadataKey].(bool)
		label := "Turn interrupted · completed work retained"
		if h.retryPaused {
			label = turnfmt.RetryPausedLabel + " · completed work retained"
		}
		m.appendLine("  " + style.Styled(label, "muted", ""))
		h.lastRole = messages.MessageRoleAssistant
	case len(displayToolCalls) > 0:
		h.lastRole = messages.MessageRoleAssistant
	}
}

// agentLaunch draws a /spawn launch where it happened: inside the turn that
// was running, or after the settled turn's trailer, as it showed live. The row
// is a projected one, so the swarm names it once it binds to its member.
func (h *historyHydrator) agentLaunch(launch agentLaunch) {
	if !launch.DuringTurn && h.lastRole != "" && h.lastRole != messages.MessageRoleUser {
		h.finishTurn()
		h.lastRole = ""
	}
	label := style.SanitizeImageText(launch.Label)
	if label == "" {
		label = "agent"
	}
	agent := &agentActivity{label: label, background: true}
	agent.setLocal("unknown", false)
	m := h.m
	record := m.toolDisclosures.add(&toolDisclosureRecord{complete: true}, m.appendTranscriptEntry(""))
	record.rows = []toolDisclosureRow{{callID: launch.CallID, settled: true, agent: agent, step: h.step}}
	m.refreshAgentRecord(record)
}

// rebuildUnsettledGroupsIndex indexes the turn's folded rows still waiting on
// a result by display ID, in the order they were called.
func (h *historyHydrator) rebuildUnsettledGroupsIndex() {
	h.unsettledGroupsByDisplay = make(map[string][]hydratedGroupRowRef)
	for _, record := range h.toolGroups {
		for i := range record.rows {
			if !record.rows[i].settled && record.rows[i].displayID != "" {
				id := record.rows[i].displayID
				h.unsettledGroupsByDisplay[id] = append(h.unsettledGroupsByDisplay[id], hydratedGroupRowRef{group: record, index: i})
			}
		}
	}
}

// foldTools moves the pending rows into the turn's disclosure, opening one
// on first use. An open disclosure takes them without being written again:
// its entry lists every row, so a write at each step of a run would cost the
// square of the run's length.
func (h *historyHydrator) foldTools() {
	if len(h.toolRows) == 0 {
		return
	}
	base := 0
	if h.tools == nil {
		h.tools = h.m.appendCompletedToolDisclosure(h.toolRows)
		h.toolGroups = append(h.toolGroups, h.tools)
	} else {
		base = len(h.tools.rows)
		for i := range h.toolRows {
			if h.toolRows[i].line == "" {
				h.toolRows[i].setPresentation(turnui.ToolPresentation{})
			}
		}
		h.tools.rows = append(h.tools.rows, h.toolRows...)
		h.deferRefresh(h.tools)
	}
	if h.unsettledGroupsByDisplay != nil {
		for i := base; i < len(h.tools.rows); i++ {
			if !h.tools.rows[i].settled && h.tools.rows[i].displayID != "" {
				id := h.tools.rows[i].displayID
				h.unsettledGroupsByDisplay[id] = append(h.unsettledGroupsByDisplay[id], hydratedGroupRowRef{group: h.tools, index: i})
			}
		}
	}
	h.toolRows = nil
	h.pendingByIdentity = nil
	h.firstUnsettled = 0
}

// deferRefresh leaves record's transcript entry and display snapshot behind
// its rows until the next flushTools.
func (h *historyHydrator) deferRefresh(record *toolDisclosureRecord) {
	if !slices.Contains(h.stale, record) {
		h.stale = append(h.stale, record)
	}
}

// flushTools folds the pending rows and writes every disclosure whose rows
// have changed. Whatever reads a disclosure's entry or snapshot, or ends the
// run it belongs to, flushes first.
func (h *historyHydrator) flushTools() {
	h.foldTools()
	for _, record := range h.stale {
		h.m.refreshToolDisclosure(record)
	}
	h.stale = nil
}

// displayCallIndex indexes disclosure rows for O(1) durable-order matching:
// exact match by DisplayID (when either side carries one) or by CallID, falling
// back to tool display name only when an ID is missing on either side so two
// calls carrying distinct IDs never alias across a stripped denial.
type displayCallIndex struct {
	byDisplayID       map[string][]int
	byCallID          map[string][]int
	byNameNoCallID    map[string][]int
	byNameNoDisplayID map[string][]int
}

func (idx *displayCallIndex) add(pos int, row *toolDisclosureRow) {
	if row.displayID != "" {
		if idx.byDisplayID == nil {
			idx.byDisplayID = map[string][]int{}
		}
		idx.byDisplayID[row.displayID] = append(idx.byDisplayID[row.displayID], pos)
		return
	}
	name := turnui.ToolDisplayName(row.toolName)
	if idx.byNameNoDisplayID == nil {
		idx.byNameNoDisplayID = map[string][]int{}
	}
	idx.byNameNoDisplayID[name] = append(idx.byNameNoDisplayID[name], pos)
	if row.callID != "" {
		if idx.byCallID == nil {
			idx.byCallID = map[string][]int{}
		}
		idx.byCallID[row.callID] = append(idx.byCallID[row.callID], pos)
	} else {
		if idx.byNameNoCallID == nil {
			idx.byNameNoCallID = map[string][]int{}
		}
		idx.byNameNoCallID[name] = append(idx.byNameNoCallID[name], pos)
	}
}

func peekUnused(m map[string][]int, key string, used []bool) int {
	q := m[key]
	for len(q) > 0 && used[q[0]] {
		q = q[1:]
	}
	if len(q) == 0 {
		delete(m, key)
		return -1
	}
	m[key] = q
	return q[0]
}

func popUnused(m map[string][]int, key string, used []bool) int {
	pos := peekUnused(m, key, used)
	if pos >= 0 {
		m[key] = m[key][1:]
		if len(m[key]) == 0 {
			delete(m, key)
		}
	}
	return pos
}

func (idx *displayCallIndex) matchFirstOrder(call engine.DurableDisplayToolCall, used []bool) int {
	if call.DisplayID != "" {
		return popUnused(idx.byDisplayID, call.DisplayID, used)
	}
	name := turnui.ToolDisplayName(call.Name)
	if call.ID == "" {
		return popUnused(idx.byNameNoDisplayID, name, used)
	}
	pExact := peekUnused(idx.byCallID, call.ID, used)
	pFallback := peekUnused(idx.byNameNoCallID, name, used)
	switch {
	case pExact >= 0 && (pFallback < 0 || pExact <= pFallback):
		return popUnused(idx.byCallID, call.ID, used)
	case pFallback >= 0:
		return popUnused(idx.byNameNoCallID, name, used)
	default:
		return -1
	}
}

func (idx *displayCallIndex) matchPreferExact(call engine.DurableDisplayToolCall, used []bool) int {
	if call.DisplayID != "" {
		return popUnused(idx.byDisplayID, call.DisplayID, used)
	}
	if call.ID != "" {
		if pick := popUnused(idx.byCallID, call.ID, used); pick >= 0 {
			return pick
		}
		return popUnused(idx.byNameNoCallID, turnui.ToolDisplayName(call.Name), used)
	}
	return popUnused(idx.byNameNoDisplayID, turnui.ToolDisplayName(call.Name), used)
}

// applyToolOrder reorders the turn's disclosure to the durable display
// order: each recorded call takes the existing row with its ID, else (when
// either side lacks an ID) the first unused row with its tool name, else a
// fresh row; a denied call shows as denied whatever its row held. Rows the
// record does not mention keep their place at the end.
func (h *historyHydrator) applyToolOrder(order []engine.DurableDisplayToolCall) {
	if len(order) == 0 {
		return
	}
	h.unsettledGroupsByDisplay = nil
	// Safe display markers cover a whole turn. Apply known calls at their
	// original prose-separated group. Place stripped denials alongside their
	// response's siblings; older markers lack a response and use the latest group.
	if len(h.toolGroups) > 0 {
		orders := make(map[*toolDisclosureRecord][]engine.DurableDisplayToolCall)
		totalRows := 0
		for _, group := range h.toolGroups {
			totalRows += len(group.rows)
		}
		var idx displayCallIndex
		rowGroup := make([]*toolDisclosureRecord, 0, totalRows)
		lastGroupForStep := make(map[int]*toolDisclosureRecord)
		for _, group := range h.toolGroups {
			for i := range group.rows {
				row := &group.rows[i]
				pos := len(rowGroup)
				rowGroup = append(rowGroup, group)
				idx.add(pos, row)
				lastGroupForStep[row.step] = group
			}
		}
		used := make([]bool, len(rowGroup))
		for _, call := range order {
			target := h.tools
			if target == nil && call.Response == 0 {
				target = h.toolGroups[len(h.toolGroups)-1] // legacy marker: no batch position
			}
			if pos := idx.matchFirstOrder(call, used); pos >= 0 {
				used[pos] = true
				target = rowGroup[pos]
			} else if call.Response > 0 {
				if stepGroup, ok := lastGroupForStep[call.Response-1]; ok {
					target = stepGroup // a stripped call belongs with its batch siblings
				}
			}
			orders[target] = append(orders[target], call)
		}
		for _, group := range h.toolGroups {
			localHydrator := historyHydrator{m: h.m, tools: group, step: h.step}
			localHydrator.applyToolOrder(orders[group])
		}
		if missing := orders[nil]; len(missing) > 0 {
			localHydrator := historyHydrator{m: h.m}
			localHydrator.applyToolOrder(missing)
			h.tools = localHydrator.tools
			h.toolGroups = append(h.toolGroups, h.tools)
		}
		return
	}
	var existing []toolDisclosureRow
	if h.tools != nil {
		existing = h.tools.rows
	}
	var idx displayCallIndex
	for i := range existing {
		idx.add(i, &existing[i])
	}
	used := make([]bool, len(existing))
	ordered := make([]toolDisclosureRow, 0, max(len(order), len(existing)))
	for _, displayCall := range order {
		name := turnui.ToolDisplayName(displayCall.Name)
		pick := idx.matchPreferExact(displayCall, used)
		step := h.step
		if displayCall.Response > 0 {
			step = displayCall.Response - 1
		}
		row := toolDisclosureRow{callID: displayCall.ID, label: name, settled: true, step: step}
		if pick >= 0 {
			used[pick] = true
			row = existing[pick]
		}
		row.setCall(messages.ChatMessageToolCall{ID: displayCall.ID, DisplayID: displayCall.DisplayID, Name: displayCall.Name})
		if pick < 0 && row.agent != nil {
			row.agent.setLocal("unknown", false)
		}
		if displayCall.Denied {
			row.finishAgentCall(messages.ChatMessageToolCall{}, true, nil)
			row.setPresentation(turnui.ToolPresentation{Outcome: turnui.ToolOutcomeDenied})
			row.settled = true
		} else if row.line == "" {
			row.setPresentation(turnui.ToolPresentation{})
		}
		ordered = append(ordered, row)
	}
	for i, row := range existing {
		if !used[i] {
			ordered = append(ordered, row)
		}
	}
	if h.tools == nil {
		h.tools = h.m.appendCompletedToolDisclosure(ordered)
		h.toolGroups = append(h.toolGroups, h.tools)
		return
	}
	h.tools.rows = ordered
	h.tools.complete = true
	h.m.refreshToolDisclosure(h.tools)
}

// appendReasoning adds a stored reasoning segment to the turn's record. The
// elapsed time accumulates the way the live clock did: one record sums every
// segment it absorbed.
func (h *historyHydrator) appendReasoning(text string, elapsed time.Duration) {
	if strings.TrimSpace(text) == "" {
		return
	}
	if h.reasoning == nil {
		h.reasoning = h.m.newReasoningRecord(true)
		h.dockReasoning = h.reasoning
		h.reasonings = append(h.reasonings, h.reasoning)
	}
	h.m.appendReasoningTail(h.reasoning, text, len(h.reasoning.tail) > 0)
	h.reasoning.addThinkingTime(elapsed)
	h.m.markReasoningDirty(h.reasoning)
}

// applyStepStarts gives the turn's thought segments and call rows the start
// times the audit recorded for their steps.
func (h *historyHydrator) applyStepStarts(starts map[int]time.Duration) {
	if len(starts) == 0 {
		return
	}
	for _, record := range h.reasonings {
		for i := range record.segments {
			if at, ok := starts[record.segments[i].step]; ok {
				record.segments[i].at, record.segments[i].known = at, true
			}
		}
		h.m.markReasoningDirty(record)
	}
	stamp := func(rows []toolDisclosureRow) {
		for i := range rows {
			if at, ok := starts[rows[i].step]; ok {
				rows[i].stepAt, rows[i].stepKnown = at, true
			}
		}
	}
	for _, group := range h.toolGroups {
		stamp(group.rows)
		h.m.refreshToolDisclosure(group)
	}
	stamp(h.toolRows)
}

func (h *historyHydrator) finishTurn() {
	h.flushTools()
	h.m.setHydratedTurnDock(h.dockReasoning, h.tools, h.turnInput, h.turnOutput)
	h.m.turnDock.cache = h.cache
	h.m.turnDock.outcome = (turnfmt.Completion{Reason: h.stopReason}).Outcome()
	if h.retryPaused {
		h.m.turnDock.outcome = turnfmt.OutcomePaused
	}
	if len(h.toolGroups) > 0 {
		h.m.turnDock.toolIDs = nil
		for _, group := range h.toolGroups {
			h.m.turnDock.toolIDs = append(h.m.turnDock.toolIDs, group.id)
		}
	}
	h.m.attachTurnDockTrailer()
}

// finish settles the trailing turn and, when the conversation ends on an
// unanswered prompt, restores that prompt to the composer.
func (h *historyHydrator) finish() {
	m := h.m
	if h.lastRole != "" && h.lastRole != messages.MessageRoleUser {
		h.finishTurn()
	} else {
		h.flushTools()
	}
	if h.lastRole == messages.MessageRoleUser && !h.lastUserContextOnly {
		if turn, ok := restorableHistoryTurn(h.lastUser, h.lastUserContent, h.lastUserRestorable, m.artifactStore); ok {
			m.restoreTurnDraft(turn, newTurnPersistenceAck(true))
			m.appendLine("  " + style.Styled("incomplete · restored to composer", "muted", ""))
		} else {
			m.appendLine("  " + style.Styled("incomplete", "muted", ""))
		}
	}
}

func agentSyntheticMessage(msg messages.ChatMessage) bool {
	synthetic, _ := msg.Metadata[messages.MetadataKeyAgentSynthetic].(bool)
	if synthetic {
		return true
	}
	// Legacy mailbox admission already stored authenticated IDs, but omitted
	// the synthetic flag. Recognize both in-memory and JSON-decoded metadata;
	// never hide a real user prompt just because it contains the envelope text.
	switch ids := msg.Metadata[messages.MetadataKeySwarmMessages].(type) {
	case []string:
		for _, id := range ids {
			if id == "" {
				return false
			}
		}
		return len(ids) > 0
	case []any:
		for _, value := range ids {
			if id, ok := value.(string); !ok || id == "" {
				return false
			}
		}
		return len(ids) > 0
	}
	return false
}

func restorableHistoryTurn(msg messages.ChatMessage, display string, simpleContent bool, store artifacts.Store) (managedTurnInput, bool) {
	contextOnly, _ := msg.Metadata[messages.MetadataKeyContextImport].(bool)
	if contextOnly || msg.Role != messages.MessageRoleUser {
		return managedTurnInput{}, false
	}
	if md, ok := commands.ReadComposerMetadata(msg); ok && !contextOnly {
		if err := messages.ValidateImageMessage(msg); err != nil {
			return managedTurnInput{}, false
		}
		for _, part := range msg.Parts {
			if part.Type == "image_artifact" && !availableImageArtifact(store, part.Artifact) {
				return managedTurnInput{}, false
			}
		}
		return cloneManagedTurn(managedTurnInput{displayText: md.Draft, userMessage: msg}), true
	}
	if simpleContent {
		return cloneManagedTurn(managedTurnInput{displayText: display, userMessage: msg}), true
	}
	imageCount := 0
	for _, part := range msg.Parts {
		switch part.Type {
		case "text":
			if part.FileName != "" {
				return managedTurnInput{}, false
			}
		case "image_base64":
			// A normalized upgrade is portable by construction (NormalizeForModel
			// bounds the edge and the bytes), so only its kind needs checking.
			if upgraded, err := messages.PortableImagePart(part); err != nil || upgraded.Type != "image_base64" {
				return managedTurnInput{}, false
			}
			imageCount++
		case "image_artifact":
			if !availableImageArtifact(store, part.Artifact) {
				return managedTurnInput{}, false
			}
			imageCount++
		default:
			return managedTurnInput{}, false
		}
		if imageCount > MaxPromptAttachments {
			return managedTurnInput{}, false
		}
	}
	if imageCount == 0 {
		return managedTurnInput{}, false
	}
	return cloneManagedTurn(managedTurnInput{displayText: display, userMessage: msg}), true
}

func HistoryUserSummary(msg messages.ChatMessage) (display string, restorable, contextOnly, notice bool) {
	if md, ok := commands.ReadComposerMetadata(msg); ok {
		return md.Draft, false, false, false
	}
	display = msg.Content
	contextOnly, _ = msg.Metadata[messages.MetadataKeyContextImport].(bool)
	if contextOnly && len(msg.Parts) == 0 {
		return "[context added]", false, true, false
	}
	if headers := agentReportHeaders(msg); len(headers) > 0 {
		// The REPL composed this message from child reports; the transcript
		// shows what it showed live, the headers as a notice.
		if len(headers) > 1 {
			return fmt.Sprintf("%d agent reports", len(headers)), false, false, true
		}
		return headers[0], false, false, true
	}
	var attachments []string
	if display == "" {
		for _, part := range msg.Parts {
			if part.Type == "text" && part.FileName == "" {
				display += part.Text
			}
		}
	}
	for _, part := range msg.Parts {
		if part.FileName != "" {
			attachments = append(attachments, part.FileName)
		} else if part.Type != "text" {
			attachments = append(attachments, "attachment")
		}
	}
	if len(attachments) > 0 {
		label := compactToolNames(attachments)
		if display == "" {
			display = "[attached: " + label + "]"
		} else {
			display += " [attached: " + label + "]"
		}
	}
	if display == "" {
		display = "[empty message]"
	}
	// This summary only identifies simple Content drafts. restorableHistoryTurn
	// separately recognizes persisted image_base64 parts while rejecting text
	// file bodies and context imports that cannot be reconstructed safely.
	restorable = len(msg.Parts) == 0 && msg.Content != ""
	return display, restorable, contextOnly, false
}

// agentReportHeaderPattern matches the header line the retired report mailbox
// wrote ahead of each child's reply; transcripts recorded then still carry it.
var agentReportHeaderPattern = regexp.MustCompile(`(?m)^agent \S+ (?:finished|canceled|failed: .*)$`)

// agentReportHeaders returns the report headers a user message carries: every
// message the REPL marked as a report, and older ones recognized by the
// session trailer the child's reply ends with.
func agentReportHeaders(msg messages.ChatMessage) []string {
	marked, _ := msg.Metadata[messages.MetadataKeyAgentReport].(bool)
	if !marked && !(strings.HasPrefix(msg.Content, "agent ") && strings.Contains(msg.Content, "\n\n(agent session ")) {
		return nil
	}
	return agentReportHeaderPattern.FindAllString(msg.Content, -1)
}

func compactToolNames(names []string) string {
	const visible = 3
	shown := names
	if len(shown) > visible {
		shown = shown[:visible]
	}
	text := strings.Join(shown, ", ")
	if len(names) > visible {
		text += fmt.Sprintf(" +%d", len(names)-visible)
	}
	return style.Truncate(text, 120)
}
