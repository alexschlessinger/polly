package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/streaming"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

type nopAdapter struct{}

func (nopAdapter) ProcessChunk(any, streaming.StreamStateInterface) error                   { return nil }
func (nopAdapter) EnrichFinalMessage(*messages.ChatMessage, streaming.StreamStateInterface) {}

func newStructuredOutputCore() (*streaming.StreamingCore, chan messages.ChatMessage) {
	ch := make(chan messages.ChatMessage, 10)
	return streaming.NewStreamingCore(context.Background(), ch, nopAdapter{}), ch
}

func TestCompleteStructuredOutput_WithDataKey(t *testing.T) {
	sc, ch := newStructuredOutputCore()
	// Simulate a provider that surfaced the structured-output payload via a
	// tool_use stop, which is the realistic incoming state for Anthropic.
	sc.GetState().SetStopReason(messages.StopReasonToolUse)
	sc.GetState().AddToolCall(messages.ChatMessageToolCall{
		Name:      structuredOutputToolName,
		Arguments: `{"data": {"foo": "bar"}}`,
	})

	ok := completeStructuredOutput(sc)
	if !ok {
		t.Fatal("expected completeStructuredOutput to return true")
	}

	msg := <-ch
	if msg.Content != `{"foo":"bar"}` {
		t.Errorf("expected content %q, got %q", `{"foo":"bar"}`, msg.Content)
	}
	// Once the structured payload is extracted, the turn is logically over.
	// The agent loop relies on EndTurn here to avoid issuing a follow-up call
	// against a transcript whose last entry is this synthetic assistant msg.
	if msg.StopReason != messages.StopReasonEndTurn {
		t.Errorf("expected stop reason EndTurn, got %v", msg.StopReason)
	}
}

func TestCompleteStructuredOutput_NoDataKey(t *testing.T) {
	sc, _ := newStructuredOutputCore()
	sc.GetState().AddToolCall(messages.ChatMessageToolCall{
		Name:      structuredOutputToolName,
		Arguments: `{"other": 42}`,
	})

	ok := completeStructuredOutput(sc)
	if ok {
		t.Fatal("expected completeStructuredOutput to return false when no 'data' key")
	}
}

func TestCompleteStructuredOutput_NoMatchingTool(t *testing.T) {
	sc, _ := newStructuredOutputCore()
	sc.GetState().AddToolCall(messages.ChatMessageToolCall{
		Name:      "other_tool",
		Arguments: `{"data": {"x": 1}}`,
	})

	ok := completeStructuredOutput(sc)
	if ok {
		t.Fatal("expected completeStructuredOutput to return false for non-matching tool")
	}
}

func TestCompleteStructuredOutput_InvalidJSON(t *testing.T) {
	sc, _ := newStructuredOutputCore()
	sc.GetState().AddToolCall(messages.ChatMessageToolCall{
		Name:      structuredOutputToolName,
		Arguments: `not valid json{`,
	})

	ok := completeStructuredOutput(sc)
	if ok {
		t.Fatal("expected completeStructuredOutput to return false for invalid JSON")
	}
}

func TestCompleteStructuredOutput_EmptyToolCalls(t *testing.T) {
	sc, _ := newStructuredOutputCore()

	ok := completeStructuredOutput(sc)
	if ok {
		t.Fatal("expected completeStructuredOutput to return false with no tool calls")
	}
}

