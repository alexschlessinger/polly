package main

import (
	"fmt"
	"math"
	"strconv"

	"github.com/alexschlessinger/pollytool/llm"
)

// turnRates are a model's advertised prices in US dollars per token. A zero
// cache rate means the catalog advertised none.
type turnRates struct {
	in, out, cacheRead, cacheWrite float64
	hasCacheRead, hasCacheWrite    bool
	known                          bool
}

// cost prices a request's usage. Cache counts are subsets of in: a cache rate
// replaces the input rate for those tokens, and a missing one leaves them at
// the input rate.
func (r turnRates) cost(in, out, cacheRead, cacheWrite int) float64 {
	usd := float64(in)*r.in + float64(out)*r.out
	if r.hasCacheRead {
		usd += float64(cacheRead) * (r.cacheRead - r.in)
	}
	if r.hasCacheWrite {
		usd += float64(cacheWrite) * (r.cacheWrite - r.in)
	}
	return max(usd, 0)
}

// turnCost is a turn's cost as a status row shows it: billed by the provider,
// or estimated from advertised rates.
type turnCost struct {
	usd       float64
	known     bool
	estimated bool
}

// formatCostAmount renders a US dollar amount to four significant digits
// without exponent notation, trimming trailing zeros.
func formatCostAmount(usd float64) string {
	if usd <= 0 || math.IsNaN(usd) || math.IsInf(usd, 0) {
		return "0"
	}
	decimals := min(max(3-int(math.Floor(math.Log10(usd))), 0), 12)
	s := strconv.FormatFloat(usd, 'f', decimals, 64)
	if decimals > 0 {
		for s[len(s)-1] == '0' {
			s = s[:len(s)-1]
		}
		if s[len(s)-1] == '.' {
			s = s[:len(s)-1]
		}
	}
	return s
}

// formatCostUSD is formatCostAmount with the dollar sign.
func formatCostUSD(usd float64) string {
	return "$" + formatCostAmount(usd)
}

// routeRates returns a route's input, output and cached-input prices per
// million tokens, "" for each one the catalog leaves out.
func routeRates(info llm.ModelInfo, host string) (in, out, cached string) {
	for _, price := range routePrices(info, host) {
		amount, ok := pricePerMillion(price)
		if !ok {
			continue
		}
		switch priceItemKind(price.Item) {
		case priceInput:
			in = amount
		case priceOutput:
			out = amount
		case priceCacheRead:
			cached = amount
		}
	}
	return in, out, cached
}

// routePrices returns the prices for a route: a pinned host's endpoint
// prices, or the model's advertised prices. Missing endpoint prices are never
// filled from aggregate model prices.
func routePrices(info llm.ModelInfo, host string) []llm.ModelPrice {
	if host == "" {
		return info.Prices
	}
	for _, endpoint := range info.Endpoints {
		if endpoint.ID == host {
			return endpoint.Prices
		}
	}
	return nil
}

type priceKind int

const (
	priceOther priceKind = iota
	priceInput
	priceOutput
	priceCacheRead
	priceCacheWrite
)

func priceItemKind(item string) priceKind {
	switch item {
	case "input", "prompt":
		return priceInput
	case "output", "completion":
		return priceOutput
	case "input_cache_read", "cache_read", "cached_input":
		return priceCacheRead
	case "input_cache_write", "cache_write", "cache_creation":
		return priceCacheWrite
	}
	return priceOther
}

// modelRatesFor returns a route's US dollar rates per token. Rates are known
// only when both input and output prices are.
func modelRatesFor(info llm.ModelInfo, host string) turnRates {
	var rates turnRates
	var hasIn, hasOut bool
	for _, price := range routePrices(info, host) {
		if price.Currency != "USD" {
			continue
		}
		perMillion, ok := pricePerMillionValue(price)
		if !ok {
			continue
		}
		perToken := perMillion / 1_000_000
		switch priceItemKind(price.Item) {
		case priceInput:
			rates.in, hasIn = perToken, true
		case priceOutput:
			rates.out, hasOut = perToken, true
		case priceCacheRead:
			rates.cacheRead, rates.hasCacheRead = perToken, true
		case priceCacheWrite:
			rates.cacheWrite, rates.hasCacheWrite = perToken, true
		}
	}
	rates.known = hasIn && hasOut
	return rates
}

// pricePerMillionValue converts a price to its amount per million tokens.
func pricePerMillionValue(price llm.ModelPrice) (float64, bool) {
	factor := float64(0)
	switch price.Unit {
	case "token":
		factor = 1_000_000
	case "million tokens":
		factor = 1
	default:
		return 0, false
	}
	value, err := strconv.ParseFloat(fmt.Sprint(price.Amount), 64)
	if err != nil || value < 0 || math.IsNaN(value) || math.IsInf(value, 0) || price.Currency == "" {
		return 0, false
	}
	value *= factor
	if math.IsInf(value, 0) {
		return 0, false
	}
	return value, true
}

func pricePerMillion(price llm.ModelPrice) (string, bool) {
	value, ok := pricePerMillionValue(price)
	if !ok {
		return "", false
	}
	currency := price.Currency + " "
	if price.Currency == "USD" {
		currency = "$"
	}
	return currency + strconv.FormatFloat(value, 'g', 6, 64), true
}
