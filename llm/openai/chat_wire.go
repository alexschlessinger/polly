package openai

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

const (
	// maxChatReplayCacheBytes bounds retained per-message wire JSON per run.
	maxChatReplayCacheBytes = 32 << 20
	// maxChatReplayEntryBytes bounds any single cached message entry.
	maxChatReplayEntryBytes = 16 << 20
	// maxPooledWireBytes caps pooled request buffers so outlier multimodal
	// payloads do not pin large backing arrays in sync.Pool.
	maxPooledWireBytes = 16 << 20
	// maxPooledEncodedMsgSlots caps the pooled [][]byte header slice.
	maxPooledEncodedMsgSlots = 8192
)

var (
	// chatReplayCaches attaches per-run OpenAI wire caches to contract.ReplayCache
	// instances without holding strong references. Cleanups remove entries once a
	// run's ReplayCache becomes unreachable.
	chatReplayCaches sync.Map // weak.Pointer[contract.ReplayCache] -> *chatReplayCache

	wireBufferPool = sync.Pool{
		New: func() any {
			return new(bytes.Buffer)
		},
	}

	encodedMsgsPool = sync.Pool{
		New: func() any {
			s := make([][]byte, 0, 64)
			return &s
		},
	}
)

func replayCacheFor(replay *contract.ReplayCache) *chatReplayCache {
	if replay == nil {
		return nil
	}
	key := weak.Make(replay)
	if v, ok := chatReplayCaches.Load(key); ok {
		return v.(*chatReplayCache)
	}
	cache := &chatReplayCache{}
	actual, loaded := chatReplayCaches.LoadOrStore(key, cache)
	if !loaded {
		runtime.AddCleanup(replay, func(k weak.Pointer[contract.ReplayCache]) {
			chatReplayCaches.Delete(k)
		}, key)
	}
	return actual.(*chatReplayCache)
}

func getWireBuffer(hint int) *bytes.Buffer {
	buf := wireBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	if hint > 0 && buf.Cap() < hint {
		buf.Grow(hint)
	}
	return buf
}

func putWireBuffer(buf *bytes.Buffer) {
	if buf == nil || buf.Cap() > maxPooledWireBytes {
		return
	}
	buf.Reset()
	wireBufferPool.Put(buf)
}

func getEncodedMsgsSlice(n int) (*[][]byte, [][]byte) {
	ptr := encodedMsgsPool.Get().(*[][]byte)
	s := (*ptr)[:0]
	if cap(s) < n {
		newCap := max(n, cap(s)*2)
		s = make([][]byte, 0, newCap)
	}
	return ptr, s
}

func putEncodedMsgsSlice(ptr *[][]byte, s [][]byte) {
	clear(s)
	if cap(s) > maxPooledEncodedMsgSlots {
		return
	}
	*ptr = s[:0]
	encodedMsgsPool.Put(ptr)
}

// pooledPayload coordinates returning a pooled wire buffer only after both the
// caller's HTTP response lifecycle and every Transport request-body Close have
// finished, matching net/http.RoundTripper's asynchronous body-close contract.
type pooledPayload struct {
	buf  *bytes.Buffer
	data []byte
	refs atomic.Int32
}

func newPooledPayload(buf *bytes.Buffer) *pooledPayload {
	p := &pooledPayload{
		buf:  buf,
		data: buf.Bytes(),
	}
	p.refs.Store(1)
	return p
}

func (p *pooledPayload) release() {
	if p.refs.Add(-1) == 0 {
		buf := p.buf
		p.buf = nil
		p.data = nil
		putWireBuffer(buf)
	}
}

func (p *pooledPayload) newBody() io.ReadCloser {
	p.refs.Add(1)
	r := &pooledBodyReader{payload: p}
	r.reader.Reset(p.data)
	return r
}

// pooledBodyReader reads a pooled payload. A Transport may call Close from
// another goroutine while a Read is in flight, so mu keeps a Read from
// touching the buffer once Close has given up its reference. There is no
// WriteTo: it would hold mu across a network write.
type pooledBodyReader struct {
	payload *pooledPayload
	mu      sync.Mutex
	reader  bytes.Reader
	closed  bool
}

func (r *pooledBodyReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reader.Read(p)
}

func (r *pooledBodyReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.closed = true
		r.reader.Reset(nil)
		r.payload.release()
	}
	return nil
}

