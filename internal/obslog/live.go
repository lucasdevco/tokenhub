package obslog

import (
	"bytes"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// LiveInit seeds an in-flight request inside LiveHub for optional in-memory live tail.
type LiveInit struct {
	RequestID      string
	ChannelID      string
	ChannelName    string
	Method         string
	Path           string
	SourceURL      string
	UserAgent      string
	Model          string
	RequestHeaders http.Header
	RequestBody    []byte
	StartedAt      time.Time
}

// LiveSnapshot is a read-only summary of an in-flight request in LiveHub.
type LiveSnapshot struct {
	RequestID     string
	ChannelID     string
	ChannelName   string
	Method        string
	Path          string
	SourceURL     string
	UserAgent     string
	Model         string
	StatusCode    int
	StartedAt     time.Time
	RequestBytes  int64
	ResponseBytes int64
}

// LiveHub tracks optional in-memory streaming buffers for active requests and
// broadcasts revision changes for SSE /api/events subscribers.
type LiveHub struct {
	mu       sync.RWMutex
	enabled  bool
	maxBytes int
	revision uint64
	changeCh chan struct{}
	sessions map[string]*LiveSession
}

// NewLiveHub creates a LiveHub. Even when enabled is false (no in-memory stream
// buffering), NotifyChange / SubscribeChanges still drive /api/events updates.
func NewLiveHub(enabled bool, maxBytes int) *LiveHub {
	if maxBytes <= 0 {
		maxBytes = DefaultLocalMaxPayloadBytes
	}
	return &LiveHub{
		enabled:  enabled,
		maxBytes: maxBytes,
		changeCh: make(chan struct{}),
		sessions: make(map[string]*LiveSession),
	}
}

// Configure updates live tail enablement and per-stream buffer cap dynamically.
func (h *LiveHub) Configure(enabled bool, maxBytes int) {
	if maxBytes <= 0 {
		maxBytes = DefaultLocalMaxPayloadBytes
	}
	h.mu.Lock()
	h.enabled = enabled
	h.maxBytes = maxBytes
	h.mu.Unlock()
}

// Enabled reports whether in-memory live tail buffering is currently active.
func (h *LiveHub) Enabled() bool {
	if h == nil {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.enabled
}

// NotifyChange bumps the revision counter and wakes all /api/events subscribers.
func (h *LiveHub) NotifyChange() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.revision++
	close(h.changeCh)
	h.changeCh = make(chan struct{})
	h.mu.Unlock()
}

// SubscribeChanges returns the current revision and a channel closed on the next change.
func (h *LiveHub) SubscribeChanges() (uint64, <-chan struct{}) {
	h.mu.RLock()
	rev := h.revision
	ch := h.changeCh
	h.mu.RUnlock()
	return rev, ch
}

// Begin registers an in-flight request for live tailing when enabled.
// Returns nil when h is nil or live tail is disabled.
func (h *LiveHub) Begin(init LiveInit) *LiveSession {
	if h == nil || strings.TrimSpace(init.RequestID) == "" {
		return nil
	}
	h.mu.Lock()
	if !h.enabled {
		h.mu.Unlock()
		return nil
	}
	maxBytes := h.maxBytes
	started := init.StartedAt
	if started.IsZero() {
		started = time.Now().UTC()
	}
	method := strings.TrimSpace(init.Method)
	if method == "" {
		method = http.MethodPost
	}
	reqPath := strings.TrimSpace(init.Path)
	if reqPath == "" {
		reqPath = "/"
	}
	body := init.RequestBody
	if len(body) > maxBytes {
		body = body[:maxBytes]
	}
	reqWire := formatHTTPWire(method+" "+reqPath+" HTTP/1.1", redactHTTPHeaders(init.RequestHeaders), body)

	sess := &LiveSession{
		hub:         h,
		requestID:   init.RequestID,
		channelID:   init.ChannelID,
		channelName: init.ChannelName,
		method:      method,
		path:        reqPath,
		sourceURL:   init.SourceURL,
		userAgent:   init.UserAgent,
		model:       init.Model,
		startedAt:   started,
		maxBytes:    maxBytes,
		reqWire:     reqWire,
		waitCh:      make(chan struct{}),
	}
	h.sessions[init.RequestID] = sess
	h.revision++
	close(h.changeCh)
	h.changeCh = make(chan struct{})
	h.mu.Unlock()
	return sess
}

// Get looks up an active in-flight LiveSession by request ID.
func (h *LiveHub) Get(requestID string) (*LiveSession, bool) {
	if h == nil {
		return nil, false
	}
	h.mu.RLock()
	sess, ok := h.sessions[requestID]
	h.mu.RUnlock()
	return sess, ok
}

// Active returns snapshots of all currently in-flight sessions, newest first.
func (h *LiveHub) Active() []LiveSnapshot {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	sessions := make([]*LiveSession, 0, len(h.sessions))
	for _, s := range h.sessions {
		sessions = append(sessions, s)
	}
	h.mu.RUnlock()

	out := make([]LiveSnapshot, 0, len(sessions))
	for _, s := range sessions {
		out = append(out, s.Snapshot())
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.After(out[j].StartedAt)
		}
		return out[i].RequestID > out[j].RequestID
	})
	return out
}

