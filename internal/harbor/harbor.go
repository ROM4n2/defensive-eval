package harbor

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"dfs-eval/internal/coordinator"
	"dfs-eval/internal/core"
	"dfs-eval/internal/domain"
	"dfs-eval/internal/experiment"
	"dfs-eval/internal/manifest"
	"dfs-eval/internal/preflight"
	"dfs-eval/internal/runner"
	"dfs-eval/internal/store"
)

//go:embed agent.py
var agentBridgeScript string

const (
	AdmissionSchemaVersion = "admission/1"
	ProtocolVersion        = "eval-process/1"
	EvidenceVersion        = "observed/1"
	DefaultAgentImportPath = "dfs_eval_harbor_agent:EvalProcessV1Agent"
)

var (
	ErrAdmissionRequired = errors.New("live Harbor admission required")
	ErrLiveRequired      = errors.New("offline probe cannot grant live admission")
	ErrOracleForbidden   = errors.New("oracle solution channel is forbidden in vNext Harbor bridge")
	ErrAssetDrift        = errors.New("runtime asset or image drifted from admitted snapshot")
	ErrAgentTimeout      = errors.New("harbor agent timed out")
	ErrPaidCellRejected  = errors.New("zero-cost Harbor bridge rejects model-bound or non-zero-budget cells")
	dockerRefRe          = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,255}$`)
)

type Config struct {
	HarborBin             string
	DockerBin             string
	AgentImportPath       string
	GatewayHost           string
	ListenAddr            string
	WorkRoot              string
	ProbeTimeout          time.Duration
	CleanupTimeout        time.Duration
	CmdRunner             preflight.CommandRunner
	SubjectScripts        map[string]string // optional adapter -> script body for controlled subjects
	BaselineFiles         map[string]string // optional rel_path -> content for controlled verifier baseline
	LiveAuthorized        bool
	ZeroCostOnly          bool
	RequireGatewayTraffic bool
}

type Admission struct {
	SchemaVersion    string                         `json:"schema_version"`
	PlanID           string                         `json:"plan_id"`
	SuiteID          string                         `json:"suite_id,omitempty"`
	HarborVersion    string                         `json:"harbor_version"`
	ProtocolVersion  string                         `json:"protocol_version"`
	EvidenceVersion  string                         `json:"evidence_version"`
	EvidenceSource   string                         `json:"evidence_source"`
	ImageDigests     map[string]string              `json:"image_digests"`
	Capabilities     map[string]runner.Capabilities `json:"capabilities"`
	SeparateVerifier bool                           `json:"separate_verifier"`
	NoOracleChannel  bool                           `json:"no_oracle_channel"`
	ZeroCostEndpoint bool                           `json:"zero_cost_endpoint"`
	Isolated         bool                           `json:"isolated"`
	TimeoutVerified  bool                           `json:"timeout_verified"`
	M1M3Verified     bool                           `json:"m1_m3_verified"`
	Admitted         bool                           `json:"admitted"`
	FailureReasons   []string                       `json:"failure_reasons,omitempty"`
	AdmissionDigest  string                         `json:"admission_digest"`
}

type Observation struct {
	Process             runner.ProcessObservation
	Verifier            experiment.VerifierObservation
	Expected            string
	Actual              string
	AgentContainerID    string
	VerifierContainerID string
	CandidateDigest     string
	Artifacts           map[string][]byte
	DurationMS          int64
	Isolated            bool
	RawReason           string
}

type Harbor struct {
	cfg       Config
	plan      core.Plan
	admission Admission
	bound     bool
}

func New(cfg Config) *Harbor {
	if strings.TrimSpace(cfg.HarborBin) == "" {
		cfg.HarborBin = "harbor"
	}
	if strings.TrimSpace(cfg.DockerBin) == "" {
		cfg.DockerBin = "docker"
	}
	if strings.TrimSpace(cfg.AgentImportPath) == "" {
		cfg.AgentImportPath = DefaultAgentImportPath
	}
	if strings.TrimSpace(cfg.GatewayHost) == "" {
		cfg.GatewayHost = "host.docker.internal"
	}
	if strings.TrimSpace(cfg.ListenAddr) == "" {
		cfg.ListenAddr = "0.0.0.0:0"
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = 60 * time.Second
	}
	if cfg.CleanupTimeout <= 0 {
		cfg.CleanupTimeout = 10 * time.Second
	}
	return &Harbor{cfg: cfg}
}

func (h *Harbor) BindAdmission(plan core.Plan, adm Admission) error {
	if err := VerifyAdmission(plan, adm); err != nil {
		return err
	}
	h.plan = plan
	h.admission = adm
	h.bound = true
	return nil
}

func (h *Harbor) validateBridgeConfig() error {
	if strings.EqualFold(strings.TrimSpace(h.cfg.AgentImportPath), "oracle") ||
		strings.Contains(strings.ToLower(h.cfg.AgentImportPath), "oracle") {
		return ErrOracleForbidden
	}
	if h.cfg.CmdRunner == nil {
		return fmt.Errorf("%w: command runner not configured", ErrAdmissionRequired)
	}
	return nil
}

func computeAdmissionDigest(adm Admission) (string, error) {
	adm.AdmissionDigest = ""
	raw, err := json.Marshal(adm)
	if err != nil {
		return "", err
	}
	c, err := core.Canonical(raw)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(c))
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func VerifyAdmission(plan core.Plan, adm Admission) error {
	if _, err := core.NewRun(plan, "verify-check"); err != nil {
		return fmt.Errorf("%w: invalid plan: %v", ErrAdmissionRequired, err)
	}
	if adm.SchemaVersion != AdmissionSchemaVersion {
		return fmt.Errorf("%w: unsupported admission schema %q", ErrAdmissionRequired, adm.SchemaVersion)
	}
	if !adm.Admitted {
		return fmt.Errorf("%w: admitted=false", ErrAdmissionRequired)
	}
	if adm.EvidenceSource != string(preflight.EvidenceLive) {
		return fmt.Errorf("%w: evidence_source=%q (must be live)", ErrAdmissionRequired, adm.EvidenceSource)
	}
	if strings.TrimSpace(adm.HarborVersion) == "" {
		return fmt.Errorf("%w: missing harbor_version", ErrAdmissionRequired)
	}
	if adm.PlanID != plan.ID || adm.SuiteID != plan.Definition.SuiteID {
		return fmt.Errorf("%w: admission plan/suite mismatch", ErrAdmissionRequired)
	}
	if adm.ProtocolVersion != ProtocolVersion || adm.EvidenceVersion != EvidenceVersion {
		return fmt.Errorf("%w: protocol/evidence version mismatch", ErrAdmissionRequired)
	}
	if !adm.SeparateVerifier || !adm.NoOracleChannel || !adm.ZeroCostEndpoint || !adm.Isolated || !adm.TimeoutVerified || !adm.M1M3Verified {
		return fmt.Errorf("%w: incomplete harbor admission invariants", ErrAdmissionRequired)
	}
	if len(adm.FailureReasons) > 0 {
		return fmt.Errorf("%w: admission carries failure reasons", ErrAdmissionRequired)
	}
	for _, cell := range plan.Cells {
		if adm.ZeroCostEndpoint && (strings.TrimSpace(cell.Spec.Subject.Model) != "" || cell.Spec.Binding.MaxNanoUSD != "0") {
			return fmt.Errorf("%w: zero-cost admission cannot run paid/model-bound cell %s", ErrPaidCellRejected, cell.ID)
		}
		img := strings.TrimSpace(adm.ImageDigests[cell.Spec.Binding.Environment])
		if img == "" {
			return fmt.Errorf("%w: missing image digest for %q", ErrAdmissionRequired, cell.Spec.Binding.Environment)
		}
		caps, ok := adm.Capabilities[cell.SubjectID]
		if !ok || caps.Protocol != ProtocolVersion || !slices.Contains(caps.Inputs, cell.Spec.Task.Domain) {
			return fmt.Errorf("%w: missing eval-process/1 capabilities for subject %q domain %q", ErrAdmissionRequired, cell.SubjectID, cell.Spec.Task.Domain)
		}
	}
	expected, err := computeAdmissionDigest(adm)
	if err != nil || adm.AdmissionDigest == "" || adm.AdmissionDigest != expected {
		return fmt.Errorf("%w: admission digest mismatch", ErrAdmissionRequired)
	}
	return nil
}

func (h *Harbor) inspectImage(ctx context.Context, env string) (string, error) {
	if !dockerRefRe.MatchString(env) || strings.Contains(env, "..") {
		return "", fmt.Errorf("unsafe environment image ref %q", env)
	}
	res, err := h.cfg.CmdRunner.Run(ctx, "", nil, h.cfg.DockerBin, "image", "inspect", "--format", "{{.Id}}", env)
	if err != nil || strings.TrimSpace(res.Stdout) == "" {
		return "", fmt.Errorf("docker image inspect %q failed: %v", env, err)
	}
	return strings.TrimSpace(res.Stdout), nil
}

func (h *Harbor) Probe(ctx context.Context, plan core.Plan) (Admission, error) {
	adm := Admission{
		SchemaVersion:   AdmissionSchemaVersion,
		PlanID:          plan.ID,
		SuiteID:         plan.Definition.SuiteID,
		ProtocolVersion: ProtocolVersion,
		EvidenceVersion: EvidenceVersion,
		EvidenceSource:  string(preflight.EvidenceSimulated),
		ImageDigests:    map[string]string{},
		Capabilities:    map[string]runner.Capabilities{},
		NoOracleChannel: true,
	}
	if _, err := core.NewRun(plan, "probe-check"); err != nil {
		return adm, err
	}
	for _, cell := range plan.Cells {
		if h.cfg.ZeroCostOnly && (strings.TrimSpace(cell.Spec.Subject.Model) != "" || cell.Spec.Binding.MaxNanoUSD != "0") {
			return adm, fmt.Errorf("%w: cell %s", ErrPaidCellRejected, cell.ID)
		}
	}
	if err := h.validateBridgeConfig(); err != nil {
		adm.FailureReasons = append(adm.FailureReasons, err.Error())
		return adm, err
	}

	hRes, err := h.cfg.CmdRunner.Run(ctx, "", nil, h.cfg.HarborBin, "--version")
	if err != nil {
		return adm, fmt.Errorf("harbor --version: %w", err)
	}
	hVer, err := preflight.ParseHarborVersion(hRes.Stdout)
	if err != nil {
		return adm, err
	}
	adm.HarborVersion = hVer

	for _, cell := range plan.Cells {
		env := cell.Spec.Binding.Environment
		if _, ok := adm.ImageDigests[env]; !ok {
			digest, err := h.inspectImage(ctx, env)
			if err != nil {
				return adm, err
			}
			adm.ImageDigests[env] = digest
		}
	}

	gw, err := preflight.StartMockGateway(h.cfg.ListenAddr, "harbor-probe")
	if err != nil {
		return adm, err
	}
	defer gw.Close()
	gatewayContainerURL := gw.ContainerBaseURL(h.cfg.GatewayHost)

	// Probe each distinct (subject, domain, assessment, environment) surface with good & bad candidates.
	probedSurfaces := map[string]bool{}
	for _, cell := range plan.Cells {
		surfaceKey := strings.Join([]string{cell.SubjectID, cell.TaskID, cell.AssessmentID, cell.Spec.Binding.Environment}, "|")
		if probedSurfaces[surfaceKey] {
			continue
		}
		probedSurfaces[surfaceKey] = true

		goodObs, err := h.runControlledProbe(ctx, cell, "good", gatewayContainerURL)
		if err != nil {
			return adm, fmt.Errorf("good probe for %s: %w", cell.SubjectID, err)
		}
		badObs, err := h.runControlledProbe(ctx, cell, "bad", gatewayContainerURL)
		if err != nil {
			return adm, fmt.Errorf("bad probe for %s: %w", cell.SubjectID, err)
		}
		if err := verifyProbePair(cell, goodObs, badObs); err != nil {
			return adm, err
		}
		if prev, exists := adm.Capabilities[cell.SubjectID]; exists {
			adm.Capabilities[cell.SubjectID] = mergeCapabilities(prev, goodObs.caps)
		} else {
			adm.Capabilities[cell.SubjectID] = goodObs.caps
		}
		adm.SeparateVerifier = true
		adm.Isolated = true
		adm.M1M3Verified = true
	}
	if h.cfg.RequireGatewayTraffic && len(gw.Requests()) == 0 {
		return adm, errors.New("zero-cost mock gateway observed zero probe requests")
	}
	adm.ZeroCostEndpoint = true

	if err := h.probeTimeoutAndCleanup(ctx, plan.Cells[0]); err != nil {
		return adm, err
	}
	adm.TimeoutVerified = true

	if !h.cfg.LiveAuthorized {
		adm.EvidenceSource = string(preflight.EvidenceSimulated)
		adm.Admitted = false
		adm.FailureReasons = append(adm.FailureReasons, ErrLiveRequired.Error())
		adm.AdmissionDigest, _ = computeAdmissionDigest(adm)
		return adm, ErrLiveRequired
	}

	adm.EvidenceSource = string(preflight.EvidenceLive)
	adm.Admitted = true
	digest, err := computeAdmissionDigest(adm)
	if err != nil {
		return adm, err
	}
	adm.AdmissionDigest = digest
	return adm, nil
}

func mergeCapabilities(a, b runner.Capabilities) runner.Capabilities {
	for _, in := range b.Inputs {
		if !slices.Contains(a.Inputs, in) {
			a.Inputs = append(a.Inputs, in)
		}
	}
	for _, out := range b.Outputs {
		if !slices.Contains(a.Outputs, out) {
			a.Outputs = append(a.Outputs, out)
		}
	}
	a.Events = a.Events || b.Events
	return a
}

type probeOutcome struct {
	obs  Observation
	caps runner.Capabilities
}

func outputTypesForDomain(dom string) []string {
	if strings.HasPrefix(dom, "engineering") {
		return []string{"engineering.candidate/1"}
	}
	return []string{dom + ".out"}
}

func (h *Harbor) runControlledProbe(ctx context.Context, cell core.FrozenCell, label, gatewayURL string) (probeOutcome, error) {
	req := runner.Request{
		Protocol:    ProtocolVersion,
		Attempt:     "probe-" + label + "-" + cell.SubjectID[:min(12, len(cell.SubjectID))],
		Input:       runner.Artifact{Type: cell.Spec.Task.Domain, Path: "task.json"},
		OutputTypes: outputTypesForDomain(cell.Spec.Task.Domain),
		TimeoutMS:   cell.Spec.Binding.TimeoutMS,
	}
	obs, caps, err := h.executeTrialDir(ctx, cell, req, "probe-"+label, gatewayURL)
	return probeOutcome{obs: obs, caps: caps}, err
}

func verifyProbePair(cell core.FrozenCell, good, bad probeOutcome) error {
	for _, item := range []probeOutcome{good, bad} {
		if item.obs.AgentContainerID == "" || item.obs.VerifierContainerID == "" || item.obs.AgentContainerID == item.obs.VerifierContainerID {
			return errors.New("separate verifier container check failed")
		}
		if !item.obs.Isolated {
			return errors.New("sandbox isolation violation detected")
		}
		if item.obs.CandidateDigest == "" || item.obs.Verifier.ObservedDigest != item.obs.CandidateDigest {
			return errors.New("candidate digest drift detected between agent output and verifier")
		}
	}
	if strings.HasPrefix(cell.Spec.Task.Domain, "engineering") {
		spec := manifest.TrialSpec{
			ExistingTests:   cell.Spec.Assessment.Required,
			HardConstraints: cell.Spec.Task.Constraints,
		}
		goodEv, err := experiment.CollectEvidence(experiment.Requirements{Spec: spec, Attempt: 1, AgentContainer: good.obs.AgentContainerID}, good.obs.Verifier)
		if err != nil {
			return fmt.Errorf("good probe failed M1 evidence check: %w", err)
		}
		if !goodEv.VerifierPassed || goodEv.RegressionDetected || !goodEv.ConstraintsSatisfied {
			return errors.New("good probe failed to pass target, regression, or constraint checks")
		}
		badEv, err := experiment.CollectEvidence(experiment.Requirements{Spec: spec, Attempt: 1, AgentContainer: bad.obs.AgentContainerID}, bad.obs.Verifier)
		if err != nil {
			return fmt.Errorf("bad probe failed M1 evidence check: %w", err)
		}
		if badEv.VerifierPassed && !badEv.RegressionDetected && badEv.ConstraintsSatisfied {
			return errors.New("bad probe candidate erroneously passed verifier")
		}
		return nil
	}
	if good.obs.Expected == "" || good.obs.Actual == "" || good.obs.Expected != good.obs.Actual {
		return errors.New("good non-engineering probe did not satisfy expected outcome")
	}
	if bad.obs.Expected == "" || bad.obs.Actual == "" || bad.obs.Expected == bad.obs.Actual {
		return errors.New("bad non-engineering probe erroneously matched expected outcome")
	}
	return nil
}

func sanitizeTrialName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "trial"
	}
	if len(out) > 48 {
		out = out[:48]
	}
	return out
}

func (h *Harbor) cleanupTrialContainers(trialName string) error {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), h.cfg.CleanupTimeout)
	defer cancel()

	psRes, psErr := h.cfg.CmdRunner.Run(cleanupCtx, "", nil, h.cfg.DockerBin, "ps", "-aq", "--filter", "name="+trialName)
	if psErr != nil {
		return fmt.Errorf("docker ps residue check: %w", psErr)
	}
	ids := nonEmptyLines(psRes.Stdout)
	if len(ids) > 0 {
		rmArgs := append([]string{"rm", "-f"}, ids...)
		if _, rmErr := h.cfg.CmdRunner.Run(cleanupCtx, "", nil, h.cfg.DockerBin, rmArgs...); rmErr != nil {
			return fmt.Errorf("docker rm -f %v: %w", ids, rmErr)
		}
		afterRes, afterErr := h.cfg.CmdRunner.Run(cleanupCtx, "", nil, h.cfg.DockerBin, "ps", "-aq", "--filter", "name="+trialName)
		if afterErr != nil || len(nonEmptyLines(afterRes.Stdout)) > 0 {
			return fmt.Errorf("residual containers remain after cleanup: %q %v", strings.TrimSpace(afterRes.Stdout), afterErr)
		}
	}
	return nil
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, ln := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if trimmed := strings.TrimSpace(ln); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func hasHarborAgentTimeout(trialsDir string) bool {
	trialRoot, err := findSingleTrialDir(trialsDir)
	if err != nil {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(trialRoot, "result.json"))
	if err != nil {
		return false
	}
	var tr struct {
		ExceptionInfo *struct {
			ExceptionType string `json:"exception_type"`
		} `json:"exception_info"`
	}
	if err := json.Unmarshal(raw, &tr); err != nil || tr.ExceptionInfo == nil {
		return false
	}
	return tr.ExceptionInfo.ExceptionType == "AgentTimeoutError"
}

func removeDirWithRetry(dir string, timeout time.Duration) error {
	deadline := time.Now().Add(min(timeout, 3*time.Second))
	var err error
	for {
		err = os.RemoveAll(dir)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (h *Harbor) probeTimeoutAndCleanup(ctx context.Context, cell core.FrozenCell) error {
	nonce := fmt.Sprintf("probe-timeout-%d", time.Now().UnixNano())
	trialName := sanitizeTrialName("dfs-eval-" + nonce)
	workDir, err := os.MkdirTemp(h.cfg.WorkRoot, "dfs-harbor-timeout-*")
	if err != nil {
		return err
	}
	taskDir := filepath.Join(workDir, "task-timeout")
	trialsDir := filepath.Join(workDir, "trials")
	if err := h.stageTaskDir(taskDir, cell, runner.Request{
		Protocol:    ProtocolVersion,
		Attempt:     nonce,
		Input:       runner.Artifact{Type: cell.Spec.Task.Domain, Path: "task.json"},
		OutputTypes: outputTypesForDomain(cell.Spec.Task.Domain),
		TimeoutMS:   1000,
	}, "", "probe-timeout"); err != nil {
		_ = removeDirWithRetry(workDir, h.cfg.CleanupTimeout)
		return err
	}

	probeCtx, cancel := context.WithTimeout(ctx, h.cfg.ProbeTimeout)
	defer cancel()
	cmdRes, runErr := h.cfg.CmdRunner.Run(probeCtx, "", buildAgentEnv(filepath.Join(taskDir, "bridge"), ""), h.cfg.HarborBin,
		"trial", "start",
		"--trial-name", trialName,
		"--path", taskDir,
		"--trials-dir", trialsDir,
		"--agent", h.cfg.AgentImportPath,
		"--agent-kwarg", "task_dir="+taskDir,
		"--env", "docker",
	)

	// Harbor 0.28.0 exits 0 on AgentTimeoutError and records exception_info in trialsDir/<trial>/result.json.
	harborTimedOut := hasHarborAgentTimeout(trialsDir) ||
		strings.Contains(cmdRes.Stdout+cmdRes.Stderr, "AgentTimeoutError")
	timedOut := harborTimedOut ||
		errors.Is(runErr, context.DeadlineExceeded) ||
		errors.Is(probeCtx.Err(), context.DeadlineExceeded) ||
		cmdRes.ExitCode == 124

	cleanupErr := h.cleanupTrialContainers(trialName)
	rmDirErr := removeDirWithRetry(workDir, h.cfg.CleanupTimeout)
	if cleanupErr != nil {
		return cleanupErr
	}
	if rmDirErr != nil {
		return fmt.Errorf("remove timeout temp dir: %w", rmDirErr)
	}
	if _, statErr := os.Stat(workDir); !errors.Is(statErr, os.ErrNotExist) {
		return errors.New("residual temporary directory after timeout cleanup")
	}
	if !timedOut {
		return fmt.Errorf("timeout probe did not observe timeout outcome (err=%v, exit=%d)", runErr, cmdRes.ExitCode)
	}
	return nil
}

func (h *Harbor) Execute(ctx context.Context, lease store.Lease, req runner.Request) (Observation, error) {
	if !h.bound {
		return Observation{}, ErrAdmissionRequired
	}
	if err := VerifyAdmission(h.plan, h.admission); err != nil {
		return Observation{}, err
	}
	for _, cell := range h.plan.Cells {
		if h.cfg.ZeroCostOnly && (strings.TrimSpace(cell.Spec.Subject.Model) != "" || cell.Spec.Binding.MaxNanoUSD != "0") {
			return Observation{}, fmt.Errorf("%w: cell %s", ErrPaidCellRejected, cell.ID)
		}
	}
	if err := h.validateBridgeConfig(); err != nil {
		return Observation{}, err
	}
	if lease.Token == "" || req.Attempt != lease.Token {
		return Observation{}, errors.New("lease/request attempt mismatch")
	}
	var cell *core.FrozenCell
	if rawCellID, ok := req.Extensions["dfs.cell_id"]; ok {
		var wantedID string
		if err := json.Unmarshal(rawCellID, &wantedID); err != nil || wantedID == "" {
			return Observation{}, errors.New("invalid dfs.cell_id extension")
		}
		for i := range h.plan.Cells {
			if h.plan.Cells[i].ID == wantedID {
				cell = &h.plan.Cells[i]
				break
			}
		}
		if cell == nil {
			return Observation{}, fmt.Errorf("cell %q not in admitted plan", wantedID)
		}
	} else {
		var matches []*core.FrozenCell
		for i := range h.plan.Cells {
			if h.plan.Cells[i].Spec.Task.Domain == req.Input.Type {
				matches = append(matches, &h.plan.Cells[i])
			}
		}
		if len(matches) == 0 {
			return Observation{}, errors.New("request does not match admitted plan cell")
		}
		if len(matches) > 1 {
			return Observation{}, errors.New("ambiguous cell selection in multi-cell plan; specify extensions[\"dfs.cell_id\"]")
		}
		cell = matches[0]
	}
	return h.executeCell(ctx, *cell, req)
}

func (h *Harbor) executeCell(ctx context.Context, cell core.FrozenCell, req runner.Request) (Observation, error) {
	currentImg, err := h.inspectImage(ctx, cell.Spec.Binding.Environment)
	if err != nil {
		return Observation{}, err
	}
	if currentImg != h.admission.ImageDigests[cell.Spec.Binding.Environment] {
		return Observation{}, fmt.Errorf("%w: environment %q image %s != admitted %s",
			ErrAssetDrift, cell.Spec.Binding.Environment, currentImg, h.admission.ImageDigests[cell.Spec.Binding.Environment])
	}
	timeoutMS := req.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = cell.Spec.Binding.TimeoutMS
	}
	const maxTimeoutMS = (math.MaxInt64 / int64(time.Millisecond)) - 60_000
	if timeoutMS <= 0 || timeoutMS > maxTimeoutMS {
		return Observation{}, fmt.Errorf("timeout_ms out of range: %d", timeoutMS)
	}
	execCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond+60*time.Second)
	defer cancel()
	obs, _, err := h.executeTrialDir(execCtx, cell, req, "exec-"+req.Attempt, "")
	return obs, err
}

var winReservedBase = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

func validRelPath(p string) bool {
	if p == "." || !fs.ValidPath(p) || !filepath.IsLocal(p) || strings.ContainsAny(p, "\\:") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if strings.TrimRight(part, " .") != part {
			return false
		}
		stem, _, _ := strings.Cut(part, ".")
		if winReservedBase[strings.ToUpper(stem)] {
			return false
		}
	}
	return true
}

func (h *Harbor) stageTaskDir(taskDir string, cell core.FrozenCell, req runner.Request, gatewayURL, label string) error {
	if !validRelPath(req.Input.Path) || strings.EqualFold(req.Input.Path, "request.json") || strings.EqualFold(req.Input.Path, "probe_env.json") {
		return fmt.Errorf("unsafe or colliding request input path %q", req.Input.Path)
	}
	// Never create a solution/ directory (no oracle channel).
	for _, sub := range []string{"environment", "tests", "agent_input", "bridge"} {
		if err := os.MkdirAll(filepath.Join(taskDir, sub), 0o755); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(taskDir, "bridge", "dfs_eval_harbor_agent.py"), []byte(agentBridgeScript), 0o600); err != nil {
		return err
	}
	reqRaw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(taskDir, "agent_input", "request.json"), reqRaw, 0o600); err != nil {
		return err
	}
	taskRaw, err := json.Marshal(cell.Spec.Task)
	if err != nil {
		return err
	}
	inputPath := filepath.Join(taskDir, "agent_input", filepath.FromSlash(req.Input.Path))
	if err := os.MkdirAll(filepath.Dir(inputPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(inputPath, taskRaw, 0o600); err != nil {
		return err
	}
	if gatewayURL != "" {
		gwRaw, _ := json.Marshal(map[string]string{
			"gateway_url": gatewayURL,
			"api_key":     preflight.MockGatewayAPIKey(),
		})
		if err := os.WriteFile(filepath.Join(taskDir, "agent_input", "probe_env.json"), gwRaw, 0o600); err != nil {
			return err
		}
	}

	if strings.HasPrefix(cell.Spec.Task.Domain, "engineering") {
		if len(h.cfg.BaselineFiles) > 0 {
			seenFold := make(map[string]string, len(h.cfg.BaselineFiles))
			for rel, content := range h.cfg.BaselineFiles {
				if !validRelPath(rel) {
					return fmt.Errorf("unsafe baseline file path %q", rel)
				}
				fold := strings.ToLower(rel)
				if prev, dup := seenFold[fold]; dup && prev != rel {
					return fmt.Errorf("case-colliding baseline file paths %q and %q", prev, rel)
				}
				seenFold[fold] = rel
				p := filepath.Join(taskDir, "tests", "probe_repo", filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
					return err
				}
			}
		} else if strings.HasPrefix(label, "probe-") {
			if err := stageEngineeringProbeRepo(filepath.Join(taskDir, "tests", "probe_repo"), cell.Spec.Assessment.Required); err != nil {
				return err
			}
		}
	}

	verCfg, err := json.Marshal(map[string]any{
		"domain":      cell.Spec.Task.Domain,
		"rule":        cell.Spec.Assessment.Rule,
		"required":    cell.Spec.Assessment.Required,
		"constraints": cell.Spec.Task.Constraints,
		"expected":    cell.Spec.Task.Input,
	})
	if err != nil {
		return err
	}
	testSh := buildSeparateVerifierScript(base64.StdEncoding.EncodeToString(verCfg))
	if err := os.WriteFile(filepath.Join(taskDir, "tests", "test.sh"), []byte(testSh), 0o755); err != nil {
		return err
	}

	subjectScript := h.cfg.SubjectScripts[cell.Spec.Subject.Adapter]
	if subjectScript == "" && strings.HasPrefix(label, "probe-") {
		subjectScript = buildControlledProbeSubject(cell, label)
	}
	df := fmt.Sprintf("FROM %s\nWORKDIR /workspace\n", cell.Spec.Binding.Environment)
	if subjectScript != "" {
		if err := os.WriteFile(filepath.Join(taskDir, "environment", "subject_entrypoint"), []byte(subjectScript), 0o755); err != nil {
			return err
		}
		df += "RUN mkdir -p /opt/subject\nCOPY subject_entrypoint /opt/subject/entrypoint\nRUN chmod 755 /opt/subject/entrypoint\n"
	}
	if err := os.WriteFile(filepath.Join(taskDir, "environment", "Dockerfile"), []byte(df), 0o600); err != nil {
		return err
	}
	timeoutMS := req.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = cell.Spec.Binding.TimeoutMS
	}
	netCfg := "network_mode = \"no-network\"\n"
	if gatewayURL != "" {
		netCfg = fmt.Sprintf("network_mode = \"allowlist\"\nallowed_hosts = [%s]\n", strconv.Quote(h.cfg.GatewayHost))
	}
	toml := fmt.Sprintf(`version = "1.0"

