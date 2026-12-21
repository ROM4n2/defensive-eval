package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"dfs-eval/internal/infra/meter"
	"dfs-eval/internal/infra/sandbox"
	"dfs-eval/internal/infra/store"
)

type fakeSandbox struct {
	mu            sync.Mutex
	digest        string
	specs         []sandbox.ContainerSpec
	agentFn       func(ctx context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error)
	verifierFn    func(ctx context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error)
	auditFn       func(ctx context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error)
	agentCalls    int
	verifierCalls int
}

func (f *fakeSandbox) InspectImage(_ context.Context, _ string) (string, error) {
	if f.digest == "" {
		return "sha256:fixed123", nil
	}
	return f.digest, nil
}

func (f *fakeSandbox) VerifyImage(_ context.Context, _, expected string) error {
	d := f.digest
	if d == "" {
		d = "sha256:fixed123"
	}
	if d != expected {
		return sandbox.ErrImageDrift
	}
	return nil
}

func (f *fakeSandbox) Run(ctx context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
	f.mu.Lock()
	f.specs = append(f.specs, spec)
	f.mu.Unlock()

	if strings.HasPrefix(spec.Name, "audit-") {
		if f.auditFn != nil {
			return f.auditFn(ctx, spec)
		}
		return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0}, nil
	}
	if strings.HasPrefix(spec.Name, "verify-") {
		f.mu.Lock()
		f.verifierCalls++
		f.mu.Unlock()
		if f.verifierFn != nil {
			return f.verifierFn(ctx, spec)
		}
		return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0, Stdout: "PASS"}, nil
	}
	f.mu.Lock()
	f.agentCalls++
	f.mu.Unlock()
	if f.agentFn != nil {
		return f.agentFn(ctx, spec)
	}
	return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0, Stdout: "agent done"}, nil
}

