package cache

import (
	"context"
	"testing"
	"time"
)

func TestEventBusPubSub(t *testing.T) {
	bus := NewEventBus()
	var got []int64
	unsub := bus.Subscribe("pricing", func(v int64) { got = append(got, v) })
	bus.Publish(context.Background(), "pricing", 1)
	bus.Publish(context.Background(), "routing", 99)
	unsub()
	bus.Publish(context.Background(), "pricing", 2)

	if len(got) != 1 || got[0] != 1 {
		t.Fatalf("expected [1], got %v", got)
	}
}

func TestMemoryLimiterSlidingWindow(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	limiter := NewMemoryLimiter()
	limiter.now = func() time.Time { return now }

	ctx := context.Background()
	for i := range 2 {
		ok, retry, err := limiter.Allow(ctx, "tok-1", 2, time.Minute)
		if err != nil || !ok || retry != 0 {
			t.Fatalf("call %d expected allowed, got ok=%v retry=%v err=%v", i, ok, retry, err)
		}
	}
	ok, retry, err := limiter.Allow(ctx, "tok-1", 2, time.Minute)
	if err != nil || ok || retry != time.Minute {
		t.Fatalf("expected denied with 1m retry, got ok=%v retry=%v err=%v", ok, retry, err)
	}

	now = now.Add(time.Minute + time.Second)
	ok, _, err = limiter.Allow(ctx, "tok-1", 2, time.Minute)
	if err != nil || !ok {
		t.Fatalf("expected allowed after window expiry, got ok=%v err=%v", ok, err)
	}

	// Weighted AllowN for TPM rate limiting.
	ok, _, err = limiter.AllowN(ctx, "tpm-1", 600, 1000, time.Minute)
	if err != nil || !ok {
		t.Fatalf("expected 600/1000 allowed, got ok=%v err=%v", ok, err)
	}
	ok, retry, err = limiter.AllowN(ctx, "tpm-1", 500, 1000, time.Minute)
	if err != nil || ok || retry != time.Minute {
		t.Fatalf("expected 600+500 > 1000 denied, got ok=%v retry=%v err=%v", ok, retry, err)
	}
}
