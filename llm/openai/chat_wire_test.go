package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/streaming"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

type mutableSchemaTool struct {
	name   string
	schema *schema.ToolSchema
}

func (t *mutableSchemaTool) GetSchema() *schema.ToolSchema { return t.schema }
func (t *mutableSchemaTool) Execute(context.Context, map[string]any) (string, error) {
	return "", nil
}
func (t *mutableSchemaTool) GetName() string   { return t.name }
func (t *mutableSchemaTool) GetType() string   { return "native" }
func (t *mutableSchemaTool) GetSource() string { return "test" }

type dynamicSchemaJSON struct {
	text *string
}

func (d dynamicSchemaJSON) MarshalJSON() ([]byte, error) {
	return json.Marshal(*d.text)
}

func encodeToBytes(t testing.TB, body any) []byte {
	t.Helper()
	buf, err := encodeRequestBody(body)
	if err != nil {
		t.Fatalf("encodeRequestBody: %v", err)
	}
	out := bytes.Clone(buf.Bytes())
	putWireBuffer(buf)
	return out
}

func assertJSONEqual(t *testing.T, label string, got, want []byte) {
	t.Helper()
	var gotVal, wantVal any
	decGot := json.NewDecoder(bytes.NewReader(got))
	decGot.UseNumber()
	if err := decGot.Decode(&gotVal); err != nil {
		t.Fatalf("%s: invalid got JSON: %v\nraw: %s", label, err, got)
	}
	decWant := json.NewDecoder(bytes.NewReader(want))
	decWant.UseNumber()
	if err := decWant.Decode(&wantVal); err != nil {
		t.Fatalf("%s: invalid want JSON: %v\nraw: %s", label, err, want)
	}
	if !reflect.DeepEqual(gotVal, wantVal) {
		t.Fatalf("%s:\ngot:  %s\nwant: %s", label, got, want)
	}
	// Verify HTML-safe escaping matches encoding/json defaults.
	for _, forbidden := range [][]byte{[]byte("<"), []byte(">"), []byte("&"), []byte("\u2028"), []byte("\u2029")} {
		if bytes.Contains(got, forbidden) {
			t.Fatalf("%s: unescaped %q in wire JSON: %s", label, forbidden, got)
		}
	}
}

func assertChatWireParity(t *testing.T, req *contract.CompletionRequest, streamingOn bool) {
	t.Helper()
	built := BuildChatCompletionRequest(req)
	want, err := json.Marshal(built.Streaming(streamingOn))
	if err != nil {
		t.Fatalf("json.Marshal baseline: %v", err)
	}

	gotPrepared := encodeToBytes(t, prepareChatCompletionRequest(req).Streaming(streamingOn))
	assertJSONEqual(t, fmt.Sprintf("prepared wire mismatch (stream=%v)", streamingOn), gotPrepared, want)

	gotChatReq := encodeToBytes(t, built.Streaming(streamingOn))
	assertJSONEqual(t, fmt.Sprintf("ChatCompletionRequest wire mismatch (stream=%v)", streamingOn), gotChatReq, want)
}

