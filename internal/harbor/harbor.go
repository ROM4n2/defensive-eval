package harbor

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"dfs-eval/internal/coordinator"
	"dfs-eval/internal/core"
	"dfs-eval/internal/domain"
	"dfs-eval/internal/evalproc"
	"dfs-eval/internal/gateway"
	"dfs-eval/internal/store"
	"dfs-eval/internal/subject"
)

//go:embed agent.py
var agentBridgeScript string

const (
	AdmissionSchemaVersion = "admission/1"
	ProtocolVersion        = evalproc.Protocol
	EvidenceVersion        = "observed/1"
	EvidenceLive           = "live"
	EvidenceSimulated      = "simulated"
	DefaultAgentImportPath = "dfs_eval_harbor_agent:EvalProcessV1Agent"
)

var (
	ErrAdmissionRequired   = errors.New("live Harbor admission required")
	ErrLiveRequired        = errors.New("offline probe cannot grant live admission")
	ErrOracleForbidden     = errors.New("oracle solution channel is forbidden in Harbor bridge")
	ErrAssetDrift          = errors.New("runtime asset or image drifted from admitted snapshot")
	ErrAgentTimeout        = errors.New("harbor agent timed out")
	ErrPaidCellRejected    = errors.New("zero-cost Harbor bridge rejects model-bound or non-zero-budget cells")
	ErrPaidKeyRequired     = errors.New("paid Harbor cell requires an issued scoped gateway key")
	ErrGatewayUnconfigured = errors.New("paid Harbor cell requires upstream GatewayURL")
	ErrPriceMissing        = errors.New("paid Harbor cell requires frozen model price in PriceTable")
	dockerRefRe            = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,255}$`)
)

type Config struct {
	HarborBin             string
	DockerBin             string
	AgentImportPath       string
	GatewayHost           string
	GatewayURL            string // upstream gateway base URL (e.g. http://127.0.0.1:3425) for paid cells
	ListenAddr            string
	WorkRoot              string
	ProbeTimeout          time.Duration
	CleanupTimeout        time.Duration
	CmdRunner             gateway.CommandRunner
	PriceTable            gateway.PriceTable
	SubjectScripts        map[string]string       // optional adapter -> script body
	SubjectSpecs          map[string]subject.Spec // optional adapter -> declarative Spec rendered on demand
	BaselineFiles         map[string]string            // optional rel_path -> content for verifier-only baseline
	TaskBaselines         map[string]map[string]string // optional task_id -> (rel_path -> content); verifier gets all, agent gets non-hidden subset
	OnChargeRecord        func(attemptToken string, rec gateway.ChargeRecord) // optional; must be goroutine-safe when jobs > 1
	LiveAuthorized        bool
	ZeroCostOnly          bool
	RequireGatewayTraffic bool
	AllowConcurrentLive   bool
}

type gatewayEndpoint struct {
	BaseURL string
	APIKey  string
}

type Admission struct {
	SchemaVersion    string                           `json:"schema_version"`
	PlanID           string                           `json:"plan_id"`
	SuiteID          string                           `json:"suite_id,omitempty"`
	HarborVersion    string                           `json:"harbor_version"`
	ProtocolVersion  string                           `json:"protocol_version"`
	EvidenceVersion  string                           `json:"evidence_version"`
	EvidenceSource   string                           `json:"evidence_source"`
	ImageDigests     map[string]string                `json:"image_digests"`
	Capabilities     map[string]evalproc.Capabilities `json:"capabilities"`
	SeparateVerifier bool                             `json:"separate_verifier"`
	NoOracleChannel  bool                             `json:"no_oracle_channel"`
	ZeroCostEndpoint bool                             `json:"zero_cost_endpoint"`
	Isolated         bool                             `json:"isolated"`
	TimeoutVerified  bool                             `json:"timeout_verified"`
	M1M3Verified     bool                             `json:"m1_m3_verified"`
	Admitted         bool                             `json:"admitted"`
	FailureReasons   []string                         `json:"failure_reasons,omitempty"`
	AdmissionDigest  string                           `json:"admission_digest"`
}

type Observation struct {
	Process             evalproc.ProcessObservation
	Verifier            domain.VerifierObservation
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
	if strings.Contains(strings.ToLower(strings.TrimSpace(h.cfg.AgentImportPath)), "oracle") {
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
	if adm.EvidenceSource != EvidenceLive {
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
	if !adm.SeparateVerifier || !adm.NoOracleChannel || !adm.Isolated || !adm.TimeoutVerified || !adm.M1M3Verified {
		return fmt.Errorf("%w: incomplete harbor admission invariants", ErrAdmissionRequired)
	}
	if len(adm.FailureReasons) > 0 {
		return fmt.Errorf("%w: admission carries failure reasons", ErrAdmissionRequired)
	}
	for _, cell := range plan.Cells {
		if adm.ZeroCostEndpoint && isPaidCell(cell) {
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

func isPaidCell(cell core.FrozenCell) bool {
	return strings.TrimSpace(cell.Spec.Subject.Model) != "" || cell.Spec.Binding.MaxNanoUSD != "0"
}

func (h *Harbor) Execute(ctx context.Context, lease store.Lease, req evalproc.Request) (Observation, error) {
	if !h.bound {
		return Observation{}, ErrAdmissionRequired
	}
	if err := VerifyAdmission(h.plan, h.admission); err != nil {
		return Observation{}, err
	}
	for _, cell := range h.plan.Cells {
		if h.cfg.ZeroCostOnly && isPaidCell(cell) {
			return Observation{}, fmt.Errorf("%w: cell %s", ErrPaidCellRejected, cell.ID)
		}
	}
	if err := h.validateBridgeConfig(); err != nil {
		return Observation{}, err
	}
	if lease.Token == "" || req.Attempt != lease.Token {
		return Observation{}, errors.New("lease/request attempt mismatch")
	}
	cell, err := h.selectCell(req)
	if err != nil {
		return Observation{}, err
	}
	if isPaidCell(*cell) {
		return Observation{}, fmt.Errorf("%w: direct Execute does not support paid cells; use CoordinatorBackend", ErrPaidCellRejected)
	}
	return h.executeCell(ctx, *cell, req, gatewayEndpoint{})
}

func (h *Harbor) selectCell(req evalproc.Request) (*core.FrozenCell, error) {
	if rawCellID, ok := req.Extensions["dfs.cell_id"]; ok {
		var wantedID string
		if err := json.Unmarshal(rawCellID, &wantedID); err != nil || wantedID == "" {
			return nil, errors.New("invalid dfs.cell_id extension")
		}
		for i := range h.plan.Cells {
			if h.plan.Cells[i].ID == wantedID {
				return &h.plan.Cells[i], nil
			}
		}
		return nil, fmt.Errorf("cell %q not in admitted plan", wantedID)
	}
	var matches []*core.FrozenCell
	for i := range h.plan.Cells {
		if h.plan.Cells[i].Spec.Task.Domain == req.Input.Type {
			matches = append(matches, &h.plan.Cells[i])
		}
	}
	if len(matches) == 0 {
		return nil, errors.New("request does not match admitted plan cell")
	}
	if len(matches) > 1 {
		return nil, errors.New("ambiguous cell selection in multi-cell plan; specify extensions[\"dfs.cell_id\"]")
	}
	return matches[0], nil
}

func (h *Harbor) executeCell(ctx context.Context, cell core.FrozenCell, req evalproc.Request, gw gatewayEndpoint) (Observation, error) {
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
	obs, _, err := h.executeTrialDir(execCtx, cell, req, "exec-"+req.Attempt, gw)
	return obs, err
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
	if a.harbor.cfg.AllowConcurrentLive {
		return nil
	}
	return errors.New("live Harbor concurrent execution (jobs > 1) is closed prior to M14 readiness verification")
}

func (a *coordinatorAdapter) Execute(ctx context.Context, req coordinator.AttemptRequest) (coordinator.ExecutionResult, error) {
	paid := isPaidCell(req.Cell)
	if paid && (a.harbor.cfg.ZeroCostOnly || a.harbor.admission.ZeroCostEndpoint) {
		return coordinator.ExecutionResult{Signal: "infra_error", Reason: ErrPaidCellRejected.Error()}, ErrPaidCellRejected
	}

	var gw gatewayEndpoint
	var proxy *gateway.MeteringProxy
	if paid {
		if req.Key == nil || strings.TrimSpace(req.Key.Secret) == "" {
			return coordinator.ExecutionResult{Signal: "infra_error", Reason: ErrPaidKeyRequired.Error()}, ErrPaidKeyRequired
		}
		if strings.TrimSpace(a.harbor.cfg.GatewayURL) == "" {
			return coordinator.ExecutionResult{Signal: "infra_error", Reason: ErrGatewayUnconfigured.Error()}, ErrGatewayUnconfigured
		}
		price, ok := a.harbor.cfg.PriceTable.Lookup(req.Cell.Spec.Binding.Price, req.Cell.Spec.Subject.Model)
		if !ok {
			return coordinator.ExecutionResult{Signal: "infra_error", Reason: ErrPriceMissing.Error()}, ErrPriceMissing
		}
		maxNano, err := strconv.ParseInt(req.Cell.Spec.Binding.MaxNanoUSD, 10, 64)
		if err != nil || maxNano < 0 {
			return coordinator.ExecutionResult{Signal: "infra_error", Reason: "invalid max_nano_usd"}, fmt.Errorf("invalid max_nano_usd %q", req.Cell.Spec.Binding.MaxNanoUSD)
		}
		proxy, err = gateway.StartMeteringProxy(gateway.ProxyConfig{
			ListenAddr:   a.harbor.cfg.ListenAddr,
			UpstreamBase: a.harbor.cfg.GatewayURL,
			UpstreamKey:  req.Key.Secret,
			Price:        price,
			HasPrice:     true,
			MaxNanoUSD:   maxNano,
			AttemptToken: req.AttemptToken,
			OnIntent:     req.RecordIntent,
			OnCharge:     req.RecordCharge,
		})
		if err != nil {
			return coordinator.ExecutionResult{Signal: "infra_error", Reason: err.Error()}, err
		}
		gw = gatewayEndpoint{
			BaseURL: proxy.ContainerBaseURL(a.harbor.cfg.GatewayHost),
			APIKey:  proxy.ProxyToken(),
		}
	}

	procReq := evalproc.Request{
		Protocol:    ProtocolVersion,
		Attempt:     req.AttemptToken,
		Input:       evalproc.Artifact{Type: req.Cell.Spec.Task.Domain, Path: "task.json"},
		OutputTypes: outputTypesForDomain(req.Cell.Spec.Task.Domain),
		TimeoutMS:   req.Cell.Spec.Binding.TimeoutMS,
	}
	obs, execErr := a.harbor.executeCell(ctx, req.Cell, procReq, gw)

	var charges []core.Charge
	if proxy != nil {
		_ = proxy.Close()
		for _, rec := range proxy.Charges() {
			if a.harbor.cfg.OnChargeRecord != nil {
				obs := rec
				if rec.CostNanoUSD != nil {
					v := *rec.CostNanoUSD
					obs.CostNanoUSD = &v
				}
				a.harbor.cfg.OnChargeRecord(req.AttemptToken, obs)
			}
			charges = append(charges, core.Charge{Request: rec.LocalRequestID, Cost: rec.CostNanoUSD})
		}
	} else if !paid {
		zero := int64(0)
		charges = []core.Charge{{Request: "zero-cost-probe", Cost: &zero}}
	}

	if execErr != nil {
		if errors.Is(execErr, ErrAgentTimeout) || (ctx.Err() == nil && errors.Is(execErr, context.DeadlineExceeded)) {
			dur := max(int64(1), obs.DurationMS)
			return coordinator.ExecutionResult{
				Signal:    "timeout",
				Duration:  &dur,
				Charges:   charges,
				Artifacts: map[string][]byte{"timeout.log": []byte(execErr.Error())},
				Reason:    execErr.Error(),
			}, nil
		}
		if errors.Is(execErr, ErrAssetDrift) || errors.Is(execErr, ErrAdmissionRequired) || errors.Is(execErr, ErrOracleForbidden) || errors.Is(execErr, ErrPaidCellRejected) {
			dur := max(int64(1), obs.DurationMS)
			return coordinator.ExecutionResult{
				Signal:            "infra_error",
				Duration:          &dur,
				Charges:           charges,
				RetryableInfraErr: false,
				Reason:            execErr.Error(),
			}, nil
		}
		return coordinator.ExecutionResult{Signal: "infra_error", Charges: charges, Reason: execErr.Error()}, execErr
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
