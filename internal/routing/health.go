package routing

import (
	"net/http"
	"sort"
	"sync"
	"time"
)

// CircuitConfig tunes per-key circuit breaking and exponential cooldown backoff.
type CircuitConfig struct {
	FailureThreshold    int
	BaseCooldown        time.Duration
	MaxCooldown         time.Duration
	AuthFailureCooldown time.Duration
}

func (c CircuitConfig) normalized() CircuitConfig {
	if c.FailureThreshold <= 0 {
		c.FailureThreshold = 3
	}
	if c.BaseCooldown <= 0 {
		c.BaseCooldown = 30 * time.Second
	}
	if c.MaxCooldown <= 0 {
		c.MaxCooldown = 5 * time.Minute
	}
	if c.AuthFailureCooldown <= 0 {
		c.AuthFailureCooldown = 5 * time.Minute
	}
	return c
}

// HealthStatus is a point-in-time snapshot of one (channel, key) circuit state.
type HealthStatus struct {
	ChannelID string    `json:"channel_id"`
	KeyID     string    `json:"key_id"`
	Failures  int       `json:"failures"`
	Open      bool      `json:"open"`
	OpenUntil time.Time `json:"open_until,omitempty"`
	LastError string    `json:"last_error,omitempty"`
}

type keyCoord struct {
	channelID string
	keyID     string
}

type circuitEntry struct {
	failures  int
	openUntil time.Time
	lastError string
}

// healthTracker holds ephemeral runtime failure/cooldown state in memory.
// It never writes back to static database configuration tables.
type healthTracker struct {
	cfg     CircuitConfig
	mu      sync.RWMutex
	entries map[keyCoord]*circuitEntry
}

func newHealthTracker(cfg CircuitConfig) *healthTracker {
	return &healthTracker{
		cfg:     cfg.normalized(),
		entries: make(map[keyCoord]*circuitEntry),
	}
}

func (h *healthTracker) IsKeyAvailable(channelID, keyID string, now time.Time) bool {
	h.mu.RLock()
	entry := h.entries[keyCoord{channelID: channelID, keyID: keyID}]
	if entry == nil {
		h.mu.RUnlock()
		return true
	}
	openUntil := entry.openUntil
	h.mu.RUnlock()
	return openUntil.IsZero() || !now.Before(openUntil)
}

func (h *healthTracker) RecordSuccess(channelID, keyID string) {
	h.mu.Lock()
	delete(h.entries, keyCoord{channelID: channelID, keyID: keyID})
	h.mu.Unlock()
}

func (h *healthTracker) RecordFailure(channelID, keyID string, statusCode int, err error, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	coord := keyCoord{channelID: channelID, keyID: keyID}
	entry := h.entries[coord]
	if entry == nil {
		entry = &circuitEntry{}
		h.entries[coord] = entry
	}
	entry.failures++
	if err != nil {
		entry.lastError = err.Error()
	}

	// Upstream 401/403 indicates an invalid/revoked key: immediately cool down this
	// key so healthy sibling keys in the same channel pool take over right away.
	if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
		entry.openUntil = now.Add(h.cfg.AuthFailureCooldown)
		return
	}

	if entry.failures >= h.cfg.FailureThreshold {
		shift := min(entry.failures-h.cfg.FailureThreshold, 10)
		cooldown := h.cfg.BaseCooldown * time.Duration(1<<shift)
		if cooldown > h.cfg.MaxCooldown {
			cooldown = h.cfg.MaxCooldown
		}
		entry.openUntil = now.Add(cooldown)
	}
}

func (h *healthTracker) RecordProbe(channelID, keyID string, healthy bool, err error, now time.Time) {
	if healthy {
		h.RecordSuccess(channelID, keyID)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	coord := keyCoord{channelID: channelID, keyID: keyID}
	entry := h.entries[coord]
	if entry == nil {
		entry = &circuitEntry{}
		h.entries[coord] = entry
	}
	entry.failures++
	if err != nil {
		entry.lastError = err.Error()
	}
	entry.openUntil = now.Add(h.cfg.BaseCooldown)
}

func (h *healthTracker) Snapshot(now time.Time) []HealthStatus {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]HealthStatus, 0, len(h.entries))
	for coord, entry := range h.entries {
		open := !entry.openUntil.IsZero() && now.Before(entry.openUntil)
		out = append(out, HealthStatus{
			ChannelID: coord.channelID,
			KeyID:     coord.keyID,
			Failures:  entry.failures,
			Open:      open,
			OpenUntil: entry.openUntil,
			LastError: entry.lastError,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ChannelID == out[j].ChannelID {
			return out[i].KeyID < out[j].KeyID
		}
		return out[i].ChannelID < out[j].ChannelID
	})
	return out
}

// AffinityConfig bounds the tenant-scoped channel affinity cache.
type AffinityConfig struct {
	TTL        time.Duration
	MaxEntries int
}

func (c AffinityConfig) normalized() AffinityConfig {
	if c.TTL <= 0 {
		c.TTL = 10 * time.Minute
	}
	if c.MaxEntries <= 0 {
		c.MaxEntries = 10_000
	}
	return c
}

type affinityEntry struct {
	channelID string
	expiresAt time.Time
}

// affinityCache binds (tenantID, group, model, affinityKey) -> channelID with strict
// tenant isolation so one tenant's routing affinity never leaks into another.
type affinityCache struct {
	cfg     AffinityConfig
	mu      sync.RWMutex
	entries map[string]affinityEntry
}

func newAffinityCache(cfg AffinityConfig) *affinityCache {
	return &affinityCache{
		cfg:     cfg.normalized(),
		entries: make(map[string]affinityEntry),
	}
}

func affinityCompositeKey(tenantID, group, model, affinityKey string) string {
	return tenantID + "\x00" + group + "\x00" + model + "\x00" + affinityKey
}

func (a *affinityCache) Get(tenantID, group, model, affinityKey string, now time.Time) (string, bool) {
	if affinityKey == "" {
		return "", false
	}
	key := affinityCompositeKey(tenantID, group, model, affinityKey)
	a.mu.RLock()
	entry, ok := a.entries[key]
	a.mu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		return "", false
	}
	return entry.channelID, true
}

func (a *affinityCache) Set(tenantID, group, model, affinityKey, channelID string, now time.Time) {
	if affinityKey == "" || channelID == "" {
		return
	}
	key := affinityCompositeKey(tenantID, group, model, affinityKey)
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.entries) >= a.cfg.MaxEntries {
		// Evict expired entries first; if still full, drop arbitrary entries to stay bounded.
		for k, v := range a.entries {
			if now.After(v.expiresAt) {
				delete(a.entries, k)
			}
		}
		if len(a.entries) >= a.cfg.MaxEntries {
			for k := range a.entries {
				delete(a.entries, k)
				if len(a.entries) < a.cfg.MaxEntries {
					break
				}
			}
		}
	}
	a.entries[key] = affinityEntry{
		channelID: channelID,
		expiresAt: now.Add(a.cfg.TTL),
	}
}
