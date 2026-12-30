package provider

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lucasdevco/tokenhub/internal/protocol"
)

type memSink struct {
	headerCalls int
	status      int
	headers     map[string]string
	buf         bytes.Buffer
	flushes     int
}

func (s *memSink) WriteHeader(status int, headers map[string]string) error {
	s.headerCalls++
	s.status = status
	s.headers = headers
	return nil
}

func (s *memSink) WriteEvent(_ context.Context, chunk []byte) error {
	_, err := s.buf.Write(chunk)
	return err
}

func (s *memSink) Flush() error {
	s.flushes++
	return nil
}

func (s *memSink) BytesWritten() int64 { return int64(s.buf.Len()) }

func TestExecuteStreamNon2xxNeverTouchesSink(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusBadGateway, http.StatusBadRequest} {
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":{"message":"upstream failure"}}`)
		}))
		defer backend.Close()

		client, err := NewClient(ClientOptions{})
		if err != nil {
			t.Fatal(err)
		}
		sink := &memSink{}
		report, runErr := client.ExecuteStream(context.Background(), protocol.Attempt{
			RequestID:     "req-1",
			AttemptID:     "att-0",
			IngressFormat: protocol.FormatOpenAIChat,
			Target: protocol.Target{
				ChannelID:  "ch-1",
				Format:     protocol.FormatOpenAIChat,
				BaseURL:    backend.URL,
				AuthHeader: "Authorization",
				AuthValue:  "Bearer sk-test",
			},
			Request: protocol.ParsedRequest{
				Format:  protocol.FormatOpenAIChat,
				Method:  http.MethodPost,
				Path:    "/v1/chat/completions",
				Model:   "gpt-4o",
				RawBody: []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`),
			},
		}, sink)

		if runErr == nil {
			t.Fatalf("status %d: expected error", status)
		}
		if sink.headerCalls != 0 || sink.BytesWritten() != 0 {
			t.Fatalf("status %d: sink was touched on non-2xx (headers=%d bytes=%d)", status, sink.headerCalls, sink.BytesWritten())
		}
		if report.UpstreamStatus != status || !bytes.Contains(report.UpstreamErrorBody, []byte("upstream failure")) {
			t.Fatalf("status %d: missing upstream error report: %+v", status, report)
		}
		var upErr *protocol.UpstreamError
		if !errors.As(runErr, &upErr) {
			t.Fatalf("expected *protocol.UpstreamError, got %T", runErr)
		}
		wantRetryable := status == http.StatusTooManyRequests || status >= 500
		if upErr.Retryable != wantRetryable {
			t.Fatalf("status %d: Retryable=%v, want %v", status, upErr.Retryable, wantRetryable)
		}
	}
}

func TestExecuteStreamFastPathAndModelRewrite(t *testing.T) {
	var seenModel, seenAuth string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"upstream-gpt-4o"`) {
			seenModel = "upstream-gpt-4o"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"model\":\"upstream-gpt-4o\",\"choices\":[{\"delta\":{\"content\":\"Hello\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"model\":\"upstream-gpt-4o\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":3}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer backend.Close()

	client, _ := NewClient(ClientOptions{})
	sink := &memSink{}
	report, err := client.ExecuteStream(context.Background(), protocol.Attempt{
		RequestID:     "req-2",
		AttemptID:     "att-0",
		IngressFormat: protocol.FormatOpenAIChat,
		Target: protocol.Target{
			ChannelID:     "ch-1",
			Format:        protocol.FormatOpenAIChat,
			BaseURL:       backend.URL,
			AuthValue:     "Bearer backend-key",
			UpstreamModel: "upstream-gpt-4o",
		},
		Request: protocol.ParsedRequest{
			Format:  protocol.FormatOpenAIChat,
			Method:  http.MethodPost,
			Path:    "/v1/chat/completions",
			Model:   "gpt-4o",
			Stream:  true,
			Headers: http.Header{"Authorization": {"Bearer client-key"}},
			RawBody: []byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
		},
	}, sink)
	if err != nil {
		t.Fatalf("ExecuteStream failed: %v", err)
	}
	if seenAuth != "Bearer backend-key" || seenModel != "upstream-gpt-4o" {
		t.Fatalf("auth=%q model=%q", seenAuth, seenModel)
	}
	if sink.status != http.StatusOK || !strings.Contains(sink.buf.String(), "Hello") || !report.Streamed {
		t.Fatalf("unexpected sink/report: status=%d body=%q report=%+v", sink.status, sink.buf.String(), report)
	}
	if report.Usage.InputTokens != 8 || report.Usage.OutputTokens != 3 || report.FinishReason != "stop" {
		t.Fatalf("unexpected usage/finish: %+v", report)
	}
}

func TestExecuteStreamTranslatePathAnthropicToOpenAI(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("expected /v1/chat/completions, got %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hi from OpenAI\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":4}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer backend.Close()

	client, _ := NewClient(ClientOptions{})
	sink := &memSink{}
	report, err := client.ExecuteStream(context.Background(), protocol.Attempt{
		RequestID:     "req-3",
		AttemptID:     "att-0",
		IngressFormat: protocol.FormatAnthropicMessages,
		Translate:     true,
		Target: protocol.Target{
			ChannelID:     "ch-oai",
			Format:        protocol.FormatOpenAIChat,
			BaseURL:       backend.URL,
			AuthValue:     "Bearer oai-key",
			UpstreamModel: "gpt-4o",
		},
		Request: protocol.ParsedRequest{
			Format:  protocol.FormatAnthropicMessages,
			Method:  http.MethodPost,
			Path:    "/v1/messages",
			Model:   "claude-sonnet-4",
			Stream:  true,
			RawBody: []byte(`{"model":"claude-sonnet-4","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`),
		},
	}, sink)
	if err != nil {
		t.Fatalf("Translate ExecuteStream failed: %v", err)
	}
	out := sink.buf.String()
	if !strings.Contains(out, "event: message_start") || !strings.Contains(out, "Hi from OpenAI") || !strings.Contains(out, "event: message_stop") {
		t.Fatalf("unexpected translated anthropic SSE: %s", out)
	}
	if report.Usage.InputTokens != 9 || report.Usage.OutputTokens != 4 || report.FinishReason != "end_turn" {
		t.Fatalf("unexpected report: %+v", report)
	}
}

func TestHTTPClientProxyConfigAndEnvironment(t *testing.T) {
	if !(HTTPClientProxyConfig{}).proxyFromEnvironmentEnabled() {
		t.Fatal("expected environment proxy lookup enabled by default")
	}
	disabled := false
	if (HTTPClientProxyConfig{ProxyFromEnvironment: &disabled}).proxyFromEnvironmentEnabled() {
		t.Fatal("expected environment proxy lookup disabled")
	}
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy", "REQUEST_METHOD"} {
		t.Setenv(name, "")
	}
	t.Setenv("ALL_PROXY", "socks5://proxy.example:1080")
	t.Setenv("NO_PROXY", "bypass.example")

	env := ReadHTTPClientProxyEnvironment()
	if env.HTTPProxy != "socks5://proxy.example:1080" || env.HTTPSProxy != "socks5://proxy.example:1080" {
		t.Fatalf("unexpected env proxy: %+v", env)
	}
	req, _ := http.NewRequest(http.MethodGet, "https://bypass.example/resource", nil)
	if u, err := proxyFromEnvironment(req); err != nil || u != nil {
		t.Fatalf("NO_PROXY should bypass proxy: u=%v err=%v", u, err)
	}
	if _, err := ParseHTTPClientProxyURL("ftp://proxy.example:21"); err == nil {
		t.Fatal("expected unsupported proxy scheme to fail")
	}
	if u, err := ParseHTTPClientProxyURL("proxy.example:3128"); err != nil || u.Scheme != "http" {
		t.Fatalf("expected bare host:port to default to http: u=%v err=%v", u, err)
	}
}

