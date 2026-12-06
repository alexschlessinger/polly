package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
)

// ExecuteCompaction uses the normal cancellable turn UI but adds no user
// message, executes no tools, and never continues the agent's work. Only an
// accepted summary marker changes future context; the saved transcript stays.
func ExecuteCompaction(ctx context.Context, config *appconfig.Config, state *ConversationState, ui turnui.TurnUI) (finalErr error) {
	if state == nil || state.Session == nil || state.Agent == nil {
		return errors.New("no active session")
	}
	if err := state.WaitWorkspaceChanges(ctx); err != nil {
		return err
	}
	if config == nil {
		config = &appconfig.Config{}
	}
	t := &TurnExecution{Ctx: ctx, Config: config, State: state, Settings: &state.Settings, TurnUI: ui}
	ui.Start()
	defer ui.Stop()
	started := time.Now()
	defer func() {
		in, out, _ := t.Usage.Tokens()
		state.Spend.FinishTurn(t.Usage.Cost(), in+out > 0)
		ui.CompleteTurn(turnfmt.Completion{Err: finalErr, Elapsed: time.Since(started), ProgressSaved: finalErr == nil})
	}()
	history, err := sessions.HistorySnapshot(ctx, state.Session)
	if err != nil {
		return fmt.Errorf("read session history: %w", err)
	}
	beforePtr := (*messages.ChatMessage)(nil)
	if len(history) > 0 {
		beforePtr = &history[0]
	}
	history, warnings, err := composeSessionContracts(ctx, state, &state.Settings, history)
	if err != nil {
		return err
	}
	if state.Settings.SystemPrompt == "" {
		warnings = state.ChangedInstructionWarnings(warnings)
	}
	if len(history) > 0 && &history[0] != beforePtr {
		t.RequestMessagesOwned = true
	}
	for _, warning := range warnings {
		ui.AppendWarning(warning)
	}
	req, err := t.CompletionRequest(history)
	if err != nil {
		return err
	}
	response, runErr := state.Agent.Compact(ctx, req, &llm.AgentCallbacks{
		OnAdaptation: func(note llm.RequestAdaptation) {
			if note.Feature == llm.FeatureCompaction {
				ui.AppendNotice(note.Message)
			} else {
				ui.AppendWarning(note.Message)
			}
		},
		OnCompactionUsage: func(model string, usage llm.UsageUpdate) {
			t.Usage.Compacted(model, usage)
			t.PushUsage()
		},
	})
	if response != nil {
		t.Usage.Settle(response)
		// Normal turns show peak input excluding summary calls; here the
		// summary calls are the entire operation.
		for _, msg := range response.AllMessages {
			t.Usage.PeakIn = max(t.Usage.PeakIn, msg.GetInputTokens())
		}
		t.PushUsage()
	}
	if ctx.Err() != nil {
		runErr = context.Cause(ctx)
	}
	if response == nil {
		if runErr != nil {
			return runErr
		}
		return errors.New("compaction returned no result")
	}
	if !ui.TurnPersistenceAllowed() {
		runErr = errors.Join(runErr, errors.New("compaction turn detached; not saved"))
	}
	// Even a rejected summary was billed. Keep its usage on failure, but
	// never apply a marker after cancellation or a failed compaction.
	var marker *messages.Compaction
	summaryModel := ""
	var usage []messages.ChatMessage
	for _, msg := range response.AllMessages {
		if msg.IsUsageRecord() {
			usage = append(usage, msg)
			summaryModel = msg.UsageModel()
		}
		if c, ok := msg.Compaction(); ok && runErr == nil {
			marker = &c
		}
	}
	saved := false
	if marker != nil {
		// The live context fences this transaction against detachment. A
		// delayed covering marker must never land after newer conversation.
		if err := state.Session.AddMessages(ctx, response.AllMessages); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("save compaction to this session: %w", err))
		} else {
			saved = true
		}
	}
	if !saved && len(usage) > 0 {
		// Usage is context-invisible and remains safe to append after a
		// canceled or detached turn. Never retry the summary marker here.
		if err := state.Session.AddMessages(context.WithoutCancel(ctx), usage); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("save compaction usage: %w", err))
		}
	}
	if ctx.Err() != nil {
		runErr = errors.Join(runErr, context.Cause(ctx))
	}
	if runErr != nil {
		return runErr
	}
	if marker == nil {
		ui.AppendNotice("Nothing to compact · session context unchanged")
		return nil
	}
	stats := response.Projection
	budget := turnfmt.BudgetDetails{Window: stats.Window, Input: stats.Budget, Response: stats.MaxTokens, Learned: stats.Learned}
	state.RecordBudget(t.Settings, budget)
	ui.RecordContextUsage(stats.CountedTokens, !stats.Counted, budget)
	ui.AppendNotice(llm.CompactionNote(*marker, summaryModel) + " · saved to this session · original transcript retained")
	return nil
}
