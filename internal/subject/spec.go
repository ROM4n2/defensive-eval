package subject

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"dfs-eval/internal/evalproc"
)

var (
	safeEnvKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	dockerRefRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,255}$`)
)

// Spec is a declarative description of any CLI-based Agent/Harness wrapped behind eval-process/1.
// Adding a new Harness requires only a Spec JSON/preset, never a new Go sandbox implementation.
type Spec struct {
	Name              string            `json:"name"`
	Binary            string            `json:"binary"`
	BinaryEnvOverride string            `json:"binary_env_override,omitempty"`
	Protocol          string            `json:"protocol"` // "openai" | "anthropic"
	BaseURLSuffix     string            `json:"base_url_suffix,omitempty"`
	EnvBaseURL        string            `json:"env_base_url,omitempty"`
	EnvAPIKey         string            `json:"env_api_key,omitempty"`
	ExtraEnv          map[string]string `json:"extra_env,omitempty"`
	PromptFlag        string            `json:"prompt_flag,omitempty"`
	BaseArgs          []string          `json:"base_args,omitempty"`
	ModelFlag         string            `json:"model_flag,omitempty"`
	Model             string            `json:"model,omitempty"`
	BudgetFlag        string            `json:"budget_flag,omitempty"`
	MaxBudgetUSD      string            `json:"max_budget_usd,omitempty"`
	ToolsFlag         string            `json:"tools_flag,omitempty"`
	Tools             []string          `json:"tools,omitempty"`
	DisallowedFlag    string            `json:"disallowed_flag,omitempty"`
	Disallowed        []string          `json:"disallowed,omitempty"`
	ResultFormat       string            `json:"result_format"` // "claude-json" | "json-result" | "raw"
	ModelsConfigFormat string            `json:"models_config_format,omitempty"` // "" | "pi-models-json"
	PromptPrefix       string            `json:"prompt_prefix,omitempty"`
}

// ValidateSpec enforces fail-closed validation on a declarative Harness Spec.
func ValidateSpec(s Spec) error {
	if strings.TrimSpace(s.Name) == "" {
		return errors.New("subject spec missing name")
	}
	if strings.TrimSpace(s.Binary) == "" {
		return errors.New("subject spec missing binary")
	}
	switch s.Protocol {
	case "openai", "anthropic", "":
	default:
		return fmt.Errorf("unsupported subject protocol %q", s.Protocol)
	}
	switch s.ResultFormat {
	case "claude-json", "json-result", "raw":
	default:
		return fmt.Errorf("unsupported subject result_format %q", s.ResultFormat)
	}
	switch s.ModelsConfigFormat {
	case "", "pi-models-json":
	default:
		return fmt.Errorf("unsupported subject models_config_format %q", s.ModelsConfigFormat)
	}
	for _, key := range []string{s.BinaryEnvOverride, s.EnvBaseURL, s.EnvAPIKey} {
		if key != "" && !safeEnvKeyRe.MatchString(key) {
			return fmt.Errorf("unsafe env var name %q", key)
		}
	}
	for k := range s.ExtraEnv {
		if !safeEnvKeyRe.MatchString(k) {
			return fmt.Errorf("unsafe extra_env key %q", k)
		}
	}
	return nil
}

// Capabilities returns the standard eval-process/1 capabilities supported by the shared entrypoint.
func Capabilities() evalproc.Capabilities {
	return evalproc.Capabilities{
		Protocol: evalproc.Protocol,
		Inputs:   []string{"engineering/1", "state/1", "exit/1"},
		Outputs:  []string{"engineering.candidate/1", "state/1.out", "exit/1.out"},
		Events:   false,
	}
}
