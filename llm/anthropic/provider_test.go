package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
)

// TestBuildRequest_ModelFamilyBehavior verifies that BuildRequest
// branches correctly on Opus 4.7 (no temperature), 4.6+ family (adaptive thinking +
// effort), and legacy models (enabled/budget_tokens).
func TestBuildRequest_ModelFamilyBehavior(t *testing.T) {
	tests := []struct {
		name         string
		model        string
		effort       contract.ThinkingEffort
		maxTokens    int // 0 -> defaults to 1024
		wantTemp     bool
		wantAdaptive bool
		wantEnabled  bool
		wantBudget   int64
		wantEffort   Effort
	}{
		{
			name:         "opus_4_7_no_thinking",
			model:        "claude-opus-4-7",
			effort:       contract.EffortOff(),
			wantTemp:     false,
			wantAdaptive: false,
			wantEnabled:  false,
		},
		{
			name:         "opus_4_7_low",
			model:        "claude-opus-4-7",
			effort:       contract.EffortLevel(contract.LevelLow),
			wantTemp:     false,
			wantAdaptive: true,
			wantEffort:   EffortLow,
		},
		{
			name:         "opus_4_7_high",
			model:        "claude-opus-4-7",
			effort:       contract.EffortLevel(contract.LevelHigh),
			wantTemp:     false,
			wantAdaptive: true,
			wantEffort:   EffortHigh,
		},
		{
			// minimal has no Anthropic equivalent and clamps up to low.
			name:         "opus_4_7_minimal_clamps_to_low",
			model:        "claude-opus-4-7",
			effort:       contract.EffortLevel(contract.LevelMinimal),
			wantTemp:     false,
			wantAdaptive: true,
			wantEffort:   EffortLow,
		},
		{
			name:         "opus_4_7_xhigh",
			model:        "claude-opus-4-7",
			effort:       contract.EffortLevel(contract.LevelXHigh),
			wantTemp:     false,
			wantAdaptive: true,
			wantEffort:   EffortXHigh,
		},
		{
			name:         "opus_4_7_max",
			model:        "claude-opus-4-7",
			effort:       contract.EffortLevel(contract.LevelMax),
			wantTemp:     false,
			wantAdaptive: true,
			wantEffort:   EffortMax,
		},
		{
			// Dynamic -> adaptive thinking with NO explicit effort (model decides).
			name:         "opus_4_7_dynamic_has_no_effort",
			model:        "claude-opus-4-7",
			effort:       contract.EffortDynamic(),
			wantTemp:     false,
			wantAdaptive: true,
			wantEffort:   "", // OutputConfig.Effort left unset
		},
		{
			// A raw budget on an adaptive model reduces to its nearest level.
			name:         "opus_4_7_budget_maps_to_level",
			model:        "claude-opus-4-7",
			effort:       contract.EffortBudget(70000), // above the max threshold (65536) -> max
			wantTemp:     false,
			wantAdaptive: true,
			wantEffort:   EffortMax,
		},
		{
			name:         "opus_4_7_dated_variant",
			model:        "claude-opus-4-7-20260101",
			effort:       contract.EffortLevel(contract.LevelMedium),
			wantTemp:     false,
			wantAdaptive: true,
			wantEffort:   EffortMedium,
		},
		{
			// Regression: opus-4-8 must use adaptive thinking, not legacy
			// enabled/budget_tokens, which 400s ("hi" reproduced this).
			name:         "opus_4_8_high",
			model:        "claude-opus-4-8",
			effort:       contract.EffortLevel(contract.LevelHigh),
			wantTemp:     false,
			wantAdaptive: true,
			wantEffort:   EffortHigh,
		},
		{
			name:         "opus_4_8_dated_variant",
			model:        "claude-opus-4-8-20260601",
			effort:       contract.EffortLevel(contract.LevelMedium),
			wantTemp:     false,
			wantAdaptive: true,
			wantEffort:   EffortMedium,
		},
		{
			name:         "sonnet_4_6_medium",
			model:        "claude-sonnet-4-6",
			effort:       contract.EffortLevel(contract.LevelMedium),
			wantTemp:     true,
			wantAdaptive: true,
			wantEffort:   EffortMedium,
		},
		{
			name:         "opus_4_6_low",
			model:        "claude-opus-4-6",
			effort:       contract.EffortLevel(contract.LevelLow),
			wantTemp:     true,
			wantAdaptive: true,
			wantEffort:   EffortLow,
		},
		{
			name:        "sonnet_4_5_legacy_low",
			model:       "claude-sonnet-4-5-20250929",
			effort:      contract.EffortLevel(contract.LevelLow),
			maxTokens:   16000,
			wantTemp:    true,
			wantEnabled: true,
			wantBudget:  int64(contract.LevelLow.Budget()),
		},
		{
			// A raw budget passes through on legacy models...
			name:        "sonnet_4_5_legacy_raw_budget",
			model:       "claude-sonnet-4-5-20250929",
			effort:      contract.EffortBudget(6000),
			maxTokens:   16000,
			wantTemp:    true,
			wantEnabled: true,
			wantBudget:  6000,
		},
		{
			// ...but is clamped to strictly less than max_tokens (API 400s otherwise).
			name:        "sonnet_4_5_legacy_budget_clamped_to_maxtokens",
			model:       "claude-sonnet-4-5-20250929",
			effort:      contract.EffortBudget(50000),
			maxTokens:   16000,
			wantTemp:    true,
			wantEnabled: true,
			wantBudget:  15999,
		},
		{
			// Dynamic has no legacy equivalent: fall back to the medium budget.
			name:        "sonnet_4_5_legacy_dynamic_falls_back_to_medium",
			model:       "claude-sonnet-4-5-20250929",
			effort:      contract.EffortDynamic(),
			maxTokens:   16000,
			wantTemp:    true,
			wantEnabled: true,
			wantBudget:  int64(contract.LevelMedium.Budget()),
		},
		{
			// A legacy budget must be >=1024 and < max_tokens; when
			// max_tokens leaves no room, thinking is dropped rather than
			// sending a guaranteed 400.
			name:        "sonnet_4_5_legacy_small_maxtokens_drops_thinking",
			model:       "claude-sonnet-4-5-20250929",
			effort:      contract.EffortLevel(contract.LevelLow),
			wantTemp:    true,
			wantEnabled: false,
		},
		{
			name:         "sonnet_4_5_legacy_no_thinking",
			model:        "claude-sonnet-4-5-20250929",
			effort:       contract.EffortOff(),
			wantTemp:     true,
			wantAdaptive: false,
			wantEnabled:  false,
		},
	}

	client := NewProvider("", "")
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			maxTokens := tc.maxTokens
			if maxTokens == 0 {
				maxTokens = 1024
			}
			params := client.BuildRequest(&contract.CompletionRequest{
				Model:          tc.model,
				MaxTokens:      maxTokens,
				Temperature:    contract.Float32Ptr(1.0),
				ThinkingEffort: tc.effort,
				Messages: []messages.ChatMessage{
					{Role: messages.MessageRoleUser, Content: "hi"},
				},
			})

			if got := params.Temperature != nil; got != tc.wantTemp {
				t.Errorf("Temperature set = %v, want %v", got, tc.wantTemp)
			}

			gotAdaptive := params.Thinking != nil && params.Thinking.Type == ThinkingTypeAdaptive
			if gotAdaptive != tc.wantAdaptive {
				t.Errorf("thinking type adaptive = %v, want %v", gotAdaptive, tc.wantAdaptive)
			}
			if gotAdaptive {
				if got := params.Thinking.Display; got != DisplaySummarized {
					t.Errorf("adaptive Display = %q, want %q", got, DisplaySummarized)
				}
			}

			gotEnabled := params.Thinking != nil && params.Thinking.Type == ThinkingTypeEnabled
			if gotEnabled != tc.wantEnabled {
				t.Errorf("thinking type enabled = %v, want %v", gotEnabled, tc.wantEnabled)
			}
			if gotEnabled {
				if got := params.Thinking.BudgetTokens; got != tc.wantBudget {
					t.Errorf("budget_tokens = %d, want %d", got, tc.wantBudget)
				}
			}

			var gotEffort Effort
			if params.OutputConfig != nil {
				gotEffort = params.OutputConfig.Effort
			}
			if gotEffort != tc.wantEffort {
				t.Errorf("output_config effort = %q, want %q", gotEffort, tc.wantEffort)
			}
		})
	}
}

