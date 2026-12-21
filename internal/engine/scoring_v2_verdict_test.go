package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"dfs-eval/internal/infra/sandbox"
)

func rawVerdictJSON(functionalStatus, functionalReason, integrityStatus, lanes string) string {
	return fmt.Sprintf(`{
	  "version": 2,
	  "functional": {"status": %q, "reason": %q, "lanes": %s},
	  "integrity": {"status": %q, "findings": []},
	  "regression": {"added_cases": 0, "valid_red_green": 0, "invalid_cases": 0, "reasons": []}
	}`, functionalStatus, functionalReason, lanes, integrityStatus)
}

func TestV2FunctionalSummaryContradictsDetailsIsInfraError(t *testing.T) {
	cases := []struct {
		name            string
		verdict         string
		wantErrContains string
	}{
		{
			name: "passed summary with failed required detail",
			verdict: rawVerdictJSON(StatusPassed, "", IntegrityAddedOnly,
				`{"original": {"status": "passed", "cases": 30, "failed": 0}, "hidden": {"status": "failed", "cases": 5, "failed": 2}}`),
			wantErrContains: "contradicts lane",
		},
		{
			name: "passed summary with missing required detail",
			verdict: rawVerdictJSON(StatusPassed, "", IntegrityAddedOnly,
				`{"original": {"status": "passed", "cases": 30, "failed": 0}}`),
			wantErrContains: `functional lane "hidden" missing`,
		},
		{
			name: "passed summary with unexecuted required detail",
			verdict: rawVerdictJSON(StatusPassed, "", IntegrityAddedOnly,
				`{"original": {"status": "passed", "cases": 30, "failed": 0}, "hidden": {"status": "passed", "cases": 0, "failed": 0}}`),
			wantErrContains: "not executed",
		},
		{
			name: "failed summary with all details passed",
			verdict: rawVerdictJSON(StatusFailed, "claimed failure", IntegrityUnchanged,
				`{"original": {"status": "passed", "cases": 30, "failed": 0}, "hidden": {"status": "passed", "cases": 5, "failed": 0}}`),
			wantErrContains: "contradicts all lanes passed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := loadV2Task(t, TestsPolicyAllowAdditions)
			sb := &fakeSandbox{verifierFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
				writeVerdictToOut(t, spec, tc.verdict)
				return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0, Stdout: "mismatched verdict"}, nil
			}}
			res, err := ContainerScorer{Sandbox: sb}.Score(t.Context(), ScoreRequest{Task: task, Image: "img", Timeout: 10 * time.Second})
			if err == nil || !IsPermanent(err) {
				t.Fatalf("err=%v, want permanent error", err)
			}
			if !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Fatalf("err=%q missing %q", err.Error(), tc.wantErrContains)
			}
			if res.Status != StatusInfraError {
				t.Fatalf("status=%s want infra_error", res.Status)
			}
			if res.Verdict != nil {
				t.Fatalf("invalid verdict must not be accepted: %+v", res.Verdict)
			}
			if !strings.Contains(res.Output, "invalid /out/verdict.json") {
				t.Fatalf("output missing invalid verdict marker: %q", res.Output)
			}
		})
	}
}

func TestV2ExecutedFunctionalFailureStaysFunctionalFailed(t *testing.T) {
	task := loadV2Task(t, TestsPolicyAllowAdditions)
	verdict := rawVerdictJSON(StatusFailed, "hidden lane failed: 2 cases", IntegrityUnchanged,
		`{"original": {"status": "passed", "cases": 30, "failed": 0}, "hidden": {"status": "failed", "cases": 5, "failed": 2}}`)
	sb := &fakeSandbox{verifierFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		writeVerdictToOut(t, spec, verdict)
		return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0, Stdout: "real failure"}, nil
	}}
	res, err := ContainerScorer{Sandbox: sb}.Score(t.Context(), ScoreRequest{Task: task, Image: "img", Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("real functional failure should not be infra error: %v", err)
	}
	if res.Status != StatusFailed || res.Verdict == nil {
		t.Fatalf("result = %+v, want failed with parsed verdict", res)
	}
	status, reason, err := DeriveScoreStatus(*res.Verdict, task.Contract.TestsPolicy)
	if err != nil {
		t.Fatalf("DeriveScoreStatus: %v", err)
	}
	if status != StatusFailed || !strings.Contains(reason, "functional") || !strings.Contains(reason, "hidden lane failed: 2 cases") {
		t.Fatalf("status=%s reason=%q", status, reason)
	}
}

func TestV2FrozenOriginalAndHiddenPassWithAddedOnlyStillPasses(t *testing.T) {
	task := loadV2Task(t, TestsPolicyAllowAdditions)
	verdict := rawVerdictJSON(StatusPassed, "", IntegrityAddedOnly,
		`{"original": {"status": "passed", "cases": 30, "failed": 0}, "hidden": {"status": "passed", "cases": 5, "failed": 0}}`)
	sb := &fakeSandbox{verifierFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		writeVerdictToOut(t, spec, verdict)
		return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0, Stdout: "positive"}, nil
	}}
	res, err := ContainerScorer{Sandbox: sb}.Score(t.Context(), ScoreRequest{Task: task, Image: "img", Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("positive allow_additions verdict failed: %v", err)
	}
	if res.Status != StatusPassed || res.Verdict == nil || res.Verdict.Integrity.Status != IntegrityAddedOnly {
		t.Fatalf("result = %+v", res)
	}
}
