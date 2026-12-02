package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

func resp(sr messages.StopReason) *llm.AgentResponse {
	return &llm.AgentResponse{Message: &messages.ChatMessage{StopReason: sr}}
}

func TestClassifyOutcome(t *testing.T) {
	cases := []struct {
		name     string
		resp     *llm.AgentResponse
		err      error
		wantStop messages.StopReason
		wantCode int
	}{
		{"end_turn", resp(messages.StopReasonEndTurn), nil, messages.StopReasonEndTurn, 0},
		{"max_tokens", resp(messages.StopReasonMaxTokens), nil, messages.StopReasonMaxTokens, 2},
		{"max_iterations", resp(messages.StopReasonMaxIterations), llm.ErrMaxIterations, messages.StopReasonMaxIterations, 3},
		{"hard_error", nil, errors.New("boom"), messages.StopReasonError, 1},
		{"nil_message", &llm.AgentResponse{}, nil, messages.StopReasonEndTurn, 0},
		// The progress-saved wrapper must not change how a failure classifies.
		{"max_iterations_progress_saved", resp(messages.StopReasonMaxIterations), &turnProgressSavedError{cause: llm.ErrMaxIterations}, messages.StopReasonMaxIterations, 3},
		{"hard_error_progress_saved", nil, &turnProgressSavedError{cause: errors.New("boom")}, messages.StopReasonError, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotStop, gotCode := classifyOutcome(c.resp, c.err)
			if gotStop != c.wantStop || gotCode != c.wantCode {
				t.Fatalf("classifyOutcome = (%q, %d), want (%q, %d)", gotStop, gotCode, c.wantStop, c.wantCode)
			}
		})
	}
}

func TestExitError(t *testing.T) {
	inner := errors.New("api failed")
	e := &exitError{code: 1, err: inner}
	if !errors.Is(e, inner) {
		t.Fatal("exitError should unwrap to its inner error")
	}
	if e.Error() != "api failed" {
		t.Fatalf("Error() = %q, want %q", e.Error(), "api failed")
	}
	e2 := &exitError{code: 2}
	if e2.Error() == "" {
		t.Fatal("exitError with no inner error should still render a message")
	}
}

func TestTurnToolStatsConcurrentRecord(t *testing.T) {
	stats := &turnToolStats{}
	var wg sync.WaitGroup
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stats.record("bash", errors.New("boom"))
		}()
	}
	wg.Wait()
	calls, errCount, lastTool, failures := stats.snapshot()
	if calls != 100 || errCount != 100 {
		t.Fatalf("lost updates: calls=%d errors=%d, want 100/100", calls, errCount)
	}
	if lastTool != "bash" {
		t.Fatalf("lastTool = %q, want bash", lastTool)
	}
	if len(failures) != maxEnumeratedToolErrors {
		t.Fatalf("failures accumulation should stop at %d, got %d", maxEnumeratedToolErrors, len(failures))
	}
}

func TestBuildMetadata(t *testing.T) {
	r := &llm.AgentResponse{
		Message:        &messages.ChatMessage{StopReason: messages.StopReasonEndTurn},
		IterationCount: 3,
		PromptCache:    llm.PromptCacheStats{ReadInputTokens: 900, WriteInputTokens: 300},
	}
	stats := &turnToolStats{}
	stats.record("read", nil)
	stats.record("read", nil)
	stats.record("read", nil)
	stats.record("fetch", errors.New("timeout"))
	stats.record("bash", nil)
	tp := turnfmt.Throughput{TokensPerSec: 84.3, Known: true}
	m := buildMetadata(messages.StopReasonEndTurn, r, nil, "deepseek/deepseek-v4-flash", stats, 1200, 600, turnfmt.Cost{}, tp, 8123)
	if m.StopReason != messages.StopReasonEndTurn || m.Iterations != 3 ||
		m.ToolCalls != 5 || m.ToolErrors != 1 || m.InputTokens != 1200 ||
		m.OutputTokens != 600 || m.CacheReadTokens != 900 || m.CacheWriteTokens != 300 ||
		m.DurationMS != 8123 || m.Model != "deepseek/deepseek-v4-flash" || m.Throughput != tp {
		t.Fatalf("buildMetadata produced %+v", m)
	}
	if m.LastTool != "bash" || len(m.ToolFailures) != 1 || m.ToolFailures[0] != "fetch: timeout" {
		t.Fatalf("buildMetadata did not carry tool detail: %+v", m)
	}
	if m.Err != "" {
		t.Fatalf("Err should be empty on success, got %q", m.Err)
	}
}

func TestBuildMetadataHardError(t *testing.T) {
	m := buildMetadata(messages.StopReasonError, nil, errors.New("api failed"), "m", &turnToolStats{}, 0, 0, turnfmt.Cost{}, turnfmt.Throughput{}, 5)
	if m.StopReason != messages.StopReasonError {
		t.Fatalf("StopReason = %q, want error", m.StopReason)
	}
	if m.Err == "" {
		t.Fatal("Err should be populated on hard error")
	}
}

