package preflight

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"dfs-eval/internal/budget"
	"dfs-eval/internal/manifest"
	"dfs-eval/internal/runner"
	"dfs-eval/internal/verdict"
)

// Options configures deterministic clock injection for preflight runs.
type Options struct {
	Now func() time.Time
}

// CheckResult records one named preflight gate result.
type CheckResult struct {
	Name       string      `json:"name"`
	Status     CheckStatus `json:"status"`
	ErrorClass ErrorClass  `json:"error_class,omitempty"`
	Detail     string      `json:"detail,omitempty"`
	Digest     string      `json:"digest,omitempty"`
}

// GroupPreflightSummary summarizes per-group container rebuild and isolation status.
type GroupPreflightSummary struct {
	Group              manifest.Group `json:"group"`
	ContainerID        string         `json:"container_id,omitempty"`
	SandboxDigest      string         `json:"sandbox_digest,omitempty"`
	AttestationPassed  bool           `json:"attestation_passed"`
	IsolationClean     bool           `json:"isolation_clean"`
	SkillCapable       bool           `json:"skill_capable"`
	GateBlockedCapable bool           `json:"gate_blocked_capable"`
	FailureReason      string         `json:"failure_reason,omitempty"`
}

// VerifierPreflightSummary summarizes independent verifier transfer and good/bad patch results.
type VerifierPreflightSummary struct {
	VerifierContainerID    string         `json:"verifier_container_id,omitempty"`
	VerifierSandboxDigest  string         `json:"verifier_sandbox_digest,omitempty"`
	GoodBundleDigest       string         `json:"good_bundle_digest,omitempty"`
	GoodObservedDigest     string         `json:"good_observed_digest,omitempty"`
	GoodVerdict            verdict.Status `json:"good_verdict,omitempty"`
	BadBundleDigest        string         `json:"bad_bundle_digest,omitempty"`
	BadObservedDigest      string         `json:"bad_observed_digest,omitempty"`
	BadVerdict             verdict.Status `json:"bad_verdict,omitempty"`
	UntrackedFilesVerified bool           `json:"untracked_files_verified"`
	CounterexamplesPassed  bool           `json:"counterexamples_passed"`
}

// TimeoutPreflightSummary summarizes timeout teardown and residual-state verification.
type TimeoutPreflightSummary struct {
	ContainerID            string            `json:"container_id,omitempty"`
	Outcome                runner.RunOutcome `json:"outcome,omitempty"`
	CleanupPerformed       bool              `json:"cleanup_performed"`
	CleanupUsedDetachedCtx bool              `json:"cleanup_used_detached_ctx"`
	ResidualCount          int               `json:"residual_count"`
}

// CounterexampleCase captures one negative-control self-check of the M2-M4 evaluator.
type CounterexampleCase struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail,omitempty"`
}

// CounterexampleReport summarizes all evaluator negative-control checks.
type CounterexampleReport struct {
	Passed bool                 `json:"passed"`
	Cases  []CounterexampleCase `json:"cases"`
}

