package commands

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/subagent"
)

func ImplementPlanMessage(text, path string) messages.ChatMessage {
	content := fmt.Sprintf("Implement the approved plan below (saved at %s):\n\n%s", path, text)
	msg := messages.ChatMessage{Role: messages.MessageRoleUser, Content: content}
	WriteComposerMetadata(&msg, ComposerMetadata{Version: 1, Draft: "/plan accept"})
	return msg
}

func GrillPlanMessage(path, text, topic string) messages.ChatMessage {
	var b strings.Builder
	b.WriteString("Stress-test this plan by interviewing me one question at a time using ask_user (when available) to resolve open design decisions, assumptions, and edge cases. Put your recommended option first in each question. Once we reach shared understanding, update the plan with write_plan and call propose_plan.")
	if topic != "" {
		b.WriteString("\n\nFocus area: ")
		b.WriteString(topic)
	}
	if strings.TrimSpace(text) != "" {
		fmt.Fprintf(&b, "\n\nCurrent plan (%s):\n\n%s", path, text)
	}
	msg := messages.ChatMessage{Role: messages.MessageRoleUser, Content: b.String()}
	WriteComposerMetadata(&msg, ComposerMetadata{Version: 1, Draft: "/plan grill"})
	return msg
}

func registerPlanCommands(r *replCommandRegistry) {
	r.Register(ReplCommand{
		Name:    "/plan",
		Usage:   "/plan [goal | review | accept | grill | edit | view | exit]",
		Summary: "toggle plan mode, or draft, review, and grill a plan",
		// Dispatch immediately to refuse unsafe transitions, never queue them.
		busySafe: true,
		Run:      replPlanCommand,
		Complete: func(_ *ReplCommandContext, fields []string, prefix string) []string {
			if completionArgPos(fields, prefix) != 1 {
				return nil
			}
			return matchingWords([]string{"review", "accept", "grill", "edit", "view", "exit"}, prefix)
		},
	})
	r.Register(ReplCommand{
		Name:     "/todo",
		Usage:    "/todo",
		Summary:  "inspect this session’s checklist (read-only)",
		busySafe: true,
		Run:      replTodoCommand,
	})
}

func (c *ReplCommandContext) planSession() (sessions.PlanSession, error) {
	if c.State != nil {
		if s, ok := c.State.Session.(sessions.PlanSession); ok {
			return s, nil
		}
	}
	return nil, errors.New("planning needs a session with plan storage")
}

func planRequiresWritableMode(name string, args []string) bool {
	switch name {
	case "/spawn", "/workflow", "/swarm", "/sandbox-init", "/screenshot":
		return true
	case "/sandbox":
		return !sandboxCommandBusySafe(args)
	case "/tools":
		return !toolsCommandBusySafe(args)
	case "/add-dir":
		return len(args) > 1
	default:
		return false
	}
}

func WritablePlanAction(ctx context.Context, s *engine.ConversationState) error {
	p, err := engine.CurrentPlan(ctx, s)
	if err != nil {
		return err
	}
	if p != nil && p.Active {
		return errors.New("write-capable actions are disabled while in plan mode; exit with /plan first")
	}
	return nil
}

func (c *ReplCommandContext) refreshChecklist(ctx context.Context) error {
	if c.Managed == nil {
		return nil
	}
	p, todos, err := engine.ReadChecklist(ctx, c.State)
	if err != nil {
		return err
	}
	c.Managed.PlanChanged(p, todos)
	return nil
}

func planTextLines(s string) []string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = "  " + engine.PlanDisplayText(strings.TrimSuffix(line, "\r"))
	}
	return lines
}

func replTodoCommand(c *ReplCommandContext, args []string) ReplCommandResult {
	if len(args) != 1 {
		return ReplCommandResult{Err: c.ReplyLine("usage: /todo (read-only)")}
	}
	p, todos, err := engine.ReadChecklist(c.operationContext(), c.State)
	if err != nil {
		return c.planError(err)
	}
	if c.Managed != nil {
		c.Managed.PlanChanged(p, todos)
		c.Managed.OpenTodoPanel()
		return ReplCommandResult{}
	}
	for _, line := range engine.PlanChecklistLines(engine.ProjectChecklist(p, todos)) {
		if err := c.ReplyLine(line); err != nil {
			return ReplCommandResult{Err: err}
		}
	}
	return ReplCommandResult{}
}

