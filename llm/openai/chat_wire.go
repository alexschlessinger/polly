package openai

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/internal/httpx"
	"github.com/alexschlessinger/pollytool/messages"
)

func putWireBuffer(buf *bytes.Buffer) {
	httpx.PutWireBuffer(buf)
}

func encodeRequestBody(body any) (*bytes.Buffer, error) {
	if req, ok := body.(*ChatCompletionRequest); ok && req != nil && req.replay != nil && len(req.Messages) > 0 {
		buf := httpx.GetWireBuffer(0)
		if err := encodeChatCompletionRequest(buf, req); err != nil {
			httpx.PutWireBuffer(buf)
			return nil, err
		}
		return buf, nil
	}
	return httpx.EncodeRequestBody(body)
}

type chatRequestOuter struct {
	*ChatCompletionRequest
	Messages []ChatMessage `json:"messages,omitempty"`
}

type responsesRequestOuter struct {
	*ResponsesRequest
	Input []ResponseInputItem `json:"input,omitempty"`
}

// preparedChatRequest implements ChatBody and httpx.WireEncoder for
// Provider.streamChatCompletions, encoding outer fields with standard
// encoding/json and splicing cached per-message JSON fragments.
type preparedChatRequest struct {
	shell ChatCompletionRequest
	req   *contract.CompletionRequest
}

func prepareChatCompletionRequest(req *contract.CompletionRequest) *preparedChatRequest {
	return &preparedChatRequest{
		shell: *buildChatCompletionShell(req),
		req:   req,
	}
}

func (r *preparedChatRequest) Streaming(on bool) ChatBody {
	body := *r
	body.shell = *r.shell.Streaming(on).(*ChatCompletionRequest)
	return &body
}

func (r *preparedChatRequest) EncodeWire(dst *bytes.Buffer) error {
	fragsPtr, frags := httpx.GetFragmentSlice(len(r.req.Messages))
	defer httpx.PutFragmentSlice(fragsPtr, frags)

	frags, _, err := r.req.Replay.EncodeWireMessages(
		contract.WireOpenAIChat,
		r.req.Messages,
		frags,
		nil,
		func(_ int, msg messages.ChatMessage) ([]byte, uint8, error) {
			raw, err := json.Marshal(messageToChatCompletionParam(msg))
			return raw, 0, err
		},
	)
	if err != nil {
		return err
	}
	return contract.EncodeWithRawArray(dst, chatRequestOuter{ChatCompletionRequest: &r.shell}, "messages", frags, contract.RawArrayEmpty)
}

// preparedResponsesRequest implements ResponsesBody and httpx.WireEncoder for
// Provider.streamResponses.
type preparedResponsesRequest struct {
	shell ResponsesRequest
	req   *contract.CompletionRequest
}

func prepareResponsesRequest(req *contract.CompletionRequest) *preparedResponsesRequest {
	sampled := *req
	AdaptResponsesSampling(&sampled)
	return &preparedResponsesRequest{
		shell: *buildResponsesRequestShell(&sampled, wireServiceTier(req, true)),
		req:   req,
	}
}

func (r *preparedResponsesRequest) Streaming(on bool) ResponsesBody {
	body := *r
	body.shell = *r.shell.Streaming(on).(*ResponsesRequest)
	return &body
}

func (r *preparedResponsesRequest) EncodeWire(dst *bytes.Buffer) error {
	return EncodeResponsesWire(dst, responsesRequestOuter{ResponsesRequest: &r.shell}, r.req, r.req.Model, ReplayReasoningItems)
}

// EncodeResponsesWire encodes outer (a ResponsesRequest or embedding extension
// whose "input" field is omitted) with cached per-message input items from
// req.Replay, calling the canonical messageToResponsesInputItems on cache miss.
func EncodeResponsesWire(dst *bytes.Buffer, outer any, req *contract.CompletionRequest, cacheScope string, replay ReasoningReplay) error {
	return EncodeNamespacedResponsesWire(dst, outer, req, cacheScope, replay, "")
}

