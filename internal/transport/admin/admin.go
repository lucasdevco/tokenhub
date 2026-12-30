// Package admin exposes the server-only control-plane HTTP API (/api/auth/*,
// /api/admin/*, /api/commerce/*). Handlers never open DB transactions directly:
// all writes delegate to adminops or commerce usecases, and every protected route
// enforces server-side session + RBAC authorization.
package admin

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/lucasdevco/tokenhub/internal/audit"
	"github.com/lucasdevco/tokenhub/internal/auth"
	"github.com/lucasdevco/tokenhub/internal/billing"
	"github.com/lucasdevco/tokenhub/internal/obslog"
	"github.com/lucasdevco/tokenhub/internal/routing"
	"github.com/lucasdevco/tokenhub/internal/usecase/adminops"
	"github.com/lucasdevco/tokenhub/internal/usecase/commerce"
)

const sessionCookieName = "tokenhub_session"

type Options struct {
	Auth     *auth.Service
	AdminOps *adminops.UseCase
	Commerce *commerce.UseCase
	Routing  *routing.Repository
	Billing  *billing.Service
	Audit    *audit.Service
	ObsLog   *obslog.Service
	Logger   *slog.Logger
}

type Handler struct {
	auth     *auth.Service
	adminOps *adminops.UseCase
	commerce *commerce.UseCase
	routing  *routing.Repository
	billing  *billing.Service
	audit    *audit.Service
	obsLog   *obslog.Service
	logger   *slog.Logger
	mux      *http.ServeMux
}

func NewHandler(opts Options) (*Handler, error) {
	if opts.Auth == nil || opts.AdminOps == nil || opts.Audit == nil {
		return nil, errors.New("admin: auth, adminops, and audit services are required")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	h := &Handler{
		auth:     opts.Auth,
		adminOps: opts.AdminOps,
		commerce: opts.Commerce,
		routing:  opts.Routing,
		billing:  opts.Billing,
		audit:    opts.Audit,
		obsLog:   opts.ObsLog,
		logger:   logger,
		mux:      http.NewServeMux(),
	}
	h.registerRoutes()
	return h, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) registerRoutes() {
	// Auth endpoints
	h.mux.HandleFunc("GET /api/auth/setup", h.handleSetupStatus)
	h.mux.HandleFunc("POST /api/auth/setup", h.handleSetup)
	h.mux.HandleFunc("POST /api/auth/login", h.handleLogin)
	h.mux.HandleFunc("POST /api/auth/logout", h.handleLogout)
	h.mux.HandleFunc("POST /api/auth/reauth", h.handleReauth)
	h.mux.HandleFunc("GET /api/auth/me", h.handleMe)
	h.mux.HandleFunc("POST /api/auth/oauth/begin", h.handleOAuthBegin)
	h.mux.HandleFunc("POST /api/auth/oauth/complete", h.handleOAuthComplete)
	h.mux.HandleFunc("POST /api/auth/passkey/begin", h.handlePasskeyBegin)
	h.mux.HandleFunc("POST /api/auth/passkey/verify", h.handlePasskeyVerify)

	// Admin endpoints (read-only GETs + adminops-backed writes)
	h.mux.HandleFunc("GET /api/admin/channels", h.handleListChannels)
	h.mux.HandleFunc("POST /api/admin/channels", h.handleUpsertChannel)
	h.mux.HandleFunc("DELETE /api/admin/channels/{id}", h.handleDeleteChannel)
	h.mux.HandleFunc("POST /api/admin/channels/{id}/keys", h.handleUpsertChannelKey)
	h.mux.HandleFunc("DELETE /api/admin/channels/{id}/keys/{key_id}", h.handleDeleteChannelKey)

	h.mux.HandleFunc("GET /api/admin/pricing", h.handleListPricing)
	h.mux.HandleFunc("POST /api/admin/pricing", h.handleUpdatePricing)

	h.mux.HandleFunc("GET /api/admin/wallets/{tenant_id}", h.handleGetWallet)
	h.mux.HandleFunc("POST /api/admin/wallets/{tenant_id}/adjust", h.handleAdjustWallet)
	h.mux.HandleFunc("GET /api/admin/ledger", h.handleListLedger)

	h.mux.HandleFunc("GET /api/admin/tokens", h.handleListTokens)
	h.mux.HandleFunc("POST /api/admin/tokens", h.handleCreateToken)
	h.mux.HandleFunc("DELETE /api/admin/tokens/{id}", h.handleRevokeToken)

	h.mux.HandleFunc("POST /api/admin/rbac", h.handleUpdateRBAC)
	h.mux.HandleFunc("GET /api/admin/audit", h.handleQueryAudit) // Append-only: strictly read-only
	h.mux.HandleFunc("GET /api/admin/logs", h.handleListObsLogs)
	h.mux.HandleFunc("GET /api/admin/logs/{id}", h.handleGetObsLogDetail)
	h.mux.HandleFunc("POST /api/admin/logs/archive", h.handleArchiveObsLogs)

	// Commerce endpoints
	h.mux.HandleFunc("POST /api/commerce/orders", h.handleCreateOrder)
	h.mux.HandleFunc("POST /api/commerce/webhooks/{provider}", h.handlePaymentWebhook)
}

// --- Auth Handlers ---

func (h *Handler) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	hasUsers, err := h.auth.HasUsers(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"initialized": hasUsers})
}

