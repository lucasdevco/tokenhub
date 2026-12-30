// Package obslog manages request observability logs with split metadata
// (obs_request_logs) and hot payload (obs_request_payloads) tables, shared by
// both local observer mode (SQLite) and multi-tenant server mode (SQLite/PostgreSQL).
// When archiving is enabled, hot payloads are flushed to a pluggable S3-interface
// ObjectStore (defaulting to local disk in single-node/local mode) and deleted from
// obs_request_payloads, while metadata remains in DB and detail queries fall back
// transparently to the archive.
package obslog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/lucasdevco/tokenhub/internal/infra/db"
	"github.com/lucasdevco/tokenhub/internal/infra/telemetry"
	pgstore "github.com/lucasdevco/tokenhub/internal/obslog/internal/store/postgres"
	sqlitestore "github.com/lucasdevco/tokenhub/internal/obslog/internal/store/sqlite"
)

const (
	PayloadStateDB       = "db"
	PayloadStateArchived = "archived"
	PayloadStateNone     = "none"

	DefaultLocalDBFilename      = "tokenhub.db"
	DefaultLocalMaxPayloadBytes = 10 << 20 // 10 MiB

	defaultMaxPayloadBytes = 256 << 10 // 256 KiB (server default)
)

// LocalDBPath returns the default SQLite observability database path inside dir.
func LocalDBPath(dir string) string { return filepath.Join(dir, DefaultLocalDBFilename) }

// OpenLocalStore initializes only the observability tables on an already-opened
// SQLite *sql.DB by applying the canonical embedded 0006_obs_logs.sql migration
// (without running server-only Core DB migrations).
func OpenLocalStore(ctx context.Context, raw *sql.DB) (*db.Store, error) {
	if raw == nil {
		return nil, errors.New("obslog: sqlite db handle must not be nil")
	}
	store, err := db.New(raw, db.DialectSQLite)
	if err != nil {
		return nil, err
	}
	if err := store.ApplyEmbeddedSQL(ctx, "0006_obs_logs.sql"); err != nil {
		return nil, fmt.Errorf("obslog: init local sqlite schema: %w", err)
	}
	return store, nil
}

var (
	ErrNotFound         = errors.New("obslog: request log not found")
	ErrArchiveDisabled  = errors.New("obslog: archive store is not configured")
	sensitiveHeaderKeys = map[string]bool{
		"authorization":       true,
		"x-api-key":           true,
		"x-goog-api-key":      true,
		"cookie":              true,
		"set-cookie":          true,
		"proxy-authorization": true,
		"proxy-authenticate":  true,
		"x-webhook-signature": true,
	}
)

// ObjectStore is the narrow S3-compatible blob store interface for archiving
// request/response payloads.
type ObjectStore interface {
	Put(ctx context.Context, key string, data []byte, contentType string) error
	Get(ctx context.Context, key string) ([]byte, error)
}

// Options configures the obslog Service.
type Options struct {
	Store           *db.Store
	ArchiveStore    ObjectStore
	CapturePayloads bool
	MaxPayloadBytes int
	Now             func() time.Time
	OnChange        func()
}

// RuntimeConfig updates mutable runtime settings on an active Service without
// reopening the underlying database handle.
type RuntimeConfig struct {
	ArchiveStore    ObjectStore
	CapturePayloads bool
	MaxPayloadBytes int
}

type AttemptSummary struct {
	AttemptID    string `json:"attempt_id"`
	AttemptIndex int    `json:"attempt_index"`
	ChannelID    string `json:"channel_id,omitempty"`
	ChannelName  string `json:"channel_name,omitempty"`
	StatusCode   int    `json:"status_code,omitempty"`
	Error        string `json:"error,omitempty"`
}

type RecordInput struct {
	RequestID        string
	TraceID          string
	TenantID         string
	TokenID          string
	ChannelID        string
	ChannelName      string
	Protocol         string
	Model            string
	UpstreamModel    string
	Method           string
	Path             string
	StatusCode       int
	Streamed         bool
	PartialStream    bool
	AttemptCount     int
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	ReasoningTokens  int64
	TTFTMs           int64
	DurationMs       int64
	ErrorMessage     string
	RequestHeaders   http.Header
	RequestBody      []byte
	ResponseHeaders  map[string]string
	ResponseBody     []byte
	Attempts         []AttemptSummary
	StartedAt        int64
	CompletedAt      int64
}

