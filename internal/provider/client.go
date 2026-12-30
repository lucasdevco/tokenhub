// Package provider implements the upstream HTTP/SSE StreamRunner for AI providers.
// Hard contract: only 2xx upstream responses may write headers or chunks to StreamSink;
// transport failures and non-2xx responses never touch StreamSink and instead return
// a bounded UpstreamErrorBody in ExecutionReport so relay can safely fail over.
package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/lucasdevco/tokenhub/internal/protocol"
)

const (
	defaultMaxIdleConns        = 256
	defaultMaxIdleConnsPerHost = 64
	maxErrorBodyBytes          = 64 << 10
	maxTranslateJSONBytes      = 16 << 20
)

var hopByHopHeaders = map[string]bool{
	"connection":          true,
	"keep-alive":          true,
	"proxy-authenticate":  true,
	"proxy-authorization": true,
	"te":                  true,
	"trailer":             true,
	"transfer-encoding":   true,
	"upgrade":             true,
	"host":                true,
	"content-length":      true,
}

var copyBufPool = sync.Pool{New: func() any { return make([]byte, 32<<10) }}

// ClientOptions configures the upstream HTTP client pools.
type ClientOptions struct {
	ProxyURL              string
	HTTPClientProxy       *HTTPClientProxyConfig
	ResponseHeaderTimeout time.Duration
	Transport             http.RoundTripper // optional override for tests
	// PassThroughClientAuth preserves client auth headers when no target AuthValue
	// is configured (intended strictly for local observer mode; server mode leaves false).
	PassThroughClientAuth bool
}

// Client executes upstream AI provider HTTP/SSE attempts.
// Client is safe for concurrent use by multiple goroutines.
type Client struct {
	proxied               http.RoundTripper
	direct                *http.Transport
	passThroughClientAuth bool
}

func NewClient(opts ClientOptions) (*Client, error) {
	direct := newTransport(nil, opts.ResponseHeaderTimeout)
	var proxied http.RoundTripper = direct
	if opts.Transport != nil {
		proxied = opts.Transport
	} else if opts.HTTPClientProxy != nil {
		proxyFn, err := opts.HTTPClientProxy.proxyFunc()
		if err != nil {
			return nil, err
		}
		if proxyFn != nil {
			proxied = newTransport(proxyFn, opts.ResponseHeaderTimeout)
		}
	} else if strings.TrimSpace(opts.ProxyURL) != "" {
		u, err := ParseHTTPClientProxyURL(opts.ProxyURL)
		if err != nil {
			return nil, fmt.Errorf("provider: %w", err)
		}
		proxied = newTransport(http.ProxyURL(u), opts.ResponseHeaderTimeout)
	}
	return &Client{
		proxied:               proxied,
		direct:                direct,
		passThroughClientAuth: opts.PassThroughClientAuth,
	}, nil
}

// Transport returns the shared proxied or direct RoundTripper for the given per-provider toggle.
func (c *Client) Transport(proxyEnabled *bool) http.RoundTripper {
	if proxyEnabled != nil && !*proxyEnabled {
		return c.direct
	}
	return c.proxied
}

func newTransport(proxyFn func(*http.Request) (*url.URL, error), headerTimeout time.Duration) *http.Transport {
	var t *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		t = base.Clone()
	} else {
		t = &http.Transport{}
	}
	t.Proxy = proxyFn
	t.DisableCompression = true
	t.MaxIdleConns = defaultMaxIdleConns
	t.MaxIdleConnsPerHost = defaultMaxIdleConnsPerHost
	if headerTimeout > 0 {
		t.ResponseHeaderTimeout = headerTimeout
	}
	return t
}

func (c *Client) CloseIdleConnections() {
	if c.direct != nil {
		c.direct.CloseIdleConnections()
	}
	if closer, ok := c.proxied.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// ExecuteStream dispatches one attempt to the upstream provider.
// It strictly honors the non-2xx sink isolation contract: sink.WriteHeader and
// sink.WriteEvent are never called unless upstream responds with 2xx.
func (c *Client) ExecuteStream(ctx context.Context, attempt protocol.Attempt, sink protocol.StreamSink) (protocol.ExecutionReport, error) {
	started := time.Now()
	report := protocol.ExecutionReport{
		AttemptID: attempt.AttemptID,
		ChannelID: attempt.Target.ChannelID,
		KeyID:     attempt.Target.KeyID,
		Model:     attempt.Request.Model,
	}

	outReq, err := buildUpstreamRequest(ctx, attempt, c.passThroughClientAuth)
	if err != nil {
		report.TotalDuration = time.Since(started)
		return report, err
	}

	rt := c.Transport(attempt.Target.ProxyEnabled)

	resp, err := rt.RoundTrip(outReq)
	if err != nil {
		report.TotalDuration = time.Since(started)
		retryable := !errors.Is(err, context.Canceled)
		return report, &protocol.UpstreamError{Retryable: retryable, Err: err}
	}
	defer resp.Body.Close()

	report.UpstreamStatus = resp.StatusCode
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		report.UpstreamErrorBody = errBody
		report.TotalDuration = time.Since(started)
		return report, &protocol.UpstreamError{
			StatusCode: resp.StatusCode,
			Headers:    resp.Header.Clone(),
			Body:       errBody,
			Retryable:  protocol.IsRetryableStatus(resp.StatusCode),
		}
	}

	contentType := resp.Header.Get("Content-Type")
	isSSE := strings.Contains(strings.ToLower(contentType), "text/event-stream")
	report.Streamed = isSSE

	if !attempt.Translate {
		return executeFastPath(ctx, attempt, resp, sink, isSSE, started, report)
	}
	return executeTranslatePath(ctx, attempt, resp, sink, isSSE, started, report)
}

