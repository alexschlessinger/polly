package llm

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/internal/imgproj"
	"github.com/alexschlessinger/pollytool/messages"
)

// Prepare adapts a request to its model before it is sent. It resolves the
// model's capabilities through client unless the request already carries
// them, applies PrepareCapabilities, records the capabilities on the copy so
// providers resolve reasoning from the same facts, and injects the skill
// prompt. Agent.Run prepares every iteration; callers that stream through
// MultiPass directly prepare once themselves. The caller's request is never
// modified.
func Prepare(ctx context.Context, client LLM, req *CompletionRequest, requireTools bool) (*CompletionRequest, []RequestAdaptation, error) {
	return prepareWithCapabilities(req, resolveRequestCapabilities(ctx, client, req), requireTools)
}

func prepareWithCapabilities(req *CompletionRequest, caps *ModelCapabilities, requireTools bool) (*CompletionRequest, []RequestAdaptation, error) {
	out := *req
	var notes []RequestAdaptation
	if caps != nil {
		prepared, adapted, err := PrepareCapabilities(req, *caps, requireTools)
		if err != nil {
			return nil, nil, err
		}
		prepared.Capabilities = caps
		out, notes = *prepared, adapted
	} else {
		if note, omitted := omitServiceTier(providerTable(), &out, ModelCapabilities{}); omitted {
			notes = append(notes, note)
		}
		notes = append(notes, adaptSampling(&out)...)
	}
	if out.HasSkills() {
		out.Messages = out.ResolvedMessages()
		out.Skills = nil
	}
	return &out, notes, nil
}

func disablesTools(c *ModelCapabilities) bool {
	return c != nil && c.Tools != nil && !*c.Tools
}

// PrepareCapabilities copies a request and omits only explicitly unsupported
// optional features. Durable messages, tools and caller settings are untouched.
func PrepareCapabilities(req *CompletionRequest, c ModelCapabilities, requireTools bool) (*CompletionRequest, []RequestAdaptation, error) {
	out := *req
	out.Capabilities = &c // Wire builders must see the same advertised tiers and policy.
	target := targetForRequest(req)
	spec := providerFor(target.Provider)
	// A model refuses an output limit over its own as an invalid request, not
	// an overflow a rejection could teach. Providers whose API requires an
	// explicit max_tokens also fill zero MaxTokens from advertised OutputTokens
	// before windowFit clamps both to the window.
	if c.OutputTokens != nil && *c.OutputTokens > 0 {
		if out.MaxTokens > *c.OutputTokens {
			out.MaxTokens = *c.OutputTokens
		} else if out.MaxTokens <= 0 && spec.requiresMaxTokens {
			out.MaxTokens = *c.OutputTokens
		}
	}
	if window := c.ContextWindow(); window > 0 {
		var budget int
		budget, out.MaxTokens = windowFit(target.Provider, window, out.MaxTokens)
		if out.MaxContextTokens > budget {
			out.MaxContextTokens = budget
		}
	}
	unsupportedTools := disablesTools(&c)
	if unsupportedTools && requireTools {
		return nil, nil, fmt.Errorf("model %s does not support required tool calling", req.Model)
	}
	// A provider that can carry response schemas in a tool accepts them
	// even when native structured-output support is advertised as false by
	// model discovery.
	schemaTool := spec.schemaViaTool && !unsupportedTools
	if c.StructuredOutput != nil && !*c.StructuredOutput && req.ResponseSchema != nil && !schemaTool {
		return nil, nil, fmt.Errorf("model %s does not support the requested structured output", req.Model)
	}
	var notes []RequestAdaptation
	add := func(feature string, count int, description string) {
		notes = append(notes, RequestAdaptation{Feature: feature, Count: count, Message: description})
	}
	toolExchanges := 0
	noImages := omitsImages(c)
	if noImages || unsupportedTools {
		images := 0
		clonedSlice := false
		for i := range out.Messages {
			m := &out.Messages[i]
			needsImageRewrite := false
			if noImages && len(m.Parts) > 0 {
				for _, p := range m.Parts {
					if imgproj.IsImagePart(p) {
						needsImageRewrite = true
						break
					}
				}
			}
			needsToolFlatten := unsupportedTools && (m.Role == messages.MessageRoleTool || len(m.ToolCalls) > 0 || len(m.TextBlocks) > 0 || (len(m.Parts) > 0 && m.Content != ""))
			if !needsImageRewrite && !needsToolFlatten {
				continue
			}
			if !clonedSlice {
				out.Messages = slices.Clone(out.Messages)
				clonedSlice = true
			}
			out.Messages[i] = out.Messages[i].Clone()
			m = &out.Messages[i]
			if needsImageRewrite {
				for j, p := range m.Parts {
					if imgproj.IsImagePart(p) {
						m.Parts[j] = messages.ContentPart{Type: "text", Text: omittedImageText(p)}
						images++
					}
				}
			}
			if unsupportedTools {
				toolExchanges += flattenToolExchange(m)
			}
		}
		if images > 0 {
			add("images", images, fmt.Sprintf("%d images omitted: %s cannot view images; originals retained", images, req.Model))
		}
	}
	if unsupportedTools && (len(out.Tools) > 0 || toolExchanges > 0) {
		add("tools", len(out.Tools)+toolExchanges, "Tool calling omitted; completed calls retained as text: unsupported by this model")
		out.Tools = nil
	}
	parameterUnsupported := func(k string) bool { v, ok := c.Parameters[k]; return (ok && !v) || (!ok && c.ParametersComplete) }
	if out.Temperature != nil && parameterUnsupported("temperature") {
		out.Temperature = nil
		add("temperature", 1, "Temperature omitted: unsupported by this model")
	}
	for _, key := range []string{contract.ParameterTopP, contract.ParameterTopK, contract.ParameterMinP, contract.ParameterPresencePenalty} {
		if parameterUnsupported(key) {
			notes = append(notes, out.Sampling.Omit("unsupported by this model", key)...)
		}
	}
	if note, omitted := omitServiceTier(providerTable(), &out, c); omitted {
		notes = append(notes, note)
	}
	if spec.adaptRequestThinking != nil {
		if notice := spec.adaptRequestThinking(&out, c); notice != "" {
			add("reasoning", 1, notice)
		}
	} else if out.ThinkingEffort.IsEnabled() {
		switch {
		case c.Reasoning != nil && !*c.Reasoning:
			// Every session carries an effort, so a model the catalog says
			// cannot reason would report the same adaptation on every turn.
			// It drops silently: the model was never going to think.
			out.ThinkingEffort = EffortOff()
		case c.ReasoningEffortsComplete && c.ReasoningEfforts != nil && out.ThinkingEffort.IsLevel() &&
			!slices.Contains(c.ReasoningEfforts, out.ThinkingEffort.String()):
			// A model that reasons, but not at this level, is worth saying:
			// the effort asked for is gone rather than clamped.
			out.ThinkingEffort = EffortOff()
			add("reasoning", 1, "Requested reasoning setting omitted: unsupported by this model")
		}
	}
	// After thinking is settled: a provider's sampling rules can turn on it.
	if spec.adaptSampling != nil {
		notes = append(notes, spec.adaptSampling(&out, target)...)
	}
	return &out, notes, nil
}

