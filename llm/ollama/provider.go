package ollama

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/internal/httpx"
	"github.com/alexschlessinger/pollytool/llm/streaming"
	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/schema"
)

// DefaultBaseURL is the local Ollama server a provider falls back to when
// its configured base URL does not parse.
const DefaultBaseURL = "http://localhost:11434"

// Provider implements contract.LLM against an Ollama server.
type Provider struct {
	client *Client
}

// authTransport adds Bearer token authentication to HTTP requests
type authTransport struct {
	Token string
	Base  http.RoundTripper
}

func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// RoundTrippers must not mutate the caller's request.
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+t.Token)
	return t.Base.RoundTrip(clone)
}

// NewProvider returns a Provider talking to the Ollama server at baseURL.
// A non-empty apiKey is sent as a Bearer token on every request.
func NewProvider(baseURL string, apiKey string, opts ...ClientOption) *Provider {
	// Parse URL and create client
	u, err := url.Parse(baseURL)
	if err != nil {
		slog.Debug("ollama_invalid_url", "url", baseURL, "error", err)
		// Fall back to default if parsing fails
		u, _ = url.Parse(DefaultBaseURL)
	}

	// Create HTTP client with optional Bearer token authentication
	httpClient := httpx.HTTPClient(opts...)
	if apiKey != "" {
		copy := *httpClient
		base := copy.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		copy.Transport = &authTransport{Token: apiKey, Base: base}
		httpClient = &copy
	}

	return &Provider{
		client: NewClient(u, httpClient),
	}
}

// ChatCompletionStream implements the event-based streaming interface
func (o *Provider) ChatCompletionStream(ctx context.Context, req *contract.CompletionRequest, processor contract.EventStreamProcessor) <-chan *messages.StreamEvent {
	return contract.RunStream(ctx, req.Timeout, req.Deadline, processor, NewAdapter(), func(ctx context.Context, streamCore *streaming.StreamingCore) {
		// Convert messages to Ollama format
		ollamaMessages := messagesToOllama(req.Messages)

		// Add schema to system prompt if specified
		if req.ResponseSchema != nil {
			schemaPrompt := convertToOllamaFormat(req.ResponseSchema)
			// Prepend schema instruction to the first system message or add new one
			found := false
			for i, msg := range ollamaMessages {
				if msg.Role == "system" {
					ollamaMessages[i].Content = schemaPrompt + "\n\n" + msg.Content
					found = true
					break
				}
			}
			if !found {
				// Add as first message
				ollamaMessages = append([]Message{{
					Role:    "system",
					Content: schemaPrompt,
				}}, ollamaMessages...)
			}
		}

		// Create chat request. nil means streaming, per the CompletionRequest
		// contract; the value is sent explicitly so the request body states
		// the mode either way.
		isStreaming := req.IsStreaming()
		options := map[string]any{}
		if req.MaxTokens != 0 {
			options["num_predict"] = req.MaxTokens
		}
		if req.Temperature != nil {
			options["temperature"] = *req.Temperature
		}
		for key, value := range map[string]float64{
			"top_p": req.Sampling.TopP, "top_k": float64(req.Sampling.TopK),
			"min_p": req.Sampling.MinP, "presence_penalty": req.Sampling.PresencePenalty,
		} {
			if value != 0 {
				options[key] = value
			}
		}
		chatReq := &ChatRequest{
			Model:    req.Model,
			Messages: ollamaMessages,
			Stream:   &isStreaming,
			Options:  options,
		}

		// Enable thinking for supported models if requested
		if req.ThinkingEffort.IsEnabled() {
			// Ollama's think field can be bool or string
			// For now, we'll use boolean true for any effort level
			// Some models may support string values like "low", "medium", "high"
			chatReq.Think = true
		}

		// Pass the schema itself as the format so the server constrains
		// decoding to it; the prompt above still describes it to the model.
		// Plain "json" mode would accept any object, {} included.
		if req.ResponseSchema != nil {
			chatReq.Format = json.RawMessage(`"json"`)
			if format, err := json.Marshal(req.ResponseSchema.Raw); err == nil && len(req.ResponseSchema.Raw) > 0 {
				chatReq.Format = format
			}
		}

		// Add tool support if available
		if len(req.Tools) > 0 {
			var ollamaTools []Tool
			for _, tool := range req.Tools {
				ollamaTools = append(ollamaTools, convertToolToOllama(tool.GetSchema()))
			}
			chatReq.Tools = ollamaTools
		}

		slog.Debug("ollama_chat_started", "model", req.Model, "stream", isStreaming)

		// Some models output content before thinking, then repeat it after.
		// With thinking on, content that arrives before any thinking chunk is
		// held back: it is dropped once thinking starts (the repeat is what
		// shows), and flushed at the end when no thinking ever came, so a
		// model that simply answers is not silenced.
		var sawThinking bool
		var heldContent strings.Builder
		thinkingEnabled := req.ThinkingEffort.IsEnabled()

		// Execute chat - the callback is called for each streamed chunk (or once if non-streaming).
		err := o.client.Chat(ctx, chatReq, func(resp ChatResponse) error {
			// Process the chunk through the adapter
			if err := streamCore.ProcessChunk(&resp); err != nil {
				return err
			}

			if isStreaming {
				// Streaming mode: emit tokens incrementally, skip final chunk which contains full content
				if resp.Message.Thinking != "" && !resp.Done {
					if !sawThinking {
						sawThinking = true
						heldContent.Reset()
					}
					streamCore.EmitReasoning(resp.Message.Thinking)
				}

				if resp.Message.Content != "" && !resp.Done {
					if !thinkingEnabled || sawThinking {
						streamCore.EmitContent(resp.Message.Content)
					} else {
						heldContent.WriteString(resp.Message.Content)
					}
				}
				if resp.Done && heldContent.Len() > 0 {
					streamCore.EmitContent(heldContent.String())
					heldContent.Reset()
				}
			} else {
				// Non-streaming mode: callback is called once with complete response
				if resp.Message.Thinking != "" {
					streamCore.EmitReasoning(resp.Message.Thinking)
				}
				if resp.Message.Content != "" {
					streamCore.EmitContent(resp.Message.Content)
				}
			}

			return nil
		})

		if err != nil {
			slog.Debug("ollama_chat_error", "error", err)
			streamCore.EmitError(err)
			return
		}

		// Send the final message with accumulated state
		streamCore.CompleteStream()
	})
}