func TestBuildRequest_NativeStructuredOutput(t *testing.T) {
	p := NewProvider("", "")
	responseSchema := schema.MustSchemaFromJSON(`{
		"type": "object",
		"required": ["answer"],
		"properties": {
			"answer": {"type": "integer", "minimum": 1, "maximum": 9},
			"exclusive": {"type": "number", "exclusiveMinimum": 0, "exclusiveMaximum": 10, "multipleOf": 0.5},
			"minimum": {"type": "string", "description": "a short word", "minLength": 1, "maxLength": 5},
			"tags": {"type": "array", "minItems": 2, "maxItems": 4, "uniqueItems": true, "items": {"type": "object", "properties": {"name": {"type": "string"}}}},
			"some": {"type": "array", "minItems": 1, "items": {"type": "string"}},
			"meta": {"type": "object", "minProperties": 1, "maxProperties": 3, "properties": {"k": {"type": "string"}}},
			"nullable": {"type": ["null", "object"], "properties": {"x": {"type": "string"}}},
			"implicit": {"properties": {"y": {"type": "string"}}},
			"pick": {"oneOf": [{"type": "string"}, {"$ref": "#/$defs/item"}]}
		},
		"$defs": {
			"item": {"type": "object", "properties": {"n": {"type": "number", "multipleOf": 2}}}
		}
	}`)
	lookup := &tools.Func{Name: "lookup", Desc: "Look up", Params: schema.Params{"q": schema.S("query")}}

	for _, model := range []string{
		"claude-opus-4-1",
		"claude-sonnet-4-5",
		"claude-haiku-4-5",
		"claude-opus-4-6",
		"claude-sonnet-4-6",
		"claude-opus-4-7",
		"claude-fable-5",
	} {
		for _, effort := range []contract.ThinkingEffort{
			contract.EffortOff(),
			contract.EffortLevel(contract.LevelLow),
			contract.EffortDynamic(),
		} {
			params := p.BuildRequest(&contract.CompletionRequest{
				Model:          model,
				MaxTokens:      2048,
				ResponseSchema: responseSchema,
				ThinkingEffort: effort,
				Tools:          []tools.Tool{lookup},
				Messages:       []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "hi"}},
			})
			if len(params.Tools) != 1 || params.Tools[0].Name != "lookup" {
				t.Fatalf("%s/%v: tools = %+v, want only lookup", model, effort, params.Tools)
			}
			if params.ToolChoice != nil {
				t.Fatalf("%s/%v: unexpected tool_choice %+v", model, effort, params.ToolChoice)
			}
			if params.OutputConfig == nil || params.OutputConfig.Format == nil {
				t.Fatalf("%s/%v: missing output_config.format", model, effort)
			}
			if params.OutputConfig.Format.Type != OutputFormatJSONSchema {
				t.Fatalf("%s/%v: format.type = %q", model, effort, params.OutputConfig.Format.Type)
			}
			wantEffort := effort.IsLevel() && supportsAdaptiveThinking(model)
			if (params.OutputConfig.Effort != "") != wantEffort {
				t.Fatalf("%s/%v: output_config.effort = %q, want set=%v", model, effort, params.OutputConfig.Effort, wantEffort)
			}

			root := params.OutputConfig.Format.Schema
			if root["additionalProperties"] != false {
				t.Fatalf("%s: root additionalProperties = %v, want false", model, root["additionalProperties"])
			}
			props := root["properties"].(map[string]any)
			answer := props["answer"].(map[string]any)
			if _, ok := answer["minimum"]; ok {
				t.Fatalf("minimum was not stripped")
			}
			if _, ok := answer["maximum"]; ok {
				t.Fatalf("maximum was not stripped")
			}
			// What the mode rejects stays where the model reads it.
			if answer["description"] != "{minimum: 1, maximum: 9}" {
				t.Fatalf("answer description = %q, want its stripped constraints", answer["description"])
			}
			exclusive := props["exclusive"].(map[string]any)
			for _, kw := range []string{"exclusiveMinimum", "exclusiveMaximum", "multipleOf"} {
				if _, ok := exclusive[kw]; ok {
					t.Fatalf("%s was not stripped", kw)
				}
			}
			minProp := props["minimum"].(map[string]any)
			if minProp["type"] != "string" {
				t.Fatalf("property named minimum was corrupted: %+v", minProp)
			}
			if minProp["description"] != "a short word\n\n{minLength: 1, maxLength: 5}" {
				t.Fatalf("description = %q, want the constraints after the caller's text", minProp["description"])
			}
			for _, kw := range []string{"minLength", "maxLength"} {
				if _, ok := minProp[kw]; ok {
					t.Fatalf("%s was not stripped", kw)
				}
			}
			tags := props["tags"].(map[string]any)
			for _, kw := range []string{"minItems", "maxItems", "uniqueItems"} {
				if _, ok := tags[kw]; ok {
					t.Fatalf("%s was not stripped", kw)
				}
			}
			if tags["items"].(map[string]any)["additionalProperties"] != false {
				t.Fatalf("array item object missing additionalProperties:false")
			}
			// The mode enforces minItems of 0 or 1 itself.
			some := props["some"].(map[string]any)
			if _, described := some["description"]; some["minItems"] == nil || described {
				t.Fatalf("minItems of 1 was not left in place: %+v", some)
			}
			meta := props["meta"].(map[string]any)
			for _, kw := range []string{"minProperties", "maxProperties"} {
				if _, ok := meta[kw]; ok {
					t.Fatalf("%s was not stripped", kw)
				}
			}
			if props["nullable"].(map[string]any)["additionalProperties"] != false {
				t.Fatalf("nullable object missing additionalProperties:false")
			}
			if props["implicit"].(map[string]any)["additionalProperties"] != false {
				t.Fatalf("implicit object missing additionalProperties:false")
			}
			pick := props["pick"].(map[string]any)
			if _, ok := pick["oneOf"]; ok {
				t.Fatalf("oneOf was not converted to anyOf")
			}
			if len(pick["anyOf"].([]any)) != 2 {
				t.Fatalf("unexpected anyOf: %+v", pick["anyOf"])
			}
			defs := root["$defs"].(map[string]any)
			itemDef := defs["item"].(map[string]any)
			if itemDef["additionalProperties"] != false {
				t.Fatalf("$defs item missing additionalProperties:false")
			}
			if _, ok := itemDef["properties"].(map[string]any)["n"].(map[string]any)["multipleOf"]; ok {
				t.Fatalf("multipleOf inside $defs was not stripped")
			}
		}
	}

	// Caller's schema is untouched.
	origProps := responseSchema.Raw["properties"].(map[string]any)
	if origProps["answer"].(map[string]any)["minimum"] == nil {
		t.Fatalf("caller schema was mutated")
	}
	// Plain requests omit output_config.
	plain := p.BuildRequest(&contract.CompletionRequest{
		Model:    "claude-opus-4-7",
		Messages: []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "hi"}},
	})
	if plain.OutputConfig != nil {
		t.Fatalf("expected nil OutputConfig, got %+v", plain.OutputConfig)
	}
}

