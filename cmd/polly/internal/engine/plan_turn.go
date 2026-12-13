package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/tools"
)

const (
	PlanToolRead    = turnui.PlanToolRead
	PlanToolWrite   = turnui.PlanToolWrite
	PlanToolPropose = turnui.PlanToolPropose
)

const (
	PlanOptionImplement = "Implement"
	PlanOptionSubagent  = "Implement (subagent)"
	PlanOptionGrill     = "Grill me"
	PlanOptionEdit      = "Edit in editor"
	PlanOptionExit      = "Exit plan mode"
)

type PlanAction string

const (
	PlanActionImplement PlanAction = "implement"
	PlanActionSubagent  PlanAction = "subagent"
	PlanActionEdit      PlanAction = "edit"
)

type PlanActionUI interface {
	HandlePlanAction(action PlanAction, path, text string)
}

func CurrentPlan(ctx context.Context, state *ConversationState) (*sessions.Plan, error) {
	if state == nil {
		return nil, nil
	}
	session, ok := state.Session.(sessions.PlanSession)
	if !ok {
		return nil, nil
	}
	p, err := session.GetPlan(ctx)
	if err != nil {
		return nil, fmt.Errorf("read session plan: %w", err)
	}
	return p, nil
}

func PlanHeading(text, path string) string {
	return turnui.PlanHeading(text, path)
}

func PlanReviewRequest(path, text string, allowSubagent bool) AskRequest {
	options := []AskOption{
		{Label: PlanOptionImplement, Description: "Exit plan mode and start implementing in this session."},
	}
	if allowSubagent {
		options = append(options, AskOption{
			Label:       PlanOptionSubagent,
			Description: "Exit plan mode and spawn a background worker to implement this plan.",
		})
	}
	options = append(options,
		AskOption{Label: PlanOptionGrill, Description: "Stay in plan mode; interview me one question at a time via ask_user to stress-test the plan."},
		AskOption{Label: PlanOptionEdit, Description: "Open the plan file in your editor and return to plan mode."},
		AskOption{Label: PlanOptionExit, Description: "Leave plan mode without starting implementation."},
	)
	return AskRequest{
		Title:            "Plan review",
		Header:           filepath.Base(path),
		Question:         text,
		Options:          options,
		Other:            true,
		OtherLabel:       "Revise…",
		OtherPlaceholder: "describe changes to make",
		MaxBodyRows:      -1,
	}
}

func PlanViewRequest(path, text string) AskRequest {
	return AskRequest{
		Title:       "Plan",
		Header:      filepath.Base(path),
		Question:    text,
		MaxBodyRows: -1,
		ReadOnly:    true,
	}
}

func ImplementPlanBrief(text, path string) string {
	return fmt.Sprintf("Implement the following approved plan (saved at %s):\n\n%s", path, text)
}

// readOnlySpawnTool wraps the parent's spawn_agent tool during sandboxed plan
// mode so the planning model can fan out read-only research workers without
// ever launching an editing worker.
type readOnlySpawnTool struct {
	tools.Tool
}

func (w *readOnlySpawnTool) Unwrap() tools.Tool { return w.Tool }
func (w *readOnlySpawnTool) Execute(ctx context.Context, args map[string]any) (string, error) {
	readOnly, ok := args["read_only"].(bool)
	if !ok || !readOnly {
		return "", tools.NewToolError("only read_only: true subagents are allowed in plan mode", "PLAN_READ_ONLY")
	}
	return w.Tool.Execute(ctx, args)
}

// BindPlan binds the turn's restricted planning registry (when plan mode is
// active) or the standalone session todo tool (when executing normally).
func (t *TurnExecution) BindPlan() (func(), error) {
	p, err := CurrentPlan(t.Ctx, t.State)
	if err != nil {
		return nil, err
	}
	t.Plan = p
	t.RunAgent = t.State.Agent
	if t.planning() {
		private, useSwarm, err := t.buildPlanRegistry()
		if err != nil {
			return nil, err
		}
		t.usePlanSwarm = useSwarm
		t.RunAgent = t.State.Agent.WithToolRegistry(private, []string{llm.BuiltinReadTranscript, llm.BuiltinReadArtifact, llm.BuiltinListArtifacts})
		return func() { _ = t.RunAgent.Close(); _ = private.Close() }, nil
	}
	if t.RunAgent == nil || t.RunAgent.ToolRegistry() == nil {
		return func() {}, nil
	}
	registry := t.RunAgent.ToolRegistry()
	if s, ok := t.State.Session.(sessions.TodoSession); ok {
		t.Todos, err = s.GetTodos(t.Ctx)
		if err != nil {
			return nil, fmt.Errorf("read session todos: %w", err)
		}
		t.todoSession = s
		registry.Register(todoTool(t.RunAgent))
		registry.MarkAlwaysAllowed(todoToolName)
	}
	if t.todoSession == nil {
		return func() {}, nil
	}
	var cancel context.CancelFunc
	t.Ctx, cancel = context.WithCancel(t.Ctx)
	return cancel, nil
}

