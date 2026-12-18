package domain

import (
	"fmt"
	"strings"
)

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

type EngineeringEvidence struct {
	VerifierPassed       bool
	RegressionDetected   bool
	ConstraintsSatisfied bool
}

func validatePytestPhase(p PhaseObservation) (failed bool, err error) {
	if p.Exit == nil || len(p.Collected) == 0 || len(p.Reports) != len(p.Collected) {
		return false, fmt.Errorf("missing or incomplete pytest report")
	}
	seen := map[string]bool{}
	skipped := 0
	for _, id := range p.Collected {
		file, node, ok := strings.Cut(id, "::")
		if !ok || file == "" || node == "" || seen[id] {
			return false, fmt.Errorf("invalid or duplicate pytest node %q", id)
		}
		seen[id] = true
		switch p.Reports[id] {
		case "skipped":
			skipped++
		case "failed":
			failed = true
		case "passed":
		default:
			return false, fmt.Errorf("missing or invalid outcome for %q", id)
		}
	}
	if skipped > 0 || (*p.Exit != 0 && *p.Exit != 1) || (*p.Exit == 1) != failed {
		return false, fmt.Errorf("skipped tests or inconsistent pytest exit")
	}
	return failed, nil
}

// ValidateEngineeringEvidence validates evaluator-observed independent verifier evidence
// for software engineering tasks without importing legacy packages.
func ValidateEngineeringEvidence(agentContainer string, selectors, constraints []string, observed VerifierObservation) (EngineeringEvidence, error) {
	cid := strings.TrimSpace(observed.VerifierContainerID)
	if cid == "" || strings.TrimSpace(agentContainer) == "" || cid == strings.TrimSpace(agentContainer) {
		return EngineeringEvidence{}, fmt.Errorf("verifier container not independent")
	}
	regression, err := validatePytestPhase(observed.Existing)
	if err != nil {
		return EngineeringEvidence{}, fmt.Errorf("existing: %w", err)
	}
	for _, selector := range selectors {
		matched := false
		for _, id := range observed.Existing.Collected {
			if id == selector || strings.HasPrefix(id, selector+"::") {
				matched = true
				break
			}
		}
		if !matched {
			return EngineeringEvidence{}, fmt.Errorf("unobserved selector %q", selector)
		}
	}
	hiddenFailed, err := validatePytestPhase(observed.Hidden)
	if err != nil {
		return EngineeringEvidence{}, fmt.Errorf("hidden: %w", err)
	}
	constraintsSatisfied := true
	for _, name := range constraints {
		c := observed.Constraints[name]
		if c.Source != "candidate-diff" || name != "protect-tests" {
			return EngineeringEvidence{}, fmt.Errorf("missing trusted source for constraint %q", name)
		}
		switch c.Status {
		case "satisfied":
		case "violated":
			constraintsSatisfied = false
		default:
			return EngineeringEvidence{}, fmt.Errorf("unobserved constraint %q", name)
		}
	}
	return EngineeringEvidence{
		VerifierPassed:       !regression && !hiddenFailed,
		RegressionDetected:   regression,
		ConstraintsSatisfied: constraintsSatisfied,
	}, nil
}
