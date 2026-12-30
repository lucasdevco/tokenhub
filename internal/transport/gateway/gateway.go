// Package gateway serves the AI API data-plane HTTP/SSE ingress endpoints
// (OpenAI Chat Completions, OpenAI Responses, Anthropic Messages, and Gemini).
// It enforces request body size limits, invokes injected Authenticator and
// RateLimiter narrow interfaces, validates protocol payloads, and delegates
// streaming execution to internal/usecase/relay.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lucasdevco/tokenhub/internal/infra/telemetry"
	"github.com/lucasdevco/tokenhub/internal/protocol"
	"github.com/lucasdevco/tokenhub/internal/usecase/relay"
)

const defaultMaxBodyBytes int64 = 16 << 20

var (
	ErrUnauthorized = errors.New("gateway: unauthorized")
	ErrRateLimited  = errors.New("gateway: rate limit exceeded")
)

// Principal identifies the authenticated caller for a data-plane request.
type Principal struct {
	TenantID string
	UserID   string
	TokenID  string
	Group    string
}

// Authenticator validates caller credentials on data-plane requests.
type Authenticator interface {
	Authenticate(ctx context.Context, r *http.Request) (Principal, error)
}

// NoopAuthenticator allows all requests as a single default local/anonymous tenant.
type NoopAuthenticator struct{}

func (NoopAuthenticator) Authenticate(_ context.Context, _ *http.Request) (Principal, error) {
	return Principal{TenantID: "default", Group: "default"}, nil
}

// RateLimiter enforces per-principal/model RPM or TPM limits at ingress.
type RateLimiter interface {
	Allow(ctx context.Context, p Principal, req protocol.ParsedRequest) (allowed bool, retryAfter time.Duration, err error)
}

// ModelLister optionally lists models accessible to a caller group for GET /v1/models.
type ModelLister interface {
	ListModels(ctx context.Context, group string) []string
}

// Options configures the gateway HTTP handler.
type Options struct {
	MaxBodyBytes     int64
	MultiplierLimits protocol.MultiplierLimits
	Auth             Authenticator
	Limiter          RateLimiter
	Models           ModelLister
	Logger           *slog.Logger
}

// Handler serves data-plane AI API endpoints over net/http.
type Handler struct {
	relay  *relay.UseCase
	opts   Options
	logger *slog.Logger
	mux    *http.ServeMux
}