func (c *ReplCommandContext) planError(err error) ReplCommandResult {
	if err == nil || engine.TerminalSessionError(err) || context.Cause(c.operationContext()) != nil {
		return ReplCommandResult{Err: err}
	}
	return ReplCommandResult{Err: c.ReplyLine("Plan: " + err.Error())}
}

func replPlanCommand(c *ReplCommandContext, args []string) ReplCommandResult {
	return c.planError(c.planCommand(args))
}

func (c *ReplCommandContext) planCommand(args []string) error {
	ctx := c.operationContext()
	ps, err := c.planSession()
	if err != nil {
		return err
	}
	p, err := ps.GetPlan(ctx)
	if err != nil {
		return err
	}

	// Only match subcommands on exact 1-word arguments so multi-word goals
	// starting with a keyword (e.g. "/plan review the auth flow") work as goals.
	action := "goal"
	if len(args) == 1 {
		action = "toggle"
	} else if len(args) == 2 {
		switch strings.ToLower(args[1]) {
		case "review", "accept", "grill", "edit", "view", "exit":
			action = strings.ToLower(args[1])
		}
	}

	if action == "view" {
		if p == nil || p.Path == "" {
			return errors.New("no plan to view; start one with /plan")
		}
		text, err := engine.ReadPlanFile(p.Path)
		if err != nil {
			return fmt.Errorf("cannot read plan %s: %w", p.Path, err)
		}
		if strings.TrimSpace(text) == "" {
			return fmt.Errorf("plan %s is empty", p.Path)
		}
		if c.Managed != nil {
			c.Managed.OpenPlanDialog(engine.PlanViewRequest(p.Path, text), nil)
			return nil
		}
		return c.replyLines(append([]string{"Plan · " + p.Path}, planTextLines(text)...))
	}

	if action == "edit" {
		if p == nil || !p.Active {
			return errors.New("enter plan mode with /plan first")
		}
		if c.OpenPlanEditor == nil {
			return c.ReplyLine("Open this plan in your editor: " + p.Path)
		}
		if err := c.OpenPlanEditor(p.Path); err != nil {
			return fmt.Errorf("could not open an editor: %w. Open %s manually", err, p.Path)
		}
		return c.ReplyLine("Opened " + p.Path + " in editor.")
	}

	if c.Managed != nil && c.Managed.PlanBusy() || c.State.PlanWork.Load() > 0 || c.State.WorkspaceChangesPending() || c.State.Swarm != nil && c.State.Swarm.HasActive() {
		return errors.New("work is still running; wait for the turn and workers to finish, then retry (nothing queued)")
	}

	switch action {
	case "toggle":
		if p != nil && p.Active {
			return c.exitPlan(ctx, ps, p)
		}
		_, err := c.enterPlan(ctx, ps, p, "")
		return err
	case "exit":
		if p == nil || !p.Active {
			return c.ReplyLine("Not in plan mode.")
		}
		return c.exitPlan(ctx, ps, p)
	case "goal":
		_, err := c.enterPlan(ctx, ps, p, commandArgument(c.line, 1))
		return err
	case "grill":
		return c.grillPlan(ctx, ps, p)
	case "review":
		return c.reviewPlan(ctx, ps, p)
	case "accept":
		return c.acceptPlan(ctx, ps, p)
	}
	return nil
}

func (c *ReplCommandContext) exitPlan(ctx context.Context, ps sessions.PlanSession, p *sessions.Plan) error {
	if err := ps.SetPlan(ctx, sessions.Plan{Active: false, Path: p.Path, Accepted: false}); err != nil {
		return err
	}
	if err := c.refreshChecklist(ctx); err != nil {
		return err
	}
	return c.ReplyLine("Left plan mode without starting a turn. Return to the draft with /plan.")
}

