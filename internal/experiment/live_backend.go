package experiment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"dfs-eval/internal/budget"
	"dfs-eval/internal/manifest"
	"dfs-eval/internal/preflight"
	"dfs-eval/internal/runner"
	"dfs-eval/internal/verdict"
)

var (
	backendDockerRefRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,255}$`)
	backendHostRe      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,252}$`)
	backendTaskIDRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	// Restrict leak detection strictly to the known frozen DFS skill suite names so ordinary
	// repo/task identifiers (e.g. dfs-eval, dfs-cli-prepush-stdin) do not cause false positives.
	backendDFSSkillRe = regexp.MustCompile(`\bdfs-(?:debug|exec|handoff|interview|plan|repo|review|ship|spec)\b`)
)

// TaskBundle freezes the on-disk baseline snapshot, prompt, existing test command, and hidden verifier for one task.
type TaskBundle struct {
	TaskID          string `json:"task_id"`
	RepoDir         string `json:"repo_dir"`
	Prompt          string `json:"prompt"`
	ExistingTestCmd string `json:"existing_test_cmd"`
	HiddenVerifySh  string `json:"hidden_verify_sh"`
	AgentImage      string `json:"agent_image,omitempty"`
	VerifierImage   string `json:"verifier_image,omitempty"`
}

// LiveBackendConfig configures the real Harbor + Docker + Pi + Magpie M7 TrialBackend.
type LiveBackendConfig struct {
	HarborBin      string
	DockerBin      string
	MagpieURL      string // default "http://127.0.0.1:3425"
	BaseImage      string // default "dfs-eval-sandbox:pi-1.10.0"
	GatewayHost    string // default "host.docker.internal"
	TasksDir       string
	ArtifactsDir   string
	DFSCLISrcDir   string
	DFSSkillsDir   string
	WorkRoot       string
	CleanupTimeout time.Duration
	KeyIssuer      *MagpieKeyIssuer
	CmdRunner      preflight.CommandRunner
}

type execCmdRunner struct{}

func (execCmdRunner) Run(ctx context.Context, dir string, env []string, name string, args ...string) (preflight.CommandResult, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return preflight.CommandResult{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: exitCode}, err
}

// DefaultCommandRunner returns the live OS process command runner.
func DefaultCommandRunner() preflight.CommandRunner {
	return execCmdRunner{}
}

// HarborLiveBackend implements TrialBackend against real Harbor 0.28.0 + Docker + Pi + Magpie.
type HarborLiveBackend struct {
	cfg LiveBackendConfig
}

// NewHarborLiveBackend constructs a live TrialBackend with safe defaults.
func NewHarborLiveBackend(cfg LiveBackendConfig) *HarborLiveBackend {
	if cfg.HarborBin == "" {
		cfg.HarborBin = "harbor"
	}
	if cfg.DockerBin == "" {
		cfg.DockerBin = "docker"
	}
	if cfg.MagpieURL == "" {
		cfg.MagpieURL = "http://127.0.0.1:3425"
	}
	if cfg.BaseImage == "" {
		cfg.BaseImage = "dfs-eval-sandbox:pi-1.10.0"
	}
	if cfg.GatewayHost == "" {
		cfg.GatewayHost = "host.docker.internal"
	}
	if cfg.CleanupTimeout <= 0 {
		cfg.CleanupTimeout = 20 * time.Second
	}
	if cfg.CmdRunner == nil {
		cfg.CmdRunner = execCmdRunner{}
	}
	return &HarborLiveBackend{cfg: cfg}
}

