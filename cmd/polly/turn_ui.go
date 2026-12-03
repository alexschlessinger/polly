package main

import (
	"context"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

// attemptTurnUI is deliberately optional, not a no-op on turnUIBase. A
// non-nil abort callback opts the caller into replay after displayed output.
type attemptTurnUI interface {
	SupportsAttemptRecovery() bool
	ModelAttemptStarted(iteration, attempt int)
	ModelAttemptAborted(iteration, attempt int, err error)
}

type retryStatusUI interface {
	ModelRetry(llm.RetryEvent)
}

// TurnUI is the semantic output surface for a single assistant turn.
// Implementations are free to render these events however they want.
type TurnUI interface {
	Start()
	Stop()
	// ShowThinking reports one streamed reasoning chunk verbatim;
	// implementations accumulate for running totals or live excerpts.
	ShowThinking(chunk string)
	// ThinkingEnded stops the current reasoning clock, including when the next
	// phase's text is intentionally hidden. Later reasoning may resume it.
	ThinkingEnded()
	AppendAssistantText(content string)
	AppendToolStart(calls []messages.ChatMessageToolCall)
	// ApproveToolCalls asks for each call's approval. ctx ends a pending
	// request when the execution behind it ends; requester names the swarm
	// member asking, or is "" for this turn's own calls.
	ApproveToolCalls(ctx context.Context, requester string, calls []messages.ChatMessageToolCall) []bool
	AppendToolEnd(call messages.ChatMessageToolCall, result string, duration time.Duration, err error)
	// AppendToolResult surfaces the exact tool result the model saw, for
	// surfaces that inspect it.
	AppendToolResult(call messages.ChatMessageToolCall, result messages.ChatMessage)
	// AppendToolMedia surfaces exact typed image parts that entered the model's
	// tool result. It is separate from text/path discovery so UIs can pin a
	// trustworthy inspection receipt without exposing arbitrary tool output.
	AppendToolMedia(call messages.ChatMessageToolCall, images []style.Image)
	AppendWarning(text string)
	// AppendNotice reports something routine the turn did, such as a
	// compaction, that the user may want to know of but need not act on.
	AppendNotice(text string)
	// RecordTurnTokens reports the turn's peak input and total output so
	// far; estimated marks counts that include an estimate for a response
	// still streaming.
	RecordTurnTokens(in, out int, estimated bool)
	// RecordTurnCost reports the turn's cost in US dollars, when one is
	// known; estimated marks a cost derived from advertised rates rather
	// than billed by the provider.
	RecordTurnCost(usd float64, estimated bool)
	// RecordContextUsage reports the size of the turn's latest request, in
	// the provider's count unless estimated, and how the agent sized it.
	RecordContextUsage(used int, estimated bool, budget turnfmt.BudgetDetails)
	FinishTextTurn()
	CompleteTurn(turnfmt.Completion)
	// UserMessagePersistenceStarted and UserMessagePersistenceFinished bracket
	// the durable write of the user message, so a UI that projects history
	// concurrently can serialize against it.
	UserMessagePersistenceStarted()
	UserMessagePersistenceFinished(persisted bool)
	// TurnPersistenceAllowed reports whether the settled turn may still be
	// written to the session; a detached REPL turn vetoes the write.
	TurnPersistenceAllowed() bool
}

// approveToolCalls asks ui for approval unless the execution asking has
// already ended.
func approveToolCalls(ctx context.Context, ui TurnUI, requester string, calls []messages.ChatMessageToolCall) []bool {
	if ctx.Err() != nil {
		return denyToolCalls(calls)
	}
	return ui.ApproveToolCalls(ctx, requester, calls)
}

func denyToolCalls(calls []messages.ChatMessageToolCall) []bool {
	return make([]bool, len(calls))
}

func approveAllToolCalls(calls []messages.ChatMessageToolCall) []bool {
	approved := make([]bool, len(calls))
	for i := range approved {
		approved[i] = true
	}
	return approved
}

// turnUIBase is the no-op behaviour a TurnUI embeds for the events it has
// no use for: lifecycle brackets, TUI-only meters, and persistence gates
// that always allow.
type turnUIBase struct{}

func (turnUIBase) Start()                                                              {}
func (turnUIBase) Stop()                                                               {}
func (turnUIBase) ThinkingEnded()                                                      {}
func (turnUIBase) AppendToolResult(messages.ChatMessageToolCall, messages.ChatMessage) {}
func (turnUIBase) AppendNotice(string)                                                 {}
func (turnUIBase) RecordContextUsage(int, bool, turnfmt.BudgetDetails)                 {}
func (turnUIBase) RecordTurnCost(float64, bool)                                        {}
func (turnUIBase) FinishTextTurn()                                                     {}
func (turnUIBase) UserMessagePersistenceStarted()                                      {}
func (turnUIBase) UserMessagePersistenceFinished(bool)                                 {}
func (turnUIBase) TurnPersistenceAllowed() bool                                        { return true }

type aggregateTurnUI interface {
	SetTurnAggregate(*turnfmt.Aggregate)
}

type modelLabelTurnUI interface {
	SetTurnModel(model, speed string)
}

type writingTurnUI interface {
	ShowWriting()
}

func setTurnAggregate(ui TurnUI, agg *turnfmt.Aggregate) {
	if target, ok := ui.(aggregateTurnUI); ok {
		target.SetTurnAggregate(agg)
	}
}

func setTurnModel(ui TurnUI, model, speed string) {
	if target, ok := ui.(modelLabelTurnUI); ok {
		target.SetTurnModel(model, speed)
	}
}

func notifyAssistantWriting(ui TurnUI) {
	if target, ok := ui.(writingTurnUI); ok {
		target.ShowWriting()
	}
}

func turnModelSpeed(config *Config, state *conversationState, settings *Settings) string {
	ctx := replCommandContext{config: config, state: state}
	name, usable, _ := paidSpeed(&ctx, settings)
	if usable {
		return name
	}
	return ""
}
