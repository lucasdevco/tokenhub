package gateway_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"github.com/lucasdevco/tokenhub/internal/protocol"
	"github.com/lucasdevco/tokenhub/internal/provider"
	"github.com/lucasdevco/tokenhub/internal/transport/gateway"
	"github.com/lucasdevco/tokenhub/internal/usecase/relay"
)

type staticTestRouter struct {
	targets []protocol.Target
	models  []string
}

func (r *staticTestRouter) Precheck(_ context.Context, q relay.RouteQuery) (relay.RoutePlan, error) {
	if len(r.targets) == 0 || q.Model == "unknown-model" {
		return relay.RoutePlan{}, relay.ErrNoAvailableChannel
	}
	return relay.RoutePlan{MaxAttempts: len(r.targets), MaxGroupMultiplier: 1}, nil
}

func (r *staticTestRouter) Select(_ context.Context, q relay.SelectQuery) (protocol.Target, error) {
	if q.AttemptIndex >= len(r.targets) {
		return protocol.Target{}, relay.ErrNoAvailableChannel
	}
	return r.targets[q.AttemptIndex], nil
}

func (r *staticTestRouter) RecordOutcome(protocol.Target, protocol.ExecutionReport, error) {}

func (r *staticTestRouter) ListModels(_ context.Context, _ string) []string { return r.models }

type bearerAuth struct{ token string }

func (a bearerAuth) Authenticate(_ context.Context, r *http.Request) (gateway.Principal, error) {
	if r.Header.Get("Authorization") != "Bearer "+a.token && r.Header.Get("x-api-key") != a.token {
		return gateway.Principal{}, gateway.ErrUnauthorized
	}
	return gateway.Principal{TenantID: "t1", Group: "default"}, nil
}

type denyLimiter struct{}

func (denyLimiter) Allow(context.Context, gateway.Principal, protocol.ParsedRequest) (bool, time.Duration, error) {
	return false, 3 * time.Second, nil
}

func TestGatewayGuardsBodyLimitAuthRateLimitAndValidation(t *testing.T) {
	client, _ := provider.NewClient(provider.ClientOptions{})
	router := &staticTestRouter{targets: []protocol.Target{{ChannelID: "c1", Format: protocol.FormatOpenAIChat, BaseURL: "http://127.0.0.1:1"}}}
	uc, _ := relay.New(router, client, relay.NoopBiller{}, nil)

	h, err := gateway.New(uc, gateway.Options{
		MaxBodyBytes: 64,
		Auth:         bearerAuth{token: "valid-key"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 401 unauthorized (Anthropic format).
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4"}`)))
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), `"type":"error"`) {
		t.Fatalf("expected anthropic 401 error, got %d %s", w.Code, w.Body.String())
	}

	// 413 body too large.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"`+strings.Repeat("x", 100)+`"}]}`))
	req.Header.Set("Authorization", "Bearer valid-key")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d %s", w.Code, w.Body.String())
	}

	// 400 multiplier out of bounds.
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","max_tokens":-5}`))
	req.Header.Set("Authorization", "Bearer valid-key")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d %s", w.Code, w.Body.String())
	}

	// 429 rate limited.
	hLimited, _ := gateway.New(uc, gateway.Options{Auth: bearerAuth{token: "valid-key"}, Limiter: denyLimiter{}})
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
	req.Header.Set("Authorization", "Bearer valid-key")
	w = httptest.NewRecorder()
	hLimited.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "3" {
		t.Fatalf("expected 429 Retry-After: 3, got %d headers=%v", w.Code, w.Header())
	}
}

func TestGatewayFastPathTranslatePathAnd429Failover(t *testing.T) {
	var primaryHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"try backup"}}`)
	}))
	defer primary.Close()

	backupOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected upstream path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"translated ok\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":6,\"completion_tokens\":2}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer backupOpenAI.Close()

	router := &staticTestRouter{
		models: []string{"claude-sonnet-4", "gpt-4o"},
		targets: []protocol.Target{
			{ChannelID: "primary", ChannelName: "primary", Format: protocol.FormatOpenAIChat, BaseURL: primary.URL, AuthValue: "Bearer k1"},
			{ChannelID: "backup", ChannelName: "backup", Format: protocol.FormatOpenAIChat, BaseURL: backupOpenAI.URL, AuthValue: "Bearer k2", UpstreamModel: "gpt-4o"},
		},
	}
	client, _ := provider.NewClient(provider.ClientOptions{})
	uc, _ := relay.New(router, client, relay.NoopBiller{}, nil)
	h, _ := gateway.New(uc, gateway.Options{Models: router})

	// GET /v1/models
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte("claude-sonnet-4")) {
		t.Fatalf("GET /v1/models failed: %d %s", w.Code, w.Body.String())
	}

	// Anthropic Messages client -> fails over from primary 429 to backup OpenAI Chat SSE with live translation!
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"ping"}]}`))
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 after failover, got %d %s", w.Code, w.Body.String())
	}
	if primaryHits.Load() != 1 {
		t.Fatalf("expected primary to be tried once, got %d", primaryHits.Load())
	}
	body := w.Body.String()
	if !strings.Contains(body, "event: message_start") || !strings.Contains(body, "translated ok") || !strings.Contains(body, "event: message_stop") {
		t.Fatalf("unexpected translated SSE response: %s", body)
	}

	// Unknown model returns 503 in Gemini format when called on Gemini endpoint.
	req = httptest.NewRequest(http.MethodPost, "/v1beta/models/unknown-model:generateContent", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d %s", w.Code, w.Body.String())
	}
	var gemErr map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &gemErr); err != nil || gemErr["error"] == nil {
		t.Fatalf("expected Gemini error JSON, got %s", w.Body.String())
	}
}

