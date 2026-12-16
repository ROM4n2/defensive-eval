package budget_test

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"dfs-eval/internal/budget"
	"dfs-eval/internal/manifest"
)

func budgetTrialSpec() manifest.TrialSpec {
	return manifest.TrialSpec{
		ExperimentDigest: "sha256:exp1",
		TaskDigest:       "sha256:task1",
		TaskID:           "t1",
		Group:            manifest.GroupB,
		Repeat:           1,
		TrialKey:         "sha256:trial-1",
		Model: manifest.ModelSpec{
			Provider:        "anthropic",
			ModelID:         "claude-sonnet-4-6",
			ReasoningEffort: "high",
			PiVersion:       "1.10.0",
			HarborVersion:   "0.9.0",
		},
		Budget: manifest.Budget{
			TimeoutSeconds: 10,
			MaxCostNanoUSD: 1_000, // 1000 nanoUSD exact boundary test
		},
		PriceTable: manifest.PriceTable{
			Version:                "v1",
			Currency:               "USD",
			InputPer1MNanoUSD:      1_000_000, // 1 nanoUSD per token
			OutputPer1MNanoUSD:     2_000_000, // 2 nanoUSD per token
			CacheReadPer1MNanoUSD:  500_000,   // 0.5 nanoUSD per token -> 2 tokens = 1 nanoUSD
			CacheWritePer1MNanoUSD: 1_500_000, // 1.5 nanoUSD per token
		},
	}
}

func TestSettleExactBoundaryAndSmallestUnitOverrunWithoutTruncation(t *testing.T) {
	spec := budgetTrialSpec()

	// Exact limit: 500 input (500) + 100 output (200) + 200 cache_read (100) + 133? wait: 200*1.5=300; let's do 200*0.5=100, 100*1=100? Let's make exact 1000:
	// 400 input (400) + 100 output (200) + 200 cache_read (100) + 200 cache_write (300) = 1000 nanoUSD.
	exactEvents := []budget.UsageEvent{
		{
			TrialKey:         spec.TrialKey,
			RequestID:        "req-1",
			Stage:            budget.StageAgent,
			ModelID:          spec.Model.ModelID,
			InputTokens:      400,
			OutputTokens:     100,
			CacheReadTokens:  200,
			CacheWriteTokens: 200,
			DurationMS:       1000,
		},
	}
	sExact, err := budget.Settle(spec, exactEvents)
	if err != nil {
		t.Fatalf("Settle exact failed: %v", err)
	}
	if sExact.AgentCostNanoUSD != 1000 || sExact.BudgetExceeded || sExact.OverrunNanoUSD != 0 || !sExact.UsageComplete {
		t.Fatalf("expected exact limit within budget, got %+v", sExact)
	}
	if !budget.ShouldStopNextRequest(spec, sExact, 5*time.Second) {
		t.Fatalf("at exact cost limit, subsequent request should be soft-stopped")
	}

	// Exceed by 1 nanoUSD (smallest unit): last request must NOT be truncated!
	overEvents := []budget.UsageEvent{
		{
			TrialKey:    spec.TrialKey,
			RequestID:   "req-1",
			Stage:       budget.StageAgent,
			ModelID:     spec.Model.ModelID,
			InputTokens: 900, // 900 nanoUSD
			DurationMS:  1000,
		},
		{
			TrialKey:    spec.TrialKey,
			RequestID:   "req-2",
			Stage:       budget.StageAgent,
			ModelID:     spec.Model.ModelID,
			InputTokens: 101, // 101 nanoUSD -> total 1001, overrun 1
			DurationMS:  500,
		},
	}
	sOver, err := budget.Settle(spec, overEvents)
	if err != nil {
		t.Fatalf("Settle over failed: %v", err)
	}
	if sOver.AgentCostNanoUSD != 1001 || sOver.OverrunNanoUSD != 1 || !sOver.BudgetExceeded || !sOver.CostExceeded {
		t.Fatalf("expected full last-request cost 1001 with overrun 1, got %+v", sOver)
	}
}

