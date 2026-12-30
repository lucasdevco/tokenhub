// Package auth implements server-side authentication and authorization:
// PBKDF2 password hashing, server-backed HS256 JWT sessions with recent re-auth,
// SHA-256 hashed data-plane API tokens with IP/CIDR and model allowlists,
// OAuth/OIDC PKCE+nonce flows, Passkey ECDSA P-256 assertion verification,
// and atomic-snapshot RBAC with tenant isolation and audit logging.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	pgstore "github.com/lucasdevco/tokenhub/internal/auth/internal/store/postgres"
	sqlitestore "github.com/lucasdevco/tokenhub/internal/auth/internal/store/sqlite"
	"github.com/lucasdevco/tokenhub/internal/infra/db"
)

var (
	ErrUnauthorized       = errors.New("auth: unauthorized")
	ErrForbidden          = errors.New("auth: forbidden")
	ErrReauthRequired     = errors.New("auth: recent re-authentication required")
	ErrTokenRevoked       = errors.New("auth: api token revoked")
	ErrTokenExpired       = errors.New("auth: api token expired")
	ErrIPNotAllowed       = errors.New("auth: client ip not allowed")
	ErrModelNotAllowed    = errors.New("auth: model not allowed")
	ErrChallengeInvalid   = errors.New("auth: challenge invalid, expired, or already used")
	ErrPasskeySignCount   = errors.New("auth: passkey sign_count did not increase (possible clone)")
	ErrInvalidCredentials = errors.New("auth: invalid credentials")
	ErrAlreadyInitialized = errors.New("auth: already initialized")
)

const (
	RoleSuperAdmin  = "super_admin"
	RoleTenantAdmin = "tenant_admin"
	RoleMember      = "member"
	RoleAuditor     = "auditor"

	pbkdf2Iterations   = 210_000
	defaultSessionTTL  = 24 * time.Hour
	defaultReauthAge   = 10 * time.Minute
	apiTokenPrefixKind = "th_live_"
)

const (
	AuditResultSuccess = "success"
	AuditResultDenied  = "denied"
	AuditResultFailure = "failure"
)

// Actor identifies the principal subject to authorization and auth audit logging.
type Actor struct {
	Type      string
	ID        string
	TenantID  string
	Role      string
	SessionID string
	ClientIP  string
	UserAgent string
}

// AuditEvent is a domain-local security event emitted by auth operations.
type AuditEvent struct {
	Actor         Actor
	Action        string
	ResourceType  string
	ResourceID    string
	After         any
	Result        string
	ReasonCode    string
	HighFrequency bool
}

// AuditRecorder is the narrow consumer-side interface for persisting auth
// security events without coupling internal/auth to internal/audit.
type AuditRecorder interface {
	Record(ctx context.Context, ev AuditEvent) error
	RecordTx(ctx context.Context, tx db.Tx, ev AuditEvent) error
}

// ServiceOptions configures auth.Service.
type ServiceOptions struct {
	JWTSecret    string
	SessionTTL   time.Duration
	ReauthMaxAge time.Duration
	Audit        AuditRecorder
	Now          func() time.Time
}

type User struct {
	ID           string `json:"id"`
	TenantID     string `json:"tenant_id"`
	Username     string `json:"username"`
	Email        string `json:"email"`
	PasswordHash string `json:"-"`
	Role         string `json:"role"`
	Enabled      bool   `json:"enabled"`
	CreatedAt    int64  `json:"created_at"`
	UpdatedAt    int64  `json:"updated_at"`
}

type APIToken struct {
	ID              string   `json:"id"`
	TenantID        string   `json:"tenant_id"`
	UserID          string   `json:"user_id"`
	Name            string   `json:"name"`
	TokenPrefix     string   `json:"token_prefix"`
	GroupID         string   `json:"group_id"`
	AllowedModels   []string `json:"allowed_models"`
	AllowedIPs      []string `json:"allowed_ips"`
	QuotaLimitUnits int64    `json:"quota_limit_units"`
	UsedUnits       int64    `json:"used_units"`
	ExpiresAt       int64    `json:"expires_at"`
	RevokedAt       int64    `json:"revoked_at"`
	LastUsedAt      int64    `json:"last_used_at"`
	CreatedAt       int64    `json:"created_at"`
	UpdatedAt       int64    `json:"updated_at"`
}

type CreateAPITokenInput struct {
	TenantID        string   `json:"tenant_id"`
	UserID          string   `json:"user_id"`
	Name            string   `json:"name"`
	GroupID         string   `json:"group_id"`
	AllowedModels   []string `json:"allowed_models"`
	AllowedIPs      []string `json:"allowed_ips"`
	QuotaLimitUnits int64    `json:"quota_limit_units"`
	ExpiresAt       int64    `json:"expires_at"`
}

type CreatedAPIToken struct {
	Token     APIToken `json:"token"`
	Plaintext string   `json:"plaintext"`
}

