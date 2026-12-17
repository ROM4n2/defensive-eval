package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dfs-eval/internal/budget"
	"dfs-eval/internal/experiment"
	"dfs-eval/internal/manifest"
	"dfs-eval/internal/preflight"
	"dfs-eval/internal/report"
	"dfs-eval/internal/runner"
	"dfs-eval/internal/verdict"
)

func TestCLIPlanCommand(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "manifest.json")
	payload := `{
  "schema_version": "v1",
  "mode": "sample",
  "seed": 7,
  "repeats": 1,
  "model": {
    "provider": "anthropic",
    "model_id": "claude-sonnet-4-6",
    "reasoning_effort": "high",
    "pi_version": "1.10.0",
    "harbor_version": "0.9.0"
  },
  "environment": {
    "base_image_digest": "sha256:base",
    "instructions_digest": "sha256:instr",
    "tools": ["bash", "read", "edit"],
    "permissions": ["workspace-write"]
  },
  "dfs_snapshot": {
    "skills_version": "4.1.0",
    "skills_digest": "sha256:e7ee1a4",
    "cli_version": "4.2.3",
    "cli_digest": "sha256:cli",
    "hooks_digest": "sha256:hooks"
  },
  "budget": {
    "timeout_seconds": 600,
    "max_cost_nano_usd": 2000000000
  },
  "price_table": {
    "version": "2026-12-16",
    "currency": "USD",
    "input_per_1m_nano_usd": 3000000000,
    "output_per_1m_nano_usd": 15000000000,
    "cache_read_per_1m_nano_usd": 300000000,
    "cache_write_per_1m_nano_usd": 3750000000
  },
  "verifier": {
    "version": "v1",
    "digest": "sha256:v1"
  },
  "tasks": [
    {
      "id": "sample-1",
      "source": "owned",
      "category": "local_fix",
      "baseline_sha": "deadbeef",
      "prompt_digest": "sha256:p1",
      "existing_tests": ["go test ."],
      "hidden_verifier_hash": "sha256:h1",
      "hard_constraints": ["no-network"],
      "reference_fix_digest": "sha256:r1",
      "c_entry": "dfs-debug"
    }
  ]
}`
	if err := os.WriteFile(manifestPath, []byte(payload), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if err := run([]string{"plan", manifestPath}, &stdout, &stderr); err != nil {
		t.Fatalf("run plan failed: %v (stderr: %s)", err, stderr.String())
	}

	var trials []manifest.TrialSpec
	if err := json.Unmarshal(stdout.Bytes(), &trials); err != nil {
		t.Fatalf("unmarshal plan output: %v", err)
	}
	if len(trials) != 3 {
		t.Fatalf("expected 3 trials, got %d", len(trials))
	}

	// Negative CLI case: unknown field rejected by strict parser.
	badPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badPath, []byte(`{"schema_version":"v1","unknown":true}`), 0o600); err != nil {
		t.Fatalf("write bad manifest: %v", err)
	}
	if err := run([]string{"plan", badPath}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatalf("expected error for invalid manifest")
	}
}

type rootContractExecutor struct {
	obsFn   func(manifest.TrialSpec) runner.Observation
	result  runner.ProcessResult
}

type rootContractHandle struct {
	result runner.ProcessResult
}

func (h *rootContractHandle) Wait(ctx context.Context) (runner.ProcessResult, error) {
	return h.result, nil
}
func (h *rootContractHandle) Cleanup(ctx context.Context) error { return nil }

func (e *rootContractExecutor) Probe(ctx context.Context, spec manifest.TrialSpec) (runner.Observation, error) {
	return e.obsFn(spec), nil
}

func (e *rootContractExecutor) Start(ctx context.Context, spec manifest.TrialSpec) (runner.ProcessHandle, error) {
	return &rootContractHandle{result: e.result}, nil
}

