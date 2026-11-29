package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"

	"github.com/alexschlessinger/pollytool/llm/internal/httpx"
)

const defaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"

// Client talks to the Gemini Developer API with an API key.
type Client struct {
	apiKey     string
	baseURL    string
	httpClient *http.Client
	maxRetries int
}

// NewClient returns a client for the public Gemini API endpoint. Request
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

// APIError is the error object of the API's standard error envelope
// {"error": {...}}, returned for non-2xx responses and mid-stream failures.
type APIError struct {
	Code    int    `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	Status  string `json:"status,omitempty"`
	// Details may include a QuotaFailure distinguishing daily/disabled quota
	// from a temporary rate limit. Unknown detail shapes remain decodable.
	Details json.RawMessage `json:"details,omitempty"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("gemini api error %d (%s): %s", e.Code, e.Status, e.Message)
}

// Retryable recognizes temporary resource/capacity failures, including stream
// errors without a numeric HTTP code. Daily or disabled quotas cannot recover
// within a normal retry budget, unlike a per-minute rate limit.
func (e *APIError) Retryable() bool {
	if e == nil {
		return false
	}
	if e.Code >= 400 && e.Code < 500 && e.Code != 408 && e.Code != 409 && e.Code != 429 {
		return false
	}
	switch strings.ToUpper(e.Status) {
	case "INVALID_ARGUMENT", "UNAUTHENTICATED", "PERMISSION_DENIED", "NOT_FOUND", "FAILED_PRECONDITION",
		"ALREADY_EXISTS", "OUT_OF_RANGE", "UNIMPLEMENTED", "QUOTA_EXCEEDED", "BILLING_DISABLED":
		return false
	}
	var details []struct {
		Type       string `json:"@type"`
		Violations []struct {
			QuotaID    string          `json:"quotaId"`
			QuotaValue json.RawMessage `json:"quotaValue"`
		} `json:"violations"`
	}
	if json.Unmarshal(e.Details, &details) == nil {
		for _, detail := range details {
			if detail.Type != "type.googleapis.com/google.rpc.QuotaFailure" {
				continue
			}
			for _, violation := range detail.Violations {
				value := strings.TrimSpace(string(violation.QuotaValue))
				if strings.Contains(strings.ToLower(violation.QuotaID), "perday") || value == "0" || value == `"0"` {
					return false
				}
			}
		}
	}
	switch strings.ToUpper(e.Status) {
	case "RESOURCE_EXHAUSTED", "UNAVAILABLE", "INTERNAL", "DEADLINE_EXCEEDED", "ABORTED":
		return true
	}
	return e.Code == 408 || e.Code == 409 || e.Code == 429 || e.Code >= 500 && e.Code < 600
}

// GenerateContent performs a non-streaming completion.
func (c *Client) GenerateContent(ctx context.Context, model string, req *GenerateContentRequest) (*GenerateContentResponse, error) {
	payload, err := req.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("gemini: encoding request: %w", err)
	}
	resp, err := c.post(ctx, modelPath(model)+":generateContent", payload)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	out := &GenerateContentResponse{}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return nil, fmt.Errorf("gemini: decoding response: %w", err)
	}
	httpx.DrainTail(resp.Body)
	return out, nil
}

// GenerateContentStream performs a streaming completion over SSE. The
// iterator yields chunks until the stream ends or the caller breaks; a non-nil
// error yield reports a transport, protocol, or mid-stream API failure.
func (c *Client) GenerateContentStream(ctx context.Context, model string, req *GenerateContentRequest) iter.Seq2[*GenerateContentResponse, error] {
	return func(yield func(*GenerateContentResponse, error) bool) {
		payload, err := req.MarshalJSON()
		if err != nil {
			yield(nil, fmt.Errorf("gemini: encoding request: %w", err))
			return
		}
		resp, err := c.post(ctx, modelPath(model)+":streamGenerateContent?alt=sse", payload)
		if err != nil {
			yield(nil, err)
			return
		}
		defer resp.Body.Close()

		// The API signals mid-stream failures as a bare JSON error envelope
		// instead of a data: event; the scanner hands such lines to
		// streamLineError.
		for data, err := range httpx.ScanSSE(resp.Body, streamLineError) {
			if err != nil {
				if !yield(nil, fmt.Errorf("gemini: %w", err)) {
					return
				}
				continue
			}
			chunk := &GenerateContentResponse{}
			if err := json.Unmarshal(data, chunk); err != nil {
				if !yield(nil, fmt.Errorf("gemini: invalid stream chunk: %w", err)) {
					return
				}
				continue
			}
			if !yield(chunk, nil) {
				return
			}
		}
	}
}

// BatchEmbedContents embeds all requests in one call. Entries with an empty
// Model get the endpoint model in the "models/<name>" form the API requires
// on every entry.
func (c *Client) BatchEmbedContents(ctx context.Context, model string, requests []*EmbedContentRequest) (*BatchEmbedContentsResponse, error) {
	name := modelPath(model)
	for _, r := range requests {
		if r.Model == "" {
			r.Model = name
		}
	}
	payload, err := json.Marshal(&BatchEmbedContentsRequest{Requests: requests})
	if err != nil {
		return nil, fmt.Errorf("gemini: encoding request: %w", err)
	}
	resp, err := c.post(ctx, name+":batchEmbedContents", payload)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	out := &BatchEmbedContentsResponse{}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return nil, fmt.Errorf("gemini: decoding response: %w", err)
	}
	httpx.DrainTail(resp.Body)
	return out, nil
}

// post sends an encoded JSON body with retries and returns the response with
// its body still open. Non-2xx statuses that survive the retry budget are
// drained and returned as *APIError.
func (c *Client) post(ctx context.Context, path string, payload []byte) (*http.Response, error) {
	retrier := httpx.Retrier{Client: c.httpClient, MaxRetries: c.maxRetries, Prefix: "gemini", ErrorFromResponse: errorFromResponse}
	return retrier.Do(ctx, func() (*http.Request, error) {
		req, err := c.newRequest(ctx, http.MethodPost, path, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
}

// newRequest builds a request for path under the base URL with the API key
// header set.
func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+"/"+path, body)
	if err != nil {
		return nil, err
	}
	if c.apiKey != "" {
		req.Header.Set("x-goog-api-key", c.apiKey)
	}
	return req, nil
}

// modelPath returns the URL resource path for a model name, tolerating names
// already given in resource form.
func modelPath(model string) string {
	if strings.HasPrefix(model, "models/") || strings.HasPrefix(model, "tunedModels/") {
		return model
	}
	return "models/" + model
}

// errorFromResponse converts a non-2xx response into an *APIError, falling
// back to the raw body when it isn't the standard envelope.
func errorFromResponse(resp *http.Response) error {
	apiErr, body, ok := httpx.ReadError[APIError](resp)
	if !ok {
		return &APIError{Code: resp.StatusCode, Status: resp.Status, Message: body}
	}
	if apiErr.Code == 0 {
		apiErr.Code = resp.StatusCode
	}
	return apiErr
}

// streamLineError interprets a non-data stream line: either the API's error
// envelope or garbage worth surfacing verbatim.
func streamLineError(line []byte) error {
	if apiErr, ok := httpx.ParseEnvelope[APIError](line); ok {
		return apiErr
	}
	const maxQuoted = 512
	if len(line) > maxQuoted {
		line = line[:maxQuoted]
	}
	return fmt.Errorf("gemini: invalid stream chunk: %q", line)
}
