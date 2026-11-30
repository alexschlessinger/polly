package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/swarm"
	"github.com/alexschlessinger/pollytool/tools"
)

// turnCompletion describes the whole turn, including persistence and output.
// It is distinct from finishing an assistant text segment.
type turnCompletion struct {
	Reason        messages.StopReason
	Err           error
	Elapsed       time.Duration
	ProgressSaved bool
	Cache         turnCacheUsage
}

func (c turnCompletion) outcome() turnOutcome {
	if activityCanceled(c.Err) {
		return turnOutcomeCanceled
	}
	if retryPauseError(c.Err) {
		return turnOutcomePaused
	}
	if c.Err != nil && !llm.IsIterationLimit(c.Err) {
		return turnOutcomeFailed
	}
	if c.Reason == messages.StopReasonMaxTokens || c.Reason == messages.StopReasonMaxIterations || llm.IsIterationLimit(c.Err) {
		return turnOutcomeIncomplete
	}
	return turnOutcomeDone
}

func activityCanceled(err error) bool {
	var signal *shutdownSignal
	return errors.Is(err, context.Canceled) || errors.As(err, &signal)
}

func toolActivityOutcome(denied bool, err error) string {
	var toolErr *tools.ToolError
	switch {
	case denied:
		return "denied"
	case activityCanceled(err):
		return "canceled"
	case retryPauseError(err):
		return retryPausedLabel
	case llm.IsIterationLimit(err) || errors.As(err, &toolErr) && toolErr.Code == "ITERATION_LIMIT":
		return "paused · iteration limit"
	case err != nil:
		return "failed"
	default:
		return "done"
	}
}

func turnOutcomeLabel(outcome turnOutcome) string {
	switch outcome {
	case turnOutcomeCanceled:
		return "canceled"
	case turnOutcomeFailed:
		return "failed"
	case turnOutcomePaused:
		return retryPausedLabel
	case turnOutcomeIncomplete:
		return "incomplete"
	default:
		return "done"
	}
}

// These values describe parent-turn activity, independently of either UI's
// disclosure records, terminal rows, or child runtime ownership.
type turnActivitySummary struct {
	Reasoned   bool
	Thought    time.Duration
	Tools      int
	Images     int
	Agents     activityAgentCounts
	Outcome    turnOutcome
	Elapsed    time.Duration
	In, Out    int
	Cost       turnCost
	Throughput turnThroughput
}

// turnThroughput is the turn's aggregate active-generation output rate across
// the parent and any concurrent swarm/workflow/remote agents.
type turnThroughput struct {
	tokensPerSec float64
	known        bool
	estimated    bool
}

func formatTokPerSec(t turnThroughput) string {
	if !t.known || t.tokensPerSec <= 0 {
		return ""
	}
	mark := estimateMark(t.estimated)
	switch {
	case t.tokensPerSec < 10:
		return fmt.Sprintf("%s%.1f tok/s", mark, t.tokensPerSec)
	case t.tokensPerSec < 1000:
		return fmt.Sprintf("%s%.0f tok/s", mark, math.Round(t.tokensPerSec))
	default:
		return fmt.Sprintf("%s%.1fk tok/s", mark, t.tokensPerSec/1000)
	}
}

type activityAgentCounts struct {
	Total, Running, Failed, Canceled, Paused, Deferred int
}

// add counts an agent by its presentation. Interrupted and stopped members
// are paused; only launch-call outcomes can be canceled.
func (c *activityAgentCounts) add(p swarm.AgentPresentation) {
	c.Total++
	if p.Deferred {
		c.Deferred++
	}
	switch {
	case p.Busy:
		c.Running++
	case p.Outcome == "failed":
		c.Failed++
	case p.Lifecycle == swarm.LifecyclePaused:
		c.Paused++
	}
}

// addOutcome counts a launch call by its own word: the line UI's launches
// and rows that never attached to a member.
func (c *activityAgentCounts) addOutcome(word string, busy bool) {
	c.Total++
	switch {
	case busy:
		c.Running++
	case word == "failed", word == "denied":
		c.Failed++
	case word == "canceled":
		c.Canceled++
	case strings.HasPrefix(word, "paused"):
		c.Paused++
	}
}

