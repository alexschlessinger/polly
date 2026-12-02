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
	"sync"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

// A run owns this cache. Tool schemas remain publicly mutable, so pointer or
// registry identity is insufficient for arbitrary user tools: known immutable
// builtin schema singletons fast-path by pointer identity, while all other
// schemas compare each current JSON tree against an owned snapshot and
// serialize/estimate only changed trees.
type requestShapeCache struct {
	systems       []string
	tools         []*cachedRequestSchema
	toolTokens    int
	toolsPrepared bool
	response      *cachedRequestSchema
	shape         promptCacheShape
	sampling      Sampling // shape.Sampling's value, for the reuse check
	key           string
	keyValid      bool
}

type cachedRequestSchema struct {
	present         bool
	strict          bool
	name            string
	immutableSchema *schema.ToolSchema // non-nil only for known immutable builtin singletons
	snapshot        map[string]any
	cacheable       bool
	raw             json.RawMessage
	err             error
	tokens          int
}

var (
	staticBuiltinSchemasOnce sync.Once
	staticBuiltinSchemas     map[*schema.ToolSchema]*cachedRequestSchema
	bashBuiltinSchemas       sync.Map // map[*schema.ToolSchema]*cachedRequestSchema
)

func initStaticBuiltinSchemas() {
	candidates := []*schema.ToolSchema{
		readTranscriptSchema,
		readArtifactSchemaLocal,
		readArtifactSchemaShared,
		listArtifactsSchema,
		restoreArtifactSchema,
		tools.NewReadFileTool(nil).GetSchema(),
		tools.NewListDirTool(nil).GetSchema(),
		tools.NewWriteFileTool(nil).GetSchema(),
		tools.NewEditFileTool(nil).GetSchema(),
		tools.NewViewImageTool(nil).GetSchema(),
		(&tools.SkillActivateTool{}).GetSchema(),
		(&tools.SkillReadFileTool{}).GetSchema(),
	}
	m := make(map[*schema.ToolSchema]*cachedRequestSchema, len(candidates))
	for _, ts := range candidates {
		if ts == nil {
			continue
		}
		m[ts] = buildImmutableRequestSchema(ts)
	}
	staticBuiltinSchemas = m
}

func buildImmutableRequestSchema(ts *schema.ToolSchema) *cachedRequestSchema {
	entry := updateRequestSchema(nil, true, ts.Strict, ts.Title(), ts.Raw)
	entry.immutableSchema = ts
	return entry
}

// lookupImmutableBuiltinSchema returns a shared, pre-computed cache entry for
// polly's known immutable builtin tool schemas, or nil for custom, wrapped, or
// mutable tools.
func lookupImmutableBuiltinSchema(tool tools.Tool, ts *schema.ToolSchema) *cachedRequestSchema {
	if ts == nil || tool.GetType() != "native" || tool.GetSource() != "builtin" {
		return nil
	}
	if _, isBash := tool.(*tools.BashTool); isBash {
		if v, ok := bashBuiltinSchemas.Load(ts); ok {
			return v.(*cachedRequestSchema)
		}
		entry := buildImmutableRequestSchema(ts)
		actual, _ := bashBuiltinSchemas.LoadOrStore(ts, entry)
		return actual.(*cachedRequestSchema)
	}
	staticBuiltinSchemasOnce.Do(initStaticBuiltinSchemas)
	return staticBuiltinSchemas[ts]
}

func newRequestShapeCache(history []messages.ChatMessage) *requestShapeCache {
	c := &requestShapeCache{}
	c.reseed(history)
	return c
}

