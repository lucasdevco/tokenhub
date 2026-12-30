package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lucasdevco/tokenhub/internal/infra/db"
	"github.com/lucasdevco/tokenhub/internal/infra/db/sqlite"
)

type memAuditRecorder struct {
	mu     sync.Mutex
	events []AuditEvent
}

func (m *memAuditRecorder) Record(_ context.Context, ev AuditEvent) error {
	m.mu.Lock()
	m.events = append(m.events, ev)
	m.mu.Unlock()
	return nil
}

func (m *memAuditRecorder) RecordTx(_ context.Context, _ db.Tx, ev AuditEvent) error {
	return m.Record(context.Background(), ev)
}

func (m *memAuditRecorder) deniedBy(actorID string) []AuditEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []AuditEvent
	for _, ev := range m.events {
		if ev.Actor.ID == actorID && ev.Result == AuditResultDenied {
			out = append(out, ev)
		}
	}
	return out
}

func openTestAuthEnv(t *testing.T, nowFn func() time.Time) (*db.Store, *memAuditRecorder, *Service) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "auth.db")
	store, err := sqlite.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	auditRec := &memAuditRecorder{}
	authSvc, err := NewService(store, ServiceOptions{
		JWTSecret: "synthetic-test-jwt-secret-32-bytes!!",
		Audit:     auditRec,
		Now:       nowFn,
	})
	if err != nil {
		t.Fatalf("new auth: %v", err)
	}
	return store, auditRec, authSvc
}

func TestAPITokenLifecycleAndRestrictions(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	store, _, svc := openTestAuthEnv(t, func() time.Time { return now })
	ctx := context.Background()

	var created CreatedAPIToken
	err := store.InTx(ctx, func(tx db.Tx) error {
		var txErr error
		created, txErr = svc.CreateAPITokenTx(ctx, tx, CreateAPITokenInput{
			TenantID:      "t-alpha",
			UserID:        "u-1",
			Name:          "prod-key",
			GroupID:       "vip",
			AllowedModels: []string{"gpt-4o"},
			AllowedIPs:    []string{"10.0.0.0/8", "192.0.2.5"},
			ExpiresAt:     now.Add(1 * time.Hour).UnixMilli(),
		})
		return txErr
	})
	if err != nil {
		t.Fatalf("create api token: %v", err)
	}
	if created.Plaintext == "" || created.Token.TokenPrefix == "" {
		t.Fatalf("expected plaintext and prefix: %+v", created)
	}

	// Valid request.
	p, err := svc.AuthenticateAPIToken(ctx, created.Plaintext, "10.1.2.3:54321", "gpt-4o")
	if err != nil {
		t.Fatalf("authenticate valid token: %v", err)
	}
	if p.TenantID != "t-alpha" || p.GroupID != "vip" {
		t.Fatalf("unexpected principal: %+v", p)
	}

	// Disallowed IP.
	if _, err := svc.AuthenticateAPIToken(ctx, created.Plaintext, "198.51.100.9", "gpt-4o"); !errors.Is(err, ErrIPNotAllowed) {
		t.Fatalf("expected ErrIPNotAllowed, got %v", err)
	}
	// Disallowed model.
	if _, err := svc.AuthenticateAPIToken(ctx, created.Plaintext, "192.0.2.5", "claude-3-5-sonnet"); !errors.Is(err, ErrModelNotAllowed) {
		t.Fatalf("expected ErrModelNotAllowed, got %v", err)
	}
	// Wrong token.
	if _, err := svc.AuthenticateAPIToken(ctx, "th_live_wrong", "192.0.2.5", "gpt-4o"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}

	// Expired token.
	now = now.Add(2 * time.Hour)
	if _, err := svc.AuthenticateAPIToken(ctx, created.Plaintext, "192.0.2.5", "gpt-4o"); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("expected ErrTokenExpired, got %v", err)
	}

	// Revoked token.
	now = now.Add(-90 * time.Minute)
	if err := store.InTx(ctx, func(tx db.Tx) error {
		ok, txErr := svc.RevokeAPITokenTx(ctx, tx, created.Token.ID)
		if txErr == nil && !ok {
			t.Fatal("expected revoke to affect 1 row")
		}
		return txErr
	}); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := svc.AuthenticateAPIToken(ctx, created.Plaintext, "192.0.2.5", "gpt-4o"); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("expected ErrTokenRevoked, got %v", err)
	}
}

