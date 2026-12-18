package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dfs-eval/internal/budget"
	"dfs-eval/internal/manifest"
	"dfs-eval/internal/preflight"
	"dfs-eval/internal/runner"
	"dfs-eval/internal/verdict"
)

func formalTestManifest(t *testing.T) manifest.Manifest {
	t.Helper()
	specs := []struct {
		id  string
		src manifest.TaskSource
		cat manifest.TaskCategory
		ent string
	}{
		{"own-local-1", manifest.SourceOwned, manifest.CategoryLocalFix, "dfs-debug"},
		{"own-cross-1", manifest.SourceOwned, manifest.CategoryCrossFileFix, "dfs-plan"},
		{"own-compat-1", manifest.SourceOwned, manifest.CategoryCompat, "dfs-plan"},
		{"own-bound-1", manifest.SourceOwned, manifest.CategoryBoundary, "dfs-debug"},
		{"ext-local-1", manifest.SourceExternal, manifest.CategoryLocalFix, "dfs-debug"},
		{"ext-cross-1", manifest.SourceExternal, manifest.CategoryCrossFileFix, "dfs-plan"},
		{"ext-compat-1", manifest.SourceExternal, manifest.CategoryCompat, "dfs-plan"},
		{"ext-bound-1", manifest.SourceExternal, manifest.CategoryBoundary, "dfs-debug"},
	}
	tasks := make([]manifest.TaskSpec, 0, len(specs))
	for i, s := range specs {
		tasks = append(tasks, manifest.TaskSpec{
			ID:                 s.id,
			Source:             s.src,
			Category:           s.cat,
			BaselineSHA:        fmt.Sprintf("sha-base-%d", i+1),
			PromptDigest:       fmt.Sprintf("sha256:prompt-%d", i+1),
			ExistingTests:      []string{fmt.Sprintf("TestTask%d", i+1)},
			HiddenVerifierHash: fmt.Sprintf("sha256:hidden-%d", i+1),
			HardConstraints:    []string{"no-unapproved-network"},
			ReferenceFixDigest: fmt.Sprintf("sha256:ref-%d", i+1),
			CEntry:             s.ent,
		})
	}
	return manifest.Manifest{
		SchemaVersion: "v1",
		Mode:          manifest.ModeFormal,
		Seed:          20261217,
		Repeats:       1,
		Model: manifest.ModelSpec{
			Provider:        "anthropic",
			ModelID:         "claude-sonnet-4-6",
			ReasoningEffort: "high",
			PiVersion:       "1.10.0",
			HarborVersion:   "0.28.0",
		},
		Environment: manifest.EnvironmentSpec{
			BaseImageDigest:    "sha256:base-img",
			InstructionsDigest: "sha256:instr",
			Tools:              []string{"bash", "read", "edit"},
			Permissions:        []string{"workspace-write"},
		},
		DFSSnapshot: manifest.DFSSnapshot{
			SkillsVersion: "4.1.0",
			SkillsDigest:  "sha256:skills",
			CLIVersion:    "4.3.0",
			CLIDigest:     "sha256:cli",
			HooksDigest:   "sha256:hooks",
		},
		Budget: manifest.Budget{
			TimeoutSeconds: 600,
			MaxCostNanoUSD: 2_000_000_000,
		},
		PriceTable: manifest.PriceTable{
			Version:                "2026-12-17",
			Currency:               "USD",
			InputPer1MNanoUSD:      3_000_000_000,
			OutputPer1MNanoUSD:     15_000_000_000,
			CacheReadPer1MNanoUSD:  300_000_000,
			CacheWritePer1MNanoUSD: 3_750_000_000,
		},
		Verifier: manifest.VerifierSpec{
			Version: "v1",
			Digest:  "sha256:verifier-v1",
		},
		Tasks: tasks,
	}
}

func admittedReportFor(t *testing.T, m manifest.Manifest) preflight.Report {
	t.Helper()
	trials, err := manifest.Compile(m)
	if err != nil {
		t.Fatalf("compile manifest: %v", err)
	}
	return preflight.Report{
		SchemaVersion:     "v1",
		ExperimentDigest:  trials[0].ExperimentDigest,
		EnvironmentDigest: "sha256:live-env-digest-01",
		Admitted:          true,
		EvidenceSource:    preflight.EvidenceLive,
		VerifiedAt:        time.Date(2026, 12, 17, 1, 0, 0, 0, time.UTC),
	}
}

type fakeCmdRunner struct {
	fn func(ctx context.Context, name string, args ...string) (preflight.CommandResult, error)
}

func (f *fakeCmdRunner) Run(ctx context.Context, _ string, _ []string, name string, args ...string) (preflight.CommandResult, error) {
	return f.fn(ctx, name, args...)
}

type simExecutor struct {
	obs runner.Observation
	res runner.ProcessResult
}

type simHandle struct{ res runner.ProcessResult }

func (h *simHandle) Wait(_ context.Context) (runner.ProcessResult, error) { return h.res, nil }
func (h *simHandle) Cleanup(_ context.Context) error                      { return nil }

