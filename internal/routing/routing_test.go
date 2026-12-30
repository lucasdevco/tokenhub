package routing

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lucasdevco/tokenhub/internal/infra/db/postgres"
	"github.com/lucasdevco/tokenhub/internal/infra/db/sqlite"
	"github.com/lucasdevco/tokenhub/internal/protocol"
)

func TestPriorityWeightModelMatchingAndMapping(t *testing.T) {
	var rngCalls int
	r := NewRouter(nil, RouterOptions{
		RandIntn: func(n int) int {
			v := rngCalls % n
			rngCalls++
			return v
		},
	})
	r.LoadSnapshot(
		[]Group{{ID: "vip", Name: "VIP", Multiplier: 2.0, Enabled: true}},
		[]Channel{
			{
				ID: "ch-low", Name: "Low", Format: protocol.FormatOpenAIChat,
				BaseURL: "https://low.test", GroupID: "vip", Priority: 1, Weight: 100, Enabled: true,
				Models: []string{"re:^claude-"},
			},
			{
				ID: "ch-high-a", Name: "HighA", Format: protocol.FormatAnthropicMessages,
				BaseURL: "https://high-a.test", GroupID: "vip", Priority: 10, Weight: 10, Enabled: true,
				Models:       []string{"re:^claude-"},
				ModelMapping: map[string]string{"claude-sonnet-4": "claude-sonnet-4-20250514"},
			},
			{
				ID: "ch-high-b", Name: "HighB", Format: protocol.FormatOpenAIChat,
				BaseURL: "https://high-b.test", GroupID: "vip", Priority: 10, Weight: 10, Enabled: true,
				Models: []string{"*"},
			},
		},
		[]ChannelKey{
			{ID: "k-low", ChannelID: "ch-low", APIKey: "sk-low", Weight: 100, Enabled: true},
			{ID: "k-a", ChannelID: "ch-high-a", APIKey: "sk-ant-a", Weight: 100, Enabled: true},
			{ID: "k-b", ChannelID: "ch-high-b", APIKey: "sk-oai-b", Weight: 100, Enabled: true},
		},
	)

	plan, err := r.Precheck(context.Background(), PrecheckQuery{TenantID: "t1", Group: "vip", Model: "claude-sonnet-4"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.MaxAttempts != 3 || plan.MaxGroupMultiplier != 2.0 {
		t.Fatalf("unexpected precheck: %+v", plan)
	}

	// Highest priority tier (10) must be chosen before priority 1.
	target, err := r.Select(context.Background(), SelectQuery{TenantID: "t1", Group: "vip", Model: "claude-sonnet-4"})
	if err != nil {
		t.Fatal(err)
	}
	if target.ChannelID != "ch-high-a" || target.UpstreamModel != "claude-sonnet-4-20250514" || target.AuthValue != "sk-ant-a" {
		t.Fatalf("unexpected target: %+v", target)
	}

	// Excluding both high-priority targets falls back to priority 1.
	fallback, err := r.Select(context.Background(), SelectQuery{
		TenantID: "t1", Group: "vip", Model: "claude-sonnet-4",
		Exclude: []TriedTarget{{ChannelID: "ch-high-a", KeyID: "k-a"}, {ChannelID: "ch-high-b", KeyID: "k-b"}},
	})
	if err != nil || fallback.ChannelID != "ch-low" || fallback.AuthValue != "Bearer sk-low" {
		t.Fatalf("unexpected fallback target: %+v err=%v", fallback, err)
	}
}

func TestMultiKeyRotationCircuitBreakerAndProbeRecovery(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	r := NewRouter(nil, RouterOptions{
		Now: func() time.Time { return now },
		Circuit: CircuitConfig{
			FailureThreshold:    2,
			BaseCooldown:        30 * time.Second,
			MaxCooldown:         2 * time.Minute,
			AuthFailureCooldown: 5 * time.Minute,
		},
	})
	r.LoadSnapshot(nil,
		[]Channel{{
			ID: "ch-1", Name: "Primary", Format: protocol.FormatOpenAIChat,
			BaseURL: "https://api.test", GroupID: "default", Priority: 10, Weight: 100, Enabled: true,
			Models: []string{"gpt-4o"},
		}},
		[]ChannelKey{
			{ID: "k1", ChannelID: "ch-1", APIKey: "sk-1", Weight: 1, Enabled: true},
			{ID: "k2", ChannelID: "ch-1", APIKey: "sk-2", Weight: 1, Enabled: true},
		},
	)

	// Round-robin across k1 and k2.
	t1, _ := r.Select(context.Background(), SelectQuery{Model: "gpt-4o"})
	t2, _ := r.Select(context.Background(), SelectQuery{Model: "gpt-4o"})
	if t1.KeyID == t2.KeyID {
		t.Fatalf("expected multi-key rotation, got %q twice", t1.KeyID)
	}

	// Single 401 immediately cools down k1; all selections route to k2.
	r.RecordOutcome(protocol.Target{ChannelID: "ch-1", KeyID: "k1"}, protocol.ExecutionReport{UpstreamStatus: http.StatusUnauthorized}, &protocol.UpstreamError{StatusCode: http.StatusUnauthorized})
	for range 4 {
		got, err := r.Select(context.Background(), SelectQuery{Model: "gpt-4o"})
		if err != nil || got.KeyID != "k2" {
			t.Fatalf("expected healthy sibling k2, got %+v err=%v", got, err)
		}
	}

	// 2 consecutive 502s trip k2 as well -> Precheck must return ErrNoAvailableChannel.
	err502 := &protocol.UpstreamError{StatusCode: http.StatusBadGateway, Retryable: true}
	r.RecordOutcome(protocol.Target{ChannelID: "ch-1", KeyID: "k2"}, protocol.ExecutionReport{UpstreamStatus: http.StatusBadGateway}, err502)
	r.RecordOutcome(protocol.Target{ChannelID: "ch-1", KeyID: "k2"}, protocol.ExecutionReport{UpstreamStatus: http.StatusBadGateway}, err502)
	if _, err := r.Precheck(context.Background(), PrecheckQuery{Model: "gpt-4o"}); !errors.Is(err, ErrNoAvailableChannel) {
		t.Fatalf("expected ErrNoAvailableChannel when all keys tripped, got %v", err)
	}

	// ProbeTargets(onlyUnhealthy=true) must surface both tripped keys.
	if probes := r.ProbeTargets(true); len(probes) != 2 {
		t.Fatalf("expected 2 unhealthy probe targets, got %d", len(probes))
	}

	// Active probe recovery restores k2 immediately.
	r.RecordProbeResult("ch-1", "k2", true, nil)
	got, err := r.Select(context.Background(), SelectQuery{Model: "gpt-4o"})
	if err != nil || got.KeyID != "k2" {
		t.Fatalf("expected k2 recovered by probe, got %+v err=%v", got, err)
	}

	// Advancing past AuthFailureCooldown lets k1 enter half-open.
	now = now.Add(6 * time.Minute)
	if len(r.ProbeTargets(true)) != 0 {
		t.Fatal("expected both keys available after cooldown elapsed")
	}
}

func TestTenantScopedAffinityDoesNotLeakAcrossTenants(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	r := NewRouter(nil, RouterOptions{
		Now:      func() time.Time { return now },
		RandIntn: func(int) int { return 0 }, // always picks ch-a without affinity
		Affinity: AffinityConfig{TTL: 5 * time.Minute},
	})
	r.LoadSnapshot(nil,
		[]Channel{
			{ID: "ch-a", Format: protocol.FormatOpenAIChat, BaseURL: "https://a.test", Priority: 10, Weight: 10, Enabled: true, Models: []string{"gpt-4o"}},
			{ID: "ch-b", Format: protocol.FormatOpenAIChat, BaseURL: "https://b.test", Priority: 10, Weight: 10, Enabled: true, Models: []string{"gpt-4o"}},
		},
		[]ChannelKey{
			{ID: "ka", ChannelID: "ch-a", APIKey: "sk-a", Enabled: true},
			{ID: "kb", ChannelID: "ch-b", APIKey: "sk-b", Enabled: true},
		},
	)

	// Tenant A develops affinity to ch-b.
	r.RecordOutcomeWithAffinity("tenant-a", "default", "gpt-4o", "sess-1", protocol.Target{ChannelID: "ch-b", KeyID: "kb"}, protocol.ExecutionReport{UpstreamStatus: 200}, nil)

	gotA, _ := r.Select(context.Background(), SelectQuery{TenantID: "tenant-a", Group: "default", Model: "gpt-4o", AffinityKey: "sess-1"})
	if gotA.ChannelID != "ch-b" {
		t.Fatalf("tenant-a lost affinity: got %q", gotA.ChannelID)
	}

	// Tenant B with identical affinity key must NOT inherit Tenant A's affinity.
	gotB, _ := r.Select(context.Background(), SelectQuery{TenantID: "tenant-b", Group: "default", Model: "gpt-4o", AffinityKey: "sess-1"})
	if gotB.ChannelID != "ch-a" {
		t.Fatalf("affinity leaked across tenants: tenant-b got %q", gotB.ChannelID)
	}

	// After TTL expires, Tenant A reverts to normal selection.
	now = now.Add(6 * time.Minute)
	gotAExpired, _ := r.Select(context.Background(), SelectQuery{TenantID: "tenant-a", Group: "default", Model: "gpt-4o", AffinityKey: "sess-1"})
	if gotAExpired.ChannelID != "ch-a" {
		t.Fatalf("expired affinity still active: got %q", gotAExpired.ChannelID)
	}
}

func TestConcurrentSnapshotReloadAndSelectRaceFree(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "routing.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	repo, err := NewRepository(store)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveChannel(ctx, Channel{
		ID: "ch-1", Name: "One", Format: protocol.FormatOpenAIChat,
		BaseURL: "https://one.test", GroupID: "default", Priority: 10, Weight: 100, Enabled: true, ProxyEnabled: true,
		Models: []string{"gpt-4o"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveChannelKey(ctx, ChannelKey{ID: "k-1", ChannelID: "ch-1", APIKey: "sk-1", Weight: 100, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	r := NewRouter(repo, RouterOptions{})
	if _, err := r.Reload(ctx); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				_, _ = r.Precheck(ctx, PrecheckQuery{Model: "gpt-4o"})
				_, _ = r.Select(ctx, SelectQuery{Model: "gpt-4o"})
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 20 {
			_, _ = r.Reload(ctx)
		}
	}()
	wg.Wait()

	// Verify cascade delete removes channel and keys cleanly.
	if err := repo.DeleteChannel(ctx, "ch-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Precheck(ctx, PrecheckQuery{Model: "gpt-4o"}); !errors.Is(err, ErrNoAvailableChannel) {
		t.Fatalf("expected ErrNoAvailableChannel after delete, got %v", err)
	}
}

func TestRepositoryPostgresRoundtrip(t *testing.T) {
	dsn := os.Getenv("TOKENHUB_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TOKENHUB_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	store, err := postgres.Open(ctx, dsn, postgres.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	repo, err := NewRepository(store)
	if err != nil {
		t.Fatal(err)
	}
	chID := "test-pg-ch-1"
	t.Cleanup(func() { _ = repo.DeleteChannel(context.Background(), chID) })
	if err := repo.SaveChannel(ctx, Channel{
		ID: chID, Name: "PG", Format: protocol.FormatOpenAIChat,
		BaseURL: "https://pg.test", GroupID: "default", Enabled: true, Models: []string{"gpt-4o"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveChannelKey(ctx, ChannelKey{ID: "test-pg-k-1", ChannelID: chID, APIKey: "sk-pg", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	r := NewRouter(repo, RouterOptions{})
	if _, err := r.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Precheck(ctx, PrecheckQuery{Model: "gpt-4o"}); err != nil {
		t.Fatalf("postgres routing precheck failed: %v", err)
	}
}