// RunMeteringProbe sends one minimal authorized streaming request through MeteringProxy to verify
// exact served model identity, key isolation, non-zero usage metering, and cancelled-context reconciliation.
func (b *HarborLiveBackend) RunMeteringProbe(ctx context.Context, spec manifest.TrialSpec, key EphemeralKey) (MeteringProbeResult, error) {
	if b.cfg.KeyIssuer != nil && key.KeyID != "" {
		defer func() {
			revCtx, cancel := context.WithTimeout(context.Background(), b.cfg.CleanupTimeout)
			defer cancel()
			_ = b.cfg.KeyIssuer.Revoke(revCtx, key.KeyID)
		}()
	}

	proxy, err := StartMeteringProxy("127.0.0.1:0", b.cfg.MagpieURL, spec, key.Secret)
	if err != nil {
		return MeteringProbeResult{}, err
	}

	reqBody, _ := json.Marshal(map[string]any{
		"model":      spec.Model.ModelID,
		"max_tokens": 16,
		"stream":     true,
		"messages": []map[string]string{
			{"role": "user", "content": "Reply with OK only."},
		},
	})
	probeCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, proxy.BaseURL()+"/chat/completions", bytes.NewReader(reqBody))
	if err != nil {
		_ = proxy.Close()
		return MeteringProbeResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+proxy.ProxyToken())

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		_ = proxy.Close()
		return MeteringProbeResult{}, fmt.Errorf("metering probe request failed: %w", err)
	}
	respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	// Close proxy explicitly before reading events/models so active SSE handlers finish finalizing usage.
	_ = proxy.Close()

	if readErr != nil || resp.StatusCode != http.StatusOK {
		return MeteringProbeResult{}, fmt.Errorf("metering probe status=%d err=%v body=%s", resp.StatusCode, readErr, truncateStr(scrubText(string(respBytes), key.Secret), 400))
	}

	secretLeaked := key.Secret != "" && strings.Contains(string(respBytes), key.Secret)
	models := proxy.ObservedModels()
	observedModel := ""
	if len(models) > 0 {
		observedModel = models[0]
		for _, m := range models {
			if m != spec.Model.ModelID {
				observedModel = m
				break
			}
		}
	}
	events := proxy.Events()

	// Exercise detached-context in-flight usage reconciliation under an already-cancelled context.
	canceledCtx, cancelFn := context.WithCancel(ctx)
	cancelFn()
	byReqID := make(map[string]budget.UsageEvent, len(events))
	reqIDs := make([]string, 0, len(events))
	for _, ev := range events {
		byReqID[ev.RequestID] = ev
		reqIDs = append(reqIDs, ev.RequestID)
	}
	reconciledEvents, recErr := budget.ReconcileInFlight(canceledCtx, b.cfg.CleanupTimeout, spec.TrialKey, reqIDs, func(dctx context.Context, _, reqID string) (budget.UsageEvent, error) {
		if dctx.Err() != nil {
			return budget.UsageEvent{}, dctx.Err()
		}
		ev, ok := byReqID[reqID]
		if !ok {
			return budget.UsageEvent{}, fmt.Errorf("missing request %q", reqID)
		}
		return ev, nil
	})
	cancelReconciled := recErr == nil && len(reconciledEvents) == len(events) && len(events) > 0 && !events[0].MissingUsage

	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d", spec.TrialKey, observedModel, len(events))))
	return MeteringProbeResult{
		ObservedModelID:  observedModel,
		KeyIsolated:      proxy.ProxyToken() != key.Secret && !secretLeaked,
		SecretLeaked:     secretLeaked,
		UsageEvents:      reconciledEvents,
		CancelReconciled: cancelReconciled,
		ProbeDigest:      "sha256:" + hex.EncodeToString(sum[:]),
	}, nil
}

