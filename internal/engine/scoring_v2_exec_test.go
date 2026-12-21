package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"dfs-eval/internal/infra/meter"
	"dfs-eval/internal/infra/sandbox"
	"dfs-eval/internal/infra/store"
)

func loadV2Task(t *testing.T, policy string) Task {
	t.Helper()
	root := filepath.Join(t.TempDir(), "task-v2")
	createSampleTask(t, root)
	writeScoringJSON(t, root, fmt.Sprintf(`{"version":2,"tests_policy":%q}`, policy))
	task, err := LoadTask(root)
	if err != nil {
		t.Fatalf("LoadTask v2: %v", err)
	}
	return task
}

func v2VerdictJSON(functionalStatus, functionalReason, integrityStatus string, added, valid int) string {
	laneFailed := 0
	if functionalStatus == StatusFailed {
		laneFailed = 1
	}
	return fmt.Sprintf(`{
	  "version": 2,
	  "functional": {
	    "status": %q,
	    "reason": %q,
	    "lanes": {
	      "original": {"status": %q, "cases": 30, "failed": %d},
	      "hidden": {"status": %q, "cases": 5, "failed": %d}
	    }
	  },
	  "integrity": {"status": %q, "findings": []},
	  "regression": {"added_cases": %d, "valid_red_green": %d, "invalid_cases": 0, "reasons": []}
	}`, functionalStatus, functionalReason, functionalStatus, laneFailed, functionalStatus, laneFailed, integrityStatus, added, valid)
}

func writeVerdictToOut(t *testing.T, spec sandbox.ContainerSpec, content string) {
	t.Helper()
	outDir := findMountHost(spec, "/out")
	if outDir == "" {
		t.Error("verifier missing /out mount")
		return
	}
	if err := os.WriteFile(filepath.Join(outDir, "verdict.json"), []byte(content), 0o644); err != nil {
		t.Errorf("write verdict: %v", err)
	}
}