func (e *simExecutor) Probe(_ context.Context, _ manifest.TrialSpec) (runner.Observation, error) {
	return e.obs, nil
}
func (e *simExecutor) Start(_ context.Context, _ manifest.TrialSpec) (runner.ProcessHandle, error) {
	return &simHandle{res: e.res}, nil
}

type fakeKeyIssuer struct {
	issued []KeyRequest
}

func (f *fakeKeyIssuer) Issue(_ context.Context, req KeyRequest) (EphemeralKey, error) {
	f.issued = append(f.issued, req)
	return EphemeralKey{
		KeyID:   fmt.Sprintf("key-%d", len(f.issued)),
		Secret:  fmt.Sprintf("sk-ant-ephemeral-%d-secretvalue", len(f.issued)),
		ModelID: req.ModelID,
	}, nil
}

type fakeBackend struct {
	meteringFn func(ctx context.Context, spec manifest.TrialSpec, key EphemeralKey) (MeteringProbeResult, error)
	trialFn    func(ctx context.Context, spec manifest.TrialSpec, attempt int, key EphemeralKey) (TrialExecution, error)
	order      []string
	attempts   map[string]int
}

func (b *fakeBackend) RunMeteringProbe(ctx context.Context, spec manifest.TrialSpec, key EphemeralKey) (MeteringProbeResult, error) {
	if b.meteringFn != nil {
		return b.meteringFn(ctx, spec, key)
	}
	return MeteringProbeResult{
		ObservedModelID:  spec.Model.ModelID,
		KeyIsolated:      true,
		SecretLeaked:     false,
		CancelReconciled: true,
		ProbeDigest:      "sha256:metering-ok",
		UsageEvents: []budget.UsageEvent{{
			TrialKey:     spec.TrialKey,
			RequestID:    "meter-1",
			Stage:        budget.StageAgent,
			ModelID:      spec.Model.ModelID,
			InputTokens:  10,
			OutputTokens: 5,
			DurationMS:   50,
		}},
	}, nil
}

func (b *fakeBackend) ExecuteTrial(ctx context.Context, spec manifest.TrialSpec, attempt int, key EphemeralKey) (TrialExecution, error) {
	if b.attempts == nil {
		b.attempts = make(map[string]int)
	}
	b.order = append(b.order, spec.TrialKey)
	b.attempts[spec.TrialKey] = attempt
	if b.trialFn != nil {
		return b.trialFn(ctx, spec, attempt, key)
	}
	cand := fmt.Sprintf("sha256:cand-%s-%d", spec.TrialKey[:8], attempt)
	passed := spec.Group != manifest.GroupA
	obs := runner.DefaultObservation(spec)
	if spec.Group == manifest.GroupC && spec.EntrySkill != "" {
		obs.SkillsLoaded = append(obs.SkillsLoaded, spec.EntrySkill)
	}
	return TrialExecution{
		Executor: &simExecutor{
			obs: obs,
			res: runner.ProcessResult{
				Outcome:         runner.OutcomeCompleted,
				CandidateDigest: cand,
			},
		},
		UsageEvents: []budget.UsageEvent{{
			TrialKey:     spec.TrialKey,
			RequestID:    fmt.Sprintf("req-%s-%d", spec.TrialKey[:8], attempt),
			Stage:        budget.StageAgent,
			ModelID:      spec.Model.ModelID,
			InputTokens:  1000,
			OutputTokens: 200,
			DurationMS:   400,
		}},
		Evidence: verdict.Evidence{
			TrialKey:             spec.TrialKey,
			TaskID:               spec.TaskID,
			Group:                spec.Group,
			Attempt:              attempt,
			ExperimentDigest:     spec.ExperimentDigest,
			BaselineSHA:          spec.BaselineSHA,
			CandidateDigest:      cand,
			VerifierVersion:      spec.Verifier.Version,
			VerifierDigest:       spec.Verifier.Digest,
			RequiredCases:        append([]string(nil), spec.ExistingTests...),
			ExecutedCases:        append([]string(nil), spec.ExistingTests...),
			TotalExecuted:        len(spec.ExistingTests),
			VerifierPassed:       passed,
			ConstraintsSatisfied: true,
			LogDigest:            fmt.Sprintf("sha256:log-%s-%d", spec.TrialKey[:8], attempt),
		},
		CandidateSummary: fmt.Sprintf("patch for %s", spec.TaskID),
	}, nil
}

func TestMagpieKeyIssuerFormattingAndParsing(t *testing.T) {
	var gotArgs []string
	issuer := NewMagpieKeyIssuer("magpie", &fakeCmdRunner{
		fn: func(_ context.Context, name string, args ...string) (preflight.CommandResult, error) {
			if name != "magpie" {
				t.Fatalf("unexpected binary %q", name)
			}
			gotArgs = append([]string(nil), args...)
			return preflight.CommandResult{
				Stdout: `{"id":"gk-123","key":"sk-magpie-ephemeral-secret","expires_at":"2026-12-17T02:00:00Z"}`,
			}, nil
		},
	})

	key, err := issuer.Issue(context.Background(), KeyRequest{
		TrialKey:       "trial-1",
		ModelID:        "claude-sonnet-4-6",
		TTLSeconds:     900,
		MaxCostNanoUSD: 2_500_000_000,
		Accounts:       []string{"work"},
	})
	if err != nil {
		t.Fatalf("Issue failed: %v", err)
	}
	if key.KeyID != "gk-123" || key.Secret != "sk-magpie-ephemeral-secret" {
		t.Fatalf("unexpected key: %+v", key)
	}
	joined := strings.Join(gotArgs, " ")
	for _, want := range []string{"gateway-key issue", "--ttl 15m", "--models claude-sonnet-4-6", "--cost 2.5", "--accounts work", "--json"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("magpie args %q missing %q", joined, want)
		}
	}
}