func TestPasswordSessionReauthAndRevoke(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	_, _, svc := openTestAuthEnv(t, func() time.Time { return now })
	ctx := context.Background()

	if _, err := svc.CreateUser(ctx, CreateUserInput{
		TenantID: "default", Username: "alice", Password: "synthetic-pass-123", Role: RoleSuperAdmin,
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}

	if _, err := svc.AuthenticatePassword(ctx, "alice", "wrong-pass", "127.0.0.1", "test"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("expected ErrInvalidCredentials, got %v", err)
	}

	st, err := svc.AuthenticatePassword(ctx, "alice", "synthetic-pass-123", "127.0.0.1", "test")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if _, err := svc.AuthenticateSession(ctx, st.Token); err != nil {
		t.Fatalf("authenticate session: %v", err)
	}
	if err := svc.RequireRecentReauth(ctx, st.Session.ID, 5*time.Minute); err != nil {
		t.Fatalf("expected fresh reauth: %v", err)
	}

	// Age past reauth window -> rejected until ReauthenticatePassword.
	now = now.Add(6 * time.Minute)
	if err := svc.RequireRecentReauth(ctx, st.Session.ID, 5*time.Minute); !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("expected ErrReauthRequired, got %v", err)
	}
	if err := svc.ReauthenticatePassword(ctx, st.Session.ID, "synthetic-pass-123"); err != nil {
		t.Fatalf("reauth: %v", err)
	}
	if err := svc.RequireRecentReauth(ctx, st.Session.ID, 5*time.Minute); err != nil {
		t.Fatalf("expected fresh reauth after password confirm: %v", err)
	}

	// Revoke session -> JWT immediately rejected.
	if err := svc.RevokeSession(ctx, st.Session.ID); err != nil {
		t.Fatalf("revoke session: %v", err)
	}
	if _, err := svc.AuthenticateSession(ctx, st.Token); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized after revoke, got %v", err)
	}
}

func TestOAuthPKCEAndAntiReplay(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	_, _, svc := openTestAuthEnv(t, func() time.Time { return now })
	ctx := context.Background()

	begin, err := svc.BeginOAuth(ctx, "github", "https://example.test/callback")
	if err != nil {
		t.Fatalf("begin oauth: %v", err)
	}

	// Wrong verifier fails and consumes the challenge.
	_, err = svc.CompleteOAuth(ctx, CompleteOAuthInput{
		Provider: "github", State: begin.State, CodeVerifier: "wrong", Nonce: begin.Nonce,
		Subject: "gh-100", Email: "u@example.test", TenantID: "t1",
	})
	if !errors.Is(err, ErrChallengeInvalid) {
		t.Fatalf("expected ErrChallengeInvalid for wrong verifier, got %v", err)
	}

	// Fresh flow succeeds once, then replay is rejected.
	begin2, err := svc.BeginOAuth(ctx, "github", "https://example.test/callback")
	if err != nil {
		t.Fatalf("begin oauth 2: %v", err)
	}
	st, err := svc.CompleteOAuth(ctx, CompleteOAuthInput{
		Provider: "github", State: begin2.State, CodeVerifier: begin2.CodeVerifier, Nonce: begin2.Nonce,
		Subject: "gh-100", Email: "u@example.test", TenantID: "t1",
	})
	if err != nil {
		t.Fatalf("complete oauth: %v", err)
	}
	if st.Token == "" || st.Session.TenantID != "t1" {
		t.Fatalf("unexpected oauth session: %+v", st)
	}

	// Replay same state -> rejected.
	if _, err := svc.CompleteOAuth(ctx, CompleteOAuthInput{
		Provider: "github", State: begin2.State, CodeVerifier: begin2.CodeVerifier, Nonce: begin2.Nonce,
		Subject: "gh-100", Email: "u@example.test", TenantID: "t1",
	}); !errors.Is(err, ErrChallengeInvalid) {
		t.Fatalf("expected ErrChallengeInvalid on state replay, got %v", err)
	}
}

