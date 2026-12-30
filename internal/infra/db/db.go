// Package db provides dialect-neutral database/sql transaction management and
// embedded schema migrations for Core DB without importing any SQL driver.
package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	pgstore "github.com/lucasdevco/tokenhub/internal/infra/db/internal/store/postgres"
	sqlitestore "github.com/lucasdevco/tokenhub/internal/infra/db/internal/store/sqlite"
)

// Dialect identifies the SQL engine backing Core DB.
type Dialect string

const (
	DialectSQLite   Dialect = "sqlite"
	DialectPostgres Dialect = "postgres"
)

//go:embed migrations/sqlite/*.sql migrations/postgres/*.sql
var migrationFS embed.FS

// DBTX matches the standard database/sql contract used by sqlc-generated stores.
type DBTX interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	PrepareContext(context.Context, string) (*sql.Stmt, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Tx represents an active Core DB transaction shared across domain repositories.
type Tx interface {
	DBTX
	SQLTx() *sql.Tx
	Dialect() Dialect
}

// Transactor executes a callback inside a single database transaction.
type Transactor interface {
	Dialect() Dialect
	InTx(ctx context.Context, fn func(tx Tx) error) error
}

type sqlTx struct {
	*sql.Tx
	dialect Dialect
}

func (t *sqlTx) SQLTx() *sql.Tx  { return t.Tx }
func (t *sqlTx) Dialect() Dialect { return t.dialect }

// Store wraps a standard *sql.DB with dialect metadata, transactions, and migrations.
// Store is safe for concurrent use by multiple goroutines.
type Store struct {
	db      *sql.DB
	dialect Dialect
	sq      *sqlitestore.Queries
	pg      *pgstore.Queries
}

// InstanceHeartbeat carries one server instance liveness record.
type InstanceHeartbeat struct {
	InstanceID      string
	Role            string
	StartedAt       int64
	LastHeartbeatAt int64
	Status          string
}

// New validates and wraps an already-opened *sql.DB.
func New(sqlDB *sql.DB, dialect Dialect) (*Store, error) {
	if sqlDB == nil {
		return nil, errors.New("db: sql.DB must not be nil")
	}
	if dialect != DialectSQLite && dialect != DialectPostgres {
		return nil, fmt.Errorf("db: unsupported dialect %q", dialect)
	}
	return &Store{
		db:      sqlDB,
		dialect: dialect,
		sq:      sqlitestore.New(sqlDB),
		pg:      pgstore.New(sqlDB),
	}, nil
}

func (s *Store) DB() *sql.DB      { return s.db }
func (s *Store) Dialect() Dialect { return s.dialect }
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}
func (s *Store) Close() error { return s.db.Close() }

// UpsertInstanceHeartbeat records or refreshes a server instance heartbeat row.
func (s *Store) UpsertInstanceHeartbeat(ctx context.Context, hb InstanceHeartbeat) error {
	if s.dialect == DialectPostgres {
		return s.pg.UpsertInstanceHeartbeat(ctx, pgstore.UpsertInstanceHeartbeatParams{
			InstanceID:      hb.InstanceID,
			Role:            hb.Role,
			StartedAt:       hb.StartedAt,
			LastHeartbeatAt: hb.LastHeartbeatAt,
			Status:          hb.Status,
		})
	}
	return s.sq.UpsertInstanceHeartbeat(ctx, sqlitestore.UpsertInstanceHeartbeatParams{
		InstanceID:      hb.InstanceID,
		Role:            hb.Role,
		StartedAt:       hb.StartedAt,
		LastHeartbeatAt: hb.LastHeartbeatAt,
		Status:          hb.Status,
	})
}

// ApplyEmbeddedSQL executes specific embedded migration SQL files for s.Dialect()
// without creating schema_migrations, allowing single-purpose SQLite databases
// (such as local observability logs) to reuse the canonical migration DDL.
func (s *Store) ApplyEmbeddedSQL(ctx context.Context, filenames ...string) error {
	dir := path.Join("migrations", string(s.dialect))
	for _, name := range filenames {
		rawSQL, err := fs.ReadFile(migrationFS, path.Join(dir, name))
		if err != nil {
			return fmt.Errorf("db: read embedded sql %s: %w", name, err)
		}
		if err := s.InTx(ctx, func(tx Tx) error {
			if _, err := tx.ExecContext(ctx, string(rawSQL)); err != nil {
				return fmt.Errorf("execute %s: %w", name, err)
			}
			return nil
		}); err != nil {
			return fmt.Errorf("db: apply embedded sql %s: %w", name, err)
		}
	}
	return nil
}

// ReclaimSpace runs engine-specific online space reclamation (SQLite incremental_vacuum).
func (s *Store) ReclaimSpace(ctx context.Context) error {
	if s.dialect == DialectSQLite {
		_, err := s.db.ExecContext(ctx, "PRAGMA incremental_vacuum(256);")
		return err
	}
	return nil
}

// InTx runs fn inside a transaction, rolling back on error or panic.
func (s *Store) InTx(ctx context.Context, fn func(tx Tx) error) (err error) {
	if fn == nil {
		return errors.New("db: transaction callback must not be nil")
	}
	raw, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = raw.Rollback()
		}
	}()
	if err = fn(&sqlTx{Tx: raw, dialect: s.dialect}); err != nil {
		return err
	}
	if err = raw.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

// Migrate applies all embedded SQL migrations for s.Dialect() in lexicographical order.
func (s *Store) Migrate(ctx context.Context) error {
	const createTable = `CREATE TABLE IF NOT EXISTS schema_migrations (
		version TEXT PRIMARY KEY,
		applied_at BIGINT NOT NULL
	)`
	if _, err := s.db.ExecContext(ctx, createTable); err != nil {
		return fmt.Errorf("db: create schema_migrations: %w", err)
	}

	dir := path.Join("migrations", string(s.dialect))
	entries, err := fs.ReadDir(migrationFS, dir)
	if err != nil {
		return fmt.Errorf("db: read migrations for %s: %w", s.dialect, err)
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)

	applied, err := s.appliedMigrations(ctx)
	if err != nil {
		return err
	}

	insertStmt := "INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)"
	if s.dialect == DialectPostgres {
		insertStmt = "INSERT INTO schema_migrations (version, applied_at) VALUES ($1, $2)"
	}

	for _, name := range names {
		if applied[name] {
			continue
		}
		rawSQL, err := fs.ReadFile(migrationFS, path.Join(dir, name))
		if err != nil {
			return fmt.Errorf("db: read migration %s: %w", name, err)
		}
		err = s.InTx(ctx, func(tx Tx) error {
			if _, err := tx.ExecContext(ctx, string(rawSQL)); err != nil {
				return fmt.Errorf("execute %s: %w", name, err)
			}
			if _, err := tx.ExecContext(ctx, insertStmt, name, time.Now().UTC().UnixMilli()); err != nil {
				return fmt.Errorf("record %s: %w", name, err)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("db: apply migration %s: %w", name, err)
		}
	}
	return nil
}

func (s *Store) appliedMigrations(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return nil, fmt.Errorf("db: query schema_migrations: %w", err)
	}
	defer rows.Close()
	applied := make(map[string]bool)
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return nil, fmt.Errorf("db: scan schema_migrations: %w", err)
		}
		applied[version] = true
	}
	return applied, rows.Err()
}
