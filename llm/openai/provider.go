package openai

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/streaming"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
)

type apiMode string

const (
	apiModeChat      apiMode = "chat"
	apiModeResponses apiMode = "responses"
)

var _ contract.LLM = (*Provider)(nil)

// Provider serves OpenAI's Responses API and, for any custom base URL, the
// Chat Completions API of OpenAI-compatible servers. Gateways with
// extensions of their own (llm/openrouter, llm/deepseek) build on this
// package's transport rather than on this provider.
type Provider struct {
	client  *Client
	baseURL string
	apiMode apiMode
}

// NewProvider returns a provider for the public OpenAI API when baseURL is
// empty (Responses mode), or the Chat Completions API at baseURL otherwise.
func NewProvider(apiKey, baseURL string, opts ...ClientOption) *Provider {
	trimmedBaseURL := strings.TrimSpace(baseURL)
	mode := apiModeResponses
	if trimmedBaseURL != "" {
		mode = apiModeChat
	}

	return &Provider{
		client:  NewClient(apiKey, trimmedBaseURL, opts...),
		baseURL: trimmedBaseURL,
		apiMode: mode,
	}
}

// NewResponsesProvider returns a native Responses API provider whose
// transport points at baseURL. NewProvider selects the Chat Completions
// compatibility path for any explicit base URL; hosts (and tests) that serve
// the Responses API elsewhere use this constructor instead.
func NewResponsesProvider(apiKey, baseURL string, opts ...ClientOption) *Provider {
	p := NewProvider(apiKey, "", opts...)
	p.client = NewClient(apiKey, strings.TrimSpace(baseURL), opts...)
	return p
}

// ChatCompletionStream implements the event-based streaming interface.
func (o Provider) ChatCompletionStream(ctx context.Context, req *contract.CompletionRequest, processor contract.EventStreamProcessor) <-chan *messages.StreamEvent {
	var adapter streaming.ProviderAdapter = NewChatAdapter()
	if o.apiMode == apiModeResponses {
		adapter = NewResponsesAdapter(req.Model)
	}

	return contract.RunStream(ctx, req.Timeout, req.Deadline, processor, adapter, func(ctx context.Context, streamCore *streaming.StreamingCore) {
		if err := o.streamCompletion(ctx, req, streamCore); err != nil {
			streamCore.EmitError(err)
		}
	})
}

func (o Provider) streamCompletion(ctx context.Context, req *contract.CompletionRequest, streamCore *streaming.StreamingCore) error {
	switch o.apiMode {
	case apiModeResponses:
		return o.streamResponses(ctx, req, streamCore)
	default:
		return o.streamChatCompletions(ctx, req, streamCore)
	}
}

func (o Provider) streamChatCompletions(ctx context.Context, req *contract.CompletionRequest, streamCore *streaming.StreamingCore) error {
	params := prepareChatCompletionRequest(req)
	isStreaming := req.IsStreaming()
	slog.Debug("openai_chat_completion_started", "stream", isStreaming, "base_url", o.baseURL)

	if isStreaming {
		return StreamChat(ctx, o.client, params, streamCore)
	}
	return CompleteChat(ctx, o.client, params, streamCore)
}

func (o Provider) streamResponses(ctx context.Context, req *contract.CompletionRequest, streamCore *streaming.StreamingCore) error {
	params := prepareResponsesRequest(req)
	isStreaming := req.IsStreaming()
	slog.Debug("openai_responses_started", "stream", isStreaming, "base_url", o.baseURL)

	if isStreaming {
		return StreamResponses(ctx, o.client, params, streamCore)
	}
	return CompleteResponses(ctx, o.client, params, streamCore)
}

// BuildChatCompletionRequest converts a completion request into the Chat
// Completions wire shape shared by OpenAI-compatible providers. Messages map
// 1:1 and in order to req.Messages, so callers can annotate them by index.
func BuildChatCompletionRequest(req *contract.CompletionRequest) *ChatCompletionRequest {
	params := buildChatCompletionShell(req)
	params.Messages = messagesToChatCompletionParams(req.Messages)
	return params
}