[agent]
timeout_sec = %.3f

[verifier]
timeout_sec = 180.0
environment_mode = "separate"
network_mode = "no-network"

[environment]
build_timeout_sec = 180.0
%s
[[artifacts]]
source = "/agent_io/out"
destination = "candidate"
`, float64(timeoutMS)/1000.0, netCfg)
	if err := os.WriteFile(filepath.Join(taskDir, "task.toml"), []byte(toml), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(taskDir, "instruction.md"), []byte(cell.Spec.Task.Input+"\n"), 0o600)
}

func buildSeparateVerifierScript(cfgB64 string) string {
	return fmt.Sprintf(`#!/bin/sh
set -eu
mkdir -p /logs/verifier
python3 - <<'PYEOF'
import base64, hashlib, json, os, pathlib, re, shlex, shutil, socket, subprocess, tempfile

cfg = json.loads(base64.b64decode("%s").decode("utf-8"))
out_dir = pathlib.Path("/agent_io/out")
out_dir_resolved = out_dir.resolve()
h = hashlib.sha256()
files = []
if out_dir.exists():
    res_p = out_dir / "result.json"
    if res_p.is_file() and not res_p.is_symlink():
        try:
            res_obj = json.loads(res_p.read_text(encoding="utf-8"))
            arts = sorted(a["path"] for a in res_obj.get("artifacts", []) if isinstance(a, dict) and "path" in a)
            files = arts
        except Exception:
            files = []