// EncodeNamespacedResponsesWire associates prior calls with the same namespace
// as the tool definitions. cacheScope must distinguish different namespaces.
func EncodeNamespacedResponsesWire(dst *bytes.Buffer, outer any, req *contract.CompletionRequest, cacheScope string, replay ReasoningReplay, namespace string) error {
	fragsPtr, frags := httpx.GetFragmentSlice(len(req.Messages))
	defer httpx.PutFragmentSlice(fragsPtr, frags)

	var replayedToolCallIDs map[string]struct{}
	keyFn := func(i int, msg *messages.ChatMessage) (string, uint64) {
		switch msg.Role {
		case messages.MessageRoleAssistant:
			for toolIndex, tc := range msg.ToolCalls {
				if strings.TrimSpace(tc.Name) == "" {
					continue
				}
				if replayedToolCallIDs == nil {
					replayedToolCallIDs = make(map[string]struct{}, 8)
				}
				replayedToolCallIDs[responseReplayToolCallID(tc.ID, i, toolIndex)] = struct{}{}
			}
			return cacheScope, 0
		case messages.MessageRoleTool:
			if _, ok := replayedToolCallIDs[strings.TrimSpace(msg.ToolCallID)]; ok {
				return "", 1
			}
			return "", 0
		default:
			return "", 0
		}
	}

	frags, _, err := req.Replay.EncodeWireMessages(
		contract.WireOpenAIResponses,
		req.Messages,
		frags,
		keyFn,
		func(i int, msg messages.ChatMessage) ([]byte, uint8, error) {
			if msg.Role == messages.MessageRoleSystem {
				return nil, 0, nil
			}
			if msg.Role == messages.MessageRoleAssistant && len(msg.ToolCalls) > 0 && replayedToolCallIDs == nil {
				replayedToolCallIDs = make(map[string]struct{}, 8)
			}
			items := messageToResponsesInputItems(msg, req.Model, i, replayedToolCallIDs, replay)
			if namespace != "" {
				for i := range items {
					if items[i].Type == "function_call" {
						items[i].Namespace = namespace
					}
				}
			}
			if len(items) == 0 {
				return nil, 0, nil
			}
			raw, err := json.Marshal(items)
			if err != nil {
				return nil, 0, err
			}
			return contract.StripJSONArrayBrackets(raw), 0, nil
		},
	)
	if err != nil {
		return err
	}
	return contract.EncodeWithRawArray(dst, outer, "input", frags, contract.RawArrayEmpty)
}

// encodeChatCompletionRequest caches per-message JSON for concrete
// *ChatCompletionRequest callers (such as DeepSeek's reasoning-replay path).
func encodeChatCompletionRequest(dst *bytes.Buffer, r *ChatCompletionRequest) error {
	fragsPtr, frags := httpx.GetFragmentSlice(len(r.Messages))
	defer httpx.PutFragmentSlice(fragsPtr, frags)

	slots := contract.WireSlotsFor[ChatMessage](r.replay, contract.WireOpenAIChatParam)
	frags, _, err := slots.Encode(
		r.Messages,
		frags,
		sameWireChatMessage,
		cloneWireChatMessage,
		nil,
		func(_ int, msg ChatMessage) ([]byte, uint8, error) {
			raw, err := json.Marshal(msg)
			return raw, 0, err
		},
	)
	if err != nil {
		return err
	}
	return contract.EncodeWithRawArray(dst, chatRequestOuter{ChatCompletionRequest: r}, "messages", frags, contract.RawArrayEmpty)
}

func sameWireChatMessage(a, b *ChatMessage) bool {
	if a.Role != b.Role || a.ReasoningContent != b.ReasoningContent || a.ToolCallID != b.ToolCallID {
		return false
	}
	if len(a.ToolCalls) != len(b.ToolCalls) {
		return false
	}
	for i := range a.ToolCalls {
		if a.ToolCalls[i] != b.ToolCalls[i] {
			return false
		}
	}
	switch ca := a.Content.(type) {
	case nil:
		return b.Content == nil
	case string:
		cb, ok := b.Content.(string)
		return ok && ca == cb
	case []ChatContentPart:
		cb, ok := b.Content.([]ChatContentPart)
		if !ok || len(ca) != len(cb) {
			return false
		}
		for i := range ca {
			if ca[i].Type != cb[i].Type || ca[i].Text != cb[i].Text {
				return false
			}
			if (ca[i].ImageURL == nil) != (cb[i].ImageURL == nil) {
				return false
			}
			if ca[i].ImageURL != nil && *ca[i].ImageURL != *cb[i].ImageURL {
				return false
			}
		}
		return true
	default:
		// Non-standard Content types (custom structs/maps) always re-marshal.
		return false
	}
}

func cloneWireChatMessage(msg ChatMessage) ChatMessage {
	if len(msg.ToolCalls) > 0 {
		tc := make([]ChatToolCall, len(msg.ToolCalls))
		copy(tc, msg.ToolCalls)
		msg.ToolCalls = tc
	}
	if parts, ok := msg.Content.([]ChatContentPart); ok {
		cp := make([]ChatContentPart, len(parts))
		for i, p := range parts {
			if p.ImageURL != nil {
				u := *p.ImageURL
				p.ImageURL = &u
			}
			cp[i] = p
		}
		msg.Content = cp
	}
	return msg
}