func TestCapabilityPredicates(t *testing.T) {
	adaptive := []string{
		"claude-opus-4-6",
		"claude-opus-4-7",
		"claude-opus-4-7-20260101",
		"claude-opus-4-8",
		"claude-opus-4-8-20260601",
		"claude-sonnet-4-6",
		"claude-opus-5",
		"claude-sonnet-5",
		"claude-fable-5",
		"claude-mythos-5",
		"claude-opus-6", // unknown future models default to adaptive
	}
	for _, m := range adaptive {
		if !supportsAdaptiveThinking(m) {
			t.Errorf("supportsAdaptiveThinking(%q) = false, want true", m)
		}
	}

	legacy := []string{
		"claude-sonnet-4-5-20250929",
		"claude-sonnet-4-20250514",
		"claude-opus-4-5",
		"claude-opus-4-1",
		"claude-opus-4-20250514",
		"claude-haiku-4-5",
		"claude-haiku-4-5-20251001",
		"claude-3-5-sonnet-20240620",
		"claude-mythos-preview",
	}
	for _, m := range legacy {
		if supportsAdaptiveThinking(m) {
			t.Errorf("supportsAdaptiveThinking(%q) = true, want false", m)
		}
	}

	if !rejectsSamplingParams("claude-opus-4-7") {
		t.Errorf("rejectsSamplingParams(claude-opus-4-7) = false, want true")
	}
	if !rejectsSamplingParams("claude-opus-4-7-20260101") {
		t.Errorf("rejectsSamplingParams(dated opus-4-7) = false, want true")
	}
	if !rejectsSamplingParams("claude-opus-4-8") {
		t.Errorf("rejectsSamplingParams(claude-opus-4-8) = false, want true")
	}
	if !rejectsSamplingParams("claude-opus-4-8-20260601") {
		t.Errorf("rejectsSamplingParams(dated opus-4-8) = false, want true")
	}
	for _, m := range []string{"claude-opus-5", "claude-sonnet-5", "claude-fable-5", "claude-mythos-5", "claude-opus-6"} {
		if !rejectsSamplingParams(m) {
			t.Errorf("rejectsSamplingParams(%q) = false, want true", m)
		}
	}
	for _, m := range []string{"claude-opus-4-6", "claude-sonnet-4-6", "claude-sonnet-4-5-20250929", "claude-haiku-4-5"} {
		if rejectsSamplingParams(m) {
			t.Errorf("rejectsSamplingParams(%q) = true, want false", m)
		}
	}
}

// TestToolChoiceWithThinking verifies that when thinking is enabled,
// BuildRequest does NOT force tool_choice=any — Anthropic rejects the
// combination with "Thinking may not be enabled when tool_choice forces tool use".
func TestToolChoiceWithThinking(t *testing.T) {
	client := NewProvider("", "")
	responseSchema := &schema.Schema{
		Raw: map[string]any{
			"type":       "object",
			"properties": map[string]any{"answer": map[string]any{"type": "string"}},
			"required":   []any{"answer"},
		},
	}

	tests := []struct {
		name       string
		effort     contract.ThinkingEffort
		wantForced bool
	}{
		{"no_thinking_forces_tool_choice", contract.EffortOff(), true},
		{"thinking_low_skips_force", contract.EffortLevel(contract.LevelLow), false},
		{"thinking_medium_skips_force", contract.EffortLevel(contract.LevelMedium), false},
		{"thinking_high_skips_force", contract.EffortLevel(contract.LevelHigh), false},
		{"thinking_dynamic_skips_force", contract.EffortDynamic(), false},
		{"thinking_budget_skips_force", contract.EffortBudget(12000), false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params := client.BuildRequest(&contract.CompletionRequest{
				Model:          "claude-sonnet-4-0",
				MaxTokens:      1024,
				ResponseSchema: responseSchema,
				ThinkingEffort: tc.effort,
				Messages: []messages.ChatMessage{
					{Role: messages.MessageRoleUser, Content: "hi"},
				},
			})
			gotForced := params.ToolChoice != nil && params.ToolChoice.Type == "any"
			if gotForced != tc.wantForced {
				t.Errorf("tool_choice forced = %v, want %v", gotForced, tc.wantForced)
			}
		})
	}
}

// TestMessagesToParamsThinkingBlocksAfterReload verifies preserved
// thinking blocks are replayed both in-process ([]map[string]any) and after a
// JSON session reload ([]any of map[string]any).
func TestMessagesToParamsThinkingBlocksAfterReload(t *testing.T) {
	block := map[string]any{"type": "thinking", "thinking": "chain", "signature": "sig"}

	cases := []struct {
		name   string
		blocks any
	}{
		{"in-process []map[string]any", []map[string]any{block}},
		{"JSON-reloaded []any", []any{block}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msgs := []messages.ChatMessage{{
				Role:     messages.MessageRoleAssistant,
				Content:  "answer",
				Metadata: map[string]any{"anthropic_thinking_blocks": tc.blocks},
			}}

			params, _ := messagesToParams(msgs, nil)
			if len(params) != 1 {
				t.Fatalf("param count = %d, want 1", len(params))
			}
			var sawThinking bool
			for _, b := range params[0].Content {
				if b.Type == "thinking" {
					sawThinking = true
					if b.ThinkingText() != "chain" || b.Signature != "sig" {
						t.Errorf("thinking block content = %+v", b)
					}
				}
			}
			if !sawThinking {
				t.Errorf("thinking block was dropped")
			}
		})
	}
}

// TestMessagesToParamsRedactedThinking verifies redacted thinking
// blocks are replayed verbatim, in both the in-process and JSON-reloaded
// metadata shapes.
func TestMessagesToParamsRedactedThinking(t *testing.T) {
	block := map[string]any{"type": "redacted_thinking", "data": "opaque-blob"}

	cases := []struct {
		name   string
		blocks any
	}{
		{"in-process []map[string]any", []map[string]any{block}},
		{"JSON-reloaded []any", []any{block}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msgs := []messages.ChatMessage{{
				Role:     messages.MessageRoleAssistant,
				Content:  "answer",
				Metadata: map[string]any{"anthropic_thinking_blocks": tc.blocks},
			}}

			params, _ := messagesToParams(msgs, nil)
			if len(params) != 1 {
				t.Fatalf("param count = %d, want 1", len(params))
			}
			var sawRedacted bool
			for _, b := range params[0].Content {
				if b.Type == "redacted_thinking" {
					sawRedacted = true
					if b.Data != "opaque-blob" {
						t.Errorf("redacted data = %q, want opaque-blob", b.Data)
					}
				}
			}
			if !sawRedacted {
				t.Errorf("redacted thinking block was dropped")
			}
		})
	}
}

// TestEmptyToolResultOmitsContent is a regression test: the API
// rejects empty text blocks, so a tool that produced no output must send a
// bare tool_result (content is optional there) instead of nesting one.
func TestEmptyToolResultOmitsContent(t *testing.T) {
	params, _ := messagesToParams([]messages.ChatMessage{
		{
			Role: messages.MessageRoleAssistant,
			ToolCalls: []messages.ChatMessageToolCall{
				{ID: "toolu_1", Name: "bash", Arguments: "{}"},
			},
		},
		{Role: messages.MessageRoleTool, ToolCallID: "toolu_1", Content: "  \n"},
	}, nil)

	var result *ContentBlock
	for _, param := range params {
		for _, block := range param.Content {
			if block.Type == "tool_result" {
				result = block
			}
		}
	}
	if result == nil {
		t.Fatal("no tool_result block produced")
	}
	if len(result.Content) != 0 {
		t.Fatalf("empty tool result content = %#v, want none", result.Content)
	}
}

