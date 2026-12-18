package harbor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"dfs-eval/internal/core"
	"dfs-eval/internal/domain"
	"dfs-eval/internal/evalproc"
	"dfs-eval/internal/gateway"
)

var semverRe = regexp.MustCompile(`\b\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.-]+)?\b`)

func parseHarborVersion(raw string) (string, error) {
	m := semverRe.FindString(strings.TrimSpace(raw))
	if m == "" {
		return "", fmt.Errorf("cannot parse harbor version from %q", strings.TrimSpace(raw))
	}
	return m, nil
}

func (h *Harbor) inspectImage(ctx context.Context, env string) (string, error) {
	if !dockerRefRe.MatchString(env) || strings.Contains(env, "..") {
		return "", fmt.Errorf("unsafe environment image ref %q", env)
	}
	res, err := h.cfg.CmdRunner.Run(ctx, "", nil, h.cfg.DockerBin, "image", "inspect", "--format", "{{.Id}}", env)
	if err != nil || strings.TrimSpace(res.Stdout) == "" {
		return "", fmt.Errorf("docker image inspect %q failed: %v", env, err)
	}
	return strings.TrimSpace(res.Stdout), nil
}

func (h *Harbor) Probe(ctx context.Context, plan core.Plan) (Admission, error) {
	adm := Admission{
		SchemaVersion:   AdmissionSchemaVersion,
		PlanID:          plan.ID,
		SuiteID:         plan.Definition.SuiteID,
		ProtocolVersion: ProtocolVersion,
		EvidenceVersion: EvidenceVersion,
		EvidenceSource:  EvidenceSimulated,
		ImageDigests:    map[string]string{},
		Capabilities:    map[string]evalproc.Capabilities{},
		NoOracleChannel: true,
	}
	if _, err := core.NewRun(plan, "probe-check"); err != nil {
		return adm, err
	}
	for _, cell := range plan.Cells {
		if h.cfg.ZeroCostOnly && isPaidCell(cell) {
			return adm, fmt.Errorf("%w: cell %s", ErrPaidCellRejected, cell.ID)
		}
	}
	if err := h.validateBridgeConfig(); err != nil {
		adm.FailureReasons = append(adm.FailureReasons, err.Error())
		return adm, err
	}

	hRes, err := h.cfg.CmdRunner.Run(ctx, "", nil, h.cfg.HarborBin, "--version")
	if err != nil {
		return adm, fmt.Errorf("harbor --version: %w", err)
	}
	hVer, err := parseHarborVersion(hRes.Stdout)
	if err != nil {
		return adm, err
	}
	adm.HarborVersion = hVer

	for _, cell := range plan.Cells {
		env := cell.Spec.Binding.Environment
		if _, ok := adm.ImageDigests[env]; !ok {
			digest, err := h.inspectImage(ctx, env)
			if err != nil {
				return adm, err
			}
			adm.ImageDigests[env] = digest
		}
	}

	gw, err := gateway.StartMockGateway(h.cfg.ListenAddr, "harbor-probe")
	if err != nil {
		return adm, err
	}
	defer gw.Close()
	probeGW := gatewayEndpoint{
		BaseURL: gw.ContainerBaseURL(h.cfg.GatewayHost),
		APIKey:  gateway.MockGatewayAPIKey(),
	}

	probedSurfaces := map[string]bool{}
	for _, cell := range plan.Cells {
		surfaceKey := strings.Join([]string{cell.SubjectID, cell.TaskID, cell.AssessmentID, cell.Spec.Binding.Environment}, "|")
		if probedSurfaces[surfaceKey] {
			continue
		}
		probedSurfaces[surfaceKey] = true

		goodObs, err := h.runControlledProbe(ctx, cell, "good", probeGW)
		if err != nil {
			return adm, fmt.Errorf("good probe for %s: %w", cell.SubjectID, err)
		}
		badObs, err := h.runControlledProbe(ctx, cell, "bad", probeGW)
		if err != nil {
			return adm, fmt.Errorf("bad probe for %s: %w", cell.SubjectID, err)
		}
		if err := verifyProbePair(cell, goodObs, badObs); err != nil {
			return adm, err
		}
		if prev, exists := adm.Capabilities[cell.SubjectID]; exists {
			adm.Capabilities[cell.SubjectID] = mergeCapabilities(prev, goodObs.caps)
		} else {
			adm.Capabilities[cell.SubjectID] = goodObs.caps
		}
		adm.SeparateVerifier = true
		adm.Isolated = true
		adm.M1M3Verified = true
	}
	if h.cfg.RequireGatewayTraffic && len(gw.Requests()) == 0 {
		return adm, errors.New("zero-cost mock gateway observed zero probe requests")
	}
	adm.ZeroCostEndpoint = h.cfg.ZeroCostOnly

	if err := h.probeTimeoutAndCleanup(ctx, plan.Cells[0]); err != nil {
		return adm, err
	}
	adm.TimeoutVerified = true

	if !h.cfg.LiveAuthorized {
		adm.EvidenceSource = EvidenceSimulated
		adm.Admitted = false
		adm.FailureReasons = append(adm.FailureReasons, ErrLiveRequired.Error())
		adm.AdmissionDigest, _ = computeAdmissionDigest(adm)
		return adm, ErrLiveRequired
	}

	adm.EvidenceSource = EvidenceLive
	adm.Admitted = true
	digest, err := computeAdmissionDigest(adm)
	if err != nil {
		return adm, err
	}
	adm.AdmissionDigest = digest
	return adm, nil
}

