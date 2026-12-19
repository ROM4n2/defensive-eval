package meter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- 2. Google path hardening ----

func TestGoogleGenAIMatchesPathRejectsTraversal(t *testing.T) {
	g := GoogleGenAICodec{}
	for _, p := range []string{
		"/v1beta/models/../gpt-4o:generateContent",
		"/v1beta/models/..:generateContent",
		"/v1beta/models/.:generateContent",
		"/v1beta/models/:generateContent",
		"/v1beta/models/a/b:streamGenerateContent",
		"/v1beta/models/a b:generateContent",
	} {
		if g.MatchesPath(p) {
			t.Fatalf("MatchesPath(%q) = true; want false", p)
		}
	}
	for _, p := range []string{
		"/v1beta/models/gemini-2.5-pro:generateContent",
		"/v1/models/gemini_2.0-flash:streamGenerateContent",
	} {
		if !g.MatchesPath(p) {
			t.Fatalf("MatchesPath(%q) = false; want true", p)
		}
	}
}

// ---- 3. Strict SSE across all four codecs ----

func sseData(s string) string { return "data: " + s + "\n\n" }

func TestSSEStrictTerminalMalformedMultilineAndLargeLines(t *testing.T) {
	chatUsage := `{"id":"c1","model":"gpt-4o","usage":{"prompt_tokens":10,"completion_tokens":2}}`
	antStart := "event: message_start\n" + sseData(`{"type":"message_start","message":{"id":"m1","model":"claude","usage":{"input_tokens":10,"output_tokens":1}}}`)
	antDelta := "event: message_delta\n" + sseData(`{"type":"message_delta","usage":{"output_tokens":5}}`)
	antStop := "event: message_stop\n" + sseData(`{"type":"message_stop"}`)
	respDone := "event: response.completed\n" + sseData(`{"type":"response.completed","response":{"id":"r1","model":"gpt-4.1","usage":{"input_tokens":3,"output_tokens":4}}}`)
	gemMid := sseData(`{"responseId":"g1","modelVersion":"gemini","candidates":[{"content":{"parts":[{"text":"hi"}]}}]}`)
	gemEnd := sseData(`{"responseId":"g1","modelVersion":"gemini","candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":2}}`)
	gemNoFinish := sseData(`{"responseId":"g1","modelVersion":"gemini","usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":2}}`)

	cases := []struct {
		name     string
		codec    Codec
		body     string
		complete bool
	}{
		{"chat happy", OpenAIChatCodec{}, sseData(chatUsage) + sseData("[DONE]"), true},
		{"chat missing DONE", OpenAIChatCodec{}, sseData(chatUsage), false},
		{"chat malformed data", OpenAIChatCodec{}, sseData(chatUsage) + sseData("{not json") + sseData("[DONE]"), false},
		{"chat multi-line data", OpenAIChatCodec{}, "data: {\"id\":\"c1\",\"model\":\"gpt-4o\",\ndata: \"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\n" + sseData("[DONE]"), true},
		{"responses happy", OpenAIResponsesCodec{}, respDone, true},
		{"responses malformed data", OpenAIResponsesCodec{}, respDone + sseData("{oops"), false},
		{"anthropic happy", AnthropicMessagesCodec{}, antStart + antDelta + antStop, true},
		{"anthropic missing message_stop", AnthropicMessagesCodec{}, antStart + antDelta, false},
		{"anthropic malformed data", AnthropicMessagesCodec{}, antStart + antDelta + sseData("{oops") + antStop, false},
		{"gemini happy", GoogleGenAICodec{}, gemMid + gemEnd, true},
		{"gemini missing finishReason", GoogleGenAICodec{}, gemMid + gemNoFinish, false},
		{"gemini malformed data", GoogleGenAICodec{}, gemMid + gemEnd + sseData("{oops"), false},
	}
	for _, tc := range cases {
		got := tc.codec.ParseResponse("text/event-stream", []byte(tc.body))
		if got.Usage.Complete != tc.complete {
			t.Errorf("%s: Complete=%v, want %v (%+v)", tc.name, got.Usage.Complete, tc.complete, got)
		}
	}

	// Multi-line assembly must preserve usage values, not just flag completion.
	ml := OpenAIChatCodec{}.ParseResponse("text/event-stream", []byte(cases[3].body))
	if ml.Usage.InputTokens != 10 || ml.Usage.OutputTokens != 2 || ml.UpstreamID != "c1" {
		t.Fatalf("multi-line chat misparsed: %+v", ml)
	}

	// Lines > 4 MiB (old cap) up to 32 MiB must parse.
	big := strings.Repeat("a", 20<<20)
	bigBody := sseData(`{"id":"c1","model":"gpt-4o","pad":"`+big+`","usage":{"prompt_tokens":10,"completion_tokens":2}}`) + sseData("[DONE]")
	if got := (OpenAIChatCodec{}).ParseResponse("text/event-stream", []byte(bigBody)); !got.Usage.Complete || got.Usage.InputTokens != 10 {
		t.Fatalf("20 MiB SSE line not parsed: %+v", got.Usage)
	}
}

