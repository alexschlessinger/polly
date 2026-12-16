// Package openai is a minimal REST client for the OpenAI API and
// OpenAI-compatible servers, covering the slice polly uses: Chat Completions
// (the dialect every compatible provider speaks — DeepSeek, OpenRouter,
// HuggingFace, custom base URLs), the Responses API (native OpenAI), and
// embeddings. It replaces github.com/openai/openai-go, whose generated type
// surface polly used only a corner of.
//
// Struct fields mirror the wire format one-to-one. Response parsing is
// deliberately lenient — unknown fields, event types, and item types are
// ignored — because the servers on the other end are not all OpenAI.
package openai

import (
	"encoding/json"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/messages"
)

// FlexString is a string that tolerates non-string JSON values by decoding
// them to "". Compatible servers occasionally put objects where OpenAI
// documents strings (e.g. arguments on exotic output items); polly ignores
// those values, and a hard unmarshal failure would kill the whole stream.
type FlexString string

func (s *FlexString) UnmarshalJSON(b []byte) error {
	var str string
	if err := json.Unmarshal(b, &str); err == nil {
		*s = FlexString(str)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Chat Completions (chat/completions)
// ---------------------------------------------------------------------------

// ChatMessage is one request message. Content holds a string (system, tool,
// assistant), a []ChatContentPart (user), or nil (assistant with only tool
// calls — the key must be absent, not null).
type ChatMessage struct {
	Role       string         `json:"role"`
	Content    any            `json:"content,omitempty"`
	ToolCalls  []ChatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	// ReasoningContent replays DeepSeek reasoning on assistant turns;
	// DeepSeek's reasoning models 400 when it is omitted on follow-ups.
	// Standard OpenAI ignores it.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

// ChatContentPart is one element of a user message's content array.
type ChatContentPart struct {
	Type     string        `json:"type"` // "text" or "image_url"
	Text     string        `json:"text,omitempty"`
	ImageURL *ChatImageURL `json:"image_url,omitempty"`
}

// ChatImageURL carries an image by URL or data: URI.
type ChatImageURL struct {
	URL string `json:"url"`
}

// ChatToolCall is a completed tool call: in assistant request messages and
// in non-streaming responses.
type ChatToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"` // "function"
	Function ChatToolCallFunc `json:"function"`
}

// ChatToolCallFunc is the function payload of a tool call.
type ChatToolCallFunc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ChatTool declares one callable function.
type ChatTool struct {
	Type     string      `json:"type"` // "function"
	Function FunctionDef `json:"function"`
}

// FunctionDef describes a function and its raw JSON Schema parameters.
type FunctionDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

// ResponseFormat selects structured output for Chat Completions.
type ResponseFormat struct {
	Type       string          `json:"type"` // "json_schema"
	JSONSchema *JSONSchemaSpec `json:"json_schema,omitempty"`
}

// JSONSchemaSpec is the nested json_schema object of a chat ResponseFormat.
type JSONSchemaSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Schema      map[string]any `json:"schema,omitempty"`
	Strict      *bool          `json:"strict,omitempty"`
}

// StreamOptions tunes streaming; include_usage puts token usage on a final
// chunk whose choices array is empty.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage,omitempty"`
}

// ChatCompletionRequest is the body for POST chat/completions. Gateways
// with extra fields embed it; see ChatBody.
type ChatCompletionRequest struct {
	Model           string        `json:"model"`
	Messages        []ChatMessage `json:"messages"`
	Temperature     *float64      `json:"temperature,omitempty"`
	TopP            float64       `json:"top_p,omitempty"`
	PresencePenalty float64       `json:"presence_penalty,omitempty"`
	// TopK and MinP are not OpenAI fields; llama.cpp, vLLM and OpenRouter
	// accept them on this endpoint.
	TopK                int             `json:"top_k,omitempty"`
	MinP                float64         `json:"min_p,omitempty"`
	MaxCompletionTokens *int64          `json:"max_completion_tokens,omitempty"`
	ReasoningEffort     ReasoningEffort `json:"reasoning_effort,omitempty"`
	ServiceTier         string          `json:"service_tier,omitempty"`
	ResponseFormat      *ResponseFormat `json:"response_format,omitempty"`
	Tools               []ChatTool      `json:"tools,omitempty"`
	Stream              bool            `json:"stream,omitempty"`
	StreamOptions       *StreamOptions  `json:"stream_options,omitempty"`

	// replay links a request built via BuildChatCompletionRequest to the run's
	// ReplayCache so Client.post can reuse encoded message and tool fragments.
	replay *contract.ReplayCache
}