func TestBuildRequest_StructuredOutputFallbackSelection(t *testing.T) {
	p := NewProvider("", "")
	responseSchema := schema.MustSchemaFromJSON(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`)
	f := false
	tr := true

	for _, model := range []string{
		"claude-2.1",
		"claude-3-7-sonnet-20250219",
		"claude-3-5-haiku-20241022",
		"claude-opus-4-0",
		"claude-opus-4-20250514",
		"claude-sonnet-4-0",
		"claude-sonnet-4-20250514",
	} {
		params := p.BuildRequest(&contract.CompletionRequest{
			Model:          model,
			MaxTokens:      1024,
			ResponseSchema: responseSchema,
			Messages:       []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "hi"}},
		})
		if params.OutputConfig != nil && params.OutputConfig.Format != nil {
			t.Fatalf("%s: expected legacy tool fallback, got output_config.format", model)
		}
		if len(params.Tools) != 1 || params.Tools[0].Name != structuredOutputToolName {
			t.Fatalf("%s: expected %s tool, got %+v", model, structuredOutputToolName, params.Tools)
		}
		if params.ToolChoice == nil || params.ToolChoice.Type != "any" {
			t.Fatalf("%s: expected forced tool_choice=any", model)
		}
	}

	// Explicit StructuredOutput=false forces legacy fallback even on modern models.
	forcedLegacy := p.BuildRequest(&contract.CompletionRequest{
		Model:          "claude-opus-4-7",
		MaxTokens:      1024,
		ResponseSchema: responseSchema,
		Capabilities:   &contract.ModelCapabilities{StructuredOutput: &f},
		Messages:       []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "hi"}},
	})
	if forcedLegacy.OutputConfig != nil && forcedLegacy.OutputConfig.Format != nil {
		t.Fatalf("expected legacy fallback when Capabilities.StructuredOutput=false")
	}
	if len(forcedLegacy.Tools) != 1 || forcedLegacy.Tools[0].Name != structuredOutputToolName {
		t.Fatalf("expected %s tool when Capabilities.StructuredOutput=false", structuredOutputToolName)
	}

	// Explicit StructuredOutput=true uses native mode even on a legacy model name.
	forcedNative := p.BuildRequest(&contract.CompletionRequest{
		Model:          "claude-sonnet-4-0",
		MaxTokens:      1024,
		ResponseSchema: responseSchema,
		Capabilities:   &contract.ModelCapabilities{StructuredOutput: &tr},
		Messages:       []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "hi"}},
	})
	if forcedNative.OutputConfig == nil || forcedNative.OutputConfig.Format == nil {
		t.Fatalf("expected native output_config.format when Capabilities.StructuredOutput=true")
	}
	if len(forcedNative.Tools) != 0 {
		t.Fatalf("expected no synthetic tool when Capabilities.StructuredOutput=true")
	}
}

func TestProvider_StructuredOutputRoundTrip(t *testing.T) {
	responseSchema := schema.MustSchemaFromJSON(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`)
	f := false

	cases := []struct {
		name       string
		model      string
		caps       *contract.ModelCapabilities
		wantNative bool
	}{
		{name: "native_modern", model: "claude-opus-4-7", wantNative: true},
		{name: "legacy_model", model: "claude-sonnet-4-0", wantNative: false},
		{name: "capability_disabled", model: "claude-opus-4-7", caps: &contract.ModelCapabilities{StructuredOutput: &f}, wantNative: false},
	}

	for _, tc := range cases {
		for _, mode := range []struct {
			name string
			mode contract.StreamMode
		}{
			{name: "streaming", mode: contract.Streaming},
			{name: "buffered", mode: contract.Buffered},
		} {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				var gotBody map[string]any
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					raw, _ := io.ReadAll(r.Body)
					_ = json.Unmarshal(raw, &gotBody)
					if mode.mode == contract.Streaming {
						w.Header().Set("Content-Type", "text/event-stream")
						if tc.wantNative {
							_, _ = io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":10}}}\n\n"+
								"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
								"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"{\\\"answer\\\":\\\"ok\\\"}\"}}\n\n"+
								"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
								"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n"+
								"data: {\"type\":\"message_stop\"}\n\n")
						} else {
							_, _ = io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":10}}}\n\n"+
								"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"extract_structured_data\",\"input\":{}}}\n\n"+
								"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"data\\\":{\\\"answer\\\":\\\"ok\\\"}}\"}}\n\n"+
								"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
								"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":5}}\n\n"+
								"data: {\"type\":\"message_stop\"}\n\n")
						}
						return
					}
					w.Header().Set("Content-Type", "application/json")
					if tc.wantNative {
						_, _ = io.WriteString(w, `{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"{\"answer\":\"ok\"}"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`)
					} else {
						_, _ = io.WriteString(w, `{"id":"msg_1","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"extract_structured_data","input":{"data":{"answer":"ok"}}}],"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`)
					}
				}))
				defer server.Close()

				p := NewProvider("test-key", server.URL)
				var final *messages.ChatMessage
				for ev := range p.ChatCompletionStream(context.Background(), &contract.CompletionRequest{
					Model:          tc.model,
					MaxTokens:      1024,
					StreamMode:     mode.mode,
					ResponseSchema: responseSchema,
					Capabilities:   tc.caps,
					Messages:       []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "hi"}},
				}, messages.NewStreamProcessor()) {
					if ev.Type == messages.EventTypeError {
						t.Fatalf("stream error: %v", ev.Error)
					}
					if ev.Type == messages.EventTypeComplete {
						final = ev.Message
					}
				}
				if final == nil {
					t.Fatal("missing final message")
				}
				if final.StopReason != messages.StopReasonEndTurn {
					t.Fatalf("StopReason = %v, want EndTurn", final.StopReason)
				}
				var decoded map[string]any
				if err := json.Unmarshal([]byte(final.Content), &decoded); err != nil {
					t.Fatalf("content %q invalid JSON: %v", final.Content, err)
				}
				if !reflect.DeepEqual(decoded, map[string]any{"answer": "ok"}) {
					t.Fatalf("decoded = %+v, want {answer:ok}", decoded)
				}
				if tc.wantNative {
					oc, _ := gotBody["output_config"].(map[string]any)
					if oc == nil || oc["format"] == nil {
						t.Fatalf("expected output_config.format in wire body: %+v", gotBody)
					}
					if gotBody["tools"] != nil || gotBody["tool_choice"] != nil {
						t.Fatalf("expected no tools/tool_choice in native wire body: %+v", gotBody)
					}
				} else {
					if gotBody["output_config"] != nil {
						t.Fatalf("expected no output_config in legacy wire body: %+v", gotBody)
					}
					if gotBody["tools"] == nil || gotBody["tool_choice"] == nil {
						t.Fatalf("expected tools and tool_choice in legacy wire body: %+v", gotBody)
					}
				}
			})
		}
	}
}

