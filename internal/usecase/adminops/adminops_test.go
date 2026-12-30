package adminops

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucasdevco/tokenhub/internal/audit"
	"github.com/lucasdevco/tokenhub/internal/auth"
	"github.com/lucasdevco/tokenhub/internal/billing"
	"github.com/lucasdevco/tokenhub/internal/infra/cache"
	"github.com/lucasdevco/tokenhub/internal/infra/db/sqlite"
	"github.com/lucasdevco/tokenhub/internal/protocol"
	"github.com/lucasdevco/tokenhub/internal/routing"
)

func TestAdminOpsSameTxAtomicityAndPostCommitBroadcast(t *testing.T) {
	now := time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	ctx := context.Background()

	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "adminops.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = store.Close() }()

	auditSvc, _ := audit.NewService(store, audit.Options{Now: nowFn})
	authSvc, _ := auth.NewService(store, auth.ServiceOptions{
		JWTSecret: "synthetic-adminops-jwt-secret-32b!",
		Now:       nowFn,
	})
	routingRepo, _ := routing.NewRepository(store)
	router := routing.NewRouter(routingRepo, routing.RouterOptions{})
	billingSvc, _ := billing.NewService(store, billing.ServiceOptions{Now: nowFn})
	bus := cache.NewEventBus()

	var routingEvents atomic.Int32
	unsub := bus.Subscribe(TopicRouting, func(int64) {
		routingEvents.Add(1)
		_, _ = router.Reload(ctx)
	})
	defer unsub()

	uc, err := New(Options{
		Store:        store,
		RoutingRepo:  routingRepo,
		BillingSvc:   billingSvc,
		AuthSvc:      authSvc,
		AuditSvc:     auditSvc,
		Bus:          bus,
		ReauthMaxAge: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("new adminops: %v", err)
	}

	adminUser, _ := authSvc.CreateUser(ctx, auth.CreateUserInput{
		TenantID: "default", Username: "root", Password: "synthetic-root-password", Role: auth.RoleSuperAdmin,
	})
	sessTok, err := authSvc.AuthenticatePassword(ctx, "root", "synthetic-root-password", "127.0.0.1", "test")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	actor := audit.Actor{
		Type: "user", ID: adminUser.ID, TenantID: "default", Role: auth.RoleSuperAdmin, SessionID: sessTok.Session.ID,
	}

	// 1. Business validation failure: invalid regex model rule -> rollback + zero broadcast + zero audit.
	err = uc.UpsertChannel(ctx, actor, routing.Channel{
		ID:      "ch-bad",
		Name:    "bad",
		Format:  protocol.FormatOpenAIChat,
		BaseURL: "https://upstream.test",
		Models:  []string{"re:[invalid"},
		Enabled: true,
	})
	if err == nil {
		t.Fatal("expected error for invalid regex model rule")
	}
	if routingEvents.Load() != 0 {
		t.Fatalf("expected 0 routing broadcasts on failed tx, got %d", routingEvents.Load())
	}
	audits, _ := auditSvc.Query(ctx, audit.QueryFilter{Action: "channel.upsert"})
	if len(audits) != 0 {
		t.Fatalf("expected 0 audit rows on failed tx, got %d", len(audits))
	}

	// 2. Valid channel + channel key -> commits atomically, redacts api_key, broadcasts once per op.
	err = uc.UpsertChannel(ctx, actor, routing.Channel{
		ID:      "ch-1",
		Name:    "primary",
		Format:  protocol.FormatOpenAIChat,
		BaseURL: "https://upstream.test",
		Models:  []string{"gpt-4o"},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("upsert channel: %v", err)
	}
	err = uc.UpsertChannelKey(ctx, actor, routing.ChannelKey{
		ID:        "key-1",
		ChannelID: "ch-1",
		Name:      "k1",
		APIKey:    "sk-synthetic-upstream-secret-xyz",
		Weight:    100,
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("upsert channel key: %v", err)
	}
	if routingEvents.Load() != 2 {
		t.Fatalf("expected 2 routing broadcasts, got %d", routingEvents.Load())
	}
	keyAudits, _ := auditSvc.Query(ctx, audit.QueryFilter{Action: "channel_key.upsert"})
	if len(keyAudits) != 1 {
		t.Fatalf("expected 1 channel_key audit row, got %d", len(keyAudits))
	}
	if strings.Contains(keyAudits[0].AfterSummary, "sk-synthetic-upstream-secret-xyz") {
		t.Fatalf("channel api_key leaked into audit log: %s", keyAudits[0].AfterSummary)
	}

	// 3. Wallet adjustment enforces recent re-auth.
	now = now.Add(10 * time.Minute)
	if _, err := uc.AdjustWalletBalance(ctx, actor, "t1", 5_000_000_000, "promo"); !errors.Is(err, auth.ErrReauthRequired) {
		t.Fatalf("expected ErrReauthRequired, got %v", err)
	}
	if err := authSvc.ReauthenticatePassword(ctx, sessTok.Session.ID, "synthetic-root-password"); err != nil {
		t.Fatalf("reauth: %v", err)
	}
	w, err := uc.AdjustWalletBalance(ctx, actor, "t1", 5_000_000_000, "promo")
	if err != nil {
		t.Fatalf("adjust wallet after reauth: %v", err)
	}
	if w.BalanceUnits != 5_000_000_000 {
		t.Fatalf("unexpected wallet balance: %+v", w)
	}

	// 4. Create API token redacts plaintext in audit log while keeping token_prefix.
	createdTok, err := uc.CreateAPIToken(ctx, actor, auth.CreateAPITokenInput{
		TenantID: "t1", Name: "ci-key",
	})
	if err != nil {
		t.Fatalf("create api token: %v", err)
	}
	tokAudits, _ := auditSvc.Query(ctx, audit.QueryFilter{Action: "api_token.create"})
	if len(tokAudits) != 1 {
		t.Fatalf("expected 1 token audit row, got %d", len(tokAudits))
	}
	if strings.Contains(tokAudits[0].AfterSummary, createdTok.Plaintext) {
		t.Fatalf("api token plaintext leaked into audit log: %s", tokAudits[0].AfterSummary)
	}
	if !strings.Contains(tokAudits[0].AfterSummary, createdTok.Token.TokenPrefix) {
		t.Fatalf("expected token_prefix in audit summary: %s", tokAudits[0].AfterSummary)
	}
}