// ReasoningEffort is OpenAI's reasoning depth enum, shared by Chat
// Completions (reasoning_effort) and the Responses API (reasoning.effort).
type ReasoningEffort string

const (
	ReasoningEffortMinimal ReasoningEffort = "minimal"
	ReasoningEffortLow     ReasoningEffort = "low"
	ReasoningEffortMedium  ReasoningEffort = "medium"
	ReasoningEffortHigh    ReasoningEffort = "high"
	ReasoningEffortXhigh   ReasoningEffort = "xhigh"
)

// ChatUsage carries token accounting. Pointers to it preserve presence: a
// compatible server that omits usage yields nil, not zeros.
type ChatUsage struct {
	PromptTokens          int64               `json:"prompt_tokens"`
	CompletionTokens      int64               `json:"completion_tokens"`
	TotalTokens           int64               `json:"total_tokens"`
	PromptTokensDetails   *PromptTokenDetails `json:"prompt_tokens_details,omitempty"`
	PromptCacheHitTokens  *int64              `json:"prompt_cache_hit_tokens,omitempty"`
	PromptCacheMissTokens *int64              `json:"prompt_cache_miss_tokens,omitempty"`
	// CacheCreationInputTokens is Anthropic's cache-write count, which a
	// gateway fronting an Anthropic model passes through beside the
	// OpenAI-shaped read count rather than inside prompt_tokens_details.
	// Providers that cache implicitly bill no write and send nothing here.
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens,omitempty"`
	// Cost is the billed cost in US dollars that a gateway such as OpenRouter
	// reports; OpenAI itself sends none.
	Cost *float64 `json:"cost,omitempty"`
}

// PromptTokenDetails carries prompt-cache accounting used by OpenAI and some
// compatible providers.
type PromptTokenDetails struct {
	CachedTokens     *int64 `json:"cached_tokens,omitempty"`
	CacheWriteTokens *int64 `json:"cache_write_tokens,omitempty"`
}

// PromptCacheUsage returns only explicit provider cache accounting. DeepSeek
// reports a top-level hit count; misses are ordinary input, not cache writes.
// A read and a write can arrive at different levels: a gateway fronting an
// Anthropic model sends the read as OpenAI shapes it and the write under
// Anthropic's own top-level key, so neither level alone is the whole account.
func (u *ChatUsage) PromptCacheUsage() (read, write int, reported bool) {
	if u == nil {
		return 0, 0, false
	}
	if u.PromptTokensDetails != nil {
		if u.PromptTokensDetails.CachedTokens != nil {
			read, reported = int(*u.PromptTokensDetails.CachedTokens), true
		}
		if u.PromptTokensDetails.CacheWriteTokens != nil {
			write, reported = int(*u.PromptTokensDetails.CacheWriteTokens), true
		}
	}
	if u.CacheCreationInputTokens != nil {
		write, reported = int(*u.CacheCreationInputTokens), true
	}
	if reported {
		return read, write, true
	}
	if u.PromptCacheHitTokens != nil || u.PromptCacheMissTokens != nil {
		if u.PromptCacheHitTokens != nil {
			read = int(*u.PromptCacheHitTokens)
		}
		return read, 0, true
	}
	return 0, 0, false
}

// ChatResponseMessage is the message of a non-streaming choice.
type ChatResponseMessage struct {
	Content          string          `json:"content"`
	ReasoningContent string          `json:"reasoning_content"` // DeepSeek
	Reasoning        string          `json:"reasoning"`         // OpenRouter and most OpenAI-compatible servers
	ReasoningDetails json.RawMessage `json:"reasoning_details"`
	ToolCalls        []ChatToolCall  `json:"tool_calls"`
}

// ReasoningText returns whichever reasoning field the server populated.
// OpenAI-compatible endpoints split on the name: DeepSeek's own API sends
// `reasoning_content`, while OpenRouter and most other gateways send
// `reasoning`. Structured details are captured separately for OpenRouter.
func (m ChatResponseMessage) ReasoningText() string {
	if m.ReasoningContent != "" {
		return m.ReasoningContent
	}
	return m.Reasoning
}

