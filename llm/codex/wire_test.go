package codex

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/internal/httpx"
	"github.com/alexschlessinger/pollytool/llm/openai"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

func assertCodexJSONEqual(t *testing.T, label string, got, want []byte) {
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

func TestCodexPreparedWireParityAndInvalidation(t *testing.T) {
	replay := &contract.ReplayCache{}
	req := &contract.CompletionRequest{
		Model:          "gpt-5.4",
		PromptCacheKey: "sess-codex",
		ThinkingEffort: contract.EffortLevel(contract.LevelMax),
		ServiceTier:    contract.ServiceTierPriority,
		Replay:         replay,
		ResponseSchema: &schema.Schema{
			Strict: true,
			Raw:    map[string]any{"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}},
		},
		Tools: []tools.Tool{&tools.Func{
			Name:     "read_file",
			Desc:     "Read a file",
			Params:   schema.Params{"path": schema.S("p")},
			Required: []string{"path"},
		}},
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleSystem, Content: "System instructions"},
			{Role: messages.MessageRoleUser, Content: "Check file"},
			{
				Role:       messages.MessageRoleAssistant,
				StopReason: messages.StopReasonToolUse,
				ToolCalls:  []messages.ChatMessageToolCall{{ID: "call_1", Name: "read_file", Arguments: `{"path":"a.go"}`}},
				Metadata: map[string]any{
					openai.ResponsesReasoningModelKey: replayScope("gpt-5.4"),
					openai.ResponsesReasoningItemsKey: []map[string]any{{
						"id":                "rs_codex_1",
						"type":              "reasoning",
						"encrypted_content": "CODEX_ENC_1",
						"summary":           []map[string]any{{"type": "summary_text", "text": "step"}},
					}},
				},
			},
			{Role: messages.MessageRoleTool, ToolCallID: "call_1", Content: "package main"},
		},
	}

	check := func(label string) {
		t.Helper()
		want, err := json.Marshal(buildRequest(req).Streaming(true))
		if err != nil {
			t.Fatalf("%s json.Marshal: %v", label, err)
		}
		buf, err := httpx.EncodeRequestBody(prepareRequest(req, toolNamespace).Streaming(true))
		if err != nil {
			t.Fatalf("%s EncodeRequestBody: %v", label, err)
		}
		got := bytes.Clone(buf.Bytes())
		httpx.PutWireBuffer(buf)
		assertCodexJSONEqual(t, label, got, want)
	}

	check("cold")
	check("warm")

	// Mutating reasoning encrypted_content in place must invalidate.
	req.Messages[2].Metadata[openai.ResponsesReasoningItemsKey].([]map[string]any)[0]["encrypted_content"] = "CODEX_ENC_2"
	check("in-place reasoning mutation")

	// Switching models must drop scoped reasoning items.
	req.Model = "gpt-5.5"
	check("model switch")
}
