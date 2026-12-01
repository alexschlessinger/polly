package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/alexschlessinger/pollytool/internal/ids"
	"github.com/alexschlessinger/pollytool/llm/internal/retry"
	"github.com/alexschlessinger/pollytool/llm/streaming"
	"github.com/alexschlessinger/pollytool/messages"
)

// call makes the iteration's model call: it prepares the request, compacting
// the conversation first when the request has outgrown its budget, and
// streams the reply. sent reports whether a request reached the provider. A
// rejection as too long for the context window compacts the conversation by
// summarizing it, and the request is sent again, once.
func (r *agentRun) call(ctx context.Context, iteration int) (*messages.ChatMessage, bool, error) {
	r.errorReported = false
	// Only this run's model/compaction path inherits the observer. Tool
	// contexts can launch independent agents and must not carry it onward.
	var attemptObserver func(ModelAttemptEvent)
	if r.cb != nil {
		attemptObserver = r.cb.OnModelAttempt
	}
	ctx = context.WithValue(ctx, modelAttemptObserverKey{}, attemptObserver)
	ctx = context.WithValue(ctx, modelAttemptIterationKey{}, iteration)
	if r.cb != nil && r.cb.OnRetry != nil {
		ctx = retry.WithObserver(ctx, r.cb.OnRetry)
	}
	req, err := r.prepare(ctx, iteration, false)
	if err != nil {
		return nil, false, err
	}
	ctx = retry.WithBudget(ctx, retry.New(requestRetryPolicy(&req)))
	response, err := r.stream(ctx, &req, iteration)
	var overflow *ContextOverflowError
	if !errors.As(err, &overflow) {
		return response, true, err
	}
	output := r.learnOverflow(overflow, &req)
	r.adapt(RequestAdaptation{Feature: "context", Count: overflow.Input, Message: overflowNote(overflow, output)})
	if req, err = r.prepare(ctx, iteration, output == 0); err != nil {
		if errors.Is(err, errNothingToCompact) {
			r.onError(overflow)
			return nil, true, overflow
		}
		joined := errors.Join(overflow, err)
		if !r.errorReported && !errors.Is(err, context.Canceled) {
			r.onError(joined)
		}
		return nil, true, joined
	}
	response, err = r.stream(ctx, &req, iteration)
	if errors.As(err, &overflow) {
		r.onError(overflow)
	}
	return response, true, err
}

