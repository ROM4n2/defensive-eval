package meter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func guardCatalog(t *testing.T) *PriceCatalog {
	t.Helper()
	cat, err := NewPriceCatalog(PriceTable{"m": {InputPer1MNanoUSD: 1_000_000_000, OutputPer1MNanoUSD: 1_000_000_000}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return cat
}

func TestRequestGuardRequiresFrozenPriceAndBounds(t *testing.T) {
	cat := guardCatalog(t)
	good := RequestGuard{MaxRequests: 2, MaxInputTokens: 1000, MaxOutputTokens: 100, Overrun: "0.0001"}
	if err := cat.ValidateGuard("m", good, 1_000_000); err != nil {
		t.Fatalf("valid guard rejected: %v", err)
	}
	for name, tc := range map[string]struct {
		model string
		g     RequestGuard
		limit int64
	}{
		"zero limit":        {"m", good, 0},
		"zero requests":     {"m", RequestGuard{MaxRequests: 0, MaxInputTokens: 1000, MaxOutputTokens: 100, Overrun: "0"}, 1_000_000},
		"zero input":        {"m", RequestGuard{MaxRequests: 1, MaxInputTokens: 0, MaxOutputTokens: 100, Overrun: "0"}, 1_000_000},
		"zero output":       {"m", RequestGuard{MaxRequests: 1, MaxInputTokens: 1000, MaxOutputTokens: 0, Overrun: "0"}, 1_000_000},
		"bad overrun":       {"m", RequestGuard{MaxRequests: 1, MaxInputTokens: 1000, MaxOutputTokens: 100, Overrun: "x"}, 1_000_000},
		"missing override":  {"other", good, 1_000_000},
		"bare model absent": {"nope", good, 1_000_000},
	} {
		if err := cat.ValidateGuard(tc.model, tc.g, tc.limit); err == nil {
			t.Fatalf("%s: expected validation error", name)
		}
	}
	catNoInput, _ := NewPriceCatalog(PriceTable{"m": {InputPer1MNanoUSD: 0, OutputPer1MNanoUSD: 1_000_000_000}}, nil)
	if err := catNoInput.ValidateGuard("m", good, 1_000_000); err == nil {
		t.Fatal("guard accepted a price without a positive input rate")
	}
}

func TestRequestGuardPrepareRewritesBody(t *testing.T) {
	b := reservation{guard: RequestGuard{MaxOutputTokens: 100}}
	got, err := b.prepare([]byte(`{"model":"other","max_tokens":500,"n":5,"stream":true}`), "pinned")
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(got, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["model"] != "pinned" || fields["max_completion_tokens"] != float64(100) || fields["n"] != float64(1) || fields["stream"] != true {
		t.Fatalf("rewritten body wrong: %s", got)
	}
	if _, ok := fields["max_tokens"]; ok {
		t.Fatalf("max_tokens must be removed: %s", got)
	}
	got, err = b.prepare([]byte(`{"model":"pinned","max_completion_tokens":20}`), "pinned")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), `"max_completion_tokens":20`) {
		t.Fatalf("smaller request output cap must be preserved: %s", got)
	}
	for _, bad := range []string{`[]`, `null`, `{"max_tokens":0}`, `{"max_completion_tokens":-1}`, `{"max_tokens":"5"}`, `not-json`} {
		if _, err := b.prepare([]byte(bad), "pinned"); err == nil {
			t.Fatalf("prepare(%s) accepted invalid body", bad)
		}
	}
}

func guardTestProxy(t *testing.T, hits *atomic.Int64, usage string, guard *RequestGuard, limit int64, prior int) (*Proxy, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected upstream path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"u%d","model":"m","usage":%s}`, hits.Load(), usage)
	}))
	proxy, err := StartProxy(ProxyConfig{
		ListenAddr: "127.0.0.1:0", UpstreamBase: srv.URL, UpstreamKey: "k",
		DefaultModel: "m", RequireModelMatch: true,
		Catalog: guardCatalog(t), MaxNanoUSD: limit, Guard: guard, PriorRequests: prior,
	})
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	return proxy, func() {
		_ = proxy.Close(context.Background())
		srv.Close()
	}
}

func postChat(t *testing.T, proxy *Proxy, body string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1/chat/completions", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer "+proxy.ProxyToken())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestRequestGuardRejectsAfterMaxRequests(t *testing.T) {
	var hits atomic.Int64
	var seenModel, seenTokens, seenN []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenModel = append(seenModel, fmt.Sprint(body["model"]))
		seenTokens = append(seenTokens, fmt.Sprint(body["max_completion_tokens"]))
		_, hasMaxTokens := body["max_tokens"]
		if hasMaxTokens {
			t.Error("max_tokens must not reach upstream")
		}
		seenN = append(seenN, fmt.Sprint(body["n"]))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"u","model":"m","usage":{"prompt_tokens":10,"completion_tokens":0}}`)
	}))
	defer upstream.Close()
	cat := guardCatalog(t)
	proxy, err := StartProxy(ProxyConfig{
		ListenAddr: "127.0.0.1:0", UpstreamBase: upstream.URL, UpstreamKey: "k",
		DefaultModel: "m", RequireModelMatch: true, Catalog: cat, MaxNanoUSD: 1_000_000_000,
		Guard: &RequestGuard{MaxRequests: 2, MaxInputTokens: 1000, MaxOutputTokens: 100, Overrun: "0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Close(context.Background()) }()
	for i := 1; i <= 2; i++ {
		code, _ := postChat(t, proxy, `{"model":"m","max_tokens":500,"n":4}`)
		if code != http.StatusOK {
			t.Fatalf("request %d status=%d", i, code)
		}
	}
	code, body := postChat(t, proxy, `{"model":"m"}`)
	if code != http.StatusPaymentRequired || !strings.Contains(string(body), "request count limit reached") {
		t.Fatalf("41st-style request: code=%d body=%s", code, body)
	}
	if hits.Load() != 2 || !proxy.BudgetExceeded() || proxy.LimitReason() != "request count limit reached" {
		t.Fatalf("hits=%d budgetExceeded=%v reason=%q", hits.Load(), proxy.BudgetExceeded(), proxy.LimitReason())
	}
	for i := range seenModel {
		if seenModel[i] != "m" || seenTokens[i] != "100" || seenN[i] != "1" {
			t.Fatalf("upstream body rewritten wrong: model=%q tokens=%q n=%q", seenModel[i], seenTokens[i], seenN[i])
		}
	}
}

func TestRequestGuardReservationRefusesBeforeDispatch(t *testing.T) {
	// worst = 1000*$1/1M + 100*$1/1M = 1_100_000 nanoUSD.
	guard := &RequestGuard{MaxRequests: 5, MaxInputTokens: 1000, MaxOutputTokens: 100, Overrun: "0.0001"}
	var hits atomic.Int64
	proxy, closeFn := guardTestProxy(t, &hits, `{"prompt_tokens":10,"completion_tokens":0}`, guard, 900_000, 0)
	defer closeFn()
	code, body := postChat(t, proxy, `{"model":"m"}`)
	if code != http.StatusPaymentRequired || hits.Load() != 0 || !strings.Contains(string(body), "insufficient remaining budget for request reservation") {
		t.Fatalf("code=%d hits=%d body=%s", code, hits.Load(), body)
	}
	if !proxy.BudgetExceeded() {
		t.Fatal("refusal must report budget exceeded")
	}

	// Prior persisted requests count toward the request ceiling.
	var hits2 atomic.Int64
	proxy2, closeFn2 := guardTestProxy(t, &hits2, `{"prompt_tokens":10,"completion_tokens":0}`, guard, 1_000_000_000, 5)
	defer closeFn2()
	code, body = postChat(t, proxy2, `{"model":"m"}`)
	if code != http.StatusPaymentRequired || hits2.Load() != 0 || !strings.Contains(string(body), "request count limit reached") {
		t.Fatalf("prior-count refusal: code=%d hits=%d body=%s", code, hits2.Load(), body)
	}
}

func TestRequestGuardSoftLimitExhaustedRefuses(t *testing.T) {
	// One request costs 1_000_000 nanoUSD; overrun is large enough to admit it.
	guard := &RequestGuard{MaxRequests: 10, MaxInputTokens: 1000, MaxOutputTokens: 100, Overrun: "0.01"}
	var hits atomic.Int64
	proxy, closeFn := guardTestProxy(t, &hits, `{"prompt_tokens":1000,"completion_tokens":0}`, guard, 1_000_000, 0)
	defer closeFn()
	if code, body := postChat(t, proxy, `{"model":"m"}`); code != http.StatusOK {
		t.Fatalf("first request: code=%d body=%s", code, body)
	}
	code, body := postChat(t, proxy, `{"model":"m"}`)
	if code != http.StatusPaymentRequired || hits.Load() != 1 || !strings.Contains(string(body), "trial hard budget limit reached") {
		t.Fatalf("second request after limit: code=%d hits=%d body=%s", code, hits.Load(), body)
	}
}

func TestRequestGuardSerializesInFlightRequests(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(entered)
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"u","model":"m","usage":{"prompt_tokens":1000,"completion_tokens":0}}`)
	}))
	defer upstream.Close()
	// worst = 1_100_000 > actual cost 1_000_000; limit 1_500_000 admits only one.
	proxy, err := StartProxy(ProxyConfig{
		ListenAddr: "127.0.0.1:0", UpstreamBase: upstream.URL, UpstreamKey: "k",
		DefaultModel: "m", RequireModelMatch: true, Catalog: guardCatalog(t), MaxNanoUSD: 1_500_000,
		Guard: &RequestGuard{MaxRequests: 10, MaxInputTokens: 1000, MaxOutputTokens: 100, Overrun: "0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Close(context.Background()) }()
	statuses := make([]int, 2)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		statuses[0], _ = postChat(t, proxy, `{"model":"m"}`)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first request never reached upstream")
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		statuses[1], _ = postChat(t, proxy, `{"model":"m"}`)
	}()
	time.Sleep(100 * time.Millisecond)
	if hits.Load() != 1 {
		t.Fatalf("second request reached upstream while first was in flight: hits=%d", hits.Load())
	}
	close(release)
	wg.Wait()
	if hits.Load() != 1 || statuses[0] != http.StatusOK || statuses[1] != http.StatusPaymentRequired {
		t.Fatalf("hits=%d statuses=%v", hits.Load(), statuses)
	}
}

func TestRequestGuardRejectsNonChatAndHaltsOnMissingUsage(t *testing.T) {
	var hits atomic.Int64
	proxy, closeFn := guardTestProxy(t, &hits, `{"prompt_tokens":100}`, &RequestGuard{MaxRequests: 10, MaxInputTokens: 1000, MaxOutputTokens: 100, Overrun: "0"}, 1_000_000_000, 0)
	defer closeFn()
	req, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1/messages", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Authorization", "Bearer "+proxy.ProxyToken())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || hits.Load() != 0 || proxy.LimitReason() != "request guard only supports openai-chat" {
		t.Fatalf("non-chat status=%d hits=%d reason=%q", resp.StatusCode, hits.Load(), proxy.LimitReason())
	}

	var hits2 atomic.Int64
	proxy2, closeFn2 := guardTestProxy(t, &hits2, `{"prompt_tokens":100}`, &RequestGuard{MaxRequests: 10, MaxInputTokens: 1000, MaxOutputTokens: 100, Overrun: "0"}, 1_000_000_000, 0)
	defer closeFn2()
	if code, _ := postChat(t, proxy2, `{"model":"m"}`); code != http.StatusOK {
		t.Fatalf("first call status=%d", code)
	}
	if code, _ := postChat(t, proxy2, `{"model":"m"}`); code != http.StatusPaymentRequired {
		t.Fatalf("second call after incomplete usage status=%d", code)
	}
	if hits2.Load() != 1 || proxy2.LimitReason() != "missing or invalid billing evidence" {
		t.Fatalf("hits=%d reason=%q", hits2.Load(), proxy2.LimitReason())
	}
}
