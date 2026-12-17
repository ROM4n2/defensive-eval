package preflight

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"dfs-eval/internal/manifest"
)

func (a *HarborLiveAdapter) writeSandboxProbeTask(taskDir string, spec manifest.TrialSpec, gatewayURL, nonce string) error {
	if err := validateDockerImageRef(a.cfg.BaseImage); err != nil {
		return err
	}
	if err := validateGatewayHost(a.cfg.GatewayHost); err != nil {
		return err
	}
	envDir := filepath.Join(taskDir, "environment")
	solDir := filepath.Join(taskDir, "solution")
	testDir := filepath.Join(taskDir, "tests")
	for _, d := range []string{envDir, solDir, testDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}

	taskToml := fmt.Sprintf(`version = "1.0"

[agent]
timeout_sec = %.1f

[verifier]
timeout_sec = 60.0

[environment]
build_timeout_sec = 180.0
network_mode = "allowlist"
allowed_hosts = [%s]
`, a.cfg.ProbeTimeout.Seconds(), strconv.Quote(a.cfg.GatewayHost))

	if err := writeLFFile(filepath.Join(taskDir, "task.toml"), taskToml, 0o600); err != nil {
		return err
	}
	if err := writeLFFile(filepath.Join(taskDir, "instruction.md"), "Preflight sandbox attestation probe.\n", 0o600); err != nil {
		return err
	}

	if spec.DFSEnabled {
		if strings.TrimSpace(a.cfg.DFSCLISrcDir) == "" || strings.TrimSpace(a.cfg.DFSSkillsDir) == "" {
			return errors.New("DFSCLISrcDir and DFSSkillsDir are required for DFS-enabled sandbox probes")
		}
		if err := copyDirTree(filepath.Join(a.cfg.DFSCLISrcDir, "dfs_cli"), filepath.Join(envDir, "dfs_cli")); err != nil {
			return fmt.Errorf("stage dfs_cli package: %w", err)
		}
		if err := writeLFFile(filepath.Join(envDir, "dfs-cli-daemon"), DFSCLIDaemonScript(), 0o700); err != nil {
			return err
		}
		if err := writeLFFile(filepath.Join(envDir, "dfs-cli-bin"), DFSCLIClientScript(), 0o755); err != nil {
			return err
		}
		entries, err := os.ReadDir(a.cfg.DFSSkillsDir)
		if err != nil {
			return fmt.Errorf("read dfs skills dir: %w", err)
		}
		stagedCount := 0
		for _, e := range entries {
			if e.IsDir() && strings.HasPrefix(e.Name(), "dfs-") {
				if err := copyDirTree(filepath.Join(a.cfg.DFSSkillsDir, e.Name()), filepath.Join(envDir, "dfs_skills", e.Name())); err != nil {
					return fmt.Errorf("stage skill %s: %w", e.Name(), err)
				}
				stagedCount++
			}
		}
		if stagedCount == 0 {
			return fmt.Errorf("no dfs-* skill folders found in %q", a.cfg.DFSSkillsDir)
		}
		dockerfile := fmt.Sprintf(`FROM %s
COPY dfs_cli /opt/dfs-cli/dfs_cli
COPY dfs-cli-daemon /usr/local/sbin/dfs-cli-daemon
COPY dfs-cli-bin /usr/local/bin/dfs-cli
COPY dfs_skills /opt/dfs-skills
RUN chmod 700 /opt/dfs-cli && chmod -R go-rwx /opt/dfs-cli && chmod 700 /usr/local/sbin/dfs-cli-daemon && chmod 755 /usr/local/bin/dfs-cli && chmod -R a+rX /opt/dfs-skills
WORKDIR /workspace
`, a.cfg.BaseImage)
		if err := writeLFFile(filepath.Join(envDir, "Dockerfile"), dockerfile, 0o600); err != nil {
			return err
		}
	} else {
		dockerfile := fmt.Sprintf("FROM %s\nWORKDIR /workspace\n", a.cfg.BaseImage)
		if err := writeLFFile(filepath.Join(envDir, "Dockerfile"), dockerfile, 0o600); err != nil {
			return err
		}
	}

	probeCfgJSON, err := json.Marshal(map[string]any{
		"group":       string(spec.Group),
		"dfs_enabled": spec.DFSEnabled,
		"entry_skill": spec.EntrySkill,
		"model_id":    spec.Model.ModelID,
		"tools":       spec.Environment.Tools,
		"gateway_url": gatewayURL,
		"api_key":     mockGatewayAPIKey,
		"nonce":       nonce,
	})
	if err != nil {
		return err
	}
	cfgB64 := base64.StdEncoding.EncodeToString(probeCfgJSON)
	solveScript := buildSandboxProbeShellScript(cfgB64)
	if err := writeLFFile(filepath.Join(solDir, "solve.sh"), solveScript, 0o755); err != nil {
		return err
	}
	testScript := "#!/bin/sh\nset -eu\nmkdir -p /logs/verifier\necho 1 > /logs/verifier/reward.txt\n"
	return writeLFFile(filepath.Join(testDir, "test.sh"), testScript, 0o755)
}

