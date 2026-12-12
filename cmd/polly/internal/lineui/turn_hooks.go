package lineui

import (
	"context"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"io"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/sessions"
)

// Output errors participate in the turn outcome just like provider and save
// errors. All access is under the renderer lock; the first failure is enough.
type lineCheckedWriter struct {
	Writer io.Writer
	err    error
}

func (w *lineCheckedWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.Writer.Write(p)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	w.err = err
	return n, err
}

func checkedLineWriter(w io.Writer) *lineCheckedWriter {
	if previous, ok := w.(*lineCheckedWriter); ok {
		w = previous.Writer
	}
	return &lineCheckedWriter{Writer: w}
}

// FlushOutputError commits any interrupted rich tail without adding bytes to
// a raw partial answer. It must run before classifying the final outcome.
func (ui *LineTurnUI) FlushOutputError() error {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	ui.clearActivityLocked()
	if ui.Config.SchemaPath == "" {
		ui.flushBufferedMarkdown()
	}
	return ui.outputErrorLocked()
}

// outputErrorLocked reports a failure delivering the answer. Status rows and
// the settled summary on stderr are chrome, not the contract: a redirected or
// closed stderr must not turn a fully delivered stdout answer into exit 1.
func (ui *LineTurnUI) outputErrorLocked() error {
	if checked, ok := ui.Writer.(*lineCheckedWriter); ok {
		return checked.err
	}
	return nil
}

// The first prompt on resume projects stored todos even without a plan. Later
// prompts need only the mode; live progress uses the stderr activity channel.
func LinePlanPrompt(ctx context.Context, c *commands.ReplCommandContext, first bool) (string, error) {
	if c == nil || c.State == nil {
		return "> ", nil
	}
	state := c.State
	var p *sessions.Plan
	var err error
	if first {
		var todos []sessions.PlanTodo
		p, todos, err = engine.ReadChecklist(ctx, state)
		if err == nil && (len(todos) > 0 || p != nil && p.Mode == sessions.PlanAccepted) {
			err = c.ReplyLine(lineTodoStatus(p, todos) + " · /todo for checklist")
		}
	} else {
		p, err = engine.CurrentPlan(ctx, state)
	}
	if err != nil {
		return "", err
	}
	if p != nil && p.Mode == sessions.PlanDraft {
		if first {
			if err := c.ReplyLine(engine.PlanDraftNotice(p.Path)); err != nil {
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
	p := engine.ProjectChecklist(plan, todos)
	return "TODO " + p.Count + " · " + turnfmt.CleanActivityText(p.Current)
}

// Keep progress off stdout and out of interactive approval prompts.
func (ui *LineTurnUI) TodoProgress(p *sessions.Plan, todos []sessions.PlanTodo) {
	if !ui.Config.Quiet && (len(todos) > 0 || p != nil && p.Mode == sessions.PlanAccepted) {
		ui.AppendNotice(lineTodoStatus(p, todos))
	}
}

func (ui *LineTurnUI) SupportsAttemptRecovery() bool {
	// Raw/piped streaming is machine output and cannot retract bytes. Human
	// terminals can keep them only with an explicit discarded-attempt boundary.
	return ui.SettledOutput || ui.Config.SchemaPath != "" ||
		(ui.StdoutTTY && (ui.Interactive || ui.Capabilities.RendersLineANSI()))
}

func (ui *LineTurnUI) ModelAttemptStarted(_, _ int) {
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
	if a := ui.Activity; a != nil {
		a.retry = turnfmt.RetryStatus{}
	}
}

func (ui *LineTurnUI) ModelAttemptAborted(_, attempt int, _ error) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed {
		return
	}
	ui.clearActivityLocked()
	// Commit the failed tail once, including images already emitted to the
	// terminal. flush resets the stream's offsets and image ownership.
	ui.flushBufferedMarkdown()
	if ui.attemptOutput && !ui.SettledOutput && ui.Config.SchemaPath == "" {
		if ui.contentPrinted && !ui.endsWithNewline {
			fmt.Fprintln(ui.Writer)
			ui.endsWithNewline = true
		}
		ui.statusLineLocked(turnfmt.DiscardedAttemptLabel(attempt))
		ui.needsSeparator = true
	}
	ui.answerOpen = false
	if a := ui.Activity; a != nil {
		a.bankThinking()
		a.State, a.toolName = turnfmt.StateWaiting, ""
		a.heldLabel, a.heldUntil = "", time.Time{}
	}
	ui.attemptOutput = false
	ui.renderActivityLocked()
}

func (ui *LineTurnUI) ModelRetry(event llm.RetryEvent) {
	ui.toolMu.Lock()
	defer ui.toolMu.Unlock()
	if ui.completed || ui.Activity == nil {
		return
	}
	ui.Activity.retry.Update(event)
	if event.Waiting {
		ui.Activity.bankThinking()
		ui.Activity.State, ui.Activity.toolName = turnfmt.StateWaiting, ""
		ui.Activity.heldLabel, ui.Activity.heldUntil = "", time.Time{}
	}
	ui.renderActivityLocked()
}
