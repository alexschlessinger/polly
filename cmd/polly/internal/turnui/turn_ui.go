package turnui

import (
	"context"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
	"github.com/alexschlessinger/pollytool/messages"
)

// AttemptTurnUI is deliberately optional, not a no-op on Base. A non-nil abort
// callback opts the caller into replay after displayed output.
type AttemptTurnUI interface {
	SupportsAttemptRecovery() bool
	ModelAttemptStarted(iteration, attempt int)
	ModelAttemptAborted(iteration, attempt int, err error)
}

type RetryStatusUI interface {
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

// ApproveToolCalls asks ui for approval unless the execution asking has
// already ended.
func ApproveToolCalls(ctx context.Context, ui TurnUI, requester string, calls []messages.ChatMessageToolCall) []bool {
	if ctx.Err() != nil {
		return DenyToolCalls(calls)
	}
	return ui.ApproveToolCalls(ctx, requester, calls)
}

func DenyToolCalls(calls []messages.ChatMessageToolCall) []bool {
	return make([]bool, len(calls))
}

func ApproveAllToolCalls(calls []messages.ChatMessageToolCall) []bool {
	approved := make([]bool, len(calls))
	for i := range approved {
		approved[i] = true
	}
	return approved
}

// Base is the no-op behaviour a TurnUI embeds for the events it has no use
// for: lifecycle brackets, TUI-only meters, and persistence gates that always
// allow.
type Base struct{}

func (Base) Start()                                                              {}
func (Base) Stop()                                                               {}
func (Base) ThinkingEnded()                                                      {}
func (Base) AppendToolResult(messages.ChatMessageToolCall, messages.ChatMessage) {}
func (Base) AppendNotice(string)                                                 {}
func (Base) RecordContextUsage(int, bool, turnfmt.BudgetDetails)                 {}
func (Base) RecordTurnCost(float64, bool)                                        {}
func (Base) FinishTextTurn()                                                     {}
func (Base) UserMessagePersistenceStarted()                                      {}
func (Base) UserMessagePersistenceFinished(bool)                                 {}
func (Base) TurnPersistenceAllowed() bool                                        { return true }

// Noop discards every turn event. It is used as a safe fallback when a caller
// (typically a test) passes a nil TurnUI.
type Noop struct{ Base }

func (Noop) ShowThinking(string)        {}
func (Noop) AppendAssistantText(string) {}
func (Noop) AppendToolStart([]messages.ChatMessageToolCall) {
}
func (Noop) ApproveToolCalls(_ context.Context, _ string, calls []messages.ChatMessageToolCall) []bool {
	return ApproveAllToolCalls(calls)
}
func (Noop) AppendToolEnd(messages.ChatMessageToolCall, string, time.Duration, error) {}
func (Noop) AppendToolMedia(messages.ChatMessageToolCall, []style.Image)              {}
func (Noop) AppendWarning(string)                                                     {}
func (Noop) RecordTurnTokens(int, int, bool)                                          {}
func (Noop) CompleteTurn(turnfmt.Completion)                                          {}

type AggregateTurnUI interface {
	SetTurnAggregate(*turnfmt.Aggregate)
}

type ModelLabelTurnUI interface {
	SetTurnModel(model, speed string)
}

type WritingTurnUI interface {
	ShowWriting()
}

type SettledOutputTurnUI interface {
	ConfigureSettledOutput(stream bool) bool
}

type PausableTurnUI interface {
	PauseActivity()
}

type OutputErrorTurnUI interface {
	FlushOutputError() error
}

// ChildActivity reports a child or swarm member's activity phases to a parent
// TurnUI while keeping the child's text private.
type ChildActivity interface {
	ChildActivityHost
	Phase(state turnfmt.State)
	Retry(event llm.RetryEvent)
	Warning(text string)
	Usage(in, out int)
	Complete(completion turnfmt.Completion)
	Tools(calls []messages.ChatMessageToolCall)
	ToolEnd(call messages.ChatMessageToolCall, result string, duration time.Duration, err error)
	Media(images []style.Image)
}

type ChildActivityHost interface {
	ChildActivity(messages.ChatMessageToolCall) ChildActivity
}

type MemberActivityHost interface {
	MemberActivity(call messages.ChatMessageToolCall, memberID, label string) ChildActivity
	FinishMember(memberID, status string)
}

func SetTurnAggregate(ui TurnUI, agg *turnfmt.Aggregate) {
	if target, ok := ui.(AggregateTurnUI); ok {
		target.SetTurnAggregate(agg)
	}
}

func SetTurnModel(ui TurnUI, model, speed string) {
	if target, ok := ui.(ModelLabelTurnUI); ok {
		target.SetTurnModel(model, speed)
	}
}

func NotifyAssistantWriting(ui TurnUI) {
	if target, ok := ui.(WritingTurnUI); ok {
		target.ShowWriting()
	}
}

func ConfigureSettledOutput(ui TurnUI, stream bool) bool {
	if target, ok := ui.(SettledOutputTurnUI); ok {
		return target.ConfigureSettledOutput(stream)
	}
	return false
}

func PauseTurnActivity(ui TurnUI) {
	if target, ok := ui.(PausableTurnUI); ok {
		target.PauseActivity()
	}
}

func FlushTurnOutputError(ui TurnUI) error {
	if target, ok := ui.(OutputErrorTurnUI); ok {
		return target.FlushOutputError()
	}
	return nil
}

func TrimLeadingResponseNewlines(content string) string {
	return strings.TrimLeft(content, "\r\n")
}
