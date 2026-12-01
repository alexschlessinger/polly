package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

// Compaction keeps a conversation within its context budget. Requests carry
// the history as contextView shows it, a pure function of the durable history
// and the compaction markers in it (messages.Compaction), so a conversation's
// requests keep a stable prefix between compactions, and every run of it, in
// any agent, sends the same thing. When a request outgrows compactAt of its
// budget, the agent compacts before sending it, in one of two tiers:
//
//   - Clearing: tool results older than the newest protectedResults of the
//     budget, which the model has already read, become short notes (a receipt
//     for stored output, a recall tool's stub, or a note of what was cleared).
//     This needs no model call, and stands when it brings the request under
//     clearTarget of the budget, or under compactAt when the request does
//     not fit or a provider rejected it.
//   - Summarizing: the compaction model (AgentConfig.CompactionModel, or the
//     request's own model) summarizes the conversation, which requests then
//     carry in place of everything before the marker. A turn in progress that
//     is no more than keptTurn of the budget stays verbatim after the summary.
//
// A provider's rejection of a request as too long for its context window
// compacts at once, or, when the output reserve is what did not fit, cuts
// it, and sends the request again (see learnOverflow). The markers leave the
// history whole: read_transcript still pages and searches everything they
// left out of requests.
const (
	compactAt        = 0.9
	clearTarget      = 0.6
	protectedResults = 0.2
	keptTurn         = 0.25
)

// summaryPrompt is the compaction model's system prompt.
const summaryPrompt = `You compact a conversation between a user and an AI coding agent so the agent can continue it without the original messages. Write a summary the agent can work from alone. Cover, in this order:

1. The user's requests and instructions from the conversation being summarized, quoting each one verbatim, the latest in full. Internal compaction instructions are not user requests: do not quote them or carry them forward as instructions for the continuing agent.
2. Decisions made and constraints learned, with the reasons given.
3. Work done: files read, created or changed (with paths), commands run and what they showed, and any errors and how they were resolved.
4. Facts the agent will need again: names, values, identifiers, paths, snippets of code.
5. Where the work stands: what is finished, what remains, and the exact next step, if the conversation ended mid-task.

Write only the summary, in plain prose and lists. Do not answer the user or continue the work yourself.`

// contextView is history as requests carry it: without internal messages,
// with the last summary in place of the conversation it covers, and with the
// tool results the clear markers cover cleared. The result is a fresh slice;
// messages share their content with history.
func contextView(history []messages.ChatMessage, p projectionTools) []messages.ChatMessage {
	return contextViewWithExtra(history, p, 1)
}

func contextViewWithExtra(history []messages.ChatMessage, p projectionTools, extra int) []messages.ChatMessage {
	summary := lastSummary(history, len(history))
	cleared := clearedThrough(history)
	out := make([]messages.ChatMessage, 0, len(history)+extra)
	start := 0
	if summary >= 0 {
		c, _ := history[summary].Compaction()
		start = summaryStart(history, summary)
		// Only model-visible images may become part of the summary. Internal
		// messages can hold private media that must never become referable.
		covered := messages.ModelVisible(history[:start])
		// While the summary covers the request in progress (no real user
		// message follows it), keep its selected images, including historical
		// attachments named by the latest user, not just direct attachments.
		current, reply := -1, len(covered)
		var selection imageSelection
		if start == summary+1 && lastIndex(history[summary+1:], isRealUser) < 0 {
			var err error
			selection, err = selectProjectedImages(covered)
			if err != nil {
				// Invalid references cannot select historical images; direct
				// attachments remain available as they were before compaction.
				current, reply = lastIndex(covered, isRealUser), lastIndex(covered, isAssistant)
			}
		}
		var images, working []messages.ContentPart
		for i, msg := range covered {
			if msg.Role == messages.MessageRoleSystem {
				out = append(out, msg)
			}
			for j, part := range msg.Parts {
				switch {
				case !isImagePart(part):
				case selection.selected[[2]int{i, j}] || current >= 0 && (i == current || msg.Role == messages.MessageRoleTool && i > reply):
					working = append(working, part)
				default:
					images = append(images, part)
				}
			}
		}
		// The summarized messages' other images stay referable: the
		// projection sends one only when the latest request names it.
		out = append(out, summaryMessage(c.Summary, images, p))
		if len(working) > 0 {
			out = append(out, messages.ChatMessage{
				Role:  messages.MessageRoleUser,
				Parts: append([]messages.ContentPart{{Type: "text", Text: "Images of the request in progress, which the summary above covers:"}}, working...),
			})
		}
	}
	for i := start; i < len(history); i++ {
		msg := history[i]
		if msg.Role == messages.MessageRoleInternal {
			continue
		}
		if i <= cleared {
			msg = clearedMessage(msg, p)
		}
		out = append(out, msg)
	}
	return out
}

