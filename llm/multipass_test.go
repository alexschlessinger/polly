package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexschlessinger/pollytool/llm/internal/httpx"
	"github.com/alexschlessinger/pollytool/llm/ollama"
	"github.com/alexschlessinger/pollytool/llm/openai"
	"github.com/alexschlessinger/pollytool/llm/openrouter"
	"github.com/alexschlessinger/pollytool/messages"
)

type recordingLLM struct {
	onCall func(*CompletionRequest)
}

func (r *recordingLLM) ChatCompletionStream(ctx context.Context, req *CompletionRequest, processor EventStreamProcessor) <-chan *messages.StreamEvent {
	if r.onCall != nil {
		r.onCall(req)
	}
	msgs := make(chan messages.ChatMessage)
	close(msgs)
	return processor.ProcessMessagesToEvents(ctx, msgs)
}

func TestMultiPass_InvalidModelFormat_EmitsErrorEvent(t *testing.T) {
	m := NewMultiPass(map[string]string{})
	processor := messages.NewStreamProcessor()

	events := m.ChatCompletionStream(context.Background(), &CompletionRequest{
		Model: "gpt-5.4",
	}, processor)

	assertSingleErrorEvent(t, events, "model must include provider prefix")
}

func TestMultiPass_MissingAPIKey_EmitsErrorEvent(t *testing.T) {
	m := NewMultiPass(map[string]string{})
	processor := messages.NewStreamProcessor()

	events := m.ChatCompletionStream(context.Background(), &CompletionRequest{
		Model: "openai/gpt-5.4",
	}, processor)

	assertSingleErrorEvent(t, events, "missing API key for provider 'openai'")
}

func TestMultiPass_UnknownProvider_EmitsErrorEvent(t *testing.T) {
	m := NewMultiPass(map[string]string{})
	processor := messages.NewStreamProcessor()

	events := m.ChatCompletionStream(context.Background(), &CompletionRequest{
		Model:  "unknown/model",
		APIKey: "test-key",
	}, processor)

	assertSingleErrorEvent(t, events, "unknown provider 'unknown'")
}

func TestGetEnvVarNameForProvider_Known(t *testing.T) {
	tests := []struct {
		provider string
		want     string
	}{
		{"openai", "POLLYTOOL_OPENAIKEY"},
		{"anthropic", "POLLYTOOL_ANTHROPICKEY"},
		{"gemini", "POLLYTOOL_GEMINIKEY"},
		{"ollama", "POLLYTOOL_OLLAMAKEY"},
	}

	for _, tt := range tests {
		t.Run(tt.provider, func(t *testing.T) {
			got := getEnvVarNameForProvider(tt.provider)
			if got != tt.want {
				t.Errorf("getEnvVarNameForProvider(%q) = %q, want %q", tt.provider, got, tt.want)
			}
		})
	}
}

func TestGetEnvVarNameForProvider_Unknown(t *testing.T) {
	got := getEnvVarNameForProvider("mycloud")
	want := "POLLYTOOL_MYCLOUDKEY"
	if got != want {
		t.Errorf("getEnvVarNameForProvider(%q) = %q, want %q", "mycloud", got, want)
	}
}

func TestNewMultiPass_SnapshotsAPIKeys(t *testing.T) {
	apiKeys := map[string]string{"openai": "first-key"}

	m := NewMultiPass(apiKeys)

	apiKeys["openai"] = "second-key"
	apiKeys["gemini"] = "gemini-key"

	if got := m.apiKeys["openai"]; got != "first-key" {
		t.Fatalf("snapshotted openai key = %q, want %q", got, "first-key")
	}
	if _, ok := m.apiKeys["gemini"]; ok {
		t.Fatal("expected added provider not to appear in snapshotted apiKeys")
	}
}

func TestMultiPassRuntimeAPIKeyOverridesAndClears(t *testing.T) {
	m := NewMultiPass(map[string]string{"openai": "environment-key"})
	if got := m.APIKeySource("openai"); got != "environment" {
		t.Fatalf("initial source = %q, want environment", got)
	}
	m.SetAPIKey("OpenAI", "session-key")
	if got := m.apiKey("openai"); got != "session-key" {
		t.Fatalf("runtime key = %q, want session-key", got)
	}
	if got := m.APIKeySource("openai"); got != "session" {
		t.Fatalf("runtime source = %q, want session", got)
	}
	m.ClearAPIKey("OPENAI")
	if got := m.apiKey("openai"); got != "environment-key" {
		t.Fatalf("cleared key = %q, want environment fallback", got)
	}
}