// The agent loop is strictly sequential, so turn bookkeeping is
// last-writer-wins: the latest request's counted size owns context usage
// until the provider reports its input, which overwrites it. Peak input and
// total output accumulate across the turn's iterations.
//
// While an iteration streams, its input is the request's counted size until
// the provider reports usage, and its output is the larger of the reported
// count and an estimate from the streamed text. The iteration's close
// replaces both with the provider's final counts.
type turnUsage struct {
	// used is the latest request's size, estimated until a provider's
	// count covers it, against budget, how the agent sized the request.
	used             int
	estimated        bool
	budget           contextBudgetDetails
	peakIn, totalOut int
	totalIn          int
	compactionOut    int
	// Price completed calls individually: a billed retry must not hide an
	// earlier call whose tokens can only be estimated from rates.
	completedCost turnCost
	unpricedCost  bool

	requestIn                     int
	requestEstimated              bool
	liveReportedCost              float64
	liveCostReported              bool
	missingAttemptUsage           bool
	live                          bool
	liveIn                        int
	liveInReported                bool
	liveOutReported, liveOutGuess int
	liveCacheRead, liveCacheWrite int

	rates, compactRates turnRates
}

// project takes the size of the next request, in the provider's count where
// one covers it, against the budget the agent sized it to.
func (u *turnUsage) project(stats llm.ProjectionStats) {
	u.used, u.estimated = stats.CountedTokens, !stats.Counted
	u.budget = contextBudgetDetails{window: stats.Window, input: stats.Budget, response: stats.MaxTokens, learned: stats.Learned}
	u.requestIn, u.requestEstimated = stats.CountedTokens, !stats.Counted
	u.beginAttempt()
}

// beginAttempt clears provider fields and text estimates, even when a retry
// reuses the same projection. No usage from a discarded attempt is live again.
func (u *turnUsage) beginAttempt() {
	u.used, u.estimated = u.requestIn, u.requestEstimated
	u.live = true
	u.liveIn, u.liveInReported = u.requestIn, false
	u.liveOutReported, u.liveOutGuess = 0, 0
	u.liveCacheRead, u.liveCacheWrite = 0, 0
	u.liveReportedCost, u.liveCostReported = 0, false
}

// abortAttempt retains observed spend, not speculative text estimates. The
// agent includes the same usage in its content-free usage records at settlement.
func (u *turnUsage) abortAttempt() {
	if !u.live {
		return
	}
	if !u.liveCostReported && !u.liveInReported && u.liveOutReported == 0 {
		u.missingAttemptUsage = true
	}
	in := 0
	if u.liveInReported {
		in = u.liveIn
	}
	u.record(in, u.liveOutReported)
}

// streamed counts text the in-flight iteration produced toward its estimated
// output.
func (u *turnUsage) streamed(text string) {
	if u.live {
		u.liveOutGuess += messages.EstimatedStringTokens(text)
	}
}

// progress takes the provider's usage so far for the in-flight iteration.
func (u *turnUsage) progress(usage llm.UsageUpdate) {
	if !u.live {
		return
	}
	if usage.InputTokens > 0 {
		u.liveIn, u.liveInReported = usage.InputTokens, true
	}
	u.liveOutReported = usage.OutputTokens
	u.liveCacheRead, u.liveCacheWrite = usage.CacheReadInputTokens, usage.CacheWriteInputTokens
	u.liveReportedCost, u.liveCostReported = usage.ReportedCostUSD, usage.CostReported
}

func (u *turnUsage) record(in, out int) {
	if in > 0 {
		u.used, u.estimated = in, false
	}
	u.peakIn = max(u.peakIn, in)
	u.totalOut += out
	u.totalIn += in
	if u.live {
		u.addCost(priceUsage(u.rates, u.liveReportedCost, u.liveCostReported, in, out, u.liveCacheRead, u.liveCacheWrite))
	} else {
		u.addCost(priceUsage(u.rates, 0, false, in, out, 0, 0))
	}
	u.live = false
}

func (u *turnUsage) addCost(cost turnCost) {
	u.completedCost = u.completedCost.plus(cost)
	u.unpricedCost = u.unpricedCost || !cost.known
}

// compacted counts what a compaction summary on model spent; one the
// session's own model made ("") prices as the turn's requests do.
func (u *turnUsage) compacted(model string, usage llm.UsageUpdate) {
	u.totalIn += usage.InputTokens
	u.totalOut += usage.OutputTokens
	u.compactionOut += usage.OutputTokens
	rates := u.rates
	if model != "" {
		rates = u.compactRates
	}
	u.addCost(priceUsage(rates, usage.ReportedCostUSD, usage.CostReported, usage.InputTokens, usage.OutputTokens, usage.CacheReadInputTokens, usage.CacheWriteInputTokens))
}