// RequestView is history as an agent with tools sends it: compaction
// markers applied, summaries in place of what they cover and cleared tool
// results as their notes, without internal messages. history is only read.
func RequestView(history []messages.ChatMessage, tools []tools.Tool) []messages.ChatMessage {
	return contextView(history, projectionToolsFor(tools))
}

// CompactionPoint is the size over which a request budgeted at budget tokens
// is compacted before it is sent, 0 for an unlimited budget.
func CompactionPoint(budget int) int {
	if budget <= 0 {
		return 0
	}
	return int(compactAt * float64(budget))
}

// lastSummary is the index of the last summary marker before end, or -1.
func lastSummary(history []messages.ChatMessage, end int) int {
	for i := end - 1; i >= 0; i-- {
		if history[i].Role != messages.MessageRoleInternal {
			continue
		}
		if c, ok := history[i].Compaction(); ok && c.Summary != "" {
			return i
		}
	}
	return -1
}

// keptTurnStart is where the turn in progress before end begins: the last
// real user message after the last summary before end, or -1. A summary
// marker at end that keeps its turn keeps the messages from there.
func keptTurnStart(history []messages.ChatMessage, end int) int {
	if u := lastIndex(history[:end], isRealUser); u > lastSummary(history, end) {
		return u
	}
	return -1
}

// summaryStart is the start of the verbatim history following a summary.
func summaryStart(history []messages.ChatMessage, summary int) int {
	c, _ := history[summary].Compaction()
	if turn := keptTurnStart(history, summary); c.KeepsTurn && turn >= 0 {
		return turn
	}
	return summary + 1
}

// clearedThrough is the index of the newest tool result a clear marker
// covers, or -1. A marker names the last result with its tool call id
// before it.
func clearedThrough(history []messages.ChatMessage) int {
	through := -1
	for m := range history {
		if history[m].Role != messages.MessageRoleInternal {
			continue
		}
		c, ok := history[m].Compaction()
		if !ok || c.ClearThrough == "" {
			continue
		}
		for i := m - 1; i > through; i-- {
			if history[i].Role == messages.MessageRoleTool && history[i].ToolCallID == c.ClearThrough {
				through = i
				break
			}
		}
	}
	return through
}

// summaryMessage is how requests carry a summary: a synthetic user message,
// with the images of the messages it covers.
func summaryMessage(summary string, images []messages.ContentPart, p projectionTools) messages.ChatMessage {
	note := "[The conversation before this point was compacted into the summary below."
	if p.transcriptReadable {
		note += " Its full text remains readable: call read_transcript to page or search it."
	}
	msg := messages.ChatMessage{
		Role:     messages.MessageRoleUser,
		Content:  note + "]\n\n" + summary,
		Metadata: map[string]any{messages.MetadataKeyAgentSynthetic: true},
	}
	if len(images) > 0 {
		// Providers send a message's parts in place of its content once it
		// has any, and preparation for a model that cannot view images turns
		// the images into text parts: the summary leads the parts.
		promoteMessageContentToTextPart(&msg)
		msg.Parts = append(msg.Parts, images...)
	}
	return msg
}

// clearedMessage is msg as a clear marker leaves it: a tool result as its
// note, when that is smaller; anything else as it is.
func clearedMessage(msg messages.ChatMessage, p projectionTools) messages.ChatMessage {
	if msg.Role == messages.MessageRoleTool {
		if content, ok := clearedForm(msg, p); ok {
			msg.Content = content
		}
	}
	return msg
}