func (t *TurnExecution) buildPlanRegistry() (*tools.ToolRegistry, bool, error) {
	parent := t.State.ToolRegistry
	var private *tools.ToolRegistry
	useSwarm := false

	if parent != nil && parent.HasSandbox() {
		wd, err := os.Getwd()
		if err != nil {
			return nil, false, err
		}
		ec, err := parent.ExecutionPolicy(wd, tools.ExecutionGrant{ReadOnly: true})
		if err != nil {
			return nil, false, err
		}
		allow := []string{"read_file", "list_dir", "view_image", AskUserToolName, "bash"}
		bound, _, err := parent.BindExecutionContextWithContext(t.Ctx, ec, allow)
		if err == nil {
			private = bound
			if t.State.Swarm != nil {
				if spawn, ok := parent.Get("spawn_agent"); ok {
					private.Register(&readOnlySpawnTool{Tool: spawn})
					private.MarkAlwaysAllowed("spawn_agent")
					for _, name := range []string{"wait_agent", "list_agents", "swarm_read", "interrupt_agent"} {
						if tool, ok := parent.Get(name); ok {
							private.Register(tool)
							private.MarkAlwaysAllowed(name)
						}
					}
					useSwarm = true
				}
			}
		} else if !errors.Is(err, tools.ErrNativeToolsRequired) {
			return nil, false, err
		}
	}

	if private == nil {
		private = tools.NewToolRegistry(nil)
		if parent != nil {
			for _, name := range []string{"read_file", "list_dir", "view_image", AskUserToolName} {
				if tool, ok := parent.Get(name); ok {
					private.Register(tool)
				}
			}
		}
	}

	read, write, propose := t.planTools()
	for _, tool := range []tools.Tool{read, write, propose} {
		private.Register(tool)
		private.MarkAlwaysAllowed(tool.GetName())
	}
	return private, useSwarm, nil
}

func (t *TurnExecution) planning() bool { return t.Plan != nil && t.Plan.Active }

func (t *TurnExecution) PlanContract() string {
	if t.planning() {
		var b strings.Builder
		b.WriteString("PLAN MODE (read-only). Investigate the codebase with the available read-only tools and write a clear, actionable Markdown plan using write_plan. Never edit project files or attempt mutating commands. Use read_plan when you need to inspect existing plan content or user edits.")
		if t.RunAgent != nil && t.RunAgent.ToolRegistry() != nil {
			if _, ok := t.RunAgent.ToolRegistry().Get(AskUserToolName); ok {
				b.WriteString(" When key design decisions or requirements are genuinely ambiguous, ask clarifying questions with ask_user.")
			}
		}
		b.WriteString(" When the plan is ready for the user to review, call propose_plan. A chat follow-up revises the draft; only approving the plan starts implementation.")
		return b.String()
	}
	if t.todoSession == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(`Use update_todos when the user asks for a checklist, requests several distinct outcomes, or the work has phases worth tracking separately. Keep each todo title quite terse — a short imperative phrase of 2-6 words (e.g. "Update parser", "Run integration tests"), never a full sentence or paragraph. Track verifiable outcomes, not individual tool calls. Skip the checklist for simple answers or a small fix, unless asked.

Record items before starting substantive work. Mark each item active before working on it, done only after verification succeeds, or blocked with a brief concrete reason. Update as work progresses without waiting to be asked. Reuse relevant open items when continuing work. Don't repeat the full checklist in chat.`)
	b.WriteString("\n\nCurrent session checklist (data):\n")
	b.WriteString(todoChecklist(t.Todos))
	return b.String()
}

func (t *TurnExecution) allowPlanMutation(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.TurnUI == nil || !t.TurnUI.TurnPersistenceAllowed() {
		return errors.New("turn detached; plan was not updated")
	}
	return nil
}

