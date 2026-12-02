package streaming

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"sync"

	"github.com/alexschlessinger/pollytool/messages"
)

// StreamStateInterface is the view of StreamState that provider adapters
// accumulate into.
type StreamStateInterface interface {
	// Setters
	AppendContent(content string)
	AppendReasoning(reasoning string)
	AddToolCall(toolCall messages.ChatMessageToolCall)
	SetTokenUsage(input, output int)
	SetPromptCacheUsage(read, write int)
	// SetReportedCost records the cost the provider billed, in US dollars.
	SetReportedCost(usd float64)
	SetStopReason(reason messages.StopReason)
	SetMetadata(key string, value any)
	UpdateToolCallAtIndex(index int, updater func(*messages.ChatMessageToolCall))

	// Getters
	GetMetadata(key string) (any, bool)
	GetStopReason() messages.StopReason
	GetToolCalls() []messages.ChatMessageToolCall
	ToolCallCount() int
	GetInputTokens() int
	GetOutputTokens() int
}

// PromptCacheReporter is the usage shape every provider's usage payload
// exposes: read and write token counts, and whether the provider reported
// them at all.
type PromptCacheReporter interface {
	PromptCacheUsage() (read, write int, reported bool)
}

// ApplyPromptCacheUsage records provider-reported prompt-cache usage on
// target, leaving it untouched when the provider reported none.
func ApplyPromptCacheUsage(target interface{ SetPromptCacheUsage(read, write int) }, usage PromptCacheReporter) {
	if read, write, reported := usage.PromptCacheUsage(); reported {
		target.SetPromptCacheUsage(read, write)
	}
}

// StreamState holds the common state during streaming for all providers.
// It provides thread-safe access to streaming state that accumulates across chunks.
type StreamState struct {
	// Common fields used by all providers
	ResponseContent       string                         // Accumulated text content
	ReasoningContent      string                         // Accumulated thinking/reasoning content
	ToolCalls             []messages.ChatMessageToolCall // Accumulated tool calls
	StopReason            messages.StopReason            // Reason for completion
	InputTokens           int                            // Token count for prompt
	OutputTokens          int                            // Token count for completion
	TokenUsageSet         bool                           // Whether the provider reported token counts
	CacheReadInputTokens  int                            // Provider-reported cache hits
	CacheWriteInputTokens int                            // Provider-reported cache writes
	PromptCacheUsageSet   bool                           // Whether the provider reported cache details
	ReportedCost          float64                        // Provider-billed cost in US dollars
	ReportedCostSet       bool                           // Whether the provider reported a cost

	// Provider-specific metadata storage
	// Used for things like Anthropic thinking blocks, Gemini signatures, etc.
	Metadata map[string]any

	// Internal state management
	mu               sync.Mutex // Protects concurrent access to fields
	usageVersion     uint64     // Increments when any usage or cost field changes
	contentBuilder   strings.Builder
	reasoningBuilder strings.Builder
}

// NewStreamState creates a new StreamState with initialized fields
func NewStreamState() *StreamState {
	return &StreamState{
		ToolCalls: make([]messages.ChatMessageToolCall, 0),
		Metadata:  make(map[string]any),
	}
}

// AppendContent safely appends content to the response
func (s *StreamState) AppendContent(content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ResponseContent = appendStreamText(&s.contentBuilder, s.ResponseContent, content)
}

// AppendReasoning safely appends reasoning/thinking content
func (s *StreamState) AppendReasoning(reasoning string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ReasoningContent = appendStreamText(&s.reasoningBuilder, s.ReasoningContent, reasoning)
}

// Keep the public fields current without copying the accumulated prefix. A
// caller may initialize or replace a field directly, and Clone starts with fresh
// builders, so seed the buffer from that snapshot when necessary.
func appendStreamText(builder *strings.Builder, current, delta string) string {
	if current != builder.String() {
		builder.Reset()
		builder.WriteString(current)
	}
	builder.WriteString(delta)
	return builder.String()
}

// AddToolCall safely adds a tool call to the state
func (s *StreamState) AddToolCall(toolCall messages.ChatMessageToolCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ToolCalls = append(s.ToolCalls, toolCall)
}

