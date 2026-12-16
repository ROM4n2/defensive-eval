package budget

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"
	"time"

	"dfs-eval/internal/manifest"
)

// Stage separates agent execution from prep, verification, and post-hoc judge costs.
type Stage string

const (
	StageAgent  Stage = "agent"
	StagePrep   Stage = "prep"
	StageVerify Stage = "verify"
	StageJudge  Stage = "judge"
)

// UsageEvent represents one metered request or phase cost event.
type UsageEvent struct {
	TrialKey          string `json:"trial_key"`
	RequestID         string `json:"request_id"`
	Stage             Stage  `json:"stage"`
	ModelID           string `json:"model_id,omitempty"`
	InputTokens       int64  `json:"input_tokens"`
	OutputTokens      int64  `json:"output_tokens"`
	CacheReadTokens   int64  `json:"cache_read_tokens"`
	CacheWriteTokens  int64  `json:"cache_write_tokens"`
	DurationMS        int64  `json:"duration_ms"`
	MissingUsage      bool   `json:"missing_usage,omitempty"`
	StreamInterrupted bool   `json:"stream_interrupted,omitempty"`
	Backfill          bool   `json:"backfill,omitempty"`
	ActualBillKnown   bool   `json:"actual_bill_known,omitempty"`
	ActualBillNanoUSD int64  `json:"actual_bill_nano_usd,omitempty"`
	PhaseCostNanoUSD  int64  `json:"phase_cost_nano_usd,omitempty"`
}

// Settlement is the deterministic fixed-precision budget and cost ledger for a trial.
type Settlement struct {
	TrialKey              string   `json:"trial_key"`
	UniqueRequests        int      `json:"unique_requests"`
	InputTokens           int64    `json:"input_tokens"`
	OutputTokens          int64    `json:"output_tokens"`
	CacheReadTokens       int64    `json:"cache_read_tokens"`
	CacheWriteTokens      int64    `json:"cache_write_tokens"`
	InputCostNanoUSD      int64    `json:"input_cost_nano_usd"`
	OutputCostNanoUSD     int64    `json:"output_cost_nano_usd"`
	CacheReadCostNanoUSD  int64    `json:"cache_read_cost_nano_usd"`
	CacheWriteCostNanoUSD int64    `json:"cache_write_cost_nano_usd"`
	AgentCostNanoUSD      int64    `json:"agent_cost_nano_usd"`
	BudgetMaxCostNanoUSD  int64    `json:"budget_max_cost_nano_usd"`
	OverrunNanoUSD        int64    `json:"overrun_nano_usd"`
	AgentDurationMS       int64    `json:"agent_duration_ms"`
	BudgetTimeoutMS       int64    `json:"budget_timeout_ms"`
	CostExceeded          bool     `json:"cost_exceeded"`
	TimeExceeded          bool     `json:"time_exceeded"`
	BudgetExceeded        bool     `json:"budget_exceeded"`
	SoftStopped           bool     `json:"soft_stopped"`
	UsageComplete         bool     `json:"usage_complete"`
	MissingUsageReasons   []string `json:"missing_usage_reasons,omitempty"`
	ModelMismatch         bool     `json:"model_mismatch"`
	ActualBillKnown       bool     `json:"actual_bill_known"`
	ActualBillNanoUSD     int64    `json:"actual_bill_nano_usd"`
	PrepDurationMS        int64    `json:"prep_duration_ms"`
	VerifyDurationMS      int64    `json:"verify_duration_ms"`
	PrepCostNanoUSD       int64    `json:"prep_cost_nano_usd"`
	VerifyCostNanoUSD     int64    `json:"verify_cost_nano_usd"`
	JudgeCostNanoUSD      int64    `json:"judge_cost_nano_usd"`
}

