package meter

import (
	"bufio"
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strings"
)

// ParsedResponse holds normalized identity and usage metadata extracted from an upstream LLM response.
type ParsedResponse struct {
	UpstreamID string
	Model      string
	Usage      Usage
}

// Codec abstracts wire-protocol specifics across the 4 standard LLM APIs.
type Codec interface {
	Name() string
	MatchesPath(path string) bool
	Authenticate(r *http.Request, proxyToken string) bool
	ExtractModel(reqPath string, reqBody []byte) string
	PrepareRequestBody(raw []byte) ([]byte, error)
	ApplyUpstreamHeaders(dst, src http.Header, upstreamKey string)
	ParseResponse(contentType string, body []byte) ParsedResponse
}

// DefaultCodecs returns all 4 built-in wire protocol codecs.
func DefaultCodecs() []Codec {
	return []Codec{
		OpenAIChatCodec{},
		OpenAIResponsesCodec{},
		AnthropicMessagesCodec{},
		GoogleGenAICodec{},
	}
}

func constantTimeEqual(a, b string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func extractJSONModel(body []byte) string {
	var payload struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.Model)
}

func isSSE(contentType string, body []byte) bool {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "text/event-stream") {
		return true
	}
	if strings.Contains(ct, "application/json") {
		return false
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] == '{' || trimmed[0] == '[' {
		return false
	}
	return bytes.HasPrefix(trimmed, []byte("data:")) || bytes.HasPrefix(trimmed, []byte("event:"))
}

// maxSSELine caps a single SSE line; it matches the proxy's response buffer so any
// bufferable stream is parseable.
const maxSSELine = maxRespBuf

// scanSSE walks an SSE body, assembling multi-line `data:` blocks per event (joined by "\n",
// dispatched on a blank line or EOF). It reports whether scanning succeeded and whether the
// terminal `data: [DONE]` sentinel was observed. `[DONE]` is never passed to handle.
func scanSSE(body []byte, handle func(event, data string)) (ok, sawDone bool) {
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSELine)
	curEvent := ""
	var dataLines []string
	flush := func() {
		if len(dataLines) > 0 {
			data := strings.TrimSpace(strings.Join(dataLines, "\n"))
			switch {
			case data == "[DONE]":
				sawDone = true
			case data != "":
				handle(curEvent, data)
			}
		}
		dataLines = dataLines[:0]
		curEvent = ""
	}
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		switch {
		case strings.TrimSpace(line) == "":
			flush()
		case strings.HasPrefix(line, "event:"):
			curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			dataLines = append(dataLines, strings.TrimPrefix(line, "data:"))
		}
	}
	flush()
	return scanner.Err() == nil, sawDone
}

// usageSane rejects negative counters and int64 overflow across the summed total.
func usageSane(u Usage) bool {
	var total int64
	for _, v := range []int64{u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens} {
		if v < 0 || total > math.MaxInt64-v {
			return false
		}
		total += v
	}
	return true
}

// --- 1. OpenAI Chat Completions (/v1/chat/completions) ---

// OpenAIChatCodec implements Codec for POST /v1/chat/completions.
type OpenAIChatCodec struct{}

func (OpenAIChatCodec) Name() string { return "openai-chat" }

func (OpenAIChatCodec) MatchesPath(path string) bool {
	return path == "/v1/chat/completions" || path == "/chat/completions"
}

func (OpenAIChatCodec) Authenticate(r *http.Request, proxyToken string) bool {
	return constantTimeEqual(r.Header.Get("Authorization"), "Bearer "+proxyToken)
}

func (OpenAIChatCodec) ExtractModel(_ string, reqBody []byte) string {
	return extractJSONModel(reqBody)
}

func (OpenAIChatCodec) PrepareRequestBody(raw []byte) ([]byte, error) {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return raw, nil
	}
	if stream, ok := payload["stream"].(bool); ok && stream {
		opts, _ := payload["stream_options"].(map[string]any)
		if opts == nil {
			opts = map[string]any{}
		}
		opts["include_usage"] = true
		payload["stream_options"] = opts
		return json.Marshal(payload)
	}
	return raw, nil
}

func (OpenAIChatCodec) ApplyUpstreamHeaders(dst, _ http.Header, upstreamKey string) {
	dst.Set("Content-Type", "application/json")
	if strings.TrimSpace(upstreamKey) != "" {
		dst.Set("Authorization", "Bearer "+upstreamKey)
	}
}

