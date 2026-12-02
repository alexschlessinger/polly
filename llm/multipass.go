package llm

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/alexschlessinger/pollytool/llm/anthropic"
	"github.com/alexschlessinger/pollytool/llm/codex"
	"github.com/alexschlessinger/pollytool/llm/deepseek"
	"github.com/alexschlessinger/pollytool/llm/gemini"
	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/ollama"
	"github.com/alexschlessinger/pollytool/llm/openai"
	"github.com/alexschlessinger/pollytool/llm/openrouter"
	"github.com/alexschlessinger/pollytool/llm/qwencloud"
	"github.com/alexschlessinger/pollytool/llm/replay"
	"github.com/alexschlessinger/pollytool/messages"
)

type providerFactory func(apiKey, baseURL string) (LLM, error)

// metadataFetcher reads a provider's model catalog, or one model's record
// when the target names a model. Each provider package exports one.
type metadataFetcher func(context.Context, *http.Client, ModelTarget) (ModelCatalog, error)

// providerEntry pairs a provider prefix with its spec in canonical display order.
type providerEntry struct {
	name string
	spec providerSpec
}

// providerSpec is everything the package knows about one provider prefix:
// how to build its chat client, the endpoint used when a request names
// none, whether a request may go without a credential, and the optional
// capabilities only some providers offer. Chat routing, embeddings,
// context-window discovery, and CLI/control registries all read this one
// table, so a provider is described in exactly one place.
type providerSpec struct {
	metadata metadataFetcher
	new      providerFactory
	// internal hides test/fixture providers from public provider listings.
	internal bool
	// controlBackend marks providers served by the control daemon backend.
	controlBackend bool
	// defaultBaseURL fills an empty request base URL before new runs. Empty
	// lets the provider client choose its own endpoint and API mode.
	defaultBaseURL string
	// catalogBaseURL is where the model catalog lives when defaultBaseURL is
	// empty.
	catalogBaseURL string
	// nativeEndpoint marks a provider served only by its own API: a global
	// OpenAI-compatible base URL never applies to it.
	nativeEndpoint bool
	// schemaViaTool marks a provider that carries a response schema in a tool
	// rather than through native structured output, so a model advertising
	// none still accepts the request.
	schemaViaTool bool
	// keyless reports whether a request with the given (undefaulted) base
	// URL may proceed without an API key. nil means a key is always required.
	keyless func(baseURL string) bool
	// keylessCatalog reports that the model catalog is public.
	keylessCatalog bool
	// lazyCatalogDetails reports that catalog listings omit per-model details
	// and should be resolved lazily for typed prefixes in pickers.
	lazyCatalogDetails bool
	// hostRouting accepts CompletionRequest.ModelHost to pin one route.
	hostRouting bool
	// splitHost separates a model id from the route suffix it may carry.
	splitHost func(model string) (name, host string)
	// routedCatalog marks a catalog whose named lookups return per-route
	// endpoints that omit model-wide policy, which the router merges back
	// from the listing. catalogVersion salts its cache key when the decoded
	// shape changes.
	routedCatalog  bool
	catalogVersion string
	// alwaysPrepareCapabilities ensures PrepareCapabilities runs with zero
	// capabilities even when metadata lookup returns nil (e.g. a gateway
	// whose thinking policy requires explicit offline resolution).
	alwaysPrepareCapabilities bool
	// thinkingEfforts is the effort vocabulary the provider's API accepts
	// when a model advertises no list of its own. nil keeps every advertised
	// word: a native provider clamps a level it cannot spell (OpenAI folds
	// max into xhigh) instead of rejecting the request.
	thinkingEfforts []string
	// resolveThinking renders an effort as the provider resolves it and
	// rejects one it would refuse, for settings display and for the forms
	// that save an effort. nil means the provider clamps whatever it is
	// given, so there is nothing to report and nothing to refuse.
	resolveThinking func(ThinkingEffort, ModelCapabilities) (string, error)
	// adaptRequestThinking adapts a request's thinking preference during
	// PrepareCapabilities and returns any user-facing adaptation notice.
	// nil uses the default adaptation.
	adaptRequestThinking func(req *CompletionRequest, c ModelCapabilities) string
	// adaptSampling clears from a request the sampling controls the
	// provider's API or the target model would not take, and returns a note
	// for each one cleared. The wire builder applies the same rules, so
	// preparing a request only makes the omission visible. nil sends every
	// control.
	adaptSampling func(req *CompletionRequest, target ModelTarget) []RequestAdaptation
	// promptCacheFingerprint returns extra provider-specific request identity
	// folded into the prompt cache key. nil adds none.
	promptCacheFingerprint func(req *CompletionRequest, target ModelTarget) string
	// supportsTier checks the same model and catalog policy as the wire builder.
	// Nil means this provider has no selectable service tier.
	supportsTier func(model, tier string, caps ModelCapabilities) bool
	// inputWindow marks a provider whose models' context window bounds their
	// input alone, their output having a limit of its own: requests keep no
	// room in the window for the reply.
	inputWindow bool
	// replaysReasoning marks a provider that sends an assistant message's
	// plain reasoning text back on later requests (as reasoning_content),
	// so the projection charges it. Others replay only the signed or
	// encrypted state their metadata holds, if any.
	replaysReasoning bool
	// reasoningReplayKeys names the metadata keys under which this provider
	// stores opaque reasoning replay payloads, used by route-agnostic token
	// estimation when no target provider is known.
	reasoningReplayKeys []string
	// reasoningTokens charges only the signed/encrypted state the provider's
	// replay helpers select for the target route, model and message shape.
	// nil means no opaque reasoning is replayed.
	reasoningTokens func(messages.ChatMessage, ModelTarget) int
	// embed serves embedding requests; nil when the provider has none.
	// embedTaskTypes reports that the embedding API accepts a task type.
	embed          func(ctx context.Context, req *EmbeddingRequest, model, apiKey string) (*EmbeddingResponse, error)
	embedTaskTypes bool
	// signIn marks a provider served on a signed-in account rather than
	// an API key; login is that sign-in, nil until the router is given
	// one, and requests are refused until then.
	signIn         bool
	login          Login
	loginLabel     string
	openLoginStore func(path string) LoginStore
}