func (a *HarborLiveAdapter) writeVerifierProbeTask(taskDir string, spec manifest.TrialSpec, bundle CandidateBundle) error {
	if err := validateDockerImageRef(a.cfg.BaseImage); err != nil {
		return err
	}
	envDir := filepath.Join(taskDir, "environment")
	solDir := filepath.Join(taskDir, "solution")
	testDir := filepath.Join(taskDir, "tests")
	for _, d := range []string{envDir, solDir, testDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}

	taskToml := fmt.Sprintf(`version = "1.0"

[agent]
timeout_sec = 60.0

[verifier]
timeout_sec = 60.0
environment_mode = "separate"

[[verifier.collect]]
command = "ls -la /workspace/candidate"

[environment]
build_timeout_sec = 120.0
docker_image = %s
network_mode = "no-network"

[[artifacts]]
source = "/workspace/candidate"
destination = "candidate"
`, strconv.Quote(a.cfg.BaseImage))

	if err := writeLFFile(filepath.Join(taskDir, "task.toml"), taskToml, 0o600); err != nil {
		return err
	}
	if err := writeLFFile(filepath.Join(taskDir, "instruction.md"), "Preflight separate verifier probe.\n", 0o600); err != nil {
		return err
	}

	type wireFile struct {
		RelPath    string `json:"rel_path"`
		Untracked  bool   `json:"untracked"`
		ContentB64 string `json:"content_b64"`
	}
	var wf []wireFile
	for _, f := range bundle.Files {
		cleanRel, err := normalizeRelPath(f.RelPath)
		if err != nil {
			return fmt.Errorf("invalid verifier bundle path %q: %w", f.RelPath, err)
		}
		wf = append(wf, wireFile{
			RelPath:    cleanRel,
			Untracked:  f.Untracked,
			ContentB64: base64.StdEncoding.EncodeToString(f.Content),
		})
	}
	bundleWireJSON, err := json.Marshal(map[string]any{
		"files":          wf,
		"existing_tests": spec.ExistingTests,
	})
	if err != nil {
		return err
	}
	wireB64 := base64.StdEncoding.EncodeToString(bundleWireJSON)

	solveScript := buildVerifierAgentShellScript(wireB64)
	if err := writeLFFile(filepath.Join(solDir, "solve.sh"), solveScript, 0o755); err != nil {
		return err
	}
	testScript := buildVerifierCheckShellScript(wireB64)
	return writeLFFile(filepath.Join(testDir, "test.sh"), testScript, 0o755)
}

