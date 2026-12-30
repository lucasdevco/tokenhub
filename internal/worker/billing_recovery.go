package worker

import (
	"context"
	"log/slog"
	"time"

	"github.com/lucasdevco/tokenhub/internal/billing"
	"github.com/lucasdevco/tokenhub/internal/infra/cache"
)

const TopicPricing = "pricing"

// RecoveryOptions configures dead-instance stale billing reservation recovery.
type RecoveryOptions struct {
	Interval         time.Duration
	HeartbeatTimeout time.Duration
	OnReport         func(billing.RecoveryReport)
	Logger           *slog.Logger
}

// NewReservationRecoveryJob periodically reclaims reservations owned by dead
// instances (stale heartbeat) or past their hard_deadline_at.
func NewReservationRecoveryJob(svc *billing.Service, opts RecoveryOptions) Job {
	if opts.Interval <= 0 {
		opts.Interval = 15 * time.Second
	}
	if opts.HeartbeatTimeout <= 0 {
		opts.HeartbeatTimeout = 30 * time.Second
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return Job{
		Name:     "billing.reservation_recovery",
		Interval: opts.Interval,
		Run: func(ctx context.Context) error {
			if svc == nil {
				return nil
			}
			rep, err := svc.RecoverStaleReservations(ctx, opts.HeartbeatTimeout)
			if err != nil {
				return err
			}
			if rep.Settled > 0 || rep.Released > 0 || rep.Failed > 0 {
				if opts.OnReport != nil {
					opts.OnReport(rep)
				}
				logger.Info("recovered stale billing reservations",
					"settled", rep.Settled,
					"released", rep.Released,
					"failed", rep.Failed,
				)
			}
			return nil
		},
	}
}

// BindPricingSnapshotSync subscribes billing.ReloadPricing to EventBus TopicPricing
// and returns a 60s fallback Job.
func BindPricingSnapshotSync(bus *cache.EventBus, svc *billing.Service, fallbackInterval time.Duration, logger *slog.Logger) (unsubscribe func(), fallbackJob Job) {
	if logger == nil {
		logger = slog.Default()
	}
	if fallbackInterval <= 0 {
		fallbackInterval = 60 * time.Second
	}
	unsub := func() {}
	if bus != nil && svc != nil {
		unsub = bus.Subscribe(TopicPricing, func(version int64) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if newVer, err := svc.ReloadPricing(ctx); err != nil {
				logger.Warn("pricing snapshot reload failed", "event_version", version, "err", err)
			} else {
				logger.Info("pricing snapshot reloaded", "snapshot_version", newVer)
			}
		})
	}
	job := Job{
		Name:     "billing.pricing_fallback_sync",
		Interval: fallbackInterval,
		Run: func(ctx context.Context) error {
			if svc == nil {
				return nil
			}
			_, err := svc.ReloadPricing(ctx)
			return err
		},
	}
	return unsub, job
}

// SubscriptionResetter is a narrow interface satisfied by *commerce.UseCase.
type SubscriptionResetter interface {
	ResetExpiredSubscriptions(ctx context.Context, limit int) (int, error)
}

// NewSubscriptionResetJob periodically rolls expired active subscriptions forward idempotently.
func NewSubscriptionResetJob(resetter SubscriptionResetter, interval time.Duration, logger *slog.Logger) Job {
	if interval <= 0 {
		interval = time.Minute
	}
	if logger == nil {
		logger = slog.Default()
	}
	return Job{
		Name:     "commerce.subscription_reset",
		Interval: interval,
		Run: func(ctx context.Context) error {
			if resetter == nil {
				return nil
			}
			n, err := resetter.ResetExpiredSubscriptions(ctx, 100)
			if err != nil {
				return err
			}
			if n > 0 {
				logger.Info("reset expired subscriptions", "count", n)
			}
			return nil
		},
	}
}

// NewObsLogArchiveJob periodically archives hot observability request/response
// payloads to the configured ObjectStore (local FS or S3) and clears DB rows.
func NewObsLogArchiveJob(archiveFn func(context.Context) (int, error), interval time.Duration, logger *slog.Logger) Job {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	if logger == nil {
		logger = slog.Default()
	}
	return Job{
		Name:     "obslog.archive",
		Interval: interval,
		Run: func(ctx context.Context) error {
			if archiveFn == nil {
				return nil
			}
			n, err := archiveFn(ctx)
			if err != nil {
				return err
			}
			if n > 0 {
				logger.Info("archived observability payloads", "count", n)
			}
			return nil
		},
	}
}