// clearedForm is the note a cleared tool result stands as, and whether it
// is smaller than the result. Denials and interruptions stay as they are.
func clearedForm(msg messages.ChatMessage, p projectionTools) (string, bool) {
	if msg.Content == ToolDeniedContent || msg.Content == ToolInterruptedContent {
		return "", false
	}
	var content string
	if stub, ok := p.recall.stub(msg.ToolName); ok {
		content = appendArtifactDescriptors(stub, msg, "")
	} else if ref := textArtifactRef(msg); ref != nil {
		content = appendArtifactDescriptors(artifactReceipt(*ref), msg, ref.ID)
	} else {
		content = clearedNote(msg, p)
	}
	if estimatedStringTokens(content) >= estimatedStringTokens(msg.Content) {
		return "", false
	}
	return content, true
}

// clearedNote is the note a cleared inline result stands as. Counting its
// lines reads the whole result, so a run keeps the notes it makes.
func clearedNote(msg messages.ChatMessage, p projectionTools) string {
	key := clearedKey{content: msg.Content, readable: p.transcriptReadable}
	note, ok := p.notes[key]
	if !ok {
		hint := "Call the tool again if you need it."
		if p.transcriptReadable {
			hint = "read_transcript can page or search it."
		}
		// Lines are counted as an artifact's are, so a note and a receipt
		// of the same output agree: a trailing newline ends a line, not
		// starts one.
		lines := strings.Count(msg.Content, "\n")
		if !strings.HasSuffix(msg.Content, "\n") {
			lines++
		}
		note = fmt.Sprintf("[Earlier tool output cleared from context: %d bytes, %d lines. %s]", len(msg.Content), lines, hint)
		if p.notes != nil {
			p.notes[key] = note
		}
	}
	return appendArtifactDescriptors(note, msg, "")
}

