package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/internal/httpx"
)

const (
	defaultBaseURL             = "https://api.anthropic.com/v1"
	apiVersion                 = "2023-06-01"
	thinkingBindingBetaVersion = "thinking-binding-controls-2026-08-01"
)

// Client talks to the Anthropic Messages API with an API key.
type Client struct {
	apiKey     string
	baseURL    string
	httpClient *http.Client
	maxRetries int
}

// NewClient returns a client for the public Anthropic endpoint. Request
// lifetimes are governed by the caller's context; the client itself sets no
// timeout so streams can run long. Like the official SDK, transient failures
// (408/409/429/5xx and transport errors) are retried twice with backoff,
// honoring Retry-After.
func NewClient(apiKey, baseURL string, opts ...ClientOption) *Client {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	return &Client{
		apiKey:     apiKey,
		baseURL:    baseURL,
		httpClient: httpx.HTTPClient(opts...),
		maxRetries: httpx.DefaultMaxRetries,
	}
}

// APIError is the error object of the API's standard envelope
// {"type":"error","error":{...}}, returned for non-2xx responses and
// mid-stream error events.
type APIError struct {
	StatusCode int    `json:"-"`
	Type       string `json:"type,omitempty"`
	Message    string `json:"message,omitempty"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("anthropic api error %d (%s): %s", e.StatusCode, e.Type, e.Message)
}

// Retryable also recognizes overload and rate-limit events delivered inside a
// successful HTTP stream, where StatusCode is 200 or absent. Authentication,
// billing and request refusals remain terminal even with a retryable status.
func (e *APIError) Retryable() bool {
	if e == nil {
		return false
	}
	if e.StatusCode >= 400 && e.StatusCode < 500 && e.StatusCode != 408 && e.StatusCode != 409 && e.StatusCode != 429 {
		return false
	}
	switch strings.ToLower(e.Type) {
	case "authentication_error", "permission_error", "invalid_request_error", "not_found_error",
		"request_too_large", "billing_error", "insufficient_quota", "quota_exceeded":
		return false
	case "overloaded_error", "rate_limit_error", "api_error":
		return true
	}
	return e.StatusCode == 408 || e.StatusCode == 409 || e.StatusCode == 429 || e.StatusCode >= 500 && e.StatusCode < 600
}

// CreateMessage performs a non-streaming completion.
func (c *Client) CreateMessage(ctx context.Context, req *MessageRequest) (*Message, error) {
	r := *req
	r.Stream = false
	resp, release, err := c.post(ctx, &r)
	if err != nil {
		return nil, err
	}
	defer release()
	defer resp.Body.Close()

	out := &Message{}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return nil, fmt.Errorf("anthropic: decoding response: %w", err)
	}
	httpx.DrainTail(resp.Body)
	return out, nil
}

// CreateMessageStream performs a streaming completion over SSE. The iterator
// yields events until the stream ends or the caller breaks; a non-nil error
// yield reports a transport, protocol, or mid-stream API failure. Unknown
// event types are passed through for the consumer to ignore.
func (c *Client) CreateMessageStream(ctx context.Context, req *MessageRequest) iter.Seq2[*StreamEvent, error] {
	return func(yield func(*StreamEvent, error) bool) {
		r := *req
		r.Stream = true
		resp, release, err := c.post(ctx, &r)
		if err != nil {
			yield(nil, err)
			return
		}
		defer release()
		defer resp.Body.Close()

		// event: lines are redundant with the payload's type field and are
		// ignored by the scanner.
		for data, err := range httpx.ScanSSE(resp.Body, nil) {
			if err != nil {
				yield(nil, fmt.Errorf("anthropic: %w", err))
				return
			}
			event := &StreamEvent{}
			if err := json.Unmarshal(data, event); err != nil {
				yield(nil, fmt.Errorf("anthropic: invalid stream event: %w", err))
				return
			}
			if event.Type == EventError {
				apiErr := event.Error
				if apiErr == nil {
					apiErr = &APIError{Type: "error"}
				}
				apiErr.StatusCode = resp.StatusCode
				yield(nil, apiErr)
				return
			}
			if !yield(event, nil) {
				return
			}
		}
	}
}

func encodeMessageRequest(body *MessageRequest) (*bytes.Buffer, error) {
	if !body.hasRawMessages {
		return httpx.EncodeRequestBody(body)
	}
	buf := httpx.GetWireBuffer(0)
	type outer MessageRequest
	if err := contract.EncodeWithRawArray(buf, &struct {
		*outer
		Messages []MessageParam `json:"messages,omitempty"`
	}{outer: (*outer)(body)}, "messages", body.rawMessages, contract.RawArrayEmpty); err != nil {
		httpx.PutWireBuffer(buf)
		return nil, err
	}
	return buf, nil
}

// post sends the request with retries and returns the response with its body
// still open along with a release hook for the pooled wire buffer. Non-2xx
// statuses that survive the retry budget are drained and returned as *APIError.
func (c *Client) post(ctx context.Context, body *MessageRequest) (*http.Response, func(), error) {
	buf, err := encodeMessageRequest(body)
	if err != nil {
		return nil, nil, fmt.Errorf("anthropic: encoding request: %w", err)
	}
	payload := httpx.NewPooledPayload(buf)
	contentLen := int64(len(payload.Bytes()))
	retrier := httpx.Retrier{Client: c.httpClient, MaxRetries: c.maxRetries, Prefix: "anthropic", ErrorFromResponse: errorFromResponse}
	resp, err := retrier.Do(ctx, func() (*http.Request, error) {
		bodyReader := payload.NewBody()
		req, err := c.newRequest(ctx, http.MethodPost, "/messages", bodyReader)
		if err != nil {
			_ = bodyReader.Close()
			return nil, err
		}
		req.ContentLength = contentLen
		req.GetBody = func() (io.ReadCloser, error) {
			return payload.NewBody(), nil
		}
		req.Header.Set("Content-Type", "application/json")
		if body.Thinking != nil && body.Thinking.BlockBinding != nil {
			req.Header.Set("anthropic-beta", thinkingBindingBetaVersion)
		}
		return req, nil
	})
	if err != nil {
		payload.Release()
		return nil, nil, err
	}
	return resp, payload.Release, nil
}

// newRequest builds a request for path under the base URL with the API
// version and key headers set.
func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("anthropic-version", apiVersion)
	if c.apiKey != "" {
		req.Header.Set("x-api-key", c.apiKey)
	}
	return req, nil
}

// errorFromResponse converts a non-2xx response into an *APIError, falling
// back to the raw body when it isn't the standard envelope.
func errorFromResponse(resp *http.Response) error {
	apiErr, body, ok := httpx.ReadError[APIError](resp)
	if !ok {
		return &APIError{StatusCode: resp.StatusCode, Type: resp.Status, Message: body}
	}
	apiErr.StatusCode = resp.StatusCode
	return apiErr
}
