package gemini

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/internal/httpx"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

func assertGeminiJSONEqual(t *testing.T, label string, got, want []byte) {
	t.Helper()
	var gv, wv any
	dg := json.NewDecoder(bytes.NewReader(got))
	dg.UseNumber()
	if err := dg.Decode(&gv); err != nil {
		t.Fatalf("%s invalid got JSON: %v\n%s", label, err, got)
	}
	dw := json.NewDecoder(bytes.NewReader(want))
	dw.UseNumber()
	if err := dw.Decode(&wv); err != nil {
		t.Fatalf("%s invalid want JSON: %v\n%s", label, err, want)
	}
	if !reflect.DeepEqual(gv, wv) {
		t.Fatalf("%s mismatch:\ngot:  %s\nwant: %s", label, got, want)
	}
}

func TestGeminiUnifiedWireParityAndInvalidation(t *testing.T) {
	replay := &contract.ReplayCache{}
	sig1 := base64.StdEncoding.EncodeToString([]byte("thought-sig-1"))
	sig2 := base64.StdEncoding.EncodeToString([]byte("thought-sig-2"))
	imgB64 := base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x4e, 0x47})

	req := &contract.CompletionRequest{
		Model:          "gemini-2.5-pro",
		MaxTokens:      2048,
		ThinkingEffort: contract.EffortLevel(contract.LevelMedium),
		Replay:         replay,
		Tools: []tools.Tool{&tools.Func{
			Name:     "read_file",
			Desc:     "Read a file",
			Params:   schema.Params{"path": schema.S("p")},
			Required: []string{"path"},
		}},
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleSystem, Content: "System <rules> & guidance"},
			{
				Role: messages.MessageRoleUser,
				Parts: []messages.ContentPart{
					{Type: "text", Text: "Look at this"},
					{Type: "image_base64", MimeType: "image/png", ImageData: imgB64},
				},
			},
			{
				Role:       messages.MessageRoleAssistant,
				StopReason: messages.StopReasonToolUse,
				Content:    "Checking file.",
				ToolCalls:  []messages.ChatMessageToolCall{{ID: "call_1", Name: "read_file", Arguments: `{"path":"a.go"}`}},
				Metadata:   map[string]any{ThoughtSignaturesKey: map[string]string{"call_1": sig1}},
			},
			// Tool message with empty ToolName exercises callIDToName fallback scope key.
			{Role: messages.MessageRoleTool, ToolCallID: "call_1", Content: `{"ok":true}`},
		},
	}

	check := func(label string) {
		t.Helper()
		contents, sys := messagesToContent(req.Messages, req.Replay)
		baseline := &GenerateContentRequest{
			Contents:         contents,
			GenerationConfig: &GenerationConfig{MaxOutputTokens: int32(req.MaxTokens)},
		}
		if sys != "" {
			baseline.SystemInstruction = &Content{Parts: []*Part{{Text: sys}}}
		}
		want, err := baseline.MarshalJSON()
		if err != nil {
			t.Fatalf("%s MarshalJSON: %v", label, err)
		}

		fragsPtr, frags := httpx.GetFragmentSlice(len(req.Messages))
		defer httpx.PutFragmentSlice(fragsPtr, frags)
		rawContents, sysCached, err := encodeGeminiContents(req.Messages, req.Replay, frags)
		if err != nil {
			t.Fatalf("%s encodeGeminiContents: %v", label, err)
		}
		cachedReq := &GenerateContentRequest{
			GenerationConfig: &GenerationConfig{MaxOutputTokens: int32(req.MaxTokens)},
			rawContents:      rawContents,
			hasRawContents:   true,
		}
		if sysCached != "" {
			cachedReq.SystemInstruction = &Content{Parts: []*Part{{Text: sysCached}}}
		}
		buf, err := encodeGenerateRequest(cachedReq)
		if err != nil {
			t.Fatalf("%s encodeGenerateRequest: %v", label, err)
		}
		got := bytes.Clone(buf.Bytes())
		httpx.PutWireBuffer(buf)
		assertGeminiJSONEqual(t, label, got, want)
	}

	check("cold")
	check("warm")

	// Mutating thought signature in place must invalidate.
	req.Messages[2].Metadata[ThoughtSignaturesKey].(map[string]string)["call_1"] = sig2
	check("in-place thought signature mutation")

	// Changing assistant tool name must invalidate following tool message's fallback name.
	req.Messages[2].ToolCalls[0].Name = "inspect_file"
	check("assistant tool name change propagates to tool fallback")

	// Empty messages omit "contents" matching omitempty.
	req.Messages = []messages.ChatMessage{{Role: messages.MessageRoleSystem, Content: "only system"}}
	check("empty contents omitted")
}
