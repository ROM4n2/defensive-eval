package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"dfs-eval/internal/infra/sandbox"
)

var safeEnvKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ConfigFileSpec declares a rendered config file mounted read-only into the Agent container.
type ConfigFileSpec struct {
	ContainerPath string `yaml:"container_path" json:"container_path"`
	Template      string `yaml:"template" json:"template"`
}

// EnvAuditRule defines declarative pre-run container cleanliness and overlay-presence checks.
type EnvAuditRule struct {
	ForbiddenPaths []string `yaml:"forbidden_paths,omitempty" json:"forbidden_paths,omitempty"`
	RequiredPaths  []string `yaml:"required_paths,omitempty" json:"required_paths,omitempty"`
	ForbiddenEnv   []string `yaml:"forbidden_env,omitempty" json:"forbidden_env,omitempty"`
	RequiredEnv    []string `yaml:"required_env,omitempty" json:"required_env,omitempty"`
}

// HasChecks reports whether any audit condition is configured.
func (r EnvAuditRule) HasChecks() bool {
	return len(r.ForbiddenPaths) > 0 || len(r.RequiredPaths) > 0 || len(r.ForbiddenEnv) > 0 || len(r.RequiredEnv) > 0
}

// MergeEnvAudit combines two EnvAuditRules without duplicates.
func MergeEnvAudit(a, b EnvAuditRule) EnvAuditRule {
	dedupe := func(xs, ys []string) []string {
		var out []string
		for _, v := range append(append([]string(nil), xs...), ys...) {
			t := strings.TrimSpace(v)
			if t != "" && !slices.Contains(out, t) {
				out = append(out, t)
			}
		}
		return out
	}
	return EnvAuditRule{
		ForbiddenPaths: dedupe(a.ForbiddenPaths, b.ForbiddenPaths),
		RequiredPaths:  dedupe(a.RequiredPaths, b.RequiredPaths),
		ForbiddenEnv:   dedupe(a.ForbiddenEnv, b.ForbiddenEnv),
		RequiredEnv:    dedupe(a.RequiredEnv, b.RequiredEnv),
	}
}

// EnvAuditResult records structured verification evidence from the pre-run probe.
type EnvAuditResult struct {
	Passed    bool     `json:"passed"`
	Checked   bool     `json:"checked"`
	Missing   []string `json:"missing,omitempty"`
	Forbidden []string `json:"forbidden,omitempty"`
	RawOutput string   `json:"raw_output,omitempty"`
}

// AgentSpec is a purely declarative description of any CLI agent (zero harness-specific Go code).
type AgentSpec struct {
	Name          string            `yaml:"name" json:"name"`
	Command       []string          `yaml:"command" json:"command"`
	Protocol      string            `yaml:"protocol" json:"protocol"`
	BaseURLSuffix string            `yaml:"base_url_suffix,omitempty" json:"base_url_suffix,omitempty"`
	Env           map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	ConfigFiles   []ConfigFileSpec  `yaml:"config_files,omitempty" json:"config_files,omitempty"`
	DefaultModel  string            `yaml:"default_model,omitempty" json:"default_model,omitempty"`
	PromptPrefix  string            `yaml:"prompt_prefix,omitempty" json:"prompt_prefix,omitempty"`
	Audit         EnvAuditRule      `yaml:"env_audit,omitempty" json:"env_audit,omitempty"`
}

// ValidateAgentSpec rejects malformed or unsafe AgentSpec declarations.
func ValidateAgentSpec(s AgentSpec) error {
	if strings.TrimSpace(s.Name) == "" {
		return Permanent(fmt.Errorf("%w: missing agent name", ErrAgentInvalid))
	}
	if len(s.Command) == 0 || strings.TrimSpace(s.Command[0]) == "" {
		return Permanent(fmt.Errorf("%w: agent %q missing command", ErrAgentInvalid, s.Name))
	}
	switch strings.TrimSpace(s.Protocol) {
	case "", "openai-chat", "openai-responses", "anthropic-messages", "google-genai":
	default:
		return Permanent(fmt.Errorf("%w: unsupported protocol %q for agent %q", ErrAgentInvalid, s.Protocol, s.Name))
	}
	for k := range s.Env {
		if !safeEnvKeyRe.MatchString(k) {
			return Permanent(fmt.Errorf("%w: unsafe env var key %q", ErrAgentInvalid, k))
		}
	}
	for _, cf := range s.ConfigFiles {
		cp := strings.TrimSpace(cf.ContainerPath)
		if !strings.HasPrefix(cp, "/") || strings.Contains(cp, "..") || path.Clean(cp) == "/" {
			return Permanent(fmt.Errorf("%w: unsafe config_file container_path %q", ErrAgentInvalid, cf.ContainerPath))
		}
	}
	return nil
}

// Overlay represents a frozen, read-only directory of skills/instructions/CLI tools injected into a variant.
type Overlay struct {
	Name   string
	Dir    string
	Files  map[string][]byte
	Digest string
}

