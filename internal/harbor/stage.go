package harbor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"dfs-eval/internal/core"
	"dfs-eval/internal/evalproc"
	"dfs-eval/internal/subject"
)

var winReservedBase = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

func validRelPath(p string) bool {
	if p == "." || !fs.ValidPath(p) || !filepath.IsLocal(p) || strings.ContainsAny(p, "\\:") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if strings.TrimRight(part, " .") != part {
			return false
		}
		stem, _, _ := strings.Cut(part, ".")
		if winReservedBase[strings.ToUpper(stem)] {
			return false
		}
	}
	return true
}

func sanitizeTrialName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "trial"
	}
	if len(out) > 48 {
		out = out[:48]
	}
	return out
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, ln := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if trimmed := strings.TrimSpace(ln); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func removeDirWithRetry(dir string, timeout time.Duration) error {
	deadline := time.Now().Add(min(timeout, 3*time.Second))
	var err error
	for {
		err = os.RemoveAll(dir)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func findSingleTrialDir(trialsDir string) (string, error) {
	entries, err := os.ReadDir(trialsDir)
	if err != nil {
		return "", err
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, filepath.Join(trialsDir, e.Name()))
		}
	}
	slices.Sort(dirs)
	if len(dirs) != 1 {
		return "", fmt.Errorf("expected 1 trial dir under %s, got %d", trialsDir, len(dirs))
	}
	return dirs[0], nil
}

func hasHarborAgentTimeout(trialsDir string) bool {
	trialRoot, err := findSingleTrialDir(trialsDir)
	if err != nil {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(trialRoot, "result.json"))
	if err != nil {
		return false
	}
	var tr struct {
		ExceptionInfo *struct {
			ExceptionType string `json:"exception_type"`
		} `json:"exception_info"`
	}
	if err := json.Unmarshal(raw, &tr); err != nil || tr.ExceptionInfo == nil {
		return false
	}
	return tr.ExceptionInfo.ExceptionType == "AgentTimeoutError"
}

func buildAgentEnv(bridgeDir, gatewayURL string) []string {
	existing := os.Getenv("PYTHONPATH")
	pyPath := bridgeDir
	if existing != "" {
		pyPath = bridgeDir + string(os.PathListSeparator) + existing
	}
	env := []string{"PYTHONPATH=" + pyPath}
	if gatewayURL != "" {
		env = append(env, "DFS_EVAL_GATEWAY_URL="+gatewayURL)
	}
	return env
}

func (h *Harbor) cleanupTrialContainers(trialName string) error {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), h.cfg.CleanupTimeout)
	defer cancel()

	psRes, psErr := h.cfg.CmdRunner.Run(cleanupCtx, "", nil, h.cfg.DockerBin, "ps", "-aq", "--filter", "name="+trialName)
	if psErr != nil {
		return fmt.Errorf("docker ps residue check: %w", psErr)
	}
	ids := nonEmptyLines(psRes.Stdout)
	if len(ids) > 0 {
		rmArgs := append([]string{"rm", "-f"}, ids...)
		if _, rmErr := h.cfg.CmdRunner.Run(cleanupCtx, "", nil, h.cfg.DockerBin, rmArgs...); rmErr != nil {
			return fmt.Errorf("docker rm -f %v: %w", ids, rmErr)
		}
		afterRes, afterErr := h.cfg.CmdRunner.Run(cleanupCtx, "", nil, h.cfg.DockerBin, "ps", "-aq", "--filter", "name="+trialName)
		if afterErr != nil || len(nonEmptyLines(afterRes.Stdout)) > 0 {
			return fmt.Errorf("residual containers remain after cleanup: %q %v", strings.TrimSpace(afterRes.Stdout), afterErr)
		}
	}
	return nil
}

func isHiddenTestPath(rel string) bool {
	parts := strings.Split(strings.ToLower(rel), "/")
	for _, part := range parts[:len(parts)-1] {
		if part == "hidden" || strings.HasPrefix(part, "hidden_") || strings.HasSuffix(part, "_hidden") {
			return true
		}
	}
	base := parts[len(parts)-1]
	return base == "test_hidden.py" ||
		strings.HasPrefix(base, "test_hidden") ||
		strings.HasPrefix(base, "hidden_") ||
		strings.Contains(base, "_hidden")
}

func writeBaselineDir(dstRoot string, files map[string]string, excludeHidden bool) (int, error) {
	seenFold := make(map[string]string, len(files))
	written := 0
	for rel, content := range files {
		if !validRelPath(rel) {
			return 0, fmt.Errorf("unsafe baseline file path %q", rel)
		}
		fold := strings.ToLower(rel)
		if prev, dup := seenFold[fold]; dup && prev != rel {
			return 0, fmt.Errorf("case-colliding baseline file paths %q and %q", prev, rel)
		}
		seenFold[fold] = rel
		if excludeHidden && isHiddenTestPath(rel) {
			continue
		}
		p := filepath.Join(dstRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return 0, err
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			return 0, err
		}
		written++
	}
	return written, nil
}

func (h *Harbor) resolveSubjectScript(cell core.FrozenCell, label string) (string, error) {
	if strings.HasPrefix(label, "probe-") {
		return buildControlledProbeSubject(cell, label), nil
	}
	if s := h.cfg.SubjectScripts[cell.Spec.Subject.Adapter]; s != "" {
		return s, nil
	}
	if spec, ok := h.cfg.SubjectSpecs[cell.Spec.Subject.Adapter]; ok {
		return subject.RenderEntrypoint(spec)
	}
	return "", nil
}

