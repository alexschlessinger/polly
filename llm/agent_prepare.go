package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/alexschlessinger/pollytool/llm/internal/retry"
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
	req, err := r.prepare(ctx, iteration, false, true)
	if err != nil {
		return nil, false, err
	}
	ctx = retry.WithBudget(ctx, retry.New(requestRetryPolicy(&req)))
	response, err := r.stream(ctx, &req, iteration)
	overflow, isOverflow := errors.AsType[*ContextOverflowError](err)
	if !isOverflow {
		return response, true, err
	}
	output := r.learnOverflow(overflow, &req)
	r.adapt(RequestAdaptation{Feature: "context", Count: overflow.Input, Message: overflowNote(overflow, output)})
	// Never admit new staged input on an overflow resend, even when cutting
	// MaxTokens alone suffices (output > 0, force == false).
	if req, err = r.prepare(ctx, iteration, output == 0, false); err != nil {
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
	if overflow, ok := errors.AsType[*ContextOverflowError](err); ok {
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
// cleared is never summarized. Staged input is admitted only when admit is
// true: a request sent again in place of a rejected one is no larger.
func (r *agentRun) prepare(ctx context.Context, iteration int, force, admit bool) (CompletionRequest, error) {
	var admitted []messages.ChatMessage
	if admit {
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
			r.withdraw()
			r.lastProjection = stats
			return CompletionRequest{}, err
		}
		if budget := req.MaxContextTokens; budget > 0 && size > budget {
			if fits && plan.summarize {
				// The summary came out longer than planned: withdraw it,
				// though what it cost stays recorded.
				r.withdraw()
				return sendUncompacted("Compaction left the request over its budget; sending it uncompacted")
			}
			// The request fails either way, with the post-compaction
			// projection that explains overBudget. A clear, or a summary that
			// shrank the estimate, stays: the next run starts from it rather
			// than paying for the same summary again. Unlike Compact, which
			// withdraws any marker it cannot fit. A summary that grew the
			// estimate is no progress, whatever a rebased bias made of size.
			if plan.summarize && r.lastProjection.RequestEstimatedTokens >= stats.RequestEstimatedTokens {
				r.withdraw()
			}
			return CompletionRequest{}, r.overBudget(size, budget)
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
	caps := resolveRequestCapabilities(ctx, r.client, &r.loopReq)
	viewTools := list
	if disablesTools(caps) {
		// The model takes no tools: the view's notes must not recommend one.
		viewTools = nil
	}
	baseReq := r.loopReq
	baseReq.Tools = list
	msgs := contextViewWithCache(r.msgs, r.projectionTools(viewTools), len(admitted)+1, &r.state.compaction)
	if a.shouldFlattenDisabledTools(caps) {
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
	limit := r.limits.get(routeOf(&req))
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
	r.state.images.Omit = req.Capabilities != nil && omitsImages(*req.Capabilities)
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
