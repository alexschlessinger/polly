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
	"github.com/alexschlessinger/pollytool/messages"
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
