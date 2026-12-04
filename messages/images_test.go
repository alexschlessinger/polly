package messages

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

func TestValidateEncodedImageBudgetIncludesDataURLs(t *testing.T) {
	history := []ChatMessage{{
		Role: MessageRoleUser,
		Parts: []ContentPart{
			{Type: "image_base64", ImageData: strings.Repeat("A", 8<<20)},
			{Type: "image_url", ImageURL: "data:image/png;base64," + strings.Repeat("B", (8<<20)+1)},
		},
	}}
	if err := ValidateEncodedImageBudget(history); err == nil || !strings.Contains(err.Error(), "portable limit is 16 MiB") {
		t.Fatalf("aggregate encoded-image overflow = %v", err)
	}
}

func TestChatMessageCloneDeepCopiesMetadata(t *testing.T) {
	orig := ChatMessage{
		Role: MessageRoleAssistant,
		Metadata: map[string]any{
			"openrouter": map[string]any{
				"endpoint": "https://openrouter.ai/api/v1",
				"nested":   []any{map[string]any{"k": "v"}},
			},
			"openai_reasoning_items": []map[string]any{
				{"id": "rs_1", "summary": []any{"step 1"}},
			},
			"gemini_thought_signatures": map[string]string{"call_1": "sig"},
			"swarm_messages":            []string{"m1", "m2"},
			"raw":                       json.RawMessage(`{"a":1}`),
		},
	}

	cloned := orig.Clone()
	cloned.Metadata["openrouter"].(map[string]any)["endpoint"] = "mutated"
	cloned.Metadata["openrouter"].(map[string]any)["nested"].([]any)[0].(map[string]any)["k"] = "mutated"
	cloned.Metadata["openai_reasoning_items"].([]map[string]any)[0]["id"] = "mutated"
	cloned.Metadata["openai_reasoning_items"].([]map[string]any)[0]["summary"].([]any)[0] = "mutated"
	cloned.Metadata["gemini_thought_signatures"].(map[string]string)["call_1"] = "mutated"
	cloned.Metadata["swarm_messages"].([]string)[0] = "mutated"
	cloned.Metadata["raw"].(json.RawMessage)[0] = 'X'

	if got := orig.Metadata["openrouter"].(map[string]any)["endpoint"]; got != "https://openrouter.ai/api/v1" {
		t.Fatalf("openrouter.endpoint mutated: %v", got)
	}
	if got := orig.Metadata["openrouter"].(map[string]any)["nested"].([]any)[0].(map[string]any)["k"]; got != "v" {
		t.Fatalf("openrouter.nested mutated: %v", got)
	}
	if got := orig.Metadata["openai_reasoning_items"].([]map[string]any)[0]["id"]; got != "rs_1" {
		t.Fatalf("openai_reasoning_items mutated: %v", got)
	}
	if got := orig.Metadata["openai_reasoning_items"].([]map[string]any)[0]["summary"].([]any)[0]; got != "step 1" {
		t.Fatalf("openai_reasoning_items.summary mutated: %v", got)
	}
	if got := orig.Metadata["gemini_thought_signatures"].(map[string]string)["call_1"]; got != "sig" {
		t.Fatalf("gemini_thought_signatures mutated: %v", got)
	}
	if got := orig.Metadata["swarm_messages"].([]string)[0]; got != "m1" {
		t.Fatalf("swarm_messages mutated: %v", got)
	}
	if got := string(orig.Metadata["raw"].(json.RawMessage)); got != `{"a":1}` {
		t.Fatalf("raw mutated: %q", got)
	}
}