func buildChatCompletionShell(req *contract.CompletionRequest) *ChatCompletionRequest {
	params := &ChatCompletionRequest{
		Model:  req.Model,
		replay: req.Replay,
	}
	if req.Temperature != nil {
		temp := float64(*req.Temperature)
		params.Temperature = &temp
	}
	params.TopP, params.PresencePenalty = req.Sampling.TopP, req.Sampling.PresencePenalty
	params.TopK, params.MinP = req.Sampling.TopK, req.Sampling.MinP

	if req.MaxTokens > 0 {
		maxTokens := int64(req.MaxTokens)
		params.MaxCompletionTokens = &maxTokens
	}
	if effort, ok := reasoningEffortFromThinking(req.ThinkingEffort); ok {
		params.ReasoningEffort = effort
	}
	params.ServiceTier = wireServiceTier(req, false)
	if req.ResponseSchema != nil {
		params.ResponseFormat = chatResponseFormatFromSchema(req.ResponseSchema)
	}
	if len(req.Tools) > 0 {
		params.Tools = make([]ChatTool, 0, len(req.Tools))
		for _, tool := range req.Tools {
			params.Tools = append(params.Tools, toolToChatCompletionTool(tool.GetSchema()))
		}
	}

	return params
}

// ReplayAssistantReasoning copies each assistant message's captured reasoning
// onto the outgoing request as `reasoning_content` and returns how many
// messages were annotated. Messages map 1:1 to req.Messages, so callers can
// annotate them by index. Reasoning models that reject a follow-up missing
// reasoning_content on the prior assistant turn (DeepSeek's, and compatible
// gateways) rely on this replay.
func ReplayAssistantReasoning(params *ChatCompletionRequest, msgs []messages.ChatMessage) int {
	replayed := 0
	for i, msg := range msgs {
		if msg.Role != messages.MessageRoleAssistant || msg.Reasoning == "" || i >= len(params.Messages) {
			continue
		}
		params.Messages[i].ReasoningContent = msg.Reasoning
		replayed++
	}
	return replayed
}

// ReasoningReplay returns the reasoning items that lead a replayed assistant
// turn. BuildResponsesRequest replays the encrypted items the OpenAI API
// returned; a gateway with its own reasoning format supplies its own.
type ReasoningReplay func(msg messages.ChatMessage, model string) []ResponseInputItem

// BuildResponsesRequest converts a completion request into the Responses API
// wire shape, replaying OpenAI's encrypted reasoning items.
func BuildResponsesRequest(req *contract.CompletionRequest) *ResponsesRequest {
	sampled := *req
	AdaptResponsesSampling(&sampled)
	return buildResponsesRequest(&sampled, ReplayReasoningItems, wireServiceTier(req, true))
}

// AdaptResponsesSampling clears from req the sampling controls the native
// Responses API would not take, and returns a note for each one cleared.
// BuildResponsesRequest applies it, so preparing a request with it only makes
// the omissions visible. The API has top_p alone, and a reasoning model
// answers it with "Unsupported parameter": top_p goes whenever the request
// carries a reasoning block.
func AdaptResponsesSampling(req *contract.CompletionRequest) []contract.RequestAdaptation {
	notes := req.Sampling.Omit("not in the OpenAI Responses API", contract.ParameterTopK, contract.ParameterMinP, contract.ParameterPresencePenalty)
	if responsesReasoning(req) != nil {
		notes = append(notes, req.Sampling.Omit("unsupported by OpenAI reasoning models", contract.ParameterTopP)...)
	}
	return notes
}

// BuildResponsesRequestWith builds a gateway Responses body with its own
// reasoning replay. Native-only tiers must not reach these endpoints.
func BuildResponsesRequestWith(req *contract.CompletionRequest, replay ReasoningReplay) *ResponsesRequest {
	return buildResponsesRequest(req, replay, wireServiceTier(req, false))
}

// BuildResponsesRequestShellWith builds the outer ResponsesRequest fields
// (including instructions and tools) without materializing Input items, for
// gateway extensions that encode Input through EncodeResponsesWire.
func BuildResponsesRequestShellWith(req *contract.CompletionRequest) *ResponsesRequest {
	return buildResponsesRequestShell(req, wireServiceTier(req, false))
}

// SupportsUltrafast reports whether the exact model slug is documented for
// ultrafast processing on the native OpenAI Responses API.
func SupportsUltrafast(model string) bool {
	switch model {
	case "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6-astra", "gpt-6.1-sol":
		return true
	}
	return false
}

