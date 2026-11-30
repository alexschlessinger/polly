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
