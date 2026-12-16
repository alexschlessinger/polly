package llm

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/llm/internal/retry"
	"github.com/alexschlessinger/pollytool/llm/streaming"
	"github.com/alexschlessinger/pollytool/messages"
)

func requestRetryPolicy(req *CompletionRequest) RetryPolicy {
	if req.RetryPolicy != nil {
		return *req.RetryPolicy
	}
	return DefaultRetryPolicy()
}

// ModelAttemptEvent is a local observation, not a provider request identifier.
// Finished distinguishes the terminal observation from the start. Err is the
// stream error, or the context's typed cause when cancellation ended the call.
// Iteration and Attempt are zero-based; compaction attempts have their own
// attempt counter within the enclosing conversation iteration.
type ModelAttemptEvent struct {
	ID         string
	Model      string
	Purpose    string // conversation or compaction
	Iteration  int
	Attempt    int
	At         time.Time
	Finished   bool
	Canceled   bool // the enclosing context, rather than only the stream, ended
	Err        error
	StopReason messages.StopReason
}

type modelAttemptObserverKey struct{}
type modelAttemptIterationKey struct{}
type modelAttemptPurposeKey struct{}

func observeModelAttempt(ctx context.Context, req *CompletionRequest, cb *AgentCallbacks, id string, iteration, attempt int) func(*messages.ChatMessage, error) {
	observer, _ := ctx.Value(modelAttemptObserverKey{}).(func(ModelAttemptEvent))
	if observer == nil && cb != nil {
		observer = cb.OnModelAttempt
	}
	if observer == nil {
		return func(*messages.ChatMessage, error) {}
	}
	purpose, _ := ctx.Value(modelAttemptPurposeKey{}).(string)
	if purpose == "" {
		purpose = "conversation"
	} else if enclosing, ok := ctx.Value(modelAttemptIterationKey{}).(int); ok {
		iteration = enclosing
	}
	event := ModelAttemptEvent{ID: id, Model: req.Model, Purpose: purpose, Iteration: iteration, Attempt: attempt, At: time.Now().UTC()}
	observer(event)
	return func(reply *messages.ChatMessage, err error) {
		event.At, event.Finished, event.Err = time.Now().UTC(), true, err
		if ctx.Err() != nil {
			event.Canceled = true
			event.Err = context.Cause(ctx)
		}
		if reply != nil {
			event.StopReason = reply.StopReason
		}
		observer(event)
	}
}

// stream retries only the current model request, never admission, persistence
// or tool execution. Failed output is provisional: a host must explicitly
// support separating it before the same request can be sent again. HTTP and
// stream failures consume one recovery budget. Only the final error is reported.
func (r *agentRun) stream(ctx context.Context, iterReq *CompletionRequest, iteration int) (*messages.ChatMessage, error) {
	budget := retry.FromContext(ctx)
	var response *messages.ChatMessage
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r.cb != nil && r.cb.OnModelRequest != nil {
			r.cb.OnModelRequest(iteration, attempt)
		}
		reply, shown, usage, err := r.agent.processAttempt(ctx, r.client, iterReq, r.cb, iteration, attempt)
		if err == nil {
			response = reply
			break
		}
		// Keep reported spend, but never failed text, tool arguments, or replay
		// state. Missing usage stays missing rather than becoming a zero bill.
		if len(usage.Metadata) > 1 {
			r.append(usage)
			r.addPromptCacheUsage(usage)
		}
		reported, providerError := errors.AsType[streamEventError](err)
		if providerError {
			err = reported.err
		}
		canReset := r.cb != nil && r.cb.OnAttemptAborted != nil
		if canReset {
			// Terminal failures own provisional output too. Separate it before
			// returning so saved progress cannot make this attempt look durable.
			r.cb.OnAttemptAborted(iteration, attempt, err)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !providerError {
			return nil, err
		}
		if overflow, ok := contextOverflow(reported.err); ok && !shown {
			return nil, overflow
		}
		if !transientStreamError(reported.err) || shown && !canReset {
			r.onError(reported.err)
			return nil, reported.err
		}
		slog.Debug("stream_retry", "iteration", iteration, "attempt", attempt+1, "error", reported.err)
		if waitErr := budget.Wait(retry.WithSource(ctx, "stream"), reported.err, -1); waitErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			r.onError(waitErr)
			return nil, waitErr
		}
	}
	if r.cb != nil && r.cb.OnIterationUsage != nil {
		r.cb.OnIterationUsage(iteration, response.GetInputTokens(), response.GetOutputTokens())
	}
	r.addPromptCacheUsage(*response)
	// The next request is sized by the provider's count of this one and how
	// far its estimate moved from this one's (see countedTokens).
	response.SetRequestEstimate(r.lastProjection.RequestEstimatedTokens)
	response.Metadata[messages.MetadataKeyRequestEstimateRoute] = r.state.scope.requestEstimateRoute(iterReq)
	r.rejected = 0 // this successful response supersedes the rejected request

	// Ensure content is never null — some providers reject null content in history
	if response.Content == "" && len(response.ToolCalls) == 0 && len(response.TextBlocks) == 0 {
		response.Content = " "
	}
	return response, nil
}