func TestChatWireEncodingParity(t *testing.T) {
	temp02 := float32(0.2)
	temp0 := float32(0)

	cases := []struct {
		name string
		req  *contract.CompletionRequest
	}{
		{
			name: "empty request",
			req:  &contract.CompletionRequest{Model: ""},
		},
		{
			name: "all roles multimodal text blocks tools strict schema html chars",
			req: &contract.CompletionRequest{
				Model:          `gpt-5.4<"test">&\n`,
				MaxTokens:      1024,
				Temperature:    &temp02,
				ThinkingEffort: contract.EffortLevel(contract.LevelHigh),
				ServiceTier:    ServiceTierPriority,
				Capabilities:   &contract.ModelCapabilities{ServiceTiers: []string{ServiceTierPriority}},
				Messages: []messages.ChatMessage{
					{Role: messages.MessageRoleSystem, Content: "System <rules> & \"quotes\"\nline2\u2028\u2029"},
					{Role: messages.MessageRoleSystem, Content: ""},
					{Role: messages.MessageRoleUser, Content: "plain user"},
					{Role: messages.MessageRoleUser, Content: ""},
					{
						Role: messages.MessageRoleUser,
						Parts: []messages.ContentPart{
							{Type: "text", Text: "inspect <img> & url"},
							{Type: "image_base64", MimeType: "image/png", ImageData: "iVBORw0KGgo="},
							{Type: "image_url", ImageURL: "https://example.com/a?x=1&y=2"},
							{Type: "artifact", Text: "ignored"},
						},
					},
					{
						Role:    messages.MessageRoleAssistant,
						Content: "final answer",
						TextBlocks: []messages.AssistantText{
							{ID: "b0", Phase: messages.PhaseCommentary, Text: "thinking aloud"},
							{ID: "b1", Phase: messages.PhaseFinalAnswer, Text: "final answer"},
						},
						ToolCalls: []messages.ChatMessageToolCall{
							{ID: "call_1", Name: "read_file", Arguments: `{"path":"a/b.go"}`, DisplayID: "disp_1"},
						},
					},
					{
						Role: messages.MessageRoleAssistant,
						ToolCalls: []messages.ChatMessageToolCall{
							{ID: "call_2", Name: "noop", Arguments: `{}`},
						},
					},
					{Role: messages.MessageRoleTool, ToolCallID: "call_1", Content: "package main\nfunc main() { println(\"<ok>\") }"},
					{Role: messages.MessageRoleTool, ToolCallID: "call_2", Content: ""},
					{Role: "custom_role", Content: "falls back to user"},
				},
				ResponseSchema: &schema.Schema{
					Strict: true,
					Raw: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"answer": map[string]any{"type": "string"},
							"nested": map[string]any{
								"type":       "object",
								"properties": map[string]any{"k": map[string]any{"type": "integer"}},
							},
						},
					},
				},
				Tools: []tools.Tool{
					testTool{
						name: "read_file",
						schema: schema.Tool("read_file", "Read <file> & lines", schema.Params{
							"path": schema.S("File path"),
							"mode": schema.Enum("Mode", "lines", "bytes"),
						}, "path"),
					},
					testTool{name: "nil_schema", schema: nil},
					testTool{name: "nil_raw", schema: &schema.ToolSchema{Raw: nil}},
				},
			},
		},
		{
			name: "zero temperature non-strict schema ultrafast omitted",
			req: &contract.CompletionRequest{
				Model:          "gpt-6.2-astra",
				Temperature:    &temp0,
				ServiceTier:    contract.ServiceTierUltrafast,
				ThinkingEffort: contract.EffortLevel(contract.LevelMax),
				Messages:       messages.User("hello"),
				ResponseSchema: &schema.Schema{
					Strict: false,
					Raw:    map[string]any{"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.Replay = &contract.ReplayCache{}
			// Cold and warm passes for both streaming and non-streaming.
			for _, stream := range []bool{false, true} {
				assertChatWireParity(t, tc.req, stream)
				assertChatWireParity(t, tc.req, stream)
			}
		})
	}

	t.Run("direct ChatCompletionRequest nil vs empty messages and stream_options", func(t *testing.T) {
		replay := &contract.ReplayCache{}
		for _, r := range []*ChatCompletionRequest{
			{Model: "m", Messages: nil, replay: replay},
			{Model: "m", Messages: []ChatMessage{}, StreamOptions: &StreamOptions{IncludeUsage: false}, replay: replay},
			{Model: "m", Messages: []ChatMessage{
				{Role: "assistant", Content: "hi", ReasoningContent: "thought <1>"},
				{Role: "user", Content: []ChatContentPart{
					{Type: "text", Text: "x"},
					{Type: "image_url", ImageURL: &ChatImageURL{URL: ""}},
				}},
			}, Stream: true, StreamOptions: &StreamOptions{IncludeUsage: true}, replay: replay},
		} {
			want, err := json.Marshal(r)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			for range 2 {
				got := encodeToBytes(t, r)
				assertJSONEqual(t, "direct ChatCompletionRequest mismatch", got, want)
			}
		}
	})
}

