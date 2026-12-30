// Package adminops orchestrates high-risk control-plane mutations:
// every write executes domain *Tx mutations and append-only audit.RecordTx
// inside the same db.Tx, and broadcasts snapshot invalidation strictly AFTER commit.
package adminops

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lucasdevco/tokenhub/internal/audit"
	"github.com/lucasdevco/tokenhub/internal/auth"
	"github.com/lucasdevco/tokenhub/internal/billing"
	"github.com/lucasdevco/tokenhub/internal/infra/cache"
	"github.com/lucasdevco/tokenhub/internal/infra/db"
	"github.com/lucasdevco/tokenhub/internal/routing"
)

const (
	TopicRouting = "routing"
	TopicPricing = "pricing"
	TopicRBAC    = "rbac"
)

// Options configures the adminops UseCase.
type Options struct {
	Store        *db.Store
	RoutingRepo  *routing.Repository
	BillingSvc   *billing.Service
	AuthSvc      *auth.Service
	AuditSvc     *audit.Service
	Bus          *cache.EventBus
	Notify       func(ctx context.Context, topic string)
	ReauthMaxAge time.Duration
}

// UseCase executes transactional admin mutations with same-tx audit logging
// and post-commit snapshot invalidation.
type UseCase struct {
	store        *db.Store
	routingRepo  *routing.Repository
	billingSvc   *billing.Service
	authSvc      *auth.Service
	auditSvc     *audit.Service
	bus          *cache.EventBus
	notify       func(ctx context.Context, topic string)
	reauthMaxAge time.Duration
}

func New(opts Options) (*UseCase, error) {
	if opts.Store == nil || opts.AuditSvc == nil {
		return nil, errors.New("adminops: store and audit service are required")
	}
	reauthAge := opts.ReauthMaxAge
	if reauthAge <= 0 {
		reauthAge = 10 * time.Minute
	}
	return &UseCase{
		store:        opts.Store,
		routingRepo:  opts.RoutingRepo,
		billingSvc:   opts.BillingSvc,
		authSvc:      opts.AuthSvc,
		auditSvc:     opts.AuditSvc,
		bus:          opts.Bus,
		notify:       opts.Notify,
		reauthMaxAge: reauthAge,
	}, nil
}

func (u *UseCase) publishAfterCommit(ctx context.Context, topic string) {
	if u.bus != nil {
		u.bus.Publish(ctx, topic, time.Now().UnixNano())
	}
	if u.notify != nil {
		u.notify(ctx, topic)
	}
}

func (u *UseCase) UpsertChannel(ctx context.Context, actor audit.Actor, ch routing.Channel) error {
	if u.routingRepo == nil {
		return errors.New("adminops: routing repository unavailable")
	}
	var before any
	if existing, err := u.routingRepo.GetChannel(ctx, ch.ID); err == nil {
		before = existing
	}
	err := u.store.InTx(ctx, func(tx db.Tx) error {
		if err := u.routingRepo.SaveChannelTx(ctx, tx, ch); err != nil {
			return err
		}
		_, err := u.auditSvc.RecordTx(ctx, tx, audit.Event{
			Actor:        actor,
			Action:       "channel.upsert",
			ResourceType: "channel",
			ResourceID:   ch.ID,
			Before:       before,
			After:        ch,
			Result:       audit.ResultSuccess,
		})
		return err
	})
	if err != nil {
		return err
	}
	u.publishAfterCommit(ctx, TopicRouting)
	return nil
}

func (u *UseCase) DeleteChannel(ctx context.Context, actor audit.Actor, channelID string) error {
	if u.routingRepo == nil {
		return errors.New("adminops: routing repository unavailable")
	}
	var before any
	if existing, err := u.routingRepo.GetChannel(ctx, channelID); err == nil {
		before = existing
	}
	err := u.store.InTx(ctx, func(tx db.Tx) error {
		if err := u.routingRepo.DeleteChannelTx(ctx, tx, channelID); err != nil {
			return err
		}
		_, err := u.auditSvc.RecordTx(ctx, tx, audit.Event{
			Actor:        actor,
			Action:       "channel.delete",
			ResourceType: "channel",
			ResourceID:   channelID,
			Before:       before,
			Result:       audit.ResultSuccess,
		})
		return err
	})
	if err != nil {
		return err
	}
	u.publishAfterCommit(ctx, TopicRouting)
	return nil
}

func (u *UseCase) UpsertChannelKey(ctx context.Context, actor audit.Actor, key routing.ChannelKey) error {
	if u.routingRepo == nil {
		return errors.New("adminops: routing repository unavailable")
	}
	err := u.store.InTx(ctx, func(tx db.Tx) error {
		if err := u.routingRepo.SaveChannelKeyTx(ctx, tx, key); err != nil {
			return err
		}
		_, err := u.auditSvc.RecordTx(ctx, tx, audit.Event{
			Actor:        actor,
			Action:       "channel_key.upsert",
			ResourceType: "channel_key",
			ResourceID:   key.ID,
			After:        key, // audit.RedactSummary automatically scrubs api_key
			Result:       audit.ResultSuccess,
		})
		return err
	})
	if err != nil {
		return err
	}
	u.publishAfterCommit(ctx, TopicRouting)
	return nil
}

