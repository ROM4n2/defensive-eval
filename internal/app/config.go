package app

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"dfs-eval/internal/engine"
	"dfs-eval/internal/infra/meter"
)

//go:embed agents/*.yaml
var embeddedAgents embed.FS

// EvalConfig is the single human-readable YAML entry point (`eval.yaml`).
type EvalConfig struct {
	Name           string                      `yaml:"name"`
	Store          string                      `yaml:"store,omitempty"`
	Image          string                      `yaml:"image"`
	ImageDigest    string                      `yaml:"image_digest,omitempty"`
	Tasks          []string                    `yaml:"tasks"`
	Variants       []VariantConfig             `yaml:"variants"`
	Schedule       []engine.TrialSlot          `yaml:"schedule,omitempty"`
	Repeats        int                         `yaml:"repeats,omitempty"`
	Jobs           int                         `yaml:"jobs,omitempty"`
	Retries        int                         `yaml:"retries,omitempty"`
	Timeout        string                      `yaml:"timeout,omitempty"`
	VerifyTimeout  string                      `yaml:"verify_timeout,omitempty"`
	Budget         string                      `yaml:"budget,omitempty"`
	MaxTotalBudget string                      `yaml:"max_total_budget,omitempty"`
	MemoryMB       int                         `yaml:"memory_mb,omitempty"`
	CPUs           string                      `yaml:"cpus,omitempty"`
	Upstream       string                      `yaml:"upstream,omitempty"` // auto | direct | magpie
	BaseURL        string                      `yaml:"base_url,omitempty"`
	APIKeyEnv      string                      `yaml:"api_key_env,omitempty"`
	Model          string                      `yaml:"model,omitempty"`
	MagpieBin      string                      `yaml:"magpie_bin,omitempty"`
	MagpieAccounts []string                    `yaml:"magpie_accounts,omitempty"`
	GatewayHost    string                      `yaml:"gateway_host,omitempty"`
	AllowUnpriced  bool                        `yaml:"allow_unpriced,omitempty"`
	RequestGuard   *meter.RequestGuard         `yaml:"request_guard,omitempty"`
	Prices         map[string]PriceConfigEntry `yaml:"prices,omitempty"`

	// BaseDir is the directory containing eval.yaml (populated on load).
	BaseDir string `yaml:"-"`
	RawYAML []byte `yaml:"-"`
}

// PriceConfigEntry allows human-readable USD-per-1M overrides in eval.yaml.
type PriceConfigEntry struct {
	Input      string `yaml:"input"`
	Output     string `yaml:"output"`
	CacheRead  string `yaml:"cache_read,omitempty"`
	CacheWrite string `yaml:"cache_write,omitempty"`
}

// VariantConfig defines one experimental arm in eval.yaml.
type VariantConfig struct {
	RequireModelMatch bool                `yaml:"require_model_match,omitempty"`
	RequirePiStop     bool                `yaml:"require_pi_stop,omitempty"`
	Name              string              `yaml:"name"`
	Agent             string              `yaml:"agent"`
	Overlay           string              `yaml:"overlay,omitempty"`
	PromptPrefix      string              `yaml:"prompt_prefix,omitempty"`
	Model             string              `yaml:"model,omitempty"`
	EnvAudit          engine.EnvAuditRule `yaml:"env_audit,omitempty"`
}

// ParseBudgetNanoUSD converts human money strings like "$0.50", "$0.0001", or "0"
// into exact integer nanoUSD without floating-point arithmetic.
func ParseBudgetNanoUSD(raw string) (int64, error) {
	return meter.ParseDecimalUSDToNano(raw)
}