func TestChatWireCacheInvalidation(t *testing.T) {
	replay := &contract.ReplayCache{}
	enum := []string{"small", "large"}
	toolSchema := schema.Tool("choose", "choose size", schema.Params{
		"size": map[string]any{"type": "string", "enum": enum, "description": "size choice"},
	}, "size")
	mutTool := &mutableSchemaTool{name: "choose", schema: toolSchema}
	temp := float32(0.3)

	req := &contract.CompletionRequest{
		Model:          "gpt-5.4",
		MaxTokens:      256,
		Temperature:    &temp,
		ThinkingEffort: contract.EffortLevel(contract.LevelMedium),
		Replay:         replay,
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleSystem, Content: "system v1"},
			{
				Role: messages.MessageRoleUser,
				Parts: []messages.ContentPart{
					{Type: "text", Text: "prompt v1"},
					{Type: "image_base64", MimeType: "image/png", ImageData: "AAA"},
					{Type: "image_url", ImageURL: "https://example.com/1.png"},
				},
			},
			{
				Role:    messages.MessageRoleAssistant,
				Content: "answer v1",
				TextBlocks: []messages.AssistantText{
					{ID: "b0", Phase: messages.PhaseCommentary, Text: "note v1"},
					{ID: "b1", Phase: messages.PhaseFinalAnswer, Text: "answer v1"},
				},
				ToolCalls: []messages.ChatMessageToolCall{
					{ID: "call_1", Name: "choose", Arguments: `{"size":"small"}`},
				},
			},
			{Role: messages.MessageRoleTool, ToolCallID: "call_1", Content: "result v1"},
		},
		Tools: []tools.Tool{mutTool},
		ResponseSchema: &schema.Schema{
			Strict: true,
			Raw: map[string]any{
				"type":       "object",
				"properties": map[string]any{"ok": map[string]any{"type": "boolean"}},
			},
		},
	}

	// Prime cache.
	assertChatWireParity(t, req, true)
	prev := encodeToBytes(t, prepareChatCompletionRequest(req).Streaming(true))

	mutations := []struct {
		name  string
		apply func()
	}{
		{"system prompt change", func() { req.Messages[0].Content = "system v2" }},
		{"part text mutated in place", func() { req.Messages[1].Parts[0].Text = "prompt v2" }},
		{"part image_base64 mutated in place", func() { req.Messages[1].Parts[1].ImageData = "BBB" }},
		{"part mime mutated in place", func() { req.Messages[1].Parts[1].MimeType = "image/jpeg" }},
		{"part image_url mutated in place", func() { req.Messages[1].Parts[2].ImageURL = "https://example.com/2.png" }},
		{"text block text mutated in place", func() { req.Messages[2].TextBlocks[0].Text = "note v2" }},
		{"text block phase changed", func() {
			// Flipping Commentary -> FinalAnswer breaks AnswerText match with Content,
			// so HasTextBlocks() becomes false and FlattenAssistantText keeps Content.
			req.Messages[2].TextBlocks[0].Phase = messages.PhaseFinalAnswer
		}},
		{"text blocks re-enabled with commentary", func() {
			req.Messages[2].Content = "answer v1"
			req.Messages[2].TextBlocks = []messages.AssistantText{
				{ID: "b0", Phase: messages.PhaseCommentary, Text: "note v3"},
				{ID: "b1", Phase: messages.PhaseFinalAnswer, Text: "answer v1"},
			}
		}},
		{"assistant image_artifact part disables text blocks", func() {
			req.Messages[2].Parts = []messages.ContentPart{{Type: "image_artifact"}}
		}},
		{"tool call arguments mutated in place", func() { req.Messages[2].ToolCalls[0].Arguments = `{"size":"large"}` }},
		{"tool call name mutated in place", func() { req.Messages[2].ToolCalls[0].Name = "pick" }},
		{"tool call id mutated in place", func() { req.Messages[2].ToolCalls[0].ID = "call_2" }},
		{"tool result content changed", func() { req.Messages[3].Content = "result v2" }},
		{"tool result call id changed", func() { req.Messages[3].ToolCallID = "call_2" }},
		{"message role changed", func() { req.Messages[3].Role = messages.MessageRoleUser }},
		{"tool nested enum mutated in place", func() { enum[0] = "tiny" }},
		{"tool nested property mutated in place", func() {
			toolSchema.Raw["properties"].(map[string]any)["size"].(map[string]any)["description"] = "updated desc"
		}},
		{"tool description mutated in place", func() { toolSchema.Raw["description"] = "pick size" }},
		{"tool schema switched to nil", func() { mutTool.schema = nil }},
		{"tool schema switched to nil raw", func() { mutTool.schema = &schema.ToolSchema{Raw: nil} }},
		{"tool added", func() {
			req.Tools = append(req.Tools, testTool{name: "extra", schema: schema.Tool("extra", "extra tool", nil)})
		}},
		{"tools reordered", func() {
			req.Tools[0], req.Tools[1] = req.Tools[1], req.Tools[0]
		}},
		{"tool removed", func() { req.Tools = req.Tools[:1] }},
		{"messages reordered", func() {
			req.Messages[0], req.Messages[1] = req.Messages[1], req.Messages[0]
		}},
		{"response schema mutated in place", func() {
			req.ResponseSchema.Raw["properties"].(map[string]any)["extra"] = map[string]any{"type": "string"}
		}},
		{"response schema strict flipped", func() { req.ResponseSchema.Strict = false }},
		{"model changed", func() { req.Model = "gpt-5.4-mini" }},
		{"temperature mutated in place", func() { *req.Temperature = 0.75 }},
		{"max tokens changed", func() { req.MaxTokens = 512 }},
		{"thinking effort changed", func() { req.ThinkingEffort = contract.EffortLevel(contract.LevelXHigh) }},
		{"compaction shrinks history", func() {
			// Grow first so compaction shrinks from a long history.
			for i := range 30 {
				req.Messages = append(req.Messages, messages.ChatMessage{
					Role: messages.MessageRoleTool, ToolCallID: fmt.Sprintf("c_%d", i), Content: strings.Repeat("x", 256),
				})
			}
			assertChatWireParity(t, req, true)
			req.Messages = []messages.ChatMessage{
				{Role: messages.MessageRoleSystem, Content: "system compacted"},
				{Role: messages.MessageRoleUser, Content: "summary of prior turns"},
			}
		}},
	}

	for _, m := range mutations {
		t.Run(m.name, func(t *testing.T) {
			m.apply()
			assertChatWireParity(t, req, true)
			after := encodeToBytes(t, prepareChatCompletionRequest(req).Streaming(true))
			if bytes.Equal(after, prev) {
				t.Fatalf("mutation %q reused stale wire JSON", m.name)
			}
			prev = after
		})
	}

	// Verify compaction reclaimed cached tail slots.
	rawLen := contract.WireSlotsFor[messages.ChatMessage](replay, contract.WireOpenAIChat).Len()
	wireLen := contract.WireSlotsFor[ChatMessage](replay, contract.WireOpenAIChatParam).Len()
	if rawLen != len(req.Messages) || wireLen != len(req.Messages) {
		t.Fatalf("cache slots not trimmed after compaction: raw=%d wire=%d want=%d", rawLen, wireLen, len(req.Messages))
	}
}