// LiveSession holds bounded in-memory request and response wire bytes for one
// active request, supporting zero-polling SSE tail subscribers.
type LiveSession struct {
	hub         *LiveHub
	requestID   string
	channelID   string
	channelName string
	method      string
	path        string
	sourceURL   string
	userAgent   string
	model       string
	startedAt   time.Time
	maxBytes    int
	reqWire     []byte

	mu            sync.RWMutex
	statusCode    int
	headerWritten bool
	respBuf       bytes.Buffer
	finished      bool
	waitCh        chan struct{}
}

func (s *LiveSession) Snapshot() LiveSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return LiveSnapshot{
		RequestID:     s.requestID,
		ChannelID:     s.channelID,
		ChannelName:   s.channelName,
		Method:        s.method,
		Path:          s.path,
		SourceURL:     s.sourceURL,
		UserAgent:     s.userAgent,
		Model:         s.model,
		StatusCode:    s.statusCode,
		StartedAt:     s.startedAt,
		RequestBytes:  int64(len(s.reqWire)),
		ResponseBytes: int64(s.respBuf.Len()),
	}
}

// WriteResponseHeader records the HTTP response status line and redacted headers
// once and wakes any waiting tail readers.
func (s *LiveSession) WriteResponseHeader(status int, headers map[string]string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.finished || s.headerWritten {
		s.mu.Unlock()
		return
	}
	s.statusCode = status
	s.headerWritten = true
	startLine := fmt.Sprintf("HTTP/1.1 %d %s", status, http.StatusText(status))
	wireHeader := formatHTTPWire(startLine, redactMapHeaders(headers), nil)
	_, _ = s.respBuf.Write(wireHeader)
	s.wakeLocked()
	s.mu.Unlock()
}

// WriteResponseChunk appends response bytes up to maxBytes without blocking upstream.
func (s *LiveSession) WriteResponseChunk(chunk []byte) {
	if s == nil || len(chunk) == 0 {
		return
	}
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	if !s.headerWritten {
		s.headerWritten = true
		_, _ = s.respBuf.WriteString("HTTP/1.1 200 OK\r\n\r\n")
	}
	if s.respBuf.Len() < s.maxBytes {
		remain := s.maxBytes - s.respBuf.Len()
		if len(chunk) <= remain {
			_, _ = s.respBuf.Write(chunk)
		} else {
			_, _ = s.respBuf.Write(chunk[:remain])
		}
		s.wakeLocked()
	}
	s.mu.Unlock()
}

// Finish marks the live session complete, wakes all tail subscribers to emit end,
// removes the session from LiveHub, and notifies /api/events.
func (s *LiveSession) Finish() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.finished = true
	s.wakeLocked()
	s.mu.Unlock()

	if s.hub != nil {
		s.hub.mu.Lock()
		delete(s.hub.sessions, s.requestID)
		s.hub.revision++
		close(s.hub.changeCh)
		s.hub.changeCh = make(chan struct{})
		s.hub.mu.Unlock()
	}
}

func (s *LiveSession) wakeLocked() {
	close(s.waitCh)
	s.waitCh = make(chan struct{})
}

// ReadAt reads wire bytes for kind ("req" or "resp") starting at offset.
// When no new bytes are available yet and the stream is still active, waitCh
// is closed as soon as more bytes arrive or Finish is called.
func (s *LiveSession) ReadAt(kind string, offset int64, dst []byte) (n int, size int64, finished bool, waitCh <-chan struct{}) {
	if kind == "req" {
		size = int64(len(s.reqWire))
		if offset >= 0 && offset < size {
			n = copy(dst, s.reqWire[offset:])
		}
		return n, size, true, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	data := s.respBuf.Bytes()
	size = int64(len(data))
	if offset >= 0 && offset < size {
		n = copy(dst, data[offset:])
	}
	return n, size, s.finished, s.waitCh
}

// Bytes returns a copy of all currently buffered wire bytes for kind ("req" or "resp").
func (s *LiveSession) Bytes(kind string) []byte {
	if kind == "req" {
		cp := make([]byte, len(s.reqWire))
		copy(cp, s.reqWire)
		return cp
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	data := s.respBuf.Bytes()
	cp := make([]byte, len(data))
	copy(cp, data)
	return cp
}