// signedIn reports whether the provider can be asked for a completion as
// far as its sign-in goes: providers on API keys always can.
func (p providerSpec) signedIn() bool {
	if !p.signIn {
		return true
	}
	if p.login == nil {
		return false
	}
	_, ok := p.login.Account()
	return ok
}

// providerDeps is what the provider table is built with: the HTTP client
// every provider shares and the sign-ins by provider name.
type providerDeps struct {
	httpClient *http.Client
	logins     map[string]Login
}

// requiresKey reports whether a request against baseURL needs a credential.
func (p providerSpec) requiresKey(baseURL string) bool {
	return p.keyless == nil || !p.keyless(baseURL)
}

// scopeBaseURL drops a caller's base URL for providers it cannot apply to.
func (p providerSpec) scopeBaseURL(baseURL string) string {
	if p.nativeEndpoint {
		return ""
	}
	return baseURL
}

// routeHost returns the route a model id pins through its suffix, or "".
func (p providerSpec) routeHost(model string) string {
	if p.splitHost == nil {
		return ""
	}
	_, host := p.splitHost(model)
	return host
}

// providerOrder holds the default provider specs in canonical display order.
var providerOrder = sync.OnceValue(func() []providerEntry { return defaultProviderEntries(providerDeps{}) })

// providerTable is the default provider table for paths that have no
// MultiPass in hand: request targets, route hosts, and embeddings.
var providerTable = sync.OnceValue(func() map[string]providerSpec { return defaultProviders(providerDeps{}) })

// allReasoningReplayKeys lists every unique metadata key under which providers
// store opaque replayed reasoning, derived from the provider table.
var allReasoningReplayKeys = sync.OnceValue(func() []string {
	seen := map[string]bool{}
	var keys []string
	for _, entry := range providerOrder() {
		for _, key := range entry.spec.reasoningReplayKeys {
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			keys = append(keys, key)
		}
	}
	return keys
})

