package gateway

import (
	"bufio"
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
)

// ParsedResponse holds normalized identity and usage metadata extracted from an upstream LLM response.
type ParsedResponse struct {
	UpstreamID string
	Model      string
	Usage      Usage
}

// ProtocolCodec abstracts wire-protocol specifics (OpenAI Chat, Anthropic Messages, etc.)
// so MeteringProxy stays protocol-agnostic.
type ProtocolCodec interface {
	Name() string
	Path() string
	Authenticate(r *http.Request, proxyToken string) bool
	PrepareRequestBody(raw []byte) ([]byte, error)
	ApplyUpstreamHeaders(dst, src http.Header, upstreamKey string)
	ParseResponse(contentType string, body []byte) ParsedResponse
}

func constantTimeEqual(a, b string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// OpenAIChatCodec implements ProtocolCodec for OpenAI-compatible POST /v1/chat/completions.
type OpenAIChatCodec struct{}

func (OpenAIChatCodec) Name() string { return "openai-chat" }
func (OpenAIChatCodec) Path() string { return "/v1/chat/completions" }

func (OpenAIChatCodec) Authenticate(r *http.Request, proxyToken string) bool {
	return constantTimeEqual(r.Header.Get("Authorization"), "Bearer "+proxyToken)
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
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		return encoded, nil
	}
	return raw, nil
}

func (OpenAIChatCodec) ApplyUpstreamHeaders(dst, _ http.Header, upstreamKey string) {
	dst.Set("Content-Type", "application/json")
	if strings.TrimSpace(upstreamKey) != "" {
		dst.Set("Authorization", "Bearer "+upstreamKey)
	}
}

func isSSE(contentType string, body []byte) bool {
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return true
	}
	if strings.Contains(strings.ToLower(contentType), "application/json") {
		return false
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] == '{' || trimmed[0] == '[' {
		return false
	}
	return bytes.HasPrefix(trimmed, []byte("data:")) || bytes.HasPrefix(trimmed, []byte("event:"))
}

func (OpenAIChatCodec) ParseResponse(contentType string, body []byte) ParsedResponse {
	if isSSE(contentType, body) {
		return parseOpenAISSE(body)
	}
	return parseOpenAIJSON(body)
}

type openAIUsagePayload struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func normalizeOpenAIUsage(u *openAIUsagePayload) Usage {
	if u == nil {
		return Usage{}
	}
	var cached int64
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		cached = u.PromptTokensDetails.CachedTokens
	}
	uncached := u.PromptTokens - cached
	if uncached < 0 {
		uncached = 0
	}
	return Usage{
		InputTokens:     uncached,
		OutputTokens:    u.CompletionTokens,
		CacheReadTokens: cached,
		Complete:        true,
	}
}

func parseOpenAIJSON(body []byte) ParsedResponse {
	var resp struct {
		ID    string              `json:"id"`
		Model string              `json:"model"`
		Usage *openAIUsagePayload `json:"usage"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(body), &resp); err != nil {
		return ParsedResponse{}
	}
	return ParsedResponse{
		UpstreamID: strings.TrimSpace(resp.ID),
		Model:      strings.TrimSpace(resp.Model),
		Usage:      normalizeOpenAIUsage(resp.Usage),
	}
}

func parseOpenAISSE(body []byte) ParsedResponse {
	var out ParsedResponse
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk struct {
			ID    string              `json:"id"`
			Model string              `json:"model"`
			Usage *openAIUsagePayload `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		if chunk.ID != "" {
			out.UpstreamID = strings.TrimSpace(chunk.ID)
		}
		if chunk.Model != "" {
			out.Model = strings.TrimSpace(chunk.Model)
		}
		if chunk.Usage != nil {
			out.Usage = normalizeOpenAIUsage(chunk.Usage)
		}
	}
	if scanner.Err() != nil {
		out.Usage.Complete = false
	}
	return out
}

// AnthropicMessagesCodec implements ProtocolCodec for Anthropic-compatible POST /v1/messages.
type AnthropicMessagesCodec struct{}

func (AnthropicMessagesCodec) Name() string { return "anthropic-messages" }
func (AnthropicMessagesCodec) Path() string { return "/v1/messages" }

func (AnthropicMessagesCodec) Authenticate(r *http.Request, proxyToken string) bool {
	if constantTimeEqual(r.Header.Get("x-api-key"), proxyToken) {
		return true
	}
	return constantTimeEqual(r.Header.Get("Authorization"), "Bearer "+proxyToken)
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

func mergeAnthropicUsageFields(dst *Usage, u *anthropicUsagePayload) (hasInput, hasOutput bool) {
	if u == nil {
		return false, false
	}
	if u.InputTokens != nil {
		dst.InputTokens = *u.InputTokens
		hasInput = true
	}
	if u.OutputTokens != nil {
		dst.OutputTokens = *u.OutputTokens
		hasOutput = true
	}
	if u.CacheCreationInputTokens != nil {
		dst.CacheWriteTokens = *u.CacheCreationInputTokens
	}
	if u.CacheReadInputTokens != nil {
		dst.CacheReadTokens = *u.CacheReadInputTokens
	}
	return hasInput, hasOutput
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
	hasIn, hasOut := mergeAnthropicUsageFields(&u, resp.Usage)
	u.Complete = hasIn && hasOut
	return ParsedResponse{
		UpstreamID: strings.TrimSpace(resp.ID),
		Model:      strings.TrimSpace(resp.Model),
		Usage:      u,
	}
}

func parseAnthropicSSE(body []byte) ParsedResponse {
	var out ParsedResponse
	var sawStartInput, sawDeltaOutput, sawError bool
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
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
			continue
		}
		if ev.Type == "error" {
			sawError = true
			continue
		}
		if ev.Message != nil {
			if ev.Message.ID != "" {
				out.UpstreamID = strings.TrimSpace(ev.Message.ID)
			}
			if ev.Message.Model != "" {
				out.Model = strings.TrimSpace(ev.Message.Model)
			}
			hasIn, _ := mergeAnthropicUsageFields(&out.Usage, ev.Message.Usage)
			if ev.Type == "message_start" && hasIn {
				sawStartInput = true
			}
		}
		if ev.Usage != nil {
			_, hasOut := mergeAnthropicUsageFields(&out.Usage, ev.Usage)
			if ev.Type == "message_delta" && hasOut {
				sawDeltaOutput = true
			}
		}
	}
	out.Usage.Complete = scanner.Err() == nil && !sawError && sawStartInput && sawDeltaOutput
	return out
}

// DefaultCodecs returns the built-in wire protocol codecs (OpenAI Chat + Anthropic Messages).
func DefaultCodecs() []ProtocolCodec {
	return []ProtocolCodec{
		OpenAIChatCodec{},
		AnthropicMessagesCodec{},
	}
}
