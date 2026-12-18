package core

import (
	"errors"
	"math"
)

type Findings struct {
	Reason                              string
	Attempt, Rule                       string
	Target, RegressionFree, Constraints bool
	Evidence                            []string
}
type Charge struct {
	Request string
	Cost    *int64
}
type Facts struct {
	Trial, Attempt, Task, System, Rule, Signal string
	Duration                                   *int64
	Charges                                    []Charge
	Findings                                   Findings
}
type Policy struct{ Limit, Timeout int64 }
type Decision struct {
	AcceptancePassed                           bool
	Reason                                     string
	Trial, Attempt, Task, System, Rule, Status string
	Delivery                                   bool
	Cost                                       *int64
	Duration                                   *int64
	Evidence                                   []string
}

// DecideAttempt consumes independent facts, never the wrapper's success claim.
func DecideAttempt(f Facts, p Policy) (Decision, error) {
	d := Decision{Trial: f.Trial, Attempt: f.Attempt, Task: f.Task, System: f.System, Rule: f.Rule, Duration: f.Duration, Status: "INFRA_ERROR"}
	if f.Trial == "" || f.Attempt == "" || f.Task == "" || f.System == "" || f.Rule == "" || p.Timeout <= 0 || p.Limit < 0 {
		return d, errors.New("incomplete decision policy or identity")
	}
	seen := map[string]int64{}
	var total int64
	complete := f.Charges != nil
	for _, c := range f.Charges {
		if c.Request == "" || c.Cost == nil {
			complete = false
			continue
		}
		if prior, ok := seen[c.Request]; ok {
			if prior != *c.Cost {
				return d, errors.New("conflicting charge")
			}
			continue
		}
		if *c.Cost < 0 || *c.Cost > math.MaxInt64-total {
			return d, errors.New("invalid cost")
		}
		total += *c.Cost
		seen[c.Request] = *c.Cost
	}
	if complete {
		d.Cost = &total
	}
	a := f.Findings
	d.Reason = a.Reason
	proven := a.Attempt == f.Attempt && a.Rule == f.Rule && len(a.Evidence) > 0
	for _, ref := range a.Evidence {
		if ref == "" {
			proven = false
		}
	}
	if proven {
		d.Evidence = a.Evidence
		d.AcceptancePassed = a.Target && a.RegressionFree && a.Constraints
	}
	switch f.Signal {
	case "gate_blocked":
		d.Status = "GATE_BLOCKED"
		return d, nil
	case "human_required":
		d.Status = "HUMAN_REQUIRED"
		return d, nil
	case "infra_error", "cancelled":
		return d, nil
	case "completed", "timeout", "failed":
	default:
		return d, errors.New("invalid workflow signal")
	}
	if !complete || f.Duration == nil || *f.Duration < 0 {
		return d, nil
	}
	switch {
	case f.Signal == "timeout" || total > p.Limit || *f.Duration > p.Timeout:
		d.Status = "BUDGET_EXCEEDED"
	case f.Signal == "failed":
		d.Status = "TASK_FAILED"
	case !proven:
		return d, nil
	case !d.AcceptancePassed:
		d.Status = "TASK_FAILED"
	default:
		d.Status = "SUCCESS"
		d.Delivery = true
	}
	return d, nil
}
