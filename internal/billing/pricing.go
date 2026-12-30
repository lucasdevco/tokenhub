// Package billing is the sole authoritative module for versioned model pricing,
// safety-invariant fixed-point cost calculation, dual-funding (subscription + wallet)
// reservations, immutable ledger entries, and dead-instance recovery.
// Only cmd/tokenhub-server may import this package.
package billing

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strings"

	"github.com/lucasdevco/tokenhub/internal/protocol"
)

const (
	// UnitsPerUSD is the fixed-point ledger unit: 1 USD = 1,000,000,000 nano-USD.
	// $1.00 / 1M tokens equals exactly 1,000 units per token, preserving sub-cent
	// accuracy without floating-point rounding drift.
	UnitsPerUSD int64 = 1_000_000_000

	// DefaultMaxSingleChargeUnits caps any single request charge at $1,000,000.
	DefaultMaxSingleChargeUnits int64 = 1_000_000 * UnitsPerUSD
)

var (
	ratOneMillion  = big.NewRat(1_000_000, 1)
	ratUnitsPerUSD = big.NewRat(UnitsPerUSD, 1)
	ratZero        = big.NewRat(0, 1)
	ratOne         = big.NewRat(1, 1)
)

// PriceTier overrides per-million token rates once input context reaches MinInputTokens.
type PriceTier struct {
	MinInputTokens      int64  `json:"min_input_tokens" toml:"min_input_tokens"`
	InputPerMillionUSD  string `json:"input_per_million_usd" toml:"input_per_million_usd"`
	OutputPerMillionUSD string `json:"output_per_million_usd" toml:"output_per_million_usd"`
}

// ModelPrice is a self-contained, versioned pricing specification for one model.
type ModelPrice struct {
	Model                  string      `json:"model" toml:"model"`
	Version                int64       `json:"version" toml:"version"`
	InputPerMillionUSD     string      `json:"input_per_million_usd" toml:"input_per_million_usd"`
	OutputPerMillionUSD    string      `json:"output_per_million_usd" toml:"output_per_million_usd"`
	CacheReadMultiplier    string      `json:"cache_read_multiplier,omitempty" toml:"cache_read_multiplier,omitempty"`         // default "0.1"
	CacheWrite5mMultiplier string      `json:"cache_write_5m_multiplier,omitempty" toml:"cache_write_5m_multiplier,omitempty"` // default "1.25"
	CacheWrite1hMultiplier string      `json:"cache_write_1h_multiplier,omitempty" toml:"cache_write_1h_multiplier,omitempty"` // default "2.0"
	ToolCallFeeUSD         string      `json:"tool_call_fee_usd,omitempty" toml:"tool_call_fee_usd,omitempty"`                 // optional per-call fee in USD
	Tiers                  []PriceTier `json:"tiers,omitempty" toml:"tiers,omitempty"`
}

// CostBreakdown is the exact fixed-point billing result produced by the pure pricing engine.
type CostBreakdown struct {
	TotalUnits     int64 `json:"total_units"`
	PricingVersion int64 `json:"pricing_version"`
	Saturated      bool  `json:"saturated,omitempty"`
}

// ValidateModelPrice verifies all decimal rate strings and tier thresholds are non-negative.
func ValidateModelPrice(p ModelPrice) error {
	if strings.TrimSpace(p.Model) == "" {
		return errors.New("billing: model name is required")
	}
	if _, err := parseNonNegRat(p.InputPerMillionUSD, "0"); err != nil {
		return fmt.Errorf("billing: invalid input_per_million_usd: %w", err)
	}
	if _, err := parseNonNegRat(p.OutputPerMillionUSD, "0"); err != nil {
		return fmt.Errorf("billing: invalid output_per_million_usd: %w", err)
	}
	if _, err := parseNonNegRat(p.CacheReadMultiplier, "0.1"); err != nil {
		return fmt.Errorf("billing: invalid cache_read_multiplier: %w", err)
	}
	if _, err := parseNonNegRat(p.CacheWrite5mMultiplier, "1.25"); err != nil {
		return fmt.Errorf("billing: invalid cache_write_5m_multiplier: %w", err)
	}
	if _, err := parseNonNegRat(p.CacheWrite1hMultiplier, "2.0"); err != nil {
		return fmt.Errorf("billing: invalid cache_write_1h_multiplier: %w", err)
	}
	if _, err := parseNonNegRat(p.ToolCallFeeUSD, "0"); err != nil {
		return fmt.Errorf("billing: invalid tool_call_fee_usd: %w", err)
	}
	for i, tier := range p.Tiers {
		if tier.MinInputTokens <= 0 {
			return fmt.Errorf("billing: tier[%d].min_input_tokens must be positive", i)
		}
		if _, err := parseNonNegRat(tier.InputPerMillionUSD, "0"); err != nil {
			return fmt.Errorf("billing: tier[%d].input_per_million_usd: %w", i, err)
		}
		if _, err := parseNonNegRat(tier.OutputPerMillionUSD, "0"); err != nil {
			return fmt.Errorf("billing: tier[%d].output_per_million_usd: %w", i, err)
		}
	}
	return nil
}

