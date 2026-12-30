package cache_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lucasdevco/tokenhub/internal/infra/cache"
	"github.com/lucasdevco/tokenhub/internal/infra/db/postgres"
	"github.com/lucasdevco/tokenhub/internal/infra/db/sqlite"
)

func TestDBLimiterSQLiteWindowAndConcurrency(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "ratelimit.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = store.Close() }()

	now := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
	limiter, err := cache.NewDBLimiter(store, cache.DBLimiterOptions{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("new db limiter: %v", err)
	}

	// RPM: 2 allowed, 3rd denied with 1m retry.
	for i := range 2 {
		ok, retry, err := limiter.Allow(ctx, "rpm:t1", 2, time.Minute)
		if err != nil || !ok || retry != 0 {
			t.Fatalf("call %d expected allowed, got ok=%v retry=%v err=%v", i, ok, retry, err)
		}
	}
	ok, retry, err := limiter.Allow(ctx, "rpm:t1", 2, time.Minute)
	if err != nil || ok || retry <= 0 || retry > time.Minute {
		t.Fatalf("expected denied with retry<=1m, got ok=%v retry=%v err=%v", ok, retry, err)
	}

	// Weighted TPM: 600 allowed, +500 denied, +400 allowed.
	if ok, _, err := limiter.AllowN(ctx, "tpm:t1", 600, 1000, time.Minute); err != nil || !ok {
		t.Fatalf("expected 600/1000 allowed: ok=%v err=%v", ok, err)
	}
	if ok, _, err := limiter.AllowN(ctx, "tpm:t1", 500, 1000, time.Minute); err != nil || ok {
		t.Fatalf("expected 600+500>1000 denied: ok=%v err=%v", ok, err)
	}
	if ok, _, err := limiter.AllowN(ctx, "tpm:t1", 400, 1000, time.Minute); err != nil || !ok {
		t.Fatalf("expected 600+400<=1000 allowed: ok=%v err=%v", ok, err)
	}

	// Advance past window -> PruneExpired clears both buckets and new window allows again.
	now = now.Add(time.Minute + time.Second)
	pruned, err := limiter.PruneExpired(ctx)
	if err != nil || pruned != 2 {
		t.Fatalf("expected 2 pruned buckets, got %d err=%v", pruned, err)
	}

	// Concurrency check: 8 goroutines racing for limit=3 -> strictly 3 allowed.
	var allowedCount atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, _, err := limiter.Allow(ctx, "conc:t1", 3, time.Minute)
			if err != nil {
				t.Errorf("concurrent Allow error: %v", err)
				return
			}
			if ok {
				allowedCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if allowedCount.Load() != 3 {
		t.Fatalf("expected strictly 3 concurrent approvals, got %d", allowedCount.Load())
	}
}

func TestDBLimiterPostgresOptional(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TOKENHUB_TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("TOKENHUB_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	store, err := postgres.Open(ctx, dsn, postgres.Options{})
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	defer func() { _ = store.Close() }()

	limiter, err := cache.NewDBLimiter(store, cache.DBLimiterOptions{})
	if err != nil {
		t.Fatalf("new pg db limiter: %v", err)
	}
	key := "pg-test:" + uuid.NewString()
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, _, err := limiter.Allow(ctx, key, 2, time.Minute)
			if err != nil {
				t.Errorf("pg Allow error: %v", err)
				return
			}
			if ok {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if allowed.Load() != 2 {
		t.Fatalf("expected strictly 2 concurrent approvals on PG, got %d", allowed.Load())
	}
}