// reseed replaces the system prompts the key covers with those in history,
// invalidating the key only when they changed.
func (c *requestShapeCache) reseed(history []messages.ChatMessage) {
	matched := 0
	for i := range history {
		if history[i].Role != messages.MessageRoleSystem {
			continue
		}
		content := history[i].GetContent()
		if matched >= len(c.systems) || c.systems[matched] != content {
			systems := make([]string, 0, matched+1)
			systems = append(systems, c.systems[:matched]...)
			systems = append(systems, content)
			for j := i + 1; j < len(history); j++ {
				if history[j].Role == messages.MessageRoleSystem {
					systems = append(systems, history[j].GetContent())
				}
			}
			c.systems = systems
			c.keyValid = false
			return
		}
		matched++
	}
	if matched != len(c.systems) {
		if matched == 0 {
			c.systems = nil
		} else {
			c.systems = slices.Clone(c.systems[:matched])
		}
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
		if ts := tool.GetSchema(); ts == nil {
			entry = updateRequestSchema(prior, false, false, "", nil)
		} else if prior != nil && prior.immutableSchema == ts {
			entry = prior
		} else if shared := lookupImmutableBuiltinSchema(tool, ts); shared != nil {
			entry = shared
		} else {
			entry = updateRequestSchema(prior, true, ts.Strict, ts.Title(), ts.Raw)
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
	if old != nil && old.cacheable && old.present == present && old.strict == strict && old.name == name && schemaMapEqual(old.snapshot, raw) {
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
			entry.tokens += estimatedJSONBytesTokens(len(entry.raw))
		}
	}
	return entry
}

// schemaMapEqual compares an acyclic snapshot map against a live schema map
// without reflection allocations for standard JSON-schema container and scalar
// types, matching reflect.DeepEqual semantics (including nil vs empty).
func schemaMapEqual(a, b map[string]any) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !schemaValueEqual(va, vb) {
			return false
		}
	}
	return true
}

func schemaValueEqual(a, b any) bool {
	switch va := a.(type) {
	case nil:
		return b == nil
	case string:
		vb, ok := b.(string)
		return ok && va == vb
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb
	case int:
		vb, ok := b.(int)
		return ok && va == vb
	case float64:
		vb, ok := b.(float64)
		return ok && va == vb
	case map[string]any:
		vb, ok := b.(map[string]any)
		return ok && schemaMapEqual(va, vb)
	case []any:
		vb, ok := b.([]any)
		if !ok || (va == nil) != (vb == nil) || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !schemaValueEqual(va[i], vb[i]) {
				return false
			}
		}
		return true
	case []string:
		vb, ok := b.([]string)
		if !ok || (va == nil) != (vb == nil) {
			return false
		}
		return slices.Equal(va, vb)
	default:
		return reflect.DeepEqual(a, b)
	}
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case !a:
		return -1
	default:
		return 1
	}
}

func equalFloat32Ptr(a, b *float32) bool {
	if a == b {
		return true
	}
	return a != nil && b != nil && *a == *b
}

func (c *requestShapeCache) promptCacheKey(req *CompletionRequest) (string, error) {
	var providerFingerprint string
	target := targetForRequest(req)
	if fingerprint := providerFor(target.Provider).promptCacheFingerprint; fingerprint != nil {
		providerFingerprint = fingerprint(req, target)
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
		c.shape.ThinkingEffort == req.ThinkingEffort.String() && equalFloat32Ptr(c.shape.Temperature, req.Temperature) && c.sampling == req.Sampling &&
		c.shape.ProviderFingerprint == providerFingerprint {
		return c.key, nil
	}
	shape := promptCacheShape{
		Version: promptCacheKeyVersion, Model: req.Model, System: c.systems,
		MaxTokens: req.MaxTokens, ThinkingEffort: req.ThinkingEffort.String(),
		ProviderFingerprint: providerFingerprint,
	}
	if req.Temperature != nil {
		shape.Temperature = new(*req.Temperature)
	}
	c.sampling = req.Sampling
	if !req.Sampling.IsZero() {
		shape.Sampling = new(req.Sampling)
	}
	ordered := slices.Clone(c.tools)
	slices.SortStableFunc(ordered, func(a, b *cachedRequestSchema) int {
		if d := cmp.Or(strings.Compare(a.name, b.name), compareBool(a.strict, b.strict)); d != 0 {
			return d
		}
		return bytes.Compare(a.raw, b.raw)
	})
	shape.Tools = make([]promptCacheTool, 0, len(ordered))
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
