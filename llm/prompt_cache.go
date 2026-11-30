package llm

import (
	"encoding/json"

	"github.com/alexschlessinger/pollytool/messages"
)

const promptCacheKeyVersion = "polly-prompt-cache-v1"

type promptCacheShape struct {
	Version             string             `json:"version"`
	Model               string             `json:"model"`
	System              []string           `json:"system"`
	Tools               []promptCacheTool  `json:"tools"`
	ResponseSchema      *promptCacheSchema `json:"response_schema,omitempty"`
	Temperature         *float32           `json:"temperature,omitempty"`
	Sampling            *Sampling          `json:"sampling,omitempty"`
	MaxTokens           int                `json:"max_tokens,omitempty"`
	ThinkingEffort      string             `json:"thinking_effort"`
	ProviderFingerprint string             `json:"provider_fingerprint,omitempty"`
}

type promptCacheTool struct {
	Name   string          `json:"name"`
	Strict bool            `json:"strict"`
	Raw    json.RawMessage `json:"schema"`
}

type promptCacheSchema struct {
	Strict bool            `json:"strict"`
	Raw    json.RawMessage `json:"schema"`
}

// derivePromptCacheKey hashes only the resolved, stable agent shape plus any
// provider-specific request identity fingerprint. Dynamic transcript content is
// excluded for prefix caching. A nil cache derives the key from
// resolvedMessages and the request alone.
func derivePromptCacheKey(req *CompletionRequest, resolvedMessages []messages.ChatMessage, cache *requestShapeCache) (string, error) {
	if cache == nil {
		cache = newRequestShapeCache(resolvedMessages)
		cache.prepareTools(req.Tools)
	}
	return cache.promptCacheKey(req)
}