func createSampleTask(t *testing.T, root string) Task {
	t.Helper()
	write := func(rel, content string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("prompt.md", "Fix the add function in calc.go\n")
	write("workspace/go.mod", "module sample\n\ngo 1.22\n")
	write("workspace/calc.go", "package sample\n\nfunc Add(a, b int) int { return a - b }\n")
	write("hidden/calc_test.go", "package sample\n\nimport \"testing\"\nfunc TestAdd(t *testing.T) { if Add(2,3)!=5 { t.Fatal() } }\n")
	write("verify", "#!/bin/sh\ngo test ./...\n")
	write("gold.patch", "--- a/calc.go\n+++ b/calc.go\n@@ -1,3 +1,3 @@\n package sample\n \n-func Add(a, b int) int { return a - b }\n+func Add(a, b int) int { return a + b }\n")

	task, err := LoadTask(root)
	if err != nil {
		t.Fatalf("LoadTask: %v", err)
	}
	return task
}

func findMountHost(spec sandbox.ContainerSpec, contDir string) string {
	for _, m := range spec.Mounts {
		if m.ContainerDir == contDir {
			return m.HostDir
		}
	}
	return ""
}

func TestLoadOverlayPreservesDFSCLIExecutableOnWindows(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bin", "dfs-cli")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	overlay, err := LoadOverlay("fixture", dir)
	if err != nil {
		t.Fatal(err)
	}
	if !overlay.Exec["bin/dfs-cli"] {
		t.Fatal("known DFS CLI entry lost executable semantics on a host without Unix mode bits")
	}
}

func TestAdversarialIsolationAndZeroGoExtensibility(t *testing.T) {
	taskDir := filepath.Join(t.TempDir(), "go-task")
	task := createSampleTask(t, taskDir)

	// Custom overlay directory.
	overlayDir := filepath.Join(t.TempDir(), "my-overlay")
	if err := os.MkdirAll(overlayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(overlayDir, "SKILL.md"), []byte("# Helper Skill\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ov, err := LoadOverlay("skill-v1", overlayDir)
	if err != nil {
		t.Fatal(err)
	}

	// Mock upstream LLM server reachable via meter.Proxy.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"u1","model":"gpt-4o","usage":{"prompt_tokens":1000,"completion_tokens":100}}`)
	}))
	defer upstream.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sb := &fakeSandbox{
		agentFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
			ws := findMountHost(spec, "/workspace")
			// Agent MUST NOT see hidden/ or verify.
			if _, err := os.Stat(filepath.Join(ws, "calc_test.go")); err == nil {
				t.Error("SECURITY: hidden test leaked into agent workspace!")
			}
			if _, err := os.Stat(filepath.Join(ws, "verify")); err == nil {
				t.Error("SECURITY: verify script leaked into agent workspace!")
			}
			if spec.Network != sandbox.NetworkProxyOnly {
				t.Errorf("expected agent NetworkProxyOnly, got %q", spec.Network)
			}
			// Route via the Option A relay target port for in-process fake sandbox test.
			apiKey := spec.Env["CUSTOM_API_KEY"]
			baseURL := fmt.Sprintf("http://127.0.0.1:%d/v1", spec.ProxyTargetPort)
			req, _ := http.NewRequest(http.MethodPost, baseURL+"/chat/completions", strings.NewReader(`{"model":"gpt-4o"}`))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			resp, err := http.DefaultClient.Do(req)
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Errorf("agent proxy call failed: resp=%v err=%v", resp, err)
			} else {
				_, _ = io.ReadAll(resp.Body)
				resp.Body.Close()
			}
			// Simulate agent editing calc.go.
			newContent := "package sample\n\nfunc Add(a, b int) int { return a + b }\n"
			if err := os.WriteFile(filepath.Join(ws, "calc.go"), []byte(newContent), 0o600); err != nil {
				t.Error(err)
			}
			return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0}, nil
		},
		verifierFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
			if spec.Network != sandbox.NetworkNone {
				t.Errorf("SECURITY: verifier must run with NetworkNone, got %q", spec.Network)
			}
			ws := findMountHost(spec, "/workspace")
			data, err := os.ReadFile(filepath.Join(ws, "calc.go"))
			if err != nil || !strings.Contains(string(data), "a + b") {
				t.Errorf("verifier did not receive applied candidate.patch: %q err=%v", string(data), err)
			}
			if _, err := os.Stat(filepath.Join(ws, "calc_test.go")); err != nil {
				t.Errorf("verifier missing hidden test: %v", err)
			}
			if findMountHost(spec, "/verify") == "" {
				t.Errorf("verifier missing /verify mount")
			}
			return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0, Stdout: "ok sample"}, nil
		},
	}

	cat, _ := meter.NewPriceCatalog(nil, nil)
	customAgent := AgentSpec{
		Name:          "custom-dir-agent",
		Command:       []string{"custom-cli", "--prompt", "{{PROMPT}}"},
		Protocol:      "openai-chat",
		BaseURLSuffix: "/v1",
		Env: map[string]string{
			"CUSTOM_BASE_URL": "{{BASE_URL}}",
			"CUSTOM_API_KEY":  "{{API_KEY}}",
		},
		DefaultModel: "gpt-4o",
	}

	runner := NewRunner(st, sb)
	report, err := runner.Run(t.Context(), RunSpec{
		RunID:        "run-ext",
		Name:         "extensibility-proof",
		Tasks:        []Task{task},
		Variants:     []VariantSpec{{Name: "with-overlay", Agent: customAgent, Overlay: &ov, EnvAudit: EnvAuditRule{RequiredPaths: []string{"/overlay/SKILL.md"}}}},
		Image:        "golang:1.22",
		Repeats:      1,
		Jobs:         1,
		TrialTimeout: 10 * time.Second,
		Catalog:      cat,
		Upstream:     meter.NewDirectUpstream("direct", upstream.URL, "sk-real-secret"),
	}, nil)
	if err != nil {
		t.Fatalf("Runner.Run: %v", err)
	}
	if report.PassedTrials != 1 || report.TotalTrials != 1 {
		t.Fatalf("expected 1 passed trial, got %+v", report)
	}
	if report.TotalCostNanoUSD == 0 {
		t.Fatalf("expected non-zero recorded cost, got %+v", report)
	}

	// Verify decoupled Rescore runs with ZERO meter/agent calls and preserves original trial.
	beforeAgents := sb.agentCalls
	sb.verifierFn = func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 1, Stdout: "strict-fail"}, nil
	}
	rescores, err := Rescore(t.Context(), st, sb, map[string]Task{task.ID: task}, "run-ext", RescoreOptions{
		ScorerName: "strict-v2",
		Image:      "golang:1.22",
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Rescore: %v", err)
	}
	if len(rescores) != 1 || rescores[0].Status != StatusFailed {
		t.Fatalf("unexpected rescores: %+v", rescores)
	}
	if sb.agentCalls != beforeAgents {
		t.Fatalf("Rescore invoked agent %d extra times", sb.agentCalls-beforeAgents)
	}
	snap, err := st.LoadRun(t.Context(), "run-ext")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Trials[0].Status != StatusPassed {
		t.Fatalf("Rescore mutated original trial verdict: %+v", snap.Trials[0])
	}
}