// settle replaces the running tallies with the finished run's usage. Price
// each message separately: aggregate USD does not say which calls were billed.
func (u *turnUsage) settle(response *llm.AgentResponse) {
	usage := response.TokenUsage()
	u.live = false
	u.peakIn, u.totalOut, u.totalIn = usage.PeakInput, usage.TotalOutput, usage.TotalInput
	u.compactionOut = 0
	u.completedCost, u.unpricedCost = turnCost{}, false
	for _, msg := range response.AllMessages {
		if !msg.ReportsUsage() {
			continue
		}
		rates := u.rates
		// Only a summary's output is bookkeeping. A failed attempt's record
		// is output the model generated, in time the turn counted.
		if msg.IsCompactionUsage() {
			u.compactionOut += msg.GetOutputTokens()
		}
		if msg.IsUsageRecord() && msg.UsageModel() != "" {
			rates = u.compactRates
		}
		cost, reported := msg.GetReportedCost()
		u.addCost(priceUsage(rates, cost, reported, msg.GetInputTokens(), msg.GetOutputTokens(), msg.GetCacheReadInputTokens(), msg.GetCacheWriteInputTokens()))
	}
}

func (u *turnUsage) liveOut() int {
	return max(u.liveOutReported, u.liveOutGuess)
}

// tokens returns the status row's peak input and total output, and whether
// either includes an estimate for the in-flight iteration.
func (u *turnUsage) tokens() (in, out int, estimated bool) {
	in, out = u.peakIn, u.totalOut
	if u.live {
		in = max(in, u.liveIn)
		out += u.liveOut()
		estimated = !u.liveInReported || u.liveOutGuess > u.liveOutReported
	}
	return in, out, estimated
}

// totalTokens returns the turn's cumulative input and output consumption across
// all iterations (plus live in-flight estimates), separating non-compaction
// generated output so tok/s measures model generation speed rather than summary
// bookkeeping.
func (u *turnUsage) totalTokens() (in, out, genOut int, inEstimated, outEstimated bool) {
	in, out = u.totalIn, u.totalOut
	genOut = max(0, u.totalOut-u.compactionOut)
	if u.live {
		in += u.liveIn
		liveOut := u.liveOut()
		out += liveOut
		genOut += liveOut
		inEstimated = !u.liveInReported
		outEstimated = u.liveOutGuess > u.liveOutReported
	}
	return in, out, genOut, inEstimated, outEstimated
}

// cost returns the turn's cost: what its provider billed when it reported a
// cost, otherwise an estimate from the model's advertised rates, plus what
// its compaction summaries cost, priced the same way at the compaction
// model's. When only one of the two can be priced, its cost stands for the
// turn's, as an estimate.
func (u *turnUsage) cost() turnCost {
	total := u.completedCost
	missing := u.unpricedCost || u.missingAttemptUsage
	if u.live {
		live := priceUsage(u.rates, u.liveReportedCost, u.liveCostReported, u.liveIn, u.liveOut(), u.liveCacheRead, u.liveCacheWrite)
		total = total.plus(live)
		missing = missing || !live.known
	}
	total.estimated = total.estimated || (total.known && missing)
	return total
}

// priceUsage is what one call costs: reported when a provider billed it,
// otherwise rates' estimate, unknown without rates.
func priceUsage(rates turnRates, cost float64, reported bool, in, out, cacheRead, cacheWrite int) turnCost {
	if reported || cost > 0 {
		return turnCost{usd: cost, known: true}
	}
	if !rates.known {
		return turnCost{}
	}
	return turnCost{usd: rates.cost(in, out, cacheRead, cacheWrite), known: true, estimated: true}
}

// turnCacheUsage weights cache hits by all reported input tokens, not the
// largest context window. Missing cache accounting makes the rate unknown.
type turnCacheUsage struct {
	input, read       int
	reported, missing bool
}

func (c *turnCacheUsage) add(msg messages.ChatMessage) {
	if !msg.ReportsUsage() {
		return
	}
	input := msg.GetInputTokens()
	if input <= 0 {
		return
	}
	c.input += input
	if _, ok := msg.Metadata[messages.MetadataKeyCacheReadInputTokens]; !ok {
		c.missing = true
		return
	}
	c.reported = true
	c.read += msg.GetCacheReadInputTokens()
}

// Gate tok/s until enough active generation has accumulated to avoid noisy
// first-chunk spikes.
const (
	minThroughputDuration = 250 * time.Millisecond
	minThroughputTokens   = 10
)

// turnAggregateSnapshot is a point-in-time view of a turn's combined
// consumption (parent + every swarm/workflow/remote agent that ran in it) and
// aggregate active-generation throughput.
type turnAggregateSnapshot struct {
	in, out    int
	estimated  bool
	cost       turnCost
	throughput turnThroughput
}

