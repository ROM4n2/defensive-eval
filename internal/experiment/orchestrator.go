package experiment

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"dfs-eval/internal/budget"
	"dfs-eval/internal/manifest"
	"dfs-eval/internal/preflight"
	"dfs-eval/internal/report"
	"dfs-eval/internal/runner"
	"dfs-eval/internal/verdict"
)

var (
	// ErrPreflightRequired is returned when a live M6 admission receipt is missing, rejected, or mismatched.
	ErrPreflightRequired = errors.New("live preflight admission required")
	// ErrExecutorUnconfigured is returned when `dfs-eval run` is invoked without an authorized live trial backend.
	ErrExecutorUnconfigured = errors.New("trial backend not configured; paid execution requires explicit authorization")
	// ErrMeteringProbeFailed is returned when the M7 pre-experiment metering probe detects drift, leak, or accounting failure.
	ErrMeteringProbeFailed = errors.New("metering probe failed; halting before trial execution")
)

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`sk-(?:ant-|proj-|live-|test-)?[A-Za-z0-9_-]{8,}`),
	regexp.MustCompile(`ghp_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`AIza[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
	regexp.MustCompile(`Bearer\s+[A-Za-z0-9._-]{12,}`),
	regexp.MustCompile(`(?i)(?:API_KEY|SECRET_KEY|ACCESS_TOKEN|MAGPIE_API_KEY)\s*[:=]\s*(?:"(?:\\.|[^"\\\r\n])+"|'(?:\\.|[^'\\\r\n])+'|[^\s"']+)`),
}

// MeteringProbeResult captures the minimal authorized metering check before executing real trials.
type MeteringProbeResult struct {
	ObservedModelID  string              `json:"observed_model_id"`
	KeyIsolated      bool                `json:"key_isolated"`
	SecretLeaked     bool                `json:"secret_leaked"`
	UsageEvents      []budget.UsageEvent `json:"usage_events"`
	CancelReconciled bool                `json:"cancel_reconciled"`
	ProbeDigest      string              `json:"probe_digest"`
}

// TrialExecution carries the M2 executor, M3 usage events, and M4 verifier evidence for one trial attempt.
type TrialExecution struct {
	Executor          runner.ProcessExecutor
	UsageEvents       []budget.UsageEvent
	Evidence          verdict.Evidence
	CandidateSummary  string
	DurationMS        int64
	RetryableInfraErr bool
}

// TrialBackend abstracts live Harbor/Pi trial execution and independent verification.
type TrialBackend interface {
	RunMeteringProbe(ctx context.Context, spec manifest.TrialSpec, key EphemeralKey) (MeteringProbeResult, error)
	ExecuteTrial(ctx context.Context, spec manifest.TrialSpec, attempt int, key EphemeralKey) (TrialExecution, error)
}

// UnconfiguredBackend is the fail-closed default that prevents accidental paid model runs.
type UnconfiguredBackend struct{}

func (UnconfiguredBackend) RunMeteringProbe(_ context.Context, _ manifest.TrialSpec, _ EphemeralKey) (MeteringProbeResult, error) {
	return MeteringProbeResult{}, ErrExecutorUnconfigured
}

func (UnconfiguredBackend) ExecuteTrial(_ context.Context, _ manifest.TrialSpec, _ int, _ EphemeralKey) (TrialExecution, error) {
	return TrialExecution{}, ErrExecutorUnconfigured
}

// Options configures an experiment run.
type Options struct {
	OutDir          string
	MaxInfraRetries int
	CleanupTimeout  time.Duration
	KeyIssuer       GatewayKeyIssuer
}

// RunSummary reconciles planned, executed, valid, infra-error, and missing trial counts with the M5 paired report.
type RunSummary struct {
	SchemaVersion     string        `json:"schema_version"`
	ExperimentDigest  string        `json:"experiment_digest"`
	EnvironmentDigest string        `json:"environment_digest"`
	PlannedCount      int           `json:"planned_count"`
	ExecutedCount     int           `json:"executed_count"`
	SkippedResumed    int           `json:"skipped_resumed"`
	ValidCount        int           `json:"valid_count"`
	InfraErrorCount   int           `json:"infra_error_count"`
	MissingCount      int           `json:"missing_count"`
	TotalAttempts     int           `json:"total_attempts"`
	MeteringVerified  bool          `json:"metering_verified"`
	Report            report.Report `json:"report"`
}

// VerifyAdmission ensures a live M6 preflight report binds cleanly to the compiled manifest.
func VerifyAdmission(_ manifest.Manifest, trials []manifest.TrialSpec, admission preflight.Report) error {
	if len(trials) == 0 {
		return fmt.Errorf("%w: compiled trials empty", ErrPreflightRequired)
	}
	if !admission.Admitted {
		return fmt.Errorf("%w: preflight report admitted=false", ErrPreflightRequired)
	}
	if admission.EvidenceSource != preflight.EvidenceLive {
		return fmt.Errorf("%w: preflight evidence_source=%q (must be live)", ErrPreflightRequired, admission.EvidenceSource)
	}
	if admission.ExperimentDigest != trials[0].ExperimentDigest {
		return fmt.Errorf("%w: experiment_digest mismatch (preflight=%q, manifest=%q)", ErrPreflightRequired, admission.ExperimentDigest, trials[0].ExperimentDigest)
	}
	envDigest := strings.TrimSpace(admission.EnvironmentDigest)
	if !strings.HasPrefix(envDigest, "sha256:") || len(strings.TrimPrefix(envDigest, "sha256:")) == 0 {
		return fmt.Errorf("%w: missing or empty environment_digest", ErrPreflightRequired)
	}
	if len(admission.FailureReasons) > 0 {
		return fmt.Errorf("%w: contradictory preflight report carries failure_reasons", ErrPreflightRequired)
	}
	for _, chk := range admission.Checks {
		if chk.Status != preflight.CheckPass {
			return fmt.Errorf("%w: contradictory preflight report has failing check %q", ErrPreflightRequired, chk.Name)
		}
	}
	return nil
}

// VerifyMeteringProbe validates model identity, key isolation, complete non-zero usage settlement, and cancellation reconciliation.
func VerifyMeteringProbe(spec manifest.TrialSpec, probe MeteringProbeResult) error {
	var reasons []string
	if probe.ObservedModelID != spec.Model.ModelID {
		reasons = append(reasons, fmt.Sprintf("model drift: expected %q, observed %q", spec.Model.ModelID, probe.ObservedModelID))
	}
	if !probe.KeyIsolated {
		reasons = append(reasons, "ephemeral key isolation not verified")
	}
	if probe.SecretLeaked {
		reasons = append(reasons, "ephemeral key secret leaked")
	}
	if !probe.CancelReconciled {
		reasons = append(reasons, "cancellation usage reconciliation not verified")
	}
	if strings.TrimSpace(probe.ProbeDigest) == "" {
		reasons = append(reasons, "missing metering probe digest")
	}
	if len(probe.UsageEvents) == 0 {
		reasons = append(reasons, "metering probe produced zero usage events")
	} else {
		set, err := budget.Settle(spec, probe.UsageEvents)
		if err != nil {
			reasons = append(reasons, "usage settlement error: "+err.Error())
		} else {
			if !set.UsageComplete {
				reasons = append(reasons, "metering usage incomplete")
			}
			if set.ModelMismatch {
				reasons = append(reasons, "metering usage reported model drift")
			}
			if set.InputTokens+set.OutputTokens+set.CacheReadTokens+set.CacheWriteTokens <= 0 {
				reasons = append(reasons, "metering probe recorded zero total tokens")
			}
		}
	}
	if len(reasons) > 0 {
		return fmt.Errorf("%w: %s", ErrMeteringProbeFailed, strings.Join(reasons, "; "))
	}
	return nil
}

// Run executes an admitted experiment serially with idempotent persistence, metering gate, and M5 report generation.
func Run(ctx context.Context, m manifest.Manifest, admission preflight.Report, backend TrialBackend, opts Options) (RunSummary, error) {
	trials, err := manifest.Compile(m)
	if err != nil {
		return RunSummary{}, err
	}
	if err := VerifyAdmission(m, trials, admission); err != nil {
		return RunSummary{}, err
	}
	if live, ok := backend.(*HarborLiveBackend); ok {
		backend, err = live.admit(m, admission)
		if err != nil {
			return RunSummary{}, err
		}
	}
	if backend == nil {
		return RunSummary{}, ErrExecutorUnconfigured
	}
	if _, isUnconfigured := backend.(UnconfiguredBackend); isUnconfigured {
		return RunSummary{}, ErrExecutorUnconfigured
	}
	if _, isUnconfiguredPtr := backend.(*UnconfiguredBackend); isUnconfiguredPtr {
		return RunSummary{}, ErrExecutorUnconfigured
	}
	if strings.TrimSpace(opts.OutDir) == "" {
		return RunSummary{}, errors.New("experiment out_dir is required")
	}
	if opts.MaxInfraRetries < 0 {
		return RunSummary{}, fmt.Errorf("max_infra_retries must be >= 0, got %d", opts.MaxInfraRetries)
	}
	cleanupTimeout := opts.CleanupTimeout
	if cleanupTimeout <= 0 {
		cleanupTimeout = 15 * time.Second
	}

	// Sort defensively by SequenceIndex to guarantee deterministic serial order.
	ordered := append([]manifest.TrialSpec(nil), trials...)
	slices.SortFunc(ordered, func(a, b manifest.TrialSpec) int {
		return a.SequenceIndex - b.SequenceIndex
	})

	if err := os.MkdirAll(opts.OutDir, 0o755); err != nil {
		return RunSummary{}, fmt.Errorf("create out_dir: %w", err)
	}
	if err := ensureOrVerifyTrialsFile(opts.OutDir, ordered); err != nil {
		return RunSummary{}, err
	}

	existingVerdicts, err := loadExistingVerdicts(opts.OutDir, ordered[0].ExperimentDigest)
	if err != nil {
		return RunSummary{}, err
	}

	remaining := 0
	for _, tr := range ordered {
		if _, done := existingVerdicts[tr.TrialKey]; !done {
			remaining++
		}
	}

	meteringVerified := remaining == 0
	if remaining > 0 {
		probeSpec := ordered[0]
		var probeKey EphemeralKey
		if opts.KeyIssuer != nil {
			probeKey, err = opts.KeyIssuer.Issue(ctx, KeyRequest{
				TrialKey:       "metering-probe-" + probeSpec.ExperimentDigest,
				ModelID:        probeSpec.Model.ModelID,
				TTLSeconds:     max(int64(60), probeSpec.Budget.TimeoutSeconds),
				MaxCostNanoUSD: probeSpec.Budget.MaxCostNanoUSD,
			})
			if err != nil {
				return RunSummary{}, fmt.Errorf("%w: issue metering key: %s", ErrMeteringProbeFailed, scrubText(err.Error(), ""))
			}
		}
		probeRes, probeErr := backend.RunMeteringProbe(ctx, probeSpec, probeKey)
		if probeErr != nil {
			return RunSummary{}, fmt.Errorf("%w: %s", ErrMeteringProbeFailed, scrubText(probeErr.Error(), probeKey.Secret))
		}
		if err := VerifyMeteringProbe(probeSpec, probeRes); err != nil {
			return RunSummary{}, fmt.Errorf("%w: %s", ErrMeteringProbeFailed, scrubText(err.Error(), probeKey.Secret))
		}
		meteringVerified = true
	}

	summary := RunSummary{
		SchemaVersion:     "v1",
		ExperimentDigest:  ordered[0].ExperimentDigest,
		EnvironmentDigest: admission.EnvironmentDigest,
		PlannedCount:      len(ordered),
		MeteringVerified:  meteringVerified,
	}

	for _, spec := range ordered {
		if _, done := existingVerdicts[spec.TrialKey]; done {
			summary.SkippedResumed++
			continue
		}
		if ctx.Err() != nil {
			return summary, ctx.Err()
		}

		maxAttempts := 1 + opts.MaxInfraRetries
		var finalVerdict verdict.Verdict
		var finalCandidate report.CandidateArtifact
		hasCandidate := false
		var accumulatedInfraCostNanoUSD int64

		for attempt := 1; attempt <= maxAttempts; attempt++ {
			if ctx.Err() != nil {
				return summary, ctx.Err()
			}
			// Reset candidate per attempt so a failed attempt's candidate can NEVER leak into a subsequent attempt.
			hasCandidate = false
			finalCandidate = report.CandidateArtifact{}
			summary.TotalAttempts++

			if live, ok := backend.(*HarborLiveBackend); ok {
				if _, err := live.verified(spec.TaskID); err != nil {
					return summary, err
				}
			}
			var trialKey EphemeralKey
			if opts.KeyIssuer != nil {
				issued, keyErr := opts.KeyIssuer.Issue(ctx, KeyRequest{
					TrialKey:       spec.TrialKey,
					ModelID:        spec.Model.ModelID,
					TTLSeconds:     max(int64(60), spec.Budget.TimeoutSeconds+60),
					MaxCostNanoUSD: spec.Budget.MaxCostNanoUSD,
				})
				if keyErr != nil {
					cleanErr := scrubText(keyErr.Error(), "")
					rec := infraErrorRecord(spec, attempt, "issue ephemeral key failed: "+cleanErr)
					set := safeSettle(spec, nil)
					ev := verdict.Evidence{
						TrialKey:            spec.TrialKey,
						TaskID:              spec.TaskID,
						Group:               spec.Group,
						Attempt:             attempt,
						ExperimentDigest:    spec.ExperimentDigest,
						VerifierInfraError:  true,
						VerifierInfraReason: cleanErr,
					}
					finalVerdict = verdict.Decide(spec, rec, set, ev)
					scrubAll("", &rec, &set, &ev, &finalVerdict, nil)
					if err := persistAttempt(opts.OutDir, rec, set, ev); err != nil {
						return summary, err
					}
					if ctx.Err() != nil || !isRetryableKeyError(keyErr) || attempt == maxAttempts {
						break
					}
					continue
				}
				trialKey = issued
			}

			execOut, execErr := backend.ExecuteTrial(ctx, spec, attempt, trialKey)
			var rec runner.RunRecord
			var set budget.Settlement
			ev := execOut.Evidence
			if execErr != nil {
				cleanExecErr := scrubText(execErr.Error(), trialKey.Secret)
				rec = infraErrorRecord(spec, attempt, "backend execute failed: "+cleanExecErr)
				set = safeSettle(spec, execOut.UsageEvents)
				if !ev.VerifierInfraError {
					ev.VerifierInfraError = true
					ev.VerifierInfraReason = cleanExecErr
				}
			} else {
				if execOut.Executor == nil {
					rec = infraErrorRecord(spec, attempt, "nil process executor from trial backend")
				} else {
					r := &runner.Runner{
						Executor:       execOut.Executor,
						CleanupTimeout: cleanupTimeout,
						Attempt:        attempt,
					}
					rec, _ = r.Run(ctx, spec)
					if execOut.DurationMS > 0 {
						rec.DurationMS = execOut.DurationMS
					}
				}
				var setErr error
				set, setErr = budget.Settle(spec, execOut.UsageEvents)
				if setErr != nil {
					cleanSetErr := scrubText(setErr.Error(), trialKey.Secret)
					rec.Outcome = runner.OutcomeInfraError
					rec.RawReason = "budget settle error: " + cleanSetErr
					set = budget.Settlement{
						TrialKey:            spec.TrialKey,
						MissingUsageReasons: []string{cleanSetErr},
					}
				}
			}

			finalVerdict = verdict.Decide(spec, rec, set, ev)
			candSummary := execOut.CandidateSummary
			scrubAll(trialKey.Secret, &rec, &set, &ev, &finalVerdict, &candSummary)

			if err := persistAttempt(opts.OutDir, rec, set, ev); err != nil {
				return summary, err
			}

			if rec.CandidateDigest != "" {
				finalCandidate = report.CandidateArtifact{
					TrialKey:        spec.TrialKey,
					TaskID:          spec.TaskID,
					Group:           spec.Group,
					CandidateDigest: rec.CandidateDigest,
					PatchOrSummary:  candSummary,
				}
				hasCandidate = true
			}

			// ADR-0001:124: retry ONLY on pre-declared retryable INFRA_ERROR while context is live; never retry capability outcomes.
			willRetry := ctx.Err() == nil &&
				finalVerdict.Status == verdict.StatusInfraError &&
				execOut.RetryableInfraErr &&
				attempt < maxAttempts
			if willRetry {
				accumulatedInfraCostNanoUSD += set.AgentCostNanoUSD
				continue
			}
			break
		}
		// Include prior failed retry-attempt spend in the final trial verdict cost even if a later attempt broke early (ADR-0001:107, 124).
		finalVerdict.AgentCostNanoUSD += accumulatedInfraCostNanoUSD

		if err := appendJSONL(filepath.Join(opts.OutDir, "verdicts.jsonl"), finalVerdict); err != nil {
			return summary, err
		}
		if hasCandidate {
			if err := appendJSONL(filepath.Join(opts.OutDir, "candidates.jsonl"), finalCandidate); err != nil {
				return summary, err
			}
		}
		existingVerdicts[spec.TrialKey] = finalVerdict
		summary.ExecutedCount++
	}

	rep, err := report.GenerateExperimentDir(opts.OutDir)
	if err != nil {
		return summary, fmt.Errorf("generate paired report: %w", err)
	}
	summary.Report = rep
	for _, g := range []manifest.Group{manifest.GroupA, manifest.GroupB, manifest.GroupC} {
		gs := rep.Groups[g]
		summary.ValidCount += gs.ValidCount
		summary.InfraErrorCount += gs.InfraErrorCount
		summary.MissingCount += gs.MissingCount
	}
	return summary, nil
}

func safeSettle(spec manifest.TrialSpec, events []budget.UsageEvent) budget.Settlement {
	set, err := budget.Settle(spec, events)
	if err != nil {
		return budget.Settlement{
			TrialKey:            spec.TrialKey,
			MissingUsageReasons: []string{err.Error()},
		}
	}
	return set
}

func isRetryableKeyError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var pe *preflight.ProbeError
	if errors.As(err, &pe) {
		return pe.Class == preflight.ErrorClassRetryable
	}
	return false
}