type RequestMeta struct {
	RequestID        string `json:"request_id"`
	TraceID          string `json:"trace_id"`
	TenantID         string `json:"tenant_id"`
	TokenID          string `json:"token_id"`
	ChannelID        string `json:"channel_id"`
	ChannelName      string `json:"channel_name"`
	Protocol         string `json:"protocol"`
	Model            string `json:"model"`
	UpstreamModel    string `json:"upstream_model"`
	Method           string `json:"method"`
	Path             string `json:"path"`
	StatusCode       int    `json:"status_code"`
	Streamed         bool   `json:"streamed"`
	PartialStream    bool   `json:"partial_stream"`
	AttemptCount     int    `json:"attempt_count"`
	InputTokens      int64  `json:"input_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	CacheReadTokens  int64  `json:"cache_read_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
	ReasoningTokens  int64  `json:"reasoning_tokens"`
	TTFTMs           int64  `json:"ttft_ms"`
	DurationMs       int64  `json:"duration_ms"`
	ErrorMessage     string `json:"error_message,omitempty"`
	PayloadState     string `json:"payload_state"` // "db", "archived", "none"
	ArchiveKey       string `json:"archive_key,omitempty"`
	ArchivedAt       int64  `json:"archived_at,omitempty"`
	StartedAt        int64  `json:"started_at"`
	CompletedAt      int64  `json:"completed_at"`
}

type Payload struct {
	RequestHeaders  map[string]string `json:"request_headers"`
	RequestBody     string            `json:"request_body"`
	ResponseHeaders map[string]string `json:"response_headers"`
	ResponseBody    string            `json:"response_body"`
	Attempts        []AttemptSummary  `json:"attempts"`
}

type Detail struct {
	RequestMeta
	Payload            *Payload `json:"payload,omitempty"`
	PayloadSource      string   `json:"payload_source"` // "db", "archive", "none"
	ArchiveUnavailable bool     `json:"archive_unavailable,omitempty"`
}

type ListFilter struct {
	TenantID     string
	Model        string
	StatusCode   int
	PayloadState string
	Limit        int
}

type Cursor struct {
	StartedAt int64
	RequestID string
}

