package contract

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestCatalogServiceTiersJSONRoundTrip(t *testing.T) {
	for _, tiers := range [][]string{nil, {}, {ServiceTierPriority, ServiceTierUltrafast}} {
		cat := ModelCatalog{Models: []ModelInfo{{ID: "model", ModelCapabilities: ModelCapabilities{ServiceTiers: tiers}}}}
		data, err := json.Marshal(cat)
		if err != nil {
			t.Fatal(err)
		}
		var decoded ModelCatalog
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatal(err)
		}
		if got := decoded.Models[0].ServiceTiers; !reflect.DeepEqual(got, tiers) {
			t.Fatalf("round trip: got %#v, want %#v", got, tiers)
		}
	}
}

func TestRoutedServiceTiersComeFromEndpoints(t *testing.T) {
	info := ModelInfo{Routed: true, EndpointsComplete: true,
		ModelCapabilities: ModelCapabilities{ServiceTiers: []string{ServiceTierPriority, ServiceTierUltrafast}},
		Endpoints: []ModelEndpointInfo{
			{ID: "no-tiers", ModelCapabilities: ModelCapabilities{ServiceTiers: []string{}}},
			{ID: "unknown"},
		},
	}
	if tiers := info.EffectiveCapabilities("no-tiers").ServiceTiers; tiers == nil || len(tiers) != 0 {
		t.Fatalf("known-empty endpoint tiers = %#v", tiers)
	}
	for _, host := range []string{"unknown", ""} {
		if tiers := info.EffectiveCapabilities(host).ServiceTiers; tiers != nil {
			t.Fatalf("host %q inherited tiers %#v", host, tiers)
		}
	}
}

func TestMetadataUnknownZeroAndUnlimitedLimits(t *testing.T) {
	zero, finite := 0, 100
	for _, tc := range []struct {
		a, b      *int
		au, bu    bool
		want      *int
		unlimited bool
	}{
		{nil, nil, false, false, nil, false}, {&zero, &finite, false, false, &zero, false},
		{nil, &finite, true, false, &finite, false}, {nil, nil, true, true, nil, true},
		{nil, nil, true, false, nil, false},
	} {
		got, unlimited := commonModelLimit(tc.a, tc.b, tc.au, tc.bu)
		if !reflect.DeepEqual(got, tc.want) || unlimited != tc.unlimited {
			t.Fatalf("limit %v %v", got, unlimited)
		}
	}
	model := ModelInfo{Routed: true, EndpointsComplete: true, Endpoints: []ModelEndpointInfo{
		{ID: "a", ModelCapabilities: ModelCapabilities{UnlimitedLimits: map[string]bool{"contextTokens": true}}},
		{ID: "b", ModelCapabilities: ModelCapabilities{ContextTokens: &finite}},
	}}
	if got := model.EffectiveCapabilities("").ContextWindow(); got != finite {
		t.Fatalf("unlimited host lost finite sibling: %d", got)
	}
}

func TestExplicitModelWideLimitAppliesWithPartialHosts(t *testing.T) {
	n := 32000
	info := ModelInfo{Routed: true, LimitsApplyToAllRoutes: true, ModelCapabilities: ModelCapabilities{ContextTokens: &n}}
	if info.EffectiveCapabilities("").ContextWindow() != n {
		t.Fatal("explicit common model limit lost")
	}
	info.LimitsApplyToAllRoutes = false
	if info.EffectiveCapabilities("").ContextWindow() != 0 {
		t.Fatal("aggregate model limit became a guarantee")
	}
}

