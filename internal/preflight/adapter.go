package preflight

import (
	"context"
	"errors"

	"dfs-eval/internal/manifest"
	"dfs-eval/internal/runner"
	"dfs-eval/internal/verdict"
)

// EvidenceSource classifies whether preflight checks were backed by live containers or offline stubs.
type EvidenceSource string

const (
	EvidenceLive      EvidenceSource = "live"
	EvidenceSimulated EvidenceSource = "simulated"
	EvidenceMissing   EvidenceSource = "missing"
)

// CheckStatus reports the outcome of an individual preflight gate.
type CheckStatus string

const (
	CheckPass CheckStatus = "PASS"
	CheckFail CheckStatus = "FAIL"
)

// ErrorClass distinguishes permanent contract/isolation failures from retryable infra glitches and missing evidence.
type ErrorClass string

const (
	ErrorClassNone            ErrorClass = ""
	ErrorClassPermanent       ErrorClass = "permanent"
	ErrorClassRetryable       ErrorClass = "retryable"
	ErrorClassMissingEvidence ErrorClass = "missing_evidence"
)

// ErrAdmissionRejected is returned whenever preflight cannot grant live admission.
var ErrAdmissionRejected = errors.New("preflight admission rejected")

// ProbeError carries an explicit ErrorClass from an adapter probe.
type ProbeError struct {
	Class   ErrorClass
	Message string
	Cause   error
}

func (e *ProbeError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return string(e.Class)
}

