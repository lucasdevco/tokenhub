// Package telemetry provides Prometheus metrics and W3C trace / request-ID
// correlation primitives shared across local and server binaries.
package telemetry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
)

type requestIDKey struct{}
type traceIDKey struct{}

// WithRequestID attaches a request correlation ID to ctx.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestID retrieves the request correlation ID from ctx.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// WithTraceID attaches a W3C trace ID to ctx.
func WithTraceID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, traceIDKey{}, id)
}

// TraceID retrieves the trace ID from ctx.
func TraceID(ctx context.Context) string {
	id, _ := ctx.Value(traceIDKey{}).(string)
	return id
}

// ParseTraceParent extracts the 32-hex-char trace ID from a W3C traceparent header.
func ParseTraceParent(header string) (string, bool) {
	parts := strings.Split(strings.TrimSpace(header), "-")
	if len(parts) != 4 {
		return "", false
	}
	version, traceID, spanID, flags := parts[0], parts[1], parts[2], parts[3]
	if len(version) != 2 || len(traceID) != 32 || len(spanID) != 16 || len(flags) != 2 {
		return "", false
	}
	if !isLowerHex(version) || !isLowerHex(traceID) || !isLowerHex(spanID) || !isLowerHex(flags) {
		return "", false
	}
	if strings.Trim(traceID, "0") == "" || strings.Trim(spanID, "0") == "" || version == "ff" {
		return "", false
	}
	return traceID, true
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// HTTPMiddleware extracts or generates X-Request-Id and W3C traceparent headers,
// injects request_id and trace_id into r.Context(), and echoes them on the response.
func HTTPMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := strings.TrimSpace(r.Header.Get("X-Request-Id"))
		if reqID == "" {
			reqID = "req_" + randomHex(12)
		}
		traceParent := strings.TrimSpace(r.Header.Get("traceparent"))
		traceID, ok := ParseTraceParent(traceParent)
		if !ok {
			traceID = randomHex(16)
			spanID := randomHex(8)
			traceParent = "00-" + traceID + "-" + spanID + "-01"
		}
		w.Header().Set("X-Request-Id", reqID)
		w.Header().Set("traceparent", traceParent)

		ctx := WithRequestID(r.Context(), reqID)
		ctx = WithTraceID(ctx, traceID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func randomHex(numBytes int) string {
	b := make([]byte, numBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