func (h *Harbor) stageTaskDir(taskDir string, cell core.FrozenCell, req evalproc.Request, gw gatewayEndpoint, label string) error {
	if !validRelPath(req.Input.Path) || strings.EqualFold(req.Input.Path, "request.json") || strings.EqualFold(req.Input.Path, "probe_env.json") || strings.EqualFold(req.Input.Path, "gateway_env.json") {
		return fmt.Errorf("unsafe or colliding request input path %q", req.Input.Path)
	}
	for _, sub := range []string{"environment", "tests", "agent_input", "bridge"} {
		if err := os.MkdirAll(filepath.Join(taskDir, sub), 0o755); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(taskDir, "bridge", "dfs_eval_harbor_agent.py"), []byte(agentBridgeScript), 0o600); err != nil {
		return err
	}
	reqRaw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(taskDir, "agent_input", "request.json"), reqRaw, 0o600); err != nil {
		return err
	}
	taskRaw, err := json.Marshal(cell.Spec.Task)
	if err != nil {
		return err
	}
	inputPath := filepath.Join(taskDir, "agent_input", filepath.FromSlash(req.Input.Path))
	if err := os.MkdirAll(filepath.Dir(inputPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(inputPath, taskRaw, 0o600); err != nil {
		return err
	}
	if gw.BaseURL != "" {
		gwRaw, _ := json.Marshal(map[string]string{
			"base_url":    strings.TrimRight(gw.BaseURL, "/"),
			"gateway_url": strings.TrimRight(gw.BaseURL, "/"),
			"api_key":     gw.APIKey,
		})
		if err := os.WriteFile(filepath.Join(taskDir, "agent_input", "gateway_env.json"), gwRaw, 0o600); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(taskDir, "agent_input", "probe_env.json"), gwRaw, 0o600); err != nil {
			return err
		}
	}

	hasAgentRepo := false
	if strings.HasPrefix(cell.Spec.Task.Domain, "engineering") {
		if strings.HasPrefix(label, "probe-") {
			if err := stageEngineeringProbeRepo(filepath.Join(taskDir, "tests", "probe_repo"), cell.Spec.Assessment.Required); err != nil {
				return err
			}
		} else if taskFiles, hasTask := h.cfg.TaskBaselines[cell.TaskID]; hasTask {
			if len(taskFiles) > 0 {
				if _, err := writeBaselineDir(filepath.Join(taskDir, "tests", "probe_repo"), taskFiles, false); err != nil {
					return err
				}
				written, err := writeBaselineDir(filepath.Join(taskDir, "environment", "repo"), taskFiles, true)
				if err != nil {
					return err
				}
				hasAgentRepo = written > 0
			}
		} else if len(h.cfg.BaselineFiles) > 0 {
			// Preserve legacy verifier-only contract for BaselineFiles (never copy into agent container).
			if _, err := writeBaselineDir(filepath.Join(taskDir, "tests", "probe_repo"), h.cfg.BaselineFiles, false); err != nil {
				return err
			}
		}
	}

	verCfg, err := json.Marshal(map[string]any{
		"domain":      cell.Spec.Task.Domain,
		"rule":        cell.Spec.Assessment.Rule,
		"required":    cell.Spec.Assessment.Required,
		"constraints": cell.Spec.Task.Constraints,
		"expected":    cell.Spec.Task.Input,
	})
	if err != nil {
		return err
	}
	testSh := buildSeparateVerifierScript(base64.StdEncoding.EncodeToString(verCfg))
	if err := os.WriteFile(filepath.Join(taskDir, "tests", "test.sh"), []byte(testSh), 0o755); err != nil {
		return err
	}

	subjectScript, err := h.resolveSubjectScript(cell, label)
	if err != nil {
		return err
	}
	df := fmt.Sprintf("FROM %s\nWORKDIR /workspace\n", cell.Spec.Binding.Environment)
	if hasAgentRepo {
		df += "COPY repo /workspace/repo\n"
	}
	if subjectScript != "" {
		if err := os.WriteFile(filepath.Join(taskDir, "environment", "subject_entrypoint"), []byte(subjectScript), 0o755); err != nil {
			return err
		}
		df += "RUN mkdir -p /opt/subject\nCOPY subject_entrypoint /opt/subject/entrypoint\nRUN chmod 755 /opt/subject/entrypoint\n"
	}
	if err := os.WriteFile(filepath.Join(taskDir, "environment", "Dockerfile"), []byte(df), 0o600); err != nil {
		return err
	}

	timeoutMS := req.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = cell.Spec.Binding.TimeoutMS
	}
	netCfg := "network_mode = \"no-network\"\n"
	if gw.BaseURL != "" {
		netCfg = fmt.Sprintf("network_mode = \"allowlist\"\nallowed_hosts = [%s]\n", strconv.Quote(h.cfg.GatewayHost))
	}
	toml := fmt.Sprintf(`version = "1.0"

[agent]
timeout_sec = %.3f

[verifier]
timeout_sec = 180.0
environment_mode = "separate"
network_mode = "no-network"

[environment]
build_timeout_sec = 180.0
%s
[[artifacts]]
source = "/agent_io/out"
destination = "candidate"
`, float64(timeoutMS)/1000.0, netCfg)
	if err := os.WriteFile(filepath.Join(taskDir, "task.toml"), []byte(toml), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(taskDir, "instruction.md"), []byte(cell.Spec.Task.Input+"\n"), 0o600)
}
