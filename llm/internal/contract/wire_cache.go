package contract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"

	"github.com/alexschlessinger/pollytool/messages"
)

// WireNamespace identifies a provider's per-slot wire-fragment cache stored on
// a ReplayCache.
type WireNamespace uint8

const (
	WireOpenAIChat WireNamespace = iota
	WireOpenAIChatParam
	WireOpenAIResponses
	WireAnthropic
	WireGemini
	wireNamespaceCount
)

const (
	// MaxWireCacheBytes caps retained wire JSON fragments per namespace on a
	// ReplayCache.
	MaxWireCacheBytes = 32 << 20
	// MaxWireEntryBytes caps any single cached message fragment.
	MaxWireEntryBytes = 16 << 20
)

// RawArrayEmptyMode controls how EncodeWithRawArray encodes the spliced array
// field when fragments has length 0.
type RawArrayEmptyMode uint8

const (
	// RawArrayEmpty writes `"<field>":[]` when fragments is empty.
	RawArrayEmpty RawArrayEmptyMode = iota
	// RawArrayOmit leaves the field omitted when fragments is empty (matching
	// json:",omitempty").
	RawArrayOmit
	// RawArrayNull writes `"<field>":null` when fragments == nil and `[]` when
	// non-nil empty.
	RawArrayNull
)

type wireSlot[T any] struct {
	key     T
	scope   string
	keyBits uint64
	encoded []byte
	meta    uint8
	valid   bool
}

// WireSlots memoizes per-slot JSON fragments keyed by position and full value
// equality, bounded by MaxWireCacheBytes.
type WireSlots[T any] struct {
	mu    sync.Mutex
	slots []wireSlot[T]
	bytes int
}

// WireSlotsFor returns the namespace's WireSlots attached to c, or nil when c
// is nil. All cached state lives directly on c and is reclaimed automatically
// when c is garbage-collected.
func WireSlotsFor[T any](c *ReplayCache, ns WireNamespace) *WireSlots[T] {
	if c == nil || ns >= wireNamespaceCount {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.wire[ns].(*WireSlots[T]); ok {
		return existing
	}
	w := &WireSlots[T]{}
	c.wire[ns] = w
	return w
}

// Len reports the number of retained slots (for tests).
func (w *WireSlots[T]) Len() int {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.slots)
}

// Bytes reports the total retained encoded fragment bytes (for tests).
func (w *WireSlots[T]) Bytes() int {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.bytes
}

