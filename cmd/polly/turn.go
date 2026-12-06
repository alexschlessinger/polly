package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"os"
	"slices"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/sessions"
)

// turnExecution carries one turn's state through its phases: request
// preparation, the agent run, persistence, and output. Each phase is a method
// that reads on its own; executeTurnWithUserMessage sequences them.
type turnExecution struct {
	ctx         context.Context
	config      *appconfig.Config
	state       *conversationState
	settings    *appconfig.Settings
	schema      *llm.Schema
	turnUI      turnui.TurnUI
	plan        *sessions.Plan
	todoSession sessions.TodoSession
	todos       []sessions.PlanTodo // detached read at the start of this turn
	runAgent    *llm.Agent          // restricted draft surface, or the normal session agent

	userMsg   messages.ChatMessage
	reuseUser bool
	// reusingPersistedUser is set when the unchanged restored draft already
	// at the end of history stands in for userMsg, so nothing is persisted
	// for it again.
	reusingPersistedUser bool
	// persistAttempted records that the run's first projection reached the
	// user-message persistence hook, whether or not the write succeeded.
	persistAttempted bool
	inputPersisted   bool
	audit            *turnAudit

	// settledOutput is the non-interactive one-shot without --stream: every
	// answer block prints once, after the run, instead of streaming.
	settledOutput        bool
	stats                turnui.TurnToolStats
	usage                turnfmt.Usage
	agg                  *turnfmt.Aggregate
	requestMessagesOwned bool
	// wroteWorkspace records that a call in this turn may have changed the
	// workspace. The turn-end report costs a full snapshot, so a turn made
	// only of reads skips it; a tool that does not declare ReadsOnly counts
	// as a writer.
	wroteWorkspace atomic.Bool
}

// prepareRequest resolves the user message against the session and builds
// the provider-visible history, with the display and repository contracts
// applied for free-text turns. It returns the warnings raised while loading
// repository instructions, for the turn UI to show once it starts.
func (t *turnExecution) prepareRequest() ([]messages.ChatMessage, []string, error) {
	// An unchanged restored draft must reuse the representation already
	// persisted. If a prior storage failure left prepared bytes inline and
	// the store later recovers, rewriting only the restored candidate to an
	// artifact would make it look like a different user turn and persist a
	// duplicate.
	history, err := sessions.HistorySnapshot(t.ctx, t.state.session)
	if err != nil {
		return nil, nil, fmt.Errorf("read session history: %w", err)
	}
	t.reusingPersistedUser = t.reuseUser && historyEndsWithEquivalentUserMessage(history, t.userMsg)
	if t.audit != nil && t.reusingPersistedUser {
		t.audit.record.ReusedInput = true
		for i := len(history) - 1; i >= 0; i-- {
			if history[i].Role == messages.MessageRoleUser {
				t.audit.record.InputTurnID, _ = history[i].Metadata[messages.MetadataKeyTurnID].(string)
				break
			}
		}
	}
	if !t.reusingPersistedUser {
		t.userMsg, err = externalizeMessageImages(t.ctx, t.userMsg, t.state.artifactStore)
		if err != nil {
			return nil, nil, fmt.Errorf("persist input artifacts: %w", err)
		}
	}
	requestMessages, err := prepareSessionImageRequest(history, t.userMsg, t.reuseUser)
	if err != nil {
		return nil, nil, err
	}
	t.requestMessagesOwned = !t.reusingPersistedUser
	// Structured output is machine-facing: display guidance is irrelevant
	// there, "plain text only" could fight the schema on providers whose
	// structured output is prompt-based, and the context-mechanics guidance
	// (put findings in replies) is moot when the reply is a schema payload.
	var warnings []string
	if t.schema == nil {
		beforePtr := (*messages.ChatMessage)(nil)
		if len(requestMessages) > 0 {
			beforePtr = &requestMessages[0]
		}
		if requestMessages, warnings, err = t.applyContracts(requestMessages); err != nil {
			return nil, nil, err
		}
		if len(requestMessages) > 0 && &requestMessages[0] != beforePtr {
			t.requestMessagesOwned = true
		}
	}
	// The agent validates references after capability adaptation, before persisting input.
	return requestMessages, warnings, nil
}