func TestNewMultiPass_DoesNotConstructProviders(t *testing.T) {
	var calls int

	m := newMultiPass(map[string]string{"openai": "test-key"}, map[string]providerSpec{
		"openai": {new: func(apiKey, baseURL string) (LLM, error) {
			calls++
			return &recordingLLM{}, nil
		}},
	})

	if m == nil {
		t.Fatal("expected non-nil MultiPass")
	}
	if calls != 0 {
		t.Fatalf("provider factory calls = %d, want 0", calls)
	}
}

func TestMultiPass_ClientFor_CachesAndIsolatesClients(t *testing.T) {
	var calls atomic.Int32
	var failNext atomic.Bool

	m := newMultiPass(map[string]string{"openai": "env-key"}, map[string]providerSpec{
		"openai": {
			defaultBaseURL: "https://default.example/v1",
			new: func(apiKey, baseURL string) (LLM, error) {
				calls.Add(1)
				if failNext.Swap(false) {
					return nil, errors.New("boom")
				}
				return &recordingLLM{}, nil
			},
		},
		"other": {
			new: func(apiKey, baseURL string) (LLM, error) {
				calls.Add(1)
				return &recordingLLM{}, nil
			},
		},
	})

	// Same (provider, apiKey, baseURL) reuses the same cached instance.
	c1, err := m.clientFor("openai", "test-key", "")
	if err != nil {
		t.Fatalf("first clientFor() error = %v", err)
	}
	c2, err := m.clientFor("openai", "test-key", "https://default.example/v1")
	if err != nil {
		t.Fatalf("second clientFor() error = %v", err)
	}
	if c1 != c2 || calls.Load() != 1 {
		t.Fatalf("expected cached client reuse across normalized defaultBaseURL: same=%t calls=%d", c1 == c2, calls.Load())
	}

	// Distinct API key builds an isolated client.
	cKey, err := m.clientFor("openai", "other-key", "")
	if err != nil {
		t.Fatalf("other-key clientFor() error = %v", err)
	}
	if cKey == c1 || calls.Load() != 2 {
		t.Fatalf("expected distinct client per API key: same=%t calls=%d", cKey == c1, calls.Load())
	}

	// Distinct baseURL builds an isolated client.
	cURL, err := m.clientFor("openai", "test-key", "https://custom.example/v1")
	if err != nil {
		t.Fatalf("custom-url clientFor() error = %v", err)
	}
	if cURL == c1 || calls.Load() != 3 {
		t.Fatalf("expected distinct client per baseURL: same=%t calls=%d", cURL == c1, calls.Load())
	}

	// Cache another provider so we can verify eviction is provider-scoped.
	cOther, err := m.clientFor("other", "other-provider-key", "")
	if err != nil {
		t.Fatalf("other provider clientFor() error = %v", err)
	}
	if calls.Load() != 4 {
		t.Fatalf("calls = %d, want 4", calls.Load())
	}

	// SetAPIKey evicts cached entries for that provider without disturbing others.
	m.SetAPIKey("openai", "runtime-key")
	cAfterSet, err := m.clientFor("openai", "test-key", "")
	if err != nil {
		t.Fatalf("post-SetAPIKey clientFor() error = %v", err)
	}
	if cAfterSet == c1 || calls.Load() != 5 {
		t.Fatalf("expected SetAPIKey to evict openai cache: same=%t calls=%d", cAfterSet == c1, calls.Load())
	}
	cOther2, err := m.clientFor("other", "other-provider-key", "")
	if err != nil {
		t.Fatalf("other provider second clientFor() error = %v", err)
	}
	if cOther2 != cOther || calls.Load() != 5 {
		t.Fatalf("SetAPIKey(openai) evicted unrelated provider: same=%t calls=%d", cOther2 == cOther, calls.Load())
	}

	// ClearAPIKey evicts cached entries for that provider too.
	m.ClearAPIKey("openai")
	cAfterClear, err := m.clientFor("openai", "test-key", "")
	if err != nil {
		t.Fatalf("post-ClearAPIKey clientFor() error = %v", err)
	}
	if cAfterClear == cAfterSet || calls.Load() != 6 {
		t.Fatalf("expected ClearAPIKey to evict openai cache: same=%t calls=%d", cAfterClear == cAfterSet, calls.Load())
	}

	// Factory errors must not be cached.
	failNext.Store(true)
	if _, err := m.clientFor("openai", "retry-key", ""); err == nil {
		t.Fatal("expected factory error")
	}
	if _, err := m.clientFor("openai", "retry-key", ""); err != nil {
		t.Fatalf("retry after factory error failed: %v", err)
	}
	if calls.Load() != 8 {
		t.Fatalf("calls = %d, want 8", calls.Load())
	}

	// Cache size stays bounded when many distinct keys are seen.
	for i := range maxCachedProviderClients + 10 {
		if _, err := m.clientFor("openai", fmt.Sprintf("key-%d", i), ""); err != nil {
			t.Fatalf("clientFor(key-%d) error = %v", i, err)
		}
	}
	if cur := m.clients.Load(); cur == nil || len(*cur) > maxCachedProviderClients {
		t.Fatalf("cached client map exceeded cap: len=%d cap=%d", len(*cur), maxCachedProviderClients)
	}
}

