package turnfmt

import (
	"math"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

func usageTestMessage(in, out int, cost ...float64) messages.ChatMessage {
	msg := messages.ChatMessage{Role: messages.MessageRoleAssistant}
	msg.SetTokenUsage(in, out)
	if len(cost) > 0 {
		msg.SetReportedCost(cost[0])
	}
	return msg
}

func TestFormatCostUSD(t *testing.T) {
	for _, tc := range []struct {
		usd  float64
		want string
	}{
		{0, "$0"},
		{0.0043210, "$0.004321"},
		{1.23456, "$1.235"},
		{12.3456, "$12.35"},
		{0.01, "$0.01"},
		{1234.6, "$1235"},
		{0.000000012345, "$0.00000001235"},
		{math.NaN(), "$0"},
	} {
		if got := FormatCostUSD(tc.usd); got != tc.want {
			t.Fatalf("FormatCostUSD(%v) = %q, want %q", tc.usd, got, tc.want)
		}
	}
}

func TestRatesCostAdjustsCacheSubsets(t *testing.T) {
	rates := Rates{In: 2e-6, Out: 8e-6, CacheRead: 0.5e-6, HasCacheRead: true, CacheWrite: 2.5e-6, HasCacheWrite: true, Known: true}
	got := rates.Cost(1000, 200, 600, 100)
	want := 1000*2e-6 + 200*8e-6 + 600*(0.5e-6-2e-6) + 100*(2.5e-6-2e-6)
	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("cost = %v, want %v", got, want)
	}
	rates.HasCacheRead, rates.HasCacheWrite = false, false
	if got, want := rates.Cost(1000, 200, 600, 100), 1000*2e-6+200*8e-6; math.Abs(got-want) > 1e-12 {
		t.Fatalf("cost without cache rates = %v, want %v", got, want)
	}
}

func TestUsageLiveEstimatesSnapToReportedUsage(t *testing.T) {
	u := Usage{Rates: Rates{In: 1e-6, Out: 1e-5, Known: true}}
	u.Project(llm.ProjectionStats{CountedTokens: 1000})
	u.Streamed(strings.Repeat("x", 400))
	if in, out, est := u.Tokens(); in != 1000 || out != 100 || !est {
		t.Fatalf("streaming tokens = %d/%d est=%v, want 1000/100 estimated", in, out, est)
	}
	if c := u.Cost(); !c.Known || !c.Estimated || math.Abs(c.USD-(1000e-6+100e-5)) > 1e-12 {
		t.Fatalf("live cost = %+v", c)
	}
	u.Progress(llm.UsageUpdate{InputTokens: 900, OutputTokens: 1})
	if in, out, est := u.Tokens(); in != 900 || out != 100 || !est {
		t.Fatalf("after progress = %d/%d est=%v", in, out, est)
	}
	u.Progress(llm.UsageUpdate{InputTokens: 900, OutputTokens: 120})
	if in, out, est := u.Tokens(); in != 900 || out != 120 || est {
		t.Fatalf("after full report = %d/%d est=%v, want measured", in, out, est)
	}
	u.Record(900, 120)
	if in, out, est := u.Tokens(); in != 900 || out != 120 || est {
		t.Fatalf("after close = %d/%d est=%v", in, out, est)
	}
	u.Project(llm.ProjectionStats{CountedTokens: 1200})
	u.Streamed(strings.Repeat("x", 40))
	if in, out, est := u.Tokens(); in != 1200 || out != 130 || !est {
		t.Fatalf("second iteration = %d/%d est=%v", in, out, est)
	}
	u.Settle(&llm.AgentResponse{AllMessages: []messages.ChatMessage{
		usageTestMessage(900, 120, 0.01),
		usageTestMessage(1200, 15, 0.01),
	}})
	if c := u.Cost(); c != (Cost{USD: 0.02, Known: true}) {
		t.Fatalf("billed cost = %+v, want exact 0.02", c)
	}
	if in, out, est := u.Tokens(); in != 1200 || out != 135 || est {
		t.Fatalf("settled tokens = %d/%d est=%v", in, out, est)
	}
}

func TestUsageCostUnknownWithoutRates(t *testing.T) {
	var u Usage
	u.Project(llm.ProjectionStats{CountedTokens: 10})
	u.Record(10, 5)
	if c := u.Cost(); c.Known {
		t.Fatalf("cost without rates = %+v", c)
	}
}

