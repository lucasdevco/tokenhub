package db_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lucasdevco/tokenhub/internal/infra/db"
	"github.com/lucasdevco/tokenhub/internal/infra/db/sqlite"
)

func TestStoreValidation(t *testing.T) {
	if _, err := db.New(nil, db.DialectSQLite); err == nil {
		t.Fatal("expected error for nil sql.DB")
	}
	raw, err := sqlite.OpenRaw(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := db.New(raw, db.Dialect("mysql")); err == nil {
		t.Fatal("expected error for unsupported dialect")
	}
}

func TestStoreMigrateAndInTx(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Migrate must be idempotent.
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate failed: %v", err)
	}

	// Commit path.
	err = store.InTx(ctx, func(tx db.Tx) error {
		if tx.Dialect() != db.DialectSQLite || tx.SQLTx() == nil {
			t.Fatalf("unexpected tx metadata: dialect=%q sqltx=%v", tx.Dialect(), tx.SQLTx())
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO instance_heartbeats(instance_id, role, started_at, last_heartbeat_at, status) VALUES (?, ?, ?, ?, ?)`,
			"inst-1", "server", 1000, 1000, "running",
		)
		return err
	})
	if err != nil {
		t.Fatalf("commit tx failed: %v", err)
	}

	// Error rollback path.
	sentinel := errors.New("abort")
	err = store.InTx(ctx, func(tx db.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO instance_heartbeats(instance_id, role, started_at, last_heartbeat_at, status) VALUES (?, ?, ?, ?, ?)`,
			"inst-2", "server", 2000, 2000, "running",
		); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel error, got %v", err)
	}

	// Panic rollback path.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic to propagate")
			}
		}()
		_ = store.InTx(ctx, func(tx db.Tx) error {
			_, _ = tx.ExecContext(ctx,
				`INSERT INTO instance_heartbeats(instance_id, role, started_at, last_heartbeat_at, status) VALUES (?, ?, ?, ?, ?)`,
				"inst-3", "server", 3000, 3000, "running",
			)
			panic("boom")
		})
	}()

	var count int
	if err := store.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM instance_heartbeats").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 committed row, got %d", count)
	}
}