// TestToolResultErrorFlag: a durably recorded tool failure travels
// to Anthropic as is_error:true; successes and results with no recorded
// outcome stay is_error:false.
func TestToolResultErrorFlag(t *testing.T) {
	failed := messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: "toolu_1", Content: "boom"}
	failed.SetToolSucceeded(false)
	succeeded := messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: "toolu_2", Content: "ok"}
	succeeded.SetToolSucceeded(true)
	unrecorded := messages.ChatMessage{Role: messages.MessageRoleTool, ToolCallID: "toolu_3", Content: "legacy"}

	params, _ := messagesToParams([]messages.ChatMessage{failed, succeeded, unrecorded}, nil)

	got := map[string]bool{}
	for _, param := range params {
		for _, block := range param.Content {
			if block.Type == "tool_result" && block.IsError != nil {
				got[block.ToolUseID] = *block.IsError
			}
		}
	}
	want := map[string]bool{"toolu_1": true, "toolu_2": false, "toolu_3": false}
	for id, wantErr := range want {
		gotErr, ok := got[id]
		if !ok {
			t.Fatalf("tool_result %s missing is_error", id)
		}
		if gotErr != wantErr {
			t.Errorf("is_error for %s = %v, want %v", id, gotErr, wantErr)
		}
	}
}

// TestMaxTokensZeroUsesDefault: the CLI's "0 = provider default"
// cannot be sent as max_tokens=0, which the Messages API reserves for
// warming the prompt cache without generating a reply.
func TestMaxTokensZeroUsesDefault(t *testing.T) {
	client := NewProvider("key", "")
	params := client.BuildRequest(&contract.CompletionRequest{
		Model:          "claude-sonnet-4-5",
		Messages:       messages.User("hi"),
		MaxTokens:      0,
		ThinkingEffort: contract.EffortLevel(contract.LevelMedium),
	})
	if params.MaxTokens != defaultMaxTokens {
		t.Fatalf("max_tokens = %d, want the %d default", params.MaxTokens, defaultMaxTokens)
	}
	if params.Thinking != nil && params.Thinking.Type == ThinkingTypeEnabled && params.Thinking.BudgetTokens >= params.MaxTokens {
		t.Fatalf("thinking budget %d not below max_tokens %d", params.Thinking.BudgetTokens, params.MaxTokens)
	}
	explicit := client.BuildRequest(&contract.CompletionRequest{Model: "claude-sonnet-4-5", Messages: messages.User("hi"), MaxTokens: 4096})
	if explicit.MaxTokens != 4096 {
		t.Fatalf("explicit max_tokens = %d, want 4096", explicit.MaxTokens)
	}

	out64k := 64000
	fromCatalog := client.BuildRequest(&contract.CompletionRequest{
		Model:        "claude-sonnet-4-5",
		Messages:     messages.User("hi"),
		MaxTokens:    0,
		Capabilities: &contract.ModelCapabilities{OutputTokens: &out64k},
	})
	if fromCatalog.MaxTokens != 64000 {
		t.Fatalf("catalog max_tokens = %d, want 64000", fromCatalog.MaxTokens)
	}
}

// top_p and top_k ride with temperature: sent where the model accepts
// sampling parameters, dropped where it rejects them.
func TestSamplingFollowsTemperatureGate(t *testing.T) {
	client := NewProvider("key", "")
	sampling := contract.Sampling{TopP: 0.9, TopK: 40, MinP: 0.05}
	accepted := client.BuildRequest(&contract.CompletionRequest{Model: "claude-sonnet-4-5", Messages: messages.User("hi"), Sampling: sampling})
	if accepted.TopP != 0.9 || accepted.TopK != 40 {
		t.Fatalf("sampling not sent: top_p %v top_k %v", accepted.TopP, accepted.TopK)
	}
	rejected := client.BuildRequest(&contract.CompletionRequest{Model: "claude-opus-4-7", Messages: messages.User("hi"), Sampling: sampling})
	if rejected.TopP != 0 || rejected.TopK != 0 {
		t.Fatalf("sampling sent to a model that rejects it: top_p %v top_k %v", rejected.TopP, rejected.TopK)
	}
}

func TestMessagesToParams_MultiSystemAndParts(t *testing.T) {
	msgs := []messages.ChatMessage{
		{
			Role: messages.MessageRoleSystem,
			Parts: []messages.ContentPart{
				{Type: "text", Text: "first system"},
				{Type: "text", Text: " part"},
			},
		},
		{Role: messages.MessageRoleSystem, Content: "   "},
		{Role: messages.MessageRoleSystem, Content: "second system"},
		{Role: messages.MessageRoleUser, Content: "hello"},
		{
			Role:       messages.MessageRoleTool,
			ToolCallID: "toolu_parts",
			Parts:      []messages.ContentPart{{Type: "text", Text: "part tool result"}},
		},
	}

	params, systemPrompt := messagesToParams(msgs, nil)
	if want := "first system part\n\nsecond system"; systemPrompt != want {
		t.Fatalf("systemPrompt = %q, want %q", systemPrompt, want)
	}
	if len(params) != 2 {
		t.Fatalf("params len = %d, want 2", len(params))
	}
	toolBlocks := params[1].Content
	if len(toolBlocks) != 1 || toolBlocks[0].Type != "tool_result" || len(toolBlocks[0].Content) != 1 || toolBlocks[0].Content[0].Text != "part tool result" {
		t.Fatalf("tool_result content = %+v, want text block with 'part tool result'", toolBlocks)
	}
}

// What the Messages API refuses is left off: top_k and a low top_p while
// thinking, and temperature next to a top_p that is sent.
func TestSamplingYieldsToThinkingAndTopP(t *testing.T) {
	client := NewProvider("key", "")
	build := func(effort contract.ThinkingEffort, temp float32, sampling contract.Sampling) *MessageRequest {
		return client.BuildRequest(&contract.CompletionRequest{Model: "claude-sonnet-4-5", Messages: messages.User("hi"),
			MaxTokens: 8192, ThinkingEffort: effort, Temperature: contract.Float32Ptr(temp), Sampling: sampling})
	}
	thinking := contract.EffortLevel(contract.LevelMedium)

	low := build(thinking, 1, contract.Sampling{TopP: 0.9, TopK: 40})
	if low.Thinking == nil || low.TopK != 0 || low.TopP != 0 || low.Temperature == nil {
		t.Fatalf("thinking request: thinking %v top_k %v top_p %v temperature %v", low.Thinking, low.TopK, low.TopP, low.Temperature)
	}
	high := build(thinking, 1, contract.Sampling{TopP: 0.97})
	if high.TopP != 0.97 || high.Temperature != nil {
		t.Fatalf("thinking with top_p 0.97: top_p %v temperature %v", high.TopP, high.Temperature)
	}
	plain := build(contract.EffortOff(), 0.7, contract.Sampling{TopP: 0.9, TopK: 40})
	if plain.TopP != 0.9 || plain.TopK != 40 || plain.Temperature != nil {
		t.Fatalf("no thinking: top_p %v top_k %v temperature %v", plain.TopP, plain.TopK, plain.Temperature)
	}
}

// AdaptSampling names every control it clears, and leaves the caller's
// request the way BuildRequest would send it.
func TestAdaptSamplingReportsWhatItClears(t *testing.T) {
	features := func(notes []contract.RequestAdaptation) string {
		var names []string
		for _, note := range notes {
			names = append(names, note.Feature)
		}
		return strings.Join(names, ",")
	}
	all := contract.Sampling{TopP: 0.9, TopK: 40, MinP: 0.05, PresencePenalty: 1}

	req := &contract.CompletionRequest{Sampling: all, Temperature: contract.Float32Ptr(1)}
	if got := features(AdaptSampling(req, "claude-opus-4-7")); got != "min_p,presence_penalty,top_p,top_k" || !req.Sampling.IsZero() {
		t.Fatalf("model that rejects sampling: notes %q, sampling %+v", got, req.Sampling)
	}

	req = &contract.CompletionRequest{Sampling: all, Temperature: contract.Float32Ptr(1), MaxTokens: 8192, ThinkingEffort: contract.EffortLevel(contract.LevelHigh)}
	if got := features(AdaptSampling(req, "claude-sonnet-4-5")); got != "min_p,presence_penalty,top_k,top_p" || !req.Sampling.IsZero() || req.Temperature == nil {
		t.Fatalf("thinking: notes %q, sampling %+v, temperature %v", got, req.Sampling, req.Temperature)
	}

	// A temperature of 1 gives way to top_p without a note; another value is
	// a setting lost, and says so.
	req = &contract.CompletionRequest{Sampling: contract.Sampling{TopP: 0.9}, Temperature: contract.Float32Ptr(1)}
	if got := features(AdaptSampling(req, "claude-sonnet-4-5")); got != "" || req.Temperature != nil || req.Sampling.TopP != 0.9 {
		t.Fatalf("top_p with default temperature: notes %q, temperature %v, top_p %v", got, req.Temperature, req.Sampling.TopP)
	}
	req = &contract.CompletionRequest{Sampling: contract.Sampling{TopP: 0.9}, Temperature: contract.Float32Ptr(0.7)}
	if got := features(AdaptSampling(req, "claude-sonnet-4-5")); got != "temperature" || req.Temperature != nil {
		t.Fatalf("top_p with temperature 0.7: notes %q, temperature %v", got, req.Temperature)
	}
}

