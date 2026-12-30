package commerce

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lucasdevco/tokenhub/internal/audit"
	"github.com/lucasdevco/tokenhub/internal/billing"
	"github.com/lucasdevco/tokenhub/internal/infra/db/postgres"
	"github.com/lucasdevco/tokenhub/internal/infra/db/sqlite"
)

func TestWebhookIdempotencyAndSignatureVerification(t *testing.T) {
	now := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	ctx := context.Background()

	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "commerce.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = store.Close() }()

	auditSvc, _ := audit.NewService(store, audit.Options{Now: nowFn})
	billingSvc, _ := billing.NewService(store, billing.ServiceOptions{Now: nowFn})
	secret := "whsec_synthetic_stripe_test_key"
	uc, err := New(Options{
		Store:          store,
		BillingSvc:     billingSvc,
		AuditSvc:       auditSvc,
		WebhookSecrets: map[string]string{"stripe": secret},
		Now:            nowFn,
	})
	if err != nil {
		t.Fatalf("new commerce: %v", err)
	}

	actor := audit.Actor{Type: "user", ID: "u1", TenantID: "t1"}
	order, err := uc.CreateOrder(ctx, actor, CreateOrderInput{
		TenantID:        "t1",
		PaymentProvider: "stripe",
		ExternalOrderID: "cs_test_1001",
		OrderType:       OrderTypeWalletTopup,
		AmountUnits:     10_000_000_000, // $10
	})
	if err != nil {
		t.Fatalf("create order: %v", err)
	}
	if order.Status != "pending" {
		t.Fatalf("expected pending order, got %s", order.Status)
	}

	body := []byte(`{"external_order_id":"cs_test_1001"}`)
	// Invalid signature must be rejected.
	if _, err := uc.HandlePaymentWebhook(ctx, PaymentWebhookInput{
		Provider: "stripe", ExternalOrderID: "cs_test_1001", RawBody: body, Signature: "bad-sig",
	}); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature, got %v", err)
	}

	// 10 concurrent/repeated deliveries must credit wallet strictly once.
	validSig := ComputeWebhookSignature(secret, body)
	var processed atomic.Int32
	var replayed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := uc.HandlePaymentWebhook(ctx, PaymentWebhookInput{
				Provider: "stripe", ExternalOrderID: "cs_test_1001", RawBody: body, Signature: validSig,
			})
			if err != nil {
				t.Errorf("webhook error: %v", err)
				return
			}
			if res.AlreadyProcessed {
				replayed.Add(1)
			} else {
				processed.Add(1)
			}
		}()
	}
	wg.Wait()

	if processed.Load() != 1 || replayed.Load() != 9 {
		t.Fatalf("expected 1 processed + 9 replayed, got processed=%d replayed=%d", processed.Load(), replayed.Load())
	}
	w, err := billingSvc.GetWallet(ctx, "t1")
	if err != nil {
		t.Fatalf("get wallet: %v", err)
	}
	if w.BalanceUnits != 10_000_000_000 {
		t.Fatalf("wallet double-credited! balance=%d", w.BalanceUnits)
	}
}

func TestSubscriptionGrantAndIdempotentPeriodReset(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	ctx := context.Background()

	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "commerce-sub.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = store.Close() }()

	auditSvc, _ := audit.NewService(store, audit.Options{Now: nowFn})
	billingSvc, _ := billing.NewService(store, billing.ServiceOptions{Now: nowFn})
	uc, _ := New(Options{Store: store, BillingSvc: billingSvc, AuditSvc: auditSvc, Now: nowFn})

	_, err = uc.CreateOrder(ctx, audit.Actor{Type: "user", ID: "u1", TenantID: "t-sub"}, CreateOrderInput{
		TenantID:        "t-sub",
		PaymentProvider: "manual",
		ExternalOrderID: "sub-ord-1",
		OrderType:       OrderTypeSubscriptionGrant,
		AmountUnits:     20_000_000_000,
		PlanCode:        "pro-monthly",
		PeriodDays:      30,
	})
	if err != nil {
		t.Fatalf("create sub order: %v", err)
	}
	if _, err := uc.HandlePaymentWebhook(ctx, PaymentWebhookInput{
		Provider: "manual", ExternalOrderID: "sub-ord-1",
	}); err != nil {
		t.Fatalf("webhook grant sub: %v", err)
	}

	// Advance 31 days past period_end -> first reset succeeds (1), second call is idempotent (0).
	now = now.Add(31 * 24 * time.Hour)
	n1, err := uc.ResetExpiredSubscriptions(ctx, 50)
	if err != nil {
		t.Fatalf("reset 1: %v", err)
	}
	if n1 != 1 {
		t.Fatalf("expected 1 subscription reset, got %d", n1)
	}
	n2, err := uc.ResetExpiredSubscriptions(ctx, 50)
	if err != nil {
		t.Fatalf("reset 2: %v", err)
	}
	if n2 != 0 {
		t.Fatalf("expected 0 resets on idempotent replay, got %d", n2)
	}
}

func TestWebhookIdempotencyPostgresOptional(t *testing.T) {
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

	auditSvc, _ := audit.NewService(store, audit.Options{})
	billingSvc, _ := billing.NewService(store, billing.ServiceOptions{})
	uc, _ := New(Options{Store: store, BillingSvc: billingSvc, AuditSvc: auditSvc})

	tenantID := "t-pg-" + uuid.NewString()[:8]
	extID := "pg-ord-" + uuid.NewString()[:8]
	_, err = uc.CreateOrder(ctx, audit.Actor{Type: "system", ID: "pg-test", TenantID: tenantID}, CreateOrderInput{
		TenantID: tenantID, PaymentProvider: "stripe", ExternalOrderID: extID,
		OrderType: OrderTypeWalletTopup, AmountUnits: 5_000_000_000,
	})
	if err != nil {
		t.Fatalf("pg create order: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := uc.HandlePaymentWebhook(ctx, PaymentWebhookInput{
			Provider: "stripe", ExternalOrderID: extID,
		}); err != nil {
			t.Fatalf("pg webhook %d: %v", i, err)
		}
	}
	w, err := billingSvc.GetWallet(ctx, tenantID)
	if err != nil || w.BalanceUnits != 5_000_000_000 {
		t.Fatalf("unexpected pg wallet balance after replay: %+v err=%v", w, err)
	}
}