func scrubText(s, exactSecret string) string {
	out := s
	if exactSecret != "" {
		out = strings.ReplaceAll(out, exactSecret, "[REDACTED_KEY]")
	}
	for _, re := range secretPatterns {
		out = re.ReplaceAllString(out, "[REDACTED_SECRET]")
	}
	return out
}

func scrubAll(secret string, rec *runner.RunRecord, set *budget.Settlement, ev *verdict.Evidence, v *verdict.Verdict, candSummary *string) {
	if rec != nil {
		rec.RawReason = scrubText(rec.RawReason, secret)
		rec.AttestationError = scrubText(rec.AttestationError, secret)
		rec.CleanupError = scrubText(rec.CleanupError, secret)
		for i := range rec.Events {
			rec.Events[i].Detail = scrubText(rec.Events[i].Detail, secret)
		}
	}
	if set != nil {
		for i := range set.MissingUsageReasons {
			set.MissingUsageReasons[i] = scrubText(set.MissingUsageReasons[i], secret)
		}
	}
	if ev != nil {
		ev.FailureSummary = scrubText(ev.FailureSummary, secret)
		ev.VerifierInfraReason = scrubText(ev.VerifierInfraReason, secret)
	}
	if v != nil {
		v.PrimaryReason = scrubText(v.PrimaryReason, secret)
		for i := range v.AccompanyingReasons {
			v.AccompanyingReasons[i] = scrubText(v.AccompanyingReasons[i], secret)
		}
	}
	if candSummary != nil {
		*candSummary = scrubText(*candSummary, secret)
	}
}

