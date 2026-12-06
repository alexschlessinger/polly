package turnui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

// MaxEnumeratedToolErrors caps how many tool-failure lines the trailer emits.
// tool_errors still reports the true total.
const maxEnumeratedToolErrors = 10

// ExitError carries the process exit code a run should produce. main() unwraps
// it; any other error maps to exit 1.
type ExitError struct {
	Code int
	Err  error // optional; nil for a nonzero-but-not-an-error outcome (e.g. truncation)
}

func (e *ExitError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

func (e *ExitError) Unwrap() error { return e.Err }

// TurnProgressSavedError wraps a failed turn's error once the work generated
// before the failure has been durably persisted. Outcome classification is
// unchanged — Unwrap keeps errors.Is/As working on the cause — while UIs use
// the marker to avoid falsely labeling persisted progress "not saved".
type TurnProgressSavedError struct{ Cause error }

func (e *TurnProgressSavedError) Error() string { return e.Cause.Error() }
func (e *TurnProgressSavedError) Unwrap() error { return e.Cause }

// TurnProgressSaved reports whether err records that the failed turn's
// completed work was persisted to the session.
func TurnProgressSaved(err error) bool {
	var saved *TurnProgressSavedError
	return errors.As(err, &saved)
}

// TurnToolStats accumulates per-turn tool telemetry. The agent executes tool
// batches on parallel goroutines, so OnToolEnd fires concurrently; all access
// goes through the mutex.
type TurnToolStats struct {
	mu       sync.Mutex
	calls    int
	errors   int
	lastTool string
	failures []string // "name: message" per failure; sanitized at write time
}

func (s *TurnToolStats) Record(name string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.lastTool = name
	if err != nil {
		s.errors++
		// The trailer enumerates at most MaxEnumeratedToolErrors failures;
		// stop accumulating past that so a pathological run stays bounded.
		if len(s.failures) < maxEnumeratedToolErrors {
			s.failures = append(s.failures, name+": "+err.Error())
		}
	}
}

func (s *TurnToolStats) Snapshot() (calls, errCount int, lastTool string, failures []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls, s.errors, s.lastTool, slices.Clone(s.failures)
}

// ClassifyOutcome maps an agent run's (response, error) to a terminal stop
// reason and the process exit code per the documented contract:
// 0 end_turn, 2 max_tokens, 3 max_iterations, 1 hard error.
func ClassifyOutcome(resp *llm.AgentResponse, err error) (messages.StopReason, int) {
	switch {
	case !turnfmt.ActivityCanceled(err) && llm.IsIterationLimit(err):
		return messages.StopReasonMaxIterations, 3
	case err != nil:
		return messages.StopReasonError, 1
	case resp != nil && resp.Message != nil && resp.Message.StopReason == messages.StopReasonMaxTokens:
		return messages.StopReasonMaxTokens, 2
	case resp != nil && resp.Message != nil && resp.Message.StopReason != "":
		return resp.Message.StopReason, 0
	default:
		return messages.StopReasonEndTurn, 0
	}
}

// MetadataFields is the run-outcome record emitted as JSON under --metadata.
type MetadataFields struct {
	StopReason       messages.StopReason
	Model            string
	Iterations       int
	ToolCalls        int
	ToolErrors       int
	LastTool         string   // last tool invoked this turn (empty if none)
	ToolFailures     []string // "name: message" per tool-runner failure; capped at write time
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	Throughput       turnfmt.Throughput // omitted when unknown
	Cost             turnfmt.Cost       // omitted when unknown
	DurationMS       int64
	Err              string // present only on hard error
}

type metadataJSON struct {
	StopReason       messages.StopReason `json:"stop_reason"`
	Model            string              `json:"model"`
	Iterations       int                 `json:"iterations"`
	ToolCalls        int                 `json:"tool_calls"`
	ToolErrors       int                 `json:"tool_errors"`
	LastTool         string              `json:"last_tool,omitempty"`
	ToolFailures     []string            `json:"tool_failures,omitempty"`
	InputTokens      int                 `json:"input_tokens"`
	OutputTokens     int                 `json:"output_tokens"`
	CacheReadTokens  int                 `json:"cache_read_tokens"`
	CacheWriteTokens int                 `json:"cache_write_tokens"`
	TokensPerSecond  *float64            `json:"tokens_per_second,omitempty"`
	CostUSD          *float64            `json:"cost_usd,omitempty"`
	CostEstimated    bool                `json:"cost_estimated,omitempty"`
	DurationMS       int64               `json:"duration_ms"`
	Error            string              `json:"error,omitempty"`
}

// BuildMetadata assembles the metadata record from a turn's final state.
// stopReason must come from the same ClassifyOutcome call that produced the
// turn's exit code, so the metadata and exit code cannot diverge.
func BuildMetadata(stopReason messages.StopReason, resp *llm.AgentResponse, err error, model string, stats *TurnToolStats, inTokens, outTokens int, cost turnfmt.Cost, throughput turnfmt.Throughput, durationMS int64) MetadataFields {
	iterations := 0
	cacheRead, cacheWrite := 0, 0
	if resp != nil {
		iterations = resp.IterationCount
		cacheRead = resp.PromptCache.ReadInputTokens
		cacheWrite = resp.PromptCache.WriteInputTokens
	}
	errStr := ""
	if stopReason == messages.StopReasonError && err != nil {
		errStr = err.Error()
	}
	toolCalls, toolErrors, lastTool, toolFailures := stats.Snapshot()
	return MetadataFields{
		StopReason:       stopReason,
		Model:            model,
		Iterations:       iterations,
		ToolCalls:        toolCalls,
		ToolErrors:       toolErrors,
		LastTool:         lastTool,
		ToolFailures:     toolFailures,
		InputTokens:      inTokens,
		OutputTokens:     outTokens,
		CacheReadTokens:  cacheRead,
		CacheWriteTokens: cacheWrite,
		Throughput:       throughput,
		Cost:             cost,
		DurationMS:       durationMS,
		Err:              errStr,
	}
}

// WriteMetadata emits the run outcome as a single JSON object line to w
// (stderr in practice), leaving stdout as the pure answer.
func WriteMetadata(w io.Writer, m MetadataFields) {
	failures := m.ToolFailures
	if len(failures) > maxEnumeratedToolErrors {
		failures = failures[:maxEnumeratedToolErrors]
	}
	rec := metadataJSON{
		StopReason:       m.StopReason,
		Model:            m.Model,
		Iterations:       m.Iterations,
		ToolCalls:        m.ToolCalls,
		ToolErrors:       m.ToolErrors,
		LastTool:         m.LastTool,
		ToolFailures:     failures,
		InputTokens:      m.InputTokens,
		OutputTokens:     m.OutputTokens,
		CacheReadTokens:  m.CacheReadTokens,
		CacheWriteTokens: m.CacheWriteTokens,
		DurationMS:       m.DurationMS,
		Error:            m.Err,
	}
	if m.Throughput.Known && m.Throughput.TokensPerSec > 0 {
		tps := math.Round(m.Throughput.TokensPerSec*10) / 10
		rec.TokensPerSecond = &tps
	}
	if m.Cost.Known {
		usd := math.Round(m.Cost.USD*1e6) / 1e6
		rec.CostUSD = &usd
		rec.CostEstimated = m.Cost.Estimated
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(rec)
}

// OutputStructured validates and prints a structured response. Only output
// that parses as JSON and satisfies the schema reaches stdout; anything else
// is an error, with the raw reply on stderr for inspection, so a pipeline
// reading --schema output never mistakes a malformed or off-schema reply for
// success.
func OutputStructured(content string, schema *llm.Schema) error {
	return writeStructured(os.Stdout, os.Stderr, content, schema)
}

func writeStructured(stdout, stderr io.Writer, content string, schema *llm.Schema) error {
	// Empty content means no structured output was produced — e.g. the model
	// emitted a tool call that was denied and the turn short-circuited. Report
	// it instead of printing a silent blank line that looks like success.
	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("no structured output produced")
	}
	var data any
	if err := json.Unmarshal([]byte(content), &data); err != nil {
		fmt.Fprintln(stderr, content)
		return fmt.Errorf("structured output is not valid JSON: %w", err)
	}
	if schema != nil {
		if err := schema.Validate(content); err != nil {
			fmt.Fprintln(stderr, content)
			return fmt.Errorf("structured output does not match the schema: %w", err)
		}
	}
	jsonBytes, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return fmt.Errorf("format structured output: %w", err)
	}
	fmt.Fprintln(stdout, string(jsonBytes))
	return nil
}
