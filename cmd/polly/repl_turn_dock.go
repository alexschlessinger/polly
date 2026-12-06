package main

import (
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
)

type turnDockState struct {
	visible      bool
	settled      bool
	outcome      turnfmt.Outcome
	elapsed      time.Duration
	elapsedKnown bool
	inputTokens  int
	outputTokens int
	estimated    bool
	cost         turnfmt.Cost
	throughput   turnfmt.Throughput
	cache        turnfmt.CacheUsage
	reasoningIDs []int64 // every reasoning record opened during the turn
	toolIDs      []int64 // every tool disclosure opened during the turn
}

// turnTrailerRecord is the settled status row a turn leaves in the
// transcript: outcome, elapsed time, tokens, and cost. The turn's activity stays
// inline where it ran, with its own disclosures.
type turnTrailerRecord struct {
	transcriptAnchor
	dock turnDockState
}

// activityRowHeader is the collapsed activity row for one disclosure: the
// accent triangle, then the muted label.
func activityRowHeader(glyph, label string) string {
	return style.Styled(glyph, "accent", "bold") + " " + style.Styled(label, "muted", "")
}

// toolRowCount counts the ordinary (non-agent) tool rows behind a set of
// disclosures; the Tools label and the child summary both report it.
func (m *replModel) toolRowCount(ids []int64) int {
	total := 0
	for _, id := range ids {
		if record := m.toolDisclosures.get(id); record != nil {
			total += len(ordinaryToolRows(record.rows))
		}
	}
	return total
}

// activitySummaryFor is the TUI side of the parity seam with the one-shot
// frontend: both account a turn's activity the same way.
func (m *replModel) activitySummaryFor(dock turnDockState) turnfmt.ActivitySummary {
	s := turnfmt.ActivitySummary{Tools: m.toolRowCount(dock.toolIDs), Agents: m.agentCounts(dock.toolIDs), Outcome: dock.outcome, Elapsed: m.turnDockElapsedFor(dock), In: dock.inputTokens, Out: dock.outputTokens, Cost: dock.cost}
	for _, id := range dock.toolIDs {
		if record := m.toolDisclosures.get(id); record != nil {
			for _, row := range record.rows {
				s.Images += len(row.inspectionImages)
			}
		}
	}
	for _, id := range dock.reasoningIDs {
		record := m.reasoningRecords.get(id)
		if record == nil || len(record.tail) == 0 {
			continue
		}
		s.Reasoned = true
		s.Thought += record.elapsed
		if record.active && !m.thinkingSegmentStart.IsZero() && record.id == m.turnReasoningID {
			s.Thought += time.Since(m.thinkingSegmentStart)
		}
	}
	return s
}

func (m *replModel) liveTurnAggregate() (turnfmt.AggregateSnapshot, bool) {
	if m.turnAgg == nil {
		return turnfmt.AggregateSnapshot{}, false
	}
	return m.turnAgg.Snapshot(), true
}

func (m *replModel) startTurnDock() {
	m.turnDock = turnDockState{visible: !m.quiet, elapsedKnown: true}
	m.lastThroughput = turnfmt.Throughput{}
	// The turn binds its own aggregate once its request is prepared. One
	// that fails before then must not settle with the last turn's totals.
	m.turnAgg = nil
}

func (m *replModel) settleTurnDock() {
	if !m.turnDock.visible {
		return
	}
	m.turnDock.settled = true
	m.turnDock.outcome = m.lastOutcome
	m.turnDock.elapsed = m.lastElapsed
	m.turnDock.elapsedKnown = true
	m.turnDock.inputTokens = m.lastIn
	m.turnDock.outputTokens = m.lastOut
	m.turnDock.estimated = m.lastEstimated
	m.turnDock.cost = m.lastCost
	m.turnDock.throughput = m.lastThroughput
	if snap, ok := m.liveTurnAggregate(); ok && (snap.In > 0 || snap.Out > 0 || snap.Cost.Known || snap.Throughput.Known) {
		m.turnDock.inputTokens = snap.In
		m.turnDock.outputTokens = snap.Out
		m.turnDock.estimated = snap.Estimated
		m.turnDock.cost = snap.Cost
		m.turnDock.throughput = snap.Throughput
		m.lastIn = snap.In
		m.lastOut = snap.Out
		m.lastEstimated = snap.Estimated
		m.lastCost = snap.Cost
		m.lastThroughput = snap.Throughput
	}
	if m.completion != nil {
		m.turnDock.cache = m.completion.Cache
	}
}

func (m *replModel) clearTurnDock() {
	m.turnDock = turnDockState{}
}

func (m *replModel) turnDockElapsedFor(dock turnDockState) time.Duration {
	if dock.settled {
		return dock.elapsed
	}
	if m.turnStarted.IsZero() {
		return 0
	}
	return time.Since(m.turnStarted)
}

// turnDockStatusFields is the status row of a settled turn that had no
// activity line to carry it: the outcome glyph with the final elapsed time.
// A running turn has no dock row: its clock lives in the status row at the
// lower left, and its tokens and cost in /context, so nothing is said twice.
func (m *replModel) turnDockStatusFields(dock turnDockState) []turnfmt.DockField {
	var fields []turnfmt.DockField
	if dock.settled && dock.elapsedKnown {
		fields = append(fields, turnfmt.OutcomeField(dock.outcome, turnfmt.FormatElapsed(m.turnDockElapsedFor(dock))))
	} else if dock.settled && dock.outcome != turnfmt.OutcomeNone {
		fields = append(fields, turnfmt.OutcomeField(dock.outcome, ""))
	}
	return fields
}