func TestChatWireCacheDoesNotFreezeCustomToolMarshaler(t *testing.T) {
	text := "version-1"
	req := &contract.CompletionRequest{
		Model:    "gpt-5.4",
		Replay:   &contract.ReplayCache{},
		Messages: messages.User("hi"),
		Tools: []tools.Tool{
			testTool{
				name: "custom",
				schema: &schema.ToolSchema{Raw: map[string]any{
					"title":       "custom",
					"description": "static",
					"properties":  map[string]any{"x": dynamicSchemaJSON{text: &text}},
				}},
			},
		},
	}

	first := encodeToBytes(t, prepareChatCompletionRequest(req).Streaming(true))
	if !bytes.Contains(first, []byte("version-1")) {
		t.Fatalf("missing initial custom marshaler output: %s", first)
	}
	text = "version-2"
	second := encodeToBytes(t, prepareChatCompletionRequest(req).Streaming(true))
	if !bytes.Contains(second, []byte("version-2")) || bytes.Equal(first, second) {
		t.Fatalf("custom marshaler tool schema was frozen: %s", second)
	}

	// Same check via BuildChatCompletionRequest (*ChatCompletionRequest path).
	text = "version-3"
	third := encodeToBytes(t, BuildChatCompletionRequest(req).Streaming(true))
	if !bytes.Contains(third, []byte("version-3")) {
		t.Fatalf("ChatCompletionRequest froze custom marshaler: %s", third)
	}
}

func TestChatCompletionRequestInPlaceMutationsInvalidate(t *testing.T) {
	replay := &contract.ReplayCache{}
	strict := true
	img := &ChatImageURL{URL: "https://example.com/a.png"}
	req := &ChatCompletionRequest{
		Model:  "deepseek-reasoner",
		replay: replay,
		Messages: []ChatMessage{
			{Role: "user", Content: []ChatContentPart{{Type: "image_url", ImageURL: img}}},
			{Role: "assistant", Content: "ok", ReasoningContent: "step 1"},
		},
		ResponseFormat: &ResponseFormat{
			Type: "json_schema",
			JSONSchema: &JSONSchemaSpec{
				Name:   "response",
				Schema: map[string]any{"type": "object"},
				Strict: &strict,
			},
		},
	}

	check := func(label string) {
		t.Helper()
		want, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("%s json.Marshal: %v", label, err)
		}
		got := encodeToBytes(t, req)
		assertJSONEqual(t, label+" mismatch", got, want)
	}

	check("initial")
	img.URL = "https://example.com/b.png"
	check("image url mutated in place")
	req.Messages[1].ReasoningContent = "step 2"
	check("reasoning_content mutated")
	strict = false
	check("response_format strict pointer mutated")
	req.Messages[1].Content = map[string]any{"custom": 42}
	check("non-standard content type")
}

func TestEncodeRequestBodyPreservesEmbeddedExtensionsAndNilPointers(t *testing.T) {
	type gatewayRequest struct {
		ChatCompletionRequest
		EnableThinking bool   `json:"enable_thinking"`
		SessionID      string `json:"session_id,omitempty"`
	}
	ext := &gatewayRequest{
		ChatCompletionRequest: ChatCompletionRequest{
			Model:    "qwen",
			Messages: []ChatMessage{{Role: "user", Content: "hi"}},
			Stream:   true,
		},
		EnableThinking: true,
		SessionID:      "sess_1",
	}
	want, err := json.Marshal(ext)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	got := encodeToBytes(t, ext)
	if !bytes.Equal(got, want) {
		t.Fatalf("embedded extension mismatch:\ngot:  %s\nwant: %s", got, want)
	}

	for _, nilBody := range []any{(*ChatCompletionRequest)(nil), (*preparedChatRequest)(nil)} {
		if got := string(encodeToBytes(t, nilBody)); got != "null" {
			t.Fatalf("typed nil %T encoded as %q, want null", nilBody, got)
		}
	}
}

func TestEncodeRequestBodyErrors(t *testing.T) {
	nan := math.NaN()
	if buf, err := encodeRequestBody(&ChatCompletionRequest{Model: "m", Temperature: &nan}); err == nil {
		putWireBuffer(buf)
		t.Fatal("expected error for NaN temperature")
	}
	if buf, err := encodeRequestBody(&ChatCompletionRequest{
		Model:    "m",
		Messages: []ChatMessage{{Role: "user", Content: func() {}}},
	}); err == nil {
		putWireBuffer(buf)
		t.Fatal("expected error for unmarshalable message content")
	}
	cycle := map[string]any{"type": "object"}
	cycle["self"] = cycle
	req := &contract.CompletionRequest{
		Model:  "m",
		Replay: &contract.ReplayCache{},
		Tools: []tools.Tool{testTool{name: "bad", schema: &schema.ToolSchema{Raw: map[string]any{
			"title":      "bad",
			"properties": map[string]any{"loop": cycle},
		}}}},
	}
	if buf, err := encodeRequestBody(prepareChatCompletionRequest(req)); err == nil {
		putWireBuffer(buf)
		t.Fatal("expected error for cyclic tool schema")
	}
}

