package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	"github.com/alexschlessinger/pollytool/subagent"
)

func registerPlanCommands(r *replCommandRegistry) {
	r.register(replCommand{
		name:    "/plan",
		usage:   "/plan [goal | review | accept | grill | edit | view | exit]",
		summary: "toggle plan mode, or draft, review, grill, and implement a plan",
		// Dispatch immediately to refuse unsafe transitions, never queue them.
		busySafe: true,
		run:      replPlanCommand,
		complete: func(_ *replCommandContext, fields []string, prefix string) []string {
			if completionArgPos(fields, prefix) != 1 {
				return nil
			}
			return matchingWords([]string{"review", "accept", "grill", "edit", "view", "exit"}, prefix)
		},
	})
	r.register(replCommand{
		name:     "/todo",
		usage:    "/todo",
		summary:  "inspect this session’s checklist (read-only)",
		busySafe: true,
		run:      replTodoCommand,
	})
}

func (c *replCommandContext) planSession() (sessions.PlanSession, error) {
	if c.state != nil {
		if s, ok := c.state.session.(sessions.PlanSession); ok {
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

func writablePlanAction(ctx context.Context, s *conversationState) error {
	p, err := currentPlan(ctx, s)
	if err != nil {
		return err
	}
	if p != nil && p.Active {
		return errors.New("write-capable actions are disabled while in plan mode; exit with /plan first")
	}
	return nil
}

func (r *managedREPL) planBusy() bool {
	if r.model.busy || r.opening != "" || r.quitting || len(r.spawnRequests) != 0 || len(r.model.queue) > 0 {
		return true
	}
	for _, tab := range r.tabs {
		if tab.turnDone != nil || tab.state != nil && (tab.state.planWork.Load() > 0 || tab.state.swarm != nil && tab.state.swarm.HasActive()) {
			return true
		}
	}
	return false
}

func (c *replCommandContext) refreshChecklist(ctx context.Context) error {
	if c.managed == nil {
		return nil
	}
	p, todos, err := readChecklist(ctx, c.state)
	if err != nil {
		return err
	}
	c.managed.planChanged(p, todos)
	return nil
}

func planTextLines(s string) []string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = "  " + planDisplayText(strings.TrimSuffix(line, "\r"))
	}
	return lines
}

func replTodoCommand(c *replCommandContext, args []string) replCommandResult {
	if len(args) != 1 {
		return replCommandResult{err: c.replyLine("usage: /todo (read-only)")}
	}
	p, todos, err := readChecklist(c.operationContext(), c.state)
	if err != nil {
		return c.planError(err)
	}
	if c.managed != nil {
		c.managed.planChanged(p, todos)
		c.managed.openTodoPanel()
		return replCommandResult{}
	}
	for _, line := range projectChecklist(p, todos).checklistLines() {
		if err := c.replyLine(line); err != nil {
			return replCommandResult{err: err}
		}
	}
	return replCommandResult{}
}

func (c *replCommandContext) planError(err error) replCommandResult {
	if err == nil || terminalSessionError(err) || context.Cause(c.operationContext()) != nil {
		return replCommandResult{err: err}
	}
	return replCommandResult{err: c.replyLine("Plan: " + err.Error())}
}

func replPlanCommand(c *replCommandContext, args []string) replCommandResult {
	return c.planError(c.planCommand(args))
}

func (c *replCommandContext) planCommand(args []string) error {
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
		text, err := readPlanFile(p.Path)
		if err != nil {
			return fmt.Errorf("cannot read plan %s: %w", p.Path, err)
		}
		if strings.TrimSpace(text) == "" {
			return fmt.Errorf("plan %s is empty", p.Path)
		}
		if c.managed != nil {
			c.managed.openPlanDialog(planViewRequest(p.Path, text), nil)
			return nil
		}
		return c.replyLines(append([]string{"Plan · " + p.Path}, planTextLines(text)...))
	}

	if action == "edit" {
		if p == nil || !p.Active {
			return errors.New("enter plan mode with /plan first")
		}
		if c.openPlanEditor == nil {
			return c.replyLine("Open this plan in your editor: " + p.Path)
		}
		if err := c.openPlanEditor(p.Path); err != nil {
			return fmt.Errorf("could not open an editor: %w. Open %s manually", err, p.Path)
		}
		return c.replyLine("Opened " + p.Path + " in editor.")
	}

	if c.managed != nil && c.managed.planBusy() || c.state.planWork.Load() > 0 || c.state.workspaceChangesPending() || c.state.swarm != nil && c.state.swarm.HasActive() {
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
			return c.replyLine("Not in plan mode.")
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

func (c *replCommandContext) exitPlan(ctx context.Context, ps sessions.PlanSession, p *sessions.Plan) error {
	if err := ps.SetPlan(ctx, sessions.Plan{Active: false, Path: p.Path, Accepted: false}); err != nil {
		return err
	}
	if err := c.refreshChecklist(ctx); err != nil {
		return err
	}
	return c.replyLine("Left plan mode without starting a turn. Return to the draft with /plan.")
}

func (c *replCommandContext) enterPlan(ctx context.Context, ps sessions.PlanSession, p *sessions.Plan, goal string) (*sessions.Plan, error) {
	if goal != "" && c.startTurn == nil {
		return nil, errors.New("this frontend cannot start a planning turn")
	}
	if p == nil || !p.Active {
		md, err := c.state.session.GetMetadata(ctx)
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
			if promote := c.state.storage.promote; promote != nil {
				if err := promote(ctx); err != nil {
					return nil, fmt.Errorf("persist plan session: %w", err)
				}
			}
			path, err = newPlanPath(generateContextName)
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
	if err := c.replyLine(planDraftNotice(p.Path)); err != nil {
		return p, err
	}
	if goal == "" {
		return p, nil
	}
	return p, c.startPlanTurn(c.line, goal)
}

func (c *replCommandContext) grillPlan(ctx context.Context, ps sessions.PlanSession, p *sessions.Plan) error {
	if c.startTurn == nil {
		return errors.New("this frontend cannot start a planning turn")
	}
	if p == nil || !p.Active {
		var err error
		p, err = c.enterPlan(ctx, ps, p, "")
		if err != nil {
			return err
		}
	}
	text, _ := readPlanFile(p.Path)
	return c.startTurn("/plan grill", grillPlanMessage(p.Path, text, ""))
}

func (c *replCommandContext) reviewPlan(ctx context.Context, ps sessions.PlanSession, p *sessions.Plan) error {
	if p == nil || !p.Active {
		return errors.New("no active plan draft; enter plan mode with /plan first")
	}
	text, err := readPlanFile(p.Path)
	if err != nil {
		return fmt.Errorf("cannot read plan %s: %w", p.Path, err)
	}
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("plan %s is empty; ask Polly to draft it or run /plan edit", p.Path)
	}
	if c.managed != nil {
		req := planReviewRequest(p.Path, text, c.state.swarm != nil)
		planCopy := *p
		c.managed.openPlanDialog(req, func(answer askAnswer) {
			c.handleReviewDialogAnswer(planCopy, text, len(req.Options), answer)
		})
		return nil
	}
	return c.displayPlanReviewText(p.Path, text)
}

func (c *replCommandContext) handleReviewDialogAnswer(p sessions.Plan, text string, optionCount int, answer askAnswer) {
	if answer.Outcome != askOutcomeAnswered {
		return
	}
	ctx := c.operationContext()
	ps, err := c.planSession()
	if err != nil {
		_ = c.replyLine("Plan: " + err.Error())
		return
	}
	if answer.Index >= optionCount {
		feedback := strings.TrimSpace(answer.Text)
		if feedback == "" {
			return
		}
		if err := c.startPlanTurn(feedback, feedback); err != nil {
			_ = c.replyLine("Plan: " + err.Error())
		}
		return
	}
	switch answer.Choice {
	case planOptionImplement:
		if err := c.commitAndImplement(ctx, ps, &p, text); err != nil {
			_ = c.replyLine("Plan: " + err.Error())
		}
	case planOptionSubagent:
		if err := ps.SetPlan(ctx, sessions.Plan{Active: false, Path: p.Path, Accepted: true}); err != nil {
			_ = c.replyLine("Plan: " + err.Error())
			return
		}
		_ = c.refreshChecklist(ctx)
		if c.managed != nil {
			c.managed.requestSpawnLocked(subagent.Request{
				Task:  implementPlanBrief(text, p.Path),
				Label: spawnLabel("", planHeading(text, p.Path)),
			})
		}
		_ = c.replyLine("Accepted plan and spawned background subagent to implement it.")
	case planOptionGrill:
		if err := c.startTurn("/plan grill", grillPlanMessage(p.Path, text, "")); err != nil {
			_ = c.replyLine("Plan: " + err.Error())
		}
	case planOptionEdit:
		if c.openPlanEditor == nil {
			_ = c.replyLine("Open this plan in your editor: " + p.Path)
			return
		}
		if err := c.openPlanEditor(p.Path); err != nil {
			_ = c.replyLine(fmt.Sprintf("Plan: could not open editor: %v. Open %s manually", err, p.Path))
			return
		}
		_ = c.replyLine("Opened " + p.Path + " in editor.")
	case planOptionExit:
		if err := c.exitPlan(ctx, ps, &p); err != nil {
			_ = c.replyLine("Plan: " + err.Error())
		}
	}
}

func (c *replCommandContext) displayPlanReviewText(path, text string) error {
	line := func(s, role, modifier string) error {
		if c.managed != nil {
			c.managed.replyMarkup(style.Styled(s, role, modifier))
			return nil
		}
		return c.replyLine(s)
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

func (c *replCommandContext) acceptPlan(ctx context.Context, ps sessions.PlanSession, p *sessions.Plan) error {
	if p == nil || !p.Active {
		return errors.New("no active plan draft; enter plan mode with /plan first")
	}
	text, err := readPlanFile(p.Path)
	if err != nil {
		return fmt.Errorf("cannot read plan %s: %w", p.Path, err)
	}
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("plan %s is empty; write a plan before accepting", p.Path)
	}
	return c.commitAndImplement(ctx, ps, p, text)
}

func (c *replCommandContext) commitAndImplement(ctx context.Context, ps sessions.PlanSession, p *sessions.Plan, text string) error {
	if c.startTurn == nil {
		return errors.New("this frontend cannot start implementation")
	}
	if err := ps.SetPlan(ctx, sessions.Plan{Active: false, Path: p.Path, Accepted: true}); err != nil {
		return err
	}
	if err := c.refreshChecklist(ctx); err != nil {
		return err
	}
	if err := c.replyLine("Accepted plan. Starting implementation."); err != nil {
		return err
	}
	return c.startTurn("/plan accept", implementPlanMessage(text, p.Path))
}

func (c *replCommandContext) startPlanTurn(display, text string) error {
	if c.startTurn == nil {
		return errors.New("this frontend cannot start a turn")
	}
	msg := messages.ChatMessage{Role: messages.MessageRoleUser, Content: text}
	writeComposerMetadata(&msg, composerMetadata{Version: 1, Draft: display})
	return c.startTurn(display, msg)
}
