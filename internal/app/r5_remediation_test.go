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
	"slices"
	"strings"
	"testing"

	"dfs-eval/internal/engine"
	"dfs-eval/internal/infra/meter"
	"dfs-eval/internal/infra/sandbox"
)

func TestEmbeddedPiAndClaudeCodeRenderContainerContract(t *testing.T) {
	pi, err := LoadAgent("pi", t.TempDir())
	if err != nil {
		t.Fatalf("LoadAgent(pi): %v", err)
	}
	if pi.Protocol != "openai-chat" || pi.DefaultModel == "claude-sonnet-4-6" {
		t.Fatalf("pi protocol/model misaligned: proto=%q model=%q", pi.Protocol, pi.DefaultModel)
	}
	cmd, env, cfgs, err := engine.RenderAgentExecution(pi, engine.TemplateVars{
		BaseURL: "http://dfs-proxy:18080/v1",
		APIKey:  "tok-1",
		Model:   pi.DefaultModel,
		Prompt:  "solve it",
	})
	if err != nil {
		t.Fatalf("render pi: %v", err)
	}
	if env["PI_CODING_AGENT_DIR"] != "/etc/dfs-eval" {
		t.Fatalf("pi env missing PI_CODING_AGENT_DIR=/etc/dfs-eval: %+v", env)
	}
	if !slices.Contains(cmd, "--provider") || !slices.Contains(cmd, "dfs-eval") {
		t.Fatalf("pi cmd missing --provider dfs-eval: %v", cmd)
	}
	modelsJSON := string(cfgs["/etc/dfs-eval/models.json"])
	var parsed map[string]any
	if err := json.Unmarshal([]byte(modelsJSON), &parsed); err != nil {
		t.Fatalf("pi models.json invalid JSON: %v\n%s", err, modelsJSON)
	}
	if !strings.Contains(modelsJSON, `"authHeader": true`) {
		t.Fatalf("pi models.json missing authHeader: true:\n%s", modelsJSON)
	}

	cc, err := LoadAgent("claude-code", t.TempDir())
	if err != nil {
		t.Fatalf("LoadAgent(claude-code): %v", err)
	}
	ccCmd, ccEnv, _, err := engine.RenderAgentExecution(cc, engine.TemplateVars{
		BaseURL: "http://dfs-proxy:18080",
		APIKey:  "tok-2",
		Model:   cc.DefaultModel,
		Prompt:  "solve it",
	})
	if err != nil {
		t.Fatalf("render claude-code: %v", err)
	}
	if ccEnv["IS_SANDBOX"] != "1" {
		t.Fatalf("claude-code env missing IS_SANDBOX=1: %+v", ccEnv)
	}
	if !slices.Contains(ccCmd, "--no-session-persistence") {
		t.Fatalf("claude-code cmd missing --no-session-persistence: %v", ccCmd)
	}
}

func TestCmdInitHelpNoOverwriteForceAndValidYAML(t *testing.T) {
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tmpCWD := t.TempDir()
	if err := os.Chdir(tmpCWD); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	var out, errBuf bytes.Buffer
	deps := Deps{Stdout: &out, Stderr: &errBuf}
	if code := Run([]string{"init", "--help"}, deps); code != 0 {
		t.Fatalf("init --help exited %d: %s", code, errBuf.String())
	}
	if _, err := os.Stat(filepath.Join(tmpCWD, "--help")); err == nil {
		t.Fatal("init --help created literal ./--help directory!")
	}

	target := filepath.Join(t.TempDir(), "my-eval")
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"init", target}, deps); code != 0 {
		t.Fatalf("first init failed (%d): %s", code, errBuf.String())
	}
	evalPath := filepath.Join(target, "eval.yaml")
	cfg, err := LoadEvalConfig(evalPath)
	if err != nil {
		t.Fatalf("generated eval.yaml failed strict parse: %v", err)
	}
	if cfg.Image != "dfs-eval-sandbox:latest" {
		t.Fatalf("generated image = %q, want dfs-eval-sandbox:latest", cfg.Image)
	}
	rawYAML, _ := os.ReadFile(evalPath)
	if !strings.Contains(string(rawYAML), "Dockerfile.sandbox") {
		t.Fatalf("generated eval.yaml missing build comment referencing Dockerfile.sandbox:\n%s", rawYAML)
	}
	if !strings.Contains(out.String(), target) && !strings.Contains(out.String(), filepath.Base(target)) {
		t.Fatalf("Next: hint is not target-dir-aware: %s", out.String())
	}

	// Modify eval.yaml and confirm second init without --force refuses overwrite.
	sentinel := "# user-edited\n" + string(rawYAML)
	if err := os.WriteFile(evalPath, []byte(sentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"init", target}, deps); code == 0 {
		t.Fatal("second init without --force succeeded; must refuse overwrite")
	}
	if after, _ := os.ReadFile(evalPath); string(after) != sentinel {
		t.Fatal("second init without --force overwrote existing eval.yaml")
	}

	// With --force it overwrites cleanly.
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"init", "--force", target}, deps); code != 0 {
		t.Fatalf("init --force failed (%d): %s", code, errBuf.String())
	}
	if after, _ := os.ReadFile(evalPath); string(after) == sentinel {
		t.Fatal("init --force did not overwrite eval.yaml")
	}
}

