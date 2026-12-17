package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"dfs-eval/internal/preflight"
)

// KeyRequest describes a scoped per-trial ephemeral gateway key request.
type KeyRequest struct {
	TrialKey       string
	ModelID        string
	TTLSeconds     int64
	MaxCostNanoUSD int64
	Accounts       []string
}

// EphemeralKey holds a short-lived trial gateway key; Secret must never be persisted to logs or reports.
type EphemeralKey struct {
	KeyID     string
	Secret    string
	ModelID   string
	ExpiresAt string
}

// GatewayKeyIssuer abstracts per-trial short-lived gateway key minting.
type GatewayKeyIssuer interface {
	Issue(ctx context.Context, req KeyRequest) (EphemeralKey, error)
}

// MagpieKeyIssuer wraps `magpie gateway-key issue` using a CommandRunner seam.
type MagpieKeyIssuer struct {
	bin    string
	runner preflight.CommandRunner
}

// NewMagpieKeyIssuer creates a MagpieKeyIssuer. When runner is nil, defaults to no-op fail-closed error until configured.
func NewMagpieKeyIssuer(bin string, cmdRunner preflight.CommandRunner) *MagpieKeyIssuer {
	if strings.TrimSpace(bin) == "" {
		bin = "magpie"
	}
	return &MagpieKeyIssuer{
		bin:    bin,
		runner: cmdRunner,
	}
}

// Issue mints a scoped Magpie gateway key restricted to req.ModelID, req.TTLSeconds, and req.MaxCostNanoUSD.
func (m *MagpieKeyIssuer) Issue(ctx context.Context, req KeyRequest) (EphemeralKey, error) {
	if m == nil || m.runner == nil {
		return EphemeralKey{}, errors.New("magpie command runner not configured")
	}
	if strings.TrimSpace(req.ModelID) == "" {
		return EphemeralKey{}, errors.New("model_id is required to issue gateway key")
	}
	if req.TTLSeconds <= 0 {
		return EphemeralKey{}, fmt.Errorf("ttl_seconds must be > 0, got %d", req.TTLSeconds)
	}
	if req.MaxCostNanoUSD <= 0 {
		return EphemeralKey{}, fmt.Errorf("max_cost_nano_usd must be > 0, got %d", req.MaxCostNanoUSD)
	}

	ttlMin := (req.TTLSeconds + 59) / 60
	if ttlMin < 1 {
		ttlMin = 1
	}
	args := []string{
		"gateway-key", "issue",
		"--ttl", fmt.Sprintf("%dm", ttlMin),
		"--models", strings.TrimSpace(req.ModelID),
		"--cost", formatNanoUSDDecimal(req.MaxCostNanoUSD),
	}
	if len(req.Accounts) > 0 {
		args = append(args, "--accounts", strings.Join(req.Accounts, ","))
	}
	args = append(args, "--json")

	res, err := m.runner.Run(ctx, "", nil, m.bin, args...)
	if err != nil {
		return EphemeralKey{}, fmt.Errorf("magpie gateway-key issue failed (exit=%d): %w", res.ExitCode, err)
	}

	var parsed struct {
		ID        string `json:"id"`
		KeyID     string `json:"key_id"`
		Key       string `json:"key"`
		APIKey    string `json:"api_key"`
		Secret    string `json:"secret"`
		Token     string `json:"token"`
		Expires   string `json:"expires"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &parsed); err != nil {
		return EphemeralKey{}, fmt.Errorf("parse magpie gateway-key JSON: %w", err)
	}
	keyID := firstNonEmpty(parsed.ID, parsed.KeyID)
	secret := firstNonEmpty(parsed.Key, parsed.APIKey, parsed.Secret, parsed.Token)
	if keyID == "" || secret == "" {
		return EphemeralKey{}, errors.New("magpie gateway-key JSON missing key id or secret")
	}
	return EphemeralKey{
		KeyID:     keyID,
		Secret:    secret,
		ModelID:   req.ModelID,
		ExpiresAt: firstNonEmpty(parsed.ExpiresAt, parsed.Expires),
	}, nil
}

// Revoke removes a short-lived Magpie gateway key cleanly after trial completion.
func (m *MagpieKeyIssuer) Revoke(ctx context.Context, keyID string) error {
	if m == nil || m.runner == nil || strings.TrimSpace(keyID) == "" {
		return nil
	}
	_, err := m.runner.Run(ctx, "", nil, m.bin, "gateway-key", "remove", strings.TrimSpace(keyID))
	return err
}

// formatNanoUSDDecimal formats fixed-precision nano-USD into an exact decimal USD string without float drift.
func formatNanoUSDDecimal(nano int64) string {
	const scale = uint64(1_000_000_000)
	neg := nano < 0
	var mag uint64
	if neg {
		// Safe for math.MinInt64 without signed overflow.
		mag = uint64(-(nano + 1)) + 1
	} else {
		mag = uint64(nano)
	}
	whole := mag / scale
	frac := mag % scale
	prefix := ""
	if neg {
		prefix = "-"
	}
	if frac == 0 {
		return fmt.Sprintf("%s%d", prefix, whole)
	}
	fracStr := strings.TrimRight(fmt.Sprintf("%09d", frac), "0")
	return fmt.Sprintf("%s%d.%s", prefix, whole, fracStr)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
