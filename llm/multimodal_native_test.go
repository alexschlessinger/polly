package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm/anthropic"
	"github.com/alexschlessinger/pollytool/llm/gemini"
	"github.com/alexschlessinger/pollytool/llm/ollama"
	"github.com/alexschlessinger/pollytool/llm/openai"
	"github.com/alexschlessinger/pollytool/messages"
)

func TestMultimodalImageSurvivesJSONReloadIntoNativeRequests(t *testing.T) {
	imageBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	imageBase64 := base64.StdEncoding.EncodeToString(imageBytes)
	original := messages.ChatMessage{
		Role: messages.MessageRoleUser,
		Parts: []messages.ContentPart{
			{Type: "text", Text: "describe this image"},
			{
				Type:      "image_base64",
				ImageData: imageBase64,
				MimeType:  "image/png",
				FileName:  "pixel.png",
			},
		},
	}

	encodedMessage, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("marshal ChatMessage: %v", err)
	}
	var reloaded messages.ChatMessage
	if err := json.Unmarshal(encodedMessage, &reloaded); err != nil {
		t.Fatalf("unmarshal ChatMessage: %v", err)
	}
	if !reflect.DeepEqual(reloaded, original) {
		t.Fatalf("reloaded ChatMessage = %#v, want %#v", reloaded, original)
	}

	t.Run("openai responses input_image", func(t *testing.T) {
		serverURL, captured := newNativeRequestCaptureServer(t, `{}`)
		client := openai.NewResponsesProvider("test-key", serverURL+"/v1")
		got := captureNativeCompletionRequest(t, client, "gpt-5.4", reloaded, captured)
		if got.path != "/v1/responses" {
			t.Fatalf("request path = %q, want /v1/responses", got.path)
		}
		wantURL := "data:image/png;base64," + imageBase64
		requireCapturedNativeJSONContains(t, got.body,
			`"type":"input_image"`,
			`"detail":"auto"`,
			`"image_url":"`+wantURL+`"`,
		)
	})

	t.Run("anthropic base64 source", func(t *testing.T) {
		serverURL, captured := newNativeRequestCaptureServer(t, `{}`)
		client := anthropic.NewProvider("test-key", "", anthropic.WithHTTPClient(routedHTTPClient(t, serverURL)))
		got := captureNativeCompletionRequest(t, client, "claude-sonnet-4-6", reloaded, captured)
		if got.path != "/v1/messages" {
			t.Fatalf("request path = %q, want /v1/messages", got.path)
		}
		requireCapturedNativeJSONContains(t, got.body,
			`"type":"image"`,
			`"source":{"type":"base64","media_type":"image/png","data":"`+imageBase64+`"}`,
		)
	})

	t.Run("gemini inlineData", func(t *testing.T) {
		serverURL, captured := newNativeRequestCaptureServer(t, `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)
		client, err := gemini.NewProvider("test-key", "", gemini.WithHTTPClient(routedHTTPClient(t, serverURL)))
		if err != nil {
			t.Fatalf("gemini.NewProvider: %v", err)
		}
		got := captureNativeCompletionRequest(t, client, "gemini-2.5-flash", reloaded, captured)
		if got.path != "/v1beta/models/gemini-2.5-flash:generateContent" {
			t.Fatalf("request path = %q, want Gemini generateContent path", got.path)
		}
		requireCapturedNativeJSONContains(t, got.body,
			`"inlineData":{"mimeType":"image/png","data":"`+imageBase64+`"}`,
		)
	})

	t.Run("ollama images", func(t *testing.T) {
		serverURL, captured := newNativeRequestCaptureServer(t, `{"done":true}`)
		client := ollama.NewProvider(serverURL, "")
		got := captureNativeCompletionRequest(t, client, "llava", reloaded, captured)
		if got.path != "/api/chat" {
			t.Fatalf("request path = %q, want /api/chat", got.path)
		}
		requireCapturedNativeJSONContains(t, got.body,
			`"images":["`+imageBase64+`"]`,
		)
	})
}

func TestUnreferencedHistoricalImageIsAbsentFromNativeProviderRequests(t *testing.T) {
	imageBase64 := base64.StdEncoding.EncodeToString([]byte("historical image bytes that must not be replayed"))
	history := []messages.ChatMessage{
		{Role: messages.MessageRoleUser, Parts: []messages.ContentPart{
			{Type: "text", Text: "old image turn"},
			{Type: "image_base64", ImageData: imageBase64, MimeType: "image/png", FileName: "old.png"},
		}},
		{Role: messages.MessageRoleAssistant, Content: "old answer"},
		{Role: messages.MessageRoleUser, Content: "new unrelated question"},
	}
	projected, stats, err := projectMessages(context.Background(), history, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if stats.HydratedImages != 0 || len(projectedImageParts(projected)) != 0 {
		t.Fatalf("unreferenced image survived projection: stats=%+v messages=%#v", stats, projected)
	}

	tests := []struct {
		name     string
		model    string
		response string
		client   func(*testing.T, string) LLM
		path     string
	}{
		{
			name: "openai", model: "gpt-5.4", response: `{}`, path: "/v1/responses",
			client: func(_ *testing.T, serverURL string) LLM {
				client := openai.NewResponsesProvider("test-key", serverURL+"/v1")
				return client
			},
		},
		{
			name: "anthropic", model: "claude-sonnet-4-6", response: `{}`, path: "/v1/messages",
			client: func(t *testing.T, serverURL string) LLM {
				return anthropic.NewProvider("test-key", "", anthropic.WithHTTPClient(routedHTTPClient(t, serverURL)))
			},
		},
		{
			name: "gemini", model: "gemini-2.5-flash", response: `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`, path: "/v1beta/models/gemini-2.5-flash:generateContent",
			client: func(t *testing.T, serverURL string) LLM {
				client, err := gemini.NewProvider("test-key", "", gemini.WithHTTPClient(routedHTTPClient(t, serverURL)))
				if err != nil {
					t.Fatalf("gemini.NewProvider: %v", err)
				}
				return client
			},
		},
		{
			name: "ollama", model: "llava", response: `{"done":true}`, path: "/api/chat",
			client: func(_ *testing.T, serverURL string) LLM { return ollama.NewProvider(serverURL, "") },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			serverURL, captured := newNativeRequestCaptureServer(t, tc.response)
			got := captureNativeCompletionMessages(t, tc.client(t, serverURL), tc.model, projected, captured)
			if got.path != tc.path {
				t.Fatalf("request path = %q, want %q", got.path, tc.path)
			}
			if strings.Contains(string(got.body), imageBase64) {
				t.Fatalf("unreferenced base64 leaked into %s request: %s", tc.name, got.body)
			}
		})
	}
}

type capturedNativeRequest struct {
	method string
	path   string
	body   []byte
	header http.Header
	err    error
}

func newNativeRequestCaptureServer(t *testing.T, responseBody string) (string, <-chan capturedNativeRequest) {
	t.Helper()
	captured := make(chan capturedNativeRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		captured <- capturedNativeRequest{
			method: r.Method,
			path:   r.URL.Path,
			body:   body,
			header: r.Header.Clone(),
			err:    err,
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(responseBody))
	}))
	t.Cleanup(server.Close)
	return server.URL, captured
}

// Anthropic and Gemini calls select their native public API endpoints when
// baseURL is empty; routing a caller-owned HTTP client to the local test
// server exercises the real clients without mutating http.DefaultTransport.
func routedHTTPClient(t *testing.T, serverURL string) *http.Client {
	t.Helper()
	target, err := url.Parse(serverURL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	base := http.DefaultTransport
	return &http.Client{
		Transport: nativeRoundTripper(func(req *http.Request) (*http.Response, error) {
			clone := req.Clone(req.Context())
			clone.URL.Scheme = target.Scheme
			clone.URL.Host = target.Host
			clone.Host = target.Host
			return base.RoundTrip(clone)
		}),
	}
}

type nativeRoundTripper func(*http.Request) (*http.Response, error)

func (f nativeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func captureNativeCompletionRequest(
	t *testing.T,
	client LLM,
	model string,
	message messages.ChatMessage,
	captured <-chan capturedNativeRequest,
) capturedNativeRequest {
	return captureNativeCompletionMessages(t, client, model, []messages.ChatMessage{message}, captured)
}

func captureNativeCompletionMessages(
	t *testing.T,
	client LLM,
	model string,
	history []messages.ChatMessage,
	captured <-chan capturedNativeRequest,
) capturedNativeRequest {
	t.Helper()
	streamMode := Buffered
	events := client.ChatCompletionStream(context.Background(), &CompletionRequest{
		Model:      model,
		MaxTokens:  128,
		Messages:   history,
		StreamMode: streamMode,
		Timeout:    5 * time.Second,
	}, messages.NewStreamProcessor())
	for event := range events {
		if event != nil && event.Type == messages.EventTypeError {
			t.Fatalf("native completion failed: %v", event.Error)
		}
	}

	select {
	case got := <-captured:
		if got.err != nil {
			t.Fatalf("read captured native request: %v", got.err)
		}
		if got.method != http.MethodPost {
			t.Fatalf("request method = %q, want POST", got.method)
		}
		return got
	case <-time.After(2 * time.Second):
		t.Fatal("native client did not reach the capture server")
		return capturedNativeRequest{}
	}
}

func requireCapturedNativeJSONContains(t *testing.T, body []byte, fragments ...string) {
	t.Helper()
	if !json.Valid(body) {
		t.Fatalf("captured native request is not valid JSON: %q", body)
	}
	for _, fragment := range fragments {
		if !strings.Contains(string(body), fragment) {
			t.Errorf("captured native request JSON %s does not contain %s", body, fragment)
		}
	}
}
