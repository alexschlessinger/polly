package streaming

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/messages"
)

// StreamingCore provides common streaming functionality for all providers.
// It manages state accumulation, channel lifecycle, and coordinates with
// provider-specific adapters for custom handling.
type StreamingCore struct {
	state          *StreamState
	adapter        ProviderAdapter
	messageChannel chan messages.ChatMessage
	ctx            context.Context
	deliveryCtx    context.Context
	// notifyActivity, when set, is invoked on every piece of provider data so
	// a stall watchdog can push its deadline out. errorEmitted tracks whether
	// an error message was already handed to the channel; both are touched
	// only from the provider goroutine.
	notifyActivity  func()
	observeActivity func()
	errorEmitted    bool
	completed       atomic.Bool
	// lastUsageVersion tracks the StreamState usage version last emitted mid-stream.
	lastUsageVersion uint64
}

// ProviderAdapter allows provider-specific handling while using common state.
// Each provider package implements it for its own streaming patterns.
type ProviderAdapter interface {
	// ProcessChunk handles provider-specific chunk processing
	// The chunk parameter type depends on the provider (e.g., OpenAI delta, Anthropic event)
	ProcessChunk(chunk any, state StreamStateInterface) error

	// EnrichFinalMessage allows provider to add custom metadata before sending final message
	// Used for things like Anthropic thinking blocks, Gemini signatures, etc.
	EnrichFinalMessage(msg *messages.ChatMessage, state StreamStateInterface)
}

// NewStreamingCore creates a new streaming coordinator
func NewStreamingCore(
	ctx context.Context,
	messageChannel chan messages.ChatMessage,
	adapter ProviderAdapter,
) *StreamingCore {
	return &StreamingCore{
		state:           NewStreamState(),
		adapter:         adapter,
		messageChannel:  messageChannel,
		ctx:             ctx,
		deliveryCtx:     ctx,
		observeActivity: activityObserver(ctx),
	}
}

// SetDeliveryContext sets the consumer lifetime separately from the provider's
// watchdog context. Set it before the provider starts streaming.
func (sc *StreamingCore) SetDeliveryContext(ctx context.Context) { sc.deliveryCtx = ctx }

// GetState returns the current streaming state (for provider access)
func (sc *StreamingCore) GetState() *StreamState {
	return sc.state
}

// SetActivityNotifier registers a callback invoked whenever provider data
// arrives (chunks, content, reasoning, completion). Must be set before the
// provider starts streaming.
func (sc *StreamingCore) SetActivityNotifier(fn func()) {
	sc.notifyActivity = fn
}

func (sc *StreamingCore) activity() {
	if sc.notifyActivity != nil {
		sc.notifyActivity()
	}
	if sc.ctx.Err() == nil && sc.observeActivity != nil {
		sc.observeActivity()
	}
}

// EmitContent sends a content chunk through the message channel
func (sc *StreamingCore) EmitContent(content string) {
	sc.emit(content, messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: content}, sc.state.AppendContent)
}

// EmitAssistantText preserves one output message's identity and phase.
func (sc *StreamingCore) EmitAssistantText(block messages.AssistantText) {
	sc.emit(block.Text, messages.ChatMessage{Role: messages.MessageRoleAssistant, TextBlocks: []messages.AssistantText{block}}, sc.state.AppendContent)
}

// EmitReasoning sends a reasoning/thinking chunk through the message channel
func (sc *StreamingCore) EmitReasoning(reasoning string) {
	sc.emit(reasoning, messages.ChatMessage{Role: messages.MessageRoleAssistant, Reasoning: reasoning}, sc.state.AppendReasoning)
}

// emit sends one streamed chunk, then accumulates it in the state once the
// consumer has taken it. Empty chunks are dropped.
func (sc *StreamingCore) emit(chunk string, msg messages.ChatMessage, accumulate func(string)) {
	if chunk == "" {
		return
	}
	sc.activity()

	select {
	case <-sc.ctx.Done():
		return
	case sc.messageChannel <- msg:
		accumulate(chunk)
	}
}