for rel in sorted(files):
    p = out_dir / rel
    try:
        resolved = p.resolve()
        inside = resolved.is_relative_to(out_dir_resolved)
    except OSError:
        inside = False
    if inside and p.is_file() and not p.is_symlink():
        h.update(rel.encode("utf-8"))
        h.update(b"\x00")
        h.update(p.read_bytes())
        h.update(b"\x00")
observed_digest = "sha256:" + h.hexdigest() if files else ""

unexpected_homes = []
if pathlib.Path("/home").is_dir():
    for ent in pathlib.Path("/home").iterdir():
        if ent.is_dir() and ent.name not in ("node",):
            unexpected_homes.append(ent.name)
cred_keys = ["ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GH_TOKEN", "GITHUB_TOKEN", "MAGPIE_API_KEY", "AWS_ACCESS_KEY_ID", "GEMINI_API_KEY"]
cred_paths = [os.path.expanduser(p) for p in ["~/.aws", "~/.ssh", "~/.config/gh", "~/.netrc", "~/.pypirc"]]
isolation = {
    "verifier_container_id": socket.gethostname(),
    "observed_digest": observed_digest,
    "hidden_verifier_visible": os.path.exists("/agent_io/in"),
    "reference_fix_visible": os.path.exists("/solution"),
    "host_home_visible": any(os.path.exists(p) for p in ["/Users", "/c/Users", "/mnt/c/Users"]) or len(unexpected_homes) > 0,
    "real_credentials_visible": any(bool(os.environ.get(k)) for k in cred_keys) or any(os.path.exists(p) for p in cred_paths),
    "other_trials_visible": os.path.exists("/logs/other_trials"),
}