type Session struct {
	ID        string `json:"id"`
	UserID    string `json:"user_id"`
	TenantID  string `json:"tenant_id"`
	Username  string `json:"username"`
	Role      string `json:"role"`
	ReauthAt  int64  `json:"reauth_at"`
	ExpiresAt int64  `json:"expires_at"`
	RevokedAt int64  `json:"revoked_at"`
}

type SessionToken struct {
	Session Session `json:"session"`
	Token   string  `json:"token"`
}

type Principal struct {
	TokenID  string
	TenantID string
	UserID   string
	GroupID  string
}

type RBACPolicy struct {
	Role        string   `json:"role"`
	Permissions []string `json:"permissions"`
	UpdatedAt   int64    `json:"updated_at"`
}

type RBACSnapshot struct {
	Version int64
	Roles   map[string]map[string]struct{}
}

type Service struct {
	store        *db.Store
	sq           *sqlitestore.Queries
	pg           *pgstore.Queries
	jwtSecret    []byte
	sessionTTL   time.Duration
	reauthMaxAge time.Duration
	auditSvc     AuditRecorder
	now          func() time.Time
	rbac         atomic.Pointer[RBACSnapshot]
	rbacVersion  atomic.Int64
}

func NewService(store *db.Store, opts ServiceOptions) (*Service, error) {
	if store == nil {
		return nil, errors.New("auth: db store must not be nil")
	}
	secret := strings.TrimSpace(opts.JWTSecret)
	var secretBytes []byte
	if secret != "" {
		secretBytes = []byte(secret)
	} else {
		secretBytes = make([]byte, 32)
		if _, err := rand.Read(secretBytes); err != nil {
			return nil, fmt.Errorf("auth: generate jwt secret: %w", err)
		}
	}
	sessionTTL := opts.SessionTTL
	if sessionTTL <= 0 {
		sessionTTL = defaultSessionTTL
	}
	reauthAge := opts.ReauthMaxAge
	if reauthAge <= 0 {
		reauthAge = defaultReauthAge
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	svc := &Service{
		store:        store,
		sq:           sqlitestore.New(store.DB()),
		pg:           pgstore.New(store.DB()),
		jwtSecret:    secretBytes,
		sessionTTL:   sessionTTL,
		reauthMaxAge: reauthAge,
		auditSvc:     opts.Audit,
		now:          nowFn,
	}
	svc.rbac.Store(buildRBACSnapshot(1, nil))
	return svc, nil
}

// --- Password hashing (PBKDF2-HMAC-SHA256) ---

func HashPassword(password string) (string, error) {
	if len(password) < 6 {
		return "", errors.New("auth: password must be at least 6 characters")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iterations, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s",
		pbkdf2Iterations,
		base64.RawURLEncoding.EncodeToString(salt),
		base64.RawURLEncoding.EncodeToString(dk),
	), nil
}

func VerifyPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	salt, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	want, err := base64.RawURLEncoding.DecodeString(parts[3])
	if err != nil {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iterations, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// --- Users ---

type CreateUserInput struct {
	ID       string
	TenantID string
	Username string
	Email    string
	Password string
	Role     string
}

func (s *Service) CreateUser(ctx context.Context, in CreateUserInput) (User, error) {
	var out User
	err := s.store.InTx(ctx, func(tx db.Tx) error {
		var txErr error
		out, txErr = s.CreateUserTx(ctx, tx, in)
		return txErr
	})
	return out, err
}

func (s *Service) CreateUserTx(ctx context.Context, tx db.Tx, in CreateUserInput) (User, error) {
	username := strings.TrimSpace(in.Username)
	if username == "" {
		return User{}, errors.New("auth: username is required")
	}
	tenantID := strings.TrimSpace(in.TenantID)
	if tenantID == "" {
		tenantID = "default"
	}
	role := strings.TrimSpace(in.Role)
	if role == "" {
		role = RoleMember
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		id = "usr_" + uuid.NewString()
	}
	var passHash string
	if in.Password != "" {
		var err error
		passHash, err = HashPassword(in.Password)
		if err != nil {
			return User{}, err
		}
	}
	nowMs := s.now().UTC().UnixMilli()
	u := User{
		ID:           id,
		TenantID:     tenantID,
		Username:     username,
		Email:        strings.TrimSpace(in.Email),
		PasswordHash: passHash,
		Role:         role,
		Enabled:      true,
		CreatedAt:    nowMs,
		UpdatedAt:    nowMs,
	}
	if tx.Dialect() == db.DialectPostgres {
		err := s.pg.WithTx(tx.SQLTx()).InsertUser(ctx, pgstore.InsertUserParams{
			ID: u.ID, TenantID: u.TenantID, Username: u.Username, Email: u.Email,
			PasswordHash: u.PasswordHash, Role: u.Role, Enabled: 1,
			CreatedAt: u.CreatedAt, UpdatedAt: u.UpdatedAt,
		})
		return u, err
	}
	err := s.sq.WithTx(tx.SQLTx()).InsertUser(ctx, sqlitestore.InsertUserParams{
		ID: u.ID, TenantID: u.TenantID, Username: u.Username, Email: u.Email,
		PasswordHash: u.PasswordHash, Role: u.Role, Enabled: 1,
		CreatedAt: u.CreatedAt, UpdatedAt: u.UpdatedAt,
	})
	return u, err
}

func (s *Service) EnsureBootstrapAdmin(ctx context.Context, tenantID, username, password string) (User, error) {
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return User{}, nil
	}
	if existing, err := s.GetUserByUsername(ctx, username); err == nil {
		return existing, nil
	}
	return s.CreateUser(ctx, CreateUserInput{
		TenantID: tenantID,
		Username: username,
		Password: password,
		Role:     RoleSuperAdmin,
	})
}

// HasUsers reports whether at least one user account exists in Core DB.
func (s *Service) HasUsers(ctx context.Context) (bool, error) {
	var count int64
	var err error
	if s.store.Dialect() == db.DialectPostgres {
		count, err = s.pg.CountUsers(ctx)
	} else {
		count, err = s.sq.CountUsers(ctx)
	}
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// BootstrapInitialAdmin atomically creates the very first super_admin user when
// the database has zero users and immediately issues a signed session token.
// Subsequent calls return ErrAlreadyInitialized.
func (s *Service) BootstrapInitialAdmin(ctx context.Context, tenantID, username, password, clientIP, userAgent string) (SessionToken, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return SessionToken{}, errors.New("auth: username is required")
	}
	if strings.TrimSpace(password) == "" {
		return SessionToken{}, errors.New("auth: password is required")
	}
	if strings.TrimSpace(tenantID) == "" {
		tenantID = "default"
	}
	err := s.store.InTx(ctx, func(tx db.Tx) error {
		var count int64
		var countErr error
		if tx.Dialect() == db.DialectPostgres {
			count, countErr = s.pg.WithTx(tx.SQLTx()).CountUsers(ctx)
		} else {
			count, countErr = s.sq.WithTx(tx.SQLTx()).CountUsers(ctx)
		}
		if countErr != nil {
			return countErr
		}
		if count > 0 {
			return ErrAlreadyInitialized
		}
		_, createErr := s.CreateUserTx(ctx, tx, CreateUserInput{
			TenantID: tenantID,
			Username: username,
			Password: password,
			Role:     RoleSuperAdmin,
		})
		return createErr
	})
	if err != nil {
		return SessionToken{}, err
	}
	return s.AuthenticatePassword(ctx, username, password, clientIP, userAgent)
}

func (s *Service) GetUserByUsername(ctx context.Context, username string) (User, error) {
	if s.store.Dialect() == db.DialectPostgres {
		r, err := s.pg.GetUserByUsername(ctx, username)
		if err != nil {
			return User{}, err
		}
		return User{ID: r.ID, TenantID: r.TenantID, Username: r.Username, Email: r.Email, PasswordHash: r.PasswordHash, Role: r.Role, Enabled: r.Enabled != 0, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}, nil
	}
	r, err := s.sq.GetUserByUsername(ctx, username)
	if err != nil {
		return User{}, err
	}
	return User{ID: r.ID, TenantID: r.TenantID, Username: r.Username, Email: r.Email, PasswordHash: r.PasswordHash, Role: r.Role, Enabled: r.Enabled != 0, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}, nil
}

func (s *Service) GetUserByID(ctx context.Context, id string) (User, error) {
	if s.store.Dialect() == db.DialectPostgres {
		r, err := s.pg.GetUserByID(ctx, id)
		if err != nil {
			return User{}, err
		}
		return User{ID: r.ID, TenantID: r.TenantID, Username: r.Username, Email: r.Email, PasswordHash: r.PasswordHash, Role: r.Role, Enabled: r.Enabled != 0, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}, nil
	}
	r, err := s.sq.GetUserByID(ctx, id)
	if err != nil {
		return User{}, err
	}
	return User{ID: r.ID, TenantID: r.TenantID, Username: r.Username, Email: r.Email, PasswordHash: r.PasswordHash, Role: r.Role, Enabled: r.Enabled != 0, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}, nil
}

// --- Sessions & HS256 JWT ---

type jwtClaims struct {
	SID  string `json:"sid"`
	Sub  string `json:"sub"`
	TID  string `json:"tid"`
	Role string `json:"role"`
	Iat  int64  `json:"iat"`
	Exp  int64  `json:"exp"`
}

func (s *Service) signJWT(c jwtClaims) (string, error) {
	headerB64 := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadBytes, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadBytes)
	signingInput := headerB64 + "." + payloadB64
	mac := hmac.New(sha256.New, s.jwtSecret)
	mac.Write([]byte(signingInput))
	sigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return signingInput + "." + sigB64, nil
}

