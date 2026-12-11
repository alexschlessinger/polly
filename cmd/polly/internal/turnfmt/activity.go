package turnfmt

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

// Completion describes the whole turn, including persistence and output. It is
// distinct from finishing an assistant text segment.
type Completion struct {
	Reason        messages.StopReason
	Err           error
	Elapsed       time.Duration
	ProgressSaved bool
	Cache         CacheUsage
}

func (c Completion) Outcome() Outcome {
	if ActivityCanceled(c.Err) {
		return OutcomeCanceled
	}
	if RetryPauseError(c.Err) {
		return OutcomePaused
	}
	if c.Err != nil && !llm.IsIterationLimit(c.Err) {
		return OutcomeFailed
	}
	if c.Reason == messages.StopReasonMaxTokens || c.Reason == messages.StopReasonMaxIterations || llm.IsIterationLimit(c.Err) {
		return OutcomeIncomplete
	}
	return OutcomeDone
}

// ShutdownSignalError is implemented by process shutdown signal errors so
// ActivityCanceled recognizes them without importing main's signal type.
type ShutdownSignalError interface {
	IsShutdownSignal() bool
}

func ActivityCanceled(err error) bool {
	var signal ShutdownSignalError
	return errors.Is(err, context.Canceled) || (errors.As(err, &signal) && signal.IsShutdownSignal())
}

func ToolActivityOutcome(denied bool, err error) string {
	var toolErr *tools.ToolError
	switch {
	case denied:
		return "denied"
	case ActivityCanceled(err):
		return "canceled"
	case RetryPauseError(err):
		return RetryPausedLabel
	case llm.IsIterationLimit(err) || errors.As(err, &toolErr) && toolErr.Code == "ITERATION_LIMIT":
		return "paused · iteration limit"
	case err != nil:
		return "failed"
	default:
		return "done"
	}
}

func OutcomeLabel(outcome Outcome) string {
	switch outcome {
	case OutcomeCanceled:
		return "canceled"
	case OutcomeFailed:
		return "failed"
	case OutcomePaused:
		return RetryPausedLabel
	case OutcomeIncomplete:
		return "incomplete"
	default:
		return "done"
	}
}

// ActivitySummary describes parent-turn activity independently of either UI's
// disclosure records, terminal rows, or child runtime ownership.
type ActivitySummary struct {
	Reasoned   bool
	Thought    time.Duration
	Tools      int
	Images     int
	Agents     AgentCounts
	Outcome    Outcome
	Elapsed    time.Duration
	In, Out    int
	Cost       Cost
	Throughput Throughput
}

// Throughput is the turn's aggregate active-generation output rate across the
// parent and any concurrent swarm/workflow/remote agents.
type Throughput struct {
	TokensPerSec float64
	Known        bool
	Estimated    bool
}

func FormatTokPerSec(t Throughput) string {
	if !t.Known || t.TokensPerSec <= 0 {
		return ""
	}
	mark := EstimateMark(t.Estimated)
	switch {
	case t.TokensPerSec < 9.95:
		return fmt.Sprintf("%s%.1f tok/s", mark, t.TokensPerSec)
	case t.TokensPerSec < 999.5:
		return fmt.Sprintf("%s%.0f tok/s", mark, math.Round(t.TokensPerSec))
	default:
		return fmt.Sprintf("%s%.1fk tok/s", mark, t.TokensPerSec/1000)
	}
}

type AgentCounts struct {
	Total, Running, Failed, Canceled, Paused, Deferred int
}

