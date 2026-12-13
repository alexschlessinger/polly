package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/internal/httpx"
	"github.com/alexschlessinger/pollytool/llm/streaming"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
)

const structuredOutputToolName = "extract_structured_data"

// legacyThinkingPrefixes enumerates the closed set of models that still use the
// legacy enabled/budget_tokens thinking mode. Everything from the 4.6 family
// onward uses adaptive thinking (type:"adaptive" + output_config effort), and
// all future models will too, so unknown models default to adaptive. This list
// can only shrink (as legacy models retire), never grow.
var legacyThinkingPrefixes = [...]string{
	"claude-2",
	"claude-3", // all 3.x, including claude-3-5-* and claude-3-7-*
	"claude-opus-4-0",
	"claude-opus-4-1",
	"claude-opus-4-5",
	"claude-opus-4-20250514", // dated full ID for opus 4.0
	"claude-sonnet-4-0",
	"claude-sonnet-4-20250514", // dated full ID for sonnet 4.0
	"claude-sonnet-4-5",
	"claude-haiku-4-5",
	"claude-mythos-preview",
}

// supportsAdaptiveThinking reports whether the model expects adaptive thinking
// (type:"adaptive" + output_config effort) rather than legacy enabled/budget_tokens.
// Everything past the 4.5 generation *rejects* the legacy enabled mode with a
// 400, so adaptive is the default and legacy models are the exception.
func supportsAdaptiveThinking(model string) bool {
	for _, p := range legacyThinkingPrefixes {
		if strings.HasPrefix(model, p) {
			return false
		}
	}
	return true
}

// legacyStructuredOutputPrefixes enumerates the older Claude models that lack
// native output_config.format structured output and fall back to the synthetic
// extract_structured_data tool. Opus 4.1, Sonnet 4.5, Haiku 4.5, and all
// 4.6+/5.x/unknown models default to native.
var legacyStructuredOutputPrefixes = [...]string{
	"claude-2",
	"claude-3",
	"claude-opus-4-0",
	"claude-opus-4-20250514",
	"claude-sonnet-4-0",
	"claude-sonnet-4-20250514",
}

// supportsNativeStructuredOutput reports whether the model supports native
// output_config.format JSON-schema constrained decoding rather than the
// extract_structured_data tool fallback.
func supportsNativeStructuredOutput(model string) bool {
	for _, p := range legacyStructuredOutputPrefixes {
		if strings.HasPrefix(model, p) {
			return false
		}
	}
	return true
}

// nativeOutputFormat returns the output_config.format that carries req's
// response schema, or nil when the schema rides on the extract_structured_data
// tool instead: the model has no native mode, or the mode cannot carry this
// schema (see outputSchema).
func nativeOutputFormat(req *contract.CompletionRequest) *OutputFormat {
	if req.ResponseSchema == nil {
		return nil
	}
	if req.Capabilities != nil && req.Capabilities.StructuredOutput != nil {
		if !*req.Capabilities.StructuredOutput {
			return nil
		}
	} else if !supportsNativeStructuredOutput(req.Model) {
		return nil
	}
	shaped, ok := outputSchema(req.ResponseSchema)
	if !ok {
		return nil
	}
	return &OutputFormat{Type: OutputFormatJSONSchema, Schema: shaped}
}

func usesToolStructuredOutput(params *MessageRequest, req *contract.CompletionRequest) bool {
	return req.ResponseSchema != nil && (params.OutputConfig == nil || params.OutputConfig.Format == nil)
}

// rejectsSamplingParams reports whether the model 400s on temperature/top_p/top_k.
// The 4.6 family is the only adaptive generation that still accepts them; every
// later model rejects them (sonnet-5 rejects non-default values), so unknown
// models default to rejecting — the worst case of guessing wrong here is a
// dropped temperature rather than a 400.
func rejectsSamplingParams(model string) bool {
	return supportsAdaptiveThinking(model) &&
		!strings.HasPrefix(model, "claude-opus-4-6") &&
		!strings.HasPrefix(model, "claude-sonnet-4-6")
}

// minThinkingTopP is the lowest top_p the API takes while thinking is on.
const minThinkingTopP = 0.95

// AdaptSampling clears from req the sampling controls the Messages API would
// refuse for model, and returns a note for each one cleared. BuildRequest
// applies it, so preparing a request with it only makes the omissions
// visible. The API has no min_p or presence_penalty; a model that rejects
// sampling parameters takes none; thinking rules out top_k and a top_p under
// 0.95; and temperature gives way to a top_p that is sent, since models from
// the 4.5 generation on refuse the two together. Temperature leaves without
// a note at 1, where it says nothing.
func AdaptSampling(req *contract.CompletionRequest, model string) []contract.RequestAdaptation {
	notes := req.Sampling.Omit("not in the Anthropic API", contract.ParameterMinP, contract.ParameterPresencePenalty)
	if rejectsSamplingParams(model) {
		return append(notes, req.Sampling.Omit("this model takes no sampling parameters", contract.ParameterTopP, contract.ParameterTopK)...)
	}
	if thinks(req, model) {
		notes = append(notes, req.Sampling.Omit("not accepted while thinking is on", contract.ParameterTopK)...)
		if req.Sampling.TopP < minThinkingTopP {
			notes = append(notes, req.Sampling.Omit("thinking allows top_p only from 0.95 to 1", contract.ParameterTopP)...)
		}
	}
	if req.Sampling.TopP != 0 && req.Temperature != nil {
		if *req.Temperature != 1 {
			notes = append(notes, contract.RequestAdaptation{Feature: "temperature", Count: 1, Message: "Temperature omitted: not sent together with top_p"})
		}
		req.Temperature = nil
	}
	return notes
}

