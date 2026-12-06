package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/alexschlessinger/pollytool/llm/internal/httpx"
)

var (
	doneSentinel = []byte("[DONE]")
	nullLiteral  = []byte("null")
)

const defaultBaseURL = "https://api.openai.com/v1/"

// Client talks to the OpenAI API or any OpenAI-compatible server.
type Client struct {
	apiKey     string
	baseURL    string // normalized to end with "/"
	httpClient *http.Client
	maxRetries int
	// terminal marks errors the retry policy must not wait out.
	terminal func(error) bool
}

// NewClient returns a client for baseURL, or the public OpenAI endpoint when
// baseURL is empty. Request lifetimes are governed by the caller's context;
// the client itself sets no timeout so streams can run long. Like the
// official SDK, transient failures (408/409/429/5xx and transport errors)
// are retried twice with backoff, honoring Retry-After, and requests are
// unauthenticated when the key is empty (keyless compatible servers).
func NewClient(apiKey, baseURL string, opts ...ClientOption) *Client {
	return &Client{
		apiKey:     apiKey,
		baseURL:    normalizeBaseURL(baseURL),
		httpClient: httpx.HTTPClient(opts...),
		maxRetries: httpx.DefaultMaxRetries,
		terminal:   httpx.TerminalError(opts...),
	}
}

// normalizeBaseURL applies the official SDK's join rule: endpoint paths
// resolve relative to the base, which requires the base path to end in "/"
// ("https://host/api/v1" + "chat/completions" must not eat the "v1").
func normalizeBaseURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultBaseURL
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" {
		if !strings.HasSuffix(trimmed, "/") {
			trimmed += "/"
		}
		return trimmed
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	return u.String()
}

// APIError is the error object of the standard envelope {"error":{...}},
// returned for non-2xx responses. Compatible servers fill it loosely; absent
// fields stay empty.
type APIError struct {
	StatusCode int        `json:"-"`
	Type       string     `json:"type,omitempty"`
	Code       FlexString `json:"code,omitempty"`
	Message    string     `json:"message,omitempty"`
	// Metadata is a gateway's detail, in whatever shape the server sends: a
	// shape this package does not expect must not fail the error's decoding.
	// OpenRouter's error_type names what went wrong more stably than its
	// message does.
	Metadata json.RawMessage `json:"metadata,omitempty"`
}

// errorType is the gateway's error_type in Metadata, when it sends one.
func (e *APIError) errorType() string {
	var detail struct {
		ErrorType any `json:"error_type"`
	}
	if json.Unmarshal(e.Metadata, &detail) != nil {
		return ""
	}
	errorType, _ := detail.ErrorType.(string)
	return errorType
}

func (e *APIError) Error() string {
	label := e.Type
	if label == "" {
		label = string(e.Code)
	}
	if errorType := e.errorType(); errorType != "" {
		label = errorType
	}
	return fmt.Sprintf("openai api error %d (%s): %s", e.StatusCode, label, e.Message)
}

// Retryable distinguishes temporary capacity/rate failures from refusals that
// another identical request cannot fix. Stream errors may carry only a type or
// code, without an HTTP status. Explicit quota/authentication errors win over a
// retryable status supplied by a compatible server.
func (e *APIError) Retryable() bool {
	if e == nil {
		return false
	}
	status := e.StatusCode
	if status == 0 || status >= 200 && status < 300 {
		if code, err := strconv.Atoi(string(e.Code)); err == nil {
			status = code
		}
	}
	if status >= 400 && status < 500 && status != 408 && status != 409 && status != 429 {
		return false
	}
	labels := []string{e.Type, string(e.Code), e.errorType()}
	for _, label := range labels {
		switch strings.ToLower(label) {
		case "insufficient_quota", "quota_exceeded", "usage_limit_reached", "billing_hard_limit_reached", "billing_not_active",
			"invalid_api_key", "authentication_error", "permission_error", "permission_denied", "invalid_request_error",
			"invalid_request", "bad_request", "context_length_exceeded", "content_policy_violation", "model_not_found":
			return false
		}
	}
	for _, label := range labels {
		switch strings.ToLower(label) {
		case "rate_limit_error", "rate_limit_exceeded", "too_many_requests", "overloaded_error", "overloaded",
			"server_error", "internal_error", "internal_server_error", "service_unavailable", "temporarily_unavailable", "timeout":
			return true
		}
	}
	return status == 408 || status == 409 || status == 429 || status >= 500 && status < 600
}