// prepare builds and projects the iteration's request, compacting the
// conversation first when the request comes to more than compactAt of its
// budget, or, with force, because a provider rejected it as too long. A
// request over its budget that no compaction can bring within it fails
// before the first request clears the caller's BeforeFirstRequest gate; the
// gate comes before any compaction calls a model, and input it has not yet
// cleared is never summarized. Staged input is admitted unless force: a
// request sent again in place of a rejected one is no larger.
func (r *agentRun) prepare(ctx context.Context, iteration int, force bool) (CompletionRequest, error) {
	var admitted []messages.ChatMessage
	if !force {
		var err error
		if admitted, err = r.admit(ctx); err != nil {
			return CompletionRequest{}, err
		}
	}
	req, size, err := r.build(ctx, admitted)
	if err != nil {
		return CompletionRequest{}, err
	}
	if force {
		size = max(size, r.rejected)
	}
	budget := req.MaxContextTokens
	var plan compactionPlan
	if force || budget > 0 && size > CompactionPoint(budget) {
		// The input a run's first request answers, which its history ends
		// in, is the turn's new request: no summary may cover it. A resumed
		// run's history ends in its last tool batch instead.
		fresh := !r.began && endsInInput(r.msgs)
		if plan = r.planCompaction(&req, size, force, fresh, admitted...); force && plan.none() {
			return CompletionRequest{}, errNothingToCompact
		}
	}
	if plan.none() && budget > 0 && size > budget {
		return CompletionRequest{}, r.overBudget(size, budget)
	}
	if iteration == 0 && !r.began && r.cb != nil && r.cb.BeforeFirstRequest != nil {
		// The request is known to be sendable; the caller may now commit
		// the input it staged, or decline before any provider tokens are spent.
		if err := r.cb.BeforeFirstRequest(r.lastProjection); err != nil {
			return CompletionRequest{}, err
		}
		// The callback can update a caller-owned tool schema before this
		// request. Refresh the stable shape after that mutation boundary.
		r.state.shape.prepareTools(req.Tools)
	}
	r.began = true
	if !plan.none() {
		// A proposed marker may be withdrawn after projection. Delay observers
		// until that decision, including on errors, so every surviving message
		// is delivered once and no withdrawn index escapes to live display.
		r.deferMessages = true
		defer func() {
			r.deferMessages = false
			r.notifyMessages()
		}()
		// The request fits as it is: a compaction that fails, or a summary
		// too long for its room, costs only the headroom it would have made.
		fits := ctx.Err() == nil && !force && (budget <= 0 || size <= budget)
		uncompacted, stats, before := req, r.lastProjection, size
		sendUncompacted := func(note string) (CompletionRequest, error) {
			r.summaryFailed = true
			r.lastProjection = stats
			r.adapt(RequestAdaptation{Feature: FeatureCompactionFailure, Message: note})
			return uncompacted, r.commitRequest(ctx, &uncompacted, admitted, iteration)
		}
		// Input admitted with the request stays verbatim after a summary:
		// a request carrying it is summarized as a transcript, without it.
		note, err := r.compact(ctx, &req, plan, fits && len(admitted) == 0)
		if err != nil {
			if !fits {
				r.onError(err)
				return CompletionRequest{}, err
			}
			return sendUncompacted(fmt.Sprintf("Compaction failed; sending the request uncompacted: %v", err))
		}
		if req, size, err = r.build(ctx, admitted); err != nil {
			return CompletionRequest{}, err
		}
		if budget := req.MaxContextTokens; budget > 0 && size > budget {
			if !fits || !plan.summarize {
				return CompletionRequest{}, r.overBudget(size, budget)
			}
			// The summary came out longer than planned: withdraw it, though
			// what it cost stays recorded.
			r.withdraw()
			return sendUncompacted("Compaction left the request over its budget; sending it uncompacted")
		}
		if plan.summarize && r.lastProjection.RequestEstimatedTokens >= stats.RequestEstimatedTokens {
			// A smaller rebased bias alone is not a shrinking conversation.
			r.withdraw()
			r.lastProjection = stats
			if !fits {
				err := errors.New("compaction did not reduce the estimated request size")
				r.onError(err)
				return CompletionRequest{}, err
			}
			return sendUncompacted("Compaction did not reduce the request size; sending it uncompacted")
		}
		r.adapt(RequestAdaptation{Feature: FeatureCompaction, Message: fmt.Sprintf("%s · %s → %s tokens", note, groupDigits(before), groupDigits(size))})
	}
	return req, r.commitRequest(ctx, &req, admitted, iteration)
}

// endsInInput reports whether history's last message, internal ones aside,
// is a real user message.
func endsInInput(history []messages.ChatMessage) bool {
	last := lastIndex(history, func(msg messages.ChatMessage) bool { return msg.Role != messages.MessageRoleInternal })
	return last >= 0 && isRealUser(history[last])
}

// admit stages peer input at this provider boundary. It is committed with
// the request that carries it.
func (r *agentRun) admit(ctx context.Context) ([]messages.ChatMessage, error) {
	if r.cb == nil || r.cb.AdmitInput == nil {
		return nil, nil
	}
	admitted, err := r.cb.AdmitInput(ctx)
	if err != nil {
		return nil, err
	}
	for _, msg := range admitted {
		if msg.Role != messages.MessageRoleUser {
			return nil, errors.New("admitted input must be a user message")
		}
	}
	return admitted, nil
}

