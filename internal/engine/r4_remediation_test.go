package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"dfs-eval/internal/infra/meter"
	"dfs-eval/internal/infra/sandbox"
	"dfs-eval/internal/infra/store"
)

// ---------- shared harness ----------

func r4Store(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// r4Upstream answers every chat call with 1000 prompt tokens => 1_000_000 nanoUSD at $1/1M.
func r4Upstream(t *testing.T, hits *atomic.Int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"u1","model":"m-budget","usage":{"prompt_tokens":1000,"completion_tokens":0}}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func r4Catalog(t *testing.T) *meter.PriceCatalog {
	t.Helper()
	cat, err := meter.NewPriceCatalog(meter.PriceTable{"m-budget": {InputPer1MNanoUSD: 1_000_000_000, OutputPer1MNanoUSD: 1_000_000_000}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return cat
}

func r4Agent() AgentSpec {
	return AgentSpec{
		Name: "a", Command: []string{"x"}, Protocol: "openai-chat", BaseURLSuffix: "/v1",
		Env:          map[string]string{"BASE_URL": "{{BASE_URL}}", "API_KEY": "{{API_KEY}}"},
		DefaultModel: "m-budget",
	}
}

// callProxy plays the relay: the container would dial dfs-proxy:18080, the relay forwards to ProxyTargetPort.
func callProxy(spec sandbox.ContainerSpec) int {
	req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", spec.ProxyTargetPort), strings.NewReader(`{"model":"m-budget"}`))
	req.Header.Set("Authorization", "Bearer "+spec.Env["API_KEY"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return -1
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func r4Tasks(t *testing.T, n int) []Task {
	t.Helper()
	var out []Task
	for i := 1; i <= n; i++ {
		out = append(out, createSampleTask(t, filepath.Join(t.TempDir(), fmt.Sprintf("t%d", i))))
	}
	return out
}

func r4Spec(t *testing.T, tasks []Task, up meter.UpstreamProvider) RunSpec {
	return RunSpec{
		RunID: "run-r4", Name: "r4", Tasks: tasks, Image: "golang:1.22", Jobs: 1,
		Variants: []VariantSpec{{Name: "v1", Agent: r4Agent()}},
		Catalog:  r4Catalog(t), Upstream: up,
	}
}

// ---------- Option A wiring ----------

func TestAgentContainerUsesRelayAliasAndProxyTarget(t *testing.T) {
	up := r4Upstream(t, nil)
	st := r4Store(t)
	agent := r4Agent()
	agent.ConfigFiles = []ConfigFileSpec{{ContainerPath: "/etc/x/cfg.json", Template: `{"k":"{{API_KEY}}"}`}}
	var gotSpec sandbox.ContainerSpec
	var cfgPerm os.FileMode
	sb := &fakeSandbox{agentFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		gotSpec = spec
		if h := findMountHost(spec, "/etc/x/cfg.json"); h != "" {
			if fi, err := os.Stat(h); err == nil {
				cfgPerm = fi.Mode().Perm()
			}
		}
		return sandbox.ContainerResult{ContainerName: spec.Name}, nil
	}}
	spec := r4Spec(t, r4Tasks(t, 1), meter.NewDirectUpstream("d", up.URL, "k"))
	spec.Variants[0].Agent = agent
	spec.GatewayHost = "gw.internal"
	if _, err := NewRunner(st, sb).Run(t.Context(), spec, nil); err != nil {
		t.Fatal(err)
	}
	if gotSpec.Env["BASE_URL"] != "http://"+sandbox.ProxyRelayAlias+":18080/v1" {
		t.Fatalf("BASE_URL = %q, want relay alias URL", gotSpec.Env["BASE_URL"])
	}
	if gotSpec.ProxyTargetHost != "gw.internal" || gotSpec.ProxyTargetPort <= 0 || gotSpec.Network != sandbox.NetworkProxyOnly {
		t.Fatalf("proxy wiring wrong: host=%q port=%d net=%q", gotSpec.ProxyTargetHost, gotSpec.ProxyTargetPort, gotSpec.Network)
	}
	if runtime.GOOS != "windows" && cfgPerm != 0o644 {
		t.Fatalf("config file mount mode = %v, want 0644", cfgPerm)
	}
}

// ---------- live budget ----------

func hammer(ctx context.Context, spec sandbox.ContainerSpec, calls *atomic.Int64) (sandbox.ContainerResult, error) {
	for i := 0; i < 30; i++ {
		if ctx.Err() != nil {
			return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: -1}, ctx.Err()
		}
		calls.Add(1)
		if callProxy(spec) != http.StatusOK {
			break
		}
	}
	if ctx.Err() != nil {
		return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: -1}, ctx.Err()
	}
	return sandbox.ContainerResult{ContainerName: spec.Name}, nil
}

func TestLiveBudgetCutsOffSingleTrialWithOnlyRunCap(t *testing.T) {
	up := r4Upstream(t, nil)
	var calls atomic.Int64
	sb := &fakeSandbox{agentFn: func(ctx context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		return hammer(ctx, spec, &calls)
	}}
	spec := r4Spec(t, r4Tasks(t, 1), meter.NewDirectUpstream("d", up.URL, "k"))
	spec.MaxTotalNanoUSD = 2_500_000 // only a run-wide cap, no per-trial cap
	rep, err := NewRunner(r4Store(t), sb).Run(t.Context(), spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.TotalCostNanoUSD < spec.MaxTotalNanoUSD || rep.TotalCostNanoUSD > 2*spec.MaxTotalNanoUSD {
		t.Fatalf("spend %d outside [cap, 2*cap] = [%d, %d]; agent calls=%d", rep.TotalCostNanoUSD, spec.MaxTotalNanoUSD, 2*spec.MaxTotalNanoUSD, calls.Load())
	}
	if calls.Load() >= 30 {
		t.Fatalf("agent was never cut off (%d calls)", calls.Load())
	}
	if rep.Trials[0].Status != StatusBudgetExceeded || !rep.BudgetStopped || rep.Run.Status != "budget_stopped" {
		t.Fatalf("status=%q budgetStopped=%v run=%q", rep.Trials[0].Status, rep.BudgetStopped, rep.Run.Status)
	}
}

func TestLiveBudgetSharedAcrossConcurrentTrials(t *testing.T) {
	up := r4Upstream(t, nil)
	var calls atomic.Int64
	sb := &fakeSandbox{agentFn: func(ctx context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		return hammer(ctx, spec, &calls)
	}}
	spec := r4Spec(t, r4Tasks(t, 3), meter.NewDirectUpstream("d", up.URL, "k"))
	spec.Jobs = 3
	spec.MaxTotalNanoUSD = 2_500_000
	rep, err := NewRunner(r4Store(t), sb).Run(t.Context(), spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.TotalCostNanoUSD < spec.MaxTotalNanoUSD || rep.TotalCostNanoUSD > 2*spec.MaxTotalNanoUSD {
		t.Fatalf("shared spend %d outside [%d, %d]", rep.TotalCostNanoUSD, spec.MaxTotalNanoUSD, 2*spec.MaxTotalNanoUSD)
	}
	if !rep.BudgetStopped || rep.Run.Status != "budget_stopped" {
		t.Fatalf("expected budget_stopped, got %q (%v)", rep.Run.Status, rep.BudgetStopped)
	}
}

// ---------- resumability ----------

func TestResumeReexecutesBudgetExceededAndCancelledCells(t *testing.T) {
	up := r4Upstream(t, nil)
	st := r4Store(t)
	var agentRuns atomic.Int64
	sb := &fakeSandbox{agentFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		agentRuns.Add(1)
		callProxy(spec)
		return sandbox.ContainerResult{ContainerName: spec.Name}, nil
	}}
	spec := r4Spec(t, r4Tasks(t, 2), meter.NewDirectUpstream("d", up.URL, "k"))
	spec.MaxTotalNanoUSD = 1_500_000 // trial 1 passes (1M < 1.5M), trial 2 hits cap (2M >= 1.5M)
	runner := NewRunner(st, sb)

	rep1, err := runner.Run(t.Context(), spec, nil)
	if err != nil || rep1.Run.Status != "budget_stopped" || rep1.PassedTrials != 1 || rep1.TotalCostNanoUSD != 2_000_000 {
		t.Fatalf("run1: status=%q passed=%d cost=%d err=%v", rep1.Run.Status, rep1.PassedTrials, rep1.TotalCostNanoUSD, err)
	}
	// Resume with a raised budget: only the budget_exceeded cell is genuinely re-executed, preserving prior charges.
	before := agentRuns.Load()
	spec.Resume, spec.MaxTotalNanoUSD = true, 10_000_000
	rep2, err := runner.Run(t.Context(), spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if d := agentRuns.Load() - before; d != 1 {
		t.Fatalf("resume re-executed %d cells, want exactly 1 (the budget_exceeded one)", d)
	}
	if rep2.PassedTrials != 2 || rep2.Run.Status != "done" || rep2.TotalCostNanoUSD != 3_000_000 {
		t.Fatalf("after resume: passed=%d status=%q cost=%d (want 3M cumulative)", rep2.PassedTrials, rep2.Run.Status, rep2.TotalCostNanoUSD)
	}

	// Cancelled run: status stays cancelled until cells are redone.
	spec2 := r4Spec(t, r4Tasks(t, 2), meter.NewDirectUpstream("d", up.URL, "k"))
	spec2.RunID = "run-cancel"
	ctx, cancel := context.WithCancel(t.Context())
	sbC := &fakeSandbox{agentFn: func(ctx context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		cancel()
		return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: -1}, ctx.Err()
	}}
	repC, _ := NewRunner(st, sbC).Run(ctx, spec2, nil)
	if repC.Run.Status != "cancelled" {
		t.Fatalf("cancelled run status = %q", repC.Run.Status)
	}
	var reruns atomic.Int64
	sbR := &fakeSandbox{agentFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		reruns.Add(1)
		return sandbox.ContainerResult{ContainerName: spec.Name}, nil
	}}
	spec2.Resume = true
	repR, err := NewRunner(st, sbR).Run(t.Context(), spec2, nil)
	if err != nil || reruns.Load() != 2 || repR.PassedTrials != 2 || repR.Run.Status != "done" {
		t.Fatalf("cancelled cells not re-executed: reruns=%d passed=%d status=%q err=%v", reruns.Load(), repR.PassedTrials, repR.Run.Status, err)
	}
}

// ---------- EnvAudit ----------

func TestEnvAuditScriptIsInjectionSafe(t *testing.T) {
	hostile := "/tmp/x'; touch PWNED; echo '"
	script := buildEnvAuditScript(EnvAuditRule{ForbiddenPaths: []string{hostile}, RequiredPaths: []string{hostile}})
	if strings.Contains(strings.ReplaceAll(script, shellQuote(hostile), "Q"), "touch") {
		t.Fatalf("payload escaped quoting:\n%s", script)
	}
	if !strings.Contains(script, "printf") {
		t.Fatalf("expected printf-based reporting:\n%s", script)
	}
	if sh, err := exec.LookPath("sh"); err == nil {
		dir := t.TempDir()
		cmd := exec.Command(sh, "-c", strings.ReplaceAll(script, "PWNED", filepath.ToSlash(filepath.Join(dir, "PWNED"))))
		_ = cmd.Run()
		if _, err := os.Stat(filepath.Join(dir, "PWNED")); err == nil {
			t.Fatal("shell injection executed")
		}
	}
}

func TestRunEnvAuditParsesRealLinesAndClassifiesInfra(t *testing.T) {
	run := func(res sandbox.ContainerResult, err error) (EnvAuditResult, error) {
		sb := &fakeSandbox{auditFn: func(context.Context, sandbox.ContainerSpec) (sandbox.ContainerResult, error) { return res, err }}
		return runEnvAudit(t.Context(), sb, "audit-x", "img", nil, nil, EnvAuditRule{ForbiddenPaths: []string{"/p"}}, time.Second)
	}
	r, err := run(sandbox.ContainerResult{ExitCode: 1, Stdout: "FORBIDDEN_PATH:/root/.dfs\nMISSING_PATH:/overlay/SKILL.md\nMISSING_ENV:API_KEY\nFORBIDDEN_ENV:HTTP_PROXY\n"}, errors.New("exit status 1"))
	if err != nil || r.Passed || !slices.Equal(r.Forbidden, []string{"PATH:/root/.dfs", "ENV:HTTP_PROXY"}) || !slices.Equal(r.Missing, []string{"PATH:/overlay/SKILL.md", "ENV:API_KEY"}) {
		t.Fatalf("line parse wrong: %+v err=%v", r, err)
	}
	if r, err = run(sandbox.ContainerResult{ExitCode: 0}, nil); err != nil || !r.Passed {
		t.Fatalf("clean audit should pass: %+v %v", r, err)
	}
	if r, _ = run(sandbox.ContainerResult{ExitCode: 0, Stdout: "FORBIDDEN_PATH:/x\n"}, nil); r.Passed {
		t.Fatalf("FORBIDDEN line with exit 0 must not pass: %+v", r)
	}
	if _, err = run(sandbox.ContainerResult{ExitCode: -1}, errors.New("docker not found")); err == nil || !IsPermanent(err) {
		t.Fatalf("exit<0 must be a permanent infra error, got %v", err)
	}
	if _, err = run(sandbox.ContainerResult{ExitCode: 125}, errors.New("exit status 125")); err == nil {
		t.Fatal("exit 125 must be an infra error")
	}
	if _, err = run(sandbox.ContainerResult{TimedOut: true}, sandbox.ErrTimeout); !errors.Is(err, sandbox.ErrTimeout) {
		t.Fatalf("timeout must propagate ErrTimeout, got %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sb := &fakeSandbox{auditFn: func(context.Context, sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		return sandbox.ContainerResult{ExitCode: -1}, context.Canceled
	}}
	if _, err = runEnvAudit(ctx, sb, "audit-x", "img", nil, nil, EnvAuditRule{ForbiddenPaths: []string{"/p"}}, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx cancel must propagate, got %v", err)
	}
}

func TestEnvAuditInvalidKeysRejectedUpFrontAndNoRetry(t *testing.T) {
	up := r4Upstream(t, nil)
	sb := &fakeSandbox{}
	spec := r4Spec(t, r4Tasks(t, 1), meter.NewDirectUpstream("d", up.URL, "k"))
	spec.Variants[0].EnvAudit = EnvAuditRule{ForbiddenEnv: []string{"BAD-KEY; rm -rf /"}}
	_, err := NewRunner(r4Store(t), sb).Run(t.Context(), spec, nil)
	if !IsPermanent(err) || !errors.Is(err, ErrAgentInvalid) {
		t.Fatalf("invalid audit env key: err=%v, want permanent ErrAgentInvalid", err)
	}
	if len(sb.specs) != 0 {
		t.Fatalf("docker used despite invalid audit rule: %d specs", len(sb.specs))
	}

	// Audit failure is permanent: exactly one audit call even with MaxRetries=3.
	var auditCalls atomic.Int64
	sb2 := &fakeSandbox{auditFn: func(_ context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		auditCalls.Add(1)
		return sandbox.ContainerResult{ContainerName: s.Name, ExitCode: 1, Stdout: "FORBIDDEN_PATH:/root/.dfs\n"}, errors.New("exit status 1")
	}}
	spec2 := r4Spec(t, r4Tasks(t, 1), meter.NewDirectUpstream("d", up.URL, "k"))
	spec2.MaxRetries = 3
	spec2.Variants[0].EnvAudit = EnvAuditRule{ForbiddenPaths: []string{"/root/.dfs"}}
	rep, err := NewRunner(r4Store(t), sb2).Run(t.Context(), spec2, nil)
	if err != nil && !IsPermanent(err) {
		t.Fatal(err)
	}
	if auditCalls.Load() != 1 || sb2.agentCalls != 0 || rep.Trials[0].Status != StatusInfraError {
		t.Fatalf("auditCalls=%d agentCalls=%d status=%q", auditCalls.Load(), sb2.agentCalls, rep.Trials[0].Status)
	}
	if !strings.Contains(rep.Trials[0].EnvAuditJSON, "PATH:/root/.dfs") {
		t.Fatalf("EnvAuditJSON lacks parsed forbidden entry: %s", rep.Trials[0].EnvAuditJSON)
	}

	// Cancellation during audit is cancelled, never infra_error.
	ctx, cancel := context.WithCancel(t.Context())
	sb3 := &fakeSandbox{auditFn: func(ctx context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		cancel()
		return sandbox.ContainerResult{ContainerName: s.Name, ExitCode: -1}, ctx.Err()
	}}
	spec3 := r4Spec(t, r4Tasks(t, 1), meter.NewDirectUpstream("d", up.URL, "k"))
	spec3.Variants[0].EnvAudit = EnvAuditRule{ForbiddenPaths: []string{"/root/.dfs"}}
	rep3, _ := NewRunner(r4Store(t), sb3).Run(ctx, spec3, nil)
	if rep3.Trials[0].Status != StatusCancelled || sb3.agentCalls != 0 {
		t.Fatalf("audit cancel: status=%q agentCalls=%d", rep3.Trials[0].Status, sb3.agentCalls)
	}

	// Setup/runner error with ExitCode 0 must still be classified as StatusInfraError (not StatusFailed).
	sb4 := &fakeSandbox{agentFn: func(_ context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		return sandbox.ContainerResult{ContainerName: s.Name, ExitCode: 0}, errors.New("docker relay setup failed")
	}}
	spec4 := r4Spec(t, r4Tasks(t, 1), meter.NewDirectUpstream("d", up.URL, "k"))
	rep4, _ := NewRunner(r4Store(t), sb4).Run(t.Context(), spec4, nil)
	if rep4.Trials[0].Status != StatusInfraError {
		t.Fatalf("runErr!=nil with ExitCode=0: status=%q, want %q", rep4.Trials[0].Status, StatusInfraError)
	}

	// Budget-stopped EnvAudit (aErr=context.Canceled while parentCtx alive) must be StatusBudgetExceeded, not StatusCancelled.
	upB := r4Upstream(t, nil)
	specB := r4Spec(t, r4Tasks(t, 2), meter.NewDirectUpstream("d", upB.URL, "k"))
	specB.Jobs = 2
	specB.MaxTotalNanoUSD = 500_000 // trial 1 spends 1M -> cancels budgetCtx while trial 2 waits in auditFn
	specB.Variants[0].EnvAudit = EnvAuditRule{ForbiddenPaths: []string{"/root/.dfs"}}
	trial2InAudit := make(chan struct{})
	var auditSeq, auditCancelHits atomic.Int64
	sbB := &fakeSandbox{
		auditFn: func(ctx context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
			if auditSeq.Add(1) == 2 {
				close(trial2InAudit)
				<-ctx.Done()
				if ctx.Err() != nil {
					auditCancelHits.Add(1)
				}
				return sandbox.ContainerResult{ContainerName: s.Name, ExitCode: -1}, context.Canceled
			}
			return sandbox.ContainerResult{ContainerName: s.Name, ExitCode: 0}, nil
		},
		agentFn: func(_ context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
			<-trial2InAudit
			callProxy(s)
			return sandbox.ContainerResult{ContainerName: s.Name}, nil
		},
	}
	repB, _ := NewRunner(r4Store(t), sbB).Run(t.Context(), specB, nil)
	if auditCancelHits.Load() != 1 {
		t.Fatalf("budget-stopped audit: auditCancelHits=%d, want 1", auditCancelHits.Load())
	}
	if len(repB.Trials) != 2 {
		t.Fatalf("budget-stopped audit: got %d trials, want 2: %+v", len(repB.Trials), repB.Trials)
	}
	for _, tr := range repB.Trials {
		if tr.Status != StatusBudgetExceeded {
			t.Fatalf("budget-stopped audit: trial %s status=%q, want %q", tr.TaskID, tr.Status, StatusBudgetExceeded)
		}
	}
}

// ---------- retry accounting ----------

func TestRetriedTrialKeepsDistinctChargesAndSumsCost(t *testing.T) {
	up := r4Upstream(t, nil)
	var attempts atomic.Int64
	sb := &fakeSandbox{agentFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		n := attempts.Add(1)
		callProxy(spec)
		if n < 3 {
			return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 125}, errors.New("exit status 125")
		}
		return sandbox.ContainerResult{ContainerName: spec.Name}, nil
	}}
	spec := r4Spec(t, r4Tasks(t, 1), meter.NewDirectUpstream("d", up.URL, "k"))
	spec.MaxRetries = 2
	st := r4Store(t)
	rep, err := NewRunner(st, sb).Run(t.Context(), spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 3 || rep.Trials[0].Status != StatusPassed {
		t.Fatalf("attempts=%d status=%q", attempts.Load(), rep.Trials[0].Status)
	}
	snap, _ := st.LoadRun(t.Context(), spec.RunID)
	ids := map[string]bool{}
	for _, c := range snap.Charges {
		ids[c.LocalRequestID] = true
	}
	if len(snap.Charges) != 3 || len(ids) != 3 {
		t.Fatalf("want 3 distinct charge rows, got %d rows / %d ids: %+v", len(snap.Charges), len(ids), snap.Charges)
	}
	if rep.Trials[0].CostNanoUSD == nil || *rep.Trials[0].CostNanoUSD != 3_000_000 || rep.TotalCostNanoUSD != 3_000_000 {
		t.Fatalf("trial cost must sum all attempts: %+v total=%d", rep.Trials[0].CostNanoUSD, rep.TotalCostNanoUSD)
	}
}

// ---------- failure classification ----------

func TestScorerAndRunnerClassifyInfraAndCancellation(t *testing.T) {
	task := r4Tasks(t, 1)[0]
	score := func(ctx context.Context, res sandbox.ContainerResult, err error, patch []byte) (ScoreResult, error) {
		sb := &fakeSandbox{verifierFn: func(context.Context, sandbox.ContainerSpec) (sandbox.ContainerResult, error) { return res, err }}
		return ContainerScorer{Sandbox: sb}.Score(ctx, ScoreRequest{Task: task, CandidatePatch: patch, Image: "img", Timeout: time.Second})
	}
	for _, tc := range []struct {
		name string
		res  sandbox.ContainerResult
		err  error
		want string
	}{
		{"exit -1", sandbox.ContainerResult{ExitCode: -1}, errors.New("spawn failed"), StatusInfraError},
		{"exit 125", sandbox.ContainerResult{ExitCode: 125}, errors.New("exit status 125"), StatusInfraError},
		{"exit 1", sandbox.ContainerResult{ExitCode: 1, Stdout: "FAIL"}, errors.New("exit status 1"), StatusFailed},
		{"exit 0", sandbox.ContainerResult{ExitCode: 0}, nil, StatusPassed},
	} {
		got, _ := score(t.Context(), tc.res, tc.err, nil)
		if got.Status != tc.want {
			t.Errorf("%s: status=%q want %q", tc.name, got.Status, tc.want)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := score(ctx, sandbox.ContainerResult{ExitCode: -1}, context.Canceled, nil); got.Status != StatusCancelled || err == nil {
		t.Errorf("ctx cancel: status=%q err=%v", got.Status, err)
	}
	// Bad candidate patch is the candidate's fault; OS-level materialize failure is infra.
	if got, _ := score(t.Context(), sandbox.ContainerResult{}, nil, []byte("this is not a patch")); got.Status != StatusFailed {
		t.Errorf("garbage patch: status=%q want failed", got.Status)
	}
	if classifyMaterializeErr(fmt.Errorf("apply: %w", sandbox.ErrPatchFailed)) != StatusFailed ||
		classifyMaterializeErr(fmt.Errorf("write: %w", &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC})) != StatusInfraError {
		t.Error("classifyMaterializeErr must map patch errors->failed and ENOSPC->infra_error")
	}
	broken := task
	broken.WorkspaceFiles = map[string][]byte{"../escape.txt": []byte("x")}
	sb := &fakeSandbox{}
	if got, err := (ContainerScorer{Sandbox: sb}).Score(t.Context(), ScoreRequest{Task: broken, Image: "img"}); got.Status != StatusInfraError || err == nil {
		t.Errorf("materialize failure: status=%q err=%v, want infra_error + error", got.Status, err)
	}

	// Agent launch failures (126/127) are permanent infra errors: no retry.
	up := r4Upstream(t, nil)
	for _, code := range []int{126, 127} {
		var runs atomic.Int64
		sbA := &fakeSandbox{agentFn: func(_ context.Context, s sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
			runs.Add(1)
			return sandbox.ContainerResult{ContainerName: s.Name, ExitCode: code}, nil
		}}
		spec := r4Spec(t, r4Tasks(t, 1), meter.NewDirectUpstream("d", up.URL, "k"))
		spec.MaxRetries = 2
		rep, _ := NewRunner(r4Store(t), sbA).Run(t.Context(), spec, nil)
		if rep.Trials[0].Status != StatusInfraError || runs.Load() != 1 {
			t.Errorf("agent exit %d: status=%q runs=%d", code, rep.Trials[0].Status, runs.Load())
		}
	}
}

func TestRescorePropagatesInfraCancelAndBlobErrors(t *testing.T) {
	up := r4Upstream(t, nil)
	st := r4Store(t)
	tasks := r4Tasks(t, 1)
	spec := r4Spec(t, tasks, meter.NewDirectUpstream("d", up.URL, "k"))
	sb := &fakeSandbox{}
	if _, err := NewRunner(st, sb).Run(t.Context(), spec, nil); err != nil {
		t.Fatal(err)
	}
	tm := map[string]Task{tasks[0].ID: tasks[0]}
	opts := RescoreOptions{ScorerName: "s", Image: "img", Timeout: time.Second}

	sb.verifierFn = func(context.Context, sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		return sandbox.ContainerResult{ExitCode: 125}, errors.New("exit status 125")
	}
	if recs, err := Rescore(t.Context(), st, sb, tm, spec.RunID, opts); err == nil || len(recs) != 0 {
		t.Fatalf("infra failure must be returned, not recorded as a verdict: recs=%v err=%v", recs, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	sb.verifierFn = func(c context.Context, _ sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		cancel()
		return sandbox.ContainerResult{ExitCode: -1}, c.Err()
	}
	if _, err := Rescore(ctx, st, sb, tm, spec.RunID, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx cancel must propagate, got %v", err)
	}
	sb.verifierFn = nil
	if recs, err := Rescore(t.Context(), st, sb, tm, spec.RunID, opts); err != nil || len(recs) != 1 {
		t.Fatalf("healthy rescore: recs=%d err=%v", len(recs), err)
	}
	// Break blob storage: PutBlob failure must surface instead of being dropped.
	if err := os.RemoveAll(filepath.Join(st.Root(), "blobs")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(st.Root(), "blobs"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Rescore(t.Context(), st, sb, tm, spec.RunID, opts); err == nil {
		t.Fatal("PutBlob error was swallowed by Rescore")
	}
}

// ---------- spec validation, per-variant upstream, modes ----------

func TestValidateSpecRejectsNegativeAndDuplicates(t *testing.T) {
	up := meter.NewDirectUpstream("d", "http://127.0.0.1:1", "k")
	tasks := r4Tasks(t, 2)
	for name, mut := range map[string]func(*RunSpec){
		"negative retries": func(s *RunSpec) { s.MaxRetries = -1 },
		"negative repeats": func(s *RunSpec) { s.Repeats = -1 },
		"negative jobs":    func(s *RunSpec) { s.Jobs = -1 },
		"negative memory":  func(s *RunSpec) { s.MemoryMB = -1 },
		"duplicate task":   func(s *RunSpec) { s.Tasks = []Task{tasks[0], tasks[0]} },
		"duplicate variant": func(s *RunSpec) {
			s.Variants = []VariantSpec{{Name: "v", Agent: r4Agent()}, {Name: "v", Agent: r4Agent()}}
		},
		"no upstream anywhere": func(s *RunSpec) { s.Upstream = nil },
	} {
		sb := &fakeSandbox{}
		spec := r4Spec(t, tasks, up)
		mut(&spec)
		if _, err := NewRunner(r4Store(t), sb).Run(t.Context(), spec, nil); err == nil || !IsPermanent(err) {
			t.Errorf("%s: err=%v, want permanent validation error", name, err)
		}
		if len(sb.specs) != 0 {
			t.Errorf("%s: sandbox touched before validation", name)
		}
	}
}

func TestVariantUpstreamOverridesRunUpstream(t *testing.T) {
	var hitsA, hitsB atomic.Int64
	upA, upB := r4Upstream(t, &hitsA), r4Upstream(t, &hitsB)
	sb := &fakeSandbox{agentFn: func(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
		callProxy(spec)
		return sandbox.ContainerResult{ContainerName: spec.Name}, nil
	}}
	spec := r4Spec(t, r4Tasks(t, 1), meter.NewDirectUpstream("b", upB.URL, "kb"))
	spec.Variants = []VariantSpec{
		{Name: "a", Agent: r4Agent(), Upstream: meter.NewDirectUpstream("a", upA.URL, "ka")},
		{Name: "b", Agent: r4Agent()}, // falls back to RunSpec.Upstream
	}
	if _, err := NewRunner(r4Store(t), sb).Run(t.Context(), spec, nil); err != nil {
		t.Fatal(err)
	}
	if hitsA.Load() != 1 || hitsB.Load() != 1 {
		t.Fatalf("routing wrong: A=%d B=%d, want 1/1", hitsA.Load(), hitsB.Load())
	}
	// All variants provide their own upstream => RunSpec.Upstream may be nil.
	spec2 := r4Spec(t, r4Tasks(t, 1), nil)
	spec2.RunID = "run-all-variant"
	spec2.Variants = []VariantSpec{{Name: "a", Agent: r4Agent(), Upstream: meter.NewDirectUpstream("a", upA.URL, "ka")}}
	if _, err := NewRunner(r4Store(t), sb).Run(t.Context(), spec2, nil); err != nil {
		t.Fatalf("variant-only upstream rejected: %v", err)
	}
}

func TestFrozenFileModesPreserved(t *testing.T) {
	if frozenMode(true) != 0o755 || frozenMode(false) != 0o644 {
		t.Fatalf("frozenMode = %v/%v", frozenMode(true), frozenMode(false))
	}
	dst := t.TempDir()
	task := Task{
		WorkspaceFiles: map[string][]byte{"run.sh": []byte("#!/bin/sh\n"), "a.txt": []byte("a")},
		WorkspaceExec:  map[string]bool{"run.sh": true},
	}
	if err := task.MaterializeWorkspace(dst); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		return // no observable exec bit on Windows; frozenMode contract asserted above
	}
	for rel, want := range map[string]os.FileMode{"run.sh": 0o755, "a.txt": 0o644} {
		fi, err := os.Stat(filepath.Join(dst, rel))
		if err != nil || fi.Mode().Perm() != want {
			t.Fatalf("%s mode=%v err=%v want %v", rel, fi.Mode().Perm(), err, want)
		}
	}
	src := filepath.Join(t.TempDir(), "task")
	loaded := createSampleTask(t, src)
	_ = os.Chmod(filepath.Join(src, "workspace", "calc.go"), 0o755)
	loaded2, err := LoadTask(src)
	if err != nil || !loaded2.WorkspaceExec["calc.go"] || loaded.Digest == loaded2.Digest {
		t.Fatalf("exec bit not captured/digested: exec=%v err=%v", loaded2.WorkspaceExec, err)
	}
}

var _ = sync.Mutex{}
