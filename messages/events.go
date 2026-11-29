package messages

// ToolCall represents a request to execute a tool.
type ToolCall struct {
	ID   string         // Provider-specific ID (if any)
	Name string         // Tool name
	Args map[string]any // Parsed arguments
}

// ToolLoaderInfo stores information needed to reload a specific tool.
type ToolLoaderInfo struct {
	Name   string `json:"name"`   // Full namespaced tool name
	Type   string `json:"type"`   // "shell", "mcp", or "native"
	Source string `json:"source"` // Path for shell, server spec for MCP, "builtin" for native
}

// StreamEventType represents the type of streaming event
type StreamEventType string

const (
	// EventTypeContent represents incremental content being streamed
	EventTypeContent StreamEventType = "content"
	// EventTypeCommentary is an interim assistant update, separate from the answer.
	EventTypeCommentary StreamEventType = "commentary"
	// EventTypeReasoning represents incremental reasoning/thinking being streamed
	EventTypeReasoning StreamEventType = "reasoning"
	// EventTypeToolCall represents a tool call event
	EventTypeToolCall StreamEventType = "tool_call"
	// EventTypeComplete represents the complete message
	EventTypeComplete StreamEventType = "complete"
	// EventTypeUsage reports the provider's token usage for the response so
	// far. It may repeat with rising counts and precedes the complete event.
	EventTypeUsage StreamEventType = "usage"
	// EventTypeError represents an error during streaming
	EventTypeError StreamEventType = "error"
)

// StreamEvent represents a single event in the stream
type StreamEvent struct {
	// Text identifies an assistant text delta; nil for legacy content streams.
	Text      *AssistantText
	TextStart bool
	Type      StreamEventType
	Content   string       // For incremental content chunks
	ToolCall  *ToolCall    // For individual tool calls
	Message   *ChatMessage // For the complete message
	Error     error        // For error events

	// Usage counts for the response so far, for usage events.
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	// CostUSD is the provider-billed cost so far, when CostReported.
	CostUSD      float64
	CostReported bool
}
