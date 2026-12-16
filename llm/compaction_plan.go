package llm

import (
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/llm/internal/imgproj"
	"github.com/alexschlessinger/pollytool/messages"
)

// compactionView accounts for the same prepared, image-projected input as a
// provider request, without fetching capabilities or reading image bytes. Text
// stays attributable to its message. Images (and unsupported-image labels) are
// tracked separately because projection can move them beside a covering summary.
type compactionView struct {
	messages   []messages.ChatMessage
	textTokens []int
	images     map[compactionImage]int
	total      int
}

// Image identities are local to accounting, never persisted. An artifact's ID
// survives hydration; inline images and omission labels compare their payloads.
type compactionImage struct {
	id, url, data, label string
}

func (scope projectionScope) projectedCompactionView(req *CompletionRequest, history []messages.ChatMessage) (compactionView, error) {
	view := messages.ModelVisible(history)
	owned := isFreshSlice(history, view)
	out := compactionView{images: make(map[compactionImage]int)}
	imageTokens := make([]int, len(view))
	charge := func(i int, key compactionImage, tokens int) {
		imageTokens[i] += tokens
		out.images[key] += tokens
	}
	noImages := req.Capabilities != nil && omitsImages(*req.Capabilities)
	if noImages {
		for i, msg := range view {
			for _, part := range msg.Parts {
				if imgproj.IsImagePart(part) {
					label := omittedImageText(part)
					charge(i, compactionImage{label: label}, estimatedStringTokens(label))
				}
			}
		}
	}
	if req.Capabilities != nil {
		copy := *req
		copy.Messages = view
		prepared, _, err := PrepareCapabilities(&copy, *req.Capabilities, false)
		if err != nil {
			return compactionView{}, err
		}
		if isFreshSlice(view, prepared.Messages) {
			owned = true
		}
		view = prepared.Messages
	}
	if !noImages {
		selection, err := imgproj.Select(view)
		if err != nil {
			return compactionView{}, err
		}
		view, _, _, err = imgproj.ProjectSelected(view, selection, owned, func(part messages.ContentPart) (messages.ContentPart, error) {
			// Image estimation is flat: artifact bytes are unnecessary. Keep
			// the reference so its identity remains comparable after relocation.
			if part.Artifact != nil {
				part.Type = "image_base64"
			}
			return part, nil
		})
		if err != nil {
			return compactionView{}, err
		}
		imageTokens = make([]int, len(view))
		for i, msg := range view {
			for _, part := range msg.Parts {
				if !imgproj.IsImagePart(part) {
					continue
				}
				key := compactionImage{url: part.ImageURL, data: part.ImageData}
				if part.Artifact != nil {
					key = compactionImage{id: part.Artifact.ID}
				}
				charge(i, key, messages.EstimatedImageTokens)
			}
		}
	}
	out.messages, out.textTokens = view, make([]int, len(view))
	estimate := scope.messageEstimator(req)
	for i, msg := range view {
		tokens := estimate(msg)
		out.total += tokens
		out.textTokens[i] = tokens - imageTokens[i]
	}
	return out, nil
}

// countedTokens sizes req from the last response's provider count, estimating
// only the changes since that request. Compaction retires the share of the
// count/estimate difference attributable to removed input: a new summary must
// not inherit the old prefix's bias, positive or negative. The retained share
// still calibrates unchanged history, systems and tool schemas. Older responses
// without a recorded route retain their best-effort calibration only on
// routes without a signed-in account.
func countedTokens(history []messages.ChatMessage, req *CompletionRequest, requestEstimate int, admitted ...messages.ChatMessage) (int, bool) {
	return projectionScope{}.countedTokensWith(history, req, requestEstimate, false, admitted...)
}