// thinks reports whether BuildRequest sends a thinking block for req.
func thinks(req *contract.CompletionRequest, model string) bool {
	return req.ThinkingEffort.IsEnabled() && thinkingConfig(req.ThinkingEffort, model, effectiveMaxTokens(req)) != nil
}

// mapEffort converts a ThinkingEffort to the Anthropic output_config effort
// level used with adaptive thinking. Callers must guard with
// ThinkingEffort.IsEnabled() and skip Dynamic (which uses adaptive thinking
// with no effort). Anthropic has no "minimal" tier, so minimal clamps to low.
func mapEffort(effort contract.ThinkingEffort) Effort {
	switch effort.AsLevel(contract.LevelMedium) {
	case contract.LevelMinimal, contract.LevelLow:
		return EffortLow
	case contract.LevelMedium:
		return EffortMedium
	case contract.LevelHigh:
		return EffortHigh
	case contract.LevelXHigh:
		return EffortXHigh
	case contract.LevelMax:
		return EffortMax
	default:
		return EffortMedium
	}
}

// Provider implements the completion contract over the Messages API: it
// builds requests from the provider-agnostic CompletionRequest, drives the
// wire Client, and translates responses through the streaming Adapter.
type Provider struct {
	client *Client
	// bindingRefused holds the models for which this endpoint has refused
	// thinking.block_binding. Their later requests leave the binding out
	// instead of each failing once before the fallback resends them.
	bindingRefused sync.Map
	// formatRefused holds the output_config.format schemas, by formatKey,
	// that this endpoint has refused, and toolChoiceRefused the models for
	// which it has refused a forced tool_choice. Later requests carry those
	// schemas on the extract_structured_data tool and leave the force out.
	formatRefused     sync.Map
	toolChoiceRefused sync.Map
}

// NewProvider uses the public endpoint when baseURL is empty.
func NewProvider(apiKey, baseURL string, opts ...ClientOption) *Provider {
	if apiKey == "" {
		slog.Debug("anthropic_missing_api_key")
	}

	return &Provider{
		client: NewClient(apiKey, baseURL, opts...),
	}
}

// thinkingConfig returns the thinking configuration based on effort level and
// the target model. Opus 4.7 rejects the legacy enabled/budget_tokens mode, and
// Anthropic recommends adaptive thinking for all 4.6+ family models.
func thinkingConfig(effort contract.ThinkingEffort, model string, maxTokens int) *ThinkingConfig {
	if supportsAdaptiveThinking(model) {
		return &ThinkingConfig{
			Type: ThinkingTypeAdaptive,
			// "summarized" keeps thinking text flowing through the stream;
			// the default "omitted" would make reasoning render as a long pause.
			Display: DisplaySummarized,
		}
	}

	// Legacy enabled/budget_tokens mode. A named level maps to its canonical
	// budget; a raw budget passes through; Dynamic has no legacy equivalent, so
	// it falls back to the medium canonical budget.
	if maxTokens <= minThinkingBudget {
		// budget_tokens must be at least the 1024 floor and strictly less
		// than max_tokens, so no valid budget exists: any value would be a
		// guaranteed 400. Dropping thinking lets the request succeed.
		slog.Debug("anthropic_thinking_disabled", "reason", "max_tokens_too_small", "max_tokens", maxTokens)
		return nil
	}
	budget, ok := effort.AsBudget()
	if !ok {
		budget = contract.LevelMedium.Budget()
	}
	return &ThinkingConfig{
		Type:         ThinkingTypeEnabled,
		BudgetTokens: int64(clampThinkingBudget(budget, maxTokens)),
	}
}

// minThinkingBudget is Anthropic's floor for legacy budget_tokens.
const minThinkingBudget = 1024

// defaultMaxTokens stands in when a request carries no max_tokens (the CLI's
// "0 = provider default") and the model's output limit is unknown: a limit
// every current Claude model accepts.
const defaultMaxTokens = 8192

func effectiveMaxTokens(req *contract.CompletionRequest) int {
	if req.MaxTokens > 0 {
		return req.MaxTokens
	}
	if req.Capabilities != nil && req.Capabilities.OutputTokens != nil && *req.Capabilities.OutputTokens > 0 {
		return *req.Capabilities.OutputTokens
	}
	return defaultMaxTokens
}

// clampThinkingBudget keeps a legacy thinking budget within Anthropic's limits:
// at least minThinkingBudget tokens, and strictly less than max_tokens (the API
// 400s otherwise). Callers guarantee maxTokens > minThinkingBudget; when it
// isn't, thinkingConfig drops thinking instead of clamping.
func clampThinkingBudget(budget, maxTokens int) int {
	if budget > maxTokens-1 {
		budget = maxTokens - 1
	}
	if budget < minThinkingBudget {
		budget = minThinkingBudget
	}
	return budget
}

