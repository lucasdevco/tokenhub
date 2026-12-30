package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lucasdevco/tokenhub/internal/audit"
	"github.com/lucasdevco/tokenhub/internal/auth"
	"github.com/lucasdevco/tokenhub/internal/billing"
	"github.com/lucasdevco/tokenhub/internal/infra/cache"
	"github.com/lucasdevco/tokenhub/internal/infra/db"
	"github.com/lucasdevco/tokenhub/internal/infra/db/sqlite"
	"github.com/lucasdevco/tokenhub/internal/routing"
	"github.com/lucasdevco/tokenhub/internal/usecase/adminops"
	"github.com/lucasdevco/tokenhub/internal/usecase/commerce"
)

type testAuthAuditAdapter struct{ svc *audit.Service }

func (a testAuthAuditAdapter) Record(ctx context.Context, ev auth.AuditEvent) error {
	_, _, err := a.svc.Record(ctx, toTestAuditEvent(ev))
	return err
}

func (a testAuthAuditAdapter) RecordTx(ctx context.Context, tx db.Tx, ev auth.AuditEvent) error {
	_, err := a.svc.RecordTx(ctx, tx, toTestAuditEvent(ev))
	return err
}

func toTestAuditEvent(ev auth.AuditEvent) audit.Event {
	return audit.Event{
		Actor: audit.Actor{
			Type: ev.Actor.Type, ID: ev.Actor.ID, TenantID: ev.Actor.TenantID,
			Role: ev.Actor.Role, SessionID: ev.Actor.SessionID,
			ClientIP: ev.Actor.ClientIP, UserAgent: ev.Actor.UserAgent,
		},
		Action: ev.Action, ResourceType: ev.ResourceType, ResourceID: ev.ResourceID,
		After: ev.After, Result: ev.Result, ReasonCode: ev.ReasonCode, HighFrequency: ev.HighFrequency,
	}
}

func TestAdminHTTPAuthRBACAuditAndCommerceFlow(t *testing.T) {
	now := time.Date(2026, 12, 30, 16, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	ctx := context.Background()

	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "admin-http.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = store.Close() }()

	auditSvc, _ := audit.NewService(store, audit.Options{Now: nowFn})
	authSvc, _ := auth.NewService(store, auth.ServiceOptions{
		JWTSecret: "synthetic-http-admin-jwt-secret-32b!",
		Audit:     testAuthAuditAdapter{svc: auditSvc},
		Now:       nowFn,
	})
	routingRepo, _ := routing.NewRepository(store)
	billingSvc, _ := billing.NewService(store, billing.ServiceOptions{Now: nowFn})
	adminOpsUC, _ := adminops.New(adminops.Options{
		Store:       store,
		RoutingRepo: routingRepo,
		BillingSvc:  billingSvc,
		AuthSvc:     authSvc,
		AuditSvc:    auditSvc,
		Bus:         cache.NewEventBus(),
	})
	whSecret := "whsec_synthetic_admin_test"
	commerceUC, _ := commerce.New(commerce.Options{
		Store:          store,
		BillingSvc:     billingSvc,
		AuditSvc:       auditSvc,
		WebhookSecrets: map[string]string{"stripe": whSecret},
		Now:            nowFn,
	})

	h, err := NewHandler(Options{
		Auth:     authSvc,
		AdminOps: adminOpsUC,
		Commerce: commerceUC,
		Routing:  routingRepo,
		Billing:  billingSvc,
		Audit:    auditSvc,
	})
	if err != nil {
		t.Fatalf("new handler: %v", err)
	}

	_, _ = authSvc.CreateUser(ctx, auth.CreateUserInput{
		TenantID: "default", Username: "admin", Password: "synthetic-admin-pass", Role: auth.RoleSuperAdmin,
	})
	_, _ = authSvc.CreateUser(ctx, auth.CreateUserInput{
		TenantID: "t1", Username: "member1", Password: "synthetic-member-pass", Role: auth.RoleMember,
	})

	doReq := func(method, path, token string, body any, headers map[string]string) *httptest.ResponseRecorder {
		var raw []byte
		if s, ok := body.([]byte); ok {
			raw = s
		} else if body != nil {
			raw, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}

	// 1. Member login -> forbidden on POST /api/admin/channels (403 + audited).
	rr := doReq("POST", "/api/auth/login", "", map[string]string{"username": "member1", "password": "synthetic-member-pass"}, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("member login: %d %s", rr.Code, rr.Body.String())
	}
	var memberLogin auth.SessionToken
	_ = json.Unmarshal(rr.Body.Bytes(), &memberLogin)

	rr = doReq("POST", "/api/admin/channels", memberLogin.Token, map[string]any{
		"id": "ch-1", "base_url": "https://upstream.test", "models": []string{"gpt-4o"}, "enabled": true,
	}, nil)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for member channel upsert, got %d", rr.Code)
	}

	// 2. Super admin login -> upsert channel, create token, adjust wallet, read audit.
	rr = doReq("POST", "/api/auth/login", "", map[string]string{"username": "admin", "password": "synthetic-admin-pass"}, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("admin login: %d %s", rr.Code, rr.Body.String())
	}
	var adminLogin auth.SessionToken
	_ = json.Unmarshal(rr.Body.Bytes(), &adminLogin)

	rr = doReq("POST", "/api/admin/channels", adminLogin.Token, map[string]any{
		"id": "ch-1", "name": "openai", "format": "openai_chat", "base_url": "https://upstream.test",
		"models": []string{"gpt-4o"}, "enabled": true,
	}, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("admin channel upsert: %d %s", rr.Code, rr.Body.String())
	}

	rr = doReq("POST", "/api/admin/tokens", adminLogin.Token, map[string]any{
		"tenant_id": "t1", "name": "ci",
	}, nil)
	if rr.Code != http.StatusCreated {
		t.Fatalf("admin create token: %d %s", rr.Code, rr.Body.String())
	}

	rr = doReq("POST", "/api/admin/wallets/t1/adjust", adminLogin.Token, map[string]any{
		"delta_units": 2_000_000_000, "reason": "initial credit",
	}, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("admin wallet adjust: %d %s", rr.Code, rr.Body.String())
	}

	// 3. Commerce order + idempotent webhook replay.
	rr = doReq("POST", "/api/commerce/orders", memberLogin.Token, map[string]any{
		"tenant_id": "t1", "payment_provider": "stripe", "external_order_id": "ord-ext-99",
		"order_type": "wallet_topup", "amount_units": 3_000_000_000,
	}, nil)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create order: %d %s", rr.Code, rr.Body.String())
	}

	whBody := []byte(`{"external_order_id":"ord-ext-99"}`)
	sig := commerce.ComputeWebhookSignature(whSecret, whBody)
	rr1 := doReq("POST", "/api/commerce/webhooks/stripe", "", whBody, map[string]string{"X-Webhook-Signature": sig})
	rr2 := doReq("POST", "/api/commerce/webhooks/stripe", "", whBody, map[string]string{"X-Webhook-Signature": sig})
	if rr1.Code != http.StatusOK || rr2.Code != http.StatusOK {
		t.Fatalf("webhooks failed: %d / %d", rr1.Code, rr2.Code)
	}
	rr = doReq("GET", "/api/admin/wallets/t1", adminLogin.Token, nil, nil)
	var wallet billing.Wallet
	_ = json.Unmarshal(rr.Body.Bytes(), &wallet)
	if wallet.BalanceUnits != 5_000_000_000 {
		t.Fatalf("expected 5 USD units (2 adjust + 3 topup once), got %d", wallet.BalanceUnits)
	}

	// 4. Audit query shows denied 403 + mutations, and DELETE /api/admin/audit is not allowed.
	rr = doReq("GET", "/api/admin/audit?result=denied", adminLogin.Token, nil, nil)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "rbac.authorize") {
		t.Fatalf("expected denied rbac audit log: %d %s", rr.Code, rr.Body.String())
	}
	rr = doReq("DELETE", "/api/admin/audit", adminLogin.Token, nil, nil)
	if rr.Code == http.StatusOK {
		t.Fatalf("audit endpoint must be read-only, got %d", rr.Code)
	}
}

