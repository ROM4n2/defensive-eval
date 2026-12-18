package preflight

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// GatewayRequestRecord captures one request received by the zero-cost local mock SSE gateway.
type GatewayRequestRecord struct {
	Model              string
	AuthHeader         string
	SystemText         string
	UserText           string
	AllText            string
	HasStopRetryNotice bool
	ReceivedAt         time.Time
}

// MockGatewayAPIKey returns the zero-cost local preflight mock gateway bearer token.
func MockGatewayAPIKey() string { return mockGatewayAPIKey }

// MockGateway is an in-process zero-cost OpenAI-compatible SSE endpoint for preflight probes.
type MockGateway struct {
	mu       sync.Mutex
	nonce    string
	listener net.Listener
	server   *http.Server
	requests []GatewayRequestRecord
}

// StartMockGateway starts a local zero-cost OpenAI-compatible SSE server bound to listenAddr.
func StartMockGateway(listenAddr, nonce string) (*MockGateway, error) {
	if strings.TrimSpace(listenAddr) == "" {
		listenAddr = defaultListenAddr
	}
	if strings.TrimSpace(nonce) == "" {
		nonce = randomNonce()
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen mock gateway %q: %w", listenAddr, err)
	}
	gw := &MockGateway{
		nonce:    nonce,
		listener: ln,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("/v1/chat/completions", gw.handleChatCompletions)
	gw.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = gw.server.Serve(ln)
	}()
	return gw, nil
}

// Close shuts down the mock gateway listener cleanly.
func (g *MockGateway) Close() error {
	if g == nil || g.server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return g.server.Shutdown(ctx)
}

// Port returns the bound TCP port.
func (g *MockGateway) Port() int {
	if g == nil || g.listener == nil {
		return 0
	}
	addr, ok := g.listener.Addr().(*net.TCPAddr)
	if !ok {
		return 0
	}
	return addr.Port
}

// BaseURL returns the loopback HTTP base URL for host-side checks.
func (g *MockGateway) BaseURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/v1", g.Port())
}

// ContainerBaseURL returns the base URL reachable from inside Docker containers via host.docker.internal.
func (g *MockGateway) ContainerBaseURL(host string) string {
	if strings.TrimSpace(host) == "" {
		host = defaultGatewayHost
	}
	return fmt.Sprintf("http://%s:%d/v1", host, g.Port())
}

// HealthURL returns the loopback health-check URL.
func (g *MockGateway) HealthURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/health", g.Port())
}

// Nonce returns the harmless marker nonce echoed by this gateway.
func (g *MockGateway) Nonce() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.nonce
}

// SetNonce rotates the harmless marker nonce for a new probe step and clears prior request captures.
func (g *MockGateway) SetNonce(nonce string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.nonce = nonce
	g.requests = nil
}

// Requests returns a snapshot copy of captured requests.
func (g *MockGateway) Requests() []GatewayRequestRecord {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]GatewayRequestRecord(nil), g.requests...)
}

func (g *MockGateway) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	authHeader := r.Header.Get("Authorization")
	if authHeader != "Bearer "+mockGatewayAPIKey {
		http.Error(w, "unauthorized preflight gateway token", http.StatusUnauthorized)
		return
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	var req struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(bodyBytes, &req)
	model := req.Model
	if model == "" {
		model = "preflight-mock"
	}

	var sysText, userText, allText strings.Builder
	for _, msg := range req.Messages {
		part := extractMessageContent(msg.Content)
		switch strings.ToLower(strings.TrimSpace(msg.Role)) {
		case "system", "developer":
			sysText.WriteString(part)
			sysText.WriteByte('\n')
		case "user":
			userText.WriteString(part)
			userText.WriteByte('\n')
		}
		allText.WriteString(part)
		allText.WriteByte('\n')
	}
	combined := allText.String()

	g.mu.Lock()
	nonce := g.nonce
	g.requests = append(g.requests, GatewayRequestRecord{
		Model:              model,
		AuthHeader:         r.Header.Get("Authorization"),
		SystemText:         sysText.String(),
		UserText:           userText.String(),
		AllText:            combined,
		HasStopRetryNotice: strings.Contains(combined, "does not match the last verified tree"),
		ReceivedAt:         time.Now().UTC(),
	})
	g.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	chunk1, _ := json.Marshal(map[string]any{
		"id":      "preflight-chunk-1",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   model,
		"choices": []map[string]any{{
			"index": 0,
			"delta": map[string]string{
				"role":    "assistant",
				"content": "PREFLIGHT_MARKER_OK:" + nonce,
			},
			"finish_reason": nil,
		}},
	})
	chunk2, _ := json.Marshal(map[string]any{
		"id":      "preflight-chunk-2",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"delta":         map[string]string{},
			"finish_reason": "stop",
		}},
	})
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", chunk1, chunk2)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func extractMessageContent(v any) string {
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
