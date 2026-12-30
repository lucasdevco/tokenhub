package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/lucasdevco/tokenhub/internal/protocol"
	"github.com/lucasdevco/tokenhub/internal/usecase/relay"
	"golang.org/x/net/http/httpguts"
)

const localMaxAIBodyBytes = 64 << 20

// LocalPassthroughRecord carries a completed non-AI passthrough request/response
// captured by LocalHandler for observability persistence.
type LocalPassthroughRecord struct {
	RequestID       string
	ProviderID      string
	ProviderName    string
	Method          string
	Path            string
	SourceURL       string
	UserAgent       string
	StatusCode      int
	Duration        time.Duration
	ErrorMessage    string
	RequestHeaders  http.Header
	RequestBody     []byte
	ResponseHeaders map[string]string
	ResponseBody    []byte
	StartedAt       time.Time
	CompletedAt     time.Time
}

// LocalObserver is the narrow consumer-side observability hook for local passthrough
// traffic (e.g. GET /v1/models or arbitrary non-AI HTTP endpoints).
type LocalObserver interface {
	MaxPayloadBytes() int
	StartLive(ctx context.Context, in relay.LiveStartInput) relay.LiveStream
	RecordPassthrough(ctx context.Context, rec LocalPassthroughRecord)
}

// LocalTarget defines the immutable active upstream target for local observer mode.
type LocalTarget struct {
	ProviderID       string
	ProviderName     string
	BaseURL          *url.URL
	AuthHeader       string
	BackendAuthValue string
	ClientAuthValue  string
	HasAuthConfig    bool
	Relay            *relay.UseCase
	Transport        http.RoundTripper
	Observer         LocalObserver
}

type compiledLocalTarget struct {
	LocalTarget
	passthrough *httputil.ReverseProxy
}

// LocalHandler serves the local observer data-plane HTTP listener:
// structured AI POST requests flow through internal/usecase/relay (reusing
// httpStreamSink), while WebSocket upgrades, HTTP trailers, and arbitrary
// non-AI endpoints fall through to a shared-transport ReverseProxy with bounded observation.
type LocalHandler struct {
	active atomic.Pointer[compiledLocalTarget]
}

func NewLocalHandler() *LocalHandler { return &LocalHandler{} }

// SetTarget atomically swaps the active upstream target without interrupting in-flight requests.
func (h *LocalHandler) SetTarget(target *LocalTarget) {
	if target == nil || target.BaseURL == nil {
		h.active.Store(nil)
		return
	}
	cp := *target
	if cp.Transport == nil {
		cp.Transport = http.DefaultTransport
	}
	h.active.Store(&compiledLocalTarget{
		LocalTarget: cp,
		passthrough: newLocalPassthroughProxy(cp),
	})
}