func (c *ReplCommandContext) enterPlan(ctx context.Context, ps sessions.PlanSession, p *sessions.Plan, goal string) (*sessions.Plan, error) {
	if goal != "" && c.StartTurn == nil {
		return nil, errors.New("this frontend cannot start a planning turn")
	}
	if p == nil || !p.Active {
		md, err := c.State.Session.GetMetadata(ctx)
		if err != nil {
			return nil, err
		}
		if md != nil && md.Parent != "" {
			return nil, errors.New("enter planning in the parent session, not a delegated agent")
		}
		var path string
		if p != nil && !p.Accepted && p.Path != "" {
			path = p.Path
		} else {
			if promote := c.State.Storage.Promote; promote != nil {
				if err := promote(ctx); err != nil {
					return nil, fmt.Errorf("persist plan session: %w", err)
				}
			}
			path, err = engine.NewPlanPath(engine.GenerateContextName)
			if err != nil {
				return nil, err
			}
		}
		next := sessions.Plan{Active: true, Path: path, Accepted: false}
		if err := ps.SetPlan(ctx, next); err != nil {
			return nil, fmt.Errorf("save plan %s: %w", path, err)
		}
		p = &next
		if err := c.refreshChecklist(ctx); err != nil {
			return nil, err
		}
	}
	if err := c.ReplyLine(engine.PlanDraftNotice(p.Path)); err != nil {
		return p, err
	}
	if goal == "" {
		return p, nil
	}
	return p, c.startPlanTurn(c.line, goal)
}

func (c *ReplCommandContext) grillPlan(ctx context.Context, ps sessions.PlanSession, p *sessions.Plan) error {
	if c.StartTurn == nil {
		return errors.New("this frontend cannot start a planning turn")
	}
	if p == nil || !p.Active {
		var err error
		p, err = c.enterPlan(ctx, ps, p, "")
		if err != nil {
			return err
		}
	}
	text, _ := engine.ReadPlanFile(p.Path)
	return c.StartTurn("/plan grill", GrillPlanMessage(p.Path, text, ""))
}

func (c *ReplCommandContext) reviewPlan(ctx context.Context, ps sessions.PlanSession, p *sessions.Plan) error {
	if p == nil || !p.Active {
		return errors.New("no active plan draft; enter plan mode with /plan first")
	}
	text, err := engine.ReadPlanFile(p.Path)
	if err != nil {
		return fmt.Errorf("cannot read plan %s: %w", p.Path, err)
	}
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("plan %s is empty; ask Polly to draft it or run /plan edit", p.Path)
	}
	if c.Managed != nil {
		req := engine.PlanReviewRequest(p.Path, text, c.State.Swarm != nil)
		planCopy := *p
		c.Managed.OpenPlanDialog(req, func(answer engine.AskAnswer) {
			c.handleReviewDialogAnswer(planCopy, text, len(req.Options), answer)
		})
		return nil
	}
	return c.displayPlanReviewText(p.Path, text)
}