// Encode resolves each item in items to a JSON fragment, reusing cached
// fragments on hit and calling build on miss. Empty fragments are cached as
// omitted and not appended to dst. Safe for concurrent callers sharing one
// ReplayCache.
func (w *WireSlots[T]) Encode(
	items []T,
	dst [][]byte,
	same func(a, b *T) bool,
	clone func(T) T,
	key func(i int, item *T) (scope string, keyBits uint64),
	build func(i int, item T) (encoded []byte, meta uint8, err error),
) ([][]byte, uint8, error) {
	if w == nil {
		var metaMask uint8
		for i := range items {
			if key != nil {
				_, _ = key(i, &items[i])
			}
			encoded, meta, err := build(i, items[i])
			if err != nil {
				return nil, 0, err
			}
			if len(encoded) > 0 {
				dst = append(dst, encoded)
			}
			metaMask |= meta
		}
		return dst, metaMask, nil
	}

	var metaMask uint8
	w.mu.Lock()
	if len(w.slots) > len(items) {
		for i := len(items); i < len(w.slots); i++ {
			if w.slots[i].valid {
				w.bytes -= len(w.slots[i].encoded)
			}
		}
		clear(w.slots[len(items):])
		w.slots = w.slots[:len(items)]
	}
	for i := range items {
		var scope string
		var keyBits uint64
		if key != nil {
			scope, keyBits = key(i, &items[i])
		}
		if i < len(w.slots) {
			s := &w.slots[i]
			if s.valid && s.scope == scope && s.keyBits == keyBits && same(&s.key, &items[i]) {
				if len(s.encoded) > 0 {
					dst = append(dst, s.encoded)
				}
				metaMask |= s.meta
				continue
			}
		}

		// Build outside the mutex so concurrent workers sharing a ReplayCache
		// never block each other during json.Marshal.
		w.mu.Unlock()
		encoded, meta, err := build(i, items[i])
		if err != nil {
			return nil, 0, err
		}
		if len(encoded) > 0 {
			dst = append(dst, encoded)
		}
		metaMask |= meta

		var snap T
		cacheable := len(encoded) <= MaxWireEntryBytes
		if cacheable {
			snap = clone(items[i])
		}
		w.mu.Lock()
		if cacheable {
			if len(w.slots) <= i {
				grown := make([]wireSlot[T], max(len(items), i+1))
				copy(grown, w.slots)
				w.slots = grown
			}
			if w.slots[i].valid {
				w.bytes -= len(w.slots[i].encoded)
				w.slots[i] = wireSlot[T]{}
			}
			// Evict oldest retained slots first so the newest active suffix stays warm.
			for k := 0; k < len(w.slots) && w.bytes+len(encoded) > MaxWireCacheBytes; k++ {
				if w.slots[k].valid {
					w.bytes -= len(w.slots[k].encoded)
					w.slots[k] = wireSlot[T]{}
				}
			}
			if w.bytes+len(encoded) <= MaxWireCacheBytes {
				w.slots[i] = wireSlot[T]{
					key:     snap,
					scope:   scope,
					keyBits: keyBits,
					encoded: encoded,
					meta:    meta,
					valid:   true,
				}
				w.bytes += len(encoded)
			}
		} else if i < len(w.slots) && w.slots[i].valid {
			w.bytes -= len(w.slots[i].encoded)
			w.slots[i] = wireSlot[T]{}
		}
	}
	w.mu.Unlock()
	return dst, metaMask, nil
}

// EncodeWireMessages is the shared ChatMessage convenience wrapper over
// WireSlotsFor[messages.ChatMessage], using SameMessage and ChatMessage.Clone.
func (c *ReplayCache) EncodeWireMessages(
	ns WireNamespace,
	msgs []messages.ChatMessage,
	dst [][]byte,
	key func(i int, msg *messages.ChatMessage) (scope string, keyBits uint64),
	build func(i int, msg messages.ChatMessage) (encoded []byte, meta uint8, err error),
) ([][]byte, uint8, error) {
	return WireSlotsFor[messages.ChatMessage](c, ns).Encode(
		msgs,
		dst,
		SameMessage,
		messages.ChatMessage.Clone,
		key,
		build,
	)
}

// EncodeWithRawArray encodes outer with standard encoding/json (so every outer
// struct field is serialized automatically without drift), then splices
// `"<fieldName>":[frag0,frag1,...]` directly into dst without rescanning
// already-encoded fragment bytes.
//
// outer must encode as a JSON object that omits fieldName.
func EncodeWithRawArray(dst *bytes.Buffer, outer any, fieldName string, fragments [][]byte, emptyMode RawArrayEmptyMode) error {
	if err := json.NewEncoder(dst).Encode(outer); err != nil {
		return err
	}
	b := dst.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		dst.Truncate(len(b) - 1)
		b = dst.Bytes()
	}
	if len(b) == 0 || b[len(b)-1] != '}' {
		return fmt.Errorf("contract: outer request did not encode as JSON object")
	}

	nonEmpty := 0
	fragBytes := 0
	for _, f := range fragments {
		if len(f) > 0 {
			nonEmpty++
			fragBytes += len(f) + 1
		}
	}
	if nonEmpty == 0 && emptyMode == RawArrayOmit {
		return nil
	}
	dst.Grow(fragBytes + len(fieldName) + 16)

	dst.Truncate(len(b) - 1)
	b = dst.Bytes()
	if len(b) > 0 && b[len(b)-1] != '{' {
		dst.WriteByte(',')
	}
	dst.WriteByte('"')
	dst.WriteString(fieldName)
	dst.WriteString(`":`)
	if nonEmpty == 0 && fragments == nil && emptyMode == RawArrayNull {
		dst.WriteString("null}")
		return nil
	}
	dst.WriteByte('[')
	wrote := false
	for _, f := range fragments {
		if len(f) == 0 {
			continue
		}
		if wrote {
			dst.WriteByte(',')
		}
		dst.Write(f)
		wrote = true
	}
	dst.WriteString("]}")
	return nil
}