// EmitError sends an error message through the channel.
//
// When the watchdog (stall or deadline) canceled this stream, the
// cancellation is the story: symptom errors from the aborted read
// (context-cancellation wrappers) are replaced by the watchdog cause, and
// exactly one error message is sent even though the stream context is already
// done — dropping it would let the processor fabricate a successful
// completion from the partial state at channel close.
func (sc *StreamingCore) EmitError(err error) {
	// Once a terminal completion message has already been delivered to the
	// channel, a late watchdog cancellation during body cleanup must not
	// overwrite the finished reply with an error.
	if sc.completed.Load() {
		return
	}
	sendCtx := sc.ctx
	if cause := WatchdogCause(sc.ctx); cause != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			err = cause
		}
		if sc.errorEmitted {
			return
		}
		sendCtx = sc.deliveryCtx
	}

	// A watchdog error must survive provider cancellation, but an abandoned
	// consumer must never leave this send blocked. Only an error the consumer
	// took counts as emitted: one the watchdog cut off mid-send leaves the
	// watchdog's own still to be sent.
	select {
	case <-sendCtx.Done():
		return
	case sc.messageChannel <- errorMessage(err):
		sc.errorEmitted = true
		slog.Debug("streaming_error", "error", err)
	}
}

func errorMessage(err error) messages.ChatMessage {
	msg := messages.ChatMessage{
		Role:    messages.MessageRoleAssistant,
		Content: fmt.Sprintf("Error: %v", err),
	}
	msg.SetError(err)
	return msg
}

// ProcessChunk delegates chunk processing to the adapter
func (sc *StreamingCore) ProcessChunk(chunk any) error {
	if sc.adapter == nil {
		return fmt.Errorf("no adapter configured")
	}
	sc.activity()
	if err := sc.adapter.ProcessChunk(chunk, sc.state); err != nil {
		return err
	}
	sc.emitUsage()
	return nil
}

// emitUsage sends a metadata-only message when the usage the provider has
// reported changed since the last one, so consumers can show usage while the
// response is still streaming. The final message carries the same usage
// again.
func (sc *StreamingCore) emitUsage() {
	msg, version, ok := sc.state.usageMessageSince(sc.lastUsageVersion)
	if !ok {
		return
	}
	select {
	case <-sc.ctx.Done():
	case sc.messageChannel <- msg:
		sc.lastUsageVersion = version
	}
}

// ErrStreamEndedEarly reports a provider stream that closed before its
// terminal event: no stop reason ever arrived, so whatever accumulated is a
// partial reply that must not be persisted as a finished turn.
var ErrStreamEndedEarly = errors.New("stream ended before the provider's terminal event")

// CompleteStream finishes a streamed response. Every provider marks the end
// of a response with a terminal event that carries the stop reason; a stream
// that ends without one has been cut short upstream — a proxy or connection
// dropping it reads as a clean EOF — so an error is emitted instead of a
// partial (or blank) reply presented as complete.
func (sc *StreamingCore) CompleteStream() {
	if sc.state.GetStopReason() == "" {
		sc.EmitError(ErrStreamEndedEarly)
		return
	}
	sc.Complete()
}

// Complete sends the final accumulated message with all metadata. Content
// and reasoning stay empty: both were already streamed.
//
// A reply that carries tool calls is a tool turn whatever the provider's
// finish reason said: several providers (Gemini, Ollama, the Responses API)
// have no tool-use finish reason and report a plain stop. Only a healthy
// finish is promoted; a terminal reason such as a safety stop, a length cut,
// or a malformed call survives, or calls accumulated before it would present
// as an ordinary tool turn.
func (sc *StreamingCore) Complete() {
	if sc.state.ToolCallCount() > 0 {
		switch sc.state.GetStopReason() {
		case "", messages.StopReasonEndTurn:
			sc.state.SetStopReason(messages.StopReasonToolUse)
		}
	}
	sc.complete(messages.ChatMessage{
		Role:       messages.MessageRoleAssistant,
		ToolCalls:  sc.state.GetToolCalls(),
		StopReason: sc.state.GetStopReason(),
	})
}

// CompleteWithContent sends the final message with explicit content, for
// structured output responses that were not streamed.
func (sc *StreamingCore) CompleteWithContent(content string) {
	sc.complete(messages.ChatMessage{
		Role:       messages.MessageRoleAssistant,
		Content:    content,
		StopReason: sc.state.GetStopReason(),
	})
}

