package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ChargeRecord captures one observed upstream LLM request through MeteringProxy.
type ChargeRecord struct {
	LocalRequestID string
	Protocol       string
	UpstreamID     string
	Model          string
	Usage          Usage
	CostNanoUSD    *int64 // nil when usage or pricing is incomplete/unknown
	StatusCode     int
	DurationMS     int64
}

// ProxyConfig configures a per-attempt MeteringProxy instance.
type ProxyConfig struct {
	ListenAddr   string
	UpstreamBase string
	UpstreamKey  string
	Price        ModelPrice
	HasPrice     bool
	MaxNanoUSD   int64 // 0 disables soft budget cap
	AttemptToken string
	Codecs       []ProtocolCodec
	HTTPClient   *http.Client
	OnIntent     func(ctx context.Context, localReqID, source string) error
	OnCharge     func(ctx context.Context, localReqID, source string, cost *int64, upstreamID string) error
}

// MeteringProxy is a per-attempt HTTP reverse proxy that isolates real upstream keys
// behind an ephemeral container token, records normalized usage & nanoUSD charges across
// pluggable wire protocols, and enforces optional soft budgets.
type MeteringProxy struct {
	cfg        ProxyConfig
	upstream   string
	proxyToken string
	client     *http.Client
	listener   net.Listener
	server     *http.Server

	mu          sync.Mutex
	seq         int
	charges     []ChargeRecord
	spentNano   int64
	softBlocked bool
}

// StartMeteringProxy launches a bound per-attempt MeteringProxy.
func StartMeteringProxy(cfg ProxyConfig) (*MeteringProxy, error) {
	if strings.TrimSpace(cfg.ListenAddr) == "" {
		cfg.ListenAddr = "0.0.0.0:0"
	}
	u, err := url.Parse(strings.TrimSpace(cfg.UpstreamBase))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid upstream gateway URL %q", cfg.UpstreamBase)
	}
	tok, err := randomHex16()
	if err != nil {
		return nil, fmt.Errorf("generate proxy token: %w", err)
	}
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen metering proxy %q: %w", cfg.ListenAddr, err)
	}
	codecs := cfg.Codecs
	if len(codecs) == 0 {
		codecs = DefaultCodecs()
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{}
	}
	upstream := strings.TrimRight(strings.TrimSpace(cfg.UpstreamBase), "/")
	upstream = strings.TrimSuffix(upstream, "/v1")
	p := &MeteringProxy{
		cfg:        cfg,
		upstream:   upstream,
		proxyToken: "dfs-proxy-" + tok,
		client:     client,
		listener:   ln,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	for _, codec := range codecs {
		c := codec
		mux.HandleFunc(c.Path(), func(w http.ResponseWriter, r *http.Request) {
			p.handle(w, r, c)
		})
	}
	p.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
	}
	go func() {
		_ = p.server.Serve(ln)
	}()
	return p, nil
}

// Close gracefully stops the proxy and waits for active requests to finish recording charges.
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

// ProxyToken returns the container-side ephemeral token (never the real upstream key).
func (p *MeteringProxy) ProxyToken() string { return p.proxyToken }

// BaseURL returns the loopback base URL without trailing /v1 (e.g. http://127.0.0.1:PORT).
func (p *MeteringProxy) BaseURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d", p.Port())
}

// ContainerBaseURL returns the base URL reachable from inside Docker containers without trailing /v1.
func (p *MeteringProxy) ContainerBaseURL(host string) string {
	if strings.TrimSpace(host) == "" {
		host = "host.docker.internal"
	}
	return fmt.Sprintf("http://%s:%d", host, p.Port())
}

// Charges returns a snapshot copy of all recorded ChargeRecords.
func (p *MeteringProxy) Charges() []ChargeRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]ChargeRecord, len(p.charges))
	for i, c := range p.charges {
		if c.CostNanoUSD != nil {
			v := *c.CostNanoUSD
			c.CostNanoUSD = &v
		}
		out[i] = c
	}
	return out
}

// SoftBlocked reports whether soft budget enforcement rejected at least one request.
func (p *MeteringProxy) SoftBlocked() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.softBlocked
}

