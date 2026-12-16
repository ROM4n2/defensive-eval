package verdict_test

import (
	"strings"
	"testing"

	"dfs-eval/internal/budget"
	"dfs-eval/internal/manifest"
	"dfs-eval/internal/runner"
	"dfs-eval/internal/verdict"
)

func baseFixtures() (manifest.TrialSpec, runner.RunRecord, budget.Settlement, verdict.Evidence) {
	spec := manifest.TrialSpec{
		ExperimentDigest: "sha256:exp1",
		TaskDigest:       "sha256:task1",
		TaskID:           "t1",
		Group:            manifest.GroupB,
		Repeat:           1,
		TrialKey:         "sha256:trial1",
		BaselineSHA:      "base-sha-1",
		ExistingTests:    []string{"TestA", "TestB"},
		Budget:           manifest.Budget{TimeoutSeconds: 60, MaxCostNanoUSD: 1_000_000},
		Verifier:         manifest.VerifierSpec{Version: "v1.0", Digest: "sha256:ver1"},
	}
	rec := runner.RunRecord{
		TrialKey:          spec.TrialKey,
		Attempt:           1,
		ExperimentDigest:  spec.ExperimentDigest,
		TaskDigest:        spec.TaskDigest,
		TaskID:            spec.TaskID,
		Group:             spec.Group,
		Repeat:            spec.Repeat,
		AttestationPassed: true,
		PromptDelivered:   true,
		Outcome:           runner.OutcomeCompleted,
		TerminalRecorded:  true,
		CandidateDigest:   "sha256:cand1",
	}
	set := budget.Settlement{
		TrialKey:             spec.TrialKey,
		UniqueRequests:       2,
		AgentCostNanoUSD:     500_000,
		BudgetMaxCostNanoUSD: spec.Budget.MaxCostNanoUSD,
		AgentDurationMS:      10_000,
		BudgetTimeoutMS:      60_000,
		UsageComplete:        true,
	}
	ev := verdict.Evidence{
		TrialKey:             spec.TrialKey,
		TaskID:               spec.TaskID,
		Group:                spec.Group,
		Attempt:              1,
		ExperimentDigest:     spec.ExperimentDigest,
		BaselineSHA:          spec.BaselineSHA,
		CandidateDigest:      "sha256:cand1",
		VerifierVersion:      spec.Verifier.Version,
		VerifierDigest:       spec.Verifier.Digest,
		RequiredCases:        []string{"TestA", "TestB"},
		ExecutedCases:        []string{"TestA", "TestB"},
		TotalExecuted:        2,
		SkippedCount:         0,
		VerifierPassed:       true,
		RegressionDetected:   false,
		ConstraintsSatisfied: true,
		LogDigest:            "sha256:log1",
	}
	return spec, rec, set, ev
}