func infraErrorRecord(spec manifest.TrialSpec, attempt int, reason string) runner.RunRecord {
	return runner.RunRecord{
		TrialKey:         spec.TrialKey,
		Attempt:          attempt,
		ExperimentDigest: spec.ExperimentDigest,
		TaskDigest:       spec.TaskDigest,
		TaskID:           spec.TaskID,
		Group:            spec.Group,
		Repeat:           spec.Repeat,
		Outcome:          runner.OutcomeInfraError,
		TerminalRecorded: true,
		RawReason:        reason,
	}
}

func ensureOrVerifyTrialsFile(outDir string, trials []manifest.TrialSpec) error {
	p := filepath.Join(outDir, "trials.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read trials.json: %w", err)
		}
		b, mErr := json.MarshalIndent(trials, "", "  ")
		if mErr != nil {
			return mErr
		}
		return os.WriteFile(p, append(b, '\n'), 0o600)
	}
	var existing []manifest.TrialSpec
	if err := json.Unmarshal(raw, &existing); err != nil {
		return fmt.Errorf("parse existing trials.json: %w", err)
	}
	if len(existing) != len(trials) {
		return fmt.Errorf("existing trials.json has %d trials, manifest compiles to %d", len(existing), len(trials))
	}
	for i := range trials {
		if existing[i].ExperimentDigest != trials[i].ExperimentDigest || existing[i].TrialKey != trials[i].TrialKey {
			return fmt.Errorf("existing trials.json mismatch at index %d (cannot mix experiments in one out_dir)", i)
		}
	}
	return nil
}

