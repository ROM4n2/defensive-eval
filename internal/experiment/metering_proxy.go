package experiment

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"dfs-eval/internal/budget"
	"dfs-eval/internal/manifest"
)

// MeteringProxy is a per-trial loopback-forwarding HTTP proxy that isolates real Magpie keys,
// injects stream_options.include_usage=true, records exact request usage, and enforces soft budgets.
type MeteringProxy struct {
	spec         manifest.TrialSpec
	upstreamBase string
	upstreamKey  string
	proxyToken   string
	startedAt    time.Time
	client       *http.Client
	listener     net.Listener
	server       *http.Server

	mu            sync.Mutex
	seq           int
	events        []budget.UsageEvent
	observedModel []string
	systemPrompts []string
	userPrompts   []string
	softBlocked   bool
}

// StartMeteringProxy launches a per-trial HTTP metering reverse proxy forwarding /v1/* to upstreamBase.
func StartMeteringProxy(listenAddr, upstreamBase string, spec manifest.TrialSpec, upstreamSecret string) (*MeteringProxy, error) {
	if strings.TrimSpace(listenAddr) == "" {
		listenAddr = "0.0.0.0:0"
	}
	u, err := url.Parse(strings.TrimSpace(upstreamBase))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid upstream gateway URL %q", upstreamBase)
	}
	tok, err := randomHex16()
	if err != nil {
		return nil, fmt.Errorf("generate proxy bearer token: %w", err)
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen metering proxy %q: %w", listenAddr, err)
	}
	p := &MeteringProxy{
		spec:         spec,
		upstreamBase: strings.TrimRight(upstreamBase, "/"),
		upstreamKey:  upstreamSecret,
		proxyToken:   "trial-proxy-" + tok,
		startedAt:    time.Now(),
		client:       &http.Client{},
		listener:     ln,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", p.handleChatCompletions)
	p.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
	}
	go func() {
		_ = p.server.Serve(ln)
	}()
	return p, nil
}

// Close shuts down the proxy cleanly and waits for active handlers to finish recording usage.
func (p *MeteringProxy) Close() error {
	if p == nil || p.server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return p.server.Shutdown(ctx)
}

// Port returns the bound TCP port.
func (p *MeteringProxy) Port() int {
	if p == nil || p.listener == nil {
		return 0
	}
	if addr, ok := p.listener.Addr().(*net.TCPAddr); ok {
		return addr.Port
	}
	return 0
}

// ProxyToken returns the ephemeral container-side bearer token (never the real Magpie key).
func (p *MeteringProxy) ProxyToken() string {
	return p.proxyToken
}

// BaseURL returns the loopback HTTP base URL for host-side calls.
func (p *MeteringProxy) BaseURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/v1", p.Port())
}

// ContainerBaseURL returns the base URL reachable from inside Docker containers.
func (p *MeteringProxy) ContainerBaseURL(host string) string {
	if strings.TrimSpace(host) == "" {
		host = "host.docker.internal"
	}
	return fmt.Sprintf("http://%s:%d/v1", host, p.Port())
}

// Events returns a snapshot copy of captured UsageEvents.
func (p *MeteringProxy) Events() []budget.UsageEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]budget.UsageEvent(nil), p.events...)
}

// ObservedModels returns every model string returned by the upstream gateway.
func (p *MeteringProxy) ObservedModels() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.observedModel...)
}

// SystemPrompts returns all system/developer prompt texts observed across requests.
func (p *MeteringProxy) SystemPrompts() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.systemPrompts...)
}

// UserPrompts returns all user prompt texts observed across requests.
func (p *MeteringProxy) UserPrompts() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.userPrompts...)
}

// SoftBlocked reports whether the soft budget gate blocked at least one subsequent request.
func (p *MeteringProxy) SoftBlocked() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.softBlocked
}