// applyContracts composes the system contract for a free-text turn: display
// guidance, the coding contract and repository instructions when no custom
// system prompt replaces them, and session title guidance.
func (t *turnExecution) applyContracts(requestMessages []messages.ChatMessage) ([]messages.ChatMessage, []string, error) {
	msgs, warnings, err := composeSessionContractsOwned(t.ctx, t.state, t.settings, requestMessages, !t.reusingPersistedUser)
	if err != nil {
		return nil, nil, err
	}
	if t.settings.SystemPrompt == "" {
		warnings = t.state.changedInstructionWarnings(warnings)
	}
	return msgs, warnings, nil
}

// composeSessionContracts also serves the read-only context inspector. Warning
// delivery belongs to the turn, so opening the inspector cannot consume it.
func composeSessionContracts(ctx context.Context, state *conversationState, settings *appconfig.Settings, requestMessages []messages.ChatMessage) ([]messages.ChatMessage, []string, error) {
	return composeSessionContractsOwned(ctx, state, settings, requestMessages, false)
}

func composeSessionContractsOwned(ctx context.Context, state *conversationState, settings *appconfig.Settings, requestMessages []messages.ChatMessage, owned bool) ([]messages.ChatMessage, []string, error) {
	contract := sendTimeContracts(state.displayContract)
	if authorship := authorshipGuidance(settings); authorship != "" {
		contract = authorship + "\n\n" + contract
	}
	needTitle := sessionTitleGuidanceEnabled(state)
	needExtraDirs := settings.SystemPrompt == ""
	var md *sessions.Metadata
	var mdErr error
	if (needTitle || needExtraDirs) && state != nil && state.session != nil {
		md, mdErr = state.session.GetMetadata(ctx)
	}
	titleGuidance := ""
	if needTitle {
		if mdErr != nil {
			return nil, nil, fmt.Errorf("read session title: %w", mdErr)
		}
		titleGuidance = formatSessionTitleGuidance(md)
	}
	var warnings []string
	if needExtraDirs {
		var extraDirs []string
		if mdErr != nil {
			warnings = append(warnings, fmt.Sprintf("extra read-only paths not listed: %v", fmt.Errorf("read session metadata: %w", mdErr)))
		} else if md != nil {
			extraDirs = md.ExtraReadDirs
		}
		var instructions string
		var instructionWarnings []string
		profileReads, profileWrites := state.sandboxProfile.GrantedPaths()
		instructions, instructionWarnings = loadRepositoryInstructions(state.toolRegistry, slices.Concat(extraDirs, profileReads), profileWrites)
		warnings = append(warnings, instructionWarnings...)
		contract = codingContract + "\n\n" + contract + "\n\n" + instructions
		if state.toolRegistry != nil {
			if _, _, allowed := state.toolRegistry.GetIfAllowed("swarm_help"); allowed {
				contract += "\n\n" + swarmHelpContract
			}
		}
	}
	if titleGuidance != "" {
		contract += "\n\n" + titleGuidance
	}
	return applyDisplayContractOwned(requestMessages, contract, owned), warnings, nil
}

