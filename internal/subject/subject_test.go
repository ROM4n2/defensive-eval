package subject

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"dfs-eval/internal/evalproc"
)

func TestSpecValidationAndDockerfile(t *testing.T) {
	if err := ValidateSpec(ClaudeCodePreset(PresetOptions{Model: "claude-sonnet-4-6"})); err != nil {
		t.Fatalf("ClaudeCodePreset invalid: %v", err)
	}
	if err := ValidateSpec(PiPreset(PresetOptions{Model: "gpt-4o"})); err != nil {
		t.Fatalf("PiPreset invalid: %v", err)
	}
	for _, bad := range []Spec{
		{Name: "", Binary: "x", ResultFormat: "raw"},
		{Name: "x", Binary: "", ResultFormat: "raw"},
		{Name: "x", Binary: "x", Protocol: "grpc", ResultFormat: "raw"},
		{Name: "x", Binary: "x", ResultFormat: "xml"},
		{Name: "x", Binary: "x", EnvAPIKey: "BAD-KEY", ResultFormat: "raw"},
		{Name: "x", Binary: "x", ResultFormat: "raw", ModelsConfigFormat: "unknown-fmt"},
	} {
		if err := ValidateSpec(bad); err == nil {
			t.Fatalf("expected error for invalid spec %+v", bad)
		}
	}

	df, err := RenderDockerfile("dfs-eval-sandbox:pi-1.10.0-pytest", "npm install -g @anthropic-ai/claude-code")
	if err != nil || !strings.Contains(df, "FROM dfs-eval-sandbox:pi-1.10.0-pytest") || !strings.Contains(df, "@anthropic-ai/claude-code") {
		t.Fatalf("unexpected dockerfile: %q err=%v", df, err)
	}
	if _, err := RenderDockerfile("bad..image\nRUN evil", ""); err == nil {
		t.Fatal("unsafe image accepted")
	}
	if _, err := RenderDockerfile("ok:1", "echo hi\nRUN evil"); err == nil {
		t.Fatal("multiline install command accepted")
	}
}

type pythonScriptSandbox struct {
	t         *testing.T
	pythonBin string
	script    string
	workspace string
	taskJSON  []byte
	gwJSON    []byte
	extraEnv  []string
	lastPatch string
}

func (b *pythonScriptSandbox) Describe(ctx context.Context) ([]byte, error) {
	return exec.CommandContext(ctx, b.pythonBin, b.script, "describe").Output()
}

func (b *pythonScriptSandbox) Verified() evalproc.Capabilities { return Capabilities() }

func (b *pythonScriptSandbox) Launch(ctx context.Context, rawReq []byte) (evalproc.Capture, error) {
	tmp := b.t.TempDir()
	inDir := filepath.Join(tmp, "in")
	outDir := filepath.Join(tmp, "out")
	if err := os.MkdirAll(inDir, 0o700); err != nil {
		return evalproc.Capture{}, err
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return evalproc.Capture{}, err
	}
	if err := os.WriteFile(filepath.Join(inDir, "request.json"), rawReq, 0o600); err != nil {
		return evalproc.Capture{}, err
	}
	if err := os.WriteFile(filepath.Join(inDir, "task.json"), b.taskJSON, 0o600); err != nil {
		return evalproc.Capture{}, err
	}
	if len(b.gwJSON) > 0 {
		if err := os.WriteFile(filepath.Join(inDir, "gateway_env.json"), b.gwJSON, 0o600); err != nil {
			return evalproc.Capture{}, err
		}
	}
	cmd := exec.CommandContext(ctx, b.pythonBin, b.script, "run", inDir, outDir)
	cmd.Env = append(os.Environ(), "DFS_EVAL_WORKSPACE="+b.workspace)
	cmd.Env = append(cmd.Env, b.extraEnv...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return evalproc.Capture{}, &exec.ExitError{Stderr: out}
	}
	if patchB, err := os.ReadFile(filepath.Join(outDir, "candidate.patch")); err == nil {
		b.lastPatch = string(patchB)
	}
	return evalproc.Capture{Files: os.DirFS(outDir)}, nil
}

