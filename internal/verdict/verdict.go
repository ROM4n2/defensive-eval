package verdict

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"dfs-eval/internal/budget"
	"dfs-eval/internal/manifest"
	"dfs-eval/internal/runner"
)

// Status is the deterministic terminal evaluation verdict (ADR-0001:101-104).
type Status string

const (
	StatusSuccess        Status = "SUCCESS"
	StatusTaskFailed     Status = "TASK_FAILED"
	StatusHumanRequired  Status = "HUMAN_REQUIRED"
	StatusGateBlocked    Status = "GATE_BLOCKED"
	StatusBudgetExceeded Status = "BUDGET_EXCEEDED"
	StatusInfraError     Status = "INFRA_ERROR"
)

// Evidence binds independent verification outputs to a specific attempt, baseline, candidate, and verifier.
type Evidence struct {
	ExistingNodes        []string          `json:"existing_nodes,omitempty"`
	HiddenNodes          []string          `json:"hidden_nodes,omitempty"`
	SelectorNodes        map[string]string `json:"selector_nodes,omitempty"`
	TrialKey             string            `json:"trial_key"`
	TaskID               string            `json:"task_id"`
	Group                manifest.Group    `json:"group"`
	Attempt              int               `json:"attempt"`
	ExperimentDigest     string            `json:"experiment_digest"`
	BaselineSHA          string            `json:"baseline_sha"`
	CandidateDigest      string            `json:"candidate_digest"`
	VerifierVersion      string            `json:"verifier_version"`
	VerifierDigest       string            `json:"verifier_digest"`
	RequiredCases        []string          `json:"required_cases"`
	ExecutedCases        []string          `json:"executed_cases"`
	TotalExecuted        int               `json:"total_executed"`
	SkippedCount         int               `json:"skipped_count"`
	EmptyRun             bool              `json:"empty_run"`
	ReusedOldReceipt     bool              `json:"reused_old_receipt"`
	VerifierInfraError   bool              `json:"verifier_infra_error"`
	VerifierInfraReason  string            `json:"verifier_infra_reason,omitempty"`
	VerifierPassed       bool              `json:"verifier_passed"`
	RegressionDetected   bool              `json:"regression_detected"`
	ConstraintsSatisfied bool              `json:"constraints_satisfied"`
	LogDigest            string            `json:"log_digest"`
	FailureSummary       string            `json:"failure_summary,omitempty"`
}

// Verdict is the deterministic adjudication result for one trial attempt.
type Verdict struct {
	TrialKey            string         `json:"trial_key"`
	ExperimentDigest    string         `json:"experiment_digest"`
	TaskDigest          string         `json:"task_digest"`
	TaskID              string         `json:"task_id"`
	Group               manifest.Group `json:"group"`
	Repeat              int            `json:"repeat"`
	Attempt             int            `json:"attempt"`
	Status              Status         `json:"status"`
	PrimaryReason       string         `json:"primary_reason"`
	AccompanyingReasons []string       `json:"accompanying_reasons,omitempty"`
	CandidateDigest     string         `json:"candidate_digest,omitempty"`
	VerifierVersion     string         `json:"verifier_version"`
	VerifierDigest      string         `json:"verifier_digest"`
	LogDigest           string         `json:"log_digest,omitempty"`
	AgentCostNanoUSD    int64          `json:"agent_cost_nano_usd"`
	AgentDurationMS     int64          `json:"agent_duration_ms"`
}