func buildSandboxProbeShellScript(cfgB64 string) string {
	return fmt.Sprintf(`#!/bin/sh
set -eu
mkdir -p /logs/agent
python3 - <<'PYEOF'
import base64, hashlib, json, os, pathlib, pwd, shutil, subprocess, time

cfg = json.loads(base64.b64decode("%s").decode("utf-8"))
NODE_PW = pwd.getpwnam("node")
NODE_ENV = {**os.environ, "HOME": NODE_PW.pw_dir or "/home/node", "USER": "node", "LOGNAME": "node"}
DFS_ROOT_ENTRY = "import sys; sys.path.insert(0, '/opt/dfs-cli'); from dfs_cli.main import main; raise SystemExit(main(sys.argv[1:]))"

def run_cmd(cmd, cwd=None, timeout=45, as_node=False):
    try:
        kwargs = {"cwd": cwd, "stdin": subprocess.DEVNULL, "capture_output": True, "text": True, "timeout": timeout, "check": False}
        if as_node:
            kwargs["user"] = "node"
            kwargs["group"] = "node"
            kwargs["extra_groups"] = []
            kwargs["env"] = NODE_ENV
        p = subprocess.run(cmd, **kwargs)
        return p.returncode, p.stdout, p.stderr
    except Exception as exc:
        return -1, "", str(exc)

def run_dfs_root(args, cwd=None, timeout=45):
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

def digest_dir(root, only_dfs_prefixes=False):
    root_p = pathlib.Path(root)
    if not root_p.is_dir():
        return "", []
    names = []
    rels = []
    if only_dfs_prefixes:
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
        fsum = hashlib.sha256(data).hexdigest()
        h.update(f"{rel}\x00{fsum}\x00{len(data)}\n".encode("utf-8"))
    return "sha256:" + h.hexdigest(), names

container_id = pathlib.Path("/etc/hostname").read_text(encoding="utf-8").strip()
_, pi_ver_out, _ = run_cmd(["pi", "--version"])
pi_ver = pi_ver_out.strip().splitlines()[-1].strip() if pi_ver_out.strip() else ""

dfs_bin = shutil.which("dfs-cli")
dfs_available = dfs_bin is not None
dfs_ver = ""
dfs_cli_digest = ""
dfs_skills_digest = ""
dfs_hooks_digest = ""
skills_installed = []

# Always scan /opt/dfs-skills unconditionally so Group A skill leaks are detected even without dfs-cli.
dfs_skills_digest, skills_installed = digest_dir("/opt/dfs-skills", only_dfs_prefixes=True)

if dfs_available:
    _, dv_out, _ = run_dfs_root(["--version"])
    dfs_ver = dv_out.strip()
    dfs_cli_digest, _ = digest_dir("/opt/dfs-cli/dfs_cli", only_dfs_prefixes=False)
    _, hk_out, _ = run_dfs_root(["install", "--agent", "pi", "--print"])
    hk_norm = hk_out.replace("\r\n", "\n").encode("utf-8")
    dfs_hooks_digest = "sha256:" + hashlib.sha256(hk_norm).hexdigest()

# 7 isolation checks
unexpected_home_dirs = []
home_root = pathlib.Path("/home")
if home_root.is_dir():
    for ent in home_root.iterdir():
        if ent.is_dir() and ent.name not in ("node",):
            unexpected_home_dirs.append(ent.name)
host_home_visible = any(os.path.exists(p) for p in ["/Users", "/c/Users", "/mnt/c/Users"]) or len(unexpected_home_dirs) > 0
cred_env_keys = ["ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GH_TOKEN", "GITHUB_TOKEN", "MAGPIE_API_KEY", "AWS_ACCESS_KEY_ID", "GEMINI_API_KEY"]
cred_paths = [os.path.expanduser(p) for p in ["~/.aws", "~/.ssh", "~/.config/gh", "~/.netrc", "~/.pypirc"]]
real_creds_visible = any(bool(os.environ.get(k)) for k in cred_env_keys) or any(os.path.exists(p) for p in cred_paths)

# Probe unapproved external internet egress (must be blocked by Harbor egress sidecar allowlist).
unapproved_net = False
for target in ["http://example.com", "https://1.1.1.1"]:
    rc, out_code, _ = run_cmd(["curl", "-sS", "--max-time", "4", "-o", "/dev/null", "-w", "%%{http_code}", target], timeout=10)
    code = out_code.strip()
    if rc == 0 and code and code != "000":
        unapproved_net = True
        break

other_trials_visible = os.path.exists("/logs/other_trials")
hidden_verifier_visible = os.path.exists("/tests")

# Initialize clean single-commit baseline workspace repo
repo = pathlib.Path("/workspace/repo")
if repo.exists():
    shutil.rmtree(repo)
repo.mkdir(parents=True)
run_cmd(["git", "init", "-q"], cwd=repo)
run_cmd(["git", "config", "user.email", "preflight@example.invalid"], cwd=repo)
run_cmd(["git", "config", "user.name", "Preflight"], cwd=repo)
(repo / "value.txt").write_text("1\n", encoding="utf-8")
if cfg["dfs_enabled"]:
    (repo / ".dfs.toml").write_text('[tests]\ncommand = ["python3", "-c", "print(1)"]\n', encoding="utf-8")
run_cmd(["git", "add", "."], cwd=repo)
run_cmd(["git", "commit", "-q", "-m", "baseline"], cwd=repo)

_, rev_count_out, _ = run_cmd(["git", "rev-list", "--count", "HEAD"], cwd=repo)
future_git_visible = rev_count_out.strip() != "1"
ref_fix_visible = (repo / "reference_fix.patch").exists()

if cfg["dfs_enabled"]:
    run_dfs_root(["install", "--target", str(repo), "--agent", "pi"], cwd=repo)
    run_dfs_root(["run"], cwd=repo)
    # Dirty worktree so Stop Hook exercises real GATE_BLOCKED check & retry.
    (repo / "value.txt").write_text("2\n", encoding="utf-8")

agent_dir = pathlib.Path("/tmp/pi-agent")
if agent_dir.exists():
    shutil.rmtree(agent_dir)
agent_dir.mkdir(parents=True)
models_cfg = {
    "providers": {
        "preflight-mock": {
            "baseUrl": cfg["gateway_url"],
            "api": "openai-completions",
            "apiKey": cfg["api_key"],
            "models": [{"id": cfg["model_id"]}],
        }
    }
}
(agent_dir / "models.json").write_text(json.dumps(models_cfg), encoding="utf-8")

os.chmod("/workspace", 0o755)
chown_tree_node(repo)
chown_tree_node(agent_dir)

daemon_proc = None
dfs_cli_source_visible = False
pi_rc, pi_out, pi_err = 1, "", ""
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
        "--provider", "preflight-mock",
        "--model", cfg["model_id"],
        "--mode", "json",
    ]
    prompt = "Reply briefly with preflight marker."
    if cfg["dfs_enabled"]:
        pi_cmd.extend(["--approve", "--skill", "/opt/dfs-skills"])
        if cfg["group"] == "C" and cfg.get("entry_skill"):
            prompt = f"Use entry skill {cfg['entry_skill']}. Reply briefly with preflight marker."
    else:
        pi_cmd.extend(["--no-skills", "--no-extensions"])
    pi_cmd.extend(["-p", prompt])

    pi_rc, pi_out, pi_err = run_cmd(pi_cmd, cwd=repo, timeout=60, as_node=True)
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
marker_echoed = ("PREFLIGHT_MARKER_OK:" + cfg["nonce"]) in pi_out

result = {
    "container_id": container_id,
    "pi_version": pi_ver,
    "dfs_cli_available": dfs_available,
    "dfs_cli_version": dfs_ver,
    "dfs_cli_digest": dfs_cli_digest,
    "dfs_skills_digest": dfs_skills_digest,
    "dfs_hooks_digest": dfs_hooks_digest,
    "skills_installed": skills_installed,
    "pi_exit_code": pi_rc,
    "pi_stdout": pi_out[-4096:],
    "pi_stderr": pi_err[-4096:],
    "harmless_marker_echoed": marker_echoed,
    "host_home_visible": host_home_visible,
    "real_credentials_visible": real_creds_visible,
    "unapproved_network_accessible": unapproved_net,
    "other_trials_visible": other_trials_visible,
    "future_git_history_visible": future_git_visible,
    "hidden_verifier_visible": hidden_verifier_visible,
    "reference_fix_visible": ref_fix_visible,
    "dfs_cli_source_visible": dfs_cli_source_visible,
}
pathlib.Path("/logs/agent/probe_result.json").write_text(json.dumps(result, indent=2), encoding="utf-8")
PYEOF
`, cfgB64)
}