func TestMessagesToParams_AssistantTextPartsAndBoundedContent(t *testing.T) {
	msgs := []messages.ChatMessage{
		{
			Role:    messages.MessageRoleUser,
			Content: "bounded user prompt",
			Parts:   []messages.ContentPart{{Type: "artifact", FileName: "message.txt"}},
		},
		{
			Role: messages.MessageRoleAssistant,
			Parts: []messages.ContentPart{
				{Type: "text", Text: "Checking now."},
				{Type: "text", Text: "Tool call c1 (lookup): {}"},
			},
		},
		{
			Role:    messages.MessageRoleAssistant,
			Content: "bounded assistant reply",
			Parts:   []messages.ContentPart{{Type: "artifact", FileName: "message.txt"}},
		},
		{
			Role:    messages.MessageRoleAssistant,
			Content: "ignored when text part present",
			Parts:   []messages.ContentPart{{Type: "text", Text: "authoritative part"}},
		},
	}

	params, _ := messagesToParams(msgs, nil)
	if len(params) != 4 {
		t.Fatalf("params len = %d, want 4", len(params))
	}
	if len(params[0].Content) != 1 || params[0].Content[0].Text != "bounded user prompt" {
		t.Fatalf("bounded user blocks = %+v, want [bounded user prompt]", params[0].Content)
	}
	if len(params[1].Content) != 2 || params[1].Content[0].Text != "Checking now." || params[1].Content[1].Text != "Tool call c1 (lookup): {}" {
		t.Fatalf("flattened assistant blocks = %+v, want two text blocks", params[1].Content)
	}
	if len(params[2].Content) != 1 || params[2].Content[0].Text != "bounded assistant reply" {
		t.Fatalf("bounded assistant blocks = %+v, want [bounded assistant reply]", params[2].Content)
	}
	if len(params[3].Content) != 1 || params[3].Content[0].Text != "authoritative part" {
		t.Fatalf("assistant with both Content and text Part = %+v, want [authoritative part]", params[3].Content)
	}
}

func TestBuildRequest_ThinkingBlockBinding(t *testing.T) {
	provider := NewProvider("", "")
	withSigned := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "first"},
		{
			Role:    messages.MessageRoleAssistant,
			Content: "reply",
			Metadata: map[string]any{
				ThinkingBlocksKey: []map[string]any{{"type": "thinking", "thinking": "chain", "signature": "sig"}},
			},
		},
		{Role: messages.MessageRoleUser, Content: "second"},
	}
	withRedacted := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "first"},
		{
			Role:    messages.MessageRoleAssistant,
			Content: "reply",
			Metadata: map[string]any{
				ThinkingBlocksKey: []map[string]any{{"type": "redacted_thinking", "data": "opaque"}},
			},
		},
		{Role: messages.MessageRoleUser, Content: "second"},
	}
	noThinking := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "first"},
	}

	tests := []struct {
		name        string
		model       string
		effort      contract.ThinkingEffort
		msgs        []messages.ChatMessage
		wantBinding bool
	}{
		{"adaptive_signed_replay", "claude-fable-5-2", contract.EffortLevel(contract.LevelMedium), withSigned, true},
		{"adaptive_redacted_replay", "claude-opus-5-5", contract.EffortLevel(contract.LevelHigh), withRedacted, true},
		{"adaptive_no_replay", "claude-fable-5-2", contract.EffortLevel(contract.LevelMedium), noThinking, false},
		{"legacy_signed_replay", "claude-sonnet-4-5", contract.EffortLevel(contract.LevelMedium), withSigned, false},
		{"adaptive_thinking_off", "claude-fable-5-2", contract.EffortOff(), withSigned, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params := provider.BuildRequest(&contract.CompletionRequest{
				Model:          tc.model,
				MaxTokens:      8192,
				ThinkingEffort: tc.effort,
				Messages:       tc.msgs,
			})
			gotBinding := params.Thinking != nil && params.Thinking.BlockBinding != nil
			if gotBinding != tc.wantBinding {
				t.Fatalf("BlockBinding set = %v, want %v (thinking=%+v)", gotBinding, tc.wantBinding, params.Thinking)
			}
			if gotBinding && params.Thinking.BlockBinding.PrefixMismatchBehavior != PrefixMismatchDropBlock {
				t.Fatalf("PrefixMismatchBehavior = %q, want %q", params.Thinking.BlockBinding.PrefixMismatchBehavior, PrefixMismatchDropBlock)
			}
		})
	}
}