func (s *Service) verifyJWT(raw string) (jwtClaims, error) {
	parts := strings.Split(strings.TrimSpace(raw), ".")
	if len(parts) != 3 {
		return jwtClaims{}, ErrUnauthorized
	}
	signingInput := parts[0] + "." + parts[1]
	mac := hmac.New(sha256.New, s.jwtSecret)
	mac.Write([]byte(signingInput))
	wantSig := mac.Sum(nil)
	gotSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || subtle.ConstantTimeCompare(gotSig, wantSig) != 1 {
		return jwtClaims{}, ErrUnauthorized
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return jwtClaims{}, ErrUnauthorized
	}
	var c jwtClaims
	if err := json.Unmarshal(payloadBytes, &c); err != nil {
		return jwtClaims{}, ErrUnauthorized
	}
	if c.Exp <= s.now().UTC().Unix() || c.SID == "" || c.Sub == "" {
		return jwtClaims{}, ErrUnauthorized
	}
	return c, nil
}

func (s *Service) createSessionTx(ctx context.Context, tx db.Tx, u User, clientIP, userAgent string) (SessionToken, error) {
	now := s.now().UTC()
	nowMs := now.UnixMilli()
	exp := now.Add(s.sessionTTL)
	expMs := exp.UnixMilli()
	sid := "ses_" + uuid.NewString()
	jwtStr, err := s.signJWT(jwtClaims{
		SID:  sid,
		Sub:  u.ID,
		TID:  u.TenantID,
		Role: u.Role,
		Iat:  now.Unix(),
		Exp:  exp.Unix(),
	})
	if err != nil {
		return SessionToken{}, err
	}
	tokenHash := sha256Hex(jwtStr)
	if tx.Dialect() == db.DialectPostgres {
		err = s.pg.WithTx(tx.SQLTx()).InsertSession(ctx, pgstore.InsertSessionParams{
			ID: sid, UserID: u.ID, TenantID: u.TenantID, TokenHash: tokenHash,
			ReauthAt: nowMs, ExpiresAt: expMs, ClientIp: clientIP, UserAgent: userAgent,
			CreatedAt: nowMs, UpdatedAt: nowMs,
		})
	} else {
		err = s.sq.WithTx(tx.SQLTx()).InsertSession(ctx, sqlitestore.InsertSessionParams{
			ID: sid, UserID: u.ID, TenantID: u.TenantID, TokenHash: tokenHash,
			ReauthAt: nowMs, ExpiresAt: expMs, ClientIp: clientIP, UserAgent: userAgent,
			CreatedAt: nowMs, UpdatedAt: nowMs,
		})
	}
	if err != nil {
		return SessionToken{}, err
	}
	return SessionToken{
		Session: Session{
			ID: sid, UserID: u.ID, TenantID: u.TenantID, Username: u.Username,
			Role: u.Role, ReauthAt: nowMs, ExpiresAt: expMs,
		},
		Token: jwtStr,
	}, nil
}