// BuildRequest converts a completion request into the Messages API body it
// would send, without sending it. It reads nothing from the Provider, so a
// nil receiver is fine for inspecting request shapes.
func (p *Provider) BuildRequest(req *contract.CompletionRequest) *MessageRequest {
	anthropicMessages, systemPrompt := messagesToParams(req.Messages, req.Replay)
	params := buildMessageRequestShell(req, systemPrompt)
	params.Messages = anthropicMessages

	// Thinking the API left out of an earlier request like this one, because
	// the conversation before it had changed, stays out.
	if dropped := droppedThinking(req.Messages, params); len(dropped) > 0 {
		params.Messages = withoutThinking(params.Messages, func(block *ContentBlock) bool { return dropped[thinkingBlockID(block)] })
	}

	// Newer Claude models bind replayed thinking blocks to the request
	// prefix (system prompt, tools, and prior messages). Ask the API to
	// drop mismatched blocks instead of returning 400 when tools, prompts,
	// or compacted history change between turns.
	if params.Thinking != nil && params.Thinking.Type == ThinkingTypeAdaptive && hasReplayedThinkingBlocks(params.Messages) {
		params.Thinking.BlockBinding = &ThinkingBlockBinding{
			PrefixMismatchBehavior: PrefixMismatchDropBlock,
		}
	}

	return params
}

func buildMessageRequestShell(req *contract.CompletionRequest, systemPrompt string) *MessageRequest {
	// The Messages API has no provider default: max_tokens is required,
	// and zero means "populate the prompt cache without generating",
	// which would return no reply at all.
	maxTokens := effectiveMaxTokens(req)
	params := &MessageRequest{
		Model:     req.Model,
		MaxTokens: int64(maxTokens),
	}
	if req.CacheSessionID != "" {
		params.CacheControl = &CacheControl{Type: "ephemeral"}
	}

	// Opus 4.7 rejects temperature/top_p/top_k with a 400; AdaptSampling
	// holds the rest of what the API refuses.
	sampled := *req
	AdaptSampling(&sampled, req.Model)
	if sampled.Temperature != nil && !rejectsSamplingParams(req.Model) {
		temp := float64(*sampled.Temperature)
		params.Temperature = &temp
	}
	params.TopP, params.TopK = sampled.Sampling.TopP, sampled.Sampling.TopK

	// Enable thinking for supported models if requested, and enforce any
	// structured output schema via output_config.format when supported.
	var output OutputConfig
	if req.ThinkingEffort.IsEnabled() {
		params.Thinking = thinkingConfig(req.ThinkingEffort, req.Model, maxTokens)
		// Adaptive thinking pairs with output_config effort to control depth,
		// replacing the legacy budget_tokens knob. Dynamic effort means "let the
		// model decide", so we send adaptive thinking with no explicit effort.
		if supportsAdaptiveThinking(req.Model) && !req.ThinkingEffort.IsDynamic() {
			output.Effort = mapEffort(req.ThinkingEffort)
		}
	}
	output.Format = nativeOutputFormat(req)
	if output.Effort != "" || output.Format != nil {
		params.OutputConfig = &output
	}

	// Add system prompt if present
	if systemPrompt != "" {
		params.System = []*ContentBlock{textBlock(systemPrompt)}
	}

	for _, tool := range req.Tools {
		params.Tools = append(params.Tools, toolParam(tool.GetSchema()))
	}
	if req.ResponseSchema != nil && output.Format == nil {
		addSchemaTool(params, req)
	}

	return params
}

// addSchemaTool puts req's response schema on params as the synthetic
// extract_structured_data tool, ahead of the request's own tools. Its use is
// forced only when it is the only tool. Anthropic rejects thinking+forced
// tool_choice together, so the force is skipped when thinking is enabled: the
// schema tool is still available, the model just isn't compelled to call it.
func addSchemaTool(params *MessageRequest, req *contract.CompletionRequest) {
	params.Tools = append([]*Tool{structuredOutputTool(req.ResponseSchema)}, params.Tools...)
	if len(req.Tools) == 0 && !req.ThinkingEffort.IsEnabled() {
		params.ToolChoice = &ToolChoice{Type: "any"}
	}
}

// withSchemaTool returns params with the response schema moved from
// output_config.format to the extract_structured_data tool.
func withSchemaTool(params *MessageRequest, req *contract.CompletionRequest) *MessageRequest {
	cp := *params
	output := *cp.OutputConfig
	output.Format = nil
	cp.OutputConfig = &output
	if output == (OutputConfig{}) {
		cp.OutputConfig = nil
	}
	addSchemaTool(&cp, req)
	return &cp
}

// formatKey identifies an output_config.format schema among the ones an
// endpoint has refused.
func formatKey(format *OutputFormat) string {
	raw, _ := json.Marshal(format.Schema)
	return string(raw)
}

