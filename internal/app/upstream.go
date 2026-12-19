package app

import (
	"context"
	"fmt"
	"os"
	"strings"

	"dfs-eval/internal/engine"
	"dfs-eval/internal/infra/meter"
)

// resolveUpstream builds the L1 UpstreamProvider according to eval.yaml's `upstream` switch.
// Magpie wiring is strictly isolated here and in internal/infra/meter/magpie.go.
func resolveUpstream(ctx context.Context, cfg EvalConfig, protocol string) (meter.UpstreamProvider, error) {
	if useMagpieUpstream(ctx, cfg) {
		return meter.NewMagpieProvider(meter.MagpieOptions{
			Bin:      cfg.MagpieBin,
			BaseURL:  strings.TrimSpace(cfg.BaseURL),
			Accounts: cfg.MagpieAccounts,
		}), nil
	}
	return resolveDirectUpstream(cfg, protocol)
}

func useMagpieUpstream(ctx context.Context, cfg EvalConfig) bool {
	mode := strings.TrimSpace(cfg.Upstream)
	if mode == "" {
		mode = "auto"
	}
	if mode == "magpie" {
		return true
	}
	return mode == "auto" &&
		strings.TrimSpace(cfg.BaseURL) == "" &&
		strings.TrimSpace(cfg.APIKeyEnv) == "" &&
		meter.DetectMagpie(ctx, cfg.MagpieBin, nil)
}

func resolveDirectUpstream(cfg EvalConfig, protocol string) (meter.UpstreamProvider, error) {
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = defaultBaseURLForProtocol(protocol)
	}
	apiKey := ""
	apiKeyEnv := strings.TrimSpace(cfg.APIKeyEnv)
	if apiKeyEnv != "" {
		apiKey = os.Getenv(apiKeyEnv)
	} else {
		apiKey = defaultAPIKeyForProtocol(protocol)
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("no API key found for direct upstream (set api_key_env or standard provider key env)")
	}
	return meter.NewDirectUpstream("direct", baseURL, apiKey), nil
}

func defaultBaseURLForProtocol(protocol string) string {
	switch protocol {
	case "anthropic-messages":
		return "https://api.anthropic.com"
	case "google-genai":
		return "https://generativelanguage.googleapis.com"
	default:
		return "https://api.openai.com"
	}
}

func defaultAPIKeyForProtocol(protocol string) string {
	switch protocol {
	case "anthropic-messages":
		return os.Getenv("ANTHROPIC_API_KEY")
	case "google-genai":
		if k := os.Getenv("GEMINI_API_KEY"); k != "" {
			return k
		}
		return os.Getenv("GOOGLE_API_KEY")
	default:
		return os.Getenv("OPENAI_API_KEY")
	}
}

func resolveVariantUpstreams(ctx context.Context, cfg EvalConfig, variants []engine.VariantSpec) ([]engine.VariantSpec, error) {
	out := make([]engine.VariantSpec, len(variants))
	copy(out, variants)
	if useMagpieUpstream(ctx, cfg) {
		up := meter.NewMagpieProvider(meter.MagpieOptions{
			Bin:      cfg.MagpieBin,
			BaseURL:  strings.TrimSpace(cfg.BaseURL),
			Accounts: cfg.MagpieAccounts,
		})
		for i := range out {
			out[i].Upstream = up
		}
		return out, nil
	}
	byProto := map[string]meter.UpstreamProvider{}
	for i := range out {
		proto := strings.TrimSpace(out[i].Agent.Protocol)
		up, ok := byProto[proto]
		if !ok {
			var err error
			up, err = resolveDirectUpstream(cfg, proto)
			if err != nil {
				return nil, fmt.Errorf("variant %q (%s): %w", out[i].Name, proto, err)
			}
			byProto[proto] = up
		}
		out[i].Upstream = up
	}
	return out, nil
}