func (OpenAIChatCodec) ParseResponse(contentType string, body []byte) ParsedResponse {
	if isSSE(contentType, body) {
		return parseOpenAIChatSSE(body)
	}
	return parseOpenAIChatJSON(body)
}

type openAIChatUsage struct {
	PromptTokens        *int64 `json:"prompt_tokens"`
	CompletionTokens    *int64 `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func normalizeOpenAIChatUsage(u *openAIChatUsage) Usage {
	if u == nil || u.PromptTokens == nil || u.CompletionTokens == nil {
		return Usage{}
	}
	var cached int64
	if u.PromptTokensDetails != nil {
		cached = u.PromptTokensDetails.CachedTokens
	}
	prompt, completion := *u.PromptTokens, *u.CompletionTokens
	if prompt < 0 || completion < 0 || cached < 0 {
		return Usage{}
	}
	out := Usage{
		InputTokens:     max(int64(0), prompt-cached),
		OutputTokens:    completion,
		CacheReadTokens: cached,
	}
	out.Complete = usageSane(out)
	return out
}

func parseOpenAIChatJSON(body []byte) ParsedResponse {
	var resp struct {
		ID    string           `json:"id"`
		Model string           `json:"model"`
		Usage *openAIChatUsage `json:"usage"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(body), &resp); err != nil {
		return ParsedResponse{}
	}
	return ParsedResponse{
		UpstreamID: strings.TrimSpace(resp.ID),
		Model:      strings.TrimSpace(resp.Model),
		Usage:      normalizeOpenAIChatUsage(resp.Usage),
	}
}

func parseOpenAIChatSSE(body []byte) ParsedResponse {
	var out ParsedResponse
	var sawError bool
	ok, sawDone := scanSSE(body, func(event, data string) {
		if event == "error" {
			sawError = true
			return
		}
		var chunk struct {
			ID    string           `json:"id"`
			Model string           `json:"model"`
			Error json.RawMessage  `json:"error"`
			Usage *openAIChatUsage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			sawError = true
			return
		}
		if len(bytes.TrimSpace(chunk.Error)) > 0 && string(bytes.TrimSpace(chunk.Error)) != "null" {
			sawError = true
			return
		}
		if chunk.ID != "" {
			out.UpstreamID = strings.TrimSpace(chunk.ID)
		}
		if chunk.Model != "" {
			out.Model = strings.TrimSpace(chunk.Model)
		}
		if chunk.Usage != nil {
			out.Usage = normalizeOpenAIChatUsage(chunk.Usage)
			if !out.Usage.Complete {
				sawError = true
			}
		}
	})
	if !ok || sawError || !sawDone {
		out.Usage.Complete = false
	}
	return out
}

// --- 2. OpenAI Responses API (/v1/responses) ---

// OpenAIResponsesCodec implements Codec for POST /v1/responses.
type OpenAIResponsesCodec struct{}

func (OpenAIResponsesCodec) Name() string { return "openai-responses" }

func (OpenAIResponsesCodec) MatchesPath(path string) bool {
	return path == "/v1/responses" || path == "/responses"
}

func (OpenAIResponsesCodec) Authenticate(r *http.Request, proxyToken string) bool {
	return constantTimeEqual(r.Header.Get("Authorization"), "Bearer "+proxyToken)
}

func (OpenAIResponsesCodec) ExtractModel(_ string, reqBody []byte) string {
	return extractJSONModel(reqBody)
}

func (OpenAIResponsesCodec) PrepareRequestBody(raw []byte) ([]byte, error) {
	return raw, nil
}

func (OpenAIResponsesCodec) ApplyUpstreamHeaders(dst, _ http.Header, upstreamKey string) {
	dst.Set("Content-Type", "application/json")
	if strings.TrimSpace(upstreamKey) != "" {
		dst.Set("Authorization", "Bearer "+upstreamKey)
	}
}

func (OpenAIResponsesCodec) ParseResponse(contentType string, body []byte) ParsedResponse {
	if isSSE(contentType, body) {
		return parseOpenAIResponsesSSE(body)
	}
	return parseOpenAIResponsesJSON(body)
}