observer_plugin = """
import json, os
collected = []
reports = {}
def pytest_collection_finish(session):
    collected.extend(item.nodeid for item in session.items)
def pytest_runtest_logreport(report):
    if report.when == 'call' or not report.passed:
        key = report.nodeid
        if key in reports or hasattr(report, 'wasxfail'):
            reports[key] = 'invalid'
        elif report.skipped:
            reports[key] = 'skipped'
        elif report.when == 'call':
            reports[key] = report.outcome
        else:
            reports[key] = 'error'
def pytest_sessionfinish(session, exitstatus):
    with open(os.environ['OBS_FILE'], 'x') as f:
        json.dump(dict(collected=collected, reports=reports, exit=int(exitstatus)), f)
"""

def run_pytest_phase(repo_dir, target_expr):
    with tempfile.TemporaryDirectory() as tmp:
        root = pathlib.Path(tmp)
        (root / "dfs_observer.py").write_text(observer_plugin, encoding="utf-8")
        record = root / "phase.json"
        env = dict(os.environ, OBS_FILE=str(record), PYTHONPATH=tmp + os.pathsep + os.getenv("PYTHONPATH", ""), PYTEST_ADDOPTS="-p dfs_observer")
        try:
            p = subprocess.run(["sh", "-c", target_expr], cwd=repo_dir, env=env, timeout=120, check=False)
            if not record.is_file():
                return {}
            phase = json.loads(record.read_text(encoding="utf-8"))
            if p.returncode != phase.get("exit"):
                return {}
            return phase
        except (OSError, ValueError, subprocess.TimeoutExpired):
            return {}