func wireServiceTier(req *contract.CompletionRequest, nativeResponses bool) string {
	tier := req.RequestedServiceTier()
	if (nativeResponses || tier != contract.ServiceTierUltrafast) && SupportsServiceTier(req.Model, tier, req.KnownCapabilities()) {
		return tier
	}
	return ""
}

// SupportsServiceTier checks model and catalog policy for the native OpenAI
// Responses endpoint. A compatible endpoint further restricts the tiers.
func SupportsServiceTier(model, tier string, caps contract.ModelCapabilities) bool {
	if caps.ServiceTierRuledOut() || (caps.ServiceTiers != nil && !slices.Contains(caps.ServiceTiers, tier)) {
		return false
	}
	return tier == ServiceTierPriority || (tier == contract.ServiceTierUltrafast && SupportsUltrafast(model))
}

func buildResponsesRequest(req *contract.CompletionRequest, replay ReasoningReplay, tier string) *ResponsesRequest {
	params := buildResponsesRequestShell(req, tier)
	params.Input, _ = messagesToResponsesInput(req.Messages, req.Model, replay)
	return params
}

func buildResponsesRequestShell(req *contract.CompletionRequest, tier string) *ResponsesRequest {
	// Reasoning models emit reasoning items whether or not an effort was
	// requested, so ask for the encrypted state unconditionally. Every host
	// served in Responses mode — api.openai.com and the gateways built on
	// this builder — accepts the stateless form.
	stateless := false
	params := &ResponsesRequest{
		Model:          req.Model,
		Instructions:   joinSystemInstructions(req.Messages),
		PromptCacheKey: req.PromptCacheKey,
		Include:        []string{IncludeReasoningEncryptedContent},
		Store:          &stateless,
	}
	if req.Temperature != nil {
		temp := float64(*req.Temperature)
		params.Temperature = &temp
	}
	// The Responses API has top_p but no other sampling control. A gateway
	// takes it as given; the native builder has adapted it already.
	params.TopP = req.Sampling.TopP

	if req.MaxTokens > 0 {
		maxTokens := int64(req.MaxTokens)
		params.MaxOutputTokens = &maxTokens
	}
	params.Reasoning = responsesReasoning(req)
	params.ServiceTier = tier
	if req.ResponseSchema != nil {
		params.Text = responsesTextConfigFromSchema(req.ResponseSchema)
	}
	if len(req.Tools) > 0 {
		params.Tools = make([]ResponsesTool, 0, len(req.Tools))
		for _, tool := range req.Tools {
			params.Tools = append(params.Tools, toolToResponsesFunctionTool(tool.GetSchema()))
		}
	}

	return params
}