// SetTokenUsage safely records provider-reported token counts, including zero.
func (s *StreamState) SetTokenUsage(input, output int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.TokenUsageSet || s.InputTokens != input || s.OutputTokens != output {
		s.InputTokens = input
		s.OutputTokens = output
		s.TokenUsageSet = true
		s.usageVersion++
	}
}

// SetPromptCacheUsage safely records provider-reported prompt cache usage.
func (s *StreamState) SetPromptCacheUsage(read, write int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.PromptCacheUsageSet || s.CacheReadInputTokens != read || s.CacheWriteInputTokens != write {
		s.CacheReadInputTokens = read
		s.CacheWriteInputTokens = write
		s.PromptCacheUsageSet = true
		s.usageVersion++
	}
}

// SetReportedCost safely records the provider-billed cost.
func (s *StreamState) SetReportedCost(usd float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ReportedCostSet || s.ReportedCost != usd {
		s.ReportedCost = usd
		s.ReportedCostSet = true
		s.usageVersion++
	}
}

// SetStopReason safely sets the stop reason
func (s *StreamState) SetStopReason(reason messages.StopReason) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.StopReason = reason
}

// GetStopReason returns the stop reason recorded so far
func (s *StreamState) GetStopReason() messages.StopReason {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.StopReason
}

// SetMetadata safely sets a metadata value
func (s *StreamState) SetMetadata(key string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Metadata == nil {
		s.Metadata = make(map[string]any)
	}
	s.Metadata[key] = value
}

// GetMetadata safely gets a metadata value
func (s *StreamState) GetMetadata(key string) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	val, ok := s.Metadata[key]
	return val, ok
}

// UpdateToolCallAtIndex safely updates a tool call at a specific index
// Used by OpenAI for index-based tool call accumulation
func (s *StreamState) UpdateToolCallAtIndex(index int, updater func(*messages.ChatMessageToolCall)) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Ensure the slice has enough capacity
	for len(s.ToolCalls) <= index {
		s.ToolCalls = append(s.ToolCalls, messages.ChatMessageToolCall{
			Arguments: "{}", // Initialize with empty JSON object
		})
	}

	// Apply the updater function
	updater(&s.ToolCalls[index])
}

// GetToolCalls safely returns a copy of the tool calls
func (s *StreamState) GetToolCalls() []messages.ChatMessageToolCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Return a copy to prevent external modification
	result := make([]messages.ChatMessageToolCall, len(s.ToolCalls))
	copy(result, s.ToolCalls)
	return result
}

// ToolCallCount returns how many tool calls have accumulated, without
// copying them: adapters use it to index or name the next call.
func (s *StreamState) ToolCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.ToolCalls)
}

// GetInputTokens safely returns the input token count
func (s *StreamState) GetInputTokens() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.InputTokens
}

// GetOutputTokens safely returns the output token count
func (s *StreamState) GetOutputTokens() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.OutputTokens
}

func (s *StreamState) GetCacheReadInputTokens() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.CacheReadInputTokens
}

func (s *StreamState) GetCacheWriteInputTokens() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.CacheWriteInputTokens
}

func (s *StreamState) HasPromptCacheUsage() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.PromptCacheUsageSet
}

func (s *StreamState) usageMessage() (messages.ChatMessage, bool) {
	msg, _, ok := s.usageMessageSince(0)
	return msg, ok
}

// usageMessageSince returns a metadata-only message carrying the usage reported
// so far only when it changed since lastVersion, avoiding per-chunk allocations.
func (s *StreamState) usageMessageSince(lastVersion uint64) (messages.ChatMessage, uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.usageVersion == 0 || s.usageVersion == lastVersion {
		return messages.ChatMessage{}, lastVersion, false
	}
	msg := messages.ChatMessage{Role: messages.MessageRoleAssistant}
	s.attachUsageLocked(&msg)
	return msg, s.usageVersion, true
}

// attachUsage copies the usage reported so far onto msg's metadata.
func (s *StreamState) attachUsage(msg *messages.ChatMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attachUsageLocked(msg)
}