func TestFirstRunSetupEndpoints(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "setup.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer store.Close()

	auditSvc, _ := audit.NewService(store, audit.Options{})
	authSvc, err := auth.NewService(store, auth.ServiceOptions{
		JWTSecret: "synthetic-setup-jwt-secret-32-bytes!",
		Audit:     testAuthAuditAdapter{svc: auditSvc},
	})
	if err != nil {
		t.Fatalf("auth service: %v", err)
	}
	routingRepo, _ := routing.NewRepository(store)
	billingSvc, _ := billing.NewService(store, billing.ServiceOptions{InstanceID: "setup-test"})
	adminOps, _ := adminops.New(adminops.Options{
		Store:       store,
		RoutingRepo: routingRepo,
		BillingSvc:  billingSvc,
		AuthSvc:     authSvc,
		AuditSvc:    auditSvc,
	})
	h, err := NewHandler(Options{
		Auth:     authSvc,
		AdminOps: adminOps,
		Routing:  routingRepo,
		Billing:  billingSvc,
		Audit:    auditSvc,
	})
	if err != nil {
		t.Fatalf("new handler: %v", err)
	}

	// 1. Initially uninitialized.
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/auth/setup", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"initialized":false`) {
		t.Fatalf("GET /api/auth/setup: status=%d body=%s", rr.Code, rr.Body.String())
	}

	// 2. First POST /api/auth/setup creates super_admin and returns a usable JWT.
	setupReq := httptest.NewRequest(http.MethodPost, "/api/auth/setup", strings.NewReader(`{"username":"initadmin","password":"synthetic-password"}`))
	setupReq.Header.Set("Content-Type", "application/json")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, setupReq)
	if rr.Code != http.StatusCreated {
		t.Fatalf("POST /api/auth/setup: status=%d body=%s", rr.Code, rr.Body.String())
	}
	var st auth.SessionToken
	if err := json.Unmarshal(rr.Body.Bytes(), &st); err != nil || st.Token == "" {
		t.Fatalf("decode setup response: %v body=%s", err, rr.Body.String())
	}

	// 3. Token can immediately access /api/admin/channels.
	chReq := httptest.NewRequest(http.MethodGet, "/api/admin/channels", nil)
	chReq.Header.Set("Authorization", "Bearer "+st.Token)
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, chReq)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/admin/channels with setup token: status=%d body=%s", rr.Code, rr.Body.String())
	}

	// 4. GET now reports initialized: true, and second POST returns 409 Conflict.
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/auth/setup", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"initialized":true`) {
		t.Fatalf("GET /api/auth/setup after init: status=%d body=%s", rr.Code, rr.Body.String())
	}

	setupReq2 := httptest.NewRequest(http.MethodPost, "/api/auth/setup", strings.NewReader(`{"username":"other","password":"synthetic-password-2"}`))
	setupReq2.Header.Set("Content-Type", "application/json")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, setupReq2)
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 on second setup, got %d body=%s", rr.Code, rr.Body.String())
	}
}