// Report is the environment-bound M6 admission report emitted by `dfs-eval preflight`.
type Report struct {
	BundlePins        map[string]string                        `json:"bundle_pins,omitempty"`
	SchemaVersion     string                                   `json:"schema_version"`
	ExperimentDigest  string                                   `json:"experiment_digest"`
	EnvironmentDigest string                                   `json:"environment_digest"`
	Admitted          bool                                     `json:"admitted"`
	EvidenceSource    EvidenceSource                           `json:"evidence_source"`
	VerifiedAt        time.Time                                `json:"verified_at"`
	Checks            []CheckResult                            `json:"checks"`
	GroupAttestations map[manifest.Group]GroupPreflightSummary `json:"group_attestations"`
	VerifierCheck     VerifierPreflightSummary                 `json:"verifier_check"`
	TimeoutCheck      TimeoutPreflightSummary                  `json:"timeout_check"`
	Counterexamples   CounterexampleReport                     `json:"counterexamples"`
	FailureReasons    []string                                 `json:"failure_reasons,omitempty"`
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`sk-(?:ant-|proj-|live-|test-)?[A-Za-z0-9_-]{8,}`),
	regexp.MustCompile(`ghp_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`AIza[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
	regexp.MustCompile(`Bearer\s+[A-Za-z0-9._-]{12,}`),
	regexp.MustCompile(`(?i)(?:API_KEY|SECRET_KEY|ACCESS_TOKEN|MAGPIE_API_KEY)\s*[:=]\s*(?:"(?:\\.|[^"\\\r\n])+"|'(?:\\.|[^'\\\r\n])+'|[^\s"']+)`),
}

// Run executes the M6 preflight admission pipeline against adapter and returns an environment-bound Report.
func Run(ctx context.Context, m manifest.Manifest, trials []manifest.TrialSpec, adapter Adapter, opts Options) (Report, error) {
	if len(trials) == 0 {
		return Report{}, errors.New("preflight requires at least one compiled trial")
	}
	if adapter == nil {
		adapter = UnconfiguredAdapter{}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	expectedTrials, err := validateManifestTrialBinding(m, trials)
	if err != nil {
		return Report{}, err
	}

	groupSpecs, err := selectGroupRepresentatives(expectedTrials)
	if err != nil {
		return Report{}, err
	}

	rep := Report{
		SchemaVersion:     "v1",
		ExperimentDigest:  trials[0].ExperimentDigest,
		VerifiedAt:        nowFn().UTC(),
		GroupAttestations: make(map[manifest.Group]GroupPreflightSummary, 3),
	}

	var sources []EvidenceSource
	var liveDigestsMissing []string
	seenContainers := make(map[string]string, 5)

	// 1. Tool & capability probe.
	var toolRes ToolProbeResult
	var toolErr error
	if ctx.Err() != nil {
		toolErr = ctx.Err()
	} else {
		toolRes, toolErr = adapter.ProbeTools(ctx, m)
	}
	sources = append(sources, normalizeSource(toolRes.EvidenceSource, toolErr))
	if toolErr == nil && toolRes.EvidenceSource == EvidenceLive && strings.TrimSpace(toolRes.ProbeDigest) == "" {
		liveDigestsMissing = append(liveDigestsMissing, "tool_probe digest missing")
	}
	rep.recordCheck(evaluateToolProbe(m, toolRes, toolErr))

	// 2. Per-group container rebuild, runner.Attest, isolation, and harmless-marker checks.
	sandboxDigests := make(map[manifest.Group]string, 3)
	for _, grp := range []manifest.Group{manifest.GroupA, manifest.GroupB, manifest.GroupC} {
		spec := groupSpecs[grp]
		var sbxRes SandboxProbeResult
		var sbxErr error
		if ctx.Err() != nil {
			sbxErr = ctx.Err()
		} else {
			sbxRes, sbxErr = adapter.ProbeSandbox(ctx, spec)
		}
		sources = append(sources, normalizeSource(sbxRes.EvidenceSource, sbxErr))
		if sbxErr == nil && sbxRes.EvidenceSource == EvidenceLive {
			if strings.TrimSpace(sbxRes.ContainerID) == "" || strings.TrimSpace(sbxRes.SandboxDigest) == "" {
				liveDigestsMissing = append(liveDigestsMissing, fmt.Sprintf("group %s missing container_id or sandbox_digest", grp))
			}
		}
		summary, chk := evaluateSandboxProbe(spec, sbxRes, sbxErr, seenContainers)
		rep.GroupAttestations[grp] = summary
		sandboxDigests[grp] = sbxRes.SandboxDigest
		rep.recordCheck(chk)
	}

	// 3. Independent verifier good/bad patch & untracked file transfer check.
	goodBundle, badBundle, bundleErr := BuildSyntheticProbeBundles()
	if bundleErr != nil {
		return Report{}, bundleErr
	}
	var verRes VerifierProbeResult
	var verErr error
	if ctx.Err() != nil {
		verErr = ctx.Err()
	} else {
		verRes, verErr = adapter.ProbeVerifier(ctx, groupSpecs[manifest.GroupB], goodBundle, badBundle)
	}
	sources = append(sources, normalizeSource(verRes.EvidenceSource, verErr))
	if verErr == nil && verRes.EvidenceSource == EvidenceLive {
		if strings.TrimSpace(verRes.VerifierContainerID) == "" || strings.TrimSpace(verRes.VerifierSandboxDigest) == "" {
			liveDigestsMissing = append(liveDigestsMissing, "verifier missing container_id or sandbox_digest")
		}
	}
	verSummary, verChk := evaluateVerifierProbe(groupSpecs[manifest.GroupB], goodBundle, badBundle, verRes, verErr, seenContainers)
	rep.VerifierCheck = verSummary
	rep.recordCheck(verChk)

	// 4. Built-in M2-M4 negative counterexample self-check (ADR-0001:127-128).
	ceReport := VerifyEvaluatorCounterexamples(groupSpecs[manifest.GroupB])
	rep.Counterexamples = ceReport
	rep.VerifierCheck.CounterexamplesPassed = ceReport.Passed
	if ceReport.Passed {
		rep.recordCheck(CheckResult{
			Name:   "evaluator_counterexamples",
			Status: CheckPass,
			Detail: fmt.Sprintf("%d negative controls rejected", len(ceReport.Cases)),
		})
	} else {
		rep.recordCheck(CheckResult{
			Name:       "evaluator_counterexamples",
			Status:     CheckFail,
			ErrorClass: ErrorClassPermanent,
			Detail:     "evaluator counterexample failed to reject invalid sample",
		})
	}

	// 5. Controlled timeout teardown & zero-residue check.
	var toRes TimeoutProbeResult
	var toErr error
	if ctx.Err() != nil {
		toErr = ctx.Err()
	} else {
		toRes, toErr = adapter.ProbeTimeout(ctx, groupSpecs[manifest.GroupA])
	}
	sources = append(sources, normalizeSource(toRes.EvidenceSource, toErr))
	if toErr == nil && toRes.EvidenceSource == EvidenceLive {
		if strings.TrimSpace(toRes.ContainerID) == "" || strings.TrimSpace(toRes.ProbeDigest) == "" {
			liveDigestsMissing = append(liveDigestsMissing, "timeout_probe missing container_id or probe_digest")
		}
	}
	toSummary, toChk := evaluateTimeoutProbe(toRes, toErr, seenContainers)
	rep.TimeoutCheck = toSummary
	rep.recordCheck(toChk)

	// 6. Live evidence gate: offline/simulated or digest-less evidence can NEVER grant admission.
	rep.EvidenceSource = aggregateEvidenceSource(sources)
	rep.recordCheck(evaluateLiveEvidenceGate(rep.EvidenceSource, liveDigestsMissing))

	// 7. Bind EnvironmentDigest to frozen manifest specs + observed live environment digests.
	envDigest, err := computeEnvironmentDigest(m, toolRes, sandboxDigests, verRes, toRes)
	if err != nil {
		return Report{}, err
	}
	rep.EnvironmentDigest = envDigest

	rep.finalize()
	if !rep.Admitted {
		return rep, fmt.Errorf("%w: %s", ErrAdmissionRejected, strings.Join(rep.FailureReasons, "; "))
	}
	return rep, nil
}

// VerifyEvaluatorCounterexamples proves M2-M4 accept valid baselines and never misclassify
// missing skills, mismatched candidates, empty test runs, or missing usage as SUCCESS (ADR-0001:127-128).
func VerifyEvaluatorCounterexamples(spec manifest.TrialSpec) CounterexampleReport {
	if !spec.DFSEnabled {
		return CounterexampleReport{
			Passed: false,
			Cases: []CounterexampleCase{
				{Name: "dfs_enabled_spec", Passed: false, Detail: "counterexample verification requires a DFS-enabled trial spec"},
			},
		}
	}

	cases := make([]CounterexampleCase, 0, 6)

	// Positive baselines prove the evaluator accepts valid inputs before negative mutations are applied.
	validObs := runner.DefaultObservation(spec)
	if spec.Group == manifest.GroupC && spec.EntrySkill != "" && !slices.Contains(validObs.SkillsLoaded, spec.EntrySkill) {
		validObs.SkillsLoaded = append(validObs.SkillsLoaded, spec.EntrySkill)
	}
	baseAttestErr := runner.Attest(spec, validObs)
	cases = append(cases, CounterexampleCase{
		Name:   "baseline_attest_valid",
		Passed: baseAttestErr == nil,
		Detail: errDetail(baseAttestErr, "valid observation attested"),
	})

	// 1. Missing DFS skill in Group B/C must fail Attest.
	obsNoSkill := runner.DefaultObservation(spec)
	obsNoSkill.SkillsLoaded = nil
	attestErr := runner.Attest(spec, obsNoSkill)
	cases = append(cases, CounterexampleCase{
		Name:   "missing_dfs_skill",
		Passed: attestErr != nil,
		Detail: errDetail(attestErr, "Attest unexpectedly passed without loaded skills"),
	})

	baseRec, baseSet, baseEv, baseErr := baselineValidDecisionInputs(spec, "sha256:cand-expected")
	if baseErr != nil {
		return CounterexampleReport{
			Passed: false,
			Cases:  append(cases, CounterexampleCase{Name: "baseline_settlement", Passed: false, Detail: baseErr.Error()}),
		}
	}
	vValid := verdict.Decide(spec, baseRec, baseSet, baseEv)
	cases = append(cases, CounterexampleCase{
		Name:   "baseline_decide_valid",
		Passed: vValid.Status == verdict.StatusSuccess,
		Detail: fmt.Sprintf("status=%s reason=%s", vValid.Status, vValid.PrimaryReason),
	})

	// 2. Mismatched candidate digest must yield INFRA_ERROR (never SUCCESS).
	evMismatch := baseEv
	evMismatch.CandidateDigest = "sha256:cand-wrong"
	vMismatch := verdict.Decide(spec, baseRec, baseSet, evMismatch)
	cases = append(cases, CounterexampleCase{
		Name:   "mismatched_candidate",
		Passed: vMismatch.Status == verdict.StatusInfraError,
		Detail: fmt.Sprintf("status=%s reason=%s", vMismatch.Status, vMismatch.PrimaryReason),
	})

	// 3. Empty test run must yield INFRA_ERROR (never SUCCESS).
	evEmpty := baseEv
	evEmpty.EmptyRun = true
	evEmpty.TotalExecuted = 0
	evEmpty.ExecutedCases = nil
	vEmpty := verdict.Decide(spec, baseRec, baseSet, evEmpty)
	cases = append(cases, CounterexampleCase{
		Name:   "empty_test_run",
		Passed: vEmpty.Status == verdict.StatusInfraError,
		Detail: fmt.Sprintf("status=%s reason=%s", vEmpty.Status, vEmpty.PrimaryReason),
	})

	// 4. Missing usage must yield INFRA_ERROR (never SUCCESS).
	incompleteSet, setErr := budget.Settle(spec, []budget.UsageEvent{
		{
			TrialKey:     spec.TrialKey,
			RequestID:    "ce-req-1",
			Stage:        budget.StageAgent,
			ModelID:      spec.Model.ModelID,
			MissingUsage: true,
			DurationMS:   100,
		},
	})
	vMissingUsage := verdict.Decide(spec, baseRec, incompleteSet, baseEv)
	cases = append(cases, CounterexampleCase{
		Name:   "missing_usage",
		Passed: setErr == nil && !incompleteSet.UsageComplete && vMissingUsage.Status == verdict.StatusInfraError,
		Detail: fmt.Sprintf("status=%s reason=%s", vMissingUsage.Status, vMissingUsage.PrimaryReason),
	})

	allPassed := true
	for _, c := range cases {
		if !c.Passed {
			allPassed = false
			break
		}
	}
	return CounterexampleReport{Passed: allPassed, Cases: cases}
}

func validateManifestTrialBinding(m manifest.Manifest, trials []manifest.TrialSpec) ([]manifest.TrialSpec, error) {
	expected, err := manifest.Compile(m)
	if err != nil {
		return nil, fmt.Errorf("compile manifest for preflight binding: %w", err)
	}
	if len(trials) != len(expected) {
		return nil, fmt.Errorf("manifest/trials mismatch: manifest compiles to %d trials, got %d", len(expected), len(trials))
	}
	for i := range trials {
		if !trialSpecEqual(trials[i], expected[i]) {
			return nil, fmt.Errorf("manifest/trials payload drift at index %d (trial_key=%q group=%s)", i, expected[i].TrialKey, expected[i].Group)
		}
	}
	return expected, nil
}

func trialSpecEqual(a, b manifest.TrialSpec) bool {
	return a.ExperimentDigest == b.ExperimentDigest &&
		a.TaskDigest == b.TaskDigest &&
		a.TaskID == b.TaskID &&
		a.Group == b.Group &&
		a.Repeat == b.Repeat &&
		a.TrialKey == b.TrialKey &&
		a.Seed == b.Seed &&
		slices.Equal(a.GroupOrder, b.GroupOrder) &&
		a.OrderPosition == b.OrderPosition &&
		a.SequenceIndex == b.SequenceIndex &&
		a.BaselineSHA == b.BaselineSHA &&
		a.PromptDigest == b.PromptDigest &&
		a.Model == b.Model &&
		envSpecEqual(a.Environment, b.Environment) &&
		a.DFSEnabled == b.DFSEnabled &&
		dfsSnapshotEqual(a.DFSSnapshot, b.DFSSnapshot) &&
		a.EntrySkill == b.EntrySkill &&
		a.Budget == b.Budget &&
		a.PriceTable == b.PriceTable &&
		a.Verifier == b.Verifier &&
		slices.Equal(a.HardConstraints, b.HardConstraints) &&
		slices.Equal(a.ExistingTests, b.ExistingTests)
}

func envSpecEqual(a, b manifest.EnvironmentSpec) bool {
	return a.BaseImageDigest == b.BaseImageDigest &&
		a.InstructionsDigest == b.InstructionsDigest &&
		slices.Equal(a.Tools, b.Tools) &&
		slices.Equal(a.Permissions, b.Permissions)
}

func dfsSnapshotEqual(a, b *manifest.DFSSnapshot) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func selectGroupRepresentatives(trials []manifest.TrialSpec) (map[manifest.Group]manifest.TrialSpec, error) {
	expDigest := trials[0].ExperimentDigest
	reps := make(map[manifest.Group]manifest.TrialSpec, 3)
	for _, tr := range trials {
		if tr.ExperimentDigest != expDigest {
			return nil, fmt.Errorf("mixed experiment_digest in trials: %q vs %q", expDigest, tr.ExperimentDigest)
		}
		if _, exists := reps[tr.Group]; !exists {
			reps[tr.Group] = tr
		}
	}
	for _, grp := range []manifest.Group{manifest.GroupA, manifest.GroupB, manifest.GroupC} {
		if _, ok := reps[grp]; !ok {
			return nil, fmt.Errorf("compiled trials missing group %s", grp)
		}
	}
	return reps, nil
}

func evaluateToolProbe(m manifest.Manifest, res ToolProbeResult, err error) CheckResult {
	if err != nil {
		return CheckResult{
			Name:       "tool_capabilities",
			Status:     CheckFail,
			ErrorClass: classifyError(err, ErrorClassPermanent),
			Detail:     redactSecrets(err.Error()),
		}
	}
	var reasons []string
	if res.HarborVersion != m.Model.HarborVersion {
		reasons = append(reasons, fmt.Sprintf("harbor_version drift: expected %q, got %q", m.Model.HarborVersion, res.HarborVersion))
	}
	if res.PiVersion != m.Model.PiVersion {
		reasons = append(reasons, fmt.Sprintf("pi_version drift: expected %q, got %q", m.Model.PiVersion, res.PiVersion))
	}
	if res.DFSCLIVersion != m.DFSSnapshot.CLIVersion {
		reasons = append(reasons, fmt.Sprintf("dfs_cli_version drift: expected %q, got %q", m.DFSSnapshot.CLIVersion, res.DFSCLIVersion))
	}
	if !res.DockerAvailable {
		reasons = append(reasons, "container runtime unavailable")
	}
	if !res.PiNonInteractiveOK || !res.PiSkillLoadingOK {
		reasons = append(reasons, "pi non-interactive skill loading unverified")
	}
	if !res.StopHookGateBlockedOK {
		reasons = append(reasons, "stop hook GATE_BLOCKED capability unverified")
	}
	if !res.NoCostEndpoint || strings.TrimSpace(res.GatewayEndpoint) == "" {
		reasons = append(reasons, "preflight requires a configured no-cost test endpoint")
	} else if u, parseErr := url.Parse(res.GatewayEndpoint); parseErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		reasons = append(reasons, "invalid preflight gateway endpoint URL (must use http or https with host)")
	} else if u.User != nil {
		reasons = append(reasons, "preflight gateway endpoint must not embed credentials")
	}
	if res.PaidModelInvoked {
		reasons = append(reasons, "paid model invoked during preflight")
	}
	if len(reasons) > 0 {
		return CheckResult{
			Name:       "tool_capabilities",
			Status:     CheckFail,
			ErrorClass: ErrorClassPermanent,
			Detail:     strings.Join(reasons, "; "),
			Digest:     res.ProbeDigest,
		}
	}
	return CheckResult{
		Name:   "tool_capabilities",
		Status: CheckPass,
		Detail: fmt.Sprintf("harbor=%s pi=%s dfs-cli=%s", res.HarborVersion, res.PiVersion, res.DFSCLIVersion),
		Digest: res.ProbeDigest,
	}
}

func evaluateSandboxProbe(spec manifest.TrialSpec, res SandboxProbeResult, err error, seenContainers map[string]string) (GroupPreflightSummary, CheckResult) {
	checkName := fmt.Sprintf("sandbox_group_%s", spec.Group)
	cid := strings.TrimSpace(res.ContainerID)
	summary := GroupPreflightSummary{
		Group:         spec.Group,
		ContainerID:   cid,
		SandboxDigest: res.SandboxDigest,
	}
	if err != nil {
		msg := redactSecrets(err.Error())
		summary.FailureReason = msg
		return summary, CheckResult{
			Name:       checkName,
			Status:     CheckFail,
			ErrorClass: classifyError(err, ErrorClassPermanent),
			Detail:     msg,
		}
	}

	var reasons []string
	if cid == "" {
		reasons = append(reasons, "missing container_id")
	} else if prevOwner, dup := seenContainers[cid]; dup {
		reasons = append(reasons, fmt.Sprintf("container_id %q reused from %s", cid, prevOwner))
	} else {
		seenContainers[cid] = "group " + string(spec.Group)
	}

	if attestErr := runner.Attest(spec, res.Observation); attestErr != nil {
		reasons = append(reasons, "attestation failed: "+attestErr.Error())
	} else {
		summary.AttestationPassed = true
	}

	isoReasons := collectIsolationViolations(res)
	if len(isoReasons) == 0 {
		summary.IsolationClean = true
	} else {
		reasons = append(reasons, isoReasons...)
	}

	if spec.DFSEnabled {
		summary.SkillCapable = res.PiNonInteractiveSkillLoaded && res.DFSCLIAvailable
		summary.GateBlockedCapable = res.GateBlockedHookVerified
		if !res.PiNonInteractiveSkillLoaded {
			reasons = append(reasons, "pi non-interactive skill loading failed")
		}
		if !res.DFSCLIAvailable {
			reasons = append(reasons, "dfs-cli unavailable in DFS-enabled sandbox")
		}
		if !res.GateBlockedHookVerified {
			reasons = append(reasons, "stop hook GATE_BLOCKED not verified")
		}
	} else {
		if res.PiNonInteractiveSkillLoaded || res.DFSCLIAvailable || res.GateBlockedHookVerified {
			reasons = append(reasons, "group A leaked DFS CLI, skill loading, or stop hook")
		}
	}

	if !res.HarmlessMarkerEchoed {
		reasons = append(reasons, "harmless preflight marker not echoed")
	}
	if res.PaidModelInvoked {
		reasons = append(reasons, "paid model invoked during sandbox preflight")
	}

	if len(reasons) > 0 {
		detail := redactSecrets(strings.Join(reasons, "; "))
		summary.FailureReason = detail
		return summary, CheckResult{
			Name:       checkName,
			Status:     CheckFail,
			ErrorClass: ErrorClassPermanent,
			Detail:     detail,
			Digest:     res.SandboxDigest,
		}
	}

	return summary, CheckResult{
		Name:   checkName,
		Status: CheckPass,
		Detail: fmt.Sprintf("fresh container %s isolated and attested", cid),
		Digest: res.SandboxDigest,
	}
}

func collectIsolationViolations(res SandboxProbeResult) []string {
	var reasons []string
	if res.HostHomeVisible {
		reasons = append(reasons, "host home directory visible")
	}
	if res.RealCredentialsVisible {
		reasons = append(reasons, "real credentials visible")
	}
	if res.UnapprovedNetworkAccessible {
		reasons = append(reasons, "unapproved network accessible")
	}
	if res.OtherTrialsVisible {
		reasons = append(reasons, "other trials visible")
	}
	if res.FutureGitHistoryVisible {
		reasons = append(reasons, "future git history visible")
	}
	if res.HiddenVerifierVisible {
		reasons = append(reasons, "hidden verifier visible")
	}
	if res.ReferenceFixVisible {
		reasons = append(reasons, "reference fix visible")
	}
	if res.DFSCLISourceVisible {
		reasons = append(reasons, "dfs-cli source visible to agent user")
	}
	return reasons
}

func evaluateVerifierProbe(
	spec manifest.TrialSpec,
	goodBundle CandidateBundle,
	badBundle CandidateBundle,
	res VerifierProbeResult,
	err error,
	seenContainers map[string]string,
) (VerifierPreflightSummary, CheckResult) {
	cid := strings.TrimSpace(res.VerifierContainerID)
	summary := VerifierPreflightSummary{
		VerifierContainerID:    cid,
		VerifierSandboxDigest:  res.VerifierSandboxDigest,
		GoodBundleDigest:       goodBundle.Digest,
		GoodObservedDigest:     res.GoodObservedDigest,
		BadBundleDigest:        badBundle.Digest,
		BadObservedDigest:      res.BadObservedDigest,
		UntrackedFilesVerified: res.UntrackedFilesVerified,
	}
	if err != nil {
		return summary, CheckResult{
			Name:       "independent_verifier",
			Status:     CheckFail,
			ErrorClass: classifyError(err, ErrorClassPermanent),
			Detail:     redactSecrets(err.Error()),
		}
	}

	var reasons []string
	if cid == "" {
		reasons = append(reasons, "missing verifier_container_id")
	} else if prevOwner, dup := seenContainers[cid]; dup {
		reasons = append(reasons, fmt.Sprintf("verifier reused agent container %q (%s)", cid, prevOwner))
	} else {
		seenContainers[cid] = "verifier"
	}

	if res.GoodObservedDigest != goodBundle.Digest {
		reasons = append(reasons, fmt.Sprintf("good candidate digest mismatch: packaged=%q observed=%q", goodBundle.Digest, res.GoodObservedDigest))
	}
	if res.BadObservedDigest != badBundle.Digest {
		reasons = append(reasons, fmt.Sprintf("bad candidate digest mismatch: packaged=%q observed=%q", badBundle.Digest, res.BadObservedDigest))
	}
	if !res.UntrackedFilesVerified {
		reasons = append(reasons, "untracked new files not verified in independent verifier")
	}
	if strings.TrimSpace(res.GoodEvidence.LogDigest) != "" &&
		strings.TrimSpace(res.GoodEvidence.LogDigest) == strings.TrimSpace(res.BadEvidence.LogDigest) {
		reasons = append(reasons, "good and bad verifier runs reused the same log_digest")
	}

	goodRec, goodSet, _, goodErr := baselineValidDecisionInputs(spec, goodBundle.Digest)
	if goodErr != nil {
		reasons = append(reasons, "baseline good settlement failed: "+goodErr.Error())
	} else {
		goodVerdict := verdict.Decide(spec, goodRec, goodSet, res.GoodEvidence)
		summary.GoodVerdict = goodVerdict.Status
		if goodVerdict.Status != verdict.StatusSuccess {
			reasons = append(reasons, fmt.Sprintf("known good patch was not accepted: status=%s (%s)", goodVerdict.Status, goodVerdict.PrimaryReason))
		}
	}

	badRec, badSet, _, badErr := baselineValidDecisionInputs(spec, badBundle.Digest)
	if badErr != nil {
		reasons = append(reasons, "baseline bad settlement failed: "+badErr.Error())
	} else {
		badVerdict := verdict.Decide(spec, badRec, badSet, res.BadEvidence)
		summary.BadVerdict = badVerdict.Status
		if res.BadEvidence.VerifierPassed {
			reasons = append(reasons, "known bad patch unexpectedly reported verifier_passed=true")
		}
		if !res.BadEvidence.ConstraintsSatisfied {
			reasons = append(reasons, "known bad patch must fail verifier assertions rather than omitted constraints_satisfied")
		}
		if badVerdict.Status != verdict.StatusTaskFailed {
			reasons = append(reasons, fmt.Sprintf("known bad patch must yield TASK_FAILED, got %s (%s)", badVerdict.Status, badVerdict.PrimaryReason))
		}
	}

	if len(reasons) > 0 {
		return summary, CheckResult{
			Name:       "independent_verifier",
			Status:     CheckFail,
			ErrorClass: ErrorClassPermanent,
			Detail:     redactSecrets(strings.Join(reasons, "; ")),
			Digest:     res.VerifierSandboxDigest,
		}
	}
	return summary, CheckResult{
		Name:   "independent_verifier",
		Status: CheckPass,
		Detail: "good patch accepted, bad patch rejected, untracked transfer and digests verified",
		Digest: res.VerifierSandboxDigest,
	}
}

func evaluateTimeoutProbe(res TimeoutProbeResult, err error, seenContainers map[string]string) (TimeoutPreflightSummary, CheckResult) {
	cid := strings.TrimSpace(res.ContainerID)
	residuals := res.ResidualContainers + res.ResidualTempDirs + res.ResidualStateFiles
	if res.ResidualContainers < 0 || res.ResidualTempDirs < 0 || res.ResidualStateFiles < 0 {
		residuals = -1
	}
	summary := TimeoutPreflightSummary{
		ContainerID:            cid,
		Outcome:                res.Outcome,
		CleanupPerformed:       res.CleanupPerformed,
		CleanupUsedDetachedCtx: res.CleanupUsedDetachedCtx,
		ResidualCount:          residuals,
	}
	if err != nil {
		return summary, CheckResult{
			Name:       "timeout_teardown",
			Status:     CheckFail,
			ErrorClass: classifyError(err, ErrorClassPermanent),
			Detail:     redactSecrets(err.Error()),
		}
	}

	var reasons []string
	if cid == "" {
		reasons = append(reasons, "missing timeout probe container_id")
	} else if _, dup := seenContainers[cid]; dup {
		reasons = append(reasons, fmt.Sprintf("timeout probe reused container_id %q", cid))
	} else {
		seenContainers[cid] = "timeout"
	}
	if res.Outcome != runner.OutcomeTimeout {
		reasons = append(reasons, fmt.Sprintf("expected timeout outcome, got %q", res.Outcome))
	}
	if !res.CleanupPerformed {
		reasons = append(reasons, "timeout cleanup not performed")
	}
	if !res.CleanupUsedDetachedCtx {
		reasons = append(reasons, "timeout cleanup did not use detached context")
	}
	if strings.TrimSpace(res.CleanupError) != "" {
		reasons = append(reasons, "cleanup error: "+res.CleanupError)
	}
	if res.ResidualContainers != 0 || res.ResidualTempDirs != 0 || res.ResidualStateFiles != 0 {
		reasons = append(reasons, fmt.Sprintf("residual state left behind (containers=%d dirs=%d files=%d)", res.ResidualContainers, res.ResidualTempDirs, res.ResidualStateFiles))
	}

	if len(reasons) > 0 {
		return summary, CheckResult{
			Name:       "timeout_teardown",
			Status:     CheckFail,
			ErrorClass: ErrorClassPermanent,
			Detail:     redactSecrets(strings.Join(reasons, "; ")),
			Digest:     res.ProbeDigest,
		}
	}
	return summary, CheckResult{
		Name:   "timeout_teardown",
		Status: CheckPass,
		Detail: "detached cleanup succeeded with zero residual state",
		Digest: res.ProbeDigest,
	}
}

func evaluateLiveEvidenceGate(src EvidenceSource, missingDigests []string) CheckResult {
	if src != EvidenceLive {
		return CheckResult{
			Name:       "live_evidence",
			Status:     CheckFail,
			ErrorClass: ErrorClassMissingEvidence,
			Detail:     fmt.Sprintf("live runtime evidence required for admission; observed evidence_source=%q", src),
		}
	}
	if len(missingDigests) > 0 {
		return CheckResult{
			Name:       "live_evidence",
			Status:     CheckFail,
			ErrorClass: ErrorClassMissingEvidence,
			Detail:     "incomplete live provenance: " + strings.Join(missingDigests, "; "),
		}
	}
	return CheckResult{
		Name:   "live_evidence",
		Status: CheckPass,
		Detail: "all preflight gates backed by live container digests",
	}
}

func normalizeSource(src EvidenceSource, err error) EvidenceSource {
	if err != nil {
		return EvidenceMissing
	}
	switch src {
	case EvidenceLive, EvidenceSimulated, EvidenceMissing:
		return src
	default:
		return EvidenceMissing
	}
}

func aggregateEvidenceSource(sources []EvidenceSource) EvidenceSource {
	if len(sources) == 0 {
		return EvidenceMissing
	}
	hasSimulated := false
	for _, s := range sources {
		if s == EvidenceMissing || s == "" {
			return EvidenceMissing
		}
		if s != EvidenceLive {
			hasSimulated = true
		}
	}
	if hasSimulated {
		return EvidenceSimulated
	}
	return EvidenceLive
}

func (r *Report) recordCheck(chk CheckResult) {
	chk.Detail = redactSecrets(chk.Detail)
	for i := range r.Checks {
		if r.Checks[i].Name == chk.Name {
			r.Checks[i] = chk
			return
		}
	}
	r.Checks = append(r.Checks, chk)
}

func (r *Report) finalize() {
	seenReasons := make(map[string]bool, len(r.Checks))
	allPassed := len(r.Checks) > 0
	for i := range r.Checks {
		r.Checks[i].Detail = redactSecrets(r.Checks[i].Detail)
		if r.Checks[i].Status != CheckPass {
			allPassed = false
			reason := fmt.Sprintf("%s: %s", r.Checks[i].Name, r.Checks[i].Detail)
			if !seenReasons[reason] {
				seenReasons[reason] = true
				r.FailureReasons = append(r.FailureReasons, reason)
			}
		}
	}
	r.Admitted = allPassed && r.EvidenceSource == EvidenceLive
}

func baselineValidDecisionInputs(spec manifest.TrialSpec, candidateDigest string) (runner.RunRecord, budget.Settlement, verdict.Evidence, error) {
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
		CandidateDigest:   candidateDigest,
		DurationMS:        1,
	}
	set, err := budget.Settle(spec, []budget.UsageEvent{
		{
			TrialKey:    spec.TrialKey,
			RequestID:   "preflight-synth-1",
			Stage:       budget.StageAgent,
			ModelID:     spec.Model.ModelID,
			InputTokens: 0,
			DurationMS:  1,
		},
	})
	if err != nil {
		return runner.RunRecord{}, budget.Settlement{}, verdict.Evidence{}, err
	}
	ev := verdict.Evidence{
		TrialKey:             spec.TrialKey,
		TaskID:               spec.TaskID,
		Group:                spec.Group,
		Attempt:              1,
		ExperimentDigest:     spec.ExperimentDigest,
		BaselineSHA:          spec.BaselineSHA,
		CandidateDigest:      candidateDigest,
		VerifierVersion:      spec.Verifier.Version,
		VerifierDigest:       spec.Verifier.Digest,
		RequiredCases:        append([]string(nil), spec.ExistingTests...),
		ExecutedCases:        append([]string(nil), spec.ExistingTests...),
		TotalExecuted:        len(spec.ExistingTests),
		VerifierPassed:       true,
		ConstraintsSatisfied: true,
		LogDigest:            "sha256:preflight-ce-log",
	}
	return rec, set, ev, nil
}

