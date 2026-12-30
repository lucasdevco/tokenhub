package worker

import (
	"context"
	"log/slog"
	"time"

	"github.com/lucasdevco/tokenhub/internal/infra/cache"
	"github.com/lucasdevco/tokenhub/internal/routing"
)

const (
	TopicRouting = "routing"
	TopicRBAC    = "rbac"
)

// RBACReloader is a narrow interface satisfied by *auth.Service.
type RBACReloader interface {
	ReloadRBAC(ctx context.Context) (int64, error)
}

// BindRBACSnapshotSync subscribes ReloadRBAC to EventBus TopicRBAC and returns a 60s fallback Job.
func BindRBACSnapshotSync(bus *cache.EventBus, reloader RBACReloader, fallbackInterval time.Duration, logger *slog.Logger) (unsubscribe func(), fallbackJob Job) {
	if logger == nil {
		logger = slog.Default()
	}
	if fallbackInterval <= 0 {
		fallbackInterval = 60 * time.Second
	}
	unsub := func() {}
	if bus != nil && reloader != nil {
		unsub = bus.Subscribe(TopicRBAC, func(version int64) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if newVer, err := reloader.ReloadRBAC(ctx); err != nil {
				logger.Warn("rbac snapshot reload failed", "event_version", version, "err", err)
			} else {
				logger.Info("rbac snapshot reloaded", "snapshot_version", newVer)
			}
		})
	}
	job := Job{
		Name:     "auth.rbac_fallback_sync",
		Interval: fallbackInterval,
		Run: func(ctx context.Context) error {
			if reloader == nil {
				return nil
			}
			_, err := reloader.ReloadRBAC(ctx)
			return err
		},
	}
	return unsub, job
}

// BindRoutingSnapshotSync subscribes router.Reload to the in-process EventBus
// and returns a periodic fallback Job (default 60s) so missed notifications self-heal.
func BindRoutingSnapshotSync(bus *cache.EventBus, router *routing.Router, fallbackInterval time.Duration, logger *slog.Logger) (unsubscribe func(), fallbackJob Job) {
	if logger == nil {
		logger = slog.Default()
	}
	if fallbackInterval <= 0 {
		fallbackInterval = 60 * time.Second
	}
	unsub := func() {}
	if bus != nil && router != nil {
		unsub = bus.Subscribe(TopicRouting, func(version int64) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if newVer, err := router.Reload(ctx); err != nil {
				logger.Warn("routing snapshot reload failed", "event_version", version, "err", err)
			} else {
				logger.Info("routing snapshot reloaded", "snapshot_version", newVer)
			}
		})
	}
	job := Job{
		Name:     "routing.snapshot_fallback_sync",
		Interval: fallbackInterval,
		Run: func(ctx context.Context) error {
			if router == nil {
				return nil
			}
			_, err := router.Reload(ctx)
			return err
		},
	}
	return unsub, job
}