func (p *MeteringProxy) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	expectedAuth := "Bearer " + p.proxyToken
	gotAuth := r.Header.Get("Authorization")
	if len(gotAuth) != len(expectedAuth) || subtle.ConstantTimeCompare([]byte(gotAuth), []byte(expectedAuth)) != 1 {
		http.Error(w, "unauthorized trial proxy token", http.StatusUnauthorized)
		return
	}

	// Soft budget gate using budget.ShouldStopNextRequest (fail closed on settlement error, >= limit, wall timeout, or model mismatch).
	p.mu.Lock()
	existing := append([]budget.UsageEvent(nil), p.events...)
	p.mu.Unlock()
	settled, setErr := budget.Settle(p.spec, existing)
	if setErr != nil {
		p.mu.Lock()
		p.softBlocked = true
		p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"dfs-eval budget settlement error; halting requests","type":"budget_error"}}`)
		return
	}
	if budget.ShouldStopNextRequest(p.spec, settled, time.Since(p.startedAt)) {
		p.mu.Lock()
		p.softBlocked = true
		p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"dfs-eval trial soft budget or model-guard stop","type":"budget_exceeded"}}`)
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		http.Error(w, "read request body failed", http.StatusBadRequest)
		return
	}
	p.capturePromptText(rawBody)

	outBody, isStream := injectStreamUsageOption(rawBody)
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, p.upstreamBase+"/v1/chat/completions", bytes.NewReader(outBody))
	if err != nil {
		http.Error(w, "build upstream request failed", http.StatusInternalServerError)
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	if p.upstreamKey != "" {
		upReq.Header.Set("Authorization", "Bearer "+p.upstreamKey)
	}
	if accept := r.Header.Get("Accept"); accept != "" {
		upReq.Header.Set("Accept", accept)
	}

	start := time.Now()
	upResp, err := p.client.Do(upReq)
	if err != nil {
		durMS := max(int64(1), time.Since(start).Milliseconds())
		p.recordEvent(budget.UsageEvent{
			TrialKey:          p.spec.TrialKey,
			RequestID:         p.nextFallbackReqID(),
			Stage:             budget.StageAgent,
			ModelID:           p.spec.Model.ModelID,
			DurationMS:        durMS,
			MissingUsage:      true,
			StreamInterrupted: true,
		}, "")
		http.Error(w, "upstream gateway request failed", http.StatusBadGateway)
		return
	}
	defer upResp.Body.Close()

	ct := upResp.Header.Get("Content-Type")
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if upResp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(upResp.Body, 2<<20))
		safeErr := scrubText(string(errBody), p.upstreamKey)
		w.WriteHeader(upResp.StatusCode)
		_, _ = io.WriteString(w, safeErr)
		return
	}

	if isStream || strings.Contains(strings.ToLower(ct), "text/event-stream") {
		p.relayAndMeterSSE(w, upResp.Body, start)
		return
	}

	respBytes, readErr := io.ReadAll(io.LimitReader(upResp.Body, 16<<20))
	durMS := max(int64(1), time.Since(start).Milliseconds())
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(respBytes)
	p.meterJSONPayload(respBytes, durMS, readErr != nil)
}

func (p *MeteringProxy) relayAndMeterSSE(w http.ResponseWriter, body io.Reader, start time.Time) {
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, canFlush := w.(http.Flusher)

	reader := bufio.NewReader(body)
	var reqID, modelID string
	var gotUsage bool
	var parsedUsage rawUsagePayload
	var streamErr bool

	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			_, _ = io.WriteString(w, line)
			if canFlush {
				flusher.Flush()
			}
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "data:") {
				data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if data != "" && data != "[DONE]" {
					var chunk struct {
						ID    string           `json:"id"`
						Model string           `json:"model"`
						Usage *rawUsagePayload `json:"usage"`
					}
					if json.Unmarshal([]byte(data), &chunk) == nil {
						if chunk.ID != "" {
							reqID = chunk.ID
						}
						if chunk.Model != "" {
							modelID = chunk.Model
						}
						if chunk.Usage != nil && (chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0 || chunk.Usage.TotalTokens > 0) {
							parsedUsage = *chunk.Usage
							gotUsage = true
						}
					}
				}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				streamErr = true
			}
			break
		}
	}

	durMS := max(int64(1), time.Since(start).Milliseconds())
	p.finalizeUsageEvent(reqID, modelID, gotUsage, parsedUsage, durMS, streamErr)
}