func (t *TurnExecution) checkPlanActive(ctx context.Context) (*sessions.Plan, sessions.PlanSession, error) {
	ps, ok := t.State.Session.(sessions.PlanSession)
	if !ok {
		return nil, nil, errors.New("session has no plan storage")
	}
	p, err := ps.GetPlan(ctx)
	if err != nil {
		return nil, nil, err
	}
	if p == nil || !p.Active || p.Path != t.Plan.Path {
		return nil, nil, errors.New("plan mode is no longer active")
	}
	return p, ps, nil
}

func (t *TurnExecution) refreshPlanUI(ctx context.Context) {
	p, todos, err := ReadChecklist(ctx, t.State)
	if err == nil {
		t.showTodoProgress(p, todos)
	}
}

func (t *TurnExecution) triggerPlanAction(action PlanAction, path, text string) {
	if ui, ok := t.TurnUI.(PlanActionUI); ok {
		ui.HandlePlanAction(action, path, text)
	}
}

func (t *TurnExecution) planTools() (*tools.Func, *tools.Func, *tools.Func) {
	read := &tools.Func{
		Name:     PlanToolRead,
		Desc:     "Read the current Markdown plan file for this session, including any edits the user made in their editor.",
		ReadOnly: true,
		Run: func(ctx context.Context, a tools.Args) (string, error) {
			if len(a) != 0 {
				return "", fmt.Errorf("%s takes no arguments", PlanToolRead)
			}
			p, _, err := t.checkPlanActive(ctx)
			if err != nil {
				return "", err
			}
			text, err := ReadPlanFile(p.Path)
			if err != nil {
				return "", err
			}
			if strings.TrimSpace(text) == "" {
				return "(empty plan draft)", nil
			}
			return text, nil
		},
	}

	write := &tools.Func{
		Name:      PlanToolWrite,
		Desc:      "Write or replace the complete Markdown content of this session's plan file.",
		Params:    schema.Params{"text": schema.S("Complete Markdown content for the plan")},
		Required:  []string{"text"},
		Strict:    true,
		Exclusive: true,
		Run: func(ctx context.Context, a tools.Args) (string, error) {
			if err := t.allowPlanMutation(ctx); err != nil {
				return "", err
			}
			p, _, err := t.checkPlanActive(ctx)
			if err != nil {
				return "", err
			}
			text, ok := a["text"].(string)
			if !ok || len(a) != 1 {
				return "", fmt.Errorf("%s requires only text", PlanToolWrite)
			}
			if err := WritePlanFile(p.Path, text); err != nil {
				return "", err
			}
			return fmt.Sprintf("Saved plan (%d bytes) to %s", len(text), p.Path), nil
		},
	}

	propose := &tools.Func{
		Name:        PlanToolPropose,
		Desc:        "Present the current plan file to the user for review and approval. Call this once the plan is written with write_plan and ready for review.",
		LongRunning: true,
		Exclusive:   true,
		Run: func(ctx context.Context, a tools.Args) (string, error) {
			if len(a) != 0 {
				return "", fmt.Errorf("%s takes no arguments", PlanToolPropose)
			}
			if err := t.allowPlanMutation(ctx); err != nil {
				return "", err
			}
			p, ps, err := t.checkPlanActive(ctx)
			if err != nil {
				return "", err
			}
			text, err := ReadPlanFile(p.Path)
			if err != nil {
				return "", err
			}
			if strings.TrimSpace(text) == "" {
				return "", tools.NewToolError("Plan file is empty; write the plan with write_plan before proposing it", "PLAN_EMPTY")
			}

			asker, ok := ParentTurnUIFrom(ctx).(askUI)
			if !ok {
				if t.TurnUI != nil {
					t.TurnUI.AppendNotice("Plan ready for review (" + p.Path + ") · /plan review · /plan accept · /plan grill · /plan edit · /plan exit")
				}
				return fmt.Sprintf("Plan presented for review at %s. End your turn and wait for the user to review, accept (/plan accept), grill (/plan grill), edit (/plan edit), exit (/plan exit), or reply with revisions.", p.Path), nil
			}

			req := PlanReviewRequest(p.Path, text, t.State.Swarm != nil)
			answer := asker.AskUser(ctx, req)
			switch answer.Outcome {
			case AskOutcomeBusy:
				return "", tools.NewToolError("a dialog is already open on this tab; try again once it closes", AskCodeBusy)
			case AskOutcomeUnreachable:
				return fmt.Sprintf("Plan ready for review at %s. End your turn and wait for the user to run /plan review or /plan accept.", p.Path), nil
			case AskOutcomeDismissed:
				return "The user dismissed the plan review dialog and stayed in plan mode. End your turn and wait for their next message.", nil
			case AskOutcomeAnswered:
				if answer.Index >= len(req.Options) {
					return "The user requested revisions to the plan:\n\n" + answer.Text + "\n\nUpdate the plan with write_plan and call propose_plan again when ready.", nil
				}
				switch answer.Choice {
				case PlanOptionGrill:
					return "The user chose Grill me. Interview them one question at a time using ask_user to resolve open design decisions, assumptions, and edge cases in the plan. Put your recommended option first in each question. Once all open questions are resolved, update the plan with write_plan and call propose_plan again.", nil
				case PlanOptionEdit:
					t.triggerPlanAction(PlanActionEdit, p.Path, text)
					return fmt.Sprintf("Opened %s in the user's editor. Stay in plan mode, end your turn, and wait for the user to finish editing.", p.Path), nil
				case PlanOptionExit:
					if err := ps.SetPlan(ctx, sessions.Plan{Active: false, Path: p.Path, Accepted: false}); err != nil {
						return "", err
					}
					t.refreshPlanUI(ctx)
					return "The user exited plan mode without starting implementation. End your turn now without making changes.", nil
				case PlanOptionImplement:
					if err := ps.SetPlan(ctx, sessions.Plan{Active: false, Path: p.Path, Accepted: true}); err != nil {
						return "", err
					}
					t.refreshPlanUI(ctx)
					t.triggerPlanAction(PlanActionImplement, p.Path, text)
					return "The user approved the plan for implementation. Briefly acknowledge and end your turn now so implementation starts immediately.", nil
				case PlanOptionSubagent:
					if err := ps.SetPlan(ctx, sessions.Plan{Active: false, Path: p.Path, Accepted: true}); err != nil {
						return "", err
					}
					t.refreshPlanUI(ctx)
					t.triggerPlanAction(PlanActionSubagent, p.Path, text)
					return "The user approved the plan and launched a background subagent to implement it. Briefly acknowledge and end your turn now.", nil
				}
			}
			return "The user dismissed the plan review dialog. End your turn and wait for their next message.", nil
		},
	}

	return read, write, propose
}