func TestPassThroughClientAuthOnlyWhenEnabled(t *testing.T) {
	var seenAuth string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer backend.Close()

	attempt := protocol.Attempt{
		RequestID:     "req-pt",
		AttemptID:     "att-0",
		IngressFormat: protocol.FormatOpenAIChat,
		Target: protocol.Target{
			ChannelID: "ch-1",
			Format:    protocol.FormatPassthrough,
			BaseURL:   backend.URL,
		},
		Request: protocol.ParsedRequest{
			Format:  protocol.FormatOpenAIChat,
			Method:  http.MethodPost,
			Path:    "/v1/chat/completions",
			Model:   "gpt-4o",
			Headers: http.Header{"Authorization": {"Bearer client-own-key"}},
			RawBody: []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`),
		},
	}

	// Default (server mode): strips client Authorization.
	serverClient, _ := NewClient(ClientOptions{})
	if _, err := serverClient.ExecuteStream(context.Background(), attempt, &memSink{}); err != nil {
		t.Fatalf("server client: %v", err)
	}
	if seenAuth != "" {
		t.Fatalf("server client leaked client auth header: %q", seenAuth)
	}

	// Local observer mode (PassThroughClientAuth: true): preserves client Authorization when no backend key configured.
	localClient, _ := NewClient(ClientOptions{PassThroughClientAuth: true})
	if _, err := localClient.ExecuteStream(context.Background(), attempt, &memSink{}); err != nil {
		t.Fatalf("local client: %v", err)
	}
	if seenAuth != "Bearer client-own-key" {
		t.Fatalf("local client did not pass through client auth: %q", seenAuth)
	}
}
