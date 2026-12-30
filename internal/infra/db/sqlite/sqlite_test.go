package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lucasdevco/tokenhub/internal/infra/db"
)

func TestOpenAndPragmas(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "nested", "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if store.Dialect() != db.DialectSQLite {
		t.Fatalf("unexpected dialect %q", store.Dialect())
	}
	var journalMode string
	if err := store.DB().QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatal(err)
	}
	if journalMode != "wal" {
		t.Fatalf("expected WAL journal_mode, got %q", journalMode)
	}
	if err := store.Ping(ctx); err != nil {
		t.Fatalf("ping failed: %v", err)
	}
}

func TestOpenRejectsDirectory(t *testing.T) {
	if _, err := OpenRaw(t.TempDir()); err == nil {
		t.Fatal("expected error when opening a directory as a database")
	}
}