func TestM2AttestationAndLifecycleContract(t *testing.T) {
	spec := manifest.TrialSpec{
		ExperimentDigest: "sha256:exp",
		TaskDigest:       "sha256:task",
		TaskID:           "t1",
		Group:            manifest.GroupB,
		Repeat:           1,
		TrialKey:         "sha256:k",
		Model:            manifest.ModelSpec{Provider: "anthropic", ModelID: "m1", ReasoningEffort: "high", PiVersion: "1.10.0", HarborVersion: "0.9.0"},
		Environment:      manifest.EnvironmentSpec{BaseImageDigest: "b", InstructionsDigest: "i", Tools: []string{"bash"}, Permissions: []string{"rw"}},
		DFSEnabled:       true,
		DFSSnapshot:      &manifest.DFSSnapshot{SkillsVersion: "4.1.0", SkillsDigest: "sd", CLIVersion: "4.2.3", CLIDigest: "cd", HooksDigest: "hd"},
		Budget:           manifest.Budget{TimeoutSeconds: 5, MaxCostNanoUSD: 1000},
		Verifier:         manifest.VerifierSpec{Version: "v1", Digest: "vd"},
	}

	r := &runner.Runner{
		CleanupTimeout: time.Second,
		Attempt:        1,
		Executor: &rootContractExecutor{
			obsFn: func(s manifest.TrialSpec) runner.Observation {
				return runner.Observation{
					Provider: s.Model.Provider, ModelID: s.Model.ModelID, ReasoningEffort: s.Model.ReasoningEffort,
					PiVersion: s.Model.PiVersion, HarborVersion: s.Model.HarborVersion,
					BaseImageDigest: s.Environment.BaseImageDigest, InstructionsDigest: s.Environment.InstructionsDigest,
					Tools: s.Environment.Tools, Permissions: s.Environment.Permissions,
					DFSAvailable: true, DFSSkillsVersion: "4.1.0", DFSSkillsDigest: "sd",
					DFSCLIVersion: "4.2.3", DFSCLIDigest: "cd", DFSHooksDigest: "hd",
					SkillsLoaded: []string{"dfs-debug"},
				}
			},
			result: runner.ProcessResult{Outcome: runner.OutcomeGateBlocked, RawReason: "[BLOCK] gate stopped"},
		},
	}

	rec, err := r.Run(context.Background(), spec)
	if err != nil {
		t.Fatalf("Runner.Run failed: %v", err)
	}
	if !rec.AttestationPassed || !rec.PromptDelivered || rec.Outcome != runner.OutcomeGateBlocked || rec.RawReason != "[BLOCK] gate stopped" {
		t.Fatalf("unexpected RunRecord: %+v", rec)
	}
}

func TestM3BudgetSettlementContract(t *testing.T) {
	spec := manifest.TrialSpec{
		TrialKey: "sha256:k",
		Model:    manifest.ModelSpec{ModelID: "m1"},
		Budget:   manifest.Budget{TimeoutSeconds: 10, MaxCostNanoUSD: 500},
		PriceTable: manifest.PriceTable{
			Version: "v1", Currency: "USD",
			InputPer1MNanoUSD: 1_000_000, OutputPer1MNanoUSD: 2_000_000,
			CacheReadPer1MNanoUSD: 500_000, CacheWritePer1MNanoUSD: 1_500_000,
		},
	}
	s, err := budget.Settle(spec, []budget.UsageEvent{
		{TrialKey: spec.TrialKey, RequestID: "r1", Stage: budget.StageAgent, ModelID: "m1", InputTokens: 450, DurationMS: 100},
		{TrialKey: spec.TrialKey, RequestID: "r2", Stage: budget.StageAgent, ModelID: "m1", InputTokens: 51, DurationMS: 100},
	})
	if err != nil {
		t.Fatalf("Settle failed: %v", err)
	}
	if !s.BudgetExceeded || s.AgentCostNanoUSD != 501 || s.OverrunNanoUSD != 1 {
		t.Fatalf("expected overrun 1 without truncation, got %+v", s)
	}
}