func TestMultiProtocolDirectWiringAndLoadAgentPrecedence(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	t.Setenv("OPENAI_API_KEY", "sk-oa-test")

	dir := t.TempDir()
	// Put an unrelated ./pi file in CWD to verify LoadAgent("pi", dir) ignores it.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "pi"), []byte("not: valid: yaml: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	if _, err := LoadAgent("pi", dir); err != nil {
		t.Fatalf("LoadAgent(pi, baseDir) hijacked by CWD ./pi: %v", err)
	}

	cfg := EvalConfig{
		BaseDir:  dir,
		Upstream: "direct",
		Variants: []VariantConfig{
			{Name: "cc", Agent: "claude-code"},
			{Name: "cx", Agent: "codex"},
		},
	}
	variants, _, err := loadVariants(cfg)
	if err != nil {
		t.Fatalf("loadVariants: %v", err)
	}
	resolved, err := resolveVariantUpstreams(context.Background(), cfg, variants)
	if err != nil {
		t.Fatalf("resolveVariantUpstreams: %v", err)
	}
	if len(resolved) != 2 || resolved[0].Upstream == nil || resolved[1].Upstream == nil {
		t.Fatalf("expected distinct upstreams per variant, got %+v", resolved)
	}
	if resolved[0].Upstream.BaseURL() != "https://api.anthropic.com" {
		t.Fatalf("claude-code upstream = %q, want anthropic", resolved[0].Upstream.BaseURL())
	}
	if resolved[1].Upstream.BaseURL() != "https://api.openai.com" {
		t.Fatalf("codex upstream = %q, want openai", resolved[1].Upstream.BaseURL())
	}

	// Mixed-protocol direct config with api_key_env!="" must still route each variant to its own protocol host.
	t.Setenv("CUSTOM_DIRECT_KEY", "sk-custom-shared-env")
	cfgAPI := EvalConfig{
		BaseDir:   dir,
		Upstream:  "direct",
		APIKeyEnv: "  CUSTOM_DIRECT_KEY  ",
		Variants: []VariantConfig{
			{Name: "cc", Agent: "claude-code"},
			{Name: "cx", Agent: "codex"},
		},
	}
	vAPI, _, err := loadVariants(cfgAPI)
	if err != nil {
		t.Fatalf("loadVariants(api_key_env): %v", err)
	}
	rAPI, err := resolveVariantUpstreams(context.Background(), cfgAPI, vAPI)
	if err != nil {
		t.Fatalf("resolveVariantUpstreams(api_key_env): %v", err)
	}
	if rAPI[0].Upstream.BaseURL() != "https://api.anthropic.com" || rAPI[1].Upstream.BaseURL() != "https://api.openai.com" {
		t.Fatalf("mixed-protocol with api_key_env misrouted: cc=%q cx=%q", rAPI[0].Upstream.BaseURL(), rAPI[1].Upstream.BaseURL())
	}
}