// Add counts an agent by its presentation. Interrupted and stopped members are
// paused; only launch-call outcomes can be canceled.
func (c *AgentCounts) Add(p swarm.AgentPresentation) {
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

// AddOutcome counts a launch call by its own word: the line UI's launches and
// rows that never attached to a member.
func (c *AgentCounts) AddOutcome(word string, busy bool) {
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

// Usage tracks per-turn request sizing, streaming estimates, cumulative tokens,
// and cost. The agent loop is strictly sequential, so turn bookkeeping is
// last-writer-wins: the latest request's counted size owns context usage until
// the provider reports its input, which overwrites it. Peak input and total
// output accumulate across the turn's iterations.
type Usage struct {
	// Used is the latest request's size, estimated until a provider's count
	// covers it, against Budget, how the agent sized the request.
	Used             int
	Estimated        bool
	Budget           BudgetDetails
	PeakIn, TotalOut int
	TotalIn          int
	compactionOut    int
	// Price completed calls individually: a billed retry must not hide an
	// earlier call whose tokens can only be estimated from rates.
	completedCost Cost
	unpricedCost  bool

	requestIn                     int
	requestEstimated              bool
	LiveReportedCost              float64
	liveCostReported              bool
	missingAttemptUsage           bool
	live                          bool
	LiveIn                        int
	LiveInReported                bool
	LiveOutReported, liveOutBytes int
	LiveCacheRead, liveCacheWrite int

	Rates, CompactRates Rates
}

// Project takes the size of the next request, in the provider's count where
// one covers it, against the budget the agent sized it to.
func (u *Usage) Project(stats llm.ProjectionStats) {
	u.Used, u.Estimated = stats.CountedTokens, !stats.Counted
	u.Budget = BudgetDetails{Window: stats.Window, Input: stats.Budget, Response: stats.MaxTokens, Learned: stats.Learned}
	u.requestIn, u.requestEstimated = stats.CountedTokens, !stats.Counted
	u.BeginAttempt()
}

// BeginAttempt clears provider fields and text estimates, even when a retry
// reuses the same projection. No usage from a discarded attempt is live again.
func (u *Usage) BeginAttempt() {
	u.Used, u.Estimated = u.requestIn, u.requestEstimated
	u.live = true
	u.LiveIn, u.LiveInReported = u.requestIn, false
	u.LiveOutReported, u.liveOutBytes = 0, 0
	u.LiveCacheRead, u.liveCacheWrite = 0, 0
	u.LiveReportedCost, u.liveCostReported = 0, false
}

// AbortAttempt retains observed spend, not speculative text estimates. The
// agent includes the same usage in its content-free usage records at settlement.
func (u *Usage) AbortAttempt() {
	if !u.live {
		return
	}
	if !u.liveCostReported && !u.LiveInReported && u.LiveOutReported == 0 {
		u.missingAttemptUsage = true
	}
	in := 0
	if u.LiveInReported {
		in = u.LiveIn
	}
	u.Record(in, u.LiveOutReported)
}

// EstimatedStreamedTokens converts accumulated streamed bytes into an
// estimated token count using the conventional 4-bytes-per-token prose ratio.
// Accumulating bytes across chunks avoids rounding up on every small SSE delta.
func EstimatedStreamedTokens(bytes int) int {
	if bytes <= 0 {
		return 0
	}
	return (bytes + 3) / 4
}

// Streamed counts text the in-flight iteration produced toward its estimated
// output.
func (u *Usage) Streamed(text string) {
	if u.live {
		u.liveOutBytes += len(text)
	}
}

// Progress takes the provider's usage so far for the in-flight iteration.
func (u *Usage) Progress(usage llm.UsageUpdate) {
	if !u.live {
		return
	}
	if usage.InputTokens > 0 {
		u.LiveIn, u.LiveInReported = usage.InputTokens, true
	}
	u.LiveOutReported = usage.OutputTokens
	u.LiveCacheRead, u.liveCacheWrite = usage.CacheReadInputTokens, usage.CacheWriteInputTokens
	u.LiveReportedCost, u.liveCostReported = usage.ReportedCostUSD, usage.CostReported
}

func (u *Usage) Record(in, out int) {
	if in > 0 {
		u.Used, u.Estimated = in, false
	}
	u.PeakIn = max(u.PeakIn, in)
	u.TotalOut += out
	u.TotalIn += in
	if u.live {
		u.addCost(priceUsage(u.Rates, u.LiveReportedCost, u.liveCostReported, in, out, u.LiveCacheRead, u.liveCacheWrite))
	} else {
		u.addCost(priceUsage(u.Rates, 0, false, in, out, 0, 0))
	}
	u.live = false
}

func (u *Usage) addCost(cost Cost) {
	u.completedCost = u.completedCost.Plus(cost)
	u.unpricedCost = u.unpricedCost || !cost.Known
}

// Compacted counts what a compaction summary on model spent; one the session's
// own model made ("") prices as the turn's requests do.
func (u *Usage) Compacted(model string, usage llm.UsageUpdate) {
	u.TotalIn += usage.InputTokens
	u.TotalOut += usage.OutputTokens
	u.compactionOut += usage.OutputTokens
	rates := u.Rates
	if model != "" {
		rates = u.CompactRates
	}
	u.addCost(priceUsage(rates, usage.ReportedCostUSD, usage.CostReported, usage.InputTokens, usage.OutputTokens, usage.CacheReadInputTokens, usage.CacheWriteInputTokens))
}

// Settle replaces the running tallies with the finished run's usage. Price
// each message separately: aggregate USD does not say which calls were billed.
func (u *Usage) Settle(response *llm.AgentResponse) {
	usage := response.TokenUsage()
	u.live = false
	u.PeakIn, u.TotalOut, u.TotalIn = usage.PeakInput, usage.TotalOutput, usage.TotalInput
	u.compactionOut = 0
	u.completedCost, u.unpricedCost = Cost{}, false
	for _, msg := range response.AllMessages {
		if !msg.ReportsUsage() {
			continue
		}
		rates := u.Rates
		// Only a summary's output is bookkeeping. A failed attempt's record
		// is output the model generated, in time the turn counted.
		if msg.IsCompactionUsage() {
			u.compactionOut += msg.GetOutputTokens()
		}
		if msg.IsUsageRecord() && msg.UsageModel() != "" {
			rates = u.CompactRates
		}
		cost, reported := msg.GetReportedCost()
		u.addCost(priceUsage(rates, cost, reported, msg.GetInputTokens(), msg.GetOutputTokens(), msg.GetCacheReadInputTokens(), msg.GetCacheWriteInputTokens()))
	}
}

func (u *Usage) liveOutGuess() int {
	return EstimatedStreamedTokens(u.liveOutBytes)
}

func (u *Usage) LiveOut() int {
	return max(u.LiveOutReported, u.liveOutGuess())
}

// Tokens returns the status row's peak input and total output, and whether
// either includes an estimate for the in-flight iteration.
func (u *Usage) Tokens() (in, out int, estimated bool) {
	in, out = u.PeakIn, u.TotalOut
	if u.live {
		in = max(in, u.LiveIn)
		out += u.LiveOut()
		estimated = !u.LiveInReported || u.liveOutGuess() > u.LiveOutReported
	}
	return in, out, estimated
}

// TotalTokens returns the turn's cumulative input and output consumption across
// all iterations (plus live in-flight estimates), separating non-compaction
// generated output so tok/s measures model generation speed rather than summary
// bookkeeping.
func (u *Usage) TotalTokens() (in, out, genOut int, inEstimated, outEstimated bool) {
	in, out = u.TotalIn, u.TotalOut
	genOut = max(0, u.TotalOut-u.compactionOut)
	if u.live {
		in += u.LiveIn
		liveOut := u.LiveOut()
		out += liveOut
		genOut += liveOut
		inEstimated = !u.LiveInReported
		outEstimated = u.liveOutGuess() > u.LiveOutReported
	}
	return in, out, genOut, inEstimated, outEstimated
}

// Cost returns the turn's cost: what its provider billed when it reported a
// cost, otherwise an estimate from the model's advertised rates, plus what
// its compaction summaries cost, priced the same way at the compaction
// model's. When only one of the two can be priced, its cost stands for the
// turn's, as an estimate.
func (u *Usage) Cost() Cost {
	total := u.completedCost
	missing := u.unpricedCost || u.missingAttemptUsage
	if u.live {
		live := priceUsage(u.Rates, u.LiveReportedCost, u.liveCostReported, u.LiveIn, u.LiveOut(), u.LiveCacheRead, u.liveCacheWrite)
		total = total.Plus(live)
		missing = missing || !live.Known
	}
	total.Estimated = total.Estimated || (total.Known && missing)
	return total
}

// priceUsage is what one call costs: reported when a provider billed it,
// otherwise rates' estimate, unknown without rates.
func priceUsage(rates Rates, cost float64, reported bool, in, out, cacheRead, cacheWrite int) Cost {
	if reported || cost > 0 {
		return Cost{USD: cost, Known: true}
	}
	if !rates.Known {
		return Cost{}
	}
	return Cost{USD: rates.Cost(in, out, cacheRead, cacheWrite), Known: true, Estimated: true}
}

// CacheUsage weights cache hits by all reported input tokens, not the largest
// context window. Missing cache accounting makes the rate unknown.
type CacheUsage struct {
	Input, Read       int
	Reported, Missing bool
}

func (c *CacheUsage) Add(msg messages.ChatMessage) {
	if !msg.ReportsUsage() {
		return
	}
	input := msg.GetInputTokens()
	if input <= 0 {
		return
	}
	c.Input += input
	if _, ok := msg.Metadata[messages.MetadataKeyCacheReadInputTokens]; !ok {
		c.Missing = true
		return
	}
	c.Reported = true
	c.Read += msg.GetCacheReadInputTokens()
}

// Gate tok/s until enough active generation has accumulated to avoid noisy
// first-chunk spikes.
const (
	minThroughputDuration = 250 * time.Millisecond
	minThroughputTokens   = 10
)

// AggregateSnapshot is a point-in-time view of a turn's combined consumption
// (parent + every swarm/workflow/remote agent that ran in it) and aggregate
// active-generation throughput.
type AggregateSnapshot struct {
	In, Out    int
	Estimated  bool
	Cost       Cost
	Throughput Throughput
}

type memberAggregate struct {
	committedIn, committedOut, committedGenOut int
	committedCost                              Cost
	missingCost                                bool

	live            bool
	inAttempt       bool
	liveIn          int
	liveInReported  bool
	liveOutReported int
	liveOutBytes    int
	liveCost        Cost
	liveCostMissing bool
	generating      bool
}

func (m *memberAggregate) liveOutGuess() int {
	return EstimatedStreamedTokens(m.liveOutBytes)
}

// Aggregate rolls up live and settled consumption across the parent turn and
// every child agent running within it. Active model-call time (from request
// send through completion, including TTFT, hidden reasoning, and tool-call
// generation) is tracked as the union of active intervals so tool execution,
// approvals, compaction, and retry waits never depress tok/s, while parallel
// workers naturally combine into aggregate output throughput.
type Aggregate struct {
	mu  sync.Mutex
	Now func() time.Time

	parentIn, parentOut, parentGenOut int
	parentInEst, parentOutEst         bool
	parentCost                        Cost
	parentInAttempt                   bool
	parentGenerating                  bool

	members map[string]*memberAggregate

	activeGenerators int
	genStarted       time.Time
	genElapsed       time.Duration
	finished         bool
}

func NewAggregate() *Aggregate {
	return &Aggregate{Now: time.Now}
}

func (a *Aggregate) clock() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Aggregate) memberLocked(id string) *memberAggregate {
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

func (a *Aggregate) setGeneratingLocked(flag *bool, on bool) {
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

func (a *Aggregate) SetParent(in, out, genOut int, inEst, outEst bool, cost Cost) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.parentIn, a.parentOut, a.parentGenOut = in, out, genOut
	a.parentInEst, a.parentOutEst = inEst, outEst
	a.parentCost = cost
}

func (a *Aggregate) ParentBeginAttempt() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.parentInAttempt = true
	a.setGeneratingLocked(&a.parentGenerating, true)
}

func (a *Aggregate) ParentEndAttempt() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.parentInAttempt = false
	a.setGeneratingLocked(&a.parentGenerating, false)
}