// TestModelCapabilitiesExplicitFieldSync ensures intersectCapabilities,
// overlayCapabilities, and Clone stay updated whenever ModelCapabilities
// gains or removes a field.
func TestModelCapabilitiesExplicitFieldSync(t *testing.T) {
	if got := reflect.TypeFor[ModelCapabilities]().NumField(); got != 25 {
		t.Fatalf("ModelCapabilities has %d fields (expected 25); update intersectCapabilities, overlayCapabilities, and Clone", got)
	}
	yes, no := true, false
	effort := "high"
	ctx1, ctx2 := 100_000, 64_000
	in1, out1, rt1, maxImg := 80_000, 8_000, 50_000, 10
	a := ModelCapabilities{
		Chat:                     &yes,
		InputModalities:          []string{"text", "image"},
		OutputModalities:         []string{"text"},
		Tools:                    &yes,
		StructuredOutput:         &no,
		Reasoning:                &yes,
		ReasoningMandatory:       &no,
		ReasoningDefaultEnabled:  &yes,
		ReasoningDefaultEffort:   &effort,
		ReasoningMaxTokens:       &yes,
		ReasoningPolicy:          true,
		ReasoningEfforts:         []string{"low", "high"},
		ReasoningEffortsComplete: true,
		Sampling:                 map[string]any{"temperature": map[string]any{"min": 0.0}},
		ReasoningOptions:         map[string]any{"mode": "auto"},
		ImageConstraints:         map[string]any{"max_bytes": 1024},
		Parameters:               map[string]bool{"temperature": true},
		ParametersComplete:       true,
		ContextTokens:            &ctx1,
		InputTokens:              &in1,
		OutputTokens:             &out1,
		RuntimeContextTokens:     &rt1,
		UnlimitedLimits:          map[string]bool{},
		MaxImages:                &maxImg,
		ServiceTiers:             []string{},
	}
	// Structural clone preserves nil vs non-nil empty slices and isolates mutations.
	cloned := ModelCatalog{
		Models: []ModelInfo{{ID: "m1", ModelCapabilities: a, Raw: json.RawMessage(`{"id":"m1"}`)}},
		Stale:  true,
		Error:  "cached",
	}.Clone()
	if !cloned.Stale || cloned.Error != "cached" {
		t.Fatalf("Clone dropped Stale/Error: %+v", cloned)
	}
	if cloned.Models[0].ServiceTiers == nil || len(cloned.Models[0].ServiceTiers) != 0 {
		t.Fatalf("Clone changed empty non-nil ServiceTiers to %#v", cloned.Models[0].ServiceTiers)
	}
	*cloned.Models[0].ContextTokens = 1
	cloned.Models[0].InputModalities[0] = "mutated"
	cloned.Models[0].Parameters["temperature"] = false
	cloned.Models[0].Sampling["temperature"].(map[string]any)["min"] = 99.0
	cloned.Models[0].Raw[0] = 'X'
	if *a.ContextTokens != 100_000 || a.InputModalities[0] != "text" || !a.Parameters["temperature"] || a.Sampling["temperature"].(map[string]any)["min"] != 0.0 {
		t.Fatal("ModelCatalog.Clone aliased source ModelCapabilities")
	}

	// Intersection takes minimum limits and zeroes disagreeing fields.
	b := a.Clone()
	*b.ContextTokens = ctx2
	b.Tools = &no
	b.Parameters = map[string]bool{"top_p": true}
	info := ModelInfo{
		Routed:            true,
		EndpointsComplete: true,
		Endpoints: []ModelEndpointInfo{
			{ID: "e1", ModelCapabilities: a},
			{ID: "e2", ModelCapabilities: b},
		},
	}
	eff := info.EffectiveCapabilities("")
	if eff.ContextTokens == nil || *eff.ContextTokens != ctx2 {
		t.Fatalf("intersected ContextTokens = %v, want %d", eff.ContextTokens, ctx2)
	}
	if eff.Tools != nil {
		t.Fatalf("disagreeing Tools = %v, want nil", *eff.Tools)
	}
	if eff.Parameters != nil || eff.ParametersComplete {
		t.Fatalf("disagreeing Parameters = %v complete=%v, want nil/false", eff.Parameters, eff.ParametersComplete)
	}
	if eff.ReasoningDefaultEffort == nil || *eff.ReasoningDefaultEffort != "high" {
		t.Fatalf("agreeing ReasoningDefaultEffort = %v, want high", eff.ReasoningDefaultEffort)
	}
}
