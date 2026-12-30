package server

import (
	"context"
	"errors"
	"time"

	"github.com/lucasdevco/tokenhub/internal/billing"
	"github.com/lucasdevco/tokenhub/internal/infra/cache"
	"github.com/lucasdevco/tokenhub/internal/protocol"
	"github.com/lucasdevco/tokenhub/internal/transport/gateway"
	"github.com/lucasdevco/tokenhub/internal/usecase/relay"
)

// billingAdapter bridges *billing.Service to relay.Biller without coupling
// internal/usecase/relay to internal/billing.
type billingAdapter struct {
	svc *billing.Service
}

func (a billingAdapter) Reserve(ctx context.Context, req relay.ReserveInput) (relay.Reservation, error) {
	res, err := a.svc.Reserve(ctx, billing.ReserveInput{
		RequestID:            req.RequestID,
		TenantID:             req.TenantID,
		Model:                req.Model,
		EstimatedInputTokens: req.EstimatedInputTokens,
		MaxOutputTokens:      req.MaxOutputTokens,
		Choices:              req.Choices,
		MaxGroupMultiplier:   req.MaxGroupMultiplier,
	})
	if err != nil {
		if errors.Is(err, billing.ErrInsufficientBalance) || errors.Is(err, billing.ErrChargeLimitExceeded) {
			return relay.Reservation{}, relay.ErrInsufficientQuota
		}
		return relay.Reservation{}, err
	}
	return relay.Reservation{
		ReservationID:  res.ReservationID,
		RequestID:      res.RequestID,
		PricingVersion: res.PricingVersion,
	}, nil
}

func (a billingAdapter) Settle(ctx context.Context, res relay.Reservation, usage protocol.Usage, flags relay.SettleFlags) error {
	bRes := billing.Reservation{
		ReservationID:  res.ReservationID,
		RequestID:      res.RequestID,
		PricingVersion: res.PricingVersion,
	}
	err := a.svc.Settle(ctx, bRes, usage, billing.SettleFlags{
		PartialStream:  flags.PartialStream,
		UpstreamStatus: flags.UpstreamStatus,
	})
	if err != nil {
		// Persist compact (<200B) usage_snapshot on the reservation row so the
		// background recovery worker can idempotently complete settlement.
		_ = a.svc.SaveUsageSnapshot(ctx, res.ReservationID, usage, flags.PartialStream)
		return err
	}
	return nil
}

func (a billingAdapter) Release(ctx context.Context, res relay.Reservation, reason string) error {
	return a.svc.Release(ctx, billing.Reservation{
		ReservationID:  res.ReservationID,
		RequestID:      res.RequestID,
		PricingVersion: res.PricingVersion,
	}, reason)
}

// gatewayRateLimiter enforces per-tenant RPM and TPM sliding-window quotas via cache.RateLimiter.
type gatewayRateLimiter struct {
	limiter cache.RateLimiter
	rpm     int64
	tpm     int64
}

func (g gatewayRateLimiter) Allow(ctx context.Context, p gateway.Principal, req protocol.ParsedRequest) (bool, time.Duration, error) {
	if g.limiter == nil {
		return true, 0, nil
	}
	scope := p.TenantID
	if p.TokenID != "" {
		scope = p.TenantID + ":" + p.TokenID
	}
	if g.rpm > 0 {
		ok, retry, err := g.limiter.AllowN(ctx, "rpm:"+scope, 1, g.rpm, time.Minute)
		if err != nil || !ok {
			return ok, retry, err
		}
	}
	if g.tpm > 0 {
		est := protocol.EstimateInputTokens(req.RawBody)
		ok, retry, err := g.limiter.AllowN(ctx, "tpm:"+scope, est, g.tpm, time.Minute)
		if err != nil || !ok {
			return ok, retry, err
		}
	}
	return true, 0, nil
}