// LoadEvalConfig reads and strictly validates eval.yaml (rejecting unknown fields).
func LoadEvalConfig(path string) (EvalConfig, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return EvalConfig{}, err
	}
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return EvalConfig{}, err
	}
	var cfg EvalConfig
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return EvalConfig{}, fmt.Errorf("parse %s: %w", path, err)
	}
	cfg.BaseDir = filepath.Dir(absPath)
	cfg.RawYAML = raw
	if strings.TrimSpace(cfg.Name) == "" {
		cfg.Name = filepath.Base(cfg.BaseDir)
	}
	if strings.TrimSpace(cfg.Store) == "" {
		cfg.Store = ".dfs-eval-store"
	}
	if strings.TrimSpace(cfg.Upstream) == "" {
		cfg.Upstream = "auto"
	}
	switch cfg.Upstream {
	case "auto", "direct", "magpie":
	default:
		return EvalConfig{}, fmt.Errorf("unsupported upstream mode %q (want auto|direct|magpie)", cfg.Upstream)
	}
	if cfg.Retries < 0 {
		return EvalConfig{}, fmt.Errorf("retries must be >= 0, got %d", cfg.Retries)
	}
	if cfg.Repeats < 0 {
		return EvalConfig{}, fmt.Errorf("repeats must be >= 0, got %d", cfg.Repeats)
	}
	if cfg.Jobs < 0 {
		return EvalConfig{}, fmt.Errorf("jobs must be >= 0, got %d", cfg.Jobs)
	}
	if cfg.MemoryMB < 0 {
		return EvalConfig{}, fmt.Errorf("memory_mb must be >= 0, got %d", cfg.MemoryMB)
	}
	seenTasks := map[string]bool{}
	for _, t := range cfg.Tasks {
		id := filepath.Base(cfg.resolvePath(strings.TrimSpace(t)))
		if strings.TrimSpace(t) == "" || id == "" || id == "." {
			return EvalConfig{}, fmt.Errorf("invalid task path %q", t)
		}
		if seenTasks[id] {
			return EvalConfig{}, fmt.Errorf("duplicate task id %q", id)
		}
		seenTasks[id] = true
	}
	seenVariants := map[string]bool{}
	for _, v := range cfg.Variants {
		name := strings.TrimSpace(v.Name)
		if name == "" {
			return EvalConfig{}, errors.New("variant missing name")
		}
		if seenVariants[name] {
			return EvalConfig{}, fmt.Errorf("duplicate variant name %q", name)
		}
		seenVariants[name] = true
	}
	if cfg.Repeats == 0 {
		cfg.Repeats = 1
	}
	if cfg.Jobs == 0 {
		cfg.Jobs = 1
	}
	return cfg, nil
}

func (c EvalConfig) resolvePath(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(c.BaseDir, filepath.FromSlash(p))
}

func (c EvalConfig) parseDurations() (trial, verify time.Duration, err error) {
	trial = 5 * time.Minute
	if strings.TrimSpace(c.Timeout) != "" {
		trial, err = time.ParseDuration(strings.TrimSpace(c.Timeout))
		if err != nil || trial <= 0 {
			return 0, 0, fmt.Errorf("invalid timeout %q", c.Timeout)
		}
	}
	verify = 3 * time.Minute
	if strings.TrimSpace(c.VerifyTimeout) != "" {
		verify, err = time.ParseDuration(strings.TrimSpace(c.VerifyTimeout))
		if err != nil || verify <= 0 {
			return 0, 0, fmt.Errorf("invalid verify_timeout %q", c.VerifyTimeout)
		}
	}
	return trial, verify, nil
}

func (c EvalConfig) parseBudgets() (perTrial, total int64, err error) {
	if strings.TrimSpace(c.Budget) != "" {
		perTrial, err = ParseBudgetNanoUSD(c.Budget)
		if err != nil {
			return 0, 0, fmt.Errorf("invalid budget %q: %w", c.Budget, err)
		}
	}
	if strings.TrimSpace(c.MaxTotalBudget) != "" {
		total, err = ParseBudgetNanoUSD(c.MaxTotalBudget)
		if err != nil {
			return 0, 0, fmt.Errorf("invalid max_total_budget %q: %w", c.MaxTotalBudget, err)
		}
	}
	return perTrial, total, nil
}