func buildUpstreamRequest(ctx context.Context, attempt protocol.Attempt, passThroughClientAuth bool) (*http.Request, error) {
	base, err := url.Parse(strings.TrimSpace(attempt.Target.BaseURL))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, fmt.Errorf("provider: invalid base_url %q", attempt.Target.BaseURL)
	}

	method := attempt.Request.Method
	if method == "" {
		method = http.MethodPost
	}
	reqPath := attempt.Request.Path
	rawQuery := attempt.Request.RawQuery
	body := attempt.Request.RawBody
	contentType := ""
	if attempt.Request.Headers != nil {
		contentType = attempt.Request.Headers.Get("Content-Type")
	}

	targetModel := attempt.Target.UpstreamModel
	if targetModel == "" {
		targetModel = attempt.Request.Model
	}

	if attempt.Translate {
		conv, err := protocol.ConvertRequest(attempt.IngressFormat, attempt.Target.Format, attempt.Request, targetModel)
		if err != nil {
			return nil, err
		}
		method = conv.Method
		reqPath = conv.Path
		rawQuery = conv.RawQuery
		body = conv.Body
		contentType = conv.ContentType
	} else if targetModel != "" && targetModel != attempt.Request.Model {
		if attempt.Target.Format == protocol.FormatGemini {
			reqPath = strings.Replace(reqPath, "/models/"+attempt.Request.Model+":", "/models/"+url.PathEscape(targetModel)+":", 1)
		} else {
			if rewritten, ok := rewriteTopLevelModel(body, targetModel); ok {
				body = rewritten
			}
		}
	}

	targetURL := *base
	targetURL.Path = strings.TrimRight(base.Path, "/") + reqPath
	targetURL.RawQuery = rawQuery

	outReq, err := http.NewRequestWithContext(ctx, method, targetURL.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, vals := range attempt.Request.Headers {
		if hopByHopHeaders[strings.ToLower(k)] {
			continue
		}
		lk := strings.ToLower(k)
		if !passThroughClientAuth {
			// Server mode: never leak client authorization headers to upstream.
			if lk == "authorization" || lk == "x-api-key" || lk == "x-goog-api-key" {
				continue
			}
		} else if attempt.Target.AuthValue == "" && attempt.Target.AuthHeader != "" && strings.EqualFold(k, attempt.Target.AuthHeader) {
			// Local client_key-only mode: strip the configured auth header before forwarding.
			continue
		}
		for _, v := range vals {
			outReq.Header.Add(k, v)
		}
	}
	if contentType != "" {
		outReq.Header.Set("Content-Type", contentType)
	} else if len(body) > 0 {
		outReq.Header.Set("Content-Type", "application/json")
	}
	for k, v := range attempt.Target.ExtraHeaders {
		outReq.Header.Set(k, v)
	}
	if attempt.Target.Format == protocol.FormatAnthropicMessages && outReq.Header.Get("anthropic-version") == "" {
		outReq.Header.Set("anthropic-version", "2023-06-01")
	}
	if attempt.Target.AuthValue != "" {
		header := strings.TrimSpace(attempt.Target.AuthHeader)
		if header == "" {
			header = defaultAuthHeader(attempt.Target.Format)
		}
		outReq.Header.Set(header, attempt.Target.AuthValue)
	}
	return outReq, nil
}

func defaultAuthHeader(f protocol.Format) string {
	switch f {
	case protocol.FormatAnthropicMessages:
		return "x-api-key"
	case protocol.FormatGemini:
		return "x-goog-api-key"
	default:
		return "Authorization"
	}
}

func rewriteTopLevelModel(body []byte, model string) ([]byte, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil || obj == nil {
		return nil, false
	}
	encodedModel, err := json.Marshal(model)
	if err != nil {
		return nil, false
	}
	obj["model"] = encodedModel
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return out, true
}

func filterResponseHeaders(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for k, vals := range h {
		if hopByHopHeaders[strings.ToLower(k)] || len(vals) == 0 {
			continue
		}
		out[k] = vals[0]
	}
	return out
}