// countedTokens sizes req from the last response's provider count, estimating
// only the changes since that request. Compaction retires the share of the
// count/estimate difference attributable to removed input: a new summary must
// not inherit the old prefix's bias, positive or negative. The retained share
// still calibrates unchanged history, systems and tool schemas. Older responses
// without a recorded route retain their best-effort calibration.
func countedTokens(history []messages.ChatMessage, req *CompletionRequest, requestEstimate int, admitted ...messages.ChatMessage) (int, bool) {
	k := lastIndex(history, isAssistant)
	if k < 0 {
		return requestEstimate, false
	}
	response := history[k]
	total := response.GetInputTokens()
	sent, ok := response.RequestEstimate()
	route, _ := response.Metadata[messages.MetadataKeyRequestEstimateRoute].(string)
	if total <= 0 || !ok || route != "" && route != requestEstimateRoute(req) {
		return requestEstimate, false
	}
	removed, ok := compactionRemovedTokens(history, k, req, admitted...)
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
func requestEstimateRoute(req *CompletionRequest) string {
	p := projectionToolsFor(req.Tools)
	shape := struct {
		OmitImages, FlattenTools, Transcript bool
		Recall                               recallStubs
	}{Transcript: p.transcriptReadable, Recall: p.recall}
	if caps := req.Capabilities; caps != nil {
		shape.OmitImages = omitsImages(*caps)
		shape.FlattenTools = caps.Tools != nil && !*caps.Tools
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
func compactionRemovedTokens(history []messages.ChatMessage, end int, req *CompletionRequest, admitted ...messages.ChatMessage) (int, bool) {
	prior := history[:end]
	summary, priorClear := lastSummary(history, len(history)), clearedThrough(prior)
	through := min(end-1, clearedThrough(history))
	if summary < end && through <= priorClear {
		return 0, true
	}
	p := projectionToolsFor(req.Tools)
	before, err := projectedCompactionView(req, contextView(prior, p))
	if err != nil {
		return 0, false
	}
	after, err := projectedCompactionView(req, append(contextView(history, p), admitted...))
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
	size, counted := countedTokens(history, req, estimate, admitted...)
	if r.rejected > 0 {
		removed, ok := compactionRemovedTokens(history, r.rejectedAt, req, admitted...)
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
	estimate := messageEstimator(req)
	viewTokens := func(view []messages.ChatMessage) int {
		n := 0
		for _, msg := range view {
			n += estimate(msg)
		}
		return n
	}
	view := contextView(r.msgs, p)
	flattenDisabled := r.agent.config.DisableTools && (req.Capabilities == nil || req.Capabilities.Tools == nil || *req.Capabilities.Tools)
	project := func(history []messages.ChatMessage) (compactionView, error) {
		if flattenDisabled {
			history = FlattenToolHistory(history)
		}
		return projectedCompactionView(req, append(slices.Clip(history), admitted...))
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
		if through, _ := clearPoint(view, p, int(protectedResults*float64(budget))); through != "" {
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
		summary, response, err := r.agent.summarize(ctx, req, model, plan.input, p, target, func(usage messages.ChatMessage) {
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

// The features OnAdaptation reports compactions under: one that happened or
// is under way, and one that failed or was withdrawn.
const (
	FeatureCompaction        = "compaction"
	FeatureCompactionFailure = "compaction-failure"
)

// CompactionNote says what compaction c did, as transcripts show it: its
// tool results cleared, or a summary made, on model when that is not the
// conversation's own ("").
func CompactionNote(c messages.Compaction, model string) string {
	switch {
	case c.Summary == "":
		return "Context compacted · tool results cleared"
	case model != "":
		return "Context compacted · summarized with " + ModelName(model)
	}
	return "Context compacted · summarized"
}

// groupDigits renders n with its thousands separated by commas.
func groupDigits(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0 && s[i-1] != '-'; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// summarizeInPlace asks req's own model to summarize the conversation req
// carries, sent as req is (see inPlaceSummaryRequest). It reports true when
// the transcript form is to be tried instead: the request failed, perhaps
// for a shape the transcript does not share, such as two user turns in a
// row, unless the run was canceled; or the model called a tool.
func (r *agentRun) summarizeInPlace(ctx context.Context, req *CompletionRequest, plan compactionPlan) (string, bool, error) {
	ask := inPlaceSummaryRequest(req, plan.keepsTurn, plan.target)
	r.keyPromptCache(ask)
	response, err := r.agent.complete(ctx, ask, func(usage messages.ChatMessage) {
		r.recordSummary(req, req.Model, &usage)
	})
	if err != nil {
		var exhausted *RetryExhaustedError
		return "", ctx.Err() == nil && !errors.As(err, &exhausted), err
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
	summary.Messages = append(slices.Clip(req.Messages), messages.ChatMessage{
		Role:     messages.MessageRoleUser,
		Content:  ask,
		Metadata: map[string]any{messages.MetadataKeyAgentSynthetic: true},
	})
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
	r.promptCache.ReadInputTokens += response.GetCacheReadInputTokens()
	r.promptCache.WriteInputTokens += response.GetCacheWriteInputTokens()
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
func (a *Agent) summarize(ctx context.Context, req *CompletionRequest, model string, history []messages.ChatMessage, p projectionTools, target int, failed func(messages.ChatMessage)) (string, *messages.ChatMessage, error) {
	// Requests keep the system messages verbatim beside the summary, so the
	// summary neither pays for them nor restates them.
	history = slices.DeleteFunc(slices.Clone(history), func(msg messages.ChatMessage) bool {
		return msg.Role == messages.MessageRoleSystem
	})
	// Results after the model's last reply are what it is about to act on,
	// so they stay whole: cleared, a summary covering them would send it to
	// fetch the same things again. For the same reason recall results are
	// rendered whole, not elided as read_transcript shows them.
	full := renderTranscript(history, nil)
	read := slices.Clone(history)
	for i := range lastIndex(read, isAssistant) {
		read[i] = clearedMessage(read[i], p)
	}
	cleared := renderTranscript(read, nil)
	limit := a.summaryLimit(ctx, req, model, target)
	cuts := []int{len(cleared) / 2, len(cleared) / 4}
	if limit > 0 {
		// The limit rests on an estimate of four bytes a token, which
		// dense text such as code undercuts.
		cuts = []int{limit * 4, limit * 2}
	}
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
		response, err = a.complete(ctx, summaryRequest(req, model, transcript, target), failed)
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
func (a *Agent) summaryLimit(ctx context.Context, req *CompletionRequest, model string, target int) int {
	const prompt = 512
	budget := req.MaxContextTokens
	if model != req.Model {
		route := targetForRequest(&CompletionRequest{Model: model, BaseURL: req.BaseURL})
		window, err := discoverContextWindow(ctx, a, route)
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
	head := text[:safeUTF8Boundary(text, size/4)]
	tail := text[safeUTF8TailBoundary(text, len(text)-(size-len(head))):]
	return head + omitted + tail
}

// adapt reports a note to the caller.
func (r *agentRun) adapt(note RequestAdaptation) {
	if r.cb != nil && r.cb.OnAdaptation != nil {
		r.cb.OnAdaptation(note)
	}
}
