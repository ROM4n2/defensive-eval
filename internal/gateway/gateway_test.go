package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestComputeCostNanoUSDExactAndOverflow(t *testing.T) {
	price := ModelPrice{
		InputPer1MNanoUSD:      3_000_000_000,  // $3 / 1M
		OutputPer1MNanoUSD:     15_000_000_000, // $15 / 1M
		CacheReadPer1MNanoUSD:  300_000_000,    // $0.30 / 1M
		CacheWritePer1MNanoUSD: 3_750_000_000,  // $3.75 / 1M
	}
	got, err := ComputeCostNanoUSD(price, Usage{
		InputTokens:      1000, // 3,000,000
		OutputTokens:     200,  // 3,000,000
		CacheReadTokens:  1000, // 300,000
		CacheWriteTokens: 400,  // 1,500,000
		Complete:         true,
	})
	if err != nil || got != 7_800_000 {
		t.Fatalf("expected 7800000 nanoUSD, got %d err=%v", got, err)
	}
	if _, err := ComputeCostNanoUSD(ModelPrice{InputPer1MNanoUSD: -1}, Usage{InputTokens: 1}); err == nil {
		t.Fatal("negative price accepted")
	}
	if _, err := ComputeCostNanoUSD(price, Usage{InputTokens: -5}); err == nil {
		t.Fatal("negative tokens accepted")
	}
	if _, err := ComputeCostNanoUSD(ModelPrice{InputPer1MNanoUSD: math.MaxInt64}, Usage{InputTokens: math.MaxInt64}); err == nil {
		t.Fatal("overflow accepted")
	}
}

func TestMeteringProxyOpenAIAndAnthropicCodecs(t *testing.T) {
	const realKey = "sk-real-upstream-secret-999"
	var mu sync.Mutex
	var seenOpenAIAuth, seenAnthropicKey, seenAnthropicVer string
	var seenIncludeUsage bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1/chat/completions":
			mu.Lock()
			seenOpenAIAuth = r.Header.Get("Authorization")
			seenIncludeUsage = strings.Contains(string(body), `"include_usage":true`)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-1\",\"model\":\"m-openai\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-1\",\"model\":\"m-openai\",\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":200,\"prompt_tokens_details\":{\"cached_tokens\":400}}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "/v1/messages":
			mu.Lock()
			seenAnthropicKey = r.Header.Get("x-api-key")
			seenAnthropicVer = r.Header.Get("anthropic-version")
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_ant_1\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":1000,\"cache_creation_input_tokens\":200,\"cache_read_input_tokens\":500,\"output_tokens\":1}}}\n\n")
			_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":100}}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	price := ModelPrice{
		InputPer1MNanoUSD:      1_000_000_000, // 1000 nanoUSD / token
		OutputPer1MNanoUSD:     2_000_000_000, // 2000 nanoUSD / token
		CacheReadPer1MNanoUSD:  100_000_000,   // 100 nanoUSD / token
		CacheWritePer1MNanoUSD: 500_000_000,   // 500 nanoUSD / token
	}
	var intents []string
	var settled []int64
	proxy, err := StartMeteringProxy(ProxyConfig{
		ListenAddr:   "127.0.0.1:0",
		UpstreamBase: upstream.URL,
		UpstreamKey:  realKey,
		Price:        price,
		HasPrice:     true,
		MaxNanoUSD:   2_200_000, // allows 2 requests (~1.04M + ~1.35M = 2.39M), blocks 3rd
		AttemptToken: "att-1",
		OnIntent: func(_ context.Context, localReqID, source string) error {
			mu.Lock()
			intents = append(intents, localReqID+"|"+source)
			mu.Unlock()
			return nil
		},
		OnCharge: func(_ context.Context, localReqID, source string, cost *int64, upstreamID string) error {
			mu.Lock()
			if cost != nil {
				settled = append(settled, *cost)
			}
			mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	if strings.Contains(proxy.ProxyToken(), realKey) {
		t.Fatal("proxy token leaked real upstream key")
	}

	// Unauthorized request must be rejected.
	badReq, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1/messages", bytes.NewBufferString(`{"model":"x"}`))
	badReq.Header.Set("x-api-key", "wrong-token")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil || badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on wrong token, got resp=%v err=%v", badResp, err)
	}
	badResp.Body.Close()

	// 1) OpenAI streaming request.
	oaReq, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1/chat/completions", bytes.NewBufferString(`{"model":"m-openai","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	oaReq.Header.Set("Authorization", "Bearer "+proxy.ProxyToken())
	oaResp, err := http.DefaultClient.Do(oaReq)
	if err != nil || oaResp.StatusCode != http.StatusOK {
		t.Fatalf("openai request failed: resp=%v err=%v", oaResp, err)
	}
	_, _ = io.ReadAll(oaResp.Body)
	oaResp.Body.Close()

	// 2) Anthropic streaming request using x-api-key.
	anReq, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1/messages", bytes.NewBufferString(`{"model":"claude-sonnet-4-6","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	anReq.Header.Set("x-api-key", proxy.ProxyToken())
	anResp, err := http.DefaultClient.Do(anReq)
	if err != nil || anResp.StatusCode != http.StatusOK {
		t.Fatalf("anthropic request failed: resp=%v err=%v", anResp, err)
	}
	_, _ = io.ReadAll(anResp.Body)
	anResp.Body.Close()

	// 3) Third request must hit soft budget 429.
	capReq, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1/messages", bytes.NewBufferString(`{"model":"claude-sonnet-4-6"}`))
	capReq.Header.Set("Authorization", "Bearer "+proxy.ProxyToken())
	capResp, err := http.DefaultClient.Do(capReq)
	if err != nil || capResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 soft budget cap, got resp=%v err=%v", capResp, err)
	}
	capResp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if seenOpenAIAuth != "Bearer "+realKey || !seenIncludeUsage {
		t.Fatalf("openai upstream substitution failed: auth=%q include_usage=%v", seenOpenAIAuth, seenIncludeUsage)
	}
	if seenAnthropicKey != realKey || seenAnthropicVer != "2023-06-01" {
		t.Fatalf("anthropic upstream substitution failed: key=%q ver=%q", seenAnthropicKey, seenAnthropicVer)
	}
	if !proxy.SoftBlocked() {
		t.Fatal("expected SoftBlocked=true")
	}

	charges := proxy.Charges()
	if len(charges) != 2 {
		t.Fatalf("expected 2 charges, got %d", len(charges))
	}
	// OpenAI: uncached=600*1000 + out=200*2000 + cacheRead=400*100 = 600000 + 400000 + 40000 = 1_040_000
	if charges[0].UpstreamID != "chatcmpl-1" || charges[0].CostNanoUSD == nil || *charges[0].CostNanoUSD != 1_040_000 {
		t.Fatalf("unexpected openai charge: %+v", charges[0])
	}
	// Anthropic: in=1000*1000 + out=100*2000 + cacheRead=500*100 + cacheWrite=200*500 = 1000000 + 200000 + 50000 + 100000 = 1_350_000
	if charges[1].UpstreamID != "msg_ant_1" || charges[1].CostNanoUSD == nil || *charges[1].CostNanoUSD != 1_350_000 {
		t.Fatalf("unexpected anthropic charge: %+v", charges[1])
	}
	if len(intents) != 2 || len(settled) != 2 || settled[0] != 1_040_000 || settled[1] != 1_350_000 {
		t.Fatalf("callbacks mismatch: intents=%v settled=%v", intents, settled)
	}
}

