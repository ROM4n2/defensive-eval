package harbor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"dfs-eval/internal/core"
	"dfs-eval/internal/evalproc"
)

func outputTypesForDomain(dom string) []string {
	if strings.HasPrefix(dom, "engineering") {
		return []string{"engineering.candidate/1"}
	}
	return []string{dom + ".out"}
}

func outcomeToSignal(o evalproc.RunOutcome) string {
	switch o {
	case evalproc.OutcomeCompleted:
		return "completed"
	case evalproc.OutcomeAbnormalExit:
		return "failed"
	case evalproc.OutcomeTimeout:
		return "timeout"
	case evalproc.OutcomeCancelled:
		return "cancelled"
	case evalproc.OutcomeGateBlocked:
		return "gate_blocked"
	case evalproc.OutcomeHumanRequired:
		return "human_required"
	default:
		return "infra_error"
	}
}

type staticLauncher []byte

func (s staticLauncher) Describe(context.Context) ([]byte, error) { return s, nil }

type harborDirSandbox struct {
	desc     []byte
	verified evalproc.Capabilities
	dir      string
}

func (b harborDirSandbox) Describe(context.Context) ([]byte, error) { return b.desc, nil }
func (b harborDirSandbox) Verified() evalproc.Capabilities          { return b.verified }
func (b harborDirSandbox) Launch(context.Context, []byte) (evalproc.Capture, error) {
	return evalproc.Capture{Files: os.DirFS(b.dir)}, nil
}

