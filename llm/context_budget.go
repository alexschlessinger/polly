package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/alexschlessinger/pollytool/messages"
	"github.com/alexschlessinger/pollytool/tools"
)

// ErrContextWindowUnknown reports that a model's provider does not expose a
// discoverable context window.
var ErrContextWindowUnknown = errors.New("model context window is not discoverable")

// ModelName strips the provider prefix from a provider-qualified model id,
// returning ids without one unchanged.
func ModelName(model string) string {
	if _, name, ok := strings.Cut(model, "/"); ok {
		return name
	}
	return model
}

// BareModelName returns the model id after the last slash, the form the
// runtime context and status surfaces show. Ids without a slash pass through.
func BareModelName(model string) string {
	if i := strings.LastIndex(model, "/"); i >= 0 {
		return model[i+1:]
	}
	return model
}

// DiscoverModelContextWindow is a compatibility wrapper over provider metadata.
func DiscoverModelContextWindow(ctx context.Context, model, apiKey string) (int, error) {
	provider, name, ok := splitModelProvider(model)
	if !ok {
		return 0, fmt.Errorf("model %q lacks a provider prefix", model)
	}
	m := NewMultiPass(map[string]string{provider: apiKey})
	return discoverContextWindow(ctx, m, ModelTarget{Provider: provider, Model: name})
}

// modelLookup is the catalog read shared by MultiPass and Agent.
type modelLookup interface {
	LookupModel(context.Context, ModelTarget, bool) (ModelCatalog, error)
}

// discoverContextWindow reads the target's effective context window from its
// cached or fetched metadata, reporting ErrContextWindowUnknown when the
// catalog has no model or the model advertises no window.
func discoverContextWindow(ctx context.Context, lookup modelLookup, t ModelTarget) (int, error) {
	cat, err := lookup.LookupModel(ctx, t, false)
	if err != nil || len(cat.Models) == 0 {
		return 0, ErrContextWindowUnknown
	}
	if n := cat.Models[0].EffectiveCapabilities(routeHost(t)).ContextWindow(); n > 0 {
		return n, nil
	}
	return 0, ErrContextWindowUnknown
}

// defaultReplyReserve is the room kept for a reply whose output limit is the
// provider's default.
const defaultReplyReserve = 32_000

// ContextReserve is the room a request on a window of window tokens keeps
// for its reply: its output limit, maxTokens (defaultReplyReserve when that is
// the provider's default, 0), within a quarter of the window. Requests are
// sized in the provider's count, so no further margin is kept.
func ContextReserve(window, maxTokens int) int {
	if maxTokens <= 0 {
		maxTokens = defaultReplyReserve
	}
	return min(maxTokens, window/4)
}

// windowFit is how a request whose output limit is maxTokens fits a window
// of window tokens on provider: its input budget, and the output limit it may
// ask for. A shared window keeps room for the reply (see ContextReserve) and
// holds the output limit to it, since providers that count the limit against
// the window reject one that outgrows that room. A window that bounds input
// alone (providerSpec.inputWindow) is the budget whole and leaves the output
// limit as it is.
func windowFit(provider string, window, maxTokens int) (budget, output int) {
	if providerFor(provider).inputWindow {
		return window, maxTokens
	}
	reserve := ContextReserve(window, maxTokens)
	return window - reserve, min(maxTokens, reserve)
}

// clampContextBudget bounds a positive context budget by a discovered model
// window less the room its reply keeps (see ContextReserve). A zero or
// negative budget means the user chose unlimited and is respected verbatim,
// as is an unknown (non-positive) window.
func clampContextBudget(budget, window, maxTokens int) int {
	if budget <= 0 || window <= 0 {
		return budget
	}
	return min(budget, window-ContextReserve(window, maxTokens))
}

// EstimateMessageTokens estimates the provider-visible token cost of a single
// message with the same heuristic compaction uses where no provider count
// covers a request, charging plain reasoning as a provider that replays it
// would.
func EstimateMessageTokens(msg messages.ChatMessage) int {
	return estimateMessageTokensWith(msg, true)
}

// projectionScope pins reasoning replay and measured input to the account
// making this run's requests. Resolve the registration once, outside message loops.
type projectionScope struct {
	accountID string
}

func scopeForRequest(client LLM, req *CompletionRequest) projectionScope {
	router, ok := client.(*MultiPass)
	if !ok {
		return projectionScope{}
	}
	spec := router.providers[normalizeProvider(targetForRequest(req).Provider)]
	if spec.replayAccountID == nil {
		return projectionScope{}
	}
	return projectionScope{accountID: spec.replayAccountID(spec.login)}
}

