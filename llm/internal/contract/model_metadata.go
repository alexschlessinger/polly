package contract

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"
)

// ModelTarget identifies an inference destination. APIKey is never serialized.
type ModelTarget struct {
	Provider string `json:"provider"`
	BaseURL  string `json:"baseURL,omitempty"`
	Model    string `json:"model,omitempty"`
	Host     string `json:"host,omitempty"`
	APIKey   string `json:"-"`
	// UseConfiguredKey bypasses the process override for a credential-clear preview.
	UseConfiguredKey bool `json:"-"`
}

// ModelPrice preserves the provider's amount and billing basis. An empty unit
// is unknown; zero is a valid advertised free price.
type ModelPrice struct {
	Item       string         `json:"item"`
	Amount     any            `json:"amount"`
	Currency   string         `json:"currency,omitempty"`
	Unit       string         `json:"unit,omitempty"`
	Conditions map[string]any `json:"conditions,omitempty"`
}

type ModelEndpointInfo struct {
	ID     string `json:"id"`
	Name   string `json:"name,omitempty"`
	Status string `json:"status,omitempty"`
	ModelCapabilities
	Prices      []ModelPrice    `json:"prices,omitempty"`
	Pricing     map[string]any  `json:"pricing,omitempty"`
	PricingUnit string          `json:"pricingUnit,omitempty"`
	Performance map[string]any  `json:"performance,omitempty"`
	Raw         json.RawMessage `json:"raw,omitempty"`
}

type ModelInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	ModelCapabilities
	Endpoints []ModelEndpointInfo `json:"endpoints,omitempty"`
	// Routed prevents a catalog's aggregate limits being mistaken for host guarantees.
	// LimitsApplyToAllRoutes marks an explicit model-wide limit, not a catalog maximum.
	LimitsApplyToAllRoutes bool            `json:"limitsApplyToAllRoutes,omitempty"`
	EndpointsComplete      bool            `json:"endpointsComplete,omitempty"`
	Routed                 bool            `json:"routed,omitempty"`
	Prices                 []ModelPrice    `json:"prices,omitempty"`
	Pricing                map[string]any  `json:"pricing,omitempty"`
	PricingUnit            string          `json:"pricingUnit,omitempty"`
	Lifecycle              map[string]any  `json:"lifecycle,omitempty"`
	Raw                    json.RawMessage `json:"raw,omitempty"`
}

type ModelCatalog struct {
	Models    []ModelInfo `json:"models"`
	Source    string      `json:"source"`
	FetchedAt time.Time   `json:"fetchedAt"`
	Partial   bool        `json:"partial,omitempty"`
	Stale     bool        `json:"-"`
	Error     string      `json:"-"`
}

// ErrModelMetadataUnknown reports that no catalog describes the target.
var ErrModelMetadataUnknown = errors.New("model metadata is unavailable")

// MergeReasoningPolicy fills unknown reasoning policy facts in dst from src.
// Catalog policy provides defaults; explicit endpoint policy wins.
func MergeReasoningPolicy(dst *ModelCapabilities, src ModelCapabilities) {
	if !src.ReasoningPolicy {
		return
	}
	dst.ReasoningPolicy = true
	if dst.ReasoningMandatory == nil {
		dst.ReasoningMandatory = src.ReasoningMandatory
	}
	if dst.ReasoningDefaultEnabled == nil {
		dst.ReasoningDefaultEnabled = src.ReasoningDefaultEnabled
	}
	if dst.ReasoningDefaultEffort == nil {
		dst.ReasoningDefaultEffort = src.ReasoningDefaultEffort
	}
	if dst.ReasoningMaxTokens == nil {
		dst.ReasoningMaxTokens = src.ReasoningMaxTokens
	}
	if !dst.ReasoningEffortsComplete {
		dst.ReasoningEfforts, dst.ReasoningEffortsComplete = src.ReasoningEfforts, src.ReasoningEffortsComplete
	}
}

