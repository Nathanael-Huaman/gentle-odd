package telemetry

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
)

const maxPricingFileBytes = 64 * 1024

// ModelPrice holds USD per 1M token rates for a model family.
type ModelPrice struct {
	InputPer1M     float64 `json:"input_per_1m"`
	OutputPer1M    float64 `json:"output_per_1m"`
	CacheReadPer1M float64 `json:"cache_read_per_1m"`
}

// Verified 2026 Gemini API & Anthropic Claude 5.5 API rate card.
var builtInPriceCatalog = map[string]ModelPrice{
	// Gemini 4 Hydrogen ($1.50 / $7.50 / $0.075)
	"gemini-4-hydrogen": {InputPer1M: 1.50, OutputPer1M: 7.50, CacheReadPer1M: 0.075},
	"hydrogen-tiered":   {InputPer1M: 1.50, OutputPer1M: 7.50, CacheReadPer1M: 0.075},
	"hydrogen":          {InputPer1M: 1.50, OutputPer1M: 7.50, CacheReadPer1M: 0.075},

	// Gemini Helium ($1.50 / $7.50 / $0.075)
	"gemini-helium":   {InputPer1M: 1.50, OutputPer1M: 7.50, CacheReadPer1M: 0.075},
	"gemini-4-helium": {InputPer1M: 1.50, OutputPer1M: 7.50, CacheReadPer1M: 0.075},
	"helium":          {InputPer1M: 1.50, OutputPer1M: 7.50, CacheReadPer1M: 0.075},

	// Gemini 4 Neon ($3.00 / $15.00 / $0.15)
	"gemini-pro-orchestrator-neon": {InputPer1M: 3.00, OutputPer1M: 15.00, CacheReadPer1M: 0.15},
	"orchestrator-neon":            {InputPer1M: 3.00, OutputPer1M: 15.00, CacheReadPer1M: 0.15},
	"gemini-4-neon":                {InputPer1M: 3.00, OutputPer1M: 15.00, CacheReadPer1M: 0.15},
	"neon":                         {InputPer1M: 3.00, OutputPer1M: 15.00, CacheReadPer1M: 0.15},

	// Gemini 4 Carbon ($4.00 / $20.00 / $0.20)
	"gemini-pro-orchestrator": {InputPer1M: 4.00, OutputPer1M: 20.00, CacheReadPer1M: 0.20},
	"gemini-4-carbon":         {InputPer1M: 4.00, OutputPer1M: 20.00, CacheReadPer1M: 0.20},
	"carbon":                  {InputPer1M: 4.00, OutputPer1M: 20.00, CacheReadPer1M: 0.20},

	// Gemini 2.5 / 3 / 3.1 / 4 Pro ($2.00 / $12.00 / $0.20)
	"gemini-4-pro":   {InputPer1M: 2.00, OutputPer1M: 12.00, CacheReadPer1M: 0.20},
	"gemini-3.1-pro": {InputPer1M: 2.00, OutputPer1M: 12.00, CacheReadPer1M: 0.20},
	"gemini-2.5-pro": {InputPer1M: 2.00, OutputPer1M: 12.00, CacheReadPer1M: 0.20},
	"gemini-3-pro":   {InputPer1M: 2.00, OutputPer1M: 12.00, CacheReadPer1M: 0.20},

	// Gemini 2.0 / 2.5 / 3 / 3.5 / 3.8 / 4 Flash ($0.75 / $3.75 / $0.075)
	"gemini-4-flash":   {InputPer1M: 0.75, OutputPer1M: 3.75, CacheReadPer1M: 0.075},
	"gemini-3.8-flash": {InputPer1M: 0.75, OutputPer1M: 3.75, CacheReadPer1M: 0.075},
	"gemini-3.5-flash": {InputPer1M: 0.75, OutputPer1M: 3.75, CacheReadPer1M: 0.075},
	"gemini-3-flash":   {InputPer1M: 0.75, OutputPer1M: 3.75, CacheReadPer1M: 0.075},
	"gemini-2.5-flash": {InputPer1M: 0.75, OutputPer1M: 3.75, CacheReadPer1M: 0.075},
	"gemini-2.0-flash": {InputPer1M: 0.75, OutputPer1M: 3.75, CacheReadPer1M: 0.075},

	// Gemini 3.1 Flash-Lite ($0.25 / $1.50 / $0.025)
	"gemini-3.1-flash-lite": {InputPer1M: 0.25, OutputPer1M: 1.50, CacheReadPer1M: 0.025},
	"flash-lite":            {InputPer1M: 0.25, OutputPer1M: 1.50, CacheReadPer1M: 0.025},

	// OpenAI / GPT models (since quota tracks Claude / GPT)
	"gpt-5-mini": {InputPer1M: 0.25, OutputPer1M: 2.00, CacheReadPer1M: 0.025},
	"gpt-5":      {InputPer1M: 1.25, OutputPer1M: 10.00, CacheReadPer1M: 0.125},
	"gpt-4.1":    {InputPer1M: 2.00, OutputPer1M: 8.00, CacheReadPer1M: 0.50},
	"gpt-4o":     {InputPer1M: 2.50, OutputPer1M: 10.00, CacheReadPer1M: 1.25},
	"o3":         {InputPer1M: 2.00, OutputPer1M: 8.00, CacheReadPer1M: 0.50},
	"o4-mini":    {InputPer1M: 1.10, OutputPer1M: 4.40, CacheReadPer1M: 0.275},

	// Claude 4 distinct rate cards (avoid colliding with Claude 5.5 via substring match)
	"claude-sonnet-4": {InputPer1M: 3.00, OutputPer1M: 15.00, CacheReadPer1M: 0.30},
	"claude-opus-4":   {InputPer1M: 15.00, OutputPer1M: 75.00, CacheReadPer1M: 1.50},

	// Claude Sonnet 5.5 ($2.00 / $10.00 / $0.10)
	"claude-sonnet-5-5": {InputPer1M: 2.00, OutputPer1M: 10.00, CacheReadPer1M: 0.10},
	"claude-sonnet":     {InputPer1M: 2.00, OutputPer1M: 10.00, CacheReadPer1M: 0.10},
	"sonnet-5-5":        {InputPer1M: 2.00, OutputPer1M: 10.00, CacheReadPer1M: 0.10},

	// Claude Opus 5.5 ($4.00 / $20.00 / $0.20)
	"claude-opus-5-5": {InputPer1M: 4.00, OutputPer1M: 20.00, CacheReadPer1M: 0.20},
	"claude-opus":     {InputPer1M: 4.00, OutputPer1M: 20.00, CacheReadPer1M: 0.20},
	"opus-5-5":        {InputPer1M: 4.00, OutputPer1M: 20.00, CacheReadPer1M: 0.20},

	// Claude Haiku ($0.80 / $4.00 / $0.08)
	"claude-haiku": {InputPer1M: 0.80, OutputPer1M: 4.00, CacheReadPer1M: 0.08},
	"haiku":        {InputPer1M: 0.80, OutputPer1M: 4.00, CacheReadPer1M: 0.08},
}