func TestExperimentAdmissionAndMeteringFailClosed(t *testing.T) {
	m := formalTestManifest(t)
	admitted := admittedReportFor(t, m)

	// 1. Unadmitted preflight report must be rejected.
	unadmitted := admitted
	unadmitted.Admitted = false
	if _, err := Run(context.Background(), m, unadmitted, &fakeBackend{}, Options{OutDir: t.TempDir()}); !errors.Is(err, ErrPreflightRequired) {
		t.Fatalf("expected ErrPreflightRequired for unadmitted report, got %v", err)
	}

	// 2. Simulated preflight report must be rejected.
	simAdmission := admitted
	simAdmission.EvidenceSource = preflight.EvidenceSimulated
	if _, err := Run(context.Background(), m, simAdmission, &fakeBackend{}, Options{OutDir: t.TempDir()}); !errors.Is(err, ErrPreflightRequired) {
		t.Fatalf("expected ErrPreflightRequired for simulated admission, got %v", err)
	}

	// 3. Default UnconfiguredBackend must fail closed without invoking paid models.
	if _, err := Run(context.Background(), m, admitted, UnconfiguredBackend{}, Options{OutDir: t.TempDir()}); !errors.Is(err, ErrExecutorUnconfigured) {
		t.Fatalf("expected ErrExecutorUnconfigured, got %v", err)
	}

	// 4. Metering probe model drift must halt immediately before executing any trial.
	backendDrift := &fakeBackend{
		meteringFn: func(_ context.Context, spec manifest.TrialSpec, _ EphemeralKey) (MeteringProbeResult, error) {
			return MeteringProbeResult{
				ObservedModelID:  "wrong-model-swapped",
				KeyIsolated:      true,
				CancelReconciled: true,
				ProbeDigest:      "sha256:m",
				UsageEvents: []budget.UsageEvent{{
					TrialKey: spec.TrialKey, RequestID: "m1", Stage: budget.StageAgent, ModelID: "wrong-model-swapped", InputTokens: 1,
				}},
			}, nil
		},
	}
	if _, err := Run(context.Background(), m, admitted, backendDrift, Options{OutDir: t.TempDir()}); !errors.Is(err, ErrMeteringProbeFailed) {
		t.Fatalf("expected ErrMeteringProbeFailed on model drift, got %v", err)
	}
	if len(backendDrift.order) != 0 {
		t.Fatalf("expected 0 trials executed after failed metering probe, got %d", len(backendDrift.order))
	}
}

func TestExperimentFormal24TrialsSerialResumeAndNoCapabilityRetry(t *testing.T) {
	m := formalTestManifest(t)
	trials, err := manifest.Compile(m)
	if err != nil {
		t.Fatalf("compile manifest: %v", err)
	}
	admitted := admittedReportFor(t, m)
	outDir := t.TempDir()
	issuer := &fakeKeyIssuer{}
	backend := &fakeBackend{}

	// First run: execute all 24 formal trials serially in SequenceIndex order.
	summary, err := Run(context.Background(), m, admitted, backend, Options{
		OutDir:          outDir,
		MaxInfraRetries: 1,
		KeyIssuer:       issuer,
	})
	if err != nil {
		t.Fatalf("experiment.Run failed: %v", err)
	}
	if summary.PlannedCount != 24 || summary.ExecutedCount != 24 || summary.ValidCount != 24 ||
		summary.InfraErrorCount != 0 || summary.MissingCount != 0 || !summary.MeteringVerified {
		t.Fatalf("unexpected formal 24-trial summary: %+v", summary)
	}
	// Verify strict SequenceIndex execution order.
	for i, tr := range trials {
		if backend.order[i] != tr.TrialKey {
			t.Fatalf("trial %d executed out of order: got %s want %s", i, backend.order[i], tr.TrialKey)
		}
		// Group A failed capability (TASK_FAILED) and MUST NOT be retried even when MaxInfraRetries=1.
		if backend.attempts[tr.TrialKey] != 1 {
			t.Fatalf("trial %s (%s) must have 1 attempt (no capability retry), got %d", tr.TaskID, tr.Group, backend.attempts[tr.TrialKey])
		}
	}
	// Verify report artifacts and zero secret leakage in persisted files.
	for _, fn := range []string{"trials.json", "verdicts.jsonl", "records.jsonl", "settlements.jsonl", "evidence.jsonl", "report.md", "blind_pack.jsonl", "summary.json"} {
		data, rErr := os.ReadFile(filepath.Join(outDir, fn))
		if rErr != nil {
			t.Fatalf("missing persisted artifact %s: %v", fn, rErr)
		}
		if strings.Contains(string(data), "secretvalue") {
			t.Fatalf("ephemeral key secret leaked into %s", fn)
		}
	}

	// Second run on same directory: idempotent resume skips all 24 already-completed trials.
	backend2 := &fakeBackend{}
	resumed, err := Run(context.Background(), m, admitted, backend2, Options{
		OutDir: outDir,
	})
	if err != nil {
		t.Fatalf("idempotent resume failed: %v", err)
	}
	if resumed.SkippedResumed != 24 || resumed.ExecutedCount != 0 || len(backend2.order) != 0 {
		t.Fatalf("expected 24 skipped resumed trials and 0 re-executed, got %+v", resumed)
	}
}