func TestMultiPass_ClientFor_ConcurrentAccessAndKeyRotation(t *testing.T) {
	var calls atomic.Int32
	m := newMultiPass(map[string]string{"openai": "env-key"}, map[string]providerSpec{
		"openai": {new: func(apiKey, baseURL string) (LLM, error) {
			calls.Add(1)
			return &recordingLLM{}, nil
		}},
	})

	// 32 concurrent callers for the exact same key construct only one client.
	const workers = 32
	results := make([]LLM, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c, err := m.clientFor("openai", "same-key", "https://api.example/v1")
			if err != nil {
				t.Errorf("clientFor error: %v", err)
				return
			}
			results[idx] = c
		}(i)
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("concurrent cold-start factory calls = %d, want 1", calls.Load())
	}
	for i := 1; i < workers; i++ {
		if results[i] != results[0] {
			t.Fatalf("worker %d got different cached client instance", i)
		}
	}

	// Concurrent reads mixed with SetAPIKey / ClearAPIKey must remain race-free.
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := range 20 {
				if idx%4 == 0 {
					m.SetAPIKey("openai", fmt.Sprintf("rot-%d", j))
				} else if idx%4 == 1 {
					m.ClearAPIKey("openai")
				} else {
					if _, err := m.clientFor("openai", fmt.Sprintf("k-%d", j%3), ""); err != nil {
						t.Errorf("clientFor error: %v", err)
					}
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestMultiPass_IsolatesCustomHTTPClients(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	newStub := func(counter *atomic.Int32) *http.Client {
		return &http.Client{Transport: nativeRoundTripper(func(req *http.Request) (*http.Response, error) {
			counter.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)),
			}, nil
		})}
	}

	routerA := NewMultiPass(map[string]string{"openai": "shared-key"}, WithHTTPClient(newStub(&hitsA)))
	routerB := NewMultiPass(map[string]string{"openai": "shared-key"}, WithHTTPClient(newStub(&hitsB)))

	for range 3 {
		for _, router := range []*MultiPass{routerA, routerB} {
			drainEvents(router.ChatCompletionStream(context.Background(), &CompletionRequest{
				Model:        "openai/m",
				BaseURL:      "http://custom.invalid/v1",
				StreamMode:   Buffered,
				Capabilities: &ModelCapabilities{},
			}, messages.NewStreamProcessor()))
		}
	}
	if hitsA.Load() != 3 || hitsB.Load() != 3 {
		t.Fatalf("custom HTTP client isolation broken: hitsA=%d hitsB=%d, want 3/3", hitsA.Load(), hitsB.Load())
	}
}

