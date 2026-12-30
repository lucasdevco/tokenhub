// Package audit provides append-only security and administration audit logging
// with centralized recursive secret redaction and burst sampling for high-frequency probes.
package audit

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	pgstore "github.com/lucasdevco/tokenhub/internal/audit/internal/store/postgres"
	sqlitestore "github.com/lucasdevco/tokenhub/internal/audit/internal/store/sqlite"
	"github.com/lucasdevco/tokenhub/internal/infra/db"
	"github.com/lucasdevco/tokenhub/internal/infra/telemetry"
)

const (
	ResultSuccess = "success"
	ResultDenied  = "denied"
	ResultFailure = "failure"

	defaultSampleWindow     = 10 * time.Second
	defaultSampleBurstLimit = 5
	redactedPlaceholder     = "[REDACTED]"
)

// Actor identifies the principal performing an audited action.
type Actor struct {
	Type      string `json:"type"` // "user", "system", "webhook", "api_token", "anonymous"
	ID        string `json:"id"`
	TenantID  string `json:"tenant_id,omitempty"`
	Role      string `json:"role,omitempty"`
	SessionID string `json:"-"`
	ClientIP  string `json:"client_ip,omitempty"`
	UserAgent string `json:"user_agent,omitempty"`
}

// Event describes an audit event to be redacted and appended.
type Event struct {
	Actor         Actor
	Action        string
	ResourceType  string
	ResourceID    string
	Before        any
	After         any
	Result        string
	ReasonCode    string
	RequestID     string
	TraceID       string
	HighFrequency bool
}

// Record is an immutable row from audit_logs.
type Record struct {
	AuditID       string `json:"audit_id"`
	OccurredAt    int64  `json:"occurred_at"`
	ActorType     string `json:"actor_type"`
	ActorID       string `json:"actor_id"`
	TenantID      string `json:"tenant_id"`
	Action        string `json:"action"`
	ResourceType  string `json:"resource_type"`
	ResourceID    string `json:"resource_id"`
	BeforeSummary string `json:"before_summary"`
	AfterSummary  string `json:"after_summary"`
	Result        string `json:"result"`
	ReasonCode    string `json:"reason_code"`
	ClientIP      string `json:"client_ip"`
	UserAgent     string `json:"user_agent"`
	RequestID     string `json:"request_id"`
	TraceID       string `json:"trace_id"`
}

// QueryFilter restricts read-only audit log queries.
type QueryFilter struct {
	TenantID     string
	ActorID      string
	Action       string
	ResourceType string
	ResourceID   string
	Result       string
	SinceMs      int64
	UntilMs      int64
	Limit        int
}

// Options configures the append-only audit Service.
type Options struct {
	SampleWindow     time.Duration
	SampleBurstLimit int
	Now              func() time.Time
}

type sampleBucket struct {
	windowStart time.Time
	count       int
}

// Service appends redacted audit records and serves read-only queries.
// Update and Delete operations are intentionally absent.
type Service struct {
	store      *db.Store
	sq         *sqlitestore.Queries
	pg         *pgstore.Queries
	window     time.Duration
	burstLimit int
	now        func() time.Time

	mu      sync.Mutex
	buckets map[string]sampleBucket
}

