package llm

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexschlessinger/pollytool/llm/internal/httpx"
	"github.com/alexschlessinger/pollytool/messages"
)

// ClientOption configures the provider router: the HTTP client requests go
// through, and the sign-ins that providers served on an account rather
// than an API key draw on.
type ClientOption func(*clientConfig)

type clientConfig struct {
	accounts *Accounts

	httpClient *http.Client
	logins     map[string]Login
}

// WithHTTPClient supplies a caller-owned client, reused without mutation.
// Nil uses a default client. Do not mutate the client while requests run.
func WithHTTPClient(client *http.Client) ClientOption {
	return func(c *clientConfig) { c.httpClient = client }
}

// WithLogin gives the provider named by prefix its sign-in. A provider
// that needs one refuses requests until it is given.
func WithLogin(provider string, login Login) ClientOption {
	return func(c *clientConfig) {
		if c.logins == nil {
			c.logins = map[string]Login{}
		}
		name := normalizeProvider(provider)
		if name == chatGPTProvider {
			c.accounts = nil
		}
		c.logins[name] = login
	}
}

// resolveClientConfig applies the options once during construction.
func resolveClientConfig(opts ...ClientOption) clientConfig {
	var c clientConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&c)
		}
	}
	if c.httpClient == nil {
		c.httpClient = httpx.DefaultClient()
	}
	return c
}

// WithAccounts selects a fixed ChatGPT registration for a conversation.
func WithAccounts(accounts *Accounts, id string) ClientOption {
	return func(c *clientConfig) {
		WithLogin(chatGPTProvider, accounts.Login(id))(c)
		c.accounts = accounts
	}
}

type providerClientKey struct {
	provider string
	apiKey   string
	baseURL  string
}

const maxCachedProviderClients = 64

// MultiPass routes requests to different LLM providers based on model prefix.
type MultiPass struct {
	apiKeyMu       *sync.RWMutex
	accounts       *Accounts
	apiKeys        map[string]string
	runtimeAPIKeys map[string]string
	clientMu       sync.Mutex
	clients        atomic.Pointer[map[providerClientKey]LLM]
	providers      map[string]providerSpec
	metadata       *modelMetadataService
	limits         routeLimits
}

// NewMultiPass creates a new multi-provider router using a snapshot of the
// provided API keys.
func NewMultiPass(apiKeys map[string]string, opts ...ClientOption) *MultiPass {
	cfg := resolveClientConfig(opts...)
	m := newMultiPass(apiKeys, defaultProviders(providerDeps{httpClient: cfg.httpClient, logins: cfg.logins}))
	m.metadata.client = cfg.httpClient
	m.accounts = cfg.accounts
	return m
}

func newMultiPass(apiKeys map[string]string, providers map[string]providerSpec) *MultiPass {
	return &MultiPass{
		apiKeyMu: new(sync.RWMutex), apiKeys: maps.Clone(apiKeys),
		runtimeAPIKeys: make(map[string]string),
		providers:      maps.Clone(providers),
		metadata:       newModelMetadataService(),
	}
}

// ForAccount creates a router with independent provider clients, preserving
// key overrides and the account-scoped metadata cache across conversations.
func (m *MultiPass) ForAccount(id string) *MultiPass {
	if m.accounts == nil {
		return m
	}
	next := newMultiPass(nil, m.providers)
	next.apiKeyMu, next.apiKeys, next.runtimeAPIKeys = m.apiKeyMu, m.apiKeys, m.runtimeAPIKeys
	next.metadata, next.accounts = m.metadata, m.accounts
	spec := defaultProviders(providerDeps{httpClient: m.metadata.client, logins: map[string]Login{chatGPTProvider: m.accounts.Login(id)}})[chatGPTProvider]
	next.providers[chatGPTProvider] = spec
	return next
}

func (m *MultiPass) routeLimits() *routeLimits { return &m.limits }

// SetAPIKey installs a process-local credential override. Runtime keys are
// deliberately kept out of configuration, environment variables, and session
// metadata; callers that want persistence should use an OS credential store.
func (m *MultiPass) SetAPIKey(provider, apiKey string) {
	provider = normalizeProvider(provider)
	if provider == "" || apiKey == "" {
		return
	}
	m.apiKeyMu.Lock()
	m.runtimeAPIKeys[provider] = apiKey
	m.apiKeyMu.Unlock()
	m.evictProviderClients(provider)
}

// ClearAPIKey removes only the process-local override, revealing any key that
// was supplied when MultiPass was constructed.
func (m *MultiPass) ClearAPIKey(provider string) {
	provider = normalizeProvider(provider)
	m.apiKeyMu.Lock()
	delete(m.runtimeAPIKeys, provider)
	m.apiKeyMu.Unlock()
	m.evictProviderClients(provider)
}