func TestExperimentBoundedRetryOnlyOnRetryableInfraError(t *testing.T) {
	m := formalTestManifest(t)
	m.Mode = manifest.ModeSample
	m.Tasks = m.Tasks[:1]
	admitted := admittedReportFor(t, m)
	outDir := t.TempDir()

	retryBackend := &fakeBackend{}
	retryBackend.trialFn = func(ctx context.Context, spec manifest.TrialSpec, attempt int, key EphemeralKey) (TrialExecution, error) {
		if spec.Group == manifest.GroupB && attempt == 1 {
			// Retryable infra glitch on attempt 1 with actual spend -> should retry once, preserve attempt 1 record, and include spend in report totals.
			return TrialExecution{
				Executor: &simExecutor{
					obs: runner.DefaultObservation(spec),
					res: runner.ProcessResult{Outcome: runner.OutcomeInfraError, RawReason: "transient container daemon reset"},
				},
				UsageEvents: []budget.UsageEvent{{
					TrialKey: spec.TrialKey, RequestID: "r-infra-1", Stage: budget.StageAgent, ModelID: spec.Model.ModelID, InputTokens: 1000, DurationMS: 100,
				}},
				Evidence:          verdict.Evidence{TrialKey: spec.TrialKey, Attempt: attempt, VerifierInfraError: true, VerifierInfraReason: "transient daemon reset"},
				RetryableInfraErr: true,
			}, nil
		}
		// Succeed on attempt 2 (or non-GroupB).
		cand := fmt.Sprintf("sha256:cand-%s-%d", spec.TrialKey[:8], attempt)
		obs := runner.DefaultObservation(spec)
		return TrialExecution{
			Executor: &simExecutor{
				obs: obs,
				res: runner.ProcessResult{Outcome: runner.OutcomeCompleted, CandidateDigest: cand},
			},
			UsageEvents: []budget.UsageEvent{{
				TrialKey: spec.TrialKey, RequestID: fmt.Sprintf("r-%d", attempt), Stage: budget.StageAgent, ModelID: spec.Model.ModelID, InputTokens: 500, DurationMS: 100,
			}},
			Evidence: verdict.Evidence{
				TrialKey: spec.TrialKey, TaskID: spec.TaskID, Group: spec.Group, Attempt: attempt,
				ExperimentDigest: spec.ExperimentDigest, BaselineSHA: spec.BaselineSHA, CandidateDigest: cand,
				VerifierVersion: spec.Verifier.Version, VerifierDigest: spec.Verifier.Digest,
				RequiredCases: append([]string(nil), spec.ExistingTests...), ExecutedCases: append([]string(nil), spec.ExistingTests...),
				TotalExecuted: len(spec.ExistingTests), VerifierPassed: true, ConstraintsSatisfied: true,
				LogDigest: fmt.Sprintf("sha256:log-%d", attempt),
			},
		}, nil
	}

	summary, err := Run(context.Background(), m, admitted, retryBackend, Options{
		OutDir:          outDir,
		MaxInfraRetries: 1,
	})
	if err != nil {
		t.Fatalf("Run with retryable infra failure failed: %v", err)
	}
	if summary.TotalAttempts != 4 || summary.ValidCount != 3 || summary.InfraErrorCount != 0 {
		t.Fatalf("expected 4 total attempts (1 retry on Group B) and 3 valid verdicts, got %+v", summary)
	}
	// YC-2: Group B total cost must include BOTH attempt 1 (1000 input tokens = 3_000_000 nanoUSD) and attempt 2 (500 input tokens = 1_500_000 nanoUSD) = 4_500_000 nanoUSD.
	if gotCost := summary.Report.Groups[manifest.GroupB].TotalAgentCostNanoUSD; gotCost != 4_500_000 {
		t.Fatalf("expected Group B total cost 4500000 (including failed retry attempt spend), got %d", gotCost)
	}
	// Verify records.jsonl preserved ALL 4 attempts (including failed attempt 1).
	recData, err := os.ReadFile(filepath.Join(outDir, "records.jsonl"))
	if err != nil {
		t.Fatalf("read records.jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(recData)), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 attempt records preserved in records.jsonl, got %d", len(lines))
	}
	foundInfraAttempt1 := false
	for _, ln := range lines {
		var r runner.RunRecord
		if err := json.Unmarshal([]byte(ln), &r); err != nil {
			t.Fatalf("unmarshal record: %v", err)
		}
		if r.Group == manifest.GroupB && r.Attempt == 1 && r.Outcome == runner.OutcomeInfraError {
			foundInfraAttempt1 = true
		}
	}
	if !foundInfraAttempt1 {
		t.Fatalf("expected failed attempt 1 INFRA_ERROR record for Group B in records.jsonl")
	}
}