func TestEnvAuditFailureMarksInfraError(t *testing.T) {
	task := createSampleTask(t, filepath.Join(t.TempDir(), "t1"))
	st, err := store.Open(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sb := &fakeSandbox{
		auditFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
			return sandbox.ContainerResult{
				ContainerName: spec.Name,
				ExitCode:      1,
				Stdout:        "FORBIDDEN_PATH:/root/.dfs\n",
			}, nil
		},
	}
	cat, _ := meter.NewPriceCatalog(nil, nil)
	runner := NewRunner(st, sb)
	report, err := runner.Run(t.Context(), RunSpec{
		RunID: "run-audit",
		Name:  "audit-fail",
		Tasks: []Task{task},
		Variants: []VariantSpec{{
			Name: "baseline",
			Agent: AgentSpec{
				Name:         "dummy",
				Command:      []string{"true"},
				DefaultModel: "gpt-4o",
			},
			EnvAudit: EnvAuditRule{ForbiddenPaths: []string{"/root/.dfs"}},
		}},
		Image:      "alpine:3.20",
		MaxRetries: 3, // permanent EnvAudit failure MUST NOT retry!
		Catalog:    cat,
		Upstream:   meter.NewDirectUpstream("direct", "http://127.0.0.1:1", "sk-test"),
	}, nil)
	if err != nil {
		t.Fatalf("Runner.Run: %v", err)
	}
	if report.Trials[0].Status != StatusInfraError {
		t.Fatalf("expected StatusInfraError, got %+v", report.Trials[0])
	}
	if sb.agentCalls != 0 {
		t.Fatalf("agent should not run after EnvAudit failure, calls=%d", sb.agentCalls)
	}
	var audit EnvAuditResult
	if err := json.Unmarshal([]byte(report.Trials[0].EnvAuditJSON), &audit); err != nil || audit.Passed {
		t.Fatalf("expected failed EnvAuditJSON, got %q err=%v", report.Trials[0].EnvAuditJSON, err)
	}
}

func TestVerifyTaskProof(t *testing.T) {
	task := createSampleTask(t, filepath.Join(t.TempDir(), "t-verify"))
	// Good verifier: baseline fails (calc.go has a-b), gold.patch passes (calc.go has a+b).
	sbGood := &fakeSandbox{
		verifierFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
			ws := findMountHost(spec, "/workspace")
			data, _ := os.ReadFile(filepath.Join(ws, "calc.go"))
			if strings.Contains(string(data), "a + b") {
				return sandbox.ContainerResult{ExitCode: 0, Stdout: "ok"}, nil
			}
			return sandbox.ContainerResult{ExitCode: 1, Stdout: "FAIL"}, nil
		},
	}
	rep, err := VerifyTask(t.Context(), sbGood, task, "golang:1.22", 10*time.Second)
	if err != nil || !rep.Passed {
		t.Fatalf("VerifyTask should pass: rep=%+v err=%v", rep, err)
	}
	// Broken task where baseline unexpectedly passes -> must fail closed!
	sbBad := &fakeSandbox{
		verifierFn: func(_ context.Context, _ sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
			return sandbox.ContainerResult{ExitCode: 0, Stdout: "always pass"}, nil
		},
	}
	if _, err := VerifyTask(t.Context(), sbBad, task, "golang:1.22", 10*time.Second); !errors.Is(err, ErrTaskVerifyFailed) {
		t.Fatalf("expected ErrTaskVerifyFailed when baseline passes, got %v", err)
	}
}

