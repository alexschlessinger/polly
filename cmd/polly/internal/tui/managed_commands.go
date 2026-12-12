package tui

import (
	"context"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"path/filepath"
	"slices"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/markdown"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
	ui "github.com/metaspartan/gotui/v5"
)

var _ commands.ManagedCommandUI = (*managedREPL)(nil)

func newManagedReplCommandContext(r *managedREPL) *commands.ReplCommandContext {
	cfg := &appconfig.Config{}
	if r.config != nil {
		cfg = r.config
	}
	return &commands.ReplCommandContext{
		Config:              cfg,
		Settings:            r.sessionSettings(),
		State:               r.state,
		Registry:            commands.DefaultReplCommands,
		Reply:               r.replyNotice,
		ResetConversation:   r.resetConversation,
		CompactConversation: r.submitCompactTurnLocked,
		StartTurn:           r.submitCommandTurnLocked,
		CopyResponse:        r.copyLastResponse,
		OpenPlanEditor:      r.openEditor,
		StorageWork:         r.startSandboxStorageWork,
		Managed:             r,
	}
}

func (r *managedREPL) replyNotice(line string) error {
	r.model.appendNoticeLine(line)
	return nil
}

func (r *managedREPL) ReplyMarkup(line string) {
	r.model.appendLine(line)
}

func (r *managedREPL) LastTurnSummary() string {
	return r.model.LastTurnSummary()
}

func (r *managedREPL) ClearTranscript() error {
	r.model.clearScreen()
	return nil
}

// Commands run on the event loop with the model lock held, so this
// mutates the model directly like reply/clearTranscript do.
func (r *managedREPL) SetContextName(name string) {
	r.model.SetContextName(name)
	if i := r.visibleTabIndex(); i >= 0 {
		r.tabs[i].name = name
	}
}

func (r *managedREPL) TitleChanged() {
	r.refreshSessionTitle(r.visibleTab().viewID(), r.model)
}

// Commands run on the event loop with the model lock held, which is why
// applyTheme does not render itself: the repaint rides this frame.
func (r *managedREPL) ThemeCommand(name string) []string {
	if name == "" {
		r.openThemePicker()
		return nil
	}
	return r.switchTheme(name)
}

func (r *managedREPL) resetConversation() error {
	if r.state == nil || r.state.Session == nil {
		return fmt.Errorf("no active session")
	}
	queued, err := r.model.materializeQueuedImagesForReset(r.state.Session.Context())
	if err != nil {
		r.model.discardQueuedInputs()
		return fmt.Errorf("preserve queued images: %w", err)
	}
	if err := r.state.Session.Clear(r.state.Session.Context()); err != nil {
		// A queued reset is a barrier. A Clear error means the history
		// was not cleared, so later prompts must not run against the old
		// history. Restore the snapshot only long enough to mark it not sent.
		r.model.queue = queued
		r.model.discardQueuedInputs()
		return err
	}
	r.state.PlanReview = ""
	plan, todos, err := engine.ReadChecklist(r.state.Session.Context(), r.state)
	if err != nil {
		return err
	}
	r.model.setPlanProgress(plan, todos)
	r.model.clearDisplay()
	r.model.clearRestoredDraft()
	r.model.lastOutcome = turnfmt.OutcomeNone
	r.model.lastIn = 0
	r.model.lastOut = 0
	r.model.lastEstimated = false
	r.model.lastCost = turnfmt.Cost{}
	r.model.settledDock = turnDockState{}
	// Keep the epoch moving so an inspector on a wiped item sees the change.
	r.model.displayCatalog = displayCatalog{epoch: r.model.displayCatalog.epoch + 1}
	// The conversation starts over; how its requests are sized
	// does not change.
	r.model.status.contextUsed, r.model.status.contextEstimated = 0, false
	r.model.lastElapsed = 0
	r.model.turnHasOutput = false
	r.model.outcomeLabeled = false
	if err := r.model.restoreQueuedImagesAfterReset(r.state.Session.Context(), queued); err != nil {
		r.model.discardQueuedInputs()
		return fmt.Errorf("restore queued images: %w", err)
	}
	return nil
}

func (r *managedREPL) AttachImage(path string) (string, error) {
	img, ok := markdown.ResolveLocalImage(path, "", r.model.imageBaseDir)
	if !ok {
		return "", fmt.Errorf("not a readable local image")
	}
	token := r.model.registerAttachment(img.Path, filepath.Base(img.Path))
	r.model.insertEditorText(token + " ")
	return token, nil
}

func (r *managedREPL) SettingsApplied(resized bool) {
	settings := r.sessionSettings()
	if settings == nil {
		return
	}
	r.model.setModelName(settings.Model)
	r.model.status.rememberModel(settings.Model)
	if resized {
		r.model.status.resizeContext(r.state.CurrentBudget(settings))
	}
}

func (r *managedREPL) PlanChanged(plan *sessions.Plan, todos []sessions.PlanTodo) {
	r.model.setPlanProgress(plan, todos)
}

func (r *managedREPL) ToggleWall() {
	r.wallRequested = true
}

func (r *managedREPL) OpenSwarm(section string) {
	target := tabViewTarget(r.visibleTab())
	target.kind = swarmViewKind
	target.item = section
	r.inspect(target)
}

func (r *managedREPL) runCommand(line string) (handled, quit bool) {
	if r.state.WorkspaceChangesPending() && !commands.StartupSafeCommand(line) {
		r.model.appendNoticeLine("Workspace initialization is still running")
		return true, false
	}
	handled, quit, err := commands.DefaultReplCommands.Dispatch(line, newManagedReplCommandContext(r))
	if err != nil {
		r.model.appendNoticeLine("Error: " + err.Error())
		return true, false
	}
	return handled, quit
}

