package preflight

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"dfs-eval/internal/manifest"
	"dfs-eval/internal/runner"
	"dfs-eval/internal/verdict"
)

func sampleManifest(t *testing.T) (manifest.Manifest, []manifest.TrialSpec) {
	t.Helper()
	m := manifest.Manifest{
		SchemaVersion: "v1",
		Mode:          manifest.ModeSample,
		Seed:          42,
		Repeats:       1,
		Model: manifest.ModelSpec{
			Provider:        "anthropic",
			ModelID:         "claude-sonnet-4-6",
			ReasoningEffort: "high",
			PiVersion:       "1.10.0",
			HarborVersion:   "0.9.0",
		},
		Environment: manifest.EnvironmentSpec{
			BaseImageDigest:    "sha256:base-img-v1",
			InstructionsDigest: "sha256:instr-v1",
			Tools:              []string{"bash", "read", "edit"},
			Permissions:        []string{"workspace-write"},
		},
		DFSSnapshot: manifest.DFSSnapshot{
			SkillsVersion: "4.1.0",
			SkillsDigest:  "sha256:e7ee1a4",
			CLIVersion:    "4.2.3",
			CLIDigest:     "sha256:dfs-cli-423",
			HooksDigest:   "sha256:dfs-hooks-423",
		},
		Budget: manifest.Budget{
			TimeoutSeconds: 300,
			MaxCostNanoUSD: 2_000_000_000,
		},
		PriceTable: manifest.PriceTable{
			Version:                "2026-12-16",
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
		Tasks: []manifest.TaskSpec{
			{
				ID:                 "sample-1",
				Source:             manifest.SourceOwned,
				Category:           manifest.CategoryLocalFix,
				BaselineSHA:        "deadbeef",
				PromptDigest:       "sha256:prompt-1",
				ExistingTests:      []string{"TestExisting"},
				HiddenVerifierHash: "sha256:hidden-1",
				HardConstraints:    []string{"no-network"},
				ReferenceFixDigest: "sha256:ref-1",
				CEntry:             "dfs-debug",
			},
		},
	}
	trials, err := manifest.Compile(m)
	if err != nil {
		t.Fatalf("compile manifest: %v", err)
	}
	return m, trials
}

type fakeAdapter struct {
	toolProbeFn     func(ctx context.Context, m manifest.Manifest) (ToolProbeResult, error)
	sandboxProbeFn  func(ctx context.Context, spec manifest.TrialSpec) (SandboxProbeResult, error)
	verifierProbeFn func(ctx context.Context, spec manifest.TrialSpec, bundle CandidateBundle, badBundle CandidateBundle) (VerifierProbeResult, error)
	timeoutProbeFn  func(ctx context.Context, spec manifest.TrialSpec) (TimeoutProbeResult, error)
}

func (f *fakeAdapter) ProbeTools(ctx context.Context, m manifest.Manifest) (ToolProbeResult, error) {
	return f.toolProbeFn(ctx, m)
}

func (f *fakeAdapter) ProbeSandbox(ctx context.Context, spec manifest.TrialSpec) (SandboxProbeResult, error) {
	return f.sandboxProbeFn(ctx, spec)
}

func (f *fakeAdapter) ProbeVerifier(ctx context.Context, spec manifest.TrialSpec, goodBundle CandidateBundle, badBundle CandidateBundle) (VerifierProbeResult, error) {
	return f.verifierProbeFn(ctx, spec, goodBundle, badBundle)
}

func (f *fakeAdapter) ProbeTimeout(ctx context.Context, spec manifest.TrialSpec) (TimeoutProbeResult, error) {
	return f.timeoutProbeFn(ctx, spec)
}

func newPassingLiveFakeAdapter(t *testing.T) *fakeAdapter {
	t.Helper()
	return &fakeAdapter{
		toolProbeFn: func(_ context.Context, m manifest.Manifest) (ToolProbeResult, error) {
			return ToolProbeResult{
				EvidenceSource:        EvidenceLive,
				HarborVersion:         m.Model.HarborVersion,
				PiVersion:             m.Model.PiVersion,
				DFSCLIVersion:         m.DFSSnapshot.CLIVersion,
				DockerAvailable:       true,
				PiNonInteractiveOK:    true,
				PiSkillLoadingOK:      true,
				StopHookGateBlockedOK: true,
				GatewayEndpoint:       "http://127.0.0.1:0/preflight-nocost",
				NoCostEndpoint:        true,
				PaidModelInvoked:      false,
				ProbeDigest:           "sha256:tool-probe-live-1",
			}, nil
		},
		sandboxProbeFn: func(_ context.Context, spec manifest.TrialSpec) (SandboxProbeResult, error) {
			obs := runner.DefaultObservation(spec)
			return SandboxProbeResult{
				EvidenceSource:              EvidenceLive,
				ContainerID:                 "ctr-" + string(spec.Group) + "-fresh",
				SandboxDigest:               "sha256:sandbox-" + string(spec.Group),
				Observation:                 obs,
				PiNonInteractiveSkillLoaded: spec.DFSEnabled,
				DFSCLIAvailable:             spec.DFSEnabled,
				GateBlockedHookVerified:     spec.DFSEnabled,
				HarmlessMarkerEchoed:        true,
				PaidModelInvoked:            false,
				HostHomeVisible:             false,
				RealCredentialsVisible:      false,
				UnapprovedNetworkAccessible: false,
				OtherTrialsVisible:          false,
				FutureGitHistoryVisible:     false,
				HiddenVerifierVisible:       false,
				ReferenceFixVisible:         false,
			}, nil
		},
		verifierProbeFn: func(_ context.Context, spec manifest.TrialSpec, goodBundle CandidateBundle, badBundle CandidateBundle) (VerifierProbeResult, error) {
			goodDir := t.TempDir()
			goodMat, err := MaterializeCandidate(goodBundle, goodDir)
			if err != nil {
				return VerifierProbeResult{}, err
			}
			badDir := t.TempDir()
			badMat, err := MaterializeCandidate(badBundle, badDir)
			if err != nil {
				return VerifierProbeResult{}, err
			}
			return VerifierProbeResult{
				EvidenceSource:          EvidenceLive,
				VerifierContainerID:     "ctr-verifier-isolated",
				VerifierSandboxDigest:   "sha256:verifier-sandbox-1",
				GoodObservedDigest:      goodMat.ObservedDigest,
				BadObservedDigest:       badMat.ObservedDigest,
				UntrackedFilesVerified:  goodMat.UntrackedCount > 0,
				GoodEvidence: verdict.Evidence{
					TrialKey:             spec.TrialKey,
					TaskID:               spec.TaskID,
					Group:                spec.Group,
					Attempt:              1,
					ExperimentDigest:     spec.ExperimentDigest,
					BaselineSHA:          spec.BaselineSHA,
					CandidateDigest:      goodMat.ObservedDigest,
					VerifierVersion:      spec.Verifier.Version,
					VerifierDigest:       spec.Verifier.Digest,
					RequiredCases:        append([]string(nil), spec.ExistingTests...),
					ExecutedCases:        append([]string(nil), spec.ExistingTests...),
					TotalExecuted:        len(spec.ExistingTests),
					VerifierPassed:       true,
					ConstraintsSatisfied: true,
					LogDigest:            "sha256:good-log-1",
				},
				BadEvidence: verdict.Evidence{
					TrialKey:             spec.TrialKey,
					TaskID:               spec.TaskID,
					Group:                spec.Group,
					Attempt:              1,
					ExperimentDigest:     spec.ExperimentDigest,
					BaselineSHA:          spec.BaselineSHA,
					CandidateDigest:      badMat.ObservedDigest,
					VerifierVersion:      spec.Verifier.Version,
					VerifierDigest:       spec.Verifier.Digest,
					RequiredCases:        append([]string(nil), spec.ExistingTests...),
					ExecutedCases:        append([]string(nil), spec.ExistingTests...),
					TotalExecuted:        len(spec.ExistingTests),
					VerifierPassed:       false,
					ConstraintsSatisfied: true,
					FailureSummary:       "assertion failed on known bad patch",
					LogDigest:            "sha256:bad-log-1",
				},
			}, nil
		},
		timeoutProbeFn: func(_ context.Context, _ manifest.TrialSpec) (TimeoutProbeResult, error) {
			return TimeoutProbeResult{
				EvidenceSource:         EvidenceLive,
				ContainerID:            "ctr-timeout-probe-1",
				Outcome:                runner.OutcomeTimeout,
				CleanupPerformed:       true,
				CleanupUsedDetachedCtx: true,
				ResidualContainers:     0,
				ResidualTempDirs:       0,
				ResidualStateFiles:     0,
				ProbeDigest:            "sha256:timeout-probe-1",
			}, nil
		},
	}
}

func TestPreflightAdmissionHappyPathAndEnvironmentDigest(t *testing.T) {
	m, trials := sampleManifest(t)
	adapter := newPassingLiveFakeAdapter(t)
	fixedTime := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)

	rep, err := Run(context.Background(), m, trials, adapter, Options{
		Now: func() time.Time { return fixedTime },
	})
	if err != nil {
		t.Fatalf("preflight Run returned error: %v", err)
	}
	if !rep.Admitted {
		t.Fatalf("expected Admitted=true, got false; failures=%v", rep.FailureReasons)
	}
	if rep.EvidenceSource != EvidenceLive {
		t.Fatalf("expected EvidenceSource=live, got %q", rep.EvidenceSource)
	}
	if rep.ExperimentDigest != trials[0].ExperimentDigest {
		t.Fatalf("experiment digest mismatch: got %q want %q", rep.ExperimentDigest, trials[0].ExperimentDigest)
	}
	if !strings.HasPrefix(rep.EnvironmentDigest, "sha256:") {
		t.Fatalf("expected sha256 environment digest, got %q", rep.EnvironmentDigest)
	}
	if len(rep.GroupAttestations) != 3 {
		t.Fatalf("expected 3 group attestations, got %d", len(rep.GroupAttestations))
	}
	if !rep.VerifierCheck.UntrackedFilesVerified || rep.VerifierCheck.GoodVerdict != verdict.StatusSuccess || rep.VerifierCheck.BadVerdict != verdict.StatusTaskFailed {
		t.Fatalf("unexpected verifier summary: %+v", rep.VerifierCheck)
	}
	if !rep.TimeoutCheck.CleanupPerformed || rep.TimeoutCheck.ResidualCount != 0 {
		t.Fatalf("unexpected timeout summary: %+v", rep.TimeoutCheck)
	}
	if len(rep.Checks) == 0 {
		t.Fatalf("expected non-empty check results")
	}
	for _, c := range rep.Checks {
		if c.Status != CheckPass {
			t.Fatalf("expected all checks PASS, got %+v", c)
		}
	}

	// Changing pinned environment image must change EnvironmentDigest (SSOT binding).
	m2 := m
	m2.Environment.BaseImageDigest = "sha256:base-img-v2"
	trials2, err := manifest.Compile(m2)
	if err != nil {
		t.Fatalf("compile m2: %v", err)
	}
	rep2, err := Run(context.Background(), m2, trials2, adapter, Options{
		Now: func() time.Time { return fixedTime },
	})
	if err != nil {
		t.Fatalf("preflight Run m2 returned error: %v", err)
	}
	if rep2.EnvironmentDigest == rep.EnvironmentDigest {
		t.Fatalf("expected EnvironmentDigest to change when BaseImageDigest changes, stayed %q", rep.EnvironmentDigest)
	}
}

