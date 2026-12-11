// Package anthropic is a minimal REST client for the Anthropic Messages API
// (api.anthropic.com/v1/messages), covering the slice polly uses: streaming
// and non-streaming message creation with tools, thinking, and structured
// output. It replaces github.com/anthropics/anthropic-sdk-go, whose generated
// type surface polly used only a corner of.
//
// Struct fields mirror the wire format one-to-one; names and enum values
// match the JSON the API documents.
package anthropic

import "encoding/json"

// ContentBlock is a message content block in either direction. Type selects
// which fields are meaningful: "text", "image", "thinking",
// "redacted_thinking", "tool_use", or "tool_result".
type ContentBlock struct {
	Type string `json:"type"`

	// Text carries "text" blocks.
	Text string `json:"text,omitempty"`

	// Source carries "image" blocks.
	Source *ImageSource `json:"source,omitempty"`

	// Thinking and Signature carry "thinking" blocks. The signature is an
	// opaque token that must be replayed with its thinking text verbatim, or
	// the API rejects the conversation on later turns. The text is a pointer
	// because the API returns signed blocks whose text is empty and refuses
	// one sent back without the field: nil omits it, "" keeps it.
	Thinking  *string `json:"thinking,omitempty"`
	Signature string  `json:"signature,omitempty"`

	// Data carries "redacted_thinking" blocks: an opaque encrypted payload
	// that must be replayed unchanged during tool loops.
	Data string `json:"data,omitempty"`

	// ID, Name, and Input carry "tool_use" blocks. Input must always be
	// present on the wire, so senders use "{}" for parameterless calls.
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`

	// ToolUseID, Content, and IsError carry "tool_result" blocks; results
	// nest their payload as text blocks.
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   []*ContentBlock `json:"content,omitempty"`
	IsError   *bool           `json:"is_error,omitempty"`
}

// ThinkingText returns the text of a "thinking" block, which is empty for a
// block the API returned without any.
func (b *ContentBlock) ThinkingText() string {
	if b.Thinking == nil {
		return ""
	}
	return *b.Thinking
}

// ImageSource is the inline payload of an "image" block.
type ImageSource struct {
	Type      string `json:"type"` // "base64"
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
}

// MessageParam is one conversation turn in a request. Role is "user" or
// "assistant".
type MessageParam struct {
	Role    string          `json:"role"`
	Content []*ContentBlock `json:"content"`
}

// ThinkingBlockBinding controls how the API handles replayed thinking blocks
// whose cryptographic signature no longer matches the current prefix (system
// prompt, tools, or preceding messages). Sending it requires the
// thinking-binding-controls-2026-08-01 value in the anthropic-beta header.
type ThinkingBlockBinding struct {
	PrefixMismatchBehavior string `json:"prefix_mismatch_behavior,omitempty"`
}

// ThinkingConfig enables extended thinking. Modern models use
// {type:"adaptive", display:"summarized"}; legacy models use
// {type:"enabled", budget_tokens:N} with N in [1024, max_tokens).
type ThinkingConfig struct {
	Type         string                `json:"type"` // "adaptive" or "enabled"
	Display      string                `json:"display,omitempty"`
	BudgetTokens int64                 `json:"budget_tokens,omitempty"`
	BlockBinding *ThinkingBlockBinding `json:"block_binding,omitempty"`
}

const (
	ThinkingTypeAdaptive = "adaptive"
	ThinkingTypeEnabled  = "enabled"

	// DisplaySummarized keeps thinking text in the response stream; the
	// default "omitted" returns only signatures.
	DisplaySummarized = "summarized"

	// PrefixMismatchDropBlock asks Anthropic to drop replayed thinking blocks
	// whose signature no longer matches the current conversation prefix
	// instead of rejecting the request with a 400.
	PrefixMismatchDropBlock = "drop_block"
)

// Effort is the adaptive-thinking depth passed via output_config.
type Effort string

const (
	EffortLow    Effort = "low"
	EffortMedium Effort = "medium"
	EffortHigh   Effort = "high"
	EffortXHigh  Effort = "xhigh"
	EffortMax    Effort = "max"
)

// OutputFormatJSONSchema is the type for JSON-schema constrained decoding.
const OutputFormatJSONSchema = "json_schema"

// OutputFormat constrains the final response to a JSON schema via
// output_config.format.
type OutputFormat struct {
	Type   string         `json:"type"`
	Schema map[string]any `json:"schema"`
}

// OutputConfig controls adaptive-thinking effort and structured output format.
type OutputConfig struct {
	Effort Effort        `json:"effort,omitempty"`
	Format *OutputFormat `json:"format,omitempty"`
}

// Tool declares one callable function. InputSchema.Properties accepts a raw
// JSON Schema properties map.
type Tool struct {
	Name        string      `json:"name"`
	Description string      `json:"description,omitempty"`
	InputSchema InputSchema `json:"input_schema"`
}

// InputSchema is a tool's parameter schema.
type InputSchema struct {
	Type       string         `json:"type"` // "object"
	Properties map[string]any `json:"properties,omitempty"`
	Required   []string       `json:"required,omitempty"`
}

// ToolChoice directs tool selection; polly only uses {type:"any"} to force
// some tool call.
type ToolChoice struct {
	Type string `json:"type"`
}

// CacheControl enables Anthropic's ephemeral prompt cache. Omitting TTL uses
// the provider's default five-minute lifetime.
type CacheControl struct {
	Type string `json:"type"`
	TTL  string `json:"ttl,omitempty"`
}

// MessageRequest is the body for POST /v1/messages. System sits at the top
// level as text blocks, not inside Messages.
type MessageRequest struct {
	Model        string          `json:"model"`
	MaxTokens    int64           `json:"max_tokens"`
	Messages     []MessageParam  `json:"messages"`
	System       []*ContentBlock `json:"system,omitempty"`
	Temperature  *float64        `json:"temperature,omitempty"`
	TopP         float64         `json:"top_p,omitempty"`
	TopK         int             `json:"top_k,omitempty"`
	Thinking     *ThinkingConfig `json:"thinking,omitempty"`
	OutputConfig *OutputConfig   `json:"output_config,omitempty"`
	Tools        []*Tool         `json:"tools,omitempty"`
	ToolChoice   *ToolChoice     `json:"tool_choice,omitempty"`
	Stream       bool            `json:"stream,omitempty"`
	CacheControl *CacheControl   `json:"cache_control,omitempty"`

	// rawMessages carries cached per-message JSON fragments when prepared via
	// contract.ReplayCache so Client.post splices them directly into the body.
	rawMessages    [][]byte
	hasRawMessages bool
}

// StopReason reports why the model stopped.
type StopReason string

const (
	StopReasonEndTurn      StopReason = "end_turn"
	StopReasonMaxTokens    StopReason = "max_tokens"
	StopReasonStopSequence StopReason = "stop_sequence"
	StopReasonToolUse      StopReason = "tool_use"
	StopReasonRefusal      StopReason = "refusal"
	// StopReasonContextWindow is a reply cut off where the context window
	// ran out, which models that do not count the output limit against the
	// window run up to instead of rejecting the request.
	StopReasonContextWindow StopReason = "model_context_window_exceeded"
)

// Usage carries token accounting. In streams, input_tokens arrives on
// message_start and output_tokens cumulatively on message_delta events.
type Usage struct {
	InputTokens              int64  `json:"input_tokens,omitempty"`
	OutputTokens             int64  `json:"output_tokens,omitempty"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens,omitempty"`
}

