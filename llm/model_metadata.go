package llm

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/internal/httpx"
)

// ModelMetadataProvider is optional; custom LLMs without it retain unknown capabilities.
type ModelMetadataProvider interface {
	GetModelInfo(context.Context, ModelTarget) (*ModelInfo, error)
}

// ModelMetadataCache stores opaque catalog records independently of conversations.
type ModelMetadataCache interface {
	GetModelCache(context.Context, string) ([]byte, error)
	PutModelCache(context.Context, string, []byte) error
}

const modelMetadataTTL = time.Hour

type metadataEntry struct {
	catalog   ModelCatalog
	attempted time.Time
	err       error
}
type modelMetadataService struct {
	mu      sync.Mutex
	entries map[string]metadataEntry
	pending map[string]chan struct{}
	cache   ModelMetadataCache
	client  *http.Client
	work    chan struct{}
}

func newModelMetadataService() *modelMetadataService {
	return &modelMetadataService{entries: map[string]metadataEntry{}, pending: map[string]chan struct{}{}, work: make(chan struct{}, 4), client: &http.Client{Transport: httpx.DefaultTransport(), Timeout: 10 * time.Second}}
}
func (m *MultiPass) SetModelMetadataCache(cache ModelMetadataCache) {
	m.metadata.mu.Lock()
	defer m.metadata.mu.Unlock()
	m.metadata.cache = cache
}

func (m *MultiPass) metadataTarget(t ModelTarget) (ModelTarget, providerSpec, error) {
	if t.Provider == "" {
		t.Provider, t.Model, _ = strings.Cut(t.Model, "/")
	}
	t.Provider = strings.ToLower(t.Provider)
	spec, ok := m.providers[t.Provider]
	if !ok || spec.metadata == nil {
		return t, spec, ErrModelMetadataUnknown
	}
	if spec.signIn {
		// A signed-in provider's catalog is scoped by the account, which
		// outlives the rotating token.
		if spec.login == nil {
			return t, spec, ErrModelMetadataUnknown
		}
		acct, ok := spec.login.Account()
		if !ok {
			return t, spec, ErrModelMetadataUnknown
		}
		t.APIKey = acct.ID
		// A global compatible endpoint must not change the signed-in catalog
		// or split its cache from the one used to prepare requests.
		t.BaseURL = spec.scopeBaseURL(t.BaseURL)
	} else if t.APIKey == "" {
		if t.UseConfiguredKey {
			m.apiKeyMu.RLock()
			t.APIKey = m.apiKeys[t.Provider]
			m.apiKeyMu.RUnlock()
		} else {
			t.APIKey = m.apiKey(t.Provider)
		}
	}
	if t.BaseURL == "" {
		if t.APIKey == "" && !spec.keylessCatalog {
			return t, spec, ErrModelMetadataUnknown
		}
		t.BaseURL = cmp.Or(spec.catalogBaseURL, spec.defaultBaseURL)
	}
	t.BaseURL = strings.TrimRight(t.BaseURL, "/")
	if spec.splitHost != nil {
		if model, host := spec.splitHost(t.Model); host != "" {
			t.Model, t.Host = model, host
		}
	}
	return t, spec, nil
}
func catalogListTarget(t ModelTarget) ModelTarget {
	t.Model, t.Host = "", ""
	return t
}

func findModelInfo(models []ModelInfo, id string) (ModelInfo, bool) {
	for _, info := range models {
		if info.ID == id {
			return info, true
		}
	}
	return ModelInfo{}, false
}

func (m *MultiPass) ListModels(ctx context.Context, t ModelTarget, refresh bool) (ModelCatalog, error) {
	return m.modelMetadata(ctx, catalogListTarget(t), refresh, "")
}
func (m *MultiPass) LookupModel(ctx context.Context, t ModelTarget, refresh bool) (ModelCatalog, error) {
	t, spec, err := m.metadataTarget(t)
	if err != nil {
		return ModelCatalog{}, err
	}
	if !spec.routedCatalog || t.Model == "" {
		return m.modelMetadata(ctx, t, refresh, "")
	}
	catalogTarget := catalogListTarget(t)
	// Fast path: if both detail and catalog are warm and fresh in memory, read
	// them directly without spawning a goroutine or allocating a channel.
	if !refresh {
		if detail, catalog, ok := m.warmRoutedCatalog(t, catalogTarget, spec.catalogVersion); ok {
			return mergeRoutedCatalog(detail, catalog, t.Model), nil
		}
	}
	// These are separate cached reads, outside the fetch semaphore, so a cold
	// lookup fetches both at once. Endpoint responses omit model-wide policy;
	// absence must not erase catalog facts.
	catalogRead := make(chan ModelCatalog, 1)
	go func() {
		catalog, _ := m.modelMetadata(ctx, catalogTarget, refresh, t.Model)
		catalogRead <- catalog
	}()
	detail, detailErr := m.modelMetadata(ctx, t, refresh, "")
	catalog := <-catalogRead
	return mergeRoutedCatalog(detail, catalog, t.Model), routedDetailError(detail, catalog, t.Model, detailErr)
}