func (m *MultiPass) evictProviderClients(provider string) {
	m.clientMu.Lock()
	defer m.clientMu.Unlock()
	cur := m.clients.Load()
	if cur == nil {
		return
	}
	found := false
	for k := range *cur {
		if k.provider == provider {
			found = true
			break
		}
	}
	if !found {
		return
	}
	next := make(map[providerClientKey]LLM, len(*cur))
	for k, v := range *cur {
		if k.provider != provider {
			next[k] = v
		}
	}
	if len(next) == 0 {
		m.clients.Store(nil)
		return
	}
	m.clients.Store(&next)
}

// MissingAPIKey reports whether a request for model against baseURL would be
// refused for lack of a credential, naming the environment variable that
// supplies it. Keyless providers and custom endpoints never report missing.
func (m *MultiPass) MissingAPIKey(model, baseURL string) (envVar string, missing bool) {
	provider, _, ok := splitModelProvider(model)
	if !ok {
		return "", false
	}
	if !m.providers[provider].needsKey(baseURL) || m.apiKey(provider) != "" {
		return "", false
	}
	return getEnvVarNameForProvider(provider), true
}

// APIKeySource reports where the effective key comes from without exposing it.
// The empty string means no key is configured.
func (m *MultiPass) APIKeySource(provider string) string {
	provider = normalizeProvider(provider)
	m.apiKeyMu.RLock()
	defer m.apiKeyMu.RUnlock()
	if m.runtimeAPIKeys[provider] != "" {
		return "session"
	}
	if m.apiKeys[provider] != "" {
		return "environment"
	}
	return ""
}

// HasConfiguredAPIKey reports whether provider has an environment-supplied key
// beneath any process-local override.
func (m *MultiPass) HasConfiguredAPIKey(provider string) bool {
	provider = normalizeProvider(provider)
	m.apiKeyMu.RLock()
	defer m.apiKeyMu.RUnlock()
	return m.apiKeys[provider] != ""
}

func (m *MultiPass) apiKey(provider string) string {
	m.apiKeyMu.RLock()
	defer m.apiKeyMu.RUnlock()
	if key := m.runtimeAPIKeys[provider]; key != "" {
		return key
	}
	return m.apiKeys[provider]
}

// LoginRequired reports whether a request for model would be refused for
// lack of a sign-in: its provider needs one and none is in place.
func (m *MultiPass) LoginRequired(model string) bool {
	provider, _, ok := splitModelProvider(model)
	if !ok {
		return false
	}
	spec := m.providers[provider]
	return spec.signIn && !spec.signedIn()
}

// Account describes the sign-in a provider is using, without revealing
// credential material; ok is false when the provider has none or needs
// none.
func (m *MultiPass) Account(provider string) (Account, bool) {
	spec := m.providers[normalizeProvider(provider)]
	if spec.login == nil {
		return Account{}, false
	}
	return spec.login.Account()
}

// ChatCompletionStream routes the request to the provider named by its model
// prefix: it scopes the base URL, enforces service-tier eligibility, strips
// the prefix and fills the API key before delegating. Agent.Run prepares each
// iteration and direct callers use Prepare for other model adaptations.
func (m *MultiPass) ChatCompletionStream(ctx context.Context, req *CompletionRequest, processor EventStreamProcessor) <-chan *messages.StreamEvent {
	// Work on a copy so we don't mutate the caller's request
	localReq := *req
	req = &localReq

	// Parse the model string to extract provider and actual model name
	provider, actualModel, ok := splitModelProvider(req.Model)
	if !ok {
		return streamError(ctx, processor, fmt.Errorf("model must include provider prefix (e.g., 'openai/gpt-5.4', 'anthropic/claude-sonnet-4-6'). Got: %s", req.Model))
	}

	spec := m.providers[provider]
	req.BaseURL = spec.scopeBaseURL(req.BaseURL)

	if req.ModelHost != "" && !spec.hostRouting {
		return streamError(ctx, processor, fmt.Errorf("modelhost is supported only for OpenRouter"))
	}
	// Shared wire builders do not know which provider prefix selected them.
	// Enforce tier eligibility before stripping it, even without Prepare.
	omitServiceTier(m.providers, req, req.KnownCapabilities())
	req.Model = actualModel

	// Populate or validate the API key; the provider table says which
	// requests may go without one.
	if req.APIKey == "" {
		if key := m.apiKey(provider); key != "" {
			req.APIKey = key
		} else if spec.needsKey(req.BaseURL) {
			envVar := getEnvVarNameForProvider(provider)
			return streamError(ctx, processor, fmt.Errorf("missing API key for provider '%s'. Set the %s environment variable.", provider, envVar))
		}
	}
	if !spec.signedIn() {
		return streamError(ctx, processor, fmt.Errorf("provider '%s' needs a sign-in: %w", provider, ErrNotSignedIn))
	}

	// Reuse or create a provider client for this request.
	client, err := m.clientFor(provider, req.APIKey, req.BaseURL)
	if err != nil {
		return streamError(ctx, processor, err)
	}

	return client.ChatCompletionStream(ctx, req, processor)
}