// ChatBody is a Chat Completions request body the client can send. A
// *ChatCompletionRequest is one. A compatible provider's extension embeds
// ChatCompletionRequest so its fields ride alongside, and must implement
// Streaming itself, copying the whole extension around the embedded body;
// the promoted method would return only the embedded part.
type ChatBody interface {
	// Streaming returns a copy configured for a streaming or a one-shot
	// call. The receiver is never modified.
	Streaming(on bool) ChatBody
}

// Streaming implements ChatBody. A streaming copy also asks for usage on the
// final chunk.
func (r *ChatCompletionRequest) Streaming(on bool) ChatBody {
	body := *r
	body.Stream = on
	body.StreamOptions = nil
	if on {
		body.StreamOptions = &StreamOptions{IncludeUsage: true}
	}
	return &body
}

// ResponsesBody is a Responses API request body the client can send, with
// the same extension rule as ChatBody.
type ResponsesBody interface {
	Streaming(on bool) ResponsesBody
}

// Streaming implements ResponsesBody.
func (r *ResponsesRequest) Streaming(on bool) ResponsesBody {
	body := *r
	body.Stream = on
	return &body
}

// postJSON POSTs body to path and decodes the single JSON object response.
func postJSON[T any](ctx context.Context, c *Client, path string, body any) (*T, error) {
	resp, release, err := c.post(ctx, path, body)
	if err != nil {
		return nil, err
	}
	defer release()
	defer resp.Body.Close()

	out := new(T)
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return nil, fmt.Errorf("openai: decoding response: %w", err)
	}
	httpx.DrainTail(resp.Body)
	return out, nil
}

// CreateChatCompletion performs a non-streaming chat completion.
func (c *Client) CreateChatCompletion(ctx context.Context, req ChatBody) (*ChatCompletion, error) {
	return postJSON[ChatCompletion](ctx, c, "chat/completions", req.Streaming(false))
}

type chatChunkEnvelope struct {
	ChatCompletionChunk
	Error json.RawMessage `json:"error"`
}

func decodeChatChunkEnvelope(data []byte, envelope *chatChunkEnvelope) (*APIError, error) {
	decodeErr := json.Unmarshal(data, envelope)
	if len(envelope.Error) > 0 && !bytes.Equal(bytes.TrimSpace(envelope.Error), nullLiteral) {
		var apiErr *APIError
		if json.Unmarshal(envelope.Error, &apiErr) == nil && apiErr != nil {
			return apiErr, nil
		}
	}
	return nil, decodeErr
}

// StreamChatCompletion performs a streaming chat completion, requesting
// usage on the final chunk. A data payload carrying an error envelope — how
// some compatible servers report mid-stream failures — is surfaced as an
// error rather than silently dropped.
func (c *Client) StreamChatCompletion(ctx context.Context, req ChatBody) iter.Seq2[*ChatCompletionChunk, error] {
	return func(yield func(*ChatCompletionChunk, error) bool) {
		for data, err := range c.streamData(ctx, "chat/completions", req.Streaming(true)) {
			if err != nil {
				yield(nil, err)
				return
			}
			var envelope chatChunkEnvelope
			apiErr, decodeErr := decodeChatChunkEnvelope(data, &envelope)
			if apiErr != nil {
				yield(nil, apiErr)
				return
			}
			if decodeErr != nil {
				if !yield(nil, fmt.Errorf("openai: invalid stream chunk: %w", decodeErr)) {
					return
				}
				continue
			}
			if !yield(&envelope.ChatCompletionChunk, nil) {
				return
			}
		}
	}
}

