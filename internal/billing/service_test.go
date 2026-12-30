package billing

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucasdevco/tokenhub/internal/infra/db"
	"github.com/lucasdevco/tokenhub/internal/infra/db/postgres"
	"github.com/lucasdevco/tokenhub/internal/infra/db/sqlite"
	"github.com/lucasdevco/tokenhub/internal/protocol"
)

func runDualDBBillingSuite(t *testing.T, store *db.Store) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	svc, err := NewService(store, ServiceOptions{
		InstanceID:        "inst-live",
		MaxStreamDuration: 10 * time.Minute,
		DeadlineGrace:     2 * time.Minute,
		Now:               clock,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Register live heartbeat for inst-live.
	upsertHB := func(instanceID string, ts int64) {
		t.Helper()
		if err := store.UpsertInstanceHeartbeat(ctx, db.InstanceHeartbeat{
			InstanceID:      instanceID,
			Role:            "server",
			StartedAt:       ts,
			LastHeartbeatAt: ts,
			Status:          "running",
		}); err != nil {
			t.Fatal(err)
		}
	}
	upsertHB("inst-live", clock().UnixMilli())

	// 1. Seed model price v1 ($1/1M in, $2/1M out => 1000 units/in, 2000 units/out).
	ver1, err := svc.SaveModelPrice(ctx, ModelPrice{
		Model:               "gpt-4o",
		InputPerMillionUSD:  "1.00",
		OutputPerMillionUSD: "2.00",
	})
	if err != nil || ver1 < 1 {
		t.Fatalf("SaveModelPrice v1: ver=%d err=%v", ver1, err)
	}

	// 2. Fund tenant with BOTH subscription (100,000 units) and wallet (500,000 units).
	tenant := fmt.Sprintf("tenant-%d", time.Now().UnixNano())
	if err := svc.CreditWallet(ctx, tenant, 500_000, "topup-"+tenant, "topup"); err != nil {
		t.Fatal(err)
	}
	if err := svc.GrantSubscription(ctx, Subscription{
		ID:               "sub-" + tenant,
		TenantID:         tenant,
		PlanCode:         "pro",
		PeriodQuotaUnits: 100_000,
		PeriodStart:      clock().Add(-time.Hour).UnixMilli(),
		PeriodEnd:        clock().Add(24 * time.Hour).UnixMilli(),
		Status:           "active",
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Reserve splits across subscription (100k) + wallet (remainder).
	// estIn=100 (100k units) + maxOut=50 (100k units) => 200,000 units total reserve.
	res, err := svc.Reserve(ctx, ReserveInput{
		RequestID:            "req-split-" + tenant,
		TenantID:             tenant,
		Model:                "gpt-4o",
		EstimatedInputTokens: 100,
		MaxOutputTokens:      50,
		Choices:              1,
		MaxGroupMultiplier:   1.0,
	})
	if err != nil {
		t.Fatalf("Reserve failed: %v", err)
	}

	// Update model price to v2 (10x higher) mid-flight — settlement MUST still use frozen v1!
	if _, err := svc.SaveModelPrice(ctx, ModelPrice{
		Model:               "gpt-4o",
		InputPerMillionUSD:  "10.00",
		OutputPerMillionUSD: "20.00",
	}); err != nil {
		t.Fatal(err)
	}

	// Settle with actual 50 input + 50 output = 50*1000 + 50*2000 = 150,000 units (100k sub + 50k wallet).
	if err := svc.Settle(ctx, res, protocol.Usage{InputTokens: 50, OutputTokens: 50}, SettleFlags{UpstreamStatus: 200}); err != nil {
		t.Fatalf("Settle failed: %v", err)
	}
	w, err := svc.GetWallet(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if w.BalanceUnits != 450_000 || w.ReservedUnits != 0 {
		t.Fatalf("expected wallet balance=450000 reserved=0, got %+v", w)
	}
	entries, err := svc.ListLedgerEntriesByRequest(ctx, res.RequestID)
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected 2 ledger entries (sub+wallet), got %+v err=%v", entries, err)
	}
	for _, e := range entries {
		if e.PricingVersion != ver1 {
			t.Fatalf("settlement drifted to pricing version %d, want frozen %d", e.PricingVersion, ver1)
		}
	}

	// 4. Concurrent duplicate Reserve on same request_id -> exactly 1 succeeds!
	dupReqID := "req-dup-" + tenant
	var dupOK atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.Reserve(ctx, ReserveInput{
				RequestID:            dupReqID,
				TenantID:             tenant,
				Model:                "gpt-4o",
				EstimatedInputTokens: 1,
				MaxOutputTokens:      1,
			}); err == nil {
				dupOK.Add(1)
			}
		}()
	}
	wg.Wait()
	if dupOK.Load() != 1 {
		t.Fatalf("expected exactly 1 duplicate Reserve to succeed, got %d", dupOK.Load())
	}

	// 5. Concurrent Settle vs Release race on same reservation -> strictly one terminal state!
	raceRes, err := svc.Reserve(ctx, ReserveInput{
		RequestID:            "req-race-" + tenant,
		TenantID:             tenant,
		Model:                "gpt-4o",
		EstimatedInputTokens: 1,
		MaxOutputTokens:      1,
	})
	if err != nil {
		t.Fatal(err)
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = svc.Settle(ctx, raceRes, protocol.Usage{InputTokens: 1, OutputTokens: 1}, SettleFlags{UpstreamStatus: 200})
	}()
	go func() {
		defer wg.Done()
		_ = svc.Release(ctx, raceRes, "concurrent_abort")
	}()
	wg.Wait()
	// Calling both again must be a pure idempotent no-op.
	_ = svc.Settle(ctx, raceRes, protocol.Usage{InputTokens: 1, OutputTokens: 1}, SettleFlags{UpstreamStatus: 200})
	_ = svc.Release(ctx, raceRes, "repeat")
	raceLedger, _ := svc.ListLedgerEntriesByRequest(ctx, raceRes.RequestID)
	if len(raceLedger) > 1 {
		t.Fatalf("duplicate ledger entries after race: %+v", raceLedger)
	}

	// 6. Long-stream heartbeat protection + dead-instance recovery!
	longRes, err := svc.Reserve(ctx, ReserveInput{
		RequestID:            "req-long-" + tenant,
		TenantID:             tenant,
		Model:                "gpt-4o",
		EstimatedInputTokens: 2,
		MaxOutputTokens:      2,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Advance 5 minutes while inst-live keeps refreshing its heartbeat -> MUST NOT be recovered!
	advanceClock(5 * time.Minute)
	upsertHB("inst-live", clock().UnixMilli())
	recReport, err := svc.RecoverStaleReservations(ctx, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if recReport.Settled != 0 || recReport.Released != 0 {
		t.Fatalf("live 5-minute stream was prematurely recovered: %+v", recReport)
	}

	// Save usage_snapshot on longRes, then let inst-live heartbeat go stale (>30s) -> Worker settles it!
	if err := svc.SaveUsageSnapshot(ctx, longRes.ReservationID, protocol.Usage{InputTokens: 2, OutputTokens: 1}, true); err != nil {
		t.Fatal(err)
	}
	// Also create a second reservation without usage_snapshot to verify dead-instance release.
	orphanRes, err := svc.Reserve(ctx, ReserveInput{
		RequestID:            "req-orphan-" + tenant,
		TenantID:             tenant,
		Model:                "gpt-4o",
		EstimatedInputTokens: 2,
		MaxOutputTokens:      2,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = orphanRes
	advanceClock(45 * time.Second) // heartbeat is now 45s old (> 30s)
	recReport, err = svc.RecoverStaleReservations(ctx, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if recReport.Settled < 1 || recReport.Released < 1 {
		t.Fatalf("expected dead-instance recovery to settle snapshot & release orphan, got %+v", recReport)
	}
	longLedger, _ := svc.ListLedgerEntriesByRequest(ctx, longRes.RequestID)
	if len(longLedger) != 1 || !longLedger[0].PartialStream {
		t.Fatalf("expected partial_stream settlement from usage_snapshot, got %+v", longLedger)
	}
}

func TestBillingLedgerSQLite(t *testing.T) {
	store, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "billing.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	runDualDBBillingSuite(t, store)
}

func TestBillingLedgerPostgres(t *testing.T) {
	dsn := os.Getenv("TOKENHUB_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TOKENHUB_TEST_POSTGRES_DSN not set")
	}
	store, err := postgres.Open(context.Background(), dsn, postgres.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	runDualDBBillingSuite(t, store)
}