func (a *Aggregate) ParentResumeAttempt() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.parentInAttempt {
		a.setGeneratingLocked(&a.parentGenerating, true)
	}
}

func (a *Aggregate) ParentGeneratingStart() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.setGeneratingLocked(&a.parentGenerating, true)
}

func (a *Aggregate) ParentGeneratingPause() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.setGeneratingLocked(&a.parentGenerating, false)
}

func (a *Aggregate) MemberBeginAttempt(id string) {
	if a == nil || id == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.memberLocked(id)
	m.live = true
	m.inAttempt = true
	m.liveIn, m.liveInReported = 0, false
	m.liveOutReported, m.liveOutBytes = 0, 0
	m.liveCost, m.liveCostMissing = Cost{}, false
	a.setGeneratingLocked(&m.generating, true)
}

func (a *Aggregate) MemberEndAttempt(id string) {
	if a == nil || id == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if m := a.members[id]; m != nil {
		m.inAttempt = false
		a.setGeneratingLocked(&m.generating, false)
	}
}

func (a *Aggregate) MemberResumeAttempt(id string) {
	if a == nil || id == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if m := a.members[id]; m != nil && m.inAttempt {
		a.setGeneratingLocked(&m.generating, true)
	}
}

func (a *Aggregate) MemberStreamed(id, text string) {
	if a == nil || id == "" || text == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.memberLocked(id)
	m.live = true
	m.liveOutBytes += len(text)
	a.setGeneratingLocked(&m.generating, true)
}