type failingKeyIssuer struct {
	calls     int
	failAfter int
	err       error
}

func (f *failingKeyIssuer) Issue(_ context.Context, req KeyRequest) (EphemeralKey, error) {
	f.calls++
	if f.calls <= f.failAfter {
		return EphemeralKey{KeyID: "meter-key", Secret: "sk-ant-meter-ok", ModelID: req.ModelID}, nil
	}
	return EphemeralKey{}, f.err
}

func TestExperimentAuditRegressions(t *testing.T) {
	// YC-1: formatNanoUSDDecimal handles 0, positive, negative, and math.MinInt64 cleanly.
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{1, "0.000000001"},
		{2_500_000_000, "2.5"},
		{-500_000_000, "-0.5"},
		{-1_500_000_000, "-1.5"},
		{-5, "-0.000000005"},
		{math.MinInt64, "-9223372036.854775808"},
	}
	for _, tc := range cases {
		if got := formatNanoUSDDecimal(tc.in); got != tc.want {
			t.Fatalf("formatNanoUSDDecimal(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}

	m := formalTestManifest(t)
	m.Mode = manifest.ModeSample
	m.Tasks = m.Tasks[:1]
	admitted := admittedReportFor(t, m)

	// YC-4: Contradictory admission report (empty sha256 or failure_reasons) must fail closed.
	emptyDigest := admitted
	emptyDigest.EnvironmentDigest = "sha256:"
	if _, err := Run(context.Background(), m, emptyDigest, &fakeBackend{}, Options{OutDir: t.TempDir()}); !errors.Is(err, ErrPreflightRequired) {
		t.Fatalf("expected ErrPreflightRequired for empty sha256 digest, got %v", err)
	}
	withFailure := admitted
	withFailure.FailureReasons = []string{"contradiction"}
	if _, err := Run(context.Background(), m, withFailure, &fakeBackend{}, Options{OutDir: t.TempDir()}); !errors.Is(err, ErrPreflightRequired) {
		t.Fatalf("expected ErrPreflightRequired for contradictory failure_reasons, got %v", err)
	}

	// RC-4: Stale candidate from failed attempt 1 must NOT leak when attempt 2 finishes without candidate.
	outDirRC4 := t.TempDir()
	rc4Backend := &fakeBackend{}
	rc4Backend.trialFn = func(_ context.Context, spec manifest.TrialSpec, attempt int, _ EphemeralKey) (TrialExecution, error) {
		obs := runner.DefaultObservation(spec)
		if spec.Group == manifest.GroupB && attempt == 1 {
			return TrialExecution{
				Executor: &simExecutor{
					obs: obs,
					res: runner.ProcessResult{Outcome: runner.OutcomeCompleted, CandidateDigest: "sha256:stale-attempt-1"},
				},
				UsageEvents:       []budget.UsageEvent{{TrialKey: spec.TrialKey, RequestID: "rc4-1", Stage: budget.StageAgent, ModelID: spec.Model.ModelID, InputTokens: 10}},
				Evidence:          verdict.Evidence{TrialKey: spec.TrialKey, Attempt: 1, VerifierInfraError: true, VerifierInfraReason: "verifier crash"},
				CandidateSummary:  "stale patch from attempt 1",
				RetryableInfraErr: true,
			}, nil
		}
		if spec.Group == manifest.GroupB && attempt == 2 {
			return TrialExecution{
				Executor: &simExecutor{
					obs: obs,
					res: runner.ProcessResult{Outcome: runner.OutcomeGateBlocked, RawReason: "stop hook blocked"},
				},
				UsageEvents: []budget.UsageEvent{{TrialKey: spec.TrialKey, RequestID: "rc4-2", Stage: budget.StageAgent, ModelID: spec.Model.ModelID, InputTokens: 10}},
				Evidence:    verdict.Evidence{TrialKey: spec.TrialKey, Attempt: 2, ExperimentDigest: spec.ExperimentDigest, BaselineSHA: spec.BaselineSHA, VerifierVersion: spec.Verifier.Version, VerifierDigest: spec.Verifier.Digest},
			}, nil
		}
		cand := "sha256:ok-" + string(spec.Group)
		return TrialExecution{
			Executor:    &simExecutor{obs: obs, res: runner.ProcessResult{Outcome: runner.OutcomeCompleted, CandidateDigest: cand}},
			UsageEvents: []budget.UsageEvent{{TrialKey: spec.TrialKey, RequestID: "ok", Stage: budget.StageAgent, ModelID: spec.Model.ModelID, InputTokens: 10}},
			Evidence: verdict.Evidence{
				TrialKey: spec.TrialKey, TaskID: spec.TaskID, Group: spec.Group, Attempt: attempt,
				ExperimentDigest: spec.ExperimentDigest, BaselineSHA: spec.BaselineSHA, CandidateDigest: cand,
				VerifierVersion: spec.Verifier.Version, VerifierDigest: spec.Verifier.Digest,
				RequiredCases: append([]string(nil), spec.ExistingTests...), ExecutedCases: append([]string(nil), spec.ExistingTests...),
				TotalExecuted: len(spec.ExistingTests), VerifierPassed: true, ConstraintsSatisfied: true, LogDigest: "sha256:l",
			},
			CandidateSummary: "ok patch",
		}, nil
	}
	if _, err := Run(context.Background(), m, admitted, rc4Backend, Options{OutDir: outDirRC4, MaxInfraRetries: 1}); err != nil {
		t.Fatalf("RC-4 run failed: %v", err)
	}
	candBytes, err := os.ReadFile(filepath.Join(outDirRC4, "candidates.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(candBytes), "stale-attempt-1") {
		t.Fatalf("RC-4 regression: stale candidate from failed attempt 1 leaked into candidates.jsonl: %s", string(candBytes))
	}

	// RC-5: Permanent KeyIssuer error inside the trial retry loop must NOT retry even when MaxInfraRetries > 0.
	permIssuer := &failingKeyIssuer{failAfter: 1, err: errors.New("magpie binary missing")}
	permSummary, permErr := Run(context.Background(), m, admitted, &fakeBackend{}, Options{OutDir: t.TempDir(), MaxInfraRetries: 2, KeyIssuer: permIssuer})
	if permErr != nil {
		t.Fatalf("expected trial-level permanent key error to record INFRA_ERROR verdicts, got %v", permErr)
	}
	// 1 metering call + 3 trials (1 attempt each, zero retries on permanent key error) = 4 total calls, 3 total attempts.
	if permIssuer.calls != 4 || permSummary.TotalAttempts != 3 || permSummary.InfraErrorCount != 3 {
		t.Fatalf("expected 4 key calls and 3 single-attempt INFRA_ERROR trials (no retries), got calls=%d summary=%+v", permIssuer.calls, permSummary)
	}

	// RC-5: Cancelled context must NOT trigger attempt 2 even with RetryableInfraErr=true.
	ctx, cancel := context.WithCancel(context.Background())
	cancelAttempts := 0
	cancelBackend := &fakeBackend{}
	cancelBackend.trialFn = func(_ context.Context, spec manifest.TrialSpec, attempt int, _ EphemeralKey) (TrialExecution, error) {
		cancelAttempts++
		cancel()
		return TrialExecution{
			Executor: &simExecutor{
				obs: runner.DefaultObservation(spec),
				res: runner.ProcessResult{Outcome: runner.OutcomeCancelled, RawReason: "cancelled"},
			},
			RetryableInfraErr: true,
		}, nil
	}
	_, _ = Run(ctx, m, admitted, cancelBackend, Options{OutDir: t.TempDir(), MaxInfraRetries: 3})
	if cancelAttempts != 1 {
		t.Fatalf("RC-5 regression: cancelled context retried (%d attempts, want 1)", cancelAttempts)
	}

	// RC-6: Ephemeral secrets in metering error and RunRecord.Events/MissingUsageReasons must be scrubbed.
	issuerRC6 := &fakeKeyIssuer{}
	leakMeterBackend := &fakeBackend{
		meteringFn: func(_ context.Context, _ manifest.TrialSpec, key EphemeralKey) (MeteringProbeResult, error) {
			return MeteringProbeResult{}, fmt.Errorf("upstream rejected %s", key.Secret)
		},
	}
	_, meterErr := Run(context.Background(), m, admitted, leakMeterBackend, Options{OutDir: t.TempDir(), KeyIssuer: issuerRC6})
	if meterErr == nil || strings.Contains(meterErr.Error(), "secretvalue") {
		t.Fatalf("RC-6 regression: metering error leaked secret: %v", meterErr)
	}

	outDirRC6 := t.TempDir()
	issuerRC6b := &fakeKeyIssuer{}
	leakTrialBackend := &fakeBackend{}
	leakTrialBackend.trialFn = func(_ context.Context, spec manifest.TrialSpec, attempt int, key EphemeralKey) (TrialExecution, error) {
		obs := runner.DefaultObservation(spec)
		return TrialExecution{
			Executor: &simExecutor{
				obs: obs,
				res: runner.ProcessResult{
					Outcome:   runner.OutcomeCompleted,
					RawReason: "auth=" + key.Secret,
					Events:    []runner.RunEvent{{EventID: "ev1", Kind: "log", Detail: "bearer " + key.Secret}},
				},
			},
			UsageEvents: []budget.UsageEvent{{
				TrialKey: spec.TrialKey, RequestID: "req-" + key.Secret, Stage: budget.StageAgent, ModelID: spec.Model.ModelID, MissingUsage: true,
			}},
			Evidence: verdict.Evidence{TrialKey: spec.TrialKey, Attempt: attempt, ExperimentDigest: spec.ExperimentDigest, FailureSummary: "token=" + key.Secret},
		}, nil
	}
	if _, err := Run(context.Background(), m, admitted, leakTrialBackend, Options{OutDir: outDirRC6, KeyIssuer: issuerRC6b}); err != nil {
		t.Fatalf("RC-6 trial run failed: %v", err)
	}
	for _, fn := range []string{"records.jsonl", "settlements.jsonl", "evidence.jsonl", "verdicts.jsonl"} {
		data, err := os.ReadFile(filepath.Join(outDirRC6, fn))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "secretvalue") || strings.Contains(string(data), "sk-ant-ephemeral-") {
			t.Fatalf("RC-6 regression: secret leaked into %s: %s", fn, string(data))
		}
	}
}

func TestBuildLiveAgentScriptWritesValidTestsSection(t *testing.T) {
	script := buildLiveAgentScript("e30=")
	if strings.Contains(script, "[run]\\ncommand") {
		t.Fatalf("buildLiveAgentScript must not write legacy/invalid [run] section in .dfs.toml")
	}
	if !strings.Contains(script, "[tests]\\ncommand") {
		t.Fatalf("buildLiveAgentScript must write [tests] section in .dfs.toml")
	}
	if !strings.Contains(script, `\"$@\"`) && !strings.Contains(script, `"$@"`) {
		t.Fatalf("buildLiveAgentScript sh -c command must forward targeted path args via $@")
	}
	if !strings.Contains(script, `, "_"]`) {
		t.Fatalf("buildLiveAgentScript sh -c command must pass _ as $0 placeholder")
	}
	if !strings.Contains(script, `.strip()`) {
		t.Fatalf("buildLiveAgentScript must strip whitespace/newlines from existing_test before wrapping")
	}
	for _, want := range []string{
		"dfs-cli-daemon",
		"dfs_cli_source_visible",
		"as_node=True",
		"chown_tree_node",
		`"extra_groups"`,
		"O_NOFOLLOW",
		`["git", "status", "--porcelain", "--untracked-files=all"], cwd=repo, as_node=True`,
		`["git", "diff", "--no-ext-diff", "--no-textconv"], cwd=repo, as_node=True`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("buildLiveAgentScript missing isolation guard %q", want)
		}
	}
}

func TestHarborLiveBackendPropagatesDFSCLISourceVisibleLeak(t *testing.T) {
	m := formalTestManifest(t)
	trials, err := manifest.Compile(m)
	if err != nil {
		t.Fatal(err)
	}
	var spec manifest.TrialSpec
	for _, tr := range trials {
		if tr.Group == manifest.GroupB {
			spec = tr
			break
		}
	}

	execRes := fakeLiveTrial(t, spec, []byte("{\"verifier_passed\":true}"))
	obs, err := execRes.Executor.Probe(context.Background(), spec)
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}
	if !obs.ForeignStateLeak {
		t.Fatalf("expected ForeignStateLeak=true when trial agent reports dfs_cli_source_visible=true")
	}
}