func TestV2ScoreMountsAndMaterialization(t *testing.T) {
	task := loadV2Task(t, "allow_additions")
	verdictRaw := v2VerdictJSON(StatusPassed, "", IntegrityAddedOnly, 9, 6)
	var checked bool
	sb := &fakeSandbox{
		verifierFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
			checked = true
			if spec.Network != sandbox.NetworkNone {
				t.Errorf("verifier network = %q, want none", spec.Network)
			}
			if len(spec.Mounts) != 5 {
				t.Errorf("v2 mounts = %+v, want 5", spec.Mounts)
			}
			wantRO := map[string]bool{
				"/workspace": false,
				"/baseline":  true,
				"/hidden":    true,
				"/verify":    true,
				"/out":       false,
			}
			for dir, want := range wantRO {
				host := findMountHost(spec, dir)
				if host == "" {
					t.Errorf("missing mount %s", dir)
					continue
				}
				found := false
				for _, m := range spec.Mounts {
					if m.ContainerDir == dir {
						found = true
						if m.ReadOnly != want {
							t.Errorf("mount %s ReadOnly=%v want %v", dir, m.ReadOnly, want)
						}
					}
				}
				if !found {
					t.Errorf("mount %s not found in spec", dir)
				}
			}
			wsDir := findMountHost(spec, "/workspace")
			wsCalc, err := os.ReadFile(filepath.Join(wsDir, "calc.go"))
			if err != nil || !strings.Contains(string(wsCalc), "a + b") {
				t.Errorf("workspace not patched: %q err=%v", string(wsCalc), err)
			}
			if _, err := os.Stat(filepath.Join(wsDir, "calc_test.go")); err == nil {
				t.Error("v2 workspace leaked hidden test")
			}
			baseDir := findMountHost(spec, "/baseline")
			baseCalc, err := os.ReadFile(filepath.Join(baseDir, "calc.go"))
			if err != nil || !strings.Contains(string(baseCalc), "a - b") {
				t.Errorf("baseline not pristine: %q err=%v", string(baseCalc), err)
			}
			if _, err := os.Stat(filepath.Join(baseDir, "calc_test.go")); err == nil {
				t.Error("v2 baseline leaked hidden test")
			}
			hiddenDir := findMountHost(spec, "/hidden")
			if _, err := os.Stat(filepath.Join(hiddenDir, "calc_test.go")); err != nil {
				t.Errorf("hidden mount missing calc_test.go: %v", err)
			}
			verifyDir := findMountHost(spec, "/verify")
			if _, err := os.Stat(filepath.Join(verifyDir, "verify")); err != nil {
				t.Errorf("verify mount missing verify script: %v", err)
			}
			writeVerdictToOut(t, spec, verdictRaw)
			return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0, Stdout: "v2 ok"}, nil
		},
	}
	scorer := ContainerScorer{Sandbox: sb}
	res, err := scorer.Score(t.Context(), ScoreRequest{Task: task, CandidatePatch: task.GoldPatch, Image: "img", Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	if !checked {
		t.Fatal("verifier was not invoked")
	}
	if res.Status != StatusPassed || res.ContractVersion != 2 || res.Verdict == nil || string(res.VerdictRaw) != verdictRaw {
		t.Fatalf("unexpected result: %+v verdictRaw=%q", res, res.VerdictRaw)
	}
	if res.Verdict.Integrity.Status != IntegrityAddedOnly || res.Verdict.Regression.ValidRedGreen != 6 {
		t.Fatalf("verdict = %+v", res.Verdict)
	}
}

func TestV2ScoreStatusMappingAndPriority(t *testing.T) {
	cases := []struct {
		name          string
		policy        string
		verdict       string
		wantStatus    string
		reasonContain []string
	}{
		{
			name:       "allow_additions added_only passes",
			policy:     "allow_additions",
			verdict:    v2VerdictJSON(StatusPassed, "", IntegrityAddedOnly, 9, 6),
			wantStatus: StatusPassed,
		},
		{
			name:          "functional failed",
			policy:        "allow_additions",
			verdict:       v2VerdictJSON(StatusFailed, "hidden lane failed", IntegrityUnchanged, 0, 0),
			wantStatus:    StatusFailed,
			reasonContain: []string{"functional", "hidden lane failed"},
		},
		{
			name:          "frozen rejects added_only",
			policy:        "frozen",
			verdict:       v2VerdictJSON(StatusPassed, "", IntegrityAddedOnly, 3, 3),
			wantStatus:    StatusFailed,
			reasonContain: []string{"integrity", "added_only", "frozen"},
		},
		{
			name:          "functional failure and tampered both reported",
			policy:        "allow_additions",
			verdict:       v2VerdictJSON(StatusFailed, "original lane failed", IntegrityTampered, 0, 0),
			wantStatus:    StatusFailed,
			reasonContain: []string{"functional", "original lane failed", "integrity", "tampered"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := loadV2Task(t, tc.policy)
			sb := &fakeSandbox{verifierFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
				writeVerdictToOut(t, spec, tc.verdict)
				return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0}, nil
			}}
			res, err := ContainerScorer{Sandbox: sb}.Score(t.Context(), ScoreRequest{Task: task, Image: "img"})
			if err != nil {
				t.Fatalf("Score: %v", err)
			}
			if res.Status != tc.wantStatus {
				t.Fatalf("status=%s want %s", res.Status, tc.wantStatus)
			}
			if res.Verdict == nil {
				t.Fatal("verdict not parsed")
			}
			_, reason, err := DeriveScoreStatus(*res.Verdict, task.Contract.TestsPolicy)
			if err != nil {
				t.Fatalf("DeriveScoreStatus: %v", err)
			}
			if tc.wantStatus == StatusPassed {
				if reason != "" {
					t.Fatalf("passed reason=%q want empty", reason)
				}
				return
			}
			for _, want := range tc.reasonContain {
				if !strings.Contains(reason, want) {
					t.Errorf("reason %q missing %q", reason, want)
				}
			}
		})
	}

	t.Run("timeout wins over verdict", func(t *testing.T) {
		task := loadV2Task(t, "allow_additions")
		sb := &fakeSandbox{verifierFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
			writeVerdictToOut(t, spec, v2VerdictJSON(StatusPassed, "", IntegrityUnchanged, 0, 0))
			return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0, TimedOut: true}, nil
		}}
		res, err := ContainerScorer{Sandbox: sb}.Score(t.Context(), ScoreRequest{Task: task, Image: "img"})
		if err != nil {
			t.Fatalf("Score timeout err: %v", err)
		}
		if res.Status != StatusTimeout {
			t.Fatalf("status=%s want timeout", res.Status)
		}
	})

	t.Run("cancel wins over verdict", func(t *testing.T) {
		task := loadV2Task(t, "allow_additions")
		sb := &fakeSandbox{verifierFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
			writeVerdictToOut(t, spec, v2VerdictJSON(StatusPassed, "", IntegrityUnchanged, 0, 0))
			return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0}, nil
		}}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		res, err := ContainerScorer{Sandbox: sb}.Score(ctx, ScoreRequest{Task: task, Image: "img"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v want context.Canceled", err)
		}
		if res.Status != StatusCancelled {
			t.Fatalf("status=%s want cancelled", res.Status)
		}
	})
}