func TestMockGatewayServesOpenAIAndAnthropic(t *testing.T) {
	gw, err := StartMockGateway("127.0.0.1:0", "n1")
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()

	req1, _ := http.NewRequest(http.MethodPost, gw.BaseURL()+"/chat/completions", bytes.NewBufferString(`{"model":"m1"}`))
	req1.Header.Set("Authorization", "Bearer "+MockGatewayAPIKey())
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil || resp1.StatusCode != http.StatusOK {
		t.Fatalf("mock openai failed: %v %v", resp1, err)
	}
	resp1.Body.Close()

	req2, _ := http.NewRequest(http.MethodPost, gw.BaseURL()+"/messages", bytes.NewBufferString(`{"model":"m2"}`))
	req2.Header.Set("x-api-key", MockGatewayAPIKey())
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil || resp2.StatusCode != http.StatusOK {
		t.Fatalf("mock anthropic failed: %v %v", resp2, err)
	}
	var antResp map[string]any
	if err := json.NewDecoder(resp2.Body).Decode(&antResp); err != nil || antResp["id"] != "msg_mock_1" {
		t.Fatalf("unexpected mock anthropic body: %v %v", antResp, err)
	}
	resp2.Body.Close()

	if len(gw.Requests()) != 2 {
		t.Fatalf("expected 2 mock requests, got %d", len(gw.Requests()))
	}
}

type stubRunner struct {
	calls [][]string
	out   string
}

func (s *stubRunner) Run(_ context.Context, _ string, _ []string, name string, args ...string) (CommandResult, error) {
	s.calls = append(s.calls, append([]string{name}, args...))
	return CommandResult{Stdout: s.out}, nil
}