// ---- 4. price_missing JSON + unversioned path normalization ----

func TestProxyPriceMissingIsValidJSONAndUnversionedPathsNormalized(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"x","model":"m-test","usage":{"prompt_tokens":1,"completion_tokens":1,"input_tokens":1,"output_tokens":1}}`)
	}))
	defer upstream.Close()

	cat, err := NewPriceCatalog(PriceTable{"m-test": {InputPer1MNanoUSD: 1, OutputPer1MNanoUSD: 1}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := StartProxy(ProxyConfig{ListenAddr: "127.0.0.1:0", UpstreamBase: upstream.URL + "/v1", Catalog: cat})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close(t.Context())

	post := func(path, body string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+proxy.ProxyToken())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	resp := post("/v1/chat/completions", `{"model":"we\"ird\\model"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	var env struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("price_missing body is not valid JSON: %v", err)
	}
	if env.Error.Type != "price_missing" || !strings.Contains(env.Error.Message, `we"ird\model`) {
		t.Fatalf("unexpected envelope: %+v", env)
	}

	for _, p := range []string{"/chat/completions", "/responses", "/messages"} {
		r := post(p, `{"model":"m-test"}`)
		_, _ = io.Copy(io.Discard, r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", p, r.StatusCode)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"}
	if len(paths) != len(want) {
		t.Fatalf("upstream paths = %v, want %v", paths, want)
	}
	for i := range want {
		if paths[i] != want[i] {
			t.Fatalf("upstream paths = %v, want %v", paths, want)
		}
	}
}

// ---- 5. Negative / overflow tokens, decimal parser, OnCharge errors ----

func TestNegativeAndOverflowTokensMarkUsageIncomplete(t *testing.T) {
	cases := []struct {
		name  string
		codec Codec
		body  string
	}{
		{"chat negative", OpenAIChatCodec{}, `{"id":"a","model":"m","usage":{"prompt_tokens":-5,"completion_tokens":1}}`},
		{"chat overflow", OpenAIChatCodec{}, `{"id":"a","model":"m","usage":{"prompt_tokens":9223372036854775807,"completion_tokens":1}}`},
		{"responses negative", OpenAIResponsesCodec{}, `{"id":"a","model":"m","usage":{"input_tokens":1,"output_tokens":-1}}`},
		{"responses overflow", OpenAIResponsesCodec{}, `{"id":"a","model":"m","usage":{"input_tokens":9223372036854775807,"output_tokens":9223372036854775807}}`},
		{"anthropic negative", AnthropicMessagesCodec{}, `{"id":"a","model":"m","usage":{"input_tokens":-1,"output_tokens":1}}`},
		{"anthropic overflow", AnthropicMessagesCodec{}, `{"id":"a","model":"m","usage":{"input_tokens":9223372036854775807,"output_tokens":1}}`},
		{"google negative", GoogleGenAICodec{}, `{"responseId":"a","modelVersion":"m","usageMetadata":{"promptTokenCount":-1,"candidatesTokenCount":1}}`},
		{"google overflow", GoogleGenAICodec{}, `{"responseId":"a","modelVersion":"m","usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":9223372036854775807,"thoughtsTokenCount":1}}`},
	}
	for _, tc := range cases {
		if got := tc.codec.ParseResponse("application/json", []byte(tc.body)); got.Usage.Complete {
			t.Errorf("%s: Complete=true for hostile usage: %+v", tc.name, got.Usage)
		}
	}
	// Sanity: a same-shaped benign body is complete (guards against always-false).
	if got := (OpenAIChatCodec{}).ParseResponse("application/json", []byte(`{"id":"a","model":"m","usage":{"prompt_tokens":5,"completion_tokens":1}}`)); !got.Usage.Complete {
		t.Fatalf("benign chat usage incomplete: %+v", got.Usage)
	}
}