func (a *Aggregate) MemberProgress(id string, usage llm.UsageUpdate, cost Cost) {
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
	m.liveCostMissing = !cost.Known && (usage.InputTokens > 0 || usage.OutputTokens > 0)
}

func (a *Aggregate) MemberPauseGen(id string) {
	if a == nil || id == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if m := a.members[id]; m != nil {
		a.setGeneratingLocked(&m.generating, false)
	}
}

func (a *Aggregate) MemberIteration(id string, in, out int, cost Cost) {
	a.MemberAbortAttempt(id, in, out, cost, in > 0 || out > 0)
}

func (a *Aggregate) MemberAbortAttempt(id string, in, out int, cost Cost, missing bool) {
	if a == nil || id == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.memberLocked(id)
	m.inAttempt = false
	a.setGeneratingLocked(&m.generating, false)
	m.committedIn += in
	m.committedOut += out
	m.committedGenOut += out
	if cost.Known {
		m.committedCost = m.committedCost.Plus(cost)
	} else if missing {
		m.missingCost = true
	}
	m.live = false
	m.liveIn, m.liveInReported = 0, false
	m.liveOutReported, m.liveOutBytes = 0, 0
	m.liveCost, m.liveCostMissing = Cost{}, false
}

func (a *Aggregate) MemberCompaction(id string, in, out int, cost Cost) {
	if a == nil || id == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.memberLocked(id)
	m.committedIn += in
	m.committedOut += out
	if cost.Known {
		m.committedCost = m.committedCost.Plus(cost)
	} else if in > 0 || out > 0 {
		m.missingCost = true
	}
}

