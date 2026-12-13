package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
	"github.com/alexschlessinger/pollytool/tools"
)

// reloadMessage returns msg as a session store hands it back: through JSON,
// where metadata lists come back as []any.
func reloadMessage(t *testing.T, msg messages.ChatMessage) messages.ChatMessage {
	t.Helper()
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	var reloaded messages.ChatMessage
	if err := json.Unmarshal(raw, &reloaded); err != nil {
		t.Fatal(err)
	}
	return reloaded
}

// TestSignedThinkingReplaysWhateverItsText: the API returns signed thinking
// blocks whose text is empty, and each later block's signature records the
// one before it, so a signed block goes back in its place with its thinking
// field present. Unsigned thinking still stays out.
func TestSignedThinkingReplaysWhateverItsText(t *testing.T) {
	msg := messages.ChatMessage{
		Role:    messages.MessageRoleAssistant,
		Content: "answer",
		Metadata: map[string]any{ThinkingBlocksKey: []map[string]any{
			{"type": "thinking", "thinking": "plan", "signature": "sig-0"},
			{"type": "thinking", "thinking": "", "signature": "sig-1"},
			{"type": "thinking", "thinking": "unsigned"},
			{"type": "redacted_thinking", "data": "opaque"},
			{"type": "thinking", "signature": "sig-2"},
		}},
	}
	const want = `[{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"plan","signature":"sig-0"},` +
		`{"type":"thinking","thinking":"","signature":"sig-1"},` +
		`{"type":"redacted_thinking","data":"opaque"},` +
		`{"type":"thinking","thinking":"","signature":"sig-2"},` +
		`{"type":"text","text":"answer"}]}]`
	for _, reloaded := range []bool{false, true} {
		if reloaded {
			msg = reloadMessage(t, msg)
		}
		params, _ := messagesToParams([]messages.ChatMessage{msg}, nil)
		got, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("reloaded=%v: replayed\n%s\nwant\n%s", reloaded, got, want)
		}
	}
}

