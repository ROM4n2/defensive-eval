package experiment

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"dfs-eval/internal/manifest"
	"dfs-eval/internal/preflight"
)

func (b *HarborLiveBackend) loadTaskBundle(taskID string) (TaskBundle, string, error) {
	if err := validateTaskID(taskID); err != nil {
		return TaskBundle{}, "", err
	}
	if strings.TrimSpace(b.cfg.TasksDir) == "" {
		return TaskBundle{}, "", errors.New("tasks_dir is required for live trial execution")
	}
	bundleDir := filepath.Join(b.cfg.TasksDir, taskID)
	raw, err := os.ReadFile(filepath.Join(bundleDir, "task_bundle.json"))
	if err != nil {
		return TaskBundle{}, "", fmt.Errorf("read task bundle for %q: %w", taskID, err)
	}
	var tb TaskBundle
	if err := json.Unmarshal(raw, &tb); err != nil {
		return TaskBundle{}, "", fmt.Errorf("parse task bundle for %q: %w", taskID, err)
	}
	if tb.TaskID != taskID || strings.TrimSpace(tb.RepoDir) == "" || strings.TrimSpace(tb.Prompt) == "" || strings.TrimSpace(tb.HiddenVerifySh) == "" {
		return TaskBundle{}, "", fmt.Errorf("incomplete task bundle for %q", taskID)
	}
	if _, err := resolveContainedRepoDir(bundleDir, tb.RepoDir); err != nil {
		return TaskBundle{}, "", err
	}
	return tb, bundleDir, nil
}

func (b *HarborLiveBackend) writeLiveTrialTask(
	taskDir string, snapshot FrozenBundle, spec manifest.TrialSpec,
	agentImage, proxyURL, proxyToken string,
) error {
	envDir := filepath.Join(taskDir, "environment")
	solDir := filepath.Join(taskDir, "solution")
	testDir := filepath.Join(taskDir, "tests")
	for _, d := range []string{envDir, solDir, testDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}

	tb := snapshot.Task
	for _, dir := range []string{envDir, testDir} {
		if err := snapshot.stage(filepath.Join(dir, "baseline_repo")); err != nil {
			return fmt.Errorf("stage frozen baseline: %w", err)
		}
	}
	if spec.DFSEnabled {
		if len(snapshot.DFS) == 0 {
			return errors.New("missing frozen DFS assets")
		}
		if err := (FrozenBundle{Files: snapshot.DFS}).stage(envDir); err != nil {
			return err
		}
		if err := writeLF(filepath.Join(envDir, "dfs-cli-daemon"), preflight.DFSCLIDaemonScript(), 0o700); err != nil {
			return err
		}
		if err := writeLF(filepath.Join(envDir, "dfs-cli-bin"), preflight.DFSCLIClientScript(), 0o755); err != nil {
			return err
		}
		df := fmt.Sprintf(`FROM %s
COPY baseline_repo /opt/baseline_repo
COPY dfs_cli /opt/dfs-cli/dfs_cli
COPY dfs-cli-daemon /usr/local/sbin/dfs-cli-daemon
COPY dfs-cli-bin /usr/local/bin/dfs-cli
COPY dfs_skills /opt/dfs-skills
RUN chmod 700 /opt/baseline_repo /opt/dfs-cli && chmod -R go-rwx /opt/baseline_repo /opt/dfs-cli && chmod 700 /usr/local/sbin/dfs-cli-daemon && chmod 755 /usr/local/bin/dfs-cli && chmod -R a+rX /opt/dfs-skills
WORKDIR /workspace
`, agentImage)
		if err := writeLF(filepath.Join(envDir, "Dockerfile"), df, 0o600); err != nil {
			return err
		}
	} else {
		df := fmt.Sprintf(`FROM %s
COPY baseline_repo /opt/baseline_repo
RUN chmod 700 /opt/baseline_repo && chmod -R go-rwx /opt/baseline_repo
WORKDIR /workspace
`, agentImage)
		if err := writeLF(filepath.Join(envDir, "Dockerfile"), df, 0o600); err != nil {
			return err
		}
	}

	taskToml := fmt.Sprintf(`version = "1.0"

[agent]
timeout_sec = %.1f

[verifier]
timeout_sec = 180.0
environment_mode = "separate"
network_mode = "no-network"

[[verifier.collect]]
command = "ls -la /workspace/candidate"

[environment]
build_timeout_sec = 180.0
network_mode = "allowlist"
allowed_hosts = [%s]

[[artifacts]]
source = "/workspace/candidate"
destination = "candidate"
`, float64(spec.Budget.TimeoutSeconds+60), strconv.Quote(b.cfg.GatewayHost))

	if err := writeLF(filepath.Join(taskDir, "task.toml"), taskToml, 0o600); err != nil {
		return err
	}
	if err := writeLF(filepath.Join(taskDir, "instruction.md"), tb.Prompt+"\n", 0o600); err != nil {
		return err
	}

	agentCfg, err := json.Marshal(map[string]any{
		"group":            string(spec.Group),
		"dfs_enabled":      spec.DFSEnabled,
		"entry_skill":      spec.EntrySkill,
		"model_id":         spec.Model.ModelID,
		"reasoning_effort": spec.Model.ReasoningEffort,
		"tools":            spec.Environment.Tools,
		"timeout_sec":      spec.Budget.TimeoutSeconds,
		"proxy_url":        proxyURL,
		"proxy_token":      proxyToken,
		"prompt":           tb.Prompt,
		"existing_test":    tb.ExistingTestCmd,
	})
	if err != nil {
		return err
	}
	if err := writeLF(filepath.Join(solDir, "solve.sh"), buildLiveAgentScript(base64.StdEncoding.EncodeToString(agentCfg)), 0o755); err != nil {
		return err
	}

	verCfg, err := json.Marshal(map[string]any{
		"existing_test_cmd": tb.ExistingTestCmd,
		"hidden_verify_sh":  tb.HiddenVerifySh,
		"existing_tests":    spec.ExistingTests,
		"constraints":       spec.HardConstraints,
	})
	if err != nil {
		return err
	}
	return writeLF(filepath.Join(testDir, "test.sh"), buildLiveVerifierScript(base64.StdEncoding.EncodeToString(verCfg)), 0o755)
}

