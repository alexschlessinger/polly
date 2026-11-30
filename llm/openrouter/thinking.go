package openrouter

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
)

// Reasoning is OpenRouter's unified reasoning control as sent on the wire.
// Native OpenAI and other compatible providers retain their own request
// mappings.
type Reasoning struct {
	Effort    string `json:"effort,omitempty"`
	MaxTokens int    `json:"max_tokens,omitempty"`
	Enabled   *bool  `json:"enabled,omitempty"`
}

// Thinking is a request-only resolution; the saved preference is never
// changed. Display is also suitable for settings UI without network I/O.
type Thinking struct {
	Request *Reasoning
	Display string
	Notice  string
}

// Efforts is the gateway's own effort vocabulary: the words its unified
// reasoning control accepts. Unlike a native provider, which clamps a level
// it cannot spell, OpenRouter rejects an unknown effort outright, and "max"
// is polly's top level with no gateway spelling. A model whose catalog record
// advertises a complete list of its own overrides this one.
var Efforts = slices.Clone(contract.ThinkingLevelNames()[:contract.LevelMax])

// effortOrder is the order a required minimum is chosen in: none first, then
// every level polly names, shallowest up.
var effortOrder = append([]string{"none"}, contract.ThinkingLevelNames()...)

// ResolveThinking combines the preference with advertised policy. Missing
// facts remain unknown; nil + Complete means unrestricted efforts.
func ResolveThinking(e contract.ThinkingEffort, c contract.ModelCapabilities) (Thinking, error) {
	r := Thinking{Display: e.String()}
	providerDefault := func() string {
		if c.ReasoningDefaultEnabled != nil && !*c.ReasoningDefaultEnabled && (c.ReasoningMandatory == nil || !*c.ReasoningMandatory) {
			return "off (provider default)"
		}
		if c.ReasoningDefaultEffort != nil && *c.ReasoningDefaultEffort != "" {
			return *c.ReasoningDefaultEffort + " (provider default)"
		}
		return "provider default"
	}
	// A model the catalog says cannot reason settles every preference that
	// does not name an effort: nothing goes on the wire, nothing about its
	// thinking is unknown, and there is nothing to report. A named effort
	// still fails below, so editing the setting is refused.
	if c.Reasoning != nil && !*c.Reasoning && (!e.IsEnabled() || e.IsDynamic()) {
		r.Display = "off (model does not reason)"
		return r, nil
	}
	if e.IsDynamic() {
		r.Display = "dynamic → " + providerDefault()
		return r, nil
	}
	if !e.IsEnabled() {
		switch {
		case c.ReasoningMandatory != nil && *c.ReasoningMandatory:
			if c.ReasoningEffortsComplete {
				for _, effort := range effortOrder[1:] {
					if slices.Contains(contract.EffortVocabulary(Efforts, c), effort) {
						r.Request = &Reasoning{Effort: effort}
						r.Display = "off → " + effort + " (required)"
						r.Notice = "Thinking " + r.Display + "; saved preference remains off"
						return r, nil
					}
				}
			}
			r.Display = "off → " + providerDefault() + " (required; minimum unknown)"
			r.Notice = "Thinking " + r.Display + "; saved preference remains off"
		case c.ReasoningMandatory != nil && !*c.ReasoningMandatory:
			r.Request = &Reasoning{Enabled: new(bool)}
		default:
			r.Display = "off → provider default (effective thinking unknown)"
			r.Notice = "Thinking policy unavailable; using the provider default (effective thinking unknown); saved preference remains off"
		}
		return r, nil
	}
	if e.IsLevel() {
		level := e.String()
		if efforts := contract.EffortVocabulary(Efforts, c); !slices.Contains(efforts, level) {
			choices := strings.Join(efforts, ", ")
			if choices == "" {
				choices = "no named efforts; use dynamic"
			}
			return r, fmt.Errorf("OpenRouter thinking effort %q is unsupported; valid choices: %s", level, choices)
		}
		if c.Reasoning != nil && !*c.Reasoning {
			return r, fmt.Errorf("OpenRouter model does not support reasoning; valid choices: off, dynamic")
		}
		r.Request = &Reasoning{Effort: level}
	} else if budget, ok := e.AsBudget(); ok {
		if c.ReasoningMaxTokens != nil && !*c.ReasoningMaxTokens || c.Reasoning != nil && !*c.Reasoning {
			return r, fmt.Errorf("OpenRouter model does not support a reasoning token budget; use an advertised effort or dynamic")
		}
		r.Request = &Reasoning{MaxTokens: budget}
	}
	return r, nil
}

// ResolveRequestThinking adapts an outgoing request to its model: a saved
// preference can outlive the model that supported it, so explicit setting
// validation stays strict while the request falls back to dynamic.
func ResolveRequestThinking(e contract.ThinkingEffort, c contract.ModelCapabilities) Thinking {
	resolved, err := ResolveThinking(e, c)
	if err == nil {
		return resolved
	}
	fallback, _ := ResolveThinking(contract.EffortDynamic(), c)
	// Every session carries an effort, so a model that cannot reason would
	// report the same adaptation on every turn. Dropping the effort it was
	// never going to spend is not news: the request omits the control and
	// says nothing.
	if c.Reasoning != nil && !*c.Reasoning {
		return fallback
	}
	fallback.Display = e.String() + " → " + fallback.Display
	fallback.Notice = err.Error() + "; using provider default; saved thinking preference retained"
	return fallback
}

// PromptCacheFingerprint hashes OpenRouter's resolved reasoning control and
// selected replay payloads for the request, including explicit empty details.
// Display duplicates and upstream attribution are excluded.
func PromptCacheFingerprint(req *contract.CompletionRequest, model string) string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	_ = enc.Encode(ResolveRequestThinking(req.ThinkingEffort, req.KnownCapabilities()).Request)
	endpoint := Endpoint(req.BaseURL)
	_ = enc.Encode(endpoint)
	for i, msg := range req.Messages {
		plain, details := Replay(msg, endpoint, model)
		if plain == "" && details == nil {
			continue
		}
		_ = enc.Encode(struct {
			Index   int
			Plain   string
			Details json.RawMessage
		}{i, plain, details})
	}
	return hex.EncodeToString(h.Sum(nil))
}