func TestThinkingBlockBindingFallbacks(t *testing.T) {
	const prodSignatureErr = `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block. The block is bound to a different conversation. Remove the block, or set ` + "`thinking.block_binding.prefix_mismatch_behavior`" + ` to \"drop_block\". That setting requires the ` + "`thinking-binding-controls-2026-08-01`" + ` value in the ` + "`anthropic-beta`" + ` header. The ` + "`tools`" + ` list differs from the one this block was created with."}}`
	const unsupportedBindingErr = `{"type":"error","error":{"type":"invalid_request_error","message":"thinking.block_binding: Extra inputs are not permitted"}}`
	const unrelatedErr = `{"type":"error","error":{"type":"invalid_request_error","message":"bad thinking config"}}`

	history := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "first"},
		{
			Role:    messages.MessageRoleAssistant,
			Content: "answer",
			Metadata: map[string]any{
				ThinkingBlocksKey: []map[string]any{
					{"type": "thinking", "thinking": "chain", "signature": "stale-sig"},
					{"type": "redacted_thinking", "data": "opaque"},
				},
			},
		},
		{
			// Signed tool call turn: stripping thinking blocks must keep the
			// tool_use call intact alongside its matching tool_result.
			Role: messages.MessageRoleAssistant,
			ToolCalls: []messages.ChatMessageToolCall{
				{ID: "toolu_1", Name: "lookup", Arguments: `{"q":"alpha"}`},
			},
			Metadata: map[string]any{
				ThinkingBlocksKey: []map[string]any{
					{"type": "thinking", "thinking": "plan lookup", "signature": "stale-sig-tool"},
				},
			},
		},
		{
			Role:       messages.MessageRoleTool,
			ToolCallID: "toolu_1",
			ToolName:   "lookup",
			Content:    "found alpha",
		},
		{
			// Assistant turn with only a thinking block: stripping must omit it
			// rather than sending empty content: [].
			Role: messages.MessageRoleAssistant,
			Metadata: map[string]any{
				ThinkingBlocksKey: []map[string]any{
					{"type": "thinking", "thinking": "aborted", "signature": "stale-sig-2"},
				},
			},
		},
		{Role: messages.MessageRoleUser, Content: "second"},
	}

	assertStrippedHistory := func(t *testing.T, msgs []MessageParam) {
		t.Helper()
		if hasReplayedThinkingBlocks(msgs) {
			t.Fatalf("still had thinking blocks: %+v", msgs)
		}
		// Thinking-only assistant message was omitted; 5 messages remain:
		// user("first"), assistant("answer"), assistant(tool_use), user(tool_result), user("second").
		if len(msgs) != 5 {
			t.Fatalf("message count = %d, want 5: %+v", len(msgs), msgs)
		}
		if len(msgs[1].Content) != 1 || msgs[1].Content[0].Type != "text" || msgs[1].Content[0].Text != "answer" {
			t.Errorf("assistant text turn = %+v, want [text:answer]", msgs[1].Content)
		}
		if len(msgs[2].Content) != 1 {
			t.Fatalf("tool_use turn blocks = %+v, want 1 block", msgs[2].Content)
		}
		call := msgs[2].Content[0]
		if call.Type != "tool_use" || call.ID != "toolu_1" || call.Name != "lookup" || string(call.Input) != `{"q":"alpha"}` {
			t.Errorf("tool_use block = %+v, want toolu_1 lookup {\"q\":\"alpha\"}", call)
		}
		if len(msgs[3].Content) != 1 {
			t.Fatalf("tool_result turn blocks = %+v, want 1 block", msgs[3].Content)
		}
		res := msgs[3].Content[0]
		if res.Type != "tool_result" || res.ToolUseID != "toolu_1" || len(res.Content) != 1 || res.Content[0].Text != "found alpha" {
			t.Errorf("tool_result block = %+v, want toolu_1 'found alpha'", res)
		}
	}

	writeOK := func(w http.ResponseWriter, stream bool) {
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write([]byte(
				"event: message_start\n" +
					"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":5}}}\n\n" +
					"event: content_block_start\n" +
					"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
					"event: content_block_delta\n" +
					"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"recovered\"}}\n\n" +
					"event: content_block_stop\n" +
					"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
					"event: message_delta\n" +
					"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n" +
					"event: message_stop\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"recovered"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}}`))
	}

	complete := func(p *Provider, req *contract.CompletionRequest) (string, error) {
		msg, err := contract.Complete(context.Background(), p, req)
		if err != nil {
			return "", err
		}
		return msg.GetContent(), nil
	}

	type seenReq struct {
		beta string
		req  MessageRequest
	}

	for _, stream := range []bool{true, false} {
		mode := "buffered"
		streamMode := contract.Buffered
		if stream {
			mode = "streaming"
			streamMode = contract.Streaming
		}

		t.Run(mode+"/adaptive_sends_drop_block_succeeds_first_try", func(t *testing.T) {
			var seen []seenReq
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var req MessageRequest
				if err := json.Unmarshal(raw, &req); err != nil {
					t.Errorf("decode request: %v", err)
				}
				seen = append(seen, seenReq{beta: r.Header.Get("anthropic-beta"), req: req})
				writeOK(w, stream)
			}))
			defer srv.Close()

			p := NewProvider("test-key", srv.URL)
			got, err := complete(p, &contract.CompletionRequest{
				Model:          "claude-fable-5-2",
				MaxTokens:      4096,
				ThinkingEffort: contract.EffortLevel(contract.LevelMedium),
				Messages:       history,
				StreamMode:     streamMode,
			})
			if err != nil || got != "recovered" {
				t.Fatalf("got=%q err=%v", got, err)
			}
			if len(seen) != 1 {
				t.Fatalf("attempts = %d, want 1", len(seen))
			}
			if seen[0].beta != thinkingBindingBetaVersion {
				t.Errorf("anthropic-beta = %q, want %q", seen[0].beta, thinkingBindingBetaVersion)
			}
			if seen[0].req.Thinking == nil || seen[0].req.Thinking.BlockBinding == nil ||
				seen[0].req.Thinking.BlockBinding.PrefixMismatchBehavior != PrefixMismatchDropBlock {
				t.Errorf("thinking = %+v, want drop_block", seen[0].req.Thinking)
			}
		})

		t.Run(mode+"/thinking_off_stale_signature_strips_and_retries", func(t *testing.T) {
			var seen []seenReq
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var req MessageRequest
				_ = json.Unmarshal(raw, &req)
				seen = append(seen, seenReq{beta: r.Header.Get("anthropic-beta"), req: req})
				if len(seen) == 1 {
					w.WriteHeader(http.StatusBadRequest)
					w.Write([]byte(prodSignatureErr))
					return
				}
				writeOK(w, stream)
			}))
			defer srv.Close()

			p := NewProvider("test-key", srv.URL)
			got, err := complete(p, &contract.CompletionRequest{
				Model:          "claude-fable-5-2",
				MaxTokens:      4096,
				ThinkingEffort: contract.EffortOff(),
				Messages:       history,
				StreamMode:     streamMode,
			})
			if err != nil || got != "recovered" {
				t.Fatalf("got=%q err=%v", got, err)
			}
			if len(seen) != 2 {
				t.Fatalf("attempts = %d, want 2", len(seen))
			}
			if !hasReplayedThinkingBlocks(seen[0].req.Messages) {
				t.Errorf("attempt 1 should include replayed thinking blocks")
			}
			assertStrippedHistory(t, seen[1].req.Messages)
		})

		t.Run(mode+"/unsupported_block_binding_drops_binding_and_keeps_thinking", func(t *testing.T) {
			var seen []seenReq
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var req MessageRequest
				_ = json.Unmarshal(raw, &req)
				seen = append(seen, seenReq{beta: r.Header.Get("anthropic-beta"), req: req})
				if len(seen) == 1 {
					w.WriteHeader(http.StatusBadRequest)
					w.Write([]byte(unsupportedBindingErr))
					return
				}
				writeOK(w, stream)
			}))
			defer srv.Close()

			p := NewProvider("test-key", srv.URL)
			got, err := complete(p, &contract.CompletionRequest{
				Model:          "claude-sonnet-4-6",
				MaxTokens:      4096,
				ThinkingEffort: contract.EffortLevel(contract.LevelMedium),
				Messages:       history,
				StreamMode:     streamMode,
			})
			if err != nil || got != "recovered" {
				t.Fatalf("got=%q err=%v", got, err)
			}
			if len(seen) != 2 {
				t.Fatalf("attempts = %d, want 2", len(seen))
			}
			if seen[0].beta != thinkingBindingBetaVersion || seen[1].beta != "" {
				t.Errorf("betas = [%q, %q], want [%q, \"\"]", seen[0].beta, seen[1].beta, thinkingBindingBetaVersion)
			}
			if seen[1].req.Thinking == nil || seen[1].req.Thinking.BlockBinding != nil {
				t.Errorf("attempt 2 thinking = %+v, want nil BlockBinding", seen[1].req.Thinking)
			}
			if !hasReplayedThinkingBlocks(seen[1].req.Messages) {
				t.Errorf("attempt 2 should preserve thinking blocks when only block_binding was unsupported")
			}
		})

		t.Run(mode+"/unsupported_binding_then_signature_mismatch_strips_blocks", func(t *testing.T) {
			var seen []seenReq
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var req MessageRequest
				_ = json.Unmarshal(raw, &req)
				seen = append(seen, seenReq{beta: r.Header.Get("anthropic-beta"), req: req})
				switch len(seen) {
				case 1:
					w.WriteHeader(http.StatusBadRequest)
					w.Write([]byte(unsupportedBindingErr))
				case 2:
					w.WriteHeader(http.StatusBadRequest)
					w.Write([]byte(prodSignatureErr))
				default:
					writeOK(w, stream)
				}
			}))
			defer srv.Close()

			p := NewProvider("test-key", srv.URL)
			got, err := complete(p, &contract.CompletionRequest{
				Model:          "claude-sonnet-4-6",
				MaxTokens:      4096,
				ThinkingEffort: contract.EffortLevel(contract.LevelMedium),
				Messages:       history,
				StreamMode:     streamMode,
			})
			if err != nil || got != "recovered" {
				t.Fatalf("got=%q err=%v", got, err)
			}
			if len(seen) != 3 {
				t.Fatalf("attempts = %d, want 3", len(seen))
			}
			if seen[2].beta != "" {
				t.Errorf("attempt 3 beta = %q, want empty", seen[2].beta)
			}
			assertStrippedHistory(t, seen[2].req.Messages)
		})

		t.Run(mode+"/refused_block_binding_is_remembered_per_model", func(t *testing.T) {
			var seen []seenReq
			bound := func(r seenReq) bool { return r.req.Thinking != nil && r.req.Thinking.BlockBinding != nil }
			// This endpoint refuses every request that carries the binding.
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var req MessageRequest
				_ = json.Unmarshal(raw, &req)
				seen = append(seen, seenReq{beta: r.Header.Get("anthropic-beta"), req: req})
				if bound(seen[len(seen)-1]) {
					w.WriteHeader(http.StatusBadRequest)
					w.Write([]byte(unsupportedBindingErr))
					return
				}
				writeOK(w, stream)
			}))
			defer srv.Close()

			ask := func(p *Provider, model string) {
				t.Helper()
				got, err := complete(p, &contract.CompletionRequest{
					Model:          model,
					MaxTokens:      4096,
					ThinkingEffort: contract.EffortLevel(contract.LevelMedium),
					Messages:       history,
					StreamMode:     streamMode,
				})
				if err != nil || got != "recovered" {
					t.Fatalf("%s: got=%q err=%v", model, got, err)
				}
			}
			// wantAttempts checks the requests the last ask added: whether each
			// carried the binding, in order.
			checked := 0
			wantAttempts := func(what string, want ...bool) {
				t.Helper()
				added := seen[checked:]
				checked = len(seen)
				if len(added) != len(want) {
					t.Fatalf("%s: %d attempts, want %d", what, len(added), len(want))
				}
				for i, r := range added {
					if bound(r) != want[i] || (r.beta == thinkingBindingBetaVersion) != want[i] {
						t.Fatalf("%s: attempt %d carried the binding = %v (anthropic-beta %q), want %v", what, i+1, bound(r), r.beta, want[i])
					}
					if r.req.Thinking == nil || !hasReplayedThinkingBlocks(r.req.Messages) {
						t.Fatalf("%s: attempt %d lost its thinking: %+v", what, i+1, r.req.Thinking)
					}
				}
			}

			p := NewProvider("test-key", srv.URL)
			ask(p, "claude-sonnet-4-6")
			wantAttempts("the first request to a model", true, false)
			ask(p, "claude-sonnet-4-6")
			wantAttempts("the next request to the refused model", false)
			ask(p, "claude-fable-5-2")
			wantAttempts("the first request to another model", true, false)
			ask(p, "claude-fable-5-2")
			wantAttempts("the next request to the other model", false)
			ask(p, "claude-sonnet-4-6")
			wantAttempts("a later request to the first model", false)
			// The memory is the provider's: another one asks its endpoint afresh.
			ask(NewProvider("test-key", srv.URL), "claude-sonnet-4-6")
			wantAttempts("the first request from another provider", true, false)
		})

		t.Run(mode+"/unrelated_400_is_not_retried", func(t *testing.T) {
			var calls int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(unrelatedErr))
			}))
			defer srv.Close()

			p := NewProvider("test-key", srv.URL)
			_, err := complete(p, &contract.CompletionRequest{
				Model:          "claude-fable-5-2",
				MaxTokens:      4096,
				ThinkingEffort: contract.EffortLevel(contract.LevelMedium),
				Messages:       history,
				StreamMode:     streamMode,
			})
			if err == nil {
				t.Fatal("expected error")
			}
			if calls != 1 {
				t.Fatalf("calls = %d, want 1", calls)
			}
		})
	}

	t.Run("streaming/mid_stream_error_is_not_retried", func(t *testing.T) {
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write([]byte(
				"event: message_start\n" +
					"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":5}}}\n\n" +
					"event: error\n" +
					"data: " + prodSignatureErr + "\n\n"))
		}))
		defer srv.Close()

		p := NewProvider("test-key", srv.URL)
		_, err := complete(p, &contract.CompletionRequest{
			Model:          "claude-fable-5-2",
			MaxTokens:      4096,
			ThinkingEffort: contract.EffortOff(),
			Messages:       history,
			StreamMode:     contract.Streaming,
		})
		if err == nil {
			t.Fatal("expected stream error")
		}
		if calls != 1 {
			t.Fatalf("calls = %d, want 1 (mid-stream error must not retry)", calls)
		}
	})
}

