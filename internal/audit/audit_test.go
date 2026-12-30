package audit

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lucasdevco/tokenhub/internal/infra/db"
	"github.com/lucasdevco/tokenhub/internal/infra/db/postgres"
	"github.com/lucasdevco/tokenhub/internal/infra/db/sqlite"
	"github.com/lucasdevco/tokenhub/internal/infra/telemetry"
)

func openTestAuditService(t *testing.T, opts Options) (*db.Store, *Service) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "audit.db")
	store, err := sqlite.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	svc, err := NewService(store, opts)
	if err != nil {
		t.Fatalf("new audit service: %v", err)
	}
	return store, svc
}

func TestRedactSummaryScrubsNestedSecrets(t *testing.T) {
	payload := map[string]any{
		"name":         "prod-channel",
		"api_key":      "sk-synthetic-super-secret-1234",
		"token_prefix": "th_live_abcd",
		"nested": map[string]any{
			"password_hash":  "pbkdf2-sha256$210000$salt$hash",
			"webhook_secret": "whsec_synthetic_999",
			"Authorization":  "Bearer synthetic-jwt-value",
			"raw_note":       "sk-inline-secret-value",
		},
		"items": []any{
			map[string]any{"private_key": "-----BEGIN PRIVATE KEY-----abc"},
			"th_live_rawtokenvalue",
		},
	}

	got := RedactSummary(payload)
	for _, forbidden := range []string{
		"sk-synthetic-super-secret-1234",
		"pbkdf2-sha256$210000$salt$hash",
		"whsec_synthetic_999",
		"synthetic-jwt-value",
		"sk-inline-secret-value",
		"BEGIN PRIVATE KEY",
		"th_live_rawtokenvalue",
	} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("redacted summary leaked secret %q: %s", forbidden, got)
		}
	}
	if !strings.Contains(got, "prod-channel") || !strings.Contains(got, "th_live_abcd") {
		t.Fatalf("redacted summary lost non-sensitive fields: %s", got)
	}
}

func TestRecordTxRollsBackWithBusinessTx(t *testing.T) {
	store, svc := openTestAuditService(t, Options{})
	ctx := telemetry.WithRequestID(telemetry.WithTraceID(context.Background(), "trace-abc"), "req-123")

	wantErr := errors.New("simulated business failure")
	err := store.InTx(ctx, func(tx db.Tx) error {
		if _, err := svc.RecordTx(ctx, tx, Event{
			Actor:        Actor{Type: "user", ID: "u1", TenantID: "t1"},
			Action:       "channel.upsert",
			ResourceType: "channel",
			ResourceID:   "ch-1",
			After:        map[string]any{"id": "ch-1", "api_key": "sk-synthetic-hidden"},
			Result:       ResultSuccess,
		}); err != nil {
			return err
		}
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected wantErr, got %v", err)
	}

	rows, err := svc.Query(ctx, QueryFilter{TenantID: "t1"})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("expected 0 audit rows after rollback, got %d", len(rows))
	}

	// Now commit and verify query filters & telemetry correlation.
	err = store.InTx(ctx, func(tx db.Tx) error {
		_, err := svc.RecordTx(ctx, tx, Event{
			Actor:        Actor{Type: "user", ID: "u1", TenantID: "t1", ClientIP: "127.0.0.1"},
			Action:       "channel.upsert",
			ResourceType: "channel",
			ResourceID:   "ch-1",
			After:        map[string]any{"id": "ch-1", "api_key": "sk-synthetic-hidden"},
			Result:       ResultSuccess,
		})
		return err
	})
	if err != nil {
		t.Fatalf("commit tx: %v", err)
	}

	rows, err = svc.Query(ctx, QueryFilter{TenantID: "t1", ResourceType: "channel", ResourceID: "ch-1"})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 audit row, got %d", len(rows))
	}
	if rows[0].RequestID != "req-123" || rows[0].TraceID != "trace-abc" {
		t.Fatalf("missing correlation ids: %+v", rows[0])
	}
	if strings.Contains(rows[0].AfterSummary, "sk-synthetic-hidden") {
		t.Fatalf("secret leaked in audit row: %s", rows[0].AfterSummary)
	}
}

func TestHighFrequencyBurstSampling(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	_, svc := openTestAuditService(t, Options{
		SampleWindow:     10 * time.Second,
		SampleBurstLimit: 3,
		Now:              func() time.Time { return now },
	})

	recorded := 0
	for i := 0; i < 10; i++ {
		_, ok, err := svc.Record(context.Background(), Event{
			Actor:         Actor{Type: "anonymous", ID: "probe", ClientIP: "198.51.100.1"},
			Action:        "auth.login",
			ResourceType:  "session",
			Result:        ResultFailure,
			ReasonCode:    "invalid_credentials",
			HighFrequency: true,
		})
		if err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
		if ok {
			recorded++
		}
	}
	if recorded != 3 {
		t.Fatalf("expected 3 sampled events in burst window, got %d", recorded)
	}

	// Advance past window: next event is recorded again.
	now = now.Add(11 * time.Second)
	_, ok, err := svc.Record(context.Background(), Event{
		Actor:         Actor{Type: "anonymous", ID: "probe", ClientIP: "198.51.100.1"},
		Action:        "auth.login",
		ResourceType:  "session",
		Result:        ResultFailure,
		HighFrequency: true,
	})
	if err != nil || !ok {
		t.Fatalf("expected event after window to be recorded, ok=%v err=%v", ok, err)
	}
}