func (scope projectionScope) countedTokensWith(history []messages.ChatMessage, req *CompletionRequest, requestEstimate int, flattenDisabled bool, admitted ...messages.ChatMessage) (int, bool) {
	k := lastIndex(history, isAssistant)
	if k < 0 {
		return requestEstimate, false
	}
	response := history[k]
	total := response.GetInputTokens()
	sent, ok := response.RequestEstimate()
	route, _ := response.Metadata[messages.MetadataKeyRequestEstimateRoute].(string)
	if total <= 0 || !ok || (route != "" || scope.accountID != "") && route != scope.requestEstimateRoute(req) {
		return requestEstimate, false
	}
	removed, ok := scope.compactionRemovedTokens(history, k, req, flattenDisabled, admitted...)
	if !ok {
		// An unreconstructable historical projection cannot justify a
		// reduction or a discount. Retain only a positive measured bias.
		return rebaseTokens(max(total, sent), sent, requestEstimate, 0), total > sent
	}
	return rebaseTokens(total, sent, requestEstimate, removed), removed < sent
}

// requestEstimateRoute fences calibration across model, endpoint and projection
// changes. Reconstructing measured input requires the same message rewrites and
// recall notes. It stores no credentials, including those in a custom URL.
func (scope projectionScope) requestEstimateRoute(req *CompletionRequest) string {
	p := projectionToolsFor(req.Tools)
	shape := struct {
		OmitImages, FlattenTools, Transcript bool
		Recall                               recallStubs
		Account                              string `json:",omitempty"`
	}{Account: scope.accountID, Transcript: p.transcriptReadable, Recall: p.recall}
	if caps := req.Capabilities; caps != nil {
		shape.OmitImages = omitsImages(*caps)
		shape.FlattenTools = disablesTools(caps)
	}
	encoded, _ := json.Marshal(shape)
	return metadataKey(routeOf(req), "request-estimate:"+string(encoded))
}

// rebaseTokens prices new input by its estimate, retaining only the fraction
// of the measured bias whose input compaction did not remove. Round upward so
// rebasing a negative bias never grants an extra token of room.
func rebaseTokens(total, sent, estimate, removed int) int {
	if sent <= 0 {
		return estimate
	}
	retained := max(0, sent-removed)
	bias := int(math.Ceil(float64(total-sent) * float64(retained) / float64(sent)))
	return max(0, estimate+bias)
}

// compactionRemovedTokens estimates how much of the measured request's
// prepared, projected history later markers removed. Selection must see its
// entire original history: projecting only a removed prefix would make an old,
// unselected image current again. Images that move beside a summary remain
// measured, as do systems and a kept turn. Older markers are not charged twice.
func (scope projectionScope) compactionRemovedTokens(history []messages.ChatMessage, end int, req *CompletionRequest, flattenDisabled bool, admitted ...messages.ChatMessage) (int, bool) {
	// Fast path: if no compaction marker was appended at or after end, nothing
	// from history[:end] could have been removed since the measured reply.
	hasMarker := false
	for _, msg := range history[end:] {
		if _, ok := msg.Compaction(); ok {
			hasMarker = true
			break
		}
	}
	if !hasMarker {
		return 0, true
	}
	prior := history[:end]
	summary, priorClear := lastSummary(history, len(history)), clearedThrough(prior)
	through := min(end-1, clearedThrough(history))
	if summary < end && through <= priorClear {
		return 0, true
	}
	p := projectionToolsFor(req.Tools)
	priorView := contextView(prior, p)
	afterView := contextView(history, p)
	if flattenDisabled {
		priorView = FlattenToolHistory(priorView)
		afterView = FlattenToolHistory(afterView)
	}
	before, err := scope.projectedCompactionView(req, priorView)
	if err != nil {
		return 0, false
	}
	after, err := scope.projectedCompactionView(req, append(afterView, admitted...))
	if err != nil {
		return 0, false
	}
	removed, start := 0, 0
	if summary >= end {
		start = min(end, summaryStart(history, summary))
		cut := len(before.messages)
		if start < end {
			cut = lastIndex(before.messages, isRealUser)
			if cut < 0 {
				return 0, false
			}
		}
		for i, msg := range before.messages[:cut] {
			if msg.Role != messages.MessageRoleSystem {
				removed += before.textTokens[i]
			}
		}
	}
	for image, tokens := range before.images {
		removed += max(0, tokens-after.images[image])
	}
	if summary := lastSummary(prior, end); summary >= 0 {
		start = max(start, summaryStart(prior, summary))
	}
	start = max(start, priorClear+1)
	for i := start; i <= through; i++ {
		msg := history[i]
		if clearedMessage(msg, p).Content != msg.Content {
			// Preparation may move tool content into a text part, but its
			// bytes and prose token rate are unchanged.
			removed += estimatedStringTokens(msg.Content)
		}
	}
	return removed, true
}