// Settle deduplicates events by (TrialKey, RequestID) and computes fixed-precision settlement.
func Settle(spec manifest.TrialSpec, events []UsageEvent) (Settlement, error) {
	if spec.Budget.TimeoutSeconds <= 0 || spec.Budget.MaxCostNanoUSD <= 0 {
		return Settlement{}, errors.New("invalid trial budget")
	}
	if spec.Budget.TimeoutSeconds > math.MaxInt64/1000 {
		return Settlement{}, errors.New("budget timeout_seconds overflow")
	}
	if spec.PriceTable.InputPer1MNanoUSD < 0 || spec.PriceTable.OutputPer1MNanoUSD < 0 ||
		spec.PriceTable.CacheReadPer1MNanoUSD < 0 || spec.PriceTable.CacheWritePer1MNanoUSD < 0 {
		return Settlement{}, errors.New("negative price rate in trial price table")
	}

	deduped, err := deduplicateUsage(spec.TrialKey, events)
	if err != nil {
		return Settlement{}, err
	}

	keys := make([]string, 0, len(deduped))
	for k := range deduped {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	s := Settlement{
		TrialKey:             spec.TrialKey,
		BudgetMaxCostNanoUSD: spec.Budget.MaxCostNanoUSD,
		BudgetTimeoutMS:      spec.Budget.TimeoutSeconds * 1000,
		UsageComplete:        true,
	}

	agentCount := 0
	allActualKnown := true
	var actualSum int64

	for _, k := range keys {
		ev := deduped[k]
		switch ev.Stage {
		case StageAgent:
			agentCount++
			s.UniqueRequests++
			if strings.TrimSpace(ev.ModelID) == "" {
				s.ModelMismatch = true
				s.UsageComplete = false
				s.MissingUsageReasons = append(s.MissingUsageReasons, fmt.Sprintf("request %s missing served model_id", ev.RequestID))
			} else if ev.ModelID != spec.Model.ModelID {
				s.ModelMismatch = true
			}
			if ev.MissingUsage || (ev.StreamInterrupted && !ev.Backfill) {
				s.UsageComplete = false
				s.MissingUsageReasons = append(s.MissingUsageReasons, fmt.Sprintf("request %s missing usage", ev.RequestID))
			}
			var err error
			if s.InputTokens, err = addInt64(s.InputTokens, ev.InputTokens); err != nil {
				return Settlement{}, err
			}
			if s.OutputTokens, err = addInt64(s.OutputTokens, ev.OutputTokens); err != nil {
				return Settlement{}, err
			}
			if s.CacheReadTokens, err = addInt64(s.CacheReadTokens, ev.CacheReadTokens); err != nil {
				return Settlement{}, err
			}
			if s.CacheWriteTokens, err = addInt64(s.CacheWriteTokens, ev.CacheWriteTokens); err != nil {
				return Settlement{}, err
			}
			if s.AgentDurationMS, err = addInt64(s.AgentDurationMS, ev.DurationMS); err != nil {
				return Settlement{}, err
			}
			if ev.ActualBillKnown {
				if actualSum, err = addInt64(actualSum, ev.ActualBillNanoUSD); err != nil {
					return Settlement{}, err
				}
			} else {
				allActualKnown = false
			}
		case StagePrep:
			var err error
			if s.PrepDurationMS, err = addInt64(s.PrepDurationMS, ev.DurationMS); err != nil {
				return Settlement{}, err
			}
			if s.PrepCostNanoUSD, err = addInt64(s.PrepCostNanoUSD, ev.PhaseCostNanoUSD); err != nil {
				return Settlement{}, err
			}
		case StageVerify:
			var err error
			if s.VerifyDurationMS, err = addInt64(s.VerifyDurationMS, ev.DurationMS); err != nil {
				return Settlement{}, err
			}
			if s.VerifyCostNanoUSD, err = addInt64(s.VerifyCostNanoUSD, ev.PhaseCostNanoUSD); err != nil {
				return Settlement{}, err
			}
		case StageJudge:
			var err error
			if s.JudgeCostNanoUSD, err = addInt64(s.JudgeCostNanoUSD, ev.PhaseCostNanoUSD); err != nil {
				return Settlement{}, err
			}
		default:
			return Settlement{}, fmt.Errorf("unknown usage stage %q", ev.Stage)
		}
	}

	if agentCount == 0 {
		s.UsageComplete = false
		s.MissingUsageReasons = append(s.MissingUsageReasons, "no agent usage events recorded")
	} else if allActualKnown {
		s.ActualBillKnown = true
		s.ActualBillNanoUSD = actualSum
	}

	if err := computeAgentCosts(&s, spec.PriceTable); err != nil {
		return Settlement{}, err
	}

	s.CostExceeded = s.AgentCostNanoUSD > s.BudgetMaxCostNanoUSD
	s.TimeExceeded = s.AgentDurationMS > s.BudgetTimeoutMS
	s.BudgetExceeded = s.CostExceeded || s.TimeExceeded
	if s.CostExceeded {
		s.OverrunNanoUSD = s.AgentCostNanoUSD - s.BudgetMaxCostNanoUSD
	}
	s.SoftStopped = s.AgentCostNanoUSD >= s.BudgetMaxCostNanoUSD || s.AgentDurationMS >= s.BudgetTimeoutMS
	return s, nil
}

func deduplicateUsage(trialKey string, events []UsageEvent) (map[string]UsageEvent, error) {
	deduped := make(map[string]UsageEvent, len(events))
	for _, ev := range events {
		if err := validateUsageEvent(trialKey, ev); err != nil {
			return nil, err
		}
		key := ev.TrialKey + "|" + ev.RequestID
		existing, exists := deduped[key]
		if !exists {
			deduped[key] = ev
			continue
		}
		resolved, err := resolveDuplicate(existing, ev)
		if err != nil {
			return nil, err
		}
		deduped[key] = resolved
	}
	return deduped, nil
}

func validateUsageEvent(trialKey string, ev UsageEvent) error {
	if strings.TrimSpace(ev.RequestID) == "" {
		return errors.New("usage event missing request_id")
	}
	if ev.TrialKey != trialKey {
		return fmt.Errorf("usage event trial_key mismatch: expected %q, got %q", trialKey, ev.TrialKey)
	}
	if ev.InputTokens < 0 || ev.OutputTokens < 0 || ev.CacheReadTokens < 0 || ev.CacheWriteTokens < 0 || ev.DurationMS < 0 || ev.PhaseCostNanoUSD < 0 || ev.ActualBillNanoUSD < 0 {
		return fmt.Errorf("usage event %q has negative metric", ev.RequestID)
	}
	return nil
}

func resolveDuplicate(existing, incoming UsageEvent) (UsageEvent, error) {
	if existing.Stage != incoming.Stage {
		return UsageEvent{}, fmt.Errorf("conflicting stage for trial=%s request=%s", incoming.TrialKey, incoming.RequestID)
	}
	if existing.ModelID != "" && incoming.ModelID != "" && existing.ModelID != incoming.ModelID {
		return UsageEvent{}, fmt.Errorf("conflicting model_id for trial=%s request=%s", incoming.TrialKey, incoming.RequestID)
	}

	existingIncomplete := existing.MissingUsage || (existing.StreamInterrupted && !existing.Backfill)
	incomingIncomplete := incoming.MissingUsage || (incoming.StreamInterrupted && !incoming.Backfill)

	if existingIncomplete && incoming.Backfill && !incoming.MissingUsage {
		return incoming, nil
	}
	if !existingIncomplete && existing.Backfill && incomingIncomplete {
		return existing, nil
	}
	if sameUsagePayload(existing, incoming) {
		return existing, nil
	}
	return UsageEvent{}, fmt.Errorf("conflicting usage for trial=%s request=%s", incoming.TrialKey, incoming.RequestID)
}

func sameUsagePayload(a, b UsageEvent) bool {
	return a.Stage == b.Stage &&
		a.ModelID == b.ModelID &&
		a.InputTokens == b.InputTokens &&
		a.OutputTokens == b.OutputTokens &&
		a.CacheReadTokens == b.CacheReadTokens &&
		a.CacheWriteTokens == b.CacheWriteTokens &&
		a.DurationMS == b.DurationMS &&
		a.MissingUsage == b.MissingUsage &&
		a.StreamInterrupted == b.StreamInterrupted &&
		a.Backfill == b.Backfill &&
		a.ActualBillKnown == b.ActualBillKnown &&
		a.ActualBillNanoUSD == b.ActualBillNanoUSD &&
		a.PhaseCostNanoUSD == b.PhaseCostNanoUSD
}

func computeAgentCosts(s *Settlement, pt manifest.PriceTable) error {
	var err error
	if s.InputCostNanoUSD, err = tokensToNanoUSD(s.InputTokens, pt.InputPer1MNanoUSD); err != nil {
		return err
	}
	if s.OutputCostNanoUSD, err = tokensToNanoUSD(s.OutputTokens, pt.OutputPer1MNanoUSD); err != nil {
		return err
	}
	if s.CacheReadCostNanoUSD, err = tokensToNanoUSD(s.CacheReadTokens, pt.CacheReadPer1MNanoUSD); err != nil {
		return err
	}
	if s.CacheWriteCostNanoUSD, err = tokensToNanoUSD(s.CacheWriteTokens, pt.CacheWritePer1MNanoUSD); err != nil {
		return err
	}
	var sum int64
	for _, part := range []int64{s.InputCostNanoUSD, s.OutputCostNanoUSD, s.CacheReadCostNanoUSD, s.CacheWriteCostNanoUSD} {
		if sum, err = addInt64(sum, part); err != nil {
			return err
		}
	}
	s.AgentCostNanoUSD = sum
	return nil
}

func addInt64(a, b int64) (int64, error) {
	if b > 0 && a > math.MaxInt64-b {
		return 0, errors.New("integer overflow in budget settlement")
	}
	return a + b, nil
}

func tokensToNanoUSD(tokens, ratePer1MNanoUSD int64) (int64, error) {
	prod := new(big.Int).Mul(big.NewInt(tokens), big.NewInt(ratePer1MNanoUSD))
	cost := new(big.Int).Quo(prod, big.NewInt(1_000_000))
	if !cost.IsInt64() {
		return 0, errors.New("cost calculation overflowed int64")
	}
	return cost.Int64(), nil
}

// ShouldStopNextRequest reports whether soft-stop should halt subsequent requests.
func ShouldStopNextRequest(spec manifest.TrialSpec, current Settlement, elapsed time.Duration) bool {
	if current.ModelMismatch {
		return true
	}
	if current.AgentCostNanoUSD >= spec.Budget.MaxCostNanoUSD {
		return true
	}
	if spec.Budget.TimeoutSeconds <= 0 || spec.Budget.TimeoutSeconds > math.MaxInt64/1000 {
		return true
	}
	if current.AgentDurationMS >= spec.Budget.TimeoutSeconds*1000 {
		return true
	}
	if spec.Budget.TimeoutSeconds > math.MaxInt64/int64(time.Second) {
		return false
	}
	limit := time.Duration(spec.Budget.TimeoutSeconds) * time.Second
	return elapsed >= limit
}

// InFlightFetcher retrieves reconciled usage for an interrupted/in-flight request ID.
type InFlightFetcher func(ctx context.Context, trialKey, requestID string) (UsageEvent, error)

// ReconcileInFlight queries in-flight request IDs using a bounded detached context.
func ReconcileInFlight(_ context.Context, timeout time.Duration, trialKey string, requestIDs []string, fetch InFlightFetcher) ([]UsageEvent, error) {
	if fetch == nil {
		return nil, errors.New("nil in-flight fetcher")
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	seen := make(map[string]bool, len(requestIDs))
	events := make([]UsageEvent, 0, len(requestIDs))
	for _, id := range requestIDs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ev, err := fetch(ctx, trialKey, id)
		if err != nil {
			return events, err
		}
		events = append(events, ev)
	}
	return events, nil
}
