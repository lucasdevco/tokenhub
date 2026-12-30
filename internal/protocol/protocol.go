// Package protocol models the four supported AI API protocol families
// (OpenAI Chat Completions, OpenAI Responses, Anthropic Messages, and Google Gemini),
// provides O(1) conservative token estimation, multiplier bound validation,
// Fast-Path streaming Usage/TTFT extraction, and 4x4 cross-protocol conversion.
// This package has zero internal dependencies.
package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Format identifies one of the four canonical AI protocol families or raw passthrough.
type Format string

const (
	FormatOpenAIChat        Format = "openai_chat"
	FormatOpenAIResponses   Format = "openai_responses"
	FormatAnthropicMessages Format = "anthropic_messages"
	FormatGemini            Format = "gemini"
	FormatPassthrough       Format = "passthrough"
)

// Valid reports whether f is one of the four canonical AI protocol formats.
func (f Format) Valid() bool {
	switch f {
	case FormatOpenAIChat, FormatOpenAIResponses, FormatAnthropicMessages, FormatGemini:
		return true
	default:
		return false
	}
}

// StreamSink receives downstream HTTP headers and streaming response chunks.
// A StreamRunner must only invoke WriteHeader/WriteEvent after upstream returns 2xx.
type StreamSink interface {
	WriteHeader(status int, headers map[string]string) error
	WriteEvent(ctx context.Context, chunk []byte) error
	Flush() error
	BytesWritten() int64
}

// Usage is the normalized token accounting model across all four protocol families.
type Usage struct {
	InputTokens        int64 `json:"input_tokens"`
	OutputTokens       int64 `json:"output_tokens"`
	CacheReadTokens    int64 `json:"cache_read_tokens,omitempty"`
	CacheWrite5mTokens int64 `json:"cache_write_5m_tokens,omitempty"`
	CacheWrite1hTokens int64 `json:"cache_write_1h_tokens,omitempty"`
	ReasoningTokens    int64 `json:"reasoning_tokens,omitempty"`
	TotalTokens        int64 `json:"total_tokens"`
	ToolCalls          int64 `json:"tool_calls,omitempty"`
	Estimated          bool  `json:"estimated,omitempty"`
}

// MergeNonZero overlays incoming onto u: later positive values overwrite earlier
// values, while later zero values never erase an earlier positive count.
func (u Usage) MergeNonZero(incoming Usage) Usage {
	out := u
	if incoming.InputTokens > 0 {
		out.InputTokens = incoming.InputTokens
	}
	if incoming.OutputTokens > 0 {
		out.OutputTokens = incoming.OutputTokens
	}
	if incoming.CacheReadTokens > 0 {
		out.CacheReadTokens = incoming.CacheReadTokens
	}
	if incoming.CacheWrite5mTokens > 0 {
		out.CacheWrite5mTokens = incoming.CacheWrite5mTokens
	}
	if incoming.CacheWrite1hTokens > 0 {
		out.CacheWrite1hTokens = incoming.CacheWrite1hTokens
	}
	if incoming.ReasoningTokens > 0 {
		out.ReasoningTokens = incoming.ReasoningTokens
	}
	if incoming.TotalTokens > 0 {
		out.TotalTokens = incoming.TotalTokens
	}
	if incoming.ToolCalls > 0 {
		out.ToolCalls = incoming.ToolCalls
	}
	out.Estimated = out.Estimated || incoming.Estimated
	if sum := out.InputTokens + out.OutputTokens; sum > out.TotalTokens {
		out.TotalTokens = sum
	}
	return out
}

// MultiplierLimits bounds user-controlled billing multipliers at ingress.
type MultiplierLimits struct {
	MaxTokens  int64
	MaxChoices int
}

const (
	DefaultMaxTokensLimit  int64 = 2_000_000
	DefaultMaxChoicesLimit int   = 128
)