// needsKey reports whether a request against the caller's base URL needs a
// credential once the URL is scoped to what the provider accepts.
func (p providerSpec) needsKey(baseURL string) bool {
	return p.new != nil && p.requiresKey(p.scopeBaseURL(baseURL))
}

// ModelProviders lists every public chat/completion provider prefix in
// canonical order.
func ModelProviders() []string {
	var out []string
	for _, entry := range providerOrder() {
		if !entry.spec.internal {
			out = append(out, entry.name)
		}
	}
	return out
}

// EmbedProviders lists every public provider prefix that supports embeddings
// in canonical order.
func EmbedProviders() []string {
	var out []string
	for _, entry := range providerOrder() {
		if !entry.spec.internal && entry.spec.embed != nil {
			out = append(out, entry.name)
		}
	}
	return out
}

// APIKeyEnvVars returns a fresh map from provider prefix to environment
// variable name for every public provider that accepts an API key.
func APIKeyEnvVars() map[string]string {
	out := make(map[string]string)
	for _, entry := range providerOrder() {
		if !entry.spec.internal && !entry.spec.signIn {
			out[entry.name] = getEnvVarNameForProvider(entry.name)
		}
	}
	return out
}

// ControlBackendAPIKeyEnvVars returns a fresh map from provider prefix to
// environment variable name for providers served by the control backend.
func ControlBackendAPIKeyEnvVars() map[string]string {
	out := make(map[string]string)
	for _, entry := range providerOrder() {
		if !entry.spec.internal && !entry.spec.signIn && entry.spec.controlBackend {
			out[entry.name] = getEnvVarNameForProvider(entry.name)
		}
	}
	return out
}

// LoadAPIKeysFromEnv loads API keys from the process environment for every
// public API-key provider.
func LoadAPIKeysFromEnv() map[string]string {
	vars := APIKeyEnvVars()
	keys := make(map[string]string, len(vars))
	for provider, envVar := range vars {
		keys[provider] = os.Getenv(envVar)
	}
	return keys
}

// ProviderKeylessWithBaseURL reports whether provider runs without an API key
// when given a custom base URL.
func ProviderKeylessWithBaseURL(provider string) bool {
	spec := providerFor(provider)
	return spec.new != nil && !spec.signIn && !spec.needsKey("https://custom.invalid")
}

// ProviderSupportsHostRouting reports whether provider accepts ModelHost to
// pin an upstream route.
func ProviderSupportsHostRouting(provider string) bool {
	return providerFor(provider).hostRouting
}

// ProviderSplitsHostSuffix reports whether provider parses a :host suffix
// directly from model IDs.
func ProviderSplitsHostSuffix(provider string) bool {
	return providerFor(provider).splitHost != nil
}

// ProviderHasRoutedEndpoints reports whether provider exposes per-endpoint
// :host completions in model pickers.
func ProviderHasRoutedEndpoints(provider string) bool {
	spec := providerFor(provider)
	return spec.hostRouting || spec.splitHost != nil
}

// ProviderLazyCatalogDetails reports whether provider's catalog listing omits
// per-model details until fetched lazily.
func ProviderLazyCatalogDetails(provider string) bool {
	return providerFor(provider).lazyCatalogDetails
}

// ProviderRequiresKey reports whether a request for model (provider/name)
// against baseURL needs a credential under the default provider table.
func ProviderRequiresKey(model, baseURL string) bool {
	provider, _, _ := strings.Cut(model, "/")
	return providerFor(provider).needsKey(baseURL)
}

// ThinkingEffortWordsFor lists the effort words worth offering for model
// (provider/name): the provider's own vocabulary, narrowed further by the
// model's capabilities when a caller has them cached. A provider that clamps
// rather than rejects keeps every advertised word, so an empty
// ModelCapabilities is always a safe argument.
func ThinkingEffortWordsFor(model string, c ModelCapabilities) []string {
	provider, _, _ := strings.Cut(model, "/")
	return contract.ThinkingEffortWordsIn(providerFor(provider).thinkingEfforts, c)
}