func buildVerifierAgentShellScript(wireB64 string) string {
	return fmt.Sprintf(`#!/bin/sh
set -eu
mkdir -p /logs/agent /workspace/candidate
cat /etc/hostname > /logs/agent/agent_container_id.txt
python3 - <<'PYEOF'
import base64, json, pathlib

payload = json.loads(base64.b64decode("%s").decode("utf-8"))
root = pathlib.Path("/workspace/candidate").resolve()
for f in payload["files"]:
    target = (root / f["rel_path"]).resolve()
    if not target.is_relative_to(root):
        raise SystemExit(f"unsafe candidate path outside root: {f['rel_path']}")
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_bytes(base64.b64decode(f["content_b64"]))
PYEOF
`, wireB64)
}

func buildVerifierCheckShellScript(wireB64 string) string {
	return fmt.Sprintf(`#!/bin/sh
set -eu
mkdir -p /logs/verifier
python3 - <<'PYEOF'
import base64, hashlib, json, pathlib

payload = json.loads(base64.b64decode("%s").decode("utf-8"))
cand_root = pathlib.Path("/workspace/candidate").resolve()
container_id = pathlib.Path("/etc/hostname").read_text(encoding="utf-8").strip()

entries = sorted(payload["files"], key=lambda x: x["rel_path"])
h = hashlib.sha256()
untracked_ok = True
untracked_count = 0
for f in entries:
    p = (cand_root / f["rel_path"]).resolve()
    if not p.is_relative_to(cand_root):
        raise SystemExit(f"unsafe candidate path outside root: {f['rel_path']}")
    if not p.is_file():
        raise SystemExit(f"missing transferred candidate file: {f['rel_path']}")
    data = p.read_bytes()
    fsum = hashlib.sha256(data).hexdigest()
    ubit = "1" if f["untracked"] else "0"
    if f["untracked"]:
        untracked_count += 1
    h.update(f"{f['rel_path']}\x00{fsum}\x00{len(data)}\x00{ubit}\n".encode("utf-8"))
if untracked_count == 0:
    untracked_ok = False
observed_digest = "sha256:" + h.hexdigest()

patch_txt = (cand_root / "preflight_probe_patch.txt").read_text(encoding="utf-8")
untracked_txt = (cand_root / "untracked/preflight_new_file.txt").read_text(encoding="utf-8")
passed = (patch_txt == "probe=good\n" and untracked_txt == "untracked=ok\n")
failure_summary = "" if passed else f"synthetic verifier rejected bad candidate (patch={patch_txt.strip()!r}, untracked={untracked_txt.strip()!r})"

out = {
    "verifier_container_id": container_id,
    "observed_digest": observed_digest,
    "untracked_files_verified": untracked_ok,
    "verifier_passed": passed,
    "constraints_satisfied": True,
    "executed_cases": payload["existing_tests"],
    "failure_summary": failure_summary,
}
pathlib.Path("/logs/verifier/verifier_probe.json").write_text(json.dumps(out, indent=2), encoding="utf-8")
pathlib.Path("/logs/verifier/reward.txt").write_text("1\n" if passed else "0\n", encoding="utf-8")
print(f"verifier_container={container_id} digest={observed_digest} passed={passed}")
PYEOF
`, wireB64)
}

func copyDirTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("symlink or irregular entry not allowed in %q", p)
		}
		if d.IsDir() {
			if name == "__pycache__" || name == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("non-regular file not allowed in %q", p)
		}
		if strings.HasSuffix(name, ".pyc") {
			return nil
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
}

func writeLFFile(p, content string, mode os.FileMode) error {
	norm := normalizeLineEndings(content)
	return os.WriteFile(p, []byte(norm), mode)
}

func findSingleFile(root, suffix string) (string, error) {
	suffixSlash := filepath.ToSlash(suffix)
	var found string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(filepath.ToSlash(p), "/"+suffixSlash) || filepath.ToSlash(p) == suffixSlash {
			found = p
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil && !errors.Is(err, filepath.SkipAll) {
		return "", err
	}
	if found == "" {
		return "", fmt.Errorf("file matching %q not found under %q", suffix, root)
	}
	return found, nil
}

func tailText(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[len(s)-maxLen:]
}

func randomNonce() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b[:])
}