func (l MultiplierLimits) normalized() MultiplierLimits {
	if l.MaxTokens <= 0 {
		l.MaxTokens = DefaultMaxTokensLimit
	}
	if l.MaxChoices <= 0 {
		l.MaxChoices = DefaultMaxChoicesLimit
	}
	return l
}

// ValidationError represents an invalid client request payload or out-of-bounds parameter (HTTP 400).
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string {
	if e.Field == "" {
		return e.Message
	}
	return fmt.Sprintf("invalid %s: %s", e.Field, e.Message)
}

// UpstreamError represents a non-2xx upstream HTTP response or transport failure.
type UpstreamError struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
	Retryable  bool
	Err        error
}

func (e *UpstreamError) Error() string {
	if e.StatusCode > 0 {
		if e.Err != nil {
			return fmt.Sprintf("upstream status %d: %v", e.StatusCode, e.Err)
		}
		return fmt.Sprintf("upstream status %d", e.StatusCode)
	}
	if e.Err != nil {
		return fmt.Sprintf("upstream transport error: %v", e.Err)
	}
	return "upstream error"
}

func (e *UpstreamError) Unwrap() error { return e.Err }

// IsRetryableStatus reports whether an upstream HTTP status code is eligible for
// pre-first-byte failover/retry.
func IsRetryableStatus(status int) bool {
	return status == http.StatusRequestTimeout ||
		status == http.StatusTooManyRequests ||
		status >= http.StatusInternalServerError
}

// ParsedRequest is the validated ingress request envelope passed into relay orchestration.
type ParsedRequest struct {
	Format    Format
	Method    string
	Path      string
	RawQuery  string
	Model     string
	Stream    bool
	MaxTokens int64
	N         int
	RawBody   []byte
	Headers   http.Header
}

// Target describes a resolved upstream channel and credential selected by routing.
type Target struct {
	ChannelID       string
	ChannelName     string
	KeyID           string
	Format          Format
	BaseURL         string
	AuthHeader      string
	AuthValue       string
	UpstreamModel   string
	GroupMultiplier float64
	ProxyEnabled    *bool
	ExtraHeaders    map[string]string
}

// Attempt represents one concrete upstream dispatch attempt within a relay request.
type Attempt struct {
	RequestID     string
	AttemptID     string
	AttemptIndex  int
	IngressFormat Format
	Target        Target
	Request       ParsedRequest
	Translate     bool
}

// ExecutionReport summarizes the outcome, latency, and usage of one upstream attempt.
type ExecutionReport struct {
	AttemptID         string
	ChannelID         string
	KeyID             string
	UpstreamStatus    int
	UpstreamErrorBody []byte
	Usage             Usage
	Model             string
	FinishReason      string
	TimeToFirstToken  time.Duration
	TotalDuration     time.Duration
	Streamed          bool
	PartialStream     bool
	BytesForwarded    int64
}

// DetectFormat inspects the HTTP method and request path to determine the AI protocol family.
// For Gemini paths (/v1beta/models/{model}:generateContent or :streamGenerateContent),
// it also returns the extracted model name.
func DetectFormat(method, reqPath string) (Format, string) {
	if method != http.MethodPost {
		return FormatPassthrough, ""
	}
	clean := strings.TrimSpace(reqPath)
	switch clean {
	case "/v1/chat/completions":
		return FormatOpenAIChat, ""
	case "/v1/responses":
		return FormatOpenAIResponses, ""
	case "/v1/messages":
		return FormatAnthropicMessages, ""
	}
	for _, prefix := range []string{"/v1beta/models/", "/v1/models/"} {
		if rest, ok := strings.CutPrefix(clean, prefix); ok {
			if model, action, found := strings.Cut(rest, ":"); found && model != "" {
				if action == "generateContent" || action == "streamGenerateContent" {
					return FormatGemini, model
				}
			}
		}
	}
	return FormatPassthrough, ""
}