type openAIResponsesUsage struct {
	InputTokens        int64 `json:"input_tokens"`
	OutputTokens       int64 `json:"output_tokens"`
	InputTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

func normalizeOpenAIResponsesUsage(u *openAIResponsesUsage) Usage {
	if u == nil {
		return Usage{}
	}
	var cached int64
	if u.InputTokensDetails != nil {
		cached = u.InputTokensDetails.CachedTokens
	}
	if u.InputTokens < 0 || u.OutputTokens < 0 || cached < 0 {
		return Usage{}
	}
	out := Usage{
		InputTokens:     max(int64(0), u.InputTokens-cached),
		OutputTokens:    u.OutputTokens,
		CacheReadTokens: cached,
	}
	out.Complete = usageSane(out)
	return out
}

func parseOpenAIResponsesJSON(body []byte) ParsedResponse {
	var resp struct {
		ID    string                `json:"id"`
		Model string                `json:"model"`
		Usage *openAIResponsesUsage `json:"usage"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(body), &resp); err != nil {
		return ParsedResponse{}
	}
	return ParsedResponse{
		UpstreamID: strings.TrimSpace(resp.ID),
		Model:      strings.TrimSpace(resp.Model),
		Usage:      normalizeOpenAIResponsesUsage(resp.Usage),
	}
}

func parseOpenAIResponsesSSE(body []byte) ParsedResponse {
	var out ParsedResponse
	var sawCompleted, sawError bool
	ok, _ := scanSSE(body, func(event, data string) {
		if event == "error" || event == "response.failed" || event == "response.incomplete" {
			sawError = true
			return
		}
		var ev struct {
			Type     string `json:"type"`
			Response *struct {
				ID    string                `json:"id"`
				Model string                `json:"model"`
				Usage *openAIResponsesUsage `json:"usage"`
			} `json:"response"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			sawError = true
			return
		}
		switch ev.Type {
		case "error", "response.failed", "response.incomplete":
			sawError = true
			return
		}
		if ev.Response != nil {
			if ev.Response.ID != "" {
				out.UpstreamID = strings.TrimSpace(ev.Response.ID)
			}
			if ev.Response.Model != "" {
				out.Model = strings.TrimSpace(ev.Response.Model)
			}
			if ev.Type == "response.completed" && ev.Response.Usage != nil {
				out.Usage = normalizeOpenAIResponsesUsage(ev.Response.Usage)
				sawCompleted = out.Usage.Complete
				if !sawCompleted {
					sawError = true
				}
			}
		}
	})
	out.Usage.Complete = ok && !sawError && sawCompleted
	return out
}

// --- 3. Anthropic Messages (/v1/messages) ---

// AnthropicMessagesCodec implements Codec for POST /v1/messages.
type AnthropicMessagesCodec struct{}

func (AnthropicMessagesCodec) Name() string { return "anthropic-messages" }

func (AnthropicMessagesCodec) MatchesPath(path string) bool {
	return path == "/v1/messages" || path == "/messages"
}

func (AnthropicMessagesCodec) Authenticate(r *http.Request, proxyToken string) bool {
	if constantTimeEqual(r.Header.Get("x-api-key"), proxyToken) {
		return true
	}
	return constantTimeEqual(r.Header.Get("Authorization"), "Bearer "+proxyToken)
}

func (AnthropicMessagesCodec) ExtractModel(_ string, reqBody []byte) string {
	return extractJSONModel(reqBody)
}

func (AnthropicMessagesCodec) PrepareRequestBody(raw []byte) ([]byte, error) {
	return raw, nil
}

func (AnthropicMessagesCodec) ApplyUpstreamHeaders(dst, src http.Header, upstreamKey string) {
	dst.Set("Content-Type", "application/json")
	ver := strings.TrimSpace(src.Get("anthropic-version"))
	if ver == "" {
		ver = "2023-06-01"
	}
	dst.Set("anthropic-version", ver)
	if beta := strings.TrimSpace(src.Get("anthropic-beta")); beta != "" {
		dst.Set("anthropic-beta", beta)
	}
	if strings.TrimSpace(upstreamKey) != "" {
		dst.Set("x-api-key", upstreamKey)
	}
}

func (AnthropicMessagesCodec) ParseResponse(contentType string, body []byte) ParsedResponse {
	if isSSE(contentType, body) {
		return parseAnthropicSSE(body)
	}
	return parseAnthropicJSON(body)
}

type anthropicUsagePayload struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
}

func mergeAnthropicUsageFields(dst *Usage, u *anthropicUsagePayload) (hasInput, hasOutput, hasNegative bool) {
	if u == nil {
		return false, false, false
	}
	if u.InputTokens != nil {
		if *u.InputTokens < 0 {
			hasNegative = true
		} else {
			dst.InputTokens = *u.InputTokens
		}
		hasInput = true
	}
	if u.OutputTokens != nil {
		if *u.OutputTokens < 0 {
			hasNegative = true
		} else {
			dst.OutputTokens = *u.OutputTokens
		}
		hasOutput = true
	}
	if u.CacheCreationInputTokens != nil {
		if *u.CacheCreationInputTokens < 0 {
			hasNegative = true
		} else {
			dst.CacheWriteTokens = *u.CacheCreationInputTokens
		}
	}
	if u.CacheReadInputTokens != nil {
		if *u.CacheReadInputTokens < 0 {
			hasNegative = true
		} else {
			dst.CacheReadTokens = *u.CacheReadInputTokens
		}
	}
	return hasInput, hasOutput, hasNegative
}