func (c EvalConfig) parsePriceOverrides() (meter.PriceTable, error) {
	if len(c.Prices) == 0 {
		return nil, nil
	}
	out := make(meter.PriceTable, len(c.Prices))
	for model, entry := range c.Prices {
		in, err := ParseBudgetNanoUSD(entry.Input)
		if err != nil {
			return nil, fmt.Errorf("price %q input: %w", model, err)
		}
		outUSD, err := ParseBudgetNanoUSD(entry.Output)
		if err != nil {
			return nil, fmt.Errorf("price %q output: %w", model, err)
		}
		var cr, cw int64
		if strings.TrimSpace(entry.CacheRead) != "" {
			cr, err = ParseBudgetNanoUSD(entry.CacheRead)
			if err != nil {
				return nil, fmt.Errorf("price %q cache_read: %w", model, err)
			}
		}
		if strings.TrimSpace(entry.CacheWrite) != "" {
			cw, err = ParseBudgetNanoUSD(entry.CacheWrite)
			if err != nil {
				return nil, fmt.Errorf("price %q cache_write: %w", model, err)
			}
		}
		out[strings.TrimSpace(model)] = meter.ModelPrice{
			InputPer1MNanoUSD:      in,
			OutputPer1MNanoUSD:     outUSD,
			CacheReadPer1MNanoUSD:  cr,
			CacheWritePer1MNanoUSD: cw,
		}
	}
	return out, nil
}

// LoadAgent resolves an AgentSpec from (1) explicit YAML file path,
// (2) local <baseDir>/agents/<name>.yaml override, or (3) embedded defaults.
func LoadAgent(ref, baseDir string) (engine.AgentSpec, error) {
	return loadAgent(ref, baseDir, VariantConfig{})
}

func loadAgent(ref, baseDir string, variant VariantConfig) (engine.AgentSpec, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return engine.AgentSpec{}, errors.New("agent reference is empty")
	}
	var candidates []string
	if filepath.IsAbs(ref) {
		candidates = []string{ref}
	} else if baseDir != "" {
		candidates = []string{
			filepath.Join(baseDir, filepath.FromSlash(ref)),
			filepath.Join(baseDir, "agents", ref+".yaml"),
			filepath.Join(baseDir, "agents", ref+".yml"),
		}
	} else {
		candidates = []string{ref}
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			raw, rErr := os.ReadFile(p)
			if rErr != nil {
				return engine.AgentSpec{}, rErr
			}
			return decodeAgentSpec(raw, p)
		}
	}
	embeddedPath := "agents/" + ref + ".yaml"
	raw, err := embeddedAgents.ReadFile(embeddedPath)
	if err != nil {
		return engine.AgentSpec{}, fmt.Errorf("unknown agent %q (not found locally or in built-ins)", ref)
	}
	agent, err := decodeAgentSpec(raw, "embedded:"+embeddedPath)
	if err != nil || ref != "pi" {
		return agent, err
	}
	// Only the bundled Pi adapter owns these flags. Local agent specs are self-contained.
	if strings.TrimSpace(variant.Overlay) == "" {
		if variant.RequirePiStop {
			return engine.AgentSpec{}, fmt.Errorf("Pi Stop requires an overlay")
		}
		agent.Command = append(agent.Command, "--no-skills")
	} else {
		agent.Command = append(agent.Command, "--skill", "{{OVERLAY_DIR}}/skills", "--append-system-prompt", "{{OVERLAY_DIR}}/AGENTS.md")
		if variant.RequirePiStop {
			agent.Command = append(agent.Command, "-e", "{{OVERLAY_DIR}}/pylib/dfs_cli/data/hooks/pi-stop.ts")
		}
	}
	agent.Command = append(agent.Command, "--", "{{PROMPT}}")
	return agent, nil
}

func decodeAgentSpec(raw []byte, label string) (engine.AgentSpec, error) {
	var spec engine.AgentSpec
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&spec); err != nil {
		return engine.AgentSpec{}, fmt.Errorf("parse agent %s: %w", label, err)
	}
	if err := engine.ValidateAgentSpec(spec); err != nil {
		return engine.AgentSpec{}, err
	}
	return spec, nil
}
