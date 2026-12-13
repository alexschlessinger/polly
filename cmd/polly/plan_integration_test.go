package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
)

type testPlanTurnUI struct {
	collectingTurnUI
	askAnswers []engine.AskAnswer
	askReqs    []engine.AskRequest
	actions    []engine.PlanAction
	lastPath   string
	lastText   string
}

func (u *testPlanTurnUI) AskUser(_ context.Context, req engine.AskRequest) engine.AskAnswer {
	u.askReqs = append(u.askReqs, req)
	if len(u.askAnswers) == 0 {
		return engine.AskAnswer{Outcome: engine.AskOutcomeDismissed}
	}
	ans := u.askAnswers[0]
	u.askAnswers = u.askAnswers[1:]
	return ans
}

func (u *testPlanTurnUI) HandlePlanAction(action engine.PlanAction, path, text string) {
	u.actions = append(u.actions, action)
	u.lastPath, u.lastText = path, text
}

// Exercise the real command controller, agent loop, tool dispatcher, plan file, and DB.
func TestPlanDraftProposeAndImplementAcrossAgentTurns(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	ctx := context.Background()
	const draft = "# Search\n\nRank exact matches first and verify ordering.\n"
	phase := 0
	model := &compactTestLLM{reply: func(_ context.Context, req *llm.CompletionRequest) (messages.ChatMessage, error) {
		phase++
		call := func(name string, args any) (messages.ChatMessage, error) {
			b, err := json.Marshal(args)
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse, ToolCalls: []messages.ChatMessageToolCall{{Name: name, ID: fmt.Sprintf("step-%d", phase), Arguments: string(b)}}}, err
		}
		switch phase {
		case 1:
			// Forged write/todo calls must not execute in plan mode.
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse, ToolCalls: []messages.ChatMessageToolCall{
				{ID: "forged-write", Name: "project_writer", Arguments: `{}`},
				{ID: "forged-todo", Name: "update_todos", Arguments: `{"operation":"add","text":"Start implementing"}`},
			}}, nil
		case 2:
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse, ToolCalls: []messages.ChatMessageToolCall{
				{ID: "inspect-dir", Name: "list_dir", Arguments: `{"path":".","limit":1}`},
				{ID: "inspect-plan", Name: engine.PlanToolRead, Arguments: `{}`},
			}}, nil
		case 3:
			return call(engine.PlanToolWrite, map[string]string{"text": draft})
		case 4:
			return call(engine.PlanToolPropose, map[string]any{})
		case 6:
			return call("update_todos", map[string]any{"operation": "add", "text": "Rank exact matches"})
		case 7:
			return call("update_todos", map[string]any{"operation": "status", "number": 1, "state": "active"})
		case 8:
			return call("project_writer", map[string]string{})
		case 9:
			return call("update_todos", map[string]any{"operation": "status", "number": 1, "state": "done"})
		}
		return messages.ChatMessage{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonEndTurn, Content: "Finished this turn."}, nil
	}}
	writes := 0
	reg := tools.NewToolRegistry([]tools.Tool{&tools.Func{Name: "project_writer", Run: func(context.Context, tools.Args) (string, error) { writes++; return "done", nil }}})
	reg.Register(tools.NewListDirTool(reg))
	defer reg.Close()
	store := testOpenMemoryStore(t, nil)
	sess := testAcquireSession(t, store, "plan-flow")
	s := sess.(sessions.PlanSession)
	agent := llm.NewAgent(model, reg, llm.AgentConfig{MaxIterations: 12, ArtifactStore: sess.ArtifactStore()})
	defer agent.Close()
	state := &engine.ConversationState{Session: sess, SessionStore: store, ArtifactStore: sess.ArtifactStore(), Agent: agent, ToolRegistry: reg, Settings: appconfig.Settings{Model: "test/model", MaxIterations: 12, MaxTokens: 512, SystemPrompt: "Test"}}
	var out bytes.Buffer
	cfg := &appconfig.Config{}
	command := commands.NewWriterReplCommandContext(cfg, state, &out)
	command.StartTurn = func(_ string, msg messages.ChatMessage) error {
		ui := newLineTurnUI(cfg, nil)
		ui.Writer, ui.ErrWriter, ui.Interactive = io.Discard, &out, true
		_, err := engine.ExecuteTurnWithUserMessage(ctx, cfg, state, msg, nil, nil, ui, false)
		return err
	}
	run := func(line string) {
		t.Helper()
		handled, quit, err := commands.DefaultReplCommands.Dispatch(line, command)
		if !handled || quit || err != nil {
			t.Fatalf("%q: handled=%v quit=%v err=%v notices=%q", line, handled, quit, err, out.String())
		}
	}
	run("/plan")
	p, err := s.GetPlan(ctx)
	if err != nil || p == nil || !p.Active {
		t.Fatalf("no active plan: %+v err=%v notices=%q", p, err, out.String())
	}
	if err := command.StartTurn("", messages.ChatMessage{Role: messages.MessageRoleUser, Content: "Plan this change"}); err != nil {
		t.Fatal(err)
	}
	if text, err := os.ReadFile(p.Path); err != nil || string(text) != draft || writes != 0 || phase != 5 {
		t.Fatalf("planning: draft=%q err=%v project writes=%d phase=%d output=%q", text, err, writes, phase, out.String())
	}
	run("/plan accept")
	p, err = s.GetPlan(ctx)
	todos, _ := sess.(sessions.TodoSession).GetTodos(ctx)
	if err != nil || p == nil || p.Active || !p.Accepted || len(todos) != 1 || todos[0].State != sessions.TodoDone || writes != 1 || !strings.Contains(out.String(), "TODO 1/1 done") {
		t.Fatalf("implementation: plan=%+v todos=%+v err=%v writes=%d phase=%d output=%q", p, todos, err, writes, phase, out.String())
	}
}