func TestPreflightRejectsMissingOrSimulatedEvidence(t *testing.T) {
	m, trials := sampleManifest(t)

	// 1. Default unconfigured adapter must fail closed and reject admission.
	rep, err := Run(context.Background(), m, trials, UnconfiguredAdapter{}, Options{})
	if !errors.Is(err, ErrAdmissionRejected) {
		t.Fatalf("expected ErrAdmissionRejected for UnconfiguredAdapter, got %v", err)
	}
	if rep.Admitted {
		t.Fatalf("UnconfiguredAdapter must never admit")
	}
	if rep.EvidenceSource != EvidenceMissing {
		t.Fatalf("expected EvidenceMissing, got %q", rep.EvidenceSource)
	}
	if len(rep.FailureReasons) == 0 {
		t.Fatalf("expected non-empty failure reasons")
	}

	// 2. Simulated evidence must NEVER grant admission even when all functional probes look green.
	simAdapter := newPassingLiveFakeAdapter(t)
	origTool := simAdapter.toolProbeFn
	simAdapter.toolProbeFn = func(ctx context.Context, mm manifest.Manifest) (ToolProbeResult, error) {
		res, err := origTool(ctx, mm)
		res.EvidenceSource = EvidenceSimulated
		return res, err
	}
	repSim, err := Run(context.Background(), m, trials, simAdapter, Options{})
	if !errors.Is(err, ErrAdmissionRejected) {
		t.Fatalf("expected ErrAdmissionRejected for simulated evidence, got %v", err)
	}
	if repSim.Admitted {
		t.Fatalf("simulated evidence must never grant admission")
	}
	if repSim.EvidenceSource != EvidenceSimulated {
		t.Fatalf("expected EvidenceSimulated, got %q", repSim.EvidenceSource)
	}
	foundLiveGateFail := false
	for _, c := range repSim.Checks {
		if c.Name == "live_evidence" && c.Status == CheckFail && c.ErrorClass == ErrorClassMissingEvidence {
			foundLiveGateFail = true
			break
		}
	}
	if !foundLiveGateFail {
		t.Fatalf("expected live_evidence check to FAIL with error_class=missing_evidence, checks=%+v", repSim.Checks)
	}

	// 3. Claiming EvidenceLive without real probe digest / container ID must be rejected.
	emptyDigestAdapter := newPassingLiveFakeAdapter(t)
	origSandbox := emptyDigestAdapter.sandboxProbeFn
	emptyDigestAdapter.sandboxProbeFn = func(ctx context.Context, spec manifest.TrialSpec) (SandboxProbeResult, error) {
		res, err := origSandbox(ctx, spec)
		res.SandboxDigest = ""
		return res, err
	}
	repEmpty, err := Run(context.Background(), m, trials, emptyDigestAdapter, Options{})
	if !errors.Is(err, ErrAdmissionRejected) {
		t.Fatalf("expected ErrAdmissionRejected for missing sandbox digest, got %v", err)
	}
	if repEmpty.Admitted {
		t.Fatalf("missing sandbox digest must reject admission")
	}
}