func loadExistingVerdicts(outDir, expectedExpDigest string) (map[string]verdict.Verdict, error) {
	p := filepath.Join(outDir, "verdicts.jsonl")
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]verdict.Verdict{}, nil
		}
		return nil, fmt.Errorf("read verdicts.jsonl: %w", err)
	}
	var list []verdict.Verdict
	reader := bufio.NewReader(bytes.NewReader(raw))
	for {
		line, rErr := reader.ReadString('\n')
		if rErr != nil && !errors.Is(rErr, io.EOF) {
			return nil, fmt.Errorf("read verdicts.jsonl: %w", rErr)
		}
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			var v verdict.Verdict
			if uErr := json.Unmarshal([]byte(trimmed), &v); uErr != nil {
				return nil, fmt.Errorf("parse verdicts.jsonl: %w", uErr)
			}
			if v.ExperimentDigest != expectedExpDigest {
				return nil, fmt.Errorf("existing verdict %q belongs to experiment %q, expected %q", v.TrialKey, v.ExperimentDigest, expectedExpDigest)
			}
			list = append(list, v)
		}
		if errors.Is(rErr, io.EOF) {
			break
		}
	}
	return report.ImportVerdicts(nil, list)
}

func persistAttempt(outDir string, rec runner.RunRecord, set budget.Settlement, ev verdict.Evidence) error {
	if err := appendJSONL(filepath.Join(outDir, "records.jsonl"), rec); err != nil {
		return err
	}
	if err := appendJSONL(filepath.Join(outDir, "settlements.jsonl"), set); err != nil {
		return err
	}
	return appendJSONL(filepath.Join(outDir, "evidence.jsonl"), ev)
}

func appendJSONL(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		return err
	}
	return f.Sync()
}
