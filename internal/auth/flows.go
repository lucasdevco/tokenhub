package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	pgstore "github.com/lucasdevco/tokenhub/internal/auth/internal/store/postgres"
	sqlitestore "github.com/lucasdevco/tokenhub/internal/auth/internal/store/sqlite"
	"github.com/lucasdevco/tokenhub/internal/infra/db"
)

const (
	challengeKindOAuth   = "oauth_pkce"
	challengeKindPasskey = "passkey"
)

// --- OAuth / OIDC PKCE + Nonce ---

type BeginOAuthResult struct {
	State         string `json:"state"`
	Nonce         string `json:"nonce"`
	CodeVerifier  string `json:"code_verifier"`
	CodeChallenge string `json:"code_challenge"`
	ExpiresAt     int64  `json:"expires_at"`
}

type oauthChallengePayload struct {
	Provider      string `json:"provider"`
	RedirectURI   string `json:"redirect_uri"`
	Nonce         string `json:"nonce"`
	CodeChallenge string `json:"code_challenge"`
}

type CompleteOAuthInput struct {
	Provider     string `json:"provider"`
	State        string `json:"state"`
	CodeVerifier string `json:"code_verifier"`
	Nonce        string `json:"nonce"`
	Subject      string `json:"subject"`
	Email        string `json:"email"`
	TenantID     string `json:"tenant_id"`
	ClientIP     string `json:"-"`
	UserAgent    string `json:"-"`
}

func (s *Service) BeginOAuth(ctx context.Context, provider, redirectURI string) (BeginOAuthResult, error) {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return BeginOAuthResult{}, errors.New("auth: oauth provider is required")
	}
	state := randomURLToken(24)
	nonce := randomURLToken(24)
	verifier := randomURLToken(32)
	challenge := pkceS256(verifier)
	nowMs := s.now().UTC().UnixMilli()
	expMs := s.now().UTC().Add(10 * time.Minute).UnixMilli()
	payload, err := json.Marshal(oauthChallengePayload{
		Provider:      provider,
		RedirectURI:   strings.TrimSpace(redirectURI),
		Nonce:         nonce,
		CodeChallenge: challenge,
	})
	if err != nil {
		return BeginOAuthResult{}, err
	}
	err = s.store.InTx(ctx, func(tx db.Tx) error {
		return s.insertChallengeTx(ctx, tx, state, challengeKindOAuth, "", string(payload), expMs, nowMs)
	})
	if err != nil {
		return BeginOAuthResult{}, err
	}
	return BeginOAuthResult{
		State:         state,
		Nonce:         nonce,
		CodeVerifier:  verifier,
		CodeChallenge: challenge,
		ExpiresAt:     expMs,
	}, nil
}

func (s *Service) CompleteOAuth(ctx context.Context, in CompleteOAuthInput) (SessionToken, error) {
	if strings.TrimSpace(in.Provider) == "" || strings.TrimSpace(in.State) == "" || strings.TrimSpace(in.Subject) == "" {
		return SessionToken{}, ErrChallengeInvalid
	}
	nowMs := s.now().UTC().UnixMilli()
	var tok SessionToken

	err := s.store.InTx(ctx, func(tx db.Tx) error {
		payloadJSON, _, err := s.consumeChallengeTx(ctx, tx, in.State, challengeKindOAuth, nowMs)
		if err != nil {
			return err
		}
		var stored oauthChallengePayload
		if err := json.Unmarshal([]byte(payloadJSON), &stored); err != nil {
			return ErrChallengeInvalid
		}
		if stored.Provider != strings.TrimSpace(in.Provider) ||
			subtle.ConstantTimeCompare([]byte(stored.Nonce), []byte(strings.TrimSpace(in.Nonce))) != 1 ||
			subtle.ConstantTimeCompare([]byte(stored.CodeChallenge), []byte(pkceS256(in.CodeVerifier))) != 1 {
			return ErrChallengeInvalid
		}

		user, err := s.resolveOrCreateOAuthUserTx(ctx, tx, in, nowMs)
		if err != nil {
			return err
		}
		tok, err = s.createSessionTx(ctx, tx, user, in.ClientIP, in.UserAgent)
		if err != nil {
			return err
		}
		if s.auditSvc != nil {
			err = s.auditSvc.RecordTx(ctx, tx, AuditEvent{
				Actor:        Actor{Type: "user", ID: user.ID, TenantID: user.TenantID, Role: user.Role, SessionID: tok.Session.ID, ClientIP: in.ClientIP, UserAgent: in.UserAgent},
				Action:       "auth.oauth.complete",
				ResourceType: "session",
				ResourceID:   tok.Session.ID,
				After:        map[string]any{"provider": in.Provider, "subject": in.Subject},
				Result:       AuditResultSuccess,
			})
		}
		return err
	})
	if err != nil {
		s.auditAuthEvent(ctx, Actor{Type: "anonymous", ID: in.Subject, ClientIP: in.ClientIP, UserAgent: in.UserAgent},
			"auth.oauth.complete", "oauth", in.Provider, AuditResultFailure, "challenge_invalid", true)
		return SessionToken{}, err
	}
	return tok, nil
}

