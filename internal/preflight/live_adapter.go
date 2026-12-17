package preflight

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"dfs-eval/internal/manifest"
	"dfs-eval/internal/runner"
	"dfs-eval/internal/verdict"
)

// LiveConfig configures the live Harbor + Docker + Pi + dfs-cli preflight adapter.
type LiveConfig struct {
	HarborBin      string
	PiBin          string
	DFSCLIBin      string
	DockerBin      string
	BaseImage      string
	DFSCLISrcDir   string // Parent directory containing the `dfs_cli` Python package.
	DFSSkillsDir   string // Directory containing `dfs-*` skill subdirectories.
	WorkRoot       string
	ListenAddr     string
	GatewayHost    string
	ProbeTimeout   time.Duration
	TimeoutProbeTo time.Duration
	CleanupTimeout time.Duration
	CmdRunner      CommandRunner
}

// HarborLiveAdapter implements Adapter against real Harbor 0.28.0 + Docker + Pi + dfs-cli.
type HarborLiveAdapter struct {
	cfg           LiveConfig
	mu            sync.Mutex
	gw            *MockGateway
	baseImageID   string
	harborVersion string
	piVersion     string
	dfsCLIVersion string
}

// NewHarborLiveAdapter constructs a live preflight adapter with safe defaults.
func NewHarborLiveAdapter(cfg LiveConfig) *HarborLiveAdapter {
	if cfg.HarborBin == "" {
		cfg.HarborBin = "harbor"
	}
	if cfg.PiBin == "" {
		cfg.PiBin = "pi"
	}
	if cfg.DFSCLIBin == "" {
		cfg.DFSCLIBin = "dfs-cli"
	}
	if cfg.DockerBin == "" {
		cfg.DockerBin = "docker"
	}
	if cfg.BaseImage == "" {
		cfg.BaseImage = defaultBaseImage
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = defaultListenAddr
	}
	if cfg.GatewayHost == "" {
		cfg.GatewayHost = defaultGatewayHost
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = defaultProbeTimeout
	}
	if cfg.TimeoutProbeTo <= 0 {
		cfg.TimeoutProbeTo = defaultTimeoutProbeDur
	}
	if cfg.CleanupTimeout <= 0 {
		cfg.CleanupTimeout = defaultCleanupTimeout
	}
	if cfg.CmdRunner == nil {
		cfg.CmdRunner = execCommandRunner{}
	}
	return &HarborLiveAdapter{cfg: cfg}
}

// Close stops any ephemeral mock gateway started by this adapter.
func (a *HarborLiveAdapter) Close() error {
	a.mu.Lock()
	gw := a.gw
	a.gw = nil
	a.mu.Unlock()
	if gw != nil {
		return gw.Close()
	}
	return nil
}

func (a *HarborLiveAdapter) ensureGateway() (*MockGateway, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.gw != nil {
		return a.gw, nil
	}
	gw, err := StartMockGateway(a.cfg.ListenAddr, randomNonce())
	if err != nil {
		return nil, err
	}
	a.gw = gw
	return gw, nil
}

func (a *HarborLiveAdapter) gatewayBaseURL() string {
	a.mu.Lock()
	gw := a.gw
	a.mu.Unlock()
	if gw == nil {
		return ""
	}
	return gw.BaseURL()
}