// ChatChoice is one non-streaming completion choice.
type ChatChoice struct {
	Message      ChatResponseMessage `json:"message"`
	FinishReason string              `json:"finish_reason"`
}

// ChatCompletion is a non-streaming chat/completions response.
type ChatCompletion struct {
	ID       string       `json:"id,omitempty"`
	Model    string       `json:"model"`
	Provider string       `json:"provider,omitempty"`
	Choices  []ChatChoice `json:"choices"`
	Usage    *ChatUsage   `json:"usage"`
}

// ChatToolCallDelta is an incremental tool-call fragment in a stream chunk.
// Index correlates fragments; servers that omit it get 0, matching the
// official SDK's tolerance.
type ChatToolCallDelta struct {
	Index    int64            `json:"index"`
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ChatToolCallFunc `json:"function"`
}

// ChatDelta is the incremental payload of a streaming choice.
type ChatDelta struct {
	Content          string              `json:"content"`
	ReasoningContent string              `json:"reasoning_content"` // DeepSeek
	Reasoning        string              `json:"reasoning"`         // OpenRouter and most OpenAI-compatible servers
	ReasoningDetails json.RawMessage     `json:"reasoning_details"`
	ToolCalls        []ChatToolCallDelta `json:"tool_calls"`
}

// ReasoningText returns whichever reasoning field the server populated.
// See ChatResponseMessage.ReasoningText for why there are two.
func (d ChatDelta) ReasoningText() string {
	if d.ReasoningContent != "" {
		return d.ReasoningContent
	}
	return d.Reasoning
}

// ChatChunkChoice is one streaming choice.
type ChatChunkChoice struct {
	Delta        ChatDelta `json:"delta"`
	FinishReason string    `json:"finish_reason"`
}

// ChatCompletionChunk is one streaming chunk. With include_usage, the final
// chunk carries Usage and an empty Choices array.
type ChatCompletionChunk struct {
	ID       string            `json:"id,omitempty"`
	Model    string            `json:"model,omitempty"`
	Provider string            `json:"provider,omitempty"`
	Choices  []ChatChunkChoice `json:"choices"`
	Usage    *ChatUsage        `json:"usage"`
}

// ---------------------------------------------------------------------------
// Responses API (responses) — native OpenAI only
// ---------------------------------------------------------------------------