// PricingFilePath returns GENTLE_ODD_PRICING_FILE if set, or <StateDir>/pricing.json.
func PricingFilePath() string {
	if p := strings.TrimSpace(os.Getenv("GENTLE_ODD_PRICING_FILE")); p != "" {
		return p
	}
	return filepath.Join(StateDir(), "pricing.json")
}

// LookupModelPrice resolves the USD per 1M token rate card for model. Local pricing.json
// overrides take precedence over built-in defaults, using longest-match within each layer.
func LookupModelPrice(model string) (ModelPrice, bool) {
	norm := normalizeModelName(model)
	if norm == "" {
		return ModelPrice{}, false
	}

	if overrides := loadPricingOverrides(PricingFilePath()); len(overrides) > 0 {
		if p, ok := matchLongestPattern(norm, overrides); ok {
			return p, true
		}
	}
	return matchLongestPattern(norm, builtInPriceCatalog)
}

func matchLongestPattern(norm string, catalog map[string]ModelPrice) (ModelPrice, bool) {
	if exact, ok := catalog[norm]; ok {
		return exact, true
	}

	var bestPattern string
	var bestPrice ModelPrice
	matched := false
	for pattern, price := range catalog {
		if !strings.Contains(norm, pattern) {
			continue
		}
		if !matched || len(pattern) > len(bestPattern) || (len(pattern) == len(bestPattern) && pattern < bestPattern) {
			bestPattern = pattern
			bestPrice = price
			matched = true
		}
	}
	return bestPrice, matched
}

