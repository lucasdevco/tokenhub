package telemetry

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

var defaultDurationBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

type histData struct {
	buckets []uint64
	count   uint64
	sum     float64
}

// Metrics is a lightweight, zero-dependency Prometheus text-format registry
// strictly limited to low-cardinality labels (protocol, model, status_class, outcome).
type Metrics struct {
	mu              sync.RWMutex
	requests        map[string]uint64 // key: protocol|model|status_class
	retries         map[string]uint64 // key: protocol|outcome
	staleRecoveries map[string]uint64 // key: outcome
	reqDuration     map[string]*histData
	ttft            map[string]*histData
	openCircuits    atomic.Int64
}

func NewMetrics() *Metrics {
	return &Metrics{
		requests:        make(map[string]uint64),
		retries:         make(map[string]uint64),
		staleRecoveries: make(map[string]uint64),
		reqDuration:     make(map[string]*histData),
		ttft:            make(map[string]*histData),
	}
}

// StatusClass converts an HTTP status code into a low-cardinality class ("2xx", "4xx", "5xx", "other").
func StatusClass(code int) string {
	switch {
	case code >= 200 && code < 300:
		return "2xx"
	case code >= 400 && code < 500:
		return "4xx"
	case code >= 500 && code < 600:
		return "5xx"
	default:
		return "other"
	}
}

func (m *Metrics) ObserveGatewayRequest(protocol, model string, statusCode int, durationSec float64) {
	if m == nil {
		return
	}
	proto := sanitizeLabel(protocol, "unknown")
	mod := sanitizeLabel(model, "unknown")
	cls := StatusClass(statusCode)
	key := proto + "\x00" + mod + "\x00" + cls

	m.mu.Lock()
	m.requests[key]++
	observeHist(m.reqDuration, proto, durationSec)
	m.mu.Unlock()
}

func (m *Metrics) ObserveTTFT(protocol string, ttftSec float64) {
	if m == nil || ttftSec < 0 {
		return
	}
	proto := sanitizeLabel(protocol, "unknown")
	m.mu.Lock()
	observeHist(m.ttft, proto, ttftSec)
	m.mu.Unlock()
}

func (m *Metrics) IncRetry(protocol, outcome string) {
	if m == nil {
		return
	}
	key := sanitizeLabel(protocol, "unknown") + "\x00" + sanitizeLabel(outcome, "unknown")
	m.mu.Lock()
	m.retries[key]++
	m.mu.Unlock()
}

func (m *Metrics) AddStaleRecoveries(outcome string, delta int) {
	if m == nil || delta <= 0 {
		return
	}
	key := sanitizeLabel(outcome, "unknown")
	m.mu.Lock()
	m.staleRecoveries[key] += uint64(delta)
	m.mu.Unlock()
}

func (m *Metrics) SetOpenCircuits(n int64) {
	if m == nil {
		return
	}
	m.openCircuits.Store(n)
}

func observeHist(store map[string]*histData, key string, v float64) {
	h, ok := store[key]
	if !ok {
		h = &histData{buckets: make([]uint64, len(defaultDurationBuckets))}
		store[key] = h
	}
	for i, bound := range defaultDurationBuckets {
		if v <= bound {
			h.buckets[i]++
		}
	}
	h.count++
	h.sum += v
}

// Handler returns an http.Handler serving Prometheus text exposition (version 0.0.4).
func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(m.Render()))
	})
}

// Render formats all registered metrics deterministically in Prometheus text format.
func (m *Metrics) Render() string {
	var b strings.Builder
	m.mu.RLock()
	defer m.mu.RUnlock()

	b.WriteString("# HELP tokenhub_gateway_requests_total Total gateway API requests.\n")
	b.WriteString("# TYPE tokenhub_gateway_requests_total counter\n")
	for _, k := range sortedKeys(m.requests) {
		parts := strings.Split(k, "\x00")
		fmt.Fprintf(&b, "tokenhub_gateway_requests_total{protocol=%q,model=%q,status_class=%q} %d\n",
			parts[0], parts[1], parts[2], m.requests[k])
	}

	writeHistogram(&b, "tokenhub_gateway_request_duration_seconds", "Gateway request duration in seconds.", m.reqDuration)
	writeHistogram(&b, "tokenhub_gateway_ttft_seconds", "Gateway time to first token in seconds.", m.ttft)

	b.WriteString("# HELP tokenhub_gateway_retries_total Total gateway upstream retry attempts.\n")
	b.WriteString("# TYPE tokenhub_gateway_retries_total counter\n")
	for _, k := range sortedKeys(m.retries) {
		parts := strings.Split(k, "\x00")
		fmt.Fprintf(&b, "tokenhub_gateway_retries_total{protocol=%q,outcome=%q} %d\n",
			parts[0], parts[1], m.retries[k])
	}

	b.WriteString("# HELP tokenhub_billing_stale_recoveries_total Total stale billing reservations recovered.\n")
	b.WriteString("# TYPE tokenhub_billing_stale_recoveries_total counter\n")
	for _, k := range sortedKeys(m.staleRecoveries) {
		fmt.Fprintf(&b, "tokenhub_billing_stale_recoveries_total{outcome=%q} %d\n", k, m.staleRecoveries[k])
	}

	b.WriteString("# HELP tokenhub_routing_open_circuits Current number of open upstream circuits.\n")
	b.WriteString("# TYPE tokenhub_routing_open_circuits gauge\n")
	fmt.Fprintf(&b, "tokenhub_routing_open_circuits %d\n", m.openCircuits.Load())
	return b.String()
}

func writeHistogram(b *strings.Builder, name, help string, store map[string]*histData) {
	fmt.Fprintf(b, "# HELP %s %s\n", name, help)
	fmt.Fprintf(b, "# TYPE %s histogram\n", name)
	keys := make([]string, 0, len(store))
	for k := range store {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, proto := range keys {
		h := store[proto]
		for i, bound := range defaultDurationBuckets {
			fmt.Fprintf(b, "%s_bucket{protocol=%q,le=\"%g\"} %d\n", name, proto, bound, h.buckets[i])
		}
		fmt.Fprintf(b, "%s_bucket{protocol=%q,le=\"+Inf\"} %d\n", name, proto, h.count)
		fmt.Fprintf(b, "%s_sum{protocol=%q} %g\n", name, proto, h.sum)
		fmt.Fprintf(b, "%s_count{protocol=%q} %d\n", name, proto, h.count)
	}
}

func sortedKeys(m map[string]uint64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sanitizeLabel(v, fallback string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return fallback
	}
	if len(v) > 64 {
		v = v[:64]
	}
	return v
}