func NewService(store *db.Store, opts Options) (*Service, error) {
	if store == nil {
		return nil, errors.New("audit: db store must not be nil")
	}
	window := opts.SampleWindow
	if window <= 0 {
		window = defaultSampleWindow
	}
	burst := opts.SampleBurstLimit
	if burst <= 0 {
		burst = defaultSampleBurstLimit
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{
		store:      store,
		sq:         sqlitestore.New(store.DB()),
		pg:         pgstore.New(store.DB()),
		window:     window,
		burstLimit: burst,
		now:        nowFn,
		buckets:    make(map[string]sampleBucket),
	}, nil
}

// RecordTx appends an audit log inside the caller's db.Tx so business writes
// and audit logs commit or roll back atomically. Transactional writes are never sampled out.
func (s *Service) RecordTx(ctx context.Context, tx db.Tx, ev Event) (Record, error) {
	rec := s.buildRecord(ctx, ev)
	if err := s.insertTx(ctx, tx, rec); err != nil {
		return Record{}, err
	}
	return rec, nil
}

// Record appends an audit log outside an existing transaction. When ev.HighFrequency
// is true, excess events within the sampling window are dropped to prevent audit storage DoS.
func (s *Service) Record(ctx context.Context, ev Event) (Record, bool, error) {
	if ev.HighFrequency && !s.allowSample(ev) {
		return Record{}, false, nil
	}
	rec := s.buildRecord(ctx, ev)
	err := s.store.InTx(ctx, func(tx db.Tx) error {
		return s.insertTx(ctx, tx, rec)
	})
	if err != nil {
		return Record{}, false, err
	}
	return rec, true, nil
}

// Query returns append-only audit logs matching f, newest first.
func (s *Service) Query(ctx context.Context, f QueryFilter) ([]Record, error) {
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if s.store.Dialect() == db.DialectPostgres {
		rows, err := s.pg.ListAuditLogs(ctx, pgstore.ListAuditLogsParams{
			TenantID:     strings.TrimSpace(f.TenantID),
			ActorID:      strings.TrimSpace(f.ActorID),
			Action:       strings.TrimSpace(f.Action),
			ResourceType: strings.TrimSpace(f.ResourceType),
			ResourceID:   strings.TrimSpace(f.ResourceID),
			Result:       strings.TrimSpace(f.Result),
			SinceMs:      f.SinceMs,
			UntilMs:      f.UntilMs,
			QueryLimit:   int32(limit),
		})
		if err != nil {
			return nil, err
		}
		out := make([]Record, 0, len(rows))
		for _, r := range rows {
			out = append(out, Record{
				AuditID: r.AuditID, OccurredAt: r.OccurredAt, ActorType: r.ActorType,
				ActorID: r.ActorID, TenantID: r.TenantID, Action: r.Action,
				ResourceType: r.ResourceType, ResourceID: r.ResourceID,
				BeforeSummary: r.BeforeSummary, AfterSummary: r.AfterSummary,
				Result: r.Result, ReasonCode: r.ReasonCode, ClientIP: r.ClientIp,
				UserAgent: r.UserAgent, RequestID: r.RequestID, TraceID: r.TraceID,
			})
		}
		return out, nil
	}
	rows, err := s.sq.ListAuditLogs(ctx, sqlitestore.ListAuditLogsParams{
		TenantID:     strings.TrimSpace(f.TenantID),
		ActorID:      strings.TrimSpace(f.ActorID),
		Action:       strings.TrimSpace(f.Action),
		ResourceType: strings.TrimSpace(f.ResourceType),
		ResourceID:   strings.TrimSpace(f.ResourceID),
		Result:       strings.TrimSpace(f.Result),
		SinceMs:      f.SinceMs,
		UntilMs:      f.UntilMs,
		QueryLimit:   int64(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0, len(rows))
	for _, r := range rows {
		out = append(out, Record{
			AuditID: r.AuditID, OccurredAt: r.OccurredAt, ActorType: r.ActorType,
			ActorID: r.ActorID, TenantID: r.TenantID, Action: r.Action,
			ResourceType: r.ResourceType, ResourceID: r.ResourceID,
			BeforeSummary: r.BeforeSummary, AfterSummary: r.AfterSummary,
			Result: r.Result, ReasonCode: r.ReasonCode, ClientIP: r.ClientIp,
			UserAgent: r.UserAgent, RequestID: r.RequestID, TraceID: r.TraceID,
		})
	}
	return out, nil
}

func (s *Service) buildRecord(ctx context.Context, ev Event) Record {
	actorType := strings.TrimSpace(ev.Actor.Type)
	if actorType == "" {
		actorType = "system"
	}
	actorID := strings.TrimSpace(ev.Actor.ID)
	if actorID == "" {
		actorID = "system"
	}
	result := strings.TrimSpace(ev.Result)
	if result == "" {
		result = ResultSuccess
	}
	reqID := strings.TrimSpace(ev.RequestID)
	if reqID == "" {
		reqID = telemetry.RequestID(ctx)
	}
	traceID := strings.TrimSpace(ev.TraceID)
	if traceID == "" {
		traceID = telemetry.TraceID(ctx)
	}
	return Record{
		AuditID:       "aud_" + uuid.NewString(),
		OccurredAt:    s.now().UTC().UnixMilli(),
		ActorType:     actorType,
		ActorID:       actorID,
		TenantID:      strings.TrimSpace(ev.Actor.TenantID),
		Action:        strings.TrimSpace(ev.Action),
		ResourceType:  strings.TrimSpace(ev.ResourceType),
		ResourceID:    strings.TrimSpace(ev.ResourceID),
		BeforeSummary: RedactSummary(ev.Before),
		AfterSummary:  RedactSummary(ev.After),
		Result:        result,
		ReasonCode:    strings.TrimSpace(ev.ReasonCode),
		ClientIP:      strings.TrimSpace(ev.Actor.ClientIP),
		UserAgent:     strings.TrimSpace(ev.Actor.UserAgent),
		RequestID:     reqID,
		TraceID:       traceID,
	}
}

func (s *Service) insertTx(ctx context.Context, tx db.Tx, r Record) error {
	if tx.Dialect() == db.DialectPostgres {
		return s.pg.WithTx(tx.SQLTx()).InsertAuditLog(ctx, pgstore.InsertAuditLogParams{
			AuditID: r.AuditID, OccurredAt: r.OccurredAt, ActorType: r.ActorType,
			ActorID: r.ActorID, TenantID: r.TenantID, Action: r.Action,
			ResourceType: r.ResourceType, ResourceID: r.ResourceID,
			BeforeSummary: r.BeforeSummary, AfterSummary: r.AfterSummary,
			Result: r.Result, ReasonCode: r.ReasonCode, ClientIp: r.ClientIP,
			UserAgent: r.UserAgent, RequestID: r.RequestID, TraceID: r.TraceID,
		})
	}
	return s.sq.WithTx(tx.SQLTx()).InsertAuditLog(ctx, sqlitestore.InsertAuditLogParams{
		AuditID: r.AuditID, OccurredAt: r.OccurredAt, ActorType: r.ActorType,
		ActorID: r.ActorID, TenantID: r.TenantID, Action: r.Action,
		ResourceType: r.ResourceType, ResourceID: r.ResourceID,
		BeforeSummary: r.BeforeSummary, AfterSummary: r.AfterSummary,
		Result: r.Result, ReasonCode: r.ReasonCode, ClientIp: r.ClientIP,
		UserAgent: r.UserAgent, RequestID: r.RequestID, TraceID: r.TraceID,
	})
}

func (s *Service) allowSample(ev Event) bool {
	key := ev.Action + "|" + ev.Actor.ID + "|" + ev.Actor.ClientIP
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.buckets) > 4096 {
		for k, b := range s.buckets {
			if now.Sub(b.windowStart) >= s.window {
				delete(s.buckets, k)
			}
		}
	}
	b := s.buckets[key]
	if b.windowStart.IsZero() || now.Sub(b.windowStart) >= s.window {
		s.buckets[key] = sampleBucket{windowStart: now, count: 1}
		return true
	}
	if b.count >= s.burstLimit {
		return false
	}
	b.count++
	s.buckets[key] = b
	return true
}

// RedactSummary serializes v into compact JSON with all sensitive fields
// recursively scrubbed so credentials, hashes, tokens, and secrets never enter audit_logs.
func RedactSummary(v any) string {
	if v == nil {
		return ""
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return redactedPlaceholder
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return redactedPlaceholder
	}
	scrubbed := redactValue(decoded)
	out, err := json.Marshal(scrubbed)
	if err != nil {
		return redactedPlaceholder
	}
	return string(out)
}

func redactValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, elem := range val {
			if isSensitiveKey(k) {
				out[k] = redactedPlaceholder
				continue
			}
			out[k] = redactValue(elem)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = redactValue(elem)
		}
		return out
	case string:
		return redactStringValue(val)
	default:
		return val
	}
}

