package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

func TestAgentCallerOwnsPersistenceCallbacks(t *testing.T) {
	for _, rejectJournal := range []bool{false, true} {
		name := "checkpointed tool result"
		if rejectJournal {
			name = "journal veto"
		}
		t.Run(name, func(t *testing.T) {
			journalErr := errors.New("intent not durable")
			var admitted, journaled, executed bool
			registry := tools.NewToolRegistry([]tools.Tool{&tools.Func{Name: "work", Run: func(context.Context, tools.Args) (string, error) {
				if !journaled || rejectJournal {
					t.Error("tool started without durable intent")
				}
				executed = true
				return "result", nil
			}}})
			defer registry.Close()
			model := &sequentialLLM{responses: []messages.ChatMessage{{
				Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse,
				ToolCalls: []messages.ChatMessageToolCall{{ID: "work", Name: "work", Arguments: `{}`}},
			}}}
			agent := NewAgent(model, registry, AgentConfig{MaxIterations: 3})
			defer agent.Close()
			var final AgentCheckpoint
			finals := 0
			response, err := agent.Run(context.Background(), &CompletionRequest{}, &AgentCallbacks{
				AdmitInput: func(context.Context) ([]messages.ChatMessage, error) {
					if admitted {
						return nil, nil
					}
					admitted = true
					return messages.User("caller input"), nil
				},
				Checkpoint: func(_ context.Context, checkpoint AgentCheckpoint) error {
					if checkpoint.Final {
						final = checkpoint
						finals++
					}
					return nil
				},
				JournalToolBatch: func(_ context.Context, checkpoint AgentCheckpoint) error {
					if executed || len(checkpoint.Generated) != 2 || checkpoint.Generated[0].Content != "caller input" || len(checkpoint.Generated[1].ToolCalls) != 1 {
						t.Errorf("journal did not precede tool execution with admitted input: %+v", checkpoint)
					}
					journaled = true
					if rejectJournal {
						return journalErr
					}
					return nil
				},
			})
			var wantErr error
			wantCalls := 2
			if rejectJournal {
				wantErr, wantCalls = journalErr, 1
			}
			if !errors.Is(err, wantErr) || !errors.Is(final.Err, wantErr) || model.callCount != wantCalls || !admitted || !journaled || executed == rejectJournal || finals != 1 {
				t.Fatalf("err=%v final=%v calls=%d admitted=%v journaled=%v executed=%v finals=%d", err, final.Err, model.callCount, admitted, journaled, executed, finals)
			}
			if response == nil || response.PersistedMessages != len(response.AllMessages) || len(final.Generated) != len(response.AllMessages) {
				t.Fatalf("caller checkpoint did not own generated prefix: %+v", response)
			}
		})
	}
}

// A batch is journaled so that recovery can say which of its effects are
// uncertain. A batch whose tools all only read has none, so it runs without
// the journal; one tool that might act, or a call that names no tool, brings
// the journal back.
func TestJournalToolBatchLeavesOutBatchesThatOnlyRead(t *testing.T) {
	for name, tc := range map[string]struct {
		calls     []string
		journaled bool
	}{
		"only reads":   {[]string{"look", "look"}, false},
		"one acts":     {[]string{"look", "work"}, true},
		"unknown tool": {[]string{"look", "missing"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			// A batch's tools run side by side.
			var ran atomic.Int32
			run := func(context.Context, tools.Args) (string, error) { ran.Add(1); return "result", nil }
			registry := tools.NewToolRegistry([]tools.Tool{
				&tools.Func{Name: "look", ReadOnly: true, Run: run},
				&tools.Func{Name: "work", Run: run},
			})
			defer registry.Close()
			reply := messages.ChatMessage{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse}
			for i, tool := range tc.calls {
				reply.ToolCalls = append(reply.ToolCalls, messages.ChatMessageToolCall{ID: fmt.Sprint("call", i), Name: tool, Arguments: `{}`})
			}
			agent := NewAgent(&sequentialLLM{responses: []messages.ChatMessage{reply}}, registry, AgentConfig{MaxIterations: 3})
			defer agent.Close()
			journaled := false
			_, err := agent.Run(context.Background(), &CompletionRequest{}, &AgentCallbacks{
				JournalToolBatch: func(context.Context, AgentCheckpoint) error {
					if ran.Load() != 0 {
						t.Error("a tool ran before the journal")
					}
					journaled = true
					return nil
				},
			})
			if err != nil || journaled != tc.journaled || ran.Load() == 0 {
				t.Fatalf("err=%v journaled=%v, want %v, with %d tools run", err, journaled, tc.journaled, ran.Load())
			}
		})
	}
}