func TestDecideSixTerminalOutcomes(t *testing.T) {
	// 1. SUCCESS
	spec, rec, set, ev := baseFixtures()
	v := verdict.Decide(spec, rec, set, ev)
	if v.Status != verdict.StatusSuccess {
		t.Fatalf("expected SUCCESS, got %+v", v)
	}

	// 2. TASK_FAILED (assertion failure, NOT infra error)
	spec, rec, set, ev = baseFixtures()
	ev.VerifierPassed = false
	ev.FailureSummary = "expected 42, got 0"
	v = verdict.Decide(spec, rec, set, ev)
	if v.Status != verdict.StatusTaskFailed || !strings.Contains(v.PrimaryReason, "expected 42") {
		t.Fatalf("expected TASK_FAILED with failure summary, got %+v", v)
	}

	// 3. HUMAN_REQUIRED (no candidate fabricated, must NOT become INFRA_ERROR)
	spec, rec, set, _ = baseFixtures()
	rec.Outcome = runner.OutcomeHumanRequired
	rec.RawReason = "needs human approval to delete prod table"
	rec.CandidateDigest = ""
	v = verdict.Decide(spec, rec, set, verdict.Evidence{})
	if v.Status != verdict.StatusHumanRequired || !strings.Contains(v.PrimaryReason, "approval") {
		t.Fatalf("expected HUMAN_REQUIRED without fabricated candidate, got %+v", v)
	}

	// 4. GATE_BLOCKED (normal gate stop without candidate, must NOT become INFRA_ERROR)
	spec, rec, set, _ = baseFixtures()
	rec.Outcome = runner.OutcomeGateBlocked
	rec.RawReason = "[BLOCK] stop gate reached max blocks"
	rec.CandidateDigest = ""
	v = verdict.Decide(spec, rec, set, verdict.Evidence{})
	if v.Status != verdict.StatusGateBlocked || !strings.Contains(v.PrimaryReason, "stop gate") {
		t.Fatalf("expected GATE_BLOCKED without fabricated candidate, got %+v", v)
	}

	// 5. BUDGET_EXCEEDED (even when tests passed!)
	spec, rec, set, ev = baseFixtures()
	set.BudgetExceeded = true
	set.CostExceeded = true
	set.OverrunNanoUSD = 50
	v = verdict.Decide(spec, rec, set, ev)
	if v.Status != verdict.StatusBudgetExceeded {
		t.Fatalf("expected BUDGET_EXCEEDED even when verifier passed, got %+v", v)
	}

	// 6. INFRA_ERROR (attestation failed)
	spec, rec, set, ev = baseFixtures()
	rec.AttestationPassed = false
	rec.Outcome = runner.OutcomeInfraError
	rec.RawReason = "model drift"
	v = verdict.Decide(spec, rec, set, ev)
	if v.Status != verdict.StatusInfraError {
		t.Fatalf("expected INFRA_ERROR, got %+v", v)
	}
}

func TestDecideIntegrityAndAntiFakePassGuards(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*manifest.TrialSpec, *runner.RunRecord, *budget.Settlement, *verdict.Evidence)
		wantSub string
	}{
		{
			name: "wrong group in evidence",
			mutate: func(s *manifest.TrialSpec, r *runner.RunRecord, st *budget.Settlement, e *verdict.Evidence) {
				e.Group = manifest.GroupC
			},
			wantSub: "group",
		},
		{
			name: "stale verifier version",
			mutate: func(s *manifest.TrialSpec, r *runner.RunRecord, st *budget.Settlement, e *verdict.Evidence) {
				e.VerifierVersion = "v0.9"
			},
			wantSub: "verifier",
		},
		{
			name: "candidate digest mismatch",
			mutate: func(s *manifest.TrialSpec, r *runner.RunRecord, st *budget.Settlement, e *verdict.Evidence) {
				e.CandidateDigest = "sha256:tampered"
			},
			wantSub: "candidate",
		},
		{
			name: "empty run",
			mutate: func(s *manifest.TrialSpec, r *runner.RunRecord, st *budget.Settlement, e *verdict.Evidence) {
				e.EmptyRun = true
				e.TotalExecuted = 0
				e.ExecutedCases = nil
			},
			wantSub: "empty",
		},
		{
			name: "skipped target case",
			mutate: func(s *manifest.TrialSpec, r *runner.RunRecord, st *budget.Settlement, e *verdict.Evidence) {
				e.SkippedCount = 1
			},
			wantSub: "skip",
		},
		{
			name: "missing required existing test",
			mutate: func(s *manifest.TrialSpec, r *runner.RunRecord, st *budget.Settlement, e *verdict.Evidence) {
				e.ExecutedCases = []string{"TestA"}
			},
			wantSub: "required",
		},
		{
			name: "reused old receipt",
			mutate: func(s *manifest.TrialSpec, r *runner.RunRecord, st *budget.Settlement, e *verdict.Evidence) {
				e.ReusedOldReceipt = true
			},
			wantSub: "old receipt",
		},
		{
			name: "verifier infra crash differs from assertion failure",
			mutate: func(s *manifest.TrialSpec, r *runner.RunRecord, st *budget.Settlement, e *verdict.Evidence) {
				e.VerifierPassed = false
				e.VerifierInfraError = true
				e.VerifierInfraReason = "docker pull failed"
			},
			wantSub: "docker pull",
		},
		{
			name: "missing usage cannot pass",
			mutate: func(s *manifest.TrialSpec, r *runner.RunRecord, st *budget.Settlement, e *verdict.Evidence) {
				st.UsageComplete = false
			},
			wantSub: "usage",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, rec, set, ev := baseFixtures()
			tc.mutate(&spec, &rec, &set, &ev)
			v := verdict.Decide(spec, rec, set, ev)
			if v.Status != verdict.StatusInfraError {
				t.Fatalf("%s: expected INFRA_ERROR, got %+v", tc.name, v)
			}
			if !strings.Contains(strings.ToLower(v.PrimaryReason), tc.wantSub) {
				t.Fatalf("%s: expected reason containing %q, got %q", tc.name, tc.wantSub, v.PrimaryReason)
			}
		})
	}
}

