package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"dfs-eval/internal/infra/meter"
	"dfs-eval/internal/infra/sandbox"
)

type stubSandbox struct {
	agentCalls    int
	verifierCalls int
	failReason    string
}

func (s *stubSandbox) InspectImage(_ context.Context, _ string) (string, error) {
	return "sha256:stubdigest1234", nil
}

func (s *stubSandbox) VerifyImage(_ context.Context, _, expected string) error {
	if expected != "sha256:stubdigest1234" {
		return sandbox.ErrImageDrift
	}
	return nil
}

func (s *stubSandbox) Run(_ context.Context, spec sandbox.ContainerSpec) (sandbox.ContainerResult, error) {
	if strings.HasPrefix(spec.Name, "verify-") {
		s.verifierCalls++
		var ws string
		for _, m := range spec.Mounts {
			if m.ContainerDir == "/workspace" {
				ws = m.HostDir
			}
		}
		// Check sample python task: baseline has `return a - b`, fixed has `return a + b`.
		data, _ := os.ReadFile(filepath.Join(ws, "calc.py"))
		if strings.Contains(string(data), "return a + b") {
			return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0, Stdout: "PASS"}, nil
		}
		out := "FAIL: expected 5"
		if s.failReason != "" {
			out = s.failReason
		}
		return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 1, Stdout: out}, nil
	}
	s.agentCalls++
	var ws string
	for _, m := range spec.Mounts {
		if m.ContainerDir == "/workspace" {
			ws = m.HostDir
		}
	}
	if s.failReason != "" {
		return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0}, nil
	}
	// Make a metered call through the Option A relay target port.
	var base string
	if spec.ProxyTargetPort > 0 {
		base = "http://127.0.0.1:" + strconv.Itoa(spec.ProxyTargetPort)
	}
	apiKey := spec.Env["ANTHROPIC_API_KEY"]
	if apiKey == "" {
		apiKey = spec.Env["OPENAI_API_KEY"]
	}
	if base != "" {
		endpoint := base + "/v1/messages"
		if strings.HasSuffix(spec.Env["OPENAI_BASE_URL"], "/v1") {
			endpoint = base + "/v1/chat/completions"
		}
		req, _ := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"model":"claude-sonnet-4-6"}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
	}
	// Fix calc.py.
	_ = os.WriteFile(filepath.Join(ws, "calc.py"), []byte("def add(a, b):\n    return a + b\n"), 0o600)
	return sandbox.ContainerResult{ContainerName: spec.Name, ExitCode: 0}, nil
}