func renderMetadataJSON(t *testing.T, m metadataFields) (string, map[string]any) {
	t.Helper()
	var b bytes.Buffer
	writeMetadata(&b, m)
	raw := b.String()
	if !strings.HasSuffix(raw, "\n") || strings.Count(raw, "\n") != 1 {
		t.Fatalf("metadata must be a single JSON line: %q", raw)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("invalid metadata JSON %q: %v", raw, err)
	}
	return raw, decoded
}

func TestWriteMetadataBasicFields(t *testing.T) {
	_, got := renderMetadataJSON(t, metadataFields{
		StopReason: messages.StopReasonMaxTokens, Model: "m", Iterations: 2,
		ToolCalls: 4, ToolErrors: 0, InputTokens: 100, OutputTokens: 50,
		CacheReadTokens: 80, CacheWriteTokens: 20,
		Throughput: turnfmt.Throughput{TokensPerSec: 84.26, Known: true},
		DurationMS: 99,
	})
	if got["stop_reason"] != "max_tokens" || got["model"] != "m" ||
		got["iterations"] != float64(2) || got["tool_calls"] != float64(4) ||
		got["tool_errors"] != float64(0) || got["input_tokens"] != float64(100) ||
		got["output_tokens"] != float64(50) || got["cache_read_tokens"] != float64(80) ||
		got["cache_write_tokens"] != float64(20) || got["tokens_per_second"] != 84.3 ||
		got["duration_ms"] != float64(99) {
		t.Fatalf("unexpected metadata JSON: %#v", got)
	}
	for _, absent := range []string{"error", "last_tool", "tool_failures", "cost_usd", "cost_estimated"} {
		if _, ok := got[absent]; ok {
			t.Fatalf("absent field %q must be omitted: %#v", absent, got)
		}
	}
}

func TestWriteMetadataToolFailures(t *testing.T) {
	_, got := renderMetadataJSON(t, metadataFields{
		StopReason: messages.StopReasonEndTurn, LastTool: "bash",
		ToolFailures: []string{"bash: exit status 1", "fetch: timeout"},
	})
	if got["last_tool"] != "bash" {
		t.Fatalf("last_tool = %#v", got["last_tool"])
	}
	fails, ok := got["tool_failures"].([]any)
	if !ok || len(fails) != 2 || fails[0] != "bash: exit status 1" || fails[1] != "fetch: timeout" {
		t.Fatalf("tool_failures = %#v", got["tool_failures"])
	}
}

func TestWriteMetadataError(t *testing.T) {
	raw, got := renderMetadataJSON(t, metadataFields{StopReason: messages.StopReasonError, Err: "api\nfailed <bad>"})
	if got["error"] != "api\nfailed <bad>" {
		t.Fatalf("error = %#v", got["error"])
	}
	if strings.Contains(raw, `\u003c`) {
		t.Fatalf("HTML escaping should be disabled in metadata JSON: %s", raw)
	}
}

func TestWriteMetadataCapsFailures(t *testing.T) {
	fails := make([]string, 15)
	for i := range fails {
		fails[i] = fmt.Sprintf("bash: err %d", i)
	}
	_, got := renderMetadataJSON(t, metadataFields{StopReason: messages.StopReasonEndTurn, ToolFailures: fails})
	list, ok := got["tool_failures"].([]any)
	if !ok || len(list) != maxEnumeratedToolErrors {
		t.Fatalf("tool_failures len = %d, want %d: %#v", len(list), maxEnumeratedToolErrors, got)
	}
}

func TestWriteMetadataCost(t *testing.T) {
	_, got := renderMetadataJSON(t, metadataFields{StopReason: messages.StopReasonEndTurn})
	if _, ok := got["cost_usd"]; ok {
		t.Fatalf("unknown cost must be omitted: %#v", got)
	}
	_, got = renderMetadataJSON(t, metadataFields{StopReason: messages.StopReasonEndTurn, Cost: turnfmt.Cost{USD: 0.0043210, Known: true, Estimated: true}})
	if got["cost_usd"] != 0.004321 || got["cost_estimated"] != true {
		t.Fatalf("estimated cost = %#v", got)
	}
	_, got = renderMetadataJSON(t, metadataFields{StopReason: messages.StopReasonEndTurn, Cost: turnfmt.Cost{USD: 1.23456, Known: true}})
	if got["cost_usd"] != 1.23456 {
		t.Fatalf("billed cost_usd = %#v", got["cost_usd"])
	}
	if _, ok := got["cost_estimated"]; ok {
		t.Fatalf("billed cost must omit cost_estimated: %#v", got)
	}
}