func (h *Handler) handleSetup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		TenantID string `json:"tenant_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	st, err := h.auth.BootstrapInitialAdmin(r.Context(), body.TenantID, body.Username, body.Password, clientIP(r), r.UserAgent())
	if err != nil {
		if errors.Is(err, auth.ErrAlreadyInitialized) {
			writeErr(w, http.StatusConflict, "administrator account already exists")
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    st.Token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusCreated, st)
}

func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	st, err := h.auth.AuthenticatePassword(r.Context(), body.Username, body.Password, clientIP(r), r.UserAgent())
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid username or password")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    st.Token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, st)
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	sess, _, ok := h.requireSession(w, r)
	if !ok {
		return
	}
	_ = h.auth.RevokeSession(r.Context(), sess.ID)
	http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleReauth(w http.ResponseWriter, r *http.Request) {
	sess, _, ok := h.requireSession(w, r)
	if !ok {
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if err := h.auth.ReauthenticatePassword(r.Context(), sess.ID, body.Password); err != nil {
		writeErr(w, http.StatusUnauthorized, "re-authentication failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleMe(w http.ResponseWriter, r *http.Request) {
	sess, _, ok := h.requireSession(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (h *Handler) handleOAuthBegin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider    string `json:"provider"`
		RedirectURI string `json:"redirect_uri"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	res, err := h.auth.BeginOAuth(r.Context(), body.Provider, body.RedirectURI)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleOAuthComplete(w http.ResponseWriter, r *http.Request) {
	var in auth.CompleteOAuthInput
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	in.ClientIP = clientIP(r)
	in.UserAgent = r.UserAgent()
	st, err := h.auth.CompleteOAuth(r.Context(), in)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *Handler) handlePasskeyBegin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UserID  string `json:"user_id"`
		Purpose string `json:"purpose"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	res, err := h.auth.BeginPasskeyChallenge(r.Context(), body.UserID, body.Purpose)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handlePasskeyVerify(w http.ResponseWriter, r *http.Request) {
	var in auth.VerifyPasskeyInput
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	in.ClientIP = clientIP(r)
	in.UserAgent = r.UserAgent()
	st, err := h.auth.VerifyPasskeyAssertion(r.Context(), in)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// --- Channel & Pricing Handlers ---

func (h *Handler) handleListChannels(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePerm(w, r, "channels:read", ""); !ok {
		return
	}
	if h.routing == nil {
		writeJSON(w, http.StatusOK, map[string]any{"channels": []routing.Channel{}, "keys": []routing.ChannelKey{}})
		return
	}
	channels, err := h.routing.ListChannels(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	keys, err := h.routing.ListChannelKeys(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range keys {
		keys[i].APIKey = maskKey(keys[i].APIKey)
	}
	writeJSON(w, http.StatusOK, map[string]any{"channels": channels, "keys": keys})
}

func (h *Handler) handleUpsertChannel(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePerm(w, r, "channels:write", "")
	if !ok {
		return
	}
	var ch routing.Channel
	if err := decodeJSON(r, &ch); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if err := h.adminOps.UpsertChannel(r.Context(), actor, ch); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ch)
}

func (h *Handler) handleDeleteChannel(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePerm(w, r, "channels:write", "")
	if !ok {
		return
	}
	if err := h.adminOps.DeleteChannel(r.Context(), actor, r.PathValue("id")); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleUpsertChannelKey(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePerm(w, r, "channels:write", "")
	if !ok {
		return
	}
	var key routing.ChannelKey
	if err := decodeJSON(r, &key); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	key.ChannelID = r.PathValue("id")
	if err := h.adminOps.UpsertChannelKey(r.Context(), actor, key); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	key.APIKey = maskKey(key.APIKey)
	writeJSON(w, http.StatusOK, key)
}

func (h *Handler) handleDeleteChannelKey(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePerm(w, r, "channels:write", "")
	if !ok {
		return
	}
	if err := h.adminOps.DeleteChannelKey(r.Context(), actor, r.PathValue("key_id")); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleListPricing(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePerm(w, r, "pricing:read", ""); !ok {
		return
	}
	if h.billing == nil {
		writeJSON(w, http.StatusOK, map[string]any{"prices": []billing.ModelPrice{}})
		return
	}
	prices, err := h.billing.ListModelPrices(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"prices": prices})
}

func (h *Handler) handleUpdatePricing(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePerm(w, r, "pricing:write", "")
	if !ok {
		return
	}
	var price billing.ModelPrice
	if err := decodeJSON(r, &price); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	ver, err := h.adminOps.UpdateModelPricing(r.Context(), actor, price)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	price.Version = ver
	writeJSON(w, http.StatusOK, price)
}

// --- Wallets, Ledger, API Tokens, RBAC, Audit ---

func (h *Handler) handleGetWallet(w http.ResponseWriter, r *http.Request) {
	tenantID := r.PathValue("tenant_id")
	if _, ok := h.requirePerm(w, r, "wallets:read", tenantID); !ok {
		return
	}
	if h.billing == nil {
		writeJSON(w, http.StatusOK, billing.Wallet{TenantID: tenantID})
		return
	}
	wallet, err := h.billing.GetWallet(r.Context(), tenantID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, wallet)
}

func (h *Handler) handleAdjustWallet(w http.ResponseWriter, r *http.Request) {
	tenantID := r.PathValue("tenant_id")
	actor, ok := h.requirePerm(w, r, "wallets:write", tenantID)
	if !ok {
		return
	}
	var body struct {
		DeltaUnits int64  `json:"delta_units"`
		Reason     string `json:"reason"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	wallet, err := h.adminOps.AdjustWalletBalance(r.Context(), actor, tenantID, body.DeltaUnits, body.Reason)
	if errors.Is(err, auth.ErrReauthRequired) {
		writeErr(w, http.StatusPreconditionRequired, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, wallet)
}