func (c *ReplCommandContext) handleReviewDialogAnswer(p sessions.Plan, text string, optionCount int, answer engine.AskAnswer) {
	if answer.Outcome != engine.AskOutcomeAnswered {
		return
	}
	ctx := c.operationContext()
	ps, err := c.planSession()
	if err != nil {
		_ = c.ReplyLine("Plan: " + err.Error())
		return
	}
	if answer.Index >= optionCount {
		feedback := strings.TrimSpace(answer.Text)
		if feedback == "" {
			return
		}
		if err := c.startPlanTurn(feedback, feedback); err != nil {
			_ = c.ReplyLine("Plan: " + err.Error())
		}
		return
	}
	switch answer.Choice {
	case engine.PlanOptionImplement:
		if err := c.commitAndImplement(ctx, ps, &p, text); err != nil {
			_ = c.ReplyLine("Plan: " + err.Error())
		}
	case engine.PlanOptionSubagent:
		if err := ps.SetPlan(ctx, sessions.Plan{Active: false, Path: p.Path, Accepted: true}); err != nil {
			_ = c.ReplyLine("Plan: " + err.Error())
			return
		}
		_ = c.refreshChecklist(ctx)
		if c.Managed != nil {
			c.Managed.RequestSpawnLocked(subagent.Request{
				Task:  engine.ImplementPlanBrief(text, p.Path),
				Label: turnui.SpawnLabel("", engine.PlanHeading(text, p.Path)),
			})
		}
		_ = c.ReplyLine("Accepted plan and spawned background subagent to implement it.")
	case engine.PlanOptionGrill:
		if err := c.StartTurn("/plan grill", GrillPlanMessage(p.Path, text, "")); err != nil {
			_ = c.ReplyLine("Plan: " + err.Error())
		}
	case engine.PlanOptionEdit:
		if c.OpenPlanEditor == nil {
			_ = c.ReplyLine("Open this plan in your editor: " + p.Path)
			return
		}
		if err := c.OpenPlanEditor(p.Path); err != nil {
			_ = c.ReplyLine(fmt.Sprintf("Plan: could not open editor: %v. Open %s manually", err, p.Path))
			return
		}
		_ = c.ReplyLine("Opened " + p.Path + " in editor.")
	case engine.PlanOptionExit:
		if err := c.exitPlan(ctx, ps, &p); err != nil {
			_ = c.ReplyLine("Plan: " + err.Error())
		}
	}
}

func (c *ReplCommandContext) displayPlanReviewText(path, text string) error {
	line := func(s, role, modifier string) error {
		if c.Managed != nil {
			c.Managed.ReplyMarkup(style.Styled(s, role, modifier))
			return nil
		}
		return c.ReplyLine(s)
	}
	if err := line("Plan review · "+path, "accent", "bold"); err != nil {
		return err
	}
	for _, raw := range planTextLines(text) {
		if err := line(raw, "", ""); err != nil {
			return err
		}
	}
	if err := line("/plan accept · Start implementation", "accent", "bold"); err != nil {
		return err
	}
	if err := line("/plan grill  · Stress-test this plan with questions", "", ""); err != nil {
		return err
	}
	if err := line("/plan edit   · Open in your editor", "", ""); err != nil {
		return err
	}
	if err := line("/plan exit   · Leave plan mode without starting", "", ""); err != nil {
		return err
	}
	return line("Or send a message to revise the plan.", "muted", "")
}

func (c *ReplCommandContext) acceptPlan(ctx context.Context, ps sessions.PlanSession, p *sessions.Plan) error {
	if p == nil || !p.Active {
		return errors.New("no active plan draft; enter plan mode with /plan first")
	}
	text, err := engine.ReadPlanFile(p.Path)
	if err != nil {
		return fmt.Errorf("cannot read plan %s: %w", p.Path, err)
	}
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("plan %s is empty; write a plan before accepting", p.Path)
	}
	return c.commitAndImplement(ctx, ps, p, text)
}

func (c *ReplCommandContext) commitAndImplement(ctx context.Context, ps sessions.PlanSession, p *sessions.Plan, text string) error {
	if c.StartTurn == nil {
		return errors.New("this frontend cannot start implementation")
	}
	if err := ps.SetPlan(ctx, sessions.Plan{Active: false, Path: p.Path, Accepted: true}); err != nil {
		return err
	}
	if err := c.refreshChecklist(ctx); err != nil {
		return err
	}
	if err := c.ReplyLine("Accepted plan. Starting implementation."); err != nil {
		return err
	}
	return c.StartTurn("/plan accept", ImplementPlanMessage(text, p.Path))
}

func (c *ReplCommandContext) startPlanTurn(display, text string) error {
	if c.StartTurn == nil {
		return errors.New("this frontend cannot start a turn")
	}
	msg := messages.ChatMessage{Role: messages.MessageRoleUser, Content: text}
	WriteComposerMetadata(&msg, ComposerMetadata{Version: 1, Draft: display})
	return c.StartTurn(display, msg)
}