func TestChatWireConcurrentRequests(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var parsed ChatCompletionRequest
		if err := json.Unmarshal(body, &parsed); err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\n", parsed.Model)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	provider := NewProvider("test-key", server.URL+"/v1")
	sharedReplay := &contract.ReplayCache{}
	sharedTools := []tools.Tool{
		testTool{name: "read_file", schema: schema.Tool("read_file", "read", schema.Params{"path": schema.S("p")}, "path")},
	}

	const workers = 12
	const turns = 15
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for id := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			replay := &contract.ReplayCache{}
			if workerID%2 == 0 {
				// Half the workers share one ReplayCache concurrently to stress mutex safety.
				replay = sharedReplay
			}
			msgs := []messages.ChatMessage{
				{Role: messages.MessageRoleSystem, Content: fmt.Sprintf("worker-%d-sys", workerID)},
				{Role: messages.MessageRoleUser, Content: "start"},
			}
			modelName := fmt.Sprintf("model-%d", workerID)
			for turn := range turns {
				if turn == 10 {
					// Simulate compaction mid-run.
					msgs = msgs[:2]
				}
				msgs = append(msgs,
					messages.ChatMessage{
						Role: messages.MessageRoleAssistant,
						ToolCalls: []messages.ChatMessageToolCall{
							{ID: fmt.Sprintf("c_%d_%d", workerID, turn), Name: "read_file", Arguments: `{"path":"x.go"}`},
						},
					},
					messages.ChatMessage{
						Role:       messages.MessageRoleTool,
						ToolCallID: fmt.Sprintf("c_%d_%d", workerID, turn),
						Content:    fmt.Sprintf("worker %d turn %d %s", workerID, turn, strings.Repeat("abc", 100)),
					},
				)
				req := &contract.CompletionRequest{
					Model:    modelName,
					Messages: msgs,
					Tools:    sharedTools,
					Replay:   replay,
				}
				var gotContent string
				for ev := range provider.ChatCompletionStream(context.Background(), req, messages.NewStreamProcessor()) {
					if ev == nil {
						continue
					}
					if ev.Type == messages.EventTypeError {
						errCh <- fmt.Errorf("worker %d turn %d: %w", workerID, turn, ev.Error)
						return
					}
					if ev.Type == messages.EventTypeComplete && ev.Message != nil {
						gotContent = ev.Message.Content
					}
				}
				if gotContent != modelName {
					errCh <- fmt.Errorf("worker %d turn %d: content=%q want=%q", workerID, turn, gotContent, modelName)
					return
				}
			}
		}(id)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

type asyncCloseTransport struct {
	attempts    atomic.Int32
	bodies      [][]byte
	mu          sync.Mutex
	closeWG     sync.WaitGroup
	skipClose   bool
	failFirst   bool
	wantPayload []byte
}

func (rt *asyncCloseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	attempt := rt.attempts.Add(1)
	if req.ContentLength != int64(len(rt.wantPayload)) {
		return nil, fmt.Errorf("attempt %d: ContentLength=%d want=%d", attempt, req.ContentLength, len(rt.wantPayload))
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	rt.mu.Lock()
	rt.bodies = append(rt.bodies, body)
	rt.mu.Unlock()

	if !rt.skipClose {
		// Close req.Body asynchronously after RoundTrip returns, matching
		// net/http.RoundTripper's documented allowance.
		rt.closeWG.Add(1)
		go func(rc io.ReadCloser) {
			defer rt.closeWG.Done()
			time.Sleep(2 * time.Millisecond)
			// Calling Close twice must remain idempotent.
			_ = rc.Close()
			_ = rc.Close()
		}(req.Body)
	}

	if rt.failFirst && attempt == 1 {
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Retry-After-Ms": []string{"1"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"retry","type":"rate_limit_error"}}`)),
		}, nil
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)),
	}, nil
}

func TestPooledPayloadAsyncBodyCloseAndRetry(t *testing.T) {
	req := &contract.CompletionRequest{
		Model:  "gpt-5.4",
		Replay: &contract.ReplayCache{},
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleSystem, Content: "sys"},
			{Role: messages.MessageRoleUser, Content: strings.Repeat("payload ", 2048)},
		},
	}
	baseline, err := json.Marshal(BuildChatCompletionRequest(req).Streaming(false))
	if err != nil {
		t.Fatal(err)
	}
	wantPayload := encodeToBytes(t, prepareChatCompletionRequest(req).Streaming(false))
	assertJSONEqual(t, "pooled payload baseline", wantPayload, baseline)

	t.Run("retry with async body close", func(t *testing.T) {
		rt := &asyncCloseTransport{failFirst: true, wantPayload: wantPayload}
		client := NewClient("key", "http://example.invalid/v1", WithHTTPClient(&http.Client{Transport: rt}))
		resp, err := client.CreateChatCompletion(context.Background(), prepareChatCompletionRequest(req))
		if err != nil {
			t.Fatalf("CreateChatCompletion: %v", err)
		}
		if resp.Choices[0].Message.Content != "ok" {
			t.Fatalf("unexpected content: %+v", resp)
		}
		rt.closeWG.Wait()
		if got := rt.attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
		for i, body := range rt.bodies {
			if !bytes.Equal(body, wantPayload) {
				t.Fatalf("attempt %d body mismatch", i+1)
			}
		}
	})

	t.Run("transport that skips req.Body.Close stays race-free", func(t *testing.T) {
		rt := &asyncCloseTransport{skipClose: true, wantPayload: wantPayload}
		client := NewClient("key", "http://example.invalid/v1", WithHTTPClient(&http.Client{Transport: rt}))
		if _, err := client.CreateChatCompletion(context.Background(), prepareChatCompletionRequest(req)); err != nil {
			t.Fatalf("CreateChatCompletion: %v", err)
		}
	})
}

