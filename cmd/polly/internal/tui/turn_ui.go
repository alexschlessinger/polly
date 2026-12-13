package tui

import (
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"slices"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/host"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

// gotuiTurnUI: the TurnUI implementation that pokes the model under lock.

type gotuiTurnUI struct {
	turnui.Base
	repl *managedREPL
	// model is the screen model of the tab this turn started on. Every
	// callback lands there, whichever tab is visible when it fires.
	model  *replModel
	config *appconfig.Config
	// state is the session this turn started on, bound at start so an
	// in-place session switch cannot redirect a running turn.
	state       *engine.ConversationState
	turnID      int64
	reuseUser   bool
	turn        managedTurnInput
	persistence *turnPersistenceAck
	attempt     tuiModelAttempt // protected by model.mu
}

func (t *gotuiTurnUI) UserMessagePersistenceStarted() {
	t.persistence.beginPersistence()
}

func (t *gotuiTurnUI) UserMessagePersistenceFinished(persisted bool) {
	t.persistence.finishPersistence(persisted)
}

func (t *gotuiTurnUI) activeLocked() bool {
	return t.turnID == 0 || t.model.turnID == t.turnID
}

func (t *gotuiTurnUI) acceptingLocked() bool {
	return t.activeLocked() && !t.model.canceling
}

// TurnPersistenceAllowed reports whether this turn may still append to the
// session. It is deliberately activeLocked, not acceptingLocked: an ordinary
// cancellation still persists the turn's completed work. Only a detached turn
// (^C cancellation timed out, generation advanced) is refused — newer turns
// may already be writing, and a late append would land out of order.
func (t *gotuiTurnUI) TurnPersistenceAllowed() bool {
	t.model.mu.Lock()
	defer t.model.mu.Unlock()
	return t.activeLocked()
}

// bindMemberUI gives the tab's session a screen for swarm members that run
// outside a turn, so their approvals land in this tab like a turn's would.
func (r *managedREPL) bindMemberUI(tab *replTab) {
	if tab == nil || tab.state == nil {
		return
	}
	tab.state.SetMemberUI(&gotuiTurnUI{repl: r, model: tab.model, config: r.config, state: tab.state})
}

// Notices can arrive between batches (e.g. a model capability warning).
// Never append the next thought or call above an intervening transcript line.
// Check at a batch boundary, not when the notice arrives: in-flight results
// must still settle on the record that launched them.
func (m *replModel) closeSeparatedActivity() {
	if m.runningTools != 0 {
		return
	}
	if r := m.currentReasoningRecord(); r != nil && m.separatedAfter(r.transcriptIndex) {
		m.finishThinkingSegment()
	}
	if r := m.toolDisclosures.get(m.turnToolDisclosureID); r != nil && m.separatedAfter(r.transcriptIndex) {
		m.completeToolDisclosure()
	}
}

func (t *gotuiTurnUI) ShowThinking(chunk string) {
	t.model.mu.Lock()
	if !t.acceptingLocked() {
		t.model.mu.Unlock()
		return
	}
	if chunk != "" && !t.model.thinkingSegmentOpen {
		t.model.closeSeparatedActivity()
		t.model.inferNextTurnStep()
	}
	t.model.state = turnfmt.StateThinking
	t.appendAttemptThinking(chunk)
	t.model.mu.Unlock()
}

func (t *gotuiTurnUI) ThinkingEnded() {
	t.model.mu.Lock()
	defer t.model.mu.Unlock()
	if !t.acceptingLocked() {
		return
	}
	// Hidden commentary pauses the clock without inserting a text boundary.
	// Visible content still closes the disclosure in AppendAssistantText.
	t.model.pauseThinkingClock()
	if t.model.state == turnfmt.StateThinking {
		t.model.state = turnfmt.StateWaiting
	}
}

func (t *gotuiTurnUI) AppendAssistantText(content string) {
	t.model.mu.Lock()
	if !t.acceptingLocked() {
		t.model.mu.Unlock()
		return
	}
	t.model.state = turnfmt.StateStreaming
	if content != "" {
		t.attempt.output = true
		t.model.turnHasOutput = true
		// Prose is the aggregation boundary: it closes the reasoning run and
		// the tool run before the first token lands, so activity after the
		// prose opens fresh indicators below it.
		t.model.finishThinkingSegment()
		t.model.completeToolDisclosure()
	}
	t.model.appendAssistant(content)
	t.model.mu.Unlock()
}

// toolDisplayEnabled reports whether tool rows are drawn: on a terminal, or
// in a headless shot run, whose off-screen frame is a terminal's.
func toolDisplayEnabled(config *appconfig.Config) bool {
	return !config.Quiet && (config.ShotScript != "" || host.IsTerminal())
}

func (t *gotuiTurnUI) toolDisplayEnabled() bool {
	return toolDisplayEnabled(t.config) || (t.repl != nil && t.repl.bench != nil && (t.config == nil || !t.config.Quiet))
}

func (t *gotuiTurnUI) AppendToolStart(calls []messages.ChatMessageToolCall) {
	t.model.mu.Lock()
	defer t.model.mu.Unlock()
	if !t.acceptingLocked() {
		return
	}
	if len(calls) > 0 {
		t.model.closeSeparatedActivity()
		t.model.inferNextTurnStep()
		t.model.turnHasOutput = true
		// Tools pause the thinking clock without closing the record; an
		// unbroken continuation resumes the same indicator.
		t.model.pauseThinkingSegment()
		t.model.finishAssistantBlock("")
		t.model.runningTools += len(calls)
		t.model.state = turnfmt.StateTool
		t.model.toolName = calls[0].Name
	}
	if !t.toolDisplayEnabled() {
		for _, call := range calls {
			t.model.displayCatalog.startTool(call)
		}
		return
	}
	var record *toolDisclosureRecord
	for i, c := range calls {
		record = t.model.appendToolCallStart(c)
		record.rows[len(record.rows)-1].batchStart = i == 0
	}
	t.model.refreshToolDisclosure(record)
	// The thought that led these calls now belongs to their chunk. If the
	// reader had it open, the chunk opens with it rather than folding the
	// text away mid-sentence.
	t.model.openChunkOfThought(record, t.model.turnStep)
}

func (t *gotuiTurnUI) ApproveToolCalls(ctx context.Context, requester string, calls []messages.ChatMessageToolCall) []bool {
	if len(calls) == 0 {
		return nil
	}
	t.model.mu.Lock()
	if ctx.Err() != nil || !t.acceptingLocked() || t.model.approvalsClosed {
		t.model.mu.Unlock()
		return turnui.DenyToolCalls(calls)
	}
	if !t.config.Confirm {
		t.model.mu.Unlock()
		return turnui.ApproveAllToolCalls(calls)
	}
	a := &approvalState{ctx: ctx, requester: requester, calls: append([]messages.ChatMessageToolCall(nil), calls...), reply: make(chan []bool, 1)}
	t.model.approvalQueue = append(t.model.approvalQueue, a)
	t.model.advanceApprovalLocked()
	t.model.mu.Unlock()
	t.wakeApprovals()
	select {
	case results, ok := <-a.reply:
		if !ok || ctx.Err() != nil {
			return turnui.DenyToolCalls(calls)
		}
		return results
	case <-ctx.Done():
		t.model.mu.Lock()
		t.model.resolveApprovalLocked(a, turnui.DenyToolCalls(calls))
		t.model.mu.Unlock()
		t.wakeApprovals()
		return turnui.DenyToolCalls(calls)
	}
}

func (t *gotuiTurnUI) wakeApprovals() {
	if t.repl != nil {
		t.repl.wakeTabs()
	}
}

func (t *gotuiTurnUI) AppendToolEnd(call messages.ChatMessageToolCall, result string, duration time.Duration, err error) {
	output := newInlineToolOutput(call, turnui.LiveToolResult(call, result, err))
	pres := turnui.NewToolPresentation(turnui.ToolPresentationInput{Call: call, Result: turnui.LiveToolResult(call, result, err), Err: err, Duration: duration, Complete: true})
	denied := pres.Outcome == turnui.ToolOutcomeDenied
	t.model.mu.Lock()
	defer t.model.mu.Unlock()
	m := t.model
	if !t.acceptingLocked() {
		return
	}
	if m.runningTools > 0 {
		m.runningTools--
	}
	m.displayCatalog.finishTool(call, result, duration, err)
	m.turnHasOutput = true
	// Return to "waiting" only once every tool in the batch has finished;
	// otherwise the first of several parallel tools to complete would flip the
	// status back to waiting (and drop the running-tool name) mid-batch.
	batchDone := m.busy && m.runningTools == 0
	if batchDone {
		m.state = turnfmt.StateWaiting
		m.toolName = ""
	}
	if !t.toolDisplayEnabled() {
		return
	}
	// Freeze the final line over its running disclosure row. Fall back to a new
	// row if the display was cleared while the tool was in flight.
	record := m.currentToolDisclosure()
	var row *toolDisclosureRow
	if rowIndex, ok := m.takeActiveTool(call.ID); ok && record != nil && rowIndex >= 0 && rowIndex < len(record.rows) {
		row = &record.rows[rowIndex]
		row.settled = true
	} else {
		record, row = m.appendSettledToolRow(call)
	}
	row.finishAgentCall(call, denied, err)
	row.setPresentation(pres)
	row.output, row.outputLoading = output, false
	m.mutateAnchored(m.disclosureLayoutWidth(0), matchToolGroup([]int64{record.id}), func(bool) {
		m.refreshToolDisclosureWithAnchor(record, false)
		// Settlement changes the activity summary even when the collapsed
		// canonical text is unchanged. Denials receive no result callback.
		m.visual.invalidateRecords(nil, []int64{record.id})
	})
	// The disclosure stays live past the batch: an unbroken continuation's
	// next batch folds into it. Assistant prose or turn settlement closes it.
}

func (t *gotuiTurnUI) AppendToolMedia(call messages.ChatMessageToolCall, images []style.Image) {
	if len(images) == 0 || (t.config != nil && t.config.Quiet) {
		return
	}
	t.model.mu.Lock()
	defer t.model.mu.Unlock()
	m := t.model
	if !t.acceptingLocked() {
		return
	}
	record, row := m.toolDisclosureRowForCall(call.ID)
	if row == nil {
		record, row = m.appendSettledToolRow(call)
		row.setPresentation(turnui.ToolPresentation{Outcome: turnui.ToolOutcomeOK})
	}
	m.mutateAnchored(m.disclosureLayoutWidth(0), matchToolGroup([]int64{record.id}), func(bool) {
		row.inspectionImages = append([]style.Image(nil), images...)
		if len(images) > 0 {
			m.trackToolDisclosureImages(record.id)
		}
		m.refreshToolDisclosureWithAnchor(record, false)
		// The third Images field and its gallery are derived from
		// inspectionImages; neither necessarily changes the canonical raw tool
		// text.
		m.visual.invalidateRecords(nil, []int64{record.id})
	})
}

func (t *gotuiTurnUI) AppendToolResult(call messages.ChatMessageToolCall, result messages.ChatMessage) {
	output := newInlineToolOutput(call, result)
	t.model.mu.Lock()
	defer t.model.mu.Unlock()
	if !t.activeLocked() {
		return
	}
	m := t.model
	m.recordToolResultArtifacts(call, result)
	m.displayCatalog.setResult(call, result)
	if !t.toolDisplayEnabled() || !t.acceptingLocked() {
		return
	}
	// The result message carries what AppendToolEnd's string could not: the
	// file changes. The row keeps the outcome it settled on and gains those.
	next := turnui.NewToolPresentation(turnui.ToolPresentationInput{Call: call, Result: result, Complete: true})
	// A result without a row (display cleared mid-flight) is not worth a
	// synthetic one.
	record, row := m.toolDisclosureRowForCall(call.ID)
	if row == nil || !row.settled {
		return
	}
	pres := row.pres
	pres.Changes, pres.Counts = next.Changes, next.Counts
	m.mutateAnchored(m.disclosureLayoutWidth(0), matchToolGroup([]int64{record.id}), func(bool) {
		if next.Changes != nil {
			row.setPresentation(pres)
		}
		row.resolveArtifactOrigin(m.artifactOrigins)
		row.output, row.outputLoading = output, false
		m.visual.invalidateRecords(nil, []int64{record.id})
		m.refreshToolDisclosureWithAnchor(record, false)
	})
}

func (t *gotuiTurnUI) AppendWarning(text string) {
	t.AppendNotice("Warning: " + text)
}

func (t *gotuiTurnUI) AppendNotice(text string) {
	t.model.mu.Lock()
	if !t.acceptingLocked() {
		t.model.mu.Unlock()
		return
	}
	t.model.appendNoticeLine(text)
	t.model.turnHasOutput = true
	t.model.mu.Unlock()
}

func (t *gotuiTurnUI) SetTurnAggregate(agg *turnfmt.Aggregate) {
	t.model.mu.Lock()
	if t.acceptingLocked() {
		t.model.turnAgg = agg
	}
	t.model.mu.Unlock()
}

func (t *gotuiTurnUI) RecordTurnTokens(in, out int, estimated bool) {
	t.model.mu.Lock()
	if !t.acceptingLocked() {
		t.model.mu.Unlock()
		return
	}
	t.model.lastIn = in
	t.model.lastOut = out
	t.model.lastEstimated = estimated
	t.model.turnDock.inputTokens = in
	t.model.turnDock.outputTokens = out
	t.model.turnDock.estimated = estimated
	t.model.mu.Unlock()
}

func (t *gotuiTurnUI) RecordTurnCost(usd float64, estimated bool) {
	t.model.mu.Lock()
	if t.acceptingLocked() {
		cost := turnfmt.Cost{USD: usd, Known: true, Estimated: estimated}
		t.model.lastCost = cost
		t.model.turnDock.cost = cost
	}
	t.model.mu.Unlock()
}

func (t *gotuiTurnUI) RecordContextUsage(used int, estimated bool, budget turnfmt.BudgetDetails) {
	t.model.mu.Lock()
	if t.acceptingLocked() {
		s := &t.model.status
		s.recordContextUsage(used, budget.Input)
		s.contextEstimated, s.contextBudget = estimated, &budget
	}
	t.model.mu.Unlock()
}

func (t *gotuiTurnUI) FinishTextTurn() {
	t.model.mu.Lock()
	accepted := t.acceptingLocked()
	if accepted {
		t.model.finishAssistantBlock("")
	}
	t.model.mu.Unlock()
}

func (t *gotuiTurnUI) CompleteTurn(completion turnfmt.Completion) {
	t.model.mu.Lock()
	accepted := t.activeLocked() && t.model.completion == nil
	if accepted {
		t.model.retry = turnfmt.RetryStatus{}
		t.model.completion = &completion
	}
	t.model.mu.Unlock()
}

// All queue transitions run under model.mu. Only the owner of a pending
// request may reply to it; cancellation and an answer can therefore race
// without closing a channel twice or approving a different member's call.
func replyApproval(a *approvalState, results []bool) {
	if a.ctx != nil && a.ctx.Err() != nil {
		results = turnui.DenyToolCalls(a.calls)
	}
	if a.reply != nil {
		select {
		case a.reply <- results:
		default:
		}
		close(a.reply)
	}
}

func (m *replModel) advanceApprovalLocked() {
	for m.approval == nil && len(m.approvalQueue) > 0 {
		a := m.approvalQueue[0]
		m.approvalQueue = m.approvalQueue[1:]
		if a.ctx != nil && a.ctx.Err() != nil {
			replyApproval(a, turnui.DenyToolCalls(a.calls))
			continue
		}
		m.approval, a.waiting = a, time.Now()
		label := turnui.ToolLabel(a.calls[0])
		if len(a.calls) > 1 {
			label += fmt.Sprintf(" +%d more", len(a.calls)-1)
		}
		if a.requester != "" {
			label = "agent " + a.requester + ": " + label
		}
		label = style.Truncate(label, 80)
		m.pushNotice("approval needed: " + label)
		m.signalHiddenLocked(signalApprovalNeeded, label)
	}
}

func (m *replModel) resolveApprovalLocked(a *approvalState, results []bool) {
	if m.approval == a {
		m.approval = nil
	} else {
		index := slices.Index(m.approvalQueue, a)
		if index == -1 {
			return // An answer, cancellation, or shutdown already resolved it.
		}
		m.approvalQueue = slices.Delete(m.approvalQueue, index, index+1)
	}
	replyApproval(a, results)
	m.advanceApprovalLocked()
}

func (m *replModel) denyApprovalLocked() {
	if m.approval != nil {
		replyApproval(m.approval, turnui.DenyToolCalls(m.approval.calls))
		m.approval = nil
	}
	for _, a := range m.approvalQueue {
		replyApproval(a, turnui.DenyToolCalls(a.calls))
	}
	m.approvalQueue = nil
}

func (m *replModel) hasApprovalRequest(a *approvalState) bool {
	return a != nil && (m.approval == a || slices.Contains(m.approvalQueue, a))
}

func (m *replModel) memberApproval(id string) *approvalState {
	if m.approval != nil && m.approval.requester == id {
		return m.approval
	}
	for _, a := range m.approvalQueue {
		if a.requester == id {
			return a
		}
	}
	return nil
}

// Reasoning can coalesce across successful tool rounds. Snapshot that accepted
// prefix rather than labeling the entire shared disclosure as discarded.
type tuiModelAttempt struct {
	output bool
	prior  *reasoningRecord
	shared reasoningRecord
	owned  []int64
}

func (*gotuiTurnUI) SupportsAttemptRecovery() bool { return true }

func (t *gotuiTurnUI) ModelAttemptStarted(_, _ int) {
	t.model.mu.Lock()
	defer t.model.mu.Unlock()
	if !t.acceptingLocked() {
		return
	}
	m := t.model
	// A request ends the answer before it. A coordinator answers, waits for
	// its agents and answers again, with only hidden messages between: what
	// the model says next is another message, a block of its own as it is
	// when the session is opened again.
	m.finishAssistantBlock("")
	m.pauseThinkingSegment()
	m.beginTurnStep()
	t.attempt = tuiModelAttempt{}
	if record := m.currentReasoningRecord(); record != nil {
		copy := *record
		copy.tail = slices.Clone(record.tail)
		copy.segments = slices.Clone(record.segments)
		t.attempt.prior = &copy
	}
	m.retry = turnfmt.RetryStatus{}
}

func (t *gotuiTurnUI) appendAttemptThinking(chunk string) {
	m := t.model
	segmentBreak := m.thinkingSegmentBreak
	m.appendThinking(chunk)
	if chunk == "" {
		return
	}
	t.attempt.output = true
	record := m.currentReasoningRecord()
	if record == nil {
		return
	}
	if prior := t.attempt.prior; prior != nil && prior.id == record.id {
		appendReasoningTail(&t.attempt.shared, chunk, segmentBreak)
	} else if !slices.Contains(t.attempt.owned, record.id) {
		t.attempt.owned = append(t.attempt.owned, record.id)
	}
}

func (t *gotuiTurnUI) ModelAttemptAborted(_, attempt int, _ error) {
	t.model.mu.Lock()
	defer t.model.mu.Unlock()
	if !t.activeLocked() {
		return
	}
	m := t.model
	m.finishAssistantBlock("") // attempt labels must not set outcomeLabeled
	m.finishThinkingSegment()
	for _, id := range t.attempt.owned {
		if record := m.reasoningRecords.get(id); record != nil {
			record.unsaved, record.complete, record.active = true, true, false
			m.markReasoningDirty(record)
		}
	}
	if prior := t.attempt.prior; prior != nil {
		if record := m.reasoningRecords.get(prior.id); record != nil {
			t.attempt.shared.elapsed = max(0, record.elapsed-prior.elapsed)
			// Preserve its current position: peer notices or display operations
			// may have moved entries while the provider was streaming.
			anchor := record.transcriptAnchor
			*record = *prior
			record.transcriptAnchor = anchor
			record.complete, record.active = true, false
			m.markReasoningDirty(record)
		}
		if len(t.attempt.shared.tail) > 0 {
			record := m.newReasoningRecord(true)
			m.turnReasoningIDs = append(m.turnReasoningIDs, record.id)
			m.appendReasoningTail(record, string(t.attempt.shared.tail), false)
			record.tailPrefix = t.attempt.shared.tailPrefix
			record.addThinkingTime(t.attempt.shared.elapsed)
			record.tailCut = record.tailCut || t.attempt.shared.tailCut
			record.unsaved = true
			m.markReasoningDirty(record)
		}
	}
	if t.attempt.output {
		// Append a boundary; never truncate a suffix containing peer notices,
		// completed tools, or image receipts from accepted earlier rounds.
		m.appendLine("  " + style.Styled(turnfmt.DiscardedAttemptLabel(attempt), "muted", ""))
		m.turnHasOutput = true
	}
	t.attempt = tuiModelAttempt{}
	m.state, m.toolName = turnfmt.StateWaiting, ""
}

func (t *gotuiTurnUI) ModelRetry(event llm.RetryEvent) {
	t.model.mu.Lock()
	defer t.model.mu.Unlock()
	if !t.activeLocked() {
		return
	}
	t.model.retry.Update(event)
	if event.Waiting {
		t.model.pauseThinkingSegment()
		t.model.state, t.model.toolName = turnfmt.StateWaiting, ""
	}
}
