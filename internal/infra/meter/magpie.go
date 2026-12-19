package meter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// MagpieOptions configures the optional Magpie upstream adapter.
type MagpieOptions struct {
	Bin      string
	BaseURL  string
	Runner   CmdRunner
	Accounts []string
}

// MagpieProvider adapts local Magpie CLI for ephemeral --cost keys and optional live price lookup.
// Deleting this file leaves the rest of internal/infra/meter 100% standalone.
type MagpieProvider struct {
	bin      string
	baseURL  string
	runner   CmdRunner
	accounts []string
}

const defaultMagpieBaseURL = "http://127.0.0.1:3425"

var magpieStatusAddrRe = regexp.MustCompile(`serves the gateway on (\S+)`)

// NewMagpieProvider builds a MagpieProvider with safe defaults.
func NewMagpieProvider(opts MagpieOptions) *MagpieProvider {
	bin := strings.TrimSpace(opts.Bin)
	if bin == "" {
		bin = "magpie"
	}
	runner := opts.Runner
	if runner == nil {
		runner = DefaultCmdRunner()
	}
	baseURL := strings.TrimSpace(opts.BaseURL)
	if baseURL == "" {
		baseURL = probeMagpieBaseURL(bin, runner)
	}
	return &MagpieProvider{
		bin:      bin,
		baseURL:  baseURL,
		runner:   runner,
		accounts: append([]string(nil), opts.Accounts...),
	}
}

func probeMagpieBaseURL(bin string, runner CmdRunner) string {
	probeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	res, err := runner.Run(probeCtx, "", nil, bin, "status")
	if err != nil || res.ExitCode != 0 {
		return defaultMagpieBaseURL
	}
	if match := magpieStatusAddrRe.FindStringSubmatch(res.Stdout); len(match) == 2 {
		return "http://" + match[1]
	}
	return defaultMagpieBaseURL
}

func (m *MagpieProvider) Name() string    { return "magpie" }
func (m *MagpieProvider) BaseURL() string { return m.baseURL }

