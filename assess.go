package main

import (
	"context"
	"dfs-eval/internal/core"
	"dfs-eval/internal/domain"
	"dfs-eval/internal/report"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
)

// Offline replay of trusted evaluator facts only. This never grants admission.
func assessCLI(args []string, out io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: assess <evaluator-facts.json>")
	}
	raw, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	canonical, err := core.Canonical(raw)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(strings.NewReader(canonical))
	dec.DisallowUnknownFields()
	var rows []domain.AssessmentInput
	if err := dec.Decode(&rows); err != nil {
		return err
	}
	if len(rows) == 0 {
		return errors.New("empty assessment")
	}
	var decisions []core.Decision
	for _, r := range rows {
		if r.Limit == nil {
			return errors.New("missing budget")
		}
		findings, err := (domain.Domain{}).Assess(context.Background(), r)
		if err != nil {
			return err
		}
		d, err := core.DecideAttempt(core.Facts{Trial: r.Trial, Attempt: r.Attempt, Task: r.Task, System: r.System, Rule: r.Rule, Signal: r.Signal, Duration: r.Duration, Charges: r.Charges, Findings: findings}, core.Policy{Limit: *r.Limit, Timeout: r.Timeout})
		if err != nil {
			return err
		}
		decisions = append(decisions, d)
	}
	analysis, err := report.Analyze(decisions)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(analysis)
}
