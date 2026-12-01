package ollama

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
)

// TestOllamaDefaultsToStreaming: a zero CompletionRequest.StreamMode means
// streaming, per the interface contract; the outgoing Ollama request must say
// stream:true and the stream must still complete with the full content.
func TestOllamaDefaultsToStreaming(t *testing.T) {
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &gotBody)
		w.Write([]byte(
			`{"message":{"role":"assistant","content":"hi"},"done":false}` + "\n" +
				`{"message":{"role":"assistant","content":""},"done":true,"prompt_eval_count":1,"eval_count":2}` + "\n"))
	}))
	t.Cleanup(server.Close)

	client := NewProvider(server.URL, "")
	events := client.ChatCompletionStream(context.Background(), &contract.CompletionRequest{
		Model:     "test-model",
		Messages:  messages.User("hello"),
		MaxTokens: 16,
	}, messages.NewStreamProcessor())

	var complete *messages.ChatMessage
	for event := range events {
		switch event.Type {
		case messages.EventTypeError:
			t.Fatalf("stream error: %v", event.Error)
		case messages.EventTypeComplete:
			complete = event.Message
		}
	}

	if gotBody["stream"] != true {
		t.Errorf("request stream = %v, want true", gotBody["stream"])
	}
	if complete == nil || complete.Content != "hi" {
		t.Fatalf("complete = %#v, want content %q", complete, "hi")
	}
}

func collectOllamaStream(t *testing.T, server *httptest.Server, req *contract.CompletionRequest) (complete *messages.ChatMessage, reasoning []string) {
	t.Helper()
	client := NewProvider(server.URL, "")
	// The common processor preserves reasoning events.
	for event := range client.ChatCompletionStream(context.Background(), req, messages.NewStreamProcessor()) {
		switch event.Type {
		case messages.EventTypeError:
			t.Fatalf("stream error: %v", event.Error)
		case messages.EventTypeReasoning:
			reasoning = append(reasoning, event.Content)
		case messages.EventTypeComplete:
			complete = event.Message
		}
	}
	if complete == nil {
		t.Fatal("stream ended without a complete event")
	}
	return complete, reasoning
}

// TestOllamaThinkingWithoutThinkingChunksKeepsContent: with thinking on, a
// model that answers without ever emitting a thinking field must not be
// silenced. Content seen before any thinking chunk is held and flushed at
// the end.
func TestOllamaThinkingWithoutThinkingChunksKeepsContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(
			`{"message":{"role":"assistant","content":"hi "},"done":false}` + "\n" +
				`{"message":{"role":"assistant","content":"there"},"done":false}` + "\n" +
				`{"message":{"role":"assistant","content":""},"done":true,"prompt_eval_count":1,"eval_count":2}` + "\n"))
	}))
	t.Cleanup(server.Close)

	complete, _ := collectOllamaStream(t, server, &contract.CompletionRequest{
		Model:          "test-model",
		Messages:       messages.User("say hi"),
		MaxTokens:      16,
		ThinkingEffort: contract.EffortLevel(contract.LevelHigh),
	})
	if complete.Content != "hi there" {
		t.Fatalf("content = %q, want %q", complete.Content, "hi there")
	}
}

// TestOllamaThinkingDropsContentRepeatedAfterThinking: content that arrives
// before the thinking chunk is the duplicate some models emit; only what
// follows thinking is the answer.
func TestOllamaThinkingDropsContentRepeatedAfterThinking(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(
			`{"message":{"role":"assistant","content":"early"},"done":false}` + "\n" +
				`{"message":{"role":"assistant","thinking":"hmm"},"done":false}` + "\n" +
				`{"message":{"role":"assistant","content":"answer"},"done":false}` + "\n" +
				`{"message":{"role":"assistant","content":""},"done":true,"prompt_eval_count":1,"eval_count":2}` + "\n"))
	}))
	t.Cleanup(server.Close)

	complete, reasoning := collectOllamaStream(t, server, &contract.CompletionRequest{
		Model:          "test-model",
		Messages:       messages.User("think"),
		MaxTokens:      16,
		ThinkingEffort: contract.EffortLevel(contract.LevelHigh),
	})
	if complete.Content != "answer" {
		t.Fatalf("content = %q, want %q", complete.Content, "answer")
	}
	if len(reasoning) != 1 || reasoning[0] != "hmm" {
		t.Fatalf("reasoning = %q, want [hmm]", reasoning)
	}
}