func TestApproveToolCallsErrorSettlesStartedCallsWithOnToolEnd(t *testing.T) {
	approvalErr := errors.New("approval modal closed")
	registry := tools.NewToolRegistry([]tools.Tool{&tools.Func{
		Name: "work",
		Run:  func(context.Context, tools.Args) (string, error) { return "should not run", nil },
	}})
	defer registry.Close()

	calls := []messages.ChatMessageToolCall{
		{ID: "c1", Name: "work", Arguments: `{}`},
		{ID: "c2", Name: "work", Arguments: `{}`},
	}
	model := &sequentialLLM{responses: []messages.ChatMessage{{
		Role:       messages.MessageRoleAssistant,
		StopReason: messages.StopReasonToolUse,
		ToolCalls:  calls,
	}}}
	agent := NewAgent(model, registry, AgentConfig{MaxIterations: 2})
	defer agent.Close()

	var started int
	var mu sync.Mutex
	ended := map[string]error{}
	_, err := agent.Run(context.Background(), &CompletionRequest{Messages: messages.User("go")}, &AgentCallbacks{
		OnToolStart: func(batch []messages.ChatMessageToolCall) {
			started = len(batch)
		},
		ApproveToolCalls: func(context.Context, []messages.ChatMessageToolCall) ([]bool, error) {
			return nil, approvalErr
		},
		OnToolEnd: func(call messages.ChatMessageToolCall, _ string, _ time.Duration, err error) {
			mu.Lock()
			ended[call.ID] = err
			mu.Unlock()
		},
	})
	if !errors.Is(err, approvalErr) {
		t.Fatalf("Run error = %v, want %v", err, approvalErr)
	}
	if started != 2 {
		t.Fatalf("OnToolStart count = %d, want 2", started)
	}
	if len(ended) != 2 {
		t.Fatalf("OnToolEnd settled %d calls, want 2: %+v", len(ended), ended)
	}
	for _, call := range calls {
		if !errors.Is(ended[call.ID], approvalErr) {
			t.Fatalf("OnToolEnd[%s] err = %v, want %v", call.ID, ended[call.ID], approvalErr)
		}
	}
}

func TestLateCancellationPreservesCompletedToolArtifactOutput(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	largeText := strings.Repeat("completed output line\n", 4_000)
	registry := tools.NewToolRegistry([]tools.Tool{&tools.Func{
		Name: "emit_large",
		Run: func(context.Context, tools.Args) (string, error) {
			// Cancel context right as the tool finishes returning real output.
			cancel()
			return largeText, nil
		},
	}})
	defer registry.Close()

	store := newTestArtifactStore()
	model := &sequentialLLM{responses: []messages.ChatMessage{{
		Role:       messages.MessageRoleAssistant,
		StopReason: messages.StopReasonToolUse,
		ToolCalls:  []messages.ChatMessageToolCall{{ID: "big-1", Name: "emit_large", Arguments: `{}`}},
	}}}
	agent := NewAgent(model, registry, AgentConfig{
		MaxIterations:          3,
		ArtifactStore:          store,
		InlineToolResultTokens: 200,
	})
	defer agent.Close()

	resp, err := agent.Run(ctx, &CompletionRequest{Messages: messages.User("run")}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run error = %v, want context.Canceled", err)
	}
	toolMsgs := messagesWithRole(resp.AllMessages, messages.MessageRoleTool)
	if len(toolMsgs) != 1 {
		t.Fatalf("tool messages = %d, want 1", len(toolMsgs))
	}
	if toolMsgs[0].Content == ToolInterruptedContent {
		t.Fatalf("completed tool output was discarded as ToolInterruptedContent")
	}
	if len(toolMsgs[0].Parts) == 0 || toolMsgs[0].Parts[0].Artifact == nil || toolMsgs[0].Parts[0].Artifact.Kind != artifacts.KindText {
		t.Fatalf("expected stored text artifact part, got %+v", toolMsgs[0].Parts)
	}
}

type countingNoToolsMetadataLLM struct {
	sequentialLLM
	lookups atomic.Int32
}

func (m *countingNoToolsMetadataLLM) GetModelInfo(_ context.Context, _ ModelTarget) (*ModelInfo, error) {
	m.lookups.Add(1)
	no := false
	return &ModelInfo{ID: "no-tools", ModelCapabilities: ModelCapabilities{Tools: &no}}, nil
}

func TestBuildDoesNotDoublePrepareForToolIncapableModel(t *testing.T) {
	model := &countingNoToolsMetadataLLM{
		sequentialLLM: sequentialLLM{
			responses: []messages.ChatMessage{{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonEndTurn, Content: "done"}},
		},
	}
	registry := tools.NewToolRegistry([]tools.Tool{&tools.Func{
		Name: "work",
		Run:  func(context.Context, tools.Args) (string, error) { return "ok", nil },
	}})
	defer registry.Close()

	agent := NewAgent(model, registry, AgentConfig{MaxIterations: 2})
	defer agent.Close()

	_, err := agent.Run(context.Background(), &CompletionRequest{Model: "custom/no-tools", Messages: messages.User("hi")}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := model.lookups.Load(); got != 1 {
		t.Fatalf("GetModelInfo called %d times, want 1", got)
	}
}
