package contract

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/artifacts"
	"github.com/alexschlessinger/pollytool/messages"
)

// TestSameMessageFieldCounts fails if a new field is added to ChatMessage or
// its nested value types without updating SameMessage.
func TestSameMessageFieldCounts(t *testing.T) {
	if got := reflect.TypeFor[messages.ChatMessage]().NumField(); got != 11 {
		t.Fatalf("messages.ChatMessage field count = %d, want 11 — update SameMessage in wire_cache.go", got)
	}
	if got := reflect.TypeFor[messages.ContentPart]().NumField(); got != 8 {
		t.Fatalf("messages.ContentPart field count = %d, want 8 — update SameMessage in wire_cache.go", got)
	}
	if got := reflect.TypeFor[messages.ChatMessageToolCall]().NumField(); got != 4 {
		t.Fatalf("messages.ChatMessageToolCall field count = %d, want 4 — update SameMessage in wire_cache.go", got)
	}
	if got := reflect.TypeFor[messages.AssistantText]().NumField(); got != 3 {
		t.Fatalf("messages.AssistantText field count = %d, want 3 — update SameMessage in wire_cache.go", got)
	}
}

func TestSameMessageZeroAllocAndDetectsInPlaceMutations(t *testing.T) {
	ref := artifacts.Ref{ID: "art-1", Kind: artifacts.KindImage, MIMEType: "image/png"}
	msg := messages.ChatMessage{
		Role:       messages.MessageRoleAssistant,
		Content:    "answer",
		Reasoning:  "thought",
		StopReason: messages.StopReasonToolUse,
		ToolCallID: "call-1",
		ToolName:   "read_file",
		Parts:      []messages.ContentPart{{Type: "text", Text: "hi", Artifact: &ref}},
		ToolCalls:  []messages.ChatMessageToolCall{{ID: "call-1", Name: "read_file", Arguments: `{"a":1}`, DisplayID: "d1"}},
		TextBlocks: []messages.AssistantText{{ID: "b0", Phase: messages.PhaseFinalAnswer, Text: "answer"}},
		Metadata: map[string]any{
			"str":   "v",
			"int":   42,
			"map":   map[string]string{"c1": "sig"},
			"items": []map[string]any{{"id": "rs_1", "encrypted_content": "AAA"}},
			"raw":   json.RawMessage(`[{"k":1}]`),
		},
	}
	snap := msg.Clone()
	if !SameMessage(&snap, &msg) {
		t.Fatal("SameMessage returned false for identical clone")
	}
	if allocs := testing.AllocsPerRun(20, func() {
		if !SameMessage(&snap, &msg) {
			t.Fatal("mismatch")
		}
	}); allocs != 0 {
		t.Fatalf("SameMessage allocs = %v, want 0", allocs)
	}

	// Mutating nested metadata in place must invalidate against the snapshot.
	msg.Metadata["items"].([]map[string]any)[0]["encrypted_content"] = "BBB"
	if SameMessage(&snap, &msg) {
		t.Fatal("SameMessage missed in-place nested metadata mutation")
	}
}

func TestWireSlotsHitMissEvictAndTrim(t *testing.T) {
	replay := &ReplayCache{}
	msgs := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Content: "u1"},
		{Role: messages.MessageRoleAssistant, Content: "a1"},
	}
	builds := 0
	build := func(_ int, msg messages.ChatMessage) ([]byte, uint8, error) {
		builds++
		raw, err := json.Marshal(map[string]string{"role": msg.Role, "content": msg.Content})
		return raw, 1, err
	}

	frags, mask, err := replay.EncodeWireMessages(WireOpenAIChat, msgs, nil, nil, build)
	if err != nil || len(frags) != 2 || mask != 1 || builds != 2 {
		t.Fatalf("cold encode: len=%d mask=%d builds=%d err=%v", len(frags), mask, builds, err)
	}
	// Warm hit: zero rebuilds.
	frags, mask, err = replay.EncodeWireMessages(WireOpenAIChat, msgs, frags[:0], nil, build)
	if err != nil || len(frags) != 2 || mask != 1 || builds != 2 {
		t.Fatalf("warm encode: len=%d mask=%d builds=%d err=%v", len(frags), mask, builds, err)
	}
	// Append 1 message: only 1 rebuild.
	msgs = append(msgs, messages.ChatMessage{Role: messages.MessageRoleUser, Content: "u2"})
	frags, _, err = replay.EncodeWireMessages(WireOpenAIChat, msgs, frags[:0], nil, build)
	if err != nil || len(frags) != 3 || builds != 3 {
		t.Fatalf("append encode: len=%d builds=%d err=%v", len(frags), builds, err)
	}
	// Shrink (compaction): trims tail slots.
	msgs = msgs[:1]
	_, _, err = replay.EncodeWireMessages(WireOpenAIChat, msgs, frags[:0], nil, build)
	if err != nil {
		t.Fatal(err)
	}
	slots := WireSlotsFor[messages.ChatMessage](replay, WireOpenAIChat)
	if slots.Len() != 1 {
		t.Fatalf("slots.Len() = %d after shrink, want 1", slots.Len())
	}

	// Oversized cumulative entries stay within MaxWireCacheBytes.
	big := strings.Repeat("x", 9<<20)
	bigMsgs := []messages.ChatMessage{
		{Role: messages.MessageRoleTool, Content: big},
		{Role: messages.MessageRoleTool, Content: big},
		{Role: messages.MessageRoleTool, Content: big},
		{Role: messages.MessageRoleTool, Content: big},
	}
	if _, _, err := replay.EncodeWireMessages(WireOpenAIChat, bigMsgs, nil, nil, build); err != nil {
		t.Fatal(err)
	}
	if got := slots.Bytes(); got > MaxWireCacheBytes {
		t.Fatalf("retained bytes = %d > MaxWireCacheBytes %d", got, MaxWireCacheBytes)
	}
}

func TestEncodeWithRawArrayModes(t *testing.T) {
	type outer struct {
		Model string `json:"model,omitempty"`
	}
	cases := []struct {
		name  string
		outer outer
		frags [][]byte
		mode  RawArrayEmptyMode
		want  string
	}{
		{"non-empty", outer{Model: "m"}, [][]byte{[]byte(`{"a":1}`), nil, []byte(`{"b":2}`)}, RawArrayEmpty, `{"model":"m","items":[{"a":1},{"b":2}]}`},
		{"empty object", outer{}, [][]byte{[]byte(`{"a":1}`)}, RawArrayEmpty, `{"items":[{"a":1}]}`},
		{"empty array", outer{Model: "m"}, nil, RawArrayEmpty, `{"model":"m","items":[]}`},
		{"omit empty", outer{Model: "m"}, nil, RawArrayOmit, `{"model":"m"}`},
		{"null when nil", outer{Model: "m"}, nil, RawArrayNull, `{"model":"m","items":null}`},
		{"empty non-nil with RawArrayNull", outer{Model: "m"}, [][]byte{}, RawArrayNull, `{"model":"m","items":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := EncodeWithRawArray(&buf, tc.outer, "items", tc.frags, tc.mode); err != nil {
				t.Fatalf("EncodeWithRawArray: %v", err)
			}
			if got := buf.String(); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}
