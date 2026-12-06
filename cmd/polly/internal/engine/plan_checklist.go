package engine

import (
	"fmt"

	"github.com/alexschlessinger/pollytool/sessions"
)

const (
	PlanViewAction   = "/plan view"
	PlanReviewAction = "/plan review"
)

// ChecklistRow shares checklist order and plan details across frontends without
// prescribing task formatting.
type ChecklistRow struct {
	Text, Action string
	Heading      bool
	Todo         *sessions.PlanTodo
}

func PlanChecklistRows(p *PlanProgress) []ChecklistRow {
	var rows []ChecklistRow
	if len(p.Todos) == 0 && p.Mode != sessions.PlanAccepted {
		rows = append(rows, ChecklistRow{Text: "No todos yet. Ask Polly to track a task here."})
	}
	for _, linked := range []bool{true, false} {
		if linked && p.Linked == 0 || !linked && len(p.Todos) == p.Linked {
			continue
		}
		heading := "Session tasks"
		if linked {
			heading = "Approved outcomes"
		}
		rows = append(rows, ChecklistRow{Text: heading, Heading: true})
		for i := range p.Todos {
			step := &p.Todos[i]
			if (step.PlanStep > 0) == linked {
				rows = append(rows, ChecklistRow{Todo: step})
			}
		}
	}
	switch p.Mode {
	case sessions.PlanAccepted:
		if p.Linked == 0 {
			rows = append(rows, ChecklistRow{Text: "Plan accepted. Its checklist hasn’t been started yet."})
		}
		rows = append(rows, ChecklistRow{Text: "View accepted plan (read-only)", Action: PlanViewAction})
	case sessions.PlanDraft:
		rows = append(rows, ChecklistRow{Text: "Draft: " + PlanLabel(p.Path)}, ChecklistRow{Text: "Review draft", Action: PlanReviewAction})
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
			text := fmt.Sprintf("%s #%d  %s · %s", mark, step.Number, label, PlanLabel(step.Text))
			if step.PlanStep > 0 {
				text += fmt.Sprintf(" (step %d)", step.PlanStep)
			}
			lines = append(lines, text)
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