// messageEstimator estimates what a message costs a request like req,
// charging reasoning as req's provider replays it.
func (scope projectionScope) messageEstimator(req *CompletionRequest) func(messages.ChatMessage) int {
	target := targetForRequest(req)
	spec := providerFor(target.Provider)
	if spec.signIn {
		// Match the account/model scope used by the signed-in stream adapter.
		target.Model = scope.accountID + "/" + target.Model
	}
	return func(msg messages.ChatMessage) int {
		base := messages.EstimateMessageTokens(msg) - estimatedStringTokens(msg.Reasoning)
		if msg.Role != messages.MessageRoleAssistant {
			return base
		}
		if target.Provider == "" {
			// Direct clients use bare models: neither their provider nor
			// their API dialect is known here. Conservatively keep opaque
			// replay costs without assuming plain reasoning is replayed.
			return base + reasoningReplayTokens(msg)
		}
		plain, replayed := 0, 0
		if spec.replaysReasoning {
			plain = estimatedStringTokens(msg.Reasoning)
		}
		if spec.reasoningTokens != nil {
			replayed = spec.reasoningTokens(msg, target)
		}
		return base + max(plain, replayed)
	}
}

// estimateMessageTokensWith is the route-agnostic estimate for callers without
// a target provider/model. It conservatively charges preserved reasoning state
// or, where plainReasoning, its text, at the larger of the two. Request estimates
// use messageEstimator to apply replay fences when the target provider is known.
func estimateMessageTokensWith(msg messages.ChatMessage, plainReasoning bool) int {
	base := messages.EstimateMessageTokens(msg) - estimatedStringTokens(msg.Reasoning)
	plain := 0
	if plainReasoning {
		plain = estimatedStringTokens(msg.Reasoning)
	}
	return base + max(plain, reasoningReplayTokens(msg))
}

// reasoningReplayTokens estimates the reasoning a provider replays from msg's
// metadata: signed thinking blocks, encrypted reasoning items, thought
// signatures. Providers send either that or the plain reasoning, never both,
// so a message is charged the larger of what its provider replays.
func reasoningReplayTokens(msg messages.ChatMessage) int {
	total := 0
	for _, key := range allReasoningReplayKeys() {
		value, ok := msg.Metadata[key]
		if !ok {
			continue
		}
		if n := jsonLength(value); n > 0 {
			total += estimatedJSONBytesTokens(n)
		}
	}
	return total
}

// jsonLength is about how long value is encoded as JSON, without encoding
// it: estimates run over every message of every request, and replayed
// reasoning (signed thinking, encrypted items) is the bulk of a message's
// metadata. Escapes are not counted.
func jsonLength(value any) int {
	switch v := value.(type) {
	case nil:
		return 4
	case string:
		return len(v) + 2
	case json.RawMessage:
		return len(v)
	case []byte:
		return len(v)
	case bool, float64, float32, int, int64, int32:
		return 8
	case map[string]any:
		n := 2
		for key, item := range v {
			n += len(key) + 4 + jsonLength(item)
		}
		return n
	case []any:
		n := 2
		for _, item := range v {
			n += jsonLength(item) + 1
		}
		return n
	case []map[string]any:
		n := 2
		for _, item := range v {
			n += jsonLength(item) + 1
		}
		return n
	case []string:
		n := 2
		for _, item := range v {
			n += len(item) + 3
		}
		return n
	case map[string]string:
		n := 2
		for key, item := range v {
			n += len(key) + len(item) + 6
		}
		return n
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return 0
	}
	return len(raw)
}

// estimateToolSchemaTokens estimates the request overhead of tool schemas,
// which share the model's context with the projected messages but are not part
// of them. A request's estimated size includes them.
func estimateToolSchemaTokens(list []tools.Tool) int {
	total := 0
	for _, tool := range list {
		schema := tool.GetSchema()
		if schema == nil {
			continue
		}
		if shared := lookupImmutableBuiltinSchema(tool, schema); shared != nil {
			total += shared.tokens
			continue
		}
		total += 8
		if raw, err := json.Marshal(schema.Raw); err == nil {
			total += estimatedJSONBytesTokens(len(raw))
		}
	}
	return total
}

// estimatedStringTokens and estimatedJSONBytesTokens apply the shared rates
// defined in the messages package.
func estimatedStringTokens(s string) int {
	return messages.EstimatedStringTokens(s)
}

func estimatedJSONBytesTokens(n int) int {
	if n <= 0 {
		return 0
	}
	return (n + 2) / 3
}