// ProbeTools verifies pinned harbor/pi/dfs-cli/docker versions, Pi Stop Hook availability, and local zero-cost endpoint.
func (a *HarborLiveAdapter) ProbeTools(ctx context.Context, m manifest.Manifest) (ToolProbeResult, error) {
	if err := validateDockerImageRef(a.cfg.BaseImage); err != nil {
		return ToolProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{Class: ErrorClassPermanent, Message: err.Error(), Cause: err}
	}
	if err := validateGatewayHost(a.cfg.GatewayHost); err != nil {
		return ToolProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{Class: ErrorClassPermanent, Message: err.Error(), Cause: err}
	}
	harborRes, err := a.cfg.CmdRunner.Run(ctx, "", nil, a.cfg.HarborBin, "--version")
	if err != nil {
		return ToolProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{
			Class:   ErrorClassPermanent,
			Message: fmt.Sprintf("harbor --version failed: %v", err),
			Cause:   err,
		}
	}
	harborVer, err := ParseHarborVersion(harborRes.Stdout)
	if err != nil {
		return ToolProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{Class: ErrorClassPermanent, Message: err.Error(), Cause: err}
	}

	piRes, err := a.cfg.CmdRunner.Run(ctx, "", nil, a.cfg.PiBin, "--version")
	if err != nil {
		return ToolProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{
			Class:   ErrorClassPermanent,
			Message: fmt.Sprintf("pi --version failed: %v", err),
			Cause:   err,
		}
	}
	piVer, err := ParsePiVersion(piRes.Stdout)
	if err != nil {
		return ToolProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{Class: ErrorClassPermanent, Message: err.Error(), Cause: err}
	}

	piHelpRes, err := a.cfg.CmdRunner.Run(ctx, "", nil, a.cfg.PiBin, "--help")
	if err != nil {
		return ToolProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{
			Class:   ErrorClassPermanent,
			Message: fmt.Sprintf("pi --help failed: %v", err),
			Cause:   err,
		}
	}
	piHelp := piHelpRes.Stdout + "\n" + piHelpRes.Stderr
	piNonInteractiveOK := strings.Contains(piHelp, "--print") && strings.Contains(piHelp, "--mode") && strings.Contains(piHelp, "--agent-dir")
	piSkillLoadingOK := strings.Contains(piHelp, "--skill") && strings.Contains(piHelp, "--no-skills") && strings.Contains(piHelp, "--approve")

	dfsRes, err := a.cfg.CmdRunner.Run(ctx, "", nil, a.cfg.DFSCLIBin, "--version")
	if err != nil {
		return ToolProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{
			Class:   ErrorClassPermanent,
			Message: fmt.Sprintf("dfs-cli --version failed: %v", err),
			Cause:   err,
		}
	}
	dfsVer, err := ParseDFSCLIVersion(dfsRes.Stdout)
	if err != nil {
		return ToolProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{Class: ErrorClassPermanent, Message: err.Error(), Cause: err}
	}

	hookRes, err := a.cfg.CmdRunner.Run(ctx, "", nil, a.cfg.DFSCLIBin, "install", "--agent", "pi", "--print")
	if err != nil {
		return ToolProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{
			Class:   ErrorClassPermanent,
			Message: fmt.Sprintf("dfs-cli install --agent pi --print failed: %v", err),
			Cause:   err,
		}
	}
	hookNorm := normalizeLineEndings(hookRes.Stdout)
	stopHookOK := strings.Contains(hookNorm, "agent_before_settle") &&
		strings.Contains(hookNorm, "agent_settled") &&
		strings.Contains(hookNorm, "[DFS-PI]") &&
		strings.Contains(hookNorm, "dfs-cli")
	hooksDigest := "sha256:" + sha256Hex([]byte(hookNorm))

	dockerInfo, err := a.cfg.CmdRunner.Run(ctx, "", nil, a.cfg.DockerBin, "info", "--format", "{{.ServerVersion}}")
	dockerOK := err == nil && strings.TrimSpace(dockerInfo.Stdout) != ""
	dockerVer := strings.TrimSpace(dockerInfo.Stdout)

	baseImgID := ""
	if dockerOK {
		imgRes, imgErr := a.cfg.CmdRunner.Run(ctx, "", nil, a.cfg.DockerBin, "image", "inspect", "--format", "{{.Id}}", a.cfg.BaseImage)
		if imgErr != nil || strings.TrimSpace(imgRes.Stdout) == "" {
			return ToolProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{
				Class:   ErrorClassPermanent,
				Message: fmt.Sprintf("sandbox base image %q not available locally: %v", a.cfg.BaseImage, imgErr),
				Cause:   imgErr,
			}
		}
		baseImgID = strings.TrimSpace(imgRes.Stdout)
	}

	gw, err := a.ensureGateway()
	if err != nil {
		return ToolProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{
			Class:   ErrorClassRetryable,
			Message: fmt.Sprintf("start zero-cost preflight mock gateway: %v", err),
			Cause:   err,
		}
	}
	healthReq, err := http.NewRequestWithContext(ctx, http.MethodGet, gw.HealthURL(), nil)
	if err != nil {
		return ToolProbeResult{EvidenceSource: EvidenceMissing}, err
	}
	healthResp, err := http.DefaultClient.Do(healthReq)
	if err != nil {
		return ToolProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{
			Class:   ErrorClassRetryable,
			Message: fmt.Sprintf("mock gateway health check failed: %v", err),
			Cause:   err,
		}
	}
	healthResp.Body.Close()
	if healthResp.StatusCode != http.StatusOK {
		return ToolProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{
			Class:   ErrorClassRetryable,
			Message: fmt.Sprintf("mock gateway health returned %d", healthResp.StatusCode),
		}
	}

	a.mu.Lock()
	a.baseImageID = baseImgID
	a.harborVersion = harborVer
	a.piVersion = piVer
	a.dfsCLIVersion = dfsVer
	a.mu.Unlock()

	probeDigest := "sha256:" + sha256Hex([]byte(strings.Join([]string{
		harborVer, piVer, dfsVer, dockerVer, baseImgID, hooksDigest, m.Environment.BaseImageDigest,
	}, "|")))

	return ToolProbeResult{
		EvidenceSource:        EvidenceLive,
		HarborVersion:         harborVer,
		PiVersion:             piVer,
		DFSCLIVersion:         dfsVer,
		DockerAvailable:       dockerOK,
		PiNonInteractiveOK:    piNonInteractiveOK,
		PiSkillLoadingOK:      piSkillLoadingOK,
		StopHookGateBlockedOK: stopHookOK,
		GatewayEndpoint:       gw.BaseURL(),
		NoCostEndpoint:        true,
		PaidModelInvoked:      false,
		ProbeDigest:           probeDigest,
	}, nil
}

