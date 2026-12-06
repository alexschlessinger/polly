package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/appconfig"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnui"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/swarm"
	"github.com/alexschlessinger/pollytool/tools"
	"github.com/alexschlessinger/pollytool/worktree"
)

func registerSwarm(state *conversationState, config *appconfig.Config, client llm.LLM) error {
	meta, err := state.session.GetMetadata(state.session.Context())
	if err != nil {
		return err
	}
	state.swarm, err = buildConversationSwarm(state, config, client, meta.Parent, state.toolRegistry, state.agentConfig(state.settings))
	return err
}

func buildConversationSwarm(state *conversationState, config *appconfig.Config, client llm.LLM, parent string, registry *tools.ToolRegistry, agentConfig llm.AgentConfig) (*swarm.Runtime, error) {
	// A child opened for human inspection must not acquire parent authority.
	if parent != "" {
		return nil, nil
	}
	runs := newSwarmMemberRuns()
	c := swarm.Config{Store: state.sessionStore, Parent: state.session, Registry: registry, Client: client,
		OpenTools:     tools.NativeOpenTools(registry, tools.WithNativeInstructions(repositoryInstructionsFor)),
		OpenWorktrees: nativeWorktrees(registry),
		Request:       *createCompletionRequest(config, &state.settings, nil, registry, nil, nil),
		Agent:         agentConfig,
		ApplyTimeout:  config.SwarmApplyTimeout, Directory: config.SwarmDirectory, MaxConcurrent: config.SwarmConcurrent, MaxExecutions: config.SwarmExecutions,
		AgentSandbox:    config.AgentSandbox,
		PrivatePaths:    state.storage.privatePaths,
		Promote:         state.storage.promote,
		DurableMessages: durableTurnMessages,
		Instructions:    swarmInstructions(state.settings.SystemPrompt),
		Callbacks:       memberCallbacksWithRuns(config, state, runs),
		OnEvent: func(e swarm.Event) {
			if e.Member == "" || (e.Kind != "finished" && e.Kind != "paused") {
				return
			}
			run, hasRun := runs.pop(e.Member)
			agg := state.hostTurnAggregate()
			ui := state.hostTurnUI()
			if hasRun {
				if run.agg != nil {
					agg = run.agg
				}
				if run.ui != nil {
					ui = run.ui
				}
			}
			agg.MemberEndAttempt(e.Member)
			if host, ok := ui.(turnui.MemberActivityHost); ok {
				status := "done"
				switch e.Kind {
				case "paused":
					status = "paused"
					if strings.Contains(e.Text, "iteration limit") {
						status = "paused · iteration limit"
					} else if strings.Contains(e.Text, "retry") {
						status = turnfmt.RetryPausedLabel
					}
				case "finished":
					switch e.Text {
					case "completed":
						status = "done"
					case "canceled":
						status = "canceled"
					case "failed":
						status = "failed"
					default:
						if hasRun && run.err != nil {
							status = turnfmt.ToolActivityOutcome(false, run.err)
						}
					}
				}
				host.FinishMember(e.Member, status)
			}
		},
	}
	runtime, err := swarm.New(c)
	if err != nil {
		return nil, err
	}
	runtime.RegisterParentTools(registry)
	return runtime, nil
}

type swarmMemberRun struct {
	ui  turnui.TurnUI
	agg *turnfmt.Aggregate
	err error
}

type swarmMemberRuns struct {
	mu   sync.Mutex
	runs map[string]*swarmMemberRun
}

func newSwarmMemberRuns() *swarmMemberRuns {
	return &swarmMemberRuns{runs: make(map[string]*swarmMemberRun)}
}

func (r *swarmMemberRuns) start(memberID string, ui turnui.TurnUI, agg *turnfmt.Aggregate) {
	if r == nil || memberID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs[memberID] = &swarmMemberRun{ui: ui, agg: agg}
}

