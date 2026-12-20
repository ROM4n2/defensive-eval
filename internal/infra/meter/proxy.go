package meter

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ChargeRecord captures one observed upstream LLM request through Proxy.
type ChargeRecord struct {
	LocalRequestID string
	Protocol       string
	UpstreamID     string
	RequestedModel string
	ServedModel    string
	Usage          Usage
	CostNanoUSD    *int64 // nil when usage or pricing is incomplete/unknown
	StatusCode     int
	DurationMS     int64
	Error          string
}

// ProxyConfig configures a per-attempt metering Proxy.
type ProxyConfig struct {
	ListenAddr        string
	UpstreamBase      string
	UpstreamKey       string
	DefaultModel      string
	RequireModelMatch bool
	AttemptToken      string
	Catalog           *PriceCatalog
	AllowUnpriced     bool
	MaxNanoUSD        int64 // 0 disables local hard budget cutoff
	Guard             *RequestGuard
	PriorRequests     int // persisted request rows already recorded for this trial
	Codecs            []Codec
	HTTPClient        *http.Client
	OnIntent          func(ctx context.Context, localReqID, source string) error
	OnCharge          func(ctx context.Context, rec ChargeRecord) error
}

// Proxy is a per-attempt HTTP reverse proxy supporting all 4 LLM wire protocols,
// ephemeral container token isolation, exact metering, and local hard budget cutoff.
type Proxy struct {
	cfg        ProxyConfig
	upstream   string
	proxyToken string
	client     *http.Client
	codecs     []Codec
	listener   net.Listener
	server     *http.Server

	mu             sync.Mutex
	seq            int
	charges        []ChargeRecord
	spentNano      int64
	budgetExceeded bool
	chargeErrs     []error
	guardSlot      chan struct{}
	bound          reservation
	limitReason    string
	halted         bool
}

// maxRespBuf caps buffered response bytes used for usage parsing (also the SSE line cap).
const maxRespBuf = 32 << 20

// StartProxy launches a bound per-attempt metering Proxy.
func StartProxy(cfg ProxyConfig) (*Proxy, error) {
	if strings.TrimSpace(cfg.ListenAddr) == "" {
		cfg.ListenAddr = "0.0.0.0:0"
	}
	u, err := url.Parse(strings.TrimSpace(cfg.UpstreamBase))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%w: invalid upstream URL %q", ErrInvalidConfig, cfg.UpstreamBase)
	}
	tok, err := randomHex16()
	if err != nil {
		return nil, fmt.Errorf("generate proxy token: %w", err)
	}
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen meter proxy %q: %w", cfg.ListenAddr, err)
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
	upstream = strings.TrimSuffix(upstream, "/v1beta")
	upstream = strings.TrimSuffix(upstream, "/v1")

	var bound reservation
	if cfg.Guard != nil {
		if cfg.AllowUnpriced || cfg.Catalog == nil {
			return nil, fmt.Errorf("%w: request guard requires a frozen price catalog", ErrInvalidConfig)
		}
		bound, err = cfg.Catalog.reserve(strings.TrimSpace(cfg.DefaultModel), *cfg.Guard, cfg.MaxNanoUSD)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
	}

	p := &Proxy{
		cfg:        cfg,
		upstream:   upstream,
		proxyToken: "dfs-proxy-" + tok,
		client:     client,
		codecs:     codecs,
		listener:   ln,
		bound:      bound,
	}
	if cfg.Guard != nil {
		p.guardSlot = make(chan struct{}, 1)
	}
	p.seq = cfg.PriorRequests
	p.server = &http.Server{
		Handler:           http.HandlerFunc(p.route),
		ReadHeaderTimeout: 15 * time.Second,
	}
	go func() {
		_ = p.server.Serve(ln)
	}()
	return p, nil
}

// Close gracefully stops the proxy and drains active requests using a live bounded context.
func (p *Proxy) Close(ctx context.Context) error {
	if p == nil || p.server == nil {
		return nil
	}
	ctx, cancel := detachedTeardownCtx(ctx)
	defer cancel()
	if err := p.server.Shutdown(ctx); err != nil {
		// Graceful drain failed or timed out: hard-close so listener and conns never leak.
		return p.server.Close()
	}
	return nil
}

// teardownTimeout bounds every teardown call (Proxy.Close and key revocation).
var teardownTimeout = 10 * time.Second

// detachedTeardownCtx returns a bounded context that keeps base values but ignores base
// cancellation, so cleanup still completes when the caller is cancelled mid-teardown.
func detachedTeardownCtx(base context.Context, timeout ...time.Duration) (context.Context, context.CancelFunc) {
	if base == nil {
		base = context.Background()
	}
	d := teardownTimeout
	if len(timeout) > 0 && timeout[0] > 0 {
		d = timeout[0]
	}
	return context.WithTimeout(context.WithoutCancel(base), d)
}