// unseenMembers keys what ReconcileMembers adds: usage of agents whose events
// never arrived. No agent id is empty-prefixed, so it cannot collide.
const unseenMembers = "\x00unseen"

// ReconcileMembers tops the members' totals up to in and out, what the
// finished turn's own record says its agents used. A view that attached late
// or lost its connection while an agent ran never saw that agent's events, so
// the live tallies fall short. The shortfall joins the totals but not the
// generated output: the time it took to generate went unseen too, and
// counting one without the other would inflate tok/s.
func (a *Aggregate) ReconcileMembers(in, out int) {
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
			out -= max(m.liveOutReported, m.liveOutGuess())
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

func (a *Aggregate) MemberTokens(id string) (in, out int) {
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
		out += max(m.liveOutReported, m.liveOutGuess())
	}
	return in, out
}

func (a *Aggregate) Finish() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.parentInAttempt = false
	a.setGeneratingLocked(&a.parentGenerating, false)
	for _, m := range a.members {
		m.inAttempt = false
		a.setGeneratingLocked(&m.generating, false)
	}
	a.finished = true
}

func (a *Aggregate) Snapshot() AggregateSnapshot {
	if a == nil {
		return AggregateSnapshot{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	in, out, genOut := a.parentIn, a.parentOut, a.parentGenOut
	inEst, outEst := a.parentInEst, a.parentOutEst
	cost := a.parentCost
	missingCost := !a.parentCost.Known && (a.parentIn > 0 || a.parentOut > 0)

	for _, m := range a.members {
		in += m.committedIn
		out += m.committedOut
		genOut += m.committedGenOut
		cost = cost.Plus(m.committedCost)
		missingCost = missingCost || m.missingCost
		if m.live {
			guess := m.liveOutGuess()
			liveOut := max(m.liveOutReported, guess)
			in += m.liveIn
			out += liveOut
			genOut += liveOut
			if m.liveIn > 0 && !m.liveInReported {
				inEst = true
			}
			if guess > m.liveOutReported {
				outEst = true
			}
			cost = cost.Plus(m.liveCost)
			missingCost = missingCost || m.liveCostMissing
		}
	}
	if cost.Known && missingCost {
		cost.Estimated = true
	}

	elapsed := a.genElapsed
	if !a.finished && a.activeGenerators > 0 && !a.genStarted.IsZero() {
		if delta := a.clock().Sub(a.genStarted); delta > 0 {
			elapsed += delta
		}
	}
	var tp Throughput
	if elapsed >= minThroughputDuration && genOut >= minThroughputTokens {
		tp = Throughput{
			TokensPerSec: float64(genOut) / elapsed.Seconds(),
			Known:        true,
			Estimated:    outEst,
		}
	}
	return AggregateSnapshot{
		In:         in,
		Out:        out,
		Estimated:  inEst || outEst,
		Cost:       cost,
		Throughput: tp,
	}
}
