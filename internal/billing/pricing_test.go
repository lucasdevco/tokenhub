package billing

import (
	"errors"
	"math"
	"testing"

	"github.com/lucasdevco/tokenhub/internal/protocol"
)

func TestPricingTiersCacheSingleCountAndTools(t *testing.T) {
	price := ModelPrice{
		Model:                  "claude-sonnet-4",
		Version:                3,
		InputPerMillionUSD:     "3.00",
		OutputPerMillionUSD:    "15.00",
		CacheReadMultiplier:    "0.1",
		CacheWrite5mMultiplier: "1.25",
		CacheWrite1hMultiplier: "2.0",
		ToolCallFeeUSD:         "0.01",
		Tiers: []PriceTier{
			{MinInputTokens: 200_000, InputPerMillionUSD: "6.00", OutputPerMillionUSD: "22.50"},
		},
	}
	if err := ValidateModelPrice(price); err != nil {
		t.Fatal(err)
	}

	// Base tier: 1000 total input (200 cache read + 100 cache write 5m + 700 uncached), 500 output, 1 tool call.
	// Uncached: 700 * 3000 = 2,100,000
	// CacheRead: 200 * 3000 * 0.1 = 60,000
	// CacheWrite5m: 100 * 3000 * 1.25 = 375,000
	// Output: 500 * 15000 = 7,500,000
	// Tool: 1 * 0.01 USD = 10,000,000
	// Total = 20,035,000 nano-USD
	got := CalculateActualCost(price, protocol.Usage{
		InputTokens:        1000,
		OutputTokens:       500,
		CacheReadTokens:    200,
		CacheWrite5mTokens: 100,
		ToolCalls:          1,
	}, 1.0, DefaultMaxSingleChargeUnits)
	if got.TotalUnits != 20_035_000 || got.PricingVersion != 3 || got.Saturated {
		t.Fatalf("base tier mismatch: %+v", got)
	}

	// Long-context tier (>= 200K input): 200,000 input at $6/1M = $1.20 = 1,200,000,000 units.
	tiered := CalculateActualCost(price, protocol.Usage{
		InputTokens: 200_000,
	}, 1.0, DefaultMaxSingleChargeUnits)
	if tiered.TotalUnits != 1_200_000_000 {
		t.Fatalf("expected 1,200,000,000 units on >200K tier, got %d", tiered.TotalUnits)
	}
}

func TestPricingSafetyInvariantsNoNegativeAndSaturation(t *testing.T) {
	price := ModelPrice{
		Model:               "expensive-model",
		Version:             1,
		InputPerMillionUSD:  "1000.00",
		OutputPerMillionUSD: "1000.00",
	}

	// Negative token counts & NaN/negative multipliers must NEVER yield a negative charge.
	for _, tc := range []struct {
		name string
		u    protocol.Usage
		mult float64
	}{
		{"negative tokens", protocol.Usage{InputTokens: -99999, OutputTokens: -500}, 1.0},
		{"negative multiplier", protocol.Usage{InputTokens: 100, OutputTokens: 100}, -5.0},
		{"NaN multiplier", protocol.Usage{InputTokens: 100, OutputTokens: 100}, math.NaN()},
		{"Inf multiplier", protocol.Usage{InputTokens: 100, OutputTokens: 100}, math.Inf(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bd := CalculateActualCost(price, tc.u, tc.mult, DefaultMaxSingleChargeUnits)
			if bd.TotalUnits < 0 {
				t.Fatalf("negative charge produced: %+v", bd)
			}
		})
	}

	// Overflow saturates cleanly instead of wrapping negative.
	capUnits := 10 * UnitsPerUSD
	sat := CalculateActualCost(price, protocol.Usage{InputTokens: math.MaxInt64 / 2, OutputTokens: math.MaxInt64 / 2}, 2.0, capUnits)
	if !sat.Saturated || sat.TotalUnits != capUnits {
		t.Fatalf("expected saturation at %d, got %+v", capUnits, sat)
	}

	// Pre-flight Reserve rejects charges exceeding cap with ErrChargeLimitExceeded.
	_, err := CalculateReserveCost(price, 100_000_000, 100_000_000, 1, 1.0, capUnits)
	if !errors.Is(err, ErrChargeLimitExceeded) {
		t.Fatalf("expected ErrChargeLimitExceeded, got %v", err)
	}
}