func joinSystemInstructions(msgs []messages.ChatMessage) string {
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

func chatResponseFormatFromSchema(s *schema.Schema) *ResponseFormat {
	if s == nil {
		return nil
	}

	strict := s.Strict
	return &ResponseFormat{
		Type: "json_schema",
		JSONSchema: &JSONSchemaSpec{
			Name:        "response",
			Description: "Structured response",
			Schema:      normalizeSchema(s),
			Strict:      &strict,
		},
	}
}

func responsesTextConfigFromSchema(s *schema.Schema) *TextConfig {
	if s == nil {
		return nil
	}

	strict := s.Strict
	return &TextConfig{
		Format: &TextFormat{
			Type:        "json_schema",
			Name:        "response",
			Description: "Structured response",
			Schema:      normalizeSchema(s),
			Strict:      &strict,
		},
	}
}

func toolToChatCompletionTool(ts *schema.ToolSchema) ChatTool {
	return ChatTool{
		Type: "function",
		Function: FunctionDef{
			Name:        ts.Title(),
			Description: ts.Description(),
			Parameters:  ts.Parameters(),
		},
	}
}

func toolToResponsesFunctionTool(ts *schema.ToolSchema) ResponsesTool {
	params := ts.Parameters()
	strict := ts != nil && ts.Strict
	if strict {
		params = deepCopyMap(params)
		if missing := strictJSONSchemaCompatibilityIssue(params); missing != "" {
			strict = false
			slog.Warn("openai_responses_tool_strict_downgraded",
				"tool", ts.Title(),
				"missing_required", missing,
			)
		} else {
			addObjectAdditionalPropertiesFalse(params)
		}
	}

	return ResponsesTool{
		Type:        "function",
		Name:        ts.Title(),
		Description: ts.Description(),
		Parameters:  params,
		Strict:      &strict,
	}
}

func messagesToChatCompletionParams(msgs []messages.ChatMessage) []ChatMessage {
	result := make([]ChatMessage, 0, len(msgs))
	for _, msg := range msgs {
		result = append(result, messageToChatCompletionParam(msg))
	}
	return result
}

func messageToChatCompletionParam(msg messages.ChatMessage) ChatMessage {
	msg.FlattenAssistantText()
	switch msg.Role {
	case messages.MessageRoleSystem:
		return ChatMessage{Role: "system", Content: msg.GetContent()}
	case messages.MessageRoleTool:
		return ChatMessage{Role: "tool", Content: msg.GetContent(), ToolCallID: msg.ToolCallID}
	case messages.MessageRoleAssistant:
		assistant := ChatMessage{Role: "assistant"}
		if content := msg.GetContent(); content != "" {
			assistant.Content = content
		}
		if len(msg.ToolCalls) > 0 {
			assistant.ToolCalls = make([]ChatToolCall, 0, len(msg.ToolCalls))
			for _, toolCall := range msg.ToolCalls {
				assistant.ToolCalls = append(assistant.ToolCalls, ChatToolCall{
					ID:   toolCall.ID,
					Type: "function",
					Function: ChatToolCallFunc{
						Name:      toolCall.Name,
						Arguments: toolCall.Arguments,
					},
				})
			}
		}
		return assistant
	default:
		content := make([]ChatContentPart, 0, len(msg.Parts)+1)
		for _, part := range msg.Parts {
			switch part.Type {
			case "text":
				content = append(content, ChatContentPart{Type: "text", Text: part.Text})
			case "image_base64":
				content = append(content, ChatContentPart{
					Type:     "image_url",
					ImageURL: &ChatImageURL{URL: "data:" + part.MimeType + ";base64," + part.ImageData},
				})
			case "image_url":
				content = append(content, ChatContentPart{
					Type:     "image_url",
					ImageURL: &ChatImageURL{URL: part.ImageURL},
				})
			}
		}
		if len(content) == 0 {
			content = append(content, ChatContentPart{Type: "text", Text: msg.GetContent()})
		}
		return ChatMessage{Role: "user", Content: content}
	}
}

func messagesToResponsesInput(msgs []messages.ChatMessage, model string, replay ReasoningReplay) ([]ResponseInputItem, string) {
	items := make([]ResponseInputItem, 0, len(msgs))
	systemParts := make([]string, 0, len(msgs))
	replayedToolCallIDs := make(map[string]struct{})

	for messageIndex, msg := range msgs {
		if msg.Role == messages.MessageRoleSystem {
			if content := strings.TrimSpace(msg.GetContent()); content != "" {
				systemParts = append(systemParts, content)
			}
			continue
		}
		items = append(items, messageToResponsesInputItems(msg, model, messageIndex, replayedToolCallIDs, replay)...)
	}

	return items, strings.Join(systemParts, "\n\n")
}

func messageToResponsesInputItems(msg messages.ChatMessage, model string, messageIndex int, replayedToolCallIDs map[string]struct{}, replay ReasoningReplay) []ResponseInputItem {
	switch msg.Role {
	case messages.MessageRoleUser:
		content := responseInputContentFromMessage(msg)
		if len(content) == 0 {
			return nil
		}
		return []ResponseInputItem{
			{Role: "user", Content: content},
		}
	case messages.MessageRoleAssistant:
		// Reasoning leads the turn: the API wants every item between the last
		// user message and the function call output passed back untouched, in
		// the order the model emitted them.
		replayedReasoning := replay(msg, model)
		items := make([]ResponseInputItem, 0, len(replayedReasoning)+len(msg.ToolCalls)+1)
		items = append(items, replayedReasoning...)
		if msg.HasTextBlocks() {
			for _, block := range msg.TextBlocks {
				items = append(items, ResponseInputItem{
					Type: "message", Role: "assistant", Phase: block.Phase,
					ID:     responseReplayMessageID(messageIndex) + "_" + block.ID,
					Status: "completed", Content: []ResponseOutputContent{responseOutputTextContent(block.Text)},
				})
			}
		} else if content := responseOutputContentFromMessage(msg); len(content) > 0 {
			items = append(items, ResponseInputItem{
				Type: "message", Role: "assistant", ID: responseReplayMessageID(messageIndex),
				Status: "completed", Content: content,
			})
		}
		for toolIndex, toolCall := range msg.ToolCalls {
			if strings.TrimSpace(toolCall.Name) == "" {
				continue
			}
			callID := responseReplayToolCallID(toolCall.ID, messageIndex, toolIndex)
			replayedToolCallIDs[callID] = struct{}{}
			// arguments is required on the wire; parameterless calls replay
			// as "{}".
			arguments := toolCall.Arguments
			if strings.TrimSpace(arguments) == "" {
				arguments = "{}"
			}
			items = append(items, ResponseInputItem{
				Type:      "function_call",
				CallID:    callID,
				Name:      toolCall.Name,
				Arguments: arguments,
				Status:    "completed",
			})
		}
		return orderResponseInput(msg, messageIndex, items)
	case messages.MessageRoleTool:
		callID := strings.TrimSpace(msg.ToolCallID)
		if _, ok := replayedToolCallIDs[callID]; !ok {
			return nil
		}
		output := msg.GetContent()
		return []ResponseInputItem{
			{
				Type:   "function_call_output",
				CallID: callID,
				Output: &output,
				Status: "completed",
			},
		}
	default:
		return nil
	}
}

func responseInputContentFromMessage(msg messages.ChatMessage) []ResponseInputContent {
	content := make([]ResponseInputContent, 0, len(msg.Parts)+1)
	for _, part := range msg.Parts {
		switch part.Type {
		case "text":
			content = append(content, ResponseInputContent{Type: "input_text", Text: part.Text})
		case "image_base64":
			content = append(content, ResponseInputContent{
				Type:     "input_image",
				Detail:   "auto",
				ImageURL: "data:" + part.MimeType + ";base64," + part.ImageData,
			})
		case "image_url":
			content = append(content, ResponseInputContent{
				Type:     "input_image",
				Detail:   "auto",
				ImageURL: part.ImageURL,
			})
		}
	}
	if len(content) == 0 {
		if text := msg.GetContent(); text != "" {
			content = append(content, ResponseInputContent{Type: "input_text", Text: text})
		}
	}
	return content
}

func responseOutputContentFromMessage(msg messages.ChatMessage) []ResponseOutputContent {
	content := make([]ResponseOutputContent, 0, len(msg.Parts)+1)
	for _, part := range msg.Parts {
		if part.Type == "text" {
			content = append(content, responseOutputTextContent(part.Text))
		}
	}
	if len(content) == 0 {
		if text := msg.GetContent(); text != "" {
			content = append(content, responseOutputTextContent(text))
		}
	}
	return content
}

func responseOutputTextContent(text string) ResponseOutputContent {
	return ResponseOutputContent{
		Type:        "output_text",
		Text:        text,
		Annotations: []any{},
	}
}

func responsesReasoning(req *contract.CompletionRequest) *ReasoningParam {
	capable := req.KnownCapabilities().Reasoning
	if capable != nil && !*capable {
		return nil
	}
	// A known reasoning model can think at its default effort even when Off
	// or Dynamic omits effort. Request its visible summary independently.
	// With unknown capabilities, only opt in when the caller asks to think;
	// sending this block speculatively can break non-reasoning models.
	if capable == nil && !req.ThinkingEffort.IsEnabled() {
		return nil
	}
	effort, _ := reasoningEffortFromThinking(req.ThinkingEffort)
	return &ReasoningParam{Effort: effort, Summary: "auto"}
}

// reasoningEffortFromThinking maps a ThinkingEffort to OpenAI's reasoning_effort enum.
// Off and Dynamic return ok=false (omit the param; OpenAI has no dynamic mode,
// so it falls back to the model's default). A Budget is reduced to its nearest
// level. OpenAI has no "max", so max clamps to xhigh.
func reasoningEffortFromThinking(effort contract.ThinkingEffort) (ReasoningEffort, bool) {
	if !effort.IsEnabled() || effort.IsDynamic() {
		return "", false
	}
	switch effort.AsLevel(contract.LevelMedium) {
	case contract.LevelMinimal:
		return ReasoningEffortMinimal, true
	case contract.LevelLow:
		return ReasoningEffortLow, true
	case contract.LevelMedium:
		return ReasoningEffortMedium, true
	case contract.LevelHigh:
		return ReasoningEffortHigh, true
	case contract.LevelXHigh, contract.LevelMax:
		return ReasoningEffortXhigh, true
	default:
		return ReasoningEffortMedium, true
	}
}

func normalizeSchema(s *schema.Schema) map[string]any {
	if s == nil {
		return nil
	}

	schemaCopy := deepCopyMap(s.Raw)
	if !s.Strict {
		return schemaCopy
	}

	normalizeStrictJSONSchema(schemaCopy)
	return schemaCopy
}

// normalizeStrictJSONSchema walks a JSON-schema map and normalizes every object
// node to satisfy OpenAI Structured Outputs strict mode: sets
// additionalProperties=false and marks every declared property as required.
func normalizeStrictJSONSchema(node map[string]any) {
	if node == nil {
		return
	}
	if t, _ := node["type"].(string); t == "object" {
		node["additionalProperties"] = false
		if props, ok := node["properties"].(map[string]any); ok {
			node["required"] = slices.Sorted(maps.Keys(props))
		}
	}
	walkJSONSchemaChildren(node, normalizeStrictJSONSchema)
}

// addObjectAdditionalPropertiesFalse walks a JSON-schema map and sets
// additionalProperties=false on every object node that doesn't already set it.
// Preserves the declared required fields — callers using this for strict tool
// schemas should verify compatibility with strictJSONSchemaCompatibilityIssue.
func addObjectAdditionalPropertiesFalse(node map[string]any) {
	if node == nil {
		return
	}
	if t, _ := node["type"].(string); t == "object" {
		if _, set := node["additionalProperties"]; !set {
			node["additionalProperties"] = false
		}
	}
	walkJSONSchemaChildren(node, addObjectAdditionalPropertiesFalse)
}

// strictJSONSchemaCompatibilityIssue returns a comma-separated list of property
// names that are declared but not marked required on the first incompatible
// object node found. Returns "" when every object node in the tree marks all
// declared properties as required (the OpenAI strict-mode requirement).
func strictJSONSchemaCompatibilityIssue(node map[string]any) string {
	if node == nil {
		return ""
	}
	if t, _ := node["type"].(string); t == "object" {
		if props, ok := node["properties"].(map[string]any); ok {
			required := schemaRequiredSet(node["required"])
			missing := make([]string, 0, len(props))
			for name := range props {
				if _, ok := required[name]; !ok {
					missing = append(missing, name)
				}
			}
			if len(missing) > 0 {
				slices.Sort(missing)
				return strings.Join(missing, ", ")
			}
		}
	}

	var issue string
	walkJSONSchemaChildren(node, func(child map[string]any) {
		if issue != "" {
			return
		}
		issue = strictJSONSchemaCompatibilityIssue(child)
	})
	return issue
}

func walkJSONSchemaChildren(node map[string]any, visit func(child map[string]any)) {
	if node == nil || visit == nil {
		return
	}

	if props, ok := node["properties"].(map[string]any); ok {
		for _, prop := range props {
			if propMap, ok := prop.(map[string]any); ok {
				visit(propMap)
			}
		}
	}

	for _, defsKey := range []string{"$defs", "definitions"} {
		if defs, ok := node[defsKey].(map[string]any); ok {
			for _, def := range defs {
				if defMap, ok := def.(map[string]any); ok {
					visit(defMap)
				}
			}
		}
	}

	if items, ok := node["items"].(map[string]any); ok {
		visit(items)
	} else if itemsList, ok := node["items"].([]any); ok {
		for _, item := range itemsList {
			if itemMap, ok := item.(map[string]any); ok {
				visit(itemMap)
			}
		}
	}

	for _, unionKey := range []string{"anyOf", "oneOf"} {
		if variants, ok := node[unionKey].([]any); ok {
			for _, variant := range variants {
				if variantMap, ok := variant.(map[string]any); ok {
					visit(variantMap)
				}
			}
		}
	}
}

func schemaRequiredSet(raw any) map[string]struct{} {
	required := make(map[string]struct{})
	switch values := raw.(type) {
	case []string:
		for _, value := range values {
			required[value] = struct{}{}
		}
	case []any:
		for _, value := range values {
			if name, ok := value.(string); ok {
				required[name] = struct{}{}
			}
		}
	}
	return required
}

func responseReplayToolCallID(id string, messageIndex, toolIndex int) string {
	id = strings.TrimSpace(id)
	if id != "" {
		return id
	}
	return fmt.Sprintf("call_%d_%d", messageIndex, toolIndex)
}

func responseReplayMessageID(messageIndex int) string {
	return fmt.Sprintf("msg_%d", messageIndex)
}

// ReplayReasoningItems rebuilds the reasoning items captured from a prior
// assistant turn. Encrypted reasoning is bound to the model that produced it
// — replaying it after a model switch fails to decrypt — so the items are
// dropped unless model equals what the adapter recorded under
// ResponsesReasoningModelKey. A gateway that scopes its adapter under
// another name passes that same scope here.
func ReplayReasoningItems(msg messages.ChatMessage, model string) []ResponseInputItem {
	if msg.Metadata == nil {
		return nil
	}
	if recorded, _ := msg.Metadata[ResponsesReasoningModelKey].(string); recorded != model {
		return nil
	}
	entries := contract.MetadataMapList(msg.Metadata[ResponsesReasoningItemsKey])

	items := make([]ResponseInputItem, 0, len(entries))
	for _, entry := range entries {
		id, _ := entry["id"].(string)
		encrypted, _ := entry["encrypted_content"].(string)
		// Without the encrypted state the item carries no reasoning at all, and
		// a bare id points at a response that was never stored server-side.
		if id == "" || encrypted == "" {
			continue
		}
		summary := responsesReasoningSummary(entry["summary"])
		items = append(items, ResponseInputItem{
			Type:             "reasoning",
			ID:               id,
			Summary:          &summary,
			EncryptedContent: encrypted,
		})
	}
	return items
}

// ReplayReasoningBytes estimates the wire JSON byte size of the reasoning items
// ReplayReasoningItems would rebuild for model, without allocating structs.
func ReplayReasoningBytes(msg messages.ChatMessage, model string) int {
	if msg.Metadata == nil {
		return 0
	}
	if recorded, _ := msg.Metadata[ResponsesReasoningModelKey].(string); recorded != model {
		return 0
	}
	n := 0
	contract.ForEachMetadataMap(msg.Metadata[ResponsesReasoningItemsKey], func(entry map[string]any) {
		id, _ := entry["id"].(string)
		encrypted, _ := entry["encrypted_content"].(string)
		if id == "" || encrypted == "" {
			return
		}
		n += len(id) + len(encrypted) + 64
		contract.ForEachMetadataMap(entry["summary"], func(m map[string]any) {
			text, _ := m["text"].(string)
			if text == "" {
				return
			}
			partType, _ := m["type"].(string)
			if partType == "" {
				partType = "summary_text"
			}
			n += len(partType) + len(text) + 24
		})
	})
	return n
}

// responsesReasoningSummary rebuilds the summary parts of a reasoning item.
// The result is never nil: the API requires the key on a reasoning item even
// when the model produced no summary text.
func responsesReasoningSummary(raw any) []ResponseReasoningSummary {
	parts := contract.MetadataMapList(raw)
	summary := make([]ResponseReasoningSummary, 0, len(parts))
	for _, m := range parts {
		text, _ := m["text"].(string)
		if text == "" {
			continue
		}
		partType, _ := m["type"].(string)
		if partType == "" {
			partType = "summary_text"
		}
		summary = append(summary, ResponseReasoningSummary{Type: partType, Text: text})
	}
	return summary
}

func responseToolCallID(callID, itemID string) string {
	if strings.TrimSpace(callID) != "" {
		return callID
	}
	return itemID
}

func deepCopyMap(input map[string]any) map[string]any {
	return schema.DeepCopyMap(input)
}