func (h *Handler) handleListLedger(w http.ResponseWriter, r *http.Request) {
	tenantID := strings.TrimSpace(r.URL.Query().Get("tenant_id"))
	actor, ok := h.requirePerm(w, r, "ledger:read", tenantID)
	if !ok {
		return
	}
	if tenantID == "" {
		tenantID = actor.TenantID
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if h.billing == nil {
		writeJSON(w, http.StatusOK, map[string]any{"entries": []billing.LedgerEntry{}})
		return
	}
	entries, err := h.billing.ListLedgerEntries(r.Context(), tenantID, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (h *Handler) handleListTokens(w http.ResponseWriter, r *http.Request) {
	tenantID := strings.TrimSpace(r.URL.Query().Get("tenant_id"))
	actor, ok := h.requirePerm(w, r, "tokens:read", tenantID)
	if !ok {
		return
	}
	if actor.Role != auth.RoleSuperAdmin {
		tenantID = actor.TenantID
	}
	tokens, err := h.auth.ListAPITokens(r.Context(), tenantID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": tokens})
}

func (h *Handler) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	var in auth.CreateAPITokenInput
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	actor, ok := h.requirePerm(w, r, "tokens:write", in.TenantID)
	if !ok {
		return
	}
	if in.TenantID == "" {
		in.TenantID = actor.TenantID
	}
	in.UserID = actor.ID
	created, err := h.adminOps.CreateAPIToken(r.Context(), actor, in)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (h *Handler) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	tokenID := r.PathValue("id")
	tok, err := h.auth.GetAPIToken(r.Context(), tokenID)
	targetTenant := ""
	if err == nil {
		targetTenant = tok.TenantID
	}
	actor, ok := h.requirePerm(w, r, "tokens:write", targetTenant)
	if !ok {
		return
	}
	if err := h.adminOps.RevokeAPIToken(r.Context(), actor, tokenID); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleUpdateRBAC(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePerm(w, r, "rbac:write", "")
	if !ok {
		return
	}
	var body struct {
		Role        string   `json:"role"`
		Permissions []string `json:"permissions"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if err := h.adminOps.UpdateRBACPolicy(r.Context(), actor, body.Role, body.Permissions); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleQueryAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	tenantID := strings.TrimSpace(q.Get("tenant_id"))
	actor, ok := h.requirePerm(w, r, "audit:read", tenantID)
	if !ok {
		return
	}
	if actor.Role != auth.RoleSuperAdmin {
		tenantID = actor.TenantID
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	sinceMs, _ := strconv.ParseInt(q.Get("since_ms"), 10, 64)
	untilMs, _ := strconv.ParseInt(q.Get("until_ms"), 10, 64)

	records, err := h.audit.Query(r.Context(), audit.QueryFilter{
		TenantID:     tenantID,
		ActorID:      q.Get("actor_id"),
		Action:       q.Get("action"),
		ResourceType: q.Get("resource_type"),
		ResourceID:   q.Get("resource_id"),
		Result:       q.Get("result"),
		SinceMs:      sinceMs,
		UntilMs:      untilMs,
		Limit:        limit,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"records": records})
}

func (h *Handler) handleListObsLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	tenantID := strings.TrimSpace(q.Get("tenant_id"))
	actor, ok := h.requirePerm(w, r, "logs:read", tenantID)
	if !ok {
		return
	}
	if actor.Role != auth.RoleSuperAdmin {
		tenantID = actor.TenantID
	}
	if h.obsLog == nil {
		writeJSON(w, http.StatusOK, map[string]any{"logs": []obslog.RequestMeta{}})
		return
	}
	statusCode, _ := strconv.Atoi(q.Get("status_code"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	logs, err := h.obsLog.List(r.Context(), obslog.ListFilter{
		TenantID:     tenantID,
		Model:        q.Get("model"),
		StatusCode:   statusCode,
		PayloadState: q.Get("payload_state"),
		Limit:        limit,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": logs})
}

func (h *Handler) handleGetObsLogDetail(w http.ResponseWriter, r *http.Request) {
	if h.obsLog == nil {
		writeErr(w, http.StatusNotFound, "observability logs unavailable")
		return
	}
	detail, err := h.obsLog.GetDetail(r.Context(), r.PathValue("id"))
	if errors.Is(err, obslog.ErrNotFound) {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, ok := h.requirePerm(w, r, "logs:read", detail.TenantID); !ok {
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (h *Handler) handleArchiveObsLogs(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePerm(w, r, "logs:write", ""); !ok {
		return
	}
	if h.obsLog == nil {
		writeErr(w, http.StatusServiceUnavailable, "observability logs unavailable")
		return
	}
	var body struct {
		BeforeMs  int64 `json:"before_ms"`
		BatchSize int   `json:"batch_size"`
	}
	_ = decodeJSON(r, &body)
	rep, err := h.obsLog.Archive(r.Context(), body.BeforeMs, body.BatchSize)
	if errors.Is(err, obslog.ErrArchiveDisabled) {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// --- Commerce Handlers ---

func (h *Handler) handleCreateOrder(w http.ResponseWriter, r *http.Request) {
	if h.commerce == nil {
		writeErr(w, http.StatusServiceUnavailable, "commerce unavailable")
		return
	}
	var in commerce.CreateOrderInput
	if err := decodeJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	actor, ok := h.requirePerm(w, r, "commerce:write", in.TenantID)
	if !ok {
		return
	}
	if in.TenantID == "" {
		in.TenantID = actor.TenantID
	}
	order, err := h.commerce.CreateOrder(r.Context(), actor, in)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, order)
}

func (h *Handler) handlePaymentWebhook(w http.ResponseWriter, r *http.Request) {
	if h.commerce == nil {
		writeErr(w, http.StatusServiceUnavailable, "commerce unavailable")
		return
	}
	provider := r.PathValue("provider")
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	var payload struct {
		ExternalOrderID string `json:"external_order_id"`
		PaidAt          int64  `json:"paid_at"`
	}
	if err := json.Unmarshal(rawBody, &payload); err != nil || strings.TrimSpace(payload.ExternalOrderID) == "" {
		writeErr(w, http.StatusBadRequest, "invalid webhook payload")
		return
	}
	sig := strings.TrimSpace(r.Header.Get("X-Webhook-Signature"))
	res, err := h.commerce.HandlePaymentWebhook(r.Context(), commerce.PaymentWebhookInput{
		Provider:        provider,
		ExternalOrderID: payload.ExternalOrderID,
		RawBody:         rawBody,
		Signature:       sig,
		PaidAt:          payload.PaidAt,
	})
	if errors.Is(err, commerce.ErrInvalidSignature) {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	if errors.Is(err, commerce.ErrOrderNotFound) {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Session & RBAC Helpers ---

func (h *Handler) requireSession(w http.ResponseWriter, r *http.Request) (auth.Session, audit.Actor, bool) {
	raw := extractSessionToken(r)
	if raw == "" {
		writeErr(w, http.StatusUnauthorized, "authentication required")
		return auth.Session{}, audit.Actor{}, false
	}
	sess, err := h.auth.AuthenticateSession(r.Context(), raw)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid or expired session")
		return auth.Session{}, audit.Actor{}, false
	}
	actor := audit.Actor{
		Type:      "user",
		ID:        sess.UserID,
		TenantID:  sess.TenantID,
		Role:      sess.Role,
		SessionID: sess.ID,
		ClientIP:  clientIP(r),
		UserAgent: r.UserAgent(),
	}
	return sess, actor, true
}

func (h *Handler) requirePerm(w http.ResponseWriter, r *http.Request, perm, targetTenantID string) (audit.Actor, bool) {
	_, actor, ok := h.requireSession(w, r)
	if !ok {
		return audit.Actor{}, false
	}
	authActor := auth.Actor{
		Type:      actor.Type,
		ID:        actor.ID,
		TenantID:  actor.TenantID,
		Role:      actor.Role,
		SessionID: actor.SessionID,
		ClientIP:  actor.ClientIP,
		UserAgent: actor.UserAgent,
	}
	if err := h.auth.Authorize(r.Context(), authActor, perm, targetTenantID); err != nil {
		writeErr(w, http.StatusForbidden, "forbidden")
		return audit.Actor{}, false
	}
	return actor, true
}

func extractSessionToken(r *http.Request) string {
	if authz := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(authz), "bearer ") {
		return strings.TrimSpace(authz[7:])
	}
	if c, err := r.Cookie(sessionCookieName); err == nil {
		return strings.TrimSpace(c.Value)
	}
	return ""
}

func clientIP(r *http.Request) string {
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		if idx := strings.IndexByte(xff, ','); idx > 0 {
			return strings.TrimSpace(xff[:idx])
		}
		return xff
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func maskKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) <= 8 {
		return "****"
	}
	return raw[:4] + "****" + raw[len(raw)-4:]
}

func decodeJSON(r *http.Request, dst any) error {
	defer func() { _ = r.Body.Close() }()
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}