// completionRequest resolves the session's request settings, model capacity,
// pricing, and cache identity for either a normal turn or manual compaction.
func (t *turnExecution) completionRequest(history []messages.ChatMessage) (*llm.CompletionRequest, error) {
	registry, catalog := t.state.effectiveTools(), t.state.skillCatalog
	if t.runAgent != nil {
		registry = t.runAgent.ToolRegistry()
	}
	if t.drafting() {
		catalog = nil
	}
	history = applyDisplayContractOwned(history, t.planContract(), t.requestMessagesOwned)
	req := createCompletionRequest(t.config, t.settings, history, registry, catalog, t.schema)
	req.ImmutableHistory = true
	window := 0
	if info, host, ok := t.state.ModelInfoFor(t.ctx, t.settings.Model, t.settings.ModelHost); ok {
		window = info.EffectiveCapabilities(host).ContextWindow()
		t.usage.Rates = turnfmt.ModelRatesFor(info, host)
	}
	t.usage.CompactRates = t.usage.Rates
	if model := t.settings.CompactModel; model != "" && model != t.settings.Model {
		t.usage.CompactRates = turnfmt.Rates{}
		if info, host, ok := t.state.ModelInfoFor(t.ctx, model, ""); ok {
			t.usage.CompactRates = turnfmt.ModelRatesFor(info, host)
		}
	}
	// The agent clamps the limit to each model's window and reports the
	// budget it applied with each request.
	req.MaxContextTokens = t.settings.ContextLimit(window)
	var err error
	req.CacheSessionID, err = t.state.session.CacheSessionID(t.ctx)
	if err != nil {
		return nil, fmt.Errorf("read session cache identity: %w", err)
	}
	return req, nil
}

// persistUser is the run's first-projection hook. The user message is
// persisted once the projection shows the request can be sent, before any
// provider tokens are spent. Earlier would make a deterministic projection
// failure permanent for exact retries of a persisted-then-unsendable message;
// later would lose the input when the call fails. A broken session store
// (disk full, lost lease) therefore fails the turn before the call, whose
// result could not be saved either.
func (t *turnExecution) persistUser(llm.ProjectionStats) error {
	t.persistAttempted = true
	t.turnUI.UserMessagePersistenceStarted()
	err := persistUserMessageForTurn(t.ctx, t.state.session, t.userMsg, t.reuseUser)
	t.turnUI.UserMessagePersistenceFinished(err == nil)
	if err != nil {
		return fmt.Errorf("failed to persist user message: %w", err)
	}
	t.inputPersisted = true
	return nil
}