// withRefusals returns params less what this endpoint has refused before, so
// that a request does not fail once more before its fallback resends it.
func (p *Provider) withRefusals(params *MessageRequest, req *contract.CompletionRequest) *MessageRequest {
	if _, refused := p.bindingRefused.Load(params.Model); refused {
		params = withoutBlockBinding(params)
	}
	if params.OutputConfig != nil && params.OutputConfig.Format != nil {
		if _, refused := p.formatRefused.Load(formatKey(params.OutputConfig.Format)); refused {
			params = withSchemaTool(params, req)
		}
	}
	if params.ToolChoice != nil {
		if _, refused := p.toolChoiceRefused.Load(params.Model); refused {
			params = withoutToolChoice(params)
		}
	}
	return params
}

func withoutToolChoice(params *MessageRequest) *MessageRequest {
	cp := *params
	cp.ToolChoice = nil
	return &cp
}

func hasDroppedThinkingMetadata(msgs []messages.ChatMessage) bool {
	for i := range msgs {
		if msgs[i].Role != messages.MessageRoleAssistant || msgs[i].Metadata == nil {
			continue
		}
		if record, _ := msgs[i].Metadata[thinkingDroppedKey].(map[string]any); record != nil {
			return true
		}
	}
	return false
}

func (p *Provider) prepareRequest(req *contract.CompletionRequest) (*MessageRequest, func(), error) {
	if req.Replay == nil || hasDroppedThinkingMetadata(req.Messages) {
		return p.BuildRequest(req), func() {}, nil
	}
	reset := thinkingResetIndex(req.Messages)
	fragsPtr, frags := httpx.GetFragmentSlice(len(req.Messages))
	frags, metaMask, err := req.Replay.EncodeWireMessages(
		contract.WireAnthropic,
		req.Messages,
		frags,
		func(i int, _ *messages.ChatMessage) (string, uint64) {
			if i >= reset {
				return "", 1
			}
			return "", 0
		},
		func(i int, msg messages.ChatMessage) ([]byte, uint8, error) {
			param, ok := messageToParam(msg, i >= reset, req.Replay)
			if !ok {
				return nil, 0, nil
			}
			raw, err := json.Marshal(param)
			if err != nil {
				return nil, 0, err
			}
			var meta uint8
			for _, b := range param.Content {
				if b != nil && isThinkingBlockType(b.Type) {
					meta = 1
					break
				}
			}
			return raw, meta, nil
		},
	)
	if err != nil {
		httpx.PutFragmentSlice(fragsPtr, frags)
		return nil, nil, err
	}
	params := buildMessageRequestShell(req, joinSystemPrompt(req.Messages))
	if params.Thinking != nil && params.Thinking.Type == ThinkingTypeAdaptive && (metaMask&1) != 0 {
		params.Thinking.BlockBinding = &ThinkingBlockBinding{
			PrefixMismatchBehavior: PrefixMismatchDropBlock,
		}
	}
	params.rawMessages = frags
	params.hasRawMessages = true
	return params, func() { httpx.PutFragmentSlice(fragsPtr, frags) }, nil
}

// ChatCompletionStream implements the event-based streaming interface
func (p *Provider) ChatCompletionStream(ctx context.Context, req *contract.CompletionRequest, processor contract.EventStreamProcessor) <-chan *messages.StreamEvent {
	adapter := NewAdapter()
	return contract.RunStream(ctx, req.Timeout, req.Deadline, processor, adapter, func(ctx context.Context, streamCore *streaming.StreamingCore) {
		params, release, err := p.prepareRequest(req)
		if err != nil {
			streamCore.EmitError(err)
			return
		}
		defer release()
		params = p.withRefusals(params, req)
		isStreaming := req.IsStreaming()
		slog.Debug("anthropic_completion_started", "model", req.Model, "stream", isStreaming)

		if isStreaming {
			p.processStream(ctx, params, req, streamCore)
		} else {
			p.processNonStreaming(ctx, params, req, streamCore)
		}
	})
}

func (p *Provider) materializeIfRaw(params *MessageRequest, req *contract.CompletionRequest) *MessageRequest {
	if !params.hasRawMessages {
		return params
	}
	return p.withRefusals(p.BuildRequest(req), req)
}

// processStream handles the main stream processing logic
func (p *Provider) processStream(ctx context.Context, params *MessageRequest, req *contract.CompletionRequest, streamCore *streaming.StreamingCore) {
	for {
		sawEvent := false
		var retry *MessageRequest
		for event, err := range p.client.CreateMessageStream(ctx, params) {
			if err != nil {
				if !sawEvent {
					if next, reason, ok := p.nextFallback(p.materializeIfRaw(params, req), req, err, streamCore.GetState()); ok {
						slog.Debug("anthropic_request_fallback", "model", req.Model, "reason", reason)
						retry = next
						break
					}
				}
				streamCore.EmitError(err)
				return
			}
			sawEvent = true

			// Process the event through the adapter
			if err := streamCore.ProcessChunk(event); err != nil {
				streamCore.EmitError(err)
				return
			}

			// The thinking the API left out of this request is reported as
			// the message starts, and again as it ends when the response
			// changed hands on the server in between.
			switch {
			case event.Type == EventMessageStart && event.Message != nil && event.Message.InputTransformations != nil:
				params = p.materializeIfRaw(params, req)
				recordThinkingDrops(streamCore.GetState(), params, event.Message.InputTransformations)
			case event.Type == EventMessageDelta && event.InputTransformations != nil:
				params = p.materializeIfRaw(params, req)
				recordThinkingDrops(streamCore.GetState(), params, event.InputTransformations)
			}

			// Handle content and reasoning streaming
			if event.Type == EventContentBlockDelta && event.Delta != nil {
				// Stream thinking content
				if thinking := event.Delta.Thinking; thinking != "" {
					streamCore.EmitReasoning(thinking)
				}

				// Stream regular content
				if text := event.Delta.Text; text != "" {
					streamCore.EmitContent(text)
				}
			}
		}
		if retry != nil {
			params = retry
			continue
		}
		break
	}

	// Handle tool-based structured output response
	if usesToolStructuredOutput(params, req) && completeStructuredOutput(streamCore) {
		return
	}

	// Send final message with accumulated state
	streamCore.CompleteStream()
}