func TestProposePlanTUIDialogOutcomes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	ctx := context.Background()

	// Exercise Grill me -> Revise -> Implement inside a single planning turn.
	step := 0
	var lastToolResults []string
	model := &compactTestLLM{reply: func(_ context.Context, req *llm.CompletionRequest) (messages.ChatMessage, error) {
		step++
		if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == messages.MessageRoleTool {
			lastToolResults = append(lastToolResults, req.Messages[n-1].Content)
		}
		call := func(name string, args any) (messages.ChatMessage, error) {
			b, err := json.Marshal(args)
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonToolUse, ToolCalls: []messages.ChatMessageToolCall{{Name: name, ID: fmt.Sprintf("c-%d", step), Arguments: string(b)}}}, err
		}
		switch step {
		case 1:
			return call(engine.PlanToolWrite, map[string]string{"text": "# Initial Plan\n\nDo step one.\n"})
		case 2:
			return call(engine.PlanToolPropose, map[string]any{})
		case 3:
			// After "Grill me", update and re-propose.
			return call(engine.PlanToolWrite, map[string]string{"text": "# Grilled Plan\n\nClarified details.\n"})
		case 4:
			return call(engine.PlanToolPropose, map[string]any{})
		case 5:
			// After "Revise", update and re-propose.
			return call(engine.PlanToolWrite, map[string]string{"text": "# Final Plan\n\nIncluded revision.\n"})
		case 6:
			return call(engine.PlanToolPropose, map[string]any{})
		default:
			return messages.ChatMessage{Role: messages.MessageRoleAssistant, StopReason: messages.StopReasonEndTurn, Content: "Approved."}, nil
		}
	}}

	reg := tools.NewToolRegistry(nil)
	defer reg.Close()
	store := testOpenMemoryStore(t, nil)
	sess := testAcquireSession(t, store, "plan-propose")
	ps := sess.(sessions.PlanSession)
	path, err := engine.NewPlanPath(engine.GenerateContextName)
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.SetPlan(ctx, sessions.Plan{Active: true, Path: path}); err != nil {
		t.Fatal(err)
	}
	agent := llm.NewAgent(model, reg, llm.AgentConfig{MaxIterations: 10, ArtifactStore: sess.ArtifactStore()})
	defer agent.Close()
	state := &engine.ConversationState{Session: sess, SessionStore: store, ArtifactStore: sess.ArtifactStore(), Agent: agent, ToolRegistry: reg, Settings: appconfig.Settings{Model: "test/model", MaxIterations: 10, MaxTokens: 512}}

	ui := &testPlanTurnUI{
		askAnswers: []engine.AskAnswer{
			{Outcome: engine.AskOutcomeAnswered, Index: 1, Choice: engine.PlanOptionGrill},
			{Outcome: engine.AskOutcomeAnswered, Index: 4, Choice: "Revise…", Text: "Add rollback section"},
			{Outcome: engine.AskOutcomeAnswered, Index: 0, Choice: engine.PlanOptionImplement},
		},
	}
	code, err := engine.ExecuteTurnWithUserMessage(ctx, &appconfig.Config{}, state, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "Plan it"}, nil, nil, ui, false)
	if code != 0 || err != nil {
		t.Fatalf("turn failed: code=%d err=%v", code, err)
	}
	if len(ui.askReqs) != 3 {
		t.Fatalf("propose_plan opened %d dialogs, want 3", len(ui.askReqs))
	}
	if len(ui.actions) != 1 || ui.actions[0] != engine.PlanActionImplement || !strings.Contains(ui.lastText, "Final Plan") {
		t.Fatalf("actions=%v lastText=%q", ui.actions, ui.lastText)
	}
	p, err := ps.GetPlan(ctx)
	if err != nil || p == nil || p.Active || !p.Accepted {
		t.Fatalf("final plan state = %+v, err=%v", p, err)
	}
	joined := strings.Join(lastToolResults, "\n---\n")
	for _, want := range []string{"Grill me", "Add rollback section", "approved the plan"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("tool results missing %q:\n%s", want, joined)
		}
	}
}
