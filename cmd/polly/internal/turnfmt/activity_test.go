package turnfmt

import (
	"math"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm"
)

func TestUsageStreamedAccumulatesBytesAcrossSmallChunks(t *testing.T) {
	var u Usage
	u.Project(llm.ProjectionStats{CountedTokens: 100})
	// 80 five-byte chunks total 400 bytes -> 100 tokens, not 160 from per-chunk ceiling rounding.
	for range 80 {
		u.Streamed("hello")
	}
	if got := u.LiveOut(); got != 100 {
		t.Fatalf("LiveOut() = %d, want 100", got)
	}
	// Single-byte chunks also accumulate cleanly before dividing.
	u.BeginAttempt()
	for range 20 {
		u.Streamed("a")
	}
	if got := u.LiveOut(); got != 5 {
		t.Fatalf("LiveOut() for 20 single-byte chunks = %d, want 5", got)
	}
}

func TestAggregateMemberStreamedAccumulatesBytesAcrossSmallChunks(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	agg := &Aggregate{Now: func() time.Time { return now }}
	agg.MemberBeginAttempt("w1")
	for range 80 {
		agg.MemberStreamed("w1", "hello")
	}
	now = now.Add(2 * time.Second)
	snap := agg.Snapshot()
	if snap.Out != 100 {
		t.Fatalf("snap.Out = %d, want 100", snap.Out)
	}
	if !snap.Throughput.Known || math.Abs(snap.Throughput.TokensPerSec-50) > 0.01 {
		t.Fatalf("throughput = %+v, want 50 tok/s", snap.Throughput)
	}
}

func TestAggregateTimesModelCallIncludingTTFTAndToolCallOnlyIterations(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	agg := &Aggregate{Now: func() time.Time { return now }}

	// Iteration 0: tool-call-only call (no text/reasoning chunks at all) takes 2s for 100 output tokens.
	agg.ParentBeginAttempt()
	now = now.Add(2 * time.Second)
	agg.ParentEndAttempt()
	agg.SetParent(1000, 100, 100, false, false, Cost{})

	snap := agg.Snapshot()
	if !snap.Throughput.Known || math.Abs(snap.Throughput.TokensPerSec-50) > 0.01 {
		t.Fatalf("tool-call-only throughput = %+v, want 50 tok/s", snap.Throughput)
	}

	// Tool execution for 10s must not count toward model-call time.
	now = now.Add(10 * time.Second)

	// Iteration 1: 1s TTFT + 1s streaming = 2s for 200 tokens -> total 300 tokens / 4s = 75 tok/s.
	agg.ParentBeginAttempt()
	now = now.Add(1 * time.Second)
	agg.ParentGeneratingStart()
	now = now.Add(1 * time.Second)
	agg.ParentEndAttempt()
	agg.SetParent(2000, 300, 300, false, false, Cost{})

	snap = agg.Snapshot()
	if !snap.Throughput.Known || math.Abs(snap.Throughput.TokensPerSec-75) > 0.01 {
		t.Fatalf("combined throughput = %+v, want 75 tok/s", snap.Throughput)
	}
}

func TestAggregateRetryPauseAndResumeIgnoresIdleCompactionRetries(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	agg := &Aggregate{Now: func() time.Time { return now }}

	// HTTP retry inside an active attempt: pause during backoff, resume for retried request.
	agg.ParentBeginAttempt()
	now = now.Add(1 * time.Second)
	agg.ParentGeneratingPause()
	now = now.Add(10 * time.Second) // backoff wait excluded
	agg.ParentResumeAttempt()
	now = now.Add(1 * time.Second)
	agg.ParentEndAttempt()
	agg.SetParent(1000, 200, 200, false, false, Cost{})

	// Compaction retry while no parent attempt is active must not start the timer.
	agg.ParentGeneratingPause()
	now = now.Add(5 * time.Second)
	agg.ParentResumeAttempt()
	now = now.Add(5 * time.Second)

	snap := agg.Snapshot()
	if !snap.Throughput.Known || math.Abs(snap.Throughput.TokensPerSec-100) > 0.01 {
		t.Fatalf("throughput after retry + compaction = %+v, want 100 tok/s", snap.Throughput)
	}

	// Same pause/resume behavior for child members.
	agg.MemberBeginAttempt("w1")
	now = now.Add(1 * time.Second)
	agg.MemberPauseGen("w1")
	now = now.Add(10 * time.Second)
	agg.MemberResumeAttempt("w1")
	now = now.Add(1 * time.Second)
	agg.MemberIteration("w1", 500, 200, Cost{})

	// Idle member resume after MemberIteration must not restart the timer.
	agg.MemberResumeAttempt("w1")
	now = now.Add(10 * time.Second)
	agg.Finish()

	snap = agg.Snapshot()
	if !snap.Throughput.Known || math.Abs(snap.Throughput.TokensPerSec-100) > 0.01 {
		t.Fatalf("combined parent+member throughput = %+v, want 100 tok/s (400 / 4s)", snap.Throughput)
	}
}