// processNonStreaming handles non-streaming API requests. The adapter
// records the reply's state (thinking blocks, tool calls, stop reason,
// usage); only text and reasoning emission happens here.
func (p *Provider) processNonStreaming(ctx context.Context, params *MessageRequest, req *contract.CompletionRequest, streamCore *streaming.StreamingCore) {
	var resp *Message
	for {
		var err error
		resp, err = p.client.CreateMessage(ctx, params)
		if err == nil {
			break
		}
		if next, reason, ok := p.nextFallback(p.materializeIfRaw(params, req), req, err, streamCore.GetState()); ok {
			slog.Debug("anthropic_request_fallback", "model", req.Model, "reason", reason)
			params = next
			continue
		}
		slog.Debug("anthropic_completion_failed", "error", err)
		streamCore.EmitError(err)
		return
	}

	if err := streamCore.ProcessChunk(resp); err != nil {
		streamCore.EmitError(err)
		return
	}
	if resp.InputTransformations != nil {
		params = p.materializeIfRaw(params, req)
		recordThinkingDrops(streamCore.GetState(), params, resp.InputTransformations)
	}
	for _, block := range resp.Content {
		switch block.Type {
		case "thinking":
			streamCore.EmitReasoning(block.ThinkingText())
		case "text":
			streamCore.EmitContent(block.Text)
		}
	}

	// Handle tool-based structured output if needed
	if usesToolStructuredOutput(params, req) && completeStructuredOutput(streamCore) {
		return
	}

	streamCore.Complete()
}

func isThinkingBlockType(t string) bool {
	return t == "thinking" || t == "redacted_thinking"
}

func hasReplayedThinkingBlocks(msgs []MessageParam) bool {
	for _, m := range msgs {
		for _, b := range m.Content {
			if b != nil && isThinkingBlockType(b.Type) {
				return true
			}
		}
	}
	return false
}

func withoutBlockBinding(params *MessageRequest) *MessageRequest {
	cp := *params
	if cp.Thinking != nil {
		thinking := *cp.Thinking
		thinking.BlockBinding = nil
		cp.Thinking = &thinking
	}
	return &cp
}

func stripThinkingBlocks(params *MessageRequest) *MessageRequest {
	cp := *withoutBlockBinding(params)
	cp.Messages = withoutThinking(params.Messages, func(*ContentBlock) bool { return true })
	return &cp
}

// withoutThinking returns msgs less the thinking blocks leaveOut picks, and
// less the messages that leaves with no content.
func withoutThinking(msgs []MessageParam, leaveOut func(*ContentBlock) bool) []MessageParam {
	out := make([]MessageParam, 0, len(msgs))
	for _, m := range msgs {
		filtered := make([]*ContentBlock, 0, len(m.Content))
		for _, b := range m.Content {
			if b != nil && isThinkingBlockType(b.Type) && leaveOut(b) {
				continue
			}
			filtered = append(filtered, b)
		}
		if len(filtered) == 0 {
			continue
		}
		m.Content = filtered
		out = append(out, m)
	}
	return out
}

// droppedThinkingIDs returns the IDs of the thinking blocks in sent, a
// request's messages, that entries report the API left out because the
// conversation before them had changed. Those stay invalid while the change
// stands, and the API checks the thinking it produces from then on against
// the conversation without them, so the requests that follow can leave them
// out. A block left out because another model or account produced it is not
// among them: it is valid again when the conversation returns there, so it
// stays in the requests. Entries of a type or reason this does not know, and
// ones that name no thinking block of sent, are passed over.
func droppedThinkingIDs(sent []MessageParam, entries []InputTransformation) []string {
	var ids []string
	for _, entry := range entries {
		if entry.Type != TransformationThinkingDropped || entry.Reason != ReasonPrefixBindingMismatch {
			continue
		}
		if block := blockAt(sent, entry.Path); block != nil && isThinkingBlockType(block.Type) {
			ids = append(ids, thinkingBlockID(block))
		}
	}
	return ids
}