// streamChatChunks decodes streaming Chat Completions chunks into a single
// reused envelope and choices backing slice for callers (StreamChat) that
// process each chunk immediately without retaining the pointer across chunks.
func (c *Client) streamChatChunks(ctx context.Context, req ChatBody, onChunk func(*ChatCompletionChunk) error) (streamErr, handleErr error) {
	var envelope chatChunkEnvelope
	envelope.Choices = make([]ChatChunkChoice, 0, 1)

	for data, err := range c.streamData(ctx, "chat/completions", req.Streaming(true)) {
		if err != nil {
			return err, nil
		}
		choices := envelope.Choices
		clear(choices[:cap(choices)])
		envelope = chatChunkEnvelope{
			ChatCompletionChunk: ChatCompletionChunk{
				Choices: choices[:0],
			},
		}
		apiErr, decodeErr := decodeChatChunkEnvelope(data, &envelope)
		if apiErr != nil {
			return apiErr, nil
		}
		if decodeErr != nil {
			return fmt.Errorf("openai: invalid stream chunk: %w", decodeErr), nil
		}
		if err := onChunk(&envelope.ChatCompletionChunk); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// CreateResponse performs a non-streaming Responses API call.
func (c *Client) CreateResponse(ctx context.Context, req ResponsesBody) (*Response, error) {
	return postJSON[Response](ctx, c, "responses", req.Streaming(false))
}

// StreamResponse performs a streaming Responses API call. All events pass
// through, including type "error" — the Responses API reports model-side
// failures as ordinary events, and the consumer decides how to surface them.
func (c *Client) StreamResponse(ctx context.Context, req ResponsesBody) iter.Seq2[*ResponseStreamEvent, error] {
	return func(yield func(*ResponseStreamEvent, error) bool) {
		for data, err := range c.streamData(ctx, "responses", req.Streaming(true)) {
			if err != nil {
				yield(nil, err)
				return
			}
			event := &ResponseStreamEvent{}
			if err := json.Unmarshal(data, event); err != nil {
				if !yield(nil, fmt.Errorf("openai: invalid stream event: %w", err)) {
					return
				}
				continue
			}
			if !yield(event, nil) {
				return
			}
		}
	}
}

// CreateEmbeddings embeds all inputs in one call.
func (c *Client) CreateEmbeddings(ctx context.Context, req *EmbeddingRequest) (*EmbeddingResponse, error) {
	return postJSON[EmbeddingResponse](ctx, c, "embeddings", req)
}

// streamData POSTs the body and yields each SSE data payload until the
// stream ends or a "[DONE]" sentinel arrives. Comment lines — OpenRouter's
// ": OPENROUTER PROCESSING" keep-alives among them — are skipped by the
// scanner, and payload type fields are authoritative over event: lines.
func (c *Client) streamData(ctx context.Context, path string, body any) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		resp, release, err := c.post(ctx, path, body)
		if err != nil {
			yield(nil, err)
			return
		}
		defer release()
		defer resp.Body.Close()

		for data, err := range httpx.ScanSSE(resp.Body, nil) {
			if err != nil {
				yield(nil, fmt.Errorf("openai: %w", err))
				return
			}
			if bytes.Equal(bytes.TrimSpace(data), doneSentinel) {
				httpx.DrainTailBounded(resp.Body)
				return
			}
			if !yield(data, nil) {
				return
			}
		}
	}
}

// post sends the request with retries and returns the response with its body
// still open along with a release hook that returns the pooled wire buffer
// once both the response and request bodies are closed. Non-2xx statuses that
// survive the retry budget are drained and returned as *APIError.
func (c *Client) post(ctx context.Context, path string, body any) (*http.Response, func(), error) {
	buf, err := encodeRequestBody(body)
	if err != nil {
		return nil, nil, fmt.Errorf("openai: encoding request: %w", err)
	}
	payload := httpx.NewPooledPayload(buf)
	contentLen := int64(len(payload.Bytes()))
	retrier := httpx.Retrier{Client: c.httpClient, MaxRetries: c.maxRetries, Prefix: "openai", ErrorFromResponse: errorFromResponse, Terminal: c.terminal}
	resp, err := retrier.Do(ctx, func() (*http.Request, error) {
		bodyReader := payload.NewBody()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bodyReader)
		if err != nil {
			_ = bodyReader.Close()
			return nil, err
		}
		req.ContentLength = contentLen
		req.GetBody = func() (io.ReadCloser, error) {
			return payload.NewBody(), nil
		}
		req.Header.Set("Content-Type", "application/json")
		if c.apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+c.apiKey)
		}
		return req, nil
	})
	if err != nil {
		payload.Release()
		return nil, nil, err
	}
	return resp, payload.Release, nil
}

// errorFromResponse converts a non-2xx response into an *APIError, falling
// back to the raw body when it isn't the standard envelope — compatible
// servers return all sorts of shapes.
func errorFromResponse(resp *http.Response) error {
	apiErr, body, ok := httpx.ReadError[APIError](resp)
	if !ok {
		return &APIError{StatusCode: resp.StatusCode, Type: resp.Status, Message: body}
	}
	apiErr.StatusCode = resp.StatusCode
	return apiErr
}