func TestSessionSpendTotals(t *testing.T) {
	var s SessionSpend
	if s.Total().Known {
		t.Fatal("empty spend is known")
	}
	s.Add(Cost{USD: 0.5, Known: true})
	s.ObserveTurn(Cost{USD: 0.25, Known: true, Estimated: true})
	if got := s.Total(); got != (Cost{USD: 0.75, Known: true, Estimated: true}) {
		t.Fatalf("with a turn in flight = %+v", got)
	}
	s.FinishTurn(Cost{USD: 0.2, Known: true}, true)
	if got := s.Total(); math.Abs(got.USD-0.7) > 1e-12 || !got.Known || got.Estimated {
		t.Fatalf("after the turn = %+v", got)
	}
	s.FinishTurn(Cost{}, false)
	if s.Total().Estimated {
		t.Fatal("unspent turn marked the total as an estimate")
	}
	s.FinishTurn(Cost{}, true)
	if !s.Total().Estimated {
		t.Fatal("unpriced spend left the total exact")
	}
}

func TestUsagePricesCompactionAtItsModelsRates(t *testing.T) {
	u := Usage{Rates: Rates{Known: true, In: 10, Out: 10}, CompactRates: Rates{Known: true, In: 1, Out: 1}}
	summary := usageTestMessage(1_000, 100).UsageRecord()
	summary.Metadata[messages.MetadataKeyUsageModel] = "cheap/model"
	response := &llm.AgentResponse{AllMessages: []messages.ChatMessage{summary, usageTestMessage(100, 10)}}
	u.Settle(response)
	want := u.Rates.Cost(100, 10, 0, 0) + u.CompactRates.Cost(1_000, 100, 0, 0)
	if c := u.Cost(); !c.Known || math.Abs(c.USD-want) > 1e-12 {
		t.Fatalf("cost = %+v, want %v", c, want)
	}
	summary.SetReportedCost(0.5)
	u.Settle(response)
	want = 0.5 + u.Rates.Cost(100, 10, 0, 0)
	if c := u.Cost(); !c.Known || !c.Estimated || math.Abs(c.USD-want) > 1e-12 {
		t.Fatalf("cost = %+v, want %v", c, want)
	}
}

func TestUsageKeepsTheCostItCanPrice(t *testing.T) {
	summary := usageTestMessage(1_000, 100).UsageRecord()
	summary.Metadata[messages.MetadataKeyUsageModel] = "ollama/local"
	usage := &llm.AgentResponse{AllMessages: []messages.ChatMessage{summary, usageTestMessage(100, 10)}}
	u := Usage{Rates: Rates{Known: true, In: 10, Out: 10}}
	u.Settle(usage)
	if c := u.Cost(); !c.Known || !c.Estimated || math.Abs(c.USD-u.Rates.Cost(100, 10, 0, 0)) > 1e-12 {
		t.Fatalf("cost = %+v, want the turn's requests as an estimate", c)
	}
	u = Usage{CompactRates: Rates{Known: true, In: 1, Out: 1}}
	u.Settle(usage)
	if c := u.Cost(); !c.Known || !c.Estimated || math.Abs(c.USD-u.CompactRates.Cost(1_000, 100, 0, 0)) > 1e-12 {
		t.Fatalf("cost = %+v, want the summaries as an estimate", c)
	}
	u = Usage{}
	u.Settle(usage)
	if c := u.Cost(); c.Known {
		t.Fatalf("cost = %+v, want unknown", c)
	}
}

func TestMemberSpendCountsCompactions(t *testing.T) {
	var s SessionSpend
	cheap := Rates{Known: true, In: 1, Out: 2}
	m := &MemberSpend{Spend: &s, Rates: func() Rates { return Rates{} }, ModelRates: func(model string) Rates {
		if model == "cheap/model" {
			return cheap
		}
		return Rates{}
	}}
	m.Compaction("cheap/model", llm.UsageUpdate{InputTokens: 100, OutputTokens: 10})
	if c := s.Total(); !c.Known || math.Abs(c.USD-cheap.Cost(100, 10, 0, 0)) > 1e-12 {
		t.Fatalf("member spend = %+v, want the summary at the compaction model's rates", c)
	}
	own := Rates{Known: true, In: 5, Out: 5}
	m.Rates = func() Rates { return own }
	m.Compaction("", llm.UsageUpdate{InputTokens: 100, OutputTokens: 10})
	if c := s.Total(); !c.Known || math.Abs(c.USD-cheap.Cost(100, 10, 0, 0)-own.Cost(100, 10, 0, 0)) > 1e-12 {
		t.Fatalf("member spend = %+v, want the second summary at the member model's rates", c)
	}
}

func TestUsagePricesOwnModelSummariesAsRequests(t *testing.T) {
	u := Usage{Rates: Rates{Known: true, In: 10, Out: 10}, CompactRates: Rates{Known: true, In: 1, Out: 1}}
	u.Compacted("", llm.UsageUpdate{InputTokens: 1_000, OutputTokens: 100})
	u.Record(100, 10)
	want := u.Rates.Cost(1_100, 110, 0, 0)
	if c := u.Cost(); !c.Known || math.Abs(c.USD-want) > 1e-12 {
		t.Fatalf("cost = %+v, want %v", c, want)
	}
}