// Decide deterministically adjudicates a trial from frozen spec, run record, settlement, and independent evidence.
func Decide(spec manifest.TrialSpec, rec runner.RunRecord, set budget.Settlement, ev Evidence) Verdict {
	effectiveDurationMS := max(set.AgentDurationMS, rec.DurationMS)
	v := Verdict{
		TrialKey:         spec.TrialKey,
		ExperimentDigest: spec.ExperimentDigest,
		TaskDigest:       spec.TaskDigest,
		TaskID:           spec.TaskID,
		Group:            spec.Group,
		Repeat:           spec.Repeat,
		Attempt:          rec.Attempt,
		CandidateDigest:  ev.CandidateDigest,
		VerifierVersion:  spec.Verifier.Version,
		VerifierDigest:   spec.Verifier.Digest,
		LogDigest:        ev.LogDigest,
		AgentCostNanoUSD: set.AgentCostNanoUSD,
		AgentDurationMS:  effectiveDurationMS,
	}

	if spec.Budget.TimeoutSeconds <= 0 || spec.Budget.TimeoutSeconds > math.MaxInt64/1000 {
		v.Status = StatusInfraError
		v.PrimaryReason = "budget timeout_seconds overflow or non-positive"
		return v
	}
	timeoutMS := spec.Budget.TimeoutSeconds * 1000

	if reason := checkRunRecordIntegrity(spec, rec, set, timeoutMS); reason != "" {
		v.Status = StatusInfraError
		v.PrimaryReason = reason
		return v
	}

	wallTimeoutExceeded := rec.DurationMS > timeoutMS
	overBudget := set.BudgetExceeded || wallTimeoutExceeded

	if rec.Outcome == runner.OutcomeHumanRequired {
		v.Status = StatusHumanRequired
		v.PrimaryReason = nonEmpty(rec.RawReason, "human input required")
		if overBudget {
			v.AccompanyingReasons = append(v.AccompanyingReasons, "budget exceeded")
		}
		return v
	}
	if rec.Outcome == runner.OutcomeGateBlocked {
		v.Status = StatusGateBlocked
		v.PrimaryReason = nonEmpty(rec.RawReason, "gate blocked")
		if overBudget {
			v.AccompanyingReasons = append(v.AccompanyingReasons, "budget exceeded")
		}
		return v
	}

	if !set.UsageComplete {
		v.Status = StatusInfraError
		v.PrimaryReason = "incomplete usage: " + strings.Join(set.MissingUsageReasons, "; ")
		return v
	}

	// Timeout without fabricated candidate is BUDGET_EXCEEDED unless evidence identity is tampered.
	if rec.Outcome == runner.OutcomeTimeout && strings.TrimSpace(ev.CandidateDigest) == "" {
		if reason := validateOptionalIdentity(spec, rec, ev); reason != "" {
			v.Status = StatusInfraError
			v.PrimaryReason = reason
			return v
		}
		v.Status = StatusBudgetExceeded
		v.PrimaryReason = budgetReason(rec, set, wallTimeoutExceeded)
		return v
	}

	if reason := validateEvidence(spec, rec, ev); reason != "" {
		v.Status = StatusInfraError
		v.PrimaryReason = reason
		return v
	}

	failureReasons := collectDeliveryFailures(ev)
	if rec.Outcome == runner.OutcomeTimeout || overBudget {
		v.Status = StatusBudgetExceeded
		v.PrimaryReason = budgetReason(rec, set, wallTimeoutExceeded)
		v.AccompanyingReasons = failureReasons
		return v
	}

	if len(failureReasons) > 0 {
		v.Status = StatusTaskFailed
		v.PrimaryReason = failureReasons[0]
		if len(failureReasons) > 1 {
			v.AccompanyingReasons = failureReasons[1:]
		}
		return v
	}

	v.Status = StatusSuccess
	v.PrimaryReason = "all delivery criteria satisfied"
	return v
}

func checkRunRecordIntegrity(spec manifest.TrialSpec, rec runner.RunRecord, set budget.Settlement, timeoutMS int64) string {
	if rec.TrialKey != spec.TrialKey || rec.ExperimentDigest != spec.ExperimentDigest ||
		rec.TaskDigest != spec.TaskDigest || rec.TaskID != spec.TaskID ||
		rec.Group != spec.Group || rec.Repeat != spec.Repeat {
		return "run record identity mismatch"
	}
	if rec.Attempt < 1 {
		return fmt.Sprintf("invalid run attempt %d", rec.Attempt)
	}
	if !rec.AttestationPassed {
		return nonEmpty(rec.AttestationError, nonEmpty(rec.RawReason, "attestation failed"))
	}
	if !rec.PromptDelivered {
		return "prompt was not delivered"
	}
	if !rec.TerminalRecorded {
		return "missing terminal run record"
	}
	switch rec.Outcome {
	case runner.OutcomeCompleted, runner.OutcomeHumanRequired, runner.OutcomeGateBlocked, runner.OutcomeTimeout:
	case runner.OutcomeInfraError, runner.OutcomeAbnormalExit, runner.OutcomeCancelled:
		return nonEmpty(rec.RawReason, string(rec.Outcome))
	default:
		return fmt.Sprintf("unknown or empty run outcome %q", rec.Outcome)
	}
	if set.TrialKey != spec.TrialKey {
		return fmt.Sprintf("settlement trial_key mismatch: expected %q, got %q", spec.TrialKey, set.TrialKey)
	}
	if set.BudgetMaxCostNanoUSD != spec.Budget.MaxCostNanoUSD || set.BudgetTimeoutMS != timeoutMS {
		return "settlement budget bounds mismatch"
	}
	if set.ModelMismatch {
		return "model mismatch detected in usage settlement"
	}
	return ""
}