// callbacks wires the agent run to the turn UI, tool statistics, and usage
// bookkeeping.
func (t *turnExecution) callbacks() *llm.AgentCallbacks {
	turnUI, config := t.turnUI, t.config
	// trimLeadingNL strips leading newlines from the next content burst.
	// Armed only after a reasoning event fires — models with thinking enabled
	// commonly emit a leading "\n\n" to visually separate the (hidden)
	// reasoning from the reply. We strip only \n/\r so leading spaces/tabs
	// (e.g. code-block indentation) are preserved.
	trimLeadingNL := false
	callbacks := &llm.AgentCallbacks{
		OnModelAttempt: func(event llm.ModelAttemptEvent) {
			t.audit.modelAttempt(event)
			if event.Purpose == "conversation" {
				if event.Finished {
					t.agg.ParentEndAttempt()
				} else {
					t.agg.ParentBeginAttempt()
				}
			}
		},
		OnModelRequest: func(iteration, attempt int) {
			trimLeadingNL = false
			t.usage.BeginAttempt()
			t.agg.ParentBeginAttempt()
			if ui, ok := turnUI.(turnui.AttemptTurnUI); ok {
				ui.ModelAttemptStarted(iteration, attempt)
			}
			t.pushUsage()
		},
		OnRetry: func(event llm.RetryEvent) {
			t.audit.retry(event)
			if event.Waiting {
				t.agg.ParentGeneratingPause()
			} else if !event.Canceled && event.WaitError == nil {
				t.agg.ParentResumeAttempt()
			}
			// HTTP retry notifications may arrive on a provider goroutine.
			// They touch only the UI's locked status, never usage bookkeeping.
			if ui, ok := turnUI.(turnui.RetryStatusUI); ok {
				ui.ModelRetry(event)
			}
		},
		OnAdaptation: func(note llm.RequestAdaptation) {
			// Compaction is routine; its failures, and every other
			// adaptation, are warnings.
			if note.Feature == llm.FeatureCompaction {
				turnUI.AppendNotice(note.Message)
				return
			}
			turnUI.AppendWarning(note.Message)
		},
		OnReasoning: func(content string) {
			trimLeadingNL = true
			if content != "" {
				t.agg.ParentGeneratingStart()
			}
			turnUI.ShowThinking(content)
			t.usage.Streamed(content)
			t.pushUsage()
		},
		OnCommentary: func(text messages.AssistantText, _ bool) {
			turnUI.ThinkingEnded()
			if text.Text != "" {
				t.agg.ParentGeneratingStart()
			}
			t.usage.Streamed(text.Text)
			t.pushUsage()
		},
		OnContent: func(content string) {
			turnUI.ThinkingEnded()
			if content != "" {
				t.agg.ParentGeneratingStart()
			}
			t.usage.Streamed(content)
			t.pushUsage()
			if config.SchemaPath != "" {
				return
			}
			if t.settledOutput {
				if content != "" {
					turnui.NotifyAssistantWriting(turnUI)
				}
				return
			}
			if trimLeadingNL {
				content = turnui.TrimLeadingResponseNewlines(content)
				if content == "" {
					return
				}
				trimLeadingNL = false
			}
			turnUI.AppendAssistantText(content)
		},
		OnToolStart: func(calls []messages.ChatMessageToolCall) {
			t.agg.ParentEndAttempt()
			turnUI.AppendToolStart(calls)
		},
		// A spawned child's approvals come back through this turn's UI.
		BeforeToolExecute: func(ctx context.Context, call messages.ChatMessageToolCall, _ map[string]any) context.Context {
			// A denied or spoofed planning call (even one named bash) must
			// not trigger a workspace snapshot via the session's full registry.
			if call.Name == todoToolName && t.todoSession != nil {
				// Never attach the todo capability to a worker launch or any
				// other call that can propagate its context beyond this turn.
				ctx = context.WithValue(ctx, todoTurnKey{}, t)
			} else if !t.drafting() {
				t.noteWorkspaceWriter(call.Name)
			}
			ctx = t.bindAcceptedPlanRead(ctx, call)
			return withToolCall(withTurnAggregate(withParentTurnUI(ctx, turnUI), t.agg), call)
		},
		ApproveToolCalls: func(ctx context.Context, calls []messages.ChatMessageToolCall) ([]bool, error) {
			return turnui.ApproveToolCalls(ctx, turnUI, "", calls), ctx.Err()
		},
		OnToolEnd: func(tc messages.ChatMessageToolCall, result string, duration time.Duration, err error) {
			t.stats.Record(tc.Name, err)
			turnUI.AppendToolEnd(tc, result, duration, err)
		},
		OnToolResult: func(tc messages.ChatMessageToolCall, result messages.ChatMessage) {
			turnUI.AppendToolResult(tc, result)
			if images := turnui.InspectionTranscriptImages(result, t.state.artifactStore); len(images) > 0 {
				turnUI.AppendToolMedia(tc, images)
			}
		},
		OnError:            func(err error) { t.agg.ParentEndAttempt() },
		BeforeFirstRequest: t.persistUser,
		OnRequestProjection: func(_ int, stats llm.ProjectionStats) {
			t.usage.Project(stats)
			t.state.recordBudget(t.settings, t.usage.Budget)
			turnUI.RecordContextUsage(t.usage.Used, t.usage.Estimated, t.usage.Budget)
			t.pushUsage()
		},
		OnUsageProgress: func(usage llm.UsageUpdate) {
			t.usage.Progress(usage)
			t.pushUsage()
		},
		OnCompactionUsage: func(model string, usage llm.UsageUpdate) {
			t.usage.Compacted(model, usage)
			t.pushUsage()
		},
		OnIterationUsage: func(_ int, in, out int) {
			turnUI.ThinkingEnded()
			t.agg.ParentEndAttempt()
			t.usage.Record(in, out)
			t.pushUsage()
			// Without a reported input, the request's own size stands.
			if in > 0 {
				turnUI.RecordContextUsage(t.usage.Used, false, t.usage.Budget)
			}
		},
	}
	if ui, ok := turnUI.(turnui.AttemptTurnUI); ok && ui.SupportsAttemptRecovery() {
		callbacks.OnAttemptAborted = func(iteration, attempt int, err error) {
			t.agg.ParentEndAttempt()
			t.usage.AbortAttempt()
			trimLeadingNL = false
			ui.ModelAttemptAborted(iteration, attempt, err)
			t.pushUsage()
		}
	}
	return callbacks
}

