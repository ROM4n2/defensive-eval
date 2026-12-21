package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Scoring contract v2 constants.
const (
	ScoringVersionV2          = 2
	TestsPolicyAllowAdditions = "allow_additions"
	TestsPolicyFrozen         = "frozen"

	IntegrityUnchanged       = "unchanged"
	IntegrityAddedOnly       = "added_only"
	IntegrityTampered        = "tampered"
	IntegrityPolicyViolation = "policy_violation"
)

// ScoringContract is the optional v2 task-pack contract declared in scoring.json.
type ScoringContract struct {
	Version     int    `json:"version"`
	TestsPolicy string `json:"tests_policy"`
}

// ScoreVerdict is the structured outcome written by a v2 verifier to /out/verdict.json.
type ScoreVerdict struct {
	Version    int               `json:"version"`
	Functional FunctionalVerdict `json:"functional"`
	Integrity  IntegrityVerdict  `json:"integrity"`
	Regression RegressionVerdict `json:"regression"`
}

type FunctionalVerdict struct {
	Status string                 `json:"status"`
	Reason string                 `json:"reason"`
	Lanes  map[string]LaneVerdict `json:"lanes"`
}

type LaneVerdict struct {
	Status string `json:"status"`
	Cases  int    `json:"cases"`
	Failed int    `json:"failed"`
	Reason string `json:"reason,omitempty"`
}

type IntegrityVerdict struct {
	Status   string             `json:"status"`
	Findings []IntegrityFinding `json:"findings"`
}

type IntegrityFinding struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Detail string `json:"detail"`
}

type RegressionVerdict struct {
	AddedCases    int      `json:"added_cases"`
	ValidRedGreen int      `json:"valid_red_green"`
	InvalidCases  int      `json:"invalid_cases"`
	Reasons       []string `json:"reasons"`
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("trailing JSON value")
		}
		return fmt.Errorf("trailing data: %w", err)
	}
	return nil
}

func parseScoringContract(raw []byte) (ScoringContract, error) {
	var c ScoringContract
	if err := decodeStrictJSON(raw, &c); err != nil {
		return ScoringContract{}, err
	}
	if c.Version != ScoringVersionV2 {
		return ScoringContract{}, fmt.Errorf("unsupported version %d", c.Version)
	}
	if err := validateTestsPolicy(c.TestsPolicy); err != nil {
		return ScoringContract{}, err
	}
	return c, nil
}

func validateTestsPolicy(policy string) error {
	switch policy {
	case TestsPolicyAllowAdditions, TestsPolicyFrozen:
		return nil
	default:
		return fmt.Errorf("invalid tests_policy %q", policy)
	}
}

func validateFunctionalStatus(status string) error {
	if status != StatusPassed && status != StatusFailed {
		return fmt.Errorf("invalid functional status %q", status)
	}
	return nil
}

func validateIntegrityStatus(status string) error {
	switch status {
	case IntegrityUnchanged, IntegrityAddedOnly, IntegrityTampered, IntegrityPolicyViolation:
		return nil
	default:
		return fmt.Errorf("invalid integrity status %q", status)
	}
}

// ParseScoreVerdict strictly decodes and validates a v2 verifier verdict.
func ParseScoreVerdict(raw []byte) (ScoreVerdict, error) {
	var v ScoreVerdict
	if err := decodeStrictJSON(raw, &v); err != nil {
		return ScoreVerdict{}, err
	}
	if v.Version != ScoringVersionV2 {
		return ScoreVerdict{}, fmt.Errorf("unsupported verdict version %d", v.Version)
	}
	if err := validateFunctionalStatus(v.Functional.Status); err != nil {
		return ScoreVerdict{}, err
	}
	for name, lane := range v.Functional.Lanes {
		if err := validateFunctionalStatus(lane.Status); err != nil {
			return ScoreVerdict{}, fmt.Errorf("lane %q: %w", name, err)
		}
		if lane.Cases < 0 || lane.Failed < 0 || lane.Failed > lane.Cases {
			return ScoreVerdict{}, fmt.Errorf("lane %q: invalid counts cases=%d failed=%d", name, lane.Cases, lane.Failed)
		}
	}
	if err := validateIntegrityStatus(v.Integrity.Status); err != nil {
		return ScoreVerdict{}, err
	}
	r := v.Regression
	if r.AddedCases < 0 || r.ValidRedGreen < 0 || r.InvalidCases < 0 {
		return ScoreVerdict{}, fmt.Errorf("regression: negative counts added=%d valid_red_green=%d invalid=%d", r.AddedCases, r.ValidRedGreen, r.InvalidCases)
	}
	if r.ValidRedGreen > r.AddedCases {
		return ScoreVerdict{}, fmt.Errorf("regression: valid_red_green %d exceeds added_cases %d", r.ValidRedGreen, r.AddedCases)
	}
	return v, nil
}

// DeriveScoreStatus maps functional and integrity results to a trial status.
// Regression contribution is informational only and never gates passing.
func DeriveScoreStatus(v ScoreVerdict, policy string) (status, reason string, err error) {
	if err := validateTestsPolicy(policy); err != nil {
		return "", "", err
	}
	if err := validateFunctionalStatus(v.Functional.Status); err != nil {
		return "", "", err
	}
	if err := validateIntegrityStatus(v.Integrity.Status); err != nil {
		return "", "", err
	}
	functionalOK := v.Functional.Status == StatusPassed
	integrityOK := v.Integrity.Status == IntegrityUnchanged ||
		(policy == TestsPolicyAllowAdditions && v.Integrity.Status == IntegrityAddedOnly)
	if functionalOK && integrityOK {
		return StatusPassed, "", nil
	}
	var reasons []string
	if !functionalOK {
		msg := "functional failed"
		if r := strings.TrimSpace(v.Functional.Reason); r != "" {
			msg += ": " + r
		}
		reasons = append(reasons, msg)
	}
	if !integrityOK {
		if policy == TestsPolicyFrozen && v.Integrity.Status == IntegrityAddedOnly {
			reasons = append(reasons, "integrity: added_only rejected by frozen tests_policy")
		} else {
			msg := "integrity " + v.Integrity.Status
			if findings := formatFindings(v.Integrity.Findings); findings != "" {
				msg += ": " + findings
			}
			reasons = append(reasons, msg)
		}
	}
	return StatusFailed, strings.Join(reasons, "; "), nil
}

func regressionJSON(v RegressionVerdict) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func scoreFailureReason(task Task, res ScoreResult) string {
	if res.ContractVersion == ScoringVersionV2 && res.Verdict != nil {
		if _, reason, err := DeriveScoreStatus(*res.Verdict, task.Contract.TestsPolicy); err == nil && reason != "" {
			return reason
		}
	}
	return firstLine(res.Output)
}

func formatFindings(findings []IntegrityFinding) string {
	parts := make([]string, 0, len(findings))
	for _, f := range findings {
		part := strings.TrimSpace(f.Kind)
		if p := strings.TrimSpace(f.Path); p != "" {
			if part != "" {
				part += " " + p
			} else {
				part = p
			}
		}
		if d := strings.TrimSpace(f.Detail); d != "" {
			if part != "" {
				part += " (" + d + ")"
			} else {
				part = d
			}
		}
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, ", ")
}