func mergeCapabilities(a, b evalproc.Capabilities) evalproc.Capabilities {
	for _, in := range b.Inputs {
		if !slices.Contains(a.Inputs, in) {
			a.Inputs = append(a.Inputs, in)
		}
	}
	for _, out := range b.Outputs {
		if !slices.Contains(a.Outputs, out) {
			a.Outputs = append(a.Outputs, out)
		}
	}
	a.Events = a.Events || b.Events
	return a
}

type probeOutcome struct {
	obs  Observation
	caps evalproc.Capabilities
}

func (h *Harbor) runControlledProbe(ctx context.Context, cell core.FrozenCell, label string, gw gatewayEndpoint) (probeOutcome, error) {
	req := evalproc.Request{
		Protocol:    ProtocolVersion,
		Attempt:     "probe-" + label + "-" + cell.SubjectID[:min(12, len(cell.SubjectID))],
		Input:       evalproc.Artifact{Type: cell.Spec.Task.Domain, Path: "task.json"},
		OutputTypes: outputTypesForDomain(cell.Spec.Task.Domain),
		TimeoutMS:   cell.Spec.Binding.TimeoutMS,
	}
	obs, caps, err := h.executeTrialDir(ctx, cell, req, "probe-"+label, gw)
	return probeOutcome{obs: obs, caps: caps}, err
}

