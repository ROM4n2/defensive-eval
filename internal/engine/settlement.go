package engine

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"dfs-eval/internal/infra/meter"
	"dfs-eval/internal/infra/store"
)

func interrupted(status string) bool {
	return status == StatusCancelled || status == StatusTimeout || status == StatusBudgetExceeded
}

// Drain before reading the intent counter. An interrupted trial may have
// made no requests; an incomplete settlement after a request is different.
func (r *Runner) settleCharges(proxy *meter.Proxy, tr *store.TrialRecord, model string, strict, agentStarted bool, intents *atomic.Int64) error {
	detCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	issue := proxy.Close(detCtx)
	issue = errors.Join(issue, errors.Join(proxy.ChargeErrors()...))
	charges := proxy.Charges()
	var total int64
	hasUnknown := issue != nil
	if strict && (intents.Load() != int64(len(charges)) || (len(charges) == 0 && agentStarted && !interrupted(tr.Status))) {
		hasUnknown = true
		issue = errors.Join(issue, errors.New("missing or unmatched model requests"))
	}
	for _, c := range charges {
		if strict && (c.RequestedModel != model || c.ServedModel != model || c.CostNanoUSD == nil || c.StatusCode != 200 || c.UpstreamID == "" || c.Error != "") {
			if issue == nil {
				issue = errors.New("model or billing evidence mismatch")
			}
		}
		if c.CostNanoUSD != nil {
			total += *c.CostNanoUSD
		} else if c.StatusCode == 200 || strict {
			hasUnknown = true
		}
		if err := r.Store.AppendCharge(detCtx, store.ChargeRow{
			RunID:            tr.RunID,
			TaskID:           tr.TaskID,
			Variant:          tr.Variant,
			Repeat:           tr.Repeat,
			LocalRequestID:   c.LocalRequestID,
			Protocol:         c.Protocol,
			UpstreamID:       c.UpstreamID,
			RequestedModel:   c.RequestedModel,
			ServedModel:      c.ServedModel,
			InputTokens:      c.Usage.InputTokens,
			OutputTokens:     c.Usage.OutputTokens,
			CacheReadTokens:  c.Usage.CacheReadTokens,
			CacheWriteTokens: c.Usage.CacheWriteTokens,
			CostNanoUSD:      c.CostNanoUSD,
			StatusCode:       c.StatusCode,
			DurationMS:       c.DurationMS,
			Error:            c.Error,
			CreatedAt:        time.Now().UTC(),
		}); err != nil {
			issue = errors.Join(issue, fmt.Errorf("persist charge: %w", err))
			hasUnknown = true
		}
	}
	tr.CostNanoUSD = &total
	tr.CostUnknown = hasUnknown

	return issue
}