func TestAnthropicNegativeTokensZeroUsageAndLatchSSE(t *testing.T) {
	c := AnthropicMessagesCodec{}

	// JSON negative fields (input, output, cache_read, cache_creation) must zero all usage counts.
	jsonCases := []string{
		`{"id":"m1","model":"claude","usage":{"input_tokens":-5,"output_tokens":10,"cache_read_input_tokens":3}}`,
		`{"id":"m1","model":"claude","usage":{"input_tokens":5,"output_tokens":-10}}`,
		`{"id":"m1","model":"claude","usage":{"input_tokens":5,"output_tokens":10,"cache_read_input_tokens":-1}}`,
		`{"id":"m1","model":"claude","usage":{"input_tokens":5,"output_tokens":10,"cache_creation_input_tokens":-2}}`,
		`{"id":"m1","model":"claude","usage":{"input_tokens":9223372036854775807,"output_tokens":1}}`,
	}
	for _, body := range jsonCases {
		got := c.ParseResponse("application/json", []byte(body))
		if got.Usage != (Usage{}) {
			t.Errorf("JSON %s: got Usage=%+v, want zero Usage{}", body, got.Usage)
		}
	}

	// SSE negative chunk later overwritten by valid positive chunk must still latch error and return zero Usage{}.
	sseNegThenValid := "" +
		"event: message_start\n" + sseData(`{"type":"message_start","message":{"id":"m1","model":"claude","usage":{"input_tokens":-7,"output_tokens":1}}}`) +
		"event: message_start\n" + sseData(`{"type":"message_start","message":{"id":"m1","model":"claude","usage":{"input_tokens":10,"output_tokens":1}}}`) +
		"event: message_delta\n" + sseData(`{"type":"message_delta","usage":{"output_tokens":5}}`) +
		"event: message_stop\n" + sseData(`{"type":"message_stop"}`)
	got := c.ParseResponse("text/event-stream", []byte(sseNegThenValid))
	if got.Usage != (Usage{}) {
		t.Fatalf("SSE negative-then-valid: got Usage=%+v, want zero Usage{}", got.Usage)
	}

	// SSE negative cache_read in delta must zero all usage counts.
	sseNegDelta := "" +
		"event: message_start\n" + sseData(`{"type":"message_start","message":{"id":"m1","model":"claude","usage":{"input_tokens":10,"output_tokens":1}}}`) +
		"event: message_delta\n" + sseData(`{"type":"message_delta","usage":{"output_tokens":5,"cache_read_input_tokens":-1}}`) +
		"event: message_stop\n" + sseData(`{"type":"message_stop"}`)
	got2 := c.ParseResponse("text/event-stream", []byte(sseNegDelta))
	if got2.Usage != (Usage{}) {
		t.Fatalf("SSE negative cache_read: got Usage=%+v, want zero Usage{}", got2.Usage)
	}
}

func TestParseDecimalUSDToNanoRejectsBareDot(t *testing.T) {
	for _, s := range []string{".", "$.", " $ . "} {
		if n, err := ParseDecimalUSDToNano(s); err == nil {
			t.Fatalf("ParseDecimalUSDToNano(%q) = %d, nil; want error", s, n)
		}
	}
	if n, err := ParseDecimalUSDToNano(".5"); err != nil || n != 500_000_000 {
		t.Fatalf("ParseDecimalUSDToNano(.5) = %d, %v", n, err)
	}
	if n, err := ParseDecimalUSDToNano("$3"); err != nil || n != 3_000_000_000 {
		t.Fatalf("ParseDecimalUSDToNano($3) = %d, %v", n, err)
	}
}

