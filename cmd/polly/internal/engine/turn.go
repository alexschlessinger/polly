package engine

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
type TurnExecution struct {
	Ctx         context.Context
	Config      *appconfig.Config
	State       *ConversationState
	Settings    *appconfig.Settings
	Schema      *llm.Schema
	TurnUI      turnui.TurnUI
	Plan        *sessions.Plan
	todoSession sessions.TodoSession
	Todos       []sessions.PlanTodo // detached read at the start of this turn
	RunAgent    *llm.Agent          // restricted draft surface, or the normal session agent

	UserMsg   messages.ChatMessage
	ReuseUser bool
	// reusingPersistedUser is set when the unchanged restored draft already
	// at the end of history stands in for userMsg, so nothing is persisted
	// for it again.
	reusingPersistedUser bool
	// persistAttempted records that the run's first projection reached the
	// user-message persistence hook, whether or not the write succeeded.
	PersistAttempted bool
	InputPersisted   bool
	Audit            *turnAudit

	// settledOutput is the non-interactive one-shot without --stream: every
	// answer block prints once, after the run, instead of streaming.
	SettledOutput        bool
	stats                turnui.TurnToolStats
	Usage                turnfmt.Usage
	Agg                  *turnfmt.Aggregate
	RequestMessagesOwned bool
	// wroteWorkspace records that a call in this turn may have changed the
	// workspace. The turn-end report costs a full snapshot, so a turn made
	// only of reads skips it; a tool that does not declare ReadsOnly counts
	// as a writer.
	WroteWorkspace atomic.Bool
}

// prepareRequest resolves the user message against the session and builds
// the provider-visible history, with the display and repository contracts
// applied for free-text turns. It returns the warnings raised while loading
// repository instructions, for the turn UI to show once it starts.
func (t *TurnExecution) PrepareRequest() ([]messages.ChatMessage, []string, error) {
	// An unchanged restored draft must reuse the representation already
	// persisted. If a prior storage failure left prepared bytes inline and
	// the store later recovers, rewriting only the restored candidate to an
	// artifact would make it look like a different user turn and persist a
	// duplicate.
	history, err := sessions.HistorySnapshot(t.Ctx, t.State.Session)
	if err != nil {
		return nil, nil, fmt.Errorf("read session history: %w", err)
	}
	t.reusingPersistedUser = t.ReuseUser && HistoryEndsWithEquivalentUserMessage(history, t.UserMsg)
	if t.Audit != nil && t.reusingPersistedUser {
		t.Audit.record.ReusedInput = true
		for i := len(history) - 1; i >= 0; i-- {
			if history[i].Role == messages.MessageRoleUser {
				t.Audit.record.InputTurnID, _ = history[i].Metadata[messages.MetadataKeyTurnID].(string)
				break
			}
		}
	}
	if !t.reusingPersistedUser {
		t.UserMsg, err = ExternalizeMessageImages(t.Ctx, t.UserMsg, t.State.ArtifactStore)
		if err != nil {
			return nil, nil, fmt.Errorf("persist input artifacts: %w", err)
		}
	}
	requestMessages, err := PrepareSessionImageRequest(history, t.UserMsg, t.ReuseUser)
	if err != nil {
		return nil, nil, err
	}
	t.RequestMessagesOwned = !t.reusingPersistedUser
	// Structured output is machine-facing: display guidance is irrelevant
	// there, "plain text only" could fight the schema on providers whose
	// structured output is prompt-based, and the context-mechanics guidance
	// (put findings in replies) is moot when the reply is a schema payload.
	var warnings []string
	if t.Schema == nil {
		beforePtr := (*messages.ChatMessage)(nil)
		if len(requestMessages) > 0 {
			beforePtr = &requestMessages[0]
		}
		if requestMessages, warnings, err = t.applyContracts(requestMessages); err != nil {
			return nil, nil, err
		}
		if len(requestMessages) > 0 && &requestMessages[0] != beforePtr {
			t.RequestMessagesOwned = true
		}
	}
	// The agent validates references after capability adaptation, before persisting input.
	return requestMessages, warnings, nil
}