// recordThinkingDrops notes in state the thinking blocks that a response
// reports the API left out of params because the conversation before them
// had changed, which marks the reply with thinkingDroppedKey. A nil entries
// is a response, or an event of one, that reports nothing; any other
// replaces what the stream reported before.
func recordThinkingDrops(state streaming.StreamStateInterface, params *MessageRequest, entries []InputTransformation) {
	if entries == nil {
		return
	}
	var record map[string]any
	ids := droppedThinkingIDs(params.Messages, entries)
	if len(ids) > 0 {
		record = map[string]any{droppedUnderField: systemAndToolsID(params), droppedBlocksField: ids}
	}
	if len(entries) > 0 {
		slog.Debug("anthropic_input_transformations", "model", params.Model, "entries", len(entries), "recorded", len(ids))
	}
	state.SetMetadata(thinkingDroppedKey, record)
}

// blockAt returns the block of sent that path names in the form
// "messages.N.content.M", or nil when it names none.
func blockAt(sent []MessageParam, path string) *ContentBlock {
	parts := strings.Split(path, ".")
	if len(parts) != 4 || parts[0] != "messages" || parts[2] != "content" {
		return nil
	}
	message, err := strconv.Atoi(parts[1])
	if err != nil || message < 0 || message >= len(sent) {
		return nil
	}
	block, err := strconv.Atoi(parts[3])
	if err != nil || block < 0 || block >= len(sent[message].Content) {
		return nil
	}
	return sent[message].Content[block]
}

// nextThinkingFallback recovers from 400 invalid_request_error responses caused
// by stale replayed thinking-block signatures (prefix changed while thinking is
// off or on a model/proxy without drop_block) or by a server/proxy rejecting
// thinking.block_binding / thinking-binding-controls-2026-08-01. Each fallback
// strictly shrinks the request state (clearing BlockBinding, then stripping
// replayed thinking blocks), bounding retries to at most two attempts. A
// refused block_binding is remembered for the model on the provider, which
// serves one endpoint, so its later requests leave the binding out. Stripped
// thinking is recorded in state, which marks the reply with thinkingResetKey
// so that the conversation's later requests leave the same blocks out. msg is
// the error's message in lower case.
func (p *Provider) nextThinkingFallback(params *MessageRequest, msg string, state streaming.StreamStateInterface) (*MessageRequest, string, bool) {
	if hasReplayedThinkingBlocks(params.Messages) &&
		strings.Contains(msg, "thinking") &&
		(strings.Contains(msg, "signature") || strings.Contains(msg, "bound to a different conversation")) {
		state.SetMetadata(thinkingResetKey, true)
		return stripThinkingBlocks(params), "thinking_signature_mismatch", true
	}

	if params.Thinking != nil && params.Thinking.BlockBinding != nil &&
		(strings.Contains(msg, "block_binding") ||
			strings.Contains(msg, "prefix_mismatch_behavior") ||
			strings.Contains(msg, "thinking-binding-controls") ||
			strings.Contains(msg, "anthropic-beta")) {
		p.bindingRefused.Store(params.Model, struct{}{})
		return withoutBlockBinding(params), "unsupported_block_binding", true
	}

	return nil, "", false
}

// nextFallback returns the request to send in place of params after the API
// refused it with err, the reason, and whether there is one: only a 400
// invalid_request_error that names something a fallback can take out of the
// request has one. Each fallback strictly shrinks the request, so they bound
// the retries between them.
func (p *Provider) nextFallback(params *MessageRequest, req *contract.CompletionRequest, err error, state streaming.StreamStateInterface) (*MessageRequest, string, bool) {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || !strings.EqualFold(apiErr.Type, "invalid_request_error") {
		return nil, "", false
	}
	msg := strings.ToLower(apiErr.Message)
	if next, reason, ok := p.nextThinkingFallback(params, msg, state); ok {
		return next, reason, true
	}
	return p.nextStructuredOutputFallback(params, req, msg)
}

// nextStructuredOutputFallback recovers from the API refusing how a response
// schema was sent. output_config.format takes a subset of JSON Schema and
// caps a schema's optional and union-typed properties, and the API is the
// authority on both, so a schema it refuses there goes to the
// extract_structured_data tool, which takes any schema. The newest models in
// turn refuse a forced tool_choice, which then leaves that tool available but
// not compelled. Both refusals are remembered on the provider, which serves
// one endpoint, so that later requests skip the failing attempt.
func (p *Provider) nextStructuredOutputFallback(params *MessageRequest, req *contract.CompletionRequest, msg string) (*MessageRequest, string, bool) {
	// A refusal of a tool's own input_schema is not about the response schema.
	if params.OutputConfig != nil && params.OutputConfig.Format != nil &&
		(strings.Contains(msg, "output_config") || strings.Contains(msg, "schema") && !strings.Contains(msg, "input_schema")) {
		p.formatRefused.Store(formatKey(params.OutputConfig.Format), struct{}{})
		return p.withRefusals(withSchemaTool(params, req), req), "unsupported_output_format", true
	}

	if params.ToolChoice != nil && strings.Contains(msg, "tool_choice") {
		p.toolChoiceRefused.Store(params.Model, struct{}{})
		return withoutToolChoice(params), "unsupported_tool_choice", true
	}

	return nil, "", false
}

// unsupportedOutputSchemaKeywords lists the JSON Schema validation keywords
// that Anthropic's native output_config.format mode rejects. outputSchema
// moves them into the node's description.
var unsupportedOutputSchemaKeywords = [...]string{
	"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "minLength",
	"maxLength", "minItems", "maxItems", "uniqueItems", "minProperties", "maxProperties",
}