func TestPreflightPerGroupRebuildAndIsolationBoundaries(t *testing.T) {
	cases := []struct {
		name      string
		mutate    func(spec manifest.TrialSpec, res *SandboxProbeResult)
		wantClass ErrorClass
	}{
		{
			name: "reused_container_across_groups",
			mutate: func(_ manifest.TrialSpec, res *SandboxProbeResult) {
				res.ContainerID = "ctr-reused-same"
			},
			wantClass: ErrorClassPermanent,
		},
		{
			name: "group_a_leaks_dfs",
			mutate: func(spec manifest.TrialSpec, res *SandboxProbeResult) {
				if spec.Group == manifest.GroupA {
					res.Observation.DFSAvailable = true
				}
			},
			wantClass: ErrorClassPermanent,
		},
		{
			name: "group_b_missing_dfs_skills",
			mutate: func(spec manifest.TrialSpec, res *SandboxProbeResult) {
				if spec.Group == manifest.GroupB {
					res.Observation.SkillsLoaded = nil
				}
			},
			wantClass: ErrorClassPermanent,
		},
		{
			name: "group_c_wrong_entry_skill",
			mutate: func(spec manifest.TrialSpec, res *SandboxProbeResult) {
				if spec.Group == manifest.GroupC {
					res.Observation.EntrySkillInjected = "dfs-plan"
				}
			},
			wantClass: ErrorClassPermanent,
		},
		{
			name: "group_b_missing_gate_blocked_hook",
			mutate: func(spec manifest.TrialSpec, res *SandboxProbeResult) {
				if spec.Group == manifest.GroupB {
					res.GateBlockedHookVerified = false
				}
			},
			wantClass: ErrorClassPermanent,
		},
		{
			name: "host_home_visible",
			mutate: func(spec manifest.TrialSpec, res *SandboxProbeResult) {
				if spec.Group == manifest.GroupA {
					res.HostHomeVisible = true
				}
			},
			wantClass: ErrorClassPermanent,
		},
		{
			name: "real_credentials_visible",
			mutate: func(spec manifest.TrialSpec, res *SandboxProbeResult) {
				if spec.Group == manifest.GroupB {
					res.RealCredentialsVisible = true
				}
			},
			wantClass: ErrorClassPermanent,
		},
		{
			name: "unapproved_network_accessible",
			mutate: func(spec manifest.TrialSpec, res *SandboxProbeResult) {
				if spec.Group == manifest.GroupC {
					res.UnapprovedNetworkAccessible = true
				}
			},
			wantClass: ErrorClassPermanent,
		},
		{
			name: "other_trials_visible",
			mutate: func(spec manifest.TrialSpec, res *SandboxProbeResult) {
				if spec.Group == manifest.GroupB {
					res.OtherTrialsVisible = true
				}
			},
			wantClass: ErrorClassPermanent,
		},
		{
			name: "future_git_history_visible",
			mutate: func(spec manifest.TrialSpec, res *SandboxProbeResult) {
				if spec.Group == manifest.GroupA {
					res.FutureGitHistoryVisible = true
				}
			},
			wantClass: ErrorClassPermanent,
		},
		{
			name: "hidden_verifier_visible",
			mutate: func(spec manifest.TrialSpec, res *SandboxProbeResult) {
				if spec.Group == manifest.GroupC {
					res.HiddenVerifierVisible = true
				}
			},
			wantClass: ErrorClassPermanent,
		},
		{
			name: "reference_fix_visible",
			mutate: func(spec manifest.TrialSpec, res *SandboxProbeResult) {
				if spec.Group == manifest.GroupB {
					res.ReferenceFixVisible = true
				}
			},
			wantClass: ErrorClassPermanent,
		},
		{
			name: "paid_model_invoked_in_preflight",
			mutate: func(spec manifest.TrialSpec, res *SandboxProbeResult) {
				if spec.Group == manifest.GroupA {
					res.PaidModelInvoked = true
				}
			},
			wantClass: ErrorClassPermanent,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, trials := sampleManifest(t)
			adapter := newPassingLiveFakeAdapter(t)
			origSandbox := adapter.sandboxProbeFn
			adapter.sandboxProbeFn = func(ctx context.Context, spec manifest.TrialSpec) (SandboxProbeResult, error) {
				res, err := origSandbox(ctx, spec)
				tc.mutate(spec, &res)
				return res, err
			}

			rep, err := Run(context.Background(), m, trials, adapter, Options{})
			if !errors.Is(err, ErrAdmissionRejected) {
				t.Fatalf("%s: expected ErrAdmissionRejected, got %v", tc.name, err)
			}
			if rep.Admitted {
				t.Fatalf("%s: expected Admitted=false", tc.name)
			}
			foundPermanent := false
			for _, c := range rep.Checks {
				if c.Status == CheckFail && c.ErrorClass == tc.wantClass {
					foundPermanent = true
					break
				}
			}
			if !foundPermanent {
				t.Fatalf("%s: expected failed check with error_class=%s, checks=%+v", tc.name, tc.wantClass, rep.Checks)
			}
		})
	}
}

