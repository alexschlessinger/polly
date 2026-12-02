package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/sessions"
)

// Output errors participate in the turn outcome just like provider and save
// errors. All access is under the renderer lock; the first failure is enough.
type lineCheckedWriter struct {
	writer io.Writer
	err    error
}

func (w *lineCheckedWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.writer.Write(p)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	w.err = err
	return n, err
}

func checkedLineWriter(w io.Writer) *lineCheckedWriter {
	if previous, ok := w.(*lineCheckedWriter); ok {
		w = previous.writer
	}
	return &lineCheckedWriter{writer: w}
}

// FlushOutputError commits any interrupted rich tail without adding bytes to
// a raw partial answer. It must run before classifying the final outcome.
func (ui *lineTurnUI) FlushOutputError() error {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	ui.clearActivityLocked()
	if ui.config.SchemaPath == "" {
		ui.flushBufferedMarkdown()
	}
	return ui.outputErrorLocked()
}

// outputErrorLocked reports a failure delivering the answer. Status rows and
// the settled summary on stderr are chrome, not the contract: a redirected or
// closed stderr must not turn a fully delivered stdout answer into exit 1.
func (ui *lineTurnUI) outputErrorLocked() error {
	if checked, ok := ui.writer.(*lineCheckedWriter); ok {
		return checked.err
	}
	return nil
}

func flushTurnOutputError(turnUI TurnUI) error {
	if output, ok := turnUI.(interface{ FlushOutputError() error }); ok {
		return output.FlushOutputError()
	}
	return nil
}

// The first prompt on resume projects stored todos even without a plan. Later
// prompts need only the mode; live progress uses the stderr activity channel.
func linePlanPrompt(ctx context.Context, c *replCommandContext, first bool) (string, error) {
	if c == nil || c.state == nil {
		return "> ", nil
	}
	var p *sessions.Plan
	var err error
	if first {
		var todos []sessions.PlanTodo
		p, todos, err = readChecklist(ctx, c.state)
		if err == nil && (len(todos) > 0 || p != nil && p.Mode == sessions.PlanAccepted) {
			err = c.replyLine(lineTodoStatus(p, todos) + " · /todo for checklist")
		}
	} else {
		p, err = currentPlan(ctx, c.state)
	}
	if err != nil {
		return "", err
	}
	if p != nil && p.Mode == sessions.PlanDraft {
		if first {
			if err := c.replyLine(planDraftNotice(p.Path)); err != nil {
				return "", err
			}
		}
		return "PLAN> ", nil
	}
	return "> ", nil
}

func lineTodoStatus(plan *sessions.Plan, todos []sessions.PlanTodo) string {
	if len(todos) == 0 {
		if plan != nil && plan.Mode == sessions.PlanAccepted {
			return "PLAN · Accepted · checklist not started"
		}
		return "No todos yet."
	}
	p := projectChecklist(plan, todos)
	return "TODO " + p.count + " · " + turnfmt.CleanActivityText(p.current)
}

// Keep progress off stdout and out of interactive approval prompts.
func (ui *lineTurnUI) TodoProgress(p *sessions.Plan, todos []sessions.PlanTodo) {
	if !ui.config.Quiet && (len(todos) > 0 || p != nil && p.Mode == sessions.PlanAccepted) {
		ui.AppendNotice(lineTodoStatus(p, todos))
	}
}

func (ui *lineTurnUI) SupportsAttemptRecovery() bool {
	// Raw/piped streaming is machine output and cannot retract bytes. Human
	// terminals can keep them only with an explicit discarded-attempt boundary.
	return ui.settledOutput || ui.config.SchemaPath != "" ||
		(ui.stdoutTTY && (ui.interactive || ui.capabilities.rendersLineANSI()))
}

func (ui *lineTurnUI) ModelAttemptStarted(_, _ int) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.answerOpen && !ui.completed {
		// The request before this one answered in text. A coordinator
		// answers, waits for its agents and answers again: what the model
		// says next is another message, and starts on its own line as text
		// after a tool call does.
		ui.clearActivityLocked()
		defer ui.renderActivityLocked()
		ui.endAnswerLocked()
	}
	ui.attemptOutput = false
	if a := ui.activity; a != nil {
		a.retry = turnfmt.RetryStatus{}
	}
}

func (ui *lineTurnUI) ModelAttemptAborted(_, attempt int, _ error) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	ui.clearActivityLocked()
	// Commit the failed tail once, including images already emitted to the
	// terminal. flush resets the stream's offsets and image ownership.
	ui.flushBufferedMarkdown()
	if ui.attemptOutput && !ui.settledOutput && ui.config.SchemaPath == "" {
		if ui.contentPrinted && !ui.endsWithNewline {
			fmt.Fprintln(ui.writer)
			ui.endsWithNewline = true
		}
		ui.statusLineLocked(turnfmt.DiscardedAttemptLabel(attempt))
		ui.needsSeparator = true
	}
	ui.answerOpen = false
	if a := ui.activity; a != nil {
		a.bankThinking()
		a.state, a.toolName = turnfmt.StateWaiting, ""
		a.heldLabel, a.heldUntil = "", time.Time{}
	}
	ui.attemptOutput = false
	ui.renderActivityLocked()
}

func (ui *lineTurnUI) ModelRetry(event llm.RetryEvent) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed || ui.activity == nil {
		return
	}
	ui.activity.retry.Update(event)
	if event.Waiting {
		ui.activity.bankThinking()
		ui.activity.state, ui.activity.toolName = turnfmt.StateWaiting, ""
		ui.activity.heldLabel, ui.activity.heldUntil = "", time.Time{}
	}
	ui.renderActivityLocked()
}