// pushUsage shows the turn's tokens and, when it can be known, its cost.
func (t *turnExecution) pushUsage() {
	in, out, estimated := t.usage.Tokens()
	cost := t.usage.Cost()
	totIn, totOut, genOut, inEst, outEst := t.usage.TotalTokens()
	t.agg.SetParent(totIn, totOut, genOut, inEst, outEst, cost)
	t.turnUI.RecordTurnTokens(in, out, estimated)
	if cost.Known {
		t.turnUI.RecordTurnCost(cost.USD, cost.Estimated)
		t.state.spend.ObserveTurn(cost)
	}
}

// recordUsage reports the finished run's token usage and cost to the turn UI
// and returns them for the meta trailer. The trailer retains peak input usage
// and total output usage; context usage needs no final reconciliation, since
// each projection and measured iteration already reported the current value.
func (t *turnExecution) recordUsage(resp *llm.AgentResponse) (in, out int, cost turnfmt.Cost) {
	if resp == nil {
		return 0, 0, turnfmt.Cost{}
	}
	t.usage.Settle(resp)
	t.pushUsage()
	in, out, _ = t.usage.Tokens()
	return in, out, t.usage.Cost()
}

// settlePersistence persists everything the run generated, completed or not,
// and returns the turn's error with the persistence outcome folded in.
// Executed tool calls already changed the world; dropping their record would
// leave the session blind to work that actually happened and make a retry
// redo it. Run guarantees AllMessages ends at a provider-valid boundary (an
// aborted tool batch is completed with interrupted stubs), so a partial turn
// replays cleanly. The detached context keeps a canceled turn's save from
// being canceled along with it; the persistence gate stops a detached turn
// from appending after newer turns already have.
func (t *turnExecution) settlePersistence(resp *llm.AgentResponse, runErr error) error {
	hasProgress := resp != nil && (len(resp.AllMessages) > 0 || turnfmt.RetryPauseError(runErr))
	if (!hasProgress && (t.audit == nil || !t.inputPersisted)) || !t.turnUI.TurnPersistenceAllowed() {
		return runErr
	}
	perr := t.persistTurn(context.WithoutCancel(t.ctx), resp, runErr)
	switch {
	case perr != nil:
		return errors.Join(runErr, perr)
	case runErr != nil && hasProgress:
		// Both facts matter downstream: the turn failed, and the work it
		// completed is durable. UIs label the outcome accordingly.
		return &turnui.TurnProgressSavedError{Cause: runErr}
	}
	return runErr
}

func (t *turnExecution) persistTurn(ctx context.Context, resp *llm.AgentResponse, runErr error) error {
	var audit *messages.TurnAudit
	if t.audit != nil && t.inputPersisted {
		record := t.audit.finish(t.ctx, runErr)
		audit = &record
	}
	if err := persistActiveSkills(ctx, t.state.session, t.state.skillRuntime, t.state.skillSources); err != nil {
		return fmt.Errorf("failed to persist active skills: %w", err)
	}
	// Persist the whole turn (assistant message per iteration + every tool
	// result) with a single write instead of one rewrite per message. A
	// failed turn additionally records why it ended, so hydration can settle
	// it instead of rendering an abandoned turn.
	var durable []messages.ChatMessage
	if resp != nil {
		durable = durableTurnMessages(resp.AllMessages[resp.PersistedMessages:])
	}
	interrupted := runErr != nil && resp != nil && (len(resp.AllMessages) > 0 || turnfmt.RetryPauseError(runErr))
	if interrupted {
		durable = append(durable, interruptedTurnMarker(runErr))
	}
	if audit != nil {
		if !interrupted {
			durable = append(durable, messages.ChatMessage{Role: messages.MessageRoleInternal, Metadata: make(map[string]any)})
		}
		durable[len(durable)-1].Metadata[messages.MetadataKeyTurnAudit] = *audit
	}
	if err := t.appendTurnMessages(ctx, durable); err != nil {
		return fmt.Errorf("failed to persist turn: %w", err)
	}
	return nil
}