func (m *replModel) setHydratedTurnDock(reasoning *reasoningRecord, tools *toolDisclosureRecord, in, out int) {
	m.turnDock = turnDockState{
		visible:      !m.quiet,
		settled:      true,
		outcome:      turnfmt.OutcomeDone,
		inputTokens:  in,
		outputTokens: out,
	}
	if reasoning != nil {
		m.turnDock.reasoningIDs = []int64{reasoning.id}
	}
	if tools != nil {
		m.turnDock.toolIDs = []int64{tools.id}
	}
}

func (m *replModel) turnDockRow(width int) (string, []turnfmt.DockPlacement) {
	if !m.turnDock.visible || width <= 0 {
		return "", nil
	}
	return m.turnDockRowFor(m.turnDock, width)
}

func (m *replModel) turnDockRowFor(dock turnDockState, width int) (string, []turnfmt.DockPlacement) {
	return turnfmt.RenderActivityRow(m.turnDockStatusFields(dock), width)
}

// attachTurnDockTrailer hands the settled turn to the prompt that started
// it, whose last text row then carries how long the turn took and, when it
// did not finish, how it ended. That is a fact about the turn, so it sits on
// the turn's own row: beside a chunk it would read as that chunk's time. A
// turn with no prompt row (an agent woken by mail, a display cleared while
// the turn ran) leaves a status row in the transcript instead. Either way a
// turn says something only with an elapsed time or an outcome other than
// success: a bare outcome glyph says nothing the reply did not. Tokens and
// cost live in /context.
func (m *replModel) attachTurnDockTrailer() {
	if !m.turnDock.visible || !m.turnDock.settled {
		m.clearTurnDock()
		return
	}
	dock := m.turnDock
	m.settledDock = dock
	fields := m.turnDockStatusFields(dock)
	if len(fields) == 0 || (len(fields) == 1 && fields[0].Outcome == turnfmt.OutcomeDone && fields[0].Elapsed == "") {
		m.clearTurnDock()
		return
	}
	if m.attachDockToPrompt(dock) {
		m.clearTurnDock()
		return
	}
	text, _ := turnfmt.RenderActivityRow(fields, m.disclosureLayoutWidth(0))
	if text == "" {
		m.clearTurnDock()
		return
	}
	m.appendLine(text)
	m.turnTrailers.add(&turnTrailerRecord{dock: dock}, len(m.transcript)-1)
	m.clearTurnDock()
}

// attachDockToPrompt gives the settled dock to the echoed prompt of the turn
// that just ran, and reports whether there was one. The layout reads it back
// as the prompt row's right field.
func (m *replModel) attachDockToPrompt(dock turnDockState) bool {
	if m.activityTurn == 0 {
		return false
	}
	for i := len(m.transcript) - 1; i >= 0; i-- {
		if entry := &m.transcript[i]; entry.promptTurn == m.activityTurn {
			entry.trailer = &dock
			m.visual.invalidateEntriesFrom(i)
			return true
		}
	}
	return false
}

// promptTrailerField is the right field of a settled turn's prompt row: the
// turn's elapsed time, with its outcome when that was not success. Empty
// for a settled turn with nothing to say.
func (m *replModel) promptTrailerField(dock turnDockState) turnfmt.DockField {
	elapsed := ""
	if dock.elapsedKnown {
		elapsed = turnfmt.FormatElapsed(m.turnDockElapsedFor(dock))
	}
	if dock.outcome == turnfmt.OutcomeDone {
		return turnfmt.DockField{Raw: elapsed, Rendered: style.Styled(elapsed, "muted", ""), Elapsed: elapsed}
	}
	return turnfmt.OutcomeField(dock.outcome, elapsed)
}

// lastTurnSummary is the latest turn as /context reports it: the elapsed
// time, the total tokens in and out across parent and agents, aggregate tok/s,
// the cache rate and the total turn cost, as far as they are known. A running
// turn that has reported tokens is the latest; else the last settled one.
// Empty until a turn has reported tokens.
func (m *replModel) lastTurnSummary() string {
	dock := m.settledDock
	if m.turnDock.visible {
		live := m.turnDock
		if !live.settled {
			if snap, ok := m.liveTurnAggregate(); ok && (snap.In > 0 || snap.Out > 0 || snap.Cost.Known || snap.Throughput.Known) {
				live.inputTokens = snap.In
				live.outputTokens = snap.Out
				live.estimated = snap.Estimated
				live.cost = snap.Cost
				live.throughput = snap.Throughput
			}
		}
		if live.settled || live.inputTokens > 0 || live.outputTokens > 0 {
			dock = live
		}
	}
	if dock.inputTokens <= 0 && dock.outputTokens <= 0 {
		return ""
	}
	parts := []string{}
	if dock.settled && dock.elapsedKnown && dock.elapsed > 0 {
		parts = append(parts, turnfmt.FormatElapsed(dock.elapsed))
	}
	if field, ok := turnfmt.TokenField(dock.inputTokens, dock.outputTokens, dock.estimated); ok {
		parts = append(parts, field.Raw)
	}
	if field, ok := turnfmt.TokPerSecField(dock.throughput); ok {
		parts = append(parts, field.Raw)
	}
	if field, ok := turnfmt.CacheField(dock.cache); ok {
		parts = append(parts, field.Raw)
	}
	if field, ok := turnfmt.CostField(dock.cost); ok {
		parts = append(parts, field.Raw)
	}
	return strings.Join(parts, " · ")
}
