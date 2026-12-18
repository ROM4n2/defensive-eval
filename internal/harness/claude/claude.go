package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing/fstest"
	"time"

	"dfs-eval/internal/core"
	"dfs-eval/internal/runner"
)

var (
	dockerRefRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,255}$`)
	defaultTools   = []string{"Bash", "Edit", "Read", "Write", "Glob", "Grep"}
	defaultDisable = []string{"WebSearch", "WebFetch"}
)

type Config struct {
	ClaudeBin    string
	ExtraEnv     []string
	GitBin       string
	Model        string
	BaseURL      string
	APIKey       string
	MaxBudgetUSD string
	Tools        []string
	AllowedTools []string
	Disallowed   []string
	BaselineRepo string
	WorkRoot     string
	PromptPrefix string
}

type ContainerOptions struct {
	ClaudeBin    string
	Model        string
	MaxBudgetUSD string
	Tools        []string
	Disallowed   []string
}

type ParsedResult struct {
	Success    bool    `json:"-"`
	Type       string  `json:"type"`
	Subtype    string  `json:"subtype"`
	IsError    bool    `json:"is_error"`
	Result     string  `json:"result"`
	DurationMS int64   `json:"duration_ms"`
	CostUSD    float64 `json:"total_cost_usd"`
}

func BuildCapabilities() runner.Capabilities {
	return runner.Capabilities{
		Protocol: "eval-process/1",
		Inputs:   []string{"engineering/1", "state/1", "exit/1"},
		Outputs:  []string{"engineering.candidate/1", "state/1.out", "exit/1.out"},
		Events:   false,
	}
}

func (c Config) BuildCommand(req runner.Request, task core.Task) (args []string, env []string, prompt string, err error) {
	if strings.TrimSpace(req.Attempt) == "" || strings.TrimSpace(req.Input.Type) == "" || req.TimeoutMS < 1 {
		return nil, nil, "", errors.New("invalid eval-process/1 request for claude harness")
	}
	if strings.TrimSpace(task.Input) == "" {
		return nil, nil, "", errors.New("empty task input")
	}
	prompt = buildPrompt(task, c.PromptPrefix)

	args = append(args,
		"-p", prompt,
		"--bare",
		"--output-format", "json",
		"--no-session-persistence",
		"--dangerously-skip-permissions",
	)
	disallowed := c.Disallowed
	if len(disallowed) == 0 {
		disallowed = defaultDisable
	}
	if len(disallowed) > 0 {
		args = append(args, "--disallowedTools", strings.Join(disallowed, ","))
	}
	tools := c.Tools
	if len(tools) == 0 {
		tools = defaultTools
	}
	if len(tools) > 0 {
		args = append(args, "--tools", strings.Join(tools, ","))
	}
	if len(c.AllowedTools) > 0 {
		args = append(args, "--allowedTools", strings.Join(c.AllowedTools, ","))
	}
	if m := strings.TrimSpace(c.Model); m != "" {
		args = append(args, "--model", m)
	}
	if b := strings.TrimSpace(c.MaxBudgetUSD); b != "" {
		args = append(args, "--max-budget-usd", b)
	}

	env = append(env, c.ExtraEnv...)
	if u := strings.TrimSpace(c.BaseURL); u != "" {
		env = append(env, "ANTHROPIC_BASE_URL="+u)
	}
	if k := strings.TrimSpace(c.APIKey); k != "" {
		env = append(env, "ANTHROPIC_API_KEY="+k)
	}
	return args, env, prompt, nil
}

func buildPrompt(task core.Task, prefix string) string {
	var sb strings.Builder
	if strings.TrimSpace(prefix) != "" {
		sb.WriteString(strings.TrimSpace(prefix))
		sb.WriteString("\n\n")
	}
	sb.WriteString("Task: ")
	sb.WriteString(task.Input)
	if len(task.Constraints) > 0 {
		sb.WriteString("\nConstraints: ")
		sb.WriteString(strings.Join(task.Constraints, ", "))
		if slices.Contains(task.Constraints, "protect-tests") {
			sb.WriteString("\nDo not modify existing test files or test configuration.")
		}
	}
	return sb.String()
}

func ParseClaudeJSON(raw []byte, exitCode int) (ParsedResult, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ParsedResult{}, errors.New("empty claude json output")
	}
	var res ParsedResult
	if err := json.Unmarshal(trimmed, &res); err != nil {
		return ParsedResult{}, fmt.Errorf("decode claude json: %w", err)
	}
	if exitCode != 0 {
		return res, fmt.Errorf("claude exited with status %d", exitCode)
	}
	if res.IsError || res.Subtype != "success" {
		return res, fmt.Errorf("claude non-success outcome: subtype=%q is_error=%v", res.Subtype, res.IsError)
	}
	res.Success = true
	return res, nil
}

// SandboxDockerfile renders a Harbor-compatible Linux Dockerfile adding Claude Code without an oracle channel.
func SandboxDockerfile(baseImage string) (string, error) {
	img := strings.TrimSpace(baseImage)
	if img == "" || strings.Contains(img, "..") || !dockerRefRe.MatchString(img) {
		return "", fmt.Errorf("unsafe base image reference %q", baseImage)
	}
	return fmt.Sprintf(`FROM %s