// EffectiveCapabilities resolves only facts valid for the selected route.
func (m ModelInfo) EffectiveCapabilities(host string) ModelCapabilities {
	if !m.Routed {
		return m.ModelCapabilities
	}
	var candidates []ModelCapabilities
	for _, e := range m.Endpoints {
		if host != "" {
			if e.ID == host {
				return overlayCapabilities(m.ModelCapabilities, e.ModelCapabilities, m.LimitsApplyToAllRoutes)
			}
			continue
		}
		if e.Status != "" && e.Status != "live" && e.Status != "0" {
			continue
		}
		candidates = append(candidates, overlayCapabilities(m.ModelCapabilities, e.ModelCapabilities, m.LimitsApplyToAllRoutes))
	}
	if host != "" {
		out := ModelCapabilities{}
		MergeReasoningPolicy(&out, m.ModelCapabilities)
		return out
	}
	if !m.EndpointsComplete || len(candidates) == 0 {
		// Architecture is a model fact. Aggregate route capabilities and limits
		// are not guarantees when the eligible endpoint set is unknown.
		out := ModelCapabilities{Chat: m.Chat, InputModalities: m.InputModalities, OutputModalities: m.OutputModalities}
		MergeReasoningPolicy(&out, m.ModelCapabilities)
		if m.LimitsApplyToAllRoutes {
			out.ContextTokens = m.ContextTokens
			out.InputTokens = m.InputTokens
			out.OutputTokens = m.OutputTokens
			out.UnlimitedLimits = m.UnlimitedLimits
		}
		return out
	}
	out := candidates[0]
	effortsAgree := true
	out.UnlimitedLimits = maps.Clone(out.UnlimitedLimits)
	for _, c := range candidates[1:] {
		effortsAgree = effortsAgree && equalStringSlices(out.ReasoningEfforts, c.ReasoningEfforts) && out.ReasoningEffortsComplete == c.ReasoningEffortsComplete
		intersectCapabilities(&out, c)
	}
	// Different complete parameter sets are uncertain, not an empty supported set.
	if out.Parameters == nil {
		out.ParametersComplete = false
	}
	if !effortsAgree {
		out.ReasoningEfforts = nil
		out.ReasoningEffortsComplete = false
	}
	return out
}

