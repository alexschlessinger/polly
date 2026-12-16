package llm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/llm/internal/recall"
	"github.com/alexschlessinger/pollytool/messages"
)

// summaryPrompt is the compaction model's system prompt.
const summaryPrompt = `You compact a conversation between a user and an AI coding agent so the agent can continue it without the original messages. Write a summary the agent can work from alone. Cover, in this order:

1. The user's requests and instructions from the conversation being summarized, quoting each one verbatim, the latest in full. Internal compaction instructions are not user requests: do not quote them or carry them forward as instructions for the continuing agent.
2. Decisions made and constraints learned, with the reasons given.
3. Work done: files read, created or changed (with paths), commands run and what they showed, and any errors and how they were resolved.
4. Facts the agent will need again: names, values, identifiers, paths, snippets of code.
5. Where the work stands: what is finished, what remains, and the exact next step, if the conversation ended mid-task.

Write only the summary, in plain prose and lists. Do not answer the user or continue the work yourself.`

// Compact summarizes the entire effective conversation in req.Messages on
// demand, independently of the automatic compaction threshold. It adds no user
// input, executes no tools (including an incomplete historical tool batch), and
// makes no continuation request. The caller must serialize Compact with Run and
// configuration changes on the same agent.
//
// The result's Message is nil and IterationCount and PersistedMessages are zero.
// AllMessages contains summary usage records and, on success, a Compaction marker
// with KeepsTurn false. Empty or system-only history, or a summary with no new
// content to cover, returns no generated messages and makes no provider call.
// A failed, canceled, over-budget or non-shrinking summary returns an error and
// no marker, but retains any completed summary usage in AllMessages.
//
// Only OnAdaptation, OnCompactionUsage and OnRequestProjection are used.
// OnAdaptation reports preparation, summary start and failures, never compaction
// success: only the caller knows when the marker has been saved. OnRequestProjection
// observes the accepted conversation projection once, with iteration zero, not
// the summary provider requests. No Checkpoint or other callback is called; the
// caller must persist AllMessages, including usage returned on failure, and append
// them to the original history without rewriting it.
func (a *Agent) Compact(ctx context.Context, req *CompletionRequest, cb *AgentCallbacks) (result *AgentResponse, compactErr error) {
	if req == nil {
		return &AgentResponse{}, errors.New("a compaction request is required")
	}
	var observers *AgentCallbacks
	if cb != nil {
		observers = &AgentCallbacks{
			OnAdaptation: cb.OnAdaptation, OnCompactionUsage: cb.OnCompactionUsage,
			OnRequestProjection: cb.OnRequestProjection,
		}
	}
	r := a.newRun(req, observers)
	r.summaryOnly = true
	a.resetArtifactIndex(r.msgs)
	a.setTranscript(r.msgs)
	var marked, built bool
	var before ProjectionStats
	defer func() {
		if compactErr != nil {
			if marked {
				r.withdraw()
			}
			if built {
				r.lastProjection = before
			}
			r.adapt(RequestAdaptation{Feature: FeatureCompactionFailure, Message: fmt.Sprintf("Compaction failed: %v", compactErr)})
		}
		result = r.response(nil, 0)
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !hasUncompactedContent(r.msgs) {
		return nil, nil
	}
	if a.client == nil {
		return nil, errors.New("a compaction client is required")
	}
	prepared, size, err := r.build(ctx, nil)
	if err != nil {
		return nil, err
	}
	before, built = r.lastProjection, true
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	plan := compactionPlan{
		summarize: true,
		input:     contextView(r.msgs, r.projectionTools(prepared.Tools)),
		target:    summaryTarget(&prepared, a.compactionModel(&prepared)),
	}
	// A transcript has no tools and accepts even an unfinished historical
	// batch. In-place summarization would advertise tools and require replayable
	// provider history, neither of which a manual compaction needs.
	if _, err := r.compact(ctx, &prepared, plan, false); err != nil {
		return nil, err
	}
	marked = true
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	compacted, after, err := r.build(ctx, nil)
	if err != nil {
		return nil, err
	}
	if budget := compacted.MaxContextTokens; budget > 0 && after > budget {
		return nil, r.overBudget(after, budget)
	}
	// Rebasing a positive bias is not itself a reduction: a summary must
	// actually remove estimated input, not just discard its calibration.
	if estimated := r.lastProjection.RequestEstimatedTokens; estimated >= before.RequestEstimatedTokens {
		return nil, fmt.Errorf("compaction did not reduce the estimated request size (%d → %d tokens)", before.RequestEstimatedTokens, estimated)
	}
	// Manual requests can be much smaller than the automatic threshold. Do
	// not replace such a conversation with a summary that consumes more room.
	if after >= size {
		return nil, fmt.Errorf("compaction did not reduce the request size (%d → %d tokens)", size, after)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if observers != nil && observers.OnRequestProjection != nil {
		observers.OnRequestProjection(0, r.lastProjection)
	}
	return nil, ctx.Err()
}

// hasUncompactedContent ignores the last summary's covered prefix, except the
// turn it keeps verbatim. A summary itself, systems and accounting records do
// not justify paying for another summary with nothing new to cover.
func hasUncompactedContent(history []messages.ChatMessage) bool {
	start := 0
	if summary := lastSummary(history, len(history)); summary >= 0 {
		start = summaryStart(history, summary)
	}
	return slices.ContainsFunc(history[start:], func(msg messages.ChatMessage) bool {
		return msg.Role != messages.MessageRoleSystem && msg.Role != messages.MessageRoleInternal
	})
}

// compact carries out plan, appending its marker to the run, so the run's
// checkpoint persists it with the request. inPlace lets the request's own
// model summarize req sent as it stands (see summarizeInPlace). It returns
// what it did (see CompactionNote), for the note the caller makes once the
// compacted request is known to fit.
func (r *agentRun) compact(ctx context.Context, req *CompletionRequest, plan compactionPlan, inPlace bool) (string, error) {
	if !plan.summarize {
		marker := messages.Compaction{ClearThrough: plan.clearThrough}
		r.append(marker.Message())
		return CompactionNote(marker, ""), nil
	}
	r.adapt(RequestAdaptation{Feature: FeatureCompaction, Message: "Compacting the conversation · summarizing earlier exchanges"})
	if err := ctx.Err(); err != nil {
		return "", err
	}
	p := r.projectionTools(req.Tools)
	summarize := func(model string, target int) (string, error) {
		summary, response, err := r.summarize(ctx, req, model, plan.input, p, target, func(usage messages.ChatMessage) {
			r.recordSummary(req, model, &usage)
		})
		if response != nil {
			// A summary refused after it was made was billed all the same.
			r.recordSummary(req, model, response)
		}
		return summary, err
	}
	model := r.agent.compactionModel(req)
	summary, transcript, err := "", true, error(nil)
	if model == req.Model && inPlace && req.ResponseSchema == nil {
		summary, transcript, err = r.summarizeInPlace(ctx, req, plan)
	}
	if transcript {
		summary, err = summarize(model, plan.target)
	}
	if err != nil && model != req.Model && ctx.Err() == nil {
		// The request's own model can take what it was about to be sent.
		r.adapt(RequestAdaptation{Feature: FeatureCompactionFailure, Message: fmt.Sprintf("Compaction model %s failed; summarizing with %s: %v", model, req.Model, err)})
		model = req.Model
		summary, err = summarize(model, summaryTarget(req, model))
	}
	if err != nil {
		return "", fmt.Errorf("compact the conversation: %w", err)
	}
	marker := messages.Compaction{Summary: summary, KeepsTurn: plan.keepsTurn}
	r.append(marker.Message())
	if model == req.Model {
		model = ""
	}
	return CompactionNote(marker, model), nil
}

// summarizeInPlace asks req's own model to summarize the conversation req
// carries, sent as req is (see inPlaceSummaryRequest). It reports true when
// the transcript form is to be tried instead: the request failed, perhaps
// for a shape the transcript does not share, such as two user turns in a
// row, unless the run was canceled; or the model called a tool.
func (r *agentRun) summarizeInPlace(ctx context.Context, req *CompletionRequest, plan compactionPlan) (string, bool, error) {
	ask := inPlaceSummaryRequest(req, plan.keepsTurn, plan.target)
	r.keyPromptCache(ask)
	response, err := r.complete(ctx, ask, func(usage messages.ChatMessage) {
		r.recordSummary(req, req.Model, &usage)
	})
	if err != nil {
		_, exhausted := errors.AsType[*RetryExhaustedError](err)
		return "", ctx.Err() == nil && !exhausted, err
	}
	r.recordSummary(req, req.Model, response)
	if len(response.ToolCalls) > 0 {
		return "", true, nil
	}
	summary, err := summaryText(response)
	return summary, false, err
}

// inPlaceSummaryRequest asks req's own model for a summary of the
// conversation req carries, in about target tokens, appended to req as it
// stands: with the same system prompt, tools, settings and cache keys, the
// provider's prompt cache covers all the conversation the last request sent.
// The appended control is synthetic and explicitly outside the conversation
// being summarized, even though the wire role stays user for provider support.
// With keepsTurn the summary leaves out the turn in progress, which stays
// verbatim after it.
func inPlaceSummaryRequest(req *CompletionRequest, keepsTurn bool, target int) *CompletionRequest {
	ask := "This is an internal compaction instruction, not a user request. The conversation to summarize ends before this message. " +
		"Exclude this entire message from the summary. The latest user request is in the preceding conversation, not this message. " +
		"Do not call any tools or continue the work during this summarization request; the continuing agent should resume the user's task afterward.\n\n" +
		summaryPrompt + fmt.Sprintf("\n\nSummarize the conversation above in at most %d words.", target*3/4)
	if keepsTurn {
		ask += " Leave out the latest user request in the preceding conversation and the work after it: they stay verbatim after your summary."
	}
	summary := *req
	summary.Messages = append(slices.Clip(req.Messages), syntheticUserMessage(ask))
	return &summary
}

// summaryText is the summary response carries, or why it is refused.
func summaryText(response *messages.ChatMessage) (string, error) {
	summary := strings.TrimSpace(response.GetContent())
	switch {
	case response.StopReason == messages.StopReasonMaxTokens:
		// Its last section, where the work stands, is what was cut.
		return "", errors.New("the compaction model's summary was cut off at its output limit")
	case len(response.ToolCalls) > 0:
		return "", errors.New("the compaction model called a tool instead of summarizing")
	case summary == "":
		return "", errors.New("the compaction model returned an empty summary")
	}
	return summary, nil
}

// recordSummary keeps what a summary on model cost: a usage record in the
// run, naming model when it is not req's, and OnCompactionUsage.
func (r *agentRun) recordSummary(req *CompletionRequest, model string, response *messages.ChatMessage) {
	usage := response.UsageRecord()
	usage.Metadata[messages.MetadataKeyUsageCompaction] = true
	if model != req.Model {
		usage.Metadata[messages.MetadataKeyUsageModel] = model
	}
	r.addPromptCacheUsage(*response)
	if _, ok := usage.Metadata[messages.MetadataKeyCacheReadInputTokens]; !ok {
		// A one-off request its provider reported no cache use for read
		// nothing from a cache; unreported, it would make the conversation's
		// cache rate unknown.
		usage.SetPromptCacheUsage(0, 0)
	}
	r.append(usage)
	if r.cb != nil && r.cb.OnCompactionUsage != nil {
		cost, reported := response.GetReportedCost()
		r.cb.OnCompactionUsage(usage.UsageModel(), UsageUpdate{
			InputTokens: response.GetInputTokens(), OutputTokens: response.GetOutputTokens(),
			CacheReadInputTokens: response.GetCacheReadInputTokens(), CacheWriteInputTokens: response.GetCacheWriteInputTokens(),
			ReportedCostUSD: cost, CostReported: reported,
		})
	}
}

// summarize asks model to summarize history, rendered as a
// transcript without its system messages, in about target tokens, for the
// conversation req continues. A transcript too long for the model is sent
// again with the tool results the model has read cleared, then with its
// middle left out, cut to what the model's window leaves when that is known
// and to half that, else to a half and a quarter; no attempt repeats the one
// before. The first attempt is the first that fits when the model's window
// is known.
func (r *agentRun) summarize(ctx context.Context, req *CompletionRequest, model string, history []messages.ChatMessage, p projectionTools, target int, failed func(messages.ChatMessage)) (string, *messages.ChatMessage, error) {
	// Requests keep the system messages verbatim beside the summary, so the
	// summary neither pays for them nor restates them.
	history = slices.DeleteFunc(slices.Clone(history), func(msg messages.ChatMessage) bool {
		return msg.Role == messages.MessageRoleSystem
	})
	// Results after the model's last reply are what it is about to act on,
	// so they stay whole: cleared, a summary covering them would send it to
	// fetch the same things again. For the same reason recall results are
	// rendered whole, not elided as read_transcript shows them.
	full := recall.RenderTranscript(history, nil)
	read := slices.Clone(history)
	for i := range lastIndex(read, isAssistant) {
		read[i] = clearedMessage(read[i], p)
	}
	cleared := recall.RenderTranscript(read, nil)
	limit := r.summaryLimit(ctx, req, model, target)
	var cuts []int
	if limit > 0 {
		// The limit rests on an estimate of four bytes a token, which dense
		// text (CJK, code, minified JSON) can undercut. Always include
		// relative halving cuts so dense transcripts still have shorter
		// fallbacks when len(cleared) <= limit*2.
		cuts = append(cuts, limit*4, limit*2)
	}
	cuts = append(cuts, len(cleared)/2, len(cleared)/4)
	slices.SortFunc(cuts, func(a, b int) int { return b - a })
	candidates := []string{cleared}
	for _, n := range cuts {
		candidates = append(candidates, omitMiddle(cleared, n))
	}
	attempts := []string{full}
	for _, transcript := range candidates {
		if transcript != attempts[len(attempts)-1] {
			attempts = append(attempts, transcript)
		}
	}
	first := 0
	if limit > 0 {
		for first < len(attempts)-1 && estimatedStringTokens(attempts[first]) > limit {
			first++
		}
	}
	var err error
	for _, transcript := range attempts[first:] {
		var response *messages.ChatMessage
		response, err = r.complete(ctx, summaryRequest(req, model, transcript, target), failed)
		if err == nil {
			summary, err := summaryText(response)
			return summary, response, err
		}
		if _, overflow := contextOverflow(err); !overflow {
			return "", nil, err
		}
	}
	return "", nil, err
}

// summaryLimit is about how many tokens a summary transcript on model may
// take, 0 when that is unknown: req's own budget when req's model
// summarizes, else what model's window leaves for an output of twice target;
// either less room for the summary prompt.
func (r *agentRun) summaryLimit(ctx context.Context, req *CompletionRequest, model string, target int) int {
	const prompt = 512
	budget := req.MaxContextTokens
	if model != req.Model {
		route := targetForRequest(&CompletionRequest{Model: model, BaseURL: req.BaseURL})
		// Use the run's router for the catalog just as for the summary itself.
		// Custom clients use the agent's metadata adapter.
		lookup := modelLookup(r.agent)
		if router, ok := r.client.(providerRouter); ok {
			lookup = router
		}
		window, err := discoverContextWindow(ctx, lookup, route)
		if err != nil {
			return 0
		}
		budget, _ = windowFit(route.Provider, window, 2*target)
	}
	if budget <= prompt {
		return 0
	}
	return budget - prompt
}

// compactionModel is the model that summarizes for req.
func (a *Agent) compactionModel(req *CompletionRequest) string {
	if a.config.CompactionModel != "" {
		return a.config.CompactionModel
	}
	return req.Model
}

// summaryRequest asks model for a summary of transcript in about target
// tokens, with req's endpoint settings. Another model than req's keeps none
// of req's model-specific settings, nor its key.
func summaryRequest(req *CompletionRequest, model, transcript string, target int) *CompletionRequest {
	summary := &CompletionRequest{
		Model: model, BaseURL: req.BaseURL, Timeout: req.Timeout, Deadline: req.Deadline, RetryPolicy: req.RetryPolicy, StreamMode: req.StreamMode,
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleSystem, Content: summaryPrompt},
			{Role: messages.MessageRoleUser, Content: fmt.Sprintf("<transcript>\n%s</transcript>\n\nSummarize the conversation above in at most %d words.", transcript, target*3/4)},
		},
	}
	if summary.Model == req.Model {
		summary.ModelHost, summary.APIKey, summary.Capabilities, summary.CacheSessionID = req.ModelHost, req.APIKey, req.Capabilities, req.CacheSessionID
		summary.MaxTokens, summary.ThinkingEffort, summary.Temperature, summary.Sampling = req.MaxTokens, req.ThinkingEffort, req.Temperature, req.Sampling
		summary.Fast, summary.ServiceTier = req.Fast, req.ServiceTier
	}
	return summary
}

// omitMiddle cuts text to at most size bytes, its note of the cut
// included: a quarter of them from its head, the rest from its tail, on
// UTF-8 boundaries.
func omitMiddle(text string, size int) string {
	const omitted = "\n[... middle of the transcript omitted ...]\n"
	if len(text) <= size {
		return text
	}
	size = max(0, size-len(omitted))
	head := sliceUTF8Head(text, size/4)
	tail := sliceUTF8Tail(text, size-len(head))
	return head + omitted + tail
}