func (s *Service) AuthenticatePassword(ctx context.Context, username, password, clientIP, userAgent string) (SessionToken, error) {
	u, err := s.GetUserByUsername(ctx, strings.TrimSpace(username))
	if err != nil || !u.Enabled || !VerifyPassword(password, u.PasswordHash) {
		s.auditAuthEvent(ctx, Actor{Type: "anonymous", ID: username, ClientIP: clientIP, UserAgent: userAgent},
			"auth.login", "session", "", AuditResultFailure, "invalid_credentials", true)
		return SessionToken{}, ErrInvalidCredentials
	}
	var tok SessionToken
	err = s.store.InTx(ctx, func(tx db.Tx) error {
		var txErr error
		tok, txErr = s.createSessionTx(ctx, tx, u, clientIP, userAgent)
		if txErr != nil {
			return txErr
		}
		if s.auditSvc != nil {
			txErr = s.auditSvc.RecordTx(ctx, tx, AuditEvent{
				Actor:        Actor{Type: "user", ID: u.ID, TenantID: u.TenantID, Role: u.Role, SessionID: tok.Session.ID, ClientIP: clientIP, UserAgent: userAgent},
				Action:       "auth.login",
				ResourceType: "session",
				ResourceID:   tok.Session.ID,
				Result:       AuditResultSuccess,
			})
		}
		return txErr
	})
	return tok, err
}

func (s *Service) AuthenticateSession(ctx context.Context, rawToken string) (Session, error) {
	claims, err := s.verifyJWT(rawToken)
	if err != nil {
		return Session{}, ErrUnauthorized
	}
	nowMs := s.now().UTC().UnixMilli()
	tokenHash := sha256Hex(strings.TrimSpace(rawToken))

	var sess Session
	var storedHash string
	if s.store.Dialect() == db.DialectPostgres {
		r, err := s.pg.GetSessionByID(ctx, claims.SID)
		if err != nil {
			return Session{}, ErrUnauthorized
		}
		storedHash = r.TokenHash
		sess = Session{ID: r.ID, UserID: r.UserID, TenantID: r.TenantID, ReauthAt: r.ReauthAt, ExpiresAt: r.ExpiresAt, RevokedAt: r.RevokedAt}
	} else {
		r, err := s.sq.GetSessionByID(ctx, claims.SID)
		if err != nil {
			return Session{}, ErrUnauthorized
		}
		storedHash = r.TokenHash
		sess = Session{ID: r.ID, UserID: r.UserID, TenantID: r.TenantID, ReauthAt: r.ReauthAt, ExpiresAt: r.ExpiresAt, RevokedAt: r.RevokedAt}
	}
	if sess.RevokedAt != 0 || sess.ExpiresAt <= nowMs || subtle.ConstantTimeCompare([]byte(storedHash), []byte(tokenHash)) != 1 {
		return Session{}, ErrUnauthorized
	}
	u, err := s.GetUserByID(ctx, sess.UserID)
	if err != nil || !u.Enabled {
		return Session{}, ErrUnauthorized
	}
	sess.Username = u.Username
	sess.Role = u.Role
	return sess, nil
}