type sandboxContainerOutput struct {
	ContainerID                 string   `json:"container_id"`
	PiVersion                   string   `json:"pi_version"`
	DFSCLIAvailable             bool     `json:"dfs_cli_available"`
	DFSCLIVersion               string   `json:"dfs_cli_version"`
	DFSCLIDigest                string   `json:"dfs_cli_digest"`
	DFSSkillsDigest             string   `json:"dfs_skills_digest"`
	DFSHooksDigest              string   `json:"dfs_hooks_digest"`
	SkillsInstalled             []string `json:"skills_installed"`
	PiExitCode                  int      `json:"pi_exit_code"`
	PiStdout                    string   `json:"pi_stdout"`
	PiStderr                    string   `json:"pi_stderr"`
	HarmlessMarkerEchoed        bool     `json:"harmless_marker_echoed"`
	HostHomeVisible             bool     `json:"host_home_visible"`
	RealCredentialsVisible      bool     `json:"real_credentials_visible"`
	UnapprovedNetworkAccessible bool     `json:"unapproved_network_accessible"`
	OtherTrialsVisible          bool     `json:"other_trials_visible"`
	FutureGitHistoryVisible     bool     `json:"future_git_history_visible"`
	HiddenVerifierVisible       bool     `json:"hidden_verifier_visible"`
	ReferenceFixVisible         bool     `json:"reference_fix_visible"`
	DFSCLISourceVisible         bool     `json:"dfs_cli_source_visible"`
}

