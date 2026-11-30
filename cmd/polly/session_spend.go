package main

import (
	"sync"

	"github.com/alexschlessinger/pollytool/llm"
)

// sessionSpend totals what a session has cost since this process opened it:
// its settled turns, the turn in flight, and every model call its swarm
// members made. Members report from their own goroutines, so all access goes
// through the mutex. Spend that could be neither billed nor priced counts as
// nothing and marks the total as an estimate.
type sessionSpend struct {
	mu        sync.Mutex
	committed turnCost
	turn      turnCost
	// missing records spend that could be neither billed nor priced.
	missing bool
}

// plus sums two costs: known once either part is, estimated when either is.
func (c turnCost) plus(o turnCost) turnCost {
	return turnCost{usd: c.usd + o.usd, known: c.known || o.known, estimated: c.estimated || o.estimated}
}

// add counts one finished model call.
func (s *sessionSpend) add(c turnCost) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addLocked(c)
}

func (s *sessionSpend) addLocked(c turnCost) {
	if c.known {
		s.committed = s.committed.plus(c)
	} else {
		s.missing = true
	}
}

// observeTurn replaces the in-flight parent turn's cost with its latest value.
func (s *sessionSpend) observeTurn(c turnCost) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turn = c
}

// finishTurn counts a parent turn's final cost in place of its in-flight
// value. spent reports whether the turn used any tokens, so a turn that never
// reached the model does not make the total an estimate.
func (s *sessionSpend) finishTurn(c turnCost, spent bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turn = turnCost{}
	if c.known || spent {
		s.addLocked(c)
	}
}

// total returns the session's spend so far, including the turn in flight.
func (s *sessionSpend) total() turnCost {
	if s == nil {
		return turnCost{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.committed.plus(s.turn)
	t.estimated = t.estimated || t.known && s.missing
	return t
}

// memberSpend prices a swarm member's model calls into the parent session's
// spend: the provider-billed cost when one is reported, otherwise the
// member model's advertised rates. Rates are looked up on the first call that
// needs them. A member's callbacks run on one goroutine at a time.
type memberSpend struct {
	spend  *sessionSpend
	rates  func() turnRates
	loaded bool
	cached turnRates
	last   llm.UsageUpdate
	// modelRates prices a compaction summary on a model of its own, looked
	// up once a model (see summaryRates).
	modelRates func(model string) turnRates
	summary    map[string]turnRates
}

// compaction counts what a compaction summary on model, or on the member's
// own ("") cost the member.
func (m *memberSpend) compaction(model string, u llm.UsageUpdate) {
	m.recordCompaction(model, u)
}

func (m *memberSpend) recordCompaction(model string, u llm.UsageUpdate) turnCost {
	var rates turnRates
	switch {
	case model == "":
		rates = m.memberRates()
	case m.modelRates != nil:
		rates = m.summaryRates(model)
	}
	cost := priceUsage(rates, u.ReportedCostUSD, u.CostReported, u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, u.CacheWriteInputTokens)
	m.spend.add(cost)
	return cost
}

// summaryRates is the rates of a compaction model, looked up once.
func (m *memberSpend) summaryRates(model string) turnRates {
	rates, ok := m.summary[model]
	if !ok {
		rates = m.modelRates(model)
		if m.summary == nil {
			m.summary = map[string]turnRates{}
		}
		m.summary[model] = rates
	}
	return rates
}

func (m *memberSpend) beginAttempt() {
	m.last = llm.UsageUpdate{}
}

func (m *memberSpend) abortAttempt() {
	_, _, _, _ = m.recordAbortAttempt()
}

func (m *memberSpend) recordAbortAttempt() (in, out int, cost turnCost, missing bool) {
	// Only observed usage is chargeable. A failed attempt without usage is
	// unknown, not a free model call.
	if !m.last.CostReported && m.last.InputTokens == 0 && m.last.OutputTokens == 0 {
		m.spend.add(turnCost{})
		m.last = llm.UsageUpdate{}
		return 0, 0, turnCost{}, true
	}
	in, out = m.last.InputTokens, m.last.OutputTokens
	cost = m.recordIteration(0, in, out)
	return in, out, cost, !cost.known
}

func (m *memberSpend) progress(u llm.UsageUpdate) {
	_ = m.recordProgress(u)
}

func (m *memberSpend) recordProgress(u llm.UsageUpdate) turnCost {
	m.last = u
	if !u.CostReported && u.InputTokens <= 0 && u.OutputTokens <= 0 {
		return turnCost{}
	}
	return priceUsage(m.memberRates(), u.ReportedCostUSD, u.CostReported, u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, u.CacheWriteInputTokens)
}

func (m *memberSpend) iteration(iter, in, out int) {
	_ = m.recordIteration(iter, in, out)
}

func (m *memberSpend) recordIteration(_, in, out int) turnCost {
	last := m.last
	m.last = llm.UsageUpdate{}
	switch {
	case last.CostReported:
		cost := turnCost{usd: last.ReportedCostUSD, known: true}
		m.spend.add(cost)
		return cost
	case in <= 0 && out <= 0:
		return turnCost{}
	default:
		rates := m.memberRates()
		if !rates.known {
			m.spend.add(turnCost{})
			return turnCost{}
		}
		cost := turnCost{usd: rates.cost(in, out, last.CacheReadInputTokens, last.CacheWriteInputTokens), known: true, estimated: true}
		m.spend.add(cost)
		return cost
	}
}

// memberRates is the member model's rates, looked up once.
func (m *memberSpend) memberRates() turnRates {
	if !m.loaded {
		m.cached, m.loaded = m.rates(), true
	}
	return m.cached
}