func (s *Service) resolveOrCreateOAuthUserTx(ctx context.Context, tx db.Tx, in CompleteOAuthInput, nowMs int64) (User, error) {
	var userID string
	var lookupErr error
	if tx.Dialect() == db.DialectPostgres {
		r, err := s.pg.WithTx(tx.SQLTx()).GetOAuthIdentity(ctx, pgstore.GetOAuthIdentityParams{
			Provider: in.Provider, Subject: in.Subject,
		})
		lookupErr = err
		if err == nil {
			userID = r.UserID
		}
	} else {
		r, err := s.sq.WithTx(tx.SQLTx()).GetOAuthIdentity(ctx, sqlitestore.GetOAuthIdentityParams{
			Provider: in.Provider, Subject: in.Subject,
		})
		lookupErr = err
		if err == nil {
			userID = r.UserID
		}
	}
	if lookupErr == nil {
		return s.getUserByIDTx(ctx, tx, userID)
	}
	if !isNoRows(lookupErr) {
		return User{}, lookupErr
	}
	tenantID := strings.TrimSpace(in.TenantID)
	if tenantID == "" {
		tenantID = "default"
	}
	username := fmt.Sprintf("%s_%s", in.Provider, in.Subject)
	user, err := s.CreateUserTx(ctx, tx, CreateUserInput{
		TenantID: tenantID,
		Username: username,
		Email:    in.Email,
		Role:     RoleMember,
	})
	if err != nil {
		return User{}, err
	}
	id := "oid_" + uuid.NewString()
	if tx.Dialect() == db.DialectPostgres {
		err = s.pg.WithTx(tx.SQLTx()).InsertOAuthIdentity(ctx, pgstore.InsertOAuthIdentityParams{
			ID: id, Provider: in.Provider, Subject: in.Subject, UserID: user.ID,
			Email: in.Email, CreatedAt: nowMs, UpdatedAt: nowMs,
		})
	} else {
		err = s.sq.WithTx(tx.SQLTx()).InsertOAuthIdentity(ctx, sqlitestore.InsertOAuthIdentityParams{
			ID: id, Provider: in.Provider, Subject: in.Subject, UserID: user.ID,
			Email: in.Email, CreatedAt: nowMs, UpdatedAt: nowMs,
		})
	}
	return user, err
}

// --- Passkey / WebAuthn ECDSA P-256 ---

type PasskeyChallenge struct {
	ChallengeID string `json:"challenge_id"`
	Challenge   string `json:"challenge"`
	ExpiresAt   int64  `json:"expires_at"`
}

type passkeyChallengePayload struct {
	Challenge string `json:"challenge"`
	Purpose   string `json:"purpose"`
}

type RegisterPasskeyInput struct {
	ChallengeID  string `json:"challenge_id"`
	UserID       string `json:"user_id"`
	CredentialID string `json:"credential_id"`
	Name         string `json:"name"`
	PublicKeyPEM string `json:"public_key_pem"`
	SignCount    int64  `json:"sign_count"`
}

type VerifyPasskeyInput struct {
	ChallengeID  string `json:"challenge_id"`
	CredentialID string `json:"credential_id"`
	SignatureB64 string `json:"signature_b64"`
	NewSignCount int64  `json:"new_sign_count"`
	ClientIP     string `json:"-"`
	UserAgent    string `json:"-"`
}

func (s *Service) BeginPasskeyChallenge(ctx context.Context, userID, purpose string) (PasskeyChallenge, error) {
	id := "chk_" + uuid.NewString()
	challenge := randomURLToken(32)
	nowMs := s.now().UTC().UnixMilli()
	expMs := s.now().UTC().Add(5 * time.Minute).UnixMilli()
	payload, err := json.Marshal(passkeyChallengePayload{
		Challenge: challenge,
		Purpose:   strings.TrimSpace(purpose),
	})
	if err != nil {
		return PasskeyChallenge{}, err
	}
	err = s.store.InTx(ctx, func(tx db.Tx) error {
		return s.insertChallengeTx(ctx, tx, id, challengeKindPasskey, strings.TrimSpace(userID), string(payload), expMs, nowMs)
	})
	if err != nil {
		return PasskeyChallenge{}, err
	}
	return PasskeyChallenge{ChallengeID: id, Challenge: challenge, ExpiresAt: expMs}, nil
}