func executeFastPath(
	ctx context.Context,
	attempt protocol.Attempt,
	resp *http.Response,
	sink protocol.StreamSink,
	isSSE bool,
	started time.Time,
	report protocol.ExecutionReport,
) (protocol.ExecutionReport, error) {
	if err := sink.WriteHeader(resp.StatusCode, filterResponseHeaders(resp.Header)); err != nil {
		report.TotalDuration = time.Since(started)
		return report, err
	}

	obs := protocol.NewStreamObserver(attempt.Target.Format, started, isSSE)
	buf := copyBufPool.Get().([]byte)
	defer copyBufPool.Put(buf)

	var streamErr error
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			obs.Feed(chunk, time.Now())
			if writeErr := sink.WriteEvent(ctx, chunk); writeErr != nil {
				streamErr = writeErr
				break
			}
			report.BytesForwarded += int64(n)
			if isSSE {
				if flushErr := sink.Flush(); flushErr != nil {
					streamErr = flushErr
					break
				}
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				streamErr = readErr
			}
			break
		}
	}
	_ = sink.Flush()

	observed := obs.Finish()
	report.Usage = observed.Usage
	if observed.Model != "" {
		report.Model = observed.Model
	}
	report.FinishReason = observed.FinishReason
	report.TimeToFirstToken = observed.TTFT
	report.TotalDuration = time.Since(started)
	if streamErr != nil && report.BytesForwarded > 0 {
		report.PartialStream = true
	}
	return report, streamErr
}

func executeTranslatePath(
	ctx context.Context,
	attempt protocol.Attempt,
	resp *http.Response,
	sink protocol.StreamSink,
	isSSE bool,
	started time.Time,
	report protocol.ExecutionReport,
) (protocol.ExecutionReport, error) {
	if !isSSE {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTranslateJSONBytes+1))
		if err != nil {
			report.TotalDuration = time.Since(started)
			return report, err
		}
		if len(raw) > maxTranslateJSONBytes {
			report.TotalDuration = time.Since(started)
			return report, fmt.Errorf("provider: upstream response exceeds %d bytes", maxTranslateJSONBytes)
		}
		converted, err := protocol.ConvertResponse(attempt.Target.Format, attempt.IngressFormat, raw, attempt.RequestID, attempt.Request.Model)
		if err != nil {
			report.TotalDuration = time.Since(started)
			return report, err
		}
		if err := sink.WriteHeader(http.StatusOK, map[string]string{"Content-Type": converted.ContentType}); err != nil {
			report.TotalDuration = time.Since(started)
			return report, err
		}
		if err := sink.WriteEvent(ctx, converted.Body); err != nil {
			report.TotalDuration = time.Since(started)
			return report, err
		}
		_ = sink.Flush()
		report.BytesForwarded = int64(len(converted.Body))
		report.Usage = converted.Usage
		report.FinishReason = converted.FinishReason
		report.TotalDuration = time.Since(started)
		return report, nil
	}

	if err := sink.WriteHeader(http.StatusOK, map[string]string{
		"Content-Type":      "text/event-stream",
		"Cache-Control":     "no-cache",
		"X-Accel-Buffering": "no",
	}); err != nil {
		report.TotalDuration = time.Since(started)
		return report, err
	}

	converter := protocol.NewStreamConverter(attempt.Target.Format, attempt.IngressFormat, attempt.RequestID, attempt.Request.Model)
	buf := copyBufPool.Get().([]byte)
	defer copyBufPool.Put(buf)

	var firstByteAt time.Time
	var streamErr error
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			frames, convErr := converter.FeedChunk(buf[:n])
			if convErr != nil {
				streamErr = convErr
				break
			}
			for _, frame := range frames {
				if firstByteAt.IsZero() {
					firstByteAt = time.Now()
				}
				if writeErr := sink.WriteEvent(ctx, frame); writeErr != nil {
					streamErr = writeErr
					break
				}
				report.BytesForwarded += int64(len(frame))
			}
			if streamErr != nil {
				break
			}
			if len(frames) > 0 {
				if flushErr := sink.Flush(); flushErr != nil {
					streamErr = flushErr
					break
				}
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				streamErr = readErr
			}
			break
		}
	}

	finalFrames, usage, finish := converter.Finalize()
	if streamErr == nil {
		for _, frame := range finalFrames {
			if writeErr := sink.WriteEvent(ctx, frame); writeErr != nil {
				streamErr = writeErr
				break
			}
			report.BytesForwarded += int64(len(frame))
		}
		_ = sink.Flush()
	}

	report.Usage = usage
	report.FinishReason = finish
	if !firstByteAt.IsZero() {
		report.TimeToFirstToken = firstByteAt.Sub(started)
	}
	report.TotalDuration = time.Since(started)
	if streamErr != nil && report.BytesForwarded > 0 {
		report.PartialStream = true
	}
	return report, streamErr
}
