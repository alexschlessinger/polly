package main

import (
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

func TestTurnRetryUsagePreservesOnlyObservedFailedSpend(t *testing.T) {
	u := turnfmt.Usage{Rates: turnfmt.Rates{Known: true, In: 1, Out: 2}}
	u.Project(llm.ProjectionStats{CountedTokens: 100})
	u.Progress(llm.UsageUpdate{InputTokens: 80, OutputTokens: 7, CacheReadInputTokens: 30, ReportedCostUSD: 3})
	u.Streamed("speculative text that should not be charged again")
	u.AbortAttempt()
	if c := u.Cost(); c.USD != 3 || !c.Known || u.TotalOut != 7 {
		t.Fatalf("failed observed usage lost: cost=%+v usage=%+v", c, u)
	}
	u.BeginAttempt()
	if u.LiveIn != 100 || u.LiveOut() != 0 || u.LiveInReported || u.LiveCacheRead != 0 || u.LiveReportedCost != 0 {
		t.Fatalf("provider fields leaked across attempts: %+v", u)
	}
	if c := u.Cost(); c.USD != 103 || !c.Estimated {
		t.Fatalf("failed billed cost replaced new attempt estimate: %+v", c)
	}
	u.Progress(llm.UsageUpdate{InputTokens: 90, OutputTokens: 10, ReportedCostUSD: 4})
	u.Record(90, 10)
	if c := u.Cost(); c.USD != 7 || u.TotalIn != 170 || u.TotalOut != 17 {
		t.Fatalf("accepted call lost or duplicated failed spend: cost=%+v usage=%+v", c, u)
	}
	failed := turnUsageTestMessage(80, 7, 3).UsageRecord()
	failed.SetPromptCacheUsage(30, 0)
	u.Settle(&llm.AgentResponse{AllMessages: []messages.ChatMessage{failed, turnUsageTestMessage(90, 10, 4)}})
	if c := u.Cost(); c.USD != 7 || u.TotalIn != 170 || u.TotalOut != 17 {
		t.Fatalf("settlement double-counted failed spend: cost=%+v usage=%+v", c, u)
	}
}

func TestTurnRetryUnknownUsageLeavesSettledCostEstimated(t *testing.T) {
	u := turnfmt.Usage{}
	u.Project(llm.ProjectionStats{CountedTokens: 100})
	u.AbortAttempt()
	u.Settle(&llm.AgentResponse{AllMessages: []messages.ChatMessage{turnUsageTestMessage(90, 10, 4)}})
	if c := u.Cost(); c.USD != 4 || !c.Known || !c.Estimated {
		t.Fatalf("unknown failed usage was treated as exact zero: %+v", c)
	}
}

func TestTurnUsagePricesCallsSeparately(t *testing.T) {
	for _, tc := range []struct {
		name       string
		model      string
		failed     bool
		firstCost  []float64
		secondCost []float64
		noRates    bool
		cache      bool
		want       turnfmt.Cost
	}{
		{name: "unbilled failure then billed success", failed: true, secondCost: []float64{4}, want: turnfmt.Cost{USD: 98, Known: true, Estimated: true}},
		{name: "billed failure then unbilled success", failed: true, firstCost: []float64{3}, want: turnfmt.Cost{USD: 113, Known: true, Estimated: true}},
		{name: "successful iterations", secondCost: []float64{4}, want: turnfmt.Cost{USD: 98, Known: true, Estimated: true}},
		{name: "own-model summaries", model: "own", secondCost: []float64{4}, want: turnfmt.Cost{USD: 98, Known: true, Estimated: true}},
		{name: "compaction-model summaries", model: "cheap/model", secondCost: []float64{4}, want: turnfmt.Cost{USD: 27.5, Known: true, Estimated: true}},
		{name: "unpriced failure", failed: true, noRates: true, secondCost: []float64{4}, want: turnfmt.Cost{USD: 4, Known: true, Estimated: true}},
		{name: "free failure then billed success", failed: true, firstCost: []float64{0}, secondCost: []float64{4}, want: turnfmt.Cost{USD: 4, Known: true}},
		{name: "unbilled failure then free success", failed: true, secondCost: []float64{0}, want: turnfmt.Cost{USD: 94, Known: true, Estimated: true}},
		{name: "cache-priced failure", failed: true, cache: true, secondCost: []float64{4}, want: turnfmt.Cost{USD: 85.5, Known: true, Estimated: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := turnfmt.Usage{Rates: turnfmt.Rates{Known: !tc.noRates, In: 1, Out: 2, HasCacheRead: true, CacheRead: 0.5, HasCacheWrite: true, CacheWrite: 1.25},
				CompactRates: turnfmt.Rates{Known: true, In: 0.25, Out: 0.5}}
			first := turnUsageTestMessage(80, 7, tc.firstCost...)
			if tc.cache {
				first.SetPromptCacheUsage(30, 10)
			}
			second := turnUsageTestMessage(90, 10, tc.secondCost...)
			calls := []messages.ChatMessage{first, second}
			for i, msg := range calls {
				cost, reported := msg.GetReportedCost()
				update := llm.UsageUpdate{InputTokens: msg.GetInputTokens(), OutputTokens: msg.GetOutputTokens(),
					CacheReadInputTokens: msg.GetCacheReadInputTokens(), CacheWriteInputTokens: msg.GetCacheWriteInputTokens(),
					ReportedCostUSD: cost, CostReported: reported}
				if tc.model != "" {
					model := tc.model
					if model == "own" {
						model = ""
					}
					u.Compacted(model, update)
					calls[i] = msg.UsageRecord()
					calls[i].Metadata[messages.MetadataKeyUsageCompaction] = true
					if model != "" {
						calls[i].Metadata[messages.MetadataKeyUsageModel] = model
					}
					continue
				}
				u.Project(llm.ProjectionStats{CountedTokens: 100})
				u.Progress(update)
				if tc.failed && i == 0 {
					u.Streamed("discarded speculative text must not inflate the bill")
					u.AbortAttempt()
					calls[i] = msg.UsageRecord()
				} else {
					u.Record(update.InputTokens, update.OutputTokens)
				}
			}
			if got := u.Cost(); got != tc.want {
				t.Fatalf("live cost = %+v, want %+v", got, tc.want)
			}
			response := &llm.AgentResponse{AllMessages: calls, PersistedMessages: 1}
			for range 2 {
				u.Settle(response)
				if got := u.Cost(); got != tc.want || u.TotalIn != 170 || u.TotalOut != 17 {
					t.Fatalf("settled cost = %+v, want %+v; usage=%+v", got, tc.want, u)
				}
			}
		})
	}
}

func TestMemberRetrySpendResetsAndCountsAbortsOnce(t *testing.T) {
	var s turnfmt.SessionSpend
	m := turnfmt.MemberSpend{Spend: &s, Rates: func() turnfmt.Rates { return turnfmt.Rates{Known: true, In: 1, Out: 2} }}
	m.Progress(llm.UsageUpdate{InputTokens: 80, OutputTokens: 7, ReportedCostUSD: 3, CostReported: true})
	m.AbortAttempt()
	m.BeginAttempt()
	if m.Last != (llm.UsageUpdate{}) {
		t.Fatalf("retry retained provider usage: %+v", m.Last)
	}
	m.Iteration(0, 2, 3)
	if c := s.Total(); c.USD != 11 || !c.Estimated {
		t.Fatalf("failed or accepted usage miscounted: %+v", c)
	}
	m.BeginAttempt()
	m.AbortAttempt() // Unknown usage must not be recorded as an exact free call.
	if !s.Missing() {
		t.Fatal("unknown failed spend was treated as zero")
	}
}

// A failed attempt and a compaction summary both settle as usage records, but
// only the summary is bookkeeping: the failed attempt's output was generated
// in time the turn counted, so tok/s must keep it.
func TestSettledGeneratedOutputKeepsFailedAttemptsAndDropsSummaries(t *testing.T) {
	failed := turnUsageTestMessage(80, 7).UsageRecord()
	denied := turnUsageTestMessage(85, 4).UsageRecord()
	summary := turnUsageTestMessage(60, 30).UsageRecord()
	summary.Metadata[messages.MetadataKeyUsageCompaction] = true
	other := turnUsageTestMessage(50, 20).UsageRecord()
	other.Metadata[messages.MetadataKeyUsageCompaction] = true
	other.Metadata[messages.MetadataKeyUsageModel] = "cheap/model"
	var u turnfmt.Usage
	u.Settle(&llm.AgentResponse{AllMessages: []messages.ChatMessage{failed, denied, summary, other, turnUsageTestMessage(90, 10)}})
	_, out, genOut, _, _ := u.TotalTokens()
	if out != 71 || genOut != 21 {
		t.Fatalf("out = %d, generated = %d; want 71 and 21 (failed 7 + denied 4 + accepted 10)", out, genOut)
	}
}

func TestReconcileMembersAddsOnlyWhatLiveEventsMissed(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	agg := &turnfmt.Aggregate{Now: func() time.Time { return now }}
	agg.ParentGeneratingStart()
	now = now.Add(2 * time.Second)
	agg.SetParent(1000, 100, 100, false, false, turnfmt.Cost{})
	agg.MemberIteration("seen", 300, 40, turnfmt.Cost{})
	// The turn's record counts a second agent whose events never arrived.
	agg.ReconcileMembers(800, 90)
	agg.Finish()
	snap := agg.Snapshot()
	if snap.In != 1800 || snap.Out != 190 {
		t.Fatalf("totals = %d in, %d out; want 1800 and 190", snap.In, snap.Out)
	}
	// Unseen output has no generation time, so it stays out of tok/s.
	if !snap.Throughput.Known || snap.Throughput.TokensPerSec != 70 {
		t.Fatalf("throughput = %+v, want 70 tok/s from the 140 tokens seen generating", snap.Throughput)
	}
	// A record that agrees with the live events, or trails them, adds nothing.
	agg.ReconcileMembers(800, 90)
	agg.ReconcileMembers(10, 1)
	if again := agg.Snapshot(); again.In != 1800 || again.Out != 190 {
		t.Fatalf("reconciling twice changed the totals: %d in, %d out", again.In, again.Out)
	}
}

func TestTurnCallbacksThroughputTracksModelCallWallTime(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	agg := &turnfmt.Aggregate{Now: func() time.Time { return now }}
	exec := &engine.TurnExecution{
		Config: &appconfig.Config{},
		State:  &engine.ConversationState{},
		TurnUI: turnui.Noop{},
		Agg:    agg,
	}
	cb := exec.Callbacks()

	// Iteration 0: tool-call-only call (no text/reasoning chunks) with a 10s HTTP retry backoff.
	cb.OnModelRequest(0, 0)
	cb.OnModelAttempt(llm.ModelAttemptEvent{ID: "a0", Purpose: "conversation", Iteration: 0, Attempt: 0})
	now = now.Add(1 * time.Second)
	cb.OnRetry(llm.RetryEvent{Waiting: true, Source: "http", RetryCount: 1})
	now = now.Add(10 * time.Second) // backoff wait excluded
	cb.OnRetry(llm.RetryEvent{Waiting: false, Source: "http", RetryCount: 1})
	now = now.Add(1 * time.Second)
	cb.OnModelAttempt(llm.ModelAttemptEvent{ID: "a0", Purpose: "conversation", Iteration: 0, Attempt: 0, Finished: true})
	cb.OnIterationUsage(0, 1000, 200)

	snap := agg.Snapshot()
	if !snap.Throughput.Known || snap.Throughput.TokensPerSec < 99 || snap.Throughput.TokensPerSec > 101 {
		t.Fatalf("tool-call-only throughput = %+v, want ~100 tok/s", snap.Throughput)
	}

	// Compaction (including a compaction retry) between iterations must not count toward model-call time.
	cb.OnModelAttempt(llm.ModelAttemptEvent{ID: "c0", Purpose: "compaction", Iteration: 1, Attempt: 0})
	cb.OnRetry(llm.RetryEvent{Waiting: true, Source: "http", RetryCount: 1})
	now = now.Add(5 * time.Second)
	cb.OnRetry(llm.RetryEvent{Waiting: false, Source: "http", RetryCount: 1})
	now = now.Add(5 * time.Second)
	cb.OnModelAttempt(llm.ModelAttemptEvent{ID: "c0", Purpose: "compaction", Iteration: 1, Attempt: 0, Finished: true})
	cb.OnCompactionUsage("", llm.UsageUpdate{InputTokens: 500, OutputTokens: 80})

	// Iteration 1: 1s TTFT + 1s streaming 80 five-byte chunks (400 bytes -> 100 estimated tokens).
	cb.OnModelRequest(1, 0)
	cb.OnModelAttempt(llm.ModelAttemptEvent{ID: "a1", Purpose: "conversation", Iteration: 1, Attempt: 0})
	now = now.Add(1 * time.Second) // TTFT
	for range 80 {
		cb.OnContent("hello")
	}
	now = now.Add(1 * time.Second) // decode
	// Live total: 200 settled + 100 streamed = 300 tokens over 4s active model-call time -> 75 tok/s.
	live := agg.Snapshot()
	if !live.Throughput.Known || !live.Throughput.Estimated || live.Throughput.TokensPerSec < 74.5 || live.Throughput.TokensPerSec > 75.5 {
		t.Fatalf("live throughput = %+v, want ~75 tok/s estimated", live.Throughput)
	}
	cb.OnModelAttempt(llm.ModelAttemptEvent{ID: "a1", Purpose: "conversation", Iteration: 1, Attempt: 0, Finished: true})
	cb.OnIterationUsage(1, 1200, 100)
	agg.Finish()

	settled := agg.Snapshot()
	if !settled.Throughput.Known || settled.Throughput.Estimated || settled.Throughput.TokensPerSec < 74.5 || settled.Throughput.TokensPerSec > 75.5 {
		t.Fatalf("settled throughput = %+v, want ~75 tok/s exact", settled.Throughput)
	}
}