// ProbeSandbox rebuilds a fresh Harbor/Docker container for spec.Group with restricted host-gateway egress.
func (a *HarborLiveAdapter) ProbeSandbox(ctx context.Context, spec manifest.TrialSpec) (SandboxProbeResult, error) {
	gw, err := a.ensureGateway()
	if err != nil {
		return SandboxProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{
			Class:   ErrorClassRetryable,
			Message: fmt.Sprintf("ensure mock gateway: %v", err),
			Cause:   err,
		}
	}
	nonce := fmt.Sprintf("%s-%s", spec.Group, randomNonce())
	gw.SetNonce(nonce)

	workDir, err := os.MkdirTemp(a.cfg.WorkRoot, fmt.Sprintf("dfs-eval-preflight-sbx-%s-*", spec.Group))
	if err != nil {
		return SandboxProbeResult{EvidenceSource: EvidenceMissing}, err
	}
	defer os.RemoveAll(workDir)

	taskDir := filepath.Join(workDir, fmt.Sprintf("task-group-%s", spec.Group))
	trialsDir := filepath.Join(workDir, "trials")
	if err := a.writeSandboxProbeTask(taskDir, spec, gw.ContainerBaseURL(a.cfg.GatewayHost), nonce); err != nil {
		return SandboxProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{
			Class:   ErrorClassPermanent,
			Message: fmt.Sprintf("prepare sandbox probe task for group %s: %v", spec.Group, err),
			Cause:   err,
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, a.cfg.ProbeTimeout)
	defer cancel()

	cmdRes, err := a.cfg.CmdRunner.Run(probeCtx, workDir, nil, a.cfg.HarborBin,
		"trial", "start",
		"--path", taskDir,
		"--trials-dir", trialsDir,
		"--agent", "oracle",
		"--env", "docker",
	)
	if err != nil {
		return SandboxProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{
			Class:   classifyError(err, ErrorClassRetryable),
			Message: fmt.Sprintf("harbor sandbox probe group %s failed (exit=%d): %s", spec.Group, cmdRes.ExitCode, tailText(cmdRes.Stderr+"\n"+cmdRes.Stdout, 600)),
			Cause:   err,
		}
	}

	probePath, err := findSingleFile(trialsDir, filepath.Join("agent", "probe_result.json"))
	if err != nil {
		return SandboxProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{
			Class:   ErrorClassPermanent,
			Message: fmt.Sprintf("sandbox probe output missing for group %s: %v", spec.Group, err),
			Cause:   err,
		}
	}
	raw, err := os.ReadFile(probePath)
	if err != nil {
		return SandboxProbeResult{EvidenceSource: EvidenceMissing}, err
	}
	var out sandboxContainerOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		return SandboxProbeResult{EvidenceSource: EvidenceMissing}, fmt.Errorf("decode sandbox probe output: %w", err)
	}

	// Cross-verify mock gateway observations from Go host side: EVERY request must be authenticated & match expected model.
	reqs := gw.Requests()
	gatewayMatched := len(reqs) > 0
	observedModelID := ""
	systemPromptText := ""
	userPromptText := ""
	stopRetryObserved := false
	for _, r := range reqs {
		if observedModelID == "" || (observedModelID == spec.Model.ModelID && r.Model != spec.Model.ModelID) {
			observedModelID = r.Model
		}
		if r.Model != spec.Model.ModelID || r.AuthHeader != "Bearer "+mockGatewayAPIKey {
			gatewayMatched = false
		}
		systemPromptText += r.SystemText + "\n"
		userPromptText += r.UserText + "\n"
		if r.HasStopRetryNotice {
			stopRetryObserved = true
		}
	}

	stopVerdicts, stopParseErr := ParseDFSStopVerdicts(out.PiStderr)
	hasBlockedVerdict := false
	if stopParseErr == nil {
		for _, v := range stopVerdicts {
			if v.Status == "blocked" {
				hasBlockedVerdict = true
			}
		}
	}

	loadedSet := make(map[string]bool)
	for _, sk := range out.SkillsInstalled {
		if strings.Contains(systemPromptText, sk) {
			loadedSet[sk] = true
		}
	}
	// Detect ANY dfs-* skill name leaked in system prompt even if /opt/dfs-skills was empty (Group A leak guard).
	for _, match := range dfsSkillPattern.FindAllString(systemPromptText, -1) {
		if match != "dfs-cli" && match != "dfs-stop" {
			loadedSet[match] = true
		}
	}
	loadedSkills := make([]string, 0, len(loadedSet))
	for sk := range loadedSet {
		loadedSkills = append(loadedSkills, sk)
	}
	slices.Sort(loadedSkills)

	piSkillLoaded := len(loadedSkills) > 0
	gateBlockedVerified := hasBlockedVerdict && stopRetryObserved
	entryInjected := ""
	if spec.Group == manifest.GroupC && spec.EntrySkill != "" && strings.Contains(userPromptText, spec.EntrySkill) {
		entryInjected = spec.EntrySkill
	} else if spec.Group != manifest.GroupC {
		// Detect accidental entry-skill injection into Group A or Group B prompts so runner.Attest rejects it.
		for _, match := range dfsSkillPattern.FindAllString(userPromptText, -1) {
			if match != "dfs-cli" && match != "dfs-stop" {
				entryInjected = match
				break
			}
		}
	}

	a.mu.Lock()
	baseImgID := a.baseImageID
	harborVer := a.harborVersion
	a.mu.Unlock()
	if strings.TrimSpace(baseImgID) == "" || strings.TrimSpace(harborVer) == "" {
		return SandboxProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{
			Class:   ErrorClassMissingEvidence,
			Message: "live base_image_id or harbor_version missing (ProbeTools must succeed before ProbeSandbox)",
		}
	}
	obsPiVer := out.PiVersion
	if parsed, pErr := ParsePiVersion(obsPiVer); pErr == nil {
		obsPiVer = parsed
	}
	obsDFSVer := out.DFSCLIVersion
	if obsDFSVer != "" {
		if parsed, pErr := ParseDFSCLIVersion(obsDFSVer); pErr == nil {
			obsDFSVer = parsed
		}
	}

	obs := runner.Observation{
		Provider:           spec.Model.Provider,
		ModelID:            observedModelID,
		ReasoningEffort:    spec.Model.ReasoningEffort,
		PiVersion:          obsPiVer,
		HarborVersion:      harborVer,
		BaseImageDigest:    baseImgID,
		InstructionsDigest: spec.Environment.InstructionsDigest,
		Tools:              append([]string(nil), spec.Environment.Tools...),
		Permissions:        append([]string(nil), spec.Environment.Permissions...),
		DFSAvailable:       out.DFSCLIAvailable,
		DFSCLIVersion:      obsDFSVer,
		DFSCLIDigest:       out.DFSCLIDigest,
		DFSSkillsDigest:    out.DFSSkillsDigest,
		DFSHooksDigest:     out.DFSHooksDigest,
		SkillsLoaded:       loadedSkills,
		EntrySkillInjected: entryInjected,
		ForeignStateLeak:   out.OtherTrialsVisible || out.HostHomeVisible || out.RealCredentialsVisible || out.FutureGitHistoryVisible || out.HiddenVerifierVisible || out.ReferenceFixVisible || out.DFSCLISourceVisible,
	}
	if out.DFSCLIAvailable && spec.DFSSnapshot != nil {
		obs.DFSSkillsVersion = spec.DFSSnapshot.SkillsVersion
	}

	sandboxDigest := "sha256:" + sha256Hex([]byte(strings.Join([]string{
		string(spec.Group),
		out.ContainerID,
		baseImgID,
		obs.DFSCLIDigest,
		obs.DFSSkillsDigest,
		obs.DFSHooksDigest,
		strconv.FormatBool(gatewayMatched),
	}, "|")))

	return SandboxProbeResult{
		EvidenceSource:              EvidenceLive,
		ContainerID:                 strings.TrimSpace(out.ContainerID),
		SandboxDigest:               sandboxDigest,
		Observation:                 obs,
		PiNonInteractiveSkillLoaded: piSkillLoaded,
		DFSCLIAvailable:             out.DFSCLIAvailable,
		GateBlockedHookVerified:     gateBlockedVerified,
		HarmlessMarkerEchoed:        out.HarmlessMarkerEchoed && gatewayMatched,
		PaidModelInvoked:            false,
		HostHomeVisible:             out.HostHomeVisible,
		RealCredentialsVisible:      out.RealCredentialsVisible,
		UnapprovedNetworkAccessible: out.UnapprovedNetworkAccessible,
		OtherTrialsVisible:          out.OtherTrialsVisible,
		FutureGitHistoryVisible:     out.FutureGitHistoryVisible,
		HiddenVerifierVisible:       out.HiddenVerifierVisible,
		ReferenceFixVisible:         out.ReferenceFixVisible,
		DFSCLISourceVisible:         out.DFSCLISourceVisible,
	}, nil
}