func (t *TurnExecution) showTodoProgress(p *sessions.Plan, todos []sessions.PlanTodo) {
	if ui, ok := t.TurnUI.(interface {
		TodoProgress(*sessions.Plan, []sessions.PlanTodo)
	}); ok {
		ui.TodoProgress(p, todos)
	}
}

const todoPageSize = 24

func writeTodo(b *strings.Builder, item sessions.PlanTodo) {
	preview := func(s string) string {
		for i := range s {
			if i >= 160 {
				return s[:i] + "…"
			}
		}
		return s
	}
	fmt.Fprintf(b, "#%d [%s] %q", item.Number, item.State, preview(item.Text))
	if item.Reason != "" {
		fmt.Fprintf(b, " — %q", preview(item.Reason))
	}
	b.WriteByte('\n')
}

// Prefer open outcomes over terminal history in the turn-start projection.
func todoChecklist(todos []sessions.PlanTodo) string {
	if len(todos) == 0 {
		return "(empty)"
	}
	var b strings.Builder
	shown := 0
	for _, done := range []bool{false, true} {
		for _, item := range todos {
			if shown == todoPageSize {
				break
			}
			if (item.State == sessions.TodoDone) != done {
				continue
			}
			writeTodo(&b, item)
			shown++
		}
	}
	if shown < len(todos) {
		fmt.Fprintf(&b, "(%d more items not shown; use update_todos operation list to page all items by number)", len(todos)-shown)
	}
	return b.String()
}

// GetTodos returns items in stable session-number order.
func todoPage(todos []sessions.PlanTodo, after int) string {
	var b strings.Builder
	var shown, last int
	for _, item := range todos {
		if item.Number <= after {
			continue
		}
		if shown == todoPageSize {
			fmt.Fprintf(&b, "More items: use list with after=%d", last)
			break
		}
		writeTodo(&b, item)
		last = item.Number
		shown++
	}
	if shown == 0 {
		return "(no more items)"
	}
	return b.String()
}

func todoNumber(a tools.Args, field string, min int) (int, error) {
	n := a.Int(field, -1)
	f, floating := a[field].(float64)
	if n < min || floating && float64(n) != f {
		return 0, fmt.Errorf("%s must be a whole number >= %d", field, min)
	}
	return n, nil
}

