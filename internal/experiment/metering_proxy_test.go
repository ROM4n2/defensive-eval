package experiment

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"dfs-eval/internal/manifest"
)

func TestMeteringProxyAuthIsolationSSEUsageAndSoftBudget(t *testing.T) {
	var mu sync.Mutex
	var upstreamAuths []string
	var sawIncludeUsage bool
	callCount := 0

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		callCount++
		n := callCount
		upstreamAuths = append(upstreamAuths, r.Header.Get("Authorization"))
		if so, ok := req["stream_options"].(map[string]any); ok {
			if inc, _ := so["include_usage"].(bool); inc {
				sawIncludeUsage = true
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// Exact budget match on call 1 (500 nanoUSD == MaxCostNanoUSD) must trigger ShouldStopNextRequest on call 2.
		_, _ = io.WriteString(w, `data: {"id":"req-sse-`+string(rune('0'+n))+`","model":"codearts/deepseek-v4.1-flash-1017","choices":[{"index":0,"delta":{"role":"assistant","content":"OK"}}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"id":"req-sse-`+string(rune('0'+n))+`","model":"codearts/deepseek-v4.1-flash-1017","choices":[],"usage":{"prompt_tokens":600,"completion_tokens":20,"total_tokens":620,"prompt_tokens_details":{"cached_tokens":200,"cache_write_tokens":40}}}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	spec := manifest.TrialSpec{
		TrialKey: "trial-proxy-test",
		Model:    manifest.ModelSpec{ModelID: "codearts/deepseek-v4.1-flash-1017"},
		Budget:   manifest.Budget{TimeoutSeconds: 60, MaxCostNanoUSD: 500},
		PriceTable: manifest.PriceTable{
			Version:                "v1",
			Currency:               "USD",
			InputPer1MNanoUSD:      1_000_000,
			OutputPer1MNanoUSD:     2_000_000,
			CacheReadPer1MNanoUSD:  100_000,
			CacheWritePer1MNanoUSD: 2_000_000,
		},
	}

	proxy, err := StartMeteringProxy("127.0.0.1:0", upstream.URL, spec, "sk-magpie-real-upstream-secret")
	if err != nil {
		t.Fatalf("StartMeteringProxy: %v", err)
	}
	defer proxy.Close()

	// 1. Wrong token rejected with 401 and never forwarded upstream.
	badReq, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/chat/completions", strings.NewReader(`{"model":"codearts/deepseek-v4.1-flash-1017","stream":true}`))
	badReq.Header.Set("Authorization", "Bearer wrong-token")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong proxy token, got %d", badResp.StatusCode)
	}

	// 2. Valid proxy token forwards to upstream with real Magpie key, injects include_usage, and meters exact tokens including cache_write.
	payload := `{"model":"codearts/deepseek-v4.1-flash-1017","stream":true,"messages":[{"role":"system","content":"Available skills: dfs-debug"},{"role":"user","content":"Fix bug"}]}`
	req1, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/chat/completions", bytes.NewBufferString(payload))
	req1.Header.Set("Authorization", "Bearer "+proxy.ProxyToken())
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK || !strings.Contains(string(body1), "[DONE]") {
		t.Fatalf("unexpected call 1 response: status=%d body=%s", resp1.StatusCode, string(body1))
	}

	mu.Lock()
	gotAuth := append([]string(nil), upstreamAuths...)
	gotInc := sawIncludeUsage
	mu.Unlock()
	if len(gotAuth) != 1 || gotAuth[0] != "Bearer sk-magpie-real-upstream-secret" || !gotInc {
		t.Fatalf("expected upstream real key + include_usage=true, got auth=%v include_usage=%v", gotAuth, gotInc)
	}

	// Non-cached input = 600 - 200 - 40 = 360 -> 360 + 40(out) + 20(cr) + 80(cw) = 500 == MaxCostNanoUSD!
	events := proxy.Events()
	if len(events) != 1 || events[0].InputTokens != 360 || events[0].CacheReadTokens != 200 || events[0].CacheWriteTokens != 40 || events[0].OutputTokens != 20 || events[0].MissingUsage {
		t.Fatalf("unexpected metered SSE event: %+v", events)
	}

	// 3. Call 2 must be soft-blocked (429) at exact == limit via budget.ShouldStopNextRequest.
	req2, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/chat/completions", bytes.NewBufferString(payload))
	req2.Header.Set("Authorization", "Bearer "+proxy.ProxyToken())
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusTooManyRequests || !proxy.SoftBlocked() {
		t.Fatalf("expected 429 soft budget stop at exact limit, got status=%d softBlocked=%v", resp2.StatusCode, proxy.SoftBlocked())
	}
}

func TestMeteringProxyJSONErrorScrubAndMissingUsage(t *testing.T) {
	mode := "json"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"json-1","model":"codearts/deepseek-v4.1-flash-1017","usage":{"prompt_tokens":50,"completion_tokens":10,"total_tokens":60}}`)
		case "error":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"error":"upstream rejected sk-magpie-secret-leak-test"}`)
		case "dropped":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"id":"drop-1","model":"codearts/deepseek-v4.1-flash-1017","choices":[{"index":0,"delta":{"content":"hi"}}]}`+"\n\n")
		}
	}))
	defer upstream.Close()

	spec := manifest.TrialSpec{
		TrialKey: "trial-json-test",
		Model:    manifest.ModelSpec{ModelID: "codearts/deepseek-v4.1-flash-1017"},
		Budget:   manifest.Budget{TimeoutSeconds: 60, MaxCostNanoUSD: 1_000_000_000},
		PriceTable: manifest.PriceTable{
			Version: "v1", Currency: "USD", InputPer1MNanoUSD: 150_000_000, OutputPer1MNanoUSD: 600_000_000,
		},
	}

	proxy, err := StartMeteringProxy("127.0.0.1:0", upstream.URL, spec, "sk-magpie-secret-leak-test")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	doCall := func(body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, proxy.BaseURL()+"/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+proxy.ProxyToken())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(b)
	}

	// Non-streaming JSON usage.
	code, _ := doCall(`{"model":"codearts/deepseek-v4.1-flash-1017","stream":false}`)
	if code != http.StatusOK {
		t.Fatalf("expected 200 JSON, got %d", code)
	}
	// Non-200 error body must scrub upstreamKey (YC-1).
	mode = "error"
	code, errText := doCall(`{"model":"codearts/deepseek-v4.1-flash-1017","stream":false}`)
	if code != http.StatusBadGateway || strings.Contains(errText, "sk-magpie-secret-leak-test") {
		t.Fatalf("expected scrubbed 502 error body, got code=%d body=%s", code, errText)
	}
	// SSE stream without usage records MissingUsage=true.
	mode = "dropped"
	doCall(`{"model":"codearts/deepseek-v4.1-flash-1017","stream":true}`)

	evs := proxy.Events()
	if len(evs) != 2 || evs[0].InputTokens != 50 || evs[0].OutputTokens != 10 || !evs[1].MissingUsage {
		t.Fatalf("unexpected events for JSON + dropped SSE: %+v", evs)
	}
}