// A schema output_config.format cannot carry stays on the tool: the mode fills
// in only the keys an object lists, so one that takes others would come back
// as {}.
func TestBuildRequest_StructuredOutputKeepsOpenObjectsOnTool(t *testing.T) {
	p := NewProvider("", "")
	build := func(raw string) *MessageRequest {
		return p.BuildRequest(&contract.CompletionRequest{
			Model:          "claude-opus-4-7",
			MaxTokens:      1024,
			ResponseSchema: schema.MustSchemaFromJSON(raw),
			Messages:       []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "hi"}},
		})
	}
	for name, raw := range map[string]string{
		"free-form root":            `{"type":"object"}`,
		"free-form property":        `{"type":"object","properties":{"meta":{"type":"object"}}}`,
		"no properties listed":      `{"type":"object","properties":{"meta":{"type":"object","properties":{}}}}`,
		"map":                       `{"type":"object","properties":{"meta":{"type":"object","additionalProperties":{"type":"string"}}}}`,
		"extra keys allowed":        `{"type":"object","properties":{"name":{"type":"string"}},"additionalProperties":true}`,
		"nullable free-form":        `{"type":"object","properties":{"meta":{"type":["object","null"]}}}`,
		"free-form array items":     `{"type":"object","properties":{"rows":{"type":"array","items":{"type":"object"}}}}`,
		"free-form definition":      `{"type":"object","properties":{"meta":{"$ref":"#/$defs/meta"}},"$defs":{"meta":{"type":"object"}}}`,
		"free-form union member":    `{"type":"object","properties":{"meta":{"anyOf":[{"type":"object"},{"type":"null"}]}}}`,
		"free-form oneOf member":    `{"type":"object","properties":{"meta":{"oneOf":[{"type":"object"},{"type":"string"}]}}}`,
		"map under a listed object": `{"type":"object","properties":{"a":{"type":"object","properties":{"b":{"type":"object","additionalProperties":{"type":"integer"}}}}}}`,
	} {
		params := build(raw)
		if params.OutputConfig != nil {
			t.Errorf("%s: output_config = %+v, want the schema on the tool", name, params.OutputConfig)
		}
		if len(params.Tools) != 1 || params.Tools[0].Name != structuredOutputToolName {
			t.Errorf("%s: tools = %+v, want %s", name, params.Tools, structuredOutputToolName)
			continue
		}
		// The tool carries the schema as the caller wrote it.
		want := schema.MustSchemaFromJSON(raw).Raw
		if got := params.Tools[0].InputSchema.Properties["data"]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: tool schema = %+v, want %+v", name, got, want)
		}
	}
	for name, raw := range map[string]string{
		"closed object":  `{"type":"object","properties":{"name":{"type":"string"}},"additionalProperties":false}`,
		"listed nesting": `{"type":"object","properties":{"a":{"type":"object","properties":{"b":{"type":"string"}}},"rows":{"type":"array","items":{"type":"string"}}}}`,
		"array root":     `{"type":"array","items":{"type":"string"}}`,
	} {
		params := build(raw)
		if params.OutputConfig == nil || params.OutputConfig.Format == nil || len(params.Tools) != 0 {
			t.Errorf("%s: output_config = %+v, tools = %+v, want output_config.format alone", name, params.OutputConfig, params.Tools)
		}
	}
}