func TestParseHumanMoneyAndDuration(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"$0.50", 500_000_000},
		{"$0.0001", 100_000},
		{"0", 0},
		{"$2", 2_000_000_000},
		{"1.234567890", 1_234_567_890},
	}
	for _, tc := range cases {
		got, err := ParseBudgetNanoUSD(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("ParseBudgetNanoUSD(%q) = %d, %v (want %d)", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"-$1", "abc", "$1.1234567890", ""} {
		if _, err := ParseBudgetNanoUSD(bad); err == nil {
			t.Fatalf("expected error for malformed budget %q", bad)
		}
	}
	// Verify exact unknown-field rejection in eval.yaml.
	badYAML := filepath.Join(t.TempDir(), "eval.yaml")
	if err := os.WriteFile(badYAML, []byte("name: bad\nunknown_key: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEvalConfig(badYAML); err == nil {
		t.Fatal("expected unknown field in eval.yaml to be rejected")
	}
}

func TestLoadEvalConfigLoadsFrozenTrialSchedule(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eval.yaml")
	data := "name: frozen\nimage: test\ntasks: [task-a]\nvariants: [{name: A, agent: pi}]\nschedule:\n  - task_id: task-a\n    task_digest: abc123\n    repeat: 1\n    variant: A\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadEvalConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Schedule) != 1 || cfg.Schedule[0].TaskID != "task-a" || cfg.Schedule[0].TaskDigest != "abc123" || cfg.Schedule[0].Variant != "A" || cfg.Schedule[0].Repeat != 1 {
		t.Fatalf("schedule not loaded exactly: %+v", cfg.Schedule)
	}
}

func TestCLIFullLifecycleInitVerifyRunCompareInspectRescore(t *testing.T) {
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"u1","model":"claude-sonnet-4-6","usage":{"input_tokens":1000,"output_tokens":100,"prompt_tokens":1000,"completion_tokens":100}}`)
	}))
	defer upstream.Close()

	sb := &stubSandbox{}
	deps := Deps{
		Sandbox:  sb,
		Upstream: meter.NewDirectUpstream("direct", upstream.URL, "sk-test-real"),
		Stdout:   &stdout,
		Stderr:   &stderr,
	}

	// 1. init
	if code := Run([]string{"init", dir}, deps); code != 0 {
		t.Fatalf("init failed (%d): %s", code, stderr.String())
	}
	evalPath := filepath.Join(dir, "eval.yaml")
	if _, err := os.Stat(evalPath); err != nil {
		t.Fatalf("init did not create eval.yaml: %v", err)
	}

	// Verify all 4 embedded agents load cleanly.
	for _, name := range []string{"pi", "claude-code", "codex", "opencode"} {
		if _, err := LoadAgent(name, dir); err != nil {
			t.Fatalf("embedded agent %q failed to load: %v", name, err)
		}
	}

	// 2. verify-task
	stdout.Reset()
	if code := Run([]string{"verify-task", filepath.Join(dir, "tasks", "sample-add"), "--image", "python:3.12-slim", "--json"}, deps); code != 0 {
		t.Fatalf("verify-task failed (%d): %s %s", code, stdout.String(), stderr.String())
	}
	var vt map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &vt); err != nil || vt["Passed"] != true {
		t.Fatalf("verify-task JSON mismatch: %s err=%v", stdout.String(), err)
	}

	// 3. run (JSON mode to capture run_id)
	stdout.Reset()
	if code := Run([]string{"run", evalPath, "--json"}, deps); code != 0 {
		t.Fatalf("run failed (%d): %s %s", code, stdout.String(), stderr.String())
	}
	var runOut struct {
		RunID        string `json:"run_id"`
		PassedTrials int    `json:"passed_trials"`
		TotalTrials  int    `json:"total_trials"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &runOut); err != nil || runOut.RunID == "" || runOut.PassedTrials != runOut.TotalTrials {
		t.Fatalf("run JSON mismatch: %s err=%v", stdout.String(), err)
	}

	// 3b. run --resume (idempotent, 0 extra agent calls)
	callsBefore := sb.agentCalls
	stdout.Reset()
	if code := Run([]string{"run", evalPath, "--resume", runOut.RunID, "--json"}, deps); code != 0 {
		t.Fatalf("resume failed (%d): %s %s", code, stdout.String(), stderr.String())
	}
	if sb.agentCalls != callsBefore {
		t.Fatalf("resume re-executed %d trials", sb.agentCalls-callsBefore)
	}

	storeDir := filepath.Join(dir, ".dfs-eval-store")

	// 4. compare (human table mode)
	stdout.Reset()
	if code := Run([]string{"compare", runOut.RunID, "--store", storeDir}, deps); code != 0 {
		t.Fatalf("compare failed (%d): %s %s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "baseline") || !strings.Contains(stdout.String(), "%") {
		t.Fatalf("compare table missing expected headers: %s", stdout.String())
	}

	// 5. inspect
	stdout.Reset()
	if code := Run([]string{"inspect", runOut.RunID + "/sample-add/baseline", "--store", storeDir}, deps); code != 0 {
		t.Fatalf("inspect failed (%d): %s %s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "return a + b") {
		t.Fatalf("inspect missing candidate.patch diff: %s", stdout.String())
	}

	// 6. rescore (offline, 0 extra agent calls)
	callsBefore = sb.agentCalls
	stdout.Reset()
	if code := Run([]string{"rescore", runOut.RunID, evalPath, "--scorer", "offline-v2", "--json"}, deps); code != 0 {
		t.Fatalf("rescore failed (%d): %s %s", code, stdout.String(), stderr.String())
	}
	if sb.agentCalls != callsBefore {
		t.Fatalf("rescore invoked agent %d times", sb.agentCalls-callsBefore)
	}
}
