package gateway

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
)

// ModelPrice holds fixed-precision per-1M-token rates in nanoUSD (1 USD = 1_000_000_000 nanoUSD).
type ModelPrice struct {
	InputPer1MNanoUSD      int64 `json:"input_per_1m_nano_usd"`
	OutputPer1MNanoUSD     int64 `json:"output_per_1m_nano_usd"`
	CacheReadPer1MNanoUSD  int64 `json:"cache_read_per_1m_nano_usd,omitempty"`
	CacheWritePer1MNanoUSD int64 `json:"cache_write_per_1m_nano_usd,omitempty"`
}

// PriceTable maps a frozen price reference or model ID to its fixed-precision rates.
type PriceTable map[string]ModelPrice

// Lookup resolves price by explicit priceRef first, then modelID.
func (pt PriceTable) Lookup(priceRef, modelID string) (ModelPrice, bool) {
	if p, ok := pt[strings.TrimSpace(priceRef)]; ok {
		return p, true
	}
	if p, ok := pt[strings.TrimSpace(modelID)]; ok {
		return p, true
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
	if price.InputPer1MNanoUSD < 0 || price.OutputPer1MNanoUSD < 0 ||
		price.CacheReadPer1MNanoUSD < 0 || price.CacheWritePer1MNanoUSD < 0 {
		return 0, errors.New("negative price rate")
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
		c, err := tokensToNanoUSD(pair[0], pair[1])
		if err != nil {
			return 0, err
		}
		if c > 0 && total > math.MaxInt64-c {
			return 0, errors.New("cost calculation overflowed int64")
		}
		total += c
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