// LoadOverlay freezes an overlay directory while rejecting symlinks and unsafe paths.
func LoadOverlay(name, dir string) (Overlay, error) {
	if strings.TrimSpace(dir) == "" {
		return Overlay{}, Permanent(fmt.Errorf("%w: empty overlay dir", ErrAgentInvalid))
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return Overlay{}, Permanent(err)
	}
	files, err := freezeTree(absDir)
	if err != nil {
		return Overlay{}, Permanent(fmt.Errorf("%w: freeze overlay %q: %v", ErrAgentInvalid, name, err))
	}
	if strings.TrimSpace(name) == "" {
		name = filepath.Base(absDir)
	}
	h := sha256.New()
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		_, _ = fmt.Fprintf(h, "[%s:%d]\n", k, len(files[k]))
		h.Write(files[k])
		h.Write([]byte("\n"))
	}
	return Overlay{
		Name:   name,
		Dir:    absDir,
		Files:  files,
		Digest: hex.EncodeToString(h.Sum(nil)),
	}, nil
}

// Materialize writes frozen overlay files into dst.
func (o Overlay) Materialize(dst string) error {
	return writeFrozenMap(dst, o.Files, 0o600)
}

// TemplateVars supplies runtime values for AgentSpec command/env/config_file substitution.
type TemplateVars struct {
	BaseURL    string
	APIKey     string
	Model      string
	Prompt     string
	Workspace  string
	OverlayDir string
}

func renderTemplate(tpl string, vars TemplateVars) string {
	r := strings.NewReplacer(
		"{{BASE_URL}}", vars.BaseURL,
		"{{API_KEY}}", vars.APIKey,
		"{{MODEL}}", vars.Model,
		"{{PROMPT}}", vars.Prompt,
		"{{WORKSPACE}}", vars.Workspace,
		"{{OVERLAY_DIR}}", vars.OverlayDir,
	)
	return r.Replace(tpl)
}

// RenderAgentExecution expands all templates in AgentSpec without harness-specific branching.
func RenderAgentExecution(spec AgentSpec, vars TemplateVars) (cmd []string, env map[string]string, configs map[string][]byte, err error) {
	if err := ValidateAgentSpec(spec); err != nil {
		return nil, nil, nil, err
	}
	cmd = make([]string, len(spec.Command))
	for i, part := range spec.Command {
		cmd[i] = renderTemplate(part, vars)
	}
	env = make(map[string]string, len(spec.Env))
	for k, v := range spec.Env {
		env[k] = renderTemplate(v, vars)
	}
	if len(spec.ConfigFiles) > 0 {
		configs = make(map[string][]byte, len(spec.ConfigFiles))
		for _, cf := range spec.ConfigFiles {
			configs[cf.ContainerPath] = []byte(renderTemplate(cf.Template, vars))
		}
	}
	return cmd, env, configs, nil
}

func runEnvAudit(ctx context.Context, sb sandbox.Runner, name, image string, mounts []sandbox.Mount, env map[string]string, rule EnvAuditRule, timeout time.Duration) (EnvAuditResult, error) {
	if !rule.HasChecks() {
		return EnvAuditResult{Passed: true, Checked: false}, nil
	}
	script := buildEnvAuditScript(rule)
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	res, err := sb.Run(ctx, sandbox.ContainerSpec{
		Name:    name,
		Image:   image,
		WorkDir: "/workspace",
		Command: []string{"sh", "-c", script},
		Env:     env,
		Mounts:  mounts,
		Network: sandbox.NetworkNone,
		Timeout: timeout,
	})
	raw := strings.TrimSpace(res.Stdout)
	if err != nil && res.ExitCode == 0 {
		return EnvAuditResult{Passed: false, Checked: true, RawOutput: raw}, err
	}
	var parsed struct {
		OK        bool     `json:"ok"`
		Missing   []string `json:"missing"`
		Forbidden []string `json:"forbidden"`
	}
	if jErr := json.Unmarshal([]byte(raw), &parsed); jErr == nil {
		return EnvAuditResult{
			Passed:    parsed.OK && res.ExitCode == 0,
			Checked:   true,
			Missing:   parsed.Missing,
			Forbidden: parsed.Forbidden,
			RawOutput: raw,
		}, nil
	}
	return EnvAuditResult{
		Passed:    res.ExitCode == 0,
		Checked:   true,
		RawOutput: raw + strings.TrimSpace(res.Stderr),
	}, nil
}

func buildEnvAuditScript(rule EnvAuditRule) string {
	var b strings.Builder
	b.WriteString("fail=0\n")
	for _, p := range rule.ForbiddenPaths {
		q := shellQuote(p)
		fmt.Fprintf(&b, "if [ -e %s ]; then echo \"FORBIDDEN_PATH:%s\"; fail=1; fi\n", q, p)
	}
	for _, p := range rule.RequiredPaths {
		q := shellQuote(p)
		fmt.Fprintf(&b, "if [ ! -e %s ]; then echo \"MISSING_PATH:%s\"; fail=1; fi\n", q, p)
	}
	for _, e := range rule.ForbiddenEnv {
		if safeEnvKeyRe.MatchString(e) {
			fmt.Fprintf(&b, "if [ -n \"${%s+x}\" ]; then echo \"FORBIDDEN_ENV:%s\"; fail=1; fi\n", e, e)
		}
	}
	for _, e := range rule.RequiredEnv {
		if safeEnvKeyRe.MatchString(e) {
			fmt.Fprintf(&b, "if [ -z \"${%s+x}\" ]; then echo \"MISSING_ENV:%s\"; fail=1; fi\n", e, e)
		}
	}
	b.WriteString("exit $fail\n")
	return b.String()
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}