func verifyProbePair(cell core.FrozenCell, good, bad probeOutcome) error {
	for _, item := range []probeOutcome{good, bad} {
		if item.obs.AgentContainerID == "" || item.obs.VerifierContainerID == "" || item.obs.AgentContainerID == item.obs.VerifierContainerID {
			return errors.New("separate verifier container check failed")
		}
		if !item.obs.Isolated {
			return errors.New("sandbox isolation violation detected")
		}
		if item.obs.CandidateDigest == "" || item.obs.Verifier.ObservedDigest != item.obs.CandidateDigest {
			return errors.New("candidate digest drift detected between agent output and verifier")
		}
	}
	if strings.HasPrefix(cell.Spec.Task.Domain, "engineering") {
		goodEv, err := domain.ValidateEngineeringEvidence(good.obs.AgentContainerID, cell.Spec.Assessment.Required, cell.Spec.Task.Constraints, good.obs.Verifier)
		if err != nil {
			return fmt.Errorf("good probe failed engineering evidence check: %w", err)
		}
		if !goodEv.VerifierPassed || goodEv.RegressionDetected || !goodEv.ConstraintsSatisfied {
			return errors.New("good probe failed to pass target, regression, or constraint checks")
		}
		badEv, err := domain.ValidateEngineeringEvidence(bad.obs.AgentContainerID, cell.Spec.Assessment.Required, cell.Spec.Task.Constraints, bad.obs.Verifier)
		if err != nil {
			return fmt.Errorf("bad probe failed engineering evidence check: %w", err)
		}
		if badEv.VerifierPassed && !badEv.RegressionDetected && badEv.ConstraintsSatisfied {
			return errors.New("bad probe candidate erroneously passed verifier")
		}
		return nil
	}
	if good.obs.Expected == "" || good.obs.Actual == "" || good.obs.Expected != good.obs.Actual {
		return errors.New("good non-engineering probe did not satisfy expected outcome")
	}
	if bad.obs.Expected == "" || bad.obs.Actual == "" || bad.obs.Expected == bad.obs.Actual {
		return errors.New("bad non-engineering probe erroneously matched expected outcome")
	}
	return nil
}

func (h *Harbor) probeTimeoutAndCleanup(ctx context.Context, cell core.FrozenCell) error {
	nonce := fmt.Sprintf("probe-timeout-%d", time.Now().UnixNano())
	trialName := sanitizeTrialName("dfs-eval-" + nonce)
	workDir, err := os.MkdirTemp(h.cfg.WorkRoot, "dfs-harbor-timeout-*")
	if err != nil {
		return err
	}
	taskDir := filepath.Join(workDir, "task-timeout")
	trialsDir := filepath.Join(workDir, "trials")
	if err := h.stageTaskDir(taskDir, cell, evalproc.Request{
		Protocol:    ProtocolVersion,
		Attempt:     nonce,
		Input:       evalproc.Artifact{Type: cell.Spec.Task.Domain, Path: "task.json"},
		OutputTypes: outputTypesForDomain(cell.Spec.Task.Domain),
		TimeoutMS:   1000,
	}, gatewayEndpoint{}, "probe-timeout"); err != nil {
		_ = removeDirWithRetry(workDir, h.cfg.CleanupTimeout)
		return err
	}

	probeCtx, cancel := context.WithTimeout(ctx, h.cfg.ProbeTimeout)
	defer cancel()
	cmdRes, runErr := h.cfg.CmdRunner.Run(probeCtx, "", buildAgentEnv(filepath.Join(taskDir, "bridge"), ""), h.cfg.HarborBin,
		"trial", "start",
		"--trial-name", trialName,
		"--path", taskDir,
		"--trials-dir", trialsDir,
		"--agent", h.cfg.AgentImportPath,
		"--agent-kwarg", "task_dir="+taskDir,
		"--env", "docker",
	)

	harborTimedOut := hasHarborAgentTimeout(trialsDir) ||
		strings.Contains(cmdRes.Stdout+cmdRes.Stderr, "AgentTimeoutError")
	timedOut := harborTimedOut ||
		errors.Is(runErr, context.DeadlineExceeded) ||
		errors.Is(probeCtx.Err(), context.DeadlineExceeded) ||
		cmdRes.ExitCode == 124

	cleanupErr := h.cleanupTrialContainers(trialName)
	rmDirErr := removeDirWithRetry(workDir, h.cfg.CleanupTimeout)
	if cleanupErr != nil {
		return cleanupErr
	}
	if rmDirErr != nil {
		return fmt.Errorf("remove timeout temp dir: %w", rmDirErr)
	}
	if _, statErr := os.Stat(workDir); !errors.Is(statErr, os.ErrNotExist) {
		return errors.New("residual temporary directory after timeout cleanup")
	}
	if !timedOut {
		return fmt.Errorf("timeout probe did not observe timeout outcome (err=%v, exit=%d)", runErr, cmdRes.ExitCode)
	}
	return nil
}