// complete attaches the accumulated usage and the adapter's metadata to msg
// and sends it as the stream's final message.
func (sc *StreamingCore) complete(msg messages.ChatMessage) {
	sc.activity()
	sc.state.attachUsage(&msg)
	if sc.adapter != nil {
		sc.adapter.EnrichFinalMessage(&msg, sc.state)
	}

	select {
	case <-sc.ctx.Done():
		return
	case sc.messageChannel <- msg:
		sc.completed.Store(true)
		sc.logCompletionDetails()
	}
}

// SetTokenUsage updates token counts in the state
func (sc *StreamingCore) SetTokenUsage(input, output int) {
	sc.state.SetTokenUsage(input, output)
}

// SetPromptCacheUsage records provider-reported cache token accounting.
func (sc *StreamingCore) SetPromptCacheUsage(read, write int) {
	sc.state.SetPromptCacheUsage(read, write)
}

// SetReportedCost records the provider-billed cost in the state.
func (sc *StreamingCore) SetReportedCost(usd float64) {
	sc.state.SetReportedCost(usd)
}

// SetStopReason updates the stop reason in the state
func (sc *StreamingCore) SetStopReason(reason messages.StopReason) {
	sc.state.SetStopReason(reason)
}

// logCompletionDetails logs streaming completion information for debugging
func (sc *StreamingCore) logCompletionDetails() {
	if !slog.Default().Enabled(sc.ctx, slog.LevelDebug) {
		return
	}
	state := sc.state.Clone()

	contentPreview := state.ResponseContent
	if len(contentPreview) > 200 {
		contentPreview = contentPreview[:200] + "..."
	}

	fields := []any{
		"content_preview", contentPreview,
		"content_length", len(state.ResponseContent),
	}

	if len(state.ToolCalls) > 0 {
		toolInfo := make([]string, len(state.ToolCalls))
		for i, tc := range state.ToolCalls {
			toolInfo[i] = tc.Name
		}
		fields = append(fields,
			"tool_call_count", len(state.ToolCalls),
			"tool_names", toolInfo,
		)
	}

	if state.ReasoningContent != "" {
		fields = append(fields, "reasoning_length", len(state.ReasoningContent))
	}

	if state.InputTokens > 0 || state.OutputTokens > 0 {
		fields = append(fields,
			"input_tokens", state.InputTokens,
			"output_tokens", state.OutputTokens,
		)
	}
	if state.PromptCacheUsageSet {
		fields = append(fields,
			"cache_read_tokens", state.CacheReadInputTokens,
			"cache_write_tokens", state.CacheWriteInputTokens,
		)
	}

	slog.Debug("streaming_completed", fields...)
}

type activityObserverKey struct{}

// WithActivityObserver observes provider data without changing the watchdog's
// notifier. The observer runs on the provider goroutine and must not block.
func WithActivityObserver(ctx context.Context, fn func()) context.Context {
	return context.WithValue(ctx, activityObserverKey{}, fn)
}

func activityObserver(ctx context.Context) func() {
	fn, _ := ctx.Value(activityObserverKey{}).(func())
	return fn
}

// StallError is the cancellation cause recorded when a stream produced no
// provider data for the configured stall timeout. The watchdog bounds
// silence, not total stream length: healthy long generations keep resetting
// it, while a hung connection or an unresponsive provider is cut off.
type StallError struct{ Timeout time.Duration }

func (e *StallError) Error() string {
	return fmt.Sprintf("stream stalled: no data from provider for %s", e.Timeout)
}

// DeadlineError is the cancellation cause recorded when a request exceeded
// its hard wall-clock deadline. Unlike the stall timeout, arriving data does
// not push it out — it caps total call duration, catching endpoints that
// trickle keepalive data forever without ever finishing.
type DeadlineError struct{ Deadline time.Duration }

func (e *DeadlineError) Error() string {
	return fmt.Sprintf("request exceeded the %s deadline", e.Deadline)
}

// WatchdogCause returns the stall or deadline error that canceled ctx, or nil
// when ctx is alive or was canceled for any other reason. These causes must
// be surfaced deterministically: the watchdog canceled the stream itself, so
// no provider error can be relied on to tell the story.
func WatchdogCause(ctx context.Context) error {
	cause := context.Cause(ctx)
	if stall, ok := errors.AsType[*StallError](cause); ok {
		return stall
	}
	if deadline, ok := errors.AsType[*DeadlineError](cause); ok {
		return deadline
	}
	return nil
}