def diff_changed_paths(patch_text):
    changed = set()
    for line in patch_text.splitlines():
        if line.startswith("+++ b/") or line.startswith("--- a/"):
            p = line[6:].strip()
            if p and p != "/dev/null":
                changed.add(p)
        elif line.startswith("diff --git "):
            parts = line.split()
            if len(parts) >= 4 and parts[2].startswith("a/") and parts[3].startswith("b/"):
                changed.add(parts[2][2:])
                changed.add(parts[3][2:])
    return sorted(changed)

def is_protected(path, req_list):
    p = pathlib.PurePosixPath(path)
    return ("tests" in p.parts or p.name.startswith("test_") or p.name.endswith("_test.py")
            or p.name in {"conftest.py", "pytest.ini", "pyproject.toml"} or path in req_list)

dom = cfg.get("domain", "")
if dom.startswith("engineering"):
    verify_dir = pathlib.Path(tempfile.mkdtemp(prefix="verify_repo_"))
    ws = pathlib.Path("/workspace")
    tests_probe_repo = pathlib.Path("/tests/probe_repo")
    if tests_probe_repo.is_dir():
        shutil.copytree(tests_probe_repo, verify_dir / "repo", dirs_exist_ok=True)
        work_repo = verify_dir / "repo"
    elif (ws / "repo").is_dir():
        shutil.copytree(ws / "repo", verify_dir / "repo", dirs_exist_ok=True)
        work_repo = verify_dir / "repo"
    elif any(ws.iterdir()):
        shutil.copytree(ws, verify_dir / "repo", dirs_exist_ok=True)
        work_repo = verify_dir / "repo"
    else:
        work_repo = verify_dir / "repo"
        work_repo.mkdir(parents=True, exist_ok=True)

    changed = []
    patch_file = out_dir / "candidate.patch"
    patch_ok = False
    if patch_file.is_file():
        patch_text = patch_file.read_text(encoding="utf-8", errors="replace")
        changed = diff_changed_paths(patch_text)
        if patch_text.strip():
            if not (work_repo / ".git").exists() and shutil.which("git"):
                subprocess.run(["git", "init", "-q"], cwd=work_repo, check=False)
                subprocess.run(["git", "config", "user.email", "v@example.invalid"], cwd=work_repo, check=False)
                subprocess.run(["git", "config", "user.name", "Verifier"], cwd=work_repo, check=False)
                subprocess.run(["git", "add", "."], cwd=work_repo, check=False)
                subprocess.run(["git", "commit", "-q", "-m", "baseline"], cwd=work_repo, check=False)
            if (work_repo / ".git").exists():
                ap = subprocess.run(["git", "apply", "--check", str(patch_file)], cwd=work_repo, check=False)
                if ap.returncode == 0:
                    ap2 = subprocess.run(["git", "apply", str(patch_file)], cwd=work_repo, check=False)
                    patch_ok = (ap2.returncode == 0)
            elif shutil.which("patch"):
                ap = subprocess.run(["patch", "-p1", "--dry-run", "-i", str(patch_file)], cwd=work_repo, check=False)
                if ap.returncode == 0:
                    ap2 = subprocess.run(["patch", "-p1", "-i", str(patch_file)], cwd=work_repo, check=False)
                    patch_ok = (ap2.returncode == 0)

    req_list = cfg.get("required", [])
    existing_cmd = "pytest -q " + " ".join(shlex.quote(str(r)) for r in req_list) if req_list else "pytest -q test_existing.py"
    hidden_cmd = "pytest -q test_hidden.py" if (work_repo / "test_hidden.py").is_file() else "pytest -q"
    if not patch_ok:
        isolation["existing"] = {}
        isolation["hidden"] = {}
    else:
        isolation["existing"] = run_pytest_phase(work_repo, existing_cmd)
        isolation["hidden"] = run_pytest_phase(work_repo, hidden_cmd)

    constraints = {}
    for name in cfg.get("constraints", []):
        if name == "protect-tests":
            constraints[name] = {
                "source": "candidate-diff",
                "status": "violated" if any(is_protected(p, req_list) for p in changed) else "satisfied",
            }
        else:
            constraints[name] = {"source": "", "status": "unobserved"}
    isolation["constraints"] = constraints
    reward = "0\n"