RUN node -v && npm -v && git --version && npm install -g @anthropic-ai/claude-code && claude --version
WORKDIR /workspace
`, img), nil
}

// ContainerEntrypointScript generates a pure-stdlib Python 3 eval-process/1 entrypoint for Harbor containers.
func ContainerEntrypointScript(opts ContainerOptions) string {
	cfgJSON, _ := json.Marshal(map[string]any{
		"claude_bin":     firstNonEmpty(opts.ClaudeBin, "claude"),
		"model":          strings.TrimSpace(opts.Model),
		"max_budget_usd": strings.TrimSpace(opts.MaxBudgetUSD),
		"tools":          nonEmptySlice(opts.Tools, defaultTools),
		"disallowed":     nonEmptySlice(opts.Disallowed, defaultDisable),
	})
	return fmt.Sprintf(`#!/usr/bin/env python3
import json, os, pathlib, shutil, subprocess, sys, tempfile

CFG = json.loads(%q)

def cmd_describe():
    print(json.dumps({
        "protocol": "eval-process/1",
        "inputs": ["engineering/1", "state/1", "exit/1"],
        "outputs": ["engineering.candidate/1", "state/1.out", "exit/1.out"],
        "events": False,
    }))

def copy_workspace(dst_dir):
    ws = pathlib.Path("/workspace")
    src = ws / "repo" if (ws / "repo").is_dir() else ws
    if src.is_dir() and any(src.iterdir()):
        shutil.copytree(src, dst_dir, dirs_exist_ok=True, ignore=shutil.ignore_patterns(".git", "__pycache__"))
    if shutil.which("git"):
        subprocess.run(["git", "init", "-q"], cwd=dst_dir, check=False)
        subprocess.run(["git", "config", "user.email", "eval@example.invalid"], cwd=dst_dir, check=False)
        subprocess.run(["git", "config", "user.name", "Eval"], cwd=dst_dir, check=False)
        subprocess.run(["git", "add", "-A"], cwd=dst_dir, check=False)
        subprocess.run(["git", "commit", "-q", "--allow-empty", "-m", "baseline"], cwd=dst_dir, check=False)