// complete makes a model call outside the conversation, such as a summary:
// req, prepared for its model, streamed without showing anything, and sent
// again after a transport failure as stream sends a conversation's request.
func (a *Agent) complete(ctx context.Context, req *CompletionRequest, failed func(messages.ChatMessage)) (*messages.ChatMessage, error) {
	ctx = context.WithValue(ctx, modelAttemptPurposeKey{}, "compaction")
	client := a.currentClient()
	prepared, _, err := Prepare(ctx, client, req, false)
	if err != nil {
		return nil, err
	}
	budget := retry.New(requestRetryPolicy(prepared))
	ctx = retry.WithBudget(ctx, budget)
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		reply, _, usage, err := a.processAttempt(ctx, client, prepared, nil, 0, attempt)
		if err == nil {
			return reply, nil
		}
		if failed != nil && len(usage.Metadata) > 1 {
			failed(usage)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		reported, ok := errors.AsType[streamEventError](err)
		if !ok {
			return nil, err
		}
		if !transientStreamError(reported.err) {
			return nil, reported.err
		}
		if err := budget.Wait(retry.WithSource(ctx, "stream"), reported.err, -1); err != nil {
			return nil, err
		}
	}
}

// processAttempt owns a fresh processor, provider context and usage snapshot.
// Canceling it before the next send prevents abandoned producers from retaining
// a connection or delivering stale output. Only processEvents invokes display
// callbacks; draining a failed stream never forwards its remaining events.
func (a *Agent) processAttempt(ctx context.Context, client LLM, req *CompletionRequest, cb *AgentCallbacks, iteration, attempt int) (*messages.ChatMessage, bool, messages.ChatMessage, error) {
	attemptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if cb != nil && cb.OnStreamActivity != nil {
		attemptCtx = streaming.WithActivityObserver(attemptCtx, func() {
			if attemptCtx.Err() == nil {
				cb.OnStreamActivity(iteration, attempt)
			}
		})
	}
	var callbacks AgentCallbacks
	if cb != nil {
		callbacks = *cb
	}
	usage := (messages.ChatMessage{}).UsageRecord()
	progress := callbacks.OnUsageProgress
	callbacks.OnUsageProgress = func(u UsageUpdate) {
		usage.SetTokenUsage(u.InputTokens, u.OutputTokens)
		usage.SetPromptCacheUsage(u.CacheReadInputTokens, u.CacheWriteInputTokens)
		if u.CostReported {
			usage.SetReportedCost(u.ReportedCostUSD)
		}
		if progress != nil {
			progress(u)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, false, usage, err
	}
	displayID := ids.New()
	finishAttempt := observeModelAttempt(ctx, req, &callbacks, displayID, iteration, attempt)
	if callbacks.OnMessageStart != nil {
		callbacks.OnMessageStart(displayID)
	}
	events := client.ChatCompletionStream(attemptCtx, req, messages.NewStreamProcessor())
	reply, shown, err := a.processEvents(ctx, events, &callbacks)
	finishAttempt(reply, err)
	if err == nil && reply != nil {
		owned := reply.Clone()
		// owned.Metadata is already freshly cloned by reply.Clone().
		if displayID != "" {
			if owned.Metadata == nil {
				owned.Metadata = make(map[string]any, 1)
			}
			owned.Metadata[messages.MetadataKeyDisplayID] = displayID
		}
		for i := range owned.ToolCalls {
			owned.ToolCalls[i].DisplayID = ids.New()
		}
		reply = &owned
	}
	return reply, shown, usage, err
}

// processEvents drains one provider stream. The second result reports whether
// a reasoning, commentary, or content delta was handed to a callback: replay
// after displayed output requires explicit attempt recovery. On cancellation,
// buffered events from custom providers are drained while the producer shuts down.
func (*Agent) processEvents(ctx context.Context, events <-chan *messages.StreamEvent, cb *AgentCallbacks) (*messages.ChatMessage, bool, error) {
	var response *messages.ChatMessage
	shown := false
	// Bank each observed reasoning interval until commentary, answer text, or
	// completion. Reasoning can resume after either kind of text; intervening
	// text time is not thinking time. Store the total for transcript replay.
	var thinkingStart time.Time
	var thinkingDuration time.Duration
	stopThinking := func() {
		if !thinkingStart.IsZero() {
			thinkingDuration += time.Since(thinkingStart)
			thinkingStart = time.Time{}
		}
	}

read:
	for {
		var event *messages.StreamEvent
		select {
		case <-ctx.Done():
			go drainAbandonedEvents(events)
			return nil, shown, ctx.Err()
		case next, ok := <-events:
			if !ok {
				break read
			}
			event = next
		}

		switch event.Type {
		case messages.EventTypeReasoning:
			if thinkingStart.IsZero() {
				thinkingStart = time.Now()
			}
			if cb != nil && cb.OnReasoning != nil {
				shown = true
				cb.OnReasoning(event.Content)
			}
		case messages.EventTypeCommentary:
			stopThinking()
			if cb != nil && cb.OnCommentary != nil && event.Text != nil {
				shown = true
				cb.OnCommentary(*event.Text, event.TextStart)
			}
		case messages.EventTypeContent:
			stopThinking()
			if cb != nil && cb.OnContent != nil {
				shown = true
				cb.OnContent(event.Content)
			}
		case messages.EventTypeUsage:
			if cb != nil && cb.OnUsageProgress != nil {
				cb.OnUsageProgress(UsageUpdate{
					InputTokens:           event.InputTokens,
					OutputTokens:          event.OutputTokens,
					CacheReadInputTokens:  event.CacheReadTokens,
					CacheWriteInputTokens: event.CacheWriteTokens,
					ReportedCostUSD:       event.CostUSD,
					CostReported:          event.CostReported,
				})
			}
		case messages.EventTypeComplete:
			stopThinking()
			response = event.Message
			if response != nil && thinkingDuration > 0 {
				response.SetThinkingDuration(thinkingDuration)
			}
		case messages.EventTypeError:
			go drainAbandonedEvents(events)
			return nil, shown, streamEventError{event.Error}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, shown, err
	}
	if response == nil {
		return nil, shown, errors.New("no response received from LLM")
	}

	return response, shown, nil
}

// streamEventError marks an error the provider reported through the event
// stream, as opposed to cancellation or a stream that closed without a reply.
// Only these reach OnError, and only these are candidates for a re-send.
type streamEventError struct{ err error }

func (e streamEventError) Error() string { return e.err.Error() }
func (e streamEventError) Unwrap() error { return e.err }

// transientStreamError reports the transport failures worth re-sending: a
// connection the peer or a proxy dropped, and a body that ended early. A
// provider's own refusal (a rejected request, a content policy, an exhausted
// quota) is not transient and must surface on the first attempt, and neither
// is a request that never got a response: the request layer already retried
// that, and reports it as a *url.Error.
func transientStreamError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if classified, ok := errors.AsType[interface {
		error
		Retryable() bool
	}](err); ok {
		return classified.Retryable()
	}
	if _, ok := errors.AsType[*streaming.StallError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*url.Error](err); ok {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, streaming.ErrStreamEndedEarly) {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	// A read on the established connection that failed or timed out.
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return true
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return true
	}
	// net/http keeps its HTTP/2 error types unexported: a stream the peer
	// reset, or a connection it closed with GOAWAY, is known by its message.
	msg := err.Error()
	return strings.Contains(msg, "stream error:") || strings.Contains(msg, "GOAWAY") || strings.Contains(msg, "http2: client connection lost")
}

// drainAbandonedEvents consumes an abandoned event stream until it closes, so the
// processor and provider goroutines feeding it can finish instead of blocking
// on a channel nobody reads.
func drainAbandonedEvents(events <-chan *messages.StreamEvent) {
	for range events {
	}
}