// CalculateActualCost computes the exact fixed-point charge in ledger units for a completed
// (or partial) request. It is a pure function with zero I/O and guarantees:
//   - Cache read/write tokens are counted strictly once (subtracted from total input tokens).
//   - Negative inputs or invalid multipliers can NEVER produce a negative charge.
//   - All integer conversions pass through toLedgerUnits with ceiling rounding & saturation clamp.
func CalculateActualCost(price ModelPrice, usage protocol.Usage, groupMultiplier float64, maxSingleCharge int64) CostBreakdown {
	inTokens := clampNonNeg(usage.InputTokens)
	outTokens := clampNonNeg(usage.OutputTokens)
	cacheRead := clampNonNeg(usage.CacheReadTokens)
	cacheWrite5m := clampNonNeg(usage.CacheWrite5mTokens)
	cacheWrite1h := clampNonNeg(usage.CacheWrite1hTokens)
	toolCalls := clampNonNeg(usage.ToolCalls)

	// Select highest matching context-length tier.
	inRateStr := price.InputPerMillionUSD
	outRateStr := price.OutputPerMillionUSD
	if len(price.Tiers) > 0 {
		tiers := make([]PriceTier, len(price.Tiers))
		copy(tiers, price.Tiers)
		sort.Slice(tiers, func(i, j int) bool { return tiers[i].MinInputTokens < tiers[j].MinInputTokens })
		for _, t := range tiers {
			if inTokens >= t.MinInputTokens {
				inRateStr = t.InputPerMillionUSD
				outRateStr = t.OutputPerMillionUSD
			}
		}
	}

	inRate, _ := parseNonNegRat(inRateStr, "0")
	outRate, _ := parseNonNegRat(outRateStr, "0")
	readMult, _ := parseNonNegRat(price.CacheReadMultiplier, "0.1")
	write5mMult, _ := parseNonNegRat(price.CacheWrite5mMultiplier, "1.25")
	write1hMult, _ := parseNonNegRat(price.CacheWrite1hMultiplier, "2.0")
	toolFee, _ := parseNonNegRat(price.ToolCallFeeUSD, "0")

	// Count cached tokens strictly once: uncached = max(0, input - cacheRead - cacheWrite5m - cacheWrite1h).
	cachedSum := saturatingAdd(saturatingAdd(cacheRead, cacheWrite5m), cacheWrite1h)
	uncachedIn := inTokens - cachedSum
	if uncachedIn < 0 {
		uncachedIn = 0
	}

	// Accumulate total USD as an exact rational number.
	totalUSD := new(big.Rat)
	addTokenCost(totalUSD, uncachedIn, inRate, ratOne)
	addTokenCost(totalUSD, cacheRead, inRate, readMult)
	addTokenCost(totalUSD, cacheWrite5m, inRate, write5mMult)
	addTokenCost(totalUSD, cacheWrite1h, inRate, write1hMult)
	addTokenCost(totalUSD, outTokens, outRate, ratOne)
	if toolCalls > 0 && toolFee.Sign() > 0 {
		totalUSD.Add(totalUSD, new(big.Rat).Mul(big.NewRat(toolCalls, 1), toolFee))
	}

	// Apply group multiplier (validated finite & positive).
	multRat := parseGroupMultiplier(groupMultiplier)
	totalUSD.Mul(totalUSD, multRat)

	// Convert exact USD -> exact nano-USD units -> centralized saturating integer conversion.
	totalUnitsRat := new(big.Rat).Mul(totalUSD, ratUnitsPerUSD)
	units, saturated := toLedgerUnits(totalUnitsRat, maxSingleCharge)
	return CostBreakdown{
		TotalUnits:     units,
		PricingVersion: price.Version,
		Saturated:      saturated,
	}
}

