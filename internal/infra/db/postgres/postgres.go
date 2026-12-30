// Package postgres opens PostgreSQL Core DB pools via pgx/v5/stdlib and provides
// a dedicated LISTEN/NOTIFY helper for multi-node snapshot reload notifications.
// Only internal/bootstrap/server may import this package.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/lucasdevco/tokenhub/internal/infra/db"
)

// Options configures PostgreSQL connection pooling.
type Options struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
}

var validChannelPattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,62}$`)

// Open opens a PostgreSQL Core DB pool, verifies connectivity, and runs migrations.
func Open(ctx context.Context, dsn string, opts Options) (*db.Store, error) {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return nil, errors.New("postgres: dsn must not be empty")
	}
	raw, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("postgres: open: %w", err)
	}
	maxOpen := opts.MaxOpenConns
	if maxOpen <= 0 {
		maxOpen = 25
	}
	maxIdle := opts.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = 10
	}
	lifetime := opts.ConnMaxLifetime
	if lifetime <= 0 {
		lifetime = 30 * time.Minute
	}
	idleTime := opts.ConnMaxIdleTime
	if idleTime <= 0 {
		idleTime = 5 * time.Minute
	}
	raw.SetMaxOpenConns(maxOpen)
	raw.SetMaxIdleConns(maxIdle)
	raw.SetConnMaxLifetime(lifetime)
	raw.SetConnMaxIdleTime(idleTime)

	if err := raw.PingContext(ctx); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("postgres: ping: %w", err)
	}
	store, err := db.New(raw, db.DialectPostgres)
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

// ValidateChannelName ensures a PostgreSQL LISTEN channel is a safe identifier.
func ValidateChannelName(channel string) error {
	if !validChannelPattern.MatchString(channel) {
		return fmt.Errorf("postgres: invalid LISTEN channel %q", channel)
	}
	return nil
}

// Notify publishes a payload on a validated PostgreSQL LISTEN/NOTIFY channel.
func Notify(ctx context.Context, store *db.Store, channel, payload string) error {
	if store == nil || store.Dialect() != db.DialectPostgres {
		return nil
	}
	if err := ValidateChannelName(channel); err != nil {
		return err
	}
	_, err := store.DB().ExecContext(ctx, "SELECT pg_notify($1, $2)", channel, payload)
	return err
}

// Listen opens a dedicated PostgreSQL connection and delivers LISTEN/NOTIFY payloads
// until ctx is canceled.
func Listen(ctx context.Context, dsn, channel string, onNotify func(payload string)) error {
	if strings.TrimSpace(dsn) == "" {
		return errors.New("postgres: dsn must not be empty")
	}
	if err := ValidateChannelName(channel); err != nil {
		return err
	}
	if onNotify == nil {
		return errors.New("postgres: onNotify callback must not be nil")
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return fmt.Errorf("postgres: listen connect: %w", err)
	}
	defer conn.Close(context.Background())

	if _, err := conn.Exec(ctx, "LISTEN "+channel); err != nil {
		return fmt.Errorf("postgres: LISTEN %s: %w", channel, err)
	}
	for {
		notification, err := conn.WaitForNotification(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("postgres: wait notification: %w", err)
		}
		onNotify(notification.Payload)
	}
}