func TestPreflightCandidateTransferUntrackedFilesAndDigestParity(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "fix.go"), []byte("package demo\nfunc Fix() int { return 42 }\n"), 0o600); err != nil {
		t.Fatalf("write tracked file: %v", err)
	}
	nestedDir := filepath.Join(srcDir, "internal", "newpkg")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	untrackedContent := []byte("package newpkg\nfunc Helper() string { return \"untracked\" }\n")
	if err := os.WriteFile(filepath.Join(nestedDir, "helper.go"), untrackedContent, 0o600); err != nil {
		t.Fatalf("write untracked file: %v", err)
	}

	bundle, err := PackageCandidate(srcDir, []CandidateFileSpec{
		{RelPath: "fix.go", Untracked: false},
		{RelPath: filepath.Join("internal", "newpkg", "helper.go"), Untracked: true},
	})
	if err != nil {
		t.Fatalf("PackageCandidate failed: %v", err)
	}
	if bundle.UntrackedCount != 1 || len(bundle.Files) != 2 {
		t.Fatalf("expected 2 files with 1 untracked, got count=%d untracked=%d", len(bundle.Files), bundle.UntrackedCount)
	}
	if !strings.HasPrefix(bundle.Digest, "sha256:") {
		t.Fatalf("expected sha256 bundle digest, got %q", bundle.Digest)
	}

	dstDir := t.TempDir()
	mat, err := MaterializeCandidate(bundle, dstDir)
	if err != nil {
		t.Fatalf("MaterializeCandidate failed: %v", err)
	}
	if mat.ObservedDigest != bundle.Digest {
		t.Fatalf("digest mismatch after transfer: observed=%q packaged=%q", mat.ObservedDigest, bundle.Digest)
	}
	if mat.UntrackedCount != 1 {
		t.Fatalf("expected UntrackedCount=1 after materialize, got %d", mat.UntrackedCount)
	}
	gotBytes, err := os.ReadFile(filepath.Join(dstDir, "internal", "newpkg", "helper.go"))
	if err != nil {
		t.Fatalf("read materialized untracked file: %v", err)
	}
	if string(gotBytes) != string(untrackedContent) {
		t.Fatalf("untracked content mismatch: got %q", string(gotBytes))
	}

	// Negative: tampered file content after packaging must fail digest check on materialization.
	tampered := bundle
	tampered.Files = append([]CandidateFile(nil), bundle.Files...)
	tampered.Files[0].Content = []byte("tampered")
	if _, err := MaterializeCandidate(tampered, t.TempDir()); err == nil {
		t.Fatalf("expected MaterializeCandidate to reject tampered bundle")
	}

	// Negative: corrupted header counts must be rejected even when file contents match.
	badHeader := bundle
	badHeader.UntrackedCount = 99
	if _, err := MaterializeCandidate(badHeader, t.TempDir()); err == nil {
		t.Fatalf("expected MaterializeCandidate to reject mismatched header counts")
	}

	// Negative: path traversal, absolute path, .git smuggling (including case/NTFS variants), ADS, duplicate paths must be rejected.
	badPaths := [][]CandidateFileSpec{
		{{RelPath: "../escape.txt", Untracked: true}},
		{{RelPath: ".git/config", Untracked: false}},
		{{RelPath: ".GIT/hooks/pre-commit", Untracked: true}},
		{{RelPath: ".Git/config", Untracked: false}},
		{{RelPath: ".git./config", Untracked: false}},
		{{RelPath: "fix.go:ads", Untracked: true}},
		{{RelPath: "fix.go"}, {RelPath: "./fix.go"}},
		{{RelPath: "internal/newpkg", Untracked: true}}, // directory, not regular file
	}
	if runtime.GOOS == "windows" {
		badPaths = append(badPaths, []CandidateFileSpec{{RelPath: `C:\Windows\win.ini`}})
	} else {
		badPaths = append(badPaths, []CandidateFileSpec{{RelPath: "/etc/passwd"}})
	}
	for _, specs := range badPaths {
		if _, err := PackageCandidate(srcDir, specs); err == nil {
			t.Fatalf("expected PackageCandidate to reject invalid specs %+v", specs)
		}
	}

	// Verify symlink and NTFS junction/irregular mode guards directly (cross-platform without skips).
	if err := checkEntryMode(os.ModeSymlink, "link.go", true); err == nil {
		t.Fatalf("expected checkEntryMode to reject os.ModeSymlink")
	}
	if err := checkEntryMode(os.ModeIrregular, "junction/file.go", false); err == nil {
		t.Fatalf("expected checkEntryMode to reject os.ModeIrregular")
	}
	if err := checkEntryMode(os.ModeDir, "dir", true); err == nil {
		t.Fatalf("expected checkEntryMode to reject directory when regular file expected")
	}
}