// ResolveThinkingFor renders an effort the way model's provider resolves it,
// and reports an effort that provider would reject. An empty display means a
// provider with nothing to say: it clamps what it is given, so the saved
// preference describes itself.
func ResolveThinkingFor(model string, e ThinkingEffort, c ModelCapabilities) (string, error) {
	provider, _, _ := strings.Cut(model, "/")
	spec := providerFor(provider)
	if spec.resolveThinking == nil {
		return "", nil
	}
	return spec.resolveThinking(e, c)
}

// ProviderKeyEnvVar names the environment variable that supplies a
// provider's credential.
func ProviderKeyEnvVar(provider string) string { return getEnvVarNameForProvider(provider) }

// providerFor looks a provider prefix up in the default table.
func providerFor(provider string) providerSpec {
	return providerTable()[strings.ToLower(provider)]
}

type providerClientKey struct {
	provider string
	apiKey   string
	baseURL  string
}

const maxCachedProviderClients = 64

// MultiPass routes requests to different LLM providers based on model prefix.
type MultiPass struct {
	apiKeyMu       sync.RWMutex
	apiKeys        map[string]string
	runtimeAPIKeys map[string]string
	clientMu       sync.Mutex
	clients        atomic.Pointer[map[providerClientKey]LLM]
	providers      map[string]providerSpec
	metadata       *modelMetadataService
}

// getEnvVarNameForProvider returns the environment variable name for the given provider
func getEnvVarNameForProvider(provider string) string {
	return "POLLYTOOL_" + strings.ToUpper(provider) + "KEY"
}

// NewMultiPass creates a new multi-provider router using a snapshot of the
// provided API keys.
func NewMultiPass(apiKeys map[string]string, opts ...ClientOption) *MultiPass {
	cfg := resolveClientConfig(opts...)
	m := newMultiPass(apiKeys, defaultProviders(providerDeps{httpClient: cfg.httpClient, logins: cfg.logins}))
	m.metadata.client = cfg.httpClient
	return m
}

func newMultiPass(apiKeys map[string]string, providers map[string]providerSpec) *MultiPass {
	return &MultiPass{
		apiKeys:        maps.Clone(apiKeys),
		runtimeAPIKeys: make(map[string]string),
		providers:      maps.Clone(providers),
		metadata:       newModelMetadataService(),
	}
}

// SetAPIKey installs a process-local credential override. Runtime keys are
// deliberately kept out of configuration, environment variables, and session
// metadata; callers that want persistence should use an OS credential store.
func (m *MultiPass) SetAPIKey(provider, apiKey string) {
	provider = strings.ToLower(strings.TrimSpace(provider))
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
	provider = strings.ToLower(strings.TrimSpace(provider))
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
	provider, _, ok := strings.Cut(model, "/")
	if !ok {
		return "", false
	}
	provider = strings.ToLower(provider)
	if !m.providers[provider].needsKey(baseURL) || m.apiKey(provider) != "" {
		return "", false
	}
	return getEnvVarNameForProvider(provider), true
}