func parseAnthropicJSON(body []byte) ParsedResponse {
	var resp struct {
		ID    string                 `json:"id"`
		Model string                 `json:"model"`
		Usage *anthropicUsagePayload `json:"usage"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(body), &resp); err != nil {
		return ParsedResponse{}
	}
	var u Usage
	hasIn, hasOut, hasNeg := mergeAnthropicUsageFields(&u, resp.Usage)
	if hasNeg || !usageSane(u) {
		u = Usage{}
	} else {
		u.Complete = hasIn && hasOut
	}
	return ParsedResponse{
		UpstreamID: strings.TrimSpace(resp.ID),
		Model:      strings.TrimSpace(resp.Model),
		Usage:      u,
	}
}

func parseAnthropicSSE(body []byte) ParsedResponse {
	var out ParsedResponse
	var sawStartInput, sawDeltaOutput, sawStop, sawError bool
	ok, _ := scanSSE(body, func(event, data string) {
		if event == "error" {
			sawError = true
			return
		}
		var ev struct {
			Type    string `json:"type"`
			Message *struct {
				ID    string                 `json:"id"`
				Model string                 `json:"model"`
				Usage *anthropicUsagePayload `json:"usage"`
			} `json:"message"`
			Usage *anthropicUsagePayload `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			sawError = true
			return
		}
		if ev.Type == "error" {
			sawError = true
			return
		}
		if ev.Type == "message_stop" {
			sawStop = true
		}
		if ev.Message != nil {
			if ev.Message.ID != "" {
				out.UpstreamID = strings.TrimSpace(ev.Message.ID)
			}
			if ev.Message.Model != "" {
				out.Model = strings.TrimSpace(ev.Message.Model)
			}
			hasIn, _, hasNeg := mergeAnthropicUsageFields(&out.Usage, ev.Message.Usage)
			if hasNeg {
				sawError = true
			}
			if ev.Type == "message_start" && hasIn {
				sawStartInput = true
			}
		}
		if ev.Usage != nil {
			_, hasOut, hasNeg := mergeAnthropicUsageFields(&out.Usage, ev.Usage)
			if hasNeg {
				sawError = true
			}
			if ev.Type == "message_delta" && hasOut {
				sawDeltaOutput = true
			}
		}
	})
	if sawError || !usageSane(out.Usage) {
		out.Usage = Usage{}
		return out
	}
	out.Usage.Complete = ok && sawStartInput && sawDeltaOutput && sawStop
	return out
}

// --- 4. Google GenAI (/v1beta/models/{model}:generateContent | :streamGenerateContent) ---

// GoogleGenAICodec implements Codec for Google Generative Language API endpoints.
type GoogleGenAICodec struct{}

func (GoogleGenAICodec) Name() string { return "google-genai" }

var googleModelSegmentRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func (GoogleGenAICodec) MatchesPath(path string) bool {
	var rest string
	switch {
	case strings.HasPrefix(path, "/v1beta/models/"):
		rest = strings.TrimPrefix(path, "/v1beta/models/")
	case strings.HasPrefix(path, "/v1/models/"):
		rest = strings.TrimPrefix(path, "/v1/models/")
	default:
		return false
	}
	model, ok := strings.CutSuffix(rest, ":generateContent")
	if !ok {
		model, ok = strings.CutSuffix(rest, ":streamGenerateContent")
	}
	if !ok || model == "." || model == ".." {
		return false
	}
	return googleModelSegmentRe.MatchString(model)
}

func (GoogleGenAICodec) Authenticate(r *http.Request, proxyToken string) bool {
	if constantTimeEqual(r.Header.Get("x-goog-api-key"), proxyToken) {
		return true
	}
	if constantTimeEqual(r.URL.Query().Get("key"), proxyToken) {
		return true
	}
	return constantTimeEqual(r.Header.Get("Authorization"), "Bearer "+proxyToken)
}

func (GoogleGenAICodec) ExtractModel(reqPath string, _ []byte) string {
	idx := strings.Index(reqPath, "/models/")
	if idx < 0 {
		return ""
	}
	rest := reqPath[idx+len("/models/"):]
	model, _, _ := strings.Cut(rest, ":")
	return strings.TrimSpace(model)
}