// outputSchema returns a copy of s shaped for output_config.format, and
// whether that mode can carry it; s.Raw is left as it is. Objects get
// additionalProperties=false, oneOf becomes anyOf, and the validation keywords
// the mode rejects move into the node's description, where the model still
// reads them while the caller's validation goes on enforcing them. The mode
// fills in only the keys an object lists, so an object that takes others, a
// map or one that lists none, is accepted and then only ever returned as {}:
// a schema holding one reports false.
func outputSchema(s *schema.Schema) (map[string]any, bool) {
	copied := schema.DeepCopyMap(s.Raw)
	if copied == nil {
		copied = map[string]any{}
	}
	faithful := true
	var shape func(node map[string]any)
	shape = func(node map[string]any) {
		if !shapeOutputSchemaNode(node) {
			faithful = false
		}
		visitSubschemas(node, shape)
	}
	shape(copied)
	return copied, faithful
}

// shapeOutputSchemaNode shapes one schema node for output_config.format and
// reports whether the mode can carry it.
func shapeOutputSchemaNode(node map[string]any) bool {
	var constraints []string
	for _, key := range unsupportedOutputSchemaKeywords {
		value, ok := node[key]
		if !ok {
			continue
		}
		// The mode enforces an array's minItems of 0 or 1 itself.
		if text := fmt.Sprint(value); key == "minItems" && (text == "0" || text == "1") {
			continue
		}
		constraints = append(constraints, fmt.Sprintf("%s: %v", key, value))
		delete(node, key)
	}
	if len(constraints) > 0 {
		note := "{" + strings.Join(constraints, ", ") + "}"
		if description, _ := node["description"].(string); description != "" {
			note = description + "\n\n" + note
		}
		node["description"] = note
	}
	if _, hasAnyOf := node["anyOf"]; !hasAnyOf {
		if oneOf, hasOneOf := node["oneOf"]; hasOneOf {
			node["anyOf"] = oneOf
			delete(node, "oneOf")
		}
	}
	if !declaresObject(node) && node["properties"] == nil {
		return true
	}
	properties, _ := node["properties"].(map[string]any)
	extra, open := node["additionalProperties"]
	node["additionalProperties"] = false
	return len(properties) > 0 && (!open || extra == false)
}

func declaresObject(node map[string]any) bool {
	switch t := node["type"].(type) {
	case string:
		return t == "object"
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok && s == "object" {
				return true
			}
		}
	}
	return false
}

func visitSubschemas(node map[string]any, visit func(map[string]any)) {
	for key, value := range node {
		switch key {
		case "$defs", "definitions", "properties", "patternProperties", "dependentSchemas", "dependencies":
			if children, ok := value.(map[string]any); ok {
				for _, child := range children {
					if childMap, ok := child.(map[string]any); ok {
						visit(childMap)
					}
				}
			}
		case "allOf", "anyOf", "oneOf", "prefixItems", "items":
			switch v := value.(type) {
			case []any:
				for _, child := range v {
					if childMap, ok := child.(map[string]any); ok {
						visit(childMap)
					}
				}
			case map[string]any:
				visit(v)
			}
		case "additionalProperties", "additionalItems", "unevaluatedProperties", "unevaluatedItems", "propertyNames", "contains", "not", "if", "then", "else", "contentSchema":
			if childMap, ok := value.(map[string]any); ok {
				visit(childMap)
			}
		}
	}
}

// completeStructuredOutput finishes a tool-based structured-output turn. A
// request whose schema is not on output_config.format carries it on the synthetic
// extract_structured_data tool and the model's call is the answer: its data
// argument becomes the reply's content. The stop reason flips from ToolUse to
// EndTurn so the agent loop terminates instead of issuing another call
// against a transcript that ends with this synthetic assistant message
// (Anthropic 4.x rejects assistant prefill). It reports false, sending
// nothing, when no well-formed call to the tool was made.
func completeStructuredOutput(streamCore *streaming.StreamingCore) bool {
	for _, tc := range streamCore.GetState().GetToolCalls() {
		if tc.Name != structuredOutputToolName {
			continue
		}
		var args map[string]any
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
			continue
		}
		data, ok := args["data"]
		if !ok {
			continue
		}
		dataJSON, err := json.Marshal(data)
		if err != nil {
			continue
		}
		streamCore.SetStopReason(messages.StopReasonEndTurn)
		streamCore.CompleteWithContent(string(dataJSON))
		return true
	}
	return false
}

// structuredOutputTool creates the synthetic tool that carries a structured
// output schema where output_config.format does not: for a legacy model, or a
// schema that mode cannot carry or the API refused there.
func structuredOutputTool(s *schema.Schema) *Tool {
	if s == nil {
		return &Tool{}
	}

	return &Tool{
		Name:        structuredOutputToolName,
		Description: "Extract and structure data according to the specified schema",
		InputSchema: InputSchema{
			Type:       "object",
			Properties: map[string]any{"data": s.Raw},
			Required:   []string{"data"},
		},
	}
}