// countTokens also retains a rejection's measurement until a successful
// response supersedes it. Planning and final validation use the same rebasing,
// including when the provider counted more than the last successful response.
func (r *agentRun) countTokens(history []messages.ChatMessage, req *CompletionRequest, estimate int, admitted ...messages.ChatMessage) (int, bool) {
	flatten := r.agent.shouldFlattenDisabledTools(req.Capabilities)
	size, counted := r.state.scope.countedTokensWith(history, req, estimate, flatten, admitted...)
	if r.rejected > 0 {
		removed, ok := r.state.scope.compactionRemovedTokens(history, r.rejectedAt, req, flatten, admitted...)
		total := r.rejected
		if !ok {
			total = max(total, r.rejectedEstimate)
		}
		if rejected := rebaseTokens(total, r.rejectedEstimate, estimate, removed); rejected > size {
			size, counted = rejected, removed < r.rejectedEstimate && (ok || r.rejected > r.rejectedEstimate)
		}
	}
	return size, counted
}

// clearPoint picks what a clear marker clears through: every tool result
// older than the newest ones, which together take up to protect tokens, and
// never one the model has not read. The marker names a result that survives
// saving, never a denial, and whose tool call id appears nowhere after it: a
// marker resolves to the last result with its id, and providers that number
// calls per response reuse ids. It returns the tool call id to clear through,
// or "", and what clearing saves.
func clearPoint(view []messages.ChatMessage, p projectionTools, protect int) (string, int) {
	read := lastIndex(view, isAssistant)
	kept := 0
	later := map[string]bool{}
	for i := len(view) - 1; i >= 0; i-- {
		msg := view[i]
		for _, call := range msg.ToolCalls {
			later[call.ID] = true
		}
		if msg.Role != messages.MessageRoleTool {
			continue
		}
		kept += estimatedStringTokens(msg.Content)
		reused := later[msg.ToolCallID]
		later[msg.ToolCallID] = true
		// A denial is no anchor: hosts strip denied exchanges before saving.
		if i > read || kept <= protect || msg.ToolCallID == "" || reused || msg.Content == ToolDeniedContent {
			continue
		}
		saved := 0
		for _, m := range view[:i+1] {
			if c := clearedMessage(m, p); c.Content != m.Content {
				saved += estimatedStringTokens(m.Content) - estimatedStringTokens(c.Content)
			}
		}
		return msg.ToolCallID, saved
	}
	return "", 0
}

// errNothingToCompact means a request a provider rejected as too long has
// nothing a compaction would cover.
var errNothingToCompact = errors.New("the conversation has nothing left to compact")

// compactionPlan is how to compact a conversation: by clearing tool results
// through a call, or by summarizing input in about target tokens, keeping the
// turn in progress verbatim or not. The zero plan compacts nothing.
type compactionPlan struct {
	clearThrough string
	summarize    bool
	input        []messages.ChatMessage
	keepsTurn    bool
	target       int
}

func (p compactionPlan) none() bool { return p.clearThrough == "" && !p.summarize }

// summaryTarget is about how long a summary on model may be for req: a tenth
// of req's budget, within reason, and, on req's own model, no more than half
// req's output limit, which the summary's thinking shares.
func summaryTarget(req *CompletionRequest, model string) int {
	target := 4_096
	if budget := req.MaxContextTokens; budget > 0 {
		target = min(max(budget/10, 256), 4_096)
	}
	if model == req.Model && req.MaxTokens > 0 {
		target = min(target, max(req.MaxTokens/2, 128))
	}
	return target
}