func TestMultiPass_ReusesConnectionsAcrossConcurrentRounds(t *testing.T) {
	const (
		workers = 32
		rounds  = 5
	)

	var (
		acceptedConns atomic.Int64
		totalRequests atomic.Int64
		roundMu       sync.Mutex
		roundReady    = make(chan struct{})
		roundInFlight int
	)

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalRequests.Add(1)
		roundMu.Lock()
		ch := roundReady
		roundInFlight++
		if roundInFlight == workers {
			roundInFlight = 0
			roundReady = make(chan struct{})
			close(ch)
		}
		roundMu.Unlock()

		select {
		case <-ch:
		case <-r.Context().Done():
			return
		}

		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/api/chat") {
			fmt.Fprint(w, "{\"model\":\"m\",\"message\":{\"role\":\"assistant\",\"content\":\"ok\"},\"done\":true,\"done_reason\":\"stop\"}\n")
			return
		}
		fmt.Fprint(w, "{\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":1}}\n")
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			acceptedConns.Add(1)
		}
	}
	server.Start()
	defer server.Close()

	router := NewMultiPass(map[string]string{
		"openai":     "openai-key",
		"openrouter": "openrouter-key",
		"ollama":     "ollama-key",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	models := []string{"openai/m", "openrouter/m", "ollama/m"}
	for round := range rounds {
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				model := models[idx%len(models)]
				events := router.ChatCompletionStream(ctx, &CompletionRequest{
					Model:        model,
					BaseURL:      server.URL,
					Messages:     messages.User("hi"),
					StreamMode:   Buffered,
					Capabilities: &ModelCapabilities{},
				}, messages.NewStreamProcessor())
				var complete *messages.ChatMessage
				for ev := range events {
					if ev == nil {
						continue
					}
					switch ev.Type {
					case messages.EventTypeError:
						errCh <- ev.Error
						return
					case messages.EventTypeComplete:
						complete = ev.Message
					}
				}
				if complete == nil || complete.Content != "ok" {
					errCh <- fmt.Errorf("%s unexpected completion: %+v", model, complete)
				}
			}(i)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("round %d failed: %v", round, err)
		}
	}

	if got := totalRequests.Load(); got != workers*rounds {
		t.Fatalf("totalRequests = %d, want %d", got, workers*rounds)
	}
	if got := acceptedConns.Load(); got > workers {
		t.Fatalf("accepted TCP connections = %d across %d requests (%d rounds x %d concurrent), want <= %d", got, workers*rounds, rounds, workers, workers)
	}
	if httpx.DefaultClient().Transport != httpx.DefaultTransport() {
		t.Fatalf("shared default client transport was mutated to %T", httpx.DefaultClient().Transport)
	}
}

func TestDefaultFactoriesTagOnlyOpenRouterForSessionAffinity(t *testing.T) {
	m := NewMultiPass(nil)
	openRouter, err := m.clientFor("openrouter", "key", "http://example.test/v1")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := openRouter.(*openrouter.Provider); !ok {
		t.Fatalf("OpenRouter client = %#v, want the gateway provider", openRouter)
	}

	huggingFace, err := m.clientFor("huggingface", "key", "http://example.test/v1")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := huggingFace.(*openai.Provider); !ok {
		t.Fatalf("Hugging Face client = %#v, want generic compatible client", huggingFace)
	}
}

func TestMultiPass_UsesDefaultProviderConfig(t *testing.T) {
	var gotAPIKey string
	var gotBaseURL string
	var gotReq *CompletionRequest

	m := newMultiPass(map[string]string{"openai": "default-key"}, map[string]providerSpec{
		"openai": {new: func(apiKey, baseURL string) (LLM, error) {
			gotAPIKey = apiKey
			gotBaseURL = baseURL
			return &recordingLLM{
				onCall: func(req *CompletionRequest) {
					gotReq = req
				},
			}, nil
		}},
	})

	processor := messages.NewStreamProcessor()
	events := m.ChatCompletionStream(context.Background(), &CompletionRequest{
		Model: "openai/gpt-5.4",
	}, processor)
	drainEvents(events)

	if gotAPIKey != "default-key" {
		t.Fatalf("factory apiKey = %q, want %q", gotAPIKey, "default-key")
	}
	if gotBaseURL != "" {
		t.Fatalf("factory baseURL = %q, want empty", gotBaseURL)
	}
	if gotReq == nil {
		t.Fatal("expected provider to receive request")
	}
	if gotReq.APIKey != "default-key" {
		t.Fatalf("request apiKey = %q, want %q", gotReq.APIKey, "default-key")
	}
	if gotReq.Model != "gpt-5.4" {
		t.Fatalf("request model = %q, want %q", gotReq.Model, "gpt-5.4")
	}
}