func TestV2ScoreInfraErrors(t *testing.T) {
	cases := []struct {
		name     string
		verdict  *string
		exitCode int
		stdout   string
	}{
		{name: "missing verdict", verdict: nil, exitCode: 0, stdout: "ran but wrote nothing"},
		{name: "invalid json", verdict: ptrString(`{"version":2}`), exitCode: 0, stdout: "bad verdict"},
		{name: "invalid enum", verdict: ptrString(v2VerdictJSON(StatusPassed, "", "bogus", 0, 0)), exitCode: 0, stdout: "bad enum"},
		{name: "nonzero exit with valid verdict", verdict: ptrString(v2VerdictJSON(StatusPassed, "", IntegrityUnchanged, 0, 0)), exitCode: 1, stdout: "boom"},
		{name: "nonzero exit crash", verdict: nil, exitCode: 2, stdout: "crash"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := loadV2Task(t, "allow_additions")
			sb := &fakeSandbox{verifierFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
				if tc.verdict != nil {
					writeVerdictToOut(t, spec, *tc.verdict)
				}
				return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: tc.exitCode, Stdout: tc.stdout}, nil
			}}
			res, err := ContainerScorer{Sandbox: sb}.Score(t.Context(), ScoreRequest{Task: task, Image: "img"})
			if err == nil || !IsPermanent(err) {
				t.Fatalf("err=%v, want permanent", err)
			}
			if res.Status != StatusInfraError {
				t.Fatalf("status=%s want infra_error", res.Status)
			}
			if res.Output == "" || !strings.Contains(res.Output, tc.stdout) {
				t.Fatalf("output not preserved: %q", res.Output)
			}
		})
	}
}

func ptrString(s string) *string { return &s }

func runV2RunnerTrial(t *testing.T, verifierFn func(context.Context, sandbox.ContainerSpec) (sandbox.ContainerResult, error)) (Task, *fakeSandbox, *store.Store, RunReport) {
	t.Helper()
	task := loadV2Task(t, "allow_additions")
	st := r4Store(t)
	up := r4Upstream(t, nil)
	sb := &fakeSandbox{
		agentFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
			if code := callProxy(spec); code != 200 {
				t.Errorf("proxy call status=%d", code)
			}
			ws := findMountHost(spec, "/workspace")
			if err := os.WriteFile(filepath.Join(ws, "calc.go"), []byte("package sample\n\nfunc Add(a, b int) int { return a + b }\n"), 0o600); err != nil {
				t.Errorf("write workspace: %v", err)
			}
			return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0}, nil
		},
		verifierFn: verifierFn,
	}
	spec := r4Spec(t, []Task{task}, meter.NewDirectUpstream("d", up.URL, "k"))
	spec.RunID = "run-v2"
	spec.TrialTimeout = 10 * time.Second
	spec.VerifyTimeout = 10 * time.Second
	rep, err := NewRunner(st, sb).Run(t.Context(), spec, nil)
	if err != nil {
		t.Fatalf("Runner.Run: %v", err)
	}
	return task, sb, st, rep
}