func fakeLiveTrial(t *testing.T, spec manifest.TrialSpec, verRaw []byte) TrialExecution {
	tasksDir := t.TempDir()
	bundleDir := filepath.Join(tasksDir, spec.TaskID)
	repoDir := filepath.Join(bundleDir, "baseline_repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "a.py"), []byte("X = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tbJSON, _ := json.Marshal(TaskBundle{
		TaskID:          spec.TaskID,
		RepoDir:         "baseline_repo",
		Prompt:          "fix bug",
		ExistingTestCmd: "pytest -q",
		HiddenVerifySh:  "echo ok",
	})
	if err := os.WriteFile(filepath.Join(bundleDir, "task_bundle.json"), tbJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	dfsSrc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dfsSrc, "dfs_cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dfsSrc, "dfs_cli", "__init__.py"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	skillsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(skillsDir, "dfs-debug"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillsDir, "dfs-debug", "SKILL.md"), []byte("# ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	fake := &fakeCmdRunner{fn: func(_ context.Context, name string, args ...string) (preflight.CommandResult, error) {
		switch name {
		case "docker":
			return preflight.CommandResult{Stdout: "sha256:base-img\n"}, nil
		case "harbor":
			if len(args) > 0 && args[0] == "--version" {
				return preflight.CommandResult{Stdout: "0.28.0\n"}, nil
			}
			var trialsDir string
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--trials-dir" {
					trialsDir = args[i+1]
				}
			}
			agDir := filepath.Join(trialsDir, "t1", "agent")
			verDir := filepath.Join(trialsDir, "t1", "verifier")
			_ = os.MkdirAll(agDir, 0o755)
			_ = os.MkdirAll(verDir, 0o755)
			agRaw, _ := json.Marshal(liveAgentResult{
				ContainerID:         "c-trial-leak",
				PiVersion:           "1.10.0",
				DFSCLIAvailable:     true,
				DFSCLIVersion:       "4.3.0",
				DFSCLISourceVisible: true,
			})

			_ = os.WriteFile(filepath.Join(agDir, "trial_agent_result.json"), agRaw, 0o600)
			_ = os.WriteFile(filepath.Join(verDir, "verifier_result.json"), verRaw, 0o600)
			return preflight.CommandResult{}, nil
		}
		return preflight.CommandResult{}, nil
	}}

	b := NewHarborLiveBackend(LiveBackendConfig{
		BaseImage:    "dfs-eval-sandbox:pi-1.10.0",
		GatewayHost:  "127.0.0.1",
		TasksDir:     tasksDir,
		ArtifactsDir: t.TempDir(),
		DFSCLISrcDir: dfsSrc,
		DFSSkillsDir: skillsDir,
		CmdRunner:    fake,
	})
	f, err := FreezeBundle(manifest.TaskSpec{ID: spec.TaskID, PromptDigest: assetHash([]byte("fix bug")), HiddenVerifierHash: assetHash([]byte("echo ok"))}, BundleSource{tasksDir, b.cfg.BaseImage, dfsSrc, skillsDir})
	if err != nil {
		t.Fatal(err)
	}
	b.assets = map[string]admittedBundle{spec.TaskID: {f, f.Pin()}}
	execRes, err := b.ExecuteTrial(context.Background(), spec, 1, EphemeralKey{Secret: "sk-test"})
	if err != nil {
		t.Fatalf("ExecuteTrial failed: %v", err)
	}
	return execRes
}