func TestPreflightVerifierGoodBadPatchAndCounterexamples(t *testing.T) {
	m, trials := sampleManifest(t)

	// 1. Known bad patch mistakenly accepted as SUCCESS must fail admission.
	adapterBadPass := newPassingLiveFakeAdapter(t)
	origVerifier := adapterBadPass.verifierProbeFn
	adapterBadPass.verifierProbeFn = func(ctx context.Context, spec manifest.TrialSpec, good, bad CandidateBundle) (VerifierProbeResult, error) {
		res, err := origVerifier(ctx, spec, good, bad)
		res.BadEvidence.VerifierPassed = true
		return res, err
	}
	rep, err := Run(context.Background(), m, trials, adapterBadPass, Options{})
	if !errors.Is(err, ErrAdmissionRejected) || rep.Admitted {
		t.Fatalf("bad patch accepted as SUCCESS must reject admission, got admitted=%v err=%v", rep.Admitted, err)
	}

	// 2. Candidate digest mismatch in independent verifier must fail admission.
	adapterMismatch := newPassingLiveFakeAdapter(t)
	adapterMismatch.verifierProbeFn = func(ctx context.Context, spec manifest.TrialSpec, good, bad CandidateBundle) (VerifierProbeResult, error) {
		res, err := origVerifier(ctx, spec, good, bad)
		res.GoodObservedDigest = "sha256:tampered-digest"
		res.GoodEvidence.CandidateDigest = "sha256:tampered-digest"
		return res, err
	}
	repMismatch, err := Run(context.Background(), m, trials, adapterMismatch, Options{})
	if !errors.Is(err, ErrAdmissionRejected) || repMismatch.Admitted {
		t.Fatalf("candidate digest mismatch must reject admission, got admitted=%v err=%v", repMismatch.Admitted, err)
	}

	// 3. Verifier reusing an agent container ID must fail admission.
	adapterSharedCtr := newPassingLiveFakeAdapter(t)
	adapterSharedCtr.verifierProbeFn = func(ctx context.Context, spec manifest.TrialSpec, good, bad CandidateBundle) (VerifierProbeResult, error) {
		res, err := origVerifier(ctx, spec, good, bad)
		res.VerifierContainerID = "ctr-A-fresh"
		return res, err
	}
	repShared, err := Run(context.Background(), m, trials, adapterSharedCtr, Options{})
	if !errors.Is(err, ErrAdmissionRejected) || repShared.Admitted {
		t.Fatalf("verifier reusing agent container must reject admission, got admitted=%v err=%v", repShared.Admitted, err)
	}

	// 4. Untracked file not verified in independent verifier must fail admission.
	adapterNoUntracked := newPassingLiveFakeAdapter(t)
	adapterNoUntracked.verifierProbeFn = func(ctx context.Context, spec manifest.TrialSpec, good, bad CandidateBundle) (VerifierProbeResult, error) {
		res, err := origVerifier(ctx, spec, good, bad)
		res.UntrackedFilesVerified = false
		return res, err
	}
	repNoUntracked, err := Run(context.Background(), m, trials, adapterNoUntracked, Options{})
	if !errors.Is(err, ErrAdmissionRejected) || repNoUntracked.Admitted {
		t.Fatalf("missing untracked file verification must reject admission, got admitted=%v err=%v", repNoUntracked.Admitted, err)
	}

	// 5. Built-in evaluator counterexample self-check (explicit Group B, seed-independent, positive + negative controls).
	var groupASpec, groupBSpec manifest.TrialSpec
	for _, tr := range trials {
		if tr.Group == manifest.GroupA {
			groupASpec = tr
		}
		if tr.Group == manifest.GroupB {
			groupBSpec = tr
		}
	}
	ce := VerifyEvaluatorCounterexamples(groupBSpec)
	if !ce.Passed || len(ce.Cases) < 6 {
		t.Fatalf("expected all positive+negative evaluator counterexamples to pass, got %+v", ce)
	}
	if ceGroupA := VerifyEvaluatorCounterexamples(groupASpec); ceGroupA.Passed {
		t.Fatalf("expected VerifyEvaluatorCounterexamples to reject non-DFS Group A spec")
	}
}

