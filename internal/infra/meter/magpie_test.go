package meter

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type stubCmdRunner struct {
	calls   [][]string
	ctxErrs []error
	out     string
	err     error
}

func (s *stubCmdRunner) Run(ctx context.Context, _ string, _ []string, name string, args ...string) (CmdResult, error) {
	s.calls = append(s.calls, append([]string{name}, args...))
	s.ctxErrs = append(s.ctxErrs, ctx.Err())
	return CmdResult{Stdout: s.out}, s.err
}

func TestMagpieProviderIssueRevokeDetachedAndPriceParsing(t *testing.T) {
	sr := &stubCmdRunner{out: `{"id":"gk_123","key":"sk-ephem-1","expires":"2026-12-19T01:00:00Z"}`}
	mp := NewMagpieProvider(MagpieOptions{
		Bin:      "magpie",
		BaseURL:  "http://127.0.0.1:3425",
		Runner:   sr,
		Accounts: []string{"acct-1"},
	})
	k, err := mp.IssueKey(t.Context(), "claude-sonnet-4-6", 250_000_000, 181)
	if err != nil {
		t.Fatalf("IssueKey: %v", err)
	}
	if k.ID != "gk_123" || k.Secret != "sk-ephem-1" {
		t.Fatalf("unexpected key: %+v", k)
	}
	joined := strings.Join(sr.calls[0], " ")
	for _, want := range []string{"gateway-key issue", "--ttl 4m", "--models claude-sonnet-4-6", "--cost 0.25", "--accounts acct-1", "--json"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %q", want, joined)
		}
	}

	// Revoke MUST succeed with a live detached context even when parent ctx is already cancelled.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := mp.RevokeKey(cancelled, k.ID); err != nil {
		t.Fatalf("RevokeKey with cancelled ctx: %v", err)
	}
	if sr.ctxErrs[1] != nil {
		t.Fatalf("RevokeKey passed already-cancelled ctx to runner: %v", sr.ctxErrs[1])
	}
	if got := strings.Join(sr.calls[1], " "); got != "magpie gateway-key remove gk_123" {
		t.Fatalf("unexpected revoke call: %q", got)
	}

	// Price parsing for real magpie CLI output format.
	priceRunner := &stubCmdRunner{out: "anthropic/claude-sonnet-4-6 · $3/$15 per 1M in/out · cache $0.30/$3.75\n"}
	mpPrice := NewMagpieProvider(MagpieOptions{Bin: "magpie", Runner: priceRunner})
	p, ok := mpPrice.LookupPrice(t.Context(), "anthropic/claude-sonnet-4-6")
	if !ok {
		t.Fatal("expected parsed magpie price")
	}
	if p.InputPer1MNanoUSD != 3_000_000_000 || p.OutputPer1MNanoUSD != 15_000_000_000 ||
		p.CacheReadPer1MNanoUSD != 300_000_000 || p.CacheWritePer1MNanoUSD != 3_750_000_000 {
		t.Fatalf("unexpected parsed price: %+v", p)
	}

	// Unrecognized output degrades cleanly (returns ok=false) so embedded catalog takes over.
	badRunner := &stubCmdRunner{out: "no price available"}
	mpBad := NewMagpieProvider(MagpieOptions{Bin: "magpie", Runner: badRunner})
	if _, ok := mpBad.LookupPrice(t.Context(), "unknown"); ok {
		t.Fatal("expected ok=false for unrecognized magpie price output")
	}
}

// ---- 1. Magpie price parsing fails closed on unknown / empty JSON ----