// clientFor returns a cached provider client for (provider, apiKey, baseURL),
// building and storing one on first use. Readers consult an immutable map
// snapshot so concurrent requests incur no lock contention or per-call client
// allocations while keeping credentials and endpoints isolated.
func (m *MultiPass) clientFor(provider, apiKey, baseURL string) (LLM, error) {
	spec, ok := m.providers[provider]
	if !ok {
		return nil, fmt.Errorf("unknown provider '%s'. Valid providers: %s", provider, strings.Join(slices.Sorted(maps.Keys(m.providers)), ", "))
	}
	baseURL = spec.scopeBaseURL(baseURL)
	if baseURL == "" {
		baseURL = spec.defaultBaseURL
	}
	key := providerClientKey{provider: provider, apiKey: apiKey, baseURL: baseURL}
	if cur := m.clients.Load(); cur != nil {
		if client := (*cur)[key]; client != nil {
			return client, nil
		}
	}

	m.clientMu.Lock()
	defer m.clientMu.Unlock()
	cur := m.clients.Load()
	if cur != nil {
		if client := (*cur)[key]; client != nil {
			return client, nil
		}
	}
	client, err := spec.new(apiKey, baseURL)
	if err != nil {
		return nil, err
	}
	var next map[providerClientKey]LLM
	if cur == nil || len(*cur) >= maxCachedProviderClients {
		next = map[providerClientKey]LLM{key: client}
	} else {
		next = make(map[providerClientKey]LLM, len(*cur)+1)
		maps.Copy(next, *cur)
		next[key] = client
	}
	m.clients.Store(&next)
	return client, nil
}

func streamError(ctx context.Context, processor EventStreamProcessor, err error) <-chan *messages.StreamEvent {
	return processor.ProcessMessagesToEvents(ctx, singleErrorMessage(err))
}

func singleErrorMessage(err error) <-chan messages.ChatMessage {
	errorChan := make(chan messages.ChatMessage, 1)

	msg := messages.ChatMessage{
		Role:    messages.MessageRoleAssistant,
		Content: fmt.Sprintf("Error: %v", err),
	}
	msg.SetError(err)

	errorChan <- msg
	close(errorChan)
	return errorChan
}

const defaultEmbeddingTimeout = 120 * time.Second

// Embed routes an embedding request to the provider selected by Model prefix.
func Embed(ctx context.Context, req *EmbeddingRequest, opts ...ClientOption) (*EmbeddingResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("embedding request is required")
	}
	if strings.TrimSpace(req.Model) == "" {
		return nil, fmt.Errorf("embedding request model is required")
	}
	if len(req.Input) == 0 {
		return nil, fmt.Errorf("embedding request input is required")
	}

	provider, model, ok := splitModelProvider(req.Model)
	if !ok {
		return nil, fmt.Errorf("embedding model must include provider prefix (e.g., 'openai/text-embedding-3-large'). got: %s", req.Model)
	}

	if model == "" {
		return nil, fmt.Errorf("embedding model name cannot be empty for provider %q", provider)
	}
	spec := defaultProviders(providerDeps{httpClient: resolveClientConfig(opts...).httpClient})[provider]
	if spec.embed == nil {
		return nil, fmt.Errorf("unsupported embedding provider %q", provider)
	}
	if req.TaskType != "" && !spec.embedTaskTypes {
		slog.Warn("embedding_task_type_ignored", "provider", provider, "task_type", req.TaskType)
	}
	apiKey, err := resolveEmbeddingAPIKey(provider, req.APIKey, req.BaseURL)
	if err != nil {
		return nil, err
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultEmbeddingTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return spec.embed(ctx, req, model, apiKey)
}

// resolveEmbeddingAPIKey applies the provider table's credential rule, so an
// endpoint that is keyless for chat is keyless for embeddings too.
func resolveEmbeddingAPIKey(provider, explicit, baseURL string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if spec := providerFor(provider); spec.new != nil && !spec.requiresKey(baseURL) {
		return "", nil
	}
	envVar := getEnvVarNameForProvider(provider)
	key := os.Getenv(envVar)
	if key == "" {
		return "", fmt.Errorf("missing API key for provider '%s'. set the %s environment variable", provider, envVar)
	}
	return key, nil
}
