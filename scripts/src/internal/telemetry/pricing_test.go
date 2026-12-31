package telemetry

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func almostEqual(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol
}

func TestLookupModelPriceBuiltIn(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_PRICING_FILE", filepath.Join(t.TempDir(), "missing-pricing.json"))

	cases := []struct {
		model string
		want  ModelPrice
		ok    bool
	}{
		{"gemini-4-neon-high", ModelPrice{3.00, 15.00, 0.15}, true},
		{"Gemini 4 Neon (High)", ModelPrice{3.00, 15.00, 0.15}, true},
		{"neon-high", ModelPrice{3.00, 15.00, 0.15}, true},
		{"gemini-pro-orchestrator-neon", ModelPrice{3.00, 15.00, 0.15}, true},
		{"gemini-4-hydrogen-high", ModelPrice{1.50, 7.50, 0.075}, true},
		{"gemini-4-hydrogen-tiered-xhigh", ModelPrice{1.50, 7.50, 0.075}, true},
		{"hydrogen-tiered-xhigh", ModelPrice{1.50, 7.50, 0.075}, true},
		{"hydrogen-tiered-high", ModelPrice{1.50, 7.50, 0.075}, true},
		{"gemini-helium-high", ModelPrice{1.50, 7.50, 0.075}, true},
		{"gemini-helium-xhigh", ModelPrice{1.50, 7.50, 0.075}, true},
		{"Gemini Helium (High)", ModelPrice{1.50, 7.50, 0.075}, true},
		{"gemini-4-helium-high", ModelPrice{1.50, 7.50, 0.075}, true},
		{"helium-low", ModelPrice{1.50, 7.50, 0.075}, true},
		{"gemini-4-carbon-high", ModelPrice{4.00, 20.00, 0.20}, true},
		{"gemini-pro-orchestrator", ModelPrice{4.00, 20.00, 0.20}, true},
		{"claude-opus-5-5-high", ModelPrice{4.00, 20.00, 0.20}, true},
		{"opus-5-5-high", ModelPrice{4.00, 20.00, 0.20}, true},
		{"claude-sonnet-5-5-high", ModelPrice{2.00, 10.00, 0.10}, true},
		{"sonnet-5-5-high", ModelPrice{2.00, 10.00, 0.10}, true},
		{"gemini-3.1-pro", ModelPrice{2.00, 12.00, 0.20}, true},
		{"gemini-3.8-flash", ModelPrice{0.75, 3.75, 0.075}, true},
		{"gemini-3.1-flash-lite", ModelPrice{0.25, 1.50, 0.025}, true},
		{"flash-lite", ModelPrice{0.25, 1.50, 0.025}, true},
		{"gemini-3-flash", ModelPrice{0.75, 3.75, 0.075}, true},
		{"gemini-3.5-flash", ModelPrice{0.75, 3.75, 0.075}, true},
		{"gemini-4-flash", ModelPrice{0.75, 3.75, 0.075}, true},
		{"gemini-4-pro", ModelPrice{2.00, 12.00, 0.20}, true},
		{"gpt-5", ModelPrice{1.25, 10.00, 0.125}, true},
		{"gpt-5-mini", ModelPrice{0.25, 2.00, 0.025}, true},
		{"gpt-4.1", ModelPrice{2.00, 8.00, 0.50}, true},
		{"gpt-4o", ModelPrice{2.50, 10.00, 1.25}, true},
		{"o3", ModelPrice{2.00, 8.00, 0.50}, true},
		{"o4-mini", ModelPrice{1.10, 4.40, 0.275}, true},
		{"claude-sonnet-4", ModelPrice{3.00, 15.00, 0.30}, true},
		{"claude-sonnet-4-20250514", ModelPrice{3.00, 15.00, 0.30}, true},
		{"claude-opus-4", ModelPrice{15.00, 75.00, 1.50}, true},
		{"claude-opus-4-20250514", ModelPrice{15.00, 75.00, 1.50}, true},
		{"claude-haiku", ModelPrice{0.80, 4.00, 0.08}, true},
		{"unknown-custom-model-v9", ModelPrice{}, false},
		{"   ", ModelPrice{}, false},
	}

	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			got, ok := LookupModelPrice(tc.model)
			if ok != tc.ok {
				t.Fatalf("LookupModelPrice(%q) ok = %v, want %v (got=%+v)", tc.model, ok, tc.ok, got)
			}
			if !ok {
				return
			}
			if !almostEqual(got.InputPer1M, tc.want.InputPer1M, 1e-9) ||
				!almostEqual(got.OutputPer1M, tc.want.OutputPer1M, 1e-9) ||
				!almostEqual(got.CacheReadPer1M, tc.want.CacheReadPer1M, 1e-9) {
				t.Fatalf("LookupModelPrice(%q) = %+v, want %+v", tc.model, got, tc.want)
			}
		})
	}
}