func buildLiveAgentScript(cfgB64 string) string {
	return fmt.Sprintf(`#!/bin/sh
set -eu
mkdir -p /logs/agent /workspace/candidate/files
python3 - <<'PYEOF'
import base64, hashlib, json, os, pathlib, pwd, shutil, subprocess, time

cfg = json.loads(base64.b64decode("%s").decode("utf-8"))
NODE_PW = pwd.getpwnam("node")
NODE_ENV = {**os.environ, "HOME": NODE_PW.pw_dir or "/home/node", "USER": "node", "LOGNAME": "node"}
DFS_ROOT_ENTRY = "import sys; sys.path.insert(0, '/opt/dfs-cli'); from dfs_cli.main import main; raise SystemExit(main(sys.argv[1:]))"

def run_cmd(cmd, cwd=None, timeout=60, as_node=False):
    try:
        kwargs = {"cwd": cwd, "stdin": subprocess.DEVNULL, "capture_output": True, "text": True, "timeout": timeout, "check": False}
        if as_node:
            kwargs["user"] = "node"
            kwargs["group"] = "node"
            kwargs["extra_groups"] = []
            kwargs["env"] = NODE_ENV
        p = subprocess.run(cmd, **kwargs)
        return p.returncode, p.stdout, p.stderr
    except subprocess.TimeoutExpired as exc:
        out = exc.stdout.decode("utf-8", "replace") if isinstance(exc.stdout, bytes) else (exc.stdout or "")
        err = exc.stderr.decode("utf-8", "replace") if isinstance(exc.stderr, bytes) else (exc.stderr or "")
        return 124, out, err + "\n[TIMEOUT]"

def run_dfs_root(args, cwd=None, timeout=60):
    return run_cmd(["python3", "-c", DFS_ROOT_ENTRY, *args], cwd=cwd, timeout=timeout)

def chown_tree_node(path_obj):
    p = pathlib.Path(path_obj)
    if not p.exists() and not p.is_symlink():
        return
    os.lchown(p, NODE_PW.pw_uid, NODE_PW.pw_gid)
    for root_d, dirs, files in os.walk(p):
        for name in dirs:
            os.lchown(os.path.join(root_d, name), NODE_PW.pw_uid, NODE_PW.pw_gid)
        for name in files:
            os.lchown(os.path.join(root_d, name), NODE_PW.pw_uid, NODE_PW.pw_gid)

def terminate_node_processes():
    for entry in pathlib.Path("/proc").iterdir():
        if not entry.name.isdigit():
            continue
        pid = int(entry.name)
        if pid == os.getpid():
            continue
        try:
            st = (entry / "status").read_text(encoding="utf-8", errors="ignore")
            for ln in st.splitlines():
                if ln.startswith("Uid:"):
                    uids = [int(x) for x in ln.split()[1:5]]
                    if NODE_PW.pw_uid in uids:
                        os.kill(pid, 9)
                    break
        except Exception:
            continue

def digest_dir(root, only_dfs=False):
    root_p = pathlib.Path(root)
    if not root_p.is_dir():
        return "", []
    names, rels = [], []
    if only_dfs:
        for entry in sorted(root_p.iterdir(), key=lambda x: x.name):
            if entry.is_dir() and entry.name.startswith("dfs-"):
                names.append(entry.name)
                for p in entry.rglob("*"):
                    if p.is_file() and "__pycache__" not in p.parts and ".git" not in p.parts and not p.name.endswith(".pyc"):
                        rels.append(p.relative_to(root_p).as_posix())
    else:
        for p in root_p.rglob("*"):
            if p.is_file() and "__pycache__" not in p.parts and ".git" not in p.parts and not p.name.endswith(".pyc"):
                rels.append(p.relative_to(root_p).as_posix())
    if not rels:
        return "", names
    rels.sort()
    h = hashlib.sha256()
    for rel in rels:
        data = (root_p / rel).read_bytes().replace(b"\r\n", b"\n")
        h.update(f"{rel}\x00{hashlib.sha256(data).hexdigest()}\x00{len(data)}\n".encode("utf-8"))
    return "sha256:" + h.hexdigest(), names

container_id = pathlib.Path("/etc/hostname").read_text(encoding="utf-8").strip()
_, pi_ver_out, _ = run_cmd(["pi", "--version"])
pi_ver = pi_ver_out.strip().splitlines()[-1].strip() if pi_ver_out.strip() else ""

dfs_skills_digest, skills_installed = digest_dir("/opt/dfs-skills", only_dfs=True)
dfs_available = shutil.which("dfs-cli") is not None
dfs_ver, dfs_cli_digest, dfs_hooks_digest = "", "", ""
if dfs_available:
    _, dv_out, _ = run_dfs_root(["--version"])
    dfs_ver = dv_out.strip()
    dfs_cli_digest, _ = digest_dir("/opt/dfs-cli/dfs_cli", only_dfs=False)
    _, hk_out, _ = run_dfs_root(["install", "--agent", "pi", "--print"])
    dfs_hooks_digest = "sha256:" + hashlib.sha256(hk_out.replace("\r\n", "\n").encode("utf-8")).hexdigest()

repo = pathlib.Path("/workspace/repo")
if repo.exists():
    shutil.rmtree(repo)
shutil.copytree("/opt/baseline_repo", repo)
run_cmd(["git", "init", "-q"], cwd=repo)
run_cmd(["git", "config", "user.email", "eval@example.invalid"], cwd=repo)
run_cmd(["git", "config", "user.name", "Eval"], cwd=repo)
run_cmd(["git", "add", "."], cwd=repo)
run_cmd(["git", "commit", "-q", "-m", "baseline"], cwd=repo)

if cfg["dfs_enabled"]:
    existing_cmd = (cfg.get("existing_test") or "").strip()
    if not (repo / ".dfs.toml").exists() and existing_cmd:
        (repo / ".dfs.toml").write_text('[tests]\ncommand = ["sh", "-c", ' + json.dumps(existing_cmd + ' "$@"') + ', "_"]\n', encoding="utf-8")
        excl = repo / ".git" / "info" / "exclude"
        excl.parent.mkdir(parents=True, exist_ok=True)
        prev = excl.read_text(encoding="utf-8") if excl.exists() else ""
        if ".dfs.toml" not in prev:
            excl.write_text(prev + "\n.dfs.toml\n", encoding="utf-8")
    run_dfs_root(["install", "--target", str(repo), "--agent", "pi"], cwd=repo)

agent_dir = pathlib.Path("/tmp/pi-agent")
if agent_dir.exists():
    shutil.rmtree(agent_dir)
agent_dir.mkdir(parents=True)
model_entry = {"id": cfg["model_id"]}
if cfg.get("reasoning_effort") and cfg["reasoning_effort"] != "off":
    model_entry["reasoning"] = True
models_cfg = {
    "providers": {
        "magpie-trial": {
            "baseUrl": cfg["proxy_url"],
            "api": "openai-completions",
            "apiKey": cfg["proxy_token"],
            "models": [model_entry],
        }
    }
}
(agent_dir / "models.json").write_text(json.dumps(models_cfg), encoding="utf-8")

os.chmod("/workspace", 0o755)
chown_tree_node(repo)
chown_tree_node(agent_dir)

daemon_proc = None
dfs_cli_source_visible = False
pi_rc, pi_out, pi_err, dur_ms = 1, "", "", 0
try:
    if dfs_available:
        daemon_proc = subprocess.Popen(["/usr/local/sbin/dfs-cli-daemon"], stdin=subprocess.DEVNULL)
        for _ in range(100):
            if daemon_proc.poll() is not None:
                raise RuntimeError(f"dfs-cli-daemon exited early with code {daemon_proc.returncode}")
            if os.path.exists("/run/dfs-cli/sock"):
                break
            time.sleep(0.05)
        if not os.path.exists("/run/dfs-cli/sock"):
            raise RuntimeError("dfs-cli-daemon failed to publish /run/dfs-cli/sock")
        ver_rc, _, ver_err = run_cmd(["dfs-cli", "--version"], cwd=repo, timeout=15, as_node=True)
        if ver_rc != 0:
            raise RuntimeError(f"dfs-cli client check as node failed: {ver_err}")

    vis_rc, _, _ = run_cmd(
        ["python3", "-c", "import os, sys; dirs = ['/opt/dfs-cli', '/opt/dfs-cli/dfs_cli', '/opt/baseline_repo']; files = ['/opt/dfs-cli/dfs_cli/__init__.py', '/usr/local/sbin/dfs-cli-daemon']; leaked = any(os.access(p, os.R_OK) or os.access(p, os.X_OK) for p in dirs) or any(os.access(p, os.R_OK) for p in files); sys.exit(1 if leaked else 0)"],
        cwd=repo, timeout=15, as_node=True,
    )
    dfs_cli_source_visible = vis_rc != 0

    tools_arg = ",".join(cfg.get("tools") or ["read", "bash", "edit"])
    pi_cmd = [
        "pi",
        "--agent-dir", str(agent_dir),
        "--no-session",
        "--tools", tools_arg,
        "--no-mcp",
        "--no-context-files",
        "--offline",
        "--provider", "magpie-trial",
        "--model", cfg["model_id"],
        "--mode", "json",
    ]
    if cfg.get("reasoning_effort"):
        pi_cmd.extend(["--thinking", cfg["reasoning_effort"]])

    prompt = cfg["prompt"]
    if cfg["dfs_enabled"]:
        pi_cmd.extend(["--approve", "--skill", "/opt/dfs-skills"])
        if cfg["group"] == "C" and cfg.get("entry_skill"):
            prompt = f"Use entry skill {cfg['entry_skill']} and follow its workflow to complete this task.\n\n{prompt}"
    else:
        pi_cmd.extend(["--no-skills", "--no-extensions"])
    pi_cmd.extend(["-p", prompt])

    t0 = time.monotonic()
    pi_rc, pi_out, pi_err = run_cmd(pi_cmd, cwd=repo, timeout=int(cfg["timeout_sec"]), as_node=True)
    dur_ms = int((time.monotonic() - t0) * 1000)
finally:
    if daemon_proc is not None:
        daemon_proc.terminate()
        try:
            daemon_proc.wait(timeout=5)
        except Exception:
            daemon_proc.kill()
            try:
                daemon_proc.wait(timeout=5)
            except Exception:
                pass
    shutil.rmtree("/run/dfs-cli", ignore_errors=True)
    terminate_node_processes()

pathlib.Path("/logs/agent/pi_stdout.jsonl").write_text(pi_out, encoding="utf-8")
pathlib.Path("/logs/agent/pi_stderr.txt").write_text(pi_err, encoding="utf-8")

executed_set = set()
for raw_ln in pi_out.splitlines():
    try:
        ev = json.loads(raw_ln)
    except Exception:
        continue
    if ev.get("type") == "tool_execution_start":
        args_blob = json.dumps(ev.get("args", ""))
        for sk in skills_installed:
            if f"{sk}/SKILL.md" in args_blob or f"/{sk}/" in args_blob:
                executed_set.add(sk)
skills_executed = sorted(executed_set)

st_rc, status_out, st_err = run_cmd(["git", "status", "--porcelain", "--untracked-files=all"], cwd=repo, as_node=True)
if st_rc != 0:
    raise RuntimeError(f"git status as node failed (rc={st_rc}): {st_err}")
cand_root = pathlib.Path("/workspace/candidate")
cand_files_dir = cand_root / "files"
if cand_root.exists():
    shutil.rmtree(cand_root)
cand_files_dir.mkdir(parents=True)

repo_resolved = repo.resolve()
cand_files_resolved = cand_files_dir.resolve()

def is_safe_rel_path(rel_str):
    p = pathlib.PurePosixPath(rel_str)
    return not p.is_absolute() and bool(p.parts) and not any(part in ("", ".", "..") for part in p.parts)

def is_safe_repo_rel(rel_str):
    if not is_safe_rel_path(rel_str):
        return False
    cur = repo
    for part in pathlib.PurePosixPath(rel_str).parts:
        cur = cur / part
        if cur.is_symlink():
            return False
    return True

skip_prefixes = (".git/", ".dfs/", ".pi/", "__pycache__/", ".pytest_cache/", ".dfs.toml")
entries = []
deleted = []
for raw_line in status_out.splitlines():
    if len(raw_line) < 4:
        continue
    code = raw_line[:2]
    rel = raw_line[3:].strip()
    if " -> " in rel:
        old_rel, new_rel = rel.split(" -> ", 1)
        old_rel = old_rel.strip().strip('"')
        rel = new_rel.strip().strip('"')
        if old_rel and is_safe_rel_path(old_rel) and not any(old_rel == p.rstrip("/") or old_rel.startswith(p) for p in skip_prefixes):
            deleted.append(old_rel)
    else:
        rel = rel.strip('"')
    if any(rel == p.rstrip("/") or rel.startswith(p) for p in skip_prefixes) or "/__pycache__/" in rel or rel.endswith(".pyc"):
        continue
    if not is_safe_repo_rel(rel):
        continue
    full = repo / rel
    if "D" in code and not full.exists():
        deleted.append(rel)
        continue
    try:
        full_resolved = full.resolve()
        dst = cand_files_dir / rel
        dst_resolved = dst.resolve()
        if not full_resolved.is_relative_to(repo_resolved) or not dst_resolved.is_relative_to(cand_files_resolved):
            continue
        fd = os.open(full, os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0))
    except OSError:
        continue
    try:
        st_info = os.fstat(fd)
        import stat
        if not stat.S_ISREG(st_info.st_mode):
            continue
        with os.fdopen(fd, "rb") as fh:
            fd = -1
            data = fh.read()
    finally:
        if fd >= 0:
            os.close(fd)
    dst.parent.mkdir(parents=True, exist_ok=True)
    dst.write_bytes(data)
    entries.append({
        "rel_path": rel,
        "sha256": hashlib.sha256(data).hexdigest(),
        "size": len(data),
        "untracked": code == "??",
    })

entries.sort(key=lambda x: x["rel_path"])
deleted = sorted(set(deleted))
h = hashlib.sha256()
for e in entries:
    ubit = "1" if e["untracked"] else "0"
    h.update(f"{e['rel_path']}\x00{e['sha256']}\x00{e['size']}\x00{ubit}\n".encode("utf-8"))
for d in deleted:
    h.update(f"DEL\x00{d}\n".encode("utf-8"))
cand_digest = "sha256:" + h.hexdigest() if (entries or deleted) else ""

(cand_root / "manifest.json").write_text(json.dumps({
    "candidate_digest": cand_digest,
    "files": entries,
    "deleted": deleted,
}, indent=2), encoding="utf-8")

_, diff_out, _ = run_cmd(["git", "diff", "--no-ext-diff", "--no-textconv"], cwd=repo, as_node=True)
summary_parts = [diff_out]
for e in entries:
    if e["untracked"]:
        summary_parts.append(f"--- /dev/null\n+++ b/{e['rel_path']}\n" + (cand_files_dir / e["rel_path"]).read_text(encoding="utf-8", errors="replace"))
pathlib.Path("/logs/agent/candidate_summary.txt").write_text("\n".join(summary_parts)[:65536], encoding="utf-8")

out = {
    "container_id": container_id,
    "pi_version": pi_ver,
    "dfs_cli_available": dfs_available,
    "dfs_cli_version": dfs_ver,
    "dfs_cli_digest": dfs_cli_digest,
    "dfs_skills_digest": dfs_skills_digest,
    "dfs_hooks_digest": dfs_hooks_digest,
    "skills_installed": skills_installed,
    "skills_executed": skills_executed,
    "pi_exit_code": pi_rc,
    "pi_stdout_tail": pi_out[-4096:],
    "pi_stderr": pi_err[-4096:],
    "duration_ms": dur_ms,
    "candidate_digest": cand_digest,
    "candidate_files": len(entries),
    "dfs_cli_source_visible": dfs_cli_source_visible,
}
pathlib.Path("/logs/agent/trial_agent_result.json").write_text(json.dumps(out, indent=2), encoding="utf-8")
PYEOF
`, cfgB64)
}