// applyContracts composes the system contract for a free-text turn: display
// guidance, the coding contract and repository instructions when no custom
// system prompt replaces them, and session title guidance.
func (t *TurnExecution) applyContracts(requestMessages []messages.ChatMessage) ([]messages.ChatMessage, []string, error) {
	msgs, warnings, err := composeSessionContractsOwned(t.Ctx, t.State, t.Settings, requestMessages, !t.reusingPersistedUser)
	if err != nil {
		return nil, nil, err
	}
	if t.Settings.SystemPrompt == "" {
		warnings = t.State.ChangedInstructionWarnings(warnings)
	}
	return msgs, warnings, nil
}

// composeSessionContracts also serves the read-only context inspector. Warning
// delivery belongs to the turn, so opening the inspector cannot consume it.
func ComposeSessionContracts(ctx context.Context, state *ConversationState, settings *appconfig.Settings, requestMessages []messages.ChatMessage) ([]messages.ChatMessage, []string, error) {
	return composeSessionContractsOwned(ctx, state, settings, requestMessages, false)
}

func composeSessionContractsOwned(ctx context.Context, state *ConversationState, settings *appconfig.Settings, requestMessages []messages.ChatMessage, owned bool) ([]messages.ChatMessage, []string, error) {
	contract := SendTimeContracts(state.DisplayContract)
	if authorship := AuthorshipGuidance(settings); authorship != "" {
		contract = authorship + "\n\n" + contract
	}
	needTitle := sessionTitleGuidanceEnabled(state)
	needExtraDirs := settings.SystemPrompt == ""
	var md *sessions.Metadata
	var mdErr error
	if (needTitle || needExtraDirs) && state != nil && state.Session != nil {
		md, mdErr = state.Session.GetMetadata(ctx)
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
		profileReads, profileWrites := state.SandboxProfile.GrantedPaths()
		instructions, instructionWarnings = LoadRepositoryInstructions(state.ToolRegistry, slices.Concat(extraDirs, profileReads), profileWrites)
		warnings = append(warnings, instructionWarnings...)
		contract = CodingContract + "\n\n" + contract + "\n\n" + instructions
		if state.ToolRegistry != nil {
			if _, _, allowed := state.ToolRegistry.GetIfAllowed("swarm_help"); allowed {
				contract += "\n\n" + SwarmHelpContract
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
func (t *TurnExecution) CompletionRequest(history []messages.ChatMessage) (*llm.CompletionRequest, error) {
	registry, catalog := t.State.EffectiveTools(), t.State.SkillCatalog
	if t.RunAgent != nil {
		registry = t.RunAgent.ToolRegistry()
	}
	if t.drafting() {
		catalog = nil
	}
	history = applyDisplayContractOwned(history, t.PlanContract(), t.RequestMessagesOwned)
	req := CreateCompletionRequest(t.Config, t.Settings, history, registry, catalog, t.Schema)
	req.ImmutableHistory = true
	window := 0
	if info, host, ok := t.State.ModelInfoFor(t.Ctx, t.Settings.Model, t.Settings.ModelHost); ok {
		window = info.EffectiveCapabilities(host).ContextWindow()
		t.Usage.Rates = turnfmt.ModelRatesFor(info, host)
	}
	t.Usage.CompactRates = t.Usage.Rates
	if model := t.Settings.CompactModel; model != "" && model != t.Settings.Model {
		t.Usage.CompactRates = turnfmt.Rates{}
		if info, host, ok := t.State.ModelInfoFor(t.Ctx, model, ""); ok {
			t.Usage.CompactRates = turnfmt.ModelRatesFor(info, host)
		}
	}
	// The agent clamps the limit to each model's window and reports the
	// budget it applied with each request.
	req.MaxContextTokens = t.Settings.ContextLimit(window)
	var err error
	req.CacheSessionID, err = t.State.Session.CacheSessionID(t.Ctx)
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
func (t *TurnExecution) persistUser(llm.ProjectionStats) error {
	t.PersistAttempted = true
	t.TurnUI.UserMessagePersistenceStarted()
	err := PersistUserMessageForTurn(t.Ctx, t.State.Session, t.UserMsg, t.ReuseUser)
	t.TurnUI.UserMessagePersistenceFinished(err == nil)
	if err != nil {
		return fmt.Errorf("failed to persist user message: %w", err)
	}
	t.InputPersisted = true
	return nil
}

// callbacks wires the agent run to the turn UI, tool statistics, and usage
// bookkeeping.
func (t *TurnExecution) Callbacks() *llm.AgentCallbacks {
	turnUI, config := t.TurnUI, t.Config
	// trimLeadingNL strips leading newlines from the next content burst.
	// Armed only after a reasoning event fires — models with thinking enabled
	// commonly emit a leading "\n\n" to visually separate the (hidden)
	// reasoning from the reply. We strip only \n/\r so leading spaces/tabs
	// (e.g. code-block indentation) are preserved.
	trimLeadingNL := false
	callbacks := &llm.AgentCallbacks{
		OnModelAttempt: func(event llm.ModelAttemptEvent) {
			t.Audit.ModelAttempt(event)
			if event.Purpose == "conversation" {
				if event.Finished {
					t.Agg.ParentEndAttempt()
				} else {
					t.Agg.ParentBeginAttempt()
				}
			}
		},
		OnModelRequest: func(iteration, attempt int) {
			trimLeadingNL = false
			t.Usage.BeginAttempt()
			t.Agg.ParentBeginAttempt()
			if ui, ok := turnUI.(turnui.AttemptTurnUI); ok {
				ui.ModelAttemptStarted(iteration, attempt)
			}
			t.PushUsage()
		},
		OnRetry: func(event llm.RetryEvent) {
			t.Audit.retry(event)
			if event.Waiting {
				t.Agg.ParentGeneratingPause()
			} else if !event.Canceled && event.WaitError == nil {
				t.Agg.ParentResumeAttempt()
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
				t.Agg.ParentGeneratingStart()
			}
			turnUI.ShowThinking(content)
			t.Usage.Streamed(content)
			t.PushUsage()
		},
		OnCommentary: func(text messages.AssistantText, _ bool) {
			turnUI.ThinkingEnded()
			if text.Text != "" {
				t.Agg.ParentGeneratingStart()
			}
			t.Usage.Streamed(text.Text)
			t.PushUsage()
		},
		OnContent: func(content string) {
			turnUI.ThinkingEnded()
			if content != "" {
				t.Agg.ParentGeneratingStart()
			}
			t.Usage.Streamed(content)
			t.PushUsage()
			if config.SchemaPath != "" {
				return
			}
			if t.SettledOutput {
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
			t.Agg.ParentEndAttempt()
			turnUI.AppendToolStart(calls)
		},
		// A spawned child's approvals come back through this turn's UI.
		BeforeToolExecute: func(ctx context.Context, call messages.ChatMessageToolCall, _ map[string]any) context.Context {
			// A denied or spoofed planning call (even one named bash) must
			// not trigger a workspace snapshot via the session's full registry.
			if call.Name == TodoToolName && t.todoSession != nil {
				// Never attach the todo capability to a worker launch or any
				// other call that can propagate its context beyond this turn.
				ctx = context.WithValue(ctx, TodoTurnKey{}, t)
			} else if !t.drafting() {
				t.NoteWorkspaceWriter(call.Name)
			}
			ctx = t.BindAcceptedPlanRead(ctx, call)
			return WithToolCall(withTurnAggregate(WithParentTurnUI(ctx, turnUI), t.Agg), call)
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
			if images := turnui.InspectionTranscriptImages(result, t.State.ArtifactStore); len(images) > 0 {
				turnUI.AppendToolMedia(tc, images)
			}
		},
		OnError:            func(err error) { t.Agg.ParentEndAttempt() },
		BeforeFirstRequest: t.persistUser,
		OnRequestProjection: func(_ int, stats llm.ProjectionStats) {
			t.Usage.Project(stats)
			t.State.RecordBudget(t.Settings, t.Usage.Budget)
			turnUI.RecordContextUsage(t.Usage.Used, t.Usage.Estimated, t.Usage.Budget)
			t.PushUsage()
		},
		OnUsageProgress: func(usage llm.UsageUpdate) {
			t.Usage.Progress(usage)
			t.PushUsage()
		},
		OnCompactionUsage: func(model string, usage llm.UsageUpdate) {
			t.Usage.Compacted(model, usage)
			t.PushUsage()
		},
		OnIterationUsage: func(_ int, in, out int) {
			turnUI.ThinkingEnded()
			t.Agg.ParentEndAttempt()
			t.Usage.Record(in, out)
			t.PushUsage()
			// Without a reported input, the request's own size stands.
			if in > 0 {
				turnUI.RecordContextUsage(t.Usage.Used, false, t.Usage.Budget)
			}
		},
	}
	if ui, ok := turnUI.(turnui.AttemptTurnUI); ok && ui.SupportsAttemptRecovery() {
		callbacks.OnAttemptAborted = func(iteration, attempt int, err error) {
			t.Agg.ParentEndAttempt()
			t.Usage.AbortAttempt()
			trimLeadingNL = false
			ui.ModelAttemptAborted(iteration, attempt, err)
			t.PushUsage()
		}
	}
	return callbacks
}

// pushUsage shows the turn's tokens and, when it can be known, its cost.
func (t *TurnExecution) PushUsage() {
	in, out, estimated := t.Usage.Tokens()
	cost := t.Usage.Cost()
	totIn, totOut, genOut, inEst, outEst := t.Usage.TotalTokens()
	t.Agg.SetParent(totIn, totOut, genOut, inEst, outEst, cost)
	t.TurnUI.RecordTurnTokens(in, out, estimated)
	if cost.Known {
		t.TurnUI.RecordTurnCost(cost.USD, cost.Estimated)
		t.State.Spend.ObserveTurn(cost)
	}
}

// recordUsage reports the finished run's token usage and cost to the turn UI
// and returns them for the meta trailer. The trailer retains peak input usage
// and total output usage; context usage needs no final reconciliation, since
// each projection and measured iteration already reported the current value.
func (t *TurnExecution) RecordUsage(resp *llm.AgentResponse) (in, out int, cost turnfmt.Cost) {
	if resp == nil {
		return 0, 0, turnfmt.Cost{}
	}
	t.Usage.Settle(resp)
	t.PushUsage()
	in, out, _ = t.Usage.Tokens()
	return in, out, t.Usage.Cost()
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
func (t *TurnExecution) SettlePersistence(resp *llm.AgentResponse, runErr error) error {
	hasProgress := resp != nil && (len(resp.AllMessages) > 0 || turnfmt.RetryPauseError(runErr))
	if (!hasProgress && (t.Audit == nil || !t.InputPersisted)) || !t.TurnUI.TurnPersistenceAllowed() {
		return runErr
	}
	perr := t.persistTurn(context.WithoutCancel(t.Ctx), resp, runErr)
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

func (t *TurnExecution) persistTurn(ctx context.Context, resp *llm.AgentResponse, runErr error) error {
	var audit *messages.TurnAudit
	if t.Audit != nil && t.InputPersisted {
		record := t.Audit.Finish(t.Ctx, runErr)
		audit = &record
	}
	if err := PersistActiveSkills(ctx, t.State.Session, t.State.SkillRuntime, t.State.SkillSources); err != nil {
		return fmt.Errorf("failed to persist active skills: %w", err)
	}
	// Persist the whole turn (assistant message per iteration + every tool
	// result) with a single write instead of one rewrite per message. A
	// failed turn additionally records why it ended, so hydration can settle
	// it instead of rendering an abandoned turn.
	var durable []messages.ChatMessage
	if resp != nil {
		durable = DurableTurnMessages(resp.AllMessages[resp.PersistedMessages:])
	}
	interrupted := runErr != nil && resp != nil && (len(resp.AllMessages) > 0 || turnfmt.RetryPauseError(runErr))
	if interrupted {
		durable = append(durable, InterruptedTurnMarker(runErr))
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

func (t *TurnExecution) appendTurnMessages(ctx context.Context, durable []messages.ChatMessage) error {
	// Read before the final UI gate: detachment during this read is caught
	// by the gate, and a newer turn's append after the read is caught by the
	// transaction's sequence fence. No UI mutex is held while storage waits.
	if session, ok := t.State.Session.(sessions.CoordinationSession); ok {
		state, err := session.ReadCoordination(ctx)
		if err != nil {
			return err
		}
		sequence := state.Sequence
		if !t.TurnUI.TurnPersistenceAllowed() {
			return errors.New("turn detached; not saved")
		}
		return session.UpdateCoordination(ctx, func(state *sessions.CoordinationState) error {
			state.ExpectedSequence = &sequence
			state.Append = durable
			return nil
		})
	}
	// Plain Session implementations have no atomic sequence capability.
	if !t.TurnUI.TurnPersistenceAllowed() {
		return errors.New("turn detached; not saved")
	}
	return t.State.Session.AddMessages(ctx, durable)
}

// truncationCause says why a reply stopped at its output limit: applied, as
// the agent held it, or the limit set, configured.
func TruncationCause(applied, configured int) string {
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
func (t *TurnExecution) finishOutput(resp *llm.AgentResponse) error {
	if resp == nil {
		return fmt.Errorf("agent returned no response")
	}
	if resp.Message != nil && resp.Message.StopReason == messages.StopReasonMaxTokens {
		t.TurnUI.AppendWarning("response truncated " + TruncationCause(resp.Projection.MaxTokens, t.Settings.MaxTokens))
	}
	if t.Config.SchemaPath != "" {
		turnui.PauseTurnActivity(t.TurnUI)
		var content string
		if resp.Message != nil {
			content = resp.Message.Content
		}
		return turnui.OutputStructured(content, t.Schema)
	}
	if t.SettledOutput {
		if text := answerText(resp); text != "" {
			t.TurnUI.AppendAssistantText(text)
		}
	}
	t.TurnUI.FinishTextTurn()
	return nil
}

// executeTurn runs one turn on a prompt (plus --file inputs) and returns the
// process exit code the turn's outcome maps to (0 end_turn, 2 max_tokens,
// 3 max_iterations, 1 hard error) alongside any error. Only the one-shot
// path acts on the code; the REPLs ignore it and consume just the error.
func ExecuteTurn(ctx context.Context, config *appconfig.Config, state *ConversationState, prompt string, schema *llm.Schema, inputReader *bufio.Reader, turnUI turnui.TurnUI) (int, error) {
	userMsg, err := BuildMessageWithFiles(prompt, config.Files)
	if err != nil {
		return 1, fmt.Errorf("error processing files: %w", err)
	}
	return ExecuteTurnWithUserMessage(ctx, config, state, userMsg, schema, inputReader, turnUI, false)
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
func ExecuteTurnWithUserMessage(ctx context.Context, config *appconfig.Config, state *ConversationState, userMsg messages.ChatMessage, schema *llm.Schema, inputReader *bufio.Reader, turnUI turnui.TurnUI, reuseUser bool) (exitCode int, finalErr error) {
	if state.Remote != nil {
		return RunRemoteTurn(ctx, config, state, userMsg, schema, turnUI)
	}
	if err := state.WaitWorkspaceChanges(ctx); err != nil {
		return 1, err
	}
	defer state.SandboxInit.Finish()
	initRun := state.SandboxInit != nil && state.SandboxInit.Active() == nil
	if initRun {
		ctx = llm.WithIterationLimit(ctx, SandboxInitIterations)
	}
	settings := state.Settings.Clone()
	t := &TurnExecution{Ctx: ctx, Config: config, State: state, Settings: &settings, Schema: schema, UserMsg: userMsg, ReuseUser: reuseUser}
	closePlan, err := t.BindPlan()
	if err != nil {
		return 1, err
	}
	defer closePlan()
	if !t.drafting() && state.ResumeExecution != nil {
		return 1, errors.New("execution tools are unavailable; reopen the session or use /plan continue for an accepted plan")
	}
	t.Audit = NewTurnAudit()
	t.UserMsg = t.Audit.Input(t.UserMsg)
	requestMessages, instructionWarnings, err := t.PrepareRequest()
	if err != nil {
		return 1, err
	}

	if turnUI == nil {
		turnUI = turnui.Noop{}
	}
	t.Agg = turnfmt.NewAggregate()
	t.TurnUI = turnUI
	turnui.SetTurnModel(turnUI, t.Settings.Model, appconfig.TurnModelSpeed(config, state.SettingSession(), t.Settings))
	turnui.SetTurnAggregate(turnUI, t.Agg)
	turnUI.Start()
	defer turnUI.Stop()
	state.SetTurnUI(turnUI)
	defer state.SetTurnUI(nil)
	state.setTurnAggregate(t.Agg)
	defer state.setTurnAggregate(nil)
	activityStart := time.Now()
	completed := false
	var cache turnfmt.CacheUsage
	complete := func(reason messages.StopReason, err error) {
		if !completed {
			completed = true
			t.Agg.Finish()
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

	req, err := t.CompletionRequest(requestMessages)
	if err != nil {
		return 1, err
	}

	// The sandbox probe started with the open and has normally long
	// finished. A backend that cannot start fails the turn here, before the
	// first request and before the user message persists, rather than as
	// silent tool refusals later.
	if err := state.SandboxProbe.Wait(ctx); err != nil {
		return 1, err
	}

	turnStart := time.Now()
	t.SettledOutput = turnui.ConfigureSettledOutput(turnUI, config.Stream)
	callbacks := t.Callbacks()
	defer func() {
		in, out, _ := t.Usage.Tokens()
		state.Spend.FinishTurn(t.Usage.Cost(), in+out > 0)
	}()
	var resp *llm.AgentResponse
	if t.todoSession != nil && t.Plan != nil && t.Plan.Mode == sessions.PlanAccepted {
		t.showTodoProgress(t.Plan, t.Todos)
	}
	useSwarm := state.Swarm != nil && !t.drafting()
	if useSwarm {
		// The runtime owns the parent turn's lifecycle; the host still owns
		// persistence and output and reports their verdict below.
		UpdateSwarmDefaults(state, req, *t.Settings)
		resp, err = state.Swarm.RunParent(ctx, t.RunAgent, req, callbacks, turnUI.TurnPersistenceAllowed)
	} else {
		resp, err = t.RunAgent.Run(ctx, req, callbacks)
	}
	if initRun && errors.Is(err, llm.ErrMaxIterations) {
		err = fmt.Errorf("/sandbox-init reached its iteration limit (at most %d model calls); setup is incomplete. Saved settings are retained; build/test verification or AGENTS.md instructions may still be unfinished: %w", SandboxInitIterations, err)
	}
	if ctx.Err() != nil {
		// Cancellation outranks whatever error the aborted run surfaced, but
		// the turn still flows through persistence below: tools that completed
		// changed the world whether or not the user hit cancel.
		err = context.Cause(ctx)
	}
	if err != nil && !t.PersistAttempted && !t.reusingPersistedUser {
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
	if t.WroteWorkspace.Load() {
		t.RefreshWorkspaceChanges()
	}
	in, out, cost := t.RecordUsage(resp)

	// Folding every later stage's error into runErr means the trailer and
	// exit code below always describe the turn's final state, whichever
	// stage failed.
	runErr := t.SettlePersistence(resp, err)
	if runErr == nil {
		runErr = t.finishOutput(resp)
	}
	if runErr != nil && t.SettledOutput && config.SchemaPath == "" {
		name, _ := state.Session.GetName(context.WithoutCancel(ctx))
		turnUI.AppendAssistantText(SettledAnswer(resp, runErr, name))
		turnUI.FinishTextTurn()
	}

	// The flush delivers every buffered answer byte; CompleteTurn only writes
	// chrome to stderr afterwards, so the sticky stdout error is final here.
	if outputErr := turnui.FlushTurnOutputError(turnUI); outputErr != nil {
		runErr = errors.Join(runErr, outputErr)
	}
	if useSwarm {
		state.Swarm.ParentTurnSettled(runErr)
	}
	stopReason, code := turnui.ClassifyOutcome(resp, runErr)
	complete(stopReason, runErr)
	if config.Metadata {
		aggSnap := t.Agg.Snapshot()
		metaIn, metaOut, metaCost := in, out, cost
		if aggSnap.In > 0 || aggSnap.Out > 0 || aggSnap.Cost.Known {
			metaIn, metaOut, metaCost = aggSnap.In, aggSnap.Out, aggSnap.Cost
		}
		turnui.WriteMetadata(os.Stderr, turnui.BuildMetadata(stopReason, resp, runErr, t.Settings.Model, &t.stats, metaIn, metaOut, metaCost, aggSnap.Throughput, time.Since(turnStart).Milliseconds()))
	}
	return code, runErr
}

// turnContext parents a turn on its session's lease context, so losing the
// lease cancels the turn with its typed cause, and bridges the run context
// in for signals. Cancel reports context.Canceled, the user-cancel cause the
// turn UI labels as canceled.
func TurnContext(ctx context.Context, state *ConversationState) (context.Context, context.CancelFunc) {
	turnCtx, cancel := TurnContextWithCause(ctx, state)
	return turnCtx, func() { cancel(context.Canceled) }
}

func TurnContextWithCause(ctx context.Context, state *ConversationState) (context.Context, context.CancelCauseFunc) {
	parent := ctx
	if state != nil && state.Session != nil {
		parent = state.Session.Context()
	}
	turnCtx, cancel := context.WithCancelCause(parent)
	stop := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	return turnCtx, func(cause error) {
		stop()
		cancel(cause)
	}
}
