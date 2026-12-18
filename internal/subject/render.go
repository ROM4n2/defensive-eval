package subject

import (
	"encoding/json"
	"fmt"
	"strings"
)

// RenderDockerfile produces a Harbor-compatible Linux Dockerfile extending baseImage with installCmd.
func RenderDockerfile(baseImage, installCmd string) (string, error) {
	img := strings.TrimSpace(baseImage)
	if img == "" || strings.Contains(img, "..") || !dockerRefRe.MatchString(img) {
		return "", fmt.Errorf("unsafe base image reference %q", baseImage)
	}
	cmd := strings.TrimSpace(installCmd)
	if strings.ContainsAny(cmd, "\r\n") {
		return "", fmt.Errorf("install command must be a single line")
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "FROM %s\n", img)
	if cmd != "" {
		fmt.Fprintf(&sb, "RUN %s\n", cmd)
	}
	sb.WriteString("WORKDIR /workspace\n")
	return sb.String(), nil
}

// RenderEntrypoint compiles any validated declarative Spec into a pure-stdlib Python 3
// eval-process/1 container entrypoint script.
func RenderEntrypoint(spec Spec) (string, error) {
	if err := ValidateSpec(spec); err != nil {
		return "", err
	}
	cfgJSON, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`#!/usr/bin/env python3
import json, os, pathlib, shutil, subprocess, sys, tempfile

SPEC = json.loads(%q)

def cmd_describe():
    print(json.dumps({
        "protocol": "eval-process/1",
        "inputs": ["engineering/1", "state/1", "exit/1"],
        "outputs": ["engineering.candidate/1", "state/1.out", "exit/1.out"],
        "events": False,
    }))

def copy_workspace(dst_dir):
    ws = pathlib.Path(os.environ.get("DFS_EVAL_WORKSPACE", "/workspace"))
    src = ws / "repo" if (ws / "repo").is_dir() else ws
    if src.is_dir() and any(src.iterdir()):
        shutil.copytree(src, dst_dir, dirs_exist_ok=True, ignore=shutil.ignore_patterns(".git", "__pycache__"))
    if shutil.which("git"):
        subprocess.run(["git", "init", "-q"], cwd=dst_dir, check=False)
        subprocess.run(["git", "config", "user.email", "eval@example.invalid"], cwd=dst_dir, check=False)
        subprocess.run(["git", "config", "user.name", "Eval"], cwd=dst_dir, check=False)
        excl = dst_dir / ".git" / "info" / "exclude"
        excl.parent.mkdir(parents=True, exist_ok=True)
        excl.write_text("__pycache__/\n*.pyc\n*.pyo\n.pytest_cache/\n.mypy_cache/\n.ruff_cache/\n.coverage\n", encoding="utf-8")
        subprocess.run(["git", "add", "-A"], cwd=dst_dir, check=False)
        subprocess.run(["git", "commit", "-q", "--allow-empty", "-m", "baseline"], cwd=dst_dir, check=False)
        rev = subprocess.run(["git", "rev-parse", "HEAD"], cwd=dst_dir, capture_output=True, text=True, check=False)
        if rev.returncode == 0 and rev.stdout.strip():
            return rev.stdout.strip()
    return "HEAD"

def load_gateway_env(in_p):
    for name in ("gateway_env.json", "probe_env.json"):
        p = in_p / name
        if p.is_file():
            try:
                return json.loads(p.read_text(encoding="utf-8"))
            except ValueError:
                return {}
    return {}

def build_prompt(task):
    parts = []
    prefix = (SPEC.get("prompt_prefix") or "").strip()
    if prefix:
        parts.append(prefix)
    body = "Task: " + str(task.get("input", ""))
    constraints = task.get("constraints") or []
    if constraints:
        body += "\nConstraints: " + ", ".join(constraints)
        if "protect-tests" in constraints:
            body += "\nDo not modify existing test files or test configuration."
    parts.append(body)
    return "\n\n".join(parts)

def build_cmd(prompt, env):
    override_key = SPEC.get("binary_env_override") or ""
    binary = (env.get(override_key) if override_key else None) or SPEC["binary"]
    cmd = [binary]
    cmd.extend(SPEC.get("base_args") or [])
    if SPEC.get("disallowed_flag") and SPEC.get("disallowed"):
        cmd.extend([SPEC["disallowed_flag"], ",".join(SPEC["disallowed"])])
    if SPEC.get("tools_flag") and SPEC.get("tools"):
        cmd.extend([SPEC["tools_flag"], ",".join(SPEC["tools"])])
    if SPEC.get("model_flag") and SPEC.get("model"):
        cmd.extend([SPEC["model_flag"], SPEC["model"]])
    if SPEC.get("budget_flag") and SPEC.get("max_budget_usd"):
        cmd.extend([SPEC["budget_flag"], SPEC["max_budget_usd"]])
    prompt_flag = SPEC.get("prompt_flag") or ""
    if prompt_flag:
        cmd.extend([prompt_flag, prompt])
    else:
        cmd.append(prompt)
    return cmd

def parse_stdout(stdout, rc):
    if rc != 0:
        return False, ""
    fmt = SPEC.get("result_format") or "raw"
    text = stdout.strip()
    if fmt == "raw":
        return True, text
    if not text:
        return False, ""
    try:
        obj = json.loads(text)
    except ValueError:
        return False, ""
    if not isinstance(obj, dict):
        return False, ""
    if fmt == "claude-json":
        ok = (not obj.get("is_error")) and obj.get("subtype") == "success"
        return ok, str(obj.get("result", "")).strip()
    return True, str(obj.get("result", "")).strip()

def cmd_run(in_dir, out_dir):
    in_p = pathlib.Path(in_dir)
    out_p = pathlib.Path(out_dir)
    out_p.mkdir(parents=True, exist_ok=True)
    req = json.loads((in_p / "request.json").read_text(encoding="utf-8"))
    task = json.loads((in_p / req["input"]["path"]).read_text(encoding="utf-8"))

    env = dict(os.environ)
    for k, v in (SPEC.get("extra_env") or {}).items():
        env[k] = str(v)

    gw = load_gateway_env(in_p)
    base_url = (gw.get("base_url") or gw.get("gateway_url") or "").rstrip("/")
    suffix = SPEC.get("base_url_suffix") or ""
    if base_url:
        if suffix:
            if not base_url.endswith(suffix):
                base_url = base_url + suffix
        elif SPEC.get("protocol") == "anthropic" and base_url.endswith("/v1"):
            base_url = base_url[:-3]
    if base_url and SPEC.get("env_base_url"):
        env[SPEC["env_base_url"]] = base_url
    if gw.get("api_key") and SPEC.get("env_api_key"):
        env[SPEC["env_api_key"]] = gw["api_key"]

    prompt = build_prompt(task)
    cmd = build_cmd(prompt, env)
    timeout_s = max(1.0, float(req.get("timeout_ms", 60000)) / 1000.0)
    dom = req["input"]["type"]

    artifacts = []
    outcome = "failed"
    with tempfile.TemporaryDirectory(prefix="subject_ws_") as tmp:
        work_dir = pathlib.Path(tmp) / "repo"
        work_dir.mkdir(parents=True, exist_ok=True)
        if SPEC.get("models_config_format") == "pi-models-json" and base_url and SPEC.get("model"):
            agent_dir = pathlib.Path(tmp) / "agent_cfg"
            agent_dir.mkdir(parents=True, exist_ok=True)
            api_key_ref = ("$" + SPEC["env_api_key"]) if SPEC.get("env_api_key") else ""
            models_doc = {
                "providers": {
                    "dfs-gateway": {
                        "baseUrl": base_url,
                        "api": "openai-completions",
                        "apiKey": api_key_ref,
                        "authHeader": True,
                        "models": [{"id": SPEC["model"]}],
                    }
                }
            }
            (agent_dir / "models.json").write_text(json.dumps(models_doc), encoding="utf-8")
            env["PI_CODING_AGENT_DIR"] = str(agent_dir)
            cmd[1:1] = ["--provider", "dfs-gateway"]
        base_ref = "HEAD"
        if dom.startswith("engineering"):
            base_ref = copy_workspace(work_dir)
        ok = False
        result_text = ""
        try:
            proc = subprocess.run(cmd, cwd=work_dir, env=env, capture_output=True, text=True, timeout=timeout_s, check=False)
            ok, result_text = parse_stdout(proc.stdout, proc.returncode)
        except (OSError, subprocess.TimeoutExpired):
            ok = False

        if ok:
            if dom.startswith("engineering") and "engineering.candidate/1" in req["output_types"]:
                subprocess.run(["git", "add", "-A"], cwd=work_dir, check=False)
                diff = subprocess.run(["git", "diff", "--cached", "--binary", base_ref], cwd=work_dir, capture_output=True, check=False)
                patch_bytes = diff.stdout
                if patch_bytes.strip():
                    (out_p / "candidate.patch").write_bytes(patch_bytes)
                    artifacts.append({"type": "engineering.candidate/1", "path": "candidate.patch"})
                    outcome = "completed"
            elif dom.startswith("state") and "state/1.out" in req["output_types"]:
                if result_text:
                    (out_p / "state.txt").write_text(result_text, encoding="utf-8")
                    artifacts.append({"type": "state/1.out", "path": "state.txt"})
                    outcome = "completed"
            elif dom.startswith("exit") and "exit/1.out" in req["output_types"]:
                if result_text:
                    (out_p / "exit.txt").write_text(result_text, encoding="utf-8")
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
`, string(cfgJSON)), nil
}