func (s *Service) RegisterPasskeyTx(ctx context.Context, tx db.Tx, in RegisterPasskeyInput) error {
	if strings.TrimSpace(in.CredentialID) == "" || strings.TrimSpace(in.UserID) == "" {
		return errors.New("auth: credential_id and user_id are required")
	}
	if _, err := parseECDSAPublicKeyPEM(in.PublicKeyPEM); err != nil {
		return err
	}
	nowMs := s.now().UTC().UnixMilli()
	if _, _, err := s.consumeChallengeTx(ctx, tx, in.ChallengeID, challengeKindPasskey, nowMs); err != nil {
		return err
	}
	if tx.Dialect() == db.DialectPostgres {
		return s.pg.WithTx(tx.SQLTx()).InsertPasskey(ctx, pgstore.InsertPasskeyParams{
			CredentialID: in.CredentialID, UserID: in.UserID, Name: in.Name,
			PublicKeyPem: in.PublicKeyPEM, SignCount: in.SignCount,
			CreatedAt: nowMs, UpdatedAt: nowMs,
		})
	}
	return s.sq.WithTx(tx.SQLTx()).InsertPasskey(ctx, sqlitestore.InsertPasskeyParams{
		CredentialID: in.CredentialID, UserID: in.UserID, Name: in.Name,
		PublicKeyPem: in.PublicKeyPEM, SignCount: in.SignCount,
		CreatedAt: nowMs, UpdatedAt: nowMs,
	})
}

func (s *Service) VerifyPasskeyAssertion(ctx context.Context, in VerifyPasskeyInput) (SessionToken, error) {
	sigBytes, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(in.SignatureB64))
	if err != nil {
		sigBytes, err = base64.StdEncoding.DecodeString(strings.TrimSpace(in.SignatureB64))
		if err != nil {
			return SessionToken{}, ErrInvalidCredentials
		}
	}
	nowMs := s.now().UTC().UnixMilli()
	var tok SessionToken

	err = s.store.InTx(ctx, func(tx db.Tx) error {
		payloadJSON, _, err := s.consumeChallengeTx(ctx, tx, in.ChallengeID, challengeKindPasskey, nowMs)
		if err != nil {
			return err
		}
		var stored passkeyChallengePayload
		if err := json.Unmarshal([]byte(payloadJSON), &stored); err != nil {
			return ErrChallengeInvalid
		}

		var userID, pubPEM string
		if tx.Dialect() == db.DialectPostgres {
			r, qErr := s.pg.WithTx(tx.SQLTx()).GetPasskeyByCredentialID(ctx, in.CredentialID)
			if qErr != nil {
				return ErrInvalidCredentials
			}
			userID, pubPEM = r.UserID, r.PublicKeyPem
		} else {
			r, qErr := s.sq.WithTx(tx.SQLTx()).GetPasskeyByCredentialID(ctx, in.CredentialID)
			if qErr != nil {
				return ErrInvalidCredentials
			}
			userID, pubPEM = r.UserID, r.PublicKeyPem
		}

		pubKey, err := parseECDSAPublicKeyPEM(pubPEM)
		if err != nil {
			return ErrInvalidCredentials
		}
		digest := sha256.Sum256([]byte(stored.Challenge))
		if !ecdsa.VerifyASN1(pubKey, digest[:], sigBytes) {
			return ErrInvalidCredentials
		}

		var updated int64
		if tx.Dialect() == db.DialectPostgres {
			updated, err = s.pg.WithTx(tx.SQLTx()).UpdatePasskeySignCount(ctx, pgstore.UpdatePasskeySignCountParams{
				NewSignCount: in.NewSignCount, UpdatedAt: nowMs, CredentialID: in.CredentialID,
			})
		} else {
			updated, err = s.sq.WithTx(tx.SQLTx()).UpdatePasskeySignCount(ctx, sqlitestore.UpdatePasskeySignCountParams{
				NewSignCount: in.NewSignCount, UpdatedAt: nowMs, CredentialID: in.CredentialID,
			})
		}
		if err != nil {
			return err
		}
		if updated == 0 {
			return ErrPasskeySignCount
		}

		user, err := s.getUserByIDTx(ctx, tx, userID)
		if err != nil || !user.Enabled {
			return ErrUnauthorized
		}
		tok, err = s.createSessionTx(ctx, tx, user, in.ClientIP, in.UserAgent)
		if err != nil {
			return err
		}
		if s.auditSvc != nil {
			err = s.auditSvc.RecordTx(ctx, tx, AuditEvent{
				Actor:        Actor{Type: "user", ID: user.ID, TenantID: user.TenantID, Role: user.Role, SessionID: tok.Session.ID, ClientIP: in.ClientIP, UserAgent: in.UserAgent},
				Action:       "auth.passkey.verify",
				ResourceType: "passkey",
				ResourceID:   in.CredentialID,
				After:        map[string]any{"sign_count": in.NewSignCount},
				Result:       AuditResultSuccess,
			})
		}
		return err
	})
	if err != nil {
		s.auditAuthEvent(ctx, Actor{Type: "anonymous", ID: in.CredentialID, ClientIP: in.ClientIP, UserAgent: in.UserAgent},
			"auth.passkey.verify", "passkey", in.CredentialID, AuditResultFailure, err.Error(), true)
		return SessionToken{}, err
	}
	return tok, nil
}