func TestEstimateCostUSDExactAndNoThinkingDoubleCount(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_PRICING_FILE", filepath.Join(t.TempDir(), "missing-pricing.json"))

	usage := TokenUsage{
		InputTokens:     1_000_000,
		OutputTokens:    500_000,
		CacheReadTokens: 2_000_000,
		ThinkingTokens:  400_000, // already included in OutputTokens by agy
	}

	cases := []struct {
		model string
		want  float64
	}{
		{"gemini-4-neon-high", 3.00 + 0.5*15.00 + 2.0*0.15},         // 10.80
		{"gemini-4-hydrogen-high", 1.50 + 0.5*7.50 + 2.0*0.075},    // 5.40
		{"hydrogen-tiered-xhigh", 1.50 + 0.5*7.50 + 2.0*0.075},     // 5.40
		{"gemini-helium-high", 1.50 + 0.5*7.50 + 2.0*0.075},        // 5.40
		{"gemini-4-carbon-high", 4.00 + 0.5*20.00 + 2.0*0.20},      // 14.40
		{"gemini-pro-orchestrator-neon", 3.00 + 0.5*15.00 + 2.0*0.15},
		{"gemini-pro-orchestrator", 4.00 + 0.5*20.00 + 2.0*0.20},
		{"claude-opus-5-5-high", 4.00 + 0.5*20.00 + 2.0*0.20},
		{"claude-sonnet-5-5-high", 2.00 + 0.5*10.00 + 2.0*0.10},    // 7.20
		{"gemini-3.1-flash-lite", 0.25 + 0.5*1.50 + 2.0*0.025},     // 1.05
	}

	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			got, ok := EstimateCostUSD(tc.model, usage)
			if !ok {
				t.Fatalf("EstimateCostUSD(%q) returned ok=false", tc.model)
			}
			if !almostEqual(got, tc.want, 1e-9) {
				t.Fatalf("EstimateCostUSD(%q) = %.9f, want %.9f", tc.model, got, tc.want)
			}

			noThink := usage
			noThink.ThinkingTokens = 0
			gotNoThink, ok := EstimateCostUSD(tc.model, noThink)
			if !ok || !almostEqual(got, gotNoThink, 1e-9) {
				t.Fatalf("ThinkingTokens affected cost for %q: with=%v without=%v", tc.model, got, gotNoThink)
			}
		})
	}

	if cost, ok := EstimateCostUSD("unknown-model", usage); ok || cost != 0 {
		t.Fatalf("unknown model EstimateCostUSD = (%v, %v), want (0, false)", cost, ok)
	}

	negCost, ok := EstimateCostUSD("gemini-4-neon-high", TokenUsage{
		InputTokens:     -100,
		OutputTokens:    -50,
		CacheReadTokens: -200,
	})
	if !ok || negCost != 0 {
		t.Fatalf("negative tokens EstimateCostUSD = (%v, %v), want (0, true)", negCost, ok)
	}
}

