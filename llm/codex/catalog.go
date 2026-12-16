package codex

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/alexschlessinger/pollytool/llm/internal/catalog"
	"github.com/alexschlessinger/pollytool/llm/internal/contract"
	"github.com/alexschlessinger/pollytool/llm/internal/httpx"
)

// ListModels fetches the selected registration's authorized model catalog.
func ListModels(ctx context.Context, client *http.Client, t contract.ModelTarget, login contract.Login) (contract.ModelCatalog, error) {
	if login == nil {
		return contract.ModelCatalog{}, contract.ErrModelMetadataUnknown
	}
	_, err := login.Credential(ctx)
	if err != nil {
		return contract.ModelCatalog{}, fmt.Errorf("%w: %w", contract.ErrModelMetadataUnknown, err)
	}
	base := strings.TrimRight(t.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	if client == nil {
		client = httpx.DefaultClient()
	}
	call := &callState{}
	provider := NewProvider(login, base, WithHTTPClient(client))
	client = provider.signing("application/json", call)
	uri := provider.baseURL + "/models"
	// A listing shows what the backend lists; a model it hides can still be
	// named.
	decode := decodeModel
	if t.Model == "" {
		decode = decodeListedModel
	}
	var listing catalog.Listing
	raw, err := catalog.FetchJSON(ctx, client, http.MethodGet, uri, nil, nil)
	if err == nil {
		err = listing.AddPage(raw, "models", t.Model, decode)
	}
	if err != nil {
		if e := call.refreshError(); e != nil {
			return contract.ModelCatalog{}, e
		}
		return contract.ModelCatalog{}, err
	}
	return listing.InProviderOrder(t.Model, nil)
}

// decodeListedModel is decodeModel for a listing: a record the backend
// hides decodes to nothing.
func decodeListedModel(r map[string]any) contract.ModelInfo {
	if v := catalog.Str(r["visibility"]); v != "list" {
		return contract.ModelInfo{}
	}
	return decodeModel(r)
}

// decodeModel reads one backend record: the slug is the id, the plan
// serves every model as a chat model with tools and reasoning, and the
// record states the context window, the reasoning levels the model takes,
// and, for a model on its way out, when it retires and what replaces it.
func decodeModel(r map[string]any) contract.ModelInfo {
	info := catalog.BaseModel(r)
	info.ID = catalog.Str(r["slug"])
	if catalog.Str(r["display_name"]) != "" {
		info.Name = catalog.Str(r["display_name"])
	}
	info.Chat, info.Tools, info.Reasoning = catalog.Truth(true), catalog.Truth(true), catalog.Truth(true)
	if info.InputModalities == nil {
		info.InputModalities = catalog.Strings(r, "input_modalities")
	}
	if info.InputModalities == nil {
		info.InputModalities = []string{"image", "text"}
	}
	if info.OutputModalities == nil {
		info.OutputModalities = []string{"text"}
	}
	if v := catalog.IntPtr(r["context_window"]); v != nil {
		info.ContextTokens = v
	}
	if v := catalog.IntPtr(r["max_output_tokens"]); v != nil {
		info.OutputTokens = v
	}
	if levels := reasoningLevels(r["supported_reasoning_levels"]); len(levels) > 0 {
		info.ReasoningEfforts, info.ReasoningEffortsComplete = levels, true
	}
	if d := catalog.Str(r["default_reasoning_level"]); d != "" {
		info.ReasoningDefaultEffort = &d
	}
	if tiers := serviceTiers(r); tiers != nil {
		info.ServiceTiers = tiers
		supported := slices.Contains(tiers, contract.ServiceTierPriority) || slices.Contains(tiers, contract.ServiceTierUltrafast)
		info.Parameters = map[string]bool{contract.ParameterServiceTier: supported}
	}
	if upgrade := catalog.Obj(r["upgrade"]); upgrade != nil {
		if at := catalog.Str(upgrade["retirement_at"]); at != "" {
			info.Lifecycle["shutdown_date"] = at
		}
		if next := catalog.Str(upgrade["model"]); next != "" {
			info.Lifecycle["successor"] = next
		}
	}
	return info
}

// serviceTiers combines current wire IDs with the legacy speed words
// that have a known wire equivalent. Null declares no current tiers;
// only a missing service_tiers field without a legacy list leaves tiers unknown.
func serviceTiers(r map[string]any) []string {
	raw, present := r["service_tiers"]
	entries := catalog.Array(raw)
	speeds := catalog.Array(r["additional_speed_tiers"])
	if !present && speeds == nil {
		return nil
	}
	tiers := make([]string, 0, len(entries)+len(speeds))
	for _, entry := range entries {
		if id := catalog.Str(catalog.Obj(entry)["id"]); id != "" {
			tiers = append(tiers, id)
		}
	}
	for _, speed := range speeds {
		switch catalog.Str(speed) {
		case "fast":
			tiers = append(tiers, contract.ServiceTierPriority)
		case "ultrafast":
			tiers = append(tiers, contract.ServiceTierUltrafast)
		}
	}
	slices.Sort(tiers)
	return slices.Compact(tiers)
}

// reasoningLevels reads the efforts a record lists, as bare words or as
// objects naming one.
func reasoningLevels(v any) []string {
	var out []string
	for _, entry := range catalog.Array(v) {
		switch x := entry.(type) {
		case string:
			out = append(out, x)
		case map[string]any:
			for _, key := range []string{"effort", "level", "id"} {
				if s := catalog.Str(x[key]); s != "" {
					out = append(out, s)
					break
				}
			}
		}
	}
	return out
}
