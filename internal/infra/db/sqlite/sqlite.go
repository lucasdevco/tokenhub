// Package sqlite opens hardened SQLite connections for Core DB and Capture Store.
package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/lucasdevco/tokenhub/internal/infra/db"
	_ "modernc.org/sqlite"
)

// OpenRaw opens a single-writer WAL SQLite database without running Core DB migrations.
// It is used by both Core DB (via Open) and the physically isolated Capture Store index.
func OpenRaw(filename string) (*sql.DB, error) {
	path, err := filepath.Abs(filename)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("database must be a regular file")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: path}
	u.RawQuery = "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)&_pragma=auto_vacuum(INCREMENTAL)&_pragma=cache_size(-8192)&_txlock=immediate"
	raw, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	raw.SetMaxOpenConns(1)
	return raw, nil
}

// Open opens a SQLite Core DB and runs all embedded SQLite migrations.
func Open(ctx context.Context, filename string) (*db.Store, error) {
	raw, err := OpenRaw(filename)
	if err != nil {
		return nil, err
	}
	store, err := db.New(raw, db.DialectSQLite)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	if err := store.Migrate(ctx); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}