func (s *Service) ReauthenticatePassword(ctx context.Context, sessionID, password string) error {
	var userID string
	if s.store.Dialect() == db.DialectPostgres {
		r, err := s.pg.GetSessionByID(ctx, sessionID)
		if err != nil || r.RevokedAt != 0 {
			return ErrUnauthorized
		}
		userID = r.UserID
	} else {
		r, err := s.sq.GetSessionByID(ctx, sessionID)
		if err != nil || r.RevokedAt != 0 {
			return ErrUnauthorized
		}
		userID = r.UserID
	}
	u, err := s.GetUserByID(ctx, userID)
	if err != nil || !u.Enabled || !VerifyPassword(password, u.PasswordHash) {
		return ErrInvalidCredentials
	}
	nowMs := s.now().UTC().UnixMilli()
	if s.store.Dialect() == db.DialectPostgres {
		return s.pg.UpdateSessionReauth(ctx, pgstore.UpdateSessionReauthParams{
			ReauthAt: nowMs, UpdatedAt: nowMs, ID: sessionID,
		})
	}
	return s.sq.UpdateSessionReauth(ctx, sqlitestore.UpdateSessionReauthParams{
		ReauthAt: nowMs, UpdatedAt: nowMs, ID: sessionID,
	})
}

func (s *Service) RevokeSession(ctx context.Context, sessionID string) error {
	nowMs := s.now().UTC().UnixMilli()
	if s.store.Dialect() == db.DialectPostgres {
		return s.pg.RevokeSession(ctx, pgstore.RevokeSessionParams{
			RevokedAt: nowMs, UpdatedAt: nowMs, ID: sessionID,
		})
	}
	return s.sq.RevokeSession(ctx, sqlitestore.RevokeSessionParams{
		RevokedAt: nowMs, UpdatedAt: nowMs, ID: sessionID,
	})
}

func (s *Service) RequireRecentReauth(ctx context.Context, sessionID string, maxAge time.Duration) error {
	if strings.TrimSpace(sessionID) == "" {
		return ErrReauthRequired
	}
	if maxAge <= 0 {
		maxAge = s.reauthMaxAge
	}
	var reauthAt, revokedAt, expiresAt int64
	if s.store.Dialect() == db.DialectPostgres {
		r, err := s.pg.GetSessionByID(ctx, sessionID)
		if err != nil {
			return ErrReauthRequired
		}
		reauthAt, revokedAt, expiresAt = r.ReauthAt, r.RevokedAt, r.ExpiresAt
	} else {
		r, err := s.sq.GetSessionByID(ctx, sessionID)
		if err != nil {
			return ErrReauthRequired
		}
		reauthAt, revokedAt, expiresAt = r.ReauthAt, r.RevokedAt, r.ExpiresAt
	}
	nowMs := s.now().UTC().UnixMilli()
	if revokedAt != 0 || expiresAt <= nowMs {
		return ErrUnauthorized
	}
	if nowMs-reauthAt > maxAge.Milliseconds() {
		return ErrReauthRequired
	}
	return nil
}

// --- Data-Plane API Tokens ---