// ChargeErrors returns a snapshot of errors returned by OnCharge callbacks.
func (p *Proxy) ChargeErrors() []error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]error(nil), p.chargeErrs...)
}

// Port returns the bound TCP port.
func (p *Proxy) Port() int {
	if p == nil || p.listener == nil {
		return 0
	}
	if addr, ok := p.listener.Addr().(*net.TCPAddr); ok {
		return addr.Port
	}
	return 0
}

// ProxyToken returns the ephemeral container-side token (never the real upstream key).
func (p *Proxy) ProxyToken() string { return p.proxyToken }

// BaseURL returns the loopback base URL without trailing /v1.
func (p *Proxy) BaseURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d", p.Port())
}

// ContainerBaseURL returns the base URL reachable from inside Docker containers.
func (p *Proxy) ContainerBaseURL(host string) string {
	if strings.TrimSpace(host) == "" {
		host = "host.docker.internal"
	}
	return fmt.Sprintf("http://%s:%d", host, p.Port())
}

// TotalSpentNanoUSD returns total settled spend recorded by this proxy.
func (p *Proxy) TotalSpentNanoUSD() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.spentNano
}

// BudgetExceeded reports whether local hard budget cutoff rejected at least one request.
func (p *Proxy) BudgetExceeded() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.budgetExceeded
}

// Charges returns a snapshot copy of all recorded ChargeRecords.
func (p *Proxy) Charges() []ChargeRecord {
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

func (p *Proxy) route(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/health" {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
		return
	}
	for _, codec := range p.codecs {
		if codec.MatchesPath(r.URL.Path) {
			p.handle(w, r, codec)
			return
		}
	}
	http.NotFound(w, r)
}

func (p *Proxy) handle(w http.ResponseWriter, r *http.Request, codec Codec) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !codec.Authenticate(r, p.proxyToken) {
		http.Error(w, "unauthorized metering proxy token", http.StatusUnauthorized)
		return
	}

	if p.cfg.Guard != nil {
		if codec.Name() != "openai-chat" {
			p.halt("request guard only supports openai-chat")
			http.Error(w, "request guard only supports openai-chat", http.StatusBadRequest)
			return
		}
		// Serialize guarded requests: one in-flight request owns its worst-case
		// reservation until the charge record reaches the ledger.
		select {
		case p.guardSlot <- struct{}{}:
			defer func() { <-p.guardSlot }()
		case <-r.Context().Done():
			return
		}
	}
	if !p.admit() {
		writeLimitRejection(w, p.LimitReason())
		return
	}
	p.mu.Lock()
	p.seq++
	seq := p.seq
	p.mu.Unlock()

	localReqID := fmt.Sprintf("req-%04d", seq)
	if strings.TrimSpace(p.cfg.AttemptToken) != "" {
		localReqID = fmt.Sprintf("%s-req-%04d", p.cfg.AttemptToken, seq)
	}
	source := "meter:" + codec.Name()

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		http.Error(w, "read request body failed", http.StatusBadRequest)
		return
	}
	reqModel := codec.ExtractModel(r.URL.Path, rawBody)
	if p.cfg.RequireModelMatch && (reqModel == "" || reqModel != p.cfg.DefaultModel) {
		p.recordCharge(ChargeRecord{LocalRequestID: localReqID, Protocol: codec.Name(), RequestedModel: reqModel, StatusCode: http.StatusBadRequest, Error: "model mismatch"})
		http.Error(w, "model mismatch", http.StatusBadRequest)
		return
	}
	if reqModel == "" {
		reqModel = strings.TrimSpace(p.cfg.DefaultModel)
	}

	// Fail closed on missing price before forwarding paid traffic.
	var prePrice ModelPrice
	hasPrePrice := false
	if p.cfg.Catalog != nil && !p.cfg.AllowUnpriced {
		price, ok := p.cfg.Catalog.Lookup(r.Context(), reqModel)
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
				"message": `missing price for model "` + reqModel + `"`,
				"type":    "price_missing",
			}})
			return
		}
		prePrice = price
		hasPrePrice = true
	}

	preparedBody, err := codec.PrepareRequestBody(rawBody)
	if err != nil {
		http.Error(w, "prepare upstream request failed", http.StatusBadRequest)
		return
	}
	if p.cfg.Guard != nil {
		preparedBody, err = p.bound.prepare(preparedBody, strings.TrimSpace(p.cfg.DefaultModel))
		if err != nil {
			http.Error(w, "prepare guarded request failed: "+err.Error(), http.StatusBadRequest)
			return
		}
	}

	if p.cfg.OnIntent != nil {
		if err := p.cfg.OnIntent(r.Context(), localReqID, source); err != nil {
			p.mu.Lock()
			p.halted = true
			p.limitReason = "record request intent failed"
			p.chargeErrs = append(p.chargeErrs, fmt.Errorf("persist request intent %s: %w", localReqID, err))
			p.mu.Unlock()
			http.Error(w, "record request intent failed", http.StatusServiceUnavailable)
			return
		}
	}

	upURL := p.buildUpstreamURL(r.URL)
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
			RequestedModel: reqModel,
			StatusCode:     http.StatusBadGateway,
			DurationMS:     max(int64(1), time.Since(started).Milliseconds()),
			Error:          err.Error(),
		}
		p.recordCharge(rec)
		http.Error(w, ErrUpstreamFailed.Error(), http.StatusBadGateway)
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

	var respBuf bytes.Buffer
	respOverflow := false
	streamCleanEOF := false
	var readErr error
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		var n int
		n, readErr = upResp.Body.Read(buf)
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

	contentType := upResp.Header.Get("Content-Type")
	var parsed ParsedResponse
	if !respOverflow && respBuf.Len() > 0 {
		parsed = codec.ParseResponse(contentType, respBuf.Bytes())
	}
	var costPtr *int64
	streamOK := streamCleanEOF || (isSSE(contentType, respBuf.Bytes()) && errors.Is(readErr, context.Canceled))
	if !respOverflow && parsed.Usage.Complete && streamOK {
		priceCtx, cancelPrice := detachedTeardownCtx(r.Context(), 5*time.Second)
		// A different served model must have its own quote. Some legacy
		// protocols omit identity; strict experiments cannot infer it.
		sameModel := parsed.Model == reqModel || (parsed.Model == "" && !p.cfg.RequireModelMatch)
		price, ok := p.resolvePrice(priceCtx, parsed.Model, prePrice, hasPrePrice && sameModel)
		cancelPrice()
		if ok {
			if cost, cErr := ComputeCostNanoUSD(price, parsed.Usage); cErr == nil {
				costPtr = &cost
			}
		}
	}
	var recErr string
	if respOverflow {
		recErr = fmt.Sprintf("response body exceeded %d byte metering buffer", maxRespBuf)
	} else if !streamCleanEOF && !parsed.Usage.Complete && readErr != nil {
		recErr = readErr.Error()
	}
	rec := ChargeRecord{
		LocalRequestID: localReqID,
		Protocol:       codec.Name(),
		UpstreamID:     parsed.UpstreamID,
		RequestedModel: reqModel,
		ServedModel:    parsed.Model,
		Usage:          parsed.Usage,
		CostNanoUSD:    costPtr,
		StatusCode:     upResp.StatusCode,
		DurationMS:     max(int64(1), time.Since(started).Milliseconds()),
		Error:          recErr,
	}
	p.recordCharge(rec)
}