// preparedChatRequest implements ChatBody for Provider.streamChatCompletions,
// encoding directly from CompletionRequest and req.Replay without allocating
// intermediate []ChatMessage / []ChatTool slices on cache hits.
type preparedChatRequest struct {
	req          *contract.CompletionRequest
	hasTemp      bool
	temp         float64
	hasMaxTokens bool
	maxTokens    int64
	effort       ReasoningEffort
	serviceTier  string
	stream       bool
	includeUsage bool
}

func prepareChatCompletionRequest(req *contract.CompletionRequest) *preparedChatRequest {
	p := &preparedChatRequest{
		req:         req,
		serviceTier: wireServiceTier(req, false),
	}
	if req.Temperature != nil {
		p.hasTemp = true
		p.temp = float64(*req.Temperature)
	}
	if req.MaxTokens > 0 {
		p.hasMaxTokens = true
		p.maxTokens = int64(req.MaxTokens)
	}
	if effort, ok := reasoningEffortFromThinking(req.ThinkingEffort); ok {
		p.effort = effort
	}
	return p
}

func (r *preparedChatRequest) Streaming(on bool) ChatBody {
	body := *r
	body.stream = on
	body.includeUsage = on
	return &body
}

// chatReplayCache holds run-scoped memoized Chat Completions JSON fragments.
type chatReplayCache struct {
	mu sync.Mutex

	rawMsgs  []cachedRawMessage
	rawBytes int

	wireMsgs  []cachedWireMessage
	wireBytes int

	rawTools             []cachedToolSchema
	rawToolsJSON         []byte
	rawToolsAllCacheable bool

	wireTools             []cachedWireTool
	wireToolsJSON         []byte
	wireToolsAllCacheable bool

	rawRespFmt  cachedResponseSchema
	wireRespFmt cachedWireResponseFormat
}

type cachedRawPart struct {
	typ       string
	text      string
	imageURL  string
	imageData string
	mimeType  string
}

type cachedRawToolCall struct {
	id        string
	name      string
	arguments string
}

type cachedRawMessage struct {
	role       string
	content    string
	toolCallID string
	parts      []cachedRawPart
	toolCalls  []cachedRawToolCall
	textBlocks []messages.AssistantText
	encoded    []byte
}

func (s *cachedRawMessage) matches(msg *messages.ChatMessage) bool {
	if s.encoded == nil || s.role != msg.Role || s.content != msg.Content || s.toolCallID != msg.ToolCallID {
		return false
	}
	if len(s.parts) != len(msg.Parts) || len(s.toolCalls) != len(msg.ToolCalls) || len(s.textBlocks) != len(msg.TextBlocks) {
		return false
	}
	for i := range s.parts {
		p := &s.parts[i]
		mp := &msg.Parts[i]
		if p.typ != mp.Type || p.text != mp.Text || p.imageURL != mp.ImageURL || p.imageData != mp.ImageData || p.mimeType != mp.MimeType {
			return false
		}
	}
	for i := range s.toolCalls {
		tc := &s.toolCalls[i]
		mtc := &msg.ToolCalls[i]
		if tc.id != mtc.ID || tc.name != mtc.Name || tc.arguments != mtc.Arguments {
			return false
		}
	}
	for i := range s.textBlocks {
		tb := &s.textBlocks[i]
		mtb := &msg.TextBlocks[i]
		if tb.Phase != mtb.Phase || tb.Text != mtb.Text {
			return false
		}
	}
	return true
}

func makeCachedRawMessage(msg *messages.ChatMessage, encoded []byte) cachedRawMessage {
	entry := cachedRawMessage{
		role:       msg.Role,
		content:    msg.Content,
		toolCallID: msg.ToolCallID,
		encoded:    encoded,
	}
	if len(msg.Parts) > 0 {
		entry.parts = make([]cachedRawPart, len(msg.Parts))
		for i := range msg.Parts {
			p := &msg.Parts[i]
			entry.parts[i] = cachedRawPart{
				typ:       p.Type,
				text:      p.Text,
				imageURL:  p.ImageURL,
				imageData: p.ImageData,
				mimeType:  p.MimeType,
			}
		}
	}
	if len(msg.ToolCalls) > 0 {
		entry.toolCalls = make([]cachedRawToolCall, len(msg.ToolCalls))
		for i := range msg.ToolCalls {
			tc := &msg.ToolCalls[i]
			entry.toolCalls[i] = cachedRawToolCall{
				id:        tc.ID,
				name:      tc.Name,
				arguments: tc.Arguments,
			}
		}
	}
	if len(msg.TextBlocks) > 0 {
		entry.textBlocks = slices.Clone(msg.TextBlocks)
	}
	return entry
}