// --- Shared challenge & crypto helpers ---

func (s *Service) insertChallengeTx(ctx context.Context, tx db.Tx, id, kind, userID, payloadJSON string, expMs, nowMs int64) error {
	if tx.Dialect() == db.DialectPostgres {
		return s.pg.WithTx(tx.SQLTx()).InsertChallenge(ctx, pgstore.InsertChallengeParams{
			ID: id, Kind: kind, UserID: userID, PayloadJson: payloadJSON, ExpiresAt: expMs, CreatedAt: nowMs,
		})
	}
	return s.sq.WithTx(tx.SQLTx()).InsertChallenge(ctx, sqlitestore.InsertChallengeParams{
		ID: id, Kind: kind, UserID: userID, PayloadJson: payloadJSON, ExpiresAt: expMs, CreatedAt: nowMs,
	})
}

func (s *Service) consumeChallengeTx(ctx context.Context, tx db.Tx, id, kind string, nowMs int64) (string, string, error) {
	var n int64
	var err error
	if tx.Dialect() == db.DialectPostgres {
		n, err = s.pg.WithTx(tx.SQLTx()).ConsumeChallenge(ctx, pgstore.ConsumeChallengeParams{
			ConsumedAt: nowMs, ID: id, Kind: kind, NowMs: nowMs,
		})
	} else {
		n, err = s.sq.WithTx(tx.SQLTx()).ConsumeChallenge(ctx, sqlitestore.ConsumeChallengeParams{
			ConsumedAt: nowMs, ID: id, Kind: kind, NowMs: nowMs,
		})
	}
	if err != nil {
		return "", "", err
	}
	if n == 0 {
		return "", "", ErrChallengeInvalid
	}
	if tx.Dialect() == db.DialectPostgres {
		r, err := s.pg.WithTx(tx.SQLTx()).GetChallengeByID(ctx, id)
		return r.PayloadJson, r.UserID, err
	}
	r, err := s.sq.WithTx(tx.SQLTx()).GetChallengeByID(ctx, id)
	return r.PayloadJson, r.UserID, err
}

func (s *Service) getUserByIDTx(ctx context.Context, tx db.Tx, id string) (User, error) {
	if tx.Dialect() == db.DialectPostgres {
		r, err := s.pg.WithTx(tx.SQLTx()).GetUserByID(ctx, id)
		if err != nil {
			return User{}, err
		}
		return User{ID: r.ID, TenantID: r.TenantID, Username: r.Username, Email: r.Email, PasswordHash: r.PasswordHash, Role: r.Role, Enabled: r.Enabled != 0, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}, nil
	}
	r, err := s.sq.WithTx(tx.SQLTx()).GetUserByID(ctx, id)
	if err != nil {
		return User{}, err
	}
	return User{ID: r.ID, TenantID: r.TenantID, Username: r.Username, Email: r.Email, PasswordHash: r.PasswordHash, Role: r.Role, Enabled: r.Enabled != 0, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}, nil
}

func randomURLToken(numBytes int) string {
	b := make([]byte, numBytes)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func pkceS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func parseECDSAPublicKeyPEM(pemStr string) (*ecdsa.PublicKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, errors.New("auth: invalid public key pem")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("auth: parse public key: %w", err)
	}
	ecPub, ok := pub.(*ecdsa.PublicKey)
	if !ok {
		return nil, errors.New("auth: passkey public key must be ECDSA")
	}
	return ecPub, nil
}