// TestThinkingRoundTripsAsReturned: an assistant turn goes back to the API as
// the API returned it, through a stored and reloaded session. The reply opens
// with a thinking block that has a signature and no text: every block under
// the default display, "omitted", and one that can come back under any.
func TestThinkingRoundTripsAsReturned(t *testing.T) {
	const returned = `[{"type":"thinking","thinking":"","signature":"sig-empty"},` +
		`{"type":"thinking","thinking":"weigh it","signature":"sig-text"},` +
		`{"type":"redacted_thinking","data":"opaque"},` +
		`{"type":"text","text":"done"}]`
	streamed := "data: " + strings.Join([]string{
		`{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":5}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-empty"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"weigh "}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"it"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"sig-text"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"redacted_thinking","data":"opaque"}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"content_block_start","index":3,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":3,"delta":{"type":"text_delta","text":"done"}}`,
		`{"type":"content_block_stop","index":3}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
		`{"type":"message_stop"}`,
	}, "\n\ndata: ") + "\n\n"
	const buffered = `{"id":"msg_1","role":"assistant","content":` + returned + `,"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}}`

	for _, mode := range []contract.StreamMode{contract.Streaming, contract.Buffered} {
		name := "buffered"
		if mode == contract.Streaming {
			name = "streaming"
		}
		t.Run(name, func(t *testing.T) {
			var bodies [][]byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				bodies = append(bodies, raw)
				if mode == contract.Streaming {
					w.Header().Set("Content-Type", "text/event-stream")
					w.Write([]byte(streamed))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(buffered))
			}))
			defer srv.Close()

			p := NewProvider("test-key", srv.URL)
			history := []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "first"}}
			ask := func() *messages.ChatMessage {
				t.Helper()
				reply, err := contract.Complete(context.Background(), p, &contract.CompletionRequest{
					Model:          "claude-fable-5-2",
					MaxTokens:      4096,
					ThinkingEffort: contract.EffortLevel(contract.LevelMedium),
					Messages:       history,
					StreamMode:     mode,
				})
				if err != nil || reply.GetContent() != "done" {
					t.Fatalf("reply = %+v, err = %v", reply, err)
				}
				return reply
			}
			history = append(history, reloadMessage(t, *ask()), messages.ChatMessage{Role: messages.MessageRoleUser, Content: "second"})
			ask()

			if len(bodies) != 2 {
				t.Fatalf("requests = %d, want 2", len(bodies))
			}
			var sent struct {
				Messages []struct {
					Role    string          `json:"role"`
					Content json.RawMessage `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(bodies[1], &sent); err != nil {
				t.Fatal(err)
			}
			if len(sent.Messages) != 3 || sent.Messages[1].Role != "assistant" {
				t.Fatalf("second request messages = %s", bodies[1])
			}
			if got := string(sent.Messages[1].Content); got != returned {
				t.Fatalf("assistant turn went back as\n%s\nwant it as returned\n%s", got, returned)
			}
		})
	}
}

// TestThinkingResetStopsEarlierReplay: a reply that carries thinkingResetKey
// answered a request resent without the thinking before it, so requests
// leave that thinking out for good and replay what was produced from the
// latest such reply on.
func TestThinkingResetStopsEarlierReplay(t *testing.T) {
	turn := func(text, signature string, reset bool) messages.ChatMessage {
		msg := messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: text, Metadata: map[string]any{}}
		if signature != "" {
			msg.Metadata[ThinkingBlocksKey] = []map[string]any{
				{"type": "thinking", "thinking": "", "signature": signature},
				{"type": "redacted_thinking", "data": "data-" + signature},
			}
		}
		if reset {
			msg.Metadata[thinkingResetKey] = true
		}
		return msg
	}
	user := messages.ChatMessage{Role: messages.MessageRoleUser, Content: "next"}

	for _, tc := range []struct {
		name    string
		history []messages.ChatMessage
		want    []string
	}{
		{"no reset", []messages.ChatMessage{user, turn("a", "one", false), user, turn("b", "two", false)}, []string{"one", "two"}},
		{"reset", []messages.ChatMessage{user, turn("a", "one", false), user, turn("b", "two", true), user, turn("c", "three", false)}, []string{"two", "three"}},
		{"reset without thinking of its own", []messages.ChatMessage{user, turn("a", "one", false), user, turn("b", "", true), user, turn("c", "three", false)}, []string{"three"}},
		{"latest reset wins", []messages.ChatMessage{user, turn("a", "one", true), user, turn("b", "two", false), user, turn("c", "three", true), user}, []string{"three"}},
		{"reset on the last reply", []messages.ChatMessage{user, turn("a", "one", false), user, turn("b", "", true), user}, nil},
	} {
		for _, reloaded := range []bool{false, true} {
			name := tc.name
			if reloaded {
				name += " reloaded"
			}
			t.Run(name, func(t *testing.T) {
				history := tc.history
				if reloaded {
					history = make([]messages.ChatMessage, len(tc.history))
					for i, msg := range tc.history {
						history[i] = reloadMessage(t, msg)
					}
				}
				params, _ := messagesToParams(history, nil)
				if len(params) != len(history) {
					t.Fatalf("turns = %d, want %d: every turn keeps its text", len(params), len(history))
				}
				var got, redacted []string
				for _, param := range params {
					for _, block := range param.Content {
						switch block.Type {
						case "thinking":
							got = append(got, block.Signature)
						case "redacted_thinking":
							redacted = append(redacted, strings.TrimPrefix(block.Data, "data-"))
						}
					}
				}
				if !reflect.DeepEqual(got, tc.want) || !reflect.DeepEqual(redacted, tc.want) {
					t.Fatalf("replayed thinking %v and redacted thinking %v, want %v of each", got, redacted, tc.want)
				}
			})
		}
	}
}

// TestDroppedThinkingRecordStopsReplay: a reply records under
// thinkingDroppedKey the thinking blocks the API left out of its request
// because the conversation before them had changed, with the system prompt
// and tools that request carried. A request with the same ones leaves those
// blocks out wherever they sit in the transcript, and replays the rest. A
// request with another system prompt or other tools replays them all: there
// the blocks may match again.
func TestDroppedThinkingRecordStopsReplay(t *testing.T) {
	id := func(signature string) string {
		return thinkingBlockID(&ContentBlock{Type: "thinking", Signature: signature})
	}
	opaque := thinkingBlockID(&ContentBlock{Type: "redacted_thinking", Data: "opaque"})
	lookup := &tools.Func{
		Name:   "lookup",
		Desc:   "Look up a record",
		Params: schema.Params{"q": schema.S("query")},
	}
	// build is the request for a transcript whose system prompt is system,
	// with an optional tool that changes systemAndToolsID.
	build := func(history []messages.ChatMessage, system string, extra ...tools.Tool) *MessageRequest {
		return (*Provider)(nil).BuildRequest(&contract.CompletionRequest{
			Model:          "claude-fable-5-2",
			MaxTokens:      4096,
			ThinkingEffort: contract.EffortLevel(contract.LevelMedium),
			Messages:       append([]messages.ChatMessage{{Role: messages.MessageRoleSystem, Content: system}}, history...),
			Tools:          extra,
		})
	}
	here := systemAndToolsID(build(nil, "be brief"))
	withTool := systemAndToolsID(build(nil, "be brief", lookup))
	otherPrompt := systemAndToolsID(build(nil, "be thorough"))

	// turn is a reply with signed thinking, and with marks on it when given.
	turn := func(text string, marks map[string]any, signatures ...string) messages.ChatMessage {
		msg := messages.ChatMessage{Role: messages.MessageRoleAssistant, Content: text, Metadata: map[string]any{}}
		var blocks []map[string]any
		for _, signature := range signatures {
			blocks = append(blocks, map[string]any{"type": "thinking", "thinking": "", "signature": signature})
		}
		msg.Metadata[ThinkingBlocksKey] = blocks
		maps.Copy(msg.Metadata, marks)
		return msg
	}
	dropped := func(under string, ids ...string) map[string]any {
		return map[string]any{thinkingDroppedKey: map[string]any{droppedUnderField: under, droppedBlocksField: ids}}
	}
	user := messages.ChatMessage{Role: messages.MessageRoleUser, Content: "next"}
	redacted := turn("r", nil, "five")
	redacted.Metadata[ThinkingBlocksKey] = append(redacted.Metadata[ThinkingBlocksKey].([]map[string]any),
		map[string]any{"type": "redacted_thinking", "data": "opaque"},
		map[string]any{"type": "redacted_thinking", "data": "sealed"})

	for _, tc := range []struct {
		name    string
		history []messages.ChatMessage
		tools   []tools.Tool
		want    []string
	}{
		{"no record", []messages.ChatMessage{user, turn("a", nil, "one", "two"), user, turn("b", nil, "three")}, nil, []string{"one", "two", "three"}},
		{"recorded blocks", []messages.ChatMessage{user, turn("a", nil, "one", "two"), user, turn("b", dropped(here, id("two")), "three")}, nil, []string{"one", "three"}},
		{"a whole turn of them", []messages.ChatMessage{user, turn("a", nil, "one", "two"), user, turn("b", dropped(here, id("one"), id("two")), "three")}, nil, []string{"three"}},
		{"every block there is", []messages.ChatMessage{user, turn("a", nil, "one"), user, turn("b", dropped(here, id("one")))}, nil, nil},
		{"redacted thinking", []messages.ChatMessage{user, redacted, user, turn("b", dropped(here, opaque), "three")}, nil, []string{"five", "sealed", "three"}},
		{"records add up", []messages.ChatMessage{user, turn("a", nil, "one"), user, turn("b", dropped(here, id("one")), "two"), user, turn("c", dropped(here, id("two")), "three")}, nil, []string{"three"}},
		{"a record of blocks out of view", []messages.ChatMessage{user, turn("a", dropped(here, id("gone")), "one"), user, turn("b", nil, "two")}, nil, []string{"one", "two"}},
		{"beside a reset", []messages.ChatMessage{user, turn("a", nil, "one"), user, turn("b", map[string]any{thinkingResetKey: true}, "two"), user, turn("c", dropped(here, id("two")), "three")}, nil, []string{"three"}},
		{"a record made with the same tools", []messages.ChatMessage{user, turn("a", nil, "one", "two"), user, turn("b", dropped(withTool, id("two")), "three")}, []tools.Tool{lookup}, []string{"one", "three"}},
		{"a record made with other tools", []messages.ChatMessage{user, turn("a", nil, "one", "two"), user, turn("b", dropped(withTool, id("two")), "three")}, nil, []string{"one", "two", "three"}},
		{"a record made without these tools", []messages.ChatMessage{user, turn("a", nil, "one", "two"), user, turn("b", dropped(here, id("two")), "three")}, []tools.Tool{lookup}, []string{"one", "two", "three"}},
		{"a record made under another system prompt", []messages.ChatMessage{user, turn("a", nil, "one", "two"), user, turn("b", dropped(otherPrompt, id("two")), "three")}, nil, []string{"one", "two", "three"}},
		{"one record of each", []messages.ChatMessage{user, turn("a", nil, "one", "two"), user, turn("b", dropped(otherPrompt, id("one")), "three"), user, turn("c", dropped(here, id("two")), "four")}, nil, []string{"one", "three", "four"}},
		{"a record in another form", []messages.ChatMessage{user, turn("a", nil, "one"), user, turn("b", map[string]any{thinkingDroppedKey: []string{id("one")}}, "two")}, nil, []string{"one", "two"}},
		{"blocks that are not IDs", []messages.ChatMessage{user, turn("a", nil, "one", "two"), user, turn("b", map[string]any{thinkingDroppedKey: map[string]any{droppedUnderField: here, droppedBlocksField: []any{7, nil, id("two")}}}, "three")}, nil, []string{"one", "three"}},
		{"a record on a message that is not a reply", []messages.ChatMessage{{Role: messages.MessageRoleUser, Content: "next", Metadata: dropped(here, id("one"))}, turn("a", nil, "one")}, nil, []string{"one"}},
	} {
		for _, reloaded := range []bool{false, true} {
			name := tc.name
			if reloaded {
				name += " reloaded"
			}
			t.Run(name, func(t *testing.T) {
				history := tc.history
				if reloaded {
					history = make([]messages.ChatMessage, len(tc.history))
					for i, msg := range tc.history {
						history[i] = reloadMessage(t, msg)
					}
				}
				params := build(history, "be brief", tc.tools...)
				if len(params.Messages) != len(history) {
					t.Fatalf("turns = %d, want %d: every turn keeps its text", len(params.Messages), len(history))
				}
				var got []string
				for _, param := range params.Messages {
					for _, block := range param.Content {
						if isThinkingBlockType(block.Type) {
							got = append(got, block.Signature+block.Data)
						}
					}
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("replayed thinking %v, want %v", got, tc.want)
				}
				// The binding goes with replayed thinking, and so with what
				// the records leave of it.
				if bound := params.Thinking.BlockBinding != nil; bound != (len(tc.want) > 0) {
					t.Fatalf("block_binding set = %v with %d thinking blocks replayed", bound, len(tc.want))
				}
			})
		}
	}
}

// TestSystemAndToolsID: the digest follows what the API compares beside the
// messages: the system prompt, and the tools as a set of whole definitions.
func TestSystemAndToolsID(t *testing.T) {
	tool := func(name, description, parameter string) *Tool {
		return &Tool{Name: name, Description: description, InputSchema: InputSchema{
			Type:       "object",
			Properties: map[string]any{parameter: map[string]any{"type": "string"}},
		}}
	}
	request := func(system string, tools ...*Tool) *MessageRequest {
		params := &MessageRequest{Model: "claude-fable-5-2", MaxTokens: 4096, Tools: tools}
		if system != "" {
			params.System = []*ContentBlock{textBlock(system)}
		}
		return params
	}
	base := systemAndToolsID(request("be brief", tool("a", "first", "q"), tool("b", "second", "q")))
	if len(base) != 16 {
		t.Fatalf("digest = %q, want 16 characters", base)
	}
	elsewhere := request("be brief", tool("b", "second", "q"), tool("a", "first", "q"))
	elsewhere.Model, elsewhere.MaxTokens = "claude-opus-5-5", 1024
	elsewhere.Messages = []MessageParam{{Role: "user", Content: []*ContentBlock{textBlock("question")}}}
	elsewhere.Thinking = &ThinkingConfig{Type: ThinkingTypeAdaptive}
	for _, tc := range []struct {
		name   string
		params *MessageRequest
		same   bool
	}{
		{"the tools in another order, for another model and conversation", elsewhere, true},
		{"another system prompt", request("be thorough", tool("a", "first", "q"), tool("b", "second", "q")), false},
		{"no system prompt", request("", tool("a", "first", "q"), tool("b", "second", "q")), false},
		{"a tool described otherwise", request("be brief", tool("a", "first", "q"), tool("b", "other", "q")), false},
		{"a tool with other parameters", request("be brief", tool("a", "first", "q"), tool("b", "second", "query")), false},
		{"a tool renamed", request("be brief", tool("a", "first", "q"), tool("c", "second", "q")), false},
		{"a tool fewer", request("be brief", tool("a", "first", "q")), false},
		{"no tools", request("be brief"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := systemAndToolsID(tc.params); (got == base) != tc.same {
				t.Fatalf("digest = %s beside %s, want same = %v", got, base, tc.same)
			}
		})
	}
}

func TestReplayChangedArgumentsAndFallback(t *testing.T) {
	cache := &contract.ReplayCache{}
	history := []messages.ChatMessage{{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{{ID: "same", Name: "f"}}}}
	for _, source := range []string{`{"version":1}`, `{"version":2}`, "broken", "", " null ", `{"version":1}`} {
		history[0].ToolCalls[0].Arguments = source
		got, _ := messagesToParams(history, cache)
		want, _ := messagesToParams(history, nil)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("cached conversion for %q changed: got %+v, want %+v", source, got, want)
		}
	}
}

func BenchmarkReplay(b *testing.B) {
	text := `{"output":"` + strings.Repeat("x", 64<<10) + `"}`
	history := []messages.ChatMessage{
		{Role: messages.MessageRoleAssistant, ToolCalls: []messages.ChatMessageToolCall{{ID: "c", Name: "f", Arguments: text}}},
		{Role: messages.MessageRoleTool, ToolCallID: "c", ToolName: "f", Content: text},
	}
	for _, cached := range []bool{false, true} {
		name := "uncached"
		var cache *contract.ReplayCache
		if cached {
			name = "cached"
			cache = &contract.ReplayCache{}
		}
		b.Run(name, func(b *testing.B) {
			encode := func() {
				contents, _ := messagesToParams(history, cache)
				if _, err := json.Marshal(contents); err != nil {
					b.Fatal(err)
				}
			}
			encode()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				encode()
			}
		})
	}
}
