package main

import (
	"bytes"
	"context"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

type contextUsageRecorder struct {
	turnui.TurnUI
	used, limit, peakInput, output int
}

func (u *contextUsageRecorder) RecordContextUsage(used int, _ bool, budget turnfmt.BudgetDetails) {
	u.used, u.limit = used, budget.Input
}

func (u *contextUsageRecorder) RecordTurnTokens(input, output int, _ bool) {
	u.peakInput, u.output = input, output
}

type compactingContextLLM struct {
	inputs         []int
	omitFinalUsage bool
}

func (m *compactingContextLLM) ChatCompletionStream(ctx context.Context, req *llm.CompletionRequest, processor llm.EventStreamProcessor) <-chan *messages.StreamEvent {
	inputTokens := 0
	for _, msg := range req.Messages {
		inputTokens += llm.EstimateMessageTokens(msg)
	}
	response := messages.ChatMessage{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonEndTurn, Content: "done"}
	if len(m.inputs) == 0 {
		response.StopReason = messages.StopReasonToolUse
		response.Content = ""
		response.ToolCalls = []messages.ChatMessageToolCall{{ID: "now", Name: "noop", Arguments: `{}`}}
	}
	if len(m.inputs) == 0 || !m.omitFinalUsage {
		response.SetTokenUsage(inputTokens, 1)
	}
	m.inputs = append(m.inputs, inputTokens)
	input := make(chan messages.ChatMessage, 1)
	input <- response
	close(input)
	return processor.ProcessMessagesToEvents(ctx, input)
}

func TestContextMeterUsesLatestRequestAfterCompaction(t *testing.T) {
	for _, omitFinalUsage := range []bool{false, true} {
		name := "provider usage"
		if omitFinalUsage {
			name = "estimated final usage"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := testOpenMemoryStore(t, nil)
			session := testAcquireSession(t, store, "context-meter")
			if err := session.AddMessages(ctx, []messages.ChatMessage{
				{Role: messages.MessageRoleUser, Content: "old request"},
				{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{{ID: "old", Name: "noop", Arguments: `{}`}}},
				{Role: messages.MessageRoleTool, ToolName: "noop", ToolCallID: "old", Content: strings.Repeat("x", 100_000)},
				{Role: messages.MessageRoleAssistant, Content: "old answer"},
			}); err != nil {
				t.Fatal(err)
			}
			registry := tools.NewToolRegistry([]tools.Tool{&tools.Func{Name: "noop", Run: func(context.Context, tools.Args) (string, error) {
				// Inline: under a tenth of the budget.
				return strings.Repeat("y", 11_600), nil
			}}})
			artifactStore := session.ArtifactStore()
			model := &compactingContextLLM{omitFinalUsage: omitFinalUsage}
			state := &engine.ConversationState{
				Session: session, ArtifactStore: artifactStore, ToolRegistry: registry,
				Agent: llm.NewAgent(model, registry, llm.AgentConfig{ArtifactStore: artifactStore}),
				// A persona keeps the coding defaults and any AGENTS.md out of
				// the request; their size would otherwise decide when this
				// fixture compacts.
				Settings: appconfig.Settings{Model: "test/model", MaxTokens: 128, MaxHistoryTokens: 30_000, SystemPrompt: "context meter"},
			}
			config := &appconfig.Config{}
			var stdout, stderr bytes.Buffer
			baseUI := newLineTurnUI(config, nil)
			baseUI.Writer, baseUI.ErrWriter = &stdout, &stderr
			ui := &contextUsageRecorder{TurnUI: baseUI}
			code, err := engine.ExecuteTurnWithUserMessage(ctx, config, state, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "continue"}, nil, nil, ui, false)
			if code != 0 || err != nil {
				t.Fatalf("turn failed: code=%d err=%v", code, err)
			}
			if len(model.inputs) != 2 || model.inputs[1] >= model.inputs[0] {
				t.Fatalf("fixture did not compact: inputs=%v", model.inputs)
			}
			if !omitFinalUsage && ui.used != model.inputs[1] {
				t.Fatalf("context meter=%d, final input=%d", ui.used, model.inputs[1])
			}
			if omitFinalUsage && (ui.used < model.inputs[1] || ui.used >= model.inputs[0]) {
				t.Fatalf("estimate=%d, want final request with schemas rather than peak input %d", ui.used, model.inputs[0])
			}
			if ui.peakInput != model.inputs[0] {
				t.Fatalf("turn trailer lost peak input: %d, want %d", ui.peakInput, model.inputs[0])
			}
		})
	}
}

// The meter measures a turn's requests against the input budget they are
// sized to: the limit less the room a detected window keeps for the reply,
// the limit itself when no window is known.
func TestContextMeterShowsTheInputBudgetDuringTurn(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		auto                     bool
		configured, window, want int
	}{
		{"automatic", true, 256000, 1000000, 936000},
		{"explicit", false, 500000, 1000000, 500000},
		{"fallback", true, 256000, 0, 256000},
		{"unlimited", false, 0, 1000000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := testOpenMemoryStore(t, nil)
			session := testAcquireSession(t, store, "context-limit")
			registry := tools.NewToolRegistry(nil)
			model := &metadataCompletionLLM{window: tc.window, captureCompletionLLM: captureCompletionLLM{response: messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: "done", StopReason: messages.StopReasonEndTurn}}}
			agent := llm.NewAgent(model, registry, llm.AgentConfig{})
			defer agent.Close()
			state := &engine.ConversationState{Session: session, ToolRegistry: registry, ArtifactStore: session.ArtifactStore(), Agent: agent,
				Settings: appconfig.Settings{Model: "test/model", MaxTokens: 64000, AutoMaxContext: tc.auto, MaxHistoryTokens: tc.configured, SystemPrompt: "test"}}
			var stdout, stderr bytes.Buffer
			base := newLineTurnUI(&appconfig.Config{}, nil)
			base.Writer, base.ErrWriter = &stdout, &stderr
			ui := &contextUsageRecorder{TurnUI: base}
			code, err := engine.ExecuteTurnWithUserMessage(ctx, &appconfig.Config{}, state, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "hello"}, nil, nil, ui, false)
			if code != 0 || err != nil {
				t.Fatalf("turn: %d %v", code, err)
			}
			if ui.limit != tc.want {
				t.Fatalf("display limit = %d, want %d", ui.limit, tc.want)
			}
		})
	}
}