func intersectCapabilities(out *ModelCapabilities, c ModelCapabilities) {
	if !equalBoolPtr(out.Chat, c.Chat) {
		out.Chat = nil
	}
	if !equalStringSlices(out.InputModalities, c.InputModalities) {
		out.InputModalities = nil
	}
	if !equalStringSlices(out.OutputModalities, c.OutputModalities) {
		out.OutputModalities = nil
	}
	if !equalBoolPtr(out.Tools, c.Tools) {
		out.Tools = nil
	}
	if !equalBoolPtr(out.StructuredOutput, c.StructuredOutput) {
		out.StructuredOutput = nil
	}
	if !equalBoolPtr(out.Reasoning, c.Reasoning) {
		out.Reasoning = nil
	}
	if !equalBoolPtr(out.ReasoningMandatory, c.ReasoningMandatory) {
		out.ReasoningMandatory = nil
	}
	if !equalBoolPtr(out.ReasoningDefaultEnabled, c.ReasoningDefaultEnabled) {
		out.ReasoningDefaultEnabled = nil
	}
	if !equalStringPtr(out.ReasoningDefaultEffort, c.ReasoningDefaultEffort) {
		out.ReasoningDefaultEffort = nil
	}
	if !equalBoolPtr(out.ReasoningMaxTokens, c.ReasoningMaxTokens) {
		out.ReasoningMaxTokens = nil
	}
	if out.ReasoningPolicy != c.ReasoningPolicy {
		out.ReasoningPolicy = false
	}
	if !equalStringSlices(out.ReasoningEfforts, c.ReasoningEfforts) {
		out.ReasoningEfforts = nil
	}
	if out.ReasoningEffortsComplete != c.ReasoningEffortsComplete {
		out.ReasoningEffortsComplete = false
	}
	if !equalAnyMaps(out.Sampling, c.Sampling) {
		out.Sampling = nil
	}
	if !equalAnyMaps(out.ReasoningOptions, c.ReasoningOptions) {
		out.ReasoningOptions = nil
	}
	if !equalAnyMaps(out.ImageConstraints, c.ImageConstraints) {
		out.ImageConstraints = nil
	}
	if !equalBoolMaps(out.Parameters, c.Parameters) {
		out.Parameters = nil
	}
	if out.ParametersComplete != c.ParametersComplete {
		out.ParametersComplete = false
	}
	mergeLimit(&out.ContextTokens, c.ContextTokens, "contextTokens", &out.UnlimitedLimits, c.UnlimitedLimits)
	mergeLimit(&out.InputTokens, c.InputTokens, "inputTokens", &out.UnlimitedLimits, c.UnlimitedLimits)
	mergeLimit(&out.OutputTokens, c.OutputTokens, "outputTokens", &out.UnlimitedLimits, c.UnlimitedLimits)
	mergeLimit(&out.RuntimeContextTokens, c.RuntimeContextTokens, "runtimeContextTokens", &out.UnlimitedLimits, c.UnlimitedLimits)
	mergeLimit(&out.MaxImages, c.MaxImages, "maxImages", &out.UnlimitedLimits, c.UnlimitedLimits)
	if !equalStringSlices(out.ServiceTiers, c.ServiceTiers) {
		out.ServiceTiers = nil
	}
}

func mergeLimit(dst **int, other *int, key string, dstUnlimited *map[string]bool, otherUnlimited map[string]bool) {
	n, unlimited := commonModelLimit(*dst, other, (*dstUnlimited)[key], otherUnlimited[key])
	*dst = n
	if unlimited {
		if *dstUnlimited == nil {
			*dstUnlimited = map[string]bool{}
		}
		(*dstUnlimited)[key] = true
	} else {
		delete(*dstUnlimited, key)
	}
}

