package tui

import (
	"context"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/commands"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/engine"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"

	"github.com/alexschlessinger/pollytool/sessions"
)

// Entry point for the managed TUI REPL runner.

// runManagedREPL runs the TUI starting on the session first opened, and owns
// every session the REPL opens from there, the first one included: all of
// them close when the loop exits, and a generated session that never ran a
// turn is discarded by that close. A workspace open lands through the same
// path a later /resume takes. A nil script is the interactive run on the
// user's terminal; a shot script plays that same TUI off-screen and writes the
// PNGs it asks for (see repl_headless.go).
func managedTurnRunner(config *appconfig.Config) turnRunner {
	return func(turnCtx context.Context, _ string, turnUI turnui.TurnUI) error {
		// The turn binds the session of the tab it started on: a tab shown
		// while this goroutine runs must not redirect its writes.
		tui, ok := turnUI.(*gotuiTurnUI)
		if !ok || tui.state == nil {
			return errors.New("turn started without a session")
		}
		if tui.turn.attach {
			return engine.FollowRemoteTurn(turnCtx, config, tui.state, turnUI)
		}
		// The exit code is a one-shot concern; the REPL already rendered
		// any warning.
		prepared, err := commands.ActivateComposerSkills(turnCtx, tui.state, tui.turn.userMessage.Clone())
		if err != nil {
			return err
		}
		tui.turn.userMessage = prepared
		tui.model.mu.Lock()
		if tui.model.turnID == tui.turnID {
			tui.model.currentTurn.userMessage = prepared.Clone()
		}
		tui.model.mu.Unlock()
		_, err = engine.ExecuteTurnWithUserMessage(turnCtx, config, tui.state, prepared, nil, nil, turnUI, tui.reuseUser)
		return err
	}
}

func RunManagedREPL(ctx context.Context, config *appconfig.Config, first OpenResult, opener *engine.SessionOpener, script *HeadlessRun) (retErr error) {
	repl := newManagedREPL(config, "-", 0, 0)
	repl.opener = opener
	repl.headless = script
	defer func() {
		retErr = errors.Join(retErr, repl.closeTabs())
	}()
	if first.WorkspaceEntry != nil {
		if err := repl.finishWorkspaceOpen(first); err != nil {
			return err
		}
	} else if err := repl.addTab(first.State); err != nil {
		return errors.Join(err, first.State.Close())
	}
	err := repl.Run(ctx, managedTurnRunner(config))
	if script == nil {
		return err
	}
	// A failed step ends the run too, so both failures surface here.
	return errors.Join(err, script.failure())
}

// newTabModelContext builds the screen model for a tab on state: the status
// row from the session's settings and the transcript from its history. It
// returns the session's name alongside. May run off the UI goroutine, before
// the tab is published.
func (r *managedREPL) newTabModelContext(ctx context.Context, state *engine.ConversationState) (string, *replModel, error) {
	return newTabModelContextWithConfig(ctx, r.config, state)
}

func newTabModelContextWithConfig(ctx context.Context, cfg *appconfig.Config, state *engine.ConversationState) (string, *replModel, error) {
	name, err := state.Session.GetName(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("read session name: %w", err)
	}
	history, err := sessions.HistorySnapshot(ctx, state.Session)
	if err != nil {
		return "", nil, fmt.Errorf("read session history: %w", err)
	}
	settings := &state.Settings
	m := newReplModel()
	// Off screen until shown; addTab shows a new tab at once.
	m.hidden = true
	m.status = newSessionStatus(settings, name, state.EffectiveTools().Count(), state.SkillCatalog.Count())
	m.status.spend = &state.Spend
	root := true
	if md, err := state.Session.GetMetadata(ctx); err == nil && md != nil {
		m.workspaceChanges = engine.LoadWorkspaceChanges(ctx, md, state.ArtifactStore)
		m.status.parentName = md.Parent
		m.status.description = md.Description
		m.status.title, m.status.titleSource = md.Title, md.TitleSource
		root = md.Parent == ""
	}
	m.quiet = cfg.Quiet
	if root {
		m.masthead = mastheadState{enabled: true, sandbox: engine.MastheadPosture(cfg, state)}
	}
	m.artifactStore = state.ArtifactStore
	m.hydrateHistory(history, name)
	plan, todos, err := engine.ReadChecklist(ctx, state)
	if err != nil {
		return "", nil, fmt.Errorf("restore checklist: %w", err)
	}
	m.setPlanProgress(plan, todos)
	if plan != nil && plan.Mode == sessions.PlanDraft {
		m.appendNoticeLine(engine.PlanDraftNotice(plan.Path))
	}
	if m.hasAgentRows() && state.SessionStore != nil {
		if summaries, err := state.SessionStore.ListSummaries(ctx); err == nil {
			m.hydrateAgentSessions(name, summaries)
		} else {
			m.appendNoticeLine("Agent sessions unavailable · " + err.Error())
		}
	}
	if state.Swarm != nil {
		if snapshot, err := state.Swarm.State(ctx); err == nil {
			m.hydrateSwarmAgents(snapshot)
		}
	}
	// Seed the meter without network traffic: the size the provider last
	// counted, else an estimate of what requests carry, against the budget
	// cached model metadata gives.
	used, counted := engine.LastCountedSize(history)
	if !counted {
		used = engine.EstimatedRequestSize(history, state.ViewTools())
	}
	m.status.seedContextUsage(used, !counted, state.CurrentBudget(settings))
	return name, m, nil
}
