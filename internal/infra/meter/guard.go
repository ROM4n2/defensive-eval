package meter

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
)

// RequestGuard is a serial paid-run contract. The input ceiling must be
// guaranteed upstream, including hidden, cached and tool input. A local byte
// or character estimate is not a token bound.
type RequestGuard struct {
	MaxRequests     int    `yaml:"max_requests"`
	MaxInputTokens  int64  `yaml:"max_input_tokens"`
	MaxOutputTokens int64  `yaml:"max_output_tokens"`
	Overrun         string `yaml:"overrun"`
}

type reservation struct {
	guard RequestGuard
	worst int64
	extra int64
}

// reserve validates the guard against an exact frozen override price and the
// trial budget limit, returning the worst-case cost of a single request.
func (c *PriceCatalog) reserve(model string, g RequestGuard, limit int64) (reservation, error) {
	if c == nil || g.MaxRequests <= 0 || g.MaxInputTokens <= 0 || g.MaxOutputTokens <= 0 || limit <= 0 {
		return reservation{}, errors.New("request guard requires positive request, token and budget limits")
	}
	extra, err := ParseDecimalUSDToNano(g.Overrun)
	if err != nil || extra > math.MaxInt64-limit {
		return reservation{}, errors.New("invalid request guard overrun")
	}
	p, ok := c.override[strings.TrimSpace(model)]
	if !ok || p.InputPer1MNanoUSD <= 0 || p.OutputPer1MNanoUSD <= 0 {
		return reservation{}, errors.New("request guard requires exact frozen input and output prices")
	}
	p.InputPer1MNanoUSD = max(p.InputPer1MNanoUSD, p.CacheReadPer1MNanoUSD, p.CacheWritePer1MNanoUSD)
	worst, err := costUpperBoundNanoUSD(p, Usage{InputTokens: g.MaxInputTokens, OutputTokens: g.MaxOutputTokens})
	if err != nil || worst <= 0 {
		return reservation{}, errors.New("invalid request guard cost bound")
	}
	return reservation{guard: g, worst: worst, extra: extra}, nil
}

// ValidateGuard proves that one guarded request has a finite worst-case cost
// under the frozen price table and the configured budget limit.
func (c *PriceCatalog) ValidateGuard(model string, g RequestGuard, limit int64) error {
	_, err := c.reserve(model, g, limit)
	return err
}

// costUpperBoundNanoUSD mirrors ComputeCostNanoUSD but rounds every component
// up, so the result is a provable upper bound rather than a floored estimate.
func costUpperBoundNanoUSD(p ModelPrice, u Usage) (int64, error) {
	if err := validatePrice(p); err != nil {
		return 0, err
	}
	if u.InputTokens < 0 || u.OutputTokens < 0 || u.CacheReadTokens < 0 || u.CacheWriteTokens < 0 {
		return 0, errors.New("negative token count")
	}
	parts := [][2]int64{
		{u.InputTokens, p.InputPer1MNanoUSD},
		{u.OutputTokens, p.OutputPer1MNanoUSD},
		{u.CacheReadTokens, p.CacheReadPer1MNanoUSD},
		{u.CacheWriteTokens, p.CacheWritePer1MNanoUSD},
	}
	var total int64
	for _, pair := range parts {
		cost, err := tokensToNanoUSDCeil(pair[0], pair[1])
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

func tokensToNanoUSDCeil(tokens, ratePer1MNanoUSD int64) (int64, error) {
	if tokens == 0 || ratePer1MNanoUSD == 0 {
		return 0, nil
	}
	prod := new(big.Int).Mul(big.NewInt(tokens), big.NewInt(ratePer1MNanoUSD))
	q, r := new(big.Int).QuoRem(prod, big.NewInt(1_000_000), new(big.Int))
	if r.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 0, fmt.Errorf("cost calculation overflowed int64 for tokens=%d rate=%d", tokens, ratePer1MNanoUSD)
	}
	return q.Int64(), nil
}

// Only a single completion on the pinned Chat model is covered by the reservation.
func (b reservation) prepare(body []byte, model string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return nil, errors.New("invalid chat request")
	}
	maxOut := b.guard.MaxOutputTokens
	for _, name := range []string{"max_completion_tokens", "max_tokens"} {
		if raw, ok := fields[name]; ok {
			var v int64
			if json.Unmarshal(raw, &v) != nil || v <= 0 {
				return nil, fmt.Errorf("invalid %s", name)
			}
			maxOut = min(maxOut, v)
		}
	}
	delete(fields, "max_tokens")
	fields["max_completion_tokens"] = json.RawMessage(fmt.Sprint(maxOut))
	fields["n"] = json.RawMessage("1")
	fields["model"], _ = json.Marshal(model)
	return json.Marshal(fields)
}

// LimitReason returns why the proxy last refused admission.
func (p *Proxy) LimitReason() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.limitReason
}

// admit checks request count and budget reservation before dispatch. Guarded
// proxies hold the single in-flight slot in handle, so one request owns the
// entire reservation through ledger settlement.
func (p *Proxy) admit() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.halted || p.budgetExceeded {
		if p.limitReason == "" {
			p.limitReason = "metering halted"
		}
		return false
	}
	if p.cfg.Guard != nil {
		switch {
		case p.seq >= p.bound.guard.MaxRequests:
			p.limitReason = "request count limit reached"
		case p.cfg.MaxNanoUSD <= 0 || p.spentNano >= p.cfg.MaxNanoUSD:
			p.limitReason = "trial hard budget limit reached"
		case p.bound.worst > p.cfg.MaxNanoUSD-p.spentNano+p.bound.extra:
			p.limitReason = "insufficient remaining budget for request reservation"
		}
		if p.limitReason != "" {
			p.budgetExceeded = true
			return false
		}
		return true
	}
	if p.cfg.MaxNanoUSD > 0 && p.spentNano >= p.cfg.MaxNanoUSD {
		p.budgetExceeded = true
		p.limitReason = "trial hard budget limit reached"
		return false
	}
	return true
}

// halt stops all further guarded dispatch on this proxy.
func (p *Proxy) halt(reason string) {
	p.mu.Lock()
	p.halted = true
	if p.limitReason == "" {
		p.limitReason = reason
	}
	p.mu.Unlock()
}