// APIKeySource reports where the effective key comes from without exposing it.
// The empty string means no key is configured.
func (m *MultiPass) APIKeySource(provider string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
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
	provider = strings.ToLower(strings.TrimSpace(provider))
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

const defaultHuggingFaceBaseURL = "https://router.huggingface.co/v1"

// customEndpointKeyless lets an OpenAI-compatible request against a
// user-supplied endpoint run without a credential.
func customEndpointKeyless(baseURL string) bool { return strings.TrimSpace(baseURL) != "" }

func alwaysKeyless(string) bool { return true }

// splitHuggingFaceModel separates the ":provider" route suffix a Hugging
// Face model id may carry.
func splitHuggingFaceModel(model string) (string, string) {
	if name, host, ok := strings.Cut(model, ":"); ok {
		return name, host
	}
	return model, ""
}

// responsesReasoningTokens sizes the items the provider's replay helper
// selected, without encoding their potentially large encrypted payloads. The
// small fixed charges approximate JSON framing, as jsonLength does for metadata.
func responsesReasoningTokens(items []openai.ResponseInputItem) int {
	n := 0
	for _, item := range items {
		n += len(item.ID) + len(item.EncryptedContent) + 64
		if item.Summary != nil {
			for _, part := range *item.Summary {
				n += len(part.Type) + len(part.Text) + 24
			}
		}
	}
	return (n + 2) / 3
}

// codexLoginStore adapts *codex.Store to the provider-agnostic LoginStore contract.
type codexLoginStore struct{ *codex.Store }

func (s codexLoginStore) StartBrowserLogin() (BrowserLogin, error) {
	l, err := s.Store.StartLogin()
	if err != nil {
		return nil, err
	}
	return l, nil
}

func (s codexLoginStore) StartDeviceLogin(ctx context.Context) (DeviceLogin, error) {
	d, err := s.Store.StartDeviceLogin(ctx)
	if err != nil {
		return nil, err
	}
	return d, nil
}

// defaultProviders builds the provider lookup table from defaultProviderEntries.
func defaultProviders(deps providerDeps) map[string]providerSpec {
	entries := defaultProviderEntries(deps)
	out := make(map[string]providerSpec, len(entries))
	for _, entry := range entries {
		out[entry.name] = entry.spec
	}
	return out
}

// defaultProviderEntries is the provider table in canonical display order.
// Add a provider here and every router, registry, and CLI/control helper
// knows it; nothing else in the package names one.
func defaultProviderEntries(deps providerDeps) []providerEntry {
	httpClient := deps.httpClient
	return []providerEntry{
		{
			name: "openai",
			spec: providerSpec{
				controlBackend: true,
				metadata:       openai.ListModels,
				// An empty base URL keeps the native Responses API; any other
				// endpoint is Chat Completions.
				catalogBaseURL: "https://api.openai.com/v1",
				new: func(apiKey, baseURL string) (LLM, error) {
					return openai.NewProvider(apiKey, baseURL, openai.WithHTTPClient(httpClient)), nil
				},
				keyless:      customEndpointKeyless,
				supportsTier: openai.SupportsServiceTier,
				adaptSampling: func(req *CompletionRequest, target ModelTarget) []RequestAdaptation {
					// A custom endpoint uses Chat Completions, which carries
					// every control.
					if strings.TrimSpace(target.BaseURL) != "" {
						return nil
					}
					return openai.AdaptResponsesSampling(req)
				},
				reasoningReplayKeys: []string{openai.ResponsesReasoningItemsKey},
				reasoningTokens: func(msg messages.ChatMessage, target ModelTarget) int {
					// A custom endpoint uses Chat Completions, not Responses.
					if strings.TrimSpace(target.BaseURL) != "" {
						return 0
					}
					return responsesReasoningTokens(openai.ReplayReasoningItems(msg, target.Model))
				},
				embed: func(ctx context.Context, req *EmbeddingRequest, model, key string) (*EmbeddingResponse, error) {
					return openai.Embed(ctx, req, model, key, openai.WithHTTPClient(httpClient))
				},
			},
		},
		{
			name: "anthropic",
			spec: providerSpec{
				controlBackend: true,
				metadata:       anthropic.ListModels,
				defaultBaseURL: "https://api.anthropic.com/v1",
				nativeEndpoint: true,
				schemaViaTool:  true,
				adaptSampling: func(req *CompletionRequest, target ModelTarget) []RequestAdaptation {
					return anthropic.AdaptSampling(req, target.Model)
				},
				reasoningReplayKeys: []string{anthropic.ThinkingBlocksKey},
				reasoningTokens: func(msg messages.ChatMessage, _ ModelTarget) int {
					n := 0
					for _, block := range anthropic.ReplayThinkingBlocks(msg) {
						n += len(block.ThinkingText()) + len(block.Signature) + len(block.Data) + 48
					}
					return (n + 2) / 3
				},
				new: func(apiKey, baseURL string) (LLM, error) {
					return anthropic.NewProvider(apiKey, baseURL, anthropic.WithHTTPClient(httpClient)), nil
				},
			},
		},
		{
			name: "gemini",
			spec: providerSpec{
				metadata:       gemini.ListModels,
				defaultBaseURL: "https://generativelanguage.googleapis.com/v1beta",
				nativeEndpoint: true,
				inputWindow:    true,
				adaptSampling: func(req *CompletionRequest, target ModelTarget) []RequestAdaptation {
					return gemini.AdaptSampling(req, target.Model)
				},
				reasoningReplayKeys: []string{gemini.ThoughtSignaturesKey},
				reasoningTokens: func(msg messages.ChatMessage, _ ModelTarget) int {
					n := 0
					for _, call := range msg.ToolCalls {
						if signature := gemini.ReplayThoughtSignature(msg, call.ID); len(signature) > 0 {
							n += base64.StdEncoding.EncodedLen(len(signature)) + 24
						}
					}
					return (n + 2) / 3
				},
				new: func(apiKey, baseURL string) (LLM, error) {
					return gemini.NewProvider(apiKey, baseURL, gemini.WithHTTPClient(httpClient))
				},
				embed: func(ctx context.Context, req *EmbeddingRequest, model, key string) (*EmbeddingResponse, error) {
					return gemini.Embed(ctx, req, model, key, gemini.WithHTTPClient(httpClient))
				},
				embedTaskTypes: true,
			},
		},
		{
			name: "ollama",
			spec: providerSpec{
				metadata: ollama.ListModels,
				new: func(apiKey, baseURL string) (LLM, error) {
					return ollama.NewProvider(baseURL, apiKey, ollama.WithHTTPClient(httpClient)), nil
				},
				defaultBaseURL:     ollama.DefaultBaseURL,
				keyless:            alwaysKeyless,
				keylessCatalog:     true,
				lazyCatalogDetails: true,
			},
		},
		{
			name: "huggingface",
			spec: providerSpec{
				controlBackend: true,
				metadata:       openai.ListHuggingFaceModels,
				new: func(apiKey, baseURL string) (LLM, error) {
					return openai.NewProvider(apiKey, baseURL, openai.WithHTTPClient(httpClient)), nil
				},
				defaultBaseURL: defaultHuggingFaceBaseURL,
				keylessCatalog: true,
				splitHost:      splitHuggingFaceModel,
			},
		},
		{
			name: "deepseek",
			spec: providerSpec{
				controlBackend: true,
				metadata:       deepseek.ListModels,
				new: func(apiKey, baseURL string) (LLM, error) {
					return deepseek.NewProvider(apiKey, baseURL, deepseek.WithHTTPClient(httpClient)), nil
				},
				defaultBaseURL:   deepseek.DefaultBaseURL,
				replaysReasoning: true,
			},
		},
		{
			name: "qwencloud",
			spec: providerSpec{
				metadata: qwencloud.ListModels,
				new: func(apiKey, baseURL string) (LLM, error) {
					return qwencloud.NewProvider(apiKey, baseURL, qwencloud.WithHTTPClient(httpClient)), nil
				},
				defaultBaseURL:   qwencloud.DefaultBaseURL,
				replaysReasoning: true,
			},
		},
		{
			name: "openrouter",
			spec: providerSpec{
				controlBackend: true,
				metadata:       openrouter.ListModels,
				new: func(apiKey, baseURL string) (LLM, error) {
					return openrouter.NewProvider(apiKey, baseURL, openrouter.WithHTTPClient(httpClient)), nil
				},
				defaultBaseURL:            openrouter.DefaultBaseURL,
				keylessCatalog:            true,
				hostRouting:               true,
				routedCatalog:             true,
				catalogVersion:            "reasoning-policy-v2",
				alwaysPrepareCapabilities: true,
				thinkingEfforts:           openrouter.Efforts,
				resolveThinking: func(e ThinkingEffort, c ModelCapabilities) (string, error) {
					resolved, err := openrouter.ResolveThinking(e, c)
					return resolved.Display, err
				},
				adaptRequestThinking: func(req *CompletionRequest, c ModelCapabilities) string {
					return openrouter.ResolveRequestThinking(req.ThinkingEffort, c).Notice
				},
				promptCacheFingerprint: func(req *CompletionRequest, target ModelTarget) string {
					return openrouter.PromptCacheFingerprint(req, target.Model)
				},
				reasoningReplayKeys: []string{openrouter.MetadataKey},
				reasoningTokens: func(msg messages.ChatMessage, target ModelTarget) int {
					// OpenRouter replays exactly what openrouter.Replay returns, in place
					// of the reasoning the message holds.
					plain, details := openrouter.Replay(msg, openrouter.Endpoint(target.BaseURL), target.Model)
					if details != nil {
						return estimatedStringTokens(string(details))
					}
					return estimatedStringTokens(plain)
				},
			},
		},
		// codex serves OpenAI's Codex backend on a signed-in ChatGPT
		// account: no API key, a sign-in instead, and only its own
		// endpoint. Its catalog is read on the sign-in too.
		{
			name: "codex",
			spec: providerSpec{
				metadata: func(ctx context.Context, client *http.Client, t ModelTarget) (ModelCatalog, error) {
					return codex.ListModels(ctx, client, t, deps.logins["codex"])
				},
				new: func(_, baseURL string) (LLM, error) {
					return codex.NewProvider(deps.logins["codex"], baseURL, codex.WithHTTPClient(httpClient)), nil
				},
				defaultBaseURL: codex.DefaultBaseURL,
				nativeEndpoint: true,
				inputWindow:    true,
				keyless:        alwaysKeyless,
				keylessCatalog: true,
				catalogVersion: "service-tiers-v2",
				supportsTier: func(_ string, tier string, caps ModelCapabilities) bool {
					return codex.SupportsServiceTier(tier, caps)
				},
				adaptSampling: func(req *CompletionRequest, _ ModelTarget) []RequestAdaptation {
					return codex.AdaptSampling(req)
				},
				signIn:              true,
				login:               deps.logins["codex"],
				loginLabel:          "ChatGPT",
				openLoginStore:      func(path string) LoginStore { return codexLoginStore{codex.NewStore(path)} },
				reasoningReplayKeys: []string{openai.ResponsesReasoningItemsKey},
				reasoningTokens: func(msg messages.ChatMessage, target ModelTarget) int {
					return responsesReasoningTokens(codex.ReplayReasoningItems(msg, target.Model))
				},
			},
		},
		// replay plays a headless shot fixture's scripted turns; it answers
		// only a model a fixture was installed for and is keyless because
		// there is no upstream. A global base URL never applies.
		{
			name: "replay",
			spec: providerSpec{
				internal:       true,
				metadata:       replay.ListModels,
				new:            func(apiKey, baseURL string) (LLM, error) { return replay.NewProvider(), nil },
				nativeEndpoint: true,
				keyless:        alwaysKeyless,
				keylessCatalog: true,
			},
		},
	}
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
	provider, actualModel, ok := strings.Cut(req.Model, "/")
	if !ok {
		err := fmt.Errorf("model must include provider prefix (e.g., 'openai/gpt-5.4', 'anthropic/claude-sonnet-4-6'). Got: %s", req.Model)
		return processor.ProcessMessagesToEvents(ctx, singleErrorMessage(err))
	}

	provider = strings.ToLower(provider)
	spec := m.providers[provider]
	req.BaseURL = spec.scopeBaseURL(req.BaseURL)

	if req.ModelHost != "" && !spec.hostRouting {
		return processor.ProcessMessagesToEvents(ctx, singleErrorMessage(fmt.Errorf("modelhost is supported only for OpenRouter")))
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
			err := fmt.Errorf("missing API key for provider '%s'. Set the %s environment variable.", provider, envVar)
			return processor.ProcessMessagesToEvents(ctx, singleErrorMessage(err))
		}
	}
	if !spec.signedIn() {
		err := fmt.Errorf("provider '%s' needs a sign-in: %w", provider, ErrNotSignedIn)
		return processor.ProcessMessagesToEvents(ctx, singleErrorMessage(err))
	}

	// Reuse or create a provider client for this request.
	client, err := m.clientFor(provider, req.APIKey, req.BaseURL)
	if err != nil {
		return processor.ProcessMessagesToEvents(ctx, singleErrorMessage(err))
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
