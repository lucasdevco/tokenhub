package cache

import (
	"context"
	"database/sql"
	"errors"
	"time"

	pgstore "github.com/lucasdevco/tokenhub/internal/infra/cache/internal/store/postgres"
	sqlitestore "github.com/lucasdevco/tokenhub/internal/infra/cache/internal/store/sqlite"
	"github.com/lucasdevco/tokenhub/internal/infra/db"
)

// DBLimiterOptions configures the Core DB backed RateLimiter.
type DBLimiterOptions struct {
	Now func() time.Time
}

// DBLimiter implements RateLimiter backed by Core DB (SQLite or PostgreSQL).
// In PostgreSQL multi-node deployments, SELECT ... FOR UPDATE serializes concurrent
// quota checks per bucket key without requiring Redis.
type DBLimiter struct {
	store *db.Store
	sq    *sqlitestore.Queries
	pg    *pgstore.Queries
	now   func() time.Time
}

func NewDBLimiter(store *db.Store, opts DBLimiterOptions) (*DBLimiter, error) {
	if store == nil {
		return nil, errors.New("cache: db store must not be nil")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &DBLimiter{
		store: store,
		sq:    sqlitestore.New(store.DB()),
		pg:    pgstore.New(store.DB()),
		now:   nowFn,
	}, nil
}

func (l *DBLimiter) Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, time.Duration, error) {
	return l.AllowN(ctx, key, 1, int64(limit), window)
}

func (l *DBLimiter) AllowN(ctx context.Context, key string, cost, limit int64, window time.Duration) (bool, time.Duration, error) {
	if ctx != nil && ctx.Err() != nil {
		return false, 0, ctx.Err()
	}
	if limit <= 0 || window <= 0 || cost <= 0 {
		return true, 0, nil
	}

	nowMs := l.now().UTC().UnixMilli()
	windowMs := window.Milliseconds()
	if windowMs <= 0 {
		windowMs = 1
	}

	var allowed bool
	var retryAfter time.Duration

	err := l.store.InTx(ctx, func(tx db.Tx) error {
		windowEnd, usedUnits, found, err := l.getBucketTx(ctx, tx, key)
		if err != nil {
			return err
		}

		if !found || windowEnd <= nowMs {
			if cost > limit {
				allowed = false
				retryAfter = window
				return nil
			}
			if err := l.upsertBucketTx(ctx, tx, key, nowMs+windowMs, cost); err != nil {
				return err
			}
			allowed = true
			return nil
		}

		if usedUnits+cost > limit {
			allowed = false
			rem := windowEnd - nowMs
			if rem < 0 {
				rem = 0
			}
			retryAfter = time.Duration(rem) * time.Millisecond
			return nil
		}

		if err := l.addUsageTx(ctx, tx, key, cost); err != nil {
			return err
		}
		allowed = true
		return nil
	})
	if err != nil {
		return false, 0, err
	}
	return allowed, retryAfter, nil
}

// PruneExpired deletes rate-limit buckets whose window has already elapsed.
func (l *DBLimiter) PruneExpired(ctx context.Context) (int64, error) {
	nowMs := l.now().UTC().UnixMilli()
	if l.store.Dialect() == db.DialectPostgres {
		return l.pg.DeleteExpiredRateLimitBuckets(ctx, nowMs)
	}
	return l.sq.DeleteExpiredRateLimitBuckets(ctx, nowMs)
}

func (l *DBLimiter) getBucketTx(ctx context.Context, tx db.Tx, key string) (windowEnd, usedUnits int64, found bool, err error) {
	if tx.Dialect() == db.DialectPostgres {
		row, err := l.pg.WithTx(tx.SQLTx()).GetRateLimitBucket(ctx, key)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, false, nil
		}
		if err != nil {
			return 0, 0, false, err
		}
		return row.WindowEnd, row.UsedUnits, true, nil
	}
	row, err := l.sq.WithTx(tx.SQLTx()).GetRateLimitBucket(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, err
	}
	return row.WindowEnd, row.UsedUnits, true, nil
}

func (l *DBLimiter) upsertBucketTx(ctx context.Context, tx db.Tx, key string, windowEnd, usedUnits int64) error {
	if tx.Dialect() == db.DialectPostgres {
		return l.pg.WithTx(tx.SQLTx()).UpsertRateLimitBucket(ctx, pgstore.UpsertRateLimitBucketParams{
			BucketKey: key, WindowEnd: windowEnd, UsedUnits: usedUnits,
		})
	}
	return l.sq.WithTx(tx.SQLTx()).UpsertRateLimitBucket(ctx, sqlitestore.UpsertRateLimitBucketParams{
		BucketKey: key, WindowEnd: windowEnd, UsedUnits: usedUnits,
	})
}

func (l *DBLimiter) addUsageTx(ctx context.Context, tx db.Tx, key string, delta int64) error {
	if tx.Dialect() == db.DialectPostgres {
		return l.pg.WithTx(tx.SQLTx()).AddRateLimitUsage(ctx, pgstore.AddRateLimitUsageParams{
			UsedUnits: delta, BucketKey: key,
		})
	}
	return l.sq.WithTx(tx.SQLTx()).AddRateLimitUsage(ctx, sqlitestore.AddRateLimitUsageParams{
		UsedUnits: delta, BucketKey: key,
	})
}