// TestOllamaStreamedToolCallsAccumulate: Ollama emits each parsed tool call
// in its own chunk. The completed message must carry all of them, numbered
// across the stream.
func TestOllamaStreamedToolCallsAccumulate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(
			`{"message":{"role":"assistant","tool_calls":[{"function":{"name":"a","arguments":{"x":1}}}]},"done":false}` + "\n" +
				`{"message":{"role":"assistant","tool_calls":[{"function":{"name":"b","arguments":{"y":2}}}]},"done":false}` + "\n" +
				`{"message":{"role":"assistant","content":""},"done":true,"prompt_eval_count":1,"eval_count":2}` + "\n"))
	}))
	t.Cleanup(server.Close)

	complete, _ := collectOllamaStream(t, server, &contract.CompletionRequest{
		Model:     "test-model",
		Messages:  messages.User("call both"),
		MaxTokens: 16,
	})
	if complete.StopReason != messages.StopReasonToolUse {
		t.Fatalf("stop reason = %q, want %q", complete.StopReason, messages.StopReasonToolUse)
	}
	if len(complete.ToolCalls) != 2 {
		t.Fatalf("tool calls = %+v, want 2", complete.ToolCalls)
	}
	if complete.ToolCalls[0].Name != "a" || complete.ToolCalls[1].Name != "b" {
		t.Fatalf("tool call order = %q, %q", complete.ToolCalls[0].Name, complete.ToolCalls[1].Name)
	}
	if complete.ToolCalls[0].ID == complete.ToolCalls[1].ID {
		t.Fatalf("synthetic IDs collide: %q", complete.ToolCalls[0].ID)
	}
}

// TestOllamaSendsSchemaAsFormat: a response schema goes to the server as the
// format object itself, so decoding is constrained to it rather than to
// "any JSON".
func TestOllamaSendsSchemaAsFormat(t *testing.T) {
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &gotBody)
		w.Write([]byte(
			`{"message":{"role":"assistant","content":"{\"name\":\"x\"}"},"done":false}` + "\n" +
				`{"message":{"role":"assistant","content":""},"done":true}` + "\n"))
	}))
	t.Cleanup(server.Close)

	responseSchema := &schema.Schema{Raw: map[string]any{
		"type":       "object",
		"required":   []any{"name"},
		"properties": map[string]any{"name": map[string]any{"type": "string"}},
	}}
	complete, _ := collectOllamaStream(t, server, &contract.CompletionRequest{
		Model:          "test-model",
		Messages:       messages.User("name something"),
		MaxTokens:      16,
		ResponseSchema: responseSchema,
	})
	if complete.Content != `{"name":"x"}` {
		t.Fatalf("content = %q", complete.Content)
	}
	format, ok := gotBody["format"].(map[string]any)
	if !ok {
		t.Fatalf("format = %#v, want the schema object", gotBody["format"])
	}
	if format["type"] != "object" {
		t.Fatalf("format type = %v", format["type"])
	}
	props, _ := format["properties"].(map[string]any)
	if _, ok := props["name"]; !ok {
		t.Fatalf("format lacks the schema's properties: %#v", format)
	}
	// The prompt still describes the schema for the model.
	msgs, _ := gotBody["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatal("no messages sent")
	}
	first, _ := msgs[0].(map[string]any)
	if first["role"] != "system" || !strings.Contains(first["content"].(string), `"name"`) {
		t.Fatalf("first message = %#v, want a system prompt describing the schema", first)
	}
}