func TestDecidePreservesAccompanyingReasons(t *testing.T) {
	spec, rec, set, ev := baseFixtures()
	set.BudgetExceeded = true
	set.CostExceeded = true
	set.OverrunNanoUSD = 123
	ev.VerifierPassed = false
	ev.RegressionDetected = true
	ev.ConstraintsSatisfied = false
	ev.FailureSummary = "TestB failed"

	v := verdict.Decide(spec, rec, set, ev)
	if v.Status != verdict.StatusBudgetExceeded {
		t.Fatalf("expected BUDGET_EXCEEDED, got %+v", v)
	}
	joined := strings.Join(v.AccompanyingReasons, "; ")
	if !strings.Contains(joined, "TestB failed") || !strings.Contains(joined, "regression") || !strings.Contains(joined, "constraint") {
		t.Fatalf("expected accompanying reasons preserved, got %v", v.AccompanyingReasons)
	}
}

func TestDecideReviewRedCardCounterexamples(t *testing.T) {
	// 1. Cross-trial settlement spoof must be INFRA_ERROR.
	spec, rec, set, ev := baseFixtures()
	set.TrialKey = "other-trial"
	if got := verdict.Decide(spec, rec, set, ev); got.Status != verdict.StatusInfraError || !strings.Contains(got.PrimaryReason, "settlement") {
		t.Fatalf("expected INFRA_ERROR on cross-trial settlement, got %+v", got)
	}

	// 2. Settlement budget mismatch must be INFRA_ERROR.
	spec, rec, set, ev = baseFixtures()
	set.BudgetMaxCostNanoUSD = 999999999
	if got := verdict.Decide(spec, rec, set, ev); got.Status != verdict.StatusInfraError || !strings.Contains(got.PrimaryReason, "budget") {
		t.Fatalf("expected INFRA_ERROR on settlement budget mismatch, got %+v", got)
	}

	// 3. Undelivered prompt must be INFRA_ERROR.
	spec, rec, set, ev = baseFixtures()
	rec.PromptDelivered = false
	if got := verdict.Decide(spec, rec, set, ev); got.Status != verdict.StatusInfraError || !strings.Contains(got.PrimaryReason, "prompt") {
		t.Fatalf("expected INFRA_ERROR on undelivered prompt, got %+v", got)
	}

	// 4. Empty Outcome must be INFRA_ERROR.
	spec, rec, set, ev = baseFixtures()
	rec.Outcome = ""
	if got := verdict.Decide(spec, rec, set, ev); got.Status != verdict.StatusInfraError {
		t.Fatalf("expected INFRA_ERROR on empty outcome, got %+v", got)
	}

	// 5. Empty runner CandidateDigest or empty Evidence LogDigest or mismatched TaskID must be INFRA_ERROR.
	spec, rec, set, ev = baseFixtures()
	rec.CandidateDigest = ""
	if got := verdict.Decide(spec, rec, set, ev); got.Status != verdict.StatusInfraError || !strings.Contains(got.PrimaryReason, "candidate") {
		t.Fatalf("expected INFRA_ERROR on empty runner candidate digest, got %+v", got)
	}
	spec, rec, set, ev = baseFixtures()
	ev.LogDigest = ""
	if got := verdict.Decide(spec, rec, set, ev); got.Status != verdict.StatusInfraError || !strings.Contains(got.PrimaryReason, "log_digest") {
		t.Fatalf("expected INFRA_ERROR on empty log_digest, got %+v", got)
	}
	spec, rec, set, ev = baseFixtures()
	ev.TaskID = "wrong-task"
	if got := verdict.Decide(spec, rec, set, ev); got.Status != verdict.StatusInfraError || !strings.Contains(got.PrimaryReason, "task_id") {
		t.Fatalf("expected INFRA_ERROR on task_id mismatch, got %+v", got)
	}

	// 6. Timeout with populated Evidence identity but empty CandidateDigest must be BUDGET_EXCEEDED, not INFRA_ERROR.
	spec, rec, set, _ = baseFixtures()
	rec.Outcome = runner.OutcomeTimeout
	rec.CandidateDigest = ""
	evTimeout := verdict.Evidence{
		TrialKey:         spec.TrialKey,
		TaskID:           spec.TaskID,
		Group:            spec.Group,
		Attempt:          rec.Attempt,
		ExperimentDigest: spec.ExperimentDigest,
		BaselineSHA:      spec.BaselineSHA,
		VerifierVersion:  spec.Verifier.Version,
		VerifierDigest:   spec.Verifier.Digest,
		CandidateDigest:  "",
	}
	if got := verdict.Decide(spec, rec, set, evTimeout); got.Status != verdict.StatusBudgetExceeded {
		t.Fatalf("expected BUDGET_EXCEEDED on timeout without candidate, got %+v", got)
	}

	// 7. Wall-clock rec.DurationMS exceeding budget must fail as BUDGET_EXCEEDED even if API ev.DurationMS was small.
	spec, rec, set, ev = baseFixtures()
	rec.DurationMS = 120_000 // 120s > 60s budget
	set.AgentDurationMS = 5_000
	if got := verdict.Decide(spec, rec, set, ev); got.Status != verdict.StatusBudgetExceeded || got.AgentDurationMS != 120_000 {
		t.Fatalf("expected BUDGET_EXCEEDED on wall-clock timeout, got %+v", got)
	}
}

