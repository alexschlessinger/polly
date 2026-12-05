// Package contract holds the request contract shared by the llm package and
// its provider packages: the LLM and stream-processor interfaces, the
// completion request, the thinking-effort model, model capabilities, the
// stream watchdog, and the per-run caches providers read. The llm package
// re-exports the public surface, so callers never import this package.
package contract

import (
	"context"
	"reflect"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/llm/internal/retry"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

// SkillCatalog supplies optional runtime skill guidance injected into a
// completion request's system prompt. *skills.Catalog satisfies it.
type SkillCatalog interface {
	IsEmpty() bool
	RuntimeSystemPrompt(baseSystemPrompt string) string
}

// LLM interface defines the contract for language model implementations
type LLM interface {
	// Event-based streaming method
	ChatCompletionStream(context.Context, *CompletionRequest, EventStreamProcessor) <-chan *messages.StreamEvent
}

// EventStreamProcessor processes message streams into events
type EventStreamProcessor interface {
	ProcessMessagesToEvents(context.Context, <-chan messages.ChatMessage) <-chan *messages.StreamEvent
}

// Float32Ptr returns a pointer to v. Convenience constructor for optional
// float32 fields like CompletionRequest.Temperature, where nil means "don't
// send the field" (some reasoning models reject `temperature` outright).
func Float32Ptr(v float32) *float32 { return &v }

// StreamMode selects how the provider delivers a completion.
type StreamMode uint8

const (
	// Streaming delivers incremental provider output and is the default.
	Streaming StreamMode = iota
	// Buffered waits for the complete provider response.
	Buffered
)

// CompletionRequest contains all parameters for a completion request
type CompletionRequest struct {
	// ModelHost pins a provider upstream route when the provider supports host
	// routing. Empty allows automatic routing.
	ModelHost string
	// Capabilities optionally supplies authoritative metadata for custom
	// clients. Preparation records the resolved capabilities here so
	// providers adapt the wire form from the same facts.
	Capabilities *ModelCapabilities
	APIKey       string
	BaseURL      string
	// Timeout is the stream stall budget, applied uniformly across providers:
	// a completion is canceled once no provider data has arrived for this
	// long (for a non-streaming call, once it has gone this long without
	// returning). It bounds silence, not total generation time — every chunk
	// resets the clock. Zero disables the watchdog.
	Timeout time.Duration
	// Deadline is the hard per-call wall-clock ceiling: the completion is
	// canceled once it has run this long in total, even while data is still
	// arriving. It backstops endpoints that trickle keepalive data forever.
	// Zero means no ceiling.
	Deadline time.Duration
	// RetryPolicy bounds Agent recovery across HTTP and stream attempts. Nil
	// selects the default; MaxRetries zero disables retries. The elapsed
	// budget starts at the first transient failure, not at request start.
	RetryPolicy *retry.Policy
	// Temperature controls sampling when non-nil. Leave nil to omit the
	// parameter from the upstream request — required for reasoning models
	// (o1, o3, gpt-5.x) which 400 if temperature is supplied at all.
	Temperature *float32
	// Sampling holds the optional sampling controls beyond temperature. A
	// zero field is not sent.
	Sampling  Sampling
	Model     string
	MaxTokens int
	// MaxContextTokens is the input budget Agent keeps the conversation
	// within by compacting it. Direct provider clients ignore it. Zero
	// compacts only when a provider rejects a request. A positive budget is
	// held to the model's window less the room kept for the reply (see
	// ContextReserve).
	MaxContextTokens int
	// PromptCacheKey groups requests with the same stable agent prefix for
	// provider-side prompt caching. Agent derives one when this is empty.
	PromptCacheKey string
	// CacheSessionID is an opaque, stable per-session routing identity. It is
	// currently used only by providers that support session affinity.
	CacheSessionID string
	Messages       []messages.ChatMessage // Message history
	// ImmutableHistory promises the caller will not mutate Messages or any
	// nested slices, maps, or pointers inside its elements while Agent.Run is
	// in flight. Agent keeps its own transforms copy-on-write and clips the
	// slice before appending, avoiding an upfront deep clone of durable history.
	ImmutableHistory bool
	Tools            []tools.Tool   // Available tools
	ResponseSchema   *schema.Schema // Optional schema for structured output
	ThinkingEffort   ThinkingEffort // Reasoning effort: Off, a named Level, a raw token Budget, or Dynamic
	// ServiceTier requests priority or ultrafast processing where supported.
	// Empty leaves the tier unset unless Fast is true. Preparation omits an
	// unavailable tier with a note; it never substitutes a different tier.
	ServiceTier string
	// Fast requests priority processing when ServiceTier is empty.
	Fast       bool
	StreamMode StreamMode   // Streaming (zero value) or Buffered
	Skills     SkillCatalog // Optional skill catalog for automatic system prompt augmentation

	// Replay memoizes provider-side message conversions for one run. Agent.Run
	// shares one across its requests; nil converts without memoizing.
	Replay *ReplayCache
}

// Sampling holds optional sampling controls. Each zero field is omitted from
// the request, so the provider's default applies; zero is also each
// setting's neutral value (top_k and min_p 0 disable the filter). TopP and
// PresencePenalty are OpenAI's standard fields; TopK and MinP are the
// extensions llama.cpp, vLLM, Ollama and OpenRouter accept. A provider sends
// only the fields its API has, and Prepare drops those the model's catalog
// rules out.
type Sampling struct {
	TopP            float64
	TopK            int
	MinP            float64
	PresencePenalty float64
}

// IsZero reports whether no sampling control is set.
func (s Sampling) IsZero() bool { return s == Sampling{} }

// The wire names of the sampling controls, as Omit and a model's catalog
// parameters spell them.
const (
	ParameterTopP            = "top_p"
	ParameterTopK            = "top_k"
	ParameterMinP            = "min_p"
	ParameterPresencePenalty = "presence_penalty"
)

// Omit clears each named control that is set and returns a note for it,
// "<name> omitted: <reason>". A control that was not set yields none.
func (s *Sampling) Omit(reason string, names ...string) []RequestAdaptation {
	var notes []RequestAdaptation
	for _, name := range names {
		set := false
		switch name {
		case ParameterTopP:
			set, s.TopP = s.TopP != 0, 0
		case ParameterTopK:
			set, s.TopK = s.TopK != 0, 0
		case ParameterMinP:
			set, s.MinP = s.MinP != 0, 0
		case ParameterPresencePenalty:
			set, s.PresencePenalty = s.PresencePenalty != 0, 0
		}
		if set {
			notes = append(notes, RequestAdaptation{Feature: name, Count: 1, Message: name + " omitted: " + reason})
		}
	}
	return notes
}

const (
	ServiceTierPriority  = "priority"
	ServiceTierUltrafast = "ultrafast"
)

// RequestedServiceTier resolves the legacy Fast shorthand before validation.
// An explicit value, even an unknown one, always takes precedence.
func (r *CompletionRequest) RequestedServiceTier() string {
	if r.ServiceTier == "" && r.Fast {
		return ServiceTierPriority
	}
	return r.ServiceTier
}

// HasSkills reports whether the request carries a non-nil, non-empty skill
// catalog, safely handling typed-nil interface values.
func (r *CompletionRequest) HasSkills() bool {
	if r == nil || isNilSkillCatalog(r.Skills) {
		return false
	}
	return !r.Skills.IsEmpty()
}

func isNilSkillCatalog(s SkillCatalog) bool {
	if s == nil {
		return true
	}
	v := reflect.ValueOf(s)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func:
		return v.IsNil()
	}
	return false
}