// convertToOllamaFormat adds format instructions for Ollama
func convertToOllamaFormat(s *schema.Schema) string {
	if s == nil {
		return ""
	}

	// For Ollama, we'll include the schema in the system prompt
	schemaJSON, _ := json.MarshalIndent(s.Raw, "", "  ")
	return fmt.Sprintf("You must respond with JSON that matches this schema:\n%s", string(schemaJSON))
}

// convertToolToOllama converts a tool schema to Ollama native format.
func convertToolToOllama(s *schema.ToolSchema) Tool {
	var params ToolParameters
	name, description := "", ""
	if s != nil {
		params.Type = "object"
		if t, ok := s.Raw["type"].(string); ok && t != "" {
			params.Type = t
		}
		params.Required = s.Required()
		params.Properties = s.Properties()
		name = s.Title()
		description = s.Description()
	}

	return Tool{
		Type: "function",
		Function: ToolFunction{
			Name:        name,
			Description: description,
			Parameters:  params,
		},
	}
}

// messagesToOllama converts messages to Ollama format
func messagesToOllama(msgs []messages.ChatMessage) []Message {
	var ollamaMessages []Message

	for _, msg := range msgs {
		msg.FlattenAssistantText()
		ollamaMsg := Message{
			Role: msg.Role,
		}

		// Handle multimodal content
		if len(msg.Parts) > 0 {
			var textContent string
			var imageData []ImageData
			hasTextPart := false

			for _, part := range msg.Parts {
				switch part.Type {
				case "text":
					hasTextPart = true
					textContent += part.Text
				case "image_base64":
					// Ollama expects raw bytes, not base64
					decoded, err := base64.StdEncoding.DecodeString(part.ImageData)
					if err == nil {
						imageData = append(imageData, ImageData(decoded))
					}
				case "image_url":
					// Ollama doesn't support URLs directly
					// Would need to download and convert
				}
			}

			if !hasTextPart && msg.Content != "" {
				textContent = msg.Content
			}
			ollamaMsg.Content = textContent
			ollamaMsg.Images = imageData
		} else {
			// Backward compatibility: simple text content
			ollamaMsg.Content = msg.Content
		}

		if msg.Role == messages.MessageRoleAssistant && len(msg.ToolCalls) > 0 {
			var ollamaToolCalls []ToolCall
			for _, tc := range msg.ToolCalls {
				// Arguments that are not an object replay under
				// contract.InvalidArgumentsKey, so the call and its result
				// stay paired.
				ollamaToolCalls = append(ollamaToolCalls, ToolCall{
					ID: streaming.NativeCallID(tc.ID),
					Function: ToolCallFunction{
						// The index positions the call among its
						// siblings, as the server emitted it; without
						// it parallel calls replay indistinguishably.
						Index:     len(ollamaToolCalls),
						Name:      tc.Name,
						Arguments: contract.ToolArguments(tc.Arguments),
					},
				})
			}
			ollamaMsg.ToolCalls = ollamaToolCalls
		}

		// Handle tool response messages
		if msg.Role == messages.MessageRoleTool {
			ollamaMsg.ToolName = msg.ToolName
			// Echo the server's call ID so a repeated tool is answered
			// unambiguously; synthesized IDs stay internal.
			ollamaMsg.ToolCallID = streaming.NativeCallID(msg.ToolCallID)
		}

		ollamaMessages = append(ollamaMessages, ollamaMsg)
	}

	return ollamaMessages
}