func TestProxySurfacesOnChargeErrors(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"x","model":"m-test","usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer upstream.Close()
	cat, _ := NewPriceCatalog(PriceTable{"m-test": {InputPer1MNanoUSD: 1, OutputPer1MNanoUSD: 1}}, nil)
	boom := errors.New("ledger write failed")
	proxy, err := StartProxy(ProxyConfig{
		ListenAddr: "127.0.0.1:0", UpstreamBase: upstream.URL, Catalog: cat,
		OnCharge: func(context.Context, ChargeRecord) error { return boom },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close(t.Context())
	req, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1/chat/completions", bytes.NewBufferString(`{"model":"m-test"}`))
	req.Header.Set("Authorization", "Bearer "+proxy.ProxyToken())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	errs := proxy.ChargeErrors()
	if len(errs) != 1 || !errors.Is(errs[0], boom) {
		t.Fatalf("ChargeErrors() = %v, want [%v]", errs, boom)
	}
}

// ---- 6. Detached teardown when a LIVE parent ctx cancels mid-teardown ----

func TestProxyCloseSurvivesParentCancelAndFallsBackToHardClose(t *testing.T) {
	old := teardownTimeout
	teardownTimeout = 300 * time.Millisecond
	t.Cleanup(func() { teardownTimeout = old })

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	defer close(release)

	cat, _ := NewPriceCatalog(PriceTable{"m-test": {InputPer1MNanoUSD: 1, OutputPer1MNanoUSD: 1}}, nil)
	proxy, err := StartProxy(ProxyConfig{ListenAddr: "127.0.0.1:0", UpstreamBase: upstream.URL, Catalog: cat})
	if err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort("127.0.0.1", itoa(proxy.Port()))
	go func() {
		req, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/v1/chat/completions", bytes.NewBufferString(`{"model":"m-test"}`))
		req.Header.Set("Authorization", "Bearer "+proxy.ProxyToken())
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight request never reached upstream")
	}

	parent, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	done := make(chan error, 1)
	go func() { done <- proxy.Close(parent) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close returned %v; cleanup must complete via hard-close fallback", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return within bounded teardown")
	}
	if c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("proxy listener still accepting after Close")
	}
}

type ctxCheckingPriceSource struct {
	mu      sync.Mutex
	seenErr []error
	table   PriceTable
}

func (s *ctxCheckingPriceSource) LookupPrice(ctx context.Context, model string) (ModelPrice, bool) {
	s.mu.Lock()
	s.seenErr = append(s.seenErr, ctx.Err())
	s.mu.Unlock()
	if ctx.Err() != nil {
		return ModelPrice{}, false
	}
	p, ok := s.table[model]
	return p, ok
}