func (GoogleGenAICodec) PrepareRequestBody(raw []byte) ([]byte, error) {
	return raw, nil
}

func (GoogleGenAICodec) ApplyUpstreamHeaders(dst, _ http.Header, upstreamKey string) {
	dst.Set("Content-Type", "application/json")
	if strings.TrimSpace(upstreamKey) != "" {
		dst.Set("x-goog-api-key", upstreamKey)
	}
}

func (GoogleGenAICodec) ParseResponse(contentType string, body []byte) ParsedResponse {
	if isSSE(contentType, body) {
		return parseGoogleGenAISSE(body)
	}
	return parseGoogleGenAIJSON(body)
}

type googleUsageMetadata struct {
	PromptTokenCount        int64 `json:"promptTokenCount"`
	CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
	ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
	CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
}

func normalizeGoogleUsage(u *googleUsageMetadata) Usage {
	if u == nil {
		return Usage{}
	}
	if u.PromptTokenCount < 0 || u.CandidatesTokenCount < 0 || u.ThoughtsTokenCount < 0 || u.CachedContentTokenCount < 0 ||
		u.CandidatesTokenCount > math.MaxInt64-u.ThoughtsTokenCount {
		return Usage{}
	}
	cached := u.CachedContentTokenCount
	out := Usage{
		InputTokens:     max(int64(0), u.PromptTokenCount-cached),
		OutputTokens:    u.CandidatesTokenCount + u.ThoughtsTokenCount,
		CacheReadTokens: cached,
	}
	out.Complete = usageSane(out)
	return out
}

type googleResponseChunk struct {
	ResponseID    string               `json:"responseId"`
	ModelVersion  string               `json:"modelVersion"`
	Error         json.RawMessage      `json:"error"`
	UsageMetadata *googleUsageMetadata `json:"usageMetadata"`
	Candidates    []struct {
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
}

func parseGoogleGenAIJSON(body []byte) ParsedResponse {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var chunks []googleResponseChunk
		if err := json.Unmarshal(trimmed, &chunks); err != nil {
			return ParsedResponse{}
		}
		var out ParsedResponse
		for _, c := range chunks {
			if len(bytes.TrimSpace(c.Error)) > 0 && string(bytes.TrimSpace(c.Error)) != "null" {
				out.Usage.Complete = false
				return out
			}
			if c.ResponseID != "" {
				out.UpstreamID = strings.TrimSpace(c.ResponseID)
			}
			if c.ModelVersion != "" {
				out.Model = strings.TrimSpace(c.ModelVersion)
			}
			if c.UsageMetadata != nil {
				out.Usage = normalizeGoogleUsage(c.UsageMetadata)
			}
		}
		return out
	}
	var resp googleResponseChunk
	if err := json.Unmarshal(trimmed, &resp); err != nil {
		return ParsedResponse{}
	}
	if len(bytes.TrimSpace(resp.Error)) > 0 && string(bytes.TrimSpace(resp.Error)) != "null" {
		return ParsedResponse{}
	}
	return ParsedResponse{
		UpstreamID: strings.TrimSpace(resp.ResponseID),
		Model:      strings.TrimSpace(resp.ModelVersion),
		Usage:      normalizeGoogleUsage(resp.UsageMetadata),
	}
}

func parseGoogleGenAISSE(body []byte) ParsedResponse {
	var out ParsedResponse
	var sawError, sawFinish bool
	ok, _ := scanSSE(body, func(event, data string) {
		if event == "error" {
			sawError = true
			return
		}
		var chunk googleResponseChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			sawError = true
			return
		}
		for _, cand := range chunk.Candidates {
			if cand.FinishReason != "" {
				sawFinish = true
			}
		}
		if len(bytes.TrimSpace(chunk.Error)) > 0 && string(bytes.TrimSpace(chunk.Error)) != "null" {
			sawError = true
			return
		}
		if chunk.ResponseID != "" {
			out.UpstreamID = strings.TrimSpace(chunk.ResponseID)
		}
		if chunk.ModelVersion != "" {
			out.Model = strings.TrimSpace(chunk.ModelVersion)
		}
		if chunk.UsageMetadata != nil {
			out.Usage = normalizeGoogleUsage(chunk.UsageMetadata)
			if !out.Usage.Complete {
				sawError = true
			}
		}
	})
	if !ok || sawError || !sawFinish {
		out.Usage.Complete = false
	}
	return out
}
