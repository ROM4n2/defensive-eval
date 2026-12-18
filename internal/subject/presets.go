package subject

import "strings"

// PresetOptions parameterizes built-in declarative Harness presets.
type PresetOptions struct {
	Binary       string
	Model        string
	MaxBudgetUSD string
	Tools        []string
	Disallowed   []string
	PromptPrefix string
}

// ClaudeCodePreset returns a thin declarative Spec for Anthropic Claude Code (--bare).
func ClaudeCodePreset(opts PresetOptions) Spec {
	bin := strings.TrimSpace(opts.Binary)
	if bin == "" {
		bin = "claude"
	}
	tools := opts.Tools
	if len(tools) == 0 {
		tools = []string{"Bash", "Edit", "Read", "Write", "Glob", "Grep"}
	}
	disallowed := opts.Disallowed
	if len(disallowed) == 0 {
		disallowed = []string{"WebSearch", "WebFetch"}
	}
	return Spec{
		Name:              "claude-code",
		Binary:            bin,
		BinaryEnvOverride: "DFS_EVAL_CLAUDE_BIN",
		Protocol:          "anthropic",
		BaseURLSuffix:     "", // Anthropic SDK appends /v1/messages itself
		EnvBaseURL:        "ANTHROPIC_BASE_URL",
		EnvAPIKey:         "ANTHROPIC_API_KEY",
		// IS_SANDBOX=1 is strictly for isolated Docker containers where Claude Code runs as root.
		ExtraEnv:          map[string]string{"IS_SANDBOX": "1"},
		PromptFlag:        "-p",
		BaseArgs: []string{
			"--bare",
			"--output-format", "json",
			"--no-session-persistence",
			"--dangerously-skip-permissions",
		},
		ModelFlag:      "--model",
		Model:          strings.TrimSpace(opts.Model),
		BudgetFlag:     "--max-budget-usd",
		MaxBudgetUSD:   strings.TrimSpace(opts.MaxBudgetUSD),
		ToolsFlag:      "--tools",
		Tools:          tools,
		DisallowedFlag: "--disallowedTools",
		Disallowed:     disallowed,
		ResultFormat:   "claude-json",
		PromptPrefix:   opts.PromptPrefix,
	}
}

// PiPreset returns a thin declarative Spec for Pi Coding Agent running against an OpenAI-compatible gateway.
func PiPreset(opts PresetOptions) Spec {
	bin := strings.TrimSpace(opts.Binary)
	if bin == "" {
		bin = "pi"
	}
	return Spec{
		Name:              "pi",
		Binary:            bin,
		BinaryEnvOverride: "DFS_EVAL_PI_BIN",
		Protocol:          "openai",
		BaseURLSuffix:     "/v1",
		EnvBaseURL:        "OPENAI_BASE_URL",
		EnvAPIKey:         "OPENAI_API_KEY",
		PromptFlag:         "-p",
		BaseArgs:           []string{"--no-session", "--no-context-files", "--no-extensions", "--no-skills", "--no-prompt-templates", "--no-mcp"},
		ModelFlag:          "--model",
		Model:              strings.TrimSpace(opts.Model),
		ResultFormat:       "raw",
		ModelsConfigFormat: "pi-models-json",
		PromptPrefix:       opts.PromptPrefix,
	}
}