func TestAuditPostgresOptional(t *testing.T) {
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

	svc, err := NewService(store, Options{})
	if err != nil {
		t.Fatalf("new audit: %v", err)
	}
	rec, ok, err := svc.Record(ctx, Event{
		Actor:        Actor{Type: "system", ID: "pg-test", TenantID: "t-pg"},
		Action:       "pg.smoke",
		ResourceType: "test",
		ResourceID:   "r1",
		After:        map[string]any{"api_key": "sk-synthetic-pg-secret", "ok": true},
		Result:       ResultSuccess,
	})
	if err != nil || !ok {
		t.Fatalf("pg record failed: ok=%v err=%v", ok, err)
	}
	if strings.Contains(rec.AfterSummary, "sk-synthetic-pg-secret") {
		t.Fatalf("secret leaked in PG audit record: %s", rec.AfterSummary)
	}
	rows, err := svc.Query(ctx, QueryFilter{TenantID: "t-pg", Action: "pg.smoke", Limit: 5})
	if err != nil || len(rows) == 0 {
		t.Fatalf("pg query failed: len=%d err=%v", len(rows), err)
	}
}

func TestDomainStructSensitiveFieldsAreRedacted(t *testing.T) {
	// 1. Non-secret token counters and identifier metadata must remain readable.
	nonSecretSample := map[string]any{
		"input_tokens":      128,
		"output_tokens":     256,
		"cache_read_tokens": 64,
		"token_prefix":      "th_live_abcd",
		"token_id":          "tok_123",
		"session_id":        "ses_123",
		"credential_id":     "cred_123",
		"archive_key":       "obs/2026/req_1.json.gz",
	}
	nonSecretOut := RedactSummary(nonSecretSample)
	for k := range nonSecretSample {
		if strings.Contains(nonSecretOut, `"`+k+`":"`+redactedPlaceholder+`"`) {
			t.Fatalf("non-secret telemetry/metadata field %q was over-redacted: %s", k, nonSecretOut)
		}
	}

	// 2. AST-scan all domain & usecase structs to guarantee every credential-like field
	// (JSON key or exported Go field name) is scrubbed by RedactSummary.
	internalRoot, err := filepath.Abs(filepath.Join(".."))
	if err != nil {
		t.Fatalf("resolve internal root: %v", err)
	}

	credentialIndicators := []string{
		"password", "passwd", "secret", "token", "verifier", "signature",
		"credential", "private", "bearer", "jwt", "cookie", "authorization",
		"plaintext", "passphrase", "_hash",
	}
	looksCredentialField := func(serializedKey string) bool {
		lower := strings.ToLower(strings.TrimSpace(serializedKey))
		if lower == "" || lower == "-" || safeNonSecretKeys[lower] || strings.HasSuffix(lower, "_tokens") || lower == "tokens" || lower == "keys" {
			return false
		}
		if lower == "key" || strings.HasSuffix(lower, "_key") || strings.HasSuffix(lower, "key") {
			return true
		}
		for _, ind := range credentialIndicators {
			if strings.Contains(lower, ind) {
				return true
			}
		}
		return false
	}

	fset := token.NewFileSet()
	checked := 0
	const canary = "canary-secret-value-998877"

	err = filepath.WalkDir(internalRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(internalRoot, path)
		rel = filepath.ToSlash(rel)
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") || strings.Contains(rel, "/internal/store/") {
			return nil
		}
		f, pErr := parser.ParseFile(fset, path, nil, 0)
		if pErr != nil {
			t.Fatalf("parse %s: %v", rel, pErr)
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok || st.Fields == nil {
					continue
				}
				for _, field := range st.Fields.List {
					if len(field.Names) == 0 || !ast.IsExported(field.Names[0].Name) {
						continue
					}
					goName := field.Names[0].Name
					serializedKey := goName
					if field.Tag != nil {
						tagVal := strings.Trim(field.Tag.Value, "`")
						if jsonTag := reflect.StructTag(tagVal).Get("json"); jsonTag != "" {
							namePart := strings.Split(jsonTag, ",")[0]
							if namePart == "-" {
								continue // omitted from json.Marshal entirely
							}
							if namePart != "" {
								serializedKey = namePart
							}
						}
					}
					if !looksCredentialField(serializedKey) {
						continue
					}
					checked++
					got := RedactSummary(map[string]any{serializedKey: canary})
					if strings.Contains(got, canary) {
						t.Fatalf("secret leaked for %s (%s.%s -> json %q): RedactSummary returned %s; update internal/audit/audit.go redaction rules",
							rel, ts.Name.Name, goName, serializedKey, got)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal packages: %v", err)
	}
	if checked == 0 {
		t.Fatal("expected AST scan to discover at least one credential-bearing struct field")
	}
}