// toolParam converts a tool schema to Anthropic format.
// InputSchema.Properties accepts a raw map, so we pass it directly.
func toolParam(s *schema.ToolSchema) *Tool {
	if s == nil {
		return &Tool{}
	}
	return &Tool{
		Name:        s.Title(),
		Description: s.Description(),
		InputSchema: InputSchema{
			Type:       "object",
			Properties: s.Properties(),
			Required:   s.Required(),
		},
	}
}

// textBlock builds a "text" content block.
func textBlock(text string) *ContentBlock {
	return &ContentBlock{Type: "text", Text: text}
}

func joinSystemPrompt(msgs []messages.ChatMessage) string {
	var first string
	var b strings.Builder
	count := 0
	for i := range msgs {
		if msgs[i].Role != messages.MessageRoleSystem {
			continue
		}
		content := strings.TrimSpace(msgs[i].GetContent())
		if content == "" {
			continue
		}
		if count == 0 {
			first = content
		} else {
			if count == 1 {
				b.WriteString(first)
			}
			b.WriteString("\n\n")
			b.WriteString(content)
		}
		count++
	}
	if count <= 1 {
		return first
	}
	return b.String()
}

// messagesToParams converts a transcript into Messages API turns, returning
// the system prompt separately (the API takes it at the top level).
func messagesToParams(msgs []messages.ChatMessage, replay *contract.ReplayCache) ([]MessageParam, string) {
	var anthropicMessages []MessageParam
	reset := thinkingResetIndex(msgs)

	for i, msg := range msgs {
		if param, ok := messageToParam(msg, i >= reset, replay); ok {
			anthropicMessages = append(anthropicMessages, param)
		}
	}

	return anthropicMessages, joinSystemPrompt(msgs)
}

func messageToParam(msg messages.ChatMessage, includeThinking bool, replay *contract.ReplayCache) (MessageParam, bool) {
	msg.FlattenAssistantText()
	switch msg.Role {
	case messages.MessageRoleUser:
		// Handle multimodal content
		if len(msg.Parts) > 0 {
			var blocks []*ContentBlock
			hasTextPart := false
			for _, part := range msg.Parts {
				switch part.Type {
				case "text":
					hasTextPart = true
					if strings.TrimSpace(part.Text) != "" {
						blocks = append(blocks, textBlock(part.Text))
					}
				case "image_base64":
					// Anthropic expects base64 images with media type
					blocks = append(blocks, &ContentBlock{
						Type: "image",
						Source: &ImageSource{
							Type:      "base64",
							MediaType: part.MimeType,
							Data:      part.ImageData,
						},
					})
				case "image_url":
					// For URL images, we'd need to download and convert to base64
					// For now, skip URL images for Anthropic
				}
			}
			if !hasTextPart && strings.TrimSpace(msg.Content) != "" {
				blocks = append([]*ContentBlock{textBlock(msg.Content)}, blocks...)
			}
			if len(blocks) > 0 {
				return MessageParam{Role: "user", Content: blocks}, true
			}
		} else if strings.TrimSpace(msg.Content) != "" {
			// Backward compatibility: simple text content
			return MessageParam{Role: "user", Content: []*ContentBlock{textBlock(msg.Content)}}, true
		}

	case messages.MessageRoleAssistant:
		// Thinking the API refused stays out of every later request.
		var blocks []*ContentBlock
		if includeThinking {
			blocks = ReplayThinkingBlocks(msg)
		}

		hasTextPart := false
		for _, part := range msg.Parts {
			if part.Type == "text" {
				hasTextPart = true
				if strings.TrimSpace(part.Text) != "" {
					blocks = append(blocks, textBlock(part.Text))
				}
			}
		}
		if !hasTextPart && strings.TrimSpace(msg.Content) != "" {
			blocks = append(blocks, textBlock(msg.Content))
		}
		for _, tc := range msg.ToolCalls {
			// Anthropic requires the input field even for tools with
			// no parameters; invalid argument JSON degrades to {}.
			blocks = append(blocks, &ContentBlock{
				Type:  "tool_use",
				ID:    tc.ID,
				Name:  tc.Name,
				Input: replay.AnthropicInput(tc.Arguments),
			})
		}
		if len(blocks) > 0 {
			return MessageParam{Role: "assistant", Content: blocks}, true
		}

	case messages.MessageRoleTool:
		content := msg.GetContent()
		if strings.TrimSpace(msg.ToolCallID) != "" {
			// A durably recorded failure travels as is_error, so the
			// model can tell "ran and failed" from ordinary output.
			succeeded, known := msg.ToolSucceeded()
			isError := known && !succeeded
			result := &ContentBlock{
				Type:      "tool_result",
				ToolUseID: msg.ToolCallID,
				IsError:   &isError,
			}
			// The API rejects empty text blocks; a tool that produced no
			// output sends a bare tool_result (content is optional there).
			if strings.TrimSpace(content) != "" {
				result.Content = []*ContentBlock{textBlock(content)}
			}
			return MessageParam{Role: "user", Content: []*ContentBlock{result}}, true
		} else if strings.TrimSpace(content) != "" {
			return MessageParam{Role: "user", Content: []*ContentBlock{textBlock(content)}}, true
		}
	}
	return MessageParam{}, false
}
