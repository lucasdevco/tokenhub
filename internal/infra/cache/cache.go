// Package cache provides in-process snapshot notification pub/sub and
// sliding-window RPM/TPM rate limiting primitives.
package cache

import (
	"context"
	"sync"
	"time"
)

// EventBus broadcasts snapshot version updates across components in one process.
// EventBus is safe for concurrent use.
type EventBus struct {
	mu     sync.RWMutex
	nextID uint64
	subs   map[string]map[uint64]func(version int64)
}

func NewEventBus() *EventBus {
	return &EventBus{subs: make(map[string]map[uint64]func(version int64))}
}

// Subscribe registers fn for topic and returns an idempotent unsubscribe function.
func (b *EventBus) Subscribe(topic string, fn func(version int64)) func() {
	if fn == nil {
		return func() {}
	}
	b.mu.Lock()
	b.nextID++
	id := b.nextID
	if b.subs[topic] == nil {
		b.subs[topic] = make(map[uint64]func(version int64))
	}
	b.subs[topic][id] = fn
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			if m := b.subs[topic]; m != nil {
				delete(m, id)
				if len(m) == 0 {
					delete(b.subs, topic)
				}
			}
			b.mu.Unlock()
		})
	}
}

// Publish notifies all current subscribers of topic synchronously.
func (b *EventBus) Publish(ctx context.Context, topic string, version int64) {
	if ctx != nil && ctx.Err() != nil {
		return
	}
	b.mu.RLock()
	m := b.subs[topic]
	handlers := make([]func(int64), 0, len(m))
	for _, fn := range m {
		handlers = append(handlers, fn)
	}
	b.mu.RUnlock()
	for _, fn := range handlers {
		fn(version)
	}
}

// RateLimiter enforces per-key request (RPM) or token (TPM) quotas over a rolling window.
type RateLimiter interface {
	Allow(ctx context.Context, key string, limit int, window time.Duration) (allowed bool, retryAfter time.Duration, err error)
	AllowN(ctx context.Context, key string, cost, limit int64, window time.Duration) (allowed bool, retryAfter time.Duration, err error)
}

type weightedEvent struct {
	at   time.Time
	cost int64
}

// MemoryLimiter is an in-process weighted sliding-window RateLimiter safe for concurrent use.
type MemoryLimiter struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string][]weightedEvent
}

func NewMemoryLimiter() *MemoryLimiter {
	return &MemoryLimiter{
		now:     time.Now,
		entries: make(map[string][]weightedEvent),
	}
}

func (l *MemoryLimiter) Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, time.Duration, error) {
	return l.AllowN(ctx, key, 1, int64(limit), window)
}

func (l *MemoryLimiter) AllowN(ctx context.Context, key string, cost, limit int64, window time.Duration) (bool, time.Duration, error) {
	if ctx != nil && ctx.Err() != nil {
		return false, 0, ctx.Err()
	}
	if limit <= 0 || window <= 0 || cost <= 0 {
		return true, 0, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	cutoff := now.Add(-window)
	history := l.entries[key]
	kept := history[:0]
	var used int64
	for _, ev := range history {
		if ev.at.After(cutoff) {
			kept = append(kept, ev)
			used += ev.cost
		}
	}
	if used+cost > limit {
		l.entries[key] = kept
		retryAfter := window
		if len(kept) > 0 {
			retryAfter = kept[0].at.Add(window).Sub(now)
			if retryAfter < 0 {
				retryAfter = 0
			}
		}
		return false, retryAfter, nil
	}
	kept = append(kept, weightedEvent{at: now, cost: cost})
	l.entries[key] = kept
	return true, 0, nil
}