func TestStreamChatReusedChunkEnvelopeIsolation(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"cmpl-1","model":"m","choices":[{"delta":{"reasoning":"r1","content":"a","tool_calls":[{"index":0,"id":"call_1","function":{"name":"f","arguments":"{\"k\":"}}]},"finish_reason":""}]}`,
		`data: {"choices":[{"delta":{"content":"b","tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
		`data: {"choices":null}`,
		`data: {"choices":[{"delta":{"content":"c"},"finish_reason":"tool_calls"}]}`,
		`data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}`,
		`data: [DONE]`,
		``,
	}, "\n\n")

	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	})

	var gotReasoning, gotContent strings.Builder
	var finalMsg *messages.ChatMessage
	events := contract.RunStream(context.Background(), 0, 0, messages.NewStreamProcessor(), NewChatAdapter(), func(ctx context.Context, core *streaming.StreamingCore) {
		if err := StreamChat(ctx, client, &ChatCompletionRequest{Model: "m"}, core); err != nil {
			core.EmitError(err)
		}
	})
	for ev := range events {
		if ev == nil {
			continue
		}
		switch ev.Type {
		case messages.EventTypeError:
			t.Fatalf("stream error: %v", ev.Error)
		case messages.EventTypeReasoning:
			gotReasoning.WriteString(ev.Content)
		case messages.EventTypeContent:
			gotContent.WriteString(ev.Content)
		case messages.EventTypeComplete:
			finalMsg = ev.Message
		}
	}
	if gotReasoning.String() != "r1" {
		t.Fatalf("reasoning = %q, want r1 (stale reasoning leaked?)", gotReasoning.String())
	}
	if gotContent.String() != "abc" {
		t.Fatalf("content = %q, want abc", gotContent.String())
	}
	if finalMsg == nil || len(finalMsg.ToolCalls) != 1 {
		t.Fatalf("final message = %+v, want 1 tool call", finalMsg)
	}
	tc := finalMsg.ToolCalls[0]
	if tc.ID != "call_1" || tc.Name != "f" || tc.Arguments != `{"k":1}` {
		t.Fatalf("tool call = %+v", tc)
	}
	if finalMsg.GetInputTokens() != 10 || finalMsg.GetOutputTokens() != 5 {
		t.Fatalf("usage = (%d, %d), want (10, 5)", finalMsg.GetInputTokens(), finalMsg.GetOutputTokens())
	}
}

func TestChatReplayCacheCleanupAndBounds(t *testing.T) {
	// Exercise GC cleanup of a short-lived ReplayCache.
	func() {
		r := &contract.ReplayCache{}
		req := &contract.CompletionRequest{
			Model:    "m",
			Replay:   r,
			Messages: messages.User("hello"),
		}
		_ = encodeToBytes(t, prepareChatCompletionRequest(req))
	}()
	runtime.GC()
	runtime.GC()

	// Exercise byte bound when a conversation exceeds maxChatReplayCacheBytes.
	r := &contract.ReplayCache{}
	huge := strings.Repeat("z", 9<<20) // 9 MiB each; 4 messages = 36 MiB > 32 MiB cap
	req := &contract.CompletionRequest{
		Model:  "m",
		Replay: r,
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleTool, ToolCallID: "1", Content: huge},
			{Role: messages.MessageRoleTool, ToolCallID: "2", Content: huge},
			{Role: messages.MessageRoleTool, ToolCallID: "3", Content: huge},
			{Role: messages.MessageRoleTool, ToolCallID: "4", Content: huge},
		},
	}
	buf, err := encodeRequestBody(prepareChatCompletionRequest(req))
	if err != nil {
		t.Fatalf("encodeRequestBody: %v", err)
	}
	putWireBuffer(buf)

	retained := contract.WireSlotsFor[messages.ChatMessage](r, contract.WireOpenAIChat).Bytes()
	if retained > contract.MaxWireCacheBytes {
		t.Fatalf("retained cache bytes = %d, exceeds limit %d", retained, contract.MaxWireCacheBytes)
	}
}