func TestSettleDedupeOutOfOrderConflictAndStreamBackfill(t *testing.T) {
	spec := budgetTrialSpec()
	ev1 := budget.UsageEvent{
		TrialKey: spec.TrialKey, RequestID: "req-1", Stage: budget.StageAgent, ModelID: spec.Model.ModelID,
		InputTokens: 100, DurationMS: 200,
	}
	ev2 := budget.UsageEvent{
		TrialKey: spec.TrialKey, RequestID: "req-2", Stage: budget.StageAgent, ModelID: spec.Model.ModelID,
		OutputTokens: 50, DurationMS: 300,
	}

	// Duplicate + out-of-order must equal canonical order.
	sA, err := budget.Settle(spec, []budget.UsageEvent{ev1, ev2})
	if err != nil {
		t.Fatalf("Settle A failed: %v", err)
	}
	sB, err := budget.Settle(spec, []budget.UsageEvent{ev2, ev1, ev2, ev1})
	if err != nil {
		t.Fatalf("Settle B failed: %v", err)
	}
	if sA.AgentCostNanoUSD != sB.AgentCostNanoUSD || sA.UniqueRequests != sB.UniqueRequests || sA.AgentDurationMS != sB.AgentDurationMS {
		t.Fatalf("dedupe/out-of-order mismatch: %+v vs %+v", sA, sB)
	}

	// Conflicting settled usage for same RequestID must be rejected.
	conflict := ev1
	conflict.InputTokens = 105
	if _, err := budget.Settle(spec, []budget.UsageEvent{ev1, conflict}); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("expected conflict error, got %v", err)
	}

	// Stream disconnect followed by backfill must reconcile cleanly.
	interrupted := budget.UsageEvent{
		TrialKey: spec.TrialKey, RequestID: "req-stream", Stage: budget.StageAgent, ModelID: spec.Model.ModelID,
		StreamInterrupted: true, MissingUsage: true, DurationMS: 400,
	}
	backfill := budget.UsageEvent{
		TrialKey: spec.TrialKey, RequestID: "req-stream", Stage: budget.StageAgent, ModelID: spec.Model.ModelID,
		InputTokens: 250, DurationMS: 450, Backfill: true,
	}
	sBackfill, err := budget.Settle(spec, []budget.UsageEvent{interrupted, backfill})
	if err != nil {
		t.Fatalf("backfill settlement failed: %v", err)
	}
	if !sBackfill.UsageComplete || sBackfill.AgentCostNanoUSD != 250 || sBackfill.UniqueRequests != 1 {
		t.Fatalf("expected reconciled backfill usage=250 complete=true, got %+v", sBackfill)
	}
}

func TestSettleSeparateCostsUnknownActualBillAndMissingUsage(t *testing.T) {
	spec := budgetTrialSpec()
	events := []budget.UsageEvent{
		{
			TrialKey: spec.TrialKey, RequestID: "prep-1", Stage: budget.StagePrep, DurationMS: 2000, PhaseCostNanoUSD: 50,
		},
		{
			TrialKey: spec.TrialKey, RequestID: "agent-1", Stage: budget.StageAgent, ModelID: spec.Model.ModelID,
			InputTokens: 300, DurationMS: 1200, ActualBillKnown: false,
		},
		{
			TrialKey: spec.TrialKey, RequestID: "verify-1", Stage: budget.StageVerify, DurationMS: 3000, PhaseCostNanoUSD: 75,
		},
		{
			TrialKey: spec.TrialKey, RequestID: "judge-1", Stage: budget.StageJudge, DurationMS: 1500, PhaseCostNanoUSD: 400,
		},
	}

	s, err := budget.Settle(spec, events)
	if err != nil {
		t.Fatalf("Settle failed: %v", err)
	}
	if s.AgentCostNanoUSD != 300 || s.PrepCostNanoUSD != 50 || s.VerifyCostNanoUSD != 75 || s.JudgeCostNanoUSD != 400 {
		t.Fatalf("costs not separated properly: %+v", s)
	}
	if s.PrepDurationMS != 2000 || s.AgentDurationMS != 1200 || s.VerifyDurationMS != 3000 {
		t.Fatalf("durations not separated properly: %+v", s)
	}
	if s.ActualBillKnown || s.ActualBillNanoUSD != 0 {
		t.Fatalf("unknown actual bill must stay unknown and not copy standardized cost: %+v", s)
	}

	// Missing critical usage must mark UsageComplete=false (cannot succeed).
	missing := append(events, budget.UsageEvent{
		TrialKey: spec.TrialKey, RequestID: "agent-2", Stage: budget.StageAgent, ModelID: spec.Model.ModelID,
		MissingUsage: true,
	})
	sMissing, err := budget.Settle(spec, missing)
	if err != nil {
		t.Fatalf("Settle with missing usage failed: %v", err)
	}
	if sMissing.UsageComplete || len(sMissing.MissingUsageReasons) == 0 {
		t.Fatalf("missing usage must mark UsageComplete=false: %+v", sMissing)
	}
}

func TestReconcileInFlightUsesDetachedBoundedContext(t *testing.T) {
	parentCtx, cancel := context.WithCancel(context.Background())
	cancel()

	seenLive := false
	seenDeadline := false
	events, err := budget.ReconcileInFlight(parentCtx, time.Second, "sha256:t1", []string{"req-1"}, func(ctx context.Context, trialKey, requestID string) (budget.UsageEvent, error) {
		seenLive = ctx.Err() == nil
		_, seenDeadline = ctx.Deadline()
		return budget.UsageEvent{
			TrialKey: trialKey, RequestID: requestID, Stage: budget.StageAgent, InputTokens: 50, Backfill: true,
		}, nil
	})
	if err != nil {
		t.Fatalf("ReconcileInFlight failed: %v", err)
	}
	if !seenLive || !seenDeadline || len(events) != 1 {
		t.Fatalf("expected detached bounded context and 1 reconciled event: live=%v deadline=%v len=%d", seenLive, seenDeadline, len(events))
	}
}