// ParseRequest validates JSON syntax, extracts routing/streaming metadata, and enforces
// multiplier upper bounds so negative or overflowing parameters are rejected with 400.
func ParseRequest(format Format, method, reqPath, rawQuery string, headers http.Header, body []byte, limits MultiplierLimits) (ParsedRequest, error) {
	limits = limits.normalized()
	if format == "" {
		format, _ = DetectFormat(method, reqPath)
	}
	_, pathModel := DetectFormat(method, reqPath)

	parsed := ParsedRequest{
		Format:   format,
		Method:   method,
		Path:     reqPath,
		RawQuery: rawQuery,
		Model:    pathModel,
		N:        1,
		RawBody:  body,
		Headers:  headers.Clone(),
	}
	if !format.Valid() {
		return parsed, nil
	}

	var envelope struct {
		Model               string `json:"model"`
		Stream              *bool  `json:"stream"`
		MaxTokens           *int64 `json:"max_tokens"`
		MaxCompletionTokens *int64 `json:"max_completion_tokens"`
		MaxOutputTokens     *int64 `json:"max_output_tokens"`
		N                   *int64 `json:"n"`
		GenerationConfig    *struct {
			MaxOutputTokens *int64 `json:"maxOutputTokens"`
			CandidateCount  *int64 `json:"candidateCount"`
		} `json:"generationConfig"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return ParsedRequest{}, &ValidationError{Field: "body", Message: "request body must be valid JSON"}
	}

	if strings.TrimSpace(envelope.Model) != "" {
		parsed.Model = strings.TrimSpace(envelope.Model)
	}
	if parsed.Model == "" {
		return ParsedRequest{}, &ValidationError{Field: "model", Message: "model is required"}
	}

	if envelope.Stream != nil {
		parsed.Stream = *envelope.Stream
	}
	if format == FormatGemini {
		if strings.HasSuffix(reqPath, ":streamGenerateContent") {
			parsed.Stream = true
		} else if rawQuery != "" {
			if q, err := url.ParseQuery(rawQuery); err == nil && strings.EqualFold(q.Get("alt"), "sse") {
				parsed.Stream = true
			}
		}
	}

	checkTokens := func(field string, v *int64) error {
		if v == nil {
			return nil
		}
		if *v < 0 || *v > limits.MaxTokens {
			return &ValidationError{
				Field:   field,
				Message: fmt.Sprintf("must be between 0 and %d", limits.MaxTokens),
			}
		}
		if *v > parsed.MaxTokens {
			parsed.MaxTokens = *v
		}
		return nil
	}
	if err := checkTokens("max_tokens", envelope.MaxTokens); err != nil {
		return ParsedRequest{}, err
	}
	if err := checkTokens("max_completion_tokens", envelope.MaxCompletionTokens); err != nil {
		return ParsedRequest{}, err
	}
	if err := checkTokens("max_output_tokens", envelope.MaxOutputTokens); err != nil {
		return ParsedRequest{}, err
	}
	if envelope.GenerationConfig != nil {
		if err := checkTokens("generationConfig.maxOutputTokens", envelope.GenerationConfig.MaxOutputTokens); err != nil {
			return ParsedRequest{}, err
		}
		if envelope.GenerationConfig.CandidateCount != nil {
			c := *envelope.GenerationConfig.CandidateCount
			if c < 1 || c > int64(limits.MaxChoices) {
				return ParsedRequest{}, &ValidationError{
					Field:   "generationConfig.candidateCount",
					Message: fmt.Sprintf("must be between 1 and %d", limits.MaxChoices),
				}
			}
			parsed.N = int(c)
		}
	}
	if envelope.N != nil {
		n := *envelope.N
		if n < 1 || n > int64(limits.MaxChoices) {
			return ParsedRequest{}, &ValidationError{
				Field:   "n",
				Message: fmt.Sprintf("must be between 1 and %d", limits.MaxChoices),
			}
		}
		parsed.N = int(n)
	}
	return parsed, nil
}

// EstimateInputTokens returns a strictly O(1) conservative upper-bound token estimate
// from raw request bytes for pre-flight quota reservation without running a tokenizer.
func EstimateInputTokens(body []byte) int64 {
	n := int64(len(body))
	if n <= 0 {
		return 1
	}
	est := (n + 1) / 2
	if est < 1 {
		return 1
	}
	return est
}

// FormatErrorResponse serializes a gateway error into the client's ingress protocol shape.
func FormatErrorResponse(format Format, status int, errType, message string) (string, []byte) {
	if errType == "" {
		errType = defaultErrorType(status)
	}
	if message == "" {
		message = http.StatusText(status)
	}
	var payload any
	switch format {
	case FormatAnthropicMessages:
		payload = map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    errType,
				"message": message,
			},
		}
	case FormatGemini:
		payload = map[string]any{
			"error": map[string]any{
				"code":    status,
				"message": message,
				"status":  geminiStatusText(status),
			},
		}
	default:
		payload = map[string]any{
			"error": map[string]any{
				"message": message,
				"type":    errType,
				"code":    status,
			},
		}
	}
	data, _ := json.Marshal(payload)
	return "application/json", data
}

func defaultErrorType(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusPaymentRequired:
		return "insufficient_quota"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusServiceUnavailable:
		return "service_unavailable"
	default:
		return "api_error"
	}
}

func geminiStatusText(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "INVALID_ARGUMENT"
	case http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case http.StatusPaymentRequired, http.StatusForbidden:
		return "PERMISSION_DENIED"
	case http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	default:
		return "INTERNAL"
	}
}

// MapFinishReason normalizes finish/stop reasons between protocol families.
func MapFinishReason(from, to Format, reason string) string {
	if reason == "" || from == to {
		return reason
	}
	// First normalize to canonical OpenAI-style reason.
	canonical := strings.ToLower(strings.TrimSpace(reason))
	switch from {
	case FormatAnthropicMessages:
		switch canonical {
		case "end_turn", "stop_sequence":
			canonical = "stop"
		case "max_tokens", "pause_turn":
			canonical = "length"
		case "tool_use":
			canonical = "tool_calls"
		case "refusal":
			canonical = "content_filter"
		}
	case FormatGemini:
		switch strings.ToUpper(strings.TrimSpace(reason)) {
		case "STOP":
			canonical = "stop"
		case "MAX_TOKENS":
			canonical = "length"
		case "SAFETY", "RECITATION", "PROHIBITED_CONTENT", "BLOCKLIST":
			canonical = "content_filter"
		case "MALFORMED_FUNCTION_CALL":
			canonical = "stop"
		}
	case FormatOpenAIResponses:
		switch canonical {
		case "completed":
			canonical = "stop"
		case "incomplete", "max_output_tokens":
			canonical = "length"
		case "content_filter":
			canonical = "content_filter"
		}
	}

	switch to {
	case FormatAnthropicMessages:
		switch canonical {
		case "stop":
			return "end_turn"
		case "length":
			return "max_tokens"
		case "tool_calls":
			return "tool_use"
		case "content_filter":
			return "refusal"
		default:
			return canonical
		}
	case FormatGemini:
		switch canonical {
		case "stop", "tool_calls":
			return "STOP"
		case "length":
			return "MAX_TOKENS"
		case "content_filter":
			return "SAFETY"
		default:
			return "STOP"
		}
	case FormatOpenAIResponses:
		switch canonical {
		case "length":
			return "incomplete"
		default:
			return "completed"
		}
	default:
		return canonical
	}
}

// IsValidationError reports whether err is or wraps *ValidationError.
func IsValidationError(err error) (*ValidationError, bool) {
	var ve *ValidationError
	if errors.As(err, &ve) {
		return ve, true
	}
	return nil, false
}