// EstimateCostUSD estimates the USD cost for a single model usage record.
// ThinkingTokens are not added separately because agy already includes them in OutputTokens.
func EstimateCostUSD(model string, u TokenUsage) (float64, bool) {
	p, ok := LookupModelPrice(model)
	if !ok {
		return 0, false
	}
	in := max0(u.InputTokens)
	cache := max0(u.CacheReadTokens)
	out := max0(u.OutputTokens)
	cost := (float64(in)*p.InputPer1M + float64(cache)*p.CacheReadPer1M + float64(out)*p.OutputPer1M) / 1_000_000.0
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
		return 0, false
	}
	return cost, true
}

// TotalEstimatedCostUSD sums estimated USD cost across all priced models and reports
// how many model entries were priced vs unpriced.
func TotalEstimatedCostUSD(models map[string]ModelUsageEntry) (total float64, priced int, unpriced int) {
	for key, entry := range models {
		name := strings.TrimSpace(entry.Model)
		if name == "" {
			name = strings.TrimSpace(key)
		}
		cost, ok := EstimateCostUSD(name, entry.Usage)
		if ok {
			total += cost
			priced++
		} else {
			unpriced++
		}
	}
	return total, priced, unpriced
}

func max0(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func normalizeModelName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	prevDash := false
	for _, r := range s {
		switch r {
		case ' ', '_', '(', ')', '[', ']', '/', ',', '-':
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
		default:
			b.WriteRune(r)
			prevDash = false
		}
	}
	return strings.Trim(b.String(), "-")
}

func isValidModelPrice(p ModelPrice) bool {
	for _, r := range []float64{p.InputPer1M, p.OutputPer1M, p.CacheReadPer1M} {
		if math.IsNaN(r) || math.IsInf(r, 0) || r < 0 {
			return false
		}
	}
	return true
}

func loadPricingOverrides(path string) map[string]ModelPrice {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxPricingFileBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxPricingFileBytes {
		return nil
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil || len(top) == 0 {
		return nil
	}

	entries := top
	if rawModels, ok := top["models"]; ok {
		trimmed := bytes.TrimSpace(rawModels)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			var nested map[string]json.RawMessage
			if err := json.Unmarshal(trimmed, &nested); err == nil {
				isWrapper := len(nested) == 0
				for _, val := range nested {
					tv := bytes.TrimSpace(val)
					if len(tv) > 0 && tv[0] == '{' {
						isWrapper = true
						break
					}
				}
				if isWrapper {
					entries = nested
				}
			}
		}
	}

	out := make(map[string]ModelPrice, len(entries))
	for k, rawVal := range entries {
		normKey := normalizeModelName(k)
		if normKey == "" {
			continue
		}
		trimmed := bytes.TrimSpace(rawVal)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			continue
		}
		var p ModelPrice
		if err := json.Unmarshal(trimmed, &p); err != nil {
			continue
		}
		if !isValidModelPrice(p) {
			continue
		}
		out[normKey] = p
	}
	return out
}