// StripJSONArrayBrackets removes the outer `[` and `]` from a JSON array
// returned by json.Marshal, returning nil for empty or null arrays. Used by
// providers where one ChatMessage expands to 0..N flat wire items.
func StripJSONArrayBrackets(raw []byte) []byte {
	raw = bytes.TrimSpace(raw)
	if len(raw) <= 2 || raw[0] != '[' || raw[len(raw)-1] != ']' {
		return nil
	}
	inner := bytes.TrimSpace(raw[1 : len(raw)-1])
	if len(inner) == 0 {
		return nil
	}
	return inner
}

// SameMessage reports whether two ChatMessages carry identical exported fields,
// with zero allocations in the common case (Go string equality checks data
// pointers first when strings are shared). Guarded by TestSameMessageFieldCounts
// so any new struct field on ChatMessage or its elements fails tests until added.
func SameMessage(a, b *messages.ChatMessage) bool {
	if a.Role != b.Role ||
		a.Content != b.Content ||
		a.Reasoning != b.Reasoning ||
		a.StopReason != b.StopReason ||
		a.ToolCallID != b.ToolCallID ||
		a.ToolName != b.ToolName {
		return false
	}
	if len(a.Parts) != len(b.Parts) || len(a.ToolCalls) != len(b.ToolCalls) || len(a.TextBlocks) != len(b.TextBlocks) {
		return false
	}
	for i := range a.Parts {
		pa, pb := &a.Parts[i], &b.Parts[i]
		if pa.Type != pb.Type ||
			pa.Text != pb.Text ||
			pa.ImageURL != pb.ImageURL ||
			pa.ImageData != pb.ImageData ||
			pa.MimeType != pb.MimeType ||
			pa.FileName != pb.FileName ||
			pa.Reference != pb.Reference {
			return false
		}
		if (pa.Artifact == nil) != (pb.Artifact == nil) {
			return false
		}
		if pa.Artifact != nil && *pa.Artifact != *pb.Artifact {
			return false
		}
	}
	for i := range a.ToolCalls {
		if a.ToolCalls[i] != b.ToolCalls[i] {
			return false
		}
	}
	for i := range a.TextBlocks {
		if a.TextBlocks[i] != b.TextBlocks[i] {
			return false
		}
	}
	return sameMetadataMap(a.Metadata, b.Metadata)
}

func sameMetadataMap(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !sameMetadataValue(va, vb) {
			return false
		}
	}
	return true
}

func sameMetadataValue(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	switch va := a.(type) {
	case string:
		vb, ok := b.(string)
		return ok && va == vb
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb
	case int:
		vb, ok := b.(int)
		return ok && va == vb
	case int64:
		vb, ok := b.(int64)
		return ok && va == vb
	case float64:
		vb, ok := b.(float64)
		return ok && va == vb
	case []byte:
		vb, ok := b.([]byte)
		return ok && bytes.Equal(va, vb)
	case json.RawMessage:
		vb, ok := b.(json.RawMessage)
		return ok && bytes.Equal(va, vb)
	case []string:
		vb, ok := b.([]string)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if va[i] != vb[i] {
				return false
			}
		}
		return true
	case map[string]string:
		vb, ok := b.(map[string]string)
		if !ok || len(va) != len(vb) {
			return false
		}
		for k, sa := range va {
			if sb, exists := vb[k]; !exists || sa != sb {
				return false
			}
		}
		return true
	case map[string]any:
		vb, ok := b.(map[string]any)
		return ok && sameMetadataMap(va, vb)
	case []map[string]any:
		vb, ok := b.([]map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !sameMetadataMap(va[i], vb[i]) {
				return false
			}
		}
		return true
	case []any:
		vb, ok := b.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !sameMetadataValue(va[i], vb[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}