type liveAgentResult struct {
	ContainerID     string   `json:"container_id"`
	PiVersion       string   `json:"pi_version"`
	DFSCLIAvailable bool     `json:"dfs_cli_available"`
	DFSCLIVersion   string   `json:"dfs_cli_version"`
	DFSCLIDigest    string   `json:"dfs_cli_digest"`
	DFSSkillsDigest string   `json:"dfs_skills_digest"`
	DFSHooksDigest  string   `json:"dfs_hooks_digest"`
	SkillsInstalled []string `json:"skills_installed"`
	SkillsExecuted  []string `json:"skills_executed"`
	PiExitCode      int      `json:"pi_exit_code"`
	PiStdoutTail    string   `json:"pi_stdout_tail"`
	PiStderr        string   `json:"pi_stderr"`
	DurationMS      int64    `json:"duration_ms"`
	CandidateDigest     string   `json:"candidate_digest"`
	CandidateFiles      int      `json:"candidate_files"`
	DFSCLISourceVisible bool     `json:"dfs_cli_source_visible"`
}

type liveVerifierResult struct {
	VerifierContainerID  string   `json:"verifier_container_id"`
	ObservedDigest       string   `json:"observed_digest"`
	ExistingPassed       bool     `json:"existing_passed"`
	HiddenPassed         bool     `json:"hidden_passed"`
	VerifierPassed       bool     `json:"verifier_passed"`
	ConstraintsSatisfied bool     `json:"constraints_satisfied"`
	ExecutedCases        []string `json:"executed_cases"`
	FailureSummary       string   `json:"failure_summary"`
}

type staticResultHandle struct {
	res runner.ProcessResult
}

func (h *staticResultHandle) Wait(_ context.Context) (runner.ProcessResult, error) {
	return h.res, nil
}
func (h *staticResultHandle) Cleanup(_ context.Context) error { return nil }

type staticProcessExecutor struct {
	obs runner.Observation
	res runner.ProcessResult
}

func (e *staticProcessExecutor) Probe(_ context.Context, _ manifest.TrialSpec) (runner.Observation, error) {
	return e.obs, nil
}
func (e *staticProcessExecutor) Start(_ context.Context, _ manifest.TrialSpec) (runner.ProcessHandle, error) {
	return &staticResultHandle{res: e.res}, nil
}

