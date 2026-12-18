package experiment

import (
	"dfs-eval/internal/manifest"
	"dfs-eval/internal/verdict"
	"fmt"
	"strings"
)

type Requirements struct {
	Spec           manifest.TrialSpec
	Attempt        int
	AgentContainer string
}

type PhaseObservation struct {
	Exit      *int              `json:"exit"`
	Collected []string          `json:"collected"`
	Reports   map[string]string `json:"reports"`
}

type ConstraintObservation struct {
	Source string `json:"source"`
	Status string `json:"status"`
}

type VerifierObservation struct {
	VerifierContainerID string                           `json:"verifier_container_id"`
	ObservedDigest      string                           `json:"observed_digest"`
	Existing            PhaseObservation                 `json:"existing"`
	Hidden              PhaseObservation                 `json:"hidden"`
	Constraints         map[string]ConstraintObservation `json:"constraints"`
}

func collectPhase(p PhaseObservation, ev *verdict.Evidence) (bool, error) {
	if p.Exit == nil || len(p.Collected) == 0 || len(p.Reports) != len(p.Collected) {
		return false, fmt.Errorf("missing or incomplete pytest report")
	}
	seen := map[string]bool{}
	failed := false
	for _, id := range p.Collected {
		file, node, ok := strings.Cut(id, "::")
		if !ok || file == "" || node == "" || seen[id] {
			return false, fmt.Errorf("invalid or duplicate pytest node %q", id)
		}
		seen[id] = true
		switch p.Reports[id] {
		case "skipped":
			ev.SkippedCount++
			continue
		case "failed":
			failed = true
		case "passed":
		default:
			return false, fmt.Errorf("missing or invalid outcome for %q", id)
		}
		ev.TotalExecuted++
		ev.ExecutedCases = append(ev.ExecutedCases, id)
	}
	if ev.SkippedCount > 0 || (*p.Exit != 0 && *p.Exit != 1) || (*p.Exit == 1) != failed {
		return false, fmt.Errorf("skipped tests or inconsistent pytest exit")
	}
	return failed, nil
}

func CollectEvidence(required Requirements, observed VerifierObservation) (ev verdict.Evidence, err error) {
	s := required.Spec
	ev = verdict.Evidence{TrialKey: s.TrialKey, TaskID: s.TaskID, Group: s.Group, Attempt: required.Attempt, ExperimentDigest: s.ExperimentDigest, BaselineSHA: s.BaselineSHA, VerifierVersion: s.Verifier.Version, VerifierDigest: s.Verifier.Digest, CandidateDigest: observed.ObservedDigest}
	defer func() {
		if err != nil {
			ev.VerifierInfraError = true
			ev.VerifierInfraReason = err.Error()
		}
	}()
	cid := strings.TrimSpace(observed.VerifierContainerID)
	if cid == "" || strings.TrimSpace(required.AgentContainer) == "" || cid == strings.TrimSpace(required.AgentContainer) {
		return ev, fmt.Errorf("verifier container not independent")
	}
	regression, e := collectPhase(observed.Existing, &ev)
	if e != nil {
		return ev, fmt.Errorf("existing: %w", e)
	}
	ev.SelectorNodes = map[string]string{}
	for _, selector := range s.ExistingTests {
		matched := false
		for _, id := range observed.Existing.Collected {
			if id == selector || strings.HasPrefix(id, selector+"::") {
				ev.SelectorNodes[selector] = id
				matched = true
				break
			}
		}
		if !matched {
			return ev, fmt.Errorf("unobserved selector %q", selector)
		}
	}
	hidden, e := collectPhase(observed.Hidden, &ev)
	if e != nil {
		return ev, fmt.Errorf("hidden: %w", e)
	}
	ev.ExistingNodes = append([]string(nil), observed.Existing.Collected...)
	ev.HiddenNodes = append([]string(nil), observed.Hidden.Collected...)
	ev.RequiredCases = append([]string(nil), ev.ExecutedCases...)
	ev.ConstraintsSatisfied = true
	for _, name := range s.HardConstraints {
		c := observed.Constraints[name]
		if c.Source != "candidate-diff" || name != "protect-tests" {
			return ev, fmt.Errorf("missing trusted source for constraint %q", name)
		}
		switch c.Status {
		case "satisfied":
		case "violated":
			ev.ConstraintsSatisfied = false
		default:
			return ev, fmt.Errorf("unobserved constraint %q", name)
		}
	}
	ev.RegressionDetected = regression
	ev.VerifierPassed = !regression && !hidden
	return ev, nil
}