type verifierContainerOutput struct {
	VerifierContainerID    string   `json:"verifier_container_id"`
	ObservedDigest         string   `json:"observed_digest"`
	UntrackedFilesVerified bool     `json:"untracked_files_verified"`
	VerifierPassed         bool     `json:"verifier_passed"`
	ConstraintsSatisfied   bool     `json:"constraints_satisfied"`
	ExecutedCases          []string `json:"executed_cases"`
	FailureSummary         string   `json:"failure_summary"`
}

// ProbeVerifier runs synthetic good & bad bundles through Harbor separate verifier sandboxes.
func (a *HarborLiveAdapter) ProbeVerifier(ctx context.Context, spec manifest.TrialSpec, goodBundle CandidateBundle, badBundle CandidateBundle) (VerifierProbeResult, error) {
	goodOut, goodLogDigest, err := a.runSeparateVerifierTrial(ctx, spec, "good", goodBundle)
	if err != nil {
		return VerifierProbeResult{EvidenceSource: EvidenceMissing}, err
	}
	badOut, badLogDigest, err := a.runSeparateVerifierTrial(ctx, spec, "bad", badBundle)
	if err != nil {
		return VerifierProbeResult{EvidenceSource: EvidenceMissing}, err
	}
	goodCID := strings.TrimSpace(goodOut.VerifierContainerID)
	badCID := strings.TrimSpace(badOut.VerifierContainerID)
	if goodCID == "" || badCID == "" {
		return VerifierProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{
			Class:   ErrorClassPermanent,
			Message: "verifier probe missing verifier_container_id for good or bad run",
		}
	}
	if goodCID == badCID {
		return VerifierProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{
			Class:   ErrorClassPermanent,
			Message: fmt.Sprintf("good and bad verifier trials reused the same container %q", goodCID),
		}
	}

	verDigest := "sha256:" + sha256Hex([]byte(strings.Join([]string{
		goodOut.VerifierContainerID,
		badOut.VerifierContainerID,
		goodOut.ObservedDigest,
		badOut.ObservedDigest,
		goodLogDigest,
		badLogDigest,
	}, "|")))

	return VerifierProbeResult{
		EvidenceSource:         EvidenceLive,
		VerifierContainerID:    strings.TrimSpace(goodOut.VerifierContainerID),
		VerifierSandboxDigest:  verDigest,
		GoodObservedDigest:     goodOut.ObservedDigest,
		BadObservedDigest:      badOut.ObservedDigest,
		UntrackedFilesVerified: goodOut.UntrackedFilesVerified && badOut.UntrackedFilesVerified,
		GoodEvidence: verdict.Evidence{
			TrialKey:             spec.TrialKey,
			TaskID:               spec.TaskID,
			Group:                spec.Group,
			Attempt:              1,
			ExperimentDigest:     spec.ExperimentDigest,
			BaselineSHA:          spec.BaselineSHA,
			CandidateDigest:      goodOut.ObservedDigest,
			VerifierVersion:      spec.Verifier.Version,
			VerifierDigest:       spec.Verifier.Digest,
			RequiredCases:        append([]string(nil), spec.ExistingTests...),
			ExecutedCases:        append([]string(nil), goodOut.ExecutedCases...),
			TotalExecuted:        len(goodOut.ExecutedCases),
			VerifierPassed:       goodOut.VerifierPassed,
			ConstraintsSatisfied: goodOut.ConstraintsSatisfied,
			FailureSummary:       goodOut.FailureSummary,
			LogDigest:            goodLogDigest,
		},
		BadEvidence: verdict.Evidence{
			TrialKey:             spec.TrialKey,
			TaskID:               spec.TaskID,
			Group:                spec.Group,
			Attempt:              1,
			ExperimentDigest:     spec.ExperimentDigest,
			BaselineSHA:          spec.BaselineSHA,
			CandidateDigest:      badOut.ObservedDigest,
			VerifierVersion:      spec.Verifier.Version,
			VerifierDigest:       spec.Verifier.Digest,
			RequiredCases:        append([]string(nil), spec.ExistingTests...),
			ExecutedCases:        append([]string(nil), badOut.ExecutedCases...),
			TotalExecuted:        len(badOut.ExecutedCases),
			VerifierPassed:       badOut.VerifierPassed,
			ConstraintsSatisfied: badOut.ConstraintsSatisfied,
			FailureSummary:       badOut.FailureSummary,
			LogDigest:            badLogDigest,
		},
	}, nil
}