// planCompaction decides how to compact the run's conversation ahead of req,
// which comes to size tokens. Each plan is priced by the request it would
// leave, rebasing calibration just as the final budget check does. Clearing old
// tool results stands when it brings the request under clearTarget of its budget,
// or under compactAt when the request does not fit as it is. A summary,
// keeping the turn in progress when it is small or, when fresh, because it
// holds input the caller has not cleared yet, must bring the request under
// compactAt, the trigger, so the next request does not compact again; when
// the request does not fit its budget as it is (or a provider rejected it,
// force), within the budget is enough. Fresh input is never summarized. When
// no summary meets its goal, a clear that brings the request within budget
// is taken; otherwise nothing is compacted: the request goes as it is, or
// fails the budget check.
func (r *agentRun) planCompaction(req *CompletionRequest, size int, force, fresh bool, admitted ...messages.ChatMessage) compactionPlan {
	p := r.projectionTools(req.Tools)
	budget := req.MaxContextTokens
	estimate := r.state.scope.messageEstimator(req)
	viewTokens := func(view []messages.ChatMessage) int {
		return estimateMessagesTokens(estimate, view)
	}
	view := contextView(r.msgs, p)
	flattenDisabled := r.agent.shouldFlattenDisabledTools(req.Capabilities)
	project := func(history []messages.ChatMessage) (compactionView, error) {
		if flattenDisabled {
			history = FlattenToolHistory(history)
		}
		return r.state.scope.projectedCompactionView(req, append(slices.Clip(history), admitted...))
	}
	now, err := project(view)
	if err != nil {
		return compactionPlan{}
	}
	// Keep request-local systems and schemas, pricing the actual prepared,
	// projected delta. Admitted input participates in image selection too.
	requestEstimate := viewTokens(req.Messages) + estimateRequestToolSchemaTokens(req, r.state.shape)
	after := func(c messages.Compaction) int {
		history := append(slices.Clip(r.msgs), c.Message())
		projected, err := project(contextView(history, p))
		if err != nil {
			return max(size, budget) + 1
		}
		estimate := max(0, requestEstimate+projected.total-now.total)
		if estimate >= requestEstimate {
			// Replacing a tiny prompt with a longer summary cannot explain a
			// provider's overflow, even if rebasing would erase its bias.
			return max(size, estimate)
		}
		counted, _ := r.countTokens(history, req, estimate, admitted...)
		return counted
	}
	// Clearing usually aims well under the trigger, so it lasts; a request
	// that must compact now takes it once it lands under the trigger, and,
	// when no summary can do better, once it fits.
	clear, cleared := compactionPlan{}, size
	if budget > 0 {
		goal := clearTarget
		if force || size > budget {
			goal = compactAt
		}
		if through, saved := clearPoint(view, p, int(protectedResults*float64(budget))); through != "" && saved > 0 {
			clear, cleared = compactionPlan{clearThrough: through}, after(messages.Compaction{ClearThrough: through})
			if cleared <= int(goal*float64(budget)) {
				return clear
			}
		}
	}
	target := summaryTarget(req, r.agent.compactionModel(req))
	placeholder := strings.Repeat("x", target*4)
	limit := budget
	if limit <= 0 {
		limit = size
	}
	goal := int(compactAt * float64(limit))
	if force || size > limit {
		goal = limit
		if force && budget <= 0 {
			goal = size - 1
		}
	}
	// A summary needs something to cover: a conversation before the turn it
	// keeps, or the turn it does not.
	summarizable := func(input []messages.ChatMessage) bool {
		return slices.ContainsFunc(input, func(msg messages.ChatMessage) bool { return msg.Role != messages.MessageRoleSystem })
	}
	// A summary that failed earlier in the run is tried again only for a
	// request a provider rejected.
	canSummarize := force || !r.summaryFailed
	if u := keptTurnStart(r.msgs, len(r.msgs)); u >= 0 && canSummarize {
		turn := viewTokens(contextView(r.msgs[u:], p))
		prefix := contextView(r.msgs[:u], p)
		if (fresh || turn <= int(keptTurn*float64(limit))) && summarizable(prefix) && after(messages.Compaction{Summary: placeholder, KeepsTurn: true}) <= goal {
			return compactionPlan{summarize: true, input: prefix, keepsTurn: true, target: target}
		}
	}
	if !fresh && canSummarize && summarizable(view) && after(messages.Compaction{Summary: placeholder}) <= goal {
		return compactionPlan{summarize: true, input: view, target: target}
	}
	if budget > 0 && cleared <= budget {
		return clear
	}
	return compactionPlan{}
}