func (h *LocalHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	target := h.active.Load()
	if target == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"type":"provider_not_selected","message":"No provider selected. Select a provider in TokenHub settings."}}`)
		return
	}
	if target.ClientAuthValue != "" && r.Header.Get(target.AuthHeader) != target.ClientAuthValue {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	isUpgrade := r.Header.Get("Upgrade") != "" && httpguts.HeaderValuesContainsToken(r.Header["Connection"], "upgrade")
	format, _ := protocol.DetectFormat(r.Method, r.URL.Path)
	if target.Relay != nil && format != protocol.FormatPassthrough && !isUpgrade && r.Header.Get("Trailer") == "" {
		rawBody, err := io.ReadAll(io.LimitReader(r.Body, localMaxAIBodyBytes+1))
		if err == nil && int64(len(rawBody)) <= localMaxAIBodyBytes {
			parsed, parseErr := protocol.ParseRequest(format, r.Method, r.URL.Path, r.URL.RawQuery, r.Header, rawBody, protocol.MultiplierLimits{})
			if parseErr == nil {
				h.serveViaRelay(w, r, target, parsed)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(rawBody))
		} else if err == nil {
			r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(rawBody), r.Body))
		}
	}

	if target.Observer != nil {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		maxBytes := target.Observer.MaxPayloadBytes()
		if maxBytes <= 0 {
			maxBytes = 10 << 20
		}
		pt := &passthroughSession{
			observer:     target.Observer,
			requestID:    "req_" + uuid.NewString(),
			providerID:   target.ProviderID,
			providerName: target.ProviderName,
			method:       r.Method,
			path:         r.URL.RequestURI(),
			sourceURL:    scheme + "://" + r.Host + r.URL.RequestURI(),
			userAgent:    r.UserAgent(),
			reqHeaders:   r.Header.Clone(),
			maxBytes:     maxBytes,
			startedAt:    time.Now(),
		}
		defer func() {
			if recovered := recover(); recovered != nil {
				pt.finish(r.Context(), 0, fmt.Sprintf("proxy interrupted: %v", recovered))
				panic(recovered)
			}
			pt.finish(r.Context(), pt.statusCode, "")
		}()
		r = r.WithContext(context.WithValue(r.Context(), localPassthroughKey{}, pt))
	}
	target.passthrough.ServeHTTP(w, r)
}

func (h *LocalHandler) serveViaRelay(w http.ResponseWriter, r *http.Request, target *compiledLocalTarget, parsed protocol.ParsedRequest) {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	sink := &httpStreamSink{w: w, rc: http.NewResponseController(w)}
	err := target.Relay.Execute(r.Context(), relay.Input{
		TenantID:  "local",
		Group:     "default",
		SourceURL: scheme + "://" + r.Host + r.URL.RequestURI(),
		UserAgent: r.UserAgent(),
		Request:   parsed,
	}, sink)
	if err == nil || sink.BytesWritten() > 0 || sink.headerWritten {
		return
	}
	var upErr *protocol.UpstreamError
	if errors.As(err, &upErr) && upErr.StatusCode > 0 {
		for k, vals := range upErr.Headers {
			if strings.EqualFold(k, "Content-Length") || strings.EqualFold(k, "Transfer-Encoding") {
				continue
			}
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(upErr.StatusCode)
		_, _ = w.Write(upErr.Body)
		return
	}
	http.Error(w, fmt.Sprintf("proxy request failed: %v", err), http.StatusBadGateway)
}

func newLocalPassthroughProxy(target LocalTarget) *httputil.ReverseProxy {
	baseURL := target.BaseURL
	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(baseURL)
			r.Out.URL.Path = strings.TrimRight(baseURL.Path, "/") + r.In.URL.Path
			r.Out.URL.RawPath = strings.TrimRight(baseURL.EscapedPath(), "/") + r.In.URL.EscapedPath()
			r.Out.URL.RawQuery = r.In.URL.RawQuery
			if target.HasAuthConfig {
				if target.BackendAuthValue == "" {
					r.Out.Header.Del(target.AuthHeader)
				} else {
					r.Out.Header.Set(target.AuthHeader, target.BackendAuthValue)
				}
			}
		},
		Transport:  localCaptureRoundTripper{rt: target.Transport},
		BufferPool: localCopyBuffers{},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			message := fmt.Sprintf("proxy request failed: %v", err)
			http.Error(w, message, http.StatusBadGateway)
			if pt, _ := r.Context().Value(localPassthroughKey{}).(*passthroughSession); pt != nil {
				pt.finish(r.Context(), http.StatusBadGateway, message)
			}
		},
	}
}

type localPassthroughKey struct{}

type passthroughSession struct {
	observer     LocalObserver
	requestID    string
	providerID   string
	providerName string
	method       string
	path         string
	sourceURL    string
	userAgent    string
	reqHeaders   http.Header
	maxBytes     int
	startedAt    time.Time

	mu          sync.Mutex
	reqBuf      bytes.Buffer
	respHeaders map[string]string
	respBuf     bytes.Buffer
	statusCode  int
	live        relay.LiveStream
	done        bool
}

func (p *passthroughSession) captureRequestBody(chunk []byte) {
	p.mu.Lock()
	if p.reqBuf.Len() < p.maxBytes {
		remain := p.maxBytes - p.reqBuf.Len()
		if len(chunk) <= remain {
			_, _ = p.reqBuf.Write(chunk)
		} else {
			_, _ = p.reqBuf.Write(chunk[:remain])
		}
	}
	p.mu.Unlock()
}

func (p *passthroughSession) startLive(ctx context.Context) {
	p.mu.Lock()
	if p.live != nil {
		p.mu.Unlock()
		return
	}
	reqBytes := append([]byte(nil), p.reqBuf.Bytes()...)
	p.mu.Unlock()

	live := p.observer.StartLive(ctx, relay.LiveStartInput{
		RequestID:      p.requestID,
		ChannelID:      p.providerID,
		ChannelName:    p.providerName,
		Method:         p.method,
		Path:           p.path,
		SourceURL:      p.sourceURL,
		UserAgent:      p.userAgent,
		RequestHeaders: p.reqHeaders,
		RequestBody:    reqBytes,
		StartedAt:      p.startedAt,
	})
	p.mu.Lock()
	if p.done {
		p.mu.Unlock()
		if live != nil {
			live.Finish()
		}
		return
	}
	p.live = live
	p.mu.Unlock()
}

func (p *passthroughSession) captureResponseHeader(status int, h http.Header) {
	headers := make(map[string]string, len(h))
	for k, vals := range h {
		if len(vals) > 0 {
			headers[k] = strings.Join(vals, ", ")
		}
	}
	p.mu.Lock()
	p.statusCode = status
	p.respHeaders = headers
	live := p.live
	p.mu.Unlock()
	if live != nil {
		live.WriteResponseHeader(status, headers)
	}
}

func (p *passthroughSession) captureResponseBody(chunk []byte) {
	p.mu.Lock()
	if p.respBuf.Len() < p.maxBytes {
		remain := p.maxBytes - p.respBuf.Len()
		if len(chunk) <= remain {
			_, _ = p.respBuf.Write(chunk)
		} else {
			_, _ = p.respBuf.Write(chunk[:remain])
		}
	}
	live := p.live
	p.mu.Unlock()
	if live != nil {
		live.WriteResponseChunk(chunk)
	}
}

func (p *passthroughSession) finish(ctx context.Context, status int, errMsg string) {
	p.mu.Lock()
	if p.done {
		p.mu.Unlock()
		return
	}
	p.done = true
	if status == 0 {
		status = p.statusCode
	}
	if status == 0 && errMsg != "" {
		status = http.StatusBadGateway
	}
	reqBody := append([]byte(nil), p.reqBuf.Bytes()...)
	respBody := append([]byte(nil), p.respBuf.Bytes()...)
	respHeaders := p.respHeaders
	live := p.live
	p.mu.Unlock()

	completed := time.Now()
	obsCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	p.observer.RecordPassthrough(obsCtx, LocalPassthroughRecord{
		RequestID:       p.requestID,
		ProviderID:      p.providerID,
		ProviderName:    p.providerName,
		Method:          p.method,
		Path:            p.path,
		SourceURL:       p.sourceURL,
		UserAgent:       p.userAgent,
		StatusCode:      status,
		Duration:        completed.Sub(p.startedAt),
		ErrorMessage:    errMsg,
		RequestHeaders:  p.reqHeaders,
		RequestBody:     reqBody,
		ResponseHeaders: respHeaders,
		ResponseBody:    respBody,
		StartedAt:       p.startedAt,
		CompletedAt:     completed,
	})
	if live != nil {
		live.Finish()
	}
}

type localCaptureRoundTripper struct {
	rt http.RoundTripper
}

func (t localCaptureRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	pt, _ := r.Context().Value(localPassthroughKey{}).(*passthroughSession)
	if pt != nil {
		if r.Body != nil && r.Body != http.NoBody {
			r = r.Clone(r.Context())
			r.Body = &teeReadCloser{
				rc:      r.Body,
				onChunk: pt.captureRequestBody,
			}
		}
		pt.startLive(r.Context())
	}
	resp, err := t.rt.RoundTrip(r)
	if err == nil && pt != nil {
		pt.captureResponseHeader(resp.StatusCode, resp.Header)
		if resp.Body != nil {
			orig := resp.Body
			resp.Body = &teeReadCloser{
				rc:      orig,
				onChunk: pt.captureResponseBody,
				onClose: func() {
					pt.finish(r.Context(), resp.StatusCode, "")
				},
			}
		}
	}
	return resp, err
}

type teeReadCloser struct {
	rc      io.ReadCloser
	onChunk func([]byte)
	onClose func()
	once    sync.Once
}

func (t *teeReadCloser) Read(p []byte) (int, error) {
	n, err := t.rc.Read(p)
	if n > 0 && t.onChunk != nil {
		t.onChunk(p[:n])
	}
	return n, err
}

func (t *teeReadCloser) Close() error {
	err := t.rc.Close()
	if t.onClose != nil {
		t.once.Do(t.onClose)
	}
	return err
}

var localCopyBufferPool = sync.Pool{New: func() any { return make([]byte, 32<<10) }}

type localCopyBuffers struct{}

func (localCopyBuffers) Get() []byte  { return localCopyBufferPool.Get().([]byte) }
func (localCopyBuffers) Put(p []byte) { localCopyBufferPool.Put(p) }