func TestProxyOpenAIChatSSEPostDoneAndMidStreamDisconnect(t *testing.T) {
	servedPrice := ModelPrice{InputPer1MNanoUSD: 10_000_000_000, OutputPer1MNanoUSD: 20_000_000_000} // $10/$20 per 1M
	src := &ctxCheckingPriceSource{
		table: PriceTable{
			"m-served": servedPrice,
		},
	}
	cat, err := NewPriceCatalog(PriceTable{"m-req": {InputPer1MNanoUSD: 1_000_000_000, OutputPer1MNanoUSD: 1_000_000_000}}, src)
	if err != nil {
		t.Fatal(err)
	}

	readUntil := func(t *testing.T, r io.Reader, marker string) {
		t.Helper()
		var acc strings.Builder
		buf := make([]byte, 4096)
		for {
			n, rErr := r.Read(buf)
			if n > 0 {
				acc.Write(buf[:n])
				if strings.Contains(acc.String(), marker) {
					return
				}
			}
			if rErr != nil {
				t.Fatalf("stream ended before marker %q: %v (got %q)", marker, rErr, acc.String())
			}
		}
	}

	t.Run("post-DONE disconnect bills exact cost", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl := w.(http.Flusher)
			_, _ = io.WriteString(w, sseData(`{"id":"chatcmpl-1","model":"m-served","usage":{"prompt_tokens":100,"completion_tokens":50}}`)+sseData("[DONE]"))
			fl.Flush()
			// Hold connection open after [DONE] until client cancels (no EOF sent).
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		}))
		defer upstream.Close()

		chargeCh := make(chan ChargeRecord, 1)
		proxy, err := StartProxy(ProxyConfig{
			ListenAddr:   "127.0.0.1:0",
			UpstreamBase: upstream.URL + "/v1",
			Catalog:      cat,
			OnCharge: func(_ context.Context, rec ChargeRecord) error {
				chargeCh <- rec
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer proxy.Close(t.Context())

		clientCtx, cancelClient := context.WithCancel(t.Context())
		defer cancelClient()
		req, _ := http.NewRequestWithContext(clientCtx, http.MethodPost, proxy.BaseURL()+"/v1/chat/completions", bytes.NewBufferString(`{"model":"m-req","stream":true}`))
		req.Header.Set("Authorization", "Bearer "+proxy.ProxyToken())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		readUntil(t, resp.Body, "data: [DONE]")
		cancelClient()
		_ = resp.Body.Close()

		var rec ChargeRecord
		select {
		case rec = <-chargeCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ChargeRecord")
		}
		if !rec.Usage.Complete {
			t.Fatalf("expected Usage.Complete=true on post-DONE disconnect, got %+v (err=%q)", rec, rec.Error)
		}
		wantCost := int64(2_000_000) // 100*10_000 + 50*20_000
		if rec.CostNanoUSD == nil || *rec.CostNanoUSD != wantCost {
			t.Fatalf("CostNanoUSD = %v, want %d (rec=%+v)", rec.CostNanoUSD, wantCost, rec)
		}
		if rec.Error != "" {
			t.Fatalf("expected empty rec.Error on post-DONE billed stream, got %q", rec.Error)
		}
		src.mu.Lock()
		defer src.mu.Unlock()
		if len(src.seenErr) == 0 || src.seenErr[len(src.seenErr)-1] != nil {
			t.Fatalf("resolvePrice received cancelled context: %v", src.seenErr)
		}
	})

	t.Run("mid-stream disconnect stays incomplete with error", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl := w.(http.Flusher)
			_, _ = io.WriteString(w, sseData(`{"id":"chatcmpl-2","model":"m-served","usage":{"prompt_tokens":100,"completion_tokens":50}}`))
			fl.Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		}))
		defer upstream.Close()

		chargeCh := make(chan ChargeRecord, 1)
		proxy, err := StartProxy(ProxyConfig{
			ListenAddr:   "127.0.0.1:0",
			UpstreamBase: upstream.URL + "/v1",
			Catalog:      cat,
			OnCharge: func(_ context.Context, rec ChargeRecord) error {
				chargeCh <- rec
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer proxy.Close(t.Context())

		clientCtx, cancelClient := context.WithCancel(t.Context())
		defer cancelClient()
		req, _ := http.NewRequestWithContext(clientCtx, http.MethodPost, proxy.BaseURL()+"/v1/chat/completions", bytes.NewBufferString(`{"model":"m-req","stream":true}`))
		req.Header.Set("Authorization", "Bearer "+proxy.ProxyToken())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		readUntil(t, resp.Body, `"chatcmpl-2"`)
		cancelClient()
		_ = resp.Body.Close()

		var rec ChargeRecord
		select {
		case rec = <-chargeCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ChargeRecord")
		}
		if rec.Usage.Complete {
			t.Fatalf("expected Usage.Complete=false on mid-stream disconnect, got %+v", rec)
		}
		if rec.CostNanoUSD != nil {
			t.Fatalf("expected nil CostNanoUSD on mid-stream disconnect, got %d", *rec.CostNanoUSD)
		}
		if rec.Error == "" {
			t.Fatalf("expected non-empty rec.Error on mid-stream disconnect, got empty (%+v)", rec)
		}
	})
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