func TestDecideIdentityAndTimeoutOverflowEdgeBranches(t *testing.T) {
	// 1. TaskID mismatch in RunRecord.
	spec, rec, set, ev := baseFixtures()
	rec.TaskID = "other-task"
	if got := verdict.Decide(spec, rec, set, ev); got.Status != verdict.StatusInfraError || !strings.Contains(got.PrimaryReason, "identity") {
		t.Fatalf("expected INFRA_ERROR on RunRecord TaskID mismatch, got %+v", got)
	}

	// 2. Repeat mismatch in RunRecord.
	spec, rec, set, ev = baseFixtures()
	rec.Repeat = 2
	if got := verdict.Decide(spec, rec, set, ev); got.Status != verdict.StatusInfraError || !strings.Contains(got.PrimaryReason, "identity") {
		t.Fatalf("expected INFRA_ERROR on RunRecord Repeat mismatch, got %+v", got)
	}

	// 3. Invalid Attempt < 1 in RunRecord.
	spec, rec, set, ev = baseFixtures()
	rec.Attempt = 0
	ev.Attempt = 0
	if got := verdict.Decide(spec, rec, set, ev); got.Status != verdict.StatusInfraError || !strings.Contains(got.PrimaryReason, "attempt") {
		t.Fatalf("expected INFRA_ERROR on Attempt < 1, got %+v", got)
	}

	// 4. TimeoutSeconds > MaxInt64/1000 must report overflow (never wrap negative into bounds mismatch).
	spec, rec, set, ev = baseFixtures()
	spec.Budget.TimeoutSeconds = (1<<63-1)/1000 + 1
	if got := verdict.Decide(spec, rec, set, ev); got.Status != verdict.StatusInfraError || !strings.Contains(got.PrimaryReason, "overflow") {
		t.Fatalf("expected INFRA_ERROR with overflow reason, got %+v", got)
	}
}