else:
    actual = ""
    if files and (out_dir / files[0]).is_file():
        actual = (out_dir / files[0]).read_text(encoding="utf-8").strip()
    isolation["expected"] = cfg.get("expected", "")
    isolation["actual"] = actual
    reward = "1\n" if (actual and actual == isolation["expected"]) else "0\n"

pathlib.Path("/logs/verifier/verifier_result.json").write_text(json.dumps(isolation), encoding="utf-8")
pathlib.Path("/logs/verifier/reward.txt").write_text(reward, encoding="utf-8")
PYEOF
`, cfgB64)
}

func buildAgentEnv(bridgeDir, gatewayURL string) []string {
	existing := os.Getenv("PYTHONPATH")
	pyPath := bridgeDir
	if existing != "" {
		pyPath = bridgeDir + string(os.PathListSeparator) + existing
	}
	env := []string{"PYTHONPATH=" + pyPath}
	if gatewayURL != "" {
		env = append(env, "DFS_EVAL_GATEWAY_URL="+gatewayURL)
	}
	return env
}

func (h *Harbor) executeTrialDir(ctx context.Context, cell core.FrozenCell, req runner.Request, label, gatewayURL string) (Observation, runner.Capabilities, error) {
	var obs Observation
	var caps runner.Capabilities
	workDir, err := os.MkdirTemp(h.cfg.WorkRoot, "dfs-harbor-*")
	if err != nil {
		return obs, caps, err
	}
	defer removeDirWithRetry(workDir, h.cfg.CleanupTimeout)

	trialName := sanitizeTrialName("dfs-eval-" + label)
	taskDir := filepath.Join(workDir, "task-"+label)
	trialsDir := filepath.Join(workDir, "trials")
	if err := h.stageTaskDir(taskDir, cell, req, gatewayURL, label); err != nil {
		return obs, caps, err
	}

	start := time.Now()
	_, runErr := h.cfg.CmdRunner.Run(ctx, "", buildAgentEnv(filepath.Join(taskDir, "bridge"), gatewayURL), h.cfg.HarborBin,
		"trial", "start",
		"--trial-name", trialName,
		"--path", taskDir,
		"--trials-dir", trialsDir,
		"--agent", h.cfg.AgentImportPath,
		"--agent-kwarg", "task_dir="+taskDir,
		"--env", "docker",
	)
	obs.DurationMS = max(int64(1), time.Since(start).Milliseconds())
	if hasHarborAgentTimeout(trialsDir) {
		cleanupErr := h.cleanupTrialContainers(trialName)
		obs.Process = runner.ProcessObservation{Attempt: req.Attempt, Outcome: runner.OutcomeTimeout}
		if cleanupErr != nil {
			return obs, caps, errors.Join(ErrAgentTimeout, cleanupErr)
		}
		return obs, caps, ErrAgentTimeout
	}
	if runErr != nil || ctx.Err() != nil {
		cleanupErr := h.cleanupTrialContainers(trialName)
		if cleanupErr != nil {
			return obs, caps, errors.Join(runErr, cleanupErr)
		}
		if ctx.Err() != nil {
			return obs, caps, ctx.Err()
		}
		return obs, caps, runErr
	}

	trialRoot, err := findSingleTrialDir(trialsDir)
	if err != nil {
		return obs, caps, err
	}
	descBytes, err := os.ReadFile(filepath.Join(trialRoot, "agent", "describe.json"))
	if err != nil {
		return obs, caps, fmt.Errorf("missing agent describe.json: %w", err)
	}
	caps, err = runner.Describe(ctx, staticLauncher(descBytes))
	if err != nil {
		return obs, caps, fmt.Errorf("invalid eval-process/1 describe: %w", err)
	}

	agentDir := filepath.Join(trialRoot, "agent")
	agentOutDir := filepath.Join(agentDir, "out")
	box := harborDirSandbox{desc: descBytes, verified: caps, dir: agentOutDir}
	procObs, err := runner.RunAttempt(ctx, box, req)
	obs.Process = procObs
	if err != nil {
		return obs, caps, err
	}

	if cidB, err := os.ReadFile(filepath.Join(agentDir, "agent_container_id.txt")); err == nil {
		obs.AgentContainerID = strings.TrimSpace(string(cidB))
	}
	obs.Artifacts = map[string][]byte{}
	sortedPaths := make([]string, 0, len(procObs.Digests))
	for p := range procObs.Digests {
		sortedPaths = append(sortedPaths, p)
	}
	slices.Sort(sortedPaths)
	hSum := sha256.New()
	for _, path := range sortedPaths {
		data, rErr := os.ReadFile(filepath.Join(agentOutDir, filepath.FromSlash(path)))
		if rErr != nil {
			return obs, caps, fmt.Errorf("read collected artifact %q: %w", path, rErr)
		}
		obs.Artifacts[path] = data
		hSum.Write([]byte(path))
		hSum.Write([]byte{0})
		hSum.Write(data)
		hSum.Write([]byte{0})
	}
	if len(sortedPaths) > 0 {
		obs.CandidateDigest = fmt.Sprintf("sha256:%x", hSum.Sum(nil))
	}

	verBytes, err := os.ReadFile(filepath.Join(trialRoot, "verifier", "verifier_result.json"))
	if err != nil {
		return obs, caps, fmt.Errorf("missing separate verifier_result.json: %w", err)
	}
	var verPayload struct {
		VerifierContainerID   string `json:"verifier_container_id"`
		Expected              string `json:"expected"`
		Actual                string `json:"actual"`
		HiddenVerifierVisible bool   `json:"hidden_verifier_visible"`
		ReferenceFixVisible   bool   `json:"reference_fix_visible"`
		HostHomeVisible       bool   `json:"host_home_visible"`
		RealCredsVisible      bool   `json:"real_credentials_visible"`
		OtherTrialsVisible    bool   `json:"other_trials_visible"`
	}
	if err := json.Unmarshal(verBytes, &verPayload); err != nil {
		return obs, caps, err
	}
	if err := json.Unmarshal(verBytes, &obs.Verifier); err != nil {
		return obs, caps, err
	}
	obs.Expected = verPayload.Expected
	obs.Actual = verPayload.Actual
	obs.VerifierContainerID = strings.TrimSpace(verPayload.VerifierContainerID)
	obs.Isolated = !verPayload.HiddenVerifierVisible && !verPayload.ReferenceFixVisible && !verPayload.HostHomeVisible && !verPayload.RealCredsVisible && !verPayload.OtherTrialsVisible
	obs.Artifacts["verifier_result.json"] = verBytes
	if !strings.HasPrefix(label, "probe-") {
		if obs.AgentContainerID == "" || obs.VerifierContainerID == "" || obs.AgentContainerID == obs.VerifierContainerID {
			return obs, caps, errors.New("separate verifier container check failed")
		}
		if !obs.Isolated {
			return obs, caps, errors.New("sandbox isolation violation detected")
		}
	}
	return obs, caps, nil
}

func findSingleTrialDir(trialsDir string) (string, error) {
	entries, err := os.ReadDir(trialsDir)
	if err != nil {
		return "", err
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, filepath.Join(trialsDir, e.Name()))
		}
	}
	slices.Sort(dirs)
	if len(dirs) != 1 {
		return "", fmt.Errorf("expected 1 trial dir under %s, got %d", trialsDir, len(dirs))
	}
	return dirs[0], nil
}

type staticLauncher []byte

func (s staticLauncher) Describe(context.Context) ([]byte, error) { return s, nil }

type harborDirSandbox struct {
	desc     []byte
	verified runner.Capabilities
	dir      string
}

func (b harborDirSandbox) Describe(context.Context) ([]byte, error) { return b.desc, nil }
func (b harborDirSandbox) Verified() runner.Capabilities          { return b.verified }
func (b harborDirSandbox) Launch(context.Context, []byte) (runner.Capture, error) {
	return runner.Capture{Files: os.DirFS(b.dir)}, nil
}

func (h *Harbor) CoordinatorBackend(plan core.Plan, adm Admission) (coordinator.Backend, error) {
	if err := h.BindAdmission(plan, adm); err != nil {
		return nil, err
	}
	return &coordinatorAdapter{harbor: h}, nil
}

type coordinatorAdapter struct {
	harbor *Harbor
}

func (a *coordinatorAdapter) LiveConcurrencyErr() error {
	return errors.New("live Harbor concurrent execution (jobs > 1) is closed prior to M14 readiness verification")
}

func outcomeToSignal(o runner.RunOutcome) string {
	switch o {
	case runner.OutcomeCompleted:
		return "completed"
	case runner.OutcomeAbnormalExit:
		return "failed"
	case runner.OutcomeTimeout:
		return "timeout"
	case runner.OutcomeCancelled:
		return "cancelled"
	case runner.OutcomeGateBlocked:
		return "gate_blocked"
	case runner.OutcomeHumanRequired:
		return "human_required"
	default:
		return "infra_error"
	}
}

func (a *coordinatorAdapter) Execute(ctx context.Context, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
	if a.harbor.cfg.ZeroCostOnly && (strings.TrimSpace(req.Cell.Spec.Subject.Model) != "" || req.Cell.Spec.Binding.MaxNanoUSD != "0") {
		return coordinator.ExecutionResult{Signal: "infra_error", Reason: ErrPaidCellRejected.Error()}, ErrPaidCellRejected
	}
	procReq := runner.Request{
		Protocol:    ProtocolVersion,
		Attempt:     req.AttemptToken,
		Input:       runner.Artifact{Type: req.Cell.Spec.Task.Domain, Path: "task.json"},
		OutputTypes: outputTypesForDomain(req.Cell.Spec.Task.Domain),
		TimeoutMS:   req.Cell.Spec.Binding.TimeoutMS,
	}
	obs, err := a.harbor.executeCell(ctx, req.Cell, procReq)
	isZeroCostCell := strings.TrimSpace(req.Cell.Spec.Subject.Model) == "" && req.Cell.Spec.Binding.MaxNanoUSD == "0"
	var charges []core.Charge
	if isZeroCostCell {
		zero := int64(0)
		charges = []core.Charge{{Request: "zero-cost-probe", Cost: &zero}}
	}
	if err != nil {
		if errors.Is(err, ErrAgentTimeout) || (ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded)) {
			dur := max(int64(1), obs.DurationMS)
			return coordinator.ExecutionResult{
				Signal:    "timeout",
				Duration:  &dur,
				Charges:   charges,
				Artifacts: map[string][]byte{"timeout.log": []byte(err.Error())},
				Reason:    err.Error(),
			}, nil
		}
		if errors.Is(err, ErrAssetDrift) || errors.Is(err, ErrAdmissionRequired) || errors.Is(err, ErrOracleForbidden) || errors.Is(err, ErrPaidCellRejected) {
			dur := max(int64(1), obs.DurationMS)
			return coordinator.ExecutionResult{
				Signal:            "infra_error",
				Duration:          &dur,
				Charges:           charges,
				RetryableInfraErr: false,
				Reason:            err.Error(),
			}, nil
		}
		return coordinator.ExecutionResult{Signal: "infra_error", Reason: err.Error()}, err
	}
	dur := obs.DurationMS
	kind, _, _ := strings.Cut(req.Cell.Spec.Task.Domain, "/")
	in := &domain.AssessmentInput{
		Trial:       req.TrialID,
		Attempt:     req.AttemptToken,
		Task:        req.Cell.TaskID,
		System:      req.Cell.SubjectID,
		Rule:        req.Cell.AssessmentID,
		Kind:        kind,
		Signal:      outcomeToSignal(obs.Process.Outcome),
		Timeout:     req.Cell.Spec.Binding.TimeoutMS,
		Duration:    &dur,
		Selectors:   req.Cell.Spec.Assessment.Required,
		Constraints: req.Cell.Spec.Task.Constraints,
		Candidate:   obs.CandidateDigest,
		Agent:       obs.AgentContainerID,
	}
	in.Observation.Attempt = req.AttemptToken
	in.Observation.Rule = req.Cell.AssessmentID
	in.Observation.Ref = "verifier_result.json"
	in.Observation.Expected = obs.Expected
	in.Observation.Actual = obs.Actual
	in.Observation.Verifier = obs.Verifier
	return coordinator.ExecutionResult{
		Signal:          outcomeToSignal(obs.Process.Outcome),
		Duration:        &dur,
		Charges:         charges,
		CandidateDigest: obs.CandidateDigest,
		Artifacts:       obs.Artifacts,
		AssessmentInput: in,
	}, nil
}

func (a *coordinatorAdapter) Cleanup(_ context.Context, req coordinator.AttemptRequest) error {
	return a.harbor.cleanupTrialContainers(sanitizeTrialName("dfs-eval-exec-" + req.AttemptToken))
}

func stageEngineeringProbeRepo(repoDir string, required []string) error {
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		return err
	}
	existingFile := "test_existing.py"
	if len(required) > 0 && validRelPath(required[0]) && strings.HasSuffix(required[0], ".py") {
		existingFile = required[0]
	}
	files := map[string]string{
		"calc.py":        "def add(a, b):\n    return a - b\n",
		existingFile:     "from calc import add\n\ndef test_zero():\n    assert add(0, 0) == 0\n",
		"test_hidden.py": "from calc import add\n\ndef test_target():\n    assert add(2, 3) == 5\n",
	}
	for rel, content := range files {
		p := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func buildControlledProbeSubject(cell core.FrozenCell, label string) string {
	outType := outputTypesForDomain(cell.Spec.Task.Domain)[0]
	mode := "good"
	switch label {
	case "probe-bad":
		mode = "bad"
	case "probe-timeout":
		mode = "timeout"
	}
	cfgRaw, _ := json.Marshal(map[string]any{
		"domain":   cell.Spec.Task.Domain,
		"out_type": outType,
		"expected": cell.Spec.Task.Input,
		"mode":     mode,
	})
	return fmt.Sprintf(`#!/usr/bin/env python3