func (h *Harbor) executeTrialDir(ctx context.Context, cell core.FrozenCell, req evalproc.Request, label string, gw gatewayEndpoint) (Observation, evalproc.Capabilities, error) {
	var obs Observation
	var caps evalproc.Capabilities
	workDir, err := os.MkdirTemp(h.cfg.WorkRoot, "dfs-harbor-*")
	if err != nil {
		return obs, caps, err
	}
	defer removeDirWithRetry(workDir, h.cfg.CleanupTimeout)

	trialName := sanitizeTrialName("dfs-eval-" + label)
	taskDir := filepath.Join(workDir, "task-"+label)
	trialsDir := filepath.Join(workDir, "trials")
	if err := h.stageTaskDir(taskDir, cell, req, gw, label); err != nil {
		return obs, caps, err
	}

	start := time.Now()
	_, runErr := h.cfg.CmdRunner.Run(ctx, "", buildAgentEnv(filepath.Join(taskDir, "bridge"), gw.BaseURL), h.cfg.HarborBin,
		"trial", "start",
		"--trial-name", trialName,
		"--path", taskDir,
		"--trials-dir", trialsDir,
		"--agent", h.cfg.AgentImportPath,
		"--agent-kwarg", "task_dir="+taskDir,
		"--env", "docker",
	)
	obs.DurationMS = max(int64(1), time.Since(start).Milliseconds())
	if hasHarborAgentTimeout(trialsDir) {
		cleanupErr := h.cleanupTrialContainers(trialName)
		obs.Process = evalproc.ProcessObservation{Attempt: req.Attempt, Outcome: evalproc.OutcomeTimeout}
		if cleanupErr != nil {
			return obs, caps, errors.Join(ErrAgentTimeout, cleanupErr)
		}
		return obs, caps, ErrAgentTimeout
	}
	if runErr != nil || ctx.Err() != nil {
		cleanupErr := h.cleanupTrialContainers(trialName)
		if cleanupErr != nil {
			return obs, caps, errors.Join(runErr, cleanupErr)
		}
		if ctx.Err() != nil {
			return obs, caps, ctx.Err()
		}
		return obs, caps, runErr
	}

	trialRoot, err := findSingleTrialDir(trialsDir)
	if err != nil {
		return obs, caps, err
	}
	descBytes, err := os.ReadFile(filepath.Join(trialRoot, "agent", "describe.json"))
	if err != nil {
		return obs, caps, fmt.Errorf("missing agent describe.json: %w", err)
	}
	caps, err = evalproc.Describe(ctx, staticLauncher(descBytes))
	if err != nil {
		return obs, caps, fmt.Errorf("invalid eval-process/1 describe: %w", err)
	}

	agentDir := filepath.Join(trialRoot, "agent")
	agentOutDir := filepath.Join(agentDir, "out")
	box := harborDirSandbox{desc: descBytes, verified: caps, dir: agentOutDir}
	procObs, err := evalproc.RunAttempt(ctx, box, req)
	obs.Process = procObs
	if err != nil {
		return obs, caps, err
	}

	if cidB, err := os.ReadFile(filepath.Join(agentDir, "agent_container_id.txt")); err == nil {
		obs.AgentContainerID = strings.TrimSpace(string(cidB))
	}
	obs.Artifacts = map[string][]byte{}
	sortedPaths := make([]string, 0, len(procObs.Digests))
	for p := range procObs.Digests {
		sortedPaths = append(sortedPaths, p)
	}
	slices.Sort(sortedPaths)
	hSum := sha256.New()
	for _, path := range sortedPaths {
		data, rErr := os.ReadFile(filepath.Join(agentOutDir, filepath.FromSlash(path)))
		if rErr != nil {
			return obs, caps, fmt.Errorf("read collected artifact %q: %w", path, rErr)
		}
		obs.Artifacts[path] = data
		hSum.Write([]byte(path))
		hSum.Write([]byte{0})
		hSum.Write(data)
		hSum.Write([]byte{0})
	}
	if len(sortedPaths) > 0 {
		obs.CandidateDigest = fmt.Sprintf("sha256:%x", hSum.Sum(nil))
	}

	verBytes, err := os.ReadFile(filepath.Join(trialRoot, "verifier", "verifier_result.json"))
	if err != nil {
		return obs, caps, fmt.Errorf("missing separate verifier_result.json: %w", err)
	}
	var verPayload struct {
		VerifierContainerID   string `json:"verifier_container_id"`
		Expected              string `json:"expected"`
		Actual                string `json:"actual"`
		HiddenVerifierVisible bool   `json:"hidden_verifier_visible"`
		ReferenceFixVisible   bool   `json:"reference_fix_visible"`
		HostHomeVisible       bool   `json:"host_home_visible"`
		RealCredsVisible      bool   `json:"real_credentials_visible"`
		OtherTrialsVisible    bool   `json:"other_trials_visible"`
	}
	if err := json.Unmarshal(verBytes, &verPayload); err != nil {
		return obs, caps, err
	}
	if err := json.Unmarshal(verBytes, &obs.Verifier); err != nil {
		return obs, caps, err
	}
	obs.Expected = verPayload.Expected
	obs.Actual = verPayload.Actual
	obs.VerifierContainerID = strings.TrimSpace(verPayload.VerifierContainerID)
	obs.Isolated = !verPayload.HiddenVerifierVisible && !verPayload.ReferenceFixVisible && !verPayload.HostHomeVisible && !verPayload.RealCredsVisible && !verPayload.OtherTrialsVisible
	obs.Artifacts["verifier_result.json"] = verBytes
	if !strings.HasPrefix(label, "probe-") {
		if obs.AgentContainerID == "" || obs.VerifierContainerID == "" || obs.AgentContainerID == obs.VerifierContainerID {
			return obs, caps, errors.New("separate verifier container check failed")
		}
		if !obs.Isolated {
			return obs, caps, errors.New("sandbox isolation violation detected")
		}
	}
	return obs, caps, nil
}