// ResolvedMessages returns a copy of Messages with skill prompt injected.
// No-op when Skills is nil or empty.
func (r *CompletionRequest) ResolvedMessages() []messages.ChatMessage {
	if !r.HasSkills() {
		out := make([]messages.ChatMessage, len(r.Messages))
		copy(out, r.Messages)
		return out
	}
	if len(r.Messages) > 0 && r.Messages[0].Role == messages.MessageRoleSystem {
		out := make([]messages.ChatMessage, len(r.Messages))
		copy(out, r.Messages)
		out[0].Content = r.Skills.RuntimeSystemPrompt(out[0].Content)
		return out
	}
	out := make([]messages.ChatMessage, len(r.Messages)+1)
	out[0] = messages.ChatMessage{
		Role:    messages.MessageRoleSystem,
		Content: r.Skills.RuntimeSystemPrompt(""),
	}
	copy(out[1:], r.Messages)
	return out
}

// IsStreaming reports whether the request asks for incremental provider output.
func (r *CompletionRequest) IsStreaming() bool {
	return r.StreamMode != Buffered
}

// Provider returns the provider prefix of Model, or "" without one.
func (r *CompletionRequest) Provider() string {
	if p, _, ok := strings.Cut(r.Model, "/"); ok {
		return p
	}
	return ""
}

// KnownCapabilities returns the caller-supplied capabilities, or the
// all-unknown zero value when none were given.
func (r *CompletionRequest) KnownCapabilities() ModelCapabilities {
	if r.Capabilities != nil {
		return *r.Capabilities
	}
	return ModelCapabilities{}
}