func TestLocalHandlerSelectionAuthAndPassthrough(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Backend-Auth", r.Header.Get("Authorization"))
		_, _ = w.Write([]byte("ok:" + r.URL.Path))
	}))
	defer backend.Close()
	parsedURL, _ := url.Parse(backend.URL)

	h := gateway.NewLocalHandler()

	// 1. No active target -> 503 provider_not_selected.
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "provider_not_selected") {
		t.Fatalf("expected 503 provider_not_selected, got %d %s", rr.Code, rr.Body.String())
	}

	// 2. Active target with client & backend auth -> 401 on wrong key, 200 with rewritten backend key on valid key.
	h.SetTarget(&gateway.LocalTarget{
		ProviderID:       "p1",
		BaseURL:          parsedURL,
		HasAuthConfig:    true,
		AuthHeader:       "Authorization",
		ClientAuthValue:  "Bearer client-secret",
		BackendAuthValue: "Bearer backend-secret",
		Transport:        backend.Client().Transport,
	})

	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without client key, got %d", rr.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer client-secret")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Body.String() != "ok:/v1/models" || rr.Header().Get("X-Backend-Auth") != "Bearer backend-secret" {
		t.Fatalf("unexpected passthrough response: code=%d body=%q auth=%q", rr.Code, rr.Body.String(), rr.Header().Get("X-Backend-Auth"))
	}
}

type recordingLocalObserver struct {
	mu      sync.Mutex
	records []gateway.LocalPassthroughRecord
}

func (o *recordingLocalObserver) MaxPayloadBytes() int { return 1 << 20 }

func (o *recordingLocalObserver) StartLive(context.Context, relay.LiveStartInput) relay.LiveStream {
	return nil
}

func (o *recordingLocalObserver) RecordPassthrough(_ context.Context, rec gateway.LocalPassthroughRecord) {
	o.mu.Lock()
	o.records = append(o.records, rec)
	o.mu.Unlock()
}

func TestLocalHandlerPassthroughDecompressesCompressedResponses(t *testing.T) {
	const plainJSON = `{"object":"list","data":[{"id":"gpt-4o"}]}`
	const wantAcceptEncoding = "gzip, br, zstd"

	for _, enc := range []string{"gzip", "br", "zstd"} {
		t.Run(enc, func(t *testing.T) {
			var buf bytes.Buffer
			switch enc {
			case "gzip":
				w := gzip.NewWriter(&buf)
				_, _ = io.WriteString(w, plainJSON)
				_ = w.Close()
			case "br":
				w := brotli.NewWriter(&buf)
				_, _ = io.WriteString(w, plainJSON)
				_ = w.Close()
			case "zstd":
				w, err := zstd.NewWriter(&buf)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.WriteString(w, plainJSON)
				_ = w.Close()
			}
			compressed := buf.Bytes()

			var seenAcceptEncoding string
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seenAcceptEncoding = r.Header.Get("Accept-Encoding")
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", enc)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(compressed)
			}))
			defer backend.Close()
			parsedURL, _ := url.Parse(backend.URL)

			obs := &recordingLocalObserver{}
			client, err := provider.NewClient(provider.ClientOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer client.CloseIdleConnections()

			h := gateway.NewLocalHandler()
			h.SetTarget(&gateway.LocalTarget{
				ProviderID:   "p1",
				ProviderName: "test-provider",
				BaseURL:      parsedURL,
				Transport:    client.Transport(nil),
				Observer:     obs,
			})

			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			req.Header.Set("Accept-Encoding", wantAcceptEncoding)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)

			if seenAcceptEncoding != wantAcceptEncoding {
				t.Fatalf("upstream Accept-Encoding=%q, want %q", seenAcceptEncoding, wantAcceptEncoding)
			}
			if rr.Code != http.StatusOK {
				t.Fatalf("status=%d, want 200", rr.Code)
			}
			if ce := rr.Header().Get("Content-Encoding"); ce != "" {
				t.Fatalf("downstream response still has Content-Encoding=%q", ce)
			}
			if rr.Body.String() != plainJSON {
				t.Fatalf("downstream body=%q, want %q", rr.Body.String(), plainJSON)
			}

			obs.mu.Lock()
			defer obs.mu.Unlock()
			if len(obs.records) != 1 {
				t.Fatalf("expected 1 recorded passthrough, got %d", len(obs.records))
			}
			rec := obs.records[0]
			if string(rec.ResponseBody) != plainJSON {
				t.Fatalf("recorded body=%q, want %q", string(rec.ResponseBody), plainJSON)
			}
			if ce := rec.ResponseHeaders["Content-Encoding"]; ce != "" {
				t.Fatalf("recorded headers still have Content-Encoding=%q", ce)
			}
		})
	}
}