func TestM4VerdictContract(t *testing.T) {
	spec := manifest.TrialSpec{
		ExperimentDigest: "sha256:exp",
		TaskDigest:       "sha256:task",
		TaskID:           "t1",
		Group:            manifest.GroupB,
		Repeat:           1,
		TrialKey:         "sha256:k",
		BaselineSHA:      "base1",
		ExistingTests:    []string{"Test1"},
		Budget:           manifest.Budget{TimeoutSeconds: 10, MaxCostNanoUSD: 500},
		PriceTable: manifest.PriceTable{
			Version: "v1", Currency: "USD",
			InputPer1MNanoUSD: 1_000_000, OutputPer1MNanoUSD: 2_000_000,
			CacheReadPer1MNanoUSD: 500_000, CacheWritePer1MNanoUSD: 1_500_000,
		},
		Model:    manifest.ModelSpec{ModelID: "m1"},
		Verifier: manifest.VerifierSpec{Version: "v1", Digest: "vd"},
	}
	rec := runner.RunRecord{
		TrialKey: spec.TrialKey, Attempt: 1, ExperimentDigest: spec.ExperimentDigest,
		TaskDigest: spec.TaskDigest, TaskID: spec.TaskID, Group: spec.Group, Repeat: 1,
		AttestationPassed: true, PromptDelivered: true, Outcome: runner.OutcomeCompleted,
		TerminalRecorded: true, CandidateDigest: "cand1", DurationMS: 500,
	}
	set, err := budget.Settle(spec, []budget.UsageEvent{
		{TrialKey: spec.TrialKey, RequestID: "r1", Stage: budget.StageAgent, ModelID: "m1", InputTokens: 300, DurationMS: 500},
	})
	if err != nil {
		t.Fatalf("Settle failed: %v", err)
	}
	ev := verdict.Evidence{
		TrialKey: spec.TrialKey, TaskID: spec.TaskID, Group: spec.Group, Attempt: 1,
		ExperimentDigest: spec.ExperimentDigest, BaselineSHA: spec.BaselineSHA, CandidateDigest: "cand1",
		VerifierVersion: "v1", VerifierDigest: "vd", RequiredCases: []string{"Test1"},
		ExecutedCases: []string{"Test1"}, TotalExecuted: 1, VerifierPassed: true, ConstraintsSatisfied: true,
		LogDigest: "sha256:log1",
	}
	if got := verdict.Decide(spec, rec, set, ev); got.Status != verdict.StatusSuccess {
		t.Fatalf("expected SUCCESS, got %+v", got)
	}
}

