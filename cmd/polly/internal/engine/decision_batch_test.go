package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
)

type decisionUI struct {
	collectingTurnUI
	answer AskAnswer
	asked  int
}

func (u *decisionUI) AskUser(context.Context, AskRequest) AskAnswer {
	u.asked++
	return u.answer
}

func TestDecisionStopsQueuedWrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		plan   bool
		answer AskAnswer
	}{
		{"keep", false, AskAnswer{Outcome: AskOutcomeAnswered, Choice: "Keep"}},
		{"dismiss", false, AskAnswer{Outcome: AskOutcomeDismissed}},
		{"dismiss plan", true, AskAnswer{Outcome: AskOutcomeDismissed}},
		{"edit plan", true, AskAnswer{Outcome: AskOutcomeAnswered, Choice: PlanOptionEdit}},
		{"revise plan", true, AskAnswer{Outcome: AskOutcomeAnswered, Index: 99, Text: "Revise"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			path, err := filepath.Abs("draft.md")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			reg := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithUnsafeNoSandbox())
			defer reg.Close()
			ui := &decisionUI{answer: tc.answer}
			state := &ConversationState{ToolRegistry: reg, OutputCapabilities: turnui.OutputCapabilities{Surface: turnui.OutputSurfaceManagedTUI}}
			question := messages.ChatMessageToolCall{ID: "ask", Name: AskUserToolName, Arguments: `{"question":"Keep this file?","options":[{"label":"Keep","description":"Leave it alone"},{"label":"Change","description":"Replace it"}]}`}
			write := messages.ChatMessageToolCall{ID: "write", Name: "write_file", Arguments: `{"path":"draft.md","content":"replaced"}`}
			if tc.plan {
				state.Session = testAcquireSession(t, testOpenMemoryStore(t, nil), "plan")
				plan := sessions.Plan{Active: true, Path: path}
				if err := state.Session.(sessions.PlanSession).SetPlan(t.Context(), plan); err != nil {
					t.Fatal(err)
				}
				turn := &TurnExecution{State: state, TurnUI: ui, Plan: &plan}
				_, save, propose := turn.planTools()
				reg.Register(save)
				reg.Register(propose)
				question.Name, question.Arguments = PlanToolPropose, `{}`
				write.Name, write.Arguments = PlanToolWrite, `{"text":"replaced"}`
			} else {
				RegisterAskUserTool(state)
				reg.Register(tools.NewWriteFileTool(reg))
			}
			first := true
			model := integrationModel(func(context.Context, *llm.CompletionRequest) messages.ChatMessage {
				if first {
					first = false
					return messages.ChatMessage{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse, ToolCalls: []messages.ChatMessageToolCall{question, write}}
				}
				return messages.ChatMessage{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonEndTurn, Content: "done"}
			})
			agent := llm.NewAgent(model, reg, llm.AgentConfig{MaxIterations: 2})
			defer agent.Close()
			response, err := agent.Run(WithParentTurnUI(t.Context(), ui), &llm.CompletionRequest{}, nil)
			if err != nil || ui.asked != 1 || len(response.AllMessages) != 4 {
				t.Fatalf("response=%+v err=%v asked=%d", response, err, ui.asked)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "original" {
				t.Errorf("draft=%q err=%v", data, err)
			}
			receipt := response.AllMessages[2]
			if success, known := receipt.ToolSucceeded(); !known || success || receipt.ToolCallID != "write" || !strings.Contains(receipt.Content, "skipped") {
				t.Errorf("write receipt=%+v", receipt)
			}
		})
	}
}