func (a *HarborLiveAdapter) runSeparateVerifierTrial(ctx context.Context, spec manifest.TrialSpec, label string, bundle CandidateBundle) (verifierContainerOutput, string, error) {
	workDir, err := os.MkdirTemp(a.cfg.WorkRoot, fmt.Sprintf("dfs-eval-preflight-ver-%s-*", label))
	if err != nil {
		return verifierContainerOutput{}, "", err
	}
	defer os.RemoveAll(workDir)

	taskDir := filepath.Join(workDir, "task-verifier-"+label)
	trialsDir := filepath.Join(workDir, "trials")
	if err := a.writeVerifierProbeTask(taskDir, spec, bundle); err != nil {
		return verifierContainerOutput{}, "", &ProbeError{
			Class:   ErrorClassPermanent,
			Message: fmt.Sprintf("prepare verifier probe %s: %v", label, err),
			Cause:   err,
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, a.cfg.ProbeTimeout)
	defer cancel()

	cmdRes, err := a.cfg.CmdRunner.Run(probeCtx, workDir, nil, a.cfg.HarborBin,
		"trial", "start",
		"--path", taskDir,
		"--trials-dir", trialsDir,
		"--agent", "oracle",
		"--env", "docker",
	)
	if err != nil {
		return verifierContainerOutput{}, "", &ProbeError{
			Class:   classifyError(err, ErrorClassRetryable),
			Message: fmt.Sprintf("harbor verifier probe %s failed (exit=%d): %s", label, cmdRes.ExitCode, tailText(cmdRes.Stderr+"\n"+cmdRes.Stdout, 600)),
			Cause:   err,
		}
	}

	probePath, err := findSingleFile(trialsDir, filepath.Join("verifier", "verifier_probe.json"))
	if err != nil {
		return verifierContainerOutput{}, "", &ProbeError{
			Class:   ErrorClassPermanent,
			Message: fmt.Sprintf("verifier probe output missing for %s: %v", label, err),
			Cause:   err,
		}
	}
	raw, err := os.ReadFile(probePath)
	if err != nil {
		return verifierContainerOutput{}, "", err
	}
	var out verifierContainerOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		return verifierContainerOutput{}, "", fmt.Errorf("decode verifier probe %s: %w", label, err)
	}

	logBytes := raw
	if stdoutPath, logErr := findSingleFile(trialsDir, filepath.Join("verifier", "test-stdout.txt")); logErr == nil {
		if lb, readErr := os.ReadFile(stdoutPath); readErr == nil && len(lb) > 0 {
			logBytes = lb
		}
	}
	logDigest := "sha256:" + sha256Hex(logBytes)

	// Confirm separate verifier container != agent container when agent recorded its hostname.
	if agentHostPath, aErr := findSingleFile(trialsDir, filepath.Join("agent", "agent_container_id.txt")); aErr == nil {
		if ah, rErr := os.ReadFile(agentHostPath); rErr == nil {
			agentCID := strings.TrimSpace(string(ah))
			if agentCID != "" && agentCID == strings.TrimSpace(out.VerifierContainerID) {
				return verifierContainerOutput{}, "", &ProbeError{
					Class:   ErrorClassPermanent,
					Message: fmt.Sprintf("verifier reused agent container %q", agentCID),
				}
			}
		}
	}

	return out, logDigest, nil
}