// TestOllamaStreamEndingBeforeDoneIsAnError: a stream that closes without
// its done chunk was cut off upstream; the partial reply must surface as an
// error, not as a completed turn.
func TestOllamaStreamEndingBeforeDoneIsAnError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"message":{"role":"assistant","content":"partial"},"done":false}` + "\n"))
	}))
	t.Cleanup(server.Close)

	client := NewProvider(server.URL, "")
	var errEvent error
	var complete *messages.ChatMessage
	for event := range client.ChatCompletionStream(context.Background(), &contract.CompletionRequest{
		Model: "test-model", Messages: messages.User("hello"), MaxTokens: 16,
	}, messages.NewStreamProcessor()) {
		switch event.Type {
		case messages.EventTypeError:
			errEvent = event.Error
		case messages.EventTypeComplete:
			complete = event.Message
		}
	}
	if errEvent == nil || !strings.Contains(errEvent.Error(), "terminal event") {
		t.Fatalf("error = %v, want the early-end error", errEvent)
	}
	if complete != nil && complete.StopReason != messages.StopReasonError {
		t.Fatalf("a cut-off stream completed as %+v", complete)
	}
}

// TestMessagesToOllamaReplaysCallIDsAndIndexes: replayed tool calls keep the
// server's IDs (even ones spelled call_…), number their position, and the
// tool response echoes the call ID; polly's synthetic IDs stay internal.
func TestMessagesToOllamaReplaysCallIDsAndIndexes(t *testing.T) {
	msgs := []messages.ChatMessage{
		{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{
			{ID: "call_native9", Name: "a", Arguments: `{"x":1}`},
			{ID: "ollama_call_0123abcd_1", Name: "b", Arguments: `{}`},
		}},
		{Role: messages.MessageRoleTool, ToolCallID: "call_native9", ToolName: "a", Content: "ok"},
		{Role: messages.MessageRoleTool, ToolCallID: "ollama_call_0123abcd_1", ToolName: "b", Content: "ok"},
	}
	out := messagesToOllama(msgs)
	if len(out) != 3 {
		t.Fatalf("%d messages, want 3", len(out))
	}
	calls := out[0].ToolCalls
	if len(calls) != 2 || calls[0].ID != "call_native9" || calls[1].ID != "" {
		t.Fatalf("replayed calls = %+v", calls)
	}
	if calls[0].Function.Index != 0 || calls[1].Function.Index != 1 {
		t.Fatalf("indexes = %d, %d, want 0, 1", calls[0].Function.Index, calls[1].Function.Index)
	}
	if out[1].Role != "tool" || out[1].ToolCallID != "call_native9" || out[1].ToolName != "a" {
		t.Fatalf("tool response = %+v", out[1])
	}
	if out[2].ToolCallID != "" {
		t.Fatalf("synthetic ID leaked into a tool response: %+v", out[2])
	}
}

func TestOllamaZeroMaxTokensOmitsNumPredict(t *testing.T) {
	for _, tc := range []struct {
		name      string
		maxTokens int
		wantSet   bool
		wantVal   float64
	}{
		{name: "zero omits num_predict", maxTokens: 0, wantSet: false},
		{name: "positive sends num_predict", maxTokens: 64, wantSet: true, wantVal: 64},
		{name: "negative sentinel sends num_predict", maxTokens: -1, wantSet: true, wantVal: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(body, &gotBody)
				_, _ = w.Write([]byte(
					`{"message":{"role":"assistant","content":"ok"},"done":false}` + "\n" +
						`{"message":{"role":"assistant","content":""},"done":true,"prompt_eval_count":1,"eval_count":1}` + "\n"))
			}))
			t.Cleanup(server.Close)

			collectOllamaStream(t, server, &contract.CompletionRequest{
				Model:     "test-model",
				Messages:  messages.User("hi"),
				MaxTokens: tc.maxTokens,
			})
			opts, _ := gotBody["options"].(map[string]any)
			val, present := opts["num_predict"]
			if present != tc.wantSet {
				t.Fatalf("num_predict present = %v (val=%v), want %v (options=%v)", present, val, tc.wantSet, opts)
			}
			if tc.wantSet && val != tc.wantVal {
				t.Fatalf("num_predict = %v, want %v", val, tc.wantVal)
			}
		})
	}
}

func TestMessagesToOllama_BoundedContentAndTextParts(t *testing.T) {
	msgs := []messages.ChatMessage{
		{
			Role:    messages.MessageRoleUser,
			Content: "bounded user prompt",
			Parts:   []messages.ContentPart{{Type: "artifact", FileName: "message.txt"}},
		},
		{
			Role: messages.MessageRoleAssistant,
			Parts: []messages.ContentPart{
				{Type: "text", Text: "Checking now."},
				{Type: "text", Text: " Tool call c1 (lookup): {}"},
			},
		},
		{
			Role:    messages.MessageRoleAssistant,
			Content: "bounded assistant reply",
			Parts:   []messages.ContentPart{{Type: "artifact", FileName: "message.txt"}},
		},
	}

	out := messagesToOllama(msgs)
	if len(out) != 3 {
		t.Fatalf("messages len = %d, want 3", len(out))
	}
	if out[0].Content != "bounded user prompt" {
		t.Fatalf("bounded user content = %q, want %q", out[0].Content, "bounded user prompt")
	}
	if out[1].Content != "Checking now. Tool call c1 (lookup): {}" {
		t.Fatalf("assistant parts content = %q, want %q", out[1].Content, "Checking now. Tool call c1 (lookup): {}")
	}
	if out[2].Content != "bounded assistant reply" {
		t.Fatalf("bounded assistant content = %q, want %q", out[2].Content, "bounded assistant reply")
	}
}