func TestPricingFileOverrideAndValidation(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("GENTLE_ODD_STATE_DIR", stateDir)
	t.Setenv("GENTLE_ODD_PRICING_FILE", "")

	if got := PricingFilePath(); got != filepath.Join(stateDir, "pricing.json") {
		t.Fatalf("default PricingFilePath() = %q, want %q", got, filepath.Join(stateDir, "pricing.json"))
	}

	overridePath := filepath.Join(t.TempDir(), "custom-pricing.json")
	t.Setenv("GENTLE_ODD_PRICING_FILE", overridePath)
	if got := PricingFilePath(); got != overridePath {
		t.Fatalf("overridden PricingFilePath() = %q, want %q", got, overridePath)
	}

	// Top-level map with valid overrides alongside negative, overflow-Inf, and malformed entries.
	raw := `{
		"gemini-4-neon": {"input_per_1m": 5.00, "output_per_1m": 25.00, "cache_read_per_1m": 0.50},
		"custom-model": {"input_per_1m": 1.25, "output_per_1m": 2.50, "cache_read_per_1m": 0.05},
		"flash": {"input_per_1m": 9.00, "output_per_1m": 9.00, "cache_read_per_1m": 0.90},
		"flash-lite": {"input_per_1m": 0.10, "output_per_1m": 0.20, "cache_read_per_1m": 0.01},
		"bad-negative": {"input_per_1m": -1.0, "output_per_1m": 5.0, "cache_read_per_1m": 0.1},
		"bad-neg-cache": {"input_per_1m": 1.0, "output_per_1m": 5.0, "cache_read_per_1m": -0.1},
		"bad-inf": {"input_per_1m": 1e500, "output_per_1m": 5.0, "cache_read_per_1m": 0.1},
		"bad-type": "not-an-object"
	}`
	if err := os.WriteFile(overridePath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	if p, ok := LookupModelPrice("gemini-4-neon-high"); !ok || !almostEqual(p.InputPer1M, 5.00, 1e-9) {
		t.Fatalf("override gemini-4-neon-high = (%+v, %v), want InputPer1M=5.00", p, ok)
	}
	if p, ok := LookupModelPrice("custom-model"); !ok || !almostEqual(p.OutputPer1M, 2.50, 1e-9) {
		t.Fatalf("override custom-model = (%+v, %v), want OutputPer1M=2.50", p, ok)
	}
	// Longest-match must select flash-lite over flash.
	if p, ok := LookupModelPrice("gemini-3.1-flash-lite"); !ok || !almostEqual(p.InputPer1M, 0.10, 1e-9) {
		t.Fatalf("longest-match flash-lite = (%+v, %v), want InputPer1M=0.10", p, ok)
	}
	for _, bad := range []string{"bad-negative", "bad-neg-cache", "bad-inf", "bad-type"} {
		if _, ok := LookupModelPrice(bad); ok {
			t.Fatalf("expected invalid override %q to be rejected", bad)
		}
	}

	// Nested "models" key format.
	nested := `{"models": {"gemini-4-carbon": {"input_per_1m": 6.0, "output_per_1m": 30.0, "cache_read_per_1m": 0.3}}}`
	if err := os.WriteFile(overridePath, []byte(nested), 0o600); err != nil {
		t.Fatal(err)
	}
	if p, ok := LookupModelPrice("gemini-4-carbon-high"); !ok || !almostEqual(p.InputPer1M, 6.0, 1e-9) {
		t.Fatalf("nested models override = (%+v, %v), want InputPer1M=6.0", p, ok)
	}

	// Malformed JSON falls back gracefully to built-in rates.
	if err := os.WriteFile(overridePath, []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if p, ok := LookupModelPrice("gemini-4-neon-high"); !ok || !almostEqual(p.InputPer1M, 3.00, 1e-9) {
		t.Fatalf("malformed pricing.json fallback = (%+v, %v), want built-in InputPer1M=3.00", p, ok)
	}

	// Oversized (>64 KiB) file is ignored safely.
	oversized := `{"gemini-4-neon": {"input_per_1m": 99.0, "output_per_1m": 99.0, "cache_read_per_1m": 9.0}, "pad": "` + strings.Repeat("a", 70*1024) + `"}`
	if err := os.WriteFile(overridePath, []byte(oversized), 0o600); err != nil {
		t.Fatal(err)
	}
	if p, ok := LookupModelPrice("gemini-4-neon-high"); !ok || !almostEqual(p.InputPer1M, 3.00, 1e-9) {
		t.Fatalf("oversized pricing.json fallback = (%+v, %v), want built-in InputPer1M=3.00", p, ok)
	}
}

func TestTotalEstimatedCostUSD(t *testing.T) {
	t.Setenv("GENTLE_ODD_STATE_DIR", t.TempDir())
	t.Setenv("GENTLE_ODD_PRICING_FILE", filepath.Join(t.TempDir(), "missing-pricing.json"))

	total, priced, unpriced := TotalEstimatedCostUSD(nil)
	if total != 0 || priced != 0 || unpriced != 0 {
		t.Fatalf("empty TotalEstimatedCostUSD = (%v, %d, %d), want (0, 0, 0)", total, priced, unpriced)
	}

	models := map[string]ModelUsageEntry{
		"gemini-4-neon-high": {
			Model: "gemini-4-neon-high",
			Runs:  2,
			Usage: TokenUsage{
				InputTokens:     420_000,
				OutputTokens:    12_000,
				CacheReadTokens: 1_680_000,
			},
		},
		"claude-opus-5-5-high": {
			Model: "claude-opus-5-5-high",
			Runs:  1,
			Usage: TokenUsage{
				InputTokens:     100_000,
				OutputTokens:    5_400,
				CacheReadTokens: 100_000,
			},
		},
		"unknown-custom-v1": {
			Model: "unknown-custom-v1",
			Runs:  3,
			Usage: TokenUsage{
				InputTokens:  50_000,
				OutputTokens: 5_000,
			},
		},
	}

	total, priced, unpriced = TotalEstimatedCostUSD(models)
	want := 1.692 + 0.528 // 2.220
	if priced != 2 || unpriced != 1 || !almostEqual(total, want, 1e-9) {
		t.Fatalf("TotalEstimatedCostUSD = (%.9f, %d, %d), want (%.9f, 2, 1)", total, priced, unpriced, want)
	}
}