def cmd_run(in_dir, out_dir):
    in_p = pathlib.Path(in_dir)
    out_p = pathlib.Path(out_dir)
    out_p.mkdir(parents=True, exist_ok=True)
    req = json.loads((in_p / "request.json").read_text(encoding="utf-8"))
    inp_rel = req["input"]["path"]
    task = json.loads((in_p / inp_rel).read_text(encoding="utf-8"))

    env = dict(os.environ)
    probe_p = in_p / "probe_env.json"
    if probe_p.is_file():
        probe = json.loads(probe_p.read_text(encoding="utf-8"))
        if probe.get("gateway_url"):
            env["ANTHROPIC_BASE_URL"] = probe["gateway_url"]
        if probe.get("api_key"):
            env["ANTHROPIC_API_KEY"] = probe["api_key"]

    prompt = "Task: " + str(task.get("input", ""))
    constraints = task.get("constraints") or []
    if constraints:
        prompt += "\nConstraints: " + ", ".join(constraints)
        if "protect-tests" in constraints:
            prompt += "\nDo not modify existing test files or test configuration."

    claude_bin = env.get("DFS_EVAL_CLAUDE_BIN") or CFG["claude_bin"]
    cmd = [
        claude_bin, "-p", prompt,
        "--bare", "--output-format", "json",
        "--no-session-persistence", "--dangerously-skip-permissions",
    ]
    if CFG.get("disallowed"):
        cmd.extend(["--disallowedTools", ",".join(CFG["disallowed"])])
    if CFG.get("tools"):
        cmd.extend(["--tools", ",".join(CFG["tools"])])
    if CFG.get("model"):
        cmd.extend(["--model", CFG["model"]])
    if CFG.get("max_budget_usd"):
        cmd.extend(["--max-budget-usd", CFG["max_budget_usd"]])

    timeout_s = max(1.0, float(req.get("timeout_ms", 60000)) / 1000.0)
    dom = req["input"]["type"]
    artifacts = []
    outcome = "failed"
    with tempfile.TemporaryDirectory(prefix="claude_ws_") as tmp:
        work_dir = pathlib.Path(tmp) / "repo"
        work_dir.mkdir(parents=True, exist_ok=True)
        if dom.startswith("engineering"):
            copy_workspace(work_dir)
        parsed = {}
        ok = False
        try:
            proc = subprocess.run(cmd, cwd=work_dir, env=env, capture_output=True, text=True, timeout=timeout_s, check=False)
            if proc.returncode == 0 and proc.stdout.strip():
                try:
                    raw_obj = json.loads(proc.stdout.strip())
                    if isinstance(raw_obj, dict):
                        parsed = raw_obj
                        ok = (not parsed.get("is_error")) and parsed.get("subtype") == "success"
                except ValueError:
                    ok = False
        except (OSError, subprocess.TimeoutExpired):
            ok = False
        if ok:
            if dom.startswith("engineering") and "engineering.candidate/1" in req["output_types"]:
                subprocess.run(["git", "add", "-A"], cwd=work_dir, check=False)
                diff = subprocess.run(["git", "diff", "--cached", "--binary", "HEAD"], cwd=work_dir, capture_output=True, check=False)
                patch_bytes = diff.stdout
                if patch_bytes.strip():
                    (out_p / "candidate.patch").write_bytes(patch_bytes)
                    artifacts.append({"type": "engineering.candidate/1", "path": "candidate.patch"})
                    outcome = "completed"
            elif dom.startswith("state") and "state/1.out" in req["output_types"]:
                val = str(parsed.get("result", "")).strip()
                if val:
                    (out_p / "state.txt").write_text(val, encoding="utf-8")
                    artifacts.append({"type": "state/1.out", "path": "state.txt"})
                    outcome = "completed"
            elif dom.startswith("exit") and "exit/1.out" in req["output_types"]:
                val = str(parsed.get("result", "")).strip()
                if val:
                    (out_p / "exit.txt").write_text(val, encoding="utf-8")
                    artifacts.append({"type": "exit/1.out", "path": "exit.txt"})
                    outcome = "completed"

    (out_p / "result.json").write_text(json.dumps({
        "protocol": "eval-process/1",
        "attempt": req["attempt"],
        "outcome": outcome,
        "artifacts": artifacts,
    }), encoding="utf-8")

if __name__ == "__main__":
    if len(sys.argv) >= 2 and sys.argv[1] == "describe":
        cmd_describe()
    elif len(sys.argv) >= 4 and sys.argv[1] == "run":
        cmd_run(sys.argv[2], sys.argv[3])
    else:
        raise SystemExit(2)
