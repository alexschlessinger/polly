package main

import (
	"math"
	"strings"
	"testing"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/turnfmt"
	"github.com/alexschlessinger/pollytool/llm"
)

func TestModelPricingUsesSelectedRouteAndAdvertisedUnits(t *testing.T) {
	f := &modelForm{provider: "openrouter", infos: map[string]llm.ModelInfo{"org/model": {
		ID: "org/model", Routed: true,
		Prices: []llm.ModelPrice{
			{Item: "prompt", Amount: "0.000002", Currency: "USD", Unit: "token"},
			{Item: "completion", Amount: "0.000008", Currency: "USD", Unit: "token"},
			{Item: "input_cache_read", Amount: "0.0000005", Currency: "USD", Unit: "token"},
		},
		Endpoints: []llm.ModelEndpointInfo{
			{ID: "host", Prices: []llm.ModelPrice{{Item: "prompt", Amount: 3.5, Currency: "USD", Unit: "million tokens"}}},
			{ID: "unknown"},
		},
	}}}
	for _, tc := range []struct{ name, want string }{
		{"org/model", "$2 in · $8 out · $0.5 cached"},
		{"org/model:host", "$3.5 in"},
		{"org/model:unknown", ""}, {"org/model:missing", ""}, {"org/", ""},
	} {
		f.model.SetText(tc.name)
		if got := f.modelPricing(); got != tc.want {
			t.Fatalf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
func TestModelPricingPreservesFreeAndOmitsUnspecifiedOrInvalidPrices(t *testing.T) {
	f := &modelForm{provider: "huggingface", infos: map[string]llm.ModelInfo{"org/model": {
		ID: "org/model", Prices: []llm.ModelPrice{
			{Item: "input", Amount: 0, Currency: "USD", Unit: "million tokens"},
			{Item: "output", Amount: 4, Currency: "USD"},
			{Item: "cached_input", Amount: -1, Currency: "USD", Unit: "token"},
		},
	}}}
	f.model.SetText("org/model")
	if got := f.modelPricing(); got != "$0 in" {
		t.Fatal(got)
	}
	info := f.infos["org/model"]
	info.Prices = []llm.ModelPrice{{Item: "input", Amount: "NaN", Currency: "USD", Unit: "token"}, {Item: "output", Amount: "Inf", Currency: "USD", Unit: "token"}}
	f.infos[info.ID] = info
	if f.modelPricing() != "" {
		t.Fatal("invalid prices displayed")
	}
}
func TestModelPricingInSetupNote(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	r, _ := newFormREPL(t)
	f := r.model.modal.modelForm
	prices := []llm.ModelPrice{
		{Item: "input", Amount: "12.75", Currency: "USD", Unit: "million tokens"},
		{Item: "output", Amount: "45.25", Currency: "USD", Unit: "million tokens"},
		{Item: "cached_input", Amount: "1.25", Currency: "USD", Unit: "million tokens"},
	}
	f.setCatalog(llm.ModelCatalog{Models: []llm.ModelInfo{{ID: "current", Prices: prices}}})
	for _, width := range []int{40, 70, 100} {
		text := plainStyledText(f.text(24, width))
		for _, line := range strings.Split(text, "\n") {
			if len([]rune(line)) > width {
				t.Fatalf("overflow at %d: %q", width, line)
			}
		}
	}
	if text := plainStyledText(f.text(24, 100)); !strings.Contains(text, "$12.75 in · $45.25 out · $1.25 cached") {
		t.Fatalf("setup Model note:\n%s", text)
	}
}

func TestModelRatesForRoute(t *testing.T) {
	info := llm.ModelInfo{
		ID: "org/model",
		Prices: []llm.ModelPrice{
			{Item: "prompt", Amount: "0.000002", Currency: "USD", Unit: "token"},
			{Item: "completion", Amount: "0.000008", Currency: "USD", Unit: "token"},
			{Item: "input_cache_read", Amount: "0.0000005", Currency: "USD", Unit: "token"},
			{Item: "input_cache_write", Amount: 2.5, Currency: "USD", Unit: "million tokens"},
		},
		Endpoints: []llm.ModelEndpointInfo{
			{ID: "host", Prices: []llm.ModelPrice{
				{Item: "input", Amount: 3, Currency: "USD", Unit: "million tokens"},
				{Item: "output", Amount: 9, Currency: "USD", Unit: "million tokens"},
			}},
			{ID: "half", Prices: []llm.ModelPrice{{Item: "input", Amount: 3, Currency: "USD", Unit: "million tokens"}}},
			{ID: "euro", Prices: []llm.ModelPrice{
				{Item: "input", Amount: 3, Currency: "EUR", Unit: "million tokens"},
				{Item: "output", Amount: 9, Currency: "EUR", Unit: "million tokens"},
			}},
		},
	}
	close := func(a, b float64) bool { return math.Abs(a-b) < 1e-15 }
	aggregate := turnfmt.ModelRatesFor(info, "")
	if !aggregate.Known || !close(aggregate.In, 2e-6) || !close(aggregate.Out, 8e-6) ||
		!aggregate.HasCacheRead || !close(aggregate.CacheRead, 0.5e-6) ||
		!aggregate.HasCacheWrite || !close(aggregate.CacheWrite, 2.5e-6) {
		t.Fatalf("aggregate rates = %+v", aggregate)
	}
	pinned := turnfmt.ModelRatesFor(info, "host")
	if !pinned.Known || !close(pinned.In, 3e-6) || !close(pinned.Out, 9e-6) || pinned.HasCacheRead || pinned.HasCacheWrite {
		t.Fatalf("pinned rates = %+v; endpoint prices must not borrow aggregate cache rates", pinned)
	}
	for _, host := range []string{"half", "euro", "missing"} {
		if rates := turnfmt.ModelRatesFor(info, host); rates.Known {
			t.Fatalf("%s: rates known = %+v", host, rates)
		}
	}
}