func TestParseMagpiePriceOutputRejectsUnknownOrEmptyJSON(t *testing.T) {
	bad := []string{
		`{}`,
		`{"error":"not found"}`,
		`{"input":3,"output":15}`,
		`{"input_per_1m_nano_usd":3000000000}`, // output missing
		`{"input_per_1m_nano_usd":3000000000,"output_per_1m_nano_usd":1,"surprise":1}`,
	}
	for _, raw := range bad {
		if p, ok := parseMagpiePriceOutput(raw); ok {
			t.Fatalf("parseMagpiePriceOutput(%s) = %+v, true; want false", raw, p)
		}
	}
	good := `{"input_per_1m_nano_usd":3000000000,"output_per_1m_nano_usd":15000000000,"cache_read_per_1m_nano_usd":300000000}`
	p, ok := parseMagpiePriceOutput(good)
	if !ok || p.InputPer1MNanoUSD != 3_000_000_000 || p.OutputPer1MNanoUSD != 15_000_000_000 || p.CacheReadPer1MNanoUSD != 300_000_000 {
		t.Fatalf("valid JSON misparsed: ok=%v p=%+v", ok, p)
	}

	// End to end: {} from magpie must fall through to ErrPriceMissing, never $0.00.
	mp := NewMagpieProvider(MagpieOptions{Runner: &stubCmdRunner{out: `{}`}})
	cat, err := NewPriceCatalog(nil, mp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cat.MustLookup(t.Context(), "definitely-unknown-model-xyz"); !errors.Is(err, ErrPriceMissing) {
		t.Fatalf("expected ErrPriceMissing, got %v", err)
	}
}

type funcRunner func(ctx context.Context, name string, args ...string) (CmdResult, error)

func (f funcRunner) Run(ctx context.Context, _ string, _ []string, name string, args ...string) (CmdResult, error) {
	return f(ctx, name, args...)
}

func TestMagpieDefaultBaseURLAndStatusPortDetection(t *testing.T) {
	// Fallback to 3425 when `magpie status` fails.
	failRunner := &stubCmdRunner{err: errors.New("status unavailable")}
	mpDefault := NewMagpieProvider(MagpieOptions{Bin: "magpie", Runner: failRunner})
	if got := mpDefault.BaseURL(); got != "http://127.0.0.1:3425" {
		t.Fatalf("default BaseURL() = %q, want %q", got, "http://127.0.0.1:3425")
	}

	// Detect custom listen address from `magpie status` with bounded <=2s timeout.
	var gotDeadline bool
	var gotWithin2s bool
	statusRunner := funcRunner(func(ctx context.Context, name string, args ...string) (CmdResult, error) {
		if name != "magpie" || len(args) != 1 || args[0] != "status" {
			return CmdResult{}, errors.New("unexpected command")
		}
		dl, ok := ctx.Deadline()
		gotDeadline = ok
		gotWithin2s = ok && time.Until(dl) <= 2*time.Second
		return CmdResult{Stdout: "magpie serves the gateway on 127.0.0.1:4199\n", ExitCode: 0}, nil
	})
	mpDetected := NewMagpieProvider(MagpieOptions{Bin: "magpie", Runner: statusRunner})
	if got := mpDetected.BaseURL(); got != "http://127.0.0.1:4199" {
		t.Fatalf("detected BaseURL() = %q, want %q", got, "http://127.0.0.1:4199")
	}
	if !gotDeadline || !gotWithin2s {
		t.Fatalf("status probe deadline invalid: hasDeadline=%v within2s=%v", gotDeadline, gotWithin2s)
	}

	// Explicit BaseURL skips status probe entirely.
	explicitRunner := &stubCmdRunner{out: "magpie serves the gateway on 127.0.0.1:4199\n"}
	mpExplicit := NewMagpieProvider(MagpieOptions{Bin: "magpie", BaseURL: "http://127.0.0.1:9999", Runner: explicitRunner})
	if got := mpExplicit.BaseURL(); got != "http://127.0.0.1:9999" {
		t.Fatalf("explicit BaseURL() = %q, want %q", got, "http://127.0.0.1:9999")
	}
	if len(explicitRunner.calls) != 0 {
		t.Fatalf("explicit BaseURL probed status unexpectedly: %v", explicitRunner.calls)
	}
}

func TestRevokeKeySurvivesParentCancelMidTeardown(t *testing.T) {
	runner := funcRunner(func(ctx context.Context, _ string, _ ...string) (CmdResult, error) {
		select {
		case <-ctx.Done():
			return CmdResult{}, ctx.Err()
		case <-time.After(200 * time.Millisecond):
			return CmdResult{}, nil
		}
	})
	mp := NewMagpieProvider(MagpieOptions{Runner: runner})
	parent, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel) // live at entry, cancelled mid-flight
	if err := mp.RevokeKey(parent, "gk_1"); err != nil {
		t.Fatalf("RevokeKey aborted by parent cancel: %v", err)
	}
}