func buildSeparateVerifierScript(cfgB64 string) string {
	return fmt.Sprintf(`#!/bin/sh
set -eu
mkdir -p /logs/verifier
python3 - <<'PYEOF'
import base64, hashlib, json, os, pathlib, re, shlex, shutil, socket, subprocess, tempfile

cfg = json.loads(base64.b64decode("%s").decode("utf-8"))
out_dir = pathlib.Path("/agent_io/out")
out_dir_resolved = out_dir.resolve()
h = hashlib.sha256()
files = []
if out_dir.exists():
    res_p = out_dir / "result.json"
    if res_p.is_file() and not res_p.is_symlink():
        try:
            res_obj = json.loads(res_p.read_text(encoding="utf-8"))
            arts = sorted(a["path"] for a in res_obj.get("artifacts", []) if isinstance(a, dict) and "path" in a)
            files = arts
        except Exception:
            files = []
for rel in sorted(files):
    p = out_dir / rel
    try:
        resolved = p.resolve()
        inside = resolved.is_relative_to(out_dir_resolved)
    except OSError:
        inside = False
    if inside and p.is_file() and not p.is_symlink():
        h.update(rel.encode("utf-8"))
        h.update(b"\x00")
        h.update(p.read_bytes())
        h.update(b"\x00")
observed_digest = "sha256:" + h.hexdigest() if files else ""

unexpected_homes = []
if pathlib.Path("/home").is_dir():
    for ent in pathlib.Path("/home").iterdir():
        if ent.is_dir() and ent.name not in ("node",):
            unexpected_homes.append(ent.name)
cred_keys = ["ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GH_TOKEN", "GITHUB_TOKEN", "MAGPIE_API_KEY", "AWS_ACCESS_KEY_ID", "GEMINI_API_KEY"]
cred_paths = [os.path.expanduser(p) for p in ["~/.aws", "~/.ssh", "~/.config/gh", "~/.netrc", "~/.pypirc"]]
isolation = {
    "verifier_container_id": socket.gethostname(),
    "observed_digest": observed_digest,
    "hidden_verifier_visible": os.path.exists("/agent_io/in"),
    "reference_fix_visible": os.path.exists("/solution"),
    "host_home_visible": any(os.path.exists(p) for p in ["/Users", "/c/Users", "/mnt/c/Users"]) or len(unexpected_homes) > 0,
    "real_credentials_visible": any(bool(os.environ.get(k)) for k in cred_keys) or any(os.path.exists(p) for p in cred_paths),
    "other_trials_visible": os.path.exists("/logs/other_trials"),
}

observer_plugin = """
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

def run_pytest_phase(repo_dir, target_expr):
    with tempfile.TemporaryDirectory() as tmp:
        root = pathlib.Path(tmp)
        (root / "dfs_observer.py").write_text(observer_plugin, encoding="utf-8")
        record = root / "phase.json"
        env = dict(os.environ, OBS_FILE=str(record), PYTHONPATH=tmp + os.pathsep + os.getenv("PYTHONPATH", ""), PYTEST_ADDOPTS="-p dfs_observer")
        try:
            p = subprocess.run(["sh", "-c", target_expr], cwd=repo_dir, env=env, timeout=120, check=False)
            if not record.is_file():
                return {}
            phase = json.loads(record.read_text(encoding="utf-8"))
            if p.returncode != phase.get("exit"):
                return {}
            return phase
        except (OSError, ValueError, subprocess.TimeoutExpired):
            return {}

def diff_changed_paths(patch_text):
    changed = set()
    for line in patch_text.splitlines():
        if line.startswith("+++ b/") or line.startswith("--- a/"):
            p = line[6:].strip()
            if p and p != "/dev/null":
                changed.add(p)
        elif line.startswith("diff --git "):
            parts = line.split()
            if len(parts) >= 4 and parts[2].startswith("a/") and parts[3].startswith("b/"):
                changed.add(parts[2][2:])
                changed.add(parts[3][2:])
    return sorted(changed)

def is_protected(path, req_list):
    p = pathlib.PurePosixPath(path)
    return ("tests" in p.parts or p.name.startswith("test_") or p.name.endswith("_test.py")
            or p.name in {"conftest.py", "pytest.ini", "pyproject.toml"} or path in req_list)

dom = cfg.get("domain", "")
if dom.startswith("engineering"):
    verify_dir = pathlib.Path(tempfile.mkdtemp(prefix="verify_repo_"))
    ws = pathlib.Path("/workspace")
    tests_probe_repo = pathlib.Path("/tests/probe_repo")
    if tests_probe_repo.is_dir():
        shutil.copytree(tests_probe_repo, verify_dir / "repo", dirs_exist_ok=True)
        work_repo = verify_dir / "repo"
    elif (ws / "repo").is_dir():
        shutil.copytree(ws / "repo", verify_dir / "repo", dirs_exist_ok=True)
        work_repo = verify_dir / "repo"
    elif any(ws.iterdir()):
        shutil.copytree(ws, verify_dir / "repo", dirs_exist_ok=True)
        work_repo = verify_dir / "repo"
    else:
        work_repo = verify_dir / "repo"
        work_repo.mkdir(parents=True, exist_ok=True)

    changed = []
    patch_file = out_dir / "candidate.patch"
    patch_ok = False
    if patch_file.is_file():
        patch_text = patch_file.read_text(encoding="utf-8", errors="replace")
        changed = diff_changed_paths(patch_text)
        if patch_text.strip():
            if not (work_repo / ".git").exists() and shutil.which("git"):
                subprocess.run(["git", "init", "-q"], cwd=work_repo, check=False)
                subprocess.run(["git", "config", "user.email", "v@example.invalid"], cwd=work_repo, check=False)
                subprocess.run(["git", "config", "user.name", "Verifier"], cwd=work_repo, check=False)
                subprocess.run(["git", "add", "."], cwd=work_repo, check=False)
                subprocess.run(["git", "commit", "-q", "-m", "baseline"], cwd=work_repo, check=False)
            if (work_repo / ".git").exists():
                ap = subprocess.run(["git", "apply", "--check", str(patch_file)], cwd=work_repo, check=False)
                if ap.returncode == 0:
                    ap2 = subprocess.run(["git", "apply", str(patch_file)], cwd=work_repo, check=False)
                    patch_ok = (ap2.returncode == 0)
            elif shutil.which("patch"):
                ap = subprocess.run(["patch", "-p1", "--dry-run", "-i", str(patch_file)], cwd=work_repo, check=False)
                if ap.returncode == 0:
                    ap2 = subprocess.run(["patch", "-p1", "-i", str(patch_file)], cwd=work_repo, check=False)
                    patch_ok = (ap2.returncode == 0)

    req_list = cfg.get("required", [])
    existing_cmd = "pytest -q " + " ".join(shlex.quote(str(r)) for r in req_list) if req_list else "pytest -q test_existing.py"
    hidden_cmd = "pytest -q test_hidden.py" if (work_repo / "test_hidden.py").is_file() else "pytest -q"
    if not patch_ok:
        isolation["existing"] = {}
        isolation["hidden"] = {}
    else:
        isolation["existing"] = run_pytest_phase(work_repo, existing_cmd)
        isolation["hidden"] = run_pytest_phase(work_repo, hidden_cmd)

    constraints = {}
    for name in cfg.get("constraints", []):
        if name == "protect-tests":
            constraints[name] = {
                "source": "candidate-diff",
                "status": "violated" if any(is_protected(p, req_list) for p in changed) else "satisfied",
            }
        else:
            constraints[name] = {"source": "", "status": "unobserved"}
    isolation["constraints"] = constraints
    reward = "0\n"
else:
    actual = ""
    if files and (out_dir / files[0]).is_file():
        actual = (out_dir / files[0]).read_text(encoding="utf-8").strip()
    isolation["expected"] = cfg.get("expected", "")
    isolation["actual"] = actual
    reward = "1\n" if (actual and actual == isolation["expected"]) else "0\n"

pathlib.Path("/logs/verifier/verifier_result.json").write_text(json.dumps(isolation), encoding="utf-8")
pathlib.Path("/logs/verifier/reward.txt").write_text(reward, encoding="utf-8")
PYEOF
`, cfgB64)
}
