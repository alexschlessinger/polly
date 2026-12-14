package llm

import "context"

// providerRouter is the optional router capability implemented by *MultiPass.
// Custom LLM clients without it have no process-local credentials and no
// provider-backed model catalog.
type providerRouter interface {
	MissingAPIKey(model, baseURL string) (string, bool)
	SetAPIKey(provider, apiKey string)
	ClearAPIKey(provider string)
	APIKeySource(provider string) string
	HasConfiguredAPIKey(provider string) bool
	LoginRequired(model string) bool
	Account(provider string) (Account, bool)
	SetModelMetadataCache(cache ModelMetadataCache)
	ListModels(ctx context.Context, t ModelTarget, refresh bool) (ModelCatalog, error)
	LookupModel(ctx context.Context, t ModelTarget, refresh bool) (ModelCatalog, error)
	cachedModelInfo(t ModelTarget) *ModelInfo
	modelMetadataIdentity(t ModelTarget) string
	routeLimits() *routeLimits
}

var _ providerRouter = (*MultiPass)(nil)

// SelectAccount changes the router for subsequent turns. Existing runs
// and derived agents retain their original immutable router.
func (a *Agent) SelectAccount(id string) {
	if m, ok := a.client.(*MultiPass); ok {
		a.selected.Store(m.ForAccount(id))
	}
}
func (a *Agent) currentClient() LLM {
	if m := a.selected.Load(); m != nil {
		return m
	}
	return a.client
}

// router returns the agent's provider router, or nil for a custom LLM client,
// which has no process-local credentials and no model catalog.
func (a *Agent) router() providerRouter {
	r, _ := a.currentClient().(providerRouter)
	return r
}

// HasProviderKeyOverrides reports whether the client supports process-local credentials.
func (a *Agent) HasProviderKeyOverrides() bool { return a.router() != nil }

// MissingAPIKey reports whether a request for model against baseURL would be
// refused for lack of a credential, naming the variable that supplies it.
// A client without a provider router refuses nothing.
func (a *Agent) MissingAPIKey(model, baseURL string) (envVar string, missing bool) {
	if r := a.router(); r != nil {
		return r.MissingAPIKey(model, baseURL)
	}
	return "", false
}

// SetProviderAPIKey installs a process-local provider credential when the
// agent is backed by MultiPass. It returns false for custom LLM clients.
func (a *Agent) SetProviderAPIKey(provider, apiKey string) bool {
	r := a.router()
	if r == nil {
		return false
	}
	r.SetAPIKey(provider, apiKey)
	return true
}

// ClearProviderAPIKey removes a process-local override without changing an
// environment-provided credential.
func (a *Agent) ClearProviderAPIKey(provider string) bool {
	r := a.router()
	if r == nil {
		return false
	}
	r.ClearAPIKey(provider)
	return true
}

// ProviderAPIKeySource reports "session", "environment", or "" without
// revealing credential material.
func (a *Agent) ProviderAPIKeySource(provider string) string {
	if r := a.router(); r != nil {
		return r.APIKeySource(provider)
	}
	return ""
}

// HasConfiguredProviderAPIKey reports whether provider has an environment key
// beneath any process-local override.
func (a *Agent) HasConfiguredProviderAPIKey(provider string) bool {
	if r := a.router(); r != nil {
		return r.HasConfiguredAPIKey(provider)
	}
	return false
}

// LoginRequired reports whether a request for model would be refused for
// lack of a sign-in. A client without a provider router refuses nothing.
func (a *Agent) LoginRequired(model string) bool {
	if r := a.router(); r != nil {
		return r.LoginRequired(model)
	}
	return false
}

// ProviderAccount describes the sign-in a provider is using, without
// revealing credential material.
func (a *Agent) ProviderAccount(provider string) (Account, bool) {
	if r := a.router(); r != nil {
		return r.Account(provider)
	}
	return Account{}, false
}

// DiscoverModelContextWindow uses the agent's effective process-local
// credential without exposing it to the caller.
func (a *Agent) DiscoverModelContextWindow(ctx context.Context, model string) (int, error) {
	return discoverContextWindow(ctx, a, targetForRequest(&CompletionRequest{Model: model}))
}

func (a *Agent) SetModelMetadataCache(cache ModelMetadataCache) {
	if r := a.router(); r != nil {
		r.SetModelMetadataCache(cache)
	}
}

// CachedModelInfo reads only in-memory metadata. It neither waits for a fetch
// nor accesses storage/network, so completion and settings rendering stay fast.
func (a *Agent) CachedModelInfo(t ModelTarget) *ModelInfo {
	if r := a.router(); r != nil {
		return r.cachedModelInfo(t)
	}
	return nil
}

func (a *Agent) ListModels(ctx context.Context, t ModelTarget, refresh bool) (ModelCatalog, error) {
	if r := a.router(); r != nil {
		return r.ListModels(ctx, t, refresh)
	}
	return ModelCatalog{}, ErrModelMetadataUnknown
}

func (a *Agent) LookupModel(ctx context.Context, t ModelTarget, refresh bool) (ModelCatalog, error) {
	if r := a.router(); r != nil {
		return r.LookupModel(ctx, t, refresh)
	}
	if m, ok := a.currentClient().(ModelMetadataProvider); ok {
		info, err := m.GetModelInfo(ctx, t)
		if info != nil {
			return ModelCatalog{Models: []ModelInfo{*info}}, err
		}
		return ModelCatalog{}, err
	}
	return ModelCatalog{}, ErrModelMetadataUnknown
}

// ModelMetadataIdentity is an opaque scope token used to fence asynchronous UI reads.
func (a *Agent) ModelMetadataIdentity(t ModelTarget) string {
	if r := a.router(); r != nil {
		return r.modelMetadataIdentity(t)
	}
	return ""
}