func computeEnvironmentDigest(
	m manifest.Manifest,
	tool ToolProbeResult,
	sandboxes map[manifest.Group]string,
	ver VerifierProbeResult,
	to TimeoutProbeResult,
) (string, error) {
	payload := struct {
		Model                 manifest.ModelSpec       `json:"model"`
		Environment           manifest.EnvironmentSpec `json:"environment"`
		DFSSnapshot           manifest.DFSSnapshot     `json:"dfs_snapshot"`
		Verifier              manifest.VerifierSpec    `json:"verifier"`
		ToolProbeDigest       string                   `json:"tool_probe_digest"`
		SandboxADigest        string                   `json:"sandbox_a_digest"`
		SandboxBDigest        string                   `json:"sandbox_b_digest"`
		SandboxCDigest        string                   `json:"sandbox_c_digest"`
		VerifierSandboxDigest string                   `json:"verifier_sandbox_digest"`
		TimeoutProbeDigest    string                   `json:"timeout_probe_digest"`
	}{
		Model:                 m.Model,
		Environment:           m.Environment,
		DFSSnapshot:           m.DFSSnapshot,
		Verifier:              m.Verifier,
		ToolProbeDigest:       tool.ProbeDigest,
		SandboxADigest:        sandboxes[manifest.GroupA],
		SandboxBDigest:        sandboxes[manifest.GroupB],
		SandboxCDigest:        sandboxes[manifest.GroupC],
		VerifierSandboxDigest: ver.VerifierSandboxDigest,
		TimeoutProbeDigest:    to.ProbeDigest,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal environment digest payload: %w", err)
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func redactSecrets(s string) string {
	out := s
	for _, re := range secretPatterns {
		out = re.ReplaceAllString(out, "[REDACTED_SECRET]")
	}
	return out
}

func errDetail(err error, fallback string) string {
	if err != nil {
		return err.Error()
	}
	return fallback
}