type memberAggregate struct {
	committedIn, committedOut, committedGenOut int
	committedCost                              turnCost
	missingCost                                bool

	live            bool
	liveIn          int
	liveInReported  bool
	liveOutReported int
	liveOutGuess    int
	liveCost        turnCost
	liveCostMissing bool
	generating      bool
}

// turnAggregate rolls up live and settled consumption across the parent turn
// and every child agent running within it. Active generation time is tracked as
// the union of active generator intervals so tool execution, approvals, and
// retry waits never depress tok/s, while parallel workers naturally combine
// into aggregate output throughput.
type turnAggregate struct {
	mu  sync.Mutex
	now func() time.Time

	parentIn, parentOut, parentGenOut int
	parentInEst, parentOutEst         bool
	parentCost                        turnCost
	parentGenerating                  bool

	members map[string]*memberAggregate

	activeGenerators int
	genStarted       time.Time
	genElapsed       time.Duration
	finished         bool
}

func newTurnAggregate() *turnAggregate {
	return &turnAggregate{now: time.Now}
}

func (a *turnAggregate) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *turnAggregate) memberLocked(id string) *memberAggregate {
	if a.members == nil {
		a.members = make(map[string]*memberAggregate)
	}
	m, ok := a.members[id]
	if !ok {
		m = &memberAggregate{}
		a.members[id] = m
	}
	return m
}

func (a *turnAggregate) setGeneratingLocked(flag *bool, on bool) {
	if a.finished || *flag == on {
		return
	}
	t := a.clock()
	if on {
		*flag = true
		if a.activeGenerators == 0 {
			a.genStarted = t
		}
		a.activeGenerators++
		return
	}
	*flag = false
	if a.activeGenerators > 0 {
		a.activeGenerators--
		if a.activeGenerators == 0 && !a.genStarted.IsZero() {
			if delta := t.Sub(a.genStarted); delta > 0 {
				a.genElapsed += delta
			}
			a.genStarted = time.Time{}
		}
	}
}

func (a *turnAggregate) setParent(in, out, genOut int, inEst, outEst bool, cost turnCost) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.parentIn, a.parentOut, a.parentGenOut = in, out, genOut
	a.parentInEst, a.parentOutEst = inEst, outEst
	a.parentCost = cost
}

func (a *turnAggregate) parentBeginAttempt() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.setGeneratingLocked(&a.parentGenerating, false)
}

func (a *turnAggregate) parentGeneratingStart() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.setGeneratingLocked(&a.parentGenerating, true)
}

func (a *turnAggregate) parentGeneratingPause() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.setGeneratingLocked(&a.parentGenerating, false)
}

func (a *turnAggregate) memberBeginAttempt(id string) {
	if a == nil || id == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.memberLocked(id)
	a.setGeneratingLocked(&m.generating, false)
	m.live = true
	m.liveIn, m.liveInReported = 0, false
	m.liveOutReported, m.liveOutGuess = 0, 0
	m.liveCost, m.liveCostMissing = turnCost{}, false
}

func (a *turnAggregate) memberStreamed(id, text string) {
	if a == nil || id == "" || text == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.memberLocked(id)
	m.live = true
	m.liveOutGuess += messages.EstimatedStringTokens(text)
	a.setGeneratingLocked(&m.generating, true)
}

func (a *turnAggregate) memberProgress(id string, usage llm.UsageUpdate, cost turnCost) {
	if a == nil || id == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.memberLocked(id)
	m.live = true
	if usage.InputTokens > 0 {
		m.liveIn, m.liveInReported = usage.InputTokens, true
	}
	if usage.OutputTokens > m.liveOutReported {
		m.liveOutReported = usage.OutputTokens
	}
	m.liveCost = cost
	m.liveCostMissing = !cost.known && (usage.InputTokens > 0 || usage.OutputTokens > 0)
}

func (a *turnAggregate) memberPauseGen(id string) {
	if a == nil || id == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if m := a.members[id]; m != nil {
		a.setGeneratingLocked(&m.generating, false)
	}
}

func (a *turnAggregate) memberIteration(id string, in, out int, cost turnCost) {
	if a == nil || id == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.memberLocked(id)
	a.setGeneratingLocked(&m.generating, false)
	m.committedIn += in
	m.committedOut += out
	m.committedGenOut += out
	if cost.known {
		m.committedCost = m.committedCost.plus(cost)
	} else if in > 0 || out > 0 {
		m.missingCost = true
	}
	m.live = false
	m.liveIn, m.liveInReported = 0, false
	m.liveOutReported, m.liveOutGuess = 0, 0
	m.liveCost, m.liveCostMissing = turnCost{}, false
}