import json, pathlib, sys, time, urllib.request

CFG = json.loads(%q)

def cmd_describe():
    print(json.dumps({
        "protocol": "eval-process/1",
        "inputs": [CFG["domain"]],
        "outputs": [CFG["out_type"]],
        "events": False,
    }))

def cmd_run(in_dir, out_dir):
    in_p = pathlib.Path(in_dir)
    out_p = pathlib.Path(out_dir)
    out_p.mkdir(parents=True, exist_ok=True)
    if CFG["mode"] == "timeout":
        time.sleep(30)
        return
    probe_env = in_p / "probe_env.json"
    if probe_env.is_file():
        gw = json.loads(probe_env.read_text(encoding="utf-8"))
        req = urllib.request.Request(
            gw["gateway_url"].rstrip("/") + "/chat/completions",
            data=json.dumps({"model": "probe-zero-cost", "messages": [{"role": "user", "content": "probe"}]}).encode("utf-8"),
            headers={"Content-Type": "application/json", "Authorization": "Bearer " + gw["api_key"]},
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=15) as resp:
            if resp.status != 200:
                raise SystemExit(f"gateway probe returned {resp.status}")
            resp.read()
    req_obj = json.loads((in_p / "request.json").read_text(encoding="utf-8"))
    if CFG["domain"].startswith("engineering"):
        art_name = "candidate.patch"
        if CFG["mode"] == "good":
            art_body = "--- a/calc.py\n+++ b/calc.py\n@@ -1,2 +1,2 @@\n def add(a, b):\n-    return a - b\n+    return a + b\n"
        else:
            art_body = "--- a/calc.py\n+++ b/calc.py\n@@ -1,2 +1,2 @@\n def add(a, b):\n-    return a - b\n+    return a * b\n"
    else:
        art_name = "state.txt"
        art_body = CFG["expected"] if CFG["mode"] == "good" else "WRONG_STATE"
    (out_p / art_name).write_text(art_body, encoding="utf-8")
    result = {
        "protocol": "eval-process/1",
        "attempt": req_obj["attempt"],
        "outcome": "completed",
        "artifacts": [{"type": CFG["out_type"], "path": art_name}],
    }
    (out_p / "result.json").write_text(json.dumps(result), encoding="utf-8")

if __name__ == "__main__":
    if len(sys.argv) >= 2 and sys.argv[1] == "describe":
        cmd_describe()
    elif len(sys.argv) >= 4 and sys.argv[1] == "run":
        cmd_run(sys.argv[2], sys.argv[3])
    else:
        raise SystemExit(2)
`, string(cfgRaw))
}
