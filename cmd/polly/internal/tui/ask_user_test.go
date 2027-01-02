package tui

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/swarm"
	"github.com/alexschlessinger/pollytool/tools"
)

// testAskTurnUI is a TurnUI that answers ask_user without a screen, recording
// the request it was handed.
type testAskTurnUI struct {
	turnui.Base
	req    engine.AskRequest
	answer engine.AskAnswer
	calls  int
}

func (u *testAskTurnUI) AskUser(_ context.Context, req engine.AskRequest) engine.AskAnswer {
	u.req, u.calls = req, u.calls+1
	return u.answer
}

func (u *testAskTurnUI) ShowThinking(string)                                         {}
func (u *testAskTurnUI) AppendAssistantText(string)                                  {}
func (u *testAskTurnUI) AppendToolStart([]messages.ChatMessageToolCall)              {}
func (u *testAskTurnUI) AppendWarning(string)                                        {}
func (u *testAskTurnUI) RecordTurnTokens(int, int, bool)                             {}
func (u *testAskTurnUI) CompleteTurn(turnfmt.Completion)                             {}
func (u *testAskTurnUI) AppendToolMedia(messages.ChatMessageToolCall, []style.Image) {}

func (u *testAskTurnUI) ApproveToolCalls(context.Context, string, []messages.ChatMessageToolCall) []bool {
	return nil
}

func (u *testAskTurnUI) AppendToolEnd(messages.ChatMessageToolCall, string, time.Duration, error) {}

func validAskArgs() tools.Args {
	return tools.Args{
		"question": "Which database should the migration target?",
		"header":   "Database migration",
		"options": []any{
			map[string]any{"label": "PostgreSQL", "description": "the existing prod instance"},
			map[string]any{"label": "SQLite", "description": "keep local development only"},
		},
	}
}

