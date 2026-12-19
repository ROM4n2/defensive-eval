package meter

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type staticPriceSource map[string]ModelPrice

func (s staticPriceSource) LookupPrice(_ context.Context, model string) (ModelPrice, bool) {
	p, ok := s[model]
	return p, ok
}

func TestComputeCostNanoUSDAndDecimalHelpers(t *testing.T) {
	price := ModelPrice{
		InputPer1MNanoUSD:      3_000_000_000,  // $3 / 1M
		OutputPer1MNanoUSD:     15_000_000_000, // $15 / 1M
		CacheReadPer1MNanoUSD:  300_000_000,    // $0.30 / 1M
		CacheWritePer1MNanoUSD: 3_750_000_000,  // $3.75 / 1M
	}
	got, err := ComputeCostNanoUSD(price, Usage{
		InputTokens:      1000,
		OutputTokens:     200,
		CacheReadTokens:  1000,
		CacheWriteTokens: 400,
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

	if n, err := ParseDecimalUSDToNano("0.25"); err != nil || n != 250_000_000 {
		t.Fatalf("ParseDecimalUSDToNano(0.25) = %d, %v", n, err)
	}
	if s := FormatNanoUSD(1_500_000_000); s != "1.5" {
		t.Fatalf("FormatNanoUSD(1.5e9) = %q", s)
	}
	if s := FormatNanoUSD(2_000_000_000); s != "2" {
		t.Fatalf("FormatNanoUSD(2e9) = %q", s)
	}
}

func TestPriceCatalogLayeringAndFailClosed(t *testing.T) {
	ctx := t.Context()
	override := PriceTable{
		"claude-sonnet-4-6": {InputPer1MNanoUSD: 99_000_000_000, OutputPer1MNanoUSD: 199_000_000_000},
	}
	live := staticPriceSource{
		"claude-sonnet-4-6": {InputPer1MNanoUSD: 5_000_000_000, OutputPer1MNanoUSD: 25_000_000_000},
		"live-only-model":   {InputPer1MNanoUSD: 1_000_000_000, OutputPer1MNanoUSD: 2_000_000_000},
	}
	cat, err := NewPriceCatalog(override, live)
	if err != nil {
		t.Fatalf("NewPriceCatalog: %v", err)
	}
	// Override beats live and embedded.
	p, ok := cat.Lookup(ctx, "claude-sonnet-4-6")
	if !ok || p.InputPer1MNanoUSD != 99_000_000_000 {
		t.Fatalf("expected override price, got ok=%v price=%+v", ok, p)
	}
	// Live beats embedded.
	p, ok = cat.Lookup(ctx, "live-only-model")
	if !ok || p.InputPer1MNanoUSD != 1_000_000_000 {
		t.Fatalf("expected live price, got ok=%v price=%+v", ok, p)
	}
	// Embedded fallback works with zero live source.
	standalone, err := NewPriceCatalog(nil, nil)
	if err != nil {
		t.Fatalf("NewPriceCatalog standalone: %v", err)
	}
	if _, ok := standalone.Lookup(ctx, "gpt-4o"); !ok {
		t.Fatal("expected embedded price for gpt-4o")
	}
	// Unknown model fails closed with ErrPriceMissing.
	if _, err := standalone.MustLookup(ctx, "definitely-unknown-model-xyz"); !errors.Is(err, ErrPriceMissing) {
		t.Fatalf("expected ErrPriceMissing, got %v", err)
	}
}

func TestAllFourCodecsJSONAndSSEEdgeCases(t *testing.T) {
	// 1. OpenAI Chat JSON with embedded "data:" must NOT route to SSE.
	oaChat := OpenAIChatCodec{}
	oaJSON := `{"id":"chatcmpl_1","model":"gpt-4o","choices":[{"message":{"content":"data: foo"}}],"usage":{"prompt_tokens":200,"completion_tokens":50,"prompt_tokens_details":{"cached_tokens":40}}}`
	gotOA := oaChat.ParseResponse("application/json", []byte(oaJSON))
	if !gotOA.Usage.Complete || gotOA.Usage.InputTokens != 160 || gotOA.Usage.CacheReadTokens != 40 || gotOA.Usage.OutputTokens != 50 {
		t.Fatalf("OpenAI Chat JSON misparsed: %+v", gotOA)
	}
	// OpenAI Chat SSE error event must NOT mark Complete=true.
	oaErrSSE := "data: {\"id\":\"c1\",\"model\":\"gpt-4o\",\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\nevent: error\ndata: {\"error\":{\"message\":\"boom\"}}\n\n"
	if oaChat.ParseResponse("text/event-stream", []byte(oaErrSSE)).Usage.Complete {
		t.Fatal("OpenAI Chat SSE with error event marked Complete=true")
	}

	// 2. OpenAI Responses JSON & SSE.
	oaResp := OpenAIResponsesCodec{}
	respJSON := `{"id":"resp_1","model":"gpt-4.1","output":[{"type":"message","content":[{"type":"output_text","text":"data: literal"}]}],"usage":{"input_tokens":500,"output_tokens":120,"input_tokens_details":{"cached_tokens":100}}}`
	gotResp := oaResp.ParseResponse("application/json", []byte(respJSON))
	if !gotResp.Usage.Complete || gotResp.UpstreamID != "resp_1" || gotResp.Usage.InputTokens != 400 || gotResp.Usage.CacheReadTokens != 100 || gotResp.Usage.OutputTokens != 120 {
		t.Fatalf("OpenAI Responses JSON misparsed: %+v", gotResp)
	}
	respSSE := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_2\",\"model\":\"gpt-4.1\"}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_2\",\"model\":\"gpt-4.1\",\"usage\":{\"input_tokens\":300,\"output_tokens\":80,\"input_tokens_details\":{\"cached_tokens\":50}}}}\n\n"
	gotRespSSE := oaResp.ParseResponse("text/event-stream", []byte(respSSE))
	if !gotRespSSE.Usage.Complete || gotRespSSE.Usage.InputTokens != 250 || gotRespSSE.Usage.CacheReadTokens != 50 || gotRespSSE.Usage.OutputTokens != 80 {
		t.Fatalf("OpenAI Responses SSE misparsed: %+v", gotRespSSE)
	}
	respTruncSSE := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_3\",\"model\":\"gpt-4.1\"}}\n\n"
	if oaResp.ParseResponse("text/event-stream", []byte(respTruncSSE)).Usage.Complete {
		t.Fatal("truncated OpenAI Responses SSE marked Complete=true")
	}
	respErrSSE := respSSE + "event: response.failed\ndata: {\"type\":\"response.failed\"}\n\n"
	if oaResp.ParseResponse("text/event-stream", []byte(respErrSSE)).Usage.Complete {
		t.Fatal("failed OpenAI Responses SSE marked Complete=true")
	}

	// 3. Anthropic Messages JSON & SSE.
	ant := AnthropicMessagesCodec{}
	antJSON := `{"id":"msg_1","model":"claude-sonnet-4-6","content":[{"type":"text","text":"data:image/png;base64,abc"}],"usage":{"input_tokens":1000,"output_tokens":500,"cache_read_input_tokens":200,"cache_creation_input_tokens":100}}`
	gotAnt := ant.ParseResponse("application/json", []byte(antJSON))
	if !gotAnt.Usage.Complete || gotAnt.Usage.InputTokens != 1000 || gotAnt.Usage.OutputTokens != 500 || gotAnt.Usage.CacheReadTokens != 200 || gotAnt.Usage.CacheWriteTokens != 100 {
		t.Fatalf("Anthropic JSON misparsed: %+v", gotAnt)
	}
	antTrunc := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_t\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":1000,\"output_tokens\":1}}}\n\n"
	if ant.ParseResponse("text/event-stream", []byte(antTrunc)).Usage.Complete {
		t.Fatal("truncated Anthropic SSE marked Complete=true")
	}
	antErr := antTrunc + "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":5}}\n\nevent: error\ndata: {\"type\":\"error\"}\n\n"
	if ant.ParseResponse("text/event-stream", []byte(antErr)).Usage.Complete {
		t.Fatal("errored Anthropic SSE marked Complete=true")
	}

	// 4. Google GenAI JSON & SSE.
	gem := GoogleGenAICodec{}
	if !gem.MatchesPath("/v1beta/models/gemini-2.5-pro:generateContent") || !gem.MatchesPath("/v1beta/models/gemini-2.5-flash:streamGenerateContent") {
		t.Fatal("GoogleGenAICodec failed to match standard paths")
	}
	gemJSON := `{"responseId":"gem_1","modelVersion":"gemini-2.5-pro","candidates":[{"content":{"parts":[{"text":"data: test"}]}}],"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":150,"thoughtsTokenCount":50,"cachedContentTokenCount":300}}`
	gotGem := gem.ParseResponse("application/json", []byte(gemJSON))
	if !gotGem.Usage.Complete || gotGem.UpstreamID != "gem_1" || gotGem.Model != "gemini-2.5-pro" ||
		gotGem.Usage.InputTokens != 700 || gotGem.Usage.CacheReadTokens != 300 || gotGem.Usage.OutputTokens != 200 {
		t.Fatalf("Google GenAI JSON misparsed: %+v", gotGem)
	}
	gemSSE := "data: {\"responseId\":\"gem_2\",\"modelVersion\":\"gemini-2.5-flash\",\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hi\"}]}}]}\n\n" +
		"data: {\"responseId\":\"gem_2\",\"modelVersion\":\"gemini-2.5-flash\",\"candidates\":[{\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":200,\"candidatesTokenCount\":80,\"cachedContentTokenCount\":50}}\n\n"
	gotGemSSE := gem.ParseResponse("text/event-stream", []byte(gemSSE))
	if !gotGemSSE.Usage.Complete || gotGemSSE.Usage.InputTokens != 150 || gotGemSSE.Usage.CacheReadTokens != 50 || gotGemSSE.Usage.OutputTokens != 80 {
		t.Fatalf("Google GenAI SSE misparsed: %+v", gotGemSSE)
	}
	gemErrSSE := gemSSE + "data: {\"error\":{\"code\":500,\"message\":\"internal\"}}\n\n"
	if gem.ParseResponse("text/event-stream", []byte(gemErrSSE)).Usage.Complete {
		t.Fatal("errored Google GenAI SSE marked Complete=true")
	}
}

func TestProxyFourProtocolsLocalHardBudgetAndMissingPriceFailClosed(t *testing.T) {
	const realKey = "sk-direct-real-key-999"
	var mu sync.Mutex
	var hitCount int
	var sawGemKeyHeader string
	var sawGemQueryKey string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hitCount++
		if strings.Contains(r.URL.Path, "gemini") {
			sawGemKeyHeader = r.Header.Get("x-goog-api-key")
			sawGemQueryKey = r.URL.Query().Get("key")
		}
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"oa-1","model":"m-test","usage":{"prompt_tokens":1000,"completion_tokens":0}}`)
		case "/v1/responses":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"resp-1","model":"m-test","usage":{"input_tokens":1000,"output_tokens":0}}`)
		case "/v1/messages":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"ant-1","model":"m-test","usage":{"input_tokens":1000,"output_tokens":0}}`)
		case "/v1beta/models/m-test:generateContent":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"responseId":"gem-1","modelVersion":"m-test","usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":0}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	// $1 / 1M input => 1000 tokens = 1_000_000 nanoUSD per request.
	cat, err := NewPriceCatalog(PriceTable{
		"m-test": {InputPer1MNanoUSD: 1_000_000_000, OutputPer1MNanoUSD: 2_000_000_000},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	direct := NewDirectUpstream("direct", upstream.URL, realKey)
	if direct.Name() != "direct" {
		t.Fatalf("unexpected upstream name: %q", direct.Name())
	}

	var onChargeCount int
	proxy, err := StartProxy(ProxyConfig{
		ListenAddr:   "127.0.0.1:0",
		UpstreamBase: upstream.URL + "/v1",
		UpstreamKey:  realKey,
		Catalog:      cat,
		MaxNanoUSD:   3_500_000, // allows 4th? NO: after 3rd (3M) < 3.5M so 4th allowed (4M >= 3.5M), 5th blocked!
		AttemptToken: "att-4p",
		OnCharge: func(_ context.Context, _ ChargeRecord) error {
			mu.Lock()
			onChargeCount++
			mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close(t.Context())

	// Missing price must fail closed BEFORE hitting upstream.
	missReq, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1/chat/completions", bytes.NewBufferString(`{"model":"unknown-paid-model"}`))
	missReq.Header.Set("Authorization", "Bearer "+proxy.ProxyToken())
	missResp, err := http.DefaultClient.Do(missReq)
	if err != nil || missResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 fail-closed for missing price, got resp=%v err=%v", missResp, err)
	}
	missResp.Body.Close()

	// Send one request per protocol.
	reqs := []struct {
		path string
		hdr  string
		val  string
		body string
	}{
		{"/v1/chat/completions", "Authorization", "Bearer " + proxy.ProxyToken(), `{"model":"m-test"}`},
		{"/v1/responses", "Authorization", "Bearer " + proxy.ProxyToken(), `{"model":"m-test"}`},
		{"/v1/messages", "x-api-key", proxy.ProxyToken(), `{"model":"m-test"}`},
		{"/v1beta/models/m-test:generateContent?key=" + proxy.ProxyToken(), "", "", `{"contents":[]}`},
	}
	for _, tc := range reqs {
		req, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+tc.path, bytes.NewBufferString(tc.body))
		if tc.hdr != "" {
			req.Header.Set(tc.hdr, tc.val)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("request %s failed: resp=%v err=%v", tc.path, resp, err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
	}

	// 5th request MUST be blocked by local hard budget cutoff (HTTP 402).
	blockReq, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1/chat/completions", bytes.NewBufferString(`{"model":"m-test"}`))
	blockReq.Header.Set("Authorization", "Bearer "+proxy.ProxyToken())
	blockResp, err := http.DefaultClient.Do(blockReq)
	if err != nil || blockResp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("expected 402 hard budget cutoff, got resp=%v err=%v", blockResp, err)
	}
	blockResp.Body.Close()

	if !proxy.BudgetExceeded() {
		t.Fatal("expected BudgetExceeded=true")
	}
	if proxy.TotalSpentNanoUSD() != 4_000_000 {
		t.Fatalf("expected 4000000 total spent, got %d", proxy.TotalSpentNanoUSD())
	}
	mu.Lock()
	defer mu.Unlock()
	if hitCount != 4 || onChargeCount != 4 {
		t.Fatalf("expected 4 upstream hits & 4 charges, got hits=%d charges=%d", hitCount, onChargeCount)
	}
	if sawGemKeyHeader != "" {
		// m-test path did not contain "gemini", check via direct call expectation separately.
	}
	_ = sawGemQueryKey
}

func TestGoogleGenAIKeySubstitutionAndQueryStrip(t *testing.T) {
	const realKey = "goog-real-secret"
	var sawHeader, sawQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawHeader = r.Header.Get("x-goog-api-key")
		sawQuery = r.URL.Query().Get("key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"responseId":"g1","modelVersion":"gemini-2.5-pro","usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}`)
	}))
	defer upstream.Close()

	cat, _ := NewPriceCatalog(nil, nil)
	proxy, err := StartProxy(ProxyConfig{
		ListenAddr:   "127.0.0.1:0",
		UpstreamBase: upstream.URL,
		UpstreamKey:  realKey,
		Catalog:      cat,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close(t.Context())

	req, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1beta/models/gemini-2.5-pro:generateContent?key="+proxy.ProxyToken(), bytes.NewBufferString(`{"contents":[]}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("gemini request failed: resp=%v err=%v", resp, err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	if sawHeader != realKey {
		t.Fatalf("expected upstream x-goog-api-key=%q, got %q", realKey, sawHeader)
	}
	if sawQuery != "" {
		t.Fatalf("expected ?key= stripped upstream, got %q", sawQuery)
	}
}

func TestProxyTruncatedStreamDoesNotChargeAndCloseWithCancelledCtx(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Length", "500")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"model\":\"gpt-4o\",\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":50}}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// Hijack and drop TCP connection early to trigger unexpected EOF.
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}
	}))
	defer upstream.Close()

	cat, _ := NewPriceCatalog(nil, nil)
	proxy, err := StartProxy(ProxyConfig{
		ListenAddr:   "127.0.0.1:0",
		UpstreamBase: upstream.URL,
		UpstreamKey:  "sk-test",
		Catalog:      cat,
	})
	if err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1/chat/completions", bytes.NewBufferString(`{"model":"gpt-4o","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+proxy.ProxyToken())
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
	}

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := proxy.Close(cancelledCtx); err != nil {
		t.Fatalf("Close with cancelled parent ctx failed: %v", err)
	}

	charges := proxy.Charges()
	if len(charges) != 1 || charges[0].CostNanoUSD != nil {
		t.Fatalf("truncated stream must not record settled cost: %+v", charges)
	}
}
