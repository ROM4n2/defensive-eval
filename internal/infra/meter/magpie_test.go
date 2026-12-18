package meter

import (
	"context"
	"strings"
	"testing"
)

type stubCmdRunner struct {
	calls    [][]string
	ctxErrs  []error
	out      string
	err      error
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