func (s *StreamState) attachUsageLocked(msg *messages.ChatMessage) {
	if s.TokenUsageSet {
		msg.SetTokenUsage(s.InputTokens, s.OutputTokens)
	}
	if s.PromptCacheUsageSet {
		msg.SetPromptCacheUsage(s.CacheReadInputTokens, s.CacheWriteInputTokens)
	}
	if s.ReportedCostSet {
		msg.SetReportedCost(s.ReportedCost)
	}
}

// Clone creates a copy of the current state (for debugging/logging)
func (s *StreamState) Clone() *StreamState {
	s.mu.Lock()
	defer s.mu.Unlock()

	clone := StreamState{
		ResponseContent:       s.ResponseContent,
		ReasoningContent:      s.ReasoningContent,
		StopReason:            s.StopReason,
		InputTokens:           s.InputTokens,
		OutputTokens:          s.OutputTokens,
		TokenUsageSet:         s.TokenUsageSet,
		CacheReadInputTokens:  s.CacheReadInputTokens,
		CacheWriteInputTokens: s.CacheWriteInputTokens,
		PromptCacheUsageSet:   s.PromptCacheUsageSet,
		ReportedCost:          s.ReportedCost,
		ReportedCostSet:       s.ReportedCostSet,
		usageVersion:          s.usageVersion,
		ToolCalls:             make([]messages.ChatMessageToolCall, len(s.ToolCalls)),
		Metadata:              make(map[string]any, len(s.Metadata)),
	}

	// Deep copy tool calls
	copy(clone.ToolCalls, s.ToolCalls)

	// Copy metadata
	maps.Copy(clone.Metadata, s.Metadata)

	return &clone
}

// Each call keeps a separate buffer because providers may interleave argument
// deltas. Pointers keep nonempty Builders stationary when the map grows.
type ToolArgumentBuffers map[int]*strings.Builder

func (buffers *ToolArgumentBuffers) Append(index int, current, delta string) string {
	if *buffers == nil {
		*buffers = make(ToolArgumentBuffers)
	}
	builder := (*buffers)[index]
	if builder == nil {
		builder = &strings.Builder{}
		(*buffers)[index] = builder
	}
	// "{}" is the state API's placeholder for an unstarted argument stream.
	if current == "{}" {
		current = ""
	}
	// A completed Responses event can replace the accumulated arguments, so
	// reseeding the buffer from current is what makes the next delta correct.
	return appendStreamText(builder, current, delta)
}

// RandomIDPrefix returns a short random token used to namespace synthetic
// tool-call IDs. Providers that don't supply call IDs (Gemini, Ollama) get
// per-position IDs; without a per-stream prefix those repeat across LLM calls
// ("gemini-0" in every response), which corrupts ID-keyed history operations
// such as denial stripping.
func RandomIDPrefix() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "0000"
	}
	return hex.EncodeToString(b[:])
}

// SyntheticCallID names a tool call the provider left unnamed: the nth call
// of a stream whose adapter holds nonce (from RandomIDPrefix). The shape is
// polly's own so replay can tell it from a server-issued ID.
func SyntheticCallID(provider, nonce string, n int) string {
	return fmt.Sprintf("%s_call_%s_%d", provider, nonce, n)
}

// syntheticCallIDPattern matches every ID shape polly has synthesized: the
// current <provider>_call_<nonce>_<n>, and the earlier Ollama call_<nonce>_<n>
// and Gemini gemini-<nonce>-<n> still present in saved sessions.
var syntheticCallIDPattern = regexp.MustCompile(`^(?:[a-z]+_call_[0-9a-f]+_[0-9]+|call_[0-9a-f]{8}_[0-9]+|gemini-[0-9a-f]+-[0-9]+)$`)

// IsSyntheticCallID reports whether id was synthesized by polly rather than
// issued by a provider.
func IsSyntheticCallID(id string) bool {
	return syntheticCallIDPattern.MatchString(id)
}

// NativeCallID returns the provider-issued call ID, or "" when polly
// synthesized it: a synthetic ID pairs calls with results internally and
// must never be echoed back to the provider.
func NativeCallID(id string) string {
	if IsSyntheticCallID(id) {
		return ""
	}
	return id
}