// DetectMagpie checks whether the local Magpie CLI responds cleanly.
func DetectMagpie(ctx context.Context, bin string, runner CmdRunner) bool {
	if strings.TrimSpace(bin) == "" {
		bin = "magpie"
	}
	if runner == nil {
		runner = DefaultCmdRunner()
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	res, err := runner.Run(probeCtx, "", nil, bin, "--version")
	return err == nil && res.ExitCode == 0
}

// IssueKey mints a short-lived Magpie gateway key capped to model, ttlSeconds, and maxNanoUSD.
func (m *MagpieProvider) IssueKey(ctx context.Context, model string, maxNanoUSD, ttlSeconds int64) (EphemeralKey, error) {
	if m == nil || m.runner == nil {
		return EphemeralKey{}, errors.New("magpie command runner not configured")
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return EphemeralKey{}, errors.New("model is required to issue magpie gateway key")
	}
	if ttlSeconds <= 0 {
		return EphemeralKey{}, fmt.Errorf("ttl_seconds must be > 0, got %d", ttlSeconds)
	}
	if maxNanoUSD <= 0 {
		return EphemeralKey{}, fmt.Errorf("max_nano_usd must be > 0, got %d", maxNanoUSD)
	}
	ttlMin := max(int64(1), (ttlSeconds+59)/60)
	args := []string{
		"gateway-key", "issue",
		"--ttl", fmt.Sprintf("%dm", ttlMin),
		"--models", model,
		"--cost", FormatNanoUSD(maxNanoUSD),
	}
	if len(m.accounts) > 0 {
		args = append(args, "--accounts", strings.Join(m.accounts, ","))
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
		ID:        keyID,
		Secret:    secret,
		Model:     model,
		ExpiresAt: firstNonEmpty(parsed.ExpiresAt, parsed.Expires),
	}, nil
}

// RevokeKey removes a short-lived Magpie gateway key using a detached bounded context.
func (m *MagpieProvider) RevokeKey(ctx context.Context, keyID string) error {
	if m == nil || m.runner == nil || strings.TrimSpace(keyID) == "" {
		return nil
	}
	ctx, cancel := detachedTeardownCtx(ctx)
	defer cancel()
	_, err := m.runner.Run(ctx, "", nil, m.bin, "gateway-key", "remove", strings.TrimSpace(keyID))
	return err
}

var magpiePriceLineRe = regexp.MustCompile(`\$([0-9]+(?:\.[0-9]+)?)/\$([0-9]+(?:\.[0-9]+)?)\s+per\s+1M\s+in/out(?:\s*·\s*cache\s*\$([0-9]+(?:\.[0-9]+)?)/\$([0-9]+(?:\.[0-9]+)?))?`)

// LookupPrice queries `magpie model price <model>` and parses either JSON or Magpie's text format.
// Returns (ModelPrice{}, false) cleanly on failure or unrecognized output so fallback layers apply.
func (m *MagpieProvider) LookupPrice(ctx context.Context, model string) (ModelPrice, bool) {
	if m == nil || m.runner == nil || strings.TrimSpace(model) == "" {
		return ModelPrice{}, false
	}
	qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res, err := m.runner.Run(qCtx, "", nil, m.bin, "model", "price", strings.TrimSpace(model))
	if err != nil || res.ExitCode != 0 {
		return ModelPrice{}, false
	}
	return parseMagpiePriceOutput(res.Stdout)
}

func parseMagpiePriceOutput(raw string) (ModelPrice, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ModelPrice{}, false
	}
	if strings.HasPrefix(trimmed, "{") {
		// JSON is strict: unknown fields or missing required rates never degrade to $0.00.
		return parseMagpiePriceJSON(trimmed)
	}
	match := magpiePriceLineRe.FindStringSubmatch(trimmed)
	if len(match) < 3 {
		return ModelPrice{}, false
	}
	inNano, err1 := ParseDecimalUSDToNano(match[1])
	outNano, err2 := ParseDecimalUSDToNano(match[2])
	if err1 != nil || err2 != nil {
		return ModelPrice{}, false
	}
	var cacheRead, cacheWrite int64
	if len(match) >= 5 && match[3] != "" && match[4] != "" {
		var err3, err4 error
		cacheRead, err3 = ParseDecimalUSDToNano(match[3])
		cacheWrite, err4 = ParseDecimalUSDToNano(match[4])
		if err3 != nil || err4 != nil {
			return ModelPrice{}, false
		}
	}
	return ModelPrice{
		InputPer1MNanoUSD:      inNano,
		OutputPer1MNanoUSD:     outNano,
		CacheReadPer1MNanoUSD:  cacheRead,
		CacheWritePer1MNanoUSD: cacheWrite,
	}, true
}

// parseMagpiePriceJSON requires explicit input/output rates and rejects unknown fields.
func parseMagpiePriceJSON(raw string) (ModelPrice, bool) {
	var wire struct {
		In         *int64 `json:"input_per_1m_nano_usd"`
		Out        *int64 `json:"output_per_1m_nano_usd"`
		CacheRead  *int64 `json:"cache_read_per_1m_nano_usd"`
		CacheWrite *int64 `json:"cache_write_per_1m_nano_usd"`
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil || dec.More() || wire.In == nil || wire.Out == nil {
		return ModelPrice{}, false
	}
	p := ModelPrice{InputPer1MNanoUSD: *wire.In, OutputPer1MNanoUSD: *wire.Out}
	if wire.CacheRead != nil {
		p.CacheReadPer1MNanoUSD = *wire.CacheRead
	}
	if wire.CacheWrite != nil {
		p.CacheWritePer1MNanoUSD = *wire.CacheWrite
	}
	if validatePrice(p) != nil {
		return ModelPrice{}, false
	}
	return p, true
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
