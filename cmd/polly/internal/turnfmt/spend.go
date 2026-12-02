package turnfmt

import (
	"sync"

	"github.com/alexschlessinger/pollytool/llm"
)

// SessionSpend totals what a session has cost since this process opened it:
// its settled turns, the turn in flight, and every model call its swarm
// members made. Members report from their own goroutines, so all access goes
// through the mutex. Spend that could be neither billed nor priced counts as
// nothing and marks the total as an estimate.
type SessionSpend struct {
	mu        sync.Mutex
	committed Cost
	turn      Cost
	// missing records spend that could be neither billed nor priced.
	missing bool
}

// Missing reports whether any unpriced spend has been recorded.
func (s *SessionSpend) Missing() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.missing
}

// Add counts one finished model call.
func (s *SessionSpend) Add(c Cost) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addLocked(c)
}

func (s *SessionSpend) addLocked(c Cost) {
	if c.Known {
		s.committed = s.committed.Plus(c)
	} else {
		s.missing = true
	}
}

// ObserveTurn replaces the in-flight parent turn's cost with its latest value.
func (s *SessionSpend) ObserveTurn(c Cost) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turn = c
}

// FinishTurn counts a parent turn's final cost in place of its in-flight
// value. spent reports whether the turn used any tokens, so a turn that never
// reached the model does not make the total an estimate.
func (s *SessionSpend) FinishTurn(c Cost, spent bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turn = Cost{}
	if c.Known || spent {
		s.addLocked(c)
	}
}

// Total returns the session's spend so far, including the turn in flight.
func (s *SessionSpend) Total() Cost {
	if s == nil {
		return Cost{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.committed.Plus(s.turn)
	t.Estimated = t.Estimated || t.Known && s.missing
	return t
}

// MemberSpend prices a swarm member's model calls into the parent session's
// spend: the provider-billed cost when one is reported, otherwise the
// member model's advertised rates. Rates are looked up on the first call that
// needs them. A member's callbacks run on one goroutine at a time.
type MemberSpend struct {
	Spend  *SessionSpend
	Rates  func() Rates
	loaded bool
	cached Rates
	Last   llm.UsageUpdate
	// ModelRates prices a compaction summary on a model of its own, looked
	// up once a model (see summaryRates).
	ModelRates func(model string) Rates
	summary    map[string]Rates
}

// Compaction counts what a compaction summary on model, or on the member's
// own ("") cost the member.
func (m *MemberSpend) Compaction(model string, u llm.UsageUpdate) {
	m.RecordCompaction(model, u)
}

func (m *MemberSpend) RecordCompaction(model string, u llm.UsageUpdate) Cost {
	var rates Rates
	switch {
	case model == "":
		rates = m.memberRates()
	case m.ModelRates != nil:
		rates = m.summaryRates(model)
	}
	cost := priceUsage(rates, u.ReportedCostUSD, u.CostReported, u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, u.CacheWriteInputTokens)
	m.Spend.Add(cost)
	return cost
}

// summaryRates is the rates of a compaction model, looked up once.
func (m *MemberSpend) summaryRates(model string) Rates {
	rates, ok := m.summary[model]
	if !ok {
		rates = m.ModelRates(model)
		if m.summary == nil {
			m.summary = map[string]Rates{}
		}
		m.summary[model] = rates
	}
	return rates
}

func (m *MemberSpend) BeginAttempt() {
	m.Last = llm.UsageUpdate{}
}

func (m *MemberSpend) AbortAttempt() {
	_, _, _, _ = m.RecordAbortAttempt()
}

func (m *MemberSpend) RecordAbortAttempt() (in, out int, cost Cost, missing bool) {
	// Only observed usage is chargeable. A failed attempt without usage is
	// unknown, not a free model call.
	if !m.Last.CostReported && m.Last.InputTokens == 0 && m.Last.OutputTokens == 0 {
		m.Spend.Add(Cost{})
		m.Last = llm.UsageUpdate{}
		return 0, 0, Cost{}, true
	}
	in, out = m.Last.InputTokens, m.Last.OutputTokens
	cost = m.RecordIteration(0, in, out)
	return in, out, cost, !cost.Known
}

func (m *MemberSpend) Progress(u llm.UsageUpdate) {
	_ = m.RecordProgress(u)
}

func (m *MemberSpend) RecordProgress(u llm.UsageUpdate) Cost {
	m.Last = u
	if !u.CostReported && u.InputTokens <= 0 && u.OutputTokens <= 0 {
		return Cost{}
	}
	return priceUsage(m.memberRates(), u.ReportedCostUSD, u.CostReported, u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, u.CacheWriteInputTokens)
}

func (m *MemberSpend) Iteration(iter, in, out int) {
	_ = m.RecordIteration(iter, in, out)
}

func (m *MemberSpend) RecordIteration(_, in, out int) Cost {
	last := m.Last
	m.Last = llm.UsageUpdate{}
	switch {
	case last.CostReported:
		cost := Cost{USD: last.ReportedCostUSD, Known: true}
		m.Spend.Add(cost)
		return cost
	case in <= 0 && out <= 0:
		return Cost{}
	default:
		rates := m.memberRates()
		if !rates.Known {
			m.Spend.Add(Cost{})
			return Cost{}
		}
		cost := Cost{USD: rates.Cost(in, out, last.CacheReadInputTokens, last.CacheWriteInputTokens), Known: true, Estimated: true}
		m.Spend.Add(cost)
		return cost
	}
}

// memberRates is the member model's rates, looked up once.
func (m *MemberSpend) memberRates() Rates {
	if !m.loaded {
		m.cached, m.loaded = m.Rates(), true
	}
	return m.cached
}