func (t *turnExecution) appendTurnMessages(ctx context.Context, durable []messages.ChatMessage) error {
	// Read before the final UI gate: detachment during this read is caught
	// by the gate, and a newer turn's append after the read is caught by the
	// transaction's sequence fence. No UI mutex is held while storage waits.
	if session, ok := t.state.session.(sessions.CoordinationSession); ok {
		state, err := session.ReadCoordination(ctx)
		if err != nil {
			return err
		}
		sequence := state.Sequence
		if !t.turnUI.TurnPersistenceAllowed() {
			return errors.New("turn detached; not saved")
		}
		return session.UpdateCoordination(ctx, func(state *sessions.CoordinationState) error {
			state.ExpectedSequence = &sequence
			state.Append = durable
			return nil
		})
	}
	// Plain Session implementations have no atomic sequence capability.
	if !t.turnUI.TurnPersistenceAllowed() {
		return errors.New("turn detached; not saved")
	}
	return t.state.session.AddMessages(ctx, durable)
}

// truncationCause says why a reply stopped at its output limit: applied, as
// the agent held it, or the limit set, configured.
func truncationCause(applied, configured int) string {
	switch {
	case applied <= 0:
		return "(hit the provider's default output limit; set --maxtokens to raise it)"
	case configured <= 0 || applied < configured:
		return fmt.Sprintf("(hit the %d-token output limit the model or its context window allows)", applied)
	}
	return fmt.Sprintf("(hit %d token limit, use --maxtokens to increase)", applied)
}

// finishOutput is the success tail: everything downstream of a completed
// agent run, from projection and truncation warnings to the final output.
func (t *turnExecution) finishOutput(resp *llm.AgentResponse) error {
	if resp == nil {
		return fmt.Errorf("agent returned no response")
	}
	if resp.Message != nil && resp.Message.StopReason == messages.StopReasonMaxTokens {
		t.turnUI.AppendWarning("response truncated " + truncationCause(resp.Projection.MaxTokens, t.settings.MaxTokens))
	}
	if t.config.SchemaPath != "" {
		turnui.PauseTurnActivity(t.turnUI)
		var content string
		if resp.Message != nil {
			content = resp.Message.Content
		}
		return turnui.OutputStructured(content, t.schema)
	}
	if t.settledOutput {
		if text := answerText(resp); text != "" {
			t.turnUI.AppendAssistantText(text)
		}
	}
	t.turnUI.FinishTextTurn()
	return nil
}

// executeTurn runs one turn on a prompt (plus --file inputs) and returns the
// process exit code the turn's outcome maps to (0 end_turn, 2 max_tokens,
// 3 max_iterations, 1 hard error) alongside any error. Only the one-shot
// path acts on the code; the REPLs ignore it and consume just the error.
func executeTurn(ctx context.Context, config *appconfig.Config, state *conversationState, prompt string, schema *llm.Schema, inputReader *bufio.Reader, turnUI turnui.TurnUI) (int, error) {
	userMsg, err := buildMessageWithFiles(prompt, config.Files)
	if err != nil {
		return 1, fmt.Errorf("error processing files: %w", err)
	}
	return executeTurnWithUserMessage(ctx, config, state, userMsg, schema, inputReader, turnUI, false)
}