func findPython(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"python3", "python"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	if uvBin, err := exec.LookPath("uv"); err == nil {
		if out, err := exec.Command(uvBin, "python", "find").Output(); err == nil {
			if p := strings.TrimSpace(string(out)); p != "" {
				return p
			}
		}
	}
	t.Fatal("python interpreter not found in PATH or via uv python find")
	return ""
}

func TestDeclarativeEntrypointEndToEndWithEvalProc(t *testing.T) {
	pyBin := findPython(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("git required for engineering patch contract test: %v", err)
	}

	// Build a tiny fake CLI script (executable via python) simulating both Claude Code and a custom third-party JSON spec.
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "calc.py"), []byte("def add(a, b):\n    return a - b\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	fakePy := filepath.Join(tmp, "fake_cli.py")
	fakeBody := `import json, os, pathlib, sys
mode = os.environ.get("FAKE_MODE", "claude_ok")
if mode == "fail":
    sys.exit(1)
if mode == "claude_ok":
    assert os.environ.get("ANTHROPIC_BASE_URL") == "http://127.0.0.1:9999", os.environ.get("ANTHROPIC_BASE_URL")
    assert os.environ.get("ANTHROPIC_API_KEY") == "tok-123"
    assert os.environ.get("IS_SANDBOX") == "1"
    pathlib.Path("calc.py").write_text("def add(a, b):\n    return a + b\n", encoding="utf-8")
    pathlib.Path("helper.py").write_text("OK = True\n", encoding="utf-8")
    pathlib.Path("__pycache__").mkdir(exist_ok=True)
    pathlib.Path("__pycache__/test_existing.cpython-312-pytest-8.3.pyc").write_bytes(b"pyc-junk")
    pathlib.Path(".pytest_cache").mkdir(exist_ok=True)
    pathlib.Path(".pytest_cache/README.md").write_text("cache", encoding="utf-8")
    print(json.dumps({"type": "result", "subtype": "success", "is_error": False, "result": "done"}))
elif mode == "custom_state":
    assert os.environ.get("CUSTOM_URL") == "http://127.0.0.1:9999/v1", os.environ.get("CUSTOM_URL")
    assert os.environ.get("CUSTOM_KEY") == "tok-123"
    print(json.dumps({"result": "STATE_OK"}))
`
	if err := os.WriteFile(fakePy, []byte(fakeBody), 0o700); err != nil {
		t.Fatal(err)
	}
	fakeCmd := fakePy
	if runtime.GOOS == "windows" {
		fakeCmd = filepath.Join(tmp, "fake_cli.cmd")
		if err := os.WriteFile(fakeCmd, []byte("@echo off\r\n\""+pyBin+"\" \""+fakePy+"\" %*\r\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := os.WriteFile(fakePy, []byte("#!/usr/bin/env python3\n"+fakeBody), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 1) ClaudeCodePreset -> engineering/1 patch including new untracked file.
	claudeSpec := ClaudeCodePreset(PresetOptions{Binary: fakeCmd, Model: "claude-sonnet-4-6", MaxBudgetUSD: "0.25"})
	if claudeSpec.ExtraEnv["IS_SANDBOX"] != "1" {
		t.Fatalf("expected ClaudeCodePreset to set IS_SANDBOX=1 for root sandbox execution, got %+v", claudeSpec.ExtraEnv)
	}
	scriptSrc, err := RenderEntrypoint(claudeSpec)
	if err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(tmp, "claude_entry.py")
	if err := os.WriteFile(scriptPath, []byte(scriptSrc), 0o700); err != nil {
		t.Fatal(err)
	}
	box := &pythonScriptSandbox{
		t:         t,
		pythonBin: pyBin,
		script:    scriptPath,
		workspace: ws,
		taskJSON:  []byte(`{"domain":"engineering/1","input":"fix add","constraints":["protect-tests"]}`),
		gwJSON:    []byte(`{"base_url":"http://127.0.0.1:9999/v1","api_key":"tok-123"}`),
		extraEnv:  []string{"FAKE_MODE=claude_ok"},
	}
	obs, err := evalproc.RunAttempt(t.Context(), box, evalproc.Request{
		Protocol:    evalproc.Protocol,
		Attempt:     "att-claude-1",
		Input:       evalproc.Artifact{Type: "engineering/1", Path: "task.json"},
		OutputTypes: []string{"engineering.candidate/1"},
		TimeoutMS:   30000,
	})
	if err != nil || obs.Outcome != evalproc.OutcomeCompleted || obs.Digests["candidate.patch"] == "" {
		t.Fatalf("claude engineering run failed: obs=%+v err=%v", obs, err)
	}
	if strings.Contains(box.lastPatch, "__pycache__") || strings.Contains(box.lastPatch, ".pyc") || strings.Contains(box.lastPatch, ".pytest_cache") {
		t.Fatalf("candidate.patch leaked python cache artifacts: %s", box.lastPatch)
	}
	if !strings.Contains(box.lastPatch, "helper.py") || !strings.Contains(box.lastPatch, "calc.py") {
		t.Fatalf("candidate.patch missing expected edits: %s", box.lastPatch)
	}

	// 2) Fail-closed on non-zero CLI exit.
	box.extraEnv = []string{"FAKE_MODE=fail"}
	obsFail, err := evalproc.RunAttempt(t.Context(), box, evalproc.Request{
		Protocol:    evalproc.Protocol,
		Attempt:     "att-claude-fail",
		Input:       evalproc.Artifact{Type: "engineering/1", Path: "task.json"},
		OutputTypes: []string{"engineering.candidate/1"},
		TimeoutMS:   30000,
	})
	if err != nil || obsFail.Outcome != evalproc.OutcomeAbnormalExit {
		t.Fatalf("expected OutcomeAbnormalExit on CLI failure, got obs=%+v err=%v", obsFail, err)
	}

	// 3) Third-party Harness defined purely from JSON Spec (zero Go code).
	customRaw := `{"name":"third-party-cli","binary":"","protocol":"openai","base_url_suffix":"/v1","env_base_url":"CUSTOM_URL","env_api_key":"CUSTOM_KEY","result_format":"json-result"}`
	var customSpec Spec
	if err := json.Unmarshal([]byte(customRaw), &customSpec); err != nil {
		t.Fatal(err)
	}
	customSpec.Binary = fakeCmd
	customScriptSrc, err := RenderEntrypoint(customSpec)
	if err != nil {
		t.Fatal(err)
	}
	customScriptPath := filepath.Join(tmp, "custom_entry.py")
	if err := os.WriteFile(customScriptPath, []byte(customScriptSrc), 0o700); err != nil {
		t.Fatal(err)
	}
	customBox := &pythonScriptSandbox{
		t:         t,
		pythonBin: pyBin,
		script:    customScriptPath,
		workspace: ws,
		taskJSON:  []byte(`{"domain":"state/1","input":"emit STATE_OK"}`),
		gwJSON:    []byte(`{"base_url":"http://127.0.0.1:9999","api_key":"tok-123"}`),
		extraEnv:  []string{"FAKE_MODE=custom_state"},
	}
	obsCustom, err := evalproc.RunAttempt(t.Context(), customBox, evalproc.Request{
		Protocol:    evalproc.Protocol,
		Attempt:     "att-custom-1",
		Input:       evalproc.Artifact{Type: "state/1", Path: "task.json"},
		OutputTypes: []string{"state/1.out"},
		TimeoutMS:   30000,
	})
	if err != nil || obsCustom.Outcome != evalproc.OutcomeCompleted || obsCustom.Digests["state.txt"] == "" {
		t.Fatalf("custom JSON spec run failed: obs=%+v err=%v", obsCustom, err)
	}

	// 4) PiPreset with model writes ephemeral models.json (no plaintext token on disk) and passes --provider dfs-gateway.
	piFakePy := filepath.Join(tmp, "fake_pi.py")
	piFakeBody := `import json, os, pathlib, sys
assert sys.argv[1:3] == ["--provider", "dfs-gateway"], sys.argv
assert sys.argv[-2] == "-p", sys.argv
assert "--model" in sys.argv and "group/cheap-first" in sys.argv, sys.argv
agent_dir = pathlib.Path(os.environ["PI_CODING_AGENT_DIR"])
pathlib.Path(os.environ["DFS_AGENT_DIR_MARKER"]).write_text(str(agent_dir), encoding="utf-8")
models_raw = (agent_dir / "models.json").read_text(encoding="utf-8")
assert "tok-secret-pi" not in models_raw, "plaintext api key leaked into models.json"
m = json.loads(models_raw)["providers"]["dfs-gateway"]
assert m["baseUrl"] == "http://127.0.0.1:9999/v1", m
assert m["api"] == "openai-completions", m
assert m["apiKey"] == "$OPENAI_API_KEY", m
assert m["authHeader"] is True, m
assert m["models"] == [{"id": "group/cheap-first"}], m
assert os.environ["OPENAI_API_KEY"] == "tok-secret-pi"
pathlib.Path("calc.py").write_text("def add(a, b):\n    return a + b\n", encoding="utf-8")
print("ok")
`
	if err := os.WriteFile(piFakePy, []byte(piFakeBody), 0o700); err != nil {
		t.Fatal(err)
	}
	piFakeCmd := piFakePy
	if runtime.GOOS == "windows" {
		piFakeCmd = filepath.Join(tmp, "fake_pi.cmd")
		if err := os.WriteFile(piFakeCmd, []byte("@echo off\r\n\""+pyBin+"\" \""+piFakePy+"\" %*\r\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := os.WriteFile(piFakePy, []byte("#!/usr/bin/env python3\n"+piFakeBody), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	piSpec := PiPreset(PresetOptions{Binary: piFakeCmd, Model: "group/cheap-first"})
	piScriptSrc, err := RenderEntrypoint(piSpec)
	if err != nil {
		t.Fatal(err)
	}
	piScriptPath := filepath.Join(tmp, "pi_entry.py")
	if err := os.WriteFile(piScriptPath, []byte(piScriptSrc), 0o700); err != nil {
		t.Fatal(err)
	}
	agentDirMarker := filepath.Join(tmp, "pi_agent_dir.txt")
	piBox := &pythonScriptSandbox{
		t:         t,
		pythonBin: pyBin,
		script:    piScriptPath,
		workspace: ws,
		taskJSON:  []byte(`{"domain":"engineering/1","input":"fix add","constraints":["protect-tests"]}`),
		gwJSON:    []byte(`{"base_url":"http://127.0.0.1:9999","api_key":"tok-secret-pi"}`),
		extraEnv:  []string{"DFS_AGENT_DIR_MARKER=" + agentDirMarker},
	}
	obsPi, err := evalproc.RunAttempt(t.Context(), piBox, evalproc.Request{
		Protocol:    evalproc.Protocol,
		Attempt:     "att-pi-1",
		Input:       evalproc.Artifact{Type: "engineering/1", Path: "task.json"},
		OutputTypes: []string{"engineering.candidate/1"},
		TimeoutMS:   30000,
	})
	if err != nil || obsPi.Outcome != evalproc.OutcomeCompleted || obsPi.Digests["candidate.patch"] == "" {
		t.Fatalf("pi models.json run failed: obs=%+v err=%v", obsPi, err)
	}
	recordedDir, err := os.ReadFile(agentDirMarker)
	if err != nil {
		t.Fatalf("missing recorded PI_CODING_AGENT_DIR marker: %v", err)
	}
	if _, err := os.Stat(strings.TrimSpace(string(recordedDir))); !os.IsNotExist(err) {
		t.Fatalf("ephemeral PI_CODING_AGENT_DIR was not cleaned up: %q err=%v", string(recordedDir), err)
	}
}