// adaptSampling applies the target provider's own sampling rules to out,
// reporting each control they clear. The wire builder would leave the same
// controls off; clearing them here is what tells the caller.
func adaptSampling(out *CompletionRequest) []RequestAdaptation {
	target := targetForRequest(out)
	adapt := providerFor(target.Provider).adaptSampling
	if adapt == nil {
		return nil
	}
	return adapt(out, target)
}

// omitServiceTier clears both representations when a tier cannot reach the
// target: leaving Fast set would silently substitute priority.
func omitServiceTier(providers map[string]providerSpec, out *CompletionRequest, c ModelCapabilities) (RequestAdaptation, bool) {
	tier := out.RequestedServiceTier()
	why := tierUnavailable(providers, out.Model, out.BaseURL, c, tier)
	if why == "" {
		return RequestAdaptation{}, false
	}
	message := "Fast mode omitted: " + why
	if tier != ServiceTierPriority {
		message = fmt.Sprintf("Service tier %q omitted: %s", tier, why)
	}
	out.ServiceTier, out.Fast = "", false
	return RequestAdaptation{Feature: "fast", Count: 1, Message: message}, true
}

// omittedImageText is the request text replacing an unsupported image.
func omittedImageText(p messages.ContentPart) string {
	label := p.Reference
	if label == "" {
		label = p.FileName
	}
	if p.Artifact != nil {
		if p.Artifact.ImageToken != "" {
			label = p.Artifact.ImageToken
		} else if label == "" {
			label = p.Artifact.Name
		}
	}
	if label == "" {
		label = "image"
	}
	return fmt.Sprintf("[%s omitted: this model cannot view images.]", label)
}

// omitsImages reports whether a model declares it cannot view images, in
// which case preparation replaces media with text and projection must not
// resolve image references.
func omitsImages(c ModelCapabilities) bool {
	return c.InputModalities != nil && !slices.Contains(c.InputModalities, "image")
}
func targetForRequest(req *CompletionRequest) ModelTarget {
	p, name, ok := strings.Cut(req.Model, "/")
	if !ok {
		name = req.Model
		p = ""
	}
	return ModelTarget{Provider: p, Model: name, BaseURL: providerFor(p).scopeBaseURL(req.BaseURL), APIKey: req.APIKey, Host: req.ModelHost}
}