func (m *MultiPass) warmRoutedCatalog(detailTarget, catalogTarget ModelTarget, version string) (ModelCatalog, ModelCatalog, bool) {
	now := time.Now()
	dKey := metadataKey(detailTarget, version)
	cKey := metadataKey(catalogTarget, version)
	m.metadata.mu.Lock()
	de, dOK := m.metadata.entries[dKey]
	ce, cOK := m.metadata.entries[cKey]
	m.metadata.mu.Unlock()
	isFresh := func(e metadataEntry, ok bool) bool {
		return ok && e.err == nil && !e.catalog.FetchedAt.IsZero() && now.Sub(e.catalog.FetchedAt) < modelMetadataTTL
	}
	if !isFresh(de, dOK) || !isFresh(ce, cOK) {
		return ModelCatalog{}, ModelCatalog{}, false
	}
	return copyCatalog(de.catalog, ""), copyCatalog(ce.catalog, detailTarget.Model), true
}

func routedDetailError(detail, catalog ModelCatalog, model string, err error) error {
	if len(detail.Models) > 0 {
		return err
	}
	if _, ok := findModelInfo(catalog.Models, model); ok {
		return nil
	}
	return err
}

func mergeRoutedCatalog(detail, catalog ModelCatalog, model string) ModelCatalog {
	info, ok := findModelInfo(catalog.Models, model)
	if !ok {
		return detail
	}
	if len(detail.Models) == 0 {
		catalog.Models = []ModelInfo{info}
		catalog.Partial = true
		return catalog
	}
	// Catalog policy provides defaults; explicit endpoint policy wins.
	policy := info.ModelCapabilities
	for i := range detail.Models {
		contract.MergeReasoningPolicy(&detail.Models[i].ModelCapabilities, policy)
	}
	detail.Stale = detail.Stale || catalog.Stale
	return detail
}

// cachedModelInfo reads only in-memory metadata. It neither waits for a fetch
// nor accesses storage/network, so completion and settings rendering stay fast.
func (m *MultiPass) cachedModelInfo(t ModelTarget) *ModelInfo {
	t, spec, err := m.metadataTarget(t)
	if err != nil {
		return nil
	}
	read := func(target ModelTarget) ModelCatalog {
		m.metadata.mu.Lock()
		entry := m.metadata.entries[metadataKey(target, spec.catalogVersion)]
		m.metadata.mu.Unlock()
		return copyCatalog(entry.catalog, t.Model)
	}
	detail := read(t)
	if spec.routedCatalog {
		detail = mergeRoutedCatalog(detail, read(catalogListTarget(t)), t.Model)
	}
	if len(detail.Models) == 0 {
		return nil
	}
	return &detail.Models[0]
}
func (m *MultiPass) GetModelInfo(ctx context.Context, t ModelTarget) (*ModelInfo, error) {
	cat, err := m.LookupModel(ctx, t, false)
	if len(cat.Models) > 0 {
		return new(cat.Models[0]), nil
	}
	return nil, err
}

// copyCatalog deep-copies c, keeping only model's entry when model is set, so
// a one-model read never copies a whole catalog.
func copyCatalog(c ModelCatalog, model string) ModelCatalog {
	if model != "" {
		if info, ok := findModelInfo(c.Models, model); ok {
			c.Models = []ModelInfo{info}
		} else {
			c.Models = nil
		}
	}
	return cloneCatalog(c)
}
func staleCatalog(c ModelCatalog, only string) ModelCatalog {
	out := copyCatalog(c, only)
	out.Stale = true
	return out
}

func cloneCatalog(c ModelCatalog) ModelCatalog {
	return c.Clone()
}