var sensitiveKeySubstrings = []string{
	"password",
	"passwd",
	"secret",
	"api_key",
	"apikey",
	"client_key",
	"backend_key",
	"signing_key",
	"access_key",
	"encryption_key",
	"webhook_key",
	"private_key",
	"privatekey",
	"token",
	"session",
	"recovery",
	"authorization",
	"cookie",
	"credential",
	"passphrase",
	"code_verifier",
	"signature",
	"jwt",
	"bearer",
	"hmac",
	"plaintext",
	"_hash",
}

var safeNonSecretKeys = map[string]bool{
	"token_prefix":    true,
	"token_id":        true,
	"token_count":     true,
	"session_id":      true,
	"credential_id":   true,
	"key_id":          true,
	"archive_key":     true,
	"bucket_key":      true,
	"object_key":      true,
	"cache_key":       true,
	"idempotency_key": true,
	"public_key":      true,
	"public_key_pem":  true,
	"active_hash":     true,
	"passkey":         true,
}

func isSensitiveKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if safeNonSecretKeys[lower] || strings.HasSuffix(lower, "_tokens") {
		return false
	}
	if lower == "key" || strings.HasSuffix(lower, "_key") || strings.HasSuffix(lower, "key") {
		return true
	}
	for _, sub := range sensitiveKeySubstrings {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	return false
}

func redactStringValue(s string) string {
	trimmed := strings.TrimSpace(s)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "bearer ") ||
		strings.HasPrefix(trimmed, "sk-") ||
		(strings.HasPrefix(trimmed, "th_live_") && len(trimmed) > 16) ||
		strings.Contains(trimmed, "BEGIN PRIVATE KEY") {
		return redactedPlaceholder
	}
	return s
}