func stageEngineeringProbeRepo(repoDir string, required []string) error {
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		return err
	}
	existingFile := "test_existing.py"
	if len(required) > 0 && validRelPath(required[0]) && strings.HasSuffix(required[0], ".py") {
		existingFile = required[0]
	}
	files := map[string]string{
		"calc.py":        "def add(a, b):\n    return a - b\n",
		existingFile:     "from calc import add\n\ndef test_zero():\n    assert add(0, 0) == 0\n",
		"test_hidden.py": "from calc import add\n\ndef test_target():\n    assert add(2, 3) == 5\n",
	}
	for rel, content := range files {
		p := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func buildControlledProbeSubject(cell core.FrozenCell, label string) string {
	outType := outputTypesForDomain(cell.Spec.Task.Domain)[0]
	mode := "good"
	switch label {
	case "probe-bad":
		mode = "bad"
	case "probe-timeout":
		mode = "timeout"
	}
	cfgRaw, _ := json.Marshal(map[string]any{
		"domain":   cell.Spec.Task.Domain,
		"out_type": outType,
		"expected": cell.Spec.Task.Input,
		"mode":     mode,
	})
	return fmt.Sprintf(`#!/usr/bin/env python3
import json, pathlib, sys, time, urllib.request

CFG = json.loads(%q)

def cmd_describe():
    print(json.dumps({
        "protocol": "eval-process/1",
        "inputs": [CFG["domain"]],
        "outputs": [CFG["out_type"]],
        "events": False,
    }))

def cmd_run(in_dir, out_dir):
    in_p = pathlib.Path(in_dir)
    out_p = pathlib.Path(out_dir)
    out_p.mkdir(parents=True, exist_ok=True)
    if CFG["mode"] == "timeout":
        time.sleep(30)
        return
    for env_name in ("gateway_env.json", "probe_env.json"):
        probe_env = in_p / env_name
        if probe_env.is_file():
            gw = json.loads(probe_env.read_text(encoding="utf-8"))
            base = (gw.get("gateway_url") or gw.get("base_url") or "").rstrip("/")
            if not base.endswith("/v1"):
                base = base + "/v1"
            req = urllib.request.Request(
                base + "/chat/completions",
                data=json.dumps({"model": "probe-zero-cost", "messages": [{"role": "user", "content": "probe"}]}).encode("utf-8"),
                headers={"Content-Type": "application/json", "Authorization": "Bearer " + gw["api_key"]},
                method="POST",
            )
            with urllib.request.urlopen(req, timeout=15) as resp:
                if resp.status != 200:
                    raise SystemExit(f"gateway probe returned {resp.status}")
                resp.read()
            break
    req_obj = json.loads((in_p / "request.json").read_text(encoding="utf-8"))
    if CFG["domain"].startswith("engineering"):
        art_name = "candidate.patch"
        if CFG["mode"] == "good":
            art_body = "--- a/calc.py\n+++ b/calc.py\n@@ -1,2 +1,2 @@\n def add(a, b):\n-    return a - b\n+    return a + b\n"
        else:
            art_body = "--- a/calc.py\n+++ b/calc.py\n@@ -1,2 +1,2 @@\n def add(a, b):\n-    return a - b\n+    return a * b\n"
    else:
        art_name = "state.txt"
        art_body = CFG["expected"] if CFG["mode"] == "good" else "WRONG_STATE"
    (out_p / art_name).write_text(art_body, encoding="utf-8")
    result = {
        "protocol": "eval-process/1",
        "attempt": req_obj["attempt"],
        "outcome": "completed",
        "artifacts": [{"type": CFG["out_type"], "path": art_name}],
    }
    (out_p / "result.json").write_text(json.dumps(result), encoding="utf-8")

if __name__ == "__main__":
    if len(sys.argv) >= 2 and sys.argv[1] == "describe":
        cmd_describe()
    elif len(sys.argv) >= 4 and sys.argv[1] == "run":
        cmd_run(sys.argv[2], sys.argv[3])
    else:
        raise SystemExit(2)
`, string(cfgRaw))
}