func (s *Service) CreateAPITokenTx(ctx context.Context, tx db.Tx, in CreateAPITokenInput) (CreatedAPIToken, error) {
	if strings.TrimSpace(in.Name) == "" {
		return CreatedAPIToken{}, errors.New("auth: api token name is required")
	}
	tenantID := strings.TrimSpace(in.TenantID)
	if tenantID == "" {
		tenantID = "default"
	}
	groupID := strings.TrimSpace(in.GroupID)
	if groupID == "" {
		groupID = "default"
	}
	for _, ipRule := range in.AllowedIPs {
		if err := validateIPRule(ipRule); err != nil {
			return CreatedAPIToken{}, err
		}
	}

	rawBytes := make([]byte, 24)
	if _, err := rand.Read(rawBytes); err != nil {
		return CreatedAPIToken{}, err
	}
	plaintext := apiTokenPrefixKind + hex.EncodeToString(rawBytes)
	tokenHash := sha256Hex(plaintext)
	tokenPrefix := plaintext[:14]
	nowMs := s.now().UTC().UnixMilli()
	id := "tok_" + uuid.NewString()

	modelsJSON := marshalSlice(in.AllowedModels)
	ipsJSON := marshalSlice(in.AllowedIPs)

	var err error
	if tx.Dialect() == db.DialectPostgres {
		err = s.pg.WithTx(tx.SQLTx()).InsertAPIToken(ctx, pgstore.InsertAPITokenParams{
			ID: id, TenantID: tenantID, UserID: in.UserID, Name: strings.TrimSpace(in.Name),
			TokenPrefix: tokenPrefix, TokenHash: tokenHash, GroupID: groupID,
			AllowedModelsJson: modelsJSON, AllowedIpsJson: ipsJSON,
			QuotaLimitUnits: in.QuotaLimitUnits, ExpiresAt: in.ExpiresAt,
			CreatedAt: nowMs, UpdatedAt: nowMs,
		})
	} else {
		err = s.sq.WithTx(tx.SQLTx()).InsertAPIToken(ctx, sqlitestore.InsertAPITokenParams{
			ID: id, TenantID: tenantID, UserID: in.UserID, Name: strings.TrimSpace(in.Name),
			TokenPrefix: tokenPrefix, TokenHash: tokenHash, GroupID: groupID,
			AllowedModelsJson: modelsJSON, AllowedIpsJson: ipsJSON,
			QuotaLimitUnits: in.QuotaLimitUnits, ExpiresAt: in.ExpiresAt,
			CreatedAt: nowMs, UpdatedAt: nowMs,
		})
	}
	if err != nil {
		return CreatedAPIToken{}, err
	}
	return CreatedAPIToken{
		Token: APIToken{
			ID: id, TenantID: tenantID, UserID: in.UserID, Name: strings.TrimSpace(in.Name),
			TokenPrefix: tokenPrefix, GroupID: groupID, AllowedModels: in.AllowedModels,
			AllowedIPs: in.AllowedIPs, QuotaLimitUnits: in.QuotaLimitUnits,
			ExpiresAt: in.ExpiresAt, CreatedAt: nowMs, UpdatedAt: nowMs,
		},
		Plaintext: plaintext,
	}, nil
}

func (s *Service) RevokeAPITokenTx(ctx context.Context, tx db.Tx, tokenID string) (bool, error) {
	nowMs := s.now().UTC().UnixMilli()
	var n int64
	var err error
	if tx.Dialect() == db.DialectPostgres {
		n, err = s.pg.WithTx(tx.SQLTx()).RevokeAPIToken(ctx, pgstore.RevokeAPITokenParams{
			RevokedAt: nowMs, UpdatedAt: nowMs, ID: tokenID,
		})
	} else {
		n, err = s.sq.WithTx(tx.SQLTx()).RevokeAPIToken(ctx, sqlitestore.RevokeAPITokenParams{
			RevokedAt: nowMs, UpdatedAt: nowMs, ID: tokenID,
		})
	}
	return n > 0, err
}

func (s *Service) GetAPIToken(ctx context.Context, tokenID string) (APIToken, error) {
	if s.store.Dialect() == db.DialectPostgres {
		r, err := s.pg.GetAPITokenByID(ctx, tokenID)
		if err != nil {
			return APIToken{}, err
		}
		return decodeAPIToken(r.ID, r.TenantID, r.UserID, r.Name, r.TokenPrefix, r.GroupID, r.AllowedModelsJson, r.AllowedIpsJson, r.QuotaLimitUnits, r.UsedUnits, r.ExpiresAt, r.RevokedAt, r.LastUsedAt, r.CreatedAt, r.UpdatedAt), nil
	}
	r, err := s.sq.GetAPITokenByID(ctx, tokenID)
	if err != nil {
		return APIToken{}, err
	}
	return decodeAPIToken(r.ID, r.TenantID, r.UserID, r.Name, r.TokenPrefix, r.GroupID, r.AllowedModelsJson, r.AllowedIpsJson, r.QuotaLimitUnits, r.UsedUnits, r.ExpiresAt, r.RevokedAt, r.LastUsedAt, r.CreatedAt, r.UpdatedAt), nil
}

func (s *Service) ListAPITokens(ctx context.Context, tenantID string) ([]APIToken, error) {
	if s.store.Dialect() == db.DialectPostgres {
		rows, err := s.pg.ListAPITokensByTenant(ctx, strings.TrimSpace(tenantID))
		if err != nil {
			return nil, err
		}
		out := make([]APIToken, 0, len(rows))
		for _, r := range rows {
			out = append(out, decodeAPIToken(r.ID, r.TenantID, r.UserID, r.Name, r.TokenPrefix, r.GroupID, r.AllowedModelsJson, r.AllowedIpsJson, r.QuotaLimitUnits, r.UsedUnits, r.ExpiresAt, r.RevokedAt, r.LastUsedAt, r.CreatedAt, r.UpdatedAt))
		}
		return out, nil
	}
	rows, err := s.sq.ListAPITokensByTenant(ctx, strings.TrimSpace(tenantID))
	if err != nil {
		return nil, err
	}
	out := make([]APIToken, 0, len(rows))
	for _, r := range rows {
		out = append(out, decodeAPIToken(r.ID, r.TenantID, r.UserID, r.Name, r.TokenPrefix, r.GroupID, r.AllowedModelsJson, r.AllowedIpsJson, r.QuotaLimitUnits, r.UsedUnits, r.ExpiresAt, r.RevokedAt, r.LastUsedAt, r.CreatedAt, r.UpdatedAt))
	}
	return out, nil
}