`, string(cfgJSON))
}

type Sandbox struct {
	cfg       Config
	mu        sync.Mutex
	lastFiles map[string][]byte
}

func NewSandbox(cfg Config) *Sandbox {
	if strings.TrimSpace(cfg.ClaudeBin) == "" {
		cfg.ClaudeBin = "claude"
	}
	if strings.TrimSpace(cfg.GitBin) == "" {
		cfg.GitBin = "git"
	}
	return &Sandbox{cfg: cfg}
}

func (s *Sandbox) Describe(context.Context) ([]byte, error) {
	return json.Marshal(BuildCapabilities())
}

func (s *Sandbox) Verified() runner.Capabilities {
	return BuildCapabilities()
}

func (s *Sandbox) ArtifactBytes(path string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.lastFiles[path]
	return slices.Clone(b), ok
}

func (s *Sandbox) Launch(ctx context.Context, rawReq []byte) (runner.Capture, error) {
	var req runner.Request
	if err := json.Unmarshal(rawReq, &req); err != nil {
		return runner.Capture{}, err
	}
	task := core.Task{Domain: req.Input.Type, Input: req.Input.Path}
	if extRaw, ok := req.Extensions["dfs.task_json"]; ok {
		if err := json.Unmarshal(extRaw, &task); err != nil {
			return runner.Capture{}, fmt.Errorf("invalid dfs.task_json: %w", err)
		}
	}
	args, env, _, err := s.cfg.BuildCommand(req, task)
	if err != nil {
		return runner.Capture{}, err
	}

	workRoot, err := os.MkdirTemp(s.cfg.WorkRoot, "dfs-claude-ws-*")
	if err != nil {
		return runner.Capture{}, err
	}
	defer func() {
		// Retry lightly on Windows to tolerate brief handle release after subprocess exit.
		for i := 0; i < 10; i++ {
			if os.RemoveAll(workRoot) == nil {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
	}()

	repoDir := filepath.Join(workRoot, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		return runner.Capture{}, err
	}
	if strings.HasPrefix(req.Input.Type, "engineering") {
		if err := stageGitBaseline(ctx, s.cfg.GitBin, s.cfg.BaselineRepo, repoDir); err != nil {
			return runner.Capture{}, err
		}
	}

	cmd := exec.CommandContext(ctx, s.cfg.ClaudeBin, args...)
	cmd.Dir = repoDir
	if len(env) > 0 {
		cmd.Env = mergeEnv(os.Environ(), env)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return runner.Capture{Signal: runner.OutcomeTimeout}, nil
		}
		return runner.Capture{Signal: runner.OutcomeCancelled}, nil
	}
	exitCode := 0
	if runErr != nil {
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			exitCode = ee.ExitCode()
		} else {
			return runner.Capture{}, fmt.Errorf("launch claude failed (%s): %w", stderr.String(), runErr)
		}
	}

	parsed, parseErr := ParseClaudeJSON(stdout.Bytes(), exitCode)
	files := make(map[string][]byte)
	var arts []runner.Artifact
	outcome := "failed"

	if parseErr == nil && parsed.Success {
		switch {
		case strings.HasPrefix(req.Input.Type, "engineering") && slices.Contains(req.OutputTypes, "engineering.candidate/1"):
			patch, pErr := extractGitDiff(ctx, s.cfg.GitBin, repoDir)
			if pErr == nil && len(bytes.TrimSpace(patch)) > 0 {
				files["candidate.patch"] = patch
				arts = append(arts, runner.Artifact{Type: "engineering.candidate/1", Path: "candidate.patch"})
				outcome = "completed"
			}
		case strings.HasPrefix(req.Input.Type, "state") && slices.Contains(req.OutputTypes, "state/1.out"):
			val := strings.TrimSpace(parsed.Result)
			if val != "" {
				files["state.txt"] = []byte(val)
				arts = append(arts, runner.Artifact{Type: "state/1.out", Path: "state.txt"})
				outcome = "completed"
			}
		case strings.HasPrefix(req.Input.Type, "exit") && slices.Contains(req.OutputTypes, "exit/1.out"):
			val := strings.TrimSpace(parsed.Result)
			if val != "" {
				files["exit.txt"] = []byte(val)
				arts = append(arts, runner.Artifact{Type: "exit/1.out", Path: "exit.txt"})
				outcome = "completed"
			}
		}
	}

	if arts == nil {
		arts = []runner.Artifact{}
	}
	resRaw, err := json.Marshal(map[string]any{
		"protocol":  "eval-process/1",
		"attempt":   req.Attempt,
		"outcome":   outcome,
		"artifacts": arts,
	})
	if err != nil {
		return runner.Capture{}, err
	}
	files["result.json"] = resRaw

	memFS := make(fstest.MapFS, len(files))
	stored := make(map[string][]byte, len(files))
	for name, content := range files {
		cp := slices.Clone(content)
		memFS[name] = &fstest.MapFile{Data: cp, Mode: 0o600}
		stored[name] = cp
	}
	s.mu.Lock()
	s.lastFiles = stored
	s.mu.Unlock()
	return runner.Capture{Files: memFS}, nil
}

func stageGitBaseline(ctx context.Context, gitBin, srcDir, dstDir string) error {
	if strings.TrimSpace(srcDir) != "" {
		if err := copyCleanTree(srcDir, dstDir); err != nil {
			return err
		}
	}
	for _, gitArgs := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "eval@example.invalid"},
		{"config", "user.name", "Eval"},
		{"add", "-A"},
		{"commit", "-q", "--allow-empty", "-m", "baseline"},
	} {
		if out, err := runGit(ctx, gitBin, dstDir, gitArgs...); err != nil {
			return fmt.Errorf("git %v failed: %v (%s)", gitArgs, err, out)
		}
	}
	return nil
}

func extractGitDiff(ctx context.Context, gitBin, repoDir string) ([]byte, error) {
	if _, err := runGit(ctx, gitBin, repoDir, "add", "-A"); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, gitBin, "diff", "--cached", "--binary", "HEAD")
	cmd.Dir = repoDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git diff: %v (%s)", err, stderr.String())
	}
	return stdout.Bytes(), nil
}

func runGit(ctx context.Context, gitBin, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, gitBin, args...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

func copyCleanTree(srcRoot, dstRoot string) error {
	return filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == ".git" || d.Name() == "__pycache__" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		inF, err := os.Open(path)
		if err != nil {
			return err
		}
		defer inF.Close()
		outF, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(outF, inF)
		return errors.Join(copyErr, outF.Close())
	})
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func nonEmptySlice(s, fallback []string) []string {
	if len(s) > 0 {
		return s
	}
	return fallback
}

func mergeEnv(base, overrides []string) []string {
	overrideKeys := make(map[string]bool, len(overrides))
	for _, entry := range overrides {
		if k, _, ok := strings.Cut(entry, "="); ok {
			overrideKeys[k] = true
		}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok && overrideKeys[k] {
			continue
		}
		out = append(out, entry)
	}
	return append(out, overrides...)
}