// TotalInputTokens normalizes Anthropic's mutually separated regular, cache
// read, and cache creation input counts into Polly's effective input total.
func (u *Usage) TotalInputTokens() int64 {
	if u == nil {
		return 0
	}
	total := u.InputTokens
	if u.CacheCreationInputTokens != nil {
		total += *u.CacheCreationInputTokens
	}
	if u.CacheReadInputTokens != nil {
		total += *u.CacheReadInputTokens
	}
	return total
}

// PromptCacheUsage returns only fields explicitly reported by Anthropic.
func (u *Usage) PromptCacheUsage() (read, write int, reported bool) {
	if u == nil || (u.CacheCreationInputTokens == nil && u.CacheReadInputTokens == nil) {
		return 0, 0, false
	}
	if u.CacheReadInputTokens != nil {
		read = int(*u.CacheReadInputTokens)
	}
	if u.CacheCreationInputTokens != nil {
		write = int(*u.CacheCreationInputTokens)
	}
	return read, write, true
}

// InputTransformation is one entry of input_transformations, the array in
// which a response lists what the API did to the request's input before the
// model read it. The array comes with the thinking-binding-controls beta,
// which a request that sets thinking.block_binding carries. Path is the
// block's place in the request as it was sent, "messages.N.content.M". The
// API adds types and reasons over time, so readers ignore the ones they do
// not know.
type InputTransformation struct {
	Type   string `json:"type"`
	Path   string `json:"path,omitempty"`
	Reason string `json:"reason,omitempty"`
}