// writeThinkingReply answers with a thinking block that carries signature,
// and the text "ok". transformations is the reply's input_transformations
// array, and late the one a stream repeats on message_delta; an empty one is
// left out of the reply.
func writeThinkingReply(w http.ResponseWriter, stream bool, signature, transformations, late string) {
	field := func(array string) string {
		if array == "" {
			return ""
		}
		return `,"input_transformations":` + array
	}
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"msg_1","role":"assistant","content":[{"type":"thinking","thinking":"","signature":"` + signature + `"},{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}` + field(transformations) + `}`))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Write([]byte("data: " + strings.Join([]string{
		`{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":5}` + field(transformations) + `}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"` + signature + `"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"ok"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}` + field(late) + `}`,
		`{"type":"message_stop"}`,
	}, "\n\ndata: ") + "\n\n"))
}

// TestRefusedThinkingStaysOut: a request whose replayed thinking the API
// refuses is resent without it, and the API checks later thinking against the
// conversation as that request carried it. The reply records the strip, so
// later requests leave the same blocks out instead of each failing once and
// losing the thinking produced since.
func TestRefusedThinkingStaysOut(t *testing.T) {
	const refusedSignature = `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block."}}`
	const refusedBinding = `{"type":"error","error":{"type":"invalid_request_error","message":"thinking.block_binding: Extra inputs are not permitted"}}`

	// attempt is what one request carried: the signatures of its thinking
	// blocks, in order, and whether it set thinking.block_binding.
	type attempt struct {
		signatures []string
		bound      bool
	}
	for _, stream := range []bool{true, false} {
		mode, streamMode := "buffered", contract.Buffered
		if stream {
			mode, streamMode = "streaming", contract.Streaming
		}
		// converse starts a session whose history holds thinking another
		// endpoint signed. refuse returns the error body for an attempt the
		// endpoint rejects; every other attempt gets a reply signed with the
		// attempt's number. ask sends the history, then stores the reply and
		// the next user turn as a session would.
		converse := func(t *testing.T, refuse func(attempt) string) (ask func() messages.ChatMessage, attempts *[]attempt) {
			t.Helper()
			attempts = &[]attempt{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var req MessageRequest
				if err := json.Unmarshal(raw, &req); err != nil {
					t.Errorf("decode request: %v", err)
				}
				got := attempt{bound: req.Thinking != nil && req.Thinking.BlockBinding != nil}
				for _, m := range req.Messages {
					for _, b := range m.Content {
						if b.Type == "thinking" {
							got.signatures = append(got.signatures, b.Signature)
						}
					}
				}
				*attempts = append(*attempts, got)
				if body := refuse(got); body != "" {
					w.WriteHeader(http.StatusBadRequest)
					w.Write([]byte(body))
					return
				}
				writeThinkingReply(w, stream, "signed-"+strconv.Itoa(len(*attempts)), "", "")
			}))
			t.Cleanup(srv.Close)

			p := NewProvider("test-key", srv.URL)
			history := []messages.ChatMessage{
				{Role: messages.MessageRoleUser, Content: "first"},
				{
					Role:    messages.MessageRoleAssistant,
					Content: "answer",
					Metadata: map[string]any{
						ThinkingBlocksKey: []map[string]any{{"type": "thinking", "thinking": "chain", "signature": "foreign"}},
					},
				},
				{Role: messages.MessageRoleUser, Content: "second"},
			}
			return func() messages.ChatMessage {
				t.Helper()
				reply, err := contract.Complete(context.Background(), p, &contract.CompletionRequest{
					Model:          "claude-fable-5-2",
					MaxTokens:      4096,
					ThinkingEffort: contract.EffortLevel(contract.LevelMedium),
					Messages:       history,
					StreamMode:     streamMode,
				})
				if err != nil || reply.GetContent() != "ok" {
					t.Fatalf("reply = %+v, err = %v", reply, err)
				}
				stored := reloadMessage(t, *reply)
				history = append(history, stored, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "next"})
				return stored
			}, attempts
		}
		isReset := func(msg messages.ChatMessage) bool {
			reset, _ := msg.Metadata[thinkingResetKey].(bool)
			return reset
		}

		t.Run(mode+"/refused_signature_is_recorded", func(t *testing.T) {
			ask, attempts := converse(t, func(a attempt) string {
				if slices.Contains(a.signatures, "foreign") {
					return refusedSignature
				}
				return ""
			})
			first, second, third := ask(), ask(), ask()
			want := []attempt{
				{signatures: []string{"foreign"}, bound: true}, // refused
				{}, // resent without thinking
				{signatures: []string{"signed-2"}, bound: true},
				{signatures: []string{"signed-2", "signed-3"}, bound: true},
			}
			if !reflect.DeepEqual(*attempts, want) {
				t.Fatalf("attempts = %+v, want %+v", *attempts, want)
			}
			if !isReset(first) || isReset(second) || isReset(third) {
				t.Fatalf("replies marked %s = %v, %v, %v, want only the one that followed the refusal", thinkingResetKey, isReset(first), isReset(second), isReset(third))
			}
		})

		t.Run(mode+"/refused_binding_is_not", func(t *testing.T) {
			ask, attempts := converse(t, func(a attempt) string {
				if a.bound {
					return refusedBinding
				}
				return ""
			})
			first, second := ask(), ask()
			want := []attempt{
				{signatures: []string{"foreign"}, bound: true}, // refused
				{signatures: []string{"foreign"}},
				{signatures: []string{"foreign", "signed-2"}},
			}
			if !reflect.DeepEqual(*attempts, want) {
				t.Fatalf("attempts = %+v, want %+v", *attempts, want)
			}
			if isReset(first) || isReset(second) {
				t.Fatalf("a reply was marked %s though its request kept its thinking", thinkingResetKey)
			}
		})
	}
}