func TestResponsesWireParityAndInvalidation(t *testing.T) {
	replay := &contract.ReplayCache{}
	temp := float32(0.4)
	req := &contract.CompletionRequest{
		Model:          "gpt-5.4",
		MaxTokens:      512,
		Temperature:    &temp,
		PromptCacheKey: "sess-1",
		ServiceTier:    ServiceTierPriority,
		Capabilities:   &contract.ModelCapabilities{ServiceTiers: []string{ServiceTierPriority}},
		Replay:         replay,
		Tools: []tools.Tool{
			testTool{
				name:   "read_file",
				schema: schema.Tool("read_file", "Read a file", schema.Params{"path": schema.S("p")}, "path"),
			},
		},
		Messages: []messages.ChatMessage{
			{Role: messages.MessageRoleSystem, Content: "System <rules> & guidance"},
			{Role: messages.MessageRoleUser, Content: "Check file"},
			{
				Role:       messages.MessageRoleAssistant,
				StopReason: messages.StopReasonToolUse,
				TextBlocks: []messages.AssistantText{{ID: "b0", Phase: messages.PhaseCommentary, Text: "Checking"}},
				ToolCalls:  []messages.ChatMessageToolCall{{ID: "call_1", Name: "read_file", Arguments: `{"path":"a.go"}`}},
				Metadata: map[string]any{
					ResponsesReasoningModelKey: "gpt-5.4",
					ResponsesReasoningItemsKey: []map[string]any{{
						"id":                "rs_1",
						"type":              "reasoning",
						"encrypted_content": "ENC_BLOB_1",
						"summary":           []map[string]any{{"type": "summary_text", "text": "thinking"}},
					}},
				},
			},
			{Role: messages.MessageRoleTool, ToolCallID: "call_1", Content: "package main"},
			{Role: messages.MessageRoleTool, ToolCallID: "orphan_call", Content: "ignored"},
		},
	}

	assertParity := func(label string) {
		t.Helper()
		for _, stream := range []bool{false, true} {
			want, err := json.Marshal(BuildResponsesRequest(req).Streaming(stream))
			if err != nil {
				t.Fatalf("%s json.Marshal: %v", label, err)
			}
			got := encodeToBytes(t, prepareResponsesRequest(req).Streaming(stream))
			assertJSONEqual(t, fmt.Sprintf("%s (stream=%v)", label, stream), got, want)
		}
	}

	assertParity("cold")
	assertParity("warm")

	// Model switch must drop model-locked encrypted reasoning items.
	req.Model = "gpt-5.4-mini"
	assertParity("model switch")

	// Mutating encrypted reasoning metadata in place must invalidate.
	req.Model = "gpt-5.4"
	req.Messages[2].Metadata[ResponsesReasoningItemsKey].([]map[string]any)[0]["encrypted_content"] = "ENC_BLOB_2"
	assertParity("in-place reasoning mutation")

	// Removing assistant tool call must invalidate following tool output (emitted flips false).
	req.Messages[2].ToolCalls = nil
	assertParity("tool call removed")
}

func makeBenchmarkTools() []tools.Tool {
	specs := []struct {
		name, desc string
		params     schema.Params
		req        []string
	}{
		{"read_file", "Read a bounded section of a local text file as numbered lines or raw bytes.", schema.Params{
			"path":        schema.S("Filesystem path of the file to read"),
			"offset":      schema.Int("1-based starting line"),
			"limit":       schema.Int("Maximum lines"),
			"query":       schema.S("Optional literal search"),
			"byte_offset": schema.Int("0-based byte position"),
		}, []string{"path"}},
		{"edit_file", "Apply a targeted text replacement inside a local file.", schema.Params{
			"path":    schema.S("Filesystem path"),
			"old_str": schema.S("Exact text to replace"),
			"new_str": schema.S("Replacement text"),
		}, []string{"path", "old_str", "new_str"}},
		{"write_file", "Create or overwrite a local file.", schema.Params{
			"path":    schema.S("Filesystem path"),
			"content": schema.S("File contents"),
		}, []string{"path", "content"}},
		{"list_dir", "List entries inside a directory.", schema.Params{
			"path":  schema.S("Directory path"),
			"depth": schema.Int("Maximum depth"),
		}, []string{"path"}},
		{"bash", "Run a shell command in the workspace.", schema.Params{
			"command": schema.S("Shell command to execute"),
			"timeout": schema.Int("Timeout in seconds"),
		}, []string{"command"}},
		{"view_image", "Load an image file into context.", schema.Params{
			"path": schema.S("Image file path"),
		}, []string{"path"}},
		{"read_artifact", "Read a stored artifact.", schema.Params{
			"id":     schema.S("Artifact identifier"),
			"offset": schema.Int("Starting line"),
			"limit":  schema.Int("Line count"),
		}, []string{"id"}},
		{"list_artifacts", "List stored artifacts.", schema.Params{}, nil},
		{"read_transcript", "Read prior session transcript.", schema.Params{
			"offset": schema.Int("Message offset"),
			"limit":  schema.Int("Message count"),
		}, nil},
		{"skill_activate", "Activate a workspace skill.", schema.Params{
			"name": schema.S("Skill name"),
		}, []string{"name"}},
		{"skill_read_file", "Read a file from an active skill.", schema.Params{
			"skill": schema.S("Skill name"),
			"path":  schema.S("Relative file path"),
		}, []string{"skill", "path"}},
		{"noop", "No-op tool for benchmarking.", schema.Params{
			"value": schema.S("Echo value"),
		}, nil},
	}
	out := make([]tools.Tool, 0, len(specs))
	for _, s := range specs {
		out = append(out, testTool{
			name:   s.name,
			schema: schema.Tool(s.name, s.desc, s.params, s.req...),
		})
	}
	return out
}