func overlayCapabilities(model, endpoint ModelCapabilities, sharedLimits bool) ModelCapabilities {
	// Routed catalog limits and parameter unions describe available options,
	// not every endpoint. Route-specific declarations must establish them.
	if !sharedLimits {
		model.UnlimitedLimits = nil
		model.ContextTokens = nil
		model.InputTokens = nil
		model.OutputTokens = nil
		model.RuntimeContextTokens = nil
	}
	model.Tools = nil
	model.StructuredOutput = nil
	model.Reasoning = nil
	model.ServiceTiers = nil
	model.Parameters = nil
	model.ParametersComplete = false
	if !model.ReasoningPolicy {
		model.ReasoningEfforts = nil
		model.ReasoningEffortsComplete = false
	}
	if endpoint.Chat != nil {
		model.Chat = endpoint.Chat
	}
	if endpoint.InputModalities != nil {
		model.InputModalities = endpoint.InputModalities
	}
	if endpoint.OutputModalities != nil {
		model.OutputModalities = endpoint.OutputModalities
	}
	if endpoint.Tools != nil {
		model.Tools = endpoint.Tools
	}
	if endpoint.StructuredOutput != nil {
		model.StructuredOutput = endpoint.StructuredOutput
	}
	if endpoint.Reasoning != nil {
		model.Reasoning = endpoint.Reasoning
	}
	if endpoint.ReasoningMandatory != nil {
		model.ReasoningMandatory = endpoint.ReasoningMandatory
	}
	if endpoint.ReasoningDefaultEnabled != nil {
		model.ReasoningDefaultEnabled = endpoint.ReasoningDefaultEnabled
	}
	if endpoint.ReasoningDefaultEffort != nil {
		model.ReasoningDefaultEffort = endpoint.ReasoningDefaultEffort
	}
	if endpoint.ReasoningMaxTokens != nil {
		model.ReasoningMaxTokens = endpoint.ReasoningMaxTokens
	}
	if endpoint.ReasoningPolicy {
		model.ReasoningPolicy = true
	}
	if endpoint.ReasoningEfforts != nil {
		model.ReasoningEfforts = endpoint.ReasoningEfforts
	}
	if endpoint.ReasoningEffortsComplete {
		model.ReasoningEfforts = endpoint.ReasoningEfforts
		model.ReasoningEffortsComplete = true
	}
	if endpoint.Sampling != nil {
		model.Sampling = endpoint.Sampling
	}
	if endpoint.ReasoningOptions != nil {
		model.ReasoningOptions = endpoint.ReasoningOptions
	}
	if endpoint.ImageConstraints != nil {
		model.ImageConstraints = endpoint.ImageConstraints
	}
	if endpoint.Parameters != nil {
		model.Parameters = endpoint.Parameters
	}
	if endpoint.ParametersComplete {
		model.ParametersComplete = true
	}
	if endpoint.ContextTokens != nil {
		model.ContextTokens = endpoint.ContextTokens
	}
	if endpoint.InputTokens != nil {
		model.InputTokens = endpoint.InputTokens
	}
	if endpoint.OutputTokens != nil {
		model.OutputTokens = endpoint.OutputTokens
	}
	if endpoint.RuntimeContextTokens != nil {
		model.RuntimeContextTokens = endpoint.RuntimeContextTokens
	}
	if endpoint.UnlimitedLimits != nil {
		model.UnlimitedLimits = endpoint.UnlimitedLimits
	}
	if endpoint.MaxImages != nil {
		model.MaxImages = endpoint.MaxImages
	}
	if endpoint.ServiceTiers != nil {
		model.ServiceTiers = endpoint.ServiceTiers
	}
	return model
}

func equalBoolPtr(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func equalStringPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func equalStringSlices(a, b []string) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return slices.Equal(a, b)
}

func equalBoolMaps(a, b map[string]bool) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return maps.Equal(a, b)
}

func equalAnyMaps(a, b map[string]any) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || !equalAnyValues(va, vb) {
			return false
		}
	}
	return true
}

func equalAnyValues(a, b any) bool {
	switch va := a.(type) {
	case nil:
		return b == nil
	case bool, string, int, int64, float64, float32:
		return va == b
	case map[string]any:
		vb, ok := b.(map[string]any)
		return ok && equalAnyMaps(va, vb)
	case []any:
		vb, ok := b.([]any)
		if !ok || (va == nil) != (vb == nil) || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !equalAnyValues(va[i], vb[i]) {
				return false
			}
		}
		return true
	case []string:
		vb, ok := b.([]string)
		return ok && equalStringSlices(va, vb)
	default:
		ra, ea := json.Marshal(a)
		rb, eb := json.Marshal(b)
		return ea == nil && eb == nil && string(ra) == string(rb)
	}
}

// Clone returns a deep structural copy of c, preserving nil vs empty slices
// and unserialized Stale/Error fields.
func (c ModelCatalog) Clone() ModelCatalog {
	out := c
	if c.Models != nil {
		out.Models = make([]ModelInfo, len(c.Models))
		for i, m := range c.Models {
			out.Models[i] = m.Clone()
		}
	}
	return out
}

// Clone returns a deep structural copy of m.
func (m ModelInfo) Clone() ModelInfo {
	out := m
	out.ModelCapabilities = m.ModelCapabilities.Clone()
	if m.Endpoints != nil {
		out.Endpoints = make([]ModelEndpointInfo, len(m.Endpoints))
		for i, e := range m.Endpoints {
			out.Endpoints[i] = e.Clone()
		}
	}
	out.Prices = cloneModelPrices(m.Prices)
	out.Pricing = cloneAnyMap(m.Pricing)
	out.Lifecycle = cloneAnyMap(m.Lifecycle)
	out.Raw = slices.Clone(m.Raw)
	return out
}