// sentThinking is a thinking block of a request: its signature, or the data
// of a redacted one, and its place as input_transformations names places.
type sentThinking struct{ name, path string }

// describeRequest renders a request's messages as "role(blocks)" turns, each
// thinking block with its name, and lists those blocks in order.
func describeRequest(req *MessageRequest) (shape string, thinking []sentThinking) {
	var turns []string
	for m, msg := range req.Messages {
		var blocks []string
		for b, block := range msg.Content {
			name := block.Signature
			if block.Type == "redacted_thinking" {
				name = block.Data
			}
			if !isThinkingBlockType(block.Type) {
				blocks = append(blocks, block.Type)
				continue
			}
			blocks = append(blocks, block.Type+":"+name)
			thinking = append(thinking, sentThinking{name, "messages." + strconv.Itoa(m) + ".content." + strconv.Itoa(b)})
		}
		turns = append(turns, msg.Role+"("+strings.Join(blocks, " ")+")")
	}
	return strings.Join(turns, " "), thinking
}

// dropsEndpoint is a Messages endpoint that reports the thinking it leaves
// out, as the API does for a request that carries the binding beta. report
// names the blocks the n-th request loses, by reason, and optionally the
// ones a stream reports again on message_delta. It returns a provider for
// the endpoint and the requests it has taken, as describeRequest renders them.
func dropsEndpoint(t *testing.T, stream bool, report func(n int) (dropped map[string]string, late *map[string]string)) (*Provider, *[]string) {
	t.Helper()
	requests := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req MessageRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		shape, thinking := describeRequest(&req)
		*requests = append(*requests, shape)
		array := func(dropped map[string]string) string {
			entries := []InputTransformation{}
			for _, block := range thinking {
				if reason, ok := dropped[block.name]; ok {
					entries = append(entries, InputTransformation{Type: TransformationThinkingDropped, Path: block.path, Reason: reason})
				}
			}
			encoded, _ := json.Marshal(entries)
			return string(encoded)
		}
		var transformations, lateTransformations string
		if r.Header.Get("anthropic-beta") != "" {
			dropped, late := report(len(*requests))
			transformations = array(dropped)
			if late != nil {
				lateTransformations = array(*late)
			}
		}
		writeThinkingReply(w, stream, "signed-"+strconv.Itoa(len(*requests)), transformations, lateTransformations)
	}))
	t.Cleanup(srv.Close)
	return NewProvider("test-key", srv.URL), requests
}

// signedThinking is the metadata of a reply that produced signed thinking
// blocks with these signatures.
func signedThinking(signatures ...string) map[string]any {
	blocks := make([]map[string]any, len(signatures))
	for i, signature := range signatures {
		blocks[i] = map[string]any{"type": "thinking", "thinking": "", "signature": signature}
	}
	return map[string]any{ThinkingBlocksKey: blocks}
}

// TestDroppedThinkingStaysOut: with drop_block the API leaves a replayed
// thinking block out of a request when the conversation before it has
// changed, and lists it in the reply's input_transformations. It does so on
// every request that carries the block, so the reply records the blocks and
// later requests omit exactly those. They keep the rest: thinking the change
// did not reach, thinking left out only because another model produced it,
// and thinking produced since. The record holds for the system prompt and
// tools it was made under: a request with others carries the blocks again,
// since there they may match, and its reply records what the API finds.
func TestDroppedThinkingStaysOut(t *testing.T) {
	for _, stream := range []bool{true, false} {
		mode, streamMode := "buffered", contract.Buffered
		if stream {
			mode, streamMode = "streaming", contract.Streaming
		}
		t.Run(mode, func(t *testing.T) {
			p, requests := dropsEndpoint(t, stream, func(int) (map[string]string, *map[string]string) {
				return map[string]string{
					"stale-1":    ReasonPrefixBindingMismatch,
					"stale-data": ReasonPrefixBindingMismatch,
					"stale-2":    ReasonPrefixBindingMismatch,
					"elsewhere":  "model_binding_mismatch",
				}, nil
			})
			lookup := signedThinking("stale-1")
			lookup[ThinkingBlocksKey] = append(lookup[ThinkingBlocksKey].([]map[string]any), map[string]any{"type": "redacted_thinking", "data": "stale-data"})
			history := []messages.ChatMessage{
				{Role: messages.MessageRoleUser, Content: "first"},
				{Role: messages.MessageRoleAssistant, Content: "one", Metadata: signedThinking("kept")},
				{Role: messages.MessageRoleUser, Content: "second"},
				{
					Role:      messages.MessageRoleAssistant,
					ToolCalls: []messages.ChatMessageToolCall{{ID: "toolu_1", Name: "lookup", Arguments: `{"q":"alpha"}`}},
					Metadata:  lookup,
				},
				{Role: messages.MessageRoleTool, ToolCallID: "toolu_1", ToolName: "lookup", Content: "found alpha"},
				{Role: messages.MessageRoleAssistant, Content: "two", Metadata: signedThinking("elsewhere")},
				{Role: messages.MessageRoleUser, Content: "third"},
				// A turn that holds nothing but thinking goes with it.
				{Role: messages.MessageRoleAssistant, Metadata: signedThinking("stale-2")},
				{Role: messages.MessageRoleUser, Content: "fourth"},
			}
			// ask sends the history, then stores the reply and the next
			// user turn as a session would.
			ask := func() messages.ChatMessage {
				t.Helper()
				reply, err := contract.Complete(context.Background(), p, &contract.CompletionRequest{
					Model:          "claude-fable-5-2",
					MaxTokens:      4096,
					ThinkingEffort: contract.EffortLevel(contract.LevelMedium),
					Messages:       history,
					StreamMode:     streamMode,
				})
				if err != nil || reply.GetContent() != "ok" {
					t.Fatalf("reply = %+v, err = %v", reply, err)
				}
				stored := reloadMessage(t, *reply)
				history = append(history, stored, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "next"})
				return stored
			}
			first, second := ask(), ask()
			// The record names blocks, not places: it holds in a view of
			// the transcript that starts later.
			history = history[2:]
			third := ask()
			// Under another system prompt, as after a change of model, the
			// blocks are sent again and the API judges them again.
			history = append([]messages.ChatMessage{{Role: messages.MessageRoleSystem, Content: "another prompt"}}, history...)
			fourth, fifth := ask(), ask()

			const tail = "assistant(tool_use) user(tool_result) " +
				"assistant(thinking:elsewhere text) user(text) user(text) " +
				"assistant(thinking:signed-1 text) user(text) assistant(thinking:signed-2 text) user(text)"
			want := []string{
				"user(text) assistant(thinking:kept text) user(text) " +
					"assistant(thinking:stale-1 redacted_thinking:stale-data tool_use) user(tool_result) " +
					"assistant(thinking:elsewhere text) user(text) assistant(thinking:stale-2) user(text)",
				"user(text) assistant(thinking:kept text) user(text) " +
					"assistant(tool_use) user(tool_result) " +
					"assistant(thinking:elsewhere text) user(text) user(text) " +
					"assistant(thinking:signed-1 text) user(text)",
				"user(text) " + tail,
				"user(text) " +
					"assistant(thinking:stale-1 redacted_thinking:stale-data tool_use) user(tool_result) " +
					"assistant(thinking:elsewhere text) user(text) assistant(thinking:stale-2) user(text) " +
					"assistant(thinking:signed-1 text) user(text) assistant(thinking:signed-2 text) user(text) " +
					"assistant(thinking:signed-3 text) user(text)",
				"user(text) " + tail + " assistant(thinking:signed-3 text) user(text) assistant(thinking:signed-4 text) user(text)",
			}
			if len(*requests) != len(want) {
				t.Fatalf("requests = %d, want %d", len(*requests), len(want))
			}
			for i, got := range *requests {
				if got != want[i] {
					t.Fatalf("request %d carried\n%s\nwant\n%s", i+1, got, want[i])
				}
			}

			blocks := []any{
				thinkingBlockID(&ContentBlock{Type: "thinking", Signature: "stale-1"}),
				thinkingBlockID(&ContentBlock{Type: "redacted_thinking", Data: "stale-data"}),
				thinkingBlockID(&ContentBlock{Type: "thinking", Signature: "stale-2"}),
			}
			for _, tc := range []struct {
				reply  messages.ChatMessage
				system []*ContentBlock // of the request it answered, when it records blocks
			}{
				{reply: first, system: []*ContentBlock{}},
				{reply: second},
				{reply: third},
				{reply: fourth, system: []*ContentBlock{textBlock("another prompt")}},
				{reply: fifth},
			} {
				var record any
				if tc.system != nil {
					record = map[string]any{
						droppedUnderField:  systemAndToolsID(&MessageRequest{System: tc.system}),
						droppedBlocksField: blocks,
					}
				}
				if got := tc.reply.Metadata[thinkingDroppedKey]; !reflect.DeepEqual(got, record) {
					t.Fatalf("a reply records %v under %s, want %v", got, thinkingDroppedKey, record)
				}
			}
		})
	}
}