func TestMagpieKeyIssuerIssueAndRevoke(t *testing.T) {
	sr := &stubRunner{out: `{"id":"gk_123","key":"sk-ephem-1","expires":"2026-12-19T01:00:00Z"}`}
	issuer := NewMagpieKeyIssuer("magpie", sr, "acct-1")
	k, err := issuer.Issue(t.Context(), "t1", "att1", "claude-sonnet-4-6", 250_000_000, 181)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if k.KeyID != "gk_123" || k.Secret != "sk-ephem-1" {
		t.Fatalf("unexpected key: %+v", k)
	}
	joined := strings.Join(sr.calls[0], " ")
	for _, want := range []string{"gateway-key issue", "--ttl 4m", "--models claude-sonnet-4-6", "--cost 0.25", "--accounts acct-1", "--json"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %q", want, joined)
		}
	}
	if err := issuer.Revoke(t.Context(), k.KeyID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if got := strings.Join(sr.calls[1], " "); got != "magpie gateway-key remove gk_123" {
		t.Fatalf("unexpected revoke call: %q", got)
	}
	if _, err := issuer.Issue(t.Context(), "t1", "att1", "", 100, 60); err == nil {
		t.Fatal("empty model_id accepted")
	}
	if got := formatNanoUSDDecimal(1_500_000_000); got != "1.5" {
		t.Fatalf("formatNanoUSDDecimal: got %q", got)
	}
	if got := fmt.Sprint(formatNanoUSDDecimal(2_000_000_000)); got != "2" {
		t.Fatalf("formatNanoUSDDecimal whole: got %q", got)
	}
}

func TestCodecJSONWithEmbeddedDataPrefixAndTruncatedAnthropicSSE(t *testing.T) {
	// Red Card #1 regression: JSON response containing literal "data:" in text must NOT route to SSE parser.
	antJSON := `{"id":"msg_json_1","model":"claude-sonnet-4-6","content":[{"type":"text","text":"Use data:image/png;base64,abc"}],"usage":{"input_tokens":1000,"output_tokens":500}}`
	gotAnt := (AnthropicMessagesCodec{}).ParseResponse("application/json", []byte(antJSON))
	if !gotAnt.Usage.Complete || gotAnt.Usage.InputTokens != 1000 || gotAnt.Usage.OutputTokens != 500 || gotAnt.UpstreamID != "msg_json_1" {
		t.Fatalf("JSON with embedded data: misparsed: %+v", gotAnt)
	}
	oaJSON := `{"id":"chatcmpl_json_1","model":"gpt-4o","choices":[{"message":{"content":"data: foo"}}],"usage":{"prompt_tokens":200,"completion_tokens":50}}`
	gotOA := (OpenAIChatCodec{}).ParseResponse("application/json", []byte(oaJSON))
	if !gotOA.Usage.Complete || gotOA.Usage.InputTokens != 200 || gotOA.Usage.OutputTokens != 50 {
		t.Fatalf("OpenAI JSON with embedded data: misparsed: %+v", gotOA)
	}

	// Red Card #2 regression: Truncated Anthropic SSE (message_start without message_delta) or error event must NOT mark Complete=true.
	truncSSE := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_t1\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":1000,\"output_tokens\":1}}}\n\n"
	gotTrunc := (AnthropicMessagesCodec{}).ParseResponse("text/event-stream", []byte(truncSSE))
	if gotTrunc.Usage.Complete {
		t.Fatalf("truncated Anthropic SSE erroneously marked Complete=true: %+v", gotTrunc)
	}
	errSSE := truncSSE + "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":5}}\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}\n\n"
	gotErr := (AnthropicMessagesCodec{}).ParseResponse("text/event-stream", []byte(errSSE))
	if gotErr.Usage.Complete {
		t.Fatalf("errored Anthropic SSE erroneously marked Complete=true: %+v", gotErr)
	}

	// UpstreamBase ending with /v1 must normalize cleanly without /v1/v1 double prefix.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, antJSON)
	}))
	defer upstream.Close()

	proxy, err := StartMeteringProxy(ProxyConfig{
		ListenAddr:   "127.0.0.1:0",
		UpstreamBase: upstream.URL + "/v1",
		UpstreamKey:  "sk-upstream",
		Price:        ModelPrice{InputPer1MNanoUSD: 1_000_000_000, OutputPer1MNanoUSD: 2_000_000_000},
		HasPrice:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	req, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1/messages", bytes.NewBufferString(`{"model":"claude-sonnet-4-6"}`))
	req.Header.Set("x-api-key", proxy.ProxyToken())
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("normalized /v1 upstream call failed: resp=%v err=%v", resp, err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	charges := proxy.Charges()
	if len(charges) != 1 || charges[0].CostNanoUSD == nil || *charges[0].CostNanoUSD != 2_000_000 {
		t.Fatalf("expected 2000000 nanoUSD charge, got %+v", charges)
	}
}