// build prepares this iteration's request for its model from the run's
// history as requests carry it (contextView) and the admitted input, and
// projects it. It returns the request and its size in the provider's count
// where one covers it (see ProjectionStats.CountedTokens).
func (r *agentRun) build(ctx context.Context, admitted []messages.ChatMessage) (CompletionRequest, int, error) {
	a := r.agent
	sandbox, err := a.tools.SandboxContext()
	if err != nil {
		return CompletionRequest{}, 0, err
	}
	list := r.loopTools()
	caps := resolveRequestCapabilities(ctx, a.client, &r.loopReq)
	viewTools := list
	if caps != nil && caps.Tools != nil && !*caps.Tools {
		// The model takes no tools: the view's notes must not recommend one.
		viewTools = nil
	}
	baseReq := r.loopReq
	baseReq.Tools = list
	msgs := contextViewWithExtra(r.msgs, r.projectionTools(viewTools), len(admitted)+1)
	if a.config.DisableTools && (caps == nil || caps.Tools == nil || *caps.Tools) {
		msgs = FlattenToolHistory(msgs)
	}
	if len(admitted) > 0 {
		msgs = append(msgs, admitted...)
	}
	msgs = withModelContextInPlace(msgs, baseReq.Model)
	msgs = withSandboxContextInPlace(msgs, sandbox)
	baseReq.Messages = msgs
	prepared, notes, err := prepareWithCapabilities(&baseReq, caps, !r.summaryOnly && (a.config.RequireResponseToolSuccess || a.config.ResponseTool != ""))
	if err != nil {
		return CompletionRequest{}, 0, err
	}
	req := *prepared
	limit := a.limit(routeOf(&req))
	learned := limit.budget > 0 && (req.MaxContextTokens <= 0 || req.MaxContextTokens > limit.budget)
	if learned {
		req.MaxContextTokens = limit.budget
	}
	if limit.output > 0 && (req.MaxTokens <= 0 || req.MaxTokens > limit.output) {
		req.MaxTokens = limit.output
	}
	for _, note := range notes {
		if a.firstNote(req.Model, note) {
			r.adapt(note)
		}
	}
	// Preparation may have rewritten media to text and changed the system
	// prompts the prompt-cache key covers.
	r.state.images.omit = req.Capabilities != nil && omitsImages(*req.Capabilities)
	r.state.shape.reseed(req.Messages)
	r.state.shape.prepareTools(req.Tools)
	projected, stats, err := projectCompletionRequestOwned(ctx, &req, a.artifactStore, r.state, true)
	if err != nil {
		r.onError(err)
		return CompletionRequest{}, 0, err
	}
	req.Messages = projected
	// Admitted input is user messages only: the last reply is in r.msgs.
	stats.CountedTokens, stats.Counted = r.countTokens(r.msgs, &req, stats.RequestEstimatedTokens, admitted...)
	stats.Budget, stats.MaxTokens, stats.Learned = req.MaxContextTokens, req.MaxTokens, learned
	if req.Capabilities != nil {
		stats.Window = req.Capabilities.ContextWindow()
	}
	r.lastProjection = stats
	return req, stats.CountedTokens, nil
}

var emptyCheckpointMessages = []messages.ChatMessage{}

// commitRequest commits req, known to be sendable: it checkpoints the
// generated prefix with the admitted input, commits that input, derives the
// prompt-cache key and reports the projection.
func (r *agentRun) commitRequest(ctx context.Context, req *CompletionRequest, admitted []messages.ChatMessage, iteration int) error {
	// Admission is persisted before append observes it. Stamp the candidate
	// now so both boundaries receive exactly the same identities.
	if len(admitted) > 0 {
		admitted = cloneMessages(admitted)
		for i := range admitted {
			ensureDisplayID(&admitted[i])
		}
	}
	if r.cb != nil && r.cb.Checkpoint != nil {
		r.syncCheckpointSnapshots()
		base := len(r.generatedSnapshots)
		for i := range admitted {
			r.generatedSnapshots = append(r.generatedSnapshots, admitted[i].Clone())
		}
		candidate := emptyCheckpointMessages
		if n := len(r.generatedSnapshots); n > 0 {
			// Cap at n so a callback appending to Generated cannot write into
			// r.generatedSnapshots' spare capacity.
			candidate = r.generatedSnapshots[:n:n]
		}
		if err := r.cb.Checkpoint(ctx, AgentCheckpoint{Generated: candidate, Iterations: iteration, Request: true}); err != nil {
			// Clip without clearing past base so a failed admission is dropped
			// from snapshots without clobbering any slice the callback retained.
			r.generatedSnapshots = slices.Clip(r.generatedSnapshots[:base])
			return err
		}
		r.persisted = len(candidate)
	}
	if len(admitted) > 0 {
		r.append(admitted...)
		r.agent.indexArtifactMessages(admitted)
	}
	r.keyPromptCache(req)
	if r.cb != nil && r.cb.OnRequestProjection != nil {
		r.cb.OnRequestProjection(iteration, r.lastProjection)
	}
	return nil
}