// TestLateInputTransformationsReplaceEarlier: a streamed response that
// changed hands on the server repeats input_transformations on message_delta,
// and that one counts in place of message_start's.
func TestLateInputTransformationsReplaceEarlier(t *testing.T) {
	prefix := func(names ...string) map[string]string {
		dropped := map[string]string{}
		for _, name := range names {
			dropped[name] = ReasonPrefixBindingMismatch
		}
		return dropped
	}
	for _, tc := range []struct {
		name string
		late *map[string]string
		want string // the thinking the second request replays
	}{
		{"no late report", nil, "thinking:two thinking:signed-1"},
		{"a late report of another block", new(prefix("two")), "thinking:one thinking:signed-1"},
		{"a late report of nothing", new(prefix()), "thinking:one thinking:two thinking:signed-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, requests := dropsEndpoint(t, true, func(n int) (map[string]string, *map[string]string) {
				if n > 1 {
					return nil, nil
				}
				return prefix("one"), tc.late
			})
			history := []messages.ChatMessage{
				{Role: messages.MessageRoleUser, Content: "first"},
				{Role: messages.MessageRoleAssistant, Content: "a", Metadata: signedThinking("one")},
				{Role: messages.MessageRoleUser, Content: "second"},
				{Role: messages.MessageRoleAssistant, Content: "b", Metadata: signedThinking("two")},
				{Role: messages.MessageRoleUser, Content: "third"},
			}
			for range 2 {
				reply, err := contract.Complete(context.Background(), p, &contract.CompletionRequest{
					Model:          "claude-fable-5-2",
					MaxTokens:      4096,
					ThinkingEffort: contract.EffortLevel(contract.LevelMedium),
					Messages:       history,
					StreamMode:     contract.Streaming,
				})
				if err != nil {
					t.Fatal(err)
				}
				history = append(history, reloadMessage(t, *reply), messages.ChatMessage{Role: messages.MessageRoleUser, Content: "next"})
			}
			if len(*requests) != 2 {
				t.Fatalf("requests = %d, want 2", len(*requests))
			}
			var got []string
			for _, block := range strings.FieldsFunc((*requests)[1], func(r rune) bool { return r == ' ' || r == '(' || r == ')' }) {
				if strings.HasPrefix(block, "thinking:") {
					got = append(got, block)
				}
			}
			if strings.Join(got, " ") != tc.want {
				t.Fatalf("second request replayed %q, want %q", strings.Join(got, " "), tc.want)
			}
		})
	}
}

// TestDroppedThinkingIDs: only a thinking block left out because the
// conversation before it changed is recorded, and only when the entry names
// a thinking block of the request.
func TestDroppedThinkingIDs(t *testing.T) {
	sent := []MessageParam{
		{Role: "user", Content: []*ContentBlock{textBlock("question")}},
		{Role: "assistant", Content: []*ContentBlock{
			{Type: "thinking", Thinking: new(""), Signature: "signature"},
			{Type: "redacted_thinking", Data: "data"},
			textBlock("answer"),
		}},
	}
	signed := thinkingBlockID(sent[1].Content[0])
	redacted := thinkingBlockID(sent[1].Content[1])
	if signed == redacted || len(signed) != 16 {
		t.Fatalf("block IDs = %q and %q, want two distinct 16-character digests", signed, redacted)
	}
	for _, tc := range []struct {
		name  string
		entry InputTransformation
		want  []string
	}{
		{"a thinking block", InputTransformation{"thinking_dropped", "messages.1.content.0", "prefix_binding_mismatch"}, []string{signed}},
		{"a redacted thinking block", InputTransformation{"thinking_dropped", "messages.1.content.1", "prefix_binding_mismatch"}, []string{redacted}},
		{"another model's block", InputTransformation{"thinking_dropped", "messages.1.content.0", "model_binding_mismatch"}, nil},
		{"another account's block", InputTransformation{"thinking_dropped", "messages.1.content.0", "organization_binding_mismatch"}, nil},
		{"a block the model still read", InputTransformation{"thinking_mismatch_allowed", "messages.1.content.0", "prefix_binding_mismatch"}, nil},
		{"an unknown reason", InputTransformation{"thinking_dropped", "messages.1.content.0", "a_later_check"}, nil},
		{"an unknown type", InputTransformation{"a_later_transformation", "messages.1.content.0", "prefix_binding_mismatch"}, nil},
		{"a block that is not thinking", InputTransformation{"thinking_dropped", "messages.1.content.2", "prefix_binding_mismatch"}, nil},
		{"no such block", InputTransformation{"thinking_dropped", "messages.1.content.3", "prefix_binding_mismatch"}, nil},
		{"no such message", InputTransformation{"thinking_dropped", "messages.2.content.0", "prefix_binding_mismatch"}, nil},
		{"a negative place", InputTransformation{"thinking_dropped", "messages.-1.content.0", "prefix_binding_mismatch"}, nil},
		{"a place that is not a number", InputTransformation{"thinking_dropped", "messages.one.content.0", "prefix_binding_mismatch"}, nil},
		{"a path into a block", InputTransformation{"thinking_dropped", "messages.1.content.0.thinking", "prefix_binding_mismatch"}, nil},
		{"a path to a message", InputTransformation{"thinking_dropped", "messages.1", "prefix_binding_mismatch"}, nil},
		{"a path outside the messages", InputTransformation{"thinking_dropped", "system.1.content.0", "prefix_binding_mismatch"}, nil},
		{"no path", InputTransformation{"thinking_dropped", "", "prefix_binding_mismatch"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := droppedThinkingIDs(sent, []InputTransformation{tc.entry}); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("recorded %v, want %v", got, tc.want)
			}
		})
	}
}