func TestLoadEvalConfigRejectsNegativeAndDuplicates(t *testing.T) {
	base := "name: x\nimage: python:3.12-slim\ntasks:\n  - tasks/a\nvariants:\n  - name: v1\n    agent: pi\n"
	cases := map[string]string{
		"negative retries":   base + "retries: -1\n",
		"negative repeats":   base + "repeats: -1\n",
		"negative jobs":      base + "jobs: -1\n",
		"negative memory_mb": base + "memory_mb: -1\n",
		"duplicate task id":  "name: x\nimage: i\ntasks:\n  - dir1/same\n  - dir2/same\nvariants:\n  - name: v1\n    agent: pi\n",
		"duplicate variant":  "name: x\nimage: i\ntasks:\n  - tasks/a\nvariants:\n  - name: v1\n    agent: pi\n  - name: v1\n    agent: codex\n",
	}
	for name, content := range cases {
		p := filepath.Join(t.TempDir(), "eval.yaml")
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadEvalConfig(p); err == nil {
			t.Errorf("%s: expected validation error, got nil", name)
		}
	}
}

func TestCmdRunOutputsFailureMessageAndUnknownCostTrials(t *testing.T) {
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	sb := &stubSandbox{
		failReason: "boom-detail-reason",
	}
	deps := Deps{
		Sandbox:  sb,
		Upstream: meter.NewDirectUpstream("direct", "http://127.0.0.1:1", "sk-test"),
		Stdout:   &stdout,
		Stderr:   &stderr,
	}
	if code := Run([]string{"init", dir}, deps); code != 0 {
		t.Fatalf("init failed: %s", stderr.String())
	}
	evalPath := filepath.Join(dir, "eval.yaml")
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"run", evalPath, "--json"}, deps); code != 0 {
		t.Fatalf("run --json failed: %s", stderr.String())
	}
	var out map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if _, ok := out["unknown_cost_trials"]; !ok {
		t.Fatalf("json output missing unknown_cost_trials: %v", out)
	}

	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"run", evalPath}, deps); code != 0 {
		t.Fatalf("run human failed: %s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "boom-detail-reason") {
		t.Fatalf("human trial_done output missing failure message: %s", stderr.String())
	}

	// Verify unknown_cost_trials > 0 in both --json and human output when an HTTP 200 call has unpriced/missing cost.
	unkDir := t.TempDir()
	unkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"u1","model":"unpriced-model","usage":{}}`)
	}))
	defer unkSrv.Close()
	unkDeps := Deps{
		Sandbox:  &stubSandbox{},
		Upstream: meter.NewDirectUpstream("direct", unkSrv.URL, "sk-test"),
		Stdout:   &stdout,
		Stderr:   &stderr,
	}
	if code := Run([]string{"init", unkDir}, unkDeps); code != 0 {
		t.Fatalf("init unkDir failed: %s", stderr.String())
	}
	unkEval := filepath.Join(unkDir, "eval.yaml")
	rawEval, err := os.ReadFile(unkEval)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unkEval, append(rawEval, []byte("\nallow_unpriced: true\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"run", unkEval, "--json"}, unkDeps); code != 0 {
		t.Fatalf("run unkEval --json failed: %s", stderr.String())
	}
	var unkOut struct {
		UnknownCostTrials int `json:"unknown_cost_trials"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &unkOut); err != nil {
		t.Fatalf("invalid json: %v (%s)", err, stdout.String())
	}
	if unkOut.UnknownCostTrials <= 0 {
		t.Fatalf("json unknown_cost_trials = %d, want > 0 (%s)", unkOut.UnknownCostTrials, stdout.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"run", unkEval}, unkDeps); code != 0 {
		t.Fatalf("run unkEval human failed: %s", stderr.String())
	}
	if !strings.Contains(stdout.String(), "unknown cost trials: 1") {
		t.Fatalf("human output missing unknown cost trials count: %q", stdout.String())
	}
}

// Verify stubSandbox still satisfies sandbox.Runner.
var _ sandbox.Runner = (*stubSandbox)(nil)