const todoToolName = "update_todos"

type todoTurnKey struct{}

func todoTool(owner *llm.Agent) *tools.Func {
	var mu sync.Mutex
	return &tools.Func{Name: todoToolName, Desc: "Show or update the user-visible session checklist. Submit one operation per call. Keep todo titles terse (2-6 words). Use status to report progress by session item number.", Params: schema.Params{
		"operation": schema.Enum("Checklist operation", "list", "add", "rename", "status"),
		"after":     schema.Int("For list only: show the next page after this session item number (default 0)"),
		"text":      schema.S("Terse task title (2-6 words, e.g. 'Update parser') for add or rename"),
		"number":    schema.Int("Stable session item number for rename or status"),
		"state":     schema.Enum("For status: start or resume as active, then report a verified completion or blocker", "active", "done", "blocked"),
		"reason":    schema.S("Brief concrete reason required for blocked; otherwise omit"),
	}, Required: []string{"operation"}, Run: func(ctx context.Context, a tools.Args) (string, error) {
		t, _ := ctx.Value(todoTurnKey{}).(*TurnExecution)
		if t == nil || t.RunAgent != owner || t.todoSession == nil || t.planning() {
			return "", tools.NewToolError("No todo capability for this turn", "TODOS_UNAVAILABLE")
		}
		mu.Lock()
		defer mu.Unlock()
		receipt, err := t.updateTodos(ctx, a)
		if err != nil {
			return "", tools.NewToolError(err.Error(), "TODO_UPDATE_FAILED")
		}
		return receipt, nil
	}}
}

func (t *TurnExecution) updateTodos(ctx context.Context, a tools.Args) (string, error) {
	if err := t.Ctx.Err(); err != nil {
		return "", err
	}
	if err := t.allowPlanMutation(ctx); err != nil {
		return "", err
	}
	p, err := CurrentPlan(ctx, t.State)
	if err != nil {
		return "", err
	}
	if p != nil && p.Active {
		return "", errors.New("todos are not editable in plan mode")
	}
	op := a.String("operation")
	var fields []string
	switch op {
	case "list":
		fields = []string{"after"}
	case "add":
		fields = []string{"text"}
	case "rename":
		fields = []string{"number", "text"}
	case "status":
		fields = []string{"number", "state", "reason"}
	default:
		return "", fmt.Errorf("unknown todo operation %q", op)
	}
	for key := range a {
		if key != "operation" && !slices.Contains(fields, key) {
			return "", fmt.Errorf("unexpected field %q for %s", key, op)
		}
	}
	if op == "list" {
		after := 0
		if _, ok := a["after"]; ok {
			after, err = todoNumber(a, "after", 0)
			if err != nil {
				return "", err
			}
		}
		todos, err := t.todoSession.GetTodos(ctx)
		if err != nil {
			return "", err
		}
		return todoPage(todos, after), nil
	}
	var n int
	if op == "rename" || op == "status" {
		n, err = todoNumber(a, "number", 1)
		if err != nil {
			return "", err
		}
	}
	text := strings.TrimSpace(a.String("text"))
	state := sessions.TodoState(a.String("state"))
	switch op {
	case "add":
		err = t.todoSession.AddTodo(ctx, text)
	case "rename":
		err = t.todoSession.RenameTodo(ctx, n, text)
	case "status":
		if state != sessions.TodoActive && state != sessions.TodoDone && state != sessions.TodoBlocked {
			return "", fmt.Errorf("invalid todo state %q", state)
		}
		reason, ok := a["reason"].(string)
		if _, exists := a["reason"]; exists && !ok {
			return "", errors.New("reason must be text")
		}
		err = t.todoSession.SetTodoState(ctx, n, state, reason)
	}
	if err != nil {
		return "", err
	}
	todos, err := t.todoSession.GetTodos(ctx)
	if err != nil {
		return "", fmt.Errorf("checklist saved, but refresh failed: %w", err)
	}
	p, err = CurrentPlan(ctx, t.State)
	if err != nil {
		return "", fmt.Errorf("checklist saved, but refresh failed: %w", err)
	}
	t.showTodoProgress(p, todos)
	for _, item := range todos {
		if op == "add" && item.Text == text || op != "add" && item.Number == n {
			return todoChecklist([]sessions.PlanTodo{item}), nil
		}
	}
	return "", errors.New("checklist saved, but updated item was not found on refresh")
}