const (
	// TransformationThinkingDropped is the entry type for a replayed
	// thinking block the API left out of the request.
	TransformationThinkingDropped = "thinking_dropped"

	// ReasonPrefixBindingMismatch is the reason for a block left out because
	// the conversation before it is no longer the one it was produced in.
	// The other reasons are for a block another model or account produced,
	// which is valid again where it came from.
	ReasonPrefixBindingMismatch = "prefix_binding_mismatch"
)

// Message is a complete (non-streaming) response, and the message_start
// payload in streams.
type Message struct {
	ID         string          `json:"id,omitempty"`
	Role       string          `json:"role,omitempty"`
	Content    []*ContentBlock `json:"content,omitempty"`
	StopReason StopReason      `json:"stop_reason,omitempty"`
	Usage      *Usage          `json:"usage,omitempty"`
	// InputTransformations is nil when the response does not carry the
	// array, which is not the same as carrying it empty.
	InputTransformations []InputTransformation `json:"input_transformations,omitempty"`
}

// Stream event types. Unknown types must be ignored by consumers — the API
// adds event types over time.
const (
	EventMessageStart      = "message_start"
	EventContentBlockStart = "content_block_start"
	EventContentBlockDelta = "content_block_delta"
	EventContentBlockStop  = "content_block_stop"
	EventMessageDelta      = "message_delta"
	EventMessageStop       = "message_stop"
	EventError             = "error"
)

// StreamDelta merges the delta payloads of content_block_delta (text,
// partial_json, thinking, signature) and message_delta (stop_reason).
type StreamDelta struct {
	Type        string     `json:"type,omitempty"`
	Text        string     `json:"text,omitempty"`
	PartialJSON string     `json:"partial_json,omitempty"`
	Thinking    string     `json:"thinking,omitempty"`
	Signature   string     `json:"signature,omitempty"`
	StopReason  StopReason `json:"stop_reason,omitempty"`
}

// StreamEvent is one SSE event. Type selects which fields are populated;
// the payload's own type field is authoritative (the event: line repeats it).
type StreamEvent struct {
	Type         string        `json:"type"`
	Message      *Message      `json:"message,omitempty"`       // message_start
	Index        int64         `json:"index,omitempty"`         // content_block_*
	ContentBlock *ContentBlock `json:"content_block,omitempty"` // content_block_start
	Delta        *StreamDelta  `json:"delta,omitempty"`         // content_block_delta, message_delta
	Usage        *Usage        `json:"usage,omitempty"`         // message_delta
	Error        *APIError     `json:"error,omitempty"`         // error
	// InputTransformations arrives on message_delta only when the response
	// changed hands on the server after message_start, whose array it
	// replaces.
	InputTransformations []InputTransformation `json:"input_transformations,omitempty"`
}