func (c *chatReplayCache) clearRawSlot(i int) {
	if len(c.rawMsgs[i].encoded) > 0 {
		c.rawBytes -= len(c.rawMsgs[i].encoded)
	}
	c.rawMsgs[i] = cachedRawMessage{}
}

func (c *chatReplayCache) resolveRawMessages(msgs []messages.ChatMessage, dst [][]byte) ([][]byte, int, error) {
	total := 0
	if c == nil {
		for i := range msgs {
			encoded, err := json.Marshal(messageToChatCompletionParam(msgs[i]))
			if err != nil {
				return nil, 0, err
			}
			dst = append(dst, encoded)
			total += len(encoded)
		}
		return dst, total, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if len(msgs) < len(c.rawMsgs) {
		for i := len(msgs); i < len(c.rawMsgs); i++ {
			c.clearRawSlot(i)
		}
		c.rawMsgs = c.rawMsgs[:len(msgs)]
	} else if len(msgs) > len(c.rawMsgs) {
		if cap(c.rawMsgs) < len(msgs) {
			newCap := max(len(msgs), cap(c.rawMsgs)*2)
			grown := make([]cachedRawMessage, len(msgs), newCap)
			copy(grown, c.rawMsgs)
			c.rawMsgs = grown
		} else {
			c.rawMsgs = c.rawMsgs[:len(msgs)]
		}
	}

	for i := range msgs {
		msg := &msgs[i]
		if c.rawMsgs[i].matches(msg) {
			encoded := c.rawMsgs[i].encoded
			dst = append(dst, encoded)
			total += len(encoded)
			continue
		}
		encoded, err := json.Marshal(messageToChatCompletionParam(*msg))
		if err != nil {
			return nil, 0, err
		}
		c.clearRawSlot(i)
		if len(encoded) <= maxChatReplayEntryBytes && c.rawBytes+len(encoded) <= maxChatReplayCacheBytes {
			c.rawMsgs[i] = makeCachedRawMessage(msg, encoded)
			c.rawBytes += len(encoded)
		}
		dst = append(dst, encoded)
		total += len(encoded)
	}
	return dst, total, nil
}

const (
	wireContentNil uint8 = iota
	wireContentString
	wireContentParts
)

type cachedWirePart struct {
	typ         string
	text        string
	hasImageURL bool
	imageURL    string
}

type cachedWireMessage struct {
	role             string
	contentKind      uint8
	contentStr       string
	contentParts     []cachedWirePart
	toolCalls        []ChatToolCall
	toolCallID       string
	reasoningContent string
	encoded          []byte
}

func (s *cachedWireMessage) matches(msg *ChatMessage) bool {
	if s.encoded == nil || s.role != msg.Role || s.toolCallID != msg.ToolCallID || s.reasoningContent != msg.ReasoningContent {
		return false
	}
	switch content := msg.Content.(type) {
	case nil:
		if s.contentKind != wireContentNil {
			return false
		}
	case string:
		if s.contentKind != wireContentString || s.contentStr != content {
			return false
		}
	case []ChatContentPart:
		if s.contentKind != wireContentParts || len(s.contentParts) != len(content) {
			return false
		}
		for i := range s.contentParts {
			p := &s.contentParts[i]
			mp := &content[i]
			if p.typ != mp.Type || p.text != mp.Text {
				return false
			}
			hasURL := mp.ImageURL != nil
			if p.hasImageURL != hasURL {
				return false
			}
			if hasURL && p.imageURL != mp.ImageURL.URL {
				return false
			}
		}
	default:
		return false
	}
	if len(s.toolCalls) != len(msg.ToolCalls) {
		return false
	}
	for i := range s.toolCalls {
		if s.toolCalls[i] != msg.ToolCalls[i] {
			return false
		}
	}
	return true
}

func makeCachedWireMessage(msg *ChatMessage, encoded []byte) (cachedWireMessage, bool) {
	entry := cachedWireMessage{
		role:             msg.Role,
		toolCallID:       msg.ToolCallID,
		reasoningContent: msg.ReasoningContent,
		encoded:          encoded,
	}
	switch content := msg.Content.(type) {
	case nil:
		entry.contentKind = wireContentNil
	case string:
		entry.contentKind = wireContentString
		entry.contentStr = content
	case []ChatContentPart:
		entry.contentKind = wireContentParts
		if len(content) > 0 {
			entry.contentParts = make([]cachedWirePart, len(content))
			for i := range content {
				p := &content[i]
				cp := cachedWirePart{typ: p.Type, text: p.Text}
				if p.ImageURL != nil {
					cp.hasImageURL = true
					cp.imageURL = p.ImageURL.URL
				}
				entry.contentParts[i] = cp
			}
		}
	default:
		return cachedWireMessage{}, false
	}
	if len(msg.ToolCalls) > 0 {
		entry.toolCalls = slices.Clone(msg.ToolCalls)
	}
	return entry, true
}

func (c *chatReplayCache) clearWireSlot(i int) {
	if len(c.wireMsgs[i].encoded) > 0 {
		c.wireBytes -= len(c.wireMsgs[i].encoded)
	}
	c.wireMsgs[i] = cachedWireMessage{}
}

func (c *chatReplayCache) resolveWireMessages(msgs []ChatMessage, dst [][]byte) ([][]byte, int, error) {
	total := 0
	if c == nil {
		for i := range msgs {
			encoded, err := json.Marshal(msgs[i])
			if err != nil {
				return nil, 0, err
			}
			dst = append(dst, encoded)
			total += len(encoded)
		}
		return dst, total, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if len(msgs) < len(c.wireMsgs) {
		for i := len(msgs); i < len(c.wireMsgs); i++ {
			c.clearWireSlot(i)
		}
		c.wireMsgs = c.wireMsgs[:len(msgs)]
	} else if len(msgs) > len(c.wireMsgs) {
		if cap(c.wireMsgs) < len(msgs) {
			newCap := max(len(msgs), cap(c.wireMsgs)*2)
			grown := make([]cachedWireMessage, len(msgs), newCap)
			copy(grown, c.wireMsgs)
			c.wireMsgs = grown
		} else {
			c.wireMsgs = c.wireMsgs[:len(msgs)]
		}
	}

	for i := range msgs {
		msg := &msgs[i]
		if c.wireMsgs[i].matches(msg) {
			encoded := c.wireMsgs[i].encoded
			dst = append(dst, encoded)
			total += len(encoded)
			continue
		}
		encoded, err := json.Marshal(*msg)
		if err != nil {
			return nil, 0, err
		}
		c.clearWireSlot(i)
		if len(encoded) <= maxChatReplayEntryBytes && c.wireBytes+len(encoded) <= maxChatReplayCacheBytes {
			if entry, ok := makeCachedWireMessage(msg, encoded); ok {
				c.wireMsgs[i] = entry
				c.wireBytes += len(encoded)
			}
		}
		dst = append(dst, encoded)
		total += len(encoded)
	}
	return dst, total, nil
}

type cachedToolSchema struct {
	present   bool
	snapshot  map[string]any
	cacheable bool
	encoded   []byte
}

func (s *cachedToolSchema) matches(ts *schema.ToolSchema) bool {
	if !s.cacheable {
		return false
	}
	if ts == nil {
		return !s.present
	}
	if !s.present {
		return false
	}
	return jsonMapEqual(s.snapshot, ts.Raw)
}

func (c *chatReplayCache) resolveRawTools(list []tools.Tool) ([]byte, error) {
	if len(list) == 0 {
		return nil, nil
	}
	if c == nil {
		wire := make([]ChatTool, 0, len(list))
		for _, tool := range list {
			wire = append(wire, toolToChatCompletionTool(tool.GetSchema()))
		}
		return json.Marshal(wire)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.rawToolsAllCacheable && len(c.rawTools) == len(list) && len(c.rawToolsJSON) > 0 {
		allMatch := true
		for i, tool := range list {
			if !c.rawTools[i].matches(tool.GetSchema()) {
				allMatch = false
				break
			}
		}
		if allMatch {
			return c.rawToolsJSON, nil
		}
	}

	old := c.rawTools
	next := make([]cachedToolSchema, len(list))
	allCacheable := true
	totalBytes := 2 // '[' and ']'
	if len(list) > 1 {
		totalBytes += len(list) - 1 // commas
	}

	for i, tool := range list {
		ts := tool.GetSchema()
		if i < len(old) && old[i].matches(ts) {
			next[i] = old[i]
			totalBytes += len(next[i].encoded)
			continue
		}
		encoded, err := json.Marshal(toolToChatCompletionTool(ts))
		if err != nil {
			return nil, err
		}
		entry := cachedToolSchema{present: ts != nil, encoded: encoded}
		if ts == nil {
			entry.cacheable = true
		} else if snap, ok := schema.SnapshotMap(ts.Raw); ok {
			entry.snapshot = snap
			entry.cacheable = true
		} else {
			allCacheable = false
		}
		next[i] = entry
		totalBytes += len(encoded)
	}

	combined := make([]byte, 0, totalBytes)
	combined = append(combined, '[')
	for i, entry := range next {
		if i > 0 {
			combined = append(combined, ',')
		}
		combined = append(combined, entry.encoded...)
	}
	combined = append(combined, ']')

	c.rawTools = next
	c.rawToolsAllCacheable = allCacheable
	if allCacheable {
		c.rawToolsJSON = combined
	} else {
		c.rawToolsJSON = nil
	}
	return combined, nil
}

type cachedWireTool struct {
	typ       string
	name      string
	desc      string
	snapshot  map[string]any
	cacheable bool
	encoded   []byte
}

func (s *cachedWireTool) matches(t ChatTool) bool {
	return s.cacheable &&
		s.typ == t.Type &&
		s.name == t.Function.Name &&
		s.desc == t.Function.Description &&
		jsonMapEqual(s.snapshot, t.Function.Parameters)
}

func (c *chatReplayCache) resolveWireTools(list []ChatTool) ([]byte, error) {
	if len(list) == 0 {
		return nil, nil
	}
	if c == nil {
		return json.Marshal(list)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.wireToolsAllCacheable && len(c.wireTools) == len(list) && len(c.wireToolsJSON) > 0 {
		allMatch := true
		for i, tool := range list {
			if !c.wireTools[i].matches(tool) {
				allMatch = false
				break
			}
		}
		if allMatch {
			return c.wireToolsJSON, nil
		}
	}

	old := c.wireTools
	next := make([]cachedWireTool, len(list))
	allCacheable := true
	totalBytes := 2
	if len(list) > 1 {
		totalBytes += len(list) - 1
	}

	for i, tool := range list {
		if i < len(old) && old[i].matches(tool) {
			next[i] = old[i]
			totalBytes += len(next[i].encoded)
			continue
		}
		encoded, err := json.Marshal(tool)
		if err != nil {
			return nil, err
		}
		entry := cachedWireTool{
			typ:     tool.Type,
			name:    tool.Function.Name,
			desc:    tool.Function.Description,
			encoded: encoded,
		}
		if snap, ok := schema.SnapshotMap(tool.Function.Parameters); ok {
			entry.snapshot = snap
			entry.cacheable = true
		} else {
			allCacheable = false
		}
		next[i] = entry
		totalBytes += len(encoded)
	}

	combined := make([]byte, 0, totalBytes)
	combined = append(combined, '[')
	for i, entry := range next {
		if i > 0 {
			combined = append(combined, ',')
		}
		combined = append(combined, entry.encoded...)
	}
	combined = append(combined, ']')

	c.wireTools = next
	c.wireToolsAllCacheable = allCacheable
	if allCacheable {
		c.wireToolsJSON = combined
	} else {
		c.wireToolsJSON = nil
	}
	return combined, nil
}

type cachedResponseSchema struct {
	strict    bool
	snapshot  map[string]any
	cacheable bool
	encoded   []byte
}

func (c *chatReplayCache) resolveRawResponseFormat(s *schema.Schema) ([]byte, error) {
	if s == nil {
		return nil, nil
	}
	if c == nil {
		return json.Marshal(chatResponseFormatFromSchema(s))
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.rawRespFmt.cacheable && c.rawRespFmt.strict == s.Strict && jsonMapEqual(c.rawRespFmt.snapshot, s.Raw) {
		return c.rawRespFmt.encoded, nil
	}

	encoded, err := json.Marshal(chatResponseFormatFromSchema(s))
	if err != nil {
		return nil, err
	}
	if snap, ok := schema.SnapshotMap(s.Raw); ok {
		c.rawRespFmt = cachedResponseSchema{
			strict:    s.Strict,
			snapshot:  snap,
			cacheable: true,
			encoded:   encoded,
		}
	} else {
		c.rawRespFmt = cachedResponseSchema{}
	}
	return encoded, nil
}

type cachedWireResponseFormat struct {
	typ       string
	hasSpec   bool
	name      string
	desc      string
	hasStrict bool
	strict    bool
	snapshot  map[string]any
	cacheable bool
	encoded   []byte
}

func (s *cachedWireResponseFormat) matches(rf *ResponseFormat) bool {
	if !s.cacheable || rf == nil || s.typ != rf.Type {
		return false
	}
	hasSpec := rf.JSONSchema != nil
	if s.hasSpec != hasSpec {
		return false
	}
	if !hasSpec {
		return true
	}
	spec := rf.JSONSchema
	if s.name != spec.Name || s.desc != spec.Description {
		return false
	}
	hasStrict := spec.Strict != nil
	if s.hasStrict != hasStrict {
		return false
	}
	if hasStrict && s.strict != *spec.Strict {
		return false
	}
	return jsonMapEqual(s.snapshot, spec.Schema)
}

func (c *chatReplayCache) resolveWireResponseFormat(rf *ResponseFormat) ([]byte, error) {
	if rf == nil {
		return nil, nil
	}
	if c == nil {
		return json.Marshal(rf)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.wireRespFmt.matches(rf) {
		return c.wireRespFmt.encoded, nil
	}

	encoded, err := json.Marshal(rf)
	if err != nil {
		return nil, err
	}
	entry := cachedWireResponseFormat{
		typ:     rf.Type,
		encoded: encoded,
	}
	if rf.JSONSchema == nil {
		entry.cacheable = true
	} else {
		spec := rf.JSONSchema
		entry.hasSpec = true
		entry.name = spec.Name
		entry.desc = spec.Description
		if spec.Strict != nil {
			entry.hasStrict = true
			entry.strict = *spec.Strict
		}
		if snap, ok := schema.SnapshotMap(spec.Schema); ok {
			entry.snapshot = snap
			entry.cacheable = true
		}
	}
	if entry.cacheable {
		c.wireRespFmt = entry
	} else {
		c.wireRespFmt = cachedWireResponseFormat{}
	}
	return encoded, nil
}

// jsonMapEqual compares an immutable snapshot map against a live map without
// reflect allocations on standard JSON-schema container types. Iterating over
// the acyclic snapshot also bounds recursion if live was mutated into a cycle.
func jsonMapEqual(snap, live map[string]any) bool {
	if (snap == nil) != (live == nil) || len(snap) != len(live) {
		return false
	}
	for k, sv := range snap {
		lv, ok := live[k]
		if !ok || !jsonValueEqual(sv, lv) {
			return false
		}
	}
	return true
}

func jsonSliceEqual(snap, live []any) bool {
	if (snap == nil) != (live == nil) || len(snap) != len(live) {
		return false
	}
	for i := range snap {
		if !jsonValueEqual(snap[i], live[i]) {
			return false
		}
	}
	return true
}

func jsonValueEqual(snap, live any) bool {
	switch sv := snap.(type) {
	case nil:
		return live == nil
	case string:
		lv, ok := live.(string)
		return ok && sv == lv
	case bool:
		lv, ok := live.(bool)
		return ok && sv == lv
	case float64:
		lv, ok := live.(float64)
		return ok && math.Float64bits(sv) == math.Float64bits(lv)
	case float32:
		lv, ok := live.(float32)
		return ok && math.Float32bits(sv) == math.Float32bits(lv)
	case int:
		lv, ok := live.(int)
		return ok && sv == lv
	case int64:
		lv, ok := live.(int64)
		return ok && sv == lv
	case map[string]any:
		lv, ok := live.(map[string]any)
		return ok && jsonMapEqual(sv, lv)
	case []any:
		lv, ok := live.([]any)
		return ok && jsonSliceEqual(sv, lv)
	case []string:
		lv, ok := live.([]string)
		return ok && (sv == nil) == (lv == nil) && slices.Equal(sv, lv)
	default:
		return reflect.DeepEqual(snap, live)
	}
}

func (c *chatReplayCache) trimRawMessages(n int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if n < len(c.rawMsgs) {
		for i := n; i < len(c.rawMsgs); i++ {
			c.clearRawSlot(i)
		}
		c.rawMsgs = c.rawMsgs[:n]
	}
}

func (c *chatReplayCache) trimWireMessages(n int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if n < len(c.wireMsgs) {
		for i := n; i < len(c.wireMsgs); i++ {
			c.clearWireSlot(i)
		}
		c.wireMsgs = c.wireMsgs[:n]
	}
}

// encodeRequestBody serializes body into a pooled bytes.Buffer. The concrete
// type switch guarantees compatible-provider structs embedding
// ChatCompletionRequest (OpenRouter, QwenCloud) keep full encoding of their
// extension fields via the default path.
func encodeRequestBody(body any) (*bytes.Buffer, error) {
	switch b := body.(type) {
	case *preparedChatRequest:
		if b != nil && b.req != nil {
			return encodePreparedChatRequest(b)
		}
	case *ChatCompletionRequest:
		if b != nil {
			return encodeChatCompletionRequest(b)
		}
	}
	buf := getWireBuffer(0)
	if err := json.NewEncoder(buf).Encode(body); err != nil {
		putWireBuffer(buf)
		return nil, err
	}
	if raw := buf.Bytes(); len(raw) > 0 && raw[len(raw)-1] == '\n' {
		buf.Truncate(len(raw) - 1)
	}
	return buf, nil
}

func encodePreparedChatRequest(r *preparedChatRequest) (*bytes.Buffer, error) {
	req := r.req
	cache := replayCacheFor(req.Replay)

	var (
		slotPtr     *[][]byte
		encodedMsgs [][]byte
		msgBytes    int
		err         error
	)
	if len(req.Messages) > 0 {
		slotPtr, encodedMsgs = getEncodedMsgsSlice(len(req.Messages))
		encodedMsgs, msgBytes, err = cache.resolveRawMessages(req.Messages, encodedMsgs)
		if err != nil {
			putEncodedMsgsSlice(slotPtr, encodedMsgs)
			return nil, err
		}
		defer func() {
			putEncodedMsgsSlice(slotPtr, encodedMsgs)
		}()
	} else {
		cache.trimRawMessages(0)
	}

	var respFmtJSON []byte
	if req.ResponseSchema != nil {
		respFmtJSON, err = cache.resolveRawResponseFormat(req.ResponseSchema)
		if err != nil {
			return nil, err
		}
	}

	var toolsJSON []byte
	if len(req.Tools) > 0 {
		toolsJSON, err = cache.resolveRawTools(req.Tools)
		if err != nil {
			return nil, err
		}
	}

	var tempJSON []byte
	if r.hasTemp {
		tempJSON, err = json.Marshal(r.temp)
		if err != nil {
			return nil, err
		}
	}

	hint := chatWireSizeHint(req.Model, msgBytes, len(encodedMsgs), len(respFmtJSON), len(toolsJSON))
	buf := getWireBuffer(hint)
	writeChatWireBody(buf, chatWireFields{
		model:         req.Model,
		messagesNil:   false,
		encodedMsgs:   encodedMsgs,
		tempJSON:      tempJSON,
		hasMaxTokens:  r.hasMaxTokens,
		maxTokens:     r.maxTokens,
		effort:        r.effort,
		serviceTier:   r.serviceTier,
		respFmtJSON:   respFmtJSON,
		toolsJSON:     toolsJSON,
		stream:        r.stream,
		hasStreamOpts: r.includeUsage,
		includeUsage:  r.includeUsage,
	})
	return buf, nil
}

func encodeChatCompletionRequest(r *ChatCompletionRequest) (*bytes.Buffer, error) {
	cache := replayCacheFor(r.replay)

	var (
		slotPtr     *[][]byte
		encodedMsgs [][]byte
		msgBytes    int
		err         error
	)
	if len(r.Messages) > 0 {
		slotPtr, encodedMsgs = getEncodedMsgsSlice(len(r.Messages))
		encodedMsgs, msgBytes, err = cache.resolveWireMessages(r.Messages, encodedMsgs)
		if err != nil {
			putEncodedMsgsSlice(slotPtr, encodedMsgs)
			return nil, err
		}
		defer func() {
			putEncodedMsgsSlice(slotPtr, encodedMsgs)
		}()
	} else {
		cache.trimWireMessages(0)
	}

	var respFmtJSON []byte
	if r.ResponseFormat != nil {
		respFmtJSON, err = cache.resolveWireResponseFormat(r.ResponseFormat)
		if err != nil {
			return nil, err
		}
	}

	var toolsJSON []byte
	if len(r.Tools) > 0 {
		toolsJSON, err = cache.resolveWireTools(r.Tools)
		if err != nil {
			return nil, err
		}
	}

	var tempJSON []byte
	if r.Temperature != nil {
		tempJSON, err = json.Marshal(*r.Temperature)
		if err != nil {
			return nil, err
		}
	}

	var hasMaxTokens bool
	var maxTokens int64
	if r.MaxCompletionTokens != nil {
		hasMaxTokens = true
		maxTokens = *r.MaxCompletionTokens
	}

	var hasStreamOpts, includeUsage bool
	if r.StreamOptions != nil {
		hasStreamOpts = true
		includeUsage = r.StreamOptions.IncludeUsage
	}

	hint := chatWireSizeHint(r.Model, msgBytes, len(encodedMsgs), len(respFmtJSON), len(toolsJSON))
	buf := getWireBuffer(hint)
	writeChatWireBody(buf, chatWireFields{
		model:         r.Model,
		messagesNil:   r.Messages == nil,
		encodedMsgs:   encodedMsgs,
		tempJSON:      tempJSON,
		hasMaxTokens:  hasMaxTokens,
		maxTokens:     maxTokens,
		effort:        r.ReasoningEffort,
		serviceTier:   r.ServiceTier,
		respFmtJSON:   respFmtJSON,
		toolsJSON:     toolsJSON,
		stream:        r.Stream,
		hasStreamOpts: hasStreamOpts,
		includeUsage:  includeUsage,
	})
	return buf, nil
}

type chatWireFields struct {
	model         string
	messagesNil   bool
	encodedMsgs   [][]byte
	tempJSON      []byte
	hasMaxTokens  bool
	maxTokens     int64
	effort        ReasoningEffort
	serviceTier   string
	respFmtJSON   []byte
	toolsJSON     []byte
	stream        bool
	hasStreamOpts bool
	includeUsage  bool
}

func chatWireSizeHint(model string, msgBytes, msgCount, respFmtBytes, toolsBytes int) int {
	return len(model) + msgBytes + msgCount + respFmtBytes + toolsBytes + 256
}

func writeChatWireBody(buf *bytes.Buffer, f chatWireFields) {
	buf.WriteString(`{"model":`)
	writeJSONString(buf, f.model)

	if f.messagesNil {
		buf.WriteString(`,"messages":null`)
	} else {
		buf.WriteString(`,"messages":[`)
		for i, raw := range f.encodedMsgs {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(raw)
		}
		buf.WriteByte(']')
	}

	if len(f.tempJSON) > 0 {
		buf.WriteString(`,"temperature":`)
		buf.Write(f.tempJSON)
	}
	if f.hasMaxTokens {
		buf.WriteString(`,"max_completion_tokens":`)
		var num [24]byte
		buf.Write(strconv.AppendInt(num[:0], f.maxTokens, 10))
	}
	if f.effort != "" {
		buf.WriteString(`,"reasoning_effort":`)
		writeJSONString(buf, string(f.effort))
	}
	if f.serviceTier != "" {
		buf.WriteString(`,"service_tier":`)
		writeJSONString(buf, f.serviceTier)
	}
	if len(f.respFmtJSON) > 0 {
		buf.WriteString(`,"response_format":`)
		buf.Write(f.respFmtJSON)
	}
	if len(f.toolsJSON) > 0 {
		buf.WriteString(`,"tools":`)
		buf.Write(f.toolsJSON)
	}
	if f.stream {
		buf.WriteString(`,"stream":true`)
	}
	if f.hasStreamOpts {
		if f.includeUsage {
			buf.WriteString(`,"stream_options":{"include_usage":true}`)
		} else {
			buf.WriteString(`,"stream_options":{}`)
		}
	}
	buf.WriteByte('}')
}

func writeJSONString(buf *bytes.Buffer, s string) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			encoded, _ := json.Marshal(s)
			buf.Write(encoded)
			return
		}
	}
	buf.WriteByte('"')
	buf.WriteString(s)
	buf.WriteByte('"')
}