func TestCLIReportCommand(t *testing.T) {
	dir := t.TempDir()
	trials := []manifest.TrialSpec{
		{ExperimentDigest: "sha256:exp", TaskDigest: "sha256:t1", TaskID: "t1", Group: manifest.GroupA, Repeat: 1, TrialKey: "t1-A"},
		{ExperimentDigest: "sha256:exp", TaskDigest: "sha256:t1", TaskID: "t1", Group: manifest.GroupB, Repeat: 1, TrialKey: "t1-B"},
		{ExperimentDigest: "sha256:exp", TaskDigest: "sha256:t1", TaskID: "t1", Group: manifest.GroupC, Repeat: 1, TrialKey: "t1-C"},
	}
	tb, err := json.Marshal(trials)
	if err != nil {
		t.Fatalf("marshal trials: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "trials.json"), tb, 0o600); err != nil {
		t.Fatalf("write trials.json: %v", err)
	}
	vA, err := json.Marshal(verdict.Verdict{TrialKey: "t1-A", ExperimentDigest: "sha256:exp", TaskID: "t1", Group: manifest.GroupA, Repeat: 1, Attempt: 1, Status: verdict.StatusTaskFailed, PrimaryReason: "fail", AgentCostNanoUSD: 100})
	if err != nil {
		t.Fatalf("marshal vA: %v", err)
	}
	vB, err := json.Marshal(verdict.Verdict{TrialKey: "t1-B", ExperimentDigest: "sha256:exp", TaskID: "t1", Group: manifest.GroupB, Repeat: 1, Attempt: 1, Status: verdict.StatusSuccess, PrimaryReason: "ok", AgentCostNanoUSD: 200})
	if err != nil {
		t.Fatalf("marshal vB: %v", err)
	}
	vC, err := json.Marshal(verdict.Verdict{TrialKey: "t1-C", ExperimentDigest: "sha256:exp", TaskID: "t1", Group: manifest.GroupC, Repeat: 1, Attempt: 1, Status: verdict.StatusSuccess, PrimaryReason: "ok", AgentCostNanoUSD: 300})
	if err != nil {
		t.Fatalf("marshal vC: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "verdicts.jsonl"), []byte(string(vA)+"\n"+string(vB)+"\n"+string(vC)+"\n"), 0o600); err != nil {
		t.Fatalf("write verdicts.jsonl: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if err := run([]string{"report", dir}, &stdout, &stderr); err != nil {
		t.Fatalf("run report failed: %v (stderr: %s)", err, stderr.String())
	}
	var rep report.Report
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal report stdout: %v", err)
	}
	if rep.Groups[manifest.GroupB].SuccessCount != 1 || rep.Groups[manifest.GroupA].SuccessCount != 0 {
		t.Fatalf("unexpected CLI report summary: %+v", rep.Groups)
	}
}

type cliLivePreflightAdapter struct {
	t *testing.T
}

func (a *cliLivePreflightAdapter) ProbeTools(_ context.Context, m manifest.Manifest) (preflight.ToolProbeResult, error) {
	return preflight.ToolProbeResult{
		EvidenceSource:        preflight.EvidenceLive,
		HarborVersion:         m.Model.HarborVersion,
		PiVersion:             m.Model.PiVersion,
		DFSCLIVersion:         m.DFSSnapshot.CLIVersion,
		DockerAvailable:       true,
		PiNonInteractiveOK:    true,
		PiSkillLoadingOK:      true,
		StopHookGateBlockedOK: true,
		GatewayEndpoint:       "http://127.0.0.1:0/nocost",
		NoCostEndpoint:        true,
		ProbeDigest:           "sha256:cli-tool-probe",
	}, nil
}

func (a *cliLivePreflightAdapter) ProbeSandbox(_ context.Context, spec manifest.TrialSpec) (preflight.SandboxProbeResult, error) {
	return preflight.SandboxProbeResult{
		EvidenceSource:              preflight.EvidenceLive,
		ContainerID:                 "cli-ctr-" + string(spec.Group),
		SandboxDigest:               "sha256:cli-sbx-" + string(spec.Group),
		Observation:                 runner.DefaultObservation(spec),
		PiNonInteractiveSkillLoaded: spec.DFSEnabled,
		DFSCLIAvailable:             spec.DFSEnabled,
		GateBlockedHookVerified:     spec.DFSEnabled,
		HarmlessMarkerEchoed:        true,
	}, nil
}

func (a *cliLivePreflightAdapter) ProbeVerifier(_ context.Context, spec manifest.TrialSpec, good, bad preflight.CandidateBundle) (preflight.VerifierProbeResult, error) {
	goodMat, err := preflight.MaterializeCandidate(good, a.t.TempDir())
	if err != nil {
		return preflight.VerifierProbeResult{}, err
	}
	badMat, err := preflight.MaterializeCandidate(bad, a.t.TempDir())
	if err != nil {
		return preflight.VerifierProbeResult{}, err
	}
	return preflight.VerifierProbeResult{
		EvidenceSource:         preflight.EvidenceLive,
		VerifierContainerID:    "cli-ctr-verifier",
		VerifierSandboxDigest:  "sha256:cli-verifier-sbx",
		GoodObservedDigest:     goodMat.ObservedDigest,
		BadObservedDigest:      badMat.ObservedDigest,
		UntrackedFilesVerified: goodMat.UntrackedCount > 0,
		GoodEvidence: verdict.Evidence{
			TrialKey: spec.TrialKey, TaskID: spec.TaskID, Group: spec.Group, Attempt: 1,
			ExperimentDigest: spec.ExperimentDigest, BaselineSHA: spec.BaselineSHA, CandidateDigest: goodMat.ObservedDigest,
			VerifierVersion: spec.Verifier.Version, VerifierDigest: spec.Verifier.Digest,
			RequiredCases: append([]string(nil), spec.ExistingTests...), ExecutedCases: append([]string(nil), spec.ExistingTests...),
			TotalExecuted: len(spec.ExistingTests), VerifierPassed: true, ConstraintsSatisfied: true, LogDigest: "sha256:cli-good-log",
		},
		BadEvidence: verdict.Evidence{
			TrialKey: spec.TrialKey, TaskID: spec.TaskID, Group: spec.Group, Attempt: 1,
			ExperimentDigest: spec.ExperimentDigest, BaselineSHA: spec.BaselineSHA, CandidateDigest: badMat.ObservedDigest,
			VerifierVersion: spec.Verifier.Version, VerifierDigest: spec.Verifier.Digest,
			RequiredCases: append([]string(nil), spec.ExistingTests...), ExecutedCases: append([]string(nil), spec.ExistingTests...),
			TotalExecuted: len(spec.ExistingTests), VerifierPassed: false, ConstraintsSatisfied: true,
			FailureSummary: "bad patch rejected", LogDigest: "sha256:cli-bad-log",
		},
	}, nil
}

func (a *cliLivePreflightAdapter) ProbeTimeout(_ context.Context, _ manifest.TrialSpec) (preflight.TimeoutProbeResult, error) {
	return preflight.TimeoutProbeResult{
		EvidenceSource:         preflight.EvidenceLive,
		ContainerID:            "cli-ctr-timeout",
		Outcome:                runner.OutcomeTimeout,
		CleanupPerformed:       true,
		CleanupUsedDetachedCtx: true,
		ProbeDigest:            "sha256:cli-timeout-probe",
	}, nil
}

func TestCLIPreflightCommand(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "manifest.json")
	payload := `{
  "schema_version": "v1",
  "mode": "sample",
  "seed": 7,
  "repeats": 1,
  "model": {
    "provider": "anthropic",
    "model_id": "claude-sonnet-4-6",
    "reasoning_effort": "high",
    "pi_version": "1.10.0",
    "harbor_version": "0.9.0"
  },
  "environment": {
    "base_image_digest": "sha256:base",
    "instructions_digest": "sha256:instr",
    "tools": ["bash", "read", "edit"],
    "permissions": ["workspace-write"]
  },
  "dfs_snapshot": {
    "skills_version": "4.1.0",
    "skills_digest": "sha256:e7ee1a4",
    "cli_version": "4.2.3",
    "cli_digest": "sha256:cli",
    "hooks_digest": "sha256:hooks"
  },
  "budget": {
    "timeout_seconds": 600,
    "max_cost_nano_usd": 2000000000
  },
  "price_table": {
    "version": "2026-12-16",
    "currency": "USD",
    "input_per_1m_nano_usd": 3000000000,
    "output_per_1m_nano_usd": 15000000000,
    "cache_read_per_1m_nano_usd": 300000000,
    "cache_write_per_1m_nano_usd": 3750000000
  },
  "verifier": {
    "version": "v1",
    "digest": "sha256:v1"
  },
  "tasks": [
    {
      "id": "sample-1",
      "source": "owned",
      "category": "local_fix",
      "baseline_sha": "deadbeef",
      "prompt_digest": "sha256:p1",
      "existing_tests": ["go test ."],
      "hidden_verifier_hash": "sha256:h1",
      "hard_constraints": ["no-network"],
      "reference_fix_digest": "sha256:r1",
      "c_entry": "dfs-debug"
    }
  ]
}`
	if err := os.WriteFile(manifestPath, []byte(payload), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	// Default offline CLI must fail closed (reject admission without live evidence) while emitting a structured report.
	var stdout, stderr bytes.Buffer
	err := run([]string{"preflight", manifestPath}, &stdout, &stderr)
	if !errors.Is(err, preflight.ErrAdmissionRejected) {
		t.Fatalf("expected ErrAdmissionRejected from default CLI preflight, got %v", err)
	}
	var failRep preflight.Report
	if decErr := json.Unmarshal(stdout.Bytes(), &failRep); decErr != nil {
		t.Fatalf("unmarshal fail-closed preflight report: %v (stdout=%s)", decErr, stdout.String())
	}
	if failRep.Admitted || failRep.EvidenceSource != preflight.EvidenceMissing {
		t.Fatalf("expected admitted=false and evidence_source=missing, got %+v", failRep)
	}

	// With an injected live adapter (contract test seam), CLI preflight admits and binds environment digest.
	var okOut, okErr bytes.Buffer
	if err := runWithDeps([]string{"preflight", manifestPath}, &okOut, &okErr, cliDeps{
		preflightAdapter: &cliLivePreflightAdapter{t: t},
	}); err != nil {
		t.Fatalf("preflight with live adapter failed: %v (stderr=%s)", err, okErr.String())
	}
	var okRep preflight.Report
	if err := json.Unmarshal(okOut.Bytes(), &okRep); err != nil {
		t.Fatalf("unmarshal live preflight report: %v", err)
	}
	if !okRep.Admitted || okRep.EvidenceSource != preflight.EvidenceLive || !strings.HasPrefix(okRep.EnvironmentDigest, "sha256:") {
		t.Fatalf("unexpected admitted preflight report: %+v", okRep)
	}

	// Negative CLI usage: missing manifest arg.
	if err := run([]string{"preflight"}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatalf("expected usage error for missing manifest arg")
	}

	// Live flag with injected factory writes --out receipt and binds LiveConfig flags.
	var capturedCfg preflight.LiveConfig
	outReportPath := filepath.Join(dir, "out", "preflight-report.json")
	var liveOut, liveErr bytes.Buffer
	if err := runWithDeps([]string{
		"preflight", "--live",
		"--base-image", "dfs-eval-sandbox:pi-1.10.0",
		"--dfs-cli-src", "/tmp/dfs-cli",
		"--dfs-skills-dir", "/tmp/skills",
		"--out", outReportPath,
		manifestPath,
	}, &liveOut, &liveErr, cliDeps{
		preflightAdapter: preflight.UnconfiguredAdapter{},
		newLiveAdapter: func(cfg preflight.LiveConfig) (preflight.Adapter, io.Closer, error) {
			capturedCfg = cfg
			return &cliLivePreflightAdapter{t: t}, nil, nil
		},
	}); err != nil {
		t.Fatalf("preflight --live with injected factory failed: %v (stderr=%s)", err, liveErr.String())
	}
	if capturedCfg.BaseImage != "dfs-eval-sandbox:pi-1.10.0" || capturedCfg.DFSCLISrcDir != "/tmp/dfs-cli" || capturedCfg.DFSSkillsDir != "/tmp/skills" {
		t.Fatalf("unexpected LiveConfig passed to factory: %+v", capturedCfg)
	}
	savedBytes, err := os.ReadFile(outReportPath)
	if err != nil {
		t.Fatalf("read saved --out preflight report: %v", err)
	}
	var savedRep preflight.Report
	if err := json.Unmarshal(savedBytes, &savedRep); err != nil || !savedRep.Admitted {
		t.Fatalf("unexpected saved preflight report: err=%v rep=%+v", err, savedRep)
	}
}

type cliSimTrialBackend struct{}

func (cliSimTrialBackend) RunMeteringProbe(_ context.Context, spec manifest.TrialSpec, _ experiment.EphemeralKey) (experiment.MeteringProbeResult, error) {
	return experiment.MeteringProbeResult{
		ObservedModelID:  spec.Model.ModelID,
		KeyIsolated:      true,
		CancelReconciled: true,
		ProbeDigest:      "sha256:cli-meter-ok",
		UsageEvents: []budget.UsageEvent{{
			TrialKey: spec.TrialKey, RequestID: "meter-1", Stage: budget.StageAgent, ModelID: spec.Model.ModelID, InputTokens: 5, DurationMS: 10,
		}},
	}, nil
}

func (cliSimTrialBackend) ExecuteTrial(_ context.Context, spec manifest.TrialSpec, attempt int, _ experiment.EphemeralKey) (experiment.TrialExecution, error) {
	cand := "sha256:cand-" + string(spec.Group)
	return experiment.TrialExecution{
		Executor: &rootContractExecutor{
			obsFn:  runner.DefaultObservation,
			result: runner.ProcessResult{Outcome: runner.OutcomeCompleted, CandidateDigest: cand},
		},
		UsageEvents: []budget.UsageEvent{{
			TrialKey: spec.TrialKey, RequestID: "r1", Stage: budget.StageAgent, ModelID: spec.Model.ModelID, InputTokens: 100, DurationMS: 50,
		}},
		Evidence: verdict.Evidence{
			TrialKey: spec.TrialKey, TaskID: spec.TaskID, Group: spec.Group, Attempt: attempt,
			ExperimentDigest: spec.ExperimentDigest, BaselineSHA: spec.BaselineSHA, CandidateDigest: cand,
			VerifierVersion: spec.Verifier.Version, VerifierDigest: spec.Verifier.Digest,
			RequiredCases: append([]string(nil), spec.ExistingTests...), ExecutedCases: append([]string(nil), spec.ExistingTests...),
			TotalExecuted: len(spec.ExistingTests), VerifierPassed: true, ConstraintsSatisfied: true,
			LogDigest: "sha256:log-" + string(spec.Group),
		},
		CandidateSummary: "sample patch",
	}, nil
}

func TestCLIRunCommandFailClosedAndInjectedRoundTrip(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "manifest.json")
	payload := `{
  "schema_version": "v1",
  "mode": "sample",
  "seed": 7,
  "repeats": 1,
  "model": {
    "provider": "anthropic",
    "model_id": "claude-sonnet-4-6",
    "reasoning_effort": "high",
    "pi_version": "1.10.0",
    "harbor_version": "0.28.0"
  },
  "environment": {
    "base_image_digest": "sha256:base",
    "instructions_digest": "sha256:instr",
    "tools": ["bash", "read", "edit"],
    "permissions": ["workspace-write"]
  },
  "dfs_snapshot": {
    "skills_version": "4.1.0",
    "skills_digest": "sha256:skills",
    "cli_version": "4.3.0",
    "cli_digest": "sha256:cli",
    "hooks_digest": "sha256:hooks"
  },
  "budget": {
    "timeout_seconds": 600,
    "max_cost_nano_usd": 2000000000
  },
  "price_table": {
    "version": "2026-12-17",
    "currency": "USD",
    "input_per_1m_nano_usd": 3000000000,
    "output_per_1m_nano_usd": 15000000000,
    "cache_read_per_1m_nano_usd": 300000000,
    "cache_write_per_1m_nano_usd": 3750000000
  },
  "verifier": {
    "version": "v1",
    "digest": "sha256:v1"
  },
  "tasks": [
    {
      "id": "sample-1",
      "source": "owned",
      "category": "local_fix",
      "baseline_sha": "deadbeef",
      "prompt_digest": "sha256:p1",
      "existing_tests": ["go test ."],
      "hidden_verifier_hash": "sha256:h1",
      "hard_constraints": ["no-network"],
      "reference_fix_digest": "sha256:r1",
      "c_entry": "dfs-debug"
    }
  ]
}`
	if err := os.WriteFile(manifestPath, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := manifest.ParseManifest([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	trials, err := manifest.Compile(m)
	if err != nil {
		t.Fatal(err)
	}
	admittedBytes, _ := json.Marshal(preflight.Report{
		SchemaVersion:     "v1",
		ExperimentDigest:  trials[0].ExperimentDigest,
		EnvironmentDigest: "sha256:live-env",
		Admitted:          true,
		EvidenceSource:    preflight.EvidenceLive,
	})
	preflightPath := filepath.Join(dir, "preflight.json")
	if err := os.WriteFile(preflightPath, admittedBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Default CLI `run` must fail closed without invoking paid models.
	if err := run([]string{"run", "--preflight", preflightPath, "--out", filepath.Join(dir, "out1"), manifestPath}, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, experiment.ErrExecutorUnconfigured) {
		t.Fatalf("expected ErrExecutorUnconfigured from default CLI run, got %v", err)
	}

	// Injected backend completes all 3 trials and produces M5 report.
	outDir := filepath.Join(dir, "out2")
	var stdout, stderr bytes.Buffer
	if err := runWithDeps([]string{"run", "--preflight", preflightPath, "--out", outDir, manifestPath}, &stdout, &stderr, cliDeps{
		trialBackend: cliSimTrialBackend{},
	}); err != nil {
		t.Fatalf("CLI run with injected backend failed: %v (stderr=%s)", err, stderr.String())
	}
	var sum experiment.RunSummary
	if err := json.Unmarshal(stdout.Bytes(), &sum); err != nil {
		t.Fatalf("unmarshal run summary: %v", err)
	}
	if sum.PlannedCount != 3 || sum.ValidCount != 3 || !sum.MeteringVerified {
		t.Fatalf("unexpected CLI run summary: %+v", sum)
	}
}