func (r *managedREPL) submitCompactTurnLocked() error {
	return r.submitManagedTurnLocked(managedTurnInput{displayText: "/compact", compact: true})
}

func (r *managedREPL) copyLastResponse() error {
	screen := ui.DefaultBackend.Screen
	if screen == nil {
		return fmt.Errorf("no terminal screen")
	}
	var history []messages.ChatMessage
	var err error
	if tab := r.visibleTab(); tab != nil && tab.childView != nil {
		// Display-only agent tabs have no session lease. Read their saved
		// history without promoting the tab to an executable runtime.
		store, ok := tab.state.SessionStore.(sessions.ViewStore)
		if !ok {
			return fmt.Errorf("saved conversation is unavailable")
		}
		view, readErr := store.ReadView(r.state.SessionContext(), tab.viewTarget, "")
		if readErr != nil {
			return fmt.Errorf("read conversation: %w", readErr)
		}
		history = view.History
	} else {
		if r.state == nil || r.state.Session == nil {
			return fmt.Errorf("no active session")
		}
		history, err = sessions.HistorySnapshot(r.state.SessionContext(), r.state.Session)
		if err != nil {
			return fmt.Errorf("read conversation: %w", err)
		}
	}
	text, err := commands.LastCompletedResponse(history)
	if err != nil {
		return err
	}
	// HasClipboard is advisory: many OSC 52-capable terminals do not report
	// the capability. Let the terminal handle the write, including over SSH.
	screen.SetClipboard([]byte(text))
	return nil
}

func (r *managedREPL) PlanBusy() bool {
	if r.model.busy || r.opening != "" || r.quitting || len(r.spawnRequests) != 0 || len(r.model.queue) > 0 {
		return true
	}
	for _, tab := range r.tabs {
		if tab.turnDone != nil || tab.state != nil && (tab.state.PlanWork.Load() > 0 || tab.state.Swarm != nil && tab.state.Swarm.HasActive()) {
			return true
		}
	}
	return false
}

// submitCommandTurnLocked starts a turn a command composed on the visible
// tab, showing display as its prompt. Commands that start turns run only
// while the tab is idle. Caller holds r.model.mu, as commands do.
func (r *managedREPL) submitCommandTurnLocked(display string, msg messages.ChatMessage) error {
	return r.submitManagedTurnLocked(managedTurnInput{displayText: display, userMessage: msg})
}

// ReviewSandboxProposal shows the model's proposal in the sandbox setup
// dialog on this turn's tab and waits for the user's answer. It runs on the
// tool goroutine of the sandbox_propose call; closing the turn withdraws
// the dialog.
func (t *gotuiTurnUI) ReviewSandboxProposal(ctx context.Context, try *engine.SandboxTry) engine.SandboxReview {
	closed := func(why string) engine.SandboxReview {
		return engine.SandboxReview{Outcome: engine.SandboxReviewClosed, Why: why}
	}
	r := t.repl
	if r == nil {
		return closed("nothing on screen can show it")
	}
	reply := make(chan engine.SandboxReview, 1)
	shown := make(chan *sandboxTryDialog, 1)
	if !r.postUI(ctx, func() {
		t.model.mu.Lock()
		defer t.model.mu.Unlock()
		var d *sandboxTryDialog
		if ctx.Err() == nil && t.acceptingLocked() {
			d = r.openSandboxProposal(t.model, try, reply)
		}
		shown <- d
	}) {
		return closed("the turn ended")
	}
	var d *sandboxTryDialog
	select {
	case d = <-shown:
	case <-r.work.ctx.Done():
		return closed("polly is closing")
	}
	if d == nil {
		return closed("the turn ended")
	}
	select {
	case review := <-reply:
		return review
	case <-ctx.Done():
		select {
		case review := <-reply:
			return review
		default:
		}
		r.postUI(r.work.ctx, func() {
			t.model.mu.Lock()
			defer t.model.mu.Unlock()
			r.withdrawSandboxProposal(t.model, d)
		})
		return closed("the turn ended")
	}
}

// Runs outside the model lock and stays attached to the originating tab.
func (r *managedREPL) startSandboxStorageWork(label string, run func(context.Context) ([]string, error)) error {
	return r.startSessionBackgroundWork(label, run)
}

// startSessionBackgroundWork runs a session-scoped background task outside the
// model lock, attaches cancellation to both the session lease and REPL work
// shutdown, and posts result notices back to the originating tab.
func (r *managedREPL) startSessionBackgroundWork(label string, run func(context.Context) ([]string, error)) error {
	m, tab := r.model, r.visibleTab()
	parent := context.Background()
	if r.state != nil && r.state.Session != nil {
		parent = r.state.Session.Context()
	}
	if !r.backgroundPlanWork(r.state, func() {
		ctx, cancel := context.WithCancel(parent)
		stop := context.AfterFunc(r.work.ctx, cancel)
		defer cancel()
		defer stop()
		lines, err := run(ctx)
		r.postUI(r.work.ctx, func() {
			if tab != nil && !slices.Contains(r.tabs, tab) {
				return
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			if err != nil {
				m.appendErrorLine(label + ": " + err.Error())
				return
			}
			for _, line := range lines {
				m.appendNoticeLine(line)
			}
		})
	}) {
		return errors.New("workspace is closing")
	}
	m.appendNoticeLine(label + " started")
	return nil
}