func (u *UseCase) DeleteChannelKey(ctx context.Context, actor audit.Actor, keyID string) error {
	if u.routingRepo == nil {
		return errors.New("adminops: routing repository unavailable")
	}
	err := u.store.InTx(ctx, func(tx db.Tx) error {
		if err := u.routingRepo.DeleteChannelKeyTx(ctx, tx, keyID); err != nil {
			return err
		}
		_, err := u.auditSvc.RecordTx(ctx, tx, audit.Event{
			Actor:        actor,
			Action:       "channel_key.delete",
			ResourceType: "channel_key",
			ResourceID:   keyID,
			Result:       audit.ResultSuccess,
		})
		return err
	})
	if err != nil {
		return err
	}
	u.publishAfterCommit(ctx, TopicRouting)
	return nil
}

func (u *UseCase) UpdateModelPricing(ctx context.Context, actor audit.Actor, price billing.ModelPrice) (int64, error) {
	if u.billingSvc == nil {
		return 0, errors.New("adminops: billing service unavailable")
	}
	var newVer int64
	err := u.store.InTx(ctx, func(tx db.Tx) error {
		var txErr error
		newVer, txErr = u.billingSvc.SaveModelPriceTx(ctx, tx, price)
		if txErr != nil {
			return txErr
		}
		price.Version = newVer
		_, txErr = u.auditSvc.RecordTx(ctx, tx, audit.Event{
			Actor:        actor,
			Action:       "pricing.update",
			ResourceType: "model_price",
			ResourceID:   price.Model,
			After:        price,
			Result:       audit.ResultSuccess,
		})
		return txErr
	})
	if err != nil {
		return 0, err
	}
	u.publishAfterCommit(ctx, TopicPricing)
	return newVer, nil
}

// AdjustWalletBalance enforces recent session re-authentication before adjusting a tenant's wallet.
func (u *UseCase) AdjustWalletBalance(ctx context.Context, actor audit.Actor, tenantID string, deltaUnits int64, reason string) (billing.Wallet, error) {
	if u.billingSvc == nil || u.authSvc == nil {
		return billing.Wallet{}, errors.New("adminops: billing and auth services are required")
	}
	if err := u.authSvc.RequireRecentReauth(ctx, actor.SessionID, u.reauthMaxAge); err != nil {
		return billing.Wallet{}, err
	}
	before, _ := u.billingSvc.GetWallet(ctx, tenantID)
	err := u.store.InTx(ctx, func(tx db.Tx) error {
		if err := u.billingSvc.CreditWalletTx(ctx, tx, tenantID, deltaUnits, "", "admin_adjust"); err != nil {
			return err
		}
		_, err := u.auditSvc.RecordTx(ctx, tx, audit.Event{
			Actor:        actor,
			Action:       "wallet.adjust",
			ResourceType: "wallet",
			ResourceID:   tenantID,
			Before:       before,
			After: map[string]any{
				"tenant_id":   tenantID,
				"delta_units": deltaUnits,
				"reason":      strings.TrimSpace(reason),
			},
			Result: audit.ResultSuccess,
		})
		return err
	})
	if err != nil {
		return billing.Wallet{}, err
	}
	return u.billingSvc.GetWallet(ctx, tenantID)
}

func (u *UseCase) CreateAPIToken(ctx context.Context, actor audit.Actor, in auth.CreateAPITokenInput) (auth.CreatedAPIToken, error) {
	if u.authSvc == nil {
		return auth.CreatedAPIToken{}, errors.New("adminops: auth service unavailable")
	}
	var created auth.CreatedAPIToken
	err := u.store.InTx(ctx, func(tx db.Tx) error {
		var txErr error
		created, txErr = u.authSvc.CreateAPITokenTx(ctx, tx, in)
		if txErr != nil {
			return txErr
		}
		_, txErr = u.auditSvc.RecordTx(ctx, tx, audit.Event{
			Actor:        actor,
			Action:       "api_token.create",
			ResourceType: "api_token",
			ResourceID:   created.Token.ID,
			After:        created.Token, // metadata only (token_prefix kept, plaintext never audited)
			Result:       audit.ResultSuccess,
		})
		return txErr
	})
	return created, err
}

func (u *UseCase) RevokeAPIToken(ctx context.Context, actor audit.Actor, tokenID string) error {
	if u.authSvc == nil {
		return errors.New("adminops: auth service unavailable")
	}
	before, _ := u.authSvc.GetAPIToken(ctx, tokenID)
	return u.store.InTx(ctx, func(tx db.Tx) error {
		if _, err := u.authSvc.RevokeAPITokenTx(ctx, tx, tokenID); err != nil {
			return err
		}
		_, err := u.auditSvc.RecordTx(ctx, tx, audit.Event{
			Actor:        actor,
			Action:       "api_token.revoke",
			ResourceType: "api_token",
			ResourceID:   tokenID,
			Before:       before,
			After:        map[string]any{"revoked": true},
			Result:       audit.ResultSuccess,
		})
		return err
	})
}

func (u *UseCase) UpdateRBACPolicy(ctx context.Context, actor audit.Actor, role string, permissions []string) error {
	if u.authSvc == nil {
		return errors.New("adminops: auth service unavailable")
	}
	err := u.store.InTx(ctx, func(tx db.Tx) error {
		if err := u.authSvc.UpsertRBACPolicyTx(ctx, tx, role, permissions); err != nil {
			return err
		}
		_, err := u.auditSvc.RecordTx(ctx, tx, audit.Event{
			Actor:        actor,
			Action:       "rbac.update",
			ResourceType: "rbac_policy",
			ResourceID:   role,
			After:        map[string]any{"role": role, "permissions": permissions},
			Result:       audit.ResultSuccess,
		})
		return err
	})
	if err != nil {
		return err
	}
	u.publishAfterCommit(ctx, TopicRBAC)
	return nil
}