func TestSettleRejectsWrongTrialAndFlagsZeroUsageOrModelMismatch(t *testing.T) {
	spec := budgetTrialSpec()
	if _, err := budget.Settle(spec, []budget.UsageEvent{
		{TrialKey: "other-trial", RequestID: "r1", Stage: budget.StageAgent, InputTokens: 10},
	}); err == nil {
		t.Fatalf("expected error for mismatched trial_key")
	}

	sEmpty, err := budget.Settle(spec, nil)
	if err != nil {
		t.Fatalf("Settle empty failed: %v", err)
	}
	if sEmpty.UsageComplete {
		t.Fatalf("zero agent usage events must not be treated as complete usage")
	}

	sMismatch, err := budget.Settle(spec, []budget.UsageEvent{
		{TrialKey: spec.TrialKey, RequestID: "r1", Stage: budget.StageAgent, ModelID: "wrong-model", InputTokens: 10},
	})
	if err != nil {
		t.Fatalf("Settle model mismatch failed: %v", err)
	}
	if !sMismatch.ModelMismatch || !budget.ShouldStopNextRequest(spec, sMismatch, 0) {
		t.Fatalf("expected ModelMismatch=true and soft-stop triggered, got %+v", sMismatch)
	}
}

func TestSettleReviewRedCardCounterexamples(t *testing.T) {
	spec := budgetTrialSpec()

	// 1. Empty ModelID on StageAgent must flag ModelMismatch / incomplete usage.
	sNoModel, err := budget.Settle(spec, []budget.UsageEvent{
		{TrialKey: spec.TrialKey, RequestID: "r1", Stage: budget.StageAgent, ModelID: "", InputTokens: 100},
	})
	if err != nil {
		t.Fatalf("Settle failed: %v", err)
	}
	if !sNoModel.ModelMismatch || sNoModel.UsageComplete {
		t.Fatalf("empty ModelID must flag ModelMismatch and incomplete usage, got %+v", sNoModel)
	}

	// 2. Backfill changing Stage must be rejected as conflict.
	if _, err := budget.Settle(spec, []budget.UsageEvent{
		{TrialKey: spec.TrialKey, RequestID: "r1", Stage: budget.StageAgent, ModelID: spec.Model.ModelID, MissingUsage: true},
		{TrialKey: spec.TrialKey, RequestID: "r1", Stage: budget.StagePrep, Backfill: true, PhaseCostNanoUSD: 0},
	}); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("expected conflict error on stage hijack backfill, got %v", err)
	}

	// 3. Token sum overflow must fail cleanly instead of wrapping negative.
	if _, err := budget.Settle(spec, []budget.UsageEvent{
		{TrialKey: spec.TrialKey, RequestID: "r1", Stage: budget.StageAgent, ModelID: spec.Model.ModelID, InputTokens: math.MaxInt64/2 + 10},
		{TrialKey: spec.TrialKey, RequestID: "r2", Stage: budget.StageAgent, ModelID: spec.Model.ModelID, InputTokens: math.MaxInt64/2 + 10},
	}); err == nil || !strings.Contains(err.Error(), "overflow") {
		t.Fatalf("expected overflow error on int64 token sum wrap, got %v", err)
	}

	// 4. TimeoutSeconds > MaxInt64/1000 must fail Settle with overflow.
	overSpec := budgetTrialSpec()
	overSpec.Budget.TimeoutSeconds = math.MaxInt64/1000 + 1
	if _, err := budget.Settle(overSpec, nil); err == nil || !strings.Contains(err.Error(), "overflow") {
		t.Fatalf("expected overflow error on excessive TimeoutSeconds, got %v", err)
	}

	// 5. Large TimeoutSeconds (> MaxInt64/1e9, <= MaxInt64/1000) must not wrap time.Duration negative in ShouldStopNextRequest.
	longSpec := budgetTrialSpec()
	longSpec.Budget.TimeoutSeconds = math.MaxInt64/int64(time.Second) + 100
	sLong, err := budget.Settle(longSpec, []budget.UsageEvent{
		{TrialKey: longSpec.TrialKey, RequestID: "r1", Stage: budget.StageAgent, ModelID: longSpec.Model.ModelID, InputTokens: 10, DurationMS: 100},
	})
	if err != nil {
		t.Fatalf("Settle longSpec failed: %v", err)
	}
	if budget.ShouldStopNextRequest(longSpec, sLong, time.Second) {
		t.Fatalf("large TimeoutSeconds wrapped time.Duration negative and falsely triggered soft-stop")
	}
}