func (e *ProbeError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func classifyError(err error, fallback ErrorClass) ErrorClass {
	if err == nil {
		return ErrorClassNone
	}
	var pe *ProbeError
	if errors.As(err, &pe) && pe.Class != ErrorClassNone {
		return pe.Class
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return ErrorClassRetryable
	}
	return fallback
}

// ToolProbeResult reports pinned Harbor/Pi/DFS CLI versions and capability verification.
type ToolProbeResult struct {
	EvidenceSource        EvidenceSource `json:"evidence_source"`
	HarborVersion         string         `json:"harbor_version"`
	PiVersion             string         `json:"pi_version"`
	DFSCLIVersion         string         `json:"dfs_cli_version"`
	DockerAvailable       bool           `json:"docker_available"`
	PiNonInteractiveOK    bool           `json:"pi_non_interactive_ok"`
	PiSkillLoadingOK      bool           `json:"pi_skill_loading_ok"`
	StopHookGateBlockedOK bool           `json:"stop_hook_gate_blocked_ok"`
	GatewayEndpoint       string         `json:"gateway_endpoint"`
	NoCostEndpoint        bool           `json:"no_cost_endpoint"`
	PaidModelInvoked      bool           `json:"paid_model_invoked"`
	ProbeDigest           string         `json:"probe_digest"`
}

// SandboxProbeResult reports per-group container rebuild, isolation, and harmless-marker checks.
type SandboxProbeResult struct {
	EvidenceSource              EvidenceSource     `json:"evidence_source"`
	ContainerID                 string             `json:"container_id"`
	SandboxDigest               string             `json:"sandbox_digest"`
	Observation                 runner.Observation `json:"observation"`
	PiNonInteractiveSkillLoaded bool               `json:"pi_non_interactive_skill_loaded"`
	DFSCLIAvailable             bool               `json:"dfs_cli_available"`
	GateBlockedHookVerified     bool               `json:"gate_blocked_hook_verified"`
	HarmlessMarkerEchoed        bool               `json:"harmless_marker_echoed"`
	PaidModelInvoked            bool               `json:"paid_model_invoked"`
	HostHomeVisible             bool               `json:"host_home_visible"`
	RealCredentialsVisible      bool               `json:"real_credentials_visible"`
	UnapprovedNetworkAccessible bool               `json:"unapproved_network_accessible"`
	OtherTrialsVisible          bool               `json:"other_trials_visible"`
	FutureGitHistoryVisible     bool               `json:"future_git_history_visible"`
	HiddenVerifierVisible       bool               `json:"hidden_verifier_visible"`
	ReferenceFixVisible         bool               `json:"reference_fix_visible"`
	DFSCLISourceVisible         bool               `json:"dfs_cli_source_visible"`
}

// VerifierProbeResult reports independent-sandbox candidate transfer and good/bad patch checks.
type VerifierProbeResult struct {
	EvidenceSource         EvidenceSource   `json:"evidence_source"`
	VerifierContainerID    string           `json:"verifier_container_id"`
	VerifierSandboxDigest  string           `json:"verifier_sandbox_digest"`
	GoodObservedDigest     string           `json:"good_observed_digest"`
	BadObservedDigest      string           `json:"bad_observed_digest"`
	UntrackedFilesVerified bool             `json:"untracked_files_verified"`
	GoodEvidence           verdict.Evidence `json:"good_evidence"`
	BadEvidence            verdict.Evidence `json:"bad_evidence"`
}

// TimeoutProbeResult reports controlled timeout cancellation, detached cleanup, and residue counts.
type TimeoutProbeResult struct {
	EvidenceSource         EvidenceSource    `json:"evidence_source"`
	ContainerID            string            `json:"container_id"`
	Outcome                runner.RunOutcome `json:"outcome"`
	CleanupPerformed       bool              `json:"cleanup_performed"`
	CleanupUsedDetachedCtx bool              `json:"cleanup_used_detached_ctx"`
	CleanupError           string            `json:"cleanup_error,omitempty"`
	ResidualContainers     int               `json:"residual_containers"`
	ResidualTempDirs       int               `json:"residual_temp_dirs"`
	ResidualStateFiles     int               `json:"residual_state_files"`
	ProbeDigest            string            `json:"probe_digest"`
}

// Adapter abstracts the live Harbor/Pi/Docker preflight runtime boundary.
type Adapter interface {
	ProbeTools(ctx context.Context, m manifest.Manifest) (ToolProbeResult, error)
	ProbeSandbox(ctx context.Context, spec manifest.TrialSpec) (SandboxProbeResult, error)
	ProbeVerifier(ctx context.Context, spec manifest.TrialSpec, goodBundle CandidateBundle, badBundle CandidateBundle) (VerifierProbeResult, error)
	ProbeTimeout(ctx context.Context, spec manifest.TrialSpec) (TimeoutProbeResult, error)
}

// UnconfiguredAdapter is the fail-closed default when live container execution is not authorized or wired.
type UnconfiguredAdapter struct{}

func unconfiguredProbeErr() error {
	return &ProbeError{
		Class:   ErrorClassMissingEvidence,
		Message: "live runtime adapter not configured; offline verification cannot grant admission",
	}
}

func (UnconfiguredAdapter) ProbeTools(_ context.Context, _ manifest.Manifest) (ToolProbeResult, error) {
	return ToolProbeResult{EvidenceSource: EvidenceMissing}, unconfiguredProbeErr()
}

func (UnconfiguredAdapter) ProbeSandbox(_ context.Context, _ manifest.TrialSpec) (SandboxProbeResult, error) {
	return SandboxProbeResult{EvidenceSource: EvidenceMissing}, unconfiguredProbeErr()
}

func (UnconfiguredAdapter) ProbeVerifier(_ context.Context, _ manifest.TrialSpec, _ CandidateBundle, _ CandidateBundle) (VerifierProbeResult, error) {
	return VerifierProbeResult{EvidenceSource: EvidenceMissing}, unconfiguredProbeErr()
}

func (UnconfiguredAdapter) ProbeTimeout(_ context.Context, _ manifest.TrialSpec) (TimeoutProbeResult, error) {
	return TimeoutProbeResult{EvidenceSource: EvidenceMissing}, unconfiguredProbeErr()
}