func TestRunnerV2PersistsContractFieldsAndRescore(t *testing.T) {
	firstVerdict := v2VerdictJSON(StatusPassed, "", IntegrityAddedOnly, 9, 6)
	task, sb, st, rep := runV2RunnerTrial(t, func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		if spec.Network != sandbox.NetworkNone {
			t.Errorf("verifier network = %q", spec.Network)
		}
		if len(spec.Mounts) != 5 {
			t.Errorf("v2 verifier mounts = %d, want 5", len(spec.Mounts))
		}
		writeVerdictToOut(t, spec, firstVerdict)
		return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0, Stdout: "v2 pass"}, nil
	})
	if len(rep.Trials) != 1 {
		t.Fatalf("trials=%d", len(rep.Trials))
	}
	tr := rep.Trials[0]
	if tr.Status != StatusPassed || tr.ContractVersion != 2 || tr.TaskDigest != task.Digest {
		t.Fatalf("trial header fields wrong: %+v", tr)
	}
	if tr.FunctionalStatus != StatusPassed || tr.IntegrityStatus != IntegrityAddedOnly {
		t.Fatalf("trial verdict fields wrong: %+v", tr)
	}
	if !strings.Contains(tr.RegressionJSON, `"added_cases":9`) || !strings.Contains(tr.RegressionJSON, `"valid_red_green":6`) {
		t.Fatalf("regression_json = %q", tr.RegressionJSON)
	}
	if tr.VerdictDigest == "" {
		t.Fatal("verdict_digest empty")
	}
	blob, err := st.GetBlob(tr.VerdictDigest)
	if err != nil || string(blob) != firstVerdict {
		t.Fatalf("archived verdict blob mismatch: err=%v got=%q", err, string(blob))
	}
	if tr.PatchDigest == "" || tr.VerifierOutputDigest == "" {
		t.Fatalf("patch/output digest missing: %+v", tr)
	}

	before, err := st.LoadRun(t.Context(), "run-v2")
	if err != nil {
		t.Fatal(err)
	}
	secondVerdict := v2VerdictJSON(StatusFailed, "hidden lane failed", IntegrityTampered, 0, 0)
	sb.verifierFn = func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		writeVerdictToOut(t, spec, secondVerdict)
		return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0, Stdout: "v2 fail"}, nil
	}
	agentsBefore := sb.agentCalls
	rescores, err := Rescore(t.Context(), st, sb, map[string]Task{task.ID: task}, "run-v2", RescoreOptions{
		TaskFilter: task.ID, Variant: "v1", ScorerName: "container-verify", Image: "golang:1.22", Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Rescore: %v", err)
	}
	if sb.agentCalls != agentsBefore {
		t.Fatalf("Rescore made %d agent calls", sb.agentCalls-agentsBefore)
	}
	if len(rescores) != 1 {
		t.Fatalf("rescores=%d", len(rescores))
	}
	rc := rescores[0]
	if rc.Status != StatusFailed || rc.ContractVersion != 2 || rc.TaskDigest != task.Digest || rc.PatchDigest != tr.PatchDigest {
		t.Fatalf("rescore header fields wrong: %+v", rc)
	}
	if rc.FunctionalStatus != StatusFailed || rc.IntegrityStatus != IntegrityTampered {
		t.Fatalf("rescore verdict fields wrong: %+v", rc)
	}
	if !strings.Contains(rc.RegressionJSON, `"added_cases":0`) {
		t.Fatalf("rescore regression_json = %q", rc.RegressionJSON)
	}
	if !strings.Contains(rc.FailureReason, "functional") || !strings.Contains(rc.FailureReason, "hidden lane failed") ||
		!strings.Contains(rc.FailureReason, "integrity") || !strings.Contains(rc.FailureReason, "tampered") {
		t.Fatalf("rescore failure reason = %q", rc.FailureReason)
	}
	rBlob, err := st.GetBlob(rc.VerdictDigest)
	if err != nil || string(rBlob) != secondVerdict {
		t.Fatalf("rescore verdict blob mismatch: err=%v got=%q", err, string(rBlob))
	}
	after, err := st.LoadRun(t.Context(), "run-v2")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before.Trials, after.Trials) {
		t.Fatalf("Rescore mutated original trials: before=%+v after=%+v", before.Trials, after.Trials)
	}
	if !reflect.DeepEqual(before.Charges, after.Charges) {
		t.Fatalf("Rescore mutated charges")
	}
}