func (p *MeteringProxy) handle(w http.ResponseWriter, r *http.Request, codec ProtocolCodec) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !codec.Authenticate(r, p.proxyToken) {
		http.Error(w, "unauthorized metering proxy token", http.StatusUnauthorized)
		return
	}

	p.mu.Lock()
	if p.cfg.MaxNanoUSD > 0 && p.spentNano >= p.cfg.MaxNanoUSD {
		p.softBlocked = true
		p.mu.Unlock()
		http.Error(w, `{"error":{"message":"trial soft budget limit reached","type":"budget_exceeded"}}`, http.StatusTooManyRequests)
		return
	}
	p.seq++
	seq := p.seq
	p.mu.Unlock()

	localReqID := fmt.Sprintf("req-%04d", seq)
	if strings.TrimSpace(p.cfg.AttemptToken) != "" {
		localReqID = fmt.Sprintf("%s-req-%04d", p.cfg.AttemptToken, seq)
	}
	source := "gateway:" + codec.Name()

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		http.Error(w, "read request body failed", http.StatusBadRequest)
		return
	}
	preparedBody, err := codec.PrepareRequestBody(rawBody)
	if err != nil {
		http.Error(w, "prepare upstream request failed", http.StatusBadRequest)
		return
	}

	if p.cfg.OnIntent != nil {
		if err := p.cfg.OnIntent(r.Context(), localReqID, source); err != nil {
			http.Error(w, "record request intent failed", http.StatusServiceUnavailable)
			return
		}
	}

	upURL := p.upstream + codec.Path()
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upURL, bytes.NewReader(preparedBody))
	if err != nil {
		http.Error(w, "build upstream request failed", http.StatusBadGateway)
		return
	}
	codec.ApplyUpstreamHeaders(upReq.Header, r.Header, p.cfg.UpstreamKey)

	started := time.Now()
	upResp, err := p.client.Do(upReq)
	if err != nil {
		rec := ChargeRecord{
			LocalRequestID: localReqID,
			Protocol:       codec.Name(),
			StatusCode:     http.StatusBadGateway,
			DurationMS:     max(int64(1), time.Since(started).Milliseconds()),
		}
		p.recordCharge(rec, source)
		http.Error(w, "upstream gateway request failed", http.StatusBadGateway)
		return
	}
	defer upResp.Body.Close()

	for k, vals := range upResp.Header {
		switch strings.ToLower(k) {
		case "content-length", "transfer-encoding", "connection":
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(upResp.StatusCode)

	const maxRespBuf = 32 << 20
	var respBuf bytes.Buffer
	respOverflow := false
	streamCleanEOF := false
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, readErr := upResp.Body.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if !respOverflow {
				if respBuf.Len()+len(chunk) <= maxRespBuf {
					_, _ = respBuf.Write(chunk)
				} else {
					respOverflow = true
				}
			}
			_, _ = w.Write(chunk)
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			streamCleanEOF = errors.Is(readErr, io.EOF)
			break
		}
	}

	var parsed ParsedResponse
	if streamCleanEOF && !respOverflow {
		parsed = codec.ParseResponse(upResp.Header.Get("Content-Type"), respBuf.Bytes())
	}
	var costPtr *int64
	if streamCleanEOF && !respOverflow && parsed.Usage.Complete && p.cfg.HasPrice {
		if cost, cErr := ComputeCostNanoUSD(p.cfg.Price, parsed.Usage); cErr == nil {
			costPtr = &cost
		}
	}
	rec := ChargeRecord{
		LocalRequestID: localReqID,
		Protocol:       codec.Name(),
		UpstreamID:     parsed.UpstreamID,
		Model:          parsed.Model,
		Usage:          parsed.Usage,
		CostNanoUSD:    costPtr,
		StatusCode:     upResp.StatusCode,
		DurationMS:     max(int64(1), time.Since(started).Milliseconds()),
	}
	p.recordCharge(rec, source)
}

func (p *MeteringProxy) recordCharge(rec ChargeRecord, source string) {
	p.mu.Lock()
	p.charges = append(p.charges, rec)
	if rec.CostNanoUSD != nil {
		p.spentNano += *rec.CostNanoUSD
	}
	p.mu.Unlock()

	if p.cfg.OnCharge != nil {
		// Use bounded background context so late cancellation cannot drop an already-settled upstream charge.
		cbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = p.cfg.OnCharge(cbCtx, rec.LocalRequestID, source, rec.CostNanoUSD, rec.UpstreamID)
	}
}

func randomHex16() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