func (p *MeteringProxy) meterJSONPayload(respBytes []byte, durMS int64, readFailed bool) {
	var resp struct {
		ID    string           `json:"id"`
		Model string           `json:"model"`
		Usage *rawUsagePayload `json:"usage"`
	}
	_ = json.Unmarshal(respBytes, &resp)
	gotUsage := resp.Usage != nil && (resp.Usage.PromptTokens > 0 || resp.Usage.CompletionTokens > 0 || resp.Usage.TotalTokens > 0)
	var u rawUsagePayload
	if resp.Usage != nil {
		u = *resp.Usage
	}
	p.finalizeUsageEvent(resp.ID, resp.Model, gotUsage, u, durMS, readFailed)
}

type rawUsagePayload struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	TotalTokens         int64 `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens     int64 `json:"cached_tokens"`
		CacheWriteTokens int64 `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
}

func (p *MeteringProxy) finalizeUsageEvent(reqID, modelID string, gotUsage bool, u rawUsagePayload, durMS int64, streamErr bool) {
	if strings.TrimSpace(reqID) == "" {
		reqID = p.nextFallbackReqID()
	}
	if !gotUsage {
		p.recordEvent(budget.UsageEvent{
			TrialKey:          p.spec.TrialKey,
			RequestID:         reqID,
			Stage:             budget.StageAgent,
			ModelID:           modelID,
			DurationMS:        durMS,
			MissingUsage:      true,
			StreamInterrupted: streamErr,
		}, modelID)
		return
	}
	cachedRead := max(int64(0), u.PromptTokensDetails.CachedTokens)
	cacheWrite := max(int64(0), u.PromptTokensDetails.CacheWriteTokens)
	nonCachedIn := max(int64(0), u.PromptTokens-cachedRead-cacheWrite)
	outTokens := max(int64(0), u.CompletionTokens)

	p.recordEvent(budget.UsageEvent{
		TrialKey:          p.spec.TrialKey,
		RequestID:         reqID,
		Stage:             budget.StageAgent,
		ModelID:           modelID,
		InputTokens:       nonCachedIn,
		OutputTokens:      outTokens,
		CacheReadTokens:   cachedRead,
		CacheWriteTokens:  cacheWrite,
		DurationMS:        durMS,
		StreamInterrupted: streamErr,
	}, modelID)
}

func (p *MeteringProxy) recordEvent(ev budget.UsageEvent, modelID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, ev)
	if strings.TrimSpace(modelID) != "" {
		p.observedModel = append(p.observedModel, strings.TrimSpace(modelID))
	}
}

func (p *MeteringProxy) nextFallbackReqID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	suffix, err := randomHex16()
	if err != nil {
		return fmt.Sprintf("proxy-req-%d", p.seq)
	}
	return fmt.Sprintf("proxy-req-%d-%s", p.seq, suffix[:16])
}

func (p *MeteringProxy) capturePromptText(rawBody []byte) {
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(rawBody, &req) != nil {
		return
	}
	var sysB, userB strings.Builder
	for _, msg := range req.Messages {
		txt := extractContentString(msg.Content)
		switch strings.ToLower(strings.TrimSpace(msg.Role)) {
		case "system", "developer":
			sysB.WriteString(txt)
			sysB.WriteByte('\n')
		case "user":
			userB.WriteString(txt)
			userB.WriteByte('\n')
		}
	}
	p.mu.Lock()
	if sysB.Len() > 0 {
		p.systemPrompts = append(p.systemPrompts, sysB.String())
	}
	if userB.Len() > 0 {
		p.userPrompts = append(p.userPrompts, userB.String())
	}
	p.mu.Unlock()
}

func injectStreamUsageOption(rawBody []byte) ([]byte, bool) {
	var obj map[string]any
	if err := json.Unmarshal(rawBody, &obj); err != nil {
		return rawBody, false
	}
	isStream, _ := obj["stream"].(bool)
	if !isStream {
		return rawBody, false
	}
	opts, ok := obj["stream_options"].(map[string]any)
	if !ok || opts == nil {
		opts = map[string]any{}
	}
	opts["include_usage"] = true
	obj["stream_options"] = opts
	out, err := json.Marshal(obj)
	if err != nil {
		return rawBody, isStream
	}
	return out, true
}

func extractContentString(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var b strings.Builder
		for _, item := range c {
			if m, ok := item.(map[string]any); ok {
				if txt, ok := m["text"].(string); ok {
					b.WriteString(txt)
					b.WriteByte('\n')
				}
			}
		}
		return b.String()
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

func randomHex16() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
