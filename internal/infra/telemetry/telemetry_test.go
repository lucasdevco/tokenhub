package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestContextCorrelationAndTraceParent(t *testing.T) {
	ctx := WithRequestID(context.Background(), "req_123")
	ctx = WithTraceID(ctx, "4bf92f3577b34da6a3ce929d0e0e4736")
	if got := RequestID(ctx); got != "req_123" {
		t.Fatalf("got request_id %q", got)
	}
	if got := TraceID(ctx); got != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("got trace_id %q", got)
	}

	traceID, ok := ParseTraceParent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if !ok || traceID != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("unexpected traceparent parse result: ok=%v traceID=%q", ok, traceID)
	}
	for _, bad := range []string{
		"",
		"invalid",
		"ff-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"00-00000000000000000000000000000000-00f067aa0ba902b7-01",
		"00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01",
	} {
		if _, ok := ParseTraceParent(bad); ok {
			t.Fatalf("expected %q to fail ParseTraceParent", bad)
		}
	}
}

func TestMetricsPrometheusExposition(t *testing.T) {
	m := NewMetrics()
	m.ObserveGatewayRequest("openai_chat", "gpt-4o", 200, 0.42)
	m.ObserveTTFT("openai_chat", 0.12)
	m.IncRetry("openai_chat", "success")
	m.AddStaleRecoveries("released", 2)
	m.SetOpenCircuits(1)

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	m.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{
		`tokenhub_gateway_requests_total{protocol="openai_chat",model="gpt-4o",status_class="2xx"} 1`,
		`tokenhub_gateway_request_duration_seconds_count{protocol="openai_chat"} 1`,
		`tokenhub_gateway_ttft_seconds_count{protocol="openai_chat"} 1`,
		`tokenhub_gateway_retries_total{protocol="openai_chat",outcome="success"} 1`,
		`tokenhub_billing_stale_recoveries_total{outcome="released"} 2`,
		`tokenhub_routing_open_circuits 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing metric line %q in:\n%s", want, body)
		}
	}
}

func TestHTTPMiddlewareTraceParentPropagation(t *testing.T) {
	var gotReqID, gotTraceID string
	h := HTTPMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReqID = RequestID(r.Context())
		gotTraceID = TraceID(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	// 1. Incoming valid W3C traceparent and X-Request-Id are preserved.
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("X-Request-Id", "req-custom-1")
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if gotReqID != "req-custom-1" || gotTraceID != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("unexpected propagated ids: req=%q trace=%q", gotReqID, gotTraceID)
	}
	if rr.Header().Get("X-Request-Id") != "req-custom-1" {
		t.Fatalf("missing echoed X-Request-Id")
	}

	// 2. Missing headers generate valid X-Request-Id and W3C traceparent.
	req2 := httptest.NewRequest(http.MethodGet, "/test", nil)
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, req2)
	if gotReqID == "" || len(gotTraceID) != 32 {
		t.Fatalf("expected generated ids, got req=%q trace=%q", gotReqID, gotTraceID)
	}
	if _, ok := ParseTraceParent(rr2.Header().Get("traceparent")); !ok {
		t.Fatalf("generated invalid traceparent: %q", rr2.Header().Get("traceparent"))
	}
}
