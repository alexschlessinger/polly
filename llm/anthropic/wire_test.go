package anthropic

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/internal/httpx"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

func assertAnthropicJSONEqual(t *testing.T, label string, got, want []byte) {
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

func TestAnthropicUnifiedWireParityAndInvalidation(t *testing.T) {
	p := &Provider{}
	replay := &contract.ReplayCache{}
	req := &contract.CompletionRequest{
		Model:          "claude-opus-4-6",
		MaxTokens:      4096,
		CacheSessionID: "sess-1",
		ThinkingEffort: contract.EffortLevel(contract.LevelHigh),
		Replay:         replay,
		Tools: []tools.Tool{&tools.Func{
			Name:     "read_file",
			Desc:     "Read a file",
			Params:   schema.Params{"path": schema.S("p")},
			Required: []string{"path"},
		}},
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleSystem, Content: "System <rules> & guidance"},
			{Role: messages.MessageRoleUser, Content: "Inspect main.go"},
			{
				Role:       messages.MessageRoleAssistant,
				StopReason: messages.StopReasonToolUse,
				Content:    "Reading file.",
				ToolCalls:  []messages.ChatMessageToolCall{{ID: "toolu_1", Name: "read_file", Arguments: `{"path":"main.go"}`}},
				Metadata: map[string]any{
					ThinkingBlocksKey: []map[string]any{{
						"type":      "thinking",
						"thinking":  "check main.go first",
						"signature": "sig_1",
					}},
				},
			},
			{
				Role:       messages.MessageRoleTool,
				ToolCallID: "toolu_1",
				Content:    "package main",
				Metadata:   map[string]any{messages.MetadataKeyToolSucceeded: true},
			},
		},
	}

	check := func(label string) {
		t.Helper()
		for _, stream := range []bool{false, true} {
			built := p.BuildRequest(req)
			built.Stream = stream
			want, err := json.Marshal(built)
			if err != nil {
				t.Fatalf("%s json.Marshal: %v", label, err)
			}

			prepared, release, err := p.prepareRequest(req)
			if err != nil {
				t.Fatalf("%s prepareRequest: %v", label, err)
			}
			prepared.Stream = stream
			buf, err := encodeMessageRequest(prepared)
			release()
			if err != nil {
				t.Fatalf("%s encodeMessageRequest: %v", label, err)
			}
			got := bytes.Clone(buf.Bytes())
			httpx.PutWireBuffer(buf)
			assertAnthropicJSONEqual(t, label, got, want)
		}
	}

	check("cold")
	check("warm")

	// Mutating thinking signature in place must invalidate.
	req.Messages[2].Metadata[ThinkingBlocksKey].([]map[string]any)[0]["signature"] = "sig_2"
	check("in-place thinking mutation")

	// Adding thinkingResetKey on a later assistant message drops earlier thinking blocks.
	req.Messages = append(req.Messages, messages.ChatMessage{
		Role:     messages.MessageRoleAssistant,
		Content:  "Done.",
		Metadata: map[string]any{thinkingResetKey: true},
	})
	check("thinking reset drops prior thinking")

	// ResponseSchema keeps prepared wire JSON identical to BuildRequest in both
	// native output_config.format and legacy extract_structured_data modes.
	req.ResponseSchema = schema.MustSchemaFromJSON(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`)
	check("native structured output")

	req.Model = "claude-sonnet-4-0"
	check("legacy structured output fallback")
}