// ResponseInputItem is one input list entry. Type selects the shape:
// "message" (user turns, and assistant replays which also set ID/Status),
// "function_call", or "function_call_output". User messages leave Type
// empty — the API infers it, and the official SDK omits the key too.
type ResponseInputItem struct {
	Type string `json:"type,omitempty"`

	// message
	Phase   messages.AssistantPhase `json:"phase,omitempty"`
	Role    string                  `json:"role,omitempty"`
	Content any                     `json:"content,omitempty"` // []ResponseInputContent (user) or []ResponseOutputContent (assistant)
	ID      string                  `json:"id,omitempty"`
	Status  string                  `json:"status,omitempty"`

	// function_call and function_call_output
	Namespace string `json:"namespace,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	// Output is required on function_call_output items even when the tool
	// produced nothing — a pointer so the empty string still serializes
	// while every other item type omits the key.
	Output *string `json:"output,omitempty"`

	// reasoning
	EncryptedContent string `json:"encrypted_content,omitempty"`
	// Summary is required on a replayed reasoning item even when the model
	// produced no summary text — a pointer, for the same reason as Output.
	Summary *[]ResponseReasoningSummary `json:"summary,omitempty"`

	// Raw, when set, is sent verbatim instead of the fields above: an item
	// the server returned that must be passed back untouched, in a shape
	// this package does not model.
	Raw json.RawMessage `json:"-"`
}

// MarshalJSON sends Raw verbatim when it is set.
func (i ResponseInputItem) MarshalJSON() ([]byte, error) {
	if i.Raw != nil {
		return i.Raw, nil
	}
	type plain ResponseInputItem
	return json.Marshal(plain(i))
}

// ResponseInputContent is one part of a user message: input_text or
// input_image.
type ResponseInputContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Detail   string `json:"detail,omitempty"` // input_image: "auto"
	ImageURL string `json:"image_url,omitempty"`
}

// ResponseOutputContent is one part of a replayed assistant message. The
// API requires annotations on output_text, so it always serializes.
type ResponseOutputContent struct {
	Type        string `json:"type"` // "output_text"
	Text        string `json:"text"`
	Annotations []any  `json:"annotations"`
}

// ReasoningParam configures reasoning for the Responses API.
type ReasoningParam struct {
	Effort  ReasoningEffort `json:"effort,omitempty"`
	Summary string          `json:"summary,omitempty"` // "auto"
}

// TextConfig selects the Responses output format.
type TextConfig struct {
	Format *TextFormat `json:"format,omitempty"`
}

// TextFormat is a flat json_schema output format (unlike chat, which nests
// it under a json_schema key).
type TextFormat struct {
	Type        string         `json:"type"` // "json_schema"
	Name        string         `json:"name,omitempty"`
	Description string         `json:"description,omitempty"`
	Schema      map[string]any `json:"schema,omitempty"`
	Strict      *bool          `json:"strict,omitempty"`
}

// ResponsesTool declares one function tool. Strict is a pointer because the
// API distinguishes absent from false, and polly always sends it.
type ResponsesTool struct {
	Type        string         `json:"type"` // "function"
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
	Strict      *bool          `json:"strict,omitempty"`
}

// ResponsesRequest is the body for POST responses.
type ResponsesRequest struct {
	Model           string              `json:"model"`
	Input           []ResponseInputItem `json:"input"`
	Instructions    string              `json:"instructions,omitempty"`
	Temperature     *float64            `json:"temperature,omitempty"`
	TopP            float64             `json:"top_p,omitempty"`
	MaxOutputTokens *int64              `json:"max_output_tokens,omitempty"`
	Reasoning       *ReasoningParam     `json:"reasoning,omitempty"`
	Text            *TextConfig         `json:"text,omitempty"`
	Tools           []ResponsesTool     `json:"tools,omitempty"`
	Stream          bool                `json:"stream,omitempty"`
	PromptCacheKey  string              `json:"prompt_cache_key,omitempty"`
	Include         []string            `json:"include,omitempty"`
	// Store opts out of server-side response retention. Polly is a stateless
	// client — it replays the whole conversation on every request rather than
	// chaining previous_response_id — and stateless mode is what makes the API
	// return encrypted_content on reasoning items. A pointer so an explicit
	// false serializes instead of being dropped by omitempty.
	Store *bool `json:"store,omitempty"`
	// ServiceTier selects a processing tier; empty leaves the choice to the
	// API.
	ServiceTier string `json:"service_tier,omitempty"`
}

// ServiceTierPriority is priority processing: OpenAI's faster, costlier
// tier, which the Codex backend calls fast mode.
const ServiceTierPriority = contract.ServiceTierPriority

// IncludeReasoningEncryptedContent asks the Responses API for the encrypted
// reasoning state that a stateless client replays on its next request.
const IncludeReasoningEncryptedContent = "reasoning.encrypted_content"

// ResponseStatus is the terminal (or in-progress) state of a Response.
type ResponseStatus string

const (
	ResponseStatusCompleted  ResponseStatus = "completed"
	ResponseStatusIncomplete ResponseStatus = "incomplete"
	ResponseStatusFailed     ResponseStatus = "failed"
	ResponseStatusCancelled  ResponseStatus = "cancelled"
	ResponseStatusInProgress ResponseStatus = "in_progress"
)

// ResponseUsage carries Responses token accounting.
type ResponseUsage struct {
	InputTokens        int64               `json:"input_tokens"`
	OutputTokens       int64               `json:"output_tokens"`
	TotalTokens        int64               `json:"total_tokens"`
	InputTokensDetails *PromptTokenDetails `json:"input_tokens_details,omitempty"`
	// Cost is the billed cost in US dollars that a gateway reports.
	Cost *float64 `json:"cost,omitempty"`
}

// PromptCacheUsage returns explicit Responses API cache accounting.
func (u *ResponseUsage) PromptCacheUsage() (read, write int, reported bool) {
	if u == nil || u.InputTokensDetails == nil ||
		(u.InputTokensDetails.CachedTokens == nil && u.InputTokensDetails.CacheWriteTokens == nil) {
		return 0, 0, false
	}
	if u.InputTokensDetails.CachedTokens != nil {
		read = int(*u.InputTokensDetails.CachedTokens)
	}
	if u.InputTokensDetails.CacheWriteTokens != nil {
		write = int(*u.InputTokensDetails.CacheWriteTokens)
	}
	return read, write, true
}

// IncompleteDetails says why a response stopped early.
type IncompleteDetails struct {
	Reason string `json:"reason"` // "max_output_tokens", "content_filter"
}

// ResponseItemContent is one content part of an output item: output_text or
// refusal on messages, reasoning_text on reasoning items.
type ResponseItemContent struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Refusal string `json:"refusal"`
}

// ResponseReasoningSummary is one summary part of a reasoning item.
type ResponseReasoningSummary struct {
	Type string `json:"type"` // "summary_text"
	Text string `json:"text"`
}

// ResponseOutputItem is one output list entry; polly consumes "message",
// "reasoning", and "function_call" and ignores everything else.
type ResponseOutputItem struct {
	Phase   messages.AssistantPhase    `json:"phase,omitempty"`
	Type    string                     `json:"type"`
	ID      string                     `json:"id"`
	Status  string                     `json:"status"`
	Content []ResponseItemContent      `json:"content"`
	Summary []ResponseReasoningSummary `json:"summary"`

	// reasoning. EncryptedContent is the opaque reasoning state; it is the
	// part that must be replayed, since Summary is only a human-readable gloss.
	EncryptedContent string `json:"encrypted_content"`

	// function_call
	CallID    string     `json:"call_id"`
	Name      string     `json:"name"`
	Arguments FlexString `json:"arguments"`

	// Raw is the item exactly as the server sent it, for gateways whose
	// reasoning items carry fields this package does not model and that
	// must be replayed untouched.
	Raw json.RawMessage `json:"-"`
}

// UnmarshalJSON decodes the modeled fields and keeps the item verbatim in Raw.
func (i *ResponseOutputItem) UnmarshalJSON(data []byte) error {
	type plain ResponseOutputItem
	if err := json.Unmarshal(data, (*plain)(i)); err != nil {
		return err
	}
	i.Raw = append(json.RawMessage(nil), data...)
	return nil
}

// Response is a complete Responses API result, and the payload of terminal
// stream events.
type Response struct {
	ID                string               `json:"id"`
	Model             string               `json:"model,omitempty"`
	Status            ResponseStatus       `json:"status"`
	Error             *APIError            `json:"error,omitempty"`
	Output            []ResponseOutputItem `json:"output"`
	Usage             *ResponseUsage       `json:"usage"`
	IncompleteDetails *IncompleteDetails   `json:"incomplete_details"`
}

// ResponseStreamEvent is one Responses SSE event. Type selects which fields
// are populated; unknown types must be ignored — the event vocabulary grows
// over time. Error events arrive as ordinary events (type "error"), not
// transport failures, so callers decide how to surface them.
type ResponseStreamEvent struct {
	Type         string               `json:"type"`
	Delta        FlexString           `json:"delta"`
	OutputIndex  int64                `json:"output_index"`
	ItemID       string               `json:"item_id"`
	SummaryIndex int64                `json:"summary_index"`
	ContentIndex int64                `json:"content_index"`
	Text         string               `json:"text"`
	Part         *ResponseItemContent `json:"part"`
	Item         *ResponseOutputItem  `json:"item"`
	Response     *Response            `json:"response"`
	Name         string               `json:"name"`
	Arguments    string               `json:"arguments"`

	// error events
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ---------------------------------------------------------------------------
// Embeddings (embeddings)
// ---------------------------------------------------------------------------

// EmbeddingRequest is the body for POST embeddings.
type EmbeddingRequest struct {
	Model      string   `json:"model"`
	Input      []string `json:"input"`
	Dimensions *int64   `json:"dimensions,omitempty"`
}

// EmbeddingData is one embedding vector.
type EmbeddingData struct {
	Embedding []float64 `json:"embedding"`
}

// EmbeddingUsage carries embeddings token accounting.
type EmbeddingUsage struct {
	PromptTokens int64 `json:"prompt_tokens"`
	TotalTokens  int64 `json:"total_tokens"`
}

// EmbeddingResponse is the embeddings result.
type EmbeddingResponse struct {
	Model string          `json:"model"`
	Data  []EmbeddingData `json:"data"`
	Usage *EmbeddingUsage `json:"usage"`
}

// applyReportedCost records a gateway-reported cost on target, leaving it
// untouched when none was reported.
func applyReportedCost(target interface{ SetReportedCost(float64) }, cost *float64) {
	if cost != nil {
		target.SetReportedCost(*cost)
	}
}