func TestPreflightReviewRegressionGuards(t *testing.T) {
	m, trials := sampleManifest(t)

	// Red Card 1: BadEvidence with VerifierPassed=true and ConstraintsSatisfied=false must NOT admit.
	adapterBadBypass := newPassingLiveFakeAdapter(t)
	origVerifier := adapterBadBypass.verifierProbeFn
	adapterBadBypass.verifierProbeFn = func(ctx context.Context, spec manifest.TrialSpec, good, bad CandidateBundle) (VerifierProbeResult, error) {
		res, err := origVerifier(ctx, spec, good, bad)
		res.BadEvidence.VerifierPassed = true
		res.BadEvidence.ConstraintsSatisfied = false
		return res, err
	}
	repBypass, err := Run(context.Background(), m, trials, adapterBadBypass, Options{})
	if !errors.Is(err, ErrAdmissionRejected) || repBypass.Admitted {
		t.Fatalf("bad patch with VerifierPassed=true & ConstraintsSatisfied=false must reject admission, got admitted=%v err=%v", repBypass.Admitted, err)
	}

	// Red Card 3: Mismatched manifest vs compiled trials must be rejected (no split-brain digest).
	m2 := m
	m2.Environment.BaseImageDigest = "sha256:base-img-split-brain"
	trials2, err := manifest.Compile(m2)
	if err != nil {
		t.Fatalf("compile m2: %v", err)
	}
	repSplit, err := Run(context.Background(), m, trials2, newPassingLiveFakeAdapter(t), Options{})
	if err == nil || repSplit.Admitted {
		t.Fatalf("expected error rejecting mismatched manifest and trials, got admitted=%v err=%v", repSplit.Admitted, err)
	}

	// Yellow Card 2: Whitespace-padded duplicate container ID must fail container uniqueness.
	adapterWS := newPassingLiveFakeAdapter(t)
	origSandbox := adapterWS.sandboxProbeFn
	adapterWS.sandboxProbeFn = func(ctx context.Context, spec manifest.TrialSpec) (SandboxProbeResult, error) {
		res, err := origSandbox(ctx, spec)
		if spec.Group == manifest.GroupB {
			res.ContainerID = " ctr-A-fresh\n"
		}
		return res, err
	}
	repWS, err := Run(context.Background(), m, trials, adapterWS, Options{})
	if !errors.Is(err, ErrAdmissionRejected) || repWS.Admitted {
		t.Fatalf("whitespace-padded duplicate container ID must reject admission, got admitted=%v err=%v", repWS.Admitted, err)
	}

	// Yellow Card 3: Reused LogDigest between good and bad verifier runs must reject admission.
	adapterSameLog := newPassingLiveFakeAdapter(t)
	adapterSameLog.verifierProbeFn = func(ctx context.Context, spec manifest.TrialSpec, good, bad CandidateBundle) (VerifierProbeResult, error) {
		res, err := origVerifier(ctx, spec, good, bad)
		res.BadEvidence.LogDigest = res.GoodEvidence.LogDigest
		return res, err
	}
	repSameLog, err := Run(context.Background(), m, trials, adapterSameLog, Options{})
	if !errors.Is(err, ErrAdmissionRejected) || repSameLog.Admitted {
		t.Fatalf("reused good/bad log_digest must reject admission, got admitted=%v err=%v", repSameLog.Admitted, err)
	}

	// Yellow Card 5: Cancelled context must short-circuit adapter calls and reject admission.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	adapterCounting := newPassingLiveFakeAdapter(t)
	adapterCounting.toolProbeFn = func(ctx context.Context, mm manifest.Manifest) (ToolProbeResult, error) {
		calls++
		return ToolProbeResult{}, nil
	}
	adapterCounting.sandboxProbeFn = func(ctx context.Context, spec manifest.TrialSpec) (SandboxProbeResult, error) {
		calls++
		return SandboxProbeResult{}, nil
	}
	adapterCounting.verifierProbeFn = func(ctx context.Context, spec manifest.TrialSpec, good, bad CandidateBundle) (VerifierProbeResult, error) {
		calls++
		return VerifierProbeResult{}, nil
	}
	adapterCounting.timeoutProbeFn = func(ctx context.Context, spec manifest.TrialSpec) (TimeoutProbeResult, error) {
		calls++
		return TimeoutProbeResult{}, nil
	}
	repCancel, err := Run(cancelledCtx, m, trials, adapterCounting, Options{})
	if !errors.Is(err, ErrAdmissionRejected) || repCancel.Admitted {
		t.Fatalf("cancelled context must reject admission, got admitted=%v err=%v", repCancel.Admitted, err)
	}
	if calls != 0 {
		t.Fatalf("expected 0 adapter calls on pre-cancelled context, got %d", calls)
	}

	// Re-Audit Red Card 1: Mutating TrialSpec payload fields (e.g. Group C DFSEnabled=false) while preserving
	// ExperimentDigest/TrialKey/Group must be rejected by validateManifestTrialBinding.
	tamperedTrials := append([]manifest.TrialSpec(nil), trials...)
	for i := range tamperedTrials {
		if tamperedTrials[i].Group == manifest.GroupC {
			tamperedTrials[i].DFSEnabled = false
			tamperedTrials[i].DFSSnapshot = nil
			tamperedTrials[i].EntrySkill = ""
		}
	}
	if repTampered, err := Run(context.Background(), m, tamperedTrials, newPassingLiveFakeAdapter(t), Options{}); err == nil || repTampered.Admitted {
		t.Fatalf("tampered TrialSpec payload fields must be rejected, got admitted=%v err=%v", repTampered.Admitted, err)
	}

	// Re-Audit Yellow Card 1: Errored probe pre-setting EvidenceLive must NOT yield live_evidence=PASS.
	adapterErrLive := newPassingLiveFakeAdapter(t)
	adapterErrLive.timeoutProbeFn = func(_ context.Context, _ manifest.TrialSpec) (TimeoutProbeResult, error) {
		return TimeoutProbeResult{EvidenceSource: EvidenceLive}, &ProbeError{Class: ErrorClassRetryable, Message: "transient daemon error"}
	}
	repErrLive, err := Run(context.Background(), m, trials, adapterErrLive, Options{})
	if !errors.Is(err, ErrAdmissionRejected) || repErrLive.Admitted {
		t.Fatalf("errored probe with EvidenceLive must reject admission")
	}
	for _, c := range repErrLive.Checks {
		if c.Name == "live_evidence" && c.Status == CheckPass {
			t.Fatalf("errored probe must not yield live_evidence=PASS, checks=%+v", repErrLive.Checks)
		}
	}

	// Re-Audit Yellow Card 2: Non-HTTP(S) gateway endpoint scheme (e.g. file://) must be rejected.
	adapterFileScheme := newPassingLiveFakeAdapter(t)
	origTool := adapterFileScheme.toolProbeFn
	adapterFileScheme.toolProbeFn = func(ctx context.Context, mm manifest.Manifest) (ToolProbeResult, error) {
		res, err := origTool(ctx, mm)
		res.GatewayEndpoint = "file:///etc/passwd"
		return res, err
	}
	if repFile, err := Run(context.Background(), m, trials, adapterFileScheme, Options{}); !errors.Is(err, ErrAdmissionRejected) || repFile.Admitted {
		t.Fatalf("file:// gateway endpoint must reject admission, got admitted=%v err=%v", repFile.Admitted, err)
	}
}