func TestPortableImageRequestValidatesPortableWithoutMutating(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.NRGBA{R: 120, G: 50, B: 200, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(buf.Bytes())
	history := []ChatMessage{{
		Role: MessageRoleUser,
		Parts: []ContentPart{{
			Type:      "image_base64",
			ImageData: encoded,
			MimeType:  "image/png",
			FileName:  "dot.png",
		}},
	}}
	out, err := PortableImageRequest(history)
	if err != nil {
		t.Fatalf("PortableImageRequest: %v", err)
	}
	if len(out) != 1 || len(out[0].Parts) != 1 || out[0].Parts[0].ImageData != encoded {
		t.Fatalf("unexpected PortableImageRequest output: %+v", out)
	}
}

func TestModelVisibleFastPathAndFiltering(t *testing.T) {
	if got := ModelVisible(nil); len(got) != 0 {
		t.Fatalf("ModelVisible(nil) len = %d, want 0", len(got))
	}
	if got := ModelVisible([]ChatMessage{}); len(got) != 0 {
		t.Fatalf("ModelVisible(empty) len = %d, want 0", len(got))
	}

	plain := []ChatMessage{
		{Role: MessageRoleSystem, Content: "rules"},
		{Role: MessageRoleUser, Content: "hello"},
		{Role: MessageRoleAssistant, Content: "hi"},
		{Role: MessageRoleTool, ToolCallID: "c1", ToolName: "read_file", Content: "ok"},
	}
	got := ModelVisible(plain)
	if len(got) != len(plain) || &got[0] != &plain[0] {
		t.Fatalf("ModelVisible copied a history with no internal messages")
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if v := ModelVisible(plain); len(v) != len(plain) {
			t.Fatalf("len = %d, want %d", len(v), len(plain))
		}
	}); allocs != 0 {
		t.Fatalf("ModelVisible without internal messages allocated %.1f allocs/run, want 0", allocs)
	}

	mixed := []ChatMessage{
		{Role: MessageRoleInternal, Content: "start"},
		{Role: MessageRoleSystem, Content: "rules"},
		{Role: MessageRoleUser, Content: "q"},
		{Role: MessageRoleInternal, Content: "mid"},
		{Role: MessageRoleAssistant, Content: "a"},
		{Role: MessageRoleInternal, Content: "end"},
	}
	filtered := ModelVisible(mixed)
	if len(filtered) != 3 || filtered[0].Content != "rules" || filtered[1].Content != "q" || filtered[2].Content != "a" {
		t.Fatalf("ModelVisible(mixed) = %+v", filtered)
	}
	if &filtered[0] == &mixed[0] || &filtered[0] == &mixed[1] {
		t.Fatal("ModelVisible aliased input slice when filtering internal messages")
	}
	if mixed[0].Role != MessageRoleInternal || mixed[3].Role != MessageRoleInternal || mixed[5].Role != MessageRoleInternal {
		t.Fatalf("ModelVisible mutated input slice: %+v", mixed)
	}

	allInternal := []ChatMessage{
		{Role: MessageRoleInternal, Content: "a"},
		{Role: MessageRoleInternal, Content: "b"},
	}
	if empty := ModelVisible(allInternal); len(empty) != 0 {
		t.Fatalf("ModelVisible(allInternal) = %+v, want empty", empty)
	}
}

func TestNormalizeImagesCopyOnWriteZeroAlloc(t *testing.T) {
	history := []ChatMessage{
		{Role: MessageRoleSystem, Content: "rules"},
		{Role: MessageRoleUser, Content: "hello"},
		{Role: MessageRoleAssistant, Content: "world"},
	}
	got := NormalizeImages(history)
	if len(got) != len(history) || &got[0] != &history[0] {
		t.Fatal("NormalizeImages copied history when no legacy images needed upgrading")
	}
	allocs := testing.AllocsPerRun(20, func() {
		if out := NormalizeImages(history); len(out) != len(history) {
			t.Fatalf("unexpected len %d", len(out))
		}
	})
	if allocs != 0 {
		t.Fatalf("NormalizeImages without legacy images allocated %.1f allocs/run, want 0", allocs)
	}

	// PortableImageRequest must also avoid copying when no legacy image changes.
	portable, err := PortableImageRequest(history)
	if err != nil {
		t.Fatalf("PortableImageRequest: %v", err)
	}
	if len(portable) != len(history) || &portable[0] != &history[0] {
		t.Fatal("PortableImageRequest copied history when no legacy images changed")
	}

	// ValidateImageMessage fast path with no parts must allocate nothing.
	msg := ChatMessage{Role: MessageRoleUser, Content: "plain text"}
	if err := ValidateImageMessage(msg); err != nil {
		t.Fatalf("ValidateImageMessage: %v", err)
	}
	validateAllocs := testing.AllocsPerRun(20, func() {
		if err := ValidateImageMessage(msg); err != nil {
			t.Fatalf("ValidateImageMessage: %v", err)
		}
	})
	if validateAllocs != 0 {
		t.Fatalf("ValidateImageMessage on plain text allocated %.1f allocs/run, want 0", validateAllocs)
	}
}

func BenchmarkModelVisible(b *testing.B) {
	makeHistory := func(n int, withInternal bool) []ChatMessage {
		out := make([]ChatMessage, 0, n+2)
		out = append(out, ChatMessage{Role: MessageRoleSystem, Content: "system"})
		for i := range n {
			if withInternal && i == n/2 {
				out = append(out, ChatMessage{Role: MessageRoleInternal, Metadata: map[string]any{MetadataKeyUsageOnly: true}})
			}
			role := MessageRoleAssistant
			if i%2 == 1 {
				role = MessageRoleTool
			}
			out = append(out, ChatMessage{Role: role, Content: "payload"})
		}
		return out
	}
	for _, tc := range []struct {
		name         string
		withInternal bool
	}{
		{name: "no_internal", withInternal: false},
		{name: "with_internal", withInternal: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			history := makeHistory(400, tc.withInternal)
			b.ReportAllocs()
			b.ResetTimer()
			var sink []ChatMessage
			for range b.N {
				sink = ModelVisible(history)
			}
			if len(sink) == 0 {
				b.Fatal("unexpected empty result")
			}
		})
	}
}