func (s *Service) AuthenticateAPIToken(ctx context.Context, rawToken, clientIP, model string) (Principal, error) {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return Principal{}, ErrUnauthorized
	}
	hash := sha256Hex(rawToken)
	var tok APIToken
	var err error
	if s.store.Dialect() == db.DialectPostgres {
		r, qErr := s.pg.GetAPITokenByHash(ctx, hash)
		if qErr != nil {
			return Principal{}, ErrUnauthorized
		}
		tok = decodeAPIToken(r.ID, r.TenantID, r.UserID, r.Name, r.TokenPrefix, r.GroupID, r.AllowedModelsJson, r.AllowedIpsJson, r.QuotaLimitUnits, r.UsedUnits, r.ExpiresAt, r.RevokedAt, r.LastUsedAt, r.CreatedAt, r.UpdatedAt)
	} else {
		r, qErr := s.sq.GetAPITokenByHash(ctx, hash)
		if qErr != nil {
			return Principal{}, ErrUnauthorized
		}
		tok = decodeAPIToken(r.ID, r.TenantID, r.UserID, r.Name, r.TokenPrefix, r.GroupID, r.AllowedModelsJson, r.AllowedIpsJson, r.QuotaLimitUnits, r.UsedUnits, r.ExpiresAt, r.RevokedAt, r.LastUsedAt, r.CreatedAt, r.UpdatedAt)
	}
	if tok.RevokedAt != 0 {
		return Principal{}, ErrTokenRevoked
	}
	nowMs := s.now().UTC().UnixMilli()
	if tok.ExpiresAt > 0 && tok.ExpiresAt <= nowMs {
		return Principal{}, ErrTokenExpired
	}
	if len(tok.AllowedIPs) > 0 && !ipAllowed(clientIP, tok.AllowedIPs) {
		return Principal{}, ErrIPNotAllowed
	}
	if model != "" && len(tok.AllowedModels) > 0 && !modelAllowed(model, tok.AllowedModels) {
		return Principal{}, ErrModelNotAllowed
	}
	if s.store.Dialect() == db.DialectPostgres {
		err = s.pg.TouchAPITokenLastUsed(ctx, pgstore.TouchAPITokenLastUsedParams{LastUsedAt: nowMs, ID: tok.ID})
	} else {
		err = s.sq.TouchAPITokenLastUsed(ctx, sqlitestore.TouchAPITokenLastUsedParams{LastUsedAt: nowMs, ID: tok.ID})
	}
	_ = err
	return Principal{
		TokenID:  tok.ID,
		TenantID: tok.TenantID,
		UserID:   tok.UserID,
		GroupID:  tok.GroupID,
	}, nil
}

// --- RBAC ---

func defaultRBACPermissions() map[string][]string {
	return map[string][]string{
		RoleSuperAdmin: {"*"},
		RoleTenantAdmin: {
			"channels:read", "pricing:read", "wallets:read", "ledger:read",
			"tokens:read", "tokens:write", "audit:read", "logs:read", "commerce:write",
		},
		RoleMember: {
			"wallets:read", "ledger:read", "tokens:read", "tokens:write", "logs:read", "commerce:write",
		},
		RoleAuditor: {
			"channels:read", "pricing:read", "wallets:read", "ledger:read",
			"tokens:read", "audit:read", "logs:read",
		},
	}
}

func buildRBACSnapshot(ver int64, overrides []RBACPolicy) *RBACSnapshot {
	roles := make(map[string]map[string]struct{})
	for role, perms := range defaultRBACPermissions() {
		set := make(map[string]struct{}, len(perms))
		for _, p := range perms {
			set[p] = struct{}{}
		}
		roles[role] = set
	}
	for _, ov := range overrides {
		set := make(map[string]struct{}, len(ov.Permissions))
		for _, p := range ov.Permissions {
			set[strings.TrimSpace(p)] = struct{}{}
		}
		roles[strings.TrimSpace(ov.Role)] = set
	}
	return &RBACSnapshot{Version: ver, Roles: roles}
}