// The API is the authority on what output_config.format takes. A schema it
// refuses there is resent on the tool, a forced tool_choice it refuses is
// resent unforced, and the provider remembers both.
func TestProvider_StructuredOutputRefusalFallsBackToTool(t *testing.T) {
	const (
		keywordErr    = `{"type":"error","error":{"type":"invalid_request_error","message":"output_config.format.schema: Schema keyword 'not' is not supported"}}`
		optionalErr   = `{"type":"error","error":{"type":"invalid_request_error","message":"Schemas contains too many optional parameters (25), which would make grammar compilation inefficient. Reduce the number of optional parameters in your tool schemas (limit: 24)."}}`
		toolChoiceErr = `{"type":"error","error":{"type":"invalid_request_error","message":"tool_choice: type \"tool\" and \"any\" are not supported for this model."}}`
		unrelatedErr  = `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens: 99999999 > 128000, which is the maximum allowed number of output tokens"}}`
		toolSchemaErr = `{"type":"error","error":{"type":"invalid_request_error","message":"tools.0.custom.input_schema: JSON schema is invalid. It must match JSON Schema draft 2020-12"}}`
	)
	responseSchema := schema.MustSchemaFromJSON(`{"type":"object","properties":{"answer":{"type":"string","not":{"const":"no"}}},"required":["answer"]}`)
	otherSchema := schema.MustSchemaFromJSON(`{"type":"object","properties":{"other":{"type":"string"}},"required":["other"]}`)
	lookup := &tools.Func{Name: "lookup", Desc: "Look up", Params: schema.Params{"q": schema.S("query")}}

	type attempt struct {
		format     bool
		tools      []string
		toolChoice bool
		effort     Effort
	}
	// serve answers each request as the API does: refuse, with the body
	// refusal gives for it, or else answer on whichever channel the request
	// asks for.
	serve := func(t *testing.T, stream bool, refusal func(attempt) string) (*Provider, *[]attempt) {
		var seen []attempt
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var req MessageRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				t.Errorf("decode request: %v", err)
			}
			got := attempt{toolChoice: req.ToolChoice != nil}
			if req.OutputConfig != nil {
				got.format, got.effort = req.OutputConfig.Format != nil, req.OutputConfig.Effort
			}
			for _, tool := range req.Tools {
				got.tools = append(got.tools, tool.Name)
			}
			seen = append(seen, got)
			if body := refusal(got); body != "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, body)
				return
			}
			onTool := len(got.tools) > 0 && got.tools[0] == structuredOutputToolName
			switch {
			case stream && onTool:
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":10}}}\n\n"+
					"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"extract_structured_data\",\"input\":{}}}\n\n"+
					"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"data\\\":{\\\"answer\\\":\\\"tool\\\"}}\"}}\n\n"+
					"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
					"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":5}}\n\n"+
					"data: {\"type\":\"message_stop\"}\n\n")
			case stream:
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":10}}}\n\n"+
					"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
					"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"{\\\"answer\\\":\\\"native\\\"}\"}}\n\n"+
					"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
					"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n"+
					"data: {\"type\":\"message_stop\"}\n\n")
			case onTool:
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"msg_1","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"extract_structured_data","input":{"data":{"answer":"tool"}}}],"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`)
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"{\"answer\":\"native\"}"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`)
			}
		}))
		t.Cleanup(srv.Close)
		return NewProvider("test-key", srv.URL), &seen
	}
	refuseFormat := func(body string) func(attempt) string {
		return func(a attempt) string {
			if a.format {
				return body
			}
			return ""
		}
	}

	for _, stream := range []bool{true, false} {
		mode, streamMode := "buffered", contract.Buffered
		if stream {
			mode, streamMode = "streaming", contract.Streaming
		}
		request := func(responseSchema *schema.Schema, effort contract.ThinkingEffort, extra ...tools.Tool) *contract.CompletionRequest {
			return &contract.CompletionRequest{
				Model:          "claude-opus-5-5",
				MaxTokens:      1024,
				StreamMode:     streamMode,
				ResponseSchema: responseSchema,
				ThinkingEffort: effort,
				Tools:          extra,
				Messages:       []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "hi"}},
			}
		}
		// complete runs req and returns the reply, which is on the tool
		// channel when the answer came through extract_structured_data.
		complete := func(t *testing.T, p *Provider, req *contract.CompletionRequest) string {
			t.Helper()
			msg, err := contract.Complete(context.Background(), p, req)
			if err != nil {
				t.Fatalf("complete: %v", err)
			}
			if msg.StopReason != messages.StopReasonEndTurn {
				t.Fatalf("StopReason = %v, want EndTurn", msg.StopReason)
			}
			return msg.GetContent()
		}

		for name, body := range map[string]string{"unsupported_keyword": keywordErr, "too_many_optional": optionalErr} {
			t.Run(mode+"/"+name+"_moves_schema_to_tool", func(t *testing.T) {
				p, seen := serve(t, stream, refuseFormat(body))
				req := request(responseSchema, contract.EffortLevel(contract.LevelHigh), lookup)
				if got := complete(t, p, req); got != `{"answer":"tool"}` {
					t.Fatalf("content = %q, want the tool's answer", got)
				}
				want := []attempt{
					{format: true, tools: []string{"lookup"}, effort: EffortHigh},
					{tools: []string{structuredOutputToolName, "lookup"}, effort: EffortHigh},
				}
				if !reflect.DeepEqual(*seen, want) {
					t.Fatalf("attempts = %+v, want %+v", *seen, want)
				}

				// The refusal is remembered for that schema, and only for it.
				if got := complete(t, p, req); got != `{"answer":"tool"}` {
					t.Fatalf("second content = %q, want the tool's answer", got)
				}
				if len(*seen) != 3 || (*seen)[2].format {
					t.Fatalf("attempts = %+v, want the third straight on the tool", *seen)
				}
				p2, seen2 := serve(t, stream, func(attempt) string { return "" })
				p2.formatRefused.Range(func(any, any) bool { t.Fatalf("a new provider remembers a refusal"); return false })
				p.formatRefused.Range(func(key, _ any) bool { p2.formatRefused.Store(key, struct{}{}); return true })
				if got := complete(t, p2, request(otherSchema, contract.EffortOff())); got != `{"answer":"native"}` {
					t.Fatalf("other schema content = %q, want the native answer", got)
				}
				if len(*seen2) != 1 || !(*seen2)[0].format {
					t.Fatalf("other schema attempts = %+v, want one on output_config.format", *seen2)
				}
			})
		}

		t.Run(mode+"/refused_forced_tool_choice_is_dropped", func(t *testing.T) {
			p, seen := serve(t, stream, func(a attempt) string {
				switch {
				case a.format:
					return keywordErr
				case a.toolChoice:
					return toolChoiceErr
				}
				return ""
			})
			req := request(responseSchema, contract.EffortOff())
			if got := complete(t, p, req); got != `{"answer":"tool"}` {
				t.Fatalf("content = %q, want the tool's answer", got)
			}
			want := []attempt{
				{format: true},
				{tools: []string{structuredOutputToolName}, toolChoice: true},
				{tools: []string{structuredOutputToolName}},
			}
			if !reflect.DeepEqual(*seen, want) {
				t.Fatalf("attempts = %+v, want %+v", *seen, want)
			}
			if got := complete(t, p, req); got != `{"answer":"tool"}` {
				t.Fatalf("second content = %q, want the tool's answer", got)
			}
			if len(*seen) != 4 || !reflect.DeepEqual((*seen)[3], want[2]) {
				t.Fatalf("attempts = %+v, want the fourth unforced on the tool", *seen)
			}
		})

		t.Run(mode+"/open_object_with_refused_tool_choice", func(t *testing.T) {
			p, seen := serve(t, stream, func(a attempt) string {
				if a.toolChoice {
					return toolChoiceErr
				}
				return ""
			})
			open := schema.MustSchemaFromJSON(`{"type":"object","properties":{"answer":{"type":"string"},"meta":{"type":"object"}}}`)
			if got := complete(t, p, request(open, contract.EffortOff())); got != `{"answer":"tool"}` {
				t.Fatalf("content = %q, want the tool's answer", got)
			}
			want := []attempt{
				{tools: []string{structuredOutputToolName}, toolChoice: true},
				{tools: []string{structuredOutputToolName}},
			}
			if !reflect.DeepEqual(*seen, want) {
				t.Fatalf("attempts = %+v, want %+v", *seen, want)
			}
		})

		for name, body := range map[string]string{"unrelated": unrelatedErr, "tool_schema": toolSchemaErr} {
			t.Run(mode+"/"+name+"_refusal_is_not_retried", func(t *testing.T) {
				p, seen := serve(t, stream, func(attempt) string { return body })
				_, err := contract.Complete(context.Background(), p, request(responseSchema, contract.EffortOff(), lookup))
				if err == nil || !strings.Contains(err.Error(), "invalid_request_error") {
					t.Fatalf("err = %v, want the API's refusal", err)
				}
				if len(*seen) != 1 {
					t.Fatalf("attempts = %+v, want 1", *seen)
				}
			})
		}
	}
}
