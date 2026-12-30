// Package commerce orchestrates payment orders, idempotent payment webhooks
// (exactly-once wallet credit or subscription grant + same-tx audit & outbox),
// and idempotent expired-subscription period resets.
package commerce

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lucasdevco/tokenhub/internal/audit"
	"github.com/lucasdevco/tokenhub/internal/billing"
	"github.com/lucasdevco/tokenhub/internal/infra/db"
	pgstore "github.com/lucasdevco/tokenhub/internal/usecase/commerce/internal/store/postgres"
	sqlitestore "github.com/lucasdevco/tokenhub/internal/usecase/commerce/internal/store/sqlite"
)

const (
	OrderTypeWalletTopup       = "wallet_topup"
	OrderTypeSubscriptionGrant = "subscription_grant"
)

var (
	ErrInvalidSignature = errors.New("commerce: invalid webhook signature")
	ErrOrderNotFound    = errors.New("commerce: payment order not found")
)

type Options struct {
	Store          *db.Store
	BillingSvc     *billing.Service
	AuditSvc       *audit.Service
	WebhookSecrets map[string]string
	Now            func() time.Time
}

type Order struct {
	ID              string `json:"id"`
	TenantID        string `json:"tenant_id"`
	PaymentProvider string `json:"payment_provider"`
	ExternalOrderID string `json:"external_order_id"`
	OrderType       string `json:"order_type"`
	AmountUnits     int64  `json:"amount_units"`
	PlanCode        string `json:"plan_code"`
	PeriodDays      int    `json:"period_days"`
	Status          string `json:"status"`
	PaidAt          int64  `json:"paid_at"`
	CreatedAt       int64  `json:"created_at"`
	UpdatedAt       int64  `json:"updated_at"`
}

type CreateOrderInput struct {
	TenantID        string `json:"tenant_id"`
	PaymentProvider string `json:"payment_provider"`
	ExternalOrderID string `json:"external_order_id"`
	OrderType       string `json:"order_type"`
	AmountUnits     int64  `json:"amount_units"`
	PlanCode        string `json:"plan_code"`
	PeriodDays      int    `json:"period_days"`
}

type PaymentWebhookInput struct {
	Provider        string
	ExternalOrderID string
	RawBody         []byte
	Signature       string
	PaidAt          int64
}

type WebhookResult struct {
	Order            Order `json:"order"`
	AlreadyProcessed bool  `json:"already_processed"`
}

type UseCase struct {
	store          *db.Store
	sq             *sqlitestore.Queries
	pg             *pgstore.Queries
	billingSvc     *billing.Service
	auditSvc       *audit.Service
	webhookSecrets map[string]string
	now            func() time.Time
}