func (p *Proxy) resolvePrice(ctx context.Context, servedModel string, prePrice ModelPrice, hasPrePrice bool) (ModelPrice, bool) {
	if servedModel != "" && p.cfg.Catalog != nil {
		if price, ok := p.cfg.Catalog.Lookup(ctx, servedModel); ok {
			return price, true
		}
	}
	return prePrice, hasPrePrice
}

func (p *Proxy) buildUpstreamURL(reqURL *url.URL) string {
	path := reqURL.Path
	switch path {
	case "/chat/completions", "/responses", "/messages":
		path = "/v1" + path
	}
	target := p.upstream + path
	q := reqURL.Query()
	q.Del("key") // never forward container proxy token in URL query string
	if encoded := q.Encode(); encoded != "" {
		target += "?" + encoded
	}
	return target
}

func (p *Proxy) recordCharge(rec ChargeRecord) {
	p.mu.Lock()
	p.charges = append(p.charges, rec)
	if rec.CostNanoUSD != nil {
		p.spentNano += *rec.CostNanoUSD
		if p.cfg.MaxNanoUSD > 0 && p.spentNano >= p.cfg.MaxNanoUSD {
			p.budgetExceeded = true
			if p.limitReason == "" {
				p.limitReason = "trial hard budget limit reached"
			}
		}
	} else if p.cfg.RequireModelMatch || p.cfg.Guard != nil {
		p.halted = true
		if p.limitReason == "" {
			p.limitReason = "missing or invalid billing evidence"
		}
	}
	p.mu.Unlock()

	if p.cfg.OnCharge != nil {
		cbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := p.cfg.OnCharge(cbCtx, rec); err != nil {
			log.Printf("meter: OnCharge failed for %s: %v", rec.LocalRequestID, err)
			p.mu.Lock()
			p.chargeErrs = append(p.chargeErrs, err)
			p.mu.Unlock()
		}
	}
}

func randomHex16() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func writeLimitRejection(w http.ResponseWriter, reason string) {
	if strings.TrimSpace(reason) == "" {
		reason = ErrBudgetExceeded.Error()
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusPaymentRequired)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
		"message": reason,
		"type":    "budget_exceeded",
	}})
}