func TestPasskeySignCountAndAntiReplay(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	store, _, svc := openTestAuthEnv(t, func() time.Time { return now })
	ctx := context.Background()

	u, err := svc.CreateUser(ctx, CreateUserInput{
		TenantID: "t1", Username: "bob", Password: "synthetic-pass-456", Role: RoleMember,
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	privKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen ecdsa: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&privKey.PublicKey)
	if err != nil {
		t.Fatalf("marshal pub: %v", err)
	}
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))

	regChal, err := svc.BeginPasskeyChallenge(ctx, u.ID, "register")
	if err != nil {
		t.Fatalf("begin register challenge: %v", err)
	}
	err = store.InTx(ctx, func(tx db.Tx) error {
		return svc.RegisterPasskeyTx(ctx, tx, RegisterPasskeyInput{
			ChallengeID: regChal.ChallengeID, UserID: u.ID, CredentialID: "cred-1",
			Name: "yubikey", PublicKeyPEM: pubPEM, SignCount: 1,
		})
	})
	if err != nil {
		t.Fatalf("register passkey: %v", err)
	}

	// Valid assertion with strictly increasing sign_count (2 > 1).
	authChal, err := svc.BeginPasskeyChallenge(ctx, u.ID, "login")
	if err != nil {
		t.Fatalf("begin login challenge: %v", err)
	}
	digest := sha256.Sum256([]byte(authChal.Challenge))
	sig, err := ecdsa.SignASN1(rand.Reader, privKey, digest[:])
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	sigB64 := base64.RawURLEncoding.EncodeToString(sig)

	st, err := svc.VerifyPasskeyAssertion(ctx, VerifyPasskeyInput{
		ChallengeID: authChal.ChallengeID, CredentialID: "cred-1", SignatureB64: sigB64, NewSignCount: 2,
	})
	if err != nil {
		t.Fatalf("verify passkey: %v", err)
	}
	if st.Session.UserID != u.ID {
		t.Fatalf("unexpected user: %+v", st.Session)
	}

	// Replaying the same challenge must fail.
	if _, err := svc.VerifyPasskeyAssertion(ctx, VerifyPasskeyInput{
		ChallengeID: authChal.ChallengeID, CredentialID: "cred-1", SignatureB64: sigB64, NewSignCount: 3,
	}); !errors.Is(err, ErrChallengeInvalid) {
		t.Fatalf("expected ErrChallengeInvalid on replay, got %v", err)
	}

	// Cloned authenticator (non-increasing sign_count 2 <= 2) must fail.
	authChal2, err := svc.BeginPasskeyChallenge(ctx, u.ID, "login")
	if err != nil {
		t.Fatalf("begin login challenge 2: %v", err)
	}
	digest2 := sha256.Sum256([]byte(authChal2.Challenge))
	sig2, _ := ecdsa.SignASN1(rand.Reader, privKey, digest2[:])
	if _, err := svc.VerifyPasskeyAssertion(ctx, VerifyPasskeyInput{
		ChallengeID: authChal2.ChallengeID, CredentialID: "cred-1",
		SignatureB64: base64.RawURLEncoding.EncodeToString(sig2), NewSignCount: 2,
	}); !errors.Is(err, ErrPasskeySignCount) {
		t.Fatalf("expected ErrPasskeySignCount, got %v", err)
	}
}

func TestRBACTenantIsolationAndAuditDenial(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	store, auditSvc, svc := openTestAuthEnv(t, func() time.Time { return now })
	ctx := context.Background()

	member := Actor{Type: "user", ID: "u-mem", TenantID: "t1", Role: RoleMember}
	if err := svc.Authorize(ctx, member, "tokens:write", "t1"); err != nil {
		t.Fatalf("member should write own tenant tokens: %v", err)
	}
	// Cross-tenant denied.
	if err := svc.Authorize(ctx, member, "tokens:write", "t2"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for cross-tenant access, got %v", err)
	}
	// Admin permission denied.
	if err := svc.Authorize(ctx, member, "channels:write", "t1"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for channels:write, got %v", err)
	}

	// Verify denials were recorded via AuditRecorder.
	rows := auditSvc.deniedBy("u-mem")
	if len(rows) != 2 {
		t.Fatalf("expected 2 denied audit rows, got %d", len(rows))
	}

	// Dynamic RBAC policy override + ReloadRBAC.
	err := store.InTx(ctx, func(tx db.Tx) error {
		return svc.UpsertRBACPolicyTx(ctx, tx, "ops", []string{"channels:read", "channels:write"})
	})
	if err != nil {
		t.Fatalf("upsert rbac: %v", err)
	}
	if _, err := svc.ReloadRBAC(ctx); err != nil {
		t.Fatalf("reload rbac: %v", err)
	}
	opsActor := Actor{Type: "user", ID: "u-ops", TenantID: "t1", Role: "ops"}
	if err := svc.Authorize(ctx, opsActor, "channels:write", "t1"); err != nil {
		t.Fatalf("ops role should now have channels:write: %v", err)
	}
}

func TestBootstrapInitialAdminOnce(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	_, _, svc := openTestAuthEnv(t, func() time.Time { return now })
	ctx := context.Background()

	hasUsers, err := svc.HasUsers(ctx)
	if err != nil || hasUsers {
		t.Fatalf("expected empty user table initially, hasUsers=%v err=%v", hasUsers, err)
	}

	st, err := svc.BootstrapInitialAdmin(ctx, "default", "rootadmin", "synthetic-init-pass", "127.0.0.1", "test")
	if err != nil {
		t.Fatalf("BootstrapInitialAdmin failed: %v", err)
	}
	if st.Token == "" || st.Session.Role != RoleSuperAdmin {
		t.Fatalf("unexpected bootstrap session: %+v", st)
	}

	hasUsers, err = svc.HasUsers(ctx)
	if err != nil || !hasUsers {
		t.Fatalf("expected HasUsers=true after bootstrap, hasUsers=%v err=%v", hasUsers, err)
	}

	if _, err := svc.BootstrapInitialAdmin(ctx, "default", "second", "synthetic-pass-2", "127.0.0.1", "test"); !errors.Is(err, ErrAlreadyInitialized) {
		t.Fatalf("expected ErrAlreadyInitialized on second bootstrap, got %v", err)
	}
}