// modelMetadata returns a copy of the target's catalog, narrowed to only's
// entry when only is set.
func (m *MultiPass) modelMetadata(ctx context.Context, t ModelTarget, force bool, only string) (ModelCatalog, error) {
	t, spec, err := m.metadataTarget(t)
	if err != nil {
		return ModelCatalog{}, err
	}
	key := metadataKey(t, spec.catalogVersion)
	s := m.metadata
	for {
		s.mu.Lock()
		e, found := s.entries[key]
		cache := s.cache
		if !found && cache != nil {
			s.mu.Unlock()
			raw, readErr := cache.GetModelCache(ctx, key)
			s.mu.Lock()
			if _, exists := s.entries[key]; !exists && readErr == nil {
				var c ModelCatalog
				if len(raw) <= 16<<20 && json.Unmarshal(raw, &c) == nil && !c.FetchedAt.IsZero() {
					s.entries[key] = metadataEntry{catalog: c}
				}
			}
			e, found = s.entries[key]
		}
		fresh := found && e.err == nil && !e.catalog.FetchedAt.IsZero() && time.Since(e.catalog.FetchedAt) < modelMetadataTTL
		cooldown := found && e.err != nil && time.Since(e.attempted) < time.Minute
		if !force && (fresh || cooldown) {
			s.mu.Unlock()
			c := copyCatalog(e.catalog, only)
			c.Stale = !fresh
			if e.err != nil {
				c.Error = e.err.Error()
			}
			if len(e.catalog.Models) > 0 {
				return c, nil
			}
			return c, e.err
		}
		if done := s.pending[key]; done != nil {
			s.mu.Unlock()
			if !force && len(e.catalog.Models) > 0 {
				return staleCatalog(e.catalog, only), nil
			}
			select {
			case <-ctx.Done():
				return ModelCatalog{}, ctx.Err()
			case <-done:
				force = false
				continue
			}
		}
		done := make(chan struct{})
		s.pending[key] = done
		s.mu.Unlock()
		fetch := func(fetchCtx context.Context) (ModelCatalog, error) {
			bounded, cancel := context.WithTimeout(fetchCtx, 10*time.Second)
			defer cancel()
			var cat ModelCatalog
			var fetchErr error
			select {
			case s.work <- struct{}{}:
				cat, fetchErr = spec.metadata(bounded, s.client, t)
				<-s.work
			case <-bounded.Done():
				fetchErr = bounded.Err()
			}
			cat.Source = metadataSource(t.BaseURL)
			if fetchErr == nil {
				cat.FetchedAt = time.Now()
			}
			s.mu.Lock()
			old := s.entries[key]
			if fetchErr != nil && len(old.catalog.Models) > 0 {
				cat = old.catalog
			} else if fetchErr != nil {
				cat.Partial = true
			}
			// Caller cancellation is not a cached discovery failure.
			if !errors.Is(fetchErr, context.Canceled) {
				s.entries[key] = metadataEntry{catalog: cat, attempted: time.Now(), err: fetchErr}
			}
			writeCache := s.cache
			s.mu.Unlock()
			if fetchErr == nil && writeCache != nil {
				if raw, e := json.Marshal(cat); e == nil {
					_ = writeCache.PutModelCache(bounded, key, raw)
				}
			}
			s.mu.Lock()
			delete(s.pending, key)
			close(done)
			s.mu.Unlock()
			if fetchErr != nil {
				cat.Error = fetchErr.Error()
				cat.Stale = len(cat.Models) > 0
				if len(cat.Models) > 0 {
					return copyCatalog(cat, only), nil
				}
			}
			return copyCatalog(cat, only), fetchErr
		}
		if !force && len(e.catalog.Models) > 0 {
			go func() { _, _ = fetch(context.WithoutCancel(ctx)) }()
			return staleCatalog(e.catalog, only), nil
		}
		return fetch(ctx)
	}
}

// metadataKey scopes a cache entry to its target and credential, which never
// serializes, salted by the provider's catalog version.
func metadataKey(t ModelTarget, version string) string {
	keyBytes, _ := json.Marshal(t)
	keyBytes = append(keyBytes, version...)
	hash := sha256.Sum256(append(append(keyBytes, 0), []byte(t.APIKey)...))
	return hex.EncodeToString(hash[:])
}

// modelMetadataIdentity is an opaque scope token used to fence asynchronous UI reads.
func (m *MultiPass) modelMetadataIdentity(t ModelTarget) string {
	t, spec, err := m.metadataTarget(t)
	if err != nil {
		return ""
	}
	return metadataKey(t, spec.catalogVersion)
}

func metadataSource(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return "custom endpoint"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}