func (r *swarmMemberRuns) setError(memberID string, err error) {
	if r == nil || memberID == "" || err == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if run := r.runs[memberID]; run != nil {
		run.err = err
	}
}

func (r *swarmMemberRuns) pop(memberID string) (swarmMemberRun, bool) {
	if r == nil || memberID == "" {
		return swarmMemberRun{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	run, ok := r.runs[memberID]
	if !ok {
		return swarmMemberRun{}, false
	}
	delete(r.runs, memberID)
	return *run, true
}

func memberDisplayLabel(m swarm.Member) string {
	for _, s := range []string{m.Label, m.Name, m.AgentName, m.ID} {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func isSwarmMemberInvocation(m swarm.Member) bool {
	return m.Execution != "" || m.Name != "" || m.Label != "" || m.AgentName != "" || m.Model != ""
}

// The host selects Git's administrative registry separately from model tools.
// The registry is borrowed and outlives the runtime and its manager.
func nativeWorktrees(registry *tools.ToolRegistry) func(context.Context, worktree.Config) (*worktree.Manager, error) {
	return func(ctx context.Context, config worktree.Config) (*worktree.Manager, error) {
		config.Registry = registry
		return worktree.New(ctx, config)
	}
}

// updateSwarmDefaults snapshots the current parent settings for both model and
// typed launches; subsequent member executions use the runtime's copy.
func updateSwarmDefaults(state *conversationState, req *llm.CompletionRequest, settings appconfig.Settings) {
	state.swarm.UpdateDefaults(*req, state.agentConfig(settings), swarmInstructions(settings.SystemPrompt))
}

// swarmInstructions composes a member's system instructions: the parent's
// persona and the coding contract. The repository instructions follow them,
// read by the member's tool binding for its own workspace (see
// repositoryInstructionsFor).
func swarmInstructions(systemPrompt string) func() string {
	return func() string { return systemPrompt + "\n\n" + codingContract }
}

// repositoryInstructionsFor is the native binding's instruction loader: the
// repository guidance read under the bound registry's policy from its
// execution root, without the warnings the parent's own load reports.
func repositoryInstructionsFor(registry *tools.ToolRegistry) string {
	instructions, _ := loadRepositoryInstructions(registry, nil, nil)
	return instructions
}

// memberCallbacks routes a member's output and approvals. A member spawned
// from a turn reports through that turn's UI; one launched by a command or
// woken by peer mail has no turn, so the session's host screen takes over.
// Under --confirm a member nobody can ask is refused rather than run unattended.
func memberCallbacks(config *appconfig.Config, state *conversationState) func(context.Context, swarm.Member) *llm.AgentCallbacks {
	return memberCallbacksWithRuns(config, state, nil)
}

func memberCallbacksWithRuns(config *appconfig.Config, state *conversationState, runs *swarmMemberRuns) func(context.Context, swarm.Member) *llm.AgentCallbacks {
	return func(ctx context.Context, m swarm.Member) *llm.AgentCallbacks {
		agg := turnAggregateFrom(ctx)
		if agg == nil {
			agg = state.hostTurnAggregate()
		}
		cb, child := memberUICallbacksWithAggregate(ctx, config, state, m, agg)
		ui := parentTurnUIFrom(ctx)
		if ui == nil {
			ui = state.hostTurnUI()
		}
		if isSwarmMemberInvocation(m) {
			runs.start(m.ID, ui, agg)
		}
		// Every member's model calls count toward the parent session's
		// spend, whether or not a screen shows the member.
		spend := &turnfmt.MemberSpend{Spend: &state.spend, Rates: func() turnfmt.Rates {
			if m.Model == "" {
				return turnfmt.Rates{}
			}
			info, host, ok := state.ModelInfoFor(state.sessionContext(), m.Model, m.ModelHost)
			if !ok {
				return turnfmt.Rates{}
			}
			return turnfmt.ModelRatesFor(info, host)
		}}
		spend.ModelRates = func(model string) turnfmt.Rates {
			info, host, ok := state.ModelInfoFor(state.sessionContext(), model, "")
			if !ok {
				return turnfmt.Rates{}
			}
			return turnfmt.ModelRatesFor(info, host)
		}
		memberID := m.ID
		var localIn, localOut int
		modelAttempt := cb.OnModelAttempt
		cb.OnModelAttempt = func(event llm.ModelAttemptEvent) {
			if event.Purpose == "conversation" && event.Finished {
				agg.MemberEndAttempt(memberID)
			}
			if modelAttempt != nil {
				modelAttempt(event)
			}
		}
		request := cb.OnModelRequest
		cb.OnModelRequest = func(iteration, attempt int) {
			spend.BeginAttempt()
			agg.MemberBeginAttempt(memberID)
			if request != nil {
				request(iteration, attempt)
			}
		}
		reasoning := cb.OnReasoning
		cb.OnReasoning = func(chunk string) {
			agg.MemberStreamed(memberID, chunk)
			if reasoning != nil {
				reasoning(chunk)
			}
		}
		commentary := cb.OnCommentary
		cb.OnCommentary = func(text messages.AssistantText, final bool) {
			agg.MemberStreamed(memberID, text.Text)
			if commentary != nil {
				commentary(text, final)
			}
		}
		content := cb.OnContent
		cb.OnContent = func(chunk string) {
			agg.MemberStreamed(memberID, chunk)
			if content != nil {
				content(chunk)
			}
		}
		toolStart := cb.OnToolStart
		cb.OnToolStart = func(calls []messages.ChatMessageToolCall) {
			agg.MemberEndAttempt(memberID)
			if toolStart != nil {
				toolStart(calls)
			}
		}
		retry := cb.OnRetry
		cb.OnRetry = func(event llm.RetryEvent) {
			if event.Waiting {
				agg.MemberPauseGen(memberID)
			} else if !event.Canceled && event.WaitError == nil {
				agg.MemberResumeAttempt(memberID)
			}
			if retry != nil {
				retry(event)
			}
		}
		onErr := cb.OnError
		cb.OnError = func(err error) {
			agg.MemberEndAttempt(memberID)
			runs.setError(memberID, err)
			if onErr != nil {
				onErr(err)
			}
		}
		abort := cb.OnAttemptAborted
		cb.OnAttemptAborted = func(iteration, attempt int, err error) {
			in, out, cost, missing := spend.RecordAbortAttempt()
			agg.MemberAbortAttempt(memberID, in, out, cost, missing)
			localIn += in
			localOut += out
			if child != nil && child.activity != nil {
				child.activity.Usage(localIn, localOut)
			}
			if abort != nil {
				abort(iteration, attempt, err)
			}
		}
		cb.OnUsageProgress = func(u llm.UsageUpdate) {
			cost := spend.RecordProgress(u)
			agg.MemberProgress(memberID, u, cost)
		}
		cb.OnIterationUsage = func(iter, in, out int) {
			cost := spend.RecordIteration(iter, in, out)
			agg.MemberIteration(memberID, in, out, cost)
			localIn += in
			localOut += out
			if child != nil && child.activity != nil {
				child.activity.Usage(localIn, localOut)
			}
		}
		cb.OnCompactionUsage = func(model string, u llm.UsageUpdate) {
			cost := spend.RecordCompaction(model, u)
			agg.MemberCompaction(memberID, u.InputTokens, u.OutputTokens, cost)
			localIn += u.InputTokens
			localOut += u.OutputTokens
			if child != nil && child.activity != nil {
				child.activity.Usage(localIn, localOut)
			}
		}
		return cb
	}
}

// memberUICallbacks routes a member's output and approvals to the screen
// that can show them.
func memberUICallbacks(ctx context.Context, config *appconfig.Config, state *conversationState, m swarm.Member) *llm.AgentCallbacks {
	agg := turnAggregateFrom(ctx)
	if agg == nil {
		agg = state.hostTurnAggregate()
	}
	cb, _ := memberUICallbacksWithAggregate(ctx, config, state, m, agg)
	return cb
}

func memberUICallbacksWithAggregate(ctx context.Context, config *appconfig.Config, state *conversationState, m swarm.Member, agg *turnfmt.Aggregate) (*llm.AgentCallbacks, *childTurnUI) {
	ui := parentTurnUIFrom(ctx)
	if ui == nil {
		ui = state.hostTurnUI()
	}
	if ui == nil {
		if !config.Confirm {
			return &llm.AgentCallbacks{}, nil
		}
		return &llm.AgentCallbacks{ApproveToolCalls: func(ctx context.Context, calls []messages.ChatMessageToolCall) ([]bool, error) {
			return turnui.DenyToolCalls(calls), ctx.Err()
		}}, nil
	}
	child := &childTurnUI{parent: ui}
	if isSwarmMemberInvocation(m) {
		if host, ok := ui.(turnui.MemberActivityHost); ok {
			child.activity = host.MemberActivity(toolCallFrom(ctx), m.ID, memberDisplayLabel(m))
		} else if host, ok := ui.(turnui.ChildActivityHost); ok {
			child.activity = host.ChildActivity(toolCallFrom(ctx))
		}
	}
	return &llm.AgentCallbacks{OnAttemptAborted: child.ModelAttemptAborted, OnRetry: child.ModelRetry, OnReasoning: child.ShowThinking, OnContent: child.AppendAssistantText, OnToolStart: child.AppendToolStart, OnToolEnd: child.AppendToolEnd, ApproveToolCalls: func(ctx context.Context, calls []messages.ChatMessageToolCall) ([]bool, error) {
		return turnui.ApproveToolCalls(ctx, ui, m.ID, calls), ctx.Err()
	}, BeforeToolExecute: func(ctx context.Context, call messages.ChatMessageToolCall, _ map[string]any) context.Context {
		// The member's own name rides the call so ask_user labels its question
		// with who is asking; approvals carry the same attribution separately.
		return withToolCall(withTurnAggregate(withAskingMember(withParentTurnUI(ctx, ui), m.ID), agg), call)
	}}, child
}

func registerSwarmCommands(r *replCommandRegistry) {
	r.register(replCommand{name: "/swarm", usage: "/swarm [members|tasks|messages|publications|workflows|integrations|previews|raw|stop ID|resume ID [ADDITIONAL_ITERATIONS]|grant N|cleanup CONTEXT_ID|cleanup all|discard CONTEXT_ID|forget|cancel-workflow ID|acknowledge-workflow ID|defer-workflow ID NOTE]", summary: "inspect and control this parent's shared swarm", busySafe: true, run: func(ctx *replCommandContext, args []string) replCommandResult {
		if ctx.state == nil || ctx.state.swarm == nil {
			return replCommandResult{err: ctx.replyLine("no parent swarm runtime is attached")}
		}
		runtime := ctx.state.swarm
		opCtx := ctx.operationContext()
		if len(args) == 2 && args[1] == "forget" {
			return replCommandResult{err: ctx.maintainSwarm("swarm forget", "swarm snapshot references forgotten; original snapshots can no longer be restored", runtime.Forget)}
		}
		if len(args) > 2 {
			var err error
			reply := "swarm control recorded"
			switch args[1] {
			case "stop":
				err = runtime.StopMember(opCtx, args[2])
			case "cleanup":
				id := args[2]
				if id == "all" {
					id = ""
				}
				return replCommandResult{err: ctx.maintainSwarm("swarm cleanup", "swarm workspace cleanup complete", func(opCtx context.Context) error { return runtime.Cleanup(opCtx, id) })}
			case "discard":
				id := args[2]
				return replCommandResult{err: ctx.maintainSwarm("swarm discard", "swarm workspace discarded", func(opCtx context.Context) error { return runtime.Discard(opCtx, id) })}
			case "cancel-workflow":
				err = runtime.CancelWorkflow(args[2])
			case "acknowledge-workflow":
				err = runtime.AcknowledgeWorkflow(opCtx, args[2])
			case "defer-workflow":
				err = runtime.DeferWorkflow(opCtx, args[2], strings.Join(args[3:], " "))
			case "resume":
				switch len(args) {
				case 3:
					err = runtime.Resume(opCtx, args[2], 0)
				case 4:
					n, e := strconv.Atoi(args[3])
					if e != nil || n <= 0 {
						err = fmt.Errorf("resume requires a positive count of additional model calls")
					} else {
						err = runtime.ResumeWithIterations(opCtx, args[2], n)
					}
				default:
					err = fmt.Errorf("usage: /swarm resume ID [ADDITIONAL_ITERATIONS]")
				}
			case "grant":
				n, e := strconv.Atoi(args[2])
				if e != nil || n <= 0 {
					err = fmt.Errorf("grant requires a positive execution count")
				} else {
					err = runtime.Resume(opCtx, "", n)
				}
			default:
				err = fmt.Errorf("unknown swarm control")
			}
			if err != nil {
				return replCommandResult{err: err}
			}
			return replCommandResult{err: ctx.replyLine(reply)}
		}
		if ctx.managed != nil {
			section := ""
			if len(args) == 2 {
				section = args[1]
			}
			ctx.managed.openSwarm(section)
			return replCommandResult{}
		}
		state, err := runtime.State(opCtx)
		if err != nil {
			return replCommandResult{err: err}
		}
		var value any = struct {
			Parent swarm.AgentPresentation `json:"parent"`
			*swarm.State
		}{runtime.ParentState(state), state}
		if len(args) == 2 {
			switch args[1] {
			case "members":
				value = map[string]any{"parent": runtime.ParentState(state), "members": state.Members}
			case "tasks":
				value = state.Tasks
			case "messages":
				value = state.Messages
			case "publications":
				value = state.Publications
			case "workflows":
				value = state.Workflows
			case "integrations":
				value = state.Integrations
			case "previews":
				value = state.Previews
			case "raw":
				value = state
			default:
				return replCommandResult{err: fmt.Errorf("unknown swarm view")}
			}
		}
		return replCommandResult{err: ctx.replyLine(tools.Result(value))}
	}})
}

// registerWorkflowCommand registers /workflow separately from /swarm so the
// workflow command stays available while /swarm is disabled.
func registerWorkflowCommand(r *replCommandRegistry) {
	r.register(replCommand{name: "/workflow", usage: "/workflow <script.js> <input.json>", summary: "run a JavaScript workflow on the swarm runtime", run: func(ctx *replCommandContext, args []string) replCommandResult {
		if len(args) != 3 || ctx.state == nil || ctx.state.swarm == nil {
			return replCommandResult{err: fmt.Errorf("usage: /workflow <script.js> <input.json>")}
		}
		// A slash command is explicit user input. Normal model calls use the
		// registry's filesystem tools and submit source to workflow_run.
		source, err := os.ReadFile(args[1])
		if err != nil {
			return replCommandResult{err: err}
		}
		input, err := os.ReadFile(args[2])
		if err != nil {
			return replCommandResult{err: err}
		}
		value, err := schema.DecodeJSON(string(input))
		if err != nil {
			return replCommandResult{err: err}
		}
		id, err := ctx.state.swarm.StartWorkflow(ctx.operationContext(), string(source), value)
		if err != nil {
			return replCommandResult{err: err}
		}
		return replCommandResult{err: ctx.replyLine("Workflow started: " + id + ".")}
	}})
}

// swarmInspectorText renders one swarm section. The parent's own lifecycle
// leads the members section when the caller has a live runtime to ask.
// swarmInspectorText renders a /swarm section without a parent identity:
// decisions keyed on mail to the parent are omitted from the members view.
func swarmInspectorText(s *swarm.State, parent *swarm.AgentPresentation, section string) string {
	return swarmInspectorTextFor(s, parent, section, "")
}

// swarmInspectorTextFor renders a /swarm section; the members view leads
// with what the swarm needs from the parent identified by parentID.
func swarmInspectorTextFor(s *swarm.State, parent *swarm.AgentPresentation, section, parentID string) string {
	var b strings.Builder
	jsonText := func(value any) string {
		data, _ := json.MarshalIndent(value, "", "  ")
		return string(data)
	}
	switch section {
	case "raw":
		return jsonText(s)
	case "tasks":
		for _, id := range swarmRecordIDs(s.Tasks) {
			task := s.Tasks[id]
			fmt.Fprintf(&b, "%s · revision %d\n%s\n%s\nOwner: %s\nAcceptance criteria: %s\n", swarm.TaskStatusIn(s, task), task.Revision, id, task.Description, task.Owner, task.Criteria)
			fmt.Fprintf(&b, "Requirement: %s\n", task.Requirement)
			if task.Delivery != nil {
				fmt.Fprintf(&b, "Delivered via %s at %s\n", task.Delivery.Via, task.Delivery.At.Format(time.RFC3339))
			}
			if swarm.TaskDeferred(s, task) {
				fmt.Fprintf(&b, "Deferred: %s\n", task.Deferral.Note)
			}
			if task.AcceptedRevision > 0 {
				fmt.Fprintf(&b, "Accepted revision: %d\n", task.AcceptedRevision)
			}
			if len(task.Dependencies) > 0 {
				fmt.Fprintf(&b, "Dependencies: %s\n", strings.Join(task.Dependencies, ", "))
			}
			if task.Feedback != "" {
				fmt.Fprintf(&b, "Feedback: %s\n", task.Feedback)
			}
			view := swarm.PresentTask(s, task)
			if view.BaseCommit != "" {
				fmt.Fprintf(&b, "Base commit: %s\n", view.BaseCommit)
			}
			if view.ResultCommit != "" {
				fmt.Fprintf(&b, "Result commit: %s\n", view.ResultCommit)
			}
			if task.Result != nil {
				fmt.Fprintf(&b, "Result: %s\n", jsonText(task.Result))
			}
			b.WriteByte('\n')
		}
	case "messages":
		for _, id := range swarmRecordIDs(s.Messages) {
			mail := s.Messages[id]
			status := "pending delivery"
			if mail.Delivered {
				status = "delivered"
			}
			fmt.Fprintf(&b, "%s · %s\n%s → %s\n%s\n%s\n", mail.Kind, status, mail.From, mail.To, id, clipSwarmMessage(mail.Text))
			if mail.ReplyTo != "" {
				fmt.Fprintf(&b, "Reply to: %s\n", mail.ReplyTo)
			}
			b.WriteByte('\n')
		}
	case "publications":
		for _, id := range swarmRecordIDs(s.Publications) {
			pub := s.Publications[id]
			fmt.Fprintf(&b, "%s\nPublished by %s\n%s\n", id, pub.Author, pub.Text)
			if pub.Supersedes != "" {
				fmt.Fprintf(&b, "Corrects: %s\n", pub.Supersedes)
			}
			if len(pub.Sources) > 0 {
				fmt.Fprintf(&b, "Sources: %s\n", strings.Join(pub.Sources, ", "))
			}
			if commit := swarm.PresentPublication(s, pub).Commit; commit != "" {
				fmt.Fprintf(&b, "Commit: %s\n", commit)
			}
			for _, artifact := range pub.Artifacts {
				fmt.Fprintf(&b, "Artifact: %s\n", artifact.ID)
			}
			b.WriteByte('\n')
		}
	case "workflows":
		for _, id := range swarmRecordIDs(s.Workflows) {
			w := s.Workflows[id]
			fmt.Fprintf(&b, "%s · %s\n%s\n%d saved steps\n", w.Name, w.Status, id, len(w.Steps))
			if w.Error != nil {
				fmt.Fprintf(&b, "Error (%s): %s\n", w.Error.Code, w.Error.Message)
			}
			if w.Acknowledged {
				b.WriteString("Failure acknowledged by parent\n")
				if count := swarm.DeferredCount(s, w.ID); count > 0 {
					fmt.Fprintf(&b, "%d deferred items retained for later review\n", count)
				}
			}
			if w.Output != nil {
				fmt.Fprintf(&b, "Result:\n%s\n", jsonText(w.Output))
			}
			for index, step := range w.Steps {
				fmt.Fprintf(&b, "  %d. %s · %s\n", index+1, step.Kind, step.Status)
				if step.Error != nil {
					fmt.Fprintf(&b, "     %s\n", step.Error.Message)
				}
			}
			b.WriteString("Source, inputs and full step values are available in raw.\n\n")
		}
	case "integrations":
		for _, id := range swarmRecordIDs(s.Integrations) {
			c := swarm.PresentIntegration(s, s.Integrations[id])
			fmt.Fprintf(&b, "%s · %s\nDrift: %s · Accepted: %t\nCandidate commit: %s\n", c.ID, c.Status, c.Drift, c.Accepted, c.Merged.Commit)
			if c.Predecessor != "" {
				fmt.Fprintf(&b, "Predecessor: %s\n", c.Predecessor)
			}
			if c.Successor != "" {
				fmt.Fprintf(&b, "Superseded by: %s\n", c.Successor)
			}
			fmt.Fprintf(&b, "Inputs: %s\nRepairs: %s\nPending: %d\n", jsonText(c.Inputs), jsonText(c.Repairs), len(c.Pending))
			for _, conflict := range c.Conflicts {
				fmt.Fprintf(&b, "%s · %s\n%s\n", conflict.Type, strings.Join(conflict.Paths, ", "), jsonText(conflict))
			}
			if receipt := swarm.PresentApply(s, s.Applies[id]); receipt != nil {
				fmt.Fprintf(&b, "Apply: %s\nParent at application: %s\n%s\n", receipt.Status, receipt.ObservedParent.Commit, receipt.Error)
			}
			b.WriteByte('\n')
		}

	case "previews":
		for _, id := range swarmRecordIDs(s.Previews) {
			preview := s.Previews[id]
			status := "ready for accepted task integration"
			if preview.Conflicts != "" {
				status = "conflicts require review"
			}
			fmt.Fprintf(&b, "%s\n%s\nCandidate: %s\nDirectory: %s\n", status, id, preview.Candidate.ID, preview.Checkout.Path)
			if preview.Conflicts != "" {
				fmt.Fprintf(&b, "%s\n", preview.Conflicts)
			}
			b.WriteByte('\n')
		}
	case "members", "":
	default:
		return "Unknown swarm section."
	}
	if section != "members" && section != "" {
		if b.Len() == 0 {
			return "No " + section + " yet."
		}
		return b.String()
	}
	if parent != nil {
		fmt.Fprintf(&b, "Parent — %s\n\n", parent.Display)
	}
	p := swarm.Present(s, parentID, parentID)
	if len(p.Decisions) > 0 {
		fmt.Fprintf(&b, "Needs decision (%d)\n", len(p.Decisions))
		for _, d := range p.Decisions {
			if d.Why != "" {
				fmt.Fprintf(&b, "%s: %s; %s\n", d.Label, d.Why, d.Action)
			} else {
				fmt.Fprintf(&b, "%s: %s\n", d.Label, d.Action)
			}
		}
		b.WriteByte('\n')
	}
	if len(p.Working) > 0 {
		fmt.Fprintf(&b, "Working (%d)\n", len(p.Working))
		for _, w := range p.Working {
			fmt.Fprintf(&b, "%s · %s", w.Label, w.State)
			if w.Task != "" {
				fmt.Fprintf(&b, " · task %s", w.Task)
			}
			if w.Agents > 0 {
				fmt.Fprintf(&b, " · %d agents", w.Agents)
			}
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "%d members · %d tasks · %d publications · %d workflows\n\n", len(s.Members), len(s.Tasks), len(s.Publications), len(s.Workflows))
	for _, id := range swarmRecordIDs(s.Runs) {
		run := s.Runs[id]
		status := run.Status
		if status == "running" {
			// The run remains open while coordination is outstanding, even
			// when every model execution has already completed.
			status = "open"
		}
		active, pending := 0, 0
		for _, execution := range s.Executions {
			if execution.Run == run.ID {
				switch execution.Status {
				case "queued", "running", "waiting":
					active++
				}
			}
		}
		for _, task := range s.Tasks {
			if task.Run == run.ID && task.Status != "done" && task.Status != "canceled" {
				pending++
			}
		}
		fmt.Fprintf(&b, "Run %s\n%s · active executions: %d · pending tasks: %d · %d / %d logical executions\n\n", run.ID, status, active, pending, run.Starts, run.Limit)
	}
	ids := swarmRecordIDs(s.Members)
	for _, id := range ids {
		m := s.Members[id]
		label := m.Label
		if label == "" {
			label = m.Name
		}
		fmt.Fprintf(&b, "%s — %s\n%s\nTask: %s\n", label, swarm.MemberState(s, m).Display, m.ID, m.Task)
		if e := s.Executions[m.Execution]; e != nil {
			fmt.Fprintf(&b, "Execution: %s\nModel calls: %d / %d\n", e.Status, e.Iterations, e.Request.MaxIterations)
			if e.Error != "" {
				fmt.Fprintf(&b, "Reason: %s\n", e.Error)
			}
		}
		if c := s.Contexts[m.Context]; c != nil {
			fmt.Fprintf(&b, "Workspace: %s", c.Root)
			if c.Scratch != "" {
				fmt.Fprintf(&b, " · scratch %s", c.Scratch)
			}
			if c.Release == swarm.WorkspaceRetained {
				fmt.Fprintf(&b, " · retained · %s", c.Reason)
			}
			b.WriteByte('\n')
		} else {
			b.WriteString("Workspace: released\n")
		}
		if m.Controller != "" {
			fmt.Fprintf(&b, "Workflow reservation: %s\n", m.Controller)
		}
		b.WriteByte('\n')
	}
	if len(ids) == 0 {
		b.WriteString("No members yet. Agents join when you delegate work.\n")
	}
	b.WriteString("Use Agents to inspect private conversations. /swarm stop ID pauses a member; /swarm resume ID continues it. If its iteration allowance is exhausted, /swarm resume ID N grants N additional model calls.\n")
	return b.String()
}

func swarmRecordIDs[T any](records map[string]T) []string {
	ids := make([]string, 0, len(records))
	for id := range records {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func clipSwarmMessage(text string) string {
	if len(text) <= 512 {
		return text
	}
	end := 512
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + fmt.Sprintf("… (%d bytes; swarm_read view=messages with id selects the full message)", len(text))
}

// Projected launches have no spawn tool row to supply the task brief.
// Recover it from coordination state and use the same label fallback.
func swarmMemberLabel(s *swarm.State, member *swarm.Member) string {
	brief := ""
	if execution := s.Executions[member.Execution]; execution != nil {
		brief = execution.Request.Task
	}
	if brief == "" {
		if task := s.Tasks[member.Task]; task != nil {
			brief = task.Description
		}
	}
	if brief == "" {
		brief = member.Name
	}
	return turnui.SpawnLabel(member.Label, brief)
}