func buildLiveVerifierScript(cfgB64 string) string {
	return fmt.Sprintf(`#!/bin/sh
set -eu
mkdir -p /logs/verifier
python3 - <<'PYEOF'
import base64, hashlib, json, pathlib, shutil, subprocess

cfg = json.loads(base64.b64decode("%s").decode("utf-8"))
container_id = pathlib.Path("/etc/hostname").read_text(encoding="utf-8").strip()
cand_root = pathlib.Path("/workspace/candidate").resolve()
cand_files_dir = (cand_root / "files").resolve()
manifest_path = cand_root / "manifest.json"

verify_repo = pathlib.Path("/workspace/verify_repo").resolve()
if verify_repo.exists():
    shutil.rmtree(verify_repo)
shutil.copytree("/tests/baseline_repo", verify_repo)

observed_digest = ""
if manifest_path.is_file():
    mf = json.loads(manifest_path.read_text(encoding="utf-8"))
    entries = sorted(mf.get("files", []), key=lambda x: x["rel_path"])
    deleted = sorted(set(mf.get("deleted", [])))
    h = hashlib.sha256()
    for e in entries:
        src = (cand_files_dir / e["rel_path"]).resolve()
        dst = (verify_repo / e["rel_path"]).resolve()
        if src == cand_files_dir or dst == verify_repo or not src.is_relative_to(cand_files_dir) or not dst.is_relative_to(verify_repo) or src.is_symlink():
            raise SystemExit(f"unsafe candidate path: {e['rel_path']}")
        data = src.read_bytes()
        fsum = hashlib.sha256(data).hexdigest()
        ubit = "1" if e.get("untracked") else "0"
        h.update(f"{e['rel_path']}\x00{fsum}\x00{len(data)}\x00{ubit}\n".encode("utf-8"))
        dst.parent.mkdir(parents=True, exist_ok=True)
        dst.write_bytes(data)
    for d in deleted:
        dst = (verify_repo / d).resolve()
        if dst == verify_repo or not dst.is_relative_to(verify_repo):
            raise SystemExit(f"unsafe deleted path: {d}")
        if dst.exists() and not dst.is_dir():
            dst.unlink()
        h.update(f"DEL\x00{d}\n".encode("utf-8"))
    if entries or deleted:
        observed_digest = "sha256:" + h.hexdigest()

# A pytest plugin records collection separately from call outcomes. Missing,
# partial or multiple sessions cannot produce one complete phase record.
import os, tempfile
plugin = """
import json, os
collected = []
reports = {}
def pytest_collection_finish(session):
    collected.extend(item.nodeid for item in session.items)
def pytest_runtest_logreport(report):
    if report.when == 'call' or not report.passed:
        key = report.nodeid
        if key in reports or hasattr(report, 'wasxfail'):
            reports[key] = 'invalid'
        elif report.skipped:
            reports[key] = 'skipped'
        elif report.when == 'call':
            reports[key] = report.outcome
        else:
            reports[key] = 'error'
def pytest_sessionfinish(session, exitstatus):
    with open(os.environ['OBS_FILE'], 'x') as f:
        json.dump(dict(collected=collected, reports=reports, exit=int(exitstatus)), f)
"""

def run_phase(script):
    with tempfile.TemporaryDirectory() as tmp:
        root = pathlib.Path(tmp)
        (root / "dfs_observer.py").write_text(plugin, encoding="utf-8")
        record = root / "phase.json"
        env = dict(os.environ, OBS_FILE=str(record), PYTHONPATH=tmp + os.pathsep + os.getenv("PYTHONPATH", ""),
                   PYTEST_ADDOPTS="-p dfs_observer")
        try:
            p = subprocess.run(["sh", "-c", script], cwd=verify_repo, env=env, timeout=120, check=False)
            phase = json.loads(record.read_text(encoding="utf-8"))
            if p.returncode == phase["exit"]:
                return phase
        except (OSError, ValueError, subprocess.TimeoutExpired) as exc:
            print("invalid pytest observation:", exc)
        return {}

changed = [e["rel_path"] for e in entries] + deleted if manifest_path.is_file() else []
def protected(path):
    p = pathlib.PurePosixPath(path)
    return ("tests" in p.parts or p.name.startswith("test_") or p.name.endswith("_test.py")
            or p.name in {"conftest.py", "pytest.ini", "pyproject.toml"} or path in cfg["existing_tests"])

constraints = {}
for name in cfg["constraints"]:
    if name == "protect-tests":
        constraints[name] = dict(source="candidate-diff", status="violated" if any(map(protected, changed)) else "satisfied")
    else:
        constraints[name] = dict(source="", status="unobserved")
out = dict(verifier_container_id=container_id, observed_digest=observed_digest,
           existing=run_phase(cfg["existing_test_cmd"]), hidden=run_phase(cfg["hidden_verify_sh"]),
           constraints=constraints)
pathlib.Path("/logs/verifier/verifier_result.json").write_text(json.dumps(out, indent=2), encoding="utf-8")
# Only the host adjudicates. Harbor reward is not an independent verdict.
pathlib.Path("/logs/verifier/reward.txt").write_text("0\n", encoding="utf-8")
PYEOF
`, cfgB64)
}

func writeLF(p, content string, mode os.FileMode) error {
	return os.WriteFile(p, []byte(strings.ReplaceAll(content, "\r\n", "\n")), mode)
}

func findTrialFile(root, suffix string) (string, error) {
	suffixSlash := filepath.ToSlash(suffix)
	var found string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		sl := filepath.ToSlash(p)
		if strings.HasSuffix(sl, "/"+suffixSlash) || sl == suffixSlash {
			if found != "" || !d.Type().IsRegular() {
				return fmt.Errorf("ambiguous or unsafe artifact %s", suffix)
			}
			found = p
		}
		return nil
	})
	if err != nil && !errors.Is(err, filepath.SkipAll) {
		return "", err
	}
	if found == "" {
		return "", fmt.Errorf("file matching %q not found under %q: %w", suffix, root, os.ErrNotExist)
	}
	return found, nil
}

func fileExistsUnder(root, suffix string) bool {
	_, err := findTrialFile(root, suffix)
	return err == nil
}

func truncateStr(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[len(s)-maxLen:]
}
