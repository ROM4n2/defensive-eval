package runner

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"dfs-eval/internal/manifest"
)

// RunOutcome classifies the process-level execution outcome.
type RunOutcome string

const (
	OutcomeCompleted     RunOutcome = "completed"
	OutcomeHumanRequired RunOutcome = "HUMAN_REQUIRED"
	OutcomeGateBlocked   RunOutcome = "GATE_BLOCKED"
	OutcomeTimeout       RunOutcome = "TIMEOUT"
	OutcomeCancelled     RunOutcome = "CANCELLED"
	OutcomeInfraError    RunOutcome = "INFRA_ERROR"
	OutcomeAbnormalExit  RunOutcome = "ABNORMAL_EXIT"
)

// Observation records the actual environment observed in the sandbox.
type Observation struct {
	Provider           string   `json:"provider"`
	ModelID            string   `json:"model_id"`
	ReasoningEffort    string   `json:"reasoning_effort"`
	PiVersion          string   `json:"pi_version"`
	HarborVersion      string   `json:"harbor_version"`
	BaseImageDigest    string   `json:"base_image_digest"`
	InstructionsDigest string   `json:"instructions_digest"`
	Tools              []string `json:"tools"`
	Permissions        []string `json:"permissions"`
	DFSAvailable       bool     `json:"dfs_available"`
	DFSSkillsVersion   string   `json:"dfs_skills_version,omitempty"`
	DFSSkillsDigest    string   `json:"dfs_skills_digest,omitempty"`
	DFSCLIVersion      string   `json:"dfs_cli_version,omitempty"`
	DFSCLIDigest       string   `json:"dfs_cli_digest,omitempty"`
	DFSHooksDigest     string   `json:"dfs_hooks_digest,omitempty"`
	SkillsLoaded       []string `json:"skills_loaded,omitempty"`
	EntrySkillInjected string   `json:"entry_skill_injected,omitempty"`
	SkillsExecuted     []string `json:"skills_executed,omitempty"`
	ForeignStateLeak   bool     `json:"foreign_state_leak,omitempty"`
}

// SkillLifecycle records DFS skill availability, loading, and execution separately.
type SkillLifecycle struct {
	Available bool     `json:"available"`
	Loaded    []string `json:"loaded,omitempty"`
	Executed  []string `json:"executed,omitempty"`
}