// Clone returns a deep structural copy of e.
func (e ModelEndpointInfo) Clone() ModelEndpointInfo {
	out := e
	out.ModelCapabilities = e.ModelCapabilities.Clone()
	out.Prices = cloneModelPrices(e.Prices)
	out.Pricing = cloneAnyMap(e.Pricing)
	out.Performance = cloneAnyMap(e.Performance)
	out.Raw = slices.Clone(e.Raw)
	return out
}

// Clone returns a deep structural copy of c, preserving nil vs empty slices.
func (c ModelCapabilities) Clone() ModelCapabilities {
	return ModelCapabilities{
		Chat:                     cloneBoolPtr(c.Chat),
		InputModalities:          slices.Clone(c.InputModalities),
		OutputModalities:         slices.Clone(c.OutputModalities),
		Tools:                    cloneBoolPtr(c.Tools),
		StructuredOutput:         cloneBoolPtr(c.StructuredOutput),
		Reasoning:                cloneBoolPtr(c.Reasoning),
		ReasoningMandatory:       cloneBoolPtr(c.ReasoningMandatory),
		ReasoningDefaultEnabled:  cloneBoolPtr(c.ReasoningDefaultEnabled),
		ReasoningDefaultEffort:   cloneStringPtr(c.ReasoningDefaultEffort),
		ReasoningMaxTokens:       cloneBoolPtr(c.ReasoningMaxTokens),
		ReasoningPolicy:          c.ReasoningPolicy,
		ReasoningEfforts:         slices.Clone(c.ReasoningEfforts),
		ReasoningEffortsComplete: c.ReasoningEffortsComplete,
		Sampling:                 cloneAnyMap(c.Sampling),
		ReasoningOptions:         cloneAnyMap(c.ReasoningOptions),
		ImageConstraints:         cloneAnyMap(c.ImageConstraints),
		Parameters:               maps.Clone(c.Parameters),
		ParametersComplete:       c.ParametersComplete,
		ContextTokens:            cloneIntPtr(c.ContextTokens),
		InputTokens:              cloneIntPtr(c.InputTokens),
		OutputTokens:             cloneIntPtr(c.OutputTokens),
		RuntimeContextTokens:     cloneIntPtr(c.RuntimeContextTokens),
		UnlimitedLimits:          maps.Clone(c.UnlimitedLimits),
		MaxImages:                cloneIntPtr(c.MaxImages),
		ServiceTiers:             slices.Clone(c.ServiceTiers),
	}
}

func cloneModelPrices(src []ModelPrice) []ModelPrice {
	if src == nil {
		return nil
	}
	out := make([]ModelPrice, len(src))
	for i, p := range src {
		p.Amount = cloneAnyValue(p.Amount)
		p.Conditions = cloneAnyMap(p.Conditions)
		out[i] = p
	}
	return out
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneAnyMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = cloneAnyValue(v)
	}
	return dst
}

func cloneAnyValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return cloneAnyMap(val)
	case []any:
		if val == nil {
			return nil
		}
		dst := make([]any, len(val))
		for i, item := range val {
			dst[i] = cloneAnyValue(item)
		}
		return dst
	case []string:
		return slices.Clone(val)
	case []byte:
		return slices.Clone(val)
	case json.RawMessage:
		return slices.Clone(val)
	default:
		return v
	}
}

func commonModelLimit(a, b *int, au, bu bool) (*int, bool) {
	if au && bu {
		return nil, true
	}
	if au {
		return b, false
	}
	if bu {
		return a, false
	}
	if a == nil || b == nil {
		return nil, false
	}
	n := min(*a, *b)
	return &n, false
}