// MetadataMapList decodes a metadata value that holds a list of objects: an
// adapter stores []map[string]any in-process, and a JSON session reload
// brings the same value back as []any.
func MetadataMapList(value any) []map[string]any {
	switch v := value.(type) {
	case []map[string]any:
		return v
	case []any:
		out := make([]map[string]any, 0, len(v))
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

// ForEachMetadataMap visits each object in a metadata list ([]map[string]any
// in-process or []any after JSON session reload) without allocating a slice.
func ForEachMetadataMap(value any, fn func(map[string]any)) {
	switch v := value.(type) {
	case []map[string]any:
		for _, m := range v {
			fn(m)
		}
	case []any:
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				fn(m)
			}
		}
	}
}

// EmbeddingRequest contains parameters for creating embeddings.
type EmbeddingRequest struct {
	APIKey     string
	BaseURL    string
	Timeout    time.Duration
	Model      string   // provider/model format, e.g. openai/text-embedding-3-large
	Input      []string // one or more texts
	Dimensions int      // optional output dimensions for supported providers
	TaskType   string   // optional, gemini-only; e.g. "RETRIEVAL_DOCUMENT", "RETRIEVAL_QUERY", "CLASSIFICATION"
}

// EmbeddingResponse is the provider-agnostic embeddings result.
type EmbeddingResponse struct {
	Model       string
	Embeddings  [][]float64
	InputTokens int
}

// ParameterServiceTier is the Parameters key for support of at least one
// requestable service tier. It does not identify which tier is supported.
const ParameterServiceTier = "service_tier"

// ModelCapabilities contains advertised facts; nil means unknown, not false.
// A non-nil modalities list is authoritative; ParametersComplete marks an
// authoritative parameter set.
type ModelCapabilities struct {
	Chat                    *bool    `json:"chat,omitempty"`
	InputModalities         []string `json:"inputModalities"`
	OutputModalities        []string `json:"outputModalities"`
	Tools                   *bool    `json:"tools,omitempty"`
	StructuredOutput        *bool    `json:"structuredOutput,omitempty"`
	Reasoning               *bool    `json:"reasoning,omitempty"`
	ReasoningMandatory      *bool    `json:"reasoningMandatory,omitempty"`
	ReasoningDefaultEnabled *bool    `json:"reasoningDefaultEnabled,omitempty"`
	ReasoningDefaultEffort  *string  `json:"reasoningDefaultEffort,omitempty"`
	ReasoningMaxTokens      *bool    `json:"reasoningMaxTokens,omitempty"`
	// ReasoningPolicy distinguishes model-wide gateway policy from a union
	// of route capabilities. A nil complete effort list means unrestricted.
	ReasoningPolicy          bool            `json:"reasoningPolicy,omitempty"`
	ReasoningEfforts         []string        `json:"reasoningEfforts"`
	ReasoningEffortsComplete bool            `json:"reasoningEffortsComplete,omitempty"`
	Sampling                 map[string]any  `json:"sampling,omitempty"`
	ReasoningOptions         map[string]any  `json:"reasoningOptions,omitempty"`
	ImageConstraints         map[string]any  `json:"imageConstraints,omitempty"`
	Parameters               map[string]bool `json:"parameters,omitempty"`
	ParametersComplete       bool            `json:"parametersComplete,omitempty"`
	ContextTokens            *int            `json:"contextTokens,omitempty"`
	InputTokens              *int            `json:"inputTokens,omitempty"`
	OutputTokens             *int            `json:"outputTokens,omitempty"`
	RuntimeContextTokens     *int            `json:"runtimeContextTokens,omitempty"`
	UnlimitedLimits          map[string]bool `json:"unlimitedLimits,omitempty"`
	MaxImages                *int            `json:"maxImages,omitempty"`
	// ServiceTiers lists advertised wire IDs. Nil is unknown; an empty list
	// explicitly rules out every tier. Preserve that distinction in caches.
	ServiceTiers []string `json:"serviceTiers"`
}

// ServiceTierRuledOut reports a known negative catalog entry. Unknown tier
// support is resolved by the provider and model policy, not by absence.
func (c ModelCapabilities) ServiceTierRuledOut() bool {
	supported, known := c.Parameters[ParameterServiceTier]
	return known && !supported
}

// ContextWindow returns the smallest advertised context limit, or zero when
// none is known.
func (c ModelCapabilities) ContextWindow() int {
	n := 0
	for _, p := range []*int{c.ContextTokens, c.InputTokens, c.RuntimeContextTokens} {
		if p != nil && *p > 0 && (n == 0 || *p < n) {
			n = *p
		}
	}
	return n
}

// RequestAdaptation reports changes made only to the outgoing projection.
type RequestAdaptation struct {
	Feature string `json:"feature"`
	Count   int    `json:"count"`
	Message string `json:"message"`
}
