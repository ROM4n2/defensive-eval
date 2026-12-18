package domain

import (
	"context"
	"dfs-eval/internal/core"
	"dfs-eval/internal/experiment"
	"dfs-eval/internal/manifest"
	"errors"
	"strconv"
)

// AssessmentInput is evaluator-owned. Never decode this envelope from subject output.
type AssessmentInput struct {
	Trial, Attempt, Task, System, Rule, Kind, Signal string
	Limit                                            *int64
	Timeout                                          int64
	Duration                                         *int64
	Charges                                          []core.Charge
	Selectors, Constraints                           []string
	Candidate, Agent                                 string
	Observation                                      struct {
		Attempt, Rule, Ref, Expected, Actual string
		Verifier                             experiment.VerifierObservation
	}
}
type Domain struct{}
type Findings = core.Findings

func (Domain) Assess(ctx context.Context, in AssessmentInput) (Findings, error) {
	if err := ctx.Err(); err != nil {
		return Findings{}, err
	}
	o := in.Observation
	if o.Attempt != in.Attempt || o.Rule != in.Rule || o.Ref == "" {
		return Findings{}, nil
	}
	f := Findings{Attempt: o.Attempt, Rule: o.Rule, Evidence: []string{o.Ref}}
	switch in.Kind {
	case "engineering":
		if in.Candidate == "" || in.Candidate != o.Verifier.ObservedDigest || len(in.Selectors) == 0 {
			return Findings{}, nil
		}
		spec := manifest.TrialSpec{ExistingTests: in.Selectors, HardConstraints: in.Constraints}
		ev, err := experiment.CollectEvidence(experiment.Requirements{Spec: spec, AgentContainer: in.Agent}, o.Verifier)
		if err != nil {
			return Findings{Reason: err.Error()}, nil
		}
		f.Target = *o.Verifier.Hidden.Exit == 0
		f.RegressionFree = !ev.RegressionDetected
		f.Constraints = ev.ConstraintsSatisfied
	case "exit", "state":
		if len(in.Constraints) != 0 || o.Expected == "" || o.Actual == "" {
			return Findings{}, nil
		}
		if in.Kind == "exit" {
			for _, value := range []string{o.Expected, o.Actual} {
				n, err := strconv.ParseUint(value, 10, 8)
				if err != nil || strconv.FormatUint(n, 10) != value {
					return Findings{}, errors.New("invalid observed or required exit")
				}
			}
		}
		f.Target = o.Expected == o.Actual
		f.RegressionFree = true
		f.Constraints = true
	default:
		return Findings{}, errors.New("unsupported domain")
	}
	return f, nil
}