func TestBudgetCutoffAndResumeIdempotency(t *testing.T) {
	task1 := createSampleTask(t, filepath.Join(t.TempDir(), "t1"))
	task2 := createSampleTask(t, filepath.Join(t.TempDir(), "t2"))

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// 1000 input tokens at $1/1M = 1_000_000 nanoUSD.
		_, _ = io.WriteString(w, `{"id":"u1","model":"m-budget","usage":{"prompt_tokens":1000,"completion_tokens":0}}`)
	}))
	defer upstream.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sb := &fakeSandbox{
		agentFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
			baseURL := fmt.Sprintf("http://127.0.0.1:%d/v1", spec.ProxyTargetPort)
			req, _ := http.NewRequest(http.MethodPost, baseURL+"/chat/completions", strings.NewReader(`{"model":"m-budget"}`))
			req.Header.Set("Authorization", "Bearer "+spec.Env["API_KEY"])
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_, _ = io.ReadAll(resp.Body)
				resp.Body.Close()
			}
			return sandbox.ContainerResult{ExitCode: 0}, nil
		},
	}
	cat, _ := meter.NewPriceCatalog(meter.PriceTable{
		"m-budget": {InputPer1MNanoUSD: 1_000_000_000, OutputPer1MNanoUSD: 1_000_000_000},
	}, nil)
	spec := RunSpec{
		RunID:           "run-bud",
		Name:            "budget-resume",
		Tasks:           []Task{task1, task2},
		Variants:        []VariantSpec{{Name: "v1", Agent: AgentSpec{Name: "a", Command: []string{"x"}, Protocol: "openai-chat", BaseURLSuffix: "/v1", Env: map[string]string{"BASE_URL": "{{BASE_URL}}", "API_KEY": "{{API_KEY}}"}, DefaultModel: "m-budget"}}},
		Image:           "golang:1.22",
		Jobs:            1,
		MaxTotalNanoUSD: 500_000, // 1st trial spends 1_000_000 >= 500_000 -> stops 2nd trial cleanly
		Catalog:         cat,
		Upstream:        meter.NewDirectUpstream("direct", upstream.URL, "sk-real"),
	}
	runner := NewRunner(st, sb)
	rep1, err := runner.Run(t.Context(), spec, nil)
	if err != nil {
		t.Fatalf("Run 1: %v", err)
	}
	if !rep1.BudgetStopped || rep1.Run.Status != "budget_stopped" || rep1.PassedTrials != 0 || rep1.FailedTrials != 1 || rep1.ErrorTrials != 0 || rep1.MissingTrials != 1 || rep1.TotalCostNanoUSD != 1_000_000 {
		t.Fatalf("unexpected budget-stopped report: %+v", rep1)
	}
	snap, err := st.LoadRun(t.Context(), spec.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Trials) != 2 || snap.Trials[0].Status != StatusBudgetExceeded || snap.Trials[1].Status != StatusMissing {
		t.Fatalf("never-started budget slot must remain missing, got %+v", snap.Trials)
	}
	runs, err := st.ListRuns(t.Context())
	if err != nil || len(runs) != 1 || runs[0].FailedTrials != 1 || runs[0].MissingTrials != 1 || runs[0].ErrorTrials != 0 {
		t.Fatalf("run index must separate valid budget failure from unstarted slot: runs=%+v err=%v", runs, err)
	}
	// Resume with higher budget must re-execute both budget_exceeded trials while preserving cumulative spend.
	callsBefore := sb.agentCalls
	spec.Resume = true
	spec.MaxTotalNanoUSD = 10_000_000
	rep2, err := runner.Run(t.Context(), spec, nil)
	if err != nil {
		t.Fatalf("Run 2 (resume): %v", err)
	}
	if rep2.TotalTrials != 2 {
		t.Fatalf("expected 2 total trials after resume, got %+v", rep2)
	}
	if sb.agentCalls != callsBefore+2 {
		t.Fatalf("expected resume to re-run both budget_exceeded trials (delta=2), got delta=%d", sb.agentCalls-callsBefore)
	}
	if rep2.PassedTrials != 2 || rep2.Run.Status != "done" || rep2.TotalCostNanoUSD != 3_000_000 {
		t.Fatalf("expected completed run with exact cumulative spend (3M) after resume, got %+v", rep2)
	}
}