func (a *turnAggregate) memberAbortAttempt(id string, in, out int, cost turnCost, missing bool) {
	if a == nil || id == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.memberLocked(id)
	a.setGeneratingLocked(&m.generating, false)
	m.committedIn += in
	m.committedOut += out
	m.committedGenOut += out
	if cost.known {
		m.committedCost = m.committedCost.plus(cost)
	} else if missing {
		m.missingCost = true
	}
	m.live = false
	m.liveIn, m.liveInReported = 0, false
	m.liveOutReported, m.liveOutGuess = 0, 0
	m.liveCost, m.liveCostMissing = turnCost{}, false
}

func (a *turnAggregate) memberCompaction(id string, in, out int, cost turnCost) {
	if a == nil || id == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.memberLocked(id)
	m.committedIn += in
	m.committedOut += out
	if cost.known {
		m.committedCost = m.committedCost.plus(cost)
	} else if in > 0 || out > 0 {
		m.missingCost = true
	}
}

// unseenMembers keys what reconcileMembers adds: usage of agents whose events
// never arrived. No agent id is empty-prefixed, so it cannot collide.
const unseenMembers = "\x00unseen"

// reconcileMembers tops the members' totals up to in and out, what the
// finished turn's own record says its agents used. A view that attached late
// or lost its connection while an agent ran never saw that agent's events, so
// the live tallies fall short. The shortfall joins the totals but not the
// generated output: the time it took to generate went unseen too, and
// counting one without the other would inflate tok/s.
func (a *turnAggregate) reconcileMembers(in, out int) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, m := range a.members {
		in -= m.committedIn
		out -= m.committedOut
		if m.live {
			in -= m.liveIn
			out -= max(m.liveOutReported, m.liveOutGuess)
		}
	}
	in, out = max(in, 0), max(out, 0)
	if in == 0 && out == 0 {
		return
	}
	m := a.memberLocked(unseenMembers)
	m.committedIn += in
	m.committedOut += out
	m.missingCost = true
}

func (a *turnAggregate) memberTokens(id string) (in, out int) {
	if a == nil || id == "" {
		return 0, 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.members[id]
	if m == nil {
		return 0, 0
	}
	in, out = m.committedIn, m.committedOut
	if m.live {
		in += m.liveIn
		out += max(m.liveOutReported, m.liveOutGuess)
	}
	return in, out
}

func (a *turnAggregate) finish() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.setGeneratingLocked(&a.parentGenerating, false)
	for _, m := range a.members {
		a.setGeneratingLocked(&m.generating, false)
	}
	a.finished = true
}

func (a *turnAggregate) snapshot() turnAggregateSnapshot {
	if a == nil {
		return turnAggregateSnapshot{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	in, out, genOut := a.parentIn, a.parentOut, a.parentGenOut
	inEst, outEst := a.parentInEst, a.parentOutEst
	cost := a.parentCost
	missingCost := !a.parentCost.known && (a.parentIn > 0 || a.parentOut > 0)

	for _, m := range a.members {
		in += m.committedIn
		out += m.committedOut
		genOut += m.committedGenOut
		cost = cost.plus(m.committedCost)
		missingCost = missingCost || m.missingCost
		if m.live {
			liveOut := max(m.liveOutReported, m.liveOutGuess)
			in += m.liveIn
			out += liveOut
			genOut += liveOut
			if m.liveIn > 0 && !m.liveInReported {
				inEst = true
			}
			if m.liveOutGuess > m.liveOutReported {
				outEst = true
			}
			cost = cost.plus(m.liveCost)
			missingCost = missingCost || m.liveCostMissing
		}
	}
	if cost.known && missingCost {
		cost.estimated = true
	}

	elapsed := a.genElapsed
	if !a.finished && a.activeGenerators > 0 && !a.genStarted.IsZero() {
		if delta := a.clock().Sub(a.genStarted); delta > 0 {
			elapsed += delta
		}
	}
	var tp turnThroughput
	if elapsed >= minThroughputDuration && genOut >= minThroughputTokens {
		tp = turnThroughput{
			tokensPerSec: float64(genOut) / elapsed.Seconds(),
			known:        true,
			estimated:    outEst,
		}
	}
	return turnAggregateSnapshot{
		in:         in,
		out:        out,
		estimated:  inEst || outEst,
		cost:       cost,
		throughput: tp,
	}
}