// executeTurnWithUserMessage is the shared turn body behind a caller-built
// user message. The one-shot and fallback paths build theirs from --file;
// the managed REPL builds a multimodal message from composer attachments.
// reuseUser avoids persisting the same user message twice when an unchanged
// restored draft is resubmitted: only an equivalent user message with no
// accepted assistant/tool progress after it is reused. Accounting and audit
// suffixes remain intact; missing, changed, or answered input persists normally.
// The phases live on turnExecution; this sequences them and owns the turn UI's
// lifecycle.
func executeTurnWithUserMessage(ctx context.Context, config *appconfig.Config, state *conversationState, userMsg messages.ChatMessage, schema *llm.Schema, inputReader *bufio.Reader, turnUI turnui.TurnUI, reuseUser bool) (exitCode int, finalErr error) {
	if state.remote != nil {
		return runRemoteTurn(ctx, config, state, userMsg, schema, turnUI)
	}
	if err := state.waitWorkspaceChanges(ctx); err != nil {
		return 1, err
	}
	defer state.sandboxInit.finish()
	initRun := state.sandboxInit != nil && state.sandboxInit.active() == nil
	if initRun {
		ctx = llm.WithIterationLimit(ctx, sandboxInitIterations)
	}
	settings := state.settings.Clone()
	t := &turnExecution{ctx: ctx, config: config, state: state, settings: &settings, schema: schema, userMsg: userMsg, reuseUser: reuseUser}
	closePlan, err := t.bindPlan()
	if err != nil {
		return 1, err
	}
	defer closePlan()
	if !t.drafting() && state.resumeExecution != nil {
		return 1, errors.New("execution tools are unavailable; reopen the session or use /plan continue for an accepted plan")
	}
	t.audit = newTurnAudit()
	t.userMsg = t.audit.input(t.userMsg)
	requestMessages, instructionWarnings, err := t.prepareRequest()
	if err != nil {
		return 1, err
	}

	if turnUI == nil {
		turnUI = turnui.Noop{}
	}
	t.agg = turnfmt.NewAggregate()
	t.turnUI = turnUI
	turnui.SetTurnModel(turnUI, t.settings.Model, appconfig.TurnModelSpeed(config, state.settingSession(), t.settings))
	turnui.SetTurnAggregate(turnUI, t.agg)
	turnUI.Start()
	defer turnUI.Stop()
	state.setTurnUI(turnUI)
	defer state.setTurnUI(nil)
	state.setTurnAggregate(t.agg)
	defer state.setTurnAggregate(nil)
	activityStart := time.Now()
	completed := false
	var cache turnfmt.CacheUsage
	complete := func(reason messages.StopReason, err error) {
		if !completed {
			completed = true
			t.agg.Finish()
			turnUI.CompleteTurn(turnfmt.Completion{Reason: reason, Err: err, Elapsed: time.Since(activityStart), ProgressSaved: err == nil || turnui.TurnProgressSaved(err), Cache: cache})
		}
	}
	defer func() {
		if !completed {
			if outputErr := turnui.FlushTurnOutputError(turnUI); outputErr != nil {
				finalErr, exitCode = errors.Join(finalErr, outputErr), 1
			}
			complete(messages.StopReasonError, finalErr)
		}
	}()
	for _, warning := range instructionWarnings {
		turnUI.AppendWarning(warning)
	}

	req, err := t.completionRequest(requestMessages)
	if err != nil {
		return 1, err
	}

	// The sandbox probe started with the open and has normally long
	// finished. A backend that cannot start fails the turn here, before the
	// first request and before the user message persists, rather than as
	// silent tool refusals later.
	if err := state.sandboxProbe.wait(ctx); err != nil {
		return 1, err
	}

	turnStart := time.Now()
	t.settledOutput = turnui.ConfigureSettledOutput(turnUI, config.Stream)
	callbacks := t.callbacks()
	defer func() {
		in, out, _ := t.usage.Tokens()
		state.spend.FinishTurn(t.usage.Cost(), in+out > 0)
	}()
	var resp *llm.AgentResponse
	if t.todoSession != nil && t.plan != nil && t.plan.Mode == sessions.PlanAccepted {
		t.showTodoProgress(t.plan, t.todos)
	}
	useSwarm := state.swarm != nil && !t.drafting()
	if useSwarm {
		// The runtime owns the parent turn's lifecycle; the host still owns
		// persistence and output and reports their verdict below.
		updateSwarmDefaults(state, req, *t.settings)
		resp, err = state.swarm.RunParent(ctx, t.runAgent, req, callbacks, turnUI.TurnPersistenceAllowed)
	} else {
		resp, err = t.runAgent.Run(ctx, req, callbacks)
	}
	if initRun && errors.Is(err, llm.ErrMaxIterations) {
		err = fmt.Errorf("/sandbox-init reached its iteration limit (at most %d model calls); setup is incomplete. Saved settings are retained; build/test verification or AGENTS.md instructions may still be unfinished: %w", sandboxInitIterations, err)
	}
	if ctx.Err() != nil {
		// Cancellation outranks whatever error the aborted run surfaced, but
		// the turn still flows through persistence below: tools that completed
		// changed the world whether or not the user hit cancel.
		err = context.Cause(ctx)
	}
	if err != nil && !t.persistAttempted && !t.reusingPersistedUser {
		// The run stopped before its first projection cleared the request.
		err = fmt.Errorf("prompt was not added to the conversation: %w", err)
	}
	if resp != nil {
		for _, msg := range resp.AllMessages {
			cache.Add(msg)
		}
	}
	// One report per turn, and only when a call could have changed the
	// workspace: a snapshot costs the whole working tree, and a read-only
	// turn cannot have moved it.
	if t.wroteWorkspace.Load() {
		t.refreshWorkspaceChanges()
	}
	in, out, cost := t.recordUsage(resp)

	// Folding every later stage's error into runErr means the trailer and
	// exit code below always describe the turn's final state, whichever
	// stage failed.
	runErr := t.settlePersistence(resp, err)
	if runErr == nil {
		runErr = t.finishOutput(resp)
	}
	if runErr != nil && t.settledOutput && config.SchemaPath == "" {
		name, _ := state.session.GetName(context.WithoutCancel(ctx))
		turnUI.AppendAssistantText(settledAnswer(resp, runErr, name))
		turnUI.FinishTextTurn()
	}

	// The flush delivers every buffered answer byte; CompleteTurn only writes
	// chrome to stderr afterwards, so the sticky stdout error is final here.
	if outputErr := turnui.FlushTurnOutputError(turnUI); outputErr != nil {
		runErr = errors.Join(runErr, outputErr)
	}
	if useSwarm {
		state.swarm.ParentTurnSettled(runErr)
	}
	stopReason, code := turnui.ClassifyOutcome(resp, runErr)
	complete(stopReason, runErr)
	if config.Metadata {
		aggSnap := t.agg.Snapshot()
		metaIn, metaOut, metaCost := in, out, cost
		if aggSnap.In > 0 || aggSnap.Out > 0 || aggSnap.Cost.Known {
			metaIn, metaOut, metaCost = aggSnap.In, aggSnap.Out, aggSnap.Cost
		}
		turnui.WriteMetadata(os.Stderr, turnui.BuildMetadata(stopReason, resp, runErr, t.settings.Model, &t.stats, metaIn, metaOut, metaCost, aggSnap.Throughput, time.Since(turnStart).Milliseconds()))
	}
	return code, runErr
}

// turnContext parents a turn on its session's lease context, so losing the
// lease cancels the turn with its typed cause, and bridges the run context
// in for signals. Cancel reports context.Canceled, the user-cancel cause the
// turn UI labels as canceled.
func turnContext(ctx context.Context, state *conversationState) (context.Context, context.CancelFunc) {
	turnCtx, cancel := turnContextWithCause(ctx, state)
	return turnCtx, func() { cancel(context.Canceled) }
}

func turnContextWithCause(ctx context.Context, state *conversationState) (context.Context, context.CancelCauseFunc) {
	parent := ctx
	if state != nil && state.session != nil {
		parent = state.session.Context()
	}
	turnCtx, cancel := context.WithCancelCause(parent)
	stop := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	return turnCtx, func(cause error) {
		stop()
		cancel(cause)
	}
}