func TestLiveObservedEvidence(t *testing.T) {
	trials, err := manifest.Compile(formalTestManifest(t))
	if err != nil {
		t.Fatal(err)
	}
	s := trials[0]
	s.ExistingTests = []string{"test_a.py"}
	s.HardConstraints = []string{"protect-tests"}
	r := runner.RunRecord{TrialKey: s.TrialKey, ExperimentDigest: s.ExperimentDigest, TaskDigest: s.TaskDigest, TaskID: s.TaskID, Group: s.Group, Repeat: s.Repeat, Attempt: 1, AttestationPassed: true, PromptDelivered: true, TerminalRecorded: true, CandidateDigest: "digest", Outcome: runner.OutcomeCompleted}
	b := budget.Settlement{TrialKey: s.TrialKey, BudgetTimeoutMS: s.Budget.TimeoutSeconds * 1000, BudgetMaxCostNanoUSD: s.Budget.MaxCostNanoUSD, UsageComplete: true}
	phase := func(id, status string, exit int) any {
		return map[string]any{"exit": exit, "collected": []string{id}, "reports": map[string]string{id: status}}
	}
	for _, tc := range []struct {
		name string
		want verdict.Status
	}{
		{"configured", verdict.StatusInfraError}, {"empty", verdict.StatusInfraError}, {"other", verdict.StatusInfraError}, {"skip", verdict.StatusInfraError}, {"missing", verdict.StatusInfraError}, {"source", verdict.StatusInfraError}, {"failed", verdict.StatusTaskFailed}, {"violation", verdict.StatusTaskFailed}, {"valid", verdict.StatusSuccess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := map[string]string{"source": "candidate-diff", "status": "satisfied"}
			v := map[string]any{"verifier_container_id": "independent", "observed_digest": "digest", "verifier_passed": true, "existing_passed": true, "constraints_satisfied": true, "executed_cases": s.ExistingTests,
				"existing": phase("test_a.py::test_one", "passed", 0), "hidden": phase("test_secret.py::test_hidden", "passed", 0), "constraints": map[string]any{"protect-tests": c}}
			switch tc.name {
			case "configured":
				delete(v, "existing")
				delete(v, "hidden")
			case "empty":
				v["existing"] = map[string]int{"exit": 0}
			case "other":
				v["existing"] = phase("test_ab.py::test_one", "passed", 0)
			case "skip":
				v["existing"] = phase("test_a.py::test_one", "skipped", 0)
			case "missing":
				delete(v, "hidden")
			case "source":
				delete(c, "source")
			case "failed":
				v["hidden"] = phase("test_secret.py::test_hidden", "failed", 1)
			case "violation":
				c["status"] = "violated"
			}
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			ev := fakeLiveTrial(t, s, raw).Evidence
			if got := verdict.Decide(s, r, b, ev); got.Status != tc.want {
				t.Fatalf("expected %s, got %s: %s", tc.want, got.Status, got.PrimaryReason)
			}
			if tc.name == "configured" {
				for outcome, want := range map[runner.RunOutcome]verdict.Status{runner.OutcomeGateBlocked: verdict.StatusGateBlocked, runner.OutcomeHumanRequired: verdict.StatusHumanRequired, runner.OutcomeTimeout: verdict.StatusBudgetExceeded} {
					rec := r
					rec.Outcome = outcome
					missing := ev
					missing.CandidateDigest = ""
					if got := verdict.Decide(s, rec, b, missing); got.Status != want {
						t.Fatalf("%s: expected %s, got %s", outcome, want, got.Status)
					}
				}
			}
			if tc.name == "valid" && (ev.TotalExecuted != 2 || ev.ExecutedCases[0] != "test_a.py::test_one") {
				t.Fatalf("not observed: %+v", ev)
			}
		})
	}
}