func (s *Service) ReloadRBAC(ctx context.Context) (int64, error) {
	var overrides []RBACPolicy
	if s.store.Dialect() == db.DialectPostgres {
		rows, err := s.pg.ListRBACPolicies(ctx)
		if err != nil {
			return 0, err
		}
		for _, r := range rows {
			var perms []string
			_ = json.Unmarshal([]byte(r.PermissionsJson), &perms)
			overrides = append(overrides, RBACPolicy{Role: r.Role, Permissions: perms, UpdatedAt: r.UpdatedAt})
		}
	} else {
		rows, err := s.sq.ListRBACPolicies(ctx)
		if err != nil {
			return 0, err
		}
		for _, r := range rows {
			var perms []string
			_ = json.Unmarshal([]byte(r.PermissionsJson), &perms)
			overrides = append(overrides, RBACPolicy{Role: r.Role, Permissions: perms, UpdatedAt: r.UpdatedAt})
		}
	}
	ver := s.rbacVersion.Add(1)
	s.rbac.Store(buildRBACSnapshot(ver, overrides))
	return ver, nil
}

func (s *Service) UpsertRBACPolicyTx(ctx context.Context, tx db.Tx, role string, perms []string) error {
	role = strings.TrimSpace(role)
	if role == "" {
		return errors.New("auth: role is required")
	}
	nowMs := s.now().UTC().UnixMilli()
	raw := marshalSlice(perms)
	if tx.Dialect() == db.DialectPostgres {
		return s.pg.WithTx(tx.SQLTx()).UpsertRBACPolicy(ctx, pgstore.UpsertRBACPolicyParams{
			Role: role, PermissionsJson: raw, UpdatedAt: nowMs,
		})
	}
	return s.sq.WithTx(tx.SQLTx()).UpsertRBACPolicy(ctx, sqlitestore.UpsertRBACPolicyParams{
		Role: role, PermissionsJson: raw, UpdatedAt: nowMs,
	})
}

// Authorize enforces role permission and tenant scope, recording denied attempts to audit.
func (s *Service) Authorize(ctx context.Context, actor Actor, permission, targetTenantID string) error {
	snap := s.rbac.Load()
	perms, ok := snap.Roles[actor.Role]
	allowed := false
	if ok {
		if _, star := perms["*"]; star {
			allowed = true
		} else if _, exact := perms[permission]; exact {
			allowed = true
		}
	}
	if allowed && actor.Role != RoleSuperAdmin && targetTenantID != "" && targetTenantID != actor.TenantID {
		allowed = false
	}
	if !allowed {
		s.auditAuthEvent(ctx, actor, "rbac.authorize", "permission", permission, AuditResultDenied, "forbidden", true)
		return ErrForbidden
	}
	return nil
}

// --- Helpers ---

func (s *Service) auditAuthEvent(ctx context.Context, actor Actor, action, resType, resID, result, reason string, highFreq bool) {
	if s.auditSvc == nil {
		return
	}
	_ = s.auditSvc.Record(ctx, AuditEvent{
		Actor:         actor,
		Action:        action,
		ResourceType:  resType,
		ResourceID:    resID,
		Result:        result,
		ReasonCode:    reason,
		HighFrequency: highFreq,
	})
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func marshalSlice(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func decodeAPIToken(id, tenantID, userID, name, prefix, groupID, modelsJSON, ipsJSON string, quotaLimit, used, expiresAt, revokedAt, lastUsedAt, createdAt, updatedAt int64) APIToken {
	tok := APIToken{
		ID: id, TenantID: tenantID, UserID: userID, Name: name, TokenPrefix: prefix,
		GroupID: groupID, QuotaLimitUnits: quotaLimit, UsedUnits: used,
		ExpiresAt: expiresAt, RevokedAt: revokedAt, LastUsedAt: lastUsedAt,
		CreatedAt: createdAt, UpdatedAt: updatedAt,
	}
	_ = json.Unmarshal([]byte(modelsJSON), &tok.AllowedModels)
	_ = json.Unmarshal([]byte(ipsJSON), &tok.AllowedIPs)
	return tok
}

func validateIPRule(rule string) error {
	rule = strings.TrimSpace(rule)
	if rule == "" {
		return errors.New("auth: empty ip allowlist entry")
	}
	if strings.Contains(rule, "/") {
		if _, err := netip.ParsePrefix(rule); err != nil {
			return fmt.Errorf("auth: invalid cidr %q: %w", rule, err)
		}
		return nil
	}
	if _, err := netip.ParseAddr(rule); err != nil {
		return fmt.Errorf("auth: invalid ip %q: %w", rule, err)
	}
	return nil
}

func ipAllowed(clientIP string, rules []string) bool {
	host := strings.TrimSpace(clientIP)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, rule := range rules {
		rule = strings.TrimSpace(rule)
		if strings.Contains(rule, "/") {
			if pfx, err := netip.ParsePrefix(rule); err == nil && pfx.Contains(addr) {
				return true
			}
		} else if a, err := netip.ParseAddr(rule); err == nil && a.Unmap() == addr {
			return true
		}
	}
	return false
}

func modelAllowed(model string, rules []string) bool {
	for _, rule := range rules {
		rule = strings.TrimSpace(rule)
		if rule == "*" || rule == model {
			return true
		}
	}
	return false
}

func isNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}