func makeBenchmarkHistory(turns int, toolOutput string) []messages.ChatMessage {
	msgs := make([]messages.ChatMessage, 0, 2+turns*2)
	msgs = append(msgs,
		messages.ChatMessage{Role: messages.MessageRoleSystem, Content: strings.Repeat("You are a helpful coding assistant. Follow workspace rules carefully.\n", 20)},
		messages.ChatMessage{Role: messages.MessageRoleUser, Content: "Inspect the repository and summarize the architecture."},
	)
	for i := range turns {
		callID := fmt.Sprintf("call_%04d", i)
		msgs = append(msgs,
			messages.ChatMessage{
				Role: messages.MessageRoleAssistant,
				ToolCalls: []messages.ChatMessageToolCall{
					{ID: callID, Name: "read_file", Arguments: fmt.Sprintf(`{"path":"pkg/file_%04d.go","offset":1,"limit":200}`, i)},
				},
			},
			messages.ChatMessage{
				Role:       messages.MessageRoleTool,
				ToolCallID: callID,
				Content:    fmt.Sprintf("// file %04d\n%s", i, toolOutput),
			},
		)
	}
	return msgs
}

// BenchmarkChatCompletion400Turns measures the cumulative cost of encoding
// turns 1..400 of a growing conversation (802 messages at turn 400), matching
// the 32:noop:400 and 32:file:400 swarm throughput profiles.
func BenchmarkChatCompletion400Turns(b *testing.B) {
	file6k := strings.Repeat("func process(ctx context.Context, input string) (string, error) { return \"ok <\" + input + \">\", nil }\n", 64) // ~6.5 KB with quotes & HTML chars
	benchTools := makeBenchmarkTools()

	workloads := []struct {
		name   string
		output string
	}{
		{"noop", "ok"},
		{"file6k", file6k},
	}

	const totalTurns = 400
	for _, wl := range workloads {
		fullHistory := makeBenchmarkHistory(totalTurns, wl.output)
		b.Run(wl.name, func(b *testing.B) {
			b.Run("baseline_marshal", func(b *testing.B) {
				b.ReportAllocs()
				var sink int
				for b.Loop() {
					for turn := 1; turn <= totalTurns; turn++ {
						req := &contract.CompletionRequest{
							Model:    "gpt-5.4",
							Messages: fullHistory[:2+turn*2],
							Tools:    benchTools,
						}
						raw, err := json.Marshal(BuildChatCompletionRequest(req).Streaming(true))
						if err != nil {
							b.Fatal(err)
						}
						sink += len(raw)
					}
				}
				_ = sink
			})

			b.Run("chat_req_cached", func(b *testing.B) {
				b.ReportAllocs()
				var sink int
				for b.Loop() {
					replay := &contract.ReplayCache{}
					for turn := 1; turn <= totalTurns; turn++ {
						req := &contract.CompletionRequest{
							Model:    "gpt-5.4",
							Messages: fullHistory[:2+turn*2],
							Tools:    benchTools,
							Replay:   replay,
						}
						buf, err := encodeRequestBody(BuildChatCompletionRequest(req).Streaming(true))
						if err != nil {
							b.Fatal(err)
						}
						sink += buf.Len()
						putWireBuffer(buf)
					}
				}
				_ = sink
			})

			b.Run("prepared_cached", func(b *testing.B) {
				b.ReportAllocs()
				var sink int
				for b.Loop() {
					replay := &contract.ReplayCache{}
					for turn := 1; turn <= totalTurns; turn++ {
						req := &contract.CompletionRequest{
							Model:    "gpt-5.4",
							Messages: fullHistory[:2+turn*2],
							Tools:    benchTools,
							Replay:   replay,
						}
						buf, err := encodeRequestBody(prepareChatCompletionRequest(req).Streaming(true))
						if err != nil {
							b.Fatal(err)
						}
						sink += buf.Len()
						putWireBuffer(buf)
					}
				}
				_ = sink
			})
		})
	}
}

// BenchmarkChatCompletionTurn400 isolates steady-state per-turn encoding at
// turn 400 (802 messages, ~2.6 MB wire JSON) when 2 new messages are appended.
func BenchmarkChatCompletionTurn400(b *testing.B) {
	file6k := strings.Repeat("func process(ctx context.Context, input string) (string, error) { return \"ok <\" + input + \">\", nil }\n", 64)
	benchTools := makeBenchmarkTools()
	history := makeBenchmarkHistory(400, file6k)

	b.Run("baseline_marshal", func(b *testing.B) {
		req := &contract.CompletionRequest{Model: "gpt-5.4", Messages: history, Tools: benchTools}
		b.ReportAllocs()
		for b.Loop() {
			raw, err := json.Marshal(BuildChatCompletionRequest(req).Streaming(true))
			if err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(len(raw)))
		}
	})

	b.Run("prepared_cached_steady", func(b *testing.B) {
		replay := &contract.ReplayCache{}
		req := &contract.CompletionRequest{Model: "gpt-5.4", Messages: history, Tools: benchTools, Replay: replay}
		// Warm prefix and wire buffer pool.
		buf, err := encodeRequestBody(prepareChatCompletionRequest(req).Streaming(true))
		if err != nil {
			b.Fatal(err)
		}
		b.SetBytes(int64(buf.Len()))
		putWireBuffer(buf)

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			buf, err := encodeRequestBody(prepareChatCompletionRequest(req).Streaming(true))
			if err != nil {
				b.Fatal(err)
			}
			putWireBuffer(buf)
		}
	})
}