// RunEvent is an idempotent lifecycle event emitted during a trial attempt.
type RunEvent struct {
	EventID   string    `json:"event_id"`
	Kind      string    `json:"kind"`
	Detail    string    `json:"detail,omitempty"`
	Terminal  bool      `json:"terminal,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// ProcessResult holds the output of a simulated or real process execution.
type ProcessResult struct {
	Outcome         RunOutcome `json:"outcome"`
	RawReason       string     `json:"raw_reason,omitempty"`
	ExitCode        int        `json:"exit_code"`
	SkillsExecuted  []string   `json:"skills_executed,omitempty"`
	CandidateDigest string     `json:"candidate_digest,omitempty"`
	Events          []RunEvent `json:"events,omitempty"`
}

// ProcessHandle represents a running trial process.
type ProcessHandle interface {
	Wait(ctx context.Context) (ProcessResult, error)
	Cleanup(ctx context.Context) error
}

// ProcessExecutor abstracts the environment probe and trial execution backend.
type ProcessExecutor interface {
	Probe(ctx context.Context, spec manifest.TrialSpec) (Observation, error)
	Start(ctx context.Context, spec manifest.TrialSpec) (ProcessHandle, error)
}

// ExpectedEnv captures the expected environment snapshot from TrialSpec.
type ExpectedEnv struct {
	Model       manifest.ModelSpec     `json:"model"`
	Environment manifest.EnvironmentSpec `json:"environment"`
	DFSEnabled  bool                   `json:"dfs_enabled"`
	DFSSnapshot *manifest.DFSSnapshot  `json:"dfs_snapshot,omitempty"`
	EntrySkill  string                 `json:"entry_skill,omitempty"`
}

// RunRecord captures the lifecycle and attestation record of one trial attempt.
type RunRecord struct {
	TrialKey          string         `json:"trial_key"`
	Attempt           int            `json:"attempt"`
	ExperimentDigest  string         `json:"experiment_digest"`
	TaskDigest        string         `json:"task_digest"`
	TaskID            string         `json:"task_id"`
	Group             manifest.Group `json:"group"`
	Repeat            int            `json:"repeat"`
	ExpectedEnv       ExpectedEnv    `json:"expected_env"`
	ObservedEnv       Observation    `json:"observed_env"`
	AttestationPassed bool           `json:"attestation_passed"`
	AttestationError  string         `json:"attestation_error,omitempty"`
	PromptDelivered   bool           `json:"prompt_delivered"`
	SkillLifecycle    SkillLifecycle `json:"skill_lifecycle"`
	Outcome           RunOutcome     `json:"outcome"`
	TerminalRecorded  bool           `json:"terminal_recorded"`
	RawReason         string         `json:"raw_reason,omitempty"`
	ExitCode          int            `json:"exit_code"`
	CleanupPerformed  bool           `json:"cleanup_performed"`
	CleanupError      string         `json:"cleanup_error,omitempty"`
	DurationMS        int64          `json:"duration_ms"`
	Events            []RunEvent     `json:"events,omitempty"`
	ProgressCount     int            `json:"progress_count"`
	CandidateDigest   string         `json:"candidate_digest,omitempty"`
}

// Runner orchestrates pre-flight attestation, execution, and bounded cleanup.
type Runner struct {
	Executor       ProcessExecutor
	CleanupTimeout time.Duration
	Attempt        int
}

// Attest verifies that the observed sandbox matches TrialSpec before prompt delivery.
func Attest(spec manifest.TrialSpec, obs Observation) error {
	if obs.Provider != spec.Model.Provider ||
		obs.ModelID != spec.Model.ModelID ||
		obs.ReasoningEffort != spec.Model.ReasoningEffort ||
		obs.PiVersion != spec.Model.PiVersion ||
		obs.HarborVersion != spec.Model.HarborVersion {
		return fmt.Errorf("model or runner drift: expected %+v, got %s/%s (%s, pi=%s, harbor=%s)",
			spec.Model, obs.Provider, obs.ModelID, obs.ReasoningEffort, obs.PiVersion, obs.HarborVersion)
	}
	if obs.BaseImageDigest != spec.Environment.BaseImageDigest ||
		obs.InstructionsDigest != spec.Environment.InstructionsDigest {
		return fmt.Errorf("environment drift: base=%s instr=%s", obs.BaseImageDigest, obs.InstructionsDigest)
	}
	if !equalStringSet(obs.Tools, spec.Environment.Tools) || !equalStringSet(obs.Permissions, spec.Environment.Permissions) {
		return fmt.Errorf("tools or permissions mismatch: tools=%v perms=%v", obs.Tools, obs.Permissions)
	}
	if obs.ForeignStateLeak {
		return errors.New("isolation breach: foreign state visible in sandbox")
	}

	if !spec.DFSEnabled {
		if obs.DFSAvailable || len(obs.SkillsLoaded) > 0 || len(obs.SkillsExecuted) > 0 || obs.DFSSkillsVersion != "" ||
			obs.DFSSkillsDigest != "" || obs.DFSCLIVersion != "" || obs.DFSCLIDigest != "" ||
			obs.DFSHooksDigest != "" || obs.EntrySkillInjected != "" {
			return fmt.Errorf("group %s leaked DFS capability", spec.Group)
		}
		return nil
	}

	if spec.DFSSnapshot == nil {
		return fmt.Errorf("group %s missing expected DFS snapshot in spec", spec.Group)
	}
	if !obs.DFSAvailable {
		return fmt.Errorf("group %s missing required DFS installation", spec.Group)
	}
	if obs.DFSSkillsVersion != spec.DFSSnapshot.SkillsVersion ||
		obs.DFSSkillsDigest != spec.DFSSnapshot.SkillsDigest ||
		obs.DFSCLIVersion != spec.DFSSnapshot.CLIVersion ||
		obs.DFSCLIDigest != spec.DFSSnapshot.CLIDigest ||
		obs.DFSHooksDigest != spec.DFSSnapshot.HooksDigest {
		return fmt.Errorf("group %s DFS snapshot drift", spec.Group)
	}
	if len(obs.SkillsLoaded) == 0 {
		return fmt.Errorf("group %s DFS skills not loaded", spec.Group)
	}
	if spec.Group == manifest.GroupB && obs.EntrySkillInjected != "" {
		return fmt.Errorf("group B must not inject entry skill, got %q", obs.EntrySkillInjected)
	}
	if spec.Group == manifest.GroupC {
		if obs.EntrySkillInjected != spec.EntrySkill {
			return fmt.Errorf("group C entry skill mismatch: expected %q, got %q", spec.EntrySkill, obs.EntrySkillInjected)
		}
		if !slices.Contains(obs.SkillsLoaded, spec.EntrySkill) {
			return fmt.Errorf("group C entry skill %q not present in loaded skills", spec.EntrySkill)
		}
	}
	return nil
}

// Run executes a single TrialSpec through Probe -> Attest -> Start -> Wait -> Cleanup.
func (r *Runner) Run(ctx context.Context, spec manifest.TrialSpec) (RunRecord, error) {
	start := time.Now()
	attempt := r.Attempt
	if attempt < 1 {
		attempt = 1
	}

	rec := RunRecord{
		TrialKey:         spec.TrialKey,
		Attempt:          attempt,
		ExperimentDigest: spec.ExperimentDigest,
		TaskDigest:       spec.TaskDigest,
		TaskID:           spec.TaskID,
		Group:            spec.Group,
		Repeat:           spec.Repeat,
		ExpectedEnv: ExpectedEnv{
			Model:       spec.Model,
			Environment: spec.Environment,
			DFSEnabled:  spec.DFSEnabled,
			DFSSnapshot: spec.DFSSnapshot,
			EntrySkill:  spec.EntrySkill,
		},
	}

	if r.Executor == nil {
		rec.Outcome = OutcomeInfraError
		rec.TerminalRecorded = true
		rec.RawReason = "nil process executor"
		return rec, errors.New(rec.RawReason)
	}

	obs, err := r.Executor.Probe(ctx, spec)
	if err != nil {
		rec.Outcome = OutcomeInfraError
		rec.TerminalRecorded = true
		rec.RawReason = fmt.Sprintf("probe failed: %v", err)
		rec.DurationMS = time.Since(start).Milliseconds()
		return rec, err
	}
	rec.ObservedEnv = obs
	rec.SkillLifecycle = SkillLifecycle{
		Available: obs.DFSAvailable,
		Loaded:    append([]string(nil), obs.SkillsLoaded...),
	}

	if err := Attest(spec, obs); err != nil {
		rec.AttestationPassed = false
		rec.AttestationError = err.Error()
		rec.PromptDelivered = false
		rec.Outcome = OutcomeInfraError
		rec.TerminalRecorded = true
		rec.RawReason = err.Error()
		rec.DurationMS = time.Since(start).Milliseconds()
		return rec, err
	}

	rec.AttestationPassed = true
	rec.PromptDelivered = true

	var timeout time.Duration
	switch {
	case spec.Budget.TimeoutSeconds <= 0:
		timeout = time.Second
	case spec.Budget.TimeoutSeconds > math.MaxInt64/int64(time.Second):
		timeout = time.Duration(math.MaxInt64)
	default:
		timeout = time.Duration(spec.Budget.TimeoutSeconds) * time.Second
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	handle, err := r.Executor.Start(execCtx, spec)
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
			rec.Outcome = OutcomeCancelled
		case errors.Is(err, context.DeadlineExceeded) || errors.Is(execCtx.Err(), context.DeadlineExceeded):
			rec.Outcome = OutcomeTimeout
		default:
			rec.Outcome = OutcomeInfraError
		}
		rec.TerminalRecorded = true
		rec.RawReason = fmt.Sprintf("start failed: %v", err)
		rec.DurationMS = time.Since(start).Milliseconds()
		return rec, err
	}

	res, waitErr := handle.Wait(execCtx)
	if ctx.Err() != nil || execCtx.Err() != nil ||
		errors.Is(waitErr, context.Canceled) || errors.Is(waitErr, context.DeadlineExceeded) ||
		res.Outcome == OutcomeTimeout || res.Outcome == OutcomeCancelled {
		r.cleanupAndFinalize(&rec, handle, ctx.Err(), waitErr, res)
		rec.DurationMS = time.Since(start).Milliseconds()
		return rec, nil
	}

	rec.ExitCode = res.ExitCode
	rec.CandidateDigest = res.CandidateDigest
	rec.SkillLifecycle.Executed = pickExecuted(res.SkillsExecuted, obs.SkillsExecuted)
	rec.DeduplicateEvents(res.Events)

	if res.Outcome != "" {
		rec.Outcome = res.Outcome
		rec.RawReason = res.RawReason
	} else if waitErr != nil {
		rec.Outcome = OutcomeAbnormalExit
		rec.RawReason = waitErr.Error()
	} else {
		rec.Outcome = OutcomeCompleted
	}
	if rec.RawReason == "" && waitErr != nil {
		rec.RawReason = waitErr.Error()
	}

	rec.TerminalRecorded = true
	rec.DurationMS = time.Since(start).Milliseconds()
	return rec, nil
}

func (r *Runner) cleanupAndFinalize(rec *RunRecord, handle ProcessHandle, parentErr, waitErr error, res ProcessResult) {
	cleanupTimeout := r.CleanupTimeout
	if cleanupTimeout <= 0 {
		cleanupTimeout = 5 * time.Second
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()

	if err := handle.Cleanup(cleanupCtx); err != nil {
		rec.CleanupError = err.Error()
	}
	rec.CleanupPerformed = true
	rec.ExitCode = res.ExitCode
	rec.CandidateDigest = res.CandidateDigest
	rec.SkillLifecycle.Executed = pickExecuted(res.SkillsExecuted, rec.ObservedEnv.SkillsExecuted)
	rec.DeduplicateEvents(res.Events)

	if errors.Is(parentErr, context.Canceled) || errors.Is(waitErr, context.Canceled) || res.Outcome == OutcomeCancelled {
		rec.Outcome = OutcomeCancelled
	} else {
		rec.Outcome = OutcomeTimeout
	}
	switch {
	case strings.TrimSpace(res.RawReason) != "":
		rec.RawReason = res.RawReason
	case waitErr != nil:
		rec.RawReason = waitErr.Error()
	default:
		rec.RawReason = string(rec.Outcome)
	}
	rec.TerminalRecorded = true
}

// DeduplicateEvents appends non-duplicate events and keeps at most one terminal event.
func (rec *RunRecord) DeduplicateEvents(events []RunEvent) {
	seen := make(map[string]bool, len(rec.Events))
	hasTerminal := false
	for _, ev := range rec.Events {
		seen[ev.EventID] = true
		if ev.Terminal {
			hasTerminal = true
		}
	}
	for _, ev := range events {
		if ev.EventID == "" || seen[ev.EventID] {
			continue
		}
		if ev.Terminal && hasTerminal {
			continue
		}
		seen[ev.EventID] = true
		if ev.Terminal {
			hasTerminal = true
		}
		rec.Events = append(rec.Events, ev)
	}
	rec.ProgressCount = len(rec.Events)
}

func pickExecuted(fromRes, fromObs []string) []string {
	if len(fromRes) > 0 {
		return append([]string(nil), fromRes...)
	}
	if len(fromObs) > 0 {
		return append([]string(nil), fromObs...)
	}
	return nil
}

func equalStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	ca := append([]string(nil), a...)
	cb := append([]string(nil), b...)
	slices.Sort(ca)
	slices.Sort(cb)
	return slices.Equal(ca, cb)
}
