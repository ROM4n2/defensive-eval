package runner

import (
	"context"
	"sync"

	"dfs-eval/internal/manifest"
)

// SimBehavior defines a deterministic simulated trial outcome for offline execution.
type SimBehavior struct {
	Observation Observation
	Result      ProcessResult
	WaitErr     error
	Delay       <-chan struct{}
}

// SimExecutor is a deterministic in-memory ProcessExecutor for offline M2-M5 verification.
type SimExecutor struct {
	mu          sync.Mutex
	Behaviors   map[string]SimBehavior
	CleanedKeys []string
}

// Probe returns the scripted Observation or a matching baseline Observation derived from spec.
func (s *SimExecutor) Probe(_ context.Context, spec manifest.TrialSpec) (Observation, error) {
	s.mu.Lock()
	b, ok := s.Behaviors[spec.TrialKey]
	s.mu.Unlock()
	if ok && b.Observation.ModelID != "" {
		return b.Observation, nil
	}
	return DefaultObservation(spec), nil
}

// Start launches a simulated trial handle.
func (s *SimExecutor) Start(_ context.Context, spec manifest.TrialSpec) (ProcessHandle, error) {
	s.mu.Lock()
	b := s.Behaviors[spec.TrialKey]
	s.mu.Unlock()
	return &simHandle{
		trialKey: spec.TrialKey,
		behavior: b,
		owner:    s,
	}, nil
}

// DefaultObservation constructs a spec-compliant Observation for offline simulation.
func DefaultObservation(spec manifest.TrialSpec) Observation {
	obs := Observation{
		Provider:           spec.Model.Provider,
		ModelID:            spec.Model.ModelID,
		ReasoningEffort:    spec.Model.ReasoningEffort,
		PiVersion:          spec.Model.PiVersion,
		HarborVersion:      spec.Model.HarborVersion,
		BaseImageDigest:    spec.Environment.BaseImageDigest,
		InstructionsDigest: spec.Environment.InstructionsDigest,
		Tools:              append([]string(nil), spec.Environment.Tools...),
		Permissions:        append([]string(nil), spec.Environment.Permissions...),
	}
	if spec.DFSEnabled && spec.DFSSnapshot != nil {
		obs.DFSAvailable = true
		obs.DFSSkillsVersion = spec.DFSSnapshot.SkillsVersion
		obs.DFSSkillsDigest = spec.DFSSnapshot.SkillsDigest
		obs.DFSCLIVersion = spec.DFSSnapshot.CLIVersion
		obs.DFSCLIDigest = spec.DFSSnapshot.CLIDigest
		obs.DFSHooksDigest = spec.DFSSnapshot.HooksDigest
		obs.SkillsLoaded = []string{"dfs-debug", "dfs-plan", "dfs-exec"}
		obs.EntrySkillInjected = spec.EntrySkill
	}
	return obs
}

type simHandle struct {
	trialKey string
	behavior SimBehavior
	owner    *SimExecutor
}

func (h *simHandle) Wait(ctx context.Context) (ProcessResult, error) {
	if h.behavior.Delay != nil {
		select {
		case <-ctx.Done():
			return h.behavior.Result, ctx.Err()
		case <-h.behavior.Delay:
		}
	}
	if ctx.Err() != nil {
		return h.behavior.Result, ctx.Err()
	}
	return h.behavior.Result, h.behavior.WaitErr
}

func (h *simHandle) Cleanup(_ context.Context) error {
	h.owner.mu.Lock()
	h.owner.CleanedKeys = append(h.owner.CleanedKeys, h.trialKey)
	h.owner.mu.Unlock()
	return nil
}