func TestMultiPassChecksServiceTierOnTheSelectedProvider(t *testing.T) {
	for _, tc := range []struct {
		name, tier string
		wantFast   bool
	}{
		{"allowed legacy Fast", "", true},
		{"unsupported ultrafast cannot fall back to Fast", ServiceTierUltrafast, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotReq *CompletionRequest
			m := newMultiPass(nil, map[string]providerSpec{
				"fixture": {
					supportsTier: func(_, tier string, _ ModelCapabilities) bool { return tier == ServiceTierPriority },
					new: func(_, _ string) (LLM, error) {
						return &recordingLLM{onCall: func(req *CompletionRequest) { gotReq = req }}, nil
					},
				},
			})
			req := &CompletionRequest{Model: "fixture/m", APIKey: "key", ServiceTier: tc.tier, Fast: true}
			drainEvents(m.ChatCompletionStream(t.Context(), req, messages.NewStreamProcessor()))
			if gotReq == nil || gotReq.ServiceTier != "" || gotReq.Fast != tc.wantFast {
				t.Fatalf("delegated request = %+v; want no explicit tier and Fast=%t", gotReq, tc.wantFast)
			}
			if req.ServiceTier != tc.tier || !req.Fast {
				t.Fatal("routing mutated the caller's tier settings")
			}
		})
	}
}

func TestMultiPass_OpenAIBaseURLAllowsMissingAPIKey(t *testing.T) {
	var gotAPIKey string
	var gotBaseURL string
	var gotReq *CompletionRequest

	openAI := defaultProviders(providerDeps{})["openai"]
	openAI.new = func(apiKey, baseURL string) (LLM, error) {
		gotAPIKey = apiKey
		gotBaseURL = baseURL
		return &recordingLLM{
			onCall: func(req *CompletionRequest) {
				gotReq = req
			},
		}, nil
	}
	m := newMultiPass(nil, map[string]providerSpec{"openai": openAI})

	processor := messages.NewStreamProcessor()
	events := m.ChatCompletionStream(context.Background(), &CompletionRequest{
		Model:   "openai/gpt-5.4",
		BaseURL: "http://example.test/v1",
	}, processor)
	drainEvents(events)

	if gotAPIKey != "" {
		t.Fatalf("factory apiKey = %q, want empty", gotAPIKey)
	}
	if gotBaseURL != "http://example.test/v1" {
		t.Fatalf("factory baseURL = %q, want %q", gotBaseURL, "http://example.test/v1")
	}
	if gotReq == nil {
		t.Fatal("expected provider to receive request")
	}
	if gotReq.APIKey != "" {
		t.Fatalf("request apiKey = %q, want empty", gotReq.APIKey)
	}
}

func TestMultiPass_ClientFor_DefaultsOllamaBaseURL(t *testing.T) {
	var gotAPIKey string
	var gotBaseURL string

	spec := defaultProviders(providerDeps{})["ollama"]
	spec.new = func(apiKey, baseURL string) (LLM, error) {
		gotAPIKey = apiKey
		gotBaseURL = baseURL
		return &recordingLLM{}, nil
	}
	m := newMultiPass(nil, map[string]providerSpec{"ollama": spec})

	if _, err := m.clientFor("ollama", "ollama-key", ""); err != nil {
		t.Fatalf("clientFor() error = %v", err)
	}

	if gotAPIKey != "ollama-key" {
		t.Fatalf("factory apiKey = %q, want %q", gotAPIKey, "ollama-key")
	}
	if gotBaseURL != ollama.DefaultBaseURL {
		t.Fatalf("factory baseURL = %q, want %q", gotBaseURL, ollama.DefaultBaseURL)
	}
}

func drainEvents(events <-chan *messages.StreamEvent) {
	for range events {
	}
}

func assertSingleErrorEvent(t *testing.T, events <-chan *messages.StreamEvent, wantSubstring string) {
	t.Helper()

	var got []*messages.StreamEvent
	for ev := range events {
		got = append(got, ev)
	}

	if len(got) != 1 {
		t.Fatalf("expected exactly 1 event, got %d", len(got))
	}
	if got[0].Type != messages.EventTypeError {
		t.Fatalf("expected EventTypeError, got %q", got[0].Type)
	}
	if got[0].Error == nil {
		t.Fatal("expected non-nil error")
	}
	if !strings.Contains(got[0].Error.Error(), wantSubstring) {
		t.Fatalf("expected error to contain %q, got %q", wantSubstring, got[0].Error.Error())
	}
}