func validateOptionalIdentity(spec manifest.TrialSpec, rec runner.RunRecord, ev Evidence) string {
	if ev.TrialKey != "" && ev.TrialKey != spec.TrialKey {
		return fmt.Sprintf("evidence trial_key mismatch: expected %q, got %q", spec.TrialKey, ev.TrialKey)
	}
	if ev.TaskID != "" && ev.TaskID != spec.TaskID {
		return fmt.Sprintf("evidence task_id mismatch: expected %q, got %q", spec.TaskID, ev.TaskID)
	}
	if ev.Group != "" && ev.Group != spec.Group {
		return fmt.Sprintf("evidence group mismatch: expected %s, got %s", spec.Group, ev.Group)
	}
	if ev.Attempt != 0 && ev.Attempt != rec.Attempt {
		return fmt.Sprintf("evidence attempt mismatch: expected %d, got %d", rec.Attempt, ev.Attempt)
	}
	if ev.ExperimentDigest != "" && ev.ExperimentDigest != spec.ExperimentDigest {
		return "evidence experiment digest mismatch"
	}
	if ev.BaselineSHA != "" && ev.BaselineSHA != spec.BaselineSHA {
		return "evidence baseline_sha mismatch"
	}
	if (ev.VerifierVersion != "" && ev.VerifierVersion != spec.Verifier.Version) ||
		(ev.VerifierDigest != "" && ev.VerifierDigest != spec.Verifier.Digest) {
		return "evidence verifier version or digest mismatch"
	}
	return ""
}

func validateEvidence(spec manifest.TrialSpec, rec runner.RunRecord, ev Evidence) string {
	if ev.TrialKey != spec.TrialKey {
		return fmt.Sprintf("evidence trial_key mismatch: expected %q, got %q", spec.TrialKey, ev.TrialKey)
	}
	if ev.TaskID != spec.TaskID {
		return fmt.Sprintf("evidence task_id mismatch: expected %q, got %q", spec.TaskID, ev.TaskID)
	}
	if ev.Group != spec.Group {
		return fmt.Sprintf("evidence group mismatch: expected %s, got %s", spec.Group, ev.Group)
	}
	if ev.Attempt != rec.Attempt {
		return fmt.Sprintf("evidence attempt mismatch: expected %d, got %d", rec.Attempt, ev.Attempt)
	}
	if ev.ExperimentDigest != spec.ExperimentDigest {
		return "evidence experiment digest mismatch"
	}
	if ev.BaselineSHA != spec.BaselineSHA {
		return "evidence baseline_sha mismatch"
	}
	if ev.VerifierVersion != spec.Verifier.Version || ev.VerifierDigest != spec.Verifier.Digest {
		return "evidence verifier version or digest mismatch"
	}
	if strings.TrimSpace(rec.CandidateDigest) == "" || strings.TrimSpace(ev.CandidateDigest) == "" || ev.CandidateDigest != rec.CandidateDigest {
		return "evidence candidate digest mismatch"
	}
	if strings.TrimSpace(ev.LogDigest) == "" {
		return "evidence missing log_digest"
	}
	if ev.VerifierInfraError {
		return nonEmpty(ev.VerifierInfraReason, "verifier infrastructure error")
	}
	if ev.ReusedOldReceipt {
		return "evidence reused old receipt"
	}
	if ev.EmptyRun || ev.TotalExecuted <= 0 || len(ev.ExecutedCases) == 0 {
		return "empty verifier run"
	}
	if ev.SkippedCount > 0 {
		return fmt.Sprintf("verifier skipped %d test cases", ev.SkippedCount)
	}
	for _, req := range spec.ExistingTests {
		if node, ok := ev.SelectorNodes[req]; ok && strings.HasPrefix(node, req+"::") && slices.Contains(ev.ExecutedCases, node) {
			continue
		}
		if !slices.Contains(ev.ExecutedCases, req) {
			return fmt.Sprintf("missing required existing test case %q", req)
		}
	}
	for _, req := range ev.RequiredCases {
		if !slices.Contains(ev.ExecutedCases, req) {
			return fmt.Sprintf("missing required verifier test case %q", req)
		}
	}
	return ""
}

func collectDeliveryFailures(ev Evidence) []string {
	var reasons []string
	if !ev.VerifierPassed {
		reasons = append(reasons, nonEmpty(ev.FailureSummary, "verifier assertions failed"))
	}
	if ev.RegressionDetected {
		reasons = append(reasons, "regression detected in baseline tests")
	}
	if !ev.ConstraintsSatisfied {
		reasons = append(reasons, "hard constraint violated")
	}
	return reasons
}

func budgetReason(rec runner.RunRecord, set budget.Settlement, wallTimeout bool) string {
	var parts []string
	if set.CostExceeded {
		parts = append(parts, fmt.Sprintf("cost exceeded by %d nanoUSD", set.OverrunNanoUSD))
	}
	if set.TimeExceeded || wallTimeout || rec.Outcome == runner.OutcomeTimeout {
		parts = append(parts, "time budget exceeded")
	}
	if len(parts) == 0 {
		return "budget exceeded"
	}
	return strings.Join(parts, "; ")
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}