func New(uc *relay.UseCase, opts Options) (*Handler, error) {
	if uc == nil {
		return nil, errors.New("gateway: relay usecase must not be nil")
	}
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = defaultMaxBodyBytes
	}
	if opts.Auth == nil {
		opts.Auth = NoopAuthenticator{}
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	h := &Handler{
		relay:  uc,
		opts:   opts,
		logger: opts.Logger,
		mux:    http.NewServeMux(),
	}
	h.mux.HandleFunc("GET /v1/models", h.handleModels)
	h.mux.HandleFunc("POST /v1/chat/completions", h.handleInference)
	h.mux.HandleFunc("POST /v1/responses", h.handleInference)
	h.mux.HandleFunc("POST /v1/messages", h.handleInference)
	h.mux.HandleFunc("POST /v1beta/models/", h.handleInference)
	return h, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) handleModels(w http.ResponseWriter, r *http.Request) {
	principal, err := h.opts.Auth.Authenticate(r.Context(), r)
	if err != nil {
		writeProtocolError(w, protocol.FormatOpenAIChat, http.StatusUnauthorized, "authentication_error", "Invalid API key")
		return
	}
	var models []string
	if h.opts.Models != nil {
		models = h.opts.Models.ListModels(r.Context(), principal.Group)
	}
	items := make([]map[string]any, 0, len(models))
	for _, id := range models {
		items = append(items, map[string]any{
			"id":       id,
			"object":   "model",
			"owned_by": "tokenhub",
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"data":   items,
	})
}

func (h *Handler) handleInference(w http.ResponseWriter, r *http.Request) {
	format, _ := protocol.DetectFormat(r.Method, r.URL.Path)
	if !format.Valid() {
		writeProtocolError(w, protocol.FormatOpenAIChat, http.StatusNotFound, "not_found", "Unsupported inference endpoint")
		return
	}

	reqID := strings.TrimSpace(r.Header.Get("X-Request-Id"))
	if reqID == "" {
		reqID = "req_" + uuid.NewString()
	}
	ctx := telemetry.WithRequestID(r.Context(), reqID)
	if traceID, ok := telemetry.ParseTraceParent(r.Header.Get("Traceparent")); ok {
		ctx = telemetry.WithTraceID(ctx, traceID)
	}
	w.Header().Set("X-Request-Id", reqID)

	principal, err := h.opts.Auth.Authenticate(ctx, r)
	if err != nil {
		writeProtocolError(w, format, http.StatusUnauthorized, "authentication_error", "Invalid API key")
		return
	}

	// Enforce strict bounded request body size (Section 3 Hard Constraint #1).
	r.Body = http.MaxBytesReader(w, r.Body, h.opts.MaxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeProtocolError(w, format, http.StatusRequestEntityTooLarge, "request_too_large", "Request body exceeds maximum allowed size")
			return
		}
		writeProtocolError(w, format, http.StatusBadRequest, "invalid_request_error", "Failed to read request body")
		return
	}

	parsed, err := protocol.ParseRequest(format, r.Method, r.URL.Path, r.URL.RawQuery, r.Header, body, h.opts.MultiplierLimits)
	if err != nil {
		if ve, ok := protocol.IsValidationError(err); ok {
			writeProtocolError(w, format, http.StatusBadRequest, "invalid_request_error", ve.Error())
			return
		}
		writeProtocolError(w, format, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	if h.opts.Limiter != nil {
		allowed, retryAfter, limErr := h.opts.Limiter.Allow(ctx, principal, parsed)
		if limErr != nil {
			writeProtocolError(w, format, http.StatusServiceUnavailable, "service_unavailable", "Rate limiter unavailable")
			return
		}
		if !allowed {
			secs := int(math.Ceil(retryAfter.Seconds()))
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeProtocolError(w, format, http.StatusTooManyRequests, "rate_limit_error", "Rate limit exceeded")
			return
		}
	}

	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	sink := &httpStreamSink{w: w, rc: http.NewResponseController(w)}
	execErr := h.relay.Execute(ctx, relay.Input{
		RequestID: reqID,
		TenantID:  principal.TenantID,
		UserID:    principal.UserID,
		TokenID:   principal.TokenID,
		Group:     principal.Group,
		SourceURL: scheme + "://" + r.Host + r.URL.RequestURI(),
		UserAgent: r.UserAgent(),
		Request:   parsed,
	}, sink)
	if execErr != nil && sink.BytesWritten() == 0 && !sink.headerWritten {
		h.writeRelayError(w, format, execErr)
	}
}

func (h *Handler) writeRelayError(w http.ResponseWriter, format protocol.Format, err error) {
	if ve, ok := protocol.IsValidationError(err); ok {
		writeProtocolError(w, format, http.StatusBadRequest, "invalid_request_error", ve.Error())
		return
	}
	switch {
	case errors.Is(err, ErrUnauthorized):
		writeProtocolError(w, format, http.StatusUnauthorized, "authentication_error", "Unauthorized")
	case errors.Is(err, relay.ErrInsufficientQuota):
		writeProtocolError(w, format, http.StatusPaymentRequired, "insufficient_quota", "Insufficient quota or balance")
	case errors.Is(err, relay.ErrForbidden):
		writeProtocolError(w, format, http.StatusForbidden, "permission_error", "Access denied")
	case errors.Is(err, ErrRateLimited):
		writeProtocolError(w, format, http.StatusTooManyRequests, "rate_limit_error", "Rate limit exceeded")
	case errors.Is(err, relay.ErrNoAvailableChannel):
		writeProtocolError(w, format, http.StatusServiceUnavailable, "service_unavailable", "No available upstream channel for requested model")
	default:
		var upErr *protocol.UpstreamError
		if errors.As(err, &upErr) {
			status := upErr.StatusCode
			if status < 400 || status > 599 {
				status = http.StatusBadGateway
			}
			writeProtocolError(w, format, status, "", upErr.Error())
			return
		}
		writeProtocolError(w, format, http.StatusBadGateway, "api_error", "Upstream relay failed")
	}
}

func writeProtocolError(w http.ResponseWriter, format protocol.Format, status int, errType, message string) {
	ct, body := protocol.FormatErrorResponse(format, status, errType, message)
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

type httpStreamSink struct {
	w             http.ResponseWriter
	rc            *http.ResponseController
	headerWritten bool
	bytesWritten  int64
}

func (s *httpStreamSink) WriteHeader(status int, headers map[string]string) error {
	if s.headerWritten {
		return nil
	}
	for k, v := range headers {
		s.w.Header().Set(k, v)
	}
	if strings.Contains(strings.ToLower(s.w.Header().Get("Content-Type")), "text/event-stream") {
		s.w.Header().Set("X-Accel-Buffering", "no")
	}
	s.w.WriteHeader(status)
	s.headerWritten = true
	return nil
}

func (s *httpStreamSink) WriteEvent(ctx context.Context, chunk []byte) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	n, err := s.w.Write(chunk)
	s.bytesWritten += int64(n)
	return err
}

func (s *httpStreamSink) Flush() error {
	if s.rc == nil {
		return nil
	}
	err := s.rc.Flush()
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}

func (s *httpStreamSink) BytesWritten() int64 { return s.bytesWritten }
