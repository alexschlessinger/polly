package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/alexschlessinger/pollytool/sessions"
)

const (
	PlanViewAction   = "/plan view"
	PlanReviewAction = "/plan review"
)

// ReadChecklist reads the session's plan state and standalone todos for UI projection.
func ReadChecklist(ctx context.Context, state *ConversationState) (*sessions.Plan, []sessions.PlanTodo, error) {
	plan, err := CurrentPlan(ctx, state)
	if err != nil || state == nil {
		return nil, nil, err
	}
	store, ok := state.Session.(sessions.TodoSession)
	if !ok {
		return plan, nil, nil
	}
	todos, err := store.GetTodos(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read session todos: %w", err)
	}
	return plan, todos, nil
}

type PlanProgress struct {
	Active, Accepted bool
	Path             string
	Todos            []sessions.PlanTodo
	Count, Current   string
	Done             int
}

func ProjectChecklist(plan *sessions.Plan, todos []sessions.PlanTodo) *PlanProgress {
	p := &PlanProgress{Todos: slices.Clone(todos)}
	if plan != nil {
		p.Active, p.Accepted, p.Path = plan.Active, plan.Accepted, plan.Path
	}
	priority := 0
	for _, step := range todos {
		_, label, _, rank := TodoAppearance(step.State)
		if step.State == sessions.TodoDone {
			p.Done++
		}
		if rank > priority {
			priority = rank
			p.Current = label + ": " + PlanLabel(step.Text)
			if step.State == sessions.TodoBlocked && step.Reason != "" {
				p.Current = label + ": " + PlanLabel(step.Reason) + " — " + PlanLabel(step.Text)
			}
		}
	}
	p.Count = fmt.Sprintf("%d/%d done", p.Done, len(todos))
	if p.Done == len(todos) && p.Done > 0 {
		p.Current = "Complete"
	}
	return p
}

func PlanLabel(s string) string { return PlanDisplayText(strings.Join(strings.Fields(s), " ")) }

func TodoAppearance(s sessions.TodoState) (mark, label, role string, priority int) {
	switch s {
	case sessions.TodoBlocked:
		return "!", "Blocked", "err", 4
	case sessions.TodoActive:
		return "▶", "Active", "accent", 3
	case sessions.TodoPending:
		return "○", "Pending", "muted", 2
	case sessions.TodoDone:
		return "✓", "Done", "ok", 0
	default:
		return "?", "Unknown", "muted", 1
	}
}

func PlanDraftNotice(path string) string {
	return "PLAN · Draft: " + PlanDisplayText(path) + " · /plan review"
}

func PlanDisplayText(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			return '\uFFFD'
		}
		return r
	}, s)
}

// ChecklistRow shares checklist order and plan details across frontends without
// prescribing task formatting.
type ChecklistRow struct {
	Text, Action string
	Todo         *sessions.PlanTodo
}

func PlanChecklistRows(p *PlanProgress) []ChecklistRow {
	var rows []ChecklistRow
	if len(p.Todos) == 0 && p.Path == "" {
		rows = append(rows, ChecklistRow{Text: "No todos yet. Ask Polly to track a task here."})
	}
	for i := range p.Todos {
		rows = append(rows, ChecklistRow{Todo: &p.Todos[i]})
	}
	switch {
	case p.Active && p.Path != "":
		rows = append(rows,
			ChecklistRow{Text: "Draft: " + PlanLabel(p.Path)},
			ChecklistRow{Text: "Review draft", Action: PlanReviewAction},
		)
	case !p.Active && p.Path != "":
		rows = append(rows, ChecklistRow{Text: "View plan", Action: PlanViewAction})
	}
	return rows
}

func PlanChecklistLines(p *PlanProgress) []string {
	var lines []string
	if len(p.Todos) > 0 {
		lines = append(lines, p.Count)
	}
	for _, row := range PlanChecklistRows(p) {
		if step := row.Todo; step != nil {
			mark, label, _, _ := TodoAppearance(step.State)
			lines = append(lines, fmt.Sprintf("%s #%d  %s · %s", mark, step.Number, label, PlanLabel(step.Text)))
			if step.Reason != "" {
				lines = append(lines, "    Reason: "+PlanLabel(step.Reason))
			}
		} else if row.Action != "" {
			lines = append(lines, row.Text+": "+row.Action)
		} else {
			lines = append(lines, row.Text)
		}
	}
	return lines
}
