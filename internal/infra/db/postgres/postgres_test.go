package postgres

import (
	"context"
	"os"
	"testing"
)

func TestOpenRejectsEmptyDSN(t *testing.T) {
	if _, err := Open(context.Background(), "   ", Options{}); err == nil {
		t.Fatal("expected error for empty DSN")
	}
}

func TestValidateChannelName(t *testing.T) {
	for _, valid := range []string{"tokenhub_config", "snapshot_reload_1", "_internal"} {
		if err := ValidateChannelName(valid); err != nil {
			t.Fatalf("expected %q to be valid, got %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "1bad", "bad; DROP TABLE users;", "bad-name", "bad name"} {
		if err := ValidateChannelName(invalid); err == nil {
			t.Fatalf("expected %q to be rejected", invalid)
		}
	}
}

func TestOpenLivePostgres(t *testing.T) {
	dsn := os.Getenv("TOKENHUB_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TOKENHUB_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	store, err := Open(ctx, dsn, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Ping(ctx); err != nil {
		t.Fatal(err)
	}
}
