package main

import (
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
)

type turnDockState struct {
	visible      bool
	settled      bool
	outcome      turnOutcome
	elapsed      time.Duration
	elapsedKnown bool
	inputTokens  int
	outputTokens int
	estimated    bool
	cost         turnCost
	throughput   turnThroughput
	cache        turnCacheUsage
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
func (m *replModel) activitySummaryFor(dock turnDockState) turnActivitySummary {
	s := turnActivitySummary{Tools: m.toolRowCount(dock.toolIDs), Agents: m.agentCounts(dock.toolIDs), Outcome: dock.outcome, Elapsed: m.turnDockElapsedFor(dock), In: dock.inputTokens, Out: dock.outputTokens, Cost: dock.cost}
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

func (m *replModel) liveTurnAggregate() (turnAggregateSnapshot, bool) {
	if m.turnAgg == nil {
		return turnAggregateSnapshot{}, false
	}
	return m.turnAgg.snapshot(), true
}

func (m *replModel) startTurnDock() {
	m.turnDock = turnDockState{visible: !m.quiet, elapsedKnown: true}
	m.lastThroughput = turnThroughput{}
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
	if snap, ok := m.liveTurnAggregate(); ok && (snap.in > 0 || snap.out > 0 || snap.cost.known || snap.throughput.known) {
		m.turnDock.inputTokens = snap.in
		m.turnDock.outputTokens = snap.out
		m.turnDock.estimated = snap.estimated
		m.turnDock.cost = snap.cost
		m.turnDock.throughput = snap.throughput
		m.lastIn = snap.in
		m.lastOut = snap.out
		m.lastEstimated = snap.estimated
		m.lastCost = snap.cost
		m.lastThroughput = snap.throughput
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
func (m *replModel) turnDockStatusFields(dock turnDockState) []turnDockField {
	var fields []turnDockField
	if dock.settled && dock.elapsedKnown {
		fields = append(fields, turnOutcomeField(dock.outcome, formatElapsed(m.turnDockElapsedFor(dock))))
	} else if dock.settled && dock.outcome != turnOutcomeNone {
		fields = append(fields, turnOutcomeField(dock.outcome, ""))
	}
	return fields
}

func (m *replModel) setHydratedTurnDock(reasoning *reasoningRecord, tools *toolDisclosureRecord, in, out int) {
	m.turnDock = turnDockState{
		visible:      !m.quiet,
		settled:      true,
		outcome:      turnOutcomeDone,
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

func (m *replModel) turnDockRow(width int) (string, []turnDockPlacement) {
	if !m.turnDock.visible || width <= 0 {
		return "", nil
	}
	return m.turnDockRowFor(m.turnDock, width)
}

func (m *replModel) turnDockRowFor(dock turnDockState, width int) (string, []turnDockPlacement) {
	return renderTurnActivityRow(m.turnDockStatusFields(dock), width)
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
	if len(fields) == 0 || (len(fields) == 1 && fields[0].outcome == turnOutcomeDone && fields[0].elapsed == "") {
		m.clearTurnDock()
		return
	}
	if m.attachDockToPrompt(dock) {
		m.clearTurnDock()
		return
	}
	text, _ := renderTurnActivityRow(fields, m.disclosureLayoutWidth(0))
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
			m.visual.invalidate()
			return true
		}
	}
	return false
}

// promptTrailerField is the right field of a settled turn's prompt row: the
// turn's elapsed time, with its outcome when that was not success. Empty
// for a settled turn with nothing to say.
func (m *replModel) promptTrailerField(dock turnDockState) turnDockField {
	elapsed := ""
	if dock.elapsedKnown {
		elapsed = formatElapsed(m.turnDockElapsedFor(dock))
	}
	if dock.outcome == turnOutcomeDone {
		return turnDockField{raw: elapsed, rendered: style.Styled(elapsed, "muted", ""), elapsed: elapsed}
	}
	return turnOutcomeField(dock.outcome, elapsed)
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
			if snap, ok := m.liveTurnAggregate(); ok && (snap.in > 0 || snap.out > 0 || snap.cost.known || snap.throughput.known) {
				live.inputTokens = snap.in
				live.outputTokens = snap.out
				live.estimated = snap.estimated
				live.cost = snap.cost
				live.throughput = snap.throughput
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
		parts = append(parts, formatElapsed(dock.elapsed))
	}
	if field, ok := turnTokenField(dock.inputTokens, dock.outputTokens, dock.estimated); ok {
		parts = append(parts, field.raw)
	}
	if field, ok := turnTokPerSecField(dock.throughput); ok {
		parts = append(parts, field.raw)
	}
	if field, ok := turnCacheField(dock.cache); ok {
		parts = append(parts, field.raw)
	}
	if field, ok := turnCostField(dock.cost); ok {
		parts = append(parts, field.raw)
	}
	return strings.Join(parts, " · ")
}