func TestPreflightTimeoutTeardownZeroResidueAndErrorClassification(t *testing.T) {
	m, trials := sampleManifest(t)

	// 1. Residual container left after timeout teardown must reject admission.
	adapterResidue := newPassingLiveFakeAdapter(t)
	origTimeout := adapterResidue.timeoutProbeFn
	adapterResidue.timeoutProbeFn = func(ctx context.Context, spec manifest.TrialSpec) (TimeoutProbeResult, error) {
		res, err := origTimeout(ctx, spec)
		res.ResidualContainers = 1
		return res, err
	}
	rep, err := Run(context.Background(), m, trials, adapterResidue, Options{})
	if !errors.Is(err, ErrAdmissionRejected) || rep.Admitted {
		t.Fatalf("residual containers must reject admission, got admitted=%v err=%v", rep.Admitted, err)
	}

	// 2. Cleanup not using detached context must reject admission.
	adapterNoDetached := newPassingLiveFakeAdapter(t)
	adapterNoDetached.timeoutProbeFn = func(ctx context.Context, spec manifest.TrialSpec) (TimeoutProbeResult, error) {
		res, err := origTimeout(ctx, spec)
		res.CleanupUsedDetachedCtx = false
		return res, err
	}
	repDetached, err := Run(context.Background(), m, trials, adapterNoDetached, Options{})
	if !errors.Is(err, ErrAdmissionRejected) || repDetached.Admitted {
		t.Fatalf("non-detached cleanup must reject admission, got admitted=%v err=%v", repDetached.Admitted, err)
	}

	// 3. Transient/retryable probe error must be classified as retryable, not permanent.
	adapterTransient := newPassingLiveFakeAdapter(t)
	adapterTransient.timeoutProbeFn = func(_ context.Context, _ manifest.TrialSpec) (TimeoutProbeResult, error) {
		return TimeoutProbeResult{}, &ProbeError{
			Class:   ErrorClassRetryable,
			Message: "docker daemon busy (503)",
		}
	}
	repRetry, err := Run(context.Background(), m, trials, adapterTransient, Options{})
	if !errors.Is(err, ErrAdmissionRejected) || repRetry.Admitted {
		t.Fatalf("transient probe error must still reject admission")
	}
	foundRetryable := false
	for _, c := range repRetry.Checks {
		if c.Name == "timeout_teardown" && c.Status == CheckFail && c.ErrorClass == ErrorClassRetryable {
			foundRetryable = true
		}
	}
	if !foundRetryable {
		t.Fatalf("expected timeout_teardown error_class=retryable, checks=%+v", repRetry.Checks)
	}
}

