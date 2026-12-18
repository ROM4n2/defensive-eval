package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// IssuedKey holds a short-lived scoped upstream gateway key; Secret must never be persisted to logs or artifacts.
type IssuedKey struct {
	KeyID     string
	Secret    string
	ModelID   string
	ExpiresAt string
}

// MagpieKeyIssuer wraps `magpie gateway-key issue|remove` through the CommandRunner seam.
type MagpieKeyIssuer struct {
	bin      string
	runner   CommandRunner
	accounts []string
}

// NewMagpieKeyIssuer constructs a MagpieKeyIssuer with optional default account restrictions.
func NewMagpieKeyIssuer(bin string, runner CommandRunner, accounts ...string) *MagpieKeyIssuer {
	if strings.TrimSpace(bin) == "" {
		bin = "magpie"
	}
	return &MagpieKeyIssuer{bin: bin, runner: runner, accounts: accounts}
}

// Issue mints a scoped Magpie gateway key restricted to modelID, ttlSeconds, and maxNanoUSD.
func (m *MagpieKeyIssuer) Issue(ctx context.Context, _, _, modelID string, maxNanoUSD, ttlSeconds int64) (IssuedKey, error) {
	if m == nil || m.runner == nil {
		return IssuedKey{}, errors.New("magpie command runner not configured")
	}
	if strings.TrimSpace(modelID) == "" {
		return IssuedKey{}, errors.New("model_id is required to issue gateway key")
	}
	if ttlSeconds <= 0 {
		return IssuedKey{}, fmt.Errorf("ttl_seconds must be > 0, got %d", ttlSeconds)
	}
	if maxNanoUSD <= 0 {
		return IssuedKey{}, fmt.Errorf("max_nano_usd must be > 0, got %d", maxNanoUSD)
	}
	ttlMin := (ttlSeconds + 59) / 60
	if ttlMin < 1 {
		ttlMin = 1
	}
	args := []string{
		"gateway-key", "issue",
		"--ttl", fmt.Sprintf("%dm", ttlMin),
		"--models", strings.TrimSpace(modelID),
		"--cost", formatNanoUSDDecimal(maxNanoUSD),
	}
	if len(m.accounts) > 0 {
		args = append(args, "--accounts", strings.Join(m.accounts, ","))
	}
	args = append(args, "--json")

	res, err := m.runner.Run(ctx, "", nil, m.bin, args...)
	if err != nil {
		return IssuedKey{}, fmt.Errorf("magpie gateway-key issue failed (exit=%d): %w", res.ExitCode, err)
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
		return IssuedKey{}, fmt.Errorf("parse magpie gateway-key JSON: %w", err)
	}
	keyID := firstNonEmpty(parsed.ID, parsed.KeyID)
	secret := firstNonEmpty(parsed.Key, parsed.APIKey, parsed.Secret, parsed.Token)
	if keyID == "" || secret == "" {
		return IssuedKey{}, errors.New("magpie gateway-key JSON missing key id or secret")
	}
	return IssuedKey{
		KeyID:     keyID,
		Secret:    secret,
		ModelID:   strings.TrimSpace(modelID),
		ExpiresAt: firstNonEmpty(parsed.ExpiresAt, parsed.Expires),
	}, nil
}

// Revoke removes a short-lived Magpie gateway key cleanly after attempt completion.
func (m *MagpieKeyIssuer) Revoke(ctx context.Context, keyID string) error {
	if m == nil || m.runner == nil || strings.TrimSpace(keyID) == "" {
		return nil
	}
	_, err := m.runner.Run(ctx, "", nil, m.bin, "gateway-key", "remove", strings.TrimSpace(keyID))
	return err
}

func formatNanoUSDDecimal(nano int64) string {
	const scale = uint64(1_000_000_000)
	neg := nano < 0
	var mag uint64
	if neg {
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
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
