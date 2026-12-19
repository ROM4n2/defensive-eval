package meter

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
)

//go:embed prices.json
var embeddedPricesJSON []byte

const nanoScale int64 = 1_000_000_000

// ModelPrice holds fixed-precision per-1M-token rates in nanoUSD (1 USD = 1_000_000_000 nanoUSD).
type ModelPrice struct {
	InputPer1MNanoUSD      int64 `json:"input_per_1m_nano_usd"`
	OutputPer1MNanoUSD     int64 `json:"output_per_1m_nano_usd"`
	CacheReadPer1MNanoUSD  int64 `json:"cache_read_per_1m_nano_usd,omitempty"`
	CacheWritePer1MNanoUSD int64 `json:"cache_write_per_1m_nano_usd,omitempty"`
}

// PriceTable maps a model ID (or provider/model) to its fixed-precision rates.
type PriceTable map[string]ModelPrice

// PriceSource resolves live model rates from an optional external provider.
type PriceSource interface {
	LookupPrice(ctx context.Context, model string) (ModelPrice, bool)
}

// PriceCatalog resolves prices in strict priority order: override -> live -> embedded default.
type PriceCatalog struct {
	override PriceTable
	live     PriceSource
	embedded PriceTable
}

// NewPriceCatalog loads the embedded fallback catalog and wires optional override and live layers.
func NewPriceCatalog(override PriceTable, live PriceSource) (*PriceCatalog, error) {
	var emb PriceTable
	if err := json.Unmarshal(embeddedPricesJSON, &emb); err != nil {
		return nil, fmt.Errorf("parse embedded prices.json: %w", err)
	}
	ov := make(PriceTable, len(override))
	for k, v := range override {
		if err := validatePrice(v); err != nil {
			return nil, fmt.Errorf("override price %q: %w", k, err)
		}
		ov[strings.TrimSpace(k)] = v
	}
	return &PriceCatalog{
		override: ov,
		live:     live,
		embedded: emb,
	}, nil
}

func validatePrice(p ModelPrice) error {
	if p.InputPer1MNanoUSD < 0 || p.OutputPer1MNanoUSD < 0 ||
		p.CacheReadPer1MNanoUSD < 0 || p.CacheWritePer1MNanoUSD < 0 {
		return errors.New("negative price rate")
	}
	return nil
}

// Lookup searches override -> live -> embedded, supporting exact match and stripped provider/ prefix.
func (c *PriceCatalog) Lookup(ctx context.Context, model string) (ModelPrice, bool) {
	if c == nil {
		return ModelPrice{}, false
	}
	m := strings.TrimSpace(model)
	if m == "" {
		return ModelPrice{}, false
	}
	if p, ok := lookupTable(c.override, m); ok {
		return p, true
	}
	if c.live != nil {
		if p, ok := c.live.LookupPrice(ctx, m); ok && validatePrice(p) == nil {
			return p, true
		}
	}
	return lookupTable(c.embedded, m)
}

// MustLookup returns ErrPriceMissing when the model has no rate in any layer.
func (c *PriceCatalog) MustLookup(ctx context.Context, model string) (ModelPrice, error) {
	p, ok := c.Lookup(ctx, model)
	if !ok {
		return ModelPrice{}, fmt.Errorf("%w: %s", ErrPriceMissing, strings.TrimSpace(model))
	}
	return p, nil
}

func lookupTable(tbl PriceTable, model string) (ModelPrice, bool) {
	if len(tbl) == 0 {
		return ModelPrice{}, false
	}
	if p, ok := tbl[model]; ok {
		return p, true
	}
	if _, bare, ok := strings.Cut(model, "/"); ok {
		if p, found := tbl[bare]; found {
			return p, true
		}
	}
	return ModelPrice{}, false
}

// Usage captures normalized token counts across wire protocols.
// InputTokens is uncached prompt tokens; CacheReadTokens and CacheWriteTokens are accounted separately.
type Usage struct {
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	Complete         bool
}