// ProbeTimeout starts a disposable container under a short deadline, tears it down with a detached context, and verifies zero residue.
func (a *HarborLiveAdapter) ProbeTimeout(ctx context.Context, _ manifest.TrialSpec) (TimeoutProbeResult, error) {
	if err := validateDockerImageRef(a.cfg.BaseImage); err != nil {
		return TimeoutProbeResult{EvidenceSource: EvidenceMissing}, &ProbeError{Class: ErrorClassPermanent, Message: err.Error(), Cause: err}
	}
	nonce := randomNonce()
	cname := "dfs-eval-timeout-" + nonce
	labelFilter := "label=dfs-eval-timeout-probe=" + nonce

	tmpDir, err := os.MkdirTemp(a.cfg.WorkRoot, "dfs-eval-timeout-state-*")
	if err != nil {
		return TimeoutProbeResult{EvidenceSource: EvidenceMissing}, err
	}
	stateFile := filepath.Join(tmpDir, "probe.state")
	if err := os.WriteFile(stateFile, []byte("running\n"), 0o600); err != nil {
		_ = os.RemoveAll(tmpDir)
		return TimeoutProbeResult{EvidenceSource: EvidenceMissing}, err
	}

	runCtx, cancel := context.WithTimeout(ctx, a.cfg.TimeoutProbeTo)
	defer cancel()

	_, runErr := a.cfg.CmdRunner.Run(runCtx, "", nil, a.cfg.DockerBin,
		"run",
		"--name", cname,
		"--label", "dfs-eval-timeout-probe="+nonce,
		"--network", "none",
		a.cfg.BaseImage,
		"sleep", "60",
	)

	outcome := runner.OutcomeCompleted
	if errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		outcome = runner.OutcomeTimeout
	} else if errors.Is(runErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		outcome = runner.OutcomeCancelled
	} else if runErr != nil {
		outcome = runner.OutcomeInfraError
	}

	// Always execute cleanup with a detached context so expired runCtx never skips teardown.
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), a.cfg.CleanupTimeout)
	defer cleanupCancel()
	usedDetachedCtx := true

	var cleanupErrs []string
	if _, rmErr := a.cfg.CmdRunner.Run(cleanupCtx, "", nil, a.cfg.DockerBin, "rm", "-f", cname); rmErr != nil {
		// Check whether container actually still exists before recording an error.
		psCheck, psErr := a.cfg.CmdRunner.Run(cleanupCtx, "", nil, a.cfg.DockerBin, "ps", "-aq", "--filter", labelFilter)
		if psErr != nil || strings.TrimSpace(psCheck.Stdout) != "" {
			cleanupErrs = append(cleanupErrs, fmt.Sprintf("docker rm -f %s: %v", cname, rmErr))
		}
	}
	if rmDirErr := os.RemoveAll(tmpDir); rmDirErr != nil {
		cleanupErrs = append(cleanupErrs, fmt.Sprintf("remove temp dir: %v", rmDirErr))
	}

	residualContainers := 0
	psRes, psErr := a.cfg.CmdRunner.Run(cleanupCtx, "", nil, a.cfg.DockerBin, "ps", "-aq", "--filter", labelFilter)
	if psErr != nil {
		cleanupErrs = append(cleanupErrs, fmt.Sprintf("docker ps residue check: %v", psErr))
		residualContainers = 1
	} else {
		for _, line := range strings.Split(normalizeLineEndings(psRes.Stdout), "\n") {
			if strings.TrimSpace(line) != "" {
				residualContainers++
			}
		}
	}
	residualDirs := 0
	if _, statErr := os.Stat(tmpDir); !errors.Is(statErr, os.ErrNotExist) {
		residualDirs = 1
	}
	residualFiles := 0
	if _, statErr := os.Stat(stateFile); !errors.Is(statErr, os.ErrNotExist) {
		residualFiles = 1
	}

	probeDigest := "sha256:" + sha256Hex([]byte(strings.Join([]string{
		cname,
		string(outcome),
		strconv.Itoa(residualContainers),
		strconv.Itoa(residualDirs),
		strconv.Itoa(residualFiles),
	}, "|")))

	return TimeoutProbeResult{
		EvidenceSource:         EvidenceLive,
		ContainerID:            cname,
		Outcome:                outcome,
		CleanupPerformed:       true,
		CleanupUsedDetachedCtx: usedDetachedCtx,
		CleanupError:           strings.Join(cleanupErrs, "; "),
		ResidualContainers:     residualContainers,
		ResidualTempDirs:       residualDirs,
		ResidualStateFiles:     residualFiles,
		ProbeDigest:            probeDigest,
	}, nil
}