// RouteHost names the endpoint whose capabilities and prices apply to a
// target: the route suffix the model id carries for providers that use one,
// else the explicit host.
func RouteHost(t ModelTarget) string { return routeHost(t) }

func routeHost(t ModelTarget) string {
	if host := providerFor(t.Provider).routeHost(t.Model); host != "" {
		return host
	}
	return t.Host
}

func resolveRequestCapabilities(ctx context.Context, client LLM, req *CompletionRequest) *ModelCapabilities {
	if caps := lookupRequestCapabilities(ctx, client, req); caps != nil {
		return caps
	}
	// Providers with policy-dependent request adaptation still need an
	// explicit resolution and turn-scoped notice when metadata is offline.
	if providerFor(targetForRequest(req).Provider).alwaysPrepareCapabilities {
		return &ModelCapabilities{}
	}
	return nil
}

func lookupRequestCapabilities(ctx context.Context, client LLM, req *CompletionRequest) *ModelCapabilities {
	if req.Capabilities != nil {
		return req.Capabilities
	}
	provider, ok := client.(ModelMetadataProvider)
	if !ok {
		return nil
	}
	t := targetForRequest(req)
	info, err := provider.GetModelInfo(ctx, t)
	if err != nil || info == nil {
		return nil
	}
	return new(info.EffectiveCapabilities(routeHost(t)))
}

// flattenToolExchange rewrites m's tool calls and tool result as text, so a
// request without tools can still carry the exchange, and reports how many
// calls it rewrote. Phase-aware assistant text is flattened first, since the
// parts are rewritten. A result becomes a synthetic user message, which the
// projection does not take for a new exchange.
func flattenToolExchange(m *messages.ChatMessage) int {
	m.FlattenAssistantText()
	calls := len(m.ToolCalls)
	for _, call := range m.ToolCalls {
		m.Parts = append(m.Parts, messages.ContentPart{Type: "text", Text: fmt.Sprintf("Tool call %s (%s): %s", call.ID, call.Name, call.Arguments)})
	}
	m.ToolCalls = nil
	if m.Role == messages.MessageRoleTool {
		m.Role = messages.MessageRoleUser
		if m.Metadata == nil {
			m.Metadata = map[string]any{}
		}
		m.Metadata[messages.MetadataKeyAgentSynthetic] = true
		// The result's text goes after its label, not ahead of it where it
		// would read as the previous call's.
		promoteMessageContentToTextPart(m)
		m.Parts = append([]messages.ContentPart{{Type: "text", Text: "Result of tool call " + m.ToolCallID + " (" + m.ToolName + "):"}}, m.Parts...)
		m.ToolCallID = ""
		m.ToolName = ""
	}
	if len(m.Parts) > 0 {
		promoteMessageContentToTextPart(m)
	}
	return calls
}

const (
	// ServiceTierPriority selects priority processing (Codex fast mode).
	ServiceTierPriority = contract.ServiceTierPriority
	// ServiceTierUltrafast selects ultrafast processing on supported OpenAI models.
	ServiceTierUltrafast = contract.ServiceTierUltrafast
)

// tierUnavailable explains why a tier cannot reach the target, or returns
// empty when the request can pass. Codex Ultrafast requires catalog confirmation.
func tierUnavailable(providers map[string]providerSpec, model, baseURL string, c ModelCapabilities, tier string) string {
	switch tier {
	case "":
		return ""
	case ServiceTierPriority, ServiceTierUltrafast:
	default:
		return fmt.Sprintf("unknown service tier %q", tier)
	}
	provider, slug, ok := splitModelProvider(model)
	if !ok {
		return "not available for " + model
	}
	spec := providers[provider]
	if spec.supportsTier == nil {
		return "not available for " + provider + "/ models"
	}
	if tier == ServiceTierUltrafast && strings.TrimSpace(spec.scopeBaseURL(baseURL)) != "" {
		return "not available on Chat Completions endpoints"
	}
	if !spec.supportsTier(slug, tier, c) {
		if spec.signIn && tier == ServiceTierUltrafast {
			return "not advertised for " + model + " in the signed-in account's model catalog"
		}
		return "not available for " + model
	}
	return ""
}

// ServiceTierFor validates a service tier for model (provider/name) at
// baseURL. Empty baseURL uses the native endpoint; an empty tier is always
// valid and leaves the provider's default unchanged.
func ServiceTierFor(model, baseURL string, c ModelCapabilities, tier string) error {
	if why := tierUnavailable(providerTable(), model, baseURL, c, tier); why != "" {
		if tier == ServiceTierPriority {
			return fmt.Errorf("fast mode is %s", why)
		}
		return fmt.Errorf("cannot use service tier %q: %s", tier, why)
	}
	return nil
}

// fastModeFor reports whether model can use the priority service tier.
func fastModeFor(model string, c ModelCapabilities) error {
	return ServiceTierFor(model, "", c, ServiceTierPriority)
}
