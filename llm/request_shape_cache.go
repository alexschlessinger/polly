package llm

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/llm/openrouter"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

// A run owns this cache. Tool schemas remain publicly mutable, so pointer or
// registry identity is insufficient: compare each current JSON tree against an
// owned snapshot, then serialize and estimate only changed trees.
type requestShapeCache struct {
	systems       []string
	tools         []*cachedRequestSchema
	toolTokens    int
	toolsPrepared bool
	response      *cachedRequestSchema
	shape         promptCacheShape
	key           string
	keyValid      bool
}

type cachedRequestSchema struct {
	present   bool
	strict    bool
	name      string
	snapshot  map[string]any
	cacheable bool
	raw       json.RawMessage
	err       error
	tokens    int
	toolJSON  []byte
}

func newRequestShapeCache(history []messages.ChatMessage) *requestShapeCache {
	c := &requestShapeCache{}
	c.reseed(history)
	return c
}

// reseed replaces the system prompts the key covers with those in history,
// invalidating the key only when they changed.
func (c *requestShapeCache) reseed(history []messages.ChatMessage) {
	var systems []string
	for _, msg := range history {
		if msg.Role == messages.MessageRoleSystem {
			systems = append(systems, msg.GetContent())
		}
	}
	if !slices.Equal(systems, c.systems) {
		c.systems = systems
		c.keyValid = false
	}
}

func (c *requestShapeCache) prepareTools(list []tools.Tool) {
	old := c.tools
	if len(old) != len(list) {
		c.tools = make([]*cachedRequestSchema, len(list))
		c.keyValid = false
	}
	c.toolTokens = 0
	for i, tool := range list {
		var prior *cachedRequestSchema
		if i < len(old) {
			prior = old[i]
		}
		var entry *cachedRequestSchema
		if schema := tool.GetSchema(); schema == nil {
			entry = updateRequestSchema(prior, false, false, "", nil)
		} else {
			entry = updateRequestSchema(prior, true, schema.Strict, schema.Title(), schema.Raw)
		}
		if entry != prior {
			c.keyValid = false
		}
		c.tools[i] = entry
		c.toolTokens += entry.tokens
	}
	c.toolsPrepared = true
}

// estimateRequestToolSchemaTokens returns the run's cached tool schema
// estimate when cache has prepared the tools, else estimates them now.
func estimateRequestToolSchemaTokens(req *CompletionRequest, cache *requestShapeCache) int {
	if cache != nil && cache.toolsPrepared {
		return cache.toolTokens
	}
	return estimateToolSchemaTokens(req.Tools)
}

func updateRequestSchema(old *cachedRequestSchema, present, strict bool, name string, raw map[string]any) *cachedRequestSchema {
	if old != nil && old.cacheable && old.present == present && old.strict == strict && old.name == name && reflect.DeepEqual(old.snapshot, raw) {
		return old
	}
	entry := &cachedRequestSchema{present: present, strict: strict, name: name}
	entry.raw, entry.err = json.Marshal(raw)
	if entry.err == nil {
		if snapshot, ok := schema.SnapshotMap(raw); ok {
			entry.snapshot = snapshot
			entry.cacheable = true
		}
	}
	if present {
		entry.tokens = 8
		if entry.err == nil {
			entry.tokens += estimatedJSONTokens(string(entry.raw))
		}
	}
	entry.toolJSON, _ = json.Marshal(promptCacheTool{Name: name, Strict: strict, Raw: entry.raw})
	return entry
}

func (c *requestShapeCache) promptCacheKey(req *CompletionRequest) (string, error) {
	var reasoning *OpenRouterReasoning
	replay := ""
	if req.IsOpenRouter() {
		reasoning = ResolveOpenRouterRequestThinking(req.ThinkingEffort, req.KnownCapabilities()).Request
		replay = openRouterReplayFingerprint(req)
	}
	prior := c.response
	if req.ResponseSchema == nil {
		c.response = nil
	} else {
		c.response = updateRequestSchema(prior, true, req.ResponseSchema.Strict, "", req.ResponseSchema.Raw)
	}
	if prior != c.response {
		c.keyValid = false
	}
	if c.keyValid && c.shape.Model == req.Model && c.shape.MaxTokens == req.MaxTokens &&
		c.shape.ThinkingEffort == req.ThinkingEffort.String() && reflect.DeepEqual(c.shape.Temperature, req.Temperature) &&
		reflect.DeepEqual(c.shape.OpenRouterThinking, reasoning) && c.shape.OpenRouterReplay == replay {
		return c.key, nil
	}
	shape := promptCacheShape{
		Version: promptCacheKeyVersion, Model: req.Model, System: c.systems,
		MaxTokens: req.MaxTokens, ThinkingEffort: req.ThinkingEffort.String(),
		OpenRouterThinking: reasoning, OpenRouterReplay: replay,
	}
	if req.Temperature != nil {
		v := *req.Temperature
		shape.Temperature = &v
	}
	ordered := slices.Clone(c.tools)
	slices.SortStableFunc(ordered, func(a, b *cachedRequestSchema) int {
		return cmp.Or(strings.Compare(a.name, b.name), bytes.Compare(a.toolJSON, b.toolJSON))
	})
	for _, entry := range ordered {
		if entry.err != nil {
			return "", entry.err
		}
		shape.Tools = append(shape.Tools, promptCacheTool{Name: entry.name, Strict: entry.strict, Raw: entry.raw})
	}
	if c.response != nil {
		if c.response.err != nil {
			return "", c.response.err
		}
		shape.ResponseSchema = &promptCacheSchema{Strict: c.response.strict, Raw: c.response.raw}
	}
	encoded, err := json.Marshal(shape)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	c.shape, c.key, c.keyValid = shape, hex.EncodeToString(digest[:]), true
	return c.key, nil
}

// OpenRouter's selected reasoning is part of its request identity, including
// explicit empty details. Display duplicates and upstream attribution are not.
func openRouterReplayFingerprint(req *CompletionRequest) string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	target := targetForRequest(req)
	endpoint := openrouter.Endpoint(req.BaseURL)
	_ = enc.Encode(endpoint)
	for i, msg := range req.Messages {
		plain, details := openrouter.Replay(msg, endpoint, target.Model)
		if plain == "" && details == nil {
			continue
		}
		_ = enc.Encode(struct {
			Index   int
			Plain   string
			Details json.RawMessage
		}{i, plain, details})
	}
	return hex.EncodeToString(h.Sum(nil))
}