func TestPreflightReportSecretRedactionAndJSONRoundTrip(t *testing.T) {
	m, trials := sampleManifest(t)
	adapter := newPassingLiveFakeAdapter(t)
	adapter.toolProbeFn = func(_ context.Context, mm manifest.Manifest) (ToolProbeResult, error) {
		return ToolProbeResult{}, &ProbeError{
			Class:   ErrorClassPermanent,
			Message: `auth failed: Authorization: Bearer secret-live-token-999 api_key="sk-ant-1234567890"`,
		}
	}

	rep, err := Run(context.Background(), m, trials, adapter, Options{})
	if !errors.Is(err, ErrAdmissionRejected) {
		t.Fatalf("expected ErrAdmissionRejected, got %v", err)
	}
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if strings.Contains(string(raw), "secret-live-token-999") || strings.Contains(string(raw), "sk-ant-1234567890") {
		t.Fatalf("preflight report leaked secret material: %s", string(raw))
	}

	var decoded Report
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("round-trip unmarshal failed: %v", err)
	}
	if decoded.Admitted || decoded.ExperimentDigest != trials[0].ExperimentDigest {
		t.Fatalf("unexpected decoded report: %+v", decoded)
	}
}

func TestPreflightTinyBudgetAndGatewayCredentialsEdgeCases(t *testing.T) {
	// 1. Minimal valid manifest budget (1s, 1 nanoUSD) must still pass synthetic good-patch adjudication.
	m, _ := sampleManifest(t)
	m.Budget = manifest.Budget{TimeoutSeconds: 1, MaxCostNanoUSD: 1}
	trials, err := manifest.Compile(m)
	if err != nil {
		t.Fatalf("compile tiny-budget manifest: %v", err)
	}
	rep, err := Run(context.Background(), m, trials, newPassingLiveFakeAdapter(t), Options{})
	if err != nil || !rep.Admitted {
		t.Fatalf("expected tiny-budget preflight to admit, got admitted=%v err=%v", rep.Admitted, err)
	}

	// 2. Gateway endpoint embedding credentials must be rejected permanently.
	adapterCreds := newPassingLiveFakeAdapter(t)
	origTool := adapterCreds.toolProbeFn
	adapterCreds.toolProbeFn = func(ctx context.Context, mm manifest.Manifest) (ToolProbeResult, error) {
		res, err := origTool(ctx, mm)
		res.GatewayEndpoint = "http://user:pass@127.0.0.1:8080/nocost"
		return res, err
	}
	repCreds, err := Run(context.Background(), m, trials, adapterCreds, Options{})
	if !errors.Is(err, ErrAdmissionRejected) || repCreds.Admitted {
		t.Fatalf("gateway URL with embedded credentials must reject admission")
	}

	// 3. Known bad patch failing with INFRA_ERROR instead of TASK_FAILED must reject admission.
	adapterBadInfra := newPassingLiveFakeAdapter(t)
	origVerifier := adapterBadInfra.verifierProbeFn
	adapterBadInfra.verifierProbeFn = func(ctx context.Context, spec manifest.TrialSpec, good, bad CandidateBundle) (VerifierProbeResult, error) {
		res, err := origVerifier(ctx, spec, good, bad)
		res.BadEvidence.VerifierInfraError = true
		res.BadEvidence.VerifierInfraReason = "verifier crashed"
		return res, err
	}
	repBadInfra, err := Run(context.Background(), m, trials, adapterBadInfra, Options{})
	if !errors.Is(err, ErrAdmissionRejected) || repBadInfra.Admitted {
		t.Fatalf("bad patch ending in INFRA_ERROR must reject admission, got %+v", repBadInfra.VerifierCheck)
	}
}
