package codex

import (
	"bytes"
	"encoding/json"
	"slices"

	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/openai"
	"github.com/alexschlessinger/pollytool/messages"
)

const toolNamespace = "polly"

type namespace struct {
	Type        string                 `json:"type"`
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	Tools       []openai.ResponsesTool `json:"tools"`
}

// request is the backend's Responses body: OpenAI's stateless shape plus
// the tool-routing and text controls the Codex client sends. Text shadows
// the embedded field so verbosity can ride next to the output format.
type request struct {
	openai.ResponsesRequest
	ToolChoice        string      `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool       `json:"parallel_tool_calls,omitempty"`
	Text              *textConfig `json:"text,omitempty"`

	// sourceReq links a prepared streaming request to req.Messages and
	// req.Replay so EncodeWire splices cached input fragments directly.
	sourceReq *contract.CompletionRequest
	scope     string
	namespace string
	Tools     any `json:"tools,omitempty"` // []namespace or flat []openai.ResponsesTool
}

// EncodeWire implements httpx.WireEncoder for prepared streaming requests,
// reusing OpenAI's unified Responses wire cache without duplicating any
// outer request fields.
func (r *request) EncodeWire(dst *bytes.Buffer) error {
	if r.sourceReq == nil {
		if err := json.NewEncoder(dst).Encode(r); err != nil {
			return err
		}
		if b := dst.Bytes(); len(b) > 0 && b[len(b)-1] == '\n' {
			dst.Truncate(len(b) - 1)
		}
		return nil
	}
	type outer request
	return openai.EncodeNamespacedResponsesWire(dst, &struct {
		*outer
		Input []openai.ResponseInputItem `json:"input,omitempty"`
	}{outer: (*outer)(r)}, r.sourceReq, replayScope(r.scope), func(m messages.ChatMessage, _ string) []openai.ResponseInputItem {
		return ReplayReasoningItems(m, r.scope)
	}, r.namespace)
}

// textConfig is the backend's text block.
type textConfig struct {
	Verbosity string             `json:"verbosity,omitempty"`
	Format    *openai.TextFormat `json:"format,omitempty"`
}

// Streaming implements openai.ResponsesBody around the embedded body.
func (r *request) Streaming(on bool) openai.ResponsesBody {
	body := *r
	body.ResponsesRequest = *r.ResponsesRequest.Streaming(on).(*openai.ResponsesRequest)
	return &body
}

// SupportsServiceTier checks the signed-in account's model record. Priority
// retains its legacy behavior when tiers are unknown; Ultrafast is opt-in
// only when the selected model explicitly advertises it.
func SupportsServiceTier(tier string, caps contract.ModelCapabilities) bool {
	if caps.ServiceTierRuledOut() {
		return false
	}
	switch tier {
	case contract.ServiceTierPriority:
		return caps.ServiceTiers == nil || slices.Contains(caps.ServiceTiers, tier)
	case contract.ServiceTierUltrafast:
		return slices.Contains(caps.ServiceTiers, tier)
	}
	return false
}

// AdaptSampling clears every sampling control from req and returns a note
// for each one that was set: the backend refuses them all, and buildRequest
// sends none.
func AdaptSampling(req *contract.CompletionRequest) []contract.RequestAdaptation {
	return req.Sampling.Omit("the Codex backend takes no sampling parameters",
		contract.ParameterTopP, contract.ParameterTopK, contract.ParameterMinP, contract.ParameterPresencePenalty)
}

// buildRequest converts a completion request into the backend's body. The
// backend serves a plan, not metered tokens, and refuses sampling and
// output-length knobs ("Unsupported parameter"); it expects a reasoning
// block on every request, and its models reason at levels up to max, so
// that level goes through where api.openai.com would fold it into xhigh.
func buildRequest(req *contract.CompletionRequest) *request {
	return applyCodexRequest(openai.BuildResponsesRequestWith(req, ReplayReasoningItems), req, nil, toolNamespace)
}

func prepareRequest(req *contract.CompletionRequest, ns string) *request {
	return applyCodexRequest(openai.BuildResponsesRequestShellWith(req), req, req, ns)
}

func applyCodexRequest(base *openai.ResponsesRequest, req *contract.CompletionRequest, sourceReq *contract.CompletionRequest, ns string) *request {
	out := &request{ResponsesRequest: *base, sourceReq: sourceReq, scope: req.Model, namespace: ns}
	out.ServiceTier = ""
	if tier := req.RequestedServiceTier(); SupportsServiceTier(tier, req.KnownCapabilities()) {
		out.ServiceTier = tier
	}
	out.Temperature = nil
	out.TopP = 0
	out.MaxOutputTokens = nil
	if out.Reasoning == nil {
		out.Reasoning = &openai.ReasoningParam{Summary: "auto"}
	} else if effort := req.ThinkingEffort; effort.IsEnabled() && !effort.IsDynamic() && effort.AsLevel(contract.LevelMedium) == contract.LevelMax {
		out.Reasoning.Effort = "max"
	}
	// Tools and output formats go out the way the Codex client sends them:
	// never strict. A strict schema the backend cannot compile ends the
	// response before a token is produced, as an incomplete reply with no
	// output, so a schema's enforcement stays with the caller's own
	// validation, which polly's structured results already carry.
	loose := false
	for i := range out.Input {
		if out.Input[i].Type == "function_call" {
			out.Input[i].Namespace = ns
		}
	}
	for i := range base.Tools {
		base.Tools[i].Strict = &loose
	}
	if len(base.Tools) > 0 {
		out.Tools = base.Tools
		if ns != "" {
			out.Tools = []namespace{{Type: "namespace", Name: ns, Description: "Local coding tools", Tools: base.Tools}}
		}
		out.ResponsesRequest.Tools = nil
		parallel := true
		out.ToolChoice, out.ParallelToolCalls = "auto", &parallel
	}
	if base.Text != nil {
		out.Text = &textConfig{Format: base.Text.Format}
		if out.Text.Format != nil {
			out.Text.Format.Strict = &loose
		}
	}
	out.ResponsesRequest.Text = nil
	return out
}