// ComputeCostNanoUSD calculates exact fixed-precision cost in nanoUSD using big.Int division by 1_000_000.
func ComputeCostNanoUSD(price ModelPrice, u Usage) (int64, error) {
	if err := validatePrice(price); err != nil {
		return 0, err
	}
	if u.InputTokens < 0 || u.OutputTokens < 0 || u.CacheReadTokens < 0 || u.CacheWriteTokens < 0 {
		return 0, errors.New("negative token count")
	}
	parts := [][2]int64{
		{u.InputTokens, price.InputPer1MNanoUSD},
		{u.OutputTokens, price.OutputPer1MNanoUSD},
		{u.CacheReadTokens, price.CacheReadPer1MNanoUSD},
		{u.CacheWriteTokens, price.CacheWritePer1MNanoUSD},
	}
	var total int64
	for _, pair := range parts {
		cost, err := tokensToNanoUSD(pair[0], pair[1])
		if err != nil {
			return 0, err
		}
		if cost > 0 && total > math.MaxInt64-cost {
			return 0, errors.New("cost calculation overflowed int64")
		}
		total += cost
	}
	return total, nil
}

func tokensToNanoUSD(tokens, ratePer1MNanoUSD int64) (int64, error) {
	if tokens == 0 || ratePer1MNanoUSD == 0 {
		return 0, nil
	}
	prod := new(big.Int).Mul(big.NewInt(tokens), big.NewInt(ratePer1MNanoUSD))
	cost := new(big.Int).Quo(prod, big.NewInt(1_000_000))
	if !cost.IsInt64() {
		return 0, fmt.Errorf("cost calculation overflowed int64 for tokens=%d rate=%d", tokens, ratePer1MNanoUSD)
	}
	return cost.Int64(), nil
}

// ParseDecimalUSDToNano parses a non-negative decimal USD string (optionally prefixed with '$')
// into exact integer nanoUSD without floating-point arithmetic.
func ParseDecimalUSDToNano(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "$")
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty USD amount")
	}
	if strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return 0, fmt.Errorf("invalid signed USD amount %q", raw)
	}
	wholeStr, fracStr, hasDot := strings.Cut(s, ".")
	if hasDot && strings.Contains(fracStr, ".") {
		return 0, fmt.Errorf("invalid USD amount %q", raw)
	}
	if wholeStr == "" && fracStr == "" {
		return 0, fmt.Errorf("invalid USD amount %q: no digits", raw)
	}
	if wholeStr == "" {
		wholeStr = "0"
	}
	if !isAllASCII(wholeStr) || !isAllASCII(fracStr) {
		return 0, fmt.Errorf("invalid USD amount %q", raw)
	}
	if len(fracStr) > 9 {
		return 0, fmt.Errorf("USD amount %q exceeds 9 decimal places", raw)
	}
	fracPadded := fracStr + strings.Repeat("0", 9-len(fracStr))
	wholeVal, ok := new(big.Int).SetString(wholeStr, 10)
	if !ok {
		return 0, fmt.Errorf("invalid USD whole part %q", raw)
	}
	fracVal, ok := new(big.Int).SetString(fracPadded, 10)
	if !ok {
		return 0, fmt.Errorf("invalid USD fractional part %q", raw)
	}
	total := new(big.Int).Mul(wholeVal, big.NewInt(nanoScale))
	total.Add(total, fracVal)
	if !total.IsInt64() {
		return 0, fmt.Errorf("USD amount %q overflows int64 nanoUSD", raw)
	}
	return total.Int64(), nil
}

func isAllASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// FormatNanoUSD renders nanoUSD as a trimmed decimal USD string without float formatting.
func FormatNanoUSD(nano int64) string {
	const scale = uint64(1_000_000_000)
	neg := nano < 0
	var mag uint64
	if neg {
		mag = uint64(-(nano + 1)) + 1
	} else {
		mag = uint64(nano)
	}
	whole := mag / scale
	frac := mag % scale
	prefix := ""
	if neg {
		prefix = "-"
	}
	if frac == 0 {
		return fmt.Sprintf("%s%d", prefix, whole)
	}
	fracStr := strings.TrimRight(fmt.Sprintf("%09d", frac), "0")
	return fmt.Sprintf("%s%d.%s", prefix, whole, fracStr)
}