// CalculateReserveCost computes the conservative pre-flight reservation charge.
// Per Section 4 Invariant #4, if the estimated charge saturates or exceeds maxSingleCharge,
// ErrChargeLimitExceeded is returned so upstream is never invoked.
func CalculateReserveCost(price ModelPrice, estInputTokens, maxOutputTokens int64, choices int, groupMultiplier float64, maxSingleCharge int64) (CostBreakdown, error) {
	if maxSingleCharge <= 0 {
		maxSingleCharge = DefaultMaxSingleChargeUnits
	}
	if choices < 1 {
		choices = 1
	}
	estOut := clampNonNeg(maxOutputTokens)
	if estOut == 0 {
		// Default conservative output reserve when client omitted max_tokens.
		estOut = 4096
	}
	// Multiply output tokens by choices using big.Int to avoid int64 overflow.
	outBig := new(big.Int).Mul(big.NewInt(estOut), big.NewInt(int64(choices)))
	if !outBig.IsInt64() {
		return CostBreakdown{TotalUnits: maxSingleCharge, PricingVersion: price.Version, Saturated: true}, ErrChargeLimitExceeded
	}
	bd := CalculateActualCost(price, protocol.Usage{
		InputTokens:  clampNonNeg(estInputTokens),
		OutputTokens: outBig.Int64(),
	}, groupMultiplier, maxSingleCharge)
	if bd.Saturated {
		return bd, ErrChargeLimitExceeded
	}
	return bd, nil
}

// toLedgerUnits is the SINGLE centralized conversion from exact rational ledger units
// to int64 billing units. Guarantees:
//   - Negative or zero values return (0, false) — never produces a negative charge.
//   - Non-zero positive fractional values round UP (ceiling) so tiny calls never leak free.
//   - Values exceeding maxUnits clamp to maxUnits with saturated=true.
func toLedgerUnits(v *big.Rat, maxUnits int64) (int64, bool) {
	if maxUnits <= 0 || maxUnits > math.MaxInt64 {
		maxUnits = DefaultMaxSingleChargeUnits
	}
	if v == nil || v.Sign() <= 0 {
		return 0, false
	}
	// Ceiling division: ceil(num / denom) = (num + denom - 1) / denom for num > 0, denom > 0.
	num := new(big.Int).Set(v.Num())
	denom := v.Denom()
	num.Add(num, denom)
	num.Sub(num, big.NewInt(1))
	ceilVal := new(big.Int).Quo(num, denom)

	maxBig := big.NewInt(maxUnits)
	if ceilVal.Cmp(maxBig) > 0 {
		return maxUnits, true
	}
	return ceilVal.Int64(), false
}

func addTokenCost(acc *big.Rat, tokens int64, perMillionUSD, multiplier *big.Rat) {
	if tokens <= 0 || perMillionUSD.Sign() <= 0 || multiplier.Sign() <= 0 {
		return
	}
	term := new(big.Rat).Mul(big.NewRat(tokens, 1), perMillionUSD)
	term.Mul(term, multiplier)
	term.Quo(term, ratOneMillion)
	acc.Add(acc, term)
}

func parseNonNegRat(raw, defaultVal string) (*big.Rat, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		s = defaultVal
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, fmt.Errorf("not a valid decimal number %q", s)
	}
	if r.Sign() < 0 {
		return nil, fmt.Errorf("must be non-negative: %q", s)
	}
	return r, nil
}

func parseGroupMultiplier(mult float64) *big.Rat {
	if math.IsNaN(mult) || math.IsInf(mult, 0) || mult <= 0 {
		return ratOne
	}
	r := new(big.Rat).SetFloat64(mult)
	if r == nil || r.Sign() <= 0 {
		return ratOne
	}
	return r
}

func clampNonNeg(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func saturatingAdd(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}
