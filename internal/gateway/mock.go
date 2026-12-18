package gateway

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

const mockGatewayAPIKey = "dfs-eval-mock-zero-cost-key"

// MockGatewayAPIKey returns the zero-cost local probe token.
func MockGatewayAPIKey() string { return mockGatewayAPIKey }

// MockRequestRecord captures one request received by the zero-cost local MockGateway.
type MockRequestRecord struct {
	Protocol   string
	Model      string
	ReceivedAt time.Time
}

// MockGateway is an in-process zero-cost local endpoint supporting OpenAI (/v1/chat/completions)
// and Anthropic (/v1/messages) for Harbor admission probes and offline tests.
type MockGateway struct {
	mu       sync.Mutex
	nonce    string
	listener net.Listener
	server   *http.Server
	requests []MockRequestRecord
}

// StartMockGateway starts a local zero-cost multi-protocol mock endpoint on listenAddr.
func StartMockGateway(listenAddr, nonce string) (*MockGateway, error) {
	if strings.TrimSpace(listenAddr) == "" {
		listenAddr = "0.0.0.0:0"
	}
	if strings.TrimSpace(nonce) == "" {
		nonce = "probe"
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen mock gateway %q: %w", listenAddr, err)
	}
	gw := &MockGateway{nonce: nonce, listener: ln}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("/v1/chat/completions", gw.handleOpenAI)
	mux.HandleFunc("/v1/messages", gw.handleAnthropic)
	gw.server = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		_ = gw.server.Serve(ln)
	}()
	return gw, nil
}

func (g *MockGateway) Close() error {
	if g == nil || g.server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return g.server.Shutdown(ctx)
}

func (g *MockGateway) Port() int {
	if g == nil || g.listener == nil {
		return 0
	}
	if addr, ok := g.listener.Addr().(*net.TCPAddr); ok {
		return addr.Port
	}
	return 0
}

func (g *MockGateway) BaseURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/v1", g.Port())
}

func (g *MockGateway) ContainerBaseURL(host string) string {
	if strings.TrimSpace(host) == "" {
		host = "host.docker.internal"
	}
	return fmt.Sprintf("http://%s:%d/v1", host, g.Port())
}

func (g *MockGateway) Requests() []MockRequestRecord {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]MockRequestRecord(nil), g.requests...)
}

func (g *MockGateway) handleOpenAI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !(OpenAIChatCodec{}).Authenticate(r, mockGatewayAPIKey) {
		http.Error(w, "unauthorized mock gateway token", http.StatusUnauthorized)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	var req struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &req)
	model := req.Model
	if model == "" {
		model = "probe-zero-cost"
	}
	g.mu.Lock()
	nonce := g.nonce
	g.requests = append(g.requests, MockRequestRecord{Protocol: "openai-chat", Model: model, ReceivedAt: time.Now().UTC()})
	g.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	chunk, _ := json.Marshal(map[string]any{
		"id":      "mock-openai-1",
		"object":  "chat.completion.chunk",
		"model":   model,
		"choices": []map[string]any{{"index": 0, "delta": map[string]string{"role": "assistant", "content": "MOCK_OK:" + nonce}, "finish_reason": "stop"}},
		"usage":   map[string]int{"prompt_tokens": 1, "completion_tokens": 1},
	})
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
}

func (g *MockGateway) handleAnthropic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !(AnthropicMessagesCodec{}).Authenticate(r, mockGatewayAPIKey) {
		http.Error(w, "unauthorized mock gateway token", http.StatusUnauthorized)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	var req struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &req)
	model := req.Model
	if model == "" {
		model = "probe-zero-cost"
	}
	g.mu.Lock()
	nonce := g.nonce
	g.requests = append(g.requests, MockRequestRecord{Protocol: "anthropic-messages", Model: model, ReceivedAt: time.Now().UTC()})
	g.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      "msg_mock_1",
		"type":    "message",
		"role":    "assistant",
		"model":   model,
		"content": []map[string]string{{"type": "text", "text": "MOCK_OK:" + nonce}},
		"usage":   map[string]int{"input_tokens": 1, "output_tokens": 1},
	})
}
