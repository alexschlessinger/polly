package contract

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"sync"
)

// ReplayCache memoizes provider-side conversions of immutable message
// sources across requests. Keys include the complete immutable source string so
// loaded histories and caller edits cannot accidentally reuse stale conversions.
// The cap bounds retained source strings and derived JSON independently of run
// length using two-generation rotation so large contexts do not cliff-evict on
// overflow.
const replayCacheLimit = 32 << 20

type replayKey struct {
	kind   byte
	source string
}

type replayValue struct {
	raw   json.RawMessage
	valid bool
}

// ReplayCache caches converted tool arguments, results, and image validity
// keyed by their source text. The zero value is ready to use; a nil cache
// converts without memoizing.
type ReplayCache struct {
	mu        sync.Mutex
	curr      map[replayKey]replayValue
	prev      map[replayKey]replayValue
	currBytes int
	prevBytes int
	bytes     int
	wire      [wireNamespaceCount]any
}

func (c *ReplayCache) insertLocked(key replayKey, value replayValue, size int) {
	halfLimit := replayCacheLimit / 2
	if size > halfLimit {
		// Entry is larger than one generation: keep it alone if within total cap.
		c.prev = nil
		c.prevBytes = 0
		c.curr = map[replayKey]replayValue{key: value}
		c.currBytes = size
		c.bytes = size
		return
	}
	if c.curr == nil {
		c.curr = make(map[replayKey]replayValue)
	} else if c.currBytes+size > halfLimit {
		// Rotate active generation to prev and start a fresh active generation.
		c.prev = c.curr
		c.prevBytes = c.currBytes
		c.curr = make(map[replayKey]replayValue)
		c.currBytes = 0
	}
	c.curr[key] = value
	c.currBytes += size
	c.bytes = c.currBytes + c.prevBytes
}

func (c *ReplayCache) value(kind byte, source string, build func(string) replayValue) replayValue {
	if c == nil {
		return build(source)
	}
	key := replayKey{kind: kind, source: source}
	c.mu.Lock()
	if value, ok := c.curr[key]; ok {
		c.mu.Unlock()
		return value
	}
	if value, ok := c.prev[key]; ok {
		size := len(source) + len(value.raw) + 64
		if size <= replayCacheLimit {
			delete(c.prev, key)
			c.prevBytes -= size
			if c.prevBytes < 0 {
				c.prevBytes = 0
			}
			c.insertLocked(key, value, size)
		}
		c.mu.Unlock()
		return value
	}
	c.mu.Unlock()

	value := build(source)
	size := len(source) + len(value.raw) + 64
	if size > replayCacheLimit {
		return value
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.curr[key]; ok {
		return existing
	}
	c.insertLocked(key, value, size)
	return value
}

// InvalidArgumentsKey holds a tool call's arguments when they are not a JSON
// object. Providers require an object; replaying the call with its raw text
// under this key keeps the call, its pairing with its result, and what the
// model actually sent.
const InvalidArgumentsKey = "invalid_arguments"

// ToolArguments parses a tool call's arguments as the JSON object providers
// require, standing anything else in as InvalidArgumentsKey. Empty arguments
// are an empty object, and so is JSON null: the Gemini and Ollama adapters
// record a call that carried no arguments as "null", and the agent runs it
// with none.
func ToolArguments(source string) map[string]any {
	if trimmed := strings.TrimSpace(source); trimmed == "" || trimmed == "null" {
		return map[string]any{}
	}
	var args map[string]any
	if json.Unmarshal([]byte(source), &args) != nil || args == nil {
		return map[string]any{InvalidArgumentsKey: source}
	}
	return args
}

func (c *ReplayCache) AnthropicInput(source string) json.RawMessage {
	return c.value('a', source, func(source string) replayValue {
		raw := json.RawMessage(strings.TrimSpace(source))
		var object map[string]json.RawMessage
		if len(raw) == 0 || json.Unmarshal(raw, &object) != nil || object == nil {
			raw, _ = json.Marshal(ToolArguments(source))
		}
		return replayValue{raw: raw}
	}).raw
}

func (c *ReplayCache) GeminiArguments(source string) json.RawMessage {
	return c.value('g', source, func(source string) replayValue {
		args := ToolArguments(source)
		if len(args) == 0 {
			return replayValue{}
		}
		// Canonicalize once to retain the existing numeric and duplicate-key
		// behavior, then replay raw JSON without constructing maps each turn.
		raw, _ := json.Marshal(args)
		return replayValue{raw: raw}
	}).raw
}

func (c *ReplayCache) GeminiResult(source string) json.RawMessage {
	return c.value('r', source, func(source string) replayValue {
		var output any
		if json.Unmarshal([]byte(source), &output) != nil {
			output = source
		}
		response, ok := output.(map[string]any)
		if !ok {
			response = map[string]any{"result": output}
		}
		if len(response) == 0 {
			return replayValue{}
		}
		raw, _ := json.Marshal(response)
		return replayValue{raw: raw}
	}).raw
}

func (c *ReplayCache) ValidGeminiImage(source string) bool {
	return c.value('i', source, func(source string) replayValue {
		// Validate without allocating a full decoded image. The wire payload
		// retains the original base64 instead of encoding those bytes again.
		_, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding, strings.NewReader(source)))
		return replayValue{valid: err == nil}
	}).valid
}