func TestAskUserValidatesItsArguments(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(tools.Args)
		want   string
	}{
		{name: "valid"},
		{name: "empty question", mutate: func(args tools.Args) { args["question"] = "  \n " }, want: "question is required"},
		{name: "long question", mutate: func(args tools.Args) { args["question"] = strings.Repeat("x", engine.AskQuestionBytes+1) }, want: "question is at most 8192 bytes"},
		{name: "long header", mutate: func(args tools.Args) { args["header"] = strings.Repeat("x", engine.AskHeaderRunes+1) }, want: "header is at most 48 characters"},
		{name: "one option", mutate: func(args tools.Args) { args["options"] = []any{map[string]any{"label": "Only"}} }, want: "2 to 6 choices"},
		{name: "seven options", mutate: func(args tools.Args) {
			var options []any
			for i := range 7 {
				options = append(options, map[string]any{"label": string(rune('A' + i))})
			}
			args["options"] = options
		}, want: "2 to 6 choices"},
		{name: "options not a list", mutate: func(args tools.Args) { args["options"] = "PostgreSQL" }, want: "2 to 6 choices"},
		{name: "empty label", mutate: func(args tools.Args) {
			args["options"] = []any{map[string]any{"label": " "}, map[string]any{"label": "B"}}
		}, want: "option 1 needs a label"},
		{name: "long label", mutate: func(args tools.Args) {
			args["options"] = []any{map[string]any{"label": strings.Repeat("x", engine.AskLabelRunes+1)}, map[string]any{"label": "B"}}
		}, want: "label is at most 60 characters"},
		{name: "long description", mutate: func(args tools.Args) {
			args["options"] = []any{map[string]any{"label": "A", "description": strings.Repeat("x", engine.AskDescriptionBytes+1)}, map[string]any{"label": "B"}}
		}, want: "description is at most 240 bytes"},
		{name: "duplicate labels", mutate: func(args tools.Args) {
			args["options"] = []any{map[string]any{"label": "A"}, map[string]any{"label": " A "}}
		}, want: "repeats the label"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			args := validAskArgs()
			if test.mutate != nil {
				test.mutate(args)
			}
			req, err := engine.ParseAskRequest(args)
			if test.want == "" {
				if err != nil {
					t.Fatalf("parseAskRequest = %v", err)
				}
				if !req.Other {
					t.Fatal("the free-text row is not offered by default")
				}
				if len(req.Options) != 2 || req.Options[0].Label != "PostgreSQL" {
					t.Fatalf("options = %+v", req.Options)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestAskUserHonoursOtherFalse(t *testing.T) {
	args := validAskArgs()
	args["other"] = false
	req, err := engine.ParseAskRequest(args)
	if err != nil {
		t.Fatal(err)
	}
	if req.Other {
		t.Fatal("other: false still offers the free-text row")
	}
}

func TestAskUserReturnsTheChoice(t *testing.T) {
	ui := &testAskTurnUI{answer: engine.AskAnswer{Outcome: engine.AskOutcomeAnswered, Index: 1, Choice: "SQLite"}}
	ctx := engine.WithParentTurnUI(context.Background(), ui)
	out, err := engine.RunAskUser(ctx, validAskArgs())
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Outcome string `json:"outcome"`
		Choice  string `json:"choice"`
		Index   int    `json:"index"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("result %q: %v", out, err)
	}
	if result.Outcome != engine.AskOutcomeAnswered || result.Choice != "SQLite" || result.Index != 1 {
		t.Fatalf("result = %+v", result)
	}
	if ui.req.Header != "Database migration" || len(ui.req.Options) != 2 {
		t.Fatalf("request = %+v", ui.req)
	}
}

func TestAskUserReturnsFreeText(t *testing.T) {
	ui := &testAskTurnUI{answer: engine.AskAnswer{Outcome: engine.AskOutcomeAnswered, Index: 2, Choice: engine.AskOtherLabel, Text: "use the prod DSN"}}
	ctx := engine.WithParentTurnUI(context.Background(), ui)
	out, err := engine.RunAskUser(ctx, validAskArgs())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"text":"use the prod DSN"`) || !strings.Contains(out, `"choice":"Other…"`) {
		t.Fatalf("result = %q", out)
	}
}

func TestAskUserReturnsDismissalAsAResult(t *testing.T) {
	ui := &testAskTurnUI{answer: engine.AskAnswer{Outcome: engine.AskOutcomeDismissed, Why: "the user closed the question"}}
	ctx := engine.WithParentTurnUI(context.Background(), ui)
	out, err := engine.RunAskUser(ctx, validAskArgs())
	if err != nil {
		t.Fatalf("a dismissal is not an error: %v", err)
	}
	if !strings.Contains(out, `"outcome":"dismissed"`) || !strings.Contains(out, "the user closed the question") {
		t.Fatalf("result = %q", out)
	}
}

func TestAskUserLabelsTheAskingMember(t *testing.T) {
	ui := &testAskTurnUI{answer: engine.AskAnswer{Outcome: engine.AskOutcomeDismissed}}
	ctx := engine.WithAskingMember(engine.WithParentTurnUI(context.Background(), ui), "scout")
	if _, err := engine.RunAskUser(ctx, validAskArgs()); err != nil {
		t.Fatal(err)
	}
	if ui.req.Requester != "scout" {
		t.Fatalf("requester = %q", ui.req.Requester)
	}
}

func TestAskUserFailsWithoutADialog(t *testing.T) {
	_, err := engine.RunAskUser(context.Background(), validAskArgs())
	var toolErr *tools.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != engine.AskCodeUnreachable {
		t.Fatalf("error = %v, want %s", err, engine.AskCodeUnreachable)
	}
}

func TestAskUserReportsABusyTab(t *testing.T) {
	ui := &testAskTurnUI{answer: engine.AskAnswer{Outcome: engine.AskOutcomeBusy}}
	ctx := engine.WithParentTurnUI(context.Background(), ui)
	_, err := engine.RunAskUser(ctx, validAskArgs())
	var toolErr *tools.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != engine.AskCodeBusy {
		t.Fatalf("error = %v, want %s", err, engine.AskCodeBusy)
	}
}

func TestAskUserIsRegisteredOnlyInTheTUI(t *testing.T) {
	line := tools.NewToolRegistry(nil)
	engine.RegisterAskUserTool(&engine.ConversationState{ToolRegistry: line, OutputCapabilities: turnui.OutputCapabilities{Surface: turnui.OutputSurfaceLineANSI}})
	if _, ok := line.Get(engine.AskUserToolName); ok {
		t.Fatal("a line surface registered ask_user")
	}
	if _, ok := line.Get(engine.AskUserToolName); ok {
		t.Fatal("an unregistered registry serves ask_user")
	}

	registry := tools.NewToolRegistry(nil)
	engine.RegisterAskUserTool(&engine.ConversationState{ToolRegistry: registry, OutputCapabilities: turnui.OutputCapabilities{Surface: turnui.OutputSurfaceManagedTUI}})
	tool, ok := registry.Get(engine.AskUserToolName)
	if !ok {
		t.Fatal("the managed TUI did not register ask_user")
	}
	if !tools.Untimed(tool) {
		t.Fatal("ask_user is timed, so a slow answer would be cut off")
	}
	if !tools.ExclusiveBatch(tool) {
		t.Fatal("ask_user is not exclusive, so it could run beside a mutating call")
	}
	if !tools.EndsBatch(tool) {
		t.Fatal("ask_user must return the answer to the model before later calls")
	}
	if _, recall := tools.RecallStub(tool); recall {
		t.Fatal("ask_user claims a recall stub; its answer is not reproducible")
	}
	if tools.ReadsOnly(tool) {
		t.Fatal("ask_user claims ReadsOnly; asking again is not free")
	}
	// A skill's allow-list must not hide the tool it asks with.
	if _, ok := registry.Derive(tools.AllowTools("nothing-matches")).Get(engine.AskUserToolName); !ok {
		t.Fatal("a tool allow-list hides ask_user")
	}
}

func TestAskUserRowSummaryAndMeta(t *testing.T) {
	if got := turnui.SummarizeAskUserArgs(validAskArgs()); got != "Which database should the migration target?" {
		t.Fatalf("summary = %q", got)
	}
	if got := turnui.SummarizeAskUserArgs(tools.Args{"question": "## **Pick one**\n\nDetails."}); got != "Pick one" {
		t.Fatalf("markdown summary = %q", got)
	}
	if got := turnui.ToolResultMeta(engine.AskUserToolName, `{"outcome":"answered","choice":"PostgreSQL","index":0}`); got != "PostgreSQL" {
		t.Fatalf("answered meta = %q", got)
	}
	if got := turnui.ToolResultMeta(engine.AskUserToolName, `{"outcome":"answered","choice":"Other…","index":2,"text":"prod"}`); got != "Other…: prod" {
		t.Fatalf("free-text meta = %q", got)
	}
	if got := turnui.ToolResultMeta(engine.AskUserToolName, `{"outcome":"dismissed"}`); got != "dismissed" {
		t.Fatalf("dismissed meta = %q", got)
	}
	if got := turnui.ToolResultMeta("bash", "one\ntwo"); got != "2 lines" {
		t.Fatalf("bash meta = %q", got)
	}
}

func TestAskUserRowShowsTheQuestionAsMarkdown(t *testing.T) {
	call := messages.ChatMessageToolCall{
		Name:      engine.AskUserToolName,
		Arguments: `{"question":"Target **PostgreSQL 16**, which prod runs.\n\n- no schema port\n- one week","options":[{"label":"PostgreSQL","description":"prod"}]}`,
	}
	result := messages.ChatMessage{Role: messages.MessageRoleTool, ToolName: engine.AskUserToolName, Content: `{"outcome":"answered","choice":"PostgreSQL","index":0}`}
	row := toolDisclosureRow{toolName: engine.AskUserToolName, output: newInlineToolOutput(call, result), settled: true}
	label, body, _, _ := row.inlineOutputSection(80)
	plain := plainStyledText(label)
	if plain != "question" {
		t.Fatalf("label = %q", plain)
	}
	text := plainStyledText(body)
	for _, want := range []string{"Target PostgreSQL 16, which prod runs.", "no schema port", "→ PostgreSQL"} {
		if !strings.Contains(text, want) {
			t.Fatalf("body = %q, missing %q", text, want)
		}
	}
	if strings.Contains(text, `"outcome"`) {
		t.Fatalf("body repeats the JSON result: %q", text)
	}
	// The width is part of the cache key: a narrower row reflows.
	if narrow := plainStyledText(row.output.questionBody(30)); !strings.Contains(narrow, "Target") {
		t.Fatalf("narrow body = %q", narrow)
	}
	if got := row.output.rendered.width; got != 30 {
		t.Fatalf("rendered width = %d", got)
	}
}

// TestAskUserSurvivesAMemberBinding pins the declaration a member's tool list
// depends on: a bound registry keeps only tools that can rebind themselves or
// say they do not need to, and ask_user's dialog belongs to the parent tab.
func TestAskUserSurvivesAMemberBinding(t *testing.T) {
	parent := tools.NewToolRegistry(nil, tools.WithNativeTools(), tools.WithUnsafeNoSandbox())
	defer parent.Close()
	engine.RegisterAskUserTool(&engine.ConversationState{ToolRegistry: parent, OutputCapabilities: turnui.OutputCapabilities{Surface: turnui.OutputSurfaceManagedTUI}})
	root := t.TempDir()
	ec, err := parent.ExecutionPolicy(root, tools.ExecutionGrant{SourceRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	bound, omitted, err := parent.BindExecutionContext(ec, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer bound.Close()
	if _, ok := bound.Get(engine.AskUserToolName); !ok {
		t.Fatalf("a member's bound registry omitted ask_user (omitted: %v)", omitted)
	}
	// The member's own agent derives from the bound registry, so the tool must
	// survive that too.
	derived := bound.Derive()
	defer derived.Close()
	if _, ok := derived.Get(engine.AskUserToolName); !ok {
		t.Fatal("the member's derived registry lost ask_user")
	}
}

// TestMemberCallbacksLabelTheAskingMember pins the plumbing between a member's
// tool run and the dialog: the member's name rides the call's context, and the
// parent tab's UI is the one that answers.
func TestMemberCallbacksLabelTheAskingMember(t *testing.T) {
	state := &engine.ConversationState{}
	state.SetMemberUI(&gotuiTurnUI{})
	cb := engine.MemberUICallbacks(context.Background(), &appconfig.Config{}, state, swarm.Member{ID: "scout"})
	if cb.BeforeToolExecute == nil {
		t.Fatal("a member's callbacks carry no BeforeToolExecute")
	}
	ctx := cb.BeforeToolExecute(context.Background(), messages.ChatMessageToolCall{Name: engine.AskUserToolName}, nil)
	if got := engine.AskingMemberFrom(ctx); got != "scout" {
		t.Fatalf("asking member = %q", got)
	}
	if engine.ParentTurnUIFrom(ctx) == nil {
		t.Fatal("the call carries no parent UI")
	}
}