func EncodeCursor(c Cursor) string {
	raw := fmt.Sprintf("%d:%s", c.StartedAt, c.RequestID)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func ParseCursor(value string) (Cursor, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return Cursor{}, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return Cursor{}, fmt.Errorf("invalid cursor")
	}
	tsStr, reqID, ok := strings.Cut(string(raw), ":")
	if !ok || reqID == "" {
		return Cursor{}, fmt.Errorf("invalid cursor")
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil || ts <= 0 {
		return Cursor{}, fmt.Errorf("invalid cursor")
	}
	return Cursor{StartedAt: ts, RequestID: reqID}, nil
}

type PageQuery struct {
	TenantID string
	SinceMs  int64
	State    string // "", "errors", "completed"
	Method   string
	Search   string
	Cursor   Cursor
	Limit    int
	Offset   int
	BucketMs int64
}

type PageItem struct {
	RequestMeta
	RequestBytes  int64
	ResponseBytes int64
}

type HistogramBucket struct {
	StartedMs int64
	Count     int64
}

type PageResult struct {
	Items      []PageItem
	Total      int64
	All        int64
	Errors     int64
	Buckets    []HistogramBucket
	NextCursor string
}

type ArchiveReport struct {
	Archived          int   `json:"archived"`
	Failed            int   `json:"failed"`
	RemainingPayloads int64 `json:"remaining_payloads"`
}

type Service struct {
	store    *db.Store
	sq       *sqlitestore.Queries
	pg       *pgstore.Queries
	now      func() time.Time
	onChange func()

	mu              sync.RWMutex
	archiveStore    ObjectStore
	capturePayloads bool
	maxPayloadBytes int
}

func NewService(opts Options) (*Service, error) {
	if opts.Store == nil {
		return nil, errors.New("obslog: db store must not be nil")
	}
	maxBytes := opts.MaxPayloadBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxPayloadBytes
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{
		store:           opts.Store,
		sq:              sqlitestore.New(opts.Store.DB()),
		pg:              pgstore.New(opts.Store.DB()),
		archiveStore:    opts.ArchiveStore,
		capturePayloads: opts.CapturePayloads,
		maxPayloadBytes: maxBytes,
		now:             nowFn,
		onChange:        opts.OnChange,
	}, nil
}

// Configure updates archive store, payload capture toggle, and max payload bytes
// atomically for live configuration reloads.
func (s *Service) Configure(cfg RuntimeConfig) {
	s.mu.Lock()
	s.archiveStore = cfg.ArchiveStore
	s.capturePayloads = cfg.CapturePayloads
	if cfg.MaxPayloadBytes > 0 {
		s.maxPayloadBytes = cfg.MaxPayloadBytes
	}
	s.mu.Unlock()
}

func (s *Service) runtimeSettings() (ObjectStore, bool, int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.archiveStore, s.capturePayloads, s.maxPayloadBytes
}

func (s *Service) notifyChange() {
	if s.onChange != nil {
		s.onChange()
	}
}

// Record persists request metadata into obs_request_logs and (when payload capture
// is enabled) redacted request/response bodies into obs_request_payloads in one tx.
func (s *Service) Record(ctx context.Context, in RecordInput) error {
	_, capturePayloads, maxPayloadBytes := s.runtimeSettings()

	nowMs := s.now().UTC().UnixMilli()
	reqID := strings.TrimSpace(in.RequestID)
	if reqID == "" {
		reqID = telemetry.RequestID(ctx)
	}
	if reqID == "" {
		reqID = "req_" + uuid.NewString()
	}
	traceID := strings.TrimSpace(in.TraceID)
	if traceID == "" {
		traceID = telemetry.TraceID(ctx)
	}
	startedAt := in.StartedAt
	if startedAt <= 0 {
		startedAt = nowMs
	}
	completedAt := in.CompletedAt
	if completedAt <= 0 {
		completedAt = nowMs
	}
	attemptCount := in.AttemptCount
	if attemptCount <= 0 {
		attemptCount = 1
	}

	payloadState := PayloadStateNone
	if capturePayloads {
		payloadState = PayloadStateDB
	}

	reqHeadersJSON := marshalJSON(redactHTTPHeaders(in.RequestHeaders), "{}")
	respHeadersJSON := marshalJSON(redactMapHeaders(in.ResponseHeaders), "{}")
	attemptsJSON := marshalJSON(in.Attempts, "[]")
	reqBody := truncateUTF8(in.RequestBody, maxPayloadBytes)
	respBody := truncateUTF8(in.ResponseBody, maxPayloadBytes)

	err := s.store.InTx(ctx, func(tx db.Tx) error {
		if tx.Dialect() == db.DialectPostgres {
			q := s.pg.WithTx(tx.SQLTx())
			if err := q.InsertObsRequestLog(ctx, pgstore.InsertObsRequestLogParams{
				RequestID: reqID, TraceID: traceID, TenantID: in.TenantID, TokenID: in.TokenID,
				ChannelID: in.ChannelID, ChannelName: in.ChannelName, Protocol: in.Protocol,
				Model: in.Model, UpstreamModel: in.UpstreamModel, Method: in.Method, Path: in.Path,
				StatusCode: int32(in.StatusCode), Streamed: bool32(in.Streamed), PartialStream: bool32(in.PartialStream),
				AttemptCount: int32(attemptCount), InputTokens: in.InputTokens, OutputTokens: in.OutputTokens,
				CacheReadTokens: in.CacheReadTokens, CacheWriteTokens: in.CacheWriteTokens,
				ReasoningTokens: in.ReasoningTokens, TtftMs: in.TTFTMs, DurationMs: in.DurationMs,
				ErrorMessage: in.ErrorMessage, PayloadState: payloadState, ArchiveKey: "", ArchivedAt: 0,
				StartedAt: startedAt, CompletedAt: completedAt,
			}); err != nil {
				return err
			}
			if capturePayloads {
				return q.InsertObsRequestPayload(ctx, pgstore.InsertObsRequestPayloadParams{
					RequestID: reqID, RequestHeadersJson: reqHeadersJSON, RequestBody: reqBody,
					ResponseHeadersJson: respHeadersJSON, ResponseBody: respBody,
					AttemptsJson: attemptsJSON, CreatedAt: completedAt,
				})
			}
			return nil
		}

		q := s.sq.WithTx(tx.SQLTx())
		if err := q.InsertObsRequestLog(ctx, sqlitestore.InsertObsRequestLogParams{
			RequestID: reqID, TraceID: traceID, TenantID: in.TenantID, TokenID: in.TokenID,
			ChannelID: in.ChannelID, ChannelName: in.ChannelName, Protocol: in.Protocol,
			Model: in.Model, UpstreamModel: in.UpstreamModel, Method: in.Method, Path: in.Path,
			StatusCode: int64(in.StatusCode), Streamed: bool64(in.Streamed), PartialStream: bool64(in.PartialStream),
			AttemptCount: int64(attemptCount), InputTokens: in.InputTokens, OutputTokens: in.OutputTokens,
			CacheReadTokens: in.CacheReadTokens, CacheWriteTokens: in.CacheWriteTokens,
			ReasoningTokens: in.ReasoningTokens, TtftMs: in.TTFTMs, DurationMs: in.DurationMs,
			ErrorMessage: in.ErrorMessage, PayloadState: payloadState, ArchiveKey: "", ArchivedAt: 0,
			StartedAt: startedAt, CompletedAt: completedAt,
		}); err != nil {
			return err
		}
		if capturePayloads {
			return q.InsertObsRequestPayload(ctx, sqlitestore.InsertObsRequestPayloadParams{
				RequestID: reqID, RequestHeadersJson: reqHeadersJSON, RequestBody: reqBody,
				ResponseHeadersJson: respHeadersJSON, ResponseBody: respBody,
				AttemptsJson: attemptsJSON, CreatedAt: completedAt,
			})
		}
		return nil
	})
	if err == nil {
		s.notifyChange()
	}
	return err
}

// List queries only the obs_request_logs metadata table, newest first.
func (s *Service) List(ctx context.Context, f ListFilter) ([]RequestMeta, error) {
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if s.store.Dialect() == db.DialectPostgres {
		rows, err := s.pg.ListObsRequestLogs(ctx, pgstore.ListObsRequestLogsParams{
			TenantID: strings.TrimSpace(f.TenantID), Model: strings.TrimSpace(f.Model),
			StatusCode: int32(f.StatusCode), PayloadState: strings.TrimSpace(f.PayloadState),
			QueryLimit: int32(limit),
		})
		if err != nil {
			return nil, err
		}
		out := make([]RequestMeta, 0, len(rows))
		for _, r := range rows {
			out = append(out, pgMeta(r))
		}
		return out, nil
	}
	rows, err := s.sq.ListObsRequestLogs(ctx, sqlitestore.ListObsRequestLogsParams{
		TenantID: strings.TrimSpace(f.TenantID), Model: strings.TrimSpace(f.Model),
		StatusCode: int64(f.StatusCode), PayloadState: strings.TrimSpace(f.PayloadState),
		QueryLimit: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]RequestMeta, 0, len(rows))
	for _, r := range rows {
		out = append(out, sqliteMeta(r))
	}
	return out, nil
}

// QueryPage returns paginated, filtered logs with payload byte sizes, overall
// counters, and optional time-bucket histogram data.
func (s *Service) QueryPage(ctx context.Context, q PageQuery) (PageResult, error) {
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	offset := q.Offset
	if offset < 0 || q.Cursor.StartedAt > 0 {
		offset = 0
	}
	tenant := strings.TrimSpace(q.TenantID)
	state := strings.TrimSpace(q.State)
	method := strings.ToUpper(strings.TrimSpace(q.Method))
	searchLike := ""
	if trimmed := strings.ToLower(strings.TrimSpace(q.Search)); trimmed != "" {
		searchLike = "%" + trimmed + "%"
	}

	var res PageResult
	if s.store.Dialect() == db.DialectPostgres {
		rows, err := s.pg.ListObsRequestLogsPage(ctx, pgstore.ListObsRequestLogsPageParams{
			TenantID: tenant, SinceMs: q.SinceMs, State: state, Method: method, SearchLike: searchLike,
			CursorStartedAt: q.Cursor.StartedAt, CursorID: q.Cursor.RequestID,
			QueryLimit: int32(limit + 1), QueryOffset: int32(offset),
		})
		if err != nil {
			return res, err
		}
		hasMore := len(rows) > limit
		if hasMore {
			rows = rows[:limit]
		}
		res.Items = make([]PageItem, 0, len(rows))
		for _, r := range rows {
			res.Items = append(res.Items, PageItem{
				RequestMeta:   pgPageMeta(r),
				RequestBytes:  r.RequestBytes,
				ResponseBytes: r.ResponseBytes,
			})
		}
		if hasMore && len(res.Items) > 0 {
			last := res.Items[len(res.Items)-1]
			res.NextCursor = EncodeCursor(Cursor{StartedAt: last.StartedAt, RequestID: last.RequestID})
		}
		total, err := s.pg.CountObsRequestLogsPage(ctx, pgstore.CountObsRequestLogsPageParams{
			TenantID: tenant, SinceMs: q.SinceMs, State: state, Method: method, SearchLike: searchLike,
		})
		if err != nil {
			return res, err
		}
		res.Total = total
		stats, err := s.pg.GetObsRequestLogsStats(ctx, tenant)
		if err != nil {
			return res, err
		}
		res.All = stats.TotalAll
		res.Errors = stats.TotalErrors
		if q.BucketMs > 0 {
			bRows, err := s.pg.ListObsRequestLogBuckets(ctx, pgstore.ListObsRequestLogBucketsParams{
				BucketMs: q.BucketMs, TenantID: tenant, SinceMs: q.SinceMs, State: state, Method: method, SearchLike: searchLike,
			})
			if err != nil {
				return res, err
			}
			res.Buckets = make([]HistogramBucket, 0, len(bRows))
			for _, b := range bRows {
				res.Buckets = append(res.Buckets, HistogramBucket{StartedMs: b.BucketMsStart, Count: b.Cnt})
			}
		}
		return res, nil
	}

	rows, err := s.sq.ListObsRequestLogsPage(ctx, sqlitestore.ListObsRequestLogsPageParams{
		TenantID: tenant, SinceMs: q.SinceMs, State: state, Method: method, SearchLike: searchLike,
		CursorStartedAt: q.Cursor.StartedAt, CursorID: q.Cursor.RequestID,
		QueryLimit: int64(limit + 1), QueryOffset: int64(offset),
	})
	if err != nil {
		return res, err
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	res.Items = make([]PageItem, 0, len(rows))
	for _, r := range rows {
		res.Items = append(res.Items, PageItem{
			RequestMeta:   sqlitePageMeta(r),
			RequestBytes:  r.RequestBytes,
			ResponseBytes: r.ResponseBytes,
		})
	}
	if hasMore && len(res.Items) > 0 {
		last := res.Items[len(res.Items)-1]
		res.NextCursor = EncodeCursor(Cursor{StartedAt: last.StartedAt, RequestID: last.RequestID})
	}
	total, err := s.sq.CountObsRequestLogsPage(ctx, sqlitestore.CountObsRequestLogsPageParams{
		TenantID: tenant, SinceMs: q.SinceMs, State: state, Method: method, SearchLike: searchLike,
	})
	if err != nil {
		return res, err
	}
	res.Total = total
	stats, err := s.sq.GetObsRequestLogsStats(ctx, tenant)
	if err != nil {
		return res, err
	}
	res.All = stats.TotalAll
	res.Errors = stats.TotalErrors
	if q.BucketMs > 0 {
		bRows, err := s.sq.ListObsRequestLogBuckets(ctx, sqlitestore.ListObsRequestLogBucketsParams{
			BucketMs: q.BucketMs, TenantID: tenant, SinceMs: q.SinceMs, State: state, Method: method, SearchLike: searchLike,
		})
		if err != nil {
			return res, err
		}
		res.Buckets = make([]HistogramBucket, 0, len(bRows))
		for _, b := range bRows {
			res.Buckets = append(res.Buckets, HistogramBucket{StartedMs: b.BucketMsStart, Count: b.Cnt})
		}
	}
	return res, nil
}

// GetDetail returns metadata plus request/response payloads, automatically falling
// back to the configured ObjectStore archive when payload_state == "archived".
func (s *Service) GetDetail(ctx context.Context, requestID string) (Detail, error) {
	archiveStore, _, _ := s.runtimeSettings()

	meta, err := s.getMeta(ctx, requestID)
	if errors.Is(err, sql.ErrNoRows) {
		return Detail{}, ErrNotFound
	}
	if err != nil {
		return Detail{}, err
	}
	detail := Detail{RequestMeta: meta, PayloadSource: PayloadStateNone}

	switch meta.PayloadState {
	case PayloadStateDB:
		p, pErr := s.getPayloadFromDB(ctx, requestID)
		if pErr == nil {
			detail.Payload = &p
			detail.PayloadSource = PayloadStateDB
		}
	case PayloadStateArchived:
		if archiveStore == nil || strings.TrimSpace(meta.ArchiveKey) == "" {
			detail.ArchiveUnavailable = true
			return detail, nil
		}
		raw, gErr := archiveStore.Get(ctx, meta.ArchiveKey)
		if gErr != nil {
			detail.ArchiveUnavailable = true
			return detail, nil
		}
		var p Payload
		if json.Unmarshal(raw, &p) == nil {
			detail.Payload = &p
			detail.PayloadSource = "archive"
		} else {
			detail.ArchiveUnavailable = true
		}
	}
	return detail, nil
}

type archiveCandidate struct {
	RequestID           string
	StartedAt           int64
	RequestHeadersJSON  string
	RequestBody         string
	ResponseHeadersJSON string
	ResponseBody        string
	AttemptsJSON        string
}

// Archive writes eligible hot payloads from obs_request_payloads to ObjectStore
// (S3 or local FSObjectStore), marks obs_request_logs.payload_state='archived',
// and deletes archived rows from obs_request_payloads.
// Safety invariant: ObjectStore.Put MUST succeed before the DB row is deleted.
func (s *Service) Archive(ctx context.Context, beforeMs int64, batchSize int) (ArchiveReport, error) {
	archiveStore, _, _ := s.runtimeSettings()
	if archiveStore == nil {
		return ArchiveReport{}, ErrArchiveDisabled
	}
	if beforeMs <= 0 {
		beforeMs = s.now().UTC().UnixMilli()
	}
	if batchSize <= 0 || batchSize > 1000 {
		batchSize = 200
	}

	candidates, err := s.listArchiveCandidates(ctx, beforeMs, batchSize)
	if err != nil {
		return ArchiveReport{}, err
	}

	var report ArchiveReport
	nowMs := s.now().UTC().UnixMilli()
	for _, c := range candidates {
		payload := decodePayload(c.RequestHeadersJSON, c.RequestBody, c.ResponseHeadersJSON, c.ResponseBody, c.AttemptsJSON)
		bundle, err := json.Marshal(payload)
		if err != nil {
			report.Failed++
			continue
		}
		started := time.UnixMilli(c.StartedAt).UTC()
		archiveKey := path.Join("archives", started.Format("2006/01/02"), sanitizeKeySegment(c.RequestID)+".json")

		// 1. Write to ObjectStore first; never delete DB payload if Put fails.
		if err := archiveStore.Put(ctx, archiveKey, bundle, "application/json"); err != nil {
			report.Failed++
			continue
		}

		// 2. Atomically mark metadata archived and delete hot payload row.
		err = s.store.InTx(ctx, func(tx db.Tx) error {
			if tx.Dialect() == db.DialectPostgres {
				q := s.pg.WithTx(tx.SQLTx())
				if _, err := q.MarkObsRequestLogArchived(ctx, pgstore.MarkObsRequestLogArchivedParams{
					ArchiveKey: archiveKey, ArchivedAt: nowMs, RequestID: c.RequestID,
				}); err != nil {
					return err
				}
				return q.DeleteObsRequestPayload(ctx, c.RequestID)
			}
			q := s.sq.WithTx(tx.SQLTx())
			if _, err := q.MarkObsRequestLogArchived(ctx, sqlitestore.MarkObsRequestLogArchivedParams{
				ArchiveKey: archiveKey, ArchivedAt: nowMs, RequestID: c.RequestID,
			}); err != nil {
				return err
			}
			return q.DeleteObsRequestPayload(ctx, c.RequestID)
		})
		if err != nil {
			report.Failed++
			continue
		}
		report.Archived++
	}

	if report.Archived > 0 {
		_ = s.store.ReclaimSpace(ctx)
		s.notifyChange()
	}

	remaining, err := s.CountPayloads(ctx)
	if err == nil {
		report.RemainingPayloads = remaining
	}
	return report, nil
}

// PruneBefore deletes request logs and hot payloads older than beforeMs and
// triggers SQLite incremental_vacuum to reclaim freed pages.
func (s *Service) PruneBefore(ctx context.Context, beforeMs int64) (int64, error) {
	if beforeMs <= 0 {
		return 0, nil
	}
	var deleted int64
	err := s.store.InTx(ctx, func(tx db.Tx) error {
		if tx.Dialect() == db.DialectPostgres {
			q := s.pg.WithTx(tx.SQLTx())
			if err := q.DeleteObsPayloadsBefore(ctx, beforeMs); err != nil {
				return err
			}
			n, err := q.DeleteObsLogsBefore(ctx, beforeMs)
			deleted = n
			return err
		}
		q := s.sq.WithTx(tx.SQLTx())
		if err := q.DeleteObsPayloadsBefore(ctx, beforeMs); err != nil {
			return err
		}
		n, err := q.DeleteObsLogsBefore(ctx, beforeMs)
		deleted = n
		return err
	})
	if err != nil {
		return 0, err
	}
	if deleted > 0 {
		_ = s.store.ReclaimSpace(ctx)
		s.notifyChange()
	}
	return deleted, nil
}

// CountPayloads returns the number of hot payload rows remaining in obs_request_payloads.
func (s *Service) CountPayloads(ctx context.Context) (int64, error) {
	if s.store.Dialect() == db.DialectPostgres {
		return s.pg.CountObsRequestPayloads(ctx)
	}
	return s.sq.CountObsRequestPayloads(ctx)
}

// FormatRequestWire renders a persisted request into standard HTTP/1.1 wire format
// for the log inspector's incremental CaptureDecoder.
func FormatRequestWire(meta RequestMeta, p *Payload) []byte {
	method := strings.TrimSpace(meta.Method)
	if method == "" {
		method = http.MethodPost
	}
	reqPath := strings.TrimSpace(meta.Path)
	if reqPath == "" {
		reqPath = "/"
	}
	var headers map[string]string
	var body string
	if p != nil {
		headers = p.RequestHeaders
		body = p.RequestBody
	}
	return formatHTTPWire(method+" "+reqPath+" HTTP/1.1", headers, []byte(body))
}

// FormatResponseWire renders a persisted response into standard HTTP/1.1 wire format
// for the log inspector's incremental CaptureDecoder.
func FormatResponseWire(meta RequestMeta, p *Payload) []byte {
	status := meta.StatusCode
	if status == 0 {
		if meta.ErrorMessage != "" {
			status = http.StatusBadGateway
		} else {
			status = http.StatusOK
		}
	}
	statusText := http.StatusText(status)
	startLine := fmt.Sprintf("HTTP/1.1 %d %s", status, statusText)
	var headers map[string]string
	var body []byte
	if p != nil {
		headers = p.ResponseHeaders
		body = []byte(p.ResponseBody)
	}
	if len(body) == 0 && meta.ErrorMessage != "" {
		body = []byte(meta.ErrorMessage)
	}
	return formatHTTPWire(startLine, headers, body)
}

func formatHTTPWire(startLine string, headers map[string]string, body []byte) []byte {
	var buf bytes.Buffer
	buf.WriteString(startLine)
	buf.WriteString("\r\n")
	if len(headers) > 0 {
		keys := make([]string, 0, len(headers))
		for k := range headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			buf.WriteString(k)
			buf.WriteString(": ")
			buf.WriteString(headers[k])
			buf.WriteString("\r\n")
		}
	}
	buf.WriteString("\r\n")
	if len(body) > 0 {
		buf.Write(body)
	}
	return buf.Bytes()
}

// --- Internal helpers ---

func (s *Service) getMeta(ctx context.Context, requestID string) (RequestMeta, error) {
	if s.store.Dialect() == db.DialectPostgres {
		r, err := s.pg.GetObsRequestLog(ctx, requestID)
		if err != nil {
			return RequestMeta{}, err
		}
		return pgMeta(r), nil
	}
	r, err := s.sq.GetObsRequestLog(ctx, requestID)
	if err != nil {
		return RequestMeta{}, err
	}
	return sqliteMeta(r), nil
}

func (s *Service) getPayloadFromDB(ctx context.Context, requestID string) (Payload, error) {
	if s.store.Dialect() == db.DialectPostgres {
		r, err := s.pg.GetObsRequestPayload(ctx, requestID)
		if err != nil {
			return Payload{}, err
		}
		return decodePayload(r.RequestHeadersJson, r.RequestBody, r.ResponseHeadersJson, r.ResponseBody, r.AttemptsJson), nil
	}
	r, err := s.sq.GetObsRequestPayload(ctx, requestID)
	if err != nil {
		return Payload{}, err
	}
	return decodePayload(r.RequestHeadersJson, r.RequestBody, r.ResponseHeadersJson, r.ResponseBody, r.AttemptsJson), nil
}

func (s *Service) listArchiveCandidates(ctx context.Context, beforeMs int64, limit int) ([]archiveCandidate, error) {
	if s.store.Dialect() == db.DialectPostgres {
		rows, err := s.pg.ListArchiveCandidates(ctx, pgstore.ListArchiveCandidatesParams{
			BeforeMs: beforeMs, BatchLimit: int32(limit),
		})
		if err != nil {
			return nil, err
		}
		out := make([]archiveCandidate, 0, len(rows))
		for _, r := range rows {
			out = append(out, archiveCandidate{
				RequestID: r.RequestID, StartedAt: r.StartedAt,
				RequestHeadersJSON: r.RequestHeadersJson, RequestBody: r.RequestBody,
				ResponseHeadersJSON: r.ResponseHeadersJson, ResponseBody: r.ResponseBody,
				AttemptsJSON: r.AttemptsJson,
			})
		}
		return out, nil
	}
	rows, err := s.sq.ListArchiveCandidates(ctx, sqlitestore.ListArchiveCandidatesParams{
		BeforeMs: beforeMs, BatchLimit: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]archiveCandidate, 0, len(rows))
	for _, r := range rows {
		out = append(out, archiveCandidate{
			RequestID: r.RequestID, StartedAt: r.StartedAt,
			RequestHeadersJSON: r.RequestHeadersJson, RequestBody: r.RequestBody,
			ResponseHeadersJSON: r.ResponseHeadersJson, ResponseBody: r.ResponseBody,
			AttemptsJSON: r.AttemptsJson,
		})
	}
	return out, nil
}

func decodePayload(reqH, reqB, respH, respB, att string) Payload {
	p := Payload{
		RequestHeaders:  map[string]string{},
		RequestBody:     reqB,
		ResponseHeaders: map[string]string{},
		ResponseBody:    respB,
		Attempts:        []AttemptSummary{},
	}
	_ = json.Unmarshal([]byte(reqH), &p.RequestHeaders)
	_ = json.Unmarshal([]byte(respH), &p.ResponseHeaders)
	_ = json.Unmarshal([]byte(att), &p.Attempts)
	return p
}

func pgMeta(r pgstore.ObsRequestLog) RequestMeta {
	return RequestMeta{
		RequestID: r.RequestID, TraceID: r.TraceID, TenantID: r.TenantID, TokenID: r.TokenID,
		ChannelID: r.ChannelID, ChannelName: r.ChannelName, Protocol: r.Protocol,
		Model: r.Model, UpstreamModel: r.UpstreamModel, Method: r.Method, Path: r.Path,
		StatusCode: int(r.StatusCode), Streamed: r.Streamed != 0, PartialStream: r.PartialStream != 0,
		AttemptCount: int(r.AttemptCount), InputTokens: r.InputTokens, OutputTokens: r.OutputTokens,
		CacheReadTokens: r.CacheReadTokens, CacheWriteTokens: r.CacheWriteTokens,
		ReasoningTokens: r.ReasoningTokens, TTFTMs: r.TtftMs, DurationMs: r.DurationMs,
		ErrorMessage: r.ErrorMessage, PayloadState: r.PayloadState, ArchiveKey: r.ArchiveKey,
		ArchivedAt: r.ArchivedAt, StartedAt: r.StartedAt, CompletedAt: r.CompletedAt,
	}
}

func sqliteMeta(r sqlitestore.ObsRequestLog) RequestMeta {
	return RequestMeta{
		RequestID: r.RequestID, TraceID: r.TraceID, TenantID: r.TenantID, TokenID: r.TokenID,
		ChannelID: r.ChannelID, ChannelName: r.ChannelName, Protocol: r.Protocol,
		Model: r.Model, UpstreamModel: r.UpstreamModel, Method: r.Method, Path: r.Path,
		StatusCode: int(r.StatusCode), Streamed: r.Streamed != 0, PartialStream: r.PartialStream != 0,
		AttemptCount: int(r.AttemptCount), InputTokens: r.InputTokens, OutputTokens: r.OutputTokens,
		CacheReadTokens: r.CacheReadTokens, CacheWriteTokens: r.CacheWriteTokens,
		ReasoningTokens: r.ReasoningTokens, TTFTMs: r.TtftMs, DurationMs: r.DurationMs,
		ErrorMessage: r.ErrorMessage, PayloadState: r.PayloadState, ArchiveKey: r.ArchiveKey,
		ArchivedAt: r.ArchivedAt, StartedAt: r.StartedAt, CompletedAt: r.CompletedAt,
	}
}

func pgPageMeta(r pgstore.ListObsRequestLogsPageRow) RequestMeta {
	return RequestMeta{
		RequestID: r.RequestID, TraceID: r.TraceID, TenantID: r.TenantID, TokenID: r.TokenID,
		ChannelID: r.ChannelID, ChannelName: r.ChannelName, Protocol: r.Protocol,
		Model: r.Model, UpstreamModel: r.UpstreamModel, Method: r.Method, Path: r.Path,
		StatusCode: int(r.StatusCode), Streamed: r.Streamed != 0, PartialStream: r.PartialStream != 0,
		AttemptCount: int(r.AttemptCount), InputTokens: r.InputTokens, OutputTokens: r.OutputTokens,
		CacheReadTokens: r.CacheReadTokens, CacheWriteTokens: r.CacheWriteTokens,
		ReasoningTokens: r.ReasoningTokens, TTFTMs: r.TtftMs, DurationMs: r.DurationMs,
		ErrorMessage: r.ErrorMessage, PayloadState: r.PayloadState, ArchiveKey: r.ArchiveKey,
		ArchivedAt: r.ArchivedAt, StartedAt: r.StartedAt, CompletedAt: r.CompletedAt,
	}
}

func sqlitePageMeta(r sqlitestore.ListObsRequestLogsPageRow) RequestMeta {
	return RequestMeta{
		RequestID: r.RequestID, TraceID: r.TraceID, TenantID: r.TenantID, TokenID: r.TokenID,
		ChannelID: r.ChannelID, ChannelName: r.ChannelName, Protocol: r.Protocol,
		Model: r.Model, UpstreamModel: r.UpstreamModel, Method: r.Method, Path: r.Path,
		StatusCode: int(r.StatusCode), Streamed: r.Streamed != 0, PartialStream: r.PartialStream != 0,
		AttemptCount: int(r.AttemptCount), InputTokens: r.InputTokens, OutputTokens: r.OutputTokens,
		CacheReadTokens: r.CacheReadTokens, CacheWriteTokens: r.CacheWriteTokens,
		ReasoningTokens: r.ReasoningTokens, TTFTMs: r.TtftMs, DurationMs: r.DurationMs,
		ErrorMessage: r.ErrorMessage, PayloadState: r.PayloadState, ArchiveKey: r.ArchiveKey,
		ArchivedAt: r.ArchivedAt, StartedAt: r.StartedAt, CompletedAt: r.CompletedAt,
	}
}

func redactHTTPHeaders(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for k, vals := range h {
		if len(vals) == 0 {
			continue
		}
		if sensitiveHeaderKeys[strings.ToLower(k)] {
			out[k] = "[REDACTED]"
		} else {
			out[k] = strings.Join(vals, ", ")
		}
	}
	return out
}

func redactMapHeaders(h map[string]string) map[string]string {
	out := make(map[string]string, len(h))
	for k, v := range h {
		if sensitiveHeaderKeys[strings.ToLower(k)] {
			out[k] = "[REDACTED]"
		} else {
			out[k] = v
		}
	}
	return out
}

func truncateUTF8(b []byte, limit int) string {
	if len(b) <= limit {
		return string(b)
	}
	cut := b[:limit]
	for len(cut) > 0 && !utf8.Valid(cut) {
		cut = cut[:len(cut)-1]
	}
	return string(cut)
}

func marshalJSON(v any, fallback string) string {
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return fallback
	}
	return string(b)
}

func sanitizeKeySegment(s string) string {
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, "\\", "_")
	s = strings.ReplaceAll(s, "..", "_")
	return s
}

func bool32(b bool) int32 {
	if b {
		return 1
	}
	return 0
}

func bool64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