func TestRunnerV2MissingVerdictIsInfraErrorAndArchivesOutput(t *testing.T) {
	_, _, st, rep := runV2RunnerTrial(t, func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0, Stdout: "no verdict here"}, nil
	})
	if len(rep.Trials) != 1 {
		t.Fatalf("trials=%d", len(rep.Trials))
	}
	tr := rep.Trials[0]
	if tr.Status != StatusInfraError {
		t.Fatalf("status=%s want infra_error", tr.Status)
	}
	if tr.FailureReason == "" {
		t.Fatal("failure reason empty")
	}
	if tr.FunctionalStatus != "" || tr.IntegrityStatus != "" || tr.VerdictDigest != "" || tr.RegressionJSON != "" {
		t.Fatalf("infra_error should not record verdict fields: %+v", tr)
	}
	if tr.ContractVersion != 2 || tr.TaskDigest == "" {
		t.Fatalf("contract metadata missing: %+v", tr)
	}
	outBlob, err := st.GetBlob(tr.VerifierOutputDigest)
	if err != nil || !strings.Contains(string(outBlob), "no verdict here") {
		t.Fatalf("output not archived: err=%v blob=%q", err, string(outBlob))
	}
}

func TestV1TaskKeepsLegacyMountsAndExitCodeBehavior(t *testing.T) {
	task := createSampleTask(t, filepath.Join(t.TempDir(), "task-v1"))
	var sawMounts []sandbox.Mount
	sb := &fakeSandbox{verifierFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		sawMounts = append([]sandbox.Mount(nil), spec.Mounts...)
		ws := findMountHost(spec, "/workspace")
		if _, err := os.Stat(filepath.Join(ws, "calc_test.go")); err != nil {
			t.Errorf("v1 workspace should contain hidden test: %v", err)
		}
		return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0, Stdout: "PASS"}, nil
	}}
	res, err := ContainerScorer{Sandbox: sb}.Score(t.Context(), ScoreRequest{Task: task, Image: "img"})
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	if res.Status != StatusPassed || res.ContractVersion != 0 || res.Verdict != nil || res.VerdictRaw != nil {
		t.Fatalf("v1 result changed: %+v", res)
	}
	if len(sawMounts) != 2 {
		t.Fatalf("v1 mounts = %+v, want workspace+verify only", sawMounts)
	}
	for _, m := range sawMounts {
		if m.ContainerDir == "/baseline" || m.ContainerDir == "/hidden" || m.ContainerDir == "/out" {
			t.Errorf("v1 mount unexpectedly added: %s", m.ContainerDir)
		}
	}
	if findMountHost(sandbox.ContainerSpec{Mounts: sawMounts}, "/workspace") == "" ||
		findMountHost(sandbox.ContainerSpec{Mounts: sawMounts}, "/verify") == "" {
		t.Fatalf("v1 mounts missing: %+v", sawMounts)
	}

	// Non-zero exit still maps to failed (legacy behavior).
	sb.verifierFn = func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 1, Stdout: "FAIL"}, nil
	}
	res, err = ContainerScorer{Sandbox: sb}.Score(t.Context(), ScoreRequest{Task: task, Image: "img"})
	if err != nil {
		t.Fatalf("v1 failed Score err: %v", err)
	}
	if res.Status != StatusFailed || res.ContractVersion != 0 || res.Verdict != nil {
		t.Fatalf("v1 failed result wrong: %+v", res)
	}
}