func New(opts Options) (*UseCase, error) {
	if opts.Store == nil || opts.BillingSvc == nil || opts.AuditSvc == nil {
		return nil, errors.New("commerce: store, billing, and audit services are required")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	secrets := make(map[string]string, len(opts.WebhookSecrets))
	for k, v := range opts.WebhookSecrets {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			secrets[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	return &UseCase{
		store:          opts.Store,
		sq:             sqlitestore.New(opts.Store.DB()),
		pg:             pgstore.New(opts.Store.DB()),
		billingSvc:     opts.BillingSvc,
		auditSvc:       opts.AuditSvc,
		webhookSecrets: secrets,
		now:            nowFn,
	}, nil
}

// ComputeWebhookSignature returns hex-encoded HMAC-SHA256 for provider webhook signing/verification.
func ComputeWebhookSignature(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func (u *UseCase) CreateOrder(ctx context.Context, actor audit.Actor, in CreateOrderInput) (Order, error) {
	tenantID := strings.TrimSpace(in.TenantID)
	provider := strings.ToLower(strings.TrimSpace(in.PaymentProvider))
	extID := strings.TrimSpace(in.ExternalOrderID)
	orderType := strings.TrimSpace(in.OrderType)
	if orderType == "" {
		orderType = OrderTypeWalletTopup
	}
	if tenantID == "" || provider == "" || extID == "" || in.AmountUnits <= 0 {
		return Order{}, errors.New("commerce: tenant_id, payment_provider, external_order_id, and positive amount_units are required")
	}
	if orderType != OrderTypeWalletTopup && orderType != OrderTypeSubscriptionGrant {
		return Order{}, errors.New("commerce: unsupported order_type")
	}
	if orderType == OrderTypeSubscriptionGrant && in.PeriodDays <= 0 {
		in.PeriodDays = 30
	}

	nowMs := u.now().UTC().UnixMilli()
	id := "ord_" + uuid.NewString()
	var out Order
	err := u.store.InTx(ctx, func(tx db.Tx) error {
		if tx.Dialect() == db.DialectPostgres {
			if err := u.pg.WithTx(tx.SQLTx()).InsertOrder(ctx, pgstore.InsertOrderParams{
				ID: id, TenantID: tenantID, PaymentProvider: provider, ExternalOrderID: extID,
				OrderType: orderType, AmountUnits: in.AmountUnits, PlanCode: in.PlanCode,
				PeriodDays: int32(in.PeriodDays), Status: "pending", CreatedAt: nowMs, UpdatedAt: nowMs,
			}); err != nil {
				return err
			}
		} else {
			if err := u.sq.WithTx(tx.SQLTx()).InsertOrder(ctx, sqlitestore.InsertOrderParams{
				ID: id, TenantID: tenantID, PaymentProvider: provider, ExternalOrderID: extID,
				OrderType: orderType, AmountUnits: in.AmountUnits, PlanCode: in.PlanCode,
				PeriodDays: int64(in.PeriodDays), Status: "pending", CreatedAt: nowMs, UpdatedAt: nowMs,
			}); err != nil {
				return err
			}
		}
		var err error
		out, err = u.getOrderTx(ctx, tx, provider, extID)
		if err != nil {
			return err
		}
		_, err = u.auditSvc.RecordTx(ctx, tx, audit.Event{
			Actor:        actor,
			Action:       "commerce.order.create",
			ResourceType: "payment_order",
			ResourceID:   out.ID,
			After:        out,
			Result:       audit.ResultSuccess,
		})
		return err
	})
	return out, err
}

// HandlePaymentWebhook verifies the optional HMAC-SHA256 signature and atomically
// claims (provider, external_order_id) from pending -> paid in a single db.Tx so
// repeated or concurrent webhook deliveries never double-credit.
func (u *UseCase) HandlePaymentWebhook(ctx context.Context, in PaymentWebhookInput) (WebhookResult, error) {
	provider := strings.ToLower(strings.TrimSpace(in.Provider))
	extID := strings.TrimSpace(in.ExternalOrderID)
	if secret, ok := u.webhookSecrets[provider]; ok {
		want := ComputeWebhookSignature(secret, in.RawBody)
		got := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(in.Signature)), "sha256=")
		if !hmac.Equal([]byte(want), []byte(got)) {
			_, _, _ = u.auditSvc.Record(ctx, audit.Event{
				Actor:         audit.Actor{Type: "webhook", ID: provider},
				Action:        "commerce.webhook.verify",
				ResourceType:  "payment_order",
				ResourceID:    extID,
				Result:        audit.ResultDenied,
				ReasonCode:    "invalid_signature",
				HighFrequency: true,
			})
			return WebhookResult{}, ErrInvalidSignature
		}
	}

	nowMs := u.now().UTC().UnixMilli()
	paidAt := in.PaidAt
	if paidAt <= 0 {
		paidAt = nowMs
	}

	var res WebhookResult
	err := u.store.InTx(ctx, func(tx db.Tx) error {
		var claimed int64
		var err error
		if tx.Dialect() == db.DialectPostgres {
			claimed, err = u.pg.WithTx(tx.SQLTx()).ClaimOrderPaid(ctx, pgstore.ClaimOrderPaidParams{
				PaidAt: paidAt, UpdatedAt: nowMs, PaymentProvider: provider, ExternalOrderID: extID,
			})
		} else {
			claimed, err = u.sq.WithTx(tx.SQLTx()).ClaimOrderPaid(ctx, sqlitestore.ClaimOrderPaidParams{
				PaidAt: paidAt, UpdatedAt: nowMs, PaymentProvider: provider, ExternalOrderID: extID,
			})
		}
		if err != nil {
			return err
		}

		order, err := u.getOrderTx(ctx, tx, provider, extID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOrderNotFound
		}
		if err != nil {
			return err
		}
		if claimed == 0 {
			res = WebhookResult{Order: order, AlreadyProcessed: true}
			return nil
		}

		switch order.OrderType {
		case OrderTypeWalletTopup:
			if err := u.billingSvc.CreditWalletTx(ctx, tx, order.TenantID, order.AmountUnits, order.ID, "topup"); err != nil {
				return err
			}
		case OrderTypeSubscriptionGrant:
			periodStart := paidAt
			periodEnd := time.UnixMilli(periodStart).UTC().Add(time.Duration(order.PeriodDays) * 24 * time.Hour).UnixMilli()
			if err := u.billingSvc.GrantSubscriptionTx(ctx, tx, billing.Subscription{
				ID:               "sub_" + order.ID,
				TenantID:         order.TenantID,
				PlanCode:         order.PlanCode,
				PeriodQuotaUnits: order.AmountUnits,
				PeriodStart:      periodStart,
				PeriodEnd:        periodEnd,
				Status:           "active",
			}); err != nil {
				return err
			}
		}

		outboxPayload, _ := json.Marshal(map[string]any{
			"order_id":          order.ID,
			"tenant_id":         order.TenantID,
			"payment_provider":  order.PaymentProvider,
			"external_order_id": order.ExternalOrderID,
			"order_type":        order.OrderType,
			"amount_units":      order.AmountUnits,
		})
		if err := u.insertOutboxTx(ctx, tx, "commerce.order.paid", order.ID, string(outboxPayload), nowMs); err != nil {
			return err
		}
		if _, err := u.auditSvc.RecordTx(ctx, tx, audit.Event{
			Actor:        audit.Actor{Type: "webhook", ID: provider, TenantID: order.TenantID},
			Action:       "commerce.webhook.paid",
			ResourceType: "payment_order",
			ResourceID:   order.ID,
			After:        order,
			Result:       audit.ResultSuccess,
		}); err != nil {
			return err
		}
		res = WebhookResult{Order: order, AlreadyProcessed: false}
		return nil
	})
	return res, err
}

// ResetExpiredSubscriptions rolls expired active subscriptions forward to the next
// period idempotently via billing.ResetSubscriptionPeriodTx.
func (u *UseCase) ResetExpiredSubscriptions(ctx context.Context, limit int) (int, error) {
	nowMs := u.now().UTC().UnixMilli()
	expired, err := u.billingSvc.ListExpiredSubscriptions(ctx, nowMs, limit)
	if err != nil {
		return 0, err
	}
	resetCount := 0
	for _, sub := range expired {
		periodLen := sub.PeriodEnd - sub.PeriodStart
		if periodLen <= 0 {
			periodLen = int64(30 * 24 * time.Hour / time.Millisecond)
		}
		newStart := sub.PeriodEnd
		newEnd := newStart + periodLen
		for newEnd <= nowMs {
			newStart = newEnd
			newEnd = newStart + periodLen
		}
		var didReset bool
		err := u.store.InTx(ctx, func(tx db.Tx) error {
			var txErr error
			didReset, txErr = u.billingSvc.ResetSubscriptionPeriodTx(ctx, tx, sub.ID, newStart, newEnd)
			if txErr != nil || !didReset {
				return txErr
			}
			_, txErr = u.auditSvc.RecordTx(ctx, tx, audit.Event{
				Actor:        audit.Actor{Type: "system", ID: "subscription_resetter", TenantID: sub.TenantID},
				Action:       "commerce.subscription.reset",
				ResourceType: "subscription",
				ResourceID:   sub.ID,
				Before:       map[string]any{"period_start": sub.PeriodStart, "period_end": sub.PeriodEnd, "used_units": sub.UsedUnits},
				After:        map[string]any{"period_start": newStart, "period_end": newEnd, "used_units": 0},
				Result:       audit.ResultSuccess,
			})
			return txErr
		})
		if err != nil {
			return resetCount, err
		}
		if didReset {
			resetCount++
		}
	}
	return resetCount, nil
}

func (u *UseCase) getOrderTx(ctx context.Context, tx db.Tx, provider, extID string) (Order, error) {
	if tx.Dialect() == db.DialectPostgres {
		r, err := u.pg.WithTx(tx.SQLTx()).GetOrderByExternal(ctx, pgstore.GetOrderByExternalParams{
			PaymentProvider: provider, ExternalOrderID: extID,
		})
		if err != nil {
			return Order{}, err
		}
		return Order{
			ID: r.ID, TenantID: r.TenantID, PaymentProvider: r.PaymentProvider, ExternalOrderID: r.ExternalOrderID,
			OrderType: r.OrderType, AmountUnits: r.AmountUnits, PlanCode: r.PlanCode, PeriodDays: int(r.PeriodDays),
			Status: r.Status, PaidAt: r.PaidAt, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		}, nil
	}
	r, err := u.sq.WithTx(tx.SQLTx()).GetOrderByExternal(ctx, sqlitestore.GetOrderByExternalParams{
		PaymentProvider: provider, ExternalOrderID: extID,
	})
	if err != nil {
		return Order{}, err
	}
	return Order{
		ID: r.ID, TenantID: r.TenantID, PaymentProvider: r.PaymentProvider, ExternalOrderID: r.ExternalOrderID,
		OrderType: r.OrderType, AmountUnits: r.AmountUnits, PlanCode: r.PlanCode, PeriodDays: int(r.PeriodDays),
		Status: r.Status, PaidAt: r.PaidAt, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}, nil
}

func (u *UseCase) insertOutboxTx(ctx context.Context, tx db.Tx, topic, aggregateID, payloadJSON string, nowMs int64) error {
	id := "obx_" + uuid.NewString()
	if tx.Dialect() == db.DialectPostgres {
		return u.pg.WithTx(tx.SQLTx()).InsertOutboxEvent(ctx, pgstore.InsertOutboxEventParams{
			ID: id, Topic: topic, AggregateID: aggregateID, PayloadJson: payloadJSON, CreatedAt: nowMs,
		})
	}
	return u.sq.WithTx(tx.SQLTx()).InsertOutboxEvent(ctx, sqlitestore.InsertOutboxEventParams{
		ID: id, Topic: topic, AggregateID: aggregateID, PayloadJson: payloadJSON, CreatedAt: nowMs,
	})
}