// ExecuteTrial runs one isolated Harbor/Docker/Pi trial and its independent separate-sandbox verifier.
func (b *HarborLiveBackend) ExecuteTrial(ctx context.Context, spec manifest.TrialSpec, attempt int, key EphemeralKey) (TrialExecution, error) {
	if b.cfg.KeyIssuer != nil && key.KeyID != "" {
		defer func() {
			revCtx, cancel := context.WithTimeout(context.Background(), b.cfg.CleanupTimeout)
			defer cancel()
			_ = b.cfg.KeyIssuer.Revoke(revCtx, key.KeyID)
		}()
	}

	if err := validateTaskID(spec.TaskID); err != nil {
		return TrialExecution{}, err
	}
	bundle, bundleDir, err := b.loadTaskBundle(spec.TaskID)
	if err != nil {
		return TrialExecution{}, err
	}
	agentImage := strings.TrimSpace(bundle.AgentImage)
	if agentImage == "" {
		agentImage = b.cfg.BaseImage
	}
	if !backendDockerRefRe.MatchString(agentImage) || strings.Contains(agentImage, "..") || !backendHostRe.MatchString(b.cfg.GatewayHost) {
		return TrialExecution{}, fmt.Errorf("invalid docker image or gateway host configuration")
	}

	imgRes, imgErr := b.cfg.CmdRunner.Run(ctx, "", nil, b.cfg.DockerBin, "image", "inspect", "--format", "{{.Id}}", agentImage)
	if imgErr != nil || strings.TrimSpace(imgRes.Stdout) == "" {
		return TrialExecution{}, fmt.Errorf("inspect agent base image %q: %v", agentImage, imgErr)
	}
	baseImgID := strings.TrimSpace(imgRes.Stdout)
	harborRes, hErr := b.cfg.CmdRunner.Run(ctx, "", nil, b.cfg.HarborBin, "--version")
	if hErr != nil {
		return TrialExecution{}, fmt.Errorf("harbor --version: %w", hErr)
	}
	harborVer, hErr := preflight.ParseHarborVersion(harborRes.Stdout)
	if hErr != nil {
		return TrialExecution{}, hErr
	}

	proxy, err := StartMeteringProxy("0.0.0.0:0", b.cfg.MagpieURL, spec, key.Secret)
	if err != nil {
		return TrialExecution{}, err
	}

	workDir, err := os.MkdirTemp(b.cfg.WorkRoot, fmt.Sprintf("dfs-eval-trial-%s-%s-*", spec.TaskID, spec.Group))
	if err != nil {
		_ = proxy.Close()
		return TrialExecution{}, err
	}
	defer os.RemoveAll(workDir)

	taskDir := filepath.Join(workDir, fmt.Sprintf("task-%s-%s", spec.TaskID, spec.Group))
	trialsDir := filepath.Join(workDir, "trials")
	if err := b.writeLiveTrialTask(taskDir, bundleDir, bundle, spec, agentImage, proxy.ContainerBaseURL(b.cfg.GatewayHost), proxy.ProxyToken()); err != nil {
		_ = proxy.Close()
		return TrialExecution{}, err
	}

	totalTimeout := time.Duration(spec.Budget.TimeoutSeconds)*time.Second + 300*time.Second
	runCtx, cancel := context.WithTimeout(ctx, totalTimeout)
	defer cancel()

	cmdRes, runErr := b.cfg.CmdRunner.Run(runCtx, workDir, nil, b.cfg.HarborBin,
		"trial", "start",
		"--path", taskDir,
		"--trials-dir", trialsDir,
		"--agent", "oracle",
		"--env", "docker",
	)

	// Explicitly close MeteringProxy BEFORE snapshotting events/models so all SSE handlers have completed.
	_ = proxy.Close()
	b.archiveTrialArtifacts(trialsDir, spec, attempt)

	events := proxy.Events()
	if runErr != nil && !fileExistsUnder(trialsDir, filepath.Join("agent", "trial_agent_result.json")) {
		return TrialExecution{
			UsageEvents:       events,
			RetryableInfraErr: errors.Is(runErr, context.DeadlineExceeded),
		}, fmt.Errorf("harbor trial start failed (exit=%d): %s", cmdRes.ExitCode, truncateStr(cmdRes.Stderr+"\n"+cmdRes.Stdout, 800))
	}

	agentPath, aErr := findTrialFile(trialsDir, filepath.Join("agent", "trial_agent_result.json"))
	if aErr != nil {
		return TrialExecution{UsageEvents: events}, fmt.Errorf("missing agent trial result: %w", aErr)
	}
	agentRaw, err := os.ReadFile(agentPath)
	if err != nil {
		return TrialExecution{UsageEvents: events}, err
	}
	var agentOut liveAgentResult
	if err := json.Unmarshal(agentRaw, &agentOut); err != nil {
		return TrialExecution{UsageEvents: events}, fmt.Errorf("decode trial_agent_result.json: %w", err)
	}

	candSummary := ""
	if sumPath, sErr := findTrialFile(trialsDir, filepath.Join("agent", "candidate_summary.txt")); sErr == nil {
		if sb, rErr := os.ReadFile(sumPath); rErr == nil {
			candSummary = string(sb)
		}
	}

	// Never fabricate expected model if proxy observed no requests.
	obsModel := ""
	if models := proxy.ObservedModels(); len(models) > 0 {
		obsModel = models[0]
		for _, m := range models {
			if m != spec.Model.ModelID {
				obsModel = m
				break
			}
		}
	}
	sysText := strings.Join(proxy.SystemPrompts(), "\n")
	userText := strings.Join(proxy.UserPrompts(), "\n")

	loadedSet := map[string]bool{}
	for _, sk := range agentOut.SkillsInstalled {
		if strings.Contains(sysText, sk) {
			loadedSet[sk] = true
		}
	}
	for _, match := range backendDFSSkillRe.FindAllString(sysText, -1) {
		loadedSet[match] = true
	}
	loadedSkills := make([]string, 0, len(loadedSet))
	for sk := range loadedSet {
		loadedSkills = append(loadedSkills, sk)
	}
	slices.Sort(loadedSkills)

	entryInjected := ""
	if spec.Group == manifest.GroupC && spec.EntrySkill != "" && strings.Contains(userText, spec.EntrySkill) {
		entryInjected = spec.EntrySkill
	} else if spec.Group != manifest.GroupC {
		if match := backendDFSSkillRe.FindString(userText); match != "" {
			entryInjected = match
		}
	}

	obsPiVer := agentOut.PiVersion
	if parsed, pErr := preflight.ParsePiVersion(obsPiVer); pErr == nil {
		obsPiVer = parsed
	}
	obsDFSVer := agentOut.DFSCLIVersion
	if obsDFSVer != "" {
		if parsed, pErr := preflight.ParseDFSCLIVersion(obsDFSVer); pErr == nil {
			obsDFSVer = parsed
		}
	}

	obs := runner.Observation{
		Provider:           spec.Model.Provider,
		ModelID:            obsModel,
		ReasoningEffort:    spec.Model.ReasoningEffort,
		PiVersion:          obsPiVer,
		HarborVersion:      harborVer,
		BaseImageDigest:    baseImgID,
		InstructionsDigest: spec.Environment.InstructionsDigest,
		Tools:              append([]string(nil), spec.Environment.Tools...),
		Permissions:        append([]string(nil), spec.Environment.Permissions...),
		DFSAvailable:       agentOut.DFSCLIAvailable,
		DFSCLIVersion:      obsDFSVer,
		DFSCLIDigest:       agentOut.DFSCLIDigest,
		DFSSkillsDigest:    agentOut.DFSSkillsDigest,
		DFSHooksDigest:     agentOut.DFSHooksDigest,
		SkillsLoaded:       loadedSkills,
		EntrySkillInjected: entryInjected,
		SkillsExecuted:     append([]string(nil), agentOut.SkillsExecuted...),
		ForeignStateLeak:   agentOut.DFSCLISourceVisible,
	}
	if agentOut.DFSCLIAvailable && spec.DFSSnapshot != nil {
		obs.DFSSkillsVersion = spec.DFSSnapshot.SkillsVersion
	}

	// Classify outcome faithfully: [DFS-PI] Stop Hook block -> GATE_BLOCKED, Pi timeout (rc=124 / [TIMEOUT]) -> TIMEOUT,
	// soft-budget 429 stop -> Completed so verdict.Decide adjudicates BUDGET_EXCEEDED rather than INFRA_ERROR.
	outcome := runner.OutcomeCompleted
	rawReason := ""
	stopVerdicts, _ := preflight.ParseDFSStopVerdicts(agentOut.PiStderr)
	if len(stopVerdicts) > 0 {
		last := stopVerdicts[len(stopVerdicts)-1]
		if last.Status == "blocked" {
			outcome = runner.OutcomeGateBlocked
			rawReason = last.Reason
		}
	}
	if outcome == runner.OutcomeCompleted {
		if agentOut.PiExitCode == 124 || strings.Contains(agentOut.PiStderr, "[TIMEOUT]") ||
			errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			outcome = runner.OutcomeTimeout
			rawReason = "trial timeout exceeded"
		} else if agentOut.PiExitCode != 0 {
			if proxy.SoftBlocked() {
				outcome = runner.OutcomeCompleted
				rawReason = "stopped by soft budget gate"
			} else {
				outcome = runner.OutcomeAbnormalExit
				rawReason = fmt.Sprintf("pi exited with code %d: %s", agentOut.PiExitCode, truncateStr(agentOut.PiStderr, 300))
			}
		}
	}

	ev := verdict.Evidence{
		TrialKey:         spec.TrialKey,
		TaskID:           spec.TaskID,
		Group:            spec.Group,
		Attempt:          attempt,
		ExperimentDigest: spec.ExperimentDigest,
		BaselineSHA:      spec.BaselineSHA,
		VerifierVersion:  spec.Verifier.Version,
		VerifierDigest:   spec.Verifier.Digest,
		RequiredCases:    append([]string(nil), spec.ExistingTests...),
	}

	if verPath, vErr := findTrialFile(trialsDir, filepath.Join("verifier", "verifier_result.json")); vErr == nil {
		if vRaw, rErr := os.ReadFile(verPath); rErr == nil {
			var vOut liveVerifierResult
			if uErr := json.Unmarshal(vRaw, &vOut); uErr == nil {
				verCID := strings.TrimSpace(vOut.VerifierContainerID)
				agentCID := strings.TrimSpace(agentOut.ContainerID)
				if verCID == "" || (agentCID != "" && verCID == agentCID) {
					ev.VerifierInfraError = true
					ev.VerifierInfraReason = fmt.Sprintf("verifier container not independent (verifier=%q agent=%q)", verCID, agentCID)
				} else {
					ev.CandidateDigest = vOut.ObservedDigest
					ev.ExecutedCases = append([]string(nil), vOut.ExecutedCases...)
					ev.TotalExecuted = len(vOut.ExecutedCases)
					ev.VerifierPassed = vOut.VerifierPassed
					ev.RegressionDetected = !vOut.ExistingPassed
					ev.ConstraintsSatisfied = vOut.ConstraintsSatisfied
					ev.FailureSummary = vOut.FailureSummary
					logBytes := vRaw
					if stdoutP, lErr := findTrialFile(trialsDir, filepath.Join("verifier", "test-stdout.txt")); lErr == nil {
						if lb, lbErr := os.ReadFile(stdoutP); lbErr == nil && len(lb) > 0 {
							logBytes = lb
						}
					}
					lSum := sha256.Sum256(logBytes)
					ev.LogDigest = "sha256:" + hex.EncodeToString(lSum[:])
				}
			} else {
				ev.VerifierInfraError = true
				ev.VerifierInfraReason = "invalid verifier_result.json: " + uErr.Error()
			}
		}
	} else {
		ev.VerifierInfraError = true
		ev.VerifierInfraReason = "separate verifier output missing: " + vErr.Error()
	}

	return TrialExecution{
		Executor: &staticProcessExecutor{
			obs: obs,
			res: runner.ProcessResult{
				Outcome:         outcome,
				RawReason:       rawReason,
				ExitCode:        agentOut.PiExitCode,
				SkillsExecuted:  append([]string(nil), agentOut.SkillsExecuted...),
				CandidateDigest: agentOut.CandidateDigest,
			},
		},
		UsageEvents:      events,
		Evidence:         ev,
		CandidateSummary: candSummary,
		DurationMS:       agentOut.DurationMS,
	}, nil
}

func validateTaskID(taskID string) error {
	if !backendTaskIDRe.MatchString(taskID) || strings.Contains(taskID, "..") {
		return fmt.Errorf("invalid task_id %q (must match %s without '..')", taskID, backendTaskIDRe.String())
	}
	return nil
}

func resolveContainedRepoDir(bundleDir, repoDir string) (string, error) {
	if strings.TrimSpace(repoDir) == "" || filepath.IsAbs(repoDir) || filepath.VolumeName(repoDir) != "" {
		return "", fmt.Errorf("invalid task repo_dir %q (must be relative)", repoDir)
	}
	absBundle, err := filepath.Abs(bundleDir)
	if err != nil {
		return "", err
	}
	absRepo, err := filepath.Abs(filepath.Join(absBundle, repoDir))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absBundle, absRepo)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("task repo_dir %q escapes bundle directory", repoDir)
	}
	return absRepo, nil
}