// keyPromptCache derives req's prompt-cache key from the run's stable
// request shape, unless the caller gave one.
func (r *agentRun) keyPromptCache(req *CompletionRequest) {
	if req.PromptCacheKey != "" {
		return
	}
	if key, err := derivePromptCacheKey(req, r.msgs, r.state.shape); err == nil {
		req.PromptCacheKey = key
	} else {
		slog.Debug("prompt_cache_key_omitted", "error", err)
	}
}

// stream retries only the current model request, never admission, persistence
// or tool execution. Failed output is provisional: a host must explicitly
// support separating it before the same request can be sent again. HTTP and
// stream failures consume one recovery budget. Only the final error is reported.
func (r *agentRun) stream(ctx context.Context, iterReq *CompletionRequest, iteration int) (*messages.ChatMessage, error) {
	budget := retry.FromContext(ctx)
	if budget == nil {
		budget = retry.New(requestRetryPolicy(iterReq))
		ctx = retry.WithBudget(ctx, budget)
	}
	if r.cb != nil && r.cb.OnRetry != nil {
		ctx = retry.WithObserver(ctx, r.cb.OnRetry)
	}
	var response *messages.ChatMessage
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r.cb != nil && r.cb.OnModelRequest != nil {
			r.cb.OnModelRequest(iteration, attempt)
		}
		reply, shown, usage, err := r.agent.processAttempt(ctx, iterReq, r.cb, iteration, attempt)
		if err == nil {
			response = reply
			break
		}
		// Keep reported spend, but never failed text, tool arguments, or replay
		// state. Missing usage stays missing rather than becoming a zero bill.
		if len(usage.Metadata) > 1 {
			r.append(usage)
			r.promptCache.ReadInputTokens += usage.GetCacheReadInputTokens()
			r.promptCache.WriteInputTokens += usage.GetCacheWriteInputTokens()
		}
		var reported streamEventError
		providerError := errors.As(err, &reported)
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
		var exhausted *RetryExhaustedError
		recoverable := transientStreamError(reported.err) || errors.As(reported.err, &exhausted)
		if !recoverable || shown && !canReset {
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
	r.promptCache.ReadInputTokens += response.GetCacheReadInputTokens()
	r.promptCache.WriteInputTokens += response.GetCacheWriteInputTokens()
	// The next request is sized by the provider's count of this one and how
	// far its estimate moved from this one's (see countedTokens).
	response.SetRequestEstimate(r.lastProjection.RequestEstimatedTokens)
	response.Metadata[messages.MetadataKeyRequestEstimateRoute] = requestEstimateRoute(iterReq)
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
	prepared, _, err := Prepare(ctx, a.client, req, false)
	if err != nil {
		return nil, err
	}
	budget := retry.New(requestRetryPolicy(prepared))
	ctx = retry.WithBudget(ctx, budget)
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		reply, _, usage, err := a.processAttempt(ctx, prepared, nil, 0, attempt)
		if err == nil {
			return reply, nil
		}
		if failed != nil && len(usage.Metadata) > 1 {
			failed(usage)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var reported streamEventError
		if !errors.As(err, &reported) {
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
func (a *Agent) processAttempt(ctx context.Context, req *CompletionRequest, cb *AgentCallbacks, iteration, attempt int) (*messages.ChatMessage, bool, messages.ChatMessage, error) {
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
	events := a.client.ChatCompletionStream(attemptCtx, req, messages.NewStreamProcessor())
	reply, shown, err := a.processEvents(ctx, events, &callbacks)
	finishAttempt(reply, err)
	if err == nil && reply != nil {
		owned := reply.Clone()
		setDisplayID(&owned, displayID)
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
func (a *Agent) processEvents(ctx context.Context, events <-chan *messages.StreamEvent, cb *AgentCallbacks) (*messages.ChatMessage, bool, error) {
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
	var classified interface{ Retryable() bool }
	if errors.As(err, &classified) {
		return classified.Retryable()
	}
	var stall *streaming.StallError
	if errors.As(err, &stall) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, streaming.ErrStreamEndedEarly) {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	// A read on the established connection that failed or timed out.
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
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
