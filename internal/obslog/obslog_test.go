package obslog_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lucasdevco/tokenhub/internal/infra/db/postgres"
	"github.com/lucasdevco/tokenhub/internal/infra/db/sqlite"
	"github.com/lucasdevco/tokenhub/internal/obslog"
)

type failingObjectStore struct{ err error }

func (f failingObjectStore) Put(context.Context, string, []byte, string) error { return f.err }
func (f failingObjectStore) Get(context.Context, string) ([]byte, error)       { return nil, f.err }

func TestRecordArchiveClearTableAndTransparentReadBack(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 15, 30, 0, 0, time.UTC)
	dir := t.TempDir()

	store, err := sqlite.Open(ctx, filepath.Join(dir, "obs.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = store.Close() }()

	// Single-node default: local disk FSObjectStore implementing S3 ObjectStore interface.
	fsArchive, err := obslog.NewFSObjectStore(filepath.Join(dir, "archives"))
	if err != nil {
		t.Fatalf("new fs archive: %v", err)
	}

	svc, err := obslog.NewService(obslog.Options{
		Store:           store,
		ArchiveStore:    fsArchive,
		CapturePayloads: true,
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("new obslog: %v", err)
	}

	err = svc.Record(ctx, obslog.RecordInput{
		RequestID:       "req_obs_1",
		TraceID:         "trace_1",
		TenantID:        "t1",
		ChannelID:       "ch-1",
		ChannelName:     "openai",
		Protocol:        "openai_chat",
		Model:           "gpt-4o",
		Method:          http.MethodPost,
		Path:            "/v1/chat/completions",
		StatusCode:      200,
		InputTokens:     12,
		OutputTokens:    8,
		DurationMs:      350,
		RequestHeaders:  http.Header{"Authorization": {"Bearer sk-synthetic-secret-xyz"}, "Content-Type": {"application/json"}},
		RequestBody:     []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"ping"}]}`),
		ResponseHeaders: map[string]string{"Content-Type": "application/json"},
		ResponseBody:    []byte(`{"id":"chatcmpl-1","choices":[{"message":{"content":"pong"}}]}`),
		StartedAt:       now.UnixMilli(),
		CompletedAt:     now.Add(350 * time.Millisecond).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("Record: %v", err)
	}

	// 1. Before archive: metadata & payload live in separate tables; auth header is redacted.
	if n, err := svc.CountPayloads(ctx); err != nil || n != 1 {
		t.Fatalf("expected 1 hot payload row, got %d err=%v", n, err)
	}
	detail, err := svc.GetDetail(ctx, "req_obs_1")
	if err != nil {
		t.Fatalf("GetDetail (db): %v", err)
	}
	if detail.PayloadSource != obslog.PayloadStateDB || detail.Payload == nil {
		t.Fatalf("expected db payload source, got %+v", detail)
	}
	if detail.Payload.RequestHeaders["Authorization"] != "[REDACTED]" {
		t.Fatalf("expected redacted Authorization header, got %q", detail.Payload.RequestHeaders["Authorization"])
	}
	if !strings.Contains(detail.Payload.ResponseBody, "pong") {
		t.Fatalf("unexpected response body: %s", detail.Payload.ResponseBody)
	}

	// 2. Archive flushes to FSObjectStore and clears obs_request_payloads, keeping obs_request_logs metadata.
	rep, err := svc.Archive(ctx, now.Add(time.Second).UnixMilli(), 100)
	if err != nil {
		t.Fatalf("Archive: %v", err)
	}
	if rep.Archived != 1 || rep.Failed != 0 || rep.RemainingPayloads != 0 {
		t.Fatalf("unexpected archive report: %+v", rep)
	}

	// Metadata still listed with payload_state="archived" and archive_key set.
	list, err := svc.List(ctx, obslog.ListFilter{TenantID: "t1"})
	if err != nil || len(list) != 1 {
		t.Fatalf("List after archive: len=%d err=%v", len(list), err)
	}
	if list[0].PayloadState != obslog.PayloadStateArchived || list[0].ArchiveKey == "" {
		t.Fatalf("expected archived metadata, got %+v", list[0])
	}

	// 3. GetDetail transparently reads request & response back from archive!
	archivedDetail, err := svc.GetDetail(ctx, "req_obs_1")
	if err != nil {
		t.Fatalf("GetDetail (archive): %v", err)
	}
	if archivedDetail.PayloadSource != "archive" || archivedDetail.Payload == nil || !strings.Contains(archivedDetail.Payload.ResponseBody, "pong") {
		t.Fatalf("expected transparent archive readback, got %+v", archivedDetail)
	}
}

func TestArchiveFailurePreservesHotPayloadRow(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "obs-fail.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = store.Close() }()

	svc, _ := obslog.NewService(obslog.Options{
		Store:           store,
		ArchiveStore:    failingObjectStore{err: errors.New("s3 outage")},
		CapturePayloads: true,
	})
	_ = svc.Record(ctx, obslog.RecordInput{
		RequestID:   "req_keep",
		TenantID:    "t1",
		Model:       "gpt-4o",
		RequestBody: []byte(`{"hi":1}`),
	})

	rep, err := svc.Archive(ctx, time.Now().Add(time.Minute).UnixMilli(), 10)
	if err != nil {
		t.Fatalf("Archive returned error: %v", err)
	}
	if rep.Archived != 0 || rep.Failed != 1 || rep.RemainingPayloads != 1 {
		t.Fatalf("hot payload must not be deleted on archive Put failure: %+v", rep)
	}
}

func TestObsLogPostgresOptional(t *testing.T) {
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

	memArchive := obslog.NewMemoryObjectStore()
	svc, err := obslog.NewService(obslog.Options{
		Store: store, ArchiveStore: memArchive, CapturePayloads: true,
	})
	if err != nil {
		t.Fatalf("new pg obslog: %v", err)
	}
	reqID := "req_pg_" + uuid.NewString()[:8]
	if err := svc.Record(ctx, obslog.RecordInput{
		RequestID: reqID, TenantID: "t-pg", Model: "gpt-4o", StatusCode: 200,
		RequestBody: []byte(`{"pg":true}`), ResponseBody: []byte(`{"ok":true}`),
	}); err != nil {
		t.Fatalf("pg Record: %v", err)
	}
	if _, err := svc.Archive(ctx, time.Now().Add(time.Minute).UnixMilli(), 50); err != nil {
		t.Fatalf("pg Archive: %v", err)
	}
	d, err := svc.GetDetail(ctx, reqID)
	if err != nil || d.PayloadSource != "archive" {
		t.Fatalf("pg GetDetail after archive: %+v err=%v", d, err)
	}
}

func TestOpenLocalStoreQueryPagePruneAndLiveHub(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 16, 0, 0, 0, time.UTC)
	raw, err := sqlite.OpenRaw(filepath.Join(t.TempDir(), obslog.DefaultLocalDBFilename))
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	store, err := obslog.OpenLocalStore(ctx, raw)
	if err != nil {
		_ = raw.Close()
		t.Fatalf("OpenLocalStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	live := obslog.NewLiveHub(true, obslog.DefaultLocalMaxPayloadBytes)
	svc, err := obslog.NewService(obslog.Options{
		Store:           store,
		CapturePayloads: true,
		MaxPayloadBytes: obslog.DefaultLocalMaxPayloadBytes,
		Now:             func() time.Time { return now },
		OnChange:        live.NotifyChange,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Verify LiveHub streaming and disabled toggle.
	sess := live.Begin(obslog.LiveInit{
		RequestID:   "req-live",
		Method:      http.MethodPost,
		Path:        "/v1/chat/completions",
		Model:       "gpt-4o",
		RequestBody: []byte(`{"hi":1}`),
		StartedAt:   now,
	})
	if sess == nil || len(live.Active()) != 1 {
		t.Fatalf("expected 1 active live session, got %v", live.Active())
	}
	sess.WriteResponseHeader(http.StatusOK, map[string]string{"Content-Type": "text/event-stream"})
	sess.WriteResponseChunk([]byte("data: delta\n\n"))
	buf := make([]byte, 256)
	n, _, finished, _ := sess.ReadAt("resp", 0, buf)
	if n == 0 || finished || !strings.Contains(string(buf[:n]), "data: delta") {
		t.Fatalf("unexpected live ReadAt: n=%d finished=%v data=%q", n, finished, string(buf[:n]))
	}
	sess.Finish()
	if len(live.Active()) != 0 {
		t.Fatalf("expected 0 active sessions after Finish, got %d", len(live.Active()))
	}
	live.Configure(false, 1024)
	if disabled := live.Begin(obslog.LiveInit{RequestID: "req-disabled"}); disabled != nil {
		t.Fatal("expected nil LiveSession when live tail is disabled")
	}

	// Record 2 entries (1 old, 1 recent error) and test QueryPage + PruneBefore.
	_ = svc.Record(ctx, obslog.RecordInput{
		RequestID: "req-old", TenantID: "local", Model: "gpt-4o", Method: http.MethodPost,
		Path: "/v1/chat/completions", StatusCode: 200,
		RequestBody: []byte("old-req"), ResponseBody: []byte("old-resp"),
		StartedAt: now.Add(-48 * time.Hour).UnixMilli(), CompletedAt: now.Add(-48 * time.Hour).UnixMilli(),
	})
	_ = svc.Record(ctx, obslog.RecordInput{
		RequestID: "req-err", TenantID: "local", Model: "claude-sonnet", Method: http.MethodPost,
		Path: "/v1/messages", StatusCode: 502, ErrorMessage: "upstream timeout",
		RequestBody: []byte("err-req"), ResponseBody: []byte("err-resp"),
		StartedAt: now.Add(-5 * time.Minute).UnixMilli(), CompletedAt: now.Add(-5 * time.Minute).UnixMilli(),
	})

	page, err := svc.QueryPage(ctx, obslog.PageQuery{
		SinceMs:  now.Add(-24 * time.Hour).UnixMilli(),
		State:    "errors",
		Search:   "claude",
		Limit:    10,
		BucketMs: int64((30 * time.Minute) / time.Millisecond),
	})
	if err != nil {
		t.Fatalf("QueryPage: %v", err)
	}
	if page.Total != 1 || page.All != 2 || page.Errors != 1 || len(page.Items) != 1 || page.Items[0].RequestID != "req-err" {
		t.Fatalf("unexpected QueryPage result: %+v", page)
	}
	if page.Items[0].RequestBytes != int64(len("err-req")) || page.Items[0].ResponseBytes != int64(len("err-resp")) {
		t.Fatalf("unexpected byte sizes: req=%d resp=%d", page.Items[0].RequestBytes, page.Items[0].ResponseBytes)
	}

	pruned, err := svc.PruneBefore(ctx, now.Add(-24*time.Hour).UnixMilli())
	if err != nil || pruned != 1 {
		t.Fatalf("PruneBefore: pruned=%d err=%v", pruned, err)
	}
	if remaining, _ := svc.CountPayloads(ctx); remaining != 1 {
		t.Fatalf("expected 1 payload remaining after prune, got %d", remaining)
	}
}