func TestLiveBackendPathTraversalAndMeteringProbe(t *testing.T) {
	// RC-2: Reject traversal in taskID and task_bundle.json repo_dir.
	if err := validateTaskID("../escape"); err == nil {
		t.Fatalf("expected traversal taskID to be rejected")
	}
	if err := validateTaskID("a/b"); err == nil {
		t.Fatalf("expected slash taskID to be rejected")
	}
	tasksDir := t.TempDir()
	bDir := filepath.Join(tasksDir, "good-id")
	if err := os.MkdirAll(bDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bDir, "task_bundle.json"), []byte(`{"task_id":"good-id","repo_dir":"../../etc","prompt":"p","hidden_verify_sh":"true"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	b := NewHarborLiveBackend(LiveBackendConfig{TasksDir: tasksDir})
	if _, _, err := b.loadTaskBundle("good-id"); err == nil {
		t.Fatalf("expected escaping repo_dir in task_bundle.json to be rejected")
	}

	// YC-4: Ordinary dfs-* task names must not false-positive in backendDFSSkillRe.
	if backendDFSSkillRe.MatchString("Fix dfs-cli-prepush-stdin in dfs-eval repo") {
		t.Fatalf("unexpected false-positive DFS skill match on ordinary task/repo names")
	}
	if !backendDFSSkillRe.MatchString("Use dfs-debug to investigate") {
		t.Fatalf("expected real dfs-debug skill match")
	}

	// RunMeteringProbe end-to-end against local httptest upstream.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-ephemeral-probe-secret" {
			http.Error(w, "bad auth", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"id":"m-1","model":"codearts/deepseek-v4.1-flash-1017","choices":[{"index":0,"delta":{"content":"OK"}}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"id":"m-1","model":"codearts/deepseek-v4.1-flash-1017","choices":[],"usage":{"prompt_tokens":20,"completion_tokens":5,"total_tokens":25}}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	spec := manifest.TrialSpec{
		TrialKey: "meter-test",
		Model:    manifest.ModelSpec{ModelID: "codearts/deepseek-v4.1-flash-1017"},
		Budget:   manifest.Budget{TimeoutSeconds: 60, MaxCostNanoUSD: 1_000_000_000},
		PriceTable: manifest.PriceTable{
			Version: "v1", Currency: "USD", InputPer1MNanoUSD: 150_000_000, OutputPer1MNanoUSD: 600_000_000,
		},
	}

	bLive := NewHarborLiveBackend(LiveBackendConfig{MagpieURL: upstream.URL})
	if _, err := bLive.RunMeteringProbe(t.Context(), spec, EphemeralKey{}); err == nil {
		t.Fatal("unadmitted probe allowed")
	}
	f := FrozenBundle{Spec: manifest.TaskSpec{ID: "meter-test"}}
	spec.TaskID = f.Spec.ID
	bLive.assets = map[string]admittedBundle{spec.TaskID: {f, f.Pin()}}
	res, err := bLive.RunMeteringProbe(t.Context(), spec, EphemeralKey{KeyID: "k1", Secret: "sk-ephemeral-probe-secret"})
	if err != nil {
		t.Fatalf("RunMeteringProbe failed: %v", err)
	}
	if err := VerifyMeteringProbe(spec, res); err != nil {
		t.Fatalf("VerifyMeteringProbe failed: %v (res=%+v)", err, res)
	}
}
